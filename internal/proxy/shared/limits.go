package shared

import (
	"context"
	"errors"
	"sync/atomic"
	"time"

	"github.com/fclairamb/dbbat/internal/cache"
	"github.com/fclairamb/dbbat/internal/store"
)

// Limit-enforcement errors shared across proxy implementations. They are
// surfaced both at command boundaries (a new query rejected because the grant
// is exhausted/expired) and mid-stream (a running query aborted the moment a
// limit is crossed).
var (
	// ErrByteQuotaExceeded indicates the grant's max_bytes_transferred quota
	// was crossed while data was flowing.
	ErrByteQuotaExceeded = errors.New("bandwidth quota exceeded for this grant")
	// ErrGrantExpired indicates the grant's expiry time passed while the
	// session was still open.
	ErrGrantExpired = errors.New("grant expired")
	// ErrDatabaseSwitched indicates the upstream reported that the session's
	// database changed to one its grant was not issued on (SQL Server's
	// ENVCHANGE). The statement refusals are meant to make that impossible;
	// this is the backstop for a spelling they do not know.
	ErrDatabaseSwitched = errors.New("session switched to another database")
	// ErrGrantRevoked indicates the grant backing the session was revoked
	// (by an admin, via the API) while the connection was still live.
	ErrGrantRevoked = errors.New("grant revoked")
	// ErrStatementTimeout indicates a single statement ran past the grant's
	// per-statement limit (plus StatementTimeoutGrace) and dbbat canceled it
	// upstream and tore the session down.
	//
	// Unlike the three above, this one is not about the grant being over: the
	// grant is still perfectly valid, one statement was not. The session still
	// ends, because there is no protocol-independent way to fail one statement
	// mid-stream on five wire protocols, and because a client that got here
	// already ignored the server-side setting.
	ErrStatementTimeout = errors.New("statement timeout")
	// ErrAdminTerminated indicates this *specific* session was ended from
	// outside it — an admin calling POST /connections/{uid}/terminate, or this
	// process's poller catching up with a termination (or a grant revocation)
	// requested on another replica.
	//
	// Unlike the four above it says nothing about the grant: the user may
	// reconnect immediately under the same grant, which is exactly the
	// difference between terminating and revoking. The reason actually written
	// to the row comes from the session handle's TerminationRequest, not from
	// this sentinel — the cross-instance revocation arm signals through the
	// same flag and must still record `grant_revoked`.
	ErrAdminTerminated = errors.New("session terminated by an administrator")
)

// StatementTimeoutGrace is how long past the configured limit dbbat waits
// before killing the session itself.
//
// It is a constant, not a setting. The server-side setting (PostgreSQL's
// statement_timeout, MySQL's max_execution_time, MongoDB's maxTimeMS) is what
// normally ends the statement, with a clean protocol error and a surviving
// session; this watchdog only exists for the statement that outlived it — a
// protocol with no server-side knob at all (Oracle, SQL Server), a server that
// ignored it, or a client that unset it. Two seconds is the margin that lets
// the polite path win whenever it can, and matches the "+2 secondes" the design
// thread settled on.
const StatementTimeoutGrace = 2 * time.Second

// StatementClock marks when the oldest statement currently executing upstream
// was forwarded. Zero means the session is idle.
//
// It is deliberately a *forwarded*-at clock, not a received-at one: time a
// statement spends parked on an approval hold does not count against its own
// time limit, because during a hold the statement has not been sent anywhere
// and is costing the upstream database nothing. The server-side settings agree
// by construction — the server has not seen the statement yet.
//
// Written by whichever goroutine starts and completes statements for a
// protocol, read by the watchdog. An int64 of unix nanos rather than a
// time.Time so both sides are a single atomic operation with no lock.
type StatementClock struct {
	since atomic.Int64
}

// Start marks a statement as forwarded upstream *now*, if none is already being
// timed. Several statements can be in flight at once (PostgreSQL's extended
// protocol, MongoDB's pipelined ops), and the oldest is the one that matters:
// a session is over the limit when its longest-running statement is, so a
// later statement must never reset the clock and hide it.
func (c *StatementClock) Start() {
	if c == nil {
		return
	}

	c.StartAt(time.Now())
}

