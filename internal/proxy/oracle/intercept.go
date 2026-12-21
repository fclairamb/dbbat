package oracle

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"

	"github.com/fclairamb/dbbat/internal/proxy/shared"
	"github.com/fclairamb/dbbat/internal/safe"
	"github.com/fclairamb/dbbat/internal/store"
)

// The log messages the cursor-tracking path emits, named because the
// cursor-id learning measurement counts them
// (cursor_learning_integration_test.go) and a measurement that silently counts
// a string nothing emits any more reports a perfect score forever. Naming them
// makes the compiler the guard: rewording one here moves the counter with it.
//
// logMsgQueryIntercepted is deliberately shared by every statement-carrying op
// — each one is a chance to learn a cursor id, which is what the measurement
// counts it for.
const (
	logMsgQueryIntercepted = "query intercepted"
	logMsgLearnedCursorID  = "learned server-assigned cursor id"

	// logMsgLearnedRefCursorID is deliberately its own record rather than a
	// field on logMsgLearnedCursorID: this id came out of a call's bind output
	// rather than off an OER, and it stands for the *call* rather than for the
	// statement the cursor actually runs. Counting the two together would make
	// the cursor-id learning measurement unable to tell them apart, which is the
	// distinction TestIntegration_CursorIDLearningMissRate exists to keep.
	logMsgLearnedRefCursorID = "learned a REF cursor id from a call's bind output"

	logMsgReexecGated              = "intercepted cursor re-execution"
	logMsgUntrackedCursorForwarded = "forwarding a re-execution of an untracked cursor: " +
		"the grant carries no statement-shaped control"
	logMsgUntrackedCursorRefused = "refused a re-execution of an untracked cursor under a restrictive grant"
	logMsgCursorsClosed          = "client closed cursors"
	logMsgRecycledCursorID       = "cursor id recycled onto a different statement"

	// logMsgMidStreamStatusRefused is what statusOERMayEndTheCall writes when a
	// bit-less fixed-width status arrives mid-row-stream and is not the
	// end-of-data that ends a fetch. On an OCI session it is the difference
	// between a statement completed by its own OER and one left pending for the
	// next statement's flushPendingQuery, so a live suite can count it: see
	// TestIntegration_OCIRowCaptureCarriesRealColumnNames.
	logMsgMidStreamStatusRefused = "bit-less status OER arrived mid-row-stream; leaving the call open"

	// logMsgUnnamedCallForwarded is the fail-open record: a client message
	// whose call dbbat could not name is forwarded with no reading taken off
	// it. It is DEBUG rather than WARN because an OCI session emits one on
	// every login — see clientCallNumber.
	logMsgUnnamedCallForwarded = "forwarding a message whose call dbbat cannot name"

	// logMsgUnnameableStatementRecorded is the allow branch of that same
	// fail-open: the message carried a statement the gate permits, so it is
	// recorded in /queries and forwarded.
	//
	// It is deliberately NOT logMsgQueryIntercepted. That message is the
	// cursor-id learning measurement's own counter (see
	// TestIntegration_CursorIDLearningMissRate), which pairs every parse it
	// counts with a learned cursor id — and a statement recovered from a frame
	// dbbat cannot even name never learns one, so reusing the message would
	// report a learning miss that is nothing of the kind.
	logMsgUnnameableStatementRecorded = "recorded a statement carried by a message dbbat cannot name"

	// logMsgUnnameableStatementRefused is the other end of that fail-open: the
	// message carried a statement a statement-shaped control refuses, so the
	// session is ended rather than answered. WARN, and it names the statement —
	// this is a refusal the client only sees as a dropped socket, so the log is
	// where it is legible.
	logMsgUnnameableStatementRefused = "ended the session: a message dbbat cannot name carried a refused statement"

	// logMsgLearnedOERTail is the one record that says which summary-object
	// shape a session will answer a refusal with. The per-client refusal tests
	// read extra_tail_fields back off it (see blocked_integration_test.go), so
	// the shape a client actually got is reported rather than assumed.
	logMsgLearnedOERTail = "learned OER tail shape from upstream"

	// logMsgWatchdogTeardown is the limit watchdog's own record
	// (session.onLimitViolation). It is the only teardown that writes no error
	// frame, so a measurement of the idle-revocation path reads it back to show
	// the session died there and not on the mid-stream check that does write
	// one — see async_refusal_integration_test.go.
	logMsgWatchdogTeardown = "terminating Oracle session: grant no longer valid mid-stream"

	// The records of a mid-stream limit refusal held for the client's next call
	// (session.enforceMidStreamLimits). They are separate messages because they
	// are different outcomes and the measurement reads them apart:
	// held is the decision, delivered is the ORA-00028 the client can actually
	// parse, and the other two are the fail-safes — a call dbbat cannot name, and
	// a reply that never reached a boundary. logMsgWatchdogTeardown covers the
	// fourth (a client that stopped talking), which is the watchdog's own.
	logMsgRefusalHeld = "holding a mid-stream limit refusal until the client's next call: " +
		"a frame written into a reply in progress is not readable"
	logMsgRefusalDelivered  = "refused the client's next call with the limit violation held mid-reply"
	logMsgRefusalUnnameable = "ended the session: a held limit refusal met a call dbbat cannot name, " +
		"so there is no frame to answer with"
	logMsgRefusalHandoffAbandoned = "ended the session: a held limit refusal never reached a call boundary"

	// logMsgRefusalGraceOutranBytes names the one case where the two fail-safe
	// bounds constrain each other rather than each covering its own failure: a
	// handoff cut by refusalHandoffGrace while the client was *still draining*
	// the reply, which means the link was slow enough that refusalHoldMaxBytes
	// could never have been reached inside the grace.
	//
	// It accompanies logMsgWatchdogTeardown rather than replacing it — the
	// teardown is what happened, this is why it is not the "client went quiet"
	// case that path is the fail-safe for. Nothing branches on it: it exists so
	// a slow-link deployment meeting the crossover is visible instead of looking
	// like every other ORA-03113. See session.reportRefusalBoundCrossover and
	// docs/oracle.md, "What a legitimate handoff costs, measured".
	logMsgRefusalGraceOutranBytes = "a held limit refusal was cut by its grace while the client was " +
		"still draining the reply: on this link the overshoot bound was unreachable"

	// logMsgRefusalCrossoverDeclined is the same measurement when the record
	// above is *not* emitted, at DEBUG because the ordinary abandonment — a
	// client that genuinely stopped talking — takes this path every time.
	//
	// It exists because the crossover is decided from four numbers that were
	// otherwise nowhere: without it an abandoned hold that is not reported as a
	// crossover says nothing about why, and "the record never fires" and "the
	// link was fast enough" are indistinguishable in a log or in a test failure.
	// See session.reportRefusalBoundCrossover.
	logMsgRefusalCrossoverDeclined = "a held limit refusal was abandoned at its grace, but not as a " +
		"bound crossover"

	// logMsgRefusalTeardownPanic is the one that should never appear. It means
	// the teardown of a held refusal panicked while itself running from a
	// recovered decode panic. The relay goroutine above it does have a recover
	// now (safe.RunRelay), so the nested one no longer stands between this and
	// process death — it stands between this and losing a session that was
	// supposed to survive a malformed frame.
	logMsgRefusalTeardownPanic = "recovered from panic tearing down a held limit refusal"
)

// The attributes every exit of a held refusal carries: how many bytes were
// relayed to the client past the violation, and how long the hold lasted. They
// are named constants for the same reason the messages above are — they are the
// measurement refusalHoldMaxBytes and refusalHandoffGrace are sized against
// (docs/oracle.md, "What a legitimate handoff costs, measured"), and a silent
// rename would leave the integration suites reading an attribute nothing emits.
const (
	logAttrRelayedBytesSince = "relayed_bytes_since"
	logAttrHeldForMillis     = "held_for_ms"

	// The three the crossover record adds (logMsgRefusalGraceOutranBytes): the
	// rate the hold was actually drained at, the rate at which the two bounds
	// meet, and the byte bound itself — so the line carries the whole comparison
	// rather than leaving the reader to divide two of the numbers by hand.
	logAttrEffectiveBytesPerSec = "effective_bytes_per_second"
	logAttrCrossoverBytesPerSec = "crossover_bytes_per_second"
	logAttrRefusalBytesBound    = "refusal_bytes_bound"

	// The two the declined record adds (logMsgRefusalCrossoverDeclined): how
	// long before the grace expired the relay last fed the client (-1 when it
	// never did), and whether the byte bound was out of reach at the observed
	// rate. Between them they say which of the two predicates answered no.
	logAttrSinceLastRelayMillis = "since_last_relay_ms"
	logAttrBoundOutOfReach      = "bound_out_of_reach"
)

