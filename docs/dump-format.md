# DBBat Session Capture Format

Session captures are plain **pcapng** files. Anything that reads pcapng —
`tcpdump`, Wireshark, `tshark`, `capinfos`, `editcap`, scapy, `gopacket` — reads a
dbbat capture with no dbbat-specific tooling, and Wireshark applies its native
PostgreSQL, Oracle TNS, MySQL and MongoDB dissectors to the payloads.

The format is protocol-agnostic: PostgreSQL, Oracle, MySQL/MariaDB, MongoDB and
any future protocol all produce the same file structure.

## Design Principles

- **Standard on the wire** — no bespoke framing. Debugging a capture is a
  `tshark -r` away.
- **Single format for all protocols** — protocol-specific metadata lives in the
  session metadata blob, not in the framing.
- **Streamable writes** — packets are appended and flushed individually; a
  capture of a live session is readable while the session is still running.
- **Self-describing** — the session metadata is human-readable JSON and
  forward-compatible (unknown keys are ignored).

## File Extension

`.pcapng`

Captures are named `<connection-uid>.pcapng` inside `DBB_DUMP_DIR`, and keep
that name when uploaded to blob storage (see *Where captures are stored*).

## Why pcapng and not classic pcap

Classic pcap has a single global header, microsecond timestamps and no
per-packet metadata. pcapng gives us the three things this format needs:

| Need | pcapng feature |
|------|----------------|
| Session metadata (session id, protocol, connection details) | Section Header Block `opt_comment` |
| Per-packet direction | Enhanced Packet Block `epb_flags` |
| Nanosecond timestamps | Interface Description Block `if_tsresol = 9` |

## Block Layout

```
┌───────────────────────────────────────────────────────────┐
│ Section Header Block (SHB)                                │
│   shb_userappl = "dbbat"                                  │
│   opt_comment  = <session metadata JSON>                  │
├───────────────────────────────────────────────────────────┤
│ Interface Description Block (IDB)                         │
│   LinkType  = LINKTYPE_ETHERNET (1)                       │
│   if_name   = <protocol identifier>                       │
│   if_tsresol = 9  (nanoseconds)                           │
│   snaplen   = 262144                                      │
├───────────────────────────────────────────────────────────┤
│ Enhanced Packet Block  (one per captured payload)         │
│ Enhanced Packet Block                                     │
│ ...                                                       │
└───────────────────────────────────────────────────────────┘
```

There is no end-of-file marker: the capture ends at EOF, so a truncated or
still-growing file is still readable up to its last complete block.

The interface must advertise a non-zero snap length — Apple's libpcap rejects
captures whose interface declares an unlimited (`0`) snap length.

## Session Metadata

The session metadata is a single JSON object stored in the SHB `opt_comment`
option. Wireshark shows it under *Statistics → Capture File Properties*;
`capinfos` prints it as "Capture comment".

### Required Fields

| Field | Type | Description |
|-------|------|-------------|
| `session_id` | string | UUID identifying the proxy session |
| `protocol` | string | Protocol identifier (see below) |
| `start_time` | string | RFC 3339 timestamp with nanosecond precision |
| `connection` | object | Protocol-specific connection metadata |

`start_time` is the reference for every packet timestamp. pcapng timestamps are
unsigned offsets from the Unix epoch, so a zero or pre-epoch start time is
normalised to the write time.

### Protocol Identifiers

| Value | Protocol |
|-------|----------|
| `oracle` | Oracle TNS/TTC |
| `postgresql` | PostgreSQL wire protocol |
| `mysql` | MySQL / MariaDB |
| `mongodb` | MongoDB wire protocol |

New protocols add a new identifier. No format change needed.

### Connection Object

Protocol-specific. Readers must ignore unknown keys.

#### Oracle

| Field | Type | Description |
|-------|------|-------------|
| `service_name` | string | Oracle service name from the TNS connect descriptor |
| `upstream_addr` | string | Target Oracle address (`host:port`) |

```json
{
  "session_id": "a1b2c3d4-e5f6-7890-abcd-ef1234567890",
  "protocol": "oracle",
  "start_time": "2026-04-05T14:30:00.123456789Z",
  "connection": {
    "service_name": "ORCL",
    "upstream_addr": "10.0.0.1:1521"
  }
}
```

#### PostgreSQL

| Field | Type | Description |
|-------|------|-------------|
| `database` | string | Target database name |
| `user` | string | Connecting username |
| `upstream_addr` | string | Target PostgreSQL address (`host:port`) |

