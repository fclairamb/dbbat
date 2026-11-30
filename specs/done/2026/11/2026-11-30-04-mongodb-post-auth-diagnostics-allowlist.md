---
model: opus
effort: medium
pr: batch
automerge: false
---

# MongoDB: the post-auth diagnostics allowlist forwards re-authentication and server-wide log reads to the upstream

## Problem

Found by the security scan of 2026-11-30 (finding L2). Severity: Low. Any user with a MongoDB grant can trigger it, `read_only` included, because diagnostics are allowed under every grant.

`mongoDiagnosticCommands` (`internal/proxy/shared/validation.go:1022-1029`) is "always allowed post-auth", on the granted database and on `admin`, and the commands are forwarded verbatim to the upstream connection dbbat authenticated with its stored credentials. Two entries go beyond the client's own driver chatter:

- **`saslStart` / `saslContinue`.** After dbbat's login, the client's session is already authenticated, and these never need to reach the upstream. Forwarded, they let a user run SCRAM or PLAIN exchanges against *upstream* accounts through the proxy, with no throttle (dbbat's login throttle protects dbbat accounts only). That is an online guessing oracle for upstream credentials. On servers that still accept a second authentication on one connection, it would also let the session act as another upstream user. `buildSQLText` logs the PLAIN payload, attempted password included, in `queries`.
- **`getLog`** (and `getParameter` with `allParameters`, `hostInfo`). `getLog: "global"` returns mongod's recent log ring: slow-query lines and command shapes for every database and every client, not only the grant's. That is the cross-database disclosure the `$db` policy otherwise refuses. It needs the stored login to hold the `getLog` cluster action, which a broad service account often does.

## Proposal

1. After authentication, answer `saslStart` / `saslContinue` locally with an error (the session is authenticated; re-authentication through the proxy is not supported), and never forward them. Keep the pre-auth handling (`internal/proxy/mongodb/scram_server.go`) unchanged.
2. Restrict `getLog` to `startupWarnings` (what mongosh asks for on connect), and refuse every other value. Decide `getParameter` / `hostInfo` with the Open question below.
3. Update the allowlist comment and `docs/mongodb.md` ("Command Classification & Enforcement").

## Tests

- `internal/proxy/shared` validation tests: a post-auth `saslStart` is refused (fails today), and so is `getLog: "global"` (fails today). `getLog: "startupWarnings"` is allowed (positive control).
- `internal/proxy/mongodb`: a post-auth `saslStart` is answered by dbbat and nothing reaches the fake upstream.
- mongosh connect smoke (integration suite): still connects and runs `db.version()`.

## To verify

- What mongosh, Compass and the Go/Node/Java drivers actually send post-auth (`hello` with `saslSupportedMechs`, `getLog`, `getParameter` with `featureCompatibilityVersion`), so the narrowed allowlist does not break a client. `testdata/` captures and the integration logs are the source.

## Open questions

- `getParameter` / `hostInfo`: keep (drivers and tools ask for them) or narrow `getParameter` to an allowlist of parameter names? Recommended: narrow `getParameter` to the names the recorded clients send, keep `hostInfo`.

## Resolved open questions

- Narrow `getParameter` to an allowlist of the parameter names the recorded clients send; keep `hostInfo`. (autopilot: recommended answer)

## Verification notes (real clients)

- mongosh 7 (the `mongo:7` image's own binary, run in docker against the proxy under a read_only grant, PLAIN over TLS) connects and `db.version()` returns 7.0.48. Covered by `TestIntegration_Mongosh_ReadOnly` (skipped without docker).
- Commands recorded for that session: `hello`/`ping`, `buildInfo` ($db admin), `endSessions`, plus two probes that dbbat refuses and mongosh swallows: `getParameter: "foo"` (a deliberately unknown name) and an `aggregate` on `admin.atlascli` (atlas-local detection, refused by the `$db` policy). No allowlist name was missing; `featureCompatibilityVersion`, `authenticationMechanisms`, `enableTestCommands` and `getLog: startupWarnings` are unchanged (this non-interactive `--eval` run did not issue `getLog`; the interactive shell does and it is covered by `TestIntegration_ConnectDiagnostics`).
- Still unverified: Compass and the Java driver could not be run here.
