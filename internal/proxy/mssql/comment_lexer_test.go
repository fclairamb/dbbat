package mssql

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fclairamb/dbbat/internal/proxy/shared"
	"github.com/fclairamb/dbbat/internal/store"
)

// Batches where a lexer that is not T-SQL's reads a comment opener inside a
// bracketed identifier, or ends a nested comment at its first `*/`, and drops a
// statement SQL Server runs from the copy the controls match against.

func TestValidateStatement_TSQLLexer_ReadOnly(t *testing.T) {
	t.Parallel()

	s := switchSession(t)
	s.grant = grantWithControls(store.ControlReadOnly)

	for name, sql := range map[string]string{
		"nested block comment":                 "SELECT 1 /* /* */ -- */ DELETE FROM t",
		"nested comment, then a quoted opener": "SELECT 1 /* /* */ ' */ DELETE FROM t --'",
		"block opener inside a bracketed name": "SELECT [a/*] FROM t; DELETE FROM t -- */",
		"line comment inside a bracketed name": "SELECT [a--] FROM t; DELETE FROM t",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			require.ErrorIs(t, s.validateStatement(sql), shared.ErrReadOnlyViolation, "%q", sql)
		})
	}
}

func TestValidateStatement_TSQLLexer_DatabaseSwitch(t *testing.T) {
	t.Parallel()

	for _, controls := range [][]string{nil, {store.ControlReadOnly}} {
		s := switchSession(t)
		s.grant = grantWithControls(controls...)

		for _, sql := range []string{
			"SELECT 1 /* /* */ -- */ USE otherdb",
			"SELECT [x--] FROM t USE otherdb",
			"SELECT [x/*] FROM t USE otherdb -- */",
		} {
			require.ErrorIs(t, s.validateStatement(sql), ErrDatabaseSwitchBlocked, "%v: %q", controls, sql)
		}
	}
}

func TestValidateStatement_TSQLLexer_FailsClosed(t *testing.T) {
	t.Parallel()

	unreadable := map[string]error{
		"SELECT [abc":                      shared.ErrStatementNotFullyRead,
		"SELECT 1 /* /* */ DELETE FROM t":  shared.ErrStatementNotFullyRead,
		"SELECT 1 -- x\rDELETE FROM t":     shared.ErrStatementAmbiguous,
		"SELECT 1 -- x\rDELETE FROM t\r\n": shared.ErrStatementAmbiguous,
	}

	for _, controls := range [][]string{
		{store.ControlReadOnly}, {store.ControlBlockDDL}, {store.ControlBlockCopy},
	} {
		s := switchSession(t)
		s.grant = grantWithControls(controls...)

		for sql, want := range unreadable {
			require.ErrorIs(t, s.validateStatement(sql), want, "%v: %q", controls, sql)
		}
	}

	// With no control, the database-switch guard (which applies to every grant)
	// is what refuses a batch it cannot rule a USE out of.
	none := switchSession(t)
	for sql := range unreadable {
		require.ErrorIs(t, none.validateStatement(sql), ErrDatabaseSwitchBlocked, "%q", sql)
	}

	// An approval pattern is a text control too.
	grant := &store.Grant{
		Definition: &store.GrantDefinition{ApprovalPatterns: []string{`(?i)DELETE\s+FROM`}},
		ExpiresAt:  time.Now().Add(time.Hour),
	}
	held := switchSession(t)
	held.grant = grant
	held.approvalGate = shared.NewApprovalGate(
		shared.ApprovalDeps{Enabled: true}, shared.ApprovalDialectMSSQL, grant, uuid.New(), nil, "prod")

	require.ErrorIs(t, held.validateStatement("SELECT 1 /* /* */ DELETE FROM t"), shared.ErrStatementNotFullyRead)

	_, matched := held.approvalGate.Match("SELECT 1 /* /* */ -- */ DELETE/**/FROM t")
	assert.True(t, matched, "the approval pattern has to see the statement behind the nested comment")
}

func TestValidateStatement_TSQLLexer_PositiveControls(t *testing.T) {
	t.Parallel()

	s := switchSession(t)
	s.grant = grantWithControls(store.ControlReadOnly)

	for _, sql := range []string{
		"SELECT [a]]b], [col--x], [col/*y] FROM t",
		"SELECT 1 /* outer /* inner */ still outer */",
		"SELECT 1 -- trailing\r\nFROM t",
		"SELECT N'it''s', '[' FROM t",
		"USE [AppDb]",
	} {
		require.NoError(t, s.validateStatement(sql), "%q", sql)
	}
}
