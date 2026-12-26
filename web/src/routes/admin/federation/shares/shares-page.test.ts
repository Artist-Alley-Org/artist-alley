// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// #1583 /admin/federation/shares: RENDERED-DOM assertions against a mocked
// API, with the shipped en / es / fr catalogues (a key missing in es or fr
// falls back to en, as the app does). What must hold:
//   - the page note states how restricted and embargoed content is sent
//     and promises neither "not supported" nor automatic later delivery;
//   - each share shows the delivery state the list reported, as text, with
//     what it means; delivered says whether it went encrypted and never
//     that the peer applied it; an unknown value reads as unknown;
//   - unsupported (the recorded outcome of routing a grant to a peer
//     without share support) reads as not sent and not resent, in en, es
//     and fr;
//   - a share listed without `delivery` (a federation.read caller) says it
//     is shown to administrators only, never a guessed state;
//   - the grant form explains the encrypted-only rule for a restricted or
//     embargoed object, and says nothing for a public one;
//   - a new grant's 201 is not read for status: the list is reloaded;
//   - the original-file and no-recall wording is unchanged.

import { fireEvent, render, screen, waitFor, within } from '@testing-library/svelte';
import { beforeEach, describe, expect, it, vi } from 'vitest';
import { auth } from '$stores/auth.svelte';
import en from '$lib/i18n/en.json';
import es from '$lib/i18n/es.json';
import fr from '$lib/i18n/fr.json';

const PEER = '11111111-2222-4333-8444-555555555555';
const OBJ = '7d6f1c2a-3b4e-4f5a-8b9c-0d1e2f3a4b5c';

const state = vi.hoisted(() => ({
  locale: 'en' as 'en' | 'es' | 'fr',
  shares: [] as unknown[],
  context: null as unknown,
  calls: [] as string[],
  // grant-context queries, and an optional answer per query (a value or a
  // promise of one) so a test can hold an answer back.
  contextQueries: [] as Record<string, string>[],
  contextAnswer: null as null | ((q: Record<string, string>) => unknown),
}));

const DICTS: Record<string, unknown> = { en, es, fr };

function lookup(dict: unknown, key: string): string | undefined {
  let cur: unknown = dict;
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
    const raw = lookup(DICTS[state.locale], key) ?? lookup(DICTS.en, key) ?? key;
    return raw.replace(/\{(\w+)\}/g, (_m, p: string) => (params && p in params ? String(params[p]) : `{${p}}`));
  },
}));

vi.mock('$stores/site.svelte', () => ({ site: { name: 'Test' } }));

vi.mock('$api/client', () => ({
  api: {
    GET: vi.fn(async (path: string, opts?: { params?: { query?: Record<string, string> } }) => {
      state.calls.push(`GET ${path}`);
      if (path === '/admin/federation/peers') {
        return {
          data: {
            items: [
              { id: PEER, instance_url: 'https://peer.example', display_name: 'Peer', enabled: true, status: 'connected' },
            ],
          },
          error: undefined,
          response: { status: 200 },
        };
      }
      if (path === '/admin/federation/shares') {
        return { data: { items: state.shares }, error: undefined, response: { status: 200 } };
      }
      // #1793: the Sharing policies section reads the policy list on mount.
      if (path === '/admin/federation/policies') {
        return { data: { items: [] }, error: undefined, response: { status: 200 } };
      }
      if (path === '/admin/federation/shares/grant-context') {
        const q = opts?.params?.query ?? {};
        state.contextQueries.push(q);
        if (state.contextAnswer) return state.contextAnswer(q);
        return { data: state.context, error: undefined, response: { status: 200 } };
      }
      return { data: undefined, error: { error: 'unexpected' }, response: { status: 500 } };
    }),
    POST: vi.fn(async (path: string, opts: { body: Record<string, unknown> }) => {
      state.calls.push(`POST ${path}`);
      // The 201 carries no delivery: the page must not read status from it.
      return { data: share('new-grant', undefined, opts.body.object_id as string), error: undefined, response: { status: 201 } };
    }),
    DELETE: vi.fn(async () => ({ data: undefined, error: undefined, response: { status: 204 } })),
  },
}));

