import type { APIRequestContext, Browser, BrowserContext, Locator, Page } from '@playwright/test';
import { expect, test } from '@playwright/test';
import { readFileSync } from 'node:fs';

// Product navigation conformance: every product destination of the five
// sections is reached from the sidebar, keyboard, narrow drawer and command
// palette; keeps a persisted action across reload; and renders empty, error
// and denied states without page errors. Each destination names the sidebar
// link (and Settings tab) that currently realizes it.

type Section = 'Develop' | 'Automate' | 'Verify' | 'Operate' | 'Manage';
type StorageState = Awaited<ReturnType<BrowserContext['storageState']>>;
type Control = { role: 'button' | 'link' | 'tab' | 'checkbox'; name: string };

interface Fixture {
  workspace: string;
  owner: StorageState;
  viewer: StorageState;
  viewerEmail: string;
  api: APIRequestContext;
  baseURL: string;
  configuration: boolean;
  memo: Map<string, Promise<any>>;
}

interface Destination {
  section: Section;
  name: string;
  link: string;
  tab?: string;
  path: string;
  heading: string;
  palette: string;
  minRole?: 'member' | 'admin';
  // GET (under /api/v1) whose failure the landing view must surface.
  list: string;
  errorPath?: string;
  // An unknown resource ID and what the page says about it.
  missing?: string;
  unavailable?: (page: Page) => Locator;
  empty: (page: Page) => Locator;
  // Shown to the owner and withheld from a viewer.
  privileged?: Control[];
  // Creates real state and returns what must still be shown after reload.
  // Resolves to undefined only when the persisted action needs an unavailable fixture.
  persist?: (f: Fixture, page: Page) => Promise<((page: Page) => Locator) | undefined>;
  stateless?: string;
}

const PASSWORD = 'navigation conformance password';
const MISSING = '00000000-0000-4000-8000-000000000000';
const OPENAPI = `openapi: 3.1.0
paths:
  /order:
    post:
      responses:
        '200':
          description: Accepted
`;
let fixture: Fixture;

async function post(f: Fixture, path: string, data: object, status = 201) {
  const response = await f.api.post('/api/v1' + path, { headers: { 'X-WrongEndpoint-Workspace': f.workspace }, data });
  expect(response.status(), path).toBe(status);
  return response.status() === 204 ? undefined : response.json();
}

async function put(f: Fixture, path: string, data: object) {
  const response = await f.api.put('/api/v1' + path, { headers: { 'X-WrongEndpoint-Workspace': f.workspace }, data });
  expect(response.status(), path).toBe(200);
  return response.json();
}

function once<T>(f: Fixture, key: string, make: () => Promise<T>): Promise<T> {
  if (!f.memo.has(key)) f.memo.set(key, make());
  return f.memo.get(key)!;
}

const endpoint = (f: Fixture) => once(f, 'endpoint', async () => {
  const row = await post(f, '/endpoints', { name: 'Conformance inbox' });
  const capture = await f.api.post(row.url + '/conformance', { data: { conformance: true } });
  expect(capture.ok()).toBeTruthy();
  return { ...row, event: capture.headers()['x-wrongendpoint-event-id'] as string };
});

// A destination verified by local enrollment: deliveries return to the inbox.
const receiver = (f: Fixture) => once(f, 'receiver', async () => {
  const source = await endpoint(f);
  const row = await post(f, '/destinations', { name: 'Conformance receiver', url: new URL('/internal/return/' + source.id, f.baseURL).toString() });
  expect((await post(f, '/destinations/' + row.id + '/verify', {}, 200)).method).toBe('local_enrollment');
  return row;
});

// Load grants need a receiver outside the application origin that proved
// control by answering the ownership challenge: the allocated fixture sink.
const loadReceiver = (f: Fixture) => once(f, 'load receiver', async () => {
  const port = process.env.WE_FIXTURE_SINK_PORT;
  expect(port, 'allocated fixture sink port').toMatch(/^[1-9][0-9]{0,4}$/);
  const target = `http://127.0.0.1:${port}/subscriber/navigation-conformance`;
  const row = await post(f, '/destinations', { name: 'Conformance load receiver', url: target, timeout_ms: 800, max_concurrency: 2 });
  const detail = await (await f.api.get('/api/v1/destinations/' + row.id, { headers: { 'X-WrongEndpoint-Workspace': f.workspace } })).json();
  expect((await f.api.post(target, { headers: { 'X-Fixture-Challenge': detail.verification_code } })).status()).toBe(204);
  expect((await post(f, '/destinations/' + row.id + '/verify', {}, 200)).method).toBe('challenge');
  return row;
});

const workflow = (f: Fixture) => once(f, 'workflow', () => post(f, '/workflows', { name: 'Conformance workflow', steps: [{ id: 'review', kind: 'approval' }] }));

