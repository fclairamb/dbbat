package api

import (
	"context"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"github.com/uptrace/bun"

	"github.com/fclairamb/dbbat/internal/store"
)

// grantDefinitionsRouter wires the handlers the slug tests exercise.
func grantDefinitionsRouter(server *Server) *gin.Engine {
	router := gin.New()
	router.Use(server.authMiddleware())
	router.POST("/api/v1/grant-definitions", server.requireAdmin(), server.handleCreateGrantDefinition)
	router.GET("/api/v1/grant-definitions/:uid", server.handleGetGrantDefinition)
	router.PATCH("/api/v1/grant-definitions/:uid", server.requireAdmin(), server.handleUpdateGrantDefinition)
	router.DELETE("/api/v1/grant-definitions/:uid", server.requireAdmin(), server.handleDeactivateGrantDefinition)
	router.POST("/api/v1/grants", server.requireAdmin(), server.handleAssignGrant)
	router.POST("/api/v1/grant-requests", server.handleCreateGrantRequest)

	return router
}

func validCreateDefinitionBody(name, slug string) map[string]any {
	return map[string]any{
		"name":             name,
		"slug":             slug,
		"duration_seconds": 3600,
		"controls":         []string{store.ControlReadOnly},
	}
}

func TestCreateGrantDefinition_Slug(t *testing.T) {
	t.Parallel()

	server, dataStore := setupTestServer(t)
	suffix := "cgds"

	createTestUser(t, dataStore, "admin-"+suffix, "adminpass123", []string{store.RoleAdmin})
	adminToken := loginUser(t, server, "admin-"+suffix, "adminpass123")

	router := grantDefinitionsRouter(server)

	t.Run("valid slug creates the definition", func(t *testing.T) {
		t.Parallel()

		w, resp := doJSON(t, router, http.MethodPost, "/api/v1/grant-definitions", adminToken,
			validCreateDefinitionBody("Read-only 1h "+suffix, "read-only-1h-"+suffix))
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		require.Equal(t, "read-only-1h-"+suffix, resp["slug"])
	})

	t.Run("missing slug is rejected", func(t *testing.T) {
		t.Parallel()

		body := validCreateDefinitionBody("No slug "+suffix, "")
		w, resp := doJSON(t, router, http.MethodPost, "/api/v1/grant-definitions", adminToken, body)
		require.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())
		require.Equal(t, "VALIDATION_ERROR", resp["code"])
	})

	t.Run("invalid slug format is rejected", func(t *testing.T) {
		t.Parallel()

		for _, bad := range []string{"Has Uppercase", "has_underscore", "-leading-hyphen", "trailing-hyphen-", "double--hyphen", "has space"} {
			body := validCreateDefinitionBody("Bad slug "+suffix, bad)
			w, resp := doJSON(t, router, http.MethodPost, "/api/v1/grant-definitions", adminToken, body)
			require.Equal(t, http.StatusBadRequest, w.Code, "slug %q: body=%s", bad, w.Body.String())
			require.Equal(t, "VALIDATION_ERROR", resp["code"], "slug %q", bad)
		}
	})

	t.Run("duplicate slug is rejected with 409", func(t *testing.T) {
		t.Parallel()

		slug := "dup-slug-" + suffix

		w, _ := doJSON(t, router, http.MethodPost, "/api/v1/grant-definitions", adminToken,
			validCreateDefinitionBody("First "+suffix, slug))
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())

		w, resp := doJSON(t, router, http.MethodPost, "/api/v1/grant-definitions", adminToken,
			validCreateDefinitionBody("Second "+suffix, slug))
		require.Equal(t, http.StatusConflict, w.Code, w.Body.String())
		require.Equal(t, "DUPLICATE_NAME", resp["code"])
	})
}

