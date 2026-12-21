# Oracle Proxy — TNS/TTC Protocol Notes

Findings from implementing the Oracle proxy in dbbat. This documents the wire protocol behavior observed with real Oracle 19c databases, covering TNS packet framing, TTC function codes, SQL extraction, and result row capture.

## TNS Packet Format

Every Oracle network message is wrapped in a TNS (Transparent Network Substrate) packet.

### Header (8 bytes)

```
Offset  Size  Field
0       2     Packet length (big-endian)
2       2     Packet checksum (usually 0x0000)
4       1     Packet type
5       1     Flags
6       2     Header checksum (usually 0x0000)
```

### Packet Types

| Code | Name | Direction |
|------|------|-----------|
| 1 | Connect | C→S |
| 2 | Accept | S→C |
| 3 | Refuse | S→C |
| 4 | Redirect | S→C |
| 5 | Marker | Bidir |
| 6 | Data | Bidir |
| 11 | Resend | S→C |
| 12 | Control | Bidir |

### TNS Version >= 315 (v315+)

Modern Oracle clients (oracledb Python thin, JDBC thin, go-ora) negotiate TNS version 315+. This changes the packet framing:

**Connect packet**: Uses 2-byte length in the header, but the connect data is appended AFTER the initial header+metadata. The connect data offset (at payload bytes 18-19) indicates where it starts relative to the full packet (including 8-byte header).

**All other packets after Accept**: Use a **4-byte length** at bytes 0-3. The 2-byte length field reads as `0x0000`. The proxy must detect this and read the length as `binary.BigEndian.Uint32(header[0:4])`.

```
v315+ Data packet header:
  Bytes 0-3: packet length (uint32 BE) — NOT 2 bytes!
  Byte  4:   packet type (6 = Data)
  Bytes 5-7: flags/checksum
```

This is the single most important thing to get right. If you read the length as 2 bytes, you get 0, and the packet appears empty.

**And it cuts both ways.** `readTNSPacket` has always handled both forms on the
read side — a non-zero ub2 at `[0:2]` means legacy, zero means read a ub4 at
`[0:4]` — but everything dbbat *writes* was framed v315+ unconditionally, which
is the mirror-image bug: a client that negotiated a pre-v315 session reads the
length out of `[0:2]`, gets 0, and refuses the packet before a single TTC byte
is looked at (`Invalid Packet Lenght`, thrown by `oracle.net.ns.Packet`). The
form is now read off the Accept's version field — `acceptUsesLegacyLength`,
recorded as `session.tnsLegacyLength` — and honoured by every packet dbbat
frames itself: the O5LOGON challenge, the re-fragmented AUTH OK, every
synthesized OER, and the break/reset markers. One flag covers **both** legs,
because the Connect and the Accept are relayed byte for byte and dbbat sits
inside a single agreement between the client and the upstream.

Relayed packets are unaffected either way: `writeTNSPacket` prefers `pkt.Raw`,
so a packet dbbat merely forwards keeps whatever header it arrived with.

### Connect Data Offset

The connect descriptor offset at payload bytes 18-19 is from the **start of the full TNS packet** (including the 8-byte header). When indexing into the payload (which starts after the header), subtract 8.

However, for v315+ clients with extended connect data (appended after the initial packet), the raw offset may work directly because the extended data is appended to the payload array.

The safe approach: try both `payload[offset]` and `payload[offset - 8]`, and validate which one contains `(DESCRIPTION` or `SERVICE_NAME`.

## TTC Protocol (Two-Task Common)

TTC messages are carried inside TNS Data packets. The layout:

```
TNS Data packet payload:
  Bytes 0-1: Data flags (usually 0x0000)
  Byte  2:   TTC function code
  Byte  3+:  Function-specific payload
```

### Function Codes (v315+)

In modern Oracle, function code `0x03` is a generic "piggyback" that carries sub-operations identified by byte 1 of the TTC payload:

| TTC func | Sub-op (byte 1) | Purpose |
|----------|-----------------|---------|
| 0x01 | — | Set Protocol (session init) |
| 0x02 | — | Set Data Types (session init) |
| 0x03 | 0x5e | **Execute with SQL** (OALL8 equivalent) |
| 0x03 | 0x4e | **Re-execute + fetch an already-parsed SELECT cursor** (no SQL) |
| 0x03 | 0x04 | **Re-execute an already-parsed non-SELECT cursor** (no SQL) |
| 0x03 | 0x76 | AUTH Phase 1 |
| 0x03 | 0x73 | AUTH Phase 2 |
| 0x03 | 0x09 | Session logoff (**not** a cursor close — see "Closing cursors") |
| 0x04 | — | **OER — error/status** (carries DML row count or ORA error) |
| 0x08 | — | Server response (carries an embedded OER on v315+) |
| 0x09 | — | Close/marker |
| 0x10 | — | **Query result with row data** |
| 0x11 | — | Fetch rows |
| 0x11 | 0x69 | **Close cursors** (a count + a list of ids), often with an execute stapled behind it |
| 0xde | — | JDBC initial negotiation |

### SQL Extraction

SQL text is inside piggyback execute messages (func=0x03, sub=0x5e), and
**there is only one such op on the wire**. What dbbat used to call the "JDBC
exec" (`0x11`/`0x69`) is the close-cursors piggyback with an ordinary `03 5e`
execute stapled behind the close list; the "python exec" sub-op (`0x11`/`0x98`)
appears in **zero** frames across all 22 recordings in `testdata/`.

**The execute declares its own statement length — read it, do not search for
it** (`ttc_exec_statement.go`). Three header encodings carry it, one per client
dialect, and each is read only on the sessions that speak it
(`execSQLLengthFieldFor`):

```
thin (go-ora, python-oracledb thin, JDBC thin, DBeaver):
  [0] 03  [1] 5e  [2] seq  [3] 00 (v315+ only)
  [..] options    TTC compressed int
  [..] cursorID   TTC compressed int
  [..] flag       1 byte, set when the cursor id is 0
  [..] sqlLen     TTC compressed int          <- the length
  [..] 01, 01 0d, the al8i4 array, zeros …
  [..] SQL text

OCI wide (sqlplus, SQL*Developer via OCI, Instant Client):
  [0..2]   03 5e seq
  [3]      01           constant
  [4]      seq+1        the NEXT message's sequence number
  [5..12]  options      8 bytes
  [13..20] fe x8        pointer sentinel
  [21..24] sqlLen * 3   uint32 LE — the client sizes the buffer for its widest
                        character encoding, and counts a trailing NUL when it
                        writes one

OCI 64-bit (the DB-bundled sqlplus 23.x — the dialect CI runs):
  [0..2]   03 5e seq
  [3..4]   00 00        where the 4-byte header puts [01][seq+1]
  [5..8]   ub4          the last error number this session saw
  [9..16]  sb8 = seq+1  the NEXT message's sequence number
  [17..20] options      uint32 LE
  [21..24] cursorID     uint32 LE
  [25..32] fe x8        pointer sentinel
  [33..40] sqlLen       uint64 LE — the **plain** byte count, not 3x it
```

Verified byte-for-byte: go-ora's 56-byte `UPDATE dbbat_dml_test SET name =
'updated' WHERE id <= 3` carries `01 38`, DBeaver's 40-byte `ALTER SESSION SET
CURRENT_SCHEMA=TESTADM` carries `01 28`, and sqlplus's 23-byte `SELECT 1 AS n
FROM dual` carries `45 00 00 00`. Knowing the length reduces the search to "the
text run of exactly that length, bounded at **both** ends so it neither
continues a run that started earlier nor stops inside one that keeps going". The
far end matters as much as the near one: a length read too long cannot match,
but one read too short would return a silent prefix and the gate would enforce
against truncated text believing it was precise.

What counts as text is `shared.SanitizeStatementText`, the same judgement
`SanitizeQueryError` applies to diagnostics, and for the same reason: dbbat does
not know the session charset, so `INSERT INTO t VALUES ('café')` from a
WE8ISO8859P1 session is not valid UTF-8. A "valid UTF-8 or drop" rule sent such
a statement to the keyword scan, which truncated it at the accent — so a blocked
pattern or approval pattern in the tail stopped matching. Instead a run with
control bytes is refused (binary always has them, statements never do) and a run
with a few undecodable bytes is kept with those repaired to U+FFFD, which is
also what makes it storable in `queries.sql_text`. The header length, the
two-sided boundary and the leading verb are what discriminate a statement from
binary here, so this last test can afford to be charitable.

One consequence worth stating: for such a statement the text in `/queries` no
longer byte-matches the wire — the undecodable bytes are U+FFFD. That is a
deliberate trade, and the alternative was worse in both directions: a *truncated*
statement, and one Postgres would refuse to store. The HMAC chain hashes the
stored text, so verification stays self-consistent either way. Bind capture is
the one place the raw run is still needed, and it keeps it: `extractPiggybackBinds`
anchors its scan on the verbatim bytes, because a floor computed from the
repaired text would not match and a collapsed floor makes the scan read bind
values out of the statement's own text.

> **The scan this replaced was wrong on a quarter of real frames, and wrong in
> the direction that matters.** It looked for a length prefix at offsets 40–70
> (or 50–75) and then anywhere a SQL keyword appeared. But an ASCII byte
> *inside* a statement is a perfectly good length prefix — a space is 32, `T` is
> 84 — `looksLikeSQL` matched a keyword with no word boundary, and nothing
> required the run it named to be text at all. Measured over `testdata/`
> (`sql_extraction_survey_test.go`, run with `-v`): of 137 execute ops, the old
> scan agreed with the statement on 89 and returned a **mid-statement fragment**
> on 48. Three of those readings were enforcement failures rather than cosmetic
> ones:
>
> - `ALTER SESSION SET CURRENT_SCHEMA=…` read as `SET CURRENT_SCHEMA=…`. `ALTER`
>   is in both `writeKeywords` and `ddlKeywords`; `SET` is in neither — so
>   `read_only` and `block_ddl` did not fire on a statement they are written to
>   refuse, and `/queries` recorded the fragment. Nine of the corpus's execute
>   ops are this, five distinct statements, all of them DBeaver's connection
>   setup (`dbeaver.pcapng` 5, `dbeaver_init.pcapng` 4); no other client in
>   `testdata/` sends an `ALTER SESSION` **as an execute op**. The figure is
>   computed and asserted by `TestSurveyAlterSessionMisreadAsSet`, so
>   re-recording the corpus fails the test rather than silently ageing the prose.
>
>   Grepping the recordings for `ALTER SESSION` is misleading here and it caught
>   a reviewer: the string is in **all 22** files, as the `AUTH_ALTER_SESSION`
>   key/value inside the client's phase-2 AUTH message (dbbat emits the same
>   shape itself — `upstream_auth_client_wide.go`; the key is in the known set in
>   `ttc_auth.go`). AUTH is not a statement-carrying op: it is func `0x03` with
>   sub-ops `0x76` and `0x73`, the two rows the op table above lists as AUTH
>   Phase 1 and Phase 2. Those occurrences are an authentication attribute, not
>   part of this count — but the server runs that value as a statement while it
>   establishes the session, so it is gated on its own path: see "Logon
>   `AUTH_ALTER_SESSION`" below.
> - go-ora's `UPDATE … SET name = …` read as `SET name = 'updated' WHERE id <=`.
>   Same bypass, on an ordinary DML statement with no adversary involved.
> - `SELECT 'YES' FROM USER_ROLE_PRIVS WHERE GRANTED_ROLE='DBA'` read as a
>   `GRANT` — `GRANT` matching the `GRANTED_ROLE` column name.
>
> This was filed as "a decoy `SELECT 1` ahead of the real `INSERT`". The
> measurement found it is not an attack shape at all: ordinary clients produce
> it constantly.

The old scan survives as a fallback for a header shape no recording produces,
narrowed on both axes: `looksLikeSQL` and the keyword scan now require the verb
to end at a **word boundary**, and a length-prefixed run must pass the text test
above (it previously had no such check at all). `findSQLInPayload`'s own byte
range is untouched — it still walks `0x0A..0x7E` inline rather than through the
text test — so widening what counts as statement text for the charset's sake
did not widen the last-resort scan by a single byte. `findSQLInPayload` also learned `TRUNCATE`, `GRANT` and `REVOKE` —
three verbs `writeKeywords`/`ddlKeywords` refuse but the scan could not see, so
a `TRUNCATE TABLE payroll` outside the window extracted as `""` and both paths
failed open. Adding verbs to a keyword scan normally *widens* the false-positive
surface, which on the unnameable path costs a session; it does not here because
the word-boundary rule removes strictly more than the three verbs add, and
`TestBundledOCIFixturesCarryNoStatement` pins that none of the recorded binary
frames reads as a statement.

#### Leading comments, and the CLR long form (the 2026-09-01 pair)

Two ways the header-anchored locate rejected the very run its own header named,
both measured in production captures from a python-oracledb thin client the day
after the reassembly fix shipped, and both with the same consequence: the decode
fell through to the last-resort keyword scan, which handed the gate (and
`/queries`) a fragment.

**A statement is allowed to open with a comment.** `startsWithSQLVerb` required
the verb at the front, so `-- MERGE s'execute\nSELECT 1 FROM dual` — a
generated file's header line — failed the locate, and the keyword scan then
started the "statement" at the `MERGE` *inside* the comment. With the `--`
gone, the apostrophe opened a quoted run that never closed, and the client was
refused with `ErrStatementNotFullyRead` for a statement that had arrived whole.
The verb check now steps over leading `--` and `/* … */` comments
(`skipLeadingSQLComments`) before looking for the verb, which is what the
server does too. A run that is *nothing but* a comment still names no verb and
still falls through.

**The keyword scan learned the same rule (2026-09-01, second pass).** The two
fixes above put the header-anchored path right, so the frames that used to fall
through no longer do — but the scan they fell through *to* was unchanged, and it
is still reached whenever the exec header is unreadable, including on the
unnameable-piggyback path where a false reading costs a session
(`stapledStatements`). There, `-- MERGE s'execute` in any embedded text still
read as a statement opening at `MERGE`. Production bears it out: on 2026-09-01
`/queries` recorded `UPDATE d’instances ne pouvait faire le travail --` and
`TRUNCATE : la table peut porter le mapping…` — French prose, gated as SQL.

`findSQLInPayload` now re-anchors on the comment's opener
(`commentOpenerBefore`) when the keyword it matched turns out to sit inside one,
so the text handed on is the run the *server* would read. Three bounds keep this
from becoming the backward extension the 2026-08 extraction survey rejected:

- the search never leaves the printable run the keyword sits in — a `--` on the
  far side of TTC framing bytes is not a comment over this text;
- the opener has to be free-standing (run start, or behind a byte that cannot be
  part of an identifier), so `a--b` in an expression is not one;
- a re-anchored run that turns out to be comment all the way down is **discarded
  in favour of the old reading**, which is refused. Handing the gate verbless
  text would forward the frame unexamined, and a keyword in a comment must not
  be the way past the gate. Fail-closed there costs a retry; the alternative
  costs the control.

Anchoring on a comment opener — rather than on the start of the printable run —
is what keeps this safe: the opener is statement text by construction, whereas
the run start pulls in length-prefix bytes that are themselves printable (a
space is 32, `T` is 84), which is the misread the header-anchored decode exists
to remove.

**A statement past 32767 bytes is not one text run.** The statement travels as
a CLR value, and every thin client writes a value past its chunk size in the
long form: `0xFE`, then length-prefixed chunks, then a zero terminator. Under
`UseBigClrChunks` — negotiated with every supported server; go-ora, JDBC thin
and python-oracledb all chunk at `0x7FFF` — chunk lengths are TTC compressed
ints, so a 33241-byte MERGE arrives as `FE 02 7F FF <32767 bytes> 02 01 DA
<474 bytes> 00`. A chunk-length prefix sits *in the middle of the text*, the
contiguous run of exactly `sqlLen` bytes structurally does not exist, and the
keyword scan's prefix was cut at the chunk boundary — refused when the cut
landed inside a string literal, silently gated-and-recorded short otherwise.
That is why the reported failure boundary sat at exactly 32768: one chunk holds
32767 bytes. `locateChunkedExecSQLText` now walks the long form (both
chunk-length encodings, exactly as the AUTH leg's `readCLRVariant` does),
requiring the chunks to concatenate to exactly `sqlLen` printable bytes behind
a verb — and reports where the statement's wire bytes end, because bind capture
cannot anchor a chunked statement by searching for its text
(`execStatement.End`).

#### The 64-bit exec header reaches the gate, not just the rewriter

The third encoding above landed with the statement tag, and for a while only the
*rewriter* used it. `decodeExecStatementText` and its callees took no dialect,
so on a 64-bit OCI session the 4-byte walk refused the header (`body[3]` is
`0x00`) and the thin walk read the low byte of that header's ub4 error number as
a compressed-int size — so the decode declined and the frame fell through to the
40–70 offset window and the keyword scan. The mechanism this section exists to
replace was, on that whole client family, still the one in charge.

`wide64` is now threaded `decodeExecStatement` → `decodeExecStatementText` →
`decodeExecStatementAt` → `execSQLLength` → `execSQLLengthFieldFor`, which
already had the parameter, and down `execFragmentShortfall` with it — the length
reassembly owes is the length the decode reads, so a 64-bit session whose header
the walk refused never reassembled an oversized statement in the first place.
The dialect comes from the session (`session.clientWide64Encoding`, off the
client's own AUTH Phase 1), never from trying one layout after another.

**It was measured first, because the measurement could have said no**
(`sql_extraction_survey_test.go`, the `TestSurveyWide64…` pair):

- On the recorded bytes — `testdata/oci64_parse_execs.hex`, three parses of one
  33-byte `BEGIN dbbat_cap_refcur(:rc); END;` — the window scan reads **every
  frame whole**. That corpus alone says there is no gap, and it is asserted as
  such so nobody re-derives the opposite from it.
- Widened to the same recorded headers carrying ten statements — the rewriter
  reproduces each frame byte for byte (`TestSurveyStatementRewriteWide64OCI`),
  which is what makes it sound to stand in for the client on other text — the
  gap appears at a boundary found by bisection rather than derived: **at or below
  252 bytes the scan reads the statement whole; from 253 on it hands the gate
  exactly 252 bytes**. On this dialect the statement's length prefix sits at a
  fixed offset the window happens to cover, so the scan works precisely as long
  as that prefix is one byte. 9 of 30 frames, and every one of them **silent** —
  `Truncated` unset, because a window scan has no declared length to check its
  run against. The header-anchored decode reads all 30 whole; before the dialect
  was threaded down it read none of them at all.

A silent prefix is not a cosmetic misreading: it is what `read_only`,
`block_ddl`, the approval patterns and `ValidateOracleQuery` are evaluated
against, and what the `queries` row stores. A `MERGE` whose write clause sits
past byte 252 was gated on its first 252 bytes and recorded as them.

**The live measurement found a second gap, and a worse one.** The survey's long
statements are encoded by dbbat's **own** rewriter — sound for the header it
reproduces byte for byte, but not a recorded client's CLR long form, and no
fixture carries a 64-bit statement past 251 bytes. So
`TestIntegration_OCILongStatementIsRecordedWhole` runs the statement from a real
sqlplus and reads the `queries` row back, and it was sized by running it against
a build deliberately told the wrong dialect:

- a **322-byte** statement passes either way. This client writes it as one
  contiguous run, so the keyword scan walks it end to end. The 253-byte boundary
  is real for the long form dbbat's rewriter writes; sqlplus does not write that
  form at that size;
- a **40KB** one fails, for a reason the survey could not see. The message is
  larger than the negotiated SDU, so `collectStatementMessage` asks
  `execFragmentShortfall` how much more is owed — and that walk could not read
  this dialect's header either, so the continuation packets were never
  collected. Measured: **7877 bytes of 40610** recorded, cut at the fragment
  boundary.

That is the 2026-08-31 reassembly incident exactly (see `reassembly.go`), still
live on this one client family: the gate enforced against the first packet's
worth of statement, `/queries` recorded it, and everything past the fragment
boundary — `oracleBlockedPatterns`, the approval patterns, the dynamic-SQL scan
— was evadable by padding a statement past the SDU. It is why `execSQLLength`'s
reassembly caller takes the dialect too, and not only the decode.

### `ALTER SESSION SET …` and the statement gate

Once the gate saw `ALTER SESSION SET …` for what it is, `ALTER` being in both
`writeKeywords` and `ddlKeywords` meant a `read_only` or `block_ddl` grant
refused it — and DBeaver sends five of them *during connection setup*, so the
grant stopped the client from connecting at all rather than stopping it on a
write. (Under the pre-fix extractor the same statements reached the gate as a
bare `SET` fragment and slipped through; that was the bypass, not this.)

The resolution is a **parameter allowlist**, in `shared.IsAllowedAlterSession`
(`internal/proxy/shared/validation.go`), consulted by both `IsWriteQuery` and
`IsDDLQuery`: `ALTER SESSION SET <parameter>` is neither a write nor DDL when
**every** parameter it sets is on the list. It covers `CURRENT_SCHEMA`,
`OPTIMIZER_FEATURES_ENABLE`, the `_optimizer_*` hidden-parameter family, the
`NLS_*` formatting and collation settings and `TIME_ZONE` — session-scoped
settings Oracle reverts at disconnect.

It is a list of parameter names and **not** a prefix match on
`ALTER SESSION SET`, and the reason is `CONTAINER`: that one switches the
session's pluggable database, and a dbbat grant is scoped to one database, so a
prefix match would let a read-only session step outside what its grant covers.
`CONTAINER` is excluded; so is anything unenumerated, and a statement mixing an
allowed parameter with an unenumerated one is refused whole rather than
partially honoured. Anything the scanner cannot read end to end with confidence
— an unterminated quote, a missing `=`, a second statement stapled on behind a
`;` — is refused too.

Exclusion from the allowlist is not on its own enough for `CONTAINER`, because
all it buys is the pre-allowlist behaviour: the statement starts with `ALTER`,
so `read_only` and `block_ddl` refuse it and a grant with **neither** control —
the default, full write — allowed the switch. The reasoning that makes it too
dangerous for a read-only session applies unchanged to a writing one: a grant on
PDB1 is not a grant on PDB2, and every `queries` row written after the switch
names the wrong database. So `CONTAINER` also sits in `oracleBlockedPatterns`,
alongside `ALTER SYSTEM`, and is refused outright whatever the grant says
(`ErrOraclePatternBlocked`). The pattern scans to the end of the statement rather
than anchoring on `SET CONTAINER`, because `ALTER SESSION SET CURRENT_SCHEMA=X
CONTAINER=PDB2` performs the same switch with `CONTAINER` in second position.
`CURRENT_SCHEMA` stays allowed and is deliberately *not* caught: it moves
unqualified name resolution, Oracle still evaluates privileges as the connected
user, and a dbbat grant is scoped to a database rather than a schema.

### Logon `AUTH_ALTER_SESSION`

Every client sends an `ALTER SESSION` as a key/value of its AUTH Phase 2
(`AUTH_ALTER_SESSION`: time zone and NLS settings in every recording — one
statement, NUL-terminated, short or `0xFE`-chunked on thin clients, 4-byte
declared length on OCI). On OCI the long form differs too: once the session
negotiated big CLR chunks, the DB-bundled sqlplus 23.26 writes each chunk length
as a 4-byte little-endian ub4 and ends with a zero one (`readCLRWide`,
`testdata/oci_bundled_auth_phase2.hex`, a 489-byte value that also sets
`NLS_TIME_FORMAT` and `NLS_TIME_TZ_FORMAT`). Read as compressed ints, it refused
every sqlplus login against 23ai with "truncated value" (issue #500). dbbat forwards the client's Phase 2 with only the
credentials swapped, and Oracle runs that value while it establishes the
session, so it is a statement that never reaches the mid-session gate. It used
to be forwarded unchecked, which let a client choose at logon what dbbat refuses
mid-session — `CONTAINER` included.

`gateLogonAlterSession` (`logon_alter_session.go`) now runs it, right before the
Phase 2 is rewritten and sent upstream, through
`shared.ValidateOracleLogonAlterSession`: the same `ValidateOracleQuery` a
mid-session statement gets (the outright blocks on every grant, the parameter
allowlist under `read_only`/`block_ddl`), plus a shape rule — one `ALTER
SESSION` statement, no `;`, no embedded NUL. A statement an approval pattern
would hold is refused too: a login cannot be parked on a human. The scan is
fail-closed: every occurrence of the key name in any letter case is checked, each
must sit on a key boundary, and its declared length must agree with the decoded
value. A refusal ends the login with ORA-01031 naming the reason, and the
client's Phase 2 never leaves dbbat. What was applied is written as the
connection's first `queries` rows, so the session's starting state is on file.
When dbbat falls back to its own synthetic Phase 2, the client's value is not
sent and nothing is recorded.

An allowed `ALTER SESSION` is **still recorded** in `/queries` like any other
statement; this changes classification, not visibility. The five statements the
corpus carries are asserted against the allowlist itself by
`TestSurveyAlterSessionMisreadAsSet`, so a re-recording that introduces a new
parameter fails the suite instead of quietly reintroducing the connect-time
refusal. SQL Developer over the OCI driver is expected to send the same shapes;
that is inference, not measurement — it is not in the corpus.

### Password changes are refused whatever the grant

Every dbbat session to a server logs in as one shared upstream account, so a
proxied user who changes that account's password breaks dbbat's stored
credential and every other user's next connection fails. Password changes are
therefore refused under **every** grant, full write included, with
`shared.ErrPasswordChangeBlocked`:

- `ALTER USER … PASSWORD …` (the shared classifier, as on PostgreSQL);
- `ALTER USER … IDENTIFIED …` and `CREATE USER … IDENTIFIED …`, Oracle's own
  spelling, which carries no `PASSWORD` token: `IDENTIFIED BY <pw>` (a user may
  change their own password without the old one under the default profile),
  and `IDENTIFIED EXTERNALLY` / `IDENTIFIED GLOBALLY`, which change how the
  account authenticates (`oraclePasswordChange`).

The match runs on the comment-stripped scratch copy, at a statement start, and
over every dynamic payload (`EXECUTE IMMEDIATE 'ALTER USER … IDENTIFIED BY …'`
too). A column named `identified` in a `SELECT` or an `ALTER TABLE` stays
allowed. The `IDENTIFIED` arm is Oracle-scoped (MySQL has its own,
`mysqlPasswordChange`), so PostgreSQL's behaviour does not change.

### Dynamic SQL, and how far the checks reach into it

`BEGIN EXECUTE IMMEDIATE 'DELETE FROM t'; END;` is a write whose first keyword is
`BEGIN`. The classification behind `read_only` and `block_ddl` (`IsWriteQuery` /
`IsDDLQuery`) is **prefix**-shaped, so it read that statement as neither a write
nor DDL and the payload was the statement nothing classified — the same shape as
SQL Server's `EXEC('…')` and MySQL's `PREPARE … FROM '…'`, and it was measurably
allowed under a grant carrying both controls.

`shared.ValidateOracleQuery` therefore extracts the payload of the decidable forms
and runs **the same checks over it that the outer statement got** — the grant
controls *and* `oracleBlockedPatterns`. It lives in the shared validator rather
than in this proxy because all five Oracle statement-carrying paths (`OALL8`, the
v315+ piggyback exec, the JDBC `11 69` exec, cursor re-execution, and the
statement gate in `session.go`) reach it, so one function covers all of them.

| Form | Treatment |
|------|-----------|
| `EXECUTE IMMEDIATE '<literal>'`, at the top level or inside `BEGIN … END;` | statement text extracted, then classified and pattern-checked like an ordinary statement |
| …`q'[…]'` / `nq'[…]'` quote-operator and `N'…'` spellings, `''` doubling, comments between the keywords | same |
| …followed by `USING …` (bind values, not statement text) | same |
| an all-literal concatenation — `EXECUTE IMMEDIATE 'DELETE ' \|\| 'FROM t'` | operands folded, then the joined text is checked |
| `DBMS_SQL.PARSE(c, '<literal>', …)`, positional or `statement => …`, `SYS.`-qualified | same |
| `OPEN rc FOR '<literal>'` (or an all-literal concatenation, `USING …` allowed), the cursor bare, `:bind`, qualified or quoted | same |
| `DBMS_XMLGEN.GETXML('<literal>')`, `GETXMLTYPE`, `NEWCONTEXT`, `NEWCONTEXTFROMHIERARCHY`, and the same `DBMS_XMLQUERY` functions — callable from a plain `SELECT`, first argument positional or named | same |
| `OPEN rc FOR SELECT …` and `DBMS_XMLGEN.GETXML(CURSOR(SELECT …))` | not dynamic: the query is plain text of the statement and is checked as such |
| `EXECUTE IMMEDIATE v_stmt`, `'DELETE FROM ' \|\| v_tab`, `DBMS_SQL.PARSE(c, v_stmt, …)`, `OPEN rc FOR v_stmt`, `DBMS_XMLGEN.GETXML(col)` (a column, variable or context handle) | **refused under `read_only`/`block_ddl`/`block_opaque_dynamic_sql` only** (`shared.ErrDynamicSQLOpaque`) — see below |
| dynamic SQL nested inside dynamic SQL, an unterminated literal, a `DBMS_SQL.PARSE` whose statement argument cannot be located | **refused** whatever the grant says (`shared.ErrDynamicSQLNotCheckable`) |
| a **stored procedure or function body** that builds SQL | out of scope: dbbat sees the call, never the body |
| Java stored procedures, and any package other than `DBMS_SQL.PARSE` and the XML functions above that takes a query as text | out of scope: not read as dynamic SQL; the always-blocked list sees only their literals |

A benign payload stays allowed — `BEGIN EXECUTE IMMEDIATE 'SELECT 1 FROM DUAL';
END;` runs under a read-only grant — because this is not a blanket refusal of
dynamic SQL. Unwrapping stops at one level and stops loudly: a nested
`EXECUTE IMMEDIATE` is refused, not unwrapped again, because stopping *silently*
would leave a hole the exact shape of the one this closes.

`ALTER SESSION SET CONTAINER=PDB2` inside a literal was already blocked before
any of this, but only because `oracleBlockedPatterns` is a **substring** match and
so reached inside the literal by accident of matching style rather than by design.
It stays blocked, and is now blocked by design as well: the payload is extracted
and the whole Oracle validator runs over it as a statement of its own.

#### A payload dbbat cannot read: refused under `read_only`/`block_ddl` (or `block_opaque_dynamic_sql`) only

`EXECUTE IMMEDIATE v_stmt` is assembled by PL/SQL from values dbbat never sees, so
nothing about what it runs is statically decidable. dbbat **refuses** it when the
active grant carries `read_only` **or** `block_ddl` — the two controls whose
meaning a run-time-built statement defeats outright. Fail closed: "dbbat cannot
tell what this runs" must not resolve to "allow" for a session that may not write
or may not change schema. The refusal names its own cause
(`shared.ErrDynamicSQLOpaque`), so an operator can tell it from an ordinary
blocked write and knows the fix is a grant without those two controls.

It is **not** refused for a grant carrying only `block_copy`, nor for a grant with
no controls at all: dynamic SQL defeats neither, so refusing there would be blast
radius bought for nothing — ORMs and migration tools build SQL at run time
constantly, and the traffic a wider refusal breaks is well-behaved traffic. The
rule is emphatically not "any control is set". The same policy runs on MySQL and
SQL Server, from the same function (`shared.ValidateDynamicSQL`), and the three
docs describe one behaviour.

One cross-protocol scope note for completeness, since the SQL Server doc states
it and the three must agree: SQL Server's `EXEC(…) AT <linked_server>` routes a
statement to another server entirely and is **out of scope and unenforced**.
Oracle's equivalent is a database link, and `CREATE DATABASE LINK` is already in
`oracleBlockedPatterns`; a link that already exists is the same limitation —
dbbat proxies one server row and cannot vouch for what another server runs.

Every such statement is **marked** in `queries`: `dynamic_sql = 'opaque'`,
whether it was forwarded, refused or held for approval — it is a fact about the
statement, and `error` / `approval_status` already say what happened to it
(`EXECUTE IMMEDIATE v_stmt`, `DBMS_SQL.PARSE(c, v_stmt, …)`). The marker means "dbbat could not read what ran", never "this
is suspicious". It is computed by `shared.DynamicSQLMarker`, over the same
extractor the controls run, so under a grant without
`block_opaque_dynamic_sql` the marked rows (`GET /api/v1/queries?dynamic_sql=opaque`,
the "Dynamic SQL" filter on the Queries page) are exactly the statements turning
that control on would refuse. It is computed at each of the three row builders (`persistQueryRecord`, `recordBlockedQuery`, `completeQuery`) and at the hold, from the text the row stores. It is sealed by the query chain
(`docs/audit-chain.md`). Rows written before the marker existed carry none:
unmarked means "not flagged", not "no dynamic SQL". A literal payload dbbat read
and checked is not marked, nor is a procedure call.

#### The always-blocked list and SQL built at run time

The always-blocked list (`oracleBlockedPatterns`: `ALTER SYSTEM`, `SET CONTAINER`, `CREATE DATABASE LINK`…) applies to every statement dbbat can read,
including literal dynamic SQL (`BEGIN EXECUTE IMMEDIATE 'ALTER SYSTEM …'; END;`): the payload is extracted and checked
under every grant, full write included. It does **not** reach dynamic SQL built at
run time (`EXECUTE IMMEDIATE v_stmt`, `DBMS_SQL.PARSE(c, v_stmt, …)`) under a grant without `read_only` or `block_ddl`: dbbat cannot
tell what such a statement runs, and scanning the batch's literals for the
keyword would not help, since the text can be assembled from `CHAR()`,
`REVERSE()` or a column. The batch text is still recorded in `queries`.

Two ways to close it:

- **The upstream privilege is the real boundary.** Do not give the login dbbat
  connects with the privilege the list exists to deny.
- **`block_opaque_dynamic_sql`**, a grant definition control, refuses every
  opaque form (`shared.ErrDynamicSQLOpaque`) whatever the other controls, which
  makes the list absolute. It is off by default and changes nothing else about
  the grant: it refuses ordinary application code that builds SQL at run time,
  so turn it on only where that trade is wanted.

#### Static PL/SQL and procedure calls under `read_only`

Dynamic SQL was not the only write hiding behind a non-write first keyword:
`BEGIN DELETE FROM t; END;` carries its DML **statically**, so there is no
payload to extract, and it was allowed under a read-only grant. Oracle has no
session-level read-only switch dbbat could pin the way it pins PostgreSQL
(`SET TRANSACTION READ ONLY` ends at the first COMMIT, and the client sends the
COMMIT), so on this protocol the text **is** the control.
`shared.validateOracleReadOnlyPLSQL` therefore runs, under `read_only` only:

| Statement | Treatment |
|------|-----------|
| an anonymous block (`BEGIN …`, `DECLARE …`, behind an optional `<<label>>`) whose body contains `INSERT`, `UPDATE`, `DELETE` or `MERGE` as a bare word | refused (`shared.ErrReadOnlyViolation`) |
| a `WITH` statement containing one of those words — including 12c's `WITH FUNCTION … PRAGMA AUTONOMOUS_TRANSACTION` | refused (`shared.ErrReadOnlyViolation`), by the shared CTE rule every protocol gets |
| `CALL …` | refused (`shared.ErrReadOnlyProcedureCall`): what a procedure does is in the database, not in the statement |
| `CALL …` under `block_ddl` | refused (`shared.ErrDDLProcedureCall`), for the same reason. An anonymous block that calls a procedure (`BEGIN pkg.proc; END;`) stays out of reach under both controls: a DDL-less database account is the real guarantee |
| a block with no such word — `BEGIN DBMS_OUTPUT.ENABLE(NULL); END;`, `SELECT … INTO` | allowed, as before |

The words are matched outside literals and quoted identifiers, and not after a
`.` (`t.delete` is a column), so `DBMS_APPLICATION_INFO.SET_MODULE('x',
'DELETE')` stays allowed. A literal left open fails closed. `SELECT … FOR
UPDATE` inside a block is refused: it takes row locks, which a read-only session
has no business taking.

**What this does not reach, and cannot from the text**: a block that calls a
procedure (`BEGIN pkg.purge; END;`), and a plain `SELECT f() FROM dual` where
`f` runs an autonomous transaction. Refusing every block that calls something
would refuse the `DBMS_OUTPUT.ENABLE` call SQL clients send on connect, i.e.
every read-only session.

Oracle's own DDL verbs that start with none of the classic keywords are in the
shared write and DDL keyword lists too, so `read_only` and `block_ddl` both
refuse them: `RENAME t TO u`, `PURGE TABLE t` / `PURGE RECYCLEBIN`,
`FLASHBACK TABLE t TO …` and `COMMENT ON …`. A leading comment does not hide
them (the lists match the comment-normalized text), and the binary last-resort
scan (`findSQLKeywords`) looks for them as well.

On Oracle, `read_only` is a strong filter on what the
client *types*, not a guarantee on what the server *does*. Where the guarantee
matters, register the server with a read-only database account.

### Cursor re-execution (what clients actually send)

A client that has already parsed a statement re-runs it by naming its **cursor
id alone** — the statement text is never resent. dbbat has to recognise that or
the whole statement gate (read_only, block_ddl, approval holds) applies to the
parse only.

Measured, not assumed. Five recordings against Oracle Free 23ai, one per client,
each parsing `SELECT 1 AS n FROM dual` (or an `INSERT`) once and then running it
three more times — regenerate with:

```bash
docker run -d --name dbbat-ora-cap -p 51521:1521 -e ORACLE_PASSWORD=oracle gvenzl/oracle-free:23-slim
go test -tags capture -timeout 300s -run 'TestCapture_.*Reexec' -v ./internal/proxy/oracle/
```

| Client | Re-executes by cursor id? | Frame on the wire | Fixture |
|--------|---------------------------|-------------------|---------|
| go-ora v3 (prepared SELECT) | **yes**, every run after the first | func `0x03` sub `0x4e` | `testdata/go_ora_cursor_reexec.pcapng` |
| go-ora v3 (prepared INSERT) | **yes** | func `0x03` sub `0x04` | `testdata/go_ora_dml_cursor_reexec.pcapng` |
| python-oracledb thin (plain `cur.execute()` loop) | **yes** — no prepared-statement API needed, its per-connection statement cache does it | func `0x03` sub `0x4e` | `testdata/python_thin_cursor_reexec.pcapng` |
| JDBC thin / ojdbc11 (cached `PreparedStatement`) | **yes** | func `0x03` sub `0x4e` | `testdata/jdbc_thin_cursor_reexec.pcapng` |
| JDBC thin / **ojdbc6 11.2.0.4** (`PreparedStatement`) | **yes**, and not under either sub-op above | func `0x03` sub **`0x5e`**, statement length `0` | `testdata/ojdbc6_legacy.pcapng` |
| sqlplus / OCI thick (ordinary statement) | **no** — resends the full statement text on every run | func `0x11` sub `0x69` with SQL | `testdata/sqlplus_cursor_reexec.pcapng` |
| sqlplus / OCI thick, 4-byte dialect (`PRINT rc` on a REF cursor) | **yes** — it has no text to resend | func `0x03` sub `0x5e` in the **wide** header, no statement | `testdata/oci_refcursor_drives.hex` |
| sqlplus / OCI thick, **64-bit dialect** (`PRINT rc` on a REF cursor) | **yes**, same shape at this dialect's widths | func `0x03` sub `0x5e` in the **64-bit** header, no statement | `testdata/oci64_refcursor_drives.hex` |

So this is not an exotic shape: it is what every thin client does by default, and
python-oracledb reaches it without the caller asking for a prepared statement.

The ojdbc6 row is the counter-example that broke the "every thin client sends
`0x4e`" reading, and it is worth reading as a warning about sub-op tables in
general. That driver re-executes under the **parse** op, `03 5e`, with the
statement simply omitted — nothing in the header says "re-execution" except its
length field reading zero:

```
03 5e 06 02 80 60 01 03 00 00 01 01 0d 00 …   58 bytes, no SQL
      ^seq  ^options  ^cursor 3 ^flag ^sqlLen = 0
```

`IsPiggybackExecSQL` said yes (it tests the sub-op byte and nothing else), the
statement decoders found no statement, and that combination used to mean
"undecodable, forward it" — so from the **second** execution of a prepared
statement on, `read_only`, `block_ddl`, `ValidateOracleQuery`, the approval
patterns, the `queries` row and the quota all applied to the parse alone. The
two cases are now told apart on the wire rather than by sub-op
(`execNoStatementCursor`): a clean zero-length header plus a plausible cursor id
becomes `PiggybackExecNoSQLError`, the counterpart of `OALL8NoSQLError`, and both
execute handlers hand it to `handleCursorReexec`. The reading is consulted only
once the statement decoders have found nothing, and refuses the OCI wide header
and cursor `0`, so no frame that yields a statement today changes classification
— measured across the whole corpus in
`TestOJDBC6ReexecDoesNotDisturbTheParsePath`.

The same op in the **wide (OCI) header** is the fourth shape, and it stayed open
eight days longer than the thin one. `execNoStatementCursorAt` refused that
header outright — its cursor id does not sit where the thin walk looks — so a
SQL-less wide exec decoded as "could not find SQL text" and was forwarded
ungated, which on an OCI session is every re-execution of every cursor: a REF
cursor driven by `PRINT rc`, and an ordinary prepared statement re-run:

```
03 5e 0f 01 10   40 00 00 00 02 00 00 00   00 00 00 00 00 00 00 00   00 00 00 00
      ^seq ^pad  ^options     ^cursor 2    ^no pointer sentinel      ^sqlLen = 0
```

The id is the **second** of the two little-endian `uint32`s after the pad — the
eight bytes `execSQLLengthWideField` only ever had to skip, and so calls
"options". Where it sits was measured against two witnesses that share no code
with the walk: across the recorded corpus that field is zero on every wide exec
carrying a statement (a parse asks the server to allocate a cursor) and non-zero
on exactly the two that carry none, and those two ids are the ones
`refCursorIDsInBindOutput` reads out of the call responses recorded beside them,
in the same order. `execWideNoStatementCursor` reads it as narrowly as the thin
walk reads its own — the `[0x01][seq+1]` pad must fit, the statement's 8-byte
pointer sentinel must be **absent** (a SQL-less frame writes zeros there), and
the id must be non-zero and within `cursorReexecMaxID` — and hands the result to
the same `execNoStatementCursor` → `PiggybackExecNoSQLError` →
`handleCursorReexec` path the thin shape uses. No new policy; the frame simply
never reached the one that already existed.

Order mattered here and is worth keeping in mind for the next shape: the gap was
found *while* implementing the REF-cursor id reading, and closing it first would
have turned every sqlplus `VARIABLE rc REFCURSOR` / `PRINT rc` into the
`ORA-01031` that feature exists to prevent.
`TestIntegration_RefCursorFromSQLPlusUnderReadOnly` and
`TestIntegration_RepeatedStatementFromSQLPlusUnderReadOnly` hold both halves at
once, live: the drives are gated, nothing is refused as untracked, a repeated
read still returns its rows, and a repeated write is refused on the repeat
exactly as on the first execution. Both tests run on either client, and say
which dialect they ran against.

**The 64-bit dialect is the same shape at its own widths**, and it is the one CI
exercises. `execWide64NoStatementCursor` reads it:

```
03 5e 0d 00 00   00 00 00 00   0e 00 00 00 00 00 00 00   40 00 00 00   03 00 00 00   00 x16
      ^seq ^pad  ^last error   ^next sequence, an sb8    ^options      ^cursor 3     ^no sentinel,
                                                                                      no length
```

Two things differ beyond the widths, and both are measured: the sequence pad is
an eight-byte field where the 4-byte dialect spends one byte, and the statement
length behind the sentinel is the plain byte count rather than three times it
(this client sends plain lengths where the Instant Client sends 3x UTF-8 buffer
sizes — the same split the AUTH key/value fields have). The reading requires all
**sixteen** bytes where the sentinel and that length go to be zero, so the three
parses recorded in the same session stay parses.

Which of the three readings a session gets is asked of
**`session.clientWide64Encoding`** — read off the client's own AUTH Phase 1 by
`usesWide64OpHeader`, before any statement runs — and never sniffed from the
frame. It is that flag rather than `oerShape.fixedWidth64` because an exec
header is a *client* frame: the shape's flag describes the **server**'s summary
object, learned later and from the other direction, and it is what the
bind-output walk keys on instead. That split is not tidiness either way: the
three exec headers are each other's near-misses, and a frame offered two
layouts is a frame with two chances to yield a plausible cursor id — which,
resolved, gates it against another statement's grant and text.

The enforcement is pinned by **replaying** that recording through the real
intercept pipeline, in both directions, so the cursor id is learned off the
server's own responses exactly as it is live (`exec_no_statement_reexec_test.go`).
It is not pinned by a live ojdbc6 session, and that is a limitation rather than
a choice: **ojdbc6 cannot log in through dbbat at all**. Driven through the
`startOracleThroughProxy` fixture it dies in the AUTH exchange —
`Invalid Packet Lenght` at `T4CTTIoauthenticate.doOSESSKEY` — which reproduces
with this section's only pre-auth change reverted, so it is a separate and
older limitation of the AUTH leg on a v310 session. The recording exists
because the capture tool relays bytes rather than proxying them. See
`specs/todos/2026-09-19-03-oracle-ojdbc6-auth-fails-through-the-proxy.md`.

**None of them sends the SQL-less `OALL8` (func `0x0E`, SQL length 0)** the gate
was originally written against — that is the legacy pre-v315 framing of the same
idea. It is still handled (`decodeOALL8` → `OALL8NoSQLError`), kept as defence in
depth for older clients, but it was not observed from any client tested here.

###### And an actually pre-v315 client does not send it either

Measured 2026-09-19 with **ojdbc6 11.2.0.4** (Maven Central,
`com.oracle.database.jdbc:ojdbc6`, the oldest Oracle driver still reachable from
a package repository — the `com.oracle:ojdbc14:10.2.0.4.0` coordinate is a
554-byte licence stub) against Oracle 23ai Free, recorded with
`internal/proxy/oracle/capture_legacy_oall8_test.go`:

- the session negotiates **TNS version 310** (ACCEPT payload `01 36`), genuinely
  below the 315 boundary, and
- every statement it sends is still the piggyback exec — `03 5e`, and the
  `11 69`-stapled twin — in the `compressed/bare` shape the rewriter already
  covers. **No frame starts with `0x0E`.**

Oracle's own driver says the same thing about the name: in that jar,
`oracle.jdbc.driver.T4C8Oall` — the class named after OALL8 — builds a
`T4CTTIfun` of message type 3 with function code 94, i.e. **`03 5e`**. So the op
Oracle calls OALL8 is the one dbbat already locates, rewrites and proves live,
and `TTCFuncOALL8 = 0x0E` here names an older op that no observed client emits.
`decodeOALL8`'s layout for it has never been corroborated by a recording, which
is why `oall8RewriteEnabled` is off — see
`specs/todos/2026-09-16-11-oracle-tag-oall8-rewrite.md`.

That session did turn up a frame worth fixing, and it is now fixed: ojdbc6
re-executes a prepared statement as `03 5e` **with no statement text**, which is
neither of the two re-execution shapes below, and `handlePiggybackExec` used to
forward it ungated on the decode failure. It is the third gated frame — see the
ojdbc6 row and the paragraph under the client table above. The recording is a
corpus fixture (`testdata/ojdbc6_legacy.pcapng`), which it could not be while
`frameCarriesStatement` counted that frame as statement-carrying and the locator
rightly found nothing in it to locate.

Adding it to the corpus caught one more thing, unrelated to the gate: a pre-v315
Accept is **32 bytes end to end**, so `acceptNegotiatedSDU` requiring room for
the v315+ ub4 at `[32:36]` refused an Accept whose legacy ub2 at `[12:14]` says
8192 plainly. The length guard is now the legacy field's and the ub4 is
bounds-checked where it is read, so an ojdbc6 session can be tagged at all.

**Three frames are the whole gate.** There used to be a fourth reading, and
the intent behind it was sound — *a fetch arriving with no query in flight is a
re-execution, so gate it like a statement, while a fetch continuing a query
already in flight is left alone*. What it was wired to was not: the decoder
(`decodeOFETCH`) read a cursor id as a big-endian `uint16` at bytes 1..3 of a
message-type `0x11` frame, but `0x11` is the TTC **piggyback message type** and
bytes 1..3 are (function, sequence). A histogram of every client-side TTC op in
`testdata/*.pcapng` settles it: every `0x11` frame on the wire is `11/69`
(close-cursors) plus one `11/6b`, while every real fetch is message type `0x03`
function `0x05` (`TNS_FUNC_FETCH`) — 15 of them in `dbeaver.pcapng` alone. So no
Oracle client ever sent the frame the gate watched; the only frames that reached
it were piggybacks being misread, which is how the bundled OCI client's first
message became "a re-execution of cursor 27396" (see "Two OCI encodings, not
one"). The decoder, the handler and its tests are deleted.

Wiring the gate to the real `03/05` fetch remains available to whoever wants it:
the cursor id and fetch count are compressed ints after the header, and
`dbeaver.pcapng`, `python_thin.pcapng` and `sqlplus_cursor_reexec.pcapng` all
carry them. It was **not** done here on purpose. It is a behaviour change on the
hot path — the blast radius is "a fetch with nothing in flight", and refusing
there on a false positive breaks ordinary read-only work — so it needs the
false-positive rate measured against a live suite before it can be turned on.

Frame layout (`decodeCursorReexec`), identical for both sub-ops:

```
[0]    0x03            piggyback
[1]    0x4e | 0x04     sub-op
[2]    seq             TTC sequence number
[3]    0x00            present only from TTC version 18 (v315+) on
[4..]  cursorID, rowsToFetch, execOptions, execFlags   — TTC compressed ints
```

The four integers must consume the frame exactly; a trailing byte means it is
some other sub-op and it is left alone.

#### A re-execution carries its binds, and an executemany carries all of them

The four integers behind a `03 04` / `03 4e` header are the cursor id, the
iteration count and two option words. A statement with binds does not end
there: python-oracledb thin (`_write_reexecute_message`) and go-ora
(`Stmt.write`) both follow them with one row per iteration, each the `0x07`
row-data marker and the values. `decodeCursorReexec` used to demand that the
frame end after the four integers, so every re-execution of a statement with
binds was refused as "not a re-execution" and went upstream **unlogged and
ungated**. Measured on a real session (2026-11-23): an `execute()` loop of 3 757
`UPDATE`s was recorded as the 8 parses among them, each with the binds of its
first row and `rows_affected = 1`.

An `executemany` is the same idea on the parse: one `03 5e` whose `al8i4[1]`
(the array behind the statement text) is the iteration count, and whose tail
holds that many bind rows behind the bind metadata. `extractExecBinds` reads
exactly that many from the tail; a call that also fetches is a query, where
`al8i4[1]` is the prefetch size and one bind row follows. The second run of an
executemany on the same cursor is a `03 04` with the iteration count and all
the rows.

What is stored: `parameters.values` is the first bind row, and an execution of
more than one iteration also carries `parameters.batch` (every row, at most
1 000), `batch_size` and `batch_truncated`. `rows_affected` is the server's
total over the batch. Recording: `testdata/python_thin_array_dml.pcapng`
(`TestCapture_PythonThinArrayDML`, synthetic values), replayed by
`array_dml_replay_test.go`.

**NVARCHAR2 / NCHAR.** A column whose describe carries charset form 2
(`csfrm`, the national character set) sends its values in the database's
national charset, AL16UTF16 on Oracle Free, i.e. UTF-16BE. dbbat decodes those
to text instead of storing the UTF-16 bytes as hex (an NCHAR keeps the server's
blank padding). Recordings: `testdata/python_thin_nvarchar2.pcapng` and
`testdata/go_ora_nvarchar2.pcapng` (`TestCapture_PythonThinNVarchar2`,
`TestCapture_GoOraNVarchar2`; a VARCHAR2, NVARCHAR2 and NCHAR column holding
`Bâtiment 1`), replayed by `national_charset_replay_test.go`.

An **NCLOB** is decoded the same way when its value is inline on the wire. A
thin client (go-ora's default) asks for LOB bodies up front, and the row then
carries the value, in AL16UTF16: `testdata/go_ora_lob.pcapng` holds
`TO_NCLOB('nn')` as `006e006e` under a describe with csfrm 2, captured as `nn`
(`TestThinLOBFetchCarriesTheContentInsteadOfALocator`). Where only a locator
travels (python-oracledb thin, sqlplus, JDBC thin's locator part) there is no
value to decode and the column is the `<CLOB locator>` marker, as for any CLOB.

A python-oracledb DML re-execution is answered by a **standalone** `0x04`
reporting success without the end-of-call bit, which no reading accepted. It
completes the call now outside a row stream, under the same bounds
`findPlausibleOERInResponse` applies (`completeFromStandaloneStatusOER`);
`TestDumpReplay_BitlessStatusOEREndsItsCall` checks across the corpus that every
packet it accepts is the server's last before the client speaks again.

#### Learning the cursor id

Only the legacy `OALL8` carries the cursor id on the *request*. The piggyback
exec (`0x03`/`0x5e`) and the JDBC exec (`0x11`/`0x69`) send the SQL with no id —
the **server** allots one and reports it back — so without reading the response
dbbat has a statement with no id and, later, an id with no statement.

`learnCursorID` reads it off the responses to each execute
(`findCursorIDInResponse`): the OER's seventh field. The reading is anchored
rather than trusting — seven compressed ints, a non-zero call status, error code
success or ORA-01403, a sequence number inside its 16-bit field, a 16-bit cursor
id — because a run of row bytes can otherwise parse as an OER.

The call-status bound came last, from Oracle 18c XE. Its QueryResult for
`SELECT :1 AS a, … :5 AS e FROM dual` carries, inside the fifth column's
describe, a `0x04` whose compressed reading is status 0, sequence 7, error 0,
cursor 2, 70 bytes ahead of the call's real OER (status 1, ORA-01403, cursor 8).
The scan took the first one, filed the statement under cursor 2, and every
re-execution named 8, a cursor dbbat did not hold (ORA-01031 under a
restrictive grant). The fixed-width reading already refused a zero status; a
real OER never reports one in either encoding. Replayed from the 18c nightly's
own capture in `cursor_learning_18c_replay_test.go`.

It has three sources, and they are **ranked** rather than raced
(`cursorIDSource`):

| Source | What it is |
|---|---|
| `call_boundary` | Byte 0 of the packet, under `decodeOERAt`'s own anchors — the end-of-call bit on the compressed encoding, the RetCode anchor plus the status bounds on the fixed-width one. The object whose purpose is to end the call, at the one offset the router already treats as a function code rather than as data. |
| `scan` | The anchored scan (`findPlausibleOERInResponse`, which starts at offset 1) on a packet that structurally carries the call's OER: the standalone OER message, the Response's embedded one behind the return-parameter block, or the OVERSION answer an execute-with-version piggyback is answered by — all three measured. |
| `describe_scan` | The same scan on a packet that cannot carry the call's OER at all — above all the QueryResult whose payload is the server's describe records. Usually the genuine OER a thin client's response bundles behind them, occasionally junk (17744); never the object that ends the call. |
| `mid_stream_scan` | The scan run while rows are on the wire. The weakest evidence dbbat accepts. |

A reading replaces the stored id only when it is **stronger**. Two things that
are not readings at all outrank every source and are never second-guessed: an id
the client's own request carried (the legacy `OALL8`) and one read out of a
call's bind output (a REF cursor).

> **This used to be a flat one-shot** — the first accepted value won and the
> cursor was never re-read — which kept the scan from churning the id against
> row-stream bytes for the rest of a fetch. That property was worth keeping; the
> rule was the wrong way to get it, because the *first* value also won when it
> was the worst one available. Measured live against Oracle Free 23ai, a sqlplus
> fetch whose own end-of-data terminator correctly named cursor **2** ran on a
> session holding **17744** — latched before the terminator arrived and never
> revisited. 17744 is inside `cursorReexecMaxID` and passes every bound the scan
> applies; nothing distinguishes it after the fact.
>
> Where it came from matters, because the obvious bound does not reach it. It
> was **not** scanned out of row bytes: it came off the `QueryResult`'s
> **describe records**, on the packet that opens the fetch — and `learnCursorID`
> runs before `handleQueryResultV2`, so `rowStreamActive()` is still false
> there. A blanket "never learn mid-stream" would have left 17744 exactly where
> it was. That is also why the out-of-stream scan ranks below `call_boundary`
> rather than beside it: "outside a row stream" means "not row data", not
> "trustworthy".
>
> That id is what `rememberCursor` files the statement under, so it is what a
> later re-execution naming a recycled id is gated against — the wrong
> statement's SQL, silently, rather than the fail-closed refusal an *unknown*
> cursor gets. The ranking keeps the original property (a scan hit never
> outranks a scan hit at its own rank or above, so row bytes still cannot churn
> the id) while letting the server's own terminator correct a guess made before
> it arrived. A correction also **drops the entry the wrong id was filed
> under**, so no stale mapping is left waiting for the server to recycle that
> id.
>
> Byte 0 was not read at all before this: `findPlausibleOERInResponse` starts at
> offset 1, so an OCI fetch's terminator — which sits at byte 0 of its own
> packet — never had a say, and a mid-stream scan hit did. Reading it also
> learns **8 ids the testdata corpus previously learned none for**, every one of
> them on a sqlplus session.
>
> The `describe_scan` rank itself is 2026-09-21-06's addition, and it is
> deliberately **not a refusal**, for two measured reasons. A client that
> re-executes between the QueryResult and its terminator would otherwise meet
> `refuseUnknownCursor`; and on the thin clients the same packet carries the
> **genuine** OER bundled behind the describe records — which is how most
> thin-client ids are learned, 107 of the corpus's 176. The rank only says the
> reading is a guess about *where* the OER sits, so any later reading of any
> other kind outranks it (a second `scan` hit on an OER-carrying packet can,
> where two `scan` hits never could). What it does **not** tighten is the
> mid-fetch diagnostic anchor (`midFetchOERNamesTheStreamingCursor`): the
> streaming-cursor reference for every mid-fetch failure fixture is learned at
> exactly this rank — the QueryResult's own bundled summary — and refusing it
> there drops genuine ORA texts, which the corpus pins.

The measurement behind all of that is reproducible from the tree:
`TestDumpReplay_CursorIDLearningSource` replays all 33 recordings and reports
where each of the 176 learned ids comes from (8 `call_boundary`, 60 `scan` — 51
off a Response, 9 off an OVERSION piggyback —, 107 `describe_scan`, **1**
`mid_stream_scan`), and `TestIntegration_OCIRowCaptureCarriesRealColumnNames`
pins the live case — that session now logs `cursor_id=17744 source=describe_scan`
followed by `cursor_id=2 source=call_boundary previous_cursor_id=17744`.

The single `mid_stream_scan` is why the fix is a ranking and not a refusal: it is
dbeaver's JDBC catalog SELECT, whose end-of-call OER arrives six packets into its
own row stream, and the id it names is the one the client then fetches by. A
blanket "never learn mid-stream" would have stopped learning for that shape
entirely.

The same scan reads the **fixed-width** OCI encoding of that OER, under the same
bounds plus that encoding's own RetCode anchor; which encodings are offered come
from the session's learned `oerShape`, and the check is **symmetric** — a client
known to speak compressed integers is never scanned for a fixed-width block, and
a client known to speak fixed-width is never offered the compressed reading
(measured as free: none of the 22 ids the corpus learns on fixed-width sessions
is ever read as compressed). Until the fixed-width reading landed, cursor-id
learning was blind on every OCI session — see "The OCI client, on every shape"
below.

Query completion out of a row stream shares that same scan; see "the OER
end-of-call bit is not universal" below.

Every one of those bounds is load-bearing in **both** directions. Too loose and
row bytes are mistaken for the OER; too tight and the genuine OER is skipped and
the cursor is never learned. That second failure is not theoretical:

> **The sequence-number bound used to be 255**, on the belief that TTC numbers
> calls with a byte that wraps. It does not. That field is the end-to-end ECID
> sequence (`SummaryObject.EndToEndECIDSequence` in go-ora), a **uint16** that
> counts up across the whole session. A session crosses 255 after a few dozen
> statements, and from there every OER was rejected — learning silently switched
> off for the rest of the session.
>
> It did not show up as an unknown cursor, which is why it survived. Oracle
> **recycles cursor ids**, so the re-executions that followed found a *stale*
> tracker entry and resolved to whatever statement last held that id: the gate
> ran the wrong SQL and `/queries` recorded the wrong SQL. Caught mid-churn,
> five runs of `SELECT 1 AS n FROM dual` were all gated as
> `SELECT 35 AS churn FROM dual`.
>
> The sequence bound is fixed, and so is the masking mechanism: dbbat now
> decodes the client's whole close list (below), so a cursor the client closed
> leaves the tracker instead of lingering to answer for a recycled id, and an
> overwrite that changes the SQL behind an id is logged at WARN
> (`cursor id recycled onto a different statement`) instead of passing silently.

##### Learning a REF cursor's id: the one that never rides an OER

Everything above reads the id off the response to a statement dbbat **saw
parsed**. A `SYS_REFCURSOR` has no such statement on the wire:

```sql
PROCEDURE dbbat_learn_refcur(p OUT SYS_REFCURSOR) AS
BEGIN
  OPEN p FOR SELECT LEVEL AS n FROM dual CONNECT BY LEVEL <= 5;
END;
```

`OPEN p FOR …` runs inside the procedure body. The server allots the cursor
while executing the call — `BEGIN dbbat_learn_refcur(:1); END;` — and reports its
id in that call's **bind output**, not in an OER the scan looks at. Until dbbat
decoded that, every fetch the client drove on the cursor named an id the tracker
did not hold and took the same route as any other unidentifiable execution
(`refuseUnknownCursor`): forwarded with a WARN under a permissive grant,
**refused with `ORA-01031`** under one carrying `read_only`, `block_ddl` or
approval patterns. The rule was right and the outcome was wrong — a REF cursor is
how PL/SQL returns a result set, and `read_only` is the most common restrictive
grant there is.

`refCursorIDsInBindOutput` (`internal/proxy/oracle/refcursor_bind.go`) reads the
id instead. **Four recordings came first**
(`internal/proxy/oracle/capture_refcursor_test.go`): go-ora, python-oracledb
thin, JDBC thin and sqlplus, each calling the same procedure three times so the
server hands out a fresh id per `OPEN` and a locator that latched onto the first
would be caught.

The id is the last field of a **REF cursor descriptor**, and that descriptor is
byte-for-byte the describe body dbbat already parses (`describe.go`) with the
cursor id appended — `RefCursor.load` and `case 16:` in go-ora's `command.go` are
the same field list:

```
[0x07]                      bind-output message
  len        byte
  maxRowSize int(4)
  colCount   int(4)
  [1 byte]   colCount x column-describe record
  dlc
  int(4) int(4)      TTCVersion >= 3
  int(4) int(4)      TTCVersion >= 4
  dlc                TTCVersion >= 5
  cursorID   int(4)  <- the REF cursor
```

`int(n)` is a TTC compressed integer on a thin session and `n` fixed
little-endian bytes on an OCI one — the width is go-ora's `GetInt(n, …)` at that
call site, and it only ever matters in the second encoding. See the sqlplus
paragraph below.

On a call's **first** execution that message is preceded by the IO vector
(`0x0b`), which names each bind's direction; on a re-execution it is the
payload's leading byte. Both are walked — never scanned. A scan here would be the
wrong tool twice over: a `0x07` message is also what carries ordinary row data,
and a wrong id planted in the tracker lets a fetch resolve against another
statement's grant and text, which is worse than the refusal it replaces. So the
walk is bounded the way `findPlausibleOERInResponse` is: every column type must
be a known `TNSType`, the id must be a plausible 16-bit cursor, and the walk must
**land** on the message that follows the block (the summary object `0x04`, or the
return-parameter message `0x08` — the two measured). Anything else learns
nothing.

What makes the field the *right* one rather than merely a consistently decoded
one is agreement with the client: `TestDumpReplay_RefCursorIDsMatchTheCursors
TheClientDrives` requires every id read out of a bind output to be the id the
client's very next frame drives — three drives, three independent driver
implementations (go-ora 2/7/5, python-oracledb thin 4/2/4, JDBC thin 4/4/4).

The false-positive half is measured too, and it is where the **at least one
column** bound comes from. go-ora's `RefCursor.load` tolerates a zero column
count — it simply skips the loop — and so did this walk, which meant a
descriptor with no columns was accepted on nothing but "a short run of small
integers ending on a nonzero one that lands on a message byte": fifteen bytes,
all but one of them zero, used to yield cursor 3. That is reachable rather than
theoretical, because the session gate offers this walk **every** bind-output
response arriving while a PL/SQL call is in flight — and a call with ordinary
scalar OUT parameters is one. An id planted from such a response would be
attributed to the call, and `rememberCursor` overwrites, so it could displace a
tracked statement's text with an anonymous PL/SQL block's — and a block passes
`read_only` where the statement it displaced might not have. Requiring a column
restores `isKnownTNSType`'s alignment proof as a mandatory bound on every
accepted descriptor, and costs nothing real: a `SYS_REFCURSOR` is a query's
result set, and no recording holds one with zero columns.

So the shape is recorded rather than argued about.
`go_ora_scalar_outbinds.pcapng` and `python_thin_scalar_outbinds.pcapng` call
`BEGIN dbbat_cap_scalarout(:1, :2, :3); END;` — `OUT NUMBER`, `OUT VARCHAR2`,
`OUT NUMBER` — three times each, and `TestScalarOutBindsYieldNoRefCursorID`
requires real bind-output responses in them and not one id out of any.
Everything else is swept by `surveyCorpus` minus the three REF-cursor fixtures,
so a recording added to `testdata/` is opted into the false-positive sweep
automatically instead of being silently exempt.

**What the learned cursor stands for is the call**, annotated:

```
BEGIN dbbat_learn_refcur(:1); END; /* dbbat: a SYS_REFCURSOR this call returned;
the cursor's own statement was opened inside the procedure and never crossed the wire */
```

The `SELECT` inside the procedure is not something dbbat can know. The call is,
it is the statement the grant already gated once, and it is the right thing to
charge this execution's quota and `/queries` row to. The note is a SQL comment,
like `partialStatementNote`, so the static validators and the approval patterns
match exactly what they matched when the call itself ran, while `/queries` stops
implying dbbat saw a statement it never did.

Two gates keep the locator where it belongs (`learnRefCursorIDs`): it runs only
while the in-flight statement is a PL/SQL call — `BEGIN`, `DECLARE` or `CALL`,
the only shapes that can carry an out-bind — and never while that statement is
itself a learned REF cursor, whose annotated text starts with the call's `BEGIN`
but whose response is its own row stream.

**sqlplus sends the same field list in the fixed-width OCI encoding**, and the
walk reads both. Where a thin client sends TTC compressed integers, an OCI one
sends little-endian integers of a per-call-site width — the same split the
summary object already has (`decodeOERFixedFieldsAt`). `dcursor` carries it:
`intw(width)` reads `width` fixed bytes on an OCI session and a self-sizing
compressed integer otherwise, and every call site above names the width go-ora
reads that field with. Three things differ from the compressed record and all
three are measured, not inferred: the scale is a single **signed byte** whatever
the type (0x81 is the -127 float sentinel, seen on `1/3`), a DLC's length is four
bytes (seen on a column whose 16-byte object type OID is the only non-null one in
the corpus), and the three trailing integers 23ai appends for a thin client are
simply absent.

Which encoding to read is asked of the session's learned `oerShape.fixedWidth`
and **never sniffed from the payload**, exactly as the OER decoder does it. That
is what keeps a thin client's bytes from being offered a second layout to be
mistaken for, and
`TestRefCursorBindOutputIsReadInTheSessionsOwnEncodingOnly` holds it from both
sides: each recording decodes under its own shape and yields nothing under the
other.

The OCI evidence is the same evidence, in the same shape. `TestDumpReplay_
OCIRefCursorIDsMatchTheCursorsTheClientDrives` pairs
`testdata/oci_refcursor_bind_output.hex` with
`testdata/oci_refcursor_drives.hex` — the `PRINT rc` frame recorded after each
response, picked by position rather than by decoding it — and requires each
learned id (2, 5) to be the id that frame drives.
`testdata/oci_scalar_outbind_bind_output.hex` is the false-positive half, and it
matters more here than on the thin path: the fixed-width encoding spends four
zero bytes where the compressed one spends a single `00`, so a call's bind output
is a far longer run of zeros for a drifting walk to find a descriptor in. Not one
id may come out of it. `TestIntegration_RefCursorFromSQLPlusUnderReadOnly` runs
the whole path live.

The drive itself is gated, and only became so once the id above was learnable.
It is an exec op in the wide header declaring no statement, which
`execNoStatementCursorAt` used to refuse to read — so the frame reached neither
`refuseUnknownCursor` nor the grant, and from the second execution of any cursor
on an OCI session every statement-shaped control applied to the parse alone.
`execWideNoStatementCursor` closes that (see "Cursor re-execution"), and
the live test now requires both `PRINT rc` drives to reach the re-execution gate
with nothing refused as untracked. The order mattered: gating the drive before
the id was learnable would have turned every sqlplus REF cursor into the
`ORA-01031` this feature exists to prevent.

##### The 64-bit dialect reads the same field list, and not the same way

"The OCI encoding" is two encodings (see "Two OCI encodings, not one"), and both
halves above were the **4-byte** one only. Measured 2026-09-20 by running the
live test against each client in turn, the 64-bit one — the sqlplus bundled in
`gvenzl/oracle-free:23-slim`, which is the client CI uses — learned no REF
cursor id and therefore gated no drive: the pre-feature behaviour on the
visible side, the same ungated re-execution underneath.

The drive half is the header reading above at this dialect's widths. The
bind-output half could not be the walk above widened. Recorded from one live
session (`capture_oci_fixtures_integration_test.go`):

- the IO vector's fixed header is **50 bytes** where the 4-byte dialect spends
  22, and its bind count sits at a different offset;
- the descriptor header is the same field list at the same widths, plus one byte
  before the first column record — which turned out to be that record's own lead
  byte rather than a header field, see below;
- the descriptor's **trailing block is byte-for-byte identical** — the describe
  timestamp, four integers, an empty DLC, the cursor id;
- and the per-column record in between is 25 bytes longer.

###### Where those 25 bytes sit

For a while, nowhere that could be written down. The first recording's describe
held exactly **one** column with a type OID, and it was also the only column
with a schema name, the only one with a type name, and the **last** column of
the query — so every byte the record spent differently on it was equally "the
object column's", "the column with an OID's" and "the last column's". Any
placement consistent with the seven scalar columns was consistent with that one
too, and shipping a field walk would have meant shipping offsets no recording
could falsify. Hence the walk that shipped first: header-driven at both ends,
anchoring the middle on the trailing block's own signature — a DLC of exactly
seven bytes carrying an Oracle DATE — and validating by landing.

The recording that closed it (2026-09-22) added a **second** describe to the
same session — `ociDescribeTypedQuery` — whose six columns separate those
effects one by one: three object types at type-name lengths **13**, **7** and
**33** and name lengths 3, 1 and 7; a `SYS.XMLTYPE`, the same shape again at a
*schema* length of 3 against `SYSTEM`'s 6; a CLOB, which carries none of the
three although its type is not scalar either; and an ordinary NUMBER placed
**last**. It is a query of its own rather than five more columns on the first
one because with a CLOB and an XMLTYPE in the select list the row capture of
that fetch comes back empty — a separate defect, filed as
`specs/todos/2026-09-22-03-oracle-row-capture-drops-every-row-of-a-fetch-carrying-a-lob.md`.

The record then comes apart cleanly, and every width below is read off a column
whose value for that field is non-zero — runs of zeros decide nothing and were
not asked to:

| | 4-byte dialect | 64-bit dialect | pinned by |
|---|---|---|---|
| lead flag | — | **1 byte, before every record** | see below |
| type, flag, precision, scale | 4 | 4 | `NUMBER(10,2)`, and `1/3`'s 0x81 |
| maxLen | 4 | 4 | 4000 on a `VARCHAR2(4000)`, 2000 on the object |
| maxNoOfArrayElements + contFlag | 5 | **12** | the type OID's length, 12 bytes past maxLen on four object columns |
| type OID | `[len ub4][CLR]` | same, **plus 11 bytes when absent** | see below |
| version | 2 | **1** | the object columns, whose version is 1 |
| charsetID | 2 | 2 | 873 |
| charsetForm | 1 | **2** | 1, between charsetID and a maxCharLen of 4000 |
| maxCharLen, oaccollid | 8 | 8 | 4000 and 16382 |
| allowNull, v7 name length | 2 | 2 | |
| name, schema, type name | 3 DLCs | 3 DLCs | `O`/`OBJ`/`OBJLONG`, `SYS`/`SYSTEM`, `XMLTYPE`/`DBBAT_CAP_OBJ`/… |
| trailing block | 18 | **24** | measured whole: only its first byte is ever non-zero |

The fixed part is then a constant **87** bytes with the three DLCs empty and
**76** with them present, across every column of both describes — which is what
turns "a layout consistent with one record" into a measurement.

Two of those rows are worth their own sentence.

**The lead flag** is the extra byte that was first measured *before the first
record*, and it is not a header field. Read as a trailing flag, the eight
records of the original fixture come out with two different tail lengths — 25
bytes on the seven scalar columns, 23 on the object one — for no reason any
field could supply. Read as a **lead** byte, every tail is 24 and the record
differs only in its DLC payloads. Its value is set on every column without a
type OID and clear on every column with one, in both describes; the `TAIL`
column is what says this is not "another record follows", because it is last and
carries the flag set, while `X` two columns earlier carries it clear. The walk
keys on the OID's own length field rather than on this byte, because that field
is a value it reads and validates a CLR against.

**The eleven bytes an absent type OID costs** are the one part of this record
that is not a field list. The distance from maxLen to `version` is 33 bytes on a
column carrying a 16-byte OID and 27 on one carrying none, while the OID's CLR
is 17 — so the absent case spends six more than removing the CLR accounts for,
and the length field cannot simply move, because four object columns pin it
twelve bytes past maxLen. No fixed layout fits both. What the corpus cannot say
is *why*: the eleven bytes are zero wherever they appear, so "padding an absent
DLC" and "an inline area a present OID displaces" are the same bytes, and
`wide64TypeOID` says so instead of picking one. It is the field's own, not every
empty DLC's — the descriptor's trailing empty DLC, in the same payload, costs
four bytes and nothing else.

So the column records are now **walked**, in both places that need them:
`parseColumnDescribes` reads this dialect's describes (it used to be handed the
4-byte layout — `describeWireLayout` keyed on `fixedWidth` alone — misalign on
the first record and return nil, dropping every one of that session's row
captures back to `scanAndPadColumnNames`), and the bind-output walk reaches the
cursor id *through* the records rather than around them, which lets it use
`isKnownTNSType` as the alignment proof the anchored version could not.
`TestOCI64DescribeRecordsParse` holds the first to the bar
`TestOCIDescribeRecordsParse` sets for the 4-byte dialect: every name and every
type of **both** describes, against the same two expected column lists the
4-byte dialect's test uses — two marshalings of the same two queries, so the
reading that says they agree is the reading that says both walks are right.

What has not changed is what happens when the walk is wrong: everything after
the records must still decode and the block must still **land** on the message
that follows it, so a layout this gets wrong yields *no id*, which is the
behavior the dialect had before. It does not yield a different number.
`TestOCI64DecoyTailSignatureIsWalkedStraightPast` keeps the old anchored reading
alive in the test file for one job — proving that the decoy it plants is one
that reading actually fell for.

> A `SYS.XMLTYPE` column reports TTC type **58**, which `isKnownTNSType` did not
> cover. That is a finding from this fixture and not a 64-bit one: under *all
> three* encodings, a query with an XMLTYPE column anywhere in its select list
> had its whole describe discarded and captured its rows under the scanner's
> guesses. See `tnsTypeOPAQUE`.

The cross-check is the same cross-check, and it is falsifiable because the ids
differ: `TestDumpReplay_OCI64RefCursorIDsMatchTheCursorsTheClientDrives` pairs
`testdata/oci64_refcursor_bind_output.hex` with
`testdata/oci64_refcursor_drives.hex` and requires the learned ids (3, 2, 3) to
be the ids those `PRINT rc` frames drive, in order.
`testdata/oci64_scalar_outbind_bind_output.hex` is the false-positive half and
`testdata/oci64_parse_execs.hex` the drive reading's, and
`TestIntegration_RefCursorFromSQLPlusUnderReadOnly` runs the whole path live on
whichever client the runner has.

> **Those fixtures are recorded through dbbat, not through the capture relay,
> and that is a finding rather than a preference.** The 64-bit op header carries
> an eight-byte field that `usesWide64OpHeader` validates as "this header's own
> sequence plus one". Through dbbat it is exactly that. Through a bare relay to
> the same server, the same client writes its own sequence there instead — the
> session is one TTC message shorter, because dbbat's AUTH rewrite makes it do
> the two-phase O5LOGON it skips talking to the server directly. Without that
> byte the close-cursors list does not decode, the exec stapled behind it is
> never found, and a drives fixture recorded off a bare relay cannot be replayed
> through the code it exists to pin. The 4-byte dialect's `[0x01][seq+1]` pad
> holds either way, which is why its fixtures were never affected.

#### Closing cursors

A client tells the server it is done with cursors through the **close-cursors
piggyback** — message type `0x11` (`TNS_MSG_TYPE_PIGGYBACK`), function `0x69`
(`TNS_FUNC_CLOSE_CURSORS`). It is a *list*, and clients batch: `dbeaver.pcapng`
closes three cursors in one frame.

```
[0]    0x11            message type: piggyback
[1]    0x69            function: close cursors
[2]    seq             TTC sequence number
[3]    0x00            token byte — 23ai-era clients only
[..]   0x01            pointer flag
[..]   count           TTC compressed int
[..]   count x id      TTC compressed ints
[..]   (optional)      the next TTC message in the same packet
```

Unlike a re-execution the list is **not** required to consume the frame: a
client with a statement to run staples that execute behind the close list in the
same packet (`… 03 5e <execute>`), which is the same frame dbbat also reads as
the JDBC/DBeaver execute. Wire order is closes first, and dbbat follows it, so
the tracker drops an id before the execute behind it can be handed the same one.
What *is* required is that the list itself be complete and plausible — pointer
flag present, bounded count, every id inside 16 bits — because a half-read list
would evict cursors the client still holds, and an entry evicted early turns a
correctly-gated re-execution into ORA-01031.

> **Func `0x03` sub-op `0x09` is the session logoff, not a cursor close.** dbbat
> read it as one, taking the byte after it — the TTC sequence number — for a
> cursor id, so every session teardown evicted an unrelated tracker entry while
> the real close lists went unread. Every recording in `testdata/` carries
> exactly one of these frames, as the last thing the client sends, three or four
> bytes long: there is no room in it for a cursor id at all.

sqlplus (OCI thick, and by extension SQL*Developer via the OCI driver and
Instant Client generally) sends the same op in the **wide** encoding — the same
shape the AUTH path already knows (`payloadUsesWideKVEncoding`,
`replaceAuthKVValueWide`):

```
[0]    0x11            message type: piggyback
[1]    0x69            function: close cursors
[2]    seq             TTC sequence number
[3]    0x01            constant
[4]    seq+1           the NEXT TTC message's sequence number
[5..12] fe ff ff ff ff ff ff ff   8-byte pointer sentinel
[13..16] count          uint32 little-endian
[17..]   count x id     uint32 little-endian each
```

The two bytes at `[3..4]` were not guessed at: pinned against every
close-cursors frame in `testdata/sqlplus_cursor_reexec.pcapng` (client frames
9, 12, 14, 16) plus the piggyback execute-with-SQL header (func `0x03` sub
`0x5e`) stapled behind three of them, whose own header carries the identical
two-byte pad ahead of its own sentinel — the first byte is always a constant
`0x01` and the second always equals *that header's own* sequence number plus
one, i.e. the sequence number the next TTC message on the wire will carry.
That makes it the wide framing's own header padding, not something specific
to the close-cursors op, and `decodeCloseCursors` validates the shape (not
just skips two bytes) before reading the count and ids as little-endian
uint32s. The guards mirror the thin path exactly — bounded count, every id
inside 16 bits, enough bytes for the whole list — and a payload that doesn't
fit either shape still returns `ErrNotCloseCursors` and deletes nothing.

This is defense in depth rather than something load-bearing: sqlplus never
re-executes by cursor id (it resends the statement text every run, see the
client table above), so a tracker entry it leaves unread cannot mis-resolve a
re-execution. What it bounds is a tracker that would otherwise grow for the
life of a long OCI session, and a mixed deployment where some *other*
OCI-based client re-executes by id.

There is deliberately **no cap** on `s.tracker.cursors`. A cap only buys memory,
and every entry it evicted would convert a correctly-gated re-execution into a
refusal. Instead `TestIntegration_CursorIDLearningMissRate` asserts the tracker's
peak size stays far below the 40 cursors its statement-cache-churn workload
opens and closes.

One gotcha the fixtures pinned: the OER **end-of-call bit is not universal**.
On the successful calls the first fixtures covered, go-ora's connections carry
`CallStatus 0x10005` and python-oracledb's carry `CallStatus 1–2`. That is why
`decodeOERFieldsAt` is split out of `decodeOERAt` — the strict decoder, which
demands the bit, cannot see those OERs at all.

**It is not a client trait either, and reading it as one cost a second set of
data.** `testdata/python_thin_failed_stmt.pcapng` and
`testdata/go_ora_failed_stmt.pcapng` record the same six failures on each
client (regenerate with `go test -tags capture -run 'TestCapture_.*FailedStatements'`),
and the bit follows the *call*, identically on both:

| Failing statement | ORA | `CallStatus` (both clients) | Bit |
|---|---|---|---|
| `DROP TABLE` of a missing table | 00942 | `0x10001` / `0x10005` | yes |
| `SELECT` against a missing table | 00942 | `5` | no |
| `INSERT` violating a unique key | 00001 | `1` / `5` | no |
| `SELECT 1/0` — fails producing the row | 01476 | `1` | no |
| PL/SQL `RAISE_APPLICATION_ERROR` | 20001 | `1` | no |
| PL/SQL block that will not compile | 06550 | `1` | no |

Every one of them arrives as a **standalone func `0x04`** after a marker
exchange — never embedded in a Response — so `handleOERStatus` is where a
failure's text is won or lost, and until this was measured it was lost on
*every* client, go-ora included: five of the six shapes were dropped by
`decodeOERAt`, the statement stayed pending, and the next statement's
`flushPendingQuery` closed it as a **success with no error at all**.

`decodeErrorOER` is what reads them now. It does not loosen an anchor; it
replaces the bit with the proof `decodeTTCResponse` is held to — a real error
code inside Oracle's range, a printable `ORA-`/`PLS-`/`TNS-` diagnostic in the
tail, and that diagnostic **naming the very code the fields reported**
(`ORA-00942` for 942, `ORA-06550` for 6550). A run of row bytes that decoded as
seven ints would also have to be followed by the ASCII spelling of the number
its fourth field landed on. It is errors-only — a bit-less standalone OER
reporting success or ORA-01403 has no diagnostic to prove itself with, so
`decodeErrorOER` will not touch it. For the fixed-width OCI encoding that gap is
closed separately, by `decodeFixedStatusOERAt`; see "a successful call on an OCI
client" below.

Cursor-id learning never required the bit. Query completion did, and that cost
real data: for a full release every INSERT/UPDATE/DELETE run by a
python-oracledb thin client fell through `handleResponse`, stayed pending, and
was closed only by the *next* statement's `flushPendingQuery` —
`rows_affected` NULL and a `duration_ms` measuring the client's think time (one
live UPDATE was logged at 74 s because the session then sat idle). A session
whose last statement was such a DML had it sealed by `cleanup()` instead, timed
to the disconnect. dbbat was reading cursor 4 off the very OER whose
`CurRowNumber` it refused to believe.

Both callers now share one anchored scan, `findPlausibleOERInResponse`, and what
separates them is **where** they may run it, not how far they trust the same
bytes:

| Path | Bit required? | Why |
|------|---------------|-----|
| `handleOERStatus` (standalone func `0x04`), **reporting success or ORA-01403**, compressed encoding | **yes** | routed on byte 0 alone, so any row-value length prefix of `0x04` arrives claiming to be an OER, and a status carries no text to prove itself with |
| `handleOERStatus`, same, **fixed-width (OCI) encoding**, outside a row stream | no — there is no bit to demand | measured: *every* standalone OCI summary object carries `CallStatus 0x1`. `decodeFixedStatusOERAt` reads it under the RetCode anchor plus `findPlausibleOERInResponse`'s cursor bounds — see "a successful call on an OCI client" below |
| `handleOERStatus`, same, **fixed-width**, mid-row-stream | **refused outright** | an OCI fetch response carries a real object of this very shape inside every continuation packet; naming the cursor proves nothing, so only a proven diagnostic may end a call there (`statusOERMayEndTheCall`) |
| `handleOERStatus`, **reporting a failure**, mid-row-stream | no, but the OER must **name the streaming cursor**, and that id must not itself be a `mid_stream_scan` hit | still possibly row bytes, so the diagnostic proof gets a second anchor — see "a failure raised mid-fetch" below |
| `handleOERStatus`, **reporting a failure**, outside a row stream | no | `decodeErrorOER` proves the tail is a diagnostic naming the code the fields reported — see the table above |
| `handleResponse`, mid-row-stream | **yes**, both encodings | the payload *is* row bytes; a `0x04` run inside it is data. `findOERInResponse` keeps the bit *deliberately* — see the 149 below |
| `handleResponse`, outside a row stream | no | the payload is a return-parameter block, and the anchors above are what stands in for the bit |

##### A successful call on an OCI client

The first row of that table used to have no qualifier, and on an OCI client it
cost the same data the python-oracledb fix above recovered. `decodeOERFieldsAtLayout`
taught the decoder to read the fixed-width summary object and routed it into
`decodeErrorOER` and `findPlausibleOERInResponse`, which is what stopped an OCI
client's *failures* reading as successes. The **standalone** object was left on
the compressed-only reading, and it is the one that ends a fetch: every SELECT an
OCI client runs finishes on a bare `func 0x04` reporting ORA-01403. `decodeOERAt`
returned nil for all of them, so the statement stayed pending until the next
one's `flushPendingQuery` closed it — no `rows_affected`, and a `duration_ms`
measuring the client's think time.

**Demanding the bit in the fixed-width call status was the conservative option,
and measurement killed it.** The fixed-width call status *does* carry the bit when
the call sets it (`0x10001` on the ORA-00942 of a failed `DROP`), so demanding it
was available — but replayed through a real session, every *standalone* summary
object in both OCI recordings carries a bare `CallStatus 0x1`: the
`SELECT DECODE(USER, …) FROM SYS.DUAL` login probe both open with, and the five
`SELECT 1 AS n FROM dual` calls of `sqlplus_cursor_reexec.pcapng`. A
bit-demanding reading would have completed **nothing**. What stands in for the bit
instead is `decodeOERFixedFieldsAt`'s RetCode anchor plus the bound set
`findPlausibleOERInResponse` already trusts on this very object — success or
end-of-data, a 16-bit ECID sequence, a plausible cursor id. A fixed-width
*failure* is deliberately still `decodeErrorOER`'s business, held to the stronger
diagnostic proof.

Two restrictions bound it, and both are measured (`TestDumpReplay_MidStreamOERFalsePositiveRate`
prints every figure; `TestDumpReplay_OCIStatusOERsCompleteTheirOwnStatement` and
`TestDumpReplay_OCIStatusOERDoesNotChargeTheClientsThinkTime` pin the two
observables):

| Figure | Value |
|---|---|
| recordings in `testdata/` | 33 |
| server packets arriving mid-row-stream | 649 |
| …of those, leading with `0x04` at byte 0 | 11 — 4 the genuine mid-fetch ORA-01722 failures, 7 the ORA-01403 an OCI fetch *ends* on |
| accepted at byte 0 by `decodeOERAt` mid-stream | **7** — the end-of-data terminators, and nothing else |
| …of those, allowed to end the call | **7**, every one reporting end-of-data and naming the streaming cursor |
| …of those, reporting **success** | **0** — a bit-less success mid-stream is refused |
| accepted mid-stream by `findOERInResponse` | **0** |
| accepted by `decodeErrorOER` at every non-zero `0x04` offset mid-stream | **0** (the pre-existing stress figure) |
| **accepted by the fixed-width status predicate at every non-zero offset mid-stream** | **149**, every one reporting success with a running count |
| standalone OCI status OERs completed by a bit-demanding predicate | **0** |
| standalone OCI status OERs completed by the adopted predicate | **6** (1 + 5 across the two recordings) |

That 149 is what decides both restrictions, and it is not junk being misread: an
OCI fetch response carries a **genuine** summary object of exactly this shape at a
constant offset in *every* continuation packet, naming the streaming cursor and
reporting the fetch's running row count (13001, 13101, … 14901 in
`sqlplus_midfetch_fail.pcapng`), and two of them even carry the end-of-call bit.
Accepting one ends the call in the middle of the fetch — truncating capture,
stopping mid-stream quota enforcement and mis-charging the rest of the stream,
which is the production incident `handleResponse`'s row-stream guard descends
from. So:

- the fixed-width reading is offered **at offset 0 only** — a `0x04` that was the
  packet's own leading byte, never one a scan found inside a payload. That is what
  leaves `findOERInResponse` exactly as strict as it was: its scan starts at
  offset 1, so **the fourth row of the table above is a measured refusal, not an
  omission**. Outside a row stream nothing is lost by it either, because the
  `findPlausibleOERInResponse` fall-through right behind it reads the fixed-width
  encoding under the cursor bounds.
- and, inside a row stream, **end-of-data only** (`statusOERMayEndTheCall`),
  because a packet boundary is all that separates the running-count object from
  byte 0. What tells the two apart is the code they report, and the corpus is
  unambiguous about it: all 149 objects that genuinely travel *inside* the stream
  report **success**, and all 7 that arrive *at byte 0* of their own packet while
  a stream is open report **ORA-01403** — which is a fetch saying it is over, and
  a fetch that is continuing cannot report it. So a bit-less success stays
  refused there, and a bit-less end-of-data naming the streaming cursor ends the
  call, as it means to.

  That bound used to be a flat refusal, and it was drawn while it measured an
  empty set: an OCI session's column names came from the heuristic scanner, so
  `rowStreamActive()` never fired on one and its terminators all arrived
  "outside" a stream. Reading the describe records (below) moved every one of
  them inside it, and the flat refusal then swallowed the very object it exists
  to read — leaving each OCI SELECT pending until the next statement's
  `flushPendingQuery` closed it.

  It is the code **and nothing else** — deliberately not also the cursor anchor a
  mid-fetch *diagnostic* has to clear (`midFetchOERNamesTheStreamingCursor`).
  That anchor was tried here and removed on live evidence: against a real 23ai
  server a sqlplus fetch whose terminator correctly named cursor 2 was refused,
  because the id dbbat held for that fetch was **17744** — a value
  `learnCursorID`'s anchored scan had taken off that statement's own describe
  records. (That latch is itself fixed now, by the ranking in "Learning the
  cursor id": the same terminator is `call_boundary` evidence and corrects the id
  to 2. The bound here stays, because it never depended on the reference being
  wrong — only on it not being *independent*.) The reference is not
  independent evidence there, so requiring agreement with it adds no proof and
  only adds a way for one mislearned id to leave a statement pending. The error
  code is evidence carried by the packet itself, on top of the RetCode anchor and
  the cursor bounds. `TestIntegration_OCIRowCaptureCarriesRealColumnNames` is
  what keeps that honest live: it counts the refusals.

A third restriction is about *ordering* rather than row bytes: the session's shape
must already be **learned**, so the unlearned two-layout fallback
`decodeOERFixedFieldsAt` offers is not available here. `handleOERStatus` runs the
status reading before `decodeErrorOER`, so on a session that had not yet learned
its encoding, a bit-less *error* OER satisfying one of the two layouts' anchors
could be completed as a status and lose its ORA text. It costs nothing —
`readUpstreamAuthMessages` learns the shape off the AUTH exchange, before any
statement runs, and every standalone status OER in both recordings arrives with it
already learned.

##### What is still NULL: an OCI DML's `rows_affected`

**This is not fixed, and a green nightly does not mean otherwise.** An OCI DML's
`rows_affected` is still NULL, and the reason is a **third** fixed-width layout,
not the standalone status reading above.

A DML's summary object does not arrive standalone. In
`sqlplus_midfetch_fail.pcapng` the whole `DROP` / `CREATE` / `INSERT ... SELECT` /
`COMMIT` sequence is answered by func `0x08` Responses — `ociStatusDumps()` pins
that recording at exactly **one** standalone status OER, the login probe — so a
DML's row count is `handleResponse`'s business. And there, packet #31 (the
`INSERT ... SELECT` of 20 000 rows) carries a **populated logical-rowid DLC** that
displaces the trailing RetCode, so `decodeOERFixedFieldsAt`'s anchor refuses it at
both known layouts (`oerFixed32Layout` and `oerFixed64Layout`) and the fall-through
reaches the legacy `decodeTTCResponse`, which misreads v315+ responses. The INSERT
is therefore completed by the *next* statement's flush, with `rows_affected` NULL
— the same symptom the status reading removed for SELECTs, one path over.

That is **out of the scope** of this section's change, and it has no spec file: it
is tracked by a waiting test instead.
`TestIntegration_DMLRowCountLandsFromItsOwnOEROCI` is the assertion, **gated off by
default** (`ORACLE_TEST_OCI_DML_ROWCOUNT=1` runs it) precisely so a real
out-of-scope gap does not become a red nightly with no owner. Un-gating it means
teaching `decodeOERFixedFieldsAt` — or `oerFixedWidthTailFieldsAt`, which walks the
same prefix, and whose `skipOERFixedFields` is where the walk bails today — the
layout in which the rowid DLC is populated, so packet #31 decodes and its
`CurRowNumber` of 20 000 is readable. The live test that *is* expected to pass is
`TestIntegration_SuccessfulSelectCompletesOnItsOwnOEROCI`, which asserts the
observable this change delivers: a sqlplus `SELECT`'s `duration_ms` must not
include the `HOST sleep` that follows it.

##### A failure raised mid-fetch

The second row used to read "**yes**", and its consequence was that a failure
raised **after rows had started flowing** was recorded with no error at all — the
statement stayed pending and the next one's `flushPendingQuery` closed it as a
success. That was accepted as a deliberate trade because no such failure had been
measured: every shape in the table above is raised before the first row, the
divide-by-zero included, because the server sends the OER *instead of* the
QueryResult.

It has been measured now, on **four** clients, and it does not hold.
`testdata/{python_thin,go_ora,jdbc_thin}_midfetch_fail.pcapng` and
`testdata/sqlplus_midfetch_fail.pcapng` (regenerate with
`go test -tags capture -run 'TestCapture_.*MidFetchFailure'`) record a
`TO_NUMBER` over a 20 000-row table whose row 15 000 will not convert, no
`ORDER BY` — a sort would materialize the set and raise before the first row,
which is the shape already covered — at array size 100. Every client fetches
**14 900 rows** and then takes an ORA-01722 that arrives the same way:

| | python-oracledb thin | go-ora | JDBC thin | sqlplus (OCI) |
|---|---|---|---|---|
| shape | standalone func `0x04` at byte 0 of a whole TNS Data packet | same | same | same |
| `CallStatus` | `0x1` | `0x1` | `0x1` | `0x1` |
| end-of-call bit | no | no | no | no |
| `CurRowNumber` | 14999 | 14999 | 14999 | 14999 |
| OER `cursorID` | 4 | 3 | 4 | 5 |
| the cursor dbbat was streaming | 4 | 3 | 4 | 5 |
| summary object encoding | TTC compressed | TTC compressed | TTC compressed | **fixed-width** |

So it is the same bit-less standalone shape as every other failure, only with the
column definitions and dozens of fetch round trips behind it — and `decodeOERAt`
dropped it exactly the way it dropped the other five.

###### The OCI client, on every shape

The last row is the finding the fourth client added, and for a while it was a
hole rather than a variant. sqlplus negotiates the **fixed-width** summary
object (the encoding `encodeOERFixedWidth` already *writes* for it — see "All
four drivers, five client builds, measured" below), so the seven leading fields
are little-endian integers at constant offsets rather than TTC compressed ones.
`decodeOERFieldsAt` reads compressed integers only and returned nil for the
whole block, so `decodeErrorOER` refused it, `handleOERStatus` never reached
either anchor, and the same blindness left cursor-id learning with no id for
that fetch to compare against.

The gap was **not** mid-fetch specific, which is why the anchor was never
touched for it: the same recording opens with a `DROP TABLE` of a missing table,
an ORA-00942 raised before the first row — the shape the rest of this section
says already works — and dbbat recorded that as a success too. On an OCI client
(sqlplus, Instant Client, SQL*Developer over OCI) *every* failing statement went
into `queries` as a success, and it was invisible: the client saw its ORA text,
the query row said nothing happened.

`decodeOERFieldsAtLayout` is the reading half of `encodeOERFixedWidth`, at the
very offsets that encoder writes. Read at `oerFixed32Layout`'s own offsets, the
recorded ORA-01722 carries call status `1` (no end-of-call bit) at 1, ECID 166
at 5, error number 1722 at 11 and again as the RetCode at 66, cursor id **5** at
17, call number 169 at 45, the row count 14999 compressed at 70, and the
`ORA-01722` CLR right behind it.
`TestDumpReplay_OCIMidFetchFailureIsFixedWidthAndReadable` asserts all of that
twice — as raw bytes and as what the decoder makes of them — and
`TestDumpReplay_OCIFailuresAreRecordedWithTheirORAText` covers the pre-first-row
ORA-00942 from the same recording. Live, `failed_stmt_integration_test.go` drives
four failing shapes through a real sqlplus
(`TestIntegration_FailingStatementsRecordTheirORAErrorOCI`).

Two things keep that decoder from being a new way to misread row data:

- **The RetCode anchor, not a length.** The error number at `errNum` must be
  repeated as the RetCode at `retCode`, which is the same invariant
  `oerFixedWidthTailFieldsAt` already validates the *encoder's* offsets with. It
  is the only structural proof available — every other field in the prefix is
  legitimately zero — so a run of zeroes is additionally rejected on a zero call
  status, and the callers keep the proof they already applied: the tail must
  still spell the code the fields report (`diagnosticNamesCode`), and the cursor
  bounds still apply to a status OER.
- **Which layout is asked, not sniffed.** The session learns `fixedWidth` /
  `fixedWidth64` from the upstream's own OERs, so a session known to speak
  compressed integers is offered no fixed-width reading at all. The ordering trap
  — the shape is learned from a *server* OER, so the first OER of a session can
  arrive before anything is known — is mostly closed by
  `readUpstreamAuthMessages`, which learns off the AUTH exchange before any
  statement runs; where it is not, the fallback is to try **both** layouts under
  the RetCode anchor rather than to accept the wrong one. `learnOERTail` also
  runs *before* `learnCursorID` on each upstream packet, so the OER that names
  the allotted cursor is itself allowed to teach the layout it is written in.

`testdata/sqlplus_midfetch_fail.pcapng` is therefore in `midFetchDumps()` like
the other three, which is what puts it through the cursor anchor and both
`RecordsItsORAText` tests instead of only a byte-level measurement.

What the mid-stream path accepts now is byte-0 routing **plus** `decodeErrorOER`
**plus** `midFetchOERNamesTheStreamingCursor`. The cost of the first two was
measured rather than argued, over the whole `testdata/` corpus replayed through a
real session so `rowStreamActive()` is the session's own
(`TestDumpReplay_MidStreamOERFalsePositiveRate`):

- across **33** recordings, **649** server packets arrive mid-row-stream;
- **11** of them begin with `0x04` — the four genuine ORA-01722s plus the seven
  ORA-01403 terminators an OCI fetch ends on; most of the rest begin with `0x06`;
- `decodeErrorOER` accepts exactly those **4** and nothing else:
  **false-positive rate 0**. It was 3 before the fixed-width decoder, the fourth
  being sqlplus's, refused for being unreadable rather than for being row data;
- running the same predicate at *every* `0x04` offset **inside** all of those
  mid-stream packets accepts **0**. Nothing routes that way — `handleOERStatus`
  only ever sees byte 0 — so it is not a rate, it is how far real row data is
  from satisfying the proof.

Every one of those figures is printed by that test (`-v`), including the full
leading-byte histogram, so the numbers above are reproducible from the tree
rather than remembered. Only the two load-bearing ones are asserted — the
accepted count and the stress count — because pinning a distribution would turn
"somebody re-recorded a fixture" into a test failure.

The cursor anchor is not what that measurement justifies. It is aimed at the one
shape a corpus of numeric and temporal fixtures cannot contain: a result set
whose rows *carry* `ORA-` text, as `SELECT message FROM error_log` does. Such a
row would have to decode as seven bounded ints, be followed by the ASCII spelling
of the number its fourth field landed on, **and** have its seventh field land on
the streaming cursor's own id. It fails closed — a mid-fetch diagnostic naming
another cursor is dropped, and so is one arriving on a fetch whose cursor id was
never learned — precisely the old behaviour, with a DEBUG line saying so, so an
unmeasured client reporting a different cursor is visible rather than silent.

The reference it compares against is **the id itself, and only when that id is
worth comparing to**: since the 17744 measurement (see "Learning the cursor id"),
an id whose evidence is a `mid_stream_scan` hit is treated exactly like an
unlearned one here, because a reference that came out of row data proves nothing
and only adds a way for one mislearned id to drop a genuine ORA text. That leaves
167 of the corpus's 176 learned ids usable as references, the four mid-fetch
failure fixtures included. `statusOERMayEndTheCall` went further on the same
measurement and dropped the comparison outright; the anchor is kept **here**
because a *diagnostic*, unlike a status, is something a result set's own rows
could spell out, and the cursor check is what that case has no other answer for.

`handleResponse`'s mid-stream strictness, `findOERInResponse` and cursor-id
learning are untouched by this — and `findOERInResponse` stayed untouched by the
fixed-width status reading too, on its own measurement; see "a successful call on
an OCI client" above.

**Why there is no third anchor.** All three of the conditions above are, in
principle, influenceable by a *deliberate* client: row content through
`SELECT '<literal>'`, packet boundaries through the fetch size, and — on the
legacy `OALL8` path — the cursor id it names itself. Two further anchors were
considered and declined:

- `CurRowNumber >= pending.rowNumber`, monotonic against rows already captured.
  It is trivially satisfied whenever result capture is off, which is the default,
  so it would add a way to drop a real failure without adding protection in the
  common configuration.
- requiring the OER's decoded extent to account for the whole TNS packet. The
  OER tail has variable extra fields (`oerShape.extraTailFields`), so a tight
  bound is exactly the kind of anchor that goes stale on an unmeasured client.

The reason neither is worth its risk is that this is not the weakest link.
`handleResponse`'s mid-stream branch already calls `findOERInResponse`, which
scans **every** offset and accepts on the end-of-call bit alone, with no
diagnostic proof at all — a strictly cheaper forgery for the same effect. And the
payoff either way is bounded to falsifying the client's *own* query record. Each
additional anchor, by contrast, is a new way to silently drop a real failure on a
client nobody has captured, which is the bug this section exists to remove. There
is also one caveat worth stating plainly: `learnCursorID` latches only after it
succeeds, so on a statement whose id is never learned the anchored scan runs over
row-stream bytes for the whole fetch — the reference value this anchor compares
against could itself have come from row data. Pre-existing (re-execution gating
already trusts it), but now load-bearing for error text too.

Cursor-id learning is on none of those rows and its bounds were not touched: it
reads `findPlausibleOERInResponse`, which still refuses any OER reporting a real
failure, because such an OER assigns no cursor. It gained only the second
encoding — the fixed-width block above, under those same bounds plus the RetCode
anchor — which is what gives an OCI fetch a streaming cursor id for the anchor to
compare against at all. That same property is why it
cannot be used to *ask* whether a Response carries a failure — it would always
answer no — and why
`TestDumpReplay_NoFailureArrivesEmbeddedInAResponse` scans with `decodeErrorOER`
instead, under a negative control that plants a real failure OER inside a real
Response and requires the scan to find it.

The live success OER is replayed in `oer_no_end_of_call_test.go`; its envelope
is derived from the captures in `testdata/` rather than copied from the
production dump, which is not in the repository. The failures are replayed
straight out of the two capture files in `failed_stmt_replay_test.go`, and
driven through the whole proxy against a live Oracle in
`failed_stmt_integration_test.go` — which covers the mid-fetch case too
(`TestIntegration_MidFetchFailureRecordsItsORAError`) and the OCI client
(`TestIntegration_FailingStatementsRecordTheirORAErrorOCI`), so neither the
relaxation nor the fixed-width decoder is evidenced only by replayed bytes.

A re-execution naming a cursor dbbat cannot resolve goes through
`refuseUnknownCursor`, exactly like the SQL-less `OALL8`: refused under a grant
carrying a statement-shaped control, forwarded with a WARN under one carrying
none. See `docs/approvals.md`.

##### How reliable learning actually is: the numbers

Because failing that frame closed is only safe if learning is reliable, it was
measured rather than argued. `TestIntegration_CursorIDLearningMissRate` (build
tag `integration`) stands up a real Oracle plus the real proxy and drives a
client through a prepared-SELECT loop, bind-heavy re-executions, three cursors
interleaved on one session, DML, an anonymous PL/SQL block, a REF cursor, a
statement retried after it failed, and a statement cache churned past 40
statements. It counts the proxy's own log records.

Against `gvenzl/oracle-free:23-slim`, measured 2026-09-19:

| Client | Parses seen | Cursor ids learned | Re-executions | Naming an unknown cursor | REF-cursor drives |
|--------|-------------|--------------------|---------------|--------------------------|-------------------|
| `go-ora` v3 | 57 | 53 | 69 | **0** | 5 (all resolved) |
| `python-oracledb` thin 3.4.2 | 58 | 55 | 69 | **0** | 5 (all resolved) |

The REF-cursor column used to be an *exemption* subtracted from the denominator:
five drives, five unknown cursors, one per drive, because there was never a parse
to learn from. `refCursorIDsInBindOutput` closed that — the id comes out of the
call's bind output — so the drives are now inside the count and the count is
zero. The measurement still brackets that step with both counters, and requires
the drives to resolve as well as requiring nothing to go untracked: a workload
that quietly stopped driving the cursor at all cannot pass as a fix.

The parses that learned nothing are **exactly** the statements that failed
(`DROP TABLE` on a missing table, three retries of a `SELECT` on a missing
table): their OER carries a real ORA code, which the scan refuses to read an id
from, and no client re-executes a statement that errored. The test asserts that
list exactly — which is what catches a learning regression even when a recycled
cursor id hides it behind a stale entry.

Before the fix the same run learned 49 of 57, and the four extra misses did
**not** appear as unknown cursors: they appeared as re-executions gated against
the wrong statement.

Reproduce with:

```bash
ORACLE_TEST_IMAGE=gvenzl/oracle-free:23-slim \
  go test -tags integration -timeout 40m -count=1 -v \
  -run TestIntegration_CursorIDLearningMissRate ./internal/proxy/oracle/
```

`CURSOR_TRACE=1` additionally dumps the ordered parse/learn/re-execute trace,
which is how the stale-entry mis-resolution above was spotted. The
`python-oracledb` half skips itself when the module is not installed (that is
the case in CI); the recorded python and JDBC captures replayed below are the
always-on half of the same evidence.

Replayed by `cursor_reexec_replay_test.go`, which drives the recordings through
the real client/upstream intercept paths and asserts the re-executions are
recognised, resolved to the right statement, and refused under `read_only`.

### Query Results

#### First response (func=0x10, QueryResult)

Contains column definitions and the first batch of rows:

```
[func=0x10] [cursor metadata ~23 bytes]
[column definitions: length-prefixed uppercase names]
[0x06 0x22 marker + descriptor]
[0x07 separator]
[row 1: col1_len col1_data col2_len col2_data ...]
[0x07 separator]
[row 2: ...]
[0x08 0x01 0x06 footer — end of rows in this packet]
```

Column names are scanned in the area **before** the `0x06 0x22` marker. They must be uppercase ASCII identifiers with minimum 2 characters (to avoid false positives from random bytes).

#### Continuation packets (func=0x06)

For large result sets, additional rows arrive in separate Data packets with func=0x06:

```
[func=0x06] [header ~13 bytes]
[row data: same length-prefixed format]
[0x07 separators between rows]
[0x08 footer, or the status object that ends the call]
```

The **last** packet of a fetch closes on the server's end-of-fetch status: a
summary object (func `0x04`) reporting ORA-01403, followed by its
`ORA-01403: no data found` diagnostic, which is the last thing in the payload.
This is not an error — it's Oracle's normal end-of-data indicator.

dbbat reads it off that object, never off the text alone (`readFetchEnd`). It
used to search the whole payload for `ORA-01403`, and row values sit in that
same payload: `SELECT 'ORA-01403' FROM dual`, or a stored row carrying the
text, completed the caller's own query while the server was still streaming —
the statement clock stopped, row capture stopped without `results_truncated`,
and the mid-stream limit check was skipped for the rest of the fetch. Now:

- the object must decode in the session's encoding (compressed for the thin
  clients, fixed-width for OCI), report 1403 and pass the cursor/sequence
  bounds of `plausibleStatusOER`, and its diagnostic must close the payload
  (a row value is always followed by the server's own trailer);
- it **completes** the call when it also sits at or after where the row stream
  stopped, on a stream that stopped on the protocol's own boundary — no byte
  read as a row value can be part of it;
- a packet in which no row stream is located proves nothing: a continuation
  that starts inside a long value (a small SDU cuts a 4000-byte value, so the
  packet opens on the value's bytes), a continuation whose columns are not
  known (REF CURSOR and cursor-learning fetches), a QueryResult whose rows sit
  behind a ROW_HEADER dbbat cannot read. Its end is at most held. The one
  exception is a query that returned no row: a QueryResult whose describe
  records parse and carry no ROW_HEADER for their column count completes there,
  held unless the status object sits immediately behind the describe — exactly
  where the describe's trailer (and, if present, one return-parameters message)
  ends — and reports zero rows fetched. A status object anywhere further on may
  be inside row values behind a ROW_HEADER dbbat did not read, so it is held;
- only a row stream placed by a **walked** header can prove an end: the fetch
  ROW_HEADER (`fetchRowDataStart`) or the thin continuation ROW_HEADER
  (`compressedContinuationRowStart`, whose `numRequests` is the column count or,
  behind a bit vector, the number of columns that vector names). When neither
  reads, the continuation parser falls back to taking the first `0x07` of the
  packet's first 25 bytes as the start of row data. That guess is never clean:
  on a packet that opens inside a long value those bytes are the value's, and a
  grant holder can make them parse as rows up to a forged status object closing
  the packet. Rows read that way are still captured, best-effort, but the end
  behind them is at most held;
- otherwise (a LOB or LONG fetch whose rows dbbat cannot walk, a row the
  packet boundary cut, no row stream at all) the end is **held**
  (`holdFetchEnd`): the call stays pending and completes at the client's next
  **call** with its duration measured to that packet, and any further upstream
  packet before then undoes the hold and re-arms the clock from the
  statement's start. A call is a Data message of type `0x03` (function),
  `0x0e` (OALL8) or `0x11` (piggyback) (`opensCall`), which is what every
  recorded client sends after a held end. Any other client Data packet leaves
  the hold in place, since a raw TNS client can send one while the response is
  still streaming; the hold then ends at the next call or at `maxFetchEndHold`.
  Break and reset markers are not Data packets and do not touch the hold, so a
  cancel works as before.

While an end is held, the statement clock is **suspended, for ten minutes at
most** (`maxFetchEndHold`, `heldClockStart`). Neither of the two simple choices
is safe:

- leaving the clock running would let the watchdog end every idle session
  whose last fetch was held: a client, or a pool parking its connection, sends
  nothing more once it has its rows, and only its next call completes the
  call;
- stopping it would let a forged held end hide a server stall indefinitely:
  the response is still being produced, and the clock would only resume at its
  next packet.

So the watchdog cannot fire inside the hold, and once the hold has run out it
fires exactly when counting from the statement's own start would. A forged end
buys at most ten minutes of server work past the statement limit, once per
statement (the next packet of the response re-arms the clock from the start,
and the watchdog then ends the session). In exchange, a connection left idle
for more than ten minutes right after a held fetch, on a grant with a
statement limit, is ended by the watchdog as an overrun; the pool sees a dead
connection on its next use. A client that sends anything — its next call, a
ping, a cursor close — inside the ten minutes completes the call and is not
affected.

Measured on the corpus (`TestDumpReplay_EndOfFetchIsReadFromTheStatusObject`):
every QueryResult and continuation packet the text search ended a call on
still ends it at the same packet, 226 proven and 28 held, and every recording
captures the same rows per call as before
(`TestDumpReplay_EndOfFetchKeepsTheCapturedRows`). dbbat still reads each
upstream TNS packet on its own and does not reassemble a response split across
packets, so a packet that *starts* inside a row value remains readable as
whatever its first byte says for row capture; for the end of fetch, such a
packet only ever holds the call.

#### Row data format

Each column value is length-prefixed:
- `0x00` = NULL
- `0x01-0xFC` = length, followed by that many bytes of value data
- `0xFE` = the CLR long form: chunks (`chunkLen chunk`)* then a zero-length
  terminator, chunk lengths in the session's CLR dialect (TTC compressed ints
  under the big-chunk capability, single bytes otherwise, ub4 LE on OCI). The
  server uses it for any value past 252 bytes, and for short values it converts
  to the client's character set: a production 19c with a single-byte database
  charset sent every accented `VARCHAR2` as `fe 01 0a <10 bytes> 01 01 <1 byte> 00`.
  Read as a 254-byte length, it stored hex and dropped the rest of the packet
  (`readLongFormScalarColumn`).
- Values can be strings (ASCII), Oracle NUMBER, Oracle DATE, or other types

Rows use **column-level compression**: a row sends values only for the columns
that changed; unchanged columns keep their previous value. The marker between
two rows says which columns the next row carries:
- `0x07` — bare separator; the next row carries **all** columns.
- `0x15 [flag] [count] [bitmask…] 0x07` — descriptor; `bitmask` bit *i* set means
  column *i* is present in the next row. The bitmask spans `ceil(numCols/8)`
  bytes and is parsed structurally — **not** by scanning to the `0x07`
  terminator, because a bitmask byte can itself be `0x07` (columns 0,1,2 → mask
  `0x07`); scanning would truncate the descriptor and corrupt the next row.

A thin continuation packet opens with a ROW_HEADER (`06 flags numCols iter
numIters bufLen bitVectorLen [len bitVector] rxhrid 07`) whose bit vector names
the columns of its first row. It is walked (`compressedContinuationRowStart`),
not scanned for the first `0x07`: on a three-column fetch that bit vector is
`0x07`, and the scan read a phantom row out of the header at every packet
boundary.

The same stream — both the func `0x10` QueryResult row area and func `0x06`
continuation packets — is decoded by `parseRowStream` in `ttc_decode.go`.
Verified against `testdata/go_ora_compressed.pcapng`
(`TestDumpReplay_CompressedRows`): runs of a repeated column, NULLs, and the
all-columns-change boundary.

#### A LOB in the select list defers the whole fetch

Oracle turns row prefetch **off** when the select list carries a LOB. The
`func=0x10` QueryResult that answers the execute then has its column records and
nothing behind them — no ROW_HEADER, no values — and every row of the fetch
arrives in a **separate** server packet that *opens* with the ROW_HEADER object:

```
packet n     [func=0x10] [column records]                 ← no rows at all
packet n+k   [ROW_HEADER 0x06 …] [0x07] [row values] …    ← the whole fetch
```

That second packet is a `func=0x06`, so it lands in `handleContinuation` — but it
is not a continuation of a stream already running, and the 25-byte window that
walk scans for its `0x07` cannot reach the start of the row data (the 64-bit
ROW_HEADER alone is 50 bytes). `fetchRowDataStart` reads the header instead,
under the session's own dialect and **only at offset 0**: a fetch response leads
with the object or it is not one. Anywhere else the scan would be free to take a
header-shaped run of bytes out of a real continuation packet's row data.

Measured on `testdata/oci64_lob.hex`, which keeps both halves of that round trip
(`ociLOBQuery`, `TestOCI64LOBDescribeCarriesNoRowValuesAtAll`). Until it was
read, a query with a CLOB column anywhere in it captured **no rows at all** —
not an unreadable value for that column, the whole row, every ordinary column
beside it included, and nothing in the audit trail saying so.

#### LOB, opaque, object and LONG columns do not send a length-prefixed datum

Four type families do not:

| Type | Codes | What the row carries |
|---|---|---|
| CLOB / NCLOB, BLOB, BFILE | 112, 113, 114 | a header and then a 40-byte locator — spelled differently in each dialect, see below |
| Opaque (`SYS.XMLTYPE`) | 58 | a 36-byte locator, then framing, then the object's own image |
| Named object type | 121 | the same |
| LONG, LONG RAW | 8, 24 | the value itself, then the column's indicator and return code |

Reading one of those as a scalar and carrying on is what used to lose the rest of
the row. `readRowColumn` steps over the framing instead:

- **LOB** — the framing started life as "16 bytes after a locator, 3 after a
  NULL one", measured off the one recording there was
  (`testdata/oci64_lob.hex`, the 64-bit OCI dialect). Recording the same query
  on the other two says those sixteen were the sum of four fields, and that no
  other dialect adds up to them:

  | Dialect | What a LOB column carries | Recording |
  |---|---|---|
  | 64-bit OCI | `maxSize` ub4 LE · `size` ub8 LE · `chunkSize` ub4 LE · locator CLR | `testdata/oci64_lob.hex` |
  | 4-byte OCI | `maxSize` ub4 LE · `size` **compressed** · `chunkSize` ub4 LE · locator CLR | `testdata/oci_lob.hex` |
  | Thin, locators | `maxSize` · (`size` · `chunkSize`) · locator CLR, all compressed | `testdata/go_ora_lob_stream.pcapng`, `testdata/python_thin_lob.pcapng` |
  | Thin, locators **with the LOB prefetched** | the same, plus the charset pair on a character LOB and the LOB's head as a CLR, all *before* the locator | `testdata/jdbc_thin_lob.pcapng` |
  | Thin, inlined | the LOB's **own bytes** as a CLR, then its indicator and return code | `testdata/go_ora_lob.pcapng` |

  So the 4-byte dialect's column is six bytes shorter than the skip it was being
  given, and every row of such a fetch was refused — the same silent "no rows"
  the LOB reading exists to end, one dialect over. All three locator spellings
  give the locator's length **twice**, once ahead of the header and once as the
  CLR length byte behind it, and only a column where the two agree is read as a
  locator. A zero leading size is the NULL LOB and ends the column there.

  The thin dialect's two rows in that table are the same server sending the same
  query two different ways, and **nothing in its own frames tells them apart** —
  the column records of the recordings are byte-identical. The difference was
  asked for on the client's side, so that is where dbbat reads it: see "A thin
  client says which LOB reading it wants" below.

##### A thin client says which LOB reading it wants

A LOB's contents are not normally in the row at all. A thin client that wants
them says so, in a **define block** — an execute that declares no statement and
carries one entry per column of a cursor already described — where it
re-declares each LOB column as a LONG type. Oracle then sends a LONG column:
the value, then its indicator and return code. Absent that, it sends a locator.

Four recordings of one query, and they do not agree, which is the point:

| Client | What it sends | What comes back |
|---|---|---|
| go-ora, nothing configured | a define turning CLOB into LONG VARCHAR (94) and BLOB into LONG RAW (24) | the bodies |
| python-oracledb thin, nothing configured | a define keeping each LOB column the LOB type it already was | locators |
| go-ora, `lob fetch=post` | no define at all | locators |
| JDBC thin, nothing configured | a define keeping each LOB column its own type, and re-declaring the ordinary CHAR columns as VARCHAR2 | locators, each with the LOB's head prefetched in front of it |

So inlining is go-ora's default rather than the thin dialect's, and the locator
is what the protocol sends unless it was asked otherwise. `execDefineLOBShape`
reads the ask off the client's own frame — once, before the rows exist, never
out of the row bytes it would then be used to read — and `readRowColumn` branches
on it. **A session that asked for nothing, or whose define dbbat could not walk,
reads locators**, where a wrong walk costs the row rather than filling it with
framing bytes.

The walk is bounded the way the rest of this package's readings are: the entries
have to be as many as the describe named, fill the frame to its last byte, and
each declare the type the describe gave or one of two **measured** substitutions
— at exactly one offset, or nothing is learned. Swept across every
`testdata/*.pcapng` recording, exactly the three frames that are defines answer
(`TestDefineBlockIsNotFoundInFramesThatAreNotOne`), and each recording read under
the *other* client's reading comes back with no rows at all
(`TestThinLOBFetchIsNotOfferedTheOtherReading`).

The substitutions are a table rather than a rule, and **both are one-way**:

| Describe says | A define may say | Read off | Meaning |
|---|---|---|---|
| CLOB / BLOB / BFILE | LONG (8), LONG RAW (24), LONG VARCHAR (94) | `go_ora_lob.pcapng` | the ask for the bodies |
| CHAR (96) | VARCHAR2 (1) | `jdbc_thin_lob.pcapng` | no ask at all, just ojdbc's spelling |

The reverse of either is refused. A CHAR declared as a LONG is a misread, not a
LOB being inlined, and no client was ever recorded re-declaring a VARCHAR2
column as a CHAR — accepting that direction too would widen the per-byte offset
search back toward the near-miss the exact-match rule exists to close.

Until this was read, `lob fetch=post` and **every python-oracledb thin LOB
query** captured nothing: the walk read the locator as an inlined value, came
out on the wrong byte, and `rowEndsAtMarker` cost the row.

JDBC thin is the fourth recording, and it is what bought the CHAR → VARCHAR2
row of that table. Until 2026-09-23 `defineTypeAgrees` refused its define, so
**no JDBC thin session ever stated a reading**, whatever it was asking for. It
cost nothing at the time — what JDBC asks for is locators, which is what an
unread define leaves the session on — but a future JDBC deployment that *did*
ask for inlining would have been silently refused, which is the failure mode
this whole reading exists to end. Reading the frame changed what dbbat learns
and not what it captures: the row is byte for byte the one the refusal produced
(`TestJDBCThinLOBFetchCapturesItsLocators` is unchanged, and
`TestJDBCThinDefineBlockIsReadAndLearnsTheLocator` asserts the mechanism).
What JDBC *also* does is prefetch the LOB
(`oracle.jdbc.defaultLobPrefetchSize`, non-zero out of the box), so the head of
the value rides in front of the locator; `skipPrefetchedLOBValue` steps over it
and the column still captures the placeholder, because the head of a LOB is not
the LOB. Until that was measured, **every JDBC thin LOB query captured no rows
at all**.

- **Opaque / object** — the image header is *read*, not measured: the image
  length arrives twice, as a four-byte little-endian field and as a single byte,
  with a constant `0x01 0x00` between them. Two spellings of one number agreeing
  is what makes a hit a measurement, and it is also why the walk needs no
  per-dialect constant (the framing ahead of the header is 12 bytes on the
  64-bit dialect and 14 on the 4-byte one). `readObjectImage` returns the bytes
  between that header and the next column, and `decodeObjectImage` reads them —
  see "An object column captures its image" below.

- **LONG / LONG RAW** — the value, then the column's **indicator** and **return
  code**, the pair a NULL spells `-1` and `1405` (ORA-01403, "fetched column
  value is NULL"). It is the same shape an *inlined LOB* arrives in, and that is
  not a coincidence: go-ora's default LOB policy works by re-declaring the
  column as a LONG, so what it gets back is a LONG column. Until this was
  measured (2026-09-22) only the substitution had been recorded, and a column
  the **describe itself** reported as LONG was read as a scalar — the walk read
  its value and then started the next column on the indicator byte, so the row
  drifted and was refused. Four recordings of two queries, and they split two
  ways:

  | Dialect | What a LONG column carries | Recording |
  |---|---|---|
  | Thin | value CLR (`0xFE` chunks, compressed lengths) · indicator · retCode, all compressed | `testdata/go_ora_long.pcapng`, `testdata/python_thin_long.pcapng` |
  | Both OCI | `fe` · chunkLen ub4 LE · chunk · … · `0` ub4 · indicator ub2 · retCode ub2 | `testdata/oci_long.hex`, `testdata/oci64_long.hex` |

  So the split is the familiar one, compressed integers against fixed-width
  fields — except that here the **two OCI dialects agree with each other byte
  for byte**, which they do nowhere else in this section. A NULL is the empty
  CLR with the same pair behind it (`81 01` / `02 05 7d` on thin, `ffff 7d05` on
  OCI). The value arrives in the `0xFE` long form whatever its length, which an
  inlined LOB did not, so the thin reading takes the chunk-length spelling from
  the session's negotiated `UseBigClrChunks` (`oerShape.bigClrChunks`, stamped
  from the pre-auth relay) rather than assuming one.

  The long form is the **CLR's** rule rather than a LONG column's habit, which
  is why the same reader serves both and why it fixes a case that predates it:
  an inlined LOB past the 252 bytes a single length byte can carry is chunked
  too, and every such fetch was losing its row. `testdata/go_ora_lob_big.pcapng`
  is that measurement — the same client and the same default LOB policy on a
  300-character CLOB, whose value opens with `0xFE`. Read as a length that meant
  254 bytes of a 300-byte value, so the next column started inside it.

Because those skips are measured, a row that used one is kept **only** when the
columns after it come out on something that can legitimately follow a row: the
`0x07` / `0x15` separators, the `0x08` footer, or the **summary object that ends
the call**. A skip that is wrong on some future server costs that row rather
than filling it with framing bytes. Rows with no framed column in them are
unaffected and are accepted wherever they end, exactly as before.

That fourth terminator is a finding of its own, from the same recordings: only
go-ora puts the `0x08` footer in front of the summary object. python-oracledb
thin runs its last row straight into it on every fetch, and sqlplus does so on
the round trip that returns the result set's final row — so on those clients the
**last row of every fetch with a framed column in it** was being refused, LOB
and object columns included. Each encoding is accepted under its own proof,
never on the `0x04` marker byte alone:

- the **compressed** one must decode *and* report ORA-01403. Its seven fields
  are weak enough on their own that a run of zeroes decodes as a plausible
  success, so end-of-data is the whole of its proof.
- the **fixed-width** one must satisfy both its layout invariant — the error
  number repeated as the RetCode 66 bytes on, a non-zero call status
  (`decodeOERFieldsAtLayout`) — *and* `plausibleStatusOER`, the bound
  `findPlausibleOERInResponse` already applies to the same object: success or
  end-of-data, a sequence number inside its 16-bit field, a real cursor id.
  Both halves are load-bearing. The layout invariant alone is satisfied by a
  summary object reporting *any* failure, and accepting one of those as "the row
  ended here" would be worse than the bug this replaced — a refused row is lost
  loudly, a drifted row that lands on an accepted terminator is presented as a
  measurement. End-of-data alone is not available either: what sqlplus sends
  behind its last row reports plain success (`callStatus 1, errNum 0,
  cursorID 2`).

Both directions are pinned away from the corpus, in
`TestRowEndsAtMarker_AcceptsTheFourThingsThatCanFollowARow` and
`TestRowEndsAtMarker_RefusesWhatIsNotAnEnding` — the negative half has to be
synthesized, because a real server does not put a summary object behind a row it
is still sending.

**What a LOB column captures, and why it is not the data.** A locator is a
handle into the server: it names a LOB, changes from fetch to fetch, and the
contents are not in the packet at all. A client that wants them asks for them in
round trips of its own. dbbat does not and must not — a proxy issuing reads on
the session's behalf is a statement the user never wrote — so the column is
captured as `<CLOB locator>`, `<BLOB locator>` or `<BFILE locator>`: a marker
naming the type, distinguishable from real data and from a NULL, which still
captures as `""`.

The same rule read the other way is why a thin session that asked for the
**bodies** captures the value instead: there the contents *are* in the packet,
because the client asked the server to inline them. The deciding fact is where
the data is, not which type the column has — and on the thin dialect that is
decided per session, by the client, which is why it is read off the client's own
define block rather than assumed.

#### An object column captures its image, not the locator in front of it

An **opaque or object** column is not in the LOB's position, and it no longer
captures like one. Its value is not somewhere else on the server: the object's
own image travels a few bytes further along the same row, and the walk above was
already measuring exactly where it starts and ends in order to find the next
column. It threw those bytes away.

The image opens with a flag byte, then its **own** length as a TTC compressed
integer — a third spelling of the number the outer header already gave twice,
and the check that makes this a reading rather than a cast. Two flags are
decoded:

| Flag | Shape | Recorded image | Captured as |
|---|---|---|---|
| `0x84` | a named object type: the attributes, each an ordinary CLR | `84 01 08 · 02 c1 02 · 01 78` | `(1, x)` |
| `0x85` | an opaque type (`SYS.XMLTYPE`): a `0x01`, a big-endian ub4 kind, then the payload | `85 01 0c · 01 · 00000014 · 3c 61 2f 3e` | `<a/>` |

Those two images are the whole corpus: `testdata/` carries them and nothing else
of this shape — `oci_describe.hex` and `oci64_describe.hex` hold the first
(`dbbat_cap_obj(1, 'x')`), `oci_lob.hex` and `oci64_lob.hex` the second
(`XMLTYPE('<a/>')`). Each is recorded on **both** OCI dialects, and the two
recordings of the object captured *different* locators for the same value
(`…5c0f1a6dae5600fc…` against `…5c0f18b7351e0110…`, forty seconds apart against
the same row) while their images match to the byte. That is the argument in one
line: the locator is a per-fetch handle, the image is the value. The reading
also agrees with go-ora's own — same flags, same compressed length, same
`0x01`-then-ub4 header on the opaque one.

A named object's attributes carry **no types**: the row says how long each one
is and nothing more, and the describe names the object's type without describing
its shape. So each attribute is rendered by `decodeOracleRawValue`, the same
type-less reading this package already applies wherever a column's type code is
not known — which is what turns `c1 02` into `1` and `78` into `x` rather than
into hex.

Everything not measured **fails closed to the locator hex the column captured
before**, which is a value rather than a lost row: the `0x88` collection flag, an
opaque kind other than text (`0x11` is a LOB locator, so that payload is not in
this packet either), an attribute walk that does not land exactly on the image's
end, and the `0xFE`/`0xFF` CLR forms — a chunked or NULL attribute, neither of
which has been recorded. See `TestObjectImageDecodesOrKeepsTheLocator` and
`TestUnreadableObjectImageKeepsTheLocatorHex`.

#### DML status (OER, func=0x04)

INSERT/UPDATE/DELETE don't return rows — their outcome is an OER status block.
On v315+ it is **embedded inside the execute Response** (func=0x08); a failed
statement (e.g. dropping a missing table) instead arrives as a **standalone**
func=0x04 packet after a marker exchange. The block begins at a `0x04` marker
followed by TTC compressed integers:

```
[0x04] [callStatus] [seqNum] [curRowNumber] [errNum] [arrayElemWErr] [arrayElemErrNo] [cursorID] ...
```

- `curRowNumber` is the affected-row count (rows processed; `0` for DDL).
- `errNum` is `0` on success, `1403` for end-of-data (ORA-01403, not an error),
  or the `ORA-NNNNN` code on failure — followed later by the CLR-prefixed
  `ORA-...` message text.
- `callStatus` has the end-of-call bit `0x010000` set on some calls and not
  others. It is *not* the client discriminator an earlier reading of the
  fixtures took it for: on a successful call go-ora sees it and python-oracledb
  thin does not, but on a **failing** one both clients agree, and only a failed
  DDL carries it. `decodeOERAt` therefore uses it to reject stray `0x04` runs
  only where a false positive would be made of row bytes, and
  `decodeErrorOER` stands in for it on a proven diagnostic — see the tables
  under "the OER end-of-call bit is not universal". The **fixed-width OCI
  encoding has no equivalent to demand** (every standalone summary object
  measured carries a bare `0x1`), so a standalone status there is read under the
  layout anchors and the cursor bounds instead, at byte 0 of a packet no row
  stream is open on: `decodeFixedStatusOERAt`. `ttc_oer.go`,
  `findOERInResponse` and `findPlausibleOERInResponse`.

#### Ending a call: the OER encoder

Every refusal dbbat issues — `read_only`, `block_ddl`, `block_copy`, a quota, an
expired or revoked grant — has to *end the client's call*, and the only frame
that does that is the same OER. `ttc_oer_encode.go` is the writing half of the
decoder above: `writeTTCError` builds a message-type-`0x04` summary object and
sends it in a **v315+ framed** Data packet (the legacy 2-byte length form is
read by a modern client as a multi-megabyte packet — the same trap
`sendAuthFailed` documents).

Most of the object is fields dbbat has nothing to say about, and it writes zero
into all of them. That is what makes the encoder tractable: a TTC compressed
zero and a raw zero byte are the same byte, so every field whose *width* is
conditioned on the negotiated capabilities costs nothing to get "wrong" as long
as its value is zero. Only the call status, the error code, the message text and
the **call number** have to land exactly.

The call number is the exception to "zero is free", and it was found by
measuring, not by reading a parser. It is the TTC sequence number of the request
being answered — the byte the client put at offset 2 of its own op header
(`03 5e 07 00` → 7) — and every real server OER carries it back: 8 and 4 in the
two fixtures in `ttc_oer_encode_test.go`, 45 in the OCI encoding at a constant
offset. **ojdbc 26.1 refuses to read an error out of an OER whose call number is
not the one it sent** (driver versions throughout this section are attribution,
not something the tree pins — see "Which ojdbc these results are attributed to"
below): `T4CTTIfun.receive` calls `processError()` only when
`oer.callNumber == this.sequenceNumber` and otherwise goes to
`handleOutOfSequenceError`, which surfaces `ORA-18745: Execution error in
sessionless transaction piggybacked call` with the real ORA-01031 demoted to its
*cause*. With dbbat's zero that is exactly what a live JDBC client reported for
every refusal — the call did end and the session stayed usable, but the headline
error named the wrong thing. `clientCallNumber` picks the number off the client's
own request; a packet may staple several ops, and the one the client is waiting
on is the **last** (JDBC sends its execute behind a close-cursors list:
`11 69 06 00 …closes… 03 5e 07 00 …`, and 23ai answers that packet with 7).
go-ora v3, python-oracledb thin, sqlplus and ojdbc 23.2 never check it.

Three variations do change the frame, and they are resolved differently:

| Variation | Where it comes from |
|---|---|
| call status present, ECID sequence present | `ServerCompileTimeCaps[15]&1` / `[16]&1`, off the relayed Set Protocol reply |
| TTC field version (only the `>= 7` boundary matters) | `min(client, server) CompileTimeCaps[7]`, the client's half off its Set Data Types request |
| extra tail fields, fixed-width encoding, end-of-response marker | **learned from the upstream's own OERs** |

The third row is learned rather than derived because no capability rule predicts
it. Against one Oracle 23ai Free instance, go-ora v3 and python-oracledb thin
both negotiate `CompileTimeCaps[7] = 24`, and the server sends python-oracledb
two extra fields between the trailing RetCode/row-count pair and the message
text (the "fields added in Oracle Database 20c" its parser reads) and go-ora
none. Patching each differing capability byte of one client's array to the
other's did not move the boundary. So dbbat copies what the upstream actually
emits: the upstream leg negotiated with *this client's* forwarded capabilities,
so its OERs are shaped exactly the way the client parses one. The AUTH response
carries the first sample, before any statement runs
(`readUpstreamAuthMessages`), and every response refreshes it
(`session.learnOERTail`).

OCI/sqlplus is a third encoding again: the same fields in the same order,
marshaled as **fixed-width little-endian** integers (only the row count stays
compressed, at a constant offset 70), and its messages end with the TTC
end-of-response marker `0x1d` even after dbbat has cleared
`HAS_END_OF_RESPONSE` from the Accept. Both are learned in the same pass;
with a byte-perfect compressed OER, or a byte-perfect fixed-width one with no
trailing marker, sqlplus hangs exactly as it did on the old frame.

The same learned flag now also selects how dbbat **reads** an OER, not only how
it writes one (`decodeOERFieldsAtLayout`). That the two halves were once
asymmetric — writing an encoding it could not read — is why every failing
statement on an OCI client was recorded as a success; see "The OCI client, on
every shape".

Verified end to end against Oracle 23ai Free with **four** live clients — go-ora
v3, python-oracledb thin, sqlplus (OCI) and JDBC thin (ojdbc11 23.2.0.0 and
26.1 when it was taken; re-run since on 23.7.0.25.01 — see the version note
below): all four surface ORA-01031 and keep the session usable.

JDBC needed no fourth `oerShape` variation. It negotiates the same compressed
encoding python-oracledb does, two extra tail fields included
(`learned OER tail shape from upstream` reports `extra_tail_fields=2` on a JDBC
session), which is what
`TestIntegration_BlockedStatementRefusesJDBCThin` asserts rather than assumes.
What it did need was the call number above: measured on 26.1 the refusal came
back as ORA-18745 wrapping the real ORA-01031, and on 23.2 as a clean ORA-01031,
from the same dbbat frame (both attributions, again — see the version note
below). The JDBC case is skipped unless an Oracle JDBC driver is reachable, which
is the case in CI:

| Variable | Meaning |
|---|---|
| `ORACLE_TEST_OJDBC_JAR` | Path to an `ojdbc11.jar` (or any `ojdbc*.jar`). A `CLASSPATH` entry whose file name contains `ojdbc` is used when the variable is unset; a variable that points at a missing file fails the test rather than skipping it |

```bash
ORACLE_TEST_OJDBC_JAR=/path/to/ojdbc11.jar \
  go test -tags integration -timeout 40m \
    -run 'JDBCThin|RealOracleSessionTermination' ./internal/proxy/oracle/
```

That pattern picks up the refusal case here plus the two asynchronous ones and
the real-Oracle reference capture, all of which need the same jar — see the next
section.

###### Which ojdbc these results are attributed to

**No JDBC result in this document is pinned to a driver version by anything in
the tree.** Every JDBC test runs whatever jar `ORACLE_TEST_OJDBC_JAR` supplies
and none of them asserts on its version — pinning would mean checking
`DatabaseMetaData.getDriverVersion()`, which nothing does. So each result is
*attributed* to the driver that was on the machine when it was taken:

| Result | Taken on |
|---|---|
| the ORA-18745 wrap of a refusal stamped with call number zero, and the clean ORA-01031 from the same frame once the number was stamped; ojdbc 23.2 not checking the number at all | ojdbc11 26.1 and 23.2.0.0, as recorded when the call number was found |
| the two asynchronous refusals and the real-Oracle kill capture (2026-08-12) | **ojdbc 23.7.0.25.01** — the jar SQLcl 26.1 bundles, and the only one reachable on that machine |

The later measurement neither repeats nor retracts the earlier one. 23.7 carries
the same check the 26.1 finding rests on — `T4CTTIfun.receive` compares
`T4CTTIoer11.callNumber` against its own `sequenceNumber` and routes a mismatch
to `handleOutOfSequenceError`, which logs *"TTIOER call number {0} does not match
TTIFUN sequence number {1}"* — so "ORA-18745 did not appear" is meaningful under
it rather than vacuous. What no run on 23.7 did is *reproduce* the ORA-18745 wrap
itself; only its absence was observed.

##### An asynchronous refusal: which call number, and whether to send one at all

The call number above is the sequence number of the call *being answered*, which
raises the obvious question for the refusals that are not answers — a grant
revoked or expired while the client sits idle, and a byte quota tripped while
dbbat is relaying a reply. In both, `session.oerCallNumber` still holds the last
op the client sent, and it is not self-evident that ending *that* call is right.

The answer is that the question only ever has one live case, because **dbbat
never writes an OER outside a call**. Enumerated, the sites are:

| Site | Is the client inside a call? | Call number written |
|---|---|---|
| `gateStatement`, on the client leg | yes — the packet being refused is the call | the op just observed |
| `answerHeldRefusal`, on the client leg (a limit crossed mid-reply) | yes — the packet being refused is the call | the op just observed |
| `enforceMidStreamLimits`, on the response leg | the client is *inside* a call but not at a boundary in it | **none — the violation is held for the client's next call** |
| `onLimitViolation` (the limit watchdog: revocation, expiry, idle) | no | **none — it force-closes both sockets and writes no frame** |

The mid-reply case is the one that moved, and it moved because "inside a call" is
not the same question as "at a place a frame can be read". dbbat cuts into the
reply *before* the call's own end-of-call OER has reached the client, so the
client is indeed still parked in the receive for the op `oerCallNumber` names —
the number was right. But it is parked *mid-message*: a fetch reply is a TTC
message stream whose messages straddle TNS packets, and an OER written at a
packet boundary lands inside a half-delivered row batch. Measured, no client
could read it (below). So the violation is now **held** and answered on the
client's next call, where the boundary is not inferred but announced: a client
that sends a new op has by construction finished consuming the previous reply.
`observeClientCallNumber` runs on every client message, fetches included, so that
call's own number is what the frame carries.

The genuinely asynchronous case — the watchdog, with the client idle between
calls — resolves the other way: there is no call to end, and dbbat must not
invent one. An unsolicited OER on an idle socket is not read when it is sent; it
sits in the receive buffer until the client's *next* request and is then consumed
as that request's answer, carrying by construction the number of the *previous*
call. That is precisely the mismatch ojdbc's `handleOutOfSequenceError` turns
into ORA-18745, so a "graceful" error frame would be strictly worse than the
socket close, which surfaces as a plain ORA-17002/ORA-03113 I/O error. **Do not
add an error frame to `onLimitViolation`**; the code comment there says the same
thing.

###### What a real Oracle does, measured

`TestIntegration_RealOracleSessionTermination` puts ojdbc in front of Oracle 23ai
Free with **no proxy in between**, through a recording TCP tap
(`tap_test.go`), parks it between calls, and kills its session from a second
connection. All three forms agree on the part that matters: **not one byte is
pushed at the idle client.**

| Form | While the client is idle | At the client's next call |
|---|---|---|
| `ALTER SYSTEM KILL SESSION` | 0 bytes, socket held open | two Control packets (the break — ojdbc logs *"Break received from server. Responding with reset…"*) then a Data packet carrying `ORA-00028`, stamped with **that call's own** sequence number. Client reports a clean ORA-00028 |
| `ALTER SYSTEM KILL SESSION … IMMEDIATE` | 0 bytes, **socket dropped** | ORA-03113 |
| `ALTER SYSTEM DISCONNECT SESSION … IMMEDIATE` | 0 bytes, **socket dropped** | ORA-03113 |

The IMMEDIATE forms are what `onLimitViolation` imitates, and the measurement of
dbbat's own idle path matches them exactly: the tap records **zero** bytes
between the revoke and the client's next statement, the socket is dropped, and
ojdbc reports ORA-03113 — no ORA-00028, no ORA-18745.

###### The mid-reply refusal: right number, wrong place — and the fix

The mid-reply case first measured **worse than the reasoning predicted**, though
not in the way the reasoning worried about.
`TestIntegration_AsyncRefusalAgainstJDBCThin` trips a `max_bytes_transferred`
quota inside a streaming result set, with the same tap in front of the proxy.
With the refusal written where the violation was noticed:

- dbbat did everything the decision intended. The **inline** check fired (the
  watchdog did not), and wrote exactly one well-formed
  `ORA-00028: session terminated: bandwidth quota exceeded for this grant`,
  carrying a non-zero call number — read back off the wire, not off dbbat's logs;
- **no client reported it.** ojdbc answered `ORA-03113: database connection closed
  by peer` (`last_rpc=Fetch a row`, cause `ORA-17800: Got minus one from a read
  call`); go-ora, driven through the same trip, answered `driver: bad connection`.

The call number was *not* what broke it — that was the identified risk and it is
ruled out: a rejected call number produces ORA-18745, and no ORA-18745 appears
anywhere. What was wrong is **where** the frame went: dbbat cut in at a *TNS
packet* boundary, while a fetch reply is a *TTC message* stream whose messages
straddle packets (which is why `handleContinuation` carries `lastRow` state
across them). The OER therefore landed inside a half-delivered row batch, was
consumed as row bytes, and the client waited for a remainder that never came.
Two drivers reading it the same way is what made this the injection point and not
either driver's error handling.

**The fix is to wait for a boundary the client vouches for.** There is no
predicate to be had on the response leg: `parseContinuationRows` is a
best-effort scanner, `handleContinuation` recognises the end of a batch only by
the ORA-01403 status object closing a packet (and only *holds* the call when it
cannot walk the rows to it), and `handleResponse` needs `rowStreamActive()`
precisely because a leading byte is not a reliable message type mid-stream. A
boundary inferred from those would be wrong exactly where it matters. But the
client announces one for free: **a client that sends its next TTC op has, by
construction, finished consuming the previous reply.** So
`enforceMidStreamLimits` arms a `heldRefusal` and keeps relaying, and
`interceptClientMessage` answers the next call with the ORA-00028 through the
ordinary `writeTTCError` path — the one already measured working on all four
clients — stamped with *that* call's number. It is also exactly what a real
Oracle does, one section above: `ALTER SYSTEM KILL SESSION` pushes nothing at the
parked client and answers its next call.

The cost is the tail of the fetch batch already in flight, bounded by the
client's fetch size. Three fail-safes bound the wait when something is wrong
rather than merely slow, and all three fall back to the socket close (an
ORA-03113 that is *meant*) after finalizing the statement with the real reason:

| Fail-safe | Fires when | Bound |
|---|---|---|
| `refusalHoldMaxBytes` | the reply never reaches a boundary at all | 8 MiB relayed past the violation |
| `refusalHandoffGrace` | the client stops talking with a refusal undelivered | 30 s, enforced by `onLimitViolation` |
| a call dbbat cannot name | the next op is an unwalkable piggyback | immediate close, no frame (`answerHeldRefusal`) |

Both numbers are measured rather than reasoned, and the first one is *not*
generous — a large enough fetch batch crosses it. See "What a legitimate handoff
costs, measured" below.

The grace is why `onLimitViolation` had to learn to stand down: `LimitGuard.Watch`
fires its hook **once** and returns, and the violation stays true the whole time
the refusal is held, so without the wait the watchdog would drop both sockets a
poll interval later and the client would meet the same ORA-03113 the hold exists
to replace. Standing down is bounded, never unconditional — a handoff that never
happens is exactly what the watchdog is the fail-safe for.

Nothing is under-enforced by the wait: every client **Data** packet that arrives
while a refusal is held ends the session instead of being forwarded, so the only
extra data that crosses is the reply already in flight; and the statement is
logged with `aborted: bandwidth quota exceeded for this grant` on every one of
the four paths (delivered, unnameable, over-bytes, over-grace).

Data packets are the exact bound, not a hedge. `clientToUpstream` routes only
TNS Data packets of at least `ttcDataFlagsSize+1` bytes into
`interceptClientMessage`; anything else — a **Marker** (type 5: the break /
attention packet a client sends to cancel a call), a Control packet — is relayed
upstream unread, refusal held or not. That is deliberate rather than overlooked:
none of those carry a statement, so nothing can be executed through them, and
what they *do* provoke from the upstream is bounded by `refusalHoldMaxBytes` like
any other relayed reply. Blocking a break would also be actively wrong — it is
how a client asks to stop, which is the same thing dbbat is trying to do.

Within Data packets the guarantee is unconditional, and that took work.
`interceptClientMessage` is built to **fail open** — a frame dbbat cannot parse,
or a decode that panics, is forwarded unread, because refusing a frame it could
not identify protects nothing and strands the client (the argument is spelled out
at length on `gateUnnameableFrame`). Under a held refusal that reasoning inverts:
the grant is exhausted and the session is over, so an unreadable frame would be
the one way a client message travels past an exhausted grant. Both unreadable
exits and the panic recovery therefore route through `heldRefusalBlocks`, which
forwards as before when no refusal is held and gives the unnameable-call answer
when one is — sockets dropped, no frame, since an OER stamped with a stale number
ends a call the client is not parked on. Of its three callers only the recovered
panic is live traffic: `clientToUpstream`'s own length gate means the two
early returns cannot fire from there, and they are guarded so the guarantee
belongs to the function rather than to a check one caller happens to perform.

Two smaller invariants hold the same line. The answer is written **once** — the
client leg keeps reading until its socket really closes, and a second OER would
be exactly the unsolicited frame `onLimitViolation` refuses to send. And the
teardown is **deferred rather than sequential**, so a panic inside the frame
write is not a fifth, panic-shaped exit that skips the recording and leaves both
sockets open: it still finalizes the statement, still closes both legs, and — via
a nested recover in `heldRefusalBlocks` — still does not escape, which matters
because `proxyMessages` starts the relay goroutines bare and the only recover
above them is on a different goroutine.

Measured after the fix, same fixture, same tap: dbbat still writes **exactly one**
OER, with a non-zero call number, and **ojdbc now reports it** —
`midfetch: code=28`, where it used to say `code=3113` — after draining 1500 of
5000 rows, with no ORA-18745 anywhere and no watchdog teardown.

**go-ora cannot confirm it, and that is the driver's doing, not dbbat's.** It
still answers `driver: bad connection`, and the reason is now known: go-ora maps
ORA-00028 to a dead connection *on purpose*. `network.OracleError.Bad()` lists 28
next to 3113/3114/12537, and `defaultStmt.fetch` turns any error `isBadConn`
accepts into `driver.ErrBadConn`, so a mid-result-set ORA-00028 reaches the
caller through `database/sql` as "bad connection" whether it was parsed or never
arrived. The error text cannot separate those two, so the sibling subtest stopped
asking it to: go-ora now runs through **its own recording tap**, and the
assertion is that dbbat wrote exactly one well-formed ORA-00028 there (call
number 12, against ojdbc's 8, after 1580 of 5000 rows), held first and delivered
on the client's next call (`logMsgRefusalHeld` then `logMsgRefusalDelivered`).
Which is *stronger* evidence than the old text assertion, and it is what makes
ojdbc's `code=28` attributable to the fix rather than to ojdbc.

###### All four drivers, five client builds, measured

`TestIntegration_AsyncRefusalAgainstOCIAndPythonThin` closes the two clients the
fix shipped without, on the same fixture and through the same recording tap.
Both risks that motivated it are ruled out: sqlplus did **not** hang, and no OCI
session took the unnameable fallback. Four drivers, but five rows below, because
the OCI client is two client builds with two different on-wire encodings and
both had to be run.

| Client | Rows drained first | What dbbat wrote | What the client reported |
|---|---|---|---|
| ojdbc 23.7.0.25.01 | 1500 of 5000 | one ORA-00028, call 8, compressed | `midfetch: code=28` |
| go-ora v3 | 1580 of 5000 | one ORA-00028, call 12, compressed | `driver: bad connection` — it maps ORA-00028 to a dead conn *by design* |
| python-oracledb thin 3.4 | 1002 of 5000 | one ORA-00028, call 7, compressed | `code=28`, rendered as `DPY-4011` |
| sqlplus, Instant Client 23.3 (macOS, on PATH) | 1000 of 5000 | one ORA-00028, call 17, **fixed-width 32-bit** | `ORA-00028: session terminated: bandwidth quota exceeded for this grant`, printed verbatim |
| sqlplus, bundled 23.26 (`gvenzl/oracle-free:23-slim`) | 1000 of 5000 | one ORA-00028, call 17, **fixed-width 64-bit** | the same ORA-00028, printed verbatim |

The two sqlplus rows are **two runs, not one**: `plannedOCIClient` is a
`sync.OnceValue` settled before any container starts, so the flavor is a
property of the process (`ORACLE_TEST_OCI_CLIENT=path|container` picks it). CI
has no client on PATH and therefore measures the bundled one only — the Instant
Client row has to be re-taken by hand after a change to the fixed-width
encoding.

Every one of the five took the **delivered** path — `logMsgRefusalHeld` then
`logMsgRefusalDelivered`, with `logMsgRefusalUnnameable` never once — and no
watchdog teardown and no overshoot abandonment anywhere. The sqlplus subtest
asserts both of those as itself rather than logging them: `delta.unnameable` is
pinned at zero, and the client's own stdout has to carry the ORA-00028 text,
which is what separates *reading the fixed-width frame* from *meeting a closed
socket* — everything else there is satisfied by a socket close too. So the call the client
makes after finishing a fetch reply is, on every client dbbat supports, one it
can name: the OCI piggyback that `gateUnnameableFrame` exists for is what these
clients open a *session* with, not what they resume a drained fetch with. The
statement after the refusal fails on every client (`ORA-03113` on sqlplus,
`DPY-1001` on python-oracledb), which is the session being over, as intended.

Two client-side details are worth keeping, because both make the error *text*
useless as evidence while the frame was read perfectly:

- **python-oracledb parses it and relabels it.** `code` is 28, but the exception
  renders as `DPY-4011: the database or network closed the connection` — the
  driver folds a killed session into its own connection-closed error, much as
  go-ora folds it into `driver.ErrBadConn`. Only the error *object* separates
  "parsed the ORA-00028" from "met a closed socket", which is why the probe
  reports `code`/`full_code` rather than the message.
- **sqlplus is the one client that prints the message unchanged**, and it is
  also the only one whose frame is in the fixed-width encoding — so it is the
  end-to-end evidence that `encodeOERFixedWidth` (both layouts) produces a frame
  an OCI client reads *when written from the client leg*, which is the moment
  this fix moved.

The tap needed one change to say any of this. A fixed-width summary object is
mostly zeroes, and a run of zeroes walks cleanly as compressed integers, so the
compressed decoder does not fail on an OCI frame — it *succeeds* and reports
ORA-00000 on call 0. `decodeTappedOER` now runs both decoders and arbitrates by
the frame's own "ORA-NNNNN" text, which is the one field neither encoding can
fake.

Confidence: the enumeration is read off the code and pinned by
`TestUpstreamToClient_ByteLimitHoldsRatherThanCuttingIn`,
`TestUpstreamToClient_StopsRelayingPastTheOvershootBound`,
`TestHeldRefusalEndsTheCallTheClientIsNextParkedOn`,
`TestHeldRefusalMeetingAnUnnameableCallClosesInstead`,
`TestHeldRefusalBlocksAFrameItCannotRead`,
`TestHeldRefusalIsAnsweredExactlyOnce`,
`TestHeldRefusalTearsDownEvenWhenTheFrameWriteBlowsUp`,
`TestHeldRefusalStandsTheWatchdogDownUntilItsGrace`,
`TestHeldRefusalFallsBackToTheCloseWhenTheClientStopsTalking`,
`TestHeldRefusalWatchdogFallsBackAfterItsGraceRunsOut`,
`TestHeldRefusalStopsRelayingOnceTheOvershootBoundIsCrossed`,
`TestHeldRefusalRecordsWhatTheHandoffCost` and
`TestIdleLimitViolationSendsNoOER`; the live cases above are measured against
Oracle 23ai Free and pinned by the integration tests named with them. The driver
the ojdbc rows were taken on is **ojdbc 23.7.0.25.01**, not the 26.1 the
call-number finding is attributed to; what that does and does not license is in
"Which ojdbc these results are attributed to" above.

**Both fail-safes now fire without hand-mutated session state.**
`refusalHoldBytes` / `refusalHoldGrace` are per-session overrides of the two
constants (zero means "use the constant", so a session built without them keeps
the production bounds), and that is what makes the two paths reachable at all —
no live client produces a reply with no boundary, and no live client stops
talking on demand. `TestUpstreamToClient_StopsRelayingPastTheOvershootBound`
drives the real `upstreamToClient` over a `net.Pipe` against an upstream whose
reply never ends, and the **relay** is what runs out of bound: it returns
`ErrByteQuotaExceeded` having relayed within one packet of the bound.
`TestHeldRefusalWatchdogFallsBackAfterItsGraceRunsOut` arms the hold through
`enforceMidStreamLimits`, runs the real `LimitGuard.Watch` → `onLimitViolation`
with a millisecond grace and a client that never speaks, and asserts both
sockets dropped and the statement recorded `aborted: bandwidth quota exceeded
for this grant`. The two older tests stay: they pin the arithmetic and the
teardown, which is a different claim from "the relay and the watchdog get
there".

###### What a legitimate handoff costs, measured

Every exit of a held refusal now records the two quantities the bounds cap —
`relayed_bytes_since` (bytes relayed to the client past the violation) and
`held_for_ms` (how long the hold lasted) — and every suite that drives a live
client reads them back (`reportHandoffCost`). So the numbers below are
observations, not estimates.

The five client builds at the fetch size the suites use (500 rows of a 400-byte
payload, on loopback) are all microscopic against both bounds, exactly as the
reasoning predicted:

| Client | Fetch | Bytes past the violation | Held for |
|---|---|---|---|
| ojdbc 23.7.0.25.01 | `setFetchSize(500)` | 26 884 (0.3% of 8 MiB) | 0 ms |
| go-ora v3 | driver default | 19 | 3 ms |
| python-oracledb thin 3.4 | `arraysize=500` | 116 105 (1.4%) | 1 ms |
| sqlplus, Instant Client 23.3 (macOS, on PATH) | `SET ARRAYSIZE 500` | 127 497 (1.5%) | 10 ms |
| sqlplus, bundled 23.26 (`gvenzl/oracle-free:23-slim`) | `SET ARRAYSIZE 500` | 116 277 (1.4%) | 119 ms |

That is the *only* corner of the space those suites cover, and it is not the
worst case. Two variables move a handoff's cost and nothing else does: the
**fetch size**, which decides how much reply is in flight when the quota is
crossed, and the **link speed**, which decides how long those bytes take to
arrive — loopback divides the second to zero.
`TestIntegration_HeldRefusalHandoffCost` takes one client (python-oracledb thin)
to each extreme, the slow link through a rate-limited `recordingTap`:

| Case | Bytes past the violation | Held for |
|---|---|---|
| `arraysize`/`prefetchrows` 3000 on **4000-byte** rows (a ~12 MB fetch batch), loopback | **8 394 885 — the bound, crossed** | 88 ms |
| `arraysize` 2000 on 400-byte rows, over a **128 KiB/s** link | 537 122 (6.4%) | **6 541 ms (22% of the grace)** |

Both rows say something the loopback table cannot.

**8 MiB is not slack; it is roughly one large fetch batch.** At a 3000-row array
size on the widest non-LOB column Oracle has, the batch is about 12 MB, so a
successful handoff needed ~11.7 MiB — `refusalHoldMaxBytes` fired first, the
session ended on the socket close, and that client got `DPY-4011` with `code=0`
(a dead connection) instead of the ORA-00028 it would have got at a smaller
fetch size. Nor is there a larger value that would settle it: the array size is
the client's to choose, so no finite bound covers every legitimate handoff.

**The two bounds meet at a link speed.** 537 KB took 6.5s over the throttled tap
— an effective 80 KiB/s once the proxy and the tap are in the path — so a tail
at the full 8 MiB bound would take about 105s on that link, three and a half
times the grace. Below roughly 280 KiB/s of effective throughput the grace is
the binding constraint and the byte bound is unreachable; above it, the reverse.

**That crossing is accepted rather than designed away, and it is reported.** The
alternative was to make the grace conditional on progress — extend the wait while
bytes keep arriving, capped by `refusalHoldMaxBytes`, which turns the grace from
a deadline into an idle timeout and leaves a single binding bound. It was
declined: the grace is the fail-safe for *a client that stopped talking*, and an
idle timeout would let a trickling upstream hold an over-quota session for as
long as it takes to relay 8 MiB. dbbat normally sits next to the database, where
280 KiB/s is not a rate anything runs at, so the case is speculative — but it is
indistinguishable at the client from the other three fail-safes, all of which
surface as ORA-03113.

So the crossover names itself in the log instead. When the grace expires on a
hold that was **still being fed** — bytes moved past the violation, and the last
of them reached the client within a third of the grace — `onLimitViolation` emits
a second WARN alongside the teardown:

```
a held limit refusal was cut by its grace while the client was still draining the reply:
on this link the overshoot bound was unreachable
  relayed_bytes_since=… held_for_ms=… effective_bytes_per_second=… crossover_bytes_per_second=…
```

`crossover_bytes_per_second` is `refusalHoldMaxBytes / refusalHandoffGrace` — the
~280 KiB/s above — and `effective_bytes_per_second` is what this hold actually
drained at, so the line carries its own proof rather than an assertion. Nothing
branches on it and neither bound moves. A client that simply went quiet is not
reported this way: no bytes at all, or a tail that arrived early and stopped,
both fail the predicate (`heldRefusalWasStillReceiving`), which is the whole
point — the record is only worth anything if it separates a slow link from a
silent client. Its one blind spot is honest and bounded: a tail small enough to
fit entirely in the client socket's send buffer is handed to TCP in one go, so
the relay sees no progress while the client is still draining it. The crossover
only arises for overshoots far larger than a socket buffer.

**Both of those numbers — the window and the buffer — were first sized against
the wrong quantity, and the end-to-end subtest is what found it.** The record was
unit-tested from synthetic state and passed, but it never once fired against a
live slow client:

- the relay's writes are not paced by the packet rate. A write completes when
  the client socket frees space, and TCP frees it in receive-window updates,
  which arrive at roughly *half the receive buffer* at a time. Measured through a
  32 KiB/s tap, a relay writing continuously right up to the teardown still had
  **4.5s between its last two completed writes** — outside the tenth-of-the-grace
  window the predicate used, so the record was skipped. Hence a third.
- "a socket buffer" is not a few hundred kilobytes. A **683 100-byte** tail went
  into a loopback socket in **1.5s** and was still being drained by the client
  **100s** later, with nothing for the relay to see in between. On a real link
  TCP sizes that buffer to the bandwidth-delay product, so a poor link keeps it
  small; a userspace throttle on loopback does not. The subtest therefore has to
  drive megabytes to reach the regime a WAN reaches with hundreds of kilobytes.

`TestAbandonedHoldNamesTheCrossoverOnlyWhenTheClientWasStillDraining` pins the
three shapes as unit tests; the third subtest of
`TestIntegration_HeldRefusalHandoffCost` drives python-oracledb at a 1500-row
array size on 4000-byte rows (a ~6 MB tail) over a 32 KiB/s tap, where a real
tail outlasts the real 30s grace, and reads the record back — 1 589 756 bytes in
30 002 ms, an effective **52 988 B/s** against the 279 620 B/s crossover rate,
19% of the byte bound. When it declines instead, the same four numbers go out at
DEBUG (`a held limit refusal was abandoned at its grace, but not as a bound
crossover`), which is what makes a missing record diagnosable rather than
silent.

**The values are kept, and this is why.** Narrowing either would push clients
that are behaving normally onto the socket close, which is the pre-fix behaviour
the hold exists to replace — 128 KB and 6.5s are real observations, and a bound
near them would fire on ordinary traffic. Widening is the more tempting move
after the first row above, and it is still refused: both are *enforcement*
limits before they are ergonomics. 8 MiB is already a large overrun to allow
past an exhausted quota (28× the budget in the fixture that measures it), and
what a client loses beyond either bound is the **message**, not the enforcement
— the session ends either way, the statement is recorded with the real reason
either way, and the difference is ORA-03113 instead of ORA-00028.

They are also deliberately **not** operator-visible. The per-session override
fields (`refusalHoldBytes` / `refusalHoldGrace`) are the seam if that ever
changes, but a knob here would let a deployment buy a friendlier error code with
enforcement, and the only demonstrated symptom is that one cosmetic difference.
The measurement above is what an operator meeting it needs: a client seeing
ORA-03113 rather than ORA-00028 on a quota trip has a fetch batch over 8 MiB or
a link under ~280 KiB/s, and neither is a dbbat fault to fix by widening. Which
of the two it is no longer has to be inferred — the byte case logs
`ended the session: a held limit refusal never reached a call boundary`, and the
slow-link case logs the crossover record above.

##### The refusal that happens before the session: AUTH Phase 2

A client can be refused before there is a session at all — no active grant, a
service name matching several dbbat databases, a key that answers no verifier —
and `sendAuthFailed` writes that refusal. It used to write a frame of its own
invention: `0x00 0x00 0x08`, the ORA code as a compressed integer, and the
message as a bare CLR. That is not an error structure, and **python-oracledb thin
turned every AUTH-phase refusal into a driver bug**:

```
DPY-5002: internal error: read integer of length 39 when expecting integer
of no more than length 4
```

39 is not a protocol quantity. It is `len("invalid username/password; logon
denied")`. The driver read type `0x08` as a return-parameters message, called
`read_str_with_length` → `read_ub4`, landed on the CLR's length byte and reported
it as an integer width. The three refusals therefore reported 39, 59 and 92 — the
lengths of dbbat's own three messages — and the reporter concluded the thin
driver was at fault and began porting to thick mode, which would not have helped.

The frame is now the same OER `writeTTCError` sends, from the same builder
(`encodeOERPacket`); `buildAuthFailed` is gone. Two fields the mid-session path
gets for free have to be supplied here:

**The call number.** `observeClientCallNumber` runs on the proxy loop, which a
session refused at AUTH never reaches, so the refusal would end call zero — the
ORA-18745 case above. `observeAuthCallNumber` takes it off the newest AUTH packet
instead: Phase 1 for a client refused before the challenge, Phase 2 for one
refused on its key. Both are ordinary TTC ops (`03 76 <seq>` / `03 73 <seq>`).

**The summary's trailing field count**, which is the one that cannot be left at
its default. Mid-session an unlearned tail costs the message text and nothing
else, which is why `nextOERFrame` writes zero until an upstream OER teaches it
better. At AUTH the text *is* the fix — "request access via dbbat" is the whole
point of the frame — and a client that expects the two 20c fields and does not
find them lands on the message's length byte, which is DPY-5002 again, this time
inside a well-formed OER. `authRefusalOERShape` therefore guesses, and the guess
is **customHash**: a modern client (the 12c/18453 challenge) gets two, a legacy
one (go-ora's 6949) gets none. That is the line the two hard-coded challenge
summaries in `buildAuthChallengeEndMarker` already fall on — decode them and the
6949 one carries no extra fields, the 18453 one carries two, and the 153-byte OCI
capture carries two in the 64-bit fixed-width layout — and it is the line the
real server OERs in `ttc_oer_encode_test.go` fall on. It is **not** the negotiated
TTC field version: go-ora's is the *higher* of the two (see "The AUTH function
header is negotiated, not fixed"), so a version rule gets both clients backwards.
A tail learned off a real upstream OER still wins, and an OCI session has one
before it is ever challenged (`beginUpstreamAuth` runs first).

`TestIntegration_AuthRefusalAcrossClients` revokes the fixture user's grant and
meets the refusal with each client. Measured against Oracle 23ai Free:

| Client | What the client reported |
|---|---|
| python-oracledb thin 3.4.2 | `class=DatabaseError code=1045 full_code=ORA-01045`, message `ORA-01045: no active grant for this database; request access via dbbat` — where it used to report DPY-5002 |
| sqlplus, Instant Client 23.3 (macOS, on PATH) | `ORA-01045: no active grant for this database; request access via dbbat`, printed verbatim |
| go-ora v3 | `ORA-1045 error occur at position: 0` — the code, its own wording |

A fourth subtest takes the *post-challenge* refusal, which is where the summary
tail follows the verifier the challenge was actually built with rather than the
negotiation: with a grant in place and a bogus key, python-oracledb reports
`class=DatabaseError code=1017 full_code=ORA-01017`, message `ORA-01017: invalid
username/password; logon denied` — the 39-byte message whose length DPY-5002 used
to report. It runs last because it is the one case that needs a grant: a user
without one is turned away before their key is looked at, so every other subtest
reports ORA-01045 whatever password it sends.

The sqlplus row is the flavor `plannedOCIClient` settled on for that run (a
client on PATH wins when there is one); CI has none and measures the bundled
23.26 client instead, which takes the 64-bit fixed-width layout — the same split
the mid-reply table above spells out.

The go-ora row is the accepted cost of the guess, and it is a real trade rather
than an oversight. go-ora negotiates customHash like a modern client but parses
like a legacy one — its summary reader takes the message CLR straight after the
wide RetCode pair — so it reads dbbat's first trailing 20c field as an empty
message and renders the code itself. The two layouts are mutually exclusive: no
byte sequence puts a non-empty CLR where go-ora looks *and* two integers where
python-oracledb looks. Given that, the tail goes to the client that **cannot
parse the frame at all** without it over the one that loses a sentence. The
refusal's ORA code reaches both.

The probe reads python-oracledb's exception *object* — `class`, `code`,
`full_code` — and not its text, for the same reason the mid-fetch probe does: the
failure being measured produced an `InternalError` with no ORA code anywhere in
it, so "the driver parsed the refusal" and "the driver could not read the frame"
are indistinguishable from the message alone.

**The third refusal — an ambiguous service name — is covered by unit test only,
and that boundary is deliberate.** It is the one the original report was about
(`MUTU01`, a service name shared by several dbbat databases), and it is issued
from a different branch: `disambiguateDatabase`, which runs *before* the
challenge, off the username in AUTH Phase 1.
`TestDisambiguateDatabase_RefusesWithAReadableORAError` drives that branch against
a real store — three server rows sharing one `oracle_service_name`, grants on
two of them — and follows the same three steps `run()` does
(`disambiguateDatabase` → `authRejectFor` → `sendAuthFailed`), decoding the frame
off the socket: the ORA code, the whole 92-character sentence, the OER's own
field walk, and the call number of the Phase 1 the client is parked on. Its
sibling subtests cover the other two outcomes of the same branch (no grant on any
candidate → ORA-01045 "no active grant", exactly one → that database selected).

What no test does is drive it with a *live client*, and the reason is
`resolveDatabase`: it resolves the connect string against a dbbat server **name**
first and only falls through to the shared-service-name candidate list when that
misses. The Oracle fixture's single server is named after the service it serves,
so reaching the candidate list from `TestIntegration_AuthRefusalAcrossClients`
means arranging for that name *not* to match the connect string mid-fixture.
That is now possible without deleting the row: `store.ServerUpdate.Name` renames
a server (`PUT /api/v1/servers/:uid`), so a fixture can rename its row to
something the client never sends and keep the grants and history hanging off its
`database_id`. A live-client version of this case is therefore feasible for the
first time — it is simply not written yet. The frame is the same one the two
measured refusals carry (same builder, same shape decision, same summary tail),
so what goes unmeasured is the *branch's* wiring, not the encoding — and that is
what the unit test pins.

##### Keys that cannot do Oracle, and the refusal that says so

O5LOGON needs a verifier derived from the API key. Keys are Argon2id-hashed, so
that verifier cannot be recovered afterwards: it exists only if it was derived at
mint time. **Every key minted before Oracle support therefore authenticates
against the REST API and every other protocol and can never be used for Oracle**
— and until 0.25 nothing said so anywhere. The production sighting (2026-08-13, a
key created 2026-07-12) is the shape of it:

```
O5LOGON verifiers loaded — any of these API keys works for Oracle login
  candidates=3 primary_key_prefix=dbb_8kre has_18453=true
AUTH Phase 2: candidate did not decrypt AUTH_PASSWORD  key_prefix=dbb_8kre …
WARN client authentication failed  error="API key verification failed: no candidate key decrypted AUTH_PASSWORD (3 tried)"
```

The three candidates are the user's *other*, newer keys. The key actually being
presented is not in the list at all — that is what makes it invisible — and the
client saw `ORA-01017 invalid username/password`, indistinguishable from a typo.
Minting a new key happens to fix it, which hides the cause and teaches nothing.

**The listing.** `GET /api/v1/keys` (and the single-key fetch) now carry
`oracle_capable`, shown in the UI's key list as a per-row badge plus a banner
counting the live keys that cannot do Oracle. The predicate is a *decryption*,
not a column test — `store.APIKey.DecryptedO5LogonVerifier6949`, which is the
same call `decryptVerifierData` makes to build a challenge, so the listing and
the proxy cannot disagree. Material that no longer decrypts under the running
`DBB_KEY` is reported unusable for exactly the reason the proxy treats it as no
candidate. The field is a `*bool`: absent when the process has no master key and
therefore cannot tell, so "unknown" never reads as "unusable".

**The refusal.** dbbat cannot say *which* key was presented. It challenges from
the user's shared salts and learns only that no candidate decrypted
`AUTH_PASSWORD`; the presented key left no trace, and in this failure it was
never a candidate. What it can say — and now does — is the strictly weaker,
still-actionable thing: when a login is refused and the user owns live keys with
no usable verifier, the message counts them and says to mint a new one. The code
stays **ORA-01017** (the credential really was refused) and "invalid
username/password" stays the primary clause, because dbbat does not know the key
just typed was one of them. It is one more case in `authRejectFor`, carried there
by a typed error (`keysWithoutVerifierError`) so the sentinel callers classify by
survives, and it rides the same OER frame as the refusals above. Counts and
advice only: no prefixes, no names, nothing derived from the material — the
precedent for naming an account-shaped fact to an unauthenticated client is
`ErrNoActiveGrant`, on this same frame.

**Backfill-on-use was considered and rejected.** A key presented over REST
arrives in plaintext, so its verifier *could* be derived and written at that
moment, silently healing every legacy key on first use. It is not implemented, and
should not be: verifier material is encrypted rather than hashed — unlike the key
hash itself — so writing it for every key that has ever been used widens what a
stolen store yields, to save the user one key rotation. The store's
"a leaked database yields no usable key" property is worth more than the
convenience. Reporting the fact is the honest fix.

##### Refusals on Oracle 19c: what is covered, and what is still outstanding

Everything above is measured against **Oracle 23ai Free**, because that is the
only image with no licence and therefore the only one an integration suite can
start. 19c is the version most dbbat deployments actually proxy, and it is not
interchangeable: the refusal frame is shaped from what the session negotiated,
and 19c negotiates differently.

**The production measurement that opened this.** On 2026-08-13, against
`dbbat.tools.stonal.io` running image **0.23.2**, upstream `Oracle Database 19c
Standard Edition 2`, under a `read_only` grant, with python-oracledb 3.4.2 thin:

- dbbat blocked the write correctly — `WARN query blocked by access control …
  write operations not permitted with read-only access`.
- the client never received it. A first run **hung past two minutes** with no
  response. With `conn.call_timeout` set, the call came back after 30s as
  `DPY-4011: the database or network closed the connection`, the connection was
  dead for every subsequent statement (`DPY-1001`), and the interpreter exited on
  a segfault (139) during driver teardown.

That is the exact opposite of what `TestIntegration_BlockedStatementRefusesPythonThin`
asserts and passes on 23ai. **0.23.2 predates the whole mid-session refusal
rework** — `ttc_oer_encode.go`, "end the client's call on a refusal with a real
OER frame", "refuse sqlplus/OCI in the encoding and framing it waits for" — so
it is a measurement of code that no longer exists. Whether current code still
fails that way on a live 19c is **not established here**; that re-measurement
needs a deploy and a 19c instance, and it is outstanding.

**What is established, and runs in CI on every commit:**
`internal/proxy/oracle/refusal_19c_test.go`. The corpus already contains real 19c
recordings — the premise that it was 23ai-only is wrong. `go_ora.pcapng` and
`dbeaver_init.pcapng` carry `Oracle Database 19c Standard Edition 2 Release
19.0.0.0.0 - Production` verbatim; `python_thin.pcapng` and `dbeaver.pcapng`
carry the same server fingerprint (42-entry capability array, `caps[7]` = 12)
and none of the 23ai captures do (54 entries, `caps[7]` = 27).
`TestOracle19cCaptures_AreReallyA19cUpstream` pins that provenance, because it is
what licenses the word 19c in the rest of the file.

`TestRefusalOn19c_ReachesTheClientOnAStillUsableSession` then replays one of
those recordings through the *production* observers — `observeCustomHashFlag`,
`observeBigClrChunksFlag`, `observeOERServerCaps`, `observeClientAuthEncoding`,
`observeOERClientVersion`, and `interceptUpstreamMessage`, so the OER layout is
learned off that 19c server's own end-of-call frames — arms a restrictive grant,
and drives blocked statements through the real `clientToUpstream` relay over a
pipe pair. It asserts all three properties the measurement above lost, not just
the error text:

| property | how |
|---|---|
| an ORA error arrives | the frame is decoded by the same strict walk the AUTH refusal uses (`decodeAuthRejectOER`), so the message CLR has to sit exactly where *this session's* negotiated shape says — a tolerant "scan for ORA-" decode passes on a frame no client can parse |
| it arrives promptly | every read carries a 5s deadline. The failure being guarded against is a two-minute hang, so a reintroduced one fails the suite in seconds instead of hanging it |
| the connection survives | the next statement is read off the *upstream* socket unchanged, a second refusal is answered on the same session with an advanced sequence number, and the relay ends on the client's own EOF with no error |

Covered refusals: `read_only`, `block_ddl`, the Oracle pattern list (`ALTER
SYSTEM`, which is the one refusal a full-write grant still meets), and an
exhausted quota. `block_copy` is covered by *asserting it refuses nothing* — an
Oracle COPY is a client-side SQL\*Plus command, never a server statement, so it
is deliberately absent from `hasStatementControls`, and a write under a
block_copy-only grant is forwarded.

**The statement being refused is synthetic, and cannot be otherwise.** No
recording contains a refused statement — nobody records a session being refused —
and the refusal frame is dbbat's own invention rather than something a server
sends, so there is nothing to replay for it. The exec frames come out of this
package's own builders in the wire shape each recorded client used (the piggyback
exec for go-ora, the `11 69` close-list-plus-execute for DBeaver/JDBC thin). The
quota subtest is the one that refuses a **recorded** 19c exec frame byte for
byte, since a quota refuses every statement rather than only a write.

Two things fell out of the replay and are pinned as their own tests, because both
bear on the frame a 19c client can read:

- **19c sends no trailing summary fields, to any client.** The two are Oracle's
  "fields added in Oracle Database 20c", and 19c predates 20c. The same
  python-oracledb thin build that gets **two** from 23ai gets **none** from 19c
  (`TestOracle19cSummaryTail_IsWhatThatServerSends`). dbbat is right by
  construction here rather than by luck: mid-session `nextOERFrame` leaves the
  count at zero until an upstream OER teaches it, and on 19c what it learns is
  zero. A change that started *assuming* the 20c tail would break the version
  that has no such fields.
- **On 19c the tail is learned before the AUTH-phase refusal can need it.** The
  upstream's AUTH **Phase 1** response already carries a summary object, so
  `authRefusalOERShape`'s modern-client guess (which would be wrong on 19c) never
  applies — the learned shape wins one packet before a Phase 2 refusal
  (`TestOracle19cLearnsItsTailBeforeAuthPhase2`).

**Not covered:** a live 19c client end to end. There is no licence-free 19c image,
and a suite leg that can never run in CI is not coverage, so no opt-in
licensed-image build tag was added. What the tests above measure is the frame and
the session, against a real 19c negotiation; what only a live 19c can settle is
the re-measurement of the production symptom, which stays with the owner.

### Oracle NUMBER Encoding

Oracle NUMBER is a variable-length, sign-and-magnitude, base-100 format:

```
Byte 0:     Exponent + sign. High bit set = positive; base-100 exponent =
            (byte & 0x7f) - 65 (positive) or ((byte ^ 0xff) & 0x7f) - 65 (negative).
Byte 1..N:  Base-100 mantissa digits. Positive: digit = byte - 1 (00-99).
            Negative: digit = 101 - byte, with a trailing 0x66 terminator.
```

The value is `sign × mantissa × 100^(exp100 - n + 1)`; `formatOracleNumber` lays
the digits out two decimal places each and places the point accordingly, so
integers **and fractionals of either sign** decode exactly. Examples:
- `c1 02` → **1**
- `c1 2b` → **42**
- `c1 04 0f` → exp100=0, digits 3,14 → **3.14**
- `c0 33` → exp100=-1, digit 50 → **0.5**
- `3e 3b 66` → **-42**

Special case: `0x80` alone = **0**.

Cross-checked against go-ora's reference decoder in `TestDecodeOracleNumberToString_Goora`
and verified end-to-end against `testdata/go_ora_numbers.pcapng`
(`TestDumpReplay_Numbers`).

When the column type is known (from the describe records — see "Column names"),
NUMBER values are decoded by type via `formatOracleNumber`, so negative NUMBERs
decode correctly. Without a type — continuation packets, or a server layout the
describe parser can't read — the proxy falls back to `decodeOracleRawValue`,
which tries ASCII first; a negative NUMBER whose bytes all fall in the printable
ASCII range (e.g. `-42`) is then captured as text.

`BINARY_FLOAT` (4 bytes) and `BINARY_DOUBLE` (8 bytes) are stored in a sortable
form — the sign bit is flipped for positive values and every bit is inverted for
negative values — so the raw bytes order numerically. `decodeOracleBinaryFloatString`
undoes that transform before reading the IEEE-754 value; these need the column
type (4/8 raw bytes are otherwise ambiguous).

### Oracle DATE Encoding

7 bytes:

```
Byte 0: century (value - 100, so 120 = 20th century → 2000s)
Byte 1: year   (value - 100, so 126 = year 26 → 2026)
Byte 2: month  (1-12)
Byte 3: day    (1-31)
Byte 4: hour   (value - 1, so 1 = 00:00)
Byte 5: minute (value - 1)
Byte 6: second (value - 1)
```

Example: `78 7e 04 04 13 2f 1c` → 2026-04-04 18:46:27

### Oracle TIMESTAMP Encoding

TIMESTAMP extends DATE with fractional seconds; TIMESTAMP WITH TIME ZONE adds a
zone. The 7-byte prefix holds either the UTC instant or the local wall clock,
selected by byte 11's `0x40` flag (see below).

```
Bytes 0-6:  DATE portion (same layout as above)
Bytes 7-10: fractional seconds — nanoseconds, big-endian uint32
Bytes 11-12 (WITH TIME ZONE only):
  If byte 11 high bit (0x80) is set → named-region id (not resolved to an offset here)
  Else → numeric offset (only the low 6 bits of byte 11 hold the hour):
    tz hours   = (byte 11 & 0x3f) - 20
    tz minutes =  byte 12 - 60          (both go negative for negative offsets)
    byte 11 bit 0x40 = "time in zone" flag:
      set   → bytes 0-6 are already the LOCAL wall clock (no shift)
      clear → bytes 0-6 are UTC; shift into the offset zone to get local time
```

- 11 bytes → TIMESTAMP / TIMESTAMP WITH LOCAL TIME ZONE (rendered as UTC wall clock).
- 13 bytes → TIMESTAMP WITH TIME ZONE (rendered as the local wall clock with a
  `+HH:MM` suffix).

Examples (both render to a `+05:30` local clock):
- 19c, flag clear: `78 7e 05 18 08 05 39 2f 07 5e 20 19 5a` → byte 11 `0x19`, prefix is
  UTC `07:04:56`, shift `+5h30m` → **`2026-05-24 12:34:56.789012 +05:30`**.
- Free 23ai, flag set: `78 7c 03 0f 0f 1f 2e 07 5b ca 00 59 5a` → byte 11 `0x59`
  (`0x59&0x3f=0x19=25 → +5h`, `0x40` set), prefix `14:30:45` is already local →
  **`2024-03-15 14:30:45.123456 +05:30`**.

## Connection Flow

```
Client                          DBBat Proxy                     Oracle
  │                                │                               │
  │  TNS Connect (service_name)    │                               │
  │───────────────────────────────>│                               │
  │                                │  Look up database by          │
  │                                │  service_name or db name      │
  │                                │                               │
  │                                │  TNS Connect (forwarded)      │
  │                                │──────────────────────────────>│
  │                                │  TNS Resend                   │
  │                                │<──────────────────────────────│
  │  TNS Connect (retry)           │  TNS Connect (forwarded)      │
  │                                │──────────────────────────────>│
  │                                │  TNS Accept                   │
  │  TNS Accept                    │<──────────────────────────────│
  │<───────────────────────────────│                               │
  │                                │                               │
  │  TTC Set Protocol              │  (relayed transparently)      │
  │  TTC Set Data Types            │                               │
  │  TTC AUTH Phase 1 + 2          │                               │
  │<──────────────────────────────>│<─────────────────────────────>│
  │                                │                               │
  │  TTC Execute (SQL)             │  Intercept: extract SQL       │
  │───────────────────────────────>│  Log query, forward           │
  │                                │──────────────────────────────>│
  │                                │  Response + rows              │
  │  Response + rows               │  Intercept: capture rows      │
  │<───────────────────────────────│<──────────────────────────────│
```

The proxy is fully transparent — it forwards raw TNS packets without modification. SQL extraction and row capture happen by inspecting copies of the data, never altering the traffic.

Captured rows do not go to the database one at a time. `captureRow` hands each
row to the process-wide batching writer (`internal/proxy/shared/rowwriter.go`),
which flushes ~1000 rows (or ~8 MB) at a time and never blocks the capture
path: on a full queue the row is dropped and the query is flagged
`results_dropped`. The parent `queries` row is still created before the first
row is queued (`persistQueryRecord`), because `query_rows.query_id` is a
foreign key, and `completeQuery` waits on the writer's flush barrier before
marking the query complete. Before this, every captured row cost a synchronous
INSERT round-trip inline with the proxy — up to `max_result_rows` (100 000 by
default) of them on a single query.

### Database resolution and shared service names

The service name from the TNS Connect descriptor is first matched against dbbat
database **names** (exact match), then against `oracle_service_name`. Several
dbbat logical databases can share one upstream `oracle_service_name` (e.g. five
schemas of a mutualized instance behind `MUTU01`). Because the database is
resolved at Connect time — before AUTH Phase 1 reveals the username — an
ambiguous service name is handled by deferring the final choice:

- all candidates must share the same upstream `host:port` (otherwise the
  connection is refused immediately — there is no single address to relay to);
- after AUTH Phase 1, the candidates are filtered by the connecting user's
  active grants: exactly one match selects that database; zero rejects with
  "no active grant"; several rejects with a message asking the user to connect
  with the unambiguous dbbat database name instead.

The `GET /api/v1/databases/{uid}/connection` endpoint therefore advertises the
dbbat logical name in the EZ-Connect string whenever it is EZ-Connect-safe
(letters, digits, `_`, `.`, `-`), falling back to the raw upstream service name
for names containing spaces or parentheses.

#### The upstream comparison is textual, and the conflict is reported instead

The "all candidates must share the same upstream `host:port`" check compares the
addresses **as strings**. A CNAME in one row and the A-record of the same machine
in another therefore read as two upstreams, and the connect is refused ORA-12514
even though every candidate points at one database. That happened in production:
three rows carried `oracle_service_name = MUTU02` under
`oracle-abymutualise02.db.stonal.io` and
`abymutualise02.cusruf0cguz3.eu-west-3.rds.amazonaws.com`.

The compare stays textual on purpose. Resolving each candidate's host would put
a DNS lookup on the connect path and could answer differently between two
connects of the same DSN, turning a deterministic refusal into an intermittent
one. So the *misconfiguration* is surfaced rather than worked around:

- `store.OracleServiceNameConflictFor` is the single definition of "these rows
  disagree", shared by the proxy and by the two fleet queries
  (`ListOracleServiceNameConflicts`, `GetOracleServiceNameConflict`) — a second,
  SQL-shaped implementation would be exactly the drift that lets the UI call a
  configuration healthy while the proxy refuses it;
- the admin server listing, the per-row `GET /api/v1/databases/{uid}` and the
  create response carry `oracle_service_name_conflict`, and the servers page
  renders an amber marker on the service name naming every row and address
  involved;
- the connectivity check reports it as an advisory `warnings` entry
  (`oracle_service_name_conflict`) — the check itself still passes, because the
  row *is* reachable; what is unreachable is the shared service name;
- the refusal names the service name, the number of claiming rows and the number
  of upstreams, and logs the full conflict (row names included) at WARN. The row
  names deliberately stay out of the wire message: `resolveDatabase` runs before
  authentication, and the same reasoning that keeps ORA-01017 generic applies.

Soft-deleted rows and non-Oracle rows never raise a conflict, and only the
dedicated `oracle_service_name` column counts — never the database-name fallback
`oracleServiceName` uses for probes — because that column is what the candidate
lookup keys off.

#### The full connect descriptor as an escape hatch: spaces yes, parentheses no

When a dbbat server name is not EZ-Connect-safe, the connection endpoint falls
back to the raw upstream service name, which is what lands a client in the
shared-candidate path above. A client *can* sidestep EZ-Connect by sending a full
connect descriptor, but only so far — measured in
`TestParseServiceName_NamesEZConnectCannotExpress`:

| Client sends | `parseConnectDescriptor` yields | Usable? |
|---|---|---|
| `(CONNECT_DATA=(SERVICE_NAME=abyla mutu ro))` | `abyla mutu ro` | **yes** — spaces round-trip |
| `(CONNECT_DATA=(SERVICE_NAME="abyla mutu ro"))` | `"abyla mutu ro"` | no — the quotes stay in the value |
| `(CONNECT_DATA=(SERVICE_NAME=abyla_x (R/O)))` | `abyla_x (R/O` | no — truncated at the first `)` |
| `(CONNECT_DATA=(SERVICE_NAME="abyla_x (R/O)"))` | `"abyla_x (R/O` | no — quoting does not rescue it |

So the descriptor is a genuine escape hatch for a name containing **spaces**, and
nothing else: quotes are not syntax to this parser, and `serviceNameRe`'s value
class (`[^)]+`) cannot carry a parenthesis at all. Teaching it to would also mean
teaching `rewriteServiceName` the same quoting — it locates the value in the live
packet from the parsed text — so it is not a parser-only change. The durable fix
is the naming rule: server names are slugs
(`specs/todos/2026-08-13-23-server-names-must-be-slugs.md`).

## What the session capture records

The two directions of an Oracle capture are recorded at different points, and it
is worth knowing which when reading one.

**server→client** is a **write tap on the client socket**
(`dump.NewWriteTapConn`, installed by `startDumpIfConfigured`). It used to be an
explicit call in `upstreamToClient`, which meant a capture held only the frames
*relayed from the upstream*: every OER dbbat writes itself — the `read_only` /
`block_ddl` / `block_copy` / quota / expired-or-revoked refusal, the
statement-dbbat-could-not-fully-read refusal, the ORA-00028 a held mid-stream
limit delivers — went straight to the socket and was never captured. A capture
of a refused statement therefore showed the statement and then silence, which
reads as a dropped connection rather than as an enforced control (found while
diagnosing the fragmented-MERGE incident). The tap sits where the bytes leave,
so a refusal path added later cannot bypass it, and the framing is unchanged:
`writeTNSPacket` writes `pkt.Raw` in a single `Write`, so one TNS packet is
still one captured frame.

**client→server** stays on the explicit per-packet calls in `clientToUpstream`
and in the fragment collector (`reassembly.go`), and cannot move to a socket
tap: `readTNSPacket` reads a header and then a body, and the collector's peek
takes one byte off the stream and hands it back through `prefixedConn`, so a
read tap would record those chunk boundaries instead of TNS packets — and would
double-record everything the reader already dumps. Note that this direction
records the client's packet **before** gating, so a blocked statement is in the
capture even though it never reached the upstream.

Only the post-auth phase is captured, because the file is named after the
connection row: a login refused by `sendAuthFailed` has no capture to land in.
See `docs/dump-format.md`, "What a capture contains", for the same table across
all five protocols.

## Known Limitations

- **Any API key works for Oracle login (per-user salts)**: The Oracle username from TTC AUTH Phase 1 maps to the dbbat user (lowercased) for grant checks and connection tracking, and any of that user's API keys created since the per-user-salt scheme can authenticate — see "Per-user O5LOGON salts" below. Two caveats: keys created before the scheme (legacy per-key salts) still fall back to first-key-only behavior until a new key is created, and clients that send an empty `AUTH_PASSWORD` (SQLcl / JDBC thin 23c+) are authenticated by their `AUTH_PBKDF2_SPEEDY_KEY`, which also tells dbbat which of the user's keys they hold.
- **Fetches are not gated**: dbbat intercepts no fetch op. It used to carry a `0x11` fetch reading that gated "a fetch starting a fresh pending query" as a re-execution, but message type `0x11` is the piggyback message type and no client sends a fetch that way — real fetches are `03/05`, which dbbat does not intercept — so the reading was only ever reached by misparsing piggybacks (the bug under "Two OCI encodings, not one"). It has been deleted; the re-execution frames that are real (the SQL-less `OALL8`, the `03/0x4e|0x04` piggyback, and the `03 5e` declaring no statement in either the thin header — ojdbc6's — or either OCI one — sqlplus driving a cursor, in the 4-byte dialect's header or the 64-bit dialect's) are enforced unchanged. Wiring the gate to `03/05` is a behaviour change on the hot path and needs its false-positive rate measured on a live suite first — the reasoning is kept under "Cursor re-execution".
- **Row capture is best-effort**: The TTC binary format varies across Oracle client versions. Some clients/query types may produce partial or no row capture. SQL text extraction works reliably across all tested clients.
- **Column names**: Real column names come from the describe column-definition records (`parseColumnDescribes` in `describe.go`), in **both** encodings — the compressed one thin clients speak and the fixed-width OCI one (`describeColumnLayoutWide`), chosen by the session's own learned shape — so single-char aliases (`SELECT level AS n`) and unnamed expressions (`SELECT count(*)`) get their true names and positions on sqlplus and SQL*Developer as well. Only genuinely unnamed expression columns fall back to a synthetic `COLn` label. If the records don't parse on some server layout, decoding falls back to heuristic name-scanning plus describe-header count padding, so the column count (and row framing) stays correct.
- **DML row counts**: INSERT/UPDATE/DELETE affected-row counts are captured from the v315+ OER status block (TTC func `0x04`, embedded in the execute Response) and stored as `rows_affected`, for clients whose OERs carry the end-of-call bit and (since the fix above) for those whose don't. **Failed statements record their ORA error text on every client**, out of the *standalone* func `0x04` that is how failures actually arrive — see the measurement under "the OER end-of-call bit is not universal", which found the bit to be a property of the call rather than of the client. That now includes a failure raised **mid-fetch**, once column definitions are decoded — measured at 14 900 rows into a 20 000-row fetch on **four** clients, and accepted there only when the OER also names the cursor whose rows are streaming; see "A failure raised mid-fetch". "Every client" includes the OCI ones (sqlplus, Instant Client, SQL*Developer over OCI) only since `decodeOERFieldsAtLayout`: they marshal the summary object fixed-width, dbbat read TTC compressed integers only, and until then *every* failing statement on those clients — mid-fetch or not — was recorded as a success. A **successful** OCI call is a separate reading again, added later still (`decodeFixedStatusOERAt`): the standalone summary object that ends every OCI fetch reports ORA-01403 with a bare `CallStatus 0x1`, so until it was read, an OCI statement was completed by the *next* one's `flushPendingQuery` — no `rows_affected`, and a `duration_ms` measuring the client's think time. See "a successful call on an OCI client" for the predicate and its measured bounds. What is still not covered is a mid-fetch failure whose OER names a *different* cursor (none has been observed; it fails closed to the old no-error behaviour and logs a DEBUG line), any mid-fetch failure on a client not captured, and — the one to know about — **an OCI DML's `rows_affected`, which is still NULL**: its summary object is *embedded in a Response* with a populated logical-rowid DLC, a third fixed-width layout the RetCode anchor refuses (`sqlplus_midfetch_fail.pcapng` packet #31), so the statement is closed by the next one's flush. That is out of scope of the status reading above and tracked by the gated `TestIntegration_DMLRowCountLandsFromItsOwnOEROCI`; see "What is still NULL: an OCI DML's `rows_affected`". See `ttc_oer.go`.
- **Bind values (parameterized queries)**: Bind values are captured from both the legacy `OALL8` execute path (`decodeBindValues`) and the v315+ **piggyback exec** path that modern clients use (`extractPiggybackBinds`, func `0x03` sub `0x5e`). The piggyback binds sit length-prefixed at the tail of the message; they're located as the suffix that parses as exactly as many values as there are distinct bind placeholders in the SQL, and each is decoded by content via `decodeOracleRawValue` (so a NUMBER bind like `42` renders as `42`, not hex). Verified against `testdata/go_ora_binds.pcapng` (`TestDumpReplay_Binds`). Captured binds are now persisted to `queries.parameters` (`formatOracleBinds` wired into `persistQueryRecord` and `completeQuery`), so the API (`GET /api/v1/queries/:uid`) and the UI Parameters card report them. Not yet handled: binds over ~253 bytes (extended length encoding) and full type-aware decoding from the bind-definition records.
- **Temporal types**: DATE, TIMESTAMP, and TIMESTAMP WITH TIME ZONE decode in captured results, verified end-to-end against `testdata/go_ora_temporal.pcapng` (`TestDumpReplay_Temporal`). The tz form renders the local wall clock plus its numeric offset, honouring byte 11's `0x40` "time in zone" flag (prefix stored as local vs UTC). Named-region time zones fall back to the stored wall clock without an offset suffix.
- **Large result sets**: The QueryResult (func `0x10`) row area and continuation packets (func `0x06`) share one decoder (`parseRowStream`) that walks the full compressed row stream — length-prefixed values plus the `0x15 [flag] [count] [bitmask] 0x07` column-compression descriptors between rows. A 400-row single-packet result is captured end-to-end against a live-Oracle ground-truth fixture (`testdata/go_ora_largeresult.pcapng`, `TestDumpReplay_LargeResultRows`). Multi-TNS-packet (small-SDU/JDBC) result sets reuse the same decoder via the continuation path; their per-row correctness is not yet ground-truth-verified.

## Finding a session in V$SESSION

Every proxied session's `PROGRAM` is dbbat-branded and carries the
connection's own uid, not just the dbbat user's:

```sql
SELECT sid, serial#, program
FROM v$session
WHERE program LIKE 'dbbat/%';
```

`program` reads `dbbat/0.28.1 @florent c=3f9a1c7b2e4d for python` — the `c=`
tag is the last 12 hex characters of the connection uid (on Oracle's tight
48-byte cap, the tag is what survives; a long username can still crowd out
the client's own program name entirely). Paste it (or the whole `c=...`
token) into the connections page's search box, or call
`GET /api/v1/connections?uid_suffix=3f9a1c7b2e4d` directly, to land on the
exact dbbat connection: its queries, its grant, and the Terminate button —
rather than guessing from the username alone, which is ambiguous the moment a
user has more than one session open.

## Statement tagging: the per-user tag, and the TTC writer under it

`V$SESSION.PROGRAM` above is where Oracle attribution used to stop. The other
three protocols also tag the **statement** — `DBB_QUERY_TAGGING` prepends a
[sqlcommenter](https://google.github.io/sqlcommenter/)-style comment, so
`pg_stat_statements` and the slow logs name a dbbat user rather than the shared
role. Oracle was left out with a one-line reason: `V$SQL` keys on statement
text, so a tag carrying `conn='<12hex>'` gives every dbbat *session* its own
SQL_ID and its own shared-pool cursor.

That reason was never measured, so it was measured. The open question was the
*coarser* tag — one constant per dbbat user, `conn=` omitted — whose cardinality
is the number of users rather than the number of sessions.

**Setup.** `gvenzl/oracle-free:23-slim`, reporting Oracle 23.26.3.0.0, service
`FREEPDB1`, `cursor_sharing=EXACT`, `session_cached_cursors=50`,
`open_cursors=300`. One statement — a two-table join with a `GROUP BY` and two
binds, not `SELECT 1` — executed **600 times per arm** over one session, with
`ALTER SYSTEM FLUSH SHARED_POOL` between arms. The only thing that varies is how
many distinct *texts* those 600 executions spread over, which is exactly what
the tag changes.

| arm | distinct texts | SQL_IDs | child cursors | `LOADS` | `PARSE_CALLS` | `SHARABLE_MEM` | SQL AREA `GETMISSES` | `RELOADS` |
|---|---|---|---|---|---|---|---|---|
| untagged | 1 | 1 | 1 | 1 | 600 | 48 KB | 10 | 13 |
| per-user (k=20) | 20 | 20 | 20 | 20 | 600 | 962 KB | 44 | 7 |
| per-user, 2nd pass, no flush | 20 | 20 | 20 | **20** | 1200 | **962 KB** | **0** | **0** |
| per-connection (200 sessions) | 200 | 200 | 200 | 200 | 600 | 9 624 KB | 404 | 7 |

- **The per-user cost is one-time and bounded by k.** `LOADS` equals the number
  of distinct texts in every arm: one hard parse per identity, every execution
  after it a soft parse against that identity's own cursor. The second pass
  proves the plateau — 600 further executions on an un-flushed pool added zero
  loads, zero library-cache gets, zero getmisses, zero reloads and not one byte
  of `SHARABLE_MEM`.
- **~48 KB of shared pool per identity per hot statement.** Under a megabyte for
  a 20-user fleet. No arm produced any `invalidations`, and `RELOADS` did not
  rise with the identity count.
- **The per-connection tag is the one the folklore was right about**, and now
  there is a number for it: 200 cursors and 9.6 MB for the same 600 executions,
  and unlike k it has no ceiling — it grows with every session opened.

So the tag is affordable, and `DBB_QUERY_TAGGING_ORACLE=user` turns it on. It is
**separate** from `DBB_QUERY_TAGGING`: the trade-off above is Oracle's alone, and
an operator who accepted it on PostgreSQL did not accept it here. `off` is the
default and the only other value; anything else fails the process at startup.

The variable is the **deployment default**, not the switch. The `tagging.oracle`
global parameter wins over it when set, and that parameter is edited from the
Settings page or through `PUT /api/v1/instance/tagging`, with no restart — which
is the point, because the cursor cost above is exactly the kind of thing an
operator wants to stop paying within seconds of seeing it. The same two values
apply, and anything else is a `400` on write rather than a startup failure: a
settings write that crashed every replica on its next restart would be a worse
failure than the one it is modeled on. A value that reaches the store anyway
resolves to `off` with a WARN. The mode is read **once per session, at
authentication**, so a live session keeps the decision it authenticated under —
the same all-or-nothing rule the locator already imposes, for the same
two-SQL_IDs reason.

### What had to exist first: a TTC statement writer

Every other protocol re-encodes each message on its way upstream, which is why
their injection point is one function (`upstreamText` in
`internal/proxy/mysql/intercept.go`). Oracle's proxy **decodes the statement only
to gate and record it** and relays the client's own TNS packets byte for byte —
an invariant `reassembly.go` states outright: *"the reassembled buffer is for
reading only, and dbbat never synthesizes wire bytes toward the upstream."*
`internal/proxy/oracle/ttc_statement_rewrite.go` is the first thing in the data
phase that breaks it, and the injection point is `clientToUpstream`, between the
`blocked` check and the packet-write loop — after the controls, the `queries`
row, the audit chain, the capture and any approval hold have all run on the
client's own text.

**The design is one idea: locate exactly, or refuse.** The decoders next door
(`decodeExecStatementText`, `locateExecSQLText`) *search* for a text run of
roughly the declared length: they accept `sqlLen` or `sqlLen-1`, tolerate a
one-byte shift past a printable CLR prefix, and validate with "looks like SQL".
That is right for a gate, which fails open to a scan when it is unsure. It is not
a basis for overwriting a length prefix — the documented failure mode for getting
a TTC length field wrong, already met on the AUTH leg, is `ORA-03146 invalid
buffer length for TTC field`: a dead session, in exchange for a comment. So
`locateStatementRewrite` names the SQL-length field's offset, its encoded width
and its encoding; the span holding the statement value with whatever framing
wraps it; and the statement bytes themselves — **and answers only when
re-encoding what it read reproduces the client's own bytes exactly**. That
round-trip is the certainty, and it runs on every frame rather than only on the
first.

The surface, all of it:

| shape | clients | length field | statement framing |
|---|---|---|---|
| thin exec `03 5e` (also stapled behind `11 69`) | go-ora, python-oracledb thin | TTC compressed int, **width grows with the value** | CLR short form: the length repeated as one byte in front of the text |
| same op | ojdbc thin, DBeaver | same | **bare run** — the header field is its only length |
| OCI wide exec, **4-byte dialect** | sqlplus, SQL\*Developer, Instant Client | `sqlLen * 3` as a little-endian ub4 at offset 21, behind the `fe x8` sentinel, fixed width | CLR short form, sometimes including a trailing NUL in the declared length |
| OCI wide exec, **64-bit dialect** | the sqlplus bundled in `gvenzl/oracle-free:23-slim` — the client CI runs | the **plain byte count** as a little-endian ub8 at offset 33, behind the same `fe x8` sentinel, fixed width | same |
| `OALL8` (pre-v315) | legacy | `decodeVarLen`: 1 byte / `0xFE`+2BE / `0xFF`+4BE, width grows | none; the bind count sits immediately behind the text |

The two OCI rows are one field list at two widths (see "Two OCI encodings, not
one"), and they are separate rows because widening the first one would have been
wrong twice over: the 64-bit header spends **eight** bytes on the sequence pad
where the 4-byte one spends one — so options land at 17, the cursor id at 21, the
sentinel at 25 and the length at 33 — and its length is the statement's byte
count **rather than three times it**. Reading it with the `sqlLen * 3` convention
would have declared three times the statement and re-encoded it consistently, so
the round-trip identity would have passed while the server read a third of it.
Which reading applies is decided by the session's learned dialect
(`clientWide64Encoding`, off the client's own AUTH Phase 1), never by trying one
layout after another: exclusively, the way `execNoStatementCursorAt` selects,
because the exec headers are each other's near-misses.

**This is the dialect the tag did not reach until 2026-09-22.** `stmtLenKind`
named three encodings, none of them this one, so `execSQLLengthWideField` refused
the header, `locateStatementRewrite` could not certify the frame, and — exactly
as designed — every session on that client ran untagged start to finish. The
behaviour was correct by the rule below; what was missing was the reading. It is
`stmtLenWide64UB8` / `execSQLLengthWide64Field` now, measured against
`testdata/oci64_parse_execs.hex` (`TestSurveyStatementRewriteWide64OCI`: all three
recorded parses locate, rewrite to themselves byte for byte, and read back as the
tagged statement) and live against a real 23ai by
`TestIntegration_StatementTagFromOCIClient` and
`TestIntegration_StatementTagFromOCIPLSQLCall` with
`ORACLE_TEST_OCI_CLIENT=container` — both of which asserted `tagged=1` and were
red on that client for this one reason.

**OALL8 is written but not wired** (`oall8RewriteEnabled = false`). No recording
in `testdata/` carries one and no client the e2e suite drives sends one, so
disabling it costs nothing — and what it removes is the least-defended of the
three paths: it does not go through `locateStatementValue`, so it gets none of
that function's guards, and with no CLR framing its round-trip check compares
the run against itself and only the length half does any work. The encoder stays
unit-tested as the specification of what to re-enable once a real OALL8 capture
exists; see `specs/todos/2026-09-16-11-oracle-tag-oall8-rewrite.md`.

Two of the four length encodings change *width* with their value, so growing a
statement can shift every byte behind the field — which is why the rewriter
rebuilds the message rather than patching it. The CLR format change at 252 bytes
is the one a tag provokes directly: a ~50-byte tag is exactly what pushes a
statement across it, so a value that no longer fits the short form is written in
the `0xFE`-chunked long form, in the variant the session negotiated
(`clientBigClrChunks`); a value the client *already* chunked is re-chunked at the
client's own observed chunk size and chunk-length encoding, which the round-trip
check pins. Below the TTC layer, a rewritten packet carries no stale `pkt.Raw`
(`writeTNSPacket` prefers it), is re-framed in whichever header form the client
used — `encodeTNSPacket` can only write the legacy 2-byte length — and is re-cut
to the session data unit read off the Accept packet (`acceptNegotiatedSDU`;
measured at 2048 for the sqlplus captures, 8192 for the thin clients, 65536 for
several go-ora ones). Rewriting *after* `collectStatementMessage` is what keeps
the shortfall accounting (`execFragmentShortfall`, `oall8FragmentShortfall`)
reading the client's own declared length, untouched.

### The decision is per session, and it is taken once

Half of this would be worse than none: a statement tagged on some executions and
not others gets *both* a tagged and an untagged SQL_ID, doubling exactly the
cursor count the measurement was about. So the first statement-carrying frame of
a session decides for the whole session. A client shape the locator cannot
certify runs untagged start to finish and logs why once, rather than tagging the
frames that happen to parse.

A certified session that later meets a frame it cannot relocate forwards *that
frame* untagged and keeps tagging the rest; it is deliberately **not** demoted,
because demoting it would untag statements that were tagged a moment earlier —
the very split the gate exists to prevent. What makes the frame-level skip safe
is that the locator is a pure function of the frame, so the same statement always
gets the same verdict.

The gate has one second-order effect worth naming, since it is a small instance
of the thing being bounded: two sessions from the *same* client whose **first**
statements differ in certifiability end up on opposite sides of the decision, so
a statement they both run can acquire a tagged SQL_ID from one and an untagged
one from the other. It is bounded at one extra cursor rather than one per
session, and it is not a correctness problem — but it is why the decision is
taken on the first statement rather than renegotiated later.

### What is measured, and against what

`ttc_statement_rewrite_survey_test.go` runs the locator over every recording in
`testdata/`, the way `sql_extraction_survey_test.go` runs the gate's decoder:
**186 of 186 statement-carrying frames located**, each of them rewriting to
itself byte for byte and reading back as the tagged statement, across all five
recorded client shapes (go-ora and python-oracledb thin as
`compressed`/`clr-short`, ojdbc thin and DBeaver as `compressed`/`bare`, sqlplus
as `wide-ub4`/`clr-short`).

The sixth shape, `wide64-ub8`/`clr-short`, is not in that count and cannot be:
no recording in `testdata/*.pcapng` is a 64-bit OCI session, because a bare relay
never decodes that client's frames and so never records usable ones (see
`ociFixtureProvenance`). It gets the same two properties against the hex fixture
recorded through dbbat instead — `TestSurveyStatementRewriteWide64OCI` over
`testdata/oci64_parse_execs.hex`, identity and round trip on all three parses,
plus the length field read out of the frame's own bytes so that the plain-byte-
count convention is pinned by something other than dbbat agreeing with itself.
Two guards sit beside it, because a dialect selected by a flag has two ways to
be wrong rather than one: `TestWide64StatementRewriteIsSelectedByTheSessionNotByTheBytes`
requires that a 64-bit parse is refused under the other dialects' readings **and**
that all 186 corpus frames are refused under the 64-bit one, so a mis-flagged
session fails closed instead of overwriting eight bytes of somebody else's
header; and `TestWide64DrivesCarryNoStatementToTag` requires that this dialect's
`PRINT rc` drives are not offered to the locator at all — reading one as a frame
the locator cannot certify is what would leave a whole sqlplus session untagged
over a frame that never carried a statement.

**A shape that was thought to be outside that count, and is not.** While the
REF-cursor fixtures were being recorded (2026-09-19) an sqlplus session running
`VARIABLE rc REFCURSOR` / `BEGIN dbbat_cap_refcur(:rc); END;` looked as though
it carried two frames the locator refused, which would have meant a whole client
family — a thick client doing PL/SQL with binds, which is most of what a DBA
does from sqlplus — running untagged. Re-recorded against 23ai Free and
measured, it does not: the PL/SQL call locates as `wide-ub4`/`clr-short` like
every other sqlplus statement, bind and close-cursors staple included. The two
refusals were the `PRINT rc` drives, which declare **no statement at all** —
`execWideNoStatementCursor` reads them as the cursor re-executions they are, so
`frameCarriesStatement` no longer offers them to the locator and there is
nothing there to refuse. That session is now `testdata/sqlplus_refcursor.pcapng`
and is inside the 186, which is also what put the OCI wide dialect into the
whole-corpus sweeps at all: until it landed they enumerated `testdata/*.pcapng`
and no recording there carried a SQL-less OCI execute.

`statement_tagging_integration_test.go` then puts it on a real 23ai: the tag read
back out of `V$SQL`, 25 executions of one statement landing on one SQL_ID,
statements padded across the 252-byte CLR boundary, a 20 KB statement re-cut into
several packets, and the same probe driven through **sqlplus (OCI)**,
**python-oracledb thin**, **ojdbc thin** and **SQLcl** as well as go-ora.

The last two are the `compressed`/**`bare`** shape, and they were the shape the
feature shipped without a live run for — which mattered more here than the
corpus count suggests, because `bare` is the one where the TTC header's length
field is the statement's *only* declared length, so a second copy hiding
elsewhere in an ojdbc frame would have been caught by nothing dbbat runs.
Measured 2026-09-19 against `gvenzl/oracle-free:23-slim`: **tagged, parsed and
executed**, the tag read back out of `V$SQL`, with ojdbc11 23.7.0.25.01 (the
driver SQLcl 26.1.0 bundles) and SQLcl 26.1.0 itself.
`TestIntegration_StatementTagFromJDBCThin` also carries the cardinality half of
the cost argument for this client class specifically: **25 executions of one
prepared statement, one SQL_ID**. go-ora resends the statement text on every
execution, so its version of that measurement says nothing about a client that
prepares once and re-executes — a tag that varied per execution, or a rewrite
applied inconsistently across a session, shows up only here.

There is no packaged Oracle JDBC driver to look up, so the jar is named by
`ORACLE_TEST_OJDBC_JAR` (or found on `CLASSPATH`), and SQLcl by
`ORACLE_TEST_SQLCL` (or a `sql` on `PATH` that identifies itself as SQLcl).
The nightly Oracle legs of `.github/workflows/integration.yml` fetch a
version-pinned, digest-verified `ojdbc11` from Maven Central and export the
variable, so every JDBC test in this package runs there rather than skipping —
and with the variable set a missing JDK is a failure rather than a quieter suite
(`requireTestJava`), the same rule `ORACLE_TEST_REQUIRE_OCI_CLIENT` applies to
sqlplus. SQLcl is a download rather than an artifact CI can fetch cleanly, so
it stays a developer-machine client — a decision, recorded below.

**One failure only a real server could find.** The first run of that suite hit
`ORA-03120: two-task conversion routine: integer overflow` on any statement past
252 bytes. The cause was not the encoding but the *reading*: a client whose chunk
size exceeds the statement writes it as **one** chunk, so its text sits
contiguously in the payload and the contiguous scan found it — as a bare run,
with the chunk's own length prefix left outside the span being rewritten. The tag
went in, the chunk header kept declaring the old length, and the message
desynchronized. Note what did *not* catch it: the round-trip identity check
passes on such a frame, because re-encoding the same value reproduces it either
way. The fix is structural — read the CLR long form before the contiguous scan,
and refuse outright when another copy of the declared length sits immediately in
front of the value — and it is pinned by
`TestRewriteSingleChunkLongFormIsNotReadAsABareRun`.

The bytes of the tag itself are `shared.NewUserQueryTagger`'s and are pinned by
`internal/proxy/shared`: `/*dbbat='0.28.1',user='florent',grant='diag'*/ `, no
`conn=`, ASCII only — dbbat does not know the session charset, so byte length has
to equal character length. It is **58 bytes** for the integration fixture
(`user='cursorprobe'` and a generated grant slug), which is the figure the
boundary probe below places itself from rather than assuming.

#### Why SQLcl is a developer-machine client

`TestIntegration_StatementTagFromSQLcl` skips on every CI runner, and that is a
decision rather than the residue of what was easy to fetch. The same shape — a
test that is green by proving nothing everywhere except a developer's laptop —
is what `ORACLE_TEST_REQUIRE_OCI_CLIENT` exists to have closed for sqlplus, so
leaving it open here needs a reason on the record.

The two routes that would need no click-through are both gone (checked
2026-09-19): `oracle-actions/run-sql` is not a repository in the
`oracle-actions` organization, and `@oracle/sqlcl` is not published on npm —
the scope is empty, and the `sqlcl` hits in the registry are third-party
wrappers that download the same zip from Oracle. What *is* fetchable is the zip
itself: `download.oracle.com/otn_software/java/sqldeveloper/sqlcl-<v>.zip`
serves 200 with no cookie and no license gate, so wiring it up is possible.
This is a judgement about cost, not about feasibility.

It is not worth it, for three reasons that compound:

- **The shape is already covered, live, on every leg.** SQLcl *is* ojdbc thin
  underneath. The `compressed`/`bare` shape is proved against a real 23ai by
  `TestIntegration_StatementTagFromJDBCThin`, which CI runs with a
  version-pinned, digest-verified jar, and against recorded bytes by
  `sqlcl_regression_test.go` — a corpus captured from SQLcl. What CI would gain
  is the *version* of the bundled driver, not a shape.
- **The pin is not maintainable at that gain.** `sqlcl-latest.zip` is 116 MB
  and moves under you, so it cannot carry the digest this repo requires of an
  artifact CI then executes (the ojdbc jar's rule, and the exact-version rule in
  `.github/workflows/CLAUDE.md`). A versioned URL can, but the build-number
  suffix is not derivable from the version — of four plausible version strings
  tried by hand, two resolved and two 404'd — so every bump is a hunt on
  Oracle's download page for a second Oracle artifact nobody upgrades
  deliberately. Against 92 MB fetched or cache-restored on three nightly legs.
- **The failure it would catch is already bounded.** A bundled driver that
  emits a frame shape the locator has never seen does not corrupt anything: the
  gate refuses to tag a shape it cannot certify byte for byte, and that session
  runs untagged start to finish with a log line saying so. The cost of not
  noticing early is a session that loses its tag, not one that breaks.

So SQLcl stays the local escape hatch it is, named by `ORACLE_TEST_SQLCL` (or a
`sql` on `PATH` that identifies itself as SQLcl) — and setting that variable is
itself the request for the coverage, so from then on nothing is allowed to
skip: a path that is not there, a launcher that will not start, and one that
starts without saying `SQLcl` are all failures, on `requireTestJava`'s rule.
There is no `ORACLE_TEST_REQUIRE_SQLCL` to go with them, because that shape
exists for a client CI asks for without naming a path, and no CI leg asks for
this one.

The thing that actually gates the `bare` shape in CI is the ojdbc11 pin in
`.github/workflows/integration.yml` — `23.26.3.0.0`, chosen to match the client
bundled in `gvenzl/oracle-free:23-slim` rather than the `23.7.0.25.01` SQLcl
26.1.0 ships. Those already differ, which is the version coverage being given
up, stated as a number. Moving that pin is the whole maintenance this decision
leaves behind: it is where a newer driver generation gets exercised, and the
lever to reach for the day SQLcl's bundled one drifts far enough to matter.

### How long a statement Oracle will actually parse

The tag makes a statement ~50 bytes longer, and the rewriter accounts for every
consequence of that except one it does not own: the server's own limit on
statement length. If there were a band just under it, an operator turning
`DBB_QUERY_TAGGING_ORACLE=user` on would stop a statement that ran yesterday —
and the error would come from Oracle, about a statement whose `queries` row
holds the client's own untagged text, which is the hardest kind of failure to
attribute.

**There is no such band, and this is the measurement.**
`TestIntegration_OracleStatementLengthCeiling` sends statements of an exact byte
length (`SELECT 1 AS <marker> /* <pad> */ FROM dual`) through a proxy with
tagging **off**, so what is exercised is Oracle and not dbbat, doubling the
length from 32 KB and bisecting on the first refusal.

| image | walked to | refusals |
|---|---|---|
| `gvenzl/oracle-free:23-slim` (23.26.3.0.0, `FREEPDB1`) | **128 MB** (`CEILING_WALK_CAP=134217728`, 13 probes, ~49 s) | **none** |
| `gvenzl/oracle-xe:18.4.0-slim` | not measured | — |

- **23ai parsed and executed a 128 MB statement.** Every probe returned its row;
  the walk never found a length to bisect against. Whatever Oracle's real
  ceiling is, it is at least four orders of magnitude above the "64K" this
  package's own `execMaxSQLLen` comment used to quote as fact. That comment is
  now the measurement instead.
- **18c XE has no number here**, and it is not for want of trying: the image is
  published for linux/amd64 only, and started under emulation on an Apple
  Silicon host it brings the listener up and then dies with `ORA-00442: Oracle
  Database Express Edition (XE) single instance violation error` /
  `ORA-27300 … failure occurred at: sxecheck4` (re-confirmed 2026-09-16 — it is
  the same failure that made `defaultOracleImage` the 23ai one).
  The test is image-agnostic, so the **nightly `18c XE (pinned)` leg of
  `.github/workflows/integration.yml`** (ubuntu-24.04, amd64) is what will
  actually produce that number — and, if 18c turns out to have a ceiling below
  1 MB where 23ai has none, is what will say so by failing. That leg has not run
  since this test landed, so treat 18c as unverified rather than as agreeing.
- The committed cap is `2 * execMaxSQLLen`, which is the assertion rather than a
  budget: everything dbbat is willing to tag sits at or below `execMaxSQLLen`, so
  a walk that clears twice it without a refusal has shown that no statement dbbat
  tags can be one Oracle declines for its length. `CEILING_WALK_CAP` raises it.

**So the ceiling that binds is dbbat's own** (`maxTaggableStatementBytes`, which
*is* `execMaxSQLLen`), and the rule reads: a statement is tagged only while the
tagged text stays inside the length this package's own decoders will believe.
That is not a formality. Measured on the same fixture before the rule existed, a
statement of exactly `execMaxSQLLen` bytes **was** tagged, putting a TTC length
field declaring 1 048 634 bytes on the upstream wire — a length dbbat itself
calls implausible and would refuse to read back. Oracle did not mind. The
invariant "dbbat never writes a statement dbbat would not read" is worth more
than the tag on a 1 MB statement, and the band it costs is the last 58 bytes
under 1 MB.

The refusal is **per frame, logged once per session** — deliberately, and for
the same reason the locator's own frame-level skip is not a session demotion:
demoting the session would untag every ordinary statement that followed,
splitting each across a tagged and an untagged SQL_ID, which is the cursor
doubling the whole per-user design was measured to avoid. A statement within a
tag's width of 1 MB is a rare outlier and the session issuing one is usually
issuing a hundred normal statements too. It stays per-statement deterministic —
the verdict is a pure function of the statement's length and the session's tag —
and it is never silent: the WARN names `statement_bytes`, `tag_bytes` and
`max_bytes`, under its own message rather than the locator's, so an operator
hunting a statement missing from `V$SQL` can tell "too long to grow" from "a
client shape dbbat cannot model". Pinned by
`TestRewriteRefusesToGrowAStatementPastWhatDbbatReads` and
`TestStatementTaggingLogsTheLengthRefusalOnce` in unit tests, and to the byte on
a live server by `TestIntegration_StatementTagStopsAtDbbatsOwnBound`: at
`maxTaggableStatementBytes - 58` the statement is tagged, at one byte more it is
not, and both run and are recorded verbatim either way.

## Testing

**Per-client verdicts live in exactly one place: "Client compatibility on Oracle
23ai" below.** That is the table that is kept current, that names the test
behind each verdict, and that carries the DBeaver / ojdbc notes. There used to
be a second table here; it was a snapshot from before the 23ai auth work landed
and it disagreed with the real one on every client that mattered (sqlplus /
OCI, python-oracledb thin and SQLcl were all listed as failing at AUTH, and all
three now work), so it is gone rather than duplicated.

The short version: all four supported client families — go-ora,
python-oracledb thin, SQLcl/ojdbc and sqlplus / OCI instant client —
authenticate, query and capture end-to-end against Oracle 23ai through the
proxy. A fifth shape, the **pre-v315** one (ojdbc6 11.2.0.4, TNS 310),
authenticates and queries as of 2026-09-19 — capture on it is not claimed; see
"Pre-v315 clients". Against Oracle 19c the historical behaviour still applies.

**19c is not covered end to end, and cannot be:** there is no licence-free 19c
image to start a container from. What *is* covered on 19c, off the recorded 19c
sessions in `testdata/`, is the mid-session refusal frame and the negotiation it
is shaped from — see "Refusals on Oracle 19c: what is covered, and what is still
outstanding" above, which also records the one production symptom still awaiting
re-measurement.

For debugging, enable `DBB_LOG_LEVEL=debug` to see TTC function codes and SQL extraction details.

### Debugging toolbox (live clients)

Lessons that each cost hours. The replay fixtures do not cover the live handshake: on
2026-07-11 every live Oracle client failed while all unit and replay tests passed, so an auth or
negotiation change needs a live client run.

- **O5LOGON reference implementation**: go-ora's `auth_object.go` (today
  `~/go/pkg/mod/github.com/sijms/go-ora/v3@v3.0.1/auth_object.go`) has the complete verifier 6949
  and 18453 (PBKDF2, `customHash`) flows. The legacy `go-ora@v1.3.2` module only knows 6949; don't
  derive the algorithm from captures or from v1.
- **SQLcl's data flag is `0x0800`** (`END_OF_REQUEST`), and the TTC function code follows the
  2-byte flag exactly as with python-oracledb. There is no `0x0008` "JDBC framing extension": don't
  add code to strip one. An `ORA-03120` right after login has been a TTC capability mismatch with
  the upstream, never framing.
- **JDBC stack traces**: SQLcl's `bin/sql` wrapper hardcodes its JVM options and ignores
  `JAVA_TOOL_OPTIONS` / `JAVA_OPTIONS`, so trace flags never activate. Run a single-file Java
  program instead (`DriverManager.getConnection(...)`, `e.printStackTrace()`) with the
  `ojdbc11.jar` bundled in SQLcl (`/opt/homebrew/Caskroom/sqlcl/<ver>/sqlcl/lib/`):
  `java -cp $JDBC JdbcTest.java`. The stack (`T4CTTIfun.receive` ← `T4CTTIoauthenticate.doOAUTH`…)
  says which AUTH phase fails. For more, `jar xf` a class and `javap -c -p` it.
- **Local loop with `DBB_RUN_MODE=test`**: test mode provisions stable keys `dbb_admin_key`,
  `dbb_connector_key`, `dbb_viewer_key`, but wipes everything at each restart, so the Oracle server
  entry (its name or Oracle service name must match the client's, e.g. `FREEPDB1`) and its grant
  must be recreated after every restart. Run that dbbat on its own ports (e.g.
  `DBB_LISTEN_ORA=:1522 DBB_LISTEN_API=:14200 DBB_LISTEN_PG=:15434`) and never kill the `make dev`
  instance.
- **python-oracledb hangs instead of raising** on a bad handshake: use `retry_count=0` and wrap the
  run in a timeout (`perl -e 'alarm 20; exec @ARGV' python3 …`).
- **sqlplus on the Mac**: `brew install instantclienttap/instantclient/instantclient-arm64-sqlplus`
  (`brew trust` the tap first). Over loopback the OCI break probe's TCP urgent byte does reach
  dbbat; point `TNS_ADMIN` at a directory whose `sqlnet.ora` sets `DISABLE_OOB` to switch the probe
  off or on. Docker Desktop's VM network likely strips urgent data, so an in-container sqlplus is
  not a faithful repro.
- **Testing a build on a real cluster**: deploy a test image by digest or a unique tag. With
  `imagePullPolicy: IfNotPresent`, re-pushing the same tag is never pulled.

### Integration tests

`internal/proxy/oracle/*_integration_test.go` and `integration_test.go` are behind the
`integration` build tag and start a real Oracle in Docker via testcontainers, so `make test`
never runs them. CI does run `go vet -tags integration ./...` so the tagged build cannot rot
silently — but that only compiles them.

```bash
# default image: gvenzl/oracle-free:23-slim (Oracle 23ai Free; amd64 + arm64)
make test-e2e-oracle

# with the legacy client's driver, so TestIntegration_OJDBC6ThroughTheProxy runs
# rather than skips (CI fetches this jar itself)
curl -O https://repo1.maven.org/maven2/com/oracle/database/jdbc/ojdbc6/11.2.0.4/ojdbc6-11.2.0.4.jar
OJDBC6_JAR=$PWD/ojdbc6-11.2.0.4.jar make test-e2e-oracle

# pin the older 18c XE image — amd64 only, does not boot on Apple Silicon
ORACLE_TEST_IMAGE=gvenzl/oracle-xe:18.4.0-slim go test -tags integration -timeout 40m ./internal/proxy/oracle/
```

The default is the 23ai Free image on **every host and in every environment**:
it has an arm64 build, and 23ai is the version the proxy work is validated
against (see the client-compatibility table below). The previous default,
`gvenzl/oracle-xe:18.4.0-slim`, is published for `linux/amd64` only and dies
during instance startup under emulation on Apple Silicon (ORA-27300 /
ORA-00442, surfacing as ORA-00442 / exit 186), which made the whole suite
useless on an M-series Mac.

18c XE coverage is **not** dropped, it is pinned: `.github/workflows/integration.yml`
runs the Oracle suite twice on `ubuntu-24.04` — once on the suite default, and
once with `ORACLE_TEST_IMAGE=gvenzl/oracle-xe:18.4.0-slim`.

| Variable | Purpose |
|----------|---------|
| `ORACLE_TEST_IMAGE` | Container image to start (default `gvenzl/oracle-free:23-slim`) |
| `ORACLE_TEST_SERVICE` | PDB service name; inferred from the image otherwise (`XEPDB1` for XE, `FREEPDB1` for Free, `ORCLPDB1` for enterprise) |
| `ORACLE_TEST_OJDBC_JAR` | Oracle JDBC driver jar for the JDBC-thin refusal case; without it (and without an `ojdbc*.jar` on `CLASSPATH`) that one test skips |
| `ORACLE_TEST_SQLCL` | A SQLcl launcher for the SQLcl tagging probe. Set on no CI leg by design (see "Why SQLcl is a developer-machine client"); setting it is the request for the coverage, so from then on a launcher that is absent, will not start, or does not say `SQLcl` is a failure rather than a skip. Unset, a `sql` on `PATH` that identifies itself as SQLcl is still used, and a machine with none skips |
| `ORACLE_TEST_REQUIRE_OCI_CLIENT` | `1` turns "no OCI client available" from a skip into a failure. Set on every Oracle leg in CI — see below |
| `ORACLE_TEST_OCI_CLIENT` | Pins where sqlplus comes from: `path` (an install on `PATH`) or `container` (the one bundled in the Oracle image). Unset = auto, `PATH` first. The capture harness honours the same variable and the same values |
| `ORACLE_CAPTURE_OCI_FIXTURES` | `1` lets `TestCapture_OCIFixturesThroughDBBat` **rewrite** the OCI hex fixtures under `testdata/` from a live proxy session. Off otherwise: it is capture tooling wearing the integration tag, and those files are what every other test in the package is pinned against — see below |
| `ORACLE_TEST_DUMP_DIR` | Records every session the integration fixtures proxy, with dbbat's own capture (both directions, synthesized refusals included, pcapng as `loadTestDump` reads it), one subdirectory per test. The integration workflow's `capture_dumps` dispatch input sets it, together with `ORACLE_CAPTURE_OCI_FIXTURES=1` and `CAPTURE_KEEP_DUMP_DIR`, and uploads the result per leg as the `oracle-captures-<leg>` artifact. That is the way to get bytes from the amd64-only 18c XE leg: `gh workflow run "Integration tests" --ref <branch> -f capture_dumps=true`. Fixtures recorded there are committed as `oci64_18c_*.hex`, never over the 23ai ones. The recorders rewrite `testdata/` in the CI checkout, so the package's unit tests in that same run read the re-recorded fixtures and some fail: a capture run is for the artifact, not a verdict |

#### Where the OCI client comes from

The sqlplus-driven tests — `TestIntegration_SqlplusLoginThroughSyntheticAuth`
and `TestIntegration_BlockedStatementRefusesSQLPlus` — are the only end-to-end
proof that an OCI client can authenticate through dbbat at all, and the only
automated cover for the unlearned fallback in `nextOERFrame`. They used to open
with `exec.LookPath("sqlplus")` and skip when it was absent, which was every CI
runner: green by proving nothing.

They now take a client from one of two places, decided once per process in
`oci_client_integration_test.go` and *before any container starts* (the second
option is a container- and listener-creation-time decision the fixture cannot
revisit):

1. **sqlplus on `PATH`** — an Instant Client install. Preferred when present: it
   costs nothing, and it is the flavor `testdata/sqlplus_cursor_reexec.pcapng`
   was captured from.
2. **the sqlplus bundled in the Oracle container the suite already started**,
   run over `docker exec`. gvenzl's images all ship one — 23.26 in
   `oracle-free:23-slim`, 18.4 in `oracle-xe:18.4.0-slim` — so CI needs no
   Instant Client zip, no download and no cache.

Route (2) needs two things the ordinary fixture does not do, so they are opt-in
per test (`startOracleThroughProxyForOCI`) rather than global: the proxy binds
`0.0.0.0` instead of loopback, and the Oracle container is created with a
`host.docker.internal:host-gateway` entry so it can dial back. Every in-process
client still connects to `127.0.0.1`.

Route (2) is also a *different* OCI flavor from route (1), and that is a second
reason to prefer it in CI: the DB-bundled client sends plain key/value length
fields where the Instant Client sends 3x UTF-8 buffer sizes (delta 3 in the
table under "The fallback covers wide/OCI clients too"). Only the Instant
Client shape had live coverage before; the bundled one existed as a captured
cross-check.

Auto-selection means a machine with an Instant Client installed never exercises
route (2) — the only route CI has. `ORACLE_TEST_OCI_CLIENT=container` pins it,
which is how the container route is reproduced locally:

```bash
ORACLE_TEST_REQUIRE_OCI_CLIENT=1 ORACLE_TEST_OCI_CLIENT=container \
  go test -race -tags integration -timeout 40m -count=1 -v \
  -run 'TestIntegration_SqlplusLoginThroughSyntheticAuth|TestIntegration_BlockedStatementRefusesSQLPlus' \
  ./internal/proxy/oracle/
```

**Route (2) is also where the 64-bit dialect's byte-level fixtures come from.**
The standalone capture harness (`-tags capture`) puts a bare relay in front of
an Oracle container, which is the cheapest way to record what a client
marshals — but on this dialect it is not what dbbat *reads*, because the op
header's eight-byte sequence pad differs by one between a proxied session and a
direct one (see the note under "Learning a REF cursor's id"). So
`TestCapture_OCIFixturesThroughDBBat` records them from a live proxy session
instead, with the same relay placed in front of dbbat:

```bash
ORACLE_CAPTURE_OCI_FIXTURES=1 ORACLE_TEST_OCI_CLIENT=container \
  go test -tags integration -timeout 40m -count=1 -v \
  -run TestCapture_OCIFixturesThroughDBBat ./internal/proxy/oracle/
```

It is capture tooling wearing the integration tag, so it is off unless
`ORACLE_CAPTURE_OCI_FIXTURES=1` is set: it rewrites files under `testdata/` that
every other test in the package is pinned against. Which fixture set a run
writes is decided by the recorded frames (`recordedDialectIsWide64`), never by
which client was asked for — the gvenzl images bundle different client versions,
so the flavor is not the dialect.

Two probes run before the client is accepted, and each maps to a different
verdict — a missing or unroutable *client* is an environment fact, while a
client that runs and then fails to log in is a finding about the proxy and must
reach the assertions as a failure:

- `sqlplus -v` inside the container, and
- a TCP connect from the container back to the proxy's port.

One test is **not** yet run on route (2), and the reason is a measured defect
rather than a harness limit: under a restrictive grant the bundled 23.26 client's
first call in proxy mode is refused as an untracked cursor re-execution
(`cursor_id=27396` on a session that has executed nothing) and the session then
hangs. `TestIntegration_BlockedStatementRefusesSQLPlus` skips on that flavor
naming
`specs/todos/2026-08-12-12-bundled-oci-client-refused-and-hung-under-a-restrictive-grant.md`;
the login test holds an unrestricted grant, fires no gate, and runs on it. The
Instant Client on PATH passes both against the same upstream — which is what
makes this a statement about that client flavor and not about the gate.

When neither route yields a client the tests skip, **unless**
`ORACLE_TEST_REQUIRE_OCI_CLIENT=1`, which turns that into a failure.
`.github/workflows/integration.yml` sets it on all three Oracle legs, so the
OCI login is proved on both Oracle versions and in both AUTH modes (legs 1 and
2 exercise the wide AUTH *rewrite*, leg 3 the wide *synthetic* builders). A
red 18c leg on these two tests is therefore a real statement about that OCI
vintage against dbbat, not a harness gap.

#### The suite runs under `-race`, and why that matters here

`make test-e2e-oracle` passes `-race`, as does the CI job. It is not
belt-and-braces: this suite is the only thing that puts the proxy's *two*
session goroutines — the client reader and the upstream reader, plus the limit
watchdog and the approval gate — on the same session at once. The unit tests
carry the detector but drive a single goroutine, so every shared-state bug in
`session.go` / `intercept.go` was invisible to both halves of the test suite at
the same time: the tests that could see it had no detector, and the tests that
had the detector could not reach it.

It found three, all the same shape — the client goroutine and the upstream
goroutine writing one session's bookkeeping with nothing between them:
`session.oer` (the OER shape learned from the pre-auth relay, a
`min(existing, observed)` read-modify-write from both sides — found by review,
not by the suite), and then `tracker.pendingQuery`, written by
`handlePiggybackExec` / `completeQuery` on the client leg while
`upstreamToClient` read it once per forwarded packet to decide whether the
mid-stream limit check applied. `completeQuery` is also a read-modify-write of
`lastBytesSnapshot` and of the grant's in-session byte counter, which is what a
cumulative byte quota is enforced against.

The fix is `trackerMu` (and `oerMu` before it): per-concern locks, not a
session-wide one. The upstream leg takes `trackerMu` once for the whole of
`interceptUpstreamMessage`, which does no socket I/O; the client leg takes it in
explicit `book()` steps, with `holdIfNeeded` deliberately between two of them
rather than inside one — an approval hold has no timeout, and holding the lock
across one would park the response leg on a human.

The cost was measured rather than assumed, on this target, back to back:

| | wall | test time | user CPU |
|---|---|---|---|
| without `-race` | 6m38s | 392s | 8.7s |
| with `-race` | 6m16s | 371s | 14.6s |

The detector is the expected ~2x CPU tax, but on ~6 seconds of CPU in a suite
that spends six minutes booting Oracle containers — so it disappears into the
run-to-run noise, and `-timeout 40m` needed no change.

#### How a refusal ends the client's call

`TestIntegration_BlockedStatementsAreLogged` drives a real go-ora client through
the proxy under a `read_only` and then a `block_ddl` grant;
`TestIntegration_BlockedStatementRefusesPythonThin`,
`TestIntegration_BlockedStatementRefusesSQLPlus` and
`TestIntegration_BlockedStatementRefusesJDBCThin` do the same from
python-oracledb thin, sqlplus (OCI) and JDBC thin. The python and JDBC ones skip
when that client is not installed; the sqlplus one falls back to the client
bundled in the Oracle container (see "Where the OCI client comes from") and
skips only when even that is unusable — never in CI, where
`ORACLE_TEST_REQUIRE_OCI_CLIENT=1` makes it a failure. Each refusal is enforced
(nothing reaches upstream),
logged (a `queries` row carrying the refusal as `error`, an ordinary link in the
connection's HMAC chain), returned to the client as ORA-01031, and leaves the
connection usable for the next statement.

That last part was broken for a long time and no test noticed, because the only
assertion was on the `queries` row. `session.writeTTCError` emitted a TTC
Response (0x08) with fixed-width big-endian fields where a server ends a call
with an OER (0x04), and framed it with the legacy 2-byte TNS length on top — so
a v315 client read the length bytes as a multi-megabyte packet and blocked
forever. Measured against Oracle 23ai Free, go-ora's `ExecContext` never
returned. See "Ending a call: the OER encoder" above.

Note that `buildTNSConnect` in the test file announces TNS version 313 on purpose: from 315
onwards Oracle expects the extended Connect format (see "TNS Version >= 315" above), which
that simplified builder does not emit, and a 23ai listener drops the connection outright.

### Oracle 18c XE: what differs from 23ai

The nightly `18c XE (pinned)` leg runs the suite against
`gvenzl/oracle-xe:18.4.0-slim`, with the sqlplus 18.4 bundled in that image as
the OCI client. 18c negotiates TNS 315, the same envelope as 23ai, so the
differences are in the TTC layer, and they all come from one number: the
server's **TTC field version** (`ServerCompileTimeCaps[7]`). 23ai Free advertises
27, 19c 12, 18c lower still. dbbat keeps the server's own value on the OER shape
(`oerShape.serverFieldVersion`, recorded by `observeOERCapabilities`) and gates
three fallbacks on it. Each was measured against 23ai and is used only before
anything has been learned off an upstream OER:

- **The thin 18453 challenge summary** (`clientChallengeTrailer`) ends with the
  two "fields added in Oracle Database 20c" (a SQL type and a server checksum).
  Below field version 14 (`TNS_CCAP_FIELD_VERSION_20_1`) no server sends them,
  and JDBC thin parses the summary to the version it negotiated: the two surplus
  zeros stay in its read buffer and the first one is read as the next message
  code, so the login fails with `ORA-17401: Protocol violation [0]` thrown from
  `doOAUTH`. This is the same failure ojdbc6 had against the hand-built 6949
  summary. The width is measured, not derived: the 19c recording
  `dbeaver_init.pcapng` (JDBC thin) carries a Phase 1 summary two fields shorter
  than the 23ai capture (`TestClientChallengeTrailer_JDBCThinOnAPre20cServer`).
  So this also affects JDBC thin against 19c.
- **The AUTH-refusal tail** (`authRefusalOERShape`) guesses the same pair for a
  modern client, and drops it below 20c.
- **The OCI end-of-response marker**: the unlearned OCI refusal frame ended with
  the TTC end-of-response marker (0x1d), which 23ai negotiates with OCI. Nothing
  below field version 24 (`TNS_CCAP_FIELD_VERSION_23_4`) can negotiate it. An
  18c sqlplus reads the stray byte as an unknown message and drops the session,
  so a `read_only` refusal surfaced as `ORA-03113` then `ORA-03114` instead of
  `ORA-01031`.

An unknown version (no Set Protocol reply read) keeps the 23ai behaviour.

The 18c listener also answers a first Connect with **Resend**. The pre-auth
relay re-sends the same Connect, up to `maxConnectResends` times
(`exchangeConnect`), and `TestIntegration_TNSCapture` goes through the same
helper.

The 18.4 sqlplus is the **64-bit OCI dialect** (the one the 23.26 client in
oracle-free speaks), but negotiated against a server below field version 23.1,
and three things that version gates are missing from the wire:

- **No token block in the op header.** 23ai's 64-bit header carries 14 bytes
  between the sequence byte and the op's fields (`00 00`, a ub4, and the next
  call's sequence as a ub8); 18c's has none, so the fields start at byte 3.
  `wide64FieldsAt` resolves where they start, the exec, close-list and
  re-execution walks read each field at its distance from there, and the
  session learns the dialect from `isWide64AuthPhase1`, which checks the
  field list behind the header (a 4-byte client's ub4 key/value count puts
  its third sentinel four bytes earlier). Before that, an 18c session was
  taken for the 4-byte dialect: a statement longer than the SDU was recorded
  as its first fragment, REF cursor drives went undecoded, a refusal behind a
  close list could not be framed (`ORA-03113`), and statement tags were not
  applied.
- **Shorter column records.** A 64-bit column record ends after the two classic
  trailing integers (6 bytes, `wide64ColumnRecordTailLenPre23`) instead of the
  24-byte span that carries the 23ai domain fields and annotation count. Sized
  by the server's field version, in describes and in REF cursor descriptors.
- **No LOB prefix.** A LOB column's locator follows its ub4 length directly,
  without the LOB size and chunk size 23ai sends in front of it.

The fixtures are `testdata/oci64_18c_*.hex`, recorded on the 18c leg with
`capture_dumps`, and `oci64_18c_test.go` replays them.

One proxy-side hang surfaced on the same runs and was not 18c-specific: a
statement longer than `execMaxSQLLen` is not reassembled, so its tail reaches
the call-turn wait (`pipelining.go`) as packets of its own. Only a packet that
opens a call (`0x03`, `0x0e`, `0x11`) is held there now; the tail of the call in
flight goes upstream at once.

### Pre-auth relay (Oracle 23ai)

Because the relay dials the upstream on the client's TNS Connect, *before* the
client has authenticated, every unauthenticated client also holds an upstream
connection. Two bounds keep that from being a lever: the shared pre-auth window
(`shared.PreAuthTimeout`, 30 s from the accept to the AUTH OK dbbat writes —
past it the client read fails, the pump is stopped and the upstream socket
closed), and a cap of `maxConcurrentPreAuthRelays` (512) logins in flight per
listener, refused with ORA-12520 right after the Connect, before any dial.

The pre-auth negotiation is **not** strict request/response: a single client packet can
elicit several upstream packets, and 23ai injects Control/Marker (OOB break/reset) packets
mid-negotiation. The relay (`relayPreAuthNegotiation`) therefore runs a **concurrent
bidirectional pump** (upstream→client in a goroutine; client→upstream in the main loop)
until it sees AUTH Phase 1 — an earlier lockstep "one upstream read per client packet"
relay **deadlocked** the moment the counts diverged, hanging *every* client on 23ai.

Modern clients also **pipeline** the login into one FAST_AUTH packet (TNS message type
`0x22`): `[0x22][ver][convChars][0]` + Set Protocol + `[charset:2][csFlag:1][ncharset:2]
[ttcVer:1]` + Set Data Types + AUTH Phase 1, written back-to-back. `splitBundledAuthPhase1`
de-pipelines this — replaying Set Protocol / Set Data Types to the upstream as classic
standalone messages and carving out the embedded AUTH Phase 1 for terminated O5LOGON.
`stripAcceptModernAuthFlags` also clears `FAST_AUTH` (`0x10000000`) and
`HAS_END_OF_RESPONSE` (`0x02000000`) from the Accept's 4-byte connect-flags (offset 41,
v315+) so clients fall back to the classic flow dbbat terminates.

The Set Protocol response capability array is framed `[numCaps][caps…]`, where `numCaps`
varies by server version (`0x2a` on 19c, `0x36` on 23ai) and the array **opens with** the
byte run `06 01 01 01` — that run is `ServerCompileTimeCaps[0..3]`, not a prefix sitting in
front of the array. Reading it as a prefix and indexing from the byte after it shifts every
capability by four, which is invisible at index 0 and wrong everywhere else; both
`observeCustomHashFlag` and `observeBigClrChunksFlag` used to do exactly that. They now go
through `serverCapBitSet`, which locates the array with `serverCompileTimeCaps` (the same
preamble walk go-ora's `TCPNego.read` does) and indexes it as Oracle does:

| capability | index | 19c (`numCaps` 0x2a) | 23ai (`numCaps` 0x36) | verdict |
|---|---|---|---|---|
| `customHash` (PBKDF2 combined key) | `caps[4]&0x20` | `0x6f` | `0xef` | set on both |
| `UseBigClrChunks` | `caps[37]&0x20` | `0x7f` | `0x7f` | set on both |
| *(what the shifted anchor used to read for `UseBigClrChunks`)* | `caps[41]` | `0x0d` | `0x0d` | clear — the bug |

So dbbat used to conclude `UseBigClrChunks = false` on every session where go-ora, JDBC thin
and python-oracledb all conclude `true`. `customHash` was right by accident: offset 0 of the
shifted array *is* the real `caps[4]`. The flags are measured off the captures in
`internal/proxy/oracle/testdata/` and pinned by
`TestServerCapBitSet_RealSetProtocolReplies`.

The two columns are two *recorded servers*, not two guesses: the 42-entry array
is `go_ora.pcapng`, `dbeaver_init.pcapng`, `dbeaver.pcapng` and
`python_thin.pcapng` — the first two carry the 19c banner verbatim — and the
54-entry one is every other capture in the corpus (Oracle 23.26). Which capture
is which version is pinned by `TestOracle19cCaptures_AreReallyA19cUpstream`; the
19c ones are what "Refusals on Oracle 19c" above replays.

**Every AUTH site now follows the negotiated flag — there is no remaining hard-coded
dialect.** Once the capability was read correctly it had to reach each place that frames or
decodes a CLR value, which took four passes; the inventory, so a future addition can be
checked against it:

| site | function | side |
|---|---|---|
| Phase 2 fallback rewrite | `rewritePhase2KVPairs`, `rewriteAuthPhase2`, `replaceAuthKVValue` | both |
| upstream challenge parse | `parseAuthKVDictionary`, `readAuthKVPair` | read |
| client-facing challenge | `buildAuthChallenge` | write |
| wide/OCI leg | `ttcKeyValWideChunked`, `ttcKeyValWideSized`, `replaceAuthKVValueWide`, `readAuthKVPairWide`, `buildClientAuthPhase{1,2}Wide` | both |
| thin synthetic upstream body | `buildClientAuthPhase1`, `buildClientAuthPhase2` | write |
| client Phase 2 finders | `parseAuthPhase2`, `scanTTCKeyValPairs` / `readKVValue`, `findKVByKeyBytes`, `findKVByKeyBytesWide` | read |

The primitives are `ttcClrVariant` / `ttcKeyValChunked` on the write side and
`readCLRVariant` on the read side. Below 252 bytes the two encodings are byte-identical, so
none of this moves a byte for the values dbbat handles today —
`TestThinSyntheticAuthLeg_ShortValues_ByteIdentical` and
`TestWideAuthLeg_ShortValues_ByteIdentical` pin that on the synthetic bodies. It becomes
live the day a value outgrows the short form, which for the synthetic bodies most plausibly
means a long hostname in `AUTH_TERMINAL` / `AUTH_MACHINE` (no Oracle-side cap) or a grown
`AUTH_PBKDF2_SPEEDY_KEY`.

**The one deliberate exception is the username**, which stays on plain `ttcClr` in both
synthetic builders: Oracle caps an identifier at 128 bytes, half the short-form limit, so it
can never reach the `0xFE` long form and the two encodings cannot disagree about it.

The finders in the last row extract only `AUTH_SESSKEY` (64 hex chars) and `AUTH_PASSWORD`
(96/64) for `parseAuthPhase2` itself — fixed-size by construction, so the flag could have
been argued away there. It is threaded anyway for two reasons: `scanTTCKeyValPairs` is not
selective and decodes *every* `AUTH_` pair it crosses on the way, including a client's
`AUTH_CONNECT_STRING` (routinely past 252 bytes with a load-balancer hostname); and
`clientDeclaredProgramName` reads `AUTH_PROGRAM_NM` through the very same finders, which is
free-form client text with no length cap.

`customHash` is relayed to the client unchanged, so a modern client negotiates it and dbbat
answers with a verifier-18453 challenge; legacy go-ora reads the verifier type from the
challenge's `AUTH_VFR_DATA` flag and falls back to 6949.

### Client compatibility on Oracle 23ai

Verified end-to-end (authenticate + query + observability capture) against Oracle 23ai
(`23.26`) through the cluster proxy from the Windows host:

| Client | Protocol | Status | Notes |
|--------|----------|--------|-------|
| go-ora | thin | ✅ works | accepts 6949 or 18453 |
| python-oracledb thin | thin | ✅ works | FAST_AUTH de-pipelined; verifier 18453 |
| SQLcl 26.1.2 (ojdbc) | thin | ✅ works | classic O5LOGON; verifier 18453 |
| sqlplus / OCI instant client | thick | ✅ works | auth + query work via the **wide** (4-byte LE) TTC encoding, with **no dependency on OOB/`DISABLE_OOB`** — verified locally against Oracle 23ai and through an OOB-stripping TCP relay (a NodePort/NLB stand-in). See "OCI wide encoding" and "OCI break/reset before AUTH Phase 2" below |
| ojdbc6 11.2.0.4 | thin, **pre-v315** | ✅ works (since 2026-09-19) | TNS 310: legacy 2-byte packet lengths, verifier 6949, no `UseBigClrChunks`, no `customHash`. It could not log in at all before that date — see "Pre-v315 clients" below |

Go (`go-ora`) additionally has **bind values** captured end-to-end against
Oracle 23ai Free, which no other client family is ground-truth-verified for yet.

Two more clients are exercised outside that campaign, so they sit next to the
table rather than in it:

- **ojdbc11 driven directly (JDBC thin)** — statement *refusals* are verified
  end-to-end against Oracle 23ai Free on ojdbc11 23.2.0.0, 26.1 and
  23.7.0.25.01, by `TestIntegration_BlockedStatementRefusesJDBCThin`. That test
  takes whatever `ORACLE_TEST_OJDBC_JAR` points at and asserts nothing about the
  version, so the versions above are what the trees were *observed* to carry —
  see "Which ojdbc these results are attributed to". Row capture on ojdbc was
  only ever **partial** in the older tests; the modern column-describe path
  ("SQLcl/ojdbc result capture" below) is what improved it, and it has not been
  re-measured across ojdbc versions.
- **DBeaver** (JDBC thin via ojdbc) — connects and its SQL is logged; row
  capture **partial**, from those same older manual runs. DBeaver is not part of
  the automated suite, so nothing in CI would notice if that regressed.

Each API key now stores **both** verifiers (`api_keys.o5logon_verifier` 6949 and
`o5logon_verifier_18453` + `o5logon_salt_18453`). When the upstream's Set Protocol
response advertises `customHash` (23ai) **and the client is v315+**,
`authenticateClient` switches the O5LOGON server
to the 18453 (PBKDF2 / HMAC-SHA512) challenge — `AUTH_PBKDF2_CSK_SALT`,
`AUTH_PBKDF2_VGEN_COUNT`, `AUTH_PBKDF2_SDER_COUNT`, `AUTH_GLOBALLY_UNIQUE_DBID`,
`AUTH_SESSKEY` flag 0 — which modern thin clients require. Legacy go-ora reads the
verifier type from the challenge's `AUTH_VFR_DATA` flag and uses 6949; a pre-v315
client is given 6949 outright (`clientSupportsVerifier18453`).

#### Pre-v315 clients

A client that negotiates TNS < 315 is a genuinely different shape, not an older
one of the same. ojdbc6 11.2.0.4 is the concrete case — the oldest Oracle driver
still obtainable from a package repository, and the one
`testdata/ojdbc6_legacy.pcapng` was recorded with. Until 2026-09-19 it could not
complete O5LOGON through dbbat at all, dying at `T4CTTIoauthenticate.doOSESSKEY`
with `Invalid Packet Lenght`.

Behind that wall stood three more, each invisible until the one in front of it
fell, and each the *same* mistake: a capability read off the **server** and
applied to the session. Oracle 23ai advertises everything to everyone; the
client half of each condition was simply missing.

| What was assumed | What a v310 session actually is | How it failed |
|---|---|---|
| 4-byte packet length on everything dbbat writes | 2-byte length at `[0:2]` | `Invalid Packet Lenght` at `doOSESSKEY` — the client never read a TTC byte |
| `customHash` (caps[4]&0x20) ⇒ offer verifier 18453 | password version 12C does not exist before 12.1 / TNS 315 | the client closed the socket rather than answer; `Protocol violation: [0]` from `doOAUTH` |
| the hand-built 6949 end-of-call Summary (32 bytes of tail) | this client parses **30** | two surplus zeros left in its TTC read buffer, read as the *next* call's message code — the same `Protocol violation: [0]` |
| `UseBigClrChunks` (caps[37]&0x20) | not implemented; a 96-byte value goes out as `fe 40 <64> 20 <32> 00`, single-byte chunk lengths | the Phase 2 parse walked off the end — "missing AUTH_SESSKEY", surfaced to the user as ORA-01017 for a correct password |
| `customHash` ⇒ derive the upstream password key with PBKDF2 | the classic challenge a v310 Phase 1 draws carries no `AUTH_PBKDF2_CSK_SALT` at all | PBKDF2 over an empty salt; the **upstream** answered ORA-01017 |

The fixes are correspondingly narrow. `session.tnsLegacyLength` (read from the
Accept) picks the packet-length form; `clientSupportsVerifier18453` adds the
version to the customHash bit; `observeBigClrChunks` refuses to record the
capability for a pre-v315 session; and `finishUpstreamAuth` derives customHash
from whether the upstream's own challenge carried PBKDF2 material rather than
from the bit alone — a gate that can only ever turn it *off*, and only when the
material it needs is absent.

The Summary is not a third hard-coded capture. A pre-v315 session now runs
`beginUpstreamAuth` **before** challenging the client and reuses the live
upstream's trailing summary bytes, exactly as a wide/OCI session already does
and for the identical reason: the real server sized that summary for the caps
this very client negotiated. See `clientChallengeTrailer`.

Verified live, both halves, by `TestIntegration_OJDBC6ThroughTheProxy`
(`legacy_client_integration_test.go`): the driver logs in, runs a plain
statement and a bound `PreparedStatement` twice, its SQL-less `03 5e`
re-execution reaches the re-execution gate and gets a `queries` row of its own,
and an exhausted grant refuses a later re-execution as an ORA error the driver
renders. Skipped without `OJDBC6_JAR`; CI fetches the jar (pinned and
digest-verified), so it runs rather than skips.

One thing this does **not** claim: pre-v315 coverage beyond login and the
statement paths above. Bind capture and row capture have not been measured on
this client. The statement *tag* is better off than that but still short of
live: every one of the recording's frames locates and round-trips in
`TestSurveyStatementRewriteCorpus`, so the locator reads this client's framing,
but no live tagged session has been driven through it — and a shape the locator
could not certify would run untagged rather than wrong, which is the design.

#### Proxy-mode robustness (must never crash on a malformed packet)

Query/response interception in proxy mode is **best-effort observability**: whatever it
decodes, it forwards byte-exact. A decode error must never break the connection — and a
*panic* must never take down the whole process. Two guards enforce this:

- `dlc()` (`describe.go`) rejects a negative length. SQLcl/ojdbc negotiates a high
  TTCVersion, so the server's column-describe records carry the modern domain/annotation
  layout the parser misaligns on; a NUMBER scale's `-127` sentinel was then read as a
  length, producing `data[:-127]` — a panic that crashed the **entire** dbbat process for
  *all* connections. Now it returns nil and `parseColumnDescribes` bails out.
- `interceptClientMessage` / `interceptUpstreamMessage` each `recover()` from any panic in
  the decode path and forward the packet unchanged.

See `sqlcl_regression_test.go` for both guards (real SQLcl 26.1.2 fixtures).

"Best-effort" describes what happens when the decode **fails**, not what happens when it
succeeds. A statement dbbat *did* decode is enforced: `read_only`, `block_copy`,
`block_ddl`, the Oracle blocklist and the grant's approval patterns all run before the
packet is forwarded, and a refusal is answered with a TTC error instead
(`sendOracleError`). The three statement-carrying ops — `OALL8`, the v315+ piggyback exec
(`func=0x03` / sub-op `0x5e`) and the JDBC exec (`func=0x11` / sub-op `0x69`) — go through
the identical normalize → validate → hold → record sequence in `intercept.go`; adding a
fourth means wiring the same sequence, not just a `persistQueryRecord()` call. The
corollary is that a frame whose SQL cannot be extracted is neither logged nor enforced —
see the Oracle caveat in `docs/approvals.md`.

#### SQLcl/ojdbc exec SQL capture

SQLcl sends its statements via the `func=0x11` JDBC exec, where the SQL follows a run of
zero bytes (no length prefix immediately before it). `findSQLInPayload` locates it by a
**case-insensitive** keyword scan (SQLcl lowercases its SQL).

#### SQLcl/ojdbc result capture — modern column-describe + 8-byte row values

SQLcl/ojdbc negotiates a high TTCVersion, so the func=0x10 QueryResult's per-column
describe records carry the modern (TTCVersion ≥ 17/20) trailing layout — data-use-case
domain schema/name DLCs, an annotations block, and three further ints — that the classic
parser misaligns on. `parseColumnDescribe(c, modern)` consumes those when needed and
`parseColumnDescribes` auto-detects the layout: it tries the classic record first (so thin
clients never regress) and retries the modern one only when the classic parse misaligns
(an unknown TTC type or a record running off the end). go-ora v2.9.0 is the field-order
reference but is stale for 23ai — the three extra trailing ints were recovered empirically
from a real SQLcl describe (`sqlcl_regression_test.go`).

`parseColumnDescribes` takes a second axis — the **encoding** — and reads the
fixed-width OCI records too (`describeColumnLayoutWide`, pinned by
`TestOCIDescribeRecordsParse` against an eight-column sqlplus describe).
`decodeQueryResultV2` now asks for the session's own encoding
(`s.oerShapeSnapshot().fixedWidth`), so an OCI session's column names come from its
records rather than from the heuristic scanner. The difference is not cosmetic, and
`TestOCIRowCaptureCarriesTheDescribesColumnNames` states it in the JSON that reaches
`query_rows`: on sqlplus's login probe, whose single column is a 67-character
expression, the scanner finds **no name at all** and every captured row was an empty
object; on the eight-column describe it drops both one-character names (`D`, `R`) and
invents two that are not columns — the schema `SYSTEM` and the object type
`DBBAT_CAP_OBJ`, the other two DLCs of the record — filing six of eight values under the
wrong column.

Turning it on was a one-word change with a measured consequence, and it was reverted once
before it was understood. An OCI session whose describes parse learns its columns and
therefore enters a **row stream** over packets it used to walk straight past — seven of
which lead with the `0x04` of the ORA-01403 that *ends an OCI fetch*. Those are genuine
terminators, not row bytes: the flat mid-stream refusal in `statusOERMayEndTheCall` was
drawn while no OCI session ever had a row stream open, so it measured an empty set, and
turning the records on made it swallow the one object it exists to read. What replaces it
is the end-of-data discriminator described under "a successful call on an OCI client",
which the corpus separates cleanly from the 149 running-count objects that really do
travel inside the stream (`TestDumpReplay_MidStreamOERFalsePositiveRate`).

Once columns parse, rows are located independently by `scanRowValues`. A second, latent bug
surfaced there: `parseRowStream` treated a leading `0x08` as the end-of-rows footer, but
`0x08` is also a valid column-value length (an 8-byte first value such as the string
`sqlcl-ok`), so such rows vanished. The footer is the 3-byte sequence `08 01 06`; matching
the full footer fixes it. SQLcl SELECT results (columns + rows, single- and multi-row) are
now captured like any other client.

##### The 64-bit dialect's rows are behind a wider ROW_HEADER

`scanRowValues` takes the same **encoding** axis `parseColumnDescribes` does, and for the
same reason: reading a 64-bit OCI session's describes fixed its column *names* and left its
values untouched, so its captured rows went from empty objects with no keys to empty objects
with the right keys. Measured 2026-09-22 over both describe fixtures, one row per frame: the
4-byte one yielded a row on the login probe and on the eight-column query, the 64-bit one
yielded nothing on either.

The values are not the problem and never were — a one-byte length then that many raw bytes,
byte-for-byte the same shape in both dialects, which is what let the two fixtures be compared
value for value. What differs is the **ROW_HEADER** object (`0x06`) standing in front of the
`0x07` that opens the row data. The reading this replaced located it by the two-byte pair
`06 22`; on this dialect the header opens `06 01 22 xx`, so that pair occurs nowhere in the
payload at all and the row area was never entered.

Read off `testdata/oci64_describe.hex` against its 4-byte counterpart, on the two frames that
carry a header — the login probe and the eight-column query, which is what varies the one
field either reading takes from it:

|  | 4-byte dialect | 64-bit dialect |
|---|---|---|
| +0 | `0x06` ROW_HEADER | `0x06` ROW_HEADER |
| +1 | `0x22` / `0x02` flag | `0x01` |
| +2 | ub4 column count | `0x22` / `0x02` flag |
| +3 | | padding, stale (`0xaf` / `0x59`) |
| +4 | | ub4 column count |
| +6 / +8 | ub2 = 0, ub2 = array size | ub8 = `0x10000` |
| +10 / +16 | 3 × ub4 = 0 | 4 × ub8, then a ub2 = 0 |
| +22 / +50 | `0x07` ROW_DATA | `0x07` ROW_DATA |

**What says the wider tail is that field list at 64-bit widths** — rather than a guess that
happens to total 50 — is where the non-zero bytes fall. Two of those four ub8 slots carry a
non-zero **upper** half (`ffffa5a9…`, `ffffa382…` / `0001a382…`) over a zero lower half, at
the same two offsets in both frames. That is what a 64-bit struct looks like when the server
writes a 32-bit value into it and leaves the top half stale, and it is also why nothing reads
those slots: their low halves are zero in every sample, so the corpus says what the layout is
and nothing about what the fields mean. The 4-byte dialect's pair at +6 is unread for the same
reason — the first half is zero everywhere, and the second is the fetch's array size (1 on
both describe frames, 15 on `sqlplus_refcursor.pcapng`, which is what says it is a field
rather than padding).

`wide64RowDataStartAt` therefore reads exactly one field, the column count, and **fails
closed**: the count must be the describe's own and the `0x07` must land exactly where the
header ends. Nothing is scanned for, so a payload offered the wrong reading yields no rows,
which is the behaviour the dialect had before — not different ones.
`TestOCI64RowHeaderPatternIsUniqueInTheCorpus` is what licenses the hard-coded length: run
over every frame of every `.hex` fixture *without* the column-count check, every match is a
real 64-bit ROW_HEADER, at the count its own describe declares — and there is none on a
4-byte or compressed payload. The test pins the whole list, so a reading that started
matching one byte more loosely would have to say where.
`TestOCI64RowCaptureCarriesTheDescribesValues` holds the result
to the bar `TestOCIRowCaptureCarriesTheDescribesColumnNames` sets, against the 4-byte
fixture's own values column for column (the two temporal columns excepted, the recordings
being ~40 s apart).

> The third frame of **both** fixtures — `ociDescribeTypedQuery`, whose select list carries a
> CLOB and an XMLTYPE — still captures no row, under either dialect. That is a different
> defect with its own spec
> (`2026-09-22-03-oracle-row-capture-drops-every-row-of-a-fetch-carrying-a-lob.md`): neither
> frame carries a ROW_HEADER at all, so there is nothing here for this reading to find.

##### A fetch's second packet flags its ROW_HEADER differently

The flag byte in that table is `0x22` on the **first** packet of a fetch and `0x02` on every
round trip after it. One bit, `0x20`, and nothing else moves.

Measured on `testdata/oci_long.hex`, whose frames 2 and 3 are the two round trips sqlplus
fetches one four-column result set over: across the whole 22-byte header the only byte that
differs is the flag. `testdata/oci64_long.hex` records the same two round trips in the 64-bit
dialect and agrees — there the flag, the padding byte behind it, and the stale **upper**
halves of two ub8 slots nothing reads are what differ, while every field either reading looks
at is byte-identical.

Demanding `0x22` therefore cost a 64-bit OCI session **every packet of a fetch after the
first**, whatever its columns: the header reading refused it, and the 25-byte fallback scan in
`parseContinuationRows` cannot reach past a 50-byte header to rescue it. The 4-byte dialect
hid the same defect, its header being short enough for that scan to find the `0x07` — the
packet was stumbled upon rather than located, which is the distinction the header readings
exist to make.

Both readings now take the flag through `isRowHeaderFlag`, which masks `0x20` off and compares
the rest. Since that is the only bit either recording varies, masking accepts exactly the two
observed values and no third:
`TestOCIRowHeaderFlagIsTwoStatesAndNothingElse` substitutes all 256 values into the real
header, on both packets of both dialects, and exactly two of them may locate the row data.
Everything else stays as it was — the column count must still be the describe's own, and the
ROW_DATA byte must still land exactly where the header ends.

It went unseen because no fixture had a multi-packet fetch until the LONG recordings: every
other OCI recording in the corpus returns its rows in a single packet.

##### Seven columns, and why the other two dialects stopped scanning too

The 64-bit reading above was written as a measurement because a scan could not work there.
The other two kept theirs, and it had a live bug in it that no fixture could show.

`findRowDataStart` anchored on `06 22` and then scanned **forward from the very next byte**
for the first `0x07`, calling what followed it the first row. Read the table again: the very
next byte is the start of the header's own **column count**. Both of those dialects spell
seven there as the single byte `0x07` — `07 00 00 00` as a little-endian ub4 on the 4-byte
one, `01 07` as a TTC compressed int on the compressed one. So a query with exactly seven
columns landed at `idx+3` instead of `idx+23`, and `parseRowStream` read lengths out of the
middle of the header. It did not produce the row; it produced whatever the header's remaining
zeros looked like.

Nothing caught it because the corpus had no seven-column fetch: the recorded describes carry
one, eight and six columns, so every fixture agreed with the wrong reading. Two recordings
now close that — `testdata/oci_sevencols.hex` (sqlplus through dbbat, whose header opens
`06 22 07 00 00 00`) and `testdata/go_ora_sevencols.pcapng` — and `sevencols_test.go` holds
both, plus synthesized headers at counts six, seven and eight so the landing is stated as the
layout rather than as one recording's bytes.

Both readings are now measured the way the 64-bit one is:

- **4-byte OCI** (`wideRowDataStartAt`): a fixed 22 bytes, the left column of the table above,
  pinned by the two frames of `testdata/oci_describe.hex` that carry a header and the four in
  `sqlplus_*.pcapng` (counts 1, 2 and 3).
- **Compressed / thin** (`compressedRowDataStartAt`): no fixed length, its integers being
  self-sizing, so the header is **walked** — `0x06`, the `0x22` flag, six TTC compressed
  integers, then `0x07`. The field list is the 4-byte dialect's, counting the ub2 pair at +6
  separately, which is what says six is the count rather than a number that happened to fit.
  Pinned across `go_ora*`, `python_thin*`, `jdbc_thin*`, `dbeaver*` and `ojdbc6_legacy` at
  column counts 1, 2, 3, 4, 6, 9, 15, 35 and 45. Only two of the six ever vary: the count, and
  the third field, which is the client's prefetch size (10 for the JDBC thin driver, 25 and
  1000 for go-ora, 2 and 100 for python-oracledb). The other four are a single `0x00` in every
  sample, so whether they are integers or bare bytes is not something the corpus can say; they
  are walked as integers because the 4-byte dialect spells the same tail as three ub4s, and a
  compressed walk of a zero byte consumes one byte either way.

All three now fail closed on the same two checks — the header's own column count must be the
describe's, and the ROW_DATA byte must land exactly where the header ends — so a wrong landing
yields no rows rather than a row of garbage. That also takes the readings off the `06 22`
pairs that occur *inside* row data, which the midfetch recordings carry several of and the
forward scan would have followed.

#### A mid-fetch `0x08` is row data, not a Response

The byte at TNS payload offset 2 is only a TTC function code **at a call boundary**. While
a result set is streaming, that byte is row-stream content — an 8-byte value's length
prefix, or the `08 01 06` end-of-rows footer — so a packet starting with `0x08` used to be
routed to `handleResponse` and read through the *legacy* fixed-offset Response layout:
`payload[2:6]` as an error code, `payload[12:14]` as an error flag, `payload[14:16]` as a
message length. On real row data that reliably produces a nonzero code, a nonzero flag and a
several-hundred-byte "message" of verbatim column-compressed row bytes. Observed in
production on a healthy 57.9 s `SELECT`: `rows_affected = 5316` plus a 772-byte binary
"error". Because the fabricated error completed the query, `pendingQuery` was cleared and,
for the rest of the fetch, row capture stopped (without setting `results_truncated`),
`s.guard.Check()` — gated on `pendingQuery != nil` in `upstreamToClient` — stopped enforcing
the grant's byte cap mid-stream, and the remaining bytes were charged to the next query.

Two independent fixes, either of which alone would have prevented the production symptom:

- `handleResponse` checks `rowStreamActive()` (a pending query whose cursor already has
  column definitions). Mid-stream, only an **embedded OER** — whose end-of-call bit
  `decodeOERAt` verifies — is honoured as a call boundary; anything else is decoded as
  continuation row data.
- `decodeTTCResponse` (and `parseResponseError`) must *prove* a legacy error before
  reporting one: a plausible code (< 100000) **and** an extracted message that is a
  printable `ORA-`/`PLS-`/`TNS-` diagnostic. Otherwise the payload is rejected with
  `ErrNotLegacyResponse` rather than surfacing misread bytes. No message is synthesized
  from the code alone. Every `0x08` Response in every capture fixture used to decode as a
  bogus `ORA-<huge number>`; a replay test now asserts none of them do.

As a last line of defence, `shared.SanitizeQueryError` guards every protocol's completion
path. It is deliberately **not** a plain "valid UTF-8 or drop" check, because dbbat does not
know the session charset: a genuine diagnostic from a WE8ISO8859P1 session (the common case
on European estates) is not valid UTF-8, and dropping it would silently lose real errors.
Instead:

- a string carrying **control bytes** (C0, DEL, C1) is dropped — no diagnostic contains
  them, and misread row data always does;
- a string with a **few undecodable bytes** is kept, with those bytes replaced by U+FFFD:
  `ORA-00001: contrainte unique viol<?>e` is more useful to an operator than nothing;
- a string that is **more than a quarter** undecodable is binary, not a sentence with
  accents in it, and is dropped.

Both outcomes are logged at debug with the length only, never the bytes.

A related, pre-existing limitation sits upstream of that gate: `extractORAMessage` truncates
an OER's message at the first non-printable byte, so a Latin-1 accent inside a genuine ORA
message ends the extracted text there. The sanitizer never sees those bytes.

Also note `cleanup()` now flushes a still-pending query. A client that disconnects mid-fetch
used to leave the query row forever incomplete — `duration_ms` NULL and its bytes never
charged to the connection or the grant. The fabricated completion removed above used to
(wrongly) close such rows, which is why the leak had gone unnoticed.

#### OCI wide (4-byte little-endian) TTC encoding

OCI clients (sqlplus / instant client) negotiate a different TTC integer encoding than thin
clients: the AUTH key/value **lengths and flags are fixed 4-byte little-endian integers**,
not the compressed length-prefixed form go-ora / python-oracledb thin / JDBC thin use. dbbat
detects the client's encoding from its AUTH Phase 1 (`payloadUsesWideKVEncoding`: a 4-byte LE
key length — three high zero bytes — precedes the 1-byte CLR length, which the compressed
form `01 0d` never produces) and mirrors it across the whole terminated-auth path:

- the **challenge** (`buildAuthChallenge` / `ttcKeyValWide` / `buildAuthChallengeEndMarker`):
  data flags `20 00`, a 2-byte LE dictionary count, 4-byte LE key/val lengths and flags, and
  a 153-byte wide end-of-call summary. Verified byte-for-byte against a real Oracle 23ai
  classic 18453 challenge to an OCI client.
- **Phase 2 parsing** (`parseAuthPhase2` → `findKVByKeyBytesWide`): value lengths are read as
  4-byte LE.
- the **upstream rewrite** (`rewriteAuthPhase1UsernameAnchored`, `replaceAuthKVValueWide`):
  the user_id_len is a 4-byte LE field tens of bytes ahead of the username; AUTH_SESSKEY /
  AUTH_PASSWORD values are spliced preserving the (sometimes buffer-sized) 4-byte key length.
- the **upstream challenge parse** (`parseAuthKVDictionary` / `readAuthKVPairWide`): the
  upstream negotiated wide with the client's relayed caps, so its challenge is wide too.

With this, sqlplus authenticates and runs queries end-to-end (verified locally against
Oracle 23ai, `DISABLE_OOB` unset); the SQL is captured like any other client.

**The wide leg follows `UseBigClrChunks` too.** The wide encoders and readers used to drop
the negotiated CLR long form on the claim that "OCI does not use it". That claim was an
assertion, never a measurement, and the capture it would have to rest on does not support
it — `TestSqlplusCapture_NegotiatesBigClrChunksAndCarriesNoLongValue` reads
`testdata/sqlplus_cursor_reexec.pcapng` and finds:

- the OCI session **does** negotiate the capability: `ServerCompileTimeCaps[37]` is `0x7f`,
  the same value every thin session sees, because the capability is advertised by the
  *server* and has nothing to do with the client's dialect. `session.clientBigClrChunks` is
  therefore true on an sqlplus login, and the wide leg is genuinely reachable with the flag
  set;
- but **no** AUTH value in that login reaches the `0xFE` long form — the longest is
  `AUTH_CONNECT_STRING` at 172 bytes, under the 252-byte short-form limit where the two
  encodings are byte-identical. Read with either flag, the captured body decodes the same.

So the capture cannot say which chunk-length encoding OCI writes past the limit; the
negotiated capability is the only evidence there is, and the leg now follows it —
`readCLRVariant` on the read side (`readAuthKVPairWide`, `parseAuthKVDictionary`,
`replaceAuthKVValueWide`), `ttcClrVariant` on the write side (`ttcKeyValWideChunked`,
`ttcKeyValWideSized`, the wide branch of `buildAuthChallenge`). Below 252 bytes — every
value dbbat writes or substitutes today — it moves no byte, which
`TestWideAuthLeg_ShortValues_ByteIdentical` pins across all four write sites. What changes
is only what happens the day a verifier, a salt or a spliced key outgrows the short form:
the wide leg then frames it the way the session negotiated instead of the other way.

Four more OCI-only fixes complete the wide path (all captured/verified against the macOS
Oracle Instant Client 23.3 and the DB-bundled 23.26 OCI client — the two flavors differ on
the wire, so both are covered by fixtures in `oci_instantclient_test.go`):

- **Client challenge end-of-call summary** (`clientChallengeTrailer`, `session.go`): the
  summary appended after the AUTH challenge KV dictionary is **caps-conditioned** — 80
  bytes for instantclient 23.3, 153 for the 23.26 bundled client. A fixed-width capture
  only fits the client it came from; any other client leaves unread bytes in its TTC read
  buffer, treats the next stale byte as a message code, and aborts the AUTH call with an
  inline break/reset marker exchange — the "sqlplus stalls before AUTH Phase 2" symptom.
  dbbat therefore runs upstream AUTH Phase 1 first (`beginUpstreamAuth`, before it
  challenges the client) and reuses the **live upstream challenge's summary bytes**, which
  the real server sized for these exact caps.
- **Phase 1 user-len locator** (`findUserIDLenPos`, `phase1_forward.go`): the wide preamble
  encodes `user_id_len` as a 4-byte LE field after the first `fe…`-pointer run — sometimes
  as a 3× UTF-8 max-expansion buffer size. It must be found by anchoring on that pointer
  run, **never** by scanning backward for a dword equal to the old length: the KV pair
  count is also a small 4-byte LE integer between pointer runs, and a backward scan
  corrupts it whenever `len(username) == numPairs` (the 5-char `admin` collides with the
  OCI Phase-1 pair count of 5), after which the upstream waits forever for a pair that
  never arrives and AUTH hangs.
- **Phase 2 value length convention** (`replaceAuthKVValueWide`, `phase2_forward.go`): when
  splicing AUTH_SESSKEY / AUTH_PASSWORD / AUTH_PBKDF2_SPEEDY_KEY, the 4-byte LE value
  length must mirror the client's convention. instantclient 23.3 sends every value length
  as a 3× buffer size; a spliced plain length draws `ORA-28041` ("authentication protocol
  internal error") from a 23ai parsing at that client's caps.
- **AUTH OK reassembly + re-fragmentation** (`readUpstreamAuthMessages` / `reframeAuthOK`,
  `upstream_auth_client.go`): Oracle 23ai splits an OCI AUTH OK across two Data packets
  (observed 1967+557 bytes) with the `AUTH_SVR_RESPONSE` hex value straddling the boundary.
  dbbat merges the fragments into one packet so it can patch `AUTH_SVR_RESPONSE`
  contiguously, then **re-fragments at the upstream's original boundaries** before
  forwarding — a single merged packet exceeds the client's negotiated SDU and is rejected
  with `ORA-12592` ("bad packet").

#### Data-phase reassembly: a statement larger than the SDU

The AUTH-phase reassembly above has a data-phase twin, added in 2026-08 for the same
underlying reason and after the same class of failure. TTC carries **no message-length
field**, so a message larger than the negotiated SDU (8192 by default, on both ends) is
written by the client as several TNS Data packets: only the first carries the TTC op
header, and every continuation is raw bytes behind the same 8-byte TNS header and 2-byte
data-flags prefix. The data phase used to read one packet at a time and gate each one
independently, so a statement past ~8100 bytes of SQL reached the decoder as its first
fragment only.

What that cost, measured on the capture of the 2026-08-31 incident (a generated
`MERGE … USING (SELECT … FROM dual UNION ALL …)` with literal French labels — 9214 UTF-8
bytes, zero dynamic SQL):

- the header-anchored decode (`locateExecSQLText`) needs the declared run to sit inside
  the body and refused, the offset windows refused for the same reason, and the
  last-resort keyword scan returned a prefix — cut at the first non-ASCII byte, the `è` of
  `'Surface Pièce'`;
- the gate then enforced against that prefix and `queries` recorded it as the statement.
  Everything beyond the leading verb was therefore evadable by padding a statement past
  the SDU: the Oracle blocked patterns, the approval patterns and the dynamic-SQL scan
  only ever saw the padding;
- the prefix ended inside an open literal, so the dynamic-SQL scan failed closed and the
  refusal came back as *"dbbat cannot check dynamic SQL that is itself built from dynamic
  SQL"* — a claim about a statement that carried none;
- and a refusal answered the OER for the first fragment while the orphan continuation was
  read next and forwarded upstream **alone**, which desynchronized the upstream and killed
  the session (`DPY-4011` at the client's next call).

`clientToUpstream` now collects the whole message before gating it
(`internal/proxy/oracle/reassembly.go`):

- **Trigger**: the op's own declared length. `execSQLLength` / `execSQLLengthWide` for the
  `03 5e` piggyback execute and the `11 69` close-cursors piggyback with that execute
  stapled behind it, and the varlen length for a legacy OALL8 — reassembly starts iff that
  length runs past the bytes in hand. A message that fits its packet takes exactly the path
  it always did.
- **Forward path**: on allow, the **client's own packets** are forwarded in order, byte for
  byte. The reassembled buffer is a reading device; dbbat never synthesizes wire bytes
  toward the upstream.
- **Refusal path**: every buffered fragment is dropped and the OER is answered once, so
  nothing reaches the upstream, nothing desynchronizes, and the session answers the next
  call normally.
- **Bounds**: the declared length is attacker-controlled, so nothing is allocated from it —
  the buffer grows as packets arrive, the total is capped at `execMaxSQLLen` plus slack
  (`maxStatementReassembly`), and the wait is bounded by a read deadline
  (`statementReassemblyTimeout`). A client that declares a length it never sends, or sends
  a non-Data packet mid-message, is torn down: the session is the blast radius, which is
  the answer `gateUnnameableFrame` already gives for the same reason.
- **Where it stops reading**: at the declared statement length, never past it — over-reading
  would swallow the *next* message. The end of the message is then *established*, not
  assumed. In the ordinary shape the last fragment is short (the client fills each packet to
  the SDU and the tail is what is left) and the message is over with no waiting at all. When
  the statement instead ends on a full-sized fragment — which is what a message with more to
  come also looks like — dbbat peeks for one more packet on a short deadline
  (`statementContinuationPeek`, 250ms): nothing arrives and the message really did end on
  the boundary, so the refusal takes the ordinary OER path; a byte arrives and the packet is
  read on the full budget with that byte put back in front of the stream, so a peek window
  closing mid-packet cannot desynchronize anything. Either way a refusal answers with an OER
  and the session lives. `statementFragments.complete` is set only on those two determinate
  exits and stays a fail-closed backstop: a message that somehow reaches the refusal path
  without it ends the session rather than leaving a continuation to reach the upstream
  alone.
- Bind values may spill into a continuation too. They are captured when present, as before —
  binds are best-effort, the statement text is not.

Belt to those braces, for frames reassembly cannot fix (a declared length past the bound, a
frame handed to a decoder without its continuations):

- the fallback extractors report when their run was cut by the end of the frame rather than
  by the TTC framing (`findSQLInPayload` now also accepts non-ASCII bytes and repairs the
  run through `sanitizeSQLRun`, instead of truncating at the first byte past `0x7E` — the
  header-anchored path always accepted them and the fallback contradicted it);
- `decodeOALL8` hands back a marked prefix rather than a decode failure, because a decode
  failure is forwarded ungated and the bytes past the cut are exactly where a blocked
  pattern would sit;
- a statement known to be partial is refused under a grant whose controls depend on reading
  it (`read_only`, `block_ddl`, approval patterns, or the approval gate armed) with
  `shared.ErrStatementNotFullyRead` — *"dbbat could not read this statement to its end"* —
  and under a grant with none of those it is forwarded but recorded with a
  `/* dbbat: statement text is partial … */` note, so `queries` never passes a prefix off
  as the statement.

That error is a split of `ErrDynamicSQLNotCheckable` (`internal/proxy/shared`), shared by
all three protocols with dynamic SQL: a quoted run left open means dbbat holds a prefix,
which is a different finding from dynamic SQL nested inside dynamic SQL and must not be
reported as it.

**Operator note**: the other four protocols are unaffected — their wire formats carry
explicit message lengths and are reassembled before gating. Raising the SDU on both ends
moves the threshold but does not change any of the above; the server side defaults to 8192,
so verify the Accept packet before relying on a larger value.

#### Two OCI encodings, not one (proxy mode)

Everything above is about AUTH. The same split runs through **proxy mode**, and it was found
the hard way: wiring the DB-bundled client (sqlplus 23.26, inside `gvenzl/oracle-free:23-slim`)
into CI turned up three defects in a row, each of which hung a session under a `read_only`
grant while the Instant Client 23.3 sailed through. Same protocol version, same upstream,
same statements — the difference is that the bundled client marshals TTC at **64-bit**
widths where the Instant Client uses 32-bit ones.

**1. `0x11` is the piggyback message type, not a fetch.** dbbat's `TTCFuncOFETCH = 0x11`
is a misnomer kept for continuity: in TTC, `0x11` opens a *piggyback* message and byte 1 is
the TTC **function code** — `0x69` close-cursors, `0x6b` an OCI session piggyback, `0x87`
set-end-to-end-attrs, `0x98` set-schema. A real fetch is message type `0x03`, function
`0x05` (`TNS_FUNC_FETCH`), which is what every recording in `testdata/` carries.
`decodeOFETCH` read a big-endian cursor id out of bytes 1..3, so on the bundled client's
very first message — `11 6b 04 …` — it read (function, sequence) and produced cursor id
`0x6b04` = 27396, which no session had ever opened. Under any statement-shaped control that
is a refusal, on the first call of every session. The Instant Client sends the same frame
and was refused identically; it just shrugs the refusal off, which is why this went
unnoticed for as long as the PATH flavor was the only one running. (That decoder and the
re-execution gate behind it have since been deleted outright — no client sent the frame
they watched. See "Cursor re-execution".)

**2. dbbat refuses only a call it can name.** A piggyback is by definition in front of
something, and the call the client is parked on is stapled *behind* it. dbbat can walk one
piggyback body — the close-cursors list — and for anything else the sequence number at
offset 2 is the piggyback's own, not the call's. `clientCallNumber` now reports that it
cannot name such a message, `observeClientCallNumber` leaves the last known-good number
alone rather than overwriting it with a wrong one, and `interceptClientMessage` routes it
to `gateUnnameableFrame` instead of to either reading that ends in an OER. **Failing open
is deliberate** — a message dbbat cannot name is one it could not identify either, so
refusing it protects nothing, while answering it ends a call the client is not waiting for
and parks it forever.

The check runs **before** the exec reading, not after, and that ordering is load-bearing: a
`11 69` execute whose close list does not walk is exactly as unnameable as any other
piggyback, and gating it while stamping the last-seen sequence number is the ORA-18745 /
hang mode of `specs/done/2026/08/2026-08-12-02-oracle-async-refusal-call-number.md`. Every
recorded `11 69` from a real client walks (54 in `dbeaver.pcapng`), so it was never
live-visible — which is precisely why it is pinned by a test rather than left to chance.

**Fail-open is bounded, and the bound is the point.** A piggyback is a frame with something
stapled behind it, so forwarding one unread would let an authenticated user under a
`read_only` grant put an `INSERT` behind a body dbbat cannot walk and have it travel
ungated — a worse outcome than the hang. `gateUnnameableFrame` therefore scans the frame
for a stapled statement with the same extractor the JDBC exec path gates on
(`decodeExecSQL`) and runs it through the same pre-flight in the same order: the quota
check, then the grant's static controls, its approval patterns, **and the validators that
fire with no controls at all** — the Oracle blocked patterns (`ALTER SYSTEM`, `UTL_HTTP`,
`DBMS_SCHEDULER`…) and the password-change guard. Skipping those would have made an
unwalkable piggyback the one place `ALTER SYSTEM KILL SESSION` travels under an ordinary
full-access grant while the identical statement in a nameable frame is refused. A statement
the pre-flight permits travels; one it refuses does not.

**And an allowed statement is recorded**, with the same `persistQueryRecord` the JDBC path
uses. That is not bookkeeping: "every query logged" is the premise, so a path that forwarded
a statement while writing nothing would make a client dialect whose close list never walks
the one place a session's SQL escapes the audit trail entirely. It is also what makes
`max_query_counts` apply here — the quota is charged when a pending query completes on the
response leg, so a statement nobody tracks is a statement nobody counts. Revocation, expiry
and the byte quota were never at risk on this path: `LimitGuard` catches those on the
response leg regardless of what the client leg decided.

**The scan is anchored, and that is a bound rather than a weakening.** A refusal here ends
the session, and the frames that reach it are the ones dbbat cannot parse — including
piggybacks that carry caller-supplied text by design, like `11 87` set-end-to-end-attrs
with its module, action and client-identifier strings. A bare keyword scan would kill the
session of any client that set its module to "DELETE ORDERS". So the statement is only read
from the start of a TTC op that can carry one (`03 5e`, `11 69`, `11 98` —
`statementOpOffsets`). Bytes with no such header in front of them are bytes the *upstream*
will not execute either, so anchoring lets nothing runnable through: hiding a statement
from dbbat while keeping it executable by Oracle is exactly what it refuses to allow.

**One carve-out, deliberate.** `statementOpOffsets` counts offset 0, so a frame whose *own*
header is a statement op — a `11 69` / `11 98` execute that reached this path only because
its close list did not walk — anchors at 0 and is scanned whole, which is the unanchored
behaviour again. It has to be: such a frame really is an execute and its SQL really is in
it, so declining to look would forward a live statement ungated. The price is that a `11 69`
frame whose stapled set-end-to-end-attrs strings read as a refused statement ends the
session. That is fail-closed on a shape no tested client produces — all 54 recorded `11 69`
frames in `dbeaver.pcapng` walk, as do both bundled-client ones — against fail-open on a
live exec.

The carve-out survived the measurement that was meant to settle it, and it is worth being
precise about what did and did not change. `decodeExecSQL` reads the execute's declared
length now (see "SQL Extraction"), so the ordinary case — a `11 69` close list that **walks**,
with `03 5e <exec>` behind it — is decoded from the stapled op's own header and never scans
loose bytes.

**The exposure this carve-out names is unchanged, though.** When the close list does not
walk, the offset-0 anchor calls `decodeExecSQL` on the whole payload; the precise decode
declines (a `11 69` header is not an exec header, and `closeCursorsEnd` has already failed),
so the window scan and `findSQLInPayload` run over the whole frame exactly as before. A
`03 5e` elsewhere in the payload adds a *second* anchor that decodes precisely — it does not
suppress the offset-0 loose scan. A caller-supplied module string that reads as a refused
statement therefore still ends the session, which is the trade this carve-out was always
making.

**Every anchor is gated, not the first that answers.** A frame that staples two executes
runs both, so enforcing against one of them would leave the other exactly the smuggling
channel this path exists to close (`stapledStatements`). Duplicates are dropped, because the
recorded `11 69 <closes> 03 5e <exec>` shape offers two anchors for the one statement it
runs.

Three things the audit of this path filed for measurement, now measured over every recording
in `testdata/` (`sql_extraction_survey_test.go`):

- **Frames that are both unnameable *and* a cursor re-execution: zero.** 347 client frames,
  1 unnameable, 12 cursor re-executions, no overlap. An unnameable re-execution carries no
  statement text, so closing that hole would mean tearing the session down on a shape dbbat
  cannot identify — a false positive there costs a live session for a dbbat parsing bug
  rather than a user policy violation. It is left **forwarded** and the item is closed as
  unreachable in practice; `TestSurveyUnnameableReexecution` fails if a re-recorded corpus
  ever produces one.
- **A decodable legacy `0e` OALL8 stapled behind a `0x11` piggyback: zero.** Six `0x0e`
  bytes appear at a non-zero offset inside a piggyback and none of them decodes as an OALL8
  carrying plausible SQL, so `0e` stays out of `ttcStatementOpHeaders`: adding it would buy
  nothing and cost the false positives anchoring removed. Whether Oracle would *execute* such
  a frame remains unmeasured — no recorded client sends OALL8 at all — and the list does not
  depend on the answer.
- **The extractor's own weakness**, which was the real one: it returned the first hit rather
  than the executable one and its keyword list omitted `TRUNCATE`/`GRANT`/`REVOKE`. Both are
  fixed under "SQL Extraction" above, and the fix *narrowed* what the loose scan accepts
  rather than widening it.

Refusal there is by **ending the session**, not by an OER, and for the same reason
`onLimitViolation` drops the socket rather than writing a frame: there is no call to end.
The statement is recorded as blocked first, so it is in the audit trail like every other
refusal, and the client sees a plain I/O error rather than a wait that never returns —
which is what a real Oracle does on `DISCONNECT SESSION`. In a live bundled-client session
both unnameable frames (`11/6b` at login, `11/c0` at logoff) report `carries_statement=false`
and are forwarded untouched, so this path costs an ordinary session nothing.

**3. The close-cursors list has a 64-bit header too.** The bundled client writes
`11 69 <seq> 00 00 <ub4> <sb8 seq+1>` — a 17-byte op header — where the Instant Client
writes `11 69 <seq> 01 <seq+1>`, and its count is an 8-byte field ahead of the same 4-byte
ids (`isCloseCursorsWide8Header` / `decodeCloseCursorsWide8`, pinned on
`testdata/oci_bundled_close_cursors.hex`). Until dbbat could walk it, the *execute stapled
behind the list* was invisible: a refused `INSERT` went out carrying whatever sequence
number dbbat had last seen instead of the call's, and sqlplus waited for the right one
forever.

**4. The summary object has a 64-bit layout.** Same fields, same order, wider offsets:
call status `u32@1`, ECID `u16@5`, error number `u16@12`, cursor id `u16@18`, call number
`u32@49`, RetCode `u32@132`, a 136-byte prefix, then an 8-byte row count and the tail
fields (`oerFixed64Layout`, measured against two real ORA-01403 summaries in
`testdata/oci_bundled_oer.hex`). `learnOERShape` recognized neither of them before, so the
session stayed on the unlearned default and dbbat answered a 64-bit client with a 32-bit
frame — a third hang, on the refusal itself. The learner now tries both layouts, widest
first, and each is validated by the invariant it already used: the trailing RetCode must
repeat the leading error number *at that layout's offsets*, and the message must end
exactly where the tail-field walk says it does.

The **unlearned** fallback is covered too, and it had to be: `learnOERShape` reads the
upstream's OERs, so a session that must refuse before one has arrived — an approval pattern
matching the opening statement, an already-exhausted quota, a first statement that is a
write under `read_only` — has nothing learned to go on. `nextOERFrame` therefore seeds
`fixedWidth64` from the client's own AUTH Phase 1, which opens with the same 64-bit op
header (`03 76 02 00 00 <ub4> <sb8 seq+1> fe…`, against the Instant Client's
`03 76 02 01 03 fe…`) — see `usesWide64OpHeader` and
`testdata/oci_bundled_auth_phase1.hex`. No integration test can reach that window, because
sqlplus issues its own login SELECTs before anything a grant would refuse, so it is pinned
by unit tests on both dialects.

`logMsgLearnedOERTail` reports `fixed_width_64` alongside `fixed_width`: on a hung OCI
client, `fixed_width=true fixed_width_64=false` against a 64-bit client is the whole bug,
and nothing else in the log distinguishes the two layouts.

**The same flag is what three statement-gate readings key on**, and they were
added later: the REF-cursor bind-output walk (`refcursor_bind_wide64.go`), the
SQL-less execute's cursor id (`execWide64NoStatementCursor`), and the statement
decode itself (`execSQLLengthWide64Field`, reached through
`execSQLLengthFieldFor`). Each had held for the 4-byte dialect only, which meant
every cursor re-execution on the 64-bit one — the dialect CI runs — was
forwarded ungated, and every statement on it was read by the window scan. See
"Learning a REF cursor's id", "Cursor re-execution" and "The 64-bit exec header
reaches the gate, not just the rewriter"; the point to carry over here is that a
new reading added for one OCI dialect is not a reading for the other, and the
flag is how each is offered to its own session and to nothing else.

#### OCI break/reset before AUTH Phase 2 — root cause and fix

The OCI client sends an inline break/reset marker pair (`01 00 01` / `01 00 02`) before
AUTH Phase 2 **when it rejects the challenge dbbat sent** — overwhelmingly because the
challenge's trailing end-of-call summary width did not match the client's negotiated TTC
caps (fixed above). After the resync the client waits for the aborted call's completion,
which dbbat does not synthesize, so the session stalls or ends with `ORA-03106`. This was
**historically mis-attributed to the TCP-urgent (out-of-band) break probe** — but a spy
relay with `SO_OOBINLINE` + `SIOCATMARK` on both legs observed **zero** urgent bytes during
the failing handshake, and the corrected proxy now works end-to-end through an
OOB-stripping TCP relay (a faithful NodePort/NLB stand-in). No OOB bridging, no
`DISABLE_OOB`, and no OOB-preserving ingress are required. `readPhase2Packet` still answers
an inline break with a reset marker for resync robustness. Thin clients never send this
marker pair and are unaffected.

Cluster verification over the Kubernetes NodePort from the Windows host
(`C:\oracle\instantclient_23_0\sqlplus.exe`) is **pending manual verification** — it was out
of scope for the automated run that landed these fixes. Runbook: deploy the image built
from this branch, then from the Windows host run
`sqlplus orauser/<key>@//<node>:<nodeport>/FREEPDB1` and confirm a `SELECT … FROM dual`
returns rows with no `ORA-03106` / `ORA-12592` / hang, and re-check go-ora /
python-oracledb thin / SQLcl for no regression.

### Authentication path

The proxy negotiates TNS Connect / Accept / Set Protocol / Set Data Types in a transparent
relay to the upstream Oracle, then takes over once the client sends `AUTH Phase 1`. Two
things happen at that boundary:

1. **The relay-phase upstream socket is kept open** through the AUTH boundary. After dbbat
   completes O5LOGON with the client (using the API key as the Oracle password), it runs
   an O5LOGON CLIENT — the inverse role — against the *same* upstream socket using stored
   database credentials. Reusing the socket keeps the TTC compile-time capability levels
   aligned end-to-end. Closing it and opening a fresh go-ora session would shift the
   upstream's view of caps; caps-rich drivers like SQLcl JDBC thin 23.x would then have
   their OALL8 messages parsed at the wrong level and Oracle would respond with two TNS
   Marker (interrupt) packets followed by `ORA-03120: two-task conversion routine: integer
   overflow`.
2. **The relay strips the `customHash` flag** (`caps[4]&0x20`) from the upstream's Set
   Protocol response **as it is forwarded to the client**. Without that strip, modern
   clients switch to a PBKDF2 combined-key derivation that dbbat's O5LOGON server doesn't
   implement, and `AUTH_PASSWORD` decrypts to garbage. The bit is preserved on the
   server-as-client AUTH path (recorded into `session.upstreamCustomHash` before stripping),
   so dbbat's outgoing AUTH messages use the modern PBKDF2 / verifier-18453 derivation
   that real 19c expects.

The upstream-as-client path supports both the legacy SHA-1 / verifier 6949 derivation and
the modern HMAC-SHA512 / verifier 18453 path with `customHash` enabled. It mirrors the
algorithms in `go-ora/v2/auth_object.go` but does not depend on go-ora at runtime — it
runs against the raw `net.Conn` returned by the pre-auth relay.

Once upstream auth completes, dbbat forwards the **real** upstream AUTH OK packet to the
client (not a static capture), so all session-specific fields — instance metadata,
`AUTH_SESSION_ID`, `AUTH_SC_*`, etc. — match the live session. The one field it rewrites is
`AUTH_SVR_RESPONSE` (`patchAuthSvrResponse`): the upstream encrypts it with the proxy↔upstream
combined key, but modern clients decrypt it with the client↔proxy combined key to confirm the
server holds the negotiated session key. dbbat re-encrypts it in place under the client's key.
Without this, python-oracledb thin rejected the AUTH OK with `DPY-4035`, JDBC thin / SQLcl
with `ORA-17401`, and sqlplus / OCI with `ORA-01017`. go-ora ignores the field, which is why
the earlier static-capture path worked for it while silently breaking everyone else. The
static `capturedAuthOKResponse` remains only as a fallback when no upstream packet was
captured. For OCI the AUTH OK arrives split across two Data packets, so the value is patched
on the reassembled packet and re-fragmented before forwarding — see "OCI wide encoding".

### `ORA-03120` from a 5-character username (thin clients)

`ORA-03120: two-task conversion routine: integer overflow`, preceded by two TNS
break markers, is the generic "you sent me a message I cannot parse" answer. It is
documented above as a *capability* mismatch, but there is a second, much dumber way
to earn it, fixed 2026-08-10 — worth knowing before you go caps-hunting.

The upstream AUTH Phase 1 dbbat sends is the client's own packet with the username
swapped for the database user (`rewriteAuthPhase1Username`). A thin client's Phase 1
preamble looks like this (go-ora v3, captured live against 23ai Free):

```
03 76 01 00 01 | 01 <user_id_len> | 01 <logon mode> | 01 01 <numPairs> 01 01 | <clr len> username
```

`numPairs` is 5 for go-ora, and it sits **closer to the username than
`user_id_len` does**. `findUserIDLenPos` used to scan backward from the username
for the first byte equal to the old length, so a 5-character login name matched the
pair count instead: the rewrite bumped the number of KV pairs and left the length
stale, the upstream read a 5-byte name out of a 6-byte field, and out came
`ORA-03120`. The wide (OCI) branch of that function already anchors rather than
scans for exactly this reason — its comment even names the 5-char `admin` case —
but the thin branch did not, so `admin`, dbbat's own default user, could not log in
through the proxy with any thin client.

The tell that distinguishes this from a caps mismatch: the pre-auth relay exchange
is byte-for-byte identical to a working direct client session (compare with a
recording TCP relay in front of the same server), and the failure survives forcing
the synthetic `buildClientAuthPhase1` fallback. If both hold, look at field values
in the outgoing Phase 1, not at capabilities.

### The AUTH function header is negotiated, not fixed

Every TTC function call opens with `[03 <sub> <seq>]` — piggyback marker, sub-op
(`0x76` Phase 1, `0x73` Phase 2) and a per-session function sequence number
(1 for Phase 1, 2 for Phase 2). Once the negotiated TTC field version reaches
18, **one extra `0x00` follows** (go-ora's `PutTTCFunc`; the version is the min
of the client's and the server's `CompileTimeCaps[7]`). Both widths are on the
wire in `internal/proxy/oracle/testdata`:

| capture | Phase 1 | Phase 2 | framing |
|---|---|---|---|
| `go_ora_cursor_reexec.pcapng` (go-ora v3, 23ai) | `03 76 01 00` | `03 73 02 00` | thin, extended |
| `jdbc_thin_cursor_reexec.pcapng` | `03 76 01 00` | `03 73 02 00` | thin, extended |
| `python_thin_cursor_reexec.pcapng` | `03 76 01` | `03 73 02 00` | thin, mixed |
| `python_thin.pcapng` | `03 76 01` | `03 73 02` | thin, narrow |
| `dbeaver.pcapng` | `03 76 01` | `03 73 02` | thin, narrow |
| `go_ora.pcapng` (go-ora v2 era) | `03 76 00` | `03 73 00` | thin, narrow, sequence hard-coded to 0 |
| `sqlplus_cursor_reexec.pcapng` | `03 76 02` … | `03 73 03` … | **wide (OCI)** — width not inferable, see below |

Anything that reads or writes an AUTH preamble must therefore get the width from
`ttcAuthFuncHeaderLen` rather than assume one. Getting it wrong shifts every
field after the header by a byte, and the upstream answers two break markers plus
`ORA-03120` — indistinguishable, from the outside, from the caps mismatch above.

The discriminator is byte 3, **and only on a thin (compressed-encoding) body**:
there the header is always followed by the `0x01` username-present marker, so a
`0x00` in that position can only be the extension byte. A wide (OCI/sqlplus)
body frames its preamble as pointer runs and 4-byte little-endian fields with no
such marker, so byte 3 says nothing at all — `ttcAuthFuncHeaderLen` returns
`ok=false` for those and for anything too short to tell. `ok=false` carries the
narrow width, which is the width every reader here assumed before any of this
was understood; a caller that *writes* a header must not narrow on it.

Fixed 2026-08-10 in four places: the synthetic `buildClientAuthPhase1` /
`buildClientAuthPhase2` (which had hard-coded go-ora **v2**'s `03 76 00 01` and
so could never have logged in against a modern negotiation), the fixed-offset
parsers behind the anchored rewrite in `phase1_forward.go` /
`phase2_forward.go`, and the client-side username parse in `parseAuthPhase1`
(`ttc_auth.go`). Every one of them sat behind an anchored path that reads the
`AUTH_*` keys instead of the preamble, which is why nothing was visibly broken.

### Exercising the synthetic AUTH fallback

`sendUpstreamAuthPhase1` / `sendUpstreamAuthPhase2` forward the client's own
packet with the username swapped whenever they can, which in practice is always;
the synthetic builders are the fallback for a missing or unrewritable client
packet. That fallback therefore never runs on an ordinary integration run, and
it rotted unnoticed for months — a green integration suite proved nothing
about it.

`.github/workflows/integration.yml` now runs a third Oracle leg
(`23ai Free (synthetic AUTH fallback)`) with the variable below set, alongside
the two ordinary legs, on every scheduled/dispatched run of that workflow —
so this can't silently rot again.

Set `DBBAT_ORACLE_FORCE_SYNTHETIC_AUTH=1` to disable the rewrite for a whole
integration run and drive the synthetic path against a real Oracle instead:

```bash
DBBAT_ORACLE_FORCE_SYNTHETIC_AUTH=1 go test -tags integration -v -timeout 20m \
  -count=1 -run TestIntegration_MCPExecutesThroughTheProxy ./internal/proxy/oracle/
```

The flag is read once, by the integration suite's `TestMain`; nothing in
production writes it.

Both runs — with and without the variable — must pass, JDBC tests included.

#### The fallback covers JDBC thin clients

JDBC thin (ojdbc11 23.26 and ojdbc6 11.2 alike) writes the login username in
AUTH Phase 1 and Phase 2 **bare**: `user_id_len` is its only length, with no
CLR length byte in front of it. go-ora and python-oracledb thin prefix it. The
upstream reads the username the way the session's client negotiated, so the
go-ora-shaped synthetic body (`06 SYSTEM`) on a JDBC session was read as the
user `\x06SYSTE` followed by garbage: 23ai answered Phase 1 with ORA-03120, and
dbbat reported that to the JDBC client as ORA-01017. Every JDBC test of the
synthetic leg failed that way from the day the leg was added (#500).

`clientSendsBareUsername` now reads the framing off the client's captured
Phase 1, on the same anchor the rewrite path uses, and the thin builders write
the username that way. Nothing else in the body had to change: with the
username fixed, the go-ora KV set logs ojdbc11 and ojdbc6 in through 23ai
(measured 2026-11-16). `synthetic_auth_bare_username_test.go` pins the
synthetic JDBC preamble byte for byte against the rewrite of a captured ojdbc11
Phase 1.

#### The fallback covers wide/OCI clients too

The synthetic builders used to emit the thin (compressed) KV encoding and a
go-ora-shaped KV set only, so a wide/OCI session (sqlplus, Instant Client)
whose rewrite failed was handed a body its caps-conditioned upstream could not
parse. That is no longer true: `upstream_auth_client_wide.go` is the OCI
counterpart, dispatched on `clientWideEncoding`, and
`TestIntegration_SqlplusLoginThroughSyntheticAuth` drives a real sqlplus login
through it end to end. That test runs in CI: when no sqlplus is on `PATH` it
uses the one bundled in the Oracle container the suite already starts, and
`ORACLE_TEST_REQUIRE_OCI_CLIENT=1` makes a run without any client a failure
rather than a skip — see "Where the OCI client comes from" above. The
byte-level evidence lives alongside it in `upstream_auth_client_wide_test.go`,
against a real capture.

The premise is measured, not assumed. With the wide dispatch disabled so a thin
body goes out on an OCI session, that sqlplus login dies with **ORA-03113**
(end-of-file on communication channel) and never authenticates.

Five things differ between the wide body and the thin one, all measured against
`testdata/sqlplus_cursor_reexec.pcapng` (macOS Instant Client 23.3 → Oracle 23ai
Free) and cross-checked against the DB-bundled 23.26 client:

| # | Delta | Thin | Wide (OCI) |
|---|-------|------|-----------|
| 1 | TNS data flags on the AUTH packet | `0x0000` | `0x2000` |
| 2 | Preamble encoding | compressed integers | pointer runs (`fe ff…`) + 4-byte little-endian fields |
| 3 | Key/value length fields | compressed | 4-byte LE; on the Instant Client a UTF-8 max-expansion **buffer** size (3x the CLR byte length), on the DB-bundled client a plain length |
| 4 | Empty value | CLR `0x00` | zero length field, **no CLR byte at all** |
| 5 | Logon mode | dbbat's own | carries client high bits (`0x40000000` captured in Phase 2) |

Conventions 3 and 4 cannot be derived from first principles, so
`detectWideAuthFraming` reads them off the client's own AUTH packet **for that
same phase** — Phase 2 carries different lead bytes and different logon-mode
bits from Phase 1 — falling back to the Instant Client shape. Only the framing
is borrowed; every value in the body is dbbat's own, the same division of labor
the rewrite path makes.

Which deltas the upstream actually *enforces* was measured the same way, by
breaking one at a time and re-running the login against Oracle 23ai Free:

- **Only the structure (2) is enforced.** It is what separates a readable body
  from ORA-03113.
- Oracle 23ai accepted the login with **thin data flags (1)**, and with **plain
  length fields in place of the 3x buffer sizes (3)** as long as every field
  agreed. The ORA-28041 trap is *mixing* the two conventions inside one body —
  the rewrite path's hazard, see `replaceAuthKVValueWide` — not picking the
  wrong flavor wholesale.
- **(4) is unreachable unless a value is genuinely empty**, which needs a host
  with no name; it is pinned byte-exactly by unit test instead.

All five are reproduced anyway: "this server tolerates it" is a weaker contract
than "this is what the client we are impersonating sends", and that tolerance is
unlikely to be uniform across the Oracle versions and OCI builds dbbat fronts.

Three keys the captured sqlplus sends are deliberately **not** reproduced —
`AUTH_CONNECT_STRING`, `AUTH_LOGICAL_SESSION_ID`, `AUTH_FAILOVER_ID`. All three
are informational, and the last two would have to be invented; the synthetic
body declares what dbbat is, not a fabricated OCI identity. For the same reason
`SESSION_CLIENT_CHARSET` and `SESSION_CLIENT_VERSION` keep the thin path's
values. What wide Phase 2 *does* add over thin is the four keys no thin client
sends (`AUTH_RTT`, `AUTH_CLNT_MEM`, `AUTH_ACL`, `AUTH_FLAGS`) and
`SESSION_CLIENT_LIB_TYPE=2` (OCI) rather than `0`.

Note also what the forced run does **not** exercise: with the rewrite disabled,
`rewriteAuthPhase1Username` / `parseAuthPhase2Header` never execute. Those are
the paths every real login takes, so a change to the preamble readers has to be
proved by the ordinary `make test-e2e-oracle`, and a change to the writers by
the forced one. Neither run substitutes for the other.

### Connectivity check: fast login hides `ORA-01017`

The connectivity check (`internal/proxy/conncheck`) is the one place dbbat logs in to Oracle
as an ordinary client, through `upstream.ConnectOracle` / go-ora, rather than by relaying a
downstream session. Its connect string sets **`FAST LOGIN=FALSE`**, and that is load-bearing.

Oracle 23ai offers a one-round-trip logon ("fast login") that folds the protocol negotiation
into the auth exchange. go-ora enables it by default, and its fast path then reads the
server's reply as a negotiation message *without first checking whether it is a TTC error
(message code 4)*. The server answers a wrong password with a perfectly readable
`ORA-01017`; go-ora rendered it as:

```
message code error: received code 4 and expected code is 1
```

which the classifier can only call `db_handshake_failed` — pointing the admin at the network
when the problem is the credentials. With fast login off the real `ORA-01017` comes back and
the check answers `db_auth_failed`, while an unknown service still yields `ORA-12514` and
stays `db_handshake_failed`. The cost is one extra round trip, on a check that runs when
someone presses "test connection". Pre-23ai servers never offered fast login, so this is a
no-op against them.

### Client compatibility

All four supported client families authenticate + query + capture end-to-end against Oracle
23ai through the proxy — see the table under "Client compatibility on Oracle 23ai" above.
The last holdout, sqlplus / OCI instant client, was fixed by the wide-encoding path plus the
four OCI-only fixes documented there; it no longer depends on OOB / `DISABLE_OOB`. Against
Oracle 19c the historical behavior still applies.

### Per-user O5LOGON salts (any API key works)

The O5LOGON challenge can only carry **one** salt and **one** encrypted server
session key, and both must be committed before the client reveals which API key
it holds. Historically each key had its own random salts, so dbbat picked the
user's first verifier-bearing key and only that key could log in.

Since the per-user-salt scheme, the salts live on the **user**
(`users.protocol_data.oracle.o5logon_user_salt_6949` / `_18453`, generated
lazily at API key creation) and every new key derives its 6949 + 18453
verifiers from them (`OracleAPIKeyData.user_salt = true`; the verifiers stay
per-key, AES-GCM encrypted with AAD bound to the key prefix). The challenge is
built from the most-recently-created user-salt key, and **all** user-salt keys
remain candidates:

- **Phase 2 with `AUTH_PASSWORD`** (go-ora, python-oracledb thin, sqlplus):
  each candidate's view of the combined key is rebuilt by decrypting the
  challenge ciphertext under that candidate's verifier (`CloneForCandidate`),
  `AUTH_PASSWORD` is trial-decrypted, and only a plaintext that passes
  `VerifyAPIKey` authenticates. Works for both 6949 and 18453/customHash.
- **Phase 2 with empty `AUTH_PASSWORD`** (SQLcl / JDBC thin 23c+): the client
  never sends the password text and proves the key with
  `AUTH_PBKDF2_SPEEDY_KEY` instead, as a real server requires. dbbat decrypts it
  under each candidate's combined key and accepts the candidate whose 18453
  verifier equals `SHA-512(speedy key ‖ salt)[:32]`
  (`O5LogonServer.VerifySpeedyKey`). No speedy key, a 6949 challenge, or no
  matching candidate is a failed login. The `AUTH_SVR_RESPONSE` marker is not a
  proof: the client checks it, and a hostile client simply does not.
- **Legacy keys** (created before the scheme, `user_salt` absent): unchanged
  fallback — the first verifier-bearing key is the single candidate, no forced
  rotation. Creating any new key upgrades the user to multi-key login.

## Per-statement time limits

Oracle has **no in-band statement time limit** dbbat can set: a per-statement
cap is a Resource Manager plan, which is DBA territory and not something a proxy
can impose per session, and `CALL_TIMEOUT` is an OCI *client* setting. There is
therefore no layer 1 on this protocol — the dbbat watchdog is the entire
mechanism.

`LimitGuard` trips `ErrStatementTimeout` once the call passes `limit + 2s`. The
clock is armed at each of the four cursor start sites, from the pending query's
`startTime` — which is stamped *after* any approval hold resolved, so a
statement is never charged for the time it waited on a human — and cleared in
`completeQuery`. TTC is request/response on one connection, so there is exactly
one pending call at a time.

### The break/reset cancel is unverified

On a trip dbbat writes a TNS **break marker** followed by a **reset marker** to
the upstream (`buildBreakMarker` / `buildResetMarker`), then waits 150ms before
dropping the sockets so the markers are not RSTed away.

This is **best effort and not yet proven end to end.** The marker exchange is
documented from the *client's* side and dbbat is playing the client here, but
the e2e suite has not shown that a real Oracle server abandons the call on these
two packets alone. Until it does:

- the **socket close** is what the enforcement actually rests on, exactly as it
  was before;
- the markers are what *might* spare the database the rest of the scan;
- neither failing is fatal — a write error is logged at DEBUG and the teardown
  continues.

Treat a green statement-timeout test on Oracle as proving the *session* ended,
not that the server stopped working. Removing this caveat needs a test that
watches `v$session` (or the server's CPU) after the teardown.

## `ssl_mode` on an Oracle row

dbbat does not encrypt the upstream leg of an Oracle session: the proxy relays
the client's own TNS Connect over a plain socket, whatever the row's
`ssl_mode`. The API therefore refuses `require`, `verify-ca` and `verify-full`
on an Oracle row (400); `disable`, `allow`, `prefer` and empty are accepted.
For an encrypted leg, use network encryption on the Oracle server or a tunnel.

A row saved with one of those modes before this rule keeps working. *Test
connection* does honour the mode (go-ora's TLS and certificate verification),
so it adds a warning (`oracle_upstream_not_encrypted`): the check was
encrypted, a real session is not. The server form does not offer an SSL mode
for Oracle rows.
