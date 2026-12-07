---
model: opus
effort: medium
pr: batch
automerge: false
---

# Query chain: a deleted prefix passes `audit verify --queries` even when no retention window can explain it

## Problem

Found by the security scan of 2026-12-07 (finding M2). Severity: Medium. Who can trigger it: anyone with write access to the dbbat store's PostgreSQL, which is exactly the actor the HMAC chain is meant to catch (`internal/store/chain.go`, package comment). No dbbat role and no chain key are needed.

`VerifyQueryChain` treats a chain whose first surviving statement has `chain_seq > 1` as "retention reaped the oldest statements". It sets `TruncatedPrefix`, adopts the first survivor's own `prev_mac` without checking it against anything, and resumes the walk from there (`internal/store/chain_verify.go:500-508`). `QueryChainsResult.OK()` only looks at `Break` (`chain_verify.go:147`), so `dbbat audit verify --queries` exits 0 and `GET /api/v1/audit/verify/queries` answers verified. The prefix shows up only as the `chains_with_retention_truncated_prefix` counter (`main.go:1878`), which the tool itself labels as normal retention.

That excuse is never checked against retention. The sibling case, a chain emptied entirely, is: `checkEmptiedChain` (`chain_verify.go:940-966`) excuses it only when `statementsPastWindow(conn, DeleteWindowForConnection(...))` holds, i.e. a retention window applies to the session's server **and** the session connected before its cutoff, and reports a break otherwise ("no retention window applies to this session's server, so nothing legitimately deletes statements"). The partial case has no such check.

So with `DBB_RETENTION_QUERIES_DELETE_AFTER` unset (the default: nothing legitimately deletes statements), deleting the first N statements of any session, typically the most telling ones, passes every walk. The survivors still chain, the head stamp still seals the unchanged head, and the sealed `connection.closed` copy still matches. Deleting from the middle or the end is caught, so the prefix is the one gap.

## Proposal

1. In `VerifyQueryChain` (`chain_verify.go:467-551`), when the first survivor's `chain_seq > 1`, load the session's `connected_at` and `database_id` (the connection row is already read by `checkStampedHead`, `chain_verify.go:699-707`, add `database_id` to its column list and read it once for both uses) and excuse the gap only if `statementsPastWindow(conn, DeleteWindowForConnection(ctx, conn.DatabaseID))` holds. Otherwise record a break: "the session's first N statements are missing and no retention window can have reaped them". Keep `TruncatedPrefix` and its counter for the excused case.
2. A connection row that no longer exists (retention of the whole session) keeps today's behaviour for the emptied case; for the prefix case it cannot happen (the cascade deletes the statements too).
3. Apply the same rule wherever the per-connection walk is reused (`VerifyQueryChains`, `chain_verify.go:386-425`, and the REST handler in `internal/api/audit_verify.go`), so the CLI and the API agree.
4. Update `docs/audit-chain.md` (the truncated-prefix paragraph) and the `CLAUDE.md` security paragraph, which today say a truncated prefix is excused without qualification.
5. Document the residual: `connected_at` is unchained, so an attacker who can delete statements can also backdate it to buy the excuse where a retention window exists. The `connection.opened` audit entry carries the real `connected_at`; the same caveat is already written on `checkEmptiedChain` (`chain_verify.go:932-939`).

## Tests

- `internal/store/chain_test.go`, new `TestQueryChainPrefixDeletedWithoutRetentionIsABreak`: create a 4-statement session, close it, delete the first two statements directly, verify with no retention configured. Expect `Break != nil` and `OK() == false`. Fails before the fix (prefix reported as truncated, verified).
- Same with a retention window configured but the session connected after its cutoff: break.
- Positive control: with a retention window, a session whose `connected_at` is before the cutoff and whose oldest statements were removed by `CleanupOldQueryRows` still verifies, with `TruncatedPrefix` set.
- The existing `TestQueryChainStampSurvivesRetentionTruncatingThePrefix` (`chain_test.go:944`) and `TestQueryChainRetentionPrefixIsNotABreak` (`chain_test.go:1010`) delete or age statements without configuring retention or ageing `connected_at`. Update their fixtures (configure the store's retention, age `connected_at` before the cutoff) rather than their expectations.
