package shared

import (
	"regexp"
	"strings"
)

// SQL comments are not a formatting detail for the validators: every check in
// validation.go is regex- or prefix-shaped, and the database ignores a comment
// wherever whitespace is allowed. `ALTER/**/SESSION SET CONTAINER=PDB2` is the
// same statement to Oracle as `ALTER SESSION SET CONTAINER=PDB2`, so an
// outright block that only matches the second is not an outright block.
//
// The fix is a **scratch copy**: matchableSQL returns a normalised string that
// only ever reaches the matchers. The statement relayed upstream stays
// byte-identical — optimizer hints (`/*+ INDEX(t i) */`) are comments too, and
// rewriting them would silently change query plans on real workloads. Nothing
// here returns anything a proxy sends to a database.

// SQLSyntax selects which comment and literal forms the normaliser
// recognizes. Each proxy passes its own: there is deliberately no default, so a
// caller that forgot to say which server it speaks to is a compile error rather
// than a silent fallback to another server's lexer. Where dbbat reads a string
// and the server reads a comment opener (or the reverse), real statements drop
// out of the scratch copy while the server still runs them.
type SQLSyntax int

const (
	// SyntaxOracle is Oracle: non-nesting `/* … */` and `-- …` comments, `'…'`
	// literals with `''` escaping, `"…"` quoted identifiers, and the `q'[…]'`
	// quote operator.
	SyntaxOracle SQLSyntax = iota
	// SyntaxPostgres is PostgreSQL: `/* … */` comments nest, `--` ends at `\n`
	// or `\r`, dollar-quoted strings (`$$…$$`, `$tag$…$tag$`) are opaque,
	// `E'…'` honours backslash escapes, and a plain `'…'` literal whose end
	// depends on standard_conforming_strings is ambiguous (fails closed).
	SyntaxPostgres
	// SyntaxMSSQL is SQL Server: `/* … */` comments nest, `[…]` identifiers
	// (with `]]` escaping) are opaque, and a `--` comment holding a bare `\r` is
	// ambiguous (fails closed).
	SyntaxMSSQL
	// SyntaxMySQL is the MySQL/MariaDB dialect: `# …` is also a comment, `--`
	// only introduces one when followed by whitespace, `\` escapes inside a
	// quoted run, backticks quote identifiers, and `/*! … */` is an *executable*
	// comment whose body must stay visible to the matchers.
	SyntaxMySQL
)

// commentIntroducers are the only bytes that can start a comment in any
// dialect. The overwhelmingly common statement contains none of them, so a
// single ContainsAny pass buys the whole normalisation away — this code runs on
// every statement on all five protocols. A dollar quote or a bracketed
// identifier cannot hide a comment opener when there is none to hide, so the
// fast path holds for PostgreSQL and SQL Server too.
const commentIntroducers = "/-#"

// lexOpeners are the bytes that can open anything the lexer can fail on: a
// comment, a quoted run, a dollar quote, a bracketed identifier. A statement
// holding none of them is readable by construction.
const lexOpeners = commentIntroducers + "'\"`$["

// CheckSQLReadable reports whether sql lexes, under syntax, to its end with a
// single meaning. It returns ErrStatementNotFullyRead when a quoted run, a
// dollar quote, a bracketed identifier or a nesting comment is left open, and
// ErrStatementAmbiguous when where a run ends depends on session state dbbat
// does not track (PostgreSQL's standard_conforming_strings, SQL Server's
// reading of a bare carriage return in a `--` comment).
//
// A proxy calls it ahead of its text controls whenever the grant carries a
// statement control or an approval pattern, and refuses the statement on an
// error: the matchers would otherwise run against the raw text, which is
// exactly what a comment-based evasion relies on. Under a grant with neither,
// nothing is matched and the statement is forwarded (and logged) as is.
func CheckSQLReadable(sql string, syntax SQLSyntax) error {
	if !strings.ContainsAny(sql, lexOpeners) {
		return nil
	}

	_, err := stripSQLComments(sql, syntax)

	return err
}

