# @wrongendpoint/sdk

TypeScript SDK for the WrongEndpoint API. It works in Node.js 20 or later and in browsers.
It has no runtime dependencies.

The types are generated from the OpenAPI document of the server (`api/openapi.yaml`). The
SDK cannot describe an operation that the server does not have.

## Install

The package is not published to a registry yet. Build it from this repository:

```sh
pnpm install
pnpm --filter @wrongendpoint/sdk build     # output: sdk/typescript/dist
```

## Use

```ts
import { WrongEndpoint, WrongEndpointError } from '@wrongendpoint/sdk';

const we = new WrongEndpoint({
  baseUrl: 'https://hooks.example.com',
  token: process.env.WRONGENDPOINT_TOKEN,
});

// Create an endpoint that verifies GitHub signatures.
const endpoint = await we.endpoints.create({
  name: 'GitHub',
  verification: { provider: 'github' },
  secret: process.env.GITHUB_WEBHOOK_SECRET,
});
console.log(endpoint.url);

// Read all events of the endpoint. The iterator follows the cursors.
for await (const event of we.events.iterate({ endpoint_id: endpoint.id })) {
  console.log(event.method, event.path, event.verification_status);
}
```

### Replay with a preview

```ts
const eventId = '01900000-0000-7000-8000-000000000001';
const plan = await we.replays.preview({ event_ids: [eventId] });
console.log(plan);

await we.replays.create(
  { event_ids: [eventId], note: 'after the fix in #412' },
  { idempotencyKey: crypto.randomUUID() },
);
```

### Live stream

```ts
const stop = new AbortController();
for await (const message of we.events.stream({ endpointId: endpoint.id, signal: stop.signal })) {
  if (message.type === 'event') console.log('received', message.data.id);
  if (message.type === 'resync') {
    // The stream skipped messages. Fetch the missed events with events.list({ after }).
  }
}
```

### Agents

```ts
const allowed = await we.permissions();
const context = await we.events.context(eventId);
const page = await we.selectFields('events', ['id', 'path']);
const checked = await we.dryRun('destinations', {create: {name: 'receiver', url: 'https://hooks.example.org/receive'}});
console.log(allowed.operation_ids, context.truncated, page.items?.[0]?.path, checked.outbound_policy);
```

Use `we.events.wait(after, seconds)` or `we.deliveries.wait(id, seconds)` instead of opening a live stream. `we.deliveries.diagnose(id)` returns evidence and suggested operation IDs. Dry runs check server support before they send the request.

### Errors

```ts
try {
  await we.endpoints.get(endpoint.id);
} catch (err) {
  if (err instanceof WrongEndpointError) {
    console.error(err.status, err.code, err.requestId, err.message);
  }
}
```

`WrongEndpointError` carries the HTTP status, the stable error `code`, the field errors
and the `requestId`, `hint` and `docsUrl`. `ConnectionError` and `TimeoutError` report transport failures.

## Behavior

| Topic | Behavior |
|---|---|
| Retries | After `429`, `502`, `503`, `504` and connection errors. Only `GET` requests and requests with an idempotency key are retried. Default: 2 retries |
| `Retry-After` | Honored |
| Timeout | 30 s for each attempt. Change it with `timeoutMs` |
| Cancellation | Pass an `AbortSignal` in the options of any call |
| Pagination | `list` returns one page. `iterate` returns an async iterator over all pages |
| Redaction | `events.get` returns the redacted form. `{ reveal: true }` needs the `events:reveal` scope and is audited |
| Low-level access | `we.http.call(method, path, init)` is typed for every operation of the API |

## Development

```sh
pnpm --filter @wrongendpoint/sdk generate    # regenerate types from api/openapi.yaml
pnpm --filter @wrongendpoint/sdk test        # unit tests
go test ./internal/integration -run TestTypeScriptSDK   # tests against a real server
```
