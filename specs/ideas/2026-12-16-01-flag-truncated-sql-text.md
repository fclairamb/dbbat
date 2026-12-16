# Flag a `sql_text` that was cut at the storage limit

## Goal

A `queries` row whose statement text was truncated before it was stored says so, so a reader
never takes a prefix for the statement.

## Why

Found while specifying `specs/done/2026/12/2026-12-16-01-mark-opaque-dynamic-sql-in-queries.md`.

SQL Server and MongoDB bound the stored text at 8 KB (`maxSQLTextLen` in
`internal/proxy/mssql/intercept.go` and `internal/proxy/mongodb/result.go`,
`shared.TruncateOnRune`). The grant controls and the approval patterns run on the full text, so
nothing is bypassed, but the row is cut silently: 8 KB of padding followed by a statement leaves
a row that shows only the padding, and nothing on it says there was more. The `.pcapng` capture
has the rest only when dumps are on and the session is under `DBB_DUMP_MAX_SIZE`.

Oracle already has the same need and solved it in band: a statement dbbat could only read part
of is stored with `partialStatementNote` appended as a SQL comment
(`internal/proxy/oracle/intercept.go`).

Parked in `ideas/` because the shape is an open choice.

## Implementation

Options to decide between:

- A `sql_text_truncated BOOLEAN NOT NULL DEFAULT FALSE` column, set by the two proxies that cut,
  shown as a badge like `results_truncated`. Sealing it in the query chain follows the rule the
  `dynamic_sql` marker set (written to the payload only when true).
- The Oracle approach on the other two protocols: append a SQL comment to the stored text. No
  migration and sealed for free, but it changes the recorded text and cannot be filtered on
  without a scan.
- Also store the full length (`sql_text_bytes`), which says how much is missing.

Whichever is chosen, consider whether Oracle's in-band note should move to the same mechanism.
