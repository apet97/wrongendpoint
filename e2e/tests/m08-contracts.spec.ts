import { expect, test } from './test';

test('customer contract approval and Inbox inference honor the visible capture', async ({ page, context }) => {
  const api = context.request;
  const account = { email: 'owner@example.com', password: 'correct horse battery staple' };
  const instance = await (await api.get('/api/v1/instance')).json();
  const login = instance.setup_required
    ? await api.post('/api/v1/auth/setup', { data: { ...account, name: 'Owner', workspace_name: 'Fixture', setup_token: process.env.WE_SETUP_TOKEN } })
    : await api.post('/api/v1/auth/login', { data: account });
  expect(login.status()).toBe(200);
  const { workspaces } = await login.json();
  const headers = { 'X-Wrongendpoint-Workspace': workspaces[0].id };
  const endpoint = await api.post('/api/v1/endpoints', { headers, data: { name: 'Contract capture source', redaction: { json_fields: ['private_field'] } } });
  expect(endpoint.status()).toBe(201);
  const source = await endpoint.json();

  await page.goto('/app/contracts');
  await page.getByRole('button', { name: 'Import OpenAPI' }).click();
  const dialog = page.getByRole('dialog');
  await dialog.getByLabel('Contract name').fill('Customer order contract');
  await dialog.getByLabel('OpenAPI document').fill(`openapi: 3.1.0
paths:
  /order:
    post:
      requestBody:
        content:
          application/json:
            schema:
              type: object
      responses:
        '200':
          description: Accepted
`);
  await dialog.getByRole('button', { name: 'Save draft' }).click();
  await expect(page.getByRole('heading', { name: 'Customer order contract' })).toBeVisible();
  await page.getByRole('button', { name: 'Approve revision 1' }).click();
  await page.getByLabel('Endpoint', { exact: true }).selectOption({ label: 'Contract capture source' });
  await page.getByLabel('Include accepted unsigned producers').check();
  await page.getByRole('button', { name: 'Bind source' }).click();
  await expect(page.getByText('Source bound to the approved revision.')).toBeVisible();

  const capture = await api.post(source.url + '/order', { data: { public_field: 12, private_field: 'fixture-private-value' } });
  expect(capture.status()).toBe(200);
  await expect(page.getByText('POST /order · request · indeterminate', { exact: true })).toBeVisible();
  await page.goto('/app/events/' + capture.headers()['x-wrongendpoint-event-id']);
  await page.getByRole('button', { name: 'More actions' }).click();
  await page.getByRole('menuitem', { name: 'Inspect request contract' }).click();
  await dialog.getByRole('button', { name: 'Infer visible JSON schema' }).click();
  await expect(dialog.getByText(/public_field/)).toBeVisible();
  await expect(dialog.getByText(/private_field|fixture-private-value/)).toHaveCount(0);
  await dialog.getByLabel('Customer contract').selectOption({ label: 'Customer order contract · revision 1' });
  await dialog.getByRole('button', { name: 'Validate visible request' }).click();
  await expect(dialog.getByText('POST /order · indeterminate', { exact: true })).toBeVisible();
});
