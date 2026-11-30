package mssql

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"path/filepath"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"

	"github.com/fclairamb/dbbat/internal/cache"
	"github.com/fclairamb/dbbat/internal/dump"
	"github.com/fclairamb/dbbat/internal/proxy/shared"
	"github.com/fclairamb/dbbat/internal/proxy/upstream"
	"github.com/fclairamb/dbbat/internal/safe"
	"github.com/fclairamb/dbbat/internal/store"
)

// Session-level errors.
var (
	// ErrUnexpectedFirstMessage — the connection did not start with PRELOGIN.
	ErrUnexpectedFirstMessage = errors.New("mssql: connection did not start with a PRELOGIN message")
	// ErrExpectedLogin7 — the message after the handshake was not LOGIN7.
	ErrExpectedLogin7 = errors.New("mssql: expected a LOGIN7 message")
	// ErrMARSUnsupported — the client insisted on Multiple Active Result Sets.
	ErrMARSUnsupported = errors.New("mssql: MultipleActiveResultSets is not supported")
)

// session drives one client connection: the TDS handshake, authentication
// against dbbat's own users, the upstream login, and then the relay.
type session struct {
	server *Server
	conn   net.Conn
	logger *slog.Logger

	// stream is what TDS is read from and written to. It starts as the raw
	// socket, becomes the TLS session after an encapsulated handshake, and —
	// for ENCRYPT_OFF — reverts to the raw socket once LOGIN7 has been read.
	stream *revertibleConn

	// pkt frames TDS packets over stream.
	pkt *packetRW

	// encryption records what the PRELOGIN negotiation decided.
	encryption encryptionMode

	// Populated by authenticate.
	user     *store.User
	database *store.Server
	grant    *store.Grant

	// upstream is the authenticated TDS connection to the target.
	upstream *UpstreamConn

	// connection is the dbbat audit record: inserted once the upstream is up,
	// closed on teardown.
	connection *store.Connection

	// connUID is generated up front (store.NewConnectionUID), before
	// connectUpstream runs, so the upstream LOGIN7 AppName can be tagged
	// with it (shared.BuildUpstreamName's "c=" field) before the row backing
	// it exists. recordConnection pins the row to this exact value via
	// store.WithUID.
	connUID uuid.UUID

	// dumpWriter captures the post-auth packet stream when captures are
	// enabled. dumpMu guards it, because the two relay pumps tap it from
	// different goroutines.
	dumpWriter *dump.Writer
	dumpMu     sync.Mutex

	// clientWriteMu serializes writes on the client codec. Both relay pumps
	// write there now: the upstream→client pump forwards responses, and the
	// client→upstream pump answers a blocked statement itself. packetRW is not
	// safe for concurrent use, and its outbound packet id is shared state.
	clientWriteMu sync.Mutex

	// clientMsgs carries complete client messages from the reader goroutine to
	// the forward pump. clientGone is closed when the reader stops for any
	// reason, which is what an approval hold waits on to notice a client that
	// walked away; clientErr is why it stopped, reported by the pump once the
	// queue is drained. done is closed by the relay's teardown so the reader
	// never blocks forever handing a message to a pump that has died.
	//
	// This is the SQL Server proxy's substitute for shared.WatchedConn, which
	// the other protocols park below TLS: here the reader sits *above* TLS, on
	// the TDS codec, because a hold has to be released by an in-band ATTENTION
	// and a byte-level watcher below TLS would only ever see records.
	clientMsgs  chan clientMessage
	clientGone  chan struct{}
	done        chan struct{}
	clientErrMu sync.Mutex
	clientErr   error

	// Wire-level byte counters for the client-facing socket. lastBytesSnapshot
	// is what makes each query's bytes_transferred a delta rather than a total.
	//
	// statsMu guards lastBytesSnapshot and the in-session grant counters. The
	// forward pump serializes requests, so the request pump (which records a
	// blocked statement) and the response pump (which records a completed one)
	// do not overlap — but only the turn bookkeeping below establishes that,
	// and an unsynchronized counter is a race whether or not it is ever
	// observed.
	statsMu           sync.Mutex
	bytesFromClient   *atomic.Int64
	bytesToClient     *atomic.Int64
	lastBytesSnapshot int64

	// guard enforces the grant's expiry / bandwidth / revocation mid-stream;
	// revocation is signaled when the grant is revoked under a live session.
	guard *shared.LimitGuard

	// statementLimit is this session's resolved per-statement limit (0 = no limit), stamped
	// at auth; statementClock marks the statement currently executing upstream.
	//
	// SQL Server has no server-side statement timeout — the query timeout every
	// driver exposes is a client-side one — so on this protocol the watchdog is
	// the whole of layer 1 and layer 2, and the ATTENTION token is the cancel.
	statementLimit time.Duration
	statementClock shared.StatementClock

	// upstreamWriteMu serializes writes on the upstream leg. The forward pump
	// is the ordinary writer; the watchdog's cancel is the other one.
	upstreamWriteMu sync.Mutex

	// termination records why dbbat ended this session, when dbbat is what
	// ended it.
	terminationMu sync.Mutex
	termination   store.Termination
	revocation    *cache.RevocationHandle
	// usage is this session's share of its grant's quota consumption, so the
	// grant's quotas are one budget across all its sessions. Nil when the
	// grant has no quota.
	usage *cache.UsageHandle
	// liveSession is signaled when an admin ends *this* session. Registered in
	// recordConnection rather than next to the revocation handle, because it is
	// keyed by the connection uid, which does not exist until the row does.
	liveSession *cache.SessionHandle

	// approvalGate implements pattern-triggered approval holds; publisher
	// pushes this session's activity onto the live event stream. (The plain
	// `stream` name is already taken by the TDS byte stream above.)
	approvalGate *shared.ApprovalGate
	publisher    *shared.StreamPublisher

	// heldQueryUID is the statement currently parked on a human, uuid.Nil
	// otherwise. holdArmed says a hold is being taken but its uid is not known
	// yet — the window between the gate registering the hold and announcing its
	// uid, which an ATTENTION can land in.
	//
	// The three flags are the fate of an ATTENTION the reader took off the wire
	// rather than forwarded, and they are deliberately distinct:
	//   - armedCancel: consumed inside the arm window, with no uid to arbitrate
	//     it yet. Undecided — setHeldQuery turns it into one of the other two.
	//   - attentionAckDue: the cancel won, so the statement it canceled owes the
	//     client a DONE_ATTN.
	//   - attentionUpstreamDue: the cancel lost to a human approver, so the
	//     statement is going to run and the ATTENTION has to be put back on the
	//     upstream leg behind it.
	heldMu               sync.Mutex
	heldQueryUID         uuid.UUID
	holdArmed            bool
	armedCancel          bool
	attentionAckDue      bool
	attentionUpstreamDue bool

	// pending is the statement whose response is currently being accounted
	// for. One slot is enough because the forward pump serializes requests
	// itself (see turnMu below) rather than trusting the client to alternate;
	// MARS is refused in PRELOGIN because it would break that too. The two
	// relay pumps hand it over, hence the mutex.
	pendingMu sync.Mutex
	pending   *pendingQuery

	// turnMu guards whose turn it is on the upstream leg. requestDue says a
	// request was claimed (it may be in interception, on an approval hold, or
	// forwarded) and its response EOM has not been seen; attentionDue says an
	// ATTENTION went upstream and its DONE_ATTN acknowledgement has not been
	// seen. The forward pump sends the next request only once both are clear,
	// so a client that pipelines requests cannot make one response be
	// attributed to another request. turnFree is closed, and dropped, when the
	// leg becomes free while the pump waits on it.
	turnMu       sync.Mutex
	requestDue   bool
	attentionDue bool
	turnFree     chan struct{}

	// accountant walks the response token stream of the message currently
	// arriving. Only the upstream→client pump ever touches it.
	accountant *resultAccountant

	// prepared maps a prepared-statement handle the upstream handed back onto
	// the statement text that was validated when it was prepared, so an
	// sp_execute is enforced on the SQL it actually runs. Written by the
	// response accountant and read by the request hook, hence the mutex.
	preparedMu sync.Mutex
	prepared   map[int64]string

	// onClientMessage / onServerPacket are the interception seams the relay
	// pumps call — see relay.go, intercept.go and result.go.
	onClientMessage clientMessageHook
	onServerPacket  serverPacketHook
}

