package dump

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// recorder is an in-memory Recorder. It doubles as the assertion surface for
// "the key was stored before the local copy was dropped".
type recorder struct {
	mu        sync.Mutex
	keys      map[uuid.UUID]string
	fail      error
	clearFail error
	clears    int

	// onSet runs after a key is stored (or refused), outside the lock: it is where a test
	// places a delete that lands between recording the key and the uploader
	// removing the spool file.
	onSet func(uid uuid.UUID)
}

func newRecorder() *recorder {
	return &recorder{keys: map[uuid.UUID]string{}}
}

func (r *recorder) SetConnectionDumpKey(_ context.Context, uid uuid.UUID, key string) error {
	r.mu.Lock()

	fail, onSet := r.fail, r.onSet
	if fail == nil {
		r.keys[uid] = key
	}

	r.mu.Unlock()

	if onSet != nil {
		onSet(uid)
	}

	return fail
}

func (r *recorder) ClearConnectionDumpKey(_ context.Context, uid uuid.UUID) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.clears++

	if r.clearFail != nil {
		return r.clearFail
	}

	delete(r.keys, uid)

	return nil
}

func (r *recorder) clearCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()

	return r.clears
}

func (r *recorder) key(uid uuid.UUID) string {
	r.mu.Lock()
	defer r.mu.Unlock()

	return r.keys[uid]
}

func (r *recorder) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()

	return len(r.keys)
}

// newTestUploader builds an uploader writing to a file:// bucket in a temp dir.
// The file driver is a real gocloud blob bucket, so the whole upload path — URL
// opening, object writes, reads, deletes — is exercised without any cloud.
func newTestUploader(t *testing.T) (*Uploader, string, *recorder) {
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
	require.NotNil(t, u)

	t.Cleanup(func() { _ = u.Close() })

	return u, spool, rec
}

// spoolCapture writes a plausible finished capture into the spool.
func spoolCapture(t *testing.T, spool string, uid uuid.UUID, body string) string {
	t.Helper()

	path := filepath.Join(spool, uid.String()+FileExt)
	require.NoError(t, os.WriteFile(path, []byte(body), 0o600))

	return path
}

// waitForKey waits for the asynchronous upload worker to record a key.
func waitForKey(t *testing.T, rec *recorder, uid uuid.UUID) string {
	t.Helper()

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if k := rec.key(uid); k != "" {
			return k
		}

		time.Sleep(5 * time.Millisecond)
	}

	t.Fatalf("no key recorded for %s", uid)

	return ""
}

func TestOpenUploaderDisabledByDefault(t *testing.T) {
	t.Parallel()

	// An empty URL is how "local-only captures" is expressed, and it must stay
	// the default: a nil uploader that every call site can use unconditionally.
	u, err := OpenUploader(t.Context(), UploaderOptions{SpoolDir: t.TempDir()})
	require.NoError(t, err)
	assert.Nil(t, u)

	// Every method is nil-safe, which is what lets the proxies skip branching.
	u.Finish(t.Context(), uuid.New())

	queued, err := u.SweepSpool(t.Context())
	require.NoError(t, err)
	assert.Equal(t, 0, queued)

	_, err = u.Open(t.Context(), "whatever")
	require.ErrorIs(t, err, os.ErrNotExist)

	_, err = u.Stat(t.Context(), "whatever")
	require.ErrorIs(t, err, os.ErrNotExist)

	require.NoError(t, u.Delete(t.Context(), "whatever"))
	require.NoError(t, u.Close())
}

func TestOpenUploaderRequiresSpoolAndRecorder(t *testing.T) {
	t.Parallel()

	_, err := OpenUploader(t.Context(), UploaderOptions{URL: "file://" + t.TempDir()})
	require.Error(t, err)

	_, err = OpenUploader(t.Context(), UploaderOptions{
		URL:      "file://" + t.TempDir(),
		SpoolDir: t.TempDir(),
	})
	require.Error(t, err)
}

