# TLA+ model of the delivery state machine

`Delivery.tla` models the life of one delivery: claim, send, fenced completion, worker
crash, lease expiry, reaping, cancellation, operator retry, and deletion of the event by
retention or by a user. It follows the SQL in `internal/store/deliveries.go`,
`internal/store/lifecycle.go` and `internal/store/events.go`.

## Run it

```sh
make tla
```

The script needs Java 11 or later. It downloads `tla2tools.jar` on the first run.

## What TLC checks

The model has two feature switches, set per configuration: `RetentionEnabled` and
`ConcurrencyLimit` (0 means unlimited). Six configurations run; each property is
checked by at least one:

| Configuration | Model | What it checks |
|---|---|---|
| `MCDelivery.cfg` | 3 tasks, 2 in one worker, 3 attempts, 1 operator retry | Fence, budget, late success, liveness |
| `MCRetention.cfg` | 2 tasks, deletion enabled | `NoOpenDeliveryDeleted`, finality, liveness |
| `MCConcurrency.cfg` | 3 tasks, `ConcurrencyLimit = 1` | `InFlightWithinLimit`, `TasksInFlightWithinLimit`, `SlotHeldUntilOutcomeOrExpiry` |
| `MCDestinationSlots.cfg` | 3 deliveries, 3 tasks, all 8 assignments to destinations with limits 1 and 2 | Reserved slots and physical in-flight requests stay within each destination's limit |
| `MCCircuitGate.cfg` | 3 workers; closed, open and half-open gates | At most one half-open probe holds a slot. Older ordinary claims drain before a probe. |
| `MCDuplicates.cfg` | 3 tasks, 2 attempts | Must fail: at-least-once allows duplicates |

TLC explores the complete state graph of each configuration. `CircuitGate.tla` models only eligibility for a new claim, not a new delivery status. A failed ordinary attempt may open the gate. Cooldown permits one probe, and a lost probe can release the gate after lease expiry. An older ordinary completion cannot close an open circuit. The abstract model does not model seconds, SQL locks or a real network. The delivery model's eventual-final property assumes the operator and external gates eventually allow claims.

| Property | Kind | Meaning |
|---|---|---|
| `FenceUnique` | invariant | At most one task can pass the completion fence. |
| `SuccessIsReal` | invariant | A delivery is `succeeded` only if the destination answered 2xx. |
| `OwnerIffRunning` | invariant | The lease owner is set exactly while the delivery runs. |
| `PendingHasBudget`, `WithinBudget` | invariant | A claim never exceeds the attempt budget. |
| `EveryRequestIsAnAttempt` | invariant | Each request to the destination belongs to a claimed attempt. |
| `StaleOnlySucceeds` | action property | A task without the lease can change the delivery only by reporting a real success. |
| `OpenSuccessIsRecorded` | action property | A 2xx answer that reaches the database while the delivery is open always finishes it. |
| `SucceededIsFinal` | action property | No action except a deletion can change `succeeded`. |
| `NoOpenDeliveryDeleted` | action property | A deletion of the event never removes a `pending` or `running` delivery, also when an operator retry runs at the same time. |
| `AttemptMonotonic` | action property | The attempt counter never decreases. |
| `InFlightWithinLimit`, `TasksInFlightWithinLimit` | invariant | With a concurrency limit, the number of attempts in flight (attempt rows that are open with an unexpired lease; tasks that hold such a row) never exceeds the limit. A cancel or a late success does not free the slot. |
| `SlotHeldUntilOutcomeOrExpiry` | action property | A fresh open attempt row is closed only by its own worker recording an outcome. |
| `EventuallyFinal` | liveness | With fair workers, the delivery reaches a final state and stays there. |

The script also runs `MCDuplicates.cfg`. That run **must fail**: TLC must find a trace in
which the destination accepts the same delivery twice. This is the documented
at-least-once behavior. Destinations must deduplicate on the `X-Wrongendpoint-Delivery-Id` header.

## Last result

Measured on 2026-12-05 with TLC 2 (tla2tools v1.8.0), Java 21:

