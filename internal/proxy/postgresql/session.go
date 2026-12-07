package postgresql

import (
	"bufio"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgproto3"

	"github.com/fclairamb/dbbat/internal/cache"
	"github.com/fclairamb/dbbat/internal/config"
	"github.com/fclairamb/dbbat/internal/dump"
	"github.com/fclairamb/dbbat/internal/proxy/shared"
	"github.com/fclairamb/dbbat/internal/proxy/upstream"
	"github.com/fclairamb/dbbat/internal/safe"
	"github.com/fclairamb/dbbat/internal/store"
)

// pendingQuery tracks a query that is currently being executed.
type pendingQuery struct {
	sql        string
	startTime  time.Time
	parameters *store.QueryParameters

	// syncEpoch is the client-leg message count (forwarded Syncs and simple
	// Queries) at the moment this query was queued, so the RFQ answering this
	// query's own batch is the syncEpoch+1-th one upstream sends. The upstream
	// leg's ReadyForQuery reconcile (see reconcilePendingQueries) finishes
	// every entry whose epoch is below its own ReadyForQuery count: such an
	// entry's batch is over by definition, so a missing terminator (an
	// upstream ErrorResponse discarding the rest of a batch, or any future gap
	// of the same kind) can never park the statement clock on a finished
	// statement again.
	syncEpoch uint64

	// Result capture state
	columnNames []string // From RowDescription
	columnOIDs  []uint32 // Type OIDs for decoding
	// resultFormats are the result format codes of the Bind that created the
	// portal (empty = all text, one = applies to every column), so binary
	// columns are decoded with their OID rather than read as text.
	resultFormats []int16
	// stmtName and portalName identify what the Execute runs, so a
	// RowDescription answering a Describe sent in the same batch can be
	// attributed to it.
	stmtName      string
	portalName    string
	capturedBytes int64 // Total bytes captured
	rowNumber     int   // Current row counter
	truncated     bool  // True if limits exceeded

	// rowSink streams captured rows to the shared batching writer instead of
	// holding the whole capture in RAM until the query ends. Created on the
	// first captured row (see ensureRowSink), which is also where the parent
	// queries row starts being inserted — query_rows.query_id is a foreign
	// key, so the parent has to exist before the first batch flushes.
	rowSink *shared.QuerySink

	// approvalUID is the uid of the row an approval hold already inserted for
	// this statement (uuid.Nil when no hold happened). Non-nil means the
	// completion path must UPDATE that row rather than INSERT a second one.
	approvalUID uuid.UUID
}

// preparedStatement tracks a prepared statement with its type information.
type preparedStatement struct {
	sql string
	// typeOIDs are the parameter types the *client* declared in Parse. Most
	// modern drivers (pgx included) leave this empty and let the server infer
	// the types.
	typeOIDs []uint32
	// resolvedOIDs are the parameter types the *server* reported in the
	// ParameterDescription answering a Describe('S'). They are the fallback
	// used to decode binary bind parameters when typeOIDs is empty.
	resolvedOIDs []uint32
}

// portalState tracks a portal with its bound parameters.
//
// The server binds a portal to its statement's plan at Bind and keeps it until
// the portal is closed: re-Parsing or closing the statement afterwards does not
// change what an Execute of the portal runs. So the statement is snapshotted
// here, at Bind, and Execute reads the snapshot, never preparedStatements.
type portalState struct {
	stmtName string
	// sql is the client's text of the statement the portal was bound from,
	// as it was at Bind.
	sql string
	// stmt is the statement the portal was bound from, nil when the Bind named
	// a statement dbbat did not know (stmtUnknown). Kept to tell whether the
	// name still means the same statement at Execute (see stmtColumns).
	stmt          *preparedStatement
	stmtUnknown   bool
	parameters    *store.QueryParameters
	resultFormats []int16
}

// columnMeta is the result column metadata a RowDescription carried.
type columnMeta struct {
	names []string
	oids  []uint32
}

// describeTarget is the object a pending Describe asked about, so the
// RowDescription (or NoData) answering it can be filed under the right name.
type describeTarget struct {
	portal bool
	name   string
	// epoch is the client sync epoch the Describe was sent in; entries from a
	// batch the upstream has closed (an error discarded the Describe) are
	// dropped at the ReadyForQuery.
	epoch uint64
}

// copyState tracks a COPY operation in progress.
type copyState struct {
	direction   string // "out" (COPY TO) or "in" (COPY FROM)
	format      byte   // 0=text, 1=binary
	columnNames []string
	dataChunks  [][]byte // Raw CopyData chunks
	totalBytes  int64
	truncated   bool
}

// extendedQueryState tracks state for Extended Query Protocol.
type extendedQueryState struct {
	// mu guards preparedStatements and pendingDescribes, which are touched from
	// both proxy goroutines: the client→upstream one on Parse/Bind/Execute/
	// Close/Describe, and the upstream→client one on ParameterDescription.
	mu                 sync.Mutex
	preparedStatements map[string]*preparedStatement // stmt name -> prepared statement
	portals            map[string]*portalState       // portal name -> portal state
	pendingQueries     []*pendingQuery               // Queue for multiple Execute before Sync
	// pendingDescribes is a FIFO of statement names for which the client sent
	// Describe('S', name) and the server has not yet answered with a
	// ParameterDescription. The server answers describes in order, so the head
	// of the queue names the statement the next ParameterDescription belongs to.
	pendingDescribes []string

	// describeQueue is the FIFO of every Describe (statement or portal) still
	// awaiting its RowDescription/NoData answer. stmtColumns and portalColumns
	// remember the answers, by statement and portal name, so a later Execute
	// whose upstream leg sends no RowDescription still gets column names and
	// type OIDs. All guarded by mu.
	describeQueue []describeTarget
	stmtColumns   map[string]*columnMeta
	portalColumns map[string]*columnMeta

	// errorUntilSync mirrors PostgreSQL's own extended-protocol error state:
	// once a message in a batch fails, every following message is discarded
	// until the client sends Sync. dbbat has to honor it for the statements
	// *it* refuses too — otherwise a refused Parse is followed by a Bind and an
	// Execute for a statement upstream never heard of, which both confuses
	// upstream and queues a phantom pendingQuery here that the next
	// CommandComplete would pop and log as a second row.
	//
	// Only ever touched from the client→upstream goroutine.
	errorUntilSync bool

	// txEnded is set when a read-only session has Executed a COMMIT/END/ROLLBACK
	// since the last Sync; any further Execute in the batch is refused. Only
	// touched from the client→upstream goroutine.
	txEnded bool
}

