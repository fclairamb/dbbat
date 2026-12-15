package mysql

import (
	"crypto/rsa"
	"crypto/tls"
	"log/slog"
	"strings"
	"time"

	gomysql "github.com/go-mysql-org/go-mysql/mysql"
	gomysqlserver "github.com/go-mysql-org/go-mysql/server"

	"github.com/fclairamb/dbbat/internal/cache"
	"github.com/fclairamb/dbbat/internal/crypto"
	"github.com/fclairamb/dbbat/internal/proxy/shared"
	"github.com/fclairamb/dbbat/internal/store"
	"github.com/fclairamb/dbbat/internal/version"
)

// newGoMySQLServer builds the shared go-mysql server config.
//
// We advertise caching_sha2_password as the default auth plugin (matching
// MySQL 8.x), with full-auth driven manually by dbbatAuthProvider so we can
// verify the resulting cleartext against Argon2id.
//
// TLS termination is enabled when tlsConfig is non-nil — the library handles
// the SSL Request packet upgrade transparently. The RSA private key (if any)
// is reused for caching_sha2_password's public-key-retrieval path on non-TLS
// connections.
func newGoMySQLServer(s *Server, tlsConfig *tls.Config, rsaKey *rsa.PrivateKey) *gomysqlserver.Server {
	return gomysqlserver.NewServerWithAuth(
		"8.4.0-dbbat",
		gomysql.DEFAULT_COLLATION_ID,
		gomysql.AUTH_CACHING_SHA2_PASSWORD,
		rsaKey,
		tlsConfig,
		&dbbatAuthProvider{server: s},
	)
}

// dbbatAuthProvider verifies the password (or API key) the client sends as
// auth_response against the DBBat user store. It's shared across all
// sessions and stateless — username comes from the *gomysqlserver.Conn.
type dbbatAuthProvider struct {
	server *Server
}

// Validate is called by the library to confirm we know how to handle the
// requested plugin. We support caching_sha2_password (the default) and
// mysql_clear_password (legacy fallback for clients that explicitly pin to
// it). mysql_native_password is not supported because we cannot derive the
// scramble hash from an Argon2id stored password.
func (p *dbbatAuthProvider) Validate(plugin string) bool {
	switch plugin {
	case gomysql.AUTH_CACHING_SHA2_PASSWORD, gomysql.AUTH_CLEAR_PASSWORD:
		return true
	default:
		return false
	}
}

// Authenticate is called by go-mysql once the client has sent its initial
// auth response. We dispatch on the negotiated plugin; both supported
// plugins ultimately yield a cleartext password we verify against Argon2id.
func (p *dbbatAuthProvider) Authenticate(c *gomysqlserver.Conn, plugin string, authData []byte) error {
	// The username may carry a "user#server" selector; only the bare name
	// names a dbbat user (see shared.ParseUsername).
	username, _ := shared.ParseUsername(c.GetUser())

	password, err := p.extractPlaintext(c, plugin, authData)
	if err != nil {
		return err
	}

	return p.verifyCredentials(username, password, shared.SourceIP(c.RemoteAddr()))
}

// extractPlaintext recovers the cleartext password (or API key) from the
// client's auth response, driving the protocol-specific exchange where
// needed (RSA key retrieval for non-TLS caching_sha2).
func (p *dbbatAuthProvider) extractPlaintext(c *gomysqlserver.Conn, plugin string, authData []byte) (string, error) {
	switch plugin {
	case gomysql.AUTH_CLEAR_PASSWORD:
		// mysql_clear_password sends the cleartext NUL-terminated.
		return trimTrailingNUL(string(authData)), nil

	case gomysql.AUTH_CACHING_SHA2_PASSWORD:
		// Empty auth_data means an empty password — verify against Argon2id
		// of "". driveCachingSha2FullAuth would otherwise wait for a
		// non-existent follow-up packet.
		if len(authData) == 0 {
			return "", nil
		}

		return driveCachingSha2FullAuth(c, p.server.rsaPrivateKey)

	default:
		return "", ErrUnsupportedAuthPlugin
	}
}

