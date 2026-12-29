// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// sharing-policies-1793.spec.ts (federation)
//
// #1793's acceptance flow, end to end against the paired studio-b, with
// nothing stubbed: the browser drives studio-a's own pages and the API is
// used only to find the peer, to choose a rule small enough to watch, to
// wait for the background processor, and to clean up.
//
//   1. Federation -> Peers: set studio-b to auto-sync (the opt-in to
//      sharing policies), and see the wording that says so.
//   2. Federation -> Shares: create a RULE policy from its preview. Save
//      is unavailable until the preview ran.
//   3. Its shares appear in the Shares list marked "via policy", with a
//      link to the policy.
//   4. Revoke one of them: the confirmation says it adds an exclusion to
//      every policy listed, and the policy's exclusions then show that
//      object, by title.
//   5. Remove the exclusion.
//   6. Revoke the policy: its shares are withdrawn from the list.
//
// Requires studio-a and studio-b paired by scripts/dogfood/pair.sh, at
// v0.12.1 on both sides (share-lifecycle-1 negotiated): run by
// .github/workflows/ui-nightly.yml (`run-ui.sh all`).
//
// WHICH RULE. A rule of one workflow state, the non-terminal asset state
// whose preview covers the fewest assets (at least one). A small policy
// keeps the background grants and withdrawals short; the processor paces
// a large one page by page (ADR 0111 section 14).
//
// LEAVES NOTHING BEHIND. The policy is revoked (a revoked policy and its
// ended shares stay listed as history; there is no delete) and the peer's
// tier is put back as it was, in `finally`, whatever failed. The spec
// creates no asset, post, collection, field or user.

import { test, expect } from '../../helpers/test';
import type { APIRequestContext, APIResponse, Page } from '@playwright/test';
import { loginAsAdminViaUI } from '../../helpers/auth';

test.use({ locale: 'en-US', viewport: { width: 1920, height: 1080 } });

interface Peer {
  id: string;
  instance_url: string;
  display_name: string;
  trust_tier: string;
  enabled: boolean;
  status: string;
}

interface Share {
  id: string;
  object_kind: string;
  object_id: string;
  policy_made?: boolean;
  policy_ids?: string[];
}

interface State {
  id: string;
  domain: string;
  code: string;
  label: string;
  is_terminal: boolean;
}

async function json<T>(r: APIResponse): Promise<T> {
  expect(r.ok(), `${r.url()} -> ${r.status()} ${await r.text()}`).toBe(true);
  return (await r.json()) as T;
}

async function studioB(request: APIRequestContext): Promise<Peer> {
  const peers = await json<{ items: Peer[] }>(await request.get('/api/v1/admin/federation/peers'));
  const peer = peers.items.find((p) => p.instance_url.includes('studio-b.local'));
  expect(peer, 'studio-b is paired (scripts/dogfood/pair.sh)').toBeTruthy();
  expect(peer!.enabled && peer!.status === 'connected', 'studio-b is enabled and connected').toBe(true);
  return peer!;
}

async function policyShares(request: APIRequestContext, peerId: string, policyId: string): Promise<Share[]> {
  const list = await json<{ items: Share[] }>(
    await request.get(`/api/v1/admin/federation/shares?peer_id=${peerId}&limit=200`),
  );
  return list.items.filter((s) => s.policy_made && (s.policy_ids ?? []).includes(policyId));
}

/** The non-terminal asset state whose one-state rule covers the fewest assets (at least one). */
async function smallestState(request: APIRequestContext, peerId: string): Promise<{ state: State; count: number }> {
  const types = await json<{ ref: number }[]>(await request.get('/api/v1/asset_types'));
  const domains = [...new Set(['asset:1', ...types.map((t) => `asset:${t.ref}`)])];
  let best: { state: State; count: number } | null = null;
  for (const domain of domains) {
    const states = await json<State[]>(await request.get(`/api/v1/workflow/states?domain=${encodeURIComponent(domain)}`));
    for (const s of states.filter((x) => !x.is_terminal)) {
      const preview = await json<{ assets: { count: number }; peer_held: boolean; peer_held_reason?: string | null }>(
        await request.post('/api/v1/admin/federation/policies/preview?limit=1', {
          data: { peer_id: peerId, level: 'rule', includes: [{ kind: 'workflow_state', state_ids: [s.id] }] },
        }),
      );
      // A held peer (no share-lifecycle-1, disabled, blocked) can take no
      // policy: say so here rather than as a disabled Save later.
      expect(preview.peer_held, `studio-b can receive policy shares (held: ${preview.peer_held_reason})`).toBe(false);
      const n = preview.assets.count;
      if (n > 0 && (!best || n < best.count)) best = { state: s, count: n };
    }
  }
  expect(best, 'some non-terminal asset state covers at least one eligible asset').toBeTruthy();
  return best!;
}