// Session represents a proxy session.
type Session struct {
	clientConn    net.Conn
	clientReader  *bufio.Reader // Buffered reader over clientConn so SSL detection can peek the first 4 bytes.
	upstreamConn  net.Conn
	store         *store.Store
	encryptionKey []byte
	logger        *slog.Logger
	ctx           context.Context //nolint:containedctx // Context is needed for the session lifecycle
	queryStorage  config.QueryStorageConfig
	dumpConfig    config.DumpConfig
	dumpWriter    *dump.Writer
	// dumpUploader ships the finished capture to blob storage when the
	// session ends. nil = local-only captures (the default).
	dumpUploader *dump.Uploader
	authCache    *cache.AuthCache
	// loginThrottle refuses password checks from a source in login backoff
	// and counts the failures (see shared.LoginThrottle). nil throttles nothing.
	loginThrottle *shared.LoginThrottle
	tlsConfig     *tls.Config // nil when TLS is disabled

	// Session state
	user     *store.User
	database *store.Server
	grant    *store.Grant
	// connectionUID is set only once CreateConnection has actually inserted
	// the row it names — uuid.Nil until then, which is what every dump/
	// close/record-write gate below tests for ("is there a row to write
	// against"). It is NOT what tags the upstream application_name: that
	// needs the uid before this row can possibly exist, so connectUpstream
	// uses connUID instead (below).
	connectionUID uuid.UUID
	// connUID is generated up front (store.NewConnectionUID), before
	// connectUpstream runs, so the upstream application_name can be tagged
	// with it (shared.BuildUpstreamName's "c=" field). CreateConnection
	// pins the row to this exact value (store.WithUID), so once it
	// succeeds connectionUID and connUID are the same value — but only
	// connectionUID's non-nil-ness means the row exists.
	connUID               uuid.UUID
	clientBackend         *pgproto3.Backend  // To communicate with client (we're the server)
	upstreamFrontend      *pgproto3.Frontend // To communicate with upstream (we're the client)
	authenticated         bool
	currentQuery          *pendingQuery           // Track query in progress for logging
	extendedState         *extendedQueryState     // State for Extended Query Protocol
	clientApplicationName string                  // application_name provided by the client
	copyState             *copyState              // Track COPY operation in progress
	upstreamTLS           bool                    // Whether the proxy→upstream leg ended up encrypted
	guard                 *shared.LimitGuard      // Mid-stream time/bandwidth limit enforcement
	revocation            *cache.RevocationHandle // Signaled when this session's grant is revoked mid-flight
	usage                 *cache.UsageHandle      // This session's share of its grant's quota consumption (nil: no quota)
	liveSession           *cache.SessionHandle    // Signaled when an admin ends *this* session (POST /connections/{uid}/terminate)

	// queryTagging is this session's tagging decision, taken once at auth:
	// the queryTaggingResolver's store-over-env answer when a resolver is
	// installed, otherwise the server's DBB_QUERY_TAGGING default. queryTag
	// is the tagger built from it at auth. The tagger's zero value is inert,
	// so every call site is unconditional and the disabled path changes
	// nothing.
	queryTagging         bool
	queryTaggingResolver *shared.QueryTaggingResolver
	queryTag             shared.QueryTagger

	// statementTimeouts resolves the instance-wide per-statement limit;
	// statementLimit is this session's resolved value (0 = no limit), stamped
	// at auth from the grant definition and the instance default;
	// statementClock marks the oldest statement currently executing upstream.
	statementTimeouts *shared.StatementTimeoutResolver
	statementLimit    time.Duration
	statementClock    shared.StatementClock

	// preAuthTimeout bounds SSL negotiation, startup and authentication
	// together. Zero means shared.PreAuthTimeout.
	preAuthTimeout time.Duration

	// queuedSimpleQueries holds the simple Queries a pipelining client sent
	// while currentQuery was still waiting for its ReadyForQuery, oldest
	// first. currentQuery is always the oldest staged simple Query; each one
	// moves up when the one before it completes (completeSimpleQuery).
	// Guarded by bookMu.
	queuedSimpleQueries []*pendingQuery

	// clientSyncEpoch counts the client messages that each earn exactly one
	// upstream ReadyForQuery: every forwarded Sync and every forwarded simple
	// Query. Each pendingQuery stamps it when queued, so the RFQ answering
	// that query's batch is the syncEpoch+1-th one. The upstream leg keeps its
	// own ReadyForQuery count (upstreamReadyEpoch) — it cannot read this one
	// at RFQ time, because a pipelined client has already earned further RFQs
	// by then — and the reconcile compares the two. Guarded by bookMu, which
	// every writer already holds.
	clientSyncEpoch uint64

	// upstreamReadyEpoch counts the ReadyForQuery messages the upstream leg
	// has relayed. Each answers exactly one client-side message, so a pending
	// entry whose syncEpoch is below this count belongs to a batch that is
	// already over — see reconcilePendingQueries. Bumped and read only under
	// bookMu, inside the upstream leg's message switch.
	upstreamReadyEpoch uint64

	// upstreamCaughtUp is signaled, under bookMu, each time upstreamReadyEpoch
	// moves and when the upstream leg ends; upstreamRelayEnded records the
	// latter. A read_only session waits on it before forwarding the next batch
	// — see awaitUpstreamCaughtUp. Nil until proxyMessages starts the relays.
	upstreamCaughtUp   *sync.Cond
	upstreamRelayEnded bool

	// upstreamKey is the cancellation key the *upstream server* issued for
	// this session's backend. dbbat forwards it to the client verbatim, so it
	// is also what a client CancelRequest carries — but this copy is what the
	// watchdog uses to cancel a runaway statement from dbbat's own side, on a
	// fresh connection through the same dial path.
	upstreamKey *pgproto3.BackendKeyData

	// termination records why dbbat ended this session, when dbbat is what
	// ended it. Written once by the watchdog, read by cleanup to stamp the
	// connection row and the audit entry. Its own mutex: the watchdog writes
	// it from a third goroutine, outside both relay legs and outside bookMu.
	terminationMu sync.Mutex
	termination   store.Termination

	// watched sits below the counting conn (and below TLS) so an approval
	// hold can keep reading the client socket while the session goroutine is
	// blocked on a human. Without it a client FIN would go unnoticed and the
	// hold — which has no timeout by design — would never end.
	watched *shared.WatchedConn

	// approvalDeps/approvalGate implement pattern-triggered approval holds.
	// The gate is built once the grant is known; before that it is inert.
	approvalDeps shared.ApprovalDeps
	approvalGate *shared.ApprovalGate

	// stream publishes this session's queries and lifecycle to the live
	// event stream. Best-effort and non-blocking, always.
	stream *shared.StreamPublisher

	// heldQueryUID is the uid of the statement currently parked on a human,
	// uuid.Nil when nothing is parked. Read by the out-of-band CancelRequest
	// path, which arrives on a different TCP connection entirely.
	heldMu       sync.Mutex
	heldQueryUID uuid.UUID

	// bookMu guards the per-session query bookkeeping: currentQuery,
	// extendedState.pendingQueries, copyState, lastBytesSnapshot, and the
	// in-session grant counters (QueryCount / BytesTransferred).
	//
	// All of it is touched by both relay goroutines. proxyClientToUpstream
	// starts queries (handleQuery, handleExecute) and counts refusals against
	// the quota; proxyUpstreamToClient pops the pending queue, captures rows,
	// tracks COPY state, completes the query on ReadyForQuery, and reads
	// currentQuery once per forwarded message for the mid-stream limit check
	// (enforceStreamLimits). That last pair is a live data race the detector
	// reports on the first integration test that runs a simple query — see
	// specs/todos/2026-08-11-10-race-detector-on-the-integration-suites.md.
	//
	// Same convention as the Oracle proxy's trackerMu: a per-concern lock, not
	// a session-wide one. The upstream leg takes it once around its message
	// switch (no I/O in there); the client leg takes it in explicit book()
	// steps, with the approval hold deliberately outside them — a hold has no
	// timeout, and holding this across one would park the response leg on a
	// human. It nests *above* extendedState.mu, never below.
	bookMu sync.Mutex

	// cancels routes PostgreSQL CancelRequests (separate TCP connection) back
	// to the session that owns the BackendKeyData they carry.
	cancels     *cancelRegistry
	cancelKeyMu sync.Mutex
	cancelKey   *cancelKey

	// Wire-level byte counters for the client-facing socket. Reads count as
	// bytes-from-client (queries the client sent), writes count as
	// bytes-to-client (responses the proxy returned). Together they capture
	// every byte the proxy exchanged with the client during the session
	// — including framing, auth, and error packets — which is the basis for
	// accurate bytes_transferred quotas. Atomics because the read and write
	// halves are driven by separate goroutines (proxyClientToUpstream and
	// proxyUpstreamToClient).
	bytesFromClient *atomic.Int64
	bytesToClient   *atomic.Int64

	// rowWriter batches captured result rows off the data path. Shared with
	// every other session and protocol in the process.
	rowWriter *shared.RowWriter

	// lastBytesSnapshot is the cumulative client-side byte count at the end
	// of the previous query. Per-query bytes = current cumulative - snapshot.
	// Only mutated from the upstream→client goroutine where logQuery runs,
	// so no atomic needed.
	lastBytesSnapshot int64

	// persists counts the query records still being written in the
	// background (persistQueryAsync), so cleanup can let them land before it
	// closes the connection row. See teardown.go.
	persists persistTracker
}

// NewSession creates a new session.
func NewSession(
	clientConn net.Conn,
	dataStore *store.Store,
	encryptionKey []byte,
	logger *slog.Logger,
	ctx context.Context, //nolint:revive // Context parameter order is intentional for this factory
	queryStorage config.QueryStorageConfig,
	dumpConfig config.DumpConfig,
	authCache *cache.AuthCache,
	tlsConfig *tls.Config,
	rowWriter *shared.RowWriter,
) *Session {
	bytesFromClient := &atomic.Int64{}
	bytesToClient := &atomic.Int64{}
	// Wrap before constructing the buffered reader so every byte the
	// pgproto3 backend reads is counted. The TLS upgrade in handleSSLRequest
	// reassigns clientConn to a tls.Conn that wraps this CountingConn, so
	// encrypted bytes still flow through the counter post-upgrade.
	//
	// WatchedConn goes *under* the counter (and therefore under any later TLS
	// upgrade) so a parked hold reads raw transport bytes it never has to
	// decrypt, and so replayed bytes are counted exactly once, on replay.
	watched := shared.NewWatchedConn(clientConn)
	counted := shared.NewCountingConn(watched, bytesFromClient, bytesToClient)

	// Without keepalive, a hard-killed client or a dead network path never
	// produces a FIN, and "held until the client disconnects" silently means
	// "held forever".
	_ = shared.EnableClientKeepAlive(clientConn)

	return &Session{
		watched:         watched,
		clientConn:      counted,
		clientReader:    bufio.NewReader(counted),
		store:           dataStore,
		encryptionKey:   encryptionKey,
		logger:          logger,
		ctx:             ctx,
		queryStorage:    queryStorage,
		dumpConfig:      dumpConfig,
		authCache:       authCache,
		tlsConfig:       tlsConfig,
		rowWriter:       rowWriter,
		bytesFromClient: bytesFromClient,
		bytesToClient:   bytesToClient,
		connUID:         store.NewConnectionUID(),
		extendedState: &extendedQueryState{
			preparedStatements: make(map[string]*preparedStatement),
			portals:            make(map[string]*portalState),
		},
	}
}

// Run runs the session.
func (s *Session) Run() error {
	defer s.cleanup()

	// Nothing below may wait on an unauthenticated client for longer than the
	// pre-auth window: a socket that says nothing would otherwise hold this
	// goroutine and its descriptor forever. Lifted once authenticate succeeds.
	if err := shared.ArmPreAuthDeadline(s.clientConn, s.preAuthTimeout); err != nil {
		return fmt.Errorf("set pre-auth deadline: %w", err)
	}

	// Negotiate TLS before constructing the backend — wrapping clientConn
	// after the backend is built would leave the backend reading from the
	// plaintext side.
	if err := s.negotiateSSL(); err != nil {
		return fmt.Errorf("SSL negotiation failed: %w", err)
	}

	// Create backend for client (we're the server to the client). Read side
	// uses the buffered reader so any bytes peeked during negotiation are
	// still in scope.
	s.clientBackend = pgproto3.NewBackend(s.clientReader, s.clientConn)

	// Authenticate
	if err := s.authenticate(); err != nil {
		return fmt.Errorf("authentication failed: %w", err)
	}

	// The client is authenticated: an established session may sit idle for as
	// long as it likes. The upstream dial below carries its own timeout.
	if err := shared.ClearPreAuthDeadline(s.clientConn); err != nil {
		return fmt.Errorf("clear pre-auth deadline: %w", err)
	}

	// Connect to upstream (this creates s.upstreamFrontend)
	if err := s.connectUpstream(); err != nil {
		return fmt.Errorf("upstream connection failed: %w", err)
	}

	// Create connection record
	sourceIP := store.ExtractSourceIP(s.clientConn.RemoteAddr())

	// s.grant is always set here: authenticate() returns an error (aborting
	// Run before this point) whenever GetActiveGrant fails.
	//
	// WithUID pins the row to s.connUID, generated in NewSession before
	// connectUpstream ran — the upstream application_name is already tagged
	// with it by the time this insert happens.
	conn, err := s.store.CreateConnection(s.ctx, s.user.UID, s.database.UID, sourceIP,
		store.WithUID(s.connUID), store.WithUpstreamTLS(s.upstreamTLS), store.WithGrantUID(s.grant.UID))
	if err != nil {
		s.logger.ErrorContext(s.ctx, "failed to create connection record", slog.Any("error", err))
	} else {
		s.connectionUID = conn.UID
	}

	s.logger = s.logger.With("connection_uid", s.connectionUID)

	// Initialize dump writer if configured
	if s.dumpConfig.Dir != "" && s.connectionUID != uuid.Nil {
		dumpPath := filepath.Join(s.dumpConfig.Dir, s.connectionUID.String()+dump.FileExt)

		dw, err := dump.NewWriter(dumpPath, dump.Header{
			SessionID: s.connectionUID.String(),
			Protocol:  dump.ProtocolPostgreSQL,
			StartTime: time.Now(),
			Connection: map[string]any{
				"database":      s.database.DatabaseName,
				"user":          s.user.Username,
				"upstream_addr": net.JoinHostPort(s.database.Host, fmt.Sprintf("%d", s.database.Port)),
			},
		}, s.dumpConfig.MaxSize)
		if err != nil {
			s.logger.WarnContext(s.ctx, "failed to create dump writer", slog.Any("error", err))
		} else {
			s.dumpWriter = dw
			s.attachDumpTaps(dw)
		}
	}

	// Proxy messages
	return s.proxyMessages()
}