func TestGetGrantDefinition_BySlug(t *testing.T) {
	t.Parallel()

	server, dataStore := setupTestServer(t)
	suffix := "ggds"

	admin := createTestUser(t, dataStore, "admin-"+suffix, "adminpass123", []string{store.RoleAdmin})
	adminToken := loginUser(t, server, "admin-"+suffix, "adminpass123")

	def := createTestGrantDefinition(t, dataStore, *admin, "fetch-by-slug-"+suffix, false)

	router := grantDefinitionsRouter(server)

	t.Run("fetch by uid still works", func(t *testing.T) {
		t.Parallel()

		w, resp := doJSON(t, router, http.MethodGet, "/api/v1/grant-definitions/"+def.UID.String(), adminToken, nil)
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		require.Equal(t, def.UID.String(), resp["uid"])
	})

	t.Run("fetch by slug resolves the same definition", func(t *testing.T) {
		t.Parallel()

		w, resp := doJSON(t, router, http.MethodGet, "/api/v1/grant-definitions/"+def.Slug, adminToken, nil)
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		require.Equal(t, def.UID.String(), resp["uid"])
	})

	t.Run("unknown slug is a 404", func(t *testing.T) {
		t.Parallel()

		w, _ := doJSON(t, router, http.MethodGet, "/api/v1/grant-definitions/does-not-exist", adminToken, nil)
		require.Equal(t, http.StatusNotFound, w.Code)
	})
}

// TestCreateGrantDefinition_RejectsUUIDShapedSlug pins down the design
// decision that superseded the earlier "UUID-shaped slugs fall back to a
// slug lookup" behavior: a UUID is no longer a valid slug at all, in either
// form uuid.Parse accepts — the canonical 36-char hyphenated layout and the
// bare 32-hex-digit layout, both of which otherwise satisfy slugPattern.
func TestCreateGrantDefinition_RejectsUUIDShapedSlug(t *testing.T) {
	t.Parallel()

	server, dataStore := setupTestServer(t)
	suffix := "ggdsu"

	createTestUser(t, dataStore, "admin-"+suffix, "adminpass123", []string{store.RoleAdmin})
	adminToken := loginUser(t, server, "admin-"+suffix, "adminpass123")

	router := grantDefinitionsRouter(server)

	canonical := uuid.New().String()
	bareHex := strings.ReplaceAll(canonical, "-", "")

	t.Run("canonical hyphenated form is rejected", func(t *testing.T) {
		t.Parallel()

		w, resp := doJSON(t, router, http.MethodPost, "/api/v1/grant-definitions", adminToken,
			validCreateDefinitionBody("UUID slug canonical "+suffix, canonical))
		require.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())
		require.Equal(t, "VALIDATION_ERROR", resp["code"])
	})

	t.Run("bare 32-hex-digit form is rejected", func(t *testing.T) {
		t.Parallel()

		w, resp := doJSON(t, router, http.MethodPost, "/api/v1/grant-definitions", adminToken,
			validCreateDefinitionBody("UUID slug bare hex "+suffix, bareHex))
		require.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())
		require.Equal(t, "VALIDATION_ERROR", resp["code"])
	})
}

func TestCreateGrantRequest_BySlug(t *testing.T) {
	t.Parallel()

	server, dataStore := setupTestServer(t)
	suffix := "cgrs"

	admin := createTestUser(t, dataStore, "admin-"+suffix, "adminpass123", []string{store.RoleAdmin})
	createTestUser(t, dataStore, "req-"+suffix, "reqpass1234", []string{store.RoleConnector})
	token := loginUser(t, server, "req-"+suffix, "reqpass1234")

	db := createTestDBEntry(t, dataStore, "slug_db_"+suffix, true)
	def := createTestGrantDefinition(t, dataStore, *admin, "req-by-slug-"+suffix, false)

	router := grantDefinitionsRouter(server)

	w, resp := doJSON(t, router, http.MethodPost, "/api/v1/grant-requests", token, map[string]any{
		"grant_definition_id": def.Slug,
		"database_id":         db.UID.String(),
		"justification":       "requesting by slug",
	})

	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	require.Equal(t, "pending", resp["status"])
	require.Equal(t, def.UID.String(), resp["grant_definition_id"], "stored request should hold the resolved uid, not the slug")
}

