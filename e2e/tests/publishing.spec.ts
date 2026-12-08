import AxeBuilder from '@axe-core/playwright';
import { expect, test } from './test';

test('authenticated browser publishing and isolated subscriber capability', async ({ page, context, baseURL }) => {
  test.skip(process.env.WE_E2E_PUBLISHING !== '1', 'The publishing canary requires its allocated loopback receiver.');
  const api = context.request;
  const password = 'correct horse battery staple';
  const account = { email: 'owner@example.com', password };
  const instance = await (await api.get('/api/v1/instance')).json();
  const login = instance.setup_required
    ? await api.post('/api/v1/auth/setup', { data: { ...account, name: 'Owner', workspace_name: 'Fixture', setup_token: process.env.WE_SETUP_TOKEN } })
    : await api.post('/api/v1/auth/login', { data: account });
  expect(login.status()).toBe(200);
  const { workspaces } = await login.json();
  const headers = { 'X-Wrongendpoint-Workspace': workspaces[0].id };
  const app = await api.post('/api/v1/publishers', { headers, data: { name: 'Browser billing' } });
  expect(app.status()).toBe(201);
  const root = '/api/v1/publishers/' + (await app.json()).id;
  const topic = 'invoice.paid';
  expect((await api.post(root + '/topics', { headers, data: { topic } })).status()).toBe(204);
  const first = await api.post(root + '/customers', { headers, data: { name: 'Portal customer' } });
  const second = await api.post(root + '/customers', { headers, data: { name: 'Separate customer' } });
  expect(first.status()).toBe(201);
  expect(second.status()).toBe(201);
  const customer = root + '/customers/' + (await first.json()).id;
  const otherCustomer = root + '/customers/' + (await second.json()).id;
  const target = 'http://127.0.0.1:' + process.env.WE_FIXTURE_SINK_PORT + '/subscriber/test';
  const dest = await api.post('/api/v1/destinations', { headers, data: { name: 'Browser subscriber receiver', url: target } });
  expect(dest.status()).toBe(201);
  const destination = '/api/v1/destinations/' + (await dest.json()).id;
  const details = await (await api.get(destination, { headers })).json();
  expect(Boolean(details.verification_code)).toBe(true);
  expect((await api.post(target, { headers: { 'X-Fixture-Challenge': details.verification_code } })).status()).toBe(204);
  expect((await (await api.post(destination + '/verify', { headers })).json()).method).toBe('challenge');
  for (const c of [customer, otherCustomer]) {
    expect((await api.post(c + '/subscriptions', { headers, data: { topic, destination_id: details.id, deduplicates: false } })).status()).toBe(201);
  }
  const issue = await api.post(customer + '/portal', { headers });
  expect(issue.status()).toBe(200);
  const { token } = await issue.json();
  const source = await (await api.post('/api/v1/endpoints', { headers, data: { name: 'Origin canary' } })).json();
  const separate = process.env.WE_E2E_SEPARATE_INGEST === '1';
  expect(new URL(source.url).origin !== new URL(baseURL!).origin).toBe(separate);

  await page.goto('/app/publishing');
  await expect(page.getByRole('heading', { name: 'Publishing', exact: true })).toBeVisible();
  const publish = page.locator('section').filter({ has: page.getByRole('heading', { name: 'Publications', exact: true }) });
  await publish.getByLabel('Topic').selectOption(topic);
  await publish.getByRole('button', { name: 'Publish webhook' }).click();
  await expect(publish.getByText('2 deliveries').first()).toBeVisible();
  await expect.poll(async () => (await (await api.get(customer, { headers })).json()).counts.succeeded).toBe(1);

  await page.setViewportSize({ width: 360, height: 780 });
  await page.goto('/subscriber-portal');
  await page.getByLabel('Portal credential').fill(token);
  const pending = page.waitForRequest(r => r.url().endsWith('/api/v1/subscriber-portal'));
  await page.getByRole('button', { name: 'Open portal' }).click();
  expect(Boolean((await (await pending).allHeaders()).cookie)).toBe(false);
  await expect(page.getByText('Portal customer')).toBeVisible();
  await expect(page.getByText('Separate customer')).toHaveCount(0);
  await expect(page.getByText('succeeded · 1 attempt')).toBeVisible();
  await page.getByRole('button', { name: 'Pause invoice.paid' }).click();
  await expect(page.getByRole('button', { name: 'Enable invoice.paid' })).toBeVisible();
  expect((await (await api.get(otherCustomer, { headers })).json()).subscriptions[0].enabled).toBe(true);
  expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth)).toBe(true);
  const result = await new AxeBuilder({ page }).withTags(['wcag2a', 'wcag2aa', 'wcag21aa']).analyze();
  expect(result.violations.map(v => v.id)).toEqual([]);
  const onDataHost = await api.get(new URL('/api/v1/subscriber-portal', source.url).href, {
    headers: { Authorization: 'Subscriber ' + token },
  });
  expect(onDataHost.status()).toBe(separate ? 404 : 200);
  expect(Boolean((await page.content()).includes(token))).toBe(false);
});

test('authenticated browser named tunnel management', async ({ page, context }) => {
  const api = context.request;
  const instance = await (await api.get('/api/v1/instance')).json();
  const data = { email: 'owner@example.com', password: 'correct horse battery staple' };
  const login = instance.setup_required
    ? await api.post('/api/v1/auth/setup', { data: { ...data, name: 'Owner', workspace_name: 'Fixture', setup_token: process.env.WE_SETUP_TOKEN } })
    : await api.post('/api/v1/auth/login', { data });
  expect(login.status()).toBe(200);
  await page.setViewportSize({ width: 360, height: 780 });
  await page.goto('/app/tunnels');
  await page.getByLabel('Tunnel name').fill('Browser tunnel');
  await page.getByRole('button', { name: 'Create tunnel' }).click();
  await expect(page.getByRole('heading', { name: 'Agent enrollment' })).toBeVisible();
  await page.getByRole('button', { name: 'Issue enrollment credential' }).click();
  await expect(page.getByRole('dialog', { name: 'Tunnel enrollment credential' })).toBeVisible();
  await page.getByRole('button', { name: 'Done' }).click();
  await page.getByRole('button', { name: 'Revoke enrollment' }).click();
  await expect(page.getByText('Revoked', { exact: true })).toBeVisible();
  expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth)).toBe(true);
});
