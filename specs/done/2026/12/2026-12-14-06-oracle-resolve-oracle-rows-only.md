---
model: opus
effort: low
pr: batch
automerge: false
---

# The Oracle listener resolves and dials non-Oracle server rows before authentication

## Problem

Found by the security scan of 2026-12-14 (finding L3). Low: an unauthenticated client of the Oracle listener.

`resolveDatabase` looks up the connect descriptor's `SERVICE_NAME` with `s.store.GetServerByName` (`internal/proxy/oracle/session.go:996`). That query excludes only the `ssh` and `kubernetes` tunnel rows (`internal/store/servers.go:342-357`), not the protocol. `Run` then dials the row's upstream and relays the client's negotiation packets to it before any authentication (`relayPreAuthNegotiation`, `session.go:512-527`). So naming a PostgreSQL, MySQL, MongoDB or SQL Server row makes dbbat open a connection to that row's host and port, through its tunnel if it has one, and relay attacker-chosen TNS bytes to it.

No stored credential is sent at that stage, so this is a reachability probe and a byte relay to registered internal targets, not an authentication bypass. But every other listener resolves only rows of its own protocol (the `ProtocolAccepted` predicate of `shared.ResolveTarget`, `internal/proxy/shared/target.go:68-75`), and the Oracle fallback by upstream service name already filters on `protocol = 'oracle'` (`ListServersByOracleServiceName`, `session.go:1007`).

## Proposal

1. In `resolveDatabase`, accept the row from `GetServerByName` only when `db.Protocol == store.ProtocolOracle`. Otherwise fall through to the service-name fallback, as for an unknown name, so the answer stays `ORA-12514`.
2. Check whether `ResolveTarget` can serve the Oracle front-end with `ProtocolAccepted: oracle-only`, so the rule lives in one place; if the Oracle-specific disambiguation (`disambiguateDatabase`) makes that awkward, keep step 1.

## Tests

- `internal/proxy/oracle` session tests: a connect descriptor naming a PostgreSQL row is refused with `ORA-12514` and dials nothing (assert on the test dialer). Fails before the fix.
- Positive control: a connect descriptor naming an Oracle row resolves and relays as today, and the raw upstream service-name fallback still works.
