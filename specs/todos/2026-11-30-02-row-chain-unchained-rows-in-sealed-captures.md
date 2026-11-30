---
model: opus
effort: medium
pr: batch
automerge: false
---

# Row-chain verification counts a NULL-MAC row added to a sealed capture as a pre-migration row

## Problem

Found by the security scan of 2026-11-30 (finding M2). Severity: Medium. It needs write access to the store, which is exactly the adversary the HMAC chains are built against (`docs/audit-chain.md`).

`VerifyRowChain` walks only rows with a MAC (`internal/store/chain_verify.go:1264`, filter `qr.mac IS NOT NULL` at `:1288`). `readRowChainHeads` does the same (`internal/store/queries.go:732`). Every row with `mac IS NULL` is folded into `Unchained` by `countUnchainedRows` (`chain_verify.go:1166-1183`), whose comment says such rows "were written before the row chain migration … and none can be created after the fact". That last claim is false for a store writer.

So an actor with `INSERT` on `query_rows` can add a row with `mac`/`prev_mac` NULL to the capture of any statement, including one whose `row_chain_mac` is sealed, both on the row and in its `query.rows_sealed` audit entry. `dbbat audit verify --rows` still exits 0, the stamp length check still matches (both sides count chained rows only), and the only trace is one more "pre-migration" row in the counter. The API and the UI serve the forged row as part of the statement's captured result (`GetQueryRows`), which is the evidence the row chain exists to protect.

The other two chains already close this: `checkUnchainedAuditRows` (`chain_verify.go:270`) makes a stray unchained `audit_log` row a break, and `checkUnchainedStatements` (`chain_verify.go:563`) does the same for `queries`. The row chain has no equivalent. This is the `query_rows` counterpart of `specs/done/2026/11/2026-10-30-15-audit-verify-unchained-rows.md`, which covered only `audit_log` and `queries`.

## Proposal

1. In the row-chain sweep and in `VerifyRowChain`, a `mac IS NULL` row is a **break** ("captured row outside the chain") when its capture can no longer be pre-migration:
   - the query has a keyed `row_chain_mac` stamp (or a sealed `query.rows_sealed` entry, `internal/store/chain_sealed.go`), or
   - the capture also has chained rows (a capture is written whole by one dbbat version), or
   - the row's query was executed after the row chain went live. Derive that instant from something sealed, e.g. the earliest `query.rows_sealed` entry, never from an unsealed column.
2. Keep `Unchained` for rows that meet none of these, and keep the existing "pre-migration" wording for them only.
3. Fix the comment on `countUnchainedRows`.

## Tests

- `internal/store/chain_verify_test.go` (or the row-chain test file): seal a capture of 3 rows, insert a 4th with NULL MAC, verify → break. Fails today (verify passes, `Unchained` = 1).
- The same insert into a capture with no chained rows, whose statement predates the row chain → still `Unchained`, no break (positive control).
- A capture whose rows are all NULL-MAC but whose query carries a `row_chain_mac` → break.