// trackedCursor tracks a parsed cursor and its SQL.
type trackedCursor struct {
	cursorID uint16
	sql      string
	parsedAt time.Time
	columns  []columnDef // Column definitions from first response (for multi-fetch)

	// binds are what the execution that created this entry bound. Only a REF
	// cursor reads them back: its drives carry no binds of their own and are
	// recorded against the call that opened it. Every other execution records
	// its own (pendingOracleQuery.binds).
	binds execBinds

	// fromRefCursorBind marks an entry learned from a call's bind output rather
	// than from a parse dbbat saw — a `SYS_REFCURSOR` (see learnRefCursorIDs).
	// Its sql is the call's, annotated, so it reads as a PL/SQL block; the flag
	// is what stops the locator from being offered this execution's own row
	// stream as if it were another call's out-binds.
	fromRefCursorBind bool

	// cursorIDSource ranks the evidence behind cursorID, so a better reading can
	// replace a worse one and never the other way round. See cursorIDSource and
	// learnCursorID.
	//
	// An id that did *not* come from a response leaves this at
	// cursorIDUnlearned while cursorID is already set — the legacy OALL8 carries
	// the id on the client's own request, and a REF cursor's comes out of a
	// call's bind output. That pair means "authoritative, not learned", and
	// learnCursorID refuses to touch it: neither value is something a scan over a
	// response may second-guess.
	cursorIDSource cursorIDSource
}

// oracleQueryTracker manages per-session cursor state and pending queries.
type oracleQueryTracker struct {
	cursors      map[uint16]*trackedCursor
	pendingQuery *pendingOracleQuery
}

// pendingOracleQuery tracks a query in progress (between OALL8/OFETCH and response).
type pendingOracleQuery struct {
	cursor         *trackedCursor
	binds          execBinds // what this execution bound: its own, never the parse's
	startTime      time.Time
	capturedBytes  int64
	rowNumber      int
	truncated      bool
	queryUID       uuid.UUID // Set after query record is created in DB
	queryPersisted bool      // True after query record is created
	lastRow        []string  // Last captured row values (for continuation packet duplicate tracking)

	// refCursorsLearned is set once this execution's bind output has yielded
	// REF cursor ids, so the rest of its response packets are not walked again.
	refCursorsLearned bool

	// rowSink batches this query's captured rows through the shared writer.
	// Created by persistQueryRecord, i.e. only once the parent queries row
	// exists — query_rows.query_id is a foreign key.
	rowSink *shared.QuerySink

	// lobShape is the reading this fetch's LOB columns come back under, learned
	// off the client's own define block (learnLOBRowShape). The zero value is
	// the locator, which is what the server sends when the client asked for
	// nothing — see execDefineLOBShape.
	lobShape lobRowShape

	// heldEnd is when the fetch's end was read but not proven (holdFetchEnd);
	// zero otherwise. While set, the statement clock is suspended, for at most
	// maxFetchEndHold (heldClockStart).
	heldEnd time.Time
}

// newOracleQueryTracker creates a new query tracker.
func newOracleQueryTracker() *oracleQueryTracker {
	return &oracleQueryTracker{
		cursors: make(map[uint16]*trackedCursor),
	}
}

// book runs one bookkeeping step under trackerMu.
//
// This is the client leg's way of taking the lock: unlike the upstream leg —
// which holds it for the whole of interceptUpstreamMessage — the client leg
// must *not* hold it across the approval hold, which parks the statement on a
// human with no timeout and would park the upstream reader with it. So each
// statement-carrying handler is split into two locked steps with holdIfNeeded
// between them, and this keeps that split to an indentation change rather than
// a scattering of Lock/Unlock pairs around every early return (each of which
// bumps the grant's query counter and so needs the lock itself).
//
// Everything called from inside fn assumes the lock is held and must never
// take it again.
func (s *session) book(fn func() error) error {
	s.trackerMu.Lock()
	defer s.trackerMu.Unlock()

	return fn()
}

// hasPendingQuery reports whether a query is in flight. Takes trackerMu, so it
// is for callers that do *not* already hold it — the mid-stream limit check in
// upstreamToClient.
func (s *session) hasPendingQuery() bool {
	s.trackerMu.Lock()
	defer s.trackerMu.Unlock()

	return s.tracker.pendingQuery != nil
}

// lookupCursor resolves a cursor id to the statement it stands for. Takes
// trackerMu; the returned *trackedCursor is then handed to regateCursor, which
// re-takes it for the steps that mutate anything.
func (s *session) lookupCursor(cursorID uint16) (*trackedCursor, bool) {
	s.trackerMu.Lock()
	defer s.trackerMu.Unlock()

	cursor, ok := s.tracker.cursors[cursorID]

	return cursor, ok
}

// partialStatementNote is appended to the text dbbat records for a statement it
// could only read part of. It is a SQL comment, so the validators and the
// approval patterns — which run on the comment-stripped scratch copy
// (shared.NormalizeSQL / matchableSQL) — match exactly what they would have
// matched without it, while /queries stops passing a prefix off as the
// statement.
const partialStatementNote = " /* dbbat: statement text is partial — dbbat could not read it to its end */"

// markPartialStatement annotates a statement dbbat holds only a prefix of.
func markPartialStatement(sql string) string {
	return sql + partialStatementNote
}

// gatePartialStatement is the pre-flight step for a statement dbbat could only
// read part of — a frame whose statement ran past it and that reassembly could
// not put back together (reassembly.go handles the ones it can).
//
// A prefix vouches for nothing: everything past the cut — a blocked pattern, an
// approval pattern, an EXECUTE IMMEDIATE — is text the gate never saw. So under
// a grant whose meaning depends on reading the statement (read_only, block_ddl,
// approval patterns of its own) or with the approval gate armed, it is refused,
// and refused *honestly*: ErrStatementNotFullyRead says dbbat did not receive
// the whole statement rather than claiming a finding about its content, which
// is the misdiagnosis the 2026-08-31 incident surfaced.
//
// A grant with none of those controls forwards it, as it did before: refusing
// there would break well-behaved traffic to protect controls that grant does
// not carry. The statement is still recorded as partial rather than as the
// statement — see markPartialStatement — so the audit trail says what dbbat
// actually saw.
//
// Callers hold trackerMu (refuseStatement bumps the in-session query counter).
func (s *session) gatePartialStatement(truncated bool, sql string, binds execBinds) error {
	if !truncated {
		return nil
	}

	if !s.hasStatementControls() && !s.approvalGate.Active() {
		s.logger.WarnContext(s.ctx, "oracle: statement read only in part, forwarded under a grant with no statement controls",
			slog.String("sql", truncateSQL(sql, 200)))

		return nil
	}

	s.logger.WarnContext(s.ctx, "oracle: statement read only in part, refused",
		slog.String("sql", truncateSQL(sql, 200)))

	return s.refuseStatement(sql, binds, shared.ErrStatementNotFullyRead)
}

// handleOALL8 intercepts an OALL8 message: decodes SQL, checks access controls,
// and begins tracking the query. Returns an error if the query should be blocked.
func (s *session) handleOALL8(ttcPayload []byte) error {
	result, err := decodeOALL8(ttcPayload)
	if err != nil {
		// A well-formed OALL8 with no SQL text is a re-execution of a cursor
		// the client already parsed, not a broken frame: it is gated against
		// the SQL that cursor holds rather than forwarded.
		var noSQL *OALL8NoSQLError
		if errors.As(err, &noSQL) {
			return s.handleCursorReexec(noSQL.CursorID, nil)
		}

		s.logger.WarnContext(s.ctx, "failed to decode OALL8", slog.Any("error", err))
		// Don't block on decode failure — let it pass through
		return nil
	}

	if result.Truncated {
		result.SQL = markPartialStatement(result.SQL)
	}

	s.logger.DebugContext(s.ctx, "intercepted OALL8",
		slog.String("sql", truncateSQL(result.SQL, 200)),
		slog.Uint64("cursor_id", uint64(result.CursorID)),
		slog.Int("bind_count", len(result.Binds.first())),
	)

	if err := s.book(func() error {
		// Quota, expiry and revocation — ahead of the static controls and therefore
		// ahead of the hold, so an exhausted grant is refused outright and never
		// parks a statement on a human. Recorded like any other refusal now that the
		// decode has produced the SQL to record it against.
		if err := s.checkQuotas(); err != nil {
			return s.refuseStatement(result.SQL, result.Binds, err)
		}

		// A statement dbbat holds only a prefix of never reaches the validators
		// as if it were the whole statement.
		if err := s.gatePartialStatement(result.Truncated, result.SQL, result.Binds); err != nil {
			return err
		}

		// Access control check
		if s.grant != nil {
			if err := shared.ValidateOracleQuery(result.SQL, s.grant); err != nil {
				s.logger.WarnContext(s.ctx, "query blocked by access control",
					slog.String("sql", truncateSQL(result.SQL, 200)),
					slog.Any("error", err),
				)

				return s.refuseStatement(result.SQL, result.Binds, err)
			}
		}

		// Complete previous query if still pending (sets duration)
		s.flushPendingQuery()

		return nil
	}); err != nil {
		return err
	}

	// Approval hold — after the static validators, before anything reaches
	// upstream. Outside trackerMu on purpose: it parks on a human with no
	// timeout, and the upstream reader needs the lock for every packet it
	// relays.
	approvalUID, herr := s.holdIfNeeded(result.SQL)
	if herr != nil {
		return herr
	}

	// Track the cursor
	cursor := &trackedCursor{
		cursorID: result.CursorID,
		sql:      result.SQL,
		binds:    result.Binds,
		parsedAt: time.Now(),
	}

	return s.book(func() error {
		s.rememberCursor(result.CursorID, cursor)

		// Start pending query and persist immediately
		s.tracker.pendingQuery = &pendingOracleQuery{
			cursor:    cursor,
			binds:     result.Binds,
			startTime: time.Now(),
		}

		// The call is about to go upstream, and startTime is stamped after any
		// approval hold resolved — so the clock never charges a statement for
		// the time it spent waiting on a human.
		s.refreshStatementClock()

		// An approval hold already inserted the row; reuse it rather than writing
		// a second one for the same statement.
		if approvalUID != uuid.Nil {
			s.tracker.pendingQuery.queryUID = approvalUID
			s.tracker.pendingQuery.queryPersisted = true
		} else {
			s.persistQueryRecord()
		}

		return nil
	})
}

