---
model: sonnet
effort: medium
pr: batch
automerge: false
---

# An approver decides on an 8 KB cut of a MongoDB or SQL Server statement without knowing it is cut

## Problem

Found by the security scan of 2026-12-21 (finding L5). Low: a grant holder whose statement triggers an approval hold, against the human who approves it.

The 2026-12-14 M2 fix (`specs/done/2026/12/2026-12-14-02-mongodb-approval-match-full-command.md`) made MongoDB holds match the full rendering of the command. The hold record, though, and therefore the approvals page, the pending stream event and the Slack escalation, still carries `TruncateOnRune(full, maxSQLTextLen)`, the first 8 KB (`internal/proxy/mongodb/intercept.go:398-411`, `result.go:396-403`). SQL Server does the same with `truncateSQL` (`internal/proxy/mssql/intercept.go:17-19, 870-878`). Nothing marks the cut.

A client can pad the start of a command or batch: harmless documents first in `deletes`/`updates`, or a long harmless statement first in a T-SQL batch. The part that fired the hold then sits past 8 KB, and the approver sees only harmless text. A careful approver might refuse anything long, but the UI gives no sign that there is more.

## Proposal

1. Record on the query row that its text was cut. Either reuse an existing flag if the `queries` model has one (see To verify), or add a boolean `sql_text_truncated`, set wherever `TruncateOnRune(…, maxSQLTextLen)` actually cuts (MongoDB, SQL Server, and any other proxy with the same cap).
2. Surface it wherever a human decides:
   - the approvals page and the query detail page show "statement truncated to 8 KB: the full text was matched but is not shown";
   - the Slack escalation (`DBB_APPROVAL_SLACK_SQL`) says the same;
   - the pending stream event carries the flag.
3. Optional: show the approver the excerpt around the first pattern match, so the part that triggered the hold is always visible.

## Tests

- `internal/proxy/mongodb`: a `delete` whose matching entry sits past 8 KB is held (already true) and its hold row has the truncation flag set. Fails before the fix.
- `internal/proxy/mssql`: same for a batch padded past 8 KB.
- Positive control: a short held statement has the flag unset.
- Front: the approvals list renders the truncation notice when the flag is set and not otherwise.

## To verify

- Whether `store.Query` already has a truncation flag for `sql_text` (it has one for result rows, `results_truncated`).
