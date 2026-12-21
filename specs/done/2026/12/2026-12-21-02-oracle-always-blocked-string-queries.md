---
model: opus
effort: medium
pr: batch
automerge: false
---

# Oracle: queries run from a string (DBMS_XMLGEN, OPEN … FOR) escape the always-blocked list and block_opaque_dynamic_sql

## Problem

Found by the security scan of 2026-12-21 (finding M2). Medium: any Oracle grant holder, `read_only` included, with a stock client. It matters when the upstream login holds the package privileges the list stands in for (`UTL_HTTP` with a network ACL, `UTL_FILE`, `DBMS_PIPE`, …).

`ValidateOracleQuery` (`internal/proxy/shared/validation.go:823`) applies `oracleBlockedPatterns` (`validation.go:193-…`: `ALTER SYSTEM`, `DBMS_SCHEDULER`, `DBMS_JOB`, `UTL_HTTP`, `UTL_FILE`, …). Those patterns run on the statement text, literals included, and on what `OracleDynamicSQL` (`internal/proxy/shared/dynamicsql.go:820-1000`) reads as dynamic SQL. That reader only knows `EXECUTE IMMEDIATE` and `DBMS_SQL.PARSE` (`oracleDynamicKeyword`, `dynamicsql.go:915`). Two other common ways to run a query held in a string are not recognised:

- `DBMS_XMLGEN.GETXML('<query>')` (and `DBMS_XMLGEN.NEWCONTEXT`, `XMLTYPE(CURSOR(...))` relatives), callable in a plain `SELECT`;
- `OPEN <refcursor> FOR '<query>'` / `FOR v_sql` in an anonymous block.

Their string is checked only as a literal. A literal concatenation, which `EXECUTE IMMEDIATE` folds, therefore isn't. *Reproduced* on `ValidateOracleQuery`:
- a `SELECT` of `DBMS_XMLGEN.GETXML` over a query built as `'SELECT UTL_' || 'HTTP.REQUEST(…) FROM dual'` passes under `read_only` and under `block_opaque_dynamic_sql`;
- the same string after `OPEN rc FOR` in a block passes under `read_only`;
- the plain `UTL_HTTP.REQUEST` call, the unsplit literal and the `EXECUTE IMMEDIATE` concatenation are all refused.

`OPEN rc FOR v` with a variable is not flagged as opaque either, so `block_opaque_dynamic_sql` lets it run.

Both forms only run queries, so no write gets past `read_only`. What gets past is the always-blocked list, whose purpose is to keep the database's network, file and IPC packages out of reach through dbbat. So does the promise of the new `block_opaque_dynamic_sql` control (2026-12-14 L2, `specs/done/2026/12/2026-12-14-05-always-blocked-vs-opaque-dynamic-sql.md`).

## Proposal

1. Teach `OracleDynamicSQL` two more forms, reusing the existing argument reader (`oracleStatementValue`, literal concatenation folding included):
   - `OPEN <ident> FOR <statement>`, where `<statement>` is a literal or concatenation (a readable payload) or anything else (opaque). A static `OPEN c FOR SELECT …` is not dynamic: it's plain SQL in the block and is already scanned.
   - A call to `DBMS_XMLGEN.GETXML`, `GETXMLTYPE` or `NEWCONTEXT` whose first argument is a string expression: readable when it folds to a literal, opaque otherwise (a `CURSOR(...)` argument is static SQL and is already scanned).
2. Readable payloads then go through `validateOracleStatement` and the pattern list like any other. Opaque ones are refused under `RefusesOpaqueDynamicSQL`, so `read_only`, `block_ddl` and `block_opaque_dynamic_sql` refuse `OPEN rc FOR v`.
3. List the two forms in the `docs/oracle.md` dynamic-SQL section, and keep the "what is out of scope" paragraph honest about the rest (`DBMS_SQL` beyond `PARSE`, Java stored procedures, …).

## Tests

- `internal/proxy/shared` (dynamic SQL tests): both concatenated forms above are refused with `ErrOraclePatternBlocked` under `read_only` and under a full-write grant; `OPEN rc FOR v` is refused with `ErrDynamicSQLOpaque` under `block_opaque_dynamic_sql`. Fails before the fix.
- Positive controls:
  - `SELECT DBMS_XMLGEN.GETXML('SELECT * FROM emp') FROM dual` passes under `read_only`;
  - a static `OPEN rc FOR SELECT * FROM emp` block passes under `read_only`;
  - `OPEN rc FOR v` passes under a full-write grant without the opaque control.

## To verify

- How the Oracle proxy's five statement-carrying paths call `ValidateOracleQuery`: the new forms must be caught on every one, the piggyback exec included.
