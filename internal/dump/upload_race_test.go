package dump

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// raceUploader is newTestUploader with the bucket directory exposed, so a test
// can prove no object at all is left in it.
func raceUploader(t *testing.T) (*Uploader, string, string, *recorder) {
	t.Helper()

	spool := t.TempDir()
	bucketDir := t.TempDir()
	rec := newRecorder()

	u, err := OpenUploader(t.Context(), UploaderOptions{
		URL:        "file://" + bucketDir,
		SpoolDir:   spool,
		InstanceID: "test-instance",
		Recorder:   rec,
	})
	require.NoError(t, err)

	t.Cleanup(func() { _ = u.Close() })

	return u, spool, bucketDir, rec
}

// bucketObjects lists the capture objects in a file:// bucket directory.
func bucketObjects(t *testing.T, dir string) []string {
	t.Helper()

	var out []string

	require.NoError(t, filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}

		if !d.IsDir() && filepath.Ext(p) == FileExt {
			out = append(out, p)
		}

		return nil
	}))

	return out
}

// TestUploadDeletedDuringCopyLeavesNoObject is finding L4's main case: the
// delete endpoint removes the spool file while the uploader, holding it open,
// is still copying. The delete must win — no object, no key.
func TestUploadDeletedDuringCopyLeavesNoObject(t *testing.T) {
	t.Parallel()

	u, spool, bucketDir, rec := raceUploader(t)

	uid := uuid.New()
	path := spoolCapture(t, spool, uid, "pcapng-bytes")

	u.hook = func(point int) {
		if point == hookCopied {
			require.NoError(t, os.Remove(path))
		}
	}

	_, err := u.upload(t.Context(), uid)
	require.ErrorIs(t, err, errDeletedDuringUpload)

	assert.Empty(t, bucketObjects(t, bucketDir))
	assert.Empty(t, rec.key(uid))
	assert.Equal(t, 0, rec.count())
}

// A delete landing after the object is committed but before its key is
// recorded removes the object; the key is never stored.
func TestUploadDeletedBeforeTheKeyIsRecordedRemovesTheObject(t *testing.T) {
	t.Parallel()

	u, spool, bucketDir, rec := raceUploader(t)

	uid := uuid.New()
	path := spoolCapture(t, spool, uid, "pcapng-bytes")

	u.hook = func(point int) {
		if point == hookCommitted {
			require.Len(t, bucketObjects(t, bucketDir), 1, "the object is committed at this point")
			require.NoError(t, os.Remove(path))
		}
	}

	_, err := u.upload(t.Context(), uid)
	require.ErrorIs(t, err, errDeletedDuringUpload)

	assert.Empty(t, bucketObjects(t, bucketDir))
	assert.Equal(t, 0, rec.count())
}

// A delete landing between recording the key and the uploader's own removal of
// the spool file removes the object and clears the key again.
func TestUploadDeletedAfterTheKeyIsRecordedClearsIt(t *testing.T) {
	t.Parallel()

	u, spool, bucketDir, rec := raceUploader(t)

	uid := uuid.New()
	path := spoolCapture(t, spool, uid, "pcapng-bytes")

	rec.onSet = func(uuid.UUID) { _ = os.Remove(path) }

	_, err := u.upload(t.Context(), uid)
	require.ErrorIs(t, err, errDeletedDuringUpload)

	assert.Empty(t, bucketObjects(t, bucketDir))
	assert.Empty(t, rec.key(uid))
	assert.Equal(t, 1, rec.clearCount())
}

// Through the worker: a capture deleted mid-upload is not retried (the delete
// won), and leaves nothing behind.
func TestFinishDoesNotRetryACaptureDeletedDuringUpload(t *testing.T) {
	t.Parallel()

	u, spool, bucketDir, rec := raceUploader(t)

	uid := uuid.New()
	path := spoolCapture(t, spool, uid, "pcapng-bytes")

	copies := 0
	u.hook = func(point int) {
		if point == hookCopied {
			copies++

			_ = os.Remove(path)
		}
	}

	u.Finish(t.Context(), uid)
	require.NoError(t, u.Close())

	assert.Equal(t, 1, copies)
	assert.Empty(t, bucketObjects(t, bucketDir))
	assert.Equal(t, 0, rec.count())
}

// Positive control: with no concurrent delete, the object is committed, the
// key recorded and the spool file removed, exactly as before the fix.
func TestUploadWithoutConcurrentDeleteCommitsAndRecords(t *testing.T) {
	t.Parallel()

	u, spool, bucketDir, rec := raceUploader(t)

	uid := uuid.New()
	path := spoolCapture(t, spool, uid, "pcapng-bytes")

	key, err := u.upload(t.Context(), uid)
	require.NoError(t, err)

	assert.Len(t, bucketObjects(t, bucketDir), 1)
	assert.Equal(t, key, rec.key(uid))
	assert.Equal(t, 0, rec.clearCount())
	assert.NoFileExists(t, path)
}

