// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// The received preservation and custom-value gate (#1776): the received
// asset page, the operator's claims review, the peer field mappings and the
// field detail's sharing opt-in, through the application's real
// authenticated API. Nothing is intercepted or mocked.
//
// Run ONLY by scripts/dogfood/run-received-preservation-fields.sh with
// playwright.received-preservation-fields.config.ts, against its disposable
// stack and the synthetic fixture ui/fixtures/received-preservation-fields.sql
// (one received asset from a reserved .invalid peer with a named view grant
// to rpf_reader, and both preservation sources). The runner passes the
// record id, the peer id, rpf_reader's ref and the phase in
// RECEIVED_FIELDS_* variables.
//
// Phase 1 (the bootstrap admin, an operator): imports a field schema of
// four fields through the schema exchange page (preview, one decision per
// code, apply), approves a mapping for the fixture peer from three of the
// receipt's items (each expecting no earlier decision), and leaves the
// fourth unapproved; the mappings page lists the three as active; the
// field detail page turns sharing on, then off, each the server's answer.
// Between phases the runner keeps a custom-value snapshot for the record,
// with the schema digests the receipt recorded: a text value with markup,
// a boolean false, a vocabulary code, and a number 0 for the unapproved
// code.
// Phase 2: rpf_reader sees exactly the three mapped values (markup as text,
// "No" for false, the option's local label) and no fourth, no claims and no
// review link, and the preservation history in its two groups (the origin's
// failure claim apart, the file still verified here). The operator's review
// says the three are shown and the fourth is not approved, then the
// operator revokes the boolean's approval on the mappings page; the reader
// no longer sees it and the review says not approved with the revoked
// decision. Between phases the runner deprecates the vocabulary field.
// Phase 3: the reader no longer sees the vocabulary value, and the review
// says it is the local field's finding (local_retired) while its approval
// stays active.
import { test, expect, request as pwRequest, type Browser, type BrowserContext, type Page } from '@playwright/test';
import { loginAsAdminViaAPI } from '../../helpers/auth';

const BASE = process.env.STUDIO_A_HOST ?? 'http://app.aa:8080';
const PHASE = process.env.RECEIVED_FIELDS_PHASE ?? '';
const REC = process.env.RECEIVED_FIELDS_REC ?? '';
const PEER = process.env.RECEIVED_FIELDS_PEER ?? '';
const READER_REF = process.env.RECEIVED_FIELDS_REF_READER ?? '';

function field(code: string, type: string, extra: Record<string, unknown> = {}) {
  return {
    code,
    label: `Gate ${code}`,
    description: '',
    type,
    subject_kind: 'asset',
    required: false,
    searchable: true,
    display_group: '',
    display_order: 0,
    options: null,
    regexp_filter: null,
    display_condition: null,
    show_on_card: false,
    show_in_advanced_search: true,
    show_on_upload: true,
    edit_tab: null,
    open_vocabulary: false,
    ...extra,
  };
}

const DOCUMENT = JSON.stringify({
  format: 'aa-field-schema/1',
  fields: [
    field('rpf_caption', 'text'),
    field('rpf_colour', 'select', {
      options: [
        { value: 'red', label: 'Red', children: [] },
        { value: 'blue', label: 'Deep blue', children: [] },
      ],
    }),
    field('rpf_count', 'number'),
    field('rpf_flag', 'boolean'),
  ],
});
const MAPPED = ['rpf_caption', 'rpf_colour', 'rpf_flag'];

// A full-page screenshot into this test's output directory, which the
// runner keeps only when asked to (RECEIVED_FIELDS_ARTIFACTS).
async function shot(page: Page, name: string): Promise<void> {
  await page.screenshot({ path: test.info().outputPath(`${name}.png`), fullPage: true });
}

function summary(what: string, o: Record<string, unknown>): void {
  console.log('RECEIVED_FIELDS ' + JSON.stringify({ what, ...o }));
}

async function operator(browser: Browser): Promise<BrowserContext> {
  const ctx = await browser.newContext({ baseURL: BASE, locale: 'en-US' });
  await loginAsAdminViaAPI(ctx.request);
  return ctx;
}

