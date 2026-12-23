// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// #73 /admin/moderation/reports: RENDERED-DOM assertions against a mocked
// API. The server side (system.admin only, one decision wins, the audit) is
// covered by moderationreports' package tests and the two-instance gate;
// what only the page can break is checked here: it reads only the report
// list (never the received content), shows each report's category, target
// kind and local id, peer, reporter and note; Resolve sends ONE decision
// and takes the report off the open view; a 409 says another administrator
// decided it and reloads; the processed view asks for processed reports;
// a 403 shows that only administrators can see reports. With answers held
// and released out of order (deferred promises), a view switch clears the
// old rows at once, a late answer for the other view or a stale next page
// never replaces the chosen view, and a refusal clears the rows and the
// next-page control. A decision refused 401 or 403 does the same, and a
// list answer still held from before cannot bring the rows back; a
// conflict or failure of a decision made in a view since left shows
// nothing in the view now chosen and refreshes nothing.

import { fireEvent, render, screen, waitFor, within } from '@testing-library/svelte';
import { beforeEach, describe, expect, it, vi } from 'vitest';

type Get = { path: string; query: Record<string, unknown> };
type Decision = { id: string; body: Record<string, unknown> };

const report = (id: string, state = 'open') => ({
  id,
  target_kind: 'received_post',
  target_id: `target-${id}`,
  peer_id: 'peer-1',
  peer_display_name: 'Harbour studio',
  category: 'spam',
  note: `note of ${id}`,
  state,
  created_at: '2026-12-20T10:00:00Z',
  reporter_username: 'alice',
});

const state = vi.hoisted(() => ({
  gets: [] as Get[],
  decisions: [] as Decision[],
  list: undefined as undefined | (() => { data?: unknown; error?: unknown; response?: { status: number } }),
  decide: undefined as undefined | (() => { data?: unknown; error?: unknown; response?: { status: number } }),
}));

vi.mock('$api/client', () => ({
  api: {
    GET: async (path: string, opts: { params: { query: Record<string, unknown> } }) => {
      state.gets.push({ path, query: { ...opts.params.query } });
      if (state.list) return state.list();
      const s = opts.params.query.state;
      return {
        data: { items: s === 'processed' ? [report('r-9', 'dismissed')] : [report('r-1'), report('r-2')] },
        response: { status: 200 },
      };
    },
    POST: async (_path: string, opts: { params: { path: { id: string } }; body: Record<string, unknown> }) => {
      state.decisions.push({ id: opts.params.path.id, body: { ...opts.body } });
      if (state.decide) return state.decide();
      return { data: { ...report(opts.params.path.id), state: opts.body.decision }, response: { status: 200 } };
    },
  },
}));

import Page from './+page.svelte';

beforeEach(() => {
  state.gets = [];
  state.decisions = [];
  state.list = undefined;
  state.decide = undefined;
});

function row(id: string): HTMLElement {
  return screen.getAllByTestId('report-row').find((r) => r.dataset.report === id) as HTMLElement;
}

