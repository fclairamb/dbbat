---
model: opus
effort: medium
pr: batch
automerge: false
---

# Approval patterns written the documented way miss a matched statement that is not first

## Problem

Found by the security scan of 2026-12-14 (finding M1). Medium: any grant holder whose grant definition carries approval patterns can run a statement the operator asked a human to approve, with no hold.

`CompiledApprovalPatterns.MatchDialect` (`internal/proxy/shared/approval.go:439-458`) runs each pattern once, over the whole statement text: the `NormalizeSQL` copy and the comment-stripped copy. Every proxy calls it with the text of the whole message (PostgreSQL simple `Query` at `internal/proxy/postgresql/intercept.go:276`, SQL Server batch at `internal/proxy/mssql/intercept.go:347`, Oracle at `internal/proxy/oracle/intercept.go:402, 619, 942, 1050`, MySQL at `internal/proxy/mysql/intercept.go:286`).

The documentation tells operators to anchor their patterns at the start: every example in `docs/approvals.md:457-480` is `(?i)^\s*DELETE\s+FROM`, `(?i)^\s*(GRANT|REVOKE)\b`, `(?i)^\s*ALTER\s+TABLE`, and so is the form placeholder (`front/src/components/grant-definitions/GrantDefinitionForm.tsx:608`). An anchored pattern only matches the first statement of the text. Verified at validator level against `(?i)^\s*DELETE\s+FROM`. Each of these is not held, while the bare `DELETE FROM …` is:

- a PostgreSQL simple-query batch whose first statement is a harmless `SELECT` and whose second is the `DELETE`;
- the same as a T-SQL batch, which needs no separator;
- an Oracle anonymous block wrapping the `DELETE`;
- a PostgreSQL data-modifying CTE.

The static controls are not affected (they scan every statement), but the four-eyes hold is the control for grants that are *not* read-only. A pattern that misses fails open relative to the operator's intent, as `docs/approvals.md` itself warns.

## Proposal

1. Match where statements start, not only at offset 0. In `MatchDialect`, also run each pattern on each statement of the text where the dialect can split it soundly: PostgreSQL through `shared.SplitPostgresStatements` (`internal/proxy/shared/pg_batch.go:14`), MySQL is single-statement (no `CLIENT_MULTI_STATEMENTS`). Hold if any part matches. The `ApprovalDialect` is already passed in.
2. For text that cannot be split soundly (T-SQL batches, PL/SQL blocks, CTEs), stop recommending `^`. Change every example in `docs/approvals.md` and the form placeholder to word-boundary patterns (`(?i)\bDELETE\s+FROM\b`, `(?i)\b(GRANT|REVOKE)\b`, `(?i)\bALTER\s+TABLE\b`), and explain why: `^` only sees the first statement.
3. Make `POST /api/v1/grant-definitions/validate-patterns` (`internal/api/server.go:541`) return a warning, not an error, for a pattern anchored with `^` (after an optional inline flag group), and show it in the definition form. Existing definitions are immutable versions: show the warning on their read view too, so the operator knows to edit.

## Tests

- `internal/proxy/shared/approval_test.go`, with `(?i)^\s*DELETE\s+FROM` and dialect PostgreSQL: a two-statement simple-query text whose second statement is a `DELETE` is held. Fails before the fix.
- Same file: the word-boundary pattern holds the T-SQL batch shape, the Oracle anonymous block shape and the PostgreSQL CTE shape (documents why the docs change).
- Positive control: a lone `SELECT` and a statement mentioning `delete` only inside a string literal are not held by the word-boundary pattern under the comment-stripped copy (check what the literal case does today and pin it).
- `internal/api/grant_definition_patterns_test.go`: an anchored pattern returns a warning and still validates; a word-boundary pattern returns none.

## Open questions

- Should a `^` pattern be rewritten silently (for example compiled with `(?m)` over a newline-joined split)? Recommended: no. Keep patterns literal (what the operator writes is what is matched), split where sound, and warn otherwise.
