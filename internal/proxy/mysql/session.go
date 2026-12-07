package mysql

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	gomysqlclient "github.com/go-mysql-org/go-mysql/client"
	gomysqlserver "github.com/go-mysql-org/go-mysql/server"

	"github.com/google/uuid"

	"github.com/fclairamb/dbbat/internal/cache"
	"github.com/fclairamb/dbbat/internal/dump"
	"github.com/fclairamb/dbbat/internal/proxy/shared"
	"github.com/fclairamb/dbbat/internal/safe"
	"github.com/fclairamb/dbbat/internal/store"
)

// Session is a single client connection through the MySQL proxy.
type Session struct {
	server     *Server
	clientConn net.Conn
	// clientLatch is clientConn's outer layer; see clientWriteLatch.
	clientLatch *clientWriteLatch

	// Populated as the handshake progresses.
	user         *store.User
	database     *store.Server
	grant        *store.Grant
	requestedDB  string // captured by Handler.UseDB during handshake
	serverHint   string // the "#server" half of a "user#server" login name
	authComplete bool

	// go-mysql server-side wrapper around the client connection. Set after
	// NewCustomizedConn returns (i.e., after handshake completes).
	serverConn *gomysqlserver.Conn

	// Upstream MySQL connection.
	upstreamConn *gomysqlclient.Conn

	// upstreamTLS records whether the proxy→upstream leg ended up encrypted.
	// Under an opportunistic ssl_mode that is not knowable from the row alone.
	upstreamTLS bool

	// DBBat connection record (insert on connect, close on disconnect).
	connection *store.Connection

	// connUID is generated up front (store.NewConnectionUID), before
	// connectUpstream runs, so the upstream program_name can be tagged with
	// it (shared.BuildUpstreamName's "c=" field) before the row backing it
	// exists. recordConnection pins the row to this exact value via
	// store.WithUID.
	connUID uuid.UUID

	// Optional packet dump for the post-auth phase (matches PG behavior).
	dumpWriter *dump.Writer

	logger *slog.Logger
	ctx    context.Context //nolint:containedctx // Session-scoped context

	// Wire-level byte counters for the client-facing socket. Together they
	// capture every byte the proxy exchanged with the client (handshake,
	// COM_QUERY/COM_STMT_EXECUTE requests, result-set responses, errors).
	bytesFromClient *atomic.Int64
	bytesToClient   *atomic.Int64
	// lastBytesSnapshot is the cumulative client-side byte count at the end
	// of the previous recorded query. The first query absorbs the
	// handshake/auth bytes, which is the right place for them.
	lastBytesSnapshot int64

	// guard enforces the grant's time-window and bandwidth limits, through
	// the watchdog (onLimitViolation) and on every row of a streamed result
	// (resultStream.onRow). Both force-close the conns: go-mysql owns the
	// wire, so there is no message boundary at which to inject an error frame.
	guard *shared.LimitGuard

	// statementLimit is this session's resolved value (0 = no limit), stamped
	// at auth; statementClock marks the statement currently executing upstream.
	statementLimit time.Duration
	statementClock shared.StatementClock

	// queryTag prepends the dbbat identity comment to the statement text handed
	// to the upstream — COM_QUERY and COM_STMT_PREPARE, never the binary
	// COM_STMT_EXECUTE, which carries no text. Built at auth from the server's
	// DBB_QUERY_TAGGING setting; its zero value is inert, so every call site is
	// unconditional and the disabled path changes nothing.
	queryTag shared.QueryTagger

	// upstreamConnID / upstreamVersion are the backend's own connection id and
	// version banner, captured at connect. The id is what KILL QUERY names when
	// the watchdog cancels a runaway statement; the banner is what tells MySQL
	// from MariaDB, which spell the per-statement limit differently.
	upstreamConnID  uint32
	upstreamVersion string

	// termination records why dbbat ended this session, when dbbat is what
	// ended it. Written by the watchdog from a goroutine of its own, read by
	// recordDisconnect — hence the mutex.
	terminationMu sync.Mutex
	termination   store.Termination

	// revocation is signaled when this session's grant is revoked mid-flight,
	// so the next command is rejected and the watchdog tears the session down.
	revocation *cache.RevocationHandle
	// usage is this session's share of its grant's quota consumption, so the
	// grant's quotas are one budget across all its sessions. Nil when the
	// grant has no quota.
	usage *cache.UsageHandle
	// liveSession is signaled when an admin ends *this* session. Registered in
	// recordConnection rather than next to the revocation handle at auth,
	// because it is keyed by the connection uid, which does not exist until the
	// row does.
	liveSession *cache.SessionHandle

	// watched sits below the counting conn so an approval hold can keep
	// reading the client socket while the command goroutine is parked.
	watched *shared.WatchedConn

	// approvalGate implements pattern-triggered approval holds; stream
	// publishes the session's activity to the live event stream.
	approvalGate *shared.ApprovalGate
	stream       *shared.StreamPublisher

	// heldQueryUID is the statement currently parked on a human, uuid.Nil
	// otherwise. Read by the KILL QUERY path.
	heldMu       sync.Mutex
	heldQueryUID uuid.UUID

	// checkedPrepares are the text-protocol prepared-statement names whose
	// `PREPARE <name> FROM '<literal>'` dbbat read and ran the grant controls
	// over, folded to lower case.
	//
	// It exists because `EXECUTE <name>` carries no statement text at all: the
	// pair is one decision spread over two statements, so the decision has to be
	// recorded when the text is visible. A name absent from here is a name whose
	// PREPARE dbbat could not vouch for, which under `read_only`/`block_ddl` is
	// refused — see handler.checkPreparedName.
	//
	// No mutex: go-mysql dispatches one command at a time per session, and this
	// map is touched from the command path only.
	checkedPrepares map[string]bool
}