// attachDumpTaps installs the capture's two recording points on the client leg
// — one per direction, and only one, so no frame is recorded twice and none can
// bypass them.
//
// **server→client** is a write tap on s.clientConn itself. It has to be the
// conn rather than the pgproto3 backend, because the backend is not the only
// writer: sendQueryError (every read_only / block_ddl / block_copy / quota
// refusal) and abortStream (the mid-stream limit) encode an ErrorResponse and
// write it to the socket directly. Tapping only the backend — which is what
// this used to do — left every frame dbbat synthesizes out of the capture, so a
// capture of a refused query showed the query and then silence, reading as a
// dropped connection rather than as an enforced control.
//
// **client→server** taps s.clientReader, not the socket under it. The buffered
// reader is built before the capture exists and may already hold bytes the
// client pipelined behind its startup packet; wrapping the socket would strand
// them, and rebuilding the buffer would discard them. Every post-capture client
// read goes through the backend, so this is the whole inbound path — and it
// records the client's message before the grant is consulted, which is what
// keeps a *blocked* query in the capture even though it never reached the
// upstream.
//
// Both taps sit **above** TLS: negotiateSSL runs at the top of Run and has
// already replaced s.clientConn with the *tls.Conn by the time this runs, so
// what is captured is plaintext PostgreSQL protocol on both legs, never TLS
// records. TestAttachDumpTaps_RecordsPlaintextAboveTLS pins that: it runs the
// real negotiation with a real TLS client and asserts each direction's marker
// is legible in the capture and absent from the raw socket.
//
// The upstream connection is deliberately not tapped. It was, and every relayed
// frame was recorded twice — read off the client, then written to the upstream,
// both tagged client→server (and the mirror image on the way back) — which
// reads as the client having sent each query twice. It carries nothing the
// client leg does not: dbbat's own upstream statements (setSessionReadOnly) run
// before this point.
func (s *Session) attachDumpTaps(dw *dump.Writer) {
	s.clientConn = dump.NewWriteTapConn(s.clientConn, dw, dump.DirServerToClient)
	s.clientBackend = pgproto3.NewBackend(
		dump.NewTapReader(s.clientReader, dw, dump.DirClientToServer),
		s.clientConn,
	)
}

// Names the per-session goroutines report themselves under when one of them
// panics. Log labels, not identifiers.
const (
	relayNameClientToUpstream = "postgresql client→upstream"
	relayNameUpstreamToClient = "postgresql upstream→client"
	relayNameWatchdog         = "postgresql limit watchdog"

	// The detached store writes. Each is named after what it writes, because
	// that is the only thing the log line can usefully say: these goroutines
	// outlive the call that spawned them, so the recover on handleConnection
	// never sees them and nothing else records which write died.
	goroutineNameCaptureRecord = "postgresql query record for result capture"
	goroutineNameQueryRecord   = "postgresql query record"
)

// proxyMessages proxies messages between client and upstream.
func (s *Session) proxyMessages() error {
	// Register this live session against its grant so an admin revoke can
	// signal it (block the next query + tear it down) instead of waiting for a
	// reconnect. s.grant is always set here (authentication requires a grant);
	// deregistered in cleanup.
	s.revocation = s.store.Revocations().Register(s.grant.UID)

	// And register it by connection uid, which is the only identifier an admin
	// has: that is what POST /connections/{uid}/terminate — and the poller
	// relaying such a request from another replica — signals.
	s.liveSession = s.store.Sessions().Register(s.connectionUID)

	// And add it to its grant's shared consumption reading, so the grant's
	// quotas are one budget across all its sessions. Released in cleanup.
	s.usage = shared.RegisterGrantUsage(s.store.Usage(), s.grant, s.bytesFromClient, s.bytesToClient)
	s.usage.SetConnection(s.connectionUID)

	// Build the limit guard once the grant is known, then run a watchdog that
	// tears the session down if a limit is crossed (or the grant is revoked)
	// while a query is blocked producing no traffic (the inline check in
	// proxyUpstreamToClient handles the actively-streaming case with a clean
	// error frame).
	s.guard = shared.NewLimitGuard(s.grant, s.bytesFromClient, s.bytesToClient).
		WithRevocation(s.revocation.Flag()).
		WithUsage(s.usage).
		WithTermination(s.liveSession).
		WithStatementTimeout(s.statementLimit, shared.StatementTimeoutGrace, &s.statementClock)

	// The approval gate compiles the grant's patterns once, here, so the
	// per-statement cost of the (overwhelmingly common) no-pattern case is a
	// single nil check on the hot path.
	s.approvalGate = shared.NewApprovalGate(
		s.approvalDeps, shared.ApprovalDialectPostgres, s.grant, s.connectionUID, s.user, s.database.Name,
	)
	s.stream = shared.NewStreamPublisher(s.approvalDeps, s.connectionUID, s.user, s.database.Name).
		WithApprovals(s.approvalGate)
	s.stream.Connection(s.ctx, shared.ConnectionOpened)

	watchCtx, cancelWatch := context.WithCancel(s.ctx)
	defer cancelWatch()

	// RunWatchdog, not RunGuarded: a watchdog that merely survives its own panic
	// leaves the session running with nothing enforcing its expiry, quota or
	// revocation. The teardown is what onLimitViolation does — close both conns,
	// which ends whichever relay is parked on them.
	go safe.RunWatchdog(watchCtx, s.logger, relayNameWatchdog, func() {
		s.guard.Watch(watchCtx, shared.DefaultLimitPollInterval, s.onLimitViolation)
	}, s.closeConns)

	s.upstreamCaughtUp = sync.NewCond(&s.bookMu)

	// Channel to receive errors from goroutines
	errChan := make(chan error, 2)

	// Both legs run under safe.RunRelay: a panic on a relay goroutine is not
	// caught by any recover on the goroutine that started it, so without this it
	// ends the *process* — every live session, of every user, on every database.
	// RunRelay turns it into an error on errChan instead, which is what makes the
	// session tear down the ordinary way. errChan is buffered at 2, so the send
	// cannot block even though only the first is read.
	go func() {
		errChan <- safe.RunRelay(s.ctx, s.logger, relayNameClientToUpstream, s.proxyClientToUpstream)
	}()

	go func() {
		errChan <- safe.RunRelay(s.ctx, s.logger, relayNameUpstreamToClient, s.proxyUpstreamToClient)
	}()

	// Wait for either direction to close or error
	err := <-errChan

	// One leg is gone; end the other one, and give it a bounded moment to
	// get out of the bookkeeping before the teardown completes whatever is
	// still in flight. See teardown.go.
	s.finishRelays(err, errChan)

	return err
}

// onLimitViolation is invoked by the limit watchdog when a time/bandwidth limit
// is crossed. It force-closes both conns, unblocking whichever relay goroutine
// is parked in a Read/Write so the session tears down. The idle case (a query
// blocked without producing traffic) can only be terminated this way — there is
// no message boundary at which to inject a clean ErrorResponse.
func (s *Session) onLimitViolation(err error) {
	s.logger.WarnContext(s.ctx, "terminating session: limit crossed mid-stream",
		slog.Any("error", err))

	s.noteTermination(err)

	// Cancel upstream *before* closing the sockets. Closing them is not
	// enough on PostgreSQL: a backend in a long sequential scan does not
	// notice a dead client until it next tries to send, and
	// client_connection_check_interval defaults to 0, so it never checks — the
	// scan runs to completion, which is precisely the load this exists to
	// stop. It also runs before the bookkeeping walk below: the cancel gates
	// on the statement clock, which that walk clears once it has completed
	// every in-flight row.
	s.cancelUpstreamStatement()

	// Complete the in-flight statement's row before the sockets go: once they
	// are closed the relays unwind and nothing else knows which statement was
	// running.
	s.persistTerminatedQuery(s.recordedTermination())

	s.closeConns()
}

// noteTermination records why dbbat is ending this session, for the connection
// row, the audit entry and the stream event cleanup writes. First writer wins:
// a second violation observed during teardown must not overwrite the reason
// that actually caused it.
func (s *Session) noteTermination(err error) {
	t := shared.TerminationFor(err, s.guard, s.inFlightQueryUID())
	if !t.Set() {
		return
	}

	s.terminationMu.Lock()
	defer s.terminationMu.Unlock()

	if !s.termination.Set() {
		s.termination = t
	}
}

// recordedTermination returns the termination reason, if any.
func (s *Session) recordedTermination() store.Termination {
	s.terminationMu.Lock()
	defer s.terminationMu.Unlock()

	return s.termination
}

// inFlightQueryUID is the uid of the statement currently running upstream, when
// one is already persisted (an approval hold or a started result capture gave
// it a uid). uuid.Nil otherwise — most statements are only inserted when they
// finish, and a terminated one never does.
//
// The oldest in-flight entry, not the newest: this is what the watchdog
// measures, so the termination record, the audit entry and the notification
// must all name the statement whose duration was measured.
func (s *Session) inFlightQueryUID() uuid.UUID {
	s.bookMu.Lock()
	defer s.bookMu.Unlock()

	q := s.oldestPendingQuery()
	if q == nil {
		return uuid.Nil
	}

	return q.approvalUID
}

// cancelUpstreamStatement sends a PostgreSQL CancelRequest for this session's
// upstream backend, on a fresh connection through the same dial path (SSH
// bastion / Kubernetes tunnel included). Best effort with a short deadline: it
// runs on the watchdog goroutine, immediately before the sockets are closed, so
// it must never be what delays the teardown.
func (s *Session) cancelUpstreamStatement() {
	if s.upstreamKey == nil || s.database == nil {
		return
	}

	if !s.statementClock.Running() {
		// Nothing is executing upstream; the socket close is the whole
		// teardown and a cancel would name a backend that is already idle.
		return
	}

	err := upstream.CancelPostgres(s.ctx, s.dialUpstream, s.database.SSLMode, s.database.Host, s.upstreamKey)
	if err != nil {
		s.logger.WarnContext(s.ctx, "failed to cancel the upstream statement",
			slog.Any("error", err))

		return
	}

	s.logger.InfoContext(s.ctx, "canceled the upstream statement",
		slog.String("database", s.database.Name))
}

// refreshStatementClock points the session's statement clock at the oldest
// statement still executing upstream, or clears it when none is.
//
// Recomputed from the bookkeeping rather than incremented and decremented: the
// extended protocol can have several statements in flight at once, and the
// oldest is the one the limit is about. A later statement must never reset the
// clock and hide an older one that is already over.
//
// Callers hold bookMu.
func (s *Session) refreshStatementClock() {
	oldest := time.Time{}

	if s.currentQuery != nil {
		oldest = s.currentQuery.startTime
	}

	if s.extendedState == nil {
		s.statementClock.Rearm(oldest)

		return
	}

	for _, q := range s.extendedState.pendingQueries {
		if q == nil {
			continue
		}

		if oldest.IsZero() || q.startTime.Before(oldest) {
			oldest = q.startTime
		}
	}

	s.statementClock.Rearm(oldest)
}

// closeConns drops both sockets, which is how a session is ended from outside
// its relays: whichever leg is parked in a Read or Write returns, and
// proxyMessages runs its cleanup. Split out of onLimitViolation so the
// watchdog's panic guard can perform the same teardown without re-entering
// whatever panicked.
//
// Safe to call twice, and safe concurrently with a blocked Read/Write.
func (s *Session) closeConns() {
	if s.upstreamConn != nil {
		_ = s.upstreamConn.Close()
	}

	if s.clientConn != nil {
		_ = s.clientConn.Close()
	}
}

