package shared

import (
	"regexp"
	"strings"
)

// mysqlSafeSQLModes are the sql_mode values that leave the server's lexing of
// quotes and statements as dbbat reads it. It is an allowlist: a mode missing
// here, including one a future server adds, is refused.
//
// Left out on purpose:
//   - NO_BACKSLASH_ESCAPES: a backslash no longer escapes inside a literal.
//   - ANSI_QUOTES: `"` opens an identifier, where a backslash does not escape.
//   - ANSI, ORACLE, MSSQL, DB2, MAXDB, POSTGRESQL: they include ANSI_QUOTES, and
//     ORACLE enables MariaDB's anonymous PL/SQL blocks.
var mysqlSafeSQLModes = map[string]bool{
	"":                           true,
	"ALLOW_INVALID_DATES":        true,
	"EMPTY_STRING_IS_NULL":       true,
	"ERROR_FOR_DIVISION_BY_ZERO": true,
	"HIGH_NOT_PRECEDENCE":        true,
	"IGNORE_SPACE":               true,
	"NO_AUTO_CREATE_USER":        true,
	"NO_AUTO_VALUE_ON_ZERO":      true,
	"NO_DIR_IN_CREATE":           true,
	"NO_ENGINE_SUBSTITUTION":     true,
	"NO_FIELD_OPTIONS":           true,
	"NO_KEY_OPTIONS":             true,
	"NO_TABLE_OPTIONS":           true,
	"NO_UNSIGNED_SUBTRACTION":    true,
	"NO_ZERO_DATE":               true,
	"NO_ZERO_IN_DATE":            true,
	"ONLY_FULL_GROUP_BY":         true,
	"PAD_CHAR_TO_FULL_LENGTH":    true,
	"PIPES_AS_CONCAT":            true,
	"REAL_AS_FLOAT":              true,
	"SIMULTANEOUS_ASSIGNMENT":    true,
	"STRICT_ALL_TABLES":          true,
	"STRICT_TRANS_TABLES":        true,
	"TIME_ROUND_FRACTIONAL":      true,
	"TIME_TRUNCATE_FRACTIONAL":   true,
	"TRADITIONAL":                true,
}

// mysqlSetsSQLMode is the cheap precondition of the scan: nothing assigns the
// variable without both words. It also keeps a comparison in a SELECT
// (`WHERE sql_mode = @x`) out of it.
var mysqlSetsSQLMode = regexp.MustCompile(`(?is)\bSET\b.*\bsql_mode\b`)

// mysqlEntersUnsafeSQLMode reports whether a statement assigns sql_mode a value
// dbbat cannot prove safe. Every text control assumes the server's default
// lexing; under another one the two disagree about where a literal ends, and a
// single statement can hide a clause from all of them.
//
// matchable is the comment-normalized copy. A statement that cannot be read
// whole is refused when it may assign the variable. A column named sql_mode in
// an UPDATE's SET list is held to the same rule, which fails closed.
func mysqlEntersUnsafeSQLMode(matchable string) bool {
	if !mysqlSetsSQLMode.MatchString(matchable) {
		return false
	}

	if CheckSQLReadable(matchable, SyntaxMySQL) != nil {
		return true
	}

	p := &useScanner{s: matchable, syntax: SyntaxMySQL}

	for !p.eof() {
		if p.sqlModeName() {
			p.spaces()

			if (p.symbol("=") || p.symbol(":=")) && !p.safeSQLModeAssignment() {
				return true
			}

			continue
		}

		// Step over quoted runs whole: a literal mentioning sql_mode is no
		// assignment.
		if end, isRun, ok := scanVerbatimRun(p.s, p.i, p.syntax); isRun {
			if !ok {
				return true
			}

			p.i = end

			continue
		}

		p.i++
	}

	return false
}

// sqlModeName consumes the last part of a reference to the variable, bare or
// backticked, whatever scope precedes it. `@sql_mode`, a user variable, is not
// one; `@@sql_mode` is.
func (p *useScanner) sqlModeName() bool {
	if p.i > 0 {
		prev := p.s[p.i-1]
		if isUseNameByte(prev, p.syntax) || (prev == '@' && (p.i < 2 || p.s[p.i-2] != '@')) {
			return false
		}
	}

	return p.symbol("`sql_mode`") || p.keyword("sql_mode")
}

// symbol consumes s at the scanner's position, case-insensitively.
func (p *useScanner) symbol(s string) bool {
	end := p.i + len(s)
	if end > len(p.s) || !strings.EqualFold(p.s[p.i:end], s) {
		return false
	}

	p.i = end

	return true
}

// safeSQLModeAssignment reads the assigned value and what follows it. The value
// must be the whole expression: the server glues adjacent literals together, so
// a safe first one proves nothing.
func (p *useScanner) safeSQLModeAssignment() bool {
	if !p.safeSQLModeValue() {
		return false
	}

	p.spaces()

	// FOR ends the assignments of MariaDB's `SET STATEMENT … FOR <statement>`.
	return p.eof() || p.s[p.i] == ',' || p.s[p.i] == ';' || p.keyword("FOR")
}

// safeSQLModeValue consumes a literal list of safe modes, the session's current
// mode, or a CONCAT of those. Joining safe parts cannot spell an unsafe mode:
// each part holds only whole safe names, and no two of them join into one.
func (p *useScanner) safeSQLModeValue() bool {
	p.spaces()

	if p.eof() {
		return false
	}

	if p.s[p.i] == '\'' || p.s[p.i] == '"' {
		return p.safeSQLModeLiteral()
	}

	for _, current := range []string{"@@sql_mode", "@@session.sql_mode", "@@local.sql_mode"} {
		if p.keyword(current) {
			return true
		}
	}

	if !p.keyword("CONCAT") {
		return false
	}

	p.spaces()

	if !p.symbol("(") {
		return false
	}

	for {
		if !p.safeSQLModeValue() {
			return false
		}

		p.spaces()

		if p.symbol(")") {
			return true
		}

		if !p.symbol(",") {
			return false
		}
	}
}

// safeSQLModeLiteral consumes a string literal and checks every mode it lists.
// An escape inside it (`'ANSI\_QUOTES'`) is left undecoded, so it matches no
// safe name and is refused.
func (p *useScanner) safeSQLModeLiteral() bool {
	end, isRun, ok := scanVerbatimRun(p.s, p.i, p.syntax)
	if !isRun || !ok {
		return false
	}

	list := p.s[p.i+1 : end-1]
	p.i = end

	for mode := range strings.SplitSeq(list, ",") {
		if !mysqlSafeSQLModes[strings.ToUpper(strings.TrimSpace(mode))] {
			return false
		}
	}

	return true
}
