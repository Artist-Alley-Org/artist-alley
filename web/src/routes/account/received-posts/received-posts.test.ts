// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// #1608 /account/received-posts and /account/received-posts/[id]:
// RENDERED-DOM assertions against a mocked API, with the real (reactive)
// auth store. What must hold on the page:
//   - the list links each received post to its LOCAL detail route, and
//     the sending studio's text is rendered as plain text, never markup;
//   - an unreadable post (404, the answer for a revoked or expired share
//     too) renders "not available" and nothing of the post;
//   - a view-only share shows the post without its conversation, and no
//     comment form;
//   - the form is offered only to a signed-in account holding
//     posts.comment, on a post whose conversation is visible and which
//     takes comments;
//   - one submission at a time, to the post's own endpoint, with the
//     trimmed text; a 201 shows "recorded" without claiming delivery and
//     without adding the comment to the conversation shown;
//   - refusals fail closed: 404 and 401 clear the post, the conversation
//     and the draft at once (401 shows the signed-out view, with no read
//     again); 403 withholds the shown conversation at once and closes the
//     form, and only a successful recheck shows the conversation it
//     authorises (a failed, view-only, 404 or 401 recheck never brings the
//     old one back); 409 closes the form with the comments-off notice and
//     reads nothing; "Check again" (the user's own retry) reopens it;
//   - a change of id or of signed-in account clears what was shown at
//     once, a submit for an account no longer signed in is not sent even
//     before any effect runs, and a late read or a late submission result
//     for the earlier id or account never writes;
//   - with a visible conversation, the sharing studio's conversation Like
//     count (conversation_like_count) is shown in the conversation section,
//     zero included, as a number with no actor; a view-only answer shows no
//     count even if it carries the field;
//   - the caller's own Like state is read from GET .../like after the post
//     and shown without any count, apart from the studio's count, which the
//     caller's Like never changes; "Like" (POST .../like) needs posts.like
//     and works on a view-only post; a recorded Like can be withdrawn
//     (DELETE .../like) without posts.like; the new state shows only after
//     the 204, one action at a time; 404 and 401 clear the post, 403 closes
//     the Like action and reads the state again; a change of id or account
//     drops a late Like result or state;
//   - while the form is open, each comment shown offers Reply, which selects
//     it (read-only, with Cancel reply) and moves focus to the composer; the
//     reply is sent once with in_reply_to its exact Create id, and a
//     top-level comment never carries in_reply_to; Cancel reply drops the
//     reply text and returns focus; no Reply without posts.comment, on a
//     view-only post, with comments off or after a refusal until "Check
//     again"; a reply 404 withholds the conversation and reads the post
//     again (fresh post with a gone-parent notice, or cleared, or kept
//     withheld); a loss of capability, a change of account or post drops
//     the reply and its late answer, never sending it top-level.

import { fireEvent, render, screen, waitFor } from '@testing-library/svelte';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';

import { auth, type AuthUser } from '$stores/auth.svelte';

const ID = '7d6f1c2a-3b4e-4f5a-8b9c-0d1e2f3a4b5c';
const ID2 = '0a1b2c3d-4e5f-4a6b-8c7d-9e0f1a2b3c4d';
const PEER = '11111111-2222-4333-8444-555555555555';

function post(id: string, title: string, extra: Record<string, unknown> = {}) {
  return {
    id,
    peer_id: PEER,
    object_uri: `https://studio-a.example/posts/${id}`,
    author_actor_uri: 'https://studio-a.example/users/alice',
    title,
    description: 'Lighting pass.',
    comments_enabled: true,
    published_at: '2026-11-20T10:00:00Z',
    updated_at: '2026-11-20T11:00:00Z',
    ...extra,
  };
}

function detailOf(id: string, title: string, extra: Record<string, unknown> = {}, postExtra: Record<string, unknown> = {}) {
  return {
    post: post(id, title, postExtra),
    conversation_visible: true,
    comments: [
      {
        activity_uri: 'https://studio-a.example/activities/c1',
        actor_uri: 'https://studio-a.example/users/carol',
        content: 'Nice <b>light</b>',
        published_at: '2026-11-20T12:00:00Z',
      },
      {
        activity_uri: 'https://studio-a.example/activities/c2',
        actor_uri: 'https://studio-a.example/users/alice',
        content: 'Thanks!',
        in_reply_to: 'https://studio-a.example/activities/c1',
        published_at: '2026-11-20T12:05:00Z',
      },
    ],
    ...extra,
  };
}

type Answer = { data?: unknown; error?: unknown; response: { status: number } };
const ok = (data: unknown, status = 200): Answer => ({ data, error: undefined, response: { status } });
const refused = (status: number, error: string): Answer => ({ data: undefined, error: { error }, response: { status } });
const gone = (): Answer => refused(404, 'received post not found');

const state = vi.hoisted(() => ({
  // The list GET's answer (or a promise of it), per call when a queue is set.
  list: [] as (unknown | Promise<unknown>)[],
  listAsked: 0,
  // id -> queue of detail answers (each a value or a promise); the last one repeats.
  detail: new Map<string, unknown[]>(),
  detailAsked: [] as string[],
  // Queue of POST answers; each POST takes the next.
  post: [] as unknown[],
  posted: [] as { path: string; id: string | undefined; body: unknown }[],
  // id -> queue of GET .../like answers; none means {liked: false}.
  like: new Map<string, unknown[]>(),
  likeAsked: [] as string[],
  // Queue of POST and DELETE .../like answers, and the calls made.
  likeAnswers: [] as unknown[],
  likeCalls: [] as { method: string; path: string; id: string | undefined }[],
  page: { params: { id: '7d6f1c2a-3b4e-4f5a-8b9c-0d1e2f3a4b5c' }, url: new URL('http://x/account/received-posts') },
}));

vi.mock('$api/client', () => ({
  api: {
    GET: async (path: string, opts?: { params?: { path?: { id?: string } } }) => {
      if (path === '/federation/received-posts/{id}/like') {
        const id = opts?.params?.path?.id ?? '';
        state.likeAsked.push(id);
        const q = state.like.get(id);
        if (!q || q.length === 0) return { data: { liked: false }, error: undefined, response: { status: 200 } };
        return await (q.length > 1 ? q.shift() : q[0]);
      }
      if (path === '/federation/received-posts') {
        state.listAsked++;
        const next = state.list.length > 1 ? state.list.shift() : state.list[0];
        return (await next) ?? { data: { items: [] }, error: undefined, response: { status: 200 } };
      }
      const id = opts?.params?.path?.id ?? '';
      state.detailAsked.push(id);
      const q = state.detail.get(id);
      if (!q || q.length === 0) return gone();
      const next = q.length > 1 ? q.shift() : q[0];
      return await next;
    },
    POST: async (path: string, opts?: { params?: { path?: { id?: string } }; body?: unknown }) => {
      if (path === '/federation/received-posts/{id}/like') {
        state.likeCalls.push({ method: 'POST', path, id: opts?.params?.path?.id });
        return await state.likeAnswers.shift();
      }
      state.posted.push({ path, id: opts?.params?.path?.id, body: opts?.body });
      return await state.post.shift();
    },
    DELETE: async (path: string, opts?: { params?: { path?: { id?: string } } }) => {
      state.likeCalls.push({ method: 'DELETE', path, id: opts?.params?.path?.id });
      return await state.likeAnswers.shift();
    },
  },
}));

vi.mock('$app/state', () => ({ page: state.page }));
vi.mock('$stores/lang.svelte', () => ({ t: (key: string) => key }));

import ListPage from './+page.svelte';
import DetailPage from './[id]/+page.svelte';
import ReceivedPostView from './ReceivedPostView.svelte';

function deferred(): { promise: Promise<Answer>; resolve: (a: Answer) => void } {
  let resolve!: (a: Answer) => void;
  const promise = new Promise<Answer>((r) => (resolve = r));
  return { promise, resolve };
}

const settle = () => new Promise((r) => setTimeout(r, 0));
const bob = { ref: 7, username: 'bob' } as AuthUser;
const carol = { ref: 8, username: 'carol' } as AuthUser;

function signIn(user: AuthUser | null, caps: string[] = ['posts.comment']): void {
  auth.user = user;
  auth.caps = caps;
  auth.capsStatus = 'resolved';
  auth.ready = true;
}

beforeEach(() => {
  state.list = [];
  state.listAsked = 0;
  state.detail = new Map();
  state.detailAsked = [];
  state.post = [];
  state.posted = [];
  state.like = new Map();
  state.likeAsked = [];
  state.likeAnswers = [];
  state.likeCalls = [];
  state.page.params = { id: ID };
  signIn(bob);
});

afterEach(() => {
  signIn(null, []);
  auth.ready = false;
});

