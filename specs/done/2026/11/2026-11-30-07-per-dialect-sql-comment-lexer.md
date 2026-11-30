---
model: opus
effort: high
pr: own
automerge: false
---

# Lex PostgreSQL and SQL Server comments the way the servers do, so text controls see every statement

## Problem

From security advisory GHSA-5jx7-8rwh-wc3x. Severity High. Any authenticated user holding a restrictive grant
(`read_only`, `block_ddl`, `block_copy`, or a definition with approval patterns) on a PostgreSQL or SQL Server
target can trigger it.

Every text control builds a comment-free scratch copy with `matchableSQL`
(`internal/proxy/shared/sqlcomments.go:52`), through `stripSQLComments` (`:122`). The only dialects are
`syntaxStandard` (Oracle, PostgreSQL **and** SQL Server) and `syntaxMySQL` (`:21-34`). The standard syntax does
not lex the way PostgreSQL and SQL Server do:

- PostgreSQL: no dollar-quoted strings (`$$…$$`, `$tag$…$tag$`); `--` ends only at `\n`
  (`skipLineComment`, `:396`), while PostgreSQL also ends it at `\r`; block comments do not nest
  (`skipBlockComment`, `:367`), PostgreSQL's do; `E'…'` backslash escapes are not honoured.
- SQL Server: block comments do not nest, T-SQL's do; a bracketed identifier `[…]` is not opaque.

Where the server reads a string or identifier and dbbat reads a comment opener (or the reverse), dbbat drops
real statements from the scratch copy while the server still runs them. Effect: writes under `read_only` on
PostgreSQL (the session default can be turned off and a new transaction started unseen; the PG14+ lost-pin
tripwire fires only after the batch ran) and on SQL Server (where `read_only` is text-only), DDL and `COPY`
under `block_ddl` / `block_copy`, the SQL Server database-switch guard, and approval patterns on both. The
query log keeps the original text, so the bypass is visible afterwards. Oracle and MySQL/MariaDB are not
affected by the known paths. Affected: every release through v0.33.1.

Consumers that re-normalize text and must all move to the new syntax (otherwise the gap returns):
`ValidateQuery` (`validation.go:695`), `IsWriteQuery` (`:230`), `IsDDLQuery` (`:262`) and the other
`matchableSQL` calls in `validation.go`, `SplitPostgresStatements` (`pg_batch.go:12`),
`PostgresSetConfigReaches` (`readonly_scan.go:157`), the `MatchesNormalizedSQL` family
(`sqlcomments.go:75,81,98,106`), `mssql_batch.go`, `usedb.go`, `dynamicsql.go`, `approval.go`.

## Proposal

1. Split `syntaxStandard` into `syntaxOracle` (current non-nesting rules, unchanged), `syntaxPostgres` and
   `syntaxMSSQL` in `internal/proxy/shared/sqlcomments.go`, and teach `stripSQLComments` /
   `scanVerbatimRun` / `skipBlockComment` / `skipLineComment` the differences:
   - PostgreSQL: dollar quotes (tag = `$` + optional identifier not starting with a digit + `$`, a `$n`
     parameter is not a tag) kept verbatim; nested `/* */`; `--` ends at `\n` or `\r`; `E'…'` with `\`
     escapes. `standard_conforming_strings=off` makes plain `'…'` honour `\` too: since a session can flip
     it, treat a `\'` inside a plain literal as ambiguous and fail closed (see step 3).
   - SQL Server: nested `/* */`; `[…]` identifiers with `]]` escaping kept verbatim.
   - Remove the `commentIntroducers` fast path for the PostgreSQL syntax only if a dollar quote can hide an
     opener (it cannot hide one when none of `/-#` is present, so the fast path likely stays; confirm).
2. Thread the dialect explicitly through every consumer listed in Problem. Make the syntax a required argument
   of the exported helpers (no default), so a missed caller is a compile error rather than a silent fallback
   to the old lexer. The PostgreSQL proxy passes `syntaxPostgres`, SQL Server `syntaxMSSQL`, Oracle
   `syntaxOracle`; MySQL is unchanged.
3. Fail closed on ambiguity: an unterminated dollar quote, nested comment or bracket, or a lexing ambiguity
   the session state could resolve either way, returns "not understood". Under any statement control or
   approval pattern that must refuse the statement (same path and error family as the Oracle partial-read
   refusal, `ErrStatementNotFullyRead`), not fall back to the raw text: the raw text is exactly what the
   original `KW/**/KW` evasion relied on.
4. Literal-aware classifiers (`IsWriteQuery`, dynamic-SQL and USE scanners) must use the same lexer as the
   stripper: a literal one side sees and the other does not hides code in the other direction.
5. Update `docs/postgresql.md` and `docs/mssql.md` (how statements are normalized), and add a CHANGELOG-worthy
   PR description line naming the advisory.

## Tests

In `internal/proxy/shared/` (new `sqlcomments_dialect_test.go`), at validator level, each one failing before
the fix:
- PostgreSQL: a write hidden behind a dollar-quoted string containing a comment opener is refused under
  `read_only`; same for DDL under `block_ddl` and `COPY` under `block_copy`; a `--` comment ended by `\r`; a
  nested block comment; an `E'…'` literal with an escaped quote.
- SQL Server: a write and a `USE` hidden by a nested block comment are refused under `read_only` and by the
  database-switch guard; same with a comment opener inside a bracketed identifier.
- Approval patterns match the hidden statement on both dialects.
- Fail closed: unterminated dollar quote / nested comment / bracket is refused under controls, forwarded
  (and logged) under a grant with none.
- Positive controls: ordinary PL/pgSQL `DO $$ … $$` bodies, functions defined with dollar quotes, bracketed
  identifiers with `]]`, optimizer hints, and every existing `validation_test.go` / `sqlcomments` case still
  pass with the same results. Oracle and MySQL suites unchanged.
- Integration: one case each in `make test-integration-postgresql` and `make test-integration-mssql`
  showing the bypass refused against a real server.

## To verify

- Whether `SplitPostgresStatements` already handles dollar quotes on its own; if so, reuse its scanner rather
  than writing a second one.
- Which consumers in `dynamicsql.go` serve Oracle as well, so Oracle keeps `syntaxOracle` there.
