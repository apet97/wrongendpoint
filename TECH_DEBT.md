# Technical debt and deferred verification

This file lists the work the maintainer deliberately deferred to finish the M10/M11
campaign. Nothing here has passed unless this file says so. For each item, the
"Run later" commands are how to close it. Verified results and other known gaps are in
[docs/verification.md](docs/verification.md#known-gaps).

## What the final wrap-up checked (M11_wrapup, base `328bcae`)

These ran once in the foreground on macOS arm64 and exited 0:

| Command | Result |
|---|---|
| `make openapi` | Regenerated `api/openapi.yaml`, `api/llms.txt`, SDK types |
| `git diff --exit-code -- api sdk/typescript/src/generated` | No drift |
| `make web`, `make build` | Embedded UI and both binaries built |
| `make test-js` | SDK: 18 passed, 6 skipped (live-server suites, see below). Web: 22 passed |
| `pnpm -r typecheck` | e2e, SDK and web clean |
| `make check-notices` | Notices match dependencies |
| `docker compose config --services` | `postgres`, `server` (with throwaway `POSTGRES_PASSWORD`/`WE_SECRET_KEY` in the environment; see caveats) |
| `sh scripts/verify-release-readiness.sh --self-test` | 36 passed, 0 failed |

No Go race run, end-to-end run, fuzz run, TLC run, soak or load test ran in this wrap-up.

## 1. Enterprise identity (T31): not built

Deferred: WebAuthn (passkeys as a second factor or primary sign-in), SCIM 2.0 user and
group provisioning with deactivation that revokes sessions and tokens, and non-human
service accounts with their own scoped credentials and audit identity.

Still shipped and unchanged: password sign-in, TOTP MFA with workspace policy, generic
OIDC, four workspace roles (RBAC), scoped API tokens, the audit log, and key rotation.

Run later: design and build T31 as a feature with its own migration, OpenAPI operations
and UI under Manage › Administration. Then run `make openapi`, `make test-race`,
`make e2e`, and add rows to the `docs/verification.md` evidence tables.

## 2. Exhaustive interface parity matrix (T33 tail): partial

M11_mcp_ui shipped MCP parity for the existing tools, use-only disclosure hardening, and
the 22-destination navigation conformance test (Chromium only). The full matrix is not
done: every resource kind added late in the campaign (workflows, gateway, publishing,
connectors, schedules, contracts, performance, monitoring, incidents, configuration)
checked across all five interfaces (REST, CLI, TypeScript SDK, Go client, MCP) and the
Terraform provider in `integrations/`, with create/read/update/delete, permission
denial and secret-masking cases for each.

Run later:

```sh
go test ./internal/integration/ -run 'TestMCPParityAndDiscovery|TestUseOnlyDisclosure|TestMCPServer' -count=1
make build && pnpm --filter @wrongendpoint/e2e exec playwright test tests/navigation-conformance.spec.ts
```

Then add the missing kind × interface cells as tests. Do not mark this done until each
cell has a test that fails without the feature.

## 3. Heavy qualification and soak gates: not run

### T35: live failover, upgrade and rewind drills

The PostgreSQL integration tests for quiesced upgrade, rollback fencing and recovery
startup exist and passed during M10. The live drills against real processes and a real
primary change were not run for this release candidate.

```sh
make build
go test ./internal/integration/ -run 'TestQuiesced|TestRecoveryStartup|TestKeyRetirementBackup' -count=1 -timeout 30m
python3 bench/failover.py sync  bin/wrongendpoint-server "$WE_FIXTURE_OUTPUT_DIR/failover-sync.json"
python3 bench/failover.py async bin/wrongendpoint-server "$WE_FIXTURE_OUTPUT_DIR/failover-async.json"
```

### T36: full-repo verification sweep

None of these ran on the merged tree:

```sh
make lint
make test-race                     # full Go suite with -race; needs the isolated PostgreSQL
make fuzz                          # 20 s per target
make tla                           # TLC on every model, including the must-fail mutation configs
make e2e-all                       # Chromium, Firefox and WebKit Playwright + axe accessibility
govulncheck ./...
pnpm audit --prod
semgrep scan --config auto --error
trivy fs --exit-code 1 .
trivy image --exit-code 1 wrongendpoint:local   # after `make docker`
```

Seeded mutation testing beyond the TLC mutation configs was not run. Reproducibility:
run `make release` twice from clean checkouts on macOS arm64 and on a hosted Linux runner
with the pins in `scripts/release-toolchain.env`, and compare `SHA256SUMS`. Only one
macOS arm64 host has been observed; a cross-platform byte-identical rebuild has not.

### T37: recovery soak and large-table load test

```sh
make build
go run ./bench/cmd/chaos -duration 90s
go run ./bench/cmd/chaos -duration 20m
go run ./bench/cmd/chaos -duration 2h
go run ./bench/cmd/loadtest -preload 3000000
gh workflow run scale.yml -f events=1000000 -f soak=20m   # hosted variant
```

The archived two-hour runs `bench/results/soak-2h-3102c33.json` and
`bench/results/soak-2h-978eb46.json` are failures: both recovery gates failed (for
example, `3102c33` ended with 239,416 deliveries still open after the drain). They were
left untouched. No passing two-hour soak exists.

### T38: signed READY decision

No signed READY attestation exists. The release gate
(`scripts/verify-release-readiness.sh`) therefore denies publication, which is the
intended behaviour. Only its `--self-test` (test trust) has passed. The decision is
produced by the external qualification controller after T35–T37 pass; it must never be
written by hand or from inside this repository.

```sh
sh scripts/verify-release-readiness.sh --decision DECISION.json --signature DECISION.json.sig \
  --revision "$(git rev-parse HEAD)" --version VERSION --artifacts dist \
  --trust /path/outside/repo/allowed_signers --verify-only
```

## 4. Caveats observed during M10/M11

- `docker compose config` fails without `.env` because `POSTGRES_PASSWORD` and
  `WE_SECRET_KEY` are required (`${VAR:?}`). This is intended. Run `scripts/init-env.sh`
  first, or pass throwaway values only for the config check.
- The TypeScript SDK live suites (`test/integration.test.ts`, `test/proxy-live.test.ts`)
  skip unless a server URL, ingest URL, token and route IDs are set, so `make test-js`
  does not exercise them. Run them against a live server.
- The release workflow (`.github/workflows/release.yml`) has never run because no tag has
  been pushed. The hosted native-install jobs, including the only Windows run, are
  unobserved.
- The Terraform provider in `integrations/terraform` was checked in M10 with a single local
  Terraform version; other Terraform versions are untested.
- Navigation conformance (M11_mcp_ui) ran in Chromium only; see T36 for other engines.