describe('/account/received-posts (rendered)', () => {
  it('links each received post to its local detail and renders the sender text as plain text', async () => {
    state.list = [ok({ items: [post(ID, '<img src=x onerror=alert(1)>Harbour'), post(ID2, '')] })];
    const { container } = render(ListPage);
    await waitFor(() => expect(container.querySelectorAll('[data-testid="received-post-item"]').length).toBe(2));
    const links = [...container.querySelectorAll<HTMLAnchorElement>('[data-testid="received-post-item"]')];
    expect(links.map((a) => a.getAttribute('href'))).toEqual([`/account/received-posts/${ID}`, `/account/received-posts/${ID2}`]);
    expect(container.querySelector('img')).toBeNull();
    expect(links[0].textContent).toContain('<img src=x onerror=alert(1)>Harbour');
    expect(links[0].textContent).toContain('https://studio-a.example/users/alice');
    expect(links[1].textContent).toContain('account.received_posts.untitled');
    // Nothing on the list links to the sending studio.
    expect([...container.querySelectorAll('a')].some((a) => (a.getAttribute('href') ?? '').includes('studio-a.example'))).toBe(false);
  });

  it('says so when nothing was shared', async () => {
    render(ListPage);
    await waitFor(() => expect(screen.getByTestId('received-posts-empty')).toBeTruthy());
  });

  it('shows the signed-out state for a 401 and for no session, with no list', async () => {
    state.list = [refused(401, 'authentication required')];
    const { container, unmount } = render(ListPage);
    await waitFor(() => expect(screen.getByTestId('received-posts-signed-out')).toBeTruthy());
    expect(container.querySelector('[data-testid="received-posts-list"]')).toBeNull();
    unmount();
    signIn(null, []);
    state.listAsked = 0;
    render(ListPage);
    await waitFor(() => expect(screen.getByTestId('received-posts-signed-out')).toBeTruthy());
    expect(state.listAsked).toBe(0);
  });

  it('a change of account clears the list at once and drops the earlier account answer', async () => {
    const first = deferred();
    state.list = [first.promise, ok({ items: [post(ID2, 'For carol')] })];
    const { container } = render(ListPage);
    await waitFor(() => expect(state.listAsked).toBe(1));
    signIn(carol);
    await waitFor(() => expect(state.listAsked).toBe(2));
    await waitFor(() => expect(container.textContent).toContain('For carol'));
    first.resolve(ok({ items: [post(ID, 'For bob')] }));
    await settle();
    expect(container.textContent).not.toContain('For bob');
    expect(container.querySelectorAll('[data-testid="received-post-item"]').length).toBe(1);
  });
});