// handleCursorReexec gates an execution that carries no statement of its own —
// a SQL-less OALL8 — against the SQL the named cursor was parsed with.
//
// Without this, an approval decision and every statement-shaped control applied
// to the *parse* only: a client that parsed once and re-executed the same
// cursor got one hold and then a free run for the rest of the session.
//
// frame is the message itself, for the bind row a statement-less `03 5e` still
// carries at its tail (nil for the SQL-less OALL8, whose binds dbbat does not
// read).
func (s *session) handleCursorReexec(cursorID uint16, frame []byte) error {
	cursor, ok := s.lookupCursor(cursorID)
	if !ok {
		return s.refuseUnknownCursor(cursorID)
	}

	return s.regateCursor(cursor, statementlessExecBinds(frame, countBindPlaceholders(cursor.sql)))
}

// statementlessExecBinds reads the bind rows of a statement-less `03 5e`: every
// row of an array execution (al8i4[1] iterations, located by walking the header
// since there is no statement text to anchor on), else the one row at the tail.
func statementlessExecBinds(frame []byte, count int) execBinds {
	body, base := frame, 0

	if len(frame) > 0 && !isPiggybackExecHeader(frame) {
		if end, ok := closeCursorsEnd(frame); ok && end < len(frame) {
			body, base = frame[end:], end
		}
	}

	if b, ok := execNoStatementIterations(body); ok && !b.fetch && b.iterations > 1 {
		if binds, ok := findBindRowsFromTail(frame, base+b.rowsAt, count, b.iterations); ok {
			return binds
		}

		return execBinds{count: b.iterations}
	}

	binds, _ := findBindRowsFromTail(frame, 0, count, 1)

	return binds
}

// refuseUnknownCursor decides what to do with a re-execution naming a cursor
// dbbat never saw parsed. Every frame that can only be identified by cursor id
// routes through here — the SQL-less OALL8, the piggyback re-execution every
// modern thin client sends, and the `03 5e` declaring no statement, in ojdbc6's
// thin header and in the wide one an OCI client drives a cursor with
// (execNoStatementCursor) — so neither the wire op a client picks nor the
// encoding it writes can change the answer. The statement it would run is
// unknown, so:
//
//   - under a grant carrying statement-shaped controls, it fails closed — a
//     restrictive grant must not be bypassable by an execution the proxy cannot
//     identify (the shape the SQL Server proxy already chose, see
//     ErrUnknownPreparedStatement);
//   - under a grant carrying none of them, it is forwarded with a WARN. An
//     untracked cursor is not by itself an attack — dbbat may have attached
//     mid-session, or the entry may be gone — and refusing there would break
//     permissive sessions for no security gain.
//
// This conditional refusal is documented in docs/approvals.md.
//
// It runs *before* the quota check, which lives one call further down in
// regateCursor: an unknown cursor keeps answering here even when the grant is
// also exhausted, because "dbbat cannot identify this statement" is the more
// specific and more security-relevant answer, and burying it under a quota
// error would make it harder to diagnose. The quota is only consulted on the
// branch that decides *not* to refuse — an execution dbbat cannot identify is
// still an execution, and the quota is the one gate that needs no SQL, so a
// permissive grant that has run out must not start forwarding again just
// because the cursor is untracked. That refusal carries no queries row, for
// want of any statement text to put in it.
func (s *session) refuseUnknownCursor(cursorID uint16) error {
	if !s.hasStatementControls() {
		// checkQuotas reads the in-session grant counters the upstream leg
		// bumps as queries complete, so it runs under trackerMu like every
		// other reader of them.
		if err := s.book(s.checkQuotas); err != nil {
			return err
		}

		s.logger.WarnContext(s.ctx, logMsgUntrackedCursorForwarded,
			slog.Uint64("cursor_id", uint64(cursorID)),
		)

		return nil
	}

	s.logger.WarnContext(s.ctx, logMsgUntrackedCursorRefused,
		slog.Uint64("cursor_id", uint64(cursorID)),
	)

	return ErrUnknownCursor
}

// hasStatementControls reports whether the session's grant carries controls
// that are evaluated per statement — the ones a re-execution could otherwise
// evade. Deliberately three: approval patterns, read_only, block_ddl.
// block_copy is left out because an Oracle COPY is a client-side SQL*Plus
// command, never a server statement, so it cannot ride a re-executed cursor.
//
// Note the pattern set is read off the grant regardless of
// DBB_APPROVAL_ENABLED: a grant carrying patterns while approvals are globally
// off still counts as restrictive here. Intentional — it errs fail-closed, and
// the alternative would make an untracked cursor's fate depend on a global
// switch the grant's author cannot see.
func (s *session) hasStatementControls() bool {
	if s.grant == nil {
		return false
	}

	return len(s.grant.ApprovalPatterns()) > 0 || s.grant.IsReadOnly() || s.grant.ShouldBlockDDL()
}

// regateCursor re-runs the statement gate — quota, static controls, then the
// approval hold — against the SQL a tracked cursor holds, and starts a fresh
// pending query for this execution. Same order as the SQL-carrying path, so a
// re-execution is enforced exactly like the parse that created the cursor.
//
// This is the single quota-check insertion point for every re-execution frame:
// the SQL-less OALL8 and the statement-less `03 5e` (both via
// handleCursorReexec) and the piggyback re-execution
// (handlePiggybackReexec). Each resolves its cursor before delegating here,
// which is deliberate — a cursor dbbat never saw parsed keeps answering
// refuseUnknownCursor even when the grant is also exhausted. That refusal is
// the more specific and the more security-relevant one, and burying it under a
// quota error would make it harder to diagnose.
//
// binds are this execution's, read off its own frame. A REF cursor's drives
// carry none and fall back to the call's.
func (s *session) regateCursor(cursor *trackedCursor, binds execBinds) error {
	// sql and binds are fixed when the cursor is built and never rewritten, so
	// they are safe to read here; cursorID is not — learnCursorID fills it in
	// from the upstream leg — hence the log line inside the locked step below.
	sql := cursor.sql

	if len(binds.rows) == 0 && binds.count == 0 && cursor.fromRefCursorBind {
		binds = cursor.binds
	}

	if err := s.book(func() error {
		s.logger.DebugContext(s.ctx, logMsgReexecGated,
			slog.String("sql", truncateSQL(sql, 200)),
			slog.Uint64("cursor_id", uint64(cursor.cursorID)),
		)

		// Quota, expiry and revocation — recorded against the SQL the cursor holds,
		// which is the only place this execution's statement text exists.
		if err := s.checkQuotas(); err != nil {
			return s.refuseStatement(sql, binds, err)
		}

		// Access control check
		if s.grant != nil {
			if err := shared.ValidateOracleQuery(sql, s.grant); err != nil {
				s.logger.WarnContext(s.ctx, "cursor re-execution blocked by access control",
					slog.String("sql", truncateSQL(sql, 200)),
					slog.Any("error", err),
				)

				return s.refuseStatement(sql, binds, err)
			}
		}

		// Complete previous query if still pending (sets duration)
		s.flushPendingQuery()

		return nil
	}); err != nil {
		return err
	}

	// Approval hold — after the static validators, before anything reaches
	// upstream. Outside trackerMu, like every other hold; see handleOALL8.
	approvalUID, herr := s.holdIfNeeded(sql)
	if herr != nil {
		return herr
	}

	return s.book(func() error {
		s.tracker.pendingQuery = &pendingOracleQuery{
			cursor:    cursor,
			binds:     binds,
			startTime: time.Now(),
		}

		// The call is about to go upstream, and startTime is stamped after any
		// approval hold resolved — so the clock never charges a statement for
		// the time it spent waiting on a human.
		s.refreshStatementClock()

		// An approval hold already inserted the row; reuse it rather than writing
		// a second one for the same statement.
		if approvalUID != uuid.Nil {
			s.tracker.pendingQuery.queryUID = approvalUID
			s.tracker.pendingQuery.queryPersisted = true
		} else {
			s.persistQueryRecord()
		}

		return nil
	})
}

