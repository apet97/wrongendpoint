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
end-to-end test "keyboard and screen readers" keeps proving the behavior.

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

## Phase 1: auth_required_for_new_origin only when credentials exist

**Context.** The settled rule answers 422 when the origin of a destination URL changes
and the PATCH carries no `auth`. A destination without stored credentials has nothing
to protect.

**Decision.** The check fires only when `auth_type` is not `none`. A destination
without credentials can move origin freely. `keep_auth` on a PATCH that does not move
the origin is a no-op.

**Consequence.** The smallest rule that closes the leak. The error code appears only
when it carries information.

## Phase 1: test-case query strings and bodies stay stored in clear

**Context.** The settled design encrypts credential headers and endpoint-redacted
headers. It defines the body as display-redacted (the endpoint's body redaction, with
reveal showing the original). It says nothing about the query string.

**Decision.** Only headers are encrypted. The body and the query are stored as saved;
the body is display-redacted for every response without `reveal=true`. A test case
created from an event without `include_sensitive_headers` already stores the redacted
query.

**Consequence.** One encryption boundary (headers), one display boundary (body). A
manually saved query is what the author typed and stays readable.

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

**Decision.** Keep the existing action major versions but resolve each to a commit. Configure weekly Dependabot checks. Generate the notices from compiled Go dependencies for the five archive targets and the installed production web dependency graph, including Vite's bundled helper. CI regenerates and compares the notices.

**Consequence.** Action updates require a reviewed change to the workflow. Dependency updates that change the notices must update the shipped text. The image path is `/usr/share/doc/wrongendpoint/`; the archives put the notices beside the binaries.

## Phase 2: decide whether to use the cursor window inside one search statement

**Context.** On a million-event fixture, the parent's p50 for a rare term was 7.797 ms, versus 4.515 ms with just its full-search query. A smaller probe alone still required two database round trips and missed the target.

**Decision.** Sample twice the number of rows needed for a page plus its lookahead, in cursor order and with the same filters. Materialize the matching rows up to the lookahead. Return them only if they fill the page **and** its lookahead; otherwise run the full search. PostgreSQL evaluates the choice once, in the same statement and snapshot. The fallback still plans for the actual pattern.

**Consequence.** A partial probe never decides `has_more` or hides older matches. Common terms can avoid the full search. Rare terms still pay for a small probe, but not another round trip. [Matched measurements and query plans](../bench/results/SEARCH.md) show which branch ran and the limits of the result.

## Phase 2: compare the version under the same lock as the edit

**Context.** On `14bd85a`, two writers waiting on the same endpoint both returned 200 and one erased the other's disjoint change. There was no validator for forms to send.

**Decision.** Lock the workspace-scoped resource row before checking `If-Match`, validating or writing fields. Hash the JSON representation, not just `updated_at`: health, secret counts and recent test runs also appear in representations. Accept unguarded PATCH for compatibility; it merges only submitted fields. Use the masked test-case GET as the edit baseline. Add single-resource reads for projects and mock rules so clients can obtain a validator.

**Consequence.** A stale write returns 412 `precondition_failed` with the current ETag. An accepted DELETE returns the tag it removed. Cache invalidation runs after commit. The web client keeps the form snapshot, sends its tag, and offers to keep the draft or reload on conflict. A list row without a response header requires an extra detail read and equality check; a changed row is not edited.
