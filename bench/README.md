# Benchmarks

`bench/cmd/loadtest` measures a running WrongEndpoint server. It does not estimate anything.

## What it does

1. It creates an empty database named `we_bench`.
2. It starts `bin/wrongendpoint-server serve` as a child process.
3. It sends load to the server and records the latency of each request.
4. It samples the resident memory and CPU time of the server process with `ps`.
5. It writes `bench/results/RESULTS.md` and `bench/results/latest.json`.

## Run it

```sh
make db         # PostgreSQL on 127.0.0.1:55440
make bench
```

Options:

| Flag | Default | Meaning |
|---|---|---|
| `-events` | `6000` | Requests in each ingestion scenario |
| `-concurrency` | `32` | Concurrent senders |
| `-db-conns` | `20` | Server database pool size |
| `-db` | dev database URL | PostgreSQL URL used to create `we_bench` |
| `-out` | `bench/results` | Output directory |
| `-preload` | `0` | Extra 1 KiB events to store before the read scenarios |

The run needs about 100 MB of free disk space with the default options. Drop the database
afterwards: `DROP DATABASE we_bench`.

## Scenarios

| Scenario | What it shows |
|---|---|
| Ingest 1 KiB | The cost of one durable capture |
| Ingest with GitHub signature | The added cost of HMAC verification |
| Ingest 64 KiB | The effect of body size |
| Ingest with CEL filter and one delivery | Capture plus routing, in one transaction |
| End-to-end delivery | Time until the destination has every event |
| API list events | The read path that the inbox uses |
| API search, rare term | Search answered from the trigram index |
| API search, common term | The worst case for search |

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

The current results are in [results/RESULTS.md](results/RESULTS.md).

## Large tables and long runs

The `Scale` workflow runs two jobs on a GitHub-hosted runner. Start it by hand:

```sh
gh workflow run scale.yml -f events=1000000 -f soak=20m
```

| Job | Result file |
|---|---|
| Benchmark with one million events in the table | [results/SCALE.md](results/SCALE.md) |
| Failure test for 20 minutes | [results/SOAK.md](results/SOAK.md) |

One million events need about 2.6 GB of disk space. Do not run this on a machine with
little free space.
