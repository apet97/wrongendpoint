# Architecture

This document describes how WrongEndpoint is built and why. Read it before you change
the delivery engine, the ingest path or the outbound HTTP client.

## Summary

- One Go server binary and one PostgreSQL database. No other infrastructure.
- The server is a modular monolith. `WE_ROLE` selects what a process does: `all`, `api`
  or `worker`.
- PostgreSQL holds all state, including the delivery queue.
- The web application is a React single-page application. The server binary embeds it.
- The CLI, the TypeScript SDK, the Go client and the MCP server use only the public REST
  API.

```
                  ┌──────────────────────────── wrongendpoint-server ────────────────────────────┐
 webhook sender ─▶│ /in/{token}   ingest ──┐                                                     │
 API client     ─▶│ /mock/{token} mocks    │ one transaction: event + deliveries                 │
 browser, CLI,  ─▶│ /api/v1/*     REST API ├──────────────▶ PostgreSQL ◀──── delivery engine ────┼─▶ destinations
 SDK, MCP         │ /api/v1/stream  SSE ◀──┘  LISTEN/NOTIFY     ▲            (claim, send,       │   (through the
                  │ /metrics /healthz /readyz                   └─ janitor    complete, reap)    │    outbound guard)
                  └──────────────────────────────────────────────────────────────────────────────┘
```

## Repository layout

| Path | Content |
|---|---|
| `cmd/wrongendpoint-server` | Server binary: `serve`, `migrate`, `init`, `seed`, `cleanup`, `openapi`, `healthcheck`, `version` |
| `cmd/wrongendpoint` | CLI binary, including `wrongendpoint mcp` |
| `internal/httpapi` | REST API (Huma, code-first OpenAPI 3.1), middleware, sessions, demo mode |
| `internal/ingest` | Webhook capture |
| `internal/delivery` | Delivery engine and retry policy |
| `internal/outbound` | The only HTTP client that may contact user-defined URLs |
| `internal/signature` | Signature verification and signing |
| `internal/rules` | CEL filters, transformations, templates, JSON path |
| `internal/mock` | Mock endpoints and OpenAPI import |
| `internal/store` | Database operations. Tenant-facing resource queries check workspace scope; instance identity and cross-workspace worker tasks have separate authority |
| `internal/db` | Connection pool and embedded migrations |
| `internal/lifecycle` | Janitor: retention, housekeeping, queue metrics |
| `internal/live` | Fan-out of PostgreSQL notifications to server-sent events |
| `internal/secrets`, `internal/auth`, `internal/redact` | Encryption, passwords and permissions, redaction |
| `pkg/api`, `pkg/client` | Public API types and the Go client |
| `sdk/typescript` | TypeScript SDK. Types are generated from `api/openapi.yaml` |
| `web` | React application. Builds into `internal/web/dist` |
| `e2e`, `bench`, `spec/tla` | Playwright tests, load test, TLA+ model |

## Data model

Tenant resources carry `workspace_id`. Composite foreign keys reject cross-workspace references between resources such as routes and destinations. Some dependent state has exactly one owning resource: for example, a circuit breaker is keyed by its destination's primary key. Instance identity state is separate from workspace membership.

Main tables:

- `users`, `sessions`, `workspaces`, `memberships`, `invitations`, `api_tokens`, `audit_log`
- `projects`, `endpoints`, `endpoint_secrets`, `events`
- `destinations`, `destination_state`, `routes`, `route_destinations`
- `deliveries`, `delivery_attempts`, `replays`
- `mocks`, `mock_rules`, `test_cases`, `test_runs`
- `idempotency_keys`, `workspace_usage`

Identifiers are UUIDv7. They sort by creation time, so the primary key index also serves
time-ordered lists and cursor pagination.

## Ingest path

1. The request arrives at `/in/{token}`. The token identifies the endpoint.
2. The server checks the trusted-proxy client address against the endpoint's CIDRs, then applies the body size, rate and quota limits. It rechecks the address at insertion and uses the workspace encryption setting for the new row.
3. The server reads the exact body bytes. It does not parse or change them.
4. The server verifies the signature, if the endpoint has a verification policy.
5. The server evaluates the routes of the endpoint: CEL filter, then transformation.
6. The server writes the event row and one delivery row per matching destination in one
   transaction.
