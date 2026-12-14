package archive

import (
	"context"
	"os"
	"path"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fclairamb/dbbat/internal/store"
)

// A store writer points closed connection A, past its delete window, at the
// object of connection V. The sweeper deletes by the sealed key only: V's
// object stays, and A's row is reported as a seal mismatch.
func TestArchiveDeletionUsesSealedKey(t *testing.T) { //nolint:paralleltest // sequential tests share one database
	s := testStore(t)
	ctx := context.Background()
	dir := t.TempDir()
	key := make([]byte, 32)

	// Archived after 1s, never deleted: both objects are written.
	fa := newFixture(t, s, "sealed_a", i64(1), nil, []int{2}, 3*time.Hour)
	fv := newFixture(t, s, "sealed_v", i64(1), nil, []int{2}, 3*time.Hour)
	a := openArchiver(t, s, dir)

	res, err := a.Pass(ctx)
	require.NoError(t, err)
	require.Equal(t, 2, res.Archived)
	require.Zero(t, res.Deleted)

	refA, err := s.GetConnectionArchive(ctx, fa.conn.UID)
	require.NoError(t, err)
	refV, err := s.GetConnectionArchive(ctx, fv.conn.UID)
	require.NoError(t, err)

	// A now claims V's object, and A's server gets a 2h delete window.
	_, err = s.DB().ExecContext(ctx, `UPDATE connections SET archive_key = ? WHERE uid = ?`, refV.Key, fa.conn.UID)
	require.NoError(t, err)
	require.NoError(t, s.UpdateServer(ctx, fa.server.UID, store.ServerUpdate{
		DeleteAfter: store.OptionalSeconds{Set: true, Value: i64(7200)},
	}, key))

	res, err = a.Pass(ctx)
	require.NoError(t, err)
	assert.Zero(t, res.Deleted, "nothing is deleted on a row that disagrees with its seal")
	assert.Equal(t, 1, res.SealMismatches)

	assert.ElementsMatch(t, []string{refA.Key, refV.Key}, listFiles(t, dir), "both objects stay")

	_, err = s.GetConnectionArchive(ctx, fa.conn.UID)
	require.ErrorIs(t, err, store.ErrArchiveSealMismatch)

	conn, err := s.GetConnectionByUID(ctx, fa.conn.UID)
	require.NoError(t, err)
	assert.Nil(t, conn.ArchiveDeletedAt, "A's deletion is not sealed")

	// Positive control: V matches its seal and, once due, is deleted and sealed
	// as connection.archive_deleted with its own key; its empty server=
	// directory goes with it.
	require.NoError(t, s.UpdateServer(ctx, fv.server.UID, store.ServerUpdate{
		DeleteAfter: store.OptionalSeconds{Set: true, Value: i64(7200)},
	}, key))

	res, err = a.Pass(ctx)
	require.NoError(t, err)
	assert.Equal(t, 1, res.Deleted)
	assert.Equal(t, 1, res.SealMismatches, "A is still left in place")

	assert.Equal(t, []string{refA.Key}, listFiles(t, dir))

	_, err = os.Stat(filepath.Join(dir, filepath.FromSlash(path.Dir(refV.Key))))
	assert.True(t, os.IsNotExist(err), "V's empty server= directory is removed")

	conn, err = s.GetConnectionByUID(ctx, fv.conn.UID)
	require.NoError(t, err)
	assert.NotNil(t, conn.ArchiveDeletedAt)

	et := store.AuditEventConnectionArchiveDeleted
	events, err := s.ListAuditEvents(ctx, store.AuditFilter{EventType: &et})
	require.NoError(t, err)

	found := false

	for _, e := range events {
		d := string(e.Details)
		if strings.Contains(d, fv.conn.UID.String()) && strings.Contains(d, refV.Key) {
			found = true
		}

		assert.NotContains(t, d, fa.conn.UID.String(), "no deletion is sealed under A")
	}

	assert.True(t, found, "V's deletion is sealed with its own key")
}

func TestValidKeyRefusesTraversal(t *testing.T) {
	t.Parallel()

	good := RowsKey(time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC), uuid.New(), uuid.New())
	assert.True(t, ValidKey(good))

	for _, k := range []string{
		"", "/v1/rows/x.parquet", "v1/rows/../../etc/x.parquet", "v1/rows/..", "../x.parquet",
		"v1//x.parquet", "v1/./x.parquet", "v1/rows/", "v1/Rows/x.parquet",
	} {
		assert.False(t, ValidKey(k), k)
	}
}

// A key with a '..' segment is refused before any bucket call (the archiver
// and the readers here have no bucket: a call would panic), and no directory
// outside the archive root is removed.
func TestDeleteAndReadRefuseTraversalKey(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	root := t.TempDir()
	archiveDir := filepath.Join(root, "archive")
	outside := filepath.Join(root, "outside", "empty")
	require.NoError(t, os.MkdirAll(archiveDir, 0o700))
	require.NoError(t, os.MkdirAll(outside, 0o700))

	a := &Archiver{dir: archiveDir}
	bad := "v1/rows/../../../outside/empty/x.parquet"

	require.ErrorIs(t, a.deleteObject(ctx, bad), ErrInvalidKey)

	_, err := Download(ctx, nil, Object{Key: bad, SHA256: "x", Size: 1})
	require.ErrorIs(t, err, ErrInvalidKey)

	_, err = Read[RowRecord](ctx, nil, Object{Key: bad, SHA256: "x", Size: 1}, 0, 1)
	require.ErrorIs(t, err, ErrInvalidKey)

	_, err = ReadQueryRows(ctx, nil, Object{Key: bad, SHA256: "x", Size: 1, ConnectionUID: uuid.New()}, uuid.New(), 0, 1)
	require.ErrorIs(t, err, ErrInvalidKey)

	// Even called directly, the directory cleanup stays inside the archive root.
	a.removeEmptyDirs(bad)
	a.removeEmptyDirs("../outside/empty/x.parquet")

	assert.DirExists(t, outside)
	assert.DirExists(t, archiveDir)
}

// The empty date= and server= directories of a deleted key are removed, the
// v1/rows prefix is kept.
func TestRemoveEmptyDirsInsideRoot(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	key := RowsKey(time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC), uuid.New(), uuid.New())
	require.NoError(t, os.MkdirAll(filepath.Join(dir, filepath.FromSlash(path.Dir(key))), 0o700))

	(&Archiver{dir: dir}).removeEmptyDirs(key)
	(&Archiver{}).removeEmptyDirs(key) // not a file:// bucket: a no-op

	assert.DirExists(t, filepath.Join(dir, "v1", "rows"))
	assert.NoDirExists(t, filepath.Join(dir, "v1", "rows", "date=2026-12-14"))
}
