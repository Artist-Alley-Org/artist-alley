// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// admin-table-height-1798.spec.ts
//
// #1798: tables collapsed to zero height on tall admin pages.
//
// The admin content column is a scrolling flex column
// (web/src/routes/admin/+layout.svelte), so every top-level element of
// an admin page is a flex item. A flex item whose overflow is not
// `visible` (the usual `overflow-x-auto` / `overflow-hidden` table
// wrapper) has an automatic minimum height of 0, and with the default
// `flex-shrink: 1` the browser squeezes it once the page is taller than
// the column: the Federation shares wrapper measured clientHeight 0 with
// 203px of table inside it.
//
// What must hold, on a page taller than the column, at 390px and 1080p:
//   - EVERY table keeps its height: each clipping ancestor between the
//     table and the column is at least as tall as the table (checking
//     only the first table would miss the one below it);
//   - every clipping top-level element of the page shows all of its
//     content, unless it opted into flex sizing itself (the API explorer
//     embed is flex-1 on purpose and scrolls inside).
//
// Two halves:
//   1. Federation peers, shares and directories with enough stubbed rows
//      to be taller than the viewport at both widths. Only the list reads
//      are stubbed; the session and the admin shell are real.
//   2. A sweep of every admin page that has one of these wrappers. A
//      standalone stack has short lists, so each page is made tall by
//      adding a spacer to the bottom of the column, which is the same
//      thing more rows would do.

import { test, expect, type Page } from '../../helpers/test';
import type { Locator } from '@playwright/test';

const NOW = '2026-12-24T10:00:00Z';
const PEER_ID = '1798aaaa-0000-4000-8000-000000000001';
const DIR_ID = '1798bbbb-0000-4000-8000-000000000002';

const VIEWPORTS = [
  { name: '1080p', width: 1920, height: 1080 },
  { name: '390px', width: 390, height: 844 },
];

const hex = (n: number) => n.toString(16).padStart(12, '0');

const peerRow = (i: number, status: string) => ({
  id: i === 0 ? PEER_ID : `1798${status === 'connected' ? 'cc' : 'dd'}00-0000-4000-8000-${hex(i)}`,
  instance_url: `https://studio-${status}-${i}.example`,
  display_name: `Studio ${status === 'connected' ? 'Peer' : 'Pending'} 1798-${i}`,
  instance_public_key: '',
  trust_tier: 'connected',
  encryption_policy: 'plaintext',
  enabled: true,
  blocked: false,
  inbound_muted: false,
  inbound_filters: [],
  status,
  handshake_at: NOW,
  handshake_by_user_ref: 1,
  notes: '',
  share_in_visible_list: false,
  created_at: NOW,
  updated_at: NOW,
});

const shareRow = (i: number) => ({
  id: `1798ee00-0000-4000-8000-${hex(i)}`,
  grantor_user_ref: 1,
  object_kind: 'post',
  // Distinct first eight characters: the table shows the object id that far.
  object_id: `1798${i.toString(16).padStart(4, '0')}-0000-4000-8000-${hex(i)}`,
  peer_id: PEER_ID,
  target_user_url: null,
  scope: 'view',
  notes: '',
  granted_activity_id: `1798f000-0000-4000-8000-${hex(i)}`,
  granted_at: NOW,
  created_at: NOW,
  updated_at: NOW,
  allow_original: false,
  allow_access_copies: false,
});

const range = (n: number) => Array.from({ length: n }, (_, i) => i);