// proxyClientToUpstream proxies messages from client to upstream.
func (s *Session) proxyClientToUpstream() error {
	for {
		msg, err := s.clientBackend.Receive()
		if err != nil {
			// pgproto3 reports a FIN at a message boundary as io.ErrUnexpectedEOF
			// (translateEOFtoErrUnexpectedEOF), so a plain io.EOF never reaches
			// here: a client that simply closes its socket without a Terminate —
			// most connection pools do — looks exactly like one that stopped
			// mid-frame. Either way the client is gone and nothing on our side
			// failed; on Stonal's deployment it was ~2000 "Session error" lines a
			// day.
			if errors.Is(err, io.ErrUnexpectedEOF) || shared.IsClientHangup(err) {
				return fmt.Errorf("%w: %w", errClientHungUp, err)
			}

			return fmt.Errorf("failed to receive from client: %w", err)
		}

		// DEBUG, never INFO: the message carries the statement text (and a Bind
		// its parameter values), which belongs in the audited queries table, not
		// in the process log shipped to a log aggregator.
		s.logger.DebugContext(s.ctx, "received message from client", slog.Any("message", msg))

		if !s.awaitUpstreamCaughtUp(msg) {
			return nil
		}

		// A batch dbbat already failed is dead until Sync — see
		// extendedQueryState.errorUntilSync.
		if s.discardUntilSync(msg) {
			continue
		}

		if interceptErr := s.interceptClientMessage(msg); interceptErr != nil {
			s.answerRefusal(msg, interceptErr)

			continue
		}

		// Forward message to upstream
		s.upstreamFrontend.Send(msg)

		if err := s.upstreamFrontend.Flush(); err != nil {
			return fmt.Errorf("failed to send to upstream: %w", err)
		}
	}
}

// awaitUpstreamCaughtUp holds a read_only session's next message until
// upstream has answered everything already forwarded, and reports false when
// the upstream leg ended while it waited.
//
// The read-only pin is guarded after the fact by readOnlyPinLost, which reads
// the ParameterStatus upstream sends ahead of the ReadyForQuery that ends the
// statement that dropped it. A client that pipelines its next batch behind that
// statement would already have it in the upstream's socket buffer by then, and
// the backend runs it — in a transaction the pin no longer covers — whatever
// dbbat does with the socket afterwards. Not forwarding it until the previous
// batch is answered puts the tripwire ahead of it.
//
// COPY sub-protocol messages are never held: they belong to the statement in
// flight. Neither is Terminate, which ends the session either way.
func (s *Session) awaitUpstreamCaughtUp(msg pgproto3.FrontendMessage) bool {
	if s.upstreamCaughtUp == nil || s.grant == nil || !s.grant.IsReadOnly() {
		return true
	}

	switch msg.(type) {
	case *pgproto3.CopyData, *pgproto3.CopyDone, *pgproto3.CopyFail, *pgproto3.Terminate:
		return true
	}

	s.bookMu.Lock()
	defer s.bookMu.Unlock()

	for s.clientSyncEpoch > s.upstreamReadyEpoch && !s.upstreamRelayEnded {
		s.upstreamCaughtUp.Wait()
	}

	return !s.upstreamRelayEnded
}

// noteUpstreamReady counts one relayed ReadyForQuery and wakes a client leg
// waiting in awaitUpstreamCaughtUp.
//
// Callers hold bookMu (see proxyUpstreamToClient).
func (s *Session) noteUpstreamReady() {
	s.upstreamReadyEpoch++

	if s.upstreamCaughtUp != nil {
		s.upstreamCaughtUp.Broadcast()
	}
}

// markUpstreamRelayEnded releases a client leg parked in awaitUpstreamCaughtUp
// once no ReadyForQuery can come any more.
func (s *Session) markUpstreamRelayEnded() {
	if s.upstreamCaughtUp == nil {
		return
	}

	s.bookMu.Lock()
	defer s.bookMu.Unlock()

	s.upstreamRelayEnded = true
	s.upstreamCaughtUp.Broadcast()
}

// interceptClientMessage runs one client message through the gate for its
// protocol. A non-nil result means the message must not be forwarded and the
// client is owed a refusal.
func (s *Session) interceptClientMessage(msg pgproto3.FrontendMessage) error {
	switch m := msg.(type) {
	case *pgproto3.Query:
		if err := s.handleQuery(m); err != nil {
			return err
		}

		// A forwarded simple Query earns exactly one upstream ReadyForQuery.
		// A refused one never gets here (the refusal returns first), so it is
		// not counted — dbbat answers it itself and upstream never hears of
		// it, so upstream owes no ReadyForQuery either.
		return s.book(func() error {
			s.clientSyncEpoch++

			return nil
		})
	case *pgproto3.Sync:
		// A forwarded Sync earns exactly one upstream ReadyForQuery. A Sync
		// from a refused batch is forwarded too (discardUntilSync), so it
		// still counts — upstream does answer it.
		s.extendedState.txEnded = false

		return s.book(func() error {
			s.clientSyncEpoch++

			return nil
		})
	case *pgproto3.FunctionCall:
		return s.book(func() error {
			return s.refuse(fmt.Sprintf("-- fast-path function call, function OID %d", m.Function),
				nil, ErrFunctionCallNotAllowed)
		})
	case *pgproto3.Parse:
		return s.handleParse(m)
	case *pgproto3.Bind:
		s.handleBind(m)
	case *pgproto3.Execute:
		return s.handleExecute(m)
	case *pgproto3.Describe:
		s.handleDescribe(m)
	case *pgproto3.Close:
		s.handleClose(m)
	case *pgproto3.CopyData:
		// Client sending COPY data to server (COPY FROM). copyState is created
		// and cleared by the *upstream* leg, so every touch of it is booked.
		return s.book(func() error {
			if s.copyState != nil && s.copyState.direction == "in" {
				s.captureCopyData(m.Data)
			}

			return nil
		})
	case *pgproto3.CopyDone:
		// Client finished sending COPY data
		return s.book(func() error {
			if s.copyState != nil && s.copyState.direction == "in" {
				s.logger.InfoContext(s.ctx, "COPY IN done (from client)",
					slog.Int64("total_bytes", s.copyState.totalBytes), slog.Bool("truncated", s.copyState.truncated))
			}

			return nil
		})
	case *pgproto3.CopyFail:
		// Client aborted COPY
		return s.book(func() error {
			if s.copyState != nil {
				s.logger.WarnContext(s.ctx, "COPY failed", slog.String("message", m.Message))
				s.copyState = nil
			}

			return nil
		})
	}

	return nil
}

// book runs one bookkeeping step under bookMu.
//
// The client leg's way of taking the lock. Unlike the upstream leg — which
// holds it across its whole message switch — the client leg must not hold it
// across an approval hold, so a statement handler is two book() steps with
// holdIfNeeded between them. Everything called from inside fn assumes the lock
// is held and must never take it again.
func (s *Session) book(fn func() error) error {
	s.bookMu.Lock()
	defer s.bookMu.Unlock()

	return fn()
}

// answerRefusal tells the client dbbat will not forward the message it just
// sent.
//
// A refusal inside an extended-query batch follows the protocol's error rule:
// ErrorResponse now, the rest of the batch discarded, and ReadyForQuery only
// once the client's Sync has been through upstream. The simple-query path owns
// its whole exchange, so it gets the ReadyForQuery straight away.
func (s *Session) answerRefusal(msg pgproto3.FrontendMessage, refusal error) {
	extended := isExtendedQueryMessage(msg)
	if extended {
		s.extendedState.errorUntilSync = true
	}

	s.sendQueryError(refusal, !extended)
}

// isExtendedQueryMessage reports whether a client message belongs to the
// extended query protocol, i.e. whether refusing it puts the connection into
// the "discard until Sync" error state rather than ending an exchange.
func isExtendedQueryMessage(msg pgproto3.FrontendMessage) bool {
	switch msg.(type) {
	case *pgproto3.Parse, *pgproto3.Bind, *pgproto3.Describe, *pgproto3.Execute, *pgproto3.Close:
		return true
	default:
		return false
	}
}

// discardUntilSync drops the remainder of an extended-query batch dbbat has
// already failed, and reports whether the message was swallowed.
//
// Sync itself is *forwarded*: upstream answers every Sync with a
// ReadyForQuery, which is the frame the client is waiting for, and forwarding
// it also resynchronises an upstream that did see earlier messages of the same
// batch. Anything that is not an extended-query message (a simple Query, a
// Terminate) ends the error state and is handled normally.
func (s *Session) discardUntilSync(msg pgproto3.FrontendMessage) bool {
	if !s.extendedState.errorUntilSync {
		return false
	}

	switch msg.(type) {
	case *pgproto3.Parse, *pgproto3.Bind, *pgproto3.Describe, *pgproto3.Execute,
		*pgproto3.Close, *pgproto3.Flush, *pgproto3.CopyData, *pgproto3.CopyDone, *pgproto3.CopyFail:
		s.logger.DebugContext(s.ctx, "discarding message from a refused extended-query batch",
			slog.Any("message", msg))

		return true
	default:
		// Sync (and anything else) clears the error state.
		s.extendedState.errorUntilSync = false

		return false
	}
}

// sendQueryError sends a query error to the client. ready adds the trailing
// ReadyForQuery: correct for the simple query protocol, wrong for the extended
// one, where ReadyForQuery is owed to the client's Sync and nothing else.
func (s *Session) sendQueryError(queryErr error, ready bool) {
	errMsg := &pgproto3.ErrorResponse{
		Severity: "ERROR",
		Code:     "42000",
		Message:  queryErr.Error(),
	}

	errBuf, encodeErr := errMsg.Encode(nil)
	if encodeErr != nil {
		s.logger.ErrorContext(s.ctx, "failed to encode error message", slog.Any("error", encodeErr))

		return
	}

	if _, err := s.clientConn.Write(errBuf); err != nil {
		s.logger.ErrorContext(s.ctx, "failed to write error to client", slog.Any("error", err))

		return
	}

	if !ready {
		return
	}

	readyMsg := &pgproto3.ReadyForQuery{TxStatus: 'I'}

	readyBuf, encodeErr := readyMsg.Encode(nil)
	if encodeErr != nil {
		s.logger.ErrorContext(s.ctx, "failed to encode ready message", slog.Any("error", encodeErr))

		return
	}

	if _, err := s.clientConn.Write(readyBuf); err != nil {
		s.logger.ErrorContext(s.ctx, "failed to write ready to client", slog.Any("error", err))
	}
}

