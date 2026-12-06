# Correctness under failure

This document states what WrongEndpoint guarantees when things fail, and the evidence for
each guarantee. Three independent techniques are used. Each covers what the others cannot.

| Technique | What it shows | Limit |
|---|---|---|
| Model checking (TLA+, `make tla`) | The design of the delivery state machine is correct for **every** interleaving of the modelled actions | Bounded models, not the code; separate models check destination slots and circuit probes |
| Fault injection on real processes (`make chaos`) | The implementation keeps its invariants when processes and PostgreSQL are killed under load | Random; the short and two-hour runs gave different results |
| Deterministic integration tests (`make test-race`) | Each failure case, one at a time, on the real SQL | Only the cases that were written |

A test cannot prove that software is correct. The claim here is narrower: the design is
checked exhaustively inside the bounds of the model. Short runs reported no invariant violations. Both [two-hour runs](../bench/results/SOAK.md) failed their drain and recovery checks. The repeat retained every acknowledged event and stayed within all three destination limits, but left 239,416 deliveries open at the deadline. Five deliberately broken
implementations were run against the failure test; each was detected (see "Does the test
detect a broken implementation?"). Not every invariant has such a mutation.

## The guarantees

| # | Guarantee |
|---|---|
| G1 | **Durable acknowledgement.** If a sender gets a 2xx answer, the event is stored. A crash of the server or of PostgreSQL after the answer does not lose it |
| G2 | **Atomic routing.** An event and its deliveries are stored together or not at all |
| G3 | **At-least-once delivery.** Every delivery reaches the destination until the destination accepts it, the retry budget is used, or a user cancels it |
| G4 | **Truthful success.** A delivery is `succeeded` only if the destination answered 2xx |
| G5 | **No early loss.** A delivery is dead-lettered only after its complete budget |
| G6 | **Exclusive ownership.** Only the holder of the lease can requeue or dead-letter a delivery. A worker that lost its lease can only report a real success while the delivery is open. It cannot requeue, dead-letter or re-open it |
| G7 | **Recovery target.** The system should resume delivery without a manual step. Two-hour recovery within the four-minute deadline was not demonstrated |

What is **not** guaranteed: exactly-once delivery and ordering. If the answer of a
destination is lost, the delivery is sent again. Destinations must deduplicate on
`X-Wrongendpoint-Delivery-Id`.

## 1. Model checking

`spec/tla/Delivery.tla` models claim, send, fenced completion, crash, lease expiry, reaping,
cancellation, operator retry and deletion of the event. Tasks of the same worker process
share one lease owner, so the fence is also checked between two goroutines of one process.

TLC checks five positive configurations separately: 1,165,786 distinct core states, 226,158 retention states, 2,940,592 concurrency states, 5,336 competing-destination states and 25 circuit-gate states. These are separate state spaces; do not add them as if they were unique states of one model. The sixth configuration must produce an at-least-once duplicate. See [model results](../spec/tla/README.md).

| Property | Guarantee |
|---|---|
| `FenceUnique`: at most one task can pass the fence | G6 |
| `StaleOnlySucceeds`: a task without the lease can change the delivery only by reporting a real success | G6 |
| `SuccessIsReal`: `succeeded` implies a 2xx answer | G4 |
| `OpenSuccessIsRecorded`: a 2xx answer that reaches the database while the delivery is open always finishes it | G3, G4 |
| `PendingHasBudget`, `WithinBudget`: the attempt budget is never exceeded | G5 |
| `SucceededIsFinal`: nothing except a deletion changes `succeeded` | G4 |
| `NoOpenDeliveryDeleted`: retention and event deletion never remove an open delivery | G3 |
| `EventuallyFinal` (liveness): with fair workers the delivery reaches a final state | G3, G7 |

Two checks show that the model is not vacuous:

- With the attempt number removed from the fence, TLC reports a violation of `FenceUnique`.
- The formula "the destination accepts a delivery at most once" **must** fail. TLC finds
  the trace: claim, lease expiry, reap, second claim, both attempts get 2xx. This is the
  at-least-once behavior, shown and not hidden.

## 2. Fault injection

`bench/cmd/chaos` starts the real server binary as four processes (one API process, three
worker processes) on a real PostgreSQL server. It sends events at a fixed rate and
injects faults at random moments. The fault schedule comes from a seed that the report
prints.

### Faults

| Fault | What it simulates |
|---|---|
| `SIGKILL` of a worker process | A crash or an out-of-memory kill during deliveries |
| `SIGSTOP` of a worker for 4 s, then `SIGCONT` (the lease is 2 s) | A long pause or a network partition. The worker continues with leases that it no longer holds |
| `SIGKILL` of the API process | A crash during ingest, also between the commit and the answer |
| `SIGKILL` of PostgreSQL | A database crash. Recovery from the write-ahead log |
| Destination answers 500 | A failing destination |
| Destination answers 200 after the timeout | The destination did its work, the sender cannot know |
| Destination processes the request, then closes the connection | The same, with a connection error |
| Destination closes the connection before it processes the request | A destination that is down |
| Destination answers 200 slowly, inside the timeout | A healthy slow destination, to make overlaps visible |

Every run injects each process fault at least once. A supervisor restarts killed processes,
as a container restart policy does.

Two scenarios are directed and not random, because random faults rarely hit these races:

- Stale failure (I14): a worker is frozen with attempt 1 in flight, a second worker takes
  the delivery over after the lease expired, and the first worker is resumed exactly while
  attempt 2 is in flight. It then reports the failure of attempt 1.
- Late success (I15): the destination accepts attempt 1, but its worker is frozen before it
  reads the answer. An operator cancels and retries the delivery, a second worker sends
  attempt 2, and the first worker resumes while attempt 2 is in flight and reports the
  success. Attempt 2 then fails. This scenario uses a destination with a 30 s timeout. A
  takeover through lease expiry cannot set it up: the request timer of the frozen worker
  always expires before its lease, and on resume the timeout usually wins over the
  buffered answer.
- Cancel in flight (I16): a destination with `max_concurrency` 1 answers slowly. An
  operator cancels and retries the delivery while its request is in flight. The cancel
  must not free the concurrency slot: the destination must never see two requests in
  flight inside the timeout.

### Invariants

When the load ends, the faults stop and the queue drains. The tool then compares three
independent records: what the senders saw, what the database holds, and what the
destination received.

| | Invariant | Guarantee |
|---|---|---|
| I1 | Every acknowledged request is stored exactly once, under the event identifier in the acknowledgement | G1 |
| I2 | Every stored event belongs to exactly one sent request | G1 |
| I3 | Every stored event has exactly one delivery | G2 |
| I4 | Every delivery reaches `succeeded` or `dead`. None is stuck | G3, G7 |
| I5 | Every `succeeded` delivery was accepted by the destination, by the destination's own record | G4 |
| I6 | Every `dead` delivery used its complete budget | G5 |
| I7 | Every request at the destination belongs to an attempt that the database recorded. (The check runs after the test. It cannot show that the row was written before the request was sent; the claim transaction commits before the request starts, by the code.) | G6 |
| I8 | No attempt is sent twice | G6 |
| I9 | The attempt history is complete and closed: no gap, no attempt left `running` | G7 |
| I10 | A delivery is never received more often than it has attempts | G3 |
| I11 | After the faults, 25 new events are accepted and delivered without a manual step | G7 |
| I12 | No delivery has more attempts than its budget | G5, G6 |
| I13 | A new attempt never reaches the destination while the previous one is still in flight inside its timeout | G6 |
| I14 | In the stale-failure scenario, the stale report changes nothing: the destination sees attempts 1 and 2 only | G6 |
| I15 | In the late-success scenario, the delivery is `succeeded` after 2 attempts and the destination sees no attempt 3 | G3, G6 |
| I16 | Every sink arrival is counted per destination until completion or its timeout. Observed concurrency stays within each configured limit, including across cancel and retry. | G6 |

### Result

The [current short-run report](../bench/results/CHAOS.md) and the [long-run reports](../bench/results/SOAK.md) are separate. The following five-minute results are historical, from the independent review:

- 5 minutes at 120 events per second: 35,982 requests.
- 108 faults: 45 worker kills, 37 worker freezes, 18 API kills, 8 PostgreSQL kills.
- 33,013 requests were acknowledged. All 33,013 are stored. **No acknowledged event was lost.**
- 33,015 deliveries: 32,964 succeeded, 51 dead after 6 attempts each. None stuck.
- The queue drained 17.8 s after the faults stopped.
- 3 stale-failure rounds and 3 late-success rounds.
- **All 15 invariants of that time hold. 0 violations.** I16 was added later; the 90 s
  run of 2026-12-05 checks all 16.

A second, longer run was made on a GitHub-hosted Linux runner on 2026-12-04, before the
review ([bench/results/SOAK.md](../bench/results/SOAK.md)). It checked the 14 invariants
of that time; I15 did not exist yet:

- 20 minutes: 143,998 requests.
- 427 faults: 172 worker kills, 144 worker freezes, 80 API kills, 31 PostgreSQL kills.
- 134,125 requests were acknowledged. All are stored.
- 134,127 deliveries: 133,921 succeeded, 206 dead after 6 attempts each. None stuck.
- **All 14 invariants hold. 0 violations.**

The shorter form of the test (90 s) runs in CI on every push.

Costs that the 5-minute run makes visible:

- 2,969 requests got no acknowledgement (connection error or `503` during an outage). The
  sender must retry them. 2 of them were stored: the process died between the commit and
  the answer.
- 6,352 deliveries were accepted by the destination more than once, at most 6 times. This
  is the at-least-once behavior: the destination did its work and the sender could not
  learn it.
- 50 of the 51 dead deliveries had been accepted by the destination, but each time the
  answer was lost. The sender cannot know this. An operator sees them as dead letters.

### Does the test detect a broken implementation?

A test that always passes proves nothing. Six defects were introduced one at a time, and
the same tool was run against each. M1 to M4 were run before the review, M5 during it,
M6 when the concurrency rule changed:

| Mutation | Detected by |
|---|---|
| M1. The reaper never runs | I4 (31 deliveries stuck in `running`), I9 |
| M2. Completion is not fenced on owner and attempt number | I14 in 3 of 3 rounds (the destination received a third attempt). Also `TestStaleWorkerCannotOverwriteDelivery` and `TestLateSuccessFromStaleWorkerIsFinal` |
| M3. The acknowledgement is sent before the commit | I1 (371 acknowledged events were not stored) |
| M4. A claim ignores the lease of a running delivery | I12, I13 (1,713 overlapping attempts), I9 |
| M5. A late success is ignored (the strict fence of the first version) | I15 in 3 of 3 rounds (the destination received a third attempt). **None of I1 to I14 detected it**: the delivery is retried and accepted again, which at-least-once allows |
| M6. A cancel frees the concurrency slot while the request is in flight (the claim counted `running` deliveries, the rule before this change) | I16 in 3 of 3 rounds (two requests in flight at a destination with `max_concurrency` 1). Also `TestCancelDuringFlightDoesNotFreeTheConcurrencySlot`, and the TLA+ property `SlotHeldUntilOutcomeOrExpiry` on the mutated model |

M2 was **not** detected by the random faults alone in a 60 s run. The race needs a stale
report to arrive during the short flight of a newer attempt. This is why the directed
scenario I14 exists, and why the fence is also covered by the model and by two
deterministic tests.

### Reproduce

Supply a fresh database URL and name, owner marker, labelled container ID, API and
receiver ports, and private output directory for each run. Build the server and run
one of the following commands with that allocation. [Fixture setup](../CONTRIBUTING.md#supplying-a-fixture)

```sh
make chaos
# With a separate fresh allocation, choose the duration or replay a fault schedule.
go run ./bench/cmd/chaos -duration 5m -seed 1796484785574182000
```

The PostgreSQL fault targets the full container ID in `WE_FIXTURE_CONTAINER_ID`.
Supply a dedicated cluster with unused maintenance databases for that fault.
Use `-pg-container=` to exercise application process faults alone.
The caller owns teardown. A seed repeats the fault schedule. Process timing can vary.

## 3. Deterministic tests

Each test uses a real PostgreSQL server. All are in `internal/integration`.

| Failure | Test |
|---|---|
| A worker process is killed with `SIGKILL` during a delivery | `TestWorkerProcessKilledMidDelivery` |
| A worker crashes after the destination processed the request | `TestWorkerCrashAfterDestinationProcessedRequest` |
| A stale worker reports a failure | `TestStaleWorkerCannotOverwriteDelivery` |
| A stale worker reports a success while a newer attempt runs, after a dead letter, after a cancel | `TestLateSuccessFromStaleWorkerIsFinal` |
| Several engines claim at the same time | `TestConcurrentEnginesDoNotDuplicate` |
| The server restarts with pending deliveries | `TestPendingDeliveriesSurviveRestart` |
| Shutdown with deliveries in flight | `TestGracefulShutdownFinishesInFlight` |
| A destination fails, then recovers | `TestRetryBackoffThenSuccess` |
| A destination never recovers | `TestDeadLetterManualRetryAndCancel`, `TestPoisonDeliveryDeadLetters` |
| A destination is blocked by policy after it was saved (DNS rebinding) | `TestOutboundPolicyEnforcedAtDeliveryTime` |
| Retention runs while deliveries are pending | `TestRetentionCleanup` |
| Retention runs while an operator retries a dead delivery | `TestRetentionDoesNotDeleteARetriedDelivery` |
| A worker completes while a user cancels | `TestCompleteAttemptAndCancelDoNotDeadlock` |
| A client repeats a request after a lost answer | `TestIdempotencyKeys` |
| A forwarding loop | `TestForwardingLoopProtection` |

## A defect that this work found

The first version of the completion rule accepted a late success only if no newer attempt
had started. The analysis for this document showed the consequence: a delivery could end
`dead` although the destination had accepted it and the database held the proof. The rule
now is: a 2xx answer that reaches the database while the delivery is `pending` or
`running` always finishes the delivery. The model has the properties
`StaleOnlySucceeds` and `OpenSuccessIsRecorded` for this, and
`TestLateSuccessFromStaleWorkerIsFinal` was confirmed to fail on the old code.

The same work found that an attempt row could stay `running` for ever if its worker died
after the delivery had finished through another path. Such rows are now closed (I9).

## Streaming replica and promotion

Build once with `make build`. Supply a separately allocated, already streaming
primary and standby pair for **each** mode. Both servers must have the allocated
database name and owner marker, matching credentials, distinct published loopback
ports, and distinct full container IDs bearing the owner label. Supply the primary
through `WE_TEST_DATABASE_URL` and `WE_FIXTURE_CONTAINER_ID`, and the standby through
`WE_FIXTURE_REPLICA_URL` and `WE_FIXTURE_REPLICA_CONTAINER_ID`. Supply the allocated
API port and marked output directory as for ordinary chaos. [Fixture setup](../CONTRIBUTING.md#supplying-a-fixture)

Run `go run ./bench/cmd/chaos -failover sync` with the first allocation and
`go run ./bench/cmd/chaos -failover async` with the second. After promotion the
original primary is stopped and the former standby is running as the writable
primary. The caller is responsible for teardown of each pair, including after
partial failure.

The API process starts once. Its pgx connection string lists both hosts and ports with `target_session_attrs=read-write`. The harness checks each acknowledgement against its stored UUID and sequence number. After a forced primary kill it calls `pg_promote()` on the standby and verifies another write, without restarting the API. `synchronous_standby_names='FIRST 1 (we_replica)'` requires one synchronous standby after it begins streaming. Set it only once the standby is ready: a synchronous commit can wait indefinitely without a suitable standby.

| Mode | Acknowledged before kill | Survived | Lost | Kill to new acknowledged write |
|---|---:|---:|---:|---:|
| [Synchronous](../bench/results/failover-sync.json) | 48 | 48 | 0 | 1.066 s |
| [Asynchronous](../bench/results/failover-async.json) | 48 | 16 | 32 | 0.923 s |
| [Final synchronous repeat](../bench/results/failover-final-sync.json) | 48 | 48 | 0 | 1.099 s |
| [Final asynchronous repeat](../bench/results/failover-final-async.json) | 48 | 16 | 32 | 0.824 s |

The async test deliberately disconnected the WAL receiver after 16 replayed commits, then acknowledged 32 writes on the primary. Loss here is evidence of the durability boundary, not a prediction of typical loss. These runs test one host with two PostgreSQL processes. They do not test automated leader election, split brain or production recovery times.

## Limits of this evidence

- The fault tests ran on one machine. Network faults between hosts (packet loss, slow
  links, asymmetric partitions) were simulated only by freezing processes.
- PostgreSQL was killed, not corrupted. Disk-full, corrupted storage and clock jumps were
  not tested. The design relies on PostgreSQL for durability (`fsync` and
  `synchronous_commit` are on).
- The replication test covers a directed primary loss and manual promotion. An asynchronous replica can lose acknowledged events.
- Both [two-hour fault runs](../bench/results/SOAK.md) retained every acknowledged event but failed recovery. The repeat measured 239,416 open deliveries at the four-minute deadline. Do not infer sustained recovery at that load from a passing 90-second run.
- The lifecycle model covers one delivery. The capacity model checks three deliveries across two destinations. Neither covers rate limits, pause or ordering.
- The current I16 checks every arrival at all three sink paths, with limits 32, 4 and 1. `bench/check-chaos-coverage.py` reconciles the per-path totals with all requests received. The separate directed one-slot check remains. Earlier reports checked only the one-slot destination. These measurements do not bound processing that continues on a remote system past the request timeout.
- Pause, rate limits, cancellation by archiving, and retention are not part of the fault
  test. Retention and operator retry are covered by a deterministic test only.
