package postgresql

import (
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"log/slog"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgproto3"

	"github.com/fclairamb/dbbat/internal/proxy/shared"
	"github.com/fclairamb/dbbat/internal/safe"
	"github.com/fclairamb/dbbat/internal/store"
)

// readOnlyBypassPatterns detect a statement that would take a read-only
// session out of read-only mode, or out of the role it logged in as.
//
// They protect the pin, not the data: what actually refuses a write on a
// read_only session is `default_transaction_read_only = on`, set by
// upstreamSetupStatements before the client is told it is connected, and the
// write-keyword check in validateStatement is only defense in depth. So every
// statement that changes what a *transaction* starts as is a bypass, whichever
// of PostgreSQL's spellings it uses.
var readOnlyBypassPatterns = []*regexp.Regexp{
	// RESET [SESSION|LOCAL] [default_]transaction_read_only. Quoted names are
	// matched too: a GUC name is an identifier, and `"transaction_read_only"`
	// is the same setting.
	regexp.MustCompile(`(?i)\bRESET\s+(?:SESSION\s+|LOCAL\s+)?"?(?:default_)?transaction_read_only\b`),

	// READ WRITE, wherever it appears: `BEGIN [TRANSACTION|WORK] READ WRITE`,
	// `START TRANSACTION … READ WRITE`, `SET TRANSACTION READ WRITE` and
	// `SET SESSION CHARACTERISTICS AS TRANSACTION READ WRITE`. The pin only sets
	// the *default*; each of these overrides it for the transaction or for the
	// session. Unanchored, so a string literal spelling the two words is refused
	// too — fail closed, and READ ONLY stays allowed.
	regexp.MustCompile(`(?i)\bREAD\s+WRITE\b`),

	// RESET ALL and DISCARD ALL put every setting back to its connection-time
	// value — the pin included, since dbbat issues it after the startup packet.
	regexp.MustCompile(`(?i)\bRESET\s+ALL\b`),
	regexp.MustCompile(`(?i)\bDISCARD\s+ALL\b`),

	// SET [SESSION|LOCAL] [SESSION] AUTHORIZATION (privilege escalation)
	regexp.MustCompile(`(?i)\bSET\s+(?:SESSION\s+|LOCAL\s+)?(?:SESSION\s+)?AUTHORIZATION\b`),

	// SET [SESSION|LOCAL] ROLE (privilege escalation)
	regexp.MustCompile(`(?i)\bSET\s+(?:SESSION\s+|LOCAL\s+)?ROLE\b`),
}

// readOnlySettingPattern finds every SET of one of the two settings the pin
// lives in, and readOnlySettingKeptPattern the SETs among them that keep it on.
// A SET is a bypass unless it is one of the second kind: PostgreSQL's boolean
// grammar takes `off`, `false`, `no`, `0`, any unique prefix of those (`of`,
// `f`, `n`), the same quoted, and `DEFAULT` (which restores the pre-pin value),
// so enumerating the values that turn it off is how the original list missed
// half of them. The values that keep it on are short.
var (
	readOnlySettingPattern = regexp.MustCompile(
		`(?i)\bSET\s+(?:SESSION\s+|LOCAL\s+)?"?(?:default_)?transaction_read_only\b`)
	readOnlySettingKeptPattern = regexp.MustCompile(
		`(?i)\bSET\s+(?:SESSION\s+|LOCAL\s+)?"?(?:default_)?transaction_read_only"?\s*(?:=|\bTO\b)\s*` +
			`(?:on|true|yes|1|'(?:on|true|yes|1)')\s*(?:;|$)`)
)

// readOnlySetConfigNames are the settings set_config must not reach on a
// read-only session: the two the pin lives in, and the two SET ROLE / SET
// SESSION AUTHORIZATION change. See shared.PostgresSetConfigReaches.
var readOnlySetConfigNames = []string{
	"default_transaction_read_only", "transaction_read_only", "role", "session_authorization",
}

// readOnlyProcedurePattern finds a statement that runs code dbbat cannot see:
// a `DO` block, or a `CALL`. Both are refused on a read-only session — a DO
// block can build a statement at run time (`EXECUTE format(…)`), and a
// procedure may COMMIT and start a fresh transaction after changing the session
// default, which no reading of the text can rule out. Anchored at the start of
// a statement, including the second statement of a simple-query batch.
// block_ddl refuses the same two, since either body can run DDL.
var readOnlyProcedurePattern = regexp.MustCompile(`(?i)(?:^|;)\s*(?:DO|CALL)\b`)

// statementTimeoutBypassPatterns detect a client trying to unset or widen the
// statement_timeout dbbat pinned on the session.
//
// Every SET is refused, not just the ones that widen it: parsing the value
// would mean re-implementing PostgreSQL's unit grammar ("500", "500ms", "5s",
// "1min", "DEFAULT") to answer a question that does not need answering — a
// client that wants a *shorter* limit can cancel its own query, and the
// watchdog is what actually enforces the ceiling either way.
//
// SHOW statement_timeout is deliberately absent: reading the value is how a
// client discovers the limit it is under, which is the opposite of a bypass.
var statementTimeoutBypassPatterns = []*regexp.Regexp{
	// SET [SESSION|LOCAL] statement_timeout (=|TO) <anything>, DEFAULT included
	regexp.MustCompile(`(?i)\bSET\s+(?:SESSION\s+|LOCAL\s+)?statement_timeout\s*(?:=|TO)\s*\S`),

	// RESET [SESSION] statement_timeout
	regexp.MustCompile(`(?i)\bRESET\s+(?:SESSION\s+)?statement_timeout\b`),

	// RESET ALL — resets statement_timeout along with everything else, so it
	// is the same bypass by another name.
	regexp.MustCompile(`(?i)\bRESET\s+ALL\b`),

	// SET SESSION CHARACTERISTICS ... cannot touch statement_timeout, but
	// `SET SESSION AUTHORIZATION` / `SET ROLE` can re-enter with different
	// defaults; those are already refused by readOnlyBypassPatterns for a
	// read-only grant, and harmless otherwise (the SET above still applies to
	// the session, not to the role).
}

