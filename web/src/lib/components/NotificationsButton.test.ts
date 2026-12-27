// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// #1608 the bell: RENDERED-DOM assertions against a mocked API, with the
// real (reactive) auth store. The received conversation notice
// (received_post_comment) carries only the local received post as its
// target, no actor and an empty payload. The bell shows its generic label,
// nothing else of it, and opening it marks it read and goes to the received
// post's own page, which decides what the account may read; the bell never
// reads the received post itself. Every other kind keeps its route.

import { fireEvent, render, screen, waitFor } from '@testing-library/svelte';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';

import { auth, type AuthUser } from '$stores/auth.svelte';

const RECEIVED = '5b1c2d3e-4f5a-4b6c-8d7e-9f0a1b2c3d4e';
const POST = '6c2d3e4f-5a6b-4c7d-9e8f-0a1b2c3d4e5f';

const state = vi.hoisted(() => ({
  calls: [] as { method: string; path: string; id?: string }[],
  items: [] as unknown[],
  gone: [] as string[],
}));

vi.mock('$api/client', () => ({
  api: {
    GET: async (path: string, opts?: { params?: { path?: { id?: string } } }) => {
      state.calls.push({ method: 'GET', path, id: opts?.params?.path?.id });
      if (path === '/account/notifications/unread-count') return { data: { count: state.items.length }, response: { status: 200 } };
      if (path === '/account/notifications') return { data: { items: state.items }, response: { status: 200 } };
      // The viewer's authorized post read, which a post notice now makes
      // before opening (notificationPostTarget): readable, for this post only.
      if (path === '/posts/{id}' && opts?.params?.path?.id === POST) {
        return { data: { id: POST }, response: { status: 200 } };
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

// A translation that is visibly the key, so the label is proven to come
// from notifications.verb_<verb> and not from the raw verb.
vi.mock('$stores/lang.svelte', () => ({ t: (key: string) => `tr:${key}` }));

import NotificationsButton from './NotificationsButton.svelte';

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
    notice('n-post', 'comment_on_my_post', 'post', POST, { post_title: 'Harbour' }),
  ];
  auth.user = { ref: 7, username: 'bob' } as AuthUser;
  auth.ready = true;
});

afterEach(() => {
  auth.user = null;
  auth.ready = false;
});

async function opened(): Promise<HTMLElement> {
  const { container } = render(NotificationsButton);
  await waitFor(() => expect(state.calls.some((c) => c.path === '/account/notifications')).toBe(true));
  await fireEvent.click(container.querySelector('button[aria-haspopup="menu"]')!);
  await waitFor(() => expect(screen.getByText('tr:notifications.verb_received_post_comment')).toBeTruthy());
  return container;
}

describe('NotificationsButton: the received conversation notice (#1608)', () => {
  it('shows only the generic label, and opening it marks it read and goes to the received post', async () => {
    await opened();
    const item = screen.getByText('tr:notifications.verb_received_post_comment').closest('button')!;
    // Nothing of the comment, the post or the studio: only the label and a time.
    expect(item.textContent).not.toContain(RECEIVED);
    expect(item.querySelector('.font-medium')?.textContent).toBe('tr:notifications.verb_received_post_comment');
    expect(item.textContent).not.toContain('·');
    await fireEvent.click(item);
    await waitFor(() => expect(state.gone).toEqual([`/account/received-posts/${RECEIVED}`]));
    expect(state.calls.filter((c) => c.method === 'POST')).toEqual([
      { method: 'POST', path: '/account/notifications/{id}/read', id: 'n-received' },
    ]);
    // The bell never reads the received post itself: its page decides access.
    expect(state.calls.some((c) => c.path.startsWith('/federation/'))).toBe(false);
  });

  it('keeps the existing route of every other kind', async () => {
    await opened();
    await fireEvent.click(screen.getByText('tr:notifications.verb_comment_on_my_post').closest('button')!);
    await waitFor(() => expect(state.gone).toEqual([`/posts/${POST}`]));
    expect(state.calls).toContainEqual({ method: 'GET', path: '/posts/{id}', id: POST });
  });
});
