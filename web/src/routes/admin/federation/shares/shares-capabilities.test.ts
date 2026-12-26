// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// #1788 and #1793 /admin/federation/shares: the page follows the viewer's
// capabilities (ADR 0061), RENDERED against a mocked API, with the
// capability set and the signed-in user put through the real auth store.
//
// Server rules (federation/shares/admin.go, shares/policy_revoke.go,
// federation/policies/admin.go; ADR 0111 section 16):
//   - the share list is federation.read;
//   - granting and the grant context are system.admin;
//   - revoking a MANUAL share is system.admin OR the share's own grantor;
//   - revoking a POLICY-MADE share is federation.policies.admin, held
//     globally (system.admin counts); the grantor rule does not apply;
//   - reading policies, their exclusions and their shares is
//     federation.read or federation.policies.admin;
//   - creating, editing and revoking a policy, previewing and removing an
//     exclusion are federation.policies.admin.
//
// The matrix has three accounts, each seeing a different page:
//   - federation.read only: sees the shares, the policies, their
//     exclusions and "via policy", and no write control, except Revoke on
//     a manual share it granted itself;
//   - federation.policies.admin + federation.read, without system.admin:
//     manages policies and revokes policy-made shares, but has no grant
//     form and no Revoke on a manual share it did not grant;
//   - system.admin: everything.

import { fireEvent, render, screen, waitFor, within } from '@testing-library/svelte';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { auth, type AuthUser } from '$stores/auth.svelte';
import en from '$lib/i18n/en.json';

const sh = en.admin.federation.shares;
const po = en.admin.federation.policies;
const PEER = '11111111-2222-4333-8444-555555555555';
// The viewer's own manual share, someone else's, and two policy-made
// shares: one kept for one policy, one kept for two. Their first eight
// characters differ, which is what each row shows.
const MINE = 'aaaaaaaa-3b4e-4f5a-8b9c-000000000007';
const THEIRS = 'bbbbbbbb-3b4e-4f5a-8b9c-000000000009';
const MADE_ONE = 'cccccccc-3b4e-4f5a-8b9c-00000000000c';
const MADE_TWO = 'dddddddd-3b4e-4f5a-8b9c-00000000000d';
const P_LIB = '1793aaaa-0000-4000-8000-000000000001';
const P_RULE = '1793bbbb-0000-4000-8000-000000000002';
const STATE_PUBLISHED = '1793cccc-0000-4000-8000-000000000003';
const EXCLUDED_ASSET = '1793dddd-0000-4000-8000-000000000004';

const state = vi.hoisted(() => ({
  calls: [] as string[],
  deleted: [] as string[],
  confirms: [] as string[],
  posts: [] as { path: string; body: unknown }[],
  puts: [] as { path: string; body: unknown }[],
  previewState: 'active' as 'active' | 'suspended',
}));

const share = (id: string, grantor: number, policyIds?: string[]) => ({
  id,
  grantor_user_ref: grantor,
  object_kind: 'post',
  object_id: id,
  peer_id: '11111111-2222-4333-8444-555555555555',
  target_user_url: null,
  scope: 'view',
  notes: '',
  granted_activity_id: '99999999-2222-4333-8444-555555555555',
  granted_at: '2026-11-20T10:00:00Z',
  created_at: '2026-11-20T10:00:00Z',
  updated_at: '2026-11-20T10:00:00Z',
  allow_original: false,
  allow_access_copies: false,
  policy_made: policyIds !== undefined,
  ...(policyIds ? { policy_ids: policyIds } : {}),
});

const policy = (id: string, over: Record<string, unknown> = {}) => ({
  id,
  peer_id: '11111111-2222-4333-8444-555555555555',
  level: 'library',
  team_id: null,
  includes: [],
  excludes: [],
  scope: 'view',
  expires_at: null,
  allow_original: false,
  allow_access_copies: false,
  created_by_user_ref: 1,
  created_at: '2026-12-25T10:00:00Z',
  state: 'active',
  suspended_reason: null,
  peer_held: false,
  peer_held_reason: null,
  exclusion_count: 1,
  ...over,
});

