# WrongEndpoint build progress

Persistent working notes. Update after each slice. See `features.json` for the machine-readable checklist.

## Decisions (stable)
- Module `github.com/apet97/wrongendpoint`. Go 1.26, pgx v5, Huma v2 (code-first OpenAPI 3.1), cel-go (filters/transforms), cobra CLI, official MCP go-sdk v1.9 (spec 2026-07-28).
- Binaries: `cmd/wrongendpoint-server` (serve|migrate|init|seed|cleanup|openapi|healthcheck|version) and `cmd/wrongendpoint` (CLI + `mcp`). `WE_ROLE` selects all|api|worker.
- Postgres 18 is the only infrastructure. Queue = `deliveries` table, claim-and-commit leases, `FOR NO KEY UPDATE SKIP LOCKED`, per-destination transaction-level advisory lock for claims; GCRA state in `destination_state`.
- Live stream: post-commit coalesced `NOTIFY` (not on commit path) -> SSE hub.
- IDs: UUIDv7 strings. Cursor pagination by id.
- API auth: session cookie + `X-WrongEndpoint-Workspace` header, or bearer token `we_...` (workspace-bound, scoped).
- OpenAPI spec is generated from server code into `api/openapi.yaml`; TS SDK types generated from it; contract tests validate live responses against it.
- Web: React 19 + Vite 8 + TS 5.9 (openapi-typescript needs TS 5), hand-written CSS, web app uses the TS SDK.
- Dev DB: docker container `wrongendpoint-dev-pg` on 127.0.0.1:55440 (user/db `wrongendpoint`, password `devpassword`).

## Status log (2026-12-04)
- DONE: backend (102 operations), Go client, CLI, MCP server, TypeScript SDK, web application, Docker and Compose files, Makefile, benchmark tool and results, TLA+ model, fuzz targets, web unit tests, CI and release workflows, release script, documentation, README with screenshots.
- DONE in the second pass: late success is final (store, TLA+, test); abandoned attempt rows are closed; failure-test harness `bench/cmd/chaos` (`make chaos`) with a 5-minute run (106 faults, 14 invariants, 0 violations) and 4 mutation checks; `docs/failure-testing.md`; e2e in Chromium, Firefox and WebKit (`make e2e-all`); release archives for 5 targets; fresh-clone Compose install and Caddy TLS overlay verified; client address fallback behind proxies; `actionlint` clean.
- DONE in the third pass: module path is `github.com/apet97/wrongendpoint`; the repository is public (https://github.com/apet97/wrongendpoint); CI runs on GitHub with 8 jobs, all pass (Linux tests with the race detector, e2e in 3 browsers, failure test, fuzz and TLA+, Windows, container image); `Scale` workflow (one million events, 20-minute failure test); search answers common terms from the newest rows.
- DONE in the independent review (2026-12-05, from 3dd81b5): token rotation takeover and scope widening; redaction of delivery attempts, request previews and test cases; retention vs. operator retry race (store, TLA+ `NoOpenDeliveryDeleted`, test); verification write-back undid pause/archive; CompleteAttempt lock order (deadlock); SSRF: IPv6 outside 2000::/3 and IPv4-translated addresses; complete configuration export; failure test I15 (late success, mutation M5) and a container guard; accessibility of menus, dialogs, live regions; release workflow gated on tests, pre-release tags, cross-compiled image; benchmark re-run with a 2 % search scenario. See docs/verification.md.
- STILL OPEN (see docs/verification.md): certificates from a public authority; the release workflow has not run (no tag pushed); no screen-reader test; no external security audit; nothing larger than one million events or longer than 20 minutes; design decisions listed under "Known limits" (credentials kept on URL change, test cases with credential headers readable by viewers, concurrency limit counts running deliveries).
- Rules for future work:
  - Schema changes must be followed by `make openapi`; `internal/httpapi/spec_test.go` fails otherwise.
  - The chaos tool kills the PostgreSQL container `wrongendpoint-dev-pg`. Never point it at another container.
  - `make e2e-all` needs `pnpm --filter @wrongendpoint/e2e exec playwright install firefox webkit`.
  - A full `docker build` needs about 3 GB of free disk space. CI builds the image on every push.
  - History before publication was rewritten once to remove machine-specific notes from this file.
