package mssql

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/fclairamb/dbbat/internal/proxy/shared"
	"github.com/fclairamb/dbbat/internal/store"
)

// switchSession is sessionWithGrant plus the database the grant was issued on.
// The grant carries no controls: full write is the case that matters, because a
// full-write grant on one database is still not a grant on another.
func switchSession(t *testing.T) *session {
	t.Helper()

	s := sessionWithGrant(t, grantWithControls())
	s.database = &store.Server{Name: "prod-entry", DatabaseName: "AppDb"}

	return s
}

// TestUseIsRefusedOnEveryShape is the regression test for the hole: TDS pins
// nothing, so `USE otherdb` in an ordinary batch moved the session to a database
// the grant never covered — and every statement after it was still recorded
// against the granted one.
func TestUseIsRefusedOnEveryShape(t *testing.T) {
	t.Parallel()

	refused := []string{
		"USE otherdb",
		"use otherdb",
		"USE otherdb;",
		"USE [other db]",
		`USE "otherdb"`,
		"/* x */ USE otherdb",
		"USE/**/otherdb",
		"USE -- x\notherdb",
		// A T-SQL batch needs no separator, which is why the scan is not
		// anchored at the start of the batch.
		"SELECT 1\nUSE otherdb",
		"SELECT 1; USE otherdb; SELECT 2",
		"USE AppDb; USE otherdb",
		// Unreadable is refused, not forwarded.
		"USE [otherdb",
		"SELECT 1 USE ",
	}

	for _, sql := range refused {
		t.Run(sql, func(t *testing.T) {
			t.Parallel()

			err := switchSession(t).validate(statement{text: sql, enforce: []string{sql}})
			require.ErrorIs(t, err, ErrDatabaseSwitchBlocked)
		})
	}
}

// TestUseOfSessionDatabaseIsAllowed pins the allowed case as hard as the
// refusal. A driver re-stating its own database must keep working, under the
// dbbat entry's name or the real one, in any casing SQL Server itself would
// accept.
func TestUseOfSessionDatabaseIsAllowed(t *testing.T) {
	t.Parallel()

	for _, sql := range []string{
		"USE AppDb",
		"USE appdb",
		"USE [AppDb]",
		"USE [prod-entry]",
		"use APPDB;",
		"USE AppDb; SELECT 1",
	} {
		t.Run(sql, func(t *testing.T) {
			t.Parallel()

			require.NoError(t, switchSession(t).validate(statement{text: sql, enforce: []string{sql}}))
		})
	}
}

// TestUseLookalikesAreNotSwitches covers what must not be mistaken for one — the
// price of scanning mid-batch instead of anchoring.
func TestUseLookalikesAreNotSwitches(t *testing.T) {
	t.Parallel()

	for _, sql := range []string{
		"INSERT INTO t VALUES ('USE otherdb')",
		"INSERT INTO t VALUES (N'USE otherdb')",
		"SELECT [USE otherdb] FROM t",
		`SELECT "USE otherdb" FROM t`,
		"SELECT used FROM t",
		"SELECT 1 OPTION (USE PLAN N'<xml/>')",
		"SELECT 1 OPTION (USE HINT ('FORCE_LEGACY_CARDINALITY_ESTIMATION'))",
	} {
		t.Run(sql, func(t *testing.T) {
			t.Parallel()

			require.NoError(t, switchSession(t).validate(statement{text: sql, enforce: []string{sql}}))
		})
	}
}

// TestUseRefusalIgnoresGrantControls states the binding decision: the refusal is
// not one of the grant's controls, so it fires under a full-write grant and its
// error is the switch refusal rather than a read-only one.
func TestUseRefusalIgnoresGrantControls(t *testing.T) {
	t.Parallel()

	for _, controls := range [][]string{
		{},
		{store.ControlReadOnly},
		{store.ControlBlockDDL},
		{store.ControlBlockCopy},
	} {
		s := switchSession(t)
		s.grant = grantWithControls(controls...)

		err := s.validate(statement{text: "USE otherdb", enforce: []string{"USE otherdb"}})
		require.ErrorIsf(t, err, ErrDatabaseSwitchBlocked, "controls %v", controls)
	}
}

// TestUseInsideSPExecuteSQLIsRefused: the same text wrapped in sp_executesql
// takes the identical path, so it must reach the identical decision.
func TestUseInsideSPExecuteSQLIsRefused(t *testing.T) {
	t.Parallel()

	s := switchSession(t)

	requests, err := parseRPC(rpcByID(spExecuteSQL, nvarcharMaxParam("", "USE otherdb")))
	require.NoError(t, err)

	st := s.describeRPC(requests)
	require.NoError(t, st.refusal)
	require.ErrorIs(t, s.validate(st), ErrDatabaseSwitchBlocked)
}