// StartAt is Start with the instant supplied, for tests and for re-arming the
// clock from a statement that started earlier (see Rearm).
func (c *StatementClock) StartAt(at time.Time) {
	if c == nil {
		return
	}

	c.since.CompareAndSwap(0, at.UnixNano())
}

// Stop clears the clock: nothing is executing upstream any more.
//
// Callers with more than one statement in flight call Rearm instead, so the
// remaining ones keep being timed from when *they* were forwarded.
func (c *StatementClock) Stop() {
	if c == nil {
		return
	}

	c.since.Store(0)
}

// Rearm points the clock at the oldest statement still in flight. A zero
// oldest is the same as Stop.
func (c *StatementClock) Rearm(oldest time.Time) {
	if c == nil {
		return
	}

	if oldest.IsZero() {
		c.since.Store(0)

		return
	}

	c.since.Store(oldest.UnixNano())
}

// Since returns when the oldest in-flight statement was forwarded, or the zero
// time when the session is idle.
func (c *StatementClock) Since() time.Time {
	if c == nil {
		return time.Time{}
	}

	ns := c.since.Load()
	if ns == 0 {
		return time.Time{}
	}

	return time.Unix(0, ns)
}

// Running reports whether a statement is currently being timed.
func (c *StatementClock) Running() bool {
	return c != nil && c.since.Load() != 0
}

// DefaultLimitPollInterval is how often the watchdog re-evaluates limits when
// no explicit interval is given. Small enough to cut a runaway stream promptly,
// large enough that the poll cost (two atomic loads + a time compare) is
// negligible.
const DefaultLimitPollInterval = 250 * time.Millisecond

// LimitGuard evaluates a grant's time-window and bandwidth limits against the
// live wire-byte counters. It is designed to be called on the data path:
// Check() performs at most two atomic loads and a wall-clock comparison, with
// no allocation and no locking.
//
// A guard built from a nil grant (or a grant with no limits) never trips, so
// callers can construct one unconditionally.
type LimitGuard struct {
	from *atomic.Int64
	to   *atomic.Int64

	// baseBytes is the grant's already-consumed byte total at guard
	// construction (before this session contributed anything). The live
	// counters accumulate this session's bytes on top of it, so
	// baseBytes + from + to is this session's view of the grant's running
	// total; usage (below) adds what the grant's other sessions moved since.
	//
	// "The grant's" total, not "this database's": a grant bound to a server
	// group covers every database in that group, and its quota is one budget
	// spanning all of them. The store computes it that way
	// (Store.populateGrantCounters), so this guard inherits group-wide
	// accounting with no change of its own — the byte ceiling is consumed by
	// whichever databases of the group the user connects to.
	baseBytes int64
	maxBytes  *int64

	// usage, when non-nil, is the session's share of its grant's consumption
	// reading. Its OtherBytes — what the grant's other sessions moved since
	// this one's snapshot, on this replica and, within one refresh, on the
	// others — is added to baseBytes + from + to, so parallel sessions draw on
	// one budget instead of each having its own.
	usage *cache.UsageHandle

	// expiresAt is the grant's end, stamped by the *store's* clock, and it is
	// deliberately compared here against the *process's* (see now, below) —
	// the one place dbbat knowingly mixes the two.
	//
	// Admission is the case that had to be fixed (grants.go, the OAuth/device
	// TTLs): there PostgreSQL evaluates the window, so a process-stamped one is
	// wrong for as long as the skew lasts and the effect has a threshold — a
	// grant that is refused outright, a TTL silently lengthened. Here there is
	// no threshold: the session is torn down `skew` early or late, on a window
	// that is minutes to hours long, and the clocks are NTP-close in practice.
	// Closing it would mean a database round trip per Check (i.e. per query and
	// per watchdog tick) to buy back milliseconds — so it stays open, on
	// purpose. GetActiveGrant remains the authoritative, store-clock check, and
	// it runs at every new connection.
	expiresAt time.Time

	// revoked, when non-nil, is the session's shared revocation flag. It is
	// flipped to true by the API's grant-revoke path (via the store's
	// RevocationRegistry). Checked on the data path so a revoked grant blocks
	// the next query and the watchdog tears the live connection down. nil when
	// there is no revocation to watch.
	revoked *atomic.Bool

	// terminated, when non-nil, is the session's shared termination handle,
	// raised by an admin ending this one session (or by the cross-instance
	// poller relaying such a request, or a grant revocation, from another
	// replica). Checked on the same data path as revoked, and for the same
	// reason: the flag is a single atomic load, so a terminate takes effect on
	// the next watchdog tick with no database round trip of its own.
	terminated *cache.SessionHandle

	// statementLimit is the grant's per-statement time limit (0 = none), and
	// statementGrace the margin past it the watchdog allows the server-side
	// setting to do the job first. statementClock is the session's shared
	// in-flight marker; nil when nothing drives one.
	statementLimit time.Duration
	statementGrace time.Duration
	statementClock *StatementClock

	// now is the clock, injectable for deterministic tests. Defaults to
	// time.Now.
	now func() time.Time
}

