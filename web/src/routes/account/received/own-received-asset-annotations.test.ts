// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// #1578 /account/received/my-annotations: RENDERED-DOM assertions against a
// mocked API, with the real (reactive) auth store. The list's own lifecycle
// (paging, account changes, the withdrawal) is OwnContributionList's,
// covered through the other contribution pages; this suite covers what the
// annotation page adds:
//   - every request goes to /federation/received-asset-contributions/annotations;
//   - each row shows its text as plain text, its selection and its local
//     revision, and a link to the received asset only when the server gives
//     one; nothing of a studio, peer or recipient is shown;
//   - "Edit annotation" is offered only with can_revise and posts.comment; a
//     rectangle only with original_size, and without it a save keeps the
//     recorded region unchanged; a save sends the row's revision as
//     expected_revision and the trimmed text, and a 202 says it is recorded
//     here and updates the row;
//   - a 409 keeps the draft and offers to read the annotation again, after
//     which the newest revision is sent; a 404 closes the editor and the
//     withdrawal stays; a region outside the size is caught before sending;
//   - a change of account drops the open editor and its draft.

import { fireEvent, render, screen, waitFor } from '@testing-library/svelte';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';

import { auth, type AuthUser } from '$stores/auth.svelte';

const A1 = '1a2b3c4d-5e6f-4a7b-8c9d-0e1f2a3b4c5d';
const A2 = '2b3c4d5e-6f7a-4b8c-9d0e-1f2a3b4c5d6e';
const REC = '3c4d5e6f-7a8b-4c9d-8e1f-2a3b4c5d6e7f';

type Answer = { data?: unknown; error?: unknown; response: { status: number } };
const ok = (data: unknown, status = 200): Answer => ({ data, error: undefined, response: { status } });
const refused = (status: number, error: string): Answer => ({ data: undefined, error: { error }, response: { status } });
const done = (): Answer => ({ data: undefined, error: undefined, response: { status: 204 } });

const state = vi.hoisted(() => ({
  calls: [] as { method: string; path: string; id?: string; body?: unknown }[],
  list: [] as unknown[],
  read: [] as unknown[],
  revise: [] as unknown[],
  withdraw: [] as unknown[],
}));

vi.mock('$api/client', () => ({
  api: {
    GET: async (path: string, opts?: { params?: { path?: { id?: string } } }) => {
      state.calls.push({ method: 'GET', path, id: opts?.params?.path?.id });
      if (path === '/federation/received-asset-contributions/annotations/{id}') return await state.read.shift();
      if (path === '/federation/received-asset-contributions/annotations') {
        const next = state.list.length > 1 ? state.list.shift() : state.list[0];
        return (await next) ?? ok({ items: [] });
      }
      return refused(500, `unexpected GET ${path}`);
    },
    PATCH: async (path: string, opts?: { params?: { path?: { id?: string } }; body?: unknown }) => {
      state.calls.push({ method: 'PATCH', path, id: opts?.params?.path?.id, body: opts?.body });
      return await state.revise.shift();
    },
    DELETE: async (path: string, opts?: { params?: { path?: { id?: string } } }) => {
      state.calls.push({ method: 'DELETE', path, id: opts?.params?.path?.id });
      return await state.withdraw.shift();
    },
  },
}));

vi.mock('$stores/lang.svelte', () => ({
  t: (key: string, vars?: Record<string, string>) => (vars ? `${key} ${Object.values(vars).join(',')}` : key),
}));

import MyAnnotationsPage from './my-annotations/+page.svelte';

const LIST = '/federation/received-asset-contributions/annotations';
const ONE = '/federation/received-asset-contributions/annotations/{id}';
const bob = { ref: 7, username: 'bob' } as AuthUser;
const carol = { ref: 8, username: 'carol' } as AuthUser;

function signIn(user: AuthUser | null, caps: string[] = []): void {
  auth.user = user;
  auth.caps = caps;
  auth.capsStatus = 'resolved';
  auth.ready = true;
}

