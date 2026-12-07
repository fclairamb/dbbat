package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fclairamb/dbbat/internal/config"
	"github.com/fclairamb/dbbat/internal/store"
	"github.com/fclairamb/dbbat/internal/usage"
)

func TestHandleGetInstanceUsage(t *testing.T) {
	t.Parallel()

	server, dataStore := setupTestServer(t)

	createTestUser(t, dataStore, "admin-usage", "adminpass123", []string{store.RoleAdmin})
	createTestUser(t, dataStore, "conn-usage", "connpass123", []string{store.RoleConnector})

	adminToken := loginUser(t, server, "admin-usage", "adminpass123")
	connToken := loginUser(t, server, "conn-usage", "connpass123")

	router := gin.New()
	router.Use(server.authMiddleware())
	router.GET("/api/v1/instance/usage", server.requireAdmin(), server.handleGetInstanceUsage)

	get := func(token string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/instance/usage", nil)
		req.Header.Set("Authorization", "Bearer "+token)
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)

		return w
	}

	t.Run("non-admin is forbidden", func(t *testing.T) {
		t.Parallel()

		assert.Equal(t, http.StatusForbidden, get(connToken).Code)
	})

	t.Run("admin reads the payload, and reading creates nothing", func(t *testing.T) {
		t.Parallel()

		w := get(adminToken)
		require.Equal(t, http.StatusOK, w.Code, "body: %s", w.Body.String())

		var resp struct {
			Enabled        bool           `json:"enabled"`
			DisabledReason string         `json:"disabled_reason"`
			Endpoint       string         `json:"endpoint"`
			OptOutEnvVar   string         `json:"opt_out_env_var"`
			NextPingAt     *string        `json:"next_ping_at"`
			Payload        map[string]any `json:"payload"`
		}
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))

		// The test server runs in test mode, where the ping is off.
		assert.False(t, resp.Enabled)
		assert.Equal(t, usage.DisabledRunMode, resp.DisabledReason)
		assert.Equal(t, config.EnvUsageOptOut, resp.OptOutEnvVar)
		assert.Nil(t, resp.NextPingAt)
		assert.NotContains(t, resp.Payload, "installUid")
		assert.Contains(t, resp.Payload, "metrics")
		assert.EqualValues(t, usage.SchemaVersion, resp.Payload["schemaVersion"])

		params, err := dataStore.GetParameters(t.Context(), store.GroupUsage)
		require.NoError(t, err)
		assert.Empty(t, params, "reading the usage state never creates the identity")
	})
}
