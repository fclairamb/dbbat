package store

import (
	"context"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/modules/postgres"
	"github.com/testcontainers/testcontainers-go/wait"
	"github.com/uptrace/bun"
	"github.com/uptrace/bun/dialect/pgdialect"
	"github.com/uptrace/bun/driver/pgdriver"
	"github.com/uptrace/bun/migrate"

	"github.com/fclairamb/dbbat/internal/migrations"
)

// opaqueMarker is a fresh pointer to DynamicSQLOpaque.
func opaqueMarker() *string {
	marker := DynamicSQLOpaque

	return &marker
}

// TestMarkedQueryChainPayloadKnownAnswer pins the serialization of a row that
// carries the dynamic_sql marker, next to TestQueryChainPayloadKnownAnswer,
// which pins the unmarked one and must keep passing unchanged. The value was
// cross-checked against an independent reimplementation of the canonical
// payload (field tag + big-endian length prefixes, HMAC-SHA256), which also
// reproduces the unmarked known answer.
func TestMarkedQueryChainPayloadKnownAnswer(t *testing.T) {
	t.Parallel()

	const want = "f7c4dfcf1bdc196fc85ad7f79813a16e377dc47060e5a3b23df3b14652955ae7"

	payload, err := markedQueryChainPayload(
		3, katRowUID, katConnUID, "SELECT 1", json.RawMessage(`{"values":["a"]}`),
		katCreatedAt, opaqueMarker(), katPreviousMAC)
	require.NoError(t, err)

	s := &Store{chainKey: katChainKey}
	require.Equal(t, want, hex.EncodeToString(s.chainMAC(payload)))
}

// TestUnmarkedQueryChainPayloadIsThePreMarkerPayload is the property the known
// answer above and TestQueryChainPayloadKnownAnswer pin between them: no marker
// writes nothing, so every row sealed before the column existed still verifies.
// A set marker, including an empty one, moves the MAC.
func TestUnmarkedQueryChainPayloadIsThePreMarkerPayload(t *testing.T) {
	t.Parallel()

	params := json.RawMessage(`{"values":["a"]}`)

	plain, err := queryChainPayload(3, katRowUID, katConnUID, "SELECT 1", params, katCreatedAt, katPreviousMAC)
	require.NoError(t, err)

	unmarked, err := markedQueryChainPayload(
		3, katRowUID, katConnUID, "SELECT 1", params, katCreatedAt, nil, katPreviousMAC)
	require.NoError(t, err)
	require.Equal(t, plain, unmarked)

	marked, err := markedQueryChainPayload(
		3, katRowUID, katConnUID, "SELECT 1", params, katCreatedAt, opaqueMarker(), katPreviousMAC)
	require.NoError(t, err)
	require.NotEqual(t, plain, marked)

	empty := ""
	blank, err := markedQueryChainPayload(
		3, katRowUID, katConnUID, "SELECT 1", params, katCreatedAt, &empty, katPreviousMAC)
	require.NoError(t, err)
	require.NotEqual(t, plain, blank, "an empty marker is present, not absent")
	require.NotEqual(t, marked, blank)
}

// createMarkedChain creates a connection holding an unmarked, a marked and an
// unmarked statement, in that order.
func createMarkedChain(t *testing.T, ctx context.Context, store *Store, suffix string) (*Connection, []*Query) {
	t.Helper()

	user, database := createTestUserAndDatabase(t, ctx, store, "dynsql_"+suffix)

	conn, err := store.CreateConnection(ctx, user.UID, database.UID, "10.0.0.1")
	require.NoError(t, err)

	texts := []struct {
		sql    string
		marker *string
	}{
		{"SELECT 1", nil},
		{"DECLARE @v nvarchar(max) = N'SELECT 2'; EXEC(@v)", opaqueMarker()},
		{"SELECT 3", nil},
	}

	queries := make([]*Query, 0, len(texts))

	for _, text := range texts {
		created, err := store.CreateQuery(ctx, &Query{
			ConnectionID: conn.UID,
			SQLText:      text.sql,
			DynamicSQL:   text.marker,
		})
		require.NoError(t, err)

		queries = append(queries, created)
	}

	return conn, queries
}

