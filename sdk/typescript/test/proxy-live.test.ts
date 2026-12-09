import { describe, expect, expectTypeOf, it } from 'vitest';
import type { operations } from '../src/generated/openapi.js';
import { WrongEndpoint } from '../src/index.js';

const baseUrl = process.env.WRONGENDPOINT_TEST_URL;
const ingestBaseUrl = process.env.WRONGENDPOINT_TEST_INGEST_URL;
const token = process.env.WRONGENDPOINT_TEST_TOKEN;
const routeId = process.env.WRONGENDPOINT_TEST_PROXY_ROUTE;
const getRouteId = process.env.WRONGENDPOINT_TEST_PROXY_GET;
const headRouteId = process.env.WRONGENDPOINT_TEST_PROXY_HEAD;

describe.skipIf(!baseUrl || !ingestBaseUrl || !token || !routeId || !getRouteId || !headRouteId)('recording proxy across origins', () => {
  it('returns binary and non-2xx responses with the durable operation header', async () => {
    const we = new WrongEndpoint({ baseUrl, ingestBaseUrl, token });
    const saved = await we.http.call('get', '/proxy/routes/{id}', { path: { id: routeId! } });
    if (saved.method !== 'POST') throw new Error('Expected the POST proxy route');
    const route = { ...saved, method: saved.method };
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

    const jsonOptions = { idempotencyKey: 'sdk-proxy-upstream-json', raw: true, headers: { 'X-Test-Response': 'json' } };
    const upstream = await we.proxy.forward(route, jsonOptions);
    expect(upstream.response.status).toBe(202);
    expect(await upstream.response.json()).toEqual(['receiver', 42]);
    const jsonReceipt = await we.proxy.forward(route, jsonOptions);
    expect(jsonReceipt.response.status).toBe(202);
    expect(await jsonReceipt.response.json()).toEqual({ operation_id: upstream.operationId });

    const spec = await (await fetch(baseUrl + '/api/v1/openapi.json')).json();
    const operation = spec.paths['/proxy/{id}/forward'].post;
    expect(operation.servers[0].variables.ingestOrigin.default).toBe(ingestBaseUrl);
    expect(operation.responses['202'].content).toHaveProperty(['text/plain']);
    expectTypeOf<operations['forward-proxy-post']['responses'][202]['content']['application/json']>().toBeUnknown();
    const jsonSchema = operation.responses['202'].content['application/json'].schema;
    expect(jsonSchema).not.toHaveProperty('$ref');
    expect(jsonSchema).not.toHaveProperty('type');
    expect(spec.paths['/proxy/{id}/forward'].get).not.toHaveProperty('requestBody');
    expect(spec.paths['/proxy/{id}/forward'].head).not.toHaveProperty('requestBody');

    await expect(we.proxy.forward({ ...route, url: route.url.replace(ingestBaseUrl!, baseUrl!) }, options))
      .rejects.toThrow('trusted ingest origin');
  });

  it.each([['GET', getRouteId], ['HEAD', headRouteId]] as const)('forwards a bodyless %s route', async (method, id) => {
    const we = new WrongEndpoint({ baseUrl, ingestBaseUrl, token });
    const saved = await we.http.call('get', '/proxy/routes/{id}', { path: { id: id! } });
    expect(saved.method).toBe(method);
    const route = { ...saved, method };
    const options = { idempotencyKey: `sdk-proxy-${method}`, raw: true };
    // @ts-expect-error The typed method disallows body bytes on GET and HEAD.
    await expect(we.proxy.forward(route, { ...options, body: Uint8Array.of(1) })).rejects.toThrow('must have an empty body');
    const result = await we.proxy.forward(route, options);
    expect(result.response.status).toBe(204);
    expect(result.response.headers.get('X-Receiver-Result')).toBe(method);
    expect(result.operationId).toMatch(/^[a-f0-9-]{36}$/);
  });
});
