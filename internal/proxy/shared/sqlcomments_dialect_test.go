package shared

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fclairamb/dbbat/internal/store"
)

// The cases below are statements where the old shared ("standard") lexer and
// the server disagreed on where a literal or a comment ends, so a statement the
// server runs dropped out of the copy the controls match against. Each is
// checked through the same shared entry points the PostgreSQL and SQL Server
// proxies call.

func controlsGrant(controls ...string) *store.Grant {
	return &store.Grant{Definition: &store.GrantDefinition{Controls: controls}}
}

// pgAnyPart reports whether pred holds for the statement or any statement of
// its simple-query batch, the way the PostgreSQL proxy's anyStatement does.
func pgAnyPart(sql string, pred func(string) bool) bool {
	if pred(sql) {
		return true
	}

	for _, part := range SplitPostgresStatements(sql) {
		if pred(part) {
			return true
		}
	}

	return false
}

func pgWrites(sql string) bool {
	return pgAnyPart(sql, func(s string) bool { return IsWriteQuery(s, SyntaxPostgres) })
}

func pgDDL(sql string) bool {
	return pgAnyPart(sql, func(s string) bool { return IsDDLQuery(s, SyntaxPostgres) })
}

func pgCopy(sql string) bool {
	return pgAnyPart(sql, func(s string) bool { return HasNormalizedSQLPrefix(s, SyntaxPostgres, "COPY") })
}

func TestPostgresLexer_HiddenWriteIsSeen(t *testing.T) {
	t.Parallel()

	for name, sql := range map[string]string{
		"dollar quote holding a block opener":   "SELECT $$/*$$; DELETE FROM t; -- */",
		"tagged dollar quote holding a dash":    "SELECT $q$--$q$; DELETE FROM t",
		"line comment ended by a carriage ret":  "SELECT 1; -- x\rDELETE FROM t",
		"nested block comment":                  "SELECT 1; /* /* */ -- */ DELETE FROM t",
		"E string with an escaped quote":        `SELECT E'\'/*'; DELETE FROM t; -- */`,
		"E string continued on the next line":   "SELECT E'a'\n'\\'/*'; DELETE FROM t; -- */",
		"dollar quote right after a number":     "SELECT 1$$/*$$; DELETE FROM t; -- */",
		"nested comment, then a quoted opener":  "SELECT 1; /* /* */ ' */ DELETE FROM t; -- '",
		"dollar quote holding a line comment":   "SELECT $$--$$; DELETE FROM t",
		"E string with a backslash-escaped one": `SELECT e'\\\'--'; DELETE FROM t`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			require.NoError(t, CheckSQLReadable(sql, SyntaxPostgres))
			assert.True(t, pgWrites(sql), "read_only has to see the DELETE: %q", sql)
		})
	}
}

func TestPostgresLexer_HiddenDDLAndCopyAreSeen(t *testing.T) {
	t.Parallel()

	assert.True(t, pgDDL("SELECT $$/*$$; DROP TABLE t; -- */"), "block_ddl has to see the DROP")
	assert.True(t, pgDDL("SELECT 1; /* /* */ -- */ DROP TABLE t"), "block_ddl, nested comment")
	assert.True(t, pgCopy("SELECT $$/*$$; COPY t TO STDOUT; -- */"), "block_copy has to see the COPY")
	assert.True(t, pgCopy("SELECT 1; -- x\rCOPY t TO STDOUT"), "block_copy, CR-ended comment")
}

func TestPostgresLexer_SetConfigBehindDollarQuote(t *testing.T) {
	t.Parallel()

	sql := "SELECT $$/*$$, set_config('default_transaction_read_only', 'off', false) -- */"
	assert.True(t, PostgresSetConfigReaches(sql, "default_transaction_read_only"))
}

func TestMSSQLLexer_HiddenWriteIsSeen(t *testing.T) {
	t.Parallel()

	readOnly := controlsGrant(store.ControlReadOnly)

	for name, sql := range map[string]string{
		"nested block comment":                 "SELECT 1 /* /* */ -- */ DELETE FROM t",
		"nested comment, then a quoted opener": "SELECT 1 /* /* */ ' */ DELETE FROM t --'",
		"block opener inside a bracketed name": "SELECT [a/*] FROM t; DELETE FROM t -- */",
		"line comment inside a bracketed name": "SELECT [a--] FROM t; DELETE FROM t",
		"escaped bracket holding an opener":    "SELECT [a]]/*] FROM t; DELETE FROM t -- */",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			require.NoError(t, CheckSQLReadable(sql, SyntaxMSSQL))

			batchErr := ValidateMSSQLBatch(sql, readOnly)
			queryErr := ValidateQuery(sql, SyntaxMSSQL, readOnly)
			assert.True(t, batchErr != nil || queryErr != nil, "read_only has to refuse: %q", sql)
		})
	}
}

