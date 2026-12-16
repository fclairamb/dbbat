package mysql

import (
	"fmt"
	"log/slog"
	"regexp"
	"strconv"
	"strings"
	"time"

	gomysql "github.com/go-mysql-org/go-mysql/mysql"
	"github.com/google/uuid"

	"github.com/fclairamb/dbbat/internal/approval"
	"github.com/fclairamb/dbbat/internal/proxy/shared"
	"github.com/fclairamb/dbbat/internal/safe"
	"github.com/fclairamb/dbbat/internal/store"
)

// handler implements go-mysql-org/go-mysql server.Handler for a single Session.
//
// Phase 2 wraps every command with:
//   - Quota checks against the session's grant
//   - SQL validation via shared.ValidateMySQLQuery
//   - A query log row (insert + completion fields in a single async write)
//   - Refusal of dangerous protocol commands (replication, shutdown, etc.)
//
// Result row capture is deferred to Phase 3 (text protocol) and a v2 follow-up
// (binary protocol).
type handler struct {
	session *Session
}

// UseDB is called both during the MySQL handshake (when the client includes a
// default database name in HandshakeResponse41) and at command time on
// COM_INIT_DB.
//
// During handshake (s.authComplete == false) we just stash the requested
// database name; the auth handler validates it in OnAuthSuccess. Command-time
// switches go to switchDatabase, which is also where a text `USE` lands.
func (h *handler) UseDB(dbName string) error {
	if !h.session.authComplete {
		h.session.requestedDB = dbName

		return nil
	}

	return h.switchDatabase("USE "+dbName, dbName)
}

// switchDatabase is *the* decision on whether this session may move to another
// database, and there is deliberately only one of it.
//
// A client can ask two ways — the `COM_INIT_DB` packet, and the SQL text `USE
// otherdb` sent as an ordinary `COM_QUERY` — and go-mysql's command dispatch
// routes them to different handlers, so for a while only the first was refused.
// Two implementations of "may this session change database" is exactly the drift
// that becomes an authorization bug, so both paths call this.
//
// Refusing is independent of the grant's controls: a full-write grant on one
// database is not a grant on another, and because `queries` has no database
// column of its own every statement after a successful switch would be recorded
// against the database the grant *does* cover.
//
// Switching to the granted database stays allowed — clients emit it routinely
// on connect — and is answered here rather than relayed, exactly as
// `COM_INIT_DB` always was: the session is already on that database, and the
// name the client used may be the dbbat entry's rather than the upstream's.
//
// The comparison is exact, matching what `COM_INIT_DB` has always done. MySQL's
// own case sensitivity for database names is filesystem-dependent, so the exact
// match is the fail-closed direction.
func (h *handler) switchDatabase(sqlText, dbName string) error {
	if h.namesSessionDatabase(dbName) {
		h.recordQuery(sqlText, nil, time.Now(), nil)

		return nil
	}

	h.recordQuery(sqlText, nil, time.Now(), ptrErrString(ErrSwitchDatabaseDenied))

	return ErrSwitchDatabaseDenied
}

// namesSessionDatabase reports whether dbName is this session's own database,
// under either name it answers to: the dbbat entry's, which is what the client's
// connection string carries, and the real one on the target.
//
// It is the comparison every "may this session change database" answer is built
// on, and there is deliberately only one of it.
func (h *handler) namesSessionDatabase(dbName string) bool {
	db := h.session.database

	return db != nil && (dbName == db.Name || dbName == db.DatabaseName)
}

// HandleQuery handles COM_QUERY (text protocol).
//
// runIntercepted is handed the *client's* text — it is what every control
// matches on and what the queries row and the audit chain record. Only the
// closure, which runs after all of them have passed, sees the tagged text, so
// the tag exists on the wire to the upstream and nowhere else. Inert unless
// DBB_QUERY_TAGGING is on.
func (h *handler) HandleQuery(query string) (*gomysql.Result, error) {
	return h.runIntercepted(query, nil, textExec(h.session.upstreamConn, h.upstreamText(query)))
}

// upstreamText is the one place a statement's text differs between what dbbat
// enforces and records — the client's — and what the upstream parses.
//
// There are exactly two callers, HandleQuery and HandleStmtPrepare, and both
// call it at the last possible moment: after every grant control, every bypass
// scan and any approval hold have run on the client's text. Returns its
// argument unchanged unless DBB_QUERY_TAGGING is on.
func (h *handler) upstreamText(sql string) string {
	return h.session.queryTag.Apply(sql)
}