func TestCreateQueryPersistsDynamicSQL(t *testing.T) {
	t.Parallel()

	store := setupTestStore(t)
	ctx := context.Background()

	conn, queries := createMarkedChain(t, ctx, store, "persist")

	marked, err := store.GetQuery(ctx, queries[1].UID)
	require.NoError(t, err)
	require.NotNil(t, marked.DynamicSQL)
	require.Equal(t, DynamicSQLOpaque, *marked.DynamicSQL)

	plain, err := store.GetQuery(ctx, queries[0].UID)
	require.NoError(t, err)
	require.Nil(t, plain.DynamicSQL)

	// A marked chain verifies clean: the marker was sealed at insert.
	result, err := store.VerifyQueryChain(ctx, conn.UID)
	require.NoError(t, err)
	require.Nil(t, result.Break, "a chain holding a marked statement must verify")
	require.Equal(t, int64(3), result.Verified)

	// And the completion write, which follows every insert, leaves it alone.
	errText := "refused"
	require.NoError(t, store.UpdateQueryCompletion(ctx, queries[1].UID, nil, nil, &errText, false, false))

	completed, err := store.GetQuery(ctx, queries[1].UID)
	require.NoError(t, err)
	require.NotNil(t, completed.DynamicSQL)
}

func TestCreatePendingQueryPersistsDynamicSQL(t *testing.T) {
	t.Parallel()

	store := setupTestStore(t)
	ctx := context.Background()

	user, database := createTestUserAndDatabase(t, ctx, store, "dynsql_pending")

	conn, err := store.CreateConnection(ctx, user.UID, database.UID, "10.0.0.1")
	require.NoError(t, err)

	pending, err := store.CreatePendingQuery(ctx, &Query{
		ConnectionID: conn.UID,
		SQLText:      "PREPARE s FROM @v",
		DynamicSQL:   opaqueMarker(),
	}, "(?i)prepare")
	require.NoError(t, err)

	got, err := store.GetQuery(ctx, pending.UID)
	require.NoError(t, err)
	require.NotNil(t, got.DynamicSQL)
	require.Equal(t, DynamicSQLOpaque, *got.DynamicSQL)
	require.NotNil(t, got.ApprovalStatus)
	require.Equal(t, ApprovalPending, *got.ApprovalStatus)

	result, err := store.VerifyQueryChain(ctx, conn.UID)
	require.NoError(t, err)
	require.Nil(t, result.Break, "a held marked statement is sealed with its marker")
}

func TestQueryChainDetectsClearedDynamicSQL(t *testing.T) {
	t.Parallel()

	store := setupTestStore(t)
	ctx := context.Background()

	conn, queries := createMarkedChain(t, ctx, store, "cleared")

	_, err := store.db.ExecContext(ctx, `UPDATE queries SET dynamic_sql = NULL WHERE uid = ?`, queries[1].UID)
	require.NoError(t, err)

	result, err := store.VerifyQueryChain(ctx, conn.UID)
	require.NoError(t, err)
	require.NotNil(t, result.Break, "clearing the marker on a sealed row must break the chain")
	require.Equal(t, queries[1].UID, result.Break.UID)
	require.Contains(t, result.Break.Reason, "modified")
}

func TestQueryChainDetectsAddedDynamicSQL(t *testing.T) {
	t.Parallel()

	store := setupTestStore(t)
	ctx := context.Background()

	conn, queries := createMarkedChain(t, ctx, store, "added")

	_, err := store.db.ExecContext(ctx, `UPDATE queries SET dynamic_sql = 'opaque' WHERE uid = ?`, queries[2].UID)
	require.NoError(t, err)

	result, err := store.VerifyQueryChain(ctx, conn.UID)
	require.NoError(t, err)
	require.NotNil(t, result.Break, "marking a row sealed without the marker must break the chain")
	require.Equal(t, queries[2].UID, result.Break.UID)
	require.Contains(t, result.Break.Reason, "modified")
}

