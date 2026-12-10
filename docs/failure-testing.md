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

### Comparing recovery on matched admitted work

Keep four measurements in separate records. A fast slot query answers a question about one SQL statement. Only the process tests observe the receiver and settlement.

| Measurement | Workload and observation |
|---|---|
| Slot-count SQL | `python3 bench/claim-work.py --plan` executes the store query against 50,000 expired attempts plus live and legacy leases. It emits the actual PostgreSQL plan, buffer visits, elapsed SQL time and occupied slots. |
| Directed drain | `go test -v ./internal/integration -run '^TestDirectedDrain$' -count=1` admits a backlog before starting any worker. Its default 4,202 rows and seed 1796514538448922000 match the size and seed of the archived short run. |
| Short chaos | Use `-duration 90s -rate 120 -workers 3` and collect the live four-minute drain, the 25-event recovery probe and the final invariant checks. |
| Sustained chaos | Repeat with `-duration 20m` on a fresh allocation. Compare against controls of the same duration. |

For a directed comparison, set `WE_CONTROL_SERVER` to the absolute path of the selected executable. The test runs that executable as the API and all three workers in a private fixture schema. Without a selected executable it builds the checkout. Set `WE_DIRECTED_BACKLOG` to the baseline's open count and `WE_SOAK_SEED` to its seed for both sides of a comparison. The archived two-hour repeat starts its drain at 307,158 and uses seed 1796507376275341841. Allow sufficient Go test time for admission, for example `-timeout 1h` at that size. The drain deadline stays at 240 seconds. Each directed input has a unique sequence number and one route to a healthy loopback receiver. Two additional idle destinations preserve the chaos inventory seen by the discovery query. This fixture isolates service of due work. Reproducing the age distribution, prior attempts and expired history of a faulted queue requires the chaos control.

Current API binaries inherit the reserved listener. For a reference binary that predates listener inheritance, the parent retains the reserved listener and forwards each stream only after the kernel identifies the accepted peer socket as belonging to the selected API process. This mode requires `lsof`. Set `WE_BENCH_API_TRANSPORT=peer-checked` on both sides when comparing old and new binaries. Worker-to-receiver traffic goes directly to the allocated sink.

Retain the native test output. A directed result requires a `directed_drain` observation, positive and equal offered, acknowledged and initially due counts, and a native `PASS` for the named test. The test rejects an empty backlog, a missing worker, a missed deadline, an outstanding delivery, a duplicate receiver request or a mismatch between the acknowledged event, the receiver delivery ID and its successful first attempt. The elapsed clock includes worker startup. Live count and lock queries share the four-minute deadline. A blocked read leaves the final observation absent and records the last successful counts with their time relative to drain start. API and worker shutdown allow three seconds after SIGTERM before SIGKILL and reap. Preparation, bounded diagnostics and final reconciliation have separate boundaries.

The directed test records its last live counts before the end diagnostic. Docker context lookup, container ownership inspection and the counter read share a two-second device I/O budget within the diagnostic deadline. A stalled Docker command leaves `device_disk_io` marked unavailable and preserves the PostgreSQL sample. The diagnostic returns after cancellation and bounded subprocess cleanup so worker teardown can proceed.

#### Control protocol

Reserve the same hardware and PostgreSQL resource limits for both controls and the candidate. Record the source revision, command, seed, server and observer hashes, CPU and memory limits, storage device and PostgreSQL version/settings. Run one measurement at a time. Use a dedicated, owner-labelled crash container with one allocated application database. Each invocation creates a new owner-marked private schema and validates it after reconnecting. Point both `WE_FIXTURE_OUTPUT_DIR` and `-out` at the same fresh, marked external directory. Preserve the original JSON, native output and exit status of failures as well as passes.

Keep admission at 120 offers/s and one delivery per accepted event. Each role has a pool of 10 connections. Each of three workers has concurrency 32, polls every 200 ms and uses a one-second lease margin. The load receiver has 32 slots and a one-second timeout. The scripted receivers retain 4 and 1 slots. Keep the seeded sink behavior, six-attempt policy, backoff with 0.2 jitter, 24-hour retry deadline, crash and pause schedule, directed rounds, recovery probe and drain deadline fixed. The runner checks `fsync`, `synchronous_commit` and `full_page_writes`. Receiver routes are restricted to the fixture host and port.

