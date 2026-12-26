// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// #1793: the request bodies a sharing policy draft becomes. What must hold
// (FederationSharePolicyCreate / FederationSharePolicyUpdate, ADR 0111
// sections 10 and 17):
//   - an edit sends the policy's own stored expiry while the input still
//     shows it, a new one when it changed, and none when it was cleared
//     (Update replaces as a whole: an omitted expiry means no expiry);
//   - an edit never sends the peer, the level or the team;
//   - a rule sends its includes, other levels never do;
//   - the preview of an edit is the create body built from the policy;
//   - a field-value criterion's values go in the member its field uses;
//   - Save is unavailable without a current preview, and for a draft that
//     would be suspended or whose peer is held.

import { describe, expect, it } from 'vitest';
import {
  createBody,
  criterionToWire,
  draftFromPolicy,
  draftKey,
  draftProblem,
  emptyDraft,
  keptExpiry,
  memberForFieldType,
  previewBody,
  saveBlock,
  stateName,
  updateBody,
  type PolicyPreview,
  type SharePolicy,
} from './sharingPolicy';

const PEER = '11111111-2222-4333-8444-555555555555';
const STORED = '2027-03-01T12:34:56.789Z';

function policy(over: Partial<SharePolicy> = {}): SharePolicy {
  return {
    id: '1793aaaa-0000-4000-8000-000000000001',
    peer_id: PEER,
    level: 'rule',
    team_id: null,
    includes: [{ kind: 'workflow_state', state_ids: ['s1'] }],
    excludes: [{ kind: 'field_value', field_id: 'f1', value_texts: ['a', 'b'] }],
    scope: 'view',
    expires_at: STORED,
    allow_original: true,
    allow_access_copies: false,
    created_by_user_ref: 1,
    created_at: '2026-12-25T10:00:00Z',
    state: 'active',
    peer_held: false,
    exclusion_count: 0,
    ...over,
  };
}

function preview(over: Partial<PolicyPreview> = {}): PolicyPreview {
  return {
    state: 'active',
    peer_held: false,
    assets: { count: 1, manual_share_count: 0, items: [] },
    posts: { count: 0, manual_share_count: 0, items: [] },
    ...over,
  };
}

describe('an edit replaces the policy as a whole (#1793)', () => {
  it('keeps the stored expiry, to the millisecond, while the input still shows it', () => {
    const p = policy();
    const d = draftFromPolicy(p);
    d.scope = 'comment';
    const body = updateBody(d, p, keptExpiry(p));
    expect(body.expires_at).toBe(STORED);
    expect(body).toEqual({
      scope: 'comment',
      allow_original: true,
      allow_access_copies: false,
      includes: [{ kind: 'workflow_state', state_ids: ['s1'] }],
      excludes: [{ kind: 'field_value', field_id: 'f1', value_texts: ['a', 'b'] }],
      expires_at: STORED,
    });
  });

  it('sends a changed expiry, and none once it is cleared', () => {
    const p = policy();
    const d = draftFromPolicy(p);
    d.expires = '2027-06-01T09:00';
    expect(updateBody(d, p, keptExpiry(p)).expires_at).toBe(new Date('2027-06-01T09:00').toISOString());
    d.expires = '';
    expect(updateBody(d, p, keptExpiry(p))).not.toHaveProperty('expires_at');
  });

  it('never sends the peer, the level or the team, and sends includes only for a rule', () => {
    const team = policy({ level: 'team', team_id: '22222222-2222-4333-8444-555555555555', includes: [] });
    const body = updateBody(draftFromPolicy(team), team, keptExpiry(team));
    expect(body).not.toHaveProperty('peer_id');
    expect(body).not.toHaveProperty('level');
    expect(body).not.toHaveProperty('team_id');
    expect(body).not.toHaveProperty('includes');
    expect(body.excludes).toHaveLength(1);
  });

  it('previews an edit as the create body built from the policy plus the edit', () => {
    const p = policy();
    const d = draftFromPolicy(p);
    d.peer_id = 'someone-else';
    d.allow_original = false;
    const body = previewBody(d, p, keptExpiry(p));
    expect(body).toMatchObject({ peer_id: PEER, level: 'rule', allow_original: false, expires_at: STORED });
    expect(body.includes).toEqual(p.includes);
  });
});

