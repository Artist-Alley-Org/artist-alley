// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// The live four-field metadata gate (#1577, spec v1 §18.4): the received
// asset page (/account/received/{id}) of a real receiving instance, signed
// in through the real login form, after a separately deployed source
// instance sent an asset and then changed its title, description, rights
// URI and required statement through its ordinary API. Nothing is
// intercepted or mocked; the page's own requests are only observed.
//
// Run ONLY with playwright.metadata-live.config.ts by a disposable runner
// that deployed and paired the two instances and drove the source. It
// passes the phase (METADATA_LIVE_PHASE: "live", the four values set;
// "cleared", after an explicit clear of one claim) and the case
// (METADATA_LIVE_CASE, JSON): the received record, the expected latest
// snapshot and its provenance, and the original record's declared claims
// and announcement, as the runner read them from the receiver's API
// before the change. The receiver's admin signs in with
// AA_DOGFOOD_ADMIN_USER and AA_DOGFOOD_ADMIN_PASS (helpers/auth.ts).
// The dedicated config is invoked explicitly, so a missing or malformed
// input is an error, never a skip. Certificates are verified normally
// (playwright.metadata-live.config.ts).
//
// Each phase proves, on the live page and through the same session's API:
//   - the latest received metadata lists the four claims exactly, a value
//     as its text (formatting characters stay text: no element is made of
//     them) and a cleared claim as not supplied, never the original's;
//   - its provenance names the activity, the source actor and the actor's
//     Ed25519 signature key, and the peer;
//   - the original record's declared claims and announcement are shown
//     apart from it, unchanged from first receipt;
//   - a signed-out caller gets nothing from the record.

import { test, expect, request as pwRequest, type Locator, type Page } from '@playwright/test';
import { loginAsAdminViaUI } from '../../helpers/auth';
import { tid } from '../../helpers/testids';

type LanguageMap = Record<string, string[]>;
type Snapshot = {
  title: string | null;
  description: string | null;
  rights: string | null;
  requiredStatement: { label: LanguageMap; value: LanguageMap } | null;
};
type LiveCase = {
  direction: string;
  receivedId: string;
  originAssetUri: string;
  peerName: string;
  activityUri: string;
  actorUri: string;
  snapshot: Snapshot;
  cleared: string[];
  formatted: { claim: 'title' | 'description' | 'rights'; markers: string[] };
  originalActivityUri: string;
  originalActorUri: string;
  originalDeclared: Record<string, unknown>;
};

// The runner's inputs, checked before any test is declared: a missing or
// malformed phase or case fails the run with its reason.
function requiredInputs(): { phase: 'live' | 'cleared'; live: LiveCase } {
  const phase = process.env.METADATA_LIVE_PHASE;
  if (phase !== 'live' && phase !== 'cleared') {
    throw new Error(`METADATA_LIVE_PHASE must be "live" or "cleared", got ${JSON.stringify(phase ?? null)}`);
  }
  const raw = process.env.METADATA_LIVE_CASE;
  if (!raw) throw new Error('METADATA_LIVE_CASE is required: the runner passes the received record and its expected state as JSON');
  let live: LiveCase;
  try {
    live = JSON.parse(raw);
  } catch (e) {
    throw new Error(`METADATA_LIVE_CASE is not JSON: ${(e as Error).message}`);
  }
  const missing = (
    ['direction', 'receivedId', 'originAssetUri', 'peerName', 'activityUri', 'actorUri', 'snapshot', 'cleared', 'formatted', 'originalActivityUri', 'originalActorUri', 'originalDeclared'] as const
  ).filter((k) => live?.[k] === undefined || live?.[k] === null);
  if (missing.length > 0) throw new Error(`METADATA_LIVE_CASE lacks ${missing.join(', ')}`);
  for (const k of ['title', 'description', 'rights', 'requiredStatement'] as const) {
    if (!(k in live.snapshot)) throw new Error(`METADATA_LIVE_CASE.snapshot lacks the ${k} claim (null clears it; absent is not allowed)`);
  }
  if (!process.env.AA_DOGFOOD_ADMIN_PASS) throw new Error('AA_DOGFOOD_ADMIN_PASS is required: the receiver admin signs in through the real login form');
  return { phase, live };
}
const { phase: PHASE, live: LIVE } = requiredInputs();
const OUT = process.env.METADATA_LIVE_OUT ?? '.pw-results-metadata-live';

