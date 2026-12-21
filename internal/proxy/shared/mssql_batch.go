package shared

import (
	"strings"

	"github.com/fclairamb/dbbat/internal/store"
)

// mssqlBatchWriteKeywords are the writeKeywords that are reserved words in
// T-SQL. REPLACE is left out: it is MySQL's statement but SQL Server's string
// function, so `SELECT REPLACE(name, 'a', 'b')` must stay a read.
//
// The T-SQL-only additions are reserved too: DENY (the permission write next
// to GRANT/REVOKE), RESTORE and BACKUP (also refused whatever the grant, see
// mssqlBlockedPatterns; listed here so the controls name them too), and
// UPDATETEXT/WRITETEXT (in-place writes to text/ntext/image columns).
var mssqlBatchWriteKeywords = []string{
	"INSERT", "UPDATE", "DELETE", "DROP", "TRUNCATE",
	"CREATE", "ALTER", "GRANT", "REVOKE", "MERGE",
	"DENY", "RESTORE", "BACKUP", "UPDATETEXT", "WRITETEXT",
}

// mssqlBatchDDLKeywords are the ddlKeywords that are reserved words in T-SQL.
// RENAME, PURGE, FLASHBACK and COMMENT are left out: they are not T-SQL
// statements and not reserved, so `SELECT comment, rename FROM t` must stay a
// read.
//
// RESTORE replaces a whole database, so it counts as a schema change too.
var mssqlBatchDDLKeywords = []string{"CREATE", "ALTER", "DROP", "TRUNCATE", "RESTORE"}

// mssqlBlockedPatterns are refused whatever the grant, like
// oracleBlockedPatterns and mysqlBlockedPatterns. They are reserved keywords
// matched with the batch scanner rather than regexps, so a literal, a comment
// or a bracketed identifier naming them stays a read.
//
//   - RESTORE: `RESTORE DATABASE … WITH REPLACE` swaps out the database a
//     grant is scoped to.
//   - BACKUP: `BACKUP DATABASE … TO DISK/URL` copies a whole database, any
//     database of the instance by name, to a place the server writes to. The
//     data never crosses dbbat: no byte quota counts it and nothing captures it.
var mssqlBlockedPatterns = []string{"BACKUP", "RESTORE"}

// mssqlBlockedStatements are refused whatever the grant too, but only where a
// statement starts (see mssqlAtStatementStart) or right behind AS, so
// `SELECT shutdown FROM t` stays a read while `CREATE PROCEDURE p AS SHUTDOWN`
// (a body a later `EXEC p` runs) does not pass. They act on the whole instance, not on the database a grant
// is scoped to, when the shared upstream login holds the server permission:
//
//   - SHUTDOWN stops the instance for every session.
//   - RECONFIGURE applies pending sp_configure changes instance-wide.
var mssqlBlockedStatements = []string{"SHUTDOWN", "RECONFIGURE"}

// mssqlReadDBCCCommands are the DBCC subcommands that only read, allowed under
// read_only and block_ddl. `DBCC SQLPERF(…, CLEAR)` resets instance-wide
// statistics and is not one of them (see sqlperfClears). Every other DBCC (SHRINKDATABASE, CHECKDB … REPAIR,
// FREEPROCCACHE, DROPCLEANBUFFERS, TRACEON …) is refused under those grants.
var mssqlReadDBCCCommands = []string{"SHOW_STATISTICS", "USEROPTIONS", "SQLPERF", "INPUTBUFFER", "OPENTRAN"}

// mssqlOperandKeywords are words after which a word is an operand, a name or
// an alias rather than the start of a statement. Each must never end a
// statement itself: ON (`SET NOCOUNT ON`), NULL (`IS NULL`), OUTPUT, VALUES
// (`DEFAULT VALUES`), UPDATE (`FOR UPDATE`) and RETURN can, so they are left
// out and a verb behind them counts. See mssqlAtStatementStart.
var mssqlOperandKeywords = []string{
	"SELECT", "DISTINCT", "AS", "FROM", "JOIN", "APPLY", "BY", "WHERE", "HAVING",
	"AND", "OR", "NOT", "IN", "IS", "LIKE", "BETWEEN", "CASE", "WHEN", "THEN",
	"INTO", "TABLE", "VIEW", "PROCEDURE", "PROC", "FUNCTION", "SET", "EXEC",
	"EXECUTE", "DECLARE", "PRINT", "GOTO", "WITH", "USE", "DATABASE", "SCHEMA",
	"INDEX", "TYPE",
}