// HandleFieldList implements COM_FIELD_LIST. Deprecated since MySQL 5.7 but
// still issued by some legacy clients. Forwarded without validation — it's a
// metadata read, not a query execution.
func (h *handler) HandleFieldList(table string, wildcard string) ([]*gomysql.Field, error) {
	return h.session.upstreamConn.FieldList(table, wildcard)
}

// HandleStmtPrepare prepares a statement against the upstream and logs the
// prepare itself (separate from each subsequent EXECUTE) so audit shows the
// full lifecycle.
func (h *handler) HandleStmtPrepare(query string) (int, int, any, error) {
	start := time.Now()
	syntheticSQL := "PREPARE: " + query

	// COM_STMT_EXECUTE reaches runIntercepted and is covered there, but a
	// prepare is its own command and never passes through it — so the switch
	// check has to be repeated on this path rather than assumed.
	//
	// Any `USE` shape is refused here, including the granted database: unlike
	// COM_QUERY there is no OK packet to answer with, only a statement handle
	// dbbat would have to invent. MySQL does not accept `USE` as a preparable
	// statement in the first place, so nothing legitimate is lost.
	if _, isUse := shared.MySQLUseTarget(query); isUse {
		h.recordQuery(syntheticSQL, nil, start, ptrErrString(ErrSwitchDatabaseDenied))

		return 0, 0, nil, ErrSwitchDatabaseDenied
	}

	// Tagged once, here, on the text the upstream actually parses. Every later
	// COM_STMT_EXECUTE runs that same prepared statement, so it inherits the
	// tag for free — which is just as well, since COM_STMT_EXECUTE is a binary
	// payload with no statement text to tag.
	//
	// syntheticSQL above, and everything recordQuery writes, keep the client's
	// text.
	stmt, err := h.session.upstreamConn.Prepare(h.upstreamText(query))
	if err != nil {
		errStr := err.Error()
		h.recordQuery(syntheticSQL, nil, start, &errStr)

		return 0, 0, nil, err
	}

	h.recordQuery(syntheticSQL, nil, start, nil)

	return stmt.ParamNum(), stmt.ColumnNum(), stmt, nil
}

// HandleStmtExecute runs a prepared statement against the upstream, logging
// the SQL and parameter values and capturing the binary rows it returns.
func (h *handler) HandleStmtExecute(ctx any, query string, args []any) (*gomysql.Result, error) {
	stmt, ok := upstreamStmt(ctx)
	if !ok {
		return nil, ErrCommandNotPermitted
	}

	params := stringifyArgs(args)

	return h.runIntercepted(query, params, stmtExec(stmt, args))
}

// HandleStmtClose releases the upstream prepared statement.
func (h *handler) HandleStmtClose(ctx any) error {
	stmt, ok := upstreamStmt(ctx)
	if !ok {
		return nil
	}

	return stmt.Close()
}

// HandleOtherCommand explicitly refuses commands that would let a client
// step outside the proxy's audit/security model: replication protocol commands
// (binlog dump, register slave, table dump) and admin commands (shutdown,
// process kill, debug). Any other unhandled command is also refused — better
// to err on the side of denial.
func (h *handler) HandleOtherCommand(cmd byte, _ []byte) error {
	h.session.logger.WarnContext(h.session.ctx, "MySQL command refused",
		slog.String("command", commandName(cmd)),
		slog.Any("byte", cmd))

	return ErrCommandNotPermitted
}

