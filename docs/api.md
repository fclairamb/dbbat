# DBBat REST API

This document provides a quick reference for the DBBat REST API. For the complete specification, see the [OpenAPI documentation](/api/docs).

## Base URL

All API endpoints are versioned under `/api/v1/`.

## Authentication

### Authentication Methods

| Method | Header | Description |
|--------|--------|-------------|
| Basic Auth | `Authorization: Basic <base64(user:pass)>` | Username/password authentication |
| Bearer Token | `Authorization: Bearer <token>` | Web session or API key |

### Token Types

| Type | Prefix | Duration | Use Case |
|------|--------|----------|----------|
| Web Session | `web_` | 1 hour | Frontend login |
| API Key | `dbb_` | Configurable | Programmatic access |

### Environment Variables for Clients

Scripts, CI jobs, and SQL clients talking to dbbat should standardize on
three env vars instead of inventing their own:

| Variable | Meaning | Needed for |
|----------|---------|-----------|
| `DBBAT_API_KEY` | The `dbb_…` API key | REST calls (Bearer token) and SQL connections (as the password) |
| `DBBAT_USER` | The dbbat username the key belongs to | SQL connections through the proxy (the key is only valid for its owner) |
| `DBBAT_URL` | API/UI base URL, e.g. `https://dbbat.example.com` | REST calls and deep links |

The API Keys page shows a ready-to-copy `export` snippet for all three when
a new key is created.

### Getting Started

1. **Initial Setup**: Login with default admin credentials (`admin`/`admin`)
2. **Change Password**: Required before any other operations
3. **Create API Key**: For programmatic access (web sessions or basic auth only)
4. **Use API Key**: For all subsequent management operations

```bash
# 1. Change the default admin password (required first)
curl -X PUT http://localhost:8080/api/v1/auth/password \
  -H "Content-Type: application/json" \
  -d '{"username": "admin", "current_password": "admin", "new_password": "NewSecurePassword123!"}'

# 2. Login to get a web session
TOKEN=$(curl -s -X POST http://localhost:8080/api/v1/auth/login \
  -H "Content-Type: application/json" \
  -d '{"username": "admin", "password": "NewSecurePassword123!"}' | jq -r '.token')

# 3. Create an API key for programmatic access
API_KEY=$(curl -s -X POST http://localhost:8080/api/v1/keys \
  -H "Authorization: Bearer $TOKEN" \
  -H "Content-Type: application/json" \
  -d '{"name": "my-api-key"}' | jq -r '.key')

# 4. Use the API key for subsequent requests
curl -H "Authorization: Bearer $API_KEY" http://localhost:8080/api/v1/users
```

### API Key Restrictions

API keys **cannot**:
- Create other API keys
- Revoke API keys

These operations require a web session token or basic auth.

## Entity Identifiers

All entities use **UUIDs** as their primary identifier:

| Entity | Field | Example |
|--------|-------|---------|
| User | `uid` | `550e8400-e29b-41d4-a716-446655440000` |
| Database | `uid` | `6ba7b810-9dad-11d1-80b4-00c04fd430c8` |
| Grant | `uid` | `6ba7b811-9dad-11d1-80b4-00c04fd430c8` |
| Connection | `uid` | `6ba7b812-9dad-11d1-80b4-00c04fd430c8` |
| Query | `uid` | `6ba7b813-9dad-11d1-80b4-00c04fd430c8` |
| API Key | `id` | `6ba7b814-9dad-11d1-80b4-00c04fd430c8` |

## Endpoints Summary

### Health & Version
| Method | Endpoint | Description | Auth |
|--------|----------|-------------|------|
| GET | `/health` | Health check | No |
| GET | `/version` | Version info | No |

### Authentication
| Method | Endpoint | Description | Auth |
|--------|----------|-------------|------|
| POST | `/auth/login` | Login (returns web session) | No |
| POST | `/auth/logout` | Logout (revokes session) | Yes |
| GET | `/auth/me` | Current user info | Yes |
| PUT | `/auth/password` | Change password (pre-login) | No |

### Users
| Method | Endpoint | Description | Auth | Role |
|--------|----------|-------------|------|------|
| POST | `/users` | Create user | Yes | Admin |
| GET | `/users` | List users | Yes | Any |
| GET | `/users/{uid}` | Get user | Yes | Any |
| PUT | `/users/{uid}` | Update user | Yes | Admin* |
| DELETE | `/users/{uid}` | Delete user | Yes | Admin |
| PUT | `/users/{uid}/password` | Change password | No** | Any |