func TestMSSQLLexer_HiddenUseIsSeen(t *testing.T) {
	t.Parallel()

	for name, sql := range map[string]string{
		"nested block comment":        "SELECT 1 /* /* */ -- */ USE otherdb",
		"bracketed name with a dash":  "SELECT [x--] FROM t USE otherdb",
		"bracketed name with a slash": "SELECT [x/*] FROM t USE otherdb -- */",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			targets, readable := MSSQLUseTargets(sql)
			require.True(t, readable, sql)
			assert.Equal(t, []string{"otherdb"}, targets, "the switch guard has to see the USE: %q", sql)
		})
	}
}

func TestMSSQLLexer_HiddenDDLIsSeen(t *testing.T) {
	t.Parallel()

	blockDDL := controlsGrant(store.ControlBlockDDL)
	require.ErrorIs(t, ValidateMSSQLBatch("SELECT 1 /* /* */ -- */ DROP TABLE t", blockDDL), ErrDDLBlocked)
	require.ErrorIs(t, ValidateMSSQLBatch("SELECT [a--] FROM t DROP TABLE t", blockDDL), ErrDDLBlocked)
}

func TestApprovalPatterns_SeeTheHiddenStatement(t *testing.T) {
	t.Parallel()

	compiled := CompileApprovalPatterns([]string{`(?i)DELETE\s+FROM`})

	for _, tc := range []struct {
		dialect ApprovalDialect
		sql     string
	}{
		{ApprovalDialectPostgres, "SELECT $$/*$$; DELETE/**/FROM t; -- */"},
		{ApprovalDialectPostgres, "SELECT 1; /* /* */ -- */ DELETE/**/FROM t"},
		{ApprovalDialectPostgres, "SELECT 1; -- x\rDELETE/**/FROM t"},
		{ApprovalDialectPostgres, `SELECT E'\'/*'; DELETE/**/FROM t; -- */`},
		{ApprovalDialectMSSQL, "SELECT 1 /* /* */ -- */ DELETE/**/FROM t"},
		{ApprovalDialectMSSQL, "SELECT [a/*] FROM t; DELETE/**/FROM t -- */"},
	} {
		_, matched := compiled.MatchDialect(tc.sql, tc.dialect)
		assert.True(t, matched, "the approval pattern has to match: %q", tc.sql)
	}
}

func TestCheckSQLReadable_FailsClosed(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		syntax SQLSyntax
		sql    string
		want   error
	}{
		{SyntaxPostgres, "SELECT $$abc", ErrStatementNotFullyRead},
		{SyntaxPostgres, "SELECT $tag$abc$$", ErrStatementNotFullyRead},
		{SyntaxPostgres, "SELECT 1 /* /* */", ErrStatementNotFullyRead},
		{SyntaxPostgres, "SELECT 1 /* open", ErrStatementNotFullyRead},
		{SyntaxPostgres, `SELECT "abc`, ErrStatementNotFullyRead},
		{SyntaxPostgres, `SELECT E'abc\'`, ErrStatementNotFullyRead},
		{SyntaxPostgres, `SELECT 'a\'; DELETE FROM t; --'`, ErrStatementAmbiguous},
		{SyntaxPostgres, `SELECT 'C:\'`, ErrStatementAmbiguous},
		{SyntaxMSSQL, "SELECT [abc", ErrStatementNotFullyRead},
		{SyntaxMSSQL, "SELECT 1 /* /* */", ErrStatementNotFullyRead},
		{SyntaxMSSQL, "SELECT 1 -- x\rDELETE FROM t", ErrStatementAmbiguous},
	} {
		require.ErrorIs(t, CheckSQLReadable(tc.sql, tc.syntax), tc.want, "%q", tc.sql)
	}

	// The servers report the same statements as errors, so nothing is lost by
	// refusing them; MSSQLUseTargets refuses them on its own, for every grant.
	_, readable := MSSQLUseTargets("SELECT 1 /* /* */ USE otherdb")
	assert.False(t, readable)

	_, readable = MSSQLUseTargets("SELECT 1 -- x\rUSE otherdb")
	assert.False(t, readable)
}

