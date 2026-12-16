// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// #1608 /account/received-posts/my-likes: RENDERED-DOM assertions against a
// mocked API, with the real (reactive) auth store. The page's list is the
// shared OwnContributionList (My comments uses it too), so this suite is also
// the full account-lifecycle, paging and one-at-a-time action coverage of
// that component; own-received-comments.test.ts covers what My comments
// adds. What must hold:
//   - the Received posts list links to My likes;
//   - each of the caller's own Likes is a row with its recorded time and a
//     labelled withdraw action, and nothing of a post (the API returns only
//     the Like record's id and liked_at; nothing here links anywhere but
//     back to the list);
//   - signed out (no session, or a 401) shows the signed-out view and no
//     list; a change of account clears the list at once, a withdrawal for
//     an account no longer signed in is not sent, and a late list or
//     withdrawal answer for the earlier account never writes;
//   - next_cursor loads the next page after the rows shown, which a failed
//     page keeps, and the action disappears once there is no cursor;
//   - a withdrawal (DELETE .../likes/{id}) works without posts.like, one at
//     a time; the row goes, and "withdrawn" shows, only after the 204, and
//     only that row; a failed withdrawal keeps the row with an error next
//     to it, and a retry then withdraws it.

import { fireEvent, render, screen, waitFor } from '@testing-library/svelte';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';

import { auth, type AuthUser } from '$stores/auth.svelte';

const L1 = '1f0e9d8c-7b6a-4954-8a3b-2c1d0e9f8a71';
const L2 = '2a3b4c5d-6e7f-4a8b-9c0d-1e2f3a4b5c62';
const L3 = '3c4d5e6f-7a8b-4c9d-8e0f-1a2b3c4d5e93';

function like(id: string, likedAt: string) {
  return { id, liked_at: likedAt };
}

type Answer = { data?: unknown; error?: unknown; response: { status: number } };
const ok = (data: unknown, status = 200): Answer => ({ data, error: undefined, response: { status } });
const refused = (status: number, error: string): Answer => ({ data: undefined, error: { error }, response: { status } });
const done = (): Answer => ({ data: undefined, error: undefined, response: { status: 204 } });

const state = vi.hoisted(() => ({
  // Queue of list GET answers (each a value or a promise); the last one repeats.
  list: [] as unknown[],
  listCalls: [] as { path: string; cursor: string | undefined }[],
  // Queue of DELETE answers (each a value, a promise, or an Error to throw).
  withdraw: [] as unknown[],
  withdrawCalls: [] as { path: string; id: string | undefined }[],
  received: [] as unknown[],
}));

vi.mock('$api/client', () => ({
  api: {
    GET: async (path: string, opts?: { params?: { query?: { cursor?: string } } }) => {
      if (path === '/federation/received-posts') {
        return state.received[0] ?? { data: { items: [] }, error: undefined, response: { status: 200 } };
      }
      state.listCalls.push({ path, cursor: opts?.params?.query?.cursor });
      const next = state.list.length > 1 ? state.list.shift() : state.list[0];
      return (await next) ?? { data: { items: [] }, error: undefined, response: { status: 200 } };
    },
    DELETE: async (path: string, opts?: { params?: { path?: { id?: string } } }) => {
      state.withdrawCalls.push({ path, id: opts?.params?.path?.id });
      const next = await state.withdraw.shift();
      if (next instanceof Error) throw next;
      return next;
    },
  },
}));

vi.mock('$stores/lang.svelte', () => ({ t: (key: string) => key }));

import ReceivedPostsPage from './+page.svelte';
import MyLikesPage from './my-likes/+page.svelte';

function deferred(): { promise: Promise<Answer>; resolve: (a: Answer) => void } {
  let resolve!: (a: Answer) => void;
  const promise = new Promise<Answer>((r) => (resolve = r));
  return { promise, resolve };
}

const settle = () => new Promise((r) => setTimeout(r, 0));
const bob = { ref: 7, username: 'bob' } as AuthUser;
const carol = { ref: 8, username: 'carol' } as AuthUser;

function signIn(user: AuthUser | null, caps: string[] = []): void {
  auth.user = user;
  auth.caps = caps;
  auth.capsStatus = 'resolved';
  auth.ready = true;
}

