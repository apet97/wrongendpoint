// Development helper: open a demo session and capture the main screens.
import { chromium } from '@playwright/test';
const [base, outDir, scheme = 'light', size = 'desktop'] = process.argv.slice(2);
const browser = await chromium.launch();
const context = await browser.newContext({ viewport: size === 'mobile' ? { width: 390, height: 800 } : { width: 1440, height: 880 }, colorScheme: scheme });
const page = await context.newPage();
page.on('console', (m) => m.type() === 'error' && !m.text().includes('401') && console.log('console error:', m.text()));
page.on('pageerror', (e) => console.log('page error:', e.message));
await page.goto(`${base}/`);
await page.getByRole('button', { name: 'Try the live demo' }).click();
await page.waitForURL('**/app/**');
await page.waitForTimeout(7000); // let demo deliveries run
const shot = async (name) => { await page.waitForTimeout(600); await page.screenshot({ path: `${outDir}/${name}-${scheme}-${size}.png` }); console.log(name, page.url()); };
// Inbox: select Stripe endpoint and the newest event.
await page.getByRole('link', { name: /Stripe payments/ }).click();
await page.waitForTimeout(500);
await page.locator('.event-row').first().click();
await shot('01-inbox');
for (const tab of ['Headers', 'Verification', 'Deliveries', 'Timeline']) {
  await page.getByRole('tab', { name: new RegExp(tab) }).click();
  await shot(`02-inspector-${tab.toLowerCase()}`);
}
const routes = [['03-deliveries', '/app/deliveries'], ['04-dead', '/app/deliveries?status=dead'], ['05-destinations', '/app/destinations'], ['06-routes', '/app/routes'], ['07-mocks', '/app/mocks'], ['08-tests', '/app/tests'], ['09-tests-send', '/app/tests/send'], ['10-operations', '/app/operations'], ['11-settings', '/app/settings/workspace'], ['12-tokens', '/app/settings/tokens'], ['13-api', '/app/api'], ['14-replays', '/app/replays']];
for (const [name, path] of routes) {
  await page.goto(base + path);
  await page.waitForLoadState('networkidle').catch(() => {});
  if (name === '03-deliveries' || name === '04-dead') await page.locator('tr.clickable').first().click().catch(() => {});
  if (name === '05-destinations') await page.locator('tr.clickable').first().click().catch(() => {});
  if (name === '07-mocks') await page.locator('tr.clickable').first().click().catch(() => {});
  if (name === '08-tests') await page.locator('a.list-row').first().click().catch(() => {});
  await shot(name);
}
await browser.close();