*Non-admins can only update their own password
**Requires username/password in request body for re-authentication

### Databases
| Method | Endpoint | Description | Auth | Role |
|--------|----------|-------------|------|------|
| POST | `/databases` | Create database config | Yes | Admin |
| GET | `/databases` | List databases | Yes | Any |
| GET | `/databases/{uid}` | Get database | Yes | Any |
| PUT | `/databases/{uid}` | Update database | Yes | Admin |
| DELETE | `/databases/{uid}` | Delete database | Yes | Admin |

### Grants
| Method | Endpoint | Description | Auth | Role |
|--------|----------|-------------|------|------|
| POST | `/grants` | Assign a grant definition to a user + database | Yes | Admin |
| GET | `/grants` | List grants | Yes | Any |
| GET | `/grants/{uid}` | Get grant | Yes | Any |
| DELETE | `/grants/{uid}` | Revoke grant | Yes | Admin |

### API Keys
| Method | Endpoint | Description | Auth | Restriction |
|--------|----------|-------------|------|-------------|
| POST | `/keys` | Create API key | Yes | Web session or Basic Auth only |
| GET | `/keys` | List API keys | Yes | - |
| GET | `/keys/{id}` | Get API key | Yes | - |
| DELETE | `/keys/{id}` | Revoke API key | Yes | Web session or Basic Auth only |

### Observability
| Method | Endpoint | Description | Auth | Role |
|--------|----------|-------------|------|------|
| GET | `/connections` | List connections | Yes | Admin/Viewer |
| GET | `/queries` | List queries | Yes | Admin/Viewer |
| GET | `/queries/{uid}` | Get query details | Yes | Admin/Viewer |
| GET | `/queries/{uid}/rows` | Get query result rows | Yes | Admin/Viewer |
| GET | `/audit` | List audit events | Yes | Admin/Viewer |

## Query Result Rows

Query result rows are **not** included in the query listing or detail responses. They must be fetched separately using the `/queries/{uid}/rows` endpoint.

### Pagination

The rows endpoint uses cursor-based pagination with two limits:
- Maximum 1000 rows per response
- Maximum 1MB of row data per response

The response stops at whichever limit is reached first.

```bash
# Get first page of rows
curl -H "Authorization: Bearer $API_KEY" \
  "http://localhost:8080/api/v1/queries/{query_uid}/rows?limit=100"

# Response includes next_cursor for pagination
{
  "rows": [...],
  "next_cursor": "eyJyb3dfbnVtYmVyIjoxMDB9",
  "has_more": true,
  "total_rows": 500
}

# Get next page using cursor
curl -H "Authorization: Bearer $API_KEY" \
  "http://localhost:8080/api/v1/queries/{query_uid}/rows?cursor=eyJyb3dfbnVtYmVyIjoxMDB9"
```

## Common Workflows

### Create a User and Grant Access

```bash
# Create a user
USER_UID=$(curl -s -X POST http://localhost:8080/api/v1/users \
  -H "Authorization: Bearer $API_KEY" \
  -H "Content-Type: application/json" \
  -d '{"username": "developer", "password": "TempPass123!", "roles": ["connector"]}' \
  | jq -r '.uid')

# Create a database configuration
DB_UID=$(curl -s -X POST http://localhost:8080/api/v1/databases \
  -H "Authorization: Bearer $API_KEY" \
  -H "Content-Type: application/json" \
  -d '{
    "name": "production",
    "host": "db.example.com",
    "port": 5432,
    "database_name": "myapp",
    "username": "readonly_user",
    "password": "dbpassword",
    "ssl_mode": "require"
  }' | jq -r '.uid')

# Define the shape of the access once (controls, quotas, how long it lasts).
# Grants are instances of a definition — there is no ad-hoc grant creation.
curl -X POST http://localhost:8080/api/v1/grant-definitions \
  -H "Authorization: Bearer $API_KEY" \
  -H "Content-Type: application/json" \
  -d '{
    "name": "Read-only 24h",
    "slug": "read-only-24h",
    "duration_seconds": 86400,
    "controls": ["read_only"],
    "max_query_counts": 1000
  }'

# Assign it to a user on a database (the slug works anywhere the uid does)
curl -X POST http://localhost:8080/api/v1/grants \
  -H "Authorization: Bearer $API_KEY" \
  -H "Content-Type: application/json" \
  -d "{
    \"grant_definition_id\": \"read-only-24h\",
    \"user_id\": \"$USER_UID\",
    \"database_id\": \"$DB_UID\"
  }"
```

