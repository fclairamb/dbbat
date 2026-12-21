package shared

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/fclairamb/dbbat/internal/store"
)

// TestValidateMSSQLBatch_RefusesLaterStatements is the regression test: a T-SQL
// batch needs no separator, so a write or DDL statement behind a read is part of
// the same SQLBatch, and the leading-keyword check never reads it.
func TestValidateMSSQLBatch_RefusesLaterStatements(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		sql     string
		control string
		want    error
	}{
		{"SELECT 1; DELETE FROM t", store.ControlReadOnly, ErrReadOnlyViolation},
		{"SELECT 1\nUPDATE t SET a = 1", store.ControlReadOnly, ErrReadOnlyViolation},
		{"DECLARE @n int = 1 INSERT INTO t VALUES (@n)", store.ControlReadOnly, ErrReadOnlyViolation},
		{"SELECT 1 /* c */ MERGE INTO t USING s ON 1 = 1 WHEN MATCHED THEN DELETE;", store.ControlReadOnly, ErrReadOnlyViolation},
		{"SELECT 1;DROP TABLE t", store.ControlReadOnly, ErrReadOnlyViolation},
		{"SELECT 1 GRANT SELECT ON t TO public", store.ControlReadOnly, ErrReadOnlyViolation},
		{"SELECT 1; DROP TABLE t", store.ControlBlockDDL, ErrDDLBlocked},
		{"SELECT 1\ncreate table t (a int)", store.ControlBlockDDL, ErrDDLBlocked},
		{"SELECT 1; TRUNCATE TABLE t", store.ControlBlockDDL, ErrDDLBlocked},
		// A literal left open fails closed rather than hiding the rest.
		{"SELECT 'open", store.ControlReadOnly, ErrReadOnlyViolation},
		{"SELECT [open", store.ControlBlockDDL, ErrDDLBlocked},
	} {
		t.Run(tc.sql, func(t *testing.T) {
			t.Parallel()

			require.ErrorIs(t, ValidateMSSQLBatch(tc.sql, controlGrant(tc.control)), tc.want)
		})
	}
}

// TestValidateMSSQLBatch_AllowsReads is the positive control: the keywords are
// reserved words, so every place a read can carry one is stepped over.
func TestValidateMSSQLBatch_AllowsReads(t *testing.T) {
	t.Parallel()

	for _, sql := range []string{
		"SELECT 1",
		"SELECT 'DELETE FROM t'",
		"SELECT N'x; DROP TABLE t'",
		`SELECT "delete" FROM t`,
		"SELECT [update], [drop table] FROM t",
		"SELECT t.delete FROM t",
		"DECLARE @update int = 1; SELECT @update",
		"SELECT * FROM #insert",
		"SELECT last_user_update, user_updates FROM sys.dm_db_index_usage_stats",
		"SELECT REPLACE(name, 'a', 'b') FROM t",
		"SELECT a FROM t INNER MERGE JOIN u ON t.id = u.id",
		"SELECT a FROM t JOIN u ON t.id = u.id OPTION (MERGE JOIN)",
		"SELECT a FROM t UNION SELECT a FROM u OPTION (MERGE UNION)",
		"SELECT 1 -- then DELETE FROM t",
		"SELECT 1 /* DROP TABLE t */",
		"SELECT inserted.a, deleted.a FROM t",
	} {
		t.Run(sql, func(t *testing.T) {
			t.Parallel()

			require.NoError(t, ValidateMSSQLBatch(sql, controlGrant(store.ControlReadOnly, store.ControlBlockDDL)))
		})
	}
}

// TestValidateMSSQLBatch_FullWriteGrantUntouched: no control, no scan.
func TestValidateMSSQLBatch_FullWriteGrantUntouched(t *testing.T) {
	t.Parallel()

	require.NoError(t, ValidateMSSQLBatch("SELECT 1; DELETE FROM t; DROP TABLE t", controlGrant()))
	require.NoError(t, ValidateMSSQLBatch("SELECT 1; DELETE FROM t", controlGrant(store.ControlBlockDDL)))
}