// matchableSQL returns the scratch copy the validators match against: every
// comment replaced by a single space, every literal preserved verbatim.
//
// A single space rather than the empty string, because `ALTER/**/SESSION` must
// normalise to `ALTER SESSION` (which matches) and not to `ALTERSESSION` (which
// would escape again).
//
// When the scanner cannot make sense of the input — an unterminated literal, an
// ambiguous one — it hands back the raw statement so the matchers run against
// something rather than nothing. That is not where the fail-closed answer
// lives: the raw text is exactly what a comment-based evasion relies on, so a
// proxy whose grant carries a text control refuses such a statement up front
// (CheckSQLReadable) and never gets here with it.
func matchableSQL(sql string, syntax SQLSyntax) string {
	if !strings.ContainsAny(sql, commentIntroducers) {
		return sql
	}

	stripped, err := stripSQLComments(sql, syntax)
	if err != nil {
		return sql
	}

	return stripped
}

// MatchesNormalizedSQL reports whether pattern matches sql's comment-normalized
// form under syntax. It exists for the protocol-local checks that sit alongside
// a ValidateQuery call — PostgreSQL's read-only-bypass list, SQL Server's bulk
// copy pattern — which are regex-shaped in exactly the same way and were
// evadable in exactly the same way.
//
// Only the boolean escapes: the normalized string is never handed back, so no
// caller can relay it by accident.
func MatchesNormalizedSQL(sql string, syntax SQLSyntax, pattern *regexp.Regexp) bool {
	return pattern.MatchString(matchableSQL(sql, syntax))
}

// MatchesAnyNormalizedSQL is MatchesNormalizedSQL over a list, normalizing once
// rather than once per pattern.
func MatchesAnyNormalizedSQL(sql string, syntax SQLSyntax, patterns []*regexp.Regexp) bool {
	matchable := matchableSQL(sql, syntax)

	for _, pattern := range patterns {
		if pattern.MatchString(matchable) {
			return true
		}
	}

	return false
}

// CountNormalizedSQLMatches is the number of non-overlapping matches of pattern
// in sql's comment-normalized form — for a check that has to tell how many of a
// statement's matches of one pattern are also matches of a stricter one, such
// as PostgreSQL's "every SET of the read-only setting keeps it on". Like
// MatchesNormalizedSQL, only a number escapes, never the normalized text.
func CountNormalizedSQLMatches(sql string, syntax SQLSyntax, pattern *regexp.Regexp) int {
	return len(pattern.FindAllStringIndex(matchableSQL(sql, syntax), -1))
}

// HasNormalizedSQLPrefix reports whether sql starts with prefix once comments
// are normalized away, trimmed and upper-cased — the prefix-shaped sibling of
// MatchesNormalizedSQL, for checks like PostgreSQL's `COPY `. prefix must
// already be upper case.
func HasNormalizedSQLPrefix(sql string, syntax SQLSyntax, prefix string) bool {
	return strings.HasPrefix(
		strings.ToUpper(strings.TrimSpace(matchableSQL(sql, syntax))),
		prefix,
	)
}