7. The server answers the sender with the configured response.
8. After the commit, the server sends a `pg_notify`. The live stream and the delivery
   engine react to it.

Result: when the sender receives a 2xx answer, the event and its deliveries are durable.
A crash after step 6 loses nothing.

Tradeoff: every capture costs one synchronous commit. The measured rate is in
[bench/results/RESULTS.md](../bench/results/RESULTS.md). A design with an in-memory
buffer would be faster and could lose acknowledged events. We chose durability.

## Delivery engine

The `deliveries` table is the queue. We did not add a message broker, for three reasons:

- The event and its deliveries must commit together. With a broker this needs an outbox,
  which is a queue table again.
- Operators can inspect and repair the queue with SQL.
- One dependency less to operate and to back up.

### States

```
pending ──claim──▶ running ──2xx──────────────────▶ succeeded
   ▲                  │
   │                  ├─ retryable failure, budget left ─▶ pending (after backoff)
   │                  ├─ other failure or budget used ───▶ dead
   │                  └─ lease expired (reaper) ─────────▶ pending or dead
   └── operator retry ◀── dead, cancelled ◀── cancel (from pending or running)
```

### Claim

A worker claims work for one destination at a time:

1. It takes a transaction-level advisory lock for the destination. Claims for one
   destination are therefore serialized across all worker processes.
2. It counts running deliveries and applies the rate limit (GCRA). The concurrency limit
   counts deliveries in the state `running`, not requests in flight. A cancel, a late
   success or an expired lease frees a slot at once, while the request of that attempt
   can still be in flight. The destination can then briefly see more concurrent requests
   than the limit.
3. It selects due rows with `FOR NO KEY UPDATE SKIP LOCKED`, sets `status = 'running'`,
   increments `attempt_count`, and sets `lease_owner` and `lease_expires_at`.
4. It commits. The transaction is short. No database transaction is open while the HTTP
   request runs.

### Optional destination circuit breaker

Set `circuit_breaker` on a destination to `{"consecutive_failures":3,"cooldown_seconds":60}` to stop new claims after three consecutive failed attempts. Both values must be positive, or both zero to disable. Limits are 1,000 failures and 86,400 seconds. The default is disabled. A successful ordinary attempt resets the closed circuit's streak. An open circuit waits for cooldown. A half-open circuit waits for older slots to drain, then reserves one probe in the claim transaction. A successful probe closes it. A failed probe opens it again. If the worker disappears, another probe can be claimed after lease expiry. Health reports `circuit_state` and `open_until`. Pausing, rate limits, retry budgets and delivery status remain independent.

### Completion and fencing

The worker records the outcome with an update that is fenced on
`(status = 'running', lease_owner, attempt_count)`. If the fence does not match, the
worker lost its lease. Its result does not change the delivery.

The completion transaction locks the delivery row before the attempt row. Cancel, the
reaper and retention lock in the same order, so they cannot deadlock.

One exception: a late 2xx. If the destination accepted the delivery, that is a fact that
no later attempt can change. A late success therefore finishes the delivery while it is
`pending` or `running`, also when a newer attempt is in flight. That attempt then fails
its own fence and records only its attempt row. A late success never re-opens a `dead` or
`cancelled` delivery.

A worker without the lease can thus do one thing only: report a real success. It cannot
requeue or dead-letter a delivery.

### Crash recovery

A reaper finds rows with `status = 'running'` and an expired lease. It marks the attempt
`lost` and sets the delivery to `pending` (with backoff) or `dead`. The lease is the
destination timeout plus `WE_LEASE_MARGIN_SECONDS`.

### Retention and deletion

Retention and the delete operation remove an event only when none of its deliveries is
`pending` or `running`; the cascade removes the finished deliveries. They lock the events
first and check in a later statement, because a statement sees only what was committed
when it started. An operator retry locks the event before it re-opens a delivery, so a
retry and a deletion of the same event cannot overlap.

### Guarantees

- **At-least-once.** A delivery that was accepted at ingest is sent until it succeeds,
  is dead-lettered, or is cancelled. A crash cannot lose it.
