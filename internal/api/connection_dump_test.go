package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/fclairamb/dbbat/internal/dump"
	"github.com/fclairamb/dbbat/internal/store"
)

// newDumpTestRouter mounts the capture routes with the production middleware
// chain and role gates (see server.go).
func newDumpTestRouter(server *Server) *gin.Engine {
	router := gin.New()
	router.Use(server.authMiddleware())
	router.GET("/api/v1/connections/:uid/dump", server.requireAdmin(), server.handleGetConnectionDump)
	router.DELETE("/api/v1/connections/:uid/dump", server.requireAdmin(), server.handleDeleteConnectionDump)

	return router
}

func doDumpRequest(router *gin.Engine, method, token, uid string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, "/api/v1/connections/"+uid+"/dump", http.NoBody)
	req.Header.Set("Authorization", "Bearer "+token)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	return w
}

// enableDumpStorage points the server at a spool directory and a file:// blob
// bucket — the same code path an s3:// deployment takes, minus the cloud.
func enableDumpStorage(t *testing.T, server *Server, dataStore *store.Store) (string, *dump.Uploader) {
	t.Helper()

	spool := t.TempDir()
	server.config.Dump.Dir = spool

	uploader, err := dump.OpenUploader(t.Context(), dump.UploaderOptions{
		URL:        "file://" + t.TempDir(),
		SpoolDir:   spool,
		InstanceID: "api-test",
		Recorder:   dataStore,
	})
	require.NoError(t, err)

	server.SetDumpStorage(uploader)
	t.Cleanup(func() { _ = uploader.Close() })

	return spool, uploader
}

// uploadCapture runs a capture through the real write path — spool file, then
// the uploader — and returns the key once it has been recorded on the row.
// That is exactly what a proxy session does when it closes.
func uploadCapture(
	t *testing.T, dataStore *store.Store, uploader *dump.Uploader,
	spool string, uid uuid.UUID, body string,
) string {
	t.Helper()

	path := filepath.Join(spool, uid.String()+dump.FileExt)
	require.NoError(t, os.WriteFile(path, []byte(body), 0o600))

	uploader.Finish(t.Context(), uid)

	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		conn, err := dataStore.GetConnectionByUID(t.Context(), uid)
		require.NoError(t, err)

		// Wait for the *terminal* state, not a mid-sequence one. The uploader
		// records the key on the row and only then removes the spool file, so
		// seeing the key says nothing yet about the local copy — and a caller
		// that returned here early would be served from the very spool file it
		// means to prove absent.
		if conn.DumpKey != "" && !captureFileExists(t, path) {
			return conn.DumpKey
		}

		time.Sleep(10 * time.Millisecond)
	}

	t.Fatalf("capture for %s was never uploaded and dropped from the spool", uid)

	return ""
}

// captureFileExists reports whether path is still on disk, failing the test on
// any stat error other than a plain absence.
func captureFileExists(t *testing.T, path string) bool {
	t.Helper()

	if _, err := os.Stat(path); err != nil {
		require.ErrorIs(t, err, os.ErrNotExist)

		return false
	}

	return true
}

// TestGetConnectionDump_FallsBackToBlobStorage is the case local-only storage
// cannot serve at all: the capture was uploaded and the local copy is gone, so
// the only way to find it is the key recorded on the connection row.
func TestGetConnectionDump_FallsBackToBlobStorage(t *testing.T) {
	t.Parallel()

	server, dataStore := setupTestServer(t)
	suffix := "dumpremote"

	admin := createTestUser(t, dataStore, "admin-"+suffix, "adminpass123", []string{store.RoleAdmin})
	token := loginUser(t, server, "admin-"+suffix, "adminpass123")

	db := createTestDBEntry(t, dataStore, "db_"+suffix, true)
	conn, err := dataStore.CreateConnection(t.Context(), admin.UID, db.UID, "10.1.1.1")
	require.NoError(t, err)

	spool, uploader := enableDumpStorage(t, server, dataStore)
	uploadCapture(t, dataStore, uploader, spool, conn.UID, "remote-capture-bytes")

	router := newDumpTestRouter(server)
	w := doDumpRequest(router, http.MethodGet, token, conn.UID.String())

	require.Equal(t, http.StatusOK, w.Code, "response body: %s", w.Body.String())
	require.Equal(t, "remote-capture-bytes", w.Body.String())
	require.Equal(t, dump.ContentType, w.Header().Get("Content-Type"))
	require.Contains(t, w.Header().Get("Content-Disposition"), conn.UID.String()+dump.FileExt)
}

