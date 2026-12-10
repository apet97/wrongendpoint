# Operations

This guide is for the person who runs a WrongEndpoint installation.

## Install with Docker Compose

Requirements: Docker with the Compose plugin, `openssl`, 1 GB of free memory.

```sh
git clone https://github.com/apet97/wrongendpoint.git
cd wrongendpoint
scripts/init-env.sh                # writes .env with generated secrets
docker compose up -d --build
```

Open `http://localhost:8080/setup`. Read `WE_SETUP_TOKEN` from the owner-only
`.env` file and enter it to create the first instance administrator.

For a binary installation, `wrongendpoint-server init` creates the same private
configuration file. Supply its values to the service through its environment.
If you already have a configuration, preserve its encryption key and database
password and add a randomly generated `WE_SETUP_TOKEN` to it. API and combined
servers require this token until an instance administrator exists. If an older
installation has only ordinary users, use an unused email address at `/setup`
to create its administrator. Registration opens according to the installation's
policy after setup. You can then remove the token from the service environment
and restart.

The server is published on `127.0.0.1:8080` only. To reach it from other machines, put a
reverse proxy with TLS in front of it.

### Verify the installation

```sh
curl -fsS http://localhost:8080/readyz        # {"status":"ready"}
docker compose ps                             # both services "healthy"
```

Then create an endpoint in the application and send a request to its URL:

```sh
curl -X POST -H 'Content-Type: application/json' -d '{"hello":"world"}' <endpoint URL>
```

The event appears in the inbox without a page reload.

## Recover a test request or alert with a lost response

Send an `Idempotency-Key` with destination tests or runs of saved destination tests. Reuse the same key to recover the operation without another request to the receiver. For a saved test, a caller with test history access receives the recorded result when available, including its assertions. If the result is unavailable, recovery returns the receiver operation and its disposition. The response includes the operation and transmission IDs when a transmission was reserved. Alert operations use the ID of their firing in alert history.

A workspace administrator with `effects:reconcile` can find held synchronous operations at `GET /api/v1/effects/held`. The receiver gets the operation ID, transmission ID and generation in the `X-WrongEndpoint-Effect-Id`, `X-WrongEndpoint-Transmission-Id` and `X-WrongEndpoint-Effect-Generation` headers. These identify the exact send in the independent receipt for `POST /api/v1/effects/{id}/reconcile`. A hold stays open until a valid receipt establishes whether the receiver applied the request.

## TLS and a public hostname

`deploy/compose.caddy.yml` adds Caddy with automatic certificates. Use two hostnames: one
for the application and one for ingest and mock endpoints.

1. Point both DNS names at the server.
2. In `.env`, set:
   ```
   WE_BASE_URL=https://hooks.example.com
   WE_INGEST_BASE_URL=https://in.hooks.example.com
   ```
3. Start:
   ```sh
   WE_DOMAIN=hooks.example.com WE_INGEST_DOMAIN=in.hooks.example.com \
     docker compose -f docker-compose.yml -f deploy/compose.caddy.yml up -d
   ```

The overlay sets `WE_TRUSTED_PROXIES` to `172.16.0.0/12`, the default address range of
Docker networks, so that the server reads the client address from the proxy. For a
tighter setting, use the exact address of the proxy container. Every address in this
range can set the client address that the server records. With a different proxy, set `WE_TRUSTED_PROXIES` to the address range of that
proxy. Disable response buffering for `/api/v1/stream`.

## Install on a small VPS

A server with 1 vCPU and 2 GB of memory is enough to start. Steps:

1. Install Docker.
2. Follow "Install with Docker Compose".
3. Follow "TLS and a public hostname".
4. Open only ports 80 and 443 in the firewall.
5. Set up the backup below.
6. Keep `WE_OUTBOUND_MODE=strict`.

## Resource limits

`docker-compose.yml` limits the server to 512 MB and PostgreSQL to 1 GB.

Measured on the development machine (see [bench/results/RESULTS.md](../bench/results/RESULTS.md)):

- Server, idle, in the container: about 31 MiB resident memory.
- Server, under the benchmark load: below 90 MiB.
- PostgreSQL, idle, empty database: about 50 MiB.

Sizing rules:

- Memory of the server grows with `WE_WORKER_CONCURRENCY` × body size and with
  concurrent ingest requests × body size.
- Disk use is dominated by event bodies. Measured: one million events with 1 KiB bodies
  need 2.6 GB, including the search text and all indexes. Estimate: events per day ×
  average size × retention days × 2.5.
- Give PostgreSQL `shared_buffers` of about 25 % of its memory.

## Backup

All state is in PostgreSQL. The secret key is in `.env`.

Back up both:

