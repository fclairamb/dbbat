---
model: opus
effort: medium
pr: batch
automerge: false
---

# SQL Server: two preparing calls in one RPC message bind the wrong statement to the prepared handle

## Problem

Found by the security scan of 2026-11-30 (finding L4). Severity: Low. Any user with a SQL Server grant can trigger it. It is not a `read_only`/`block_ddl` bypass, because every statement in the message is checked before anything is prepared. It does break the query log and per-execution approval holds.

One RPC message can carry several requests. `describeRPCRequest` records the statement a handle is about to be returned for in a single `st.prepareFor` field (`internal/proxy/mssql/intercept.go:151-154`), so the **last** preparing request of the message (`preparingProcs`, `internal/proxy/mssql/rpc.go:368-370`) wins. The result accountant keeps the **first** integer `RETURNVALUE` of the response as the handle (`internal/proxy/mssql/result.go:563-566`) and binds it to that statement (`result.go:594-596`).

So a message that prepares A then B maps A's handle to B's text. Every later `sp_execute` of A's handle is logged, quota-charged and matched against approval patterns as B, while the server runs A. B's handle never enters the map. If A matches an approval pattern and B does not, the prepare message is held once, since the joined text contains A. After one approval, every execution of A runs without the per-execution hold `describeHandleRequest` (`intercept.go:200-216`) is meant to apply, and is recorded under B's text.

## Proposal

1. Pair handles with statements by position: collect one `prepareFor` per preparing request, in order, and make the accountant bind the N-th handle `RETURNVALUE` to the N-th preparing request.
2. If the response's `RETURNVALUE`s cannot be matched one-to-one to those requests, map none of them. A later `sp_execute` of an unknown handle then fails closed under a restrictive grant, as today.
3. Simpler alternative: refuse an RPC message carrying more than one preparing request, under every grant (no recorded client sends one). See Open questions.

## Tests

- `internal/proxy/mssql`: one RPC message with `sp_prepare` A then `sp_prepare` B, and a fake upstream answering handles H1 then H2. Then `sp_execute H1` must be logged as A, and `sp_execute H2` as B. Fails today: H1 is logged as B, and H2 is unknown.
- An approval pattern matching A: `sp_execute H1` is held (fails today).
- Positive control: a single `sp_prepare` / `sp_prepexec` per message keeps working (existing tests).

## Open questions

- Pair by position (step 1) or refuse multi-prepare messages (step 3)? Recommended: pair by position, falling back to refusal when the counts do not match.

## Resolved open questions

- Pair by position (step 1), falling back to refusal of the message when the counts do not match. (autopilot: recommended answer)