const READS: Record<string, unknown> = {
  '/api/v1/admin/federation/peers': { items: range(30).map((i) => peerRow(i, 'connected')) },
  '/api/v1/admin/federation/peers/pending-inbound': { items: range(4).map((i) => peerRow(i + 1, 'pending_inbound')) },
  '/api/v1/admin/federation/suggestions': {
    items: range(8).map((i) => ({
      id: `suggestion-1798-${i}`,
      source_peer_id: PEER_ID,
      source_display_name: 'Studio Peer 1798-0',
      source_url: 'https://studio-connected-0.example',
      suggested_url: `https://suggested-1798-${i}.example`,
      suggested_display_name: `Suggested Studio 1798-${i}`,
      suggested_public_key: '',
      suggested_fingerprint: `fp-suggested-1798-${i}`,
      cached_at: NOW,
    })),
  },
  '/api/v1/admin/federation/directories': {
    items: range(6).map((i) => ({
      id: i === 0 ? DIR_ID : `1798bb00-0000-4000-8000-${hex(i)}`,
      directory_url: `https://directory-1798-${i}.example`,
      operator_name: `Directory 1798-${i}`,
      operator_public_key: '',
      operator_fingerprint: `fp-directory-1798-${i}`,
      enabled: true,
      last_polled_at: null,
      last_poll_status: 'never_polled',
      last_poll_error: '',
      poll_interval_seconds: 3600,
      notes: '',
      subscribed_at: NOW,
      subscribed_by_user_ref: 1,
      publish_status: 'not_published',
    })),
  },
  [`/api/v1/admin/federation/directories/${DIR_ID}/entries`]: {
    items: range(20).map((i) => ({
      id: `entry-1798-${i}`,
      directory_id: DIR_ID,
      instance_url: `https://listed-1798-${i}.example`,
      display_name: `Listed Studio 1798-${i}`,
      instance_public_key: '',
      fingerprint: `fp-listed-1798-${i}`,
      verified_at: NOW,
      verified_via: 'dns',
      cached_at: NOW,
    })),
  },
  '/api/v1/admin/federation/shares': { items: range(30).map(shareRow) },
};

async function stubReads(page: Page): Promise<void> {
  await page.route('**/api/v1/admin/federation/**', (route) => {
    const req = route.request();
    const path = new URL(req.url()).pathname;
    if (req.method() === 'GET' && path in READS) {
      return route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify(READS[path]) });
    }
    return route.fallback();
  });
}

/**
 * The admin content column. Found by its place beside the sidebar rather
 * than by a role: at 390px the sidebar is display:none, which hides it
 * from role queries.
 */
function column(page: Page): Locator {
  return page.locator('aside[aria-label="Admin"] + section');
}

interface Measurement {
  /** The column is taller than its box, so the page scrolls. */
  tall: boolean;
  tables: number;
  failures: string[];
}

/** Measure every table and every clipping top-level element of the page. */
async function measure(col: Locator): Promise<Measurement> {
  return col.evaluate((root) => {
    const failures: string[] = [];
    const name = (el: Element) => {
      const cls = String(el.getAttribute('class') ?? '').trim().split(/\s+/).slice(0, 3).join('.');
      return el.tagName.toLowerCase() + (cls ? `.${cls}` : '');
    };
    const clips = (el: Element) => {
      const cs = getComputedStyle(el);
      return cs.overflowX !== 'visible' || cs.overflowY !== 'visible';
    };
    const tables = [...root.querySelectorAll('table')];
    tables.forEach((table, i) => {
      const heading = (table.querySelector('th')?.textContent ?? '').trim();
      for (let el = table.parentElement; el && el !== root; el = el.parentElement) {
        if (!clips(el)) continue;
        // A wrapper with a max-height is a deliberate inner scroller.
        if (getComputedStyle(el).maxHeight !== 'none') continue;
        if (el.clientHeight + 1 < table.offsetHeight) {
          failures.push(
            `table ${i + 1} of ${tables.length} ("${heading}"): ${name(el)} clientHeight ` +
              `${el.clientHeight}px < table offsetHeight ${table.offsetHeight}px`,
          );
        }
      }
    });
    for (const child of [...root.children]) {
      if (!clips(child)) continue;
      const cs = getComputedStyle(child);
      if (cs.maxHeight !== 'none' || Number.parseFloat(cs.flexGrow) > 0) continue;
      if (child.clientHeight + 1 < child.scrollHeight) {
        failures.push(`top-level ${name(child)}: clientHeight ${child.clientHeight}px < content ${child.scrollHeight}px`);
      }
    }
    return { tall: root.scrollHeight > root.clientHeight + 1, tables: tables.length, failures };
  });
}

interface StubbedPage {
  path: string;
  /** Text from the first and the LAST stubbed row of each list. */
  rows: string[];
  tables: number;
  open?: (scope: Locator) => Promise<void>;
}

