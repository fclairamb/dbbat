package shared

import (
	"errors"
	"regexp"
	"strings"

	"go.mongodb.org/mongo-driver/v2/bson"

	"github.com/fclairamb/dbbat/internal/store"
)

// Validation errors shared across proxy implementations.
var (
	ErrReadOnlyViolation     = errors.New("write operations not permitted with read-only access")
	ErrDDLBlocked            = errors.New("DDL operations not permitted: your access grant blocks schema modifications")
	ErrPasswordChangeBlocked = errors.New("password modification is not allowed through the proxy")
	ErrOraclePatternBlocked  = errors.New("blocked: this Oracle operation is not permitted through the proxy")
	// ErrOracleLogonAlterSessionShape — the session settings an Oracle client
	// sends at logon (AUTH_ALTER_SESSION) are not one plain ALTER SESSION
	// statement. See ValidateOracleLogonAlterSession.
	ErrOracleLogonAlterSessionShape = errors.New("only a single ALTER SESSION statement is accepted at logon")
	ErrMySQLPatternBlocked          = errors.New("blocked: this MySQL operation is not permitted through the proxy")
	// ErrMSSQLPatternBlocked — a SQL Server statement refused whatever the
	// grant (BACKUP, RESTORE). See mssqlBlockedPatterns.
	ErrMSSQLPatternBlocked = errors.New("blocked: this SQL Server operation is not permitted through the proxy")
	// ErrReadOnlyProcedureCall — a read_only grant met a statement that runs
	// code dbbat cannot see: a stored procedure call (`CALL`), or a PostgreSQL
	// `DO` block. What the code does is in the database, not in the statement,
	// so "dbbat found no write" is not "this does not write". Its own error
	// rather than ErrReadOnlyViolation, because nothing in the text was a write
	// and the operator needs to know the fix is a grant without read_only.
	ErrReadOnlyProcedureCall = errors.New("procedure calls and anonymous code blocks are not " +
		"permitted with read-only access: dbbat cannot see what they would run")
	// ErrDDLProcedureCall — a block_ddl grant met a MySQL/MariaDB stored
	// procedure call (`CALL`). block_ddl is a check on the statement text, and
	// the procedure's body, which can run any DDL directly or through a
	// PREPARE/EXECUTE, lives in the database. Its own error, naming the control,
	// so the refusal row says why a statement with no DDL keyword was stopped.
	// The PostgreSQL proxy has its own, which also covers DO blocks.
	ErrDDLProcedureCall = errors.New("procedure calls (CALL) are not permitted: your access grant " +
		"blocks schema modifications, and dbbat cannot see what they would run")
	// ErrMySQLCompoundStatement — a MariaDB compound statement (`BEGIN NOT
	// ATOMIC … END`, or a standalone IF/CASE/LOOP/WHILE/REPEAT/FOR) under a
	// grant carrying read_only, block_ddl or block_opaque_dynamic_sql. The block
	// is one statement on the wire but runs several, and dbbat's checks classify
	// a statement by how it starts, so it is code dbbat cannot check statement by
	// statement — the same answer CALL and opaque dynamic SQL get. See
	// mysqlCompoundStatement.
	ErrMySQLCompoundStatement = errors.New("compound statements (BEGIN NOT ATOMIC … END, IF, CASE, " +
		"LOOP, WHILE, REPEAT, FOR) are not permitted: your access grant is read-only, blocks DDL or " +
		"blocks opaque dynamic SQL, and dbbat cannot check the statements inside them one by one")
	// ErrReadOnlyPinBypass — a read_only MySQL/MariaDB session tried to take the
	// server-side read-only pin off (`SET TRANSACTION READ WRITE`,
	// `START TRANSACTION READ WRITE`, `SET tx_read_only = 0`, …).
	ErrReadOnlyPinBypass = errors.New("read-only access is enforced by the server for this " +
		"session and cannot be switched off")
	// ErrMySQLUnsafeSQLMode — a client assigned sql_mode a value dbbat cannot
	// prove keeps the server reading quotes the way dbbat does. Refused on every
	// grant (see mysqlEntersUnsafeSQLMode).
	ErrMySQLUnsafeSQLMode = errors.New("this sql_mode change is not permitted through the proxy: " +
		"NO_BACKSLASH_ESCAPES, ANSI_QUOTES and the modes that include them (ANSI, ORACLE, …) change how the " +
		"server parses statements, and any other value must be a plain list of known modes")
)

// Dynamic-SQL refusals. Both are about a statement whose real payload is a
// string, and they are deliberately two errors rather than one: an operator
// reading a log has to be able to tell "dbbat could not read this at all" from
// "dbbat read it and your grant says no" from "dbbat cannot tell what this runs,
// and your grant is one of the two whose meaning that defeats". A fourth
// finding — "dbbat received only part of this statement" — is
// ErrStatementNotFullyRead, just below.
var (
	// ErrDynamicSQLNotCheckable — a dynamic-SQL form dbbat could not read all
	// the way down: dynamic SQL nested inside dynamic SQL
	// (`EXEC('EXEC(''…'')')`, `PREPARE s FROM 'PREPARE …'`), or a statement
	// argument dbbat could not locate at all. One level is unwrapped and
	// checked; a second is refused rather than unwrapped further, because
	// stopping silently would leave a hole the exact shape of the one the
	// unwrapping closed. Refused whatever the grant says.
	//
	// A quoted run left open used to land here too and no longer does: that is
	// a statement dbbat holds only part of, which is ErrStatementNotFullyRead.
	ErrDynamicSQLNotCheckable = errors.New(
		"dbbat: dbbat cannot check dynamic SQL that is itself built from dynamic SQL: " +
			"run the inner statement directly")
	// ErrDynamicSQLOpaque — the statement runs SQL built at run time
	// (`EXEC(@sql)`, `PREPARE … FROM @v`, `EXECUTE IMMEDIATE v_stmt`), so what it
	// would do is not statically decidable, under a grant carrying `read_only` or
	// `block_ddl` — the two controls a run-time-built statement defeats outright.
	// Fail closed: "dbbat cannot tell what this runs" must not resolve to "allow"
	// for a session that may not write or may not change schema.
	//
	// It names its own cause rather than borrowing ErrReadOnlyViolation, so an
	// operator can tell this class of refusal from an ordinary blocked write and
	// knows the fix is a grant without those two controls (a `block_copy`-only
	// grant, and a grant with no controls at all, are unaffected).
	ErrDynamicSQLOpaque = errors.New(
		"dbbat: this statement builds its SQL at run time, so dbbat cannot tell what it " +
			"would run; your access grant is read-only, blocks DDL or blocks opaque dynamic SQL, " +
			"which is exactly what that defeats — send the statement literally, or use a grant " +
			"without those controls")
)

// ErrStatementNotFullyRead — dbbat holds only part of the statement: the text
// ran out mid-way (a quoted run left open at end-of-input, or a statement whose
// wire message dbbat could not reassemble to its end), so what the controls,
// the blocked patterns and the approval patterns would have matched on is text
// dbbat never saw.
//
// It is deliberately not ErrDynamicSQLNotCheckable, which is what it used to
// be reported as. That error claims a specific finding — "dynamic SQL built
// from dynamic SQL" — and a truncated statement carrying no dynamic SQL at all
// was being refused with it (the Oracle SDU-fragmentation incident of
// 2026-08-31: a MERGE with literal values, cut at the first accented byte of
// the first fragment, left an open quote and was refused as nested dynamic
// SQL). An operator has to be able to tell "your statement is nested dynamic
// SQL" from "dbbat did not receive all of your statement": the second is
// dbbat's problem and names a workaround, the first is the caller's.
//
// Refused whatever the grant says on the dynamic-SQL path — a scan that fell
// off the end vouches for nothing. On the Oracle fragment path the refusal is
// conditional; see the Oracle proxy's partialStatementRefusal.
var ErrStatementNotFullyRead = errors.New(
	"dbbat: dbbat could not read this statement to its end — it arrived truncated, or a quoted " +
		"run was left open — so it cannot be checked against your access grant")

// ErrStatementAmbiguous — dbbat read the statement to its end, but where one of
// its literals or comments ends depends on session state the server holds and
// dbbat does not track: on PostgreSQL a `\'` inside a plain `'…'` literal
// (standard_conforming_strings can be switched off by the session, and then the
// backslash escapes the quote), on SQL Server a bare carriage return inside a
// `--` comment. Same family as ErrStatementNotFullyRead and refused on the same
// terms: under a text control or an approval pattern, never guessed at. The
// fix on the client side is to spell the literal without the ambiguity (a
// doubled quote, or an `E'…'` string).
var ErrStatementAmbiguous = errors.New(
	"dbbat: dbbat cannot tell where a literal or comment in this statement ends — the server's " +
		"reading depends on a session setting — so it cannot be checked against your access grant")

