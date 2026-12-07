# Configuration

## Optional single sign-on

| Variable | Purpose |
|---|---|
| `WE_OIDC_ISSUER` | Exact trusted issuer URL. HTTPS except for loopback development. Unset disables OIDC. |
| `WE_OIDC_CLIENT_ID` | Required with an issuer. The expected ID-token audience. |
| `WE_OIDC_CLIENT_SECRET` | Confidential client credential, when required by the provider. |
| `WE_OIDC_ALLOW_CIDRS` | Comma-separated private networks allowed for the configured issuer. Discovery, authorization, token exchange and JWKS must use the issuer's origin. Explicit loopback issuers can use loopback without this setting. |
| `WE_OIDC_ALLOW_SIGNUP` | Default `false`. Permit verified new accounts without granting a workspace. Does not override single-user mode. |

For a detached worker, set `WE_WORKER_HEALTH_SOCKET` to an absolute Unix socket path in a directory accessible only to the worker's operating-system user. Set the same path and `WE_ROLE=worker` when running `wrongendpoint-server healthcheck`. The probe checks that the worker has recently polled PostgreSQL and can access its execution tables.

Register `WE_BASE_URL/oidc/callback`. See [account security](authentication.md) before enabling email linking.

The server reads its configuration from environment variables. It validates all of them
at start and stops with a list of every error.

`scripts/init-env.sh` writes a `.env` file with generated secrets for Docker Compose.

## Required

| Variable | Meaning |
|---|---|
| `WE_DATABASE_URL` | PostgreSQL connection URL. PostgreSQL 15 or later. The `pg_trgm` extension must be available |
| `WE_SECRET_KEY` | 32 random bytes, base64. Encrypts signing secrets and destination credentials. Generate: `openssl rand -base64 32` |

**Keep `WE_SECRET_KEY`.** Without it, stored secrets cannot be decrypted. Back it up
separately from the database.

## Addresses

| Variable | Default | Meaning |
|---|---|---|
| `WE_LISTEN_ADDR` | `:8080` | Address the server listens on |
| `WE_BASE_URL` | `http://localhost:8080` | Public URL of the application and the API |
| `WE_INGEST_BASE_URL` | same as `WE_BASE_URL` | Public URL of ingest and mock endpoints. Set a separate hostname on shared installations |
| `WE_TRUSTED_PROXIES` | empty | CIDR list. `X-Forwarded-For` is used only when the direct peer is in this list |
| `WE_COOKIE_SECURE` | `true` when `WE_BASE_URL` is https | Sets the `Secure` flag of the session cookie |

## Accounts

| Variable | Default | Meaning |
|---|---|---|
| `WE_SINGLE_USER` | `false` | `true`: one account, registration closed |
| `WE_REGISTRATION` | `invite` | `closed`, `invite` or `open` |
| `WE_SETUP_TOKEN` | empty | Token that the first account must give at `/setup`. Set it on any reachable installation |

## Process role

| Variable | Default | Meaning |
|---|---|---|
| `WE_ROLE` | `all` | `all`, `api` (HTTP only) or `worker` (delivery engine and janitor only) |
| `WE_WORKER_CONCURRENCY` | `32` | Deliveries in flight in one worker process. 1 to 1024 |
| `WE_WORKER_POLL_INTERVAL_MS` | `1000` | Fallback poll interval of the delivery engine. 50 to 60000 |
| `WE_LEASE_MARGIN_SECONDS` | `30` | Added to the destination timeout to form the lease. 1 to 3600 |
| `WE_SHUTDOWN_GRACE_SECONDS` | `25` | Time that in-flight deliveries get to finish at shutdown |
| `WE_DB_MAX_CONNS` | `20` | Size of the database connection pool; must fit a positive signed 32-bit integer |
| `WE_JANITOR_INTERVAL_SECONDS` | `60` | Interval of retention and housekeeping |

## Outbound network policy

| Variable | Default | Meaning |
|---|---|---|
| `WE_OUTBOUND_MODE` | `strict` | `strict`: only public addresses. `trusted`: private and loopback addresses are allowed. Cloud metadata addresses are refused in both modes |
| `WE_OUTBOUND_ALLOW_CIDRS` | empty | Ranges that are allowed in addition, for example one internal subnet in `strict` mode |
| `WE_OUTBOUND_DENY_CIDRS` | empty | Ranges that are always refused. Takes precedence |
| `WE_OUTBOUND_ALLOW_PORTS` | empty | Allowed ports. Empty: 80 and 443 in `strict` mode, any port in `trusted` mode |
| `WE_OUTBOUND_ALLOW_HOSTS` | empty | If set, only these host names are allowed |
| `WE_OUTBOUND_REQUIRE_HTTPS` | `false` | Refuse `http://` destinations |
| `WE_DESTINATION_VERIFICATION` | `required` | Destinations must prove ownership for their URL and credential revision. Proof expires after 30 days. Changing the URL or credentials requires a new challenge. `off` is an explicit compatibility setting. Demo mode uses the built-in sink. |

## Limits and defaults for new workspaces

| Variable | Default | Meaning |
|---|---|---|
| `WE_MAX_BODY_BYTES` | `1048576` | Largest request body that ingest accepts. 1 KiB to 32 MiB |
| `WE_DEFAULT_RETENTION_DAYS` | `30` | Event retention |
| `WE_DEFAULT_MAX_EVENTS` | `1000000` | Event quota |
| `WE_DEFAULT_MAX_STORAGE_MB` | `5120` | Storage quota for event bodies |
| `WE_DEFAULT_INGEST_RATE_PER_SEC` | `100` | Ingest rate limit for each endpoint |
| `WE_API_RATE_PER_SEC` | `50` | API requests per second for each client address. The burst is four times this value |
| `WE_RESPONSE_CAPTURE_BYTES` | `65536` | Bytes of a destination response that are stored with an attempt |

Workspace administrators can change the retention of their workspace. Only instance
administrators can change the quotas and the ingest rate of a workspace.

## Observability

| Variable | Default | Meaning |
|---|---|---|
| `WE_LOG_LEVEL` | `info` | `debug`, `info`, `warn`, `error` |
| `WE_LOG_FORMAT` | `json` | `json` or `text` |
| `WE_METRICS_TOKEN` | empty | If set, `/metrics` needs `Authorization: Bearer <token>`. If empty, `/metrics` answers only requests from loopback addresses |

## Demo mode

| Variable | Default | Meaning |
|---|---|---|
| `WE_DEMO` | `false` | Each visitor gets a temporary workspace with synthetic data. Forwarding is restricted to the built-in sink |
| `WE_DEMO_TTL_MINUTES` | `120` | Lifetime of a demo workspace |

## Docker Compose variables

These are read by `docker-compose.yml`, not by the server.

| Variable | Default | Meaning |
|---|---|---|
| `POSTGRES_PASSWORD` | none | Password of the bundled PostgreSQL |
| `WE_PUBLISH` | `127.0.0.1:8080` | Host address and port that the server is published on |
| `WE_VERSION` | `local` | Image tag |

## CLI

| Variable | Meaning |
|---|---|
| `WRONGENDPOINT_URL` | Installation URL |
| `WRONGENDPOINT_TOKEN` | API token |
| `WRONGENDPOINT_SIGNING_SECRET` | Signing secret for `wrongendpoint test run` |
