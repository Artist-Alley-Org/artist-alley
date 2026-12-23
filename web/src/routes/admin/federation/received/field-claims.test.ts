// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// #1776 /admin/federation/received/[id]/field-claims: RENDERED against a
// mocked API. What must hold: nothing is read without a resolved
// fields.admin; a refusal (404) is "not available", never a partial page;
// each claim says whether readers see it, its verdict and whose finding
// that is (the origin's claim, the approval or the local field), and the
// exact mapping decision recorded for the origin peer and the code, with
// whether the declared digest is the approved one; values and every other
// received string render as text; a change of operator drops late answers.

import { fireEvent, render, screen, waitFor } from '@testing-library/svelte';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';

import { auth, type AuthUser } from '$stores/auth.svelte';

vi.mock('$app/state', async () => await import('../../../../../vitest-stubs/reactive-router.svelte'));
vi.mock('$app/navigation', async () => await import('../../../../../vitest-stubs/reactive-router.svelte'));
import { page, resetRouter } from '../../../../../vitest-stubs/reactive-router.svelte';

const ID = '7d6f1c2a-3b4e-4f5a-8b9c-0d1e2f3a4b5c';
const PEER = '11111111-2222-4333-8444-555555555555';
const LOCAL = '33333333-4444-4555-8666-777777777777';
const APPROVED = 'sha256:' + 'a'.repeat(64);
const NEWER = 'sha256:' + 'b'.repeat(64);

type Answer = { data?: unknown; error?: unknown; response: { status: number } };
const ok = (data: unknown): Answer => ({ data, response: { status: 200 } });
const refused = (status: number): Answer => ({ error: { error: 'refused' }, response: { status } });

const state = vi.hoisted(() => ({
  detail: null as unknown,
  claims: null as unknown,
  approvals: [] as unknown[],
  asked: [] as string[],
  hold: null as null | Promise<void>,
}));

vi.mock('$api/client', () => ({
  api: {
    GET: async (path: string) => {
      state.asked.push(path);
      if (state.hold) await state.hold;
      if (path === '/federation/received-assets/{id}') return state.detail ?? refused(404);
      if (path === '/federation/received-assets/{id}/field-claims') return state.claims ?? refused(404);
      if (path === '/fields/federation-mappings') return ok({ items: state.approvals, next_cursor: null });
      if (path === '/fields') return ok([{ id: LOCAL, code: 'caption', label: 'Caption here' }]);
      return refused(500);
    },
  },
}));

import Page from './[id]/field-claims/+page.svelte';

function detail() {
  const o = { position: 0, role: 'original', sha256: 'ab'.repeat(32), size_bytes: 3, declared_media_type: 'image/png', state: 'verified' };
  return {
    asset: {
      id: ID,
      peer_id: PEER,
      peer_url: 'https://studio-a.example',
      peer_name: 'Studio <A>',
      origin_asset_uri: 'https://studio-a.example/assets/1',
      version_uri: 'https://studio-a.example/assets/1/versions/1',
      version_number: 1,
      sensitivity: 'public',
      received_at: '2026-12-20T10:00:00Z',
      completed_at: '2026-12-20T10:01:00Z',
      original: o,
    },
    activity_uri: 'https://studio-a.example/activities/1',
    actor_uri: 'https://studio-a.example/users/alice',
    files: [o],
    declared: {},
    original_available: true,
  };
}

function claims() {
  return {
    revision_id: '22222222-3333-4444-8555-666666666666',
    activity_uri: 'https://studio-a.example/activities/fields-1',
    published: '2026-12-20T10:00:00.123456789Z',
    claims: [
      { code: 'caption', type: 'text', schema: APPROVED, value: '<script>alert(1)</script>', verdict: 'compatible', field_id: LOCAL },
      { code: 'colour', type: 'select', schema: NEWER, value: 'red', verdict: 'approval_stale' },
      { code: 'status', type: 'select', schema: APPROVED, value: 'gone', verdict: 'option_unmapped' },
      { code: 'rating', type: 'number', schema: APPROVED, value: 0, verdict: 'local_retired' },
      { code: 'mystery', type: 'text', schema: APPROVED, value: false, verdict: 'brand_new_reason' },
    ],
  };
}

function approval(code: string, st: string, digest = APPROVED) {
  return {
    approval_id: `d1b2c3d4-0000-4000-8000-00000000000${code.length}`,
    peer_id: PEER,
    code,
    state: st,
    local_field_id: LOCAL,
    source_digest: digest,
    source: {},
    receipt_id: 'b1b2c3d4-0000-4000-8000-000000000002',
    receipt_ordinal: 0,
    approved_at: '2026-12-22T10:00:00Z',
    approved_by: 7,
    ended_at: st === 'active' ? null : '2026-12-22T11:00:00Z',
    ended_by: null,
    predecessor_id: null,
    successor_id: null,
  };
}

beforeEach(() => {
  resetRouter(`http://localhost/admin/federation/received/${ID}/field-claims`);
  page.params = { id: ID };
  state.detail = ok(detail());
  state.claims = ok(claims());
  state.approvals = [approval('caption', 'active'), approval('colour', 'active'), approval('rating', 'revoked')];
  state.asked = [];
  state.hold = null;
  auth.ready = true;
  auth.capsStatus = 'resolved';
  auth.caps = ['fields.admin'];
  auth.user = { ref: 7, username: 'op' } as AuthUser;
});

