# SQL Server Proxy — Protocol Notes

DBBat is growing a proxy for Microsoft SQL Server, so that queries against SQL
Server get the same observability, grants, quotas and approval holds as the
PostgreSQL, Oracle, MySQL and MongoDB targets.

The listener defaults to `:1434` (`DBB_LISTEN_MSSQL`; empty disables it). The
`+1` convention the other proxies use — upstream port plus one — works here
because the service that owns 1434 upstream, the SQL Server Browser, is
**UDP-only**; 1434/tcp is free.

> **Status: complete (stages 1–3).** SQL Server is a first-class protocol: a
> client authenticates against dbbat's own users and API keys, dbbat opens its
> own session on the target with the stored credentials, every statement is
> logged and checked against the grant, approval holds fire, and result rows
> and byte counts are accounted for — the same pipeline the PostgreSQL, Oracle,
> MySQL and MongoDB proxies run. The known gaps are listed under
> [What dbbat does not see](#what-dbbat-does-not-see) and
> [What is deliberately unsupported in v1](#what-is-deliberately-unsupported-in-v1).

## Library Choice

No Go library offers a TDS *server*, so the server side is hand-rolled, like the
Oracle and MongoDB proxies.

The **client** side was a real decision, not an assumption.
`github.com/microsoft/go-mssqldb` was read first: every wire-level type in it is
unexported — `tdsSession`, `tdsBuffer`, `writePrelogin`, `readPrelogin`,
`sendLogin`, `connect`, `getTLSConn` — and the only exported surface is the
`database/sql` driver and its `Connector`, which hands back a `driver.Conn` with
no access to the socket or the token stream. A proxy needs a raw authenticated
connection it can relay packets over, so the client half is hand-rolled on the
same codec as the server half (`internal/proxy/mssql/upstream.go`).

`go-mssqldb` therefore stays a **test** dependency only, driving the integration
suite as a genuine third-party client.

## Framing

`internal/proxy/mssql/packet.go`.

Every TDS message is a sequence of packets. Each packet is an 8-byte header
followed by a payload:

| Offset | Size | Field | Notes |
|--------|------|-------|-------|
| 0 | 1 | Type | `0x12` PRELOGIN, `0x10` LOGIN7, `0x01` SQLBatch, `0x03` RPC, `0x04` tabular result, … |
| 1 | 1 | Status | bit `0x01` EOM, `0x02` IGNORE, `0x08` RESETCONNECTION |
| 2 | 2 | Length | header **and** payload, big-endian |
| 4 | 2 | SPID | big-endian |
| 6 | 1 | PacketID | restarts at 1 per message, wraps at 256 |
| 7 | 1 | Window | always 0 |

Two things catch people out:

- **The header is big-endian, everything after it is little-endian.** The
  payload of LOGIN7, the token stream, the lot — all little-endian. Only the
  8-byte header is in network order.
- **A logical message spans packets until one has the EOM bit set.** The codec
  reassembles them, checks that every packet of a message agrees on its type,
  and caps the reassembled size (16 MiB) so a peer that never sets EOM cannot
  make the proxy allocate without bound.

The packet size starts at 4096 and is what LOGIN7 asks for thereafter, clamped
to [512, 32767]. PRELOGIN and the TLS handshake always run at 4096.

## PRELOGIN and the encapsulated TLS handshake

`internal/proxy/mssql/prelogin.go`, `internal/proxy/mssql/tlsconn.go`.

PRELOGIN (`0x12`) carries an option table — 5-byte entries of
`token / offset(BE16) / length(BE16)`, terminated by `0xFF`, followed by the
blobs those entries point at. dbbat parses VERSION, ENCRYPTION, INSTOPT,
THREADID, MARS, TRACEID, FEDAUTHREQUIRED and NONCEOPT, and answers with
VERSION, ENCRYPTION, INSTOPT (`0x00` = instance accepted), an empty THREADID
and MARS (`0x00` = refused). FEDAUTHREQUIRED and TRACEID are echoed only when
the client offered them — an unsolicited option upsets some drivers.

**The PRELOGIN response goes out as a Tabular Result (`0x04`) packet, not a
PRELOGIN (`0x12`) one.** The option-list *payload* is the same shape, but the
packet type is not symmetric, and clients enforce it: `go-mssqldb` rejects
anything else with `invalid respones, expected packet type 4`. The TLS
handshake packets that follow revert to `0x12` in both directions. This was
found by pointing a real driver at the proxy, which is exactly why the
integration suite drives one.

### The part that makes TDS different

**The TLS handshake rides inside PRELOGIN-typed TDS packets, and the stream
switches to raw TLS framing the moment the handshake completes.** None of the
other four proxies do this: MySQL and PostgreSQL upgrade on a clean byte
boundary, and MongoDB is TLS-from-byte-zero.

`handshakeConn` is the `net.Conn` handed to `crypto/tls`. It has three states:

```
framed      — reads/writes wrapped in PRELOGIN packets     (the handshake)
passthrough — reads/writes straight to the socket          (TLS records)
reverted    — reads/writes straight to the socket, no TLS  (ENCRYPT_OFF, post-login)
```

The one rule that matters: **an open outbound packet is finished (with EOM)
before any read.** A TLS flight is exactly "everything written since the last
read"; `crypto/tls` never says where a flight ends, but it does say when it
wants to read one back, which is the same boundary. Getting this wrong means
the peer waits forever for a packet sitting in a buffer — an opaque client
hang, not an error. `deactivate()` also flushes anything still pending, so a
handshake whose last action is a write cannot deadlock either.

The read side has the mirror-image rule: **the first byte of every inbound
flight is sniffed before it is parsed**, so a peer that stops encapsulating
first is followed rather than mis-parsed. That is what makes TLS 1.3 possible
at all — see [TLS version](#tls-version).

### Encryption negotiation

The full matrix, applied to the client's ENCRYPTION byte:

| Client | TLS disabled on the listener | TLS available |
|--------|------------------------------|---------------|
| `ENCRYPT_OFF` (0) | answer `NOT_SUP`, cleartext | answer `OFF`, **login packet only** |
| `ENCRYPT_ON` (1) | answer `NOT_SUP`, **refuse** | answer `ON`, whole session |
| `ENCRYPT_REQ` (3) | answer `NOT_SUP`, **refuse** | answer `REQ`, whole session |
| `ENCRYPT_NOT_SUP` (2) | answer `NOT_SUP`, cleartext | answer `NOT_SUP`, cleartext |

The `ENCRYPT_OFF` row is the one that surprises everyone: **a client connecting
with `Encrypt=no` still performs a complete TLS handshake.** TLS then covers
the LOGIN7 packet and nothing else — both ends drop back to cleartext TDS as
soon as the login packet is through. dbbat implements that revert
(`revertibleConn`), so `Encrypt=no` clients see exactly what they would from a
real SQL Server.

A refusal is always reported *after* the PRELOGIN response, so the client
learns why rather than watching the socket drop.

### TLS version

The client leg defaults to **TLS 1.2** and can be raised to **1.3** with
`DBB_MSSQL_TLS_MAX_VERSION=1.3`. The floor is 1.2 either way. Anything other
than `1.2` or `1.3` fails the process at startup rather than falling back
silently — a deployment that asked for a TLS policy and quietly got another one
is exactly what nobody notices.

The default is 1.2 because of the encapsulation, not because 1.3 is
uninteresting. Under 1.2 each side's handshake ends on a *read*, which puts the
framed→raw switch on the same byte for both peers. Under 1.3 the client's
handshake ends on a *write*, so a driver has to decide for itself whether that
last CCS+Finished flight is still inside a PRELOGIN packet — and the classic
symptom of guessing wrong is a hang, not an error.

Two things make 1.3 work:

- **The read side sniffs.** While framed, `handshakeConn` peeks the first byte
  of every inbound flight. TDS packet types and TLS content types do not
  overlap — during the handshake the only legal packet type is PRELOGIN
  (`0x12`), while a TLS record starts `0x14`–`0x17` — so one byte says which it
  is, with no ambiguity to trade off. A client that stops encapsulating before
  dbbat does is *followed* into pass-through, the sniffed byte served first,
  rather than being parsed as a desynchronised TDS stream.
- **Session tickets are off at 1.3.** The Go server emits `NewSessionTicket`
  after its own Finished and *before* it reads the client's, so at 1.3 the
  tickets ride in the same encapsulated flight — and the client's handshake
  returns as soon as it has processed Finished. A client that reads exactly
  what it needs (rather than over-reading, as `crypto/tls` happens to) is then
  left with ticket bytes stranded in a PRELOGIN message it will never look at
  again, corrupting the stream a few reads later. Turning tickets off costs a
  resumption that TDS — one handshake per connection — barely benefits from.
  Only clients that advertise `psk_key_exchange_modes` provoke this, which is
  every OpenSSL and SChannel client, so it is not hypothetical.

**Verified against `go-mssqldb` only.** The integration suite drives a real
driver through a 1.3 handshake with `tlsmin=1.3` (so a proxy that served 1.2
would fail rather than pass quietly), in both `ENCRYPT_ON` and `ENCRYPT_OFF`.
The **Microsoft ODBC and JDBC drivers have not been tested at 1.3** — they were
not available to the work that added this — which is why 1.3 is opt-in rather
than the default. If you enable it, test your own driver first; a mismatch will
present as a client that connects and then hangs.

The **upstream** leg stays pinned at 1.2 regardless. There dbbat is the TLS
client, so it would be dbbat guessing what a server it does not control expects
of the final flight.

`DBB_MSSQL_TLS_DISABLE`, `DBB_MSSQL_TLS_CERT_FILE` and `DBB_MSSQL_TLS_KEY_FILE`
mirror `DBB_PG_TLS_*`, `DBB_MYSQL_TLS_*` and `DBB_MONGO_TLS_*`, including the
self-signed certificate generated at startup when no files are given.
`DBB_MSSQL_TLS_MAX_VERSION` has no counterpart on the other proxies: they
upgrade on a clean byte boundary and have nothing to decide.

## LOGIN7

`internal/proxy/mssql/login7.go`.

LOGIN7 (`0x10`) is a 94-byte fixed header followed by the blobs its
offset/length table points at:

- 36 bytes of scalars (declared length, TDS version, packet size, client
  program version, PID, connection id, four flag bytes, timezone, LCID);
- nine `offset/length` pairs at bytes 36–71 — host name, user name, password,
  app name, server name, extension, client library, language, database;
- a 6-byte client id (MAC address) at 72–77;
- three more pairs at 78–93 — SSPI, attached DB file, change password.

The lengths are **character** counts for the UCS-2LE fields and **byte** counts
for the extension and SSPI blobs. Mixing the two up is the classic LOGIN7 bug.

`FEATUREEXT` is not a blob in the table: when `OptionFlags3 & 0x10` is set, the
extension pair points at a DWORD which itself holds the offset of a block at
the end of the payload. The block is a run of `{feature id, length(DWORD),
data}` entries closed by `0xFF` — the same shape as the `FEATUREEXTACK` the
server answers with. dbbat carries the block through byte for byte so a
re-serialized login does not silently lose features (UTF-8 support, column
encryption, session recovery) the client asked for, and reads it only far
enough to refuse `FEDAUTH` (see [what is deliberately
unsupported](#what-is-deliberately-unsupported-in-v1)).

### Password obfuscation

The password field is scrambled, not encrypted: each UCS-2LE byte has its
nibbles swapped and is then XORed with `0xA5`. It offers no protection at all —
it exists only so a password is not literally legible in a packet capture. Note
it is **not** an involution: applying the transform twice gives `b ^ 0xFF`, so
scramble and descramble are separate functions.

**The descrambled password is never logged, at any level.** `Login7.String()`
omits it, nothing formats the struct with `%v`, and a test asserts it.

`serialize()` rebuilds a wire-identical payload from the parsed struct. The
upstream leg uses it to replace the client's credentials with the stored ones
and replay the login — see below.

## Client authentication

`internal/proxy/mssql/auth.go`.

**SQL authentication only.** The username and password come out of LOGIN7 and go
through the same path every other proxy uses: an Argon2id check against the
dbbat user (via `internal/cache`, so a hot reconnect loop does not re-derive the
hash every time), or a `dbb_` API key in the password slot.

The **database** field of LOGIN7 names the **dbbat entry**, not a database on the
target — the same convention as the other four proxies. The real database name
comes from the server row. A row whose protocol is not `mssql` is refused, so a
name collision cannot be used to reach a PostgreSQL entry through the TDS
listener. The user must also hold a live grant on that entry.

Every refusal is a proper TDS `ERROR` + `DONE` stream, so a driver surfaces the
reason instead of a dropped socket:

| Cause | Number | What the client is told |
|-------|--------|-------------------------|
| Unknown user, wrong password, unknown/foreign API key | 18456 | `Login failed for user '<name>'.` — **identical wording for all of them** |
| No database named in the login | 4060 | connect with the name of a dbbat entry |
| No such entry, or an entry on another protocol | 4060 | the Database is the dbbat entry's name |
| No active grant | 4060 | request access in the dbbat UI |
| Upstream connect failed | 50000 | the proxy authenticated you; the target is the problem |

The text is derived from the *class* of failure only, never from the underlying
error, so store errors, upstream hostnames and driver internals never cross the
client leg.

### Login throttle

Password logins share the REST API's login throttle and its counters: after
three failures from one address the address is refused, before the password is
checked, with the ordinary authentication error, for an escalating delay (5 s up
to 5 min); a username that reaches 100 failures in an hour, from all addresses,
is audited as `auth.failure_ceiling` with `"listener": "mssql"`. API keys are not
throttled. The backoff is keyed on the TCP peer address: behind a TCP load
balancer (no PROXY protocol support) every client shares the balancer's address.
See the security page of the website docs (Database listeners).

## The upstream leg

`internal/proxy/mssql/upstream.go`, with the `ssl_mode` policy in
`internal/proxy/upstream/mssql.go`.

dbbat opens its **own** TDS session on the target: PRELOGIN, optionally the
encapsulated TLS handshake, then a LOGIN7 built from the *client's* login with
the credentials swapped for the stored (decrypted) ones.

Replaying the client's own login is deliberate. Everything that decides the
*shape* of the token stream coming back — TDS version, packet size, option
flags, collation, the `FEATUREEXT` block — is kept, because dbbat forwards that
response to the client untouched; negotiating anything different upstream would
hand the client a stream it did not ask for. The host name and client id are
kept too, so `sys.dm_exec_sessions` shows the real originating machine. What is
dropped: integrated security and any SSPI blob, a `FEATUREEXT` block that asks
for federated auth or that does not decode (already refused on the client leg —
dropped here as belt and braces), a password change, and an attached database
file. `AppName` becomes `dbbat/<version> @<user> for <the
client's own app name>`.

The client's login response is the upstream's own `LOGINACK` / `ENVCHANGE` /
`INFO` / `DONE` stream, relayed verbatim — the client sees the real server it is
talking to, not something dbbat invented.

### ssl_mode on the upstream leg

The two legs negotiate encryption **independently**: a plaintext client can sit
in front of an encrypted upstream and vice versa. The upstream side reads the
same `Plan` every other protocol reads (`upstream.PlanFor`), mapped onto a
PRELOGIN `ENCRYPTION` offer:

| Attempt | Offered | Accepted answers |
|---------|---------|------------------|
| encrypted | `ENCRYPT_ON` | `ON`, `REQ` |
| plaintext | `ENCRYPT_NOT_SUP` | `NOT_SUP` |

`ENCRYPT_OFF` is never offered upstream: it encrypts the login packet and then
reverts, which is neither of the two outcomes `upstream_tls` can honestly
report. The check is strict in both directions — under `require` a server that
will not encrypt is a failure, and under `disable` a server that insists on
encrypting is one too.

TDS settles encryption in PRELOGIN before a byte of login is sent, so an
opportunistic mode (`prefer`, `allow`) redials rather than renegotiating. Only a
transport problem — an encryption mismatch or a failed TLS handshake — allows
the next attempt; a **rejected login ends the chain**, because retrying a
refused password over a different transport would be a downgrade triggered by
the wrong signal.

The outcome lands on the connection row's `upstream_tls`, so the connections UI
reports SQL Server sessions like every other protocol.

`internal/proxy/conncheck` runs this exact connector (`mssql.ConnectUpstream`)
as its SQL Server probe, so a green connectivity check means the code path a
real session takes got in. Like MongoDB's, the connector lives in the protocol
package rather than in `internal/proxy/upstream`, because it is built on this
package's codec and `upstream` must not import a protocol package.

## The relay

`internal/proxy/mssql/relay.go`.

Once both legs are up, the two directions run as **independent pumps** rather
than a request/response loop. That is what makes `ATTENTION` (`0x06`) work: a
client cancelling a query sends it while the response is still streaming, and a
lock-step relay would not read it until the response it is meant to interrupt
had finished.

The two directions are deliberately asymmetric:

- **client → upstream**: whole logical messages. Interception has to happen
  here, and a hook that saw packet fragments could be evaded by splitting a
  statement across a packet boundary. The 16 MB reassembly cap bounds the cost.
- **upstream → client**: one packet at a time. A result set is a *single*
  logical TDS message and can be arbitrarily large; reassembling it would blow
  that cap and make the proxy buffer a whole result before the client sees its
  first row.

The client leg is split once more: **reading it is a goroutine of its own**,
separate from the pump that intercepts and forwards. `readClientMessages` lifts
complete messages off the codec and hands them over a small bounded channel
(`clientReadAhead`).

That split is not decoration — it is what makes a cancel work during an approval
hold. The forward pump is blocked on a human for the whole duration of a hold;
the reader is not, so it sees the `ATTENTION` the driver sends when its context
is cancelled and ends the hold there and then. It reads *decrypted* TDS, since
it sits on the session codec rather than on the socket, so the cancel is honored
on an encrypted client leg too. The channel is bounded because a parked session
must not let a pipelining client make the proxy allocate without limit; a client
that fills it simply stops being read.

**Requests are serialized at the proxy.** TDS without MARS is request/response,
but nothing stops a client from sending its next request before the previous
response has arrived. The response accounting keeps a single in-flight
statement, so the forward pump does not intercept or forward a request until the
upstream has answered the previous one (its response EOM), nor until an
`ATTENTION` it forwarded has been acknowledged with a `DONE_ATTN`. Otherwise a
second request would overwrite the first, whose response would be logged under
the second statement's text while the second went unlogged. `ATTENTION` itself
is never held back: it is the cancel for the request in flight, so the pump
forwards it at once, ahead of any request queued behind it.

The same goroutine is why this proxy has no `shared.WatchedConn` underneath its
client socket, unlike the other four: the socket is being read at all times, so
a FIN is noticed the moment it lands.

Each codec ends up with one reader and one writer in different goroutines, which
is safe because its read and write paths share no mutable state.

`RESETCONNECTION` (status bit `0x08`, and its `SKIPTRAN` variant) is carried
through onto the forwarded message. A connection pool sets it on the first
packet of a reused connection to ask for a clean session; dropping it would
leave the upstream carrying the previous logical session's temp tables and SET
options — state the same client would not see connecting directly.

The two pumps call one hook each — `clientMessageHook` for interception,
`serverPacketHook` for result accounting. The request hook returns the payload
to forward; **a nil return means the hook answered the client itself**, which is
how a blocked statement never reaches the upstream. ATTENTION is a message with
*no payload at all*, so a hook must hand back a non-nil empty slice for it —
returning its own argument would silently swallow every client cancellation.

Because a refusal is written on the *client* codec from the request pump, while
the response pump is also writing there, the session serializes client writes
behind one mutex. `packetRW` is explicitly not safe for concurrent use: its
outbound packet id is shared state.

## Query interception

`internal/proxy/mssql/intercept.go`, `internal/proxy/mssql/rpc.go`.

Every complete client message is classified before anything is forwarded. The
request pump hands the hook **whole logical messages**, not packets, so a
statement split across a packet boundary cannot slip past.

| TDS message | Treatment |
|-------------|-----------|
| `SQLBatch` (`0x01`) | statement decoded from UCS-2LE, logged, **enforced** |
| `RPC` (`0x03`) | every request in the batch parsed; statement text extracted, logged, **enforced** |
| `BulkLoadBCP` (`0x07`) | refused under `read_only` or `block_copy` |
| `Attention` (`0x06`) | relayed untouched — **unless** a statement is parked on an approval hold, which it then cancels |
| `TransactionManager` (`0x0E`) | relayed untouched |
| anything else | relayed untouched |

The enforcement order is the one every other proxy uses: revocation → quotas →
the grant's static controls (`read_only`, `block_ddl`, `block_copy`,
password-change) → the approval gate. Only a statement that clears all four
reaches the upstream. The database-switch refusal rides in the same pass as the
static controls but is **not** one of them — see below.

A refusal is answered as an `ERROR` (number 50000, class 16) followed by a
`DONE` with `DONE_ERROR` — the shape a real SQL Server statement error takes, so
the driver raises an ordinary SQL error and the connection stays usable for the
next statement.

### SQLBatch is UCS-2, not UTF-8

The statement text in a SQLBatch is UCS-2LE, behind an `ALL_HEADERS` block.
Reading those bytes as text would mangle every non-ASCII identifier, and — the
part that matters — could let a crafted statement slip past a pattern-based
control, which is a security control and not a display concern. The decode is
round-tripped in tests over accented, Cyrillic, Greek and surrogate-pair SQL.

`ALL_HEADERS` is validated, and a block that does not validate **refuses the
message** rather than being skipped. That is a security property, not tidiness:
skipping it would decode the header bytes as part of the statement, and every
grant control dbbat applies is prefix-based (`strings.HasPrefix(upper,
"DELETE")` and friends). A garbage prefix therefore turns `DELETE FROM t` into
something `read_only` no longer matches, while the upstream may still recognize
the statement. `ALL_HEADERS` is mandatory from TDS 7.2 and the proxy's floor is
7.4, so a client that omits or mangles it is a red flag, not a compatibility
case — refusing costs nothing.

### How a batch is normalized

Every text check (`read_only`, `block_ddl`, `block_copy`, the database-switch
guard, approval patterns) runs against a scratch copy of the batch with its
comments replaced by a space; the batch relayed upstream is never rewritten.
The copy is built by a lexer that reads T-SQL the way SQL Server does
(`shared.SyntaxMSSQL`):

- block comments nest: `/* a /* b */ c */` is one comment;
- bracketed identifiers (`[a]]b]`) are opaque, like `'…'` literals and
  `"…"` identifiers, so a `--` or `/*` inside one is not a comment;
- a `--` comment ends at a line feed. A bare carriage return inside one (not
  part of a `\r\n`) is **ambiguous**, and not guessed at.

dbbat fails closed on a batch this lexer cannot read with one meaning: a
literal, bracketed identifier or nested comment left open
(`ErrStatementNotFullyRead`), or the ambiguous carriage return
(`ErrStatementAmbiguous`). Under a grant carrying `read_only`, `block_ddl`,
`block_copy` or an approval pattern it is refused with that error; under any
grant the database-switch guard cannot rule a `USE` out of it and refuses it
too (`ErrDatabaseSwitchBlocked`).

### RPC is enforced, not log-only

**This is the owner's binding decision, and it is a security property.**
`read_only` and `block_ddl` are access controls; a log-only RPC path would let
any client bypass them by wrapping a write in `sp_executesql`. There is an
integration test that issues the identical `DELETE` twice — once as a plain
`SQLBatch`, once through `sp_executesql` — and asserts both are refused.

Enforcement runs on the **statement template**. Parameter values are decoded and
captured for the query row, but they are not what the controls match, which is
the right granularity: `read_only` is about what the statement *does*.

SQL Server accepts these system procedures both positionally and by name, so
dbbat enforces on **every candidate**: the documented positional slot, plus any
parameter explicitly named `@stmt` / `@statement` / `@tsql` / `@rpccall`. A
client that could get dbbat to validate one parameter while the server ran
another would have a `read_only` bypass; a normal driver call sends the
statement unnamed and positional, so there is exactly one candidate and nothing
changes.

dbbat parses both RPC forms — a procedure name, and the well-known
procedure-id shorthand every driver actually uses — plus multi-call batches
separated by a batch flag.

**A well-known procedure is read the same whichever way it is named.** Drivers
send these by id, but a call that names one in full — `sp_executesql`,
`sys.sp_executesql`, `[sys].[SP_EXECUTESQL]`, even `otherdb.sys.sp_executesql` —
is resolved onto the same id (case folded, schema/database prefix and delimiters
dropped, `rpc.go` `wellKnownProcIDByName`) and classified, enforced and logged
exactly like the id form; the name is kept as sent. Before that, such a call
went down the stored-procedure path, which forwarded its statement unread —
`USE otherdb` included — under a full-write grant. A SQL-carrying form whose
statement dbbat cannot read (absent, NULL, not a text type) is refused under
**every** grant (`ErrUncheckableSQLProcedure`; `ErrOpaqueProcedureBlocked` under
a restrictive one), because a statement it cannot read is one it cannot check
for a database switch. Any other procedure called by name is an opaque stored
procedure and fails closed under a restrictive grant only. The forms that carry
SQL, and where:

| Form | id | Statement parameter |
|------|----|---------------------|
| `sp_executesql` | 10 | 0 (`@stmt`) |
| `sp_prepare` | 11 | 2 |
| `sp_prepexec` | 13 | 2 |
| `sp_cursorprepare` | 3 | 2 |
| `sp_cursoropen` | 2 | 1 |
| `sp_cursorprepexec` | 5 | 3 |
| `sp_prepexecrpc` | 14 | 1 |

### Prepared statements, and where dbbat fails closed

`sp_execute` (handle at parameter 0) and `sp_cursorexecute` (handle at parameter
0, the cursor OUT at 1) carry a **handle**, not SQL. dbbat resolves them: the
response accountant reads the `RETURNVALUE` token a prepare answers with and
remembers that handle against the statement text that was already validated, so
an execute is checked against the SQL it actually runs. The map is per session
and bounded — no handle enters it that dbbat did not watch being prepared.

A resolved execute is also **logged and pattern-matched as the statement it
runs**, not as `EXEC sp_execute 41`. That is what the MySQL proxy does for
`COM_STMT_EXECUTE`, and it is load-bearing: approval patterns match the logged
text, so recording the handle would make the four-eyes rule silently stop
applying the moment a client used prepared statements. Releasing a handle
(`sp_unprepare`) is *not* logged as its statement — it is not running it again.

Four cases cannot be resolved, and all four **fail closed whenever the grant
restricts anything** (`read_only`, `block_ddl` or `block_copy`) — and are
forwarded when it restricts nothing, because then there is nothing to fail
closed about:

- **An unknown handle.** A handle dbbat never saw prepared on this session names
  a statement it cannot see. (`ErrUnknownPreparedStatement`)
- **A stored procedure called by name.** `EXEC dbo.Something` is opaque: dbbat
  cannot see the body, so it cannot prove the procedure respects the
  restriction. (`ErrOpaqueProcedureBlocked`)
- **A positioned write through a cursor.** `sp_cursor` (procedure id 1) is
  not bookkeeping: its `@optype` (parameter 1, or named `@optype`) can ask for
  a positioned `UPDATE` (`0x01`), `DELETE` (`0x02`) or `INSERT` (`0x04`) on the
  cursor's base table, with the new values as parameters. The statement dbbat
  checked when the cursor was opened is its `SELECT`, which passes `read_only`,
  so the write is refused when any of those bits is set — combined with flags
  or not — and when the optype cannot be read as an integer (absent, NULL, or
  sent as another type). `REFRESH`, `LOCK`, `SETPOSITION` and `ABSOLUTE` go
  through. (`ErrCursorWriteBlocked`)
- **A request that will not parse.** An unparseable SQLBatch or RPC — including
  one whose `ALL_HEADERS` block does not validate — is refused rather than
  relayed, because it is one dbbat cannot enforce a grant on.
  (`ErrMalformedRequest`) Unlike the three above, this one fails closed under
  *every* grant, restrictive or not.

Cursor bookkeeping that carries neither a statement nor a decision —
`sp_cursorfetch`, `sp_cursoroption`, `sp_cursorclose`, `sp_cursorunprepare`,
`sp_unprepare` — is allowed under a restrictive grant: the statement it acts on
was checked when it was prepared or opened.

### `block_copy` on SQL Server

`block_copy` is PostgreSQL's `COPY` control. Its SQL Server analogue is bulk
copy, so it matches `BULK INSERT`, `INSERT BULK` and `OPENROWSET(BULK …)`. The
`INSERT BULK` statement is the primary gate — a bulk-copy client announces it as
an ordinary SQLBatch — and the `BulkLoadBCP` (`0x07`) message that streams the
rows is refused as well, so no ordering trick delivers rows to the upstream. An
allowed bulk-load message still goes through the pipeline: the rows carry no
statement to check, but they do consume the grant's quota and belong in the
audit trail.

### Password changes are refused whatever the grant

Every dbbat session to a server logs in as one shared upstream login, so a
proxied user who changes its password (with `ALTER ANY LOGIN`, which a shared
admin-ish login often has) breaks dbbat's stored credential and every other
user's next connection fails. `shared.ValidateMSSQLBatch` therefore refuses,
under **every** grant, full write included, with
`shared.ErrPasswordChangeBlocked`, any statement of the batch that is
`ALTER LOGIN … WITH … PASSWORD`, `CREATE LOGIN … WITH PASSWORD`, or the
contained-database `ALTER USER … WITH PASSWORD` / `CREATE USER … WITH PASSWORD`.
The scan is the one the write/DDL keywords use: literals, quoted and bracketed
identifiers, variables and `OLD_PASSWORD` are stepped over, and it runs on every
dynamic payload the batch or an `sp_executesql` RPC carries. A bare `password`
after an `ALTER LOGIN` / `ALTER USER` with no `;` between them is refused too,
since T-SQL needs no separator: that fails closed. `ALTER LOGIN l DISABLE` is
left to the grant controls (refused under `read_only` and `block_ddl`, allowed
under full write). The LOGIN7 change-password field is refused at login
(`Login7.Validate`). Not covered: the deprecated `sp_password` procedure.

### `BACKUP` and `RESTORE` are refused whatever the grant

`RESTORE DATABASE … WITH REPLACE` swaps out the database a grant is scoped to,
and `BACKUP DATABASE … TO DISK/URL` copies a whole database (any database of
the instance, by name, with no `USE` for the switch guard to see) to a place the
server writes to: the data never crosses dbbat, so no byte quota counts it and
nothing captures it. `shared.ValidateMSSQLBatch` therefore refuses both keywords
anywhere in the batch under **every** grant, full write included, with
`shared.ErrMSSQLPatternBlocked` (the `mssqlBlockedPatterns` list, SQL Server's
counterpart of Oracle's and MySQL's always-blocked lists). It is the
write/DDL keyword scan, so literals, comments, bracketed identifiers and
variables naming them stay reads, and it runs on every dynamic payload
(`EXEC('BACKUP …')`, `sp_executesql N'RESTORE …'`). Unlike the grant controls it
does not fail closed on a literal left open: under a full-write grant that is the
server's syntax error to report. Both keywords are also in the `read_only` list,
and `RESTORE` in the `block_ddl` one.

"Whatever the grant" covers every statement dbbat can read. A `BACKUP` built at
run time (`EXEC(@v)`) is opaque, and under full write it is forwarded: see "The
always-blocked list and SQL built at run time" below for the
`block_opaque_dynamic_sql` control and the upstream privilege that close it.

### `SHUTDOWN`, `RECONFIGURE` and administrative `DBCC`

Every dbbat session shares the server's upstream login, and when that login
holds server-level permissions (`sysadmin`, `serveradmin`) the instance verbs
act on the whole instance, not on the database a grant is scoped to.
`shared.ValidateMSSQLBatch` therefore refuses:

- `SHUTDOWN` (with or without `WITH NOWAIT`) and `RECONFIGURE` (with or without
  `WITH OVERRIDE`) under **every** grant, full write included, with
  `shared.ErrMSSQLPatternBlocked` (`mssqlBlockedStatements`);
- `DBCC` under `read_only` (`ErrReadOnlyViolation`) and `block_ddl`
  (`ErrDDLBlocked`), except the subcommands that only read: `SHOW_STATISTICS`,
  `USEROPTIONS`, `SQLPERF`, `INPUTBUFFER` and `OPENTRAN`. `SQLPERF` with a
  `CLEAR` argument (`DBCC SQLPERF('sys.dm_os_wait_stats', CLEAR)`) resets
  instance-wide statistics and is refused like an administrative `DBCC`. Full
  write allows every `DBCC`.

The verbs only count where a statement starts (`mssqlAtStatementStart`), so a
column, alias or table named `shutdown` stays a read. T-SQL needs no separator,
so "where a statement starts" is decided the other way round: a verb is *not* a
statement start only behind an operator, a `,`, a `(` or a word that expects an
operand or a name (`SELECT`, `AS`, `FROM`, `WHERE`, `AND`, `SET`, `EXEC`, …).
Anywhere else it counts, which fails closed: `SELECT 1 shutdown` is refused, as
SQL Server (where the three verbs are reserved) reads it as two statements.
`SHUTDOWN` and `RECONFIGURE` also count right behind `AS`: that `AS` closes the
header of a stored program (`CREATE PROCEDURE p AS SHUTDOWN`, `CREATE TRIGGER tr
ON DATABASE FOR CREATE_TABLE AS RECONFIGURE`), whose body a later `EXEC p` or the
event runs. Both words are reserved, so `SELECT a AS shutdown` is not valid
T-SQL anyway (`AS [shutdown]` stays allowed). Literals, comments, bracketed identifiers, variables and qualified names are
stepped over, and the check runs on every dynamic payload (`EXEC('SHUTDOWN')`,
`sp_executesql N'DBCC …'`).

### `USE <db>`, and what is deliberately not enforced next to it

TDS pins nothing. The LOGIN7 database field sets the session's *initial* context,
and `buildUpstreamLogin` rewrites it with the server row's `DatabaseName` — but
nothing stops a later batch from moving elsewhere. Since `queries`
carries no database column of its own, a session that switched would have every
subsequent statement recorded against the database its grant *does* cover.

`session.checkDatabaseSwitch` therefore refuses a `USE` naming anything but the
session's own database, alongside `ValidateQuery` and on every statement in
`statement.enforce` — so `sp_executesql N'USE otherdb'` and a resolved prepared
handle are refused exactly like a plain SQLBatch. The refusal is **independent of
the grant's controls**: a full-write grant on one database is not a grant on
another, the same reasoning behind Oracle's `ALTER SESSION SET CONTAINER` block.
It is answered as the ordinary statement refusal (`ERROR` 50000, class 16, then
`DONE_ERROR`), so the driver raises a normal SQL error and the connection stays
usable.

Two spellings used to reach the upstream unread under a full-write grant, and
are now covered: `sp_executesql` sent as an RPC **by name** (resolved onto its
id, see "RPC is enforced, not log-only"), and `EXEC [sp_executesql] N'…'` — the
procedure named behind a delimiter, which the dynamic-SQL scan cannot unwrap and
reports as opaque. That second form is refused under every grant
(`ErrUncheckableSQLProcedure`, flagged by `DynamicSQL.DelimitedSQLProcedure`);
write the name plainly and the statement is read and checked like any other.
`EXEC sp_executesql @sql` and `EXEC(@sql)` keep their run-time-SQL status (see
below): refusing them under full write would break the DBA scripts written that
way, and the backstop below covers what they could do.

**The backstop: the upstream's own `ENVCHANGE`.** Whatever spelling moved the
session, SQL Server reports the move in a database `ENVCHANGE` token. The result
accountant reads every one in a response (`checkEnvChange`), and one naming
anything but the session's database — the dbbat entry's name, the real database
name, or the database the login landed on (what `sp_reset_connection` moves a
pooled session back to) — ends the session with termination reason
`database_switched`, before the packet carrying it is forwarded. The in-flight
statement is completed with `database_switched: switched to <db>, session
terminated by dbbat`, the audit trail gets its `connection.terminated` entry and
Slack is told (`DBB_SLACK_NOTIFY_TERMINATIONS`). It is the only check that does
not depend on spelling. Its one blind spot is a response the accountant lost
track of (a single row over 8 MiB, an unknown token): the walk stops for the rest
of that message, so an `ENVCHANGE` after that point in the same message is not
seen.

`USE <this session's database>` is allowed, under the dbbat entry's name or the
real one, folding case — SQL Server's own database names are case-insensitive
under the default collation, so an exact match would refuse a driver re-stating
its own database in another casing.

The scan (`shared.MSSQLUseTargets`) walks the **whole batch**, not just its
leading statement, because a T-SQL batch is genuinely multi-statement and needs
no separator: `SELECT 1` ⏎ `USE otherdb` is one ordinary batch, and an anchored
check would be a fig leaf. Scanning for a keyword mid-statement is only safe
because the scan steps over string literals and quoted identifiers whole
(`INSERT INTO t VALUES ('USE otherdb')` names no database) and because `USE` is
reserved in T-SQL, so it cannot appear as a bare column or alias. The two
constructs that spell it without switching anything — `OPTION (USE PLAN …)` and
`OPTION (USE HINT (…))` — are skipped by name. A `USE` whose target dbbat cannot
read is refused, not forwarded.

### Dynamic SQL, and how far the checks reach into it

`EXEC('<statement>')` runs the literal's contents as a batch of its own. That
breaks the invariant everything above rests on — that no statement begins inside
a string literal — and it broke it for *every* control, not just the switch
refusal: `EXEC('DELETE FROM t')` starts with `EXEC`, so the prefix-shaped
classifiers behind `read_only` and `block_ddl` saw no write at all.

`session.validateStatement` therefore unwraps the decidable forms and runs the
**same** checks over the inner statement that the outer batch gets — a second,
laxer rule set for dynamic SQL would turn every control into a suggestion:

| Form | Treatment |
|------|-----------|
| `EXEC('…')`, `EXECUTE('…')`, incl. `N'…'`, `EXEC (` with a space, `''` doubling | statement text extracted and checked |
| an all-literal concatenation — `EXEC('DELETE ' + 'FROM t')`, `@stmt = N'DROP ' + N'TABLE Foo'` | operands folded, then the joined text is checked |
| `sp_executesql` sent as **batch text** (`EXEC [sys.]sp_executesql …`), statement passed **positionally** — `N'…'` first | same |
| …statement passed **by name** — `@stmt` / `@statement` / `@tsql` / `@rpccall`, in any argument order | same |
| the rest of the SQL-carrying family as batch text — `sp_prepare`, `sp_prepexec`, `sp_cursorprepare`, `sp_cursoropen`, `sp_cursorprepexec`, `sp_prepexecrpc` — whose statement sits at a **positional index** rather than first | same |
| `sp_executesql` and the family sent as an **RPC** | already enforced, unchanged — see "RPC is enforced, not log-only" |
| dynamic SQL nested inside dynamic SQL | **refused** (`shared.ErrDynamicSQLNotCheckable`) rather than unwrapped further |
| a statement argument that cannot be located at all | **refused**, same error |
| `EXEC [sp_executesql] N'…'`, `EXEC "sys"."sp_executesql" …` — a SQL-carrying procedure named behind a delimiter | **refused under every grant** (`ErrUncheckableSQLProcedure`; `ErrDynamicSQLOpaque` under `read_only`/`block_ddl`/`block_opaque_dynamic_sql`) — see "`USE <db>`" above |
| `EXEC(@sql)`, `EXEC sp_executesql @sql`, `@stmt = @sql`, `EXEC('USE ' + @db)`, `EXEC sp_prepare @h OUT, NULL, @sql, 1` | **refused under `read_only`/`block_ddl`/`block_opaque_dynamic_sql` only** (`shared.ErrDynamicSQLOpaque`) — see below |
| `EXEC dbo.some_proc`, `EXEC dbo.p @a = 1` | an ordinary procedure call, not dynamic SQL: opaque, and failed closed under a restrictive grant (`ErrOpaqueProcedureBlocked`) on both the RPC and the SQLBatch path, including `EXEC sp_cursor …` written as batch text and a call inside an `sp_executesql` payload. `EXEC sp_executesql …` and the other SQL-carrying procedures are checked on their statement instead |
| `EXEC(…) AT <linked_server>` | **out of scope and unenforced** — see below |

Which parameter names can carry the statement is **one list**
(`shared.IsMSSQLStatementParamName`), shared with the RPC path, and *where* a
positional call puts it is **one table** (`shared.MSSQLStatementParamIndex`),
likewise. Both were briefly per-path, and both times the copy that did not know
something was a bypass:

- T-SQL passes any procedure's arguments by name in any order, so
  `EXEC sp_executesql @params = N'@x int', @stmt = N'DROP TABLE Foo'` is the same
  call as the positional one, and the batch scanner walked past it as an inert
  string literal.
- The `sp_prepare` family carries its statement at position 1, 2 or 3 rather than
  0. The RPC path indexed positionally; the batch-text scanner did not implement
  positional indexing at all, so
  `EXEC sp_prepare @handle OUT, NULL, N'DROP TABLE Foo', 1` was measurably
  unchecked while the RPC spelling of the same call was refused. Narrow — drivers
  send these as RPC — but "no legitimate client spells it this way" is not a
  defence against someone who is choosing how to spell it.

Two lists of "what names the statement", or two answers to "where is it", is the
same drift hazard as two implementations of "may this session change database".

Not finding the statement argument is treated as **refused**, never as "nothing
to check". The keyword says a statement is being run; failing to find it means
dbbat is looking in the wrong place, which is exactly the condition a bypass
hides in.

**dbbat validates dynamic SQL only when the statement text is decidable** — a
literal, or a concatenation of nothing but literals. The extraction is a static
read of the batch, so it can only see what is written in the batch. `EXEC(@sql)`,
and any concatenation with a non-literal operand, is assembled by the server from
values dbbat never sees, so nothing about what it runs is statically decidable.
Closing that properly would need dbbat to evaluate T-SQL, which it does not do.

#### A payload dbbat cannot read: refused under `read_only`/`block_ddl` (or `block_opaque_dynamic_sql`) only

dbbat **refuses** such a statement when the active grant carries `read_only`
**or** `block_ddl` — the two controls whose meaning a run-time-built statement
defeats outright. Fail closed: "dbbat cannot tell what this runs" must not resolve
to "allow" for a session that may not write or may not change schema. The refusal
names its own cause (`shared.ErrDynamicSQLOpaque`), so an operator can tell it
from an ordinary blocked write and knows the fix is a grant without those two
controls.

It is **not** refused for a grant carrying only `block_copy`, nor for a grant with
no controls at all: dynamic SQL defeats neither, so refusing there would be blast
radius bought for nothing — ORMs and migration tools build SQL at run time
constantly, and the traffic a wider refusal breaks is well-behaved traffic. The
rule is emphatically not "any control is set". The same policy runs on MySQL and
Oracle, from the same function (`shared.ValidateDynamicSQL`).

A decidable payload is still just checked, so this is not a blanket refusal of
dynamic SQL: `EXEC('SELECT 1')` runs under a read-only grant.

Every such statement is **marked** in `queries`: `dynamic_sql = 'opaque'`,
whether it was forwarded, refused or held for approval — it is a fact about the
statement, and `error` / `approval_status` already say what happened to it
(`EXEC(@v)`, `EXEC sp_executesql @v`, a prepared handle whose SQL is one of those). The marker means "dbbat could not read what ran", never "this
is suspicious". It is computed by `shared.DynamicSQLMarker`, over the same
extractor the controls run, so under a grant without
`block_opaque_dynamic_sql` the marked rows (`GET /api/v1/queries?dynamic_sql=opaque`,
the "Dynamic SQL" filter on the Queries page) are exactly the statements turning
that control on would refuse. The marker is computed from the **full** texts the controls ran over, not from the stored `sql_text`, which is cut at 8 KB: an `EXEC(@v)` behind 8 KB of padding is marked even though the stored text no longer shows it. It is sealed by the query chain
(`docs/audit-chain.md`). Rows written before the marker existed carry none:
unmarked means "not flagged", not "no dynamic SQL". A literal payload dbbat read
and checked is not marked, nor is a procedure call.

#### The always-blocked list and SQL built at run time

The always-blocked list (`mssqlBlockedPatterns`, `mssqlBlockedStatements`: `BACKUP`, `RESTORE`, `SHUTDOWN`, `RECONFIGURE`) applies to every statement dbbat can read,
including literal dynamic SQL (`EXEC('BACKUP …')`, `sp_executesql N'RESTORE …'`): the payload is extracted and checked
under every grant, full write included. It does **not** reach dynamic SQL built at
run time (`DECLARE @v …; EXEC(@v)`, `EXEC sp_executesql @v`) under a grant without `read_only` or `block_ddl`: dbbat cannot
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

So under full write, `EXEC(@v)` with `@v` holding a `BACKUP DATABASE … TO
DISK/URL` runs it when the login holds `db_backupoperator` or more, and a
`RESTORE … WITH REPLACE` when it holds `dbcreator`/`sysadmin`.

Unwrapping stops at one level. A `EXEC('EXEC(''…'')')` is refused, not unwrapped
again: recursion has to stop somewhere, and stopping *silently* would leave a
hole the exact shape of the one the unwrapping closed.

**`EXEC(…) AT <linked_server>` is out of scope and unenforced.** The `AT` clause
routes the statement to another server entirely, which dbbat neither proxies nor
audits: the grant it was issued under, the quotas, the query log and the approval
patterns all describe *this* server row, and nothing about them applies to what
the linked server runs. dbbat does not refuse it either — that would be an
enforcement claim it cannot make good on. Linked servers are the same limitation
as four-part names and `OPENQUERY` below: if that boundary matters, do not grant
the login dbbat connects with access to a linked server.

**Three-part names are out of scope, deliberately.**
`SELECT * FROM otherdb.dbo.t` reaches another database with no switch to
intercept, and so does a cross-database `INSERT`, a synonym, or a view defined
over one. Enforcing a per-database boundary against arbitrary cross-database
references needs a real T-SQL parser — dbbat has none, and a half-parser here
would be worse than an honest limitation. A grant is scoped to a server row, and
on SQL Server that row's reach is whatever the **upstream credentials** can see:
if cross-database access matters, constrain the login dbbat connects with. The
same applies to linked servers (`OPENQUERY`, four-part names).

### Approval holds

Holds go through the shared gate (`docs/approvals.md`). While a statement is
parked the session goroutine is blocked, but the client leg keeps being read by
`readClientMessages` (see "The relay"), which is what makes "the client went
away" an event rather than a silence. Anything else the client sends meanwhile
is forwarded in order once the session resumes.

**A cancel releases the hold.** An `ATTENTION` (`0x06`) arriving while a
statement is parked is *not* forwarded upstream — the statement it cancels never
got there, and a stray cancel would abort whatever ran next. Instead:

- the hold is resolved through the approval registry as `abandoned`, with the
  reason `canceled by the client (ATTENTION)`, exactly as a MySQL `KILL QUERY`
  or a Mongo `killOperations` does. The pending row is settled, not left
  haunting `/queries/pending`;
- the client is answered with the acknowledgement TDS requires — a `DONE` token
  carrying `DONE_ATTN`, no ERROR token in front of it. A driver that sent a
  cancel reads the response stream until it sees that bit and treats a stream
  that ends without one as an unusable connection, so this is what turns the
  cancel into a clean `context.Canceled` rather than a dropped socket;
- **the statement is cancelled, never released.** Nothing about this path can
  put the held statement on the wire.

SQL Server is the only protocol where the cancel arrives on the held session's
*own* socket rather than on a second connection, which is why the reader had to
move above TLS.

One race is closed explicitly: a cancel can land in the window between the gate
registering the hold and publishing its uid. `holdIfNeeded` arms the cancel path
before asking for the hold, and the gate's `OnPending` callback applies a cancel
recorded in that window the instant the uid exists. A cancel that loses to a
human approver — the registry arbitrates, wherever the cancel came from — still
reaches the upstream, so it cancels the statement that is now genuinely running.

The arm window decides nothing on its own, which is the subtle part. A cancel
consumed there is recorded as *undecided*: what the client is owed depends on
the catch-up `Resolve`, exactly as it does on the ordinary path. Winning owes
the client a `DONE_ATTN`; losing owes the **upstream** an ATTENTION, and since
the reader already took that packet off the wire the forward pump re-emits it —
behind the statement it lost to, never in front of it, or it would cancel
nothing and let the statement run on unbothered. Marking the acknowledgement
optimistically instead used to leave a session that kept running with a
`DONE_ATTN` owed to nobody, which the next refused statement would take: the
client saw "cancelled" where it should have seen the real error.

A statement's `queries` row is written when its response's end-of-message
packet is relayed. When the session ends first — a client that sends a
statement and closes its socket straight away, which still has it forwarded and
executed upstream — the teardown completes the statement still in flight with
`client disconnected before the response completed`, or with the termination
message when dbbat is what ended the session. The write happens before the
connection row is closed, so the row is inside the sealed query chain, and the
bytes since the last completion are charged to it.

## `read_only` is a text control on SQL Server

SQL Server has no session-level read-only mode, so there is no server-side pin
as there is on PostgreSQL and MySQL/MariaDB. `ApplicationIntent=ReadOnly` only
routes to a readable secondary when an availability group exists, and a plain
instance ignores it. `read_only` is therefore the text classification alone
(`shared.ValidateQuery`, writing CTEs included), applied to **every** statement
of the batch: a batch needs no separator, so `shared.ValidateMSSQLBatch` scans
the whole text for the reserved write and DDL keywords outside literals, quoted
and bracketed identifiers, the way the `USE` scan does (`MERGE JOIN` /
`MERGE UNION` hints excepted). The same scan refuses `SELECT … INTO <table>`
(`#temp` included) under both controls, since it creates and fills a table: an
INTO counts when the statement owning it at its parenthesis depth is a SELECT
and its target is not a variable, so `INSERT INTO`, `MERGE INTO`, a DML's
`OUTPUT … INTO` and `FETCH … INTO @v` keep their classification. `BULK INSERT`
and `INSERT BULK` load rows, so `read_only` refuses them without `block_copy`
too. The T-SQL-only statements count too: `read_only` refuses `DENY`
(the permission write next to `GRANT`/`REVOKE`), `UPDATETEXT` and `WRITETEXT`
(in-place writes to `text`/`ntext`/`image` columns), and both controls refuse
`ENABLE TRIGGER` / `DISABLE TRIGGER`, which can switch off an audit trigger.
`ENABLE` and `DISABLE` are not reserved, so they only count followed by a bare
`TRIGGER`: `SELECT disable, [trigger] FROM t` stays a read. `EXEC <proc>` is **not**
refused under `read_only`: drivers and tools send `sp_reset_connection`,
`sp_executesql` wrappers of plain reads and `sp_describe_first_result_set`, and
the RPC path cannot tell those from a procedure that writes. A procedure or a
function with side effects therefore remains out of reach. The guarantee is
the login the server row uses: give it `db_datareader` only (and no `EXECUTE`
on user procedures).

## Result accounting

`internal/proxy/mssql/result.go`, `internal/proxy/mssql/tokens.go`,
`internal/proxy/mssql/typeinfo.go`.

The response hook walks the token stream: `COLMETADATA` (full `TYPE_INFO`,
including the BYTELEN / USHORTLEN / LONGLEN / PLP families), `ROW`, `NBCROW`,
`DONE` / `DONEPROC` / `DONEINPROC`, `ERROR`, `INFO` and `RETURNVALUE`. Every
other token is skipped by its length.

Three things about it are not obvious:

- **It has to be incremental.** Responses are forwarded a packet at a time, so
  tokens routinely straddle packet boundaries. The walker keeps a carry buffer
  with a hard cap; past the cap it gives up rather than growing without bound.
- **It is strictly observational.** Nothing it does can alter the bytes the
  client receives, so a stream it cannot follow is a lost *measurement*, never a
  broken session. An unmodelled token (`ALTMETADATA` / `ALTROW` from
  `COMPUTE BY`, or the Always Encrypted CEK table) desynchronises the walk for
  that message only.
- **There is a backstop.** The last token of any TDS response is a DONE-family
  token, so a 13-byte rolling tail recovers the row count even from a walk that
  gave up.

`DONE_COUNT` is what says the row-count field means anything; without it the
field is padding, and reading it anyway is how a proxy invents rows that never
existed. `DONEPROC` is deliberately not counted — it repeats the count of the
`DONEINPROC` inside the same procedure, so counting both would report every
`sp_executesql`'s rows twice.

An `ERROR` token becomes the query row's `error`, as a decoded diagnostic
("*message* (error N, state S, class C)"), and goes through
`shared.SanitizeQueryError` on the way — the repo has been burned before by a
decoder writing raw bytes into `queries.error`.

Captured rows are serialized as JSON arrays through the shared `RowWriter`, with
the same storage limits as the other protocols. Value decoding is best-effort by
design — the *framing* is what has to be exact — so a type the decoder does not
interpret is captured as a tagged base64 object (`{"$bytes": …, "$type": …}`),
the same shape the MySQL proxy uses for a binary blob.

`bytes_transferred` comes from a counting conn wrapped around the client socket,
below TLS, so it measures the whole client leg exactly as the MySQL and MongoDB
proxies do.

## What dbbat does not see

Plainly, so nobody assumes more coverage than there is:

- **A stored procedure's body.** dbbat sees `EXEC dbo.Something`, not what it
  does — hence failing closed under a restrictive grant. A well-known system
  procedure invoked by name is not in this case: it is resolved onto its id.
- **Rows inside a `BulkLoadBCP` stream.** The `INSERT BULK` statement that
  announces it is logged and checked; the rows themselves are relayed (or
  refused wholesale), not parsed.
- **Result sets behind an unmodelled token.** `COMPUTE BY` (`ALTMETADATA` /
  `ALTROW`) and Always Encrypted column metadata desynchronise the accountant,
  so those queries get a row count from the tail DONE and no captured rows.
- **What a variable-built `EXEC` will say.** `EXEC('…')` with a literal is
  unwrapped and checked (see above); `EXEC(@sql)` is assembled at runtime and
  reaches the database with no control applied to it.
- **A cross-database reference that never switches database.** `USE otherdb` is
  refused (see above), but `otherdb.dbo.t` in an ordinary statement is not
  detected — nor is a synonym, a view, or a linked-server `OPENQUERY` that
  reaches one. Constrain the upstream login if that boundary matters.
- **Transaction Manager requests** (`0x0E`): `BEGIN` / `COMMIT` / `ROLLBACK`
  issued through the protocol rather than as SQL are relayed untouched and do
  not appear in the query history.
- **An ATTENTION the client sends faster than the read-ahead queue drains.**
  The cancel path above needs the reader to actually reach the ATTENTION; a
  client that has already filled `clientReadAhead` with pipelined messages
  stops being read, and its cancel is only seen once the hold ends some other
  way. TDS without MARS is strictly alternating, so this takes a client going
  out of its way.

## What is deliberately unsupported in v1

- **MARS** (`MultipleActiveResultSets=True`) is refused in PRELOGIN. It
  multiplexes independent request streams over one connection, which the
  interception pipeline is not built for. Clients configured with it will fail
  to connect until they drop it.
- **Integrated authentication** — NTLM, Kerberos, SSPI. Refused with a message
  telling the user to connect with a SQL login.
- **Azure AD / Entra ID (federated) authentication**, refused in two places.
  dbbat declines it in PRELOGIN (`FEDAUTHREQUIRED = 0`), which is what makes
  every mainstream driver fall back to a SQL login; and `Login7.Validate()`
  refuses a LOGIN7 whose **FEATUREEXT** block still carries a `FEDAUTH` feature
  request (id `0x02`), with the same "connect with a SQL login" message as the
  integrated-security refusal. The second check is the one that matters: dbbat
  can neither mint nor validate a federated token, so relaying that request
  would start an exchange between client and server that the proxy has no part
  in — while sitting in the middle of it.
  A FEATUREEXT block that **does not decode** is refused too, rather than
  relayed: the block is where an authentication request lives, so one dbbat
  cannot read is one whose intent it cannot rule out. Every other feature in
  the block (session recovery, column encryption, UTF-8 support, Azure SQL
  support…) is relayed upstream byte for byte, because the upstream's
  FEATUREEXTACK is forwarded to the client untouched.
  `buildUpstreamLogin` drops the whole block in both refused cases as well —
  unreachable through a session, kept for the same reason the SSPI blob is
  stripped there.
- **Changing a password through the proxy.**
- **Pre-TDS7 logins** (packet type `0x02`).
- **TLS 1.3 as the client-leg default**, and TLS 1.3 on the *upstream* leg at
  all — see above. 1.3 on the client leg is available, opt-in, and verified
  against `go-mssqldb` only.
- **TDS below 7.4.** The floor is **7.4 (SQL Server 2012+)**, enforced in
  `Login7.Validate()`. It is not arbitrary: the tokens the proxy emits use the
  TDS 7.2+ wide forms (a 4-byte ERROR line number, an 8-byte DONE row count),
  which an older client would misparse rather than cleanly reject. A LOGIN7
  with `TDSVersion = 0` means "server picks", which is 7.4 here.

## Session Packet Dumps

No change to the dump format is needed: pcapng is protocol-agnostic
(`dump.ProtocolMSSQL`). `DBB_DUMP_DIR` and friends work exactly as they do for
the other proxies, retention sweep included.

One difference worth knowing: the capture tap sits on the **codec**, not on the
socket. A socket-level tap on an encrypted client leg would record TLS records
and nothing legible; tapping the codec records the TDS packets themselves, in
plaintext, whatever the client leg negotiated. Only the post-auth stream is
captured, matching the other proxies.

## Finding a session in sys.dm_exec_sessions

Every proxied session's `program_name` (what `APP_NAME()` reports for that
session) is dbbat-branded and carries the connection's own uid, not just the
dbbat user's:

```sql
SELECT session_id, program_name, status
FROM sys.dm_exec_sessions
WHERE program_name LIKE 'dbbat/%';
```

`program_name` reads `dbbat/0.28.1 @florent c=3f9a1c7b2e4d for sqlcmd` — the
`c=` tag is the last 12 hex characters of the connection uid. Paste it (or the
whole `c=...` token) into the connections page's search box, or call
`GET /api/v1/connections?uid_suffix=3f9a1c7b2e4d` directly, to land on the
exact dbbat connection: its queries, its grant, and the Terminate button —
rather than guessing from the username alone, which is ambiguous the moment a
user has more than one session open.

## Testing

Unit tests are the gate for the handshake work, because a framing bug shows up
as a hang rather than a diff:

- `packet_test.go` — table-driven over synthesized bytes: split messages, a
  truncated trailer, a truncated header, a bad length field, mismatched packet
  types, the IGNORE bit, packet-size clamping, streaming-packet flushes.
- `tlsconn_test.go` — the adapter on its own (framing, unframing, the
  finish-on-read rule, pass-through after `deactivate`), plus a genuine
  `crypto/tls` handshake driven through two adapters over a `net.Pipe`.
- `prelogin_test.go` — option round-trip, the response shape, the whole
  encryption matrix.
- `login7_test.go` — parse/re-serialize round-trip, credential rewrite,
  FEATUREEXT survival, the FEDAUTH-in-FEATUREEXT refusal and its fail-closed
  twin (an undecodable block), the scramble in both directions with a pinned
  known vector, and the no-password-in-`String()` guard.
- `session_test.go` — a synthetic client over a real TCP listener through every
  encryption mode, decoding the ERROR/DONE tokens the way a driver would.
- `tokens_test.go` — the login-response token walker: a good login behind
  ENVCHANGE/INFO/FEATUREEXTACK/SESSIONSTATE tokens, a rejected one, an
  unmodelled token stopping the walk, and every truncation of a real stream.
  It also pins the token *numbers*: stage 2 had FEATUREEXTACK at `0xEE`, which
  is FEDAUTHINFO — and since FEATUREEXTACK precedes LOGINACK, a client asking
  for any feature extension would have had a perfectly good login read as a
  refusal.
- `typeinfo_test.go` — the TYPE_INFO and value framing, type by type, plus the
  value rendering. The framing assertions are the load-bearing ones: a wrong
  length loses the token stream, a wrong interpretation only makes a cell ugly.
- `rpc_test.go` — the UCS-2 SQLBatch round trip over accented, Cyrillic, Greek
  and surrogate-pair SQL; statement extraction for every RPC form that carries
  one; the by-name form; the handle forms; multi-call batches; and a truncated
  request never yielding a statement.
- `intercept_test.go` — the enforcement decisions as a table (including the
  fail-closed cases and the malformed-`ALL_HEADERS` prefix evasion), then
  end-to-end through the proxy: the same write refused as a SQLBatch *and*
  through `sp_executesql`, the session surviving a refusal, a statement logged
  with its row count and captured rows, an upstream ERROR landing on the query
  row, an approval hold parked and released mid-session, a hold firing on a
  statement run through a prepared handle, and the cancel path: an ATTENTION
  releasing a parked statement (hold abandoned, nothing forwarded upstream,
  DONE_ATTN to the client, connection still usable), the same thing with the
  whole session inside TLS — the case that decided the design — a cancel that
  loses the race to an approver traveling upstream instead, and a cancel
  landing either side of the window where the hold's uid exists.
- `result_test.go` — the accountant against synthesized responses: rows and
  counts, NBCROW, every packet split point, an ERROR token, DONEPROC not being
  double-counted, the tail-DONE backstop, the RETURNVALUE handle, and the
  capture limits.
- `fakeupstream_test.go` — a fake TDS **server** on the same codec. It is what
  lets the whole upstream leg run under `make test` on any architecture, which
  matters because the real SQL Server image is linux/amd64 only.
- `upstream_test.go` — every `ssl_mode` path against that fake, including both
  redial directions, the two refusals (`require` will not downgrade, `disable`
  will not upgrade), and a rejected login ending the chain.
- `auth_test.go` — the auth path against a throwaway PostgreSQL store: valid
  user, wrong password, unknown user, API key, someone else's API key,
  integrated security, unknown/empty/wrong-protocol database, missing grant, and
  an upstream that refuses the stored credentials. The indistinguishability of
  the authentication failures is asserted on the wording, not just the number.
- `relay_test.go` — a request forwarded byte for byte, a response larger than
  one packet, an ATTENTION, the connection row closing on disconnect, and a
  capture file being written.

`integration_test.go` (build tag `integration`) starts an
`mcr.microsoft.com/mssql/server` container and drives the proxy with
`github.com/microsoft/go-mssqldb`: a real driver completes the handshake in each
encryption mode, then authenticates against a seeded dbbat user and runs real
`SELECT`s through to the container, with the connection row's `upstream_tls`
asserted for both a plaintext and an encrypted upstream leg. Stage 3 adds three
more: a `read_only` grant refusing the same write on both statement paths (the
driver sends a parameterless statement as a SQLBatch and a parameterised one as
`sp_executesql`, so this really does exercise both), row counts and captured
rows against a real result set, and an approval hold parked and then released
mid-session. A fourth case cancels the driver's `context.Context` while the
statement is parked and asserts the hold ends as `abandoned`, the row is still
there (so the statement never ran) and the pooled connection survives.
`make test` neither compiles nor runs it:

```bash
make test-integration-mssql
```

| Variable | Purpose |
|----------|---------|
| `MSSQL_TEST_IMAGE` | Upstream SQL Server image (default `mcr.microsoft.com/mssql/server:2022-latest`) |

Microsoft publishes that image for **linux/amd64 only**, so on Apple Silicon it
runs under emulation. The CI job (`ubuntu-24.04`, in
`.github/workflows/integration.yml`) is where it is expected to pass — but
"expected to pass in CI" is not the same as "cannot be run here", and the
difference mattered: the suite spent a release carrying no `-race` on the theory
that nobody on arm64 could run it under the detector. Measured through Rosetta
on an M-series host, the whole suite (175 cases) ran green in **3m39s** with
`-race` on, SQL Server reaching *ready for client connections* in ~6s per
container.

So this target runs under `-race` like every other integration suite, and the
detector reported nothing. That is a real result rather than a lucky one: the
TDS session already guards the state the Oracle and PostgreSQL proxies were
caught racing on — the in-flight statement behind `pendingMu`, the byte snapshot
and in-session grant counters behind `statsMu`, the hold flags behind `heldMu`,
the prepared-handle map behind `preparedMu` — each a per-concern lock, none of
them session-wide. See `docs/oracle.md`, "The suite runs under `-race`", for
what the detector found where that discipline was missing.

## Per-statement time limits

SQL Server has **no server-side statement timeout** — the "query timeout" every
driver exposes is a client-side clock — so there is no layer 1 here at all. The
dbbat watchdog is the whole mechanism.

`LimitGuard` trips `ErrStatementTimeout` once the statement passes
`limit + 2s`. The clock starts in `runStatement` at the moment the payload is
handed to the forward path, *not* when the client's message arrived: everything
in between — the validators, and an approval hold that may have parked on a
human for an hour — is time the upstream spent doing nothing. TDS is strictly
request/response on one connection, so there is never a second statement in
flight and the clock is a plain start/stop (`takePending` stops it).

The cancel is a **TDS ATTENTION token**, and unlike PostgreSQL and MySQL it
needs no second connection: ATTENTION is defined to be sent on the same
connection as the request it interrupts. That is why the upstream leg has a
write lock (`upstreamWriteMu`) — TDS packets are not interleavable, and the
forward pump is the other writer. In practice the pump is blocked reading the
client while a long statement runs, which is exactly when the watchdog wants to
write, but "in practice" is not a synchronization strategy.

After the ATTENTION the teardown waits `attentionSettleDelay` (150ms) before
dropping the sockets. It is not a drain — the response pump owns the upstream
reader, so there is nobody here to read the `DONE_ATTN` — it is to keep an
immediate close from RSTing the cancel away, which would leave the server
executing the very statement this is trying to stop.
