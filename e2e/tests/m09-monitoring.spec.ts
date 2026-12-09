import AxeBuilder from '@axe-core/playwright';
import type { Page } from '@playwright/test';
import { expect, test } from './test';

async function signIn(page: Page) {
  const account = { email: 'owner@example.com', password: 'correct horse battery staple' };
  const instance = await (await page.request.get('/api/v1/instance')).json();
  const login = await page.request.post('/api/v1/auth/' + (instance.setup_required ? 'setup' : 'login'), {
    data: instance.setup_required ? {
      ...account, name: 'Fixture Owner', workspace_name: 'Fixture', setup_token: process.env.WE_SETUP_TOKEN,
    } : account,
  });
  expect(login.status()).toBe(200);
  return login.json();
}

test('heartbeat recovery, status publishing and incident history work on a narrow screen', async ({ page }) => {
  await signIn(page);
  await page.goto('/app/monitoring');
  await page.getByRole('button', { name: 'New monitor' }).click();
  const monitorEditor = page.getByRole('dialog', { name: 'New monitor' });
  await monitorEditor.getByLabel('Name', { exact: true }).fill('Browser heartbeat');
  await monitorEditor.getByLabel('Interval (seconds)', { exact: true }).fill('10');
  await monitorEditor.getByRole('button', { name: 'Create monitor' }).click();

  const capability = page.getByRole('dialog', { name: 'Heartbeat URL' });
  const heartbeat = await capability.getByRole('textbox', { name: 'Heartbeat URL' }).inputValue();
  await capability.getByRole('button', { name: 'Close' }).click();
  const monitor = page.getByRole('region', { name: 'Browser heartbeat' });
  await expect(monitor.getByText('heartbeat overdue')).toBeVisible({ timeout: 17_000 });
  expect((await page.request.post(heartbeat)).status()).toBe(204);
  await expect(monitor.getByText('heartbeat received')).toBeVisible();

  await monitor.getByRole('button', { name: 'Publish status page' }).click();
  const publish = page.getByRole('dialog', { name: 'Publish status page' });
  await publish.getByLabel('Public service name').fill('Public uptime');
  await publish.getByRole('button', { name: 'Publish', exact: true }).click();
  const issued = page.getByRole('dialog', { name: 'Status page URL' });
  const statusURL = await issued.getByRole('textbox', { name: 'Status page URL' }).inputValue();
  const statusDoc = await page.request.get(statusURL);
  expect(statusDoc.status()).toBe(200);
  expect(await statusDoc.text()).toContain('Public uptime');
  expect(await statusDoc.text()).not.toContain('Browser heartbeat');
  await issued.getByRole('button', { name: 'Close' }).click();

  await page.setViewportSize({ width: 320, height: 760 });
  await expect.poll(() => page.evaluate(() => document.documentElement.scrollWidth)).toBe(320);
  const monitoringA11y = await new AxeBuilder({ page }).withTags(['wcag2a', 'wcag2aa', 'wcag21a', 'wcag21aa']).analyze();
  expect(monitoringA11y.violations.filter(issue => issue.impact === 'serious' || issue.impact === 'critical').map(issue => issue.id)).toEqual([]);

  await monitor.getByRole('link', { name: 'Incidents' }).click();
  await page.getByRole('button', { name: 'View timeline' }).first().click();
  const timeline = page.getByRole('region', { name: 'Incident timeline' });
  await timeline.getByRole('button', { name: 'Resolve incident' }).click();
  await timeline.getByRole('button', { name: 'Reopen incident' }).click();
  await expect(timeline.getByText(/· reopened/)).toBeVisible();
  await expect(timeline.getByText(/· resolved/)).toBeVisible();
  await expect.poll(() => page.evaluate(() => document.documentElement.scrollWidth)).toBe(320);
  const incidentA11y = await new AxeBuilder({ page }).withTags(['wcag2a', 'wcag2aa', 'wcag21a', 'wcag21aa']).analyze();
  expect(incidentA11y.violations.filter(issue => issue.impact === 'serious' || issue.impact === 'critical').map(issue => issue.id)).toEqual([]);
});

test('replays a captured sequence after independent review and displays its receipts', async ({ page, playwright, baseURL }) => {
  const { user, workspaces } = await signIn(page);
  const headers = { 'X-WrongEndpoint-Workspace': workspaces[0].id };
  const create = async (path: string, data: object) => {
    const response = await page.request.post('/api/v1' + path, { headers, data });
    expect(response.status()).toBe(201);
    return response.json();
  };
  const ep = await create('/endpoints', { name: 'Browser sequence source' });
  const receiver = await create('/mocks', { name: 'Browser sequence sink', record_requests: false });
  const destination = await create('/destinations', { name: 'Browser replay destination', url: receiver.url });
  await create('/mocks/' + receiver.id + '/rules', { method: 'POST', path: '/', responses: [
    { status: 204, headers: { 'X-Wrongendpoint-Verification': destination.verification_code } },
  ] });
  const proof = await page.request.post('/api/v1/destinations/' + destination.id + '/verify', { headers });
  expect((await proof.json()).method).toBe('challenge');
  expect((await page.request.post(ep.url + '/first', { data: { item: 1 } })).ok()).toBeTruthy();
  expect((await page.request.post(ep.url + '/second', { data: { item: 2 } })).ok()).toBeTruthy();

  const email = 'sequence-reviewer@example.com';
  const invitation = await create('/workspace/invitations', { email, role: 'admin' });
  const reviewer = await playwright.request.newContext({ baseURL });
  try {
    const registered = await reviewer.post('/api/v1/auth/register', { data: {
      email, password: 'local sequence fixture password', name: 'Sequence reviewer', invitation_token: invitation.token,
    } });
    expect(registered.status()).toBe(200);
    await page.goto('/app/inbox/' + ep.id);
    await page.getByRole('checkbox', { name: 'Select event POST /first' }).check();
    await page.getByRole('checkbox', { name: 'Select event POST /second' }).check();
    await page.getByRole('button', { name: 'Replay', exact: true }).click();
    const dialog = page.getByRole('dialog', { name: 'Replay 2 events' });
    await dialog.getByRole('button', { name: 'One destination', exact: true }).click();
    await dialog.getByLabel('Destination', { exact: true }).selectOption(destination.id);
    await dialog.getByRole('checkbox', { name: 'Preserve recorded order and spacing' }).check();
    const submit = dialog.getByRole('button', { name: 'Replay (2)', exact: true });
    await expect(submit).toBeDisabled();
    await dialog.getByText('Request for the approving administrator', { exact: true }).click();
    const requestBody = await dialog.locator('details pre').textContent();
    const set = await dialog.locator('details code').textContent();
    const rev = await reviewer.get('/api/v1/agent-approvals/revision', { headers });
    const approval = await reviewer.post('/api/v1/agent-approvals', { headers, data: {
      operation: 'create-replay', path: '/replays', actor_kind: 'user', actor_id: user.id,
      request_body: requestBody, replay_set: set, budget: 2, revision: (await rev.json()).revision,
    } });
    expect(approval.status()).toBe(200);
    await dialog.getByLabel('Independent approval').fill((await approval.json()).nonce);
    await submit.click();
    const sequence = page.getByRole('region', { name: 'Replay sequence' });
    await expect(sequence.getByRole('row').filter({ hasText: 'succeeded' })).toHaveCount(2);
    await page.reload();
    await expect(sequence.getByRole('row').filter({ hasText: 'succeeded' })).toHaveCount(2);
  } finally {
    await reviewer.dispose();
  }
});