Collect at least two independent controls at each duration before selecting a repair. For each duration, freeze the minimum and maximum observed offers, admissions, acknowledgements, refusals and unknowns per interval and the observed counts of each injected fault. Compare the candidate against those inclusive bounds with the same observer executable. Calibration requires a passing native verdict, its live drain result and all 16 distinct invariant observations, including retry budgets, fencing, slot limits and the 25 recovery probes. A missed deadline remains a diagnosis result.

The observer records monotonic offer start, final response headers and bounded error body completion for each HTTP 503 `unavailable`. The HTTP status is already observable when the final headers arrive. A later body read can identify the reason without moving the status timestamp. The report retains only a numeric stage for recognized endpoint configuration, IP policy or event storage messages. Stage labels support diagnosis and give no credit on their own.

The observer records the start, end and outcome of each independent PostgreSQL probe. During each guarded crash it starts at most one probe at a time on a 10 ms ticker, with a 250 ms probe deadline and a 15 s observation budget. Two consecutive negative probes bracket the outage from the completion of the first probe to the start of the later probe. Only explicit PostgreSQL shutdown or recovery errors and refused or broken connections supply a negative observation. A timeout, another indeterminate result or a gap longer than two probe ticks breaks the window. The first successful probe after observed loss ends that crash's observation.

The fixture also records when each kill and restart command is issued and completes. During the existing dwell, an independent inspection can confirm that the assigned container exited with status 137 and has restart policy `no`. That observation establishes downtime from the inspection's completion to the restart request. The comparator unions overlapping confirmed intervals and rejects a successful PostgreSQL probe that contradicts the stop. The offer-to-final-status span must fit within confirmed downtime. Overlap with the wider interval between a last successful probe and the first successful probe after recovery identifies a possible boundary case for diagnosis. That interval includes uncertain time on both edges and cannot qualify the refusal.

The number of random draws must equal the number of receiver arrivals before the timestamped sink transition. The comparator replays the same seed, adds healthy responses and the three scripted rounds, then reconciles every behaviour count with interval arrivals, post-cut arrivals and the three path meters. Ordinary sends can continue into the scripted rounds when the queue misses its deadline. Their arrivals stay outside the live intervals. A missing distribution, changed outcome, uncorroborated refusal, changed fan-out or peak above a destination limit disqualifies that input. Rate limiting and quota refusal also disqualify it. Preserve the failed report and use fresh, independent controls. Keep the candidate out of calibration. Concurrent arrival order and worker retry jitter can still put a genuine holdout outside the frozen bounds.

Retain the observer executable alongside the raw control reports and their SHA-256 digests. Pin those digests in the external run record before starting the candidate. For later server revisions, invoke that observer with the candidate server selected by `-bin`. Validate the control files before running a candidate, then pass the same files in the same order for the comparison. A disqualified control cannot set any bound. A sustained comparison needs two separately observed sustained controls with complete timing, receiver and invariant evidence.

```sh
go run ./bench/cmd/chaos -check-admission-controls "$CONTROL_ONE,$CONTROL_TWO"
go run ./bench/cmd/chaos -compare-admission "$CONTROL_ONE,$CONTROL_TWO,$CANDIDATE"
```

The command checks comparability. Read the candidate's own invariant verdict and live deadline separately. Out-of-band work or missing observations leave the comparison unresolved. Retain runs that miss the live deadline for diagnosis. Repeat the directed test against the integrated binary after changes to claiming, reaping, budgets, transmission behavior, admission, audit or handoff, or measurement cost.

#### Reading the intervals

The `fault` interval ends at the timestamped switch from seeded sink faults to healthy responses. At load end the sender joins every offer and every scheduled resume. The live drain clock starts before the final worker resume signals and includes reconnect and the first snapshot read. `boundary_timing` records the live deadline origin, the sink transition and the completion of the first available PostgreSQL snapshot separately.