func TestDynamicSQLCheckConstraint(t *testing.T) {
	t.Parallel()

	store := setupTestStore(t)
	ctx := context.Background()

	_, queries := createMarkedChain(t, ctx, store, "check")

	_, err := store.db.ExecContext(ctx, `UPDATE queries SET dynamic_sql = 'suspicious' WHERE uid = ?`, queries[0].UID)
	require.Error(t, err, "only 'opaque' is a valid marker")
}

func TestListQueriesFiltersOnDynamicSQL(t *testing.T) {
	t.Parallel()

	store := setupTestStore(t)
	ctx := context.Background()

	_, queries := createMarkedChain(t, ctx, store, "filter")

	all, err := store.ListQueries(ctx, QueryFilter{Limit: 10})
	require.NoError(t, err)
	require.Len(t, all, 3)

	// The listing's hand-written projection carries the column.
	byUID := make(map[string]*string, len(all))
	for _, q := range all {
		byUID[q.UID.String()] = q.DynamicSQL
	}

	require.NotNil(t, byUID[queries[1].UID.String()])
	require.Nil(t, byUID[queries[0].UID.String()])

	marked, err := store.ListQueries(ctx, QueryFilter{Limit: 10, DynamicSQL: opaqueMarker()})
	require.NoError(t, err)
	require.Len(t, marked, 1)
	require.Equal(t, queries[1].UID, marked[0].UID)
	require.NotNil(t, marked[0].DynamicSQL)
	require.Equal(t, DynamicSQLOpaque, *marked[0].DynamicSQL)
}

// TestQueriesDynamicSQLMigrationRoundTrip migrates to head, then runs the
// dynamic_sql down and up files by hand: the column, its constraint and its
// index must go away and come back. It needs its own container because it drops
// a column the shared one's tests use.
func TestQueriesDynamicSQLMigrationRoundTrip(t *testing.T) {
	t.Parallel()

	ctx := context.Background()

	pgContainer, err := postgres.Run(ctx,
		"postgres:15-alpine",
		postgres.WithDatabase("dbbat_migration_test"),
		postgres.WithUsername("test"),
		postgres.WithPassword("test"),
		testcontainers.WithWaitStrategy(
			wait.ForLog("database system is ready to accept connections").
				WithOccurrence(2).
				WithStartupTimeout(60*time.Second),
		),
	)
	require.NoError(t, err)

	t.Cleanup(func() { _ = pgContainer.Terminate(ctx) })

	dsn, err := pgContainer.ConnectionString(ctx, "sslmode=disable")
	require.NoError(t, err)

	db := bun.NewDB(sql.OpenDB(pgdriver.NewConnector(pgdriver.WithDSN(dsn))), pgdialect.New())
	t.Cleanup(func() { _ = db.Close() })

	migrator := migrate.NewMigrator(db, migrations.Migrations)
	require.NoError(t, migrator.Init(ctx))

	_, err = migrator.Migrate(ctx)
	require.NoError(t, err)

	count := func(query string) int {
		var n int

		require.NoError(t, db.NewRaw(query).Scan(ctx, &n))

		return n
	}

	columns := `SELECT count(*) FROM information_schema.columns
		WHERE table_name = 'queries' AND column_name = 'dynamic_sql' AND is_nullable = 'YES'`
	constraints := `SELECT count(*) FROM pg_constraint WHERE conname = 'queries_dynamic_sql_check'`
	indexes := `SELECT count(*) FROM pg_indexes WHERE indexname = 'queries_dynamic_sql_idx'`

	assertPresent := func(want int) {
		t.Helper()
		require.Equal(t, want, count(columns), "column")
		require.Equal(t, want, count(constraints), "constraint")
		require.Equal(t, want, count(indexes), "index")
	}

	assertPresent(1)

	run := func(file string) {
		body, err := os.ReadFile("../migrations/sql/" + file)
		require.NoError(t, err)

		_, err = db.ExecContext(ctx, string(body))
		require.NoError(t, err)
	}

	run("20261216000000_queries_dynamic_sql.down.sql")
	assertPresent(0)

	run("20261216000000_queries_dynamic_sql.up.sql")
	assertPresent(1)
}
