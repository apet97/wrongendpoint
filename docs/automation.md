# Gateway and workflows

Bring API and worker processes up on the same release before enabling these features. For a forward upgrade, follow the installation cutover procedure and leave unresolved transmissions held.

## Gateway admission

Routes forward each matching capture individually by default. The Gateway policy in the route editor enables deduplication, priority, key ordering, and grouped delivery. The Gateway page shows admission results, grouped delivery state, and unresolved holds. Ordered holds stay visible in the Holds tab after capture and admission history expire.

Deduplication uses a strict CEL string key and a rolling window that starts when the first event is admitted. It applies to each route revision and destination. Group and deduplication expressions evaluate the redacted request. Keys are limited to 256 bytes and stored as digests. An invalid expression result records an invalid-key disposition. Workspace and group capacity limits return HTTP 429 with a retry delay.

Each priority point lets a ready delivery move ahead by five seconds, up to 45 seconds. An ordered key can have only one active delivery per route and destination. A pending retry or ambiguity hold blocks successors. Success, cancellation, and exhausted retries release them. A dead or cancelled ordered delivery requires a newly reviewed replay to send again. An administrator can skip a grouped or ordered delivery in ambiguity hold. Cancelling an ordered claim keeps its partition blocked until settlement. Route-targeted replay requires an ordinary route, so use a reviewed direct destination for captures from an endpoint with active Gateway policy. Skipping records an audit entry and releases successors.

Batch mode sends bounded metadata with capture IDs and flushes at the size limit or at the end of the aligned time window. Count mode sends one count for each key and destination at window close. Its request includes the key digest, window, route revision, and aggregate ID. Both modes use the same delivery ID on a permitted retry. Enable receiver deduplication only when the verified receiver deduplicates by that ID. The destination's retry policy then controls explicit 429 and 503 retries. A lost response after a possible send enters ambiguity hold.

Grouped requests use a fixed representation and require a positively verified destination. To send transformed event bodies, use single-event delivery with a strict transform or a pinned mapping revision.

## Workflows and schedules

Use the Visual or JSON editor to publish the same workflow definition. Steps refer to earlier step IDs in `after`. Conditions use strict CEL. For manual runs, `body` contains the pinned JSON input. The `params` map exposes completed dependency states such as `succeeded` and `skipped`. A join waits for all dependencies. HTTP and delay steps can repeat a bounded number of times. A subflow names an exact revision and shares the root run's execution allowance.

Manual run requests require an idempotency key. Reusing the key with the original input recovers the original run. Run history records revisions, child runs, step iterations, approvals, and delivery identities. Manual input expires after 24 hours. A condition that still needs expired input ends with `evidence_unavailable`.

Capture triggers use committed source eligibility. Signed external ingress must match a current verification-only key. Unsigned captures require explicit enablement. For intentional internal effects, enable internal captures on the trigger and set `trigger_workflow` on an endpoint send or saved endpoint test run. The caller also needs `workflows:trigger-internal`. Saved endpoint tests enabling this option require an idempotency key. Captured event bytes never enter a workflow's durable inputs. A capture-triggered run retains its event identity and admission receipt after payload deletion.

HTTP steps post a run ID, step ID, and iteration to a positively verified destination revision. Workflow destinations use credential-free URLs and no destination authentication. Receiver payloads cannot become workflow input. A workflow with an approval step can continue after an administrator independent of the run authority and internal initiator approves it. Approval steps are unconditional. Dispatch rechecks authority and required approvals, including approvals in completed prerequisite subflows. A reviewer can revoke a child approval while its workflow lineage remains active. Cancelling a run blocks future sends and preserves the outcome or ambiguity of an in-flight attempt.

Schedules pin a workflow revision and start at a chosen time on a fixed interval. Choose whether a worker skips missed occurrences more than 30 seconds late or starts the most recent one. Pausing a schedule stops new occurrences and cancels unfinished scheduled runs when workers next check their authority.
