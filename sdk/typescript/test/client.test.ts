import { describe, expect, it } from 'vitest';
import { ConnectionError, TimeoutError, WrongEndpoint, WrongEndpointError, paginate } from '../src/index.js';

type Handler = (url: URL, init: RequestInit) => Response | Promise<Response>;

function client(handler: Handler, options: Record<string, unknown> = {}) {
  const calls: Array<{ url: URL; init: RequestInit }> = [];
  const fetchImpl = (async (input: RequestInfo | URL, init: RequestInit = {}) => {
    const url = new URL(String(input));
    calls.push({ url, init });
    return handler(url, init);
  }) as typeof fetch;
  return { we: new WrongEndpoint({ baseUrl: 'https://we.test/', token: 'we_token', fetch: fetchImpl, ...options }), calls };
}

const json = (body: unknown, status = 200, headers: Record<string, string> = {}) =>
  new Response(JSON.stringify(body), { status, headers: { 'content-type': status >= 400 ? 'application/problem+json' : 'application/json', ...headers } });

describe('requests', () => {
  it('sends the token, encodes parameters and returns typed results', async () => {
    const { we, calls } = client(() => json({ items: [{ id: 'e1' }], has_more: false }));
    const page = await we.events.list({ endpoint_id: 'ep 1', limit: 10, q: 'a&b' });
    expect(page.items?.[0]?.id).toBe('e1');
    const { url, init } = calls[0]!;
    expect(url.href).toBe('https://we.test/api/v1/events?endpoint_id=ep+1&limit=10&q=a%26b');
    expect(new Headers(init.headers).get('authorization')).toBe('Bearer we_token');
    expect(init.method).toBe('GET');
    expect(init.redirect).toBe('error');
  });

  it('refuses offline preview on a server that only advertises the legacy mutation', async () => {
    const { we, calls } = client(() => json({
      paths: { '/mocks': { post: { parameters: [{ name: 'dry_run', in: 'query' }] } } },
    }));
    await expect(we.dryRun('mocks', { create: { name: 'preview' } })).rejects.toThrow(/no mutation sent/);
    expect(calls.map(({ init }) => init.method)).toEqual(['GET']);
  });

  it('uses approval-bound credentials when sending an independently approved write', async () => {
    const { we, calls } = client(() => json({ id: 'replay' }, 201));
    await we.replays.create({ event_ids: ['e'] }, { approvalNonce: 'single-use' });
    const headers = new Headers(calls[0]!.init.headers);
    expect(headers.get('Authorization')).toBe('WE-Approved we_token');
    expect(headers.get('X-WrongEndpoint-Approval')).toBe('single-use');
  });

  it('refuses to build a URL with a missing path parameter', async () => {
    const { we } = client(() => json({}));
    await expect(we.endpoints.get('')).rejects.toThrow(/missing path parameter/);
  });

  it('maps problem responses to WrongEndpointError', async () => {
    const { we } = client(() => json({ status: 404, code: 'not_found', title: 'Not Found', detail: 'The endpoint was not found.', request_id: 'req_1' }, 404));
    const err = await we.endpoints.get('0192').catch((e) => e);
    expect(err).toBeInstanceOf(WrongEndpointError);
    expect(err).toMatchObject({ status: 404, code: 'not_found', message: 'The endpoint was not found.', requestId: 'req_1' });
  });

  it('returns undefined for 204', async () => {
    const { we } = client(() => new Response(null, { status: 204 }));
    await expect(we.endpoints.delete('0192')).resolves.toBeUndefined();
  });
});

