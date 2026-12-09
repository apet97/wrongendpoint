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

Manual destination verification performs the ownership challenge even when
ordinary delivery is configured to allow unverified destinations. Auth profile
tests require a current positive proof.

### Quiesced execution cutover

Fresh schemas provision the execution tables in one transaction. Existing
baselines at schema versions 14 through 19 require a signed cutover before
any changes. The signed `close` step applies the migrations needed to record
the fence and its audit after verifying exclusive access. Close ingress and
egress, stop the old roles and disable
automatic restart before cutover. Revoke baseline logins and terminate remaining
connections. Transfer the application schema and its tables, sequences, and
functions to a dedicated migrator. The migrator needs `pg_read_all_stats` and permission to execute
`pg_control_system()`. Runtime credentials need read access to
`execution_cutover` and `encryption_state` alongside ordinary data-plane grants.

Run `wrongendpoint-server cutover -proof <file> -trust-key <file>` using the
migrator's `WE_DATABASE_URL`. Use separate signed proofs for `close`, `migrate`,
and `activate`, in that order. The trust file contains the external authority's
base64 Ed25519 public key. Each proof is a JSON object containing base64
`payload` and `signature`. Sign the exact JSON payload bytes. Include
`phase`, `generation`, `cluster_id`, `timeline`, `database_oid`, `schema`,
`migrator`, `baseline_roles`, `runtime_roles`, and `expires_at`. The external
authority verifies and signs `controls.ingress_closed`, `controls.egress_closed`,
`controls.agent_egress_closed`, `controls.baseline_restart_disabled` and
`controls.outstanding_sends_classified`. Agent fencing covers the receiver-side
network of every agent that could already hold a dispatch, including agents
outside the installation network. Keep it in place through activation.
Use matching
bindings throughout the cutover and an expiry within 15 minutes.