// TestUpdateGrantDefinition_PartialToggleDoesNotWipeApprovalConfig is the
// direct regression test for the bug: PATCHing only auto_approve (the
// shape the list-view toggle sends) must leave approval_patterns,
// approver_group_uids and priority exactly as they were, because PATCH is
// now a genuine partial update rather than a full replace.
func TestUpdateGrantDefinition_PartialToggleDoesNotWipeApprovalConfig(t *testing.T) {
	t.Parallel()

	server, dataStore := setupTestServer(t)
	suffix := "ugdpt"

	admin := createTestUser(t, dataStore, "admin-"+suffix, "adminpass123", []string{store.RoleAdmin})
	adminToken := loginUser(t, server, "admin-"+suffix, "adminpass123")

	approverGroup, err := dataStore.CreateUserGroup(context.Background(), &store.UserGroup{
		Name:      "approvers-" + suffix,
		CreatedBy: &admin.UID,
	})
	require.NoError(t, err)

	priority := int16(5)
	def, err := dataStore.CreateGrantDefinition(context.Background(), &store.GrantDefinition{
		Name:                  "partial-toggle-" + suffix,
		Slug:                  "partial-toggle-" + suffix,
		DurationSeconds:       3600,
		Controls:              []string{store.ControlReadOnly},
		Priority:              &priority,
		ApprovalPatterns:      []string{"^DELETE", "^DROP"},
		ApproverUserGroupUIDs: []uuid.UUID{approverGroup.UID},
		CreatedBy:             admin.UID,
	})
	require.NoError(t, err)
	require.False(t, def.AutoApprove)

	router := grantDefinitionsRouter(server)

	w, resp := doJSON(t, router, http.MethodPatch, "/api/v1/grant-definitions/"+def.UID.String(), adminToken,
		map[string]any{"auto_approve": true})
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	require.Equal(t, true, resp["auto_approve"])
	require.ElementsMatch(t, []string{"^DELETE", "^DROP"}, resp["approval_patterns"],
		"toggling auto_approve alone must not wipe approval_patterns")
	require.ElementsMatch(t, []string{approverGroup.UID.String()}, resp["approver_user_group_uids"],
		"toggling auto_approve alone must not wipe approver_user_group_uids")
	require.EqualValues(t, priority, resp["priority"], "toggling auto_approve alone must not wipe priority")

	// The edit versioned the definition, so the persisted row to re-read is the
	// new live version — which the unchanged slug resolves to.
	w, resp = doJSON(t, router, http.MethodGet, "/api/v1/grant-definitions/partial-toggle-"+suffix, adminToken, nil)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	require.Equal(t, true, resp["auto_approve"])
	require.ElementsMatch(t, []string{"^DELETE", "^DROP"}, resp["approval_patterns"])
	require.ElementsMatch(t, []string{approverGroup.UID.String()}, resp["approver_user_group_uids"])
	require.EqualValues(t, priority, resp["priority"])
}

// TestUpdateGrantDefinition_FullBodyStillSetsPatterns pins down that a full
// PATCH body — the shape the edit dialog sends — still applies every field,
// including explicitly replacing approval_patterns, exactly as a full
// replace did before PATCH became partial.
func TestUpdateGrantDefinition_FullBodyStillSetsPatterns(t *testing.T) {
	t.Parallel()

	server, dataStore := setupTestServer(t)
	suffix := "ugdfb"

	admin := createTestUser(t, dataStore, "admin-"+suffix, "adminpass123", []string{store.RoleAdmin})
	adminToken := loginUser(t, server, "admin-"+suffix, "adminpass123")

	def, err := dataStore.CreateGrantDefinition(context.Background(), &store.GrantDefinition{
		Name:             "full-body-" + suffix,
		Slug:             "full-body-" + suffix,
		DurationSeconds:  3600,
		Controls:         []string{store.ControlReadOnly},
		ApprovalPatterns: []string{"^DELETE"},
		CreatedBy:        admin.UID,
	})
	require.NoError(t, err)

	router := grantDefinitionsRouter(server)

	w, resp := doJSON(t, router, http.MethodPatch, "/api/v1/grant-definitions/"+def.UID.String(), adminToken,
		map[string]any{
			"name":                     "full-body-updated-" + suffix,
			"slug":                     def.Slug,
			"description":              "updated via full body",
			"duration_seconds":         7200,
			"controls":                 []string{store.ControlReadOnly, store.ControlBlockDDL},
			"max_query_counts":         nil,
			"max_bytes_transferred":    nil,
			"priority":                 nil,
			"auto_approve":             false,
			"user_group_uids":          []string{},
			"server_group_uids":        []string{},
			"approval_patterns":        []string{"^TRUNCATE", "^DROP"},
			"approver_user_group_uids": []string{},
		})
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	require.Equal(t, "full-body-updated-"+suffix, resp["name"])
	require.EqualValues(t, 7200, resp["duration_seconds"])
	require.ElementsMatch(t, []string{"^TRUNCATE", "^DROP"}, resp["approval_patterns"])
}

