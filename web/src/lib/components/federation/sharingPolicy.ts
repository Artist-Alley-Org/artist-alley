// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// Sharing policies in the web UI (#1793, ADR 0111): the draft a person
// edits, and the request bodies built from it. Kept out of the components
// so the rules that decide what is sent can be tested on their own.
//
// The rules this module holds:
//
//   - The preview takes the create body (FederationSharePolicyCreate).
//     There is no preview for an edit, so an edit's preview is a
//     create-shaped body built from the policy (its peer, level and team,
//     which cannot be edited) plus the edit.
//   - Update replaces as a whole (FederationSharePolicyUpdate): scope and
//     both byte flags are required, and an omitted `expires_at` means NO
//     expiry. An edit form that did not send the current expiry would
//     clear it, so `updateBody` sends the policy's own stored instant
//     whenever the expiry input still shows it.
//   - `includes` and `excludes` are replaced when sent. A rule always
//     sends its includes; the other levels never send includes (they take
//     none) and always send their excludes, which is how a removed exclude
//     criterion is removed.
//   - `draftKey` names a draft exactly as it would be previewed, so a
//     preview is current only while the draft still has that key.

import type { components } from '$api/schema';

type Schemas = components['schemas'];

export type SharePolicy = Schemas['FederationSharePolicy'];
export type PolicyPreview = Schemas['FederationSharePolicyPreview'];
export type PolicyCriterion = Schemas['FederationSharePolicyCriterion'];
export type PolicyCreateBody = Schemas['FederationSharePolicyCreate'];
export type PolicyUpdateBody = Schemas['FederationSharePolicyUpdate'];
export type PolicyExclusion = Schemas['FederationSharePolicyExclusion'];
export type PolicyShare = Schemas['FederationSharePolicyShare'];

export type PolicyLevel = SharePolicy['level'];
export type ShareScope = SharePolicy['scope'];

/** The member of a field-value criterion a field's type uses (AssetFieldValueWrite). */
export type ValueMember = 'value_texts' | 'value_nums' | 'value_dates' | 'value_options' | 'value_refs';

export const VALUE_MEMBERS: readonly ValueMember[] = [
  'value_texts',
  'value_nums',
  'value_dates',
  'value_options',
  'value_refs',
];

/** An asset field a field-value criterion can name. */
export interface FieldChoice {
  id: string;
  code: string;
  label: string;
  type: string;
  options?: { values?: unknown[] } | null;
}

/** A workflow state a state criterion can name. */
export interface StateChoice {
  id: string;
  domain: string;
  code: string;
  label: string;
  is_terminal: boolean;
}

/**
 * How a state is named in a criterion (#1817). A state of any asset
 * domain matches an asset of any type (ADR 0111, amendment of 2026-12-25
 * for #1813), so the name of the asset type a domain is named after is
 * never shown: it read as if the rule matched that type only. A state is
 * named by its label (or its code). The domain (`asset:2`) is added only
 * when another listed state of another domain has the same name, so two
 * different states never read the same.
 */
export function stateName(s: StateChoice, all: StateChoice[]): { label: string; domain: string | null } {
  const label = s.label || s.code;
  const twin = all.some((o) => o.id !== s.id && o.domain !== s.domain && (o.label || o.code) === label);
  return { label, domain: twin ? s.domain : null };
}

/** One criterion as the form edits it: values as text, one per entry. */
export interface CriterionDraft {
  kind: 'field_value' | 'workflow_state';
  field_id: string;
  member: ValueMember;
  values: string[];
  state_ids: string[];
}

export interface PolicyDraft {
  peer_id: string;
  level: PolicyLevel;
  team_id: string;
  includes: CriterionDraft[];
  excludes: CriterionDraft[];
  scope: ShareScope;
  /** The expiry input's value, `YYYY-MM-DDTHH:mm` local time, or ''. */
  expires: string;
  allow_original: boolean;
  allow_access_copies: boolean;
}

/** A stored expiry and the input value that shows it, for an edit. */
export interface KeptExpiry {
  iso: string;
  local: string;
}