// The page's own declaredEntries (web/src/lib/received/received.ts).
function declaredRows(declared: Record<string, unknown>): { key: string; value: string }[] {
  return Object.keys(declared)
    .sort()
    .map((key) => {
      const v = declared[key];
      return { key, value: typeof v === 'string' ? v : JSON.stringify(v) };
    });
}

async function claimText(claim: Locator, name: string, want: string | null) {
  const c = claim.and(claim.page().locator(`[data-claim="${name}"]`));
  if (want === null) {
    await expect(c.locator(tid('received-metadata-empty')), `${name} is shown as not supplied`).toHaveCount(1);
    await expect(c.locator(tid('received-metadata-value'))).toHaveCount(0);
    return;
  }
  const v = c.locator(tid('received-metadata-value'));
  await expect(v).toHaveCount(1);
  // The exact text, every character the sender sent, and nothing else.
  expect(await v.evaluate((el) => el.textContent), `${name} text`).toBe(want);
  // Shown as text: the value's element holds one text node, no markup.
  expect(await v.evaluate((el) => el.children.length), `${name} renders no element`).toBe(0);
  await expect(c.locator(tid('received-metadata-empty'))).toHaveCount(0);
}

async function statementTexts(claim: Locator, which: 'label' | 'value'): Promise<LanguageMap> {
  const part = claim.locator(tid(`received-metadata-statement-${which}`));
  await expect(part).toHaveCount(1);
  const out: LanguageMap = {};
  for (const lang of await part.locator(tid('received-metadata-lang')).all()) {
    const tag = (await lang.getAttribute('data-lang')) ?? '';
    out[tag] = await lang.locator(tid('received-metadata-text')).evaluateAll((els) => els.map((e) => e.textContent ?? ''));
    expect(await lang.locator(tid('received-metadata-text')).evaluateAll((els) => els.every((e) => e.children.length === 0))).toBe(true);
  }
  return out;
}

async function open(page: Page) {
  await loginAsAdminViaUI(page);
  const detailRead = page.waitForResponse(
    (r) => r.url().endsWith(`/api/v1/federation/received-assets/${LIVE.receivedId}`) && r.request().method() === 'GET',
  );
  await page.goto(`/account/received/${LIVE.receivedId}`);
  const resp = await detailRead;
  expect(resp.status(), 'the page read the record through the real API').toBe(200);
  await expect(page.locator(tid('received-metadata'))).toBeVisible();
}

