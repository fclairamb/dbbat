---
model: opus
effort: high
pr: batch
automerge: false
---

# MySQL: each upstream result set is buffered whole in memory before the client gets a byte

## Problem

Found by the security scan of 2026-12-07 (finding L6). Severity: Low (availability). Any authenticated proxy user with a MySQL/MariaDB grant can trigger it, `read_only` included. A legitimate large `SELECT` triggers it by accident too.

The MySQL proxy answers `COM_QUERY` with `h.session.upstreamConn.Execute(…)` (`internal/proxy/mysql/intercept.go:106`) and `COM_STMT_EXECUTE` with `stmt.Execute(args...)` (`intercept.go:180`). go-mysql's client `Execute` reads the entire result set into a `Resultset` before returning, and the server side writes the returned `*Result` to the client only after that. So, for every statement:

- the proxy holds the whole result in memory at once. A `SELECT` over a wide table, or one fanned out with `REPEAT()`, can run the process out of memory. Go treats that as fatal, which takes down every listener and live session of all five protocols, and the API with them;
- nothing reaches the client while the result is read, so the per-session byte counters do not move and `LimitGuard`'s `max_bytes_transferred` check (`internal/proxy/shared/limits.go`) cannot trip during the read. It only acts once the result is being written, after the whole of it was pulled from the upstream;
- the per-statement time limit still runs, but a fast upstream fills memory well inside the 250 ms watchdog tick plus the 2 s grace.

`DBB_QUERY_STORAGE_MAX_RESULT_ROWS` / `_BYTES` bound what is *stored* (`internal/proxy/mysql/result.go:40-60`), not what is buffered. `docs/mysql.md` "Known Limitations" does not mention it. The PostgreSQL, SQL Server, Oracle and MongoDB proxies relay responses as they arrive, so this is MySQL-only.

## Proposal

1. Stream text-protocol results: replace `upstreamConn.Execute` for statements that return rows with go-mysql's `ExecuteSelectStreaming` (client side), and return a streaming `*Result` to the server side. go-mysql v1.17.0's server supports it: `mysql.Result.IsStreaming` (`mysql/result.go:177`), and `server/resp.go:153-184, 443, 479` write a `StreamingSelect` result as rows arrive. Rows go to the client as they are read, and row capture (`captureRows`) consumes the same per-row callback up to its storage caps.
2. Do the same for `COM_STMT_EXECUTE` (`intercept.go:180`) if the client `Stmt` offers a streaming execute in v1.17.0. If it does not, cap the buffered size there and fail the statement with a clear error past the cap rather than buffering without bound. See To verify.
3. Make the byte accounting see upstream rows as they are relayed, so `max_bytes_transferred` trips mid-result as it does on the other protocols. Check that the existing quota and timeout tests still pass.
4. Keep behaviour unchanged for statements without a result set (OK packets), multi-result `CALL`s (first result set captured, per the documented limitation), and errors mid-stream (the client gets the upstream's error, and the `queries` row completes with it).
5. Add the change, or the remaining limits if a part stays buffered, to `docs/mysql.md`.

## Tests

- `internal/proxy/mysql` integration test (`//go:build integration`, real MySQL via testcontainers): a `SELECT` returning about 200 MiB (for example `REPEAT('x', 1048576)` over 200 rows) through the proxy. Assert that the first row reaches the client before the upstream has sent the last one, and that the proxy's heap (`runtime.MemStats.HeapInuse` sampled in-process) stays far below the result size. Fails before the fix (heap ≥ result size).
- Same with a grant whose `max_bytes_transferred` is 10 MiB: the session is terminated with `quota_exceeded` after roughly 10 MiB has gone to the client, not after the whole result was buffered.
- Positive control: the existing row-capture tests (`captureRows`, text and binary protocol) still record the same rows and stop at the storage caps; `COM_STMT_EXECUTE` results are unchanged; MariaDB too.

## To verify

- Whether go-mysql v1.17.0's client `*Stmt` has a streaming execute (`ExecuteSelectStreaming` on `Stmt`), and how its server `Handler` expects a streaming result to be returned from `HandleQuery` / `HandleStmtExecute`.
