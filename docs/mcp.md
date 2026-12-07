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
| `list_endpoints` | read | Lists webhook endpoints |
| `list_events` | read | Finds captured events by endpoint, text, verification state or time |
| `get_event` | read | Shows one event: headers, body, verification result, deliveries |
| `compare_events` | read | Shows the structural differences between two events |
| `list_templates` | read | Lists sample payloads |
| `list_deliveries` | read | Lists deliveries by status or destination |
| `get_delivery` | read | Shows one delivery with all attempts and a diagnosis |
| `list_destinations` | read | Lists destinations with their health |
| `get_mocks` | read | Lists mock endpoints and their rules |
| `list_tests` | read | Lists saved test cases |
| `get_overview` | read | Shows ingest, delivery and queue statistics |
| `create_endpoint` | write | Creates a webhook endpoint |
| `create_mock` | write | Creates a mock endpoint |
| `add_mock_rule` | write | Adds a rule to a mock endpoint |
| `send_test_event` | needs confirmation | Sends a synthetic request to one of your endpoints |
| `retry_delivery` | needs confirmation | Sends a dead or cancelled delivery again |
| `replay` | needs confirmation | Creates new deliveries for existing events |
| `run_tests` | needs confirmation | Runs saved test cases on the server |
| `get_permissions` | read | Lists effective role, scopes and operation IDs |
| `wait_for_event` | read | Waits up to 60 seconds for an event after an ID |
| `get_event_context` | read | Reads bounded, redacted event and delivery evidence |
| `diagnose_delivery` | read | Classifies a failure and suggests permitted operations |
| `export_configuration` | read | Reads a configuration export only if its end record is complete and its size is at most 512 KiB |
| `create_destination`, `update_destination` | write | Creates or changes a destination |
| `create_route`, `update_route` | write | Creates or changes a route |
| `create_test_case` | write | Saves a request as a test |

Every tool declares an output schema and returns structured content on success. Text clients receive the same JSON. `wrongendpoint://events/{id}` returns redacted event context. `wrongendpoint://deliveries/{id}` returns IDs, status and the attempt count. Both resource templates use the caller's workspace token.

## Confirmation

Each MCP write or send needs `confirm=true` and a single-use `approval_nonce`. Create an API token with **Require independent approval for writes** to enforce the same restriction when the token is used directly over REST or in a script. Existing ordinary tokens retain their scopes.

A different workspace administrator signs in, reads `GET /agent-approvals/revision`, reviews the concrete request and issues a grant with `POST /agent-approvals`. For example, to create one mock, provide the following fields using the intended token ID and the reviewed workspace revision.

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

Pass the returned nonce as `approval_nonce` to the tool. The grant expires after five minutes. The server checks the actor, exact path, JSON request including field order, workspace revision, and the approver's current authority. Run tests with explicit case IDs. Each test or replay delivery counts against the approved start budget. For bulk replay from a user session, approve the user's ID with `actor_kind=user` and supply the nonce in the replay dialog. For a CLI replay with a token, set `WRONGENDPOINT_APPROVAL_NONCE` for that command.

## Safety

- Events and delivery attempts are always redacted. The MCP server never asks for the
  original values, also when the token has the `events:reveal` scope.
- Captured payloads are text that a third party controls. They can contain instructions
  that try to mislead an assistant (prompt injection). Use a read-only token when the
  assistant reads untrusted payloads.
- The token is bound to one workspace. The assistant cannot reach other workspaces.
