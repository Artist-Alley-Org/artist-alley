// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// #1788 /admin/federation/shares: the page follows the viewer's
// capabilities (ADR 0061), RENDERED against a mocked API, with the
// capability set and the signed-in user put through the real auth store.
// Server rules (federation/shares/admin.go): the list is federation.read;
// granting and the grant context (the object lookup and "Check delivery
// readiness") are system.admin; revoking is system.admin OR the share's
// own grantor. What must hold:
//   - with federation.read only, the shares are listed and the grant form
//     is absent: no Grant share, Look up or Check delivery readiness, and
//     the grant context is never asked for;
//   - of two listed shares, a read-only viewer who granted one sees Revoke
//     on that row only, and it revokes that share; one who granted neither
//     gets no Actions column;
//   - with system.admin, the grant form, its lookup, the readiness check
//     and Revoke on every row are all there.

import { fireEvent, render, screen, waitFor, within } from '@testing-library/svelte';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { auth, type AuthUser } from '$stores/auth.svelte';
import en from '$lib/i18n/en.json';

const sh = en.admin.federation.shares;
const PEER = '11111111-2222-4333-8444-555555555555';
// The viewer's own share and someone else's; their first eight characters
// differ, which is what each row shows.
const MINE = 'aaaaaaaa-3b4e-4f5a-8b9c-000000000007';
const THEIRS = 'bbbbbbbb-3b4e-4f5a-8b9c-000000000009';

const state = vi.hoisted(() => ({ calls: [] as string[], deleted: [] as string[] }));

const share = (id: string, grantor: number) => ({
  id,
  grantor_user_ref: grantor,
  object_kind: 'post',
  object_id: id,
  peer_id: '11111111-2222-4333-8444-555555555555',
  target_user_url: null,
  scope: 'view',
  notes: '',
  granted_activity_id: '99999999-2222-4333-8444-555555555555',
  granted_at: '2026-11-20T10:00:00Z',
  created_at: '2026-11-20T10:00:00Z',
  updated_at: '2026-11-20T10:00:00Z',
  allow_original: false,
  allow_access_copies: false,
});

vi.mock('$stores/site.svelte', () => ({ site: { name: 'Test' } }));

vi.mock('$api/client', () => ({
  api: {
    GET: vi.fn(async (path: string) => {
      state.calls.push(`GET ${path}`);
      if (path === '/admin/federation/peers') {
        return {
          data: { items: [{ id: PEER, instance_url: 'https://peer.example', display_name: 'Peer one', enabled: true, status: 'connected' }] },
          error: undefined,
          response: { status: 200 },
        };
      }
      if (path === '/admin/federation/shares') {
        return {
          data: { items: [share(MINE, 7), share(THEIRS, 9)] },
          error: undefined,
          response: { status: 200 },
        };
      }
      return { data: undefined, error: { error: 'unexpected' }, response: { status: 500 } };
    }),
    POST: vi.fn(async (path: string) => {
      state.calls.push(`POST ${path}`);
      return { data: undefined, error: { error: 'unexpected' }, response: { status: 500 } };
    }),
    DELETE: vi.fn(async (path: string, opts: { params: { path: { id: string } } }) => {
      state.calls.push(`DELETE ${path}`);
      state.deleted.push(opts.params.path.id);
      return { data: undefined, error: undefined, response: { status: 204 } };
    }),
  },
}));

import SharesPage from './+page.svelte';

beforeEach(() => {
  state.calls = [];
  state.deleted = [];
  auth.capsStatus = 'resolved';
  auth.user = { ref: 7, username: 'viewer' } as AuthUser;
  vi.stubGlobal('confirm', () => true);
});

afterEach(() => {
  auth.caps = [];
  auth.user = null;
  vi.unstubAllGlobals();
});

// Load shares through the by-object filter, as shares-page.test.ts does
// (the mocked list answers both rows whatever the filter says).
async function loadRows(): Promise<{ mine: HTMLElement; theirs: HTMLElement }> {
  render(SharesPage);
  await screen.findByRole('option', { name: 'Peer one — https://peer.example' });
  await fireEvent.click(screen.getByLabelText(sh.filter_by_object));
  const idInput = document.querySelector<HTMLInputElement>('input.font-mono:not([name])')!;
  await fireEvent.input(idInput, { target: { value: MINE } });
  await fireEvent.click(screen.getByRole('button', { name: sh.load }));
  await waitFor(() => expect(screen.getAllByTestId('share-delivery-cell')).toHaveLength(2));
  const rowOf = (id: string) => screen.getByText(`${id.slice(0, 8)}…`).closest('tr') as HTMLElement;
  return { mine: rowOf(MINE), theirs: rowOf(THEIRS) };
}

function grantControlsAbsent(): void {
  expect(screen.queryByTestId('share-grant-form')).toBeNull();
  expect(screen.queryByText(sh.grant_heading)).toBeNull();
  expect(screen.queryByRole('button', { name: sh.grant_submit })).toBeNull();
  expect(screen.queryByRole('button', { name: sh.grant_lookup })).toBeNull();
  expect(screen.queryByRole('button', { name: sh.forecast_check })).toBeNull();
}

describe('/admin/federation/shares follows the viewer capabilities (#1788)', () => {
  it('lists shares for federation.read and offers no grant control and no revoke on a share it did not grant', async () => {
    auth.caps = ['federation.read'];
    auth.user = { ref: 42, username: 'auditor' } as AuthUser;
    const { mine, theirs } = await loadRows();
    grantControlsAbsent();
    expect(within(mine).queryByTestId('share-revoke')).toBeNull();
    expect(within(theirs).queryByTestId('share-revoke')).toBeNull();
    // With nothing to revoke, the Actions column is absent, not empty.
    expect(screen.queryByRole('columnheader', { name: sh.col_actions })).toBeNull();
    // The list read is the only thing it asked for: never the grant context.
    expect(state.calls).toEqual(['GET /admin/federation/peers', 'GET /admin/federation/shares']);
  });

  it('offers a read-only grantor Revoke on its own share only, and revokes that share', async () => {
    auth.caps = ['federation.read'];
    const { mine, theirs } = await loadRows();
    grantControlsAbsent();
    expect(within(mine).getByTestId('share-revoke').textContent?.trim()).toBe(sh.revoke);
    expect(within(theirs).queryByTestId('share-revoke')).toBeNull();
    expect(screen.getAllByTestId('share-revoke')).toHaveLength(1);
    expect(screen.getByRole('columnheader', { name: sh.col_actions })).toBeTruthy();

    await fireEvent.click(within(mine).getByTestId('share-revoke'));
    await waitFor(() => expect(state.deleted).toEqual([MINE]));
  });

  it('offers system.admin the grant form, its lookup, the readiness check and Revoke on every row', async () => {
    auth.caps = ['system.admin'];
    const { mine, theirs } = await loadRows();
    expect(screen.getByTestId('share-grant-form')).toBeTruthy();
    expect(screen.getByText(sh.grant_heading)).toBeTruthy();
    expect(screen.getByRole('button', { name: sh.grant_submit })).toBeTruthy();
    expect(screen.getByRole('button', { name: sh.grant_lookup })).toBeTruthy();
    expect(screen.getByRole('button', { name: sh.forecast_check })).toBeTruthy();
    expect(within(mine).getByTestId('share-revoke')).toBeTruthy();
    expect(within(theirs).getByTestId('share-revoke')).toBeTruthy();
  });
});