- `MCDelivery.cfg`: 6,966,367 states generated, 1,165,786 distinct states, depth 31. No error.
- `MCRetention.cfg`: 1,147,567 states generated, 226,158 distinct states, depth 33. No error.
- `MCConcurrency.cfg`: 11,190,199 states generated, 2,940,592 distinct states, depth 32. No error.
- `MCDestinationSlots.cfg`: 25,064 states generated, 5,336 distinct states, depth 10. No error. Dropping `lost` rows from `Holds` violated `InFlightWithinLimit` in six states: claim, send, supersede, claim again, send.
- `MCCircuitGate.cfg`: 74 generated, 25 distinct. No error. Removing the no-active-probe guard violates `ProbeSafety`.
- `MCDuplicates.cfg`: `AtMostOnce` is violated in 7 states (claim, lease expiry, reap, second
  claim, both tasks get 2xx), as expected.
- Mutation check: with `attempt = tattempt[t]` removed from `Fence`, TLC reports that
  `FenceUnique` is violated. The model can detect a broken fence.
- Mutation check: with the re-check removed from `RetentionDelete` (the deletion code of
  commit 3dd81b5), TLC reports that `NoOpenDeliveryDeleted` is violated in 6 states: cancel,
  retention reads its snapshot, operator retry, retention locks the event, retention deletes.
- Mutation check: with `Cancel` changed to close the open attempt rows (the concurrency
  rule before this change), TLC reports that `SlotHeldUntilOutcomeOrExpiry` is violated.

## Deletion of an event

Retention and the delete operation remove events, and the cascade removes their
deliveries. They must not remove an open delivery. The model has three steps for this,
because a PostgreSQL statement sees only the data that was committed when it started:

1. `RetentionSnapshot`: the statement sees no open delivery.
2. `RetentionLock`: it locks the event `FOR UPDATE`. The lock does not re-read the delivery.
3. `RetentionDelete`: a later statement deletes the event only if it still has no open
   delivery.

`RetryDelivery` locks the event `FOR KEY SHARE` before it re-opens the delivery. In the
model, `ManualRetry` is therefore disabled while the event is locked. Without this lock the
model still holds, because it treats step 3 as one atomic step. In PostgreSQL the lock is
what makes step 3 atomic with respect to a retry: without it, a retry that commits while
the delete statement runs is not visible to that statement, and the cascade deletes the
re-opened delivery. `TestRetentionDoesNotDeleteARetriedDelivery` checks this on the real SQL.

## Limits of the model

- The full transition model covers one delivery. `DestinationSlots.tla` separately checks competing deliveries at two destinations. It abstracts outcomes and expiry into slot release; it does not model delivery status or backoff. Neither model covers rate limits, pause, or backoff timing. These only delay `Claim`; they
  change no other transition, so they cannot break a safety property. They can delay
  liveness: a destination that stays paused keeps its deliveries pending.
- Each action is one atomic step. The model splits a SQL statement into smaller steps only
  for the deletion of an event (see above). Other races between a statement snapshot and a
  concurrent commit are not modelled; the fenced updates do not depend on a snapshot,
  because PostgreSQL re-checks the `WHERE` clause of an `UPDATE` on the newest row version.
- The capacity query counts the same slots by two disjoint index ranges: attempts with an explicit future lease, and legacy attempts with a null lease whose running delivery still has a future lease. The deliveries constraint makes a non-null delivery lease equivalent to a running delivery. Index selection does not add or remove a `Holds` transition.
- In the capacity configuration, `Send` requires a fresh row. A fair worker skips an expired unsent attempt (`SkipExpiredSend`) and releases its local task, not the database slot. Without the skip, TLC found a liveness counterexample with a stalled claimed task.
- Time is abstract. A lease can expire at any moment, including while a healthy worker is
  still sending. This is stricter than reality.
- The model is not generated from the code. The integration tests
  (`internal/integration/delivery_test.go`) check the same properties against the real
  SQL, including a test that kills a worker process with `SIGKILL`.
