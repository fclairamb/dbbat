# MySQL Proxy — Protocol Notes

DBBat's MySQL proxy support, alongside the existing PostgreSQL and Oracle proxies. This document is the architectural reference: wire-protocol decisions, library choice, auth strategy, and known limitations.

For implementation history and per-phase specs, see `specs/done/2026/04/2026-04-25-mysql-*.md`.

## Library Choice

We use [`go-mysql-org/go-mysql`](https://github.com/go-mysql-org/go-mysql) (BSD-3) for both the **server** side (accept client connections, speak the wire protocol) and the **client** side (connect to upstream MySQL).

Why not roll our own (the Oracle approach)?
- The Oracle proxy is ~25 files (~3,500 lines) and still has known gaps — its TTC parser is reverse-engineered against real Oracle traffic.
- MySQL's wire protocol has more message types than Oracle's TTC and at least four auth plugins. Hand-rolling would multiply effort without any quality gain.
- `go-mysql-org/go-mysql` is mature (used by go-mydumper, MyDumper, several CDC tools), actively maintained, and exposes a `server` subpackage explicitly designed for proxy/server scenarios.

Why not Vitess `vitess.io/vitess/go/mysql`?
- Apache 2.0 and arguably the most battle-tested implementation, but pulls in a large dep tree (gRPC, etcd client, Vitess types). Not worth the bloat for our use case.

## Auth Strategy: `caching_sha2_password` (default), `mysql_clear_password` (legacy)

DBBat **terminates** authentication on the proxy side, the same way the PostgreSQL proxy does. The client's password is verified against the DBBat user store (Argon2id hashes) — never against upstream MySQL. DBBat then re-authenticates to upstream using the database's stored, encrypted credentials.

### Default plugin: `caching_sha2_password`

DBBat advertises `caching_sha2_password` as the server's default auth plugin during the initial handshake. This matches MySQL 8.0+ and works out of the box with every modern client.

Because dbbat stores passwords as Argon2id hashes — not MySQL's `SHA256(SHA256(PASSWORD))` — we cannot perform the fast-auth scramble validation. Every login takes the **full-auth** path:

1. Server advertises `caching_sha2_password`.
2. Client sends a scramble in `HandshakeResponse41`.
3. Server immediately replies with `AuthMoreData{0x04}` (full auth required).
4. Client sends the cleartext password — over TLS if the connection is secure, RSA-OAEP encrypted otherwise.
5. Server verifies the cleartext against the user's Argon2id hash.

The fast-auth cache is left empty by design. The performance cost is one extra round-trip per connection; the security gain is that we never store a plaintext-derived hash.

### Fallback plugin: `mysql_clear_password`

Clients that explicitly pin their auth plugin to `mysql_clear_password` (legacy drivers, some embedded systems) are accepted. The cleartext is verified against Argon2id the same way.

### `mysql_native_password` not supported

`mysql_native_password` requires the server to derive a SHA1-based hash from the stored password. Argon2id is one-way, so we cannot produce that hash; instead of advertising it and silently breaking on AuthSwitch, the proxy explicitly does not support it. All major drivers fall back to `caching_sha2_password` automatically.

### API key auth (proxy-side)

The PG proxy accepts DBBat API keys (prefix `dbb_`) as the password. The MySQL proxy does the same: when the proxy receives a "password" starting with the API key prefix, it verifies it as an API key instead of a user password.

## Login throttle

Password logins share the REST API's login throttle and its counters: after
three failures from one address the address is refused, before the password is
checked, with the ordinary authentication error, for an escalating delay (5 s up
to 5 min); a username that reaches 100 failures in an hour, from all addresses,
is audited as `auth.failure_ceiling` with `"listener": "mysql"`. API keys are not
throttled. The backoff is keyed on the TCP peer address: behind a TCP load
balancer (no PROXY protocol support) every client shares the balancer's address.
See the security page of the website docs (Database listeners).

## TLS Handling: Termination at the Proxy

DBBat **terminates TLS** at the proxy. When a client sends an `SSLRequest` packet during the handshake, the proxy upgrades the connection to TLS before reading credentials. Inside the TLS tunnel, the same handshake flow proceeds.

Configuration (env vars, all optional):

| Var | Description |
|-----|-------------|
| `DBB_MYSQL_TLS_DISABLE` | When `true`, the proxy refuses `SSLRequest` and stays plaintext-only. Default `false`. |
| `DBB_MYSQL_TLS_CERT_FILE` | Path to PEM-encoded server cert. |
| `DBB_MYSQL_TLS_KEY_FILE` | Path to PEM-encoded server key. Must be RSA for the non-TLS `caching_sha2` RSA-public-key path to work. |

If both cert/key paths are empty (and TLS isn't disabled), the proxy auto-generates a self-signed certificate and a fresh RSA-2048 keypair at startup. The same RSA key is reused for the `caching_sha2_password` public-key-retrieval path.

For production, supply a real certificate via the env vars. For development, the auto-generated cert is fine — clients will need `--ssl-mode=DISABLED` or the equivalent skip-verify option (or trust the cert).

Upstream connections **may** use TLS independently — the `servers.ssl_mode` column controls upstream encryption, honored regardless of the client-side TLS state. The policy lives in `upstream.PlanFor` (`internal/proxy/upstream/ssl.go`) and is executed by `upstream.ConnectMySQL` — the same connector the connectivity check runs, so a green check exercises the proxy's exact login:

| `ssl_mode` | Upstream behaviour |
|-----------|--------------------|
| `disable` | plaintext, never offers TLS |
| `allow` | plaintext first; retried with TLS only if the server refuses insecure transport |
| `prefer`, empty | TLS first; redials plaintext only if the server does not support TLS |
| `require` | TLS, **certificate not verified**; fails if the upstream doesn't offer TLS |
| `verify-ca`, `verify-full` | TLS with hostname + chain verification (`ServerName` = the server row's `host`, system root pool, TLS 1.2 floor); fails if the upstream doesn't offer TLS |

Three MySQL-specific notes versus the PG proxy:

- **Opportunistic TLS costs a redial.** go-mysql decides whether to encrypt from the handshake's `CLIENT_SSL` capability, and its option callback runs before that handshake is read, so `prefer` cannot be expressed as a single attempt. Only a *transport* failure may change the encryption of the retry — an authentication failure ends the chain, exactly as libpq's does.
- **`verify-ca` is treated as `verify-full`.** Both verify the hostname (Go's stdlib doesn't cleanly express CA-only verification), and there is no per-server CA bundle yet.
- **What actually happened is recorded.** Because `prefer` is a preference rather than a guarantee, each session stores the outcome in `connections.upstream_tls`; the row's `ssl_mode` alone cannot tell you whether a given session was encrypted.

## Connection Flow

```
┌────────┐                    ┌───────────┐                    ┌──────────────┐
│ Client │                    │   DBBat   │                    │ MySQL upstream│
│(mysql) │                    │  (proxy)  │                    │              │
└───┬────┘                    └─────┬─────┘                    └──────┬───────┘
    │                               │                                 │
    │  1. (connect TCP)             │                                 │
    │──────────────────────────────>│                                 │
    │                               │                                 │
    │  2. Handshake v10             │                                 │
    │     (auth plugin: caching_sha2)                                 │
    │<──────────────────────────────│                                 │
    │                               │                                 │
    │  3. (optional) SSLRequest     │                                 │
    │──────────────────────────────>│ TLS upgrade                     │
    │<══════════════════════════════│                                 │
    │                               │                                 │
    │  4. HandshakeResponse41       │                                 │
    │     (user, db, scramble)      │                                 │
    │──────────────────────────────>│                                 │
    │                               │                                 │
    │  5. AuthMoreData{0x04}        │                                 │
    │<──────────────────────────────│                                 │
    │                               │                                 │
    │  6. cleartext password (TLS)  │                                 │
    │     OR RSA-encrypted (no TLS) │                                 │
    │──────────────────────────────>│ verify against Argon2id          │
    │                               │ (or API key)                    │
    │                               │                                 │
    │                               │  Look up user                   │
    │                               │  Look up database (by db_name)  │
    │                               │  Check active grant             │
    │                               │                                 │
    │                               │  7. Connect to upstream         │
    │                               │     (using stored creds)        │
    │                               │──────────────────────────────>│
    │                               │  8. Upstream handshake +        │
    │                               │     auth complete               │
    │                               │<─────────────────────────────>│
    │  9. OK packet                 │                                 │
    │<──────────────────────────────│                                 │
    │                               │                                 │
    │      === Command phase ===                                      │
    │                               │                                 │
    │  COM_QUERY "SELECT ..."       │  intercept: log + validate      │
    │──────────────────────────────>│  forward                        │
    │                               │──────────────────────────────>│
    │                               │  result rows + EOF              │
    │  result rows + EOF            │  intercept: capture rows        │
    │<──────────────────────────────│<──────────────────────────────│
```

The proxy is transparent for command-phase traffic — packets are forwarded with inspection, never altered. Auth is fully terminated; the upstream sees DBBat as the client.

## MariaDB Support

MariaDB is supported as a distinct protocol value (`mariadb`) alongside `mysql`. Both speak the MySQL wire protocol on the listener, so they share the same proxy code path; the distinction matters for:

- **UI labeling** — the database picker, badges, and placeholders show "MariaDB" explicitly.
- **Default port** — same as MySQL (3306) but surfaced separately for clarity.
- **Upstream auth negotiation** — the go-mysql client handles MariaDB's auth plugin negotiation transparently when connecting upstream. MariaDB 10.4+ defaults to `mysql_native_password` (not `caching_sha2_password`), so this just works.

### MariaDB-specific notes

- **`ed25519` auth plugin (MariaDB only):** the upstream client supports ed25519 for upstream connections if the MariaDB server is configured for it. The proxy itself never advertises ed25519 to clients.
- **`STMT_BULK_EXECUTE` (MariaDB-only command, 0x1A):** not supported. Currently falls into `HandleOtherCommand` and is refused. Clients that issue it (e.g., MariaDB Connector/J in batch-rewrite mode) need to disable batch rewriting.
- **Type representations:** mostly identical to MySQL. Edge cases (DECIMAL precision, JSON variants) inherit whatever go-mysql produces.

## Read-Only Enforcement

Three layers, the first one being the backstop:

1. **Server-side pin.** For a `read_only` grant the proxy issues `SET SESSION TRANSACTION READ ONLY` on the upstream session before the client is told it is connected (MySQL 5.6.5+, MariaDB 10.0+). It sets the default of every later transaction, so a write the text checks miss (a function with side effects, a spelling the classifier does not know) is refused by the server. A session that cannot be pinned fails to connect. The statements that would lift it are refused with `ErrReadOnlyPinBypass`: `READ WRITE` anywhere (`START TRANSACTION READ WRITE`, `SET [SESSION] TRANSACTION READ WRITE`) and any `SET` naming `transaction_read_only` or `tx_read_only` (with or without `@@`/scope). `COM_RESET_CONNECTION` and `COM_CHANGE_USER`, which would reset the session variables, are refused as unknown commands. Reading the variable (`SELECT @@tx_read_only`) stays allowed.
2. **Regex inspection** in the proxy (shared with PG/Oracle): block `INSERT`, `UPDATE`, `DELETE`, `DROP`, `TRUNCATE`, `CREATE`, `ALTER`, `GRANT`, `REVOKE`, `MERGE`, `REPLACE`, `IMPORT` (`IMPORT TABLE FROM '…sdi'`, also refused under `block_ddl`: the session pin is not documented to cover it). Plus MySQL-specific blocks for `LOAD DATA`, `SELECT ... INTO OUTFILE`, `SELECT ... INTO DUMPFILE`. `CALL` is refused under `read_only` (`ErrReadOnlyProcedureCall`): what a procedure does lives in the database, not in the statement.
3. **DBA recommendation** (documented, not enforced): grant the MySQL user used by DBBat read-only privileges (`GRANT SELECT ON db.* TO 'dbbat'@'%'`). This is still the strongest protection.

Not done: a tripwire equivalent to PostgreSQL's (reading the variable back after each statement). MySQL's `SESSION_TRACK_SYSTEM_VARIABLES` can report `transaction_read_only` changes in the OK packet, but go-mysql's client does not expose the session-state info, so it would mean parsing OK packets by hand. Tracked as a possible follow-up, not required while the bypass statements are refused by text.

## MySQL-Specific Blocked Operations

Always blocked, regardless of grant controls (even for non-read-only grants):

| Operation | Why |
|-----------|-----|
| `LOAD DATA INFILE` | Reads files from the MySQL server filesystem |
| `LOAD DATA LOCAL INFILE` | **Server can request the client to upload arbitrary local files** — major data exfiltration vector if upstream is compromised. The proxy refuses the protocol-level `LOCAL_INFILE_REQUEST` (response packet 0xFB) and blocks the SQL pattern. |
| `SELECT ... INTO OUTFILE` | Writes files to the MySQL server filesystem |
| `SELECT ... INTO DUMPFILE` | Same risk |
| `COM_BINLOG_DUMP` / `COM_BINLOG_DUMP_GTID` | Replication protocol — would let a client tail the binlog |
| `COM_REGISTER_SLAVE` | Replication protocol |
| `COM_SHUTDOWN` | Database shutdown |
| `COM_PROCESS_KILL` | Kills other sessions |
| `COM_DEBUG` | Server diagnostics, requires SUPER |
| `STMT_BULK_EXECUTE` (MariaDB) | Not supported by go-mysql server side; refused |

### Switching database mid-session

A dbbat grant is issued on one server row, and `queries` carries no database
column of its own — only `connection_id`, with `connections.database_id` pinned
at auth. A session that moves to another database is therefore not merely
reaching data its grant never covered: every statement it runs afterwards is
*attributed* to the granted database. So a switch is refused outright, whatever
the grant says — a full-write grant on one database is not a grant on another,
which is the same reasoning behind Oracle's `ALTER SESSION SET CONTAINER` block.

A client can ask two ways, and both land on the same decision
(`handler.switchDatabase` in `internal/proxy/mysql/intercept.go`):

| Path | Treatment |
|------|-----------|
| `COM_INIT_DB` | refused unless it names the session's own database; logged either way |
| `USE <db>` as `COM_QUERY` text | same, and answered by the proxy — an allowed `USE` never reaches the upstream |
| `USE <db>` as `COM_STMT_PREPARE` | refused for every target: there is no OK packet to answer a prepare with, and MySQL does not accept `USE` as a preparable statement anyway |
| `PREPARE s FROM '<literal>'` whose literal is a `USE` | refused for every target, same reasoning — see below |

`USE <the granted database>` stays allowed under either name — the dbbat entry's
or the real one — because clients emit it routinely on connect. The comparison
is exact (MySQL's own case sensitivity for database names is
filesystem-dependent, so exact is the fail-closed direction).

The target is parsed off the comment-normalized scratch copy under the **MySQL**
dialect (`internal/proxy/shared/usedb.go`, `sqlcomments.go`), so `USE/**/otherdb`,
`USE # x⏎otherdb` and `USE/*!50100*/otherdb` are all read as the switches they
are. The match is anchored at the start of the statement, which is sound rather
than merely convenient: `USE` can only begin a statement, and the client leg does
not negotiate `CLIENT_MULTI_STATEMENTS`, so one `COM_QUERY` carries one
statement. Anything trailing the target other than a `;` is refused rather than
parsed.

#### MariaDB compound statements

The one exception to "one `COM_QUERY`, one statement" is MariaDB's compound
statement: an anonymous `BEGIN NOT ATOMIC … END` block, or a standalone `IF`,
`CASE`, `LOOP`, `WHILE`, `REPEAT` or `FOR` (optionally labeled). MariaDB runs it
as a single statement, with no `CLIENT_MULTI_STATEMENTS`, yet it holds any number
of statements, none of which starts the text, so the checks above, which read how a
statement starts, would see only its opening keyword. dbbat therefore
recognises one at the start of the text (`mysqlCompoundStatement`, also as a
`PREPARE`/`EXECUTE IMMEDIATE` payload) and:

- refuses it under `read_only`, `block_ddl` and `block_opaque_dynamic_sql`
  (`ErrMySQLCompoundStatement`), the controls that already refuse code dbbat
  cannot check statement by statement (a `CALL`, opaque dynamic SQL);
- under any other grant, lets it run, but re-runs the always-blocked checks that
  are anchored at a statement start (`SHUTDOWN`/`RESTART`, the password change)
  over the whole block, unanchored, so they stay refused inside it. A literal
  spelling one of those words inside a block is refused too, which fails closed.

Plain MySQL has no anonymous compound statement and rejects these at parse.

### Dynamic SQL, and how far the checks reach into it

`PREPARE s FROM 'USE otherdb'` followed by `EXECUTE s` performs exactly the
switch above, one statement later, through text every check around it steps over
— `PREPARE` matches no write keyword, no DDL keyword and no blocked pattern. It
is the MySQL spelling of SQL Server's `EXEC('<literal>')`, MariaDB spells a
one-statement version of it `EXECUTE IMMEDIATE '<literal>'`, and all three are
closed the same way.

`shared.MySQLPreparedStatement` (`internal/proxy/shared/dynamicsql.go`, the one
static reader of dynamic SQL for all three protocols that have it) extracts the
literal — both quote characters, `''` doubling, backslash escapes, comments, case
folding — and the extracted text then goes through **the same checks the outer
statement got**: `shared.ValidateMySQLQuery` (grant controls *and* the
MySQL-specific blocked patterns) plus the `handler.switchDatabase` decision. A
second, laxer rule set for dynamic SQL would turn every control into a
suggestion.

The escapes are **decoded the way the server decodes them**
(`mysqlUnescape`: `\0 \b \n \r \t \Z`, the quotes and the backslash; `\%`
and `\_` keep their backslash; any other `\X` is `X`), so the checked text is
the statement the server prepares. Copying the escaped byte instead read a
leading `\t` (a tab, whitespace to the server) as a `t` glued to the first
keyword, which no rule recognized. dbbat assumes backslash escapes are on, the
server default, and that `"` opens a string.

Because every text check rests on those two assumptions, dbbat **refuses**, on
every grant, a client `SET` that would change them (`ErrMySQLUnsafeSQLMode`):
`NO_BACKSLASH_ESCAPES`, `ANSI_QUOTES` (a backslash does not escape inside a
quoted identifier) and the combination modes that include it (`ANSI`, `ORACLE`,
`MSSQL`, `DB2`, `MAXDB`, `POSTGRESQL`). `ORACLE` also enables anonymous
`BEGIN … END` blocks on MariaDB.

The rule is an allowlist, so it fails closed. An assigned value may be a plain
string literal listing known harmless modes (`'STRICT_TRANS_TABLES'`, `''`), the
session's current `@@sql_mode`, or a `CONCAT` of those, which is what Rails sends
on connect. Anything else is refused: `DEFAULT`, a user variable, a numeric mask,
a `?` parameter, `REPLACE(…)`, adjacent literals, a backslash in the literal. So
the trailing `SET SQL_MODE=@OLD_SQL_MODE` of a `mysqldump` file is refused, and a
client that needs `ANSI_QUOTES` cannot use the proxy with it.

dbbat does not check the mode a session starts in: do not set the *upstream*
server's own default `sql_mode` to one of the refused modes.

| Form | Treatment |
|------|-----------|
| `PREPARE <name> FROM '<literal>'` / `"<literal>"` | statement text extracted, then classified and switch-checked like an ordinary statement |
| `EXECUTE IMMEDIATE '<literal>'` (MariaDB), with or without `USING …` | same |
| `EXECUTE <name>` whose `PREPARE` dbbat read and cleared | allowed |
| `EXECUTE <name>` whose `PREPARE` dbbat could **not** vouch for | refused under `read_only`/`block_ddl`/`block_opaque_dynamic_sql` only — see below |
| `PREPARE … FROM @sql`, `FROM CONCAT('USE ', @db)`, `EXECUTE IMMEDIATE @sql` | refused under `read_only`/`block_ddl`/`block_opaque_dynamic_sql` only, as `ErrDynamicSQLOpaque` |
| a nested `PREPARE`/`EXECUTE`, an unterminated literal, `FROM 'USE ' 'otherdb'` | **refused** whatever the grant says (`ErrPreparedTextNotCheckable` on the switch path, `shared.ErrDynamicSQLNotCheckable` on the control path) |

So `PREPARE s FROM 'DELETE FROM t'` is refused under `read_only` exactly as a
direct `DELETE` is, and `PREPARE s FROM 'DROP TABLE t'` under `block_ddl`. A
benign payload stays allowed: `PREPARE s FROM 'SELECT 1'` runs under a read-only
grant, because this is not a blanket refusal of dynamic SQL.

Unwrapping stops at one level, and stops loudly: a nested `PREPARE` is refused,
not unwrapped again, because stopping *silently* would leave a hole the exact
shape of the one this closes. So is a literal dbbat cannot read whole — MySQL
concatenates adjacent literals, so `FROM 'USE ' 'otherdb'` would leave dbbat
holding half a statement.

#### A payload dbbat cannot read: refused under `read_only`/`block_ddl` (or `block_opaque_dynamic_sql`) only

`PREPARE s FROM @sql` is assembled by the server from values dbbat never sees, so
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
rule is emphatically not "any control is set".

The `EXECUTE <name>` half follows from the same rule. It carries no statement text
at all, so it can only be answered from what the matching `PREPARE` said: the
session remembers which prepared names dbbat read and cleared
(`Session.checkedPrepares`), and under those two controls an `EXECUTE` of any
other name is refused. Checking the `PREPARE` and letting every `EXECUTE` through
would close nothing — a client would only have to build its text with
`PREPARE s FROM @sql` and then run it. Re-preparing a name replaces what it
stands for, so an opaque re-`PREPARE` clears the name rather than leaving a stale
"checked" flag.

What is still out of scope, stated plainly: a stored procedure or function whose
*body* builds SQL is opaque to all of this — dbbat sees the `CALL`, not the body.
A grant is scoped to a server row, and on MySQL that row's reach is whatever the
**upstream credentials** can see; if that boundary matters, constrain the login
dbbat connects with.

One cross-protocol scope note, since the three protocol docs describe one
behaviour and must agree: SQL Server's `EXEC(…) AT <linked_server>` routes a
statement to another server entirely and is **out of scope and unenforced** (see
docs/mssql.md). MySQL's nearest equivalent is a `FEDERATED` table, and it is the
same limitation for the same reason — dbbat proxies one server row and cannot
vouch for what another server runs.

Every such statement is **marked** in `queries`: `dynamic_sql = 'opaque'`,
whether it was forwarded, refused or held for approval — it is a fact about the
statement, and `error` / `approval_status` already say what happened to it
(`PREPARE s FROM @v`, MariaDB's `EXECUTE IMMEDIATE @v`). The marker means "dbbat could not read what ran", never "this
is suspicious". It is computed by `shared.DynamicSQLMarker`, over the same
extractor the controls run, so under a grant without
`block_opaque_dynamic_sql` the marked rows (`GET /api/v1/queries?dynamic_sql=opaque`,
the "Dynamic SQL" filter on the Queries page) are exactly the statements turning
that control on would refuse. `EXECUTE <name>` carries no text, so it is marked from `Session.checkedPrepares`: when the name was prepared **on this session** from text dbbat could not read. An `EXECUTE` of a name never prepared here is not marked — dbbat knows nothing about it, which is a different fact. The marker is taken on the command path when the statement starts, not when its row is written from the result-stream goroutine, so re-preparing the name meanwhile cannot change it. It is sealed by the query chain
(`docs/audit-chain.md`). Rows written before the marker existed carry none:
unmarked means "not flagged", not "no dynamic SQL". A literal payload dbbat read
and checked is not marked, nor is a procedure call.

#### The always-blocked list and SQL built at run time

The always-blocked list (`mysqlBlockedPatterns`: `SHUTDOWN`, `RESTART`, `SET GLOBAL`…) applies to every statement dbbat can read,
including literal dynamic SQL (`PREPARE s FROM 'SHUTDOWN'`): the payload is extracted and checked
under every grant, full write included. In a statement creating a stored program
(`CREATE [DEFINER=…] PROCEDURE|FUNCTION|TRIGGER|EVENT`), `SHUTDOWN`/`RESTART` and
the `ALTER USER … IDENTIFIED` password change are matched anywhere in the text,
not only at a statement start, since the body runs later on `CALL p()` or the
event: `CREATE PROCEDURE p() SHUTDOWN` is refused. A column or literal spelling
`restart` in such a body is refused too, which fails closed. It does **not** reach dynamic SQL built at
run time (`PREPARE s FROM @sql`, `EXECUTE IMMEDIATE @sql`, and `EXECUTE` of a name whose `PREPARE` was opaque) under a grant without `read_only` or `block_ddl`: dbbat cannot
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

## Database Model

No new MySQL-specific columns. The existing `servers` table fields are sufficient:
- `host`, `port`, `database_name`, `username`, `password_encrypted`, `ssl_mode` — all generic
- `protocol` — accepts `mysql` and `mariadb`

The `port` column SQL default of `5432` (PG-centric) was dropped; ports are validated as required at the API layer with protocol-aware suggested defaults (5432/1521/3306).

## Query Logging

Same model as PG/Oracle — every command is logged in the `queries` table with `sql_text`, `executed_at`, `duration_ms`, `rows_affected`, optional `error`. MySQL command coverage:

| MySQL command | Logged as |
|---------------|-----------|
| `COM_QUERY` | SQL text |
| `COM_STMT_PREPARE` | `PREPARE: <sql>` (logged once at prepare time) |
| `COM_STMT_EXECUTE` | The previously-prepared SQL with parameters in `parameters` JSONB |
| `COM_STMT_RESET` / `COM_STMT_CLOSE` | Not logged (housekeeping) |
| `COM_INIT_DB` | `USE <db>` synthetic SQL |
| `COM_PING` | Not logged (keepalive noise) |
| `COM_QUIT` | Not logged (handled by connection close) |

## Result Streaming

Results are relayed as the upstream sends them, never held whole. `COM_QUERY`
and `COM_STMT_EXECUTE` read the upstream with go-mysql's
`ExecuteSelectStreaming`; once the column definitions are in, the handler hands
go-mysql's server side a `StreamResult`, which writes the header and then each
row as the upstream reader passes it over, flushing per row
(`internal/proxy/mysql/stream.go`). At most a handful of rows
(`streamRowBuffer`) sit between the two sockets, so the proxy's memory per
statement is a few rows, whatever the size of the result.

- **Text rows** are relayed byte for byte: the reader is told every column is a
  string, so ZEROFILL padding and the upstream's float formatting are untouched.
- **Binary rows** are decoded and re-encoded by go-mysql
  (`EncodeBinaryFieldValue`, built to round-trip what the client decoded). The
  values are the same; a temporal value may travel in its shortest binary form.
- **Limits apply mid-result.** The limit guard is checked before every row, as
  well as by the watchdog, so `max_bytes_transferred`, expiry, revocation and the
  statement time limit cut a result at the row that crossed them. The session
  is then torn down (the upstream connection is mid-response and cannot be
  reused), with the matching `termination_reason`.
- **Errors mid-result** reach the client as the upstream's ERR packet after the
  rows already sent, which is how MySQL reports them, and the `queries` row
  records the error.
- **A client that stops reading** mid-result ends the upstream read too: the
  session closes both connections rather than draining the rest.
- A client asking for a server-side cursor (`CURSOR_TYPE_READ_ONLY`) gets the
  rows inline, as go-mysql serves any streamed result.
- The `queries` row is written when the upstream's response has been read, so
  its `bytes_transferred` may leave out the last buffered rows and the final
  EOF; they are counted with the next statement, and the session total is exact.

## Result Row Capture

Result rows from both protocol paths are captured, as they are relayed, up to `query_storage.max_result_rows` / `max_result_bytes` (same limits as PG). Those limits bound what is *stored*; what is relayed is never buffered (see Result Streaming).

- **Text protocol** (`COM_QUERY`): each relayed row is decoded with the real column types, so numeric columns become JSON numbers, and string columns UTF-8 strings or base64'd `$bytes`/`$type` markers for binary blobs.
- **Binary protocol** (`COM_STMT_EXECUTE`): go-mysql decodes each column according to its type code before we see it, so the same `rowCapture` path serializes both. Numeric columns become JSON numbers, JSON columns are parsed if valid, blobs are base64-marked, everything else is a string.

Rows are stored in the `query_rows` table as JSONB.

## Implementation Notes

### Reflection-based access to `Conn.salt`

The `caching_sha2_password` non-TLS RSA path needs the 20-byte challenge salt that go-mysql generates when it builds the initial handshake. The library exposes no public accessor, so `cachingsha2.go:readConnSalt` uses `reflect` + `unsafe` to read the unexported `salt` field on `*server.Conn`.

A self-test (`cachingsha2_test.go:TestReadConnSalt_FieldExists`) fails loudly if the field is renamed or removed in a future go-mysql release. This pins behavior to the dependency version in `go.mod`.

If the test fails after a `go.mod` upgrade: either pin go-mysql back, or extend the patch to expose `Salt()` upstream and remove the reflection.

## LOCAL INFILE Defense-in-Depth

`LOAD DATA LOCAL INFILE` is the MySQL feature that lets a server *ask* a connected client to upload an arbitrary local file. A compromised upstream server can issue this request mid-query against any client — including a proxy. Two layers prevent that:

1. **SQL regex** (shared with PG/Oracle) refuses the keyword in inbound client queries.
2. **Capability opt-out**: when the proxy connects upstream it explicitly clears `CLIENT_LOCAL_FILES` from the negotiated capabilities (`upstream.go: c.UnsetCapability(...)`). The upstream then never advertises the feature on this connection, so even a compromised server cannot request a LOCAL INFILE upload through the proxy.

## Known Limitations

- **Stored procedure multi-result-sets:** only the first result set is captured.
- **`query_storage` without limits:** with `max_result_rows` and `max_result_bytes` both unset, the rows *stored* for a statement are kept in memory until it completes, as the rows to store always were. The relay itself never buffers a result (see Result Streaming).
- **`COM_FIELD_LIST`** (deprecated since 5.7) is forwarded but not specially logged.
- **MariaDB `STMT_BULK_EXECUTE`** is refused (clients need to disable batch rewriting).
- **`mysql_native_password`** is intentionally not supported — all modern clients negotiate `caching_sha2_password` instead.
- **A stored procedure or function body that builds SQL** is opaque: dbbat sees the `CALL`, never the body. See "Dynamic SQL, and how far the checks reach into it" for what *is* covered and for the `read_only`/`block_ddl` policy on a payload dbbat cannot read.

## Session Packet Dumps

When `DBB_DUMP_DIR` is set, the MySQL proxy writes a per-session `.pcapng` capture file containing the post-auth command-phase byte stream (matching the PG and Oracle proxies). The filename is the connection UID. Wiring is in `session.go: startDumpIfConfigured` — it swaps the underlying `net.Conn` on the live `packet.Conn` for a `dump.TapConn` after `recordConnection` runs, so the auth handshake itself is never captured. For TLS-upgraded connections the tap sees TLS records, which still preserves timing and packet boundaries.

## Finding a session from performance_schema

Every proxied session's `program_name` connect attribute is dbbat-branded and
carries the connection's own uid, not just the dbbat user's:

```sql
SELECT p.ID, a.ATTR_VALUE AS program_name, p.INFO
FROM performance_schema.processlist p
JOIN performance_schema.session_connect_attrs a
  ON a.PROCESSLIST_ID = p.ID AND a.ATTR_NAME = 'program_name'
WHERE a.ATTR_VALUE LIKE 'dbbat/%';
```

`program_name` reads `dbbat/0.28.1 @florent c=3f9a1c7b2e4d for mysql` — the
`c=` tag is the last 12 hex characters of the connection uid. Paste it (or the
whole `c=...` token) into the connections page's search box, or call
`GET /api/v1/connections?uid_suffix=3f9a1c7b2e4d` directly, to land on the
exact dbbat connection: its queries, its grant, and the Terminate button —
rather than guessing from the username alone, which is ambiguous the moment a
user has more than one session open.

## Statement tagging (`DBB_QUERY_TAGGING`)

`program_name` above answers "which dbbat session is this?", but the slow
query log and `performance_schema.events_statements_*` show statement text,
not connect attributes — and every dbbat session logs in to the target as the
same shared MySQL account from the same host (the proxy). With
`DBB_QUERY_TAGGING=true`, dbbat prepends a
[sqlcommenter](https://google.github.io/sqlcommenter/)-style comment to every
statement it forwards:

```sql
/*dbbat='0.28.1',user='florent',conn='3f9a1c7b2e4d',grant='diag-paris-habitat'*/ SELECT ...
```

`conn=` is the same 12 hex characters as `program_name`'s `c=` tag, so it
feeds the same `GET /api/v1/connections?uid_suffix=` lookup. Off by default —
it changes the bytes the server receives.

The variable is the **deployment default**, not the switch. The `tagging.enabled`
global parameter wins over it when set — in both directions, so a stored `false`
turns tagging off on a deployment that ships `DBB_QUERY_TAGGING=true` — and that
parameter is edited from the Settings page or through
`PUT /api/v1/instance/tagging`, with no restart. The decision is resolved **once
per session, at authentication**: a session already running keeps what it
authenticated under, because a statement tagged on some executions and not
others would get two digests where the point is one.

**Where it is applied.** `COM_QUERY` and `COM_STMT_PREPARE`. `COM_STMT_EXECUTE`
is a binary payload with no statement text at all, and needs none: it runs the
statement prepared (and tagged) by its `COM_STMT_PREPARE`, so the tag is
already in `performance_schema`'s `SQL_TEXT` for it. The text-protocol
`PREPARE ... FROM '<literal>'` / `EXECUTE <name>` pair is tagged on its outer
statement, like anything else sent as `COM_QUERY`.

**What it does not change.** The `queries` table, the tamper-evident audit
chain and the UI's query-text search all hold the **client's** statement,
untagged; every control — `read_only`, `block_ddl`, `block_copy`, the
database-switch scan, the dynamic-SQL checks, approval-hold patterns — runs on
the client's text, before tagging; and dbbat's own `.pcapng` captures tap the
client leg, so the tag does not appear in them either.

**`max_allowed_packet`.** The tag is roughly 90 bytes. A statement that was
already within ~90 bytes of the server's `max_allowed_packet` will now be
rejected with tagging on where it previously squeaked through. There is no
special handling: the limit is the server's, and raising it (or leaving
tagging off) is the operator's call.

**Known limit: the digest.** MySQL's statement digest normalises comments
away, so the digest itself is unaffected and repeated executions keep
aggregating — which is exactly why the tag carries no timestamp and no
per-statement id. The *sample* text stored alongside a digest
(`events_statements_summary_by_digest.QUERY_SAMPLE_TEXT`) is one execution's,
so its tag names whichever session produced that sample rather than all of
them. `events_statements_current`/`_history` and the slow log are exact.

## Testing

### Integration tests

`internal/proxy/mysql/integration_test.go` sits behind the `integration` build tag, so `make test` never runs it. CI runs `go vet -tags integration ./...`, which only proves it compiles — run it for real before trusting it:

```bash
# needs Docker; starts a MySQL upstream + a PostgreSQL container for dbbat's own store
go test -tags integration -timeout 40m ./internal/proxy/mysql/

# run the same matrix against another server version
MYSQL_TEST_IMAGE=mysql:9 MARIADB_TEST_IMAGE=mariadb:11 go test -tags integration -timeout 40m ./internal/proxy/mysql/
```

| Variable | Purpose |
|----------|---------|
| `MYSQL_TEST_IMAGE` | MySQL upstream image (default `mysql:8.4`) |
| `MARIADB_TEST_IMAGE` | MariaDB upstream image for `TestIntegration_MariaDB` (default `mariadb:10.11`) |

The suite covers the TLS handshake, query + prepared-statement (binary row) capture, `read_only` enforcement, `LOAD DATA LOCAL INFILE` blocking, session dumps, and the MariaDB flavour. Both default images have arm64 builds, so it runs unmodified on Apple Silicon (verified on 2026-07-21).

It uses the `testcontainers-go` MySQL module:

```go
container, err := tcmysql.Run(ctx, "mysql:8.4",
    tcmysql.WithDatabase("testdb"),
    tcmysql.WithUsername("root"),
    tcmysql.WithPassword("rootpw"),
)
```

Tested clients (CI matrix):

| Client | Library | Status |
|--------|---------|--------|
| Go | go-sql-driver/mysql | full coverage |
| MySQL CLI | mysql 8.x | manual smoke test |
| Python | PyMySQL | manual smoke test |
| MariaDB CLI | mariadb 10.x | manual smoke test |

For protocol debugging, set `DBB_LOG_LEVEL=debug` to see incoming MySQL commands and forwarded packets.

## Per-statement time limits

**Layer 1** differs by dialect, and neither server accepts the other's name, so
picking wrong means the session fails to start:

- **MySQL**: `SET SESSION max_execution_time = <ms>`. It only covers read-only
  `SELECT`s — every other statement is the watchdog's problem, which is why
  this layer is defense in depth rather than the enforcement.
- **MariaDB**: `SET SESSION max_statement_time = <seconds>` (fractional
  allowed), which covers more than `SELECT`. MariaDB is detected from the
  handshake version banner (`…-MariaDB…`); there is no capability flag for it.

The `SET` is issued immediately after `upstream.ConnectMySQL`, on the
`*client.Conn` the connector returns. It failing is fatal to the session: a
session that could not be pinned would look bounded and not be.

A statement that would change it is refused next to the grant controls in
`runIntercepted`: `SET [SESSION|GLOBAL|PERSIST|…] max_execution_time` /
`max_statement_time` in either `@@`-qualified or bare form. The
`/*+ MAX_EXECUTION_TIME(n) */` optimizer hint is treated differently — a value
*at or below* the limit is allowed, since a client narrowing its own deadline is
the behaviour the limit is trying to encourage; a larger one, or the `0` MySQL
reads as "no limit", is refused. The hint is matched on the **raw** SQL: it
lives inside a comment, which normalization strips.

**Layer 2**, the watchdog, cancels with **`KILL QUERY <upstream connection id>`**
on a fresh upstream connection — the one running the statement is not reading
its socket. The id is `conn.GetConnectionID()`, captured at connect so the
teardown does not race `closeUpstream` nilling the conn. The kill is sent
*before* the sockets are closed: after the close there is still a server-side
thread running a statement nobody will read.