// TestGetConnectionDump_PrefersTheLocalSpool keeps the pre-existing behavior
// honest: a capture still in the spool is served without touching the bucket.
func TestGetConnectionDump_PrefersTheLocalSpool(t *testing.T) {
	t.Parallel()

	server, dataStore := setupTestServer(t)
	suffix := "dumplocal"

	admin := createTestUser(t, dataStore, "admin-"+suffix, "adminpass123", []string{store.RoleAdmin})
	token := loginUser(t, server, "admin-"+suffix, "adminpass123")

	db := createTestDBEntry(t, dataStore, "db_"+suffix, true)
	conn, err := dataStore.CreateConnection(t.Context(), admin.UID, db.UID, "10.1.1.1")
	require.NoError(t, err)

	spool, _ := enableDumpStorage(t, server, dataStore)
	local := filepath.Join(spool, conn.UID.String()+dump.FileExt)
	require.NoError(t, os.WriteFile(local, []byte("local-capture-bytes"), 0o600))

	router := newDumpTestRouter(server)
	w := doDumpRequest(router, http.MethodGet, token, conn.UID.String())

	require.Equal(t, http.StatusOK, w.Code, "response body: %s", w.Body.String())
	require.Equal(t, "local-capture-bytes", w.Body.String())
}

// TestGetConnectionDump_NotFoundWithoutACapture covers both 404 cases: captures
// disabled server-wide, and no capture for this connection.
func TestGetConnectionDump_NotFoundWithoutACapture(t *testing.T) {
	t.Parallel()

	server, dataStore := setupTestServer(t)
	suffix := "dumpmissing"

	admin := createTestUser(t, dataStore, "admin-"+suffix, "adminpass123", []string{store.RoleAdmin})
	token := loginUser(t, server, "admin-"+suffix, "adminpass123")

	db := createTestDBEntry(t, dataStore, "db_"+suffix, true)
	conn, err := dataStore.CreateConnection(t.Context(), admin.UID, db.UID, "10.1.1.1")
	require.NoError(t, err)

	router := newDumpTestRouter(server)

	// Captures disabled entirely — the default.
	require.Equal(t, http.StatusNotFound,
		doDumpRequest(router, http.MethodGet, token, conn.UID.String()).Code)

	enableDumpStorage(t, server, dataStore)

	// Enabled, but this connection has neither a spool file nor a stored key.
	require.Equal(t, http.StatusNotFound,
		doDumpRequest(router, http.MethodGet, token, conn.UID.String()).Code)
}

// TestDeleteConnectionDump_RemovesTheUploadedObject checks the delete path ends
// with the capture unreachable *and* the row no longer pointing at it.
func TestDeleteConnectionDump_RemovesTheUploadedObject(t *testing.T) {
	t.Parallel()

	server, dataStore := setupTestServer(t)
	suffix := "dumpdelete"

	admin := createTestUser(t, dataStore, "admin-"+suffix, "adminpass123", []string{store.RoleAdmin})
	token := loginUser(t, server, "admin-"+suffix, "adminpass123")

	db := createTestDBEntry(t, dataStore, "db_"+suffix, true)
	conn, err := dataStore.CreateConnection(t.Context(), admin.UID, db.UID, "10.1.1.1")
	require.NoError(t, err)

	spool, uploader := enableDumpStorage(t, server, dataStore)
	key := uploadCapture(t, dataStore, uploader, spool, conn.UID, "remote-capture-bytes")

	router := newDumpTestRouter(server)
	require.Equal(t, http.StatusNoContent,
		doDumpRequest(router, http.MethodDelete, token, conn.UID.String()).Code)

	stored, err := dataStore.GetConnectionByUID(t.Context(), conn.UID)
	require.NoError(t, err)
	require.Empty(t, stored.DumpKey)

	_, err = uploader.Open(t.Context(), key)
	require.ErrorIs(t, err, os.ErrNotExist)

	// Nothing left to delete.
	require.Equal(t, http.StatusNotFound,
		doDumpRequest(router, http.MethodDelete, token, conn.UID.String()).Code)
}

