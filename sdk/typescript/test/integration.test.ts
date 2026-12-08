import { describe, expect, it } from 'vitest';
import { WrongEndpoint, WrongEndpointError } from '../src/index.js';

const baseUrl = process.env.WRONGENDPOINT_TEST_URL;
const token = process.env.WRONGENDPOINT_TEST_TOKEN;

describe.skipIf(!baseUrl || !token)('against a live server', () => {
  const we = new WrongEndpoint({ baseUrl, token });

  it('covers the capture, inspect, replay and mock workflow', async () => {
    const instance = await we.instance();
    expect(instance.version).toBeTruthy();

    const endpoint = await we.endpoints.create({
      name: `sdk ${Date.now()}`, verification: { provider: 'github' },
      secret: 'sdk-secret', secret_use_class: 'test_signing',
    }, { idempotencyKey: `sdk-${Date.now()}` });
    expect(endpoint.url).toContain('/in/');

    const sent = await we.endpoints.send(endpoint.id, { body: '{"zen":"sdk"}', headers: [{ name: 'X-GitHub-Event', value: 'ping' }], signing: { provider: 'none', use_endpoint_policy: true } });
    expect(sent.verification_status).toBe('valid');
    await we.endpoints.send(endpoint.id, { body: '{"zen":"second","extra":1}' });

    const events = [];
    for await (const event of we.events.iterate({ endpoint_id: endpoint.id, limit: 1 })) events.push(event);
    expect(events).toHaveLength(2);
    expect(events[0]!.id > events[1]!.id).toBe(true);

    expect(await we.agentGuide()).toContain('get-event-context');
    expect((await we.compactSpec()).paths['/me/permissions']?.get?.operationId).toBe('get-permissions');
    expect((await we.permissions()).operation_ids).toContain('get-event-context');
    expect((await we.events.context(sent.event_id)).verification_status).toBe('valid');
    expect((await we.events.wait(events[1]!.id, 1)).items?.[0]?.id).toBe(events[0]!.id);
    const sparse = await we.selectFields('events', ['id'], {endpoint_id: endpoint.id});
    expect(sparse.items?.[0]).toEqual({id: events[0]!.id});
    const report = await we.dryRun('endpoints', {id: endpoint.id, update: {name:'not saved'}});
    expect(report.valid).toBe(true);
    expect((await we.endpoints.get(endpoint.id)).name).toBe(endpoint.name);
    const detail = await we.events.get(sent.event_id);
    expect(detail.body.data).toBe('{"zen":"sdk"}');
    expect(detail.verification?.status).toBe('valid');
    const bytes = await we.events.body(sent.event_id);
    expect(new TextDecoder().decode(bytes)).toBe('{"zen":"sdk"}');

    const diff = await we.events.compare(events[1]!.id, events[0]!.id);
    expect(diff.body_kind).toBe('json');
    expect(diff.body?.map((d) => d.path)).toContain('$.extra');

    const mock = await we.mocks.create({ name: `sdk mock ${Date.now()}` });
    await we.mocks.addRule(mock.id, { method: 'GET', path: '/users/{id}', responses: [{ status: 200, template: true, json: { id: '{{ params.id }}' } }] });
    const response = await fetch(`${mock.url}/users/42`);
    expect(await response.json()).toEqual({ id: '42' });
    const verified = await we.mocks.verify(mock.id, { method: 'GET', path: '/users/{id}', exactly: 1 });
    expect(verified.passed).toBe(true);

    const destination = await we.destinations.create({ name: `sdk dest ${Date.now()}`, url: `${mock.url}/users/replayed` });
    const preview = await we.replays.preview({ event_ids: [sent.event_id], target: 'destination', destination_id: destination.id });
    expect(preview.delivery_count).toBe(1);
    const replay = await we.replays.create({ event_ids: [sent.event_id], target: 'destination', destination_id: destination.id });
    let status = 'pending';
    for (let i = 0; i < 100 && status !== 'dead' && status !== 'succeeded'; i++) {
      await new Promise((r) => setTimeout(r, 100));
      const page = await we.deliveries.list({ replay_id: replay.id });
      status = page.items?.[0]?.status ?? 'pending';
    }
    expect(status).toBe('dead');
    const [delivery] = (await we.deliveries.list({ replay_id: replay.id })).items ?? [];
    expect((await we.deliveries.wait(delivery!.id, 1)).status).toBe('dead');
    expect((await we.deliveries.diagnose(delivery!.id)).classification).toBe('payload_rejected');
    const full = await we.deliveries.get(delivery!.id);
    expect(full.attempts?.[0]?.response_status).toBe(404);

    const testCase = await we.events.toTestCase(sent.event_id, { name: 'sdk regression' });
    const run = await we.tests.run(testCase.id);
    expect(run).toMatchObject({ status: 'passed' });

    await we.mocks.delete(mock.id);
    await we.endpoints.update(endpoint.id, { archived: true });
  });

  it('reports API errors with code, status and request id', async () => {
    const err = await we.events.get('01900000-0000-7000-8000-000000000000').catch((e) => e);
    expect(err).toBeInstanceOf(WrongEndpointError);
    expect(err.status).toBe(404);
    expect(err.code).toBe('not_found');
    expect(err.requestId).toMatch(/^req_/);

    const invalid = await we.endpoints.create({ name: '' }).catch((e) => e);
    expect(invalid.status).toBe(422);
    expect(invalid.errors.length).toBeGreaterThan(0);

    const unauthorized = await new WrongEndpoint({ baseUrl, token: 'we_invalid' }).endpoints.list().catch((e) => e);
    expect(unauthorized.status).toBe(401);
  });

  it('streams live events', async () => {
    const endpoint = await we.endpoints.create({ name: `sdk stream ${Date.now()}` });
    const controller = new AbortController();
    const received: string[] = [];
    const reading = (async () => {
      try {
        for await (const message of we.events.stream({ endpointId: endpoint.id, types: ['event'], signal: controller.signal })) {
          if (message.type === 'event') {
            received.push(message.data.path);
            controller.abort();
          }
        }
      } catch {
      }
    })();
    await new Promise((r) => setTimeout(r, 300));
    await fetch(`${endpoint.url}/live-path`, { method: 'POST', body: '{}' });
    await Promise.race([reading, new Promise((r) => setTimeout(r, 5000))]);
    controller.abort();
    expect(received).toEqual(['/live-path']);
  });
});
