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
//   - the editor (OwnCommentEditor, under each row): "Edit comment" only with
//     posts.comment; opening it reads that record's text (GET
//     .../comments/{id}) into the textarea only on a 200; a save sends the
//     trimmed {body} (PATCH, the same path) once, refusing a blank or too
//     long body before sending, and a 204 closes it with "Edit recorded";
//     a 404, 403 or 401 on opening or saving closes it with none of the text
//     left on the page, and the row can still be retracted; a transient
//     failure offers a retry; nothing is sent for an account no longer
//     signed in, and a late answer for an earlier account is dropped; the
//     same account losing posts.comment closes the editor and drops its text
//     and any late answer at once, its retraction staying available, and
//     only a new opening reads the text once the capability is back.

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
  // Queue of GET .../comments/{id} answers (each a value, a promise, or an Error to throw).
  read: [] as unknown[],
  readCalls: [] as { path: string; id: string | undefined }[],
  // Queue of PATCH .../comments/{id} answers.
  edit: [] as unknown[],
  editCalls: [] as { path: string; id: string | undefined; body: unknown }[],
}));

vi.mock('$api/client', () => ({
  api: {
    GET: async (path: string, opts?: { params?: { query?: { cursor?: string }; path?: { id?: string } } }) => {
      if (path === '/federation/received-posts') {
        return { data: { items: [] }, error: undefined, response: { status: 200 } };
      }
      if (path === '/federation/received-post-contributions/comments/{id}') {
        state.readCalls.push({ path, id: opts?.params?.path?.id });
        const next = await state.read.shift();
        if (next instanceof Error) throw next;
        return next;
      }
      state.listCalls.push({ path, cursor: opts?.params?.query?.cursor });
      const next = state.list.length > 1 ? state.list.shift() : state.list[0];
      return (await next) ?? { data: { items: [] }, error: undefined, response: { status: 200 } };
    },
    PATCH: async (path: string, opts?: { params?: { path?: { id?: string } }; body?: unknown }) => {
      state.editCalls.push({ path, id: opts?.params?.path?.id, body: opts?.body });
      const next = await state.edit.shift();
      if (next instanceof Error) throw next;
      return next;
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
  state.read = [];
  state.readCalls = [];
  state.edit = [];
  state.editCalls = [];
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
    // Without posts.comment no edit is offered, and no reply ever.
    expect(container.querySelectorAll('textarea, input').length).toBe(0);
    expect(container.querySelector('[data-testid="own-received-comment-edit"]')).toBeNull();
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

const READ = '/federation/received-post-contributions/comments/{id}';
const bodyOf = (body: string): Answer => ok({ body });
const carol = { ref: 8, username: 'carol' } as AuthUser;

function deferred(): { promise: Promise<Answer>; resolve: (a: Answer) => void } {
  let resolve!: (a: Answer) => void;
  const promise = new Promise<Answer>((r) => (resolve = r));
  return { promise, resolve };
}

const settle = () => new Promise((r) => setTimeout(r, 0));

function editorOf(container: HTMLElement, id: string): HTMLElement | null {
  const row = rows(container).find((r) => r.dataset.id === id);
  return row?.querySelector<HTMLElement>('[data-testid="own-received-comment-editor"]') ?? null;
}

function inRow(container: HTMLElement, id: string, testid: string): HTMLElement | null {
  const row = rows(container).find((r) => r.dataset.id === id);
  return row?.querySelector<HTMLElement>(`[data-testid="${testid}"]`) ?? null;
}

async function openEditor(container: HTMLElement, id: string): Promise<void> {
  await fireEvent.click(inRow(container, id, 'own-received-comment-edit')!);
}

describe('/account/received-posts/my-comments editor (rendered)', () => {
  beforeEach(() => {
    signIn(bob, ['posts.comment']);
    state.list = [ok({ items: [comment(C1, '2026-12-14T08:15:00Z'), comment(C2, '2026-12-01T08:00:00Z')] })];
  });

  it('offers Edit with posts.comment and prefills only that record\'s text on a 200', async () => {
    state.read = [bodyOf('  My comment as posted.  ')];
    const { container } = render(MyCommentsPage);
    await waitFor(() => expect(rows(container).length).toBe(2));
    expect(inRow(container, C1, 'own-received-comment-edit')?.textContent).toContain('account.received_posts.my_comments_edit');
    expect(container.querySelector('textarea')).toBeNull();
    expect(state.readCalls.length).toBe(0);
    await openEditor(container, C1);
    await waitFor(() => expect(inRow(container, C1, 'own-received-comment-edit-body')).not.toBeNull());
    expect(state.readCalls).toEqual([{ path: READ, id: C1 }]);
    const area = inRow(container, C1, 'own-received-comment-edit-body') as HTMLTextAreaElement;
    expect(area.value).toBe('  My comment as posted.  ');
    // Only this row opened.
    expect(inRow(container, C2, 'own-received-comment-edit-body')).toBeNull();
  });

  it('sends the trimmed body once and closes with the local "Edit recorded" after the 204', async () => {
    const pending = deferred();
    state.read = [bodyOf('Before.')];
    state.edit = [pending.promise];
    const { container } = render(MyCommentsPage);
    await waitFor(() => expect(rows(container).length).toBe(2));
    await openEditor(container, C1);
    const area = (await waitFor(() => inRow(container, C1, 'own-received-comment-edit-body')!)) as HTMLTextAreaElement;
    await fireEvent.input(area, { target: { value: '  After the edit.  ' } });
    const saveButton = inRow(container, C1, 'own-received-comment-edit-save') as HTMLButtonElement;
    await fireEvent.click(saveButton);
    await fireEvent.click(saveButton);
    expect(state.editCalls).toEqual([{ path: READ, id: C1, body: { body: 'After the edit.' } }]);
    expect(saveButton.textContent).toContain('account.received_posts.like_sending');
    pending.resolve(done());
    await waitFor(() => expect(inRow(container, C1, 'own-received-comment-edit-recorded')).not.toBeNull());
    const status = inRow(container, C1, 'own-received-comment-edit-recorded')!;
    expect(status.getAttribute('role')).toBe('status');
    expect(status.textContent?.trim()).toBe('account.received_posts.my_comments_edit_recorded');
    expect(inRow(container, C1, 'own-received-comment-edit-body')).toBeNull();
    // The list itself is unchanged: both rows, plain times, no text.
    expect(ids(container)).toEqual([C1, C2]);
    expect(container.textContent).not.toContain('After the edit.');
  });

  it('refuses a blank or too long body before sending', async () => {
    state.read = [bodyOf('Text.')];
    const { container } = render(MyCommentsPage);
    await waitFor(() => expect(rows(container).length).toBe(2));
    await openEditor(container, C1);
    const area = (await waitFor(() => inRow(container, C1, 'own-received-comment-edit-body')!)) as HTMLTextAreaElement;
    for (const [value, key] of [
      ['   ', 'account.received_posts.my_comments_edit_required'],
      ['x'.repeat(10001), 'account.received_posts.my_comments_edit_too_long'],
    ] as const) {
      await fireEvent.input(area, { target: { value } });
      await fireEvent.click(inRow(container, C1, 'own-received-comment-edit-save')!);
      await waitFor(() => expect(inRow(container, C1, 'own-received-comment-edit-invalid')?.textContent).toContain(key));
    }
    expect(state.editCalls.length).toBe(0);
  });

  it('a 404 on opening shows no text and leaves the retraction available', async () => {
    state.read = [refused(404, 'comment not found')];
    state.retract = [done()];
    const { container } = render(MyCommentsPage);
    await waitFor(() => expect(rows(container).length).toBe(2));
    await openEditor(container, C1);
    await waitFor(() => expect(inRow(container, C1, 'own-received-comment-edit-unavailable')).not.toBeNull());
    expect(container.querySelector('textarea')).toBeNull();
    expect(inRow(container, C1, 'own-received-comment-edit-unavailable')?.textContent).toContain('account.received_posts.my_comments_edit_unavailable');
    await fireEvent.click(retractButton(container, C1));
    await waitFor(() => expect(ids(container)).toEqual([C2]));
    expect(state.retractCalls).toEqual([{ path: RETRACT, id: C1 }]);
  });

  it('access lost after the editor opened (403 or 401 on saving) drops the shown text', async () => {
    for (const status of [403, 401]) {
      state.read = [bodyOf('Secret earlier text.')];
      state.edit = [refused(status, 'refused')];
      const { container, unmount } = render(MyCommentsPage);
      await waitFor(() => expect(rows(container).length).toBe(2));
      await openEditor(container, C1);
      const area = (await waitFor(() => inRow(container, C1, 'own-received-comment-edit-body')!)) as HTMLTextAreaElement;
      expect(area.value).toBe('Secret earlier text.');
      await fireEvent.input(area, { target: { value: 'Typed after.' } });
      await fireEvent.click(inRow(container, C1, 'own-received-comment-edit-save')!);
      await waitFor(() => expect(inRow(container, C1, 'own-received-comment-edit-unavailable')).not.toBeNull());
      expect(container.querySelector('textarea')).toBeNull();
      expect(container.innerHTML).not.toContain('Secret earlier text.');
      expect(container.innerHTML).not.toContain('Typed after.');
      expect(retractButton(container, C1).disabled).toBe(false);
      unmount();
    }
  });

  it('a transient failure keeps what is there and offers a retry', async () => {
    state.read = [refused(500, 'boom'), bodyOf('Loaded on retry.')];
    state.edit = [new Error('network down'), done()];
    const { container } = render(MyCommentsPage);
    await waitFor(() => expect(rows(container).length).toBe(2));
    await openEditor(container, C1);
    await waitFor(() => expect(inRow(container, C1, 'own-received-comment-edit-error')).not.toBeNull());
    expect(container.querySelector('textarea')).toBeNull();
    await fireEvent.click(inRow(container, C1, 'own-received-comment-edit-retry')!);
    const area = (await waitFor(() => inRow(container, C1, 'own-received-comment-edit-body')!)) as HTMLTextAreaElement;
    expect(area.value).toBe('Loaded on retry.');
    await fireEvent.input(area, { target: { value: 'Edited.' } });
    await fireEvent.click(inRow(container, C1, 'own-received-comment-edit-save')!);
    await waitFor(() => expect(inRow(container, C1, 'own-received-comment-edit-error')).not.toBeNull());
    // The draft is kept for the retry.
    expect((inRow(container, C1, 'own-received-comment-edit-body') as HTMLTextAreaElement).value).toBe('Edited.');
    await fireEvent.click(inRow(container, C1, 'own-received-comment-edit-retry')!);
    await waitFor(() => expect(inRow(container, C1, 'own-received-comment-edit-recorded')).not.toBeNull());
    expect(state.editCalls.map((c) => c.body)).toEqual([{ body: 'Edited.' }, { body: 'Edited.' }]);
  });

  it('sends nothing for an account no longer signed in and drops a late text for the earlier account', async () => {
    state.read = [bodyOf('Bob text.')];
    const { container } = render(MyCommentsPage);
    await waitFor(() => expect(rows(container).length).toBe(2));
    await openEditor(container, C1);
    await waitFor(() => expect(inRow(container, C1, 'own-received-comment-edit-body')).not.toBeNull());
    const saveButton = inRow(container, C1, 'own-received-comment-edit-save')!;
    // The account changes and Save is clicked in the same synchronous turn, so no effect has run yet.
    auth.user = carol;
    await fireEvent.click(saveButton);
    expect(state.editCalls.length).toBe(0);
    await settle();
    expect(container.innerHTML).not.toContain('Bob text.');

    // A text still on its way when the account changes is dropped.
    const late = deferred();
    state.read = [late.promise];
    state.list = [ok({ items: [comment(C1, '2026-12-14T08:15:00Z')] }), ok({ items: [comment(C3, '2026-12-10T08:00:00Z')] })];
    signIn(bob, ['posts.comment']);
    // bob's own list (only C1) has loaded, not carol's rows still on the page.
    await waitFor(() => expect(ids(container)).toEqual([C1]));
    await waitFor(() => expect(inRow(container, C1, 'own-received-comment-edit')).not.toBeNull());
    await openEditor(container, C1);
    signIn(carol, ['posts.comment']);
    await waitFor(() => expect(ids(container)).toEqual([C3]));
    late.resolve(bodyOf('Late bob text.'));
    await settle();
    expect(container.innerHTML).not.toContain('Late bob text.');
    expect(container.querySelector('textarea')).toBeNull();
  });

  it('the same account losing posts.comment closes an open editor at once, keeps the retraction, and only a new opening reads again', async () => {
    state.read = [bodyOf('Private earlier text.'), bodyOf('Fresh text.')];
    state.retract = [done()];
    const { container } = render(MyCommentsPage);
    await waitFor(() => expect(rows(container).length).toBe(2));
    await openEditor(container, C1);
    const area = (await waitFor(() => inRow(container, C1, 'own-received-comment-edit-body')!)) as HTMLTextAreaElement;
    await fireEvent.input(area, { target: { value: 'Draft typed before.' } });
    // Same account, the capability gone.
    auth.caps = [];
    await waitFor(() => expect(container.querySelector('textarea')).toBeNull());
    expect(container.innerHTML).not.toContain('Private earlier text.');
    expect(container.innerHTML).not.toContain('Draft typed before.');
    expect(inRow(container, C1, 'own-received-comment-edit')).toBeNull();
    expect(state.editCalls.length).toBe(0);
    // The capability back: a new opening reads the text again, no old draft.
    auth.caps = ['posts.comment'];
    await waitFor(() => expect(inRow(container, C1, 'own-received-comment-edit')).not.toBeNull());
    expect(container.querySelector('textarea')).toBeNull();
    await openEditor(container, C1);
    const again = (await waitFor(() => inRow(container, C1, 'own-received-comment-edit-body')!)) as HTMLTextAreaElement;
    expect(again.value).toBe('Fresh text.');
    expect(state.readCalls.map((c) => c.id)).toEqual([C1, C1]);
    // Without the capability its own retraction still works.
    auth.caps = [];
    await waitFor(() => expect(container.querySelector('textarea')).toBeNull());
    await fireEvent.click(retractButton(container, C1));
    await waitFor(() => expect(ids(container)).toEqual([C2]));
    expect(state.retractCalls).toEqual([{ path: RETRACT, id: C1 }]);
  });

  it('a text or an edit result still on its way when the same account loses posts.comment is dropped', async () => {
    const lateRead = deferred();
    state.read = [lateRead.promise];
    const { container } = render(MyCommentsPage);
    await waitFor(() => expect(rows(container).length).toBe(2));
    await openEditor(container, C1);
    expect(state.readCalls.length).toBe(1);
    auth.caps = [];
    await settle();
    lateRead.resolve(bodyOf('Late private text.'));
    await settle();
    expect(container.querySelector('textarea')).toBeNull();
    expect(container.innerHTML).not.toContain('Late private text.');

    // An edit on its way: its late 204 shows nothing and leaves nothing open.
    auth.caps = ['posts.comment'];
    const lateSave = deferred();
    state.read = [bodyOf('Text.')];
    state.edit = [lateSave.promise];
    await waitFor(() => expect(inRow(container, C1, 'own-received-comment-edit')).not.toBeNull());
    await openEditor(container, C1);
    const area = (await waitFor(() => inRow(container, C1, 'own-received-comment-edit-body')!)) as HTMLTextAreaElement;
    await fireEvent.input(area, { target: { value: 'Edited.' } });
    await fireEvent.click(inRow(container, C1, 'own-received-comment-edit-save')!);
    expect(state.editCalls.length).toBe(1);
    auth.caps = [];
    await waitFor(() => expect(container.querySelector('textarea')).toBeNull());
    lateSave.resolve(done());
    await settle();
    expect(inRow(container, C1, 'own-received-comment-edit-recorded')).toBeNull();
    expect(container.innerHTML).not.toContain('Edited.');
    expect(retractButton(container, C1).disabled).toBe(false);
  });
});