// TestConnectionDumpKeyIsNotAPISurface: the key names a bucket and a layout,
// which callers have no use for — they have the download endpoint.
func TestConnectionDumpKeyIsNotAPISurface(t *testing.T) {
	t.Parallel()

	server, dataStore := setupTestServer(t)
	suffix := "dumpkeyhidden"

	admin := createTestUser(t, dataStore, "admin-"+suffix, "adminpass123", []string{store.RoleAdmin})
	token := loginUser(t, server, "admin-"+suffix, "adminpass123")

	db := createTestDBEntry(t, dataStore, "db_"+suffix, true)
	conn, err := dataStore.CreateConnection(t.Context(), admin.UID, db.UID, "10.1.1.1")
	require.NoError(t, err)

	require.NoError(t, dataStore.SetConnectionDumpKey(t.Context(), conn.UID, "2026/08/05/api-test/x.pcapng"))

	router := newConnectionsTestRouter(server)
	w := doGetConnection(router, token, conn.UID.String())

	require.Equal(t, http.StatusOK, w.Code, "response body: %s", w.Body.String())
	require.NotContains(t, w.Body.String(), "dump_key")
	require.NotContains(t, w.Body.String(), "api-test")
}

// connectionDumpMetadataBody decodes just the "dump" field of a GET
// /connections/{uid} response.
type connectionDumpMetadataBody struct {
	Dump DumpMetadata `json:"dump"`
}

// TestGetConnection_DumpMetadata_Disabled verifies the detail response
// reports available:false when captures are disabled server-wide — the
// default.
func TestGetConnection_DumpMetadata_Disabled(t *testing.T) {
	t.Parallel()

	server, dataStore := setupTestServer(t)
	suffix := "dumpmetaoff"

	admin := createTestUser(t, dataStore, "admin-"+suffix, "adminpass123", []string{store.RoleAdmin})
	token := loginUser(t, server, "admin-"+suffix, "adminpass123")

	db := createTestDBEntry(t, dataStore, "db_"+suffix, true)
	conn, err := dataStore.CreateConnection(t.Context(), admin.UID, db.UID, "10.1.1.1")
	require.NoError(t, err)

	router := newConnectionsTestRouter(server)
	w := doGetConnection(router, token, conn.UID.String())
	require.Equal(t, http.StatusOK, w.Code, "response body: %s", w.Body.String())

	var body connectionDumpMetadataBody
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
	require.False(t, body.Dump.Available)
	require.Zero(t, body.Dump.SizeBytes)
}

// TestGetConnection_DumpMetadata_LocalCapture verifies the detail response
// reports the real size of a capture still sitting in the local spool.
func TestGetConnection_DumpMetadata_LocalCapture(t *testing.T) {
	t.Parallel()

	server, dataStore := setupTestServer(t)
	suffix := "dumpmetalocal"

	admin := createTestUser(t, dataStore, "admin-"+suffix, "adminpass123", []string{store.RoleAdmin})
	token := loginUser(t, server, "admin-"+suffix, "adminpass123")

	db := createTestDBEntry(t, dataStore, "db_"+suffix, true)
	conn, err := dataStore.CreateConnection(t.Context(), admin.UID, db.UID, "10.1.1.1")
	require.NoError(t, err)

	spool, _ := enableDumpStorage(t, server, dataStore)
	body := "twelve-bytes"
	require.NoError(t, os.WriteFile(filepath.Join(spool, conn.UID.String()+dump.FileExt), []byte(body), 0o600))

	router := newConnectionsTestRouter(server)
	w := doGetConnection(router, token, conn.UID.String())
	require.Equal(t, http.StatusOK, w.Code, "response body: %s", w.Body.String())

	var got connectionDumpMetadataBody
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &got))
	require.True(t, got.Dump.Available)
	require.EqualValues(t, len(body), got.Dump.SizeBytes)
}

// TestGetConnection_DumpMetadata_RemoteCapture verifies the detail response
// reports available:true with the real size for a capture that only exists
// in blob storage — the case an os.Stat-only check would miss, and exactly
// what the shared dumpLocator/dumpMetadata helper exists to fix.
func TestGetConnection_DumpMetadata_RemoteCapture(t *testing.T) {
	t.Parallel()

	server, dataStore := setupTestServer(t)
	suffix := "dumpmetaremote"

	admin := createTestUser(t, dataStore, "admin-"+suffix, "adminpass123", []string{store.RoleAdmin})
	token := loginUser(t, server, "admin-"+suffix, "adminpass123")

	db := createTestDBEntry(t, dataStore, "db_"+suffix, true)
	conn, err := dataStore.CreateConnection(t.Context(), admin.UID, db.UID, "10.1.1.1")
	require.NoError(t, err)

	spool, uploader := enableDumpStorage(t, server, dataStore)
	body := "twenty-remote-bytes!"
	uploadCapture(t, dataStore, uploader, spool, conn.UID, body)

	router := newConnectionsTestRouter(server)
	w := doGetConnection(router, token, conn.UID.String())
	require.Equal(t, http.StatusOK, w.Code, "response body: %s", w.Body.String())

	var got connectionDumpMetadataBody
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &got))
	require.True(t, got.Dump.Available)
	require.EqualValues(t, len(body), got.Dump.SizeBytes)
}