// setHeldQuery records (or clears) the statement currently parked on a human.
// It is the approval gate's OnPending callback, so it runs on the session
// goroutine just before the gate blocks.
//
// It also closes a race the reader goroutine cannot close on its own: an
// ATTENTION that arrives between the gate registering the hold and announcing
// its uid finds no uid to cancel. The reader records that it saw one, and the
// cancel is applied here, the instant the uid exists.
func (s *session) setHeldQuery(uid uuid.UUID) {
	s.heldMu.Lock()
	s.heldQueryUID = uid

	// Clearing the uid is the gate saying the hold is over, so the cancel
	// window closes with it rather than a few instructions later when
	// holdIfNeeded's own defer runs. Otherwise a cancel landing in that sliver
	// — after an *approved* hold, with no uid left to check — would be swallowed
	// against a statement that is about to run for real, and the client would
	// wait forever for an acknowledgement nothing owes it.
	if uid == uuid.Nil {
		s.holdArmed = false
	}

	catchUp := uid != uuid.Nil && s.armedCancel
	if catchUp {
		s.armedCancel = false
	}

	s.heldMu.Unlock()

	if !catchUp {
		return
	}

	// The registry arbitrates, here as on the reader's own path, and
	// resolveHoldCanceled marks the acknowledgement the client is owed only
	// when it wins — so the arm window decides what the client is owed on
	// exactly the same condition the normal path does, rather than optimism.
	//
	// When it loses, a human approved inside the window and the statement is
	// about to run. The ATTENTION was already consumed off the wire, so the
	// forward pump has to re-emit it behind that statement.
	if !s.resolveHoldCanceled(uid) {
		s.deferAttentionUpstream()
	}
}

