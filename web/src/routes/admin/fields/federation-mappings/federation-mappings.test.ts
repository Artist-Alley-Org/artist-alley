// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// #1776 peer field mappings: the mappings page and the approve panel,
// RENDERED against a mocked API. What must hold:
//   - nothing is read without a resolved fields.admin;
//   - a peer's whole chain is read (every page), grouped by code, with the
//     current decision the one nothing follows; a chain that cannot be read
//     whole, or has no single current decision, offers no action;
//   - a revoke names its exact approval, a newer decision since is said as
//     such, an answer that never arrives offers the same revoke again, and
//     the decisions are read again after every definite answer;
//   - an approval is offered only for an adopted receipt item, sends the
//     reviewed definition, the receipt, the chosen peer and exactly the
//     current decision as `expected`, only after the operator confirms;
//     201 and a replayed 200 are said apart, a 409 reads the decision
//     again, an incompatible local field says why, and an answer that never
//     arrives locks the panel on the same bytes;
//   - a change of operator clears the panel.

import { fireEvent, render, screen, waitFor } from '@testing-library/svelte';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';

import { auth, type AuthUser } from '$stores/auth.svelte';

vi.mock('$app/state', async () => await import('../../../../../vitest-stubs/reactive-router.svelte'));
vi.mock('$app/navigation', async () => await import('../../../../../vitest-stubs/reactive-router.svelte'));
import { resetRouter, visits } from '../../../../../vitest-stubs/reactive-router.svelte';

const PEER = 'a1b2c3d4-0000-4000-8000-000000000001';
const RECEIPT = 'b1b2c3d4-0000-4000-8000-000000000002';
const LOCAL = 'c1b2c3d4-0000-4000-8000-000000000003';
const A1 = 'd1b2c3d4-0000-4000-8000-000000000004';
const A2 = 'd1b2c3d4-0000-4000-8000-000000000005';
const A3 = 'd1b2c3d4-0000-4000-8000-000000000006';
const DIGEST = 'sha256:' + 'e'.repeat(64);

function source(code = 'caption') {
  return {
    code,
    label: 'Caption',
    description: '',
    type: 'text',
    subject_kind: 'asset' as const,
    required: false,
    searchable: true,
    display_group: '',
    display_order: 0,
    options: null,
    regexp_filter: null,
    display_condition: null,
    show_on_card: false,
    show_in_advanced_search: true,
    show_on_upload: true,
    edit_tab: null,
    open_vocabulary: false,
  };
}

function approval(id: string, code: string, st: string, over: Record<string, unknown> = {}) {
  return {
    approval_id: id,
    peer_id: PEER,
    code,
    state: st,
    local_field_id: LOCAL,
    source_digest: DIGEST,
    source: source(code),
    receipt_id: RECEIPT,
    receipt_ordinal: 0,
    approved_at: '2026-12-22T10:00:00Z',
    approved_by: 7,
    ended_at: st === 'active' ? null : '2026-12-22T11:00:00Z',
    ended_by: st === 'active' ? null : 7,
    predecessor_id: null,
    successor_id: null,
    ...over,
  };
}

type Page = { items: unknown[]; next_cursor: string | null };
const state = vi.hoisted(() => ({
  // peer -> cursor -> page, or a status to answer.
  pages: new Map<string, Map<string, Page | number>>(),
  mappingAsked: [] as Record<string, unknown>[],
  receipts: new Map<string, unknown>(),
  peers: null as unknown[] | null,
  posts: [] as { url: string; body: string }[],
  // Queue of answers to fetch POSTs: [status, body] or 'network'.
  answers: [] as ([number, unknown] | 'network')[],
}));