describe('/account/received-posts/[id] (rendered)', () => {
  it('the route page renders the view for the route id with a link back to the list', async () => {
    state.detail.set(ID, [ok(detailOf(ID, 'Harbour at dusk'))]);
    const { container } = render(DetailPage);
    await waitFor(() => expect(screen.getByTestId('received-post-title').textContent).toContain('Harbour at dusk'));
    expect(state.detailAsked).toEqual([ID]);
    expect(container.querySelector('a[href="/account/received-posts"]')).not.toBeNull();
  });

  it('shows the post and its visible conversation as plain text, with the comment form', async () => {
    state.detail.set(ID, [ok(detailOf(ID, 'Harbour at dusk'))]);
    const { container } = render(ReceivedPostView, { props: { id: ID } });
    await waitFor(() => expect(screen.getByTestId('received-post-title')).toBeTruthy());
    expect(screen.getByTestId('received-post-description').textContent).toBe('Lighting pass.');
    expect(screen.getByTestId('received-post-author').textContent).toBe('https://studio-a.example/users/alice');
    expect(screen.getByTestId('received-post-source').textContent).toBe(`https://studio-a.example/posts/${ID}`);
    const comments = container.querySelectorAll('[data-testid="received-post-comment"]');
    expect(comments.length).toBe(2);
    expect(container.querySelector('b')).toBeNull();
    expect(comments[0].textContent).toContain('Nice <b>light</b>');
    expect(comments[1].getAttribute('data-reply')).toBe('true');
    expect(screen.getByTestId('received-post-comment-form')).toBeTruthy();
    // No link to the sending studio, and no edit or delete action: the local
    // Report (#73), one Reply per comment and the submit; no Like action
    // either, for an account without posts.like and no Like.
    expect([...container.querySelectorAll('a')].length).toBe(0);
    expect([...container.querySelectorAll('button')].map((b) => b.getAttribute('data-testid'))).toEqual([
      'federation-report-open',
      'received-post-reply',
      'received-post-reply',
      'received-post-comment-submit',
    ]);
  });

  it('an unreadable post (revoked, expired or unknown: 404) renders "not available" and nothing of it', async () => {
    const { container } = render(ReceivedPostView, { props: { id: ID } });
    await waitFor(() => expect(screen.getByTestId('received-post-missing')).toBeTruthy());
    expect(container.querySelector('[data-testid="received-post"]')).toBeNull();
    expect(container.querySelector('form')).toBeNull();
    expect(container.querySelector('[data-testid="federation-report-open"]')).toBeNull();
  });

  // #73: Report is part of the authorized detail only.
  it('offers Report only inside a readable post: not while loading, signed out or missing', async () => {
    const first = deferred();
    state.detail.set(ID, [first.promise]);
    const { container, unmount } = render(ReceivedPostView, { props: { id: ID } });
    await settle();
    expect(screen.getByTestId('received-post-loading')).toBeTruthy();
    expect(container.querySelector('[data-testid="federation-report-open"]')).toBeNull();
    first.resolve(ok(detailOf(ID, 'Harbour at dusk', { conversation_visible: false, comments: [] })));
    await waitFor(() => expect(screen.getByTestId('federation-report-open')).toBeTruthy());
    unmount();
    state.detail.set(ID, [refused(401, 'authentication required')]);
    const out = render(ReceivedPostView, { props: { id: ID } });
    await waitFor(() => expect(screen.getByTestId('received-post-signed-out')).toBeTruthy());
    expect(out.container.querySelector('[data-testid="federation-report-open"]')).toBeNull();
  });

  it('a report answered after a navigation is not shown for the next post', async () => {
    state.detail.set(ID, [ok(detailOf(ID, 'First post'))]);
    state.detail.set(ID2, [ok(detailOf(ID2, 'Second post'))]);
    const answer = deferred();
    state.post = [answer.promise];
    const { container, rerender } = render(ReceivedPostView, { props: { id: ID } });
    await waitFor(() => expect(screen.getByTestId('federation-report-open')).toBeTruthy());
    await fireEvent.click(screen.getByTestId('federation-report-open'));
    await fireEvent.change(await screen.findByTestId('federation-report-category-spam'));
    await fireEvent.click(screen.getByTestId('federation-report-send'));
    await settle();
    expect(state.posted).toEqual([{ path: '/federation/received-posts/{id}/report', id: ID, body: { category: 'spam' } }]);
    await rerender({ id: ID2 });
    await waitFor(() => expect(screen.getByTestId('received-post-title').textContent).toContain('Second post'));
    answer.resolve(ok({ id: 'r-1', state: 'open' }));
    await settle();
    expect(document.querySelector('[data-testid="federation-report-sent"]')).toBeNull();
    expect(document.querySelector('[data-testid="federation-report-error"]')).toBeNull();
    expect(container.querySelector('[data-testid="federation-report-open"]')).toBeTruthy();
  });

  it('a view-only share shows the post without its conversation and without a form', async () => {
    state.detail.set(ID, [ok(detailOf(ID, 'Harbour at dusk', { conversation_visible: false, comments: [] }))]);
    const { container } = render(ReceivedPostView, { props: { id: ID } });
    await waitFor(() => expect(screen.getByTestId('received-post-conversation-hidden')).toBeTruthy());
    expect(screen.getByTestId('received-post-title').textContent).toContain('Harbour at dusk');
    expect(container.querySelector('[data-testid="received-post-comments"]')).toBeNull();
    expect(container.querySelector('form')).toBeNull();
    expect(container.querySelector('[data-testid="received-post-commenting"]')).toBeNull();
  });

  it('a post that takes no comments shows its conversation and says comments are off, with no form', async () => {
    state.detail.set(ID, [ok(detailOf(ID, 'Harbour at dusk', {}, { comments_enabled: false }))]);
    const { container } = render(ReceivedPostView, { props: { id: ID } });
    await waitFor(() => expect(screen.getByTestId('received-post-comments-off')).toBeTruthy());
    expect(container.querySelectorAll('[data-testid="received-post-comment"]').length).toBe(2);
    expect(container.querySelector('form')).toBeNull();
  });

  it('an account without posts.comment (or with rights unknown) gets no form', async () => {
    signIn(bob, []);
    state.detail.set(ID, [ok(detailOf(ID, 'Harbour at dusk'))]);
    const { container, unmount } = render(ReceivedPostView, { props: { id: ID } });
    await waitFor(() => expect(screen.getByTestId('received-post-no-permission')).toBeTruthy());
    expect(container.querySelector('form')).toBeNull();
    unmount();
    signIn(bob, ['posts.comment']);
    auth.capsStatus = 'unavailable';
    const second = render(ReceivedPostView, { props: { id: ID } });
    await waitFor(() => expect(second.container.querySelector('[data-testid="received-post-no-permission"]')).not.toBeNull());
    expect(second.container.querySelector('form')).toBeNull();
  });

  it('submits once, to the post endpoint, with the trimmed text, and shows "recorded" without adding the comment', async () => {
    state.detail.set(ID, [ok(detailOf(ID, 'Harbour at dusk'))]);
    const answer = deferred();
    state.post = [answer.promise];
    const { container } = render(ReceivedPostView, { props: { id: ID } });
    await waitFor(() => expect(screen.getByTestId('received-post-comment-form')).toBeTruthy());
    const box = screen.getByTestId('received-post-comment-body') as HTMLTextAreaElement;
    const button = screen.getByTestId('received-post-comment-submit') as HTMLButtonElement;
    expect(button.disabled).toBe(true);
    await fireEvent.input(box, { target: { value: '  Lovely harbour.  ' } });
    expect(button.disabled).toBe(false);
    const form = screen.getByTestId('received-post-comment-form') as HTMLFormElement;
    await fireEvent.submit(form);
    await fireEvent.submit(form);
    await settle();
    expect(state.posted).toEqual([{ path: '/federation/received-posts/{id}/comments', id: ID, body: { body: 'Lovely harbour.' } }]);
    expect(button.disabled).toBe(true);
    expect(form.getAttribute('aria-busy')).toBe('true');
    answer.resolve(ok({ received_post_id: ID, activity_uri: 'https://b.example/activities/x', content: 'Lovely harbour.' }, 201));
    await waitFor(() => expect(screen.getByTestId('received-post-comment-recorded')).toBeTruthy());
    expect(screen.getByTestId('received-post-comment-recorded').getAttribute('role')).toBe('status');
    expect(container.querySelectorAll('[data-testid="received-post-comment"]').length).toBe(2);
    expect(container.textContent).not.toContain('Lovely harbour.');
    expect((screen.getByTestId('received-post-comment-body') as HTMLTextAreaElement).value).toBe('');
    expect(state.posted.length).toBe(1);
  });

  it('a 404 on submit clears the post, the conversation and the draft', async () => {
    state.detail.set(ID, [ok(detailOf(ID, 'Harbour at dusk'))]);
    state.post = [gone()];
    const { container } = render(ReceivedPostView, { props: { id: ID } });
    await waitFor(() => expect(screen.getByTestId('received-post-comment-form')).toBeTruthy());
    await fireEvent.input(screen.getByTestId('received-post-comment-body'), { target: { value: 'hello' } });
    await fireEvent.submit(screen.getByTestId('received-post-comment-form'));
    await waitFor(() => expect(screen.getByTestId('received-post-missing')).toBeTruthy());
    expect(container.textContent).not.toContain('Harbour at dusk');
    expect(container.textContent).not.toContain('Nice <b>light</b>');
    expect(container.querySelector('textarea')).toBeNull();
  });

  it('a 401 on submit removes the post, the conversation and the draft at once and reads nothing again', async () => {
    state.detail.set(ID, [ok(detailOf(ID, 'Harbour at dusk'))]);
    state.post = [refused(401, 'authentication required')];
    const { container } = render(ReceivedPostView, { props: { id: ID } });
    await waitFor(() => expect(screen.getByTestId('received-post-comment-form')).toBeTruthy());
    await fireEvent.input(screen.getByTestId('received-post-comment-body'), { target: { value: 'hello' } });
    await fireEvent.submit(screen.getByTestId('received-post-comment-form'));
    await waitFor(() => expect(screen.getByTestId('received-post-signed-out')).toBeTruthy());
    expect(container.querySelector('[data-testid="received-post"]')).toBeNull();
    expect(container.querySelector('[data-testid="received-post-conversation"]')).toBeNull();
    expect(container.querySelector('[data-testid="received-post-commenting"]')).toBeNull();
    expect(container.querySelector('textarea')).toBeNull();
    expect(container.textContent).not.toContain('Harbour at dusk');
    expect(container.textContent).not.toContain('Nice <b>light</b>');
    await settle();
    expect(state.detailAsked).toEqual([ID]);
    expect(state.posted.length).toBe(1);
  });

  /** Render the post with its form, type, submit, and wait for the refusal panel. */
  async function refuseWith(answer: Answer, recheck: unknown[]): Promise<HTMLElement> {
    state.detail.set(ID, [ok(detailOf(ID, 'Harbour at dusk')), ...recheck]);
    state.post = [answer];
    const { container } = render(ReceivedPostView, { props: { id: ID } });
    await waitFor(() => expect(screen.getByTestId('received-post-comment-form')).toBeTruthy());
    await fireEvent.input(screen.getByTestId('received-post-comment-body'), { target: { value: 'hello' } });
    await fireEvent.submit(screen.getByTestId('received-post-comment-form'));
    await waitFor(() => expect(container.querySelector('[data-testid="received-post-comment-refused"]')).not.toBeNull());
    return container;
  }
  const comments = (c: HTMLElement) => c.querySelectorAll('[data-testid="received-post-comment"]').length;

  it('a 403 withholds the shown conversation at once, while the recheck is pending', async () => {
    const recheck = deferred();
    const c = await refuseWith(refused(403, 'commenting on this received post is not allowed'), [recheck.promise]);
    expect(screen.getByTestId('received-post-comment-refused').getAttribute('data-reason')).toBe('forbidden');
    expect(comments(c)).toBe(0);
    expect(c.textContent).not.toContain('Nice <b>light</b>');
    expect(screen.getByTestId('received-post-conversation-withheld')).toBeTruthy();
    expect(c.querySelector('form')).toBeNull();
    await waitFor(() => expect(state.detailAsked).toEqual([ID, ID]));
    expect(comments(c)).toBe(0);
    // Only the authorised answer shows a conversation again, and the form stays closed until the user asks.
    recheck.resolve(ok(detailOf(ID, 'Harbour at dusk')));
    await waitFor(() => expect(comments(c)).toBe(2));
    expect(c.querySelector('[data-testid="received-post-conversation-withheld"]')).toBeNull();
    expect(c.querySelector('form')).toBeNull();
  });

  it('a 403 whose recheck fails keeps the conversation withheld and the form closed', async () => {
    const c = await refuseWith(refused(403, 'commenting on this received post is not allowed'), [refused(500, 'boom')]);
    await waitFor(() => expect(state.detailAsked).toEqual([ID, ID]));
    await settle();
    expect(comments(c)).toBe(0);
    expect(c.textContent).not.toContain('Nice <b>light</b>');
    expect(screen.getByTestId('received-post-conversation-withheld')).toBeTruthy();
    expect(c.querySelector('form')).toBeNull();
    expect(screen.getByTestId('received-post-check-again')).toBeTruthy();
  });

  it('a 403 whose recheck answers view-only shows no conversation and no form', async () => {
    const c = await refuseWith(refused(403, 'commenting on this received post is not allowed'), [
      ok(detailOf(ID, 'Harbour at dusk', { conversation_visible: false, comments: [] })),
    ]);
    await waitFor(() => expect(screen.getByTestId('received-post-conversation-hidden')).toBeTruthy());
    expect(comments(c)).toBe(0);
    expect(c.querySelector('form')).toBeNull();
    expect(screen.getByTestId('received-post-comment-refused').getAttribute('data-reason')).toBe('forbidden');
  });

  it.each([
    [404, 'received-post-missing'],
    [401, 'received-post-signed-out'],
  ])('a 403 whose recheck answers %i clears the post', async (status, testid) => {
    const c = await refuseWith(refused(403, 'commenting on this received post is not allowed'), [refused(status, 'no')]);
    await waitFor(() => expect(screen.getByTestId(testid)).toBeTruthy());
    expect(c.querySelector('[data-testid="received-post"]')).toBeNull();
    expect(c.textContent).not.toContain('Nice <b>light</b>');
    expect(c.querySelector('textarea')).toBeNull();
  });

  it('after a 403, "Check again" reads afresh, reopens the form, and a comment is recorded', async () => {
    const c = await refuseWith(refused(403, 'commenting on this received post is not allowed'), [ok(detailOf(ID, 'Harbour at dusk'))]);
    await waitFor(() => expect(comments(c)).toBe(2));
    state.post = [ok({ received_post_id: ID, activity_uri: 'https://b.example/activities/y', content: 'again' }, 201)];
    await fireEvent.click(screen.getByTestId('received-post-check-again'));
    await waitFor(() => expect(screen.getByTestId('received-post-comment-form')).toBeTruthy());
    expect(state.detailAsked).toEqual([ID, ID, ID]);
    await fireEvent.input(screen.getByTestId('received-post-comment-body'), { target: { value: ' again ' } });
    await fireEvent.submit(screen.getByTestId('received-post-comment-form'));
    await waitFor(() => expect(screen.getByTestId('received-post-comment-recorded')).toBeTruthy());
    expect(state.posted.map((p) => p.body)).toEqual([{ body: 'hello' }, { body: 'again' }]);
  });

  it('a 409 keeps the conversation, closes the form with the comments-off notice, and reads nothing again', async () => {
    const c = await refuseWith(refused(409, 'comments_disabled'), []);
    expect(screen.getByTestId('received-post-comment-refused').getAttribute('data-reason')).toBe('disabled');
    expect(comments(c)).toBe(2);
    expect(c.querySelector('form')).toBeNull();
    await settle();
    expect(state.detailAsked).toEqual([ID]);
    await fireEvent.click(screen.getByTestId('received-post-check-again'));
    await waitFor(() => expect(screen.getByTestId('received-post-comment-form')).toBeTruthy());
    expect(state.detailAsked).toEqual([ID, ID]);
    expect(state.posted.length).toBe(1);
  });

  it('a navigation to another post drops the earlier read and clears at once', async () => {
    const first = deferred();
    state.detail.set(ID, [first.promise]);
    state.detail.set(ID2, [ok(detailOf(ID2, 'Second post'))]);
    const { container, rerender } = render(ReceivedPostView, { props: { id: ID } });
    await waitFor(() => expect(state.detailAsked).toEqual([ID]));
    await rerender({ id: ID2 });
    await waitFor(() => expect(screen.getByTestId('received-post-title').textContent).toContain('Second post'));
    first.resolve(ok(detailOf(ID, 'First post')));
    await settle();
    expect(container.textContent).not.toContain('First post');
    expect(screen.getByTestId('received-post-title').textContent).toContain('Second post');
  });

  it('a navigation during a submission clears the draft and ignores its late result', async () => {
    state.detail.set(ID, [ok(detailOf(ID, 'First post'))]);
    state.detail.set(ID2, [ok(detailOf(ID2, 'Second post'))]);
    const answer = deferred();
    state.post = [answer.promise];
    const { container, rerender } = render(ReceivedPostView, { props: { id: ID } });
    await waitFor(() => expect(screen.getByTestId('received-post-comment-form')).toBeTruthy());
    await fireEvent.input(screen.getByTestId('received-post-comment-body'), { target: { value: 'for the first post' } });
    await fireEvent.submit(screen.getByTestId('received-post-comment-form'));
    await settle();
    expect(state.posted.length).toBe(1);
    await rerender({ id: ID2 });
    await waitFor(() => expect(screen.getByTestId('received-post-title').textContent).toContain('Second post'));
    expect((screen.getByTestId('received-post-comment-body') as HTMLTextAreaElement).value).toBe('');
    answer.resolve(ok({ received_post_id: ID, activity_uri: 'https://b.example/activities/x', content: 'for the first post' }, 201));
    await settle();
    expect(container.querySelector('[data-testid="received-post-comment-recorded"]')).toBeNull();
    expect((screen.getByTestId('received-post-comment-submit') as HTMLButtonElement).textContent).toContain('account.received_posts.comment_submit');
  });

  it('a submit for an account that is no longer signed in is not sent, before any effect runs', async () => {
    state.detail.set(ID, [ok(detailOf(ID, 'Seen by bob'))]);
    render(ReceivedPostView, { props: { id: ID } });
    await waitFor(() => expect(screen.getByTestId('received-post-comment-form')).toBeTruthy());
    await fireEvent.input(screen.getByTestId('received-post-comment-body'), { target: { value: 'from bob' } });
    const form = screen.getByTestId('received-post-comment-form') as HTMLFormElement;
    // The account changes and the form is submitted in the same synchronous turn, so no effect has run yet.
    auth.user = carol;
    form.dispatchEvent(new Event('submit', { bubbles: true, cancelable: true }));
    await settle();
    expect(state.posted).toEqual([]);
    await waitFor(() => expect(state.detailAsked).toEqual([ID, ID]));
  });

  it('a change of account during a submission drops its late result', async () => {
    state.detail.set(ID, [ok(detailOf(ID, 'Seen by bob')), ok(detailOf(ID, 'Seen by carol'))]);
    const answer = deferred();
    state.post = [answer.promise];
    const { container } = render(ReceivedPostView, { props: { id: ID } });
    await waitFor(() => expect(screen.getByTestId('received-post-comment-form')).toBeTruthy());
    await fireEvent.input(screen.getByTestId('received-post-comment-body'), { target: { value: 'from bob' } });
    await fireEvent.submit(screen.getByTestId('received-post-comment-form'));
    await settle();
    expect(state.posted.length).toBe(1);
    signIn(carol);
    await waitFor(() => expect(screen.getByTestId('received-post-title').textContent).toContain('Seen by carol'));
    answer.resolve(refused(401, 'authentication required'));
    await settle();
    expect(container.querySelector('[data-testid="received-post-signed-out"]')).toBeNull();
    expect(screen.getByTestId('received-post-title').textContent).toContain('Seen by carol');
    expect((screen.getByTestId('received-post-comment-body') as HTMLTextAreaElement).value).toBe('');
  });

  it('a change of account clears the post at once and drops the earlier account answer', async () => {
    const first = deferred();
    state.detail.set(ID, [first.promise, ok(detailOf(ID, 'Seen by carol'))]);
    const { container } = render(ReceivedPostView, { props: { id: ID } });
    await waitFor(() => expect(state.detailAsked).toEqual([ID]));
    signIn(carol);
    await waitFor(() => expect(screen.getByTestId('received-post-title').textContent).toContain('Seen by carol'));
    first.resolve(ok(detailOf(ID, 'Seen by bob')));
    await settle();
    expect(container.textContent).not.toContain('Seen by bob');
    signIn(null, []);
    await waitFor(() => expect(screen.getByTestId('received-post-signed-out')).toBeTruthy());
    expect(container.textContent).not.toContain('Seen by carol');
  });
});

