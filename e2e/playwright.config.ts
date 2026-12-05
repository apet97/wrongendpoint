import { defineConfig, devices } from '@playwright/test';

const port = Number(process.env.WE_E2E_PORT ?? 8492);

const engines = { chromium: devices['Desktop Chrome'], firefox: devices['Desktop Firefox'], webkit: devices['Desktop Safari'] };
const engine = (process.env.WE_BROWSER ?? 'chromium') as keyof typeof engines;
if (!(engine in engines)) throw new Error(`WE_BROWSER must be chromium, firefox or webkit, got ${engine}`);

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
