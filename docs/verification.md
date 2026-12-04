# Verification

This document maps each requirement to the check that proves it. It also lists what was
**not** verified. All results were measured on 2026-12-04 on the development machine
(macOS arm64, 8 CPUs, Go 1.26.11, PostgreSQL 18.6 in Docker), on the final code unless a
row says otherwise.

## Results of the last full run

| Suite | Command | Result |
|---|---|---|
| Go unit and integration tests | `make test` | 95 test functions in 13 packages. All passed. The integration package took 77 s |
| The same with the race detector | `go test ./... -race -short` | All passed. Short mode skips 2 tests that start extra processes (`TestTypeScriptSDK`, `TestWorkerProcessKilledMidDelivery`). Both passed in the run above |
| SDK unit tests | `pnpm --filter @wrongendpoint/sdk test` | 15 passed. 3 live tests are skipped here and run in `TestTypeScriptSDK` |
| Web unit tests | `pnpm --filter @wrongendpoint/web test` | 18 passed |
| End-to-end and accessibility | `make e2e-all` | 15 passed in each of Chromium, Firefox 159 and WebKit 27.2 |
| Failure test | `go run ./bench/cmd/chaos -duration 5m` | 106 injected faults, 35,990 requests, 14 invariants, 0 violations. See [failure-testing.md](failure-testing.md) |
| Fuzz targets | `make fuzz` | 3 targets, 20 s each, about 2.5 million executions in total. No failure |
| TLA+ model | `make tla` | 1,165,786 distinct states. No error. The expected duplicate trace was found |
| Static checks | `make lint`, `actionlint` | `gofmt`, `go vet`, TypeScript, workflow files: clean |
| Known vulnerabilities | `govulncheck ./...`, `pnpm audit --prod` | None found |
| Benchmark | `make bench` | [bench/results/RESULTS.md](../bench/results/RESULTS.md) |

The integration tests use a real PostgreSQL server. They do not mock the database.

Three rows are older than the final commit. The failure test, the Firefox and WebKit runs
and the deployment checks ran before the last code change, which touches one function
(the client address behind a proxy). The benchmark and the fuzz run are from the first
pass; the benchmark was not repeated after the change to the completion rule.

The full race-detector run without short mode was last done one commit series earlier
(93 tests). The development machine had about 1 GB of free disk space at the end of this
work, which is not enough for that build.

## Acceptance matrix

### Product areas

