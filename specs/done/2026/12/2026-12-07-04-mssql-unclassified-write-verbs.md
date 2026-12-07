---
model: opus
effort: medium
pr: batch
automerge: false
---

# SQL Server: `DENY`, `RESTORE`, `BACKUP`, `UPDATETEXT`/`WRITETEXT` and `ENABLE`/`DISABLE TRIGGER` pass `read_only` and `block_ddl`

## Problem

Found by the security scan of 2026-12-07 (finding M4). Severity: Medium. Any authenticated proxy user with a SQL Server grant can trigger it. What actually runs is bounded by the shared upstream login's privileges, which for a deployment that also issues full-write grants is typically `db_owner` on the database.

SQL Server has no session read-only mode dbbat could pin, so `read_only` and `block_ddl` are text-only there: `ValidateMSSQLBatch` scans the whole batch for reserved keywords (`internal/proxy/shared/mssql_batch.go:43-57`) from two lists, `mssqlBatchWriteKeywords` (`mssql_batch.go:8-11`) and `mssqlBatchDDLKeywords` (`mssql_batch.go:17`). Several T-SQL statements that write, or that change the database or its permissions, are in neither. A scratch test on `ValidateMSSQLBatch` under a `read_only` + `block_ddl` grant refuses `DELETE` and `GRANT` but returns nil for:

- `DENY SELECT ON t TO public`: a permission write, the sibling of `GRANT`/`REVOKE`, which `read_only` refuses. A read-only session can lock other principals out of objects.
- `RESTORE DATABASE … FROM … WITH REPLACE`: replaces the database, under both controls.
- `BACKUP DATABASE … TO DISK = '…'` / `TO URL = '…'`: copies the whole database to a location the server writes to. The data never crosses dbbat, so `max_bytes_transferred` does not count it and nothing is captured. It also reaches other databases on the instance by name, with no `USE` for the switch guard to see.
- `UPDATETEXT` / `WRITETEXT`: deprecated but still supported in-place writes to `text`/`ntext`/`image` columns.
- `DISABLE TRIGGER … ON …` / `ENABLE TRIGGER …`: a schema change, which can switch off an audit trigger.

`DENY`, `RESTORE`, `BACKUP`, `UPDATETEXT`, `WRITETEXT` and `TRIGGER` are all reserved words in T-SQL, so they satisfy the batch scanner's precondition that a matched keyword cannot be a bare identifier (`mssql_batch.go:22-30`). `ENABLE` and `DISABLE` are not reserved, so those two have to be matched as a pair with the reserved `TRIGGER`.

This is the SQL Server counterpart of the 2026-10-30 finding about missing write verbs (`SELECT … INTO`, `BULK INSERT`), which added `select_into.go` but did not review the rest of the T-SQL statement list.

## Proposal

1. `mssqlBatchWriteKeywords` (`mssql_batch.go:8-11`): add `DENY`, `RESTORE`, `BACKUP`, `UPDATETEXT`, `WRITETEXT`.
2. `mssqlBatchDDLKeywords` (`mssql_batch.go:17`): add `RESTORE`.
3. `ENABLE`/`DISABLE TRIGGER` under `block_ddl` (and `read_only`): match the two-word sequence with the same lexer `mssqlBatchHasKeyword` uses, so comments, literals and bracketed identifiers are stepped over. Add a helper next to `mssqlBatchHasKeyword` rather than a raw regexp.
4. Dynamic SQL is already re-validated through the same `checkStatement` (`ValidateDynamicSQL(inner, readable, s.grant, s.checkStatement)`, `internal/proxy/mssql/intercept.go:436`; `checkStatement` calls `ValidateMSSQLBatch` at `:477`), so `EXEC('BACKUP …')` and `sp_executesql N'DENY …'` are covered once the lists are. Check it with a test.
5. Update the SQL Server section of `docs/mssql.md` that lists what `read_only` / `block_ddl` refuse.

## Tests

- `internal/proxy/shared/mssql_batch_test.go`: table test under `read_only`, `block_ddl` and both, covering each statement above as the first statement, as the second statement of a batch, and wrapped in `EXEC('…')` and `sp_executesql N'…'`. Each must be refused. Fails before the fix (all nil).
- Positive control, same file: under the same grants, `SELECT [deny], [backup] FROM t`, `SELECT 'RESTORE DATABASE x' AS note`, `SELECT 1 -- BACKUP DATABASE x`, and a column named `disable` (unreserved, unbracketed) next to a column named `trigger` (bracketed) all stay allowed. A full-write grant still allows every statement in the list.

## Open questions

- Should `BACKUP` and `RESTORE` be refused under **every** grant, like the always-blocked lists Oracle (`oracleBlockedPatterns`, `internal/proxy/shared/validation.go:174`) and MySQL already have? Recommended: yes. `RESTORE … WITH REPLACE` swaps the database a grant is scoped to, and `BACKUP … TO` moves a whole database out of the server past every byte quota and capture. Neither is something a grant through dbbat should offer. If yes, add an `mssqlBlockedPatterns` list applied before the grant controls, and keep the keyword additions above so they also cover the dynamic forms.

## Resolved open questions

- Refuse `BACKUP` and `RESTORE` under every grant (autopilot: recommended answer). Add an `mssqlBlockedPatterns` list applied before the grant controls, like Oracle's `oracleBlockedPatterns`, and keep the keyword additions above so they also cover the dynamic forms.