// TestDynamicSQLIsCheckedNotSteppedOver is the regression test for the second
// bypass: `EXEC(<literal>)` runs the literal's contents as a batch, so the USE
// scan stepped over it as an inert string and every prefix-shaped control
// classified the outer statement as an EXEC that writes nothing.
func TestDynamicSQLIsCheckedNotSteppedOver(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		sql      string
		controls []string
		want     error
	}{
		{
			"USE inside EXEC, full-write grant",
			"EXEC('USE otherdb; SELECT * FROM secret_table')",
			nil, ErrDatabaseSwitchBlocked,
		},
		{
			"USE inside EXEC, every control set",
			"EXEC('USE otherdb')",
			[]string{store.ControlReadOnly, store.ControlBlockDDL, store.ControlBlockCopy},
			ErrDatabaseSwitchBlocked,
		},
		{
			"write inside EXEC under read_only",
			"EXEC('DELETE FROM t')",
			[]string{store.ControlReadOnly},
			shared.ErrReadOnlyViolation,
		},
		{
			"DDL inside EXECUTE under block_ddl",
			"EXECUTE('DROP TABLE t')",
			[]string{store.ControlBlockDDL},
			shared.ErrDDLBlocked,
		},
		{
			"unicode literal",
			"EXEC(N'DELETE FROM t')",
			[]string{store.ControlReadOnly},
			shared.ErrReadOnlyViolation,
		},
		{
			"doubled quotes inside the literal",
			"EXEC('DELETE FROM t WHERE name = ''O''''Brien''')",
			[]string{store.ControlReadOnly},
			shared.ErrReadOnlyViolation,
		},
		{
			"space before the paren",
			"EXEC ('DELETE FROM t')",
			[]string{store.ControlReadOnly},
			shared.ErrReadOnlyViolation,
		},
		{
			"mid-batch",
			"SELECT 1; EXEC('DELETE FROM t')",
			[]string{store.ControlReadOnly},
			shared.ErrReadOnlyViolation,
		},
		{
			"bulk copy inside EXEC under block_copy",
			"EXEC('BULK INSERT t FROM ''f.dat''')",
			[]string{store.ControlBlockCopy},
			ErrBulkCopyBlocked,
		},
		{
			// sp_executesql as batch text rather than as an RPC. The RPC form
			// was always enforced; this spelling was not.
			"sp_executesql as batch text",
			"EXEC sp_executesql N'DELETE FROM t'",
			[]string{store.ControlReadOnly},
			shared.ErrReadOnlyViolation,
		},
		{
			"sp_executesql as batch text, qualified",
			"EXEC sys.sp_executesql N'USE otherdb'",
			nil, ErrDatabaseSwitchBlocked,
		},
		// T-SQL takes any procedure's arguments by name, in any order. Reading
		// only the positional slot let every one of these walk past as an inert
		// literal — the same gap the RPC path had already closed, re-opened by
		// a second implementation that did not inherit its alias list.
		{
			"named @stmt",
			"EXEC sp_executesql @stmt = N'DROP TABLE Foo'",
			[]string{store.ControlBlockDDL},
			shared.ErrDDLBlocked,
		},
		{
			"named @statement",
			"EXEC sp_executesql @statement = N'USE otherdb'",
			nil, ErrDatabaseSwitchBlocked,
		},
		{
			"named @tsql, sys-qualified",
			"EXEC sys.sp_executesql @tsql = N'DROP TABLE Foo'",
			[]string{store.ControlBlockDDL},
			shared.ErrDDLBlocked,
		},
		{
			"params before the statement",
			"EXEC sp_executesql @params = N'@x int', @stmt = N'DROP TABLE Foo'",
			[]string{store.ControlBlockDDL},
			shared.ErrDDLBlocked,
		},
		{
			"statement before the params",
			"EXEC sp_executesql @stmt = N'DELETE FROM t', @params = N'@x int'",
			[]string{store.ControlReadOnly},
			shared.ErrReadOnlyViolation,
		},
		{
			"no whitespace around the equals",
			"EXEC sp_executesql @stmt=N'USE otherdb',@params=N'@x int'",
			nil, ErrDatabaseSwitchBlocked,
		},
		{
			"comments around the equals",
			"EXEC sp_executesql /*c*/@stmt/*c*/=/*c*/N'USE otherdb'",
			nil, ErrDatabaseSwitchBlocked,
		},
		{
			"the batch carries on after the call",
			"EXEC sp_executesql @stmt = N'USE otherdb'\nSELECT 2",
			nil, ErrDatabaseSwitchBlocked,
		},
		{
			// The keyword says a statement is being run and dbbat cannot find
			// which argument it is. "Nothing to check" is the one answer that
			// must never come out of that.
			"statement argument nowhere to be found",
			"EXEC sp_executesql @params = N'@x int'",
			nil, shared.ErrDynamicSQLNotCheckable,
		},
		{
			// One level is unwrapped; a second is refused rather than unwrapped
			// further, because stopping silently would be the same hole again.
			"nested dynamic SQL fails closed",
			"EXEC('EXEC(''DROP TABLE t'')')",
			nil, shared.ErrDynamicSQLNotCheckable,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			s := switchSession(t)
			s.grant = grantWithControls(tc.controls...)

			require.ErrorIs(t, s.validate(statement{text: tc.sql, enforce: []string{tc.sql}}), tc.want)
		})
	}
}

