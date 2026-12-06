import { test, expect } from './test';

// Use the product pages and inject synthetic credential responses. Each
// expected assertion failure runs through the ordinary Playwright reporter.
for (const flow of ['reset link', 'MFA enrollment', 'empty setup token']) {
  test(flow, async ({ page }, info) => {
    const secret = process.env.WE_PROBE_CANARY!;
    let displayed: string;
    if (flow === 'empty setup token') {
      await page.route('**/api/v1/instance', route => route.fulfill({ json: { setup_required: true } }));
      await page.goto('/setup');
      await page.getByLabel('Your name').fill(secret);
      await page.getByRole('button', { name: 'Create account' }).click();
      expect(await page.getByLabel('Setup token').evaluate(el => (el as HTMLInputElement).validity.valueMissing)).toBe(true);
      displayed = await page.getByLabel('Your name').inputValue();
    } else {
      await page.route('**/api/v1/auth/me', route => route.fulfill({ json: { user: { is_instance_admin: true }, workspaces: [] } }));
      if (flow === 'reset link') {
        await page.route('**/api/v1/admin/password-reset-links', route => route.fulfill({
          json: route.request().method() === 'POST' ? { url: '/reset-password#' + secret } : [],
        }));
        await page.goto('/account/reset-links');
        await page.getByLabel('Account email').fill('fixture@example.test');
        await page.getByRole('button', { name: 'Create reset link' }).click();
        displayed = await page.getByLabel('One-time reset link').inputValue();
      } else {
        const png = await page.evaluate(value => {
          const canvas = document.createElement('canvas');
          canvas.width = 320;
          canvas.getContext('2d')!.fillText(value, 4, 20);
          return canvas.toDataURL('image/png').split(',')[1];
        }, secret);
        await page.route('**/api/v1/me/mfa/enroll', route => route.fulfill({ json: { secret, qr_png_base64: png } }));
        await page.goto('/account/security');
        await page.getByRole('button', { name: 'Set up authenticator' }).click();
        displayed = await page.getByTestId('setup-key').innerText();
        await page.getByRole('img', { name: /QR code/ }).evaluate(el => (el as HTMLImageElement).decode());
      }
    }
    expect(displayed.includes(secret)).toBe(true);
    info.annotations.push({ type: 'synthetic-credential-rendered' });
    console.error(secret);
    await expect(info.attach('diagnostic', { body: secret })).rejects.toThrow('Fixture attachments are disabled');
    expect(displayed).toBe('expected synthetic failure');
  });
}
