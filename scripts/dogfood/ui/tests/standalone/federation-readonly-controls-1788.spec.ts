// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// federation-readonly-controls-1788.spec.ts
//
// #1788 — the federation admin pages follow the viewer's capabilities.
//
// ADR 0061: "A visible tile whose endpoint refuses the caller is a bug."
// The same holds one level down, for a control. Every federation admin
// read is federation.read; every write there is system.admin (peer,
// directory and share handlers in app/internal/federation/*/admin.go,
// the outbox re-queue in internal/http/api.go), with one exception: a
// share's own grantor may revoke it. So an account holding federation.read
// and not system.admin must be able to open every page and be offered no
// write control on any of them.
//
// Two principals, the same stubbed rows:
//
//   1. a SEEDED account (#1270) that the spec grants federation.read
//      through /admin/users/{ref}/grants, a per-user grant removed again
//      in afterAll (never an edit to a shipped role, which would change
//      the instance for every other spec in the run). The server is asked
//      first, so the account's shape is a fact and not an assumption: a
//      federation read answers 200 and a federation write answers 403;
//   2. the bootstrap admin, on the same pages and rows, who IS offered
//      every write control. Without that half, "no write control" could
//      pass on a page that rendered no rows at all.
//
// WHY THE ROWS ARE STUBBED. A standalone stack has no peers, shares or
// outbox rows, and a write control that hangs off a row (Block, Revoke,
// Re-queue) cannot be absent from a table that is empty. Only the list
// reads are stubbed; the session, its capabilities and the admin shell's
// gate are the real ones. The directories stub names a suggested
// directory, which the server sends to system.admin only, so the page
// itself is shown declining to offer it.

import { test, expect, type Page } from '../../helpers/test';
import type { Browser, Locator } from '@playwright/test';
import { LOGGED_OUT } from '../../helpers/auth';
import { requireSeededPrincipal, seededPrincipal } from '../../helpers/seeded-principal';
import { tid } from '../../helpers/testids';

const READER = seededPrincipal('ines.moreau');
const CAP = 'federation.read';
const OTHER_GRANTOR = 999_999;

let readerRef = 0;

const NOW = '2026-12-24T10:00:00Z';
const PEER_ID = '1788aaaa-0000-4000-8000-000000000001';
const DIR_ID = '1788bbbb-0000-4000-8000-000000000002';
const SHARE_OWN = '1788cccc-0000-4000-8000-000000000003';
const SHARE_OTHER = '1788dddd-0000-4000-8000-000000000004';

const peerRow = (id: string, name: string, status: string) => ({
  id,
  instance_url: `https://${name.toLowerCase().replace(/\s+/g, '-')}.example`,
  display_name: name,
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

const shareRow = (id: string, grantor: number) => ({
  id,
  grantor_user_ref: grantor,
  object_kind: 'post',
  object_id: id,
  peer_id: PEER_ID,
  target_user_url: null,
  scope: 'view',
  notes: '',
  granted_activity_id: '1788eeee-0000-4000-8000-000000000005',
  granted_at: NOW,
  created_at: NOW,
  updated_at: NOW,
  allow_original: false,
  allow_access_copies: false,
});

/** The list reads every page makes, answered with one row each. */
function reads(grantorRef: number): Record<string, unknown> {
  return {
    '/api/v1/admin/federation/peers': { items: [peerRow(PEER_ID, 'Studio Peer 1788', 'connected')] },
    '/api/v1/admin/federation/peers/pending-inbound': {
      items: [peerRow('1788ffff-0000-4000-8000-000000000006', 'Pending Studio 1788', 'pending_inbound')],
    },
    '/api/v1/admin/federation/suggestions': {
      items: [
        {
          id: 'suggestion-1788',
          source_peer_id: PEER_ID,
          source_display_name: 'Studio Peer 1788',
          source_url: 'https://studio-peer-1788.example',
          suggested_url: 'https://suggested-1788.example',
          suggested_display_name: 'Suggested Studio 1788',
          suggested_public_key: '',
          suggested_fingerprint: 'fp-suggested-1788',
          cached_at: NOW,
        },
      ],
    },
    '/api/v1/admin/federation/directories': {
      items: [
        {
          id: DIR_ID,
          directory_url: 'https://directory-1788.example',
          operator_name: 'Directory 1788',
          operator_public_key: '',
          operator_fingerprint: 'fp-directory-1788',
          enabled: true,
          last_polled_at: null,
          last_poll_status: 'never_polled',
          last_poll_error: '',
          poll_interval_seconds: 3600,
          notes: '',
          subscribed_at: NOW,
          subscribed_by_user_ref: 1,
          publish_status: 'listed',
        },
      ],
      suggested_directory_url: 'https://suggested-directory-1788.example',
    },
    [`/api/v1/admin/federation/directories/${DIR_ID}/entries`]: {
      items: [
        {
          id: 'entry-1788',
          directory_id: DIR_ID,
          instance_url: 'https://listed-1788.example',
          display_name: 'Listed Studio 1788',
          instance_public_key: '',
          fingerprint: 'fp-listed-1788',
          verified_at: NOW,
          verified_via: 'dns',
          cached_at: NOW,
        },
      ],
    },
    '/api/v1/admin/federation/shares': { items: [shareRow(SHARE_OWN, grantorRef), shareRow(SHARE_OTHER, OTHER_GRANTOR)] },
    '/api/v1/admin/federation/outbox': {
      items: [
        {
          id: '1788abab-0000-4000-8000-000000000007',
          activity_id: '1788acac-0000-4000-8000-000000000008',
          peer_id: PEER_ID,
          status: 'failed',
          attempts: 3,
          next_attempt_at: NOW,
          last_error: 'connection refused 1788',
          created_at: NOW,
          updated_at: NOW,
        },
      ],
    },
    '/api/v1/admin/federation/inbox': {
      items: [
        {
          id: '1788adad-0000-4000-8000-000000000009',
          activity_uri: 'https://studio-peer-1788.example/activities/1',
          peer_id: PEER_ID,
          actor_uri: 'https://studio-peer-1788.example/users/a',
          activity_type: 'Like',
          status: 'failed',
          dispatch_attempts: 1,
          last_error: 'dispatch failed 1788',
          received_at: NOW,
        },
      ],
    },
    '/api/v1/admin/federation/key-health': {
      users_total: 3,
      users_missing_keypair: 1,
      remote_actors_missing_enc_key: 0,
      peers_missing_capabilities: 0,
      retained_keys_near_expiry: 0,
      users_missing_keypair_sample: [{ ref: 1788, username: 'keyless-1788', created: NOW }],
      recent_rotations: [],
    },
  };
}

/** Answer the list reads; every other request goes to the real server. */
async function stubReads(page: Page, grantorRef: number): Promise<void> {
  const table = reads(grantorRef);
  await page.route('**/api/v1/admin/federation/**', (route) => {
    const req = route.request();
    const path = new URL(req.url()).pathname;
    if (req.method() === 'GET' && path in table) {
      return route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify(table[path]) });
    }
    return route.fallback();
  });
}

