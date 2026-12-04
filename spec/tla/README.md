# TLA+ model of the delivery state machine

`Delivery.tla` models the life of one delivery: claim, send, fenced completion, worker
crash, lease expiry, reaping, cancellation and operator retry. It follows the SQL in
`internal/store/deliveries.go`.

## Run it

```sh
make tla
```

The script needs Java 11 or later. It downloads `tla2tools.jar` on the first run.

## What TLC checks

Model: three tasks, two of them in the same worker process, three attempts, one operator
retry. TLC explores the complete state graph.

| Property | Kind | Meaning |
|---|---|---|
| `FenceUnique` | invariant | At most one task can pass the completion fence. |
| `SuccessIsReal` | invariant | A delivery is `succeeded` only if the destination answered 2xx. |
| `OwnerIffRunning` | invariant | The lease owner is set exactly while the delivery runs. |
| `PendingHasBudget`, `WithinBudget` | invariant | A claim never exceeds the attempt budget. |
| `EveryRequestIsAnAttempt` | invariant | Each request to the destination belongs to a claimed attempt. |
| `StaleOnlySucceeds` | action property | A task without the lease can change the delivery only by reporting a real success. |
| `OpenSuccessIsRecorded` | action property | A 2xx answer that reaches the database while the delivery is open always finishes it. |
| `SucceededIsFinal` | action property | No action can change `succeeded`. |
| `AttemptMonotonic` | action property | The attempt counter never decreases. |
| `EventuallyFinal` | liveness | With fair workers, the delivery reaches a final state and stays there. |

The script also runs `MCDuplicates.cfg`. That run **must fail**: TLC must find a trace in
which the destination accepts the same delivery twice. This is the documented
at-least-once behavior. Destinations must deduplicate on the `X-Wrongendpoint-Delivery-Id` header.

## Last result

Measured on 2026-12-04 with TLC 2 (tla2tools v1.8.0), Java 21:

- `MCDelivery.cfg`: 6,966,367 states generated, 1,165,786 distinct states, depth 31. No error.
- `MCDuplicates.cfg`: `AtMostOnce` is violated in 7 states (claim, lease expiry, reap, second
  claim, both tasks get 2xx), as expected.
- Mutation check: with `attempt = tattempt[t]` removed from `Fence`, TLC reports that
  `FenceUnique` is violated. The model can detect a broken fence.

## Limits of the model

- It covers one delivery. It does not model destination concurrency limits, rate limits,
  pause, or backoff timing.
- Time is abstract. A lease can expire at any moment, including while a healthy worker is
  still sending. This is stricter than reality.
- The model is not generated from the code. The integration tests
  (`internal/integration/delivery_test.go`) check the same properties against the real
  SQL, including a test that kills a worker process with `SIGKILL`.