The `transition` interval covers the healthy receiver work from the sink switch to that first snapshot. All offers have completed before the sink switch and no new offers occur in the transition, so admissions belong to the fault interval. The first snapshot records the opening drain backlog and a cumulative terminal count through that sample. The split of that cumulative count across fault and transition is unobserved, so the fault row omits queue counts and both rows omit a terminal rate. `drain` measures from the first available snapshot to the live end sample. `healthy` covers the recovery probe. Scripted fencing checks follow these four intervals.

Receiver arrivals and completions are assigned by their own timestamps. The duration and query time of each database sample show the possible difference between the receiver timestamp and the PostgreSQL snapshot. Divide occupied sink slot nanoseconds by interval nanoseconds for mean occupied slots. Occupancy ends at handler completion or destination timeout, whichever comes first.

The sender classifies observed HTTP refusals by bounded product reason. A transport error has an unknown commit outcome. PostgreSQL separately counts committed events, accepted events, admitted deliveries, terminal transitions and the due, delayed and running work still outstanding. Repeated acknowledgement IDs expose deduplication of this unique-input workload. Receiver arrivals count physical requests observed at the sink. Transmissions that fail before arrival are unobserved. The database and receiver boundaries can differ by the recorded read time. At the history cutoff the runner stops and joins all roles, waits for receiver handlers, then reads events, deliveries and attempts in one read-only repeatable-read transaction.

The native output includes cumulative database size, buffer reads/hits, temporary bytes, cluster WAL position, I/O timing when enabled, and instantaneous lock waiters. With `pg_stat_statements` preloaded and installed in the assigned database, native output reports calls, execution time, shared buffers and WAL for destination discovery, claiming, completion, reaping and destination-state updates. Compare deltas on the same database and check for resets. Treat cluster WAL as attributable only on an exclusive cluster. Worker CPU covers process lifetime and RSS is the largest observed single-process high-water mark. On a cgroup v2 database container, the sample includes per-device read/write bytes and operations. Compare the same device across the same postmaster lifetime. The separate `go test -v ./internal/integration -run '^TestDirectedPoolWait$' -count=1` probe uses the checkout's worker role to read actual pgxpool acquire and wait counters at shutdown. Keep this result separate from the selected-binary drain. A zero lock-waiter sample only describes that instant.

The candidate explanations are separable. Growth in claim or reap cost should increase statement time or buffers per call at a larger backlog. Destination serialization should appear as increased wait time while due work accumulates. A slow receiver should increase service time per observed arrival and sustained occupancy as the terminal rate falls. Change one factor per repeat and require a matched backlog and invariant evidence before selecting a repair.

#### Observations from the isolated database

The assigned PostgreSQL 18.6 container ran on a Darwin/arm64 host. Docker reported eight CPUs and 8,319,770,624 bytes of memory, with no additional container CPU or memory cap. PostgreSQL had 128 MiB of shared buffers, 100 maximum connections, I/O timing enabled and all three durability settings on. The database device reported cgroup counters under `254:0`. The supplied reference executable was labelled `33e252fcea` and had SHA-256 `21fa6a0533fd739c91fc53d35350b4235da0bcec554a12cc8630235d1835f237`. The allocated seed was 20261206.

| Measurement | Result |
|---|---|
| Slot-count SQL | Three occupied slots among 50,000 expired attempts and 25 buffer visits on both allocated databases. The two executions took 0.032 ms and 0.025 ms. |
| Directed drain, reference executable | All 4,202 admitted rows were due at startup. All 4,202 succeeded on their first attempt in 8.164 s. The receiver recorded 4,202 requests, peak occupancy three and 0.046 s of cumulative handler service. The quiescent history also contained exactly 4,202 successes. |
| 90-second controls | Both drained to zero, in 5.886 s and 6.296 s respectively. Each passed all 16 invariants and delivered 25/25 probes. |
| 20-minute controls | Both delivered 25/25 probes. The first cleared 46,920 open deliveries in 97.458 s and **failed I16**. One arrival reached 33 occupied slots against the limit of 32. The repeat cleared 49,134 in 107.451 s and passed all 16 invariants, with a peak of 32. |

Fault-interval counts for the frozen reference follow. Each admitted event created one delivery. All counted refusals were HTTP 503 `unavailable`, and repeated acknowledgement IDs were zero.

