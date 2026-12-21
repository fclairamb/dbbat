package mssql

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fclairamb/dbbat/internal/approval"
	"github.com/fclairamb/dbbat/internal/proxy/shared"
	"github.com/fclairamb/dbbat/internal/store"
)

// opaqueBatch builds its statement at run time: SQL dbbat cannot read.
const opaqueBatch = "DECLARE @v nvarchar(max) = N'BACK' + N'UP DATABASE sales TO DISK = ''/tmp/s.bak'''; EXEC(@v)"

// awaitQueries waits for n completed query rows and returns them keyed by text.
func (f *authFixture) awaitQueries(t *testing.T, n int) map[string]store.Query {
	t.Helper()

	var rows []store.Query

	require.Eventually(t, func() bool {
		queries, err := f.store.ListQueries(context.Background(), store.QueryFilter{Limit: 50})
		if err != nil || len(queries) != n {
			return false
		}

		for _, q := range queries {
			if q.DurationMs == nil {
				return false
			}
		}

		rows = queries

		return true
	}, 15*time.Second, 50*time.Millisecond)

	byText := make(map[string]store.Query, len(rows))
	for _, q := range rows {
		byText[q.SQLText] = q
	}

	return byText
}

func requireMarked(t *testing.T, q store.Query) {
	t.Helper()

	require.NotNil(t, q.DynamicSQL, "%q must carry the dynamic_sql marker", q.SQLText)
	assert.Equal(t, store.DynamicSQLOpaque, *q.DynamicSQL)
}

// TestForwardedOpaqueDynamicSQLIsMarked: a full-write grant forwards `EXEC(@v)`
// and the sp_executesql RPC of such a batch, and their rows say dbbat could not
// read what ran. A literal payload, which dbbat did read, is not marked.
func TestForwardedOpaqueDynamicSQLIsMarked(t *testing.T) {
	t.Parallel()

	fixture := newAuthFixtureWith(t, fixtureOptions{upstreamEncryption: encryptNotSup, sslMode: "disable"})

	client, outcome := fixture.login(t, fixtureUser, fixturePassword, fixtureDBEntry)
	require.True(t, outcome.Acked)

	const literal = "EXEC('SELECT 1')"

	const rpcOpaque = "DECLARE @w nvarchar(max) = N'SELECT 2'; EXEC(@w)"

	fixture.sendAndRead(t, client, packetTypeSQLBatch, sqlBatchPayload(opaqueBatch))
	fixture.sendAndRead(t, client, packetTypeSQLBatch, sqlBatchPayload(literal))
	fixture.sendAndRead(t, client, packetTypeRPC, rpcByID(spExecuteSQL, nvarcharMaxParam("", rpcOpaque)))

	require.Eventually(t, func() bool { return len(fixture.fake.receivedRequests()) == 3 },
		10*time.Second, 20*time.Millisecond, "a full-write grant forwards all three")

	rows := fixture.awaitQueries(t, 3)

	requireMarked(t, rows[opaqueBatch])
	assert.Nil(t, rows[opaqueBatch].Error)
	assert.Nil(t, rows[literal].DynamicSQL, "a literal payload is read, not opaque")

	var rpcRow *store.Query

	for _, q := range rows {
		if strings.Contains(q.SQLText, "@w") {
			rpcRow = &q
		}
	}

	require.NotNil(t, rpcRow, "the RPC is logged as its statement")
	requireMarked(t, *rpcRow)
}

// TestRefusedOpaqueDynamicSQLIsMarked: the marker is a fact about the
// statement, so the row block_opaque_dynamic_sql refuses carries it next to its
// error — which is what makes the marked set that control's dry run.
func TestRefusedOpaqueDynamicSQLIsMarked(t *testing.T) {
	t.Parallel()

	fixture := newAuthFixtureWith(t, fixtureOptions{
		upstreamEncryption: encryptNotSup,
		sslMode:            "disable",
		controls:           []string{store.ControlBlockOpaqueDynamicSQL},
	})

	client, outcome := fixture.login(t, fixtureUser, fixturePassword, fixtureDBEntry)
	require.True(t, outcome.Acked)

	reply := fixture.sendAndRead(t, client, packetTypeSQLBatch, sqlBatchPayload(opaqueBatch))
	firstErrorToken(t, reply)

	assert.Empty(t, fixture.fake.receivedRequests(), "a refused statement never reaches the upstream")

	row := fixture.awaitQueries(t, 1)[opaqueBatch]
	requireMarked(t, row)
	require.NotNil(t, row.Error)
	assert.Contains(t, *row.Error, shared.ErrDynamicSQLOpaque.Error())
}