// runIntercepted is the common path for COM_QUERY and COM_STMT_EXECUTE.
// It checks quotas, validates the SQL, then relays the upstream's response as
// it arrives (see resultStream), capturing result rows and recording the
// outcome (single async query log row + StoreQueryRows) once it is complete.
func (h *handler) runIntercepted(
	sql string,
	params *store.QueryParameters,
	exec upstreamExec,
) (*gomysql.Result, error) {
	s := h.session

	// A grant revoked mid-session invalidates every subsequent command, even
	// before the watchdog force-closes the connection.
	if s.revocation.Revoked() {
		errStr := shared.ErrGrantRevoked.Error()
		h.recordQuery(sql, params, time.Now(), &errStr)

		return nil, shared.ErrGrantRevoked
	}

	if err := checkQuotas(s.grant, s.usage); err != nil {
		errStr := err.Error()
		h.recordQuery(sql, params, time.Now(), &errStr)

		return nil, err
	}

	// A text `USE otherdb` is the same request as COM_INIT_DB and gets the same
	// answer, from the same function. It sits ahead of the grant controls
	// because it is not one of them: no combination of read_only, block_ddl and
	// block_copy makes another database in scope.
	//
	// It is answered here rather than forwarded, so an allowed `USE <granted
	// db>` costs no upstream round trip and a refused one never reaches the
	// upstream at all. Returning a nil *Result with a nil error makes go-mysql
	// write the OK packet the client expects.
	if target, isUse := shared.MySQLUseTarget(sql); isUse {
		return nil, h.switchDatabase(sql, target)
	}

	if err := h.checkPreparedSwitch(sql, params); err != nil {
		return nil, err
	}

	// The `EXECUTE <name>` half of the prepared-statement pair, which carries no
	// text for ValidateMySQLQuery to classify. Ahead of it rather than after, so
	// an EXECUTE dbbat cannot vouch for never reaches the upstream.
	if err := h.checkPreparedName(sql); err != nil {
		errStr := err.Error()
		h.recordQuery(sql, params, time.Now(), &errStr)

		return nil, err
	}

	if err := shared.ValidateMySQLQuery(sql, s.grant); err != nil {
		errStr := err.Error()
		h.recordQuery(sql, params, time.Now(), &errStr)

		return nil, err
	}

	// Limit: the pinned per-statement timeout. Same place as the grant
	// controls above so the two cannot drift, and same shape of refusal.
	if err := h.checkStatementTimeoutBypass(sql); err != nil {
		errStr := err.Error()
		h.recordQuery(sql, params, time.Now(), &errStr)

		return nil, err
	}

	// Only now, with the payload cleared by the same controls the outer statement
	// went through, is the prepared name worth remembering.
	h.rememberPreparedName(sql)

	// A KILL aimed at another connection may be releasing a statement parked
	// on a human. Handle that before running the statement upstream; the KILL
	// itself still goes through, so a genuinely running query is killed too.
	if s.releaseHoldForKill(sql) {
		s.logger.InfoContext(s.ctx, "KILL released an approval hold", slog.String("sql", sql))
	}

	// Approval hold — after the static validators, before the statement is
	// executed upstream. The row it creates is completed in place afterwards.
	approvalUID, herr := s.holdIfNeeded(sql, params)
	if herr != nil {
		if approvalUID == uuid.Nil {
			errStr := herr.Error()
			h.recordQuery(sql, params, time.Now(), &errStr)
		} else {
			// The hold already persisted (and resolved) the row; recording a
			// second one would duplicate the statement in /queries.
			h.completeHeldQuery(approvalUID, herr)
		}

		return nil, herr
	}

	// The clock starts when the statement is actually handed upstream, which
	// is *after* any approval hold resolved: time parked on a human is not the
	// statement's to account for.
	start := time.Now()

	s.statementClock.StartAt(start)

	// The clock is stopped, and the statement recorded, by the stream once
	// the upstream's response has been read to its end.
	return h.relay(sql, params, approvalUID, start, exec)
}

// checkPreparedSwitch refuses a `PREPARE <name> FROM '<literal>'` whose literal
// is a database switch.
//
// `PREPARE s FROM 'USE otherdb'` followed by `EXECUTE s` performs exactly the
// switch this proxy refuses, one statement later and through text every check
// around it steps over: `PREPARE` matches no write or DDL keyword and no blocked
// pattern, and the switch scan reads the outer statement, not the literal. It is
// the MySQL spelling of SQL Server's `EXEC('…')`.
//
// The grant's own controls reach inside the same literal, through
// shared.ValidateMySQLQuery — so `PREPARE s FROM 'DELETE FROM t'` is refused
// under `read_only` exactly as a direct `DELETE` is. The switch decision stays
// here rather than there because it is not a grant control: no combination of
// read_only, block_ddl and block_copy makes another database in scope.
func (h *handler) checkPreparedSwitch(sql string, params *store.QueryParameters) error {
	prepared, readable := shared.MySQLDynamicSQL(sql)
	if !readable {
		errStr := ErrPreparedTextNotCheckable.Error()
		h.recordQuery(sql, params, time.Now(), &errStr)

		return ErrPreparedTextNotCheckable
	}

	target, isUse := h.preparedSwitchTarget(prepared)
	if !isUse {
		return nil
	}

	// Its own database is refused too — the same superset COM_STMT_PREPARE
	// refuses, and for the same reason. dbbat answers a switch itself rather
	// than forwarding it, so there is no handle to hand back, and an OK here
	// would leave the client holding a name that was never prepared upstream.
	// Recorded as the refusal it is, rather than through switchDatabase's
	// allowed branch, which would log a success the client never got.
	if h.namesSessionDatabase(target) {
		errStr := ErrSwitchDatabaseDenied.Error()
		h.recordQuery(sql, params, time.Now(), &errStr)

		return ErrSwitchDatabaseDenied
	}

	// A foreign database is switchDatabase's call, so it earns the same error
	// and the same audit row a direct `USE otherdb` does.
	return h.switchDatabase(sql, target)
}