```sh
# 1. Database (custom format, compressed, consistent snapshot)
docker compose exec -T postgres pg_dump -U wrongendpoint -Fc wrongendpoint > wrongendpoint-$(date +%F).dump

# 2. Configuration, including WE_SECRET_KEY. Store it apart from the dump.
cp .env /secure/location/wrongendpoint.env
```

A dump contains event payloads in clear text. Encrypt it and restrict access.

Run the dump from cron or a systemd timer. Copy the files to another machine. A backup on
the same disk is not a backup.

## Restore and live promotion

Restore to an isolated database with the matching installation key and retained
keyring. Keep baseline and candidate services off the ingress and egress networks
during restoration. Stop admission and claims on the old installation, drain
known transmissions and preserve independent evidence of uncertain writes.
Fence receiver egress at agent hosts as well as at the API and workers. An
already-issued tunnel dispatch can still exist on a paused agent. The signed
closure includes `controls.agent_egress_closed` based on those external controls.
Disable automatic baseline restart, set the old database roles to `NOLOGIN`,
remove their passwords and terminate established sessions. Keep the restored
database reachable only by the separate schema-owning migrator until activation.

Use signed `close`, `migrate`, `reconcile` and `activate` proofs with
`"recovery": true` and the same new generation. Bind the proofs to the restored
database identity and the baseline and candidate role lists. The `close` phase
checks role state, exclusive sessions and the observed primary. The same procedure
applies to a promoted standby. Keep network fencing active while running these steps.

1. Run `wrongendpoint-server cutover -proof <phase-file> -trust-key <public-key-file>`
   for `close` and `migrate`.
2. With migrator credentials and the restored keyring, run
   `wrongendpoint-server recovery`. It checks a retained envelope per ciphertext
   owner and key on the current schema.
3. Reconcile with the signed `selection` from independently retained evidence.
   Its `memberships` list contains exact `workspace_id`, `user_id` and `role`
   tuples. Its `retain_instance_admins` list contains reviewed administrator
   UUIDs. Its `identities` list binds each verified user ID to the
   `credential_fingerprint` collected against current authority with
   `wrongendpoint-server recovery-identity -user <UUID>`. An independently
   approved replacement may include a current-format `password_verifier`.
   Keep signed files containing a verifier private. Identities with missing
   or mismatched sign-in evidence remain disabled. Recovery codes and pending
   challenges expire at recovery. The `effects` list binds `workspace_id`, `delivery_id`,
   `attempt_id` and `disposition` to a retained last attempt. Use `applied`
   or `no_effect` to settle that delivery. Missing or uncertain deliveries
   stay held. Reconciliation invalidates old sessions, tokens, invitations,
   grants and enrollment capabilities and disables stored schedules and triggers.
   For a larger selection, sign `reconcile-batch` documents with consecutive
   `batch` numbers starting at one. Finalize with `reconcile` and the total
   batch count in `batch`. The complete reviewed set is applied atomically
   while serving is still closed.
4. Run the signed `activate` phase. Distribute the external primary authority
   document to the candidate API and worker processes and start them with the
   new generation. Open network access only to those roles after confirming
   their readiness. Reauthorize each receiver, schedule and binding that should
   resume. Use fresh credentials and invitations.
5. Retrieve installation records with `wrongendpoint-server cutover-audit
   -generation <UUID>` using the migrator credential. The command streams the
   full generation as one JSON array ordered by timestamp and audit ID.

The signed external authority document lives outside PostgreSQL and its backups.
Use the same signature envelope as cutover. Set `WE_PRIMARY_AUTHORITY_FILE` to
an absolute read-only mounted path, `WE_PRIMARY_AUTHORITY_KEY` to the operator
Ed25519 public key in base64 and `WE_CUTOVER_GENERATION` to the new UUID.
The payload contains `phase` (`active`), `generation`, `cluster_id`, `timeline`,
`database_oid`, `schema`, `peer` (the direct numeric PostgreSQL address and
port), `postmaster_started` from `pg_postmaster_start_time()`, `continuity`
from `wrongendpoint-server primary-identity`, and `expires_at` within 15 minutes. Use a numeric connection host with verified TLS
for non-loopback peers. Replace signed files atomically. A renewal may extend the
expiry for the same primary. Withdrawal or changed identity closes surviving
processes and their streams. Only the same primary process may reconnect
automatically after a connection loss.

For baseline rollback, retain the original binary, dump and keyring. Run them
only with external ingress and egress blocked and give the operator a separate
database credential. Keep old credentials disabled on the candidate database.
Any future serving cutover requires new authorization, generation and evidence
review. The workspace's portable configuration rollback runs independently.

