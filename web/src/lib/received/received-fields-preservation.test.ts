// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// #1776 the received asset's custom values (current_fields) and its
// preservation history, RENDERED against a mocked API. What must hold:
//   - every value shape reads as its type says, false and 0 included, a
//     vocabulary value as its local labels with their codes, an unexpected
//     shape as marked JSON text, and every value (markup included) as
//     plain text;
//   - the reader view shows only the values the server listed, never a
//     claim, and links field administrators (only them) to the review;
//   - the preservation history is read only when asked for, its two
//     groups stay apart with their own empty states and their own
//     truncation notices, outcomes read as outcomes, a failure offers a
//     retry, a 404 hides the record and reads it again once, and a late
//     answer for an earlier record never shows for a later one.

import { fireEvent, render, screen, waitFor } from '@testing-library/svelte';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';

import { auth, type AuthUser } from '$stores/auth.svelte';

const ID = '7d6f1c2a-3b4e-4f5a-8b9c-0d1e2f3a4b5c';
const ID2 = '0a1b2c3d-4e5f-4a6b-8c7d-9e0f1a2b3c4d';
const PEER = '11111111-2222-4333-8444-555555555555';
const HASH = 'ab'.repeat(32);

type Answer = { data?: unknown; error?: unknown; response: { status: number } };
const ok = (data: unknown): Answer => ({ data, error: undefined, response: { status: 200 } });
const refused = (status: number): Answer => ({ data: undefined, error: { error: 'refused' }, response: { status } });

const state = vi.hoisted(() => ({
  detail: new Map<string, unknown[]>(),
  detailAsked: [] as string[],
  preservation: new Map<string, unknown[]>(),
  preservationAsked: [] as string[],
}));

function next(q: unknown[] | undefined): unknown {
  if (!q || q.length === 0) return undefined;
  return q.length > 1 ? q.shift() : q[0];
}

vi.mock('$api/client', () => ({
  api: {
    GET: async (path: string, opts?: { params?: { path?: { id?: string } } }) => {
      const id = opts?.params?.path?.id ?? '';
      if (path === '/federation/received-assets/{id}') {
        state.detailAsked.push(id);
        return (await next(state.detail.get(id))) ?? refused(404);
      }
      if (path === '/federation/received-assets/{id}/like') return ok({ liked: false });
      if (path === '/federation/received-assets/{id}/preservation') {
        state.preservationAsked.push(id);
        return (await next(state.preservation.get(id))) ?? refused(500);
      }
      return refused(500);
    },
    POST: async () => refused(500),
    DELETE: async () => refused(500),
  },
}));

vi.mock('$stores/lang.svelte', () => ({
  t: (key: string, vars?: Record<string, unknown>) => (vars ? `${key} ${JSON.stringify(vars)}` : key),
}));

import ReceivedAssetView from '$lib/received/ReceivedAssetView.svelte';
import ReceivedFields from '$lib/received/ReceivedFields.svelte';
import { readReceivedField, type ReceivedAssetCurrentFields } from '$lib/received/received';

function original() {
  return {
    position: 0,
    role: 'original',
    sha256: HASH,
    size_bytes: 3,
    declared_media_type: 'image/png',
    declared_original_filename: 'harbour.png',
    detected_media_type: 'image/png',
    detected_by: 'net/http.DetectContentType',
    state: 'verified',
  };
}

function detailOf(id: string, extra: Record<string, unknown> = {}) {
  const o = original();
  return {
    asset: {
      id,
      peer_id: PEER,
      peer_url: 'https://studio-a.example',
      peer_name: 'Studio A',
      origin_asset_uri: `https://studio-a.example/assets/${id}`,
      version_uri: `https://studio-a.example/assets/${id}/versions/1`,
      version_number: 1,
      sensitivity: 'public',
      received_at: '2026-12-20T10:00:00Z',
      completed_at: '2026-12-20T10:01:00Z',
      original: o,
    },
    activity_uri: 'https://studio-a.example/activities/1',
    actor_uri: 'https://studio-a.example/users/alice',
    files: [o],
    declared: {},
    original_available: true,
    ...extra,
  };
}

