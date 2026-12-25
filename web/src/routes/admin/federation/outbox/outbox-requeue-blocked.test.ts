// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// #73 /admin/federation/outbox: RENDERED-DOM assertions, against a mocked
// API, for re-queueing a failed row whose peer is blocked. The server
// refuses that re-queue against the peer's current state (the API and
// paired gates cover it); the page must not offer it: the row's Re-queue
// button is disabled and described by the reason, and nothing is sent. A
// failed row of an unblocked peer is re-queued as before, and a refusal
// from the server is shown to the operator.

import { fireEvent, render, screen, waitFor, within } from '@testing-library/svelte';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { auth } from '$stores/auth.svelte';

const state = vi.hoisted(() => ({
  posts: [] as string[],
  answer: undefined as undefined | (() => Promise<{ data?: unknown; error?: unknown }>),
}));

const row = (id: string, peerID: string) => ({
  id,
  activity_id: `${id}-activity-0000`,
  peer_id: peerID,
  status: 'failed',
  attempts: 1,
  next_attempt_at: '2026-12-21T10:00:00Z',
  last_error: 'peer blocked by an administrator',
  created_at: '2026-12-21T10:00:00Z',
  updated_at: '2026-12-21T10:00:00Z',
});

vi.mock('$api/client', () => ({
  api: {
    GET: async (path: string) => {
      if (path === '/admin/federation/peers') {
        return {
          data: {
            items: [
              { id: 'p-blocked', instance_url: 'https://blocked.example', display_name: 'Blocked peer', blocked: true, enabled: false },
              { id: 'p-open', instance_url: 'https://open.example', display_name: 'Open peer', blocked: false, enabled: true },
            ],
          },
        };
      }
      if (path === '/admin/federation/outbox') return { data: { items: [row('r-blocked', 'p-blocked'), row('r-open', 'p-open')] } };
      return { error: { error: 'unexpected ' + path } };
    },
    POST: async (_path: string, opts: { params: { path: { id: string } } }) => {
      state.posts.push(opts.params.path.id);
      if (state.answer) return state.answer();
      return { data: { ...row(opts.params.path.id, 'p-open'), status: 'queued', attempts: 0 } };
    },
  },
}));

import Page from './+page.svelte';

beforeEach(() => {
  // #1788: these cases drive write controls, which the page offers only
  // to a viewer holding system.admin.
  auth.capsStatus = 'resolved';
  auth.caps = ['system.admin'];
  state.posts = [];
  state.answer = undefined;
  vi.stubGlobal('confirm', () => true);
});

afterEach(() => vi.unstubAllGlobals());

// The row's peer cell (the filter's option has the same text).
function rowOf(peerName: string): HTMLElement {
  const cell = screen.getAllByText(peerName).find((el) => el.tagName === 'CODE');
  return cell?.closest('tr') as HTMLElement;
}

describe('/admin/federation/outbox re-queue of a blocked peer (rendered)', () => {
  it("disables the blocked peer's Re-queue with the reason, and sends nothing", async () => {
    render(Page);
    await waitFor(() => expect(screen.getAllByTestId('outbox-requeue')).toHaveLength(2));
    const blocked = within(rowOf('Blocked peer'));
    const button = blocked.getByTestId('outbox-requeue') as HTMLButtonElement;
    expect(button.disabled).toBe(true);
    const reason = blocked.getByTestId('outbox-requeue-blocked');
    expect(button.getAttribute('aria-describedby')).toBe(reason.id);
    expect(reason.textContent?.trim()).toBe("This row's peer is blocked: unblock and resume it, then re-queue.");
    await fireEvent.click(button);
    expect(state.posts).toEqual([]);
  });

  it("re-queues an unblocked peer's failed row as before", async () => {
    render(Page);
    await waitFor(() => expect(screen.getAllByTestId('outbox-requeue')).toHaveLength(2));
    const open = within(rowOf('Open peer'));
    expect(open.queryByTestId('outbox-requeue-blocked')).toBeNull();
    await fireEvent.click(open.getByTestId('outbox-requeue'));
    await waitFor(() => expect(state.posts).toEqual(['r-open']));
    await waitFor(() => expect(within(rowOf('Open peer')).getByText('queued')).toBeTruthy());
  });

  it("shows the server's refusal when a peer was blocked after the page loaded", async () => {
    const alerts: string[] = [];
    vi.stubGlobal('alert', (m: string) => alerts.push(m));
    state.answer = async () => ({ error: { error: "the row's peer is blocked; unblock and resume it, then re-queue" } });
    render(Page);
    await waitFor(() => expect(screen.getAllByTestId('outbox-requeue')).toHaveLength(2));
    await fireEvent.click(within(rowOf('Open peer')).getByTestId('outbox-requeue'));
    await waitFor(() => expect(alerts).toEqual(["the row's peer is blocked; unblock and resume it, then re-queue"]));
    expect(within(rowOf('Open peer')).getByText('failed')).toBeTruthy();
  });
});