// preparedSwitchTarget reports the database a prepared statement's text would
// switch to. There is at most one payload — the client leg carries one statement
// per COM_QUERY — but it is read as a list so no shape goes unexamined.
func (h *handler) preparedSwitchTarget(prepared shared.DynamicSQL) (string, bool) {
	for _, text := range prepared.Payloads {
		if target, isUse := shared.MySQLUseTarget(text); isUse {
			return target, true
		}
	}

	return "", false
}

// checkPreparedName refuses an `EXECUTE <name>` whose `PREPARE` dbbat could not
// read, under a grant carrying `read_only` or `block_ddl`.
//
// The pair is one decision spread over two statements: `EXECUTE s` carries no
// statement text, so nothing about it can be classified on its own. Checking the
// PREPARE and then letting any EXECUTE through would close nothing — the client
// would only have to build its text with `PREPARE s FROM @sql`, which dbbat
// cannot read, and then run it. So the two halves are held to the same rule:
// what dbbat could not vouch for at PREPARE time is what it refuses to execute.
//
// Under those two controls only, exactly like the opaque forms
// (shared.RefusesOpaqueDynamicSQL): a `block_copy`-only grant and a grant with no
// controls are unaffected, because dynamic SQL defeats neither.
//
// An unreadable PREPARE never reaches the map: it is refused outright by
// checkPreparedSwitch, and an opaque one is refused by ValidateMySQLQuery under
// these same two controls — so a name is missing here only when its PREPARE was
// refused, never happened, or happened under a grant that has since changed.
func (h *handler) checkPreparedName(sql string) error {
	prepared, readable := shared.MySQLPreparedStatement(sql)
	if !readable {
		return ErrPreparedTextNotCheckable
	}

	if prepared.Kind != shared.MySQLPrepareExecute {
		return nil
	}

	if !shared.RefusesOpaqueDynamicSQL(h.session.grant) {
		return nil
	}

	if h.session.checkedPrepares[preparedNameKey(prepared.Name)] {
		return nil
	}

	return shared.ErrDynamicSQLOpaque
}

// rememberPreparedName records the outcome of a `PREPARE <name> FROM …` that has
// just passed every control, so the matching `EXECUTE <name>` can be answered.
//
// A PREPARE whose text dbbat could not read statically clears the name rather
// than leaving whatever was there: re-preparing a name replaces the statement it
// stands for, so a stale "checked" flag would be the bypass this bookkeeping
// exists to close.
func (h *handler) rememberPreparedName(sql string) {
	prepared, readable := shared.MySQLPreparedStatement(sql)
	if !readable || prepared.Kind != shared.MySQLPrepareDefine {
		return
	}

	if h.session.checkedPrepares == nil {
		h.session.checkedPrepares = make(map[string]bool)
	}

	h.session.checkedPrepares[preparedNameKey(prepared.Name)] = len(prepared.Dynamic.Payloads) > 0
}

