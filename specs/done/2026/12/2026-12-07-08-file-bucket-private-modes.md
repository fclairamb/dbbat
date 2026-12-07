---
model: opus
effort: low
pr: batch
automerge: false
---

# `file://` capture and archive buckets write world-readable files (and stage captures in the shared temp dir)

## Problem

Found by the security scan of 2026-12-07 (finding L4). Severity: Low. A local user on the dbbat host, or anyone who can read the mounted volume, can read the files. This only applies when an operator uses a `file://` destination for `DBB_DUMP_UPLOAD_URL` or `DBB_ARCHIVE_URL`, which the docs offer for a mounted volume. `s3://` is not affected.

The 2026-10-30 scan (L5) made local captures private: the spool files are created `0600` in a `0700` directory (`internal/dump/writer.go:70-73`), because "captures hold plaintext statements, bind parameters and result rows". Files written through gocloud's `fileblob` driver do not inherit that:

- `fileblob` creates object files `0666` and directories `0777` (gocloud.dev v0.50.0 `blob/fileblob/fileblob.go`: `createTemp` opens with `0o666`, `DirFileMode` defaults to `0o777`), so `0644` / `0755` under the usual umask. It has no per-file mode option. It does pass the `*os.File` to `WriterOptions.BeforeWrite`, and accepts a `dir_file_mode` URL parameter.
- The capture uploader opens the bucket from the raw URL (`bucket.Open(ctx, opts.URL)`, `internal/dump/upload.go:132`) and writes with only a content type (`upload.go:442`). Without `no_tmp_dir`, `fileblob` stages each object as a temp file in `os.TempDir()` (shared `/tmp`, mode `0666`) and renames it into place at the end. For the length of the upload, a full plaintext capture sits in the shared temp dir under a listable name.
- The archiver adds `no_tmp_dir=true` (`withFileOptions`, `internal/archive/archiver.go:100-120`, used at `:78`), so it avoids `/tmp`, but its parquet objects (captured result rows) still land `0644` in `0755` directories (`archiver.go:272`).

The uploaded or archived copy is the long-lived one (dbbat never expires it), so it is the one most likely to stay readable.

## Proposal

1. Move `withFileOptions` from `internal/archive/archiver.go` into `internal/bucket` and apply it in `bucket.Open` (`internal/bucket/bucket.go:76-88`) for every `file://` URL: `no_tmp_dir=true` and `dir_file_mode=0700`, unless the operator set them explicitly. Keep `metadata=skip` archive-only if it has to be (check why the archiver needs it).
2. For `file://` buckets, pass a `BeforeWrite` on every `NewWriter` (`internal/dump/upload.go:442`, `internal/archive/archiver.go:272`) that chmods the `*os.File` to `0600` (the `As` target `fileblob` documents). A small helper in `internal/bucket` (`bucket.PrivateWriterOptions(contentType)`) keeps the two call sites from drifting.
3. A `file://` base directory that already exists keeps its mode. Log a startup WARN when it is group- or world-readable, as the spool directory check does, if there is one; see To verify.
4. Document the modes in `docs/dump-format.md` / `docs/archive.md` next to the `file://` route.

## Tests

- `internal/dump`: upload a capture to a `file://` bucket in `t.TempDir()` with umask `022`, then stat the object: mode `0600`, and its parent directories `0700`. Also point `TMPDIR` at a separate temp dir and assert nothing was ever created there (hook `BeforeWrite`, or list the dir after a slow writer). Fails before the fix (`0644`, `0755`, staging file in `TMPDIR`).
- `internal/archive`: same assertion for an archived parquet object.
- Positive control: an `s3://` URL (the `mem://` test bucket) is unaffected, and an operator-supplied `dir_file_mode` in the URL is respected.

## To verify

- Whether dbbat already warns about a permissive spool directory at startup (`internal/dump/writer.go`, the `DirPerm` users). Reuse that wording for the bucket base directory.
- Why the archiver sets `metadata=skip`, and whether the capture bucket wants the same.
