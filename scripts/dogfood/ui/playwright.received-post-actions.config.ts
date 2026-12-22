import { defineConfig, devices } from '@playwright/test';

// The named received-post action gate (#1608), run ONLY by
// scripts/dogfood/run-received-post-actions.sh against its own disposable
// stack and synthetic fixture (ui/fixtures/received-post-actions.sql).
//
// Its own config and testDir keep these fixture-only cases out of the
// normal suite: playwright.config.ts pins each of its projects to
// tests/setup, tests/standalone, tests/federation or tests/scale, so it
// never discovers tests/received-post-actions, and its denominator and
// skip audits are unchanged.
const STUDIO_A_HOST = process.env.STUDIO_A_HOST ?? 'http://app.aa:8080';

export default defineConfig({
  outputDir: '.pw-results-received-post-actions',
  reporter: [['list']],
  projects: [
    {
      name: 'received-post-actions',
      testDir: './tests/received-post-actions',
      use: {
        ...devices['Desktop Chrome'],
        baseURL: STUDIO_A_HOST,
        locale: 'en-US',
      },
    },
  ],
  // One fixture, mutated between the runner's two phases: serial, one
  // worker, no retries (a refusal that passes on a retry is a defect).
  fullyParallel: false,
  workers: 1,
  retries: 0,
  timeout: 30_000,
  expect: { timeout: 15_000 },
});
