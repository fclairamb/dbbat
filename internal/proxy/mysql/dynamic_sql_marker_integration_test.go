//go:build integration

package mysql

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fclairamb/dbbat/internal/proxy/shared"
	"github.com/fclairamb/dbbat/internal/store"
)

// markedRows waits for the statements' rows and returns them keyed by text.
func (f *fixture) markedRows(ctx context.Context, t *testing.T, texts ...string) map[string]store.Query {
	t.Helper()

	byText := map[string]store.Query{}

	require.Eventually(t, func() bool {
		queries, err := f.store.ListQueries(ctx, store.QueryFilter{Limit: 200})
		if err != nil {
			return false
		}

		for _, q := range queries {
			if q.DurationMs != nil {
				byText[q.SQLText] = q
			}
		}

		for _, text := range texts {
			if _, ok := byText[text]; !ok {
				return false
			}
		}

		return true
	}, 15*time.Second, 100*time.Millisecond)

	return byText
}

// TestIntegration_OpaquePrepareIsMarked runs the pair on a live server under a
// full-write grant: `PREPARE s FROM @v` and the `EXECUTE s` that runs it are
// forwarded, and both rows say dbbat could not read what ran. A literal PREPARE,
// and its EXECUTE, are not marked.
func TestIntegration_OpaquePrepareIsMarked(t *testing.T) {
	ctx := context.Background()

	f := setupFixture(ctx, t, mysqlImage(), store.ProtocolMySQL)

	db := f.dialTLS()
	defer func() { _ = db.Close() }()

	// One connection: the prepared names are session state.
	conn, err := db.Conn(ctx)
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()

	statements := []string{
		"SET @v = 'SELECT 41 + 1'",
		"PREPARE s FROM @v",
		"EXECUTE s",
		"PREPARE r FROM 'SELECT 1'",
		"EXECUTE r",
	}

	for _, sql := range statements {
		_, err := conn.ExecContext(ctx, sql)
		require.NoError(t, err, sql)
	}

	rows := f.markedRows(ctx, t, statements...)

	for _, sql := range []string{"PREPARE s FROM @v", "EXECUTE s"} {
		require.NotNil(t, rows[sql].DynamicSQL, "%q must be marked", sql)
		assert.Equal(t, store.DynamicSQLOpaque, *rows[sql].DynamicSQL)
		assert.Nil(t, rows[sql].Error)
	}

	for _, sql := range []string{"SET @v = 'SELECT 41 + 1'", "PREPARE r FROM 'SELECT 1'", "EXECUTE r"} {
		assert.Nil(t, rows[sql].DynamicSQL, "%q must not be marked", sql)
	}

	// The filter is the dry run of block_opaque_dynamic_sql: exactly the two.
	opaque := store.DynamicSQLOpaque
	marked, err := f.store.ListQueries(ctx, store.QueryFilter{Limit: 50, DynamicSQL: &opaque})
	require.NoError(t, err)
	assert.Len(t, marked, 2)

	// And the marked rows verify: the chain sealed them with the marker.
	result, err := f.store.VerifyQueryChain(ctx, marked[0].ConnectionID)
	require.NoError(t, err)
	assert.Nil(t, result.Break)
}

// TestIntegration_RefusedOpaquePrepareIsMarked: the statement
// block_opaque_dynamic_sql refuses carries the marker next to its error.
func TestIntegration_RefusedOpaquePrepareIsMarked(t *testing.T) {
	ctx := context.Background()

	f := setupFixture(ctx, t, mysqlImage(), store.ProtocolMySQL)
	replaceGrantWithControls(ctx, t, f, store.ControlBlockOpaqueDynamicSQL)

	db := f.dialTLS()
	defer func() { _ = db.Close() }()

	_, err := db.ExecContext(ctx, "PREPARE s FROM @v")
	require.Error(t, err)

	row := f.markedRows(ctx, t, "PREPARE s FROM @v")["PREPARE s FROM @v"]
	require.NotNil(t, row.DynamicSQL)
	assert.Equal(t, store.DynamicSQLOpaque, *row.DynamicSQL)
	require.NotNil(t, row.Error)
	assert.Contains(t, *row.Error, shared.ErrDynamicSQLOpaque.Error())
}