vi.mock('$stores/site.svelte', () => ({ site: { name: 'Test' } }));

vi.mock('$api/client', () => {
  const ok = (data: unknown, status = 200) => ({ data, error: undefined, response: { status } });
  return {
    api: {
      GET: vi.fn(async (path: string, opts?: { params?: { path?: Record<string, string> } }) => {
        state.calls.push(`GET ${path}`);
        switch (path) {
          case '/admin/federation/peers':
            return ok({
              items: [
                {
                  id: PEER,
                  instance_url: 'https://peer.example',
                  display_name: 'Peer one',
                  enabled: true,
                  status: 'connected',
                  trust_tier: 'auto-sync',
                },
              ],
            });
          case '/admin/federation/shares':
            return ok({
              items: [share(MINE, 7), share(THEIRS, 9), share(MADE_ONE, 1, [P_LIB]), share(MADE_TWO, 1, [P_LIB, P_RULE])],
            });
          case '/admin/federation/policies':
            return ok({
              items: [
                policy(P_LIB, { expires_at: '2027-03-01T12:34:56.789Z' }),
                policy(P_RULE, {
                  level: 'rule',
                  includes: [{ kind: 'workflow_state', state_ids: [STATE_PUBLISHED] }],
                  exclusion_count: 0,
                }),
              ],
            });
          case '/admin/federation/policies/{id}/exclusions':
            return ok({
              items:
                opts?.params?.path?.id === P_LIB
                  ? [
                      {
                        policy_id: P_LIB,
                        object_kind: 'asset',
                        object_id: EXCLUDED_ASSET,
                        created_by_user_ref: 1,
                        created_at: '2026-12-25T11:00:00Z',
                        from_share_id: MADE_ONE,
                      },
                    ]
                  : [],
            });
          case '/admin/federation/policies/{id}/shares':
            return ok({ items: [] });
          case '/assets/{id}':
            return ok({ id: opts?.params?.path?.id, title: 'Excluded harbour study' });
          case '/fields':
            return ok([]);
          case '/asset_types':
            return ok([{ ref: 1, name: 'Photo' }]);
          case '/teams':
            return ok({ items: [] });
          case '/users/{ref}':
            return ok({ ref: Number(opts?.params?.path?.ref), username: 'grantor-one', display_name: 'Grantor One' });
          case '/workflow/states':
            return ok([
              { id: STATE_PUBLISHED, domain: 'asset:1', code: 'published', label: 'Published', is_terminal: false },
            ]);
        }
        return { data: undefined, error: { error: 'unexpected' }, response: { status: 500 } };
      }),
      POST: vi.fn(async (path: string, opts: { body: Record<string, unknown> }) => {
        state.calls.push(`POST ${path}`);
        state.posts.push({ path, body: opts.body });
        if (path === '/admin/federation/policies/preview') {
          return ok({
            state: state.previewState,
            suspended_reason: state.previewState === 'suspended' ? 'peer_not_auto_sync' : null,
            peer_held: false,
            peer_held_reason: null,
            assets: { count: 1824, manual_share_count: 3, items: [{ id: EXCLUDED_ASSET, title: 'First covered asset', manual_share: false }] },
            posts: { count: 224, manual_share_count: 0, items: [] },
          });
        }
        if (path === '/admin/federation/policies') {
          return ok(policy('1793eeee-0000-4000-8000-000000000005', opts.body), 201);
        }
        return { data: undefined, error: { error: 'unexpected' }, response: { status: 500 } };
      }),
      PUT: vi.fn(async (path: string, opts: { body: Record<string, unknown> }) => {
        state.calls.push(`PUT ${path}`);
        state.puts.push({ path, body: opts.body });
        return ok(policy(P_LIB, opts.body));
      }),
      DELETE: vi.fn(async (path: string, opts: { params: { path: Record<string, string> } }) => {
        state.calls.push(`DELETE ${path}`);
        state.deleted.push(opts.params.path.id);
        return { data: undefined, error: undefined, response: { status: 204 } };
      }),
    },
  };
});