// handlePiggybackReexec gates a piggyback cursor re-execution — func 0x03,
// sub-op 0x4e (SELECT) or 0x04 (everything else). This is the frame every
// modern thin client actually sends to re-run a statement it already parsed;
// the SQL-less OALL8 handleCursorReexec was written for is its legacy
// equivalent, and no tested client emits that one (see docs/oracle.md).
//
// A cursor dbbat knows is re-gated exactly like the parse that created it. One
// it does not know goes through refuseUnknownCursor, exactly like the other two
// re-execution frames: refused under a grant carrying statement-shaped
// controls, forwarded with a WARN otherwise. The wire op a client picks cannot
// change the answer.
//
// That symmetry was not always safe, and the difference is measured rather than
// assumed. dbbat learns these cursor ids by reading them off the server's
// response (learnCursorID), and while that scan bounded the OER sequence number
// at 255 it stopped learning a few dozen statements into every session — under
// which failing closed here would have refused the second execution of ordinary
// read-only work. With that bound corrected, two real thin clients (go-ora v3
// and python-oracledb thin) drove 124 re-executions through this path across
// prepared loops, bind-heavy statements, interleaved cursors, DML, PL/SQL, a
// REF cursor and a churned statement cache, and every single one resolved. See
// docs/oracle.md, "Cursor-id learning", and
// TestIntegration_CursorIDLearningMissRate.
func (s *session) handlePiggybackReexec(ttcPayload []byte) error {
	reexec, err := decodeCursorReexec(ttcPayload)
	if err != nil {
		s.logger.DebugContext(s.ctx, "failed to decode piggyback cursor re-execution", slog.Any("error", err))

		return nil
	}

	cursor, ok := s.lookupCursor(reexec.CursorID)
	if !ok {
		return s.refuseUnknownCursor(reexec.CursorID)
	}

	return s.regateCursor(cursor, reexecBinds(reexec, countBindPlaceholders(cursor.sql)))
}

// learnCursorID records the cursor id the server assigned to the statement
// currently in flight, so a later re-execution naming that id resolves to its
// SQL.
//
// Only the legacy OALL8 carries the cursor id on the request; the piggyback and
// JDBC exec paths leave dbbat to read it off the response.
//
// Learning used to be a flat one-shot: the first value findCursorIDInResponse
// returned won and the cursor was never re-read, which kept the anchored scan
// from churning the id against row-stream bytes for the rest of a fetch. The
// property was worth keeping; the rule was the wrong way to get it, because it
// also meant the *first* value won even when it was the worst one available.
// Measured live against a real 23ai server, a sqlplus fetch whose end-of-call
// terminator correctly named cursor 2 ran on a session holding **17744** — a
// value the scan took off the QueryResult's describe records, latched before the
// terminator arrived, and never revisited. That is the id rememberCursor files
// the statement under, so
// it is the id a later re-execution is gated against: the real id 2 is simply
// never written, and an id the server recycles onto 17744 would resolve to the
// wrong statement's SQL rather than being refused as unknown.
//
// So the id is ranked rather than latched (see cursorIDSource). A reading
// replaces the stored one only when it is *stronger* evidence, which keeps the
// original property intact — a scan hit never outranks a scan hit, so a fetch's
// row bytes still cannot churn the id — while letting the server's own
// end-of-call object correct a guess made before it arrived. Two things that are
// not readings at all outrank every source: an id the client's request carried
// (the legacy OALL8) and one read out of a call's bind output (a REF cursor).
// Both are recognized by cursorID being set while the source is still
// cursorIDUnlearned.
//
// When a correction changes the id, the entry the wrong one was filed under is
// dropped. Leaving it is the whole gating hazard restated: a stale map entry
// pointing at a statement it never named, waiting for the server to recycle that
// id onto a real cursor.
//
// Runs on the upstream leg, so the caller holds trackerMu (see
// interceptUpstreamMessage) — it writes into the in-flight query's cursor and
// into the tracker's map, both of which the client leg also owns.
//
// `funcCode` is the TTC function code of the packet the payload came in as,
// which is what separates a scan hit on a packet that carries the call's OER
// from one on a packet whose payload is data — the QueryResult's describe
// records above all. It never changes what is learned, only the rank the
// learning is filed under (see cursorIDSource).
func (s *session) learnCursorID(funcCode TTCFunctionCode, ttcPayload []byte) {
	pending := s.tracker.pendingQuery
	if pending == nil || pending.cursor == nil {
		return
	}

	cursor := pending.cursor

	// Set, but by something other than a reading of a response: authoritative.
	if cursor.cursorID != 0 && cursor.cursorIDSource == cursorIDUnlearned {
		return
	}

	cursorID, source := findCursorIDInResponse(s.oerShapeSnapshot(), ttcPayload, s.rowStreamActive(), funcCode)
	if source <= cursor.cursorIDSource {
		return
	}

	previous := cursor.cursorID

	cursor.cursorID = cursorID
	cursor.cursorIDSource = source

	// The correction's other half: the id this statement was wrongly filed under
	// must stop resolving to it. Only when the entry is still this very cursor —
	// something else may have claimed the id since, and that claim is newer.
	if previous != 0 && previous != cursorID && s.tracker.cursors[previous] == cursor {
		s.forgetCursor(previous)
	}

	s.rememberCursor(cursorID, cursor)

	s.logger.DebugContext(s.ctx, logMsgLearnedCursorID,
		slog.Uint64("cursor_id", uint64(cursorID)),
		slog.String("source", source.String()),
		slog.Uint64("previous_cursor_id", uint64(previous)),
		slog.String("sql", truncateSQL(cursor.sql, 200)),
	)
}

// refCursorNote is appended to the SQL a cursor learned from a call's bind
// output carries. It is a SQL comment, so the static validators and the approval
// patterns — which run on the comment-stripped scratch copy
// (shared.NormalizeSQL / matchableSQL) — match exactly what they matched when
// the call itself was gated, while /queries stops implying dbbat saw a statement
// it never did.
//
// The text it annotates is the **call**, deliberately. The `OPEN p FOR SELECT …`
// inside the procedure never crossed the wire, so the SELECT is not something
// dbbat can know; the call is, it is the statement the grant already gated once,
// and it is the right thing to charge this execution's quota and audit row to.
const refCursorNote = " /* dbbat: a SYS_REFCURSOR this call returned; the cursor's own " +
	"statement was opened inside the procedure and never crossed the wire */"

// markRefCursorStatement annotates the call a REF cursor was handed back by.
func markRefCursorStatement(sql string) string {
	return sql + refCursorNote
}

// learnRefCursorIDs records the cursor ids the server reported as
// `SYS_REFCURSOR` out-binds of the PL/SQL call currently in flight, so the
// fetches the client then drives on them resolve instead of being refused.
//
// This is the one cursor id that has no OER to be read off — see
// refcursor_bind.go — and until it existed a REF cursor was the single known
// shape where ordinary read-only application code met refuseUnknownCursor's
// fail-closed branch and became ORA-01031.
//
// Two gates keep it from running anywhere it could misfire, and neither is
// cosmetic:
//
//   - **only while a PL/SQL call is in flight.** A `0x07` message is also what
//     carries ordinary row data, so a locator offered every response would be
//     walking rows. An out-bind REF cursor can only come back from an anonymous
//     block or a CALL, which is a property of the statement dbbat already holds.
//   - **never while the in-flight statement is itself a learned REF cursor.**
//     Its text starts with the call's `BEGIN`, so it would pass the gate above
//     while what is actually streaming back is the cursor's rows.
//
// Learning is one-shot per execution: once a call has yielded ids, its remaining
// response packets are left alone. A fresh execution of the same call gets a
// fresh pending query and so a fresh chance, which is what keeps up with the
// server handing out a new id per `OPEN`.
//
// Runs on the upstream leg, so the caller holds trackerMu (see
// interceptUpstreamMessage).
func (s *session) learnRefCursorIDs(ttcPayload []byte) {
	pending := s.tracker.pendingQuery
	if pending == nil || pending.cursor == nil || pending.refCursorsLearned {
		return
	}

	if pending.cursor.fromRefCursorBind || !statementIsAPLSQLCall(pending.cursor.sql) {
		return
	}

	ids := refCursorIDsInBindOutput(s.oerShapeSnapshot(), ttcPayload)
	if len(ids) == 0 {
		return
	}

	pending.refCursorsLearned = true
	sql := markRefCursorStatement(pending.cursor.sql)

	for _, id := range ids {
		s.rememberCursor(id, &trackedCursor{
			cursorID:          id,
			sql:               sql,
			binds:             pending.binds,
			parsedAt:          time.Now(),
			fromRefCursorBind: true,
		})

		s.logger.DebugContext(s.ctx, logMsgLearnedRefCursorID,
			slog.Uint64("cursor_id", uint64(id)),
			slog.String("sql", truncateSQL(sql, 200)),
		)
	}
}

