---
sidebar_position: 4
sidebar_label: Usage ping
title: Anonymous usage ping
description: What the daily anonymous usage ping sends, what it never sends, and how to turn it off.
---

# Anonymous usage ping

:::info On by default, one variable to turn it off

A release build of DBBat sends one small JSON document a day to
`https://usage.dbbat.com/v1/dbbat/pings`. Set
`DBB_I_USE_BUT_DONT_WANT_TO_HELP=true` to stop it. There is no UI switch.

:::

## Why

DBBat is self-hosted, so without a signal nobody knows how many installs exist,
which versions they run, which database protocols they proxy or which features
they turn on. That signal decides what gets built, tested and kept.

## What is sent

One document per install and day, whatever the number of replicas:

```json
{
  "schemaVersion": 1,
  "installUid": "8c1f0e0e-5d0b-4e55-9c0a-2f6f1f0c7a11",
  "date": "2026-12-07T10:00:00Z",
  "version": "0.37.0",
  "context": {
    "commit": "43ca297",
    "firstVersion": "0.35.0",
    "firstInstalledAt": "2026-11-20T09:12:00Z",
    "os": "linux",
    "arch": "amd64",
    "cpus": 4,
    "runtime": "kubernetes",
    "storagePostgresMajor": 16,
    "instances": 2
  },
  "metrics": {
    "users": 12,
    "usersByRole": {
      "admin": 2,
      "connector": 11,
      "viewer": 1
    },
    "servers": 6,
    "serversByProtocol": {
      "mariadb": 0,
      "mongodb": 1,
      "mssql": 0,
      "mysql": 1,
      "oracle": 0,
      "postgresql": 4
    },
    "serversViaTunnel": 2,
    "tunnels": 1,
    "tunnelsByType": {
      "kubernetes": 0,
      "ssh": 1
    },
    "userGroups": 3,
    "serverGroups": 2,
    "grantDefinitions": 4,
    "grantDefinitionsByControl": {
      "block_copy": 0,
      "block_ddl": 2,
      "read_only": 3
    },
    "grantDefinitionsAutoApprove": 1,
    "grantDefinitionsWithQuota": 2,
    "grantDefinitionsWithStatementTimeout": 1,
    "activeGrants": 5,
    "grantRequests30d": 41,
    "apiKeys": 3,
    "identitiesByProvider": {
      "oidc": 10,
      "slack": 0
    },
    "connections24h": 87,
    "connections24hByProtocol": {
      "mariadb": 0,
      "mongodb": 0,
      "mssql": 0,
      "mysql": 7,
      "oracle": 0,
      "postgresql": 80
    },
    "queries24h": 15230,
    "listeners": {
      "mongodb": true,
      "mssql": false,
      "mysql": true,
      "oracle": false,
      "postgresql": true
    },
    "features": {
      "approvals": true,
      "mcp": true,
      "queryTagging": false,
      "queryTaggingOracle": false,
      "dumps": true,
      "dumpUpload": false,
      "archive": false,
      "queryRetention": false,
      "connectionRetention": false,
      "statementTimeout": false,
      "slackNotify": false,
      "slackInteractive": false,
      "slackLogin": false,
      "oidcLogin": true,
      "oidcRoleMapping": false,
      "encryptionKeyFile": false
    }
  }
}
```

- `schemaVersion`: version of the payload, bumped only when a field changes meaning.
- `installUid`: a random identifier generated at first start and kept in the
  storage database. It is not derived from anything on your machine.
- `date`: when the ping was built. `version`: the running DBBat version.
- `context`: facts about the install. The build `commit`; `firstVersion` and
  `firstInstalledAt` (an install that predates the ping reports the creation
  date of its first user and no first version); operating system, architecture
  and CPU count; where it runs (`binary`, `docker`, `podman`, `kubernetes`); the
  major version of the PostgreSQL DBBat stores its own data in; how many DBBat
  processes share that store.
- `metrics`: how many users (per role), database servers (per protocol, and how
  many go through a tunnel), tunnels (per type), user and server groups, grant
  definitions (per control, auto-approved, with a quota, with a statement
  timeout), active grants, grant requests over 30 days, API keys and linked
  identities (per provider) exist; how many sessions were opened and statements
  run over the last 24 hours (per protocol); which protocol listeners and which
  optional features are on. Deleted, archived, revoked and expired rows are not
  counted. A kind that is not built in is summed under `other`.

## What is never sent

Nothing a user or an operator typed: no user name, email, server name, host,
port, database name, username, password, group or grant name, label, statement
or result. Only counts, versions and host facts leave the instance. A test
seeds one of everything with a marker string in every free-text field and fails
if the marker appears anywhere in the report.

## What the receiver does

The receiver is open source:
[github.com/fclairamb/install-pings](https://github.com/fclairamb/install-pings).
It hashes the sender's IP address with a key that changes every day and never
stores the address itself.

If the receiver is unreachable or refuses the ping, DBBat stays silent: no
retry, no alert, the next attempt is 24 hours later. The ping goes through the
standard `HTTPS_PROXY` / `NO_PROXY` variables.

## Read your own payload

An admin can read the exact document that would be sent, with the schedule and
the outcome of the last ping:

```bash
curl -u admin:password https://your-dbbat/api/v1/instance/usage
```

The answer holds `enabled`, `disabled_reason`, `endpoint`, `next_ping_at`,
`last_sent_at`, `last_status` and `payload`. The payload is returned even when
the ping is off, without `installUid`, so you can see what you are refusing.

The first ping goes out 12 hours after the install identifier is created, then
every 24 hours. At startup DBBat logs one line saying whether the ping is on,
and why not when it is off.

## Opt out

```bash
DBB_I_USE_BUT_DONT_WANT_TO_HELP=true
```

Accepted values follow Go's boolean syntax (`true`, `1`, ...). A value that is
not a boolean also turns the ping off. The ping is also off in the `test` and
`demo` run modes and in development builds. `DBB_USAGE_URL` changes the
receiver, for instance to point at your own install-pings.
