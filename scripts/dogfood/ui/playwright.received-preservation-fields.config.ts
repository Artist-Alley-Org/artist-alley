import { defineConfig, devices } from '@playwright/test';

// The received preservation and custom-value gate (#1776), run ONLY by
// scripts/dogfood/run-received-preservation-fields.sh against its own
// disposable stack and synthetic fixture
// (ui/fixtures/received-preservation-fields.sql).
//
// Its own config and testDir keep these fixture-only cases out of the
// normal suite: playwright.config.ts pins each of its projects to
// tests/setup, tests/standalone, tests/federation or tests/scale, so it
// never discovers tests/received-preservation-fields, and its denominator
// and skip audits are unchanged.
const STUDIO_A_HOST = process.env.STUDIO_A_HOST ?? 'http://app.aa:8080';

export default defineConfig({
  outputDir: '.pw-results-received-preservation-fields',
  reporter: [['list']],
  projects: [
    {
      name: 'received-preservation-fields',
      testDir: './tests/received-preservation-fields',
      use: {
        ...devices['Desktop Chrome'],
        baseURL: STUDIO_A_HOST,
        locale: 'en-US',
      },
    },
  ],
  // One fixture, changed by the runner between phases: serial, one worker,
  // no retries (a check that passes on a retry is a defect).
  fullyParallel: false,
  workers: 1,
  retries: 0,
  timeout: 60_000,
  expect: { timeout: 15_000 },
});
