# Command-line client

`wrongendpoint` is the command-line client. It uses the public REST API.

## Install

Build from this repository:

```sh
make build            # writes bin/wrongendpoint
```

The container image also contains the binary at `/usr/local/bin/wrongendpoint`.

## Authenticate

Create an API token in the application: Settings → API tokens. Then:

```sh
wrongendpoint login --url https://hooks.example.com
wrongendpoint whoami
```

The token is stored in the configuration file of your user, readable only by you.

For CI, set environment variables and do not log in:

```sh
export WRONGENDPOINT_URL=https://hooks.example.com
export WRONGENDPOINT_TOKEN=we_...
```

Use `--profile` to keep several installations or workspaces.

## Commands

| Command | Purpose |
|---|---|
| `login`, `logout`, `whoami`, `profiles` | Credentials and profiles |
| `endpoints` | Create, list, change and delete webhook endpoints |
| `events` | List, show, compare and delete events. Export as cURL. Save as a test |
| `listen` | Watch events live. Optionally forward them to a local service |
| `send` | Send a payload to an endpoint, optionally signed |
| `sign` | Compute HMAC signature headers on your machine. Square and Twilio use `--notification-url`; Twilio also accepts `--content-type`. Discord and SendGrid are verification only. See [provider formats](signature-providers.md). |
| `templates` | Show sample payloads |
| `destinations`, `routes` | Manage forwarding |
| `deliveries` | List, show, retry and cancel deliveries |
| `replay` | Replay events or deliveries as new deliveries |
| `mocks` | Manage mock endpoints |
| `test` | List and run saved tests |
| `export` | Write a workspace export to standard output and verify its end record |
| `permissions` | Show the role, scopes and permitted operation IDs |
| `explain <delivery-id>` | Show failure evidence and permitted next actions |
| `wait event`, `wait delivery <id>` | Wait for a matching event or final delivery |
| `status` | Show ingest, delivery and queue statistics |
| `mcp` | Run the MCP server. See [mcp.md](mcp.md) |
| `completion` | Print a shell completion script |

Use `--help` for command options. Use `-o json` for machine-readable output. An event body uses base64 in this mode. A completion script is returned in `text`. Streaming commands keep their framing: exports and live events use NDJSON, and MCP uses its standard protocol.

## Forward webhooks to your machine

```sh
wrongendpoint listen "Stripe test" --forward-to http://localhost:3000/webhooks/stripe
```

- Your machine opens an outbound connection. No inbound port is needed.
- Each event is sent to the local URL with its original method, headers and body bytes.
  Signature verification in your application works as in production.
- The target must be a loopback address. `--allow-private-network` also allows private
  addresses. Redirects are not followed.
- After a connection loss, the client fetches the events that it missed.
- The token needs the `events:read` scope. To forward credential headers such as
  `Authorization`, the original values of credential-like query parameters, and the
  original body bytes, it also needs `events:reveal`. Without it, an event whose body the
  endpoint redacts, or whose body is binary or longer than 1 MiB, is not forwarded.
  The listener omits masked headers and query parameters and prints one notice to standard error.

## Export a workspace

Use an administrator token with `workspace:admin`. Event exports include original headers and body bytes. Store the output as sensitive data.

```sh
wrongendpoint export --type events > events.ndjson
```

The last NDJSON record must have `kind: "end"`, `complete: true`, and a `count` equal to the number of data records. An empty export has count zero. A store error produces an `error` record and an incomplete end record if the connection still works. Discard the file if the command exits with an error. A successful count confirms stream completion, not a database snapshot.

## Replay

```sh
wrongendpoint replay --event <event-id> --preview
wrongendpoint replay --event <event-id> --to staging --header 'X-Debug: 1'
wrongendpoint replay --delivery <delivery-id>
```

A replay creates new deliveries. It never changes the stored event. A replay that creates
more than 25 deliveries needs `--yes`.

## Tests in CI

```sh
wrongendpoint test run --all --format junit > wrongendpoint.xml
```

Run saved requests against a service on the CI machine:

```sh
wrongendpoint test run --all --target-url http://localhost:3000/webhooks --secret "$WEBHOOK_SECRET"
```

Formats: `text`, `json`, `junit`. The exit code is 1 when a test fails.

A test case runs on this machine only when the
token has the member role and the `events:reveal` scope: the CLI fetches the original
request with `reveal=true`, which is audited. Without the scope the command stops with a
usage error that names the missing scope.

## Wait for an event or delivery

```sh
wrongendpoint permissions -o json
wrongendpoint wait event --after "$EVENT_ID" --seconds 20 -o json
wrongendpoint wait delivery "$DELIVERY_ID" --seconds 60 -o json
wrongendpoint explain "$DELIVERY_ID" -o json
```

A wait timeout is not a delivery failure. If the delivery is not final, the command prints its current state and exits with code 6. A final state can be `succeeded`, `dead` or `cancelled`.

## Exit codes

| Code | Meaning |
|---|---|
| 0 | Success |
| 1 | Failure, including failed tests |
| 2 | Usage error |
| 3 | Authentication or permission error |
| 4 | Not found |
| 5 | Server unavailable |
| 6 | Wait expired before a matching event or final delivery |

## Shell completion

```sh
wrongendpoint completion zsh > "${fpath[1]}/_wrongendpoint"     # zsh
wrongendpoint completion bash > /etc/bash_completion.d/wrongendpoint
wrongendpoint completion fish > ~/.config/fish/completions/wrongendpoint.fish
```