// TestUpdateGrantDefinition_ExplicitEmptyArrayClears pins down that presence
// still wins over absence for slice fields: a PATCH that explicitly sends
// approval_patterns: [] clears the list, which is different from omitting
// the field entirely (covered by the partial-toggle test above). Untouched
// fields (here, priority) must still survive.
func TestUpdateGrantDefinition_ExplicitEmptyArrayClears(t *testing.T) {
	t.Parallel()

	server, dataStore := setupTestServer(t)
	suffix := "ugdec"

	admin := createTestUser(t, dataStore, "admin-"+suffix, "adminpass123", []string{store.RoleAdmin})
	adminToken := loginUser(t, server, "admin-"+suffix, "adminpass123")

	priority := int16(3)
	def, err := dataStore.CreateGrantDefinition(context.Background(), &store.GrantDefinition{
		Name:             "empty-clears-" + suffix,
		Slug:             "empty-clears-" + suffix,
		DurationSeconds:  3600,
		Controls:         []string{store.ControlReadOnly},
		Priority:         &priority,
		ApprovalPatterns: []string{"^DELETE", "^DROP"},
		CreatedBy:        admin.UID,
	})
	require.NoError(t, err)

	router := grantDefinitionsRouter(server)

	w, resp := doJSON(t, router, http.MethodPatch, "/api/v1/grant-definitions/"+def.UID.String(), adminToken,
		map[string]any{"approval_patterns": []string{}})
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	require.Empty(t, resp["approval_patterns"], "an explicit empty array must clear approval_patterns")
	require.EqualValues(t, priority, resp["priority"], "a field absent from the PATCH body must survive untouched")
}

// TestGetGrantDefinition_ArchivedVersion pins down item 3 of
// specs/todos/2026-08-07-grant-definition-consistency-loose-ends.md:
// handleGetGrantDefinition must hide an archived version from a non-admin —
// matching the archived_at IS NULL filter every listing already applies —
// except when that non-admin holds a grant issued from that exact version,
// since GET /grants already renders the same definition to them unfiltered.
func TestGetGrantDefinition_ArchivedVersion(t *testing.T) {
	t.Parallel()

	server, dataStore := setupTestServer(t)
	ctx := context.Background()
	suffix := "archget"

	admin := createTestUser(t, dataStore, "admin-"+suffix, "adminpass123", []string{store.RoleAdmin})
	adminToken := loginUser(t, server, "admin-"+suffix, "adminpass123")
	owner := createTestUser(t, dataStore, "owner-"+suffix, "ownerpass123", []string{store.RoleConnector})
	ownerToken := loginUser(t, server, "owner-"+suffix, "ownerpass123")
	createTestUser(t, dataStore, "stranger-"+suffix, "strangerpass123", []string{store.RoleConnector})
	strangerToken := loginUser(t, server, "stranger-"+suffix, "strangerpass123")

	database, err := dataStore.CreateServer(ctx, &store.Server{
		Name:         "archget_db_" + suffix,
		Host:         "127.0.0.1",
		Port:         5432,
		DatabaseName: "prod",
		Username:     "pg",
		Password:     "secret",
		Protocol:     store.ProtocolPostgreSQL,
		SSLMode:      "disable",
	}, grantsTestKey)
	require.NoError(t, err)

	def := newTestDefinition(t, dataStore, admin.UID, store.GrantDefinition{})

	// Materialize a grant pinned to this exact version before archiving it.
	grant := store.BuildGrantFromDefinition(def, owner.UID, database.UID, admin.UID, time.Now())
	_, err = dataStore.CreateGrant(ctx, grant)
	require.NoError(t, err)

	// Edit the definition: archives def's row (uid unchanged), inserts a live
	// successor.
	def.Description = "edited for " + suffix
	_, err = dataStore.UpdateGrantDefinition(ctx, def)
	require.NoError(t, err)

	archived, err := dataStore.GetGrantDefinition(ctx, def.UID)
	require.NoError(t, err)
	require.NotNil(t, archived.ArchivedAt, "fixture: definition must be archived")

	router := grantDefinitionsRouter(server)
	path := "/api/v1/grant-definitions/" + def.UID.String()

	t.Run("admin reads the archived version", func(t *testing.T) {
		t.Parallel()

		w, resp := doJSON(t, router, http.MethodGet, path, adminToken, nil)
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		require.Equal(t, def.UID.String(), resp["uid"])
	})

	t.Run("a non-admin holding a grant pinned to it can still read it", func(t *testing.T) {
		t.Parallel()

		w, resp := doJSON(t, router, http.MethodGet, path, ownerToken, nil)
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		require.Equal(t, def.UID.String(), resp["uid"])
	})

	t.Run("a non-admin with no grant on it gets 404", func(t *testing.T) {
		t.Parallel()

		w, _ := doJSON(t, router, http.MethodGet, path, strangerToken, nil)
		require.Equal(t, http.StatusNotFound, w.Code)
	})
}