| Load | Offered | Committed / admitted | Acknowledged | Refused | Unknown | Receiver arrivals | Terminals | Due / delayed / running at cut |
|---|---:|---:|---:|---:|---:|---:|---:|---|
| 90 s, first | 10,792 | 9,743 | 9,743 | 1,044 | 5 | 10,879 | 6,240 | 3,470 / 2 / 31 |
| 90 s, repeat | 10,796 | 9,521 | 9,521 | 1,271 | 4 | 10,555 | 6,052 | 3,435 / 6 / 28 |
| 90 s, held out | 10,793 | 9,609 | 9,609 | 1,181 | 3 | 13,020 | 7,461 | 2,110 / 7 / 31 |
| 20 min, first | 143,828 | 133,991 | 133,979 | 9,748 | 101 | 151,867 | 87,071 | 46,854 / 12 / 54 |
| 20 min, repeat | 143,839 | 133,364 | 133,352 | 10,366 | 121 | 147,046 | 84,230 | 49,115 / 0 / 19 |

The held-out 90-second run also used the reference executable. Its native invariants passed and its live drain took 4.475 s. It had three unknown transport outcomes, outside the range of four to five from the first two controls. All three runs counted the same injected faults. The predeclared rule excludes this result from a matched recovery claim. The sustained controls likewise shared fault counts and executable hashes. The first control's slot violation remains a failed safety observation. These historical reports predate the per-offer PostgreSQL observations. Preserve them for diagnosis and use the controls below for admission comparison.

During the first 20-minute control's drain the claim update accumulated 6.35 s over 5,539 calls, the completion update 5.53 s over 46,781 calls, and the reaper 3.87 ms over 58 calls. Discovery accumulated 117.83 s and 30.45 million shared-buffer hits. The destination success-state update accumulated 1,314.08 s across concurrent sessions. At one live sample all ten lock waiters were executing that update. Device `254:0` recorded 612,679,680 read bytes and 1,291,567,104 written bytes between drain samples. These include database writeback. The cluster WAL position advanced by 348,388,328 bytes. The receiver averaged 21.62 occupied slots in the fault interval and 0.043 during drain.

In the 4,202-row directed run the three workers used 5.371 s of CPU and the largest single-worker RSS was 61,833,216 bytes. The completion statement ran 4,202 times in 581.3 ms of summed PostgreSQL execution time. The destination success-state update also ran 4,202 times and accumulated 128.64 s across concurrent sessions. All 20 lock waiters sampled while 3,739 deliveries remained due were executing that update. The separate pool probe observed 7,896 waits over 11,777 acquisitions, 40.675 s of summed wait and zero canceled acquisitions.

A read-only repeatable-read comparison during the first sustained control held 68,642 deliveries, of which 22,773 were due. With the worker's production limit of 500, the current discovery query and an ordered per-destination index lookup returned the same destination set. In original / variant / variant / original order, execution took 10.790 / 2.700 / 0.872 / 12.000 ms. The original visited 1,962 shared buffers and the variant visited 359. Neither read a block from disk. This isolates the SQL cost on a queue with one active destination and two idle destinations.

The process comparison used the first sustained control's exact opening backlog of 46,920 and seed 20261206. Both binaries were built from `2a58c923e0d0` with the same build options. The variant changed only the discovery predicate to select the first due row ordered by `next_attempt_at, id` from the existing partial index. Both runs used the same peer-checked API transport, three workers and three destinations. Every offer was acknowledged before startup. Both receivers saw 46,920 first attempts, both live queues reached zero, and both quiescent histories reconciled all identities.

| Matched directed result | Original | Ordered lookup |
|---|---:|---:|
| Elapsed drain | 78.944 s | 82.219 s |
| Successful deliveries/s | 594.35 | 570.67 |
| Discovery calls / summed SQL time | 16,836 / 25.79 s | 18,600 / 6.00 s |
| Discovery shared-buffer hits | 9,960,135 | 4,360,743 |
| Destination success-state update, summed SQL time | 1,261.73 s | 1,281.38 s |
| Worker CPU, all three processes | 49.28 s | 40.79 s |