// dynamicSQLMarker is the queries.dynamic_sql marker for one statement on this
// session: shared.DynamicSQLMarker over its text (`PREPARE s FROM @v`, MariaDB's
// `EXECUTE IMMEDIATE @v`), plus the half of the pair that carries no text.
//
// `EXECUTE <name>` runs whatever the matching PREPARE prepared, so it is marked
// when checkedPrepares holds the name as false — prepared on this session from
// text dbbat could not read. A name that was never prepared here (or whose
// PREPARE was refused, which never reaches the map) is not marked: dbbat knows
// nothing about it, which is a different fact, and the EXECUTE's own error says
// what happened to it.
//
// Command path only, like every other reader of checkedPrepares.
func (s *Session) dynamicSQLMarker(sql string) *string {
	if marker := shared.DynamicSQLMarker(shared.SyntaxMySQL, sql); marker != nil {
		return marker
	}

	prepared, readable := shared.MySQLPreparedStatement(sql)
	if !readable || prepared.Kind != shared.MySQLPrepareExecute {
		return nil
	}

	if checked, known := s.checkedPrepares[preparedNameKey(prepared.Name)]; known && !checked {
		return shared.OpaqueDynamicSQLMarker()
	}

	return nil
}

// preparedNameKey folds a prepared-statement name for lookup. MySQL treats these
// names case-insensitively, so `EXECUTE S` runs what `PREPARE s` prepared and the
// map must agree.
func preparedNameKey(name string) string {
	return strings.ToLower(name)
}

// holdIfNeeded runs the approval gate for one MySQL statement.
func (s *Session) holdIfNeeded(sql string, params *store.QueryParameters) (uuid.UUID, error) {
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
		Params:     params,
		Pattern:    pattern,
		DynamicSQL: s.dynamicSQLMarker(sql),
		StartedAt:  time.Now(),
		ClientGone: gone,
		Guard:      s.guard,
		OnPending:  s.setHeldQuery,
	})
}

// completeHeldQuery records the outcome on the row an approval hold already
// created, rather than inserting a duplicate.
func (h *handler) completeHeldQuery(queryUID uuid.UUID, cause error) {
	s := h.session

	if s.server == nil || s.server.store == nil {
		return
	}

	errStr := cause.Error()

	go safe.RunGuarded(s.ctx, s.logger, goroutineNameHeldQueryCompletion, func() {
		if err := s.server.store.UpdateQueryCompletion(s.ctx, queryUID, nil, nil, &errStr, false, false); err != nil {
			s.logger.DebugContext(s.ctx, "failed to complete held query", slog.Any("error", err))
		}
	})
}

// KillHeldQuery ends a statement parked on a human in response to a
// MySQL KILL QUERY. Reports whether anything was parked.
func (s *Session) KillHeldQuery() bool {
	uid := s.heldQuery()
	if uid == uuid.Nil || s.server == nil || s.server.approvalDeps.Registry == nil {
		return false
	}

	return s.server.approvalDeps.Registry.Resolve(approval.Decision{
		QueryUID: uid,
		Status:   store.ApprovalAbandoned,
		Reason:   "canceled by the client (KILL QUERY)",
		At:       time.Now(),
	})
}

// recordQuery inserts a single query log row (asynchronously) with all
// completion fields populated, then stores any captured result rows and
// bumps connection stats. Updates the session's grant counters so in-session
// quota checks reflect work just done.
//
// capturedRows is nil for non-SELECT queries, validation failures, and
// synthetic USE/PREPARE entries.
//
// bytes_transferred is computed from the wire-level CountingConn around the
// client socket — it captures the COM_QUERY/COM_STMT_EXECUTE request, the
// full result-set response (header packets, row packets, EOF/OK), and any
// error packets. Replaces the previous JSON-encoded row size which only
// counted the captured-row payload.
//
// It reads the session's prepared-statement names to mark the row (see
// Session.dynamicSQLMarker), so it must be called from the command path, like
// every other reader of checkedPrepares. A caller on the result-stream reader
// goroutine computes the marker on the command path beforehand and calls
// recordQueryWithUID itself.
func (h *handler) recordQuery(sql string, params *store.QueryParameters, start time.Time, queryError *string) {
	h.recordQueryWithUID(uuid.Nil, sql, params, start, nil, false, nil, queryError, h.session.dynamicSQLMarker(sql))
}