describe('/account/received-posts/[id] Like (rendered)', () => {
  const LIKE = '/federation/received-posts/{id}/like';
  const liking = ['posts.comment', 'posts.like'];
  const noContent = (): Answer => ({ data: undefined, error: undefined, response: { status: 204 } });
  /** The Like action the page offers: it is how the page shows the caller's state. */
  const action = (c: HTMLElement): 'like' | 'withdraw' | null =>
    c.querySelector('[data-testid="received-post-unlike"]') ? 'withdraw' : c.querySelector('[data-testid="received-post-like-submit"]') ? 'like' : null;

  /** Render the view and wait until the Like section is shown. */
  async function shown(): Promise<HTMLElement> {
    const { container } = render(ReceivedPostView, { props: { id: ID } });
    await waitFor(() => expect(container.querySelector('[data-testid="received-post-like"]')).not.toBeNull());
    return container;
  }

  it('reads the caller state from GET .../like after the post and shows it without any count', async () => {
    signIn(bob, liking);
    state.detail.set(ID, [ok(detailOf(ID, 'Harbour at dusk'))]);
    state.like.set(ID, [ok({ liked: true })]);
    const c = await shown();
    expect(state.detailAsked).toEqual([ID]);
    expect(state.likeAsked).toEqual([ID]);
    // The action offered is the state: one control, no separate sentence.
    expect(action(c)).toBe('withdraw');
    expect(screen.getByTestId('received-post-unlike').textContent).toContain('account.received_posts.unlike_submit');
    expect(c.querySelector('[data-testid="received-post-like-submit"]')).toBeNull();
    expect(screen.getByTestId('received-post-like').querySelectorAll('p').length).toBe(0);
    expect(screen.getByTestId('received-post-like').textContent).not.toMatch(/\d/);
    expect(state.likeCalls).toEqual([]);
  });

  it('a view-only post offers Like; it is sent once, to POST .../like, and shown only after the 204', async () => {
    signIn(bob, liking);
    state.detail.set(ID, [ok(detailOf(ID, 'Harbour at dusk', { conversation_visible: false, comments: [] }))]);
    const answer = deferred();
    state.likeAnswers = [answer.promise];
    const c = await shown();
    expect(c.querySelector('[data-testid="received-post-commenting"]')).toBeNull();
    expect(action(c)).toBe('like');
    const button = screen.getByTestId('received-post-like-submit') as HTMLButtonElement;
    await fireEvent.click(button);
    await fireEvent.click(button);
    await settle();
    expect(state.likeCalls).toEqual([{ method: 'POST', path: LIKE, id: ID }]);
    expect(button.disabled).toBe(true);
    expect(screen.getByTestId('received-post-like').getAttribute('aria-busy')).toBe('true');
    expect(button.textContent).toContain('account.received_posts.like_sending');
    expect(action(c)).toBe('like');
    expect(c.querySelector('[data-testid="received-post-like-notice"]')).toBeNull();
    answer.resolve(noContent());
    await waitFor(() => expect(action(c)).toBe('withdraw'));
    expect(screen.getByTestId('received-post-like-notice').getAttribute('data-notice')).toBe('liked');
    expect(screen.getByTestId('received-post-like-notice').getAttribute('role')).toBe('status');
    expect(screen.getByTestId('received-post-like-notice').textContent).toContain('account.received_posts.like_recorded');
    expect(screen.getByTestId('received-post-unlike')).toBeTruthy();
    expect(state.likeCalls.length).toBe(1);
  });

  it('a recorded Like is withdrawn with DELETE .../like even without posts.like', async () => {
    signIn(bob, ['posts.comment']);
    state.detail.set(ID, [ok(detailOf(ID, 'Harbour at dusk'))]);
    state.like.set(ID, [ok({ liked: true })]);
    state.likeAnswers = [noContent()];
    const c = await shown();
    await fireEvent.click(screen.getByTestId('received-post-unlike'));
    await waitFor(() => expect(screen.getByTestId('received-post-like-notice').getAttribute('data-notice')).toBe('withdrawn'));
    expect(state.likeCalls).toEqual([{ method: 'DELETE', path: LIKE, id: ID }]);
    // Without posts.like there is nothing to like again.
    expect(c.querySelector('[data-testid="received-post-like-submit"]')).toBeNull();
    expect(c.querySelector('[data-testid="received-post-unlike"]')).toBeNull();
  });

  it('without posts.like and with no Like, or with rights unknown, no Like action is offered', async () => {
    signIn(bob, ['posts.comment']);
    state.detail.set(ID, [ok(detailOf(ID, 'Harbour at dusk'))]);
    const first = render(ReceivedPostView, { props: { id: ID } });
    await waitFor(() => expect(state.likeAsked).toEqual([ID]));
    await settle();
    expect(first.container.querySelector('[data-testid="received-post-like"]')).toBeNull();
    first.unmount();
    signIn(bob, liking);
    auth.capsStatus = 'unavailable';
    const second = render(ReceivedPostView, { props: { id: ID } });
    await waitFor(() => expect(state.likeAsked).toEqual([ID, ID]));
    await settle();
    expect(second.container.querySelector('[data-testid="received-post-like-submit"]')).toBeNull();
  });

  it('a 403 on Like closes the action and reads the state again', async () => {
    signIn(bob, liking);
    state.detail.set(ID, [ok(detailOf(ID, 'Harbour at dusk'))]);
    state.likeAnswers = [refused(403, 'posts.like capability required')];
    const c = await shown();
    await fireEvent.click(screen.getByTestId('received-post-like-submit'));
    await waitFor(() => expect(screen.getByTestId('received-post-like-refused')).toBeTruthy());
    await waitFor(() => expect(state.likeAsked).toEqual([ID, ID]));
    expect(action(c)).toBeNull();
    expect(c.querySelector('[data-testid="received-post-like-notice"]')).toBeNull();
    // The post itself stays: liking was refused, not reading.
    expect(screen.getByTestId('received-post-title').textContent).toContain('Harbour at dusk');
  });

  it('a failed Like reads the state again and shows what the server says', async () => {
    signIn(bob, liking);
    state.detail.set(ID, [ok(detailOf(ID, 'Harbour at dusk'))]);
    state.like.set(ID, [ok({ liked: false }), ok({ liked: true })]);
    state.likeAnswers = [refused(500, 'boom')];
    const c = await shown();
    await fireEvent.click(screen.getByTestId('received-post-like-submit'));
    await waitFor(() => expect(action(c)).toBe('withdraw'));
    expect(state.likeAsked).toEqual([ID, ID]);
    expect(screen.getByTestId('received-post-like-error')).toBeTruthy();
    expect(c.querySelector('[data-testid="received-post-like-notice"]')).toBeNull();
  });

  it.each([
    ['Like', 404, 'received-post-missing', false],
    ['Like', 401, 'received-post-signed-out', false],
    ['withdrawal', 404, 'received-post-missing', true],
    ['withdrawal', 401, 'received-post-signed-out', true],
  ])('a %s answered %i clears the post and reads nothing again', async (_what, status, testid, wasLiked) => {
    signIn(bob, liking);
    state.detail.set(ID, [ok(detailOf(ID, 'Harbour at dusk'))]);
    state.like.set(ID, [ok({ liked: wasLiked })]);
    state.likeAnswers = [refused(status, 'no')];
    const c = await shown();
    await fireEvent.click(screen.getByTestId(wasLiked ? 'received-post-unlike' : 'received-post-like-submit'));
    await waitFor(() => expect(screen.getByTestId(testid)).toBeTruthy());
    expect(c.querySelector('[data-testid="received-post"]')).toBeNull();
    expect(c.querySelector('[data-testid="received-post-like"]')).toBeNull();
    expect(c.textContent).not.toContain('Harbour at dusk');
    await settle();
    expect(state.detailAsked).toEqual([ID]);
    expect(state.likeAsked).toEqual([ID]);
  });

  it.each([
    [404, 'received-post-missing'],
    [401, 'received-post-signed-out'],
  ])('a Like state answered %i clears the post', async (status, testid) => {
    signIn(bob, liking);
    state.detail.set(ID, [ok(detailOf(ID, 'Harbour at dusk'))]);
    state.like.set(ID, [refused(status, 'no')]);
    const { container } = render(ReceivedPostView, { props: { id: ID } });
    await waitFor(() => expect(screen.getByTestId(testid)).toBeTruthy());
    expect(container.querySelector('[data-testid="received-post"]')).toBeNull();
    expect(container.textContent).not.toContain('Harbour at dusk');
  });

  it('a Like state that fails to load offers no Like action', async () => {
    signIn(bob, liking);
    state.detail.set(ID, [ok(detailOf(ID, 'Harbour at dusk'))]);
    state.like.set(ID, [refused(500, 'boom')]);
    const { container } = render(ReceivedPostView, { props: { id: ID } });
    await waitFor(() => expect(screen.getByTestId('received-post-like-unknown')).toBeTruthy());
    expect(container.querySelector('[data-testid="received-post-like-submit"]')).toBeNull();
    expect(container.querySelector('[data-testid="received-post-unlike"]')).toBeNull();
    expect(screen.getByTestId('received-post-title').textContent).toContain('Harbour at dusk');
    expect(screen.getByTestId('received-post-like-retry').textContent).toContain('account.received_posts.like_retry');
  });

  it('a Like state retry reads only the Like state and keeps the comment draft and the conversation', async () => {
    signIn(bob, liking);
    state.detail.set(ID, [ok(detailOf(ID, 'Harbour at dusk'))]);
    state.like.set(ID, [refused(500, 'boom'), ok({ liked: true })]);
    const { container } = render(ReceivedPostView, { props: { id: ID } });
    await waitFor(() => expect(screen.getByTestId('received-post-like-retry')).toBeTruthy());
    await fireEvent.input(screen.getByTestId('received-post-comment-body'), { target: { value: 'keep this draft' } });
    await fireEvent.click(screen.getByTestId('received-post-like-retry'));
    await waitFor(() => expect(action(container)).toBe('withdraw'));
    expect(state.likeAsked).toEqual([ID, ID]);
    // The post was not opened again, and nothing of the comment state changed.
    expect(state.detailAsked).toEqual([ID]);
    expect((screen.getByTestId('received-post-comment-body') as HTMLTextAreaElement).value).toBe('keep this draft');
    expect(container.querySelectorAll('[data-testid="received-post-comment"]').length).toBe(2);
    expect(container.querySelector('[data-testid="received-post-like-unknown"]')).toBeNull();
    expect(state.posted).toEqual([]);
  });

  it('a second retry while one runs is not sent', async () => {
    signIn(bob, liking);
    state.detail.set(ID, [ok(detailOf(ID, 'Harbour at dusk'))]);
    const pending = deferred();
    state.like.set(ID, [refused(500, 'boom'), pending.promise, ok({ liked: false })]);
    const { container } = render(ReceivedPostView, { props: { id: ID } });
    await waitFor(() => expect(screen.getByTestId('received-post-like-retry')).toBeTruthy());
    const retry = screen.getByTestId('received-post-like-retry') as HTMLButtonElement;
    await fireEvent.click(retry);
    retry.dispatchEvent(new MouseEvent('click', { bubbles: true, cancelable: true }));
    await fireEvent.click(retry);
    await settle();
    expect(state.likeAsked).toEqual([ID, ID]);
    expect(retry.disabled).toBe(true);
    expect(retry.getAttribute('aria-busy')).toBe('true');
    pending.resolve(ok({ liked: false }));
    await waitFor(() => expect(action(container)).toBe('like'));
    expect(state.likeAsked).toEqual([ID, ID]);
  });

  it.each([
    [404, 'received-post-missing'],
    [401, 'received-post-signed-out'],
  ])('a Like state retry answered %i clears the post and the draft', async (status, testid) => {
    signIn(bob, liking);
    state.detail.set(ID, [ok(detailOf(ID, 'Harbour at dusk'))]);
    state.like.set(ID, [refused(500, 'boom'), refused(status, 'no')]);
    const { container } = render(ReceivedPostView, { props: { id: ID } });
    await waitFor(() => expect(screen.getByTestId('received-post-like-retry')).toBeTruthy());
    await fireEvent.input(screen.getByTestId('received-post-comment-body'), { target: { value: 'a draft' } });
    await fireEvent.click(screen.getByTestId('received-post-like-retry'));
    await waitFor(() => expect(screen.getByTestId(testid)).toBeTruthy());
    expect(container.querySelector('[data-testid="received-post"]')).toBeNull();
    expect(container.querySelector('textarea')).toBeNull();
    expect(container.textContent).not.toContain('Harbour at dusk');
    expect(state.detailAsked).toEqual([ID]);
  });

  it('a Like state retry still running after a navigation or an account change is dropped', async () => {
    signIn(bob, liking);
    state.detail.set(ID, [ok(detailOf(ID, 'First post')), ok(detailOf(ID, 'First post again')), ok(detailOf(ID, 'First post, for carol'))]);
    state.detail.set(ID2, [ok(detailOf(ID2, 'Second post'))]);
    const late = deferred();
    const late2 = deferred();
    // The last answer repeats: carol's own read is not liked.
    state.like.set(ID, [refused(500, 'boom'), late.promise, refused(500, 'boom'), late2.promise, ok({ liked: false })]);
    const { container, rerender } = render(ReceivedPostView, { props: { id: ID } });
    await waitFor(() => expect(screen.getByTestId('received-post-like-retry')).toBeTruthy());
    await fireEvent.click(screen.getByTestId('received-post-like-retry'));
    await waitFor(() => expect(state.likeAsked).toEqual([ID, ID]));
    await rerender({ id: ID2 });
    await waitFor(() => expect(screen.getByTestId('received-post-title').textContent).toContain('Second post'));
    await waitFor(() => expect(action(container)).toBe('like'));
    late.resolve(ok({ liked: true }));
    await settle();
    expect(action(container)).toBe('like');
    // Back on the first post, a retry is dropped when the account changes.
    await rerender({ id: ID });
    await waitFor(() => expect(screen.getByTestId('received-post-title').textContent).toContain('First post again'));
    await waitFor(() => expect(screen.getByTestId('received-post-like-retry')).toBeTruthy());
    await fireEvent.click(screen.getByTestId('received-post-like-retry'));
    await waitFor(() => expect(state.likeAsked.length).toBe(5));
    signIn(carol, liking);
    await waitFor(() => expect(screen.getByTestId('received-post-title').textContent).toContain('First post, for carol'));
    await waitFor(() => expect(action(container)).toBe('like'));
    late2.resolve(ok({ liked: true }));
    await settle();
    expect(container.querySelector('[data-testid="received-post-unlike"]')).toBeNull();
  });

  it('a navigation during a Like drops its late result', async () => {
    signIn(bob, liking);
    state.detail.set(ID, [ok(detailOf(ID, 'First post'))]);
    state.detail.set(ID2, [ok(detailOf(ID2, 'Second post'))]);
    const answer = deferred();
    state.likeAnswers = [answer.promise];
    const { container, rerender } = render(ReceivedPostView, { props: { id: ID } });
    await waitFor(() => expect(container.querySelector('[data-testid="received-post-like-submit"]')).not.toBeNull());
    await fireEvent.click(screen.getByTestId('received-post-like-submit'));
    await settle();
    expect(state.likeCalls).toEqual([{ method: 'POST', path: LIKE, id: ID }]);
    await rerender({ id: ID2 });
    await waitFor(() => expect(screen.getByTestId('received-post-title').textContent).toContain('Second post'));
    await waitFor(() => expect(action(container)).toBe('like'));
    answer.resolve(noContent());
    await settle();
    expect(action(container)).toBe('like');
    expect(container.querySelector('[data-testid="received-post-like-notice"]')).toBeNull();
    expect((screen.getByTestId('received-post-like-submit') as HTMLButtonElement).disabled).toBe(false);
  });

  it('a change of account clears the Like state, drops a late Like result and reads the new account state', async () => {
    signIn(bob, liking);
    state.detail.set(ID, [ok(detailOf(ID, 'Seen by bob')), ok(detailOf(ID, 'Seen by carol'))]);
    state.like.set(ID, [ok({ liked: false }), ok({ liked: false })]);
    const answer = deferred();
    state.likeAnswers = [answer.promise];
    const c = await shown();
    await fireEvent.click(screen.getByTestId('received-post-like-submit'));
    await settle();
    signIn(carol, liking);
    await waitFor(() => expect(screen.getByTestId('received-post-title').textContent).toContain('Seen by carol'));
    await waitFor(() => expect(state.likeAsked).toEqual([ID, ID]));
    answer.resolve(noContent());
    await settle();
    expect(action(c)).toBe('like');
    expect(c.querySelector('[data-testid="received-post-like-notice"]')).toBeNull();
    expect(state.likeCalls.length).toBe(1);
  });

  it('a late Like state for the earlier account is dropped', async () => {
    signIn(bob, liking);
    state.detail.set(ID, [ok(detailOf(ID, 'Seen by bob')), ok(detailOf(ID, 'Seen by carol'))]);
    const first = deferred();
    state.like.set(ID, [first.promise, ok({ liked: false })]);
    const { container } = render(ReceivedPostView, { props: { id: ID } });
    await waitFor(() => expect(state.likeAsked).toEqual([ID]));
    signIn(carol, liking);
    await waitFor(() => expect(action(container)).toBe('like'));
    first.resolve(ok({ liked: true }));
    await settle();
    expect(action(container)).toBe('like');
    expect(container.querySelector('[data-testid="received-post-unlike"]')).toBeNull();
  });

  it('a Like click for an account no longer signed in is not sent, before any effect runs', async () => {
    signIn(bob, liking);
    state.detail.set(ID, [ok(detailOf(ID, 'Seen by bob'))]);
    await shown();
    const button = screen.getByTestId('received-post-like-submit') as HTMLButtonElement;
    auth.user = carol;
    button.dispatchEvent(new MouseEvent('click', { bubbles: true, cancelable: true }));
    await settle();
    expect(state.likeCalls).toEqual([]);
  });

  it('a comment refusal (403) leaves the Like state as it was', async () => {
    signIn(bob, liking);
    state.detail.set(ID, [ok(detailOf(ID, 'Harbour at dusk')), ok(detailOf(ID, 'Harbour at dusk', { conversation_visible: false, comments: [] }))]);
    state.like.set(ID, [ok({ liked: true })]);
    state.post = [refused(403, 'commenting on this received post is not allowed')];
    const c = await shown();
    await fireEvent.input(screen.getByTestId('received-post-comment-body'), { target: { value: 'hello' } });
    await fireEvent.submit(screen.getByTestId('received-post-comment-form'));
    await waitFor(() => expect(screen.getByTestId('received-post-conversation-hidden')).toBeTruthy());
    expect(action(c)).toBe('withdraw');
    expect(state.likeAsked).toEqual([ID]);
  });

  /** The conversation Like count shown, as its data-count, or null when none is. */
  const originCount = (c: HTMLElement): string | null =>
    c.querySelector('[data-testid="received-post-conversation-likes"]')?.getAttribute('data-count') ?? null;

  it('a visible conversation shows the studio count in the conversation section, zero included, with no actor', async () => {
    signIn(bob, liking);
    state.detail.set(ID, [ok(detailOf(ID, 'Harbour at dusk', { conversation_like_count: 0 }))]);
    const c = await shown();
    const count = screen.getByTestId('received-post-conversation-likes');
    expect(originCount(c)).toBe('0');
    expect(count.textContent?.trim()).toBe('card.feed.likes');
    expect(count.textContent).not.toContain('https://');
    expect(screen.getByTestId('received-post-conversation').contains(count)).toBe(true);
    expect(screen.getByTestId('received-post-like').contains(count)).toBe(false);
    expect(screen.getAllByTestId('received-post-comment').length).toBe(2);
    expect(action(c)).toBe('like');
  });

  it('a nonzero studio count stays apart from the caller Like, which never changes it', async () => {
    signIn(bob, liking);
    state.detail.set(ID, [ok(detailOf(ID, 'Harbour at dusk', { conversation_like_count: 3 }))]);
    state.likeAnswers = [noContent(), noContent()];
    const c = await shown();
    expect(originCount(c)).toBe('3');
    expect(action(c)).toBe('like');
    await fireEvent.click(screen.getByTestId('received-post-like-submit'));
    await waitFor(() => expect(action(c)).toBe('withdraw'));
    expect(originCount(c)).toBe('3');
    await fireEvent.click(screen.getByTestId('received-post-unlike'));
    await waitFor(() => expect(action(c)).toBe('like'));
    expect(originCount(c)).toBe('3');
    expect(state.likeCalls).toEqual([
      { method: 'POST', path: LIKE, id: ID },
      { method: 'DELETE', path: LIKE, id: ID },
    ]);
    expect(state.detailAsked).toEqual([ID]);
    expect(screen.getByTestId('received-post-like').textContent).not.toMatch(/\d/);
  });

  it('a view-only answer shows no studio count, even with a stale field, and keeps the caller Like', async () => {
    signIn(bob, liking);
    state.detail.set(ID, [ok(detailOf(ID, 'Harbour at dusk', { conversation_visible: false, comments: [], conversation_like_count: 4 }))]);
    state.like.set(ID, [ok({ liked: true })]);
    const c = await shown();
    expect(screen.getByTestId('received-post-conversation-hidden')).toBeTruthy();
    expect(originCount(c)).toBeNull();
    expect(screen.getByTestId('received-post-conversation').textContent).not.toMatch(/\d/);
    expect(action(c)).toBe('withdraw');
  });
});