import SharesPage from './+page.svelte';

beforeEach(() => {
  state.calls = [];
  state.deleted = [];
  state.confirms = [];
  state.posts = [];
  state.puts = [];
  state.previewState = 'active';
  auth.capsStatus = 'resolved';
  auth.user = { ref: 7, username: 'viewer' } as AuthUser;
  vi.stubGlobal('confirm', (msg: string) => {
    state.confirms.push(msg);
    return true;
  });
});

afterEach(() => {
  auth.caps = [];
  auth.user = null;
  vi.unstubAllGlobals();
});

// Svelte's select binding reads the `:checked` option, which happy-dom does
// not match for <option>; it then takes the first enabled option (see
// shares-page.test.ts). So every other option is disabled for the change,
// as a user's pick, and enabled again after it.
async function pick(select: HTMLElement, value: string): Promise<void> {
  const options = [...(select as HTMLSelectElement).querySelectorAll('option')];
  for (const o of options) o.disabled = o.value !== value;
  (select as HTMLSelectElement).value = value;
  await fireEvent.change(select);
  for (const o of options) o.disabled = false;
}

type Rows = Record<'mine' | 'theirs' | 'madeOne' | 'madeTwo', HTMLElement>;

// Load shares through the by-object filter, as shares-page.test.ts does
// (the mocked list answers every row whatever the filter says).
async function loadRows(): Promise<Rows> {
  render(SharesPage);
  // "{name} ({url})", the catalogue's peer_option, in each peer select (#1817).
  await waitFor(() => expect(screen.getAllByRole('option', { name: 'Peer one (https://peer.example)' }).length).toBeGreaterThan(0));
  await fireEvent.click(screen.getByLabelText(sh.filter_by_object));
  const idInput = document.querySelector<HTMLInputElement>('input.font-mono:not([name])')!;
  await fireEvent.input(idInput, { target: { value: MINE } });
  await fireEvent.click(screen.getByRole('button', { name: sh.load }));
  await waitFor(() => expect(screen.getAllByTestId('share-delivery-cell')).toHaveLength(4));
  await waitFor(() => expect(screen.getAllByTestId('policy-card')).toHaveLength(2));
  const rowOf = (id: string) => screen.getByText(`${id.slice(0, 8)}…`).closest('tr') as HTMLElement;
  return { mine: rowOf(MINE), theirs: rowOf(THEIRS), madeOne: rowOf(MADE_ONE), madeTwo: rowOf(MADE_TWO) };
}

function grantControlsAbsent(): void {
  expect(screen.queryByTestId('share-grant-form')).toBeNull();
  expect(screen.queryByText(sh.grant_heading)).toBeNull();
  expect(screen.queryByRole('button', { name: sh.grant_submit })).toBeNull();
  expect(screen.queryByRole('button', { name: sh.grant_lookup })).toBeNull();
  expect(screen.queryByRole('button', { name: sh.forecast_check })).toBeNull();
}

function revokes(rows: Rows): Record<keyof Rows, boolean> {
  const has = (el: HTMLElement) => within(el).queryByTestId('share-revoke') !== null;
  return { mine: has(rows.mine), theirs: has(rows.theirs), madeOne: has(rows.madeOne), madeTwo: has(rows.madeTwo) };
}

function policyWritesPresent(): boolean {
  return (
    screen.queryByTestId('policy-new') !== null ||
    screen.queryAllByTestId('policy-edit').length > 0 ||
    screen.queryAllByTestId('policy-revoke').length > 0
  );
}

async function openDetails(policyId: string): Promise<HTMLElement> {
  const card = screen.getAllByTestId('policy-card').find((c) => c.dataset.policyId === policyId)!;
  await fireEvent.click(within(card).getByTestId('policy-details'));
  await waitFor(() => expect(within(card).getByTestId('policy-exclusion-title').textContent).toBe('Excluded harbour study'));
  return card;
}

