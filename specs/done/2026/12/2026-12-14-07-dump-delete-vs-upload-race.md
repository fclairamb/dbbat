---
model: opus
effort: medium
pr: batch
automerge: false
---

# Deleting a capture while its upload is in flight leaves it in the bucket

## Problem

Found by the security scan of 2026-12-14 (finding L4). Low: needs an admin action (`DELETE /api/v1/connections/{uid}/dump`, for an erasure request or an incident) that lands while the capture is being uploaded. That window is up to minutes with a busy queue (queue 1024, 2 workers, 5-minute timeout, 3 retries, `internal/dump/upload.go:53-59`), on any replica.

The uploader opens the spool file, copies it to the bucket, records the key with `SetConnectionDumpKey`, then removes the spool file (`internal/dump/upload.go:423-471`). The delete handler (`internal/api/observability.go:888-943`) resolves the capture once:

- it sees the spool file and no key yet;
- it removes the file, answers 204 and writes the chained `dump.deleted` entry with `locations: ["local"]`.

The uploader already holds the file open, so it finishes the copy, commits the object and records its key. The capture is then live in the bucket under its deterministic key and downloadable, while the audit trail says it was deleted.

If `SetConnectionDumpKey` fails after the commit, the object stays in the bucket with no row pointing at it, and nothing ever lists the bucket.

## Proposal

1. Make the delete win. Before committing the object (`w.Close()`), and again before `SetConnectionDumpKey`, the uploader checks that the spool file still exists at its path (`os.Stat`, not the open fd). If it is gone, abort the writer (`w.Close` after cancelling its context, so gocloud discards it), or delete the committed object, and log that the capture was deleted during upload.
2. Close the remaining window: after `SetConnectionDumpKey`, if the spool file is gone and the remove did not come from the uploader, delete the object and clear the key (`ClearConnectionDumpKey`). Add a short-lived per-uid tombstone (a `dump_deleted_at` timestamp on the connection row, or the `dump.deleted` audit entry looked up by uid) that the uploader checks before recording the key; that is the cross-replica signal.
3. Make the handler's answer honest. When it removed only the local copy and an upload might be in flight for the uid (no key yet, connection closed within the upload timeout), say so in the audit entry (`upload_may_be_in_flight: true`) so a later object is explainable.

## Tests

- `internal/dump/upload_test.go`: with a bucket fake that blocks inside the copy, removing the spool file before the copy completes leaves no object and no key. Fails before the fix.
- Same file: a removal between commit and `SetConnectionDumpKey` ends with no object and no key.
- Positive control: an upload with no concurrent delete commits the object, records the key and removes the spool file, as today.

## To verify

- Whether a tombstone column needs a migration, or the `dump.deleted` audit entry (chained, keyed by connection uid) can serve as the signal cheaply enough.
