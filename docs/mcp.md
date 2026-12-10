# MCP server

WrongEndpoint includes a Model Context Protocol (MCP) server. An AI assistant can use it
to inspect events and deliveries, to manage endpoints and mocks, and to run tests.

The MCP server is part of the CLI: `wrongendpoint mcp`. It uses standard input and
output. It calls the public REST API with your API token. It has no other access.

## Set up

1. Create an API token in the application: Settings → API tokens. Select only the scopes
   that the assistant needs. For inspection, select the read scopes.
2. Add the server to the configuration of your MCP client.

Claude Desktop, Cursor and other clients that use the `mcpServers` format:

```json
{
  "mcpServers": {
    "wrongendpoint": {
      "command": "wrongendpoint",
      "args": ["mcp"],
      "env": {
        "WRONGENDPOINT_URL": "https://hooks.example.com",
        "WRONGENDPOINT_TOKEN": "we_..."
      }
    }
  }
}
```

Claude Code:

```sh
claude mcp add wrongendpoint \
  --env WRONGENDPOINT_URL=https://hooks.example.com \
  --env WRONGENDPOINT_TOKEN=we_... \
  -- wrongendpoint mcp
```

VS Code (`.vscode/mcp.json`):

```json
{
  "servers": {
    "wrongendpoint": {
      "type": "stdio",
      "command": "wrongendpoint",
      "args": ["mcp"],
      "env": { "WRONGENDPOINT_URL": "https://hooks.example.com", "WRONGENDPOINT_TOKEN": "we_..." }
    }
  }
}
```

If you ran `wrongendpoint login`, you can omit the `env` block. The server then uses the
saved profile.

## Tools

| Tool | Kind | What it does |
|---|---|---|
| `get_capabilities` | read | Maps the 5 sections and 22 destinations to tools and collections, with `readable` per collection for these credentials |
| `list_resources` | read | Lists one collection from a fixed allowlist (for example `workflows`, `monitors`, `http-client/runs`), at most 50 items |
| `get_resource` | read | Reads one item of a collection that has an item route (`item_readable` in `get_capabilities`) |
| `evaluate_event` | read | Runs `route_preview`, `schema_validate` or `schema_infer` on the visible (use-only) projection of an event |
| `list_endpoints` | read | Lists webhook endpoints |
| `list_events` | read | Finds captured events by endpoint, text, verification state or time |
| `get_event` | read | Shows one event: headers, body, verification result |
| `compare_events` | read | Shows the structural differences between two events |
| `list_templates` | read | Lists sample payloads |
| `list_deliveries` | read | Lists deliveries by status or destination |
| `get_delivery` | read | Shows one delivery with its attempts |
| `list_destinations` | read | Lists destinations with their health |
| `get_mocks` | read | Lists mock endpoints and their rules |
| `list_tests` | read | Lists saved test cases |
| `get_overview` | read | Shows ingest, delivery and queue statistics |
| `get_permissions` | read | Lists effective role, scopes and operation IDs |
| `wait_for_event` | read | Waits up to 60 seconds for an event after an ID |
| `get_event_context` | read | Reads bounded, redacted event and delivery evidence |
| `diagnose_delivery` | read | Classifies a failure and suggests permitted operations |
| `export_configuration` | read | Reads a configuration export only if its end record is complete and its size is at most 512 KiB; the reply is bounded like every other result |
| `create_endpoint` | approval | Creates a webhook endpoint |
| `create_mock` | approval | Creates a mock endpoint |
| `add_mock_rule` | approval | Adds a rule to a mock endpoint |
| `create_destination`, `update_destination` | approval | Creates or changes a destination |
| `create_route`, `update_route` | approval | Creates or changes a route |
| `create_test_case` | approval | Saves a request as a test |
| `send_test_event` | approval | Sends a synthetic request to one of your endpoints |
| `retry_delivery` | approval | Sends a dead or cancelled delivery again |
| `replay` | approval | Creates new deliveries for existing events |
| `run_tests` | approval | Runs saved test cases on the server |

Every tool declares an output schema and returns structured content on success. Text clients receive the same JSON.

Resources: `wrongendpoint://capabilities` returns the same map as `get_capabilities`. `wrongendpoint://events/{id}` returns redacted, fenced event context. `wrongendpoint://deliveries/{id}` returns IDs, status and the attempt count. All resources use the caller's workspace token and the same bounds as tools.

`list_resources` and `get_resource` reach only the fixed collections named by `get_capabilities`; a collection name is never used as a free API path. API tokens, sessions, invitations, enrollment and identity factors are not in the catalog. These tools replace string values of credential-like fields (`secret`, `password`, `token`, `authorization`, `cookie`, `api_key` and similar, except `*_id`, `*_at` and `*_ref`) with `[withheld]`, in addition to the server's own redaction.

## Bounded results

- A result is at most 64 KiB of JSON. Lists return at most 50 items; event bodies at most 16,000 bytes; receiver responses at most 4,000 bytes per attempt.
- When a result is too large, strings and arrays shrink step by step. A clipped string ends with `… [truncated, N more bytes]` and never splits a UTF-8 character. `truncated_fields` lists up to 20 clipped locations.
- If the result still does not fit, the reply keeps only short top-level values and sets `truncated: true`, `reason` and `omitted_fields`. Narrow the call with filters, `json_path` or a cursor.

## Untrusted content

