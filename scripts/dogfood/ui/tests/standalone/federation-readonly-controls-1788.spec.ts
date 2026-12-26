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
//
// #1793 adds sharing policies to the Shares page and a third principal
// to the matrix, in this file so the one seeded account is never granted
// two things by two files at once (the describe is serial):
//
//   3. the same account with federation.policies.admin granted as well,
//      and still not system.admin. ADR 0111 section 16: it manages
//      sharing policies and revokes POLICY-MADE shares (the grantor rule
//      does not apply to those), but it cannot change a peer's tier or
//      grant a manual share. The server is asked first here too.
//
// The policy rows are stubbed for the same reason as the rest: a
// standalone stack has no peer, and the API cannot make one a policy can
// be created for (a manual peer-create takes no capabilities). In the
// #1788 page loop the policy list is stubbed EMPTY, so a policy another
// project left behind on the same instance (the nightly runs this file
// beside the federation project) cannot change what that loop counts.
// Each #1793 case runs at 1080p and at 390px.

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
const POLICIES_CAP = 'federation.policies.admin';
const POLICY_LIB = '1793aaaa-0000-4000-8000-000000000011';
const POLICY_RULE = '1793bbbb-0000-4000-8000-000000000012';
const SHARE_MADE = '1793cccc-0000-4000-8000-000000000013';
const SHARE_MADE_TWO = '1793dddd-0000-4000-8000-000000000014';
const EXCLUDED_ASSET = '1793eeee-0000-4000-8000-000000000015';
const EXCLUDED_TITLE = 'Excluded Study 1793';

const VIEWPORTS = [
  { name: '1080p', width: 1920, height: 1080 },
  { name: '390px', width: 390, height: 844 },
];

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
    // #1793: empty here, so the #1788 loop counts the same buttons whatever
    // policies the instance holds.
    '/api/v1/admin/federation/policies': { items: [] },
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
      // The filter's peer option is "{name} ({url})", with no em dash (#1817).
      const select = scope.getByTestId('share-filter-peer');
      await expect(select.getByRole('option', { name: 'Studio Peer 1788 (https://studio-peer-1788.example)', exact: true })).toHaveCount(1);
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

// --- #1793: sharing policies on the Shares page ---------------------------

const policyRow = (id: string, over: Record<string, unknown> = {}) => ({
  id,
  peer_id: PEER_ID,
  level: 'library',
  team_id: null,
  includes: [],
  excludes: [],
  scope: 'view',
  expires_at: null,
  allow_original: false,
  allow_access_copies: false,
  created_by_user_ref: 1,
  created_at: NOW,
  state: 'active',
  suspended_reason: null,
  peer_held: false,
  peer_held_reason: null,
  exclusion_count: 1,
  ...over,
});

const madeRow = (id: string, policyIds: string[]) => ({ ...shareRow(id, 1), policy_made: true, policy_ids: policyIds });

/** The Shares page with two policies, two policy-made shares and two manual ones. */
function policyReads(grantorRef: number): Record<string, unknown> {
  return {
    '/api/v1/admin/federation/peers': {
      items: [{ ...peerRow(PEER_ID, 'Studio Peer 1788', 'connected'), trust_tier: 'auto-sync' }],
    },
    '/api/v1/admin/federation/shares': {
      items: [
        shareRow(SHARE_OWN, grantorRef),
        shareRow(SHARE_OTHER, OTHER_GRANTOR),
        madeRow(SHARE_MADE, [POLICY_LIB]),
        madeRow(SHARE_MADE_TWO, [POLICY_LIB, POLICY_RULE]),
      ],
    },
    '/api/v1/admin/federation/policies': {
      items: [
        policyRow(POLICY_LIB),
        // A rule whose peer is held: its card says why, in words.
        policyRow(POLICY_RULE, {
          level: 'rule',
          includes: [{ kind: 'workflow_state', state_ids: ['1793ffff-0000-4000-8000-000000000016'] }],
          state: 'suspended',
          suspended_reason: 'peer_not_auto_sync',
          exclusion_count: 0,
        }),
      ],
    },
    [`/api/v1/admin/federation/policies/${POLICY_LIB}/exclusions`]: {
      items: [
        {
          policy_id: POLICY_LIB,
          object_kind: 'asset',
          object_id: EXCLUDED_ASSET,
          created_by_user_ref: 1,
          created_at: NOW,
          from_share_id: SHARE_MADE,
        },
      ],
    },
    [`/api/v1/admin/federation/policies/${POLICY_LIB}/shares`]: { items: [] },
    [`/api/v1/assets/${EXCLUDED_ASSET}`]: { id: EXCLUDED_ASSET, title: EXCLUDED_TITLE },
  };
}

