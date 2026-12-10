import AxeBuilder from '@axe-core/playwright';
import type { BrowserContext, Page } from '@playwright/test';
import { expect, test } from './test';
import { createHmac } from 'node:crypto';
import { readFileSync } from 'node:fs';

let ownerState: Awaited<ReturnType<BrowserContext['storageState']>>;
const state = { endpointUrl: '', endpointId: '', mockUrl: '', firstEvent: '' };

async function expectAccessible(page: Page, label: string) {
  const results = await new AxeBuilder({ page }).withTags(['wcag2a', 'wcag2aa', 'wcag21a', 'wcag21aa']).analyze();
  const blocking = results.violations.filter((v) => v.impact === 'serious' || v.impact === 'critical');
  expect(blocking.map((v) => `${v.id}: ${v.help} (${v.nodes.length} node(s), e.g. ${v.nodes[0]?.target.join(' ')})`), `accessibility violations on ${label}`).toEqual([]);
}

function authenticatorCode(base32: string) {
  const bits = [...base32].map(c=>'ABCDEFGHIJKLMNOPQRSTUVWXYZ234567'.indexOf(c).toString(2).padStart(5,'0')).join('');
  const key = Buffer.from(bits.match(/.{8}/g)!.map(b=>parseInt(b,2)));
  const counter = Buffer.alloc(8);counter.writeBigUInt64BE(BigInt(Math.floor(Date.now()/30000)));
  const mac = createHmac('sha1',key).update(counter).digest();
  return ((mac.readUInt32BE(mac[19]! & 15)&0x7fffffff)%1000000).toString().padStart(6,'0');
}

const events = (page: Page) => page.getByRole('list', { name: 'Events' }).getByRole('listitem');

async function archiveFixtureDestination(page: Page, headers: Record<string, string>, id: string) {
  // Keep the observed failure history and stop queued retries before the next test.
  const archived = await page.request.patch(`/api/v1/destinations/${id}`, { headers, data: { archived: true } });
  expect(archived.status()).toBe(200);
  expect(await archived.json()).toMatchObject({ archived_at: expect.any(String), health: { pending: 0 } });
}

test.describe.configure({ mode: 'serial' });

test.describe('first run', () => {
  test('landing page presents the product and an interactive synthetic preview', async ({ page }) => {
    await page.goto('/');
    await expect(page.getByRole('heading', { level: 1 })).toContainText('See every webhook');
    const preview = page.getByLabel('Interactive preview with synthetic data');
    await expect(preview).toContainText('synthetic preview, not real traffic');
    await preview.getByRole('option').nth(2).click();
    await preview.getByRole('tab', { name: 'Verification' }).click();
    await expect(preview).toContainText(/signature|verification policy/i);
    await preview.getByRole('button', { name: /Pause/ }).click();
    await expect(preview).toContainText('Paused');
    await expectAccessible(page, 'landing');
  });

  test('public pages place their content in landmarks', async ({ page }) => {
    for (const path of ['/', '/setup', '/login', '/register', '/not-found']) {
      await page.goto(path);
      await expect(page.getByRole('heading', { level: 1 })).toBeVisible();
      const result = await new AxeBuilder({ page }).withRules(['landmark-one-main', 'region']).analyze();
      expect.soft(result.violations.map(v => v.id), path).toEqual([]);
    }
  });

  test('setup creates the first account and requires the setup token', async ({ page }) => {
    await page.goto('/app/inbox');
    await expect(page).toHaveURL(/\/setup/);
    await page.goto('/setup?token=ignored-test-value');
    await expect(page.getByLabel('Setup token')).toHaveValue('');
    await expect(page.getByText(/WE_SETUP_TOKEN.*private \.env file/)).toBeVisible();
    await page.getByLabel('Setup token').fill('wrong-token');
    await page.getByLabel('Email').fill('owner@example.com');
    await page.getByLabel('Your name').fill('Olivia Owner');
    await page.getByLabel('Password').fill('correct horse battery staple');
    await page.getByLabel('Workspace name').fill('Acme');
    await expectAccessible(page, 'setup');
    await page.getByRole('button', { name: 'Create account' }).click();
    await expect(page.getByRole('alert')).toContainText('setup token is not correct');
    await page.getByLabel('Setup token').fill(process.env.WE_SETUP_TOKEN!);
    await page.getByRole('button', { name: 'Create account' }).click();
    await expect(page).toHaveURL(/\/app\/inbox/);
    await expect(page.getByRole('heading', { name: 'Create your first endpoint' })).toBeVisible();
    ownerState = await page.context().storageState();
  });

  test('connector catalog enrolls, invokes, and restores a versioned receipt', async ({ browser, baseURL }) => {
    test.skip(!process.env.WE_E2E_CONNECTOR_DESCRIPTOR, 'requires the isolated connector receiver');
    const context = await browser.newContext({ storageState: ownerState, baseURL });
    try {
      const page = await context.newPage();
      await page.goto('/app/connectors');
      const catalog = page.getByRole('list', { name: 'Action catalog' });
      await expect(catalog.getByRole('listitem')).toHaveCount(12);
      await expectAccessible(page, 'connector catalog');
      const base: string = JSON.parse(readFileSync(process.env.WE_E2E_CONNECTOR_DESCRIPTOR!, 'utf8'));
      const account = await (await page.request.get('/api/v1/auth/me')).json();
      const proof = await page.request.get(base + '/proof?workspace=' + account.workspaces[0].id);
      expect(proof.ok()).toBeTruthy();
      await page.getByRole('button', { name: 'Enroll connector' }).click();
      await page.getByLabel('Signed binding').fill(await proof.text());
      await page.getByRole('button', { name: 'Enroll', exact: true }).click();
      await expect(page.getByRole('heading', { name: 'Browser test receiver' })).toBeVisible();
      await expect(page.getByText('HTTP request · Version 1')).toBeVisible();
      await page.getByLabel('Request body').fill('Browser connector test');
      await expectAccessible(page, 'connector invocation');
      await page.getByRole('button', { name: 'Invoke action' }).click();
      await expect(page.getByRole('list', { name: 'Receipts' })).toContainText('Acknowledged');
      await page.reload();
      await expect(page.getByRole('list', { name: 'Receipts' })).toContainText('Acknowledged');
      expect(await (await page.request.get(base + '/count')).json()).toBe(1);
      await page.setViewportSize({ width: 320, height: 740 });
      await expect(page.getByRole('button', { name: 'Invoke action' })).toBeVisible();
      await expectAccessible(page, 'mobile connector invocation');
      await expect(page.getByLabel('Request body')).toHaveValue('');
      await page.getByRole('button', { name: 'Invoke action' }).click();
      const invocation = page.locator('form').filter({ has: page.getByLabel('Request body') });
      await expect(invocation.getByRole('status')).toHaveText('Acknowledged');
      expect(await (await page.request.get(base + '/count?empty')).json()).toBe(1);

      const originalPath = new URL(page.url()).pathname;
      const workspace = account.workspaces[0].id;
      for (let i = 0; i < 20; i++) {
        const newerProof = await page.request.get(base + '/proof?workspace=' + workspace);
        expect(newerProof.ok()).toBeTruthy();
        const row = await page.request.post('/api/v1/connectors', {
          headers: { 'X-WrongEndpoint-Workspace': workspace },
          data: { evidence: await newerProof.text() },
        });
        expect(row.status()).toBe(201);
      }
      await page.getByRole('link', { name: 'All connectors' }).click();
      const bindings = page.getByRole('list', { name: 'Connector bindings' });
      await expect(bindings.getByRole('listitem')).toHaveCount(20);
      await page.getByRole('button', { name: 'Older bindings' }).click();
      await expect(bindings.getByRole('listitem')).toHaveCount(1);
      await expect(bindings.getByRole('link')).toHaveAttribute('href', originalPath);
      await expectAccessible(page, 'older connector bindings');
      await page.getByRole('button', { name: 'Newest bindings' }).click();
      await expect(bindings.getByRole('listitem')).toHaveCount(20);

      let listReads = 0;
      page.on('request', request => {
        if (request.method() === 'GET' && new URL(request.url()).pathname === '/api/v1/connectors') listReads++;
      });
      await page.goto(originalPath);
      await expect(page.getByRole('list', { name: 'Receipts' })).toContainText('Acknowledged');
      expect(listReads).toBe(0);
    } finally {
      await context.close();
    }
  });

  test('single sign-on validates a local issuer and links the existing account', async({page})=>{
    await page.goto('/login');await page.getByRole('button',{name:'Continue with single sign-on'}).click();
    await expect(page).toHaveURL(/\/app\/inbox/);const me=await (await page.request.get('/api/v1/auth/me')).json();expect(me.user.email).toBe('owner@example.com');
    await page.goto('/oidc/callback');await expect(page.getByRole('alert')).toContainText('missing or was cancelled');await expectAccessible(page,'cancelled single sign-on');
    await expect(page.getByRole('link',{name:'Return to sign-in'})).toBeVisible();
  });

  test('sign-in rejects bad credentials and accepts good ones', async ({ page }) => {
    await page.goto('/login');
    await page.getByLabel('Email').fill('owner@example.com');
    await page.getByLabel('Password').fill('not the password');
    await page.getByRole('button', { name: 'Sign in' }).click();
    await expect(page.getByRole('alert')).toContainText('not correct');
    await expectAccessible(page, 'login');
    await page.getByLabel('Password').fill('correct horse battery staple');
    await page.getByRole('button', { name: 'Sign in' }).click();
    await expect(page).toHaveURL(/\/app\/inbox/);
  });
});