// getCurrentPendingQuery returns the statement the upstream is answering right
// now: the one that receives RowDescription and DataRow, and the one an Execute
// terminator completes.
//
// The upstream answers strictly in the order the client sent, so under the
// extended protocol that is the *head* of pendingQueries, never the tail. With
// two Executes before one Sync (a pgx Batch, a JDBC batch), taking the tail put
// the first statement's rows under the second statement's SQL and vice versa,
// and the query history then showed one statement's rows under another's text —
// sealed into the captured-row chain, so audit verify could not notice.
//
// A staged simple Query (currentQuery) is answered after every queued Execute
// sent before it: the head wins unless the simple Query was sent first, which
// its lower syncEpoch says (a Query bumps the epoch, so an Execute queued after
// it carries a higher one; an Execute queued before it in the same batch
// carries the same one).
//
// Callers hold bookMu.
func (s *Session) getCurrentPendingQuery() *pendingQuery {
	// extendedState is nil in the unit contexts that drive a session without
	// running its startup, and the watchdog reaches this from a third
	// goroutine, so the nil check is not theoretical.
	head := s.pendingHead()

	if head != nil && (s.currentQuery == nil || head.syncEpoch <= s.currentQuery.syncEpoch) {
		return head
	}

	return s.currentQuery
}

// pendingHead returns the oldest queued extended-protocol Execute, or nil.
//
// Callers hold bookMu.
func (s *Session) pendingHead() *pendingQuery {
	if s.extendedState == nil || len(s.extendedState.pendingQueries) == 0 {
		return nil
	}

	return s.extendedState.pendingQueries[0]
}

// finishAnsweredExecute completes the extended-protocol statement an Execute
// terminator belongs to, right away, with its own rows affected, error and
// duration, and drops it from the queue. It is the one completion all four
// terminators share: an Execute ends with exactly one of CommandComplete,
// ErrorResponse, EmptyQueryResponse or PortalSuspended, and missing the last
// two used to park every paged grid and every empty statement on a stale queue
// entry.
//
// Completing at the terminator, rather than parking the entry until the
// ReadyForQuery, is what keeps a pipelined batch apart: parking promoted each
// terminated entry into currentQuery, where the next statement's rows landed
// on it and the next terminator overwrote it without completing it.
//
// Bytes are attributed per terminator: the wire-level diff since the previous
// completion. A batch's client bytes all arrive before its first answer, so
// they land on its first statement; each later statement carries its own
// answer, and the framing after the last terminator (the ReadyForQuery) rides
// on the next statement, exactly as it does on the simple-query path.
//
// Reports false when the answered statement is not a queued Execute — a simple
// Query, whose terminators the ReadyForQuery completes, or nothing at all.
//
// Callers hold bookMu (see proxyUpstreamToClient).
func (s *Session) finishAnsweredExecute(rowsAffected *int64, queryError *string) bool {
	head := s.pendingHead()
	if head == nil || s.getCurrentPendingQuery() != head {
		return false
	}

	s.extendedState.pendingQueries = s.extendedState.pendingQueries[1:]

	total := s.bytesFromClient.Load() + s.bytesToClient.Load()
	bytesTransferred := total - s.lastBytesSnapshot
	s.lastBytesSnapshot = total

	// logQuery persists s.currentQuery; a simple Query staged behind this
	// batch keeps its slot.
	staged := s.currentQuery
	s.currentQuery = head
	s.logQuery(rowsAffected, queryError, bytesTransferred)
	s.currentQuery = staged

	// A COPY run by this Execute is over with it.
	s.copyState = nil

	return true
}

// dropPending removes q from the extended-protocol queue, if it is there.
//
// Callers hold bookMu.
func (s *Session) dropPending(q *pendingQuery) {
	if s.extendedState == nil {
		return
	}

	kept := s.extendedState.pendingQueries[:0]

	for _, p := range s.extendedState.pendingQueries {
		if p != q {
			kept = append(kept, p)
		}
	}

	s.extendedState.pendingQueries = kept
}

// reconcilePendingQueries finishes every pending extended-protocol query whose
// batch the protocol has already closed, and drops it from the queue.
//
// Upstream sends one ReadyForQuery per client-side message that earns one
// (a forwarded Sync or a forwarded simple Query), and the protocol guarantees
// that when it arrives nothing from before that message is still running. So a
// pending entry whose syncEpoch is below the ReadyForQuery count is over by
// definition: its terminator went missing (an upstream ErrorResponse mid-batch
// makes the server discard the rest of the batch until Sync, so a later
// Execute the client had already sent gets none), and keeping it would park
// the statement clock on a backend that is now idle — which is how an idle
// DataGrip session was killed a full hour after its last statement. The entry
// is logged with the ReadyForQuery's time as its end and dropped.
//
// It is a backstop, not the mechanism — rule 1 (all four terminators complete
// their statement, see finishAnsweredExecute) is
// what the normal flows are handled by — which is why the reconcile WARNs: the
// unit tests assert the WARN is absent from normal flows, so a new gap shows
// up as a failing assertion rather than as a killed session in production.
//
// A pipelined client's later batch survives: its entries carry the higher
// epoch (their Sync has not been answered yet), so this counts rather than
// drains.
//
// Callers hold bookMu (see proxyUpstreamToClient).
func (s *Session) reconcilePendingQueries() {
	if s.extendedState == nil || len(s.extendedState.pendingQueries) == 0 {
		return
	}

	ready := s.upstreamReadyEpoch

	// logQuery persists s.currentQuery; a simple Query staged behind these
	// entries keeps its slot.
	staged := s.currentQuery

	kept := s.extendedState.pendingQueries[:0]

	for _, q := range s.extendedState.pendingQueries {
		if q.syncEpoch >= ready {
			kept = append(kept, q)

			continue
		}

		// The batch is over and this statement never got its terminator. The
		// ReadyForQuery's time is its end — the exchange it belonged to
		// closed, by protocol, at this Sync boundary.
		errText := "no completion message from upstream"

		s.logger.WarnContext(s.ctx, "finishing a pending query its terminator never completed",
			slog.String("sql", q.sql),
			slog.Uint64("sync_epoch", q.syncEpoch),
			slog.Uint64("upstream_ready_for_query", ready))

		s.currentQuery = q
		s.logQuery(nil, &errText, 0)
	}

	s.extendedState.pendingQueries = kept
	s.currentQuery = staged
}

// oldestPendingQuery returns the statement the statement clock is parked on:
// the oldest entry among the staged current query and the extended-protocol
// queue. The watchdog measures that entry, so the row completed with the
// limit text, the audit entry and the notification must name it too. The
// answered one (getCurrentPendingQuery) is what the streamed bytes belong to,
// which is a different statement when a staged simple Query is older than the
// queued Executes.
//
// Callers hold bookMu.
func (s *Session) oldestPendingQuery() *pendingQuery {
	var oldest *pendingQuery

	if s.currentQuery != nil {
		oldest = s.currentQuery
	}

	if s.extendedState != nil {
		for _, q := range s.extendedState.pendingQueries {
			if q == nil {
				continue
			}

			if oldest == nil || q.startTime.Before(oldest.startTime) {
				oldest = q
			}
		}
	}

	return oldest
}

// captureRowDescription records the result column metadata of the current or
// pending query so DataRow values can later be decoded and named.
//
// Callers hold bookMu (see proxyUpstreamToClient).
func (s *Session) captureRowDescription(msg *pgproto3.RowDescription) {
	meta := &columnMeta{
		names: make([]string, len(msg.Fields)),
		oids:  make([]uint32, len(msg.Fields)),
	}

	for i, field := range msg.Fields {
		meta.names[i] = string(field.Name)
		meta.oids[i] = field.DataTypeOID
	}

	target, described := s.popDescribe()
	if !described {
		// A simple Query: no Describe, the RowDescription belongs to the
		// statement being answered.
		if query := s.getCurrentPendingQuery(); query != nil {
			query.columnNames, query.columnOIDs = meta.names, meta.oids
		}

		return
	}

	// Remember it for the Executes that will come without a RowDescription.
	s.extendedState.mu.Lock()
	if target.portal {
		if s.extendedState.portalColumns == nil {
			s.extendedState.portalColumns = map[string]*columnMeta{}
		}

		s.extendedState.portalColumns[target.name] = meta
	} else {
		if s.extendedState.stmtColumns == nil {
			s.extendedState.stmtColumns = map[string]*columnMeta{}
		}

		s.extendedState.stmtColumns[target.name] = meta
	}
	s.extendedState.mu.Unlock()

	// An Execute queued in the same batch, before this answer arrived, still
	// has no metadata: seed it.
	for _, q := range s.extendedState.pendingQueries {
		if q.columnNames != nil {
			continue
		}

		if (target.portal && q.portalName == target.name) || (!target.portal && q.stmtName == target.name) {
			q.columnNames, q.columnOIDs = meta.names, meta.oids
		}
	}
}

// popDescribe removes the oldest outstanding Describe: the server answers
// each with exactly one RowDescription or NoData, in order.
//
// Callers hold bookMu.
func (s *Session) popDescribe() (describeTarget, bool) {
	if s.extendedState == nil {
		return describeTarget{}, false
	}

	s.extendedState.mu.Lock()
	defer s.extendedState.mu.Unlock()

	if len(s.extendedState.describeQueue) == 0 {
		return describeTarget{}, false
	}

	target := s.extendedState.describeQueue[0]
	s.extendedState.describeQueue = s.extendedState.describeQueue[1:]

	return target, true
}

// dropStaleDescribes forgets Describes whose batch the upstream has closed
// without answering them (an earlier error discarded them).
//
// Callers hold bookMu.
func (s *Session) dropStaleDescribes() {
	if s.extendedState == nil {
		return
	}

	s.extendedState.mu.Lock()
	defer s.extendedState.mu.Unlock()

	kept := s.extendedState.describeQueue[:0]

	for _, d := range s.extendedState.describeQueue {
		if d.epoch >= s.upstreamReadyEpoch {
			kept = append(kept, d)
		}
	}

	s.extendedState.describeQueue = kept
}

// captureDataRow records one upstream result row against the pending query,
// honoring the result-storage limits.
//
// When a limit is reached the rows already captured are KEPT and capture simply
// stops — every other capture path (COPY, MySQL, MongoDB, Oracle) behaves this
// way, and discarding here meant the very queries a sample is most useful for
// (the huge ones) stored nothing at all. The truncation is persisted as
// queries.results_truncated so a short row set is never mistaken for a complete
// one.
//
// Callers hold bookMu (see proxyUpstreamToClient).
func (s *Session) captureDataRow(msg *pgproto3.DataRow) {
	// Compute the row's payload size for the result-capture limits only —
	// wire-level bytes_transferred is tracked via the CountingConn around
	// clientConn, not field-summed here.
	rowSize := int64(0)
	for _, val := range msg.Values {
		rowSize += int64(len(val))
	}

	query := s.getCurrentPendingQuery()
	if query == nil || !s.queryStorage.StoreResults || query.truncated {
		return
	}

	// Check if this row would exceed limits
	if query.rowNumber >= s.queryStorage.MaxResultRows ||
		query.capturedBytes+rowSize > s.queryStorage.MaxResultBytes {
		query.truncated = true

		s.logger.WarnContext(s.ctx, "result capture truncated - limits exceeded",
			slog.Int("rows_captured", query.rowNumber),
			slog.Int64("bytes_captured", query.capturedBytes),
			slog.Int("max_rows", s.queryStorage.MaxResultRows),
			slog.Int64("max_bytes", s.queryStorage.MaxResultBytes))

		return
	}

	row := s.convertDataRow(msg.Values, query.columnNames, query.columnOIDs, query.resultFormats...)

	query.capturedBytes += rowSize
	query.rowNumber++

	// Row numbers are a producer-side running counter: batches flush while
	// the result set is still streaming, so there is no slice left at the end
	// to number after the fact.
	row.RowNumber = query.rowNumber

	// Non-blocking: this runs inline with forwarding rows to the client, so a
	// slow moment in dbbat's own storage must never stall the customer's
	// query. A refused row marks the capture as having dropped rows, which is
	// reported separately from truncation.
	s.ensureRowSink(query).Add(row)
}