// flushPendingQuery completes any outstanding query that hasn't been finalized.
// Called before starting a new query to ensure the previous one is persisted.
//
// This is why the single pendingQuery slot cannot lose a statement, unlike the
// SQL Server proxy before it serialized pipelined requests: a statement never
// overwrites the one in the slot, it first writes it to the history. A client
// that pipelines is also held back (pipelining.go): a call sent before the
// previous one was answered at all waits for the first answer packet, so the
// flushed statement normally already carries its own result. A response that
// spans several packets can still have its tail credited to the next call.
//
// Callers hold trackerMu.
func (s *session) flushPendingQuery() {
	if s.tracker.pendingQuery == nil {
		return
	}

	// When dbbat is what ended the session, say so on the row: the call that
	// was in flight is the one an operator goes looking for afterwards, and a
	// row with no error reads as one that simply finished.
	if t := s.recordedTermination(); t.Set() {
		message := t.Message()
		s.completeQuery(nil, &message)

		return
	}

	s.completeQuery(nil, nil)
}

// handlePiggybackExec intercepts a v315+ piggyback execute-with-SQL message.
func (s *session) handlePiggybackExec(ttcPayload []byte) error {
	result, err := decodePiggybackExecSQL(ttcPayload, s.clientWide64Encoding)
	if err != nil {
		// A `03 5e` whose header declares a zero-length statement is a
		// re-execution of a cursor already parsed — ojdbc6's way of re-running a
		// PreparedStatement — not a frame dbbat failed to read. It is gated
		// against that cursor's SQL, exactly like the SQL-less OALL8 and the
		// `03 4e` / `03 04` piggyback. See execNoStatementCursor.
		var noSQL *PiggybackExecNoSQLError
		if errors.As(err, &noSQL) {
			return s.handleCursorReexec(noSQL.CursorID, ttcPayload)
		}

		s.logger.DebugContext(s.ctx, "failed to decode piggyback exec", slog.Any("error", err))

		return nil // Don't block on decode failure
	}

	if result.Truncated {
		result.SQL = markPartialStatement(result.SQL)
	}

	s.logger.InfoContext(s.ctx, logMsgQueryIntercepted,
		slog.String("sql", truncateSQL(result.SQL, 200)),
	)

	if err := s.book(func() error {
		// Quota, expiry and revocation first — see handleOALL8.
		if err := s.checkQuotas(); err != nil {
			return s.refuseStatement(result.SQL, result.Binds, err)
		}

		// See handleOALL8: a prefix is not put through the validators.
		if err := s.gatePartialStatement(result.Truncated, result.SQL, result.Binds); err != nil {
			return err
		}

		// Access control check
		if s.grant != nil {
			if err := shared.ValidateOracleQuery(result.SQL, s.grant); err != nil {
				s.logger.WarnContext(s.ctx, "query blocked by access control",
					slog.String("sql", truncateSQL(result.SQL, 200)),
					slog.Any("error", err),
				)

				return s.refuseStatement(result.SQL, result.Binds, err)
			}
		}

		// Complete previous query if still pending (sets duration)
		s.flushPendingQuery()

		return nil
	}); err != nil {
		return err
	}

	// Outside trackerMu, like every other hold; see handleOALL8.
	approvalUID, herr := s.holdIfNeeded(result.SQL)
	if herr != nil {
		return herr
	}

	// Track as pending query and persist immediately
	cursor := &trackedCursor{
		sql:      result.SQL,
		binds:    result.Binds,
		parsedAt: time.Now(),
	}

	return s.book(func() error {
		s.tracker.pendingQuery = &pendingOracleQuery{
			cursor:    cursor,
			binds:     result.Binds,
			startTime: time.Now(),
		}

		// The call is about to go upstream, and startTime is stamped after any
		// approval hold resolved — so the clock never charges a statement for
		// the time it spent waiting on a human.
		s.refreshStatementClock()

		if approvalUID != uuid.Nil {
			s.tracker.pendingQuery.queryUID = approvalUID
			s.tracker.pendingQuery.queryPersisted = true
		} else {
			s.persistQueryRecord()
		}

		return nil
	})
}

// handleJDBCExec intercepts a JDBC execute-with-SQL message (func=0x11, sub=0x69).
//
// This is a statement-carrying op like OALL8 and the v315+ piggyback exec, so it
// runs the same gate in the same order: static validators, then the approval
// hold, and only then is the row recorded and the packet allowed upstream. It
// used to record the query and nothing else, which made the JDBC thin driver's
// exec path a way around `read_only`, `block_ddl` and every approval pattern.
//
// Returns a non-nil error when the statement must not be forwarded; the caller
// answers the client with a TTC error instead.
func (s *session) handleJDBCExec(ttcPayload []byte) error {
	result, err := decodeExecSQL(ttcPayload, s.clientWide64Encoding)
	if err != nil {
		// The stapled-execute twin of the frame handlePiggybackExec gates: an
		// execute declaring no statement is a re-execution of a tracked cursor.
		var noSQL *PiggybackExecNoSQLError
		if errors.As(err, &noSQL) {
			return s.handleCursorReexec(noSQL.CursorID, ttcPayload)
		}

		s.logger.DebugContext(s.ctx, "failed to decode JDBC exec", slog.Any("error", err))
		// Don't block on decode failure — let it pass through, as OALL8 does.
		// See the Oracle caveat in docs/approvals.md.
		return nil
	}

	// The gate matches on the normalized text, so the text recorded and shown in
	// /queries is the same one the patterns ran against.
	sql := shared.NormalizeSQL(result.SQL)

	if result.Truncated {
		sql = markPartialStatement(sql)
	}

	s.logger.InfoContext(s.ctx, logMsgQueryIntercepted,
		slog.String("sql", truncateSQL(sql, 200)),
		slog.String("source", "jdbc"),
	)

	if err := s.book(func() error {
		// Quota, expiry and revocation first — see handleOALL8. Recorded against the
		// normalized text, like the control refusal below it.
		if err := s.checkQuotas(); err != nil {
			return s.refuseStatement(sql, result.Binds, err)
		}

		// See handleOALL8: a prefix is not put through the validators.
		if err := s.gatePartialStatement(result.Truncated, sql, result.Binds); err != nil {
			return err
		}

		// Access control check
		if s.grant != nil {
			if err := shared.ValidateOracleQuery(sql, s.grant); err != nil {
				s.logger.WarnContext(s.ctx, "query blocked by access control",
					slog.String("sql", truncateSQL(sql, 200)),
					slog.Any("error", err),
				)

				return s.refuseStatement(sql, result.Binds, err)
			}
		}

		// Complete previous query if still pending (sets duration)
		s.flushPendingQuery()

		return nil
	}); err != nil {
		return err
	}

	// Approval hold — after the static validators, before anything reaches
	// upstream. Outside trackerMu, like every other hold; see handleOALL8.
	approvalUID, herr := s.holdIfNeeded(sql)
	if herr != nil {
		return herr
	}

	// Track as pending query and persist immediately
	cursor := &trackedCursor{
		sql:      sql,
		binds:    result.Binds,
		parsedAt: time.Now(),
	}

	return s.book(func() error {
		s.tracker.pendingQuery = &pendingOracleQuery{
			cursor:    cursor,
			binds:     result.Binds,
			startTime: time.Now(),
		}

		// The call is about to go upstream, and startTime is stamped after any
		// approval hold resolved — so the clock never charges a statement for
		// the time it spent waiting on a human.
		s.refreshStatementClock()

		// An approval hold already inserted the row; reuse it rather than writing
		// a second one for the same statement.
		if approvalUID != uuid.Nil {
			s.tracker.pendingQuery.queryUID = approvalUID
			s.tracker.pendingQuery.queryPersisted = true
		} else {
			s.persistQueryRecord()
		}

		return nil
	})
}