// TestDeactivateGrantDefinition_ReportsAndForbidsDeletion covers the two
// answers the endpoint gives for a definition that has been used: deactivation
// says how much access it just failed closed, and hard deletion is refused
// outright, because a grant's shape lives on the definition it points at.
func TestDeactivateGrantDefinition_ReportsAndForbidsDeletion(t *testing.T) {
	t.Parallel()

	server, dataStore := setupTestServer(t)
	ctx := context.Background()
	suffix := "defdelete"

	admin := createTestUser(t, dataStore, "admin-"+suffix, "adminpass123", []string{store.RoleAdmin})
	adminToken := loginUser(t, server, "admin-"+suffix, "adminpass123")
	target := createTestUser(t, dataStore, "target-"+suffix, "targetpass123", []string{store.RoleConnector})

	database, err := dataStore.CreateServer(ctx, &store.Server{
		Name:         "defdelete_db_" + suffix,
		Host:         "127.0.0.1",
		Port:         5432,
		DatabaseName: "prod",
		Username:     "pg",
		Password:     "secret",
		Protocol:     store.ProtocolPostgreSQL,
		SSLMode:      "disable",
	}, grantsTestKey)
	require.NoError(t, err)

	router := grantDefinitionsRouter(server)

	t.Run("an unused definition can be deleted outright", func(t *testing.T) {
		t.Parallel()

		def := newTestDefinition(t, dataStore, admin.UID, store.GrantDefinition{})

		w, _ := doJSON(t, router, http.MethodDelete,
			"/api/v1/grant-definitions/"+def.UID.String()+"?hard=true", adminToken, nil)
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())

		_, err := dataStore.GetGrantDefinition(ctx, def.UID)
		require.Error(t, err)
	})

	t.Run("deletion is refused once a grant references it", func(t *testing.T) {
		t.Parallel()

		def := newTestDefinition(t, dataStore, admin.UID, store.GrantDefinition{})

		w, _ := doJSON(t, router, http.MethodPost, "/api/v1/grants", adminToken, map[string]any{
			"grant_definition_id": def.UID.String(),
			"user_id":             target.UID.String(),
			"database_id":         database.UID.String(),
		})
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())

		w, resp := doJSON(t, router, http.MethodDelete,
			"/api/v1/grant-definitions/"+def.UID.String()+"?hard=true", adminToken, nil)
		require.Equal(t, http.StatusConflict, w.Code, w.Body.String())
		require.Equal(t, "CONFLICT", resp["code"])
		require.Contains(t, resp["message"], "1 grant(s)")

		// Deactivation, on the other hand, goes through — and says how many
		// grants it just stopped from authorizing anything.
		w, resp = doJSON(t, router, http.MethodDelete,
			"/api/v1/grant-definitions/"+def.UID.String(), adminToken, nil)
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		require.EqualValues(t, 1, resp["affected_grants"])
	})
}

// apiQueryCountHook counts queries whose SQL text contains a given
// substring — used to pin the "one batched query, not one per definition"
// requirement on the scoped_database_uids listing path.
type apiQueryCountHook struct {
	substring string
	count     atomic.Int64
}

func (h *apiQueryCountHook) BeforeQuery(ctx context.Context, _ *bun.QueryEvent) context.Context {
	return ctx
}

func (h *apiQueryCountHook) AfterQuery(_ context.Context, event *bun.QueryEvent) {
	if strings.Contains(event.Query, h.substring) {
		h.count.Add(1)
	}
}

