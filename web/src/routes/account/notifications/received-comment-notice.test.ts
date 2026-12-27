// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// #1608 the notification inbox: RENDERED-DOM assertions against a mocked
// API. The received conversation notice (received_post_comment) carries
// only the local received post as its target, no actor and an empty
// payload. The inbox shows its generic label and nothing else of it;
// opening it marks it read and goes to /account/received-posts/{id}, the
// received post's own route, which decides what the account may read: a
// share that ended (the read answers 404) shows "not available" there and
// nothing of the post. The inbox never reads the received post. Every other
// kind keeps its route, and a comment notice still stays on the inbox.

import { fireEvent, render, screen, waitFor } from '@testing-library/svelte';
import { beforeEach, describe, expect, it, vi } from 'vitest';

import { auth, type AuthUser } from '$stores/auth.svelte';

const RECEIVED = '7e3f4a5b-6c7d-4e8f-9a0b-1c2d3e4f5a6b';
const POST = '8f4a5b6c-7d8e-4f9a-8b1c-2d3e4f5a6b7c';

const state = vi.hoisted(() => ({
  calls: [] as { method: string; path: string; id?: string }[],
  items: [] as unknown[],
  gone: [] as string[],
  page: { params: { id: '' } },
  /** When set, the post read waits for it (the supersession case). */
  postGate: null as Promise<void> | null,
}));

vi.mock('$api/client', () => ({
  api: {
    GET: async (path: string, opts?: { params?: { path?: { id?: string } } }) => {
      state.calls.push({ method: 'GET', path, id: opts?.params?.path?.id });
      if (path === '/account/notifications') return { data: { items: state.items }, response: { status: 200 } };
      if (path === '/account/notifications/unread-count') return { data: { count: 1 }, response: { status: 200 } };
      // The viewer's authorized post read, which a post notice now makes
      // before opening (notificationPostTarget): readable, for this post only.
      if (path === '/posts/{id}' && opts?.params?.path?.id === POST) {
        if (state.postGate) await state.postGate;
        return { data: { id: POST }, response: { status: 200 } };
      }
      // The received post's own read: the share ended.
      if (path.startsWith('/federation/received-posts/')) {
        return { data: undefined, error: { error: 'received post not found' }, response: { status: 404 } };
      }
      return { data: undefined, error: { error: 'unexpected' }, response: { status: 500 } };
    },
    POST: async (path: string, opts?: { params?: { path?: { id?: string } } }) => {
      state.calls.push({ method: 'POST', path, id: opts?.params?.path?.id });
      return { data: {}, response: { status: 204 } };
    },
  },
}));

vi.mock('$app/navigation', () => ({
  goto: async (href: string) => {
    state.gone.push(href);
  },
}));
vi.mock('$app/state', () => ({ page: state.page }));
vi.mock('$stores/lang.svelte', () => ({ t: (key: string) => `tr:${key}` }));

import InboxPage from './+page.svelte';
import ReceivedPostPage from '../received-posts/[id]/+page.svelte';

const notice = (id: string, verb: string, kind: string, target: string, payload: Record<string, unknown> = {}) => ({
  id,
  verb,
  target_kind: kind,
  target_id: target,
  payload,
  delivered_at: '2026-12-16T09:00:00Z',
  created_at: '2026-12-16T09:00:00Z',
});

beforeEach(() => {
  state.calls = [];
  state.gone = [];
  state.items = [
    notice('n-received', 'received_post_comment', 'received_post', RECEIVED),
    notice('n-post', 'comment_on_my_post', 'post', POST, { post_title: 'Harbour', excerpt: 'Nice.' }),
    notice('n-comment', 'reply_to_my_comment', 'comment', 'c-1', { excerpt: 'A reply.' }),
  ];
  auth.user = { ref: 7, username: 'bob' } as AuthUser;
  auth.ready = true;
});

describe('/account/notifications: the received conversation notice (#1608)', () => {
  it('shows only the generic label; opening it marks it read and goes to the received post route', async () => {
    render(InboxPage);
    const label = await screen.findByText('tr:notifications.verb_received_post_comment');
    const item = label.closest('button')!;
    expect(item.textContent).not.toContain(RECEIVED);
    expect(item.textContent).not.toContain('·');
    await fireEvent.click(item);
    await waitFor(() => expect(state.gone).toEqual([`/account/received-posts/${RECEIVED}`]));
    expect(state.calls.filter((c) => c.method === 'POST')).toEqual([
      { method: 'POST', path: '/account/notifications/{id}/read', id: 'n-received' },
    ]);
    expect(state.calls.some((c) => c.path.startsWith('/federation/'))).toBe(false);
  });

  it('keeps the routes of the other kinds: a post goes to the post, a comment stays on the inbox', async () => {
    render(InboxPage);
    await fireEvent.click((await screen.findByText('tr:notifications.verb_comment_on_my_post')).closest('button')!);
    // The post opens once its read answers readable...
    await waitFor(() => expect(state.gone).toEqual([`/posts/${POST}`]));
    expect(state.calls).toContainEqual({ method: 'GET', path: '/posts/{id}', id: POST });
    // ...and a comment notice still stays on the inbox: no further route.
    await fireEvent.click(screen.getByText('tr:notifications.verb_reply_to_my_comment').closest('button')!);
    await waitFor(() =>
      expect(state.calls.filter((c) => c.method === 'POST').length).toBe(2),
    );
    expect(state.gone).toEqual([`/posts/${POST}`]);
  });

  it('a later selection supersedes a pending post open: no stale navigation, both still marked read', async () => {
    let release!: () => void;
    state.postGate = new Promise<void>((r) => (release = r));
    try {
      render(InboxPage);
      await fireEvent.click((await screen.findByText('tr:notifications.verb_comment_on_my_post')).closest('button')!);
      // The post read is still in flight when the reader picks the comment.
      await fireEvent.click(screen.getByText('tr:notifications.verb_reply_to_my_comment').closest('button')!);
      release();
      await waitFor(() =>
        expect(state.calls.filter((c) => c.method === 'GET' && c.path === '/posts/{id}').length).toBe(1),
      );
      await new Promise((r) => setTimeout(r, 20));
      expect(state.gone).toEqual([]);
      expect(state.calls.filter((c) => c.method === 'POST').length).toBe(2);
    } finally {
      state.postGate = null;
    }
  });

  it('the received post route decides access: an ended share (404) shows "not available" and nothing of the post', async () => {
    state.page.params.id = RECEIVED;
    const { container } = render(ReceivedPostPage);
    await waitFor(() => expect(screen.getByTestId('received-post-missing')).toBeTruthy());
    expect(state.calls.filter((c) => c.path === '/federation/received-posts/{id}').map((c) => c.id)).toEqual([RECEIVED]);
    expect(container.querySelector('[data-testid="received-post"]')).toBeNull();
    expect(container.querySelector('form')).toBeNull();
  });
});
