// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// federation-admin-wording-1817.spec.ts
//
// #1817: the federation admin wording sharing policies made wrong, and
// the Shares page at 390px.
//
// What must hold, at 1080p and at 390px, signed in as the bootstrap admin:
//   - the Peers page intro and banner say that pairing alone shares
//     nothing and that content flows through a share or a sharing policy
//     (ADR 0111: an auto-sync peer with a policy receives content with no
//     per-object share), not only "until an administrator shares an
//     object";
//   - the Shares page does not scroll sideways at 390px with a peer whose
//     name is long: the peer selects (the share filter's and the manual
//     grant's, as #1817 measured, and the policy filter's) size to their
//     longest option, name plus URL, and must be held to the column;
//   - every peer option reads "{name} ({url})", with no em dash;
//   - a policy card names its creator by username, not "user 1";
//   - a state criterion is named by the state's label alone. A state of
//     any asset domain matches an asset of any type (#1813), so the asset
//     type a domain is named after ("Archived (Image)") is not shown.
//
// WHY THE ROWS ARE STUBBED. A standalone stack has no peer, and its API
// cannot make one a policy can be made for (a connected, auto-sync peer
// with share-lifecycle-1 comes only from a handshake). Only the peer and
// policy list reads are stubbed. The session, the admin shell, the
// workflow states, the asset types and the creator's user record are the
// real ones, so the state and the username are what the server says.

import { test, expect, type Page } from '../../helpers/test';
import type { Locator } from '@playwright/test';

const NOW = '2026-12-24T10:00:00Z';
const PEER_ID = '1817aaaa-0000-4000-8000-000000000001';
const POLICY_ID = '1817bbbb-0000-4000-8000-000000000002';
const LONG_NAME = 'Northern Lights Animation Collective Archive Department 1817';
const LONG_URL = 'https://northern-lights-animation-collective-archive-1817.example';

const VIEWPORTS = [
  { name: '1080p', width: 1920, height: 1080 },
  { name: '390px', width: 390, height: 844 },
];

const peer = {
  id: PEER_ID,
  instance_url: LONG_URL,
  display_name: LONG_NAME,
  instance_public_key: '',
  trust_tier: 'auto-sync',
  encryption_policy: 'plaintext',
  enabled: true,
  blocked: false,
  inbound_muted: false,
  inbound_filters: [],
  status: 'connected',
  capabilities: ['share-lifecycle-1', 'original-transfer-1'],
  handshake_at: NOW,
  handshake_by_user_ref: 1,
  notes: '',
  share_in_visible_list: false,
  created_at: NOW,
  updated_at: NOW,
};

interface Me {
  ref: number;
  username: string;
}

interface State {
  id: string;
  code: string;
  label: string;
  is_terminal: boolean;
}

/** The signed-in admin, and a real non-terminal state of asset:1. */
async function realVocab(page: Page): Promise<{ me: Me; state: State }> {
  const meR = await page.request.get('/api/v1/auth/me');
  expect(meR.ok(), `auth/me -> ${meR.status()}`).toBe(true);
  const meBody = (await meR.json()) as Me & { user?: Me };
  const me = meBody.user ?? meBody;
  expect(me.username, 'the admin has a username').toBeTruthy();
  const sr = await page.request.get('/api/v1/workflow/states?domain=asset:1');
  expect(sr.ok(), `workflow/states -> ${sr.status()}`).toBe(true);
  const states = (await sr.json()) as State[];
  const state = states.find((s) => !s.is_terminal && s.label);
  expect(state, 'asset:1 has a non-terminal state with a label').toBeTruthy();
  return { me, state: state! };
}

async function stub(page: Page, me: Me, state: State): Promise<void> {
  const policy = {
    id: POLICY_ID,
    peer_id: PEER_ID,
    level: 'rule',
    team_id: null,
    includes: [{ kind: 'workflow_state', state_ids: [state.id] }],
    excludes: [],
    scope: 'view',
    expires_at: null,
    allow_original: false,
    allow_access_copies: false,
    created_by_user_ref: me.ref,
    created_at: NOW,
    state: 'active',
    suspended_reason: null,
    peer_held: false,
    peer_held_reason: null,
    exclusion_count: 0,
  };
  const table: Record<string, unknown> = {
    '/api/v1/admin/federation/peers': { items: [peer] },
    '/api/v1/admin/federation/policies': { items: [policy] },
  };
  await page.route(/\/api\/v1\/admin\/federation\//, (route) => {
    const req = route.request();
    const path = new URL(req.url()).pathname;
    if (req.method() === 'GET' && path in table) {
      return route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify(table[path]) });
    }
    return route.fallback();
  });
}