For ordinary startup, keep `WE_CONTINUITY_DIRECTORY` on a persistent filesystem
outside PostgreSQL and its backups. The default Compose service uses a separate
named volume. A native run defaults to `~/.cache/wrongendpoint/primary-continuity`
and can override that location. API and worker roles share the installation's
record on a writable filesystem with atomic rename. A missing record can
initialize only on an empty installation. The witness includes a PostgreSQL
transaction marker for writes to protected tables from outside serving sessions
and the catalog identity of the guard triggers. Data-only restores change the
witness even if the same relations and PostgreSQL process survive. A serving
connection must use the authenticated runtime role and present the write proof
derived from `WE_SECRET_KEY`. In a signed deployment the proof is bound to the
approved generation. PostgreSQL stores its verifier. Run restores and direct
modifications to protected tables with runtime roles, ingress and egress
fenced, using a separate operator credential. A role that observes a rewind
or reconnects to a changed postmaster closes the shared record so other roles
deny sends and close open streams. Roles in the same process observe that stop
immediately. Other processes sharing the record observe any change to it within
5 ms on their next database, outbound or listener read or write. A signed
primary authority file is re-verified at least once per second even when its
metadata is unchanged. Every pool checkout also verifies the database witness
synchronously, which costs one extra round trip and about 0.3 ms of PostgreSQL
execution per checkout. Keep the serving authority volume with the
installation across process and container replacement.

## Upgrade