// TestBenignDynamicSQLStillRuns is the other half, and it matters as much: this
// must not become a blanket refusal of dynamic SQL. A read under a read-only
// grant is allowed whether it is spelled directly or through EXEC.
func TestBenignDynamicSQLStillRuns(t *testing.T) {
	t.Parallel()

	for _, sql := range []string{
		"EXEC('SELECT 1')",
		"EXECUTE('SELECT * FROM t WHERE name = ''O''''Brien''')",
		"EXEC sp_executesql N'SELECT @a', N'@a int', @a = 1",
		"EXEC sp_executesql @stmt = N'SELECT @a', @params = N'@a int', @a = 1",
		"EXEC('USE AppDb; SELECT 1')",
		// A procedure call is refused under read_only (ErrOpaqueProcedureBlocked,
		// see TestSQLBatchEnforcement), not for being dynamic SQL; a return-code
		// capture of a SQL-carrying procedure stays a read.
		"EXEC @rc = sp_executesql N'SELECT 1'",
		// An all-literal concatenation is decidable: the operands are written
		// apart and the server runs them joined, so the fold reads the statement
		// the server will run — and a benign one stays benign.
		"EXEC('SELECT ' + '1')",
	} {
		t.Run(sql, func(t *testing.T) {
			t.Parallel()

			s := switchSession(t)
			s.grant = grantWithControls(store.ControlReadOnly)

			require.NoError(t, s.validate(statement{text: sql, enforce: []string{sql}}))
		})
	}
}

// opaqueDynamicSQL are the forms whose payload dbbat cannot read statically. The
// text is assembled by the server from values dbbat never sees, so nothing about
// what they run is decidable.
var opaqueDynamicSQL = []string{
	"EXEC(@sql)",
	"EXEC('USE ' + @db)",
	"EXEC sp_executesql @sql",
	"EXEC sp_executesql @stmt = @sql",
	"EXEC sp_executesql @stmt = N'USE ' + @db",
	"EXEC sp_prepare @handle OUT, NULL, @sql, 1",
}

// TestOpaqueDynamicSQLIsRefusedUnderReadOnlyOrBlockDDL: "dbbat cannot tell what
// this runs" must not resolve to "allow" for a grant that says the session may
// not write or may not change schema. The refusal names its own cause, so an
// operator can tell it from an ordinary blocked write.
func TestOpaqueDynamicSQLIsRefusedUnderReadOnlyOrBlockDDL(t *testing.T) {
	t.Parallel()

	for _, control := range []string{store.ControlReadOnly, store.ControlBlockDDL} {
		for _, sql := range opaqueDynamicSQL {
			t.Run(control+" "+sql, func(t *testing.T) {
				t.Parallel()

				s := switchSession(t)
				s.grant = grantWithControls(control)

				require.ErrorIs(t,
					s.validate(statement{text: sql, enforce: []string{sql}}),
					shared.ErrDynamicSQLOpaque)
			})
		}
	}
}

// TestOpaqueDynamicSQLRunsWithoutThoseTwoControls is the boundary the refusal
// above is not allowed to cross. `block_copy` alone, and a grant with no controls
// at all, are unaffected: dynamic SQL defeats neither, so refusing there would be
// blast radius bought for nothing — ORMs and migration tools build SQL at run
// time constantly.
func TestOpaqueDynamicSQLRunsWithoutThoseTwoControls(t *testing.T) {
	t.Parallel()

	for _, controls := range [][]string{nil, {store.ControlBlockCopy}} {
		label := "no controls"
		if len(controls) > 0 {
			label = controls[0]
		}

		for _, sql := range opaqueDynamicSQL {
			t.Run(label+" "+sql, func(t *testing.T) {
				t.Parallel()

				s := switchSession(t)
				s.grant = grantWithControls(controls...)

				require.NoError(t, s.validate(statement{text: sql, enforce: []string{sql}}))
			})
		}
	}
}