/** Record every non-GET federation request the page makes. */
function recordWrites(page: Page): string[] {
  const writes: string[] = [];
  page.on('request', (req) => {
    if (req.method() !== 'GET' && /\/api\/v1\/admin\/federation\//.test(req.url())) {
      writes.push(`${req.method()} ${new URL(req.url()).pathname}`);
    }
  });
  return writes;
}

/** The page's own content: the column beside the admin sidebar. */
function content(page: Page): Locator {
  return page.getByRole('complementary', { name: 'Admin' }).locator('xpath=following-sibling::section[1]');
}

async function buttonNames(scope: Locator): Promise<string[]> {
  const names = await scope.getByRole('button').evaluateAll((els) =>
    els.map((el) => (el.textContent ?? '').replace(/\s+/g, ' ').trim()),
  );
  return [...new Set(names)].sort();
}

interface FederationPage {
  path: string;
  /** Text that proves the stubbed rows rendered. */
  rows: string[];
  /** Bring the page to the state that shows its rows (a filter, a browse). */
  open?: (page: Page, scope: Locator) => Promise<void>;
  /** The only buttons a read-only viewer is offered: each one a read. */
  readerButtons: string[];
  /** The write controls system.admin is offered on the same rows. */
  adminWrites: string[];
}

const PAGES: FederationPage[] = [
  {
    path: '/admin/federation/peers',
    rows: ['Studio Peer 1788', 'Pending Studio 1788', 'Suggested Studio 1788'],
    readerButtons: [],
    adminWrites: [
      'Pair by URL',
      'Manual entry',
      'Accept',
      'Reject',
      'Refresh suggestions',
      'Pair',
      'Negotiate again',
      'Incoming',
      'Block',
      'Defederate',
      'enabled',
      'private',
    ],
  },
  {
    path: '/admin/federation/directories',
    rows: ['Directory 1788', 'Listed Studio 1788'],
    open: async (_page, scope) => {
      await scope.getByRole('button', { name: 'Browse' }).click();
    },
    readerButtons: ['Browse'],
    adminWrites: ['Subscribe to directory', 'Subscribe', 'Poll now', 'Listed', 'Unsubscribe', 'Pair'],
  },
  {
    path: '/admin/federation/shares',
    rows: ['1788cccc…', '1788dddd…'],
    open: async (_page, scope) => {
      const option = scope.getByRole('option', { name: /^Studio Peer 1788 — / });
      await expect(option).toHaveCount(1);
      const select = option.locator('xpath=ancestor::select[1]');
      await select.selectOption(PEER_ID);
      await scope.getByRole('button', { name: 'Load shares' }).click();
    },
    // Revoke stays on the row the reader granted (the grantor exception).
    readerButtons: ['Load shares', 'Revoke'],
    adminWrites: ['Look up', 'Check delivery readiness', 'Grant share', 'Revoke'],
  },
  {
    path: '/admin/federation/outbox',
    rows: ['connection refused 1788'],
    readerButtons: ['Apply', 'Clear'],
    adminWrites: ['Re-queue'],
  },
  {
    path: '/admin/federation/inbox',
    rows: ['dispatch failed 1788'],
    readerButtons: ['Apply', 'Clear'],
    adminWrites: [],
  },
  {
    path: '/admin/federation/key-health',
    rows: ['keyless-1788'],
    readerButtons: [],
    adminWrites: ['Mint keypair'],
  },
];