// recordQueryWithUID is recordQuery with an optional pre-existing row uid: when
// an approval hold already inserted the statement, the completion is an UPDATE
// on that row instead of a second INSERT.
//
// resultsTruncated reports that capture stopped on a storage limit, so the
// stored rows are a prefix of what the client actually received.
//
// Captured rows go through the process-wide batching writer rather than a
// dedicated INSERT, so a busy proxy amortizes the round-trip across queries and
// sessions. The completion write happens after the writer's flush barrier,
// which is also when results_dropped is known.
//
// dynamicSQL is the row's queries.dynamic_sql marker, computed by the caller
// with Session.dynamicSQLMarker on the command path: this function runs on the
// result-stream reader goroutine too, where the session's prepared-statement
// names cannot be read without racing the next command.
func (h *handler) recordQueryWithUID(
	queryUID uuid.UUID,
	sql string,
	params *store.QueryParameters,
	start time.Time,
	capturedRows []store.QueryRow,
	resultsTruncated bool,
	rowsAffected *int64,
	queryError *string,
	dynamicSQL *string,
) {
	s := h.session

	if s.connection == nil {
		return // pre-handshake or pre-connection-record; nothing to log against
	}

	// Last gate before the store: never persist an "error" that is not readable
	// text. See shared.SanitizeQueryError.
	queryError = shared.SanitizeQueryError(s.ctx, s.logger, queryError)

	total := s.cumulativeClientBytes()
	bytesTransferred := total - s.lastBytesSnapshot
	s.lastBytesSnapshot = total

	durationMs := float64(time.Since(start).Microseconds()) / 1000.0

	record := &store.Query{
		ConnectionID:     s.connection.UID,
		SQLText:          sql,
		Parameters:       params,
		ExecutedAt:       start,
		DurationMs:       &durationMs,
		RowsAffected:     rowsAffected,
		Error:            queryError,
		ResultsTruncated: resultsTruncated,
		DynamicSQL:       dynamicSQL,
	}

	// Held statements already have a row; everything else is inserted here.
	// When there are rows to store, the record goes in without its completion
	// fields and is completed after the rows land — a query must never read as
	// finished while its rows are still arriving.
	hasRows := len(capturedRows) > 0

	go safe.RunGuarded(s.ctx, s.logger, goroutineNameQueryRecord, func() {
		sink := s.server.rowWriter.NewSink()
		held := queryUID != uuid.Nil

		// The sink is created here and never escapes, but a panic between
		// Resolve and Flush would strand the rows already queued against it.
		// Fail is a no-op once Resolve has run, so this only bites on the
		// panic path.
		defer sink.Fail()

		if !held {
			insert := record

			if hasRows {
				bare := *record
				bare.DurationMs = nil
				bare.RowsAffected = nil
				bare.Error = nil
				bare.ResultsTruncated = false
				insert = &bare
			}

			created, err := s.server.store.CreateQuery(s.ctx, insert)
			if err != nil {
				s.logger.ErrorContext(s.ctx, "create query log failed", slog.Any("error", err))
				sink.Fail()

				return
			}

			queryUID = created.UID
		}

		sink.Resolve(queryUID)

		// Blocking hand-off: the rows are already resident, so queueing them
		// costs no extra memory and dropping them would lose a capture that
		// used to be stored whole.
		sink.AddAll(s.ctx, capturedRows)
		sink.Flush(s.ctx)

		record.ResultsDropped = sink.Dropped()

		// A held row always needs its completion write. A row inserted here
		// needs one only when it went in bare (rows to store) or when the
		// writer turned out to have dropped some.
		if held || hasRows || record.ResultsDropped {
			if err := s.server.store.UpdateQueryCompletion(
				s.ctx, queryUID, &durationMs, rowsAffected, queryError, resultsTruncated, record.ResultsDropped,
			); err != nil {
				s.logger.ErrorContext(s.ctx, "complete query log failed", slog.Any("error", err))
			}
		}

		s.stream.Query(queryUID, record)

		if bytesTransferred > 0 {
			if err := s.server.store.IncrementConnectionStats(s.ctx, s.connection.UID, bytesTransferred); err != nil {
				s.logger.DebugContext(s.ctx, "increment connection stats failed", slog.Any("error", err))
			}
		}
	})

	// In-session quota counters so the next checkQuotas() reflects this query.
	if s.grant != nil {
		s.grant.QueryCount++
		s.usage.AddQueries(1)
		s.grant.BytesTransferred += bytesTransferred
	}
}

// ptrErrString returns a *string pointing to err.Error(). Convenience for
// inline pointer-to-error-string in record calls.
func ptrErrString(err error) *string {
	if err == nil {
		return nil
	}

	s := err.Error()

	return &s
}