// validateStatement runs the deterministic, grant-derived controls one
// statement has to clear before a single byte of it reaches upstream.
//
// It is shared by the simple-query path (handleQuery) and the extended-query
// one (handleParse) so the two can never drift: a control that only one of them
// enforced would be a control a client could pick its way around by choosing a
// protocol.
func (s *Session) validateStatement(sqlText string) error {
	// Always block password changes regardless of controls
	if isPasswordChangeQuery(sqlText) {
		return ErrPasswordChangeNotAllowed
	}

	if err := s.checkReadable(sqlText); err != nil {
		return err
	}

	// Control: read_only bypass prevention
	if s.grant.IsReadOnly() && isReadOnlyBypassAttempt(sqlText) {
		return ErrReadOnlyBypassAttempt
	}

	// Control: read_only, code dbbat cannot see
	if s.grant.IsReadOnly() && shared.MatchesNormalizedSQL(sqlText, shared.SyntaxPostgres, readOnlyProcedurePattern) {
		return shared.ErrReadOnlyProcedureCall
	}

	// Control: read_only write prevention (defense-in-depth)
	if s.grant.IsReadOnly() && isWriteQuery(sqlText) {
		return ErrWriteNotPermitted
	}

	// Control: read_only, every statement of a batch (not just the first), and
	// no transaction boundary inside it. See validateReadOnlyBatch.
	if s.grant.IsReadOnly() {
		if err := validateReadOnlyBatch(sqlText); err != nil {
			return err
		}
	}

	// Control: block_ddl (only check if not already read_only, since read_only blocks DDL at PG level)
	if !s.grant.IsReadOnly() && s.grant.ShouldBlockDDL() && anyStatement(sqlText, isDDLQuery) {
		return ErrDDLNotPermitted
	}

	// Control: block_ddl, code dbbat cannot see. A DO block or a CALL carries
	// no DDL keyword up front, yet its body can run any DDL (directly or via
	// EXECUTE). Same fail-closed rule as the other dialects
	// (shared.RefusesOpaqueDynamicSQL).
	if s.grant.ShouldBlockDDL() && shared.MatchesNormalizedSQL(sqlText, shared.SyntaxPostgres, readOnlyProcedurePattern) {
		return ErrDDLProcedureCall
	}

	// Control: block_copy
	if s.grant.ShouldBlockCopy() && anyStatement(sqlText, isCopyQuery) {
		return ErrCopyNotPermitted
	}

	// Limit: the pinned statement_timeout. Only when one is actually pinned —
	// with no limit there is nothing to bypass and `SET statement_timeout` is
	// an ordinary client setting.
	if s.statementLimit > 0 && isStatementTimeoutBypassAttempt(sqlText) {
		return fmt.Errorf("%w (limit %s)", ErrStatementTimeoutManaged, s.statementLimit)
	}

	return nil
}

// checkReadable fails closed on text the PostgreSQL lexer cannot read with one
// meaning: an unterminated dollar quote or nested comment, or a plain literal
// whose end depends on standard_conforming_strings. Every check validateStatement
// runs matches text, and the raw text is what a comment-based evasion relies on.
//
// Only when something on this session matches statement text — a statement
// control, a pinned statement_timeout, an approval pattern. A session with
// nothing to match forwards the statement (it is logged as sent).
func (s *Session) checkReadable(sqlText string) error {
	if !s.grant.IsReadOnly() && !s.grant.ShouldBlockDDL() && !s.grant.ShouldBlockCopy() &&
		s.statementLimit <= 0 && !s.approvalGate.Active() {
		return nil
	}

	return shared.CheckSQLReadable(sqlText, shared.SyntaxPostgres)
}

// anyStatement reports whether pred holds for the text or for any statement of
// a simple-query batch. PostgreSQL runs every statement of a Query message, and
// the prefix classifiers only read the first keyword.
func anyStatement(sqlText string, pred func(string) bool) bool {
	if pred(sqlText) {
		return true
	}

	parts := shared.SplitPostgresStatements(sqlText)
	if len(parts) < 2 {
		return false
	}

	for _, part := range parts {
		if pred(part) {
			return true
		}
	}

	return false
}

// validateReadOnlyBatch checks every statement of a simple-query string on a
// read-only session. The write classifier only reads the first keyword, so each
// part is classified on its own, and a COMMIT/END/ROLLBACK followed by another
// statement is refused: the text scans cannot see a function that turns the
// session default off, and the tripwire only fires once the batch is over, so
// the statement after the boundary would run in a transaction the pin no longer
// covers. Without a boundary inside the batch the changed default reaches none
// of its statements.
func validateReadOnlyBatch(sqlText string) error {
	parts := shared.SplitPostgresStatements(sqlText)
	if len(parts) < 2 {
		return nil
	}

	for i, part := range parts {
		if isWriteQuery(part) {
			return ErrWriteNotPermitted
		}

		if i < len(parts)-1 && shared.IsPostgresTxEnd(part) {
			return ErrReadOnlyTxEndInBatch
		}
	}

	return nil
}

