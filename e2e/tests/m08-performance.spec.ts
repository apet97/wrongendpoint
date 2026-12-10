import AxeBuilder from '@axe-core/playwright';
import { expect, test } from './test';

test('saved ramp and steady performance profiles execute their pinned receiver workload', async ({ page, context }) => {
  const port = process.env.WE_FIXTURE_SINK_PORT;
  test.skip(!port, 'Requires the allocated browser receiver port.');
  const api = context.request;
  const account = { email: 'owner@example.com', password: 'correct horse battery staple' };
  const instance = await (await api.get('/api/v1/instance')).json();
  const login = instance.setup_required
    ? await api.post('/api/v1/auth/setup', { data: { ...account, name: 'Owner', workspace_name: 'Fixture', setup_token: process.env.WE_SETUP_TOKEN } })
    : await api.post('/api/v1/auth/login', { data: account });
  expect(login.status()).toBe(200);
  const { workspaces } = await login.json();
  // Other browser journeys create async deliveries in the default workspace.
  // Run the measured workload with its own workspace claim and send budgets.
  const workspaceName = 'Performance rehearsal';
  const created = await api.post('/api/v1/workspaces', { data: { name: workspaceName } });
  expect(created.status()).toBe(201);
  const { id: workspaceID } = await created.json();
  const headers = { 'X-Wrongendpoint-Workspace': workspaceID };
  const target = `http://127.0.0.1:${port}/performance/test`;
  const saved = await api.post('/api/v1/destinations', { headers, data: { name: 'Performance canary receiver', url: target, timeout_ms: 800, max_concurrency: 6 } });
  expect(saved.status()).toBe(201);
  const dest = await saved.json();
  const detail = await (await api.get('/api/v1/destinations/' + dest.id, { headers })).json();
  expect((await api.post(target, { headers: { 'X-Fixture-Challenge': detail.verification_code } })).status()).toBe(204);
  const verified = await api.post('/api/v1/destinations/' + dest.id + '/verify', { headers });
  expect((await verified.json()).method).toBe('challenge');

  await page.goto('/app/inbox');
  await page.getByRole('button', { name: workspaces[0].name, exact: true }).click();
  await page.getByRole('menuitem', { name: `${workspaceName} owner`, exact: true }).click();
  await expect(page.getByRole('button', { name: workspaceName, exact: true })).toBeVisible();
  await page.getByRole('link', { name: 'Performance', exact: true }).click();
  await page.getByRole('button', { name: 'Manage load grant' }).click();
  const dialog = page.getByRole('dialog');
  await dialog.getByLabel('Receiver', { exact: true }).selectOption({ label: 'Performance canary receiver' });
  await dialog.getByRole('button', { name: 'Save load grant' }).click();
  await expect(dialog).toHaveCount(0);
  await page.getByRole('button', { name: 'New profile' }).click();
  await dialog.getByLabel('Profile name').fill('Checkout rehearsal');
  await dialog.getByLabel('Receiver', { exact: true }).selectOption({ label: 'Performance canary receiver' });
  const ramp = dialog.getByRole('region', { name: 'Stage 1' });
  const steady = dialog.getByRole('region', { name: 'Stage 2' });
  await expect(ramp.getByLabel('Stage type')).toHaveValue('ramp');
  await expect(steady.getByLabel('Stage type')).toHaveValue('steady');
  await ramp.getByLabel('Duration (seconds)').fill('2');
  await steady.getByLabel('Duration (seconds)').fill('2');
  await dialog.getByRole('button', { name: 'Save profile' }).click();
  const profile = page.getByRole('region', { name: 'Saved performance profile' });
  await expect(profile.getByRole('heading', { name: 'Checkout rehearsal' })).toBeVisible();
  const profileURL = page.url();
  const profileID = new URL(profileURL).pathname.split('/').at(-1);
  await page.reload();
  await expect(profile).toContainText('steady · 4 requests/s · 2 s · concurrency 2');

  // Pin half-open one-second windows and a one-arrival boundary tolerance
  // before dispatch. The loopback receiver accepts requests immediately.
  const offered = (rate: number) => 4 + 2 * rate;
  async function execute(revision: number, rate: number, prior: number) {
    const started = page.waitForResponse(response =>
      response.request().method() === 'POST' &&
      new URL(response.url()).pathname === `/api/v1/performance/profiles/${profileID}/runs`,
    );
    await profile.getByRole('button', { name: 'Start run' }).click();
    const response = await started;
    expect(response.status()).toBe(202);
    const { id: runID } = await response.json();
    const url = `${profileURL}/${runID}`;
    await expect(page).toHaveURL(url);
    const result = page.getByRole('region', { name: 'Run results' });
    await expect(result.getByRole('heading', { name: `Run revision ${revision}` })).toBeVisible();
    await expect(result.getByText('pass', { exact: true })).toBeVisible({ timeout: 12_000 });
    const read = await api.get(`/api/v1/performance/runs/${runID}`, { headers });
    expect(read.status()).toBe(200);
    const data = await read.json();
    expect(data.counts).toMatchObject({ offered: offered(rate), started: offered(rate), terminal: offered(rate), physical_sends: offered(rate), unknown: 0, unknown_starts: 0, unknown_physical_sends: 0 });
    expect(data.profile).toMatchObject({ revision, destination_timeout_ms: 800 });
    const start = Date.parse(data.starts_at);
    const arrivals: number[] = (await (await api.get(target)).json()) ?? [];
    const bins = [0, 0, 0, 0];
    expect(arrivals.length).toBe(prior + offered(rate));
    for (const at of arrivals.slice(prior)) {
      expect(at).toBeGreaterThanOrEqual(start);
      expect(at).toBeLessThan(start + 4050);
      bins[Math.min(3, Math.floor((at - start) / 1000))]!++;
    }
    expect(bins[0]).toBeLessThanOrEqual(2);
    expect(bins[1]).toBeGreaterThanOrEqual(2);
    expect(Math.abs(bins[2]! - rate)).toBeLessThanOrEqual(1);
    expect(Math.abs(bins[3]! - rate)).toBeLessThanOrEqual(1);
    return { url, runID };
  }
  const a = await execute(1, 4, 0);
  await profile.getByRole('button', { name: 'Edit profile' }).click();
  await steady.getByLabel('Target rate (requests/s)').fill('8');
  await dialog.getByRole('button', { name: 'Save profile' }).click();
  await expect(dialog).toHaveCount(0);
  await expect(page).toHaveURL(profileURL);
  await expect(profile).toContainText('steady · 8 requests/s · 2 s · concurrency 2');
  await page.reload();
  await expect(profile).toContainText('steady · 8 requests/s · 2 s · concurrency 2');
  const b = await execute(2, 8, offered(4));

  for (const [{ url }, revision, rate] of [[a, 1, 4], [b, 2, 8]] as const) {
    await page.goto(url);
    const result = page.getByRole('region', { name: 'Run results' });
    await expect(result.getByRole('heading', { name: `Run revision ${revision}` })).toBeVisible();
    await expect(result).toContainText(`steady · ${rate} requests/s · 2 s · concurrency 2`);
    await expect(result.getByText('800 ms', { exact: true })).toBeVisible();
    await expect(result.getByText('Unknown starts', { exact: true }).locator('xpath=following-sibling::dd[1]')).toHaveText('0');
    await expect(result.getByText('Unknown physical sends', { exact: true }).locator('xpath=following-sibling::dd[1]')).toHaveText('0');
    await expect(result.getByRole('row', { name: /All observed/ })).toContainText(String(offered(rate)));
  }
  await page.getByLabel('Compare with earlier run').selectOption(a.runID);
  await expect(page.getByText('different workloads', { exact: true })).toBeVisible();

  await page.setViewportSize({ width: 320, height: 760 });
  await expect.poll(() => page.evaluate(() => document.documentElement.scrollWidth)).toBe(320);
  const a11y = await new AxeBuilder({ page }).withTags(['wcag2a', 'wcag2aa', 'wcag21a', 'wcag21aa']).analyze();
  const violations = a11y.violations.filter(v => v.impact === 'critical' || v.impact === 'serious').map(v => v.id);
  expect(violations).toEqual([]);
});
