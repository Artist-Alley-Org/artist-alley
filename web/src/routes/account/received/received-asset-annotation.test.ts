// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// #1578 the annotation form on /account/received/[id] (ReceivedAssetView):
// RENDERED-DOM assertions against a mocked API. The form is shown only while
// the record read for this id and account says `can_annotate` and the account
// holds posts.comment (or system.admin); it sends the trimmed text, the
// motivation, an optional language and, only when the verified original's
// own measured size is known and that original is readable here, an optional
// rectangle inside it; a 202 is "recorded", never "delivered"; a 404 hides
// the record and reads it again once, a 401 hides it, a 403 closes the form
// until a new read authorises it, a 400 and any other failure keep the draft
// for a retry the user starts; and an answer late for an account or version
// that changed meanwhile paints nothing, while the new form starts empty. The
// comment form beside it is unchanged.

import { fireEvent, render, screen, waitFor } from '@testing-library/svelte';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';

import { auth, type AuthUser } from '$stores/auth.svelte';

const ID = '7d6f1c2a-3b4e-4f5a-8b9c-0d1e2f3a4b5c';
const ID2 = '0a1b2c3d-4e5f-4a6b-8c7d-9e0f1a2b3c4d';

type Answer = { data?: unknown; error?: unknown; response: { status: number } };
const ok = (data: unknown): Answer => ({ data, error: undefined, response: { status: 200 } });
const gone = (): Answer => ({ data: undefined, error: { error: 'received asset not found' }, response: { status: 404 } });

const state = vi.hoisted(() => ({
  detail: new Map<string, Answer | Answer[]>(),
  asked: [] as string[],
  annotationAnswers: [] as unknown[],
  annotationCalls: [] as { id: string | undefined; body: unknown }[],
  otherPosts: [] as string[],
}));

vi.mock('$api/client', () => ({
  api: {
    GET: async (path: string, opts?: { params?: { path?: { id?: string } } }) => {
      if (path === '/federation/received-assets/{id}/like') {
        return { data: { liked: false }, error: undefined, response: { status: 200 } };
      }
      const id = opts?.params?.path?.id ?? '';
      state.asked.push(id);
      const next = state.detail.get(id);
      if (Array.isArray(next)) return (next.length > 1 ? next.shift() : next[0]) ?? gone();
      return next ?? gone();
    },
    POST: async (path: string, opts?: { params?: { path?: { id?: string } }; body?: unknown }) => {
      if (path === '/federation/received-assets/{id}/annotations') {
        state.annotationCalls.push({ id: opts?.params?.path?.id, body: opts?.body });
        return await state.annotationAnswers.shift();
      }
      state.otherPosts.push(path);
      return { data: undefined, error: { error: 'unexpected' }, response: { status: 500 } };
    },
    DELETE: async () => ({ data: undefined, error: undefined, response: { status: 204 } }),
  },
}));

vi.mock('$app/state', () => ({ page: { params: { id: ID }, url: new URL('http://x/account/received') } }));
vi.mock('$app/navigation', () => ({ afterNavigate: (fn: () => void) => queueMicrotask(fn), goto: async () => {} }));
vi.mock('$stores/lang.svelte', () => ({ t: (key: string) => key }));

import ReceivedAssetView from '$lib/received/ReceivedAssetView.svelte';

function detailOf(id: string, name: string, extra: Record<string, unknown> = {}, original: Record<string, unknown> = {}) {
  const o = {
    position: 0,
    role: 'original',
    sha256: 'ab'.repeat(32),
    size_bytes: 2048,
    declared_media_type: 'image/png',
    declared_original_filename: name,
    detected_media_type: 'image/png',
    detected_by: 'net/http.DetectContentType',
    state: 'verified',
    pixel_width: 800,
    pixel_height: 600,
    geometry_by: 'image.DecodeConfig',
    ...original,
  };
  return {
    asset: {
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
      original: o,
    },
    activity_uri: 'https://studio-a.example/activities/1',
    actor_uri: 'https://studio-a.example/users/alice',
    files: [o],
    declared: {},
    original_available: true,
    can_comment: false,
    can_annotate: true,
    ...extra,
  };
}

