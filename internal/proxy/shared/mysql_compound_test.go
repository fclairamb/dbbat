package shared

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/fclairamb/dbbat/internal/store"
)

// TestMySQLCompoundStatementIsChecked pins that a MariaDB compound statement —
// one COM_QUERY, several statements — does not carry a statement past a check
// that reads how a statement starts. Each case was allowed before the fix.
func TestMySQLCompoundStatementIsChecked(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		sql     string
		grant   *store.Grant
		wantErr error
	}{
		{
			name:    "anonymous block under block_ddl",
			sql:     "BEGIN NOT ATOMIC DROP TABLE t; END",
			grant:   controlGrant(store.ControlBlockDDL),
			wantErr: ErrMySQLCompoundStatement,
		},
		{
			name:    "standalone IF under block_ddl",
			sql:     "IF 1 = 1 THEN DROP TABLE t; END IF",
			grant:   controlGrant(store.ControlBlockDDL),
			wantErr: ErrMySQLCompoundStatement,
		},
		{
			name:    "labeled loop under block_ddl",
			sql:     "l: LOOP DROP TABLE t; LEAVE l; END LOOP",
			grant:   controlGrant(store.ControlBlockDDL),
			wantErr: ErrMySQLCompoundStatement,
		},
		{
			name:    "block behind a comment under block_ddl",
			sql:     "/* x */ BEGIN NOT ATOMIC DROP TABLE t; END",
			grant:   controlGrant(store.ControlBlockDDL),
			wantErr: ErrMySQLCompoundStatement,
		},
		{
			name:    "run-time SQL inside a block under block_opaque_dynamic_sql",
			sql:     "BEGIN NOT ATOMIC PREPARE s FROM @q; EXECUTE s; END",
			grant:   controlGrant(store.ControlBlockOpaqueDynamicSQL),
			wantErr: ErrMySQLCompoundStatement,
		},
		{
			name:    "procedure call inside a block under read_only",
			sql:     "BEGIN NOT ATOMIC CALL p(); END",
			grant:   controlGrant(store.ControlReadOnly),
			wantErr: ErrMySQLCompoundStatement,
		},
		{
			name:    "block as an EXECUTE IMMEDIATE payload under block_ddl",
			sql:     "EXECUTE IMMEDIATE 'BEGIN NOT ATOMIC DROP TABLE t; END'",
			grant:   controlGrant(store.ControlBlockDDL),
			wantErr: ErrMySQLCompoundStatement,
		},
		{
			name:    "SHUTDOWN inside a block under full write",
			sql:     "BEGIN NOT ATOMIC SHUTDOWN; END",
			grant:   controlGrant(),
			wantErr: ErrMySQLPatternBlocked,
		},
		{
			name:    "RESTART inside a loop under full write",
			sql:     "WHILE 1 DO RESTART; END WHILE",
			grant:   controlGrant(),
			wantErr: ErrMySQLPatternBlocked,
		},
		{
			name:    "password change inside a block under full write",
			sql:     "BEGIN NOT ATOMIC ALTER USER CURRENT_USER() IDENTIFIED BY 'x'; END",
			grant:   controlGrant(),
			wantErr: ErrPasswordChangeBlocked,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			require.ErrorIs(t, ValidateMySQLQuery(tt.sql, tt.grant), tt.wantErr)
		})
	}
}

// TestMySQLCompoundStatementPositiveControl pins what the rule must leave
// alone: transaction BEGINs, the IF() function, and a compound statement with
// nothing always-blocked in it under a grant without the code-refusing
// controls. It also keeps the plain spelling's own refusal as the reference.
func TestMySQLCompoundStatementPositiveControl(t *testing.T) {
	t.Parallel()

	allowed := []struct {
		name  string
		sql   string
		grant *store.Grant
	}{
		{name: "BEGIN starts a transaction", sql: "BEGIN", grant: controlGrant(store.ControlBlockDDL)},
		{name: "BEGIN WORK starts a transaction", sql: "BEGIN WORK", grant: controlGrant(store.ControlBlockDDL)},
		{name: "IF() is a function", sql: "SELECT IF(a > 1, 'x', 'y') FROM t", grant: controlGrant(store.ControlReadOnly)},
		{name: "a column named loop", sql: "SELECT `loop` FROM t", grant: controlGrant(store.ControlBlockDDL)},
		{
			name:  "block of writes under full write",
			sql:   "BEGIN NOT ATOMIC INSERT INTO t VALUES (1); UPDATE t SET a = 2; END",
			grant: controlGrant(),
		},
	}

	for _, tt := range allowed {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			require.NoError(t, ValidateMySQLQuery(tt.sql, tt.grant))
		})
	}

	t.Run("plain DROP is refused by block_ddl itself", func(t *testing.T) {
		t.Parallel()

		require.ErrorIs(t, ValidateMySQLQuery("DROP TABLE t", controlGrant(store.ControlBlockDDL)), ErrDDLBlocked)
	})
}