// mssqlTriggerToggleKeywords start `ENABLE TRIGGER` / `DISABLE TRIGGER`.
// Neither is reserved, so they only count followed by the reserved TRIGGER.
var mssqlTriggerToggleKeywords = []string{"ENABLE", "DISABLE"}

// ValidateMSSQLBatch applies read_only and block_ddl to every statement of a
// T-SQL batch, not only to its first one.
//
// ValidateQuery reads the leading keyword, but a batch is genuinely
// multi-statement and needs no separator: `SELECT 1` ⏎ `DELETE FROM t` is one
// ordinary SQLBatch, and SQL Server has no session read-only mode dbbat could
// pin behind the text. So the whole batch is scanned for the keywords, the way
// MSSQLUseTargets scans it for USE. That is only sound because every keyword
// here is reserved in T-SQL and cannot be a bare identifier; literals, quoted
// and bracketed identifiers, variables (`@delete`), temp objects (`#update`)
// and qualified names (`t.delete`) are stepped over. A quoted run left open
// fails closed.
//
// Ahead of the controls, and whatever the grant, it refuses a password change
// anywhere in the batch (see mssqlBatchChangesPassword) and the statements of
// mssqlBlockedPatterns.
func ValidateMSSQLBatch(sql string, grant *store.Grant) error {
	matchable := matchableSQL(sql, SyntaxMSSQL)

	// Every dbbat session to a server shares one upstream login: changing its
	// password locks every other user out.
	if mssqlBatchChangesPassword(matchable) {
		return ErrPasswordChangeBlocked
	}

	// Not fail-closed on an open literal, like the password scan: that would
	// refuse a mistyped read under a full-write grant. The text past it is a
	// syntax error to the server, and a restricting grant still fails closed
	// below.
	if mssqlBatchScan(matchable, false, mssqlKeywordMatcher(mssqlBlockedPatterns)) {
		return ErrMSSQLPatternBlocked
	}

	if mssqlBatchScan(matchable, false, mssqlStatementMatcher(mssqlBlockedStatements)) {
		return ErrMSSQLPatternBlocked
	}

	if !grant.IsReadOnly() && !grant.ShouldBlockDDL() {
		return nil
	}

	// SELECT … INTO <table> creates a table and fills it, with no keyword above
	// in it. See selectsIntoTable.
	selectInto := selectsIntoTable(matchable, SyntaxMSSQL)

	// ENABLE/DISABLE TRIGGER changes the schema (it can switch off an audit
	// trigger) and leads with no keyword above.
	togglesTrigger := mssqlBatchTogglesTrigger(matchable)

	// DBCC is an instance tool: SHRINKDATABASE, FREEPROCCACHE, CHECKDB with
	// REPAIR and the like change the server, a handful only read.
	adminDBCC := mssqlBatchRunsAdminDBCC(matchable)

	if grant.IsReadOnly() &&
		(selectInto || togglesTrigger || adminDBCC || mssqlBatchHasKeyword(matchable, mssqlBatchWriteKeywords)) {
		return ErrReadOnlyViolation
	}

	if grant.ShouldBlockDDL() &&
		(selectInto || togglesTrigger || adminDBCC || mssqlBatchHasKeyword(matchable, mssqlBatchDDLKeywords)) {
		return ErrDDLBlocked
	}

	return nil
}

// mssqlBatchHasKeyword reports whether any of keywords occurs in a
// comment-normalized T-SQL batch as a bare word. It fails closed: a literal or
// bracketed identifier left open reports true.
func mssqlBatchHasKeyword(s string, keywords []string) bool {
	return mssqlBatchScan(s, true, mssqlKeywordMatcher(keywords))
}

// mssqlKeywordMatcher matches any of keywords as a bare word, `MERGE JOIN` /
// `MERGE UNION` hints excepted.
func mssqlKeywordMatcher(keywords []string) func(p *useScanner) bool {
	return func(p *useScanner) bool {
		for _, kw := range keywords {
			if !p.keyword(kw) {
				continue
			}

			if kw == "MERGE" && p.mergeIsJoinHint() {
				return false
			}

			return true
		}

		return false
	}
}