function rows(container: HTMLElement): HTMLElement[] {
  return [...container.querySelectorAll<HTMLElement>('[data-testid="own-received-like"]')];
}

const ids = (container: HTMLElement) => rows(container).map((r) => r.dataset.id);

function withdrawButton(container: HTMLElement, id: string): HTMLButtonElement {
  const row = rows(container).find((r) => r.dataset.id === id);
  if (!row) throw new Error(`no row ${id}`);
  return row.querySelector<HTMLButtonElement>('[data-testid="own-received-like-withdraw"]')!;
}

beforeEach(() => {
  state.list = [];
  state.listCalls = [];
  state.withdraw = [];
  state.withdrawCalls = [];
  state.received = [];
  // No posts.like: withdrawing one's own Like needs no capability.
  signIn(bob, []);
});

afterEach(() => {
  signIn(null, []);
  auth.ready = false;
});

describe('/account/received-posts links to My likes', () => {
  it('offers the My likes link on the Received posts list', async () => {
    const { container } = render(ReceivedPostsPage);
    await waitFor(() => expect(screen.getByTestId('received-posts-empty')).toBeTruthy());
    const link = screen.getByTestId('received-posts-my-likes-link') as HTMLAnchorElement;
    expect(link.getAttribute('href')).toBe('/account/received-posts/my-likes');
    expect(link.textContent).toContain('account.received_posts.my_likes_link');
    expect(container.querySelectorAll('a[href="/account/received-posts/my-likes"]').length).toBe(1);
  });
});

