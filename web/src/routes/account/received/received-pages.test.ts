// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// #1574 /account/received and /account/received/[id]: RENDERED-DOM
// assertions against a mocked API. What must hold on the page: an entry
// links to its detail; the sender's claims are labelled declared and the
// detected type is shown beside the declared one; only a verified
// original's size and SHA-256 read as verified here, every other file's
// as declared; the download link is offered only when the server says
// the original is available, at the API's original URL; a refused record
// (404) renders "not available", never a partial page; a withdrawn one
// (410, #1575) renders the withdrawal notice and nothing of the record;
// and when the id
// changes under a mounted view (a client navigation between two received
// assets), the previous record and its link disappear at once and a late
// answer for the old id never overwrites the new one. The caller's own
// Like of the asset (#1608) is read after the record, for the same id and
// account, and its one action (Like with posts.like, Withdraw like for a
// recorded Like) changes it only after the server's 204; refusals, failed
// reads and late answers for an earlier id or account never show a stale
// record or a guessed state. With no signed-in account nothing is read or
// shown; a Like state answered 404 and a withdrawn Like both read the record
// again, once, before showing it, its state or a notice. That one reread
// belongs to one chain of reads: a later retry or Like action gets its own.

import { fireEvent, render, screen, waitFor } from '@testing-library/svelte';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';

import { auth, type AuthUser } from '$stores/auth.svelte';

const ID = '7d6f1c2a-3b4e-4f5a-8b9c-0d1e2f3a4b5c';
const ID2 = '0a1b2c3d-4e5f-4a6b-8c7d-9e0f1a2b3c4d';

function summary(id: string, name: string) {
  return {
    id,
    peer_id: '11111111-2222-4333-8444-555555555555',
    peer_url: 'https://studio-a.example',
    peer_name: 'Studio A',
    origin_asset_uri: `https://studio-a.example/assets/${id}`,
    version_uri: `https://studio-a.example/assets/${id}/versions/1`,
    version_number: 1,
    sensitivity: 'public',
    received_at: '2026-11-20T10:00:00Z',
    completed_at: '2026-11-20T10:01:00Z',
    original: {
      position: 0,
      role: 'original',
      sha256: 'ab'.repeat(32),
      size_bytes: 2048,
      declared_media_type: 'image/jpeg',
      declared_original_filename: name,
      detected_media_type: 'image/png',
      detected_by: 'net/http.DetectContentType',
      state: 'verified',
    },
  };
}

function detailOf(id: string, name: string, extra: Record<string, unknown> = {}) {
  const s = summary(id, name);
  return {
    asset: s,
    activity_uri: 'https://studio-a.example/activities/1',
    actor_uri: 'https://studio-a.example/users/alice',
    files: [s.original],
    declared: {},
    original_available: true,
    ...extra,
  };
}

type Answer = { data?: unknown; error?: unknown; response: { status: number } };
const ok = (data: unknown): Answer => ({ data, error: undefined, response: { status: 200 } });
const gone = (): Answer => ({ data: undefined, error: { error: 'received asset not found' }, response: { status: 404 } });

type ListQuery = { limit?: number; cursor?: string; q?: string };

const state = vi.hoisted(() => ({
  list: [] as unknown[],
  // When set, the list GET answers this (a value or a promise) for the query.
  listAnswer: null as null | ((q: ListQuery) => unknown),
  listAsked: [] as ListQuery[],
  // id -> the answer (or a promise of it) the detail GET returns, or a
  // queue of them (the last repeats).
  detail: new Map<string, Answer | Promise<Answer> | (Answer | Promise<Answer>)[]>(),
  asked: [] as string[],
  // id -> queue of GET .../like answers (the last repeats); none means {liked: false}.
  like: new Map<string, unknown[]>(),
  likeAsked: [] as string[],
  // Queue of POST and DELETE .../like answers, and the calls made.
  likeAnswers: [] as unknown[],
  likeCalls: [] as { method: string; path: string; id: string | undefined }[],
  // Queue of POST .../comments answers, and the calls made with their bodies.
  commentAnswers: [] as unknown[],
  commentCalls: [] as { id: string | undefined; body: unknown }[],
  page: { params: { id: '7d6f1c2a-3b4e-4f5a-8b9c-0d1e2f3a4b5c' }, url: new URL('http://x/account/received') },
  gotos: [] as { url: string; opts: unknown }[],
  // The afterNavigate callbacks of the mounted page.
  after: [] as (() => void)[],
  // What goto does with a navigation: commits it, rejects it (a failed or
  // aborted navigation), resolves without committing it (a cancelled one),
  // or holds it until the test releases it.
  navMode: 'commit' as 'commit' | 'reject' | 'cancel' | 'hold',
  held: [] as (() => void)[],
  // A navigation committing to url, as SvelteKit does it for goto, a link
  // or back and forward: the address changes, then afterNavigate runs.
  commit(url: string): void {
    this.page.url = new URL(url, this.page.url);
    for (const fn of this.after) fn();
  },
}));

vi.mock('$api/client', () => ({
  api: {
    GET: async (path: string, opts?: { params?: { path?: { id?: string }; query?: ListQuery } }) => {
      if (path === '/federation/received-assets') {
        const q = { ...(opts?.params?.query ?? {}) };
        state.listAsked.push(q);
        if (state.listAnswer) return await state.listAnswer(q);
        return { data: { items: state.list }, error: undefined, response: { status: 200 } };
      }
      if (path === '/federation/received-assets/{id}/like') {
        const id = opts?.params?.path?.id ?? '';
        state.likeAsked.push(id);
        const q = state.like.get(id);
        if (!q || q.length === 0) return { data: { liked: false }, error: undefined, response: { status: 200 } };
        return await (q.length > 1 ? q.shift() : q[0]);
      }
      const id = opts?.params?.path?.id ?? '';
      state.asked.push(id);
      const next = state.detail.get(id);
      if (Array.isArray(next)) return (await (next.length > 1 ? next.shift() : next[0])) ?? gone();
      return (await next) ?? gone();
    },
    POST: async (path: string, opts?: { params?: { path?: { id?: string } }; body?: unknown }) => {
      if (path === '/federation/received-assets/{id}/comments') {
        state.commentCalls.push({ id: opts?.params?.path?.id, body: opts?.body });
        return await state.commentAnswers.shift();
      }
      state.likeCalls.push({ method: 'POST', path, id: opts?.params?.path?.id });
      return await state.likeAnswers.shift();
    },
    DELETE: async (path: string, opts?: { params?: { path?: { id?: string } } }) => {
      state.likeCalls.push({ method: 'DELETE', path, id: opts?.params?.path?.id });
      return await state.likeAnswers.shift();
    },
  },
}));

vi.mock('$app/state', () => ({ page: state.page }));

// SvelteKit runs an afterNavigate callback once the page has mounted and
// again after each navigation that commits. goto is recorded and, per
// state.navMode, commits (the address changes, then the callbacks run),
// rejects, resolves without committing, or waits to be released.
vi.mock('$app/navigation', () => ({
  afterNavigate: (fn: () => void) => {
    state.after.push(fn);
    queueMicrotask(fn);
  },
  goto: (url: string, opts?: unknown): Promise<void> => {
    state.gotos.push({ url, opts });
    switch (state.navMode) {
      case 'reject':
        return Promise.reject(new Error('navigation aborted'));
      case 'cancel':
        return Promise.resolve();
      case 'hold':
        return new Promise<void>((resolve) =>
          state.held.push(() => {
            state.commit(url);
            resolve();
          }),
        );
      default:
        state.commit(url);
        return Promise.resolve();
    }
  },
}));

vi.mock('$stores/lang.svelte', () => ({ t: (key: string) => key }));

import ListPage from './+page.svelte';
import DetailPage from './[id]/+page.svelte';
import ReceivedAssetView from '$lib/received/ReceivedAssetView.svelte';
import ReceivedMetadata from '$lib/received/ReceivedMetadata.svelte';
import type { ReceivedAssetCurrentMetadata } from '$lib/received/received';

function deferred(): { promise: Promise<Answer>; resolve: (a: Answer) => void } {
  let resolve!: (a: Answer) => void;
  const promise = new Promise<Answer>((r) => (resolve = r));
  return { promise, resolve };
}

beforeEach(() => {
  state.list = [];
  state.listAnswer = null;
  state.listAsked = [];
  state.detail = new Map();
  state.asked = [];
  state.page.url = new URL('http://x/account/received');
  state.gotos = [];
  state.after = [];
  state.navMode = 'commit';
  state.held = [];
  state.like = new Map();
  state.likeAsked = [];
  state.likeAnswers = [];
  state.likeCalls = [];
  state.commentAnswers = [];
  state.commentCalls = [];
  // The view reads a record only for a signed-in account: by default a
  // reader with no capabilities, so it offers no Like action.
  auth.user = { ref: 1, username: 'reader' } as AuthUser;
  auth.caps = [];
  auth.capsStatus = 'resolved';
});

afterEach(() => {
  auth.user = null;
  auth.caps = [];
});

describe('/account/received (rendered)', () => {
  it('links each received asset to its detail and names its sender', async () => {
    state.list = [summary(ID, 'harbour.jpg')];
    const { container } = render(ListPage);
    await waitFor(() => expect(container.querySelector('[data-testid="received-item"]')).not.toBeNull());
    const a = container.querySelector<HTMLAnchorElement>('[data-testid="received-item"]');
    expect(a?.getAttribute('href')).toBe(`/account/received/${ID}`);
    expect(a?.textContent).toContain('harbour.jpg');
    expect(a?.textContent).toContain('Studio A');
    expect(a?.textContent).toContain('image/png');
  });

  it('says so when nothing was received', async () => {
    render(ListPage);
    await waitFor(() => expect(screen.getByTestId('received-empty')).toBeTruthy());
  });

  it('links to the own comments on received assets (#1608), apart from the received-post pages', async () => {
    render(ListPage);
    await waitFor(() => expect(screen.getByTestId('received-empty')).toBeTruthy());
    const link = screen.getByTestId('received-my-comments-link') as HTMLAnchorElement;
    expect(link.getAttribute('href')).toBe('/account/received/my-comments');
    expect(link.textContent).toContain('account.received_posts.my_comments_link');
  });

  it('states once what can be done with shared items (#1608), also with nothing received', async () => {
    const { container } = render(ListPage);
    await waitFor(() => expect(screen.getByTestId('received-empty')).toBeTruthy());
    const notes = container.querySelectorAll('[data-testid="received-support-note"]');
    expect(notes.length).toBe(1);
    expect(notes[0].textContent).toBe('account.received.support_note');
    expect(notes[0].closest('header')).not.toBeNull();
  });

  it('links to the own Likes of received assets (#1608) even with nothing received, apart from the received-post My likes', async () => {
    render(ListPage);
    await waitFor(() => expect(screen.getByTestId('received-empty')).toBeTruthy());
    const link = screen.getByTestId('received-my-likes-link') as HTMLAnchorElement;
    expect(link.getAttribute('href')).toBe('/account/received/my-likes');
    expect(link.textContent).toContain('account.received_posts.my_likes_link');
  });

  it('links to the own annotations of received assets (#1578) even with nothing received, beside the likes and comments', async () => {
    render(ListPage);
    await waitFor(() => expect(screen.getByTestId('received-empty')).toBeTruthy());
    const link = screen.getByTestId('received-my-annotations-link') as HTMLAnchorElement;
    expect(link.getAttribute('href')).toBe('/account/received/my-annotations');
    expect(link.textContent).toContain('account.received.my_annotations_link');
    expect(link.parentElement).toBe(screen.getByTestId('received-my-comments-link').parentElement);
  });
});