/** The member a field of this type stores its values in. */
export function memberForFieldType(type: string | undefined | null): ValueMember {
  switch (type) {
    case 'number':
    case 'boolean':
      return 'value_nums';
    case 'date':
    case 'datetime':
      return 'value_dates';
    case 'multi_select':
      return 'value_options';
    case 'reference':
      return 'value_refs';
    default:
      return 'value_texts';
  }
}

export function emptyDraft(peerId = ''): PolicyDraft {
  return {
    peer_id: peerId,
    level: 'library',
    team_id: '',
    includes: [],
    excludes: [],
    scope: 'view',
    expires: '',
    allow_original: false,
    allow_access_copies: false,
  };
}

export function emptyCriterion(kind: CriterionDraft['kind'] = 'field_value'): CriterionDraft {
  return { kind, field_id: '', member: 'value_texts', values: [], state_ids: [] };
}

/** `YYYY-MM-DDTHH:mm` in local time, the shape a datetime-local input shows. */
export function toLocalInput(iso: string | null | undefined): string {
  if (!iso) return '';
  const d = new Date(iso);
  if (Number.isNaN(d.getTime())) return '';
  const pad = (n: number) => String(n).padStart(2, '0');
  return `${d.getFullYear()}-${pad(d.getMonth() + 1)}-${pad(d.getDate())}T${pad(d.getHours())}:${pad(d.getMinutes())}`;
}

/** The stored expiry of a policy, kept for its edit form. */
export function keptExpiry(p: Pick<SharePolicy, 'expires_at'>): KeptExpiry | null {
  if (!p.expires_at) return null;
  return { iso: p.expires_at, local: toLocalInput(p.expires_at) };
}

/**
 * The expiry to send: none for an empty input; the policy's own stored
 * instant while the input still shows it (a minute-precision input cannot
 * hold it exactly, and re-sending a rounded value would move it); else the
 * input's instant.
 */
export function expiryToSend(expires: string, kept: KeptExpiry | null): string | undefined {
  if (!expires) return undefined;
  if (kept && expires === kept.local) return kept.iso;
  const d = new Date(expires);
  if (Number.isNaN(d.getTime())) return undefined;
  return d.toISOString();
}

function criterionFromWire(c: PolicyCriterion): CriterionDraft {
  if (c.kind === 'workflow_state') {
    return { kind: 'workflow_state', field_id: '', member: 'value_texts', values: [], state_ids: [...(c.state_ids ?? [])] };
  }
  let member: ValueMember = 'value_texts';
  let values: string[] = [];
  for (const m of VALUE_MEMBERS) {
    const v = c[m];
    if (Array.isArray(v) && v.length > 0) {
      member = m;
      values = v.map((x) => String(x));
      break;
    }
  }
  return { kind: 'field_value', field_id: c.field_id ?? '', member, values, state_ids: [] };
}

/** A draft that starts as the stored policy, for its edit form. */
export function draftFromPolicy(p: SharePolicy): PolicyDraft {
  return {
    peer_id: p.peer_id,
    level: p.level,
    team_id: p.team_id ?? '',
    includes: (p.includes ?? []).map(criterionFromWire),
    excludes: (p.excludes ?? []).map(criterionFromWire),
    scope: p.scope,
    expires: toLocalInput(p.expires_at),
    allow_original: p.allow_original,
    allow_access_copies: p.allow_access_copies,
  };
}

function dateValue(v: string): string {
  // A bare date is that day at midnight UTC; anything else is sent as typed.
  return /^\d{4}-\d{2}-\d{2}$/.test(v) ? `${v}T00:00:00Z` : v;
}

function numValue(v: string): number {
  const s = v.trim().toLowerCase();
  if (s === 'true' || s === 'yes') return 1;
  if (s === 'false' || s === 'no') return 0;
  return Number(s);
}

/** One criterion as the API takes it. */
export function criterionToWire(c: CriterionDraft): PolicyCriterion {
  if (c.kind === 'workflow_state') {
    return { kind: 'workflow_state', state_ids: [...c.state_ids] };
  }
  const values = c.values.map((v) => v.trim()).filter((v) => v !== '');
  const out: PolicyCriterion = { kind: 'field_value', field_id: c.field_id || null };
  switch (c.member) {
    case 'value_nums':
      out.value_nums = values.map(numValue);
      break;
    case 'value_dates':
      out.value_dates = values.map(dateValue);
      break;
    case 'value_options':
      out.value_options = values;
      break;
    case 'value_refs':
      out.value_refs = values;
      break;
    default:
      out.value_texts = values;
  }
  return out;
}