describe('a new draft', () => {
  it('sends no includes and no team for a library policy, and no expiry when none is set', () => {
    const d = emptyDraft(PEER);
    d.includes = [{ kind: 'workflow_state', field_id: '', member: 'value_texts', values: [], state_ids: ['s'] }];
    expect(createBody(d)).toEqual({
      peer_id: PEER,
      level: 'library',
      scope: 'view',
      allow_original: false,
      allow_access_copies: false,
      excludes: [],
    });
    expect(draftProblem(d)).toBe('');
  });

  it('needs a peer, a team for a team policy, and an include for a rule', () => {
    expect(draftProblem(emptyDraft(''))).toBe('need_peer');
    expect(draftProblem({ ...emptyDraft(PEER), level: 'team' })).toBe('need_team');
    expect(draftProblem({ ...emptyDraft(PEER), level: 'rule' })).toBe('need_include');
  });

  it('puts each field value in the member its field type uses', () => {
    const c = (member: ReturnType<typeof memberForFieldType>, values: string[]) =>
      criterionToWire({ kind: 'field_value', field_id: 'f', member, values, state_ids: [] });
    expect(c(memberForFieldType('number'), ['2', ' 3.5 '])).toEqual({ kind: 'field_value', field_id: 'f', value_nums: [2, 3.5] });
    expect(c(memberForFieldType('boolean'), ['1', '0'])).toEqual({ kind: 'field_value', field_id: 'f', value_nums: [1, 0] });
    expect(c(memberForFieldType('date'), ['2026-01-02'])).toEqual({
      kind: 'field_value',
      field_id: 'f',
      value_dates: ['2026-01-02T00:00:00Z'],
    });
    expect(c(memberForFieldType('multi_select'), ['x', ''])).toEqual({ kind: 'field_value', field_id: 'f', value_options: ['x'] });
    expect(c(memberForFieldType('reference'), ['r'])).toEqual({ kind: 'field_value', field_id: 'f', value_refs: ['r'] });
    expect(c(memberForFieldType('select'), ['s'])).toEqual({ kind: 'field_value', field_id: 'f', value_texts: ['s'] });
  });
});

describe('the preview gate', () => {
  it('is closed without a preview, with a preview of another draft, and for a suspended or held draft', () => {
    const d = emptyDraft(PEER);
    const key = draftKey(d);
    expect(saveBlock(null, '', key)).toBe('no_preview');
    expect(saveBlock(preview(), key, key)).toBe('');
    const changed = { ...d, scope: 'remix' as const };
    expect(draftKey(changed)).not.toBe(key);
    expect(saveBlock(preview(), key, draftKey(changed))).toBe('stale_preview');
    expect(saveBlock(preview({ state: 'suspended', suspended_reason: 'peer_not_auto_sync' }), key, key)).toBe('suspended');
    expect(saveBlock(preview({ peer_held: true, peer_held_reason: 'peer_disabled' }), key, key)).toBe('held');
  });
});

describe('a state is named without an asset type (#1817)', () => {
  const st = (id: string, domain: string, code: string, label: string) => ({ id, domain, code, label, is_terminal: false });
  const archived = st('s1', 'asset:1', 'archived', 'Archived');
  const draft = st('s2', 'asset:1', 'draft', 'Draft');
  it('is its label alone when no state of another domain shares it', () => {
    expect(stateName(archived, [archived, draft])).toEqual({ label: 'Archived', domain: null });
    expect(stateName(st('s3', 'asset:1', 'wip', ''), [archived])).toEqual({ label: 'wip', domain: null });
  });
  it('adds the domain only when a state of another domain has the same name', () => {
    const twin = st('s4', 'asset:2', 'archived', 'Archived');
    expect(stateName(archived, [archived, draft, twin])).toEqual({ label: 'Archived', domain: 'asset:1' });
    expect(stateName(twin, [archived, draft, twin])).toEqual({ label: 'Archived', domain: 'asset:2' });
    expect(stateName(draft, [archived, draft, twin])).toEqual({ label: 'Draft', domain: null });
  });
});
