package mongodb

import (
	"bytes"
	"log/slog"
	"strings"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"

	"github.com/fclairamb/dbbat/internal/cache"
	"github.com/fclairamb/dbbat/internal/crypto"
	"github.com/fclairamb/dbbat/internal/proxy/shared"
	"github.com/fclairamb/dbbat/internal/store"
	"github.com/fclairamb/dbbat/internal/version"
)

// authFailDelay slows brute-force attempts: replies to failed auth are held
// briefly before the connection is torn down (contract §5). It is no counter:
// parallel connections make it moot, so the shared login throttle
// (shared.LoginThrottle) sits in front of the password and SCRAM checks too.
const authFailDelay = 250 * time.Millisecond

// handleSaslStart dispatches a saslStart on its mechanism (contract §5): PLAIN
// (cleartext over TLS, verified against the Argon2id hash / dbb_ API key) or
// SCRAM-SHA-256 (item 1, verified against the user's stored verifier). The
// authSource carrying the dbbat database selector is captured for both paths.
//
// Returns done=true only once a mechanism has fully authenticated the session.
func (s *Session) handleSaslStart(responseTo int32, body bson.Raw) (bool, error) {
	s.authSource = lookupString(body, "$db")

	switch mech := lookupString(body, "mechanism"); mech {
	case "PLAIN":
		return s.handlePlainStart(responseTo, body)
	case "SCRAM-SHA-256":
		return s.handleScramStart(responseTo, body)
	default:
		s.logger.InfoContext(s.ctx, "MongoDB unsupported SASL mechanism", "mechanism", mech)

		return false, s.failAuth(responseTo)
	}
}

// handlePlainStart performs the server side of SASL PLAIN: parse the RFC 4616
// payload, verify the credential (Argon2id or dbb_ API key), then authorize and
// establish the session. PLAIN is single-step, so a success reply completes it.
func (s *Session) handlePlainStart(responseTo int32, body bson.Raw) (bool, error) {
	// PLAIN must run over TLS, unless the operator disabled TLS entirely on
	// this listener (server.tlsConfig == nil) — then plaintext is a choice.
	if s.server.tlsConfig != nil && !s.tlsActive {
		s.logger.WarnContext(s.ctx, "MongoDB PLAIN auth refused on non-TLS connection")
		_ = s.replyOpMsg(responseTo, errorDoc(codeAuthenticationFailed, codeNameAuthenticationFailed, ErrTLSRequired.Error()))
		time.Sleep(authFailDelay)

		return false, ErrTLSRequired
	}

	rawUser, password, ok := parsePlainPayload(body)
	if !ok {
		return false, s.failAuth(responseTo)
	}

	// A username may carry a "user#database" hint (resolution order #2).
	bareUser, userDBHint := shared.ParseUsername(rawUser)

	user, err := s.verifyCredentials(bareUser, password)
	if err != nil {
		return false, s.failAuth(responseTo)
	}

	if err := s.authorizeAndEstablish(responseTo, user, userDBHint); err != nil {
		return false, err
	}

	// SASL PLAIN is single-step: reply done:true with an empty payload.
	reply := bson.D{
		{Key: "conversationId", Value: int32(1)},
		{Key: "done", Value: true},
		{Key: "payload", Value: bson.Binary{Subtype: 0, Data: []byte{}}},
		{Key: "ok", Value: 1.0},
	}

	return true, s.replyOpMsg(responseTo, reply)
}

// authorizeAndEstablish resolves the target database + grant for an
// authenticated user, checks quotas, and establishes the session (upstream dial
// + connection record). Shared by the PLAIN and SCRAM auth paths. On any
// failure it sends the client an error reply and returns the error.
func (s *Session) authorizeAndEstablish(responseTo int32, user *store.User, userDBHint string) error {
	s.user = user

	if err := shared.RequireConnector(user); err != nil {
		_ = s.replyOpMsg(responseTo, errorDoc(codeAuthenticationFailed, codeNameAuthenticationFailed, err.Error()))
		time.Sleep(authFailDelay)

		return err
	}

	db, err := s.resolveDatabase(user, userDBHint)
	if err != nil {
		s.logger.InfoContext(s.ctx, "MongoDB database resolution failed",
			"user", user.Username, "auth_source", s.authSource, "error", err)
		_ = s.replyOpMsg(responseTo, errorDoc(codeAuthenticationFailed, codeNameAuthenticationFailed, err.Error()))
		time.Sleep(authFailDelay)

		return err
	}

	s.database = db

	grant, err := s.server.store.GetActiveGrant(s.ctx, user.UID, db.UID)
	if err != nil {
		_ = s.replyOpMsg(responseTo, errorDoc(codeAuthenticationFailed, codeNameAuthenticationFailed, ErrNoActiveGrant.Error()))
		time.Sleep(authFailDelay)

		return ErrNoActiveGrant
	}

	s.grant = grant

	if err := checkQuotas(grant, nil); err != nil {
		_ = s.replyOpMsg(responseTo, errorDoc(codeAuthenticationFailed, codeNameAuthenticationFailed, err.Error()))
		time.Sleep(authFailDelay)

		return err
	}

	return s.establishSession(responseTo, grant)
}