/** The body a create, and a preview, takes for this draft. */
export function createBody(d: PolicyDraft): PolicyCreateBody {
  const body: PolicyCreateBody = {
    peer_id: d.peer_id,
    level: d.level,
    scope: d.scope,
    allow_original: d.allow_original,
    allow_access_copies: d.allow_access_copies,
    excludes: d.excludes.map(criterionToWire),
  };
  if (d.level === 'team') body.team_id = d.team_id;
  if (d.level === 'rule') body.includes = d.includes.map(criterionToWire);
  const exp = expiryToSend(d.expires, null);
  if (exp) body.expires_at = exp;
  return body;
}

/**
 * The preview body. For a new draft, the create body. For an edit, the
 * same shape built from the stored policy's peer, level and team (not
 * editable) plus the edit, with the kept expiry.
 */
export function previewBody(d: PolicyDraft, editing: SharePolicy | null = null, kept: KeptExpiry | null = null): PolicyCreateBody {
  if (!editing) return createBody(d);
  const body = createBody({ ...d, peer_id: editing.peer_id, level: editing.level, team_id: editing.team_id ?? '' });
  const exp = expiryToSend(d.expires, kept);
  if (exp) body.expires_at = exp;
  else delete body.expires_at;
  return body;
}

/** The update body for an edit of `editing`: replace-as-a-whole. */
export function updateBody(d: PolicyDraft, editing: SharePolicy, kept: KeptExpiry | null): PolicyUpdateBody {
  const body: PolicyUpdateBody = {
    scope: d.scope,
    allow_original: d.allow_original,
    allow_access_copies: d.allow_access_copies,
    excludes: d.excludes.map(criterionToWire),
  };
  if (editing.level === 'rule') body.includes = d.includes.map(criterionToWire);
  const exp = expiryToSend(d.expires, kept);
  if (exp) body.expires_at = exp;
  return body;
}

/** The identity of a draft as it would be previewed. */
export function draftKey(d: PolicyDraft, editing: SharePolicy | null = null, kept: KeptExpiry | null = null): string {
  return JSON.stringify(previewBody(d, editing, kept));
}

/**
 * Why a draft cannot be saved yet, or '' when it can. The server refuses a
 * create or an edit unless the peer is enabled, connected, not blocked, at
 * auto-sync and holds share-lifecycle-1: a preview that says the policy
 * would be suspended or the peer held names exactly that, so Save is not
 * offered for a request that would be refused.
 */
export type SaveBlock = '' | 'no_preview' | 'stale_preview' | 'suspended' | 'held';

export function saveBlock(preview: PolicyPreview | null, previewKey: string, currentKey: string): SaveBlock {
  if (!preview) return 'no_preview';
  if (previewKey !== currentKey) return 'stale_preview';
  if (preview.peer_held) return 'held';
  if (preview.state !== 'active') return 'suspended';
  return '';
}

/** Whether a draft is complete enough to preview, or the reason it is not. */
export type DraftProblem = '' | 'need_peer' | 'need_team' | 'need_include' | 'incomplete_criterion';

export function draftProblem(d: PolicyDraft): DraftProblem {
  if (!d.peer_id) return 'need_peer';
  if (d.level === 'team' && !d.team_id) return 'need_team';
  if (d.level === 'rule' && d.includes.length === 0) return 'need_include';
  const crit = d.level === 'rule' ? [...d.includes, ...d.excludes] : d.excludes;
  for (const c of crit) {
    if (c.kind === 'workflow_state' && c.state_ids.length === 0) return 'incomplete_criterion';
    if (c.kind === 'field_value' && (!c.field_id || c.values.every((v) => v.trim() === ''))) return 'incomplete_criterion';
  }
  return '';
}

/** The policies a share is kept for, in a stable order. */
export function sharePolicyIds(s: { policy_made?: boolean; policy_ids?: string[] | null }): string[] {
  if (!s.policy_made) return [];
  return [...(s.policy_ids ?? [])];
}
