---
model: opus
effort: medium
pr: batch
automerge: false
---

# MongoDB: a `$db` equal to the dbbat server alias passes the check and reaches the upstream database of that name

## Problem

Found by the security scan of 2026-11-30 (finding L1). Severity: Low. Any user with a MongoDB grant can trigger it, but it only matters when the server row's dbbat `Name` differs from its `DatabaseName` and the upstream login can reach a database named like the alias.

`mongoDBAllowed` accepts a command whose `$db` is either the row's upstream `DatabaseName` or its dbbat `Name` (`internal/proxy/shared/validation.go:1428`, documented at `docs/mongodb.md:239`). Pipeline stage targets (`$out`/`$merge` `db`) go through the same function. But the forwarded command keeps the client's `$db` verbatim: `prepareForwarded` (`internal/proxy/mongodb/intercept.go:307`) only touches `maxTimeMS` and `comment`.

So with a row `Name = orders`, `DatabaseName = orders_prod`, a user granted that row can send `find`, `insert`, `$merge` … with `$db: "orders"`. dbbat allows it, and mongod runs it against the database `orders`, which the grant never named, using the row's stored credentials. With no such database, the user can create one. Every row is logged against the granted entry, so the log misattributes it too.

## Proposal

1. In `prepareForwarded`, when the command's `$db` equals `db.Name` and differs from `db.DatabaseName`, rewrite it to `db.DatabaseName`. Do the same for a stage target `db` equal to the alias. Clients that address the alias keep working, and they reach the database the row names.
2. Alternatively, accept only `DatabaseName` for `$db` and keep the alias for target resolution (`authSource`) alone. That is a breaking change for clients that put the alias in the URI path. Prefer step 1 (see Open questions).
3. Update `docs/mongodb.md` ("`$db` enforcement").

## Tests

- `internal/proxy/mongodb`: a session on a row with `Name != DatabaseName`, a `find` with `$db = Name`. The forwarded bytes must carry `$db = DatabaseName`. Fails today (the alias is forwarded).
- A `$merge` stage with `db: <Name>` → forwarded as `DatabaseName`.
- Positive control: `$db = DatabaseName` is forwarded byte-identical; `$db = admin` for a diagnostic is unchanged; another database is still refused.

## Open questions

- Rewrite the alias (keeps clients working) or refuse it (stricter, breaks clients)? Recommended: rewrite.

## Resolved open questions

- Rewrite the alias to the configured upstream database (keeps clients working); do not refuse it. (autopilot: recommended answer)
