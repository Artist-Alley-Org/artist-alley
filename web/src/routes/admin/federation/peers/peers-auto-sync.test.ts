// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// #1793 /admin/federation/peers: the per-peer opt-in to sharing policies is
// the existing tier control (ADR 0111 section 12). What must hold,
// RENDERED against a mocked API:
//   - the auto-sync choice says it allows sharing policies;
//   - moving a peer off auto-sync while it has live policies sends nothing
//     until a confirmation that names how many will be suspended and that
//     their shares are withdrawn; Cancel sends nothing and puts the select
//     back; Confirm sends the PATCH;
//   - moving off with no live policy, or onto auto-sync, needs no extra
//     step;
//   - the count is asked for that peer, live policies only.

import { fireEvent, render, screen, waitFor, within } from '@testing-library/svelte';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { auth } from '$stores/auth.svelte';
import en from '$lib/i18n/en.json';

const fed = en.admin.federation;

const state = vi.hoisted(() => ({
  tier: 'auto-sync' as string,
  livePolicies: 2,
  policyQueries: [] as unknown[],
  patches: [] as unknown[],
}));

const peer = () => ({
  id: 'alpha',
  instance_url: 'https://alpha.example',
  display_name: 'Peer alpha',
  instance_public_key: 'k',
  status: 'connected',
  trust_tier: state.tier,
  encryption_policy: 'plaintext',
  enabled: true,
  blocked: false,
  handshake_at: '2026-11-20T10:00:00Z',
  handshake_by_user_ref: 1,
  notes: '',
  share_in_visible_list: true,
  created_at: '2026-11-20T10:00:00Z',
  updated_at: '2026-11-20T10:00:00Z',
});

vi.mock('$api/client', () => ({
  api: {
    GET: async (path: string, opts?: { params?: { query?: unknown } }) => {
      if (path === '/admin/federation/peers') return { data: { items: [peer()] } };
      if (path === '/admin/federation/peers/pending-inbound') return { data: { items: [] } };
      if (path === '/admin/federation/suggestions') return { data: { items: [] } };
      if (path === '/federation/instance') {
        return { data: { instance_url: 'https://self.example', display_name: 'Self', public_key_pem: '', fingerprint: 'fp', protocol_version: '1' } };
      }
      if (path === '/admin/federation/policies') {
        state.policyQueries.push(opts?.params?.query);
        return { data: { items: Array.from({ length: state.livePolicies }, (_, i) => ({ id: `p${i}` })) } };
      }
      return { error: { error: 'unexpected ' + path } };
    },
    PATCH: async (_path: string, opts: { body: { trust_tier: string } }) => {
      state.patches.push(opts.body);
      state.tier = opts.body.trust_tier;
      return { data: peer() };
    },
    POST: async () => ({ error: { error: 'unexpected' } }),
    DELETE: async () => ({ error: { error: 'unexpected' } }),
  },
}));

import Page from './+page.svelte';

beforeEach(() => {
  state.tier = 'auto-sync';
  state.livePolicies = 2;
  state.policyQueries = [];
  state.patches = [];
  auth.capsStatus = 'resolved';
  auth.caps = ['system.admin'];
});

afterEach(() => {
  auth.caps = [];
});

async function tierSelect(): Promise<HTMLSelectElement> {
  render(Page);
  await waitFor(() => expect(screen.getByText('Peer alpha')).toBeTruthy());
  return screen.getByTestId('peer-tier-select') as HTMLSelectElement;
}

// happy-dom: the page reads `currentTarget.value`, so setting the value
// and firing change is a user's pick.
async function choose(select: HTMLSelectElement, value: string): Promise<void> {
  select.value = value;
  await fireEvent.change(select);
}

describe('the auto-sync opt-in on the Peers page (#1793)', () => {
  it('says that auto-sync allows sharing policies', async () => {
    const select = await tierSelect();
    expect(within(select).getByRole('option', { name: fed.tier_auto_sync_option }).getAttribute('value')).toBe('auto-sync');
    expect(fed.tier_auto_sync_option).toContain('sharing policies');
  });

  it('asks before moving off auto-sync with live policies, naming how many, and sends nothing on Cancel', async () => {
    const select = await tierSelect();
    await choose(select, 'connected');
    const dialog = await screen.findByTestId('peer-tier-confirm-dialog');
    expect(state.policyQueries).toEqual([{ peer_id: 'alpha', live_only: true }]);
    expect(within(dialog).getByTestId('peer-tier-confirm-count').textContent?.trim()).toBe(
      fed.tier_off_count_other.replaceAll('{count}', '2'),
    );
    expect(dialog.textContent).toContain('withdraws');
    expect(state.patches).toEqual([]);

    await fireEvent.click(screen.getByRole('button', { name: en.common.cancel }));
    await waitFor(() => expect(screen.queryByTestId('peer-tier-confirm-dialog')).toBeNull());
    expect(state.patches).toEqual([]);
    expect(select.value).toBe('auto-sync');
  });

  it('changes the tier once confirmed', async () => {
    state.livePolicies = 1;
    const select = await tierSelect();
    await choose(select, 'directory-listed');
    const dialog = await screen.findByTestId('peer-tier-confirm-dialog');
    expect(within(dialog).getByTestId('peer-tier-confirm-count').textContent?.trim()).toBe(fed.tier_off_count_one);
    await fireEvent.click(screen.getByTestId('peer-tier-confirm'));
    await waitFor(() => expect(state.patches).toEqual([{ trust_tier: 'directory-listed' }]));
    await waitFor(() => expect(screen.queryByTestId('peer-tier-confirm-dialog')).toBeNull());
  });

  it('needs no extra step to move off auto-sync with no live policy, or onto it', async () => {
    state.livePolicies = 0;
    const select = await tierSelect();
    await choose(select, 'connected');
    await waitFor(() => expect(state.patches).toEqual([{ trust_tier: 'connected' }]));
    expect(screen.queryByTestId('peer-tier-confirm-dialog')).toBeNull();

    state.policyQueries = [];
    const again = screen.getByTestId('peer-tier-select') as HTMLSelectElement;
    await choose(again, 'auto-sync');
    await waitFor(() => expect(state.patches).toEqual([{ trust_tier: 'connected' }, { trust_tier: 'auto-sync' }]));
    // Moving onto auto-sync asks for no count at all.
    expect(state.policyQueries).toEqual([]);
  });
});
