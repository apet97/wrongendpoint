# Contributing

Thank you for your interest. This guide shows how to build, test and change WrongEndpoint.

## Requirements

- Go 1.26 or later
- Node.js 22 or later and pnpm 11
- Docker (for PostgreSQL)
- Java 11 or later, only for `make tla`

## First build

```sh
make setup      # JavaScript dependencies and the Playwright browser
make db         # PostgreSQL 18 on 127.0.0.1:55440
make dev        # build and run the server on http://localhost:8480
```

Open `http://localhost:8480/setup`. The setup token is in `.env.dev`.

For work on the web application, run `make dev-web` in a second terminal. It starts Vite
with hot reload and sends API calls to the server on port 8480.

## Tests

| Command | What it runs | Needs |
|---|---|---|
| `make lint` | `gofmt`, `go vet`, TypeScript type check | |
| `make test` | Go unit and integration tests | `make db` |
| `make test-race` | The same with the race detector | `make db` |
| `make test-js` | SDK and web unit tests | |
| `make e2e` | Playwright end-to-end and accessibility tests | `make db` |
| `make e2e-all` | The same in Chromium, Firefox and WebKit | `make db`, `playwright install firefox webkit` |
| `make chaos` | Failure test. **Kills the development PostgreSQL container** | `make db` |
| `make fuzz` | Each fuzz target for 20 s | |
| `make tla` | TLC on the delivery model | Java |
| `make bench` | Load test. Writes `bench/results` | `make db` |
| `make verify` | Everything that CI runs | `make db` |

The integration tests create and drop their own databases. They do not touch the
development database.

## Rules for changes

1. **API changes.** The API is defined in Go (`internal/httpapi`, `pkg/api`). After a
   change, run `make openapi`. It regenerates `api/openapi.yaml` and the SDK types. A test
   fails if you forget.
2. **Database changes.** Add a new file in `internal/db/migrations`. Do not edit a
   migration that was released. Migrations are forward-only.
3. **Workspace isolation.** Every store method takes the workspace identifier. Every new
   tenant table needs a `workspace_id` column and composite foreign keys. Add the new
   operations to `TestWorkspaceIsolation`.
4. **Outbound requests.** Use `internal/outbound` for every request to a URL that a user
   defined. Do not use `http.DefaultClient`.
5. **Permissions.** Every API operation declares the role and the scope that it needs. A
   test fails if one does not.
6. **Delivery engine.** If you change a state transition, update `spec/tla/Delivery.tla`,
   run `make tla`, and run `make chaos`.
7. **Tests.** A fix needs a test that fails without it.
8. **User interface.** Check both themes, a narrow window and keyboard use. `make e2e`
   runs accessibility checks.

## Style

- Go: `gofmt`. Wrap errors with context. No global state except metrics.
- TypeScript: strict mode. No `any` in new code.
- CSS: use the tokens at the top of `web/src/styles.css`. Do not add colors in components.
- Documentation and user-interface text: short sentences, active voice, one term for one
  thing. Give the result first.

## Commits and pull requests

- One topic for each pull request.
- Describe what changed and why. Describe how you tested it.
- Run `make verify` before you open the pull request.

## License

By contributing, you agree that your contribution is licensed under the Apache License,
Version 2.0. See [LICENSE](LICENSE).