async function reader(browser: Browser): Promise<BrowserContext> {
  const admin = await pwRequest.newContext({ baseURL: BASE });
  await loginAsAdminViaAPI(admin);
  const rs = await admin.post(`/api/v1/admin/users/${READER_REF}/password-reset`, {
    data: { reason: 'received fields gate (disposable stack)' },
  });
  expect(rs.ok(), `one-shot password for rpf_reader: HTTP ${rs.status()}`).toBeTruthy();
  const pass = (await rs.json()).temporary_password as string;
  await admin.dispose();
  const ctx = await browser.newContext({ baseURL: BASE, locale: 'en-US' });
  const li = await ctx.request.post('/api/v1/auth/login', { data: { username: 'rpf_reader', password: pass } });
  expect(li.ok(), `rpf_reader login: HTTP ${li.status()}`).toBeTruthy();
  return ctx;
}

async function openRecord(ctx: BrowserContext): Promise<{ page: Page; body: any }> {
  const page = await ctx.newPage();
  const respP = page.waitForResponse(
    (r) => r.request().method() === 'GET' && new URL(r.url()).pathname === `/api/v1/federation/received-assets/${REC}`,
  );
  await page.goto(`/account/received/${REC}`);
  const resp = await respP;
  expect(resp.status()).toBe(200);
  const body = await resp.json();
  await expect(page.getByTestId('received-title')).toBeVisible();
  return { page, body };
}

async function shownCodes(page: Page): Promise<string[]> {
  return page.getByTestId('received-field').evaluateAll((els) => els.map((e) => (e as HTMLElement).dataset.code ?? ''));
}

async function openReview(ctx: BrowserContext): Promise<Page> {
  const page = await ctx.newPage();
  const respP = page.waitForResponse(
    (r) => r.request().method() === 'GET' && new URL(r.url()).pathname === `/api/v1/federation/received-assets/${REC}/field-claims`,
  );
  await page.goto(`/admin/federation/received/${REC}/field-claims`);
  expect((await respP).status()).toBe(200);
  await expect(page.getByTestId('field-claim').first()).toBeVisible();
  // The mapping state is read from the peer's chain after the claims.
  await expect(page.locator('[data-testid="field-claim-mapping"][data-state="unknown"]')).toHaveCount(0);
  return page;
}

const claim = (page: Page, code: string) => page.locator(`[data-testid="field-claim"][data-code="${code}"]`);

