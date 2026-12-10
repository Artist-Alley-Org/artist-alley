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
//     for the earlier id or account never writes.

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
  page: { params: { id: '7d6f1c2a-3b4e-4f5a-8b9c-0d1e2f3a4b5c' }, url: new URL('http://x/account/received-posts') },
}));

vi.mock('$api/client', () => ({
  api: {
    GET: async (path: string, opts?: { params?: { path?: { id?: string } } }) => {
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
      state.posted.push({ path, id: opts?.params?.path?.id, body: opts?.body });
      return await state.post.shift();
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
    // No link to the sending studio, and no reply, edit, delete or like action.
    expect([...container.querySelectorAll('a')].length).toBe(0);
    expect([...container.querySelectorAll('button')].map((b) => b.getAttribute('data-testid'))).toEqual(['received-post-comment-submit']);
  });

  it('an unreadable post (revoked, expired or unknown: 404) renders "not available" and nothing of it', async () => {
    const { container } = render(ReceivedPostView, { props: { id: ID } });
    await waitFor(() => expect(screen.getByTestId('received-post-missing')).toBeTruthy());
    expect(container.querySelector('[data-testid="received-post"]')).toBeNull();
    expect(container.querySelector('form')).toBeNull();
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