const replay = (f: Fixture) => once(f, 'replay', async () => {
  const [source, target] = await Promise.all([endpoint(f), receiver(f)]);
  return post(f, '/replays', { event_ids: [source.event], target: 'destination', destination_id: target.id });
});

const monitor = (f: Fixture) => once(f, 'monitor', () => post(f, '/monitors', {
  name: 'Conformance heartbeat', kind: 'heartbeat', heartbeat_seconds: 10, incident_window_seconds: 60,
}));

const environment = (f: Fixture) => once(f, 'environment', async () => {
  const response = await f.api.get('/api/v1/environments', { headers: { 'X-WrongEndpoint-Workspace': f.workspace } });
  const existing = (await response.json() as { id: string; name: string }[]).find(e => e.name === 'Conformance staging');
  return existing ?? post(f, '/environments', { name: 'Conformance staging' });
});

const text = (value: string) => (page: Page) => page.getByText(value, { exact: true });
// Selects whose label wraps them, so the accessible name includes the chosen option.
const wrapped = (page: Page, label: string) => page.locator('label').filter({ hasText: new RegExp('^' + label) }).locator('select');
const chosen = (select: Locator, option: string) => select.filter({ has: select.page().locator('option:checked', { hasText: option }) });
const h1 = (page: Page, name: string) => page.getByRole('heading', { level: 1, name, exact: true });

