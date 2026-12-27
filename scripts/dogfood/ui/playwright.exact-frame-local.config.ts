import { defineConfig, devices } from '@playwright/test';
import { ADMIN_STATE_PATH } from './helpers/auth';

// Opt-in, LOCAL ONLY: the exact original-frame decoder proof (#729).
//
// Not part of the standalone project, run-ui.sh, or any workflow. The proof
// imports a Vite source module (/src/lib/...ts), so it needs the local Vite
// dev server (the embedded production build CI runs has no such URL), a
// secure context for WebCodecs (localhost is one), and FFmpeg/FFprobe on
// this machine to generate its fixture. Google Chrome, when installed, is
// an optional cross-check next to the required Playwright Chromium.
//
// Run from scripts/dogfood/ui against the local Vite dev server:
//   STUDIO_A_HOST=http://localhost:5200 npx playwright test -c playwright.exact-frame-local.config.ts
//
// It reuses the repository's `setup` project (one shared admin session)
// and the same browser settings as `standalone`.
const STUDIO_A_HOST = process.env.STUDIO_A_HOST ?? 'http://localhost:5173';

export default defineConfig({
  outputDir: '.pw-results',
  reporter: [['list']],
  projects: [
    {
      name: 'setup',
      testDir: './tests/setup',
      testMatch: /.*\.setup\.ts/,
      use: { ...devices['Desktop Chrome'], baseURL: STUDIO_A_HOST, ignoreHTTPSErrors: true },
    },
    {
      name: 'exact-frame-local',
      testDir: './tests/exact-frame-local',
      dependencies: ['setup'],
      retries: 0,
      fullyParallel: false,
      use: {
        ...devices['Desktop Chrome'],
        baseURL: STUDIO_A_HOST,
        ignoreHTTPSErrors: true,
        storageState: ADMIN_STATE_PATH,
        locale: 'en-US',
      },
    },
  ],
});