// establishSession wires up the authenticated session: revocation registration,
// limit guard, upstream dial and connection record. The mechanism-specific
// success reply is sent by the caller. On upstream-dial failure it sends an
// error reply and returns the error.
func (s *Session) establishSession(responseTo int32, grant *store.Grant) error {
	// Register the live session so an admin revoke can signal it.
	s.revocation = s.server.store.Revocations().Register(grant.UID)
	// Resolve the per-statement limit once, next to the grant it comes from,
	// so the maxTimeMS injection and the watchdog read one value.
	s.statementLimit = s.server.statementTimeouts.For(s.ctx, grant)

	// The identity tag, built once, here, because every component of it is
	// known exactly now and none of them changes for the rest of the session.
	// Left at its inert zero value when tagging is off. The decision is the
	// tagging.* store parameter over the DBB_QUERY_TAGGING default when a
	// resolver is installed, otherwise the server's environment default — and
	// the session keeps whichever it authenticated under.
	taggingEnabled := s.server.queryTagging.Load()
	if s.server.queryTaggingResolver != nil {
		taggingEnabled = s.server.queryTaggingResolver.Enabled(s.ctx)
	}

	if taggingEnabled {
		s.queryTag = shared.NewQueryTagger(
			version.Version, s.user.Username, s.connUID, grant.DefinitionSlug())
	}

	// Share the grant's quota consumption with its other sessions.
	s.usage = shared.RegisterGrantUsage(s.server.store.Usage(), grant, s.bytesFromClient, s.bytesToClient)

	s.guard = shared.NewLimitGuard(grant, s.bytesFromClient, s.bytesToClient).
		WithRevocation(s.revocation.Flag()).
		WithUsage(s.usage).
		WithStatementTimeout(s.statementLimit, shared.StatementTimeoutGrace, &s.statementClock)

	if err := s.connectUpstream(); err != nil {
		s.deregisterRevocation()
		s.grant = nil
		_ = s.replyOpMsg(responseTo, errorDoc(codeAuthenticationFailed, codeNameAuthenticationFailed, ErrUpstreamConnect.Error()))
		time.Sleep(authFailDelay)

		return err
	}

	if err := s.recordConnection(); err != nil {
		// Don't fail the session if the audit insert fails — log and continue.
		s.logger.WarnContext(s.ctx, "MongoDB connection insert failed", slog.Any("error", err))
	}

	s.authenticated = true

	return nil
}

// failAuth sends the standard authentication-failure reply, then holds briefly
// before the session is torn down.
func (s *Session) failAuth(responseTo int32) error {
	_ = s.replyOpMsg(responseTo, authFailedDoc())
	time.Sleep(authFailDelay)

	return ErrAuthenticationFailed
}

// parsePlainPayload decodes an RFC 4616 SASL PLAIN payload
// ([authzid] \0 authcid \0 password). Drivers send an empty authzid; we parse
// defensively, taking the last two NUL-separated fields.
func parsePlainPayload(body bson.Raw) (string, string, bool) {
	_, data, hasBin := body.Lookup("payload").BinaryOK()
	if !hasBin {
		return "", "", false
	}

	fields := bytes.Split(data, []byte{0})
	if len(fields) < 2 {
		return "", "", false
	}

	username := string(fields[len(fields)-2])
	password := string(fields[len(fields)-1])

	if username == "" {
		return "", "", false
	}

	return username, password, true
}