func TestDialectLexers_PositiveControls(t *testing.T) {
	t.Parallel()

	readOnly := controlsGrant(store.ControlReadOnly)

	pgReads := []string{
		"SELECT $$ -- not a comment $$, 1",
		"SELECT $body$ /* still a string */ $body$",
		"SELECT $1, $2 FROM t WHERE a = $3",
		"SELECT a$b$ FROM t",
		`SELECT 'C:\path', 'it''s'`,
		`SELECT E'it\'s', E'\\'`,
		"SELECT /*+ IndexScan(t) */ * FROM t",
		"SELECT 1 /* outer /* inner */ still outer */",
		"SELECT 1 -- trailing\r\n",
		`SELECT "col--name" FROM t`,
		"SELECT 'a'\n'b'",
	}
	for _, sql := range pgReads {
		require.NoError(t, CheckSQLReadable(sql, SyntaxPostgres), "%q", sql)
		assert.False(t, pgWrites(sql), "a read stays a read: %q", sql)
		assert.False(t, pgDDL(sql), "a read is not DDL: %q", sql)
	}

	doBlock := "DO $$ BEGIN RAISE NOTICE '-- %', '/*'; END $$"
	require.NoError(t, CheckSQLReadable(doBlock, SyntaxPostgres))
	assert.Len(t, SplitPostgresStatements(doBlock+"; SELECT 1"), 2)

	fn := "CREATE FUNCTION f() RETURNS int LANGUAGE sql AS $fn$ SELECT 1; /* x */ $fn$"
	require.NoError(t, CheckSQLReadable(fn, SyntaxPostgres))
	assert.True(t, pgDDL(fn))
	assert.Len(t, SplitPostgresStatements(fn), 1)

	mssqlReads := []string{
		"SELECT [a]]b] FROM t",
		"SELECT [col--x], [col/*y] FROM t",
		"SELECT 1 /* outer /* inner */ still outer */",
		"SELECT 1 -- trailing\r\nFROM t",
		"SELECT * FROM t OPTION (USE HINT ('FORCE_LEGACY_CARDINALITY_ESTIMATION'))",
		"SELECT N'it''s' FROM t",
	}
	for _, sql := range mssqlReads {
		require.NoError(t, CheckSQLReadable(sql, SyntaxMSSQL), "%q", sql)
		require.NoError(t, ValidateQuery(sql, SyntaxMSSQL, readOnly), "%q", sql)
		require.NoError(t, ValidateMSSQLBatch(sql, readOnly), "%q", sql)

		targets, readable := MSSQLUseTargets(sql)
		assert.True(t, readable, "%q", sql)
		assert.Empty(t, targets, "%q", sql)
	}

	// An optimizer hint is kept on the wire: only the scratch copy loses it.
	for _, syntax := range []SQLSyntax{SyntaxOracle, SyntaxPostgres, SyntaxMSSQL, SyntaxMySQL} {
		assert.Equal(t, "SELECT   * FROM t", matchableSQL("SELECT /*+ INDEX(t i) */ * FROM t", syntax))
	}
}

func TestMatchableSQL_PerDialect(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		syntax SQLSyntax
		in     string
		want   string
	}{
		// Oracle keeps the old, non-nesting reading.
		{SyntaxOracle, "SELECT 1 /* a /* b */ c */", "SELECT 1   c */"},
		{SyntaxOracle, "SELECT q'[/*]' FROM dual -- x", "SELECT q'[/*]' FROM dual  "},
		{SyntaxOracle, "SELECT 1 -- x\rDELETE", "SELECT 1  "},
		{SyntaxPostgres, "SELECT 1 /* a /* b */ c */", "SELECT 1  "},
		{SyntaxPostgres, "SELECT $$/*$$ -- x\rDELETE", "SELECT $$/*$$  \rDELETE"},
		{SyntaxPostgres, "SELECT q'[/*]' -- x", "SELECT q'[/*]'  "},
		{SyntaxMSSQL, "SELECT 1 /* a /* b */ c */", "SELECT 1  "},
		{SyntaxMSSQL, "SELECT [/*] -- x\r\nGO", "SELECT [/*]  \nGO"},
		{SyntaxMySQL, "SELECT 1 /* a /* b */ c */", "SELECT 1   c */"},
	} {
		assert.Equal(t, tc.want, matchableSQL(tc.in, tc.syntax), "%q", tc.in)
	}
}