// cumulativeClientBytes returns the running total of client-side bytes.
func (s *session) cumulativeClientBytes() int64 {
	var total int64

	if s.bytesFromClient != nil {
		total += s.bytesFromClient.Load()
	}

	if s.bytesToClient != nil {
		total += s.bytesToClient.Load()
	}

	return total
}

// takeByteDelta returns the client-side bytes seen since the last call, and
// resets the mark.
func (s *session) takeByteDelta() int64 {
	s.statsMu.Lock()
	defer s.statsMu.Unlock()

	total := s.cumulativeClientBytes()
	delta := total - s.lastBytesSnapshot
	s.lastBytesSnapshot = total

	return delta
}

// chargeGrant advances the in-session quota counters, so the next quota check
// reflects the statement just accounted for rather than what the grant looked
// like at login.
func (s *session) chargeGrant(bytesTransferred int64) {
	s.statsMu.Lock()
	defer s.statsMu.Unlock()

	if s.grant != nil {
		s.grant.QueryCount++
		s.usage.AddQueries(1)
		s.grant.BytesTransferred += bytesTransferred
	}
}

// checkGrantQuotas re-evaluates the grant's expiry and quotas under the lock
// that guards the counters chargeGrant advances.
func (s *session) checkGrantQuotas() error {
	s.statsMu.Lock()
	defer s.statsMu.Unlock()

	return checkQuotas(s.grant, s.usage)
}

// newSession prepares a session over an accepted connection.
//
// The client socket is wrapped in a CountingConn before anything else touches
// it, and below the TLS layer that is installed later by switching the
// revertible stream, so every byte of the client leg — TLS records included —
// is counted exactly once.
//
// Unlike the other proxies there is no shared.WatchedConn underneath: this
// protocol keeps the client leg read at all times by a goroutine of its own,
// sitting on the TDS codec rather than on the socket. See readClientMessages.
func newSession(conn net.Conn, server *Server) *session {
	_ = shared.EnableClientKeepAlive(conn)

	bytesFromClient := &atomic.Int64{}
	bytesToClient := &atomic.Int64{}

	counted := shared.NewCountingConn(conn, bytesFromClient, bytesToClient)

	stream := newRevertibleConn(counted)
	pkt := newPacketRW(stream)
	pkt.setSPID(server.nextSPID())

	return &session{
		server:          server,
		conn:            counted,
		logger:          server.logger,
		stream:          stream,
		pkt:             pkt,
		clientMsgs:      make(chan clientMessage, clientReadAhead),
		clientGone:      make(chan struct{}),
		done:            make(chan struct{}),
		bytesFromClient: bytesFromClient,
		bytesToClient:   bytesToClient,
		prepared:        make(map[int64]string),
		connUID:         store.NewConnectionUID(),
	}
}