| # | Requirement | Verified by |
|---|---|---|
| 1 | Accounts, sessions, setup token | `TestSetupLoginAndSessions`, e2e "setup creates the first account" |
| 1 | Roles, scoped tokens, audit | `TestRolesTokensAndAudit`, `TestEveryOperationDeclaresPermission`, `TestPermissions` |
| 1 | Invitations, single-user mode | `TestRolesTokensAndAudit`, `TestSingleUserMode` |
| 2 | Capture with exact bytes, any method, binary bodies | `TestCaptureFidelity` |
| 2 | Limits, quota, configured response | `TestIngestLimitsAndStates`, `TestStorageQuota`, `TestConfiguredResponse` |
| 2 | Live stream | `TestLiveStream`, e2e "receive an event live" |
| 2 | Search, filters, pagination | `TestListFilterSearchAndPagination` |
| 3 | Formatted and raw views, JSON path | e2e "create an endpoint, receive an event live and inspect it", web unit tests |
| 3 | Compare, cURL export, redaction, audited reveal | `TestInspectionTools`, `TestCaptureFidelity`, `TestDiff`, `TestHeaders`, `TestQuery`, `TestBody`, `TestSearchText` |
| 4 | GitHub signature | `TestGitHubDocumentedVector` (the vector from the GitHub documentation) |
| 4 | Standard Webhooks | `TestStandardWebhooksReferenceVector`, `TestStandardWebhooksSecretFormat` |
| 4 | Stripe, Shopify, generic HMAC | `TestStripeFixture`, `TestShopifyFixture`, `TestGenericHMAC` (fixtures computed with OpenSSL and Node.js) |
| 4 | Rotation, tolerance, on ingest | `TestSecretRotation`, `TestSignatureVerificationOnIngest`, `TestSignVerifyRoundTrip` (property test) |
| 5 | Filters, transformations, limits | `TestFilter`, `TestTransform`, `TestExpressionLimits`, `TestFormBodiesAreAddressable` |
| 5 | Preview, several destinations | `TestRoutePreviewAndRoutingRules`, e2e "destinations, a route with a transformation and a dry run" |
| 5 | Destination auth and health | `TestDeliverySuccessTransformAndHistory`, `TestDestinationOwnershipVerification` |
| 6 | Retry with backoff, dead letter, manual retry, cancel | `TestRetryBackoffThenSuccess`, `TestDeadLetterManualRetryAndCancel`, `TestBackoffBounds`, `TestDecide`, `TestDecideInvariants`, `TestRetryAfter` |
| 6 | Pause, concurrency limit, rate limit | `TestPauseResumeAndConcurrencyLimit`, `TestDestinationRateLimit` |
| 6 | Several workers, no duplicate claim | `TestConcurrentEnginesDoNotDuplicate` |
| 6 | Crash recovery | `TestWorkerCrashAfterDestinationProcessedRequest`, `TestWorkerProcessKilledMidDelivery` (a real process, `SIGKILL`), `TestPendingDeliveriesSurviveRestart` |
| 6 | Fencing of stale workers | `TestStaleWorkerCannotOverwriteDelivery`, `TestLateSuccessFromStaleWorkerIsFinal`, TLA+ `FenceUnique` and `StaleOnlySucceeds`, failure test I13 and I14 |
| 6 | Correctness under process and database kills | The failure test, invariants I1 to I14. See [failure-testing.md](failure-testing.md) |
| 6 | Poison deliveries, graceful shutdown | `TestPoisonDeliveryDeadLetters`, `TestGracefulShutdownFinishesInFlight` |
| 7 | Replay, edits, provenance | `TestReplaySemantics`, e2e "retry a dead letter, replay an event with a preview" |
| 7 | Bulk replay with confirmation | `TestBulkReplayRequiresConfirmationAndRespectsDestinationState` |
| 8 | Mock matching, parameters, sequences, faults, templates | `TestPattern`, `TestDeterministicResolution`, `TestValidateRule`, `TestMockEndpoints`, e2e "mock endpoint" |
| 8 | OpenAPI import | `TestImportOpenAPI`, `TestMockOpenAPIImport` |
| 9 | Templates, signing, schema, saved tests, CI output | `TestTestingTools`, `TestEvaluate`, `TestTemplatesAreWellFormed`, `TestRequestSchemaValidation`, e2e "save a captured event as a test" |
| 10 | CLI commands, JSON output, exit codes | `TestCLI` (runs the built binary) |
| 10 | Local forwarding | `TestCLIListenForwardsToLocalService` |
| 11 | OpenAPI document is current and well-formed | `TestOpenAPIDocumentIsCurrent`, `TestOpenAPIDocumentShape` |
| 11 | Every response matches the contract | The integration test client validates each API response against the OpenAPI schema |
| 11 | Idempotency keys | `TestIdempotencyKeys` |
| 11 | TypeScript SDK | 15 unit tests, `TestTypeScriptSDK` (3 tests against a real server), README examples are type-checked |
| 12 | MCP server | `TestMCPServer` (an MCP client session over an in-memory transport, including scopes and the confirmation flow). The stdio transport was checked by hand: `initialize` and `tools/list` return 18 tools |
| 13 | Metrics, health endpoints | `TestOperationalEndpointsAndHostSeparation`, e2e "operations dashboard" |
| 14 | Retention, safe for active deliveries | `TestRetentionCleanup` |
| 14 | Export, deletion | `TestExportAndEndpointDeletion` |
| 14 | Migrations | `TestMigrations`. An upgrade of a version 1 database with 8 events was also run by hand: all rows were converted |
| 14 | Backup and restore | Run by hand: `pg_dump`, restore into an empty database, equal row counts and body hash |

