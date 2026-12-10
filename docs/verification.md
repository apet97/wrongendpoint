# Verification

This document maps each requirement to the check that proves it. It also lists what was
**not** verified.

## Verification results

All eight jobs passed on the [final product checkpoint `1ac7dce`](https://github.com/apet97/wrongendpoint/actions/runs/47588726377). See the [phase report](phase-report.md) for the benchmark, parent failures, security review scope and failed two-hour recovery.

Continuous integration runs on GitHub for every push:
<https://github.com/apet97/wrongendpoint/actions>. The table describes the jobs. The run
for a commit is linked from the commit on GitHub. The table retains the Phase 3 checkpoint:
[`fe59471`, Phase 3 verification](https://github.com/apet97/wrongendpoint/actions/runs/47566874021). All eight jobs passed. The [Scale timeout checkpoint `978eb46`](https://github.com/apet97/wrongendpoint/actions/runs/47557873445) was also green. All eight jobs also passed on [Phase 2, `7cc07e9`](https://github.com/apet97/wrongendpoint/actions/runs/47556971514).

| CI job (GitHub-hosted runners) | What it runs | Result |
|---|---|---|
| Lint, unit and integration tests | `make build`, generated files are current, `make lint`, `make test-race` (the complete suite with the race detector, real PostgreSQL 18.6), `make test-js` | Passed on `fe59471` |
| End-to-end and accessibility tests | `make e2e` in Chromium, Firefox and WebKit (3 jobs) | 23 passed in each engine on `fe59471` |
| Failure test | `make chaos`: 90 s of load with process and PostgreSQL kills, directed scenarios, 16 invariants | 0 violations |
| Fuzz targets and TLA+ model | `make fuzz`, `make tla` | 1,165,786 core; 226,158 retention; 2,940,592 concurrency; 5,336 competing-destination states; expected duplicate counterexample. The whole job took 5 min 14 s on `fe59471` (5 min 9 s on `978eb46`) |
| Windows build and tests | Both binaries are built and run on `windows-latest`. Unit tests. Integration tests against the PostgreSQL server of the runner image | Passed |
| Container image builds | `docker build` of the complete `Dockerfile`, then `docker run … version` | Pass |

The `Scale` workflow is started by hand. Its last runs:

| Job | Result |
|---|---|
| Benchmark with 3,021,520 events (7,686 MiB) | [Scale job result](../bench/results/SCALE.md). The worst search p95 was 5.7 ms (2% term); all requests succeeded. |
| Two-hour repeat, `3102c33` | **Failed.** 307,158 open at drain start, 239,416 after 240.446 s; recovery 0/25. All 784,865 acknowledgements retained. I16 found zero excess in 934,636 checks. [All 16 results](../bench/results/SOAK.md). The [repeat benchmark](../bench/results/SCALE.md) passed. |
| Two-hour failure test, `978eb46` | **Failed.** 800,193 acknowledged events retained, but 358,581 deliveries pending after 240 s of drain. Recovery probe 0/25. See [all seven failed checks](../bench/results/SOAK.md). |
| Earlier benchmark with 1,016,520 events in the table (2.6 GB) | [bench/results/SCALE.md](../bench/results/SCALE.md). Ingest stayed at 3,700 to 7,200 events per second over one million events with 0 errors. List: 7 ms. Search: 9 ms for a rare term, 1.3 ms for a common term |
| Failure test for 20 minutes (before the review) | [bench/results/SOAK.md](../bench/results/SOAK.md). 427 faults, 143,998 requests, 14 invariants, 0 violations |

Results from the development machine (macOS arm64, 8 CPUs):

| Check | Result |
|---|---|
| Failure test, 90 seconds | On `3102c33`: 8,119 acknowledged and 8,126 stored; 16 invariants reported no violation. I6 had no dead letters to check in this run. The 11,355 sink arrivals included 11,337 at limit 32, six at limit 4, and 12 at limit 1. I16 made 11,367 checks and detected no excess. The queue drained from 3,862 to zero in 22.721 s. `TestFlightMeterMeasuresEachArrivalUntilCompletionOrExactTimeout` and `bench/check-chaos-coverage.py` check the meter and its coverage. |
| Benchmark | [bench/results/RESULTS.md](../bench/results/RESULTS.md). Measured on the code of the review (2026-12-05) |
| Known vulnerabilities | `govulncheck ./...`, `pnpm audit --prod`: none found |
| Workflow files | `actionlint`: clean. Phase 2: 37 action references use full commit SHAs (0 on the parent); weekly Dependabot checks configured |
| Third-party notices | `make check-notices` checks the Go and web licenses. Missing and stale notice files both failed the check. Byte comparisons passed for the runtime image filesystem, a local darwin/arm64 tar.gz and a local windows/amd64 zip. No image or archive was published |

Local Phase 3 gates: `make openapi lint test-race test-js check-notices`, 23 Playwright tests per engine, `actionlint`, TLC, 90-second chaos, synchronous and asynchronous promotion. The first hosted two-hour run used `978eb46`, not the expanded sink meter. It failed its drain and six other checks.

The integration tests use a real PostgreSQL server. They do not mock the database.

## Acceptance matrix

Final product inventory (`1ac7dce`, darwin/arm64): `go test -list '^(Test|Fuzz)' ./...` listed 157 top-level Go tests and three fuzz targets. `make test-js` ran 16 SDK tests and 18 web tests; the three SDK live-server tests run through Go integration instead. Playwright ran 31 tests in each of Chromium, Firefox and WebKit. `TestPostgresTextRejectsNULAndInvalidUTF8` and `TestTruncateToValidUTF8` cover the Phase 0 search-text helpers. See the [phase and parent-failure report](phase-report.md).

### Credential regression checks

`TestCLILocalTestAlwaysRequiresReveal` verifies that a token without `events:reveal` never sends a local test request. `TestTestCaseSensitiveHeaderBackfill` checks built-in and custom endpoint headers. `TestDestinationURLChangeRequiresAuthForNewOrigin` checks explicit `auth` even when the old destination had none. All three failed on `7d61f2c`. The destination edit browser test failed there on the required basic-auth inputs; it also checks header and signing-secret inputs.

`TestSavedRequestDisplayIsConsistentAcrossResponses` checks direct creation, capture with a different target, detail, configuration export, editing a masked request, reveal and missing source policy. Five display assertions failed on `978eb46`.

### Claim cost and dispatch time

`bench/claim-work.py` inserts 50,000 expired attempts in temporary tables. Both queries counted three occupied slots, including a null legacy lease, a running lease and an unexpired lost attempt. The query on `34b18e0` visited 834 buffers; the indexed query visited 25. `TestWorkerCannotStartARequestAfterItsAttemptLease` blocked a real worker before sending. The parent sent one expired request. The fixed worker sent none; a fresh claim delivered once. `TestTestingTools` in [parent CI](https://github.com/apet97/wrongendpoint/actions/runs/47570780625) found a separate test-sink handler race. The reader and writer now share a mutex. `TestSinkSwitchesResponseWhileServing` reproduced the race on the parent with direct writes and passed on the synchronized fixture.

One [pre-guard local run](../bench/results/chaos-before-send-fence.json) reached peak 40/32. A [repeat of its fault seed](../bench/results/chaos-repeat-send-fence.json) reached 32/32 and passed every check. Scheduling is not deterministic; the blocked-read regression is the direct evidence for the dispatch guard.

### Conditional edits

`TestEditableResources` checks strong GET/PATCH/DELETE ETags, weak and stale tags, 412 with the current tag, and deletion for the eight Phase 2 editable resource paths. `TestConcurrentEditsMergeOrReject` holds the endpoint row lock until two HTTP writers wait on it. Without `If-Match`, both disjoint edits survive. With the same `If-Match`, only one succeeds. Both cases failed on `14bd85a`. The Playwright test “two editors cannot overwrite a destination changed after the form opened” failed on that parent at the missing request header. It checks conflict recovery and draft retention on the fixed UI.

### Product areas

| # | Requirement | Verified by |
|---|---|---|
| 1 | Accounts, sessions, setup token | `TestSetupLoginAndSessions`, e2e "setup creates the first account" |
| 1 | Roles, scoped tokens, audit | `TestRolesTokensAndAudit`, `TestEveryOperationDeclaresPermission`, `TestPermissions`, `TestRotateTokenOfAnotherUserIsRefused`, `TestRotateCannotWidenScopes` |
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
| 5 | Destination auth and health | `TestDeliverySuccessTransformAndHistory`, `TestDestinationOwnershipVerification`, `TestVerificationDoesNotUndoAConcurrentPause` |
| 5 | Credentials on a URL change to a new origin | `TestDestinationURLChangeRequiresAuthForNewOrigin`, e2e "editing a destination URL to a new origin asks for credentials again" |
| 6 | Retry with backoff, dead letter, manual retry, cancel | `TestRetryBackoffThenSuccess`, `TestDeadLetterManualRetryAndCancel`, `TestBackoffBounds`, `TestDecide`, `TestDecideInvariants`, `TestRetryAfter` |
| 6 | Pause, concurrency limit, rate limit | `TestPauseResumeAndConcurrencyLimit`, `TestDestinationRateLimit` |
| 6 | The concurrency limit counts requests in flight | `TestCancelDuringFlightDoesNotFreeTheConcurrencySlot`, failure test I16, TLA+ `InFlightWithinLimit` |
| 6 | Several workers, no duplicate claim | `TestConcurrentEnginesDoNotDuplicate` |
| 6 | Crash recovery | `TestWorkerCrashAfterDestinationProcessedRequest`, `TestWorkerProcessKilledMidDelivery` (a real process, `SIGKILL`), `TestPendingDeliveriesSurviveRestart` |
| 6 | Fencing of stale workers | `TestStaleWorkerCannotOverwriteDelivery`, `TestLateSuccessFromStaleWorkerIsFinal`, `TestCompleteAttemptAndCancelDoNotDeadlock`, TLA+ `FenceUnique` and `StaleOnlySucceeds`, failure test I13, I14 and I15 |
| 6 | Correctness under process and database kills | The failure test, invariants I1 to I15. See [failure-testing.md](failure-testing.md) |
| 6 | Poison deliveries, graceful shutdown | `TestPoisonDeliveryDeadLetters`, `TestGracefulShutdownFinishesInFlight` |
| 7 | Replay, edits, provenance | `TestReplaySemantics`, e2e "retry a dead letter, replay an event with a preview" |
| 7 | Bulk replay with confirmation | `TestBulkReplayRequiresConfirmationAndRespectsDestinationState` |
| 8 | Mock matching, parameters, sequences, faults, templates | `TestPattern`, `TestDeterministicResolution`, `TestValidateRule`, `TestMockEndpoints`, e2e "mock endpoint" |
| 8 | OpenAPI import | `TestImportOpenAPI`, `TestMockOpenAPIImport` |
| 9 | Templates, signing, schema, saved tests, CI output | `TestTestingTools`, `TestEvaluate`, `TestTemplatesAreWellFormed`, `TestRequestSchemaValidation`, e2e "save a captured event as a test" |
| 9 | Credential headers in test cases are encrypted, masked and revealed under audit | `TestTestCaseCredentialHeadersAreEncrypted`, `TestTestCaseSensitiveHeaderBackfill` |
| 10 | CLI commands, JSON output, exit codes | `TestCLI` (runs the CLI in the test process through `cli.Run`, not the built binary) |
| 10 | Local forwarding | `TestCLIListenForwardsToLocalService` |
| 11 | OpenAPI document is current and well-formed | `TestOpenAPIDocumentIsCurrent`, `TestOpenAPIDocumentShape` |
| 11 | Every response matches the contract | The integration test client validates each API response against the OpenAPI schema |
| 11 | Idempotency keys, scoped to (workspace, actor) | `TestIdempotencyKeys` (two users) |
| 11 | TypeScript SDK | 16 unit/example tests, `TestTypeScriptSDK` (3 tests against a real server), README examples are type-checked |
| 12 | MCP server | `TestMCPServer` (an MCP client session over an in-memory transport, including scopes and the confirmation flow). The earlier manual stdio check listed 18 tools. The Phase 4 in-memory test checks 28 tools, output schemas and resource templates |
| 13 | Metrics, health endpoints | `TestOperationalEndpointsAndHostSeparation`, e2e "operations dashboard" |
| 14 | Retention, safe for active deliveries | `TestRetentionCleanup`, `TestRetentionDoesNotDeleteARetriedDelivery`, TLA+ `NoOpenDeliveryDeleted` |
| 14 | Export, deletion | `TestExportAndEndpointDeletion`, `TestConfigurationExportIsComplete`, `TestExportEndMarker` (page two read failure), `TestCLIExportVerifiesTheEndLine`, `TestExportStreamValidation` (truncation, malformed and trailing records) |
| 14 | Migrations | `TestMigrations`. An upgrade of a version 1 database with 8 events was also run by hand: all rows were converted |
| 14 | Backup and restore | Run by hand: `pg_dump`, restore into an empty database, equal row counts and body hash |

### Security

| Requirement | Verified by |
|---|---|
| Local source, image and passive HTTP review | [Commands, findings, dispositions and limits](security-review.md); `TestTrustedPageIsolationHeaders`, `TestPoolSizeMustFitPostgresPoolType`, `TestPasswordOnlyAcceptsFullLengthDigest`, `TestChaosRejectsOtherContainerBeforeConnecting`, `TestOrdinaryChaosRequiresLocalDatabaseBeforePortLookup` |
| SSRF policy, address classes, IPv6 forms (mapped, compatible, translated, NAT64, 6to4, outside 2000::/3) | `TestCheckAddrStrict`, `TestCheckAddrTrustedAndLists`, `TestCheckURL` |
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
| Masked values do not leak through delivery attempts, request previews or test cases | `TestDeliveryAttemptsPreviewsAndTestCasesAreRedacted`. Confirmed to fail on commit 3dd81b5 |

### Design and accessibility

| Requirement | Verified by |
|---|---|
| No serious or critical axe violation (WCAG 2.1 A and AA rules) | e2e: the main pages in the light theme at 1440 px, and the inspector and operations pages in the dark theme at 390 px and 1440 px |
| Public page landmarks | `scripts/a11y-public.py`, [24 states](accessibility-public.json): landing, setup, sign-in, registration, invalid invitation and missing page. The public-landmark Playwright test failed on `978eb46`. |
| Accessible names, focus and heading structure in both themes and viewports | `scripts/a11y-walk.py`, [318 state summaries](accessibility-results.json); agent-browser 0.43.0 snapshots and axe 4.12.0. Focus moved inside on all 134 dialog openings and returned to the opener on Escape. No unnamed controls in the checked roles and no axe violations. e2e “the event permalink has a page heading” and “page landmarks, headings, table headers and scrolling regions survive a narrow viewport” both failed on the pre-fix UI. |
| Keyboard navigation, nested dialogs and inspector states | Playwright: “closed mobile navigation has no offscreen tab stops and Escape returns focus”, “a project deletion dialog can be dismissed without removing the project”, and the two-editor stale conflict. Each failed on `978eb46`. The inspector tests check the JSON group name and the verification outline. The snapshot walk includes 40 inspector tabs and a nested conflict at each size and theme. |
| MFA accessibility | `scripts/a11y-mfa.py` checked [24 additional states](accessibility-mfa.json): setup, enrollment, recovery, sign-in challenge, invalid code and enabled status at two widths and in two themes. No unnamed checked controls or axe violations. No secret values or QR images retained. The 318-state Phase 3 walk did not include these screens. |
| SSO accessibility | `scripts/a11y-oidc.py` checked [16 states](accessibility-oidc.json) in two themes and widths: sign-in, signed-in, cancelled callback and invalid state. No unnamed checked controls or axe violations. See the Phase 5 identity checks. No hosted provider tenant or screen reader was used. |
| Keyboard use | e2e "keyboard: command palette and list navigation" |
| Menus, focus return from dialogs, live announcements | e2e "keyboard and accessibility tree: menus, focus return from dialogs, announcements". Every assertion failed on commit 3dd81b5 |
| Offline, error, empty and not-found states | e2e "states" |
| Landing page with synthetic preview, onboarding | e2e "landing page", "setup" |

### Formal model and properties

| Technique | What it checks |
|---|---|
| TLA+ (`spec/tla`) | Fence uniqueness, budget, real success, finality, deletion of events, liveness. See [the model README](../spec/tla/README.md) |
| Property test (`rapid`) | `TestSignVerifyRoundTrip`: generated payloads for GitHub, Stripe, Shopify, Standard Webhooks and two generic HMAC configurations. Six additional providers have independent vectors below. |
| `TestDecideInvariants` | The retry decision never exceeds the budget or the deadline |
| Fuzz: `FuzzVerifyNeverPanics` | Signature verification never panics on arbitrary headers and bodies |
| Fuzz: `FuzzParsePath` | The JSON path parser never panics and is bounded |
| Fuzz: `FuzzBody` | Redaction never panics, keeps JSON valid, and always masks a configured field |

## Findings of the independent review

An independent review was made on 2026-12-05, starting at commit 3dd81b5. It is a code
review with tests. It is not a security audit. Each fix has a test that failed on 3dd81b5.

| Finding | Fix |
|---|---|
| An administrator could rotate the API token of an owner and receive its secret. The token acts with the role of its owner, so the administrator could act as an owner and promote itself | Only the owner of a token can rotate it. `TestRotateTokenOfAnotherUserIsRefused` |
| An API token could rotate a sibling token with wider scopes and receive its secret | An API token can rotate only a token whose scopes it holds. `TestRotateCannotWidenScopes` |
| Delivery attempts and request previews (delivery, route, replay) showed credential-like query parameters (with `forward_query`), the headers and body fields that an endpoint redacts, and the `Set-Cookie` header of a destination, to viewers. Test runs against a destination showed its `Set-Cookie` header | Masked like the event detail. `TestDeliveryAttemptsPreviewsAndTestCasesAreRedacted` |
| A test case created from an event copied credential-like query parameters and the redacted headers, also without `include_sensitive_headers`. Viewers can read test cases | Left out unless `include_sensitive_headers` is set. Same test |
| Retention could delete a delivery that an operator had just retried: the retention statement decided from a snapshot, and the cascade deleted the re-opened delivery. The same race existed for replays and for the delete operation | Lock the events, re-check in a later statement; a retry locks the event. `TestRetentionDoesNotDeleteARetriedDelivery`, TLA+ `NoOpenDeliveryDeleted` |
| Ownership verification wrote back the whole destination when it finished (up to 20 s later). A pause or an archive made meanwhile was undone | Only the verification columns are written, for the URL that was checked. `TestVerificationDoesNotUndoAConcurrentPause` |
| `CompleteAttempt` locked the attempt row before the delivery row; cancel and the reaper lock the other way. PostgreSQL aborted one of them with a deadlock | The delivery row is locked first. `TestCompleteAttemptAndCancelDoNotDeadlock` |
| The strict outbound policy allowed IPv6 addresses outside 2000::/3, including IPv4-translated addresses such as `::ffff:0:7f00:1` (127.0.0.1 behind a SIIT translator). The trusted policy allowed the metadata address in that form | IPv6 outside 2000::/3 is refused (NAT64 excepted); the IPv4 address inside a translated address is checked. `TestCheckAddrStrict`, `TestCheckAddrTrustedAndLists` |
| The configuration export contained at most 200 resources of each kind | Every page is exported. `TestConfigurationExportIsComplete` |
| Release archives did not contain the `NOTICE` file | Added to `scripts/release.sh`. Checked by the release verifier and `TestNativeReleaseInstall` |
| Removing the late-success rule passed all 14 invariants of the failure test | Directed scenario and invariant I15. Mutation M5 in [failure-testing.md](failure-testing.md) |
| Accessibility: menus had no arrow-key navigation and did not move focus; closing a dialog sent focus to the page body; new live events and error messages were not announced; token buttons had the same name in every row | Fixed. End-to-end test "keyboard and accessibility tree" |

## Findings of the author's own review

The first review was done by the same author as the code. It found these defects, and all
were fixed:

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
| With one million events, a search for a term that most events contain took 2.8 s | The search looks at the newest rows first. Now 1.3 ms. Found by the `Scale` workflow |
| On Firefox in CI, one end-to-end locator matched two elements | Exact locator |
| A fresh install of the SDK had no Node.js type definitions | Declared as a development dependency. Found by CI |
| On Windows, the OpenAPI comparison failed because of CRLF line endings | `.gitattributes` forces LF. Found by CI |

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
`Dockerfile` unchanged, with the `linux/arm64` binaries from `scripts/release.sh`. The
complete `Dockerfile`, with its Node.js and Go build stages, is built by CI on every push.

## Release packaging and readiness gate

`scripts/release.sh VERSION` builds a release from one commit into `${WE_RELEASE_DIST:-dist}`.
It empties `internal/web/dist` and rebuilds the web application, regenerates
`api/openapi.yaml`, `api/llms.txt` and the SDK types and fails if they differ from the
committed copies. All timestamps come from the commit time, so two builds of one commit with
the same toolchain have identical digests. The toolchain is pinned in
`scripts/release-toolchain.env` (Go, Node.js, npm, pnpm, buildx and the BuildKit image by
digest); the script refuses any other version with a named reason, and the manifest records
the pins rather than host details. The output directory must be `./dist` or lie outside the
checkout and may hold only files from an earlier release build; the script refuses the
checkout, its parents, other directories in it and directories with other files, and
removes only earlier release files.

| Artifact | Content |
|---|---|
| `wrongendpoint_VERSION_OS_ARCH.tar.gz` (`.zip` for Windows) | `wrongendpoint-server`, the CLI `wrongendpoint`, `LICENSE`, `NOTICE`, `THIRD_PARTY_NOTICES.md` |
| `wrongendpoint-sdk-X.Y.Z.tgz` | `@wrongendpoint/sdk`, packed by `scripts/pack-sdk.sh` with the release version |
| `terraform-provider-wrongendpoint_X.Y.Z_OS_ARCH.zip` | Built for every target when `integrations/terraform` exists; none in this revision |
| `wrongendpoint_VERSION_oci.tar` | OCI layout: one image index for `linux/amd64` and `linux/arm64`. The `Dockerfile` runtime stage with the archived Linux binaries |
| `release-manifest.json`, `SHA256SUMS` | Revision, clean-tree flag, toolchain versions, ldflags, lockfile and contract digests, target matrix, per-artifact binary digests, OCI index and platform manifest digests |

`scripts/verify-release-readiness.sh` is the publication gate. It accepts only a decision
signed (`ssh-keygen -Y sign`) by `release-qualification@wrongendpoint` in the namespace
`wrongendpoint-release-readiness@v1`, checked against an allowed-signers file supplied from
outside the candidate. The decision must be `READY` and name the peeled commit, the version,
the manifest digest, every artifact digest and the OCI index and platform digests. The
verifier then checks the files: no missing, altered or unlisted object; archive contents
and executable bits; the SDK name and version; image binaries identical to the archived
Linux binaries; every OCI blob against its digest; a clean source tree; the pinned ldflags
and target matrix. Only an accepted decision reaches the publication sentinel, which
publishes nothing. `--verify-only` stops before it.

The tag workflow (`.github/workflows/release.yml`) peels the tag, runs the verifier
self-test, installs the pinned Node.js, buildx and BuildKit, rebuilds the release, and verifies it against
`decisions/TAG/decision.json` on the `release-readiness` branch with the
`WE_RELEASE_ALLOWED_SIGNERS` repository variable. Native install jobs re-verify the
downloaded objects on Linux amd64/arm64, macOS amd64/arm64 and Windows amd64 runners, then
run the binaries offline: versions, `wrongendpoint-server openapi` compared with
`api/openapi.yaml`, and a known GitHub signature computed by `wrongendpoint sign`. The publication job re-verifies and reaches the no-op sentinel. No job has
write permissions, registry credentials or upload steps. The real `READY` or `BLOCKED`
decision is produced by the qualification step (T38), not by this repository.

| Check | Command | Result (2026-12-10, macOS arm64, Docker Desktop) |
|---|---|---|
| Verifier self-test, offline with a labelled test key | `sh scripts/verify-release-readiness.sh --self-test` | 36 cases. Exact `READY` reaches the sentinel. Missing, unsigned, `BLOCKED`, stale revision, wrong version, untrusted, edited, wrong-namespace and expired signatures, a trust root inside the tree or artifact directory, altered or missing archive, SDK, provider and OCI objects, an unlisted object, an altered manifest or `SHA256SUMS`, a rebuild with other digests, and signed releases with defects are denied |
| Packed SDK in a clean consumer | `go test ./internal/integration -run TestPackedSDKConsumer` | The tarball installs into a project outside the workspace, type-checks with `strict`, and creates an endpoint, captures, lists and reads an event and receives a typed `404` from a live server |
| Reproducible build, gate and install | `go test ./internal/integration -run TestNativeReleaseInstall` | `release.sh` refuses `.`, `..`, `/`, `docs`, a directory with a foreign file and a symlinked `SHA256SUMS` without deleting anything, and refuses a `node` that differs from the pin. Two builds of a clean committed snapshot have identical digests for all 9 files. The real verifier accepts the exact `READY` and denies 8 altered, missing, stale, `BLOCKED` and mismatched cases. Matrix below |

| Target | How it ran in `TestNativeReleaseInstall` |
|---|---|
| `darwin/arm64` | Native. Version, offline `openapi` equal to `api/openapi.yaml` and `sign`. Fresh schema migrated by the installed server; separate API and worker processes; API and worker health checks; initial setup; the installed CLI created an endpoint and listed its captured event; the embedded UI and a script asset were served |
| `darwin/amd64` | Emulated (Rosetta 2): server and CLI versions |
| `linux/arm64` | Native in a Linux container on the Docker host: archive binaries; image with PostgreSQL, API and worker role containers (read-only, no capabilities), health checks, CLI and embedded UI |
| `linux/amd64` | Emulated in a Linux container: the same checks as `linux/arm64` |
| `windows/amd64` | Cross-built only: both executables checked as x86-64 PE files. The tag workflow runs them on a Windows runner |

The images are imported from the OCI layout one platform at a time, and the test checks that
the imported layer digests equal the layout's `diff_ids`.

## Known gaps

Read this section before you depend on the project.

### Not verified

- **Certificates from a public authority.** The Caddy overlay was run with the internal
  authority of Caddy. Automatic certificates for a real domain need a public server.
- **The release workflow.** It runs when a version tag is pushed. No tag was pushed, so
  the gate, the hosted native install jobs (including the only Windows execution) and the
  no-op publication sentinel have not run on GitHub. `scripts/release.sh`, the verifier and
  both release tests were run locally. Reproducibility was checked on one macOS arm64 host
  with the pinned toolchain; a byte-identical rebuild on a hosted Linux runner with the same
  pins has not been observed.
- **Accessibility:** automated checks in three browser engines, and end-to-end tests for
  menus, focus return and live regions. A screen-reader test is explicitly out of scope and was not done. An
  automated test cannot replace it.
- **Larger and longer.** The largest database in any test had 3,021,520 events. The
  longest runs under faults were two hours; both recovery gates failed. Nothing was run for days.
- **No external security audit.** One independent code review was made (see above). It
  did not cover every area; its report lists what it did not review.

### Not built

- WebAuthn, SCIM and password reset by email. TOTP MFA, generic OIDC and administrator-issued reset links are implemented. The server sends no email. Invitations and reset links require private out-of-band delivery.
- Retroactive encryption of old event rows.
- Partitioning of the `events` table. Retention deletes rows in batches.
- Published packages. The SDK is not on npm. There are no hosted binaries or registry
  images. Publication in the release workflow is a no-op sentinel.
- Enterprise identity (T31): WebAuthn, SCIM and service accounts are deferred.
- A public demo deployment. Demo mode exists and is tested, but nothing is deployed.
- Exactly-once delivery and ordered delivery. See the architecture document.

### Known limits

- Rate limits are per process and per client address. The sign-in limit is also per
  account: repeated failed attempts from anywhere slow down sign-in for that account.
- The destination concurrency limit counts attempts in flight: an attempt holds a slot
  until its worker records an outcome or its lease expires, whichever comes first. A
  cancel or a late success does not free the slot early (invariant I16, TLA+
  `MCConcurrency.cfg`, `TestCancelDuringFlightDoesNotFreeTheConcurrencySlot`).
- Configured header redaction is a display filter too. Search matches the values of
  headers that an endpoint redacts by configuration in unsealed rows (built-in credential values are not indexed). Sealed rows index only the path.
- A test case stores credential headers and endpoint-redacted headers encrypted; every
  response masks them (`"sensitive": true`). The body is shown with the endpoint's body
  redaction applied; `reveal=true` (member role, `events:reveal` scope, audited) returns
  the originals.
- When the URL of a destination moves to a new origin, the PATCH must carry `auth` for
  the new origin, or clear the credentials, or an administrator sends `keep_auth` (which
  is audited with the old and the new host). A path-only change keeps the credentials.
- Search covers the first 64 KiB of a text body. [Local million-event search measurements](../bench/results/SEARCH.md) passed the rare, common and 2% targets on one fixture. The final worst candidate p95 across 15 million-event workloads was 13 ms. The 21,520-event gate also passed. `TestSearchAfterEmptyPageAndNewEvents` checks fresh data and lookahead after a short page. `TestShortPageHintsExpireAndDoNotShareCollidingSlots` checks hint expiry and replacement. This does not bound latency for arbitrary distributions, filters or hardware. `TestFilteredSearchAcrossCursorBoundaries` checks exact pages and `has_more` in both directions.
- Export completion is explicit. `TestExportEndMarker` checks all 150 records on success and an incomplete end record after a read error on page two. A client must validate the end record even after HTTP 200.
- Without `events:reveal`, `listen` omits masked values. `TestCLIListenWithoutRevealScopeOmitsMaskedValues` sends eight concurrent events and checks the forwarded headers, query parameters and single notice.
- Configured body redaction is a display filter. Search still matches the original text.
- The full TLA+ model covers one delivery. A separate 5,336-state model checks three competing deliveries at two destinations with different limits. Neither models rate limits or pause. These only
  delay a claim.
- [Directed failover](failure-testing.md#streaming-replica-and-promotion) preserved 48/48 synchronous acknowledgements. With the async receiver disconnected, 32/48 were lost. Both modes accepted a new write after promotion without restarting the API. No external failover manager was tested.
- The project has not been used in production.

## Phase 5 feature checks

| Requirement | Evidence |
|---|---|
| TOTP, stored credentials, challenge, member policy, API token compatibility | `TestTOTPMatchesRFC6238AndRejectsReusedSteps`, `TestMFAEnrollmentChallengeAndWorkspacePolicy`. On `8a369f9` the workspace schema rejected `require_mfa` as an unknown field. |
| Administrator MFA reset | `TestMFAResetRespectsAccountAuthority` checks role, session, token and other-workspace boundaries, revoked sessions and committed audit. The parent returned 404 for the reset operation. |
| Endpoint IP allowlists | `TestEndpointIPAllowlistUsesTrustedClientAndStoresNothingOnDenial` checks the role, normalization, preview, direct/proxied IPv4 and IPv6, 403 before body size rejection, no event, and the exact metric increment. `TestAllowlistChangeDuringBodyReadIsAppliedBeforeInsert` changes policy after HTTP 100 Continue. `TestCIDRNormalizationAndAddressBoundaries` checks mapped IPv4 and prefix edges. Parent `a3fb1b5` returned 422 for the unknown field rather than 403/200. Playwright restricts and reopens a real endpoint; [20 browser/axe states](accessibility-allowlist.json). |
| Additional signature providers | `TestIndependentProviderVectors`, `TestVerificationOnlyKeysArePublicAndCurveSpecific`, `TestProviderCapturesMatchIndependentNodeSignatures`, `FuzzVerifyNeverPanics` and the template checks. All six create calls returned 422 on `682e945`. Node computes the signatures independently; the integration test checks actual capture, changed bytes and historical re-verification. Playwright selects all six policies and checks their templates. The [24-state walk](accessibility-providers.json) checked each policy at two widths in both themes. A 20 s local fuzz run executed 186,873 inputs. See [wire formats and limits](signature-providers.md). |
| Alerts | `TestAlertRulesUseWorkerLockCooldownAndHistory`: API-only instance plus two workers, held advisory lock, all three conditions, strict threshold boundary, two formats, destination auth, cooldown and retained history. On `d71c0ad`, create returned 404 instead of the required scope denial. `TestAlertWorkerRechecksNetworkAndDestinationPolicy` checks the strict client, pause and verification. `TestWorkspaceIsolation` covers rule IDs. Playwright manages a rule and inspects a real notification; [28 browser/axe states](accessibility-alerts.json). |
| Destination circuit breaker | `TestBreakerGatesClaimsAndAllowsOnlyOneProbe` checks the threshold, old outcomes, pending diagnosis, eight competing claimers, a failed probe, a replacement for an expired probe, a late success and disabling. Parent `918dbb1` rejected the policy (422); the expanded test also found no default circuit state. Playwright configures a destination, opens its gate using a failing HTTP sink and disables it; [20 browser/axe states](accessibility-breaker.json). TLC `ProbeSafety`: 74 generated, 25 distinct states; deleting the no-active-probe guard admits a counterexample. The local default-policy chaos run drained 4,202 to zero in 22.786 s, recovered 25/25 and passed 16 invariants (I16: 12,199 checks). |
| Event encryption | `TestSealedEventsReadDeliverExportAndSearch` checks authority, raw stored bytes, normal masking, delivery, original export, binary fidelity, mixed history, path-only search and failure on substituted ciphertext. On `1cb85a4` the workspace PATCH returned 422 for an unknown field, not the expected 403. `TestCaptureWaitsForEncryptionPolicyCommit` tests the policy boundary with an in-flight capture and matches a sealed mock by its decrypted query. Playwright: “owner seals new events and sees the path-only search limit”. The [agent-browser walk](accessibility-sealed.json) checked 16 states, including the mobile endpoint inbox. [Paired benchmark](../bench/results/sealed-events.json). |
| Password reset authority, expiry and consumption | `TestPasswordResetOnlySetupAccountAndOnce` checks ordinary administrators and tokens are denied, the one-hour hash, replacement, concurrent single use, old password/session/token revocation and instance audit. `TestResetPreservesMFAAndRequiresRecentAdministrator` verifies that a pending MFA challenge is invalidated but the enrolled factor survives. On `b242a32` reset-link creation returned 404 instead of the required scope denial. |
| Reset browser | Playwright “setup account issues a private link and a member redeems it once” and [24 accessibility states](accessibility-reset.json). An intermediate walk found that reopening a fragment on the same document did not reinitialize the form; the test now covers that case. No reset link was retained. |
| Generic OIDC | `TestOIDCLinksVerifiedEmailAndRequiresInvitation` checks PKCE exchange, single-use state tied to the browser, RS256/ES256, linking, no uninvited membership, local MFA and expired state. `TestOIDCRejectsUnverifiedIdentities` rejects wrong issuer, audience, expiry, nonce, signature, algorithm, unverified mail and disabled signup. `TestOIDCConfigurationRejectsPartialOrInsecureIssuer`, `TestOIDCDiscoveryUsesConfiguredIssuer` and the Playwright local issuer sign-in cover configuration and clients. Parent `811a420` did not advertise configured SSO. |
| MFA browser flow | Playwright “enroll an authenticator and sign in with a single-use recovery code” checks keyboard focus, the ten displayed codes and real sign-in. The enrolled account is disposable. |

## Phase 4 acceptance matrix

[CI on `8a369f9`](https://github.com/apet97/wrongendpoint/actions/runs/47578208274) passed all eight jobs.

On parent `3102c33`, the copied tests returned 404 for discovery, context and diagnosis. The event wait returned early. A sparse read returned unselected fields and accepted an unknown field. The dry-run POST created an endpoint (201). The MCP inventory contained 18 tools instead of 28. The CLI lacked the new commands and returned raw bytes in JSON body mode. The parent problem schema accepted an unknown code. The live SDK lacked `agentGuide`; compiling its README reported undeclared `eventId` and `id`. The unit, integration, SDK and three-engine browser results are separate from the hosted soak on `3102c33`.

| Requirement | Evidence |
|---|---|
| Discovery and problem details | `TestAgentDiscoveryUsesEffectivePermissions`, `TestAgentGuideMatchesServedContract`, `TestGeneratedAgentGuideIsCurrent`, `TestProblemContractRejectsUnknownCode`. The integration client's contract validator compares returned problem codes with the OpenAPI enum. |
| Long polling | `TestAgentLongPollWaitsForMatchingEventAndFinalDelivery` covers filtered arrival, transition to final, timeout and an invalid wait. |
| Redacted context and diagnosis | `TestAgentContextAndDiagnosis` checks scoped sections, evidence bounds, suggested operations, CLI JSON and wait timeout. `TestDiagnosisClassification` checks failure classes; a formal classification test is not evidence of a working circuit breaker. |
| Sparse display and read-only validation | `TestSparseFieldsetsOnlyReturnSelectedDisplayFields`; `TestDryRunValidatesWithoutWriting` checks create and patch on four resources, audit and key counts, stale tags, credential scope, address validation and no sink arrivals. `TestPreviewOnAnOlderServerNeverPosts` checks the Go client's compatibility guard. |
| MCP | `TestMCPServer` checks structured/text agreement, scopes, confirmed writes, preview behavior, resources and untrusted payload masking. |
| CLI and clients | `TestCLI`, `TestAgentContextAndDiagnosis`, `TestTypeScriptSDK`, the Go client calls in `TestDryRunValidatesWithoutWriting` and `sdk/typescript/test/readme.test.ts` (compiles the Markdown examples themselves). |
