// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// #1788 /admin/federation/peers: the page follows the viewer's
// capabilities (ADR 0061), RENDERED against a mocked API, with the
// capability set put through the real auth store. Every write on this
// page is system.admin on the server (federation/peer/admin.go create,
// initiate, accept, renegotiate, update, delete; federation/p2p/admin.go
// suggestions refresh); the lists are federation.read reads. What must
// hold:
//   - with federation.read only, the peers, the pending inbound request
//     and the suggestion are all listed, each value a control would have
//     edited is shown as text, and the page offers no button, no select,
//     no text box and no form at all;
//   - with system.admin, every one of those controls is there.
//
// #1793 adds the third account of the sharing-policies matrix: one holding
// federation.policies.admin and federation.read without system.admin. It
// manages sharing policies on the Shares page, but every write HERE is
// still system.admin (setting or clearing auto-sync among them,
// federation/peer/admin.go), so it sees this page exactly as a reader
// does: no tier control and no other. Both see what the tier means for
// sharing policies, as text.

import { render, screen, waitFor, within } from '@testing-library/svelte';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { auth } from '$stores/auth.svelte';
import en from '$lib/i18n/en.json';

const fed = en.admin.federation;

const peer = (id: string, over: Record<string, unknown> = {}) => ({
  id,
  instance_url: `https://${id}.example`,
  display_name: `Peer ${id}`,
  instance_public_key: 'k',
  status: 'connected',
  trust_tier: 'auto-sync',
  encryption_policy: 'plaintext',
  enabled: true,
  blocked: false,
  handshake_at: '2026-11-20T10:00:00Z',
  handshake_by_user_ref: 1,
  notes: '',
  share_in_visible_list: true,
  created_at: '2026-11-20T10:00:00Z',
  updated_at: '2026-11-20T10:00:00Z',
  ...over,
});

const state = vi.hoisted(() => ({ writes: [] as string[] }));

vi.mock('$api/client', () => ({
  api: {
    GET: async (path: string) => {
      if (path === '/admin/federation/peers') return { data: { items: [peer('alpha')] } };
      if (path === '/admin/federation/peers/pending-inbound') {
        return { data: { items: [peer('incoming', { status: 'pending_inbound', instance_public_key: '' })] } };
      }
      if (path === '/admin/federation/suggestions') {
        return {
          data: {
            items: [
              {
                id: 's1',
                source_peer_id: 'alpha',
                source_display_name: 'Source studio',
                source_url: 'https://alpha.example',
                suggested_url: 'https://gamma.example',
                suggested_display_name: 'Suggested gamma',
                suggested_public_key: 'k',
                suggested_fingerprint: 'fp-gamma',
                cached_at: '2026-11-20T10:00:00Z',
              },
            ],
          },
        };
      }
      if (path === '/federation/instance') {
        return {
          data: {
            instance_url: 'https://self.example',
            display_name: 'Self',
            public_key_pem: '',
            fingerprint: 'fp-self',
            protocol_version: '1',
          },
        };
      }
      return { error: { error: 'unexpected ' + path } };
    },
    POST: async (path: string) => {
      state.writes.push(`POST ${path}`);
      return { error: { error: 'unexpected' } };
    },
    PATCH: async (path: string) => {
      state.writes.push(`PATCH ${path}`);
      return { error: { error: 'unexpected' } };
    },
    DELETE: async (path: string) => {
      state.writes.push(`DELETE ${path}`);
      return { error: { error: 'unexpected' } };
    },
  },
}));

import Page from './+page.svelte';

beforeEach(() => {
  state.writes = [];
  auth.capsStatus = 'resolved';
});

afterEach(() => {
  auth.caps = [];
});

async function loaded(): Promise<HTMLElement> {
  render(Page);
  await waitFor(() => expect(screen.getByText('Peer alpha')).toBeTruthy());
  return screen.getByText('Peer alpha').closest('tr') as HTMLElement;
}

