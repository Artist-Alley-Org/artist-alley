// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// #1608 /account/received/my-likes: RENDERED-DOM assertions against a mocked
// API, with the real (reactive) auth store. The list's own lifecycle is
// OwnContributionList's, covered in full through the received-post pages;
// this suite covers what the asset page adds and must keep separate:
//   - every request goes to the asset Like contribution endpoints (the list
//     and the withdrawal of /federation/received-asset-contributions/likes),
//     never to a received-post endpoint, and nothing of the asset is looked
//     up;
//   - only the Like record id (as the row's handle, never shown) and
//     liked_at are rendered, even when an answer carries more;
//   - the list and the withdrawal work without posts.like, by the record id;
//   - the next page follows next_cursor, and a list answered late for an
//     earlier account is dropped.

import { fireEvent, render, screen, waitFor } from '@testing-library/svelte';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';

import { auth, type AuthUser } from '$stores/auth.svelte';

const L1 = '3c4d5e6f-7a8b-4c9d-8e0f-1a2b3c4d5e6f';
const L2 = '4d5e6f7a-8b9c-4d0e-9f1a-2b3c4d5e6f7a';
const L3 = '5e6f7a8b-9c0d-4e1f-8a2b-3c4d5e6f7a8b';

type Answer = { data?: unknown; error?: unknown; response: { status: number } };
const ok = (data: unknown, status = 200): Answer => ({ data, error: undefined, response: { status } });
const refused = (status: number, error: string): Answer => ({ data: undefined, error: { error }, response: { status } });
const done = (): Answer => ({ data: undefined, error: undefined, response: { status: 204 } });

const state = vi.hoisted(() => ({
  calls: [] as { method: string; path: string; id?: string; cursor?: string }[],
  // Queues of answers (a value or a promise of one); the list's last answer repeats.
  list: [] as unknown[],
  withdraw: [] as unknown[],
}));

vi.mock('$api/client', () => ({
  api: {
    GET: async (path: string, opts?: { params?: { query?: { cursor?: string } } }) => {
      state.calls.push({ method: 'GET', path, cursor: opts?.params?.query?.cursor });
      if (path === '/federation/received-asset-contributions/likes') {
        const next = state.list.length > 1 ? state.list.shift() : state.list[0];
        return (await next) ?? ok({ items: [] });
      }
      return refused(500, `unexpected GET ${path}`);
    },
    DELETE: async (path: string, opts?: { params?: { path?: { id?: string } } }) => {
      state.calls.push({ method: 'DELETE', path, id: opts?.params?.path?.id });
      return await state.withdraw.shift();
    },
  },
}));

vi.mock('$stores/lang.svelte', () => ({ t: (key: string) => key }));

import MyAssetLikesPage from './my-likes/+page.svelte';

const LIST = '/federation/received-asset-contributions/likes';
const ONE = '/federation/received-asset-contributions/likes/{id}';
const bob = { ref: 7, username: 'bob' } as AuthUser;
const carol = { ref: 8, username: 'carol' } as AuthUser;
const settle = () => new Promise((r) => setTimeout(r, 0));

function deferred(): { promise: Promise<Answer>; resolve: (a: Answer) => void } {
  let resolve!: (a: Answer) => void;
  const promise = new Promise<Answer>((r) => (resolve = r));
  return { promise, resolve };
}

function signIn(user: AuthUser | null, caps: string[] = []): void {
  auth.user = user;
  auth.caps = caps;
  auth.capsStatus = 'resolved';
  auth.ready = true;
}

const rows = (c: HTMLElement) => [...c.querySelectorAll<HTMLElement>('[data-testid="own-asset-like"]')];
const row = (c: HTMLElement, id: string) => rows(c).find((r) => r.dataset.id === id)!;

beforeEach(() => {
  state.calls = [];
  state.list = [];
  state.withdraw = [];
  // No posts.like: listing and withdrawing one's own Like need no capability.
  signIn(bob, []);
});

afterEach(() => {
  signIn(null, []);
  auth.ready = false;
  // Every request of this page is an asset Like contribution request.
  for (const c of state.calls) {
    expect(c.path.startsWith('/federation/received-asset-contributions/likes'), `${c.method} ${c.path}`).toBe(true);
  }
});