// handleQuery intercepts and logs queries - returns nil if query was handled.
func (s *Session) handleQuery(query *pgproto3.Query) error {
	sqlText := query.String

	if err := s.book(func() error {
		// Check quotas before executing query
		if err := s.checkQuotas(); err != nil {
			return s.refuse(sqlText, nil, err)
		}

		if err := s.validateStatement(sqlText); err != nil {
			return s.refuse(sqlText, nil, err)
		}

		return nil
	}); err != nil {
		return err
	}

	// Approval hold — last, after every cheap deterministic deny, and before
	// a single byte reaches upstream. Blocks until a human decides. Outside
	// bookMu on purpose: the upstream reader takes that lock for every message
	// it relays, and a hold has no timeout.
	approvalUID, err := s.holdIfNeeded(sqlText, nil)
	if err != nil {
		return err
	}

	// Start tracking query for logging. startTime is stamped here, *after* the
	// hold resolved, which is what keeps time parked on a human out of the
	// statement's own clock.
	//
	// sqlText — the *client's* text — is what is recorded, here and everywhere
	// else. The tag below is applied to the outgoing message only.
	if err := s.book(func() error {
		s.stageSimpleQuery(&pendingQuery{
			sql:         sqlText,
			startTime:   time.Now(),
			approvalUID: approvalUID,
			// The RFQ answering this Query is the syncEpoch+1-th one — the
			// reconcile in the upstream leg keys on it.
			syncEpoch: s.clientSyncEpoch,
		})

		// One charge per forwarded statement, pipelined or not.
		s.chargeQueryQuota()

		s.refreshStatementClock()

		return nil
	}); err != nil {
		return err
	}

	// Last thing before proxyClientToUpstream forwards this message: every
	// control above ran on the client's text, and the pendingQuery that feeds
	// the queries table and the audit chain holds the client's text. Only the
	// bytes on the wire change. Inert unless DBB_QUERY_TAGGING is on.
	query.String = s.queryTag.Apply(query.String)

	return nil
}

// handleParse handles Parse messages (prepared statement creation) for Extended Query Protocol.
func (s *Session) handleParse(msg *pgproto3.Parse) error {
	sqlText := msg.Query

	// Same controls as the simple-query path, at Parse time (defense in depth:
	// the statement is refused before it is even prepared upstream).
	if err := s.validateStatement(sqlText); err != nil {
		// refuse counts the attempt against the in-session quota, so it is
		// booked like every other writer of those counters.
		return s.book(func() error { return s.refuse(sqlText, nil, err) })
	}

	// Store the prepared statement with type OIDs — under the *client's* text,
	// which is what every later Execute records and what the approval hold at
	// Execute time matches against. The OID slice is copied because pgproto3
	// reuses message buffers across Receive calls.
	s.extendedState.mu.Lock()
	delete(s.extendedState.stmtColumns, msg.Name) // re-Parse: the old description is void
	s.extendedState.preparedStatements[msg.Name] = &preparedStatement{
		sql:      sqlText,
		typeOIDs: slices.Clone(msg.ParameterOIDs),
	}
	s.extendedState.mu.Unlock()

	// Tagged once, here, on the Parse that goes upstream. A prepared statement
	// is parsed once and executed many times, and the text upstream keeps is
	// this one — so every later Bind/Execute inherits the tag for free, and
	// Execute (which carries no text at all) needs no tagging of its own.
	msg.Query = s.queryTag.Apply(msg.Query)

	return nil
}

// handleDescribe handles Describe messages for Extended Query Protocol.
//
// A Describe('S', name) is answered by the server with a ParameterDescription
// carrying the resolved parameter OIDs. Portal describes ('P') never produce
// one, so only statement describes are queued.
func (s *Session) handleDescribe(msg *pgproto3.Describe) {
	_ = s.book(func() error {
		s.extendedState.mu.Lock()
		defer s.extendedState.mu.Unlock()

		if msg.ObjectType == 'S' {
			s.extendedState.pendingDescribes = append(s.extendedState.pendingDescribes, msg.Name)
		}

		// Both kinds are answered by a RowDescription or NoData: queue the
		// target so the upstream leg knows what the answer describes.
		s.extendedState.describeQueue = append(s.extendedState.describeQueue, describeTarget{
			portal: msg.ObjectType == 'P',
			name:   msg.Name,
			epoch:  s.clientSyncEpoch,
		})

		return nil
	})
}

// handleParameterDescription records the server-resolved parameter OIDs on the
// statement named by the oldest outstanding Describe. This is what lets the
// proxy decode binary bind values for clients — pgx among them — that send
// Parse with an empty ParameterOIDs list and let the server infer the types.
func (s *Session) handleParameterDescription(msg *pgproto3.ParameterDescription) {
	s.extendedState.mu.Lock()
	defer s.extendedState.mu.Unlock()

	if len(s.extendedState.pendingDescribes) == 0 {
		return
	}

	name := s.extendedState.pendingDescribes[0]
	s.extendedState.pendingDescribes = s.extendedState.pendingDescribes[1:]

	stmt := s.extendedState.preparedStatements[name]
	if stmt == nil {
		return
	}

	// Copy: pgproto3 reuses message buffers across Receive calls.
	stmt.resolvedOIDs = slices.Clone(msg.ParameterOIDs)
}

// handleBind handles Bind messages (portal creation) for Extended Query Protocol.
func (s *Session) handleBind(msg *pgproto3.Bind) {
	s.extendedState.mu.Lock()
	stmt := s.extendedState.preparedStatements[msg.PreparedStatement]

	// Prefer the client-declared types; fall back to the ones the server
	// resolved via ParameterDescription when the client declared none.
	var typeOIDs []uint32

	if stmt != nil {
		typeOIDs = stmt.typeOIDs
		if len(typeOIDs) == 0 {
			typeOIDs = stmt.resolvedOIDs
		}
	}
	s.extendedState.mu.Unlock()

	// Build parameters structure
	var params *store.QueryParameters
	if len(msg.Parameters) > 0 {
		params = &store.QueryParameters{
			Values:      make([]string, len(msg.Parameters)),
			Raw:         make([]string, len(msg.Parameters)),
			FormatCodes: make([]int16, len(msg.Parameters)),
			TypeOIDs:    typeOIDs,
		}

		for i, param := range msg.Parameters {
			// Determine format code (see PostgreSQL protocol spec)
			formatCode := int16(0)
			if len(msg.ParameterFormatCodes) == 1 {
				formatCode = msg.ParameterFormatCodes[0] // All params same format
			} else if i < len(msg.ParameterFormatCodes) {
				formatCode = msg.ParameterFormatCodes[i]
			}

			params.FormatCodes[i] = formatCode
			params.Raw[i] = base64.StdEncoding.EncodeToString(param)

			if formatCode == 0 {
				// Text format - value is directly usable
				params.Values[i] = string(param)
			} else {
				// Binary format - decode based on type OID
				params.Values[i] = decodeBinaryParameter(param, getTypeOID(typeOIDs, i))
			}
		}
	}

	// A rebound portal may return other columns: forget the old description.
	s.extendedState.mu.Lock()
	delete(s.extendedState.portalColumns, msg.DestinationPortal)
	s.extendedState.mu.Unlock()

	// Snapshot the statement: the portal runs what it was bound to, whatever
	// the name means by the time the Execute arrives.
	portal := &portalState{
		stmtName:      msg.PreparedStatement,
		stmt:          stmt,
		stmtUnknown:   stmt == nil,
		parameters:    params,
		resultFormats: slices.Clone(msg.ResultFormatCodes),
	}
	if stmt != nil {
		portal.sql = stmt.sql
	}

	s.extendedState.portals[msg.DestinationPortal] = portal
}

