// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// federation-pair-prefill-1797.spec.ts
//
// #1797: Pair on a directory entry is meant to open Peers with the pair
// form filled in. The Directories page navigated to
// /admin/federation/peers#pair=<url>&name=<name>, but nothing on Peers
// read the hash, so the admin landed on an empty page and had to copy the
// URL by hand.
//
// What must hold, for the bootstrap admin (system.admin), through the
// real SvelteKit navigation the button makes:
//   - Directories -> Browse -> Pair lands on Peers with that hash;
//   - Pair by URL is open with the entry's URL and display name filled
//     in, intact, including characters that need encoding;
//   - nothing is sent: the admin still presses Send handshake.
//
// WHY THE DIRECTORY IS STUBBED. A standalone stack subscribes to no
// directory, so there is no entry to press Pair on. Only the directory
// list and its entries are stubbed, as federation-readonly-controls-1788
// does; the session, the admin shell and both pages are real.

import { test, expect, type Page } from '../../helpers/test';

const NOW = '2026-12-24T10:00:00Z';
const DIR_ID = '1797bbbb-0000-4000-8000-000000000001';
const ENTRY_URL = 'https://listed-1797.example/studio?a=1&b=2';
const ENTRY_NAME = 'Ink & Paper = Studio 1797';

const READS: Record<string, unknown> = {
  '/api/v1/admin/federation/directories': {
    items: [
      {
        id: DIR_ID,
        directory_url: 'https://directory-1797.example',
        operator_name: 'Directory 1797',
        operator_public_key: '',
        operator_fingerprint: 'fp-directory-1797',
        enabled: true,
        last_polled_at: null,
        last_poll_status: 'never_polled',
        last_poll_error: '',
        poll_interval_seconds: 3600,
        notes: '',
        subscribed_at: NOW,
        subscribed_by_user_ref: 1,
        publish_status: 'not_published',
      },
    ],
  },
  [`/api/v1/admin/federation/directories/${DIR_ID}/entries`]: {
    items: [
      {
        id: 'entry-1797',
        directory_id: DIR_ID,
        instance_url: ENTRY_URL,
        display_name: ENTRY_NAME,
        instance_public_key: '',
        fingerprint: 'fp-listed-1797',
        verified_at: NOW,
        verified_via: 'dns',
        cached_at: NOW,
      },
    ],
  },
};

async function stubReads(page: Page): Promise<void> {
  await page.route('**/api/v1/admin/federation/directories**', (route) => {
    const req = route.request();
    const path = new URL(req.url()).pathname;
    if (req.method() === 'GET' && path in READS) {
      return route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify(READS[path]) });
    }
    return route.fallback();
  });
}

test.describe('a directory entry Pair opens a filled Pair by URL form (#1797)', () => {
  test('Directories -> Browse -> Pair lands on Peers with the form filled in and nothing sent', async ({ page }) => {
    await stubReads(page);
    const writes: string[] = [];
    page.on('request', (req) => {
      if (req.method() !== 'GET' && /\/api\/v1\/admin\/federation\//.test(req.url())) {
        writes.push(`${req.method()} ${new URL(req.url()).pathname}`);
      }
    });

    await page.goto('/admin/federation/directories');
    const col = page.locator('aside[aria-label="Admin"] + section');
    await col.getByRole('button', { name: 'Browse' }).click();
    const entry = col.locator('li', { hasText: ENTRY_NAME });
    await expect(entry).toBeVisible();
    await entry.getByRole('button', { name: 'Pair', exact: true }).click();

    await expect(page).toHaveURL(/\/admin\/federation\/peers#pair=/);
    expect(new URL(page.url()).hash).toBe(
      `#pair=${encodeURIComponent(ENTRY_URL)}&name=${encodeURIComponent(ENTRY_NAME)}`,
    );

    const form = col.locator('form', { has: page.getByRole('heading', { name: 'Pair by URL' }) });
    await expect(form).toBeVisible();
    await expect(form.locator('input[type=url]')).toHaveValue(ENTRY_URL);
    await expect(form.locator('input[type=text]')).toHaveValue(ENTRY_NAME);
    await expect(form.getByRole('button', { name: 'Send handshake' })).toBeEnabled();
    expect(writes, 'prefilling sent nothing').toEqual([]);
  });
});