// The page's search reads its query only from the committed address: a
// navigation the mock does not commit (rejected, cancelled or still held)
// must leave the shown results, and their next page, with the old address.
describe('/account/received search (rendered, #1575)', () => {
  const answer = (items: unknown[], next: string | null = null): Answer => ({
    data: { items, next_cursor: next },
    error: undefined,
    response: { status: 200 },
  });
  const refused = (reason: string): Answer => ({ data: undefined, error: { error: reason }, response: { status: 400 } });
  const ids = (c: HTMLElement) =>
    [...c.querySelectorAll<HTMLAnchorElement>('[data-testid="received-item"]')].map((a) => a.getAttribute('href'));
  const box = (c: HTMLElement) => c.querySelector<HTMLInputElement>('[data-testid="received-search-input"]');
  const clearButton = (c: HTMLElement) => c.querySelector<HTMLButtonElement>('[data-testid="received-search-clear"]');
  const settle = () => new Promise((r) => setTimeout(r, 0));

  async function submit(c: HTMLElement, text: string): Promise<void> {
    const input = box(c);
    expect(input).not.toBeNull();
    await fireEvent.input(input as HTMLInputElement, { target: { value: text } });
    await fireEvent.submit(c.querySelector('[data-testid="received-search"]') as HTMLFormElement);
  }

  it('has a labelled search box with no length attribute, and no clear button without a query', async () => {
    const { container } = render(ListPage);
    await waitFor(() => expect(state.listAsked.length).toBe(1));
    const input = box(container);
    expect(input?.hasAttribute('maxlength')).toBe(false);
    expect(input?.getAttribute('type')).toBe('search');
    expect(screen.getByLabelText('account.received.search_label')).toBe(input);
    expect(container.querySelector('[data-testid="received-search"]')?.getAttribute('role')).toBe('search');
    expect(clearButton(container)).toBeNull();
    expect(state.listAsked).toEqual([{ limit: 50 }]);
  });

  it('submitting navigates with the trimmed q, keeping the other parameters and the fragment, and loads it once committed', async () => {
    state.page.url = new URL('http://x/account/received?tab=mine&sort=new%20est#frag');
    state.listAnswer = (q) => answer(q.q === 'harbour dusk' ? [summary(ID, 'harbour.jpg')] : [summary(ID, 'harbour.jpg'), summary(ID2, 'other.png')]);
    const { container } = render(ListPage);
    await waitFor(() => expect(ids(container)).toHaveLength(2));
    await submit(container, '  harbour dusk  ');
    await waitFor(() => expect(ids(container)).toEqual([`/account/received/${ID}`]));
    expect(state.gotos).toEqual([{ url: '/account/received?tab=mine&sort=new%20est&q=harbour%20dusk#frag', opts: { reset: false } }]);
    expect(state.page.url.searchParams.get('q')).toBe('harbour dusk');
    expect(state.listAsked).toEqual([{ limit: 50 }, { limit: 50, q: 'harbour dusk' }]);
    // Submitting the committed query again neither navigates nor reloads.
    await submit(container, 'harbour dusk ');
    await settle();
    expect(state.gotos).toHaveLength(1);
    expect(state.listAsked).toHaveLength(2);
  });

  it('a new query replaces q in place and leaves everything else in the address as it was', async () => {
    state.page.url = new URL('http://x/account/received?tab=mine&q=old&view=list#frag');
    state.listAnswer = () => answer([]);
    const { container } = render(ListPage);
    await waitFor(() => expect(state.listAsked).toEqual([{ limit: 50, q: 'old' }]));
    await submit(container, 'new & more');
    await waitFor(() => expect(state.listAsked.at(-1)).toEqual({ limit: 50, q: 'new & more' }));
    expect(state.gotos.map((g) => g.url)).toEqual(['/account/received?tab=mine&q=new%20%26%20more&view=list#frag']);
  });

  it('a q in the URL loads that search, says when nothing matches, and Clear returns to the full list keeping the rest of the address', async () => {
    state.page.url = new URL('http://x/account/received?q=nothing%20here&tab=mine#frag');
    state.listAnswer = (q) => answer(q.q ? [] : [summary(ID, 'harbour.jpg')]);
    const { container } = render(ListPage);
    await waitFor(() => expect(container.querySelector('[data-testid="received-search-empty"]')).not.toBeNull());
    expect(container.querySelector('[data-testid="received-empty"]')).toBeNull();
    expect(state.listAsked[0]).toEqual({ limit: 50, q: 'nothing here' });
    expect(box(container)?.value).toBe('nothing here');
    await fireEvent.click(clearButton(container) as HTMLButtonElement);
    await waitFor(() => expect(ids(container)).toEqual([`/account/received/${ID}`]));
    expect(state.gotos.map((g) => g.url)).toEqual(['/account/received?tab=mine#frag']);
    expect(state.listAsked.at(-1)).toEqual({ limit: 50 });
    expect(box(container)?.value).toBe('');
    expect(clearButton(container)).toBeNull();
  });

  it('back and forward load the query of the address they commit, with no navigation of their own', async () => {
    state.listAnswer = (q) => answer(q.q === 'harbour' ? [summary(ID, 'harbour.jpg')] : [summary(ID, 'harbour.jpg'), summary(ID2, 'other.png')]);
    const { container } = render(ListPage);
    await waitFor(() => expect(ids(container)).toHaveLength(2));
    await submit(container, 'harbour');
    await waitFor(() => expect(ids(container)).toHaveLength(1));
    state.commit('/account/received'); // back
    await waitFor(() => expect(ids(container)).toHaveLength(2));
    expect(box(container)?.value).toBe('');
    expect(clearButton(container)).toBeNull();
    state.commit('/account/received?q=harbour'); // forward
    await waitFor(() => expect(ids(container)).toHaveLength(1));
    expect(box(container)?.value).toBe('harbour');
    expect(state.listAsked).toEqual([{ limit: 50 }, { limit: 50, q: 'harbour' }, { limit: 50 }, { limit: 50, q: 'harbour' }]);
    expect(state.gotos).toHaveLength(1);
  });

  it('a rejected navigation leaves the results of the address still shown, and asks for nothing', async () => {
    state.listAnswer = (q) => answer(q.q ? [summary(ID2, 'night.png')] : [summary(ID, 'harbour.jpg')]);
    const { container } = render(ListPage);
    await waitFor(() => expect(ids(container)).toEqual([`/account/received/${ID}`]));
    state.navMode = 'reject';
    await submit(container, 'night');
    await settle();
    expect(state.gotos.map((g) => g.url)).toEqual(['/account/received?q=night']);
    expect(state.page.url.search).toBe('');
    expect(state.listAsked).toEqual([{ limit: 50 }]);
    expect(ids(container)).toEqual([`/account/received/${ID}`]);
    expect(container.querySelector('[role="alert"]')).toBeNull();
    expect(clearButton(container)).toBeNull();
    // Trying again once navigation works loads the query.
    state.navMode = 'commit';
    await submit(container, 'night');
    await waitFor(() => expect(ids(container)).toEqual([`/account/received/${ID2}`]));
  });

  it('a cancelled navigation keeps the results and their next page with the old address', async () => {
    state.page.url = new URL('http://x/account/received?q=harbour');
    state.listAnswer = (q) =>
      q.cursor === 'c1' ? answer([summary(ID2, 'harbour-2.png')]) : answer(q.q === 'harbour' ? [summary(ID, 'harbour.jpg')] : [], q.q === 'harbour' ? 'c1' : null);
    const { container } = render(ListPage);
    await waitFor(() => expect(ids(container)).toHaveLength(1));
    state.navMode = 'cancel';
    await submit(container, 'night');
    await settle();
    expect(state.gotos).toHaveLength(1);
    expect(state.listAsked).toEqual([{ limit: 50, q: 'harbour' }]);
    expect(ids(container)).toEqual([`/account/received/${ID}`]);
    expect(clearButton(container)).not.toBeNull();
    await fireEvent.click(screen.getByText('account.received.load_more'));
    await waitFor(() => expect(ids(container)).toHaveLength(2));
    expect(state.listAsked.at(-1)).toEqual({ limit: 50, cursor: 'c1', q: 'harbour' });
  });

  it('while a navigation is pending the old results stay, and the new query loads only when it commits', async () => {
    state.listAnswer = (q) => answer(q.q === 'night' ? [summary(ID2, 'night.png')] : [summary(ID, 'harbour.jpg')]);
    const { container } = render(ListPage);
    await waitFor(() => expect(ids(container)).toEqual([`/account/received/${ID}`]));
    state.navMode = 'hold';
    await submit(container, 'night');
    await settle();
    expect(state.listAsked).toEqual([{ limit: 50 }]);
    expect(ids(container)).toEqual([`/account/received/${ID}`]);
    state.held.shift()?.();
    await waitFor(() => expect(ids(container)).toEqual([`/account/received/${ID2}`]));
    expect(state.listAsked.at(-1)).toEqual({ limit: 50, q: 'night' });
  });

  it('a committed new query drops the old results at once, and a late answer for the old query never replaces the new one', async () => {
    const slow = deferred();
    state.listAnswer = (q) => (q.q === 'old' ? slow.promise : answer(q.q === 'new' ? [summary(ID2, 'new.png')] : [summary(ID, 'first.jpg')]));
    const { container } = render(ListPage);
    await waitFor(() => expect(ids(container)).toEqual([`/account/received/${ID}`]));
    await submit(container, 'old');
    await waitFor(() => expect(ids(container)).toEqual([]));
    expect(screen.getByText('common.loading')).toBeTruthy();
    await submit(container, 'new');
    await waitFor(() => expect(ids(container)).toEqual([`/account/received/${ID2}`]));
    slow.resolve(answer([summary(ID, 'old.jpg')]));
    await settle();
    expect(ids(container)).toEqual([`/account/received/${ID2}`]);
    expect(container.textContent).not.toContain('old.jpg');
  });

  it('a late first page for an address left by back never replaces the page it went back to', async () => {
    const slow = deferred();
    state.listAnswer = (q) => (q.q === 'slow' ? slow.promise : answer([summary(ID, 'all.jpg')]));
    const { container } = render(ListPage);
    await waitFor(() => expect(ids(container)).toHaveLength(1));
    await submit(container, 'slow');
    await waitFor(() => expect(ids(container)).toEqual([]));
    state.commit('/account/received'); // back
    await waitFor(() => expect(ids(container)).toEqual([`/account/received/${ID}`]));
    slow.resolve(answer([summary(ID2, 'slow.png')]));
    await settle();
    expect(ids(container)).toEqual([`/account/received/${ID}`]);
  });

  it('load more keeps the committed query and appends its next page', async () => {
    state.page.url = new URL('http://x/account/received?q=harbour');
    state.listAnswer = (q) =>
      q.cursor === 'c1' ? answer([summary(ID2, 'harbour-2.png')]) : answer([summary(ID, 'harbour.jpg')], 'c1');
    const { container } = render(ListPage);
    await waitFor(() => expect(ids(container)).toHaveLength(1));
    await fireEvent.click(screen.getByText('account.received.load_more'));
    await waitFor(() => expect(ids(container)).toHaveLength(2));
    expect(state.listAsked).toEqual([
      { limit: 50, q: 'harbour' },
      { limit: 50, cursor: 'c1', q: 'harbour' },
    ]);
  });

  it('a next page loaded for an older query is never appended once the query changes', async () => {
    const more = deferred();
    state.page.url = new URL('http://x/account/received?q=harbour');
    state.listAnswer = (q) =>
      q.cursor === 'c1' ? more.promise : answer(q.q === 'night' ? [summary(ID2, 'night.png')] : [summary(ID, 'harbour.jpg')], q.q === 'harbour' ? 'c1' : null);
    const { container } = render(ListPage);
    await waitFor(() => expect(ids(container)).toHaveLength(1));
    await fireEvent.click(screen.getByText('account.received.load_more'));
    await submit(container, 'night');
    await waitFor(() => expect(ids(container)).toEqual([`/account/received/${ID2}`]));
    more.resolve(answer([summary(ID, 'harbour-older.jpg')]));
    await settle();
    expect(ids(container)).toEqual([`/account/received/${ID2}`]);
    expect(container.textContent).not.toContain('harbour-older.jpg');
    expect(screen.queryByText('account.received.load_more')).toBeNull();
  });

  it('an explicitly empty q is sent as it is and answered by the server, unlike an absent one, and Clear removes it', async () => {
    state.page.url = new URL('http://x/account/received?q=');
    state.listAnswer = (q) => ('q' in q ? refused('q must be 1 to 200 characters') : answer([summary(ID, 'harbour.jpg')]));
    const { container } = render(ListPage);
    await waitFor(() => expect(screen.getByRole('alert').textContent).toContain('q must be 1 to 200 characters'));
    expect(state.listAsked).toEqual([{ limit: 50, q: '' }]);
    expect(clearButton(container)).not.toBeNull();
    await fireEvent.click(clearButton(container) as HTMLButtonElement);
    await waitFor(() => expect(ids(container)).toEqual([`/account/received/${ID}`]));
    expect(state.gotos.map((g) => g.url)).toEqual(['/account/received']);
    expect(state.listAsked.at(-1)).toEqual({ limit: 50 });
  });

  it("a refused query shows the server's reason, and a blank box clears the filter", async () => {
    state.page.url = new URL('http://x/account/received?q=x');
    state.listAnswer = (q) => (q.q ? refused('q must be 1 to 200 characters') : answer([summary(ID, 'harbour.jpg')]));
    const { container } = render(ListPage);
    await waitFor(() => expect(screen.getByRole('alert').textContent).toContain('q must be 1 to 200 characters'));
    await submit(container, '   ');
    await waitFor(() => expect(ids(container)).toEqual([`/account/received/${ID}`]));
    expect(state.gotos.map((g) => g.url)).toEqual(['/account/received']);
    expect(state.listAsked.at(-1)).toEqual({ limit: 50 });
  });

  it('a query of 200 characters outside the Basic Multilingual Plane is sent whole', async () => {
    const q = '😀𝄞'.repeat(100);
    expect([...q]).toHaveLength(200);
    expect(q.length).toBe(400);
    state.listAnswer = (asked) => answer(asked.q === q ? [summary(ID2, 'emoji.png')] : [summary(ID, 'harbour.jpg')]);
    const { container } = render(ListPage);
    await waitFor(() => expect(ids(container)).toEqual([`/account/received/${ID}`]));
    await submit(container, ` ${q} `);
    await waitFor(() => expect(ids(container)).toEqual([`/account/received/${ID2}`]));
    expect(box(container)?.value).toBe(q);
    expect(state.gotos.map((g) => g.url)).toEqual([`/account/received?q=${encodeURIComponent(q)}`]);
    expect(state.page.url.searchParams.get('q')).toBe(q);
    expect(state.listAsked.at(-1)).toEqual({ limit: 50, q });
  });
});