// handleExecute handles Execute messages (query execution) for Extended Query Protocol.
func (s *Session) handleExecute(msg *pgproto3.Execute) error {
	// Read the statement the portal was bound to (snapshotted at Bind), so a
	// refusal below is recorded against the SQL the client actually tried to
	// run, rather than an empty row.
	portal := s.extendedState.portals[msg.Portal]

	var (
		sqlText string
		params  *store.QueryParameters
		unknown bool
	)

	if portal != nil {
		params = portal.parameters
		sqlText = portal.sql

		if portal.stmtUnknown {
			unknown = true
			sqlText = unknownStatementText(portal.stmtName)

			s.logger.WarnContext(s.ctx, "execute for unknown statement", slog.String("portal", msg.Portal), slog.String("stmt", portal.stmtName))
		}
	}

	// Check quotas before executing
	if err := s.book(func() error {
		// Fail closed: a statement dbbat cannot name cannot be checked against
		// the grant's controls nor matched by an approval pattern.
		if unknown && s.hasStatementControls() {
			return s.refuse(sqlText, params, ErrUnknownPreparedStatement)
		}

		if err := s.checkQuotas(); err != nil {
			return s.refuse(sqlText, params, err)
		}

		// Read-only: nothing may run after a transaction-ending Execute before
		// the next Sync — the extended-protocol twin of validateReadOnlyBatch.
		if s.grant.IsReadOnly() {
			if s.extendedState.txEnded {
				return s.refuse(sqlText, params, ErrReadOnlyTxEndInBatch)
			}

			if shared.IsPostgresTxEnd(sqlText) {
				s.extendedState.txEnded = true
			}
		}

		return nil
	}); err != nil {
		return err
	}

	if portal == nil {
		s.logger.WarnContext(s.ctx, "execute for unknown portal", slog.String("portal", msg.Portal))
		return nil
	}

	// Approval hold at Execute, deliberately not at Parse: at Parse time the
	// bind parameters are not yet known, and the SQL that ultimately runs is
	// the portal's. Outside bookMu — see handleQuery.
	approvalUID, err := s.holdIfNeeded(sqlText, portal.parameters)
	if err != nil {
		return err
	}

	// Queue the query for logging (will be popped on CommandComplete, by the
	// upstream leg — hence the lock).
	query := &pendingQuery{
		sql:         sqlText,
		startTime:   time.Now(),
		parameters:  portal.parameters,
		approvalUID: approvalUID,

		resultFormats: portal.resultFormats,
		stmtName:      portal.stmtName,
		portalName:    msg.Portal,
	}

	// Seed the column metadata from what a Describe of the portal, or of its
	// statement, already told us: the upstream sends no RowDescription for
	// this Execute when the client described earlier (pgx's prepared-statement
	// cache) or when a portal is paged.
	s.extendedState.mu.Lock()
	if meta := s.extendedState.portalColumns[msg.Portal]; meta != nil {
		query.columnNames, query.columnOIDs = meta.names, meta.oids
	} else if meta := s.extendedState.stmtColumns[portal.stmtName]; meta != nil &&
		portal.stmt != nil && s.extendedState.preparedStatements[portal.stmtName] == portal.stmt {
		// Only while the name still means the statement the portal was bound
		// to: a re-Parse or a Close since the Bind voids that description.
		query.columnNames, query.columnOIDs = meta.names, meta.oids
	}
	s.extendedState.mu.Unlock()

	return s.book(func() error {
		// The RFQ answering this batch's Sync is the syncEpoch+1-th one — the
		// reconcile in the upstream leg keys on it.
		query.syncEpoch = s.clientSyncEpoch

		s.extendedState.pendingQueries = append(s.extendedState.pendingQueries, query)

		s.chargeQueryQuota()

		s.refreshStatementClock()

		return nil
	})
}

// unknownStatementText is what an Execute of a portal bound from a statement
// dbbat never saw is recorded as: a visible marker rather than an empty row.
func unknownStatementText(stmtName string) string {
	return fmt.Sprintf("-- unknown prepared statement %q", stmtName)
}

// hasStatementControls reports whether the session's grant checks statement
// text at all: a statement control (read_only, block_ddl, block_copy) or an
// active approval pattern. Under such a grant, a statement dbbat cannot name is
// refused rather than forwarded.
func (s *Session) hasStatementControls() bool {
	if s.approvalGate.Active() {
		return true
	}

	return s.grant != nil && (s.grant.IsReadOnly() || s.grant.ShouldBlockDDL() || s.grant.ShouldBlockCopy())
}

// handleClose handles Close messages (cleanup) for Extended Query Protocol.
func (s *Session) handleClose(msg *pgproto3.Close) {
	switch msg.ObjectType {
	case 'S': // Statement
		s.extendedState.mu.Lock()
		delete(s.extendedState.preparedStatements, msg.Name)
		delete(s.extendedState.stmtColumns, msg.Name)
		s.extendedState.mu.Unlock()
	case 'P': // Portal
		delete(s.extendedState.portals, msg.Name)
		s.extendedState.mu.Lock()
		delete(s.extendedState.portalColumns, msg.Name)
		s.extendedState.mu.Unlock()
	}
}

// isWriteQuery checks if a query is a write operation.
func isWriteQuery(sql string) bool {
	return shared.IsWriteQuery(sql, shared.SyntaxPostgres)
}

