---
model: opus
effort: medium
pr: batch
automerge: false
---

# The "refused under every grant" lists do not reach dynamic SQL built at run time under a full-write grant

## Problem

Found by the security scan of 2026-12-14 (finding L2). Low: a holder of a full-write grant (no `read_only`, no `block_ddl`, which is the default definition shape), within what the shared upstream login may do.

The 2026-12-07 fix made SQL Server refuse `BACKUP` and `RESTORE` "whatever the grant" (`mssqlBlockedPatterns`, `internal/proxy/shared/mssql_batch.go:27-37, 72-74`, documented in `docs/mssql.md` under "`BACKUP` and `RESTORE` are refused whatever the grant"). The scan only sees text dbbat can read: a literal is stepped over, and a payload built at run time is `Opaque`:

- `EXEC(@v)` and `EXEC sp_executesql @v` are opaque (`internal/proxy/shared/dynamicsql.go:156-161`);
- `ValidateDynamicSQL` refuses opaque payloads only when `RefusesOpaqueDynamicSQL(grant)` is true, i.e. under `read_only`/`block_ddl` (`internal/proxy/shared/validation.go:803-806`).

So under full write, a batch that assigns the statement to a variable and executes it runs a `BACKUP DATABASE … TO DISK/URL` of any database on the instance (`db_backupoperator` or more on the login) or a `RESTORE … WITH REPLACE` (`dbcreator`/`sysadmin`). That is exactly what the list exists to stop: the data never crosses dbbat, so no byte quota counts it and nothing captures it.

The batch text is still recorded. The same holds on the other dialects: Oracle `EXECUTE IMMEDIATE <variable>` and MySQL `PREPARE … FROM @v` are opaque, and the always-blocked lists (`oracleBlockedPatterns`, `mysqlBlockedPatterns`) do not reach them under full write either. This is the same trade-off as the database-switch refusal (`specs/done/2026/11/2026-11-30-05-mssql-database-switch-under-full-write.md`), which got an `ENVCHANGE` backstop. There is no such backstop for a backup.

Scanning the batch's literals for the keyword would not close it: the text can be assembled from `CHAR()` or `REVERSE()`. Only refusing opaque dynamic SQL does.

## Proposal

1. Make the documentation honest now. In `docs/mssql.md`, `docs/oracle.md` and `docs/mysql.md`, say that the always-blocked lists apply to every statement dbbat can read, including literal dynamic SQL, and not to dynamic SQL built at run time under a grant without `read_only`/`block_ddl`. Name the upstream privilege as the real boundary.
2. Add a grant definition control, `block_opaque_dynamic_sql`, that makes `RefusesOpaqueDynamicSQL` true independently of `read_only`/`block_ddl`. Add it to the definition form with one line of help text and to the OpenAPI spec. A deployment that wants the always-blocked lists to be absolute turns it on; nothing changes for existing definitions.
3. Record the opaque execution: under full write, a forwarded opaque form already appears in `queries` as the client's text. Add a `dynamic_sql: opaque` marker to the row's metadata, if one exists for such notes (see To verify), so an auditor can find them.

## Tests

- `internal/proxy/shared/validation_test.go`: with the new control on a full-write definition, `ValidateDynamicSQL` refuses an opaque SQL Server, Oracle and MySQL form with `ErrDynamicSQLOpaque`. Fails before the change (the control does not exist).
- Positive control: without the control, a full-write grant still forwards `EXEC(@v)`. A literal `EXEC('BACKUP …')` is still refused under every grant (the 2026-12-07 behaviour).
- `internal/api` grant-definition tests: the control round-trips through create/update and is versioned like the others.

## To verify

- Whether `queries` has a place for per-statement notes, or whether the marker would need a column. If it needs a migration, drop step 3 from this spec and file it separately.

## Resolved open questions

- `block_opaque_dynamic_sql` is off by default for new definitions: it stays opt-in, and the form says why (it would refuse ordinary stored-procedure-style application code under full write). (autopilot: recommended answer)
