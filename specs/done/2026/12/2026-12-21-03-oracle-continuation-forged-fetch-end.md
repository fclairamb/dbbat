---
model: opus
effort: high
pr: batch
automerge: false
---

# Oracle: row bytes can still prove an end of fetch through the continuation fallback scan

## Problem

Found by the security scan of 2026-12-21 (finding M3). Medium: an Oracle grant holder (`read_only` is enough) who picks the session's SDU and the values a query returns. Finding M3b below needs a raw TNS client.

The 2026-12-14 M3 fix (`specs/done/2026/12/2026-12-14-03-oracle-no-data-marker-from-row-content.md`) ends a fetch only on an ORA-01403 status that closes the payload and sits behind a row stream that stopped cleanly on the protocol's own boundary (`readFetchEnd`, `internal/proxy/oracle/ttc_oer.go:837-872`; the proof is at `:864`). `docs/oracle.md:1899-1903` adds that a continuation which opens inside a long value "proves nothing".

The code doesn't hold to that for every continuation:

- **M3a (Medium).** `parseContinuationRowsTo` (`internal/proxy/oracle/ttc_decode.go:2805-2869`) tries the two walked header readers. When neither applies, it falls back to taking the first `0x07` in bytes 1–24 as the start of row data (`:2840-2849`), reads the byte two before it as the column bitmask, and walks a row stream from there. When a packet opens in the middle of a long value (a small SDU cutting a 4000-byte `VARCHAR2`, as the docs describe), those bytes are the value's. A grantee can choose them, control bytes included, and can make the forged "rows" parse cleanly up to a forged ORA-01403 status whose diagnostic text closes the packet. `readFetchEnd` then returns `fetchEndProven` (`rows.clean` is true). `handleContinuation` (`internal/proxy/oracle/session.go:3836-3869`) completes the call, and every later packet of that response finds no pending query and is ignored.
  - The statement clock stops for the rest of the response. That clock is dbbat's only per-statement time limit on Oracle (no server-side setting, see CLAUDE.md "Per-statement time limits").
  - The rows that follow aren't captured, and `results_truncated` isn't set.
  - Reproduced at parse level by the reviewer, not against a live server.
- **M3b (Low).** `completeHeldFetch` (`internal/proxy/oracle/intercept.go:1189-1196`) runs on every client data packet (`session.go:2518`). It completes a held (unproven) end without checking that the upstream response has actually finished. A raw TNS client that sends any data packet while the response is still streaming turns an unproven end, which row content can produce (a cut row value), into a completed call. That has the same effects as M3a, without needing the SDU alignment. Verified by reading only.

## Proposal

1. A row stream found by the fallback `0x07` scan (`ttc_decode.go:2840-2869`) must never be `clean`. Return it with `clean: false`, so `readFetchEnd` can at most hold, never prove. Captured rows from that scan stay best-effort as today. Only streams located by `fetchRowDataStart` or `compressedContinuationRowStart` may prove an end.
2. `completeHeldFetch`: complete a held end only when the client message is a new call or a marker that can only follow a finished response, not on any data packet. If the protocol gives no such signal, fall back to the existing `maxFetchEndHold` bound instead of completing on the client's message. Decide this against the recorded corpus in `testdata/*.pcapng` (see To verify).
3. `docs/oracle.md` (around `:1890-1910`): state the fallback-scan rule and the client-message rule as implemented.

## Tests

- `internal/proxy/oracle` (`ttc_oer_test.go` or the continuation tests): a continuation payload that opens on value bytes containing `0x07`, a well-formed forged row and a forged ORA-01403 status closing the packet yields `fetchEndUnproven`, never `fetchEndProven`. Fails before the fix.
- Session-level: with a pending fetch and such a continuation, `handleContinuation` leaves the call pending (`pendingQuery` not nil, clock still running), and a following upstream packet is still captured.
- M3b: a client data packet that arrives while an upstream response has not finished does not complete a held end.
- Positive controls: every recorded fetch in `testdata/*.pcapng` still ends where it ends today (the existing corpus tests), and a real end of fetch behind a walked continuation header still completes immediately.

## To verify

- Which client packets a real thin/OCI client can send while a fetch response is still streaming (break/reset markers, OCANCEL), so step 2 doesn't stall legitimate cancels. The corpus under `internal/proxy/oracle/testdata/` is the reference.
