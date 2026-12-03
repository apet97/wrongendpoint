// Development helper: sign in and capture screenshots of given paths.
// usage: node scripts/shot.mjs <baseUrl> <email> <password> <outDir> <path> [path...] [--dark] [--mobile] [--click=text]
import { chromium } from '@playwright/test';

const args = process.argv.slice(2);
const flags = args.filter((a) => a.startsWith('--'));
const [base, email, password, outDir, ...paths] = args.filter((a) => !a.startsWith('--'));
const mobile = flags.includes('--mobile');
const browser = await chromium.launch();
const context = await browser.newContext({ viewport: mobile ? { width: 390, height: 780 } : { width: 1440, height: 860 }, colorScheme: flags.includes('--dark') ? 'dark' : 'light', deviceScaleFactor: 1 });
const page = await context.newPage();
page.on('console', (m) => m.type() === 'error' && console.log('console error:', m.text()));
page.on('pageerror', (e) => console.log('page error:', e.message));
if (email === 'demo') {
  await page.goto(`${base}/`);
  await page.getByRole('button', { name: 'Try the live demo' }).click();
  await page.waitForURL('**/app/**');
  await page.waitForTimeout(6000);
} else if (email !== '-') {
  await page.goto(`${base}/login`);
  await page.getByLabel('Email').fill(email);
  await page.getByLabel('Password').fill(password);
  await page.getByRole('button', { name: 'Sign in' }).click();
  await page.waitForURL('**/app/**');
}
let i = 0;
for (const p of paths) {
  await page.goto(base + p);
  await page.waitForLoadState('networkidle').catch(() => {});
  for (const f of flags.filter((x) => x.startsWith('--click='))) {
    await page.getByText(f.slice(8), { exact: false }).first().click().catch((e) => console.log('click failed', e.message));
    await page.waitForTimeout(400);
  }
  await page.waitForTimeout(500);
  const file = `${outDir}/shot-${++i}${mobile ? '-m' : ''}${flags.includes('--dark') ? '-dark' : ''}.png`;
  await page.screenshot({ path: file });
  console.log(file, await page.title(), page.url());
}
await browser.close();
