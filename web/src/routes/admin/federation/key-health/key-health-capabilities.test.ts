// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// #1788 /admin/federation/key-health: the page follows the viewer's
// capabilities (ADR 0061), RENDERED against a mocked API, with the
// capability set put through the real auth store. Minting a keypair for a
// user is system.admin on the server (RotateUserFederationKeysAsAdmin,
// federation/userkeys/admin.go); the counts and tables are federation.read.
// What must hold:
//   - with federation.read only, the counts, the users missing a keypair
//     and the recent rotations are listed, and the page offers no button;
//   - with system.admin, each listed user has its Mint keypair button.

import { render, screen, within } from '@testing-library/svelte';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { auth } from '$stores/auth.svelte';

const state = vi.hoisted(() => ({ posts: [] as string[] }));

vi.mock('$stores/site.svelte', () => ({ site: { name: 'Test' } }));

vi.mock('$api/client', () => ({
  api: {
    GET: async (path: string) => {
      if (path === '/admin/federation/key-health') {
        return {
          data: {
            users_total: 12,
            users_missing_keypair: 2,
            remote_actors_missing_enc_key: 0,
            peers_missing_capabilities: 0,
            retained_keys_near_expiry: 0,
            users_missing_keypair_sample: [
              { ref: 31, username: 'missing-one', created: '2026-12-01T10:00:00Z' },
              { ref: 32, username: 'missing-two', created: '2026-12-02T10:00:00Z' },
            ],
            recent_rotations: [{ user_ref: 5, version: 2, rotated_at: '2026-12-03T10:00:00Z', rotated_by_user_ref: 5 }],
          },
        };
      }
      return { error: { error: 'unexpected ' + path } };
    },
    POST: async (path: string) => {
      state.posts.push(path);
      return { error: { error: 'unexpected' } };
    },
  },
}));

import Page from './+page.svelte';

beforeEach(() => {
  state.posts = [];
  auth.capsStatus = 'resolved';
});

afterEach(() => {
  auth.caps = [];
});

const rowOf = (username: string) => screen.getByText(username).closest('tr') as HTMLElement;

describe('/admin/federation/key-health follows the viewer capabilities (#1788)', () => {
  it('lists the health for federation.read and offers no button', async () => {
    auth.caps = ['federation.read'];
    render(Page);
    await screen.findByText('missing-one');
    expect(screen.getByText('missing-two')).toBeTruthy();
    expect(screen.getByText('12')).toBeTruthy();
    expect(screen.getByText('#5')).toBeTruthy();
    expect(screen.queryAllByRole('button')).toEqual([]);
    expect(screen.queryByText(/Each rotation here mints/)).toBeNull();
    expect(state.posts).toEqual([]);
  });

  it('offers system.admin Mint keypair for each listed user', async () => {
    auth.caps = ['system.admin'];
    render(Page);
    await screen.findByText('missing-one');
    for (const name of ['missing-one', 'missing-two']) {
      expect(within(rowOf(name)).getByRole('button', { name: 'Mint keypair' })).toBeTruthy();
    }
    expect(screen.getByText(/Each rotation here mints/)).toBeTruthy();
  });
});