function fieldsOf(fields: unknown[]): ReceivedAssetCurrentFields {
  return {
    profile: 'asset-fields-1',
    revision_id: '22222222-3333-4444-8555-666666666666',
    activity_uri: 'https://studio-a.example/activities/fields-1',
    actor_uri: 'https://studio-a.example/users/alice',
    version_uri: 'https://studio-a.example/assets/x/versions/1',
    file_set_sha256: 'cd'.repeat(32),
    published: '2026-12-20T10:00:00.123456789Z',
    published_seconds: 1797760800,
    published_nanos: 123456789,
    fields: fields as ReceivedAssetCurrentFields['fields'],
  };
}

const FIELD = (code: string, type: string, value: unknown, extra: Record<string, unknown> = {}) => ({
  field_id: '33333333-4444-4555-8666-777777777777',
  code,
  type,
  label: `Local ${code}`,
  value,
  ...extra,
});

function history(over: Record<string, unknown> = {}, checked: Record<string, unknown> = {}) {
  return {
    record_id: ID,
    reported_by_origin: [
      { event_type: 'fixity-check', outcome: 'failure', date_time: '2026-12-21T09:00:00Z', sha256: HASH, file_position: 0, received_at: '2026-12-21T09:00:05Z' },
      { event_type: 'transfer', outcome: 'success', date_time: '2026-12-20T09:00:00Z', received_at: '2026-12-20T09:00:05Z' },
    ],
    reported_by_origin_truncated: false,
    checked_here: {
      files: [{ position: 0, role: 'original', sha256: HASH, state: 'verified', verified_at: '2026-12-20T10:01:00Z' }],
      events: [{ event_type: 'fixity-check', outcome: 'success', occurred_at: '2026-12-20T10:01:00Z', file_position: 0, sha256: HASH }],
      events_truncated: false,
      ...checked,
    },
    ...over,
  };
}

function deferred(): { promise: Promise<Answer>; resolve: (a: Answer) => void } {
  let resolve!: (a: Answer) => void;
  const promise = new Promise<Answer>((r) => (resolve = r));
  return { promise, resolve };
}

beforeEach(() => {
  state.detail = new Map();
  state.detailAsked = [];
  state.preservation = new Map();
  state.preservationAsked = [];
  auth.user = { ref: 1, username: 'reader' } as AuthUser;
  auth.caps = [];
  auth.capsStatus = 'resolved';
  auth.ready = true;
});

afterEach(() => {
  auth.user = null;
  auth.caps = [];
  auth.ready = false;
});

describe('readReceivedField', () => {
  it('reads every value shape as its type says, false and zero included', () => {
    expect(readReceivedField({ type: 'text', value: '' })).toEqual({ kind: 'text', text: '' });
    expect(readReceivedField({ type: 'longtext', value: 'a\nb' })).toEqual({ kind: 'text', text: 'a\nb' });
    expect(readReceivedField({ type: 'number', value: 0 })).toEqual({ kind: 'text', text: '0' });
    expect(readReceivedField({ type: 'number', value: -1.5 })).toEqual({ kind: 'text', text: '-1.5' });
    expect(readReceivedField({ type: 'boolean', value: false })).toEqual({ kind: 'boolean', value: false });
    expect(readReceivedField({ type: 'boolean', value: true })).toEqual({ kind: 'boolean', value: true });
    expect(readReceivedField({ type: 'date', value: '2026-02-29' })).toEqual({ kind: 'text', text: '2026-02-29' });
    expect(readReceivedField({ type: 'datetime', value: '2026-12-20T10:00:00.5Z' })).toEqual({ kind: 'text', text: '2026-12-20T10:00:00.5Z' });
    expect(readReceivedField({ type: 'select', value: 'red', option_labels: ['Red'] })).toEqual({ kind: 'options', options: [{ code: 'red', label: 'Red' }] });
    expect(readReceivedField({ type: 'multi_select', value: ['a', 'b'], option_labels: ['A'] })).toEqual({
      kind: 'options',
      options: [{ code: 'a', label: 'A' }, { code: 'b', label: null }],
    });
    expect(readReceivedField({ type: 'multi_select', value: [] })).toEqual({ kind: 'options', options: [] });
    expect(readReceivedField({ type: 'tree', value: 'root' })).toEqual({ kind: 'options', options: [{ code: 'root', label: null }] });
  });

  it('never interprets a shape its type does not allow', () => {
    expect(readReceivedField({ type: 'text', value: 5 })).toEqual({ kind: 'other', text: '5' });
    expect(readReceivedField({ type: 'boolean', value: 'false' })).toEqual({ kind: 'other', text: '"false"' });
    expect(readReceivedField({ type: 'number', value: '0' })).toEqual({ kind: 'other', text: '"0"' });
    expect(readReceivedField({ type: 'multi_select', value: ['a', 1] })).toEqual({ kind: 'other', text: '["a",1]' });
    expect(readReceivedField({ type: 'rich_text', value: '<b>x</b>' })).toEqual({ kind: 'other', text: '"<b>x</b>"' });
  });
});