async function stubPolicyReads(page: Page, grantorRef: number): Promise<void> {
  const table = policyReads(grantorRef);
  await page.route(/\/api\/v1\/(admin\/federation\/|assets\/)/, (route) => {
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

/** Open the Shares page with the policy rows, the shares listed by peer and
 *  the library policy's exclusions open. */
async function openPolicyShares(page: Page): Promise<Locator> {
  await page.goto('/admin/federation/shares');
  const scope = column(page);
  await expect(scope).toBeVisible();
  await expect(scope.getByTestId('policy-card')).toHaveCount(2);
  const select = scope.getByTestId('share-filter-peer');
  await expect(select.getByRole('option', { name: 'Studio Peer 1788 (https://studio-peer-1788.example)', exact: true })).toHaveCount(1);
  await select.selectOption(PEER_ID);
  await scope.getByRole('button', { name: 'Load shares' }).click();
  for (const id of [SHARE_OWN, SHARE_OTHER, SHARE_MADE, SHARE_MADE_TWO]) {
    await expect(scope.getByText(`${id.slice(0, 8)}…`)).toBeVisible();
  }
  const lib = scope.locator(`[data-testid="policy-card"][data-policy-id="${POLICY_LIB}"]`);
  await lib.getByTestId('policy-details').click();
  await expect(lib.getByTestId('policy-exclusion-title')).toHaveText(EXCLUDED_TITLE);
  // The held rule says why it shares nothing, in words.
  await expect(scope.locator(`[data-policy-id="${POLICY_RULE}"]`).getByTestId('policy-suspended-reason')).toContainText(
    'the peer is not set to auto-sync',
  );
  return scope;
}

/** Which listed shares carry a Revoke button. */
async function revocable(scope: Locator): Promise<Record<string, boolean>> {
  const out: Record<string, boolean> = {};
  for (const id of [SHARE_OWN, SHARE_OTHER, SHARE_MADE, SHARE_MADE_TWO]) {
    out[id.slice(0, 8)] = (await scope.locator('tr', { hasText: `${id.slice(0, 8)}…` }).getByRole('button', { name: 'Revoke' }).count()) > 0;
  }
  return out;
}

async function viaPolicyLinks(scope: Locator): Promise<string[][]> {
  const out: string[][] = [];
  for (const id of [SHARE_MADE, SHARE_MADE_TWO]) {
    const row = scope.locator('tr', { hasText: `${id.slice(0, 8)}…` });
    await expect(row.getByTestId('share-via-policy')).toContainText('Via policy');
    out.push(await row.getByTestId('share-policy-link').evaluateAll((els) => els.map((a) => a.getAttribute('href') ?? '')));
  }
  return out;
}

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
      await request.delete(`/api/v1/admin/users/${readerRef}/grants/${POLICIES_CAP}`).catch(() => undefined);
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

  // --- #1793 ---------------------------------------------------------------

  for (const vp of VIEWPORTS) {
    test(`#1793 shares at ${vp.name}: a federation.read viewer sees the policies, their exclusions and "via policy", and no policy write`, async ({ browser }) => {
      const { ctx, page } = await signInAsReader(browser);
      try {
        await page.setViewportSize({ width: vp.width, height: vp.height });
        await stubPolicyReads(page, readerRef);
        const writes = recordWrites(page);
        const scope = await openPolicyShares(page);
        expect(await viaPolicyLinks(scope)).toEqual([
          [`#policy-${POLICY_LIB}`],
          [`#policy-${POLICY_LIB}`, `#policy-${POLICY_RULE}`],
        ]);
        await expect(scope.getByTestId('policy-new')).toHaveCount(0);
        await expect(scope.getByTestId('policy-edit')).toHaveCount(0);
        await expect(scope.getByTestId('policy-revoke')).toHaveCount(0);
        await expect(scope.getByTestId('policy-exclusion-remove')).toHaveCount(0);
        await expect(scope.locator('form')).toHaveCount(0);
        // Revoke only on the manual share the reader granted itself.
        expect(await revocable(scope)).toEqual({ '1788cccc': true, '1788dddd': false, '1793cccc': false, '1793dddd': false });
        expect(writes, 'opening the page sent no write').toEqual([]);
      } finally {
        await ctx.close();
      }
    });
  }

  test('#1793 the policy manager holds federation.policies.admin and not system.admin, as the server sees it', async ({ browser, request }) => {
    const grant = await request.post(`/api/v1/admin/users/${readerRef}/grants`, { data: { capability: POLICIES_CAP } });
    expect(grant.status(), await grant.text()).toBeLessThan(400);
    const { ctx, page } = await signInAsReader(browser);
    try {
      const body = JSON.stringify(await (await page.request.get('/api/v1/auth/me/capabilities')).json());
      expect(body).toContain(POLICIES_CAP);
      expect(body).not.toContain('system.admin');
      // A policy read is allowed, and a policy write passes the capability
      // check: the preview of a draft for a peer that does not exist is
      // 404, not 403.
      expect((await page.request.get('/api/v1/admin/federation/policies')).status()).toBe(200);
      const preview = await page.request.post('/api/v1/admin/federation/policies/preview', {
        data: { peer_id: PEER_ID, level: 'library' },
      });
      expect(preview.status(), await preview.text()).toBe(404);
      // A tier change is still system.admin.
      const tier = await page.request.patch(`/api/v1/admin/federation/peers/${PEER_ID}`, { data: { trust_tier: 'auto-sync' } });
      expect(tier.status()).toBe(403);
      expect(await tier.text()).toContain('system.admin');
    } finally {
      await ctx.close();
    }
  });

  for (const vp of VIEWPORTS) {
    test(`#1793 shares at ${vp.name}: the policy manager is offered policy writes and policy-made revokes, and no grant form`, async ({ browser }) => {
      const { ctx, page } = await signInAsReader(browser);
      try {
        await page.setViewportSize({ width: vp.width, height: vp.height });
        await stubPolicyReads(page, OTHER_GRANTOR);
        const writes = recordWrites(page);
        const scope = await openPolicyShares(page);
        await expect(scope.getByTestId('policy-new')).toHaveCount(1);
        await expect(scope.getByTestId('policy-edit')).toHaveCount(2);
        await expect(scope.getByTestId('policy-revoke')).toHaveCount(2);
        await expect(scope.getByTestId('policy-exclusion-remove')).toHaveCount(1);
        await expect(scope.getByTestId('share-grant-form')).toHaveCount(0);
        await expect(scope.getByRole('button', { name: 'Grant share' })).toHaveCount(0);
        // Revoke on the policy-made shares only: it granted neither manual one.
        expect(await revocable(scope)).toEqual({ '1788cccc': false, '1788dddd': false, '1793cccc': true, '1793dddd': true });
        // The create form opens; its Save waits for a preview.
        await scope.getByTestId('policy-new').click();
        await expect(scope.getByTestId('policy-save')).toBeDisabled();
        await expect(scope.getByTestId('policy-save-block')).toHaveText('Preview the draft before saving.');
        expect(writes, 'opening the page and the form sent no write').toEqual([]);
      } finally {
        await ctx.close();
      }
    });

    test(`#1793 peers at ${vp.name}: the policy manager is offered no tier control`, async ({ browser }) => {
      const { ctx, page } = await signInAsReader(browser);
      try {
        await page.setViewportSize({ width: vp.width, height: vp.height });
        await stubReads(page, OTHER_GRANTOR);
        await page.goto('/admin/federation/peers');
        const scope = column(page);
        const row = scope.locator('tr', { hasText: 'Studio Peer 1788' });
        await expect(row.getByTestId('peer-tier')).toBeVisible();
        await expect(row.getByTestId('peer-tier-select')).toHaveCount(0);
        await expect(scope.locator('select')).toHaveCount(0);
        expect(await buttonNames(scope)).toEqual([]);
      } finally {
        await ctx.close();
      }
    });
  }

  test('#1793 the policy manager grant is removed again', async ({ request }) => {
    const del = await request.delete(`/api/v1/admin/users/${readerRef}/grants/${POLICIES_CAP}`);
    expect([200, 204]).toContain(del.status());
  });
});