vi.mock('$api/client', () => ({
  api: {
    GET: async (path: string, opts?: { params?: { query?: Record<string, unknown>; path?: { receipt_id?: string } } }) => {
      if (path === '/fields/federation-mappings') {
        const q = opts?.params?.query ?? {};
        state.mappingAsked.push(q);
        const p = state.pages.get(String(q.peer_id))?.get(String(q.cursor ?? ''));
        if (p === undefined) return { error: { error: 'no peer' }, response: { status: 404 } };
        if (typeof p === 'number') return { error: { error: 'x' }, response: { status: p } };
        return { data: p, response: { status: 200 } };
      }
      if (path === '/fields/import/receipts/{receipt_id}') {
        const r = state.receipts.get(opts?.params?.path?.receipt_id ?? '');
        return r ? { data: r, response: { status: 200 } } : { error: { error: 'no' }, response: { status: 404 } };
      }
      if (path === '/admin/federation/peers') {
        return state.peers ? { data: { items: state.peers }, response: { status: 200 } } : { error: {}, response: { status: 403 } };
      }
      return { error: { error: 'unexpected ' + path }, response: { status: 500 } };
    },
  },
}));

import MappingsPage from './+page.svelte';
import FieldMappingApprove from '$lib/admin/FieldMappingApprove.svelte';

function chain(items: unknown[], peer = PEER): void {
  state.pages.set(peer, new Map([['', { items, next_cursor: null }]]));
}

function receipt(outcome = 'created', fieldId: string | null = LOCAL) {
  return {
    receipt_id: RECEIPT,
    preview_id: 'f1b2c3d4-0000-4000-8000-000000000007',
    applied_at: '2026-12-22T09:00:00Z',
    actor_ref: 7,
    format: 'aa-field-schema/1',
    document_digest: 'sha256:' + 'c'.repeat(64),
    decisions_digest: 'sha256:' + 'd'.repeat(64),
    source_label: null,
    source_uri: null,
    changed: 1,
    fields: [{ code: 'caption', decision: 'create', outcome, field_id: fieldId, incoming_field_digest: DIGEST }],
  };
}

beforeEach(() => {
  resetRouter('http://localhost/admin/fields/federation-mappings');
  state.pages = new Map();
  state.mappingAsked = [];
  state.receipts = new Map([[RECEIPT, receipt()]]);
  state.peers = null;
  state.posts = [];
  state.answers = [];
  vi.stubGlobal('fetch', async (url: string, init: { body: string }) => {
    state.posts.push({ url, body: init.body });
    const a = state.answers.shift();
    if (a === undefined || a === 'network') throw new TypeError('network down');
    return new Response(JSON.stringify(a[1]), { status: a[0], headers: { 'Content-Type': 'application/json' } });
  });
  auth.ready = true;
  auth.capsStatus = 'resolved';
  auth.caps = ['fields.admin'];
  auth.user = { ref: 7, username: 'op' } as AuthUser;
});

afterEach(() => {
  vi.unstubAllGlobals();
  auth.caps = [];
  auth.user = null;
  auth.ready = false;
});