describe('/account/received/my-likes (rendered)', () => {
  it('lists own asset Likes from the asset endpoint by liked_at, with nothing of a Like or its asset', async () => {
    state.list = [
      ok({
        items: [
          { id: L1, liked_at: '2026-12-14T08:15:00Z', origin_asset_uri: 'https://studio-a.example/assets/1', recipient_uri: 'https://studio-a.example/users/alice' },
          { id: L2, liked_at: '2026-12-01T08:00:00Z' },
        ],
      }),
    ];
    const { container } = render(MyAssetLikesPage);
    await waitFor(() => expect(rows(container).length).toBe(2));
    expect(state.calls).toEqual([{ method: 'GET', path: LIST, cursor: undefined }]);
    expect(rows(container).map((r) => r.dataset.id)).toEqual([L1, L2]);
    expect(rows(container)[0].querySelector('time')!.getAttribute('datetime')).toBe('2026-12-14T08:15:00Z');
    expect(container.textContent).toContain('account.received.my_likes_intro');
    for (const leaked of ['studio-a.example', L1, L2]) expect(container.textContent).not.toContain(leaked);
    expect([...container.querySelectorAll('a')].map((a) => a.getAttribute('href'))).toEqual(['/account/received']);
  });

  it('shows the signed-out view with no request, and the asset empty hint for an account with none', async () => {
    signIn(null, []);
    const out = render(MyAssetLikesPage);
    await waitFor(() => expect(screen.getByTestId('own-asset-likes-signed-out')).toBeTruthy());
    expect(state.calls).toEqual([]);
    out.unmount();
    signIn(bob, []);
    render(MyAssetLikesPage);
    await waitFor(() => expect(screen.getByTestId('own-asset-likes-empty')).toBeTruthy());
    expect(screen.getByTestId('own-asset-likes-empty').textContent).toContain('account.received.my_likes_empty_hint');
  });

  it('withdraws one own Like without posts.like by its record id, removing only that row after the 204', async () => {
    state.list = [ok({ items: [{ id: L1, liked_at: '2026-12-14T08:15:00Z' }, { id: L2, liked_at: '2026-12-01T08:00:00Z' }] })];
    state.withdraw = [done()];
    const { container } = render(MyAssetLikesPage);
    await waitFor(() => expect(rows(container).length).toBe(2));
    await fireEvent.click(row(container, L1).querySelector('[data-testid="own-asset-like-withdraw"]')!);
    await waitFor(() => expect(screen.getByTestId('own-asset-like-withdrawn')).toBeTruthy());
    expect(screen.getByTestId('own-asset-like-withdrawn').textContent).toContain('account.received_posts.my_likes_withdrawn');
    expect(rows(container).map((r) => r.dataset.id)).toEqual([L2]);
    expect(state.calls.filter((c) => c.method === 'DELETE')).toEqual([{ method: 'DELETE', path: ONE, id: L1 }]);
  });

  it('a failed withdrawal keeps the row and says so; the next page follows next_cursor', async () => {
    state.list = [ok({ items: [{ id: L1, liked_at: '2026-12-14T08:15:00Z' }], next_cursor: 'c1' }), ok({ items: [{ id: L3, liked_at: '2026-11-01T08:00:00Z' }] })];
    state.withdraw = [refused(500, 'boom')];
    const { container } = render(MyAssetLikesPage);
    await waitFor(() => expect(rows(container).length).toBe(1));
    await fireEvent.click(row(container, L1).querySelector('[data-testid="own-asset-like-withdraw"]')!);
    await waitFor(() => expect(container.textContent).toContain('account.received_posts.my_likes_withdraw_failed'));
    expect(rows(container).map((r) => r.dataset.id)).toEqual([L1]);
    await fireEvent.click(screen.getByTestId('own-asset-likes-more'));
    await waitFor(() => expect(rows(container).map((r) => r.dataset.id)).toEqual([L1, L3]));
    expect(state.calls.filter((c) => c.method === 'GET')).toEqual([
      { method: 'GET', path: LIST, cursor: undefined },
      { method: 'GET', path: LIST, cursor: 'c1' },
    ]);
  });

  it('a list answered late for an earlier account is dropped', async () => {
    const late = deferred();
    state.list = [late.promise, ok({ items: [{ id: L2, liked_at: '2026-12-02T08:00:00Z' }] })];
    const { container } = render(MyAssetLikesPage);
    await waitFor(() => expect(state.calls.length).toBe(1));
    signIn(carol, []);
    await waitFor(() => expect(rows(container).map((r) => r.dataset.id)).toEqual([L2]));
    late.resolve(ok({ items: [{ id: L1, liked_at: '2026-12-14T08:15:00Z' }] }));
    await settle();
    expect(rows(container).map((r) => r.dataset.id)).toEqual([L2]);
  });
});