function deferred(): { promise: Promise<Answer>; resolve: (a: Answer) => void } {
  let resolve!: (a: Answer) => void;
  const promise = new Promise<Answer>((r) => (resolve = r));
  return { promise, resolve };
}

const settle = () => new Promise((r) => setTimeout(r, 0));
const bob = { ref: 7, username: 'bob' } as AuthUser;
const carol = { ref: 8, username: 'carol' } as AuthUser;
const recorded = (id: string): Answer => ({
  data: { received_asset_id: id, activity_uri: 'https://receiver.example/activities/1', status: 'recorded' },
  error: undefined,
  response: { status: 202 },
});
const refused = (status: number, error: string): Answer => ({ data: undefined, error: { error }, response: { status } });

function signIn(user: AuthUser | null, caps: string[] = ['posts.comment']): void {
  auth.user = user;
  auth.caps = caps;
  auth.capsStatus = 'resolved';
  auth.ready = true;
}
const form = (c: HTMLElement) => c.querySelector('[data-testid="received-annotation-form"]');
async function shown(id = ID) {
  const r = render(ReceivedAssetView, { props: { id } });
  await waitFor(() => expect(r.container.querySelector('[data-testid="received-title"]')).not.toBeNull());
  await settle();
  return r;
}
async function type(text: string): Promise<void> {
  await fireEvent.input(screen.getByTestId('received-annotation-body'), { target: { value: text } });
}
const submit = () => fireEvent.click(screen.getByTestId('received-annotation-submit'));
/** Pick an option of a bound select as a user does: the option selected, then its events. */
async function choose(testid: string, value: string): Promise<void> {
  const select = screen.getByTestId(testid) as HTMLSelectElement;
  select.value = value;
  expect(select.value).toBe(value);
  await fireEvent.change(select);
  await fireEvent.input(select);
}

beforeEach(() => {
  state.detail = new Map();
  state.asked = [];
  state.annotationAnswers = [];
  state.annotationCalls = [];
  state.otherPosts = [];
});
afterEach(() => {
  signIn(null, []);
  auth.ready = false;
});