// setHeldQuery records (or clears) the currently parked statement.
func (s *Session) setHeldQuery(uid uuid.UUID) {
	s.heldMu.Lock()
	s.heldQueryUID = uid
	s.heldMu.Unlock()
}

// heldQuery returns the currently parked statement, uuid.Nil when none.
func (s *Session) heldQuery() uuid.UUID {
	s.heldMu.Lock()
	defer s.heldMu.Unlock()

	return s.heldQueryUID
}

// cumulativeClientBytes returns the running total of bytes exchanged with
// the client. Nil-safe so tests that build sessions without going through
// newSession don't panic.
func (s *Session) cumulativeClientBytes() int64 {
	var total int64
	if s.bytesFromClient != nil {
		total += s.bytesFromClient.Load()
	}
	if s.bytesToClient != nil {
		total += s.bytesToClient.Load()
	}
	return total
}

func newSession(clientConn net.Conn, server *Server) *Session {
	bytesFromClient := &atomic.Int64{}
	bytesToClient := &atomic.Int64{}

	watched := shared.NewWatchedConn(clientConn)
	_ = shared.EnableClientKeepAlive(clientConn)

	latch := newClientWriteLatch(shared.NewCountingConn(watched, bytesFromClient, bytesToClient))

	return &Session{
		server:          server,
		watched:         watched,
		clientConn:      latch,
		clientLatch:     latch,
		bytesFromClient: bytesFromClient,
		bytesToClient:   bytesToClient,
		logger:          server.logger,
		ctx:             server.ctx,
		connUID:         store.NewConnectionUID(),
	}
}

// goroutineNameWatchdog is the label the limit watchdog reports itself under
// when it panics. A log label, not an identifier.
const goroutineNameWatchdog = "mysql limit watchdog"

// The detached store writes. Each is named after what it writes, because that is
// the only thing the log line can usefully say: these goroutines outlive the
// call that spawned them, so the recover on handleConnection never sees them and
// nothing else records which write died.
const (
	goroutineNameQueryRecord         = "mysql query record"
	goroutineNameHeldQueryCompletion = "mysql held query completion"
)