// stripSQLComments does the work behind matchableSQL. It returns
// ErrStatementNotFullyRead when a quoted run, a dollar quote, a bracketed
// identifier, a nesting comment or a MySQL executable comment is left open (or
// an executable comment is nested), and ErrStatementAmbiguous when the server's
// reading depends on session state — the caller's cue that the scratch copy
// cannot be trusted.
//
// Bytes are ever only *copied* verbatim or replaced by a space, never
// re-ordered or fused, so no normalization can manufacture a keyword the client
// did not write. What it can do, if its reading of a literal or a comment
// differs from the server's, is hide one — which is why every dialect gets its
// own rules and an unclear case is an error rather than a guess.
func stripSQLComments(sql string, syntax SQLSyntax) (string, error) {
	var b strings.Builder

	b.Grow(len(sql))

	changed := false
	// Depth of the MySQL executable comment currently open: 0 or 1. Anything
	// that would make it 2 fails closed rather than being guessed at.
	execOpen := false

	for i := 0; i < len(sql); {
		c := sql[i]

		// Literals and quoted identifiers first: a `/*` or `--` inside one is not a
		// comment, and mistaking it for one deletes real SQL from the copy the
		// matchers see.
		if end, isRun, err := lexVerbatimRun(sql, i, syntax); isRun {
			if err != nil {
				return "", err
			}

			b.WriteString(sql[i:end])
			i = end

			continue
		}

		switch {
		case execOpen && c == '*' && i+1 < len(sql) && sql[i+1] == '/':
			// The `*/` closing an executable comment is a marker the server strips
			// before executing, so it must not survive into the scratch copy either.
			b.WriteByte(' ')

			i += 2
			execOpen = false
			changed = true

		case isExecutableComment(sql, i, syntax):
			// MySQL *runs* the body of `/*! … */` (and MariaDB's `/*M! … */`) — the
			// server strips the introducer, its optional version number and the
			// closing `*/`, then parses what is left as ordinary SQL. The scratch
			// copy has to do exactly that, or `SET /*!32302 GLOBAL */ x=1` reaches
			// the matchers as `SET 32302 GLOBAL */ x=1`, where the version number
			// sits between the two keywords `SET\s+GLOBAL` expects adjacent — an
			// evasion, and a worse one than the comment this file set out to close.
			//
			// Nesting is refused rather than guessed at: fail closed, per the
			// unterminated-literal rule.
			if execOpen {
				return "", ErrStatementNotFullyRead
			}

			b.WriteByte(' ')

			i += executableCommentPrefixLen(sql, i)
			execOpen = true
			changed = true

		case c == '/' && i+1 < len(sql) && sql[i+1] == '*':
			// A plain block comment inside an executable one makes which `*/` closes
			// which ambiguous. Fail closed.
			if execOpen {
				return "", ErrStatementNotFullyRead
			}

			end, err := skipBlockComment(sql, i, syntax)
			if err != nil {
				return "", err
			}

			i = end

			b.WriteByte(' ')
			changed = true

		case isLineComment(sql, i, syntax):
			end, err := skipLineComment(sql, i, syntax)
			if err != nil {
				return "", err
			}

			i = end

			b.WriteByte(' ')
			changed = true

		default:
			b.WriteByte(c)
			i++
		}
	}

	// An executable comment that never closed: the server would reject the
	// statement, and we will not guess where its body ended.
	if execOpen {
		return "", ErrStatementNotFullyRead
	}

	if !changed {
		return sql, nil
	}

	return b.String(), nil
}

// scanVerbatimRun reports whether a run that has to be copied byte for byte
// opens at i — a string literal, a quoted identifier, Oracle's q-quote
// operator, a PostgreSQL dollar quote, a SQL Server bracketed identifier — and
// where it ends. ok is false when such a run is left open or ambiguous, which
// is the fail-closed path.
func scanVerbatimRun(sql string, i int, syntax SQLSyntax) (int, bool, bool) {
	end, isRun, err := lexVerbatimRun(sql, i, syntax)

	return end, isRun, err == nil
}

// lexVerbatimRun is scanVerbatimRun with the reason a run could not be read:
// ErrStatementNotFullyRead (left open) or ErrStatementAmbiguous.
func lexVerbatimRun(sql string, i int, syntax SQLSyntax) (int, bool, error) {
	c := sql[i]

	switch syntax {
	case SyntaxPostgres:
		return lexPostgresRun(sql, i)
	case SyntaxMSSQL:
		if c == '[' {
			end, ok := scanDelimitedRun(sql, i, ']')

			return end, true, runErr(ok)
		}
	case SyntaxMySQL:
		if c == '`' {
			end, ok := scanQuotedRun(sql, i, syntax)

			return end, true, runErr(ok)
		}
	case SyntaxOracle:
		if isQuoteOperator(sql, i) {
			end, ok := scanQuoteOperator(sql, i)

			return end, true, runErr(ok)
		}
	}

	if c == '\'' || c == '"' {
		end, ok := scanQuotedRun(sql, i, syntax)

		return end, true, runErr(ok)
	}

	return 0, false, nil
}