// verifyCredentials checks the cleartext against the user's Argon2id hash,
// or interprets it as an API key when it carries the dbb_ prefix. sourceIP is
// the client's address, the key of the login throttle: a source in backoff is
// refused before any hash is computed, with the same ErrAccessDenied a wrong
// password gets. API keys are not throttled.
func (p *dbbatAuthProvider) verifyCredentials(username, password, sourceIP string) error {
	if isAPIKey(password) {
		return p.authenticateAPIKey(username, password)
	}

	ctx := p.server.ctx
	throttle := p.server.loginThrottle

	user, err := p.server.store.GetUserByUsername(ctx, username)
	if err != nil {
		throttle.Failure(ctx, username, sourceIP)

		return gomysqlserver.ErrAccessDenied
	}

	if !throttle.Allow(ctx, user.Username, sourceIP) {
		return gomysqlserver.ErrAccessDenied
	}

	var (
		valid bool
		verr  error
	)

	if p.server.authCache != nil {
		valid, verr = p.server.authCache.VerifyPassword(ctx, user.UID.String(), password, user.PasswordHash)
	} else {
		valid, verr = crypto.VerifyPassword(user.PasswordHash, password)
	}

	if verr != nil || !valid {
		throttle.Failure(ctx, user.Username, sourceIP)

		return gomysqlserver.ErrAccessDenied
	}

	throttle.Success(ctx, user.Username, sourceIP)

	return nil
}

func (p *dbbatAuthProvider) authenticateAPIKey(username, key string) error {
	verified, err := p.server.store.VerifyAPIKey(p.server.ctx, key)
	if err != nil {
		return gomysqlserver.ErrAccessDenied
	}

	user, err := p.server.store.GetUserByUsername(p.server.ctx, username)
	if err != nil || user.UID != verified.UserID {
		return ErrAPIKeyOwnerMismatch
	}

	shared.BumpAPIKeyUsage(p.server.ctx, p.server.logger, p.server.store, verified.ID)

	return nil
}

// isAPIKey reports whether the given password looks like a DBBat API key.
func isAPIKey(password string) bool {
	return len(password) >= store.APIKeyPrefixLength &&
		strings.HasPrefix(password, store.APIKeyPrefix)
}

// dbbatAuthHandler is the per-connection AuthenticationHandler. It hands the
// library a placeholder credential after verifying the user exists, then
// looks up the database and grant once auth completes.
//
// The placeholder credential carries AuthPluginName = caching_sha2_password
// to match the server default and short-circuit the library's
// AuthSwitchRequest path. dbbatAuthProvider.Authenticate does the real
// verification against Argon2id.
type dbbatAuthHandler struct {
	session *Session
}

func (h *dbbatAuthHandler) GetCredential(username string) (gomysqlserver.Credential, bool, error) {
	// A "user#server" username selects the dbbat server explicitly; the
	// database field then carries the real upstream name. Stash the selector
	// for OnAuthSuccess and look the user up under its bare name.
	bare, serverHint := shared.ParseUsername(username)
	h.session.serverHint = serverHint

	user, err := h.session.server.store.GetUserByUsername(h.session.ctx, bare)
	if err != nil {
		// Any lookup failure is reported to the client as ER_NO_SUCH_USER.
		// Underlying store errors are deliberately swallowed to avoid
		// leaking schema/connectivity details across the handshake.
		return gomysqlserver.Credential{}, false, nil //nolint:nilerr // intentional: hide store errors as not-found
	}

	h.session.user = user

	// Passwords must be non-empty for the library to treat the user as
	// existing; the value itself is unused (our authProvider verifies the
	// real Argon2id hash).
	return gomysqlserver.Credential{
		Passwords:      []string{""},
		AuthPluginName: gomysql.AUTH_CACHING_SHA2_PASSWORD,
	}, true, nil
}