describe('/admin/fields/federation-mappings', () => {
  it('reads nothing without fields.admin', async () => {
    auth.caps = ['system.audit.read'];
    resetRouter(`http://localhost/admin/fields/federation-mappings?peer=${PEER}`);
    render(MappingsPage);
    expect(screen.getByTestId('mappings-denied')).toBeTruthy();
    await new Promise((r) => setTimeout(r, 10));
    expect(state.mappingAsked).toEqual([]);
  });

  it('reads the whole chain, every page, and shows the current decision per code', async () => {
    state.pages.set(
      PEER,
      new Map<string, Page | number>([
        ['', { items: [approval(A2, 'caption', 'active', { predecessor_id: A1 }), approval(A1, 'caption', 'replaced', { successor_id: A2 })], next_cursor: 'c2' }],
        ['c2', { items: [approval(A3, 'rights', 'revoked')], next_cursor: null }],
      ]),
    );
    resetRouter(`http://localhost/admin/fields/federation-mappings?peer=${PEER}`);
    render(MappingsPage);
    await waitFor(() => expect(screen.getAllByTestId('mapping-code')).toHaveLength(2));
    expect(state.mappingAsked).toEqual([
      { peer_id: PEER, state: 'all', limit: 100 },
      { peer_id: PEER, state: 'all', limit: 100, cursor: 'c2' },
    ]);
    const [caption, rights] = screen.getAllByTestId('mapping-code');
    expect(caption.dataset.state).toBe('active');
    expect(caption.querySelector('[data-testid="mapping-current-id"]')?.textContent).toBe(A2);
    expect(caption.querySelector('[data-testid="mapping-revoke"]')).not.toBeNull();
    expect(caption.querySelectorAll('[data-testid="mapping-history-entry"]')).toHaveLength(2);
    expect(rights.dataset.state).toBe('revoked');
    expect(rights.querySelector('[data-testid="mapping-revoke"]')).toBeNull();
    // Every label is a translation, never a raw key.
    expect(document.body.textContent).not.toMatch(/admin\.fields\./);
  });

  it('narrows to one code with ?code=', async () => {
    chain([approval(A2, 'caption', 'active'), approval(A3, 'rights', 'active')]);
    resetRouter(`http://localhost/admin/fields/federation-mappings?peer=${PEER}&code=rights`);
    render(MappingsPage);
    await waitFor(() => expect(screen.getAllByTestId('mapping-code')).toHaveLength(1));
    expect(screen.getByTestId('mapping-code').dataset.code).toBe('rights');
  });

  it('offers no action on a chain with no single current decision', async () => {
    chain([approval(A2, 'caption', 'active'), approval(A3, 'caption', 'revoked')]);
    resetRouter(`http://localhost/admin/fields/federation-mappings?peer=${PEER}`);
    render(MappingsPage);
    await waitFor(() => expect(screen.getByTestId('mapping-code').dataset.state).toBe('unclear'));
    expect(screen.queryByTestId('mapping-revoke')).toBeNull();
  });

  it('says a chain longer than its bound cannot be read, and shows none of it', async () => {
    const m = new Map<string, Page | number>();
    for (let i = 0; i < 60; i++) m.set(i === 0 ? '' : `c${i}`, { items: [approval(A2, 'caption', 'active')], next_cursor: `c${i + 1}` });
    state.pages.set(PEER, m);
    resetRouter(`http://localhost/admin/fields/federation-mappings?peer=${PEER}`);
    render(MappingsPage);
    await waitFor(() => expect(screen.getByTestId('mappings-problem')).toBeTruthy());
    expect(state.mappingAsked).toHaveLength(50);
    expect(screen.queryByTestId('mapping-code')).toBeNull();
  });

  it('an unknown peer reads as not stored', async () => {
    resetRouter(`http://localhost/admin/fields/federation-mappings?peer=${PEER}`);
    render(MappingsPage);
    await waitFor(() => expect(screen.getByTestId('mappings-problem').textContent).toContain('This instance does not store that peer.'));
  });

  it('revokes the exact approval and reads the decisions again', async () => {
    chain([approval(A2, 'caption', 'active')]);
    resetRouter(`http://localhost/admin/fields/federation-mappings?peer=${PEER}`);
    render(MappingsPage);
    await waitFor(() => expect(screen.getByTestId('mapping-revoke')).toBeTruthy());
    state.answers.push([200, { approval: approval(A2, 'caption', 'revoked'), replayed: false }]);
    chain([approval(A2, 'caption', 'revoked')]);
    await fireEvent.click(screen.getByTestId('mapping-revoke'));
    await waitFor(() => expect(screen.getByTestId('mappings-notice').dataset.kind).toBe('revoked'));
    expect(state.posts).toEqual([{ url: `/api/v1/fields/federation-mappings/${A2}/revoke`, body: '{}' }]);
    await waitFor(() => expect(screen.getByTestId('mapping-code').dataset.state).toBe('revoked'));
    expect(state.mappingAsked).toHaveLength(2);
  });

  it('a newer decision since is a 409, said as such, and the decisions are read again', async () => {
    chain([approval(A2, 'caption', 'active')]);
    resetRouter(`http://localhost/admin/fields/federation-mappings?peer=${PEER}`);
    render(MappingsPage);
    await waitFor(() => expect(screen.getByTestId('mapping-revoke')).toBeTruthy());
    state.answers.push([409, { error: 'changed', reason: 'approval_changed', problems: [], classification: null }]);
    chain([approval(A3, 'caption', 'active', { predecessor_id: A2 }), approval(A2, 'caption', 'replaced', { successor_id: A3 })]);
    await fireEvent.click(screen.getByTestId('mapping-revoke'));
    await waitFor(() => expect(screen.getByTestId('mappings-refusal').dataset.reason).toBe('approval_changed'));
    await waitFor(() => expect(screen.getByTestId('mapping-current-id').textContent).toBe(A3));
  });

  it('an answer that never arrives offers the same revoke again', async () => {
    chain([approval(A2, 'caption', 'active')]);
    resetRouter(`http://localhost/admin/fields/federation-mappings?peer=${PEER}`);
    render(MappingsPage);
    await waitFor(() => expect(screen.getByTestId('mapping-revoke')).toBeTruthy());
    state.answers.push('network');
    await fireEvent.click(screen.getByTestId('mapping-revoke'));
    await waitFor(() => expect(screen.getByTestId('mappings-revoke-unknown')).toBeTruthy());
    expect((screen.getByTestId('mapping-revoke') as HTMLButtonElement).disabled).toBe(true);
    state.answers.push([200, { approval: approval(A2, 'caption', 'revoked'), replayed: true }]);
    await fireEvent.click(screen.getByTestId('mappings-revoke-retry'));
    await waitFor(() => expect(screen.getByTestId('mappings-notice').dataset.kind).toBe('replayed'));
    expect(state.posts.map((p) => p.url)).toEqual([
      `/api/v1/fields/federation-mappings/${A2}/revoke`,
      `/api/v1/fields/federation-mappings/${A2}/revoke`,
    ]);
    expect(screen.queryByTestId('mappings-revoke-unknown')).toBeNull();
  });

  it('a typed peer id is used only once it is a lower-case UUID', async () => {
    chain([approval(A2, 'caption', 'active')]);
    render(MappingsPage);
    expect(screen.getByTestId('mappings-choose')).toBeTruthy();
    const input = screen.getByTestId('mappings-peer-id') as HTMLInputElement;
    await fireEvent.input(input, { target: { value: 'not-a-peer' } });
    await fireEvent.click(screen.getByTestId('mappings-peer-use'));
    expect(visits).toEqual([]);
    await fireEvent.input(input, { target: { value: PEER.toUpperCase() } });
    await fireEvent.click(screen.getByTestId('mappings-peer-use'));
    await waitFor(() => expect(screen.getByTestId('mapping-code')).toBeTruthy());
    expect(visits.at(-1)).toBe(`/admin/fields/federation-mappings?peer=${PEER}`);
  });
});