// Mongo-specific validation errors (contract §7 surfaces these as the errmsg
// of an Unauthorized (13) reply).
var (
	ErrMongoReadOnly        = errors.New("dbbat: grant is read-only")
	ErrMongoDDLBlocked      = errors.New("dbbat: grant blocks DDL operations")
	ErrMongoCommandBlocked  = errors.New("dbbat: command not permitted through dbbat")
	ErrMongoUnknownCommand  = errors.New("dbbat: command not on the proxy allowlist")
	ErrMongoDatabaseBlocked = errors.New("dbbat: access to this database is not permitted")
	// ErrMongoReauthNotSupported — a saslStart/saslContinue after the session
	// authenticated. dbbat answers it itself: forwarded, it would run a SASL
	// exchange against the *upstream* accounts with dbbat's connection, an
	// unthrottled guessing oracle for their passwords.
	ErrMongoReauthNotSupported = errors.New("dbbat: the session is already authenticated; " +
		"re-authentication through dbbat is not supported")
	// ErrMongoDiagnosticNotPermitted — a diagnostic command whose arguments
	// reach past the client's own connection: getLog other than
	// startupWarnings (the server-wide log ring), or getParameter for anything
	// but the parameters drivers and tools ask for.
	ErrMongoDiagnosticNotPermitted = errors.New("dbbat: this form of the diagnostic command is not " +
		"permitted through dbbat")
	// ErrMongoPipelineNotCheckable — the aggregation pipeline could not be fully
	// inspected (too deeply nested, or a stage dbbat cannot parse), so the
	// databases it names cannot be established. Refused rather than forwarded:
	// an unreadable pipeline is not a pipeline that writes nowhere.
	ErrMongoPipelineNotCheckable = errors.New("dbbat: aggregation pipeline is too deeply nested " +
		"or malformed to be checked")
)

// Write keywords that should be blocked for read-only grants.
// REPLACE is MySQL's upsert and writes data; included so MySQL read-only grants
// catch it. PG/Oracle never start a statement with REPLACE so it's a no-op there.
//
// RENAME, PURGE, FLASHBACK and COMMENT are Oracle's: `RENAME t TO u` (a schema
// change), `PURGE TABLE t` / `PURGE RECYCLEBIN` (dropped tables removed for
// good), `FLASHBACK TABLE t TO …` (a table's rows rewound, or a dropped table
// restored) and `COMMENT ON` (a data-dictionary write). Oracle has no session
// pin, so the text is the control. No dialect starts a read with any of them:
// `COMMENT ON` is also PostgreSQL's (DDL there too), `RENAME TABLE` and
// `PURGE BINARY LOGS` MySQL's, and T-SQL has none of the four as a statement.
//
// IMPORT is MySQL 8.0's `IMPORT TABLE FROM 'file.sdi'` (it creates tables from
// serialized dictionary files) and PostgreSQL's `IMPORT FOREIGN SCHEMA`. The
// MySQL read-only pin is not documented to cover it, so the text refuses it
// too. No dialect starts a read with IMPORT.
var writeKeywords = []string{
	"INSERT", "UPDATE", "DELETE", "DROP", "TRUNCATE",
	"CREATE", "ALTER", "GRANT", "REVOKE", "MERGE", "REPLACE",
	"RENAME", "PURGE", "FLASHBACK", "COMMENT", "IMPORT",
}

// DDL keywords. RENAME, PURGE, FLASHBACK and COMMENT: see writeKeywords.
// Oracle documents all four as DDL statements, and PostgreSQL's COMMENT ON is
// one as well. The last three:
//   - IMPORT: PostgreSQL's `IMPORT FOREIGN SCHEMA … INTO <schema>` (one foreign
//     table created per remote table) and MySQL 8.0's `IMPORT TABLE FROM`.
//   - SECURITY: PostgreSQL's `SECURITY LABEL ON …` (a catalog write).
//   - REASSIGN: PostgreSQL's `REASSIGN OWNED BY a TO b` (ownership of every
//     object a role owns transferred).
//
// Matching is on each statement's leading keyword, and no dialect starts a
// read with any of the three.
var ddlKeywords = []string{
	"CREATE", "ALTER", "DROP", "TRUNCATE",
	"RENAME", "PURGE", "FLASHBACK", "COMMENT",
	"IMPORT", "SECURITY", "REASSIGN",
}

// Oracle-specific blocked patterns (always blocked regardless of grant controls).
var oracleBlockedPatterns = []*regexp.Regexp{
	regexp.MustCompile(`(?i)ALTER\s+SYSTEM`),
	// `ALTER SESSION SET CONTAINER = <pdb>` switches the session's pluggable
	// database. A dbbat grant is scoped to one server row, and the audit trail,
	// the quotas and the approval holds are all written against that row — so
	// after a switch every `queries` row names the wrong database. Refusing it
	// only under read_only/block_ddl (which is what the leading ALTER already
	// did) left the default "full write" grant able to step outside the database
	// it was granted on, which is the same escape with a different label. It is
	// therefore blocked outright, like ALTER SYSTEM, whatever the grant says.
	//
	// `[^;]*?` rather than `SET\s+"?CONTAINER"?` because CONTAINER need not be
	// the first parameter: `ALTER SESSION SET CURRENT_SCHEMA=X CONTAINER=PDB2`
	// is the same switch and must match too. It stops at `;` so the scan stays
	// inside one statement. `\bCONTAINER\b\s*"?\s*=` covers the bare and the
	// double-quoted spelling without matching a name that merely ends in it
	// (`FOO_CONTAINER=` has no word boundary before CONTAINER).
	regexp.MustCompile(`(?i)\bALTER\s+SESSION\s+SET\b[^;]*?\bCONTAINER\b\s*"?\s*=`),
	regexp.MustCompile(`(?i)CREATE\s+DATABASE\s+LINK`),
	regexp.MustCompile(`(?i)DBMS_SCHEDULER`),
	regexp.MustCompile(`(?i)DBMS_JOB`),
	regexp.MustCompile(`(?i)UTL_HTTP`),
	regexp.MustCompile(`(?i)UTL_TCP`),
	regexp.MustCompile(`(?i)UTL_FILE`),
	regexp.MustCompile(`(?i)DBMS_PIPE`),
}

// MySQL-specific blocked patterns (always blocked regardless of grant controls).
//
//   - LOAD DATA [LOCAL] INFILE: file system reads from the MySQL server, and
//     LOCAL is a client-side data exfiltration vector — the upstream server
//     can ask the client to upload arbitrary local files.
//   - SELECT ... INTO OUTFILE / DUMPFILE: writes files to the MySQL server FS.
//   - LOAD XML [LOCAL] INFILE: the same file read into a table. Both LOAD forms
//     take `LOW_PRIORITY` / `CONCURRENT` ahead of LOCAL, so INFILE is matched
//     anywhere in the statement rather than right after the keyword.
//   - SET GLOBAL / PERSIST / PERSIST_ONLY, and their `@@global.`,
//     `@@persist.`, `@@persist_only.` prefix spellings: server-wide (and, for
//     PERSIST, restart-surviving) variable changes. A SET list mixes scopes
//     (`SET @@session.x=1, @@global.y=2`), so the scope is matched as the first
//     item or after any comma of the SET. Reading `@@global.x` on the right of
//     an assignment stays allowed unless it follows a comma (fails closed).
//   - SHUTDOWN / RESTART as SQL statements; the COM_SHUTDOWN protocol command
//     is refused by the proxy itself. A stored program body is matched too,
//     unanchored (see mysqlStoredProgram).
//   - SET PASSWORD (`SET PASSWORD FOR u = PASSWORD('x')` included): the
//     ALTER USER/CREATE USER/GRANT … IDENTIFIED forms are refused separately,
//     with ErrPasswordChangeBlocked (see mysqlPasswordChange).
//
// None of these starts with a write or DDL keyword, so the grant controls
// would not catch them: they are blocked whatever the grant says.
var mysqlBlockedPatterns = []*regexp.Regexp{
	regexp.MustCompile(`(?i)\bLOAD\s+(?:DATA|XML)\b[^;]*?\bINFILE\b`),
	regexp.MustCompile(`(?i)\bINTO\s+(?:OUT|DUMP)FILE\b`),
	regexp.MustCompile(`(?i)\bSET\s+(?:[^;]*,\s*)?(?:GLOBAL|PERSIST|PERSIST_ONLY)\b`),
	regexp.MustCompile(`(?i)\bSET\s+(?:[^;]*,\s*)?@\s*@\s*(?:GLOBAL|PERSIST|PERSIST_ONLY)\s*\.`),
	regexp.MustCompile(`(?i)(?:^|;)\s*` + mysqlInstanceStop),
	regexp.MustCompile(`(?i)\bSET\s+PASSWORD\b`),
}

// mysqlInstanceStop is the SHUTDOWN / RESTART statement, matched at a
// statement start in mysqlBlockedPatterns and anywhere in a stored program
// body (mysqlBodyInstanceStop).
const mysqlInstanceStop = `(?:SHUTDOWN|RESTART)\b`

// IsWriteQuery checks if a query is a write operation.
//
// The classification is prefix-shaped, so a leading comment changes what the
// statement looks like to dbbat but not to the database: `/*x*/INSERT …` is an
// INSERT either way. It therefore runs against the comment-stripped scratch
// copy (see sqlcomments.go); the caller's string is untouched.
//
// Its caller is the PostgreSQL proxy (syntax SyntaxPostgres), so it also reads PostgreSQL's
// `SELECT … INTO <table>` as the write it is (see selectsIntoTable). The
// lowercase isWriteQuery, shared with Oracle and MySQL, does not.
func IsWriteQuery(sql string, syntax SQLSyntax) bool {
	matchable := matchableSQL(sql, syntax)

	return isWriteQuery(matchable, syntax) || selectsIntoTable(matchable, syntax)
}

