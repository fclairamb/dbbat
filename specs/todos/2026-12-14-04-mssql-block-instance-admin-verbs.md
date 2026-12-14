---
model: opus
effort: medium
pr: batch
automerge: false
---

# SQL Server: `SHUTDOWN`, `RECONFIGURE` and administrative `DBCC` pass every grant

## Problem

Found by the security scan of 2026-12-14 (finding L1). Low: any SQL Server grant holder, `read_only` included, when the shared upstream login holds server-level permissions (sysadmin or serveradmin for `SHUTDOWN`/`RECONFIGURE`).

`ValidateMSSQLBatch` (`internal/proxy/shared/mssql_batch.go:59`) refuses `BACKUP`/`RESTORE` under every grant (`mssqlBlockedPatterns`, `:37`) and a fixed set of reserved write/DDL keywords under `read_only`/`block_ddl` (`:13-25`). The instance-level verbs are in neither list, because the scanner only matches reserved words. Verified with `ValidateQuery(…, SyntaxMSSQL, …)` and `ValidateMSSQLBatch` under `read_only` + `block_ddl`: all of these return nil, alone or as a later statement of a batch:

- `SHUTDOWN` and `SHUTDOWN WITH NOWAIT`;
- `RECONFIGURE WITH OVERRIDE`;
- `DBCC SHRINKDATABASE(…)`.

The MySQL proxy refuses the equivalent statements under every grant (`mysqlBlockedPatterns`, `internal/proxy/shared/validation.go:242-249`), and so does Oracle for `ALTER SYSTEM`. This is the SQL Server counterpart of `specs/done/2026/11/2026-10-30-21-mysql-block-global-variable-spellings.md`.

## Proposal

1. Add a statement-start matcher next to `mssqlBlockedPatterns`. `SHUTDOWN`, `RECONFIGURE` and `DBCC` are not reserved, so they must match only where a statement can start: at the start of the batch, after `;`, after `BEGIN`/`END`/`ELSE`, after a closing `)` of an `IF` condition, and after the end of another statement, which T-SQL needs no separator for. Reuse the statement-boundary logic of `mssqlBatchTogglesTrigger`/`mssqlBatchScan`. Refuse with `ErrMSSQLPatternBlocked`.
2. Refuse `SHUTDOWN` and `RECONFIGURE` under every grant. For `DBCC`, refuse under `read_only` and `block_ddl` only: `DBCC SHOW_STATISTICS`, `DBCC USEROPTIONS` and `DBCC SQLPERF` are reads some operators use. See Open questions.
3. Apply it to the dynamic payloads too: `ValidateMSSQLBatch` already runs on `EXEC('…')` and `sp_executesql` payloads.
4. Document the list in `docs/mssql.md` next to "`BACKUP` and `RESTORE` are refused whatever the grant".

## Tests

- `internal/proxy/shared/mssql_batch_test.go`: `SHUTDOWN`, `SHUTDOWN WITH NOWAIT`, `RECONFIGURE`, a batch whose second statement is `SHUTDOWN` with no separator, and an `EXEC('…')` payload carrying one, are refused under a full-write grant. Fails before the fix.
- `DBCC SHRINKDATABASE(x)` is refused under `read_only` and allowed under full write.
- Positive control: `SELECT shutdown, reconfigure FROM t`, `SELECT [shutdown] FROM t`, `SELECT 'SHUTDOWN'` and `DECLARE @shutdown int` stay allowed under every grant.

## Open questions

- Should every `DBCC` subcommand be refused under `read_only`, or only an allowlist of known-read ones kept? Recommended: refuse all `DBCC` under `read_only`/`block_ddl` except `SHOW_STATISTICS`, `USEROPTIONS`, `SQLPERF`, `INPUTBUFFER` and `OPENTRAN`, and allow everything under full write.