const destinations: Destination[] = [
  {
    section: 'Develop', name: 'Inbox', link: 'Inbox', path: '/app/inbox', heading: 'Inbox', palette: 'Inbox', list: '/endpoints',
    empty: page => page.getByRole('heading', { name: 'Create your first endpoint' }),
    privileged: [{ role: 'button', name: 'New endpoint' }],
    persist: async f => { await endpoint(f); return page => page.getByRole('region', { name: 'Endpoints' }).getByRole('link', { name: /Conformance inbox/ }); },
  },
  {
    section: 'Develop', name: 'HTTP Client', link: 'HTTP Client', path: '/app/http-client', heading: 'HTTP Client', palette: 'HTTP Client',
    list: '/http-client/collections', empty: text('No collections yet'),
    privileged: [{ role: 'button', name: 'Create collection' }, { role: 'button', name: 'Import requests' }],
    persist: async (_, page) => {
      await page.getByLabel('Collection name').fill('Conformance requests');
      await page.getByRole('button', { name: 'Create collection' }).click();
      await expect(page).toHaveURL(/\/app\/http-client\/[0-9a-f-]{36}$/);
      return page => page.getByRole('navigation', { name: 'HTTP collections' }).getByRole('link', { name: 'Conformance requests' });
    },
  },
  {
    section: 'Develop', name: 'Proxy', link: 'Proxy', path: '/app/proxy', heading: 'Proxy', palette: 'Proxy', list: '/proxy/routes',
    missing: '/app/proxy/' + MISSING, empty: text('No proxy routes'),
    privileged: [{ role: 'button', name: 'New proxy route' }],
    persist: async f => {
      await post(f, '/proxy/routes', { name: 'Conformance proxy route', enabled: true, method: 'POST', destination_id: (await receiver(f)).id });
      return page => page.getByRole('link', { name: 'Conformance proxy route' });
    },
  },
  {
    section: 'Develop', name: 'Mocks', link: 'Mocks', path: '/app/mocks', heading: 'Mocks', palette: 'Mocks', list: '/mocks',
    empty: text('No mocks yet'), privileged: [{ role: 'button', name: 'New mock' }],
    persist: async f => { await post(f, '/mocks', { name: 'Conformance mock' }); return page => page.getByRole('link', { name: 'Conformance mock' }); },
  },
  {
    section: 'Develop', name: 'Tunnels', link: 'Tunnels', path: '/app/tunnels', heading: 'Tunnels', palette: 'Tunnels', list: '/tunnels',
    empty: text('No tunnels created.'), privileged: [{ role: 'button', name: 'Create tunnel' }],
    persist: async (_, page) => {
      await page.getByLabel('Tunnel name').fill('Conformance tunnel');
      await page.getByRole('button', { name: 'Create tunnel' }).click();
      await expect(page).toHaveURL(/\/app\/tunnels\/[0-9a-f-]{36}$/);
      return page => chosen(page.getByLabel('Tunnel', { exact: true }), 'Conformance tunnel');
    },
  },
  {
    section: 'Automate', name: 'Workflows', link: 'Workflows', path: '/app/workflows', heading: 'Workflows', palette: 'Workflows', list: '/workflows',
    missing: '/app/workflows/' + MISSING, empty: text('No workflows yet'),
    privileged: [{ role: 'button', name: 'New workflow' }],
    persist: async (f, page) => {
      const row = await workflow(f);
      await page.reload();
      await wrapped(page, 'Workflow').selectOption({ label: 'Conformance workflow' });
      await expect(page).toHaveURL(new RegExp('/app/workflows/' + row.id + '$'));
      return page => page.getByRole('heading', { level: 2, name: 'Conformance workflow' });
    },
  },
  {
    section: 'Automate', name: 'Gateway', link: 'Gateway', path: '/app/gateway', heading: 'Gateway', palette: 'Gateway', list: '/gateway/dispositions',
    empty: text('No gateway admissions for this filter.'),
    persist: async f => {
      const [source, target] = await Promise.all([endpoint(f), receiver(f)]);
      await post(f, '/routes', { endpoint_id: source.id, name: 'Conformance gateway route', destination_ids: [target.id] });
      return page => wrapped(page, 'Route').filter({ has: page.locator('option', { hasText: 'Conformance gateway route' }) });
    },
  },
  {
    section: 'Automate', name: 'Publishing', link: 'Publishing', path: '/app/publishing', heading: 'Publishing', palette: 'Publishing', list: '/publishers',
    empty: text('No publishing applications.'), privileged: [{ role: 'button', name: 'Create application' }],
    persist: async (_, page) => {
      await page.getByLabel('Application name').fill('Conformance publisher');
      await page.getByRole('button', { name: 'Create application' }).click();
      await expect(page).toHaveURL(/\/app\/publishing\/[0-9a-f-]{36}$/);
      return page => chosen(page.getByLabel('Publishing application'), 'Conformance publisher');
    },
  },
  {
    section: 'Automate', name: 'Connectors', link: 'Connectors', path: '/app/connectors', heading: 'Connectors', palette: 'Connectors', minRole: 'member',
    list: '/connectors', missing: '/app/connectors/' + MISSING, unavailable: text('This connector binding is unavailable.'),
    empty: text('No connector bindings'),
    privileged: [{ role: 'button', name: 'Enroll connector' }],
    // Enrollment only accepts an operator-signed binding; no unsigned path exists by design.
    // The isolated connector receiver (WE_E2E_CONNECTORS=1) signs one for this workspace.
    persist: async f => {
      const descriptor = process.env.WE_E2E_CONNECTOR_DESCRIPTOR;
      if (!descriptor) {
        test.info().annotations.push({ type: 'exception', description: 'Connectors persistence needs operator-signed enrollment evidence, which only the isolated connector receiver issues; run with WE_E2E_CONNECTORS=1.' });
        return undefined;
      }
      const receiver: string = JSON.parse(readFileSync(descriptor, 'utf8'));
      const proof = await f.api.get(receiver + '/proof?workspace=' + f.workspace);
      expect(proof.ok()).toBe(true);
      const binding = await post(f, '/connectors', { evidence: await proof.text() });
      return page => page.getByRole('list', { name: 'Connector bindings' }).getByRole('link', { name: binding.name, exact: true });
    },
  },
  {
    section: 'Automate', name: 'Schedules', link: 'Schedules', path: '/app/schedules', heading: 'Schedules', palette: 'Schedules', list: '/schedules',
    empty: text('No schedules yet.'), privileged: [{ role: 'button', name: 'New schedule' }],
    persist: async f => {
      const row = await workflow(f);
      await post(f, '/schedules', {
        name: 'Conformance nightly', workflow_id: row.id, revision: row.revision,
        first_at: new Date(Date.now() + 86_400_000).toISOString(), every_seconds: 86_400, misfire: 'skip',
      });
      return page => page.getByRole('cell', { name: 'Conformance nightly' });
    },
  },
  {
    section: 'Verify', name: 'Tests', link: 'Tests', path: '/app/tests', heading: 'Tests', palette: 'Tests', list: '/test-cases',
    empty: text('No test cases yet'), privileged: [{ role: 'button', name: 'Run all' }],
    persist: async f => {
      await post(f, '/test-cases', {
        name: 'Conformance case', target: { type: 'endpoint', id: (await endpoint(f)).id },
        request: { method: 'POST', body: '{"test":true}' }, assertions: [{ type: 'status', value: '200' }],
      });
      return page => page.getByRole('link', { name: /Conformance case/ });
    },
  },
  {
    section: 'Verify', name: 'Contracts', link: 'Contracts', path: '/app/contracts', heading: 'Contracts', palette: 'Contracts', list: '/contracts',
    missing: '/app/contracts/' + MISSING, empty: text('No customer contracts'), privileged: [{ role: 'button', name: 'Import OpenAPI' }],
    persist: async f => {
      await post(f, '/contracts', { name: 'Conformance contract', document: OPENAPI });
      return page => page.getByRole('link', { name: 'Conformance contract · revision 1' });
    },
  },
  {
    section: 'Verify', name: 'Performance', link: 'Performance', path: '/app/performance', heading: 'Performance', palette: 'Performance',
    list: '/performance/profiles', missing: '/app/performance/' + MISSING, empty: text('No performance profiles'),
    privileged: [{ role: 'button', name: 'New profile' }, { role: 'button', name: 'Manage load grant' }],
    persist: async f => {
      const target = await loadReceiver(f);
      await put(f, '/performance/grants/' + target.id, { enabled: true, method: 'POST', max_rate: 2, max_concurrency: 1, max_transmissions: 10 });
      await post(f, '/performance/profiles', {
        name: 'Conformance profile', destination_id: target.id, retry_503: false, p99_limit_ms: 1000,
        stages: [{ kind: 'steady', rate: 1, seconds: 1, concurrency: 1 }],
      });
      return page => page.getByRole('link', { name: 'Conformance profile · revision 1' });
    },
  },
  {
    section: 'Verify', name: 'Replay', link: 'Replays', path: '/app/replays', heading: 'Replays', palette: 'Replays', list: '/replays',
    empty: text('No replays yet'),
    persist: async f => { await replay(f); return page => page.getByLabel('Replay history').getByRole('row').filter({ hasText: 'Conformance receiver' }); },
  },
  {
    section: 'Operate', name: 'Monitoring', link: 'Monitoring', path: '/app/monitoring', heading: 'Monitoring', palette: 'Monitoring', list: '/monitors',
    empty: text('No monitors yet'), privileged: [{ role: 'button', name: 'New monitor' }],
    persist: async f => { await monitor(f); return page => page.getByRole('region', { name: 'Conformance heartbeat' }); },
  },
  {
    section: 'Operate', name: 'Queues', link: 'Deliveries', path: '/app/deliveries', heading: 'Deliveries', palette: 'Deliveries', list: '/deliveries',
    empty: text('No deliveries'), privileged: [{ role: 'checkbox', name: 'Select delivery to Conformance receiver' }],
    persist: async f => { await replay(f); return page => page.getByRole('row').filter({ hasText: 'Conformance receiver' }).first(); },
  },
  {
    section: 'Operate', name: 'Incidents', link: 'Incidents', path: '/app/incidents', heading: 'Incidents', palette: 'Incidents', list: '/incidents',
    empty: text('No incidents'), privileged: [{ role: 'link', name: 'Alert rules' }],
    persist: async (f, page) => {
      await monitor(f);
      // The 10 second heartbeat deadline opens an incident without traffic.
      await expect(page.getByRole('button', { name: 'View timeline' }).first()).toBeVisible({ timeout: 30_000 });
      return page => page.getByRole('button', { name: 'View timeline' }).first();
    },
  },
  {
    section: 'Operate', name: 'Analytics', link: 'Operations', path: '/app/operations', heading: 'Operations', palette: 'Operations', list: '/metrics/overview',
    empty: page => page.locator('.stat').filter({ hasText: 'Events received' }).getByText('0', { exact: true }),
    persist: async f => {
      await endpoint(f);
      return page => page.locator('.stat').filter({ hasText: 'Events received' }).getByText(/^[1-9][0-9,]*$/);
    },
  },
  {
    section: 'Manage', name: 'Environments', link: 'Settings', tab: 'Environments', path: '/app/settings/environments', heading: 'Settings',
    palette: 'Environments', minRole: 'admin', list: '/environments', empty: text('No environments'),
    persist: async (_, page) => {
      await page.getByLabel('Environment name').fill('Conformance staging');
      await page.getByRole('button', { name: 'Create environment' }).click();
      await expect(page.getByText('Environment created.')).toBeVisible();
      return page => page.getByText('Conformance staging').first();
    },
  },
  {
    section: 'Manage', name: 'Secrets', link: 'Settings', tab: 'Secrets', path: '/app/settings/secrets', heading: 'Settings',
    palette: 'Secrets', minRole: 'admin', list: '/environment-secrets', empty: text('No credentials'),
    persist: async f => {
      await post(f, '/environment-secrets', {
        environment_id: (await environment(f)).id, name: 'Conformance credential', auth: { type: 'bearer', token: 'conformance-canary-token' },
      });
      return page => page.getByText('Conformance credential').first();
    },
  },
  {
    section: 'Manage', name: 'Configuration', link: 'Settings', tab: 'Configuration', path: '/app/settings/configuration', heading: 'Settings',
    palette: 'Configuration', minRole: 'admin', list: '/environments', empty: text('Create an environment first'),
    // The Configuration tab, page and API ship with the M10 branch (Settings.navigation.ts,
    // ConfigurationSettings.tsx, internal/configuration), outside this branch's editable files.
    // The test activates when the tab exists; m10-configuration.spec owns apply, reload and history.
    stateless: 'Configuration plan and apply are owned by m10-configuration.spec, which covers apply, reload and history.',
  },
  {
    section: 'Manage', name: 'Administration', link: 'Settings', path: '/app/settings/workspace', heading: 'Settings', palette: 'Workspace settings',
    list: '/workspace/members', errorPath: '/app/settings/members', empty: text('No projects'),
    privileged: [{ role: 'tab', name: 'Audit log' }],
    persist: async (_, page) => {
      await page.goto('/app/settings/projects');
      await page.getByRole('textbox', { name: 'Project name' }).fill('Conformance project');
      await page.getByRole('button', { name: 'Add project' }).click();
      const row = (page: Page) => page.getByRole('cell', { name: 'Conformance project', exact: true });
      // Reload only after the save has committed and rendered.
      await expect(row(page)).toBeVisible();
      return row;
    },
  },
];

