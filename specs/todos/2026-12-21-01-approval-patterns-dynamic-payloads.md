---
model: opus
effort: medium
pr: batch
automerge: false
---

# Approval patterns never see the SQL inside dynamic SQL or a PostgreSQL DO body

## Problem

Found by the security scan of 2026-12-21 (finding M1). Medium: any grant holder whose grant allows the statement and whose definition relies on an approval hold for it.

`docs/approvals.md:425-436` promises that comments cannot get a statement past its hold: "`(?i)DELETE\s+FROM\s+orders` holds `DELETE FROM orders`, `DELETE/**/FROM orders` and `DELETE -- x⏎FROM orders` alike … so a comment cannot carry a statement past its hold". `MatchDialect` (`internal/proxy/shared/approval.go:439-465`) keeps that promise for the outer text only. It tests the raw text, a comment-stripped copy built by `approvalMatchableSQL` (`approval.go:285-309`, where "literals are never touched"), and, on PostgreSQL, each top-level statement. The gate (`ApprovalGate.Match`, `approval.go:247-252`) is never given the dynamic-SQL payloads that the grant controls already decode and check: `MSSQLDynamicSQL` (`dynamicsql.go:94`), `OracleDynamicSQL` (`:820`) and `mysqlPreparedStatement` (`:1169`).

So the database runs a statement that the hold never matches, because it sits in a string or in a dollar-quoted body. With the documented pattern `(?i)\bDELETE\s+FROM\b`, each of these is not held, while `DELETE/**/FROM t` on its own is (*reproduced* on `MatchDialect`):

- SQL Server: `EXEC('DELETE/**/FROM t')`, `EXEC('DEL' + 'ETE FROM t')` (an all-literal concatenation, which `MSSQLDynamicSQL` already folds), and `EXEC sp_executesql N'DELETE/**/FROM t'`;
- Oracle: `BEGIN EXECUTE IMMEDIATE 'DELETE/**/FROM t'; END;`;
- MySQL/MariaDB: `PREPARE s FROM 'DELETE/**/FROM t'`, then `EXECUTE s`;
- PostgreSQL: `DO $$BEGIN DELETE/**/FROM t; END$$`. The dollar-quoted body is a literal to the normalizer.

The grant's static controls are unaffected: they check the decoded payloads. What's lost is the four-eyes check on a write the grant permits.

The 2026-11-09 scan rejected "holds don't reach *opaque* dynamic SQL" as the documented model. This finding is narrower: these payloads are ones dbbat already reads, and the docs promise this case is covered. It is a variant of the 2026-12-14 M1 (`specs/done/2026/12/2026-12-14-01-approval-patterns-match-every-statement.md`).

## Proposal

1. Give the gate the payloads. In each proxy's hold path, pass the decoded dynamic-SQL payloads alongside the statement. Either extend `ApprovalGate.Match` to `Match(sql string, payloads ...string)`, or have the gate compute them from a dialect hook so no call site can forget. In `MatchDialect`, run the same three passes over each payload: raw, comment-stripped with the dialect's syntax, and split statements where the dialect allows it. For MySQL, use the payload after `mysqlUnescape`, i.e. what `ValidateDynamicSQL` checks.
2. PostgreSQL `DO` bodies: when the text is a `DO` statement, also match the comment-stripped body of its dollar-quoted (or quoted) code string, using the PostgreSQL lexer. A body that fails to lex (an unterminated nested comment) is held, which fails closed.
3. Opaque payloads stay as documented: matched only as the outer text, with the existing advice to pair holds with `block_opaque_dynamic_sql`.
4. Nit, same area: the anchor warning (`approval.go:500`, `startAnchorPrefix`) misses `(^DELETE)` and `(?:^\s*DELETE)`. Extend it to a `^` behind any leading group opener.
5. `docs/approvals.md`: state that patterns also run against the decoded dynamic SQL and against `DO` bodies.

## Tests

- `internal/proxy/shared/approval_test.go`: the seven texts above are held by `(?i)\bDELETE\s+FROM\b` under their dialect. Fails before the fix.
- Positive controls:
  - `EXEC('SELECT 1')`, `PREPARE s FROM 'SELECT 1'` and `DO $$BEGIN PERFORM 1; END$$` are not held by that pattern;
  - a plain `DELETE/**/FROM t` is still held (it already was).
- One proxy-level test per protocol that has a hold harness (SQL Server and MySQL at least): an `EXEC('DELETE/**/FROM t')` under a definition with that pattern parks as pending instead of running.
- Anchor warning: `(^DELETE)` and `(?:^\s*DELETE)` get the warning; `\bDELETE` does not.
