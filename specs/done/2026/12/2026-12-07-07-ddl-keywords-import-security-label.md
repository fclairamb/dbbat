---
model: opus
effort: low
pr: batch
automerge: false
---

# `block_ddl` misses `IMPORT FOREIGN SCHEMA`, `SECURITY LABEL` and `REASSIGN OWNED`

## Problem

Found by the security scan of 2026-12-07 (finding L3). Severity: Low. Any authenticated proxy user with a PostgreSQL `block_ddl` grant that is not also `read_only` can trigger it. It only works where the upstream login already has the privileges each statement needs (a foreign server with `USAGE` and `CREATE` on the target schema for the first; label-provider or ownership rights for the other two).

On PostgreSQL, `block_ddl` without `read_only` has no server-side pin: the text check `anyStatement(sqlText, isDDLQuery)` (`internal/proxy/postgresql/intercept.go:160`) is the whole control. `shared.IsDDLQuery` (`internal/proxy/shared/validation.go:275-290`) matches the statement's leading keyword against `ddlKeywords` (`validation.go:168-171`: `CREATE ALTER DROP TRUNCATE RENAME PURGE FLASHBACK COMMENT`). Three PostgreSQL schema or catalog changes start with none of them:

- `IMPORT FOREIGN SCHEMA remote FROM SERVER s INTO app`: creates one foreign table per remote table in the target schema.
- `SECURITY LABEL ON TABLE t IS '…'`: writes the object's security label (catalog change, consumed by `sepgsql`-style providers).
- `REASSIGN OWNED BY a TO b`: transfers ownership of every object a role owns.

The same family was fixed before for other verbs (2026-10-30 M3, 2026-11-16 L1: `EXPLAIN ANALYZE CREATE … AS`), so the gap is in the list, not in the mechanism.

## Proposal

1. Add `IMPORT`, `SECURITY` and `REASSIGN` to `ddlKeywords` (`internal/proxy/shared/validation.go:168-171`), with a line in the comment above it saying which dialect each comes from. Matching is on the leading keyword of each statement, and no dialect starts a read with any of the three, so there is no false positive to fear on PostgreSQL, Oracle or MySQL.
2. Check the MySQL side while there: `IMPORT TABLE FROM 'sdi'` (MySQL 8.0) is also DDL and benefits from the same keyword. See To verify for `read_only`.
3. Update the PostgreSQL row of the `block_ddl` documentation (`docs/postgresql.md` and the website access-control page) if it lists the verbs.

## Tests

- `internal/proxy/shared/validation_test.go` (or the existing `IsDDLQuery` table): `IMPORT FOREIGN SCHEMA …`, `SECURITY LABEL ON TABLE …`, `REASSIGN OWNED BY …` are DDL under `SyntaxPostgres`, including behind a leading comment and as the second statement of a multi-statement simple query. Fails before the fix.
- `internal/proxy/postgresql/intercept_test.go`: a `block_ddl`-only grant refuses each of the three through `validateStatement`.
- Positive control: `SELECT security_label FROM t`, `SELECT 'IMPORT FOREIGN SCHEMA' AS note` and `SELECT reassign FROM t` stay allowed, and a full-write grant still allows the three statements.

## To verify

- Whether MySQL's `SET SESSION TRANSACTION READ ONLY` pin refuses `IMPORT TABLE`. If not, also add `IMPORT` to `writeKeywords` (`validation.go:160-164`) so a MySQL `read_only` grant refuses it as text.
