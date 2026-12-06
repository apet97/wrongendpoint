import type { Reporter, TestCase, TestResult, FullResult } from '@playwright/test/reporter';

// Error messages, attachment bodies, URLs and page snapshots can all contain
// credentials. Emit only runner-owned status and numeric source locations.
export default class StatusReporter implements Reporter {
  printsToStdio() { return true; }
  onTestEnd(test: TestCase, result: TestResult) {
    if (result.annotations.some(a => a.type === "synthetic-credential-rendered")) console.log("Synthetic credential rendered");
    if (result.status !== 'passed') console.log(`Test at line ${test.location.line}: ${result.status} (line ${result.error?.location?.line ?? 0})`);
  }
  onEnd(result: FullResult) { console.log(`Playwright ${result.status}`); }
}
