import { test as base, expect } from '@playwright/test';

// Playwright creates an error-context attachment even with tracing disabled.
// Strip failure payloads before its built-in artifact fixture tears down.
export const test = base.extend<{ protectArtifacts: void }>({
  protectArtifacts: [async ({}, use, info) => {
    info.attach = async () => { throw new Error('Fixture attachments are disabled'); };
    try { await use(); }
    finally {
      info.errors.splice(0, info.errors.length, ...info.errors.map(error => ({
        message: 'Fixture assertion or operation failed',
        location: "location" in error ? error.location : undefined,
      })));
    }
  }, { auto: true }],
});
export { expect };
