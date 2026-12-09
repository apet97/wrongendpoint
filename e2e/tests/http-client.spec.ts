import AxeBuilder from '@axe-core/playwright';
import { expect, test } from './test';

test('two saved requests run with a shared authentication profile', async ({ page, baseURL }) => {
  await page.goto('/app/http-client');
  await expect(page).toHaveURL(/\/(?:setup|login)(?:\?|$)/);
  if (new URL(page.url()).pathname === '/setup') {
    await page.getByLabel('Setup token').fill(process.env.WE_SETUP_TOKEN!);
    await page.getByLabel('Email').fill('owner@example.com');
    await page.getByLabel('Your name').fill('Fixture Owner');
    await page.getByLabel('Password').fill('correct horse battery staple');
    await page.getByLabel('Workspace name').fill('HTTP Client Fixture');
    await page.getByRole('button', { name: 'Create account' }).click();
  } else if (new URL(page.url()).pathname === '/login') {
    await page.getByLabel('Email').fill('owner@example.com');
    await page.getByLabel('Password').fill('correct horse battery staple');
    await page.getByRole('button', { name: 'Sign in' }).click();
  }
  await expect(page).toHaveURL(/\/app\//);
  const identity = await page.request.get('/api/v1/auth/me');
  expect(identity.status()).toBe(200);
  const who = await identity.json();
  const workspaces = who.workspaces.filter((workspace: { name: string }) =>
    workspace.name === 'Acme' || workspace.name === 'HTTP Client Fixture',
  );
  expect(workspaces).toHaveLength(1);
  const [workspace] = workspaces;
  expect(workspace.role).toBe('owner');
  await expect(page.getByRole('button', { name: workspace.name, exact: true })).toBeVisible();
  const headers = { 'X-WrongEndpoint-Workspace': workspace.id };
  const post = async (path: string, data: object, status = 201) => {
    const response = await page.request.post(`/api/v1${path}`, { headers, data });
    expect(response.status()).toBe(status);
    return response.json();
  };
  const mock = await post('/mocks', { name: 'HTTP Client receiver' });
  const dest = await post('/destinations', { name: 'HTTP Client verified receiver', url: mock.url });
  await post(`/mocks/${mock.id}/rules`, { name: 'Challenge', method: 'POST', path: '/', responses: [
    { status: 204, headers: { 'X-Wrongendpoint-Verification': dest.verification_code } },
  ] });
  await post(`/mocks/${mock.id}/rules`, { name: 'Read', method: 'GET', path: '/', responses: [{ status: 200, body: 'fixture-receiver-confirmed' }] });
  await post(`/destinations/${dest.id}/verify`, {}, 200);

  await page.goto('/app/settings/environments');
  await page.getByLabel('Environment name').fill('Client staging');
  await page.getByRole('button', { name: 'Create environment' }).click();
  await expect(page.getByText('Client staging', { exact: true })).toBeVisible();
  await page.getByRole('tab', { name: 'Secrets' }).click();
  await page.getByRole('button', { name: 'New credential' }).click();
  const dialog = page.getByRole('dialog');
  await dialog.getByLabel('Credential name').fill('Client key');
  await dialog.getByLabel('Token', { exact: true }).fill('fixture-shared-profile-canary');
  await dialog.getByRole('button', { name: 'Create credential' }).click();
  await expect(dialog).toBeHidden();
  await page.getByRole('button', { name: 'New auth profile' }).click();
  await dialog.getByLabel('Profile name').fill('Client shared');
  await dialog.getByLabel('Allowed origin').fill(baseURL!);
  await dialog.getByLabel('Allowed action').selectOption('http_client.run');
  await dialog.getByLabel('Credential revision').selectOption({ label: 'Client key · revision 1' });
  await dialog.getByRole('button', { name: 'Save profile' }).click();
  await expect(dialog).toBeHidden();

  await page.getByRole('link', { name: 'HTTP Client', exact: true }).click();
  await page.getByLabel('Collection name').fill('Shared collection');
  await page.getByRole('button', { name: 'Create collection' }).click();
  for (const name of ['Read order', 'Read invoice']) {
    await page.getByLabel('Request name').fill(name);
    await page.getByLabel('Verified destination').selectOption({ label: 'HTTP Client verified receiver' });
    await page.getByLabel('Authentication profile').selectOption({ label: 'Client shared · revision 1' });
    await page.getByRole('button', { name: 'Save request' }).click();
    await expect(page.getByRole('heading', { name: 'Saved request' })).toBeVisible();
    await page.reload();
    await expect(page.getByLabel('Request name')).toHaveValue(name);
    await page.getByRole('button', { name: 'Run saved request' }).click();
    await expect(page.getByRole('status').filter({ hasText: 'Run settled' })).toContainText('Result protected');
    await expect(page.getByText('fixture-receiver-confirmed')).toHaveCount(0);
    await page.getByRole('button', { name: 'Reveal result' }).click();
    await expect(page.getByText('fixture-receiver-confirmed', { exact: true })).toBeVisible();
    await expect(page.getByText('fixture-shared-profile-canary')).toHaveCount(0);
    await page.getByRole('link', { name: 'New request' }).click();
  }
  await page.setViewportSize({ width: 320, height: 760 });
  await expect.poll(() => page.evaluate(() => document.documentElement.scrollWidth)).toBe(320);
  const report = await new AxeBuilder({ page }).withTags(['wcag2a', 'wcag2aa', 'wcag21a', 'wcag21aa']).analyze();
  expect(report.violations.filter(v => v.impact === 'critical' || v.impact === 'serious').map(v => v.id)).toEqual([]);
});

test('a pending capture response settles in the open inspector', async ({ page, baseURL }) => {
  await page.goto('/app/inbox');
  await expect(page).toHaveURL(/\/(?:setup|login)(?:\?|$)/);
  const setup = new URL(page.url()).pathname === '/setup';
  if (setup) {
    await page.getByLabel('Setup token').fill(process.env.WE_SETUP_TOKEN!);
    await page.getByLabel('Your name').fill('Fixture Owner');
    await page.getByLabel('Workspace name').fill('HTTP Client Fixture');
  }
  await page.getByLabel('Email').fill('owner@example.com');
  await page.getByLabel('Password').fill('correct horse battery staple');
  await page.getByRole('button', { name: setup ? 'Create account' : 'Sign in' }).click();
  await expect(page).toHaveURL(/\/app\/inbox/);
  const identity = await (await page.request.get('/api/v1/auth/me')).json();
  const headers = { 'X-WrongEndpoint-Workspace': identity.workspaces[0].id };
  const endpoint = await page.request.post('/api/v1/endpoints', {
    headers, data: { name: 'Delayed response', response_body: 'fixture-delayed-capture', response_delay_ms: 6000 },
  });
  expect(endpoint.status()).toBe(201);
  const { id, url } = await endpoint.json();
  const sending = fetch(new URL(url, baseURL), { method: 'POST', body: 'fixture-request' });
  try {
    let event = '';
    await expect.poll(async () => {
      const list = await page.request.get(`/api/v1/events?endpoint_id=${id}`, { headers });
      event = (await list.json()).items?.[0]?.id ?? '';
      return event.length;
    }).toBe(36);
    await page.goto(`/app/inbox/${id}/${event}`);
    await page.getByRole('tab', { name: 'Response', exact: true }).click();
    const panel = page.getByRole('tabpanel', { name: 'response', exact: true });
    await expect(panel.getByText('pending', { exact: true })).toBeVisible();
    await expect(panel.getByText('protected', { exact: true })).toBeVisible({ timeout: 10000 });
    await expect(page).toHaveURL(new RegExp(event + '$'));
  } finally {
    await (await sending).text();
  }
});