// handleQueryResultV2 processes a v315+ QueryResult (func=0x10) response.
// Extracts column names and row values, stores them as query results.
// For large result sets, rows arrive across multiple response packets.
// We accumulate rows until the payload ends on the ORA-01403 (no data found)
// status object, which signals end of data (see fetchReportsNoData).
//
// Callers hold trackerMu (see interceptUpstreamMessage).
func (s *session) handleQueryResultV2(ttcPayload []byte) {
	result := decodeQueryResultV2(ttcPayload, s.oerShapeSnapshot(), s.pendingLOBRowShape())
	if result == nil {
		return
	}

	// Store column definitions from the first response (they only appear once).
	// The type code (when known) feeds type-aware value decoding of continuation
	// packets, which carry no describe of their own.
	if s.tracker.pendingQuery != nil && s.tracker.pendingQuery.cursor != nil && len(result.Columns) > 0 {
		columns := make([]columnDef, len(result.Columns))
		for i, name := range result.Columns {
			columns[i] = columnDef{Name: name}
			if i < len(result.ColumnTypes) {
				columns[i].TypeCode = uint8(result.ColumnTypes[i])
			}
			if i < len(result.ColumnNational) {
				columns[i].National = result.ColumnNational[i]
			}
		}

		s.tracker.pendingQuery.cursor.columns = columns
	}

	// Capture rows from the QueryResult response.
	if s.tracker.pendingQuery != nil && s.tracker.pendingQuery.cursor != nil {
		columns := s.tracker.pendingQuery.cursor.columns
		for _, row := range result.Rows {
			values := make([]interface{}, len(row))
			for i, v := range row {
				values[i] = v
			}

			s.captureRow(columns, values)
		}

		// Store last row for continuation packet duplicate tracking
		if len(result.Rows) > 0 {
			s.tracker.pendingQuery.lastRow = result.Rows[len(result.Rows)-1]
		}
	}

	// Only complete the query on the end-of-data status object (ORA-01403):
	// result.NoData when it is proven, held when it is not.
	s.endFetch(result.End)
}

// endFetch acts on what a fetch packet said about the end of its fetch
// (readFetchEnd): a proven end completes the call, an unproven one holds it.
//
// Callers hold trackerMu (see interceptUpstreamMessage).
func (s *session) endFetch(end fetchEnd) {
	switch end {
	case fetchEndProven:
		s.completeQuery(nil, nil)
	case fetchEndUnproven:
		s.holdFetchEnd()
	case fetchEndNone:
	}
}

// holdFetchEnd records an end of fetch dbbat read but could not prove: the
// payload closed on the ORA-01403 status, and the rows ahead of it were not
// walked to it — a LOB or LONG fetch whose framing is not read, or a row value
// the packet boundary cut.
//
// The call stays pending, so row capture and the mid-stream limit checks still
// see whatever follows, and it completes at the client's next call
// (completeHeldFetch), its duration measured to this packet. The statement
// clock is suspended, for at most maxFetchEndHold (heldClockStart): leaving it
// running would let the watchdog end an idle session after every such fetch,
// stopping it would let a forged end hide a server stall indefinitely. Any
// later upstream packet before the client's next call means the response had
// not ended, and resumeHeldFetch re-arms the clock from the statement's own
// start, so a forged end only suspends the clock between two packets of one
// response, and never for longer than maxFetchEndHold.
//
// Callers hold trackerMu (see interceptUpstreamMessage).
func (s *session) holdFetchEnd() {
	pending := s.tracker.pendingQuery
	if pending == nil || pending.cursor == nil {
		return
	}

	pending.heldEnd = time.Now()
	s.refreshStatementClock()
}

// completeHeldFetch completes a call whose end of fetch was held, once the
// client sends its next call (opensCall): a Data packet that opens no call
// leaves the hold in place. Takes trackerMu.
func (s *session) completeHeldFetch() {
	s.trackerMu.Lock()
	defer s.trackerMu.Unlock()

	if pending := s.tracker.pendingQuery; pending != nil && !pending.heldEnd.IsZero() {
		s.completeQuery(nil, nil)
	}
}

// resumeHeldFetch undoes holdFetchEnd when the upstream sends more of the
// response: what looked like its end was not. Called for every upstream packet,
// ahead of the handlers, which may hold the call again.
//
// Callers hold trackerMu (see interceptUpstreamMessage).
func (s *session) resumeHeldFetch() {
	pending := s.tracker.pendingQuery
	if pending == nil || pending.heldEnd.IsZero() {
		return
	}

	pending.heldEnd = time.Time{}
	s.refreshStatementClock()
}

// handleOCLOSE cleans up cursor tracking when a cursor is closed. Takes
// trackerMu; forgetCursor is the variant for callers already holding it.
func (s *session) handleOCLOSE(cursorID uint16) {
	s.trackerMu.Lock()
	defer s.trackerMu.Unlock()

	s.forgetCursor(cursorID)
}

// forgetCursor drops one tracker entry. Callers hold trackerMu.
func (s *session) forgetCursor(cursorID uint16) {
	delete(s.tracker.cursors, cursorID)
}

// handleCloseCursors drops every cursor a close-cursors piggyback named.
//
// This is the whole reason s.tracker.cursors stays bounded on a long session,
// and the reason a recycled id resolves to the statement that owns it now
// rather than the one that used to: clients batch their closes, so removing one
// per frame left the rest behind as stale entries. The `tracked` attribute is
// the tracker's size afterwards — TestIntegration_CursorIDLearningMissRate
// asserts on it, which is what makes "no cap needed" a measured claim rather
// than an assumption.
func (s *session) handleCloseCursors(cursorIDs []uint16) {
	tracked := 0

	_ = s.book(func() error {
		for _, cursorID := range cursorIDs {
			s.forgetCursor(cursorID)
		}

		tracked = len(s.tracker.cursors)

		return nil
	})

	s.logger.DebugContext(s.ctx, logMsgCursorsClosed,
		slog.Int("closed", len(cursorIDs)),
		slog.Int("tracked", tracked),
	)
}

// rememberCursor records the statement a cursor id now stands for.
//
// Overwriting an existing entry is correct — Oracle really does recycle ids
// from a small per-session pool — but it is also the exact moment at which a
// re-execution could start resolving to the wrong statement, so an overwrite
// that changes the SQL is logged at WARN. It stays a signal and never a
// refusal: the original bug went unnoticed for so long precisely because this
// window was silent, and a WARN naming the id and both statements is what makes
// a future one visible.
//
// Callers hold trackerMu — both legs write here (handleOALL8 on the client
// side, learnCursorID on the upstream side).
func (s *session) rememberCursor(cursorID uint16, cursor *trackedCursor) {
	if prev, ok := s.tracker.cursors[cursorID]; ok && prev != cursor && prev.sql != cursor.sql {
		s.logger.WarnContext(s.ctx, logMsgRecycledCursorID,
			slog.Uint64("cursor_id", uint64(cursorID)),
			slog.String("previous_sql", truncateSQL(prev.sql, 200)),
			slog.String("sql", truncateSQL(cursor.sql, 200)),
		)
	}

	s.tracker.cursors[cursorID] = cursor
}

// captureRow hands a single captured row to the shared batching writer.
//
// The submit is non-blocking: if the writer's queue is full the row is dropped
// and the capture is marked degraded, because this runs inline with forwarding
// rows to the client and a slow moment in dbbat's own storage must never
// become a stall on the customer's query. Rows are never accumulated in
// memory here — the writer's bounded queue is the only buffer.
//
// Callers hold trackerMu: every counter it advances (rowNumber, capturedBytes,
// truncated) lives on the in-flight query, which the client leg reads when it
// completes that same query.
func (s *session) captureRow(columns []columnDef, values []interface{}) {
	pending := s.tracker.pendingQuery
	if pending == nil || pending.truncated {
		return
	}

	if !s.queryStorage.StoreResults {
		return
	}

	// Ensure the query record exists in the database: query_rows.query_id is
	// a foreign key, so the parent has to be there before any row flushes.
	if !pending.queryPersisted {
		s.persistQueryRecord()
	}

	if pending.rowSink == nil {
		return // No query record — nowhere to hang the rows
	}

	rowData := make(map[string]interface{})
	rowSize := int64(0)

	for i, col := range columns {
		var val interface{}
		if i < len(values) {
			val = values[i]
		}

		if val != nil {
			valStr := fmt.Sprintf("%v", val)
			rowSize += int64(len(valStr))
		}

		rowData[col.Name] = val
	}

	// Check limits
	if pending.rowNumber >= s.queryStorage.MaxResultRows ||
		pending.capturedBytes+rowSize > s.queryStorage.MaxResultBytes {
		pending.truncated = true

		return
	}

	jsonData, err := json.Marshal(rowData)
	if err != nil {
		return
	}

	pending.rowNumber++
	pending.capturedBytes += rowSize

	// Queue the row for the next batch. Row numbering is a producer-side
	// running counter (pending.rowNumber), so it stays correct across flush
	// boundaries.
	pending.rowSink.Add(store.QueryRow{
		RowNumber:    pending.rowNumber,
		RowData:      jsonData,
		RowSizeBytes: rowSize,
	})
}