// TestValidateMSSQLBatch_BlocksPasswordChange pins SQL Server's password-change
// spellings, which carry no ALTER USER/ROLE prefix the shared classifier knows:
// refused whatever the grant, because every dbbat session shares the one
// upstream login. A full-write grant was the hole.
func TestValidateMSSQLBatch_BlocksPasswordChange(t *testing.T) {
	t.Parallel()

	grants := map[string]*store.Grant{
		"full write": controlGrant(),
		"read_only":  controlGrant(store.ControlReadOnly),
		"block_ddl":  controlGrant(store.ControlBlockDDL),
	}
	refused := []string{
		"ALTER LOGIN l WITH PASSWORD = 'x'",
		"ALTER LOGIN l WITH PASSWORD = 'x' OLD_PASSWORD = 'y'",
		"ALTER LOGIN [my login] WITH PASSWORD = 0x0200AB HASHED",
		"alter login l with password = 'x'",
		"ALTER LOGIN l WITH NAME = l2, PASSWORD = 'x'",
		"CREATE LOGIN l2 WITH PASSWORD = 'x'",
		"ALTER USER u WITH PASSWORD = 'x'",
		"CREATE USER u2 WITH PASSWORD = 'x'",
		"ALTER/**/LOGIN l WITH PASSWORD = 'x'",
		"ALTER LOGIN l /* c */ WITH -- c\n PASSWORD = 'x'",
		"ALTER\nLOGIN l\nWITH\nPASSWORD = 'x'",
		// The second statement of a batch, with and without a separator.
		"SELECT 1; ALTER LOGIN l WITH PASSWORD = 'x'",
		"SELECT 1\nALTER LOGIN l WITH PASSWORD = 'x'",
		"DECLARE @p sysname = N'x' ALTER LOGIN l WITH PASSWORD = @p",
		// A name left open while armed fails closed.
		"ALTER LOGIN [open WITH PASSWORD = 'x'",
	}

	for name, grant := range grants {
		for _, sql := range refused {
			require.ErrorIs(t, ValidateMSSQLBatch(sql, grant), ErrPasswordChangeBlocked, "%s: %s", name, sql)
		}
	}

	full := grants["full write"]
	for _, sql := range []string{
		"ALTER LOGIN l DISABLE",
		"ALTER LOGIN l ENABLE; SELECT 1",
		"ALTER USER u WITH DEFAULT_SCHEMA = s",
		"CREATE LOGIN l2 FROM WINDOWS",
		"CREATE USER u2 FROM LOGIN l2",
		"SELECT password FROM t",
		"SELECT [password] FROM users WHERE name = 'ALTER LOGIN'",
		"ALTER TABLE t ADD password nvarchar(100)",
		"ALTER LOGIN l DISABLE; SELECT password FROM t",
		"SELECT 'ALTER LOGIN l WITH PASSWORD = x'",
		"UPDATE t SET old_password = 'x'",
	} {
		require.NoError(t, ValidateMSSQLBatch(sql, full), "should allow: %s", sql)
	}

	// ALTER LOGIN without a password is still DDL: refused by the controls
	// alone, exactly as before.
	require.ErrorIs(t, ValidateMSSQLBatch("ALTER LOGIN l DISABLE", grants["read_only"]), ErrReadOnlyViolation)
	require.ErrorIs(t, ValidateMSSQLBatch("ALTER LOGIN l DISABLE", grants["block_ddl"]), ErrDDLBlocked)
}

