package store

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestEnsureUsageIdentity(t *testing.T) {
	t.Parallel()

	s := setupTestStore(t)
	ctx := context.Background()

	state, err := s.GetUsageState(ctx)
	require.NoError(t, err)
	assert.Nil(t, state.Identity, "reading the state never creates the identity")

	// Replicas booting together: one identity wins, everyone reads it.
	const replicas = 5

	uids := make([]string, replicas)

	var wg sync.WaitGroup
	for i := range replicas {
		wg.Go(func() {
			id, err := s.EnsureUsageIdentity(ctx, "1.2.3", 12*time.Hour)
			assert.NoError(t, err)
			uids[i] = id.InstallUID
		})
	}

	wg.Wait()

	for _, uid := range uids {
		assert.Equal(t, uids[0], uid)
	}

	assert.Len(t, uids[0], 36)

	again, err := s.EnsureUsageIdentity(ctx, "9.9.9", time.Hour)
	require.NoError(t, err)
	assert.Equal(t, uids[0], again.InstallUID, "a restart keeps the identity")
	assert.Equal(t, "1.2.3", again.FirstVersion, "a restart on a new version keeps the first one")

	state, err = s.GetUsageState(ctx)
	require.NoError(t, err)
	require.NotNil(t, state.NextPingAt)
	assert.WithinDuration(t, time.Now().Add(12*time.Hour), *state.NextPingAt, time.Minute,
		"the first ping waits the first delay")
}

func TestEnsureUsageIdentityLegacyInstall(t *testing.T) {
	t.Parallel()

	s := setupTestStore(t)
	ctx := context.Background()

	user, err := s.CreateUser(ctx, "old-timer", "hash", []string{RoleAdmin})
	require.NoError(t, err)

	born := time.Now().Add(-30 * 24 * time.Hour).UTC().Truncate(time.Second)
	_, err = s.db.NewRaw(`UPDATE users SET created_at = ? WHERE uid = ?`, born, user.UID).Exec(ctx)
	require.NoError(t, err)

	id, err := s.EnsureUsageIdentity(ctx, "1.2.3", time.Hour)
	require.NoError(t, err)
	assert.Empty(t, id.FirstVersion, "an install that predates the ping has no known first version")
	assert.WithinDuration(t, born, id.FirstInstalledAt, time.Second)
}

func TestClaimUsagePing(t *testing.T) {
	t.Parallel()

	s := setupTestStore(t)
	ctx := context.Background()

	claimed, err := s.ClaimUsagePing(ctx, 24*time.Hour)
	require.NoError(t, err)
	assert.False(t, claimed, "nothing to claim without an identity")

	_, err = s.EnsureUsageIdentity(ctx, "1.2.3", 12*time.Hour)
	require.NoError(t, err)

	claimed, err = s.ClaimUsagePing(ctx, 24*time.Hour)
	require.NoError(t, err)
	assert.False(t, claimed, "not due before the first delay")

	require.NoError(t, s.SetParameter(ctx, GroupUsage, KeyUsageNextPingAt,
		time.Now().Add(-time.Minute).UTC().Format(time.RFC3339)))

	// Every replica asks at once: exactly one sends.
	const replicas = 8

	var (
		wg   sync.WaitGroup
		mu   sync.Mutex
		wins int
		errs []error
	)

	for range replicas {
		wg.Go(func() {
			ok, err := s.ClaimUsagePing(ctx, 24*time.Hour)

			mu.Lock()
			defer mu.Unlock()

			if err != nil {
				errs = append(errs, err)
			}

			if ok {
				wins++
			}
		})
	}

	wg.Wait()
	require.Empty(t, errs)
	assert.Equal(t, 1, wins)

	state, err := s.GetUsageState(ctx)
	require.NoError(t, err)
	require.NotNil(t, state.NextPingAt)
	assert.WithinDuration(t, time.Now().Add(24*time.Hour), *state.NextPingAt, time.Minute)

	require.NoError(t, s.RecordUsageOutcome(ctx, time.Now(), "error: HTTP 500"))

	state, err = s.GetUsageState(ctx)
	require.NoError(t, err)
	assert.Equal(t, "error: HTTP 500", state.LastStatus)
	require.NotNil(t, state.LastSentAt)
}

func TestGetUsageCounts(t *testing.T) {
	t.Parallel()

	s := setupTestStore(t)
	ctx := context.Background()
	key := testEncryptionKey()

	admin, err := s.CreateUser(ctx, "usage-admin", "hash", []string{RoleAdmin, RoleConnector})
	require.NoError(t, err)

	_, err = s.CreateUser(ctx, "usage-viewer", "hash", []string{RoleViewer})
	require.NoError(t, err)

	gone, err := s.CreateUser(ctx, "usage-gone", "hash", []string{RoleConnector})
	require.NoError(t, err)
	require.NoError(t, s.DeleteUser(ctx, gone.UID))

	newServer := func(name, protocol string) *Server {
		srv, err := s.CreateServer(ctx, &Server{
			Name: name, Host: "db.internal", Port: 5432, DatabaseName: "app",
			Username: "app", Password: "secret", Protocol: protocol, Listable: true,
		}, key)
		require.NoError(t, err)

		return srv
	}

	newServer("pg-1", ProtocolPostgreSQL)
	newServer("pg-2", ProtocolPostgreSQL)
	newServer("my-1", ProtocolMySQL)
	deleted := newServer("pg-gone", ProtocolPostgreSQL)
	require.NoError(t, s.DeleteServer(ctx, deleted.UID))

	_, err = s.CreateGrantDefinition(ctx, &GrantDefinition{
		Name: "Read only", Slug: "read-only", DurationSeconds: 3600,
		Controls: []string{ControlReadOnly, ControlBlockDDL}, CreatedBy: admin.UID,
	})
	require.NoError(t, err)

	counts, err := s.GetUsageCounts(ctx)
	require.NoError(t, err)

	// The template database may hold seeded rows (the default admin); count
	// relative to what this test added where that matters.
	assert.GreaterOrEqual(t, counts.Users, int64(2))
	assert.Equal(t, int64(1), counts.UsersByRole[RoleViewer])
	assert.GreaterOrEqual(t, counts.UsersByRole[RoleAdmin], int64(1))

	assert.Equal(t, int64(3), counts.Servers, "soft-deleted servers are not counted")
	assert.Equal(t, int64(2), counts.ServersByProtocol[ProtocolPostgreSQL])
	assert.Equal(t, int64(1), counts.ServersByProtocol[ProtocolMySQL])
	assert.Zero(t, counts.Tunnels)

	assert.GreaterOrEqual(t, counts.GrantDefinitions, int64(1))
	assert.Equal(t, int64(1), counts.GrantDefinitionsByControl[ControlBlockDDL])

	assert.Positive(t, counts.StorageServerVersionNum)
}