### Security

| Requirement | Verified by |
|---|---|
| SSRF policy, address classes, IPv6 forms | `TestCheckAddrStrict`, `TestCheckAddrTrustedAndLists`, `TestCheckURL` |
| DNS rebinding (check at connection time) | `TestDialTimeEnforcement`, `TestOutboundPolicyEnforcedAtDeliveryTime` |
| No redirects, no environment proxy | `TestRedirectsAreNotFollowed`, `TestEnvironmentProxyIsIgnored` |
| Response limits | `TestResponseBoundsAndClassification` |
| Policy at save time | `TestOutboundPolicyOnDestinations` |
| Workspace isolation | `TestWorkspaceIsolation` (every operation that takes an identifier) |
| CSRF | `TestCrossOriginProtection` |
| Secret encryption, context binding | `TestSealOpen` |
| Password hashing | `TestPassword` |
| Proxy trust | `TestClientAddressAndProxyTrust`, `TestClientIP`, and a run behind Caddy: a spoofed `X-Forwarded-For` header was ignored |
| Forwarding loops | `TestForwardingLoopProtection` |
| Demo isolation | `TestDemoMode` |
| Masked values do not leak through lists, the stream or search | `TestCaptureFidelity`, `TestLiveStream`, `TestListFilterSearchAndPagination`. Each was confirmed to fail without the fix |

### Design and accessibility

| Requirement | Verified by |
|---|---|
| No serious or critical axe violation (WCAG 2.1 A and AA rules) | e2e: the main pages in the light theme at 1440 px, and the inspector and operations pages in the dark theme at 390 px and 1440 px |
| Keyboard use | e2e "keyboard: command palette and list navigation" |
| Offline, error, empty and not-found states | e2e "states" |
| Landing page with synthetic preview, onboarding | e2e "landing page", "setup" |

### Formal model and properties

| Technique | What it checks |
|---|---|
| TLA+ (`spec/tla`) | Fence uniqueness, budget, real success, finality, liveness. See [the model README](../spec/tla/README.md) |
| Property test (`rapid`) | Sign then verify succeeds for every provider and payload |
| `TestDecideInvariants` | The retry decision never exceeds the budget or the deadline |
| Fuzz: `FuzzVerifyNeverPanics` | Signature verification never panics on arbitrary headers and bodies |
| Fuzz: `FuzzParsePath` | The JSON path parser never panics and is bounded |
| Fuzz: `FuzzBody` | Redaction never panics, keeps JSON valid, and always masks a configured field |

## Findings of the final review

The review was done by the same author as the code. It was **not** an independent
third-party review. It found these defects, and all were fixed:

| Finding | Fix |
|---|---|
| The event list and the live stream returned credential-like query parameters unmasked | Masked in both. Regression tests added |
| Search matched credential header values, so it could confirm guesses about them | Credential values are not indexed. Regression test added |
| Search with four `OR`-ed columns could not use the index (1.2 s for 16,500 events) | One lower-case column with a trigram index (4 ms for a rare term, 54 ms worst case) |
| The Go standard library had a known vulnerability (GO-2026-6859) | Go 1.26.11 |
| The metrics token comparison was not constant-time | `subtle.ConstantTimeCompare` |
| `ReleaseLeases` was unused and had a weaker fence than `CompleteAttempt` | Removed |
| Muted text on a selected row was below 4.5:1 contrast in the dark theme | Token changed. The dark desktop view is now in the accessibility test |
| The API rate limit was not configurable | `WE_API_RATE_PER_SEC` |
| Install instructions in two places named a command that was not the tested path | Corrected to `scripts/init-env.sh` |
| A delivery could end `dead` although the destination had accepted it, when the success came from a worker that had lost its lease | A late success now finishes every open delivery. Model properties and a regression test added |
| An attempt row could stay `running` for ever when its worker died after the delivery finished by another path | Such rows are closed. Failure test invariant I9 |
| Behind a proxy, a client inside the trusted network was recorded with the address of the proxy | The first address of a fully trusted chain is used. `TestClientIP` |