// persistQueryRecord creates the query record in the database before streaming rows.
//
// Callers hold trackerMu. The INSERT does run under the lock, which is the one
// place bookkeeping blocks on dbbat's own storage — bounded, and cheaper than
// publishing a half-built pending query to the other goroutine.
func (s *session) persistQueryRecord() {
	pending := s.tracker.pendingQuery
	if pending == nil || pending.queryPersisted || pending.cursor == nil || s.store == nil {
		return
	}

	pending.queryPersisted = true

	query := &store.Query{
		ConnectionID: s.connectionUID,
		SQLText:      pending.cursor.sql,
		ExecutedAt:   pending.startTime,
		Parameters:   pending.binds.parameters(),
		// From the text the row stores, which is the text ValidateOracleQuery
		// ran over: `EXECUTE IMMEDIATE v_stmt` is marked, a literal is not.
		DynamicSQL: shared.DynamicSQLMarker(shared.SyntaxOracle, pending.cursor.sql),
	}

	created, err := s.store.CreateQuery(s.ctx, query)
	if err != nil {
		s.logger.ErrorContext(s.ctx, "failed to create query record", slog.Any("error", err))
		return
	}

	pending.queryUID = created.UID
	pending.rowSink = s.rowWriter.NewSinkFor(created.UID)

	s.stream.Query(created.UID, query)
}

// refuseStatement records a statement that access control declined and returns
// the refusal unchanged, so a caller reads as `return s.refuseStatement(...)`.
//
// Callers hold trackerMu (it bumps the in-session query counter).
func (s *session) refuseStatement(sql string, binds execBinds, refusal error) error {
	s.recordBlockedQuery(sql, binds, refusal)

	return refusal
}

// recordBlockedQuery persists a queries row for a statement refused by
// read_only, block_copy or block_ddl before a single byte of it reached
// upstream.
//
// Until this existed the refusal lived only in the process log (the WARN just
// above every call site) and in the pcapng capture when capture happened to be
// on — an evidence gap against PCI DSS 10.2.1.4, and an inconsistency with
// MySQL/MariaDB, MongoDB and SQL Server, which have always recorded one. The
// row carries the same error-string shape as those three so the UI badge and
// any log-based alerting treat all five protocols identically.
//
// duration_ms and rows_affected are 0 — the statement never ran — and the row
// is attributed to the session's connection like any other, so it joins to the
// user and the database. It deliberately does not touch pendingQuery: a
// refused statement is not in flight, and the previous query (if any) is still
// owed its own completion.
//
// Callers hold trackerMu (it bumps the in-session query counter).
func (s *session) recordBlockedQuery(sql string, binds execBinds, refusal error) {
	if refusal == nil || s.completionStore == nil || s.connectionUID == uuid.Nil {
		return
	}

	errText := refusal.Error()
	duration := float64(0)
	rowsAffected := int64(0)

	query := &store.Query{
		ConnectionID: s.connectionUID,
		SQLText:      sql,
		ExecutedAt:   time.Now(),
		DurationMs:   &duration,
		RowsAffected: &rowsAffected,
		Parameters:   binds.parameters(),
		// Last gate before the store: never persist an "error" that is not
		// readable text. See shared.SanitizeQueryError.
		Error: shared.SanitizeQueryError(s.ctx, s.logger, &errText),
		// A refused statement carries the marker too: it is a fact about the
		// statement, and Error already says what dbbat decided.
		DynamicSQL: shared.DynamicSQLMarker(shared.SyntaxOracle, sql),
	}

	go safe.RunGuarded(s.ctx, s.logger, goroutineNameBlockedQuery, func() {
		created, err := s.completionStore.CreateQuery(s.ctx, query)
		if err != nil {
			s.logger.ErrorContext(s.ctx, "failed to log blocked query", slog.Any("error", err))

			return
		}

		s.stream.Query(created.UID, query)

		// Bytes are left to the TTC error frame's own accounting; this only
		// bumps the connection's query counter so a refused attempt shows up
		// there too.
		if err := s.completionStore.IncrementConnectionStats(s.ctx, s.connectionUID, 0); err != nil {
			s.logger.ErrorContext(s.ctx, "failed to increment connection stats", slog.Any("error", err))
		}
	})

	// The attempt counts against the in-session query quota, exactly as it
	// does on the three protocols that already recorded refusals.
	if s.grant != nil {
		s.grant.QueryCount++
		s.usage.AddQueries(1)
	}
}

// queryCompletionStore is the slice of the store that query completion writes
// through: the create-on-completion path, the update-after-streaming path, and
// the connection byte counter. It exists so the completion path can be driven
// by a unit test — the error text a completed query records is the property
// this package's mid-fetch handling hinges on.
type queryCompletionStore interface {
	CreateQuery(ctx context.Context, query *store.Query) (*store.Query, error)
	UpdateQueryCompletion(
		ctx context.Context,
		uid uuid.UUID,
		durationMs *float64,
		rowsAffected *int64,
		queryError *string,
		resultsTruncated bool,
		resultsDropped bool,
	) error
	IncrementConnectionStats(ctx context.Context, uid uuid.UUID, bytes int64) error
}

// completeQuery finalizes a query record with duration and updates connection stats.
// Rows have already been streamed to the database during capture.
//
// bytes_transferred is computed from the wire-level CountingConn around the
// client socket — this captures TNS framing, AUTH/OALL8/OFETCH payloads and
// error packets, fixing the previous undercount that summed only response
// payload lengths.
//
// Callers hold trackerMu. Both relay goroutines reach here — the client leg
// through flushPendingQuery when a new statement starts, the upstream leg
// through completeQueryFromOER when the server ends the call — and it is a
// read-modify-write of lastBytesSnapshot and of the grant's byte counter, so
// racing it double-counts (or loses) bytes charged against a quota.
func (s *session) completeQuery(rowsAffected *int64, queryError *string) {
	pending := s.tracker.pendingQuery
	if pending == nil || pending.cursor == nil {
		return
	}

	s.tracker.pendingQuery = nil
	s.refreshStatementClock()

	// Last gate before the store: never persist an "error" that is not readable
	// text. See shared.SanitizeQueryError.
	queryError = shared.SanitizeQueryError(s.ctx, s.logger, queryError)

	total := s.cumulativeClientBytes()
	bytesTransferred := total - s.lastBytesSnapshot
	s.lastBytesSnapshot = total

	ended := time.Now()
	if !pending.heldEnd.IsZero() {
		ended = pending.heldEnd
	}

	duration := float64(ended.Sub(pending.startTime).Milliseconds())

	// Use captured row count as rows_affected if not provided by the caller.
	if rowsAffected == nil && pending.rowNumber > 0 {
		rc := int64(pending.rowNumber)
		rowsAffected = &rc
	}

	// If the query record was already created (rows were streamed), update it.
	// Otherwise, create it now (no-result queries like DML).
	if pending.queryPersisted && pending.queryUID != uuid.Nil {
		// Update with duration, error, rows affected. results_truncated is only
		// known now: the row was inserted before any row was streamed.
		if s.completionStore != nil {
			go safe.RunGuarded(s.ctx, s.logger, goroutineNameQueryCompletion, func() {
				s.finalizeQuery(pending.queryUID, pending.rowSink, &duration,
					rowsAffected, queryError, pending.truncated, bytesTransferred)
			})
		}
	} else if s.completionStore != nil {
		// Create the query record (no rows to stream)
		query := &store.Query{
			ConnectionID:     s.connectionUID,
			SQLText:          pending.cursor.sql,
			ExecutedAt:       pending.startTime,
			DurationMs:       &duration,
			RowsAffected:     rowsAffected,
			Error:            queryError,
			Parameters:       pending.binds.parameters(),
			ResultsTruncated: pending.truncated,
			DynamicSQL:       shared.DynamicSQLMarker(shared.SyntaxOracle, pending.cursor.sql),
		}

		go safe.RunGuarded(s.ctx, s.logger, goroutineNameQueryRecord, func() {
			if _, err := s.completionStore.CreateQuery(s.ctx, query); err != nil {
				s.logger.ErrorContext(s.ctx, "failed to log query", slog.Any("error", err))
			}

			if err := s.completionStore.IncrementConnectionStats(s.ctx, s.connectionUID, bytesTransferred); err != nil {
				s.logger.ErrorContext(s.ctx, "failed to increment connection stats", slog.Any("error", err))
			}
		})
	}

	// Update local grant state for in-session quota checks
	if s.grant != nil {
		s.grant.QueryCount++
		s.usage.AddQueries(1)
		s.grant.BytesTransferred += bytesTransferred
	}
}

// finalizeQuery updates a query record with completion data (duration, error,
// whether row capture stopped on a storage limit, and whether the row writer
// had to drop rows).
//
// It runs in its own goroutine, which is what makes the flush barrier
// affordable: the tail of the capture must land before the query reads as
// complete, or the UI shows a finished query with rows still arriving.
func (s *session) finalizeQuery(
	queryUID uuid.UUID,
	rowSink *shared.QuerySink,
	duration *float64,
	rowsAffected *int64,
	queryError *string,
	resultsTruncated bool,
	bytesTransferred int64,
) {
	rowSink.Flush(s.ctx)

	if err := s.completionStore.UpdateQueryCompletion(
		s.ctx, queryUID, duration, rowsAffected, queryError, resultsTruncated, rowSink.Dropped(),
	); err != nil {
		s.logger.ErrorContext(s.ctx, "failed to finalize query", slog.Any("error", err))
	}

	if err := s.completionStore.IncrementConnectionStats(s.ctx, s.connectionUID, bytesTransferred); err != nil {
		s.logger.ErrorContext(s.ctx, "failed to increment connection stats", slog.Any("error", err))
	}
}

