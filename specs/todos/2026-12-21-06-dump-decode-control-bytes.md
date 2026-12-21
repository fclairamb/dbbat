---
model: sonnet
effort: low
pr: batch
automerge: false
---

# `dbbat dump decode` prints control bytes from a capture to the operator's terminal

## Problem

Found by the security scan of 2026-12-21 (finding L3). Low: any grant holder, whose statement text lands in a capture, against the admin who later runs `dbbat dump decode` on it. A hostile upstream can do the same through result values under `--rows`.

The decoder renders every message as one line meant to be read in a terminal or pasted into a bug report. But its two text helpers only fold whitespace and escape `\` and `"`. `collapse` (`internal/dump/decode/decode.go:186-189`) uses `strings.Fields`, and `quote` (`decode.go:203-206`) a two-entry replacer. ESC (0x1B), the other C0 controls except whitespace, DEL and the C1 range all pass through untouched. They reach stdout via `writeMessages` (`decode.go:175-183`), from client statement text that is printed even without `--rows` (`postgresql_format.go:32-34`, and the MySQL, SQL Server, Oracle and MongoDB formatters, 35 call sites), and from bind and result values with `--rows`.

A user who can send statements through the proxy can embed terminal escape sequences in a statement (in a comment or a string literal). The bytes are stored in the `.pcapng` capture as sent. When an admin investigates that session with `dump decode`, the sequences run in the admin's terminal. They can erase or rewrite earlier lines, hiding the very statements the trace is being read for, or set the window title or OSC 8 hyperlinks. The UI is not affected: React escapes the same text.

## Proposal

1. Make `quote` render every byte a terminal would interpret visibly: C0 controls other than space (after `collapse`), DEL and C1 (U+0080–U+009F), as `\xNN` (or `\u00NN` for the C1 runes). Invalid UTF-8 becomes `\xNN` too. `strconv.Quote` does nearly this; use it, or follow its rules, keeping the current output for printable text so existing golden tests barely move.
2. Route every formatter's free text through `quote`, or a `sanitize` helper `quote` builds on: statement text, names, error messages, row values, server version banners. Then no call site can forget it. Grep the 35 `collapse(`/`quote(` call sites and any `fmt.Sprintf("%s", …)` of wire text in `internal/dump/decode/*_format.go`.

## Tests

- `internal/dump/decode`: a PostgreSQL `Query` whose text contains ESC `[2J`, an OSC sequence and a C1 byte decodes to a line with no byte below 0x20 and none in 0x7F–0x9F; the escapes appear as visible `\x1b…`. Fails before the fix.
- The same for one other protocol's formatter (MySQL `COM_QUERY`) and for a `--rows` result value.
- Positive control: the existing golden traces for ordinary statements (ASCII and non-ASCII printable UTF-8, e.g. `é`, CJK) are unchanged.