// TestDynamicSQLPayloadIsClassifiedLikeTheOuterStatement pins the table the spec
// measured: every one of these was allowed under a grant carrying both
// read_only and block_ddl, because the classification is prefix-shaped and the
// prefix was EXEC.
func TestDynamicSQLPayloadIsClassifiedLikeTheOuterStatement(t *testing.T) {
	t.Parallel()

	tests := []struct {
		sql  string
		want error
	}{
		{"DELETE FROM t", shared.ErrReadOnlyViolation},
		{"EXEC('DELETE FROM t')", shared.ErrReadOnlyViolation},
		{"EXEC('DELETE ' + 'FROM t')", shared.ErrReadOnlyViolation},
		{"EXEC(N'DELETE ' + N'FROM t')", shared.ErrReadOnlyViolation},
		{"EXEC sp_prepare @handle OUT, NULL, N'DROP TABLE Foo', 1", shared.ErrReadOnlyViolation},
		{"EXEC sp_prepexec @handle OUT, NULL, N'DELETE FROM t'", shared.ErrReadOnlyViolation},
		{"EXEC sp_cursorprepare @handle OUT, NULL, N'DROP TABLE Foo', 1", shared.ErrReadOnlyViolation},
		{"EXEC sp_cursoropen @cursor OUT, N'DELETE FROM t', 1, 1", shared.ErrReadOnlyViolation},
		{"EXEC sp_cursorprepexec @h OUT, @c OUT, NULL, N'DROP TABLE Foo', 1", shared.ErrReadOnlyViolation},
	}

	for _, tc := range tests {
		t.Run(tc.sql, func(t *testing.T) {
			t.Parallel()

			s := switchSession(t)
			s.grant = grantWithControls(store.ControlReadOnly, store.ControlBlockDDL)

			require.ErrorIs(t, s.validate(statement{text: tc.sql, enforce: []string{tc.sql}}), tc.want)
		})
	}
}

// TestUseWithoutAResolvedDatabaseIsRefused: with no session database there is
// nothing to compare against, and "cannot tell" is refused, never allowed.
func TestUseWithoutAResolvedDatabaseIsRefused(t *testing.T) {
	t.Parallel()

	s := sessionWithGrant(t, grantWithControls())

	require.ErrorIs(t,
		s.validate(statement{text: "USE otherdb", enforce: []string{"USE otherdb"}}),
		ErrDatabaseSwitchBlocked)
}

// TestUnclassifiedWriteVerbsAreRefusedThroughTheSession runs the T-SQL verbs
// the controls once missed through the session's own check, dynamic forms
// included: DENY/UPDATETEXT/WRITETEXT/DISABLE TRIGGER under read_only, BACKUP
// and RESTORE under every grant.
func TestUnclassifiedWriteVerbsAreRefusedThroughTheSession(t *testing.T) {
	t.Parallel()

	readOnly := grantWithControls(store.ControlReadOnly)
	full := grantWithControls()

	tests := []struct {
		sql   string
		grant *store.Grant
		want  error
	}{
		{"DENY SELECT ON t TO public", readOnly, shared.ErrReadOnlyViolation},
		{"EXEC('DENY SELECT ON t TO public')", readOnly, shared.ErrReadOnlyViolation},
		{"EXEC sp_executesql N'WRITETEXT t.c @p ''x'''", readOnly, shared.ErrReadOnlyViolation},
		{"SELECT 1 DISABLE TRIGGER trg ON t", readOnly, shared.ErrReadOnlyViolation},
		{"BACKUP DATABASE d TO DISK = 'x.bak'", full, shared.ErrMSSQLPatternBlocked},
		{"EXEC('RESTORE DATABASE d FROM DISK = ''x.bak'' WITH REPLACE')", full, shared.ErrMSSQLPatternBlocked},
		{"EXEC sp_executesql N'BACKUP DATABASE d TO DISK = ''x.bak'''", full, shared.ErrMSSQLPatternBlocked},
	}

	for _, tc := range tests {
		t.Run(tc.sql, func(t *testing.T) {
			t.Parallel()

			s := switchSession(t)
			s.grant = tc.grant

			require.ErrorIs(t, s.validate(statement{text: tc.sql, enforce: []string{tc.sql}}), tc.want)
		})
	}
}
