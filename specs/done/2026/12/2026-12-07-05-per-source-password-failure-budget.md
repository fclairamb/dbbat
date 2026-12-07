---
model: opus
effort: medium
pr: batch
automerge: false
---

# Password spraying: the per-source limit covers two API routes out of every door that checks a dbbat password

## Problem

Found by the security scan of 2026-12-07 (finding L1). Severity: Low. Anyone who can reach the API or a proxy listener can trigger it, without credentials.

The 2026-10-30 scan (L6) noted there was no per-IP limit on `/auth/login`. The fix put `PreAuthMiddleware`, the anonymous per-IP request limiter (`internal/api/ratelimit.go:284-319`), on `POST /auth/login` and `PUT /auth/password` (`internal/api/server.go:347-356`). The comment says why: "IP rate limited against spraying across many usernames from one source". Every other place that verifies a dbbat password only has the per-(username, source IP) backoff and the per-username ceiling of `cache.AuthFailureTracker` (`internal/cache/auth_failures.go:129, 202`). Both reset for every new username, so one source can try one or two passwords against every account without ever being slowed down:

- `PUT /api/v1/users/:uid/password` (`internal/api/server.go:409`, `handleChangePassword` in `internal/api/auth.go:267-325`). It takes the username and current password in the body, is unauthenticated at the middleware layer, and is registered without `PreAuthMiddleware`.
- HTTP Basic Auth on every authenticated route (`handleBasicAuth`, `internal/api/middleware.go:82-110`). The authenticated group runs `authMiddleware` and then only the *post*-auth limiter (`server.go:416-420`).
- The PostgreSQL, MySQL, SQL Server and MongoDB listeners, through `shared.LoginThrottle` (`internal/proxy/shared/loginthrottle.go`), which wraps the same per-(username, IP) tracker.

So the per-source spraying limit on `/auth/login` doesn't protect anything: the same guesses go through any of the routes above. Each guess against an existing account also costs a full Argon2id verification.

## Proposal

1. Add a per-source **failure** budget to `cache.AuthFailureTracker`: failed password checks counted per source IP across all usernames over a sliding window, refused (before the hash check) once over a threshold. Count failures, not requests, so a legitimate API client using Basic Auth correctly is never slowed down. Make the threshold and window constants next to the existing ones (`auth_failures.go:50-67`), roughly in line with `PreAuthMiddleware`'s anonymous limit (10/min).
2. Check it inside `CheckRateLimit` (or a sibling the callers already reach), so every door gets it without new wiring: `checkAuthThrottle` (`internal/api/middleware.go:248-260`) covers `/auth/login`, `PUT /auth/password`, `PUT /users/:uid/password` and Basic Auth, and `LoginThrottle.Allow` covers the four proxy listeners. API-key logins stay exempt, as today.
3. Optionally also put `PreAuthMiddleware` on `PUT /users/:uid/password` (`server.go:409`) for consistency with its two siblings. It is the only unauthenticated, password-checking route without it.
4. `DBB_TRUSTED_PROXIES` already governs `ClientIP()`, and the proxy listeners use the socket peer, so no new trust decision is needed. Test mode keeps skipping enforcement, as `checkAuthThrottle` does today.

## Tests

- `internal/cache/auth_failures_test.go`: N failures from one IP across N distinct usernames put that IP in backoff for a fresh username; a different IP is unaffected; a success does not reset another username's count. Fails before the fix (each new username is allowed).
- `internal/api` handler tests: spraying distinct usernames from one IP through `PUT /users/:uid/password` and through Basic Auth on an authenticated route gets a 429 after the budget. Fails before the fix (401 every time).
- `internal/proxy/postgresql/login_throttle_test.go`: the same through the PostgreSQL listener.
- Positive control: a correct password after a burst of failures from **another** IP still logs in; a Basic Auth client making many successful calls from one IP is never throttled.