import SharesPage from './+page.svelte';

function share(id: string, delivery: unknown, objectId = OBJ) {
  return {
    id: `${id}-0000-4000-8000-000000000000`.slice(0, 36),
    grantor_user_ref: 1,
    object_kind: 'post',
    object_id: objectId,
    peer_id: PEER,
    target_user_url: null,
    scope: 'view',
    notes: '',
    granted_activity_id: '99999999-2222-4333-8444-555555555555',
    granted_at: '2026-11-20T10:00:00Z',
    created_at: '2026-11-20T10:00:00Z',
    updated_at: '2026-11-20T10:00:00Z',
    allow_original: false,
    allow_access_copies: false,
    ...(delivery === undefined ? {} : { delivery }),
  };
}

const ALL = [
  share('a1', { state: 'pending' }),
  share('a2', { state: 'queued' }),
  share('a3', { state: 'delivered', encrypted: true }),
  share('a4', { state: 'delivered', encrypted: false }),
  share('a5', { state: 'refused' }),
  share('a6', { state: 'failed' }),
  share('a7', { state: 'cancelled' }),
  share('a8', { state: 'unknown' }),
  share('a9', { state: 'something-new' }),
  share('b1', undefined),
  share('b2', { state: 'unsupported' }),
];

async function loadByObject(): Promise<HTMLElement[]> {
  await fireEvent.click(screen.getByLabelText(lookup(DICTS[state.locale], 'admin.federation.shares.filter_by_object') ?? lookup(en, 'admin.federation.shares.filter_by_object')!));
  const idInput = document.querySelector<HTMLInputElement>('input.font-mono:not([name])')!;
  await fireEvent.input(idInput, { target: { value: OBJ } });
  const load = lookup(DICTS[state.locale], 'admin.federation.shares.load') ?? lookup(en, 'admin.federation.shares.load')!;
  await fireEvent.click(screen.getByRole('button', { name: load }));
  await waitFor(() => expect(screen.getAllByTestId('share-delivery-cell').length).toBe(state.shares.length));
  return screen.getAllByTestId('share-delivery-cell');
}

beforeEach(() => {
  // #1788: these cases drive write controls, which the page offers only
  // to a viewer holding system.admin.
  auth.capsStatus = 'resolved';
  auth.caps = ['system.admin'];
  state.locale = 'en';
  state.shares = ALL;
  state.context = null;
  state.calls = [];
  state.contextQueries = [];
  state.contextAnswer = null;
});

