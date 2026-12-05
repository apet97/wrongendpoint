# Security review

**External audit: not done.** These are local tool results, not a penetration test or a guarantee that no vulnerability exists. The application and all data used for testing were local synthetic fixtures. No package, image or release was published.

| Tool | Scope | Result |
|---|---|---|
| govulncheck v1.10.0 | `govulncheck ./...`, Go 1.26.11 | No reachable known vulnerabilities reported, before or after the changes |
| gosec v2.30.0 | `gosec -fmt=json -out=report.json ./...` | 98 findings in the first pass (81 Go files, zero Go loading errors). Final scan: 82 files, 92 findings, zero loading errors. The ledger records both passes. See the dispositions below. |
| Semgrep 1.157.0 | `semgrep scan --metrics=off --timeout=60 --config=p/golang --config=p/react --config=p/secrets .` | 247 registry rules; 240 scanned files; 9 findings, 0 scan errors. An intermediate scan reported the same local benchmark DSN at two chaos connection sites; the final scan reported one of them. An earlier pass had two timeouts and one partially parsed JSX literal. The repeat used a longer timeout and an equivalent JSX string expression. |
| Trivy 0.73.0 | `trivy image --scanners vuln` on the locally built runtime image | 4 fixed-version advisories in the Debian 12 base. With the same vulnerability database the Debian 13 nonroot image had none. Both Go binaries had none in both scans. |
| OWASP ZAP 2.17.1 baseline | Anonymous passive scan and one-minute spider against the locally bound server, using its own `wrongendpoint-zap-*` Docker container | Initially 5 warning categories, 0 failures, 63 passes. Repeat: 2 informational categories, 0 failures, 66 passes. The machine-readable report splits the cache and cross-origin alerts into subtypes. No active scanner ran. |

The [per-finding ledger](security-findings.json) gives the file and line for every static-analysis hit, or the advisory/alert ID for image and HTTP findings. It lists the disposition and reason for each row. The initial source scan used the Phase 3 working tree based on `978eb46`; line numbers are scanner locations, not permanent source links. It excludes raw code excerpts, URLs from captured requests and HTTP credentials. The scan scope does not include generated code excluded by the tools, external identity providers or a deployed reverse proxy.

## Corrections

- The trusted API and UI now set `Cross-Origin-Embedder-Policy: require-corp`, `Cross-Origin-Resource-Policy: same-origin` and a permissions policy that denies camera, microphone and geolocation. The CSP permits same-origin style sheets, not inline style sources. These headers do not change the response contract for incoming webhook and mock traffic. `TestTrustedPageIsolationHeaders` failed on the parent for the absent headers and the inline CSP allowance. The browser suite still exercises the rendered UI.
- Password verification checks the lengths of the stored salt and digest, bounds the encoded record, and rejects invalid Argon2 work parameters before calling the hash function. It uses the generated digest size rather than narrowing an untrusted length. `TestPasswordOnlyAcceptsFullLengthDigest` failed on the parent, which accepted a truncated-format digest. The original valid-password tests still pass.
- Validate the configured pool size before converting to pgx's signed 32-bit field. `TestPoolSizeMustFitPostgresPoolType` failed on the parent for zero and for 2147483648. Credentials and configuration used for these checks are synthetic.
- Manual review found that saved test-case creation and configuration export did not always mask the body. The display filter now covers these representations and uses the source policy for captured requests with another target. A missing policy fails closed. `TestSavedRequestDisplayIsConsistentAcrossResponses` failed on `978eb46`.
- The failure harness now reports its existing private, uniquely named temporary log rather than copying it to a predictable world-readable file. The loopback test sink has request and idle deadlines. Gosec no longer reports the corresponding path/write/deadline findings. Regular chaos rejects any container name other than `wrongendpoint-dev-pg` before connecting. It verifies the loopback host and container port before resetting its database. `TestOrdinaryChaosRequiresLocalDatabaseBeforePortLookup` and `TestChaosRejectsOtherContainerBeforeConnecting` distinguish this guard from a database connection failure.
- Changed the runtime to `gcr.io/distroless/static-debian13:nonroot` at multi-architecture manifest `sha256:8ce6dd87e9823c5b48dcfb2c8604714ccb351ce59607327bcc4957448da279b5`. The previous image included `ca-certificates` and `tzdata` versions with newer fixed versions. The ledger lists all four advisories. The image continues to run without a shell or a root account.

## Boundaries

Retries and synthetic fault selection use non-cryptographic randomness. Secret generation does not. The legacy HMAC-SHA1 option is not used for password storage or as the default signature algorithm. The local benchmark reads its own synthetic database credentials and launches operator-selected processes. These paths are not API inputs. HTTP response and shutdown cleanup errors are not proof of delivery; the NDJSON export has its own completion check.

ZAP's remaining informational findings describe the SPA and public cacheable content. API responses are `no-store`. An authenticated user, a different base image, new advisories, or different rules may produce different results. Re-run the tools when those inputs change.