describe('ReceivedFields (rendered)', () => {
  it('shows local labels, every shape, and markup as text', () => {
    const { container } = render(ReceivedFields, {
      fields: fieldsOf([
        FIELD('caption', 'text', '<img src=x onerror="window.__pwned=1">'),
        FIELD('count', 'number', 0),
        FIELD('approved', 'boolean', false),
        FIELD('colour', 'multi_select', ['red', 'blue'], { option_labels: ['Red <i>', 'Blue'] }),
        FIELD('odd', 'text', { not: 'text' }),
      ]),
      peerName: 'Studio <A>',
    });
    const value = (code: string) => container.querySelector<HTMLElement>(`[data-testid="received-field"][data-code="${code}"]`);
    expect(container.querySelector('img')).toBeNull();
    expect(container.querySelector('i')).toBeNull();
    expect(value('caption')?.textContent).toContain('<img src=x onerror="window.__pwned=1">');
    expect(value('count')?.textContent?.trim()).toBe('0');
    const flag = value('approved')?.querySelector('[data-testid="received-field-boolean"]') as HTMLElement;
    expect(flag.dataset.value).toBe('false');
    expect(flag.textContent?.trim()).toBe('account.received.fields.no');
    const opts = [...(value('colour')?.querySelectorAll('[data-testid="received-field-option"]') ?? [])].map((o) => o.textContent?.replace(/\s+/g, ' ').trim());
    expect(opts).toEqual(['Red <i> red', 'Blue blue']);
    expect(value('odd')?.dataset.kind).toBe('other');
    expect(value('odd')?.textContent).toContain('{"not":"text"}');
    expect(screen.getAllByTestId('received-field-label').map((l) => l.textContent)).toEqual([
      'Local caption', 'Local count', 'Local approved', 'Local colour', 'Local odd',
    ]);
    expect(container.textContent).toContain('"peer":"Studio <A>"');
  });
});

describe('ReceivedAssetView custom values', () => {
  it('shows the listed values and no review link to a reader', async () => {
    state.detail.set(ID, [ok(detailOf(ID, { current_fields: fieldsOf([FIELD('count', 'number', 0)]) }))]);
    render(ReceivedAssetView, { id: ID });
    await waitFor(() => expect(screen.getByTestId('received-fields')).toBeTruthy());
    expect(screen.queryByTestId('received-field-claims-link')).toBeNull();
  });

  it('shows no custom-values section when the server lists none', async () => {
    state.detail.set(ID, [ok(detailOf(ID))]);
    render(ReceivedAssetView, { id: ID });
    await waitFor(() => expect(screen.getByTestId('received-title')).toBeTruthy());
    expect(screen.queryByTestId('received-fields')).toBeNull();
  });

  it('links a field administrator to the review, never showing a claim itself', async () => {
    auth.caps = ['fields.admin'];
    state.detail.set(ID, [ok(detailOf(ID))]);
    render(ReceivedAssetView, { id: ID });
    await waitFor(() => expect(screen.getByTestId('received-field-claims-link')).toBeTruthy());
    const a = screen.getByTestId('received-field-claims-link').querySelector('a');
    expect(a?.getAttribute('href')).toBe(`/admin/federation/received/${ID}/field-claims`);
    expect(screen.queryByTestId('field-claim')).toBeNull();
  });
});

