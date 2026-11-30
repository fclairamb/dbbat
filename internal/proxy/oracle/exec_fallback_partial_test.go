package oracle

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fclairamb/dbbat/internal/proxy/shared"
	"github.com/fclairamb/dbbat/internal/store"
)

// A control byte is not statement text to dbbat's scans, but inside a comment
// the server ignores it. These statements carry one there, ahead of a write or
// DDL the gate must not miss.
var commentHiddenStatements = []struct {
	name     string
	controls []string
	sql      string
}{
	{
		name: "a write in a PL/SQL block under read_only", controls: []string{store.ControlReadOnly},
		sql: "BEGIN NULL; /*\x01*/ DELETE FROM emp; END;",
	},
	{
		name: "a line comment under read_only", controls: []string{store.ControlReadOnly},
		sql: "BEGIN NULL; --\x01\n DELETE FROM emp; END;",
	},
	{
		name: "dynamic DDL under block_ddl", controls: []string{store.ControlBlockDDL},
		sql: "BEGIN NULL; /*\x01*/ EXECUTE IMMEDIATE 'DROP TABLE emp'; END;",
	},
}

// buildStapledJDBCExec is the `11 69` shape every recorded JDBC-thin frame has:
// a close-cursors list that walks, with a piggyback execute stapled behind it,
// whose header declares the statement's length.
func buildStapledJDBCExec(sql string) []byte {
	// 11 69 <seq> 00 | 01 pointer | 01 01 count=1 | 01 02 id=2
	frame := make([]byte, 0, 9+64+len(sql))
	frame = append(frame, byte(TTCFuncOFETCH), execSubOpJDBC, 0x07, 0x00, 0x01, 0x01, 0x01, 0x01, 0x02)

	return append(frame, buildPiggybackExec(sql)...)
}

// TestExecFallbackReadingCutInsideACommentIsPartial is the decoder half: the
// reading a control byte cut short is reported as partial, on both execute
// shapes, instead of as the whole statement.
func TestExecFallbackReadingCutInsideACommentIsPartial(t *testing.T) {
	t.Parallel()

	for _, tc := range commentHiddenStatements {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			piggy, err := decodePiggybackExecSQL(buildPiggybackExec(tc.sql), false)
			require.NoError(t, err)
			assert.True(t, piggy.Truncated, "03 5e: %q is a prefix of the statement", piggy.SQL)

			jdbc, err := decodeExecSQL(buildStapledJDBCExec(tc.sql), false)
			require.NoError(t, err)
			assert.True(t, jdbc.Truncated, "11 69: %q is a prefix of the statement", jdbc.SQL)
		})
	}
}

// TestExecFallbackReadingInsideACommentWithNoHeaderIsPartial covers a frame
// whose header declares no length dbbat can read: a reading that stops inside
// a block comment is still not a whole statement.
func TestExecFallbackReadingInsideACommentWithNoHeaderIsPartial(t *testing.T) {
	t.Parallel()

	got, err := decodeExecSQL(buildUnwalkableJDBCExec(commentHiddenStatements[0].sql), false)
	require.NoError(t, err)
	assert.True(t, got.Truncated, "%q ends inside a comment", got.SQL)
}

// TestExecWithACommentHiddenStatementIsRefused is the gate half: the frame is
// refused under the grant's controls rather than vetted on its prefix.
func TestExecWithACommentHiddenStatementIsRefused(t *testing.T) {
	t.Parallel()

	for _, tc := range commentHiddenStatements {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			grant := &store.Grant{Definition: &store.GrantDefinition{Controls: tc.controls}}

			s := newTestSession(grant)
			require.ErrorIs(t, s.handlePiggybackExec(buildPiggybackExec(tc.sql)), shared.ErrStatementNotFullyRead)
			assert.Nil(t, s.tracker.pendingQuery)

			s = newTestSession(grant)
			require.ErrorIs(t, s.handleJDBCExec(buildStapledJDBCExec(tc.sql)), shared.ErrStatementNotFullyRead)
			assert.Nil(t, s.tracker.pendingQuery)
		})
	}
}

// TestExecFallbackPositiveControls: statements dbbat reads whole are untouched,
// and a grant with no statement controls still forwards a partial reading,
// labeled as such.
func TestExecFallbackPositiveControls(t *testing.T) {
	t.Parallel()

	readOnly := &store.Grant{Definition: &store.GrantDefinition{Controls: []string{store.ControlReadOnly}}}

	for _, sql := range []string{
		"SELECT 1 FROM DUAL",
		"SELECT /* hint */ 1 FROM DUAL",
		"SELECT q'[it's]' FROM DUAL",
		"BEGIN NULL; END;",
	} {
		s := newTestSession(readOnly)
		require.NoError(t, s.handlePiggybackExec(buildPiggybackExec(sql)), sql)
		require.NotNil(t, s.tracker.pendingQuery)
		assert.Equal(t, sql, s.tracker.pendingQuery.cursor.sql)

		s = newTestSession(readOnly)
		require.NoError(t, s.handleJDBCExec(buildStapledJDBCExec(sql)), sql)
		require.NotNil(t, s.tracker.pendingQuery)
		assert.Equal(t, sql, s.tracker.pendingQuery.cursor.sql)
	}

	s := newTestSession(&store.Grant{Definition: &store.GrantDefinition{}})
	require.NoError(t, s.handlePiggybackExec(buildPiggybackExec(commentHiddenStatements[0].sql)))
	require.NotNil(t, s.tracker.pendingQuery)
	assert.Equal(t, markPartialStatement("BEGIN NULL; /*"), s.tracker.pendingQuery.cursor.sql,
		"a full-write grant forwards it, but the log says dbbat read only part of it")
}

func TestEndsInsideCommentOrLiteral(t *testing.T) {
	t.Parallel()

	for sql, want := range map[string]bool{
		"SELECT 1 FROM dual":              false,
		"SELECT 1 FROM dual /* c */":      false,
		"SELECT 1 FROM dual -- c\n":       false,
		"SELECT 'a''b' FROM dual":         false,
		`SELECT "x" FROM dual`:            false,
		"SELECT q'[it's]' FROM dual":      false,
		"SELECT nq'{a}' FROM dual":        false,
		"SELECT seq'x' FROM dual":         false,
		"SELECT 1 FROM dual /*":           true,
		"SELECT 1 FROM dual -- c":         true,
		"SELECT 'abc":                     true,
		`SELECT "abc`:                     true,
		"SELECT q'[it's":                  true,
		"SELECT q'[x]' FROM dual /* open": true,
	} {
		assert.Equal(t, want, endsInsideCommentOrLiteral(sql), "%q", sql)
	}
}