describe('/admin/federation/shares follows the viewer capabilities (#1788, #1793)', () => {
  it('federation.read only: lists shares and policies, offers no write control and no revoke on a share it did not grant', async () => {
    auth.caps = ['federation.read'];
    auth.user = { ref: 42, username: 'auditor' } as AuthUser;
    const rows = await loadRows();
    grantControlsAbsent();
    expect(revokes(rows)).toEqual({ mine: false, theirs: false, madeOne: false, madeTwo: false });
    // With nothing to revoke, the Actions column is absent, not empty.
    expect(screen.queryByRole('columnheader', { name: sh.col_actions })).toBeNull();
    // The policies are listed, with no policy write.
    expect(policyWritesPresent()).toBe(false);
    // "via policy" is shown to a reader too.
    expect(within(rows.madeOne).getByTestId('share-via-policy').textContent).toContain(sh.via_policy);
    // A policy names its creator by username, and a state by its label,
    // without the asset type its domain is named after (#1817).
    const rule = screen.getAllByTestId('policy-card').find((c) => c.getAttribute('data-policy-id') === P_RULE)!;
    await waitFor(() => expect(within(rule).getByTestId('policy-created-text').textContent).toContain('by grantor-one'));
    await waitFor(() => expect(rule.textContent).toContain('workflow state is any of Published'));
    expect(rule.textContent).not.toContain('Photo');
    // Exclusions are readable, with the object's title, and not removable.
    const card = await openDetails(P_LIB);
    expect(within(card).queryByTestId('policy-exclusion-remove')).toBeNull();
    // Only reads were sent: never the grant context, a preview or a write.
    expect(state.calls.filter((c) => !c.startsWith('GET '))).toEqual([]);
    expect(state.calls).not.toContain('GET /admin/federation/shares/grant-context');
  });

  it('federation.read only: a grantor sees Revoke on its own manual share only, and revokes that share', async () => {
    auth.caps = ['federation.read'];
    const rows = await loadRows();
    grantControlsAbsent();
    expect(revokes(rows)).toEqual({ mine: true, theirs: false, madeOne: false, madeTwo: false });
    expect(screen.getByRole('columnheader', { name: sh.col_actions })).toBeTruthy();
    await fireEvent.click(within(rows.mine).getByTestId('share-revoke'));
    await waitFor(() => expect(state.deleted).toEqual([MINE]));
  });

  it('federation.policies.admin without system.admin: manages policies and revokes policy-made shares only', async () => {
    auth.caps = ['federation.read', 'federation.policies.admin'];
    auth.user = { ref: 42, username: 'policy-manager' } as AuthUser;
    const rows = await loadRows();
    grantControlsAbsent();
    // Policy-made rows are revocable (the grantor rule does not apply);
    // manual rows it did not grant are not.
    expect(revokes(rows)).toEqual({ mine: false, theirs: false, madeOne: true, madeTwo: true });
    expect(screen.getByTestId('policy-new')).toBeTruthy();
    expect(screen.getAllByTestId('policy-edit')).toHaveLength(2);
    expect(screen.getAllByTestId('policy-revoke')).toHaveLength(2);
    const card = await openDetails(P_LIB);
    expect(within(card).getByTestId('policy-exclusion-remove')).toBeTruthy();

    // Revoking a share kept for two policies says it excludes the object
    // from every one of them.
    await fireEvent.click(within(rows.madeTwo).getByTestId('share-revoke'));
    await waitFor(() => expect(state.deleted).toEqual([MADE_TWO]));
    expect(state.confirms[0]).toContain('adds an exclusion to every policy');
    expect(state.confirms[0]).toContain('(2: ');
    expect(state.confirms[0]).toContain(P_LIB.slice(0, 8));
    expect(state.confirms[0]).toContain(P_RULE.slice(0, 8));
  });

  it('system.admin: the grant form, every revoke and every policy write', async () => {
    auth.caps = ['system.admin'];
    const rows = await loadRows();
    expect(screen.getByTestId('share-grant-form')).toBeTruthy();
    expect(screen.getByText(sh.grant_heading)).toBeTruthy();
    expect(screen.getByRole('button', { name: sh.grant_submit })).toBeTruthy();
    expect(screen.getByRole('button', { name: sh.grant_lookup })).toBeTruthy();
    expect(screen.getByRole('button', { name: sh.forecast_check })).toBeTruthy();
    expect(revokes(rows)).toEqual({ mine: true, theirs: true, madeOne: true, madeTwo: true });
    expect(screen.getByTestId('policy-new')).toBeTruthy();
    expect(screen.getAllByTestId('policy-edit')).toHaveLength(2);
    expect(screen.getAllByTestId('policy-revoke')).toHaveLength(2);
  });
});

