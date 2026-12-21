---
model: opus
effort: medium
pr: batch
automerge: false
---

# Removing the connector role does not end the sessions the account already has open

## Problem

Found by the security scan of 2026-12-21 (finding L1). Low: an account whose `connector` role an admin removes (or a directory role sync strips) keeps every proxy session it already has open.

`2e58f4b` made the `connector` role the "durable off switch" for proxy access: `shared.RequireConnector` (`internal/proxy/shared/connector.go:25-31`) is checked by all five front-ends at authentication, before target resolution. The motivating incident was an agent holding a production replica under load. But the check runs only when a session opens. Nothing touches a session that is already live when the role goes:

- `handleUpdateUser` (`internal/api/users.go:231`) and the OIDC role sync (`internal/api/oauth_roles.go:292`) only write `users.roles` (`internal/store/users.go:119-120`). Neither signals a session.
- The cross-replica termination poll, `Store.PendingTerminations` (`internal/store/connection_terminate.go:121-160`), has two arms: an explicit terminate request, and a revoked grant. Neither looks at the account's roles.

So a client that holds its connection open, like a pooled driver or a long-running agent, keeps querying for as long as it likes after the admin has "turned the account off". The admin must also find and terminate each live connection by hand (`POST /connections/{uid}/terminate`), on every replica's sessions. The grant controls, quotas and logging all still apply to those sessions, so this is an incomplete off switch, not a control bypass.

## Proposal

1. Add a third arm to `PendingTerminations`: the live sessions of this run whose user no longer holds `connector` (`JOIN users u ON u.uid = c.user_id … AND NOT ('connector' = ANY(u.roles))`), or whose user row is gone. Use a new termination reason, `connector_role_removed`, added to `store.ValidTerminationReasons` (`internal/store/connection_audit.go:95-129`), the migration's check constraint if there is one, the OpenAPI enum and the UI label. The 2 s poll then ends them on every replica, through the existing `SessionHandle` → `LimitGuard` → `onLimitViolation` path, with the `connection.terminated` audit entry and the stream event.
2. When the API replica owns some of those sessions, signal them right away as `handleTerminateConnection` does, so the local case is instant. Optional: the poll alone gives at most a 2 s lag.
3. Decide whether `DBB_SLACK_NOTIFY_TERMINATIONS` posts for this reason. Recommended: no, like `grant_revoked`, since a human already decided it.
4. Document it in `docs/api.md` (role table) and in the CLAUDE.md termination-reason list.

## Tests

- `internal/store` (`connection_terminate_test.go`): a live connection whose user loses `connector` is returned by `PendingTerminations` with reason `connector_role_removed`. Fails before the fix.
- Positive controls:
  - a live connection whose user keeps `connector` (with other roles changed) is not returned;
  - a closed connection whose user lost the role is not returned;
  - a connection of another run is not returned.
- One proxy-level test (SQL Server's `newAuthFixture`, as in `TestSessionRejectsAUserWithoutTheConnectorRole`, `internal/proxy/mssql/auth_test.go`): an established session is torn down after `UpdateUser` strips the role and one poll tick, and the connection row carries the new reason.

## Open questions

- Should an MCP call in flight for that user get a specific error? Recommended: no. It dials the proxy, so it gets the same termination as any client.