describe('/admin/moderation/reports (rendered)', () => {
  it('lists open reports from the report list only, with their local ids and note', async () => {
    render(Page);
    await waitFor(() => expect(screen.getAllByTestId('report-row')).toHaveLength(2));
    const r1 = within(row('r-1'));
    expect(r1.getByTestId('report-category').textContent?.trim()).toBe('Spam');
    expect(r1.getByTestId('report-target').textContent).toContain('Received post');
    expect(r1.getByTestId('report-target').textContent).toContain('target-r-1');
    expect(r1.getByTestId('report-peer').textContent).toBe('Harbour studio');
    expect(r1.getByTestId('report-reporter').textContent).toBe('alice');
    expect(r1.getByTestId('report-note').textContent).toBe('note of r-1');
    expect(screen.getByTestId('reports-privacy').textContent).toContain('Reports stay on this instance');
    expect(state.gets).toEqual([{ path: '/admin/federation/reports', query: { state: 'open', limit: 50 } }]);
  });

  it('resolves one report with one decision and takes it off the open view', async () => {
    render(Page);
    await waitFor(() => expect(screen.getAllByTestId('report-row')).toHaveLength(2));
    await fireEvent.click(within(row('r-1')).getByTestId('report-resolve'));
    await waitFor(() => expect(screen.getAllByTestId('report-row')).toHaveLength(1));
    expect(state.decisions).toEqual([{ id: 'r-1', body: { decision: 'resolved' } }]);
    expect(screen.getByTestId('reports-notice').textContent).toBe('Report resolved.');
  });

  it('a 409 says another administrator decided it and reloads the list', async () => {
    state.decide = () => ({ error: { error: 'report already has the other decision' }, response: { status: 409 } });
    render(Page);
    await waitFor(() => expect(screen.getAllByTestId('report-row')).toHaveLength(2));
    await fireEvent.click(within(row('r-2')).getByTestId('report-dismiss'));
    await waitFor(() => expect(screen.getByTestId('reports-notice').textContent).toContain('Another administrator already decided'));
    expect(state.decisions).toEqual([{ id: 'r-2', body: { decision: 'dismissed' } }]);
    expect(state.gets).toHaveLength(2);
  });

  it('the processed view asks for processed reports and offers no decision', async () => {
    render(Page);
    await waitFor(() => expect(screen.getAllByTestId('report-row')).toHaveLength(2));
    await fireEvent.click(screen.getByTestId('reports-view-processed'));
    await waitFor(() => expect(screen.getAllByTestId('report-row')).toHaveLength(1));
    expect(state.gets[1]).toEqual({ path: '/admin/federation/reports', query: { state: 'processed', limit: 50 } });
    expect(within(row('r-9')).getByTestId('report-state').textContent?.trim()).toBe('dismissed');
    expect(within(row('r-9')).queryByTestId('report-resolve')).toBeNull();
  });

  it('a 403 shows that only administrators can see reports', async () => {
    state.list = () => ({ error: { error: 'system.admin capability required' }, response: { status: 403 } });
    render(Page);
    expect((await screen.findByTestId('reports-forbidden')).textContent).toBe('Only administrators can see reports.');
    expect(screen.queryByTestId('report-row')).toBeNull();
  });

  it('a late answer for the view left behind never replaces the chosen view', async () => {
    const held: Array<(a: unknown) => void> = [];
    state.list = () => new Promise((resolve) => held.push(resolve)) as never;
    render(Page);
    await waitFor(() => expect(held).toHaveLength(1)); // open, held
    await fireEvent.click(screen.getByTestId('reports-view-processed'));
    await waitFor(() => expect(held).toHaveLength(2)); // processed, held
    expect(screen.queryAllByTestId('report-row')).toHaveLength(0);
    held[1]({ data: { items: [report('r-9', 'dismissed')] }, response: { status: 200 } });
    await waitFor(() => expect(screen.getAllByTestId('report-row')).toHaveLength(1));
    held[0]({ data: { items: [report('r-1'), report('r-2')], next_cursor: 'c-open' }, response: { status: 200 } });
    await new Promise((r) => setTimeout(r, 20));
    expect(screen.getAllByTestId('report-row').map((r) => r.dataset.report)).toEqual(['r-9']);
    expect(screen.queryByTestId('reports-more')).toBeNull();
    expect(screen.getByTestId('reports-view-processed').getAttribute('aria-pressed')).toBe('true');
  });

  it('a next page held across a view switch is never appended to the other view', async () => {
    const held: Array<(a: unknown) => void> = [];
    let calls = 0;
    state.list = () => {
      calls++;
      if (calls === 1) return { data: { items: [report('r-1')], next_cursor: 'c-open' }, response: { status: 200 } };
      return new Promise((resolve) => held.push(resolve)) as never;
    };
    render(Page);
    await waitFor(() => expect(screen.getByTestId('reports-more')).toBeTruthy());
    await fireEvent.click(screen.getByTestId('reports-more'));
    await waitFor(() => expect(held).toHaveLength(1));
    expect(state.gets[1].query).toEqual({ state: 'open', limit: 50, cursor: 'c-open' });
    await fireEvent.click(screen.getByTestId('reports-view-processed'));
    await waitFor(() => expect(held).toHaveLength(2));
    held[1]({ data: { items: [report('r-9', 'resolved')] }, response: { status: 200 } });
    await waitFor(() => expect(screen.getAllByTestId('report-row')).toHaveLength(1));
    held[0]({ data: { items: [report('r-2')] }, response: { status: 200 } });
    await new Promise((r) => setTimeout(r, 20));
    expect(screen.getAllByTestId('report-row').map((r) => r.dataset.report)).toEqual(['r-9']);
  });

  it('a refusal after rows were shown clears them and the next-page control', async () => {
    let calls = 0;
    state.list = () => {
      calls++;
      if (calls === 1) return { data: { items: [report('r-1')], next_cursor: 'c-open' }, response: { status: 200 } };
      return { error: { error: 'system.admin capability required' }, response: { status: 403 } };
    };
    render(Page);
    await waitFor(() => expect(screen.getByTestId('reports-more')).toBeTruthy());
    await fireEvent.click(screen.getByTestId('reports-view-processed'));
    await waitFor(() => expect(screen.getByTestId('reports-forbidden')).toBeTruthy());
    expect(screen.queryAllByTestId('report-row')).toHaveLength(0);
    expect(screen.queryByTestId('reports-more')).toBeNull();
    expect(document.body.textContent).not.toContain('note of r-1');
  });

  it('a decision refused 403 clears the rows and a held list answer cannot restore them', async () => {
    const held: Array<(a: unknown) => void> = [];
    let calls = 0;
    state.list = () => {
      calls++;
      if (calls === 1) return { data: { items: [report('r-1'), report('r-2')], next_cursor: 'c-open' }, response: { status: 200 } };
      return new Promise((resolve) => held.push(resolve)) as never;
    };
    state.decide = () => ({ error: { error: 'system.admin capability required' }, response: { status: 403 } });
    render(Page);
    await waitFor(() => expect(screen.getAllByTestId('report-row')).toHaveLength(2));
    await fireEvent.click(screen.getByTestId('reports-more'));
    await waitFor(() => expect(held).toHaveLength(1)); // a next page, held
    await fireEvent.click(within(row('r-1')).getByTestId('report-resolve'));
    await waitFor(() => expect(screen.getByTestId('reports-forbidden')).toBeTruthy());
    expect(screen.queryAllByTestId('report-row')).toHaveLength(0);
    expect(screen.queryByTestId('reports-more')).toBeNull();
    held[0]({ data: { items: [report('r-3')], next_cursor: 'c-2' }, response: { status: 200 } });
    await new Promise((r) => setTimeout(r, 20));
    expect(screen.queryAllByTestId('report-row')).toHaveLength(0);
    expect(screen.getByTestId('reports-forbidden')).toBeTruthy();
    expect(document.body.textContent).not.toContain('note of r-');
    expect(state.decisions).toEqual([{ id: 'r-1', body: { decision: 'resolved' } }]);
  });

  it('a conflict or failure of a decision made in a view since left shows nothing in the chosen view', async () => {
    const pending: Array<{ resolve: (a: unknown) => void; reject: (e: unknown) => void }> = [];
    state.decide = () => new Promise((resolve, reject) => pending.push({ resolve, reject })) as never;
    render(Page);
    await waitFor(() => expect(screen.getAllByTestId('report-row')).toHaveLength(2));
    await fireEvent.click(within(row('r-1')).getByTestId('report-dismiss'));
    await waitFor(() => expect(pending).toHaveLength(1));
    await fireEvent.click(screen.getByTestId('reports-view-processed'));
    await waitFor(() => expect(screen.getAllByTestId('report-row')).toHaveLength(1));
    const listed = state.gets.length;
    pending[0].resolve({ error: { error: 'report already has the other decision' }, response: { status: 409 } });
    await new Promise((r) => setTimeout(r, 20));
    expect(screen.queryByTestId('reports-notice')).toBeNull();
    expect(state.gets).toHaveLength(listed); // no refresh for the view left behind
    // Back to open: a decision made there, then a switch, then a failure.
    await fireEvent.click(screen.getByTestId('reports-view-open'));
    await waitFor(() => expect(screen.getAllByTestId('report-row')).toHaveLength(2));
    await fireEvent.click(within(row('r-2')).getByTestId('report-resolve'));
    await waitFor(() => expect(pending).toHaveLength(2));
    await fireEvent.click(screen.getByTestId('reports-view-processed'));
    await waitFor(() => expect(screen.getAllByTestId('report-row')).toHaveLength(1));
    pending[1].reject(new Error('network down'));
    await new Promise((r) => setTimeout(r, 20));
    expect(screen.queryByTestId('reports-error')).toBeNull();
    expect(screen.getAllByTestId('report-row').map((r) => r.dataset.report)).toEqual(['r-9']);
  });

  it('a decision that succeeds while a next page loads removes its row and confirms, and the page is appended', async () => {
    const held: Array<(a: unknown) => void> = [];
    let calls = 0;
    state.list = () => {
      calls++;
      if (calls === 1) return { data: { items: [report('r-1'), report('r-2')], next_cursor: 'c-open' }, response: { status: 200 } };
      return new Promise((resolve) => held.push(resolve)) as never;
    };
    render(Page);
    await waitFor(() => expect(screen.getAllByTestId('report-row')).toHaveLength(2));
    await fireEvent.click(screen.getByTestId('reports-more'));
    await waitFor(() => expect(held).toHaveLength(1)); // the next page, held
    await fireEvent.click(within(row('r-1')).getByTestId('report-resolve'));
    await waitFor(() => expect(screen.getByTestId('reports-notice').textContent).toBe('Report resolved.'));
    expect(screen.getAllByTestId('report-row').map((r) => r.dataset.report)).toEqual(['r-2']);
    held[0]({ data: { items: [report('r-3')] }, response: { status: 200 } });
    await waitFor(() => expect(screen.getAllByTestId('report-row').map((r) => r.dataset.report)).toEqual(['r-2', 'r-3']));
    expect(screen.getByTestId('reports-notice').textContent).toBe('Report resolved.');
    expect(state.decisions).toEqual([{ id: 'r-1', body: { decision: 'resolved' } }]);
    expect(state.gets[1].query).toEqual({ state: 'open', limit: 50, cursor: 'c-open' });
  });
});
