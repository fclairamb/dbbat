---
model: opus
effort: high
pr: own
automerge: false
---

# Mark opaque dynamic SQL in `queries`

Tracks [#601](https://github.com/fclairamb/dbbat/issues/601), split out of
`specs/done/2026/12/2026-12-14-05-always-blocked-vs-opaque-dynamic-sql.md` (its step 3).

## Goal

Every `queries` row whose statement carries dynamic SQL built at run time, which dbbat could
not read, says so in a dedicated column: `dynamic_sql = 'opaque'`. The marker is sealed by the
query chain, returned by the API, filterable (`GET /api/v1/queries?dynamic_sql=opaque`) and
shown as a badge in the UI.

## Why

Under a grant without `read_only`, `block_ddl` or `block_opaque_dynamic_sql`, a statement whose
dynamic SQL dbbat cannot read (`EXEC(@v)`, `EXEC sp_executesql @v`, Oracle
`EXECUTE IMMEDIATE v_stmt`, MySQL `PREPARE s FROM @v`) is forwarded. Its row holds the client's
text and nothing else says that the statement ran SQL dbbat never saw. Three consequences:

- An auditor looking for a run-time-built `BACKUP` (or anything else on the always-blocked
  lists) has to grep statement text, on a column with no index for it
  (`specs/ideas/2026-12-01-01-queries-sql-text-trigram-index.md`).
- On SQL Server the grep can miss it outright. `sql_text` is cut at 8 KB
  (`maxSQLTextLen`, `internal/proxy/mssql/intercept.go`) with no flag, while the controls run on
  the full text. An `EXEC(@v)` behind 8 KB of padding is forwarded and is not in the stored row.
- Nobody can tell what turning `block_opaque_dynamic_sql` on would break. The marked rows are
  exactly the statements that control refuses, so the filter is its dry run.

Measured on v0.37.3 through the shared validators, full-write grant:

| Statement | Outcome today | Marker |
|---|---|---|
| `BACKUP DATABASE sales TO DISK = '…'` | refused under every grant | none |
| `EXEC('BACKUP DATABASE sales TO DISK = ''…''')` | refused under every grant (literal read) | none |
| `DECLARE @v nvarchar(max) = N'BACK' + N'UP …'; EXEC(@v)` | **forwarded** | `opaque` |
| `DECLARE @sql … = N'SELECT …'; EXEC sp_executesql @sql, N'@r int', @r = 4` | forwarded | `opaque` |
| `EXEC sp_executesql N'SELECT …', N'@r int', @r = 4` | forwarded (literal read and checked) | none |
| `EXEC dbo.Recalc` | forwarded | none |
| Oracle `DECLARE v VARCHAR2(200) := '…'; BEGIN EXECUTE IMMEDIATE v; END;` | forwarded | `opaque` |
| MySQL `PREPARE s FROM @v` | forwarded | `opaque` |
| MySQL `EXECUTE s` after that `PREPARE` | forwarded | `opaque` |

The fourth row is ordinary application code: the marker means "dbbat could not read what ran",
never "this is suspicious".

## Implementation

### 1. What the marker means

`dynamic_sql` is a fact about the **statement**, not about what dbbat decided:

- `'opaque'`: one of the texts the grant controls ran against carries a dynamic-SQL form whose
  payload is built at run time, i.e. the dialect's extractor returned `readable == true` and
  `DynamicSQL.Opaque == true`. On MySQL, also an `EXECUTE <name>` whose `PREPARE` on this session
  was opaque.
- `NULL`: everything else. That includes PostgreSQL and MongoDB (no extractor), a statement the
  extractor could not read at all (`readable == false`: it is refused under every grant and
  `error` says why), and every row written before this migration.

Refused and approval-held rows carry the marker too. `error` and `approval_status` already say
what happened to the statement, and the row is sealed at insert, which for a held statement is
before the outcome exists.

### 2. Migration

A **new** migration (every migration in the tree is released; do not append to one), same shape
as `20260802000000_query_approvals`:

```sql
ALTER TABLE queries ADD COLUMN dynamic_sql text;
--bun:split
ALTER TABLE queries ADD CONSTRAINT queries_dynamic_sql_check
    CHECK (dynamic_sql IS NULL OR dynamic_sql IN ('opaque'));
--bun:split
CREATE INDEX queries_dynamic_sql_idx ON queries (uid) WHERE dynamic_sql IS NOT NULL;
```

The index is on `uid` because the listing paginates on it. The down migration drops the index,
the constraint and the column.

### 3. Store (`internal/store`)

- `models.go`: `DynamicSQL *string` on `Query` (`bun:"dynamic_sql"`, `json:"dynamic_sql,omitempty"`),
  a `DynamicSQLOpaque = "opaque"` constant, and `DynamicSQL *string` on `QueryFilter`.
- `queries.go`: `CreateQuery` copies the field. `buildListQueriesQuery` has a hand-written
  column list: add `q.dynamic_sql` to it, and the `WHERE q.dynamic_sql = ?` for the filter.
- `approvals.go`: `CreatePendingQuery` copies the field (today it copies only the text and the
  parameters).

### 4. The chain covers it (`chain.go`, `chain_canonical.go`, `chain_verify.go`)

`queryChainPayload` takes the marker and writes it **only when it is set**, between `executed_at`
and `prev_mac`. Do **not** use `writeOptional`: it writes an absence marker for nil, which would
change the payload of every existing row and break every existing chain. Add a small
`writeIfSet`-style method whose comment says so.

- A row without the marker serializes byte for byte as before, so
  `TestQueryChainPayloadKnownAnswer` must pass **unchanged**. That test is the proof old rows
  still verify.
- Clearing the marker on a sealed row, or setting it on a row sealed without it, changes the
  payload: both are a "statement was modified" break.
- Both call sites pass it: `appendQueryChainOnce` and `verifyQueryRow`.

Known cost, to document: a binary older than this change does not know the field, so after a
rollback (or on an old replica during a rolling upgrade) `audit verify --queries` reports marked
rows as modified.

### 5. One helper, called where the row is built (`internal/proxy/shared`)

`DynamicSQLMarker(syntax SQLSyntax, texts ...string) *string` in a new `dynamicsql_marker.go`,
over the three existing extractors (`MSSQLDynamicSQL`, `OracleDynamicSQL`, `MySQLDynamicSQL`).
It returns `store.DynamicSQLOpaque` when any text is readable and opaque, nil otherwise, and nil
for `SyntaxPostgres`.

Do not thread a flag out of `ValidateDynamicSQL`: it returns only an error, the validators have
hundreds of call sites, and the row is built far from them. The marker depends only on the
statement text, so it is computed where the `store.Query` is built:

- **SQL Server** (`internal/proxy/mssql`): once in `runStatement`, from `st.enforce` (the full
  texts, before `truncateSQL`), kept on `statement` / `pendingQuery`, and used by every builder:
  `recordQueryWith`, `refuse`, `refuseHeld`, `acknowledgeAttention`, and the hold.
- **MySQL** (`internal/proxy/mysql`): in `recordQueryWithUID`, synchronously, before the
  goroutine. An `EXECUTE <name>` is marked when `session.checkedPrepares` holds the name with
  `false` (prepared on this session from text dbbat could not read); a name that was never
  prepared is not marked.
- **Oracle** (`internal/proxy/oracle`): at the three builders, `persistQueryRecord`,
  `recordBlockedQuery` and `completeQuery`, from the same text they store.
- **Approval holds**: `shared.HoldRequest` gets a `DynamicSQL *string` that `ApprovalGate.Hold`
  passes to `CreatePendingQuery`; the MySQL, SQL Server and Oracle hold sites fill it.

PostgreSQL and MongoDB are untouched.

### 6. API and stream (`internal/api`)

- `observability.go`: a `dynamic_sql` list filter parsed like `approval_status`
  (`parseApprovalStatusQuery`): only `opaque` is valid, anything else is a 400.
- `openapi.yml`: the `dynamic_sql` property on the query schema (nullable enum) and the list
  parameter; regenerate `front/src/api/schema.ts` with `bun run generate-client`.
- The query stream event carries `dynamic_sql` when set, in both publishers
  (`internal/proxy/shared/stream.go` and `republish` in `internal/api/stream.go`).

### 7. Frontend (`front/`)

Read `front/CLAUDE.md` and the design reference page first.

- A badge under the statement text in `components/shared/queryColumns.tsx` (next to
  `UnverifiedBadge`), and on the detail page `routes/_authenticated/queries/$uid.tsx` with one
  line of explanation.
- A "Dynamic SQL" select in `components/shared/ObservabilityFilterBar.tsx`, next to "Approval
  hold" and wired the same way on `/queries`.

### 8. Docs

- `docs/mssql.md`, `docs/oracle.md`, `docs/mysql.md`: one paragraph in the "A payload dbbat
  cannot read" section of each.
- `docs/audit-chain.md`: the marker is part of what the query MAC covers, written only when set,
  with the rollback caveat.
- `website/docs/features/access-control.md`: the marker, the filter, and its use as a dry run of
  `block_opaque_dynamic_sql`.
- Say everywhere it matters that rows written before this release carry no marker: `NULL` means
  "not flagged", not "no dynamic SQL".

## Tests

- `internal/proxy/shared`: a table for `DynamicSQLMarker` over the three dialects (the rows of
  the table above). One test pins the helper to the control: a statement that is marked and
  forwarded under a full-write grant is refused with `ErrDynamicSQLOpaque` under
  `block_opaque_dynamic_sql`, and a statement refused with `ErrDynamicSQLOpaque` is marked.
- `internal/store`: `TestQueryChainPayloadKnownAnswer` unchanged; a second known-answer test for
  a marked row; verification breaks when the marker is cleared and when it is added;
  `CreateQuery` and `CreatePendingQuery` persist it; the list filter returns only marked rows;
  the migration applies and rolls back.
- `internal/api`: the field round-trips on the list and the single-query endpoints; the filter
  works; an unknown value is a 400.
- Per protocol (unit where a fake store allows it, integration otherwise): a full-write grant
  forwards `EXEC(@v)` / `EXECUTE IMMEDIATE v` / `PREPARE s FROM @v` and the row carries the
  marker; a literal payload does not; a refused opaque statement carries it with its error; an
  approval-held one carries it. SQL Server: an `EXEC(@v)` past 8 KB of padding is still marked.
  MySQL: the `PREPARE` / `EXECUTE` pair.
- Frontend: the badge renders for a marked row and the filter sets the request parameter.

## Out of scope

- A backfill of existing rows: it would rewrite sealed rows, which is what the chain forbids.
- Marking stored procedure calls (`EXEC dbo.proc`, `CALL`, `BEGIN p; END;`) or PostgreSQL `DO`
  blocks: a different fact (code dbbat cannot see at all), and far noisier.
- A Slack notification on a marked statement.
- A flag for the 8 KB `sql_text` cut itself: see
  `specs/ideas/2026-12-16-01-flag-truncated-sql-text.md`.

## Resolved open questions

- **A dedicated column, not `notes JSONB`.** The flag is filtered on, every other per-statement
  flag on `queries` is a typed column (`approval_status`, `copy_format`, `results_truncated`,
  `results_dropped`), and a CHECK keeps the values honest. JSONB would only save the migration,
  which is three lines; the extractor wiring, the OpenAPI enum, the filter, the badge and the
  tests are the same work either way.
- **Covered by the query HMAC.** It is known at insert, and an audit filter that anyone with
  write access to the store can blank silently is a weak one. The rollback caveat above is the
  price.
- **Set on refused and held rows too**, not only on forwarded ones (the issue's wording): see
  "What the marker means".