afterEach(() => {
  auth.caps = [];
  auth.user = null;
  auth.ready = false;
});

const claim = (code: string) => screen.getAllByTestId('field-claim').find((c) => c.dataset.code === code) as HTMLElement;

describe('/admin/federation/received/[id]/field-claims', () => {
  it('reads nothing without fields.admin', async () => {
    auth.caps = ['posts.like'];
    render(Page);
    expect(screen.getByTestId('field-claims-denied')).toBeTruthy();
    await new Promise((r) => setTimeout(r, 10));
    expect(state.asked).toEqual([]);
  });

  it('a refusal is not available, never a partial page', async () => {
    state.claims = refused(404);
    render(Page);
    await waitFor(() => expect(screen.getByTestId('field-claims-missing')).toBeTruthy());
    expect(screen.queryByTestId('field-claim')).toBeNull();
    expect(screen.queryByTestId('field-claims-record')).toBeNull();
  });

  it('says for each claim whether readers see it, why, and whose finding it is', async () => {
    const { container } = render(Page);
    await waitFor(() => expect(screen.getAllByTestId('field-claim')).toHaveLength(5));
    expect(claim('caption').dataset.side).toBe('compatible');
    expect(claim('caption').querySelector('[data-testid="field-claim-shown"]')?.textContent).toBe('Shown to readers who may read the local field');
    expect(claim('colour').dataset.side).toBe('approval');
    expect(claim('colour').querySelector('[data-testid="field-claim-shown"]')?.textContent).toBe('Not shown to readers');
    expect(claim('status').dataset.side).toBe('origin');
    expect(claim('rating').dataset.side).toBe('local');
    expect(claim('rating').querySelector('[data-testid="field-claim-verdict"]')?.textContent).toContain('The local field is deprecated or archived.');
    expect(claim('mystery').dataset.side).toBe('unknown');
    expect(claim('mystery').querySelector('[data-testid="field-claim-verdict"]')?.textContent).toContain('brand_new_reason');
    // Values are their JSON text: markup stays text, false and 0 stay themselves.
    expect(container.querySelector('script')).toBeNull();
    expect(claim('caption').querySelector('[data-testid="field-claim-value"]')?.textContent).toBe('"<script>alert(1)</script>"');
    expect(claim('mystery').querySelector('[data-testid="field-claim-value"]')?.textContent).toBe('false');
    expect(claim('rating').querySelector('[data-testid="field-claim-value"]')?.textContent).toBe('0');
    expect(screen.getByTestId('field-claims-peer').textContent).toContain('Studio <A>');
    // Every label is a translation, never a raw key.
    expect(container.textContent).not.toMatch(/admin\.fields\./);
    expect(claim('caption').textContent).toContain('Verdict');
  });

  it('shows the exact mapping state per code, and whether the declared digest is the approved one', async () => {
    render(Page);
    await waitFor(() => expect(screen.getAllByTestId('field-claim')).toHaveLength(5));
    const mapping = (code: string) => claim(code).querySelector('[data-testid="field-claim-mapping"]') as HTMLElement;
    expect(mapping('caption').dataset.state).toBe('active');
    expect(mapping('caption').querySelector('[data-testid="field-claim-digest-match"]')?.getAttribute('data-match')).toBe('true');
    expect(mapping('colour').dataset.state).toBe('active');
    expect(mapping('colour').querySelector('[data-testid="field-claim-digest-match"]')?.getAttribute('data-match')).toBe('false');
    expect(mapping('rating').dataset.state).toBe('revoked');
    expect(mapping('status').dataset.state).toBe('none');
    expect(claim('caption').querySelector('[data-testid="field-claim-local"]')?.textContent).toContain('Caption here');
    expect(screen.getByTestId('field-claims-mappings-link').getAttribute('href')).toBe(`/admin/fields/federation-mappings?peer=${PEER}`);
  });

  it('says so when there are no claims', async () => {
    state.claims = ok({ claims: [] });
    render(Page);
    await waitFor(() => expect(screen.getByTestId('field-claims-empty')).toBeTruthy());
  });

  it('a change of operator drops the answers still in flight', async () => {
    let release!: () => void;
    state.hold = new Promise<void>((r) => (release = r));
    render(Page);
    await waitFor(() => expect(screen.getByTestId('field-claims-loading')).toBeTruthy());
    auth.caps = ['posts.like'];
    await waitFor(() => expect(screen.getByTestId('field-claims-denied')).toBeTruthy());
    release();
    await new Promise((r) => setTimeout(r, 20));
    expect(screen.queryByTestId('field-claim')).toBeNull();
    auth.caps = ['fields.admin'];
    state.hold = null;
    await waitFor(() => expect(screen.getAllByTestId('field-claim')).toHaveLength(5));
  });

  it('reads it all again on refresh', async () => {
    render(Page);
    await waitFor(() => expect(screen.getAllByTestId('field-claim')).toHaveLength(5));
    const before = state.asked.length;
    state.claims = ok({ ...claims(), claims: claims().claims.slice(0, 1) });
    await fireEvent.click(screen.getByTestId('field-claims-refresh'));
    await waitFor(() => expect(screen.getAllByTestId('field-claim')).toHaveLength(1));
    expect(state.asked.length).toBeGreaterThan(before);
  });
});
