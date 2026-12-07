package postgresql

import (
	"errors"

	"github.com/fclairamb/dbbat/internal/proxy/upstream"
)

// Authentication and authorization errors.
var (
	ErrExpectedStartupMessage   = errors.New("expected StartupMessage")
	ErrMissingCredentials       = errors.New("missing username or database")
	ErrInvalidPassword          = errors.New("invalid password")
	ErrQueryLimitExceeded       = errors.New("query limit exceeded")
	ErrDataLimitExceeded        = errors.New("data transfer limit exceeded")
	ErrWriteNotPermitted        = errors.New("write operations not permitted with read-only access")
	ErrPasswordChangeNotAllowed = errors.New("password modification is not allowed through the proxy")
	ErrReadOnlyBypassAttempt    = errors.New("attempt to disable read-only mode is not permitted: " +
		"your access grant is read-only and cannot be changed for this session")
	// ErrReadOnlyPinLost ends a read_only session whose upstream reported
	// default_transaction_read_only no longer on — a route to turning it off
	// that the statement checks did not recognize. See readOnlyPinLost.
	ErrReadOnlyPinLost = errors.New("session terminated by dbbat: your access grant is read-only " +
		"and the session's read-only mode was turned off")
	// ErrReadOnlyTxEndInBatch refuses a COMMIT/END/ROLLBACK that is followed by
	// another statement in the same batch. Without a transaction boundary inside
	// a batch, a changed session default cannot reach any statement of it.
	ErrReadOnlyTxEndInBatch = errors.New("a transaction-ending statement cannot be followed by " +
		"another statement in the same batch on a read-only access grant")
	// ErrStatementTimeoutManaged refuses a client statement that would unset
	// or widen the session's statement_timeout. It is a courtesy, not the
	// security boundary — dbbat's own watchdog is that — but without it a
	// client that sets the value to 0 would only ever meet the disconnect,
	// with nothing explaining why.
	ErrStatementTimeoutManaged = errors.New("statement_timeout is managed by dbbat and cannot be " +
		"changed for this session")
	// ErrFunctionCallNotAllowed refuses the fast-path FunctionCall message. It
	// names a function by OID and carries no statement text, so no control
	// (read_only, approval holds, query logging) could read what it runs.
	ErrFunctionCallNotAllowed = errors.New("fast-path function calls are not allowed through the proxy: " +
		"call the function from a SQL statement instead")
	// ErrUnknownPreparedStatement refuses an Execute of a portal bound from a
	// statement name dbbat never saw Parsed (or saw refused), under a grant whose
	// controls or approval patterns read the statement text: dbbat cannot check
	// what it cannot name.
	ErrUnknownPreparedStatement = errors.New("the portal was bound from a prepared statement dbbat does not know: " +
		"Parse the statement again")
	ErrDDLNotPermitted  = errors.New("DDL operations not permitted: your access grant blocks schema modifications")
	ErrCopyNotPermitted = errors.New("COPY not permitted: your access grant blocks COPY commands")
	// ErrDDLProcedureCall refuses a `DO` block or a `CALL` on a block_ddl
	// session. block_ddl is a keyword check on the statement text, and either
	// one runs code dbbat cannot see: a DO body can issue DDL directly or build
	// it at run time with EXECUTE, and a procedure's body lives in the
	// database. Its own error, naming the control, so the refusal row says why
	// a statement with no DDL keyword up front was stopped.
	ErrDDLProcedureCall = errors.New("DO blocks and procedure calls (CALL) are not permitted: " +
		"your access grant blocks schema modifications, and dbbat cannot see what they would run")

	ErrAPIKeyOwnerMismatch = errors.New("API key does not belong to user")
	ErrAPIKeyVerifyFailed  = errors.New("API key verification failed")

	// Startup negotiation errors. SSL/GSS encryption probes are length-8
	// frames with a magic version code; anything else of that shape is
	// rejected, and runaway clients are bounded by the round limit.
	ErrUnknownStartupMagic      = errors.New("unknown length-8 startup magic")
	ErrTooManyNegotiationRounds = errors.New("too many SSL/GSS negotiation rounds")

	// ErrStartupMessageTooLarge / ErrPasswordMessageTooLarge reject a
	// pre-auth frame whose declared length exceeds what the protocol allows.
	// The length is four attacker-controlled bytes on an unauthenticated
	// socket, so it has to be checked *before* it sizes an allocation.
	ErrStartupMessageTooLarge  = errors.New("startup message exceeds the maximum length")
	ErrPasswordMessageTooLarge = errors.New("password message exceeds the maximum length")
	// ErrMalformedMessageLength rejects a declared length that cannot even
	// cover its own 4-byte length field (including the negative values a
	// high bit in the first byte would otherwise produce).
	ErrMalformedMessageLength = errors.New("declared message length is malformed")

	// ErrCancelRequestHandled ends a connection that carried a CancelRequest.
	// Not a failure: a CancelRequest is a one-shot out-of-band signal on its
	// own TCP connection, and PostgreSQL closes it without a reply.
	ErrCancelRequestHandled = errors.New("cancel request handled")

	// errClientHungUp ends a session whose client closed its socket after
	// startup. Not a failure either: handleConnection logs it at DEBUG.
	errClientHungUp = errors.New("client disconnected")

	// errUpstreamClosed ends a session whose target closed the socket under it
	// (pg_terminate_backend, a failover, the target's idle timeout). Not a
	// dbbat failure: handleConnection logs it at WARN.
	errUpstreamClosed = errors.New("upstream closed the session")
)

// Upstream connect failures. The upstream login itself lives in
// internal/proxy/upstream (one implementation, shared with the connectivity
// check); these names are kept as aliases so callers and tests in this package
// — and anything outside it that already matched on them — keep working.
var (
	// ErrUpstreamAuthFailed is returned when the target refused the stored
	// database credentials.
	ErrUpstreamAuthFailed = upstream.ErrPostgresAuthFailed
	// ErrUpstreamTLSRequired is returned when the target refused TLS while
	// ssl_mode demanded it.
	ErrUpstreamTLSRequired = upstream.ErrPostgresTLSRequired
	// ErrUpstreamSSLResponse is returned when the target answered the
	// SSLRequest with neither 'S' nor 'N'.
	ErrUpstreamSSLResponse = upstream.ErrPostgresSSLResponse
)
