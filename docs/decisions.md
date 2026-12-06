# Decisions

Each entry records one decision made during the autonomous run: the context, the
decision, and its consequence.

## Phase 0: comment lines that stay

**Context.** The comment sweep must delete at least 99 % of comment lines. Some lines
that the counter reports are not removable without a loss.

**Decision.** Keep four `@ts-expect-error` lines in `sdk/typescript/test/client.test.ts`
(they are negative type tests: the test asserts that the SDK rejects these calls at
compile time), two `//go:build` tags, and seven `#` lines inside the heredoc of
`scripts/init-env.sh` (they are content of the generated `.env` file, not script
comments).

**Consequence.** 15 of 1,812 counted lines remain (99.2 % deleted). The `.env` file that
users receive keeps its inline documentation.

## Phase 0: one modal primitive

**Context.** `Dialog` and `CommandPalette` each carried the same commented workaround:
capture the opener, call `showModal()`, and on unmount call `close()` and restore focus,
because React removes the open `<dialog>` from the document before the browser can
return focus.

**Decision.** Extract the lifecycle into one hook, `useModalDialog(onClose)`, that owns
open, close, unmount, cancel, and backdrop click. Both components use it.

**Consequence.** The focus-return rule lives in one place and needs no comment. The
end-to-end test "keyboard and accessibility tree" keeps proving the behavior.

## Phase 0: search strategy comment deleted, redesign deferred

**Context.** `ListEvents` forces `pgx.QueryExecModeExec` because a cached generic plan
cannot estimate the search pattern. The comment that explained this was a workaround
marker.

**Decision.** Delete the comment now; redesign the search strategy in Phase 2, as the
plan requires.

**Consequence.** Until Phase 2, the code keeps the exec mode without explanation in the
file; this file records the reason.

## Phase 0: TLA+ prose lives in the model README

**Context.** `Delivery.tla` carried a long mapping from model actions to the SQL, and
per-property explanations. `spec/tla/README.md` already documents the same mapping,
properties, and limits.

**Decision.** Delete the comments from the `.tla`, `.cfg` and `check.sh` files. The
README is the single place for the prose; property names state the rules.

**Consequence.** One source of truth. SANY parses the stripped model; `make tla` is the
gate.

## Phase 1: auth_required_for_new_origin only when credentials exist (superseded)

**Context.** The settled rule answers 422 when the origin of a destination URL changes
and the PATCH carries no `auth`. A destination without stored credentials has nothing
to protect.

**Decision.** The check fires only when `auth_type` is not `none`. A destination
without credentials can move origin freely. `keep_auth` on a PATCH that does not move
the origin is a no-op.

**Consequence.** The smallest rule that closes the leak. The error code appears only
when it carries information.

## Correction: an origin change requires an explicit auth choice even from `none`

**Context.** The first implementation made an exception for destinations without stored credentials. The settled contract has no such exception.

**Decision.** Apply the same 422 rule to every origin change. Require all inputs for the selected credential method in the editor, or send explicit `none`. Local CLI test runs always fetch the original request with audited reveal, even if the display representation has no masked headers.

**Consequence.** Clients cannot infer consent from an earlier absence of credentials or infer original request bytes from an unmarked display. The ownership-verification test now explicitly chooses `none` when it changes origins; it still checks that verification resets.

## Phase 1: test-case query strings and bodies stay stored in clear

**Context.** The settled design encrypts credential headers and endpoint-redacted
headers. It defines the body as display-redacted (the endpoint's body redaction, with
reveal showing the original). It says nothing about the query string.

**Decision.** Only headers are encrypted. The body and the query are stored as saved;
the body is display-redacted for every response without `reveal=true`. A test case
created from an event without `include_sensitive_headers` already stores the redacted
query.