// TestOpaqueDynamicSQLPastTheStorageLimitIsMarked: sql_text is cut at
// maxSQLTextLen, and an `EXEC(@v)` behind 8 KB of padding is forwarded whole.
// The marker is computed from the full text the controls ran over, so the row
// says so even though its stored text no longer shows the EXEC.
func TestOpaqueDynamicSQLPastTheStorageLimitIsMarked(t *testing.T) {
	t.Parallel()

	fixture := newAuthFixtureWith(t, fixtureOptions{upstreamEncryption: encryptNotSup, sslMode: "disable"})

	client, outcome := fixture.login(t, fixtureUser, fixturePassword, fixtureDBEntry)
	require.True(t, outcome.Acked)

	padded := "SELECT '" + strings.Repeat("x", maxSQLTextLen+512) + "'; " + opaqueBatch

	fixture.sendAndRead(t, client, packetTypeSQLBatch, sqlBatchPayload(padded))

	require.Eventually(t, func() bool { return len(fixture.fake.receivedRequests()) == 1 },
		10*time.Second, 20*time.Millisecond)

	var row store.Query
	for _, q := range fixture.awaitQueries(t, 1) {
		row = q
	}

	assert.LessOrEqual(t, len(row.SQLText), maxSQLTextLen, "the stored text is cut")
	assert.NotContains(t, row.SQLText, "EXEC(@v)", "the EXEC is past the cut")
	requireMarked(t, row)
}

// TestHeldOpaqueDynamicSQLIsMarked: an approval hold seals the row when it
// parks, before any outcome exists, so the marker rides the hold.
func TestHeldOpaqueDynamicSQLIsMarked(t *testing.T) {
	t.Parallel()

	registry := approval.NewRegistry()
	registered := make(chan uuid.UUID, 1)

	fixture := newAuthFixtureWith(t, fixtureOptions{
		upstreamEncryption: encryptNotSup,
		sslMode:            "disable",
		approvalPatterns:   []string{`(?i)EXEC\(@v\)`},
		approvalDepsFor: func(dataStore *store.Store) shared.ApprovalDeps {
			return shared.ApprovalDeps{
				Enabled:        true,
				Store:          dataStore,
				Registry:       registry,
				Logger:         testLogger(),
				PollInterval:   100 * time.Millisecond,
				HoldRegistered: func(uid uuid.UUID) { registered <- uid },
			}
		},
	})

	client, outcome := fixture.login(t, fixtureUser, fixturePassword, fixtureDBEntry)
	require.True(t, outcome.Acked)

	require.NoError(t, client.pkt.WriteMessage(packetTypeSQLBatch, sqlBatchPayload(opaqueBatch)))

	var pendingUID uuid.UUID

	select {
	case pendingUID = <-registered:
	case <-time.After(15 * time.Second):
		t.Fatal("the hold was never registered")
	}

	pending, err := fixture.store.GetQuery(context.Background(), pendingUID)
	require.NoError(t, err)
	require.NotNil(t, pending.ApprovalStatus)
	assert.Equal(t, store.ApprovalPending, *pending.ApprovalStatus)
	requireMarked(t, *pending)

	require.True(t, registry.Resolve(approval.Decision{
		QueryUID: pendingUID,
		Status:   store.ApprovalDenied,
		ByName:   "an approver",
		At:       time.Now(),
	}))

	require.NoError(t, client.conn.SetDeadline(time.Now().Add(15*time.Second)))

	_, reply, err := client.pkt.ReadMessage()
	require.NoError(t, err)
	firstErrorToken(t, reply)

	assert.Empty(t, fixture.fake.receivedRequests(), "a denied statement never reaches the upstream")
}

// TestDynamicSQLPayloadIsHeld: the SQL inside EXEC('…') runs, so a comment in
// it must not carry it past its hold (2026-12-21 scan, M1).
func TestDynamicSQLPayloadIsHeld(t *testing.T) {
	t.Parallel()

	registry := approval.NewRegistry()
	registered := make(chan uuid.UUID, 1)

	fixture := newAuthFixtureWith(t, fixtureOptions{
		upstreamEncryption: encryptNotSup,
		sslMode:            "disable",
		approvalPatterns:   []string{`(?i)\bDELETE\s+FROM\b`},
		approvalDepsFor: func(dataStore *store.Store) shared.ApprovalDeps {
			return shared.ApprovalDeps{
				Enabled:        true,
				Store:          dataStore,
				Registry:       registry,
				Logger:         testLogger(),
				PollInterval:   100 * time.Millisecond,
				HoldRegistered: func(uid uuid.UUID) { registered <- uid },
			}
		},
	})

	client, outcome := fixture.login(t, fixtureUser, fixturePassword, fixtureDBEntry)
	require.True(t, outcome.Acked)

	require.NoError(t, client.pkt.WriteMessage(packetTypeSQLBatch, sqlBatchPayload("EXEC('DELETE/**/FROM t')")))

	var pendingUID uuid.UUID

	select {
	case pendingUID = <-registered:
	case <-time.After(15 * time.Second):
		t.Fatal("the hold was never registered")
	}

	pending, err := fixture.store.GetQuery(context.Background(), pendingUID)
	require.NoError(t, err)
	require.NotNil(t, pending.ApprovalStatus)
	assert.Equal(t, store.ApprovalPending, *pending.ApprovalStatus)

	require.True(t, registry.Resolve(approval.Decision{
		QueryUID: pendingUID,
		Status:   store.ApprovalDenied,
		ByName:   "an approver",
		At:       time.Now(),
	}))

	require.NoError(t, client.conn.SetDeadline(time.Now().Add(15*time.Second)))

	_, reply, err := client.pkt.ReadMessage()
	require.NoError(t, err)
	firstErrorToken(t, reply)

	assert.Empty(t, fixture.fake.receivedRequests(), "a denied statement never reaches the upstream")
}