// Run drives the session lifecycle:
//  1. PRELOGIN, the encapsulated TLS handshake, LOGIN7
//  2. authenticate the client against dbbat's users / API keys, resolve the
//     target database and its grant
//  3. open the upstream with the stored credentials, replaying the client's
//     own LOGIN7 with those credentials swapped in
//  4. record the connection, start the capture
//  5. hand the upstream's login response to the client and relay
//
// The returned error describes why the session ended. A refusal the client was
// properly told about returns nil: it is an outcome, not a fault.
func (s *session) Run(ctx context.Context) error {
	// The whole PRELOGIN → TLS → LOGIN7 exchange runs under the shared pre-auth
	// window: a client that opens a socket and says nothing must not hold a
	// goroutine forever.
	if err := shared.ArmPreAuthDeadline(s.conn, s.server.preAuth.Timeout()); err != nil {
		return fmt.Errorf("mssql: set handshake deadline: %w", err)
	}

	client, err := s.readPrelogin()
	if err != nil {
		return err
	}

	if err := s.handlePrelogin(ctx, client); err != nil {
		return err
	}

	login, err := s.readLogin7()
	if err != nil {
		return err
	}

	// ENCRYPT_OFF encrypts the login packet and nothing else: now that LOGIN7
	// has been read, both ends drop back to cleartext TDS.
	if s.encryption == encryptionLoginOnly {
		s.stream.revert()
		s.logger.DebugContext(ctx, "MSSQL reverted to cleartext after the login packet",
			slog.Any("remote_addr", s.conn.RemoteAddr()))
	}

	s.pkt.SetPacketSize(int(login.PacketSize))

	s.logger.InfoContext(ctx, "MSSQL handshake completed",
		slog.Any("remote_addr", s.conn.RemoteAddr()),
		slog.String("user", login.UserName),
		slog.String("database", login.Database),
		slog.String("tds_version", tdsVersionName(login.TDSVersion)),
		slog.String("client_library", login.CltIntName),
		slog.String("encryption", s.encryption.String()))

	if err := login.Validate(); err != nil {
		return s.reject(ctx, login.UserName, err)
	}

	if err := s.authenticate(ctx, login); err != nil {
		s.logger.InfoContext(ctx, "MSSQL authentication refused",
			slog.Any("remote_addr", s.conn.RemoteAddr()),
			slog.String("user", login.UserName),
			slog.String("database", login.Database),
			slog.Any("error", err))

		return s.reject(ctx, login.UserName, err)
	}

	// Register the live session so an admin revoke can signal it, and arm the
	// guard that enforces expiry / bandwidth / revocation mid-stream.
	s.revocation = s.server.store.Revocations().Register(s.grant.UID)
	// Resolve the per-statement limit once, next to the grant it comes from.
	s.statementLimit = s.server.statementTimeouts.For(ctx, s.grant)

	// Share the grant's quota consumption with its other sessions.
	s.usage = shared.RegisterGrantUsage(s.server.store.Usage(), s.grant, s.bytesFromClient, s.bytesToClient)

	s.guard = shared.NewLimitGuard(s.grant, s.bytesFromClient, s.bytesToClient).
		WithRevocation(s.revocation.Flag()).
		WithUsage(s.usage).
		WithStatementTimeout(s.statementLimit, shared.StatementTimeoutGrace, &s.statementClock)

	defer s.deregisterRevocation()

	if err := s.connectUpstream(ctx, login); err != nil {
		// The upstream's own message is for the operator, not the client: it
		// can name hosts and stored credentials. The client gets the class of
		// failure and nothing else.
		s.logger.WarnContext(ctx, "MSSQL upstream connect failed",
			slog.String("user", s.user.Username),
			slog.String("database", s.database.Name),
			slog.Any("error", err))

		return s.reject(ctx, login.UserName, ErrUpstreamConnect)
	}

	defer s.closeUpstream(ctx)

	return s.serve(ctx)
}

// serve runs everything that only makes sense once both legs are up: the audit
// record, the capture, the forwarded login response, and the relay itself.
func (s *session) serve(ctx context.Context) error {
	if err := s.recordConnection(ctx); err != nil {
		// An audit insert failure must not take the session down — log it and
		// carry on, as the other proxies do.
		s.logger.WarnContext(ctx, "MSSQL connection insert failed", slog.Any("error", err))
	}

	defer s.recordDisconnect(ctx)

	s.startDumpIfConfigured(ctx)
	defer s.closeDump(ctx)

	// The handshake deadline must go before the relay starts: a session is
	// allowed to sit idle for as long as the client keeps it open.
	if err := shared.ClearPreAuthDeadline(s.conn); err != nil {
		return fmt.Errorf("mssql: clear handshake deadline: %w", err)
	}

	// The client gets the upstream's own login response — LOGINACK, the
	// ENVCHANGEs for database/collation/packet size, any INFO messages — rather
	// than something dbbat synthesized, so it sees the real server it is
	// talking to.
	if err := s.pkt.WriteMessage(packetTypeReply, s.upstream.LoginResponse); err != nil {
		return err
	}

	// Watchdog: tears the session down the moment a time / bandwidth /
	// revocation limit is crossed, without waiting for the next statement.
	watchCtx, cancelWatch := context.WithCancel(ctx)
	defer cancelWatch()

	up := s.upstream
	clientConn := s.conn

	// RunWatchdog, not RunGuarded, and on this protocol it is the whole of the
	// enforcement: MSSQL has no mid-stream guard.Check() on the relay's hot path
	// the way Oracle and PostgreSQL do, so a watchdog that merely survived its
	// own panic would leave the session running with no expiry, no byte quota and
	// no revocation check at all. The teardown closes both conns — what
	// onLimitViolation does, minus the logging that may be what panicked.
	go safe.RunWatchdog(watchCtx, s.logger, relayNameWatchdog, func() {
		s.guard.Watch(watchCtx, shared.DefaultLimitPollInterval, func(err error) {
			s.onLimitViolation(ctx, up, clientConn, err)
		})
	}, func() {
		closeSessionConns(up, clientConn)
	})

	// Install the interception seams the relay pumps already call. Nothing
	// about the pumps changes; this is where stage 3 plugs in.
	s.onClientMessage = s.interceptClientMessage
	s.onServerPacket = s.accountServerPacket

	s.logger.InfoContext(ctx, "MSSQL session ready",
		slog.String("user", s.user.Username),
		slog.String("database", s.database.Name),
		slog.Bool("upstream_tls", s.upstream.TLS),
		slog.Any("remote_addr", s.conn.RemoteAddr()))

	return s.relay(ctx)
}