describe('"via policy" on a policy-made share (#1793)', () => {
  it('links to its one policy, and to each policy when it is kept for two', async () => {
    auth.caps = ['federation.read'];
    const rows = await loadRows();
    const one = within(rows.madeOne).getAllByTestId('share-policy-link');
    expect(one.map((a) => a.getAttribute('href'))).toEqual([`#policy-${P_LIB}`]);
    const two = within(rows.madeTwo).getAllByTestId('share-policy-link');
    expect(two).toHaveLength(2);
    expect(two.map((a) => a.getAttribute('href'))).toEqual([`#policy-${P_LIB}`, `#policy-${P_RULE}`]);
    expect(two[0].textContent).toContain(po.level_library);
    expect(two[1].textContent).toContain(po.level_rule);
    // A manual share says nothing about policies.
    expect(within(rows.mine).queryByTestId('share-via-policy')).toBeNull();
    // Following a link opens that policy's exclusions and shares.
    await fireEvent.click(two[1]);
    const card = screen.getAllByTestId('policy-card').find((c) => c.dataset.policyId === P_RULE)!;
    await waitFor(() => expect(within(card).getByTestId('policy-detail')).toBeTruthy());
  });
});

describe('the policy form previews before it saves (#1793)', () => {
  beforeEach(() => {
    auth.caps = ['federation.read', 'federation.policies.admin'];
    auth.user = { ref: 42, username: 'policy-manager' } as AuthUser;
  });

  async function openCreate(): Promise<HTMLElement> {
    render(SharesPage);
    await waitFor(() => expect(screen.getAllByTestId('policy-card')).toHaveLength(2));
    await fireEvent.click(screen.getByTestId('policy-new'));
    const form = await screen.findByTestId('policy-create-form');
    await waitFor(() => expect(within(form).getByRole('option', { name: 'Peer one (auto-sync)' })).toBeTruthy());
    await pick(within(form).getByTestId('policy-peer'), PEER);
    return form;
  }

  const save = (form: HTMLElement) => within(form).getByTestId('policy-save') as HTMLButtonElement;

  it('keeps Save unavailable until a preview ran for the current draft, and again after the draft changes', async () => {
    const form = await openCreate();
    expect(save(form).disabled).toBe(true);
    expect(within(form).getByTestId('policy-save-block').textContent).toBe(po.save_needs_preview);

    await fireEvent.click(within(form).getByTestId('policy-preview-run'));
    await waitFor(() => expect(save(form).disabled).toBe(false));
    // The whole-library sentence, with the preview's counts in it.
    const sentence = within(form).getByTestId('policy-preview-sentence').textContent ?? '';
    expect(sentence).toContain('whole library');
    expect(sentence).toContain('1,824 assets');
    expect(sentence).toContain('224 posts');
    expect(within(form).getByTestId('policy-preview-manual').textContent).toContain('3 assets');
    expect(within(form).getByText('First covered asset')).toBeTruthy();

    // Changing the draft invalidates the preview.
    await pick(within(form).getByRole('combobox', { name: po.scope_label }), 'comment');
    await waitFor(() => expect(save(form).disabled).toBe(true));
    expect(within(form).getByTestId('policy-preview-stale')).toBeTruthy();
    expect(within(form).queryByTestId('policy-preview-sentence')).toBeNull();

    await fireEvent.click(within(form).getByTestId('policy-preview-run'));
    await waitFor(() => expect(save(form).disabled).toBe(false));
    await fireEvent.click(save(form));
    await waitFor(() => expect(state.calls).toContain('POST /admin/federation/policies'));
    const created = state.posts.find((p) => p.path === '/admin/federation/policies')!.body as Record<string, unknown>;
    expect(created).toMatchObject({ peer_id: PEER, level: 'library', scope: 'comment', allow_original: false });
    expect(created).not.toHaveProperty('includes');
    expect(created).not.toHaveProperty('expires_at');
    // The previewed body is the body that was saved.
    const previewed = state.posts.filter((p) => p.path === '/admin/federation/policies/preview').at(-1)!.body;
    expect(previewed).toEqual(created);
  });

  it('says in words that a draft would be suspended, and does not offer Save', async () => {
    state.previewState = 'suspended';
    const form = await openCreate();
    await fireEvent.click(within(form).getByTestId('policy-preview-run'));
    await waitFor(() => expect(within(form).getByTestId('policy-preview-suspended')).toBeTruthy());
    expect(within(form).getByTestId('policy-preview-suspended').textContent).toContain(
      po.suspended_reason_peer_not_auto_sync,
    );
    expect(save(form).disabled).toBe(true);
    expect(within(form).getByTestId('policy-save-block').textContent).toBe(po.save_suspended);
  });

  it('keeps the stored expiry on an edit, and sends neither the peer, the level nor the team', async () => {
    render(SharesPage);
    await waitFor(() => expect(screen.getAllByTestId('policy-card')).toHaveLength(2));
    const card = screen.getAllByTestId('policy-card').find((c) => c.dataset.policyId === P_LIB)!;
    await fireEvent.click(within(card).getByTestId('policy-edit'));
    const form = await within(card).findByTestId('policy-edit-form');
    expect((within(form).getByTestId('policy-expires') as HTMLInputElement).value).not.toBe('');
    await pick(within(form).getByRole('combobox', { name: po.scope_label }), 'annotate');
    await fireEvent.click(within(form).getByTestId('policy-preview-run'));
    await waitFor(() => expect(save(form).disabled).toBe(false));
    // The edit's preview is create-shaped: the policy's peer and level plus the edit.
    const previewed = state.posts.at(-1)!.body as Record<string, unknown>;
    expect(previewed).toMatchObject({ peer_id: PEER, level: 'library', scope: 'annotate', expires_at: '2027-03-01T12:34:56.789Z' });
    await fireEvent.click(save(form));
    await waitFor(() => expect(state.puts).toHaveLength(1));
    const body = state.puts[0].body as Record<string, unknown>;
    expect(body.expires_at).toBe('2027-03-01T12:34:56.789Z');
    expect(body).toMatchObject({ scope: 'annotate', allow_original: false, allow_access_copies: false, excludes: [] });
    expect(body).not.toHaveProperty('peer_id');
    expect(body).not.toHaveProperty('level');
    expect(body).not.toHaveProperty('team_id');
    expect(body).not.toHaveProperty('includes');
  });

  it('removes an exclusion through its own endpoint', async () => {
    render(SharesPage);
    await waitFor(() => expect(screen.getAllByTestId('policy-card')).toHaveLength(2));
    const card = await openDetails(P_LIB);
    await fireEvent.click(within(card).getByTestId('policy-exclusion-remove'));
    await waitFor(() =>
      expect(state.calls).toContain('DELETE /admin/federation/policies/{id}/exclusions/{object_kind}/{object_id}'),
    );
    expect(state.confirms[0]).toContain('Excluded harbour study');
  });
});
