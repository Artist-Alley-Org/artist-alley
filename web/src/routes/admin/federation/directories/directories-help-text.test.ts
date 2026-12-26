// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// #1796 /admin/federation/directories: the intro, banner, empty states
// and entries help follow the viewer's capabilities, RENDERED against a
// mocked API with the capability set put through the real auth store.
// #1788 took Subscribe, Poll now and Pair away from a viewer without
// system.admin (ADR 0061); text that tells that viewer to use them is
// the same bug in words. What must hold, for each text:
//   - with federation.read only, it is the reader wording, and it names
//     no control the page does not offer (Subscribe to directory,
//     Subscribe, Poll now, Pair) and points at nothing to click;
//   - with system.admin, it is the admin wording, which still names the
//     control to use, and that control is on the page.
// Three page states are needed to show all five texts: no directory
// (intro, banner, empty list), a directory with entries (entries help)
// and a directory with none (entries empty).

import { fireEvent, render, screen, within } from '@testing-library/svelte';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { auth } from '$stores/auth.svelte';
import en from '$lib/i18n/en.json';

const fed = en.admin.federation;
const DIR = '11111111-2222-4333-8444-555555555555';

const state = vi.hoisted(() => ({ directories: [] as unknown[], entries: [] as unknown[] }));

const directory = {
  id: DIR,
  directory_url: 'https://alpha.example',
  operator_name: 'Alpha',
  operator_public_key: 'pem',
  operator_fingerprint: 'fp-alpha',
  enabled: true,
  last_polled_at: null,
  last_poll_status: 'never_polled',
  last_poll_error: '',
  poll_interval_seconds: 300,
  notes: '',
  subscribed_at: '2026-12-09T10:00:00Z',
  subscribed_by_user_ref: 1,
  publish_status: 'not_published',
};

const entry = {
  id: 'e1',
  directory_id: DIR,
  instance_url: 'https://listed-peer.example',
  display_name: 'Listed peer',
  instance_public_key: 'k',
  fingerprint: 'fp-entry',
  verified_at: '2026-12-09T10:00:00Z',
  verified_via: 'dns',
  cached_at: '2026-12-09T10:00:00Z',
};

vi.mock('$stores/site.svelte', () => ({ site: { name: 'Test' } }));

vi.mock('$api/client', () => ({
  api: {
    GET: vi.fn(async (path: string) => {
      if (path === '/admin/federation/directories') {
        return { data: { items: state.directories }, error: undefined, response: { status: 200 } };
      }
      if (path === '/admin/federation/directories/{id}/entries') {
        return { data: { items: state.entries }, error: undefined, response: { status: 200 } };
      }
      return { data: undefined, error: { error: 'unexpected' }, response: { status: 500 } };
    }),
    POST: vi.fn(async () => ({ data: undefined, error: { error: 'unexpected' }, response: { status: 500 } })),
    DELETE: vi.fn(async () => ({ data: undefined, error: { error: 'unexpected' }, response: { status: 500 } })),
  },
}));

import DirectoriesPage from './+page.svelte';

beforeEach(() => {
  auth.capsStatus = 'resolved';
  state.directories = [];
  state.entries = [];
});

afterEach(() => {
  auth.caps = [];
});

const fill = (s: string, vars: Record<string, string>) => s.replace(/\{(\w+)\}/g, (_m, k: string) => vars[k]);

const ADMIN_TEXT = {
  intro: fed.dir_intro,
  banner: fill(fed.dir_banner, { button: fed.dir_pair_with }),
  empty: fed.dir_empty,
  entriesHelp: fill(fed.dir_entries_help, { button: fed.dir_pair_with }),
  entriesEmpty: fed.dir_entries_empty,
};
const READER_TEXT = {
  intro: fed.dir_intro_reader,
  banner: fed.dir_banner_reader,
  empty: fed.dir_empty_reader,
  entriesHelp: fed.dir_entries_help_reader,
  entriesEmpty: fed.dir_entries_empty_reader,
};

// The labels of every control #1788 hides from a federation.read viewer.
const HIDDEN = [fed.dir_subscribe, fed.dir_subscribe_submit, fed.dir_poll_now, fed.dir_pair_with, fed.dir_unsubscribe];

function namesHiddenControl(text: string): string[] {
  const hits = HIDDEN.filter((label) => new RegExp(`\\b${label}\\b`).test(text));
  if (/\bclick\b|\babove\b|\btry\b|\bpolling now\b/i.test(text)) hits.push('an instruction to act');
  return hits;
}

/** Render each of the three page states and collect the texts shown. */
async function shownTexts(candidates: Record<string, string>): Promise<Record<string, boolean>> {
  const shown: Record<string, boolean> = {};
  const look = () => {
    for (const [k, text] of Object.entries(candidates)) {
      if (screen.queryByText(text)) shown[k] = true;
    }
  };

  // 1. No directory subscribed.
  const first = render(DirectoriesPage);
  await screen.findByText(fed.dir_subscribed);
  await screen.findByText(new RegExp(fed.dir_empty_reader.slice(0, 20)));
  look();
  first.unmount();

  // 2. A directory with an entry, browsed.
  state.directories = [directory];
  state.entries = [entry];
  const second = render(DirectoriesPage);
  await screen.findByText('Alpha');
  await fireEvent.click(screen.getByRole('button', { name: fed.dir_browse }));
  await screen.findByText('Listed peer');
  look();
  second.unmount();

  // 3. The same directory with no entries, browsed.
  state.entries = [];
  render(DirectoriesPage);
  await screen.findByText('Alpha');
  await fireEvent.click(screen.getByRole('button', { name: fed.dir_browse }));
  await screen.findByText(new RegExp(fed.dir_entries_empty.slice(0, 20)));
  look();
  return shown;
}

describe('/admin/federation/directories help text follows the viewer capabilities (#1796)', () => {
  it('gives a federation.read viewer text that names no control it is not offered', async () => {
    auth.caps = ['federation.read'];
    const reader = await shownTexts(READER_TEXT);
    expect(Object.keys(reader).sort()).toEqual(Object.keys(READER_TEXT).sort());
    for (const [where, text] of Object.entries(READER_TEXT)) {
      expect(namesHiddenControl(text), where).toEqual([]);
    }
    // The last state is still mounted: no admin wording, and nothing on
    // the page tells the reader to click anything.
    for (const text of Object.values(ADMIN_TEXT)) expect(screen.queryByText(text)).toBeNull();
    expect(namesHiddenControl(document.body.textContent ?? '')).toEqual([]);
    expect(screen.getAllByRole('button').map((b) => b.textContent?.trim())).toEqual([fed.dir_browse]);
  });

  it('still tells system.admin which control to use, and offers it', async () => {
    auth.caps = ['system.admin'];
    const admin = await shownTexts(ADMIN_TEXT);
    expect(Object.keys(admin).sort()).toEqual(Object.keys(ADMIN_TEXT).sort());
    for (const text of Object.values(READER_TEXT)) expect(screen.queryByText(text)).toBeNull();
    // The admin wording names the real controls by their rendered labels,
    // and those controls are there.
    expect(ADMIN_TEXT.banner).toContain(`'${fed.dir_pair_with}'`);
    expect(ADMIN_TEXT.entriesHelp).toContain(`'${fed.dir_pair_with}'`);
    expect(screen.getByRole('button', { name: fed.dir_subscribe })).toBeTruthy();
    expect(within(screen.getByText('Alpha').closest('li') as HTMLElement).getByRole('button', { name: fed.dir_poll_now })).toBeTruthy();
  });
});