// Run drives the session lifecycle:
//  1. MySQL handshake with auth termination
//  2. Connect to upstream MySQL using stored credentials
//  3. Record the connection in the DBBat store
//  4. Loop dispatching client commands via the Handler interface
//  5. Mark the connection closed on shutdown
func (s *Session) Run() error {
	authHandler := &dbbatAuthHandler{session: s}
	commandHandler := &handler{session: s}

	// Deregister the revocation handle on the way out no matter how the session
	// ends. Deferred before the handshake so that even if NewCustomizedConn
	// fails *after* OnAuth registered a handle, it is still dropped. It is a
	// no-op until OnAuth actually registers (guarded on s.revocation != nil).
	defer s.deregisterRevocation()

	// The handshake runs behind a frame limiter: go-mysql sizes its read
	// buffer from the packet header before any payload arrives, so an
	// unauthenticated peer could otherwise buy a 16 MiB allocation with four
	// bytes. It is disarmed the moment the handshake is over.
	limited := newPreAuthLimitedConn(s.clientConn)

	// The handshake also runs under the pre-auth window. go-mysql reads and
	// writes the greeting, the optional TLS upgrade and the auth exchange
	// inside NewCustomizedConn with no deadline of its own, so it is set on
	// the conn underneath before the call and lifted once it returns: a socket
	// that says nothing would otherwise hold this goroutine forever.
	if err := shared.ArmPreAuthDeadline(s.clientConn, s.server.preAuth.Timeout()); err != nil {
		return fmt.Errorf("set pre-auth deadline: %w", err)
	}

	conn, err := s.server.gomysqlServer.NewCustomizedConn(limited, authHandler, commandHandler)

	limited.disarm()

	if err != nil {
		// A TCP health check opens the socket, reads (or ignores) the greeting
		// and closes without a byte of its own, which surfaces here as a
		// handshake failure. Zero bytes *from the client* is the whole test:
		// anything the client did send makes this a real handshake failure.
		//
		// Unlike the other four protocols this one cannot look at the error —
		// go-mysql rewraps the read failure as mysql.ErrBadConn and the io.EOF
		// underneath is gone by the time it reaches us — so the byte counter is
		// the signal, which is if anything the stricter of the two.
		if s.bytesFromClient.Load() == 0 {
			return fmt.Errorf("%w: %w", shared.ErrClientDisconnectedBeforeStartup, err)
		}

		return fmt.Errorf("MySQL handshake: %w", err)
	}

	// Authenticated: an established session may sit idle for as long as the
	// client keeps it open. The upstream dial below carries its own timeout.
	if err := shared.ClearPreAuthDeadline(s.clientConn); err != nil {
		return fmt.Errorf("clear pre-auth deadline: %w", err)
	}

	s.serverConn = conn

	// Register the connection id so a KILL QUERY issued from another
	// connection can reach a statement this session parks on a human.
	s.server.sessions.register(conn.ConnectionID(), s)
	defer s.server.sessions.unregister(conn.ConnectionID())

	if err := s.connectUpstream(); err != nil {
		return err
	}

	defer s.closeUpstream()

	if err := s.recordConnection(); err != nil {
		// Don't fail the session if the audit insert fails — log and continue.
		s.logger.WarnContext(s.ctx, "MySQL connection insert failed", slog.Any("error", err))
	}

	defer s.recordDisconnect()

	s.startDumpIfConfigured()
	defer s.closeDump()

	// Run a watchdog that tears the session down the moment a time/bandwidth
	// limit is crossed. The go-mysql library owns the wire, so there is no
	// message boundary at which to inject a clean error frame — force-closing the conns (in onLimitViolation) is the enforcement
	// mechanism. Canceled when the command loop exits so no goroutine leaks.
	//
	// The conn references are captured into locals so the watchdog goroutine
	// never reads the mutable s.upstreamConn field (closeUpstream nils it),
	// keeping the teardown race-free.
	watchCtx, cancelWatch := context.WithCancel(s.ctx)
	defer cancelWatch()

	// The watchdog closes the upstream *socket*, not the go-mysql client: its
	// Close also resets the packet sequence, which races the command that is
	// mid-write when the watchdog fires.
	upstreamConn := s.upstreamSocket()

	clientConn := s.clientConn

	// Guarded because it is a goroutine of its own: the recover on
	// handleConnection sits elsewhere and catches nothing raised here, and Go
	// ends the process on an unrecovered panic in any goroutine. commandLoop
	// runs synchronously on the connection's own goroutine, under that recover;
	// the only other goroutine is a streamed result's upstream reader, guarded
	// in relay.
	//
	// RunWatchdog, not RunGuarded, and here more than anywhere: this watchdog is
	// the enforcement path between statements and on a statement that returns
	// no rows. The per-row check of a streamed result only runs while rows
	// arrive — a watchdog that merely survived its own panic would leave an
	// idle or long-running session with no expiry, no byte quota and no
	// revocation check whatsoever. The teardown closes both conns, which is
	// exactly how onLimitViolation enforces.
	go safe.RunWatchdog(watchCtx, s.logger, goroutineNameWatchdog, func() {
		s.guard.Watch(watchCtx, shared.DefaultLimitPollInterval, func(err error) {
			s.onLimitViolation(watchCtx, upstreamConn, clientConn, err)
		})
	}, func() {
		closeSessionConns(upstreamConn, clientConn)
	})

	s.logger.InfoContext(s.ctx, "MySQL session ready",
		slog.String("user", s.user.Username),
		slog.String("database", s.database.Name),
		slog.Any("remote_addr", s.clientConn.RemoteAddr()))

	return s.commandLoop()
}

