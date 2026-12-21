package shared

import "strings"

// approvalPayloads returns the SQL a statement carries for the database to run
// later, which approval patterns must see as well as the outer text: the
// dynamic-SQL payloads the grant controls already decode (T-SQL EXEC and
// sp_executesql, Oracle EXECUTE IMMEDIATE and DBMS_SQL.PARSE, MySQL PREPARE,
// MySQL escapes undone), and the code of a PostgreSQL DO statement.
//
// readable is false when a payload was found but could not be read — a DO
// body that does not lex, or a DO code string dbbat does not decode (`E'…'` with
// backslash escapes, `U&'…'`, a continued literal). The caller holds such a
// statement: what it would run is unknown.
//
// Opaque dynamic SQL (`EXEC(@v)`) has no payload to return and is matched as
// the outer text only, as documented.
func approvalPayloads(sql string, dialect ApprovalDialect) ([]string, bool) {
	if !strings.ContainsAny(sql, "'\"$") {
		return nil, true
	}

	var (
		dyn DynamicSQL
		ok  bool
	)

	switch dialect {
	case ApprovalDialectMSSQL:
		dyn, ok = MSSQLDynamicSQL(sql)
	case ApprovalDialectOracle:
		dyn, ok = OracleDynamicSQL(sql)
	case ApprovalDialectMySQL:
		dyn, ok = MySQLDynamicSQL(sql)
	case ApprovalDialectPostgres:
		return postgresDOBodies(sql)
	case ApprovalDialectMongoDB:
		return nil, true
	}

	if !ok {
		// The grant controls refuse what they cannot read; the outer text
		// is still matched.
		return nil, true
	}

	return dyn.Payloads, true
}

// postgresDOBodies returns the comment-stripped code of every DO statement in
// a PostgreSQL text. It reports false when a DO statement's code cannot be
// read.
func postgresDOBodies(sql string) ([]string, bool) {
	var bodies []string

	for _, stmt := range SplitPostgresStatements(sql) {
		code, isDO, ok := postgresDOCode(stmt)
		if !isDO {
			continue
		}

		if !ok {
			return nil, false
		}

		body, err := stripSQLComments(code, SyntaxPostgres)
		if err != nil {
			return nil, false
		}

		bodies = append(bodies, body)
	}

	return bodies, true
}

// postgresDOCode reads `DO [LANGUAGE lang] code [LANGUAGE lang]` from one
// comment-stripped statement. isDO reports the statement is a DO; ok that its
// code string was decoded: a dollar quote, or a plain (or E) literal without
// backslash escapes and in a single segment. Anything else fails closed.
// It returns the code, isDO and ok, in that order.
func postgresDOCode(stmt string) (string, bool, bool) {
	s := strings.TrimSpace(stmt)
	if len(s) < 2 || !strings.EqualFold(s[:2], "DO") || (len(s) > 2 && isPGIdentByte(s[2])) {
		return "", false, false
	}

	i := skipSQLSpaces(s, 2)

	if hasKeywordAt(s, i, "LANGUAGE") {
		i = skipSQLSpaces(s, i+len("LANGUAGE"))
		i = skipPGLanguageName(s, i)
		i = skipSQLSpaces(s, i)
	}

	if i >= len(s) {
		return "", true, false
	}

	code, ok := pgCodeString(s, i)

	return code, true, ok
}

// pgCodeString decodes the string constant opening at i.
func pgCodeString(s string, i int) (string, bool) {
	if s[i] == '$' {
		tag := pgDollarTagLen(s, i)
		if tag == 0 {
			return "", false
		}

		end := strings.Index(s[i+tag:], s[i:i+tag])
		if end < 0 {
			return "", false
		}

		return s[i+tag : i+tag+end], true
	}

	escaped := false

	if (s[i] == 'E' || s[i] == 'e') && i+1 < len(s) && s[i+1] == '\'' {
		escaped = true
		i++
	}

	if s[i] != '\'' {
		return "", false
	}

	end, err := lexPostgresString(s, i, escaped)
	if err != nil {
		return "", false
	}

	inner := s[i+1 : end-1]
	if escaped && strings.Contains(inner, `\`) {
		return "", false
	}

	var b strings.Builder

	for j := 0; j < len(inner); j++ {
		if inner[j] != '\'' {
			b.WriteByte(inner[j])

			continue
		}

		if j+1 >= len(inner) || inner[j+1] != '\'' {
			// A lone quote: the literal continues into another segment.
			return "", false
		}

		b.WriteByte('\'')
		j++
	}

	return b.String(), true
}

// skipPGLanguageName skips a language name: an identifier or a quoted run.
func skipPGLanguageName(s string, i int) int {
	if i < len(s) && (s[i] == '\'' || s[i] == '"') {
		if end, ok := scanDelimitedRun(s, i, s[i]); ok {
			return end
		}

		return len(s)
	}

	for i < len(s) && isPGIdentByte(s[i]) {
		i++
	}

	return i
}

func skipSQLSpaces(s string, i int) int {
	for i < len(s) && isSQLSpace(s[i]) {
		i++
	}

	return i
}

// hasKeywordAt reports whether keyword (upper case) sits at i as a whole word.
func hasKeywordAt(s string, i int, keyword string) bool {
	end := i + len(keyword)

	return end <= len(s) && strings.EqualFold(s[i:end], keyword) && (end == len(s) || !isPGIdentByte(s[end]))
}