```json
{
  "session_id": "f9e8d7c6-b5a4-3210-fedc-ba0987654321",
  "protocol": "postgresql",
  "start_time": "2026-04-05T14:31:00.987654321Z",
  "connection": {
    "database": "myapp",
    "user": "readonly_user",
    "upstream_addr": "pg.internal:5432"
  }
}
```

### Extensibility

Additional top-level keys or connection keys may be added at any time. Readers
must tolerate and ignore unknown keys. Examples of future additions:

- `proxy_version` — dbbat version that wrote the file
- `connection.tls` — whether the upstream connection used TLS
- `connection.client_addr` — client source address
- `labels` — user-defined key/value tags

## Header Synthesis

dbbat taps the proxied connection at the application layer: it sees payload
bytes, not frames. To produce a file that standard tooling can dissect, every
captured payload is wrapped in a fabricated Ethernet / IPv4 / TCP header stack.

**None of the addressing is observed — all of it is synthesized.**

| Field | Value |
|-------|-------|
| Client MAC | `02:db:ba:70:00:01` (locally administered) |
| Server MAC | `02:db:ba:70:00:02` |
| Client IP | `10.77.0.1` |
| Client port | `54321` |
| Server IP | the upstream host from `connection.upstream_addr` when it is a literal IPv4 address, otherwise `10.77.0.2` |
| Server port | the upstream port from `connection.upstream_addr`, otherwise the protocol default (oracle 1521, postgresql 5432, mysql 3306, mongodb 27017) |
| IP TTL | 64 |
| TCP flags | `PSH` + `ACK` |
| TCP window | 65535 |
| Checksums | computed (IPv4 and TCP) |

Keeping the real server port matters: Wireshark's dissector heuristics key off
it, and that is what makes a capture show up as PGSQL / TNS / MySQL / Mongo
without a manual "Decode As".

### Direction

Direction is recorded twice, redundantly:

- **Addressing** — client→server frames go from the client endpoint to the
  server endpoint; server→client frames are the mirror image.
- **`epb_flags`** — bits 0-1 of the Enhanced Packet Block flags option, read
  from the proxy's point of view: `inbound` (`01`) for client→server, `outbound`
  (`10`) for server→client.

Readers prefer `epb_flags` and fall back to the source port.

### What a capture contains

A capture is forensic evidence, so the rule is *every frame the client actually
exchanged with dbbat* — not only the ones relayed to or from the upstream. Two
kinds of frame are easy to lose and are explicitly in scope:

- **A statement dbbat blocked.** It never reaches the upstream, so a proxy that
  records at the forwarding point records nothing at all.
- **A frame dbbat synthesized.** Every refusal — an Oracle OER, a MongoDB
  `Unauthorized` reply, a PostgreSQL `ErrorResponse`, a MySQL or TDS error — is
  written by dbbat, not read from the upstream, so a proxy that records at the
  relay point records the statement and then silence. That reads as a dropped
  connection rather than as an enforced control, which is the opposite of what
  the capture exists to show.

Each proxy therefore has **exactly one recording point per direction**, placed
where every frame of that direction passes, whatever its origin:

| Proxy | client→server | server→client |
|-------|---------------|---------------|
| MySQL/MariaDB | client-socket tap (`dump.TapConn`) | same tap |
| SQL Server | client-leg TDS codec taps (`packetRW.setTaps`) | same |
| MongoDB | the read in `pumpClientToUpstream` | `writeClient` |
| PostgreSQL | tap on `s.clientReader` (`dump.NewTapReader`) | client-socket **write** tap (`dump.NewWriteTapConn`) |
| Oracle | the reads in `clientToUpstream` + the fragment collector | client-socket **write** tap |

MySQL and SQL Server can tap one object for both directions because every byte
either way passes through it — the client socket and the client-leg TDS codec
respectively. The other three are split, each for its own reason.

**PostgreSQL** puts the write side on the socket rather than onto the
`pgproto3` backend, because the backend is not the only writer: `sendQueryError`
(every `read_only` / `block_ddl` / `block_copy` / quota refusal) and
`abortStream` (the mid-stream limit) encode an `ErrorResponse` and write it to
`s.clientConn` directly. Its read side taps the *buffered reader* instead of the
socket under it, because that buffer is built before the capture opens and may
already hold bytes the client pipelined; wrapping the socket would strand them
and rebuilding the buffer would discard them.

