package shared

import "strings"

// SplitPostgresStatements splits a simple-query string into its statements on
// every `;` that sits outside a comment, a quoted literal or identifier, an
// E-string and a dollar-quoted body. Comments are normalized first, and runs
// are read by the same PostgreSQL lexer (lexPostgresRun) as the normalizer, so
// the two can never disagree on where a literal ends. Blank parts are dropped.
//
// It never fails: a run it cannot read swallows the rest of the string into the
// last part. A proxy enforcing a text control has already refused such a
// statement (CheckSQLReadable).
func SplitPostgresStatements(sql string) []string {
	s := matchableSQL(sql, SyntaxPostgres)

	var (
		parts []string
		start int
	)

	flush := func(end int) {
		if part := strings.TrimSpace(s[start:end]); part != "" {
			parts = append(parts, part)
		}
	}

	for i := 0; i < len(s); {
		if end, isRun, err := lexPostgresRun(s, i); isRun {
			if err != nil {
				break
			}

			i = end

			continue
		}

		if s[i] == ';' {
			flush(i)

			start = i + 1
		}

		i++
	}

	flush(len(s))

	return parts
}

// IsPostgresTxEnd reports whether one statement ends the current transaction:
// COMMIT, END, ABORT or ROLLBACK. ROLLBACK TO SAVEPOINT (and the PREPARED
// forms) leave the transaction running and do not count.
func IsPostgresTxEnd(stmt string) bool {
	fields := strings.Fields(strings.ToUpper(matchableSQL(stmt, SyntaxPostgres)))
	if len(fields) == 0 {
		return false
	}

	switch fields[0] {
	case "COMMIT", "END", "ABORT", "ROLLBACK":
	default:
		return false
	}

	if len(fields) > 1 && (fields[1] == "TO" || fields[1] == "PREPARED" || fields[1] == "SAVEPOINT") {
		return false
	}

	return true
}
