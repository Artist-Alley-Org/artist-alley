// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// #1788 /admin/federation/directories: the page follows the viewer's
// capabilities (ADR 0061), RENDERED against a mocked API, with the
// capability set put through the real auth store. Server rules
// (federation/directory/admin.go): the list and a directory's entries are
// federation.read; subscribe, unsubscribe, poll and both publish steps are
// system.admin, and pairing with an entry is the system.admin handshake.
// What must hold:
//   - with federation.read only, the directories and a browsed
//     directory's entries are listed, a listed directory's publish state
//     is shown as text, and the only button offered is Browse (a read);
//   - with system.admin, Subscribe, the suggested directory, Poll now,
//     the publish control, Unsubscribe and Pair are all there.

import { fireEvent, render, screen, waitFor, within } from '@testing-library/svelte';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { auth } from '$stores/auth.svelte';
import en from '$lib/i18n/en.json';

const fed = en.admin.federation;
const LISTED = '11111111-2222-4333-8444-555555555555';
const PLAIN = '22222222-2222-4333-8444-555555555555';

const state = vi.hoisted(() => ({ calls: [] as string[] }));

const directory = (id: string, name: string, publish: string) => ({
  id,
  directory_url: `https://${name.toLowerCase()}.example`,
  operator_name: name,
  operator_public_key: 'pem',
  operator_fingerprint: `fp-${name.toLowerCase()}`,
  enabled: true,
  last_polled_at: null,
  last_poll_status: 'never_polled',
  last_poll_error: '',
  poll_interval_seconds: 300,
  notes: '',
  subscribed_at: '2026-12-09T10:00:00Z',
  subscribed_by_user_ref: 1,
  publish_status: publish,
});

vi.mock('$stores/site.svelte', () => ({ site: { name: 'Test' } }));

vi.mock('$api/client', () => ({
  api: {
    GET: vi.fn(async (path: string) => {
      state.calls.push(`GET ${path}`);
      if (path === '/admin/federation/directories') {
        return {
          data: {
            items: [directory(LISTED, 'Alpha', 'listed'), directory(PLAIN, 'Beta', 'not_published')],
            // The server names a suggestion to system.admin only; the page
            // must not offer it to anyone else even if one arrives.
            suggested_directory_url: 'https://suggested.example',
          },
          error: undefined,
          response: { status: 200 },
        };
      }
      if (path === '/admin/federation/directories/{id}/entries') {
        return {
          data: {
            items: [
              {
                id: 'e1',
                directory_id: LISTED,
                instance_url: 'https://listed-peer.example',
                display_name: 'Listed peer',
                instance_public_key: 'k',
                fingerprint: 'fp-entry',
                verified_at: '2026-12-09T10:00:00Z',
                verified_via: 'dns',
                cached_at: '2026-12-09T10:00:00Z',
              },
            ],
          },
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
    DELETE: vi.fn(async (path: string) => {
      state.calls.push(`DELETE ${path}`);
      return { data: undefined, error: undefined, response: { status: 204 } };
    }),
  },
}));

import DirectoriesPage from './+page.svelte';

beforeEach(() => {
  state.calls = [];
  auth.capsStatus = 'resolved';
});

afterEach(() => {
  auth.caps = [];
});

const itemOf = (name: string) => screen.getByText(name).closest('li') as HTMLElement;

// Render, wait for the list, and browse the listed directory's entries.
async function browse(): Promise<void> {
  render(DirectoriesPage);
  await screen.findByText('Alpha');
  await fireEvent.click(within(itemOf('Alpha')).getByRole('button', { name: fed.dir_browse }));
  await screen.findByText('Listed peer');
}

describe('/admin/federation/directories follows the viewer capabilities (#1788)', () => {
  it('lists directories and entries for federation.read and offers no write control', async () => {
    auth.caps = ['federation.read'];
    await browse();

    expect(screen.getByText('Beta')).toBeTruthy();
    expect(screen.getByText('fp-entry', { exact: false })).toBeTruthy();
    // The publish state is data, shown as text where there is one.
    expect(within(itemOf('Alpha')).getByTestId('dir-publish-state').textContent).toBe(fed.dir_publish_listed_label);
    expect(within(itemOf('Beta')).queryByTestId('dir-publish-state')).toBeNull();

    // Browse is a read and the only button on the page.
    const buttons = screen.getAllByRole('button');
    expect(buttons.map((b) => b.textContent?.trim())).toEqual([fed.dir_browse, fed.dir_browse]);
    expect(screen.queryByText(fed.dir_suggested_title)).toBeNull();
    expect(document.querySelectorAll('form, input, select, textarea')).toHaveLength(0);
    expect(state.calls.filter((c) => !c.startsWith('GET '))).toEqual([]);
  });

  it('offers every control to system.admin', async () => {
    auth.caps = ['system.admin'];
    await browse();

    expect(screen.getByRole('button', { name: fed.dir_subscribe })).toBeTruthy();
    expect(screen.getByText(fed.dir_suggested_title)).toBeTruthy();
    expect(screen.getByRole('button', { name: fed.dir_subscribe_submit })).toBeTruthy();
    for (const name of ['Alpha', 'Beta']) {
      const item = within(itemOf(name));
      expect(item.getByRole('button', { name: fed.dir_poll_now })).toBeTruthy();
      expect(item.getByRole('button', { name: fed.dir_unsubscribe })).toBeTruthy();
      expect(item.queryByTestId('dir-publish-state')).toBeNull();
    }
    expect(within(itemOf('Alpha')).getByRole('button', { name: fed.dir_publish_listed_label })).toBeTruthy();
    expect(within(itemOf('Beta')).getByRole('button', { name: fed.dir_publish_here })).toBeTruthy();
    expect(within(itemOf('Listed peer')).getByRole('button', { name: fed.dir_pair_with })).toBeTruthy();
  });
});
