---
model: opus
effort: high
pr: own
automerge: false
---

# Two-level access approval: server and server group both validate a grant request

## Goal

When a server **and** one of its server groups both name access approvers, a
grant request for that server needs **one approval from each level** before the
grant is issued. Today the server's list replaces the group's.

"Connection level" in the original ask means a `servers` row (one database
target), not a live session. What gets approved is still a grant request.

## Why

`access_approver_user_group_uids` exists on both `servers` and `server_groups`
(`specs/done/2026/08/2026-08-12-06-two-approver-kinds-on-servers-and-server-groups.md`),
resolved as a fallback chain in `store.ResolveServerApproverGroupsByServers`:
the server's list, else the union of its groups' lists, else admins.

The two lists answer to two different owners:

- the **server group** list protects the fleet from an ops perspective;
- the **server** list is where the team that maintains the application behind
  that connection gets its say.

With a fallback chain these are mutually exclusive. An app team that names
itself on its server cuts the ops approvers on the group out of that server's
requests; a server that names nobody gives the app team no say at all. Both
validations should hold when both are configured.

## Behaviour

A **level** is *required* when it names at least one approver group:

- level `server`: the server's own `access_approver_user_group_uids`;
- level `server_group`: the union of that list over every server group the
  server currently belongs to. Several groups are **one** level; one approval
  from the union satisfies it, as today.

| Server names approvers | Its groups name approvers | Approvals needed | Change |
| --- | --- | --- | --- |
| no | no | one admin | none |
| yes | no | one server approver | none |
| no | yes | one server group approver | none |
| yes | yes | one server approver **and** one server group approver | new |

Rules:

1. Required levels are resolved **live**, inside the decision transaction, like
   the approver lists already are. No snapshot at filing time.
2. An approve call records an approval for **every outstanding required level
   the caller belongs to**. A user listed at both levels satisfies both in one
   call.
3. An **admin** approve records every outstanding required level, with role
   `admin`. Admins keep their ability to approve their own request.
4. While a required level is outstanding the request stays `pending`. When the
   last one is recorded, the same transaction materializes the grant and flips
   the request to `approved`, exactly as `approveGrantRequestTx` does today
   (live definition, store clock, server-group binding).
5. A **deny** by an approver of any required level, or by an admin, flips the
   request to `denied` at once. Recorded approvals are kept.
6. The levels are unordered.
7. Non-admin self-approval stays refused on every path, at every level.
8. The requester may cancel while `pending`, partial approvals included.
9. `auto_approve` definitions keep skipping approval entirely, at both levels.
10. **Query holds are out of scope.** `ApproverKindQuery` keeps the fallback
    chain (definition, then server, then server groups, then admins). The two
    kinds now combine differently; the docs must say so.
11. Direct admin grants (`POST /grants`) are untouched.

### Live lists and pending requests

Approver lists and group membership are live; recorded approvals are facts.

- A level **gains** approvers while a request is pending: it becomes required,
  even if the other level already approved.
- A level **loses** all its approvers (list emptied, server removed from the
  group, group deleted) while a request waits on it: the level is no longer
  required. If at least one level is still required and all required levels
  are approved, **the edit completes the request in the same transaction**
  (grant issued, `decided_by` = the last recorded approver, audit entry naming
  the edit as the cause).
- If **no** level is required any more, the request falls back to admins. A
  recorded approval for a level that no longer exists never completes it.
- A list change after the grant is issued has no effect on that grant.
- An approver leaving their user group after approving: the approval stands.

## Implementation

### Migration

`internal/migrations/sql/`, up and down:

```sql
CREATE TABLE grant_request_approvals (
    uid               UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    grant_request_uid UUID NOT NULL REFERENCES grant_requests(uid) ON DELETE CASCADE,
    level             TEXT NOT NULL CHECK (level IN ('server', 'server_group')),
    approved_by       UUID NOT NULL REFERENCES users(uid),
    approver_role     TEXT NOT NULL CHECK (approver_role IN
                        ('server_approver', 'server_group_approver', 'admin')),
    approved_at       TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    UNIQUE (grant_request_uid, level)
);
```

Give `approved_by` the same delete behaviour as `grant_requests.decided_by`
(check its constraint and mirror it). No existing row is rewritten, and
`grant_requests.status` keeps its `CHECK`: a partially approved request is
still `pending`.

### Store (`internal/store`)

- `server_approvers.go`: add a levelled resolution for the access kind,
  returning per server the server's own list and the groups' union **kept
  apart**. Build it on the two queries `ResolveServerApproverGroupsByServers`
  already runs, so there is still one implementation of the lookup; the flat
  fallback answer stays for `ApproverKindQuery`. For the access kind, "who may
  act on this server's requests" (listing, notifications, the subscribe gate)
  becomes the union of both levels.
- `grant_requests.go`: `approveGrantRequestTx` takes the caller's user groups
  and admin flag, locks the request, resolves the required levels in the
  transaction, inserts the approval rows the caller is entitled to, and only
  materializes the grant when nothing required is outstanding. Return whether
  the request completed. A caller with no outstanding level to approve gets a
  distinct error (maps to 409). `AutoApproveGrantRequest` is unchanged.
