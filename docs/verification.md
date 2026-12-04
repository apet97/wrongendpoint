# Verification

This document maps each requirement to the check that proves it. It also lists what was
**not** verified. All results were measured on 2026-12-04 on the development machine
(macOS arm64, 8 CPUs, Go 1.26.11, PostgreSQL 18.6 in Docker).

## Results of the last full run

| Suite | Command | Result |
|---|---|---|
| Go unit and integration tests with the race detector | `make test-race` | 93 test functions in 12 packages. All passed. The integration package took 108 s |
| SDK unit tests | `pnpm --filter @wrongendpoint/sdk test` | 15 passed. 3 live tests are skipped here and run in `TestTypeScriptSDK` |
| Web unit tests | `pnpm --filter @wrongendpoint/web test` | 18 passed |
| End-to-end and accessibility | `make e2e` | 15 passed (Chromium, about 70 s) |
| Fuzz targets | `make fuzz` | 3 targets, 20 s each, about 2.5 million executions in total. No failure |
| TLA+ model | `make tla` | 1,112,650 distinct states. No error. The expected duplicate trace was found |
| Static checks | `make lint` | `gofmt`, `go vet`, TypeScript: clean |
| Known vulnerabilities | `govulncheck ./...`, `pnpm audit --prod` | None found |
| Benchmark | `make bench` | [bench/results/RESULTS.md](../bench/results/RESULTS.md) |

The integration tests use a real PostgreSQL server. They do not mock the database.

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
| 6 | Fencing of stale workers | `TestStaleWorkerCannotOverwriteDelivery`, TLA+ `FenceUnique` |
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
| Proxy trust | `TestClientAddressAndProxyTrust` |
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

## Known gaps

Read this section before you depend on the project.

### Not verified

- **The CI and release workflows have never run.** There is no GitHub repository yet.
  The commands that they call were run locally.
- **The container image was not rebuilt after the last changes.** The image was built and
  a fresh-clone install was verified at an earlier commit (53.6 MB image, server about
  31 MiB idle). The development machine then ran out of disk space, so the build was not
  repeated. The later changes are a second migration, the search change, the masking
  fixes and Go 1.26.11. The base image tag `golang:1.26.11-bookworm` exists.
- **Release archives:** `scripts/release.sh` was run for `darwin/arm64` only. Both
  binaries also compile for `windows/amd64` and `linux/arm64`. The binaries for other
  systems were not executed.
- **The Caddy TLS overlay** (`deploy/compose.caddy.yml`) was not run against a real
  domain.
- **Browsers:** the end-to-end tests use Chromium only.
- **Accessibility:** automated checks only. No test with a screen reader was done.
- **Load:** the benchmark is short (6000 requests per scenario) and shares one laptop
  with the database and the load generator. No soak test and no test with a large
  database were done.
- **No external security audit.**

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
- The project has not been used in production.