// isDDLQuery checks if a query is a DDL operation.
func isDDLQuery(sql string) bool {
	return shared.IsDDLQuery(sql, shared.SyntaxPostgres)
}

// isCopyQuery checks if a query is a COPY operation.
//
// Comment-normalized, like everything else validateStatement runs: PostgreSQL
// ignores `/* … */` wherever whitespace is allowed, so `/*x*/COPY t TO STDOUT`
// is a COPY to the server and has to be one here too.
func isCopyQuery(sql string) bool {
	return shared.MatchesNormalizedSQL(strings.TrimSpace(sql), shared.SyntaxPostgres, copyQueryPattern)
}

// copyQueryPattern matches COPY as a whole leading keyword: PostgreSQL accepts
// any whitespace (tab, newline), a parenthesis or the end of the text after it,
// not only a space. `copy_log` and `copy_count` are not COPY.
var copyQueryPattern = regexp.MustCompile(`(?i)^\s*COPY\b`)

// isReadOnlyBypassAttempt checks if a query attempts to disable read-only mode.
//
// Every pattern in the list spans two or more keywords, so an inline comment
// between them (`SET/**/ROLE postgres`) walked through it while the server read
// the statement unchanged — the same hole shared.ValidateQuery closes, in a
// check that sits one line away from it.
func isReadOnlyBypassAttempt(sql string) bool {
	if shared.MatchesAnyNormalizedSQL(sql, shared.SyntaxPostgres, readOnlyBypassPatterns) {
		return true
	}

	if shared.CountNormalizedSQLMatches(sql, shared.SyntaxPostgres, readOnlySettingPattern) >
		shared.CountNormalizedSQLMatches(sql, shared.SyntaxPostgres, readOnlySettingKeptPattern) {
		return true
	}

	return shared.PostgresSetConfigReaches(sql, readOnlySetConfigNames...)
}

// isStatementTimeoutBypassAttempt checks whether a statement would unset or
// change the session's pinned statement_timeout.
//
// Comment-normalized like every other check here: `SET/**/statement_timeout=0`
// reaches the server as a plain SET, so it has to reach this matcher as one.
func isStatementTimeoutBypassAttempt(sql string) bool {
	return shared.MatchesAnyNormalizedSQL(sql, shared.SyntaxPostgres, statementTimeoutBypassPatterns) ||
		shared.PostgresSetConfigReaches(sql, "statement_timeout")
}

// isPasswordChangeQuery checks if a query attempts to modify user/role passwords.
func isPasswordChangeQuery(sql string) bool {
	return shared.IsPasswordChangeQuery(sql, shared.SyntaxPostgres)
}

// parseRowsAffected extracts the row count from a CommandComplete message tag.
// CommandTag format: "COMMAND [count]"
// Examples: "UPDATE 5", "DELETE 10", "INSERT 0 1", "SELECT 100".
func parseRowsAffected(commandTag string) *int64 {
	parts := strings.Fields(commandTag)
	if len(parts) >= 2 {
		// Try last part first (handles "INSERT 0 1" format)
		if n, err := strconv.ParseInt(parts[len(parts)-1], 10, 64); err == nil {
			return &n
		}
	}

	return nil
}

// refuse records a statement dbbat declined to forward and hands the refusal
// back unchanged, so a caller reads as `return s.refuse(sql, params, err)`.
func (s *Session) refuse(sqlText string, params *store.QueryParameters, refusal error) error {
	s.recordBlockedQuery(sqlText, params, refusal)

	return refusal
}

// recordBlockedQuery persists a queries row for a statement that was refused
// before it ever reached upstream — a read_only write, a block_ddl DDL, a
// block_copy COPY, a read-only bypass attempt, a password change, or an
// exhausted quota.
//
// A refused statement is the single most interesting thing an access-control
// proxy can record, and it used to leave nothing behind on PostgreSQL but an
// slog WARN. MySQL/MariaDB, MongoDB and SQL Server have always recorded one;
// this is the same row, with the same error-string shape, so the UI badge and
// any log-based alerting treat all five protocols identically.
//
// duration_ms and rows_affected are both 0: the statement never ran. Bytes are
// attributed to the *next* query rather than to this row — lastBytesSnapshot
// belongs to the upstream→client goroutine and a refusal happens on the
// client→upstream one, so the counter is deliberately left alone.
//
// Callers hold bookMu (it bumps the in-session query counter).
func (s *Session) recordBlockedQuery(sqlText string, params *store.QueryParameters, refusal error) {
	if refusal == nil {
		return
	}

	s.logger.WarnContext(s.ctx, "statement blocked by access control",
		slog.String("sql", sqlText),
		slog.Any("error", refusal),
	)

	errText := refusal.Error()
	duration := float64(0)
	rowsAffected := int64(0)

	query := &store.Query{
		ConnectionID: s.connectionUID,
		SQLText:      sqlText,
		Parameters:   params,
		ExecutedAt:   time.Now(),
		DurationMs:   &duration,
		RowsAffected: &rowsAffected,
		// Last gate before the store: never persist an "error" that is not
		// readable text. See shared.SanitizeQueryError.
		Error: shared.SanitizeQueryError(s.ctx, s.logger, &errText),
	}

	// No capture sink and no COPY rows — there is no result to capture.
	s.persistQueryAsync(query, nil, false, nil, 0)

	// The attempt counts against the in-session query quota, exactly as it
	// does on the three protocols that already recorded refusals.
	if s.grant != nil {
		s.grant.QueryCount++
		s.usage.AddQueries(1)
	}
}

