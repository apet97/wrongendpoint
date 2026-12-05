# Scale benchmark

[Scale run 47557873561](https://github.com/apet97/wrongendpoint/actions/runs/47557873561), commit `978eb46`: the large-database job passed. The runner stored **3,021,520 events** in a **7,686 MiB** database. The three-million-event preload sustained 7,010 requests/s with zero errors. Every 50th preload request included the 2% search term. The events relation including indexes occupied 7,671 MB; the trigram index accounted for 1,238 MB of that total.

| API workload | Requests | Concurrency | p50 | p95 | Errors |
|---|---:|---:|---:|---:|---:|
| List, 100 per page | 2,000 | 16 | 6.36 ms | 12.13 ms | 0 |
| Rare search | 400 | 8 | 2.1 ms | 4.5 ms | 0 |
| 2% search | 200 | 4 | 3.8 ms | 5.7 ms | 0 |
| Common search | 100 | 4 | 1.4 ms | 2.4 ms | 0 |

[Full measurements](scale-3000000.json). The artifact and job result establish the scale result, not the result of the separate soak job.

## Repeat at `3102c33`

The large-database job in [run 47573273295](https://github.com/apet97/wrongendpoint/actions/runs/47573273295) passed independently of the [failed soak](SOAK.md). [Full measurements](scale-3000000-3102c33.json): 3,021,520 events, 7,687 MiB, preload 5,425 requests/s, zero errors. List p50/p95: 7.8/14.2 ms. Search p50/p95: rare 2.5/5.3 ms, 2% term 5.3/8.0 ms, common 1.7/2.6 ms. These are measurements on a different hosted runner, not a controlled comparison between the commits.

## Earlier benchmark with one million events

Generated on a GitHub-hosted runner (`ubuntu-24.04`) by the `Scale` workflow (`go run ./bench/cmd/loadtest -preload 1000000`) on 2026-12-05T02:04:21Z. Every number below was measured in that run.

- Machine: linux/amd64, 4 logical CPUs (load generator, server and PostgreSQL share this machine)
- Go: go1.26.11, PostgreSQL: 18.6 (Debian 18.6-1.pgdg13+2) (in Docker, 1 GiB memory limit, default settings: `shared_buffers=128MB`, `fsync=on`), server database pool: 20 connections
- Server resident memory when idle (after start and setup): **66 MiB**
- Events stored at the end: 1016520; database size: 2597 MiB

| Scenario | Requests | Concurrency | Throughput | p50 | p95 | p99 | Errors | Server peak RSS | Server CPU |
|---|---:|---:|---:|---:|---:|---:|---:|---:|---:|
| ingest 1 KiB, no verification, no routes | 6000 | 32 | 6755/s | 4.2 ms | 7.4 ms | 14.1 ms | 0 | 66 MiB | 0.0 s |
| ingest 1 KiB, GitHub signature verified | 6000 | 32 | 6381/s | 4.7 ms | 7.7 ms | 13.5 ms | 0 | 41 MiB | 1.0 s |
| ingest 64 KiB | 1500 | 32 | 1071/s | 29.4 ms | 45.7 ms | 52.7 ms | 0 | 72 MiB | 1.0 s |
| ingest 1 KiB with CEL filter and 1 delivery | 3000 | 32 | 3491/s | 7.6 ms | 20.1 ms | 29.3 ms | 0 | 46 MiB | 1.0 s |
| end-to-end delivery (ingest to destination) | 3000 | 64 | 1677/s | - | - | - | 0 | 44 MiB | 1.0 s |
| ingest 1 KiB, sustained for 1000000 events | 1000000 | 32 | 7167/s | 4.1 ms | 7.0 ms | 9.9 ms | 0 | 49 MiB | 122.0 s |
| API list events (100 per page) | 2000 | 16 | 2164/s | 6.9 ms | 13.2 ms | 16.9 ms | 0 | 57 MiB | 1.0 s |
| API search, term in 20 events | 400 | 8 | 891/s | 8.7 ms | 13.2 ms | 14.9 ms | 0 | 48 MiB | 1.0 s |
| API search, term in every event | 100 | 4 | 2859/s | 1.3 ms | 2.1 ms | 2.6 ms | 0 | 0 MiB | 0.0 s |

Notes:

- **ingest 1 KiB, no verification, no routes**: each request is acknowledged after the event row is committed.
- **ingest 1 KiB, GitHub signature verified**: HMAC-SHA256 verification on every request.
- **ingest 1 KiB with CEL filter and 1 delivery**: event and delivery rows are committed in one transaction.
- **end-to-end delivery (ingest to destination)**: time from the first request until the last delivery reached the destination; destination concurrency 64, one worker process.
- **ingest 1 KiB, sustained for 1000000 events**: the same request as the first scenario, sent until the table has the stated size.
- **API list events (100 per page)**: authenticated session, workspace-scoped query.
- **API search, term in 20 events**: substring search answered from the trigram index; the benchmark runs `ANALYZE events` first, as autovacuum does shortly after a bulk load.
- **API search, term in every event**: worst case: the index selects every event and each one is rechecked; cost grows with the number of matching events.
- The load generator, the server and PostgreSQL run on the same machine and compete for CPU, so the figures describe this machine only. Run the `Scale` workflow or `make bench` on your own hardware.
- Ingestion is synchronous and durable: PostgreSQL runs with `synchronous_commit=on` and a request is acknowledged only after its transaction commits.

## Sizes at the end

| Relation | Size | Rows |
|---|---:|---:|
| `events` (table, indexes and TOAST) | 2581 MB | 1,016,536 |
| `events_search_trgm_idx` (part of the above) | 409 MB | |

One event with a 1 KiB body needs about 2.5 kB of disk space, including the search text
and all indexes.

## Two runs

The workflow ran twice on 2026-12-05, on two different runners.

| Measure | Run 1 | Run 2 (this file) |
|---|---:|---:|
| Sustained ingest of 1,000,000 events | 3742/s, p99 101 ms | 7167/s, p99 10 ms |
| List events, p50 | 8.3 ms | 6.9 ms |
| Search, term in 20 events, p50 | 4.5 ms | 8.7 ms |
| Search, term in every event, p50 | **2822 ms** | **1.3 ms** |

The ingest rate differs by a factor of two between the runners. Treat it as a range.

Run 1 showed a defect: a search for a term that most events contain took 2.8 s, because
the trigram index selected one million rows and each was rechecked. The search now looks
at the newest rows first and uses the index only for terms that are rare there. Run 2 was
made after that change. The price is about 4 ms more for a rare term.