describe('admin shares page delivery (#1583)', () => {
  it('replaces the obsolete note with the encrypted-only rule and no promises', async () => {
    render(SharesPage);
    const note = screen.getByRole('note', { name: 'How restricted and embargoed content is sent' });
    expect(note.textContent).toContain('Restricted and embargoed content is only sent encrypted.');
    expect(note.textContent).toContain('nothing resends it later on its own');
    const text = document.body.textContent ?? '';
    expect(text).not.toMatch(/not (yet )?supported/i);
    expect(text).not.toMatch(/automatically/i);
    expect(text).not.toMatch(/downgrade/i);
  });

  it('shows each reported state as text with its meaning, in English', async () => {
    render(SharesPage);
    const cells = await loadByObject();
    const by = (i: number) => cells[i].textContent ?? '';
    expect(by(0)).toContain('Waiting to send');
    expect(by(1)).toContain('Queued');
    expect(by(2)).toContain('Delivered, encrypted');
    expect(by(2)).toContain("doesn't show whether the peer applied it");
    expect(by(3)).toContain('Delivered');
    expect(by(3)).not.toContain('encrypted');
    expect(by(4)).toContain('Not sent');
    expect(by(4)).toContain("won't be resent on its own");
    expect(by(5)).toContain('Failed');
    expect(by(6)).toContain('Cancelled');
    expect(by(7)).toContain('Unknown');
    expect(by(7)).toContain('no record of how it was handled');
    // A value this build does not know is unknown, never echoed.
    expect(by(8)).toContain('Unknown');
    expect(by(8)).not.toContain('something-new');
    // Listed without delivery (federation.read): no state is guessed.
    expect(by(9)).toContain('Shown to administrators only.');
    expect(within(cells[9]).queryByText(/Delivered|Queued|Unknown|Not sent|Unsupported/)).toBeNull();
    // Recorded unsupported outcome: its own label and meaning, never the
    // encryption refusal's, and never a promise of a later send.
    expect(by(10)).toContain('Unsupported by the peer');
    expect(by(10)).toContain("didn't include support for shares, so it wasn't sent");
    expect(by(10)).toContain("won't be resent on its own");
    expect(by(10)).not.toContain('encrypted');
    expect(cells.map((c) => c.querySelector('[data-delivery-state]')?.getAttribute('data-delivery-state') ?? null)).toEqual([
      'pending', 'queued', 'delivered', 'delivered', 'refused', 'failed', 'cancelled', 'unknown', 'unknown', null, 'unsupported',
    ]);
    const note = screen.getByTestId('share-delivery-note').textContent ?? '';
    expect(note).toContain("whether the peer's server accepted it");
    expect(note).toContain("can't take back what the peer already received");
    expect(screen.getByRole('columnheader', { name: 'Delivery' })).toBeTruthy();
  });

  it('renders the same states in Spanish and French', async () => {
    for (const [loc, want] of [
      ['es', ['Pendiente de envío', 'Entregado, cifrado', 'No enviado', 'Solo visible para administradores.', 'El contenido restringido y embargado solo se envía cifrado.', 'No compatible con el par', 'no incluía compatibilidad con permisos compartidos']],
      ['fr', ['En attente d\'envoi', 'Livré, chiffré', 'Non envoyé', 'Visible par les administrateurs uniquement.', 'Le contenu restreint et sous embargo n\'est envoyé que chiffré.', 'Non pris en charge par le pair', "n'incluait pas la prise en charge des partages"]],
    ] as const) {
      state.locale = loc;
      const { unmount } = render(SharesPage);
      await loadByObject();
      const text = document.body.textContent ?? '';
      for (const w of want) expect(text).toContain(w);
      unmount();
    }
  });

  it('explains the encrypted-only rule for a restricted object, not for a public one', async () => {
    state.context = { object_kind: 'asset', object_id: OBJ, sensitivity: 'restricted', original_allowed: false, original_refusal: 'sensitivity_refused' };
    render(SharesPage);
    const objInput = document.querySelector<HTMLInputElement>('input[name="grant_object_id"]')!;
    await fireEvent.input(objInput, { target: { value: OBJ } });
    await fireEvent.click(screen.getByRole('button', { name: 'Look up' }));
    await waitFor(() => expect(screen.getAllByRole('note').length).toBe(2));
    const grantNote = screen.getAllByTestId('restricted-share-note')[1];
    expect(grantNote.textContent).toContain("This object is restricted, so it's only sent encrypted.");
    expect(grantNote.textContent).toContain('Otherwise the share is recorded but not sent.');
    // The original-file and no-recall wording stays as it was.
    const text = document.body.textContent ?? '';
    expect(text).toContain('No original file moves between instances yet.');
    expect(text).toContain("Revoking a share stops new access. It can't take back files a peer already has.");
    expect(text).toContain('This is separate from what they can do.');
  });

  it('shows no grant note for a public object', async () => {
    state.context = { object_kind: 'asset', object_id: OBJ, sensitivity: 'public', original_allowed: true };
    render(SharesPage);
    const objInput = document.querySelector<HTMLInputElement>('input[name="grant_object_id"]')!;
    await fireEvent.input(objInput, { target: { value: OBJ } });
    await fireEvent.click(screen.getByRole('button', { name: 'Look up' }));
    await waitFor(() => expect(screen.getByTestId('share-grant-context')).toBeTruthy());
    expect(screen.getAllByRole('note').length).toBe(1);
  });

  it('reloads the list after a grant instead of reading status from the 201', async () => {
    state.shares = [share('c1', { state: 'pending' })];
    render(SharesPage);
    await waitFor(() => expect(state.calls).toContain('GET /admin/federation/peers'));
    const objInput = document.querySelector<HTMLInputElement>('input[name="grant_object_id"]')!;
    await fireEvent.input(objInput, { target: { value: OBJ } });
    const peerSelect = document.querySelector<HTMLSelectElement>('select[name="grant_peer"]')!;
    await waitFor(() => expect(peerSelect.querySelectorAll('option').length).toBe(2));
    // Svelte's select binding reads the `:checked` option, which happy-dom
    // does not match for <option>; it then takes the first enabled option.
    // Disabling the empty placeholder makes that the peer, as a user's pick.
    peerSelect.querySelector<HTMLOptionElement>('option[value=""]')!.disabled = true;
    peerSelect.querySelector<HTMLOptionElement>(`option[value="${PEER}"]`)!.selected = true;
    await fireEvent.change(peerSelect);
    await fireEvent.submit(screen.getByTestId('share-grant-form'));
    await waitFor(() => expect(screen.getAllByTestId('share-delivery-cell').length).toBe(1));
    const post = state.calls.indexOf('POST /admin/federation/shares');
    expect(post).toBeGreaterThanOrEqual(0);
    expect(state.calls.slice(post + 1)).toContain('GET /admin/federation/shares');
    expect(screen.getByTestId('share-delivery-cell').textContent).toContain('Waiting to send');
    // Two status regions now: the delivery readiness and the grant notice.
    expect(screen.getAllByRole('status').some((s) => (s.textContent ?? '').includes('Share granted.'))).toBe(true);
  });

  describe('delivery readiness (pre-grant forecast)', () => {
    const ctxWith = (forecast: unknown) => ({
      data: { object_kind: 'asset', object_id: OBJ, sensitivity: 'restricted', original_allowed: false, original_refusal: 'sensitivity_refused', ...(forecast === undefined ? {} : { delivery_forecast: forecast }) },
      error: undefined,
      response: { status: 200 },
    });

    async function fillGrant(recipient = ''): Promise<{ peerSelect: HTMLSelectElement; recipientInput: HTMLInputElement; objInput: HTMLInputElement }> {
      await waitFor(() => expect(state.calls).toContain('GET /admin/federation/peers'));
      const objInput = document.querySelector<HTMLInputElement>('input[name="grant_object_id"]')!;
      await fireEvent.input(objInput, { target: { value: OBJ } });
      const peerSelect = document.querySelector<HTMLSelectElement>('select[name="grant_peer"]')!;
      await waitFor(() => expect(peerSelect.querySelectorAll('option').length).toBe(2));
      peerSelect.querySelector<HTMLOptionElement>('option[value=""]')!.disabled = true;
      peerSelect.querySelector<HTMLOptionElement>(`option[value="${PEER}"]`)!.selected = true;
      await fireEvent.change(peerSelect);
      const recipientInput = document.querySelector<HTMLInputElement>('input[name="grant_recipient"]')!;
      if (recipient) await fireEvent.input(recipientInput, { target: { value: recipient } });
      return { peerSelect, recipientInput, objInput };
    }

    const forecastBox = () => screen.getByTestId('share-grant-forecast');
    const statusText = () => within(forecastBox()).getByRole('status').textContent ?? '';

    it('asks only on the explicit check, with the peer and the recipient, and shows the outcome and reason', async () => {
      state.contextAnswer = () => ctxWith({ outcome: 'not_sent', reason: 'recipient_key_missing' });
      render(SharesPage);
      await fillGrant('https://peer.example/users/alice');
      expect(state.contextQueries.length).toBe(0);
      await fireEvent.click(screen.getByRole('button', { name: 'Check delivery readiness' }));
      await waitFor(() => expect(statusText()).toContain('Would not be sent right now.'));
      expect(statusText()).toContain("this instance doesn't have the recipient's key");
      expect(state.contextQueries).toEqual([
        { object_kind: 'asset', object_id: OBJ, peer_id: PEER, target_user_url: 'https://peer.example/users/alice' },
      ]);
      const note = forecastBox().textContent ?? '';
      expect(note).toContain('a snapshot of readiness now, not a promise');
      expect(note).toContain("doesn't show that the peer applied it");
      expect(note).toContain('You can grant either way.');
    });

    it('shows each outcome and reason as text', async () => {
      render(SharesPage);
      await fillGrant();
      for (const [fc, want] of [
        [{ outcome: 'encrypted' }, 'Ready to be sent encrypted.'],
        [{ outcome: 'plaintext' }, "Would be sent unencrypted. This content's tier allows it."],
        [{ outcome: 'unknown' }, "Readiness can't be checked right now."],
        [{ outcome: 'not_sent', reason: 'peer_unavailable' }, "The peer isn't enabled and connected."],
        [{ outcome: 'not_sent', reason: 'share_profile_not_negotiated' }, "The peer hasn't agreed to receive shares from this instance."],
        [{ outcome: 'not_sent', reason: 'encryption_unavailable' }, "this instance can't encrypt it right now"],
        [{ outcome: 'not_sent', reason: 'peer_without_encryption' }, "the peer hasn't set up end-to-end encryption"],
        [{ outcome: 'not_sent', reason: 'no_named_recipient' }, 'Add a recipient and check again.'],
        [{ outcome: 'something-new' }, "Readiness can't be checked right now."],
      ] as const) {
        state.contextAnswer = () => ctxWith(fc);
        await fireEvent.click(screen.getByRole('button', { name: 'Check delivery readiness' }));
        await waitFor(() => expect(statusText()).toContain(want));
      }
    });

    it('says it is not available when the answer has no forecast', async () => {
      state.contextAnswer = () => ctxWith(undefined);
      render(SharesPage);
      await fillGrant();
      await fireEvent.click(screen.getByRole('button', { name: 'Check delivery readiness' }));
      await waitFor(() => expect(statusText()).toContain("Delivery readiness isn't available for this account."));
    });

    it('asks for a peer before checking', async () => {
      render(SharesPage);
      await waitFor(() => expect(state.calls).toContain('GET /admin/federation/peers'));
      const objInput = document.querySelector<HTMLInputElement>('input[name="grant_object_id"]')!;
      await fireEvent.input(objInput, { target: { value: OBJ } });
      await fireEvent.click(screen.getByRole('button', { name: 'Check delivery readiness' }));
      await waitFor(() => expect(statusText()).toContain('Pick a peer to check delivery readiness.'));
      expect(state.contextQueries.length).toBe(0);
    });

    it('hides the readiness when the object, peer or recipient changes', async () => {
      state.contextAnswer = () => ctxWith({ outcome: 'encrypted' });
      render(SharesPage);
      const { recipientInput, objInput } = await fillGrant('https://peer.example/users/alice');
      const check = async () => {
        await fireEvent.click(screen.getByRole('button', { name: 'Check delivery readiness' }));
        await waitFor(() => expect(statusText()).toContain('Ready to be sent encrypted.'));
      };
      await check();
      await fireEvent.input(recipientInput, { target: { value: 'https://peer.example/users/bob' } });
      expect(statusText()).not.toContain('Ready to be sent encrypted.');
      await check();
      await fireEvent.input(objInput, { target: { value: OBJ.replace('7d6f', '8d6f') } });
      expect(statusText()).not.toContain('Ready to be sent encrypted.');
      await fireEvent.input(objInput, { target: { value: OBJ } });
      await check();
      await fireEvent.change(document.querySelector<HTMLSelectElement>('select[name="grant_peer"]')!);
      expect(statusText()).not.toContain('Ready to be sent encrypted.');
    });

    it('never shows a late answer for earlier inputs, even when the same inputs come back', async () => {
      let release: (v: unknown) => void = () => {};
      state.contextAnswer = () => new Promise((r) => (release = r));
      render(SharesPage);
      const { recipientInput } = await fillGrant('https://peer.example/users/alice');
      await fireEvent.click(screen.getByRole('button', { name: 'Check delivery readiness' }));
      await waitFor(() => expect(state.contextQueries.length).toBe(1));
      // Edit, then return to the very same recipient before the answer.
      await fireEvent.input(recipientInput, { target: { value: 'https://peer.example/users/bob' } });
      await fireEvent.input(recipientInput, { target: { value: 'https://peer.example/users/alice' } });
      release(ctxWith({ outcome: 'encrypted' }));
      await new Promise((r) => setTimeout(r, 0));
      expect(statusText()).not.toContain('Ready to be sent encrypted.');
      // A fresh check for the current inputs is shown.
      state.contextAnswer = () => ctxWith({ outcome: 'plaintext' });
      await fireEvent.click(screen.getByRole('button', { name: 'Check delivery readiness' }));
      await waitFor(() => expect(statusText()).toContain('Would be sent unencrypted.'));
    });

    it('lets a grant go ahead after a "not sent" readiness, with the original-file permission still off', async () => {
      state.contextAnswer = () => ctxWith({ outcome: 'not_sent', reason: 'no_named_recipient' });
      state.shares = [share('d1', { state: 'pending' })];
      render(SharesPage);
      await fillGrant();
      await fireEvent.click(screen.getByRole('button', { name: 'Check delivery readiness' }));
      await waitFor(() => expect(statusText()).toContain('Would not be sent right now.'));
      const original = document.querySelector<HTMLInputElement>('input[name="grant_allow_original"]')!;
      expect(original.checked).toBe(false);
      expect(original.disabled).toBe(true);
      await fireEvent.submit(screen.getByTestId('share-grant-form'));
      await waitFor(() => expect(state.calls).toContain('POST /admin/federation/shares'));
      await waitFor(() => expect(screen.getByTestId('share-delivery-cell').textContent).toContain('Waiting to send'));
    });

    it('renders the readiness in Spanish and French', async () => {
      for (const [loc, want] of [
        ['es', ['Preparación para la entrega', 'No se enviaría en este momento.', 'no tiene la clave del destinatario']],
        ['fr', ['Préparation de la livraison', "Ne serait pas envoyé pour l'instant.", "n'a pas la clé du destinataire"]],
      ] as const) {
        state.locale = loc;
        state.contextQueries = [];
        state.contextAnswer = () => ctxWith({ outcome: 'not_sent', reason: 'recipient_key_missing' });
        const { unmount } = render(SharesPage);
        await fillGrant('https://peer.example/users/alice');
        const btn = lookup(DICTS[loc], 'admin.federation.shares.forecast_check')!;
        await fireEvent.click(screen.getByRole('button', { name: btn }));
        await waitFor(() => expect(forecastBox().textContent ?? '').toContain(want[1]));
        for (const w of want) expect(forecastBox().textContent ?? '').toContain(w);
        unmount();
      }
    });

    it('keeps the context lookup error as before', async () => {
      state.contextAnswer = () => ({ data: undefined, error: { error: 'asset not found' }, response: { status: 404 } });
      render(SharesPage);
      await fillGrant();
      await fireEvent.click(screen.getByRole('button', { name: 'Look up' }));
      await waitFor(() => expect(screen.getByRole('alert').textContent).toContain('asset not found'));
    });
  });
});