// logQuery persists the query record to the store.
//
// Callers hold bookMu: it reads the in-flight query and advances the grant's
// in-session counters, both of which the client leg also touches.
func (s *Session) logQuery(rowsAffected *int64, queryError *string, bytesTransferred int64) {
	if s.currentQuery == nil {
		return
	}

	// Last gate before the store: never persist an "error" that is not readable
	// text. See shared.SanitizeQueryError.
	queryError = shared.SanitizeQueryError(s.ctx, s.logger, queryError)

	duration := float64(time.Since(s.currentQuery.startTime).Milliseconds())

	query := &store.Query{
		UID:          s.currentQuery.approvalUID,
		ConnectionID: s.connectionUID,
		SQLText:      s.currentQuery.sql,
		Parameters:   s.currentQuery.parameters,
		ExecutedAt:   s.currentQuery.startTime,
		DurationMs:   &duration,
		RowsAffected: rowsAffected,
		Error:        queryError,
	}

	// Set COPY metadata if this was a COPY operation
	if s.copyState != nil {
		query.CopyDirection = &s.copyState.direction
		format := copyFormatToString(s.copyState.format)
		query.CopyFormat = &format
	}

	// recordPending: result capture opened a sink, which means it also started
	// inserting the parent queries row. The completion path waits for that uid
	// instead of inserting a second row — but only when capture is what opened
	// the sink, never for a COPY sink opened just below.
	recordPending := s.currentQuery.rowSink != nil

	// COPY rows are the one capture that is still built at query end: the
	// chunks only become rows once the stream is complete. Regular result rows
	// have been streaming to the row writer all along.
	//
	// A COPY never emits a DataRow, so captureDataRow never ran and the query
	// has no sink yet — one has to be opened here or the rows would have
	// nowhere to go.

	var copyRows []store.QueryRow
	if s.copyState != nil && len(s.copyState.dataChunks) > 0 {
		copyRows = s.parseCopyDataToRows()

		if len(copyRows) > 0 && s.currentQuery.rowSink == nil {
			s.currentQuery.rowSink = s.rowWriter.NewSink()
		}
	}

	// Record whether capture stopped on a storage limit. Read after the rows
	// are built because parseCopyDataToRows can itself hit the row limit.
	query.ResultsTruncated = s.currentQuery.truncated
	if s.copyState != nil && s.copyState.truncated {
		query.ResultsTruncated = true
	}

	// Persist asynchronously so the proxy isn't blocked on the store write.
	s.persistQueryAsync(query, s.currentQuery.rowSink, recordPending, copyRows, bytesTransferred)

	// Update local grant state for in-session quota checks. The query itself
	// was already charged when it was admitted (chargeQueryQuota); bytes are
	// only known now.
	s.grant.BytesTransferred += bytesTransferred
}

// chargeQueryQuota counts an admitted statement against the in-session query
// quota, at the moment it is queued for upstream rather than when it
// completes. Charging on completion let a client pipeline any number of
// Executes before one Sync: each passed checkQuotas against the same stale
// count, because none had reached ReadyForQuery yet.
//
// The persisted side needs nothing: the cross-session total is a COUNT(*) of
// queries rows (populateGrantCounters), and every admitted statement yields
// exactly one row when it completes, aborts or is torn down — the same row the
// old completion-time increment stood for. Refusals are charged separately, in
// recordBlockedQuery, and never reach this point.
//
// Callers hold bookMu.
func (s *Session) chargeQueryQuota() {
	if s.grant != nil {
		s.grant.QueryCount++
		s.usage.AddQueries(1)
	}
}

// persistQueryAsync writes the query log row, its captured rows, and the
// connection byte increment in a background goroutine. It is a no-op when there
// is no connection record to write against — the mid-stream abort path
// (persistAbortedQuery) reuses logQuery purely for its in-memory grant
// accounting in unit contexts that have no store.
//
// Ordering matters here, in three ways:
//
//   - The parent queries row must exist before any captured row is inserted
//     (query_rows.query_id is a foreign key). For a result-set capture that
//     already happened, asynchronously, on the first captured row; this
//     function only picks up the uid it produced.
//   - The tail of the capture must land before the query reads as complete,
//     which is what the sink's flush barrier gives us. Without it the UI would
//     show a finished query with rows still arriving.
//   - Rows the writer had to drop are known only after that barrier, so the
//     completion write is what records results_dropped.
func (s *Session) persistQueryAsync(
	query *store.Query,
	sink *shared.QuerySink,
	recordPending bool,
	copyRows []store.QueryRow,
	bytesTransferred int64,
) {
	if s.store == nil || s.connectionUID == uuid.Nil {
		// No store to write to: release anything the capture queued rather
		// than leaving the sink unresolved forever.
		sink.Fail()

		return
	}

	s.persists.start()

	go safe.RunGuarded(s.ctx, s.logger, goroutineNameQueryRecord, func() {
		defer s.persists.done()

		// A panic here must not leave the sink unresolved: the shared row writer
		// waits on it before inserting anything this query queued. Fail is a
		// no-op once Resolve has run, so this only bites on the panic path.
		defer sink.Fail()

		queryUID, exists := s.resolveQueryRecord(query, sink, recordPending, len(copyRows) > 0)
		if queryUID == uuid.Nil {
			return
		}

		// The parent row exists now, so COPY rows have somewhere to go. This
		// send blocks rather than dropping: the rows are already resident in
		// memory, and losing a capture that used to be stored whole would be
		// a regression.
		sink.AddAll(s.ctx, copyRows)

		// Flush barrier: everything captured for this query is durable (or
		// definitively lost) once this returns.
		sink.Flush(s.ctx)

		query.ResultsDropped = sink.Dropped()

		// A record that was inserted complete only needs a completion write
		// when the capture turned out to be partial after the fact.
		if exists || query.ResultsDropped {
			if err := s.store.UpdateQueryCompletion(
				s.ctx, queryUID, query.DurationMs, query.RowsAffected, query.Error,
				query.ResultsTruncated, query.ResultsDropped,
			); err != nil {
				s.logger.ErrorContext(s.ctx, "failed to complete query", slog.Any("error", err))
			}
		}

		// Announce it on the connection's watch topic, after the rows landed
		// so a watcher never sees a complete query with rows still in flight.
		// Publishing is non-blocking and cannot fail the session.
		s.stream.Query(queryUID, query)

		// Update connection stats
		if err := s.store.IncrementConnectionStats(s.ctx, s.connectionUID, bytesTransferred); err != nil {
			s.logger.ErrorContext(s.ctx, "failed to increment connection stats", slog.Any("error", err))
		}
	})
}