## Deployment checks

These were run by hand on 2026-12-04 from a fresh clone, with Docker Compose.

| Check | Result |
|---|---|
| `scripts/init-env.sh`, `docker compose up -d` | Both services healthy. `/readyz` ready. Schema version 2 |
| Setup, endpoint, ingest, restart of the server | The event is still there after the restart. Search works |
| Hardening of the container | User `nonroot`, read-only root file system, all capabilities dropped, health check passes |
| Memory when idle | Server 36 MiB, PostgreSQL 79 MiB |
| `/metrics` from outside the container without a token | `403` |
| Caddy overlay (`deploy/compose.caddy.yml`) with the internal certificate authority of Caddy and the names `hooks.localhost` and `in.localhost` | TLS verified against the Caddy root certificate, HTTP/2. Port 80 redirects with `308` |
| Session cookie behind TLS | `Secure` and `HttpOnly` |
| Host separation | An ingest path on the application host answers `404`. The API on the ingest host answers `404` |
| Live stream through the proxy | The event arrived on the stream within 1.5 s. No buffering |
| Client address behind the proxy | The address that Caddy saw was recorded. A spoofed `X-Forwarded-For: 203.0.113.99` was ignored |
| Release archives | Built for 5 targets. The binaries ran on `darwin/arm64`, `darwin/amd64` (Rosetta), `linux/arm64` and `linux/amd64` (in a container) |

**How the image for these checks was made.** The image used the final stage of the
`Dockerfile` unchanged, with the `linux/arm64` binaries from `scripts/release.sh`. The two
build stages of the `Dockerfile` (Node.js and Go inside Docker) were **not** run again,
because they need about 3 GB of disk space. They last ran successfully at an earlier
commit. Since then only the Go image tag changed, to `golang:1.26.11-bookworm`. That tag
exists.

## Known gaps

Read this section before you depend on the project.

### Not verified

- **The CI and release workflows have never run on GitHub.** There is no GitHub
  repository yet. `actionlint` reports no problem. The commands that the workflows call
  were run locally, except `docker build` (see above).
- **The complete `docker build`** was not repeated after the last changes. See
  "Deployment checks".
- **Certificates from a public authority.** The Caddy overlay was run with the internal
  authority of Caddy. Automatic certificates for a real domain need a public server.
- **Windows.** The Windows binaries are built. They were not executed.
- **Accessibility:** automated checks in three browser engines. No test with a screen
  reader was done. An automated test cannot replace it.
- **Large databases.** The largest database in any test had about 34,000 events and
  49,000 attempts (the failure test). No test with millions of events was done. The
  development machine did not have the disk space.
- **Long runs.** The longest run under load was 5 minutes.
- **No external security audit**, and no independent review. The same author wrote and
  reviewed the code.

### Not built

- Multi-factor authentication, single sign-on, password reset by email. The server sends
  no email. Invitations are links that an administrator passes on.
- Encryption of event payloads at rest.
- Partitioning of the `events` table. Retention deletes rows in batches.
- Published packages. The SDK is not on npm. There are no hosted binaries.
- A public demo deployment. Demo mode exists and is tested, but nothing is deployed.
- Exactly-once delivery and ordered delivery. See the architecture document.

### Known limits

- Rate limits are per process and per client address.
- Search covers the first 64 KiB of a text body. A search term that matches most events is
  slower than a rare term.
- Configured body redaction is a display filter. Search still matches the original text.
- The TLA+ model covers one delivery. It does not model rate limits or pause.
- PostgreSQL replication and failover were not tested. See
  [failure-testing.md](failure-testing.md).
- The project has not been used in production.
