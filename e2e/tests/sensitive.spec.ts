import { test, expect } from './test';
import { randomUUID } from 'node:crypto';
import { spawnSync } from 'node:child_process';
import { createRequire } from 'node:module';
import { mkdirSync, mkdtempSync, readFileSync, readdirSync, rmSync, writeFileSync } from 'node:fs';
import path from 'node:path';

test('sensitive fixture artifacts', async () => {
  test.setTimeout(90_000);
  const root = mkdtempSync(path.join(process.env.WE_FIXTURE_OUTPUT_DIR!, 'probe-'));
  try {
    const output = path.join(root, 'output');
    const temp = path.join(root, 'temp');
    mkdirSync(output); mkdirSync(temp);
    const canary = randomUUID();
    const env = { ...process.env, WE_FIXTURE_OUTPUT_DIR: output, WE_ARTIFACT_PROBE: '1', WE_PROBE_CANARY: canary, TMPDIR: temp, TMP: temp, TEMP: temp };
    writeFileSync(path.join(output, '.we-fixture-owner'), process.env.WE_FIXTURE_OWNER + '\n');
    const cwd = path.resolve(import.meta.dirname, '..');
    const cli = createRequire(import.meta.url).resolve('@playwright/test/cli');
    const run = spawnSync(process.execPath, [cli, 'test'], { cwd, env, encoding: 'utf8', timeout: 60_000 });
    expect(run.status).toBe(1);
    const log = run.stdout + run.stderr;
    expect(log.includes(canary)).toBe(false);
    expect(log.match(/Synthetic credential rendered/g)?.length).toBe(3);
    expect(log.match(/Test at line \d+: failed \(line [1-9]\d*\)/g)?.length).toBe(3);
    const select = () => spawnSync(process.execPath, ['scripts/safe-results.mjs'], { cwd, env, encoding: 'utf8' });
    expect(select().status).toBe(0);
    const summary = path.join(output, 'summary.json');
    expect(JSON.parse(readFileSync(summary, 'utf8'))).toEqual({ status: 'failed', failed: 3 });
    rmSync(summary);
    for (const name of ['error-context.md', 'trace.zip', 'screenshot.png', 'attachment.txt', 'index.html', 'server.log']) {
      writeFileSync(path.join(output, name), canary);
      const refused = select();
      expect(refused.status).toBe(1);
      expect((refused.stdout + refused.stderr).includes(canary)).toBe(false);
      rmSync(path.join(output, name));
    }
    const runDir = readdirSync(output, { withFileTypes: true }).find(entry =>
      entry.isDirectory() && readdirSync(path.join(output, entry.name)).includes('.last-run.json'));
    const lastRun = path.join(output, runDir!.name, '.last-run.json');
    writeFileSync(lastRun, JSON.stringify({ status: 'failed', failedTests: [canary] }));
    const contaminated = select();
    expect(contaminated.status).toBe(1);
    expect((contaminated.stdout + contaminated.stderr).includes(canary)).toBe(false);
    expect(readdirSync(output)).not.toContain('summary.json');
    // Browsers may leave empty directories or compiler caches. Inspect every
    // remaining file for the canary and reject any browser artifacts.
    for (const entry of readdirSync(temp, { recursive: true, withFileTypes: true })) {
      if (entry.isDirectory()) continue;
      expect(entry.isFile()).toBe(true);
      expect(/\.(png|jpe?g|webm|zip|html|log)$/i.test(entry.name)).toBe(false);
      const data = readFileSync(path.join(entry.parentPath, entry.name));
      expect(data.includes(canary)).toBe(false);
      for (const signature of ['89504e470d0a1a0a', 'ffd8ff', '504b0304']) {
        expect(data.subarray(0, signature.length / 2).equals(Buffer.from(signature, 'hex'))).toBe(false);
      }
    }
  } finally { rmSync(root, { recursive: true, force: true }); }
});
