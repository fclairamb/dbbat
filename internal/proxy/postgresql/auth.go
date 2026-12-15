package postgresql

import (
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgproto3"

	"github.com/fclairamb/dbbat/internal/crypto"
	"github.com/fclairamb/dbbat/internal/proxy/shared"
	"github.com/fclairamb/dbbat/internal/store"
	"github.com/fclairamb/dbbat/internal/version"
)

// authenticate performs DBBat authentication.
func (s *Session) authenticate() error {
	// Receive startup message directly from connection
	startupMsg, err := s.receiveStartupMessage()
	if err != nil {
		return fmt.Errorf("failed to receive startup message: %w", err)
	}

	// A CancelRequest terminates this connection by design: it is a one-shot
	// out-of-band signal, not a session. Handling it here is what keeps a
	// statement parked on a human cancellable — the held session's own socket
	// is blocked waiting for an approval that may never come.
	if cancel, ok := startupMsg.(*pgproto3.CancelRequest); ok {
		s.handleCancelRequest(cancel)

		return ErrCancelRequestHandled
	}

	// Extract username and database from startup message
	startup, ok := startupMsg.(*pgproto3.StartupMessage)
	if !ok {
		s.sendError("invalid startup message")

		return ErrExpectedStartupMessage
	}

	// The username may carry a "user#server" selector: the database field is
	// the one an IDE rewrites per database as it walks the catalog, the
	// username is the one it preserves verbatim. Only the bare name is looked
	// up, so the connection row, the audit log, Slack and the approval gate
	// all keep recording the plain user.
	rawUsername := startup.Parameters["user"]
	username, serverHint := shared.ParseUsername(rawUsername)
	databaseName := startup.Parameters["database"]
	s.clientApplicationName = startup.Parameters["application_name"]

	if username == "" || (databaseName == "" && serverHint == "") {
		s.sendError("username and database required")

		return ErrMissingCredentials
	}

	// Look up user
	user, err := s.store.GetUserByUsername(s.ctx, username)
	if err != nil {
		s.loginThrottle.Failure(s.ctx, username, shared.SourceIP(s.clientConn.RemoteAddr()))
		s.sendError("authentication failed")

		return fmt.Errorf("user not found: %w", err)
	}

	s.user = user

	// The password comes first, before anything is resolved and before a word
	// about the fleet is said back.
	//
	// Everything below this line can only answer with facts about registered
	// servers — which name selected which entry, the upstream database it
	// exposes, the twins that share a database name — and the identity the
	// startup packet claimed is just a claim until the password verifies it.
	// Answering earlier turned `user=victim#some_entry` into a pre-auth read of
	// that entry's upstream database name, and the "no valid grant" refusal
	// into a pre-auth oracle for the same name. MySQL resolves in
	// OnAuthSuccess and SQL Server after its credential check for exactly this
	// reason; this is PostgreSQL doing the same.
	//
	// The cost is that a mistyped database name is now reported one round trip
	// later, after the client has been asked for a password — which is what
	// keeps the explicit "server X exposes database Y, not Z" message (the
	// whole point of the selector, and what an IDE's per-database reconnect
	// needs to see) reaching the legitimate grant holder and no one else.
	if err := s.verifyPassword(); err != nil {
		return err
	}

	s.authenticated = true

	if err := shared.RequireConnector(user); err != nil {
		s.sendError(err.Error())

		return err
	}

	// Look up database configuration
	database, err := shared.ResolveTarget(s.ctx, s.store, shared.TargetRequest{
		UserID:      user.UID,
		ServerHint:  serverHint,
		RequestedDB: databaseName,
		ProtocolAccepted: func(protocol string) bool {
			return protocol == store.ProtocolPostgreSQL
		},
	})
	if err != nil {
		s.sendError(err.Error())

		return fmt.Errorf("database not found: %w", err)
	}

	s.database = database

	// Check for active grant
	grant, err := s.store.GetActiveGrant(s.ctx, user.UID, database.UID)
	if err != nil {
		s.sendError("access denied: no valid grant")

		return fmt.Errorf("no active grant: %w", err)
	}

	s.grant = grant

	// Resolve the per-statement limit once, here, next to the grant it comes
	// from: the definition's value when it has one (0 included, which means
	// "no limit, overriding the global"), otherwise the instance-wide default.
	// The upstream SET and the watchdog both read this single resolved value,
	// so they can never disagree about what the session is allowed.
	s.statementLimit = s.statementTimeouts.For(s.ctx, grant)

	s.resolveQueryTagging(user.Username, grant.DefinitionSlug())

	// Check quotas
	if err := s.checkQuotas(); err != nil {
		s.sendError(err.Error())

		return err
	}

	return nil
}

