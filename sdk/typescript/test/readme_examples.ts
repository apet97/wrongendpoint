// Type-checks the examples of README.md. This file is not executed.
import { WrongEndpoint, WrongEndpointError } from '../src/index.js';

export async function examples(eventId: string, id: string): Promise<void> {
  const we = new WrongEndpoint({ baseUrl: 'https://hooks.example.com', token: process.env.WRONGENDPOINT_TOKEN });
  const endpoint = await we.endpoints.create({ name: 'GitHub', verification: { provider: 'github' }, secret: process.env.GITHUB_WEBHOOK_SECRET });
  console.log(endpoint.url);
  for await (const event of we.events.iterate({ endpoint_id: endpoint.id })) {
    console.log(event.method, event.path, event.verification_status);
  }
  const plan = await we.replays.preview({ event_ids: [eventId] });
  console.log(plan);
  await we.replays.create({ event_ids: [eventId], note: 'after the fix in #412' }, { idempotencyKey: crypto.randomUUID() });
  const stop = new AbortController();
  for await (const message of we.events.stream({ endpointId: endpoint.id, signal: stop.signal })) {
    if (message.type === 'event') console.log('received', message.data.id);
  }
  try {
    await we.endpoints.get(id);
  } catch (err) {
    if (err instanceof WrongEndpointError) console.error(err.status, err.code, err.requestId, err.message);
  }
}
