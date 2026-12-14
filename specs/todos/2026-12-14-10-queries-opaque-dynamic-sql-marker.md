---
model: opus
effort: medium
pr: batch
automerge: false
---

# Mark forwarded opaque dynamic SQL in `queries`

## Problem

Split out of `2026-12-14-05-always-blocked-vs-opaque-dynamic-sql.md` (its step 3). Under a
full-write grant without `block_opaque_dynamic_sql`, a statement whose dynamic SQL dbbat cannot
read (`EXEC(@v)`, `EXEC sp_executesql @v`, Oracle `EXECUTE IMMEDIATE v_stmt`, MySQL
`PREPARE s FROM @v`) is forwarded, and its `queries` row holds the client's text. Nothing in the
row says the statement ran SQL dbbat could not read, so an auditor looking for a run-time-built
`BACKUP` (or any other always-blocked statement) has to grep the text.

`queries` has no place for per-statement notes: the row carries the SQL text, parameters, copy
fields, result flags and approval fields, and none of them fits a `dynamic_sql: opaque` marker
(checked 2026-12-14 against `store.Query`). The marker needs a migration, which is why it left the
parent spec.

## Proposal

1. Append a nullable column to the unreleased migration (or a new one): `dynamic_sql TEXT`
   (`'opaque'` or NULL), or a `notes JSONB` if other per-statement notes are expected.
2. Set it where `shared.ValidateDynamicSQL` lets an opaque payload through (`dyn.Opaque` and not
   `RefusesOpaqueDynamicSQL(grant)`), on the SQL Server SQLBatch path, Oracle's five
   statement-carrying paths and MySQL's `COM_QUERY` / `PREPARE` path.
3. Expose it on the query API and the OpenAPI spec, show a badge on the query list and detail, and
   allow filtering on it.
4. Decide whether it is covered by the query HMAC (it is set at insert, so it can be).

## Tests

- Per protocol: a full-write grant forwards `EXEC(@v)` / `EXECUTE IMMEDIATE v` /
  `PREPARE s FROM @v` and the row carries the marker; a literal payload does not.
- API: the field round-trips and the filter returns only marked rows.

## Open questions

- A dedicated column or a general `notes JSONB`?