// TestValidateMSSQLBatch_BlocksPasswordChangeInDynamicSQL pins the unwrapped
// payload: the SQL Server proxy runs ValidateMSSQLBatch over every statement
// MSSQLDynamicSQL lifts out of the batch, so sp_executesql cannot carry one.
func TestValidateMSSQLBatch_BlocksPasswordChangeInDynamicSQL(t *testing.T) {
	t.Parallel()

	full := controlGrant()

	for _, sql := range []string{
		"EXEC sp_executesql N'ALTER LOGIN l WITH PASSWORD = ''x'''",
		"EXEC (N'ALTER LOGIN l WITH PASSWORD = ''x''')",
		"SELECT 1; EXECUTE sys.sp_executesql N'CREATE LOGIN l2 WITH PASSWORD = ''x'''",
	} {
		// The batch's own text is a call with a literal: it reads clean.
		require.NoError(t, ValidateMSSQLBatch(sql, full), sql)

		dyn, readable := MSSQLDynamicSQL(sql)
		err := ValidateDynamicSQL(dyn, readable, full, func(text string) error {
			return ValidateMSSQLBatch(text, full)
		})
		require.ErrorIs(t, err, ErrPasswordChangeBlocked, sql)
	}
}

// mssqlUnclassifiedWrites are the T-SQL statements that write, or change the
// database or its permissions, without any keyword the controls first listed.
var mssqlUnclassifiedWrites = []string{
	"DENY SELECT ON t TO public",
	"UPDATETEXT t.c @ptr 0 NULL 'x'",
	"WRITETEXT t.c @ptr 'x'",
	"DISABLE TRIGGER audit_trg ON t",
	"enable trigger all on database",
	"DISABLE /* c */ TRIGGER audit_trg ON t",
}

// mssqlAlwaysBlocked are refused whatever the grant (mssqlBlockedPatterns).
var mssqlAlwaysBlocked = []string{
	"RESTORE DATABASE d FROM DISK = 'x.bak' WITH REPLACE",
	"BACKUP DATABASE d TO DISK = 'x.bak'",
	"backup database other TO URL = 'https://acme.example/x.bak'",
}

// mssqlStatementForms puts a statement first, second in a batch, and inside
// both dynamic-SQL wrappers.
func mssqlStatementForms(stmt string) []string {
	quoted := strings.ReplaceAll(stmt, "'", "''")

	return []string{
		stmt,
		"SELECT 1\n" + stmt,
		"EXEC('" + quoted + "')",
		"EXEC sp_executesql N'" + quoted + "'",
	}
}

// validateMSSQLWithDynamic is checkStatement's shape in the proxy: the batch,
// then every dynamic payload through the same check.
func validateMSSQLWithDynamic(sql string, grant *store.Grant) error {
	if err := ValidateMSSQLBatch(sql, grant); err != nil {
		return err
	}

	dyn, readable := MSSQLDynamicSQL(sql)

	return ValidateDynamicSQL(dyn, readable, grant, func(text string) error {
		return ValidateMSSQLBatch(text, grant)
	})
}

func TestValidateMSSQLBatch_RefusesUnclassifiedWrites(t *testing.T) {
	t.Parallel()

	grants := map[string]struct {
		grant *store.Grant
		want  error
	}{
		"read_only":           {controlGrant(store.ControlReadOnly), ErrReadOnlyViolation},
		"block_ddl":           {controlGrant(store.ControlBlockDDL), ErrDDLBlocked},
		"read_only+block_ddl": {controlGrant(store.ControlReadOnly, store.ControlBlockDDL), ErrReadOnlyViolation},
	}

	for name, g := range grants {
		for _, stmt := range mssqlUnclassifiedWrites {
			// DENY, UPDATETEXT and WRITETEXT write data or permissions, not
			// the schema: block_ddl alone lets them through.
			want := g.want
			if name == "block_ddl" && !strings.Contains(strings.ToUpper(stmt), "TRIGGER") {
				want = nil
			}

			for _, sql := range mssqlStatementForms(stmt) {
				t.Run(name+"/"+sql, func(t *testing.T) {
					t.Parallel()

					err := validateMSSQLWithDynamic(sql, g.grant)
					if want == nil {
						require.NoError(t, err)

						return
					}

					require.ErrorIs(t, err, want)
				})
			}
		}
	}
}