// commandName maps a MySQL command byte to its symbolic name for logging.
// Only includes commands we explicitly track or refuse; unknown commands
// fall through to a hex repr.
func commandName(cmd byte) string {
	switch cmd {
	case gomysql.COM_BINLOG_DUMP:
		return "COM_BINLOG_DUMP"
	case gomysql.COM_BINLOG_DUMP_GTID:
		return "COM_BINLOG_DUMP_GTID"
	case gomysql.COM_REGISTER_SLAVE:
		return "COM_REGISTER_SLAVE"
	case gomysql.COM_TABLE_DUMP:
		return "COM_TABLE_DUMP"
	case gomysql.COM_SHUTDOWN:
		return "COM_SHUTDOWN"
	case gomysql.COM_PROCESS_KILL:
		return "COM_PROCESS_KILL"
	case gomysql.COM_DEBUG:
		return "COM_DEBUG"
	case gomysql.COM_RESET_CONNECTION:
		return "COM_RESET_CONNECTION"
	default:
		return fmt.Sprintf("0x%02x", cmd)
	}
}

// upstreamStmt unboxes the *client.Stmt that HandleStmtPrepare stashed.
func upstreamStmt(ctx any) (preparedUpstream, bool) {
	stmt, ok := ctx.(preparedUpstream)

	return stmt, ok
}

// statementTimeoutSetPatterns detect a client trying to change the
// per-statement limit dbbat pinned on the session, on either dialect.
//
// Every SET is refused rather than only the widening ones: parsing the value
// would mean re-implementing two different unit grammars (milliseconds on
// MySQL, fractional seconds on MariaDB, plus the DEFAULT keyword) to answer a
// question that changes nothing — the watchdog enforces the ceiling either way,
// and a client wanting a shorter limit can KILL its own query.
var statementTimeoutSetPatterns = []*regexp.Regexp{
	// SET [SESSION|GLOBAL|PERSIST|PERSIST_ONLY|@@...] max_execution_time = ...
	regexp.MustCompile(`(?i)\bSET\s+(?:SESSION\s+|GLOBAL\s+|PERSIST\s+|PERSIST_ONLY\s+|LOCAL\s+)?` +
		`(?:@@(?:session|global|local)\.)?max_execution_time\s*=`),
	// The MariaDB spelling.
	regexp.MustCompile(`(?i)\bSET\s+(?:SESSION\s+|GLOBAL\s+|PERSIST\s+|PERSIST_ONLY\s+|LOCAL\s+)?` +
		`(?:@@(?:session|global|local)\.)?max_statement_time\s*=`),
}

// maxExecutionTimeHint matches MySQL's `/*+ MAX_EXECUTION_TIME(n) */` optimizer
// hint, capturing n (milliseconds).
//
// The hint is checked rather than refused outright because a *smaller* value is
// a client narrowing its own limit, which is exactly the behavior the limit is
// trying to encourage. Only a value above the grant's limit is a bypass.
var maxExecutionTimeHint = regexp.MustCompile(`(?i)/\*\+[^*]*\bMAX_EXECUTION_TIME\s*\(\s*(\d+)\s*\)`)

// checkStatementTimeoutBypass refuses a statement that would unset or raise the
// session's per-statement limit.
//
// A no-op when no limit is pinned: with nothing to bypass, `SET
// max_execution_time` is an ordinary client setting and refusing it would break
// sessions the feature does not even apply to.
func (h *handler) checkStatementTimeoutBypass(sql string) error {
	limit := h.session.statementLimit
	if limit <= 0 {
		return nil
	}

	// Comment-normalized like every other check on this path: MySQL ignores
	// `/* … */` wherever whitespace is allowed, so `SET/**/max_execution_time=0`
	// reaches the server as a plain SET.
	if shared.MatchesAnyNormalizedSQL(sql, shared.SyntaxMySQL, statementTimeoutSetPatterns) {
		return fmt.Errorf("%w (limit %s)", ErrStatementTimeoutManaged, limit)
	}

	// The hint is deliberately matched on the *raw* SQL: normalization strips
	// comments, and the hint lives inside one.
	if m := maxExecutionTimeHint.FindStringSubmatch(sql); m != nil {
		ms, err := strconv.ParseInt(m[1], 10, 64)

		// An unparseable or zero value is the unbounded case (MySQL reads 0 as
		// "no limit"), so it is refused like an over-limit one.
		if err != nil || ms == 0 || time.Duration(ms)*time.Millisecond > limit {
			return fmt.Errorf("%w (limit %s)", ErrStatementTimeoutManaged, limit)
		}
	}

	return nil
}
