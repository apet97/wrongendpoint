# Million-event search comparison

On one 1,021,520-event PostgreSQL 18.6 fixture, the new search used one database statement per HTTP request. The rare-term p50 was **1.11× the index-only reference**. It was 36% lower than the parent search p50.

| Search | Matching events | Parent p50 | Candidate p50 | Highest candidate p95 | Gate |
|---|---:|---:|---:|---:|---|
| Rare | 20 | 7.797 ms | 5.011 ms | 21.995 ms | ≤ 1.2 × 4.515 ms (index-only) |
| Mid | 20,100 | 7.636 ms | 6.261 ms | 18.765 ms | No regression vs. parent |
| Common | 1,001,400 | 2.672 ms | 2.659 ms | 10.054 ms | ≤ 3 ms |

Each p50 is the median of five independent server runs. The p95 column is the worst individual run, not an average. All candidate p95s were below 50 ms. All 3,500 measured candidate requests succeeded. Parent `22e0533` failed the rare p50 gate (1.73× the reference) and the p95 gate (59.702 ms on one run).

## Workload and plans

`loadtest -preload 1000000` populated the regular benchmark database on macOS arm64 (8 logical CPUs; Go 1.26.11). The database was 2,587 MiB, with `shared_buffers=128MB` and `fsync=on`. The read harness used the same database for every binary. It logged in, checked page contents against an independent `strpos` query, warmed each term with five requests, then compared every response with the checked response. Page size was 20. The rare, mid and common workloads made 400, 200 and 100 requests at concurrency 8, 4 and 4 respectively. Counts exclude setup, result checks and warmup. The timings include HTTP, authorization, database work and response validation. They are local measurements, not a service-level guarantee.

The parent used a 525-row probe followed by a second query on a miss. Reducing that probe to 42 rows **without** combining the queries missed the rare target: 7.605 and 9.406 ms at p50 in two trials. The retained query probes 42 eligible rows and can fall back in the same statement. `EXPLAIN (ANALYZE, BUFFERS)` on this fixture showed:

- Rare: both the reference and candidate used `events_search_trgm_idx` for the full search and returned 20 matches.
- Mid: the fallback used a descending primary-key scan and skipped 1,029 rows before finding its 21st match.
- Common: PostgreSQL marked the fallback bitmap heap scan and trigram index scan `never executed`.

## Reproduce

First run `python3 bench/search-gate.py --results bench/results/search-latest.json` to check the [saved inputs](search-latest.json). To collect new measurements:

1. Build `./bench/cmd/loadtest` once. Build the candidate server and a server from a detached worktree at `22e0533`.
2. For the index-only reference, use the same parent worktree. Remove only the `if order == "DESC"` probe from `ListEvents` and the unused `strconv` import. Build a separate binary. This leaves the parent full-search query and all HTTP code unchanged.
3. On the development instance, run `loadtest -preload 1000000 -bin <parent-server> -out <seed-dir>`. **This resets `we_bench`.** Do not use a database that holds other work.
4. Interleave `loadtest -search-only all -bin <parent-or-candidate> -out <run-dir>` and `loadtest -search-only rare -bin <index-server> -out <run-dir>`. Use a new directory and a fresh server for each run. The `-search-only` path does not reset or ingest into the fixture. Do not run two measurements concurrently.
5. Run `python3 bench/search-gate.py --parent runs/parent-*/search.json --index runs/index-*/search.json --candidate runs/candidate-*/search.json --save comparison.json`. Use at least three runs per group. A failed gate exits nonzero.