// mssqlBatchTogglesTrigger reports whether a comment-normalized T-SQL batch
// holds `ENABLE TRIGGER` or `DISABLE TRIGGER` as bare words. ENABLE and DISABLE
// are not reserved, so `SELECT disable, [trigger] FROM t` stays a read; TRIGGER
// is, so a bare one after them is the statement. Fails closed like
// mssqlBatchHasKeyword.
func mssqlBatchTogglesTrigger(s string) bool {
	return mssqlBatchScan(s, true, func(p *useScanner) bool {
		for _, kw := range mssqlTriggerToggleKeywords {
			if p.keyword(kw) {
				p.spaces()

				return p.keyword("TRIGGER")
			}
		}

		return false
	})
}

// mssqlStatementMatcher matches any of keywords as a bare word where a
// statement starts. The keywords are verbs that are not keywords anywhere
// else in a statement, so this tells `SHUTDOWN` from a column named shutdown.
//
// Behind AS counts as a statement start too. mssqlAtStatementStart reads a
// word after AS as an alias, but AS also closes the header of a stored
// program (`CREATE PROCEDURE p AS SHUTDOWN`, `CREATE TRIGGER tr ON DATABASE
// FOR CREATE_TABLE AS RECONFIGURE`), whose body runs later on `EXEC p` or the
// event. The keywords are reserved, so `SELECT 1 AS SHUTDOWN` is not valid
// T-SQL and no alias is lost.
func mssqlStatementMatcher(keywords []string) func(p *useScanner) bool {
	return func(p *useScanner) bool {
		if !mssqlAtStatementStart(p.s, p.i) && !strings.EqualFold(mssqlWordBefore(p.s, p.i), "AS") {
			return false
		}

		for _, kw := range keywords {
			if p.keyword(kw) {
				return true
			}
		}

		return false
	}
}

// mssqlBatchRunsAdminDBCC reports whether a comment-normalized T-SQL batch
// runs a DBCC subcommand outside mssqlReadDBCCCommands. Fails closed like
// mssqlBatchHasKeyword.
func mssqlBatchRunsAdminDBCC(s string) bool {
	return mssqlBatchScan(s, true, func(p *useScanner) bool {
		if !mssqlAtStatementStart(p.s, p.i) || !p.keyword("DBCC") {
			return false
		}

		p.spaces()

		for _, cmd := range mssqlReadDBCCCommands {
			if p.keyword(cmd) {
				return cmd == "SQLPERF" && p.sqlperfClears()
			}
		}

		return true
	})
}

// sqlperfClears reports whether the argument list at the scanner's position
// (behind `DBCC SQLPERF`) holds a bare CLEAR: `DBCC SQLPERF('sys.dm_os_wait_stats',
// CLEAR)` resets instance-wide wait statistics. Literals are stepped over; one
// left open fails closed.
func (p *useScanner) sqlperfClears() bool {
	p.spaces()

	if p.eof() || p.s[p.i] != '(' {
		return false
	}

	for p.i++; !p.eof(); {
		if end, isRun, ok := scanVerbatimRun(p.s, p.i, p.syntax); isRun {
			if !ok {
				return true
			}

			p.i = end

			continue
		}

		if p.s[p.i] == ')' {
			return false
		}

		if !isUseNameByte(p.s[p.i-1], p.syntax) && p.keyword("CLEAR") {
			return true
		}

		p.i++
	}

	return false
}

// mssqlAtStatementStart reports whether a statement can start at position i
// of a comment-normalized T-SQL batch. T-SQL needs no separator, so a
// statement starts at the start of the batch, after `;`, after BEGIN, END,
// ELSE, TRY or CATCH, after the `)` of an IF condition, and right behind the
// end of another statement. The last one cannot be told from an alias, so
// the test is the other way round: i is not a statement start only behind an
// operator, a `,`, a `(`, or a word that expects an operand or a name
// (mssqlOperandKeywords). Anything else fails closed: `SELECT 1 shutdown` is
// read as two statements, which is what SQL Server, where these verbs are
// reserved, does too.
func mssqlAtStatementStart(s string, i int) bool {
	j := i
	for j > 0 && isSQLSpace(s[j-1]) {
		j--
	}

	if j == 0 {
		return true
	}

	switch s[j-1] {
	case ',', '(', '=', '<', '>', '+', '-', '*', '/', '%', '&', '|', '^', '~', '!':
		return false
	}

	word := mssqlWordBefore(s, i)
	if word == "" {
		// Not a word (`;`, `)`, a literal or a bracketed name), or a name part.
		return true
	}

	for _, kw := range mssqlOperandKeywords {
		if strings.EqualFold(word, kw) {
			return false
		}
	}

	return true
}