// onDatabaseSwitched ends the session when the upstream reports it moved to a
// database its grant does not cover.
//
// Called from the response pump before the packet carrying the ENVCHANGE is
// forwarded, so the client never sees the switch confirmed, and no statement
// after it can be logged, quota-charged or approved against the granted
// database. The statement refusals should make this unreachable; it exists for
// the spelling they do not know.
func (s *session) onDatabaseSwitched(ctx context.Context, database string) {
	s.logger.WarnContext(ctx, "terminating MSSQL session: upstream switched to another database",
		slog.String("switched_to", database))

	t := shared.TerminationFor(shared.ErrDatabaseSwitched, s.guard, s.heldQuery())
	t.Detail = "switched to " + database

	s.recordTermination(t)
	closeSessionConns(s.upstream, s.conn)
}

// onLimitViolation force-closes both legs when the watchdog trips.
func (s *session) onLimitViolation(ctx context.Context, up *UpstreamConn, clientConn net.Conn, err error) {
	s.logger.WarnContext(ctx, "terminating MSSQL session: limit crossed mid-stream",
		slog.Any("error", err))

	s.noteTermination(err)
	s.cancelUpstreamStatement(ctx)

	closeSessionConns(up, clientConn)
}

// attentionSettleDelay is how long the teardown waits after sending the
// ATTENTION before dropping the sockets.
//
// Closing immediately risks an RST that discards the cancel the proxy just
// wrote, which would leave the server executing a statement nobody is reading —
// exactly the outcome the cancel exists to prevent. The wait is not a drain:
// the response pump owns the upstream reader, so there is nobody here to read
// the DONE_ATTN, and the session is going away regardless.
const attentionSettleDelay = 150 * time.Millisecond

// cancelUpstreamStatement sends the TDS ATTENTION that aborts the request the
// upstream is currently executing.
//
// This is the whole of the cancel story on SQL Server: there is no server-side
// statement timeout to have ended it politely, and no out-of-band KILL that
// dbbat's stored credentials can be assumed to have rights for. Unlike
// PostgreSQL and MySQL it needs no second connection — ATTENTION is defined to
// be sent on the same connection as the request it interrupts, which is why the
// upstream write lock exists.
func (s *session) cancelUpstreamStatement(ctx context.Context) {
	if !s.statementClock.Running() {
		return
	}

	if err := s.writeUpstreamAttention(); err != nil {
		s.logger.WarnContext(ctx, "failed to cancel the upstream statement",
			slog.Any("error", err))

		return
	}

	s.logger.InfoContext(ctx, "canceled the upstream statement with an ATTENTION")

	time.Sleep(attentionSettleDelay)
}

// noteTermination records why dbbat is ending this session. First writer wins.
func (s *session) noteTermination(err error) {
	s.recordTermination(shared.TerminationFor(err, s.guard, s.heldQuery()))
}

