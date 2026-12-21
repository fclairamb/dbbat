---
model: opus
effort: medium
pr: batch
automerge: false
---

# Device codes and login-exchange codes are stored in clear next to the secret they unlock

## Problem

Found by the security scan of 2026-12-21 (finding L2). Low: anyone with read access to dbbat's own PostgreSQL store while a device authorization or an OAuth login is in flight.

Two short-lived rows in `oauth_states` park a credential encrypted under `DBB_KEY`, and in both the capability that redeems it is stored in clear in the same row:

- **Device flow**: `CreateDeviceAuthRequest` stores the client's `device_code` verbatim as `oauth_states.state` (`internal/store/device_auth.go:82-86`). Once a user approves, the row also holds the freshly minted `dbb_` API key, AES-GCM-encrypted (`crypto.DeviceAuthAAD`). `POST /api/v1/auth/device/token` (`internal/api/device.go:147-183`, unauthenticated and deliberately not rate-limited) looks the row up by that plaintext (`PollDeviceAuthToken`, `device_auth.go:221-225`) and returns the decrypted key.
- **OAuth login exchange**: `CreateLoginExchange` stores the one-time `code` verbatim (`internal/store/oauth_exchange.go:48-53`) next to the encrypted `web_` session token. `POST /api/v1/auth/oauth/exchange` (`internal/api/oauth.go:474-510`) redeems it by plaintext (`ConsumeLoginExchange`, `oauth_exchange.go:74`).

A reader of the store copies the pending `device_code`s and polls the token endpoint: whichever poll comes first after the user approves gets the plaintext API key, and the real CLI gets `expired_token`. The same reader can redeem a login-exchange code before the browser does and get the victim's web session. dbbat itself is never asked for `DBB_KEY`, because it decrypts for whoever presents the code.

That defeats the reason the key is encrypted in that row at all. CLAUDE.md states the design goal for API keys: "a leaked store yields no usable key", with the pending device row as "the one transient exception", protected by encryption. The windows are short (`DeviceAuthTTL` 10 min, `LoginExchangeTTL` 2 min, `device_auth.go:22`, `oauth_exchange.go:24`), so a stale backup is useless. It takes live read access: a read replica, a leaked read-only role on the store, a log of the table. The theft is also visible, since the legitimate client fails.

## Proposal

1. Store a hash of the capability instead of the capability, as API keys already do. A keyed SHA-256 (HMAC under an HKDF subkey of `DBB_KEY`, like the audit-chain key) keeps the lookup a single indexed equality. Both codes are 32 random bytes, so Argon2id isn't needed and would slow the 5-second device poll.
   - Device flow: `CreateDeviceAuthRequest` writes `state = H(device_code)`; `PollDeviceAuthToken` and any other `state = ?` lookup on the device provider hash first.
   - Login exchange: the same in `CreateLoginExchange` / `ConsumeLoginExchange`.
   - Leave the OAuth authorize `state` (`oauth_states.go:43`) alone: it carries no credential.
2. Rows already pending at upgrade time expire within 10 minutes. Acceptable to let them fail rather than migrate them; say so in the changelog.
3. Update the CLAUDE.md Security paragraph to say the pending row holds neither the key nor the code in clear.

## Tests

- `internal/store` device auth tests: after `CreateDeviceAuthRequest`, the stored `state` is not the device code. `PollDeviceAuthToken` with the right code finds the row, and with the stored `state` value used as a code it does not. Fails before the fix.
- Same pair for `CreateLoginExchange` / `ConsumeLoginExchange`.
- Positive control: the end-to-end device flow test in `internal/api/device_test.go` (create → approve → poll returns the key) and the OAuth exchange test still pass unchanged.