func TestValidateMSSQLBatch_BlocksBackupRestoreUnderEveryGrant(t *testing.T) {
	t.Parallel()

	grants := map[string]*store.Grant{
		"full write":          controlGrant(),
		"read_only":           controlGrant(store.ControlReadOnly),
		"block_ddl":           controlGrant(store.ControlBlockDDL),
		"read_only+block_ddl": controlGrant(store.ControlReadOnly, store.ControlBlockDDL),
	}

	for name, grant := range grants {
		for _, stmt := range mssqlAlwaysBlocked {
			for _, sql := range mssqlStatementForms(stmt) {
				t.Run(name+"/"+sql, func(t *testing.T) {
					t.Parallel()

					require.ErrorIs(t, validateMSSQLWithDynamic(sql, grant), ErrMSSQLPatternBlocked)
				})
			}
		}
	}
}

func TestValidateMSSQLBatch_UnclassifiedWriteKeywordsAsReads(t *testing.T) {
	t.Parallel()

	for _, sql := range []string{
		"SELECT [deny], [backup] FROM t",
		"SELECT 'RESTORE DATABASE x' AS note",
		"SELECT 1 -- BACKUP DATABASE x",
		"SELECT disable, [trigger] FROM t",
		"SELECT enable FROM t WHERE disable = 1",
		"SELECT t.backup, @restore FROM t",
	} {
		for _, grant := range []*store.Grant{
			controlGrant(),
			controlGrant(store.ControlReadOnly),
			controlGrant(store.ControlBlockDDL),
			controlGrant(store.ControlReadOnly, store.ControlBlockDDL),
		} {
			require.NoError(t, validateMSSQLWithDynamic(sql, grant), sql)
		}
	}
}

func TestValidateMSSQLBatch_FullWriteAllowsUnclassifiedWrites(t *testing.T) {
	t.Parallel()

	for _, stmt := range mssqlUnclassifiedWrites {
		for _, sql := range mssqlStatementForms(stmt) {
			require.NoError(t, validateMSSQLWithDynamic(sql, controlGrant()), sql)
		}
	}
}

func TestMSSQLBatchTogglesTrigger_UnterminatedFailsClosed(t *testing.T) {
	t.Parallel()

	require.True(t, mssqlBatchTogglesTrigger("SELECT 'open"))
	require.True(t, mssqlBatchTogglesTrigger("SELECT [open"))
	require.False(t, mssqlBatchTogglesTrigger("SELECT disable [trigger]"))
}

// An open literal under a full-write grant is the server's syntax error, not
// a blocked statement: the always-on scan does not fail closed.
func TestValidateMSSQLBatch_OpenLiteralFullWriteAllowed(t *testing.T) {
	t.Parallel()

	require.NoError(t, ValidateMSSQLBatch("SELECT 'open", controlGrant()))
	require.NoError(t, ValidateMSSQLBatch("SELECT [open", controlGrant()))
}

// mssqlInstanceAdmin are refused whatever the grant (mssqlBlockedStatements).
var mssqlInstanceAdmin = []string{
	"SHUTDOWN",
	"SHUTDOWN WITH NOWAIT",
	"shutdown",
	"RECONFIGURE",
	"RECONFIGURE WITH OVERRIDE",
}

func TestValidateMSSQLBatch_BlocksInstanceAdminUnderEveryGrant(t *testing.T) {
	t.Parallel()

	grants := map[string]*store.Grant{
		"full write":          controlGrant(),
		"read_only":           controlGrant(store.ControlReadOnly),
		"block_ddl":           controlGrant(store.ControlBlockDDL),
		"read_only+block_ddl": controlGrant(store.ControlReadOnly, store.ControlBlockDDL),
	}

	for name, grant := range grants {
		for _, stmt := range mssqlInstanceAdmin {
			forms := append(mssqlStatementForms(stmt),
				"SELECT 1 "+stmt,
				"SELECT a FROM t "+stmt,
				"SELECT 1;"+stmt,
				"IF 1 = 1 BEGIN "+stmt+" END",
				"IF (1 = 1) "+stmt,
				"IF 1 = 0 SELECT 1 ELSE "+stmt,
				"BEGIN TRY "+stmt+" END TRY BEGIN CATCH SELECT 1 END CATCH",
				"SET NOCOUNT ON "+stmt,
				"SELECT 'x' "+stmt,
				"SELECT [a] "+stmt,
				"SELECT 1 /* c */ "+stmt,
			)
			for _, sql := range forms {
				t.Run(name+"/"+sql, func(t *testing.T) {
					t.Parallel()

					require.ErrorIs(t, validateMSSQLWithDynamic(sql, grant), ErrMSSQLPatternBlocked)
				})
			}
		}
	}
}