// NewLimitGuard builds a guard for grant, reading live traffic from the two
// atomic counters (either may be nil). grant may be nil — the resulting guard
// enforces nothing.
func NewLimitGuard(grant *store.Grant, from, to *atomic.Int64) *LimitGuard {
	g := &LimitGuard{
		from: from,
		to:   to,
		now:  time.Now,
	}

	if grant != nil {
		g.baseBytes = grant.BytesTransferred
		g.maxBytes = grant.MaxBytesTransferred()
		g.expiresAt = grant.ExpiresAt
	}

	return g
}

// WithRevocation attaches the session's shared revocation flag to the guard so
// Check/Watch also trip when the grant is revoked mid-session. Returns the
// guard for fluent construction. A nil flag is a no-op (nothing to watch),
// keeping the plain NewLimitGuard signature stable for callers/tests that don't
// track revocation.
func (g *LimitGuard) WithRevocation(revoked *atomic.Bool) *LimitGuard {
	if g == nil {
		return g
	}

	g.revoked = revoked

	return g
}

// WithUsage attaches the session's share of its grant's consumption reading
// (RegisterGrantUsage), so the byte quota counts the grant's other sessions
// too. A nil handle is a no-op. Returns the guard for fluent construction.
func (g *LimitGuard) WithUsage(usage *cache.UsageHandle) *LimitGuard {
	if g == nil {
		return g
	}

	g.usage = usage

	return g
}

// WithTermination attaches the session's live-session handle so Check/Watch
// also trip when somebody asks for *this* session to end. Returns the guard for
// fluent construction. A nil handle is a no-op, keeping the plain
// NewLimitGuard signature stable for callers and tests that don't register.
//
// It takes the handle rather than the bare flag (as WithRevocation does)
// because the reason travels with it: the poller signals a cross-instance grant
// revocation through this same flag, and the record must still say
// `grant_revoked`, not `admin_terminated`.
func (g *LimitGuard) WithTermination(h *cache.SessionHandle) *LimitGuard {
	if g == nil {
		return g
	}

	g.terminated = h

	return g
}

// TerminationRequest reports why this session was asked to end, or the zero
// value when it was not. Read by TerminationFor to build the record.
func (g *LimitGuard) TerminationRequest() cache.TerminationRequest {
	if g == nil {
		return cache.TerminationRequest{}
	}

	return g.terminated.Request()
}

// WithStatementTimeout arms the per-statement watchdog: once clock reports a
// statement has been executing upstream for longer than limit+grace, Check
// returns ErrStatementTimeout. Returns the guard for fluent construction.
//
// A non-positive limit or a nil clock disarms it, so callers can wire this
// unconditionally and let the grant decide.
func (g *LimitGuard) WithStatementTimeout(limit, grace time.Duration, clock *StatementClock) *LimitGuard {
	if g == nil {
		return g
	}

	if limit <= 0 || clock == nil {
		return g
	}

	if grace < 0 {
		grace = 0
	}

	g.statementLimit = limit
	g.statementGrace = grace
	g.statementClock = clock

	return g
}