/** The admin content column, found by its place beside the sidebar (at
 *  390px the sidebar is display:none, which hides it from role queries). */
function column(page: Page): Locator {
  return page.locator('aside[aria-label="Admin"] + section');
}

/** How far the page and the admin column scroll sideways, in pixels. */
async function sideways(page: Page): Promise<{ page: number; column: number }> {
  return page.evaluate(() => {
    const col = document.querySelector('aside[aria-label="Admin"] + section') as HTMLElement | null;
    const doc = document.scrollingElement as HTMLElement;
    // A vertical scrollbar makes clientWidth the larger of the two; only
    // an overflow (a positive difference) scrolls sideways.
    return {
      page: Math.max(0, doc.scrollWidth - doc.clientWidth),
      column: col ? Math.max(0, col.scrollWidth - col.clientWidth) : -1,
    };
  });
}

test.describe('federation admin wording after sharing policies (#1817)', () => {
  for (const vp of VIEWPORTS) {
    // Each wording assertion is soft, so a run on the old copy lists every
    // one that fails rather than stopping at the first.
    test(`peers at ${vp.name}: the intro and the banner say content flows through a share or a sharing policy`, async ({ page }) => {
      await page.setViewportSize({ width: vp.width, height: vp.height });
      const { me, state } = await realVocab(page);
      await stub(page, me, state);
      await page.goto('/admin/federation/peers');
      const header = column(page).locator('header').first();
      await expect(header).toBeVisible();
      await expect.soft(header).toContainText('Pairing alone shares no content');
      await expect.soft(header).toContainText('a sharing policy for a peer set to auto-sync');
      await expect.soft(header).toContainText('Pairing shares nothing.');
      await expect.soft(header).toContainText('or sets the peer to auto-sync and creates a sharing policy for it there');
      await expect.soft(header).not.toContainText('Channel only.');
    });

    test(`shares at ${vp.name}: no sideways scroll, peer options without an em dash, the creator's username and a type-neutral state`, async ({ page }) => {
      await page.setViewportSize({ width: vp.width, height: vp.height });
      const { me, state } = await realVocab(page);
      await stub(page, me, state);
      await page.goto('/admin/federation/shares');
      const scope = column(page);
      const card = scope.locator(`[data-testid="policy-card"][data-policy-id="${POLICY_ID}"]`);
      await expect(card).toBeVisible();

      // The three peer selects (the Shares filter's, the manual grant's and
      // the policy filter's) list the long-named peer as "{name} ({url})",
      // and no option holds an em dash.
      const want = `${LONG_NAME} (${LONG_URL})`;
      const peerSelects = scope.locator('select').filter({ has: page.getByRole('option', { name: LONG_NAME, exact: false }) });
      await expect(peerSelects).toHaveCount(3);
      for (let i = 0; i < 3; i++) {
        await expect.soft(peerSelects.nth(i).getByRole('option', { name: want, exact: true })).toHaveCount(1);
      }
      const options = await scope.locator('select option').allTextContents();
      expect.soft(options.filter((o) => o.includes('\u2014')), 'no peer option holds an em dash').toEqual([]);

      // Nothing scrolls sideways, and each select ends inside the viewport.
      expect.soft(await sideways(page)).toEqual({ page: 0, column: 0 });
      for (let i = 0; i < 3; i++) {
        const box = await peerSelects.nth(i).boundingBox();
        expect(box, 'the select is laid out').toBeTruthy();
        expect.soft(box!.x + box!.width, 'the select ends inside the viewport').toBeLessThanOrEqual(vp.width);
      }

      // The creator is named by username.
      const created = card.locator('dd', { hasText: 'by ' }).first();
      await expect.soft(created).toContainText(`by ${me.username}`);
      await expect.soft(created).not.toContainText(/by user \d/);

      // The state criterion is the state's label, with no asset type.
      const include = card.locator('ul li', { hasText: 'workflow state is any of' });
      await expect.soft(include).toHaveText(`Include: workflow state is any of ${state.label}`);
    });
  }
});
