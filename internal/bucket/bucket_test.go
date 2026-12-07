package bucket

import (
	"bytes"
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	// The in-memory driver, for the non-file control case only.
	_ "gocloud.dev/blob/memblob"
)

func TestNormalizeBucketURL(t *testing.T) {
	t.Parallel()

	// The s3 opener reads the bucket from the host and ignores the path, so a
	// documented "s3://bucket/prefix" has to become a prefix query parameter or
	// every capture silently lands at the bucket root.
	got, err := Normalize("s3://my-bucket/captures/dbbat")
	require.NoError(t, err)
	assert.Equal(t, "s3://my-bucket?prefix=captures%2Fdbbat%2F", got)

	// No path: nothing to fold in.
	got, err = Normalize("s3://my-bucket")
	require.NoError(t, err)
	assert.Equal(t, "s3://my-bucket", got)

	// Other query parameters survive.
	got, err = Normalize("s3://my-bucket/captures?region=eu-west-1")
	require.NoError(t, err)
	assert.Contains(t, got, "region=eu-west-1")
	assert.Contains(t, got, "prefix=captures%2F")

	// An explicit prefix wins over the path.
	got, err = Normalize("s3://my-bucket/ignored?prefix=explicit/")
	require.NoError(t, err)
	assert.Contains(t, got, "prefix=explicit%2F")
	assert.NotContains(t, got, "ignored")

	// file:// paths are the location, not a prefix.
	got, err = Normalize("file:///var/lib/dbbat/captures")
	require.NoError(t, err)
	assert.Equal(t, "file:///var/lib/dbbat/captures", got)

	_, err = Normalize("my-bucket/prefix")
	require.Error(t, err)
}

// Every documented scheme opens; the two clouds dbbat does not link a driver
// for are refused with a message that names the S3 route. The list cannot
// drift: docs and code say the same two schemes.
func TestOpenDocumentedSchemes(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()

	for _, raw := range []string{
		"file://" + dir,
		"file://" + dir + "?metadata=skip&no_tmp_dir=true",
		"s3://bucket/prefix?endpoint=http://localhost:9000&region=auto&use_path_style=true&" +
			"request_checksum_calculation=when_required&response_checksum_validation=when_required",
	} {
		b, err := Open(context.Background(), raw)
		require.NoError(t, err, raw)
		require.NoError(t, b.Close())
	}
}

func TestRefusedSchemes(t *testing.T) {
	t.Parallel()

	for _, raw := range []string{"gs://bucket/prefix", "azblob://container/prefix", "ftp://x/y"} {
		_, err := Open(context.Background(), raw)
		require.ErrorIs(t, err, ErrUnsupportedScheme, raw)
		assert.NotContains(t, err.Error(), "no driver registered")
	}

	_, err := Open(context.Background(), "gs://bucket")
	assert.Contains(t, err.Error(), "S3")
}

func writeObject(t *testing.T, raw, key string) {
	t.Helper()

	b, err := Open(context.Background(), raw)
	require.NoError(t, err)

	t.Cleanup(func() { _ = b.Close() })

	w, err := b.NewWriter(context.Background(), key, PrivateWriterOptions("text/plain"))
	require.NoError(t, err)
	_, err = w.Write([]byte("secret"))
	require.NoError(t, err)
	require.NoError(t, w.Close())
}

// Objects and the directories dbbat creates in a file:// bucket are private.
func TestFileBucketIsPrivate(t *testing.T) { //nolint:paralleltest // sets the umask
	old := syscall.Umask(0o022)
	t.Cleanup(func() { syscall.Umask(old) })

	dir := t.TempDir()
	writeObject(t, "file://"+dir, "a/b/object.txt")

	info, err := os.Stat(filepath.Join(dir, "a", "b", "object.txt"))
	require.NoError(t, err)
	assert.Equal(t, FilePerm, info.Mode().Perm())

	for _, d := range []string{"a", "a/b"} {
		info, err := os.Stat(filepath.Join(dir, d))
		require.NoError(t, err)
		assert.Equal(t, DirPerm, info.Mode().Perm(), d)
	}

	// An operator-supplied dir_file_mode is respected.
	dir = t.TempDir()
	writeObject(t, "file://"+dir+"?dir_file_mode=0750", "a/object.txt")

	info, err = os.Stat(filepath.Join(dir, "a"))
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o750), info.Mode().Perm())
}

// Non-file buckets expose no *os.File: the writer options are a no-op there.
func TestPrivateWriterOptionsOnMemBucket(t *testing.T) {
	t.Parallel()

	writeObject(t, "mem://", "a/object.txt")
}

func TestWithPrivateFileOptions(t *testing.T) {
	t.Parallel()

	assert.Equal(t, "file:///d?no_tmp_dir=true&dir_file_mode=0700", withPrivateFileOptions("file:///d"))
	assert.Equal(t, "file:///d?metadata=skip&no_tmp_dir=true&dir_file_mode=0700",
		withPrivateFileOptions("file:///d?metadata=skip"))
	assert.Equal(t, "file:///d?no_tmp_dir=false&dir_file_mode=0750",
		withPrivateFileOptions("file:///d?no_tmp_dir=false&dir_file_mode=0750"))
	assert.Equal(t, "s3://b?prefix=p%2F", withPrivateFileOptions("s3://b?prefix=p%2F"))
	assert.Equal(t, "mem://", withPrivateFileOptions("mem://"))
}

func TestWarnIfPermissive(t *testing.T) {
	t.Parallel()

	var buf bytes.Buffer

	logger := slog.New(slog.NewTextHandler(&buf, nil))

	dir := t.TempDir()
	require.NoError(t, os.Chmod(dir, 0o755))
	WarnIfPermissive(t.Context(), "file://"+dir, "capture bucket", logger)
	assert.Contains(t, buf.String(), "capture bucket directory is group- or world-accessible")
	assert.Contains(t, buf.String(), "mode=0755")

	buf.Reset()
	require.NoError(t, os.Chmod(dir, 0o700))
	WarnIfPermissive(t.Context(), "file://"+dir, "capture bucket", logger)
	WarnIfPermissive(t.Context(), "file://"+dir+"/missing", "capture bucket", logger)
	WarnIfPermissive(t.Context(), "s3://bucket", "capture bucket", logger)
	WarnIfPermissive(t.Context(), "://bad", "capture bucket", logger)
	assert.Empty(t, buf.String())

	// A nil logger falls back to the default one.
	require.NoError(t, os.Chmod(dir, 0o755))
	WarnIfPermissive(t.Context(), "file://"+dir, "capture bucket", nil)
}

// A chmod failure aborts the write instead of leaving a readable object.
func TestPrivateWriterOptionsChmodFailure(t *testing.T) {
	t.Parallel()

	f, err := os.Create(filepath.Join(t.TempDir(), "x"))
	require.NoError(t, err)
	require.NoError(t, f.Close())

	err = PrivateWriterOptions("text/plain").BeforeWrite(func(i any) bool {
		p, ok := i.(**os.File)
		if ok {
			*p = f
		}

		return ok
	})
	require.ErrorContains(t, err, "restrict bucket object mode")
}