describe('/admin/federation/peers follows the viewer capabilities (#1788)', () => {
  it('lists everything for federation.read and offers no write control', async () => {
    auth.caps = ['federation.read'];
    const row = within(await loaded());

    // The reads all landed.
    expect(screen.getByText('Peer incoming')).toBeTruthy();
    expect(screen.getByText('Suggested gamma')).toBeTruthy();
    expect(screen.getByText('fp-self')).toBeTruthy();
    // Each value a control would have edited is shown as text.
    expect(row.getByTestId('peer-tier').textContent).toBe(fed.tier_auto_sync);
    expect(row.getByTestId('peer-enabled-state').textContent).toBe(fed.enabled_yes);
    expect(row.getByTestId('peer-share-state').textContent).toBe(fed.share_yes);
    // #1793: what the tier means for sharing policies, as text.
    expect(row.getByTestId('peer-tier-hint').textContent).toContain(fed.tier_auto_sync_on);

    // No control of any kind, so none of the system.admin writes is offered.
    expect(screen.queryAllByRole('button')).toEqual([]);
    expect(screen.queryAllByRole('combobox')).toEqual([]);
    expect(screen.queryAllByRole('textbox')).toEqual([]);
    expect(document.querySelectorAll('form, select, input, textarea')).toHaveLength(0);
    // ...and the Actions column is absent rather than empty.
    expect(screen.queryByText(fed.col_actions)).toBeNull();
    expect(state.writes).toEqual([]);
  });

  it('offers federation.policies.admin without system.admin no tier control and no other write (#1793)', async () => {
    auth.caps = ['federation.read', 'federation.policies.admin'];
    const row = within(await loaded());
    expect(row.getByTestId('peer-tier').textContent).toBe(fed.tier_auto_sync);
    expect(row.queryByTestId('peer-tier-select')).toBeNull();
    expect(row.getByTestId('peer-tier-hint').textContent).toContain(fed.tier_auto_sync_on);
    expect(screen.queryAllByRole('button')).toEqual([]);
    expect(screen.queryAllByRole('combobox')).toEqual([]);
    expect(document.querySelectorAll('form, select, input, textarea')).toHaveLength(0);
    expect(screen.queryByText(fed.col_actions)).toBeNull();
    expect(state.writes).toEqual([]);
  });

  it('offers every control to system.admin', async () => {
    auth.caps = ['system.admin'];
    const row = within(await loaded());

    expect(screen.getByRole('button', { name: fed.pair_peer })).toBeTruthy();
    expect(screen.getByRole('button', { name: fed.manual_entry })).toBeTruthy();
    expect(screen.getByRole('button', { name: fed.accept })).toBeTruthy();
    expect(screen.getByRole('button', { name: fed.reject })).toBeTruthy();
    expect(screen.getByRole('button', { name: fed.suggestions_refresh })).toBeTruthy();
    expect(screen.getByRole('button', { name: fed.suggestions_pair })).toBeTruthy();
    expect(screen.getByText(fed.col_actions)).toBeTruthy();

    expect(row.getByRole('combobox')).toBeTruthy();
    // #1793: choosing auto-sync says what it allows.
    expect(row.getByRole('option', { name: fed.tier_auto_sync_option })).toBeTruthy();
    expect(row.getByTestId('peer-tier-hint').textContent).toContain(fed.tier_auto_sync_on);
    expect(row.getByTestId('peer-enabled')).toBeTruthy();
    expect(row.getByTestId('peer-share-toggle')).toBeTruthy();
    expect(row.getByTestId('renegotiate')).toBeTruthy();
    expect(row.getByTestId('peer-inbound-policy')).toBeTruthy();
    expect(row.getByTestId('peer-block')).toBeTruthy();
    expect(row.getByRole('button', { name: fed.defederate })).toBeTruthy();
    // The read-only text stand-ins are not shown beside the controls.
    expect(row.queryByTestId('peer-tier')).toBeNull();
    expect(row.queryByTestId('peer-enabled-state')).toBeNull();
    expect(row.queryByTestId('peer-share-state')).toBeNull();
  });
});