func (h *dbbatAuthHandler) OnAuthSuccess(_ *gomysqlserver.Conn) error {
	s := h.session

	if s.requestedDB == "" && s.serverHint == "" {
		return ErrServerNotFound
	}

	if err := shared.RequireConnector(s.user); err != nil {
		return err
	}

	db, err := shared.ResolveTarget(s.ctx, s.server.store, shared.TargetRequest{
		UserID:           s.user.UID,
		ServerHint:       s.serverHint,
		RequestedDB:      s.requestedDB,
		ProtocolAccepted: store.IsMySQLFamily,
	})
	if err != nil {
		return err
	}

	s.database = db

	grant, err := s.server.store.GetActiveGrant(s.ctx, s.user.UID, db.UID)
	if err != nil {
		return ErrNoActiveGrant
	}

	s.grant = grant

	if err := checkQuotas(grant, nil); err != nil {
		return err
	}

	// Register this live session against its grant so an admin revoke can
	// signal it (block the next command + tear it down) instead of waiting for
	// a reconnect. Deregistered by the deferred deregisterRevocation in Run.
	s.revocation = s.server.store.Revocations().Register(grant.UID)

	// Build the limit guard now that the grant is known. The command loop's
	// watchdog (started in Run) uses it to terminate the session mid-query,
	// including when the grant is revoked.
	// Resolve the per-statement limit once, next to the grant it comes from:
	// the definition's value when it has one (0 included, meaning "no limit,
	// overriding the global"), otherwise the instance-wide default. The
	// upstream SET and the watchdog both read this one resolved value.
	s.statementLimit = s.server.statementTimeouts.For(s.ctx, grant)

	// Share the grant's quota consumption with its other sessions.
	s.usage = shared.RegisterGrantUsage(s.server.store.Usage(), grant, s.bytesFromClient, s.bytesToClient)

	s.guard = shared.NewLimitGuard(grant, s.bytesFromClient, s.bytesToClient).
		WithRevocation(s.revocation.Flag()).
		WithUsage(s.usage).
		WithStatementTimeout(s.statementLimit, shared.StatementTimeoutGrace, &s.statementClock)

	// The statement tag, built once, here, because every component of it is
	// known exactly now and none of them changes for the rest of the session —
	// which is what keeps repeated executions of one statement byte-identical
	// and the MySQL digest aggregating them. Left at its inert zero value when
	// tagging is off. The decision is the tagging.* store parameter over the
	// DBB_QUERY_TAGGING default when a resolver is installed, otherwise the
	// server's environment default — and the session keeps whichever it
	// authenticated under.
	taggingEnabled := s.server.queryTagging.Load()
	if s.server.queryTaggingResolver != nil {
		taggingEnabled = s.server.queryTaggingResolver.Enabled(s.ctx)
	}

	if taggingEnabled {
		s.queryTag = shared.NewQueryTagger(
			version.Version, s.user.Username, s.connUID, grant.DefinitionSlug())
	}

	s.authComplete = true

	return nil
}

func (h *dbbatAuthHandler) OnAuthFailure(c *gomysqlserver.Conn, err error) {
	// go-mysql calls this for *any* handshake failure, including the read that
	// fails because a TCP health check opened the socket and closed it without
	// sending a byte. That is not an auth failure and must not be a WARN — see
	// shared.ErrClientDisconnectedBeforeStartup. Nothing is logged here because
	// Session.Run applies the same zero-byte test and returns the sentinel, and
	// handleConnection emits the single DEBUG line for the whole probe; a
	// second one here would only be reachable when go-mysql got as far as the
	// read, which is not a distinction worth a log line.
	if h.session.bytesFromClient.Load() == 0 {
		return
	}

	h.session.logger.WarnContext(h.session.ctx, "MySQL auth failed",
		slog.String("user", c.GetUser()),
		slog.Any("error", err))
}

// checkQuotas verifies the grant's count/byte quotas have not been exceeded. It
// also enforces the grant's expiry between commands: expiry is otherwise only
// validated at connect time, so without this a session opened just before
// expiry could keep issuing queries indefinitely.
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