// upstreamSocket returns the upstream's raw socket, or nil when there is none.
// The watchdog and a streamed result close the socket rather than the go-mysql
// client: its Close also resets the packet sequence, which races the command
// that is mid-write.
func (s *Session) upstreamSocket() io.Closer {
	if s.upstreamConn == nil || s.upstreamConn.Conn == nil || s.upstreamConn.Conn.Conn == nil {
		return nil
	}

	return s.upstreamConn.Conn.Conn
}

// onLimitViolation is invoked by the limit watchdog when a time/bandwidth limit
// is crossed mid-query. It force-closes both conns: closing the upstream
// unblocks a long-running statement (the go-mysql client aborts its result read
// and returns an error, surfaced to the client as an ERR packet); closing the
// client ends the command loop. The go-mysql library owns the wire, so there is
// no message boundary at which to inject a clean
// error frame — force-closing the conns is the enforcement mechanism, mirroring
// the PostgreSQL/Oracle onLimitViolation methods.
//
// The conns are passed in (captured as locals when the watchdog starts) rather
// than read from s.upstreamConn, which closeUpstream nils; this keeps the
// teardown race-free. Close is safe to call concurrently with a blocked
// Read/Write and safe to call twice (the deferred closeUpstream closes the same
// conn).
func (s *Session) onLimitViolation(ctx context.Context, upstreamConn, clientConn io.Closer, err error) {
	s.logger.WarnContext(ctx, "terminating MySQL session: limit crossed mid-stream",
		slog.Any("error", err))

	s.noteTermination(err)

	// Kill upstream first, close second. A KILL QUERY needs the upstream
	// credentials and a reachable target, both of which are still true here;
	// after the close there is still a server-side thread running the statement
	// nobody is reading any more.
	if s.statementClock.Running() {
		// The client leg goes first: a statement KILL QUERY interrupts (SLEEP,
		// DO SLEEP) can come back as a plain OK packet, and the relay would
		// hand that to the client as a success for a statement dbbat just
		// killed. The kill runs on a fresh connection, so it does not need
		// the client socket.
		if clientConn != nil {
			_ = clientConn.Close()
		}

		s.killUpstreamStatement(ctx)
	}

	closeSessionConns(upstreamConn, clientConn)
}