func TestValidateMSSQLBatch_AdminDBCC(t *testing.T) {
	t.Parallel()

	for _, stmt := range []string{
		"DBCC SHRINKDATABASE(x)",
		"dbcc freeproccache",
		"DBCC CHECKDB (d, REPAIR_ALLOW_DATA_LOSS)",
		"DBCC TRACEON (3604)",
		"DBCC",
	} {
		for _, sql := range mssqlStatementForms(stmt) {
			t.Run(sql, func(t *testing.T) {
				t.Parallel()

				require.ErrorIs(t, validateMSSQLWithDynamic(sql, controlGrant(store.ControlReadOnly)), ErrReadOnlyViolation)
				require.ErrorIs(t, validateMSSQLWithDynamic(sql, controlGrant(store.ControlBlockDDL)), ErrDDLBlocked)
				require.NoError(t, validateMSSQLWithDynamic(sql, controlGrant()))
			})
		}
	}

	// The read-only subcommands stay allowed under the restricting grants.
	for _, sql := range []string{
		"DBCC SHOW_STATISTICS ('t', ix)",
		"DBCC USEROPTIONS",
		"dbcc sqlperf(logspace)",
		"DBCC INPUTBUFFER (52)",
		"DBCC OPENTRAN",
	} {
		require.NoError(t, ValidateMSSQLBatch(sql, controlGrant(store.ControlReadOnly, store.ControlBlockDDL)), sql)
	}

	// An open literal behind DBCC fails closed under a restricting grant.
	require.ErrorIs(t, ValidateMSSQLBatch("DBCC SHOW_STATISTICS ('t", controlGrant(store.ControlReadOnly)), ErrReadOnlyViolation)
}

// TestValidateMSSQLBatch_InstanceAdminWordsAsNames is the positive control:
// the verbs only count where a statement starts.
func TestValidateMSSQLBatch_InstanceAdminWordsAsNames(t *testing.T) {
	t.Parallel()

	grants := []*store.Grant{
		controlGrant(),
		controlGrant(store.ControlReadOnly),
		controlGrant(store.ControlBlockDDL),
		controlGrant(store.ControlReadOnly, store.ControlBlockDDL),
	}

	for _, sql := range []string{
		"SELECT shutdown, reconfigure FROM t",
		"SELECT [shutdown] FROM t",
		"SELECT 'SHUTDOWN'",
		"SELECT N'RECONFIGURE; DBCC SHRINKDATABASE(x)'",
		"DECLARE @shutdown int",
		"SELECT t.shutdown, t.dbcc FROM t",
		"SELECT a AS [shutdown] FROM t",
		"SELECT a FROM t WHERE shutdown = 1 AND reconfigure > 0 OR dbcc IN (1)",
		"SELECT a FROM t JOIN shutdown s ON s.id = t.id",
		"SELECT COALESCE(shutdown, 0) + reconfigure FROM t",
		"SELECT * FROM #shutdown",
		"SELECT 1 -- SHUTDOWN",
		"WITH shutdown AS (SELECT 1 AS a) SELECT a FROM shutdown",
		"SELECT CASE WHEN shutdown = 1 THEN dbcc END FROM t",
	} {
		for _, grant := range grants {
			require.NoError(t, validateMSSQLWithDynamic(sql, grant), sql)
		}
	}
}