func runErr(ok bool) error {
	if ok {
		return nil
	}

	return ErrStatementNotFullyRead
}

// lexPostgresRun is lexVerbatimRun for PostgreSQL.
//
//   - `$tag$ … $tag$` is a dollar-quoted string, opaque to the end tag.
//   - `E'…'` honours backslash escapes, and so does every segment it continues
//     into: an E string, a newline, then a plain-looking quote is one E string.
//   - a plain `'…'` honours only a doubled quote — unless standard_conforming_strings is
//     off, which a session can switch at will. Where the two readings end the
//     literal at different places, the statement is ambiguous.
func lexPostgresRun(sql string, i int) (int, bool, error) {
	switch c := sql[i]; {
	case c == '$':
		if !pgDollarQuoteMayStart(sql, i) {
			return 0, false, nil
		}

		tag := pgDollarTagLen(sql, i)
		if tag == 0 {
			return 0, false, nil
		}

		end := strings.Index(sql[i+tag:], sql[i:i+tag])
		if end < 0 {
			return 0, true, ErrStatementNotFullyRead
		}

		return i + tag + end + tag, true, nil

	case c == '"':
		end, ok := scanDelimitedRun(sql, i, '"')

		return end, true, runErr(ok)

	case c == '\'':
		escaped := i > 0 && (sql[i-1] == 'e' || sql[i-1] == 'E') && (i == 1 || !isPGIdentByte(sql[i-2]))

		end, err := lexPostgresString(sql, i, escaped)

		return end, true, err
	}

	return 0, false, nil
}

// lexPostgresString consumes a PostgreSQL string literal opening at start, and
// the segments it continues into (a quote after whitespace holding a newline).
func lexPostgresString(sql string, start int, escaped bool) (int, error) {
	i := start

	for {
		end, ok := scanPGStringSegment(sql, i, escaped)
		if !ok {
			return 0, ErrStatementNotFullyRead
		}

		if !escaped {
			// The same segment under standard_conforming_strings=off.
			if alt, altOK := scanPGStringSegment(sql, i, true); !altOK || alt != end {
				return 0, ErrStatementAmbiguous
			}
		}

		next, continues := pgStringContinues(sql, end)
		if !continues {
			return end, nil
		}

		i = next
	}
}

// scanPGStringSegment returns the index just past the quote closing the
// segment opening at start. A doubled quote is an escaped quote; with backslash, so is
// `\'` (and `\\` a backslash).
func scanPGStringSegment(sql string, start int, backslash bool) (int, bool) {
	for i := start + 1; i < len(sql); {
		switch {
		case backslash && sql[i] == '\\':
			i += 2
		case sql[i] != '\'':
			i++
		case i+1 < len(sql) && sql[i+1] == '\'':
			i += 2
		default:
			return i + 1, true
		}
	}

	return 0, false
}

// pgStringContinues reports whether a string segment that ended at i continues
// into another: PostgreSQL glues `'a'` and `'b'` into one literal when only
// whitespace holding at least one newline (and `--` comments, each ended by a
// newline) separates them. It returns the index of the next segment's quote.
func pgStringContinues(sql string, i int) (int, bool) {
	for i < len(sql) && (sql[i] == ' ' || sql[i] == '\t' || sql[i] == '\f') {
		i++
	}

	if i >= len(sql) || (sql[i] != '\n' && sql[i] != '\r') {
		return 0, false
	}

	for i < len(sql) {
		switch {
		case isSQLSpace(sql[i]):
			i++
		case sql[i] == '-' && i+1 < len(sql) && sql[i+1] == '-':
			end := strings.IndexAny(sql[i:], "\n\r")
			if end < 0 {
				return 0, false
			}

			i += end
		case sql[i] == '\'':
			return i, true
		default:
			return 0, false
		}
	}

	return 0, false
}