// recordTermination keeps t as the termination reason. First writer wins.
func (s *session) recordTermination(t store.Termination) {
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
func (s *session) recordedTermination() store.Termination {
	s.terminationMu.Lock()
	defer s.terminationMu.Unlock()

	return s.termination
}

// heldQuery is the uid of the statement currently parked on a human, uuid.Nil
// when nothing is.
func (s *session) heldQuery() uuid.UUID {
	s.heldMu.Lock()
	defer s.heldMu.Unlock()

	return s.heldQueryUID
}

// closeSessionConns drops both sockets, which is how a session is ended from
// outside its pumps: whichever pump is parked in a read or write returns, relay
// unblocks the other, and the session tears down. Split out of onLimitViolation
// so the watchdog's panic guard can perform the same teardown without
// re-entering whatever panicked.
//
// It takes the conns rather than reading them off the session because the
// watchdog captured its locals to stay clear of the mutable fields. Safe to call
// twice, and safe concurrently with a blocked read/write.
func closeSessionConns(up *UpstreamConn, clientConn net.Conn) {
	if up != nil {
		_ = up.Close()
	}

	if clientConn != nil {
		_ = clientConn.Close()
	}
}

// deregisterRevocation drops this session's revocation handle, and its
// live-session handle with it.
func (s *session) deregisterRevocation() {
	if s.connection != nil {
		s.server.store.Sessions().Deregister(s.connection.UID, s.liveSession)
	}

	s.usage.Release()

	if s.grant == nil || s.revocation == nil {
		return
	}

	s.server.store.Revocations().Deregister(s.grant.UID, s.revocation)
}

// connectUpstream opens the upstream session with the stored credentials,
// decrypted in memory through the per-database AAD key. The decrypted password
// never leaves this call chain and is never logged.
//
// The connect itself is ConnectUpstream — the same call the connectivity check
// makes, so the two cannot drift on ssl_mode policy or login shape.
func (s *session) connectUpstream(ctx context.Context, login *Login7) error {
	if err := s.database.DecryptPassword(s.server.encryptionKey); err != nil {
		return fmt.Errorf("decrypt upstream password: %w", err)
	}

	up, err := ConnectUpstream(ctx, s.dialUpstream, upstream.MSSQLConfig{
		Host:     s.database.Host,
		Port:     s.database.Port,
		Username: s.database.Username,
		Password: s.database.Password,
		Database: s.database.DatabaseName,
		AppName:  buildUpstreamAppName(s.user.Username, s.connUID, login.AppName),
		SSLMode:  s.database.SSLMode,
	}, login)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrUpstreamConnect, err)
	}

	s.upstream = up

	s.logger.DebugContext(ctx, "upstream SQL Server connected",
		slog.String("addr", net.JoinHostPort(s.database.Host, strconv.Itoa(s.database.Port))),
		slog.String("user", s.database.Username),
		slog.String("database", s.database.DatabaseName),
		slog.Bool("tls", up.TLS))

	return nil
}

// dialUpstream opens the transport to the target: a direct TCP dial, or a
// tunnel through the SSH bastion chain when the server row's via_uid is set.
func (s *session) dialUpstream(ctx context.Context) (net.Conn, error) {
	return shared.DialUpstream(ctx, s.server.store, s.server.encryptionKey, s.database)
}

// recordConnection inserts the dbbat audit row for this session.
func (s *session) recordConnection(ctx context.Context) error {
	conn, err := s.server.store.CreateConnection(
		ctx,
		s.user.UID,
		s.database.UID,
		store.ExtractSourceIP(s.conn.RemoteAddr()),
		// s.connUID was generated in newSession, before connectUpstream
		// tagged the upstream LOGIN7 AppName with it — pin the row to the
		// same value rather than letting CreateConnection mint its own.
		store.WithUID(s.connUID),
		store.WithUpstreamTLS(s.upstream.TLS),
		store.WithGrantUID(s.grant.UID),
	)
	if err != nil {
		return fmt.Errorf("create connection: %w", err)
	}

	s.connection = conn

	// Now that the session has a uid an admin can name, register it and let the
	// guard watch the flag. Still on the session's own goroutine, before the
	// watchdog starts, so attaching to the already-built guard races nothing.
	s.liveSession = s.server.store.Sessions().Register(conn.UID)
	s.guard.WithTermination(s.liveSession)

	// The quota refresh reads this connection from memory, not the store.
	s.usage.SetConnection(conn.UID)

	//nolint:contextcheck // the gate holds no context of its own; each Hold gets the caller's
	s.approvalGate = shared.NewApprovalGate(s.server.approvalDeps, shared.ApprovalDialectStandard, s.grant, conn.UID, s.user, s.database.Name)
	s.publisher = shared.NewStreamPublisher(s.server.approvalDeps, conn.UID, s.user, s.database.Name).
		WithApprovals(s.approvalGate)
	s.publisher.Connection(ctx, shared.ConnectionOpened)

	return nil
}

