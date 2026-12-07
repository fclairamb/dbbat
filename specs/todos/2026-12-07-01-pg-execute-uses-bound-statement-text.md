---
model: opus
effort: medium
pr: batch
automerge: false
---

# PostgreSQL: Execute is held and logged against whatever the statement name means now, not what the portal was bound to

## Problem

Found by the security scan of 2026-12-07 (finding M1). Severity: Medium. Any authenticated proxy user with a PostgreSQL grant can trigger it, whatever the grant's controls.

In the extended protocol the server binds a portal to a statement's plan **at `Bind`**, and the portal keeps that plan and its own copy of the query text until it is closed or the transaction ends. Redefining or closing the statement afterwards does not touch the portal. Measured against PostgreSQL 18 with a raw `pgproto3` client: both sequences below execute the original statement.

- `Parse("", X)`, `Bind("" → p1)`, `Parse("", Y)`, `Execute(p1)`: the server runs **X**.
- `Parse("s1", X)`, `Bind("s1" → p1)`, `Close('S', "s1")`, `Execute(p1)`: the server runs **X**.

dbbat resolves the text at `Execute` instead, by name: `portalState` only stores `stmtName` (`internal/proxy/postgresql/intercept.go:453`, type at `session.go:91`), and `handleExecute` reads `preparedStatements[portal.stmtName]` when the Execute arrives (`intercept.go:473`). `handleParse` replaces the map entry (`intercept.go:334`) and `handleClose` deletes it (`intercept.go:566`). So in the first sequence dbbat sees Y, and in the second it sees the empty string, then:

- the approval hold is evaluated on that text (`holdIfNeeded(sqlText, …)`, `intercept.go:516`), so a statement an approval pattern matches runs with no hold;
- the pending query, and so the `queries` row and the per-connection audit chain, records Y or `""` while X ran;
- the `read_only` transaction-end tracking (`IsPostgresTxEnd(sqlText)`, `intercept.go:493-500`) reads the wrong text as well.

`read_only`, `block_ddl` and `block_copy` are **not** bypassed: X was validated at its own `Parse` (`handleParse` → `validateStatement`, `intercept.go:322`), and `read_only` also has the server-side pin. What breaks is the four-eyes approval control and the integrity of the query log: a session can run a matched statement unheld and leave a row that names a harmless one.

## Proposal

1. Snapshot the statement at `Bind`: store the resolved SQL text (and whatever else `handleExecute` reads from the statement, today `sql`) on `portalState` in `handleBind` (`intercept.go:400-458`). A Bind naming an unknown statement stores an empty text and a flag saying so.
2. In `handleExecute` (`intercept.go:461-559`), use the portal's snapshot for the quota refusal text, the tx-end tracking, `holdIfNeeded` and the pending query. Stop reading `preparedStatements` there.
3. Fail closed on an Execute whose portal was bound from an unknown statement when the grant has statement controls or approval patterns: refuse it with a clear error (the client can re-Parse) rather than forwarding a statement dbbat cannot name. Under a grant with neither, keep forwarding it, but record it as unknown rather than as `""`.
4. Column metadata seeded from `stmtColumns[portal.stmtName]` (`intercept.go:539-543`) has the same name-based lookup. Snapshot it at Bind too, or drop the stmtColumns fallback when the statement was redefined since the Bind.

## Tests

- `internal/proxy/postgresql/intercept_test.go` (or a new `portal_snapshot_test.go`), driving `handleParse`/`handleBind`/`handleClose`/`handleExecute` on a test session whose grant has an approval pattern matching `DELETE`:
  - Re-parse of the unnamed statement between Bind and Execute: the pending query's `sql` is the bound `DELETE …`, and the hold path is entered. Fails before the fix (records `SELECT 1`, no hold).
  - Close of the named statement between Bind and Execute: same expectation. Fails before the fix (records `""`).
  - Execute of a portal bound from a statement name that never existed, under a `read_only` grant: refused, with a `queries` row naming the reason.
- Positive control: ordinary Parse/Bind/Execute, and Parse/Bind/Execute/Bind/Execute re-using the same statement and portal, still record the right text and still hold when the pattern matches.
- Optional: extend `readonly_pipeline_integration_test.go` (or a new `//go:build integration` test) to run the two sequences against a real PostgreSQL through the proxy and assert the recorded `sql_text`.
