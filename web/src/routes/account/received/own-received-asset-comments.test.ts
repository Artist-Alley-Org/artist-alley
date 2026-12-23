// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// #1608 /account/received/my-comments: RENDERED-DOM assertions against a
// mocked API, with the real (reactive) auth store. The list's own lifecycle
// is OwnContributionList's and the editor's OwnCommentEditor's, both covered
// in full through the received-post pages; this suite covers what the asset
// page adds and must keep separate:
//   - every request goes to the asset contribution endpoints (the list, the
//     current text, the edit and the retraction of
//     /federation/received-asset-contributions/comments), never to a
//     received-post endpoint, and nothing of the asset is looked up;
//   - only the record id (as the row's handle, never shown) and recorded_at
//     are rendered, even when an answer carries more;
//   - the list and the retraction work without posts.comment; "Edit comment"
//     is offered only with it; the editor reads the text only on a 200 and
//     saves the trimmed body, and a 404 or 403 closes it with no text left
//     while the retraction stays available;
//   - a list or a text answered late for an earlier account is dropped, and
//     no text is carried to the next account.

import { fireEvent, render, screen, waitFor } from '@testing-library/svelte';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';

import { auth, type AuthUser } from '$stores/auth.svelte';

const C1 = '7a8b9c0d-1e2f-4a3b-8c4d-5e6f7a8b9c0d';
const C2 = '8b9c0d1e-2f3a-4b4c-9d5e-6f7a8b9c0d1e';

type Answer = { data?: unknown; error?: unknown; response: { status: number } };
const ok = (data: unknown, status = 200): Answer => ({ data, error: undefined, response: { status } });
const refused = (status: number, error: string): Answer => ({ data: undefined, error: { error }, response: { status } });
const done = (): Answer => ({ data: undefined, error: undefined, response: { status: 204 } });

const state = vi.hoisted(() => ({
  calls: [] as { method: string; path: string; id?: string; cursor?: string; body?: unknown }[],
  // Queues of answers (a value or a promise of one); the list's last answer repeats.
  list: [] as unknown[],
  read: [] as unknown[],
  edit: [] as unknown[],
  retract: [] as unknown[],
}));

vi.mock('$api/client', () => ({
  api: {
    GET: async (path: string, opts?: { params?: { query?: { cursor?: string }; path?: { id?: string } } }) => {
      state.calls.push({ method: 'GET', path, id: opts?.params?.path?.id, cursor: opts?.params?.query?.cursor });
      if (path === '/federation/received-asset-contributions/comments/{id}') return await state.read.shift();
      if (path === '/federation/received-asset-contributions/comments') {
        const next = state.list.length > 1 ? state.list.shift() : state.list[0];
        return (await next) ?? ok({ items: [] });
      }
      return refused(500, `unexpected GET ${path}`);
    },
    PATCH: async (path: string, opts?: { params?: { path?: { id?: string } }; body?: unknown }) => {
      state.calls.push({ method: 'PATCH', path, id: opts?.params?.path?.id, body: opts?.body });
      return await state.edit.shift();
    },
    DELETE: async (path: string, opts?: { params?: { path?: { id?: string } } }) => {
      state.calls.push({ method: 'DELETE', path, id: opts?.params?.path?.id });
      return await state.retract.shift();
    },
  },
}));

vi.mock('$stores/lang.svelte', () => ({ t: (key: string) => key }));

import MyAssetCommentsPage from './my-comments/+page.svelte';

const LIST = '/federation/received-asset-contributions/comments';
const ONE = '/federation/received-asset-contributions/comments/{id}';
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

const rows = (c: HTMLElement) => [...c.querySelectorAll<HTMLElement>('[data-testid="own-asset-comment"]')];
const row = (c: HTMLElement, id: string) => rows(c).find((r) => r.dataset.id === id)!;

beforeEach(() => {
  state.calls = [];
  state.list = [];
  state.read = [];
  state.edit = [];
  state.retract = [];
  // No posts.comment: listing and retracting one's own comment need no capability.
  signIn(bob, []);
});

