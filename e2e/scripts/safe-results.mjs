// CI uploads only the newly created summary. Reject unexpected entries,
// symlinks and noncanonical runner metadata before selecting any output.
import { lstatSync, readFileSync, readdirSync, writeFileSync } from 'node:fs';
import path from 'node:path';
import { fileURLToPath } from 'node:url';

export function inspect(root, owner) {
  const fail = () => { throw new Error('Refusing contaminated fixture output'); };
  const marker = path.join(root, '.we-fixture-owner');
  if (!lstatSync(root).isDirectory() || !lstatSync(marker).isFile() || readFileSync(marker,'utf8') !== owner + '\n') fail();
  let report;
  for (const entry of readdirSync(root, { withFileTypes: true })) {
    if (entry.name === '.we-fixture-owner') continue;
    if (!entry.isDirectory() || !/^playwright-[a-zA-Z0-9]{6}$/.test(entry.name)) fail();
    const dir = path.join(root, entry.name);
    for (const file of readdirSync(dir, { withFileTypes: true })) {
      if (report || !file.isFile() || file.name !== '.last-run.json') fail();
      const bytes = readFileSync(path.join(dir, file.name), 'utf8');
      const data = JSON.parse(bytes);
      if (!['passed','failed','interrupted','timedout'].includes(data.status) ||
          !Array.isArray(data.failedTests) || !data.failedTests.every(id => typeof id === 'string' && /^[0-9a-f]{20}-[0-9a-f]{20}$/.test(id)) ||
          bytes !== JSON.stringify({ status: data.status, failedTests: data.failedTests }, null, 2)) fail();
      report = { status: data.status, failed: data.failedTests.length };
    }
  }
  if (!report) fail();
  return report;
}

if (process.argv[1] && path.resolve(process.argv[1]) === fileURLToPath(import.meta.url)) {
  try {
    const root = process.env.WE_FIXTURE_OUTPUT_DIR;
    const report = inspect(root, process.env.WE_FIXTURE_OWNER);
    writeFileSync(path.join(root, 'summary.json'), JSON.stringify(report) + '\n', { flag: 'wx', mode: 0o600 });
  } catch {
    console.error('Refusing contaminated or incomplete fixture output');
    process.exitCode = 1;
  }
}
