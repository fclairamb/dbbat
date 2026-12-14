---
model: opus
effort: medium
pr: batch
automerge: false
---

# MongoDB approval holds match an 8 KB rendering of the command, without its document sequences

## Problem

Found by the security scan of 2026-12-14 (finding M2). Medium: any MongoDB grant holder whose grant definition carries approval patterns (with `DBB_APPROVAL_ENABLED` on) can run a command the operator asked a human to approve, with no hold.

`handleClientOpMsg` builds the gate's text with `buildSQLText(cmd, body)` (`internal/proxy/mongodb/intercept.go:140`) and passes it to `holdIfNeeded` (`:144`, then `s.approvalGate.Match(sqlText)` at `:403`). Two gaps:

- `buildSQLText` cuts the rendering at `maxSQLTextLen` = 8 KB (`internal/proxy/mongodb/result.go:19, 398-411`). A command whose ExtJSON passes 8 KB before the field a pattern targets (a padding field placed first, then the pipeline stage or collection name) is matched on a rendering that does not contain it. The whole command is forwarded and runs.
- It renders only the kind-0 body. The kind-1 document sequences (`documents`, `updates`, `deletes`), parsed in `internal/proxy/mongodb/wire.go:385-437`, are never part of the matched text at any size. That half was first noted on 2026-11-02 (M3) and never specced; it is folded in here because the same change closes it.

SQL Server had the same 8 KB bug and fixed it by matching the untruncated statement and truncating only for storage (`specs/done/2026/11/2026-10-30-07-mssql-approval-match-untruncated.md`, `internal/proxy/mssql/intercept.go:51-55, 149-151`). PostgreSQL and MySQL match the full text. `read_only` and the other static checks are not affected: they run on the full BSON body.

## Proposal

1. Split rendering from storage in `internal/proxy/mongodb/result.go`: a `renderCommand(cmd, body, sequences)` that returns the full ExtJSON of the body plus each document sequence (as `"<identifier>": [<docs>]`, the way the server merges them into the command), and keep `buildSQLText` as `TruncateOnRune(renderCommand(...), maxSQLTextLen)` for the `queries` row and the hold record.
2. In `handleClientOpMsg`, match the gate on the full rendering. Record the truncated one (`pendingQuery.sqlText`, `HoldRequest.SQL`) as today. Credential commands stay `"<name> (redacted)"` for both.
3. Bound the work: a match runs at most once per command over at most the OP_MSG size the listener already accepts (48 MB), and only when the gate is active (`s.approvalGate.Active()`), so a deployment without approval patterns never renders more than 8 KB.

## Tests

- `internal/proxy/mongodb/intercept_test.go` (next to the existing approval-gate tests): with a pattern on a collection name, a command whose matching field sits after more than 8 KB of padding is held. Fails before the fix.
- Same file: an `insert` whose matching value is only in the `documents` kind-1 sequence is held. Fails before the fix.
- Positive control: a short matching command is held, and a long non-matching one is not. The `queries` row still carries at most 8 KB of valid UTF-8 (reuse the rune-boundary assertions of `2026-10-30-11`).
- A credential command is still recorded as `(redacted)` and never matched on its payload.
