import { readFileSync } from 'node:fs';
import { expect, test } from 'vitest';
import { compileExample, compileTimeoutMs } from './compile.js';

test('all TypeScript examples in the SDK README type-check against the source', () => {
  const blocks = [...readFileSync('README.md', 'utf8').matchAll(/^```ts\r?\n([\s\S]*?)^```/gm)].map(m => m[1]);
  expect(blocks.length).toBeGreaterThan(0);
  expect(compileExample(blocks.join('\n'))).toEqual([]);
}, compileTimeoutMs);