describe('ReceivedAssetView preservation history', () => {
  it('is read only when asked for, with the two groups apart', async () => {
    state.detail.set(ID, [ok(detailOf(ID))]);
    state.preservation.set(ID, [ok(history())]);
    render(ReceivedAssetView, { id: ID });
    await waitFor(() => expect(screen.getByTestId('received-preservation-show')).toBeTruthy());
    expect(state.preservationAsked).toEqual([]);
    await fireEvent.click(screen.getByTestId('received-preservation-show'));
    await waitFor(() => expect(screen.getByTestId('received-preservation-reported')).toBeTruthy());
    expect(state.preservationAsked).toEqual([ID]);
    const reported = screen.getByTestId('received-preservation-reported');
    const checked = screen.getByTestId('received-preservation-checked');
    const reports = reported.querySelectorAll('[data-testid="received-preservation-report"]');
    expect([...reports].map((r) => (r as HTMLElement).dataset.outcome)).toEqual(['failure', 'success']);
    expect(reports[0].querySelector('[data-testid="received-preservation-report-outcome"]')?.textContent).toBe('account.received.preservation.outcome_failure');
    expect(reports[1].querySelector('[data-testid="received-preservation-report-no-file"]')).not.toBeNull();
    // The failure the origin reported changes nothing checked here.
    expect(checked.querySelector('[data-testid="received-preservation-file"]')?.getAttribute('data-state')).toBe('verified');
    expect(checked.querySelectorAll('[data-testid="received-preservation-check"]')).toHaveLength(1);
    expect(reported.querySelector('[data-testid="received-preservation-check"]')).toBeNull();
    expect(checked.querySelector('[data-testid="received-preservation-report"]')).toBeNull();
    expect(screen.queryByTestId('received-preservation-reported-truncated')).toBeNull();
    expect(screen.queryByTestId('received-preservation-events-truncated')).toBeNull();
  });

  it('says each list is truncated on its own, and each list empty on its own', async () => {
    state.detail.set(ID, [ok(detailOf(ID))]);
    state.preservation.set(ID, [
      ok(history({ reported_by_origin_truncated: true }, { events: [] })),
      ok(history({ reported_by_origin: [] }, { events_truncated: true })),
    ]);
    render(ReceivedAssetView, { id: ID });
    await waitFor(() => expect(screen.getByTestId('received-preservation-show')).toBeTruthy());
    await fireEvent.click(screen.getByTestId('received-preservation-show'));
    await waitFor(() => expect(screen.getByTestId('received-preservation-reported-truncated')).toBeTruthy());
    expect(screen.queryByTestId('received-preservation-events-truncated')).toBeNull();
    expect(screen.getByTestId('received-preservation-events-empty')).toBeTruthy();
    expect(screen.queryByTestId('received-preservation-reported-empty')).toBeNull();
    await fireEvent.click(screen.getByTestId('received-preservation-refresh'));
    await waitFor(() => expect(screen.getByTestId('received-preservation-events-truncated')).toBeTruthy());
    expect(screen.queryByTestId('received-preservation-reported-truncated')).toBeNull();
    expect(screen.getByTestId('received-preservation-reported-empty')).toBeTruthy();
  });

  it('shows outcomes and tokens it does not know as received, as text', async () => {
    state.detail.set(ID, [ok(detailOf(ID))]);
    state.preservation.set(ID, [
      ok(history({ reported_by_origin: [{ event_type: '<b>new-token</b>', outcome: 'odd', date_time: 'not-a-date', received_at: '2026-12-21T09:00:05Z' }] })),
    ]);
    const { container } = render(ReceivedAssetView, { id: ID });
    await waitFor(() => expect(screen.getByTestId('received-preservation-show')).toBeTruthy());
    await fireEvent.click(screen.getByTestId('received-preservation-show'));
    await waitFor(() => expect(screen.getByTestId('received-preservation-report')).toBeTruthy());
    const row = screen.getByTestId('received-preservation-report');
    expect(row.textContent).toContain('<b>new-token</b>');
    expect(row.textContent).toContain('odd');
    expect(row.textContent).toContain('not-a-date');
    expect(container.querySelector('[data-testid="received-preservation-report"] b')).toBeNull();
  });

  it('a failed read offers a retry and keeps nothing', async () => {
    state.detail.set(ID, [ok(detailOf(ID))]);
    state.preservation.set(ID, [refused(500), ok(history())]);
    render(ReceivedAssetView, { id: ID });
    await waitFor(() => expect(screen.getByTestId('received-preservation-show')).toBeTruthy());
    await fireEvent.click(screen.getByTestId('received-preservation-show'));
    await waitFor(() => expect(screen.getByTestId('received-preservation-error')).toBeTruthy());
    expect(screen.queryByTestId('received-preservation-reported')).toBeNull();
    await fireEvent.click(screen.getByTestId('received-preservation-retry'));
    await waitFor(() => expect(screen.getByTestId('received-preservation-reported')).toBeTruthy());
  });

  it('a 404 hides the record and reads it again once', async () => {
    state.detail.set(ID, [ok(detailOf(ID)), refused(404)]);
    state.preservation.set(ID, [refused(404)]);
    render(ReceivedAssetView, { id: ID });
    await waitFor(() => expect(screen.getByTestId('received-preservation-show')).toBeTruthy());
    await fireEvent.click(screen.getByTestId('received-preservation-show'));
    await waitFor(() => expect(screen.getByTestId('received-missing')).toBeTruthy());
    expect(state.detailAsked).toEqual([ID, ID]);
    expect(screen.queryByTestId('received-preservation')).toBeNull();
  });

  it('a late answer for an earlier record never shows for the next one', async () => {
    const late = deferred();
    state.detail.set(ID, [ok(detailOf(ID))]);
    state.detail.set(ID2, [ok(detailOf(ID2))]);
    state.preservation.set(ID, [late.promise]);
    const view = render(ReceivedAssetView, { id: ID });
    await waitFor(() => expect(screen.getByTestId('received-preservation-show')).toBeTruthy());
    await fireEvent.click(screen.getByTestId('received-preservation-show'));
    await waitFor(() => expect(screen.getByTestId('received-preservation-loading')).toBeTruthy());
    await view.rerender({ id: ID2 });
    await waitFor(() => expect(screen.getByTestId('received-source').textContent).toContain(ID2));
    late.resolve(ok(history()));
    await new Promise((r) => setTimeout(r, 20));
    expect(screen.queryByTestId('received-preservation-reported')).toBeNull();
    expect(screen.getByTestId('received-preservation-show')).toBeTruthy();
    expect(state.preservationAsked).toEqual([ID]);
  });

  it('an answer for another record id is not shown', async () => {
    state.detail.set(ID, [ok(detailOf(ID))]);
    state.preservation.set(ID, [ok({ ...history(), record_id: ID2 })]);
    render(ReceivedAssetView, { id: ID });
    await waitFor(() => expect(screen.getByTestId('received-preservation-show')).toBeTruthy());
    await fireEvent.click(screen.getByTestId('received-preservation-show'));
    await waitFor(() => expect(screen.getByTestId('received-preservation-error')).toBeTruthy());
    expect(screen.queryByTestId('received-preservation-reported')).toBeNull();
  });
});