// TestGetConnectionDump_ViewerTokenForbidden verifies the download endpoint
// was narrowed from admin-or-viewer to admin-only: a viewer token, which
// used to succeed, must now be rejected.
func TestGetConnectionDump_ViewerTokenForbidden(t *testing.T) {
	t.Parallel()

	server, dataStore := setupTestServer(t)
	suffix := "dumpviewer403"

	admin := createTestUser(t, dataStore, "admin-"+suffix, "adminpass123", []string{store.RoleAdmin})
	createTestUser(t, dataStore, "viewer-"+suffix, "viewerpass123", []string{store.RoleViewer})
	viewerToken := loginUser(t, server, "viewer-"+suffix, "viewerpass123")

	db := createTestDBEntry(t, dataStore, "db_"+suffix, true)
	conn, err := dataStore.CreateConnection(t.Context(), admin.UID, db.UID, "10.1.1.1")
	require.NoError(t, err)

	spool, _ := enableDumpStorage(t, server, dataStore)
	require.NoError(t, os.WriteFile(filepath.Join(spool, conn.UID.String()+dump.FileExt), []byte("bytes"), 0o600))

	router := newDumpTestRouter(server)
	w := doDumpRequest(router, http.MethodGet, viewerToken, conn.UID.String())
	require.Equal(t, http.StatusForbidden, w.Code, "response body: %s", w.Body.String())
}

// dumpDeletedEntries returns the dump.deleted audit entries, decoded.
func dumpDeletedEntries(t *testing.T, dataStore *store.Store) []map[string]any {
	t.Helper()

	typ := store.AuditEventDumpDeleted
	events, err := dataStore.ListAuditEvents(t.Context(), store.AuditFilter{EventType: &typ})
	require.NoError(t, err)

	out := make([]map[string]any, 0, len(events))

	for _, e := range events {
		var d map[string]any
		require.NoError(t, json.Unmarshal(e.Details, &d))

		d["_performed_by"] = e.PerformedBy
		out = append(out, d)
	}

	return out
}

func TestDeleteConnectionDump_WritesAnAuditEntry(t *testing.T) {
	t.Parallel()

	server, dataStore := setupTestServer(t)
	suffix := "dumpaudit"

	admin := createTestUser(t, dataStore, "admin-"+suffix, "adminpass123", []string{store.RoleAdmin})
	token := loginUser(t, server, "admin-"+suffix, "adminpass123")
	db := createTestDBEntry(t, dataStore, "db_"+suffix, true)

	localConn, err := dataStore.CreateConnection(t.Context(), admin.UID, db.UID, "10.1.1.1")
	require.NoError(t, err)

	remoteConn, err := dataStore.CreateConnection(t.Context(), admin.UID, db.UID, "10.1.1.2")
	require.NoError(t, err)

	spool, uploader := enableDumpStorage(t, server, dataStore)
	key := uploadCapture(t, dataStore, uploader, spool, remoteConn.UID, "remote-capture-bytes")

	localPath := filepath.Join(spool, localConn.UID.String()+dump.FileExt)
	require.NoError(t, os.WriteFile(localPath, []byte("local"), 0o600))

	router := newDumpTestRouter(server)
	require.Equal(t, http.StatusNoContent,
		doDumpRequest(router, http.MethodDelete, token, localConn.UID.String()).Code)
	require.Equal(t, http.StatusNoContent,
		doDumpRequest(router, http.MethodDelete, token, remoteConn.UID.String()).Code)

	byUID := map[string]map[string]any{}
	for _, e := range dumpDeletedEntries(t, dataStore) {
		uid, ok := e["connection_uid"].(string)
		require.True(t, ok)

		byUID[uid] = e
	}

	require.Len(t, byUID, 2)

	local := byUID[localConn.UID.String()]
	require.Equal(t, []any{"local"}, local["locations"])
	require.Equal(t, "api", local["source"])
	require.InDelta(t, 5, local["size_bytes"], 0)
	require.NotNil(t, local["_performed_by"])

	actor, ok := local["_performed_by"].(*uuid.UUID)
	require.True(t, ok)
	require.Equal(t, admin.UID, *actor)

	// Only the spool copy was removed while blob storage is configured: an
	// upload of it may have been running, and the entry says so.
	require.Equal(t, true, local["upload_may_be_in_flight"])

	remote := byUID[remoteConn.UID.String()]
	require.Equal(t, []any{"remote"}, remote["locations"])
	require.Equal(t, key, remote["key"])
	require.InDelta(t, len("remote-capture-bytes"), remote["size_bytes"], 0)
	require.NotContains(t, remote, "upload_may_be_in_flight")
}