async function open(browser: Browser, f: Fixture, state: StorageState, viewport = { width: 1440, height: 900 }) {
  const context = await browser.newContext({ storageState: state, baseURL: f.baseURL, viewport });
  await context.addInitScript(id => localStorage.setItem('we.workspace', id), f.workspace);
  const page = await context.newPage();
  const errors: string[] = [];
  page.on('console', message => { if (message.type() === 'error') errors.push(message.text()); });
  page.on('pageerror', error => errors.push('page error: ' + error.message));
  return { context, page, errors };
}

const unexpected = (errors: string[], allowed = /^$/) => errors.filter(e => !allowed.test(e));
const failedLoad = /^Failed to load resource: the server responded with a status of (403|404|500)/;

// A sidebar link's accessible name; Deliveries appends its dead-letter count.
const linkName = (label: string) => new RegExp('^' + label.replace(/[.*+?^${}()|[\]\\]/g, '\\$&') + '( \\d+)?$');

function sidebar(page: Page, d: Destination) {
  return page.getByRole('navigation', { name: 'Main' }).getByRole('group', { name: d.section }).getByRole('link', { name: linkName(d.link) });
}

async function expectLanded(page: Page, d: Destination) {
  await expect(page).toHaveURL(url => url.pathname === d.path);
  await expect(h1(page, d.heading)).toHaveCount(1);
  if (d.tab) await expect(page.getByRole('tab', { name: d.tab, exact: true })).toHaveAttribute('aria-selected', 'true');
}

