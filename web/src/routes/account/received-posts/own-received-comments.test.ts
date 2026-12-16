// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// #1608 /account/received-posts/my-comments: RENDERED-DOM assertions
// against a mocked API, with the real (reactive) auth store. The list, its
// account lifecycle (signed out, account switch, late answers), paging and
// the one-at-a-time action are OwnContributionList's, which
// own-received-likes.test.ts exercises in full through My likes; this suite
// covers what My comments adds:
//   - the Received posts list links to My comments next to My likes;
//   - the comment endpoints (GET and DELETE
//     /federation/received-post-contributions/comments), recorded_at as the
//     row's time and the comment labels;
//   - nothing of a comment or its post is rendered, even when an answer
//     carries more than the record id and recorded_at;
//   - next_cursor loads the next page of comments, and a failed page keeps
//     the rows shown;
//   - a retraction works without posts.comment and removes only that row
//     after the 204, with the local "retracted" status; a refused
//     retraction keeps the row with an error beside it, and a retry
//     retracts it.

import { fireEvent, render, screen, waitFor } from '@testing-library/svelte';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';

import { auth, type AuthUser } from '$stores/auth.svelte';

const C1 = '4d5e6f70-8192-4a3b-8c4d-5e6f70819203';
const C2 = '5e6f7081-92a3-4b4c-9d5e-6f7081920314';
const C3 = '6f708192-a3b4-4c5d-8e6f-708192031425';

function comment(id: string, recordedAt: string) {
  return { id, recorded_at: recordedAt };
}

type Answer = { data?: unknown; error?: unknown; response: { status: number } };
const ok = (data: unknown, status = 200): Answer => ({ data, error: undefined, response: { status } });
const refused = (status: number, error: string): Answer => ({ data: undefined, error: { error }, response: { status } });
const done = (): Answer => ({ data: undefined, error: undefined, response: { status: 204 } });

const state = vi.hoisted(() => ({
  list: [] as unknown[],
  listCalls: [] as { path: string; cursor: string | undefined }[],
  retract: [] as unknown[],
  retractCalls: [] as { path: string; id: string | undefined }[],
}));

vi.mock('$api/client', () => ({
  api: {
    GET: async (path: string, opts?: { params?: { query?: { cursor?: string } } }) => {
      if (path === '/federation/received-posts') {
        return { data: { items: [] }, error: undefined, response: { status: 200 } };
      }
      state.listCalls.push({ path, cursor: opts?.params?.query?.cursor });
      const next = state.list.length > 1 ? state.list.shift() : state.list[0];
      return (await next) ?? { data: { items: [] }, error: undefined, response: { status: 200 } };
    },
    DELETE: async (path: string, opts?: { params?: { path?: { id?: string } } }) => {
      state.retractCalls.push({ path, id: opts?.params?.path?.id });
      const next = await state.retract.shift();
      if (next instanceof Error) throw next;
      return next;
    },
  },
}));

vi.mock('$stores/lang.svelte', () => ({ t: (key: string) => key }));

import ReceivedPostsPage from './+page.svelte';
import MyCommentsPage from './my-comments/+page.svelte';

const LIST = '/federation/received-post-contributions/comments';
const RETRACT = '/federation/received-post-contributions/comments/{id}';
const bob = { ref: 7, username: 'bob' } as AuthUser;

function signIn(user: AuthUser | null, caps: string[] = []): void {
  auth.user = user;
  auth.caps = caps;
  auth.capsStatus = 'resolved';
  auth.ready = true;
}

function rows(container: HTMLElement): HTMLElement[] {
  return [...container.querySelectorAll<HTMLElement>('[data-testid="own-received-comment"]')];
}

const ids = (container: HTMLElement) => rows(container).map((r) => r.dataset.id);

function retractButton(container: HTMLElement, id: string): HTMLButtonElement {
  const row = rows(container).find((r) => r.dataset.id === id);
  if (!row) throw new Error(`no row ${id}`);
  return row.querySelector<HTMLButtonElement>('[data-testid="own-received-comment-withdraw"]')!;
}

beforeEach(() => {
  state.list = [];
  state.listCalls = [];
  state.retract = [];
  state.retractCalls = [];
  // No posts.comment: retracting one's own comment needs no capability.
  signIn(bob, []);
});

afterEach(() => {
  signIn(null, []);
  auth.ready = false;
});

describe('/account/received-posts links to My comments', () => {
  it('offers My comments next to My likes', async () => {
    render(ReceivedPostsPage);
    await waitFor(() => expect(screen.getByTestId('received-posts-empty')).toBeTruthy());
    const likes = screen.getByTestId('received-posts-my-likes-link');
    const comments = screen.getByTestId('received-posts-my-comments-link') as HTMLAnchorElement;
    expect(comments.getAttribute('href')).toBe('/account/received-posts/my-comments');
    expect(comments.textContent).toContain('account.received_posts.my_comments_link');
    // Side by side, in one group.
    expect(likes.parentElement).toBe(comments.parentElement);
  });
});