describe('/account/received/[id] (rendered)', () => {
  it('labels the claims, shows the detected type, and offers the original when available', async () => {
    state.detail.set(
      ID,
      ok(detailOf(ID, 'harbour.jpg', {
        declared: { rights: 'http://rightsstatements.org/vocab/InC/1.0/', description: { title: 'Harbour at dusk' } },
      })),
    );
    const { container } = render(DetailPage);
    await waitFor(() => expect(screen.getByTestId('received-title')).toBeTruthy());
    const download = container.querySelector<HTMLAnchorElement>('[data-testid="received-download"]');
    expect(download?.getAttribute('href')).toBe(`/api/v1/federation/received-assets/${ID}/original`);
    expect(screen.getByTestId('received-detected').textContent).toContain('image/png');
    expect(screen.getByTestId('received-files').textContent).toContain('image/jpeg');
    expect(screen.getByTestId('received-claims').textContent).toContain('rightsstatements.org');
    expect(container.textContent).toContain('account.received.declared_label');
    expect(screen.getByTestId('received-source').textContent).toBe(`https://studio-a.example/assets/${ID}`);
  });

  // #1577 S1: the baseline claims a peer sends are untrusted text. Markup
  // in them is never an element, and a URI-looking value is never a link.
  it('renders sent markup and URIs in the claims as plain text, never as elements or links', async () => {
    const title = '<img src=x onerror="window.__pwned=1"> Harbour';
    const statement = '<a href="javascript:alert(3)">Studio A</a>';
    state.detail.set(
      ID,
      ok(detailOf(ID, 'harbour.jpg', {
        declared: {
          rights: 'https://creativecommons.org/licenses/by/4.0/',
          description: { title, description: '<script>window.__pwned=2</script> javascript:alert(1)' },
          requiredStatement: { label: { en: ['Attribution'] }, value: { none: [statement] } },
        },
      })),
    );
    const { container } = render(DetailPage);
    await waitFor(() => expect(screen.getByTestId('received-claims')).toBeTruthy());
    const claims = screen.getByTestId('received-claims');
    expect(claims.querySelector('img, script, a, iframe, [onerror]')).toBeNull();
    expect(claims.querySelectorAll('*').length).toBe(claims.querySelectorAll('dt, dd').length);
    expect(claims.textContent).toContain('<img src=x onerror=');
    expect(claims.textContent).toContain('<script>window.__pwned=2</script>');
    expect(claims.textContent).toContain('javascript:alert(3)');
    expect(claims.textContent).toContain('https://creativecommons.org/licenses/by/4.0/');
    expect(container.querySelector('a[href^="javascript:"], a[href*="creativecommons.org"]')).toBeNull();
    expect((window as unknown as { __pwned?: number }).__pwned).toBeUndefined();
    // Labelled as the sender's declaration, with the sending studio and version shown.
    expect(container.textContent).toContain('account.received.declared_label');
    expect(container.textContent).toContain('Studio A');
    expect(container.textContent).toContain(`https://studio-a.example/assets/${ID}/versions/1`);
  });

  it('offers no download when the share does not include the original', async () => {
    state.detail.set(ID, ok(detailOf(ID, 'harbour.jpg', { original_available: false })));
    const { container } = render(DetailPage);
    await waitFor(() => expect(screen.getByTestId('received-download-unavailable')).toBeTruthy());
    expect(container.querySelector('[data-testid="received-download"]')).toBeNull();
  });

  it('renders a refused record as not available, with nothing of it shown', async () => {
    const { container } = render(DetailPage);
    await waitFor(() => expect(screen.getByTestId('received-missing')).toBeTruthy());
    expect(container.querySelector('[data-testid="received-title"]')).toBeNull();
    expect(container.querySelector('[data-testid="received-download"]')).toBeNull();
    expect(container.querySelector('[data-testid="federation-report-open"]')).toBeNull();
  });

  // #1575: a record the sending studio withdrew answers 410 with the
  // notice; the page shows the notice and nothing of the record.
  it('shows the withdrawal notice for a withdrawn record, and nothing of the record', async () => {
    state.detail.set(ID, {
      data: undefined,
      error: {
        id: ID,
        origin_asset_uri: `https://studio-a.example/assets/${ID}`,
        withdrawn_at: '2026-11-21T09:00:05Z',
        deleted: '2026-11-21T09:00:00Z',
        reason: 'Withdrawn at the artist\'s request',
        last_version: `https://studio-a.example/assets/${ID}/versions/1`,
      },
      response: { status: 410 },
    });
    const { container } = render(DetailPage);
    await waitFor(() => expect(screen.getByTestId('received-withdrawn')).toBeTruthy());
    expect(container.textContent).toContain('account.received.withdrawn_title');
    expect(screen.getByTestId('received-withdrawn-reason').textContent).toBe("Withdrawn at the artist's request");
    expect(container.textContent).toContain(`https://studio-a.example/assets/${ID}/versions/1`);
    for (const id of ['received-title', 'received-download', 'received-files', 'received-missing', 'federation-report-open']) {
      expect(container.querySelector(`[data-testid="${id}"]`)).toBeNull();
    }
    expect(container.querySelector('[role="alert"]')).toBeNull();
  });

  it('shows no reason row when the sending studio gave none', async () => {
    state.detail.set(ID, {
      data: undefined,
      error: {
        id: ID,
        origin_asset_uri: `https://studio-a.example/assets/${ID}`,
        withdrawn_at: '2026-11-21T09:00:05Z',
        deleted: '2026-11-21T09:00:00Z',
        last_version: `https://studio-a.example/assets/${ID}/versions/1`,
      },
      response: { status: 410 },
    });
    const { container } = render(DetailPage);
    await waitFor(() => expect(screen.getByTestId('received-withdrawn')).toBeTruthy());
    expect(container.querySelector('[data-testid="received-withdrawn-reason"]')).toBeNull();
  });

  it("shows a verified original's size and SHA-256 as verified, a not-transferred file's as declared", async () => {
    const d = detailOf(ID, 'harbour.jpg');
    const preservation = {
      position: 1,
      role: 'preservation',
      sha256: 'cd'.repeat(32),
      size_bytes: 4096,
      declared_media_type: 'image/tiff',
      state: 'not_transferred',
    };
    d.files = [d.asset.original, preservation] as unknown as typeof d.files;
    state.detail.set(ID, ok(d));
    const { container } = render(DetailPage);
    await waitFor(() => expect(screen.getByTestId('received-files')).toBeTruthy());
    const rows = [...container.querySelectorAll<HTMLElement>('[data-testid="received-file"]')];
    expect(rows.map((r) => [r.dataset.role, r.dataset.verified])).toEqual([
      ['original', 'true'],
      ['preservation', 'false'],
    ]);
    const basis = (row: HTMLElement, which: string) =>
      row.querySelector(`[data-testid="received-${which}-basis"]`)?.textContent?.trim();
    expect(basis(rows[0], 'size')).toBe('account.received.value_verified');
    expect(basis(rows[0], 'sha256')).toBe('account.received.value_verified');
    // The claimed checksum and size of a file never transferred are not
    // presented as a fixity result.
    expect(rows[1].textContent).toContain('cd'.repeat(32));
    expect(basis(rows[1], 'size')).toBe('account.received.value_declared');
    expect(basis(rows[1], 'sha256')).toBe('account.received.value_declared');
    expect(rows[1].textContent).not.toContain('account.received.value_verified');
    expect(rows[1].querySelector('[data-testid="received-detected"]')?.textContent?.trim()).toBe(
      'account.received.not_detected',
    );
    expect(rows[1].textContent).toContain('account.received.state_not_transferred');
    expect(container.textContent).toContain('account.received.files_note');
  });
});

describe('ReceivedAssetView when the id changes (client navigation)', () => {
  it('clears the previous record and its link at once, then shows the new one', async () => {
    state.detail.set(ID, ok(detailOf(ID, 'first.jpg')));
    const second = deferred();
    state.detail.set(ID2, second.promise);
    const { container, rerender } = render(ReceivedAssetView, { props: { id: ID } });
    await waitFor(() => expect(screen.getByTestId('received-title').textContent).toContain('first.jpg'));

    await rerender({ id: ID2 });
    // While the new record loads, nothing of the old one remains.
    await waitFor(() => expect(screen.getByTestId('received-loading')).toBeTruthy());
    expect(container.querySelector('[data-testid="received-title"]')).toBeNull();
    expect(container.querySelector('[data-testid="received-download"]')).toBeNull();
    expect(container.textContent).not.toContain('first.jpg');

    second.resolve(ok(detailOf(ID2, 'second.jpg')));
    await waitFor(() => expect(screen.getByTestId('received-title').textContent).toContain('second.jpg'));
    expect(container.querySelector('[data-testid="received-download"]')?.getAttribute('href')).toBe(
      `/api/v1/federation/received-assets/${ID2}/original`,
    );
    expect(state.asked).toEqual([ID, ID2]);
  });

  it('never lets a late answer for the old id overwrite the new one', async () => {
    const first = deferred();
    state.detail.set(ID, first.promise);
    state.detail.set(ID2, ok(detailOf(ID2, 'second.jpg')));
    const { container, rerender } = render(ReceivedAssetView, { props: { id: ID } });
    await waitFor(() => expect(state.asked).toEqual([ID]));

    await rerender({ id: ID2 });
    await waitFor(() => expect(screen.getByTestId('received-title').textContent).toContain('second.jpg'));

    first.resolve(ok(detailOf(ID, 'first.jpg')));
    await new Promise((r) => setTimeout(r, 20));
    expect(screen.getByTestId('received-title').textContent).toContain('second.jpg');
    expect(container.textContent).not.toContain('first.jpg');
    expect(container.querySelector('[data-testid="received-download"]')?.getAttribute('href')).toBe(
      `/api/v1/federation/received-assets/${ID2}/original`,
    );
  });

  // #73: Report is part of the authorized detail only, and bound to it.
  it('offers Report only inside a readable record, not while it loads', async () => {
    const first = deferred();
    state.detail.set(ID, first.promise);
    const { container } = render(ReceivedAssetView, { props: { id: ID } });
    await waitFor(() => expect(state.asked).toEqual([ID]));
    expect(container.querySelector('[data-testid="federation-report-open"]')).toBeNull();
    first.resolve(ok(detailOf(ID, 'first.jpg')));
    await waitFor(() => expect(screen.getByTestId('federation-report-open')).toBeTruthy());
  });

  it('a report answered after a navigation is not shown for the next record', async () => {
    state.detail.set(ID, ok(detailOf(ID, 'first.jpg')));
    state.detail.set(ID2, ok(detailOf(ID2, 'second.jpg')));
    const answer = deferred();
    state.likeAnswers = [answer.promise];
    const { container, rerender } = render(ReceivedAssetView, { props: { id: ID } });
    await waitFor(() => expect(screen.getByTestId('federation-report-open')).toBeTruthy());
    await fireEvent.click(screen.getByTestId('federation-report-open'));
    await fireEvent.change(await screen.findByTestId('federation-report-category-rights_violation'));
    await fireEvent.click(screen.getByTestId('federation-report-send'));
    await waitFor(() =>
      expect(state.likeCalls).toEqual([{ method: 'POST', path: '/federation/received-assets/{id}/report', id: ID }]),
    );
    await rerender({ id: ID2 });
    await waitFor(() => expect(screen.getByTestId('received-title').textContent).toContain('second.jpg'));
    answer.resolve(ok({ id: 'r-1', state: 'open' }));
    await new Promise((r) => setTimeout(r, 20));
    expect(document.querySelector('[data-testid="federation-report-sent"]')).toBeNull();
    expect(document.querySelector('[data-testid="federation-report-error"]')).toBeNull();
    expect(container.querySelector('[data-testid="federation-report-open"]')).toBeTruthy();
  });

  it('clears a shown record when the next one is refused (revoked or not granted)', async () => {
    state.detail.set(ID, ok(detailOf(ID, 'first.jpg')));
    const { container, rerender } = render(ReceivedAssetView, { props: { id: ID } });
    await waitFor(() => expect(screen.getByTestId('received-title')).toBeTruthy());

    await rerender({ id: ID2 }); // no answer set: 404
    await waitFor(() => expect(screen.getByTestId('received-missing')).toBeTruthy());
    expect(container.querySelector('[data-testid="received-title"]')).toBeNull();
    expect(container.querySelector('[data-testid="received-download"]')).toBeNull();
    expect(container.querySelector('[data-testid="received-files"]')).toBeNull();
    expect(container.textContent).not.toContain('first.jpg');
  });

  it('a record refused on reload (revoked since) shows nothing of it', async () => {
    state.detail.set(ID, ok(detailOf(ID, 'first.jpg')));
    const one = render(ReceivedAssetView, { props: { id: ID } });
    await waitFor(() => expect(screen.getByTestId('received-title')).toBeTruthy());
    one.unmount();

    state.detail.set(ID, gone());
    const { container } = render(ReceivedAssetView, { props: { id: ID } });
    await waitFor(() => expect(screen.getByTestId('received-missing')).toBeTruthy());
    expect(container.querySelector('[data-testid="received-title"]')).toBeNull();
    expect(container.querySelector('[data-testid="received-download"]')).toBeNull();
  });
});

