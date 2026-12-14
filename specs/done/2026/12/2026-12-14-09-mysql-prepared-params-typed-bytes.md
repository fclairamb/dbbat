---
model: opus
effort: low
pr: batch
automerge: false
---

# MySQL: prepared-statement parameters are recorded as Go struct dumps

## Problem

Found by the security scan of 2026-12-14 (finding L6). Low: an audit-integrity gap that every MySQL grant holder running prepared statements hits (most JDBC and connector clients do), no attacker needed.

`stringifyArgs` (`internal/proxy/mysql/intercept.go:646-663`) records each `COM_STMT_EXECUTE` argument with `fmt.Sprintf("%v", a)`. go-mysql v1.17.0 hands every length-encoded parameter (VARCHAR, TEXT, BLOB, DECIMAL, DATE, DATETIME, TIMESTAMP, …) to the handler as a `mysql.TypedBytes{Type, Bytes}` (`go-mysql@v1.17.0/mysql/typed_bytes.go`). That type has no `String()` method, so `queries.parameters` stores text like `{253 [104 101 108 108 111]}` instead of `hello`.

The record of what a statement ran with is unreadable for exactly the parameter types that matter (identifiers, names, dates), and a large blob is stored as a decimal byte array about 4× its size. Numbers decode correctly.

## Proposal

1. In `stringifyArgs`, handle `mysql.TypedBytes` explicitly. Text types render as the string. Binary types (`BLOB`, `BINARY`, `VARBINARY`, `GEOMETRY`) use the same `$bytes`-style rendering the row capture uses. Temporal and decimal types render their textual wire form. Reuse `jsonBytesValue` (`internal/proxy/mysql/result.go:155`) or the helper it calls, so parameters and rows agree.
2. Apply the existing per-value size cap of captured values to parameters, so a large blob is truncated the way a large column value is.
3. Update the comment above `stringifyArgs`: the "Phase 2" limitation it describes is the bug.

## Tests

- `internal/proxy/mysql/intercept_test.go`: `stringifyArgs` given a `TypedBytes` of type VARCHAR with `hello` records `hello`. A BLOB records the bytes rendering. A DATETIME records its textual form. Fails before the fix.
- Positive control: `int64`, `float64`, `nil` and `string` arguments are recorded as today.