// A final failure to record the key does not leave an object nothing points
// at: the spool copy stays, the object goes.
func TestUploadRemovesTheObjectWhenTheKeyCannotBeRecorded(t *testing.T) {
	t.Parallel()

	u, spool, bucketDir, rec := raceUploader(t)
	rec.fail = assert.AnError

	uid := uuid.New()
	path := spoolCapture(t, spool, uid, "x")

	_, err := u.upload(t.Context(), uid)
	require.ErrorIs(t, err, assert.AnError)

	assert.Empty(t, bucketObjects(t, bucketDir))
	assert.FileExists(t, path)
}

// A failure to clear the key of a capture deleted mid-upload is logged, not
// retried: the spool file is gone, a retry would find nothing to do.
func TestUploadDeletedAfterTheKeyIsRecordedToleratesAClearFailure(t *testing.T) {
	t.Parallel()

	u, spool, bucketDir, rec := raceUploader(t)
	rec.clearFail = assert.AnError

	uid := uuid.New()
	path := spoolCapture(t, spool, uid, "x")

	rec.onSet = func(uuid.UUID) { _ = os.Remove(path) }

	_, err := u.upload(t.Context(), uid)
	require.ErrorIs(t, err, errDeletedDuringUpload)

	assert.Empty(t, bucketObjects(t, bucketDir))
	assert.Equal(t, 1, rec.clearCount())
}

// When the object of a capture deleted mid-upload cannot be removed, the key
// stays (the capture remains addressable and deletable) and nothing retries.
func TestUploadDeletedButObjectUndeletableKeepsTheKey(t *testing.T) { // not parallel: chmods the bucket
	u, spool, bucketDir, rec := raceUploader(t)

	uid := uuid.New()
	path := spoolCapture(t, spool, uid, "x")

	when := time.Date(2024, 3, 9, 4, 5, 6, 0, time.UTC)
	require.NoError(t, os.Chtimes(path, when, when))

	objectDir := filepath.Dir(filepath.Join(bucketDir, filepath.FromSlash(u.Key(uid, when))))

	rec.onSet = func(uuid.UUID) {
		_ = os.Remove(path)
		require.NoError(t, os.Chmod(objectDir, 0o500)) //nolint:gosec // test: make the object undeletable
	}

	t.Cleanup(func() { _ = os.Chmod(objectDir, 0o700) }) //nolint:gosec // test cleanup

	_, err := u.upload(t.Context(), uid)
	require.ErrorIs(t, err, errDeletedDuringUpload)

	assert.Len(t, bucketObjects(t, bucketDir), 1)
	assert.Equal(t, u.Key(uid, when), rec.key(uid))
	assert.Equal(t, 0, rec.clearCount())
}

// A final failure to record the key whose object then cannot be removed
// either is still reported as the recording failure.
func TestUploadKeyFailureWithAnUndeletableObject(t *testing.T) { // not parallel: chmods the bucket
	u, spool, bucketDir, rec := raceUploader(t)
	rec.fail = assert.AnError

	uid := uuid.New()
	path := spoolCapture(t, spool, uid, "x")

	when := time.Date(2024, 3, 9, 4, 5, 6, 0, time.UTC)
	require.NoError(t, os.Chtimes(path, when, when))

	objectDir := filepath.Dir(filepath.Join(bucketDir, filepath.FromSlash(u.Key(uid, when))))

	rec.onSet = func(uuid.UUID) {
		require.NoError(t, os.Chmod(objectDir, 0o500)) //nolint:gosec // test: make the object undeletable
	}

	t.Cleanup(func() { _ = os.Chmod(objectDir, 0o700) }) //nolint:gosec // test cleanup

	_, err := u.upload(t.Context(), uid)
	require.ErrorIs(t, err, assert.AnError)
	assert.FileExists(t, path)
}

// errReader fails every read, standing in for a spool file that breaks
// mid-copy.
type errReader struct{}

func (errReader) Read([]byte) (int, error) { return 0, assert.AnError }

// writeObject never commits a partial object, and reports each way the write
// can fail.
func TestWriteObjectFailures(t *testing.T) {
	t.Parallel()

	u, spool, bucketDir, _ := raceUploader(t)
	path := spoolCapture(t, spool, uuid.New(), "x")

	// The copy fails: nothing is committed.
	err := u.writeObject(t.Context(), path, "2024/01/01/i/a"+FileExt, errReader{})
	require.ErrorIs(t, err, assert.AnError)
	assert.Empty(t, bucketObjects(t, bucketDir))

	// An invalid key is refused before anything is written.
	err = u.writeObject(t.Context(), path, "\xff", strings.NewReader("x"))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "open capture object")

	// The context ends before the commit: finalizing fails.
	ctx, cancel := context.WithCancel(t.Context())
	u.hook = func(int) { cancel() }

	err = u.writeObject(ctx, path, "2024/01/01/i/b"+FileExt, strings.NewReader("x"))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "finalize capture")
	assert.Empty(t, bucketObjects(t, bucketDir))
}