const item = (over: Record<string, unknown> = {}) => ({
  id: A1,
  recorded_at: '2026-12-14T08:15:00Z',
  revision: 1,
  withdrawn: false,
  body: 'The horizon is tilted.',
  motivation: 'commenting',
  can_revise: true,
  received_asset_id: REC,
  ...over,
});
const rows = (c: HTMLElement) => [...c.querySelectorAll<HTMLElement>('[data-testid="own-asset-annotation"]')];
const row = (c: HTMLElement, id: string) => rows(c).find((r) => r.dataset.id === id)!;
const within = (c: HTMLElement, id: string, testid: string) => row(c, id).querySelector<HTMLElement>(`[data-testid="${testid}"]`);

beforeEach(() => {
  state.calls = [];
  state.list = [];
  state.read = [];
  state.revise = [];
  state.withdraw = [];
  signIn(bob, ['posts.comment']);
});

afterEach(() => {
  signIn(null, []);
  auth.ready = false;
  for (const c of state.calls) {
    expect(c.path.startsWith(LIST), `${c.method} ${c.path}`).toBe(true);
  }
});

describe('/account/received/my-annotations (rendered)', () => {
  it('shows each own annotation as plain text with its selection, revision and link, and nothing of the studio', async () => {
    state.list = [
      ok({
        items: [
          item({ body: '<b>Not markup</b>', peer: 'https://studio-a.example', recipient: 'https://studio-a.example/users/alice' }),
          item({ id: A2, revision: 3, region: { x: 1, y: 2, w: 30, h: 40 }, received_asset_id: undefined, can_revise: false }),
        ],
      }),
    ];
    const { container } = render(MyAnnotationsPage);
    await waitFor(() => expect(rows(container).length).toBe(2));
    expect(state.calls).toEqual([{ method: 'GET', path: LIST, id: undefined }]);
    expect(within(container, A1, 'own-asset-annotation-body')!.textContent).toBe('<b>Not markup</b>');
    expect(container.querySelector('b')).toBeNull();
    expect(within(container, A1, 'own-asset-annotation-selection')!.textContent).toContain('account.received.my_annotations_whole');
    expect(within(container, A2, 'own-asset-annotation-selection')!.textContent).toContain('account.received.my_annotations_region 1,2,30,40');
    expect(within(container, A2, 'own-asset-annotation-revision')!.textContent).toContain('account.received.my_annotations_revision 3');
    expect((within(container, A1, 'own-asset-annotation-open') as HTMLAnchorElement).getAttribute('href')).toBe(`/account/received/${REC}`);
    expect(within(container, A2, 'own-asset-annotation-open')).toBeNull();
    expect(container.textContent).not.toContain('studio-a.example');
    // Editing only where the server allows it.
    expect(within(container, A1, 'own-asset-annotation-edit')).not.toBeNull();
    expect(within(container, A2, 'own-asset-annotation-edit')).toBeNull();
  });

  it('offers no edit without posts.comment, and still withdraws through the annotation endpoint', async () => {
    signIn(bob, []);
    state.list = [ok({ items: [item(), item({ id: A2 })] })];
    state.withdraw = [done()];
    const { container } = render(MyAnnotationsPage);
    await waitFor(() => expect(rows(container).length).toBe(2));
    expect(container.querySelector('[data-testid="own-asset-annotation-edit"]')).toBeNull();
    await fireEvent.click(within(container, A1, 'own-asset-annotation-withdraw')!);
    await waitFor(() => expect(rows(container).map((r) => r.dataset.id)).toEqual([A2]));
    expect(state.calls.filter((c) => c.method === 'DELETE')).toEqual([{ method: 'DELETE', path: ONE, id: A1 }]);
  });

  it('edits with the row revision as expected_revision and the trimmed text, without a region control when no size is given', async () => {
    state.list = [ok({ items: [item()] })];
    state.revise = [ok({ id: A1, revision: 2, activity_uri: 'https://local.example/activities/r2' }, 202)];
    const { container } = render(MyAnnotationsPage);
    await waitFor(() => expect(rows(container).length).toBe(1));
    await fireEvent.click(within(container, A1, 'own-asset-annotation-edit')!);
    const draft = screen.getByTestId('own-asset-annotation-draft') as HTMLTextAreaElement;
    expect(draft.value).toBe('The horizon is tilted.');
    expect(container.querySelector('[data-testid="own-asset-annotation-region"]')).toBeNull();
    await fireEvent.input(draft, { target: { value: '  The horizon leans left.  ' } });
    await fireEvent.click(screen.getByTestId('own-asset-annotation-save'));
    await waitFor(() => expect(screen.getByTestId('own-asset-annotation-recorded')).toBeTruthy());
    expect(state.calls.filter((c) => c.method === 'PATCH')).toEqual([
      { method: 'PATCH', path: ONE, id: A1, body: { expected_revision: 1, annotation: { body: 'The horizon leans left.', motivation: 'commenting' } } },
    ]);
    expect(container.querySelector('[data-testid="own-asset-annotation-editor"]')).toBeNull();
    expect(within(container, A1, 'own-asset-annotation-body')!.textContent).toBe('The horizon leans left.');
    expect(within(container, A1, 'own-asset-annotation-revision')!.textContent).toContain('account.received.my_annotations_revision 2');
  });

  it('offers a rectangle only with the measured size, prefilled, and refuses one outside it before sending', async () => {
    state.list = [ok({ items: [item({ region: { x: 10, y: 20, w: 30, h: 40 }, original_size: { width: 100, height: 80 } })] })];
    const { container } = render(MyAnnotationsPage);
    await waitFor(() => expect(rows(container).length).toBe(1));
    await fireEvent.click(within(container, A1, 'own-asset-annotation-edit')!);
    expect((screen.getByTestId('own-asset-annotation-region-toggle') as HTMLInputElement).checked).toBe(true);
    expect((screen.getByTestId('own-asset-annotation-region-w') as HTMLInputElement).value).toBe('30');
    await fireEvent.input(screen.getByTestId('own-asset-annotation-region-w'), { target: { value: '95' } });
    await fireEvent.click(screen.getByTestId('own-asset-annotation-save'));
    await waitFor(() => expect(screen.getByTestId('own-asset-annotation-invalid')).toBeTruthy());
    expect(state.calls.filter((c) => c.method === 'PATCH')).toEqual([]);
  });

  it('without original_size offers no rectangle, and a text edit keeps the recorded region unchanged', async () => {
    state.list = [ok({ items: [item({ region: { x: 10, y: 20, w: 30, h: 40 } })] })];
    state.revise = [ok({ id: A1, revision: 2, activity_uri: 'x' }, 202)];
    const { container } = render(MyAnnotationsPage);
    await waitFor(() => expect(rows(container).length).toBe(1));
    await fireEvent.click(within(container, A1, 'own-asset-annotation-edit')!);
    expect(container.querySelector('[data-testid="own-asset-annotation-region"]')).toBeNull();
    await fireEvent.input(screen.getByTestId('own-asset-annotation-draft'), { target: { value: 'The left tower leans.' } });
    await fireEvent.click(screen.getByTestId('own-asset-annotation-save'));
    await waitFor(() => expect(screen.getByTestId('own-asset-annotation-recorded')).toBeTruthy());
    expect(state.calls.filter((c) => c.method === 'PATCH').map((c) => c.body)).toEqual([
      { expected_revision: 1, annotation: { body: 'The left tower leans.', motivation: 'commenting', region: { x: 10, y: 20, w: 30, h: 40 } } },
    ]);
    expect(within(container, A1, 'own-asset-annotation-selection')!.textContent).toContain('account.received.my_annotations_region 10,20,30,40');
  });

  it('on a 409 keeps the draft, reads the annotation again and then sends the newest revision', async () => {
    state.list = [ok({ items: [item()] })];
    state.revise = [refused(409, 'the annotation changed since that revision; read it again'), ok({ id: A1, revision: 4, activity_uri: 'x' }, 202)];
    state.read = [ok(item({ revision: 3, body: 'Edited elsewhere.' }))];
    const { container } = render(MyAnnotationsPage);
    await waitFor(() => expect(rows(container).length).toBe(1));
    await fireEvent.click(within(container, A1, 'own-asset-annotation-edit')!);
    await fireEvent.input(screen.getByTestId('own-asset-annotation-draft'), { target: { value: 'My draft.' } });
    await fireEvent.click(screen.getByTestId('own-asset-annotation-save'));
    await waitFor(() => expect(screen.getByTestId('own-asset-annotation-stale')).toBeTruthy());
    expect((screen.getByTestId('own-asset-annotation-draft') as HTMLTextAreaElement).value).toBe('My draft.');
    expect((screen.getByTestId('own-asset-annotation-save') as HTMLButtonElement).disabled).toBe(true);
    await fireEvent.click(screen.getByTestId('own-asset-annotation-reload'));
    await waitFor(() => expect(container.querySelector('[data-testid="own-asset-annotation-stale"]')).toBeNull());
    expect((screen.getByTestId('own-asset-annotation-draft') as HTMLTextAreaElement).value).toBe('My draft.');
    await fireEvent.click(screen.getByTestId('own-asset-annotation-save'));
    await waitFor(() => expect(screen.getByTestId('own-asset-annotation-recorded')).toBeTruthy());
    expect(state.calls.filter((c) => c.method !== 'GET' || c.path === ONE).map((c) => [c.method, (c.body as { expected_revision?: number })?.expected_revision])).toEqual([
      ['PATCH', 1],
      ['GET', undefined],
      ['PATCH', 3],
    ]);
  });

  it('a 404 on saving closes the editor and drops the draft, and the withdrawal stays available', async () => {
    state.list = [ok({ items: [item()] })];
    state.revise = [refused(404, 'not found')];
    state.withdraw = [done()];
    const { container } = render(MyAnnotationsPage);
    await waitFor(() => expect(rows(container).length).toBe(1));
    await fireEvent.click(within(container, A1, 'own-asset-annotation-edit')!);
    await fireEvent.input(screen.getByTestId('own-asset-annotation-draft'), { target: { value: 'Lost draft.' } });
    await fireEvent.click(screen.getByTestId('own-asset-annotation-save'));
    await waitFor(() => expect(screen.getByTestId('own-asset-annotation-unavailable')).toBeTruthy());
    expect(container.querySelector('[data-testid="own-asset-annotation-editor"]')).toBeNull();
    expect(container.querySelector('[data-testid="own-asset-annotation-edit"]')).toBeNull();
    expect(container.textContent).not.toContain('Lost draft.');
    await fireEvent.click(within(container, A1, 'own-asset-annotation-withdraw')!);
    await waitFor(() => expect(rows(container).length).toBe(0));
  });

  it('a change of account drops the open editor and its draft', async () => {
    state.list = [ok({ items: [item()] }), ok({ items: [item({ id: A2, body: "Carol's annotation." })] })];
    const { container } = render(MyAnnotationsPage);
    await waitFor(() => expect(rows(container).length).toBe(1));
    await fireEvent.click(within(container, A1, 'own-asset-annotation-edit')!);
    await fireEvent.input(screen.getByTestId('own-asset-annotation-draft'), { target: { value: "Bob's draft." } });
    signIn(carol, ['posts.comment']);
    await waitFor(() => expect(rows(container).map((r) => r.dataset.id)).toEqual([A2]));
    expect(container.querySelector('[data-testid="own-asset-annotation-editor"]')).toBeNull();
    expect(container.textContent).not.toContain("Bob's draft.");
    expect(container.textContent).not.toContain('The horizon is tilted.');
  });
});