func TestKeyLayout(t *testing.T) {
	t.Parallel()

	u, _, _ := newTestUploader(t)

	uid := uuid.MustParse("11111111-2222-3333-4444-555555555555")
	at := time.Date(2026, 8, 5, 13, 0, 0, 0, time.UTC)

	assert.Equal(t,
		"2026/08/05/test-instance/11111111-2222-3333-4444-555555555555.pcapng",
		u.Key(uid, at))

	// An instance id with a slash must not invent key segments.
	assert.Equal(t, "unknown", sanitizeKeySegment(""))
	assert.Equal(t, "a_b", sanitizeKeySegment("a/b"))
}

func TestFinishUploadsRecordsAndClearsSpool(t *testing.T) {
	t.Parallel()

	u, spool, rec := newTestUploader(t)

	uid := uuid.New()
	path := spoolCapture(t, spool, uid, "pcapng-bytes")

	u.Finish(t.Context(), uid)

	key := waitForKey(t, rec, uid)
	assert.Contains(t, key, uid.String()+FileExt)
	assert.Contains(t, key, "test-instance")

	// Read-through: the object serves the exact bytes that were spooled.
	body, err := u.Open(t.Context(), key)
	require.NoError(t, err)

	data, err := io.ReadAll(body)
	require.NoError(t, err)
	require.NoError(t, body.Close())
	assert.Equal(t, "pcapng-bytes", string(data))

	// The local copy is dropped only once the key is stored, so a capture is
	// always addressable in exactly one place.
	assert.NoFileExists(t, path)
}

func TestFinishUsesSpoolModTimeForTheDateSegments(t *testing.T) {
	t.Parallel()

	u, spool, rec := newTestUploader(t)

	uid := uuid.New()
	path := spoolCapture(t, spool, uid, "x")

	// Deriving the date from the file rather than the clock is what makes the
	// key stable across a retry or a later startup sweep.
	when := time.Date(2024, 3, 9, 4, 5, 6, 0, time.UTC)
	require.NoError(t, os.Chtimes(path, when, when))

	u.Finish(t.Context(), uid)

	key := waitForKey(t, rec, uid)
	assert.Equal(t, u.Key(uid, when), key)
	assert.Contains(t, key, "2024/03/09/")
}

func TestFinishOnMissingCaptureIsNotAnError(t *testing.T) {
	t.Parallel()

	u, _, rec := newTestUploader(t)

	u.Finish(t.Context(), uuid.New())

	// Nothing to upload, nothing recorded, and no retry storm.
	time.Sleep(100 * time.Millisecond)
	assert.Equal(t, 0, rec.count())
}

func TestFinishKeepsTheCaptureWhenTheKeyCannotBeRecorded(t *testing.T) {
	t.Parallel()

	spool := t.TempDir()
	bucketDir := t.TempDir()
	rec := newRecorder()
	rec.fail = assert.AnError

	u, err := OpenUploader(t.Context(), UploaderOptions{
		URL:        "file://" + bucketDir,
		SpoolDir:   spool,
		InstanceID: "test-instance",
		Recorder:   rec,
	})
	require.NoError(t, err)

	uid := uuid.New()
	path := spoolCapture(t, spool, uid, "x")

	u.Finish(t.Context(), uid)
	require.NoError(t, u.Close()) // drains, retries, gives up

	// An unrecordable key means nobody could find the object again, so the
	// local copy must survive — it is still servable, and still sweepable.
	assert.FileExists(t, path)
}

