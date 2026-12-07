//go:build integration

package postgresql

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgproto3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// sendBatchCollectRows sends the messages and a Sync in one flight, then reads
// until the ReadyForQuery and returns the first column of every DataRow.
func sendBatchCollectRows(t *testing.T, conn *pgx.Conn, msgs ...pgproto3.FrontendMessage) []string {
	t.Helper()

	pc := conn.PgConn()
	fe := pc.Frontend()

	for _, msg := range msgs {
		fe.Send(msg)
	}

	fe.Send(&pgproto3.Sync{})
	require.NoError(t, fe.Flush())
	require.NoError(t, pc.Conn().SetReadDeadline(time.Now().Add(10*time.Second)))

	var rows []string

	for {
		msg, err := fe.Receive()
		require.NoError(t, err)

		switch m := msg.(type) {
		case *pgproto3.DataRow:
			rows = append(rows, string(m.Values[0]))
		case *pgproto3.ErrorResponse:
			t.Fatalf("server error: %s", m.Message)
		case *pgproto3.ReadyForQuery:
			return rows
		}
	}
}

// TestIntegration_ExecuteRunsAndLogsBoundStatement runs the two sequences of
// the 2026-12-07 security finding M1 through the proxy against a real
// PostgreSQL: the server executes the statement the portal was bound to, and
// the queries row must name that statement, not the one the name means at
// Execute.
func TestIntegration_ExecuteRunsAndLogsBoundStatement(t *testing.T) {
	ctx := context.Background()
	f := setupFixture(ctx, t)

	conn := f.mustConnect(ctx, fixturePass)

	const (
		boundUnnamed = "SELECT 'bound-unnamed'"
		reParsed     = "SELECT 'reparsed'"
		boundNamed   = "SELECT 'bound-named'"
	)

	got := sendBatchCollectRows(t, conn,
		&pgproto3.Parse{Name: "", Query: boundUnnamed},
		&pgproto3.Bind{DestinationPortal: "p1", PreparedStatement: ""},
		&pgproto3.Parse{Name: "", Query: reParsed},
		&pgproto3.Execute{Portal: "p1"},
	)
	assert.Equal(t, []string{"bound-unnamed"}, got, "the server runs the bound statement")

	got = sendBatchCollectRows(t, conn,
		&pgproto3.Parse{Name: "s1", Query: boundNamed},
		&pgproto3.Bind{DestinationPortal: "p2", PreparedStatement: "s1"},
		&pgproto3.Close{ObjectType: 'S', Name: "s1"},
		&pgproto3.Execute{Portal: "p2"},
	)
	assert.Equal(t, []string{"bound-named"}, got, "the server runs the bound statement")

	f.awaitCompletedQueriesBySQL(ctx, boundUnnamed, boundNamed)
	assert.Zero(t, f.countQueriesWithText(ctx, t, reParsed), "the re-Parsed statement never ran")
	assert.Zero(t, f.countQueriesWithText(ctx, t, ""), "no empty row for the closed statement")
}