// ensureRowSink returns the query's handle on the shared row writer, creating
// it — and starting the parent queries row's INSERT — on first use.
//
// The parent record is inserted asynchronously: it must exist before the first
// batch of rows flushes, but PostgreSQL's capture path runs inline with
// forwarding rows to the client and must not acquire a synchronous store
// round-trip it never had. The writer holds the query's rows until the sink is
// resolved, which is what keeps the query_rows -> queries foreign key
// satisfied without coupling the two.
//
// Returns nil when there is no writer, in which case rows are simply not
// captured.
func (s *Session) ensureRowSink(query *pendingQuery) *shared.QuerySink {
	if query.rowSink != nil {
		return query.rowSink
	}

	if s.rowWriter == nil {
		return nil
	}

	// An approval hold already inserted this statement's row, so the parent
	// is there and nothing else needs creating.
	if query.approvalUID != uuid.Nil {
		query.rowSink = s.rowWriter.NewSinkFor(query.approvalUID)

		return query.rowSink
	}

	sink := s.rowWriter.NewSink()
	query.rowSink = sink

	if s.store == nil || s.connectionUID == uuid.Nil {
		// Nothing to hang rows from. Fail the sink rather than leaving it
		// unresolved, which would make the shared writer wait on it.
		sink.Fail()

		return sink
	}

	record := &store.Query{
		ConnectionID: s.connectionUID,
		SQLText:      query.sql,
		Parameters:   query.parameters,
		ExecutedAt:   query.startTime,
	}

	go safe.RunGuarded(s.ctx, s.logger, goroutineNameCaptureRecord, func() {
		// A panic here must not leave the sink unresolved: the capture path and
		// the completion goroutine both wait on it. Fail is a no-op once Resolve
		// has run, so this only bites on the panic path.
		defer sink.Fail()

		created, err := s.store.CreateQuery(s.ctx, record)
		if err != nil {
			s.logger.ErrorContext(s.ctx, "failed to create query record for result capture",
				slog.Any("error", err))
			sink.Fail()

			return
		}

		sink.Resolve(created.UID)
	})

	return sink
}

// proxyUpstreamToClient proxies messages from upstream to client.
//
//nolint:cyclop,gocognit // Protocol handling with many message types inherently has high complexity
func (s *Session) proxyUpstreamToClient() error {
	defer s.markUpstreamRelayEnded()

	var simple simpleQueryResult

	for {
		msg, err := s.receiveFromUpstream()
		if err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}

			return err
		}

		// Capture query result data for logging.
		//
		// The whole switch is the upstream leg's bookMu region: it pops the
		// pending queue, mutates the in-flight query, owns copyState and
		// finishes queries — all of which the client leg also touches. Nothing
		// in here does socket I/O, so holding the lock across it cannot stall
		// the client leg on the network.
		if err := s.refuseUpstreamCopy(msg); err != nil {
			return err
		}

		s.bookMu.Lock()

		switch m := msg.(type) {
		case *pgproto3.ParameterDescription:
			// Server-resolved bind parameter types for the statement the client
			// most recently described. Recorded so binary bind values can be
			// decoded even when the client declared no types in Parse.
			s.handleParameterDescription(m)

		case *pgproto3.RowDescription:
			s.captureRowDescription(m)

		case *pgproto3.NoData:
			s.popDescribe()

		case *pgproto3.CommandComplete, *pgproto3.ErrorResponse,
			*pgproto3.EmptyQueryResponse, *pgproto3.PortalSuspended:
			s.noteTerminator(&simple, m)

		case *pgproto3.DataRow:
			s.captureDataRow(m)

		case *pgproto3.CopyOutResponse:
			// Server is starting a COPY TO operation (sending data to client)
			s.copyState = &copyState{
				direction: "out",
				format:    m.OverallFormat,
			}
			// Extract column names from the answered query if available
			if q := s.getCurrentPendingQuery(); q != nil {
				s.copyState.columnNames = parseCopyColumnNames(q.sql)
			}
			s.logger.InfoContext(s.ctx, "COPY OUT started", slog.Int("format", int(m.OverallFormat)))

		case *pgproto3.CopyInResponse:
			// Server is ready for a COPY FROM operation (receiving data from client)
			s.copyState = &copyState{
				direction: "in",
				format:    m.OverallFormat,
			}
			// Extract column names from the answered query if available
			if q := s.getCurrentPendingQuery(); q != nil {
				s.copyState.columnNames = parseCopyColumnNames(q.sql)
			}
			s.logger.InfoContext(s.ctx, "COPY IN started", slog.Int("format", int(m.OverallFormat)))

		case *pgproto3.CopyData:
			// Server sending COPY data to client (COPY TO).
			// Wire bytes are counted by the CountingConn — no manual
			// addition here.
			if s.copyState != nil && s.copyState.direction == "out" {
				s.captureCopyData(m.Data)
			}

		case *pgproto3.CopyDone:
			// COPY operation complete - finalize capture
			if s.copyState != nil && s.copyState.direction == "out" {
				s.logger.InfoContext(s.ctx, "COPY OUT done", slog.Int64("total_bytes", s.copyState.totalBytes), slog.Bool("truncated", s.copyState.truncated))
			}

		case *pgproto3.ReadyForQuery:
			// One ReadyForQuery answers exactly one client-side message — a
			// forwarded Sync or a forwarded simple Query. Counting it is what
			// lets the reconcile below tell a finished batch from one still
			// in flight.
			s.noteUpstreamReady()

			s.completeSimpleQuery(&simple)

			// The protocol guarantees nothing from before this Sync is still
			// running, so anything still queued from an earlier epoch is a
			// statement that never got its terminator. Finish it here rather
			// than letting it park the statement clock on an idle backend —
			// the backstop that bounds any future gap of the kind that killed
			// the idle DataGrip session.
			s.reconcilePendingQueries()
			s.dropStaleDescribes()
		}

		// Whatever the message did to the bookkeeping, the set of statements
		// executing upstream may have changed — a CommandComplete popped one,
		// a ReadyForQuery finished one. Recompute rather than trying to name
		// every branch that moved it.
		s.refreshStatementClock()

		s.bookMu.Unlock()

		// Forward message to client (send as backend message to client)
		s.clientBackend.Send(msg)

		if err := s.clientBackend.Flush(); err != nil {
			// A client that closed its socket mid-result surfaces here, on
			// the write, as often as on the client leg's read. Classify it
			// the same way, so the teardown names the hangup and the server
			// logs it as one rather than as a session failure.
			if shared.IsClientHangup(err) || errors.Is(err, syscall.EPIPE) {
				return fmt.Errorf("%w: failed to send to client: %w", errClientHungUp, err)
			}

			return fmt.Errorf("failed to send to client: %w", err)
		}

		// Enforce time/bandwidth limits mid-stream. While a query is in flight,
		// re-check after every forwarded message: the moment the running total
		// crosses the grant's byte quota or the grant expires, abort with a
		// clean ErrorResponse + ReadyForQuery instead of streaming the rest of a
		// potentially huge result. Cheap (two atomic loads + a time compare).
		if verr := s.enforceStreamLimits(); verr != nil {
			return verr
		}
	}
}

// refuseUpstreamCopy is the second line of defense for block_copy: the text
// check on the client's statement can miss a spelling the server still accepts,
// so a copy the server starts anyway ends the session before the client sees it.
func (s *Session) refuseUpstreamCopy(msg pgproto3.BackendMessage) error {
	if s.grant == nil || !s.grant.ShouldBlockCopy() {
		return nil
	}

	switch msg.(type) {
	case *pgproto3.CopyInResponse, *pgproto3.CopyOutResponse:
		s.logger.WarnContext(s.ctx, "upstream started a COPY on a block_copy grant, closing session")

		return ErrCopyNotPermitted
	}

	return nil
}

// simpleQueryResult carries a simple Query's outcome from its terminators to
// the ReadyForQuery that completes it (a multi-statement Query earns several
// terminators, one row).
type simpleQueryResult struct {
	rowsAffected *int64
	queryError   *string
}

// noteTerminator handles the four messages that end a statement:
// CommandComplete, ErrorResponse, EmptyQueryResponse and PortalSuspended. An
// Execute's statement is completed on the spot (finishAnsweredExecute); a
// simple Query's outcome is accumulated in res for its ReadyForQuery.
//
// Callers hold bookMu (see proxyUpstreamToClient).
func (s *Session) noteTerminator(res *simpleQueryResult, msg pgproto3.BackendMessage) {
	switch m := msg.(type) {
	case *pgproto3.CommandComplete:
		// Parse rows affected from CommandTag (e.g., "UPDATE 5"). An
		// Execute's statement completes here; a simple Query's at the
		// ReadyForQuery (a multi-statement Query earns several).
		tagRows := parseRowsAffected(string(m.CommandTag))
		if !s.finishAnsweredExecute(tagRows, nil) {
			res.rowsAffected = tagRows
		}

	case *pgproto3.ErrorResponse:
		errMsg := m.Message
		if !s.finishAnsweredExecute(nil, &errMsg) {
			res.queryError = &errMsg
		}

	case *pgproto3.EmptyQueryResponse:
		// The statement was the empty string: the fourth way an Execute
		// ends (no command tag, no rows, no error). Not completing here is
		// what parked every DataGrip session on a stale queue entry after
		// it sent the empty statement it always sends, and got the idle
		// session killed by the statement timeout an hour later.
		if !s.finishAnsweredExecute(nil, nil) {
			res.rowsAffected = nil
			res.queryError = nil
		}

	case *pgproto3.PortalSuspended:
		// The Execute carried a row limit and the portal has more rows.
		// There is no command tag, and the backend is now idle — waiting
		// for the client to ask for the next page — not executing. The
		// next page's Execute was already queued by handleExecute as its
		// own pendingQuery, with its own terminator, so a grid paged N
		// times logs N rows, each with that page's real duration.
		if !s.finishAnsweredExecute(nil, nil) {
			res.rowsAffected = nil
			res.queryError = nil
		}
	}
}

