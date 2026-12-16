# Show the dynamic-SQL marker in the live feed and to approvers

## Goal

The `dynamic_sql = 'opaque'` marker, today shown on the `/queries` list and on a query's own page,
also shows where a human looks at a statement *as it happens*: the connection page's live feed
(`ConnectionQueryFeed`) and the approval-hold surfaces (the pending-approvals table on a
connection page, `GET /api/v1/queries/pending` consumers, and the Slack escalation).

## Why

Found while implementing `specs/done/2026/12/2026-12-16-01-mark-opaque-dynamic-sql-in-queries.md`,
which scoped the UI to the list and detail pages.

The data is already there: both stream publishers (`shared.StreamPublisher.Query`,
`ApprovalGate.publishPending`, and `republish` in `internal/api/stream.go`) carry
`dynamic_sql` when set, `front/src/hooks/use-event-stream.ts` types it, and the pending rows are
whole `store.Query` models that carry the field. Nothing renders it.

The approver is the reader who needs it most: a held `EXEC(@v)` reads as harmless text whose
real payload dbbat never saw, and the approver is deciding on exactly that text.

Parked in `ideas/` because the Slack half is a content decision (one more line in an escalation
message, which `DBB_APPROVAL_SLACK_SQL` already governs), and the feed's row layout is dense.

## Implementation

- `front/src/components/shared/ConnectionQueryFeed.tsx`: fold `dynamic_sql` from REST rows and
  stream events into the feed row (with the same `keep()` rule as `approvalStatus`), render
  `DynamicSQLBadge` under the statement.
- Pending-approval rows on the connection page: the same badge.
- Slack (`internal/notify` approval escalation): an optional "dbbat could not read the SQL this
  statement builds at run time" line when `ApprovalHoldInfo` carries the marker; add
  `DynamicSQL *string` to `shared.ApprovalHoldInfo`, filled from `HoldRequest.DynamicSQL`.
- E2E: extend `front/e2e/dynamic-sql-marker.spec.ts` with a mocked stream event
  (`routeWebSocket`, as `approvals.spec.ts` does).