// pgDollarQuoteMayStart reports whether a `$` at i can open a dollar quote
// rather than continue an identifier (`a$b`) or a parameter. After a numeric
// literal (`1$$…$$`) it starts a new token, so a run of identifier bytes that
// begins with a digit does not count.
func pgDollarQuoteMayStart(sql string, i int) bool {
	j := i
	for j > 0 && isPGIdentByte(sql[j-1]) {
		j--
	}

	return j == i || (sql[j] >= '0' && sql[j] <= '9')
}

// pgDollarTagLen returns the length of the dollar-quote delimiter opening at i
// — `$`, an optional identifier not starting with a digit, `$` — or 0 when
// there is none (`$1` is a parameter, a lone `$` an operator byte).
func pgDollarTagLen(sql string, i int) int {
	if sql[i] != '$' {
		return 0
	}

	j := i + 1
	if j < len(sql) && sql[j] >= '0' && sql[j] <= '9' {
		return 0
	}

	for j < len(sql) && sql[j] != '$' && isPGIdentByte(sql[j]) {
		j++
	}

	if j >= len(sql) || sql[j] != '$' {
		return 0
	}

	return j + 1 - i
}

func isPGIdentByte(c byte) bool {
	return c == '_' || c == '$' || c >= 0x80 ||
		(c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
}

// scanQuotedRun consumes the quoted run opening at start and returns the index
// just past its closing delimiter. Doubling the delimiter escapes it in every
// dialect; MySQL additionally honors backslash escapes in string literals (but
// not in backtick identifiers).
//
// An unterminated run reports false — that is the fail-closed path.
func scanQuotedRun(sql string, start int, syntax SQLSyntax) (int, bool) {
	q := sql[start]
	backslashEscapes := syntax == SyntaxMySQL && q != '`'

	for i := start + 1; i < len(sql); {
		switch {
		case backslashEscapes && sql[i] == '\\':
			i += 2
		case sql[i] != q:
			i++
		case i+1 < len(sql) && sql[i+1] == q:
			i += 2
		default:
			return i + 1, true
		}
	}

	return 0, false
}

// scanDelimitedRun consumes a run opening at start and closed by closer, where
// a doubled closer is an escaped one: `"a""b"`, `[a]]b]`.
func scanDelimitedRun(sql string, start int, closer byte) (int, bool) {
	for i := start + 1; i < len(sql); {
		switch {
		case sql[i] != closer:
			i++
		case i+1 < len(sql) && sql[i+1] == closer:
			i += 2
		default:
			return i + 1, true
		}
	}

	return 0, false
}

// isQuoteOperator reports whether Oracle's `q'…'` quote operator opens at i.
//
// The word-boundary check keeps a column whose name merely ends in `q` from
// being read as the operator. `nq'…'` (national character set) is the one
// prefix Oracle allows in front, so it is admitted explicitly.
func isQuoteOperator(sql string, i int) bool {
	if sql[i] != 'q' && sql[i] != 'Q' {
		return false
	}

	if i+1 >= len(sql) || sql[i+1] != '\'' {
		return false
	}

	if i == 0 || !isBareNameByte(sql[i-1]) {
		return true
	}

	if sql[i-1] != 'n' && sql[i-1] != 'N' {
		return false
	}

	return i-1 == 0 || !isBareNameByte(sql[i-2])
}

// scanQuoteOperator consumes `q'<delim> … <closer>'` and returns the index just
// past the trailing quote. The four bracketing delimiters mirror; every other
// delimiter closes with itself.
func scanQuoteOperator(sql string, start int) (int, bool) {
	if start+2 >= len(sql) {
		return 0, false
	}

	closer := sql[start+2]

	switch closer {
	case '[':
		closer = ']'
	case '{':
		closer = '}'
	case '(':
		closer = ')'
	case '<':
		closer = '>'
	}

	for i := start + 3; i+1 < len(sql); i++ {
		if sql[i] == closer && sql[i+1] == '\'' {
			return i + 2, true
		}
	}

	return 0, false
}

// isExecutableComment reports whether a MySQL/MariaDB version-gated comment
// (`/*!…*/`, `/*M!…*/`) opens at i — the one comment form whose body is SQL the
// server actually executes.
func isExecutableComment(sql string, i int, syntax SQLSyntax) bool {
	return syntax == SyntaxMySQL && executableCommentPrefixLen(sql, i) > 0
}

// executableCommentPrefixLen returns the length of the executable-comment
// introducer at i — `/*!` or `/*M!` *plus* the optional version number that
// conventionally follows it — or 0 when there is none.
//
// The version digits are part of the marker, not of the body: the server drops
// them along with the introducer and runs the rest. Any digit run is skipped
// rather than exactly five or six, because a marker this code fails to consume
// whole lands between two keywords and breaks the `\s+` the patterns anchor on.
func executableCommentPrefixLen(sql string, i int) int {
	if i+2 >= len(sql) || sql[i] != '/' || sql[i+1] != '*' {
		return 0
	}

	var n int

	switch {
	case sql[i+2] == '!':
		n = 3
	case (sql[i+2] == 'M' || sql[i+2] == 'm') && i+3 < len(sql) && sql[i+3] == '!':
		n = 4
	default:
		return 0
	}

	for i+n < len(sql) && sql[i+n] >= '0' && sql[i+n] <= '9' {
		n++
	}

	return n
}

// skipBlockComment returns the index just past the `*/` closing the block
// comment at i.
//
// Oracle and MySQL do not nest block comments, and an unterminated `/*` runs
// to the end of the input there. PostgreSQL and SQL Server nest them — each
// `/*` inside needs its own `*/` — so reading the first `*/` as the end would
// expose to the matchers what is still a comment to the server, and, worse,
// read as a comment opener what the server runs. An unterminated nested
// comment is left open, which is ErrStatementNotFullyRead.
func skipBlockComment(sql string, i int, syntax SQLSyntax) (int, error) {
	if syntax != SyntaxPostgres && syntax != SyntaxMSSQL {
		if end := strings.Index(sql[i+2:], "*/"); end >= 0 {
			return i + 2 + end + 2, nil
		}

		return len(sql), nil
	}

	depth := 1

	for j := i + 2; j+1 < len(sql); {
		switch {
		case sql[j] == '/' && sql[j+1] == '*':
			depth++
			j += 2
		case sql[j] == '*' && sql[j+1] == '/':
			depth--
			j += 2

			if depth == 0 {
				return j, nil
			}
		default:
			j++
		}
	}

	return 0, ErrStatementNotFullyRead
}

// isLineComment reports whether a to-end-of-line comment opens at i. MySQL
// requires whitespace (or the end of the statement) after `--` and additionally
// accepts `#`.
func isLineComment(sql string, i int, syntax SQLSyntax) bool {
	if sql[i] == '#' {
		return syntax == SyntaxMySQL
	}

	if sql[i] != '-' || i+1 >= len(sql) || sql[i+1] != '-' {
		return false
	}

	if syntax != SyntaxMySQL {
		return true
	}

	return i+2 >= len(sql) || isSQLSpace(sql[i+2])
}

// skipLineComment returns the index of the newline ending the comment at i (the
// newline itself is not part of the comment and is kept), or len(sql).
//
// PostgreSQL ends a `--` comment at a carriage return as well as at a line
// feed. SQL Server's reading of a bare carriage return is not one dbbat will
// guess at: a `\r` that is not part of a `\r\n` inside a `--` comment there is
// ErrStatementAmbiguous.
func skipLineComment(sql string, i int, syntax SQLSyntax) (int, error) {
	switch syntax {
	case SyntaxPostgres:
		if end := strings.IndexAny(sql[i:], "\n\r"); end >= 0 {
			return i + end, nil
		}

		return len(sql), nil
	case SyntaxMSSQL:
		end := len(sql)
		if n := strings.IndexByte(sql[i:], '\n'); n >= 0 {
			end = i + n
		}

		if cr := strings.IndexByte(sql[i:end], '\r'); cr >= 0 && i+cr+1 != end {
			return 0, ErrStatementAmbiguous
		}

		return end, nil
	case SyntaxOracle, SyntaxMySQL:
	}

	if end := strings.IndexByte(sql[i:], '\n'); end >= 0 {
		return i + end, nil
	}

	return len(sql), nil
}