**Oracle** taps the write side for the same reason — `writeTTCError` writes the
socket directly — and cannot tap the read side at all: its reader reassembles
TNS packets out of a header read plus a body read, and the fragment collector
takes a single byte off the stream and hands it back, so a read tap would record
socket chunk boundaries instead of TNS packets. The write side has no such
split: one TNS packet is one `Write`.

**MongoDB** frames its own messages either way, so both points sit at the
message layer.

Tapping the write side of the socket is what makes it impossible for a refusal
path added later to answer the client without landing in the capture — which is
how PostgreSQL's `sendQueryError` and Oracle's `writeTTCError` went uncaptured
for as long as they did.

### A capture shows the client's statement, not dbbat's tag

Every recording point above is on the **client** leg, which is what makes a
blocked statement and a synthesized refusal land in the capture at all. It also
means that with `DBB_QUERY_TAGGING` on — where dbbat prepends a
sqlcommenter-style `/*dbbat='…',user='…',conn='…',grant='…'*/` comment to what
it forwards, or puts the same string in the MongoDB command's `comment` field —
the capture holds the statement (or command) as the client sent it, without the
tag. The tag is added after the last recording point, on the way to the
upstream, and dbbat records no upstream leg.

### Captures are plaintext, above TLS

The client-leg tap sits **above** the TLS layer, so a capture of an encrypted
session is as legible as one of a plaintext session: what is recorded is
protocol messages, never TLS records.

That falls out of the ordering. dbbat terminates the client leg during the
handshake — PostgreSQL in `negotiateSSL` at the top of `Run`, MySQL in
go-mysql's `SSLRequest` branch (which swaps `c.Conn.Conn` for the `*tls.Conn`),
MongoDB and SQL Server likewise — and the capture is not opened until the
connection row exists, which is after authentication. Whatever the tap wraps is
therefore already the `*tls.Conn`, and the bytes handed to it are the decrypted
ones. MongoDB and SQL Server do not depend on that ordering at all: their
recording points are at the message layer, above the socket entirely. Oracle is
the one protocol dbbat never upgrades, so its client leg is plaintext by
construction.

The two orderings that *are* load-bearing are pinned by tests rather than by
this paragraph — `TestStartDumpIfConfigured_RecordsPlaintextAboveTLS`
(`internal/proxy/mysql`) and `TestAttachDumpTaps_RecordsPlaintextAboveTLS`
(`internal/proxy/postgresql`), each of which runs a real TLS handshake and
asserts a marker is legible in the capture and absent from the raw socket. The
MySQL one matters most: its claim rests on go-mysql installing the `*tls.Conn`
at `c.Conn.Conn`, which a library upgrade could move silently. The integration
suite's `TestIntegration_SessionDump` asserts the same thing end to end, against
a real TLS client, without knowing where the `*tls.Conn` lives.

Only the **post-auth** phase is captured, on every protocol: the file is named
after the connection UID, and that row does not exist until authentication has
succeeded. A login dbbat refuses therefore has no capture at all, by
construction — the refusal is in `audit_log` and in the process log instead.

### Sequence numbers

Each direction keeps its own TCP sequence number, starting at 1 and advancing by
the payload length of every segment; the acknowledgement number is the peer
direction's next sequence number. Sequences are therefore contiguous and
gap-free, which is what lets Wireshark reassemble each half of the conversation
and run message-spanning dissectors over it.

No three-way handshake, FIN or RST is synthesized — the capture starts
mid-stream, which reassembly handles.

### Segmentation

A payload larger than 65495 bytes (65535 − 20 IPv4 header − 20 TCP header) does
not fit in one IPv4 datagram and is split across consecutive TCP segments with
advancing sequence numbers. Readers therefore see more packets than the writer
was handed; concatenating the segments of a direction reproduces the original
byte stream exactly.

## Timestamps

Every Enhanced Packet Block carries the absolute nanosecond timestamp
`start_time + <offset since session start>`. The dbbat reader re-derives the
relative offset by subtracting the `start_time` from the metadata.

## File Size Enforcement

Writers may enforce a maximum file size (`DBB_DUMP_MAX_SIZE`). When the next
packet's block would push the file past the limit, the writer silently skips it.
The limit applies to the whole file, headers included. A size-capped capture is
still a valid pcapng — it simply stops early.

## Where captures are stored