async function noHorizontalOverflow(page: Page) {
  await expect.poll(() => page.evaluate(() => document.documentElement.scrollWidth - document.documentElement.clientWidth)).toBeLessThanOrEqual(1);
}

// Problem details the API sends for a failed or forbidden read.
function failRead(page: Page, list: string, status: 403 | 500) {
  const detail = status === 403 ? 'Your role does not allow this action.' : 'Conformance fixture failure.';
  return page.route(url => url.pathname === '/api/v1' + list, route => route.request().method() === 'GET'
    ? route.fulfill({ status, contentType: 'application/problem+json', body: JSON.stringify({ status, title: status === 403 ? 'Forbidden' : 'Internal Server Error', detail }) })
    : route.fallback());
}

async function tabUntilFocused(page: Page, target: Locator, limit = 60) {
  await page.evaluate(() => (document.activeElement as HTMLElement | null)?.blur());
  for (let i = 0; i < limit; i++) {
    await page.keyboard.press('Tab');
    if (await target.evaluate(el => el === document.activeElement)) return;
  }
  throw new Error('Keyboard focus never reached the navigation link');
}

async function paletteTo(page: Page, label: string) {
  await expect(page.getByRole('navigation', { name: 'Main' })).toBeVisible();
  await page.keyboard.press('ControlOrMeta+k');
  const palette = page.getByRole('dialog', { name: 'Search and commands' });
  await palette.getByRole('combobox', { name: 'Go to a page, endpoint or mock' }).fill(label);
  return palette.getByRole('option').filter({ has: page.getByText(label, { exact: true }) });
}