test.describe('received preservation and custom values', () => {
  test.describe.configure({ mode: 'serial' });

  test.beforeAll(() => {
    for (const [k, v] of Object.entries({ PHASE, REC, PEER, READER_REF })) {
      if (!v) throw new Error(`RECEIVED_FIELDS ${k} is not set: run scripts/dogfood/run-received-preservation-fields.sh`);
    }
  });

  test('phase 1: import, approve three mappings from the receipt, and the sharing opt-in', async ({ browser }) => {
    test.skip(PHASE !== '1', 'phase 1 only');
    const ctx = await operator(browser);
    const page = await ctx.newPage();
    await page.goto('/admin/fields/schema-exchange');
    await page.getByTestId('schema-import-text').fill(DOCUMENT);
    await page.getByTestId('schema-import-preview-button').click();
    await expect(page.getByTestId('schema-preview-field')).toHaveCount(4);
    for (const code of ['rpf_caption', 'rpf_colour', 'rpf_count', 'rpf_flag']) {
      await page.locator(`[data-testid="schema-preview-field"][data-code="${code}"] [data-testid="schema-decision"][data-choice="create"]`).check();
    }
    await page.getByTestId('schema-apply-button').click();
    await expect(page.getByTestId('schema-apply-receipt')).toBeVisible();
    const receipt = (await page.getByTestId('schema-receipt-id').textContent())?.trim() ?? '';
    await expect(page.locator('[data-testid="schema-receipt-item"][data-outcome="created"]')).toHaveCount(4);
    // Applying approved nothing.
    const before = await ctx.request.get(`/api/v1/fields/federation-mappings?peer_id=${PEER}&state=all`);
    expect(before.status()).toBe(200);
    expect((await before.json()).items).toEqual([]);

    const approved: Record<string, string> = {};
    for (const code of MAPPED) {
      const row = page.locator('[data-testid="schema-receipt-item"]').filter({ has: page.locator(`code:text-is("${code}")`) });
      await row.getByTestId('schema-receipt-map').click();
      const panel = page.locator(`[data-testid="mapping-approve"][data-code="${code}"]`);
      await expect(panel.getByTestId('mapping-approve-digest')).toContainText('sha256:');
      await expect(panel.getByTestId('mapping-approve-definition')).toBeVisible();
      await panel.getByTestId('mapping-approve-peer-choice').selectOption(PEER);
      const expected = panel.getByTestId('mapping-approve-expected');
      await expect(expected).toHaveAttribute('data-state', 'none');
      await expect(panel.getByTestId('mapping-approve-submit')).toBeDisabled();
      await panel.getByTestId('mapping-approve-confirm').check();
      const postP = page.waitForResponse((r) => r.request().method() === 'POST' && new URL(r.url()).pathname === '/api/v1/fields/federation-mappings');
      await panel.getByTestId('mapping-approve-submit').click();
      const post = await postP;
      expect(post.status()).toBe(201);
      const sent = JSON.parse(post.request().postData() ?? '{}');
      expect(sent.receipt_id).toBe(receipt);
      expect(sent.peer_id).toBe(PEER);
      expect(sent.code).toBe(code);
      expect(sent.expected).toEqual({ state: 'none', approval_id: null });
      expect(sent.source.code).toBe(code);
      const result = panel.getByTestId('mapping-approve-result');
      await expect(result).toHaveAttribute('data-replayed', 'false');
      approved[code] = (await result.getAttribute('data-approval')) ?? '';
      await expect(expected).toHaveAttribute('data-state', 'active');
      await expect(expected).toHaveAttribute('data-approval', approved[code]);
    }

    await shot(page, 'phase1-schema-exchange-approvals');
    await page.goto(`/admin/fields/federation-mappings?peer=${PEER}`);
    await expect(page.getByTestId('mapping-code')).toHaveCount(3);
    for (const code of MAPPED) {
      const g = page.locator(`[data-testid="mapping-code"][data-code="${code}"]`);
      await expect(g).toHaveAttribute('data-state', 'active');
      await expect(g.getByTestId('mapping-current-id')).toHaveText(approved[code]);
    }

    await shot(page, 'phase1-mappings');
    await page.goto('/admin/fields/rpf_caption');
    const sharing = page.getByTestId('field-sharing');
    await expect(sharing.getByTestId('field-sharing-state')).toHaveAttribute('data-shared', 'false');
    await sharing.getByTestId('field-sharing-on').click();
    await expect(sharing.getByTestId('field-sharing-saved')).toHaveAttribute('data-saved', 'on');
    await expect(sharing.getByTestId('field-sharing-state')).toHaveAttribute('data-shared', 'true');
    await sharing.getByTestId('field-sharing-off').click();
    await expect(sharing.getByTestId('field-sharing-saved')).toHaveAttribute('data-saved', 'off');
    await expect(sharing.getByTestId('field-sharing-state')).toHaveAttribute('data-shared', 'false');
    await expect(sharing.getByTestId('field-sharing-mappings-link')).toHaveAttribute('href', '/admin/fields/federation-mappings?code=rpf_caption');
    await shot(page, 'phase1-field-sharing');
    summary('phase 1', { receipt, approved: Object.keys(approved), sharing: 'on then off' });
    await ctx.close();
  });

  test('phase 2: the reader sees only the mapped values and both preservation sources; a revoke unmaps', async ({ browser }) => {
    test.skip(PHASE !== '2', 'phase 2 only');
    const rctx = await reader(browser);
    const { page, body } = await openRecord(rctx);
    expect(body.current_fields.fields.map((f: { code: string }) => f.code)).toEqual(MAPPED);
    await expect(page.getByTestId('received-fields')).toBeVisible();
    expect(await shownCodes(page)).toEqual(MAPPED);
    const value = (code: string) => page.locator(`[data-testid="received-field"][data-code="${code}"]`);
    await expect(value('rpf_caption')).toHaveText('<b>Harbour</b> at dusk');
    await expect(value('rpf_caption').locator('b')).toHaveCount(0);
    await expect(value('rpf_flag').getByTestId('received-field-boolean')).toHaveAttribute('data-value', 'false');
    await expect(value('rpf_flag')).toContainText('No');
    await expect(value('rpf_colour').getByTestId('received-field-option')).toContainText('Deep blue');
    await expect(page.locator('[data-testid="received-field-label"][data-code="rpf_caption"]')).toHaveText('Gate rpf_caption');
    await expect(page.getByTestId('received-field-claims-link')).toHaveCount(0);
    await expect(page.getByTestId('field-claim')).toHaveCount(0);

    // The preservation history, read when asked for, in its two groups.
    const presP = page.waitForResponse((r) => new URL(r.url()).pathname === `/api/v1/federation/received-assets/${REC}/preservation`);
    await page.getByTestId('received-preservation-show').click();
    expect((await presP).status()).toBe(200);
    const reported = page.getByTestId('received-preservation-reported');
    const checked = page.getByTestId('received-preservation-checked');
    await expect(reported.getByTestId('received-preservation-report')).toHaveCount(2);
    await expect(reported.locator('[data-testid="received-preservation-report"]').first()).toHaveAttribute('data-outcome', 'failure');
    await expect(reported).toContainText('Failure');
    await expect(reported).toContainText('Not tied to a file of this record');
    await expect(checked.getByTestId('received-preservation-file')).toHaveAttribute('data-state', 'verified');
    await expect(checked.getByTestId('received-preservation-check')).toHaveCount(2);
    await expect(checked.locator('[data-testid="received-preservation-check"][data-outcome="failure"]')).toHaveCount(0);
    await expect(page.getByTestId('received-preservation-reported-truncated')).toHaveCount(0);
    await expect(page.getByTestId('received-preservation-events-truncated')).toHaveCount(0);
    await shot(page, 'phase2-reader-record');

    const octx = await operator(browser);
    let review = await openReview(octx);
    for (const code of MAPPED) {
      await expect(claim(review, code)).toHaveAttribute('data-verdict', 'compatible');
      await expect(claim(review, code).getByTestId('field-claim-mapping')).toHaveAttribute('data-state', 'active');
      await expect(claim(review, code).getByTestId('field-claim-digest-match')).toHaveAttribute('data-match', 'true');
    }
    await expect(claim(review, 'rpf_count')).toHaveAttribute('data-verdict', 'not_approved');
    await expect(claim(review, 'rpf_count')).toHaveAttribute('data-side', 'approval');
    await expect(claim(review, 'rpf_count').getByTestId('field-claim-shown')).toHaveText('Not shown to readers');
    await expect(claim(review, 'rpf_count').getByTestId('field-claim-value')).toHaveText('0');
    await expect(claim(review, 'rpf_count').getByTestId('field-claim-mapping')).toHaveAttribute('data-state', 'none');
    await shot(review, 'phase2-claims-review');

    const mp = await octx.newPage();
    await mp.goto(`/admin/fields/federation-mappings?peer=${PEER}`);
    const flag = mp.locator('[data-testid="mapping-code"][data-code="rpf_flag"]');
    await expect(flag).toHaveAttribute('data-state', 'active');
    const revokedId = (await flag.getByTestId('mapping-current-id').textContent())?.trim() ?? '';
    const revP = mp.waitForResponse((r) => r.request().method() === 'POST' && new URL(r.url()).pathname === `/api/v1/fields/federation-mappings/${revokedId}/revoke`);
    await flag.getByTestId('mapping-revoke').click();
    expect((await revP).status()).toBe(200);
    await expect(mp.getByTestId('mappings-notice')).toHaveAttribute('data-kind', 'revoked');
    await expect(flag).toHaveAttribute('data-state', 'revoked');

    await page.reload();
    await expect(page.getByTestId('received-fields')).toBeVisible();
    expect(await shownCodes(page)).toEqual(['rpf_caption', 'rpf_colour']);
    review = await openReview(octx);
    await expect(claim(review, 'rpf_flag')).toHaveAttribute('data-verdict', 'not_approved');
    await expect(claim(review, 'rpf_flag').getByTestId('field-claim-mapping')).toHaveAttribute('data-state', 'revoked');
    summary('phase 2', { shown: MAPPED, unapproved: 'rpf_count', revoked: 'rpf_flag', preservation: { reported: 2, checked: 2 } });
    await rctx.close();
    await octx.close();
  });

  test('phase 3: a deprecated local field is the local finding, and its value is no longer shown', async ({ browser }) => {
    test.skip(PHASE !== '3', 'phase 3 only');
    const rctx = await reader(browser);
    const { page } = await openRecord(rctx);
    await expect(page.getByTestId('received-fields')).toBeVisible();
    expect(await shownCodes(page)).toEqual(['rpf_caption']);
    const octx = await operator(browser);
    const review = await openReview(octx);
    await expect(claim(review, 'rpf_colour')).toHaveAttribute('data-verdict', 'local_retired');
    await expect(claim(review, 'rpf_colour')).toHaveAttribute('data-side', 'local');
    await expect(claim(review, 'rpf_colour').getByTestId('field-claim-verdict')).toContainText('The local field is deprecated or archived.');
    await expect(claim(review, 'rpf_colour').getByTestId('field-claim-mapping')).toHaveAttribute('data-state', 'active');
    await expect(claim(review, 'rpf_caption')).toHaveAttribute('data-verdict', 'compatible');
    await shot(review, 'phase3-claims-review');
    summary('phase 3', { shown: ['rpf_caption'], local_finding: 'rpf_colour local_retired' });
    await rctx.close();
    await octx.close();
  });
});
