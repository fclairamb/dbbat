package shared

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fclairamb/dbbat/internal/approval"
	"github.com/fclairamb/dbbat/internal/events"
	"github.com/fclairamb/dbbat/internal/store"
)

// TestDynamicSQLMarker is the spec's measured table, through the helper every
// proxy builds its row with. The fourth SQL Server row is ordinary application
// code: the marker means "dbbat could not read what ran", never "this is
// suspicious".
func TestDynamicSQLMarker(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		syntax SQLSyntax
		sql    string
		marked bool
	}{
		{"mssql direct backup", SyntaxMSSQL, "BACKUP DATABASE sales TO DISK = '/tmp/s.bak'", false},
		{"mssql literal exec", SyntaxMSSQL, "EXEC('BACKUP DATABASE sales TO DISK = ''/tmp/s.bak''')", false},
		{
			"mssql exec of a variable",
			SyntaxMSSQL,
			"DECLARE @v nvarchar(max) = N'BACK' + N'UP DATABASE sales TO DISK = ''/tmp/s.bak'''; EXEC(@v)",
			true,
		},
		{
			"mssql sp_executesql of a variable",
			SyntaxMSSQL,
			"DECLARE @sql nvarchar(max) = N'SELECT * FROM t WHERE r = @r'; EXEC sp_executesql @sql, N'@r int', @r = 4",
			true,
		},
		{"mssql sp_executesql of a literal", SyntaxMSSQL, "EXEC sp_executesql N'SELECT * FROM t WHERE r = @r', N'@r int', @r = 4", false},
		{"mssql procedure call", SyntaxMSSQL, "EXEC dbo.Recalc", false},
		{"mssql plain select", SyntaxMSSQL, "SELECT 1", false},
		{
			"oracle execute immediate of a variable",
			SyntaxOracle,
			"DECLARE v VARCHAR2(200) := 'DELETE FROM t'; BEGIN EXECUTE IMMEDIATE v; END;",
			true,
		},
		{"oracle execute immediate of a literal", SyntaxOracle, "BEGIN EXECUTE IMMEDIATE 'SELECT 1 FROM DUAL'; END;", false},
		{"oracle dbms_sql.parse of a variable", SyntaxOracle, "BEGIN DBMS_SQL.PARSE(c, v_stmt, DBMS_SQL.NATIVE); END;", true},
		{"oracle procedure block", SyntaxOracle, "BEGIN my_pkg.read_data(:1, :2); END;", false},
		{"mysql prepare from a variable", SyntaxMySQL, "PREPARE s FROM @v", true},
		{"mysql prepare from a literal", SyntaxMySQL, "PREPARE s FROM 'SELECT 1'", false},
		{"mariadb execute immediate of a variable", SyntaxMySQL, "EXECUTE IMMEDIATE @sql", true},
		// The EXECUTE half carries no text: the MySQL proxy marks it from session
		// state (Session.dynamicSQLMarker), never this helper.
		{"mysql execute of a name", SyntaxMySQL, "EXECUTE s", false},
		{"mysql plain select", SyntaxMySQL, "SELECT 1", false},
		// PostgreSQL has no extractor: never marked, even on a text that would
		// be opaque elsewhere.
		{"postgres", SyntaxPostgres, "EXEC(@v)", false},
		// Unreadable is not opaque: refused under every grant, and the row's
		// error says why.
		{"mssql nested dynamic sql", SyntaxMSSQL, "EXEC('EXEC(''SELECT 1'')')", false},
		{"mysql unterminated prepare", SyntaxMySQL, "PREPARE s FROM 'SELECT 1", false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			got := DynamicSQLMarker(tc.syntax, tc.sql)
			if !tc.marked {
				assert.Nil(t, got)

				return
			}

			require.NotNil(t, got)
			assert.Equal(t, store.DynamicSQLOpaque, *got)
		})
	}
}