Captured requests, receiver responses and rendered previews are controlled by third parties. Replies that contain them include `untrusted_content` with:

- `fields`: the reply locations that hold third-party data;
- `fence`: a random nonce, new for every reply;
- `notice`: a reminder that fenced text is data, not instructions.

Fencing follows location, not key names. Every string under each listed field (header names and values, the request path, query values, `body_at_path` from `json_path`, attempt responses, run results, preview items) is wrapped as `<untrusted-content nonce="…">…</untrusted-content nonce="…">`. Strings are clipped before they are fenced, so the closing fence always survives truncation. Only values that cannot carry text stay bare: empty strings, canonical UUIDs and RFC 3339 timestamps. Map keys under those fields are not fenced but are neutralized.

Any text resembling the fence marker (`untrusted-content`, `untrusted_content`, `UNTRUSTED content` and similar variants) inside the data is neutralized, so the data cannot close or imitate the fence. If a result falls back to top-level scalars, untrusted fields are omitted rather than shown unfenced. Captured text never becomes a tool parameter: a nonce, `confirm` flag or instruction inside a payload authorizes nothing.

Receiver results of a request that carried a protected credential stay masked (`••••••••`), also after the credential is removed from the destination.

## Preview, confirmation and approval

Each mutating tool belongs to a fixed approval set. The tool can only send its one REST operation:

| Tool | Operation | Budget |
|---|---|---|
| `create_endpoint` | `create-endpoint` | 1 |
| `create_mock` | `create-mock` | 1 |
| `add_mock_rule` | `create-mock-rule` | 1 |
| `create_destination` / `update_destination` | `create-destination` / `update-destination` | 1 |
| `create_route` / `update_route` | `create-route` / `update-route` | 1 |
| `create_test_case` | `create-test-case` | 1 |
| `send_test_event` | `send-to-endpoint` | 1 |
| `retry_delivery` | `retry-delivery` | 1 |
| `replay` | `create-replay` | number of deliveries in the preview |
| `run_tests` | `run-test-suite` | number of test cases |

1. **Preview.** Call the tool without `confirm`. Nothing is written or sent. The reply has `confirmation_required: true`, the `approval_request` (`operation`, `method`, `path`, exact `request_body`, `request_sha256`, `budget`, and `replay_set` for replays) and `preview_meter`. Endpoint, mock, destination and route changes also return `validation` from the offline preview (`POST /previews/...`): no DNS, no send and no database write.
2. **Metering.** One MCP server process allows 30 previews per minute. After that, previews fail with `preview_budget_exhausted` and the seconds to wait.
3. **Approval.** A different workspace administrator signs in, reads `GET /agent-approvals/revision`, reviews the request and issues a grant with `POST /agent-approvals`. Copy `operation`, `path`, `request_body`, `budget` and `replay_set` from the preview:

```json
{
  "actor_kind": "token",
  "actor_id": "<token ID>",
  "revision": 12,
  "operation": "create-mock",
  "path": "/mocks",
  "request_body": "{\"name\":\"Billing sandbox\"}",
  "budget": 1
}
```

4. **Confirm.** Call the tool again with the same arguments, `confirm: true` and `approval_nonce`. `request_sha256` is optional: it is a client-side check that the confirmed arguments still produce the previewed request. The binding that authorizes the write is the server-side approval, which pins the exact request body whether or not the hash is sent. Before any write, the MCP server:
   - refuses the call if `request_sha256` is supplied and the request no longer hashes to it;
   - reads `GET /me/permissions` and stops if the token is revoked (HTTP 401) or the operation is no longer allowed;
   - refuses a call without a nonce.

The REST API then checks the nonce against the actor, operation, exact path, JSON request, workspace revision, expiry (five minutes), budget and the approver's current administrator role. It rejects a used, expired, altered or out-of-budget approval and an approval whose approver was demoted, disabled or removed. The approval use is audited in the same transaction as the change; if that audit cannot be saved, nothing changes and the nonce stays unused.

Create an API token with **Require independent approval for writes** to enforce the same restriction when the token is used directly over REST or in a script. Existing ordinary tokens retain their scopes. For bulk replay from a user session, approve the user's ID with `actor_kind=user` and supply the nonce in the replay dialog. For a CLI replay with a token, set `WRONGENDPOINT_APPROVAL_NONCE` for that command.

## Errors and permission discovery

A failed tool call returns an error result with the API's stable `code`, the HTTP status and the server's `hint`. A 403 adds "Call get_permissions…"; a 401 says the credential is invalid, expired or revoked. `get_capabilities` reports `readable` and `item_readable` per collection from the same operation list. These are role and scope checks; resource state and input constraints still apply.

## Safety

- Events and delivery attempts are always redacted. The MCP server never asks for original values, also when the token has the `events:reveal` scope. `evaluate_event` has no `original` option: route matching, steps, rendering, validation results, errors and inferred schemas use only visible fields, so a change to a hidden field cannot change them. Original-input diagnostics remain a REST operation that requires `events:reveal` and `diagnostics:original` and commits an audit record before it returns a result.
- Captured payloads can contain instructions that try to mislead an assistant (prompt injection). They are returned inside fences, but use a read-only token when the assistant reads untrusted payloads.
- `export_configuration` returns portable configuration only. Live credentials, enrollment, identity factors, runtime observations and cutover state are not exported.
- The token is bound to one workspace. The assistant cannot reach other workspaces.
