# Benchmarks

`bench/cmd/loadtest` measures a running WrongEndpoint server. It does not estimate anything.

## What it does

1. It checks the owner of the supplied empty database.
2. It starts `bin/wrongendpoint-server serve` as a child process.
3. It sends load to the server and records the latency of each request.
4. It samples the resident memory and CPU time of the server process with `ps`.
5. It writes `RESULTS.md` and `latest.json` in the supplied output directory.

## Run it

Run `make bench` with an allocated database, owner, ports and output directory. [Fixture setup](../CONTRIBUTING.md#supplying-a-fixture)

Options:

| Flag | Default | Meaning |
|---|---|---|
| `-events` | `6000` | Requests in each ingestion scenario |
| `-concurrency` | `32` | Concurrent senders |
| `-search-only` | unset | Reuse the completed million-event benchmark database; measure `all`, `rare`, `mid`, or `common` without resetting it |
| `-db-conns` | `20` | Server database pool size |
| `-db` | `WE_TEST_DATABASE_URL` | Allocated database URL |
| `-out` | `WE_FIXTURE_OUTPUT_DIR` | Allocated output directory |
| `-preload` | `0` | Extra 1 KiB events to store before the read scenarios |

The run needs about 100 MB of free disk space with the default options.
The caller retires the database after all measurements, including search-only runs.
Failover tests require an already streaming primary and standby. Supply the
standby's URL in `WE_FIXTURE_REPLICA_URL` and its full labelled container ID
in `WE_FIXTURE_REPLICA_CONTAINER_ID`. Both must carry the same run owner and
database name. The test stops the primary and promotes the standby.

## Scenarios

| Scenario | What it shows |
|---|---|
| Ingest 1 KiB | The cost of one durable capture |
| Ingest with GitHub signature | The added cost of HMAC verification |
| Ingest 64 KiB | The effect of body size |
| Ingest with CEL filter and one delivery | Capture plus routing, in one transaction |
| End-to-end delivery | Time until the destination has every event |
| API list events | The read path that the inbox uses |
| API search, rare term | The cursor window cannot fill the page. PostgreSQL can use the trigram index in the fallback |
| API search, term in 2 % of events | Tests the fallback when the term is neither rare nor common |
| API search, common term | A full page in the cursor window avoids the fallback |

## Event encryption

Run `go run ./bench/cmd/loadtest -sealed` after `make build` with a fresh allocation. After the read scenarios, the driver sends the same 1 KiB payload 6,000 times with sealing off, then on, at concurrency 32. In [one local run](results/sealed-events.json) both completed with zero errors: clear 2,371 requests/s (p95 21.7 ms), sealed 2,812/s (p95 16.7 ms). The sealed rows have a smaller search index. This is a sequential workload measurement, not evidence that encryption itself improves throughput.

## How to read the results

- The load generator, the server and PostgreSQL share one machine. The numbers describe
  that machine only.
- Every ingestion request is acknowledged after its transaction commits.
  `synchronous_commit` and `fsync` are on.
- The server limits ingestion per endpoint and API calls per client address. The benchmark
  raises both limits (`WE_DEFAULT_INGEST_RATE_PER_SEC`, `WE_API_RATE_PER_SEC`) so that it
  measures the server and not the limiter.
- The results in this repository come from a small run (6000 requests per scenario). They
  show the order of magnitude. They are not a capacity plan.
- The run of 2026-12-05 was made on a laptop that also ran other work (load average about
  6 on 8 CPUs). Two runs made a few minutes apart differed by up to 50 % in one scenario.
  Compare runs only when they come from the same quiet machine.

The small-run results are in [results/RESULTS.md](results/RESULTS.md). See [the million-event search comparison](results/SEARCH.md) for the matched parent, index-only and candidate runs.

## Large tables and long runs

The `Scale` workflow runs two jobs on a GitHub-hosted runner. Start it by hand:

```sh
gh workflow run scale.yml -f events=1000000 -f soak=20m
```

| Job | Result file |
|---|---|
| Benchmark with one million events in the table | [results/SCALE.md](results/SCALE.md) |
| Two-hour failure test and earlier 20-minute run | [results/SOAK.md](results/SOAK.md) |

One million events need about 2.6 GB of disk space. Do not run this on a machine with
little free space.