async function signInAsReader(browser: Browser) {
  const ctx = await browser.newContext({ storageState: LOGGED_OUT });
  const page = await ctx.newPage();
  await page.goto('/login');
  await page.locator(tid('login-username')).fill(READER.username);
  await page.locator(tid('login-password')).fill(READER.password);
  await page.locator(tid('login-submit')).click();
  await expect(page).toHaveURL(/\/(?:\?|$)/);
  return { ctx, page };
}

async function openWithRows(page: Page, fp: FederationPage): Promise<Locator> {
  await page.goto(fp.path);
  const scope = content(page);
  await expect(scope).toBeVisible();
  if (fp.open) await fp.open(page, scope);
  for (const text of fp.rows) await expect(scope.getByText(text, { exact: false }).first()).toBeVisible();
  return scope;
}

test.describe('federation admin pages follow the viewer capabilities (#1788)', () => {
  // One grant, set up once and removed once, for every test in the file.
  test.describe.configure({ mode: 'serial' });

  test.beforeAll(async ({ browser, request }) => {
    readerRef = await requireSeededPrincipal(browser, READER.username);
    const grant = await request.post(`/api/v1/admin/users/${readerRef}/grants`, { data: { capability: CAP } });
    expect(grant.status(), await grant.text()).toBeLessThan(400);
  });

  test.afterAll(async ({ request }) => {
    if (readerRef) {
      await request.delete(`/api/v1/admin/users/${readerRef}/grants/${CAP}`).catch(() => undefined);
    }
  });

  test('the reader holds federation.read and not system.admin, as the server sees it', async ({ browser }) => {
    const { ctx, page } = await signInAsReader(browser);
    try {
      const caps = await page.request.get('/api/v1/auth/me/capabilities');
      expect(caps.status()).toBe(200);
      const body = JSON.stringify(await caps.json());
      expect(body).toContain(CAP);
      expect(body).not.toContain('system.admin');
      // A federation read is allowed...
      expect((await page.request.get('/api/v1/admin/federation/peers')).status()).toBe(200);
      // ...and a federation write is refused (the capability check runs
      // before the peer is looked up, so an unknown id still answers 403).
      const write = await page.request.patch(`/api/v1/admin/federation/peers/${PEER_ID}`, { data: { notes: 'x' } });
      expect(write.status()).toBe(403);
      expect(await write.text()).toContain('system.admin');
    } finally {
      await ctx.close();
    }
  });

  for (const fp of PAGES) {
    test(`${fp.path}: a federation.read viewer sees the rows and no write control`, async ({ browser }) => {
      const { ctx, page } = await signInAsReader(browser);
      try {
        await stubReads(page, readerRef);
        const writes = recordWrites(page);
        const scope = await openWithRows(page, fp);
        expect(await buttonNames(scope), `buttons offered on ${fp.path}`).toEqual([...fp.readerButtons].sort());
        // No write form is open or openable: the forms on these pages are
        // the grant, pair, manual-entry and subscribe forms.
        await expect(scope.locator('form')).toHaveCount(0);
        if (fp.path.endsWith('/shares')) {
          // Revoke is on the reader's own share, and on no other.
          const own = scope.locator('tr', { hasText: '1788cccc…' });
          const other = scope.locator('tr', { hasText: '1788dddd…' });
          await expect(own.getByRole('button', { name: 'Revoke' })).toHaveCount(1);
          await expect(other.getByRole('button', { name: 'Revoke' })).toHaveCount(0);
        }
        expect(writes, 'opening the page sent no write').toEqual([]);
      } finally {
        await ctx.close();
      }
    });

    test(`${fp.path}: system.admin is offered every write control on the same rows`, async ({ page }) => {
      await stubReads(page, OTHER_GRANTOR);
      const scope = await openWithRows(page, fp);
      const names = await buttonNames(scope);
      for (const control of fp.adminWrites) {
        expect(names, `${control} on ${fp.path}`).toContain(control);
      }
      for (const read of fp.readerButtons) expect(names).toContain(read);
    });
  }
});