const STUBBED: StubbedPage[] = [
  {
    path: '/admin/federation/peers',
    // The pending requests and the suggestions are lists, not tables; the
    // paired peers are the page's one table.
    rows: ['Studio Pending 1798-1', 'Studio Peer 1798-0', 'Studio Peer 1798-29', 'Suggested Studio 1798-7'],
    tables: 1,
  },
  {
    path: '/admin/federation/shares',
    rows: ['17980000…', '1798001d…'],
    tables: 1,
    open: async (scope) => {
      // The filter's peer option is "{name} ({url})" (#1817).
      const select = scope.getByTestId('share-filter-peer');
      await expect(select.getByRole('option', { name: 'Studio Peer 1798-0 (https://studio-connected-0.example)', exact: true })).toHaveCount(1);
      await select.selectOption(PEER_ID);
      await scope.getByRole('button', { name: 'Load shares' }).click();
    },
  },
  {
    path: '/admin/federation/directories',
    rows: ['Directory 1798-0', 'Listed Studio 1798-0', 'Listed Studio 1798-19'],
    tables: 0,
    open: async (scope) => {
      await scope.getByRole('button', { name: 'Browse' }).first().click();
    },
  },
];

// Every admin page with an overflow-x-auto or overflow-hidden wrapper
// (git grep -l over web/src/routes/admin/**/+page.svelte).
const SWEEP = [
  '/admin/ai/mcp-clients',
  '/admin/asset-types',
  '/admin/audit',
  '/admin/federation/peers',
  '/admin/federation/received',
  '/admin/federation/shares',
  '/admin/fields/import-history',
  '/admin/integrations/api',
  '/admin/jobs/failed',
  '/admin/jobs/kinds',
  '/admin/jobs/live',
  '/admin/jobs/queue',
  '/admin/jobs/schedules',
  '/admin/jobs/workers',
  '/admin/storage/usage',
  '/admin/storage/variants',
  '/admin/system/activities',
  '/admin/system/log',
  '/admin/teams',
  '/admin/users',
];

test.describe('admin tables keep their height on a tall page (#1798)', () => {
  for (const vp of VIEWPORTS) {
    for (const sp of STUBBED) {
      test(`${sp.path} at ${vp.name}: every table and wrapper keeps its content height`, async ({ page }) => {
        await page.setViewportSize({ width: vp.width, height: vp.height });
        await stubReads(page);
        await page.goto(sp.path);
        const col = column(page);
        await expect(col).toBeVisible();
        if (sp.open) await sp.open(col);
        for (const text of sp.rows) await expect(col.getByText(text, { exact: false }).first()).toBeAttached();

        const m = await measure(col);
        expect(m.tall, 'the page is taller than the column, so the bug can show').toBe(true);
        expect(m.tables, 'tables measured').toBe(sp.tables);
        expect(m.failures).toEqual([]);

        // And the last row is really on screen once scrolled to.
        const last = col.getByText(sp.rows[sp.rows.length - 1], { exact: false }).first();
        await last.scrollIntoViewIfNeeded();
        await expect(last).toBeInViewport();
      });
    }
  }

  test('every admin page with a table wrapper keeps it at full height when the page is tall', async ({ page }) => {
    test.setTimeout(180_000);
    const report: string[] = [];
    const failures: string[] = [];
    let measured = 0;
    for (const vp of VIEWPORTS) {
      await page.setViewportSize({ width: vp.width, height: vp.height });
      for (const path of SWEEP) {
        await page.goto(path);
        const col = column(page);
        await expect(col.locator('h1, h2').first()).toBeVisible();
        await page.waitForLoadState('networkidle');
        // Make the page taller than any viewport, as more rows would.
        await col.evaluate((root) => {
          const spacer = document.createElement('div');
          spacer.setAttribute('data-aa-1798-spacer', '');
          // A min-height, not a height: an empty flex item's automatic
          // minimum is its content (none), so a plain height would shrink.
          spacer.style.minHeight = '4000px';
          root.appendChild(spacer);
        });
        const m = await measure(col);
        expect(m.tall, `${path} at ${vp.name} is tall`).toBe(true);
        measured += m.tables;
        report.push(`${vp.name} ${path}: ${m.tables} table(s)`);
        failures.push(...m.failures.map((f) => `${vp.name} ${path}: ${f}`));
      }
    }
    test.info().annotations.push({ type: 'measured', description: report.join('\n') });
    expect(measured, 'the sweep measured at least one table').toBeGreaterThan(0);
    expect(failures).toEqual([]);
  });
});
