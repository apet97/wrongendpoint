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
