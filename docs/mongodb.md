# MongoDB Proxy — Protocol Notes

DBBat proxies the MongoDB wire protocol so that every command a client runs is
authenticated with dbbat credentials, grant-checked, classified, logged, and
quota-enforced — the same pipeline as the PostgreSQL, Oracle and MySQL proxies.

The listener defaults to `:27018` (`DBB_LISTEN_MONGO`; empty disables it).

## Library Choice

No Go library offers a MongoDB *server* handshake, so the wire framing is
hand-rolled (like the Oracle proxy) following an explicit contract. BSON
document encode/decode uses `go.mongodb.org/mongo-driver/v2/bson`; the
client-side SCRAM toward the upstream uses `github.com/xdg-go/scram`.

The framing lives in `internal/proxy/mongodb/wire.go`: the 16-byte message
header, `OP_MSG` (2013) with kind-0 command bodies and kind-1 document
sequences, the legacy `OP_QUERY` (2004) / `OP_REPLY` (1) used for the first
`hello`, and `OP_COMPRESSED` (2012), inflated on the way in (see "Wire
compression" below). A trailing CRC-32C checksum
is tolerated on parse and never emitted on our own replies.

## Auth Strategy: `PLAIN`-over-TLS or `SCRAM-SHA-256` (client) → SCRAM-SHA-256 (upstream)

MongoDB drivers default to SCRAM-SHA-256/SHA-1, which cannot be verified against
dbbat's Argon2id password hashes. dbbat therefore terminates one of two client
mechanisms:

- **SASL `PLAIN`** (`authMechanism=PLAIN`): the driver puts the cleartext
  password on the wire — hence the TLS requirement — and dbbat verifies it via
  the same Argon2id path as the other proxies. `dbb_` API keys work as the
  password for free (`isAPIKey` → `VerifyAPIKey` + ownership check). PLAIN is
  refused on non-TLS connections unless TLS is disabled entirely for the listener
  (`DBB_MONGO_TLS_DISABLE`).
- **`SCRAM-SHA-256`** (the driver default, no explicit `authMechanism`): dbbat
  runs the server side of SCRAM against a **stored verifier** in
  `users.protocol_data.mongodb` (`internal/proxy/mongodb/scram_server.go`). The
  verifier — salt, iteration count, and the encrypted StoredKey/ServerKey — is
  derived and persisted on every password set (`SetUserMongoVerifier`), so the
  cleartext password never crosses the wire and TLS is optional. Verifiers only
  exist for passwords set after this shipped; `hello`'s `saslSupportedMechs`
  advertises `SCRAM-SHA-256` only for users that have one, and PLAIN stays the
  fallback for everyone else.

Upstream, dbbat decrypts the stored credentials (AES-256-GCM, AAD-bound to the
database UID) and authenticates with SCRAM-SHA-256 as a client, SASLprep-ing the
password. The upstream `authSource` defaults to `admin` (where MongoDB
service/root users are typically defined, e.g. `MONGO_INITDB_ROOT_USERNAME`) and
is configurable per database via the `mongo_auth_source` API field (stored in
the generic `servers.protocol_data` jsonb column) for targets whose proxy
user lives in a different auth database.

### Login throttle

Password logins share the REST API's login throttle and its counters: after
three failures from one address the address is refused, before the password is
checked, with the ordinary authentication error, for an escalating delay (5 s up
to 5 min); a username that reaches 100 failures in an hour, from all addresses,
is audited as `auth.failure_ceiling` with `"listener": "mongodb"`. API keys are not
throttled. It covers both `PLAIN` and `SCRAM-SHA-256`, in front of the fixed
250 ms delay every failed authentication reply is held for. The backoff is keyed on the TCP peer address: behind a TCP load
balancer (no PROXY protocol support) every client shares the balancer's address.
See the security page of the website docs (Database listeners).

### Target-database resolution

Mongo has no pre-auth database field, so the SASL `authSource` carries the dbbat
database name. Resolution order (`internal/proxy/mongodb/auth.go`):

1. `saslStart.$db` not in `{$external, admin}` → that database name.
2. Username of the form `dbbatuser#databasename`.
3. The user's single active MongoDB grant.
4. Otherwise auth fails (code 18) with a message explaining the
   `authSource=<dbname>` convention.

The connection-string builder emits `authSource=<dbbat database name>`.

Rung 2 is no longer Mongo-specific. The `user#server` parse now lives in
`internal/proxy/shared` (`shared.ParseUsername`, `shared.UsernameServerSeparator`)
and MongoDB calls it, so the separator and the "split on the **last** `#`" rule
are defined in exactly one place. PostgreSQL, MySQL/MariaDB and SQL Server go
one step further and share the whole ladder, `shared.ResolveTarget`: entry name
first, then the `user#server` selector, then the upstream `database_name`
matched against the caller's own active grants. MongoDB keeps its own entry
point because `authSource` has to be consulted before any of that, and because
its "single active grant" rung has no equivalent on a protocol whose startup
packet always carries a database field. See
`website/docs/configuration/servers.md` for the user-facing version.

On all four protocols the ladder runs **after** the credential check, never
before: MongoDB after SASL, MySQL in `OnAuthSuccess`, SQL Server after verifying
the LOGIN7 credential, PostgreSQL after the cleartext-password exchange. Its
refusals name registered entries and the upstream databases they expose, and a
startup packet's username is only a claim until a password verifies it — so
resolving early would turn `user=victim#some_entry` into an anonymous read of
that entry's upstream database name.

## TLS Handling: Termination at the Proxy

MongoDB TLS is implicit-from-byte-0 (no STARTTLS dance). The session peeks the
first client byte (`0x16` = TLS handshake) to support both TLS and plaintext on
one listener, then terminates TLS at the proxy. Certificate resolution mirrors
the MySQL/PG proxies:

- `DBB_MONGO_TLS_DISABLE=true` — plaintext listener, no TLS.
- `DBB_MONGO_TLS_CERT_FILE` + `DBB_MONGO_TLS_KEY_FILE` — load from disk.
- both empty (default) — an in-memory self-signed cert is generated at startup
  (fine for development; provide a real cert in production).

## Upstream TLS

The proxy→upstream leg is encrypted independently of the client→proxy leg,
driven by the `servers.ssl_mode` column. `mongodb.ConnectUpstream`
(`internal/proxy/mongodb/upstream.go`) is the single implementation: the proxy
uses it for a live session, and the connectivity check calls it directly, so a
green check exercises the proxy's exact dial, hello handshake and SCRAM
exchange rather than a mongo-driver approximation of them.

The policy comes from `upstream.PlanFor` (`internal/proxy/upstream/ssl.go`), the
same table all four protocols read:

| `ssl_mode` | Upstream behaviour |
|-----------|--------------------|
| `disable` | plaintext, never attempts TLS |
| `allow` | plaintext first; retried with TLS if the plaintext attempt failed before authentication |
| `prefer`, empty | TLS first; redials plaintext only if the TLS handshake itself failed |
| `require` | TLS, **certificate not verified** |
| `verify-ca`, `verify-full` | TLS with hostname + chain verification (`ServerName` = the server row's `host`, system root pool, TLS 1.2 floor) |

Notes:

- **Opportunistic TLS costs a redial.** MongoDB has no in-band negotiation — a
  connection is TLS from the first byte or not at all — so `prefer` can only be
  "attempt the handshake, redial plaintext when it fails".
- **A SCRAM rejection never downgrades the retry.** Once bytes have been
  exchanged as a client, a failure is the server's answer about us, not about
  the transport. Same rule libpq and pgconn follow.
- **`verify-ca` is treated as `verify-full`** (Go's stdlib doesn't cleanly
  express CA-only verification), and there is no per-server CA bundle yet.
- **What actually happened is recorded** in `connections.upstream_tls`, because
  under `prefer` the row's `ssl_mode` cannot tell you.

## Topology Discovery (why we present as a standalone)

Drivers discover servers from the `hello` reply and will connect *directly* to
any hosts it advertises, bypassing the proxy. dbbat therefore **synthesizes** the
client-facing `hello` from static values (it cannot forward-and-rewrite the
upstream's reply, because `hello` arrives before dbbat knows the target). The
reply presents a **standalone** server: no `hosts`, `setName`, `primary`, `me`,
or `topologyVersion`. Clients pass `directConnection=true`, **or** connect with
`loadBalanced=true` (MongoDB 5.0+) — dbbat then answers `hello` with a stable
per-process `serviceId` so the driver pins cursors/transactions to the
connection and never tries to discover or dial the real host. `loadBalanced` is
the cleaner topology story for an L4 proxy than `directConnection`.

`maxWireVersion` is pinned to `21` (MongoDB 7.0): modern enough for current
drivers (Go driver v2 requires ≥ 7), low enough not to invite features we don't
proxy. Supported upstream servers: 6.0 / 7.0 / 8.0.

### Wire compression

If the client offers `zlib` in its `hello` `compression` list, dbbat echoes it
and then transparently inflates inbound `OP_COMPRESSED` (opcode 2012) frames
before classification, forwarding the decompressed frame upstream (dbbat never
negotiates compression upstream). Replies mirror the client — dbbat compresses an
`OP_MSG`/`OP_REPLY` reply only once the client has itself sent a compressed
frame, which keeps the first `hello` reply plain and guarantees the client will
decompress ours. Only `zlib` (stdlib) is negotiated; `snappy`/`zstd` are
declined.

Before authentication an `OP_COMPRESSED` frame may declare at most 64 KiB
uncompressed (`preAuthMaxUncompressedSize`) — hello and the SASL exchange are a
few hundred bytes, and the compression spec forbids compressing the auth
commands anyway — and a larger declaration is refused on the header alone. After
authentication the 48 MB wire limit applies. Either way the declared size is
never trusted for the allocation: inflation grows the frame buffer with the
bytes actually produced and stops one byte past the declaration.

### Monitoring connections

Drivers open separate connections that send `hello`/`ping` periodically and
never authenticate. The proxy answers these indefinitely and **does not** create
a `store.Connection` or dial the upstream for them — the connection record is
created only on a successful `saslStart`, mirroring the MySQL proxy.

"Indefinitely" means *as long as they keep talking*: the shared pre-auth window
(`shared.PreAuthTimeout`, 30 s) is re-armed before every pre-auth message, so a
connection that falls silent for 30 s before authenticating is closed. Drivers
poll every `heartbeatFrequencyMS` (10 s by default) — dbbat advertises no
`topologyVersion`, so there is no awaitable hello to hold a reply open. The
window is lifted on a successful `saslStart`.

## Connection Flow

```
Client → DBBat (peek 0x16 → TLS, PLAIN auth, grant check) → Target MongoDB (SCRAM-SHA-256)
```

Example connection string (as produced by the dbbat UI / API):

```
mongodb://user:dbb_xxx@db.company.com:27018/mydb?authMechanism=PLAIN&authSource=<dbbat-db-name>&tls=true&directConnection=true
```

mongosh smoke test:

```
mongosh "mongodb://user:pass@localhost:27018/mydb" \
  --authenticationMechanism PLAIN --authenticationDatabase <dbbat-db-name> \
  --tls --tlsAllowInvalidCertificates
```

## Command Classification & Enforcement

The command name is the first key of the `OP_MSG` kind-0 body. Classification
(`shared.ValidateMongoCommand`) is driven by `grant.IsReadOnly()` /
`ShouldBlockDDL()`:

- **Read**: `find`, `aggregate` (write when the pipeline contains `$out`/`$merge`),
  `count`, `distinct`, `getMore`, `killCursors`, `listCollections`, `listIndexes`,
  `explain`, `dbStats`, `collStats`.
- **Write**: `insert`, `update`, `delete`, `findAndModify`, `bulkWrite`.
- **DDL**: `create`, `drop`, `dropDatabase`, `createIndexes`, `dropIndexes`,
  `collMod`, `renameCollection`, `convertToCapped`.
- **Diagnostics (allowed post-auth under every grant)**: `hello`/`isMaster`/`ismaster`,
  `ping`, `buildInfo`, `whatsmyuri`, `connectionStatus`, `getParameter`,
  `getLog`, `hostInfo`, `atlasVersion`, `endSessions`. Two are
  argument-checked, because their server-wide forms reach past the grant:
  `getLog` only for `startupWarnings` (what mongosh asks on connect; `global`
  is mongod's log ring, every client and every database), and `getParameter`
  only for the names clients send (`featureCompatibilityVersion`,
  `authenticationMechanisms`, `enableTestCommands`; `"*"` and
  `allParameters: true` are refused).
- **Re-authentication**: after login, `saslStart` / `saslContinue` are
  answered by dbbat with `Unauthorized` (13) and never forwarded — forwarded,
  they would run SASL exchanges against the *upstream* accounts over dbbat's
  connection, with no throttle. The refusal is recorded as
  `saslStart (redacted)`, without the payload.
- **Always blocked**: `createUser`, `updateUser`, `dropUser`,
  `dropAllUsersFromDatabase`, `grantRolesToUser`, `revokeRolesFromUser`,
  `createRole`, `updateRole`, `dropRole`, `shutdown`, `replSetReconfig`,
  `replSetStepDown`, `setParameter`, `setFeatureCompatibilityVersion`, `eval`,
  `fsync`, `compact`.
- **Unknown commands: default-deny** with `Unauthorized` (13) and a logged
  command name — the allowlist is extended from real logs, not guessed.

### `$db` enforcement

Allow the configured database (its dbbat `Name` or upstream `DatabaseName`);
allow `admin` only for the diagnostics set; deny `local`, `config`, and any
other database.

The dbbat `Name` is an alias: mongod does not know it. When a command addresses
it (`$db`, or a pipeline stage's `{db: …}` target, see below) and it differs
from the row's `DatabaseName`, dbbat rewrites it to `DatabaseName` in the
forwarded copy, so a client that puts the alias in its URI path reaches the
database the row names, never an upstream database that happens to share the
alias. A `$db` equal to `DatabaseName`, or `admin`, is forwarded unchanged; the
recorded query keeps the client's text. `listDatabases` is **allowed but filtered**: the reply's
`databases` array is rewritten to just the grant's target database (with
`totalSize`/`totalSizeMb` recomputed), so no cluster-wide database list leaks.

#### A pipeline stage's own `db`

`$db` is not the only database an aggregate names. Five stages carry a namespace
of their own, each in the same two shapes — a bare collection name (the
command's own `$db`) or a `{db, coll}` document:

| Stage | Field | Effect |
|-------|-------|--------|
| `$out` | the stage value | writes |
| `$merge` | `into` | writes |
| `$lookup`, `$graphLookup` | `from` | reads |
| `$unionWith` | `coll` | reads |

So `{$merge: {into: {db: "other", coll: "x"}}}` writes into a database the grant
does not cover while `$db` on the message is the granted one and passes the
check honestly — and the two read stages are worse in one respect: being reads,
`read_only` never looks at them either.

Every one of those target databases is therefore held to **the same policy as
`$db`** (`validateMongoPipelineTargets`, `internal/proxy/shared/validation.go`):
a stage naming anything but the session's server row is refused with the same
`Unauthorized` (13) a foreign `$db` gets, the write stages checked as writes and
the read stages as reads (so neither gets the diagnostics-only `admin`
carve-out). Names are compared **exactly** — MongoDB database names are
case-sensitive. This is an *additional* refusal, not a replacement: a pipeline
containing `$out`/`$merge` is still reclassified as a write for `read_only`, and
a `$out` to the session's own database (named or implied) is normal traffic and
keeps working.

Nested pipelines (`$lookup`, `$unionWith`, `$facet`) are walked too, and so is
the command an `explain` wraps — `{explain: {aggregate: …, pipeline: […]}}`
otherwise hides the whole pipeline from both the target check and the
write classification. (Measured against mongod 7.0.40 and 8.2.12: an `explain`
of an aggregate whose `$out` names another database is **accepted**, `ok: 1`, so
the server is no backstop; it does not execute the `$out`, so this was a
classification gap rather than a live write escape. dbbat closes it anyway
rather than depending on that.)

Some of this is belt-and-braces against the *current* server: MongoDB forbids
`$out`/`$merge` inside a sub-pipeline, rejects `$lookup`'s `{db, coll}` form for
ordinary namespaces (`FailedToParse`, verified on 7.0 and 8.2) and insists
`$unionWith.coll` be a string. That is the upstream's validation, not dbbat's
access control, and it is version-specific.

#### An unreadable pipeline is refused

The walk **fails closed**. If dbbat cannot see the whole pipeline — nesting past
`mongoPipelineMaxDepth`, a `pipeline` that is not an array, a stage that will not
parse, a `db` that is not a string — the command is refused with
`dbbat: aggregation pipeline is too deeply nested or malformed to be checked`,
before any grant control is consulted.

The direction matters more than it looks: the same walk that finds a stage's
target database is what reclassifies the command as a write, so a scan that
quietly gave up would leave a deeply nested `$merge` classified as a *read* —
and a `read_only` grant would run it. "dbbat could not read it, so the upstream
will presumably reject it" is precisely the posture the rest of this section
exists to avoid.

#### `renameCollection` and `bulkWrite`: already closed by the `admin` rule

Two other commands name a namespace outside `$db` — `renameCollection`'s
`to: "<db>.<coll>"`, and the MongoDB 8.0 cluster-level `bulkWrite`'s
`nsInfo: [{ns: "<db>.<coll>"}]`. Neither needs a target check, because the
server refuses to run them anywhere but `admin`, and dbbat refuses `admin` for
everything except diagnostics.

Established empirically rather than reasoned about, on real servers
(mongod 7.0.40 and 8.2.12), by sending each command with `$db` set to an
ordinary database:

```
renameCollection $db=probedb → (Unauthorized) renameCollection may only be run against the admin database.
bulkWrite        $db=probedb → (Unauthorized) bulkWrite may only be run against the admin database.
```

Both succeed against `admin` on a direct connection (`bulkWrite` on 8.x only;
7.0 answers `CommandNotSupported`), which is exactly the `$db` dbbat denies —
`renameCollection` classifies as DDL and `bulkWrite` as a write, and `admin` is
allowed only for the diagnostics set. The consequence for `bulkWrite` is worth
stating plainly: dbbat blocks the 8.0 cluster-level `bulkWrite` outright, so a
driver's `client.BulkWrite()` does not work through the proxy. Per-collection
bulk writes (`collection.BulkWrite()`, which is `insert`/`update`/`delete`
against `$db`) are unaffected.

`block_copy` has no MongoDB equivalent (PostgreSQL COPY-specific).

Blocked commands surface an `Unauthorized` (13) error document carrying the
dbbat reason. Fire-and-forget (`w:0`, `moreToCome`) writes that are blocked are
dropped silently and logged — the client is not listening for a reply.

### Legacy opcodes are refused after authentication

dbbat decodes **only `OP_MSG`** (2013). Every pre-`OP_MSG` opcode — `OP_QUERY`
(2004), `OP_GET_MORE` (2005), `OP_INSERT`/`OP_UPDATE`/`OP_DELETE`,
`OP_KILL_CURSORS` — is refused post-auth (`refuseLegacyOpCode`,
`internal/proxy/mongodb/intercept.go`), including one wrapped in
`OP_COMPRESSED`. `OP_QUERY` and `OP_GET_MORE` get an `Unauthorized` (13)
`OP_REPLY`; the fire-and-forget writes are dropped. Either way the attempt is
logged and recorded as a statement.

This is a **deliberate refusal, not a limitation**. Those frames used to be
forwarded verbatim, which meant they never reached `ValidateMongoCommand` at
all: no `$db` check, no `read_only` check, no statement in the query log. The
refusal is independent of grant controls, exactly like the `$db` check — a
full-write grant is not permission to bypass the statement pipeline. dbbat does
not write decoders for them: parsing a path MongoDB removed in 5.1 is a lot of
wire code and new decoder attack surface for clients that should not exist.

Consequence, accepted: a **hand-crafted legacy client against MongoDB < 5.1**
(the only server that still serves these opcodes) breaks. Modern drivers against
a supported server never send them — dbbat advertises `maxWireVersion` 21. The
**pre-auth** handshake is untouched: the first `hello` may still arrive as
`OP_QUERY` and is answered with `OP_REPLY` as before.

## Query Logging & Result Capture

- `Query.SQLText` = command name + canonical Extended JSON of the kind-0 body,
  with each kind-1 document sequence merged in as `"<identifier>":[<docs>]`
  (`renderCommand` in `result.go`), truncated to 8 KB on a rune boundary.
  `Parameters` may carry `lsid`/`txnNumber`. Credential commands (`saslStart`,
  `saslContinue`, `authenticate`) are recorded as `<name> (redacted)`.
- Approval patterns match the **untruncated** rendering, sequences included, so
  neither padding past 8 KB nor a value carried only in `documents`/`updates`/
  `deletes` gets a command past its hold. The full rendering is built only when
  the grant has approval patterns; the hold records the truncated text.
- `RowsAffected` from the reply's `nModified`/`n`.
- Result rows from `cursor.firstBatch` / `cursor.nextBatch`, each BSON document
  re-encoded as Extended JSON into `query_rows`. `getMore` replies are attributed
  to the originating query because dbbat is a 1:1 connection proxy and the reply's
  `responseTo` correlates to the client `requestID`.
- **Cursor lineage:** when a `find`/`aggregate`/`listCollections`/`listIndexes`
  reply opens a server cursor, its `Parameters` are stamped with `cursor_id=<id>`;
  each subsequent `getMore` for that cursor is stamped with the same `cursor_id`
  plus `cursor_origin=<command> <namespace>`, so a whole paged result set reads as
  one logical query. The link is dropped when the cursor drains (`cursor.id == 0`).
- **Commands with no reply at teardown:** a command's row is written when its
  reply arrives. Every command still awaiting one when the session ends (a
  driver can pipeline several) is completed, oldest first, with `client
  disconnected before the response completed`, or with the termination message
  when dbbat ended the session. Written before the connection row closes, so
  the rows are inside the sealed query chain.

## Session Packet Dumps

When `DBB_DUMP_DIR` is set, the post-auth (plaintext, TLS-terminated) framed
traffic is captured per session using `dump.ProtocolMongo`. Dumps are pruned per
`DBB_RETENTION_DUMPS_DELETE_AFTER`.

## Known Limitations

- **Transactions and retryable writes** against a standalone upstream are refused
  *client-side* by drivers (both require replica-set/sharded topology).
  `loadBalanced=true` pins cursors/transactions to the connection, but the
  upstream must itself be a replica set / sharded cluster for multi-document
  transactions to run. Acceptable for an observability proxy.
- **PLAIN requires TLS.** When authenticating with `authMechanism=PLAIN`, clients
  must connect over TLS (`authSource=<dbbat-db-name>`, which doubles as the dbbat
  database selector). Clients with a stored SCRAM-SHA-256 verifier can use the
  driver default instead and skip the TLS requirement.
- **No `snappy`/`zstd` compression** (only `zlib`), **no streaming/awaitable
  hello**, **no exhaust cursors**.

## Finding a session with currentOp

Every proxied session's `appName` is dbbat-branded and carries the
connection's own uid, not just the dbbat user's — and, since this feature,
the client's own declared `appName` too (previously dropped):

```js
db.adminCommand({ currentOp: 1, appName: /^dbbat\// })
```

`appName` reads `dbbat/0.28.1 @florent c=3f9a1c7b2e4d for mongosh` — the `c=`
tag is the last 12 hex characters of the connection uid. Paste it (or the
whole `c=...` token) into the connections page's search box, or call
`GET /api/v1/connections?uid_suffix=3f9a1c7b2e4d` directly, to land on the
exact dbbat connection: its queries, its grant, and the Terminate button —
rather than guessing from the username alone, which is ambiguous the moment a
user has more than one session open.

## Testing

`internal/proxy/mongodb/wire_test.go` covers the framing round-trips (including
`OP_COMPRESSED` compress/decompress); `filter_test.go` and `lineage_test.go`
cover listDatabases filtering and cursor lineage as unit tests; `opcode_test.go`
drives the real client→upstream pump against a session with **no upstream**, so
a legacy opcode that was forwarded rather than refused fails the test by
panicking. The pipeline target-database checks — write stages, read stages, the
`explain`-wrapped form, the depth cap and the malformed shapes — are pinned in
`internal/proxy/shared/validation_test.go`. `querytag_test.go` covers the
`comment` injection (the taggable set, the client-comment-wins rule, the
absence of a timestamp, and its composition with the `maxTimeMS` rewrite);
`querytag_integration_test.go`, behind the `integration` tag, reads the tag
back out of `system.profile` and asserts the store holds the client's command.

`internal/proxy/mongodb/integration_test.go` (build tag `integration`) dials a
`mongo:7` testcontainer **through** the proxy with the official Go driver,
exercising auth (PLAIN password + API key, and driver-default SCRAM-SHA-256 via a
stored verifier), the monitoring-connection path, find/insert round-trips,
unacknowledged (`w:0`/`moreToCome`) writes, `zlib` wire compression,
`listDatabases` filtering, `getMore` cursor lineage, read-only and block_ddl
enforcement, `$db` violations, wrong-password failures, session dumps, and
mid-session quota/revocation teardown.

The tagged suite is excluded from `make test`. CI only runs
`go vet -tags integration ./...`, which proves it compiles, not that it works —
run it for real with Docker available:

```bash
go test -tags integration -timeout 40m ./internal/proxy/mongodb/
```

Set `MONGO_TEST_IMAGE=mongo:8` (or `mongo:6`) to run the same matrix against
another server version:

```
MONGO_TEST_IMAGE=mongo:8 go test -tags integration ./internal/proxy/mongodb/...
```

| Variable | Purpose |
|----------|---------|
| `MONGO_TEST_IMAGE` | Upstream MongoDB image (default `mongo:7`) |

The default `mongo:7` and the `postgres:15-alpine` store container both have
arm64 builds, so the suite runs unmodified on Apple Silicon (verified on
2026-07-21).

## Per-statement time limits

MongoDB has no session-level statement timeout to `SET`, so **layer 1 rides in
the command itself**: dbbat injects `maxTimeMS` into each forwarded `OP_MSG`,
at the interception point in `pumpClientToUpstream` where the command document
is already decoded.

The rules:

- A client value **at or below** the limit is kept. A client narrowing its own
  deadline is exactly what a per-statement limit is trying to encourage, and
  overwriting it would *widen* the client's own expectation.
- A larger value, a missing one, or the `0` MongoDB reads as "no limit" is
  replaced with the grant's limit. **Clamped, not refused** — unlike a SQL
  `SET`, `maxTimeMS` is an ordinary per-command option every driver sets for its
  own reasons.
- Handshake, auth and teardown chatter is exempt (`hello`, `ping`, `saslStart`,
  `killCursors`, `endSessions`, …): none of it is a statement a user wrote, and
  a couple of them are what a driver sends while cleaning up after a command
  that *was* cancelled.

The rewrite is done element by element on the raw BSON
(`withMaxTimeMS` / `rebuildOpMsg` in `wire.go`), never by decoding the document
into Go types and re-encoding it: a round trip would have to be lossless for
every BSON type a client can send, and "almost lossless" on a forwarded command
is a data bug. Document sequences (the kind-1 sections carrying `documents`,
`updates`, `deletes`) are copied through untouched, and the request id survives —
it is the key the reply is correlated on. The `checksumPresent` flag is cleared
rather than recomputed: the checksum covers bytes the rewrite just changed, it
is optional on the wire, and a hand-rolled CRC-32C would be one more place to be
wrong.

**Layer 2**, the watchdog, is the same as everywhere else, with one difference:
there is **no upstream cancel**. `killOp` needs privileges the proxied role
usually lacks, and asking for them would widen what dbbat's stored credentials
can do on every deployment, to buy a cancel the injected `maxTimeMS` already
performs on the server's own side. The injection *is* the cancel here; the
socket close is the backstop. A driver can pipeline several commands on one
connection, so the clock tracks the oldest one still awaiting a reply.

## Statement tagging (`DBB_QUERY_TAGGING`)

`appName` above answers "which dbbat session is this?" for a session that is
*currently connected*. The profiler answers a different question — "what ran,
and who ran it?" — and `system.profile`, the Atlas Query Profiler and the slow
query log line all show the **command**. Every dbbat session reaches the target
as the same shared MongoDB user from the same host (the proxy), so without a
tag the whole fleet's load reads as one client.

With `DBB_QUERY_TAGGING=true` — the same opt-in flag PostgreSQL and MySQL read,
not a MongoDB-specific one — dbbat puts the dbbat identity in the command's
[`comment`](https://www.mongodb.com/docs/manual/reference/command/find/) field:

```js
{ find: "widgets", filter: { … }, comment: "dbbat='0.28.1',user='florent',conn='3f9a1c7b2e4d',grant='diag-paris-habitat'" }
```

The value is the body of the [sqlcommenter](https://google.github.io/sqlcommenter/)
comment the SQL proxies emit, minus the `/* */` — a **string**, not a BSON
sub-document, so it is what sqlcommenter consumers already parse, one grep
finds a connection across all three protocols, and the Atlas profiler renders
it inline rather than collapsing it. `conn=` is the same 12 hex characters as
`appName`'s `c=` tag, so it feeds the same
`GET /api/v1/connections?uid_suffix=` lookup.

The variable is the **deployment default**, not the switch. The `tagging.enabled`
global parameter wins over it when set — in both directions, so a stored `false`
turns tagging off on a deployment that ships `DBB_QUERY_TAGGING=true` — and that
parameter is edited from the Settings page or through
`PUT /api/v1/instance/tagging`, with no restart. The decision is resolved **once
per session, at authentication**: a session already running keeps what it
authenticated under.

**A client-supplied `comment` wins, and that command is then forwarded
untouched.** Unlike a SQL comment — dead text nothing else owns — `comment` is
a single-valued field drivers and ORMs set for their own tracing, and whoever
set it wrote the consumer that reads it. Appending dbbat's tag into the value
(or promoting it to a sub-document) would hand that consumer something it never
agreed to; overwriting it would lose their trace id. Skipping costs little
here: the profiler *also* records `appName`, which dbbat tags on every session,
so a command it declines to tag is still attributable — from the neighboring
column.

**Which commands are tagged.** An allowlist: `find`, `aggregate`, `count`,
`distinct`, `insert`, `update`, `delete`, `findAndModify`, `getMore`,
`mapReduce`, `bulkWrite`. These are the commands whose `comment` support
MongoDB documents, and the ones whose profiler entries are worth attributing.
The handshake, auth and teardown chatter is absent for the same reason it is
exempt from `maxTimeMS` — none of it is a statement a user wrote — and an
allowlist rather than an exemption list because several other commands reject
fields they do not recognize, and an observability nicety must never be why a
command fails.

**What it does not change.** The `queries` table, the tamper-evident audit
chain and the UI's text search all hold the **client's** command; every control
— `read_only`, `block_ddl`, the `$db` check, the pipeline scan, the quota,
approval-hold patterns — runs before the tag exists; and the `.pcapng` capture
taps the client leg, so the tag does not appear there either. It carries no
timestamp and no per-command id, so two executions of the same command on one
session stay byte-identical.

The injection shares the `maxTimeMS` machinery: both rewrite the command
document element by element on the raw BSON and the message is re-serialized
**once** (`prepareForwarded` in `intercept.go`, `withComment` in
`querytag.go`), so a command that carries both a deadline and a tag is rebuilt
a single time and a command that needs neither is forwarded as the very bytes
that arrived.

The tag is ~80 bytes, which matters only at the wire ceiling: a command already
within ~80 bytes of `maxWireMessageSize` (48 MB, three times the 16 MB document
limit) is refused rather than truncated once tagging is on. Nothing else in the
proxy grows a forwarded command, and the refusal is a normal blocked-command
error reply, logged like any other.