Discovery became cheaper. This pair showed no elapsed recovery gain. In each run all 12 sampled lock waiters were updating destination state. Claim settlement, durable writes and connection-pool waits remain candidates for a separate one-factor trial. A separate sparse-queue plan check also weighed against this change. With 50,000 terminal rows, one due row and 100 destinations, the existing query visited three local buffers and the variant visited 102. At the supported 100,000-destination limit they returned the same IDs. The original visited six local buffers (0.037–0.046 ms), while the variant visited 100,638 (49.600–53.842 ms). These PostgreSQL temporary-table plans isolate the cost of polling idle destinations. The experiment supports retaining the existing discovery query.

The original two-hour failure JSON files have SHA-256 `670f14e107914a1dc654b4159c240e0d9c0cc99a78172a733c23edcd380217f6` (978eb46) and `cfc48662990af07e6db87c57b81961feaac12639c05b69b42eaa384ba5676b23` (3102c33). In the second run, clearing 307,158 in 240 seconds required about 1,280 net terminals/s. The live samples showed about 282/s. That gap establishes the missed deadline. The selected reference executable also exercised the archived backlog size and seed on the dedicated fixture. All 307,158 events were acknowledged and all deliveries were initially due. The live sample at 240.046 s found 106,256 successes, 200,874 due and 28 running. The receiver had seen 106,305 requests and its peak occupancy was eight. Graceful shutdown advanced the separate quiescent history to 106,465 successes and 200,693 due. The native test failed its four-minute deadline.

This physical configuration sustained 442.65 terminals/s in that directed run. Clearing the queue required 1,279.83/s. The three workers used 121.25 s of CPU. The sampled database grew from 561,985,215 to 702,641,855 bytes. The smallest host free-space sample during this case was 1,264,390,144 bytes. Discovery accumulated 443.84 s of SQL execution and 46.17 million shared-buffer hits. The success-state update accumulated 2,738.36 s across concurrent sessions. These measurements establish the capacity shortfall with a healthy receiver, fresh first attempts and zero new offers. The cost of durable settlement under destination-row contention, pool waits and the retry history of the two-hour faulted queue remain distinct explanations. No end-to-end repair has qualified on these controls.

#### Historical controls with aggregate PostgreSQL observations

The short reference pair used the same reference server and seed as above, with observer SHA-256 `29d7710caf294c45ed4671638e0fbf962387d017101d006a5ada5239a550c230`. Both reports passed the native control validator. Each had zero repeated acknowledgement IDs, passed all 16 invariants and delivered all 25 recovery probes.

| 90-second reference | Offered | Committed / admitted | Acknowledged | Witnessed 503s | Unknown | Open at drain start | Seconds to zero |
|---|---:|---:|---:|---:|---:|---:|---:|
| First | 10,782 | 9,364 | 9,363 | 1,414 | 5 | 2,232 | 4.794 |
| Repeat | 10,785 | 9,179 | 9,179 | 1,602 | 4 | 2,846 | 7.439 |

An offline regression changed 100 successful offers in a copy of the first report to `503/unavailable`. The resulting 9,264 admissions and 1,514 refusals were within the pair's bounds. The native comparator rejected the copy because just 1,414 refusals had an independent outage observation. Removing the receiver behaviour distribution from a separate copy also failed comparison. The original reports remain frozen for diagnosis.

A fresh 90-second reference run passed all 16 invariants and cleared 2,471 open deliveries in 5.384 s. It offered 10,751 requests, admitted and acknowledged 9,078, witnessed 1,669 refusals and observed four unknown outcomes. The frozen pair's bounds exclude this holdout. Its report has SHA-256 `f7e120e68592a007e5de53d08de8ce0063de1abd21ddf5b37f761890b728677c`.

The first and repeat short reports have SHA-256 `d4645036e43cc17ad43846dcc96698d9c843649068d52aa862683c04fef239d3` and `160e2c99902cdaca9a9b2be64519543155940c4b3aa072bdeec91ce854438761` respectively. The 20-minute pair in the historical table has SHA-256 `3d95166f3d1c99ae689dc2d0547a43a79339cb9a6bd03121fcb8421a075e75aa` and `8b4150a7e023bd2ceb41d592904a44333a9b28e154cfde1047ba2a3d0cf2cda9`. Its 33-slot observation disqualifies the first report. Both predate the PostgreSQL refusal witness. Their timings remain available for diagnosis. Qualification requires fresh sustained controls.