// completeSimpleQuery runs at each ReadyForQuery: it completes the staged
// simple Query this ReadyForQuery answers, and clears what the exchange left.
//
// Callers hold bookMu (see proxyUpstreamToClient).
func (s *Session) completeSimpleQuery(res *simpleQueryResult) {
	// A simple Query completes here. Only the ReadyForQuery that
	// answers it, though: a Query staged behind a pipelined batch
	// still waits for its own (its RFQ is the syncEpoch+1-th).
	if s.currentQuery != nil && s.currentQuery.syncEpoch < s.upstreamReadyEpoch {
		// Wire-level diff: cumulative client-side bytes since the
		// previous query end (or session start). Captures the query
		// text the client sent, the response framing, error
		// packets, and pre-first-query auth bytes — everything the
		// row-summed counter previously missed.
		total := s.bytesFromClient.Load() + s.bytesToClient.Load()
		bytesTransferred := total - s.lastBytesSnapshot
		s.lastBytesSnapshot = total

		s.logQuery(res.rowsAffected, res.queryError, bytesTransferred)
		s.currentQuery = nil

		// A pipelining client may have sent further simple Queries before
		// this one was answered: the next one is the statement upstream
		// answers now, and waits for its own ReadyForQuery.
		s.promoteQueuedSimpleQuery()
	}

	// Whatever this exchange left behind is over with it: a terminator
	// that belonged to no tracked statement (an extended-protocol
	// Parse error with no Execute) must not leak its error into the
	// next statement.
	s.copyState = nil
	res.rowsAffected = nil
	res.queryError = nil
}

// stageSimpleQuery stages a forwarded simple Query for logging. The slot is
// currentQuery, unless a previous simple Query still waits for its
// ReadyForQuery (a client pipelining several Queries in one flush): then it
// queues behind it instead of overwriting it, which left every Query but the
// last of the flush unlogged.
//
// Callers hold bookMu.
func (s *Session) stageSimpleQuery(q *pendingQuery) {
	if s.currentQuery == nil {
		s.currentQuery = q

		return
	}

	s.queuedSimpleQueries = append(s.queuedSimpleQueries, q)
}

// promoteQueuedSimpleQuery moves the oldest queued simple Query into the
// currentQuery slot once that slot is free.
//
// Callers hold bookMu.
func (s *Session) promoteQueuedSimpleQuery() {
	if s.currentQuery != nil || len(s.queuedSimpleQueries) == 0 {
		return
	}

	s.currentQuery = s.queuedSimpleQueries[0]
	s.queuedSimpleQueries[0] = nil
	s.queuedSimpleQueries = s.queuedSimpleQueries[1:]
}

// receiveFromUpstream reads the next upstream message for the relay, and is
// where the read-only tripwire runs: before anything is relayed, so that if the
// pin is gone the client never gets the ReadyForQuery that would let it start
// the transaction the pin no longer covers.
func (s *Session) receiveFromUpstream() (pgproto3.BackendMessage, error) {
	msg, err := s.upstreamFrontend.Receive()
	if err != nil {
		// pgproto3 reports a FIN as io.ErrUnexpectedEOF: the target ended the
		// session, which is not a relay bug.
		if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			return nil, fmt.Errorf("%w: %w", errUpstreamClosed, err)
		}

		return nil, fmt.Errorf("failed to receive from upstream: %w", err)
	}

	if ps, ok := msg.(*pgproto3.ParameterStatus); ok && s.readOnlyPinLost(ps) {
		return nil, s.refuseLostReadOnlyPin(ps)
	}

	return msg, nil
}

// readOnlyPinLost reports whether upstream just told us that a read_only
// session is no longer read-only by default.
//
// PostgreSQL 14 and later report default_transaction_read_only to the client
// whenever it changes (it is GUC_REPORT), in the ParameterStatus it sends ahead
// of ReadyForQuery. That makes the pin observable after the fact, whatever
// route changed it — a spelling readOnlyBypassPatterns does not know, a
// set_config built at run time, a function or a procedure that runs one. The
// text scans in validateStatement remain the first line, since they refuse the
// statement before it runs; this is the line behind it, which needs no
// knowledge of how the setting was reached. Older servers never send it, and
// the tripwire then simply never fires.
//
// The pin's own SET runs in runUpstreamSetup, which consumes that exchange
// before this relay starts, so the only report of the setting this relay can see
// is a change made by the client.
func (s *Session) readOnlyPinLost(ps *pgproto3.ParameterStatus) bool {
	return s.grant.IsReadOnly() &&
		strings.EqualFold(ps.Name, "default_transaction_read_only") &&
		!strings.EqualFold(ps.Value, "on")
}

// refuseLostReadOnlyPin ends a read_only session whose pin upstream reports
// gone: a FATAL ErrorResponse so the client is told why, then an error from the
// relay, which tears the session down the ordinary way. The upstream backend is
// discarded with the session, so the setting it now carries is never reused.
func (s *Session) refuseLostReadOnlyPin(ps *pgproto3.ParameterStatus) error {
	s.logger.WarnContext(s.ctx, "terminating read-only session: upstream reports the read-only pin removed",
		slog.String("parameter", ps.Name), slog.String("value", ps.Value))

	s.clientBackend.Send(&pgproto3.ErrorResponse{
		Severity: "FATAL",
		Code:     "25006", // read_only_sql_transaction
		Message:  ErrReadOnlyPinLost.Error(),
	})

	if err := s.clientBackend.Flush(); err != nil {
		s.logger.WarnContext(s.ctx, "failed to send read-only termination to client", slog.Any("error", err))
	}

	return ErrReadOnlyPinLost
}

// enforceStreamLimits aborts the in-flight query when a time/bandwidth limit
// has been crossed, sending the client a clean error frame first. It returns
// the abort reason, or nil when no query is in flight or the grant is still
// within bounds.
//
// Takes bookMu for the whole check, abortStream included: the in-flight query
// it reads is started by the client leg, and the abort finalizes it. The error
// frame abortStream writes goes out under the lock, which is bounded and only
// happens on a session that is being torn down anyway.
func (s *Session) enforceStreamLimits() error {
	s.bookMu.Lock()
	defer s.bookMu.Unlock()

	if s.getCurrentPendingQuery() == nil {
		return nil
	}

	verr := s.guard.Check()
	if verr != nil {
		s.abortStream(verr)
	}

	return verr
}

// abortStream cuts an in-flight query off at a message boundary, sending the
// client a real ErrorResponse (SQLSTATE 53400, configuration_limit_exceeded) and
// a ReadyForQuery so it observes a failed query rather than a bare connection
// reset. The session then tears down (the grant is exhausted/expired, so every
// subsequent command would be refused anyway).
func (s *Session) abortStream(cause error) {
	s.logger.WarnContext(s.ctx, "aborting in-flight query: grant limit reached",
		slog.Any("error", cause))

	errMsg := &pgproto3.ErrorResponse{
		Severity: "ERROR",
		Code:     "53400", // configuration_limit_exceeded
		Message:  cause.Error(),
	}

	errBuf, encodeErr := errMsg.Encode(nil)
	if encodeErr != nil {
		s.logger.ErrorContext(s.ctx, "failed to encode limit error", slog.Any("error", encodeErr))

		return
	}

	if _, err := s.clientConn.Write(errBuf); err != nil {
		s.logger.ErrorContext(s.ctx, "failed to write limit error to client", slog.Any("error", err))

		return
	}

	readyMsg := &pgproto3.ReadyForQuery{TxStatus: 'I'}

	readyBuf, encodeErr := readyMsg.Encode(nil)
	if encodeErr != nil {
		return
	}

	if _, err := s.clientConn.Write(readyBuf); err != nil {
		s.logger.ErrorContext(s.ctx, "failed to write ready to client", slog.Any("error", err))
	}

	// Attribute the in-flight query's streamed bytes to the grant before the
	// session tears down. Without this, the bytes an aborted query already
	// streamed are live in the CountingConn atomics but never persisted, so a
	// reconnect recomputes BytesTransferred without them and the cumulative cap
	// can be bypassed across short-lived connections.
	s.persistAbortedQuery("aborted: " + cause.Error())
}

// persistAbortedQuery logs the query cut off by abortStream as a failed query
// and attributes its streamed-so-far bytes to the connection/grant. Called at
// the end of abortStream, once the error frame has been written (so the frame's
// bytes are included in the attribution).
//
// Callers hold bookMu (see enforceStreamLimits).
func (s *Session) persistAbortedQuery(errText string) {
	query := s.getCurrentPendingQuery()
	if query == nil {
		return
	}

	// Wire-level diff since the previous query end: the aborted query's text
	// plus every response byte streamed before the abort.
	total := s.bytesFromClient.Load() + s.bytesToClient.Load()

	bytesTransferred := total - s.lastBytesSnapshot
	if bytesTransferred > 0 {
		s.lastBytesSnapshot = total
	} else {
		// Nothing new to attribute. Still log the abort when result capture
		// already inserted a queries row for this statement: skipping would
		// leave that row with no duration, no error and no capture flags,
		// which reads as a query that is still running.
		if query.rowSink == nil {
			return
		}

		bytesTransferred = 0
	}

	// Under the extended protocol the in-flight query is the head of the
	// pending queue; logQuery persists s.currentQuery, so stage it there, and
	// drop it from the queue so no later teardown completes it twice. A
	// simple Query staged behind it keeps its slot.
	staged := s.currentQuery
	s.currentQuery = query
	s.logQuery(nil, &errText, bytesTransferred)

	if query != staged {
		s.dropPending(query)
		s.currentQuery = staged
	}
}

// persistTerminatedQuery completes the statement that was in flight when the
// watchdog tore the session down, with an error naming the limit that was
// crossed. Without it the queries page shows the statement that caused the
// termination as one that is still running, which is the one row an operator
// looks for afterwards.
//
// The statement it completes is the *oldest* in-flight entry — the one the
// statement clock measured, which is what "ran 1h0m2.1s" is about. Completing
// the newest instead (as this used to) blamed a statement that had run in
// milliseconds while the one the clock measured read as still running. Every
// other pending entry is completed as aborted too, without the limit text, so
// the teardown leaves no row that reads as still running.
//
// Runs on the watchdog goroutine, before the sockets are closed, so the relay
// legs are still alive and the bookkeeping is still coherent.
func (s *Session) persistTerminatedQuery(t store.Termination) {
	if !t.Set() {
		return
	}

	message := t.Message()

	s.bookMu.Lock()
	defer s.bookMu.Unlock()

	oldest := s.oldestPendingQuery()
	if oldest == nil {
		return
	}

	// The streamed-so-far bytes belong to the answered entry — that is what
	// persistAbortedQuery attributes them to on the abort path, and the
	// terminated path keeps the same rule. Every entry but the oldest
	// completes as aborted, without the limit text.
	s.completeInFlightLocked(oldest, message, "aborted: session terminated by dbbat")
}

