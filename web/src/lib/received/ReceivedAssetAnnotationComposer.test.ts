// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// #1578 ReceivedAssetAnnotationComposer on its own: it sends only while its
// read still owns the page for the same signed-in account, keeps the context
// and size it was created with, offers a rectangle only with a size, and an
// answer that arrives after its read stopped owning the page reaches neither
// the form nor the page's callbacks.

import { fireEvent, render, screen, waitFor } from '@testing-library/svelte';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';

import { auth, type AuthUser } from '$stores/auth.svelte';

const ID = '7d6f1c2a-3b4e-4f5a-8b9c-0d1e2f3a4b5c';

type Answer = { data?: unknown; error?: unknown; response: { status: number } };

const state = vi.hoisted(() => ({
  answers: [] as unknown[],
  calls: [] as { path: string; id: string | undefined; body: unknown }[],
}));

vi.mock('$api/client', () => ({
  api: {
    POST: async (path: string, opts?: { params?: { path?: { id?: string } }; body?: unknown }) => {
      state.calls.push({ path, id: opts?.params?.path?.id, body: opts?.body });
      return await state.answers.shift();
    },
  },
}));
vi.mock('$stores/lang.svelte', () => ({
  t: (key: string, vars?: Record<string, string>) => (vars ? `${key} ${Object.values(vars).join(' ')}` : key),
}));

import ReceivedAssetAnnotationComposer from './ReceivedAssetAnnotationComposer.svelte';

const settle = () => new Promise((r) => setTimeout(r, 0));
const bob = { ref: 7, username: 'bob' } as AuthUser;

function deferred(): { promise: Promise<Answer>; resolve: (a: Answer) => void } {
  let resolve!: (a: Answer) => void;
  const promise = new Promise<Answer>((r) => (resolve = r));
  return { promise, resolve };
}

beforeEach(() => {
  state.answers = [];
  state.calls = [];
  auth.user = bob;
  auth.caps = ['posts.comment'];
  auth.capsStatus = 'resolved';
  auth.ready = true;
});
afterEach(() => {
  auth.user = null;
  auth.caps = [];
  auth.ready = false;
});

function mount(geometry: { width: number; height: number } | null, owns: () => boolean) {
  const calls = { gone: 0, signedOut: 0, checkAgain: 0 };
  const r = render(ReceivedAssetAnnotationComposer, {
    props: {
      ctx: { id: ID, viewer: 7, read: 1 },
      geometry,
      owns,
      onGone: () => calls.gone++,
      onSignedOut: () => calls.signedOut++,
      onCheckAgain: () => calls.checkAgain++,
    },
  });
  return { ...r, calls };
}

describe('ReceivedAssetAnnotationComposer (#1578)', () => {
  it('sends nothing while its read does not own the page or the account differs', async () => {
    let owned = false;
    mount(null, () => owned);
    await fireEvent.input(screen.getByTestId('received-annotation-body'), { target: { value: 'Hello.' } });
    await fireEvent.click(screen.getByTestId('received-annotation-submit'));
    await settle();
    expect(state.calls).toEqual([]);
    owned = true;
    auth.user = { ref: 8, username: 'carol' } as AuthUser;
    await fireEvent.click(screen.getByTestId('received-annotation-submit'));
    await settle();
    expect(state.calls).toEqual([]);
  });

  it('a 404 or 401 that arrives after its read stopped owning the page reaches no callback and paints nothing', async () => {
    for (const status of [404, 401]) {
      state.calls = [];
      let owned = true;
      const late = deferred();
      state.answers = [late.promise];
      const { calls, container, unmount } = mount(null, () => owned);
      await fireEvent.input(screen.getByTestId('received-annotation-body'), { target: { value: 'Hello.' } });
      await fireEvent.click(screen.getByTestId('received-annotation-submit'));
      await settle();
      expect(state.calls.length, String(status)).toBe(1);
      owned = false;
      late.resolve({ data: undefined, error: { error: 'no' }, response: { status } });
      for (let i = 0; i < 3; i++) await settle();
      expect(calls, String(status)).toEqual({ gone: 0, signedOut: 0, checkAgain: 0 });
      expect(container.querySelector('[data-testid="received-annotation-recorded"]'), String(status)).toBeNull();
      unmount();
    }
  });

  it('offers a rectangle only with a size, and names that size', async () => {
    const without = mount(null, () => true);
    expect(without.container.querySelector('[data-testid="received-annotation-region"]')).toBeNull();
    without.unmount();
    const withSize = mount({ width: 640, height: 480 }, () => true);
    await fireEvent.click(screen.getByTestId('received-annotation-region-toggle'));
    await waitFor(() => expect(withSize.container.textContent).toContain('account.received.annotation_region_hint 640 480'));
    expect(screen.getByTestId('received-annotation-region-w').getAttribute('max')).toBe('640');
    expect(screen.getByTestId('received-annotation-region-h').getAttribute('max')).toBe('480');
  });
});