// TestDynamicSQLMarkerReadsEveryText: SQL Server hands over several texts (an
// RPC batch, a prepared handle's SQL), and any one of them marks the row.
func TestDynamicSQLMarkerReadsEveryText(t *testing.T) {
	t.Parallel()

	assert.Nil(t, DynamicSQLMarker(SyntaxMSSQL))
	assert.Nil(t, DynamicSQLMarker(SyntaxMSSQL, "", "SELECT 1"))
	require.NotNil(t, DynamicSQLMarker(SyntaxMSSQL, "SELECT 1", "EXEC(@v)"))
}

// TestDynamicSQLMarkerReturnsAFreshPointer: two rows must never share the field.
func TestDynamicSQLMarkerReturnsAFreshPointer(t *testing.T) {
	t.Parallel()

	a := DynamicSQLMarker(SyntaxMSSQL, "EXEC(@v)")
	b := DynamicSQLMarker(SyntaxMSSQL, "EXEC(@v)")

	require.NotNil(t, a)
	require.NotNil(t, b)
	assert.NotSame(t, a, b)
}

// TestDynamicSQLMarkerAgreesWithTheControl pins the helper to the control it is
// the dry run of: what is marked and forwarded under a full-write grant is
// refused with ErrDynamicSQLOpaque under block_opaque_dynamic_sql, and what that
// control refuses with ErrDynamicSQLOpaque is marked. If the two ever read the
// statement differently, `dynamic_sql=opaque` stops predicting what turning the
// control on would break.
func TestDynamicSQLMarkerAgreesWithTheControl(t *testing.T) {
	t.Parallel()

	validators := map[SQLSyntax]func(string, *store.Grant) error{
		SyntaxMSSQL:  validateMSSQL,
		SyntaxOracle: ValidateOracleQuery,
		SyntaxMySQL:  ValidateMySQLQuery,
	}

	statements := []struct {
		syntax SQLSyntax
		sql    string
	}{
		{SyntaxMSSQL, "DECLARE @v nvarchar(max) = N'BACK' + N'UP DATABASE sales'; EXEC(@v)"},
		{SyntaxMSSQL, "DECLARE @sql nvarchar(max) = N'SELECT 1'; EXEC sp_executesql @sql, N'@r int', @r = 4"},
		{SyntaxMSSQL, "EXEC('DELETE FROM ' + @t)"},
		{SyntaxMSSQL, "EXEC sp_executesql N'SELECT 1'"},
		{SyntaxMSSQL, "EXEC dbo.Recalc"},
		{SyntaxMSSQL, "SELECT 1"},
		{SyntaxOracle, "DECLARE v VARCHAR2(200) := 'SELECT 1 FROM DUAL'; BEGIN EXECUTE IMMEDIATE v; END;"},
		{SyntaxOracle, "BEGIN EXECUTE IMMEDIATE 'SELECT 1 FROM DUAL'; END;"},
		{SyntaxOracle, "SELECT 1 FROM DUAL"},
		{SyntaxMySQL, "PREPARE s FROM @v"},
		{SyntaxMySQL, "PREPARE s FROM CONCAT('SELECT ', @c)"},
		{SyntaxMySQL, "EXECUTE IMMEDIATE @sql"},
		{SyntaxMySQL, "PREPARE s FROM 'SELECT 1'"},
		{SyntaxMySQL, "SELECT 1"},
	}

	full := controlGrant()
	blocking := controlGrant(store.ControlBlockOpaqueDynamicSQL)

	for _, tc := range statements {
		t.Run(tc.sql, func(t *testing.T) {
			t.Parallel()

			validate := validators[tc.syntax]
			marked := DynamicSQLMarker(tc.syntax, tc.sql) != nil
			refusedAsOpaque := errors.Is(validate(tc.sql, blocking), ErrDynamicSQLOpaque)

			assert.Equal(t, marked, refusedAsOpaque,
				"marked=%v but refused as opaque under block_opaque_dynamic_sql=%v", marked, refusedAsOpaque)

			if marked {
				require.NoError(t, validate(tc.sql, full),
					"a marked statement is forwarded under a full-write grant")
			}
		})
	}
}