// TestDeleteConnectionDump_SpoolAndKeyBothGo is the state an upload passes
// through between recording its key and dropping the spool file: a delete
// landing there removes both copies and clears the key, and says nothing about
// an upload in flight since the key was already there.
func TestDeleteConnectionDump_SpoolAndKeyBothGo(t *testing.T) {
	t.Parallel()

	server, dataStore := setupTestServer(t)
	suffix := "dumpboth"

	admin := createTestUser(t, dataStore, "admin-"+suffix, "adminpass123", []string{store.RoleAdmin})
	token := loginUser(t, server, "admin-"+suffix, "adminpass123")
	db := createTestDBEntry(t, dataStore, "db_"+suffix, true)

	conn, err := dataStore.CreateConnection(t.Context(), admin.UID, db.UID, "10.1.1.3")
	require.NoError(t, err)

	spool, uploader := enableDumpStorage(t, server, dataStore)
	key := uploadCapture(t, dataStore, uploader, spool, conn.UID, "remote-bytes")

	// The spool copy is back, as if the uploader had not removed it yet.
	path := filepath.Join(spool, conn.UID.String()+dump.FileExt)
	require.NoError(t, os.WriteFile(path, []byte("spool"), 0o600))

	router := newDumpTestRouter(server)
	require.Equal(t, http.StatusNoContent,
		doDumpRequest(router, http.MethodDelete, token, conn.UID.String()).Code)

	require.False(t, captureFileExists(t, path))

	_, err = uploader.Stat(t.Context(), key)
	require.ErrorIs(t, err, os.ErrNotExist)

	got, err := dataStore.GetConnectionByUID(t.Context(), conn.UID)
	require.NoError(t, err)
	require.Empty(t, got.DumpKey)

	entries := dumpDeletedEntries(t, dataStore)
	require.Len(t, entries, 1)
	require.Equal(t, []any{"local", "remote"}, entries[0]["locations"])
	require.Equal(t, key, entries[0]["key"])
	require.NotContains(t, entries[0], "upload_may_be_in_flight")
}

func TestDeleteConnectionDump_FailureWritesNoEntry(t *testing.T) {
	t.Parallel()

	server, dataStore := setupTestServer(t)
	suffix := "dumpnoaudit"

	admin := createTestUser(t, dataStore, "admin-"+suffix, "adminpass123", []string{store.RoleAdmin})
	token := loginUser(t, server, "admin-"+suffix, "adminpass123")
	db := createTestDBEntry(t, dataStore, "db_"+suffix, true)

	conn, err := dataStore.CreateConnection(t.Context(), admin.UID, db.UID, "10.1.1.1")
	require.NoError(t, err)

	spool, _ := enableDumpStorage(t, server, dataStore)
	router := newDumpTestRouter(server)

	// Nothing to delete: 404, no entry.
	require.Equal(t, http.StatusNotFound,
		doDumpRequest(router, http.MethodDelete, token, conn.UID.String()).Code)

	// A path that cannot be removed (a non-empty directory under the capture's
	// name) is a failed delete.
	path := filepath.Join(spool, conn.UID.String()+dump.FileExt)
	require.NoError(t, os.MkdirAll(filepath.Join(path, "x"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(path, "x", "f"), []byte("f"), 0o600))

	require.Equal(t, http.StatusInternalServerError,
		doDumpRequest(router, http.MethodDelete, token, conn.UID.String()).Code)

	require.Empty(t, dumpDeletedEntries(t, dataStore))
}