// TestListGrantDefinitions_ScopedDatabaseUIDs pins option 1 from
// specs/done/2026/08/2026-08-10-server-group-scope-hint-for-non-admin-requesters.md:
// a non-admin requester sees GrantDefinition.scoped_database_uids resolved
// from server_group_uids, the "every database" (unscoped) and "scoped to
// zero databases" cases are represented unambiguously (omitted vs. `[]`,
// never confused), no group name or membership shape leaks, and resolving
// the whole listing costs exactly one membership query — never one per
// definition.
func TestListGrantDefinitions_ScopedDatabaseUIDs(t *testing.T) {
	t.Parallel()

	server, dataStore := setupTestServer(t)
	ctx := context.Background()
	suffix := "sdu"

	admin := createTestUser(t, dataStore, "admin-"+suffix, "adminpass123", []string{store.RoleAdmin})
	createTestUser(t, dataStore, "req-"+suffix, "reqpass1234", []string{store.RoleConnector})
	requesterToken := loginUser(t, server, "req-"+suffix, "reqpass1234")

	dbA := createTestDBEntry(t, dataStore, "sdu_a_"+suffix, true)
	dbB := createTestDBEntry(t, dataStore, "sdu_b_"+suffix, true)
	createTestDBEntry(t, dataStore, "sdu_c_"+suffix, true) // in scope of nothing below

	// A distinctive, secret-looking group name. /server-groups is
	// admin-only precisely because group identity and membership are
	// access-relevant — the response here must never carry it, only the
	// resolved database uids.
	secretGroupName := "top-secret-finance-replicas-" + suffix

	populatedGroup, err := dataStore.CreateServerGroup(ctx, &store.ServerGroup{Name: secretGroupName})
	require.NoError(t, err)
	require.NoError(t, dataStore.AddServerToGroup(ctx, populatedGroup.UID, dbA.UID))
	require.NoError(t, dataStore.AddServerToGroup(ctx, populatedGroup.UID, dbB.UID))

	emptyGroup, err := dataStore.CreateServerGroup(ctx, &store.ServerGroup{Name: "empty-" + suffix})
	require.NoError(t, err)

	scopedDef, err := dataStore.CreateGrantDefinition(ctx, &store.GrantDefinition{
		Name:            "scoped-" + suffix,
		Slug:            "scoped-" + suffix,
		DurationSeconds: 3600,
		Controls:        []string{store.ControlReadOnly},
		ServerGroupUIDs: []uuid.UUID{populatedGroup.UID},
		CreatedBy:       admin.UID,
	})
	require.NoError(t, err)

	emptyScopedDef, err := dataStore.CreateGrantDefinition(ctx, &store.GrantDefinition{
		Name:            "empty-scoped-" + suffix,
		Slug:            "empty-scoped-" + suffix,
		DurationSeconds: 3600,
		Controls:        []string{store.ControlReadOnly},
		ServerGroupUIDs: []uuid.UUID{emptyGroup.UID},
		CreatedBy:       admin.UID,
	})
	require.NoError(t, err)

	unscopedDef := createTestGrantDefinition(t, dataStore, *admin, "unscoped-"+suffix, false)

	router := scopedRouter(server)

	// The listing must resolve every definition's scope with exactly one
	// membership query, regardless of how many scoped definitions (and
	// groups) it contains.
	hook := &apiQueryCountHook{substring: "server_group_members"}
	dataStore.DB().AddQueryHook(hook) //nolint:staticcheck // must mutate the store DB the handlers use; WithQueryHook returns a clone

	w, resp := doJSON(t, router, http.MethodGet, "/api/v1/grant-definitions", requesterToken, nil)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())

	require.EqualValues(t, 1, hook.count.Load(),
		"listing grant definitions must batch scope resolution into one query, not one per definition")

	// The group's name must never appear anywhere in the response.
	require.NotContains(t, w.Body.String(), secretGroupName)

	list, ok := resp["grant_definitions"].([]any)
	require.True(t, ok)

	byName := make(map[string]map[string]any, len(list))

	for _, item := range list {
		def, ok := item.(map[string]any)
		require.True(t, ok)

		name, ok := def["name"].(string)
		require.True(t, ok)

		byName[name] = def
	}

	scoped, ok := byName[scopedDef.Name]
	require.True(t, ok, "non-admin should see the scoped definition")
	scopedUIDs, ok := scoped["scoped_database_uids"].([]any)
	require.True(t, ok, "a definition scoped to a populated group must carry a resolved (non-null) scoped_database_uids")
	require.ElementsMatch(t, []any{dbA.UID.String(), dbB.UID.String()}, scopedUIDs)

	emptyScoped, ok := byName[emptyScopedDef.Name]
	require.True(t, ok)
	emptyScopedRaw, present := emptyScoped["scoped_database_uids"]
	require.True(t, present, "a definition scoped to an empty group must still carry the key, as []")
	require.Empty(t, emptyScopedRaw, "an empty resolved set is [], never confused with 'every database'")

	unscoped, ok := byName[unscopedDef.Name]
	require.True(t, ok)
	_, present = unscoped["scoped_database_uids"]
	require.False(t, present,
		"an unscoped definition (empty server_group_uids) must omit the field entirely: that is what means every database")

	// GET by uid/slug carries the same resolved value.
	w, resp = doJSON(t, router, http.MethodGet, "/api/v1/grant-definitions/"+scopedDef.UID.String(), requesterToken, nil)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	getUIDs, ok := resp["scoped_database_uids"].([]any)
	require.True(t, ok)
	require.ElementsMatch(t, []any{dbA.UID.String(), dbB.UID.String()}, getUIDs)
}

