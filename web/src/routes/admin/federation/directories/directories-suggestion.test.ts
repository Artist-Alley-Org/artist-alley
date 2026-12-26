// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// #1520 /admin/federation/directories: the operator's suggested directory,
// RENDERED-DOM assertions against a mocked API. What must hold:
//   - the suggestion comes from the list read; opening the page makes only
//     that read, so nothing reaches the suggested directory;
//   - its Subscribe button sends the ordinary subscription request for
//     exactly that URL, and the page then reloads the list;
//   - once subscribed (the list no longer names it) it is not offered again;
//   - a refused subscription shows the server's error on the suggestion;
//   - with no suggestion nothing extra is shown, and the custom-URL form
//     stays available either way.

import { fireEvent, render, screen, waitFor } from '@testing-library/svelte';
import { beforeEach, describe, expect, it, vi } from 'vitest';
import { auth } from '$stores/auth.svelte';
import en from '$lib/i18n/en.json';

const SUGGESTED = 'https://directory.example';

const state = vi.hoisted(() => ({
  items: [] as unknown[],
  suggested: null as string | null,
  calls: [] as string[],
  bodies: [] as unknown[],
  postError: null as string | null,
}));

function lookup(key: string): string | undefined {
  let cur: unknown = en;
  for (const part of key.split('.')) {
    if (cur && typeof cur === 'object' && part in (cur as Record<string, unknown>)) {
      cur = (cur as Record<string, unknown>)[part];
    } else {
      return undefined;
    }
  }
  return typeof cur === 'string' ? cur : undefined;
}

vi.mock('$stores/lang.svelte', () => ({
  t: (key: string, params?: Record<string, unknown>) => {
    const raw = lookup(key) ?? key;
    return raw.replace(/\{(\w+)\}/g, (_m, p: string) => (params && p in params ? String(params[p]) : `{${p}}`));
  },
}));

vi.mock('$stores/site.svelte', () => ({ site: { name: 'Test' } }));

vi.mock('$api/client', () => ({
  api: {
    GET: vi.fn(async (path: string) => {
      state.calls.push(`GET ${path}`);
      if (path === '/admin/federation/directories') {
        const data: Record<string, unknown> = { items: state.items };
        if (state.suggested) data.suggested_directory_url = state.suggested;
        return { data, error: undefined, response: { status: 200 } };
      }
      return { data: undefined, error: { error: 'unexpected' }, response: { status: 500 } };
    }),
    POST: vi.fn(async (path: string, opts: { body: Record<string, unknown> }) => {
      state.calls.push(`POST ${path}`);
      state.bodies.push(opts.body);
      if (state.postError) {
        return { data: undefined, error: { error: state.postError }, response: { status: 400 } };
      }
      // The server now lists the subscription and stops suggesting it.
      const created = directory(opts.body.directory_url as string);
      state.items = [created];
      state.suggested = null;
      return { data: created, error: undefined, response: { status: 201 } };
    }),
    DELETE: vi.fn(async () => ({ data: undefined, error: undefined, response: { status: 204 } })),
  },
}));

import DirectoriesPage from './+page.svelte';

function directory(url: string) {
  return {
    id: '11111111-2222-4333-8444-555555555555',
    directory_url: url,
    operator_name: 'Example Directory',
    operator_public_key: 'pem',
    operator_fingerprint: 'fp-example',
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
}

beforeEach(() => {
  // #1788: these cases drive write controls, which the page offers only
  // to a viewer holding system.admin.
  auth.capsStatus = 'resolved';
  auth.caps = ['system.admin'];
  state.items = [];
  state.suggested = null;
  state.calls = [];
  state.bodies = [];
  state.postError = null;
});

describe('suggested directory', () => {
  it('shows the suggestion from the list read and makes no other request', async () => {
    state.suggested = SUGGESTED;
    render(DirectoriesPage);
    await screen.findByText(en.admin.federation.dir_suggested_title);
    expect(screen.getByText(SUGGESTED)).toBeTruthy();
    expect(screen.getByText(en.admin.federation.dir_suggested_help)).toBeTruthy();
    // The custom-URL subscription stays available.
    expect(screen.getByRole('button', { name: en.admin.federation.dir_subscribe })).toBeTruthy();
    expect(state.calls).toEqual(['GET /admin/federation/directories']);
  });

  it('subscribes to exactly the suggested URL, then stops offering it', async () => {
    state.suggested = SUGGESTED;
    render(DirectoriesPage);
    await screen.findByText(en.admin.federation.dir_suggested_title);
    await fireEvent.click(screen.getByRole('button', { name: en.admin.federation.dir_subscribe_submit }));
    await waitFor(() => expect(screen.queryByText(en.admin.federation.dir_suggested_title)).toBeNull());
    expect(state.calls).toEqual([
      'GET /admin/federation/directories',
      'POST /admin/federation/directories',
      'GET /admin/federation/directories',
    ]);
    expect(state.bodies).toEqual([{ directory_url: SUGGESTED }]);
    // The new subscription is listed with its pinned fingerprint.
    expect(screen.getByText('Example Directory')).toBeTruthy();
    expect(screen.getByText('fp-example')).toBeTruthy();
  });

  it('shows a refused subscription on the suggestion', async () => {
    state.suggested = SUGGESTED;
    state.postError = 'directory: could not fetch /v1/operator';
    render(DirectoriesPage);
    await screen.findByText(en.admin.federation.dir_suggested_title);
    await fireEvent.click(screen.getByRole('button', { name: en.admin.federation.dir_subscribe_submit }));
    const alert = await screen.findByRole('alert');
    expect(alert.textContent).toContain('directory: could not fetch /v1/operator');
    expect(screen.getByText(en.admin.federation.dir_suggested_title)).toBeTruthy();
    expect(state.calls).toEqual(['GET /admin/federation/directories', 'POST /admin/federation/directories']);
  });

  it('shows nothing extra without a suggestion', async () => {
    render(DirectoriesPage);
    await screen.findByText(en.admin.federation.dir_empty);
    expect(screen.queryByText(en.admin.federation.dir_suggested_title)).toBeNull();
    expect(screen.getByRole('button', { name: en.admin.federation.dir_subscribe })).toBeTruthy();
    expect(state.calls).toEqual(['GET /admin/federation/directories']);
  });
});
