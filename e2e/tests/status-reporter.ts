import type { Reporter, TestCase, TestResult, TestStep, FullResult } from '@playwright/test/reporter';

function failureLine(steps: TestStep[], file: string): number | undefined {
  for (const step of steps) {
    if (!step.error) continue;
    const nested = failureLine(step.steps, file);
    if (nested !== undefined) return nested;
    if (step.location?.file === file) return step.location.line;
  }
}

// Error messages, attachment bodies, URLs and page snapshots can all contain
// credentials. Emit only runner-owned status and numeric source locations.
export default class StatusReporter implements Reporter {
  printsToStdio() { return true; }
  onTestEnd(test: TestCase, result: TestResult) {
    if (result.annotations.some(a => a.type === "synthetic-credential-rendered")) console.log("Synthetic credential rendered");
    if (result.status !== 'passed') {
      // Error sanitization may remove the location. Runner steps also retain it.
      const line = failureLine(result.steps, test.location.file) ?? result.error?.location?.line ?? 0;
      console.log(`Test at line ${test.location.line}: ${result.status} (line ${line})`);
    }
  }
  onEnd(result: FullResult) { console.log(`Playwright ${result.status}`); }
}