A capture is always **written to local disk first**, at
`$DBB_DUMP_DIR/<connection-uid>.pcapng`, and flushed after every packet. That is
what makes a capture readable even when the process dies mid-session: the file
on disk is a valid, if truncated, pcapng.

Captures hold plaintext statements, bind parameters and result rows, so they are
private to the dbbat process owner whatever the umask: each file is created
`0600` (exclusively — a capture never writes over an existing file), and the
directory `0700` when dbbat creates it. A directory that already exists keeps
its mode; tighten it by hand if an older release created it `0755`.
`dbbat dump anonymise` writes its output `0600` too.

With `DBB_DUMP_UPLOAD_URL` set, the local directory becomes a **spool**. When
the session closes, the finished file is uploaded to the configured bucket and
the local copy is removed:

```
DBB_DUMP_UPLOAD_URL=s3://my-bucket/dbbat-captures
```

The scheme selects the driver (`gocloud.dev/blob`): `s3://` for S3 and
S3-compatible stores — credentials come from the standard AWS chain (instance
role, `AWS_ACCESS_KEY_ID`/`AWS_SECRET_ACCESS_KEY`, `~/.aws/credentials`) — and
`file://` for a local directory or a mounted volume. Any path after the bucket
is used as a key prefix.

A `file://` bucket is kept private, like the local spool: captures are written
`0600`, the directories dbbat creates are `0700` (`dir_file_mode=0700`), and each
object is staged in its final directory (`no_tmp_dir=true`), never in the shared
temp dir. An explicit `dir_file_mode` or `no_tmp_dir` in the URL wins. A base
directory that already exists keeps its mode: dbbat logs a WARN at startup when it
is group- or world-accessible.

The region comes from the environment (`AWS_REGION`) or from the URL:
`s3://my-bucket/captures?region=eu-west-1`. Other driver options travel the same
way — `&endpoint=…&awssdk=v2&use_path_style=true` for a MinIO or Ceph endpoint,
for instance. A bucket URL dbbat cannot open is a **startup failure**, on
purpose: silently falling back to local-only storage would look like it worked.

Object keys are `<prefix>/YYYY/MM/DD/<instance-id>/<connection-uid>.pcapng`. The
date segments exist for human browsing only: the key is recorded on the
`connections` row (`dump_key`), and that is what the API resolves a download
against — a capture is never located by listing the bucket.

Two consequences worth stating plainly:

- **Nothing is streamed to the bucket while a session is live.** S3 objects
  cannot be appended to, so a live stream would mean multipart uploads and an
  invisible, incomplete upload on a crash. The trade is that a capture is lost
  if the pod dies mid-session — an accepted limitation.
- **`DBB_RETENTION_DUMPS_DELETE_AFTER` applies to the local spool only.** dbbat never expires
  an object it uploaded and never LISTs the bucket looking for one. Remote
  retention is the bucket's own lifecycle policy, and configuring it is part of
  deploying with an upload URL.

On startup, before any proxy accepts a connection, dbbat sweeps the spool and
uploads whatever is left there. Every file present at that moment belongs to a
previous run and is therefore finished, which is what makes the blind sweep
safe — and what recovers the captures of a run that crashed.

### Deleting a capture is audited

Deleting a capture writes a chained `dump.deleted` entry to `audit_log`, whoever
does it:

- `DELETE /api/v1/connections/{uid}/dump` records `source: "api"` and the admin
  as `performed_by`.
- The retention sweeper (`DBB_RETENTION_DUMPS_DELETE_AFTER`) records
  `source: "retention"` and no actor, one entry per expired file.

The details carry `connection_uid`, `locations` (`local`, `remote` or both),
`size_bytes` when known and, for a bucket object, `key`. When only the local
spool copy was removed and an upload bucket is configured, the entry also
carries `upload_may_be_in_flight: true`: an upload of that capture may have been
running. The uploader re-checks the spool file before committing the object,
before recording its key and after, and undoes what it did (object and key) if
the file is gone, so the delete wins; the flag explains an object seen in the
bucket meanwhile. A delete that fails writes no entry. A capture that is gone without such an entry was not removed
by dbbat.

## Reading

With standard tooling:

```bash
tcpdump -nr <capture>.pcapng                       # packet list
capinfos <capture>.pcapng                          # shows the metadata as "Capture comment"
tshark -r <capture>.pcapng -V                      # full dissection
tshark -r <capture>.pcapng -z follow,tcp,raw,0     # reassembled byte stream
```