describe('/account/received-posts/my-comments (rendered)', () => {
  it('lists own comments from the comment endpoint by recorded_at, with nothing of a comment or its post', async () => {
    state.list = [
      ok({
        items: [
          // An answer carrying more than the contract: none of it is shown.
          { ...comment(C1, '2026-12-14T08:15:00Z'), content: 'Secret body', body: 'Secret body', author_actor_uri: 'https://studio-a.example/users/alice', title: 'Harbour', object_uri: 'https://studio-a.example/posts/1' },
          comment(C2, '2026-12-01T08:00:00Z'),
        ],
      }),
    ];
    const { container } = render(MyCommentsPage);
    await waitFor(() => expect(rows(container).length).toBe(2));
    expect(state.listCalls).toEqual([{ path: LIST, cursor: undefined }]);
    expect(ids(container)).toEqual([C1, C2]);
    const time = rows(container)[0].querySelector('time')!;
    expect(time.getAttribute('datetime')).toBe('2026-12-14T08:15:00Z');
    expect(time.textContent).toBe(new Date('2026-12-14T08:15:00Z').toLocaleString());
    expect(rows(container)[0].textContent).toContain('account.received_posts.my_comments_commented_at');
    expect(retractButton(container, C1).textContent).toContain('account.received_posts.my_comments_retract');
    for (const leaked of ['Secret body', 'studio-a.example', 'Harbour', C1]) {
      expect(container.textContent).not.toContain(leaked);
    }
    expect([...container.querySelectorAll('a')].map((a) => a.getAttribute('href'))).toEqual(['/account/received-posts']);
    // No edit or reply is offered.
    expect(container.querySelectorAll('textarea, input').length).toBe(0);
    expect(container.querySelectorAll('button').length).toBe(2);
  });

  it('shows the signed-out view with no request when nobody is signed in', async () => {
    signIn(null, []);
    render(MyCommentsPage);
    await waitFor(() => expect(screen.getByTestId('own-received-comments-signed-out')).toBeTruthy());
    expect(screen.getByTestId('own-received-comments-signed-out').textContent).toContain('account.received_posts.my_comments_signed_out');
    expect(state.listCalls.length).toBe(0);
  });

  it('says so when there is no comment to retract', async () => {
    render(MyCommentsPage);
    await waitFor(() => expect(screen.getByTestId('own-received-comments-empty')).toBeTruthy());
    expect(screen.getByTestId('own-received-comments-empty').textContent).toContain('account.received_posts.my_comments_empty');
  });

  it('loads the next page of comments after the rows shown and keeps them when a page fails', async () => {
    state.list = [
      ok({ items: [comment(C1, '2026-12-14T08:15:00Z')], next_cursor: 'c-1' }),
      refused(500, 'boom'),
      ok({ items: [comment(C2, '2026-12-01T08:00:00Z')], next_cursor: 'c-2' }),
      ok({ items: [comment(C3, '2026-11-20T08:00:00Z')] }),
    ];
    const { container } = render(MyCommentsPage);
    await waitFor(() => expect(rows(container).length).toBe(1));
    await fireEvent.click(screen.getByTestId('own-received-comments-more'));
    await waitFor(() => expect(screen.getByTestId('own-received-comments-more-error')).toBeTruthy());
    expect(screen.getByTestId('own-received-comments-more-error').textContent).toContain('account.received_posts.my_comments_more_failed');
    expect(ids(container)).toEqual([C1]);
    await fireEvent.click(screen.getByTestId('own-received-comments-more'));
    await waitFor(() => expect(ids(container)).toEqual([C1, C2]));
    await fireEvent.click(screen.getByTestId('own-received-comments-more'));
    await waitFor(() => expect(ids(container)).toEqual([C1, C2, C3]));
    expect(state.listCalls).toEqual([
      { path: LIST, cursor: undefined },
      { path: LIST, cursor: 'c-1' },
      { path: LIST, cursor: 'c-1' },
      { path: LIST, cursor: 'c-2' },
    ]);
    expect(container.querySelector('[data-testid="own-received-comments-more"]')).toBeNull();
  });

  it('retracts one own comment, without posts.comment, and removes only that row after the 204', async () => {
    state.list = [ok({ items: [comment(C1, '2026-12-14T08:15:00Z'), comment(C2, '2026-12-01T08:00:00Z')] })];
    state.retract = [done()];
    const { container } = render(MyCommentsPage);
    await waitFor(() => expect(rows(container).length).toBe(2));
    await fireEvent.click(retractButton(container, C2));
    await waitFor(() => expect(ids(container)).toEqual([C1]));
    expect(state.retractCalls).toEqual([{ path: RETRACT, id: C2 }]);
    const status = screen.getByTestId('own-received-comment-withdrawn');
    expect(status.getAttribute('role')).toBe('status');
    // The local result only: no claim that anything is sent to the other studio.
    expect(status.textContent?.trim()).toBe('account.received_posts.my_comments_retracted');
  });

  it('a refused retraction keeps the row with an error beside it, and a retry retracts it', async () => {
    state.list = [ok({ items: [comment(C1, '2026-12-14T08:15:00Z'), comment(C2, '2026-12-01T08:00:00Z')] })];
    state.retract = [refused(500, 'boom'), done()];
    const { container } = render(MyCommentsPage);
    await waitFor(() => expect(rows(container).length).toBe(2));
    await fireEvent.click(retractButton(container, C1));
    await waitFor(() => expect(screen.getByTestId('own-received-comment-error')).toBeTruthy());
    const row = rows(container).find((r) => r.dataset.id === C1)!;
    expect(row.querySelector('[data-testid="own-received-comment-error"]')?.textContent).toContain('account.received_posts.my_comments_retract_failed');
    expect(ids(container)).toEqual([C1, C2]);
    expect(retractButton(container, C1).disabled).toBe(false);
    expect(container.querySelector('[data-testid="own-received-comment-withdrawn"]')).toBeNull();
    await fireEvent.click(retractButton(container, C1));
    await waitFor(() => expect(ids(container)).toEqual([C2]));
    expect(container.querySelector('[data-testid="own-received-comment-error"]')).toBeNull();
    expect(state.retractCalls).toEqual([
      { path: RETRACT, id: C1 },
      { path: RETRACT, id: C1 },
    ]);
  });
});
