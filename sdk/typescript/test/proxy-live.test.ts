import { describe, expect, it } from 'vitest';
import { WrongEndpoint } from '../src/index.js';

const baseUrl = process.env.WRONGENDPOINT_TEST_URL;
const ingestBaseUrl = process.env.WRONGENDPOINT_TEST_INGEST_URL;
const token = process.env.WRONGENDPOINT_TEST_TOKEN;
const routeId = process.env.WRONGENDPOINT_TEST_PROXY_ROUTE;

describe.skipIf(!baseUrl || !ingestBaseUrl || !token || !routeId)('recording proxy across origins', () => {
  it('returns binary and non-2xx responses with the durable operation header', async () => {
    const we = new WrongEndpoint({ baseUrl, ingestBaseUrl, token });
    const route = await we.http.call('get', '/proxy/routes/{id}', { path: { id: routeId! } });
    expect(new URL(route.url).origin).toBe(ingestBaseUrl);
    expect(new URL(route.url).origin).not.toBe(baseUrl);

    const bytes = Uint8Array.of(0, 255, 192, 31);
    const options = { body: bytes, idempotencyKey: 'sdk-proxy-raw', raw: true, mutate: true, mirror: true };
    const first = await we.proxy.forward(route, options);
    expect(first.response.status).toBe(418);
    expect(first.response.headers.get('X-Receiver-Result')).toBe('binary');
    expect(new Uint8Array(await first.response.arrayBuffer())).toEqual(bytes);
    expect(first.operationId).toMatch(/^[a-f0-9-]{36}$/);

    const receipt = await we.http.call('get', '/proxy/exchanges/{id}', {path:{id:first.operationId!}});
    expect(receipt.shadow_state).toBe('reserved');
    const repeated = await we.proxy.forward(route, options);
    expect(repeated.response.status).toBe(202);
    expect(repeated.response.headers.get('content-type')).toContain('application/json');
    expect(repeated.operationId).toBe(first.operationId);
    expect(await repeated.response.json()).toEqual({ operation_id: first.operationId });

    const limited = await we.proxy.forward(route, { body: bytes, idempotencyKey: 'sdk-proxy-accept' });
    expect(limited.response.status).toBe(202);
    expect(limited.response.headers.get('content-type')).toContain('text/plain');
    expect(await limited.response.text()).toBe('Proxy request recorded.\n');

    const spec = await (await fetch(baseUrl + '/api/v1/openapi.json')).json();
    const operation = spec.paths['/proxy/{id}/forward'].post;
    expect(operation.servers[0].variables.ingestOrigin.default).toBe(ingestBaseUrl);
    expect(operation.responses['202'].content).toHaveProperty(['text/plain']);
    expect(operation.responses['202'].content).toHaveProperty(['application/json']);

    await expect(we.proxy.forward({ ...route, url: route.url.replace(ingestBaseUrl!, baseUrl!) }, options))
      .rejects.toThrow('trusted ingest origin');
  });
});