On the fresh PostgreSQL 18.6 fixture, both sustained controls used the reference executable, seed and observer above, with peer-checked API transport and separate schemas. PostgreSQL I/O timing was disabled and `pg_stat_statements` was absent. The native output records those measurements as unavailable and includes the observed buffer, WAL, lock, device and process samples. Each run passed all 16 invariants and delivered all 25 recovery probes, with zero deduplications and a peak of 32 at the load receiver.

| 20-minute reference | Offered | Committed / admitted | Acknowledged | Witnessed 503s | Unknown | Open at drain start | Seconds to zero |
|---|---:|---:|---:|---:|---:|---:|---:|
| First | 143,811 | 133,950 | 133,942 | 9,779 | 90 | 46,180 | 69.731 |
| Repeat | 143,837 | 134,229 | 134,216 | 9,519 | 102 | 43,933 | 69.300 |

The native control validator accepted the sustained pair. The first and repeat reports have SHA-256 `ab09d2a3845eda737993cf17181d3c44b8fc0798b68ad6a24d2f224d81285432` and `ed41350bae8272921934027ecf83c80b96773fa0e9cda5f00efd2550a3975320` respectively. These controls were accepted by the earlier observer. They predate the per-offer timing and receiver transition evidence required by the current comparator. Fresh pairs must qualify under the current protocol before establishing a comparison envelope.

#### Frozen baseline results and qualification outcome

The assigned PostgreSQL 18.6 fixture ran the unmodified `33e252fcea` reference executable with seed `20261206`. The 90-second run and the final 20-minute run each passed all 16 native invariants and delivered 25 of 25 recovery probes. Both benchmark commands exited with an admission failure because some refusals fell outside confirmed downtime. The preliminary sustained run additionally recorded one arrival above the 32-slot limit. All three raw reports remain diagnosis evidence.

| Load | Offered | Admitted | Acknowledged | HTTP 503 observed / corroborated | Unknown transport | Receiver arrivals in transition | Open at first snapshot | Live seconds to zero |
|---|---:|---:|---:|---:|---:|---:|---:|---:|
| 90 seconds | 10,782 | 9,411 | 9,411 | 1,368 / 1,360 | 3 | 8 | 2,693 | 5.290 |
| 20 minutes, preliminary | 143,831 | 134,645 | 134,631 | 9,108 / 8,955 | 92 | 82 | 44,071 | 64.993 |
| 20 minutes, final | 143,889 | 134,264 | 134,254 | 9,560 / 9,440 | 75 | 35 | 42,611 | 67.385 |

The 90-second and final 20-minute reports have SHA-256 `c41ebe6397c7204b59109030daa2c01f925f816db128d21e4f8d6bad91b46eab` and `f6c24200147794d88a647666461ffa01b649d4997e52233185722a77387d8b98` respectively. Both used observer SHA-256 `db462a7036e0cd40fdebfd10325ebd490f2e98195e383cc60262ec13fcb64eb0`. The recorded receiver arrivals before the transition equaled the seeded draws in each report. PostgreSQL I/O timing, statement costs and transmissions that failed before reaching the receiver were unavailable.

A second pass over the archived probe and request tuples found that all eight short refusals and all 120 final sustained refusals left unqualified overlapped the interval from the last successful probe before loss to the first successful probe after recovery. Four short and 90 sustained refusals also intersected a probe-confirmed downtime interval. The remaining four short and 30 sustained refusals overlapped only the uncertain edges. Every affected epoch had successful probes on both sides. The frozen server exposes no per-request database error timestamp that the observer can independently corroborate for these boundary cases.

T03 retains these results as the documented baseline limitation for its accounting, diagnosis and directed-drain deliverables. Both runs remain unqualified and supply no comparison bounds for T37. The control gate still requires complete refusal corroboration before a matched comparison. The final frozen 90-second, 20-minute and two-hour qualification runs belong to M12.

The separate `TestDirectedDrain` run with the selected `33e252fcea` executable admitted 4,202 deliveries before worker startup and drained them in 5.887 s with seed `20261206`. The closeout run built the checkout and drained the same number in 5.269 s with the test's default seed. Both runs reconciled every acknowledgement, first attempt and receiver identity against the quiescent database history.