Read the release notes, back up PostgreSQL and retain the matching encryption
keys and server binary. For a supported baseline before the execution fence,
follow the signed [quiesced cutover](configuration.md#quiesced-execution-cutover)
procedure. For a restore or a change of primary, follow the
[recovery procedure](#restore-and-live-promotion) before starting the API or
worker. A baseline rollback runs inside the external fence.

Fresh provisioning can use `wrongendpoint-server migrate` without starting a
runtime. For an ordinary installation, use the intended serving database login
and `WE_SECRET_KEY` for that first migration. Existing installations crossing
the continuity migrations 0075 or 0076 must use signed cutover. Run the signed
phases with the candidate installation's `WE_SECRET_KEY` and issue a fresh
`primary-identity` after activation. Use signed cutover for installations
already serving under signed authority. Verify candidate readiness before
starting the other API and worker replicas.

For a fenced deployment using Compose, supply a deployment override with the
dedicated runtime `WE_DATABASE_URL`, `WE_CUTOVER_GENERATION`, and the primary
authority file and key settings. Mount the authority directory read-only so
the runtime observes atomic file replacements. Use a separate migrator invocation
with its own network access and credential. Keep the network fence and restart
controls outside the runtime containers.

## Health and monitoring

| Endpoint | Meaning |
|---|---|
| `GET /healthz` | The process is running |
| `GET /readyz` | The process can reach the database and the schema is current |
| `GET /metrics` | Prometheus metrics. From loopback only, or with `WE_METRICS_TOKEN` |

Prometheus scrape configuration:

```yaml
scrape_configs:
  - job_name: wrongendpoint
    authorization:
      credentials: <WE_METRICS_TOKEN>
    static_configs:
      - targets: ['hooks.example.com']
    scheme: https
```

Metrics to alert on:

| Metric | Alert when |
|---|---|
| `wrongendpoint_queue_oldest_due_seconds` | High for several minutes. Workers do not keep up, or a destination is down |
| `wrongendpoint_queue_deliveries{state="dead"}` | It grows. Deliveries need attention |
| `wrongendpoint_cluster_delivery_leases_reaped_total` | It grows. Workers stop during deliveries |
| `wrongendpoint_ingest_requests_total{result!="accepted"}` | It grows. Senders are rejected |
| `wrongendpoint_outbound_blocked_total` | It grows. A destination points at a refused address |

The protected API scrape publishes PostgreSQL-backed
`wrongendpoint_cluster_delivery_*` counters and histograms and current
`wrongendpoint_queue_*` gauges. Use one API replica's cluster series per
installation. The legacy delivery, HTTP, ingest, Go and process series
describe the process serving the scrape. Detached workers have a private
health socket.

Each recorded attempt and terminal delivery transition contributes one sharded
counter update in the outcome transaction. A late observed result can follow a
lost transition. Histograms include only observed durations. Empty histograms
have count and sum zero. An empty due queue has age zero. Compare
`wrongendpoint_cluster_delivery_metrics_epoch` across scrapes because a new
installation or signed cutover starts a fresh epoch. Retention preserves
previously counted outcomes.

Workspace Operations samples delivery attempts independently of performance run
samples. Its trace lookup returns related IDs within the current workspace
and caller scopes. Set `WE_OTEL_TRACES_URL` to an installation-approved
`/v1/traces` URL for optional OTLP/HTTP JSON traces. The exporter applies the
outbound policy, rejects redirects, bounds the in-memory queue and carries
locally generated IDs, timing and process role.

Logs are JSON on standard output. Each API response has an `X-Request-Id` header, and the
same identifier is in the log line and in the error body.

### Webhook alerts

Administrators manage rules in **Settings → Alerts** or `/api/v1/alert-rules`. The worker role evaluates up to 32 eligible rules at a time under a PostgreSQL advisory lock. A quiet rule is checked again after 15 s. `destination_failing` fires at the configured number of consecutive failures of one destination. `dead_letters_over` compares the workspace dead-letter count to the threshold. `queue_oldest_due_over` compares the age in whole seconds of the oldest due pending delivery to the threshold. The last two comparisons are strictly greater than.

Choose an existing notification destination. Generic JSON carries the firing ID, rule ID, condition, observed value, threshold and time. Slack format carries a `text` field. Both use the destination credentials, timeout and outbound network policy. A paused, archived or required-but-unverified destination cannot receive a notification. The worker does not enqueue alert deliveries or change the destination's health. The circuit breaker gates ordinary delivery claims, not these notifications.

Each firing reserves the rule's cooldown before the HTTP call. A failed or blocked send also consumes the cooldown. There is no immediate retry. If the worker dies after reservation, the result stays `reserved` (unknown). The condition can fire again after cooldown if it still holds. View the newest 1,000 workspace firings in Settings or `/api/v1/alert-history`. Deleting a rule stops future evaluations; it does not erase history or recall an already reserved send.

### Endpoint sender IP allowlist

A workspace administrator can set `ip_allowlist` in **Endpoint settings → Limits & retention** or in the endpoint create or PATCH request. Supply up to 128 IPv4 or IPv6 CIDR prefixes; `[]` clears the restriction. Addresses outside the list receive 403 `ip_not_allowed`. No event or delivery is stored. Monitor `wrongendpoint_ingest_requests_total{result="ip_not_allowed"}`; it has no client-address label.

The server uses the peer address unless that peer is in `WE_TRUSTED_PROXIES`. A trusted proxy must set or append the client address correctly. The address check runs before reading the public body and again under a database row lock before insertion. A policy change can therefore reject a request whose upload has already started. API-generated endpoint requests use the caller's resolved client address. An allowlist is not a replacement for signature verification.

## Data lifecycle

- **Retention.** A janitor deletes events that are older than the retention of the
  workspace or of the endpoint. It deletes in batches. It never deletes an event that has
  a pending or running delivery.
- **Quotas.** When a workspace reaches its event or storage quota, ingest answers `507`
  and stores nothing. Delete events or raise the quota.
- **Housekeeping.** The janitor also removes expired sessions, old invitations, old
  idempotency keys, test runs older than 90 days, and audit entries older than 365 days.
- **Export.** `GET /api/v1/export?type=events|deliveries|audit_log|configuration` streams
  JSON lines. It needs the admin role.
- **Deletion.** Deleting an endpoint deletes its events. Deleting a workspace deletes all
  its data.

Run one pass by hand: `docker compose exec server wrongendpoint-server cleanup`.

After large deletions PostgreSQL reuses the space but does not return it to the operating
system. This is normal. Use `VACUUM FULL` or `pg_repack` in a maintenance window if you
need the disk space back.

## Scaling out

- Set `WE_ROLE=api` on processes behind the load balancer and `WE_ROLE=worker` on
  delivery processes. Any number of each.
- Budget `WE_DB_MAX_CONNS` pooled connections and one dedicated notification connection
  per process when sizing PostgreSQL's `max_connections`. During a cleanup pass a
  worker uses one additional connection to hold the janitor lock.
- Rate limits for ingest and for the API are per process.

## PostgreSQL connection recovery

Use a direct PostgreSQL endpoint per server. Reconnection on the same primary
process preserves runtime authority after a socket interruption. Use the signed
cutover procedure when the primary process or peer changes.

## Troubleshooting

| Symptom | Check |
|---|---|
| The server does not start | Read the log. Configuration errors are listed with the variable name |
| `/readyz` answers 503 | The database is not reachable, or migrations are not applied |
| Events arrive, deliveries stay `pending` | Is a process with `WE_ROLE=all` or `worker` running? Is the destination paused? Is it unverified? |
| A delivery fails with `blocked` | The outbound policy refused the address. See `WE_OUTBOUND_MODE` |
| The inbox does not update live | The reverse proxy buffers `/api/v1/stream` |
| Wrong client addresses in events | Set `WE_TRUSTED_PROXIES` |
| Signature verification reports a decryption error | `WE_SECRET_KEY` changed |
| Login fails after a move to HTTPS | Set `WE_BASE_URL` to the https URL |