func TestSweepSpoolRecoversCapturesLeftByACrash(t *testing.T) {
	t.Parallel()

	u, spool, rec := newTestUploader(t)

	first, second := uuid.New(), uuid.New()
	spoolCapture(t, spool, first, "one")
	spoolCapture(t, spool, second, "two")

	// Files that are not ours are left strictly alone.
	require.NoError(t, os.WriteFile(filepath.Join(spool, "notes.txt"), []byte("x"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(spool, "not-a-uuid"+FileExt), []byte("x"), 0o600))

	queued, err := u.SweepSpool(t.Context())
	require.NoError(t, err)
	assert.Equal(t, 2, queued)

	assert.NotEmpty(t, waitForKey(t, rec, first))
	assert.NotEmpty(t, waitForKey(t, rec, second))

	assert.FileExists(t, filepath.Join(spool, "notes.txt"))
	assert.FileExists(t, filepath.Join(spool, "not-a-uuid"+FileExt))
}

func TestSweepSpoolOnAMissingDirIsNotAnError(t *testing.T) {
	t.Parallel()

	rec := newRecorder()

	u, err := OpenUploader(t.Context(), UploaderOptions{
		URL:      "file://" + t.TempDir(),
		SpoolDir: filepath.Join(t.TempDir(), "does-not-exist"),
		Recorder: rec,
	})
	require.NoError(t, err)

	t.Cleanup(func() { _ = u.Close() })

	queued, err := u.SweepSpool(t.Context())
	require.NoError(t, err)
	assert.Equal(t, 0, queued)
}

func TestDeleteRemovesTheObjectAndToleratesAMissingOne(t *testing.T) {
	t.Parallel()

	u, spool, rec := newTestUploader(t)

	uid := uuid.New()
	spoolCapture(t, spool, uid, "x")
	u.Finish(t.Context(), uid)

	key := waitForKey(t, rec, uid)

	require.NoError(t, u.Delete(t.Context(), key))

	_, err := u.Open(t.Context(), key)
	require.ErrorIs(t, err, os.ErrNotExist)

	// Deleting again is fine: the caller's intent is already satisfied.
	require.NoError(t, u.Delete(t.Context(), key))
	require.NoError(t, u.Delete(t.Context(), ""))
}

func TestStatReturnsTheUploadedObjectSizeAndToleratesAMissingOne(t *testing.T) {
	t.Parallel()

	u, spool, rec := newTestUploader(t)

	uid := uuid.New()
	spoolCapture(t, spool, uid, "twelve-bytes")
	u.Finish(t.Context(), uid)

	key := waitForKey(t, rec, uid)

	size, err := u.Stat(t.Context(), key)
	require.NoError(t, err)
	assert.EqualValues(t, len("twelve-bytes"), size)

	require.NoError(t, u.Delete(t.Context(), key))

	_, err = u.Stat(t.Context(), key)
	require.ErrorIs(t, err, os.ErrNotExist)
}

func TestCloseIsIdempotentAndStopsAcceptingWork(t *testing.T) {
	t.Parallel()

	u, spool, rec := newTestUploader(t)

	require.NoError(t, u.Close())
	require.NoError(t, u.Close())

	uid := uuid.New()
	spoolCapture(t, spool, uid, "x")

	// Must not panic on a closed queue, and must not upload after shutdown.
	u.Finish(t.Context(), uid)
	assert.Equal(t, 0, rec.count())
}

// A file:// capture bucket is private: objects 0600, the directories dbbat
// creates 0700, and nothing is staged in the shared temp dir. TMPDIR points at
// a read-only directory, so an upload that stages there fails outright.
func TestFileBucketCapturesArePrivate(t *testing.T) { // not parallel: sets TMPDIR and the umask
	tmp := t.TempDir()
	require.NoError(t, os.Chmod(tmp, 0o500))
	t.Cleanup(func() { _ = os.Chmod(tmp, 0o700) })
	t.Setenv("TMPDIR", tmp)

	old := syscall.Umask(0o022)
	t.Cleanup(func() { syscall.Umask(old) })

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

	uid := uuid.New()
	spoolCapture(t, spool, uid, "pcapng-bytes")
	u.Finish(t.Context(), uid)
	key := waitForKey(t, rec, uid)

	info, err := os.Stat(filepath.Join(bucketDir, filepath.FromSlash(key)))
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())

	for dir := filepath.Dir(filepath.Join(bucketDir, filepath.FromSlash(key))); dir != bucketDir; dir = filepath.Dir(dir) {
		info, err := os.Stat(dir)
		require.NoError(t, err)
		assert.Equal(t, os.FileMode(0o700), info.Mode().Perm(), dir)
	}

	entries, err := os.ReadDir(tmp)
	require.NoError(t, err)
	assert.Empty(t, entries)
}