// TestGrantDefinition_BlockOpaqueDynamicSQLControl: the opt-in control
// round-trips through create and update, and an edit that adds or removes it
// versions the definition like any other control change.
func TestGrantDefinition_BlockOpaqueDynamicSQLControl(t *testing.T) {
	t.Parallel()

	server, dataStore := setupTestServer(t)
	suffix := "gdbod"

	createTestUser(t, dataStore, "admin-"+suffix, "adminpass123", []string{store.RoleAdmin})
	adminToken := loginUser(t, server, "admin-"+suffix, "adminpass123")

	router := grantDefinitionsRouter(server)

	body := validCreateDefinitionBody("Opaque "+suffix, "opaque-"+suffix)
	body["controls"] = []string{store.ControlBlockOpaqueDynamicSQL}

	w, created := doJSON(t, router, http.MethodPost, "/api/v1/grant-definitions", adminToken, body)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	require.ElementsMatch(t, []string{store.ControlBlockOpaqueDynamicSQL}, created["controls"])

	firstUID, ok := created["uid"].(string)
	require.True(t, ok)

	// Adding a control to it is an edit like any other: a new version.
	w, updated := doJSON(t, router, http.MethodPatch, "/api/v1/grant-definitions/"+firstUID, adminToken,
		map[string]any{"controls": []string{store.ControlBlockCopy, store.ControlBlockOpaqueDynamicSQL}})
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	require.ElementsMatch(t,
		[]string{store.ControlBlockCopy, store.ControlBlockOpaqueDynamicSQL}, updated["controls"])
	require.NotEqual(t, firstUID, updated["uid"], "a control change versions the definition")
	require.Equal(t, created["lineage_uid"], updated["lineage_uid"])

	// The persisted live version carries it.
	w, got := doJSON(t, router, http.MethodGet, "/api/v1/grant-definitions/opaque-"+suffix, adminToken, nil)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	require.ElementsMatch(t,
		[]string{store.ControlBlockCopy, store.ControlBlockOpaqueDynamicSQL}, got["controls"])

	// The archived version keeps the shape it had.
	prev, err := dataStore.GetGrantDefinition(context.Background(), uuid.MustParse(firstUID))
	require.NoError(t, err)
	require.NotNil(t, prev.ArchivedAt)
	require.Equal(t, []string{store.ControlBlockOpaqueDynamicSQL}, []string(prev.Controls))

	// An unknown spelling is still rejected.
	bad := validCreateDefinitionBody("Bad control "+suffix, "bad-control-"+suffix)
	bad["controls"] = []string{"block_opaque_dynamic"}
	w, resp := doJSON(t, router, http.MethodPost, "/api/v1/grant-definitions", adminToken, bad)
	require.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())
	require.Equal(t, "VALIDATION_ERROR", resp["code"])
}
