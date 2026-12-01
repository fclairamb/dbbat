# Trigram index for the queries `q` search

## Goal

Make `GET /api/v1/queries?q=…` fast on a large store by adding a `pg_trgm` GIN
index on `queries.sql_text`, if measurement shows it is needed.

## Why

`q` (issue #560, `buildListQueriesQuery` in `internal/store/queries.go`) is an
unanchored `sql_text ILIKE '%…%'`: without a narrower filter it is a sequential
scan of `queries`, with `sql_text` partly TOASTed. Fine on small stores and when
combined with a connection/user/server filter; it shipped without an index on
purpose ("measure first"). Parked in `ideas/` until a real store shows the
unfiltered search is too slow.

## Implementation

- Measure first: `EXPLAIN ANALYZE` the listing with `q` alone on a store with
  hundreds of thousands of statements.
- Migration: `CREATE EXTENSION IF NOT EXISTS pg_trgm` needs a privilege managed
  PostgreSQL may not grant. The migration must not fail without it: check
  `pg_available_extensions` / catch the error, and only then
  `CREATE INDEX CONCURRENTLY … USING gin (sql_text gin_trgm_ops)` (outside a
  transaction, so check how bun migrations handle that).
- The planner only uses the index for patterns of 3+ characters; nothing to
  change in the query itself (`ILIKE` is supported by `gin_trgm_ops`).
- Add a query-plan test next to the existing EXPLAIN-based ones when the
  extension is present.