// mssqlWordBefore returns the bare word right behind position i of a
// comment-normalized T-SQL batch, blanks skipped, or "" when what precedes is
// not a bare word: punctuation, a literal, a bracketed name, or the part of a
// qualified name (`t.as`).
func mssqlWordBefore(s string, i int) string {
	end := i
	for end > 0 && isSQLSpace(s[end-1]) {
		end--
	}

	j := end
	for j > 0 && isUseNameByte(s[j-1], SyntaxMSSQL) {
		j--
	}

	if j == end || (j > 0 && s[j-1] == '.') {
		return ""
	}

	return s[j:end]
}

// mssqlBatchScan walks a comment-normalized T-SQL batch, stepping over
// literals, quoted and bracketed identifiers (all verbatim runs in T-SQL, see
// scanVerbatimRun), and words that continue a name
// (`@x`, `#x`, `t.x`), and calls match at every other position. match either
// reports true, which ends the scan, or returns false; it may advance the
// scanner. A literal or bracketed identifier left open reports openRun.
func mssqlBatchScan(s string, openRun bool, match func(p *useScanner) bool) bool {
	p := &useScanner{s: s, syntax: SyntaxMSSQL}

	for !p.eof() {
		if end, isRun, ok := scanVerbatimRun(p.s, p.i, p.syntax); isRun {
			if !ok {
				return openRun
			}

			p.i = end

			continue
		}

		if p.i > 0 {
			if prev := p.s[p.i-1]; isUseNameByte(prev, p.syntax) || prev == '.' {
				p.i++

				continue
			}
		}

		start := p.i
		if match(p) {
			return true
		}

		if p.i == start {
			p.i++
		}
	}

	return false
}

// mssqlBatchChangesPassword reports whether a comment-normalized T-SQL batch
// holds a statement that sets a password: `ALTER LOGIN … WITH PASSWORD`,
// `CREATE LOGIN … WITH PASSWORD`, and the contained-database spellings
// `ALTER USER … WITH PASSWORD` / `CREATE USER … WITH PASSWORD`.
//
// It walks the batch the way mssqlBatchHasKeyword does: a bare ALTER or CREATE
// followed by LOGIN or USER arms it, a `;` or the next bare ALTER/CREATE
// re-decides, and a bare PASSWORD while armed is the finding. OLD_PASSWORD,
// `[password]`, `@password` and `'PASSWORD'` are stepped over. T-SQL needs no
// separator, so a later statement of the batch naming a bare `password` column
// behind an armed ALTER LOGIN is refused too: that fails closed. A literal or
// bracketed identifier left open while armed reports true.
func mssqlBatchChangesPassword(s string) bool {
	p := &useScanner{s: s, syntax: SyntaxMSSQL}
	armed := false

	for !p.eof() {
		if end, isRun, ok := scanVerbatimRun(p.s, p.i, p.syntax); isRun {
			if !ok {
				return armed
			}

			p.i = end

			continue
		}

		if p.s[p.i] == '[' {
			end, ok := p.bracketEnd()
			if !ok {
				return armed
			}

			p.i = end

			continue
		}

		if p.s[p.i] == ';' {
			armed = false
			p.i++

			continue
		}

		if p.i > 0 {
			if prev := p.s[p.i-1]; isUseNameByte(prev, p.syntax) || prev == '.' {
				p.i++

				continue
			}
		}

		if p.keyword("ALTER") || p.keyword("CREATE") {
			p.spaces()
			armed = p.keyword("LOGIN") || p.keyword("USER")

			continue
		}

		if armed && p.keyword("PASSWORD") {
			return true
		}

		p.i++
	}

	return false
}

// mergeIsJoinHint reports whether the MERGE just consumed is a join or union
// hint (`INNER MERGE JOIN`, `OPTION (MERGE JOIN)`, `OPTION (MERGE UNION)`)
// rather than the MERGE statement. It leaves the scanner after MERGE.
func (p *useScanner) mergeIsJoinHint() bool {
	saved := p.i
	defer func() { p.i = saved }()

	p.spaces()

	return p.keyword("JOIN") || p.keyword("UNION")
}
