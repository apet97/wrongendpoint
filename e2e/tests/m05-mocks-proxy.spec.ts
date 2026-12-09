import AxeBuilder from '@axe-core/playwright';
import { expect, test } from './test';

test('mock fixtures and recorded proxy exchanges survive reload', async ({ page, baseURL }) => {
  await page.goto('/app/mocks');
  await expect(page).toHaveURL(/\/(?:setup|login)(?:\?|$)/);
  const setup = new URL(page.url()).pathname === '/setup';
  if (setup) {
    await page.getByLabel('Setup token').fill(process.env.WE_SETUP_TOKEN!);
    await page.getByLabel('Your name').fill('Fixture Owner');
    await page.getByLabel('Workspace name').fill('Mock and Proxy Fixture');
  }
  await page.getByLabel('Email').fill('owner@example.com');
  await page.getByLabel('Password').fill('correct horse battery staple');
  await page.getByRole('button', { name: setup ? 'Create account' : 'Sign in' }).click();
  await expect(page).toHaveURL(/\/app\//);
  const who = await (await page.request.get('/api/v1/auth/me')).json();
  const headers = { 'X-WrongEndpoint-Workspace': who.workspaces[0].id };
  await page.goto('/app/mocks');
  await expect(page.getByRole('heading', { name: 'Mocks', exact: true })).toBeVisible();

  await page.getByRole('button', { name: 'New mock' }).first().click();
  await page.getByLabel('Name', { exact: true }).fill('Stateful order mock');
  await page.getByLabel('Evaluation profile').selectOption('strict');
  await page.getByRole('button', { name: 'Create mock' }).click();
  await expect(page.getByRole('heading', { name: 'Stateful order mock' })).toBeVisible();
  await page.getByRole('button', { name: 'New rule' }).first().click();
  const dialog = page.getByRole('dialog');
  await dialog.getByLabel('Method').selectOption('POST');
  await dialog.getByLabel('Path', { exact: true }).fill('/orders');
  await dialog.getByLabel('Require and advance a scenario state').check();
  await dialog.getByLabel('Scenario', { exact: true }).fill('checkout');
  await dialog.getByLabel('Next state').fill('paid');
  await dialog.getByRole('button', { name: 'Add rule' }).click();
  await expect(dialog).toBeHidden();
  await page.getByRole('button', { name: 'Edit rule POST /orders' }).click();
  await dialog.getByLabel('Name (optional)', { exact: true }).fill('Checkout progression');
  const mockId = new URL(page.url()).pathname.split('/')[3]!;
  const defaultMock = await (await page.request.get('/api/v1/mocks/' + mockId, { headers })).json();
  expect((await page.request.post(defaultMock.url + '/orders')).status()).toBe(200);
  await dialog.getByRole('button', { name: 'Save rule' }).click();
  await expect(dialog).toBeHidden();
  await page.getByRole('button', { name: 'Export OpenAPI' }).click();
  await expect(dialog.getByText('"/orders"', { exact: false })).toBeVisible();
  await page.keyboard.press('Escape');

  await page.getByRole('tab', { name: 'Fixtures' }).click();
  await page.getByRole('button', { name: 'New fixture' }).click();
  await dialog.getByLabel('Fixture name').fill('QA checkout');
  await dialog.getByLabel('Pinned ID').fill('qa-order');
  await dialog.getByRole('button', { name: 'Save fixture' }).click();
  await expect(dialog).toBeHidden();
  const fixture = page.getByRole('region', { name: 'QA checkout' });
  const fixtureURL = await fixture.locator('code').textContent();
  expect((await page.request.post(fixtureURL + '/orders')).status()).toBe(200);
  expect((await page.request.post(fixtureURL + '/orders')).status()).toBe(404);
  await page.reload();
  await expect(fixture.getByText('paid')).toBeVisible();
  await fixture.getByRole('button', { name: 'Reset QA checkout' }).click();
  await expect(fixture.getByText('Scenarios are in their initial state.')).toBeVisible();
  expect((await page.request.post(fixtureURL + '/orders')).status()).toBe(200);

  await page.setViewportSize({ width: 320, height: 760 });
  await expect.poll(() => page.evaluate(() => document.documentElement.scrollWidth)).toBe(320);
  const fixtureReport = await new AxeBuilder({ page }).withTags(['wcag2a', 'wcag2aa', 'wcag21a', 'wcag21aa']).analyze();
  expect(fixtureReport.violations.filter(v => v.impact === 'critical' || v.impact === 'serious').map(v => v.id)).toEqual([]);
  await page.setViewportSize({ width: 1440, height: 900 });

  const post = async (path: string, data: object, status = 201) => {
    const response = await page.request.post('/api/v1' + path, { headers, data });
    expect(response.status()).toBe(status);
    return response.json();
  };
  const endpoint = await post('/endpoints', { name: 'Proxy diagnostic return' });
  const receiver = await post('/destinations', {
    name: 'Enrolled proxy receiver',
    url: new URL('/internal/return/' + endpoint.id, baseURL).toString(),
  });
  const verified = await post('/destinations/' + receiver.id + '/verify', {}, 200);
  expect(verified.method).toBe('local_enrollment');
  const token = await post('/tokens', { name: 'Proxy fixture sender', scopes: ['proxy:forward'] });

  await page.getByRole('link', { name: 'Proxy', exact: true }).click();
  await page.getByRole('button', { name: 'New proxy route' }).first().click();
  await dialog.getByLabel('Route name').fill('Order recorder');
  await dialog.getByLabel('Verified receiver').selectOption({ label: 'Enrolled proxy receiver' });
  await dialog.getByRole('button', { name: 'Save route' }).click();
  await expect(page.getByRole('heading', { name: 'Order recorder' })).toBeVisible();
  const routePath = new URL(page.url()).pathname;
  const routeId = routePath.split('/').pop()!;
  const route = await (await page.request.get('/api/v1/proxy/routes/' + routeId, { headers })).json();
  const forwarded = await page.request.post(route.url, {
    headers: { Authorization: 'Bearer ' + token.secret, 'Idempotency-Key': 'browser-fixture-proxy' },
    data: 'playwright-proxy-data',
  });
  expect(forwarded.status()).toBe(202);
  const id = forwarded.headers()['x-wrongendpoint-operation-id'];
  await page.getByRole('button', { name: 'Refresh exchanges' }).click();
  await page.getByRole('link', { name: id, exact: true }).click();
  await page.reload();
  await expect(page.getByText('Upstream complete', { exact: true })).toBeVisible();
  await expect(page.getByText('playwright-proxy-data')).toHaveCount(0);
  await page.getByRole('button', { name: 'Reveal retained evidence' }).click();
  await expect(page.getByRole('region', { name: 'Forwarded request' }).getByText('playwright-proxy-data')).toBeVisible();

  await page.setViewportSize({ width: 320, height: 760 });
  await expect.poll(() => page.evaluate(() => document.documentElement.scrollWidth)).toBe(320);
  const report = await new AxeBuilder({ page }).withTags(['wcag2a', 'wcag2aa', 'wcag21a', 'wcag21aa']).analyze();
  expect(report.violations.filter(v => v.impact === 'critical' || v.impact === 'serious').map(v => v.id)).toEqual([]);
});