test.describe('signed in', () => {
  test.use({ storageState: async ({}, use) => { await use(ownerState); } });

  test('publishes and runs a workflow from both editors and manages a schedule', async ({ page }) => {
    await page.goto('/app/workflows');
    await page.getByRole('button', { name: 'New workflow' }).click();
    await page.getByLabel('Workflow name').fill('Match approved input');
    await page.getByLabel('Condition (CEL)').fill('body.approved == true');
    await page.getByRole('button', { name: 'Publish revision' }).click();
    await expect(page.getByRole('heading', { name: 'Match approved input' })).toBeVisible();

    const run = async () => {
      await page.getByRole('button', { name: 'Run workflow' }).click();
      await page.getByLabel('Run input (JSON)').fill('{"approved":true}');
      await page.getByRole('button', { name: 'Start run' }).click();
      await expect(page.getByRole('table').getByRole('row').filter({ hasText: 'start' })).toContainText('succeeded');
    };
    await run();
    await page.getByRole('button', { name: 'Edit workflow' }).click();
    await page.getByRole('button', { name: 'JSON', exact: true }).click();
    await expect(page.getByLabel('Workflow definition')).toHaveValue(/body.approved == true/);
    await page.getByRole('button', { name: 'Publish revision' }).click();
    await expect(page.getByText('Revision 2', { exact: true })).toBeVisible();
    await run();

    await page.getByRole('link', { name: 'Schedules', exact: true }).click();
    await page.getByRole('button', { name: 'New schedule' }).click();
    await page.getByLabel('Schedule name').fill('Daily check');
    await page.getByRole('dialog').getByLabel('Workflow', { exact: true }).selectOption({ label: 'Match approved input' });
    await page.getByLabel('First run (local time)').fill('2090-01-01T10:00');
    await page.getByRole('button', { name: 'Create schedule' }).click();
    const schedule = page.getByRole('row', { name: /Daily check/ });
    await expect(schedule).toContainText('revision 2');
    const paused = schedule.getByRole('cell', { name: 'Paused', exact: true });
    await schedule.getByRole('button', { name: 'Pause' }).click();
    await expect(paused).toBeVisible();
    await page.reload();
    await expect(paused).toBeVisible();

    await page.getByRole('link', { name: 'Gateway', exact: true }).click();
    await expect(page.getByRole('heading', { name: 'Gateway' })).toBeVisible();
    await expect(page.getByText('No gateway admissions for this filter.')).toBeVisible();
    await page.setViewportSize({ width: 320, height: 568 });
    await expectAccessible(page, 'narrow gateway');
    expect(await page.evaluate(() => document.documentElement.scrollWidth <= window.innerWidth)).toBe(true);
  });

  test('approval revocation follows the active workflow lineage', async ({ page, playwright, browser, baseURL }) => {
    const me = await (await page.request.get('/api/v1/auth/me')).json();
    const headers = { 'X-WrongEndpoint-Workspace': me.workspaces[0].id };
    const definition = await page.request.post('/api/v1/workflows', { headers, data: {
      name: 'Approval history', steps: [{ id: 'review', kind: 'approval' }],
    } });
    expect(definition.status()).toBe(201);
    const workflow = await definition.json();
    const started = await page.request.post(`/api/v1/workflows/${workflow.id}/runs`, {
      headers: { ...headers, 'Idempotency-Key': 'e2e-approval-history' }, data: { revision: workflow.revision, input: {} },
    });
    expect(started.status()).toBe(201);
    const run = await started.json();
    await page.goto(`/app/workflows/${workflow.id}/${run.id}`);
    const step = page.getByRole('row', { name: /review/ });
    await expect(step).toContainText('blocked');

    const email = 'workflow-reviewer@example.com';
    const invitation = await page.request.post('/api/v1/workspace/invitations', { headers, data: { email, role: 'admin' } });
    expect(invitation.status()).toBe(201);
    const reviewer = await playwright.request.newContext({ baseURL });
    try {
      const registered = await reviewer.post('/api/v1/auth/register', { data: {
        email, password: 'local reviewer fixture password', name: 'Workflow reviewer', invitation_token: (await invitation.json()).token,
      } });
      expect(registered.status()).toBe(200);
      const approved = await reviewer.post(`/api/v1/workflow-runs/${run.id}/steps/review/approval`, { headers, data: {} });
      expect(approved.status()).toBe(204);

      await expect(step).toContainText('succeeded');
      await expect(page.getByRole('button', { name: 'Cancel run' })).toHaveCount(0);
      await expect(page.getByRole('button', { name: 'Revoke approval' })).toHaveCount(0);

      const parentDefinition = await page.request.post('/api/v1/workflows', { headers, data: {
        name: 'Approval with dependent work', steps: [
          { id: 'child', kind: 'subflow', workflow_id: workflow.id, revision: workflow.revision },
          { id: 'delay', kind: 'delay', after: ['child'], seconds: 60 },
        ],
      } });
      expect(parentDefinition.status()).toBe(201);
      const parent = await parentDefinition.json();
      const parentStart = await page.request.post(`/api/v1/workflows/${parent.id}/runs`, {
        headers: { ...headers, 'Idempotency-Key': 'e2e-child-approval' }, data: { revision: parent.revision, input: {} },
      });
      expect(parentStart.status()).toBe(201);
      const parentRun = await parentStart.json();
      await page.goto(`/app/workflows/${parent.id}/${parentRun.id}`);
      await page.getByRole('button', { name: 'Open subflow' }).click();
      await expect(page).toHaveURL(new RegExp(`/app/workflows/${workflow.id}/[0-9a-f-]{36}$`));
      const childURL = page.url();
      const childID = new URL(childURL).pathname.split('/').pop();
      await expect(step).toContainText('blocked');
      await expect(step.getByRole('button', { name: 'Approve', exact: true })).toHaveCount(0);
      expect((await reviewer.post(`/api/v1/workflow-runs/${childID}/steps/review/approval`, { headers, data: {} })).status()).toBe(204);
      await expect(step).toContainText('succeeded');
      await expect(step.getByRole('button', { name: 'Revoke approval' })).toHaveCount(0);
      const selfRevocation = await page.request.post(`/api/v1/workflow-runs/${childID}/steps/review/approval`, { headers, data: { revoke: true } });
      expect(selfRevocation.status()).toBe(403);

      const context = await browser.newContext({ baseURL, storageState: await reviewer.storageState() });
      try {
        const childPage = await context.newPage();
        await childPage.goto(childURL);
        await expect(childPage.getByRole('row', { name: /review/ })).toContainText('succeeded');
        const revoke = childPage.getByRole('button', { name: 'Revoke approval' });
        await expect(revoke).toBeVisible();
        const result = childPage.waitForResponse(response =>
          new URL(response.url()).pathname === `/api/v1/workflow-runs/${childID}/steps/review/approval` &&
          response.request().method() === 'POST',
        );
        await revoke.click();
        expect((await result).status()).toBe(204);
        await expect(revoke).toHaveCount(0);
      } finally {
        await context.close();
      }
      expect((await page.request.post(`/api/v1/workflow-runs/${parentRun.id}/cancel`, { headers })).status()).toBe(204);
    } finally {
      await reviewer.dispose();
    }
  });

  test('operator can read installation deletion history and issue approval-only tokens', async ({ page }) => {
    await page.goto('/app/settings/account');
    const history = page.getByRole('region', { name: 'Installation deletion history' });
    await expect(history.getByText('No workspace deletions recorded.')).toBeVisible();
    const created = await page.request.post('/api/v1/workspaces', { data: { name: 'Disposable' } });
    expect(created.status()).toBe(201);
    const { id } = await created.json();
    const removed = await page.request.delete('/api/v1/workspace?confirm=Disposable', {
      headers: { 'X-WrongEndpoint-Workspace': id },
    });
    expect(removed.status()).toBe(204);
    await page.reload();
    await expect(history).toContainText(id);
    await expect(history).toContainText(removed.headers()['x-request-id']!);
    await expect(history).not.toContainText('Disposable');
    await expectAccessible(page, 'installation audit');

    await page.goto('/app/settings/tokens');
    await page.getByRole('button', { name: 'New token' }).click();
    await expect(page.getByLabel('destinations:verify', { exact: true })).toBeVisible();
    await page.getByLabel('Name', { exact: true }).fill('Audited agent');
    await page.getByLabel('Require independent approval for writes').check();
    await page.getByRole('button', { name: 'Read only', exact: true }).click();
    await expect(page.getByLabel('replays:release-original', { exact: true })).not.toBeChecked();
    await page.getByRole('button', { name: 'Create token' }).click();
    await page.getByRole('button', { name: 'Done' }).click();
    await page.reload();
    await expect(page.getByRole('row').filter({ hasText: 'Audited agent' })).toContainText('Approval required');
    await expectAccessible(page, 'agent token settings');
  });

  test('manage environments and rotate an auth profile credential', async ({ page, baseURL }) => {
    await page.goto('/app/settings/environments');
    await page.getByLabel('Environment name').fill('Profile staging');
    await page.getByRole('button', { name: 'Create environment' }).click();
    await expect(page.getByText('Profile staging', { exact: true })).toBeVisible();
    await page.getByRole('tab', { name: 'Secrets' }).click();
    await page.getByRole('button', { name: 'New credential' }).click();
    let dialog = page.getByRole('dialog');
    await dialog.getByLabel('Credential name').fill('Profile credential');
    await dialog.getByLabel('Token', { exact: true }).fill('synthetic-profile-value');
    await dialog.getByRole('button', { name: 'Create credential' }).click();
    await expect(dialog).toBeHidden();
    await page.getByRole('button', { name: 'New auth profile' }).click();
    dialog = page.getByRole('dialog');
    await dialog.getByLabel('Profile name').fill('Profile receiver');
    await dialog.getByLabel('Allowed origin').fill(baseURL!);
    await dialog.getByLabel('Credential revision').selectOption({ label: 'Profile credential · revision 1' });
    await dialog.getByRole('button', { name: 'Save profile' }).click();
    await expect(dialog).toBeHidden();
    await page.reload();
    await expect(page.getByText('Profile receiver', { exact: true })).toBeVisible();
    await expect(page.getByText('synthetic-profile-value')).toHaveCount(0);
    await page.getByRole('button', { name: 'Rotate Profile credential' }).click();
    await dialog.getByLabel('Token', { exact: true }).fill('synthetic-profile-replacement');
    await dialog.getByRole('button', { name: 'Rotate credential', exact: true }).click();
    await expect(dialog).toBeHidden();
    await expect(page.getByRole('button', { name: 'Test Profile receiver' })).toBeDisabled();
    await page.getByRole('button', { name: 'Edit Profile receiver' }).click();
    await dialog.getByRole('button', { name: 'Save profile' }).click();
    await expect(page.getByRole('button', { name: 'Test Profile receiver' })).toBeEnabled();
    const who = await (await page.request.get('/api/v1/auth/me')).json();
    const headers = { 'X-WrongEndpoint-Workspace': who.workspaces[0].id };
    const create = async (path: string, data: object) => {
      const response = await page.request.post(`/api/v1${path}`, { headers, data });
      expect(response.status()).toBe(201);
      return response.json();
    };
    const mock = await create('/mocks', { name: 'Profile proof receiver' });
    const verified = await create('/destinations', { name: 'Paginated verified receiver', url: mock.url });
    await create(`/mocks/${mock.id}/rules`, { name: 'Ownership proof', method: 'POST', path: '/', responses: [
      { status: 204, headers: { 'X-Wrongendpoint-Verification': verified.verification_code } },
    ] });
    await page.goto(`/app/destinations/${verified.id}`);
    await page.getByRole('button', { name: 'Verify now' }).click();
    await expect.poll(async () => {
      const response = await page.request.get(`/api/v1/destinations/${verified.id}`, { headers });
      return (await response.json()).verification_method;
    }).toBe('challenge');
    await page.goto('/app/settings/environments');
    await page.getByRole('tab', { name: 'Secrets' }).click();
    const newer: string[] = [];
    try {
      for (let start = 0; start < 50; start += 10) {
        const rows = await Promise.all(Array.from({ length: 10 }, (_, offset) => {
          const i = start + offset;
          return create('/destinations', { name: `Unverified profile picker fixture ${i}`, url: `${mock.url}/other-${i}` });
        }));
        newer.push(...rows.map(row => row.id));
      }
      await page.getByRole('button', { name: 'Test Profile receiver' }).click();
      await expect(dialog.getByLabel('Verified destination')).toContainText('No verified destinations');
      await dialog.getByRole('button', { name: 'Next destinations' }).click();
      const picker = dialog.getByLabel('Verified destination');
      await expect(picker.locator('option').filter({ hasText: 'Paginated verified receiver' })).toHaveCount(1);
      await picker.selectOption({ label: 'Paginated verified receiver' });
      await expect(dialog.getByRole('button', { name: 'Send test request' })).toBeEnabled();
      await expectAccessible(page, 'paginated profile receiver picker');
      await dialog.getByRole('button', { name: 'Send test request' }).click();
      await dialog.getByRole('button', { name: 'Reveal test outcome' }).click();
      await expect(dialog.getByRole('status')).toContainText('HTTP 204');
      await dialog.getByRole('button', { name: 'Done', exact: true }).click();
    } finally {
      for (let start = 0; start < newer.length; start += 10) {
        await Promise.all(newer.slice(start, start + 10).map(id =>
          page.request.delete(`/api/v1/destinations/${id}`, { headers, timeout: 5000 })));
      }
    }
    await expectAccessible(page, 'environment secrets and auth profiles');
  });

  test('create an endpoint, receive an event live and inspect it', async ({ page, request }) => {
    await page.goto('/app/inbox');
    await page.getByRole('button', { name: 'New endpoint' }).click();
    await page.getByLabel('Name').fill('GitHub staging');
    await page.getByLabel('Signature verification').selectOption('github');
    await page.getByLabel('Signing secret').fill('e2e-github-secret');
    await page.getByLabel('Key purpose').selectOption('test_signing');
    await page.getByRole('button', { name: 'Create endpoint' }).click();
    await expect(page.getByRole('heading', { name: 'Waiting for the first request' })).toBeVisible();
    state.endpointId = page.url().split('/').pop()!;
    state.endpointUrl = (await page.locator('.step code').first().textContent())!.trim();
    expect(state.endpointUrl).toContain('/in/');
    await expect(page.getByRole('status').filter({ hasText: 'Live' })).toBeVisible();
    await expectAccessible(page, 'onboarding');

    const res = await request.post(`${state.endpointUrl}/hooks/push?source=e2e&token=supersecret`, {
      headers: { 'Content-Type': 'application/json', Authorization: 'Bearer inbound-credential', 'X-GitHub-Event': 'push' },
      data: { ref: 'refs/heads/main', repository: { full_name: 'acme/checkout' }, commits: [{ id: 'abc123', message: 'Fix tax rounding' }], pusher: { email: 'dev@example.com' } },
    });
    expect(res.status()).toBe(200);
    const row = events(page).filter({ hasText: '/hooks/push' });
    await expect(row).toBeVisible();
    await expect(row).toContainText('missing');
    await row.getByRole('button').click();
    state.firstEvent = page.url().split('/').pop()!;

    const inspector = page.getByLabel('Request inspector');
    await expect(inspector.getByRole('group', { name: 'JSON document' })).toBeVisible();
    await expect(inspector.getByText('"acme/checkout"')).toBeVisible();
    await inspector.getByLabel('Search in payload').fill('tax');
    await expect(inspector.getByText('1 match')).toBeVisible();
    await inspector.getByLabel('Search in payload').fill('');
    await inspector.getByLabel('Go to JSON path').fill('commits[0].message');
    await inspector.getByLabel('Go to JSON path').press('Enter');
    await expect(inspector.locator('.pathbar').first()).toContainText('$.commits[0].message');
    await inspector.getByRole('button', { name: 'Raw' }).click();
    await expect(inspector.locator('pre.code')).toContainText('"ref":"refs/heads/main"');

    await inspector.getByRole('tab', { name: /Headers/ }).click();
    await expect(inspector.getByText('[REDACTED]').first()).toBeVisible();
    await expect(inspector.getByText('inbound-credential')).toHaveCount(0);
    await inspector.getByRole('tab', { name: /Query/ }).click();
    await expect(inspector.getByText('supersecret')).toHaveCount(0);

    await inspector.getByRole('tab', { name: /Verification/ }).click();
    await expect(inspector.getByText('Signature missing').first()).toBeVisible();
    await expect(inspector).toContainText('X-Hub-Signature-256 header is absent');
    await inspector.getByRole('tab', { name: 'Timeline' }).click();
    await expect(inspector).toContainText('Request received');
    await expect(inspector).toContainText('Response sent');
    await expectAccessible(page, 'inbox with inspector');
  });

  test('a project deletion dialog can be dismissed without removing the project', async ({ page }) => {
    await page.goto('/app/settings/projects');
    await page.getByRole('textbox', { name: 'Project name' }).fill('Walkthrough project');
    await page.getByRole('button', { name: 'Add project' }).click();
    const opener = page.getByRole('button', { name: 'Delete project Walkthrough project' });
    await opener.click();
    await expect(page.getByRole('dialog')).toContainText('Its resources are kept');
    await page.keyboard.press('Escape');
    await expect(opener).toBeFocused();
  });

  test('closed mobile navigation has no offscreen tab stops and Escape returns focus', async ({ page }) => {
    await page.setViewportSize({ width: 390, height: 800 });
    await page.goto('/app/inbox');
    const opener = page.getByRole('button', { name: 'Open navigation' });
    await expect(opener).toBeVisible();
    await expect(page.getByRole('navigation', { name: 'Main' })).toHaveCount(0);
    await opener.focus();
    await page.keyboard.press('Enter');
    const nav = page.getByRole('dialog', { name: 'Navigation' });
    await expect(nav.getByRole('button', { name: 'Close navigation' })).toBeFocused();
    await page.keyboard.press('Escape');
    await expect(nav).toHaveCount(0);
    await expect(opener).toBeFocused();
  });

  test('product navigation opens registered pages by section and retains a filtered bookmark', async ({ page }) => {
    await page.goto('/app/deliveries?status=dead');
    const nav = page.getByRole('navigation', { name: 'Main' });
    for (const [section, label] of [
      ['Develop', 'Mocks'], ['Automate', 'Routes'], ['Verify', 'Tests'], ['Operate', 'Deliveries'], ['Manage', 'Settings'],
    ]) {
      const link = nav.getByRole('group', { name: section }).getByRole('link', { name: label, exact: true });
      await link.focus();
      await page.keyboard.press('Enter');
      await expect(page.getByRole('heading', { level: 1, name: label, exact: true })).toBeVisible();
      await expect(link).toHaveAttribute('aria-current', 'page');
    }

    await page.keyboard.press('ControlOrMeta+k');
    const box = page.getByRole('combobox', { name: 'Go to a page, endpoint or mock' });
    await box.fill('dead letters');
    await box.press('Enter');
    await page.reload();
    await expect(page).toHaveURL(/\/app\/deliveries\?status=dead$/);
    await expect(page.getByRole('tab', { name: /Dead letters/ })).toHaveAttribute('aria-selected', 'true');

    await page.setViewportSize({ width: 320, height: 568 });
    await page.getByRole('button', { name: 'Open navigation' }).click();
    const drawer = page.getByRole('dialog', { name: 'Navigation' });
    await expectAccessible(page, 'narrow product navigation');
    expect(await drawer.evaluate(d => d.scrollWidth <= d.clientWidth)).toBe(true);
    await drawer.getByRole('group', { name: 'Manage' }).getByRole('link', { name: 'Settings' }).click();
    await expect(drawer).toHaveCount(0);
    await expect(page.getByRole('tab', { name: 'Workspace', exact: true })).toHaveAttribute('aria-selected', 'true');
  });

  test('viewer bookmarks survive sign-in and privileged settings stay out of the palette', async ({ page, browser }) => {
    const who = await (await page.request.get('/api/v1/auth/me')).json();
    const headers = { 'X-WrongEndpoint-Workspace': who.workspaces[0].id };
    const email = 'navigation-viewer@example.com';
    const password = 'viewer browser password';
    const invitation = await page.request.post('/api/v1/workspace/invitations', { headers, data: { email, role: 'viewer' } });
    expect(invitation.status()).toBe(201);
    const context = await browser.newContext();
    try {
      const viewer = await context.newPage();
      const registration = await viewer.request.post('/api/v1/auth/register', {
        data: { email, name: 'Navigation viewer', password, invitation_token: (await invitation.json()).token },
      });
      expect(registration.status()).toBe(200);
      await context.clearCookies();
      await viewer.goto('/app/deliveries?status=dead');
      await viewer.getByLabel('Email').fill(email);
      await viewer.getByLabel('Password').fill(password);
      await viewer.getByRole('button', { name: 'Sign in', exact: true }).click();
      await expect(viewer).toHaveURL(/\/app\/deliveries\?status=dead$/);
      await expect(viewer.getByRole('heading', { name: 'Deliveries', exact: true })).toBeVisible();
      await viewer.keyboard.press('ControlOrMeta+k');
      const palette = viewer.getByRole('dialog', { name: 'Search and commands' });
      await expect(palette.getByRole('option', { name: /Workspace settings/ })).toBeVisible();
      await expect(palette.getByRole('option', { name: /Audit log|Alerts/ })).toHaveCount(0);
      await viewer.goto('/app/settings/audit');
      await expect(viewer.getByRole('heading', { name: 'Page not found' })).toBeVisible();
      expect((await viewer.request.get('/api/v1/audit-log', { headers })).status()).toBe(403);
    } finally {
      await context.close();
    }
  });

  test('the event permalink has a page heading', async ({ page }) => {
    await page.goto(`/app/events/${state.firstEvent}`);
    await expect(page.getByRole('heading', { level: 1 })).toHaveText('Event details');
    await page.getByRole('tab', { name: 'Verification' }).click();
    await expect(page.getByRole('heading', { level: 2, name: 'Verification details' })).toBeVisible();
    const outline = await new AxeBuilder({ page }).withRules(['heading-order']).analyze();
    expect(outline.violations).toEqual([]);
  });

  test('a signed sample event verifies; revealing originals is explicit', async ({ page }) => {
    await page.goto('/app/tests/send');
    await page.getByLabel('Sample payload').selectOption('github.push');
    await page.getByLabel('Send to endpoint').selectOption({ label: 'GitHub staging' });
    await page.getByLabel('Signature').selectOption('endpoint');
    await page.getByRole('button', { name: 'Send event' }).click();
    await expect(page.getByRole('status').filter({ hasText: 'Event captured' })).toContainText('Verified');
    await expectAccessible(page, 'send event');
    await page.getByRole('link', { name: 'Open the event in the inspector' }).click();
    const inspector = page.locator('.page');
    await expect(inspector.getByText('Verified').first()).toBeVisible();
    await inspector.getByRole('tab', { name: /Verification/ }).click();
    await expect(inspector).toContainText('hmac-sha256');

    await page.goto(`/app/events/${state.firstEvent}`);
    await page.getByRole('tab', { name: /Headers/ }).click();
    await page.getByRole('button', { name: 'More actions' }).click();
    await page.getByRole('menuitem', { name: 'Reveal original values' }).click();
    await expect(page.getByText('Bearer inbound-credential')).toBeVisible();
    await expect(page.getByText('written to the audit log')).toBeVisible();
  });

  test('mock endpoint: rules, templated responses, verification', async ({ page, request }) => {
    await page.goto('/app/mocks');
    await page.getByRole('button', { name: 'New mock' }).first().click();
    await page.getByLabel('Name').fill('Receiver');
    await page.getByRole('button', { name: 'Create mock' }).click();
    await expect(page.getByRole('heading', { name: /Receiver/ })).toBeVisible();
    state.mockUrl = (await page.locator('.page-head .mono').first().textContent())!.trim();

    const addRule = async (method: string, rulePath: string, status: string, body: string, template = false) => {
      await page.getByRole('button', { name: 'New rule' }).first().click();
      const dialog = page.getByRole('dialog');
      await dialog.getByLabel('Method').selectOption(method);
      await dialog.getByLabel('Path', { exact: true }).fill(rulePath);
      await dialog.getByLabel('Status').fill(status);
      await dialog.getByLabel('Body', { exact: true }).fill(body);
      if (template) await dialog.getByLabel(/Template: evaluate/).check();
      await dialog.getByRole('button', { name: 'Add rule' }).click();
      await expect(dialog).toBeHidden();
    };
    await addRule('POST', '/ok', '200', '{"received": true}');
    await addRule('POST', '/broken', '500', '{"error": "always fails"}');
    await addRule('GET', '/users/{id}', '200', '{"id": "{{ params.id }}", "name": "User {{ params.id }}"}', true);
    await expect(page.getByRole('row').filter({ hasText: '/users/{id}' })).toBeVisible();
    await expectAccessible(page, 'mock rules');

    const user = await request.get(`${state.mockUrl}/users/42`);
    expect(await user.json()).toEqual({ id: '42', name: 'User 42' });
    expect((await request.get(`${state.mockUrl}/nothing`)).status()).toBe(404);

    await page.getByRole('tab', { name: 'Requests' }).click();
    await expect(events(page).filter({ hasText: '/users/42' })).toBeVisible();
    await page.getByRole('tab', { name: 'Verify' }).click();
    await page.getByLabel('Method').selectOption('GET');
    await page.getByLabel('Path pattern').fill('/users/{id}');
    await page.getByLabel('Expectation').selectOption('exactly');
    await page.getByLabel('Number of requests').fill('1');
    await page.getByRole('button', { name: 'Verify requests' }).click();
    await expect(page.getByRole('status').filter({ hasText: 'Passed' })).toContainText('1 matching request');
  });

  test('destinations, a route with a transformation and a dry run, then delivery', async ({ page, request }) => {
    const createDestination = async (name: string, url: string) => {
      await page.goto('/app/destinations');
      await page.getByRole('button', { name: 'New destination' }).first().click();
      const dialog = page.getByRole('dialog');
      await dialog.getByLabel('Name').fill(name);
      await dialog.getByLabel('URL').fill(url);
      await dialog.getByLabel('Maximum attempts').fill('2');
      await dialog.getByLabel('First retry after (ms)').fill('300');
      await dialog.getByRole('button', { name: 'Create destination' }).click();
      await expect(page.getByRole('heading', { name })).toBeVisible();
    };
    await createDestination('Order service', `${state.mockUrl}/ok`);
    await expect(page.getByLabel('Destination detail').getByText('Ownership proof')).toBeVisible();
    await page.getByRole('button', { name: 'Send test request' }).click();
    await expect(page.getByRole('heading', { name: 'Test request' })).toBeVisible();
    await expect(page.getByLabel('Destination detail').getByText('200').first()).toBeVisible();
    await createDestination('Broken service', `${state.mockUrl}/broken`);

    await page.goto(`/app/inbox/${state.endpointId}/settings?tab=routes`);
    await page.getByRole('button', { name: 'New route' }).click();
    const dialog = page.getByRole('dialog');
    await dialog.getByLabel('Name').fill('Pushes to services');
    await dialog.getByRole('button', { name: 'Order service' }).click();
    await dialog.getByRole('button', { name: 'Broken service' }).click();
    await dialog.getByLabel('Expression (CEL)').fill('headers["x-github-event"] == "push"');
    await dialog.getByRole('button', { name: 'CEL expression' }).click();
    await dialog.getByLabel('Body expression').fill('{"repo": body.repository.full_name, "ref": body.ref}');
    await dialog.getByLabel('Event for the dry run').selectOption({ index: 1 });
    await dialog.getByRole('button', { name: 'Run', exact: true }).click();
    await expect(dialog.getByText('Matches', { exact: true })).toBeVisible();
    await expect(dialog.getByText('Nothing was sent.')).toBeVisible();
    await expect(dialog.locator('.json').getByText('"repo"')).toBeVisible();
    await dialog.getByRole('button', { name: 'Create route' }).click();
    await expect(page.getByRole('row').filter({ hasText: 'Pushes to services' })).toBeVisible();
    await expectAccessible(page, 'endpoint routes');

    const who = await (await page.request.get('/api/v1/auth/me')).json();
    const producerKey = 'e2e-route-producer-secret';
    const key = await page.request.post(`/api/v1/endpoints/${state.endpointId}/secrets`, {
      headers: { 'X-WrongEndpoint-Workspace': who.workspaces[0].id },
      data: { label: 'Route fixture producer', secret: producerKey, use_class: 'verification_only' },
    });
    expect(key.status()).toBe(201);
    const body = JSON.stringify({ ref: 'refs/heads/release', repository: { full_name: 'acme/checkout' } });
    const signature = 'sha256=' + createHmac('sha256', producerKey).update(body).digest('hex');
    const capture = await request.post(state.endpointUrl, {
      headers: { 'Content-Type': 'application/json', 'X-GitHub-Event': 'push', 'X-Hub-Signature-256': signature },
      data: body,
    });
    expect(capture.status()).toBe(200);
    await page.goto('/app/deliveries');
    await expect(page.getByRole('row').filter({ hasText: 'Order service' }).getByText('Delivered')).toBeVisible();
    await expect(page.getByRole('row').filter({ hasText: 'Broken service' }).getByText('Dead letter')).toBeVisible({ timeout: 20_000 });
    await page.getByRole('row').filter({ hasText: 'Broken service' }).click();
    const detail = page.getByLabel('Delivery detail');
    await expect(detail.getByText('Attempt 2')).toBeVisible();
    await expect(detail).toContainText('maximum number of attempts');
    await expect(detail.getByText('"always fails"').first()).toBeVisible();
    await expectAccessible(page, 'deliveries');

    await page.getByRole('row').filter({ hasText: 'Order service' }).click();
    await detail.getByRole('button', { name: 'Request' }).first().click();
    await expect(detail.getByText('X-Wrongendpoint-Delivery-Id')).toBeVisible();
  });

  test('a dead ordered delivery offers a reviewed replay', async ({ page, request }) => {
    const me = await (await page.request.get('/api/v1/auth/me')).json();
    const headers = { 'X-WrongEndpoint-Workspace': me.workspaces[0].id };
    const endpoint = await page.request.post('/api/v1/endpoints', { headers, data: { name: 'Ordered replay source' } });
    expect(endpoint.status()).toBe(201);
    const ep = await endpoint.json();
    const receiver = await page.request.post('/api/v1/destinations', { headers, data: {
      name: 'Ordered receiver', url: `${state.mockUrl}/broken`, retry_policy: { max_attempts: 1 },
    } });
    expect(receiver.status()).toBe(201);
    const destination = await receiver.json();
    const route = await page.request.post('/api/v1/routes', { headers, data: {
      name: 'Ordered replay', endpoint_id: ep.id, destination_ids: [destination.id],
      gateway: { mode: 'single', ordered: true, key: "'orders'" },
    } });
    expect(route.status()).toBe(201);
    expect((await request.post(ep.url)).status()).toBe(200);
    await page.goto('/app/deliveries');
    const row = page.getByRole('row').filter({ hasText: 'Ordered receiver' });
    await expect(row).toContainText('Dead letter');
    await row.click();
    const detail = page.getByLabel('Delivery detail');
    await expect(detail.getByRole('button', { name: 'Replay', exact: true })).toBeVisible();
    await expect(detail.getByRole('button', { name: 'Retry', exact: true })).toHaveCount(0);
  });

  test('Gateway can resolve an ordered hold after the delivery is purged', async ({ page, request }) => {
    const me = await (await page.request.get('/api/v1/auth/me')).json();
    const headers = { 'X-WrongEndpoint-Workspace': me.workspaces[0].id };
    async function create(path: string, data: object) {
      const response = await page.request.post(`/api/v1${path}`, { headers, data });
      expect(response.status()).toBe(201);
      return response.json();
    }
    const mock = await create('/mocks', { name: 'Ambiguous receiver fixture' });
    await create(`/mocks/${mock.id}/rules`, {
      name: 'Drop the response', method: 'POST', path: '/', responses: [{ status: 200, fault: 'close_connection' }],
    });
    const destination = await create('/destinations', { name: 'Ambiguous receiver', url: mock.url });
    const endpoint = await create('/endpoints', { name: 'Ordered hold source' });
    await create('/routes', {
      name: 'Ordered hold route', endpoint_id: endpoint.id, destination_ids: [destination.id],
      gateway: { mode: 'single', ordered: true, key: "'holds'" },
    });
    const capture = await request.post(endpoint.url);
    expect(capture.status()).toBe(200);
    const event = capture.headers()['x-wrongendpoint-event-id'];
    expect(event).toBeTruthy();

    await page.goto('/app/gateway');
    await page.getByRole('tab', { name: 'Holds', exact: true }).click();
    const hold = page.getByRole('row', { name: /Ordered hold route/ });
    await expect(hold).toContainText('Delivery retained');
    expect((await page.request.delete(`/api/v1/events/${event}`, { headers })).status()).toBe(204);
    await expect(hold).toContainText('Delivery purged');
    await page.setViewportSize({ width: 320, height: 568 });
    await expectAccessible(page, 'purged gateway hold');
    await hold.getByRole('button', { name: 'Skip hold' }).click();
    await page.getByRole('button', { name: 'Skip delivery' }).click();
    await expect(hold).toHaveCount(0);
  });

  test('a destination circuit gates delivery and can be disabled', async ({ page, request }) => {
    await page.goto('/app/destinations');
    await page.getByRole('button', { name: 'New destination' }).first().click();
    const dialog = page.getByRole('dialog');
    await dialog.getByLabel('Name').fill('Circuit fixture');
    await dialog.getByLabel('URL').fill(`${state.mockUrl}/broken`);
    await dialog.getByLabel('Circuit failure threshold').fill('1');
    await dialog.getByLabel('Circuit cooldown (seconds)').fill('60');
    await dialog.getByRole('button', { name: 'Create destination' }).click();
    await expect(page.getByText('closed · 1 failure · 60s cooldown')).toBeVisible();
    const id = page.url().split('/').pop()!;
    const who = await (await page.request.get('/api/v1/auth/me')).json();
    const headers = { 'X-WrongEndpoint-Workspace': who.workspaces[0].id };
    const ep = await (await page.request.post('/api/v1/endpoints', { headers, data: { name: 'Circuit source' } })).json();
    const route = await page.request.post('/api/v1/routes', { headers, data: { name: 'Circuit route', endpoint_id: ep.id, destination_ids: [id] } });
    expect(route.status()).toBe(201);
    expect((await request.post(ep.url, { data: 'start' })).status()).toBe(200);
    await expect.poll(async () => (await (await page.request.get('/api/v1/destinations/'+id, { headers })).json()).health.circuit_state).toBe('open');
    await page.reload();
    await expect(page.getByText('open · 1 failure · 60s cooldown')).toBeVisible();
    await page.getByRole('button', { name: 'Edit', exact: true }).click();
    await dialog.getByLabel('Circuit failure threshold').fill('0');
    await dialog.getByRole('button', { name: 'Save', exact: true }).click();
    await expect(page.getByLabel('Destination detail').getByText('disabled', { exact: true })).toBeVisible();
    await archiveFixtureDestination(page, headers, id);
  });

  test('administrator manages an alert and sees its firing history', async ({ page, request }) => {
    const who = await (await page.request.get('/api/v1/auth/me')).json();
    const headers = { 'X-WrongEndpoint-Workspace': who.workspaces[0].id };
    const create = async (path: string, data: object) => {
      const res = await page.request.post('/api/v1'+path,{headers,data}); expect(res.status()).toBe(201); return res.json();
    };
    const subject = await create('/destinations',{name:'Monitored alert sink',url:state.mockUrl+'/broken'});
    const target = await create('/destinations',{name:'Alert receiver',url:state.mockUrl+'/ok'});
    const ep = await create('/endpoints',{name:'Alert source'});
    await create('/routes',{name:'Alert fixture route',endpoint_id:ep.id,destination_ids:[subject.id]});
    expect((await request.post(ep.url,{data:'alarm'})).status()).toBe(200);
    await expect.poll(async ()=>(await(await page.request.get('/api/v1/destinations/'+subject.id,{headers})).json()).health.consecutive_failures).toBeGreaterThan(0);
    await page.goto('/app/settings/alerts');
    await page.getByRole('button',{name:'New alert rule'}).click();
    const dialog=page.getByRole('dialog');
    await dialog.getByLabel('Rule name').fill('Notify operations');
    await dialog.getByLabel('Monitored destination ID').fill(subject.id);
    await dialog.getByLabel('Notification destination ID').fill(target.id);
    await dialog.getByLabel('Alert format').selectOption('slack');
    await dialog.getByRole('button',{name:'Save rule'}).click();
    await expect(page.getByText(/destination_failing · observed .* · sent/)).toBeVisible({timeout:15000});
    await page.getByRole('button',{name:'Edit Notify operations'}).click();
    await dialog.getByLabel('Rule enabled').uncheck();await dialog.getByRole('button',{name:'Save rule'}).click();
    await expect(page.getByRole('listitem').filter({hasText:'Notify operations'})).toContainText('disabled');
    await page.getByRole('button',{name:'Delete Notify operations'}).click();
    await dialog.getByRole('button',{name:'Delete rule'}).click();
    await expect(page.getByRole('button',{name:'Edit Notify operations'})).toHaveCount(0);
    await expect(page.getByText(/destination_failing · observed .* · sent/)).toBeVisible();
    await archiveFixtureDestination(page, headers, subject.id);
  });

  test('editing a destination URL to a new origin asks for credentials again', async ({ page }) => {
    await page.goto('/app/destinations');
    await page.getByRole('button', { name: 'New destination' }).first().click();
    const dialog = page.getByRole('dialog');
    await dialog.getByLabel('Name').fill('Auth service');
    await dialog.getByLabel('URL').fill(`${state.mockUrl}/ok`);
    await dialog.getByLabel('Method').selectOption('bearer');
    await dialog.getByLabel('Token').fill('e2e-credential-token');
    await dialog.getByRole('button', { name: 'Create destination' }).click();
    await expect(page.getByRole('heading', { name: 'Auth service' })).toBeVisible();
    await page.getByRole('button', { name: 'Send test request' }).click();
    await expect(page.getByText('Protected response', { exact: true })).toBeVisible();
    await expect(page.getByText('The request used protected credentials. Receiver output is withheld.')).toBeVisible();
    await expectAccessible(page, 'protected destination test');

    await page.getByRole('button', { name: 'Edit' }).click();
    await expect(dialog.getByTestId('new-origin-auth')).toBeHidden();
    const moved = new URL(state.mockUrl);
    moved.hostname = moved.hostname === 'localhost' ? '127.0.0.1' : 'localhost';
    await dialog.getByLabel('URL').fill(`${moved.origin}/hook`);
    await expect(dialog.getByTestId('new-origin-auth')).toContainText('different origin');
    const token = dialog.getByLabel('Token');
    await expect(token).toBeVisible();
    await expect(token).toHaveAttribute('required', '');
    for (const [method, labels] of [['basic', ['User name', 'Password']], ['header', ['Header name', 'Header value']], ['hmac', ['Signing secret']]] as const) {
      await dialog.getByLabel('Method').selectOption(method);
      for (const label of labels) await expect(dialog.getByLabel(label)).toHaveAttribute('required', '');
      await expect(dialog.getByRole('button', { name: 'Save' })).toBeDisabled();
    }
    await dialog.getByLabel('Method').selectOption('bearer');
    await token.fill('credential-for-new-origin');
    await expectAccessible(page, 'destination edit with new origin');
    await dialog.getByRole('button', { name: 'Save' }).click();
    await expect(dialog).toBeHidden();
    await expect(page.getByLabel('Destination detail')).toContainText('Bearer');
  });

  test('two editors cannot overwrite a destination changed after the form opened', async ({ page }) => {
    await page.goto('/app/destinations');
    const headers = { 'X-WrongEndpoint-Workspace': await page.evaluate(() => localStorage.getItem('we.workspace')!) };
    const create = await page.request.post('/api/v1/destinations', { headers, data: { name: 'Concurrent edit', url: state.mockUrl + '/hooks' } });
    expect(create.status()).toBe(201);
    const { id } = await create.json();
    await page.goto(`/app/destinations/${id}`);
    await page.getByRole('button', { name: 'Edit', exact: true }).click();
    const form = page.getByRole('dialog');
    await form.getByLabel('Name', { exact: true }).fill('First save');
    const sent = page.waitForRequest(r => r.method() === 'PATCH' && r.url().endsWith(`/destinations/${id}`));
    await form.getByRole('button', { name: 'Save', exact: true }).click();
    expect((await sent).headers()['if-match']).toMatch(/^".+"$/);
    await expect(form).toBeHidden();
    await page.getByRole('button', { name: 'Edit', exact: true }).click();
    await form.getByLabel('Name', { exact: true }).fill('Unsent draft');
    const concurrent = await page.request.patch(`/api/v1/destinations/${id}`, { headers, data: { name: 'Other editor' } });
    expect(concurrent.status()).toBe(200);
    await form.getByRole('button', { name: 'Save', exact: true }).click();
    const conflict = page.getByRole('dialog', { name: 'Changed by someone else' });
    await expect(conflict).toBeVisible();
    await conflict.getByRole('button', { name: 'Keep draft' }).click();
    await expect(form.getByRole('button', { name: 'Save', exact: true })).toBeFocused();
    await expect(form.getByLabel('Name', { exact: true })).toHaveValue('Unsent draft');
    await form.getByRole('button', { name: 'Save', exact: true }).click();
    await conflict.getByRole('button', { name: 'Reload' }).click();
    await expect(page.getByRole('heading', { name: 'Other editor' })).toBeVisible();
  });

  test('retry a dead letter, replay an event with a preview, see provenance', async ({ page }) => {
    await page.goto('/app/deliveries?status=dead');
    await page.getByRole('row').filter({ hasText: 'Broken service' }).click();
    const detail = page.getByLabel('Delivery detail');
    await detail.getByRole('button', { name: 'Retry' }).click();
    await expect(page.getByText('queued again')).toBeVisible();
    await page.goto('/app/deliveries');
    await expect(page.getByRole('row').filter({ hasText: 'Broken service' }).filter({ hasText: '4/4' })).toBeVisible({ timeout: 20_000 });

    await page.goto(`/app/inbox/${state.endpointId}`);
    await events(page).filter({ hasText: '→ 2' }).first().getByRole('button').click();
    await page.getByRole('button', { name: 'Replay' }).click();
    const dialog = page.getByRole('dialog');
    await expect(dialog).toContainText('new deliveries');
    await expect(dialog.getByText('1 event → 2 deliveries')).toBeVisible();
    await dialog.getByRole('button', { name: 'One destination' }).click();
    await dialog.getByLabel('Destination').selectOption({ label: 'Order service' });
    await expect(dialog.getByText('1 event → 1 delivery')).toBeVisible();
    await dialog.getByLabel('Edit the request before sending').check();
    await dialog.getByLabel('Body').fill('{"edited": true}');
    await dialog.getByLabel(/Note/).fill('e2e replay');
    await dialog.getByRole('button', { name: /Replay \(1\)/ }).click();
    await expect(page.getByText('Replay started')).toBeVisible();
    await page.getByRole('tab', { name: /Deliveries/ }).click();
    await expect(page.getByLabel('Request inspector').getByText('replay', { exact: true }).first()).toBeVisible();

    await page.goto('/app/replays');
    const row = page.getByRole('row').filter({ hasText: 'e2e replay' });
    await expect(row).toContainText('edited');
    await expect(row).toContainText('Order service');
    await row.getByRole('link', { name: 'View deliveries' }).click();
    await expect(page.getByRole('row').filter({ hasText: 'Order service' }).getByText('Delivered')).toBeVisible();
    await expectAccessible(page, 'replay deliveries');
  });

  test('compare two events structurally', async ({ page }) => {
    await page.goto(`/app/inbox/${state.endpointId}`);
    const boxes = page.getByRole('checkbox', { name: /Select event/ });
    await boxes.nth(0).check();
    await boxes.nth(1).check();
    await page.getByRole('button', { name: 'Compare' }).click();
    await expect(page.getByRole('heading', { name: 'Compare events' })).toBeVisible();
    await expect(page.getByText(/\d+ body/)).toBeVisible();
    await expect(page.getByRole('cell', { name: '$.ref' }).first()).toBeVisible();
    await expectAccessible(page, 'compare');
  });

  test('save a captured event as a test, run it, and run the suite', async ({ page }) => {
    await page.goto(`/app/events/${state.firstEvent}`);
    await page.getByRole('button', { name: 'More actions' }).click();
    await page.getByRole('menuitem', { name: 'Save as test case' }).click();
    await expect(page).toHaveURL(/\/app\/tests\/cases\//);
    await expect(page.getByText('endpoint policy, signed on every run')).toBeVisible();
    await page.getByRole('button', { name: 'Run', exact: true }).click();
    await expect(page.getByRole('heading', { name: 'Passed' })).toBeVisible();
    await expect(page.getByRole('cell', { name: /verification\s+equals valid/ })).toBeVisible();
    await page.getByRole('button', { name: 'Run all' }).click();
    await expect(page.getByRole('status').filter({ hasText: 'Suite passed' })).toBeVisible();
    await expectAccessible(page, 'tests');
    await page.getByRole('tab', { name: 'Signature & schema tools' }).click();
    await page.getByLabel('Secret').fill('some-secret');
    await page.getByRole('button', { name: 'Generate' }).click();
    await expect(page.getByText('X-Hub-Signature-256: sha256=')).toBeVisible();
    await page.getByRole('button', { name: 'Validate' }).click();
    await expect(page.getByRole('status').filter({ hasText: 'Not valid' })).toContainText('/id');
  });

  test('original capture history requires an explicit audited read', async ({ page }) => {
    const me = await (await page.request.get('/api/v1/auth/me')).json();
    const headers = { 'X-WrongEndpoint-Workspace': me.workspaces[0].id };
    const created = await page.request.post(`/api/v1/events/${state.firstEvent}/test-case`, {
      headers, data: { name: 'Original capture history', include_sensitive_headers: true },
    });
    expect(created.status()).toBe(201);
    const { id } = await created.json();
    expect((await page.request.post(`/api/v1/test-cases/${id}/run`, { headers, data: {} })).status()).toBe(200);
    await page.goto(`/app/tests/cases/${id}`);
    const reveal = page.getByRole('button', { name: 'Reveal run history (audited)' });
    await expect(reveal).toBeVisible();
    await expect(page.getByRole('heading', { name: 'Passed' })).toHaveCount(0);
    await reveal.click();
    await expect(page.getByRole('heading', { name: 'Passed' })).toBeVisible();
    await expectAccessible(page, 'protected capture history');
  });

  test('operations dashboard, API reference and settings', async ({ page }) => {
    await page.goto('/app/operations');
    await expect(page.getByText('Events received')).toBeVisible();
    await expect(page.getByRole('img', { name: /Events and delivery attempts/ })).toBeVisible();
    await expect(page.getByRole('link', { name: /in the dead-letter queue/ })).toBeVisible();
    await expectAccessible(page, 'operations');

    await page.goto('/app/api');
    await page.getByLabel('Filter operations').fill('list-endpoints');
    await page.getByRole('button', { name: /\/endpoints List webhook endpoints/ }).click();
    await page.getByRole('button', { name: 'Send request' }).click();
    await expect(page.locator('.codeblock').filter({ hasText: '"has_more"' })).toContainText('GitHub staging');
    await expectAccessible(page, 'API reference');

    await page.goto('/app/settings/tokens');
    await page.getByRole('button', { name: 'New token' }).click();
    await page.getByLabel('Name').fill('ci');
    await page.getByRole('button', { name: 'Create token' }).click();
    await expect(page.getByTestId('token-secret')).toContainText(/^we_[a-z2-7]{20,}/);
    await page.getByRole('button', { name: 'Done' }).click();
    await expect(page.getByTestId('token-secret')).toHaveCount(0);
    const scopes = page.getByRole('row').filter({ hasText: 'ci' }).getByRole('cell', { name: '16 scopes', exact: true });
    await expect(scopes).toHaveAttribute('title', /\bconnectors:read\b/);
    await expect(scopes).toHaveAttribute('title', /\bproxy:read\b/);
    await expect(scopes).toHaveAttribute('title', /\bworkflows:read\b/);
    await expect(scopes).toHaveAttribute('title', /\bcontracts:read\b/);
    await expect(scopes).toHaveAttribute('title', /\bperformance:read\b/);
    await expectAccessible(page, 'tokens');

    await page.goto('/app/settings/audit');
    await expect(page.getByRole('cell', { name: 'replay.create' })).toBeVisible();
    await expect(page.getByRole('cell', { name: 'event.reveal' }).first()).toBeVisible();
    await expect(page.getByRole('row').filter({ hasText: '"name":"ci"' }).getByRole('cell', { name: 'token.create' })).toBeVisible();
    await page.goto('/app/settings/workspace');
    await expect(page.getByText('Events stored')).toBeVisible();
    await expectAccessible(page, 'settings');
    await page.goto('/app/settings/members');
    await page.getByLabel('Email address to invite').fill('teammate@example.com');
    await page.getByRole('button', { name: 'Create invitation' }).click();
    await expect(page.locator('.codeblock').filter({ hasText: '/invite/' })).toBeVisible();
  });

  test('keyboard: command palette and list navigation', async ({ page }) => {
    await page.goto(`/app/inbox/${state.endpointId}`);
    await expect(events(page).first()).toBeVisible();
    await page.keyboard.press('j');
    await expect(page).toHaveURL(new RegExp(`/app/inbox/${state.endpointId}/[0-9a-f-]{36}$`));
    const first = page.url();
    await page.keyboard.press('j');
    expect(page.url()).not.toBe(first);
    await page.keyboard.press('/');
    await expect(page.getByLabel('Search events')).toBeFocused();
    await page.getByLabel('Search events').fill('release');
    await expect(events(page)).toHaveCount(1);
    await page.keyboard.press('ControlOrMeta+k');
    const palette = page.getByRole('dialog', { name: 'Search and commands' });
    await palette.getByRole('combobox').fill('dead');
    await page.keyboard.press('Enter');
    await expect(page).toHaveURL(/\/app\/deliveries\?status=dead/);
  });

  test('keyboard and accessibility tree: menus, focus return from dialogs, announcements', async ({ page, request }) => {
    await page.goto(`/app/events/${state.firstEvent}`);
    const more = page.getByRole('button', { name: 'More actions' });
    await more.focus();
    await page.keyboard.press('Enter');
    const items = page.getByRole('menuitem');
    await expect(items.first()).toBeFocused();
    await page.keyboard.press('ArrowDown');
    await expect(items.nth(1)).toBeFocused();
    await page.keyboard.press('End');
    await expect(items.last()).toBeFocused();
    await page.keyboard.press('ArrowDown');
    await expect(items.first()).toBeFocused();
    await page.keyboard.press('Escape');
    await expect(page.getByRole('menu')).toHaveCount(0);
    await expect(more).toBeFocused();

    await page.goto('/app/settings/tokens');
    await expect(page.getByRole('button', { name: 'Revoke ci' })).toHaveCount(1);
    const revoke = page.getByRole('row').filter({ hasText: 'ci' }).getByRole('button', { name: /^Revoke/ });
    await revoke.focus();
    await page.keyboard.press('Enter');
    await expect(page.getByRole('dialog', { name: 'Revoke ci?' })).toBeVisible();
    await page.keyboard.press('Escape');
    await expect(page.getByRole('dialog')).toHaveCount(0);
    await expect(revoke).toBeFocused();
    await revoke.focus();
    await page.keyboard.press('ControlOrMeta+k');
    await expect(page.getByRole('dialog', { name: 'Search and commands' })).toBeVisible();
    await page.keyboard.press('Escape');
    await expect(revoke).toBeFocused();

    await page.route('**/api/v1/tokens/*', (route) =>
      route.request().method() === 'DELETE' ? route.fulfill({ status: 503, contentType: 'application/problem+json', body: JSON.stringify({ status: 503, detail: 'The service is temporarily unavailable.' }) }) : route.fallback(),
    );
    await revoke.click();
    await page.getByRole('dialog').getByRole('button', { name: 'Revoke token' }).click();
    await expect(page.getByTestId('toasts-errors')).toHaveAttribute('aria-live', 'assertive');
    await expect(page.getByTestId('toasts-errors')).toContainText('temporarily unavailable');
    await page.unroute('**/api/v1/tokens/*');

    await page.goto(`/app/inbox/${state.endpointId}`);
    await expect(page.getByRole('status').filter({ hasText: 'Live' })).toBeVisible();
    const res = await request.post(`${state.endpointUrl}/announced`, { data: { hello: 'screen reader' } });
    expect(res.status()).toBe(200);
    await expect(page.getByTestId('event-announcement')).toHaveText('New event: POST /announced');
    await expect(page.getByTestId('event-announcement')).toHaveAttribute('aria-live', 'polite');
  });

  test('states: offline banner, not-found, error and empty states', async ({ page, context }) => {
    await page.goto('/app/replays');
    await expect(page.getByRole('heading', { name: 'Replays' })).toBeVisible();
    await context.setOffline(true);
    await expect(page.getByRole('status').filter({ hasText: 'You are offline' })).toBeVisible();
    await context.setOffline(false);
    await expect(page.getByText('You are offline')).toHaveCount(0);
    await page.goto('/app/events/01900000-0000-7000-8000-000000000000');
    await expect(page.getByRole('alert')).toContainText('was not found');
    const who = await (await page.request.get('/api/v1/auth/me')).json();
    const unused = await page.request.post('/api/v1/destinations', {
      headers: { 'X-WrongEndpoint-Workspace': who.workspaces[0].id },
      data: { name: 'Unused delivery receiver', url: `${state.mockUrl}/ok` },
    });
    expect(unused.status()).toBe(201);
    const { id } = await unused.json();
    await page.goto(`/app/deliveries?status=cancelled&destination_id=${id}`);
    await expect(page.getByLabel('Filter by destination')).toHaveValue(id);
    await expect(page.getByRole('heading', { name: 'No deliveries' })).toBeVisible();
    await page.goto('/nope');
    await expect(page.getByRole('heading', { name: 'Page not found' })).toBeVisible();
    await page.route('**/api/v1/destinations?*', (route) => route.fulfill({ status: 503, contentType: 'application/problem+json', body: JSON.stringify({ status: 503, code: 'unavailable', detail: 'The service is temporarily unavailable.' }) }));
    await page.goto('/app/destinations');
    await expect(page.getByRole('alert')).toContainText('temporarily unavailable', { timeout: 20_000 });
    await page.unroute('**/api/v1/destinations?*');
    await page.getByRole('button', { name: 'Try again' }).click();
    await expect(page.getByRole('row').filter({ hasText: 'Order service' })).toBeVisible();
  });

  test('dark theme and mobile layout stay usable and accessible', async ({ browser }) => {
    const context = await browser.newContext({ storageState: ownerState, viewport: { width: 390, height: 800 }, colorScheme: 'dark' });
    const page = await context.newPage();
    await page.goto('/app/inbox');
    await expect(page.locator('html')).toHaveAttribute('data-theme', 'dark');
    await page.getByRole('link', { name: /GitHub staging/ }).click();
    await events(page).first().getByRole('button').click();
    await expect(page.getByRole('tab', { name: 'Payload' })).toBeVisible();
    await expectAccessible(page, 'mobile dark inspector');
    await page.getByRole('button', { name: 'Open navigation' }).click();
    await page.getByRole('link', { name: 'Operations' }).click();
    await expect(page.getByText('Events received')).toBeVisible();
    await expectAccessible(page, 'mobile dark operations');
    await context.close();

    const wide = await browser.newContext({ storageState: ownerState, viewport: { width: 1440, height: 900 }, colorScheme: 'dark' });
    const desktop = await wide.newPage();
    await desktop.goto('/app/inbox');
    await desktop.getByRole('link', { name: /GitHub staging/ }).click();
    await events(desktop).first().getByRole('button').click();
    await expect(desktop.getByRole('tab', { name: 'Payload' })).toBeVisible();
    await expectAccessible(desktop, 'desktop dark inspector');
    await wide.close();
  });

  test('page landmarks, headings, table headers and scrolling regions survive a narrow viewport', async ({ page }) => {
    await page.setViewportSize({ width: 390, height: 800 });
    for (const path of ['/app/inbox', '/app/routes', '/app/replays', '/app/deliveries', '/app/mocks', '/app/destinations', '/app/tests/cases', '/app/tests/runs', '/app/settings/workspace', '/app/settings/members', '/app/settings/tokens', '/app/settings/account']) {
      await page.goto(path);
      await expect(page.locator('main').getByRole('heading').first()).toBeVisible();
      const audit = await new AxeBuilder({ page }).withRules(['page-has-heading-one', 'heading-order', 'empty-table-header', 'region', 'scrollable-region-focusable']).analyze();
      expect.soft(audit.violations.map(v => v.id), path).toEqual([]);
    }
    await page.setViewportSize({ width: 320, height: 568 });
    await page.goto('/app/operations');
    await expect(page.getByRole('heading', { name: 'Storage' })).toBeVisible();
    const activity = page.locator('.panel').filter({ has: page.getByRole('heading', { name: 'Endpoints', exact: true }) });
    await expect(activity.getByRole('table')).toBeVisible();
    expect(await page.locator('.page-body').evaluate(el => el.scrollWidth <= el.clientWidth)).toBe(true);
    expect(await page.evaluate(() => document.documentElement.scrollWidth <= window.innerWidth)).toBe(true);
    await page.setViewportSize({ width: 390, height: 800 });
    await page.goto('/app/destinations');
    const link = page.getByRole('link', { name: 'Order service' });
    await link.focus();
    await page.keyboard.press('Enter');
    await expect(page.getByRole('heading', { name: 'Order service' })).toBeVisible();
  });

  test('an endpoint administrator restricts and reopens sender networks', async ({ page, request }) => {
    const me=await(await page.request.get('/api/v1/auth/me')).json();const headers={'X-WrongEndpoint-Workspace':me.workspaces[0].id};
    const ep=await(await page.request.post('/api/v1/endpoints',{headers,data:{name:'CIDR fixture'}})).json();
    await page.goto(`/app/inbox/${ep.id}/settings?tab=limits`);
    const field=page.getByLabel('Allowed sender CIDRs');
    await field.fill('192.0.2.0/24\n2001:db8::/32');await page.getByRole('button',{name:'Save changes',exact:true}).click();
    await expect.poll(async ()=>(await(await page.request.get('/api/v1/endpoints/'+ep.id,{headers})).json()).ip_allowlist).toEqual(['192.0.2.0/24','2001:db8::/32']);
    const blocked=await request.post(ep.url,{data:'blocked'});expect(blocked.status()).toBe(403);expect(blocked.headers()['x-wrongendpoint-event-id']).toBeUndefined();
    await field.fill('');await page.getByRole('button',{name:'Save changes',exact:true}).click();
    await expect.poll(async ()=>(await(await page.request.get('/api/v1/endpoints/'+ep.id,{headers})).json()).ip_allowlist).toEqual([]);
    expect((await request.post(ep.url,{data:'allowed'})).status()).toBe(200);
  });

  test('six provider policies and their sample payloads are available', async ({ page }) => {
    const me=await (await page.request.get('/api/v1/auth/me')).json();
    const headers={'X-WrongEndpoint-Workspace':me.workspaces[0].id};
    const templates=await (await page.request.get('/api/v1/templates',{headers})).json();
    for (const provider of ['slack','twilio','paddle','square','discord','sendgrid']) {
      await page.goto('/app/inbox');await page.getByRole('button',{name:'New endpoint'}).first().click();
      const dialog=page.getByRole('dialog');const name=`Verification fixture ${provider}`;
      await dialog.getByLabel('Name',{exact:true}).fill(name);await dialog.getByLabel('Signature verification').selectOption(provider);
      await expect(dialog.getByLabel(['discord','sendgrid'].includes(provider)?'Verification public key':'Signing secret')).toBeVisible();
      await dialog.getByRole('button',{name:'Create endpoint'}).click();await expect(page.getByRole('heading',{name,exact:true})).toBeVisible();
      const id=page.url().split('/').pop();const ep=await (await page.request.get('/api/v1/endpoints/'+id,{headers})).json();
      expect(ep.verification.provider).toBe(provider);expect(templates.some((t:{provider:string;body:string})=>t.provider===provider && t.body.length>0)).toBe(true);
    }
  });

  test('owner seals new events and sees the path-only search limit',async({page})=>{
    await page.goto('/app/settings/workspace');await page.getByRole('button',{name:'Seal new event payloads'}).click();await expect(page.getByRole('button',{name:'Stop sealing new events'})).toBeEnabled();
    try{const response=await page.request.post(state.endpointUrl+'/sealed-browser',{data:'unique-encrypted-browser-body'});expect(response.status()).toBe(200);const id=response.headers()['x-wrongendpoint-event-id'];expect(id).toBeTruthy();
      await page.goto('/app/inbox');await expect(page.getByText('For sealed events, search checks only the path.',{exact:true})).toBeVisible();const who=await(await page.request.get('/api/v1/auth/me')).json();const headers={'X-WrongEndpoint-Workspace':who.workspaces[0].id};const match=await(await page.request.get('/api/v1/events?q=sealed-browser',{headers})).json();expect(match.items.some((e:{id:string;payload_sealed:boolean})=>e.id===id&&e.payload_sealed)).toBe(true);const misses=await(await page.request.get('/api/v1/events?q=unique-encrypted-browser-body',{headers})).json();expect(misses.items).toEqual([]);
    }finally{await page.goto('/app/settings/workspace');await page.getByRole('button',{name:'Stop sealing new events'}).click();await expect(page.getByRole('button',{name:'Seal new event payloads'})).toBeEnabled()}
  });

  test('setup account issues a private link and a member redeems it once',async({page,browser,baseURL})=>{
    const email='reset-fixture@example.org';const who=await (await page.request.get('/api/v1/auth/me')).json();
    const invitation=await page.request.post('/api/v1/workspace/invitations',{headers:{'X-WrongEndpoint-Workspace':who.workspaces[0].id},data:{email,role:'member'}});expect(invitation.status()).toBe(201);
    const context=await browser.newContext({baseURL});try{
      const member=await context.newPage();expect((await member.request.post('/api/v1/auth/register',{data:{email,name:'Reset fixture',password:'original browser password',invitation_token:(await invitation.json()).token}})).status()).toBe(200);
      await page.goto('/account/reset-links');await page.getByLabel('Account email').fill(email);await page.getByRole('button',{name:'Create reset link'}).click();
      const link=await page.getByLabel('One-time reset link').inputValue();await expectAccessible(page,'reset link audit');
      await member.goto(link);await expect(member.getByLabel('New password',{exact:true})).toBeVisible();expect(new URL(member.url()).hash).toBe('');
      await expectAccessible(member,'reset password');await member.getByLabel('New password',{exact:true}).fill('changed browser password');await member.getByLabel('Confirm new password').fill('changed browser password');await member.getByRole('button',{name:'Set new password'}).click();await expect(member.getByRole('main').getByRole('status')).toContainText('Your password has changed');
      await member.goto(link);await expect(member.getByLabel('New password',{exact:true})).toBeVisible();await expect.poll(()=>new URL(member.url()).hash).toBe('');
      await member.goto('/login');await member.getByLabel('Email').fill(email);await member.getByLabel('Password',{exact:true}).fill('changed browser password');await member.getByRole('button',{name:'Sign in',exact:true}).click();await expect(member).toHaveURL(/\/app\/inbox/);
      await member.goto(link);await member.getByLabel('New password',{exact:true}).fill('not a valid second use');await member.getByLabel('Confirm new password').fill('not a valid second use');await member.getByRole('button',{name:'Set new password'}).click();await expect(member.getByRole('main').getByRole('alert')).toContainText('already used');
    }finally{await context.close()}
  });

  test('enroll an authenticator and sign in with a single-use recovery code', async ({ page }) => {
    const email = 'mfa-fixture@example.org', password = 'only for the browser test';
    const who = await (await page.request.get('/api/v1/auth/me')).json();
    const invite = await page.request.post('/api/v1/workspace/invitations', { headers: {'X-WrongEndpoint-Workspace':who.workspaces[0].id},data:{email,role:'member'} });
    expect(invite.status()).toBe(201);
    const register = await page.request.post('/api/v1/auth/register', {data:{email, password,name:'MFA fixture',invitation_token:(await invite.json()).token}});
    expect(register.status()).toBe(200);
    await page.goto('/account/security');
    await page.getByRole('button',{name:'Set up authenticator'}).click();
    await expect(page.getByLabel('Six-digit code')).toBeFocused();
    const base32 = (await page.getByTestId('setup-key').innerText()).trim();
    await expectAccessible(page,'MFA enrollment');
    await page.getByLabel('Six-digit code').fill(authenticatorCode(base32));await page.getByRole('button',{name:'Confirm authenticator'}).click();
    await expect(page.getByRole('heading',{name:'Save your recovery codes'})).toBeFocused();
    await expect(page.getByRole('listitem')).toHaveCount(10);
    const recovery = await page.getByRole('listitem').first().innerText();
    await page.getByRole('button',{name:'Sign out'}).click();
    await page.getByLabel('Email').fill(email);await page.getByLabel('Password').fill(password);
    await page.getByRole('button',{name:'Sign in',exact:true}).click();
    await expect(page.getByLabel('Authenticator or recovery code')).toBeFocused();await expectAccessible(page,'MFA challenge');
    await page.getByLabel('Authenticator or recovery code').fill(recovery);await page.getByRole('button',{name:'Verify and sign in'}).click();
    await expect(page).toHaveURL(/\/app\/inbox/);
  });

  test('required authenticator enrollment returns a member to their filtered bookmark', async ({ page, playwright, baseURL }) => {
    const workspace = await page.request.post('/api/v1/workspaces', { data: { name: 'Enrollment policy' } });
    expect(workspace.status()).toBe(201);
    const headers = { 'X-WrongEndpoint-Workspace': (await workspace.json()).id };
    async function register(email: string, role: string) {
      const invitation = await page.request.post('/api/v1/workspace/invitations', { headers, data: { email, role } });
      expect(invitation.status()).toBe(201);
      const result = await page.request.post('/api/v1/auth/register', {
        data: { email, name: role, password: 'only for the browser test', invitation_token: (await invitation.json()).token },
      });
      expect(result.status()).toBe(200);
    }
    const operator = await playwright.request.newContext({ baseURL, storageState: ownerState });
    try {
      await register('policy-owner@example.org', 'member');
      const me = await (await page.request.get('/api/v1/auth/me')).json();
      const promotion = await operator.patch('/api/v1/workspace/members/' + me.user.id, { headers, data: { role: 'owner' } });
      expect(promotion.status()).toBe(204);
    } finally {
      await operator.dispose();
    }
    const enroll = await page.request.post('/api/v1/me/mfa/enroll');
    expect(enroll.status()).toBe(200);
    const confirm = await page.request.post('/api/v1/me/mfa/confirm', { data: { code: authenticatorCode((await enroll.json()).secret) } });
    expect(confirm.status()).toBe(200);
    const policy = await page.request.patch('/api/v1/workspace', { headers, data: { require_mfa: true } });
    expect(policy.status()).toBe(200);
    await register('policy-member@example.org', 'member');

    const bookmark = '/app/deliveries?status=dead';
    await page.goto(bookmark);
    await expect(page).toHaveURL(url => url.pathname === '/account/security' && url.searchParams.get('next') === bookmark);
    await page.reload();
    await page.getByRole('button', { name: 'Set up authenticator' }).click();
    await page.getByLabel('Six-digit code').fill(authenticatorCode(await page.getByTestId('setup-key').innerText()));
    await page.getByRole('button', { name: 'Confirm authenticator' }).click();
    await expect(page.getByRole('heading', { name: 'Save your recovery codes' })).toBeFocused();
    await expect(page.getByRole('listitem')).toHaveCount(10);
    await page.getByRole('link', { name: 'Return to workspace' }).click();
    await expect(page).toHaveURL(/\/app\/deliveries\?status=dead$/);
    await expect(page.getByRole('tab', { name: /Dead letters/ })).toHaveAttribute('aria-selected', 'true');
  });

  test('endpoint settings tabs preserve the bookmark through keyboard changes, reload and history', async ({ page }) => {
    const me = await (await page.request.get('/api/v1/auth/me')).json();
    const endpoint = await page.request.post('/api/v1/endpoints', {
      headers: { 'X-WrongEndpoint-Workspace': me.workspaces[0].id }, data: { name: 'Settings navigation' },
    });
    expect(endpoint.status()).toBe(201);
    const path = '/app/inbox/' + (await endpoint.json()).id + '/settings';
    await page.goto(path + '?q=keep&tab=routes');
    const panel = page.getByRole('tabpanel');
    const routes = page.getByRole('tab', { name: 'Routes', exact: true });
    const verification = page.getByRole('tab', { name: 'Verification' });
    await expect(panel.getByRole('button', { name: 'New route' })).toBeVisible();
    await routes.press('ArrowRight');
    await expect(verification).toBeFocused();
    await expect(page).toHaveURL(path + '?q=keep&tab=verification');
    await page.reload();
    await expect(verification).toHaveAttribute('aria-selected', 'true');
    await expect(panel.getByLabel('Provider')).toBeVisible();
    await page.goBack();
    await expect(routes).toHaveAttribute('aria-selected', 'true');
    await expect(panel.getByRole('button', { name: 'New route' })).toBeVisible();
    await page.goForward();
    await expect(panel.getByLabel('Provider')).toBeVisible();
    await page.goto(path + '?tab=unknown');
    await expect(page.getByRole('tab', { name: 'General' })).toHaveAttribute('aria-selected', 'true');
  });

  test('Inbox search follows palette, history and narrow bookmarks', async ({ page, request }) => {
    const me = await (await page.request.get('/api/v1/auth/me')).json();
    const response = await page.request.post('/api/v1/endpoints', {
      headers: { 'X-WrongEndpoint-Workspace': me.workspaces[0].id }, data: { name: 'Inbox search fixture' },
    });
    expect(response.status()).toBe(201);
    const endpoint = await response.json();
    const ids: Record<string, string> = {};
    for (const word of ['violet', 'amber']) {
      const capture = await request.post(endpoint.url + '/' + word);
      expect(capture.status()).toBe(200);
      ids[word] = capture.headers()['x-wrongendpoint-event-id']!;
    }
    async function expectSearch(word: string) {
      await expect(page.getByLabel('Search events', { exact: true })).toHaveValue(word);
      await expect(events(page)).toHaveCount(1);
      await expect(events(page).getByRole('button')).toContainText('/' + word);
      await expect(events(page).getByRole('button')).toBeVisible();
    }
    await page.goto('/app/inbox?q=violet');
    await expectSearch('violet');
    await page.keyboard.press('ControlOrMeta+k');
    const palette = page.getByRole('dialog', { name: 'Search and commands' });
    await palette.getByRole('combobox').fill('amber');
    await palette.getByRole('combobox').press('Enter');
    await expect(page).toHaveURL(/\/app\/inbox\?q=amber$/);
    await expectSearch('amber');
    await page.goBack();
    await expectSearch('violet');
    await page.goForward();
    await expectSearch('amber');
    await page.setViewportSize({ width: 320, height: 568 });
    await page.reload();
    await expectSearch('amber');
    await events(page).getByRole('button').click();
    await page.getByRole('button', { name: 'Back to events' }).click();
    await expectSearch('amber');
    await page.getByLabel('Search events', { exact: true }).fill('violet');
    await expectSearch('violet');
    await page.reload();
    await expectSearch('violet');
    await page.getByRole('button', { name: 'Clear', exact: true }).click();
    await expect(page.getByLabel('Search events', { exact: true })).toBeVisible();
    await expect(page.getByLabel('Search events', { exact: true })).toHaveValue('');
    await page.getByRole('link', { name: 'Back to endpoints' }).click();
    await expect(page.getByRole('region', { name: 'Endpoints', exact: true })).toBeVisible();

    await page.goto('/app/inbox?q=violet');
    await events(page).getByRole('checkbox').check();
    await page.keyboard.press('ControlOrMeta+k');
    await palette.getByRole('combobox').fill('amber');
    await palette.getByRole('combobox').press('Enter');
    await expectSearch('amber');
    await expect(page.getByRole('button', { name: 'Clear selection' })).toHaveCount(0);
    await events(page).getByRole('checkbox').check();
    const deletion = page.waitForResponse(r => r.url().endsWith('/api/v1/events/delete'));
    await page.getByRole('button', { name: 'Delete', exact: true }).click();
    const deleted = await deletion;
    expect(deleted.status()).toBe(200);
    expect(deleted.request().postDataJSON()).toEqual({ event_ids: [ids.amber] });
    await page.goBack();
    await expectSearch('violet');
  });

  test('rotate a production verification key and keep test signing separate', async ({ page, request }) => {
    const who = await (await page.request.get('/api/v1/auth/me')).json();
    const headers = { 'X-WrongEndpoint-Workspace': who.workspaces[0].id };
    await page.goto('/app/inbox');
    await page.getByRole('button', { name: 'New endpoint' }).first().click();
    const dialog = page.getByRole('dialog');
    await dialog.getByLabel('Name', { exact: true }).fill('Production GitHub rotation');
    await dialog.getByLabel('Signature verification').selectOption('github');
    await expect(dialog.getByLabel('Key purpose')).toHaveValue('verification_only');
    await dialog.getByLabel('Signing secret').fill('browser-production-key-1');
    const created = page.waitForResponse(r => r.url().endsWith('/api/v1/endpoints') && r.request().method() === 'POST');
    await dialog.getByRole('button', { name: 'Create endpoint' }).click();
    const reply = await created;
    expect(reply.status()).toBe(201);
    const endpoint = await reply.json();
    const mock = await (await page.request.post('/api/v1/mocks', { headers, data: { name: 'Provider rotation receiver' } })).json();
    const rule = await page.request.post(`/api/v1/mocks/${mock.id}/rules`, {
      headers, data: { name: 'Accept provider', method: 'POST', path: '/', responses: [{ status: 204 }] },
    });
    expect(rule.status()).toBe(201);
    const dest = await (await page.request.post('/api/v1/destinations', { headers, data: { name: 'Provider rotation destination', url: mock.url } })).json();
    const route = await page.request.post('/api/v1/routes', { headers, data: {
      name: 'Provider rotation route', endpoint_id: endpoint.id, destination_ids: [dest.id], filter: { verification: 'valid' },
    } });
    expect(route.status()).toBe(201);
    const send = async (key: string) => {
      const body = '{"fixture":"github"}';
      const signature = 'sha256=' + createHmac('sha256', key).update(body).digest('hex');
      const response = await request.post(endpoint.url, { headers: { 'X-Hub-Signature-256': signature }, data: body });
      expect(response.status()).toBe(200);
      return response.headers()['x-wrongendpoint-event-id'];
    };
    const expectDelivery = async (event: string) => {
      await expect.poll(async () => {
        const rows = await (await page.request.get('/api/v1/deliveries', { headers, params: { event_id: event } })).json();
        return rows.items.map((item: { status: string }) => item.status);
      }).toEqual(['succeeded']);
    };
    await expectDelivery(await send('browser-production-key-1'));
    await page.goto(`/app/inbox/${endpoint.id}/settings?tab=verification`);
    const purpose = page.getByLabel('Key purpose');
    await expect(purpose).toHaveValue('verification_only');
    await page.getByLabel('New signing secret').fill('browser-production-key-2');
    await page.getByLabel('Grace period in hours').fill('0');
    const rotated = page.waitForResponse(r => r.url().endsWith('/secrets') && r.request().method() === 'POST');
    await page.getByRole('button', { name: /Rotate: expire same-purpose keys/ }).click();
    expect((await rotated).status()).toBe(201);
    await purpose.selectOption('test_signing');
    await page.getByLabel('New signing secret').fill('browser-diagnostic-key');
    const added = page.waitForResponse(r => r.url().endsWith('/secrets') && r.request().method() === 'POST');
    await page.getByRole('button', { name: 'Add', exact: true }).click();
    expect((await added).status()).toBe(201);
    await expect(page.getByRole('cell', { name: 'Test signing' })).toBeVisible();
    await expectDelivery(await send('browser-production-key-2'));
    const diagnostic = await send('browser-diagnostic-key');
    const rows = await (await page.request.get('/api/v1/deliveries', { headers, params: { event_id: diagnostic } })).json();
    expect(rows.items).toEqual([]);
    await expectAccessible(page, 'endpoint key purpose and rotation');
  });

  test('sign out ends the session', async ({ page }) => {
    await page.goto('/app/settings/account');
    await page.getByRole('button', { name: 'Sign out' }).last().click();
    await expect(page).toHaveURL(/\/login/);
    await page.goto('/app/inbox');
    await expect(page).toHaveURL(/\/login/);
  });
});