// recordDisconnect closes the audit row.
func (s *session) recordDisconnect(ctx context.Context) {
	s.publisher.Connection(ctx, shared.ConnectionClosed)

	if s.connection == nil {
		return
	}

	termination := s.recordedTermination()

	// The statement that was in flight never got a response, so nothing else
	// will ever complete its row: say why here, before the session record
	// closes. A client that sends a statement and hangs up straight away still
	// had it forwarded and executed upstream, so dropping it would leave a
	// statement that may have changed data out of the query history and the
	// per-connection chain. First, so the bytes streamed for it are charged to
	// it rather than to the bytes-only flush below. Synchronous, so the row is
	// in the chain before CloseConnectionWithReason seals it.
	if pending := s.takePending(); pending != nil {
		errText := errClientDisconnectedMidResponse
		if termination.Set() {
			errText = termination.Message()
		}

		s.recordQuerySync(ctx, pending, queryOutcome{queryError: &errText})
	}

	// Flush any client-side bytes not yet attributed to a statement, so a
	// session's connection total is honest even when it ends mid-response.
	if delta := s.takeByteDelta(); delta > 0 {
		if err := s.server.store.IncrementConnectionBytes(ctx, s.connection.UID, delta); err != nil {
			s.logger.DebugContext(ctx, "MSSQL trailing byte flush failed",
				slog.Any("connection_id", s.connection.UID),
				slog.Any("error", err))
		}
	}

	if termination.Set() {
		// "terminated" before "closed": why, then that.
		s.publisher.ConnectionWithReason(ctx, shared.ConnectionTerminated, termination.Reason)
	}

	if err := s.server.store.CloseConnectionWithReason(ctx, s.connection.UID, termination); err != nil {
		s.logger.WarnContext(ctx, "MSSQL connection close failed",
			slog.Any("connection_id", s.connection.UID),
			slog.Any("error", err))
	}
}

// startDumpIfConfigured opens a packet capture for this session and taps the
// client-leg codec into it.
//
// The tap sits on the codec rather than around the socket on purpose: on an
// encrypted client leg a socket-level tap records TLS records and nothing
// legible, whereas the codec sees the TDS packets themselves. Only the post-auth
// stream is captured, matching the other proxies — the handshake is already over
// by the time this runs.
func (s *session) startDumpIfConfigured(ctx context.Context) {
	if s.server.dumpConfig.Dir == "" || s.connection == nil {
		return
	}

	dumpPath := filepath.Join(s.server.dumpConfig.Dir, s.connection.UID.String()+dump.FileExt)

	writer, err := dump.NewWriter(dumpPath, dump.Header{
		SessionID: s.connection.UID.String(),
		Protocol:  dump.ProtocolMSSQL,
		StartTime: time.Now(),
		Connection: map[string]any{
			"database":      s.database.DatabaseName,
			"user":          s.user.Username,
			"upstream_addr": net.JoinHostPort(s.database.Host, strconv.Itoa(s.database.Port)),
			"protocol":      s.database.Protocol,
		},
	}, s.server.dumpConfig.MaxSize)
	if err != nil {
		s.logger.WarnContext(ctx, "MSSQL dump writer create failed", slog.Any("error", err))

		return
	}

	s.dumpWriter = writer

	s.pkt.setTaps(
		func(frame []byte) { s.dumpPacket(dump.DirClientToServer, frame) },
		func(frame []byte) { s.dumpPacket(dump.DirServerToClient, frame) },
	)
}

// dumpPacket records one framed packet. The two relay pumps call it
// concurrently, hence the lock.
func (s *session) dumpPacket(direction byte, frame []byte) {
	s.dumpMu.Lock()
	defer s.dumpMu.Unlock()

	if s.dumpWriter == nil {
		return
	}

	_ = s.dumpWriter.WritePacket(direction, frame)
}

// closeDump finishes the capture and hands it to the uploader.
func (s *session) closeDump(ctx context.Context) {
	s.dumpMu.Lock()
	writer := s.dumpWriter
	s.dumpWriter = nil
	s.dumpMu.Unlock()

	if writer == nil {
		return
	}

	if err := writer.Close(); err != nil {
		s.logger.WarnContext(ctx, "MSSQL dump writer close failed", slog.Any("error", err))
	}

	// The file is complete now; hand it to the uploader. Finish is a no-op on a
	// nil uploader, which is the default when uploads are not configured.
	if s.connection != nil {
		s.server.dumpUploader.Finish(ctx, s.connection.UID)
	}
}

// readPrelogin reads and parses the first message, which must be PRELOGIN.
func (s *session) readPrelogin() (*preloginMessage, error) {
	msgType, payload, err := s.pkt.ReadMessage()
	if err != nil {
		// A TCP health check opens the socket and closes it without a byte, so
		// this read is where every probe lands. Demote only that exact case —
		// zero bytes read on this connection, ever — and leave a hang-up
		// mid-PRELOGIN (a truncated client) as it was.
		if silent := shared.ClientDisconnectedBeforeStartup(s.bytesFromClient.Load(), err); silent != nil {
			return nil, silent
		}

		return nil, err
	}

	if msgType != packetTypePrelogin {
		return nil, fmt.Errorf("%w: got %s", ErrUnexpectedFirstMessage, packetTypeName(msgType))
	}

	return parsePrelogin(payload)
}