// isWriteQuery answers for an already-normalised scratch copy. The validators
// normalise once per call and share it across every check; syntax is the
// dialect it was normalised under, which the CTE scan needs to skip literals.
func isWriteQuery(sql string, syntax SQLSyntax) bool {
	// The ALTER SESSION carve-out, ahead of the keyword scan because ALTER is in
	// both keyword sets. See IsAllowedAlterSession.
	if IsAllowedAlterSession(sql) {
		return false
	}

	upper := strings.ToUpper(strings.TrimSpace(sql))
	for _, keyword := range writeKeywords {
		if strings.HasPrefix(upper, keyword) {
			return true
		}
	}

	// A statement led by WITH is whatever its CTEs and its main statement are:
	// `WITH d AS (DELETE FROM t RETURNING *) SELECT * FROM d` and
	// `WITH c AS (SELECT 1) DELETE FROM t` both write. See isWritingCTE.
	return isWritingCTE(sql, syntax)
}

// IsDDLQuery checks if a query is a DDL operation. Same comment normalisation,
// and same PostgreSQL `SELECT … INTO <table>` reading, as IsWriteQuery: it
// creates a table.
func IsDDLQuery(sql string, syntax SQLSyntax) bool {
	matchable := matchableSQL(sql, syntax)

	if isDDLQuery(matchable) || selectsIntoTable(matchable, syntax) {
		return true
	}

	// PostgreSQL's `EXPLAIN ANALYZE CREATE TABLE … AS` executes the statement it
	// explains, so it creates the table. A plain EXPLAIN runs nothing and stays
	// allowed, so a user can still look at a plan.
	if inner, analyzed := explainTarget(matchable); analyzed {
		return isDDLQuery(inner) || selectsIntoTable(inner, syntax)
	}

	return false
}

// explainTarget reads an `EXPLAIN [ANALYZE] [VERBOSE] <stmt>` or
// `EXPLAIN ( <options> ) <stmt>` text. It returns the explained statement and
// whether the EXPLAIN executes it (the British spelling too, among the options; fail
// closed, so `ANALYZE false` counts too). A non-EXPLAIN text returns false.
func explainTarget(sql string) (string, bool) {
	rest := strings.TrimSpace(sql)
	if len(rest) < len("EXPLAIN") || !strings.EqualFold(rest[:len("EXPLAIN")], "EXPLAIN") {
		return "", false
	}

	rest = strings.TrimSpace(rest[len("EXPLAIN"):])
	if rest == "" || (rest[0] != '(' && !isSpaceOrWordStart(rest[0])) {
		return "", false
	}

	isAnalyze := func(w string) bool {
		w = strings.ToUpper(w)

		return w == "ANALYZE" || w == "ANAL"+"YSE"
	}

	if rest[0] == '(' {
		end := strings.IndexByte(rest, ')')
		if end < 0 {
			return "", false
		}

		analyzed := false
		for _, w := range strings.FieldsFunc(rest[1:end], func(r rune) bool { return r == ',' || r == ' ' || r == '\t' || r == '\n' || r == '\r' }) {
			analyzed = analyzed || isAnalyze(w)
		}

		return strings.TrimSpace(rest[end+1:]), analyzed
	}

	analyzed := false

	for {
		word := rest
		if i := strings.IndexAny(rest, " \t\r\n"); i >= 0 {
			word = rest[:i]
		}

		switch {
		case isAnalyze(word):
			analyzed = true
		case strings.EqualFold(word, "VERBOSE"):
		default:
			return rest, analyzed
		}

		rest = strings.TrimSpace(rest[len(word):])
	}
}