async function openSharesForPeer(page: Page, peer: Peer): Promise<void> {
  await page.goto('/admin/federation/shares');
  await expect(page.getByTestId('sharing-policies')).toBeVisible();
  // The Shares list's own peer filter (#1852), not the grant dialog's peer
  // picker. Its options are localized ("{name} ({url})" in English), so the
  // peer is chosen by id, and its option must still name this peer.
  const filter = page.getByTestId('share-filter-peer');
  await expect(filter).toBeVisible();
  const option = filter.locator(`option[value="${peer.id}"]`);
  await expect(option).toHaveCount(1);
  await expect(option).toContainText(peer.display_name);
  await expect(option).toContainText(peer.instance_url);
  await filter.selectOption(peer.id);
  await expect(filter).toHaveValue(peer.id);
  await page.getByRole('button', { name: 'Load shares' }).click();
}

test.describe('sharing policies on the Shares page, against a paired peer (#1793)', () => {
  test('auto-sync, a rule policy from its preview, via policy, an exclusion, and revoke', async ({ page }) => {
    test.setTimeout(8 * 60_000);
    await loginAsAdminViaUI(page);
    const request = page.request;
    const peer = await studioB(request);
    const originalTier = peer.trust_tier;
    let policyId = '';

    try {
      // 1. The opt-in, on the Peers page.
      await page.goto('/admin/federation/peers');
      const row = page.locator('tr', { hasText: 'studio-b.local' });
      const tier = row.getByTestId('peer-tier-select');
      await expect(tier.getByRole('option', { name: 'Auto-sync (allows sharing policies)' })).toHaveCount(1);
      if (originalTier !== 'auto-sync') {
        const patched = page.waitForResponse(
          (r) => r.request().method() === 'PATCH' && r.url().includes(`/admin/federation/peers/${peer.id}`),
        );
        await tier.selectOption('auto-sync');
        expect((await patched).status()).toBe(200);
      }
      await expect(row.getByTestId('peer-tier-hint')).toContainText('Sharing policies can share with this peer.');

      // 2. A rule policy, from its preview.
      const { state, count } = await smallestState(request, peer.id);
      await page.goto('/admin/federation/shares');
      await page.getByTestId('policy-new').click();
      const form = page.getByTestId('policy-create-form');
      await form.getByTestId('policy-peer').selectOption(peer.id);
      await form.getByTestId('policy-level').selectOption('rule');
      await form.getByTestId('policy-add-include-state').click();
      await form
        .locator(`[data-testid="policy-state-option"][data-state-code="${state.code}"][data-state-domain="${state.domain}"] input`)
        .check();
      await expect(form.getByTestId('policy-save')).toBeDisabled();
      await form.getByTestId('policy-preview-run').click();
      await expect(form.getByTestId('policy-preview-sentence')).toContainText(
        `${count.toLocaleString('en-US')} asset${count === 1 ? '' : 's'}`,
      );
      await expect(form.getByTestId('policy-preview-active')).toBeVisible();
      await expect(form.getByTestId('policy-save')).toBeEnabled();
      const created = page.waitForResponse(
        (r) => r.request().method() === 'POST' && new URL(r.url()).pathname === '/api/v1/admin/federation/policies',
      );
      await form.getByTestId('policy-save').click();
      const createdResp = await created;
      expect(createdResp.status()).toBe(201);
      policyId = ((await createdResp.json()) as { id: string }).id;
      const card = page.locator(`[data-testid="policy-card"][data-policy-id="${policyId}"]`);
      await expect(card).toHaveAttribute('data-policy-state', 'active');

      // 3. Its shares, marked "via policy" with a link to it.
      await expect
        .poll(async () => (await policyShares(request, peer.id, policyId)).length, { timeout: 180_000, intervals: [2_000] })
        .toBeGreaterThan(0);
      await openSharesForPeer(page, peer);
      const link = page.locator(`[data-testid="share-policy-link"][data-policy-id="${policyId}"]`);
      await expect(link.first()).toBeVisible();
      await expect(link.first()).toHaveAttribute('href', `#policy-${policyId}`);
      const madeRow = page.locator('tr', { has: link }).first();
      await expect(madeRow.getByTestId('share-via-policy')).toContainText('Via policy');

      // 4. Revoke one: it becomes an exclusion on the policy.
      const target = (await policyShares(request, peer.id, policyId))[0];
      const targetRow = page.locator('tr', { hasText: `${target.object_id.slice(0, 8)}…` });
      let confirmText = '';
      page.once('dialog', (d) => {
        confirmText = d.message();
        void d.accept();
      });
      const revoked = page.waitForResponse(
        (r) => r.request().method() === 'DELETE' && r.url().endsWith(`/admin/federation/shares/${target.id}`),
      );
      await targetRow.getByTestId('share-revoke').click();
      expect((await revoked).status()).toBe(204);
      expect(confirmText).toContain('adds an exclusion to every policy');
      const asset = await json<{ title: string }>(await request.get(`/api/v1/assets/${target.object_id}`));
      await card.getByTestId('policy-details').click();
      const exclusion = card.locator(`[data-testid="policy-exclusion"][data-object-id="${target.object_id}"]`);
      await expect(exclusion).toBeVisible();
      await expect(exclusion.getByTestId('policy-exclusion-title')).toHaveText(asset.title || '(untitled)');
      await expect(card.getByTestId('policy-exclusion-count')).toHaveText('1');

      // 5. Remove the exclusion.
      page.once('dialog', (d) => void d.accept());
      const removed = page.waitForResponse(
        (r) => r.request().method() === 'DELETE' && r.url().includes(`/admin/federation/policies/${policyId}/exclusions/`),
      );
      await exclusion.getByTestId('policy-exclusion-remove').click();
      expect((await removed).status()).toBe(204);
      await expect(card.getByText('No exclusions.')).toBeVisible();
      await expect(card.getByTestId('policy-exclusion-count')).toHaveText('0');

      // 6. Revoke the policy: its shares are withdrawn.
      page.once('dialog', (d) => void d.accept());
      const revokedPolicy = page.waitForResponse(
        (r) => r.request().method() === 'DELETE' && r.url().endsWith(`/admin/federation/policies/${policyId}`),
      );
      await card.getByTestId('policy-revoke').click();
      expect((await revokedPolicy).status()).toBe(204);
      await expect
        .poll(async () => (await policyShares(request, peer.id, policyId)).length, { timeout: 180_000, intervals: [2_000] })
        .toBe(0);
      await openSharesForPeer(page, peer);
      await expect(page.locator(`[data-testid="share-policy-link"][data-policy-id="${policyId}"]`)).toHaveCount(0);
      // The policy stays listed as history, revoked, with no live share.
      await page.getByTestId('policy-show-ended').check();
      const ended = page.locator(`[data-testid="policy-card"][data-policy-id="${policyId}"]`);
      await expect(ended).toHaveAttribute('data-policy-state', 'revoked');
      await ended.getByTestId('policy-details').click();
      await expect(ended.locator('[data-testid="policy-share"]').first()).toBeVisible();
      await expect(ended.locator('[data-testid="policy-share"][data-live="true"]')).toHaveCount(0);
    } finally {
      // Leave the instance as it was: no live policy, the peer's own tier.
      if (policyId) {
        const p = await request.get(`/api/v1/admin/federation/policies/${policyId}`);
        if (p.ok() && ['active', 'suspended'].includes(((await p.json()) as { state: string }).state)) {
          await request.delete(`/api/v1/admin/federation/policies/${policyId}`);
          await expect
            .poll(async () => (await policyShares(request, peer.id, policyId)).length, { timeout: 120_000, intervals: [2_000] })
            .toBe(0);
        }
      }
      if (originalTier !== 'auto-sync') {
        const back = await request.patch(`/api/v1/admin/federation/peers/${peer.id}`, { data: { trust_tier: originalTier } });
        expect(back.status(), 'the peer tier is put back').toBe(200);
      }
    }
  });
});
