// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// #73 /admin/federation/peers: RENDERED-DOM assertions for blocking and
// unblocking a peer with an optional note, against a mocked API. The
// server side (the block itself, retired deliveries, refusals, audit) is
// covered by the API and paired gates; what only the page can break is
// checked here: the Block dialog sends ONE PATCH with `blocked` and the
// note, and no `enabled`; the returned row shows the blocked status in
// place, with the controls that cannot succeed while blocked (resume,
// defederate, renegotiate) hidden or disabled; Unblock sends `blocked:
// false` only and leaves the peer paused; a refusal from the server stays
// in the dialog with its reason, the note kept and the row unchanged; and
// Cancel sends nothing.

import { fireEvent, render, screen, waitFor, within } from '@testing-library/svelte';
import { beforeEach, describe, expect, it, vi } from 'vitest';
import { auth } from '$stores/auth.svelte';

type Patch = { id: string; body: Record<string, unknown> };

const state = vi.hoisted(() => ({
  peers: [] as Array<Record<string, unknown>>,
  patches: [] as Patch[],
  listGets: 0,
  answer: undefined as undefined | (() => Promise<{ data?: unknown; error?: unknown }>),
}));

const peer = (id: string, enabled: boolean, blocked: boolean, notes: string) => ({
  id,
  instance_url: `https://${id}.example`,
  display_name: `Peer ${id}`,
  instance_public_key: 'k',
  status: 'connected',
  trust_tier: 'connected',
  encryption_policy: 'plaintext',
  enabled,
  blocked,
  handshake_at: '2026-11-20T10:00:00Z',
  handshake_by_user_ref: 1,
  notes,
  share_in_visible_list: false,
  created_at: '2026-11-20T10:00:00Z',
  updated_at: '2026-11-20T10:00:00Z',
});

