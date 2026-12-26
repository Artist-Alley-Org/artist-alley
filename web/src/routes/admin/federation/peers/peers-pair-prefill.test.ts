// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// #1797 /admin/federation/peers: arriving as #pair=<url>&name=<name>, the
// link a directory entry's Pair button follows
// (directories/+page.svelte pairFromEntry), opens Pair by URL with both
// fields filled in. RENDERED against a mocked API, with the capability
// set put through the real auth store. What must hold:
//   - for system.admin the form is open with the URL and the name decoded
//     and intact, including '&', '=', '+', '%' and spaces, which only
//     survive if each value is decoded on its own;
//   - nothing is sent: prefilling is not pairing;
//   - with no hash, the form stays closed;
//   - #pair= with no name fills the URL and leaves the name empty;
//   - a federation.read viewer with the same hash gets no form, no input
//     and no error: the form is system.admin only (#1788).

import { render, screen, waitFor } from '@testing-library/svelte';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { auth } from '$stores/auth.svelte';
import en from '$lib/i18n/en.json';

const fed = en.admin.federation;

const state = vi.hoisted(() => ({ writes: [] as string[] }));

vi.mock('$api/client', () => ({
  api: {
    GET: async (path: string) => {
      if (path === '/admin/federation/peers') {
        return {
          data: {
            items: [
              {
                id: 'alpha',
                instance_url: 'https://alpha.example',
                display_name: 'Peer alpha',
                instance_public_key: 'k',
                status: 'connected',
                trust_tier: 'connected',
                encryption_policy: 'plaintext',
                enabled: true,
                blocked: false,
                handshake_at: '2026-11-20T10:00:00Z',
                handshake_by_user_ref: 1,
                notes: '',
                created_at: '2026-11-20T10:00:00Z',
                updated_at: '2026-11-20T10:00:00Z',
              },
            ],
          },
        };
      }
      if (path === '/admin/federation/peers/pending-inbound') return { data: { items: [] } };
      if (path === '/admin/federation/suggestions') return { data: { items: [] } };
      if (path === '/federation/instance') return { data: undefined };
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

// The URL and name a directory entry hands over, awkward on purpose.
const URL_IN = 'https://studio.example/a b?x=1&y=2+3%';
const NAME_IN = 'Ink & Paper = Studio + Co 100%';

/** The hash exactly as pairFromEntry builds it. */
const hashFor = (url: string, name?: string) =>
  `#pair=${encodeURIComponent(url)}` + (name === undefined ? '' : `&name=${encodeURIComponent(name)}`);

beforeEach(() => {
  state.writes = [];
  auth.capsStatus = 'resolved';
});

afterEach(() => {
  auth.caps = [];
  window.location.hash = '';
});

async function mounted(hash: string): Promise<void> {
  window.location.hash = hash;
  render(Page);
  await waitFor(() => expect(screen.getByText('Peer alpha')).toBeTruthy());
}

const urlInput = () => document.querySelector('form input[type=url]') as HTMLInputElement | null;
const nameInput = () => document.querySelector('form input[type=text]') as HTMLInputElement | null;

describe('/admin/federation/peers prefills Pair by URL from #pair= (#1797)', () => {
  it('opens the form for system.admin with the URL and name decoded and intact', async () => {
    auth.caps = ['system.admin'];
    await mounted(hashFor(URL_IN, NAME_IN));

    expect(screen.getByRole('heading', { name: fed.pair_peer })).toBeTruthy();
    expect(urlInput()?.value).toBe(URL_IN);
    expect(nameInput()?.value).toBe(NAME_IN);
    // The admin still sends the handshake: nothing went out.
    expect(screen.getByRole('button', { name: fed.pair_submit })).toBeTruthy();
    expect(state.writes).toEqual([]);
  });

  it('leaves the form closed without a hash', async () => {
    auth.caps = ['system.admin'];
    await mounted('');

    expect(document.querySelector('form')).toBeNull();
    expect(screen.queryByRole('heading', { name: fed.pair_peer })).toBeNull();
    // The toggle is there and reads as closed.
    expect(screen.getByRole('button', { name: fed.pair_peer })).toBeTruthy();
  });

  it('fills the URL and leaves the name empty when the hash has no name', async () => {
    auth.caps = ['system.admin'];
    await mounted(hashFor('https://no-name.example'));

    expect(urlInput()?.value).toBe('https://no-name.example');
    expect(nameInput()?.value).toBe('');
    expect(state.writes).toEqual([]);
  });

  it('gives a federation.read viewer with the hash no form and no error', async () => {
    auth.caps = ['federation.read'];
    await mounted(hashFor(URL_IN, NAME_IN));

    expect(document.querySelectorAll('form, input, textarea, select')).toHaveLength(0);
    expect(screen.queryByRole('heading', { name: fed.pair_peer })).toBeNull();
    expect(screen.queryByRole('alert')).toBeNull();
    expect(document.body.textContent).not.toContain(URL_IN);
    expect(state.writes).toEqual([]);
  });
});