### View Query History

```bash
# List recent queries
curl -H "Authorization: Bearer $API_KEY" \
  "http://localhost:8080/api/v1/queries?limit=10"

# Get details for a specific query
curl -H "Authorization: Bearer $API_KEY" \
  "http://localhost:8080/api/v1/queries/{query_uid}"

# Get the result rows (separate request)
curl -H "Authorization: Bearer $API_KEY" \
  "http://localhost:8080/api/v1/queries/{query_uid}/rows"
```

## Rate Limiting

All authenticated endpoints are rate-limited. Response headers include:

| Header | Description |
|--------|-------------|
| `X-RateLimit-Limit` | Maximum requests per minute |
| `X-RateLimit-Remaining` | Remaining requests in current window |
| `X-RateLimit-Reset` | Unix timestamp when limit resets |

### Authentication Rate Limiting

Failed login attempts trigger exponential backoff:

| Failures | Delay |
|----------|-------|
| 1-2 | None |
| 3-4 | 5 seconds |
| 5-6 | 30 seconds |
| 7-9 | 2 minutes |
| 10+ | 5 minutes |

The backoff is counted per **username and source address** together, so failures from one address
back off that address only: a stranger who knows a username (`admin` always exists) cannot keep the
account locked out for its owner. Three more limits sit on top:

- A failure budget of **20 failed password checks per source address in any 2 minutes**, whatever
  the usernames, against spraying one password over many accounts from one source. Past it the
  address is refused for every username, before the password is checked, until its oldest failure
  leaves the window. It covers every place that checks a dbbat password: `POST /auth/login`, both
  password-change routes, HTTP Basic Auth and the database listeners. Only failures count, so a
  client that authenticates correctly on every request is never slowed down, and a correct login
  does not clear it.
- `POST /auth/login`, `PUT /auth/password` and `PUT /users/:uid/password` are also rate limited per
  address before any credential is checked (the anonymous limit, `DBB_RATE_LIMIT_*`).
- A coarse ceiling of **100 failures per hour per username**, from all addresses together, blocks
  password login for that username everywhere until the hour is over. It is a backstop against
  guessing spread over many addresses, and reaching it is logged at WARN and written to the audit
  log as `auth.failure_ceiling`.

## Error Responses

All errors follow a consistent format:

```json
{
  "code": "ERROR_CODE",
  "message": "Human-readable description",
  "detail": "Additional context (optional)",
  "retry_after": 30
}
```

`retry_after` is only present on rate-limited (429) responses, which also
carry a `Retry-After` header.

### Common Error Codes

| Code | HTTP Status | Description |
|------|-------------|-------------|
| `VALIDATION_ERROR` | 400 | Invalid input |
| `WEAK_PASSWORD` | 400 | Password doesn't meet requirements |
| `UNAUTHORIZED` | 401 | Missing or invalid authentication |
| `INVALID_CREDENTIALS` | 401 | Wrong username or password |
| `FORBIDDEN` | 403 | Insufficient permissions |
| `PASSWORD_CHANGE_REQUIRED` | 403 | Must change initial password |
| `NOT_FOUND` | 404 | Resource not found |
| `RATE_LIMITED` | 429 | Too many requests — retry after `retry_after` seconds |
| `INTERNAL_ERROR` | 500 | Unexpected server error |

## Roles

| Role | Description |
|------|-------------|
| `admin` | Full access to all resources and operations |
| `viewer` | Read-only access to observability data |
| `connector` | Can connect to databases through the proxies, on the databases it holds an active grant on. Required to open any proxy session (MCP included): an account without it is refused even with a live grant, so removing it is how an administrator locks someone out. Removing it (or deleting the account) also ends the sessions the account already has open, on every replica, within one termination poll tick (2 s), recorded as `connector_role_removed` |

Users can have multiple roles. The most permissive role applies.
