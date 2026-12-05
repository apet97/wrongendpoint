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
| `run_tests` | needs confirmation in some cases | Runs saved test cases on the server |

## Confirmation

Four tools can cause requests to other systems. They need the argument `confirm=true`.

- Without `confirm`, the tool does nothing. It returns a description of what would happen
  and tells the assistant to ask you.
- `send_test_event` needs confirmation only when the endpoint has enabled routes, because
  then the event is forwarded.
- `replay` without `confirm` returns the same preview as the API.
- `run_tests` needs confirmation when a selected test targets a destination or an
  endpoint with routes. Tests against mocks run without confirmation.

This is a guard against mistakes. It is not a security boundary: an assistant can set
`confirm=true` by itself. The security boundary is the token. A token without the
`replays:write` and `deliveries:write` scopes cannot replay or retry.

## Safety

- Events and delivery attempts are always redacted. The MCP server never asks for the
  original values, also when the token has the `events:reveal` scope.
- Captured payloads are text that a third party controls. They can contain instructions
  that try to mislead an assistant (prompt injection). Use a read-only token when the
  assistant reads untrusted payloads.
- The token is bound to one workspace. The assistant cannot reach other workspaces.
