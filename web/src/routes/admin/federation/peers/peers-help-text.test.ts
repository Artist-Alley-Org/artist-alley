// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// #1796 /admin/federation/peers: the help and empty-state text follows
// the viewer's capabilities, RENDERED against a mocked API with the
// capability set put through the real auth store. #1788 took the write
// controls away from a viewer without system.admin (ADR 0061); text that
// tells that viewer to use one of them is the same bug in words. What
// must hold, on a page with no paired peer, one pending request and no
// suggestion:
//   - with federation.read only, each of those three texts is the
//     reader wording, and none of it names a control the page does not
//     offer (Pair by URL, Manual entry, Accept, Refresh suggestions) or
//     points the viewer at something to click;
//   - with system.admin, each is the admin wording, which still names
//     the control to use, and that control is on the page.

import { render, screen, waitFor } from '@testing-library/svelte';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { auth } from '$stores/auth.svelte';
import en from '$lib/i18n/en.json';

const fed = en.admin.federation;

vi.mock('$api/client', () => ({
  api: {
    GET: async (path: string) => {
      if (path === '/admin/federation/peers') return { data: { items: [] } };
      if (path === '/admin/federation/peers/pending-inbound') {
        return {
          data: {
            items: [
              {
                id: 'incoming',
                instance_url: 'https://incoming.example',
                display_name: 'Peer incoming',
                instance_public_key: '',
                status: 'pending_inbound',
                trust_tier: 'connected',
                encryption_policy: 'plaintext',
                enabled: true,
                blocked: false,
                handshake_at: '2026-11-20T10:00:00Z',
                handshake_by_user_ref: 1,
                notes: '',
                created_at: '2026-11-20T10:00:00Z',
                updated_at: '2026-11-20T10:00:00Z',
              },
            ],
          },
        };
      }
      if (path === '/admin/federation/suggestions') return { data: { items: [] } };
      if (path === '/federation/instance') return { data: undefined };
      return { error: { error: 'unexpected ' + path } };
    },
    POST: async () => ({ error: { error: 'unexpected' } }),
    PATCH: async () => ({ error: { error: 'unexpected' } }),
    DELETE: async () => ({ error: { error: 'unexpected' } }),
  },
}));

import Page from './+page.svelte';

beforeEach(() => {
  auth.capsStatus = 'resolved';
});

afterEach(() => {
  auth.caps = [];
});

const fill = (s: string, vars: Record<string, string>) => s.replace(/\{(\w+)\}/g, (_m, k: string) => vars[k]);

const ADMIN_TEXT = {
  empty: fill(fed.empty, { pair: fed.pair_peer, manual: fed.manual_entry }),
  pending: fed.pending_inbound_help,
  suggestions: fill(fed.suggestions_empty, { button: fed.suggestions_refresh }),
};
const READER_TEXT = {
  empty: fed.empty_reader,
  pending: fed.pending_inbound_help_reader,
  suggestions: fed.suggestions_empty_reader,
};

// The labels of every control #1788 hides from a federation.read viewer
// that one of these texts could name.
const HIDDEN = [fed.pair_peer, fed.manual_entry, fed.accept, fed.reject, fed.suggestions_refresh];

function namesHiddenControl(text: string): string[] {
  const hits = HIDDEN.filter((label) => new RegExp(`\\b${label}\\b`).test(text));
  if (/\bclick\b|\babove\b|\btry\b/i.test(text)) hits.push('an instruction to act');
  return hits;
}

async function loaded(): Promise<void> {
  render(Page);
  await waitFor(() => expect(screen.getByText('Peer incoming')).toBeTruthy());
}

describe('/admin/federation/peers help text follows the viewer capabilities (#1796)', () => {
  it('gives a federation.read viewer text that names no control it is not offered', async () => {
    auth.caps = ['federation.read'];
    await loaded();

    for (const [where, text] of Object.entries(READER_TEXT)) {
      expect(screen.getByText(text), where).toBeTruthy();
      expect(namesHiddenControl(text), where).toEqual([]);
    }
    for (const text of Object.values(ADMIN_TEXT)) expect(screen.queryByText(text)).toBeNull();
    // The controls really are absent, which is what makes the wording matter.
    expect(screen.queryAllByRole('button')).toEqual([]);
    // Nothing else on the page tells the reader to click anything.
    expect(namesHiddenControl(document.body.textContent ?? '')).toEqual([]);
  });

  it('still tells system.admin which control to use, and offers it', async () => {
    auth.caps = ['system.admin'];
    await loaded();

    for (const [where, text] of Object.entries(ADMIN_TEXT)) {
      expect(screen.getByText(text), where).toBeTruthy();
    }
    for (const text of Object.values(READER_TEXT)) expect(screen.queryByText(text)).toBeNull();
    // The admin wording names the real controls, by their rendered labels.
    expect(ADMIN_TEXT.empty).toContain(fed.pair_peer);
    expect(ADMIN_TEXT.empty).toContain(fed.manual_entry);
    expect(ADMIN_TEXT.suggestions).toContain(fed.suggestions_refresh);
    expect(screen.getByRole('button', { name: fed.pair_peer })).toBeTruthy();
    expect(screen.getByRole('button', { name: fed.manual_entry })).toBeTruthy();
    expect(screen.getByRole('button', { name: fed.accept })).toBeTruthy();
    expect(screen.getByRole('button', { name: fed.suggestions_refresh })).toBeTruthy();
  });
});
