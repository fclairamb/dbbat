---
model: opus
effort: medium
pr: batch
automerge: false
---

# SHUTDOWN and RECONFIGURE written into a stored program body escape the always-blocked lists

## Problem

Found by the security scan of 2026-12-21 (finding L4). Low: a holder of a full-write grant (no `block_ddl`) whose upstream login may create procedures or triggers and holds the instance-level permission (`SHUTDOWN`, `ALTER SETTINGS`).

The 2026-12-14 L1 fix (`specs/done/2026/12/2026-12-14-04-mssql-block-instance-admin-verbs.md`) refuses SQL Server `SHUTDOWN` and `RECONFIGURE` under every grant (`internal/proxy/shared/mssql_batch.go`). The MySQL list does the same for `SHUTDOWN`/`RESTART` (`mysqlBlockedPatterns`, `internal/proxy/shared/validation.go:248`). Both rules match only at a statement start, and the body of a stored program isn't one:

- **SQL Server**: `CREATE PROCEDURE p AS SHUTDOWN`, `CREATE PROCEDURE p AS RECONFIGURE` and `CREATE TRIGGER tr ON DATABASE FOR CREATE_TABLE AS SHUTDOWN` pass `ValidateMSSQLBatch` under a full-write grant, as does the same text inside `EXEC('…')`. A later `EXEC p` (or the DDL event) runs the verb. The cause is that `AS` is in `mssqlOperandKeywords` (`mssql_batch.go:62`), which makes `mssqlAtStatementStart` (`:236`) read the next word as an alias. `BACKUP` in the same position *is* refused, so the two always-blocked rules disagree.
- **MySQL**: `CREATE PROCEDURE p() SHUTDOWN` passes `ValidateMySQLQuery` under a full-write grant (`(?:^|;)` anchor), and `CALL p()` runs it.

All of these were *reproduced* on the validators. Under `block_ddl` the `CREATE` itself is refused, and `read_only` refuses `CALL`/`EXEC p` as code dbbat cannot see, so only full-write grants are affected.

Side note, informational: `DBCC SQLPERF('sys.dm_os_wait_stats', CLEAR)` is on the `read_only` DBCC allowlist and resets instance-wide statistics (it needs `ALTER SERVER STATE`). Consider dropping `CLEAR` from what the allowlist accepts.

## Proposal

1. SQL Server: treat `SHUTDOWN` and `RECONFIGURE` as statement starts after `AS` when the `AS` closes the header of a `CREATE|ALTER [OR ALTER] PROCEDURE|PROC|TRIGGER|FUNCTION`, or simply never as an alias. They are reserved words, so `SELECT 1 AS SHUTDOWN` is not valid T-SQL and nothing legitimate is lost. Align with how `BACKUP` is matched there.
2. MySQL: for a `CREATE [DEFINER=…] PROCEDURE|FUNCTION|TRIGGER|EVENT` statement, run the statement-start always-blocked checks (`SHUTDOWN`/`RESTART`, the password change) unanchored over the body. If `validation.go` already has unanchored variants of those two patterns by the time this is implemented, reuse them, so there is one rule.
3. Optional: refuse `DBCC SQLPERF(…, CLEAR)` under `read_only`.

## Tests

- `internal/proxy/shared` (`mssql_batch_test.go`): the three SQL Server bodies above and their `EXEC('…')` forms are refused with `ErrMSSQLPatternBlocked` under a full-write grant. Fails before the fix.
- `internal/proxy/shared` (MySQL validation tests): `CREATE PROCEDURE p() SHUTDOWN` and `CREATE PROCEDURE p() BEGIN ALTER USER CURRENT_USER() IDENTIFIED BY 'x'; END` are refused under a full-write grant. Fails before the fix.
- Positive controls: `CREATE PROCEDURE p AS SELECT 1` and `CREATE PROCEDURE p() SELECT 1` pass under full write; `SELECT name AS n FROM t` passes.
