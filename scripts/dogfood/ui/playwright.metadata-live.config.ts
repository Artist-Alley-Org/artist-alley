import { defineConfig, devices } from '@playwright/test';

// The live four-field metadata gate (#1577), run ONLY against two
// separately deployed instances that a disposable runner paired with
// ordinary Pair by URL. It is never part of the normal suite:
// playwright.config.ts pins each of its projects to tests/setup,
// tests/standalone, tests/federation or tests/scale, so it never discovers
// tests/metadata-live, and its denominator and skip audits are unchanged.
//
// The runner names the receiving instance (METADATA_LIVE_BASE_URL, an
// https URL under the TLS name its certificate carries) and where results
// go (METADATA_LIVE_OUT). Certificates are verified normally: the runner
// installs its own isolated rehearsal root, and nothing else, into the
// disposable browser container's ordinary trust stores (the system store,
// read by the spec's API requests, and the browser's own NSS database),
// so no exception, insecure flag or accepted warning is configured here.
const BASE_URL = process.env.METADATA_LIVE_BASE_URL;
if (!BASE_URL || !BASE_URL.startsWith('https://')) {
  throw new Error(
    'playwright.metadata-live.config.ts: METADATA_LIVE_BASE_URL must name the receiving instance as an https URL; this gate runs only from its live runner',
  );
}
const OUT = process.env.METADATA_LIVE_OUT ?? '.pw-results-metadata-live';

export default defineConfig({
  outputDir: `${OUT}/results`,
  reporter: [['list'], ['json', { outputFile: `${OUT}/report.json` }]],
  projects: [
    {
      name: 'metadata-live',
      testDir: './tests/metadata-live',
      use: {
        ...devices['Desktop Chrome'],
        baseURL: BASE_URL,
        locale: 'en-US',
      },
    },
  ],
  // One live pair, changed by the runner between phases: serial, one
  // worker, no retries (a value that appears only on a retry is a defect).
  fullyParallel: false,
  workers: 1,
  retries: 0,
  timeout: 60_000,
  expect: { timeout: 15_000 },
});
