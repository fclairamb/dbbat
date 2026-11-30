//go:build integration

package postgresql

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestIntegration_BlockDDL_SeesPastADollarQuote: a dollar-quoted string holding
// a comment opener must not hide the DROP that follows it. The server reads
// `$$/*$$` as a string and runs the DROP; dbbat has to read it the same way.
func TestIntegration_BlockDDL_SeesPastADollarQuote(t *testing.T) {
	ctx := context.Background()
	f := setupFixture(ctx, t)

	seed := f.mustConnect(ctx, fixturePass)
	_, err := seed.Exec(ctx, "CREATE TABLE lex_keep (id int)")
	require.NoError(t, err)
	require.NoError(t, seed.Close(ctx))

	f.replaceGrant(ctx, []string{"block_ddl"})

	conn := f.mustConnect(ctx, fixturePass)

	const hidden = "SELECT $$/*$$; DROP TABLE lex_keep; -- */"

	_, err = conn.Exec(ctx, hidden, pgx.QueryExecModeSimpleProtocol)
	require.Error(t, err, "a DROP behind a dollar quote must be refused under block_ddl")

	var n int

	require.NoError(t, conn.QueryRow(ctx, "SELECT count(*) FROM lex_keep").Scan(&n),
		"the table must still exist and the session must survive")
	assert.Equal(t, 0, n)

	f.assertBlockedQueryLogged(ctx, hidden)
}
