import AxeBuilder from '@axe-core/playwright';
import { readFileSync } from 'node:fs';
import { expect, test } from './test';

test('workflow editors share a mapped action and integration suites retain their runs', async ({ page }) => {
  const account = { email: 'owner@example.com', password: 'correct horse battery staple' };
  const instance = await (await page.request.get('/api/v1/instance')).json();
  const login = await page.request.post('/api/v1/auth/' + (instance.setup_required ? 'setup' : 'login'), {
    data: instance.setup_required ? {
      ...account, name: 'Fixture Owner', workspace_name: 'Fixture', setup_token: process.env.WE_SETUP_TOKEN,
    } : account,
  });
  expect(login.status()).toBe(200);
  const { workspaces } = await login.json();
  const workspace = workspaces[0].id;
  const headers = { 'X-WrongEndpoint-Workspace': workspace };
  const post = async (path: string, data: object) => {
    const response = await page.request.post('/api/v1' + path, { headers, data });
    expect(response.status()).toBe(201);
    return response.json();
  };
  const mapping = await post('/mapping-profiles', { name: 'Fixture action input', definition: {
    input_format: 'json', output_format: 'json', expression: "{'payload':body.message}",
  } });
  await page.goto('/app/workflows');
  await page.getByRole('button', { name: 'New workflow' }).click();
  const editor = page.getByRole('dialog', { name: 'New workflow' });
  await editor.getByLabel('Workflow name').fill('Browser connector workflow');
  await editor.getByLabel('Action', { exact: true }).selectOption('connector');
  const catalog = (await (await page.request.get('/api/v1/connector-actions', { headers })).json()) as { id: string; version: number }[];
  const pg = catalog.find(action => action.id === 'postgres.insert')!;
  await editor.getByLabel('Catalog action').selectOption(pg.id + ':' + pg.version);
  await editor.getByLabel('Input mapping').selectOption(mapping.id + ':1');
  await editor.getByRole('button', { name: 'JSON', exact: true }).click();
  const source = editor.getByLabel('Workflow definition');
  const draft = JSON.parse(await source.inputValue());
  expect(draft.steps[0].connector.action).toBe(pg.id);
  expect(draft.steps[0].connector.version).toBe(pg.version);
  expect(draft.steps[0].mapping).toEqual({ id: mapping.id, revision: 1 });
  if (process.env.WE_E2E_CONNECTOR_DESCRIPTOR) {
    const receiver: string = JSON.parse(readFileSync(process.env.WE_E2E_CONNECTOR_DESCRIPTOR, 'utf8'));
    const proof = await page.request.get(receiver + '/proof?workspace=' + workspace);
    expect(proof.ok()).toBe(true);
    const binding = await post('/connectors', { evidence: await proof.text() });
    draft.steps[0].connector = { action: binding.action, version: binding.version, binding_id: binding.id };
    await source.fill(JSON.stringify(draft));
    await editor.getByRole('button', { name: 'Visual', exact: true }).click();
    await expect(editor.getByLabel('Connector binding')).toHaveValue(binding.id);
    await editor.getByRole('button', { name: 'Publish revision' }).click();
    await expect(editor).toBeHidden();
    await page.getByRole('button', { name: 'Run workflow' }).click();
    await page.getByLabel('Run input (JSON)').fill('{"message":"Browser connector test"}');
    const before = await (await page.request.get(receiver + '/count')).json();
    await page.getByRole('button', { name: 'Start run' }).click();
    await expect(page.getByRole('table').getByRole('row').filter({ hasText: 'start' })).toContainText('succeeded');
    expect(await (await page.request.get(receiver + '/count')).json()).toBe(before + 1);
  } else {
    await editor.getByRole('button', { name: 'Cancel', exact: true }).click();
  }

  const endpoint = await post('/endpoints', { name: 'Integration suite endpoint', response_status: 202 });
  await post('/test-cases', {
    name: 'Endpoint accepts the fixture', target: { type: 'endpoint', id: endpoint.id },
    request: { method: 'POST', body: '{"test":true}' }, assertions: [{ type: 'status', value: '202' }],
  });
  await page.goto('/app/tests/suites');
  await page.getByRole('button', { name: 'New suite' }).click();
  const suiteEditor = page.getByRole('dialog', { name: 'New integration suite' });
  await suiteEditor.getByLabel('Add a saved case').selectOption({ label: 'Endpoint accepts the fixture' });
  const definition = suiteEditor.getByLabel('Suite definition (JSON)');
  const suite = JSON.parse(await definition.inputValue());
  suite.name = 'Browser integration suite';
  suite.rows = [{ name: 'primary' }, { name: 'secondary' }];
  await definition.fill(JSON.stringify(suite));
  await suiteEditor.getByRole('button', { name: 'Publish revision' }).click();
  await expect(page.getByRole('heading', { name: 'Browser integration suite' })).toBeVisible();
  await page.getByRole('button', { name: 'Run suite', exact: true }).click();
  const results = page.getByRole('region', { name: 'Suite results' });
  await expect(results.getByRole('status')).toHaveText('passed · 2 of 2 recorded');
  const runID = (await results.locator('code').textContent())!;
  await page.reload();
  await page.getByLabel('Retained suite run ID').fill(runID);
  await page.getByRole('button', { name: 'Open run' }).click();
  await expect(results.getByText('primary', { exact: true })).toBeVisible();
  await expect(results.getByText('secondary', { exact: true })).toBeVisible();

  await page.setViewportSize({ width: 320, height: 760 });
  await expect.poll(() => page.evaluate(() => document.documentElement.scrollWidth)).toBe(320);
  const audit = await new AxeBuilder({ page }).withTags(['wcag2a', 'wcag2aa', 'wcag21a', 'wcag21aa']).analyze();
  expect(audit.violations.filter(issue => issue.impact === 'serious' || issue.impact === 'critical').map(issue => issue.id)).toEqual([]);
});