// noteTermination records why dbbat is ending this session. First writer wins:
// a second violation observed during teardown must not overwrite the reason
// that actually caused it.
func (s *Session) noteTermination(err error) {
	t := shared.TerminationFor(err, s.guard, s.heldQuery())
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

// closeSessionConns force-closes both conns, which is the enforcement mechanism
// on this protocol: go-mysql owns the wire, so there is no message boundary at which to inject a clean error frame. Split out of
// onLimitViolation so the watchdog's panic guard can perform the same teardown
// without re-entering whatever panicked.
//
// It takes the conns rather than reading them off the session because
// closeUpstream nils s.upstreamConn; the watchdog captured its locals for the
// same reason. Safe to call twice, and safe concurrently with a blocked
// Read/Write.
func closeSessionConns(upstreamConn, clientConn io.Closer) {
	if upstreamConn != nil {
		_ = upstreamConn.Close()
	}

	if clientConn != nil {
		_ = clientConn.Close()
	}
}

// commandLoop dispatches client commands until the connection closes.
// HandleCommand returns nil only for COM_QUIT and io.EOF; all other terminal
// errors are returned and surface to the caller.
func (s *Session) commandLoop() error {
	for {
		if err := s.serverConn.HandleCommand(); err != nil {
			if errors.Is(err, io.EOF) || s.serverConn.Closed() {
				return nil
			}

			return fmt.Errorf("MySQL command: %w", err)
		}

		if s.serverConn.Closed() {
			return nil
		}
	}
}

func (s *Session) recordConnection() error {
	conn, err := s.server.store.CreateConnection(
		s.ctx,
		s.user.UID,
		s.database.UID,
		store.ExtractSourceIP(s.clientConn.RemoteAddr()),
		// s.connUID was generated in newSession, before connectUpstream
		// tagged the upstream program_name with it — pin the row to the
		// same value rather than letting CreateConnection mint its own.
		store.WithUID(s.connUID),
		store.WithUpstreamTLS(s.upstreamTLS),
		// s.grant is always set by the time OnAuthSuccess calls into
		// recordConnection: it returns an error whenever GetActiveGrant fails.
		store.WithGrantUID(s.grant.UID),
	)
	if err != nil {
		return fmt.Errorf("create connection: %w", err)
	}

	s.connection = conn

	// Now that the session has a uid an admin can name, register it and let the
	// guard watch the flag. Still on the connection's own goroutine, before Run
	// starts the watchdog, so attaching to the already-built guard races
	// nothing.
	s.liveSession = s.server.store.Sessions().Register(conn.UID)
	s.guard.WithTermination(s.liveSession)

	// The quota refresh reads this connection from memory, not the store.
	s.usage.SetConnection(conn.UID)

	dbName := ""
	if s.database != nil {
		dbName = s.database.Name
	}

	s.approvalGate = shared.NewApprovalGate(s.server.approvalDeps, shared.ApprovalDialectMySQL, s.grant, conn.UID, s.user, dbName)
	s.stream = shared.NewStreamPublisher(s.server.approvalDeps, conn.UID, s.user, dbName).
		WithApprovals(s.approvalGate)
	s.stream.Connection(s.ctx, shared.ConnectionOpened)

	return nil
}

// deregisterRevocation drops this session's handle from the store's revocation
// registry, and its live-session handle with it. Safe to call when the session
// never registered either (grant nil, or no connection row).
func (s *Session) deregisterRevocation() {
	if s.connection != nil {
		s.server.store.Sessions().Deregister(s.connection.UID, s.liveSession)
	}

	s.usage.Release()

	if s.grant == nil || s.revocation == nil {
		return
	}

	s.server.store.Revocations().Deregister(s.grant.UID, s.revocation)
}

func (s *Session) recordDisconnect() {
	if s.connection == nil {
		return
	}

	s.stream.Connection(s.ctx, shared.ConnectionClosed)

	// Flush any client-side bytes not yet attributed to a query. Two sources:
	//   - the last query's response bytes, written by the gomysql server AFTER
	//     recordQuery ran, so never picked up by a per-query diff;
	//   - a query cut off mid-Execute by the limit watchdog (which force-closes
	//     the conns), whose request/partial bytes never reached recordQuery.
	// Persisting them keeps the grant's recomputed BytesTransferred honest across
	// reconnects. Bytes-only (IncrementConnectionBytes) so this teardown flush
	// never inflates the query count.
	total := s.cumulativeClientBytes()
	if delta := total - s.lastBytesSnapshot; delta > 0 {
		s.lastBytesSnapshot = total

		if err := s.server.store.IncrementConnectionBytes(s.ctx, s.connection.UID, delta); err != nil {
			s.logger.DebugContext(s.ctx, "MySQL trailing byte flush failed",
				slog.Any("connection_id", s.connection.UID),
				slog.Any("error", err))
		}
	}

	termination := s.recordedTermination()
	if termination.Set() {
		// "terminated" before "closed": a watcher should learn why the session
		// ended before it learns that it did.
		s.stream.ConnectionWithReason(s.ctx, shared.ConnectionTerminated, termination.Reason)
	}

	if err := s.server.store.CloseConnectionWithReason(s.ctx, s.connection.UID, termination); err != nil {
		s.logger.WarnContext(s.ctx, "MySQL connection close failed",
			slog.Any("connection_id", s.connection.UID),
			slog.Any("error", err))
	}
}

// startDumpIfConfigured opens a packet-dump file for this session and tees the
// underlying client connection through it. We only capture the post-auth phase
// (matching the PG proxy) — the dump is wired up after recordConnection has
// run, so the auth handshake is already done by the time bytes start flowing
// through the tap.
//
// The tap sits **above** TLS, so an encrypted session captures just as
// legibly as a plaintext one. For a TLS-upgraded connection go-mysql has
// already swapped c.Conn.Conn for the *tls.Conn by this point
// (server/handshake_resp.go), and we wrap *that* field — so packet.Conn
// writes plaintext MySQL packets into the tap, which records them and hands
// them on to be encrypted, and reads come back already decrypted. See
// docs/dump-format.md, "Captures are plaintext, above TLS".
//
// That rests on a dependency's internals, so it is pinned by a test rather than
// by this comment: TestStartDumpIfConfigured_RecordsPlaintextAboveTLS drives a
// real TLS handshake through go-mysql and asserts the capture holds the
// plaintext query the raw socket never carried.
func (s *Session) startDumpIfConfigured() {
	if s.server.dumpConfig.Dir == "" || s.connection == nil || s.serverConn == nil {
		return
	}

	dumpPath := filepath.Join(s.server.dumpConfig.Dir, s.connection.UID.String()+dump.FileExt)

	dw, err := dump.NewWriter(dumpPath, dump.Header{
		SessionID: s.connection.UID.String(),
		Protocol:  dump.ProtocolMySQL,
		StartTime: time.Now(),
		Connection: map[string]any{
			"database":      s.database.DatabaseName,
			"user":          s.user.Username,
			"upstream_addr": net.JoinHostPort(s.database.Host, fmt.Sprintf("%d", s.database.Port)),
			"protocol":      s.database.Protocol,
		},
	}, s.server.dumpConfig.MaxSize)
	if err != nil {
		s.logger.WarnContext(s.ctx, "MySQL dump writer create failed", slog.Any("error", err))

		return
	}

	s.dumpWriter = dw

	// Replace the underlying net.Conn on the live packet.Conn with a tap.
	// Subsequent reads/writes from go-mysql go through the tap; the buffered
	// reader inside packet.Conn ultimately calls the embedded conn's Read,
	// which now hits our tap.
	if s.serverConn.Conn != nil {
		s.serverConn.Conn.Conn = dump.NewTapConn(
			s.serverConn.Conn.Conn,
			dw,
			dump.DirClientToServer,
			dump.DirServerToClient,
		)
	}
}

func (s *Session) closeDump() {
	if s.dumpWriter == nil {
		return
	}

	if err := s.dumpWriter.Close(); err != nil {
		s.logger.WarnContext(s.ctx, "MySQL dump writer close failed", slog.Any("error", err))
	}

	s.dumpWriter = nil

	// The file is complete now; hand it to the uploader. No-op when uploads
	// are not configured, and it never blocks on the network.
	if s.connection != nil {
		s.server.dumpUploader.Finish(s.ctx, s.connection.UID)
	}
}
