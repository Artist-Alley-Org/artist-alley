// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// #1608 the notification preferences: RENDERED-DOM assertions against a
// mocked API. The received conversation notice (received_post_comment) is
// in the catalog and delivered in the app only: its row offers the in-app
// toggle alone, says "in-app only" where the email control would be, and
// its toggle mutes it (an explicit empty list) without ever saving email or
// a cadence for it. Every other event keeps its email cadence control.

import { fireEvent, render, screen, waitFor } from '@testing-library/svelte';
import { beforeEach, describe, expect, it, vi } from 'vitest';

const state = vi.hoisted(() => ({
  prefs: null as unknown,
  patched: [] as unknown[],
}));

const base = () => ({
  notification_channels: {},
  email_cadence: {},
  default_views: { home_tab: '', browse_layout: '', browse_sort: '' },
  feed_filters: {},
  browse_rail: {},
  mature_content: {},
  known_event_types: ['comment_on_my_post', 'received_post_comment'],
  known_channels: ['in_app', 'email'],
  default_channels_by_event: { comment_on_my_post: ['in_app'], received_post_comment: ['in_app'] },
});

vi.mock('$api/client', () => ({
  api: {
    GET: async (path: string) => {
      if (path === '/account/preferences') return { data: structuredClone(state.prefs), response: { status: 200 } };
      return { data: undefined, error: { error: 'unexpected' }, response: { status: 500 } };
    },
    PATCH: async (_path: string, opts: { body: Record<string, unknown> }) => {
      state.patched.push(opts.body);
      state.prefs = { ...(state.prefs as Record<string, unknown>), ...opts.body };
      return { data: structuredClone(state.prefs), response: { status: 200 } };
    },
  },
}));
vi.mock('$stores/lang.svelte', () => ({
  t: (key: string) => key,
  lang: { pref: '', locales: [], set: async () => {} },
}));
vi.mock('$stores/theme.svelte', () => ({ theme: { pref: 'system', set: () => {} } }));
vi.mock('$stores/browseView.svelte', () => ({ browseView: { isEnabled: () => true } }));
vi.mock('$stores/auth.svelte', () => ({ auth: { user: null, refresh: async () => {} } }));

import PreferencesPage from './+page.svelte';

const row = (event: string) => screen.getByText(`account.preferences.notif_event_${event}`).closest('tr')!;

beforeEach(() => {
  state.prefs = base();
  state.patched = [];
});

describe('/account/preferences: the received conversation notice (#1608)', () => {
  it('offers the in-app toggle alone for it, and the email cadence for every other event', async () => {
    render(PreferencesPage);
    await waitFor(() => expect(screen.getByText('account.preferences.notif_event_received_post_comment')).toBeTruthy());
    const received = row('received_post_comment');
    const inApp = received.querySelector<HTMLInputElement>('input[type="checkbox"]')!;
    expect(inApp.checked).toBe(true);
    expect(received.querySelector('select')).toBeNull();
    expect(received.querySelector('[data-testid="notif-in-app-only"]')?.textContent).toBe('account.preferences.notif_in_app_only');
    const other = row('comment_on_my_post');
    expect(other.querySelector('select')).not.toBeNull();
    expect(other.querySelector('[data-testid="notif-in-app-only"]')).toBeNull();
  });

  it('its toggle mutes it with an explicit empty list and never saves email or a cadence for it', async () => {
    render(PreferencesPage);
    await waitFor(() => expect(screen.getByText('account.preferences.notif_event_received_post_comment')).toBeTruthy());
    await fireEvent.click(row('received_post_comment').querySelector('input[type="checkbox"]')!);
    await waitFor(() => expect(state.patched.length).toBe(1));
    const body = state.patched[0] as { notification_channels: Record<string, string[]>; email_cadence: Record<string, string> };
    expect(body.notification_channels.received_post_comment).toEqual([]);
    expect(body.email_cadence.received_post_comment).toBeUndefined();
    await waitFor(() => expect(row('received_post_comment').querySelector<HTMLInputElement>('input[type="checkbox"]')!.checked).toBe(false));
    // Turned back on: in_app alone.
    await fireEvent.click(row('received_post_comment').querySelector('input[type="checkbox"]')!);
    await waitFor(() => expect(state.patched.length).toBe(2));
    const again = state.patched[1] as { notification_channels: Record<string, string[]> };
    expect(again.notification_channels.received_post_comment).toEqual(['in_app']);
  });
});
