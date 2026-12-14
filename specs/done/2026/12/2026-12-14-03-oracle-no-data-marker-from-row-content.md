---
model: opus
effort: high
pr: batch
automerge: false
---

# Oracle: an `ORA-01403` string in a result row ends the call in dbbat

## Problem

Found by the security scan of 2026-12-14 (finding M3). Medium: any Oracle grant holder can end the statement-timeout clock and the row capture of their own query early, by selecting a value that contains the 9-byte text `ORA-01403`.

dbbat decides that a fetch is over by searching the whole packet for that text:

- `decodeQueryResultV2` sets `NoData` when `findBytes(ttcPayload, "ORA-01403")` finds it anywhere in a func-0x10 payload (`internal/proxy/oracle/ttc_decode.go:1841-1844`), and the caller completes the query (`internal/proxy/oracle/intercept.go:1135-1138`);
- `handleContinuation` does the same on every continuation packet (`internal/proxy/oracle/session.go:3820-3823`).

Column values sit in those same payloads, so a selected literal or a stored value carrying the text completes the query as a success while the server is still streaming rows. From then on:

- the per-statement time limit, enforced on Oracle only by dbbat's watchdog, stops (`completeQuery` → `refreshStatementClock` stops the clock when no query is pending, `intercept.go:1697-1705`), and later fetches never re-arm it;
- row capture stops for the rest of the result set, and `results_truncated` is not set, so the captured rows look complete;
- the mid-stream limit check is skipped while no query is pending (`session.go:3029-3031`).

The byte quota, expiry and revocation still apply through the usage registry. Not reproduced against a live server: the analysis is from the code.

## Proposal

1. Take end-of-data from protocol structure, never from a substring: the error/status record the server sends at end of fetch carries the error number. Where `decodeOER`-style parsing already exists for this packet shape (see `oerShape`), complete the query when the decoded record says 1403. Otherwise use the row-stream terminator dbbat already locates (`parseRowStream`).
2. Remove both `findBytes(…, "ORA-01403")` checks. If a structural reading is not possible for some client shape, fail toward *not* completing: the query then completes at the next call boundary, as an unanswered statement does today, and the clock keeps running.
3. Keep the `NoData` field and its consumers. Only how it is set changes.

## Tests

- `internal/proxy/oracle` replay tests: a recorded fetch whose rows contain the text `ORA-01403` (build it with the existing pcapng/hex fixtures' encoders) does not complete the query on that packet. Rows after it are still captured, and the clock is still armed. Fails before the fix.
- Positive control: the existing end-of-fetch fixtures (`testdata/*.pcapng`, the 18c and 23ai hex fixtures) still complete their queries at the same packet as today, with the same row counts.
- A query with no rows (immediate ORA-01403) still completes.

## To verify

- Which packet shapes carry the end-of-fetch error record on each recorded client (thin go-ora / python-oracledb, JDBC thin, OCI 4-byte and 64-bit), and whether `parseRowStream` already reports the terminator for all of them.