The migration holds previously attempted legacy work whose receiver outcome
cannot be proved. Find it under Deliveries → Held or list deliveries with
`status=held`. Submit a signed receipt to `POST /effects/{id}/reconcile` with
action `delivery.upgrade`, the delivery ID, its latest attempt ID, the cutover
generation, and either `applied` or `no_effect`. Settlement preserves the
delivery and attempt history. If a phase fails after close, execution stays closed. Start
the new runtime with the [signed primary authority](operations.md#restore-and-live-promotion) and
its generation in `WE_CUTOVER_GENERATION` after activation. Keep the baseline roles fenced.

### Credential encryption rotation

Use `WE_ENCRYPTION_KEYRING` to load a private JSON file with an integer
`active` key ID and a `keys` object mapping numeric IDs to base64-encoded
32-byte keys. Key ID zero reads legacy ciphertext. Keep the separate
`WE_SECRET_KEY` configured for installation identity.

After a signed cutover, fence ingress and egress and stop serving roles for
key rotation. Use the dedicated migrator to run
`wrongendpoint-server rotate-keys -activate` with a higher active key ID.
Run `rotate-keys -batch 32` to rewrap stored ciphertexts in bounded transactions.
Repeat after interruption. Use `rotate-keys -inventory` to check stored key IDs.
Rewrap writes from the maintenance role advance the continuity witness. After
verifying the maintenance and the primary, issue signed primary authority with
the updated `primary-identity` for the same approved generation. Start the
runtime with the new active ID and the previous keys present in its keyring
before reopening traffic. Pending legacy OIDC exchanges can consume their
existing verifier until expiry.

Before removing a superseded key from the live keyring, run
`rotate-keys -retire-proof <document> -trust-key <public-key>`. The signed
payload contains the `generation`, `retiring_key`, `expires_at`, and a
`backups` array from the independent backup operator. Each retained backup
entry contains its `sha256`, `required_keys`, and `protected_keys`. The
server verifies the signature, generation and expiry, checks the protected
key sets and live ciphertext owners, and audits retirement. Keep the
historical decryption material in protected storage for the lifetime of
each backup that requires it.

Set `WE_EFFECT_RECEIPT_KEY` to the base64 Ed25519 public key of the independent
receiver evidence issuer to enable held-effect settlement. Sign the exact JSON
payload and submit it with its signature in the same envelope format as the
cutover proof. Include the workspace, effect, transmission and generation IDs,
action, disposition and expiry. The authorized admin also needs
`effects:reconcile` when using an API token.

For a named auth profile test, an administrator with `receiver-results:reveal`
and `destinations:read` can reveal the audited HTTP classification for 24
hours. The classification distinguishes acceptance, credential rejection, and
other receiver errors.

For an independently registered deduplicating receiver, a signed receipt
may specify `authorize_retry` with a `deduplication` object. The object binds
the `destination_id`, `destination_revision`, exact `url`, and `effect_key`.
The receiver must deduplicate the original and the authorized repeat by the
server's `X-Wrongendpoint-Effect-Id`. Repeat the original API call with the
same idempotency key. The authorized repeat has its own transmission ID and
budget charge.

To use operator attestations for destination tests, configure the trusted
Ed25519 public key in `WE_DESTINATION_ATTESTATION_KEY`. The signed payload
binds `workspace_id`, `destination_id`, `destination_revision`, `generation`,
the exact `url`, `protocol` (`http`), `action` (`destination.test`), and
`expires_at`. Install or revoke the proof at
`/api/v1/destinations/{id}/operator-attestation`. The attestation authorizes
destination tests, including profile tests, within the live outbound policy.

The operator key also authorizes [versioned connector bindings](connectors.md).

### Portable configuration review

Inspect a resource through `GET /api/v1/portable-reviews/{kind}/{id}`. Review
the literal fields and exact projected data, then approve its returned
fingerprint with `PUT` to the same route. Use `parent_id` for a mock rule.
The `portable_credentials` export includes approved revisions and credential
references. Edits invalidate the approved fingerprint. API tokens need
`portable:review` and the read scope for the resource.

### Authenticated self-returns

Set `WE_SELF_RETURN_ORIGINS` to the HTTPS data origins and aliases controlled
by the installation. Loopback HTTP origins are supported for local use. Set
`WE_SELF_RETURN_PEERS` to the approved peer CIDRs for named origins. Literal
addresses are matched directly. On each API and worker use the same origin
list and outbound peer policy. Create
a destination with no destination credential and the exact URL
`<origin>/internal/return/<endpoint-id>`. A workspace administrator can verify
that binding for an endpoint in the same workspace. This verification enables
route delivery to that endpoint. The sender supplies a one-use envelope tied
to the target, request bytes, originating actor, and transmission. All sends
from a capture and its descendants share a finite PostgreSQL allowance.

## Portable environment configuration

Open **Settings → Configuration** or call
`POST /api/v1/environments/{id}/configuration/plan`. A plan resolves
destination names and credential metadata in a read-only snapshot. It performs
no DNS resolution, connection or credential decryption.

Version 1 manages auth profiles and saved read-only REST requests in one
collection per environment. First provision the destination and the named
credential in each receiving environment.

```yaml
version: 1
auth_profiles:
  - name: orders
    credential: Orders credential
    destination: Orders
    action: http_client.run
http_requests:
  - name: List
    destination: Orders
    method: GET
    auth_profile: orders
  - name: Probe
    destination: Orders
    method: HEAD
    auth_profile: orders
```

References are case-sensitive names. JSON carries the same fields. A request
can omit `auth_profile`. Profiles can be declared for `destination.test`,
`http_client.run` or `proxy.forward`. Only profiles with the HTTP Client
action and the same destination can back a saved request in the document.
A missing, ambiguous or invalid reference rejects the whole plan.

After reviewing its changes and desired document, send the same input, digest
and approval to `POST /api/v1/environments/{id}/configuration/apply` with an
`Idempotency-Key`. Retry a lost response with the same key and body for up to
24 hours. Plan approvals expire in 10 minutes and become stale when the
configuration or its resolved bindings change. The apply and required audit
commit together. The history endpoint returns recent versions and accepts
a `before` version cursor.

For promotion, submit `source_environment_id` and `source_version`.
The source must still match its current version. Profile credentials
resolve by name in the target environment. To restore a previous definition,
submit `source_version` alone. Applying a previous definition creates a new
version and resolves current references. Removed managed profiles are revoked.
Reviewed mocks with exact GET or HEAD routes and static text or JSON response
bodies can travel in the `mocks` section. Review the mock and each rule through
Portable Reviews. The `portable_credentials` export adds a `configuration_document`
record for complete supported producers. Use its `data` as the plan document.
Mock names identify each managed producer in the environment. Its routes are
owned by symbolic rule names and retain their priority. GET and HEAD rules on
the same path must have different priorities so HEAD matching is deterministic
across installations. Live counters,
tokens, recorded requests, dynamic templates, conditions, scenarios, wildcard
routes, and transport faults are installation-specific. Credential values,
approvals, destination URLs, HTTP Client request headers and bodies, mappings,
and other workspace resources are excluded. The reviewed export still includes
their eligible individual projections for review and manual provisioning.

### Git synchronization

Configure `WE_GIT_REPOSITORIES` with comma-separated
`workspace-uuid=https://git.example.test/team/config.git` bindings. Managed
Git uses an exact allowlisted repository, fully qualified ref, pinned commit
and regular file path. One Git fetch can run at a time across API replicas.
The fetch verifies compressed bytes, expanded object sizes, delta targets and
object counts before Git sees the pack. Subprocess execution and temporary
files have additional CPU, elapsed time and file-size limits. Linux also sets
an address-space limit.
The runtime uses the existing outbound policy and ignores ambient Git
rewrites, credentials, hooks and filters. Use a Git-enabled server
installation, or add `deploy/compose.git.yml` to the standard Compose
deployment to build the optional Git image.

The CLI can also read a trusted local repository without checkout. Review
the returned JSON plan before passing it to apply.

```sh
wrongendpoint configuration plan "$ENVIRONMENT_ID" \
  --repository https://git.example.test/team/config.git \
  --ref refs/heads/main --commit "$COMMIT" --path configuration.yaml > review.json
wrongendpoint configuration apply "$ENVIRONMENT_ID" \
  --reviewed-plan review.json --idempotency-key "$CHANGE_ID"
```

Use `--local-repository /absolute/path/to/repository` in place of the remote
repository and ref for a local read. Keep the short-lived review file private.

### Terraform

The optional provider operates through the same plan and apply endpoints.
The resource accepts an environment UUID and the reviewed document hash.
It reads credentials from the provider process environment and opens the
document from a local directory. [Provider setup and example](../integrations/terraform/README.md)
