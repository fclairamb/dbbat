package store_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fclairamb/dbbat/internal/config"
	"github.com/fclairamb/dbbat/internal/store"
	"github.com/fclairamb/dbbat/internal/usage"
)

// usageMarker goes into every field a user or an operator types. The usage
// report must never carry it.
const usageMarker = "zqxmarker"

// containsMarker is the one assertion of the leak test, so the positive control
// below proves the very same check can see the marker when it is there.
func containsMarker(b []byte) bool {
	return strings.Contains(strings.ToLower(string(b)), usageMarker)
}

// TestUsageReportCarriesNothingTyped seeds one of everything with the marker in
// every free-text field, builds the report from the real store and checks the
// marker is nowhere in the JSON.
func TestUsageReportCarriesNothingTyped(t *testing.T) {
	t.Parallel()

	s := store.SetupTestStore(t)
	ctx := context.Background()
	key := store.TestEncryptionKey()

	user, err := s.CreateUser(ctx, usageMarker+"-user", "hash", []string{store.RoleAdmin})
	require.NoError(t, err)

	tunnel, err := s.CreateServer(ctx, &store.Server{
		Name: usageMarker + "-bastion", Description: usageMarker, Host: usageMarker + ".bastion.example",
		Port: 22, Username: usageMarker, Password: usageMarker, Protocol: store.ProtocolSSH,
	}, key)
	require.NoError(t, err)

	srv, err := s.CreateServer(ctx, &store.Server{
		Name: usageMarker + "-db", Description: usageMarker, Host: usageMarker + ".db.example",
		Port: 5432, DatabaseName: usageMarker, Username: usageMarker, Password: usageMarker,
		SSLMode: "prefer", Protocol: store.ProtocolPostgreSQL, ViaUID: &tunnel.UID, Listable: true,
	}, key)
	require.NoError(t, err)

	// A protocol nobody planned for is summed under "other", never named.
	_, err = s.CreateServer(ctx, &store.Server{
		Name: usageMarker + "-odd", Host: "odd.example", Port: 1, Username: "u", Password: "p",
		Protocol: usageMarker + "proto", Listable: true,
	}, key)
	require.NoError(t, err)

	def, err := s.CreateGrantDefinition(ctx, &store.GrantDefinition{
		Name: usageMarker + " def", Slug: usageMarker + "-def", Description: usageMarker,
		DurationSeconds: 3600, Controls: []string{store.ControlReadOnly}, CreatedBy: user.UID,
	})
	require.NoError(t, err)

	_, err = s.CreateGrant(ctx, &store.Grant{
		UserID: user.UID, DatabaseID: srv.UID, GrantDefinitionID: def.UID, GrantedBy: user.UID,
		StartsAt: time.Now().Add(-time.Minute), ExpiresAt: time.Now().Add(time.Hour),
	})
	require.NoError(t, err)

	_, err = s.CreateUserGroup(ctx, &store.UserGroup{Name: usageMarker + "-ug", Description: usageMarker})
	require.NoError(t, err)

	_, err = s.CreateServerGroup(ctx, &store.ServerGroup{Name: usageMarker + "-sg", Description: usageMarker})
	require.NoError(t, err)

	_, _, err = s.CreateAPIKey(ctx, user.UID, usageMarker+"-key", nil)
	require.NoError(t, err)

	email := usageMarker + "@example.com"
	_, err = s.CreateUserIdentity(ctx, &store.UserIdentity{
		UserID: user.UID, Provider: store.IdentityTypeSlack, ProviderID: usageMarker, Email: email,
	})
	require.NoError(t, err)

	_, err = s.CreateConnection(ctx, user.UID, srv.UID, "10.0.0.1")
	require.NoError(t, err)

	_, err = s.EnsureUsageIdentity(ctx, "1.2.3", time.Hour)
	require.NoError(t, err)

	cfg := &config.Config{ListenPG: ":5433", Usage: config.UsageConfig{URL: config.DefaultUsageURL}}

	report, err := usage.Build(ctx, s, cfg)
	require.NoError(t, err)

	body, err := json.Marshal(report)
	require.NoError(t, err)

	assert.False(t, containsMarker(body), "the usage report leaks something typed: %s", body)

	// Positive control: the same check sees the marker in the seeded row.
	row, err := json.Marshal(srv)
	require.NoError(t, err)
	assert.True(t, containsMarker(row))

	// And the counts did see what was seeded.
	assert.Equal(t, int64(2), report.Metrics.Servers)
	assert.Equal(t, int64(1), report.Metrics.ServersByProtocol[store.ProtocolPostgreSQL])
	assert.Equal(t, int64(1), report.Metrics.ServersByProtocol["other"])
	assert.Equal(t, int64(1), report.Metrics.ServersViaTunnel)
	assert.Equal(t, int64(1), report.Metrics.TunnelsByType[store.ProtocolSSH])
	assert.Equal(t, int64(1), report.Metrics.GrantDefinitionsByControl[store.ControlReadOnly])
	assert.Equal(t, int64(1), report.Metrics.ActiveGrants)
	assert.Equal(t, int64(1), report.Metrics.APIKeys)
	assert.Equal(t, int64(1), report.Metrics.IdentitiesByProvider[store.IdentityTypeSlack])
	assert.Equal(t, int64(1), report.Metrics.Connections24h)
	assert.Equal(t, int64(1), report.Metrics.Connections24hByProtocol[store.ProtocolPostgreSQL])
	assert.NotEmpty(t, report.InstallUID)
}
