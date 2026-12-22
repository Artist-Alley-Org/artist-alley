// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// #73 FederationReportDialog: RENDERED-DOM assertions against a mocked API.
// The server decides who may report what (moderationreports' package tests
// and the two-instance gate); what only the component can break is checked
// here: Report opens a dialog whose Send waits for a category; it sends ONE
// POST to the record's own route (post or asset) by its local id, with the
// category and the trimmed note (none when blank); the confirmation says the
// report went to this instance's administrators and not to the sharing
// studio; a note over 1000 characters once trimmed cannot be sent; a 404
// stays in the dialog as "no longer available"; Cancel sends nothing; and a
// late answer for the previous record (deferred, released after the same
// dialog was given another record) changes nothing shown.

import { fireEvent, render, screen, waitFor } from '@testing-library/svelte';
import { beforeEach, describe, expect, it, vi } from 'vitest';

type Post = { path: string; id: string; body: Record<string, unknown> };

const state = vi.hoisted(() => ({
  posts: [] as Post[],
  answer: undefined as undefined | (() => Promise<{ data?: unknown; error?: unknown; response?: { status: number } }>),
}));

vi.mock('$api/client', () => ({
  api: {
    POST: async (path: string, opts: { params: { path: { id: string } }; body: Record<string, unknown> }) => {
      state.posts.push({ path, id: opts.params.path.id, body: JSON.parse(JSON.stringify(opts.body)) });
      if (state.answer) return state.answer();
      return { data: { id: 'r-1', state: 'open' }, response: { status: 200 } };
    },
  },
}));

import FederationReportDialog from './FederationReportDialog.svelte';

beforeEach(() => {
  state.posts = [];
  state.answer = undefined;
});

async function openDialog(kind: 'post' | 'asset' = 'post', id = 'rec-1'): Promise<void> {
  render(FederationReportDialog, { props: { kind, id } });
  await fireEvent.click(screen.getByTestId('federation-report-open'));
  await screen.findByTestId('federation-report-dialog');
}

const send = () => screen.getByTestId('federation-report-send') as HTMLButtonElement;

describe('FederationReportDialog (rendered)', () => {
  it('sends one POST with the category and the trimmed note, and confirms it stayed on this instance', async () => {
    await openDialog('post', 'rec-1');
    expect(screen.getByTestId('federation-report-dialog').textContent).toContain(
      "Your report goes to this instance's administrators only",
    );
    expect(send().disabled).toBe(true);
    await fireEvent.change(screen.getByTestId('federation-report-category-spam'));
    expect(send().disabled).toBe(false);
    await fireEvent.input(screen.getByTestId('federation-report-note'), { target: { value: '  links to a scam  ' } });
    await fireEvent.click(send());
    const sent = await screen.findByTestId('federation-report-sent');
    expect(sent.textContent).toContain("Report sent to this instance's administrators");
    expect(sent.textContent).toContain('It was not sent to the studio that shared this item');
    expect(state.posts).toEqual([
      { path: '/federation/received-posts/{id}/report', id: 'rec-1', body: { category: 'spam', note: 'links to a scam' } },
    ]);
    expect(screen.queryByTestId('federation-report-open')).toBeNull();
  });

  it('reports an asset on its own route, with no note when it is blank', async () => {
    await openDialog('asset', 'rec-9');
    await fireEvent.change(screen.getByTestId('federation-report-category-rights_violation'));
    await fireEvent.input(screen.getByTestId('federation-report-note'), { target: { value: '   ' } });
    await fireEvent.click(send());
    await screen.findByTestId('federation-report-sent');
    expect(state.posts).toEqual([
      { path: '/federation/received-assets/{id}/report', id: 'rec-9', body: { category: 'rights_violation' } },
    ]);
  });

  it('cannot send a note over 1000 characters once trimmed', async () => {
    await openDialog();
    await fireEvent.change(screen.getByTestId('federation-report-category-other'));
    await fireEvent.input(screen.getByTestId('federation-report-note'), { target: { value: 'x'.repeat(1001) } });
    expect(send().disabled).toBe(true);
    expect(screen.getByTestId('federation-report-count').textContent).toContain('1001 of 1000');
    await fireEvent.input(screen.getByTestId('federation-report-note'), { target: { value: `  ${'x'.repeat(1000)}  ` } });
    expect(send().disabled).toBe(false);
  });

  it('a 404 stays in the dialog as no longer available', async () => {
    state.answer = async () => ({ error: { error: 'received post not found' }, response: { status: 404 } });
    await openDialog();
    await fireEvent.change(screen.getByTestId('federation-report-category-harassment'));
    await fireEvent.click(send());
    const error = await screen.findByTestId('federation-report-error');
    expect(error.getAttribute('role')).toBe('alert');
    expect(error.textContent).toContain('no longer available to you');
    expect(screen.queryByTestId('federation-report-sent')).toBeNull();
  });

  it('Cancel sends nothing', async () => {
    await openDialog();
    await fireEvent.change(screen.getByTestId('federation-report-category-spam'));
    await fireEvent.click(screen.getByText('Cancel'));
    await waitFor(() => expect(screen.queryByTestId('federation-report-dialog')).toBeNull());
    expect(state.posts).toEqual([]);
  });

  it('a late answer for the previous record changes nothing shown for the new one', async () => {
    let release!: (a: { data?: unknown; error?: unknown; response?: { status: number } }) => void;
    state.answer = () => new Promise((r) => (release = r));
    const { rerender } = render(FederationReportDialog, { props: { kind: 'post', id: 'rec-1' } });
    await fireEvent.click(screen.getByTestId('federation-report-open'));
    await fireEvent.change(await screen.findByTestId('federation-report-category-spam'));
    await fireEvent.click(send());
    await waitFor(() => expect(state.posts).toHaveLength(1));
    await rerender({ kind: 'post', id: 'rec-2' });
    release({ data: { id: 'r-1', state: 'open' }, response: { status: 200 } });
    await new Promise((r) => setTimeout(r, 20));
    expect(screen.queryByTestId('federation-report-sent')).toBeNull();
    expect(screen.getByTestId('federation-report-open')).toBeTruthy();
    // and a late failure says nothing either
    state.answer = () => new Promise((r) => (release = r));
    await fireEvent.click(screen.getByTestId('federation-report-open'));
    await fireEvent.change(await screen.findByTestId('federation-report-category-other'));
    await fireEvent.click(send());
    await waitFor(() => expect(state.posts).toHaveLength(2));
    await rerender({ kind: 'asset', id: 'rec-3' });
    release({ error: { error: 'received post not found' }, response: { status: 404 } });
    await new Promise((r) => setTimeout(r, 20));
    expect(screen.queryByTestId('federation-report-error')).toBeNull();
    expect(state.posts.map((p) => p.id)).toEqual(['rec-1', 'rec-2']);
  });
});