test.describe('received asset: latest received metadata on a live pair', () => {
  test(`${PHASE}: the four claims, their provenance and the unchanged original record`, async ({ page, browser }, testInfo) => {
    console.log(`BROWSER ${browser.browserType().name()} ${browser.version()} direction=${LIVE.direction} phase=${PHASE}`);
    await open(page);

    // The same session's API holds what the page shows.
    const api = await page.request.get(`/api/v1/federation/received-assets/${LIVE.receivedId}`);
    expect(api.status()).toBe(200);
    const detail = await api.json();
    expect(detail.current_metadata.snapshot, 'the receiver API holds the expected latest snapshot').toEqual(LIVE.snapshot);
    for (const k of LIVE.cleared) {
      expect(detail.current_metadata.snapshot[k], `${k} is null in the receiver API`).toBeNull();
    }
    expect(detail.current_metadata.activity_uri).toBe(LIVE.activityUri);
    expect(detail.current_metadata.actor_uri).toBe(LIVE.actorUri);
    expect(detail.current_metadata.origin_asset_uri).toBe(LIVE.originAssetUri);
    expect(detail.declared, 'the original declared claims are unchanged').toEqual(LIVE.originalDeclared);
    expect(detail.activity_uri).toBe(LIVE.originalActivityUri);
    expect(detail.actor_uri).toBe(LIVE.originalActorUri);

    // The latest received metadata: the four claims.
    const meta = page.locator(tid('received-metadata'));
    await expect(meta.locator(tid('received-metadata-peer'))).toHaveText(LIVE.peerName);
    const claim = meta.locator(tid('received-metadata-claim'));
    await expect(claim).toHaveCount(4);
    await claimText(claim, 'title', LIVE.snapshot.title);
    await claimText(claim, 'description', LIVE.snapshot.description);
    await claimText(claim, 'rights', LIVE.snapshot.rights);
    const stmt = meta.locator('[data-claim="requiredStatement"]');
    if (LIVE.snapshot.requiredStatement === null) {
      await expect(stmt.locator(tid('received-metadata-empty'))).toHaveCount(1);
    } else {
      expect(await statementTexts(stmt, 'label')).toEqual(LIVE.snapshot.requiredStatement.label);
      expect(await statementTexts(stmt, 'value')).toEqual(LIVE.snapshot.requiredStatement.value);
    }
    // The formatting example is a value shown as its characters.
    const formatted = LIVE.snapshot[LIVE.formatted.claim];
    if (formatted !== null) {
      for (const m of LIVE.formatted.markers) expect(formatted).toContain(m);
      const v = meta.locator(`[data-claim="${LIVE.formatted.claim}"]`).locator(tid('received-metadata-value'));
      await expect(v.locator('em, strong, b, i, a, script')).toHaveCount(0);
    }

    // Its provenance, as received with the snapshot.
    await meta.locator(tid('received-metadata-provenance')).locator('summary').click();
    const field = (k: string) => meta.locator(`${tid('received-metadata-field')}[data-field="${k}"]`);
    await expect(field('activity')).toHaveText(LIVE.activityUri);
    await expect(field('actor')).toHaveText(LIVE.actorUri);
    await expect(field('origin_key')).toHaveText(`${LIVE.actorUri}#main-key`);
    await expect(field('signature_algorithm')).toHaveText('Ed25519');
    await expect(field('origin_signature')).toHaveText(/^[A-Za-z0-9_-]{86}$/);
    await expect(field('revision')).toHaveText(detail.current_metadata.revision_id);
    await expect(meta.locator(tid('received-metadata-published'))).toHaveText(detail.current_metadata.published);

    // The original record, apart from the latest metadata and unchanged.
    await expect(page.locator(tid('received-claims-title'))).toHaveText('Original declared details');
    await expect(page.locator(tid('received-original-activity'))).toHaveText(LIVE.originalActivityUri);
    await expect(page.locator(tid('received-original-actor'))).toHaveText(LIVE.originalActorUri);
    await expect(page.locator(tid('received-source'))).toHaveText(LIVE.originAssetUri);
    const rows = page.locator(tid('received-claims'));
    const want = declaredRows(LIVE.originalDeclared);
    await expect(rows.locator('dt')).toHaveText(want.map((r) => r.key));
    expect(await rows.locator('dd').evaluateAll((els) => els.map((e) => e.textContent ?? ''))).toEqual(want.map((r) => r.value));

    await page.screenshot({ path: `${OUT}/${LIVE.direction}-${PHASE}.png`, fullPage: true });
    await testInfo.attach('received-detail-current-metadata', {
      body: JSON.stringify({ phase: PHASE, current_metadata: detail.current_metadata, declared: detail.declared }, null, 2),
      contentType: 'application/json',
    });

    // Signed out, the record answers nothing.
    const anon = await pwRequest.newContext({ baseURL: testInfo.project.use.baseURL });
    const a = await anon.get(`/api/v1/federation/received-assets/${LIVE.receivedId}`);
    expect([401, 404], `a signed-out read answers ${a.status()}`).toContain(a.status());
    await anon.dispose();
  });
});
