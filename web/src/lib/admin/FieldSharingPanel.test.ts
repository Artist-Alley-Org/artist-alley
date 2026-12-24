// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// #1776 FieldSharingPanel: the field detail page's outgoing opt-in,
// RENDERED against a mocked API. What must hold: it shows only to a field
// administrator; it says the state the server answered, with who and when;
// a definition whose values can never travel says why and offers no
// opt-in, while opting out stays offered; a change shows the server's
// answer (changed or not), never an optimistic state; a refusal says why
// and reads the state again; and it links to the incoming mappings for the
// field's code.

import { fireEvent, render, screen, waitFor } from '@testing-library/svelte';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';

import { auth, type AuthUser } from '$stores/auth.svelte';

const FIELD = '33333333-4444-4555-8666-777777777777';

const state = vi.hoisted(() => ({
  sharing: null as unknown,
  gets: 0,
  puts: [] as unknown[],
  putAnswers: [] as unknown[],
}));

vi.mock('$api/client', () => ({
  api: {
    GET: async (path: string) => {
      if (path !== '/fields/federation-sharing/{field_id}') return { error: {}, response: { status: 500 } };
      state.gets++;
      return { data: state.sharing, response: { status: 200 } };
    },
    PUT: async (_path: string, opts: { body: unknown }) => {
      state.puts.push(opts.body);
      return state.putAnswers.shift();
    },
  },
}));

import FieldSharingPanel from './FieldSharingPanel.svelte';

function sharing(over: Record<string, unknown> = {}) {
  return { field_id: FIELD, code: 'caption', shared: false, shared_at: null, shared_by: null, supported: true, unsupported_reason: null, ...over };
}

beforeEach(() => {
  state.sharing = sharing();
  state.gets = 0;
  state.puts = [];
  state.putAnswers = [];
  auth.ready = true;
  auth.capsStatus = 'resolved';
  auth.caps = ['fields.admin'];
  auth.user = { ref: 7, username: 'op' } as AuthUser;
});

afterEach(() => {
  auth.caps = [];
  auth.user = null;
  auth.ready = false;
});

describe('FieldSharingPanel', () => {
  it('is not shown without fields.admin, and reads nothing', async () => {
    auth.caps = ['assets.read'];
    render(FieldSharingPanel, { fieldId: FIELD, code: 'caption' });
    await new Promise((r) => setTimeout(r, 10));
    expect(screen.queryByTestId('field-sharing')).toBeNull();
    expect(state.gets).toBe(0);
  });

  it('opts in only with the server answer, and links to the incoming mappings', async () => {
    render(FieldSharingPanel, { fieldId: FIELD, code: 'caption' });
    await waitFor(() => expect(screen.getByTestId('field-sharing-state').dataset.shared).toBe('false'));
    expect(screen.getByTestId('field-sharing-mappings-link').getAttribute('href')).toBe('/admin/fields/federation-mappings?code=caption');
    state.putAnswers.push({ data: { sharing: sharing({ shared: true, shared_at: '2026-12-22T10:00:00Z', shared_by: 7 }), changed: true }, response: { status: 200 } });
    await fireEvent.click(screen.getByTestId('field-sharing-on'));
    await waitFor(() => expect(screen.getByTestId('field-sharing-saved').dataset.saved).toBe('on'));
    expect(state.puts).toEqual([{ shared: true }]);
    expect(screen.getByTestId('field-sharing-state').dataset.shared).toBe('true');
    expect(screen.getByTestId('field-sharing-state').textContent).toContain('Turned on by user #7.');
    state.putAnswers.push({ data: { sharing: sharing(), changed: false }, response: { status: 200 } });
    await fireEvent.click(screen.getByTestId('field-sharing-off'));
    await waitFor(() => expect(screen.getByTestId('field-sharing-saved').dataset.saved).toBe('unchanged'));
    expect(state.puts).toEqual([{ shared: true }, { shared: false }]);
  });

  it('says why a field can never share, offers no opt-in, but still offers opting out', async () => {
    state.sharing = sharing({ supported: false, unsupported_reason: 'type_not_carried' });
    const view = render(FieldSharingPanel, { fieldId: FIELD, code: 'caption' });
    await waitFor(() => expect(screen.getByTestId('field-sharing-unsupported').dataset.reason).toBe('type_not_carried'));
    expect(screen.getByTestId('field-sharing-unsupported').textContent).toContain("This field's values can never be shared: its type is never carried between instances.");
    expect(view.container.textContent).not.toMatch(/admin\.field_detail\./);
    expect(screen.queryByTestId('field-sharing-on')).toBeNull();
    view.unmount();
    state.sharing = sharing({ supported: false, unsupported_reason: 'mirrored', shared: true, shared_at: '2026-12-22T10:00:00Z', shared_by: null });
    render(FieldSharingPanel, { fieldId: FIELD, code: 'caption' });
    await waitFor(() => expect(screen.getByTestId('field-sharing-off')).toBeTruthy());
  });

  it('a refusal says why and reads the state again', async () => {
    render(FieldSharingPanel, { fieldId: FIELD, code: 'caption' });
    await waitFor(() => expect(screen.getByTestId('field-sharing-on')).toBeTruthy());
    state.putAnswers.push({ error: { error: 'unsupported', reason: 'unsupported', unsupported_reason: 'mirrored' }, response: { status: 422 } });
    state.sharing = sharing({ supported: false, unsupported_reason: 'mirrored' });
    await fireEvent.click(screen.getByTestId('field-sharing-on'));
    await waitFor(() => expect(screen.getByTestId('field-sharing-unsupported')).toBeTruthy());
    expect(state.gets).toBe(2);
    expect(screen.getByTestId('field-sharing-state').dataset.shared).toBe('false');
  });
});
