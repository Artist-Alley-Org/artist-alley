// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// #73 /admin/federation/peers: RENDERED-DOM assertions for a peer's inbound
// policy (the social mute and the content filters), against a mocked API.
// The server side (the decision at receipt and dispatch, the refusal
// reasons, the audit) is covered by the package and paired gates; what
// only the page can break is checked here: the row shows the current
// policy; the Incoming dialog opens on it and sends ONE PATCH with
// `inbound_muted`, the filters in catalogue order and the note, and
// nothing else (no `enabled`, no `blocked`); the returned row shows the
// new policy in place; clearing sends an empty list; an answer that is not
// the policy sent, or a refusal, stays in the dialog with the row
// unchanged; and Cancel sends nothing.

import { fireEvent, render, screen, waitFor, within } from '@testing-library/svelte';
import { beforeEach, describe, expect, it, vi } from 'vitest';
import { auth } from '$stores/auth.svelte';

type Patch = { id: string; body: Record<string, unknown> };

const state = vi.hoisted(() => ({
  peers: [] as Array<Record<string, unknown>>,
  patches: [] as Patch[],
  answer: undefined as undefined | (() => Promise<{ data?: unknown; error?: unknown }>),
}));

const peer = (id: string, muted: boolean, filters: string[]) => ({
  id,
  instance_url: `https://${id}.example`,
  display_name: `Peer ${id}`,
  instance_public_key: 'k',
  status: 'connected',
  trust_tier: 'connected',
  encryption_policy: 'plaintext',
  enabled: true,
  blocked: false,
  inbound_muted: muted,
  inbound_filters: filters,
  handshake_at: '2026-11-20T10:00:00Z',
  handshake_by_user_ref: 1,
  notes: '',
  share_in_visible_list: false,
  created_at: '2026-11-20T10:00:00Z',
  updated_at: '2026-11-20T10:00:00Z',
});

vi.mock('$api/client', () => ({
  api: {
    GET: async (path: string) => {
      if (path === '/admin/federation/peers') return { data: { items: state.peers.map((p) => ({ ...p })) } };
      if (path === '/admin/federation/peers/pending-inbound') return { data: { items: [] } };
      if (path === '/admin/federation/suggestions') return { data: { items: [] } };
      if (path === '/federation/instance') return { error: { error: 'none' } };
      return { error: { error: 'unexpected ' + path } };
    },
    POST: async () => ({ error: { error: 'unexpected' } }),
    PATCH: async (_path: string, opts: { params: { path: { id: string } }; body: Record<string, unknown> }) => {
      state.patches.push({ id: opts.params.path.id, body: JSON.parse(JSON.stringify(opts.body)) });
      if (state.answer) return state.answer();
      state.peers = state.peers.map((p) =>
        p.id === opts.params.path.id
          ? {
              ...p,
              inbound_muted: opts.body.inbound_muted,
              inbound_filters: opts.body.inbound_filters,
              ...(opts.body.notes !== undefined ? { notes: opts.body.notes } : {}),
            }
          : p,
      );
      return { data: { ...state.peers.find((p) => p.id === opts.params.path.id) } };
    },
    DELETE: async () => ({ data: {} }),
  },
}));

import Page from './+page.svelte';

beforeEach(() => {
  // #1788: these cases drive write controls, which the page offers only
  // to a viewer holding system.admin.
  auth.capsStatus = 'resolved';
  auth.caps = ['system.admin'];
  state.peers = [peer('alpha', false, []), peer('beta', true, ['comments', 'mature_asset_versions'])];
  state.patches = [];
  state.answer = undefined;
});

function rowOf(name: string): HTMLElement {
  return screen.getByText(name).closest('tr') as HTMLElement;
}

async function openFor(name: string): Promise<void> {
  render(Page);
  await waitFor(() => expect(screen.getAllByTestId('peer-inbound-policy')).toHaveLength(2));
  await fireEvent.click(within(rowOf(name)).getByTestId('peer-inbound-policy'));
  await screen.findByTestId('peer-policy-dialog');
}

const box = (id: string) => screen.getByTestId(id) as HTMLInputElement;

