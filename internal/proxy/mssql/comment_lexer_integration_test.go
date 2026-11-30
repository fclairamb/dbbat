//go:build integration

package mssql

import (
	"context"
	"database/sql"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fclairamb/dbbat/internal/config"
	"github.com/fclairamb/dbbat/internal/store"
)

// TestProxyReadOnlySeesPastANestedComment: T-SQL nests block comments, so the
// DELETE below runs on the server. dbbat has to read the comment the same way
// and refuse the batch under read_only.
func TestProxyReadOnlySeesPastANestedComment(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	defer cancel()

	upstreamAddr := startUpstreamSQLServer(ctx, t)
	createE2ETable(ctx, t, upstreamAddr)

	dataStore, encryptionKey := seedE2EWith(ctx, t, upstreamAddr, "disable",
		[]string{store.ControlReadOnly}, nil)

	proxyAddr := startProxyWithStore(t, config.MSSQLConfig{}, dataStore, encryptionKey)

	db, err := sql.Open("sqlserver", proxyDSN(proxyAddr, "disable"))
	require.NoError(t, err)

	t.Cleanup(func() { _ = db.Close() })

	_, err = db.ExecContext(ctx, fmt.Sprintf("SELECT 1 /* /* */ -- */ DELETE FROM %s", e2eTable))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "read-only")

	var after int
	require.NoError(t, db.QueryRowContext(ctx,
		fmt.Sprintf("SELECT COUNT(*) FROM %s", e2eTable)).Scan(&after))
	assert.Equal(t, 5, after, "the hidden DELETE must never reach the upstream")
}
