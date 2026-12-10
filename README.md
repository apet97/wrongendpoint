# WrongEndpoint

WrongEndpoint is a self-hosted platform for webhook engineering and API debugging.
It captures HTTP requests, shows exactly what arrived, verifies signatures, forwards
events to your services with durable retries, replays them, and mocks the APIs that you
depend on.

One server binary. One PostgreSQL database. Apache-2.0.

[![CI](https://github.com/apet97/wrongendpoint/actions/workflows/ci.yml/badge.svg)](https://github.com/apet97/wrongendpoint/actions/workflows/ci.yml)

![Inbox with a captured GitHub webhook, dark theme](docs/screenshots/inbox-dark.png)

## What you can do with it

| Area | Capabilities |
|---|---|
| **Inbox** | Capture any HTTP request. Live stream. Search. Retention. Configurable response |
| **Inspection** | Formatted and raw views, hex view, JSON path, structural diff of two events, cURL export, redaction of credentials |
| **Signatures** | GitHub, Stripe, Shopify, Standard Webhooks, generic HMAC, [Slack, Twilio, Paddle, Square, Discord and SendGrid](docs/signature-providers.md). Key rotation. Timestamp tolerance. An explanation when verification fails |
| **Routing** | Filters and transformations in CEL. Several destinations. Dry run on a captured event. Destination credentials and health |
| **Delivery** | At-least-once delivery. Backoff with jitter. Dead letters. Leases and crash recovery. Concurrency and rate limits. Pause and cancel |
| **Replay** | Original or edited requests. Preview, independently approved sequences, environment targets and per-item receipts |
| **Mocks** | Path parameters, conditions, response sequences, latency, faults, templates, OpenAPI import, request verification |
| **Testing** | Sample payloads, signing, JSON Schema validation, saved tests, JUnit output for CI |
| **Access** | Workspaces, four roles, invitations, scoped API tokens, audit log, single-user mode |
| **Interfaces** | Web application, REST API with OpenAPI 3.1, CLI, TypeScript SDK, Go client, MCP server |
| **Operations** | Prometheus metrics, health endpoints, dashboard, quotas, export |
| **Monitoring** | Scheduled synthetic workflows, TLS expiry, heartbeats, public status pages, maintenance and incidents |

## Screenshots

All screenshots come from the real application. The end-to-end test suite captures them
(`WE_SCREENSHOTS=docs/screenshots make e2e`). The data is synthetic.

| | |
|---|---|
| ![Signature verification](docs/screenshots/inspector-verification.png) Signature verification with the reason for the result | ![Dead letter](docs/screenshots/delivery-dead-letter.png) A dead-lettered delivery with each attempt |
| ![Route editor](docs/screenshots/route-editor.png) Route with a filter, a transformation and a dry run | ![Replay](docs/screenshots/replay-dialog.png) Replay with a preview |
| ![Compare](docs/screenshots/compare.png) Structural comparison of two events | ![Mock rules](docs/screenshots/mock-rules.png) Mock endpoint rules |
| ![Tests](docs/screenshots/tests.png) Saved tests | ![Operations](docs/screenshots/operations.png) Operations dashboard |
| ![Landing page](docs/screenshots/landing.png) Landing page | ![Mobile](docs/screenshots/mobile-dark-inspector.png) Narrow window, dark theme |

## Quick start

Requirements: Docker with the Compose plugin, and `openssl`.

```sh
git clone https://github.com/apet97/wrongendpoint.git
cd wrongendpoint
scripts/init-env.sh              # writes .env with generated secrets
docker compose up -d --build
```

Open <http://localhost:8080/setup>. Enter `WE_SETUP_TOKEN` from the private `.env` file.

Then:

1. Create an endpoint. Copy its URL.
2. Send a request:
   ```sh
   curl -X POST -H 'Content-Type: application/json' -d '{"hello":"world"}' <endpoint URL>
   ```
3. The event appears in the inbox.

For TLS, a public hostname, backup and upgrade, see [docs/operations.md](docs/operations.md).

### Install a release

Each release has archives for five targets, a packed TypeScript SDK and an OCI image
layout, with `release-manifest.json` and `SHA256SUMS`.

| Platform | Archive | Image |
|---|---|---|
| Linux x86-64 | `wrongendpoint_VERSION_linux_amd64.tar.gz` | `linux/amd64` |
| Linux ARM64 | `wrongendpoint_VERSION_linux_arm64.tar.gz` | `linux/arm64` |
| macOS Intel | `wrongendpoint_VERSION_darwin_amd64.tar.gz` | |
| macOS Apple silicon | `wrongendpoint_VERSION_darwin_arm64.tar.gz` | |
| Windows x86-64 | `wrongendpoint_VERSION_windows_amd64.zip` | |

```sh
shasum -a 256 -c SHA256SUMS --ignore-missing
tar -xzf wrongendpoint_VERSION_linux_amd64.tar.gz
cd wrongendpoint_VERSION_linux_amd64
./wrongendpoint-server version
./wrongendpoint --version
```

Each archive contains the server `wrongendpoint-server`, the CLI `wrongendpoint`, `LICENSE`,
`NOTICE` and `THIRD_PARTY_NOTICES.md`. The default deployment is two containers, PostgreSQL
and the server (above). For a native install, point `WE_DATABASE_URL` at PostgreSQL, run
`wrongendpoint-server migrate`, then `wrongendpoint-server serve`. `WE_ROLE=api` and
`WE_ROLE=worker` run the two roles as separate processes; see
[docs/operations.md](docs/operations.md). Build a release yourself with
`scripts/release.sh vX.Y.Z` and the toolchain pinned in `scripts/release-toolchain.env`. [Release verification](docs/verification.md#release-packaging-and-readiness-gate)
describes the manifest and the readiness gate.

### Run from source

```sh
make setup && make db && make dev     # http://localhost:8480
```

See [CONTRIBUTING.md](CONTRIBUTING.md).

## Command line

```sh
wrongendpoint login --url http://localhost:8080
wrongendpoint listen "Stripe test" --forward-to http://localhost:3000/webhooks/stripe
wrongendpoint replay --event <event-id> --preview
wrongendpoint test run --all --format junit > results.xml
```

`listen` forwards each event to your machine with the original method, headers and body
bytes. Your machine opens an outbound connection. No inbound port is needed.
See [docs/cli.md](docs/cli.md).

## API and SDK

The API is at `/api/v1`. The OpenAPI 3.1 document is at `/api/v1/openapi.json` and in
[api/openapi.yaml](api/openapi.yaml). The application has an interactive API reference.

```ts
import { WrongEndpoint } from '@wrongendpoint/sdk';

const we = new WrongEndpoint({ baseUrl: 'http://localhost:8080', token: process.env.WRONGENDPOINT_TOKEN });
const endpoint = await we.endpoints.create({ name: 'GitHub', verification: { provider: 'github' }, secret: 's3cret' });
for await (const event of we.events.iterate({ endpoint_id: endpoint.id })) {
  console.log(event.method, event.path, event.verification_status);
}
```

See [sdk/typescript/README.md](sdk/typescript/README.md). The package is not published to
a registry yet.

## MCP server

`wrongendpoint mcp` lets an AI assistant inspect events, diagnose deliveries and run
tests with the permissions of an API token. A different workspace administrator must approve each tool call that writes or sends. Start at `/llms.txt` to find the REST operations on your installation, or
run `wrongendpoint permissions -o json` to list the operations your token can call.
See [the agent API guide](docs/agent-api.md) and [MCP tools and resources](docs/mcp.md).

## How it works

- A modular monolith in Go. `WE_ROLE` selects `all`, `api` or `worker`.
- PostgreSQL holds all state. The `deliveries` table is the queue.
- An event and its deliveries are committed in one transaction before the sender gets its
  answer. An acknowledged event is not lost.
- Workers claim deliveries with a lease. A fenced update records the outcome. A reaper
  recovers work from workers that stopped.
- All requests to user-defined URLs go through one guarded HTTP client.

See [docs/architecture.md](docs/architecture.md).

### Delivery guarantees

- **At-least-once.** A destination can receive the same delivery more than once.
  Deduplicate on the `X-Wrongendpoint-Delivery-Id` header.
- **No ordering guarantee** between deliveries.
- **Not exactly-once.** No system that calls an external HTTP endpoint can give that.

These guarantees were tested with injected failures: killed and frozen worker processes,
a killed API process, a killed PostgreSQL server and a misbehaving destination. No
acknowledged event was lost and no delivery was stuck. See
[docs/failure-testing.md](docs/failure-testing.md).

## Security

- SSRF protection on every outbound request, checked on the resolved address at
  connection time. This also covers DNS rebinding and redirects.
- Workspace isolation in every query and in the schema (composite foreign keys).
- Signing secrets and destination credentials are encrypted with AES-256-GCM.
- Credentials are masked in the views of events, deliveries and request previews, in the
  live stream and in search. A reveal needs a permission and is audited.
- CSRF protection, a strict Content-Security-Policy, sandboxed user-defined responses.

Limits that you must know:

- An [endpoint IP allowlist](docs/operations.md#endpoint-sender-ip-allowlist) rejects disallowed clients with 403 before storing an event. It uses the trusted-proxy client address.
- Administrators can send [webhook alerts](docs/operations.md#webhook-alerts) for failing destinations, dead letters and overdue queues. Firings and their outcomes are visible in Settings.
- An optional [destination circuit breaker](docs/architecture.md#optional-destination-circuit-breaker) stops new delivery claims after consecutive failures and allows one probe after cooldown. It is off by default.
- By default, event payloads are stored in clear text. A workspace owner can seal new event headers, query strings and bodies in Settings. Search then checks only the path of those events. The setting does not change earlier events. Exports decrypt; protect them and use disk encryption.
- [Authenticator MFA](docs/authentication.md) supports one-time codes, recovery codes and a workspace requirement for sessions. Optional OIDC single sign-on uses a trusted issuer and verified email. It is tested against a local issuer, not a hosted provider tenant.
- No external security audit has been done. See the [tool results and finding dispositions](docs/security-review.md) and the [independent review findings](docs/verification.md#findings-of-the-independent-review).

See [docs/threat-model.md](docs/threat-model.md) and [SECURITY.md](SECURITY.md).

## Verification

CI runs on every push: <https://github.com/apet97/wrongendpoint/actions>.

| Check | Command | Runs in CI |
|---|---|---|
| Go unit and integration tests, race detector, real PostgreSQL | `make test-race` | Yes |
| SDK and web unit tests | `make test-js` | Yes |
| End-to-end and accessibility tests in Chromium, Firefox and WebKit | `make e2e-all` | Yes |
| Failure test: process and PostgreSQL kills under load, 16 invariants | `make chaos` | Yes |
| Fuzz targets, TLA+ model of the delivery state machine | `make fuzz`, `make tla` | Yes |
| Windows build, unit tests and integration tests, container image build | | Yes |
| Large event table and configurable failure-test duration | `Scale` workflow | By hand |
| Release verifier: signed READY only, 36 offline cases | `sh scripts/verify-release-readiness.sh --self-test` | On version tags |
| Reproducible release build, packed SDK consumer, native and image installs | `go test ./internal/integration -run 'TestPackedSDKConsumer\|TestNativeReleaseInstall'` | No (needs Docker buildx) |

Measured results:

- [Accessibility](docs/verification.md#design-and-accessibility): 318 signed-in and 24 public states in Phase 3, plus 172 feature states in Phase 5. These are 514 recorded observations across revisions, not 514 distinct pages. No axe violations in the walks; no screen-reader test.
- [Replica promotion](docs/failure-testing.md#streaming-replica-and-promotion): synchronous replication preserved 48/48 acknowledgements. The disconnected asynchronous standby lost 32/48.
- [Final local benchmark](bench/results/final-regular.json): clear 1 KiB capture 2,124/s, end-to-end delivery 709/s, zero errors. The [search gate](bench/results/SEARCH.md) and hosted Scale tests used separate fixtures.
- [bench/results/SCALE.md](bench/results/SCALE.md): 3,021,520 events on a GitHub runner; zero load errors.
- [bench/results/SOAK.md](bench/results/SOAK.md): both two-hour runs retained all acknowledged events but failed recovery. The repeat had 239,416 deliveries still open at the drain deadline and delivered 0/25 recovery probes. The separate large-database benchmark passed.

[docs/verification.md](docs/verification.md) maps each requirement to the test that
checks it, with the measured results and the known gaps.

## Documentation

| Document | Content |
|---|---|
| [Phase report](docs/phase-report.md) | Changes, parent failures, decisions, measurements and limits |
| [Agent API](docs/agent-api.md) · [authentication](docs/authentication.md) · [signature providers](docs/signature-providers.md) | API discovery, sign-in and request verification |
| [docs/architecture.md](docs/architecture.md) | Design, data flow, delivery engine, tradeoffs |
| [docs/threat-model.md](docs/threat-model.md) | Threats, controls, residual risks, limitations |
| [docs/operations.md](docs/operations.md) | Install, TLS, backup, restore, upgrade, monitoring |
| [Monitoring and replay](docs/monitoring-replay.md) | Synthetic checks, alert grouping, status pages and recorded sequences |
| [docs/configuration.md](docs/configuration.md) | Every `WE_*` variable |
| [docs/cli.md](docs/cli.md) | Command-line client |
| [docs/mcp.md](docs/mcp.md) | MCP server and client configuration |
| [docs/failure-testing.md](docs/failure-testing.md) | Guarantees under failure, fault injection, invariants |
| [docs/verification.md](docs/verification.md) | Acceptance matrix and test results |
| [TECH_DEBT.md](TECH_DEBT.md) | Deferred features and verification gates that have not run, with commands |
| [spec/tla/README.md](spec/tla/README.md) | TLA+ model |
| [bench/README.md](bench/README.md) | Benchmark method |

## Status

Version 0.1. The project has not been used in production. Read the "Known gaps" section
of [docs/verification.md](docs/verification.md) before you depend on it. Enterprise identity
(WebAuthn, SCIM and service accounts) is deferred. [TECH_DEBT.md](TECH_DEBT.md) lists every
deferred item and qualification gate that has not passed.

## License

[Apache License 2.0](LICENSE)