describe('/account/received-posts/my-likes (rendered)', () => {
  it('shows each own Like with its recorded time and a labelled withdraw action, and nothing of a post', async () => {
    state.list = [ok({ items: [like(L1, '2026-12-10T09:30:00Z'), like(L2, '2026-12-01T08:00:00Z')] })];
    const { container } = render(MyLikesPage);
    await waitFor(() => expect(rows(container).length).toBe(2));
    expect(state.listCalls).toEqual([{ path: '/federation/received-post-contributions/likes', cursor: undefined }]);
    expect(ids(container)).toEqual([L1, L2]);
    const time = rows(container)[0].querySelector('time')!;
    expect(time.getAttribute('datetime')).toBe('2026-12-10T09:30:00Z');
    expect(time.textContent).toBe(new Date('2026-12-10T09:30:00Z').toLocaleString());
    expect(rows(container)[0].textContent).toContain('account.received_posts.my_likes_liked_at');
    const button = withdrawButton(container, L1);
    expect(button.textContent).toContain('account.received_posts.unlike_submit');
    // The button is described by its row's time, so each withdraw action is distinguishable.
    const described = document.getElementById(button.getAttribute('aria-describedby') ?? '');
    expect(described?.contains(time)).toBe(true);
    // Nothing of a post or a studio: no record id shown as text, and the only link is back to the list.
    expect(container.textContent).not.toContain(L1);
    expect([...container.querySelectorAll('a')].map((a) => a.getAttribute('href'))).toEqual(['/account/received-posts']);
    expect(container.querySelector('[data-testid="own-received-likes-more"]')).toBeNull();
  });

  it('says so when there is no Like to withdraw', async () => {
    render(MyLikesPage);
    await waitFor(() => expect(screen.getByTestId('own-received-likes-empty')).toBeTruthy());
  });

  it('shows the signed-out view for no session and for a 401, with no list', async () => {
    signIn(null, []);
    const first = render(MyLikesPage);
    await waitFor(() => expect(screen.getByTestId('own-received-likes-signed-out')).toBeTruthy());
    expect(state.listCalls.length).toBe(0);
    first.unmount();
    signIn(bob, []);
    state.list = [refused(401, 'authentication required')];
    const { container } = render(MyLikesPage);
    await waitFor(() => expect(screen.getByTestId('own-received-likes-signed-out')).toBeTruthy());
    expect(container.querySelector('[data-testid="own-received-likes-list"]')).toBeNull();
  });

  it('a failed load can be tried again', async () => {
    state.list = [refused(500, 'boom'), ok({ items: [like(L1, '2026-12-10T09:30:00Z')] })];
    const { container } = render(MyLikesPage);
    await waitFor(() => expect(screen.getByTestId('own-received-likes-error')).toBeTruthy());
    await fireEvent.click(screen.getByTestId('own-received-likes-retry'));
    await waitFor(() => expect(ids(container)).toEqual([L1]));
  });

  it('a change of account clears the list at once and drops the earlier account answer', async () => {
    const first = deferred();
    state.list = [first.promise, ok({ items: [like(L3, '2026-12-12T10:00:00Z')] })];
    const { container } = render(MyLikesPage);
    await waitFor(() => expect(state.listCalls.length).toBe(1));
    signIn(carol, []);
    await waitFor(() => expect(ids(container)).toEqual([L3]));
    first.resolve(ok({ items: [like(L1, '2026-12-10T09:30:00Z')] }));
    await settle();
    expect(ids(container)).toEqual([L3]);
  });

  it('signing out clears the list at once', async () => {
    state.list = [ok({ items: [like(L1, '2026-12-10T09:30:00Z')] })];
    const { container } = render(MyLikesPage);
    await waitFor(() => expect(rows(container).length).toBe(1));
    signIn(null, []);
    await waitFor(() => expect(screen.getByTestId('own-received-likes-signed-out')).toBeTruthy());
    expect(rows(container).length).toBe(0);
  });

  it('a withdrawal for an account no longer signed in is not sent', async () => {
    state.list = [ok({ items: [like(L1, '2026-12-10T09:30:00Z')] })];
    const { container } = render(MyLikesPage);
    await waitFor(() => expect(rows(container).length).toBe(1));
    const button = withdrawButton(container, L1);
    // The account changes and the withdraw is clicked in the same synchronous turn, so no effect has run yet.
    auth.user = carol;
    await fireEvent.click(button);
    expect(state.withdrawCalls.length).toBe(0);
  });

  it('a late withdrawal answer for the earlier account never writes', async () => {
    const pending = deferred();
    state.list = [ok({ items: [like(L1, '2026-12-10T09:30:00Z')] }), ok({ items: [like(L1, '2026-12-10T09:30:00Z')] })];
    state.withdraw = [pending.promise];
    const { container } = render(MyLikesPage);
    await waitFor(() => expect(rows(container).length).toBe(1));
    await fireEvent.click(withdrawButton(container, L1));
    expect(state.withdrawCalls).toEqual([{ path: '/federation/received-post-contributions/likes/{id}', id: L1 }]);
    signIn(carol, []);
    await waitFor(() => expect(state.listCalls.length).toBe(2));
    await waitFor(() => expect(rows(container).length).toBe(1));
    pending.resolve(done());
    await settle();
    // carol's list is untouched by bob's late 204.
    expect(ids(container)).toEqual([L1]);
    expect(container.querySelector('[data-testid="own-received-like-withdrawn"]')).toBeNull();
  });

  it('loads the next page after the rows shown and keeps them when a page fails', async () => {
    state.list = [
      ok({ items: [like(L1, '2026-12-10T09:30:00Z')], next_cursor: 'cursor-1' }),
      refused(500, 'boom'),
      // The page repeats L1 (already shown); it is not shown twice.
      ok({ items: [like(L1, '2026-12-10T09:30:00Z'), like(L2, '2026-12-01T08:00:00Z')], next_cursor: 'cursor-2' }),
      ok({ items: [like(L3, '2026-11-20T08:00:00Z')] }),
    ];
    const { container } = render(MyLikesPage);
    await waitFor(() => expect(rows(container).length).toBe(1));
    await fireEvent.click(screen.getByTestId('own-received-likes-more'));
    await waitFor(() => expect(screen.getByTestId('own-received-likes-more-error')).toBeTruthy());
    expect(ids(container)).toEqual([L1]);
    await fireEvent.click(screen.getByTestId('own-received-likes-more'));
    await waitFor(() => expect(ids(container)).toEqual([L1, L2]));
    expect(container.querySelector('[data-testid="own-received-likes-more-error"]')).toBeNull();
    await fireEvent.click(screen.getByTestId('own-received-likes-more'));
    await waitFor(() => expect(ids(container)).toEqual([L1, L2, L3]));
    expect(state.listCalls.map((c) => c.cursor)).toEqual([undefined, 'cursor-1', 'cursor-1', 'cursor-2']);
    expect(container.querySelector('[data-testid="own-received-likes-more"]')).toBeNull();
  });

  it('withdraws one own Like once, without posts.like, and removes only that row after the 204', async () => {
    const pending = deferred();
    state.list = [ok({ items: [like(L1, '2026-12-10T09:30:00Z'), like(L2, '2026-12-01T08:00:00Z')] })];
    state.withdraw = [pending.promise];
    const { container } = render(MyLikesPage);
    await waitFor(() => expect(rows(container).length).toBe(2));
    await fireEvent.click(withdrawButton(container, L2));
    // Still listed while the withdrawal is on its way, and no second request.
    expect(ids(container)).toEqual([L1, L2]);
    expect(withdrawButton(container, L2).textContent).toContain('account.received_posts.like_sending');
    expect(withdrawButton(container, L1).disabled).toBe(true);
    await fireEvent.click(withdrawButton(container, L2));
    await fireEvent.click(withdrawButton(container, L1));
    expect(state.withdrawCalls).toEqual([{ path: '/federation/received-post-contributions/likes/{id}', id: L2 }]);
    expect(container.querySelector('[data-testid="own-received-like-withdrawn"]')).toBeNull();
    pending.resolve(done());
    await waitFor(() => expect(ids(container)).toEqual([L1]));
    // The local result only: no claim that anything is sent to the other studio.
    const status = screen.getByTestId('own-received-like-withdrawn');
    expect(status.getAttribute('role')).toBe('status');
    expect(status.textContent?.trim()).toBe('account.received_posts.my_likes_withdrawn');
    expect(container.textContent).not.toContain('account.received_posts.like_withdrawn');
    expect(withdrawButton(container, L1).disabled).toBe(false);
  });

  it('a failed withdrawal keeps the row with an error next to it, and a retry withdraws it', async () => {
    state.list = [ok({ items: [like(L1, '2026-12-10T09:30:00Z'), like(L2, '2026-12-01T08:00:00Z')] })];
    state.withdraw = [refused(500, 'boom'), new Error('network down'), done()];
    const { container } = render(MyLikesPage);
    await waitFor(() => expect(rows(container).length).toBe(2));
    await fireEvent.click(withdrawButton(container, L1));
    await waitFor(() => expect(screen.getByTestId('own-received-like-error')).toBeTruthy());
    const row = rows(container).find((r) => r.dataset.id === L1)!;
    expect(row.querySelector('[data-testid="own-received-like-error"]')?.textContent).toContain('account.received_posts.my_likes_withdraw_failed');
    expect(ids(container)).toEqual([L1, L2]);
    expect(withdrawButton(container, L1).disabled).toBe(false);
    expect(container.querySelector('[data-testid="own-received-like-withdrawn"]')).toBeNull();
    // A thrown request is the same actionable failure.
    await fireEvent.click(withdrawButton(container, L1));
    await waitFor(() => expect(state.withdrawCalls.length).toBe(2));
    await waitFor(() => expect(withdrawButton(container, L1).disabled).toBe(false));
    expect(screen.getByTestId('own-received-like-error')).toBeTruthy();
    expect(ids(container)).toEqual([L1, L2]);
    await fireEvent.click(withdrawButton(container, L1));
    await waitFor(() => expect(ids(container)).toEqual([L2]));
    expect(container.querySelector('[data-testid="own-received-like-error"]')).toBeNull();
    expect(state.withdrawCalls.map((c) => c.id)).toEqual([L1, L1, L1]);
  });

  it('a 401 on a withdrawal shows the signed-out view with nothing of the list', async () => {
    state.list = [ok({ items: [like(L1, '2026-12-10T09:30:00Z')] })];
    state.withdraw = [refused(401, 'authentication required')];
    const { container } = render(MyLikesPage);
    await waitFor(() => expect(rows(container).length).toBe(1));
    await fireEvent.click(withdrawButton(container, L1));
    await waitFor(() => expect(screen.getByTestId('own-received-likes-signed-out')).toBeTruthy());
    expect(rows(container).length).toBe(0);
  });
});
