// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// #1788 /admin/federation/outbox: the page follows the viewer's
// capabilities (ADR 0061), RENDERED against a mocked API, with the
// capability set put through the real auth store. Re-queue is system.admin
// on the server (RequeueFederationOutbox, internal/http/api.go); the list
// is a federation.read read. What must hold:
//   - with federation.read only, the failed rows are listed and neither a
//     Re-queue button (live or disabled) nor the Actions column is shown;
//   - with system.admin, each failed row has its Re-queue under Actions.

import { render, screen, waitFor, within } from '@testing-library/svelte';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { auth } from '$stores/auth.svelte';

const row = (id: string, peerID: string) => ({
  id,
  activity_id: `${id}-activity-0000`,
  peer_id: peerID,
  status: 'failed',
  attempts: 1,
  next_attempt_at: '2026-12-21T10:00:00Z',
  last_error: 'connection refused',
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
    POST: async () => ({ error: { error: 'unexpected' } }),
  },
}));

import Page from './+page.svelte';

beforeEach(() => {
  auth.capsStatus = 'resolved';
});

afterEach(() => {
  auth.caps = [];
});

const rowOf = (peerName: string) =>
  screen.getAllByText(peerName).find((el) => el.tagName === 'CODE')?.closest('tr') as HTMLElement;

async function loaded(): Promise<void> {
  render(Page);
  await waitFor(() => expect(screen.getAllByText('connection refused')).toHaveLength(2));
}

describe('/admin/federation/outbox follows the viewer capabilities (#1788)', () => {
  it('lists failed rows for federation.read with no Re-queue and no Actions column', async () => {
    auth.caps = ['federation.read'];
    await loaded();
    expect(within(rowOf('Open peer')).getByText('failed')).toBeTruthy();
    expect(within(rowOf('Blocked peer')).getByText('failed')).toBeTruthy();
    expect(screen.queryAllByTestId('outbox-requeue')).toEqual([]);
    expect(screen.queryAllByTestId('outbox-requeue-blocked')).toEqual([]);
    expect(screen.queryByText('Re-queue')).toBeNull();
    expect(screen.queryByRole('columnheader', { name: 'Actions' })).toBeNull();
  });

  it('offers system.admin Re-queue on each failed row', async () => {
    auth.caps = ['system.admin'];
    await loaded();
    expect(screen.getByRole('columnheader', { name: 'Actions' })).toBeTruthy();
    expect(within(rowOf('Open peer')).getByTestId('outbox-requeue')).toBeTruthy();
    expect(within(rowOf('Blocked peer')).getByTestId('outbox-requeue')).toBeTruthy();
  });
});
