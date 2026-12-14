---
model: opus
effort: medium
pr: batch
automerge: false
---

# Archive deletion trusts the unsealed `archive_key` column

## Problem

Found by the security scan of 2026-12-14 (finding L5). Low: needs write access to dbbat's store (the threat model of the audit chain), plus an archive delete window configured.

The retention sweeper deletes archive objects by the key read straight from `connections.archive_key` (`ListArchivesDueForDeletion`, `internal/store/archive.go:307-354`, then `deleteDue` → `deleteObject(ref.Key)`, `internal/archive/archiver.go:366-420`). `ArchiveStillDue` (`archive.go:362-392`) re-checks only the retention window. The read path, by contrast, insists on the HMAC-sealed `connection.archived` entry and refuses a row that disagrees with it (`sealedConnectionArchive`, `internal/store/archive_seal.go:276-300`).

A store writer can therefore point a closed connection A, past its window, at the key of connection V's archive. The sweeper deletes V's object, the only copy of V's rows once they were archived, and seals the deletion under A. V's seal is untouched, so `dbbat audit verify --rows` still passes. The loss shows up only when someone opens V's rows.

The same raw key also feeds `removeEmptyDirs` (`archiver.go:439-450`) on a `file://` bucket: it joins `path.Dir(key)` to the archive directory with no containment check. gocloud's `fileblob` refuses a `..` key, but this helper then walks outside the archive root and removes any empty directory it reaches. `archive.ValidKey` (`internal/archive/schema.go:71`) exists but nothing enforces it at runtime.

## Proposal

1. In `deleteDue`, resolve each reference through the seal before deleting. Load the connection's authentic `connection.archived` entry (the `sealedConnectionArchive` path) and delete the sealed key, not the column. If there is no seal or it disagrees, skip the deletion, log it, and leave it to `audit verify --rows` to report.
2. Refuse any key that fails `archive.ValidKey` before a bucket call, in both the delete and read paths.
3. In `removeEmptyDirs`, compute the cleaned absolute path and stop unless it stays inside the archive directory (`filepath.Rel` with no leading `..`).

## Tests

- `internal/archive/archiver_test.go`: with two archived connections, rewriting A's `archive_key` to V's key and running a delete pass leaves V's object in place and reports A's row as a seal mismatch. Fails before the fix.
- Same file: a key with a `..` segment is refused before any bucket call, and no directory outside the archive root is removed.
- Positive control: a due archive whose row matches its seal is deleted and sealed as `connection.archive_deleted`, and its empty date and server directories are removed, as today.