describe('FieldMappingApprove', () => {
  async function ready(props: Record<string, unknown> = {}) {
    const view = render(FieldMappingApprove, { receiptId: RECEIPT, code: 'caption', source: source(), initialPeer: PEER, ...props });
    await waitFor(() => expect(screen.getByTestId('mapping-approve-expected')).toBeTruthy());
    return view;
  }

  it('sends the reviewed definition, the receipt, the peer and exactly the current decision, after consent', async () => {
    chain([approval(A2, 'caption', 'revoked')]);
    await ready();
    expect(screen.getByTestId('mapping-approve-digest').textContent).toBe(DIGEST);
    expect(document.body.textContent).not.toMatch(/admin\.fields\./);
    const expected = screen.getByTestId('mapping-approve-expected');
    expect(expected.dataset.state).toBe('revoked');
    expect(expected.dataset.approval).toBe(A2);
    const submit = screen.getByTestId('mapping-approve-submit') as HTMLButtonElement;
    expect(submit.disabled).toBe(true);
    await fireEvent.click(screen.getByTestId('mapping-approve-confirm'));
    expect(submit.disabled).toBe(false);
    state.answers.push([201, { approval: approval(A3, 'caption', 'active', { predecessor_id: A2 }), replayed: false }]);
    chain([approval(A3, 'caption', 'active', { predecessor_id: A2 }), approval(A2, 'caption', 'revoked', { successor_id: A3 })]);
    await fireEvent.click(submit);
    await waitFor(() => expect(screen.getByTestId('mapping-approve-result').dataset.replayed).toBe('false'));
    expect(state.posts).toHaveLength(1);
    expect(state.posts[0].url).toBe('/api/v1/fields/federation-mappings');
    expect(JSON.parse(state.posts[0].body)).toEqual({
      peer_id: PEER,
      receipt_id: RECEIPT,
      code: 'caption',
      source: source(),
      expected: { state: 'revoked', approval_id: A2 },
    });
    await waitFor(() => expect(screen.getByTestId('mapping-approve-expected').dataset.approval).toBe(A3));
  });

  it('a first approval expects none, and a replay is said as a replay', async () => {
    chain([]);
    await ready();
    expect(screen.getByTestId('mapping-approve-expected').dataset.state).toBe('none');
    await fireEvent.click(screen.getByTestId('mapping-approve-confirm'));
    state.answers.push([200, { approval: approval(A3, 'caption', 'active'), replayed: true }]);
    await fireEvent.click(screen.getByTestId('mapping-approve-submit'));
    await waitFor(() => expect(screen.getByTestId('mapping-approve-result').dataset.replayed).toBe('true'));
    expect(JSON.parse(state.posts[0].body).expected).toEqual({ state: 'none', approval_id: null });
  });

  it('a 409 says the decision changed and reads it again; nothing is resent', async () => {
    chain([approval(A2, 'caption', 'active')]);
    await ready();
    await fireEvent.click(screen.getByTestId('mapping-approve-confirm'));
    state.answers.push([409, { error: 'changed', reason: 'approval_changed', problems: [], classification: null }]);
    chain([approval(A2, 'caption', 'revoked')]);
    await fireEvent.click(screen.getByTestId('mapping-approve-submit'));
    await waitFor(() => expect(screen.getByTestId('mapping-approve-refusal').dataset.reason).toBe('approval_changed'));
    await waitFor(() => expect(screen.getByTestId('mapping-approve-expected').dataset.state).toBe('revoked'));
    expect((screen.getByTestId('mapping-approve-confirm') as HTMLInputElement).checked).toBe(false);
    expect((screen.getByTestId('mapping-approve-submit') as HTMLButtonElement).disabled).toBe(true);
    expect(state.posts).toHaveLength(1);
  });

  it('an incompatible local field says why, from the classifier', async () => {
    chain([]);
    await ready();
    await fireEvent.click(screen.getByTestId('mapping-approve-confirm'));
    state.answers.push([422, { error: 'incompatible', reason: 'incompatible', problems: [], classification: 'option_mismatch' }]);
    await fireEvent.click(screen.getByTestId('mapping-approve-submit'));
    await waitFor(() => expect(screen.getByTestId('mapping-approve-classification').dataset.classification).toBe('option_mismatch'));
    expect(screen.getByTestId('mapping-approve-refusal').textContent).toContain('An option of the approved definition is missing or moved in the local field.');
  });

  it('an answer that never arrives locks the panel on the same bytes', async () => {
    chain([]);
    await ready();
    await fireEvent.click(screen.getByTestId('mapping-approve-confirm'));
    state.answers.push('network');
    await fireEvent.click(screen.getByTestId('mapping-approve-submit'));
    await waitFor(() => expect(screen.getByTestId('mapping-approve-unknown')).toBeTruthy());
    expect(screen.queryByTestId('mapping-approve-submit')).toBeNull();
    const discard = screen.getByTestId('mapping-approve-discard') as HTMLButtonElement;
    expect(discard.disabled).toBe(true);
    // A peer change is refused while locked.
    expect((screen.getByTestId('mapping-approve-peer-choice-id') as HTMLInputElement).disabled).toBe(true);
    state.answers.push([200, { approval: approval(A3, 'caption', 'active'), replayed: true }]);
    await fireEvent.click(screen.getByTestId('mapping-approve-retry'));
    await waitFor(() => expect(screen.getByTestId('mapping-approve-result').dataset.replayed).toBe('true'));
    expect(state.posts).toHaveLength(2);
    expect(state.posts[1].body).toBe(state.posts[0].body);
  });

  it('offers no approval for an item that was not adopted', async () => {
    state.receipts.set(RECEIPT, receipt('kept_local'));
    chain([]);
    render(FieldMappingApprove, { receiptId: RECEIPT, code: 'caption', source: source(), initialPeer: PEER });
    await waitFor(() => expect(screen.getByTestId('mapping-approve-not-adopted')).toBeTruthy());
    expect(screen.queryByTestId('mapping-approve-submit')).toBeNull();
  });

  it('from the history, takes the definition of the code from the supplied document', async () => {
    chain([]);
    render(FieldMappingApprove, { receiptId: RECEIPT, code: 'caption', initialPeer: PEER });
    await waitFor(() => expect(screen.getByTestId('mapping-approve-document')).toBeTruthy());
    const doc = screen.getByTestId('mapping-approve-document') as HTMLTextAreaElement;
    await fireEvent.input(doc, { target: { value: '{"format":"aa-field-schema/1","fields":[]}' } });
    await fireEvent.click(screen.getByTestId('mapping-approve-use-document'));
    expect(screen.getByTestId('mapping-approve-document-problem').textContent).toContain('caption');
    const other = { ...source(), code: 'other' };
    await fireEvent.input(doc, { target: { value: JSON.stringify({ format: 'aa-field-schema/1', fields: [other, source()] }) } });
    await fireEvent.click(screen.getByTestId('mapping-approve-use-document'));
    await waitFor(() => expect(screen.getByTestId('mapping-approve-definition')).toBeTruthy());
    await fireEvent.click(screen.getByTestId('mapping-approve-confirm'));
    state.answers.push([422, { error: 'mismatch', reason: 'digest_mismatch', problems: [], classification: null }]);
    await fireEvent.click(screen.getByTestId('mapping-approve-submit'));
    await waitFor(() => expect(screen.getByTestId('mapping-approve-refusal').dataset.reason).toBe('digest_mismatch'));
    expect(JSON.parse(state.posts[0].body).source).toEqual(source());
  });

  it('a system administrator picks the peer from the stored peers', async () => {
    auth.caps = ['system.admin'];
    state.peers = [{ id: PEER, instance_url: 'https://studio-a.example', display_name: 'Studio <A>', status: 'connected', enabled: true }];
    chain([]);
    render(FieldMappingApprove, { receiptId: RECEIPT, code: 'caption', source: source() });
    await waitFor(() => expect(screen.getByTestId('mapping-approve-peer-choice')).toBeTruthy());
    const select = screen.getByTestId('mapping-approve-peer-choice') as HTMLSelectElement;
    expect(select.textContent).toContain('Studio <A>');
    await fireEvent.change(select, { target: { value: PEER } });
    await waitFor(() => expect(screen.getByTestId('mapping-approve-expected').dataset.state).toBe('none'));
    expect(screen.getByTestId('mapping-approve-confirm-text').textContent).toContain(`Studio <A> (${PEER})`);
  });

  it('a change of operator clears the panel', async () => {
    chain([approval(A2, 'caption', 'active')]);
    await ready();
    await fireEvent.click(screen.getByTestId('mapping-approve-confirm'));
    auth.user = { ref: 8, username: 'other' } as AuthUser;
    await waitFor(() => expect(screen.queryByTestId('mapping-approve-expected')).toBeNull());
    expect(state.posts).toEqual([]);
  });
});