// handlePrelogin answers the client's PRELOGIN and, when the negotiation calls
// for it, runs the encapsulated TLS handshake.
func (s *session) handlePrelogin(ctx context.Context, client *preloginMessage) error {
	s.logger.DebugContext(ctx, "MSSQL PRELOGIN received",
		slog.Any("remote_addr", s.conn.RemoteAddr()),
		slog.Any("options", client.optionNames()),
		slog.String("instance", client.InstanceName()),
		slog.String("client_encryption", encryptionName(client.Encryption())))

	response, mode, negotiateErr := negotiateEncryption(client.Encryption(), s.server.tlsConfig != nil)
	s.encryption = mode

	// The PRELOGIN *response* is a Tabular Result (0x04) packet, not a PRELOGIN
	// (0x12) one — an asymmetry in MS-TDS that clients enforce strictly
	// (go-mssqldb refuses anything else outright). The TLS handshake packets
	// that follow go back to 0x12 in both directions.
	if err := s.pkt.WriteMessage(packetTypeReply, buildPreloginResponse(client, response).serialize()); err != nil {
		return err
	}

	// The negotiation failure is reported *after* the response, so the client
	// learns why it is being refused instead of seeing the socket drop.
	if negotiateErr != nil {
		return negotiateErr
	}

	if client.MARSRequested() {
		// The response already answered MARS=0x00. Clients that require it
		// give up on their own; saying so here makes the proxy log explain it.
		s.logger.InfoContext(ctx, "MSSQL client requested MARS, which dbbat refuses",
			slog.Any("remote_addr", s.conn.RemoteAddr()))
	}

	if mode == encryptionNone {
		return nil
	}

	return s.performTLSHandshake(ctx)
}

// performTLSHandshake runs the TLS handshake encapsulated in PRELOGIN packets,
// then switches the session's stream to the TLS session.
func (s *session) performTLSHandshake(ctx context.Context) error {
	adapter := newHandshakeConn(s.conn, s.pkt)
	tlsConn := tls.Server(adapter, s.server.tlsConfig)

	if err := tlsConn.HandshakeContext(ctx); err != nil {
		return fmt.Errorf("mssql: encapsulated TLS handshake: %w", err)
	}

	// Order matters: stop encapsulating (flushing whatever the handshake left
	// pending) before any application byte is written, or the first TLS record
	// after the handshake would still be wrapped in a TDS packet.
	if err := adapter.deactivate(); err != nil {
		return err
	}

	s.stream.switchTo(tlsConn)

	s.logger.DebugContext(ctx, "MSSQL TLS handshake completed",
		slog.Any("remote_addr", s.conn.RemoteAddr()),
		slog.String("version", tlsVersionName(tlsConn.ConnectionState().Version)),
		slog.String("mode", s.encryption.String()))

	return nil
}

// readLogin7 reads and parses the LOGIN7 message.
func (s *session) readLogin7() (*Login7, error) {
	msgType, payload, err := s.pkt.ReadMessage()
	if err != nil {
		return nil, err
	}

	if msgType != packetTypeLogin7 {
		return nil, fmt.Errorf("%w: got %s", ErrExpectedLogin7, packetTypeName(msgType))
	}

	return parseLogin7(payload)
}

// reject reports a refusal to the client as a proper login failure, so the
// driver surfaces the reason instead of a closed socket.
//
// What the client is told comes from clientMessageFor, which derives it from
// the class of failure alone — never from the underlying error's text.
func (s *session) reject(ctx context.Context, username string, reason error) error {
	number, message := clientMessageFor(username, reason)

	if err := s.pkt.WriteMessage(packetTypeReply, buildLoginFailure(number, message)); err != nil {
		return err
	}

	s.logger.InfoContext(ctx, "MSSQL login rejected",
		slog.Any("remote_addr", s.conn.RemoteAddr()),
		slog.Any("reason", reason))

	return nil
}

// tlsVersionName renders a negotiated TLS version for logs.
func tlsVersionName(v uint16) string {
	switch v {
	case tls.VersionTLS10:
		return "1.0"
	case tls.VersionTLS11:
		return "1.1"
	case tls.VersionTLS12:
		return "1.2"
	case tls.VersionTLS13:
		return "1.3"
	default:
		return fmt.Sprintf("%#04x", v)
	}
}