// resolveQueryRecord returns the uid of this query's row, inserting it when
// nothing has yet. The second result reports whether the row predates this
// call — i.e. whether it still needs a completion UPDATE.
//
// A uuid.Nil result means the insert failed and the query cannot be logged.
func (s *Session) resolveQueryRecord(
	query *store.Query,
	sink *shared.QuerySink,
	recordPending bool,
	hasPendingRows bool,
) (uuid.UUID, bool) {
	// An approval hold persisted the statement as pending before it ran.
	if query.UID != uuid.Nil {
		// Harmless when the sink already carries this uid; essential for a
		// COPY, whose sink is opened unresolved at query end.
		sink.Resolve(query.UID)

		return query.UID, true
	}

	// Result capture inserted the row on its first captured row. Only wait
	// for that when capture actually started one — a COPY's sink is opened
	// unresolved at query end, and waiting on it would deadlock against the
	// insert this function is about to do.
	if recordPending {
		if uid, ok := sink.QueryUID(s.ctx); ok {
			return uid, true
		}
	}

	record := query

	if hasPendingRows {
		// Insert the parent bare and complete it after the rows land, so the
		// query never reads as finished while its rows are still arriving.
		bare := *query
		bare.DurationMs = nil
		bare.RowsAffected = nil
		bare.Error = nil
		bare.ResultsTruncated = false
		bare.ResultsDropped = false
		record = &bare
	}

	created, err := s.store.CreateQuery(s.ctx, record)
	if err != nil {
		s.logger.ErrorContext(s.ctx, "failed to log query", slog.Any("error", err))
		sink.Fail()

		return uuid.Nil, false
	}

	sink.Resolve(created.UID)

	return created.UID, hasPendingRows
}

// copyFormatToString converts COPY format byte to string.
func copyFormatToString(format byte) string {
	switch format {
	case 0:
		return "text"
	case 1:
		return "binary"
	default:
		return "unknown"
	}
}

// decodeBinaryParameter decodes a binary-format PostgreSQL parameter.
func decodeBinaryParameter(data []byte, oid uint32) string {
	if len(data) == 0 {
		return ""
	}

	switch oid {
	case 16: // bool
		if data[0] == 1 {
			return "true"
		}
		return "false"

	case 21: // int2
		if len(data) >= 2 {
			return strconv.FormatInt(int64(int16(binary.BigEndian.Uint16(data))), 10)
		}

	case 23: // int4
		if len(data) >= 4 {
			return strconv.FormatInt(int64(int32(binary.BigEndian.Uint32(data))), 10)
		}

	case 20: // int8
		if len(data) >= 8 {
			return strconv.FormatInt(int64(binary.BigEndian.Uint64(data)), 10)
		}

	case 700: // float4
		if len(data) >= 4 {
			bits := binary.BigEndian.Uint32(data)
			return strconv.FormatFloat(float64(math.Float32frombits(bits)), 'g', -1, 32)
		}

	case 701: // float8
		if len(data) >= 8 {
			bits := binary.BigEndian.Uint64(data)
			return strconv.FormatFloat(math.Float64frombits(bits), 'g', -1, 64)
		}

	case 25, 1042, 1043: // text, char, varchar
		return string(data)

	case 17: // bytea
		return base64.StdEncoding.EncodeToString(data)
	}

	// Unknown type - return base64 with type hint
	return fmt.Sprintf("(oid:%d)%s", oid, base64.StdEncoding.EncodeToString(data))
}

// resultFormat returns the format code (0 text, 1 binary) of result column i
// under the Bind rules: none means all text, one applies to every column.
func resultFormat(formats []int16, i int) int16 {
	switch {
	case len(formats) == 0:
		return 0
	case len(formats) == 1:
		return formats[0]
	case i < len(formats):
		return formats[i]
	}

	return 0
}

// getTypeOID safely retrieves a type OID from a slice.
func getTypeOID(oids []uint32, idx int) uint32 {
	if idx < len(oids) {
		return oids[idx]
	}
	return 0 // Unknown
}

// convertDataRow converts a DataRow to a QueryRow with JSON data.
func (s *Session) convertDataRow(values [][]byte, columnNames []string, columnOIDs []uint32, formats ...int16) store.QueryRow {
	rowData := make(map[string]interface{})
	rowSize := int64(0)

	for i, val := range values {
		rowSize += int64(len(val))

		columnName := fmt.Sprintf("col_%d", i)
		if i < len(columnNames) {
			columnName = columnNames[i]
		}

		if val == nil {
			rowData[columnName] = nil
			continue
		}

		// Decode based on type OID (values are in text format by default)
		var oid uint32
		if i < len(columnOIDs) {
			oid = columnOIDs[i]
		}

		if resultFormat(formats, i) == 1 {
			// Binary column: render it as the text form decodeColumnValue
			// understands, using its OID.
			val = []byte(decodeBinaryParameter(val, oid))
		}

		rowData[columnName] = decodeColumnValue(val, oid)
	}

	jsonData, err := json.Marshal(rowData)
	if err != nil {
		// Fallback: store error message
		jsonData = []byte(fmt.Sprintf(`{"error":"marshal failed: %s"}`, err.Error()))
	}

	return store.QueryRow{
		RowData:      jsonData,
		RowSizeBytes: rowSize,
	}
}

// captureCopyData captures a COPY data chunk, respecting storage limits.
func (s *Session) captureCopyData(data []byte) {
	if s.copyState == nil || s.copyState.truncated || !s.queryStorage.StoreResults {
		return
	}

	dataSize := int64(len(data))

	// Check if this chunk would exceed limits
	if s.copyState.totalBytes+dataSize > s.queryStorage.MaxResultBytes {
		// Limits exceeded: keep the chunks already buffered and stop appending.
		// Every other capture path (DataRow, MySQL, MongoDB, Oracle) keeps its
		// prefix; discarding here meant the very queries a sample is most
		// useful for stored nothing at all. parseCopyDataToRows drops the
		// trailing partial line, and the flag is persisted as
		// queries.results_truncated so a short row set is never mistaken for a
		// complete result.
		s.copyState.truncated = true
		s.logger.WarnContext(s.ctx, "COPY data capture truncated - byte limit exceeded",
			slog.Int64("total_bytes", s.copyState.totalBytes),
			slog.Int64("max_bytes", s.queryStorage.MaxResultBytes))
		return
	}

	// Store the chunk
	s.copyState.dataChunks = append(s.copyState.dataChunks, append([]byte(nil), data...))
	s.copyState.totalBytes += dataSize
}