func TestMSSQLAtStatementStart(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		sql  string
		want bool
	}{
		{"X", true},
		{"  X", true},
		{"SELECT 1; X", true},
		{"BEGIN X", true},
		{"IF (a) X", true},
		{"SELECT a X", true},
		{"SELECT X", false},
		{"SELECT a, X", false},
		{"SELECT f(X", false},
		{"SELECT a = X", false},
		{"select a from X", false},
		{"SELECT @v X", true},
		{"SELECT t.select X", true},
	} {
		require.Equal(t, tc.want, mssqlAtStatementStart(tc.sql, len(tc.sql)-1), tc.sql)
	}
}

// A stored program body runs later (`EXEC p`, the DDL event), so SHUTDOWN and
// RECONFIGURE behind the AS that closes its header are refused like at a
// statement start, under a full-write grant too.
func TestValidateMSSQLBatch_BlocksInstanceAdminInStoredProgramBody(t *testing.T) {
	t.Parallel()

	for _, stmt := range []string{
		"CREATE PROCEDURE p AS SHUTDOWN",
		"CREATE PROCEDURE p AS RECONFIGURE",
		"CREATE TRIGGER tr ON DATABASE FOR CREATE_TABLE AS SHUTDOWN",
		"CREATE OR ALTER PROC p @x INT = 1 WITH EXECUTE AS OWNER AS reconfigure WITH OVERRIDE",
		"ALTER FUNCTION f() RETURNS INT AS\nSHUTDOWN",
	} {
		for _, sql := range mssqlStatementForms(stmt) {
			t.Run(sql, func(t *testing.T) {
				t.Parallel()

				require.ErrorIs(t, validateMSSQLWithDynamic(sql, controlGrant()), ErrMSSQLPatternBlocked)
			})
		}
	}

	// A bare `AS shutdown` alias is a syntax error to SQL Server (the word is
	// reserved), so refusing it loses nothing.
	require.ErrorIs(t, ValidateMSSQLBatch("SELECT a AS shutdown FROM t", controlGrant()), ErrMSSQLPatternBlocked)

	// Positive controls: a body without them, and aliases.
	for _, sql := range []string{
		"CREATE PROCEDURE p AS SELECT 1",
		"EXEC('CREATE PROCEDURE p AS SELECT 1')",
		"SELECT name AS n FROM t",
		"SELECT [shutdown] AS [reconfigure] FROM t",
		"SELECT 1 AS shutdown_count",
	} {
		require.NoError(t, validateMSSQLWithDynamic(sql, controlGrant()), sql)
	}
}

func TestMSSQLWordBefore(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		sql  string
		want string
	}{
		{"X", ""},
		{"p AS  X", "AS"},
		{"t.as X", ""},
		{"1; X", ""},
		{"[as] X", ""},
	} {
		require.Equal(t, tc.want, mssqlWordBefore(tc.sql, len(tc.sql)-1), tc.sql)
	}
}

// DBCC SQLPERF(…, CLEAR) resets instance-wide statistics: refused under the
// restricting grants, while the reading forms stay allowed.
func TestValidateMSSQLBatch_SQLPerfClear(t *testing.T) {
	t.Parallel()

	for _, sql := range []string{
		"DBCC SQLPERF('sys.dm_os_wait_stats', CLEAR)",
		"dbcc sqlperf ( 'sys.dm_os_latch_stats' , clear )",
		"DBCC SQLPERF('a)b', CLEAR)",
		"DBCC SQLPERF('open",
	} {
		require.ErrorIs(t, ValidateMSSQLBatch(sql, controlGrant(store.ControlReadOnly)), ErrReadOnlyViolation, sql)
		require.ErrorIs(t, ValidateMSSQLBatch(sql, controlGrant(store.ControlBlockDDL)), ErrDDLBlocked, sql)
	}

	for _, sql := range []string{
		"DBCC SQLPERF(LOGSPACE)",
		"DBCC SQLPERF",
		"DBCC SQLPERF('clear')",
		"DBCC SQLPERF(@clear)",
		"DBCC SQLPERF(LOGSPACE",
		"DBCC SQLPERF(LOGSPACE) SELECT clear FROM t",
	} {
		require.NoError(t, ValidateMSSQLBatch(sql, controlGrant(store.ControlReadOnly)), sql)
	}
}
