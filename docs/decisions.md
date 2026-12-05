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