// verifyCredentials checks the cleartext against the user's Argon2id hash, or
// interprets it as a dbb_ API key. A source in login backoff is refused before
// any hash is computed, with the same failure a wrong password gets (see
// shared.LoginThrottle). API keys are not throttled.
func (s *Session) verifyCredentials(username, password string) (*store.User, error) {
	if isAPIKey(password) {
		return s.authenticateAPIKey(username, password)
	}

	throttle := s.server.loginThrottle
	sourceIP := s.sourceIP()

	user, err := s.server.store.GetUserByUsername(s.ctx, username)
	if err != nil {
		throttle.Failure(s.ctx, username, sourceIP)

		return nil, ErrAuthenticationFailed
	}

	if !throttle.Allow(s.ctx, user.Username, sourceIP) {
		return nil, ErrAuthenticationFailed
	}

	var (
		valid bool
		verr  error
	)

	if s.server.authCache != nil {
		valid, verr = s.server.authCache.VerifyPassword(s.ctx, user.UID.String(), password, user.PasswordHash)
	} else {
		valid, verr = crypto.VerifyPassword(user.PasswordHash, password)
	}

	if verr != nil || !valid {
		throttle.Failure(s.ctx, user.Username, sourceIP)

		return nil, ErrAuthenticationFailed
	}

	throttle.Success(s.ctx, user.Username, sourceIP)

	return user, nil
}

// sourceIP is the client's address, the key of the login throttle.
func (s *Session) sourceIP() string {
	if s.clientConn == nil {
		return ""
	}

	return shared.SourceIP(s.clientConn.RemoteAddr())
}

// authenticateAPIKey validates a dbb_ API key and checks it belongs to the
// authenticating user.
func (s *Session) authenticateAPIKey(username, key string) (*store.User, error) {
	verified, err := s.server.store.VerifyAPIKey(s.ctx, key)
	if err != nil {
		return nil, ErrAuthenticationFailed
	}

	user, err := s.server.store.GetUserByUsername(s.ctx, username)
	if err != nil || user.UID != verified.UserID {
		return nil, ErrAuthenticationFailed
	}

	shared.BumpAPIKeyUsage(s.ctx, s.logger, s.server.store, verified.ID)

	return user, nil
}

// resolveDatabase resolves the target dbbat database (contract §5) in order:
//  1. saslStart.$db not in {$external, admin} → that's the database name;
//  2. username "user#database" hint;
//  3. the user's single active grant;
//  4. otherwise fail.
func (s *Session) resolveDatabase(user *store.User, userDBHint string) (*store.Server, error) {
	name := ""

	switch {
	case s.authSource != "" && s.authSource != "$external" && s.authSource != "admin":
		name = s.authSource
	case userDBHint != "":
		name = userDBHint
	}

	if name != "" {
		db, err := s.server.store.GetServerByName(s.ctx, name)
		if err != nil || db.Protocol != store.ProtocolMongoDB {
			return nil, ErrDatabaseNotResolvable
		}

		return db, nil
	}

	return s.resolveSingleGrantDatabase(user)
}

// resolveSingleGrantDatabase returns the database of the user's single active
// MongoDB grant, or an error if there is not exactly one.
func (s *Session) resolveSingleGrantDatabase(user *store.User) (*store.Server, error) {
	grants, err := s.server.store.ListGrants(s.ctx, store.GrantFilter{UserID: &user.UID, ActiveOnly: true})
	if err != nil {
		return nil, ErrDatabaseNotResolvable
	}

	var resolved *store.Server

	for i := range grants {
		db, err := s.server.store.GetServerByUID(s.ctx, grants[i].DatabaseID)
		if err != nil || db.Protocol != store.ProtocolMongoDB {
			continue
		}

		if resolved != nil && resolved.UID != db.UID {
			// More than one distinct MongoDB target — ambiguous.
			return nil, ErrDatabaseNotResolvable
		}

		resolved = db
	}

	if resolved == nil {
		return nil, ErrDatabaseNotResolvable
	}

	return resolved, nil
}

// isAPIKey reports whether the given password looks like a DBBat API key.
func isAPIKey(password string) bool {
	return len(password) >= store.APIKeyPrefixLength &&
		strings.HasPrefix(password, store.APIKeyPrefix)
}

// checkQuotas verifies the grant's expiry and count/byte quotas.
func checkQuotas(grant *store.Grant, usage *cache.UsageHandle) error {
	if !grant.ExpiresAt.IsZero() && !time.Now().Before(grant.ExpiresAt) {
		return shared.ErrGrantExpired
	}

	// The grant's consumption across all its sessions, not just this one's.
	queries, bytes := shared.QuotaUsage(grant, usage)

	if maxQueries := grant.MaxQueryCounts(); maxQueries != nil && queries >= *maxQueries {
		return ErrQueryLimitExceeded
	}

	if maxBytes := grant.MaxBytesTransferred(); maxBytes != nil && bytes >= *maxBytes {
		return ErrDataLimitExceeded
	}

	return nil
}