test.describe('navigation conformance', () => {

  test.beforeAll(async ({ playwright, browser, baseURL }) => {
    const api = await playwright.request.newContext({ baseURL });
    const account = { email: 'owner@example.com', password: 'correct horse battery staple' };
    const instance = await (await api.get('/api/v1/instance')).json();
    const login = instance.setup_required
      ? await api.post('/api/v1/auth/setup', { data: { ...account, name: 'Owner', workspace_name: 'Fixture', setup_token: process.env.WE_SETUP_TOKEN } })
      : await api.post('/api/v1/auth/login', { data: account });
    expect(login.status()).toBe(200);
    const created = await api.post('/api/v1/workspaces', { data: { name: 'Navigation conformance' } });
    expect(created.status()).toBe(201);
    const workspace = (await created.json()).id as string;
    const email = `navigation-conformance-${Date.now()}@example.com`;
    const invitation = await api.post('/api/v1/workspace/invitations', { headers: { 'X-WrongEndpoint-Workspace': workspace }, data: { email, role: 'viewer' } });
    expect(invitation.status()).toBe(201);
    const viewerApi = await playwright.request.newContext({ baseURL });
    try {
      const registered = await viewerApi.post('/api/v1/auth/register', { data: { email, name: 'Conformance viewer', password: PASSWORD, invitation_token: (await invitation.json()).token } });
      expect(registered.status()).toBe(200);
      fixture = { workspace, api, baseURL: baseURL!, owner: await api.storageState(), viewer: await viewerApi.storageState(), viewerEmail: email, configuration: false, memo: new Map() };
    } finally {
      await viewerApi.dispose();
    }
    // The Configuration settings tab ships with Config as Code. Detect it in
    // the embedded UI instead of assuming the build includes it.
    const { context, page } = await open(browser, fixture, fixture.owner);
    try {
      await page.goto('/app/settings/workspace');
      await expect(page.getByRole('tablist', { name: 'Settings sections' })).toBeVisible();
      fixture.configuration = await page.getByRole('tab', { name: 'Configuration', exact: true }).count() === 1;
    } finally {
      await context.close();
    }
  });

  test.afterAll(async () => { await fixture?.api.dispose(); });

  const built = (d: Destination) => d.name !== 'Configuration' || fixture.configuration;

  test('the sidebar groups every destination in its product section', async ({ browser }) => {
    const { context, page, errors } = await open(browser, fixture, fixture.owner);
    try {
      await page.goto('/app/inbox');
      const nav = page.getByRole('navigation', { name: 'Main' });
      await expect(nav.getByRole('group')).toHaveCount(5);
      const sections = await nav.getByRole('group').evaluateAll(groups => groups.map(g => g.getAttribute('aria-labelledby')));
      expect(sections).toEqual(['nav-Develop', 'nav-Automate', 'nav-Verify', 'nav-Operate', 'nav-Manage']);
      for (const d of destinations) await expect(sidebar(page, d), d.name).toHaveAttribute('href', d.tab || d.name === 'Administration' ? '/app/settings/workspace' : d.path);
      await page.goto('/app/settings/workspace');
      const tabs = page.getByRole('tablist', { name: 'Settings sections' });
      for (const d of destinations.filter(d => d.tab && built(d))) await expect(tabs.getByRole('tab', { name: d.tab, exact: true })).toBeVisible();
      expect(unexpected(errors)).toEqual([]);
    } finally {
      await context.close();
    }
  });

  for (const section of ['Develop', 'Automate', 'Verify', 'Operate', 'Manage'] as const) {
    test(`${section} destinations show their empty state in a new workspace`, async ({ browser }) => {
      const { context, page, errors } = await open(browser, fixture, fixture.owner);
      try {
        for (const d of destinations.filter(d => d.section === section && built(d))) {
          await page.goto(d.name === 'Administration' ? '/app/settings/projects' : d.path);
          await expect(d.empty(page), d.name).toBeVisible();
        }
        expect(unexpected(errors)).toEqual([]);
      } finally {
        await context.close();
      }
    });
  }

  for (const d of destinations) {
    test(`${d.section} › ${d.name}`, async ({ browser }) => {
      test.skip(!built(d), 'Exception: the Configuration settings tab ships with M10 and is absent from this build; this test runs once it exists.');
      if (d.stateless) test.info().annotations.push({ type: 'stateless', description: d.stateless });

      let shown: ((page: Page) => Locator) | undefined;
      let shownAt = '';
      const { context, page, errors } = await open(browser, fixture, fixture.owner);
      try {
        // Keyboard: Tab reaches the sidebar link with a visible focus ring; Enter opens it.
        await page.goto(d.name === 'Inbox' ? '/app/operations' : '/app/inbox');
        const link = sidebar(page, d);
        await tabUntilFocused(page, link);
        expect(await link.evaluate(el => el.matches(':focus-visible') && getComputedStyle(el).outlineStyle !== 'none')).toBe(true);
        await page.keyboard.press('Enter');
        await expect(link).toHaveAttribute('aria-current', 'page');
        if (d.tab) {
          const tab = page.getByRole('tab', { name: d.tab, exact: true });
          await page.getByRole('tab', { selected: true }).focus();
          for (let i = 0; i < 12 && await tab.getAttribute('aria-selected') !== 'true'; i++) await page.keyboard.press('ArrowRight');
          await expect(tab).toBeFocused();
        }
        await expectLanded(page, d);
        await expect(link).toHaveAttribute('aria-current', 'page');

        // Pointer navigation from another destination.
        await page.goto(d.name === 'Inbox' ? '/app/operations' : '/app/inbox');
        await sidebar(page, d).click();
        if (d.tab) await page.getByRole('tab', { name: d.tab, exact: true }).click();
        await expectLanded(page, d);
        expect(unexpected(errors), 'console errors').toEqual([]);

        // Persisted action survives reload.
        if (d.persist) {
          await page.goto(d.path);
          shown = await d.persist(fixture, page);
          if (shown) {
            await page.reload();
            await expect(shown(page)).toBeVisible();
            shownAt = page.url();
          }
          if (d.name === 'Secrets') await expect(page.locator('body')).not.toContainText('conformance-canary-token');
          expect(unexpected(errors), 'console errors').toEqual([]);
        }
        // The owner holds the controls that the viewer check below expects withheld.
        await page.goto(d.path);
        for (const control of d.privileged ?? []) await expect(page.getByRole(control.role, { name: control.name, exact: true }).first(), control.name).toBeVisible();

        // Command palette reaches the destination.
        await page.goto(d.name === 'Inbox' ? '/app/operations' : '/app/inbox');
        const option = await paletteTo(page, d.palette);
        await expect(option.first()).toBeVisible();
        await option.first().click();
        await expectLanded(page, d);

        // Error state: a failed read and an unknown resource render an alert, not a crash.
        await failRead(page, d.list, 500);
        await page.goto(d.errorPath ?? d.path);
        await expect(page.getByRole('alert').filter({ hasText: 'Something went wrong' }).first()).toBeVisible({ timeout: 20_000 });
        await expect(page.getByRole('navigation', { name: 'Main' })).toBeVisible();
        await page.unrouteAll({ behavior: 'wait' });
        if (d.missing) {
          await page.goto(d.missing);
          const notice = d.unavailable?.(page) ?? page.getByRole('alert').filter({ hasText: 'Something went wrong' }).first();
          await expect(notice).toBeVisible({ timeout: 20_000 });
        }
        expect(unexpected(errors, failedLoad), 'page errors').toEqual([]);
        errors.length = 0;

        // Narrow layout: no horizontal page overflow; the drawer reaches the destination.
        await page.setViewportSize({ width: 320, height: 700 });
        await page.goto(d.name === 'Inbox' ? '/app/operations' : '/app/inbox');
        await noHorizontalOverflow(page);
        await page.getByRole('button', { name: 'Open navigation' }).click();
        const drawer = page.getByRole('dialog', { name: 'Navigation' });
        expect(await drawer.evaluate(el => el.scrollWidth <= el.clientWidth + 1)).toBe(true);
        await drawer.getByRole('group', { name: d.section }).getByRole('link', { name: linkName(d.link) }).click();
        await expect(drawer).toHaveCount(0);
        if (d.tab) await page.getByRole('tab', { name: d.tab, exact: true }).click();
        await expectLanded(page, d);
        await noHorizontalOverflow(page);
        expect(unexpected(errors), 'console errors').toEqual([]);
      } finally {
        await context.close();
      }

      // Denied: a viewer gets the forbidden UI, never the privileged surface.
      const viewer = await open(browser, fixture, fixture.viewer);
      try {
        const v = viewer.page;
        await v.goto('/app/inbox');
        await expect(h1(v, 'Inbox')).toHaveCount(1);
        if (d.minRole) {
          if (d.tab) {
            await sidebar(v, d).click();
            await expect(v.getByRole('tab', { name: d.tab, exact: true })).toHaveCount(0);
          } else {
            await expect(sidebar(v, d)).toHaveCount(0);
          }
          const option = await paletteTo(v, d.palette);
          await expect(option).toHaveCount(0);
          await v.keyboard.press('Escape');
          await v.goto(d.path);
          await expect(h1(v, 'Page not found')).toBeVisible();
          await expect(v.getByRole('navigation', { name: 'Main' })).toHaveCount(0);
        } else {
          await sidebar(v, d).click();
          await expectLanded(v, d);
          for (const control of d.privileged ?? []) await expect(v.getByRole(control.role, { name: control.name, exact: true }), control.name).toHaveCount(0);
          // Readable state stays readable; privileged controls stay absent beside it.
          if (shown) {
            await v.goto(shownAt);
            await expect(shown(v)).toBeVisible();
            for (const control of d.privileged ?? []) await expect(v.getByRole(control.role, { name: control.name, exact: true }), control.name).toHaveCount(0);
          }
          if (d.name === 'Administration') {
            await v.goto('/app/settings/workspace');
            await expect(v.getByLabel('Workspace name')).toBeDisabled();
            await v.goto('/app/settings/audit');
            await expect(h1(v, 'Page not found')).toBeVisible();
          }
          // A read the role lacks the scope for shows the server's refusal.
          await failRead(v, d.list, 403);
          await v.goto(d.errorPath ?? d.path);
          await expect(v.getByRole('alert').filter({ hasText: 'Your role does not allow this action.' }).first()).toBeVisible();
          await v.unrouteAll({ behavior: 'wait' });
        }
        expect(unexpected(viewer.errors, failedLoad), 'viewer page errors').toEqual([]);
      } finally {
        await viewer.context.close();
      }
    });
  }

  test('legacy and bookmark links land on their canonical destination', async ({ browser }) => {
    const { context, page, errors } = await open(browser, fixture, fixture.owner);
    try {
      const source = await endpoint(fixture);
      const cases: [string, RegExp, string, string][] = [
        ['/app', /^\/app\/inbox$/, 'Develop', 'Inbox'],
        ['/setup', /^\/app\/inbox$/, 'Develop', 'Inbox'],
        ['/login?next=' + encodeURIComponent('/app/operations'), /^\/app\/operations$/, 'Operate', 'Operations'],
        ['/login?next=' + encodeURIComponent('https://example.com/app/secrets'), /^\/app\/inbox$/, 'Develop', 'Inbox'],
        ['/app/settings', /^\/app\/settings$/, 'Manage', 'Settings'],
        ['/app/events/' + source.event, /^\/app\/events\//, 'Develop', 'Inbox'],
        ['/app/inbox/' + source.id + '/settings?tab=routes', /^\/app\/inbox\/[^/]+\/settings$/, 'Develop', 'Inbox'],
        ['/app/routes', /^\/app\/routes$/, 'Automate', 'Routes'],
        ['/app/deliveries?status=dead', /^\/app\/deliveries$/, 'Operate', 'Deliveries'],
        ['/app/tests/send', /^\/app\/tests\/send$/, 'Verify', 'Tests'],
      ];
      for (const [from, to, section, label] of cases) {
        await page.goto(from);
        await expect(page, from).toHaveURL(url => to.test(url.pathname));
        const link = page.getByRole('navigation', { name: 'Main' }).getByRole('group', { name: section }).getByRole('link', { name: linkName(label) });
        await expect(link, from).toHaveAttribute('aria-current', 'page');
        await expect(page.getByRole('heading', { level: 1 }).first(), from).toBeAttached();
      }
      await page.goto('/app/settings');
      await expect(page.getByRole('tab', { name: 'Workspace', exact: true })).toHaveAttribute('aria-selected', 'true');
      await page.goto('/app/deliveries?status=dead');
      await expect(page.getByRole('tab', { name: /Dead letters/ })).toHaveAttribute('aria-selected', 'true');
      expect(unexpected(errors)).toEqual([]);
    } finally {
      await context.close();
    }
  });

  test('palette and legacy links reach only authorized resources', async ({ browser, baseURL }) => {
    await endpoint(fixture);
    const context = await browser.newContext({ baseURL });
    await context.addInitScript(id => localStorage.setItem('we.workspace', id), fixture.workspace);
    try {
      const page = await context.newPage();
      const errors: string[] = [];
      page.on('pageerror', error => errors.push(error.message));
      // A privileged bookmark survives sign-in only as far as the role allows.
      await page.goto('/app/settings/secrets');
      await expect(page).toHaveURL(url => url.pathname === '/login' && url.searchParams.get('next') === '/app/settings/secrets');
      await page.getByLabel('Email').fill(fixture.viewerEmail);
      await page.getByLabel('Password').fill(PASSWORD);
      await page.getByRole('button', { name: 'Sign in', exact: true }).click();
      await expect(page).toHaveURL(url => url.pathname === '/app/settings/secrets');
      await expect(h1(page, 'Page not found')).toBeVisible();
      await expect(page.locator('body')).not.toContainText('Conformance credential');

      for (const from of ['/app/settings/environments', '/app/settings/audit', '/app/settings/alerts', '/app/connectors', '/app/connectors/' + MISSING]) {
        await page.goto(from);
        await expect(h1(page, 'Page not found'), from).toBeVisible();
      }

      await page.goto('/app/inbox');
      await expect(page.getByRole('navigation', { name: 'Main' })).toBeVisible();
      await page.keyboard.press('ControlOrMeta+k');
      const palette = page.getByRole('dialog', { name: 'Search and commands' });
      const box = palette.getByRole('combobox', { name: 'Go to a page, endpoint or mock' });
      await expect(box).toBeFocused();
      await expect(palette.getByRole('option').filter({ has: page.getByText('Inbox', { exact: true }) })).toHaveCount(1);
      const labels = await palette.getByRole('option').locator('span.truncate').allTextContents();
      expect(labels.length, 'palette commands').toBeGreaterThan(5);
      for (const denied of ['Environments', 'Secrets', 'Configuration', 'Alerts', 'Audit log', 'Connectors']) expect(labels, denied).not.toContain(denied);
      for (const d of destinations.filter(d => !d.minRole)) {
        await box.fill(d.palette);
        await expect(palette.getByRole('option').filter({ has: page.getByText(d.palette, { exact: true }) }).first(), d.name).toBeVisible();
      }
      await box.fill('Conformance inbox');
      await expect(palette.getByRole('option').filter({ has: page.getByText('Conformance inbox', { exact: true }) })).toHaveCount(1);
      await box.press('Enter');
      await expect(page).toHaveURL(/\/app\/inbox\/[0-9a-f-]{36}$/);
      await expect(page.getByRole('link', { name: /Conformance inbox/ }).first()).toHaveAttribute('aria-current', 'page');
      expect(errors).toEqual([]);
    } finally {
      await context.close();
    }
  });
});