afterEach(() => {
  signIn(null, []);
  auth.ready = false;
  // Every request of this page is an asset contribution request.
  for (const c of state.calls) {
    expect(c.path.startsWith('/federation/received-asset-contributions/comments'), `${c.method} ${c.path}`).toBe(true);
  }
});

describe('/account/received/my-comments (rendered)', () => {
  it('lists own asset comments from the asset endpoint by recorded_at, with nothing of a comment or its asset', async () => {
    state.list = [
      ok({
        items: [
          { id: C1, recorded_at: '2026-12-14T08:15:00Z', content: 'Secret body', origin_asset_uri: 'https://studio-a.example/assets/1', to: 'https://studio-a.example/users/alice' },
          { id: C2, recorded_at: '2026-12-01T08:00:00Z' },
        ],
      }),
    ];
    const { container } = render(MyAssetCommentsPage);
    await waitFor(() => expect(rows(container).length).toBe(2));
    expect(state.calls).toEqual([{ method: 'GET', path: LIST, id: undefined, cursor: undefined }]);
    expect(rows(container).map((r) => r.dataset.id)).toEqual([C1, C2]);
    expect(rows(container)[0].querySelector('time')!.getAttribute('datetime')).toBe('2026-12-14T08:15:00Z');
    expect(container.textContent).toContain('account.received.my_comments_intro');
    for (const leaked of ['Secret body', 'studio-a.example', C1]) expect(container.textContent).not.toContain(leaked);
    expect([...container.querySelectorAll('a')].map((a) => a.getAttribute('href'))).toEqual(['/account/received']);
    // Without posts.comment: no edit and no text field, only the retractions.
    expect(container.querySelector('[data-testid="own-received-comment-edit"]')).toBeNull();
    expect(container.querySelectorAll('textarea, input').length).toBe(0);
  });

  it('shows the signed-out view with no request, and the empty hint for an account with none', async () => {
    signIn(null, []);
    const out = render(MyAssetCommentsPage);
    await waitFor(() => expect(screen.getByTestId('own-asset-comments-signed-out')).toBeTruthy());
    expect(state.calls).toEqual([]);
    out.unmount();
    signIn(bob, []);
    render(MyAssetCommentsPage);
    await waitFor(() => expect(screen.getByTestId('own-asset-comments-empty')).toBeTruthy());
    expect(screen.getByTestId('own-asset-comments-empty').textContent).toContain('account.received.my_comments_empty_hint');
  });

  it('retracts one own comment without posts.comment through the asset endpoint, removing only that row after the 204', async () => {
    state.list = [ok({ items: [{ id: C1, recorded_at: '2026-12-14T08:15:00Z' }, { id: C2, recorded_at: '2026-12-01T08:00:00Z' }] })];
    state.retract = [done()];
    const { container } = render(MyAssetCommentsPage);
    await waitFor(() => expect(rows(container).length).toBe(2));
    await fireEvent.click(row(container, C1).querySelector('[data-testid="own-asset-comment-withdraw"]')!);
    await waitFor(() => expect(screen.getByTestId('own-asset-comment-withdrawn')).toBeTruthy());
    expect(rows(container).map((r) => r.dataset.id)).toEqual([C2]);
    expect(state.calls.filter((c) => c.method === 'DELETE')).toEqual([{ method: 'DELETE', path: ONE, id: C1 }]);
  });

  it('with posts.comment, edits through the asset endpoint: the text only on a 200, the trimmed body once, "Edit recorded" after the 204', async () => {
    signIn(bob, ['posts.comment']);
    state.list = [ok({ items: [{ id: C1, recorded_at: '2026-12-14T08:15:00Z' }] })];
    state.read = [ok({ body: 'The posted text.' })];
    state.edit = [done()];
    const { container } = render(MyAssetCommentsPage);
    await waitFor(() => expect(rows(container).length).toBe(1));
    await fireEvent.click(screen.getByTestId('own-received-comment-edit'));
    await waitFor(() => expect((screen.getByTestId('own-received-comment-edit-body') as HTMLTextAreaElement).value).toBe('The posted text.'));
    await fireEvent.input(screen.getByTestId('own-received-comment-edit-body'), { target: { value: '  The edited text.  ' } });
    await fireEvent.click(screen.getByTestId('own-received-comment-edit-save'));
    await waitFor(() => expect(screen.getByTestId('own-received-comment-edit-recorded')).toBeTruthy());
    expect(state.calls.filter((c) => c.method !== 'GET' || c.path === ONE)).toEqual([
      { method: 'GET', path: ONE, id: C1, cursor: undefined },
      { method: 'PATCH', path: ONE, id: C1, body: { body: 'The edited text.' } },
    ]);
    expect(container.querySelector('[data-testid="own-received-comment-edit-body"]')).toBeNull();
    expect(container.textContent).not.toContain('The edited text.');
  });

  it('a 404 on opening or a 403 on saving closes the editor with no text left, and the retraction stays available', async () => {
    signIn(bob, ['posts.comment']);
    state.list = [ok({ items: [{ id: C1, recorded_at: '2026-12-14T08:15:00Z' }] })];
    state.read = [refused(404, 'comment not found'), ok({ body: 'Visible once.' })];
    state.edit = [refused(403, 'posts.comment capability required')];
    state.retract = [done()];
    const { container } = render(MyAssetCommentsPage);
    await waitFor(() => expect(rows(container).length).toBe(1));
    await fireEvent.click(screen.getByTestId('own-received-comment-edit'));
    await waitFor(() => expect(screen.getByTestId('own-received-comment-edit-unavailable')).toBeTruthy());
    expect(container.querySelector('[data-testid="own-received-comment-edit-body"]')).toBeNull();
    await fireEvent.click(screen.getByTestId('own-received-comment-edit'));
    await waitFor(() => expect(screen.getByTestId('own-received-comment-edit-body')).toBeTruthy());
    await fireEvent.click(screen.getByTestId('own-received-comment-edit-save'));
    await waitFor(() => expect(screen.getByTestId('own-received-comment-edit-unavailable')).toBeTruthy());
    expect(container.querySelector('[data-testid="own-received-comment-edit-body"]')).toBeNull();
    expect(container.textContent).not.toContain('Visible once.');
    await fireEvent.click(row(container, C1).querySelector('[data-testid="own-asset-comment-withdraw"]')!);
    await waitFor(() => expect(rows(container).length).toBe(0));
  });

  it('a list or a text answered late for an earlier account is dropped, and no text is carried to the next account', async () => {
    signIn(bob, ['posts.comment']);
    const lateList = deferred();
    state.list = [lateList.promise, ok({ items: [{ id: C2, recorded_at: '2026-12-02T08:00:00Z' }] })];
    const { container } = render(MyAssetCommentsPage);
    await waitFor(() => expect(state.calls.length).toBe(1));
    signIn(carol, ['posts.comment']);
    await waitFor(() => expect(rows(container).map((r) => r.dataset.id)).toEqual([C2]));
    lateList.resolve(ok({ items: [{ id: C1, recorded_at: '2026-12-14T08:15:00Z' }] }));
    await settle();
    expect(rows(container).map((r) => r.dataset.id)).toEqual([C2]);
    // A text on its way when the account changes again is dropped.
    const lateText = deferred();
    state.read = [lateText.promise];
    state.list = [ok({ items: [{ id: C1, recorded_at: '2026-12-14T08:15:00Z' }] })];
    await fireEvent.click(screen.getByTestId('own-received-comment-edit'));
    await settle();
    signIn(bob, ['posts.comment']);
    await waitFor(() => expect(rows(container).map((r) => r.dataset.id)).toEqual([C1]));
    lateText.resolve(ok({ body: "Carol's text." }));
    await settle();
    expect(container.querySelector('[data-testid="own-received-comment-edit-body"]')).toBeNull();
    expect(container.textContent).not.toContain("Carol's text.");
  });
});