// #1577: the asset's latest received metadata (current_metadata), beside
// the original declared details, never in place of them. RENDERED-DOM
// assertions against a mocked API with generated-shaped fixtures; they say
// nothing about admission or signatures.
const PUBLISHED = '2026-11-23T10:00:00.123456789Z';

function currentOf(snapshot: Record<string, unknown> = {}, extra: Record<string, unknown> = {}) {
  return {
    profile: 'asset-metadata-1',
    snapshot: {
      title: 'Harbour at dawn',
      description: 'Line one\n  Line two  ',
      rights: 'https://creativecommons.org/licenses/by/4.0/',
      requiredStatement: { label: { en: ['Attribution'] }, value: { none: ['Studio A'] } },
      ...snapshot,
    },
    revision_id: '99999999-8888-4777-8666-555555555555',
    peer_id: '11111111-2222-4333-8444-555555555555',
    origin_asset_uri: `https://studio-a.example/assets/${ID}`,
    activity_uri: 'https://studio-a.example/activities/metadata-2',
    actor_uri: 'https://studio-a.example/users/bob',
    version_uri: `https://studio-a.example/assets/${ID}/versions/1`,
    file_set_sha256: '0'.repeat(64),
    published: PUBLISHED,
    published_seconds: 1795428000,
    published_nanos: 123456789,
    origin_signer_key_id: 'https://studio-a.example/users/bob#main-key',
    origin_signature_algorithm: 'Ed25519',
    origin_signature_value: 'c2lnbmVkIGJ5IHN0dWRpbyBh',
    recipient_signer_key_id: 'https://receiver.example/actor#main-key',
    received_at: '2026-11-23T10:00:05.654321Z',
    ...extra,
  };
}

const PAST_DUSK = { rights: 'http://rightsstatements.org/vocab/InC/1.0/', description: { title: 'Harbour at dusk' } };

const q = (root: ParentNode, id: string) => root.querySelector<HTMLElement>(`[data-testid="${id}"]`);
const panelOf = (root: ParentNode) => q(root, 'received-metadata');
const claimOf = (panel: HTMLElement, name: string) =>
  panel.querySelector<HTMLElement>(`[data-testid="received-metadata-claim"][data-claim="${name}"]`);
const valueOf = (panel: HTMLElement, name: string) =>
  claimOf(panel, name)?.querySelector<HTMLElement>('[data-testid="received-metadata-value"]')?.textContent ?? null;
const emptyIn = (panel: HTMLElement, name: string) =>
  claimOf(panel, name)?.querySelector('[data-testid="received-metadata-empty"]') ?? null;
const fieldOf = (panel: HTMLElement, name: string) =>
  panel.querySelector<HTMLElement>(`[data-testid="received-metadata-field"][data-field="${name}"]`)?.textContent ?? null;
/** Each language group of one statement part: [tag, its texts in order]. */
const statementPart = (panel: HTMLElement, part: 'label' | 'value') =>
  [...(claimOf(panel, 'requiredStatement')?.querySelectorAll<HTMLElement>(
    `[data-testid="received-metadata-statement-${part}"] [data-testid="received-metadata-lang"]`,
  ) ?? [])].map((g) => [
    g.dataset.lang,
    [...g.querySelectorAll<HTMLElement>('[data-testid="received-metadata-text"]')].map((x) => x.textContent),
  ]);