func isSpaceOrWordStart(b byte) bool {
	return b == '_' || (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
}

// isDDLQuery answers for an already-normalised scratch copy.
func isDDLQuery(sql string) bool {
	// Same carve-out as IsWriteQuery: the reclassification is of the statement,
	// so it has to hold for both controls or a block_ddl grant would still refuse
	// what a read_only grant now allows.
	if IsAllowedAlterSession(sql) {
		return false
	}

	upper := strings.ToUpper(strings.TrimSpace(sql))
	for _, keyword := range ddlKeywords {
		if strings.HasPrefix(upper, keyword) {
			return true
		}
	}

	return false
}

// alterSessionAllowedParams enumerates the ALTER SESSION parameters that a
// read_only or block_ddl grant does *not* refuse.
//
// Why there is a carve-out at all: `ALTER SESSION SET <parameter>` changes
// nothing durable — no data, no schema, no other session, and Oracle reverts it
// at disconnect — yet ALTER is in both writeKeywords and ddlKeywords, so both
// controls refused it. DBeaver sends five of them *while the connection is
// still being established* (measured over the recorded corpus by
// internal/proxy/oracle/sql_extraction_survey_test.go), which turned a
// read-only grant into a client that cannot connect at all rather than one that
// is refused on a real write.
//
// Why it is a list of parameter names and never a prefix match on
// `ALTER SESSION SET …`: CONTAINER. `ALTER SESSION SET CONTAINER = <pdb>`
// switches the session's pluggable database, and a dbbat grant is scoped to one
// database — so a prefix match would hand a read-only session a way to step
// outside the database its grant covers. CONTAINER is therefore deliberately
// absent below, as is every parameter nobody has justified: an unenumerated
// parameter keeps the pre-carve-out behavior and is refused. CONTAINER is now
// belt *and* braces: oracleBlockedPatterns refuses it outright, whatever the
// grant says, because "absent from this list" only means "refused by read_only
// and block_ddl" and a full-write grant has neither. `ALTER SYSTEM` is untouched
// by any of this — same outright block.
//
// `ALTER SESSION` is Oracle-only syntax. IsWriteQuery/IsDDLQuery are shared by
// all five proxies, but no PostgreSQL, MySQL, MongoDB or SQL Server statement
// begins with it, so no other dialect's classification moves.
var alterSessionAllowedParams = map[string]bool{
	// --- Measured in the corpus: DBeaver's connection setup. The floor. ---

	// Changes unqualified *name resolution* only. Oracle still evaluates
	// privileges as the connected user, and a dbbat grant is scoped to a
	// database rather than to a schema, so the session reaches nothing it could
	// not already reach.
	"CURRENT_SCHEMA": true,
	// Picks which optimizer version's behavior to emulate: plan selection,
	// nothing else, for this session only.
	"OPTIMIZER_FEATURES_ENABLE": true,
	// The three hidden optimizer parameters DBeaver sends. Listed explicitly
	// even though the _OPTIMIZER_ family rule in alterSessionParamAllowed also
	// admits them, so the measured floor survives that rule being narrowed.
	"_OPTIMIZER_COST_BASED_TRANSFORMATION": true,
	"_OPTIMIZER_PUSH_PRED_COST_BASED":      true,
	"_OPTIMIZER_SQU_BOTTOMUP":              true,

	// --- Adjacent session-scoped, non-durable settings real clients set. ---
	//
	// Every NLS_* entry below is a formatting/collation preference: it decides
	// how the session renders or compares values it is already allowed to read.
	// None of them selects a database, a schema or a privilege, and each is
	// enumerated individually rather than admitted by an NLS_ wildcard — the
	// list is the security boundary, so it stays a list.
	"NLS_LANGUAGE":            true, // message and day/month name language
	"NLS_TERRITORY":           true, // default date/number/currency conventions
	"NLS_DATE_FORMAT":         true, // DATE rendering
	"NLS_DATE_LANGUAGE":       true, // day/month names in DATE rendering
	"NLS_TIMESTAMP_FORMAT":    true, // TIMESTAMP rendering
	"NLS_TIMESTAMP_TZ_FORMAT": true, // TIMESTAMP WITH TIME ZONE rendering
	"NLS_NUMERIC_CHARACTERS":  true, // decimal separator / group separator
	"NLS_CURRENCY":            true, // local currency symbol
	"NLS_ISO_CURRENCY":        true, // ISO currency symbol
	"NLS_DUAL_CURRENCY":       true, // secondary currency symbol
	"NLS_CALENDAR":            true, // calendar system used to render dates
	"NLS_SORT":                true, // linguistic collation for ORDER BY
	"NLS_COMP":                true, // whether comparisons use NLS_SORT
	"NLS_TIME_FORMAT":         true, // TIME rendering
	"NLS_TIME_TZ_FORMAT":      true, // TIME WITH TIME ZONE rendering
	// Session time zone: shifts how TIMESTAMP WITH LOCAL TIME ZONE values are
	// rendered for this session. dbbat itself sets it on the upstream leg
	// (upstream_auth_client_wide.go), so refusing it from a client would refuse
	// what the proxy already does on the client's behalf.
	"TIME_ZONE": true,
}

// IsAllowedAlterSession reports whether sql is an `ALTER SESSION SET …` in
// which *every* parameter being set is allowed — see alterSessionAllowedParams
// for the list and for why it is a list.
//
// It fails closed on everything else, deliberately, because "false" here just
// means the statement keeps the classification it had before the carve-out
// existed:
//
//   - a statement that is not `ALTER SESSION SET` (`ALTER SESSION ENABLE …`,
//     `ALTER SESSION CLOSE DATABASE LINK …`, `ALTER SYSTEM …`);
//   - a statement setting one allowed parameter and one that is not — allowing
//     it partially is not an option, so `ALTER SESSION SET CURRENT_SCHEMA=X
//     CONTAINER=Y` is refused whole;
//   - anything the scanner cannot read to the end with confidence: an
//     unterminated quote, a missing `=`, a byte outside the value charset, a
//     second statement stapled on behind a `;`.
//
// The statement is still recorded either way. This is a classification change,
// not a visibility one: an allowed ALTER SESSION appears in /queries exactly
// like any other statement.
//
// On the validation path it is reached from isWriteQuery/isDDLQuery and so sees
// the comment-stripped scratch copy; it does no stripping of its own, which is
// what keeps a statement from being normalised twice per validation call. Fed
// raw text with a comment in it, the scanner simply fails closed.
func IsAllowedAlterSession(sql string) bool {
	scan := &alterSessionScanner{s: strings.TrimSpace(sql)}

	for _, kw := range []string{"ALTER", "SESSION", "SET"} {
		if !scan.keyword(kw) {
			return false
		}
	}

	params := 0

	for {
		scan.spaces()

		if scan.eof() {
			break
		}

		name, ok := scan.name()
		if !ok {
			return false
		}

		scan.spaces()

		if !scan.equals() {
			return false
		}

		scan.spaces()

		if !scan.value() {
			return false
		}

		if !alterSessionParamAllowed(name) {
			return false
		}

		params++
	}

	// `ALTER SESSION SET` with nothing after it is not a statement we recognize.
	return params > 0
}

// alterSessionParamAllowed answers for one upper-cased parameter name.
func alterSessionParamAllowed(name string) bool {
	if alterSessionAllowedParams[name] {
		return true
	}

	// The one family rule, and the only one. Oracle's `_optimizer_*` hidden
	// parameters are a single closed namespace of cost-based-optimizer knobs:
	// every one of them influences plan choice for the current session and
	// nothing else — none writes data, none touches schema, none changes the
	// session's identity or its container, none outlives the disconnect. That is
	// what makes this family safe when a wildcard generally is not: the danger a
	// wildcard usually carries is admitting a parameter with a different *kind*
	// of effect (CONTAINER being exactly that), and the parameters that can move
	// a session out of its grant live in other namespaces, not this one.
	//
	// It is a family rather than three enumerated names because the run of
	// `_optimizer_*` hints a client sends is version-dependent — the three in the
	// corpus are one DBeaver release's worth — so pinning what one recording
	// captured would reintroduce the connect-time refusal on the next release.
	return strings.HasPrefix(name, "_OPTIMIZER_")
}

// alterSessionScanner is a byte scanner over a single ALTER SESSION statement.
// Hand-rolled rather than a regexp because the decision is per parameter: "every
// parameter must be on the list" is not something a match over the whole
// statement can express.
type alterSessionScanner struct {
	s string
	i int
}

func (p *alterSessionScanner) eof() bool { return p.i >= len(p.s) }

func (p *alterSessionScanner) spaces() {
	for p.i < len(p.s) && isSQLSpace(p.s[p.i]) {
		p.i++
	}
}

// keyword consumes leading whitespace then kw, case-insensitively and only at a
// word boundary — `ALTER SESSION SETTINGS` must not read as `SET`.
func (p *alterSessionScanner) keyword(kw string) bool {
	p.spaces()

	end := p.i + len(kw)
	if end > len(p.s) || !strings.EqualFold(p.s[p.i:end], kw) {
		return false
	}

	if end < len(p.s) && isBareNameByte(p.s[end]) {
		return false
	}

	p.i = end

	return true
}

func (p *alterSessionScanner) equals() bool {
	if p.eof() || p.s[p.i] != '=' {
		return false
	}

	p.i++

	return true
}

// name reads a parameter name, bare or double-quoted, and upper-cases it.
//
// Oracle treats a double-quoted identifier as case-sensitive, so folding is not
// strictly faithful — but it can only ever make a *differently cased spelling of
// a listed name* match, never a name that is not on the list, and such a
// spelling is an unknown-parameter error upstream rather than anything the
// session gets to do.
func (p *alterSessionScanner) name() (string, bool) {
	if p.eof() {
		return "", false
	}

	if p.s[p.i] == '"' {
		quoted, ok := p.quoted('"')

		return strings.ToUpper(quoted), ok
	}

	start := p.i
	for p.i < len(p.s) && isBareNameByte(p.s[p.i]) {
		p.i++
	}

	if p.i == start {
		return "", false
	}

	return strings.ToUpper(p.s[start:p.i]), true
}

// value consumes a parameter value: a single-quoted literal, a double-quoted
// identifier, or a bare token. Reports false when there is no value to read or
// a quote is left open.
func (p *alterSessionScanner) value() bool {
	if p.eof() {
		return false
	}

	if q := p.s[p.i]; q == '\'' || q == '"' {
		_, ok := p.quoted(q)

		return ok
	}

	start := p.i
	for p.i < len(p.s) && isBareValueByte(p.s[p.i]) {
		p.i++
	}

	return p.i > start
}

// quoted reads a q-delimited run starting at the opening quote. `”` inside a
// single-quoted literal is an escaped quote, not a terminator. An unterminated
// run reports false, which fails the whole statement closed.
func (p *alterSessionScanner) quoted(q byte) (string, bool) {
	p.i++
	start := p.i

	for p.i < len(p.s) {
		if p.s[p.i] != q {
			p.i++

			continue
		}

		if q == '\'' && p.i+1 < len(p.s) && p.s[p.i+1] == '\'' {
			p.i += 2

			continue
		}

		out := p.s[start:p.i]
		p.i++

		return out, true
	}

	return "", false
}

func isSQLSpace(c byte) bool {
	return c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\v' || c == '\f'
}

// isBareNameByte covers Oracle's unquoted identifier charset.
func isBareNameByte(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') ||
		c == '_' || c == '$' || c == '#'
}

// isBareValueByte covers unquoted values (TESTADM, FALSE, 8, ALL_ROWS, +02:00).
// It deliberately excludes `;`, quotes, parentheses, commas and slashes, so a
// second statement stapled behind the first cannot be swallowed as a value —
// the scan hits a byte it does not accept and the statement fails closed.
func isBareValueByte(c byte) bool {
	return isBareNameByte(c) || c == '.' || c == '+' || c == '-' || c == ':'
}

// IsPasswordChangeQuery checks if a query attempts to modify user/role
// passwords. Comment-normalised like the other two classifiers — `ALTER/**/USER
// bob PASSWORD 'x'` is an ALTER USER to the database.
func IsPasswordChangeQuery(sql string, syntax SQLSyntax) bool {
	return isPasswordChangeQuery(matchableSQL(sql, syntax))
}

// isPasswordChangeQuery answers for an already-normalised scratch copy.
func isPasswordChangeQuery(sql string) bool {
	upper := strings.ToUpper(strings.TrimSpace(sql))

	if (strings.HasPrefix(upper, "ALTER USER") || strings.HasPrefix(upper, "ALTER ROLE")) &&
		strings.Contains(upper, "PASSWORD") {
		return true
	}

	return false
}

// ValidateQuery checks SQL against grant controls, normalised with the
// caller's syntax (the SQL Server proxy; Oracle and MySQL go through
// ValidateOracleQuery and ValidateMySQLQuery).
//
// sql is only ever read: the checks run against a comment-stripped scratch copy
// and the caller relays its own bytes, untouched.
func ValidateQuery(sql string, syntax SQLSyntax, grant *store.Grant) error {
	return validateQuery(matchableSQL(sql, syntax), syntax, grant)
}

// validateQuery runs the grant controls against an already-normalised scratch
// copy, so one statement is normalised exactly once per validation call.
func validateQuery(sql string, syntax SQLSyntax, grant *store.Grant) error {
	if isPasswordChangeQuery(sql) {
		return ErrPasswordChangeBlocked
	}

	if grant.IsReadOnly() && isWriteQuery(sql, syntax) {
		return ErrReadOnlyViolation
	}

	if grant.ShouldBlockDDL() && isDDLQuery(sql) {
		return ErrDDLBlocked
	}

	return nil
}

// RefusesOpaqueDynamicSQL reports whether grant carries a control whose meaning
// a run-time-built statement defeats, and which therefore refuses one dbbat
// cannot read.
//
// `read_only` and `block_ddl`, plus the opt-in `block_opaque_dynamic_sql`, which
// a deployment turns on to make the always-blocked pattern lists
// (mssqlBlockedPatterns, oracleBlockedPatterns, mysqlBlockedPatterns) reach
// statements built at run time under a full-write grant: those lists only see
// text dbbat can read. A `block_copy`-only grant and a grant with no
// controls at all are otherwise unaffected: dynamic SQL defeats neither, so
// refusing there would be blast radius bought for nothing — ORMs and migration
// tools build SQL at run time constantly, and the traffic that breaks is
// well-behaved traffic. A grant with no definition attached reports every
// control (store.AccessGrant.Controls) and so refuses, which is the same
// fail-closed backstop every other control has.
func RefusesOpaqueDynamicSQL(grant *store.Grant) bool {
	return grant.IsReadOnly() || grant.ShouldBlockDDL() || grant.ShouldBlockOpaqueDynamicSQL()
}

// ValidateDynamicSQL applies a grant to the dynamic SQL a statement carries, and
// is the single implementation of that policy for all three protocols that have
// dynamic SQL.
//
// check is the caller's own per-statement classification — the **same** one the
// outer statement went through, never a laxer one, since a second rule set for
// inner statements is what turns a control into a suggestion.
//
// The three answers, in order:
//
//   - a form dbbat could not read at all, or one that nests a second level:
//     refused whatever the grant says (fail closed);
//   - a payload dbbat did read: checked exactly like the outer statement, so
//     `EXEC('SELECT 1')` and `PREPARE s FROM 'SELECT 1'` stay allowed under a
//     read_only grant and `EXEC('DELETE FROM t')` does not;
//   - a payload built at run time: refused only under read_only/block_ddl, and
//     named as its own cause. See RefusesOpaqueDynamicSQL.
func ValidateDynamicSQL(
	dyn DynamicSQL,
	readable bool,
	grant *store.Grant,
	check func(string) error,
) error {
	if !readable {
		// The two findings the caller has to be able to tell apart: text that
		// stopped mid-way (nothing vouches for what was never received) and a
		// dynamic-SQL form dbbat read and refused to unwrap further.
		if dyn.Unterminated {
			return ErrStatementNotFullyRead
		}

		return ErrDynamicSQLNotCheckable
	}

	for _, text := range dyn.Payloads {
		if err := check(text); err != nil {
			return err
		}
	}

	if dyn.Opaque && RefusesOpaqueDynamicSQL(grant) {
		return ErrDynamicSQLOpaque
	}

	return nil
}

// ValidateOracleQuery runs shared validation plus Oracle-specific blocked
// patterns, over the statement *and* over whatever it would run dynamically.
//
// The dynamic half is what makes the controls reach inside
// `BEGIN EXECUTE IMMEDIATE 'DELETE FROM t'; END;` — a statement whose first
// keyword is BEGIN, which the prefix-shaped classifiers read as neither a write
// nor DDL. Every one of the five Oracle statement-carrying paths goes through
// this function, which is why the check lives here and not in the proxy.
func ValidateOracleQuery(sql string, grant *store.Grant) error {
	// One normalisation, shared by the grant controls, the pattern list and the
	// dynamic-SQL scan — every pattern entry is multi-keyword and would otherwise
	// be walked through with an inline `/**/`.
	matchable := matchableSQL(sql, SyntaxOracle)

	if err := validateOracleStatement(matchable, grant); err != nil {
		return err
	}

	dyn, readable := oracleDynamicSQLAt(matchable)

	return ValidateDynamicSQL(dyn, readable, grant, func(text string) error {
		return validateOracleStatement(matchableSQL(text, SyntaxOracle), grant)
	})
}

// oracleLogonAlterSessionPrefix is what a logon AUTH_ALTER_SESSION value must
// open with, matched on the comment-stripped scratch copy.
var oracleLogonAlterSessionPrefix = regexp.MustCompile(`(?i)^\s*ALTER\s+SESSION\b`)

// ValidateOracleLogonAlterSession gates the statement an Oracle client asks the
// server to run while its session is being established — the AUTH_ALTER_SESSION
// value of the AUTH Phase 2 message, which Oracle executes as part of the logon
// and which therefore never reaches the mid-session gate.
//
// It gets exactly what a mid-session statement gets (ValidateOracleQuery: the
// outright blocks, `ALTER SESSION SET CONTAINER` included, on every grant, and
// the ALTER SESSION parameter allowlist under read_only/block_ddl), plus one
// rule of its own: the value must be a single `ALTER SESSION` statement. Every
// recorded client sends exactly that; anything else (another statement kind, a
// `;`-separated list) is refused rather than guessed at, since dbbat cannot know
// how the server would split it.
func ValidateOracleLogonAlterSession(sql string, grant *store.Grant) error {
	if strings.Contains(sql, ";") ||
		!oracleLogonAlterSessionPrefix.MatchString(matchableSQL(sql, SyntaxOracle)) {
		return ErrOracleLogonAlterSessionShape
	}

	return ValidateOracleQuery(sql, grant)
}

var (
	// oracleDictionaryVerb matches Oracle statements that rewrite the data
	// dictionary or the audit policy: DDL under Oracle's own documentation, and
	// led by none of the shared ddlKeywords. Oracle-only on purpose: ANALYZE is
	// run by PostgreSQL monitoring tools and LOCK is PostgreSQL's / MySQL's, where
	// the session pin (or its own rules) already answers.
	oracleDictionaryVerb = regexp.MustCompile(
		`(?i)^\s*(?:AUDIT|NOAUDIT|ANALYZE|ASSOCIATE\s+STATISTICS|DISASSOCIATE\s+STATISTICS)\b`)
	// oracleLockTable matches LOCK TABLE: not a write, but it blocks every writer
	// for the length of the transaction (PostgreSQL refuses it read-only too).
	oracleLockTable = regexp.MustCompile(`(?i)^\s*LOCK\s+TABLE\b`)
	// oraclePasswordChange matches Oracle's own password-change spelling, which
	// carries no PASSWORD token and so escapes isPasswordChangeQuery: `ALTER USER
	// u IDENTIFIED BY pw` (a user may change their own without the old one under
	// the default profile), `CREATE USER u IDENTIFIED BY pw`, and the
	// `IDENTIFIED EXTERNALLY|GLOBALLY` forms that change how the account
	// authenticates. Anchored on a statement start (first statement or after a
	// `;`), so a column named `identified` in a SELECT or an ALTER TABLE stays
	// allowed. The tail runs past `;` because a quoted user name may hold one: a
	// later statement naming `identified` is refused too, which fails closed.
	oraclePasswordChange = regexp.MustCompile(`(?is)(?:^|;)\s*(?:ALTER|CREATE)\s+USER\b.*\bIDENTIFIED\b`)
)

// validateOracleVerbs applies read_only and block_ddl to the Oracle verbs that
// the shared prefix lists do not know. Oracle has no session pin, so the text
// is the control.
func validateOracleVerbs(matchable string, grant *store.Grant) error {
	if oracleDictionaryVerb.MatchString(matchable) {
		if grant.IsReadOnly() {
			return ErrReadOnlyViolation
		}

		if grant.ShouldBlockDDL() {
			return ErrDDLBlocked
		}
	}

	if oracleLockTable.MatchString(matchable) && grant.IsReadOnly() {
		return ErrReadOnlyViolation
	}

	return nil
}

// validateOracleStatement is the controls and the pattern list over one
// already-normalised statement, with no unwrapping — applied to the statement a
// client sent and, unchanged, to the statement that statement would execute.
func validateOracleStatement(matchable string, grant *store.Grant) error {
	// Every dbbat session to a server shares one upstream account: changing
	// its password locks every other user out. Refused whatever the grant.
	if oraclePasswordChange.MatchString(matchable) {
		return ErrPasswordChangeBlocked
	}

	if err := validateQuery(matchable, SyntaxOracle, grant); err != nil {
		return err
	}

	if err := validateOracleVerbs(matchable, grant); err != nil {
		return err
	}

	if grant.IsReadOnly() {
		if err := validateOracleReadOnlyPLSQL(matchable); err != nil {
			return err
		}
	}

	// A called procedure can run DDL the text checks never see (the block form
	// `BEGIN p; END;` stays out of reach, as under read_only).
	if grant.ShouldBlockDDL() && startsWithKeyword(matchable, "CALL", SyntaxOracle) {
		return ErrDDLProcedureCall
	}

	for _, pattern := range oracleBlockedPatterns {
		if pattern.MatchString(matchable) {
			return ErrOraclePatternBlocked
		}
	}

	return nil
}

// ValidateMySQLQuery runs shared validation plus MySQL-specific blocked
// patterns, over the statement *and* over the text a `PREPARE <name> FROM
// '<literal>'` (or MariaDB's `EXECUTE IMMEDIATE '<literal>'`) would run.
//
// The `EXECUTE <name>` half of the pair carries no text at all and so cannot be
// answered here: it is session state, and lives in the MySQL proxy. See
// docs/mysql.md.
func ValidateMySQLQuery(sql string, grant *store.Grant) error {
	// SyntaxMySQL: `#` is a comment, `--` needs a space behind it, and
	// `/*! … */` is executed rather than ignored.
	matchable := matchableSQL(sql, SyntaxMySQL)

	if err := validateMySQLText(matchable, grant); err != nil {
		return err
	}

	if mysqlCompoundStatement.MatchString(matchable) {
		// A compound statement is not PREPARE/EXECUTE IMMEDIATE, and whatever
		// dynamic SQL it holds is inside it: validateMySQLText has answered it.
		return nil
	}

	prepared, readable := mysqlPreparedStatement(matchable)

	return ValidateDynamicSQL(prepared.Dynamic, readable, grant, func(text string) error {
		return validateMySQLText(matchableSQL(text, SyntaxMySQL), grant)
	})
}

// validateMySQLText is validateMySQLStatement plus the compound-statement rule,
// for the outer statement and for a PREPARE/EXECUTE IMMEDIATE payload alike.
func validateMySQLText(matchable string, grant *store.Grant) error {
	if err := validateMySQLStatement(matchable, grant); err != nil {
		return err
	}

	if mysqlCompoundStatement.MatchString(matchable) {
		return validateMySQLCompound(matchable, grant)
	}

	return nil
}

var (
	// mysqlReadOnlyBypass matches a statement that changes what a transaction
	// starts as: `READ WRITE` anywhere (START TRANSACTION / SET [SESSION]
	// TRANSACTION), or a SET naming the underlying variable (transaction_read_only
	// on MySQL 5.7.20+/8, tx_read_only on older MySQL and MariaDB, with or without
	// @@ and scope). Unanchored on purpose: a literal spelling these is refused
	// too, which fails closed. `READ ONLY` and `SELECT @@tx_read_only` stay allowed.
	mysqlReadOnlyBypass = regexp.MustCompile(
		`(?i)\bREAD\s+WRITE\b|\bSET\b[^;]*\b(?:transaction_read_only|tx_read_only)\b`)
	// mysqlProcedureCall matches CALL at the start of a statement, including
	// the second statement of a multi-statement text.
	mysqlProcedureCall = regexp.MustCompile(`(?i)(?:^|;)\s*CALL\b`)
	// mysqlPasswordChange matches MySQL/MariaDB's own password-change spelling,
	// which carries no PASSWORD token and so escapes isPasswordChangeQuery:
	// `ALTER USER CURRENT_USER() IDENTIFIED BY 'x'`, `ALTER USER u IDENTIFIED
	// WITH plugin BY|AS …`, `CREATE [OR REPLACE] USER … IDENTIFIED …` and the
	// legacy `GRANT … IDENTIFIED BY …`. A statement must start with one of these
	// prefixes (first statement or after a `;`), so a column named `identified`
	// in a SELECT or an ALTER TABLE stays allowed. The tail is unbounded rather
	// than stopped at `;`, because a quoted account name (`'a;b'@'%'`) may hold
	// one: a later statement naming `identified` is refused too, which fails
	// closed.
	mysqlPasswordChange = regexp.MustCompile(`(?is)(?:^|;)\s*` + mysqlPasswordChangeStatement)
	// mysqlStoredProgram matches a statement creating a stored program:
	// `CREATE [OR REPLACE] [DEFINER=…] [SQL SECURITY …] PROCEDURE|FUNCTION|
	// TRIGGER|EVENT`. Its body runs later (`CALL p()`, the trigger's event, the
	// event's schedule) and is not a statement start the anchored rules see, so
	// `CREATE PROCEDURE p() SHUTDOWN` would pass them. The words between CREATE
	// and the kind are not bounded (a quoted definer may hold anything), which
	// fails closed: any CREATE followed by one of these words is checked.
	mysqlStoredProgram = regexp.MustCompile(`(?is)(?:^|;)\s*CREATE\b.*?\b(?:PROCEDURE|FUNCTION|TRIGGER|EVENT)\b`)
	// mysqlBodyInstanceStop and mysqlBodyPasswordChange are the always-blocked
	// statement-start rules, unanchored, for a stored program body. A column
	// or a literal spelling `restart` in a body is refused too: fails closed.
	mysqlBodyInstanceStop   = regexp.MustCompile(`(?i)\b` + mysqlInstanceStop)
	mysqlBodyPasswordChange = regexp.MustCompile(`(?is)\b` + mysqlPasswordChangeStatement)

	// mysqlCompoundStatement matches a MariaDB compound statement: an anonymous
	// `BEGIN NOT ATOMIC … END` block, or a standalone IF, CASE, LOOP, WHILE,
	// REPEAT or FOR statement, optionally behind a label. MariaDB runs one as a
	// single statement in a single COM_QUERY — CLIENT_MULTI_STATEMENTS is not
	// involved — yet it carries any number of statements, none of which starts
	// the text. Every check here that reads how a statement starts (the DDL
	// prefixes, the CALL and SHUTDOWN anchors, the PREPARE/EXECUTE IMMEDIATE
	// reader) would see only the block's opening keyword.
	//
	// None of these keywords can open an ordinary statement (a plain `BEGIN` or
	// `BEGIN WORK` is START TRANSACTION and is not matched), so plain MySQL,
	// which has no anonymous compound statement and refuses these at parse,
	// loses nothing.
	mysqlCompoundStatement = regexp.MustCompile(
		"(?is)^\\s*(?:(?:[0-9a-z_$]+|`[^`]*`)\\s*:\\s*)?" +
			`(?:BEGIN\s+NOT\s+ATOMIC|IF|CASE|LOOP|WHILE|REPEAT|FOR)\b`)
)

// mysqlPasswordChangeStatement is the password-change statement of
// mysqlPasswordChange, without its statement-start anchor.
const mysqlPasswordChangeStatement = `(?:(?:ALTER|CREATE(?:\s+OR\s+REPLACE)?)\s+(?:USER|ROLE)|GRANT)\b.*\bIDENTIFIED\b`

// validateMySQLCompound is the answer for a MariaDB compound statement, which
// has already been through validateMySQLStatement as a whole.
//
// Under read_only, block_ddl or block_opaque_dynamic_sql it is refused: its
// inner statements are code dbbat cannot check one by one, exactly like a CALL
// or a PREPARE … FROM @v under those controls. Under any other grant it runs,
// but the always-blocked checks that are anchored at a statement start are run
// again over the whole block, unanchored (the stored-program body rules
// mysqlBodyPasswordChange and mysqlBodyInstanceStop), so the statements
// refused under every grant stay refused inside it.
func validateMySQLCompound(matchable string, grant *store.Grant) error {
	if RefusesOpaqueDynamicSQL(grant) {
		return ErrMySQLCompoundStatement
	}

	if mysqlBodyPasswordChange.MatchString(matchable) {
		return ErrPasswordChangeBlocked
	}

	if mysqlBodyInstanceStop.MatchString(matchable) {
		return ErrMySQLPatternBlocked
	}

	return nil
}

// validateMySQLStatement is the controls and the pattern list over one
// already-normalised statement, with no unwrapping.
func validateMySQLStatement(matchable string, grant *store.Grant) error {
	// Every dbbat session to a server shares one upstream account: changing
	// its password locks every other user out. Refused whatever the grant.
	if mysqlPasswordChange.MatchString(matchable) {
		return ErrPasswordChangeBlocked
	}

	// Every text check assumes the server's default lexing. The switch itself is
	// still lexed under the current, safe mode, so dbbat reads it correctly.
	if mysqlEntersUnsafeSQLMode(matchable) {
		return ErrMySQLUnsafeSQLMode
	}

	storedProgram := mysqlStoredProgram.MatchString(matchable)
	if storedProgram && mysqlBodyPasswordChange.MatchString(matchable) {
		return ErrPasswordChangeBlocked
	}

	if err := validateQuery(matchable, SyntaxMySQL, grant); err != nil {
		return err
	}

	if grant.IsReadOnly() {
		// The pin (SET SESSION TRANSACTION READ ONLY, issued by the proxy at
		// connect) is what refuses a write the text checks miss; these keep
		// the client from lifting it, and from running code dbbat cannot read.
		if mysqlReadOnlyBypass.MatchString(matchable) {
			return ErrReadOnlyPinBypass
		}

		if mysqlProcedureCall.MatchString(matchable) {
			return ErrReadOnlyProcedureCall
		}
	}

	// A procedure body can run DDL that the text checks never see.
	if grant.ShouldBlockDDL() && mysqlProcedureCall.MatchString(matchable) {
		return ErrDDLProcedureCall
	}

	for _, pattern := range mysqlBlockedPatterns {
		if pattern.MatchString(matchable) {
			return ErrMySQLPatternBlocked
		}
	}

	if storedProgram && mysqlBodyInstanceStop.MatchString(matchable) {
		return ErrMySQLPatternBlocked
	}

	return nil
}

// mongoCmdClass classifies a MongoDB command by the enforcement it needs.
type mongoCmdClass int

const (
	classUnknown mongoCmdClass = iota
	classRead
	classWrite
	classDDL
	classDiagnostic
	classBlocked
	classListDatabases
)

// Read commands (contract §2 command classification). aggregate is
// re-classified as a write when its pipeline contains $out or $merge.
var mongoReadCommands = map[string]bool{
	"find": true, "aggregate": true, "count": true, "distinct": true,
	"getMore": true, "killCursors": true, "listCollections": true,
	"listIndexes": true, "explain": true, "dbStats": true, "collStats": true,
}

// Write commands.
var mongoWriteCommands = map[string]bool{
	"insert": true, "update": true, "delete": true,
	"findAndModify": true, "findandmodify": true, "bulkWrite": true,
}

// DDL commands.
var mongoDDLCommands = map[string]bool{
	"create": true, "drop": true, "dropDatabase": true, "createIndexes": true,
	"dropIndexes": true, "collMod": true, "renameCollection": true, "convertToCapped": true,
}

// Diagnostics — allowed post-auth under every grant, on the granted database
// and on admin. Includes the set a real mongosh session emits on connect. Two
// of them are argument-checked (validateMongoDiagnostic): getLog only for
// startupWarnings, getParameter only for mongoDiagnosticParameters.
//
// saslStart / saslContinue are deliberately absent: before authentication the
// MongoDB proxy answers them itself (scram_server.go, auth.go), and after it
// they are refused (ErrMongoReauthNotSupported), never forwarded.
var mongoDiagnosticCommands = map[string]bool{
	"hello": true, "isMaster": true, "ismaster": true, "ping": true,
	"buildInfo": true, "buildinfo": true, "whatsmyuri": true,
	"connectionStatus": true, "getParameter": true, "getLog": true,
	"hostInfo": true, "atlasVersion": true, "endSessions": true,
}

// mongoReauthCommands are the SASL exchange commands, refused post-auth.
var mongoReauthCommands = map[string]bool{"saslStart": true, "saslContinue": true}

// mongoDiagnosticGetLogs are the getLog values allowed: what mongosh asks for
// on connect. "global" is mongod's recent log ring — every client, every
// database — the cross-database disclosure the $db policy refuses.
var mongoDiagnosticGetLogs = map[string]bool{"startupWarnings": true}

// mongoDiagnosticParameters are the getParameter names allowed: those mongosh,
// Compass and the drivers send. getParameter: "*" and allParameters are refused.
var mongoDiagnosticParameters = map[string]bool{
	"featureCompatibilityVersion": true,
	"authenticationMechanisms":    true,
	"enableTestCommands":          true,
}

// mongoGenericCommandFields are the fields any command body may carry besides
// its own arguments (session, API version, read/write concerns…). They are not
// parameter names for getParameter.
var mongoGenericCommandFields = map[string]bool{
	"lsid": true, "txnNumber": true, "autocommit": true, "startTransaction": true,
	"comment": true, "maxTimeMS": true, "apiVersion": true, "apiStrict": true,
	"apiDeprecationErrors": true, "readConcern": true, "writeConcern": true,
	"readPreference": true,
}

// Always-blocked commands (user/role management, cluster admin, RCE surface).
var mongoBlockedCommands = map[string]bool{
	"createUser": true, "updateUser": true, "dropUser": true,
	"dropAllUsersFromDatabase": true, "grantRolesToUser": true,
	"revokeRolesFromUser": true, "createRole": true, "updateRole": true,
	"dropRole": true, "shutdown": true, "replSetReconfig": true,
	"replSetStepDown": true, "setParameter": true,
	"setFeatureCompatibilityVersion": true, "eval": true, "fsync": true,
	"compact": true,
}

// classifyMongoCommand maps a command name (+ its scanned pipeline, for
// aggregate and explain) to a class.
func classifyMongoCommand(cmd string, scan mongoPipelineScan) mongoCmdClass {
	switch {
	case mongoBlockedCommands[cmd]:
		return classBlocked
	case cmd == "listDatabases":
		return classListDatabases
	case mongoDiagnosticCommands[cmd]:
		return classDiagnostic
	case mongoDDLCommands[cmd]:
		return classDDL
	case mongoWriteCommands[cmd]:
		return classWrite
	case mongoReadCommands[cmd]:
		// Not gated on cmd == "aggregate": `explain` wraps the aggregate's
		// pipeline in a nested command document, and the scan reaches into it.
		// Commands with no pipeline at all scan to nothing.
		if scan.writes {
			return classWrite
		}

		return classRead
	default:
		return classUnknown
	}
}

// mongoPipelineMaxDepth bounds the recursion into nested pipelines
// ($lookup/$unionWith/$facet, and the command an explain wraps) so a hostile
// document can't drive the scan into unbounded recursion. Exceeding it is a
// refusal, not a stop: see ErrMongoPipelineNotCheckable.
const mongoPipelineMaxDepth = 8

// bsonTypeAbsent is the zero bson.Type a Lookup miss returns. Any other type is
// a field that is present — malformed or not.
const bsonTypeAbsent bson.Type = 0

// mongoPipelineScan is the result of walking an aggregation pipeline: whether
// it writes ($out/$merge) and which databases its stages name explicitly, split
// by what the naming stage does.
type mongoPipelineScan struct {
	writes bool
	// writeTargets holds the non-empty `db` values found on $out/$merge; they
	// are checked as writes. readTargets holds the ones found on $lookup /
	// $graphLookup `from` and $unionWith `coll`. A stage that names no database
	// targets the command's own $db, which the $db check already covers.
	writeTargets []string
	readTargets  []string
}

// scanMongoPipeline walks a command body's `pipeline`, plus the nested command
// an `explain` wraps.
//
// It fails **closed**. Every path that cannot see the whole pipeline — the
// depth cap, an unparseable stage, a `pipeline` that is not an array — returns
// ErrMongoPipelineNotCheckable rather than reporting an empty scan. That
// direction is load-bearing twice over: the same walk is what sets `writes`, so
// a scan that quietly gave up would leave a $merge nested past the cap
// classified as a *read* and let it through a read_only grant. Falling back on
// the upstream refusing what dbbat could not read is exactly the posture the
// rest of this file exists to avoid.
//
// Nested pipelines ($lookup, $unionWith, $facet) are walked because MongoDB
// forbidding $out/$merge inside them is the upstream's validation, not dbbat's.
func scanMongoPipeline(body bson.Raw) (mongoPipelineScan, error) {
	var scan mongoPipelineScan

	err := scan.command(body, 0)

	return scan, err
}

// command scans one command document: its own `pipeline`, and recursively the
// command an `explain` wraps ({explain: {aggregate: …, pipeline: […]}}), which
// otherwise hides a pipeline from every check below.
func (p *mongoPipelineScan) command(body bson.Raw, depth int) error {
	if depth > mongoPipelineMaxDepth {
		return ErrMongoPipelineNotCheckable
	}

	if val := body.Lookup("pipeline"); val.Type != bsonTypeAbsent {
		pipeline, ok := val.ArrayOK()
		if !ok {
			return ErrMongoPipelineNotCheckable
		}

		if err := p.walk(pipeline, depth); err != nil {
			return err
		}
	}

	if val := body.Lookup("explain"); val.Type != bsonTypeAbsent {
		// `explain` is a document for the command form and a boolean/number when
		// it rides along as an option — only the former wraps a command.
		if inner, ok := val.DocumentOK(); ok {
			return p.command(inner, depth+1)
		}
	}

	return nil
}

// walk visits every stage of one pipeline level.
func (p *mongoPipelineScan) walk(pipeline bson.RawArray, depth int) error {
	if depth > mongoPipelineMaxDepth {
		return ErrMongoPipelineNotCheckable
	}

	stages, err := pipeline.Values()
	if err != nil {
		return ErrMongoPipelineNotCheckable
	}

	for _, stageVal := range stages {
		stage, ok := stageVal.DocumentOK()
		if !ok {
			return ErrMongoPipelineNotCheckable
		}

		elems, err := stage.Elements()
		if err != nil {
			return ErrMongoPipelineNotCheckable
		}

		for _, e := range elems {
			if err := p.stage(e.Key(), e.Value(), depth); err != nil {
				return err
			}
		}
	}

	return nil
}

// stage handles one pipeline stage: the two writing stages, the ones that name
// a source collection, and the ones that carry a sub-pipeline.
func (p *mongoPipelineScan) stage(key string, val bson.RawValue, depth int) error {
	switch key {
	case "$out":
		p.writes = true

		return p.addWriteTarget(mongoStageTargetDB(val, ""))
	case "$merge":
		p.writes = true

		return p.addWriteTarget(mongoStageTargetDB(val, "into"))
	case "$lookup", "$graphLookup":
		// `from` is either a collection name (same database) or {db, coll}. The
		// latter is a real cross-database *read*, which read_only does not stop.
		if err := p.addReadTarget(mongoStageTargetDB(val, "from")); err != nil {
			return err
		}

		return p.walkSubPipeline(val, depth)
	case "$unionWith":
		// Same shape, spelled `coll`.
		if err := p.addReadTarget(mongoStageTargetDB(val, "coll")); err != nil {
			return err
		}

		return p.walkSubPipeline(val, depth)
	case "$facet":
		return p.walkFacet(val, depth)
	}

	return nil
}

// walkSubPipeline descends into a $lookup / $unionWith sub-pipeline.
func (p *mongoPipelineScan) walkSubPipeline(val bson.RawValue, depth int) error {
	doc, ok := val.DocumentOK()
	if !ok {
		// The string shorthand ($unionWith: "coll") carries no sub-pipeline.
		return nil
	}

	sub := doc.Lookup("pipeline")
	if sub.Type == bsonTypeAbsent {
		return nil
	}

	arr, ok := sub.ArrayOK()
	if !ok {
		return ErrMongoPipelineNotCheckable
	}

	return p.walk(arr, depth+1)
}

// walkFacet descends into each of a $facet's named sub-pipelines.
func (p *mongoPipelineScan) walkFacet(val bson.RawValue, depth int) error {
	doc, ok := val.DocumentOK()
	if !ok {
		return ErrMongoPipelineNotCheckable
	}

	elems, err := doc.Elements()
	if err != nil {
		return ErrMongoPipelineNotCheckable
	}

	for _, e := range elems {
		arr, ok := e.Value().ArrayOK()
		if !ok {
			return ErrMongoPipelineNotCheckable
		}

		if err := p.walk(arr, depth+1); err != nil {
			return err
		}
	}

	return nil
}

func (p *mongoPipelineScan) addWriteTarget(dbName string, err error) error {
	if err != nil {
		return err
	}

	if dbName != "" {
		p.writeTargets = append(p.writeTargets, dbName)
	}

	return nil
}

func (p *mongoPipelineScan) addReadTarget(dbName string, err error) error {
	if err != nil {
		return err
	}

	if dbName != "" {
		p.readTargets = append(p.readTargets, dbName)
	}

	return nil
}

// mongoStageTargetDB reads the database a namespace-naming stage points at.
//
// Every one of them takes the same two shapes: a bare collection name (the
// command's own $db) or a {db, coll} document. field names the sub-field the
// namespace hides behind — "into" for $merge, "from" for $lookup, "coll" for
// $unionWith — or "" when the stage value *is* the namespace ($out).
func mongoStageTargetDB(val bson.RawValue, field string) (string, error) {
	if field != "" {
		doc, ok := val.DocumentOK()
		if !ok {
			// The string shorthand ($merge: "coll", $unionWith: "coll") names no
			// database. A non-document, non-string value is malformed.
			if _, isString := val.StringValueOK(); isString {
				return "", nil
			}

			return "", ErrMongoPipelineNotCheckable
		}

		inner := doc.Lookup(field)
		if inner.Type == bsonTypeAbsent {
			// $lookup may legitimately omit `from` (a $documents sub-pipeline).
			return "", nil
		}

		val = inner
	}

	if _, ok := val.StringValueOK(); ok {
		return "", nil // same database
	}

	doc, ok := val.DocumentOK()
	if !ok {
		return "", ErrMongoPipelineNotCheckable
	}

	name := doc.Lookup("db")
	if name.Type == bsonTypeAbsent {
		return "", nil // {coll: …} without a db is the command's own $db
	}

	dbName, ok := name.StringValueOK()
	if !ok {
		return "", ErrMongoPipelineNotCheckable
	}

	return dbName, nil
}

// ValidateMongoCommand enforces grant controls and the $db policy on a MongoDB
// command (contract §2). It operates on the command name and the kind-0 body.
// db is the session's resolved target database; grant carries the controls.
func ValidateMongoCommand(cmd, dbName string, body bson.Raw, db *store.Server, grant *store.Grant) error {
	// The pipeline is scanned first and once. It decides the class (a pipeline
	// that writes reclassifies a read command) *and* the databases the stages
	// name, so a scan dbbat could not complete has to refuse here — before any
	// grant control is consulted, because no grant can permit a command whose
	// effect could not be established.
	scan, err := scanMongoPipeline(body)
	if err != nil {
		return err
	}

	if mongoReauthCommands[cmd] {
		return ErrMongoReauthNotSupported
	}

	class := classifyMongoCommand(cmd, scan)

	switch class {
	case classBlocked:
		return ErrMongoCommandBlocked
	case classListDatabases:
		// Allowed, but the MongoDB proxy filters the reply's databases array down
		// to the grant's target database (result.go), so no cluster-wide
		// disclosure leaks. Runs against admin, so skip the $db policy below.
		return nil
	case classUnknown:
		// Default-deny so the allowlist is extended from real logs, never
		// silently punching a hole in read_only.
		return ErrMongoUnknownCommand
	case classDDL:
		if grant.IsReadOnly() {
			return ErrMongoReadOnly
		}

		if grant.ShouldBlockDDL() {
			return ErrMongoDDLBlocked
		}
	case classWrite:
		if grant.IsReadOnly() {
			return ErrMongoReadOnly
		}
	case classDiagnostic:
		if err := validateMongoDiagnostic(cmd, body); err != nil {
			return err
		}
	case classRead:
		// allowed; fall through to the $db check
	}

	if !mongoDatabaseAllowed(dbName, class, db) {
		return ErrMongoDatabaseBlocked
	}

	return validateMongoPipelineTargets(scan, db)
}

// validateMongoDiagnostic checks the arguments of the diagnostics whose answer
// can reach past the client's own connection. The others take no argument that
// matters and pass.
func validateMongoDiagnostic(cmd string, body bson.Raw) error {
	switch cmd {
	case "getLog":
		name, ok := body.Lookup("getLog").StringValueOK()
		if !ok || !mongoDiagnosticGetLogs[name] {
			return ErrMongoDiagnosticNotPermitted
		}
	case "getParameter":
		return validateMongoGetParameter(body)
	}

	return nil
}

// validateMongoGetParameter allows {getParameter: 1, <name>: 1, …} — or the
// document form {getParameter: {showDetails: …}, <name>: 1} — when every name
// is in mongoDiagnosticParameters. "*" and allParameters read every server
// parameter and are refused, and so is a getParameter that names none.
func validateMongoGetParameter(body bson.Raw) error {
	elems, err := body.Elements()
	if err != nil || len(elems) == 0 {
		return ErrMongoDiagnosticNotPermitted
	}

	head := elems[0].Value()

	if _, isString := head.StringValueOK(); isString {
		return ErrMongoDiagnosticNotPermitted // getParameter: "*"
	}

	if opts, isDoc := head.DocumentOK(); isDoc {
		if err := validateMongoGetParameterOptions(opts); err != nil {
			return err
		}
	}

	named := 0

	for _, e := range elems[1:] {
		key := e.Key()
		if strings.HasPrefix(key, "$") || mongoGenericCommandFields[key] {
			continue
		}

		if !mongoDiagnosticParameters[key] {
			return ErrMongoDiagnosticNotPermitted
		}

		named++
	}

	if named == 0 {
		return ErrMongoDiagnosticNotPermitted
	}

	return nil
}

// validateMongoGetParameterOptions checks the document form of getParameter.
// showDetails only adds detail to the parameters the command names, so it
// passes; allParameters reads every server parameter and passes only when it is
// off. Any other option (forIncrementalFeatureRollout, setAt, or one a later
// server adds) may widen the reply and is refused: the check fails closed.
func validateMongoGetParameterOptions(opts bson.Raw) error {
	elems, err := opts.Elements()
	if err != nil {
		return ErrMongoDiagnosticNotPermitted
	}

	for _, e := range elems {
		switch e.Key() {
		case "showDetails":
		case "allParameters":
			if !isFalsy(e.Value()) {
				return ErrMongoDiagnosticNotPermitted
			}
		default:
			return ErrMongoDiagnosticNotPermitted
		}
	}

	return nil
}

// isFalsy mirrors mongod's BSON truthiness and fails closed: only false, an
// int32 or int64 zero, a double exactly 0.0 (or -0.0) and null are off. Any
// other value counts as set — a non-zero double such as 0.5 is true for mongod
// even though it truncates to 0, and Decimal128 or any other type is treated as
// set rather than parsed.
func isFalsy(v bson.RawValue) bool {
	switch v.Type { //nolint:exhaustive // every other type counts as set (fail closed)
	case bson.TypeBoolean:
		return !v.Boolean()
	case bson.TypeInt32:
		return v.Int32() == 0
	case bson.TypeInt64:
		return v.Int64() == 0
	case bson.TypeDouble:
		return v.Double() == 0
	case bson.TypeNull:
		return true
	default:
		return false
	}
}

// validateMongoPipelineTargets holds every database a pipeline stage names to
// the same policy as the message's $db. Without it, a command whose $db is the
// granted database still reaches another one — the stage carries its own
// {db, coll}, which the $db check never sees, whether it writes there ($out,
// $merge) or reads from there ($lookup, $graphLookup, $unionWith). Independent
// of grant controls: a full-write grant is permission to write *here*, not
// anywhere, and read_only does not stop a cross-database read at all.
func validateMongoPipelineTargets(scan mongoPipelineScan, db *store.Server) error {
	// classWrite / classRead: neither is the diagnostics carve-out, so the
	// `admin` exemption never applies to a stage's target.
	for _, target := range scan.writeTargets {
		if !mongoDatabaseAllowed(target, classWrite, db) {
			return ErrMongoDatabaseBlocked
		}
	}

	for _, target := range scan.readTargets {
		if !mongoDatabaseAllowed(target, classRead, db) {
			return ErrMongoDatabaseBlocked
		}
	}

	return nil
}

// mongoDatabaseAllowed enforces the $db policy (contract §2): allow the
// configured database; allow admin only for diagnostics; deny local/config and
// anything else.
func mongoDatabaseAllowed(dbName string, class mongoCmdClass, db *store.Server) bool {
	switch dbName {
	case "":
		return true
	case "admin":
		return class == classDiagnostic
	case "$external":
		return false
	case "local", "config":
		return false
	}

	if db == nil {
		return false
	}

	return dbName == db.DatabaseName || dbName == db.Name
}
