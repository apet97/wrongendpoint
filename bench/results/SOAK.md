# Two-hour failure test: the queue did not drain

[Hosted run](https://github.com/apet97/wrongendpoint/actions/runs/47557873561), `978eb46`, PostgreSQL 18.6, three workers, 120 requests/s, 2,510 injected faults. [Full artifact](soak-2h-978eb46.json). The large-database job passed; the soak job failed.

| Measure | Result |
|---|---:|
| Sent / acknowledged / stored | 863,943 / 800,193 / 800,232 |
| Lost acknowledgements (I1) | 0 |
| Pending / succeeded / dead in report | 358,581 / 441,207 / 444 |
| Drain deadline / observed seconds | 240 / 240.196 |
| Recovery probe deliveries | 0/25 |

Seven checks failed: I4 (358,582 violations including the drain timeout), I7 (952), I9 (387), I10 (139), I11 (1), I12 (277,830) and I14 (3). The remaining nine checks reported zero violations. The directed I16 made 21 checks; the later all-destination meter was not on this revision. I12 also rejects zero-attempt deliveries. The report read deliveries, attempts and sink receipts at different times while workers still ran. The evidence proves a backlog and failed recovery; it does not establish that every reported history mismatch was a persistent data error.

## Repeat with indexed claims and the send fence: failed

[Run 47573273295](https://github.com/apet97/wrongendpoint/actions/runs/47573273295), commit `3102c337ddd1a63bc90847611b516cadaed3f42a`, [soak artifact](soak-2h-3102c33.json). The workload, 32-slot load destination and four-minute drain deadline did not change. The two-hour load sent 863,950 requests with 2,496 injected faults. All 784,865 acknowledged events survived; 784,947 events were stored.

| Measure | Result |
|---|---:|
| Open at drain start / at deadline | 307,158 / 239,416 |
| Seconds to deadline sample | 240.446 |
| Recovery probe delivered | 0/25 |
| Later report: pending / succeeded / dead | 206,338 / 577,588 / 1,021 |
| Sink peak / limit: `/hook`, `/late`, `/c1` | 32/32, 1/4, 1/1 |
| I16 checks / excess | 934,636 / 0 |

I4 (206,339), I7 (609), I9 (186), I10 (95), I11 (1), I12 (150,353) and I14 (3) failed. I1, I2, I3, I5, I6, I8, I13, I15 and I16 reported zero violations. The smaller buffer count per claim did not solve long-run recovery. At drain start, reaching zero in 240 s required about 1,280 net completions/s. Between the two drain samples the observed net rate was about 282/s. Later table and sink scans did not share one snapshot. Do not confuse the later pending count with the deadline sample, or interpret every inconsistent history read as durable corruption. No successful two-hour run has been demonstrated.

## Earlier 20-minute run

Generated on a GitHub-hosted runner (`ubuntu-24.04`) by the `Scale` workflow (`go run ./bench/cmd/chaos -duration 20m`) on 2026-12-05T01:39:15Z. Result: **PASS**.

Method and invariants: [docs/failure-testing.md](../../docs/failure-testing.md).

- Seed of the fault schedule: `1796434755445933424`
- Load: 20m0s at 120 events per second
- Processes: 1 API process, 3 worker processes, PostgreSQL 18.6 (Debian 18.6-1.pgdg13+2)
- Delivery lease: 2s. A frozen worker is frozen for 4 s.

## Faults injected

| Fault | Count |
|---|---:|
| SIGKILL of PostgreSQL | 31 |
| SIGKILL of a worker process | 172 |
| SIGKILL of the API process | 80 |
| SIGSTOP of a worker process for 4 s, then SIGCONT | 144 |

Destination behaviour (chosen at random for each request while faults were active):

| Behaviour | Requests |
|---|---:|
| `answer_after_timeout` | 16765 |
| `drop_connection_before_processing` | 16760 |
| `http_500` | 19869 |
| `ok` | 118352 |
| `ok_slow` | 16688 |
| `process_then_drop_connection` | 16677 |
| `scripted_500` | 3 |
| `scripted_ok_slow` | 3 |

## What happened

| Measure | Value |
|---|---:|
| Requests sent | 143998 |
| Acknowledged with 2xx | 134125 |
| Not acknowledged (error, timeout or 503 during an outage) | 9873 |
| Events stored | 134127 |
| Stored although the sender got no acknowledgement | 2 |
| Deliveries with final status `dead` | 206 |
| Deliveries with final status `succeeded` | 133921 |
| Attempts with final status `failed` | 68899 |
| Attempts with final status `lost` | 2280 |
| Attempts with final status `succeeded` | 133921 |
| Requests received by the destination | 205117 |
| Deliveries that the destination accepted more than once | 27393 |
| Most acceptances of one delivery | 6 |
| Dead deliveries that the destination had accepted without the sender learning it | 203 |
| Time to drain the queue after the faults stopped | 31.4 s |
| Starts of process `api` | 81 |
| Starts of process `worker-1` | 69 |
| Starts of process `worker-2` | 47 |
| Starts of process `worker-3` | 59 |
| Recovery probe | 25 of 25 events sent after the faults were accepted and delivered |

## Invariants

| | Invariant | Checked | Violations |
|---|---|---:|---:|
| I1 | Every acknowledged request is stored exactly once, under the event identifier that the acknowledgement named. This includes requests acknowledged just before PostgreSQL or the API process was killed. | 134125 | 0 |
| I2 | Every stored event belongs to exactly one request that was sent. No request is stored twice. | 134127 | 0 |
| I3 | Every stored event has exactly one delivery for the one matching route. An event without its delivery does not exist, also when the process died right after the commit. | 134127 | 0 |
| I4 | After the faults stop, every delivery reaches a final state (succeeded or dead) without any manual step. No delivery is stuck in pending or running. | 134127 | 0 |
| I5 | At-least-once: every delivery with the status succeeded was accepted by the destination at least once, according to the destination's own record. | 133921 | 0 |
| I6 | A delivery is dead-lettered only after it used its complete budget of 6 attempts. No delivery is dropped early. | 206 | 0 |
| I12 | No delivery has more attempts than its budget allows, also when stale workers report late. | 134127 | 0 |
| I7 | Every request that the destination received belongs to an attempt that the database recorded before the request was sent. There are no unaccounted requests. | 205086 | 0 |
| I8 | No attempt is sent twice. Two workers never send the same attempt of the same delivery, also not after a worker was frozen for longer than its lease. | 205086 | 0 |
| I13 | Mutual exclusion: a new attempt of a delivery never reaches the destination while the previous attempt is still in flight inside its timeout. Only the holder of the lease acts on a delivery. | 70959 | 0 |
| I9 | The attempt history of every delivery is complete (attempts 1 to n, no gap) and closed (no attempt is left marked running). | 134127 | 0 |
| I10 | Duplicates stay inside the at-least-once bound: a delivery is never accepted more often than it has recorded attempts. | 27393 | 0 |
| I14 | Fencing: a worker that was frozen with an attempt in flight wakes up and reports its old failure while another worker has a newer attempt in flight. The report does not requeue the delivery: the destination sees exactly attempts 1 and 2, and the delivery succeeds with 2 attempts. | 3 | 0 |
| I11 | After all faults, new events are accepted and delivered without a restart or any other manual step. | 25 | 0 |

Duplicates and events stored without an acknowledgement are expected. They are the visible cost of at-least-once delivery: when an answer is lost, the only safe action is to try again.
