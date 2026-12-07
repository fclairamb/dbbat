# PostgreSQL Proxy

The PostgreSQL proxy speaks the [PostgreSQL wire protocol v3](https://www.postgresql.org/docs/current/protocol.html) using `jackc/pgx/v5/pgproto3`. Clients connect to DBBat as if it were a real PostgreSQL server; DBBat terminates the client connection, authenticates against the DBBat user store, and proxies queries to the configured upstream database.

## TLS Handling: Termination at the Proxy

DBBat **terminates TLS** at the proxy. When a client sends an `SSLRequest` startup packet (the special 8-byte preamble with version `80877103`), the proxy responds:

- `'S'` if TLS is configured — followed by a TLS handshake on the same socket.
- `'N'` if TLS is disabled — the connection stays plaintext (existing behavior).

After the optional TLS upgrade, the client sends its real `StartupMessage` and the auth flow continues inside the (now-encrypted) tunnel.

Configuration (env vars, all optional):

| Var | Description |
|-----|-------------|
| `DBB_PG_TLS_DISABLE` | When `true`, the proxy refuses `SSLRequest` and stays plaintext-only. Default `false`. |
| `DBB_PG_TLS_CERT_FILE` | Path to PEM-encoded server cert. |
| `DBB_PG_TLS_KEY_FILE` | Path to PEM-encoded server key. |

If both cert/key paths are empty (and TLS isn't disabled), the proxy auto-generates a self-signed RSA-2048 certificate at startup (`CN=dbbat-pg-proxy`, `SAN=localhost`, 10-year validity) — fine for dev, but use a real cert in production.

If only one of cert/key is set, the proxy fails to start with `ErrTLSConfigInvalid`. This is intentional: half-configured TLS is almost always a mistake.

The TLS upgrade is **mid-connection**, not at the listener level — that's how PG works. The listener stays raw TCP; `pgproto3` is built on top of the (possibly upgraded) `net.Conn` after `negotiateSSL` runs. This is the same pattern the MySQL proxy uses.

### Upstream TLS

The proxy→upstream leg is encrypted independently of the client→proxy leg, driven by the `servers.ssl_mode` column. `upstream.ConnectPostgres` (`internal/proxy/upstream/postgres.go`) dials (directly, or through an SSH bastion when `via_uid` is set) and negotiates SSL **before** the `StartupMessage` — Postgres expects the 8-byte `SSLRequest` preamble on a fresh connection, not interleaved with protocol traffic.

That connector is also what the connectivity check runs, so a green check proves the proxy's own login path got in rather than that a second implementation could. `internal/proxy/postgresql/upstream.go` keeps only the half that needs a downstream client: replaying the server's startup state, the read-only `SET`, and the cancel-key registration.

Semantics mirror libpq's `sslmode`, encoded once in `upstream.PlanFor`:

| `ssl_mode` | Probe sent | Upstream answers `'S'` | Upstream answers `'N'` |
|-----------|-----------|------------------------|------------------------|
| `disable` | no | — (stays plaintext) | — |
| `allow`, `prefer`, empty | yes | TLS, **certificate not verified** | continue plaintext |
| `require` | yes | TLS, **certificate not verified** | fail (`ErrUpstreamTLSRequired`) |
| `verify-ca`, `verify-full` | yes | TLS with full chain **and** hostname verification | fail (`ErrUpstreamTLSRequired`) |

Details:

- **`verify-ca` is treated as `verify-full`.** Go's stdlib doesn't cleanly express "verify the CA but not the hostname", so both modes verify the hostname too — stricter than libpq, but safer.
- **`ServerName`** for the verifying modes is the server row's `host` value, and the system root pool is used (no per-server CA bundle yet).
- **TLS 1.2 is the floor** (`MinVersion: tls.VersionTLS12`); non-verifying modes set `InsecureSkipVerify` to get libpq-parity encryption-without-authentication.
- Any response byte other than `'S'` or `'N'` fails with `ErrUpstreamSSLResponse`.
- The default for new server rows is `prefer`, which means an upstream that declines TLS **silently downgrades to plaintext** — use `require` or better when the upstream link matters.
- **What actually happened is recorded.** Because `prefer` is a preference rather than a guarantee, each session stores the outcome in `connections.upstream_tls`.
- **No SCRAM channel binding upstream.** `internal/proxy/upstream/postgres_scram.go` sends the `n,,` gs2 header (client doesn't support channel binding), so `SCRAM-SHA-256-PLUS` is never selected even inside a TLS tunnel — binding to a certificate we deliberately don't verify would silently upgrade `require`'s "encrypt only" guarantee. An upstream offering *only* `SCRAM-SHA-256-PLUS` fails with `ErrSCRAMNoSupportedMechanism`.

### Operator notes

- `psql sslmode=require` works against an auto-generated cert.
- `psql sslmode=verify-full` requires `sslrootcert=` pointing to the proxy's cert. With auto-generation, fetch the cert via `openssl s_client -connect host:port -starttls postgres -showcerts`, or provide your own via `DBB_PG_TLS_CERT_FILE`.
- `sslmode=prefer` (the libpq default) silently downgrades to plaintext if the server replies `'N'` — set `DBB_PG_TLS_DISABLE=true` to keep that legacy behavior.
- Cert hot-reload is **not** supported. Restart the process to pick up new certs.

## Authentication

DBBat sends `AuthenticationCleartextPassword` (`R`) to the client. Inside a TLS tunnel this is safe; over plaintext the password travels in the clear, which is why TLS support exists.

Both DBBat user passwords (Argon2id) and DBBat API keys (prefix `dbb_`) are accepted as the password. API key verification is independent of the user password path.

## Login throttle

Password logins share the REST API's login throttle and its counters: after
three failures from one address the address is refused, before the password is
checked, with the ordinary authentication error, for an escalating delay (5 s up
to 5 min); a username that reaches 100 failures in an hour, from all addresses,
is audited as `auth.failure_ceiling` with `"listener": "postgresql"`. API keys are not
throttled. The backoff is keyed on the TCP peer address: behind a TCP load
balancer (no PROXY protocol support) every client shares the balancer's address.
See the security page of the website docs (Database listeners).

## Finding a session in pg_stat_activity

Every proxied session's `application_name` is dbbat-branded and carries the
connection's own uid, not just the dbbat user's:

```sql
SELECT pid, application_name, state, query
FROM pg_stat_activity
WHERE application_name LIKE 'dbbat/%';
```

`application_name` reads `dbbat/0.28.1 @florent c=3f9a1c7b2e4d for psql` — the
`c=` tag is the last 12 hex characters of the connection uid. Paste it (or the
whole `c=...` token) into the connections page's search box, or call
`GET /api/v1/connections?uid_suffix=3f9a1c7b2e4d` directly, to land on the
exact dbbat connection: its queries, its grant, and the Terminate button —
rather than guessing from the username alone, which is ambiguous the moment a
user has more than one session open.

## Statement tagging (`DBB_QUERY_TAGGING`)

`application_name` above answers "which dbbat session is this?" — but only in
the views that *have* an `application_name` column. The three places a DBA
actually looks when a database is slow do not:

- **RDS Performance Insights** groups by SQL digest and shows the database
  user and the client host. Every dbbat session logs in as the same shared
  role from the same host (the proxy), so the whole fleet's load reads as one
  client.
- **`pg_stat_statements`** keys on `(userid, dbid, queryid)`. `application_name`
  is not a dimension of it at all.
- **The slow query log** (`log_min_duration_statement`) prints the statement
  text and nothing else.

What all three *do* show is the statement text. With `DBB_QUERY_TAGGING=true`,
dbbat prepends a [sqlcommenter](https://google.github.io/sqlcommenter/)-style
comment to every statement it forwards:

```sql
/*dbbat='0.28.1',user='florent',conn='3f9a1c7b2e4d',grant='diag-paris-habitat'*/ SELECT ...
```

`conn=` is the same 12 hex characters as `application_name`'s `c=` tag, so it
feeds the same `GET /api/v1/connections?uid_suffix=` lookup.

The variable is the **deployment default**, not the switch. The `tagging.enabled`
global parameter wins over it when set — in both directions, so a stored `false`
turns tagging off on a deployment that ships `DBB_QUERY_TAGGING=true` — and that
parameter is edited from the Settings page or through
`PUT /api/v1/instance/tagging`, with no restart. The decision is resolved **once
per session, at authentication**: a session already running keeps what it
authenticated under, because a statement tagged on some executions and not
others would get two digests where the point is one.

**Off by default.** It changes the bytes the database receives, so a
deployment that pins statement text — a `pg_stat_statements` allowlist, a
query firewall, a per-statement plan cache — turns it on knowingly.

**Prepended, not appended.** sqlcommenter appends, but
`pg_stat_activity.query` truncates at `track_activity_query_size` (1024 bytes
by default) and so does the log. On exactly the long statements worth chasing,
an appended tag is the part that gets cut.

**Where it is applied.** The simple-query path tags `Query`; the extended one
tags `Parse`, once, so every `Bind`/`Execute` of that prepared statement
inherits it. `COPY ... FROM STDIN` is tagged like any other statement and the
data stream after it is untouched.

**What it does not change.** The tag exists on the wire to the upstream and
nowhere else:

- The `queries` table, the tamper-evident audit chain and the UI's query-text
  search all hold the **client's** statement, untagged. The tag is a pure
  function of `(version, user, connection, grant)` — all of which the
  connection row already stores — so it is reconstructible without being
  stored.
- Every control runs on the client's text, before tagging: `read_only`,
  `block_ddl`, `block_copy`, the read-only and statement-timeout bypass scans,
  and approval-hold patterns. A pattern author never has to account for the
  tag.
- dbbat's own `.pcapng` captures tap the **client** leg only, so the tag does
  not appear in them either.

**Known limit: `pg_stat_statements` keeps the text of the *first* execution of
a digest.** Two dbbat users running the same statement therefore share one row
whose tag names whichever of them ran it first. The row's aggregate numbers
stay correct; its tag is misleading. Performance Insights has the same
property per digest. `pg_stat_activity`, the slow log and PI's per-sample text
are exact. This is not fixed on purpose: the only way to make the digest
per-user is to vary the tag per user, which stops repeated executions
aggregating at all — a worse outcome than a misleading label.

## Read-only grants

**The enforcement is the server's, not dbbat's.** A `read_only` session is
pinned with `SET SESSION default_transaction_read_only = on` before the client
is told it is connected (`upstreamSetupStatements`), so PostgreSQL itself
refuses a write with SQLSTATE 25006. dbbat's write-keyword check
(`shared.IsWriteQuery`) is defense in depth. What dbbat has to protect is
therefore the **pin**: a statement that changes what a transaction starts as is
a bypass, however it is spelled.

Refused under `read_only`, through `validateStatement` (so the simple and
extended paths cannot drift), comments normalized away first:

| Route out of read-only mode | Pattern |
|---|---|
| a transaction-level override of the default: `BEGIN [TRANSACTION\|WORK] … READ WRITE`, `START TRANSACTION … READ WRITE`, `SET TRANSACTION READ WRITE`, `SET SESSION CHARACTERISTICS AS TRANSACTION READ WRITE` | `READ WRITE` anywhere in the text; `READ ONLY` stays allowed |
| `SET [SESSION\|LOCAL] [default_]transaction_read_only` to anything but `on`/`true`/`yes`/`1` (bare or quoted) — `off`, `'off'`, `no`, `of`, `f`, `DEFAULT`, a list | every SET of the two settings must be one that keeps them on |
| `RESET [SESSION\|LOCAL] [default_]transaction_read_only`, `RESET ALL`, `DISCARD ALL` | back to the connection-time value, which predates the pin |
| `SET [SESSION\|LOCAL] ROLE`, `SET [SESSION\|LOCAL] SESSION AUTHORIZATION` | privilege escalation |
| `set_config(…)` on one of `default_transaction_read_only`, `transaction_read_only`, `role`, `session_authorization` — or with a first argument dbbat cannot read as a plain literal, or from inside a string (`query_to_xml('select set_config(…)')`) | `shared.PostgresSetConfigReaches`; `set_config('search_path', …)`, which pg_dump sends, stays allowed |
| `DO …` and `CALL …` | `shared.ErrReadOnlyProcedureCall`: a DO block can build its statement at run time, and a procedure can COMMIT and open a new transaction |
| `WITH d AS (DELETE … RETURNING *) SELECT …`, `WITH c AS (…) DELETE …` | `shared.ErrReadOnlyViolation`: a WITH statement containing INSERT/UPDATE/DELETE/MERGE outside literals |

**The tripwire behind the scans.** PostgreSQL 14 and later report
`default_transaction_read_only` to the client in a `ParameterStatus` whenever
it changes (it is `GUC_REPORT`). The upstream→client relay watches for it: on a
read-only session, a report of anything but `on` ends the session with a FATAL
`25006` **before the following `ReadyForQuery` is relayed**, so the client never
gets to open the transaction the pin no longer covers. That catches every route
the text scans cannot see, such as a function that calls `set_config` with a
name built at run time. On PostgreSQL 13 and older nothing is reported and the
tripwire never fires; the scans are then the only line.

**The batch window.** The report arrives at the end of a batch, not after each
statement in it, so `SELECT f(); COMMIT; <write>` (`f` turning the default off)
would run its last statement in a transaction the pin no longer covers. Two
rules close it. A simple-query string is split on `;` outside comments,
literals and dollar quotes (`shared.SplitPostgresStatements`) and every part is
classified, not just the first. And `COMMIT`, `END`, `ABORT` or `ROLLBACK`
followed by another statement is refused (`ErrReadOnlyTxEndInBatch`); in the
extended protocol an `Execute` after a transaction-ending `Execute` and before
the `Sync` is refused. With no transaction boundary inside a batch, a changed
default reaches none of its statements, and the tripwire handles the next one.
For a database that must never be written to through dbbat, a read-only
database account remains the strongest guarantee.

## How statements are normalized

Every text check (the `read_only` scans, `block_ddl`, `block_copy`, the pinned
`statement_timeout`, approval patterns) runs against a scratch copy of the
statement with its comments replaced by a space; the statement relayed upstream
is never rewritten. The copy is built by a lexer that reads the text the way
PostgreSQL does (`shared.SyntaxPostgres`):

- dollar-quoted strings (`$$…$$`, `$tag$…$tag$`) are opaque; `$1` is a
  parameter, not a quote;
- block comments nest: `/* a /* b */ c */` is one comment;
- a `--` comment ends at a line feed or a carriage return;
- `E'…'` strings honour backslash escapes, including the segments a string
  continues into across a newline;
- a plain `'…'` literal honors only a doubled quote, unless the session has
  turned `standard_conforming_strings` off. A literal whose end depends on
  that setting (a backslash before a quote) is **ambiguous**.

dbbat fails closed on a statement this lexer cannot read with one meaning: an
unterminated dollar quote, quoted identifier, literal or nested comment
(`ErrStatementNotFullyRead`), or an ambiguous literal (`ErrStatementAmbiguous`;
spell it with a doubled quote or as an `E'…'` string). Under a grant carrying
`read_only`, `block_ddl`, `block_copy`, a pinned `statement_timeout` or an
approval pattern, such a statement is refused; under a grant with none of
them nothing is matched, and it is forwarded and logged as sent.

## Block-DDL grants

`block_ddl` has no server-side pin: it is dbbat's own check on the statement
text, which refuses a statement whose first keyword is `CREATE`, `ALTER`,
`DROP`, `TRUNCATE`, `COMMENT`, `IMPORT` (`IMPORT FOREIGN SCHEMA`), `SECURITY`
(`SECURITY LABEL`) or `REASSIGN` (`REASSIGN OWNED`) (`ErrDDLNotPermitted`),
in any statement of a batch, and a
`SELECT … INTO <table>` anywhere in the text — it creates a table, and its
first keyword is `SELECT`. The INTO is read outside literals, quoted
identifiers and dollar-quoted bodies, after any comment, and only when it
belongs to a SELECT (not to `INSERT INTO`). The same reading makes it a write
for the `read_only` text check, which the pin already backed.

A simple-query string can carry several statements and PostgreSQL runs them
all, so the check reads every statement of the batch (split outside literals,
comments and dollar-quoted bodies), not just the first: `SELECT 1; DROP TABLE t`
is refused. `block_copy` reads a batch the same way.

A `DO` block or a `CALL` carries none of those keywords, yet its body can run
any DDL, directly or built at run time with `EXECUTE`. Both are therefore
refused under `block_ddl` too (`ErrDDLProcedureCall`, whose text names the
control), through `validateStatement`, so the simple and extended paths cannot
drift. This is the PostgreSQL side of the fail-closed rule the other dialects
apply to opaque dynamic SQL (`shared.RefusesOpaqueDynamicSQL`). `block_copy`
alone does not refuse them: COPY to or from the client cannot run inside
PL/pgSQL. A grant with `read_only` refuses them first, with
`shared.ErrReadOnlyProcedureCall`.

## Testing

### Integration tests

`internal/proxy/postgresql/integration_test.go` sits behind the `integration` build tag, so `make test` never runs it. CI runs `go vet -tags integration ./...`, which only proves it compiles — run it for real before trusting it:

```bash
# needs Docker; starts a PostgreSQL upstream + a PostgreSQL container for dbbat's own store
go test -tags integration -timeout 40m ./internal/proxy/postgresql/

# run the same matrix against another server version
PG_TEST_IMAGE=postgres:17 go test -tags integration -timeout 40m ./internal/proxy/postgresql/
```

| Variable | Purpose |
|----------|---------|
| `PG_TEST_IMAGE` | Upstream PostgreSQL image the proxy connects to (default `postgres:16-alpine`) |
| `DBBAT_STORE_TEST_IMAGE` | Image backing dbbat's own store (default `postgres:15-alpine`) |

The suite dials **through** the proxy with `jackc/pgx/v5` and covers password / `dbb_` API-key / wrong-password auth, `sslmode=require` (proxy-terminated TLS) and `sslmode=disable`, upstream TLS (`ssl_mode` `require` / `disable` / `verify-full` against a TLS-enabled upstream container, asserted via `pg_stat_ssl`), refusal of an unknown database name, simple-protocol query + result-row capture, extended-protocol (Parse/Bind/Execute) bind-parameter capture, the `read_only`, `block_ddl` and `block_copy` grant controls, per-session `.pcapng` captures, and mid-session grant revocation tearing the connection down. Both default images have arm64 builds, so it runs unmodified on Apple Silicon (verified on 2026-07-21).

## Per-statement time limits

PostgreSQL is the one protocol where both layers are comfortable.

**Layer 1**, the server-side setting: `SET SESSION statement_timeout = <ms>` is
issued in `replayUpstreamStartup`, in the same batch as the read-only pin
(`runUpstreamSetup`), before the client is told it is connected. A session that
cannot be pinned fails rather than running unbounded. The client then gets a
real `ERROR: canceling statement due to statement timeout` with SQLSTATE
`57014`, and **the session survives** — which is the whole reason this layer
exists.

A statement that would unset or change it is refused through `validateStatement`
(so the simple and extended paths cannot drift): `SET [SESSION|LOCAL]
statement_timeout …`, `RESET statement_timeout`, and `RESET ALL`. Every `SET` is
refused rather than only the widening ones — parsing PostgreSQL's unit grammar
(`500`, `500ms`, `5s`, `1min`, `DEFAULT`) to allow a narrowing one would be a
new place to be wrong about a security-relevant value, and a client wanting less
time can cancel its own query. `SHOW statement_timeout` stays allowed. The
matcher is comment-normalized, like every other check here:
`SET/**/statement_timeout=0` reaches the server as a plain `SET`.

**Layer 2**, the watchdog: `LimitGuard` trips `ErrStatementTimeout` once the
oldest in-flight statement passes `limit + 2s`. Several statements can be in
flight at once under the extended protocol, so the clock holds the *oldest*
start (`extendedState.pendingQueries`) and is re-armed from the next pending one
on completion. A `COPY` in progress is a statement.

The extended protocol gives an `Execute` **four** possible terminators, and all
four complete the statement's row: `CommandComplete`, `ErrorResponse`,
`EmptyQueryResponse` (the statement was the empty string — DataGrip sends one
right after it sets its `application_name`) and `PortalSuspended` (the
`Execute` carried a row limit and the portal has more rows — DataGrip pages
every result grid). The last two carry no command tag, so they complete the row
with no rows affected; and a suspended portal is **idle, not executing** — the
backend is waiting for the client to ask for the next page, which the server's
own `statement_timeout` agrees with — so the clock stops there, and the
follow-up `Execute` on the same portal is its own pending query with its own
terminator. Missing the last two is what used to park a stale entry on every
paged grid and empty statement: from the first stale entry on, every pop took
the wrong item, the last statements of the session were never completed, and
the clock stayed armed on an idle backend — an idle session got killed
`limit + 2s` after its *last* statement.

Each terminator completes its statement **on the spot**, with its own rows
affected, error and duration, and drops it from the queue. The upstream answers
`Execute`s strictly in order, so the statement receiving a `RowDescription` or
`DataRow` is always the **head** of the queue. A pipelined batch (a pgx `Batch`,
a JDBC batch: several `Execute`s before one `Sync`) used to attribute rows to
the *tail* and park each terminated entry until the `ReadyForQuery`, which
stored every statement's captured rows under another statement's SQL and left
the first one uncompleted. Bytes are attributed per terminator, as the
wire-level diff since the previous completion: a batch's client bytes all
arrive before its first answer, so they count against its first statement, and
the trailing `ReadyForQuery` rides on the next one, as on the simple-query path.
A simple `Query` sent behind a pipelined batch waits for its own
`ReadyForQuery`, the one its epoch names.

When the session ends — most often a client that closes its socket in the
middle of a result — the teardown completes every statement still in flight
with `client disconnected before the response completed` (or `aborted: session
ended before the response completed` when the upstream side went first), and
the bytes since the last completion go to the statement being answered. With
nothing in flight, the trailing bytes (the last `ReadyForQuery`, the client's
`Terminate`) are flushed to the connection without counting a query. Before
this, a client could stream just under `max_bytes_transferred`, hang up, and
reconnect to a budget that had never seen those bytes.

Behind the four terminators there is a protocol backstop: upstream sends one
`ReadyForQuery` per message that earns one (a forwarded `Sync` or a forwarded
simple `Query`), and the protocol guarantees nothing from before that message
is still running when it arrives. Every pending entry stamped with a lower
epoch belongs to a batch that is already over — an upstream `ErrorResponse`
mid-batch makes the server discard the rest of the batch until `Sync`, so a
later `Execute` the client had already sent gets no terminator — and is
finished at the `ReadyForQuery` with `no completion message from upstream`
instead of parking the clock on a finished statement. A pipelined client's
later batch carries the higher epoch and survives the first `ReadyForQuery`,
so the reconcile counts rather than drains. On a termination, the row
completed with the limit text is the **oldest** in-flight entry — the statement
the clock measured — and the other pending entries are completed as aborted.

On a trip dbbat sends a **`CancelRequest`** carrying the upstream's
`BackendKeyData` before closing anything. It goes on a *fresh* connection — the
backend running the query is not reading its socket — dialed through the same
`shared.DialUpstream` path the session used, so an SSH bastion or a Kubernetes
port-forward is honoured. This is not optional politeness: a backend in a long
sequential scan does not notice a dead client until it next tries to send, and
`client_connection_check_interval` defaults to `0`, so without the cancel the
scan runs to completion.
