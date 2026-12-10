import { expect, test } from './test';

test('data origin credential boundary for an authenticated browser', async ({ page, context, baseURL }) => {
  const api = context.request;
  const instance = await (await api.get('/api/v1/instance')).json();
  const account = { email: 'owner@example.com', password: 'correct horse battery staple' };
  const login = instance.setup_required
    ? await api.post('/api/v1/auth/setup', { data: { ...account, name: 'Owner', workspace_name: 'Fixture', setup_token: process.env.WE_SETUP_TOKEN } })
    : await api.post('/api/v1/auth/login', { data: account });
  expect(login.status()).toBe(200);
  const me = await login.json();
  const headers = { 'X-Wrongendpoint-Workspace': me.workspaces[0].id };
  const created = await api.post('/api/v1/endpoints', { headers, data: { name: 'Browser credential boundary' } });
  expect(created.status()).toBe(201);
  const target = (await created.json()).url + '/browser?field=a&field=b';
  const session = (await context.cookies(baseURL)).find(c => c.name === 'we_session')!;
  expect(session.httpOnly).toBe(true);
  expect(session.domain).toBe(new URL(baseURL!).hostname);
  const separate = process.env.WE_E2E_SEPARATE_INGEST === '1';
  expect(new URL(target).origin !== new URL(baseURL!).origin).toBe(separate);
  expect((await context.cookies(target)).some(c => c.name === 'we_session')).toBe(!separate);
  await context.addCookies([{ name: 'trace', value: 'browser-marker', url: new URL(target).origin }]);

  await page.goto('/api/v1/instance?source=private-referrer-marker');
  const [capture] = await Promise.all([
    page.waitForResponse(r => r.url() === target && r.request().isNavigationRequest()),
    page.evaluate(url => { location.assign(url); }, target),
  ]);
  expect(capture.status()).toBe(200);
  const wire = await capture.request().allHeaders();
  expect((wire.cookie ?? '').includes(session.value)).toBe(!separate);
  expect(wire.referer).toBeUndefined();
  expect(await capture.headerValue('cache-control')).toBe('no-store');
  expect(await capture.headerValue('referrer-policy')).toBe('no-referrer');
  const id = await capture.headerValue('x-wrongendpoint-event-id');
  expect(Boolean(id)).toBe(true);
  const reveal = await api.get('/api/v1/events/' + id + '?reveal=true', { headers });
  expect(reveal.status()).toBe(200);
  const original = await reveal.text();
  expect(original.includes(session.value) || original.includes('private-referrer-marker')).toBe(false);
  const event = JSON.parse(original);
  expect(event.origin).toBe('ingest');
  expect(event.query).toBe('field=a&field=b');
  expect(event.headers.filter((h: { name: string }) => h.name.toLowerCase() === 'cookie'))
    .toEqual([{ name: 'Cookie', value: 'trace=browser-marker' }]);
  // The capture assertion waits for response headers. Probe the next
  // navigation in its own tab so it cannot race that document's load.
  const returnPage = await context.newPage();
  const closed = await returnPage.goto(new URL('/internal/return/fixture', target).href, { waitUntil: 'commit' });
  expect(closed?.status()).toBe(404);
  expect(closed?.headers()['content-type']).not.toContain('text/html');
  expect((await api.get('/api/v1/auth/me')).status()).toBe(200);
});
