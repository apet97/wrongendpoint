import { defineConfig, devices } from '@playwright/test';
import { lstatSync, mkdtempSync, readFileSync } from 'node:fs';
import path from 'node:path';

const root = process.env.WE_FIXTURE_OUTPUT_DIR ?? '';
const owner = process.env.WE_FIXTURE_OWNER ?? '';
const marker = path.join(root, '.we-fixture-owner');
if (!path.isAbsolute(root) || !/^[\w-]{1,96}$/.test(owner) || !lstatSync(root).isDirectory() ||
    !lstatSync(marker).isFile() || readFileSync(marker, 'utf8') !== owner + '\n')
  throw new Error('Allocated fixture output and owner marker required');

// Playwright clears outputDir at startup. Give it a newly created child only.
const outputDir = mkdtempSync(path.join(root, 'playwright-'));
const probe = process.env.WE_ARTIFACT_PROBE === '1';
const connectorFixture = !probe && process.env.WE_E2E_CONNECTORS === '1';
// Keep the receiver descriptor outside Playwright's output cleanup.
if (connectorFixture) process.env.WE_E2E_CONNECTOR_DESCRIPTOR ??= path.join(mkdtempSync(path.join(root, 'playwright-')), 'connectors.json');
else delete process.env.WE_E2E_CONNECTOR_DESCRIPTOR;
const port = Number(process.env.WE_E2E_PORT);
if (!Number.isInteger(port) || port < 1 || port > 65535) throw new Error('Allocated E2E port required');
const engines = { chromium: devices['Desktop Chrome'], firefox: devices['Desktop Firefox'], webkit: devices['Desktop Safari'] };
const engine = (process.env.WE_BROWSER ?? 'chromium') as keyof typeof engines;
if (!Object.hasOwn(engines, engine)) throw new Error('Unsupported browser');
process.env.PLAYWRIGHT_NO_COPY_PROMPT = '1';
process.env.PLAYWRIGHT_LAST_RUN_OUTPUT_FILE = path.join(outputDir, '.last-run.json');
export default defineConfig({
  testDir: './tests',
  testMatch: probe ? 'sensitive.probe.ts' : '**/*.spec.ts',
  fullyParallel: false,
  workers: 1,
  retries: 0,
  timeout: 45_000,
  expect: { timeout: 10_000 },
  outputDir,
  // One project named after the selected engine, so `--project=chromium` (the
  // default WE_BROWSER) selects the same run as no project filter.
  projects: [{ name: engine }],
  preserveOutput: 'never',
  quiet: true,
  reporter: [['./tests/status-reporter.ts']],
  use: {
    baseURL: `http://127.0.0.1:${port}`,
    ...engines[engine],
    trace: 'off', screenshot: 'off', video: 'off',
    viewport: { width: 1440, height: 900 },
  },
  webServer: probe ? undefined : {
    command: './scripts/serve.sh',
    wait: { stdout: /^Fixture API ready$/m },
    gracefulShutdown: { signal: 'SIGTERM', timeout: 10_000 },
    timeout: 60_000,
    stdout: 'ignore',
    stderr: 'ignore',
  },
});
