import { defineConfig, devices } from '@playwright/test';

const port = Number(process.env.WE_E2E_PORT ?? 8492);

// One browser engine for each run: WE_BROWSER=chromium (default), firefox or webkit.
// Each run starts its own server with an empty database, so the engines cannot be
// projects of one run.
const engines = { chromium: devices['Desktop Chrome'], firefox: devices['Desktop Firefox'], webkit: devices['Desktop Safari'] };
const engine = (process.env.WE_BROWSER ?? 'chromium') as keyof typeof engines;
if (!(engine in engines)) throw new Error(`WE_BROWSER must be chromium, firefox or webkit, got ${engine}`);

// The tests share one server and build on each other (setup -> capture -> route -> replay),
// so they run in file order with a single worker.
export default defineConfig({
  testDir: './tests',
  fullyParallel: false,
  workers: 1,
  retries: 0,
  timeout: 45_000,
  expect: { timeout: 10_000 },
  reporter: [['list'], ['html', { open: 'never' }]],
  use: {
    baseURL: `http://localhost:${port}`,
    trace: 'retain-on-failure',
    screenshot: 'only-on-failure',
    ...engines[engine],
    viewport: { width: 1440, height: 900 },
  },
  webServer: {
    command: './scripts/serve.sh',
    url: `http://localhost:${port}/readyz`,
    reuseExistingServer: false,
    timeout: 60_000,
    stdout: 'ignore',
    stderr: 'pipe',
  },
});