describe('/admin/federation/peers inbound policy (rendered)', () => {
  it('shows the current policy on each row', async () => {
    render(Page);
    await waitFor(() => expect(screen.getAllByTestId('peer-inbound-policy')).toHaveLength(2));
    const alpha = within(rowOf('Peer alpha'));
    expect(alpha.queryByTestId('peer-muted-badge')).toBeNull();
    expect(alpha.queryByTestId('peer-filtered-badge')).toBeNull();
    const beta = within(rowOf('Peer beta'));
    expect(beta.getByTestId('peer-muted-badge').textContent).toBe('incoming muted');
    const filtered = beta.getByTestId('peer-filtered-badge');
    expect(filtered.textContent).toBe('incoming filtered');
    expect(filtered.getAttribute('title')).toBe('Comments and their edits, Asset versions marked mature');
  });

  it('opens on the stored policy and says what is never refused', async () => {
    await openFor('Peer beta');
    expect(screen.getByText('Incoming from Peer beta')).toBeTruthy();
    expect(screen.getByTestId('peer-policy-dialog').textContent).toContain(
      'Undo, deletions, withdrawals and share revocations from the peer are still applied',
    );
    expect(box('peer-policy-mute').checked).toBe(true);
    expect(box('peer-policy-filter-comments').checked).toBe(true);
    expect(box('peer-policy-filter-mature_asset_versions').checked).toBe(true);
    expect(box('peer-policy-filter-reactions').checked).toBe(false);
  });

  it('sends one PATCH with the mute, the filters in catalogue order and the note, and shows the row in place', async () => {
    await openFor('Peer alpha');
    await fireEvent.click(box('peer-policy-filter-reactions'));
    await fireEvent.click(box('peer-policy-filter-post_snapshots'));
    await fireEvent.click(box('peer-policy-mute'));
    await fireEvent.input(screen.getByTestId('peer-policy-note'), { target: { value: '  spam wave  ' } });
    await fireEvent.click(screen.getByTestId('peer-policy-confirm'));
    await waitFor(() => expect(screen.queryByTestId('peer-policy-dialog')).toBeNull());
    expect(state.patches).toEqual([
      { id: 'alpha', body: { inbound_muted: true, inbound_filters: ['post_snapshots', 'reactions'], notes: 'spam wave' } },
    ]);
    const alpha = within(rowOf('Peer alpha'));
    expect(alpha.getByTestId('peer-muted-badge')).toBeTruthy();
    expect(alpha.getByTestId('peer-filtered-badge').getAttribute('title')).toBe('Shared posts and their revisions, Likes');
    expect(alpha.getByText('spam wave')).toBeTruthy();
  });

  it('clearing sends an empty list and removes the badges', async () => {
    await openFor('Peer beta');
    await fireEvent.click(box('peer-policy-mute'));
    await fireEvent.click(box('peer-policy-filter-comments'));
    await fireEvent.click(box('peer-policy-filter-mature_asset_versions'));
    await fireEvent.click(screen.getByTestId('peer-policy-confirm'));
    await waitFor(() => expect(screen.queryByTestId('peer-policy-dialog')).toBeNull());
    expect(state.patches).toEqual([{ id: 'beta', body: { inbound_muted: false, inbound_filters: [] } }]);
    const beta = within(rowOf('Peer beta'));
    expect(beta.queryByTestId('peer-muted-badge')).toBeNull();
    expect(beta.queryByTestId('peer-filtered-badge')).toBeNull();
  });

  it("a refusal stays in the dialog with the server's reason and the row unchanged", async () => {
    state.answer = async () => ({ error: { error: 'inbound filter not in the closed catalogue' } });
    await openFor('Peer alpha');
    await fireEvent.click(box('peer-policy-mute'));
    await fireEvent.click(screen.getByTestId('peer-policy-confirm'));
    const error = await screen.findByTestId('peer-policy-error');
    expect(error.getAttribute('role')).toBe('alert');
    expect(error.textContent).toContain('Not saved.');
    expect(error.textContent).toContain('inbound filter not in the closed catalogue');
    expect(within(rowOf('Peer alpha')).queryByTestId('peer-muted-badge')).toBeNull();
  });

  it('an answer without the policy sent is never shown as saved', async () => {
    state.answer = async () => ({ data: { ...peer('alpha', true, ['comments']) } });
    await openFor('Peer alpha');
    await fireEvent.click(box('peer-policy-mute'));
    await fireEvent.click(box('peer-policy-filter-reactions'));
    await fireEvent.click(screen.getByTestId('peer-policy-confirm'));
    expect((await screen.findByTestId('peer-policy-error')).textContent).toContain('Something went wrong.');
    expect(within(rowOf('Peer alpha')).queryByTestId('peer-muted-badge')).toBeNull();
  });

  it('Cancel sends nothing', async () => {
    await openFor('Peer alpha');
    await fireEvent.click(box('peer-policy-mute'));
    await fireEvent.click(screen.getByText('Cancel'));
    await waitFor(() => expect(screen.queryByTestId('peer-policy-dialog')).toBeNull());
    expect(state.patches).toEqual([]);
  });
});
