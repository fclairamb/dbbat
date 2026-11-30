---
model: opus
effort: medium
pr: batch
automerge: false
---

# SQL Server: the `USE` refusal is skipped under a full-write grant when dbbat cannot extract the statement

## Problem

Found by the security scan of 2026-11-30 (finding L3). Severity: Low. A user with a full-write (no controls) SQL Server grant can trigger it. Low because three-part names already reach other databases by design (`docs/mssql.md:691-698`), so what is lost is attribution, not access.

`docs/mssql.md:573-581` says the database-switch refusal is "independent of the grant's controls": a full-write grant on one database is not a grant on another, and a session that switched would have every later statement recorded against the database its grant covers. But `checkDatabaseSwitch` (`internal/proxy/mssql/intercept.go:466`) only runs over `statement.enforce`, and two spellings never fill it:

- an RPC that names `sp_executesql` (or another SQL-carrying system procedure) **by name** instead of by procedure id. `describeRPCRequest` (`intercept.go:144-187`) reads statements only from well-known proc-id requests, so this lands in the `default:` case, which refuses only `if grantRestricts(s.grant)`;
- a batch that calls the procedure behind a delimiter (`EXEC [sp_executesql] N'…'`), which the dynamic-SQL scan reports as `Opaque`. `Opaque` is refused only under `read_only`/`block_ddl` (`internal/proxy/shared/validation.go:760`).

Under a full-write grant, both forward a `USE otherdb` that dbbat never sees. The upstream session moves, and every later statement is logged, quota-charged, matched against approval patterns and deep-linked as if it ran on the granted database.

## Proposal

1. In `describeRPCRequest`, treat a by-name RPC whose name (case-folded, schema prefix and delimiters stripped) is one of the SQL-carrying system procedures exactly like its proc-id form: extract its statement candidates into `st.enforce`.
2. Run the `USE` scan on every statement dbbat *can* read regardless of the grant, and refuse a request whose statement dbbat cannot read (`Opaque`, an unreadable by-name SQL-carrying procedure) when it names a SQL-carrying system procedure. Do this under every grant, the same way the switch refusal is meant to be grant-independent.
3. As a backstop, parse the post-login `ENVCHANGE` database token in the upstream reply. If the session's database changes to anything but its own, end the session with a clear termination reason. That catches every spelling, including ones not yet known.

## Tests

- `internal/proxy/mssql`: under a full-write grant, a by-name `sp_executesql` RPC carrying `USE otherdb` is refused with `ErrDatabaseSwitchBlocked` (fails today: forwarded).
- Under a full-write grant, `EXEC [sp_executesql] N'USE otherdb'` is refused (fails today).
- Positive controls: by-name `sp_executesql` with `SELECT 1` is forwarded and logged *as that statement*; `USE <own database>` (any casing) is allowed; an ordinary procedure called by name under full write is still forwarded.
- If step 3 is done: an upstream `ENVCHANGE` to another database ends the session.

## Open questions

- Step 3 (end the session on an observed database change): do it now, or only steps 1–2? Recommended: do it. It is the only check that does not depend on spelling.

## Resolved open questions

- Do step 3 now: end the session on an observed database change. (autopilot: recommended answer)
- Scope of step 2: the refusal covers the delimited `EXEC [sp_executesql] N'...'` form and unreadable SQL-carrying RPCs; `EXEC sp_executesql @sql`, `@stmt = @sql` and `EXEC sp_prepare ... @sql` under full write keep running, and the step 3 ENVCHANGE backstop covers a USE they hide. (autopilot: decision)
