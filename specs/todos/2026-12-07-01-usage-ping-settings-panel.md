# Show the usage ping on the Settings page

## Goal

An admin sees, on the Settings page, whether the anonymous usage ping is on
(and why not), when the next one goes, how the last one went, and the exact
JSON it sends, with a pointer to the opt-out variable.

## Why

The backend shipped with `GET /api/v1/instance/usage` only. Operators who never
read the docs or the startup log do not know the ping exists. Showing the
payload where they already manage the instance is the transparency half of an
on-by-default ping.

## Implementation

- `front/`: a read-only "Usage ping" card on the Settings route, admin only,
  fed by `GET /api/v1/instance/usage` (regenerate the API client from
  `internal/api/openapi.yml`). Status line (`enabled`, `disabled_reason`,
  `next_ping_at`, `last_sent_at`, `last_status`), the payload in a collapsible
  code block, and the opt-out variable `DBB_I_USE_BUT_DONT_WANT_TO_HELP` with a
  link to `https://dbbat.com/docs/configuration/usage-ping`. No toggle: opting
  out stays an environment decision.
- Read `front/CLAUDE.md` and the design reference page first.
- E2E: the card renders for `admin` in test mode with `enabled: false`,
  `disabled_reason: run_mode`, and is absent for `viewer`.
