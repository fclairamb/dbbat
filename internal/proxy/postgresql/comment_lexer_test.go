package postgresql

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fclairamb/dbbat/internal/proxy/shared"
	"github.com/fclairamb/dbbat/internal/store"
)

// Statements where a lexer that is not PostgreSQL's reads a comment opener
// inside a string (or the reverse) and drops a statement the server runs from
// the copy the controls match against. validateStatement is the gate both the
// simple and the extended query paths go through.

func TestValidateStatement_PostgresLexer_ReadOnly(t *testing.T) {
	t.Parallel()

	s := newTestSessionWithControls([]string{store.ControlReadOnly})

	for name, sql := range map[string]string{
		"dollar quote holding a block opener":  "SELECT $$/*$$; DELETE FROM t; -- */",
		"line comment ended by a carriage ret": "SELECT 1; -- x\rDELETE FROM t",
		"nested block comment":                 "SELECT 1; /* /* */ -- */ DELETE FROM t",
		"E string with an escaped quote":       `SELECT E'\'/*'; DELETE FROM t; -- */`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			require.ErrorIs(t, s.validateStatement(sql), ErrWriteNotPermitted, "%q", sql)
		})
	}

	require.ErrorIs(t,
		s.validateStatement("SELECT $$/*$$; SET default_transaction_read_only = off; -- */"),
		ErrReadOnlyBypassAttempt)
}

func TestValidateStatement_PostgresLexer_BlockDDLAndCopy(t *testing.T) {
	t.Parallel()

	ddl := newTestSessionWithControls([]string{store.ControlBlockDDL})
	require.ErrorIs(t, ddl.validateStatement("SELECT $$/*$$; DROP TABLE t; -- */"), ErrDDLNotPermitted)
	require.ErrorIs(t, ddl.validateStatement("SELECT 1; /* /* */ -- */ DROP TABLE t"), ErrDDLNotPermitted)

	cp := newTestSessionWithControls([]string{store.ControlBlockCopy})
	require.ErrorIs(t, cp.validateStatement("SELECT $$/*$$; COPY t TO STDOUT; -- */"), ErrCopyNotPermitted)
	require.ErrorIs(t, cp.validateStatement("SELECT 1; -- x\rCOPY t TO STDOUT"), ErrCopyNotPermitted)
}

func TestValidateStatement_PostgresLexer_FailsClosed(t *testing.T) {
	t.Parallel()

	unreadable := map[string]error{
		"SELECT $$abc; DELETE FROM t":       shared.ErrStatementNotFullyRead,
		"SELECT 1; /* /* */ DELETE FROM t":  shared.ErrStatementNotFullyRead,
		`SELECT 'a\'; DELETE FROM t; -- '`:  shared.ErrStatementAmbiguous,
		`SELECT 'a\'; SELECT 1; -- ' /* */`: shared.ErrStatementAmbiguous,
	}

	for _, controls := range [][]string{
		{store.ControlReadOnly}, {store.ControlBlockDDL}, {store.ControlBlockCopy},
	} {
		s := newTestSessionWithControls(controls)

		for sql, want := range unreadable {
			require.ErrorIs(t, s.validateStatement(sql), want, "%v: %q", controls, sql)
		}
	}

	// A grant with no control matches nothing: the statement is forwarded (and
	// logged as sent), and the server reports its own error if any.
	none := newTestSessionWithControls(nil)
	for sql := range unreadable {
		require.NoError(t, none.validateStatement(sql), "%q", sql)
	}

	// An approval pattern is a text control too.
	grant := &store.Grant{Definition: &store.GrantDefinition{ApprovalPatterns: []string{`(?i)DELETE\s+FROM`}}}
	held := newTestSessionWithControls(nil)
	held.grant = grant
	held.approvalGate = shared.NewApprovalGate(
		shared.ApprovalDeps{Enabled: true}, shared.ApprovalDialectPostgres, grant, uuid.New(), nil, "prod")

	require.ErrorIs(t, held.validateStatement(`SELECT 'a\'; DELETE FROM t; -- '`), shared.ErrStatementAmbiguous)

	_, matched := held.approvalGate.Match("SELECT $$/*$$; DELETE/**/FROM t; -- */")
	assert.True(t, matched, "the approval pattern has to see the statement behind the dollar quote")
}

func TestValidateStatement_PostgresLexer_PositiveControls(t *testing.T) {
	t.Parallel()

	readOnly := newTestSessionWithControls([]string{store.ControlReadOnly})
	for _, sql := range []string{
		"SELECT $$ -- not a comment $$, 1",
		"SELECT $body$ /* a string */ $body$; SELECT 2",
		"SELECT * FROM t WHERE a = $1",
		`SELECT 'C:\path', E'it\'s', 'it''s'`,
		"SELECT /*+ IndexScan(t) */ * FROM t",
		"SELECT 1 /* outer /* inner */ still outer */",
	} {
		require.NoError(t, readOnly.validateStatement(sql), "%q", sql)
	}

	copyOnly := newTestSessionWithControls([]string{store.ControlBlockCopy})
	for _, sql := range []string{
		"DO $$ BEGIN RAISE NOTICE '-- %', '/*'; END $$",
		"CREATE FUNCTION f() RETURNS int LANGUAGE sql AS $fn$ SELECT 1; /* x */ $fn$",
		"CREATE FUNCTION g() RETURNS void LANGUAGE plpgsql AS $$ BEGIN PERFORM 1; END $$",
	} {
		require.NoError(t, copyOnly.validateStatement(sql), "%q", sql)
	}
}