describe('retries', () => {
  it('retries GET after 503 and honors Retry-After', async () => {
    let n = 0;
    const { we, calls } = client(() => (++n < 3 ? json({ code: 'unavailable' }, 503, { 'retry-after': '0' }) : json({ id: 'ep' })));
    await expect(we.endpoints.get('ep')).resolves.toMatchObject({ id: 'ep' });
    expect(calls).toHaveLength(3);
  });

  it('gives up after maxRetries and surfaces the last error', async () => {
    const { we, calls } = client(() => json({ code: 'rate_limited', detail: 'slow down' }, 429, { 'retry-after': '0' }), { maxRetries: 1 });
    const err = await we.endpoints.get('ep').catch((e) => e);
    expect(err).toMatchObject({ status: 429, code: 'rate_limited', retryAfter: 0 });
    expect(calls).toHaveLength(2);
  });

  it('never retries a POST without an idempotency key', async () => {
    const { we, calls } = client(() => json({ code: 'unavailable' }, 503));
    await expect(we.replays.create({ event_ids: ['e'] })).rejects.toMatchObject({ status: 503 });
    expect(calls).toHaveLength(1);
  });

  it('retries a POST that carries an idempotency key, with the same key', async () => {
    let n = 0;
    const { we, calls } = client(() => (++n < 2 ? json({ code: 'unavailable' }, 502, { 'retry-after': '0' }) : json({ id: 'rp' }, 201)));
    await expect(we.replays.create({ event_ids: ['e'] }, { idempotencyKey: 'k-1' })).resolves.toMatchObject({ id: 'rp' });
    expect(calls.map((c) => new Headers(c.init.headers).get('idempotency-key'))).toEqual(['k-1', 'k-1']);
  });

  it('does not retry client errors', async () => {
    const { we, calls } = client(() => json({ code: 'validation_failed' }, 422));
    await expect(we.endpoints.list()).rejects.toMatchObject({ status: 422 });
    expect(calls).toHaveLength(1);
  });

  it('wraps network failures in ConnectionError after retrying', async () => {
    const { we, calls } = client(() => { throw new TypeError('fetch failed'); }, { maxRetries: 1 });
    await expect(we.endpoints.list()).rejects.toBeInstanceOf(ConnectionError);
    expect(calls).toHaveLength(2);
  });
});

describe('cancellation and timeouts', () => {
  const never: Handler = (_url, init) => new Promise((_, reject) => init.signal?.addEventListener('abort', () => reject(init.signal!.reason)));

  it('aborts with the caller signal and does not retry', async () => {
    const { we, calls } = client(never);
    const controller = new AbortController();
    const pending = we.events.list({}, { signal: controller.signal });
    controller.abort(new Error('user cancelled'));
    await expect(pending).rejects.toThrow('user cancelled');
    expect(calls).toHaveLength(1);
  });

  it('raises TimeoutError when an attempt exceeds timeoutMs', async () => {
    const { we } = client(never, { timeoutMs: 20, maxRetries: 0 });
    await expect(we.events.list()).rejects.toBeInstanceOf(TimeoutError);
  });
});

describe('pagination', () => {
  it('follows cursors until the last page', async () => {
    const pages: Record<string, unknown> = {
      '': { items: [{ id: '3' }, { id: '2' }], has_more: true, next_cursor: '2' },
      '2': { items: [{ id: '1' }], has_more: false },
    };
    const { we, calls } = client((url) => json(pages[url.searchParams.get('cursor') ?? '']));
    const ids: string[] = [];
    for await (const event of we.events.iterate({ endpoint_id: 'ep' })) ids.push(event.id);
    expect(ids).toEqual(['3', '2', '1']);
    expect(calls).toHaveLength(2);
    expect(calls[1]!.url.searchParams.get('endpoint_id')).toBe('ep');
  });

  it('stops fetching when the consumer stops', async () => {
    let fetched = 0;
    for await (const item of paginate(async () => { fetched++; return { items: [1, 2], has_more: true, next_cursor: 'c' }; })) {
      if (item === 2) break;
    }
    expect(fetched).toBe(1);
  });
});

import { compileExample, compileTimeoutMs } from './compile.js';

describe('contract binding', () => {
  it('rejects operations that are not in the OpenAPI document at compile time', () => {
    const diagnostics = compileExample([
      "import { WrongEndpoint } from '@wrongendpoint/sdk';",
      'const we = new WrongEndpoint();',
      "we.http.call('get', '/no-such-resource');",
      "we.http.call('delete', '/events');",
      'we.events.list({ nope: true });',
      "we.endpoints.create({ title: 'x' });",
      "we.http.call('get', '/events');",
      'we.events.list({ limit: 1 });',
      "we.endpoints.create({ name: 'x' });",
    ].join('\n'));
    expect(diagnostics.map(({ line, code }) => [line, code])).toEqual([[3, 2345], [4, 2345], [5, 2353], [6, 2353]]);
  }, compileTimeoutMs);
});