// StatementLimit reports the armed per-statement limit, zero when none is.
// Read by the session for the error text it shows the client.
func (g *LimitGuard) StatementLimit() time.Duration {
	if g == nil {
		return 0
	}

	return g.statementLimit
}

// statementOverrun returns how long the oldest in-flight statement has been
// running when it is past limit+grace, and zero otherwise.
func (g *LimitGuard) statementOverrun() time.Duration {
	if g.statementLimit <= 0 || g.statementClock == nil {
		return 0
	}

	since := g.statementClock.Since()
	if since.IsZero() {
		return 0
	}

	elapsed := g.now().Sub(since)
	if elapsed <= g.statementLimit+g.statementGrace {
		return 0
	}

	return elapsed
}

// StatementOverrun reports how long the in-flight statement has been running,
// when it is already past the limit — the number the termination record and the
// client-facing error quote. Zero when nothing is over.
func (g *LimitGuard) StatementOverrun() time.Duration {
	if g == nil {
		return 0
	}

	return g.statementOverrun()
}

// liveBytes returns this session's cumulative client-side bytes so far.
func (g *LimitGuard) liveBytes() int64 {
	var total int64
	if g.from != nil {
		total += g.from.Load()
	}

	if g.to != nil {
		total += g.to.Load()
	}

	return total
}

// Check reports the first limit that has been crossed, or nil if the grant is
// still within bounds. Bandwidth is checked before expiry so the "gigabytes in
// seconds" case is attributed to the byte quota, but either is a valid abort
// reason.
func (g *LimitGuard) Check() error {
	if g == nil {
		return nil
	}

	// A human asking for this session to end outranks everything: it is the
	// most explicit instruction the guard can be given, and the reason it
	// carries is the one the operator will look for afterwards.
	if g.terminated.Terminated() {
		return ErrAdminTerminated
	}

	// Revocation is the most authoritative reason to stop: an admin explicitly
	// pulled access, so report it ahead of the incidental byte/time limits.
	if g.revoked != nil && g.revoked.Load() {
		return ErrGrantRevoked
	}

	if g.maxBytes != nil && g.baseBytes+g.liveBytes()+g.usage.OtherBytes() >= *g.maxBytes {
		return ErrByteQuotaExceeded
	}

	if !g.expiresAt.IsZero() && !g.now().Before(g.expiresAt) {
		return ErrGrantExpired
	}

	// Last: the three above mean the grant itself is over, which is the more
	// consequential fact about the session. This one means the grant is fine
	// and one statement was not.
	if g.statementOverrun() > 0 {
		return ErrStatementTimeout
	}

	return nil
}

// Watch polls Check on a ticker until a limit is crossed or ctx is canceled.
// On the first violation it invokes onViolation with the offending error and
// returns; onViolation is never called more than once. interval <= 0 falls back
// to DefaultLimitPollInterval.
//
// Watch is the guaranteed, protocol-agnostic enforcement path: it fires even
// when a query is blocked producing no traffic (idle expiry) and even for
// protocols whose client library owns the wire (MySQL). onViolation typically
// force-closes the client and upstream conns to tear the session down.
func (g *LimitGuard) Watch(ctx context.Context, interval time.Duration, onViolation func(error)) {
	if g == nil {
		return
	}

	// Nothing to enforce — avoid spinning a pointless ticker for the lifetime
	// of the session. A revocation flag, or a termination handle, is itself
	// something to watch, so keep polling whenever one is attached even if the
	// grant carries no limits.
	if g.maxBytes == nil && g.expiresAt.IsZero() && g.revoked == nil &&
		g.terminated == nil && g.statementClock == nil {
		return
	}

	if interval <= 0 {
		interval = DefaultLimitPollInterval
	}

	// Immediate check so an already-exhausted/expired grant is caught without
	// waiting a full interval.
	if err := g.Check(); err != nil {
		onViolation(err)

		return
	}

	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := g.Check(); err != nil {
				onViolation(err)

				return
			}
		}
	}
}

// setNow overrides the guard's clock. Test-only.
func (g *LimitGuard) setNow(f func() time.Time) {
	g.now = f
}
