// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// #73 /admin/federation/peers: RENDERED-DOM assertions for pausing and
// resuming a peer with an optional note, against a mocked API. The server
// side (the note on the peer, the federation.peer.enabled_changed audit
// row, queued work) is covered by the API and paired moderation tests;
// what only the page can break is checked here: the dialog sends ONE
// PATCH for the peer it was opened on, with its new enabled value and the
// note together; a blank note sends no notes member, so the current note
// stays; on success the row shows the peer the PATCH returned, in place
// (no list reload), and focus returns to that row's Status button; Cancel
// sends nothing; a repeat click while busy sends nothing more; and a failed
// request, or an answer that is not the updated peer, stays in the dialog
// with the note kept and the row unchanged.

import { fireEvent, render, screen, waitFor } from '@testing-library/svelte';
import { beforeEach, describe, expect, it, vi } from 'vitest';
import { auth } from '$stores/auth.svelte';

type Patch = { id: string; body: Record<string, unknown> };

const state = vi.hoisted(() => ({
  peers: [] as Array<Record<string, unknown>>,
  patches: [] as Patch[],
  listGets: 0,
  answer: undefined as undefined | (() => Promise<{ data?: unknown; error?: unknown }>),
}));

const peer = (id: string, enabled: boolean, notes: string) => ({
  id,
  instance_url: `https://${id}.example`,
  display_name: `Peer ${id}`,
  instance_public_key: 'k',
  status: 'connected',
  trust_tier: 'connected',
  encryption_policy: 'plaintext',
  enabled,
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
      // The documented answer (openapi updateFederationPeer 200): the whole
      // updated FederationPeer as the server persisted it.
      state.peers = state.peers.map((p) =>
        p.id === opts.params.path.id
          ? { ...p, enabled: opts.body.enabled, ...(opts.body.notes !== undefined ? { notes: opts.body.notes } : {}), updated_at: '2026-12-21T12:00:00Z' }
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
  state.peers = [peer('alpha', true, ''), peer('beta', false, 'paused for maintenance')];
  state.patches = [];
  state.listGets = 0;
  state.answer = undefined;
});

async function rowButtons(): Promise<HTMLButtonElement[]> {
  await waitFor(() => expect(screen.getAllByTestId('peer-enabled')).toHaveLength(2));
  return screen.getAllByTestId('peer-enabled') as HTMLButtonElement[];
}

describe('/admin/federation/peers pause and resume (rendered)', () => {
  it('pauses the chosen peer with its note in one PATCH, shows the returned row and returns focus, without reloading the list', async () => {
    render(Page);
    const [alpha] = await rowButtons();
    expect(state.listGets).toBe(1);
    alpha.focus();
    await fireEvent.click(alpha);
    expect(await screen.findByText('Pause Peer alpha?')).toBeTruthy();
    await fireEvent.input(screen.getByTestId('peer-pause-note'), { target: { value: '  spam from this instance  ' } });
    await fireEvent.click(screen.getByTestId('peer-pause-confirm'));
    await waitFor(() => expect(screen.queryByTestId('peer-pause-dialog')).toBeNull());
    expect(state.patches).toEqual([{ id: 'alpha', body: { enabled: false, notes: 'spam from this instance' } }]);
    const row = screen.getAllByTestId('peer-enabled')[0];
    expect(row).toBe(alpha);
    expect(row.textContent).toBe('disabled');
    expect(screen.getByText('spam from this instance')).toBeTruthy();
    await waitFor(() => expect(document.activeElement).toBe(alpha));
    expect(state.listGets).toBe(1);
  });

  it('resumes without a note: no notes member, so the current note stays', async () => {
    render(Page);
    const [, beta] = await rowButtons();
    await fireEvent.click(beta);
    expect(await screen.findByText('Resume Peer beta?')).toBeTruthy();
    await fireEvent.click(screen.getByTestId('peer-pause-confirm'));
    await waitFor(() => expect(state.patches).toHaveLength(1));
    expect(state.patches[0]).toEqual({ id: 'beta', body: { enabled: true } });
    await waitFor(() => expect((screen.getAllByTestId('peer-enabled')[1]).textContent).toBe('enabled'));
    expect(screen.getByText('paused for maintenance')).toBeTruthy();
  });

  it('Cancel sends nothing and leaves the row as it was', async () => {
    render(Page);
    const [alpha] = await rowButtons();
    await fireEvent.click(alpha);
    await fireEvent.input(await screen.findByTestId('peer-pause-note'), { target: { value: 'never sent' } });
    await fireEvent.click(screen.getByText('Cancel'));
    await waitFor(() => expect(screen.queryByTestId('peer-pause-dialog')).toBeNull());
    expect(state.patches).toEqual([]);
    expect((screen.getAllByTestId('peer-enabled')[0]).textContent).toBe('enabled');
  });

  it('an answer that is not the updated peer is never shown as saved', async () => {
    for (const data of [{}, { ...peer('beta', false, 'paused for maintenance') }]) {
      state.answer = async () => ({ data });
      const { unmount } = render(Page);
      const [alpha] = await rowButtons();
      await fireEvent.click(alpha);
      await fireEvent.input(await screen.findByTestId('peer-pause-note'), { target: { value: 'kept' } });
      await fireEvent.click(screen.getByTestId('peer-pause-confirm'));
      expect((await screen.findByTestId('peer-pause-error')).textContent).toContain('Something went wrong.');
      expect(screen.getByTestId('peer-pause-dialog')).toBeTruthy();
      expect((screen.getByTestId('peer-pause-note') as HTMLTextAreaElement).value).toBe('kept');
      expect((screen.getAllByTestId('peer-enabled')[0]).textContent).toBe('enabled');
      unmount();
    }
  });

  it('sends once while busy, and a failure stays in the dialog with the note kept', async () => {
    let release!: () => void;
    state.answer = () =>
      new Promise((resolve) => {
        release = () => resolve({ error: { error: 'database unavailable' } });
      });
    render(Page);
    const [alpha] = await rowButtons();
    await fireEvent.click(alpha);
    await fireEvent.input(await screen.findByTestId('peer-pause-note'), { target: { value: 'keep me' } });
    const confirm = screen.getByTestId('peer-pause-confirm') as HTMLButtonElement;
    void fireEvent.click(confirm);
    await waitFor(() => expect(state.patches).toHaveLength(1));
    await waitFor(() => expect(confirm.disabled).toBe(true));
    await fireEvent.click(confirm);
    release();
    const error = await screen.findByTestId('peer-pause-error');
    expect(error.textContent).toContain('database unavailable');
    expect(state.patches).toHaveLength(1);
    expect((screen.getByTestId('peer-pause-note') as HTMLTextAreaElement).value).toBe('keep me');
    expect(confirm.disabled).toBe(false);
    expect((screen.getAllByTestId('peer-enabled')[0]).textContent).toBe('enabled');
  });
});