// cleanup closes connections and updates records.
func (s *Session) cleanup() {
	s.releaseCancelKey()

	// "terminated" before "closed": a watcher should learn *why* the session
	// ended before it learns that it did, so the connections page can label
	// the row instead of showing one that merely vanished.
	termination := s.recordedTermination()
	if termination.Set() {
		s.stream.ConnectionWithReason(s.ctx, shared.ConnectionTerminated, termination.Reason)
	}

	s.stream.Connection(s.ctx, shared.ConnectionClosed)

	if s.grant != nil && s.revocation != nil {
		s.store.Revocations().Deregister(s.grant.UID, s.revocation)
	}

	s.store.Sessions().Deregister(s.connectionUID, s.liveSession)
	s.usage.Release()

	if s.dumpWriter != nil {
		if err := s.dumpWriter.Close(); err != nil {
			s.logger.ErrorContext(s.ctx, "failed to close dump writer", slog.Any("error", err))
		}

		// The file is complete now; hand it to the uploader. No-op when
		// uploads are not configured, and it never blocks on the network.
		s.dumpUploader.Finish(s.ctx, s.connectionUID)
	}

	// The in-flight statements the teardown just completed, and their bytes,
	// are written in the background; let them land first, so a reconnect —
	// whose grant recomputes its byte budget from the store — sees them.
	s.persists.wait(persistDrainTimeout)

	if s.connectionUID != uuid.Nil {
		if err := s.store.CloseConnectionWithReason(s.ctx, s.connectionUID, termination); err != nil {
			s.logger.ErrorContext(s.ctx, "failed to close connection record", slog.Any("error", err))
		}
	}

	if s.upstreamConn != nil {
		if err := s.upstreamConn.Close(); err != nil {
			s.logger.ErrorContext(s.ctx, "failed to close upstream connection", slog.Any("error", err))
		}
	}
}

// sendError sends an error to the client and closes the connection.
func (s *Session) sendError(message string) {
	errMsg := &pgproto3.ErrorResponse{
		Severity: "FATAL",
		Code:     "28000", // invalid_authorization_specification
		Message:  message,
	}

	buf, err := errMsg.Encode(nil)
	if err != nil {
		s.logger.ErrorContext(s.ctx, "failed to encode error message", slog.Any("error", err))

		return
	}

	if _, err := s.clientConn.Write(buf); err != nil {
		s.logger.ErrorContext(s.ctx, "failed to write error to client", slog.Any("error", err))
	}
}

// Magic version numbers that identify the optional pre-StartupMessage frames
// PostgreSQL clients can send.
//
//	pgSSLRequestCode    — TLS upgrade probe.
//	pgGSSEncRequestCode — Kerberos/GSSAPI encryption probe (libpq 17 sends
//	                      this by default with gssencmode=prefer).
const (
	pgSSLRequestCode    = 80877103
	pgGSSEncRequestCode = 80877104
)

// maxStartupNegotiationRounds caps how many SSL/GSS denials we'll loop through
// before giving up. A real client does at most two (GSS then SSL); three is
// the bound where a misbehaving or malicious client gets cut off.
const maxStartupNegotiationRounds = 3

// maxStartupPacketLength / maxAuthMessageLength bound the two frames a client
// may send before it has authenticated. Both mirror PostgreSQL's own server
// limits — MAX_STARTUP_PACKET_LENGTH and PQ_SMALL_MESSAGE_LIMIT, both 10000 in
// src/include/libpq/pqcomm.h — so nothing a real client sends is refused.
//
// They exist because the declared length is four bytes off an *unauthenticated*
// socket that used to size a `make([]byte, length)` directly: a scanner sending
// `\xff\xff\xff\xff` and nothing else made the proxy ask for 4 GiB, which on a
// memory-limited container is an instant OOM kill. The check has to happen
// before the allocation, not after the read.
const (
	maxStartupPacketLength = 10000
	maxAuthMessageLength   = 10000
)

// negotiateSSL handles any optional SSL/GSS encryption probes a PG client
// sends before the real StartupMessage. The upgrade has to happen here — once
// pgproto3.NewBackend captures the conn, wrapping clientConn would leave the
// backend reading from the wrong side.
//
// libpq 17 with default settings sends GSSEncRequest, then SSLRequest, then
// the StartupMessage. Both probes get a 'N' refusal byte unless the proxy
// can speak that encryption (only TLS today). The loop bounds at
// maxStartupNegotiationRounds so a buggy client looping SSL/GSS forever
// can't pin a goroutine.
func (s *Session) negotiateSSL() error {
	for round := 0; round < maxStartupNegotiationRounds; round++ {
		header, err := s.clientReader.Peek(8)
		if err != nil {
			// A TCP health check opens the socket and closes it without a
			// byte, so this peek is where every probe lands. Demote only that
			// exact case — zero bytes read on this connection, ever — and
			// leave an EOF mid-startup-packet (a truncated client) an error.
			if silent := shared.ClientDisconnectedBeforeStartup(s.bytesFromClient.Load(), err); silent != nil {
				return silent
			}

			return fmt.Errorf("peek startup header: %w", err)
		}

		length := int(header[0])<<24 | int(header[1])<<16 | int(header[2])<<8 | int(header[3])
		if length != 8 {
			// Not a length-8 negotiation frame — leave the bytes for
			// receiveStartupMessage to parse as a real StartupMessage
			// (or whatever frame the client actually sent).
			return nil
		}

		version := int(header[4])<<24 | int(header[5])<<16 | int(header[6])<<8 | int(header[7])
		switch version {
		case pgSSLRequestCode:
			done, err := s.handleSSLRequest()
			if err != nil {
				return err
			}
			if done {
				return nil
			}
		case pgGSSEncRequestCode:
			if err := s.handleGSSRequest(); err != nil {
				return err
			}
		default:
			// Length-8 with an unknown magic is malformed; surface a clear
			// error rather than letting receiveStartupMessage stall on a
			// truncated parse.
			return fmt.Errorf("%w: 0x%08x", ErrUnknownStartupMagic, version)
		}
	}

	return ErrTooManyNegotiationRounds
}

// handleSSLRequest consumes the 8-byte SSLRequest, either denies it ('N',
// returns done=false to allow another round e.g. GSS-then-SSL on a libpq
// client whose order we're not strict about) or accepts it ('S', runs the
// handshake, returns done=true because the client only ever sends the real
// StartupMessage after a successful TLS upgrade).
func (s *Session) handleSSLRequest() (bool, error) {
	if _, err := s.clientReader.Discard(8); err != nil {
		return false, fmt.Errorf("discard SSLRequest: %w", err)
	}

	if s.tlsConfig == nil {
		if _, err := s.clientConn.Write([]byte{'N'}); err != nil {
			return false, fmt.Errorf("write SSL deny: %w", err)
		}
		return false, nil
	}

	if _, err := s.clientConn.Write([]byte{'S'}); err != nil {
		return false, fmt.Errorf("write SSL accept: %w", err)
	}

	// tls.Server wraps s.clientConn — which is itself a CountingConn around
	// the raw socket. Encrypted bytes still flow through the counter, so
	// post-upgrade reads/writes continue to be accounted in the session
	// bytes_transferred quota.
	tlsConn := tls.Server(s.clientConn, s.tlsConfig)
	if err := tlsConn.HandshakeContext(s.ctx); err != nil {
		return false, fmt.Errorf("TLS handshake: %w", err)
	}

	s.clientConn = tlsConn
	s.clientReader = bufio.NewReader(tlsConn)
	return true, nil
}

// handleGSSRequest consumes the 8-byte GSSEncRequest and refuses with 'N'.
// dbbat doesn't terminate Kerberos, so the client falls back to the next
// negotiation step (typically SSLRequest, then plain StartupMessage).
func (s *Session) handleGSSRequest() error {
	if _, err := s.clientReader.Discard(8); err != nil {
		return fmt.Errorf("discard GSSEncRequest: %w", err)
	}

	if _, err := s.clientConn.Write([]byte{'N'}); err != nil {
		return fmt.Errorf("write GSS deny: %w", err)
	}

	return nil
}

// receiveStartupMessage receives the startup message from the client. By the
// time this is called, negotiateSSL has already consumed any SSLRequest
// preamble — the bytes here are guaranteed to be the StartupMessage proper.
func (s *Session) receiveStartupMessage() (pgproto3.FrontendMessage, error) {
	lengthBuf := make([]byte, 4)
	if _, err := io.ReadFull(s.clientReader, lengthBuf); err != nil {
		return nil, err
	}

	length := int(lengthBuf[0])<<24 | int(lengthBuf[1])<<16 | int(lengthBuf[2])<<8 | int(lengthBuf[3])

	// Validate before allocating: length is four unauthenticated bytes.
	if length < 4 {
		return nil, fmt.Errorf("%w: %d", ErrMalformedMessageLength, length)
	}

	if length > maxStartupPacketLength {
		return nil, fmt.Errorf("%w: %d > %d", ErrStartupMessageTooLarge, length, maxStartupPacketLength)
	}

	msgBuf := make([]byte, length)
	copy(msgBuf, lengthBuf)

	if _, err := io.ReadFull(s.clientReader, msgBuf[4:]); err != nil {
		return nil, err
	}

	// A CancelRequest arrives on its own TCP connection and is *not* a
	// StartupMessage — decoding it as one would fail on the magic version.
	// Recognizing it is what keeps a parked statement cancellable: the held
	// session's own socket is blocked, so this is the only channel left.
	if len(msgBuf) >= 8 {
		version := int(msgBuf[4])<<24 | int(msgBuf[5])<<16 | int(msgBuf[6])<<8 | int(msgBuf[7])
		if version == pgCancelRequestCode {
			cancel := &pgproto3.CancelRequest{}
			if err := cancel.Decode(msgBuf[4:]); err != nil {
				return nil, err
			}

			return cancel, nil
		}
	}

	startup := &pgproto3.StartupMessage{}
	if err := startup.Decode(msgBuf[4:]); err != nil {
		return nil, err
	}

	return startup, nil
}

// receivePasswordMessage receives a password message from the client. Reads
// go through clientReader so any bytes pipelined by the client during the
// startup phase are still seen here.
func (s *Session) receivePasswordMessage() (*pgproto3.PasswordMessage, error) {
	typeBuf := make([]byte, 1)
	if _, err := io.ReadFull(s.clientReader, typeBuf); err != nil {
		return nil, err
	}

	lengthBuf := make([]byte, 4)
	if _, err := io.ReadFull(s.clientReader, lengthBuf); err != nil {
		return nil, err
	}

	length := int(lengthBuf[0])<<24 | int(lengthBuf[1])<<16 | int(lengthBuf[2])<<8 | int(lengthBuf[3])

	// Validate before allocating. length <= 4 would size the make() at zero or
	// negative — the latter panics — and an unbounded length is a pre-auth
	// memory bomb; 5 is the shortest well-formed frame (the NUL alone).
	if length < 5 {
		return nil, fmt.Errorf("%w: %d", ErrMalformedMessageLength, length)
	}

	if length > maxAuthMessageLength {
		return nil, fmt.Errorf("%w: %d > %d", ErrPasswordMessageTooLarge, length, maxAuthMessageLength)
	}

	dataBuf := make([]byte, length-4)
	if _, err := io.ReadFull(s.clientReader, dataBuf); err != nil {
		return nil, err
	}

	password := &pgproto3.PasswordMessage{}
	// Null-terminated password string
	password.Password = string(dataBuf[:len(dataBuf)-1])

	return password, nil
}