- **Not exactly-once.** If a worker stops after the destination processed the request and
  before the outcome was recorded, the request is sent again. Each request carries
  `X-Wrongendpoint-Delivery-Id`. A destination must use it to deduplicate.
- **No ordering guarantee.** Deliveries to one destination can arrive out of order,
  because of retries and concurrency. Set the destination concurrency to 1 to reduce
  reordering. Retries can still reorder.

The TLA+ model in [spec/tla](../spec/tla/README.md) checks the fence, the budget and the
liveness of this state machine. The integration tests check the same properties on the
real SQL. A fault-injection test kills and freezes real processes and PostgreSQL under
load and then checks 16 invariants. See [failure-testing.md](failure-testing.md).

### Retry policy

Each destination has a policy: maximum attempts, initial backoff, multiplier, maximum
backoff, maximum age, the status codes to retry, and whether to retry network errors.
Backoff is exponential with a configurable jitter fraction. `Retry-After` is honored up to the maximum backoff. A `508`
answer and a request that the outbound policy blocked are never retried.

## Outbound requests

Every request to a user-defined URL goes through `internal/outbound`: deliveries,
destination tests, ownership checks and test cases that target a destination.

- The policy check runs in the dialer `Control` hook, on the resolved IP address, at
  connection time. A DNS answer that changes between validation and connection (DNS
  rebinding) cannot bypass it.
- Redirects are not followed. Environment proxy settings are ignored.
- Response bodies are read up to a limit. Timeouts apply to connect, headers and body.

See [threat-model.md](threat-model.md) for the policy details.

## Live updates

After a commit, the server calls `pg_notify` with a small payload. One connection per
process listens and passes the notifications to an in-process hub. The hub coalesces
them and feeds the server-sent event stream at `/api/v1/stream`. The stream does not
replay old messages. After a reconnect, a client gets the events it missed from
`GET /api/v1/events?after=<last id>`. The web application and `wrongendpoint listen` do
this. If a subscriber is too slow, the server sends a `resync` message and the client
reloads its lists.

Tradeoff: notifications are a hint, not a queue. If one is lost, the client catches up on
the next poll or reconnect. The delivery engine also polls (`WE_WORKER_POLL_INTERVAL_MS`).

## API

- The REST API is defined in Go with Huma. The OpenAPI 3.1 document is generated from the
  code. A test fails if `api/openapi.yaml` is out of date.
- Errors use `application/problem+json` with a stable `code` and a `request_id`.
- Lists use cursor pagination.
- `Idempotency-Key` is supported on operations that create resources or send requests.
- Every operation declares the permission it needs. A test fails if one does not.

## Rules engine

Filters and transformations use CEL (`cel-go`). We chose it because it has a cost limit
and can be interrupted. An expression cannot loop without bound, and a slow expression is
stopped. Expressions have no I/O.

## Web application

React 19, TypeScript, Vite, TanStack Query. No component library and no CSS framework:
the styles are in one hand-written file, `web/src/styles.css`. Long lists are
virtualized. The application uses the TypeScript SDK sources directly, so the UI and the
SDK cannot drift apart.

## Scaling

One process with `WE_ROLE=all` is the default. To scale:

- Run several `api` processes behind a load balancer. They are stateless.
- Run several `worker` processes. Claims are safe across processes.
- PostgreSQL is the limit. Move it to a larger machine first.

What we did not build: sharding, partitioning of the events table, read replicas. For
high volume with long retention, partition `events` by time. See
[operations.md](operations.md).

## Decisions and their cost

| Decision | Benefit | Cost |
|---|---|---|
| PostgreSQL as the only infrastructure | Simple install, transactional queue | Throughput is limited by one database |
| Synchronous commit before the acknowledgement | No acknowledged event is lost | Higher latency per capture |
| Queue in a table | Atomic with the event, inspectable | Needs vacuum. Not suited to very high rates |
| CEL for rules | Bounded cost, no I/O | Less familiar than JavaScript |
| Code-first OpenAPI | The document cannot drift from the code | The API shape follows Go types |
| Hand-written CSS | Small bundle, full control | More CSS to maintain |
| Events table not partitioned | Simple schema and queries | Retention deletes rows in batches |