vi.mock('$api/client', () => ({
  api: {
    GET: async (path: string) => {
      if (path === '/admin/federation/peers') {
        state.listGets++;
        return { data: { items: state.peers.map((p) => ({ ...p })) } };
      }
      if (path === '/admin/federation/peers/pending-inbound') return { data: { items: [] } };
      if (path === '/admin/federation/suggestions') return { data: { items: [] } };
      if (path === '/federation/instance') return { error: { error: 'none' } };
      return { error: { error: 'unexpected ' + path } };
    },
    POST: async () => ({ error: { error: 'unexpected' } }),
    PATCH: async (_path: string, opts: { params: { path: { id: string } }; body: Record<string, unknown> }) => {
      state.patches.push({ id: opts.params.path.id, body: { ...opts.body } });
      if (state.answer) return state.answer();
      // The documented answer: the updated FederationPeer. A block also
      // pauses; an unblock leaves the peer paused.
      state.peers = state.peers.map((p) =>
        p.id === opts.params.path.id
          ? {
              ...p,
              blocked: opts.body.blocked,
              enabled: opts.body.blocked ? false : p.enabled,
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
  state.peers = [peer('alpha', true, false, ''), peer('beta', false, true, 'blocked: abuse')];
  state.patches = [];
  state.listGets = 0;
  state.answer = undefined;
});

function rowOf(name: string): HTMLElement {
  const cell = screen.getByText(name);
  return cell.closest('tr') as HTMLElement;
}

describe('/admin/federation/peers block and unblock (rendered)', () => {
  it('shows a blocked peer as blocked, with resume, defederate and renegotiate unavailable', async () => {
    render(Page);
    await waitFor(() => expect(screen.getAllByTestId('peer-block')).toHaveLength(2));
    const beta = within(rowOf('Peer beta'));
    expect(beta.getByTestId('peer-blocked-badge').textContent).toBe('blocked');
    expect(beta.queryByTestId('peer-enabled')).toBeNull();
    expect(beta.getByTestId('peer-enabled-blocked').getAttribute('title')).toBe('Blocked: unblock this peer before resuming it');
    expect(beta.queryByText('Defederate')).toBeNull();
    expect((beta.getByTestId('renegotiate') as HTMLButtonElement).disabled).toBe(true);
    expect(beta.getByTestId('peer-block').textContent).toBe('Unblock');
    const alpha = within(rowOf('Peer alpha'));
    expect(alpha.queryByTestId('peer-blocked-badge')).toBeNull();
    expect(alpha.getByTestId('peer-enabled')).toBeTruthy();
    expect(alpha.getByText('Defederate')).toBeTruthy();
    expect(alpha.getByTestId('peer-block').textContent).toBe('Block');
  });

  it('blocks the chosen peer with its note in one PATCH and shows the returned row in place', async () => {
    render(Page);
    await waitFor(() => expect(screen.getAllByTestId('peer-block')).toHaveLength(2));
    await fireEvent.click(within(rowOf('Peer alpha')).getByTestId('peer-block'));
    expect(await screen.findByText('Block Peer alpha?')).toBeTruthy();
    await fireEvent.input(screen.getByTestId('peer-block-note'), { target: { value: '  abuse report  ' } });
    await fireEvent.click(screen.getByTestId('peer-block-confirm'));
    await waitFor(() => expect(screen.queryByTestId('peer-block-dialog')).toBeNull());
    expect(state.patches).toEqual([{ id: 'alpha', body: { blocked: true, notes: 'abuse report' } }]);
    const alpha = within(rowOf('Peer alpha'));
    expect(alpha.getByTestId('peer-blocked-badge')).toBeTruthy();
    expect(alpha.queryByTestId('peer-enabled')).toBeNull();
    expect(alpha.queryByText('Defederate')).toBeNull();
    expect(alpha.getByText('abuse report')).toBeTruthy();
    expect(state.listGets).toBe(1);
  });

  it('unblocks with blocked false only, and the peer stays paused', async () => {
    render(Page);
    await waitFor(() => expect(screen.getAllByTestId('peer-block')).toHaveLength(2));
    await fireEvent.click(within(rowOf('Peer beta')).getByTestId('peer-block'));
    expect(await screen.findByText('Unblock Peer beta?')).toBeTruthy();
    await fireEvent.click(screen.getByTestId('peer-block-confirm'));
    await waitFor(() => expect(screen.queryByTestId('peer-block-dialog')).toBeNull());
    expect(state.patches).toEqual([{ id: 'beta', body: { blocked: false } }]);
    const beta = within(rowOf('Peer beta'));
    expect(beta.queryByTestId('peer-blocked-badge')).toBeNull();
    expect(beta.getByTestId('peer-enabled').textContent).toBe('disabled');
    expect(beta.getByText('Defederate')).toBeTruthy();
    expect(beta.getByText('blocked: abuse')).toBeTruthy();
  });

  it("a refusal stays in the dialog with the server's reason, the note kept and the row unchanged", async () => {
    state.answer = async () => ({ error: { error: 'peer is blocked: unblock it before resuming it' } });
    render(Page);
    await waitFor(() => expect(screen.getAllByTestId('peer-block')).toHaveLength(2));
    await fireEvent.click(within(rowOf('Peer alpha')).getByTestId('peer-block'));
    await fireEvent.input(await screen.findByTestId('peer-block-note'), { target: { value: 'kept' } });
    await fireEvent.click(screen.getByTestId('peer-block-confirm'));
    const error = await screen.findByTestId('peer-block-error');
    expect(error.getAttribute('role')).toBe('alert');
    expect(error.textContent).toContain('Not saved.');
    expect(error.textContent).toContain('peer is blocked: unblock it before resuming it');
    expect((screen.getByTestId('peer-block-note') as HTMLTextAreaElement).value).toBe('kept');
    expect(within(rowOf('Peer alpha')).queryByTestId('peer-blocked-badge')).toBeNull();
  });

  it('an answer that is not the peer in the requested state is never shown as saved', async () => {
    state.answer = async () => ({ data: { ...peer('alpha', true, false, '') } });
    render(Page);
    await waitFor(() => expect(screen.getAllByTestId('peer-block')).toHaveLength(2));
    await fireEvent.click(within(rowOf('Peer alpha')).getByTestId('peer-block'));
    await fireEvent.click(await screen.findByTestId('peer-block-confirm'));
    expect((await screen.findByTestId('peer-block-error')).textContent).toContain('Something went wrong.');
    expect(within(rowOf('Peer alpha')).queryByTestId('peer-blocked-badge')).toBeNull();
  });

  it('Cancel sends nothing', async () => {
    render(Page);
    await waitFor(() => expect(screen.getAllByTestId('peer-block')).toHaveLength(2));
    await fireEvent.click(within(rowOf('Peer alpha')).getByTestId('peer-block'));
    await fireEvent.input(await screen.findByTestId('peer-block-note'), { target: { value: 'never sent' } });
    await fireEvent.click(screen.getByText('Cancel'));
    await waitFor(() => expect(screen.queryByTestId('peer-block-dialog')).toBeNull());
    expect(state.patches).toEqual([]);
  });
});