The later 20-minute run with exact crash timestamps passed all 16 invariants and delivered all 25 recovery probes. It cleared 48,576 open deliveries in 83.310 s. The observer independently confirmed 29 stopped-container intervals. Those intervals corroborated 15 refusals that the periodic probes alone left unresolved. In total it corroborated 9,715 of 10,188 HTTP 503 refusals and kept the other 473 unqualified.

Of those 473, the selected binary reported 434 IP-policy lookup failures, 37 event storage failures and two endpoint configuration failures. In the selected source, an IP-policy refusal of this form follows an error from the PostgreSQL lookup of the endpoint's allowlist. The refusal body identifies the operation and carries no underlying driver error. All 473 exchanges overlapped a possible transition between the kill request and the first successful PostgreSQL probe after restart. No exchange was observed wholly outside those transitions. The run establishes where the errors surfaced and leaves the exact failure time and cause of each unresolved database operation open.

The 90-second verification cleared 2,919 open deliveries in 5.931 s and also passed all 16 invariants. It corroborated 1,597 of 1,613 refusals and recorded all three container stops. The 16 unqualified refusals comprised 14 IP-policy query failures and two event storage failures. Each exchange overlapped a possible transition. Both verification commands exited with an admission failure, so neither produced an eligible control. The short and sustained reports used observer SHA-256 `cb1aa257fbdaa3587115bb631af7b8de79f9910b9e59baac820f3efd7fa49174`.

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

The API connects directly to the assigned primary. The harness compares each acknowledged UUID with its stored sequence number across promotion and probes whether the surviving API admits new writes. The surviving process must refuse every probe. Set `synchronous_standby_names='FIRST 1 (we_replica)'` only after confirming the standby is streaming. A synchronous commit can wait indefinitely without a suitable standby.

The archived measurements below used the earlier automatic database reconnection behavior. They show acknowledged data durability on that setup. Current authorization and recovery use the operator cutover procedure. [Fenced recovery](operations.md#restore-and-live-promotion)

| Mode | Acknowledged before kill | Survived | Lost | Kill to new acknowledged write |
|---|---:|---:|---:|---:|
| [Synchronous](../bench/results/failover-sync.json) | 48 | 48 | 0 | 1.066 s |
| [Asynchronous](../bench/results/failover-async.json) | 48 | 16 | 32 | 0.923 s |
| [Final synchronous repeat](../bench/results/failover-final-sync.json) | 48 | 48 | 0 | 1.099 s |
| [Final asynchronous repeat](../bench/results/failover-final-async.json) | 48 | 16 | 32 | 0.824 s |

The async test deliberately disconnected the WAL receiver after 16 replayed commits, then acknowledged 32 writes on the primary. Loss here is evidence of the durability boundary, not a prediction of typical loss. These runs test one host with two PostgreSQL processes. They do not test automated leader election, split brain or production recovery times.

## Fenced upgrade, restore and promotion drills

Run the recovery tests with `go test -race ./internal/integration -run
'TestRecoveryStartup|TestQuiescedForwardUpgrade|TestLivePromotionFence|TestSelectiveCutover|TestRollbackFence' -count=1`.
Enable the historical-binary drill with `WE_M10_DOCKER_FENCE=1`. Supply
`WE_BASELINE_SERVER`, `WE_BASELINE_LINUX_SERVER`, `WE_FIXTURE_PG_NETWORK`,
`WE_FIXTURE_FENCE_NETWORK`, `WE_FIXTURE_PRIMARY_INTERNAL_URL` and the allocated
API port. The fence network must be Docker-internal and bear the fixture owner
label. Use the preloaded PostgreSQL and Playwright images. The drill detaches a
running baseline API and paused worker from the routable network, terminates
their database sessions, and restores a baseline snapshot for the rollback test.

Enable the physical promotion drill with `WE_M10_DOCKER_LIVE=1` on a disposable
primary/standby allocation. The drill disconnects streaming replication, pauses
the primary, and promotes the standby with a deliberately missing revocation
and two missing dispatch intents. The original primary resumes only for fixture
cleanup. Discard the pair after the drill and allocate a fresh pair before a
repeat. The API, worker, stream, and independent receiver probes run across
the cutover.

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