describe('/account/received/[id] latest received metadata (rendered, #1577)', () => {
  it('shows the latest snapshot apart from the original declared details, each with its own provenance', async () => {
    state.detail.set(ID, ok(detailOf(ID, 'harbour.jpg', { declared: PAST_DUSK, current_metadata: currentOf() })));
    const { container } = render(DetailPage);
    await waitFor(() => expect(panelOf(container)).not.toBeNull());
    const panel = panelOf(container)!;
    expect(panel.textContent).toContain('account.received.metadata.title');
    expect(panel.textContent).toContain('account.received.metadata.note');
    expect(q(panel, 'received-metadata-peer')?.textContent).toBe('Studio A');
    expect(valueOf(panel, 'title')).toBe('Harbour at dawn');
    expect(valueOf(panel, 'description')).toBe('Line one\n  Line two  ');
    expect(valueOf(panel, 'rights')).toBe('https://creativecommons.org/licenses/by/4.0/');
    expect(statementPart(panel, 'label')).toEqual([['en', ['Attribution']]]);
    expect(statementPart(panel, 'value')).toEqual([['none', ['Studio A']]]);
    expect(panel.textContent).toContain('account.received.metadata.no_language');
    // The original claims are still there, as history, after the panel.
    expect(panel.textContent).not.toContain('Harbour at dusk');
    const claims = screen.getByTestId('received-claims');
    expect(claims.textContent).toContain('Harbour at dusk');
    expect(panel.compareDocumentPosition(claims) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
    expect(screen.getByTestId('received-claims-title').textContent).toBe('account.received.metadata.original_title');
    expect(q(container, 'received-original-activity')?.textContent).toBe('https://studio-a.example/activities/1');
    expect(q(container, 'received-original-actor')?.textContent).toBe('https://studio-a.example/users/alice');
    // The snapshot's own provenance, exact.
    const published = q(panel, 'received-metadata-published')!;
    expect(published.textContent).toBe(PUBLISHED);
    expect(published.querySelector('time')?.getAttribute('datetime')).toBe(PUBLISHED);
    expect(fieldOf(panel, 'revision')).toBe('99999999-8888-4777-8666-555555555555');
    expect(fieldOf(panel, 'activity')).toBe('https://studio-a.example/activities/metadata-2');
    expect(fieldOf(panel, 'actor')).toBe('https://studio-a.example/users/bob');
    expect(fieldOf(panel, 'bound_version')).toBe(`https://studio-a.example/assets/${ID}/versions/1`);
    expect(fieldOf(panel, 'file_set')).toBe('0'.repeat(64));
    expect(fieldOf(panel, 'origin_key')).toBe('https://studio-a.example/users/bob#main-key');
    expect(fieldOf(panel, 'signature_algorithm')).toBe('Ed25519');
    expect(fieldOf(panel, 'origin_signature')).toBe('c2lnbmVkIGJ5IHN0dWRpbyBh');
    expect(fieldOf(panel, 'recipient_key')).toBe('https://receiver.example/actor#main-key');
    expect(fieldOf(panel, 'received_at')).toBe('2026-11-23T10:00:05.654321Z');
    expect(fieldOf(panel, 'origin_key')).not.toBe(fieldOf(panel, 'recipient_key'));
    expect(panel.querySelector('details')).not.toBeNull();
    // Provenance is not a verification of the claims.
    expect(panel.textContent).not.toContain('account.received.value_verified');
  });

  it('shows an explicit null as not supplied, never the original value, and four nulls as four markers', async () => {
    state.detail.set(
      ID,
      ok(detailOf(ID, 'harbour.jpg', { declared: PAST_DUSK, current_metadata: currentOf({ title: null, requiredStatement: null }) })),
    );
    const one = render(ReceivedAssetView, { props: { id: ID } });
    await waitFor(() => expect(panelOf(one.container)).not.toBeNull());
    let panel = panelOf(one.container)!;
    expect(emptyIn(panel, 'title')?.textContent).toBe('account.received.metadata.empty_value');
    expect(emptyIn(panel, 'requiredStatement')?.textContent).toBe('account.received.metadata.empty_value');
    expect(valueOf(panel, 'description')).toBe('Line one\n  Line two  ');
    expect(emptyIn(panel, 'description')).toBeNull();
    expect(panel.textContent).not.toContain('Harbour at dusk');
    one.unmount();

    const clear = { title: null, description: null, rights: null, requiredStatement: null };
    state.detail.set(ID, ok(detailOf(ID, 'harbour.jpg', { declared: PAST_DUSK, current_metadata: currentOf(clear) })));
    const { container } = render(ReceivedAssetView, { props: { id: ID } });
    await waitFor(() => expect(panelOf(container)).not.toBeNull());
    panel = panelOf(container)!;
    for (const name of ['title', 'description', 'rights', 'requiredStatement']) {
      expect(emptyIn(panel, name)?.textContent, name).toBe('account.received.metadata.empty_value');
    }
    expect(panel.querySelectorAll('[data-testid="received-metadata-claim"]').length).toBe(4);
    expect(panel.textContent).not.toContain('Harbour at dusk');
    expect(panel.textContent).not.toContain('rightsstatements.org');
    expect(screen.getByTestId('received-claims').textContent).toContain('Harbour at dusk');
  });

  it('without a current snapshot shows no panel and the original details as before', async () => {
    state.detail.set(ID, ok(detailOf(ID, 'harbour.jpg', { declared: PAST_DUSK })));
    const { container } = render(DetailPage);
    await waitFor(() => expect(screen.getByTestId('received-claims')).toBeTruthy());
    expect(panelOf(container)).toBeNull();
    expect(screen.getByTestId('received-claims-title').textContent).toBe('account.received.declared_claims');
    expect(q(container, 'received-original-activity')).toBeNull();
    expect(container.textContent).not.toContain('account.received.metadata.');
  });

  it('shows every language and every text of the required statement, in order, Unicode and RTL intact', async () => {
    const rtl = 'استوديو‏ أ';
    const statement = {
      label: { fr: ['Crédit'], en: ['Credit', 'Second label'] },
      value: { none: ['Studio A', 'line\nbreak'], ar: [rtl], 'zh-Hant': ['工作室 🎨'] },
    };
    state.detail.set(ID, ok(detailOf(ID, 'harbour.jpg', { current_metadata: currentOf({ requiredStatement: statement, title: 'Café‮ 東京' }) })));
    const { container } = render(DetailPage);
    await waitFor(() => expect(panelOf(container)).not.toBeNull());
    const panel = panelOf(container)!;
    expect(statementPart(panel, 'label')).toEqual([['en', ['Credit', 'Second label']], ['fr', ['Crédit']]]);
    expect(statementPart(panel, 'value')).toEqual([['ar', [rtl]], ['none', ['Studio A', 'line\nbreak']], ['zh-Hant', ['工作室 🎨']]]);
    expect(valueOf(panel, 'title')).toBe('Café‮ 東京');
    for (const el of panel.querySelectorAll<HTMLElement>('[data-testid="received-metadata-text"], [data-testid="received-metadata-value"]')) {
      expect(el.getAttribute('dir')).toBe('auto');
    }
  });

  it('renders hostile text in every claim, statement and provenance field literally, with no element, link or request', async () => {
    const fetchSpy = vi.spyOn(globalThis, 'fetch');
    const evil = (n: number) => `<img src=https://evil.example/${n}.png onerror="window.__pwnedMeta=${n}"><script>window.__pwnedMeta=${n}</script>`;
    const snapshot = {
      title: evil(1),
      description: `${evil(2)} [x](javascript:alert(2)) **bold**`,
      rights: 'javascript:alert(3)//https://creativecommons.org/licenses/by/4.0/',
      requiredStatement: {
        label: { en: [evil(4)] },
        value: { none: ['<a href="https://evil.example/5">Studio A</a>', '<iframe src="https://evil.example/6"></iframe><style>*{display:none}</style>'] },
      },
    };
    const provenance = {
      activity_uri: 'javascript:alert(7)',
      actor_uri: '<a href="https://evil.example/8">bob</a>',
      version_uri: 'https://evil.example/9.png',
      origin_signer_key_id: '<svg onload="window.__pwnedMeta=10"></svg>',
      recipient_signer_key_id: 'https://receiver.example/actor#main-key',
    };
    const fixture = detailOf(ID, 'harbour.jpg', { current_metadata: currentOf(snapshot, provenance) });
    const before = JSON.stringify(fixture);
    state.detail.set(ID, ok(fixture));
    const { container } = render(DetailPage);
    await waitFor(() => expect(panelOf(container)).not.toBeNull());
    const panel = panelOf(container)!;
    expect(panel.querySelectorAll('img, script, iframe, style, a, svg, object, embed, link, form, video, audio, source, math').length).toBe(0);
    for (const el of panel.querySelectorAll('*')) {
      for (const attr of el.getAttributeNames()) {
        expect(/^(on|href$|src$|srcset$|action$|formaction$|xlink:href$|style$)/.test(attr), `${el.tagName} ${attr}`).toBe(false);
      }
    }
    expect(valueOf(panel, 'title')).toBe(evil(1));
    expect(valueOf(panel, 'description')).toBe(`${evil(2)} [x](javascript:alert(2)) **bold**`);
    expect(valueOf(panel, 'rights')).toBe('javascript:alert(3)//https://creativecommons.org/licenses/by/4.0/');
    expect(statementPart(panel, 'label')).toEqual([['en', [evil(4)]]]);
    expect(statementPart(panel, 'value')).toEqual([['none', snapshot.requiredStatement.value.none]]);
    expect(fieldOf(panel, 'activity')).toBe('javascript:alert(7)');
    expect(fieldOf(panel, 'actor')).toBe('<a href="https://evil.example/8">bob</a>');
    expect(fieldOf(panel, 'bound_version')).toBe('https://evil.example/9.png');
    expect(fieldOf(panel, 'origin_key')).toBe('<svg onload="window.__pwnedMeta=10"></svg>');
    expect((window as unknown as { __pwnedMeta?: number }).__pwnedMeta).toBeUndefined();
    expect(fetchSpy).not.toHaveBeenCalled();
    fetchSpy.mockRestore();
    // The page's own shell and download link stay links, outside the panel.
    expect(container.querySelector('[data-testid="received-download"]')?.getAttribute('href')).toBe(
      `/api/v1/federation/received-assets/${ID}/original`,
    );
    expect(JSON.stringify(fixture)).toBe(before);
  });

  it('keeps a legacy-valid oversized rights URI and required statement whole', async () => {
    // The same legal shapes the API's own fixtures self-validate (rev744):
    // a 2242-byte pattern-valid CC URI, nine distinct 4096-byte texts.
    const rights = 'https://creativecommons.org/licenses/by/4' + '.0'.repeat(1100) + '/';
    const texts = Array.from({ length: 9 }, (_, i) => {
      const p = `part ${i + 1} of 9: `;
      return p + String.fromCharCode(97 + i).repeat(4096 - p.length);
    });
    state.detail.set(
      ID,
      ok(detailOf(ID, 'harbour.jpg', {
        current_metadata: currentOf({
          title: 'T'.repeat(1024),
          description: 'd'.repeat(4096),
          rights,
          requiredStatement: { label: { en: ['Credit'] }, value: { en: texts } },
        }),
      })),
    );
    const { container } = render(DetailPage);
    await waitFor(() => expect(panelOf(container)).not.toBeNull());
    const panel = panelOf(container)!;
    expect(rights.length).toBe(2242);
    expect(valueOf(panel, 'rights')).toBe(rights);
    expect(valueOf(panel, 'title')).toBe('T'.repeat(1024));
    expect(valueOf(panel, 'description')).toBe('d'.repeat(4096));
    expect(statementPart(panel, 'value')).toEqual([['en', texts]]);
  });

  it("a snapshot bound to an older version leaves the current version's files and download as they are", async () => {
    const d = detailOf(ID, 'harbour-v2.png', {
      current_metadata: currentOf({}, { version_uri: `https://studio-a.example/assets/${ID}/versions/1`, file_set_sha256: '1'.repeat(64) }),
    });
    d.asset.version_number = 2;
    d.asset.version_uri = `https://studio-a.example/assets/${ID}/versions/2`;
    state.detail.set(ID, ok(d));
    const { container } = render(DetailPage);
    await waitFor(() => expect(panelOf(container)).not.toBeNull());
    const panel = panelOf(container)!;
    expect(fieldOf(panel, 'bound_version')).toBe(`https://studio-a.example/assets/${ID}/versions/1`);
    expect(screen.getByTestId('received-title').textContent).toContain('harbour-v2.png');
    expect(container.textContent).toContain(`https://studio-a.example/assets/${ID}/versions/2`);
    const rows = container.querySelectorAll('[data-testid="received-file"]');
    expect(rows.length).toBe(1);
    expect(rows[0].textContent).toContain('ab'.repeat(32));
    expect(container.querySelector('[data-testid="received-download"]')?.getAttribute('href')).toBe(
      `/api/v1/federation/received-assets/${ID}/original`,
    );
  });

  it('a view-only share still shows the snapshot, and still offers no download', async () => {
    state.detail.set(ID, ok(detailOf(ID, 'harbour.jpg', { original_available: false, current_metadata: currentOf() })));
    const { container } = render(DetailPage);
    await waitFor(() => expect(panelOf(container)).not.toBeNull());
    expect(valueOf(panelOf(container)!, 'title')).toBe('Harbour at dawn');
    expect(screen.getByTestId('received-download-unavailable')).toBeTruthy();
    expect(container.querySelector('[data-testid="received-download"]')).toBeNull();
  });
});

describe('ReceivedAssetView latest received metadata when the id changes (#1577)', () => {
  const fail = (): Answer => ({ data: undefined, error: { error: 'upstream failed' }, response: { status: 500 } });
  const withdrawnAnswer = (): Answer => ({
    data: undefined,
    error: {
      id: ID2,
      origin_asset_uri: `https://studio-a.example/assets/${ID2}`,
      withdrawn_at: '2026-11-21T09:00:05Z',
      deleted: '2026-11-21T09:00:00Z',
      last_version: `https://studio-a.example/assets/${ID2}/versions/1`,
    },
    response: { status: 410 },
  });
  const newest = (): Answer => ok(detailOf(ID2, 'second.jpg', { current_metadata: currentOf({ title: 'Newest title' }) }));
  const outcomes: [string, () => Answer, string][] = [
    ['a newer 200', newest, 'received-title'],
    ['a 404', gone, 'received-missing'],
    ['a 410', withdrawnAnswer, 'received-withdrawn'],
    ['an error', fail, ''],
  ];

  for (const [name, answer, shown] of outcomes) {
    it(`clears the old snapshot at once, and then shows only ${name}`, async () => {
      state.detail.set(ID, ok(detailOf(ID, 'first.jpg', { current_metadata: currentOf({ title: 'Old title' }) })));
      const next = deferred();
      state.detail.set(ID2, next.promise);
      const { container, rerender } = render(ReceivedAssetView, { props: { id: ID } });
      await waitFor(() => expect(panelOf(container)).not.toBeNull());

      await rerender({ id: ID2 });
      await waitFor(() => expect(screen.getByTestId('received-loading')).toBeTruthy());
      expect(panelOf(container)).toBeNull();
      expect(container.textContent).not.toContain('Old title');

      next.resolve(answer());
      if (shown) await waitFor(() => expect(q(container, shown)).not.toBeNull());
      else await waitFor(() => expect(container.querySelector('[role="alert"]')).not.toBeNull());
      expect(container.textContent).not.toContain('Old title');
      if (name === 'a newer 200') expect(valueOf(panelOf(container)!, 'title')).toBe('Newest title');
      else expect(panelOf(container)).toBeNull();
    });

    it(`never lets a late snapshot for the old id replace ${name}`, async () => {
      const late = deferred();
      state.detail.set(ID, late.promise);
      state.detail.set(ID2, answer());
      const { container, rerender } = render(ReceivedAssetView, { props: { id: ID } });
      await waitFor(() => expect(state.asked).toEqual([ID]));
      await rerender({ id: ID2 });
      if (shown) await waitFor(() => expect(q(container, shown)).not.toBeNull());
      else await waitFor(() => expect(container.querySelector('[role="alert"]')).not.toBeNull());

      late.resolve(ok(detailOf(ID, 'first.jpg', { current_metadata: currentOf({ title: 'Late old title' }) })));
      await new Promise((r) => setTimeout(r, 20));
      expect(container.textContent).not.toContain('Late old title');
      if (name === 'a newer 200') expect(valueOf(panelOf(container)!, 'title')).toBe('Newest title');
      else expect(panelOf(container)).toBeNull();
    });
  }
});

describe('ReceivedMetadata when its snapshot is replaced (#1577)', () => {
  it('follows a replaced snapshot at once, down to four explicit nulls', async () => {
    const meta = (snapshot: Record<string, unknown>, extra: Record<string, unknown> = {}) =>
      currentOf(snapshot, extra) as unknown as ReceivedAssetCurrentMetadata;
    const { container, rerender } = render(ReceivedMetadata, { props: { metadata: meta({}), peerName: 'Studio A' } });
    expect(valueOf(panelOf(container)!, 'title')).toBe('Harbour at dawn');
    expect(statementPart(panelOf(container)!, 'label')).toEqual([['en', ['Attribution']]]);

    await rerender({
      metadata: meta(
        { title: null, description: null, rights: null, requiredStatement: null },
        { revision_id: '22222222-3333-4444-8555-666666666666', published: '2026-11-24T00:00:00.000000001Z' },
      ),
      peerName: 'Studio B',
    });
    const panel = panelOf(container)!;
    for (const name of ['title', 'description', 'rights', 'requiredStatement']) {
      expect(emptyIn(panel, name)?.textContent, name).toBe('account.received.metadata.empty_value');
      expect(claimOf(panel, name)?.querySelector('[data-testid="received-metadata-value"], [data-testid="received-metadata-text"]')).toBeNull();
    }
    expect(panel.textContent).not.toContain('Harbour at dawn');
    expect(panel.textContent).not.toContain('Attribution');
    expect(q(panel, 'received-metadata-peer')?.textContent).toBe('Studio B');
    expect(fieldOf(panel, 'revision')).toBe('22222222-3333-4444-8555-666666666666');
    expect(q(panel, 'received-metadata-published')?.textContent).toBe('2026-11-24T00:00:00.000000001Z');
  });
});

describe('ReceivedAssetView Like (rendered, #1608)', () => {
  const LIKE = '/federation/received-assets/{id}/like';
  const settle = () => new Promise((r) => setTimeout(r, 0));
  const bob = { ref: 7, username: 'bob' } as AuthUser;
  const carol = { ref: 8, username: 'carol' } as AuthUser;
  const noContent = (): Answer => ({ data: undefined, error: undefined, response: { status: 204 } });
  const refused = (status: number, error: string): Answer => ({ data: undefined, error: { error }, response: { status } });
  const withdrawal = (id: string): Answer => ({
    data: undefined,
    error: { id, origin_asset_uri: `https://studio-a.example/assets/${id}`, withdrawn_at: '2026-11-21T09:00:00Z', deleted: '2026-11-21T09:00:00Z', last_version: `https://studio-a.example/assets/${id}/versions/1` },
    response: { status: 410 },
  });
  function signIn(user: AuthUser | null, caps: string[] = ['posts.like']): void {
    auth.user = user;
    auth.caps = caps;
    auth.capsStatus = 'resolved';
    auth.ready = true;
  }
  afterEach(() => {
    signIn(null, []);
    auth.ready = false;
  });
  /** The Like action the page offers: it is how the page shows the caller's state. */
  const action = (c: HTMLElement): 'like' | 'withdraw' | null =>
    c.querySelector('[data-testid="received-unlike"]') ? 'withdraw' : c.querySelector('[data-testid="received-like-submit"]') ? 'like' : null;
  async function shown(id = ID): Promise<HTMLElement> {
    const { container } = render(ReceivedAssetView, { props: { id } });
    await waitFor(() => expect(container.querySelector('[data-testid="received-like"]')).not.toBeNull());
    return container;
  }

  it('reads the caller state from GET .../like of the exact record after the record, and shows it with no count', async () => {
    signIn(bob);
    state.detail.set(ID, ok(detailOf(ID, 'harbour.jpg')));
    state.like.set(ID, [ok({ liked: true })]);
    const c = await shown();
    expect(state.asked).toEqual([ID]);
    expect(state.likeAsked).toEqual([ID]);
    expect(action(c)).toBe('withdraw');
    expect(screen.getByTestId('received-unlike').textContent).toContain('account.received_posts.unlike_submit');
    expect(screen.getByTestId('received-like').textContent).not.toMatch(/\d/);
    expect(state.likeCalls).toEqual([]);
    // The record's own content is all still there.
    expect(screen.getByTestId('received-title').textContent).toContain('harbour.jpg');
    expect(screen.getByTestId('received-download')).toBeTruthy();
  });

  it('signed out nothing is read or shown; without posts.like and no Like there is no Like action', async () => {
    signIn(null, []);
    state.detail.set(ID, ok(detailOf(ID, 'harbour.jpg')));
    const anon = render(ReceivedAssetView, { props: { id: ID } });
    await waitFor(() => expect(screen.getByTestId('received-missing')).toBeTruthy());
    await settle();
    expect(state.asked).toEqual([]);
    expect(state.likeAsked).toEqual([]);
    expect(anon.container.querySelector('[data-testid="received-title"]')).toBeNull();
    expect(anon.container.querySelector('[data-testid="received-like"]')).toBeNull();
    anon.unmount();
    signIn(bob, []);
    const plain = render(ReceivedAssetView, { props: { id: ID } });
    await waitFor(() => expect(state.likeAsked).toEqual([ID]));
    await settle();
    expect(plain.container.querySelector('[data-testid="received-like"]')).toBeNull();
  });

  it('a Like is sent once, to POST .../like of the exact record, and shown only after the 204', async () => {
    signIn(bob);
    state.detail.set(ID, ok(detailOf(ID, 'harbour.jpg')));
    const answer = deferred();
    state.likeAnswers = [answer.promise];
    const c = await shown();
    const button = screen.getByTestId('received-like-submit') as HTMLButtonElement;
    await fireEvent.click(button);
    await fireEvent.click(button);
    await settle();
    expect(state.likeCalls).toEqual([{ method: 'POST', path: LIKE, id: ID }]);
    expect(button.disabled).toBe(true);
    expect(screen.getByTestId('received-like').getAttribute('aria-busy')).toBe('true');
    expect(action(c)).toBe('like');
    expect(c.querySelector('[data-testid="received-like-notice"]')).toBeNull();
    answer.resolve(noContent());
    await waitFor(() => expect(action(c)).toBe('withdraw'));
    const notice = screen.getByTestId('received-like-notice');
    expect(notice.getAttribute('data-notice')).toBe('liked');
    expect(notice.getAttribute('role')).toBe('status');
    expect(notice.textContent).toContain('account.received.like_recorded');
    expect(state.asked).toEqual([ID]);
    expect(state.likeCalls.length).toBe(1);
  });

  it('a recorded Like stays withdrawable after posts.like is lost while the record is shown, with DELETE .../like', async () => {
    signIn(bob);
    state.detail.set(ID, ok(detailOf(ID, 'harbour.jpg')));
    state.like.set(ID, [ok({ liked: true }), ok({ liked: false })]);
    state.likeAnswers = [noContent()];
    const c = await shown();
    auth.caps = [];
    await settle();
    expect(action(c)).toBe('withdraw');
    await fireEvent.click(screen.getByTestId('received-unlike'));
    await waitFor(() => expect(screen.getByTestId('received-like-notice').getAttribute('data-notice')).toBe('withdrawn'));
    expect(screen.getByTestId('received-like-notice').textContent).toContain('account.received.like_withdrawn');
    expect(state.likeCalls).toEqual([{ method: 'DELETE', path: LIKE, id: ID }]);
    // The 204 is answered even after the grant ended: the record and its
    // state were read again before the notice was shown.
    expect(state.asked).toEqual([ID, ID]);
    expect(state.likeAsked).toEqual([ID, ID]);
    // Without posts.like there is nothing to like again.
    expect(action(c)).toBeNull();
  });

  it('a Like clicked after posts.like was removed in the same turn is not sent', async () => {
    signIn(bob);
    state.detail.set(ID, ok(detailOf(ID, 'harbour.jpg')));
    await shown();
    const button = screen.getByTestId('received-like-submit') as HTMLButtonElement;
    auth.caps = [];
    button.dispatchEvent(new MouseEvent('click', { bubbles: true, cancelable: true }));
    await settle();
    expect(state.likeCalls).toEqual([]);
  });

  it('a Like state that fails to load offers only a retry, never a guessed state; the retry reads only the state', async () => {
    signIn(bob);
    state.detail.set(ID, ok(detailOf(ID, 'harbour.jpg')));
    state.like.set(ID, [refused(500, 'boom'), ok({ liked: true })]);
    const c = await shown();
    expect(screen.getByTestId('received-like-unknown').textContent).toContain('account.received.like_state_failed');
    expect(action(c)).toBeNull();
    await fireEvent.click(screen.getByTestId('received-like-retry'));
    await waitFor(() => expect(action(c)).toBe('withdraw'));
    expect(state.likeAsked).toEqual([ID, ID]);
    expect(state.asked).toEqual([ID]);
    expect(state.likeCalls).toEqual([]);
  });

  it('a Like state answered 401 shows nothing of the record', async () => {
    signIn(bob);
    state.detail.set(ID, ok(detailOf(ID, 'harbour.jpg')));
    state.like.set(ID, [refused(401, 'no')]);
    const { container } = render(ReceivedAssetView, { props: { id: ID } });
    await waitFor(() => expect(screen.getByTestId('received-missing')).toBeTruthy());
    expect(container.querySelector('[data-testid="received-title"]')).toBeNull();
    expect(container.querySelector('[data-testid="received-download"]')).toBeNull();
  });

  it('a Like state answered 404 after a readable record hides it and reads it again once: withdrawn shows the notice, refused not available', async () => {
    for (const [what, recheck, testid] of [
      ['withdrawn since', withdrawal(ID), 'received-withdrawn'],
      ['no longer granted', gone(), 'received-missing'],
    ] as const) {
      signIn(bob);
      state.asked = [];
      state.likeAsked = [];
      const held = deferred();
      state.detail.set(ID, [ok(detailOf(ID, 'harbour.jpg')), held.promise]);
      state.like.set(ID, [refused(404, 'received asset not found')]);
      const { container, unmount } = render(ReceivedAssetView, { props: { id: ID } });
      await waitFor(() => expect(state.asked).toEqual([ID, ID]));
      expect(container.querySelector('[data-testid="received-title"]'), what).toBeNull();
      expect(container.querySelector('[data-testid="received-download"]'), what).toBeNull();
      expect(container.querySelector('[data-testid="received-like"]'), what).toBeNull();
      held.resolve(recheck);
      await waitFor(() => expect(container.querySelector(`[data-testid="${testid}"]`), what).not.toBeNull());
      await settle();
      await settle();
      expect(container.querySelector('[data-testid="received-title"]'), what).toBeNull();
      // One record read, one state read, one record read again: nothing more.
      expect(state.asked, what).toEqual([ID, ID]);
      expect(state.likeAsked, what).toEqual([ID]);
      unmount();
    }
  });

  it('a Like state answered 404 again after the record was read again keeps the details with no action, and reads nothing more', async () => {
    signIn(bob);
    state.detail.set(ID, [ok(detailOf(ID, 'harbour.jpg')), ok(detailOf(ID, 'harbour, now.jpg'))]);
    state.like.set(ID, [refused(404, 'received asset not found')]);
    const { container } = render(ReceivedAssetView, { props: { id: ID } });
    await waitFor(() => expect(screen.getByTestId('received-title').textContent).toContain('harbour, now.jpg'));
    await waitFor(() => expect(state.likeAsked).toEqual([ID, ID]));
    for (let i = 0; i < 5; i++) await settle();
    expect(state.asked).toEqual([ID, ID]);
    expect(state.likeAsked).toEqual([ID, ID]);
    expect(container.querySelector('[data-testid="received-like"]')).toBeNull();
    expect(action(container)).toBeNull();
  });

  it('a Like state answered 404 whose record reads again with a state shows the current details and that state', async () => {
    signIn(bob);
    state.detail.set(ID, [ok(detailOf(ID, 'harbour.jpg')), ok(detailOf(ID, 'harbour, now.jpg'))]);
    state.like.set(ID, [refused(404, 'received asset not found'), ok({ liked: true })]);
    const { container } = render(ReceivedAssetView, { props: { id: ID } });
    await waitFor(() => expect(action(container)).toBe('withdraw'));
    expect(screen.getByTestId('received-title').textContent).toContain('harbour, now.jpg');
    expect(state.asked).toEqual([ID, ID]);
    expect(state.likeAsked).toEqual([ID, ID]);
    expect(container.querySelector('[data-testid="received-like-notice"]')).toBeNull();
  });

  it('a withdrawn Like hides the record until it is read again: revoked shows not available and withdrawn its notice, with no Like notice', async () => {
    for (const [what, recheck, testid] of [
      ['grant ended at the Undo', gone(), 'received-missing'],
      ['asset withdrawn at the Undo', withdrawal(ID), 'received-withdrawn'],
    ] as const) {
      signIn(bob);
      state.asked = [];
      state.likeAsked = [];
      state.likeCalls = [];
      state.like.set(ID, [ok({ liked: true })]);
      state.detail.set(ID, ok(detailOf(ID, 'harbour.jpg')));
      state.likeAnswers = [noContent()];
      const { container, unmount } = render(ReceivedAssetView, { props: { id: ID } });
      await waitFor(() => expect(action(container), what).toBe('withdraw'));
      const held = deferred();
      state.detail.set(ID, held.promise);
      await fireEvent.click(screen.getByTestId('received-unlike'));
      await waitFor(() => expect(state.asked, what).toEqual([ID, ID]));
      expect(container.querySelector('[data-testid="received-title"]'), what).toBeNull();
      expect(container.querySelector('[data-testid="received-like"]'), what).toBeNull();
      held.resolve(recheck);
      await waitFor(() => expect(container.querySelector(`[data-testid="${testid}"]`), what).not.toBeNull());
      await settle();
      expect(container.querySelector('[data-testid="received-title"]'), what).toBeNull();
      expect(container.querySelector('[data-testid="received-like-notice"]'), what).toBeNull();
      expect(state.likeCalls, what).toEqual([{ method: 'DELETE', path: LIKE, id: ID }]);
      expect(state.likeAsked, what).toEqual([ID]);
      unmount();
    }
  });

  it('a withdrawn Like whose record reads again but whose state answers 404 keeps the details with no action and no notice', async () => {
    signIn(bob);
    state.detail.set(ID, ok(detailOf(ID, 'harbour.jpg')));
    state.like.set(ID, [ok({ liked: true }), refused(404, 'received asset not found')]);
    state.likeAnswers = [noContent()];
    const c = await shown();
    await fireEvent.click(screen.getByTestId('received-unlike'));
    await waitFor(() => expect(state.likeAsked).toEqual([ID, ID]));
    for (let i = 0; i < 5; i++) await settle();
    expect(screen.getByTestId('received-title').textContent).toContain('harbour.jpg');
    expect(c.querySelector('[data-testid="received-like"]')).toBeNull();
    expect(state.asked).toEqual([ID, ID]);
    expect(state.likeAsked).toEqual([ID, ID]);
  });

  /** Withdraw a recorded Like and wait for the reread record, its state and the withdrawn notice. */
  async function undoWhileReadable(c: HTMLElement): Promise<void> {
    await waitFor(() => expect(action(c)).toBe('withdraw'));
    await fireEvent.click(screen.getByTestId('received-unlike'));
    await waitFor(() => expect(screen.getByTestId('received-like-notice').getAttribute('data-notice')).toBe('withdrawn'));
    await waitFor(() => expect(action(c)).toBe('like'));
    expect(state.asked).toEqual([ID, ID]);
    expect(state.likeAsked).toEqual([ID, ID]);
  }

  it('after a completed withdrawal, a later Like whose state read answers 404 still reads the record again and shows the withdrawal', async () => {
    signIn(bob);
    // The page's read, the withdrawal's reread, then the asset is withdrawn.
    state.detail.set(ID, [ok(detailOf(ID, 'harbour.jpg')), ok(detailOf(ID, 'harbour.jpg')), withdrawal(ID)]);
    state.like.set(ID, [ok({ liked: true }), ok({ liked: false }), refused(404, 'received asset not found')]);
    state.likeAnswers = [noContent(), refused(403, 'posts.like capability required')];
    const { container } = render(ReceivedAssetView, { props: { id: ID } });
    await undoWhileReadable(container);
    await fireEvent.click(screen.getByTestId('received-like-submit'));
    await waitFor(() => expect(container.querySelector('[data-testid="received-withdrawn"]')).not.toBeNull());
    for (let i = 0; i < 5; i++) await settle();
    expect(state.likeCalls).toEqual([
      { method: 'DELETE', path: LIKE, id: ID },
      { method: 'POST', path: LIKE, id: ID },
    ]);
    expect(state.asked).toEqual([ID, ID, ID]);
    expect(state.likeAsked).toEqual([ID, ID, ID]);
    expect(container.querySelector('[data-testid="received-title"]')).toBeNull();
    expect(container.querySelector('[data-testid="received-like"]')).toBeNull();
  });

  it('after a completed withdrawal, a retry the user asks for gets its own reread: not available, the withdrawal, or details with no action', async () => {
    for (const [what, recheck, testid] of [
      ['grant ended', gone(), 'received-missing'],
      ['asset withdrawn', withdrawal(ID), 'received-withdrawn'],
      ['viewable, state still 404', ok(detailOf(ID, 'harbour, now.jpg')), 'received-title'],
    ] as const) {
      signIn(bob);
      state.asked = [];
      state.likeAsked = [];
      state.likeCalls = [];
      state.detail.set(ID, [ok(detailOf(ID, 'harbour.jpg')), ok(detailOf(ID, 'harbour.jpg')), recheck]);
      // Liked, then unliked after the withdrawal; then a Like fails and so
      // does its state read; the retry's read answers 404 (and repeats).
      state.like.set(ID, [ok({ liked: true }), ok({ liked: false }), refused(500, 'boom'), refused(404, 'received asset not found')]);
      state.likeAnswers = [noContent(), refused(500, 'boom')];
      const { container, unmount } = render(ReceivedAssetView, { props: { id: ID } });
      await undoWhileReadable(container);
      await fireEvent.click(screen.getByTestId('received-like-submit'));
      await waitFor(() => expect(container.querySelector('[data-testid="received-like-retry"]'), what).not.toBeNull());
      expect(state.likeAsked, what).toEqual([ID, ID, ID]);
      await fireEvent.click(screen.getByTestId('received-like-retry'));
      await waitFor(() => expect(state.asked, what).toEqual([ID, ID, ID]));
      await waitFor(() => expect(container.querySelector(`[data-testid="${testid}"]`), what).not.toBeNull());
      for (let i = 0; i < 5; i++) await settle();
      expect(container.querySelector('[data-testid="received-like"]'), what).toBeNull();
      expect(container.querySelector('[data-testid="received-like-notice"]'), what).toBeNull();
      if (testid === 'received-title') {
        // Inside the retry's chain a second 404 stops: the current details,
        // no action, and nothing read again.
        expect(screen.getByTestId('received-title').textContent, what).toContain('harbour, now.jpg');
        expect(state.likeAsked, what).toEqual([ID, ID, ID, ID, ID]);
      } else {
        expect(container.querySelector('[data-testid="received-title"]'), what).toBeNull();
        expect(state.likeAsked, what).toEqual([ID, ID, ID, ID]);
      }
      expect(state.asked, what).toEqual([ID, ID, ID]);
      unmount();
    }
  });

  it('a sign-out clears the record at once, reads nothing, and drops a late record answer', async () => {
    signIn(bob);
    state.detail.set(ID, ok(detailOf(ID, 'seen.jpg')));
    const c = await shown();
    signIn(null, []);
    await waitFor(() => expect(screen.getByTestId('received-missing')).toBeTruthy());
    expect(c.querySelector('[data-testid="received-title"]')).toBeNull();
    expect(c.querySelector('[data-testid="received-like"]')).toBeNull();
    expect(state.asked).toEqual([ID]);
    // A record read in flight when the account goes away is not shown, then
    // or later, and nothing is read for nobody.
    const held = deferred();
    state.detail.set(ID, held.promise);
    signIn(carol);
    await waitFor(() => expect(state.asked).toEqual([ID, ID]));
    signIn(null, []);
    await settle();
    held.resolve(ok(detailOf(ID, 'late.jpg')));
    await settle();
    await settle();
    expect(c.textContent).not.toContain('late.jpg');
    expect(screen.getByTestId('received-missing')).toBeTruthy();
    expect(state.asked).toEqual([ID, ID]);
    expect(state.likeAsked).toEqual([ID]);
  });

  it('a record answer late for an earlier account is dropped; the new account sees only its own read', async () => {
    signIn(bob);
    const late = deferred();
    state.detail.set(ID, late.promise);
    const { container } = render(ReceivedAssetView, { props: { id: ID } });
    await waitFor(() => expect(state.asked).toEqual([ID]));
    state.detail.set(ID, ok(detailOf(ID, 'for carol.jpg')));
    signIn(carol);
    await waitFor(() => expect(screen.getByTestId('received-title').textContent).toContain('for carol.jpg'));
    late.resolve(ok(detailOf(ID, 'for bob.jpg')));
    await settle();
    await settle();
    expect(container.textContent).not.toContain('for bob.jpg');
    expect(state.asked).toEqual([ID, ID]);
    expect(state.likeAsked).toEqual([ID]);
  });

  it('a Like refused 404 hides the record at once and reads it again: withdrawn shows the notice, refused shows not available', async () => {
    for (const [what, recheck, testid] of [
      ['withdrawn since', withdrawal(ID), 'received-withdrawn'],
      ['no longer granted', gone(), 'received-missing'],
    ] as const) {
      signIn(bob);
      state.asked = [];
      state.likeCalls = [];
      state.detail.set(ID, ok(detailOf(ID, 'harbour.jpg')));
      state.likeAnswers = [refused(404, 'received asset not found')];
      const { container, unmount } = render(ReceivedAssetView, { props: { id: ID } });
      await waitFor(() => expect(container.querySelector('[data-testid="received-like-submit"]')).not.toBeNull());
      const held = deferred();
      state.detail.set(ID, held.promise);
      await fireEvent.click(screen.getByTestId('received-like-submit'));
      await waitFor(() => expect(state.asked).toEqual([ID, ID]));
      expect(container.querySelector('[data-testid="received-title"]'), what).toBeNull();
      expect(container.querySelector('[data-testid="received-like"]'), what).toBeNull();
      held.resolve(recheck);
      await waitFor(() => expect(container.querySelector(`[data-testid="${testid}"]`), what).not.toBeNull());
      expect(container.querySelector('[data-testid="received-title"]'), what).toBeNull();
      unmount();
    }
  });

  it('a Like refused 404 whose recheck is viewable again shows the fresh record and its state, read again', async () => {
    signIn(bob);
    state.detail.set(ID, ok(detailOf(ID, 'harbour.jpg')));
    state.like.set(ID, [ok({ liked: false }), ok({ liked: true })]);
    state.likeAnswers = [refused(404, 'received asset not found')];
    const c = await shown();
    state.detail.set(ID, ok(detailOf(ID, 'harbour, refreshed.jpg')));
    await fireEvent.click(screen.getByTestId('received-like-submit'));
    await waitFor(() => expect(screen.getByTestId('received-title').textContent).toContain('harbour, refreshed.jpg'));
    await waitFor(() => expect(action(c)).toBe('withdraw'));
    expect(state.asked).toEqual([ID, ID]);
    expect(state.likeAsked).toEqual([ID, ID]);
    expect(c.querySelector('[data-testid="received-like-notice"]')).toBeNull();
  });

  it('a Like refused 403 closes the action and reads the state again; a failed Like reads it again and shows the error', async () => {
    signIn(bob);
    state.detail.set(ID, ok(detailOf(ID, 'harbour.jpg')));
    state.likeAnswers = [refused(403, 'posts.like capability required')];
    const c = await shown();
    await fireEvent.click(screen.getByTestId('received-like-submit'));
    await waitFor(() => expect(screen.getByTestId('received-like-refused').textContent).toContain('account.received.like_refused'));
    await waitFor(() => expect(state.likeAsked).toEqual([ID, ID]));
    expect(action(c)).toBeNull();
    expect(screen.getByTestId('received-title').textContent).toContain('harbour.jpg');
  });

  it('a Like that fails reads the state again and shows what the server says, with the error', async () => {
    signIn(bob);
    state.detail.set(ID, ok(detailOf(ID, 'harbour.jpg')));
    state.like.set(ID, [ok({ liked: false }), ok({ liked: true })]);
    state.likeAnswers = [refused(500, 'boom')];
    const c = await shown();
    await fireEvent.click(screen.getByTestId('received-like-submit'));
    await waitFor(() => expect(action(c)).toBe('withdraw'));
    expect(screen.getByTestId('received-like-error').textContent).toContain('account.received_posts.like_failed');
    expect(c.querySelector('[data-testid="received-like-notice"]')).toBeNull();
  });

  it('a navigation to another record during a Like drops its late result and shows the new record with its own state', async () => {
    signIn(bob);
    state.detail.set(ID, ok(detailOf(ID, 'first.jpg')));
    state.detail.set(ID2, ok(detailOf(ID2, 'second.jpg')));
    const answer = deferred();
    state.likeAnswers = [answer.promise];
    const { container, rerender } = render(ReceivedAssetView, { props: { id: ID } });
    await waitFor(() => expect(container.querySelector('[data-testid="received-like-submit"]')).not.toBeNull());
    await fireEvent.click(screen.getByTestId('received-like-submit'));
    await settle();
    await rerender({ id: ID2 });
    expect(container.textContent).not.toContain('first.jpg');
    await waitFor(() => expect(screen.getByTestId('received-title').textContent).toContain('second.jpg'));
    await waitFor(() => expect(action(container)).toBe('like'));
    answer.resolve(noContent());
    await settle();
    expect(action(container)).toBe('like');
    expect(container.querySelector('[data-testid="received-like-notice"]')).toBeNull();
    expect(state.likeAsked).toEqual([ID, ID2]);
  });

  it('a change of account clears the record at once, drops a late Like result and a late state, and reads for the new account', async () => {
    signIn(bob);
    state.detail.set(ID, ok(detailOf(ID, 'seen.jpg')));
    const lateState = deferred();
    state.like.set(ID, [lateState.promise, ok({ liked: false })]);
    const { container } = render(ReceivedAssetView, { props: { id: ID } });
    await waitFor(() => expect(state.likeAsked).toEqual([ID]));
    const detailHeld = deferred();
    state.detail.set(ID, detailHeld.promise);
    signIn(carol);
    await waitFor(() => expect(state.asked).toEqual([ID, ID]));
    expect(container.querySelector('[data-testid="received-title"]')).toBeNull();
    lateState.resolve(ok({ liked: true }));
    detailHeld.resolve(ok(detailOf(ID, 'seen.jpg')));
    await waitFor(() => expect(action(container)).toBe('like'));
    expect(container.querySelector('[data-testid="received-unlike"]')).toBeNull();
    // A Like in flight for carol, then bob again: its late answer is dropped.
    const answer = deferred();
    state.likeAnswers = [answer.promise];
    await fireEvent.click(screen.getByTestId('received-like-submit'));
    await settle();
    state.detail.set(ID, ok(detailOf(ID, 'seen.jpg')));
    signIn(bob);
    await waitFor(() => expect(state.asked).toEqual([ID, ID, ID]));
    await waitFor(() => expect(action(container)).toBe('like'));
    answer.resolve(noContent());
    await settle();
    expect(container.querySelector('[data-testid="received-like-notice"]')).toBeNull();
    expect(action(container)).toBe('like');
  });

  it('a Like click for an account no longer signed in is not sent, before any effect runs', async () => {
    signIn(bob);
    state.detail.set(ID, ok(detailOf(ID, 'seen.jpg')));
    await shown();
    const button = screen.getByTestId('received-like-submit') as HTMLButtonElement;
    auth.user = carol;
    button.dispatchEvent(new MouseEvent('click', { bubbles: true, cancelable: true }));
    await settle();
    expect(state.likeCalls).toEqual([]);
  });
});

describe('ReceivedAssetView comment form (rendered, #1608)', () => {
  const settle = () => new Promise((r) => setTimeout(r, 0));
  const bob = { ref: 7, username: 'bob' } as AuthUser;
  const carol = { ref: 8, username: 'carol' } as AuthUser;
  const created = (id: string): Answer => ({
    data: { received_asset_id: id, activity_uri: 'https://receiver.example/activities/1', content: 'Hello.' },
    error: undefined,
    response: { status: 201 },
  });
  const refused = (status: number, error: string): Answer => ({ data: undefined, error: { error }, response: { status } });
  const withdrawal = (id: string): Answer => ({
    data: undefined,
    error: { id, origin_asset_uri: `https://studio-a.example/assets/${id}`, withdrawn_at: '2026-11-21T09:00:00Z', deleted: '2026-11-21T09:00:00Z', last_version: `https://studio-a.example/assets/${id}/versions/1` },
    response: { status: 410 },
  });
  function signIn(user: AuthUser | null, caps: string[] = ['posts.comment']): void {
    auth.user = user;
    auth.caps = caps;
    auth.capsStatus = 'resolved';
    auth.ready = true;
  }
  afterEach(() => {
    signIn(null, []);
    auth.ready = false;
  });
  // can 'absent' leaves can_comment out of the answer (an older server).
  const commentable = (id: string, name: string, can: boolean | 'absent' = true) =>
    ok(detailOf(id, name, can === 'absent' ? {} : { can_comment: can }));
  const form = (c: HTMLElement) => c.querySelector('[data-testid="received-comment-form"]');
  async function shown(id = ID) {
    const r = render(ReceivedAssetView, { props: { id } });
    await waitFor(() => expect(r.container.querySelector('[data-testid="received-title"]')).not.toBeNull());
    await settle();
    return r;
  }
  async function type(text: string): Promise<void> {
    await fireEvent.input(screen.getByTestId('received-comment-body'), { target: { value: text } });
  }

  it('an eligible account comments once with the trimmed body only, and sees the recorded notice with the draft cleared', async () => {
    signIn(bob);
    state.detail.set(ID, commentable(ID, 'harbour.jpg'));
    const answer = deferred();
    state.commentAnswers = [answer.promise];
    const { container } = await shown();
    expect(form(container)).not.toBeNull();
    expect(screen.getByTestId('received-comment-body').getAttribute('aria-describedby')).toBe('received-comment-note');
    await type('  Hello from bob.  ');
    const submit = screen.getByTestId('received-comment-submit') as HTMLButtonElement;
    await fireEvent.click(submit);
    await fireEvent.click(submit);
    await settle();
    expect(state.commentCalls).toEqual([{ id: ID, body: { body: 'Hello from bob.' } }]);
    expect(submit.disabled).toBe(true);
    expect(container.querySelector('[data-testid="received-comment-recorded"]')).toBeNull();
    answer.resolve(created(ID));
    await waitFor(() => expect(screen.getByTestId('received-comment-recorded').textContent).toContain('account.received.comment_recorded'));
    expect((screen.getByTestId('received-comment-body') as HTMLTextAreaElement).value).toBe('');
    expect(state.commentCalls.length).toBe(1);
    // The record's own details and actions are all still there.
    expect(screen.getByTestId('received-title').textContent).toContain('harbour.jpg');
    expect(screen.getByTestId('received-download')).toBeTruthy();
  });

  it('the form stays closed for a view-only account, a detail without the flag, a missing capability and a signed-out visitor', async () => {
    for (const [what, can, caps] of [
      ['can_comment false (view-only)', false, ['posts.comment']],
      ['no can_comment in the answer', 'absent', ['posts.comment']],
      ['no posts.comment', true, ['posts.like']],
    ] as const) {
      signIn(bob, [...caps]);
      state.detail.set(ID, commentable(ID, 'harbour.jpg', can));
      const { container, unmount } = await shown();
      expect(form(container), what).toBeNull();
      expect(container.querySelector('[data-testid="received-commenting"]'), what).toBeNull();
      unmount();
    }
    signIn(bob, ['system.admin']);
    state.detail.set(ID, commentable(ID, 'harbour.jpg'));
    const admin = await shown();
    expect(form(admin.container)).not.toBeNull();
    admin.unmount();
    signIn(null, []);
    const anon = render(ReceivedAssetView, { props: { id: ID } });
    await waitFor(() => expect(screen.getByTestId('received-missing')).toBeTruthy());
    expect(form(anon.container)).toBeNull();
    expect(state.commentCalls).toEqual([]);
  });

  it('a body over 10,000 characters is caught before sending; a failed post keeps the draft for a retry the user starts', async () => {
    signIn(bob);
    state.detail.set(ID, commentable(ID, 'harbour.jpg'));
    await shown();
    await type('é'.repeat(10001));
    await fireEvent.click(screen.getByTestId('received-comment-submit'));
    await settle();
    expect(screen.getByTestId('received-comment-invalid').textContent).toContain('account.received_posts.my_comments_edit_too_long');
    expect(state.commentCalls).toEqual([]);
    state.commentAnswers = [refused(500, 'boom'), created(ID)];
    await type('A retry.');
    await fireEvent.click(screen.getByTestId('received-comment-submit'));
    await waitFor(() => expect(screen.getByTestId('received-comment-error').textContent).toContain('boom'));
    expect((screen.getByTestId('received-comment-body') as HTMLTextAreaElement).value).toBe('A retry.');
    await settle();
    expect(state.commentCalls.length).toBe(1);
    await fireEvent.click(screen.getByTestId('received-comment-submit'));
    await waitFor(() => expect(screen.getByTestId('received-comment-recorded')).toBeTruthy());
    expect(state.commentCalls.length).toBe(2);
  });

  it('a comment refused 403 closes the form until a new read authorises it', async () => {
    signIn(bob);
    state.detail.set(ID, commentable(ID, 'harbour.jpg'));
    state.commentAnswers = [refused(403, 'commenting on this received asset is not allowed')];
    const { container } = await shown();
    await type('Hello.');
    await fireEvent.click(screen.getByTestId('received-comment-submit'));
    await waitFor(() => expect(screen.getByTestId('received-comment-refused').textContent).toContain('account.received.comment_refused'));
    expect(form(container)).toBeNull();
    expect(state.asked).toEqual([ID]);
    await settle();
    expect(state.commentCalls.length).toBe(1);
    await fireEvent.click(screen.getByTestId('received-comment-check-again'));
    await waitFor(() => expect(state.asked).toEqual([ID, ID]));
    await waitFor(() => expect(form(container)).not.toBeNull());
    expect((screen.getByTestId('received-comment-body') as HTMLTextAreaElement).value).toBe('');
    expect(state.commentCalls.length).toBe(1);
  });

  it('a comment refused 404 hides the record at once and reads it once: a withdrawal shows its notice, nothing is posted again', async () => {
    signIn(bob);
    state.detail.set(ID, [commentable(ID, 'harbour.jpg')]);
    state.commentAnswers = [refused(404, 'received asset not found')];
    const { container } = await shown();
    const held = deferred();
    state.detail.set(ID, held.promise);
    await type('Hello.');
    await fireEvent.click(screen.getByTestId('received-comment-submit'));
    await waitFor(() => expect(state.asked).toEqual([ID, ID]));
    expect(container.querySelector('[data-testid="received-title"]')).toBeNull();
    expect(form(container)).toBeNull();
    held.resolve(withdrawal(ID));
    await waitFor(() => expect(screen.getByTestId('received-withdrawn')).toBeTruthy());
    for (let i = 0; i < 3; i++) await settle();
    expect(state.asked).toEqual([ID, ID]);
    expect(state.commentCalls.length).toBe(1);
  });

  it('a comment refused 401 hides the record', async () => {
    signIn(bob);
    state.detail.set(ID, commentable(ID, 'harbour.jpg'));
    state.commentAnswers = [refused(401, 'authentication required')];
    const { container } = await shown();
    await type('Hello.');
    await fireEvent.click(screen.getByTestId('received-comment-submit'));
    await waitFor(() => expect(screen.getByTestId('received-missing')).toBeTruthy());
    expect(container.querySelector('[data-testid="received-title"]')).toBeNull();
    expect(form(container)).toBeNull();
  });

  it('an answer late for an account or asset that changed meanwhile is dropped, and the new form starts empty', async () => {
    signIn(bob);
    state.detail.set(ID, commentable(ID, 'first.jpg'));
    state.detail.set(ID2, commentable(ID2, 'second.jpg'));
    const late = deferred();
    state.commentAnswers = [late.promise];
    const { container, rerender } = await shown();
    await type('For the first asset.');
    await fireEvent.click(screen.getByTestId('received-comment-submit'));
    await settle();
    await rerender({ id: ID2 });
    await waitFor(() => expect(screen.getByTestId('received-title').textContent).toContain('second.jpg'));
    await waitFor(() => expect(form(container)).not.toBeNull());
    expect((screen.getByTestId('received-comment-body') as HTMLTextAreaElement).value).toBe('');
    late.resolve(created(ID));
    await settle();
    expect(container.querySelector('[data-testid="received-comment-recorded"]')).toBeNull();

    // A post pending when the account changes: the new account's form is empty
    // and the late answer shows nothing.
    const late2 = deferred();
    state.commentAnswers = [late2.promise];
    await type('From bob.');
    await fireEvent.click(screen.getByTestId('received-comment-submit'));
    await settle();
    signIn(carol);
    await waitFor(() => expect(state.asked.filter((x) => x === ID2).length).toBe(2));
    await waitFor(() => expect(form(container)).not.toBeNull());
    expect((screen.getByTestId('received-comment-body') as HTMLTextAreaElement).value).toBe('');
    late2.resolve(created(ID2));
    await settle();
    expect(container.querySelector('[data-testid="received-comment-recorded"]')).toBeNull();
    // Losing posts.comment closes the form and drops its draft.
    await type('Draft to drop.');
    auth.caps = [];
    await settle();
    expect(form(container)).toBeNull();
    auth.caps = ['posts.comment'];
    await settle();
    expect((screen.getByTestId('received-comment-body') as HTMLTextAreaElement).value).toBe('');
  });
  it('a pending 404 or 401 whose answer arrives after posts.comment was removed in the same turn neither hides nor reads the record again', async () => {
    for (const status of [404, 401]) {
      signIn(bob);
      state.asked = [];
      state.commentCalls = [];
      state.detail.set(ID, commentable(ID, 'harbour.jpg'));
      const late = deferred();
      state.commentAnswers = [late.promise];
      const { container, unmount } = await shown();
      await type('Hello.');
      await fireEvent.click(screen.getByTestId('received-comment-submit'));
      await settle();
      expect(state.commentCalls.length, String(status)).toBe(1);
      // The capability goes, and the answer arrives, in the same turn.
      auth.caps = [];
      late.resolve(refused(status, 'no'));
      for (let i = 0; i < 3; i++) await settle();
      expect(state.asked, String(status)).toEqual([ID]);
      expect(container.querySelector('[data-testid="received-title"]'), String(status)).not.toBeNull();
      expect(container.querySelector('[data-testid="received-missing"]'), String(status)).toBeNull();
      expect(container.querySelector('[data-testid="received-comment-recorded"]'), String(status)).toBeNull();
      expect(form(container), String(status)).toBeNull();
      unmount();
    }
  });

  it('a stale form submitted during an account or asset change starts no request for the new account or asset', async () => {
    signIn(bob);
    state.detail.set(ID, commentable(ID, 'first.jpg'));
    state.detail.set(ID2, commentable(ID2, 'second.jpg'));
    const { container, rerender } = await shown();
    await type('A draft for the first asset.');
    const old = form(container) as HTMLFormElement;
    // The account changes; the old form's submit fires in the same turn,
    // before it is disposed, and again once it is detached.
    signIn(carol);
    old.dispatchEvent(new Event('submit', { bubbles: true, cancelable: true }));
    await settle();
    old.dispatchEvent(new Event('submit', { bubbles: true, cancelable: true }));
    await settle();
    expect(state.commentCalls).toEqual([]);
    // Carol's own form, after her read, starts empty.
    await waitFor(() => expect(form(container)).not.toBeNull());
    expect((screen.getByTestId('received-comment-body') as HTMLTextAreaElement).value).toBe('');
    // The asset changes: the replaced form's submit sends nothing for the new asset.
    await type('A draft before navigating.');
    const replaced = form(container) as HTMLFormElement;
    await rerender({ id: ID2 });
    replaced.dispatchEvent(new Event('submit', { bubbles: true, cancelable: true }));
    await waitFor(() => expect(screen.getByTestId('received-title').textContent).toContain('second.jpg'));
    replaced.dispatchEvent(new Event('submit', { bubbles: true, cancelable: true }));
    await settle();
    expect(state.commentCalls).toEqual([]);
  });
});
