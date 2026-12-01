package api

import (
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/fclairamb/dbbat/internal/store"
)

func TestListQueries_TextFilterLength(t *testing.T) {
	t.Parallel()

	server, dataStore := setupTestServer(t)
	createTestUser(t, dataStore, "qtextadmin", "adminpass123", []string{store.RoleAdmin})
	token := loginUser(t, server, "qtextadmin", "adminpass123")
	router := newListSortRouter(server)

	get := func(q string) int {
		return doGetList(router, token, "/api/v1/queries?q="+url.QueryEscape(q)).Code
	}

	require.Equal(t, http.StatusBadRequest, get(strings.Repeat("a", maxQueryTextFilterLen+1)))
	// Counted in characters, not bytes, and measured after trimming.
	require.Equal(t, http.StatusOK, get(strings.Repeat("é", maxQueryTextFilterLen)))
	require.Equal(t, http.StatusOK, get("  "+strings.Repeat("a", maxQueryTextFilterLen)+"  "))
	require.Equal(t, http.StatusOK, get("50%_\\"))
	require.Equal(t, http.StatusOK, get("   "))
}
