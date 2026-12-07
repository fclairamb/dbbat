// Package bucket opens the object storage dbbat talks to.
//
// There are exactly two drivers: s3:// (AWS S3 and anything that speaks its
// API: MinIO, Ceph, R2, Scaleway, Google Cloud Storage through its XML API)
// and file:// (a directory). No Google or Azure SDK is linked into the binary.
package bucket

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"strings"

	"gocloud.dev/blob"

	// The only two drivers dbbat ships.
	_ "gocloud.dev/blob/fileblob"
	_ "gocloud.dev/blob/s3blob"
)

// Errors returned by Normalize and Open.
var (
	// ErrNoScheme is returned for a URL with no scheme.
	ErrNoScheme = errors.New("bucket URL has no scheme (expected e.g. s3://bucket/prefix)")

	// ErrUnsupportedScheme is returned for a scheme dbbat has no driver for.
	ErrUnsupportedScheme = errors.New("bucket URL scheme is not supported")
)

// Normalize validates the scheme of a bucket URL and turns the documented
// "s3://bucket/prefix" form into what gocloud.dev understands.
//
// The s3 opener reads the bucket from the URL host and ignores the path, so
// the path is folded into the "prefix" query parameter. file:// and mem://
// URLs are passed through untouched (their path is the location).
func Normalize(raw string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return "", fmt.Errorf("parse bucket URL %q: %w", raw, err)
	}

	switch u.Scheme {
	case "":
		return "", fmt.Errorf("%q: %w", raw, ErrNoScheme)
	case "file", "mem":
		return raw, nil
	case "s3":
	case "gs", "azblob":
		return "", fmt.Errorf("%q: %w: dbbat has no %s:// driver. Reach the store "+
			"through its S3 API instead (s3://bucket/prefix?endpoint=...), see "+
			"the \"Other clouds\" section of the session dumps documentation",
			raw, ErrUnsupportedScheme, u.Scheme)
	default:
		return "", fmt.Errorf("%q: %w (use s3:// or file://)", raw, ErrUnsupportedScheme)
	}

	prefix := strings.Trim(u.Path, "/")
	if prefix == "" {
		return raw, nil
	}

	q := u.Query()
	// An explicit ?prefix= wins: it is the driver-native spelling.
	if q.Get("prefix") == "" {
		q.Set("prefix", prefix+"/")
	}

	u.Path = ""
	u.RawQuery = q.Encode()

	return u.String(), nil
}

// Open opens the bucket behind a dbbat bucket URL.
func Open(ctx context.Context, raw string) (*blob.Bucket, error) {
	normalized, err := Normalize(raw)
	if err != nil {
		return nil, err
	}

	b, err := blob.OpenBucket(ctx, withPrivateFileOptions(normalized))
	if err != nil {
		return nil, fmt.Errorf("open bucket: %w", err)
	}

	return b, nil
}

// Modes of what dbbat writes into a file:// bucket. Captures and archives hold
// plaintext statements, bind parameters and result rows, so they get the same
// modes as the local spool (see dump.DirPerm).
const (
	// FilePerm is the mode of every object written to a file:// bucket.
	FilePerm os.FileMode = 0o600

	// DirPerm is the mode of the directories dbbat creates in a file:// bucket.
	DirPerm os.FileMode = 0o700
)

// withPrivateFileOptions makes a file:// bucket private, unless the operator set
// the parameters explicitly:
//   - no_tmp_dir=true: objects are staged as <name>.<hex>.tmp in their final
//     directory instead of the shared os.TempDir(), where a capture would sit
//     under a listable name for the length of the upload;
//   - dir_file_mode=0700: the directories fileblob creates (0777 otherwise).
//
// The object files themselves are chmodded by PrivateWriterOptions: fileblob
// has no per-file mode option.
func withPrivateFileOptions(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "file" {
		return raw
	}

	q := u.Query()

	sep := "?"
	if strings.Contains(raw, "?") {
		sep = "&"
	}

	if !q.Has("no_tmp_dir") {
		raw += sep + "no_tmp_dir=true"
		sep = "&"
	}

	if !q.Has("dir_file_mode") {
		raw += sep + fmt.Sprintf("dir_file_mode=0%o", DirPerm)
	}

	return raw
}

// PrivateWriterOptions returns the writer options every object dbbat writes
// goes through: on a file:// bucket the staging file is chmodded to FilePerm
// before the first byte is written (the rename keeps the mode). Other drivers
// do not expose an *os.File and are left alone.
func PrivateWriterOptions(contentType string) *blob.WriterOptions {
	return &blob.WriterOptions{
		ContentType: contentType,
		BeforeWrite: func(asFunc func(any) bool) error {
			var f *os.File
			if !asFunc(&f) {
				return nil
			}

			if err := f.Chmod(FilePerm); err != nil {
				return fmt.Errorf("restrict bucket object mode: %w", err)
			}

			return nil
		},
	}
}

// WarnIfPermissive logs a WARN when the base directory of a file:// bucket is
// group- or world-accessible. dbbat creates the directories it needs 0700, but
// an existing base directory keeps the mode the operator gave it. what names
// the bucket in the message ("capture bucket", "archive bucket").
func WarnIfPermissive(ctx context.Context, raw, what string, logger *slog.Logger) {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "file" {
		return
	}

	info, err := os.Stat(u.Path)
	if err != nil {
		return
	}

	if info.Mode().Perm()&0o077 == 0 {
		return
	}

	if logger == nil {
		logger = slog.Default()
	}

	logger.WarnContext(ctx, what+" directory is group- or world-accessible: other local users may read the captured data; restrict it to 0700",
		slog.String("dir", u.Path), slog.String("mode", fmt.Sprintf("%#o", info.Mode().Perm())))
}