// TestQueryEventCarriesTheDynamicSQLMarker: the live feed says what the row
// says — the marker when set, and no key at all when not, so a client can treat
// its presence as the flag.
func TestQueryEventCarriesTheDynamicSQLMarker(t *testing.T) {
	t.Parallel()

	broker := events.New()
	connUID := uuid.New()
	user := &store.User{UID: uuid.New(), Username: "alice"}
	publisher := NewStreamPublisher(ApprovalDeps{Broker: broker}, connUID, user, "prod")

	sub := broker.Subscribe(func(string, *events.Event) bool { return true }, 64)
	defer sub.Close()
	sub.Subscribe(events.ConnectionQueriesTopic(connUID.String()))

	publisher.Query(uuid.New(), &store.Query{
		ConnectionID: connUID,
		SQLText:      "EXEC(@v)",
		ExecutedAt:   time.Now(),
		DynamicSQL:   DynamicSQLMarker(SyntaxMSSQL, "EXEC(@v)"),
	})

	marked := waitForEventType(t, sub, events.EventQuery)
	assert.Equal(t, store.DynamicSQLOpaque, marked.Data["dynamic_sql"])

	publisher.Query(uuid.New(), &store.Query{
		ConnectionID: connUID,
		SQLText:      "SELECT 1",
		ExecutedAt:   time.Now(),
	})

	plain := waitForEventType(t, sub, events.EventQuery)
	assert.NotContains(t, plain.Data, "dynamic_sql")
}

// TestHoldCarriesTheDynamicSQLMarker: a held statement is sealed at the hold,
// so the marker has to reach CreatePendingQuery, and the pending event says so.
func TestHoldCarriesTheDynamicSQLMarker(t *testing.T) {
	t.Parallel()

	st := &fakeApprovalStore{}
	reg := approval.NewRegistry()
	broker := events.New()
	connUID := uuid.New()
	user := &store.User{UID: uuid.New(), Username: "alice"}

	deps := ApprovalDeps{
		Enabled: true, Store: st, Registry: reg, Broker: broker,
		PollInterval: 10 * time.Millisecond,
	}

	grant := &store.Grant{Definition: &store.GrantDefinition{ApprovalPatterns: []string{`(?i)PREPARE`}}}
	gate := NewApprovalGate(deps, ApprovalDialectMySQL, grant, connUID, user, "prod")

	sub := broker.Subscribe(func(string, *events.Event) bool { return true }, 64)
	defer sub.Close()
	sub.Subscribe(events.ConnectionQueriesTopic(connUID.String()))

	done := make(chan error, 1)

	go func() {
		_, err := gate.Hold(context.Background(), HoldRequest{
			SQL: "PREPARE s FROM @v", Pattern: `(?i)PREPARE`,
			DynamicSQL: DynamicSQLMarker(SyntaxMySQL, "PREPARE s FROM @v"),
			Guard:      NewLimitGuard(nil, nil, nil),
		})
		done <- err
	}()

	pending := waitForPending(t, st)
	require.NotNil(t, pending.DynamicSQL, "the pending row must carry the marker")
	assert.Equal(t, store.DynamicSQLOpaque, *pending.DynamicSQL)

	ev := waitForEventType(t, sub, events.EventApprovalPending)
	assert.Equal(t, store.DynamicSQLOpaque, ev.Data["dynamic_sql"])

	for deadline := time.Now().Add(3 * time.Second); len(reg.Pending()) == 0; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("hold never registered")
		}
	}

	reg.Resolve(approval.Decision{QueryUID: pending.UID, Status: store.ApprovalDenied, At: time.Now()})

	select {
	case err := <-done:
		require.Error(t, err)
	case <-time.After(3 * time.Second):
		t.Fatal("denied hold never returned")
	}
}
