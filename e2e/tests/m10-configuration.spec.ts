import AxeBuilder from '@axe-core/playwright';
import { expect, test } from './test';

test('configuration plans and applies a shared profile, survives reload, and fits a phone', async ({ page, context }) => {
  const api = context.request;
  const account = { email: 'owner@example.com', password: 'correct horse battery staple' };
  const instance = await (await api.get('/api/v1/instance')).json();
  const login = instance.setup_required
    ? await api.post('/api/v1/auth/setup', { data: { ...account, name: 'Owner', workspace_name: 'Fixture', setup_token: process.env.WE_SETUP_TOKEN } })
    : await api.post('/api/v1/auth/login', { data: account });
  expect(login.status()).toBe(200);
  const { workspaces } = await login.json();
  const headers = { 'X-Wrongendpoint-Workspace': workspaces[0].id };
  const created = await api.post('/api/v1/environments', { headers, data: { name: 'Configuration rehearsal' } });
  expect(created.status()).toBe(201);
  const env = await created.json();
  expect((await api.post('/api/v1/environment-secrets', {
    headers, data: { environment_id: env.id, name: 'Orders credential', auth: { type: 'bearer', token: 'synthetic-configuration-canary' } },
  })).status()).toBe(201);
  expect((await api.post('/api/v1/destinations', {
    headers, data: { name: 'Configuration orders', url: `http://127.0.0.1:${process.env.WE_FIXTURE_SINK_PORT}/test-config` },
  })).status()).toBe(201);
  const desired = `version: 1
auth_profiles:
  - {name: orders, credential: Orders credential, destination: Configuration orders, action: http_client.run}
http_requests:
  - {name: List orders, destination: Configuration orders, method: GET, auth_profile: orders}
  - {name: Probe orders, destination: Configuration orders, method: HEAD, auth_profile: orders}
`;
  await page.goto('/app/settings/configuration');
  await page.getByLabel('Target environment').selectOption({ label: 'Configuration rehearsal' });
  await page.getByLabel('Configuration document').fill(desired);
  await page.getByRole('button', { name: 'Plan changes' }).click();
  const plan = page.getByRole('region', { name: 'Configuration plan' });
  await expect(plan).toContainText('create auth profile orders');
  await expect(plan).toContainText('create http request List orders');
  await page.getByRole('button', { name: 'Apply plan' }).click();
  await expect(page.getByText('Applied configuration version 1.', { exact: true })).toBeVisible();
  await page.reload();
  await page.getByLabel('Target environment').selectOption({ label: 'Configuration rehearsal' });
  const history = page.getByRole('region', { name: 'Configuration history' });
  await expect(history.getByText(/^Version 1/)).toBeVisible();
  await history.getByText(/^Version 1/).click();
  await expect(history).toContainText('Probe orders');
  await expect(history).not.toContainText('synthetic-configuration-canary');
  await page.getByLabel('Configuration document').fill(desired);
  await page.getByRole('button', { name: 'Plan changes' }).click();
  await expect(plan).toContainText('There are no changes to apply.');
  await page.setViewportSize({ width: 320, height: 750 });
  await expect.poll(() => page.evaluate(() => document.documentElement.scrollWidth)).toBe(320);
  const report = await new AxeBuilder({ page }).withTags(['wcag2a', 'wcag2aa', 'wcag21a', 'wcag21aa']).analyze();
  expect(report.violations.filter(v => v.impact === 'critical' || v.impact === 'serious').map(v => v.id)).toEqual([]);
});
