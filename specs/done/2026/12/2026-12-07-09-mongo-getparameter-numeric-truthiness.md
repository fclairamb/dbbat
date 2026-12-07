---
model: opus
effort: low
pr: batch
automerge: false
---

# MongoDB: `getParameter` with `allParameters: 0.5` reads every server parameter

## Problem

Found by the security scan of 2026-12-07 (finding L5). Severity: Low. Any authenticated proxy user with a MongoDB grant can trigger it: diagnostics on `admin` are allowed under every grant. It discloses server configuration (every server parameter: TLS and key file paths, LDAP and cluster-auth settings, internal tuning), not data.

The diagnostic allowlist lets `getParameter` read only named parameters and refuses `getParameter: "*"` and `{getParameter: {allParameters: true}}`, because both return every server parameter (`internal/proxy/shared/validation.go:1071`, `:1465-1507`). The `allParameters` check refuses the option unless `isFalsy` says it is off (`validation.go:1482`). `isFalsy` (`validation.go:1509-1520`) converts numbers with `AsInt64OK`, which truncates a double toward zero, so `0.5` reads as `0`, i.e. off. mongod parses `allParameters` as a boolean by BSON truthiness, where any non-zero number, doubles included, is true. A scratch test on `validateMongoGetParameter` confirms the dbbat half: `true` and `1` are refused, `0.5` is allowed. Adding one allowlisted name (for example `featureCompatibilityVersion: 1`) satisfies the "names at least one parameter" rule, so the command is forwarded.

## Proposal

1. Make `isFalsy` exact (`validation.go:1509-1520`): a boolean `false`, an integer (`int32`/`int64`) `0`, a double exactly `0.0` (and `-0.0`), and `null` are falsy; any other value present counts as set. `Decimal128` should count as set unless it is exactly zero: simplest is to refuse it, which fails closed.
2. `isFalsy` has a single caller today (`validation.go:1482`), so no other gate changes behaviour. Keep it next to `validateMongoGetParameter` and say in its comment that it mirrors mongod's truthiness and must fail closed.
3. Check whether `getParameter`'s document form takes other "read everything" switches on the supported server versions (GLM mentioned `forIncrementalFeatureRollout`), and refuse those the same way if they widen the reply. See To verify.

## Tests

- `internal/proxy/shared/validation_test.go`, next to the getParameter table (`validation_test.go:1652`): a `getParameter` document form whose `allParameters` is the double `0.5`, next to one allowlisted name, is refused, and so are `-1.5`, `1e-9` and a `Decimal128` value. Fails before the fix (0.5 and 1e-9 are allowed).
- Positive control: `allParameters: false`, `0`, `0.0` and `null` with an allowlisted name are still allowed, and `getParameter: 1` with an allowlisted name is unchanged.

## To verify

- The type mongod gives `allParameters`, and any sibling option of the `getParameter` document form, on the oldest MongoDB version dbbat supports (the IDL in `src/mongo/db/commands/parameters.idl` or `server_parameter.idl`): confirm truthiness parsing, and whether `forIncrementalFeatureRollout` widens the set of parameters returned.