// parseCopyColumnNames extracts column names from a COPY query.
// Examples:
// - "COPY table (col1, col2) TO STDOUT" -> ["col1", "col2"]
// - "COPY table TO STDOUT" -> nil (all columns)
func parseCopyColumnNames(sql string) []string {
	// Find the column list between parentheses before TO/FROM
	upper := strings.ToUpper(sql)
	toIdx := strings.Index(upper, " TO ")
	fromIdx := strings.Index(upper, " FROM ")

	endIdx := -1
	if toIdx > 0 {
		endIdx = toIdx
	} else if fromIdx > 0 {
		endIdx = fromIdx
	}

	if endIdx < 0 {
		return nil
	}

	// Look for parentheses in the part before TO/FROM
	prefix := sql[:endIdx]
	start := strings.Index(prefix, "(")
	end := strings.LastIndex(prefix, ")")

	if start < 0 || end < start {
		return nil
	}

	// Extract column list and split by comma
	colList := prefix[start+1 : end]
	cols := strings.Split(colList, ",")
	result := make([]string, 0, len(cols))

	for _, col := range cols {
		trimmed := strings.TrimSpace(col)
		if trimmed != "" {
			result = append(result, trimmed)
		}
	}

	if len(result) == 0 {
		return nil
	}

	return result
}

// parseCopyDataToRows parses text/CSV format COPY data into query rows.
// Format 0 = text (tab-separated), Format 1 = binary
func (s *Session) parseCopyDataToRows() []store.QueryRow {
	if s.copyState == nil || len(s.copyState.dataChunks) == 0 || s.copyState.format == 1 {
		// No data or binary format (not parsed)
		return nil
	}

	// Concatenate all chunks
	var fullData []byte
	for _, chunk := range s.copyState.dataChunks {
		fullData = append(fullData, chunk...)
	}

	data := string(fullData)

	// A byte-limit truncation stops mid-stream, so the buffered prefix almost
	// always ends mid-line. Drop everything after the last \n: the complete
	// rows before it are kept, the partial tail is never emitted as a
	// malformed row. (Only the byte limit can have set this before parsing —
	// the row limit below sets it while iterating.)
	if s.copyState.truncated {
		lastNewline := strings.LastIndexByte(data, '\n')
		if lastNewline < 0 {
			// Not a single complete row was buffered.
			return nil
		}

		data = data[:lastNewline+1]
	}

	// Split into lines (COPY text format uses \n as row separator)
	lines := strings.Split(data, "\n")
	rows := make([]store.QueryRow, 0, len(lines))

	for i, line := range lines {
		if line == "" || line == "\\." {
			// Empty line or end-of-data marker
			continue
		}

		// Check max rows limit
		if len(rows) >= s.queryStorage.MaxResultRows {
			// Flagged on the copy state so logQuery persists
			// results_truncated for the row it is about to write.
			s.copyState.truncated = true

			s.logger.WarnContext(s.ctx, "COPY row capture truncated - row limit exceeded",
				slog.Int("rows_captured", len(rows)),
				slog.Int("max_rows", s.queryStorage.MaxResultRows))
			break
		}

		// Parse tab-separated values (default COPY format)
		fields := strings.Split(line, "\t")
		rowData := make(map[string]interface{})

		for j, field := range fields {
			colName := fmt.Sprintf("col_%d", j)
			if j < len(s.copyState.columnNames) {
				colName = s.copyState.columnNames[j]
			}

			// Handle NULL representation in COPY format
			if field == "\\N" {
				rowData[colName] = nil
			} else {
				// Unescape COPY text format
				rowData[colName] = unescapeCopyText(field)
			}
		}

		jsonData, err := json.Marshal(rowData)
		if err != nil {
			s.logger.ErrorContext(s.ctx, "failed to marshal COPY row", slog.Any("error", err), slog.Int("row", i))
			continue
		}

		rows = append(rows, store.QueryRow{
			RowNumber:    i + 1,
			RowData:      jsonData,
			RowSizeBytes: int64(len(line)),
		})
	}

	return rows
}

// unescapeCopyText unescapes PostgreSQL COPY text format escape sequences.
func unescapeCopyText(s string) string {
	// COPY text format escapes:
	// \\ -> \
	// \n -> newline
	// \r -> carriage return
	// \t -> tab
	// \b -> backspace
	// \f -> form feed
	// \N -> NULL (handled separately)
	replacer := strings.NewReplacer(
		"\\\\", "\\",
		"\\n", "\n",
		"\\r", "\r",
		"\\t", "\t",
		"\\b", "\b",
		"\\f", "\f",
	)
	return replacer.Replace(s)
}

// decodeColumnValue decodes a column value based on its type OID.
// Values from DataRow are typically in text format.
func decodeColumnValue(data []byte, oid uint32) interface{} {
	str := string(data)

	switch oid {
	case 16: // bool
		return str == "t" || str == "true" || str == "1"

	case 21, 23, 20: // int2, int4, int8
		if n, err := strconv.ParseInt(str, 10, 64); err == nil {
			return n
		}
		return str

	case 700, 701, 1700: // float4, float8, numeric
		if f, err := strconv.ParseFloat(str, 64); err == nil {
			return f
		}
		return str

	case 17: // bytea
		// Typically in hex format (\x...) or escape format
		return str

	case 114, 3802: // json, jsonb
		// Return raw JSON
		var js json.RawMessage
		if err := json.Unmarshal(data, &js); err == nil {
			return js
		}
		return str

	default:
		// Text types and unknown: return as string
		return str
	}
}