// writeTTCError ends the client's call with an ORA error.
//
// This is the frame every Oracle refusal rides on — `read_only`, `block_ddl`,
// `block_copy`, a quota, an expired or revoked grant — so what it emits has to
// be something a real client accepts as the end of a call, not merely something
// that looks like an error. It used to emit a TTC Response (0x08) with
// fixed-width big-endian fields, which no client parses: measured against
// Oracle 23ai Free, go-ora's ExecContext never returned from a refused
// statement at all.
//
// A server ends a call with an OER (message type 0x04) whose body is the TTC
// summary object, and that is what this builds — see encodeOER for the layout
// and for how the two negotiated variations in it are resolved. Nothing else in
// the message matters to a client: go-ora leaves its read loop on the message
// type alone (`msg == 4`), and python-oracledb treats a processed error info as
// the end of the response, so both come back with the ORA code and text and the
// connection stays usable for the next statement.
//
// The frame itself is built by encodeOERPacket, which the AUTH-phase refusal
// shares — see its comment for what a second, hand-rolled frame builder cost.
func (s *session) writeTTCError(oraErrorCode int, message string) error {
	shape, seq, callNumber := s.nextOERFrame()

	frame := encodeOERPacket(shape, oerSummary{
		CallStatus:   1,
		SeqNumber:    seq,
		ErrorCode:    oraErrorCode,
		ErrorMessage: oerErrorText(oraErrorCode, message),
		CallNumber:   callNumber,
	})

	if _, err := s.clientConn.Write(frame); err != nil {
		return fmt.Errorf("write TTC error frame: %w", err)
	}

	return nil
}

// oerMaxMessageLen keeps a synthesized error text inside the short (single
// length byte) CLR form, whose encoding is the same whatever the session
// negotiated.
const oerMaxMessageLen = 240

// sendOracleError sends an ORA-01031 (insufficient privileges) error to the client.
func (s *session) sendOracleError(queryErr error) error {
	return s.writeTTCError(1031, queryErr.Error())
}

// truncateSQL truncates SQL for logging purposes.
func truncateSQL(sql string, maxLen int) string {
	if len(sql) <= maxLen {
		return sql
	}

	return sql[:maxLen] + "..."
}

// parseResponseRowsAffected attempts to extract rows affected from a TTC Response.
func parseResponseRowsAffected(ttcPayload []byte) *int64 {
	if len(ttcPayload) < 10 {
		return nil
	}

	// Row count at offset 8 (func + seq + errcode + cursor)
	rowCount := int64(binary.BigEndian.Uint32(ttcPayload[8:12]))
	if rowCount > 0 {
		return &rowCount
	}

	return nil
}

// decodeCursorIDFromOCLOSE extracts cursor ID from an OCLOSE payload.
// OCLOSE layout: func(1) + cursorID(2)
func decodeCursorIDFromOCLOSE(ttcPayload []byte) (uint16, error) {
	if len(ttcPayload) < 3 {
		return 0, fmt.Errorf("%w: OCLOSE needs at least 3 bytes", ErrTTCPayloadTooShort)
	}

	return binary.BigEndian.Uint16(ttcPayload[1:3]), nil
}

// checkQuotas checks whether quota limits have been reached. It also enforces
// the grant's expiry between commands: expiry is otherwise only validated at
// connect time, so without this a session opened just before expiry could keep
// issuing queries indefinitely.
//
// Callers hold trackerMu: it reads the in-session grant counters that
// completeQuery advances from whichever goroutine finished the last query.
func (s *session) checkQuotas() error {
	// A grant revoked mid-session invalidates every subsequent command, even
	// before the watchdog force-closes the connection.
	if s.revocation.Revoked() {
		return shared.ErrGrantRevoked
	}

	if s.grant == nil {
		return nil
	}

	if !s.grant.ExpiresAt.IsZero() && !time.Now().Before(s.grant.ExpiresAt) {
		return shared.ErrGrantExpired
	}

	// The grant's consumption across all its sessions, not just this one's.
	queries, bytes := shared.QuotaUsage(s.grant, s.usage)

	if maxQueries := s.grant.MaxQueryCounts(); maxQueries != nil && queries >= *maxQueries {
		return ErrQueryLimitExceed
	}

	if maxBytes := s.grant.MaxBytesTransferred(); maxBytes != nil && bytes >= *maxBytes {
		return ErrDataLimitExceed
	}

	return nil
}

// holdIfNeeded runs the approval gate for one statement, after the static
// validators and before anything is forwarded upstream. Returns the uid of the
// pending row the gate created (uuid.Nil when no hold happened).
//
// Deliberately called with trackerMu NOT held: a hold has no timeout, and the
// upstream reader takes that lock for every packet it relays. Holding it here
// would freeze the response leg of the session for as long as a human takes to
// answer. That is why each statement handler is two book() steps with this
// call in between rather than one.
func (s *session) holdIfNeeded(sql string) (uuid.UUID, error) {
	if !s.approvalGate.Active() {
		return uuid.Nil, nil
	}

	pattern, matched := s.approvalGate.Match(sql)
	if !matched {
		return uuid.Nil, nil
	}

	var gone <-chan struct{}

	if s.watched != nil {
		gone = s.watched.Park()
		defer s.watched.Unpark()
	}

	return s.approvalGate.Hold(s.ctx, shared.HoldRequest{
		SQL:        sql,
		Pattern:    pattern,
		DynamicSQL: shared.DynamicSQLMarker(shared.SyntaxOracle, sql),
		StartedAt:  time.Now(),
		ClientGone: gone,
		Guard:      s.guard,
		OnPending:  s.setHeldQuery,
	})
}

// setHeldQuery records the currently parked statement so an out-of-band
// cancellation path can end it.
func (s *session) setHeldQuery(uid uuid.UUID) {
	s.heldMu.Lock()
	s.heldQueryUID = uid
	s.heldMu.Unlock()
}

// heldQuery is the uid of the statement currently parked on a human, uuid.Nil
// when nothing is.
func (s *session) heldQuery() uuid.UUID {
	s.heldMu.Lock()
	defer s.heldMu.Unlock()

	return s.heldQueryUID
}

// refreshStatementClock points the session's statement clock at the call
// currently executing upstream, or clears it when none is. A call whose end of
// fetch is held (holdFetchEnd) is timed with the hold taken out, for at most
// maxFetchEndHold (heldClockStart).
//
// Recomputed from the tracker rather than incremented and decremented: TTC is
// request/response on one connection, so there is exactly one pending call at a
// time and "recompute" is the same as "set or clear" — but reading the state
// rather than tracking a second copy of it is what keeps the two from drifting.
//
// Callers hold trackerMu (every caller is inside a book()).
func (s *session) refreshStatementClock() {
	if s.tracker == nil || s.tracker.pendingQuery == nil {
		s.statementClock.Stop()

		return
	}

	pending := s.tracker.pendingQuery
	s.statementClock.Rearm(heldClockStart(pending.startTime, pending.heldEnd, s.statementLimit))
}

// maxFetchEndHold bounds how long a held end of fetch (holdFetchEnd) suspends
// the statement clock. Past it, the clock counts from the statement's own start
// again, as if the hold had never been.
//
// It is the trade-off between the two readings of a held end. A genuine one
// leaves the server idle and the client free to sit on its connection: a pool
// that parks it after a LOB, LONG or REF CURSOR fetch sends nothing until it
// reuses it, and that next message is what completes the call. A forged one
// leaves the server streaming, and the clock must catch a stall there. Ten
// minutes covers a pool's reuse of a connection in practice, and bounds what a
// forged end buys: the server's work past the limit is at most this, once per
// statement, since the next packet of the response re-arms the clock from the
// statement's start (resumeHeldFetch). See docs/oracle.md.
const maxFetchEndHold = 10 * time.Minute

// heldClockStart is the instant the statement clock counts from for a call
// started at start whose end of fetch was held at heldEnd (zero when none is),
// under a statement limit of limit.
//
// The watchdog fires once now - since exceeds limit (plus its grace). Counting
// from max(start, heldEnd + maxFetchEndHold - limit) makes it fire at
// max(start + limit, heldEnd + maxFetchEndHold): never inside the hold, and,
// once the hold has run out, exactly when counting from the statement's own
// start would. With no limit there is nothing to enforce, and the clock simply
// counts from the start.
func heldClockStart(start, heldEnd time.Time, limit time.Duration) time.Time {
	if heldEnd.IsZero() || limit <= 0 {
		return start
	}

	if resumed := heldEnd.Add(maxFetchEndHold - limit); resumed.After(start) {
		return resumed
	}

	return start
}