describe('/account/received-posts/[id] Reply (rendered)', () => {
  const C1 = 'https://studio-a.example/activities/c1';
  const C2 = 'https://studio-a.example/activities/c2';
  const COMMENTS = '/federation/received-posts/{id}/comments';
  const replyCreated = (): Answer => ok({ received_post_id: ID, activity_uri: 'https://b.example/activities/r', content: 'r' }, 201);
  const replyOf = (c: HTMLElement, uri: string): HTMLButtonElement | undefined =>
    [...c.querySelectorAll<HTMLButtonElement>('[data-testid="received-post-reply"]')].find((b) => b.dataset.parent === uri);
  const mode = (c: HTMLElement) => c.querySelector('[data-testid="received-post-comment-form"]')?.getAttribute('data-mode') ?? null;
  const body = () => screen.getByTestId('received-post-comment-body') as HTMLTextAreaElement;

  /** Render the post with its form and wait for the Reply actions. */
  async function shown(): Promise<HTMLElement> {
    const { container } = render(ReceivedPostView, { props: { id: ID } });
    await waitFor(() => expect(replyOf(container, C1)).toBeTruthy());
    return container;
  }

  /** Select `uri` as the parent and type `text` into the reply. */
  async function replyTo(c: HTMLElement, uri: string, text: string): Promise<void> {
    await fireEvent.click(replyOf(c, uri)!);
    await waitFor(() => expect(mode(c)).toBe('reply'));
    await fireEvent.input(body(), { target: { value: text } });
  }

  it('offers Reply per comment; the reply shows its parent read-only, takes focus and is sent once with the exact in_reply_to', async () => {
    state.detail.set(ID, [ok(detailOf(ID, 'Harbour at dusk'))]);
    const answer = deferred();
    state.post = [answer.promise];
    const c = await shown();
    expect(replyOf(c, C2)).toBeTruthy();
    expect(replyOf(c, C1)!.textContent).toContain('account.received_posts.reply_action');
    expect(replyOf(c, C1)!.getAttribute('aria-pressed')).toBe('false');
    // A top-level draft typed first is kept apart from the reply.
    await fireEvent.input(body(), { target: { value: 'a top-level draft' } });
    await fireEvent.click(replyOf(c, C1)!);
    await waitFor(() => expect(document.activeElement).toBe(body()));
    expect(mode(c)).toBe('reply');
    expect(replyOf(c, C1)!.getAttribute('aria-pressed')).toBe('true');
    const context = screen.getByTestId('received-post-reply-context');
    expect(screen.getByTestId('received-post-reply-context-actor').textContent).toBe('https://studio-a.example/users/carol');
    expect(screen.getByTestId('received-post-reply-context-content').textContent).toBe('Nice <b>light</b>');
    expect(context.querySelector('b, input, textarea, button')).toBeNull();
    expect(body().getAttribute('aria-describedby')).toContain('received-post-reply-context');
    expect(body().value).toBe('');
    expect(screen.getByTestId('received-post-comment-submit').textContent).toContain('account.received_posts.reply_submit');
    expect(screen.getByTestId('received-post-reply-cancel').textContent).toContain('account.received_posts.reply_cancel');
    await fireEvent.input(body(), { target: { value: '  Thanks, agreed.  ' } });
    const form = screen.getByTestId('received-post-comment-form') as HTMLFormElement;
    await fireEvent.submit(form);
    await fireEvent.submit(form);
    await settle();
    expect(state.posted).toEqual([{ path: COMMENTS, id: ID, body: { body: 'Thanks, agreed.', in_reply_to: C1 } }]);
    expect((screen.getByTestId('received-post-reply-cancel') as HTMLButtonElement).disabled).toBe(true);
    expect(replyOf(c, C2)!.disabled).toBe(true);
    answer.resolve(replyCreated());
    await waitFor(() => expect(screen.getByTestId('received-post-comment-recorded').getAttribute('data-kind')).toBe('reply'));
    expect(screen.getByTestId('received-post-comment-recorded').textContent).toContain('account.received_posts.reply_recorded');
    // Recorded, not shown: the conversation is unchanged, the composer is top-level again with the earlier draft.
    expect(c.querySelectorAll('[data-testid="received-post-comment"]').length).toBe(2);
    expect(c.textContent).not.toContain('Thanks, agreed.');
    expect(mode(c)).toBe('comment');
    expect(c.querySelector('[data-testid="received-post-reply-context"]')).toBeNull();
    expect(body().value).toBe('a top-level draft');
    await waitFor(() => expect(document.activeElement).toBe(replyOf(c, C1)));
    expect(state.posted.length).toBe(1);
  });

  it('Cancel reply drops the reply text and returns focus; a top-level comment then carries no in_reply_to', async () => {
    state.detail.set(ID, [ok(detailOf(ID, 'Harbour at dusk'))]);
    state.post = [ok({ received_post_id: ID, activity_uri: 'https://b.example/activities/t', content: 'top' }, 201)];
    const c = await shown();
    await replyTo(c, C2, 'a reply to drop');
    await fireEvent.click(screen.getByTestId('received-post-reply-cancel'));
    await waitFor(() => expect(mode(c)).toBe('comment'));
    await waitFor(() => expect(document.activeElement).toBe(replyOf(c, C2)));
    expect(c.querySelector('[data-testid="received-post-reply-context"]')).toBeNull();
    expect(body().value).toBe('');
    // Selecting it again starts from nothing.
    await fireEvent.click(replyOf(c, C2)!);
    await waitFor(() => expect(mode(c)).toBe('reply'));
    expect(body().value).toBe('');
    await fireEvent.click(screen.getByTestId('received-post-reply-cancel'));
    await waitFor(() => expect(mode(c)).toBe('comment'));
    await fireEvent.input(body(), { target: { value: ' top ' } });
    await fireEvent.submit(screen.getByTestId('received-post-comment-form'));
    await waitFor(() => expect(screen.getByTestId('received-post-comment-recorded').getAttribute('data-kind')).toBe('comment'));
    expect(state.posted).toEqual([{ path: COMMENTS, id: ID, body: { body: 'top' } }]);
    expect(Object.keys(state.posted[0].body as object)).toEqual(['body']);
  });

  it('offers no Reply without posts.comment, on a view-only post, with comments off, or with no comment shown', async () => {
    const none = async (what: string, caps: string[], d: unknown) => {
      signIn(bob, caps);
      state.detail.set(ID, [ok(d)]);
      const { container, unmount } = render(ReceivedPostView, { props: { id: ID } });
      await waitFor(() => expect(screen.getByTestId('received-post-title')).toBeTruthy());
      await settle();
      expect(container.querySelectorAll('[data-testid="received-post-reply"]').length, what).toBe(0);
      expect(container.querySelector('[data-testid="received-post-reply-context"]'), what).toBeNull();
      unmount();
    };
    await none('no posts.comment', [], detailOf(ID, 'Harbour'));
    await none('view-only', ['posts.comment'], detailOf(ID, 'Harbour', { conversation_visible: false, comments: [] }));
    await none('comments off', ['posts.comment'], detailOf(ID, 'Harbour', {}, { comments_enabled: false }));
    await none('no comment', ['posts.comment'], detailOf(ID, 'Harbour', { comments: [] }));
    expect(state.posted).toEqual([]);
  });

  it('a reply refused 403 withholds the conversation and needs "Check again" before Reply is offered again', async () => {
    state.detail.set(ID, [ok(detailOf(ID, 'Harbour at dusk')), ok(detailOf(ID, 'Harbour at dusk')), ok(detailOf(ID, 'Harbour at dusk'))]);
    state.post = [refused(403, 'commenting on this received post is not allowed')];
    const c = await shown();
    await replyTo(c, C1, 'not allowed');
    await fireEvent.submit(screen.getByTestId('received-post-comment-form'));
    await waitFor(() => expect(screen.getByTestId('received-post-comment-refused').getAttribute('data-reason')).toBe('forbidden'));
    await waitFor(() => expect(state.detailAsked).toEqual([ID, ID]));
    await waitFor(() => expect(c.querySelectorAll('[data-testid="received-post-comment"]').length).toBe(2));
    expect(c.querySelectorAll('[data-testid="received-post-reply"]').length).toBe(0);
    expect(c.querySelector('[data-testid="received-post-reply-context"]')).toBeNull();
    await fireEvent.click(screen.getByTestId('received-post-check-again'));
    await waitFor(() => expect(replyOf(c, C1)).toBeTruthy());
    expect(mode(c)).toBe('comment');
    expect(body().value).toBe('');
  });

  it('a reply refused 409 closes the form with the comments-off notice and offers no Reply', async () => {
    state.detail.set(ID, [ok(detailOf(ID, 'Harbour at dusk'))]);
    state.post = [refused(409, 'comments_disabled')];
    const c = await shown();
    await replyTo(c, C1, 'too late');
    await fireEvent.submit(screen.getByTestId('received-post-comment-form'));
    await waitFor(() => expect(screen.getByTestId('received-post-comment-refused').getAttribute('data-reason')).toBe('disabled'));
    expect(c.querySelectorAll('[data-testid="received-post-comment"]').length).toBe(2);
    expect(c.querySelectorAll('[data-testid="received-post-reply"]').length).toBe(0);
    await settle();
    expect(state.detailAsked).toEqual([ID]);
  });

  it('a reply answered 404 withholds the conversation at once; a fresh read shows the post without the parent and says so', async () => {
    const recheck = deferred();
    const without = detailOf(ID, 'Harbour at dusk');
    without.comments = [without.comments[1]];
    state.detail.set(ID, [ok(detailOf(ID, 'Harbour at dusk')), recheck.promise]);
    state.post = [gone()];
    const c = await shown();
    await replyTo(c, C1, 'to a gone comment');
    await fireEvent.submit(screen.getByTestId('received-post-comment-form'));
    await waitFor(() => expect(screen.getByTestId('received-post-reply-parent-gone')).toBeTruthy());
    expect(c.querySelectorAll('[data-testid="received-post-comment"]').length).toBe(0);
    expect(c.textContent).not.toContain('Nice <b>light</b>');
    expect(screen.getByTestId('received-post-conversation-withheld')).toBeTruthy();
    expect(c.querySelector('form')).toBeNull();
    expect(c.querySelector('[data-testid="received-post-no-permission"]')).toBeNull();
    await waitFor(() => expect(state.detailAsked).toEqual([ID, ID]));
    recheck.resolve(ok(without));
    await waitFor(() => expect(c.querySelectorAll('[data-testid="received-post-comment"]').length).toBe(1));
    expect(screen.getByTestId('received-post-reply-parent-gone').textContent).toContain('account.received_posts.reply_parent_gone');
    expect(c.querySelector('[data-testid="received-post-reply-check-again"]')).toBeNull();
    expect(mode(c)).toBe('comment');
    expect(body().value).toBe('');
    expect(replyOf(c, C1)).toBeUndefined();
    expect(replyOf(c, C2)).toBeTruthy();
    expect(c.textContent).not.toContain('to a gone comment');
    expect(state.posted.length).toBe(1);
  });

  it('a reply 404 whose read fails keeps the conversation withheld, with "Check again"', async () => {
    state.detail.set(ID, [ok(detailOf(ID, 'Harbour at dusk')), refused(500, 'boom'), ok(detailOf(ID, 'Harbour at dusk'))]);
    state.post = [gone()];
    const c = await shown();
    await replyTo(c, C1, 'x');
    await fireEvent.submit(screen.getByTestId('received-post-comment-form'));
    await waitFor(() => expect(state.detailAsked).toEqual([ID, ID]));
    await settle();
    expect(c.querySelectorAll('[data-testid="received-post-comment"]').length).toBe(0);
    expect(screen.getByTestId('received-post-conversation-withheld')).toBeTruthy();
    expect(c.querySelector('form')).toBeNull();
    await fireEvent.click(screen.getByTestId('received-post-reply-check-again'));
    await waitFor(() => expect(replyOf(c, C1)).toBeTruthy());
    expect(c.querySelector('[data-testid="received-post-reply-parent-gone"]')).toBeNull();
  });

  it.each([
    [404, 'received-post-missing'],
    [401, 'received-post-signed-out'],
  ])('a reply 404 whose read answers %i clears the post', async (status, testid) => {
    state.detail.set(ID, [ok(detailOf(ID, 'Harbour at dusk')), refused(status, 'no')]);
    state.post = [gone()];
    const c = await shown();
    await replyTo(c, C1, 'x');
    await fireEvent.submit(screen.getByTestId('received-post-comment-form'));
    await waitFor(() => expect(screen.getByTestId(testid)).toBeTruthy());
    expect(c.querySelector('[data-testid="received-post"]')).toBeNull();
    expect(c.textContent).not.toContain('Nice <b>light</b>');
    expect(c.querySelector('textarea')).toBeNull();
  });

  it('a capability lost with a reply selected drops it at once; restoring it does not bring it back', async () => {
    state.detail.set(ID, [ok(detailOf(ID, 'Harbour at dusk'))]);
    const c = await shown();
    await replyTo(c, C1, 'a reply draft');
    auth.caps = [];
    await waitFor(() => expect(c.querySelector('[data-testid="received-post-reply-context"]')).toBeNull());
    expect(c.querySelectorAll('[data-testid="received-post-reply"]').length).toBe(0);
    expect(c.querySelector('form')).toBeNull();
    auth.caps = ['posts.comment'];
    await waitFor(() => expect(replyOf(c, C1)).toBeTruthy());
    expect(mode(c)).toBe('comment');
    expect(body().value).toBe('');
    expect(c.textContent).not.toContain('a reply draft');
    expect(state.posted).toEqual([]);
  });

  it('a capability lost while a reply is in flight drops its late answer', async () => {
    state.detail.set(ID, [ok(detailOf(ID, 'Harbour at dusk'))]);
    const answer = deferred();
    state.post = [answer.promise];
    const c = await shown();
    await replyTo(c, C1, 'in flight');
    await fireEvent.submit(screen.getByTestId('received-post-comment-form'));
    await settle();
    expect(state.posted.length).toBe(1);
    auth.caps = [];
    await waitFor(() => expect(c.querySelector('[data-testid="received-post-reply-context"]')).toBeNull());
    answer.resolve(replyCreated());
    await settle();
    expect(c.querySelector('[data-testid="received-post-comment-recorded"]')).toBeNull();
    auth.caps = ['posts.comment'];
    await waitFor(() => expect(replyOf(c, C1)).toBeTruthy());
    expect(c.querySelector('[data-testid="received-post-comment-recorded"]')).toBeNull();
    expect(mode(c)).toBe('comment');
    expect((screen.getByTestId('received-post-comment-submit') as HTMLButtonElement).textContent).toContain('account.received_posts.comment_submit');
  });

  it('a reply submitted for an account no longer signed in is not sent, before any effect runs', async () => {
    state.detail.set(ID, [ok(detailOf(ID, 'Seen by bob'))]);
    const c = await shown();
    await replyTo(c, C1, 'from bob');
    const form = screen.getByTestId('received-post-comment-form') as HTMLFormElement;
    auth.user = carol;
    form.dispatchEvent(new Event('submit', { bubbles: true, cancelable: true }));
    await settle();
    expect(state.posted).toEqual([]);
  });

  it('a change of account during a reply drops its late answer and the new account starts with no reply', async () => {
    state.detail.set(ID, [ok(detailOf(ID, 'Seen by bob')), ok(detailOf(ID, 'Seen by carol'))]);
    const answer = deferred();
    state.post = [answer.promise];
    const c = await shown();
    await replyTo(c, C1, 'from bob');
    await fireEvent.submit(screen.getByTestId('received-post-comment-form'));
    await settle();
    signIn(carol);
    await waitFor(() => expect(screen.getByTestId('received-post-title').textContent).toContain('Seen by carol'));
    answer.resolve(replyCreated());
    await settle();
    expect(c.querySelector('[data-testid="received-post-comment-recorded"]')).toBeNull();
    expect(c.querySelector('[data-testid="received-post-reply-context"]')).toBeNull();
    expect(mode(c)).toBe('comment');
    expect(body().value).toBe('');
  });

  it('a navigation during a reply drops its late answer; the other post shows no reply', async () => {
    state.detail.set(ID, [ok(detailOf(ID, 'First post'))]);
    state.detail.set(ID2, [ok(detailOf(ID2, 'Second post'))]);
    const answer = deferred();
    state.post = [answer.promise];
    const { container: c, rerender } = render(ReceivedPostView, { props: { id: ID } });
    await waitFor(() => expect(replyOf(c, C1)).toBeTruthy());
    await replyTo(c, C1, 'for the first post');
    await fireEvent.submit(screen.getByTestId('received-post-comment-form'));
    await settle();
    await rerender({ id: ID2 });
    await waitFor(() => expect(screen.getByTestId('received-post-title').textContent).toContain('Second post'));
    answer.resolve(gone());
    await settle();
    expect(c.querySelector('[data-testid="received-post-reply-parent-gone"]')).toBeNull();
    expect(c.querySelector('[data-testid="received-post-comment-recorded"]')).toBeNull();
    expect(c.querySelector('[data-testid="received-post-reply-context"]')).toBeNull();
    expect(c.querySelectorAll('[data-testid="received-post-comment"]').length).toBe(2);
    expect(state.posted.map((p) => p.id)).toEqual([ID]);
  });

  it('a reply that fails transiently keeps its text and parent for another try', async () => {
    state.detail.set(ID, [ok(detailOf(ID, 'Harbour at dusk'))]);
    state.post = [refused(500, 'boom'), replyCreated()];
    const c = await shown();
    await replyTo(c, C2, ' once more ');
    await fireEvent.submit(screen.getByTestId('received-post-comment-form'));
    await waitFor(() => expect(screen.getByTestId('received-post-comment-error')).toBeTruthy());
    expect(mode(c)).toBe('reply');
    expect(body().value).toBe(' once more ');
    await fireEvent.submit(screen.getByTestId('received-post-comment-form'));
    await waitFor(() => expect(screen.getByTestId('received-post-comment-recorded').getAttribute('data-kind')).toBe('reply'));
    expect(state.posted.map((p) => p.body)).toEqual([
      { body: 'once more', in_reply_to: C2 },
      { body: 'once more', in_reply_to: C2 },
    ]);
  });
});
