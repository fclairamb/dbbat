---
model: opus
effort: low
pr: batch
automerge: false
---

# Oracle: a statement allowed on the unnameable-frame path never starts the statement-timeout clock

## Problem

Found by the security scan of 2026-12-07 (finding L2). Severity: Low. Any authenticated proxy user with an Oracle grant whose resolved statement timeout is non-zero can trigger it. The client has to send a frame shape dbbat cannot name, for instance a `11 69` piggyback whose close list does not walk, which takes a modified client.

On Oracle the per-statement time limit has no server-side half: dbbat's watchdog is the whole enforcement (`CLAUDE.md`, "Per-statement time limits", Oracle row). The watchdog trips on `StatementClock`, which every statement path arms when the statement is about to go upstream, by calling `refreshStatementClock()` (`internal/proxy/oracle/intercept.go:1697-1705`) after setting `tracker.pendingQuery` (`intercept.go:428`, `:634`, `:964`, `:1072`, `:1427`).

`gateUnnameableStatement` (`internal/proxy/oracle/session.go:2712-2778`) is the path for statements found in a frame whose call dbbat cannot name (`gateUnnameableFrame`, `session.go:2687`). It validates, holds and records the statement, and sets `tracker.pendingQuery` (`session.go:2759`), but never calls `refreshStatementClock()`. Worse, the `flushPendingQuery()` it runs just before (inside the first `book`) completes the previous statement, and completing one re-computes the clock from an empty tracker, i.e. **stops** it. So the statement runs with the clock stopped, and `LimitGuard`'s overrun check never fires for it. That's the one gated path where Oracle's only time limit silently does not apply.

## Proposal

1. In `gateUnnameableStatement`, call `s.refreshStatementClock()` inside the `book` that sets `tracker.pendingQuery` (`session.go:2758-2770`), after the approval hold has resolved (as the comment at `intercept.go:425-427` explains for the other paths, `startTime` is stamped after the hold, so hold time is not charged).
2. Grep the package for any other assignment to `tracker.pendingQuery` that is not followed by `refreshStatementClock()` and fix it the same way.

## Tests

- `internal/proxy/oracle/oci_bundled_piggyback_test.go` (next to `TestUnnameableExecFrameIsGatedOnItsOwnPayload`, line 427) or a new test: drive `gateUnnameableFrame` with an allowed statement on a session that has a statement limit, and require `s.statementClock.Running()` to be true afterwards. Fails before the fix.
- Same, with a previous statement still pending when the unnameable frame arrives: the clock is re-armed at the new statement's start, not left stopped by the flush.
- Positive control: the named paths (`handleJDBCExec`, `handlePiggybackExec`, `handleOALL8`) still arm the clock, and a refused unnameable statement leaves it stopped.