// resolveQueryTagging takes this session's tagging decision and, when it is
// yes, builds the tagger — once, at auth, next to the statement limit.
//
// The decision is the tagging.* store parameter over the DBB_QUERY_TAGGING
// default when a resolver is installed, otherwise the server's environment
// default alone. Either way the session keeps what it authenticated under: a
// statement tagged on some executions and not others would get two digests in
// pg_stat_statements, which is the opposite of what the tag is for.
//
// The tagger is built here because every component of it is known exactly now
// and none of them changes for the rest of the session — which is precisely
// what makes repeated executions of one statement stay byte-identical. It is
// left at its inert zero value when the feature is off.
func (s *Session) resolveQueryTagging(username, definitionSlug string) {
	if s.queryTaggingResolver != nil {
		s.queryTagging = s.queryTaggingResolver.Enabled(s.ctx)
	}

	if s.queryTagging {
		s.queryTag = shared.NewQueryTagger(version.Version, username, s.connUID, definitionSlug)
	}
}

// verifyPassword runs the cleartext-password exchange and proves the client is
// the user the startup packet named. It reports only "authentication failed",
// on every branch: which of the API-key path or the password path was taken,
// and why either refused, is not the client's business.
//
// s.user must already be set; nothing else on the session is touched.
func (s *Session) verifyPassword() error {
	// Request password from client (cleartext for simplicity)
	authRequest := &pgproto3.AuthenticationCleartextPassword{}

	buf, err := authRequest.Encode(nil)
	if err != nil {
		return fmt.Errorf("failed to encode auth request: %w", err)
	}

	if _, err := s.clientConn.Write(buf); err != nil {
		return fmt.Errorf("failed to send auth request: %w", err)
	}

	// Receive password - read directly since PasswordMessage comes before frontend is set up
	passwordMsg, err := s.receivePasswordMessage()
	if err != nil {
		return fmt.Errorf("failed to receive password: %w", err)
	}

	// Try API key authentication if password looks like an API key
	if isAPIKey(passwordMsg.Password) {
		if err := s.authenticateWithAPIKey(passwordMsg.Password); err != nil {
			s.sendError("authentication failed")

			return ErrInvalidPassword
		}

		return nil
	}

	// A source in login backoff is refused before any hash is computed, with
	// the same answer a wrong password gets, whatever the password is.
	sourceIP := shared.SourceIP(s.clientConn.RemoteAddr())
	if !s.loginThrottle.Allow(s.ctx, s.user.Username, sourceIP) {
		s.sendError("authentication failed")

		return ErrInvalidPassword
	}

	// Verify password (using cache if available)
	var valid bool
	if s.authCache != nil {
		valid, err = s.authCache.VerifyPassword(
			s.ctx, s.user.UID.String(), passwordMsg.Password, s.user.PasswordHash)
	} else {
		valid, err = crypto.VerifyPassword(s.user.PasswordHash, passwordMsg.Password)
	}

	if err != nil || !valid {
		s.loginThrottle.Failure(s.ctx, s.user.Username, sourceIP)
		s.sendError("authentication failed")

		return ErrInvalidPassword
	}

	s.loginThrottle.Success(s.ctx, s.user.Username, sourceIP)

	return nil
}

// isAPIKey checks if a password looks like a dbbat API key.
func isAPIKey(password string) bool {
	return len(password) >= store.APIKeyPrefixLength &&
		strings.HasPrefix(password, store.APIKeyPrefix)
}

// authenticateWithAPIKey verifies the password as an API key and checks ownership.
func (s *Session) authenticateWithAPIKey(apiKey string) error {
	verified, err := s.store.VerifyAPIKey(s.ctx, apiKey)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrAPIKeyVerifyFailed, err)
	}

	// Ensure the API key belongs to the user from the StartupMessage
	if verified.UserID != s.user.UID {
		return ErrAPIKeyOwnerMismatch
	}

	// Increment usage asynchronously
	shared.BumpAPIKeyUsage(s.ctx, s.logger, s.store, verified.ID)

	return nil
}

// checkQuotas verifies that quotas have not been exceeded. It also enforces the
// grant's expiry between commands: expiry is otherwise only validated at connect
// time, so without this a session opened just before expiry could keep issuing
// queries indefinitely.
func (s *Session) checkQuotas() error {
	// A grant revoked mid-session invalidates every subsequent command, even
	// before the watchdog force-closes the connection.
	if s.revocation.Revoked() {
		return shared.ErrGrantRevoked
	}

	if !s.grant.ExpiresAt.IsZero() && !time.Now().Before(s.grant.ExpiresAt) {
		return shared.ErrGrantExpired
	}

	// The grant's consumption across all its sessions, not just this one's.
	queries, bytes := shared.QuotaUsage(s.grant, s.usage)

	if maxQueries := s.grant.MaxQueryCounts(); maxQueries != nil && queries >= *maxQueries {
		return ErrQueryLimitExceeded
	}

	if maxBytes := s.grant.MaxBytesTransferred(); maxBytes != nil && bytes >= *maxBytes {
		return ErrDataLimitExceeded
	}

	return nil
}