With `scripts/replay_dump.py` (no dependencies) for a dbbat-flavoured summary:

```bash
python3 scripts/replay_dump.py <capture>.pcapng
```

Programmatically, `internal/dump.Reader` yields `(RelativeNs, Direction, Data)`
per payload, stripping the synthesized headers back off.

## Decoding without Wireshark

`dbbat dump decode <capture>.pcapng` prints the capture as one line per protocol
message, both directions, with the offset from the start of the session:

```
234ms C> Execute portal="" maxRows=501
251ms <S RowDescription(8 fields)
329ms <S PortalSuspended
329ms <S ReadyForQuery I
```

`C>` is client-to-server, `<S` is server-to-client, and a message split across
packets is timed by the packet that completed it. The protocol comes from the
capture header, never from sniffing the bytes, and **all five protocols dbbat
proxies are decoded**; a capture header naming anything else is refused by name
rather than misread. `internal/dump/decode` does the framing itself, one
splitter per protocol, and never guesses:

| Protocol | Framing | What a line says |
|---|---|---|
| PostgreSQL | type byte + int32 length; the untyped `StartupMessage`/`SSLRequest` and the one-byte SSL answer first | the `pgproto3` message |
| MySQL / MariaDB | 3-byte little-endian length + sequence id, payloads of exactly 0xFFFFFF continued | `COM_QUERY`, `ResultSet(n cols)`, `Row(n cols)`, `OK`, `ERR` |
| MongoDB | the 16-byte header's own length, then `OP_MSG` sections | `find orders db=app (filter: 2 keys)`, `Reply ok=1 (cursor: 77, firstBatch: 2 docs)` |
| SQL Server | 8-byte TDS header, packets reassembled on the `EOM` status bit | `SQLBatch`, `RPC sp_executesql`, `ColMetaData(n cols)`, `Row(n cols)`, `Done rows=n` |
| Oracle | TNS header, 2-byte length below v315 and 4-byte from it, plus the Connect's appended descriptor | the TNS packet type, and for a Data packet the TTC message type and function code |

**Output is redacted by default**, because the point of a decoded trace is that
it can be pasted into a bug report. Result-row values and bind parameters
collapse to their count, bulk payloads (`COPY`, `LOCAL INFILE`, TDS bulk load)
to a byte count, and a MongoDB document to the shape of its fields rather than
their content. `--rows` opts into the values and the column names.
Authentication messages are named but their payloads — passwords, salts, SCRAM
nonces, MySQL scrambles, the LOGIN7 credential block, Oracle's O5LOGON exchange
— are never printed, with or without `--rows`. On MongoDB and Oracle the
server's half of an authentication exchange has no name of its own, so it is
redacted by the request it answers.

Three limits are worth knowing before a line is trusted:

- **MySQL binary-protocol rows and `COM_STMT_EXECUTE` parameters are counted
  even under `--rows`.** Their types live in the prepare, which a capture
  starting mid-session never saw.
- **A TDS token the walk cannot frame stops it**, and the line says which one
  and how many bytes were left. After an unmodelled length the bytes are not
  tokens any more, so a guess would be worse than the gap.
- **An Oracle TTC message longer than what the peer writes in one go is split
  across Data packets**, and a continuation carries no marker — so it is named
  by whatever its first byte happens to be. It shows up on the OCI clients
  (sqlplus, ojdbc); the thin drivers do not fragment. Oracle statement text is
  not extracted either: locating it inside a TTC frame is the byte-exact
  problem `internal/proxy/oracle/ttc_statement_rewrite.go` solves with a
  certifying locator, and a second looser copy here would be the drift that
  makes one of them wrong. The text is in the `queries` table, under the same
  connection uid the capture is named after.

A capture truncated by `DBB_DUMP_MAX_SIZE` loses whole packets, so its stream
stops framing at some point. Everything decoded up to that point is still
printed; the command then exits non-zero naming the packet it gave up on.

## Anonymisation

`dbbat dump anonymise <input> [output]` produces a shareable copy:

- the session metadata is reduced to `session_id` and `protocol` — the
  connection object (database, user, service name, upstream address) is dropped;
- the capture is rebased onto the Unix epoch, so the wall-clock time of the
  session is gone while relative timing is preserved;
- **the synthesized IP addresses and ports are re-generated** from the fake
  endpoints, because the server side otherwise encodes the real upstream host
  and port. Pass `--keep-addresses` to opt out.

Payload bytes are never modified.