- A store function that completes the pending requests an approver-list or
  membership edit leaves fully approved, and a read-only counterpart that
  returns what an edit *would* complete, for the UI warning. Call the former
  from the server update, server-group update, member add/remove and
  server-group delete paths, inside their transaction.
- Attach the approval rows to requests on the read paths, batched for
  listings (same discipline as the existing page-wide approver prefetch).

### API (`internal/api`)

- `POST /grant-requests/{uid}/approve`: `200` with the request still `pending`
  after a partial approval, or `approved` with the grant on completion; `409`
  when the caller's levels are already approved and another is outstanding.
- `POST /grant-requests/{uid}/deny`: unchanged; any required level's approver.
- `mayDecideGrantRequestWith`, `authorizeGrantRequestDecision`,
  `approverHatForRequestWith`, `listGrantRequestsForNonAdmin`,
  `isApproverSomewhere`: use the levelled resolution. The non-admin listing
  returns pending requests where the caller is an approver at any required
  level, including the ones now waiting on the other level.
- Responses gain, per request:
  - `approval_levels`: the required levels, each with `level`,
    `approver_user_group_uids`, and `approved_by` / `approver_role` /
    `approved_at` when recorded;
  - `approver_levels`: the levels the caller can still approve.
  - `approver_role` gains `server_group_approver`; `server_approver` now means
    the server's own list only.
- `PUT /servers/{uid}`, `PATCH /server-groups/{uid}` and the membership
  endpoints: report how many pending requests the edit completed.
  `GET /servers/{uid}/references` (and the server-group equivalent used for the
  blast-radius warning) reports what a pending edit would complete.
- Audit: `grant_request.level_approved` (level, role, source) per recorded
  level; `grant_request.approved` unchanged; completions caused by an edit
  carry `via: approver_list_change`.
- Stream: emit an update on the pending-requests topic after a partial
  approval so badges and lists refresh.
- `openapi.yml`: the new fields, the new 409, and the access-approver
  descriptions rewritten from "fallback" to "required in addition".

### Slack (`internal/notify`, `slack_interactions.go`, socket mode)

- The pending message lists one line per required level with its approvers
  mentioned. After a partial approval, `chat.update` the message to show the
  approved level, and post a thread reply mentioning only the approvers still
  needed. Never `chat.update` a renewal-thread root (existing rule).
- Approve/Deny clicks go through the same store path on both transports. A
  click from somebody with no outstanding level gets the ephemeral refusal.

### Frontend (`front/`)

Read `/app/design-reference` first. Mockups:
https://claude.ai/artifact/PXbqQ5SbpSbTEd34ge2tRE

- `routes/_authenticated/grant-requests/index.tsx`: an **Approvals** column,
  one line per required level (approved by whom and when, or waiting). The
  "You decide as" badge gains "server group approver". Approve is hidden, with
  "Waiting for <group>", once the caller's own levels are recorded; Deny stays.
  The request dialog's "An admin will approve or deny" copy becomes accurate.
- `components/shared/ApproverGroupPickers.tsx`: access-approver copy says the
  list is required **in addition to** the other level; query-approver copy is
  unchanged.
- Server edit page: a read-only "a grant request for this server needs one
  approval from each line" box naming the groups and where each comes from.
- Server group edit page: a table of what each member server needs.
- Both edit pages: a confirmation naming the pending requests the save would
  complete, before saving.
- Regenerate `front/src/api/schema.ts`.

### Tests

- Resolver: the four configurations, multi-group union, server in groups of
  which only some name approvers.
- Approve transaction: partial then complete in either order; one user in both
  levels; admin; non-admin self-approval refused at each level; double click
  and two concurrent approvers of one level; deny after a partial approval;
  cancel after a partial approval; definition edited or deactivated between
  the two approvals.
- Live edits: level added while pending; level removed completes; both removed
  falls back to admins and does not complete; server leaves the group.
- API: response fields, the 409, the non-admin listing, both Slack transports.
- Playwright: the Approvals column and the partial-approval flow.

## Documentation

Same PR:

- `website/docs/features/grant-requests.md` and `access-control.md`: replace
  the fallback wording for access approvers; state that query approvers keep
  the fallback chain.
- `CLAUDE.md` Access Control: same, and note that an approver-list or
  membership edit can now complete a pending request.
- Changelog: **behaviour change** for instances where a server and one of its
  groups both name access approvers. The group's approvers, ignored for that
  server until now, become required. Title the PR so release-please surfaces
  it.

## Decisions taken

These follow the design pass's recommendations. Revisit before implementing if
the owner says otherwise.

1. The rule changes on every instance; there is no switch keeping the override.
2. An admin's approval covers every outstanding level.
3. One person listed at both levels satisfies both; two distinct people are not
   required.
4. `auto_approve` definitions keep skipping approval. A per-server "always
   require approval" flag is a possible follow-up.
5. Query holds keep the fallback chain.
6. An edit that removes the last outstanding level completes the request, with
   a warning before saving.

## Out of scope

- Letting app maintainers edit their server's approver list (stays admin-only).
- A timeout on partially approved requests.
- Ordering the levels.
