# Event search comparison

The final regular and million-event fixtures both passed. The table gives the median p50 of five independent server runs in milliseconds. The parent and the index-only reference used the same database and the same GIN setting as the candidate. The index-only reference skips the parent's ordered probe; it does not force a PostgreSQL index-only scan.

| Events | Rare: parent / index / candidate | 2%: parent / candidate | Common: parent / candidate | Worst candidate p95 |
|---:|---:|---:|---:|---:|
| 21,520 | 7.048 / 3.652 / 3.301 | 4.786 / 2.513 | 2.467 / 1.940 | 7.911 |
| 1,021,520 | 6.713 / 3.758 / 3.401 | 6.970 / 5.192 | 2.285 / 2.562 | 13.000 |

`make bench` itself produced p50s of 3.04, 2.41 and 1.75 ms on the regular fixture. All 7,000 candidate requests across the two five-run comparisons succeeded. An intermediate version without the short-page hint missed the regular rare target (4.407 vs 1.2 × 3.579 ms). The same version passed on the million-event fixture. Neither dataset substitutes for the other.

The final query binds only the active filters and uses prepared statements. Migration 0006 limits the search index's GIN pending list to 128 KiB. A bounded, expiring hint remembers that an unfiltered first page was short. It stores neither results nor search strings. A repeat search then queries the full table directly. Even if the distribution changes, each request reads fresh data. Filtered and cursor requests always use the bounded/fallback statement.

Check `python3 bench/search-gate.py --regular --results bench/results/search-regular.json` and `python3 bench/search-gate.py --results bench/results/search-final-million.json`. For repeats use `make bench BENCH_ARGS='-regular-search-fixture -search-only all -out <dir>'` after `make bench`. Omit `-regular-search-fixture` on the million-event fixture. Each reference server must support migration 0006 and accept the benchmark’s inherited listener through `serve -listen-fd=3`. Include that startup support when building older references.

## First million-event experiment (`14bd85a`)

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
3. Supply an empty, marked database, both benchmark ports and a marked seed output directory. Run `loadtest -preload 1000000 -bin <parent-server>`. [Fixture setup](../../CONTRIBUTING.md#supplying-a-fixture)
4. Interleave `loadtest -search-only all -bin <parent-or-candidate> -out <run-dir>` and `loadtest -search-only rare -bin <index-server> -out <run-dir>`. Set `WE_FIXTURE_OUTPUT_DIR` to the new marked run directory and start a fresh server for each run. The `-search-only` path does not reset or ingest into the fixture. Do not run two measurements concurrently.
5. Run `python3 bench/search-gate.py --parent runs/parent-*/search.json --index runs/index-*/search.json --candidate runs/candidate-*/search.json --save "$WE_FIXTURE_OUTPUT_DIR/comparison.json"` with a marked comparison directory. Use at least three runs per group. The gate creates the file once, after all comparisons pass.