describe('ReceivedAssetView annotation form (rendered, #1578)', () => {
  it('an eligible account annotates once with the trimmed text, motivation and language, and sees "recorded", not "delivered"', async () => {
    signIn(bob);
    state.detail.set(ID, ok(detailOf(ID, 'harbour.png')));
    const answer = deferred();
    state.annotationAnswers = [answer.promise];
    const { container } = await shown();
    expect(form(container)).not.toBeNull();
    expect(screen.getByTestId('received-annotation-body').getAttribute('aria-describedby')).toBe('received-annotation-note');
    expect(container.querySelector('[data-testid="received-comment-form"]')).toBeNull();
    await type('  The horizon is tilted.  ');
    await choose('received-annotation-motivation', 'describing');
    await choose('received-annotation-language', 'fr');
    await submit();
    await submit();
    await settle();
    expect(state.annotationCalls).toEqual([{ id: ID, body: { body: 'The horizon is tilted.', motivation: 'describing', language: 'fr' } }]);
    expect((screen.getByTestId('received-annotation-submit') as HTMLButtonElement).disabled).toBe(true);
    answer.resolve(recorded(ID));
    await waitFor(() => expect(screen.getByTestId('received-annotation-recorded').textContent).toContain('account.received.annotation_recorded'));
    expect((screen.getByTestId('received-annotation-body') as HTMLTextAreaElement).value).toBe('');
    expect(state.annotationCalls.length).toBe(1);
    expect(state.otherPosts).toEqual([]);
    expect(screen.getByTestId('received-download')).toBeTruthy();
  });

  it('stays closed without can_annotate, without the capability and for a signed-out visitor; the comment form is unaffected', async () => {
    for (const [what, extra, caps] of [
      ['can_annotate false', { can_annotate: false, can_comment: true }, ['posts.comment']],
      ['no can_annotate in the answer', { can_annotate: undefined, can_comment: true }, ['posts.comment']],
      ['no posts.comment', {}, ['posts.like']],
    ] as const) {
      signIn(bob, [...caps]);
      state.detail.set(ID, ok(detailOf(ID, 'harbour.png', { ...extra })));
      const { container, unmount } = await shown();
      expect(form(container), what).toBeNull();
      expect(container.querySelector('[data-testid="received-annotating"]'), what).toBeNull();
      if ('can_comment' in extra) expect(container.querySelector('[data-testid="received-comment-form"]'), what).not.toBeNull();
      unmount();
    }
    signIn(bob, ['system.admin']);
    state.detail.set(ID, ok(detailOf(ID, 'harbour.png')));
    const admin = await shown();
    expect(form(admin.container)).not.toBeNull();
    admin.unmount();
    signIn(null, []);
    const anon = render(ReceivedAssetView, { props: { id: ID } });
    await waitFor(() => expect(screen.getByTestId('received-missing')).toBeTruthy());
    expect(form(anon.container)).toBeNull();
    expect(state.annotationCalls).toEqual([]);
  });

  it("offers a rectangle only with the verified original's measured size while that original is readable, and sends only one inside it", async () => {
    for (const [what, extra, original] of [
      ['no measured size', {}, { pixel_width: undefined, pixel_height: undefined }],
      ['the original not readable here', { original_available: false }, {}],
      ['an original not verified', {}, { state: 'pending' }],
    ] as const) {
      signIn(bob);
      state.detail.set(ID, ok(detailOf(ID, 'harbour.png', { ...extra }, { ...original })));
      const { container, unmount } = await shown();
      expect(form(container), what).not.toBeNull();
      expect(container.querySelector('[data-testid="received-annotation-region"]'), what).toBeNull();
      unmount();
    }
    signIn(bob);
    state.detail.set(ID, ok(detailOf(ID, 'harbour.png')));
    state.annotationAnswers = [recorded(ID)];
    const { container } = await shown();
    await fireEvent.click(screen.getByTestId('received-annotation-region-toggle'));
    await type('The sky.');
    const set = async (k: string, v: number) => fireEvent.input(screen.getByTestId(`received-annotation-region-${k}`), { target: { value: String(v) } });
    await set('x', 100);
    await set('y', 0);
    await set('w', 701);
    await set('h', 600);
    await submit();
    await settle();
    expect(screen.getByTestId('received-annotation-invalid').textContent).toContain('account.received.annotation_region_invalid');
    expect(state.annotationCalls).toEqual([]);
    await set('w', 700);
    await submit();
    await waitFor(() => expect(screen.getByTestId('received-annotation-recorded')).toBeTruthy());
    expect(state.annotationCalls).toEqual([
      { id: ID, body: { body: 'The sky.', motivation: 'commenting', region: { x: 100, y: 0, w: 700, h: 600 } } },
    ]);
    expect(container.querySelector('[data-testid="received-annotation-region-x"]')).toBeNull();
  });

  it('text over 4096 UTF-8 bytes is caught before sending; a 400 and a failure keep the draft for a retry the user starts', async () => {
    signIn(bob);
    state.detail.set(ID, ok(detailOf(ID, 'harbour.png')));
    await shown();
    await type('€'.repeat(1366));
    await submit();
    await settle();
    expect(screen.getByTestId('received-annotation-invalid').textContent).toContain('account.received.annotation_too_long');
    expect(state.annotationCalls).toEqual([]);
    state.annotationAnswers = [refused(400, 'the region lies outside the original'), refused(500, 'boom'), recorded(ID)];
    await type('A retry.');
    await submit();
    await waitFor(() => expect(screen.getByTestId('received-annotation-invalid').textContent).toContain('the region lies outside the original'));
    expect((screen.getByTestId('received-annotation-body') as HTMLTextAreaElement).value).toBe('A retry.');
    await submit();
    await waitFor(() => expect(screen.getByTestId('received-annotation-error').textContent).toContain('account.received.annotation_failed'));
    expect((screen.getByTestId('received-annotation-body') as HTMLTextAreaElement).value).toBe('A retry.');
    await settle();
    expect(state.annotationCalls.length).toBe(2);
    await submit();
    await waitFor(() => expect(screen.getByTestId('received-annotation-recorded')).toBeTruthy());
    expect(state.annotationCalls.length).toBe(3);
  });

  it('403 closes the form until a new read; 404 hides the record and reads it once; 401 hides it', async () => {
    signIn(bob);
    state.detail.set(ID, ok(detailOf(ID, 'harbour.png')));
    state.annotationAnswers = [refused(403, 'posts.comment capability required')];
    const { container, unmount } = await shown();
    await type('Hello.');
    await submit();
    await waitFor(() => expect(screen.getByTestId('received-annotation-refused').textContent).toContain('account.received.annotation_refused'));
    expect(form(container)).toBeNull();
    await fireEvent.click(screen.getByTestId('received-annotation-check-again'));
    await waitFor(() => expect(state.asked).toEqual([ID, ID]));
    await waitFor(() => expect(form(container)).not.toBeNull());
    expect((screen.getByTestId('received-annotation-body') as HTMLTextAreaElement).value).toBe('');
    unmount();

    state.asked = [];
    state.detail.set(ID, [ok(detailOf(ID, 'harbour.png')), gone()]);
    state.annotationAnswers = [refused(404, 'received asset not found')];
    const second = await shown();
    await type('Hello.');
    await submit();
    await waitFor(() => expect(screen.getByTestId('received-missing')).toBeTruthy());
    await settle();
    expect(state.asked).toEqual([ID, ID]);
    expect(second.container.querySelector('[data-testid="received-title"]')).toBeNull();
    second.unmount();

    state.detail.set(ID, ok(detailOf(ID, 'harbour.png')));
    state.annotationAnswers = [refused(401, 'authentication required')];
    const third = await shown();
    await type('Hello.');
    await submit();
    await waitFor(() => expect(screen.getByTestId('received-missing')).toBeTruthy());
    expect(form(third.container)).toBeNull();
  });

  it('an answer late for a version or account that changed meanwhile paints nothing, and the new form starts empty', async () => {
    signIn(bob);
    state.detail.set(ID, ok(detailOf(ID, 'first.png')));
    state.detail.set(ID2, ok(detailOf(ID2, 'second.png')));
    const late = deferred();
    state.annotationAnswers = [late.promise];
    const { container, rerender } = await shown();
    await type('For the first version.');
    await submit();
    await settle();
    await rerender({ id: ID2 });
    await waitFor(() => expect(screen.getByTestId('received-title').textContent).toContain('second.png'));
    await waitFor(() => expect(form(container)).not.toBeNull());
    expect((screen.getByTestId('received-annotation-body') as HTMLTextAreaElement).value).toBe('');
    late.resolve(recorded(ID));
    await settle();
    expect(container.querySelector('[data-testid="received-annotation-recorded"]')).toBeNull();

    const late2 = deferred();
    state.annotationAnswers = [late2.promise];
    await type('From bob.');
    await submit();
    await settle();
    signIn(carol);
    await waitFor(() => expect(state.asked.filter((x) => x === ID2).length).toBe(2));
    await waitFor(() => expect(form(container)).not.toBeNull());
    expect((screen.getByTestId('received-annotation-body') as HTMLTextAreaElement).value).toBe('');
    late2.resolve(refused(404, 'received asset not found'));
    await settle();
    expect(container.querySelector('[data-testid="received-annotation-recorded"]')).toBeNull();
    expect(screen.getByTestId('received-title').textContent).toContain('second.png');
    expect(state.annotationCalls.map((c) => c.id)).toEqual([ID, ID2]);
  });
});