**Consequence.** One encryption boundary (headers), one display boundary (body). A
manually saved query stays original in storage. The [Phase 3 display correction](#phase-3-apply-saved-request-display-policy-to-every-representation) supersedes the initial decision to return it unchanged.

## Phase 1: legacy test-case credentials are encrypted at startup, not in SQL

**Context.** "Migrate existing rows in a new migration." The secrets box lives in the
server process; a SQL migration cannot encrypt.

**Decision.** Migration 0004 adds the column. The server encrypts existing plaintext
credential headers at startup (`MigrateTestCaseSensitiveHeaders`), idempotently, right
after the SQL migrations. `TestTestCaseSensitiveHeaderBackfill` proves it.

**Consequence.** Existing test cases keep working; their credentials leave plaintext on
the first start of the new version.

## Phase 1: in-flight means an open attempt row with an unexpired lease

**Context.** The concurrency limit must count requests in flight. The delivery row
cannot carry this: a cancel or a late success closes the delivery while the HTTP
request is still running.

**Decision.** Each attempt row gets `lease_expires_at` (migration 0005). The claim
query counts attempt rows in state `running` or `lost` whose lease has not expired.
A slot frees when the attempt's worker records an outcome or the lease expires,
whichever comes first.

**Consequence.** Cancel and late success no longer free the slot early. Chaos invariant
I16 (3 violations on the old rule, 0 after), TLA+ `MCConcurrency.cfg`, and
`TestCancelDuringFlightDoesNotFreeTheConcurrencySlot` all gate this.

## Phase 1: the TLA+ model gets feature switches instead of one big configuration

**Context.** Adding concurrency tracking to the single configuration would multiply the
state space, and Phase 2 requires the CI job under 10 minutes anyway.

**Decision.** `RetentionEnabled` and `ConcurrencyLimit` are constants. Four
configurations run: core delivery, retention, concurrency, duplicates. Every property
is checked by at least one configuration.

**Consequence.** The complete `make tla` run went from one 9-minute configuration to
four runs that finish in about 4 minutes together.

## Phase 1: idempotency keys of old versions stop replaying after the upgrade

**Context.** Migration 0003 scopes idempotency keys to (workspace, actor). Rows written
before the upgrade have an empty actor.

**Decision.** Do not guess an actor for old rows. They stay until their age-based
cleanup and never match a request again, so a request after the upgrade executes once
and stores its response under the actor scope.

**Consequence.** At worst, one request that would have replayed executes again across
the upgrade boundary. Idempotency keys are short-lived by design (60 s in-progress
window), so this is safe.

## Phase 2: remember which representation each listener requested

**Context.** Several workers can request revealed events before any receives the first permission denial. On `e510f51`, only five of eight events reached the local service in the concurrent regression test.

**Decision.** Workers share one atomic permission flag, but handle each response using the flag they sent. Each refused worker retries without reveal. Only the first refusal prints a notice. Filtering raw query segments avoids rearranging duplicate keys or changing the encoding of retained values.

**Consequence.** One worker can stop future reveal attempts without dropping another worker's event or changing how it reads the body.

## Phase 2: confirm the end of an export in the stream

**Context.** A successful HTTP status cannot distinguish normal EOF from a later database failure. The parent exported all 150 test events without writing a completion record.

**Decision.** Keep data records unchanged. Append an end record with a count. On a read failure, append an error record and an incomplete end record while the connection allows it. Do not expose the database error to the client. Test a page-two error with unreadable headers in the fixture's own database, not a process-wide test hook.

**Consequence.** Consumers must recognize terminal records. The CLI rejects malformed, interrupted, miscounted or failed streams. Completion does not imply snapshot isolation.

## Phase 2: bind actions to commits and ship license text

**Context.** All 37 external action references used movable tags. Neither the archive recipe nor the image recipe included third-party notices.

**Decision.** Keep the existing action major versions but resolve each to a commit. Configure weekly Dependabot checks. Generate the notices from compiled Go dependencies for the five archive targets and the installed production web dependency graph, including Vite's bundled helper. Use `go-licenses` v2.0.1 to classify the Go dependency licenses and include the complete notice text in `THIRD_PARTY_NOTICES.md`. CI regenerates and compares the notices.

**Consequence.** Action updates require a reviewed change to the workflow. Dependency updates that change the notices must update the shipped text. The image path is `/usr/share/doc/wrongendpoint/`; the archives put the notices beside the binaries.

## Phase 2: decide whether to use the cursor window inside one search statement

**Context.** On a million-event fixture, the parent's p50 for a rare term was 7.797 ms, versus 4.515 ms with just its full-search query. A smaller probe alone still required two database round trips and missed the target.

**Decision.** Sample twice the number of rows needed for a page plus its lookahead, in cursor order and with the same filters. Materialize the matching rows up to the lookahead. Return them only if they fill the page **and** its lookahead; otherwise run the full search. PostgreSQL evaluates the choice once, in the same statement and snapshot. The fallback still plans for the actual pattern.

**Consequence.** A partial probe never decides `has_more` or hides older matches. Common terms can avoid the full search. Rare terms still pay for a small probe, but not another round trip. [Matched measurements and query plans](../bench/results/SEARCH.md) show which branch ran and the limits of the result.

## Phase 2: compare the version under the same lock as the edit

**Context.** On `14bd85a`, two writers waiting on the same endpoint both returned 200 and one erased the other's disjoint change. There was no validator for forms to send.

**Decision.** Lock the workspace-scoped resource row before checking `If-Match`, validating or writing fields. Hash the JSON representation, not just `updated_at`: health, secret counts and recent test runs also appear in representations. Accept unguarded PATCH for compatibility; it merges only submitted fields. Use the masked test-case GET as the edit baseline. Add single-resource reads for projects and mock rules so clients can obtain a validator.

**Consequence.** A stale write returns 412 `precondition_failed` with the current ETag. An accepted DELETE returns the tag it removed. Cache invalidation runs after commit. The web client keeps the form snapshot, sends its tag, and offers to keep the draft or reload on conflict. A list row without a response header requires an extra detail read and equality check; a changed row is not edited.

## Phase 2: test both search fixture sizes

**Context.** The one-statement plan met the million-event gates but missed the rare target in the smaller `make bench` workload. Smaller probes alone did not close the gap.

**Decision.** Bind only active filters, prepare the query, and limit the trigram index's pending list to 128 KiB. Remember a short unfiltered first page for 30 seconds in a 128-slot per-process table of hashes. Use this only to choose the full search, never to serve stored results. Check each fixture independently with five runs per binary.

**Consequence.** An expired hint or hash collision changes the plan cost, not the rows. Smaller pending lists can increase write work. Both fixtures passed on this machine; the measurements are not a latency guarantee.

## Phase 2: backfill endpoint-redacted headers under lock

**Context.** The original backfill checked built-in credential names only and replaced the ciphertext from a previously read request.

**Decision.** Scan test cases in 32-row locked batches. Match both the built-in names and the target endpoint's case-insensitive redaction list; seal the added headers with the existing ones.

**Consequence.** Multiple startup processes cannot overwrite a concurrent edit or drop the old encrypted headers. Restarting an already converted database makes no changes.

## Phase 3: run Scale on a checked workflow revision

**Context.** The old 90-minute job timeout cannot finish a two-hour load plus setup and drain. GitHub cannot dispatch an unpushed workflow revision.

**Decision.** Allow four hours per job, within the six-hour runner limit. Push the locally checked timeout change before dispatching the measured run on `main`. Record the workflow run separately from ordinary CI.

**Consequence.** This verification checkpoint is not a completed phase. A dispatch, or an uploaded artifact from a failed job, is not evidence that its checks passed.

## Phase 3: separate failover from routine chaos

**Context.** Testing replica promotion must not repurpose the development database or kill another project's container.

**Decision.** Create a randomly named Compose pair with loopback ports, verify ownership, kill only the captured primary ID, and promote the captured replica. Use one API process with two pgx hosts and `target_session_attrs=read-write`. Disconnect only the async test's WAL receiver before its final burst. Wait for both WAL streaming and SQL readiness: a standby can stream while it still rejects SQL connections during startup.

**Consequence.** The sync result checks identity and durability. The async result quantifies a known lag window. Neither run proves automatic leader election or protects a real deployment from split brain.

## Phase 3: check unnamed controls and moderate axe findings too

**Context.** Existing WCAG tests passed but the accessibility tree lacked some page headings, several table headers were empty, and some scrollable areas had no keyboard entry point.

**Decision.** Walk the synthetic authenticated fixture with agent-browser, a fresh browser configuration, two viewport sizes and two themes. Record snapshot digests and outcomes instead of cookies or captured payloads. Use real links for navigation and label table actions. Keep the existing Playwright live-region and keyboard tests.

**Consequence.** The separate walk covers 36 page states and 10 inspector tabs per layout, plus 33 desktop or 34 mobile dialog openings, including the nested stale-edit dialog. A missing opener, failed focus return, unnamed checked control or axe violation fails the walk. This is not a screen-reader evaluation.

**Browser difference.** WebKit did not focus a mouse-activated button before opening a dialog. The dialog then had no button to restore. Focus the enabled native button during pointer-click capture inside the app root; leave keyboard focus and scroll position alone. The mobile drawer also uses the native modal primitive; a closed, offscreen navigation must not remain in the tab order. A temporarily disabled Save button can also lose focus before a conflict opens. Keep the last focus target for the lifetime of each open dialog.

## Phase 3: restrict trusted browser responses and change the runtime base

**Context.** The passive scan flagged inline styles and absent isolation headers. Trivy identified four fixable advisories in two runtime packages.

**Decision.** Restrict trusted responses to same-origin resources, remove the inline style source and disable unused device capabilities. Keep custom mock responses separate. Use the scanned Debian 13 nonroot multi-architecture manifest.

**Consequence.** The browser suite still works. ZAP's remaining alerts are informational; the repeated image scan had no findings. Pinning a manifest makes future base updates explicit.

## Phase 3: validate size conversions at the storage boundary

**Context.** Password verification accepted digest lengths that the hash writer never emits. A configured database pool size could also exceed the signed 32-bit pool field.

**Decision.** Validate the stored Argon2 record before deriving its fixed-size key. Reject invalid pool sizes in both configuration and connection setup. Use the private temporary chaos log directly on failure and set HTTP timeouts on the local sink.

**Consequence.** Records produced by the password writer are unchanged; invalid records and settings fail closed. Failure diagnostics no longer create a predictable copy. The [security review](security-review.md) records accepted tool alerts separately.

## Phase 3: apply saved-request display policy to every representation

**Context.** Configuration export and create responses bypassed the normal display filter. A copied event can target a different resource, and the original endpoint can disappear.

**Decision.** Apply source and target rules to the saved request. Mask credential query values. If the policy cannot be read, mask the body and headers rather than returning them. Keep the underlying body and query when an editor resubmits their unchanged masked representation.

**Consequence.** Retention can make a saved request less informative in ordinary views. Authorized, audited reveal and execution still use originals. This is display protection, not payload encryption at rest.

## Phase 3: bound the work to count occupied slots

**Context.** The two-hour soak retained every acknowledgement but missed its four-minute drain. A 50,000-expired-attempt fixture showed that the capacity query did work proportional to old history. A second cost was counting every pending delivery twice a second just to test emptiness. Neither observation alone explains all seven failed checks.

**Decision.** Seek explicit future leases by expiry, and count null legacy leases only via still-running deliveries. Keep the same destination, statuses and lease boundary. Test for drain with existence checks; record exact queue sizes at the start and end. Keep the workload, limits, four-minute deadline and invariant checks unchanged.

**Consequence.** The fixture still holds three slots but needs 25 buffer visits instead of 834. `bench/claim-work.py` checks work rather than a machine-specific latency. This is not proof that the revised service can drain the two-hour workload.

## Phase 3: a delayed claim must still have time to send

**Context.** A 90-second recheck saw peak 40 at a 32-slot sink. Separately, a directed test held the event read until after lease expiry. The old worker still sent that request. The sink sample alone does not identify which workers caused the excess.

**Decision.** Start a monotonic dispatch budget before the claim transaction. Do not start HTTP if less than the configured request timeout remains in that budget. Bound the outbound context by the end of the budget. Leave an unsent claim for normal lease recovery rather than extending or freeing its slot early.

**Consequence.** A delayed worker can consume an attempt without sending it. The replacement can proceed after expiry. No clock comparison between PostgreSQL and the worker is required. The server does not promise to fence work already accepted by a remote application.

## Phase 4: read before requesting a mutation preview

**Context.** Older servers ignore `dry_run` and can create a resource. An HTTP 200 alone also cannot distinguish a patch preview from a saved edit.

**Decision.** Clients check the target operation's compact contract before requesting a dry run. The server applies normal validation, permissions, outbound URL policy and patch preconditions, but skips the write and idempotency record. Use a separate media type for validation reports and sparse pages. Project fields after the ordinary display redaction. A long poll subscribes before its first read and checks the database periodically in case it misses a notification.

**Consequence.** A preview is not a reservation. A later commit or DNS lookup can have a different result. Clients receive structured results without guessing from a resource's missing fields.

## Phase 4: scope discovery, evidence and confirmation

**Context.** A read-only token may need to discover what it can do even when it lacks `workspace:read`. A successful delivery has no failure to classify. A test against a mock still records history.

**Decision.** Allow any authenticated workspace viewer to read their own effective permissions. Limit event context by scope and size. Report `diagnosis_not_applicable` rather than inventing a failure. Bind MCP resources to the same REST credential. Require approval for each write or send, and return structured results with matching text for older clients. Check the end record before exposing a bounded configuration export.

**Consequence.** Confirmation is a client guard, not a replacement for authorization. The REST API remains the authority. The configuration tool stops at 512 KiB; larger exports still work through the streaming CLI.

## Phase 5: verify a second factor before issuing a session

**Context.** A password-only session must not count as a verified second factor. Recovery credentials and active OTP time steps must not work twice, even on different API processes.

**Decision.** Lock the account before changing factor state or issuing a session. Keep one short-lived hashed login challenge. Confirm enrollment only in the recent session that started it. Encrypt the seed with account context; hash ten random 128-bit recovery codes. Consume proofs and record failures in PostgreSQL. Mark only the proven session and revoke pre-enrollment sessions.

**Consequence.** Starting a new sign-in replaces the earlier challenge. A reused OTP can require waiting for the next step. Clock skew is limited to one step. Operators still need the secret key when restoring from backup.

## Phase 5: limit the authority to reset MFA

**Context.** A factor is account-wide, but a workspace role is not. Resetting another workspace's owner would weaken authentication outside the administrator's scope.

**Decision.** Require a verified administrator session, reject self-reset and protect instance administrators. Limit ordinary administrators to a lower-role account with no other workspaces. Retain instance-level authority over other eligible members. Change factor state, revoke sessions, and write audit in one transaction. Apply the workspace MFA policy to sessions only.

**Consequence.** An administrator may need the setup account's help with a multi-workspace member. A workspace policy does not invalidate automation tokens.

## Phase 5: bind OIDC responses to a browser, issuer and subject

**Context.** A signature alone does not show that an ID token belongs to this login. A verified email can change or be reassigned, and is not a stable provider identifier.

**Decision.** Trust one configured issuer. Use discovery, a five-minute one-time state record, an independent browser cookie, S256 PKCE and nonce verification. Accept only RS256 and ES256. Link verified email on first sign-in; persist the issuer and subject, not provider tokens. JIT starts without membership, requires explicit operator opt-in and cannot grant itself a workspace. Preserve local MFA for SSO logins.

**Consequence.** Operators must trust the issuer's email checks. Replacing a subject cannot silently rebind its old account. Expired or consumed state requires starting again. Hosted provider compatibility is not established by the local test issuer.

## Phase 5: treat a password reset as an account-wide change

**Context.** A member may own other workspaces. Workspace administrator rights cannot grant authority over that person's password.

**Decision.** Require the setup account's recent session, never a bearer token. Use a one-hour random link delivered out of band; place its secret in the fragment and store only its hash. Replace older links on issue. Change the password, consume the link, revoke old sessions and tokens, and record use in one transaction. Retain an instance-level issue/use ledger without reusable secrets. Do not disable MFA or create a password for an SSO-only account.

**Consequence.** Two concurrent redemptions cannot both succeed. Operators must verify identity, deliver the link securely and arrange new automation tokens. A workspace administrator cannot use this flow against another workspace's owner.

## Phase 5: event encryption is a write policy, not a display policy

**Context.** A cached workspace setting could store a new capture in clear text after the owner enabled encryption. Event lists must not load large bodies just to display the original summary.

**Decision.** Read the setting under a shared workspace row lock in the event insert transaction, including for mock captures. Seal the summary, details and binary body separately with a workspace-derived key. Index only the path of a sealed row. Open the relevant parts before normal authorization-dependent display masking; authorized exports still contain originals.

**Consequence.** The setting affects new inserts only. Capture pays for the transaction and lock even when sealing is off. A metadata-only list opens the summary but not the body. Losing the instance key loses sealed content. Paths, attempts and saved requests have separate exposure; this is not volume encryption.

## Phase 5: the circuit breaker gates new claims only

**Context.** Several workers can finish already-claimed attempts after the threshold opens a destination. A late success is real evidence for that delivery, but it is not a successful health probe.

**Decision.** Store the optional policy, failure streak, generation and probe lease in PostgreSQL. Apply the gate under the destination claim lock. Count current fenced completions in database order. Opening the circuit changes its generation. After cooldown and after older slots drain, claim one probe; only its matching outcome changes the gate. A lost probe holds its slot until the lease expires. A changed policy starts a new generation.

**Consequence.** Open circuits leave pending deliveries untouched. Normal rate, timeout and concurrency limits still apply. Disabling the breaker removes its state. The gate cannot cancel HTTP requests that a destination already accepted. Directed integration and a separate finite model check the single-probe rule; ordinary chaos tests regressions with the default policy off.

## Phase 5: reserve alert firings before network I/O

**Context.** More than one worker can see the same condition. Sending a notification while holding a database lock would tie health evaluation to the receiver's response time.

**Decision.** Evaluate bounded batches under a transaction-scoped advisory lock. Commit history and cooldown together before sending. Capture the destination URL, credentials and eligibility from the same row version; use the normal guarded HTTP client. Only workspace administrators manage and inspect rules. Keep no response body or credentials in firing history.

**Consequence.** Concurrent workers do not send the same reservation twice. A worker crash can leave an unknown outcome; do not resend that firing automatically. Alerts cannot recursively create more delivery failures. Keep the last 1,000 firings per workspace independently of rule deletion.

## Phase 5: verify the provider's input, not a reserialized request

**Context.** URL-bound HMACs depend on exact public URL bytes. Public-key schemes must not convert the endpoint into a signing service.

**Decision.** Use the configured public ingest origin with the wire request URI for Square and Twilio. Bind Twilio JSON to its body digest, and reject ambiguous repeated form names. Store a digest for historical URL checks. For Discord and SendGrid accept only the documented public-key formats and do not sign. Use Node crypto fixtures independent of the Go implementation, including form and JSON Twilio examples.

**Consequence.** An incorrectly configured public origin will fail verification. A rotated endpoint URL cannot silently stand in for a historical one. Timestamped schemes can expire; Square and Twilio need application-level duplicate handling. The samples do not certify a hosted provider account.

## Phase 5: enforce the current sender policy before acknowledging a capture

**Context.** A cached endpoint record can outlive a policy update. A sender can also begin a slow upload before a new restriction takes effect.

**Decision.** Administrators set canonical CIDRs. Use the existing trusted-proxy resolver, not an arbitrary forwarded header. Read the policy before accepting the public body and recheck it under a shared endpoint lock in the event insert transaction. Count the denial in the existing ingest counter without an IP label.

**Consequence.** The empty default permits any address. A denied request creates neither an event nor its deliveries. The extra policy reads cost database work, including when the allowlist is empty. The network operator still has to configure trusted proxies correctly.

## Deferred product work

**Context.** Event references use composite foreign keys. Attempts can retry and run concurrently. Identity provisioning has different requirements from interactive authentication.

**Decision.** Defer event partitioning until the references can include the partition key. Do not promise FIFO: retries would need an ordering and blocking policy. Defer WebAuthn and SCIM rather than presenting TOTP or OIDC as substitutes for them.

**Consequence.** Retention still deletes batches. Delivery can arrive out of order. There is no passkey authentication or directory provisioning.

## Phase 3: count concurrency at every test destination

**Context.** The original directed I16 check used one single-slot sink. It could not detect a fault isolated to another destination. The original transition model used attempts of one delivery.

**Decision.** Meter all arrivals at all three paths until completion or timeout. Keep the directed check as well. Reconcile the path totals with the total sink count. Add a small, separate TLA+ model for three deliveries competing at two destinations, without changing the claim code.

**Consequence.** The previous report fails the coverage check. The current local run checked limits 32, 4 and 1. Removing the superseded slot from the model's count violates `InFlightWithinLimit`. The two-hour run at `978eb46` uses the earlier directed I16 and must not be reported as the all-destination measurement.
