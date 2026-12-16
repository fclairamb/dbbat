package api

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fclairamb/dbbat/internal/events"
	"github.com/fclairamb/dbbat/internal/store"
)

// TestQueriesDynamicSQLMarker covers the API half of the marker: it is returned
// on the listing and on the single-query endpoint, it is omitted (not null, not
// blank) on an unmarked row, `?dynamic_sql=opaque` narrows to the marked rows,
// and any other value is a 400 rather than a silently unfiltered page.
func TestQueriesDynamicSQLMarker(t *testing.T) {
	t.Parallel()

	server, dataStore, db := newFilterTestServer(t)
	ctx := context.Background()

	admin := createTestUser(t, dataStore, "admin", "adminpassword123", []string{"admin"})
	token := loginUser(t, server, "admin", "adminpassword123")
	router := server.setupRouter()

	conn, err := dataStore.CreateConnection(ctx, admin.UID, db.UID, "10.0.0.1")
	require.NoError(t, err)

	opaque := store.DynamicSQLOpaque

	marked, err := dataStore.CreateQuery(ctx, &store.Query{
		ConnectionID: conn.UID,
		SQLText:      "DECLARE @v nvarchar(max) = N'SELECT 1'; EXEC(@v)",
		DynamicSQL:   &opaque,
	})
	require.NoError(t, err)

	plain, err := dataStore.CreateQuery(ctx, &store.Query{
		ConnectionID: conn.UID,
		SQLText:      "SELECT 1",
	})
	require.NoError(t, err)

	type listed struct {
		UID        string  `json:"uid"`
		DynamicSQL *string `json:"dynamic_sql"`
	}

	list := func(query string) map[string]listed {
		t.Helper()

		w := doGet(t, router, token, "/api/v1/queries"+query)
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())

		var body struct {
			Queries []listed `json:"queries"`
		}
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))

		byUID := make(map[string]listed, len(body.Queries))
		for _, q := range body.Queries {
			byUID[q.UID] = q
		}

		return byUID
	}

	all := list("")
	require.Len(t, all, 2)
	require.NotNil(t, all[marked.UID.String()].DynamicSQL)
	assert.Equal(t, store.DynamicSQLOpaque, *all[marked.UID.String()].DynamicSQL)
	assert.Nil(t, all[plain.UID.String()].DynamicSQL)

	filtered := list("?dynamic_sql=opaque")
	require.Len(t, filtered, 1)
	assert.Contains(t, filtered, marked.UID.String())

	// The single-query endpoint carries it too, and leaves the key out entirely
	// on an unmarked row.
	w := doGet(t, router, token, "/api/v1/queries/"+marked.UID.String())
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())

	var one map[string]any
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &one))
	assert.Equal(t, store.DynamicSQLOpaque, one["dynamic_sql"])

	w = doGet(t, router, token, "/api/v1/queries/"+plain.UID.String())
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())

	var other map[string]any
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &other))
	assert.NotContains(t, other, "dynamic_sql")

	for _, value := range []string{"OPAQUE", "readable", "true", "none"} {
		w := doGet(t, router, token, "/api/v1/queries?dynamic_sql="+value)
		assert.Equal(t, http.StatusBadRequest, w.Code,
			"?dynamic_sql=%s must be refused, not silently unfiltered: %s", value, w.Body.String())
	}

	// Empty is absent, like every other filter.
	assert.Len(t, list("?dynamic_sql="), 2)
}

// TestRepublishCarriesTheDynamicSQLMarker: a statement observed on another
// replica is re-read from the store and republished locally, and that event
// carries the marker exactly as the local publisher's does.
func TestRepublishCarriesTheDynamicSQLMarker(t *testing.T) {
	t.Parallel()

	server, dataStore, db := newFilterTestServer(t)
	ctx := context.Background()

	admin := createTestUser(t, dataStore, "admin", "adminpassword123", []string{"admin"})

	conn, err := dataStore.CreateConnection(ctx, admin.UID, db.UID, "10.0.0.1")
	require.NoError(t, err)

	opaque := store.DynamicSQLOpaque

	marked, err := dataStore.CreateQuery(ctx, &store.Query{
		ConnectionID: conn.UID,
		SQLText:      "PREPARE s FROM @v",
		DynamicSQL:   &opaque,
	})
	require.NoError(t, err)

	plain, err := dataStore.CreateQuery(ctx, &store.Query{ConnectionID: conn.UID, SQLText: "SELECT 1"})
	require.NoError(t, err)

	broker := events.New()
	server.broker = broker

	sub := broker.Subscribe(func(string, *events.Event) bool { return true }, 16)
	defer sub.Close()
	sub.Subscribe(events.ConnectionQueriesTopic(conn.UID.String()))

	next := func() events.Event {
		t.Helper()

		select {
		case ev := <-sub.Events():
			return ev
		case <-time.After(5 * time.Second):
			t.Fatal("no event was republished")

			return events.Event{}
		}
	}

	server.republish(ctx, store.EventNotification{Type: events.EventQuery, QueryUID: marked.UID, ConnUID: conn.UID})
	assert.Equal(t, store.DynamicSQLOpaque, next().Data["dynamic_sql"])

	server.republish(ctx, store.EventNotification{Type: events.EventQuery, QueryUID: plain.UID, ConnUID: conn.UID})
	assert.NotContains(t, next().Data, "dynamic_sql")
}
