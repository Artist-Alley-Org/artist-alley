// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// Peer field mappings, their review and the outgoing opt-in (#1776,
// ADR 0110 §1 to §3 and §5): the shapes, the reads and the request bodies
// the operator pages share.
//
// The server decides everything. A mapping approval names, in `expected`,
// the exact decision the operator saw as current for the peer and the code
// (none, the active approval it replaces, or the revoked approval after
// which they approve again), so a page must read that decision first and
// send exactly it. readDecisions reads a peer's whole chain of decisions
// and says when it could not read all of it; a page never guesses a
// current decision from part of a chain.
//
// The approve body is built once and then frozen, as the schema import's
// apply body is (schemaExchange.ts): a retry after an answer that never
// arrived must send the same bytes, and the server answers a repeat with
// the approval it recorded (`replayed`). postText is the import's own.

import { api } from '$api/client';
import type { components } from '$api/schema';
import type { ExportField } from '$lib/admin/schemaExchange';

export type MappingApproval = components['schemas']['FieldMappingApproval'];
export type MappingApprovalResult = components['schemas']['FieldMappingApprovalResult'];
export type MappingRefusal = components['schemas']['FieldMappingRefusal'];
export type MappingExpectation = components['schemas']['FieldMappingExpectation'];
export type FieldClaims = components['schemas']['ReceivedAssetFieldClaims'];
export type FieldClaim = components['schemas']['ReceivedAssetFieldClaim'];
export type FieldSharing = components['schemas']['FieldValueSharing'];
export type FieldSharingResult = components['schemas']['FieldValueSharingResult'];
export type FieldSharingRefusal = components['schemas']['FieldValueSharingRefusal'];
export type ReceiptRecord = components['schemas']['FieldSchemaImportReceiptRecord'];

export const MAPPING_ENDPOINTS = {
  approve: '/api/v1/fields/federation-mappings',
  revoke: (approvalId: string) => `/api/v1/fields/federation-mappings/${encodeURIComponent(approvalId)}/revoke`,
} as const;

// Pages of 100; a peer's chain is read whole or not at all.
const DECISION_PAGE = 100;
export const MAX_DECISION_PAGES = 50;

/** Every decision for one code, newest first, and the current one (the one nothing follows). */
export type CodeDecisions = { code: string; decisions: MappingApproval[]; current: MappingApproval | null };

export type DecisionRead =
  | { kind: 'ok'; byCode: Map<string, CodeDecisions> }
  // The peer is not stored (404).
  | { kind: 'no_peer' }
  // The chain is longer than the bound: nothing is decided from part of it.
  | { kind: 'incomplete' }
  | { kind: 'failed'; status: number | null };

/**
 * Read every decision recorded for `peerId` (state=all), grouped by code.
 * `stillWanted` is asked after every page: when it says no, the read stops
 * and answers null, so a late page never writes for an earlier choice.
 */
export async function readDecisions(peerId: string, stillWanted: () => boolean): Promise<DecisionRead | null> {
  const all: MappingApproval[] = [];
  let cursor: string | null = null;
  for (let page = 0; page < MAX_DECISION_PAGES; page++) {
    const query: { peer_id: string; state: 'all'; limit: number; cursor?: string } = { peer_id: peerId, state: 'all', limit: DECISION_PAGE };
    if (cursor) query.cursor = cursor;
    let r;
    try {
      r = await api.GET('/fields/federation-mappings', { params: { query } });
    } catch {
      return stillWanted() ? { kind: 'failed', status: null } : null;
    }
    if (!stillWanted()) return null;
    const status = r.response?.status ?? null;
    if (status === 404) return { kind: 'no_peer' };
    if (status !== 200 || !r.data) return { kind: 'failed', status };
    all.push(...r.data.items);
    cursor = r.data.next_cursor ?? null;
    if (cursor === null) return { kind: 'ok', byCode: groupDecisions(all) };
  }
  return { kind: 'incomplete' };
}

/** Group decisions by code; the current one is the one whose successor is null. */
export function groupDecisions(items: MappingApproval[]): Map<string, CodeDecisions> {
  const byCode = new Map<string, CodeDecisions>();
  for (const a of items) {
    let g = byCode.get(a.code);
    if (!g) {
      g = { code: a.code, decisions: [], current: null };
      byCode.set(a.code, g);
    }
    g.decisions.push(a);
  }
  for (const g of byCode.values()) {
    const heads = g.decisions.filter((a) => a.successor_id === null);
    // One chain has exactly one head; anything else is not a state to act on.
    g.current = heads.length === 1 ? heads[0] : null;
  }
  return byCode;
}

/**
 * The `expected` an approval for this code must send, from the code's
 * decisions: none when nothing was decided, else exactly the current one.
 * Null when the chain has decisions but no single current one, or the
 * current one is `replaced` (never a current state): nothing is sent then.
 */
export function expectationOf(g: CodeDecisions | undefined): MappingExpectation | null {
  if (!g || g.decisions.length === 0) return { state: 'none', approval_id: null };
  const c = g.current;
  if (!c) return null;
  if (c.state === 'active' || c.state === 'revoked') return { state: c.state, approval_id: c.approval_id };
  return null;
}

/** The approve request, built once. Every member is the reviewed one, unchanged. */
export function buildApproveBody(peerId: string, receiptId: string, code: string, source: ExportField, expected: MappingExpectation): string {
  return JSON.stringify({ peer_id: peerId, receipt_id: receiptId, code, source, expected });
}

/** The reasons a mapping request names (FieldMappingRefusal.reason). */
const MAPPING_REASONS = new Set([
  'request_invalid', 'peer_not_found', 'receipt_item_not_found', 'approval_not_found', 'approval_changed',
  'source_invalid', 'receipt_not_adopted', 'digest_mismatch', 'incompatible',
]);

/** The i18n key for a mapping refusal reason; the reason code is always shown beside it. */
export function mappingReasonKey(reason: string): string {
  return MAPPING_REASONS.has(reason) ? `admin.fields.mappings.reason.${reason}` : 'admin.fields.mappings.reason.other';
}

// The verdicts of ADR 0110 §2 (and `option_unmapped`), by whose finding
// they are: the origin's claim, the approval, or this instance's own
// definition. Anything else is shown as received.
const ORIGIN_VERDICTS = new Set(['source_invalid', 'type_not_interoperable', 'source_contradiction', 'option_unmapped']);
const APPROVAL_VERDICTS = new Set(['not_approved', 'approval_invalid', 'approval_conflict', 'approval_stale']);
const LOCAL_VERDICTS = new Set([
  'local_missing', 'local_retired', 'local_mirrored', 'local_unreadable', 'type_mismatch', 'subject_mismatch',
  'option_mismatch', 'pattern_mismatch',
]);

export type VerdictSide = 'compatible' | 'origin' | 'approval' | 'local' | 'unknown';

export function verdictSide(verdict: string): VerdictSide {
  if (verdict === 'compatible') return 'compatible';
  if (ORIGIN_VERDICTS.has(verdict)) return 'origin';
  if (APPROVAL_VERDICTS.has(verdict)) return 'approval';
  if (LOCAL_VERDICTS.has(verdict)) return 'local';
  return 'unknown';
}

/** The i18n key explaining a verdict, or null for one this page does not know. */
export function verdictKey(verdict: string): string | null {
  return verdictSide(verdict) === 'unknown' ? null : `admin.fields.claims.verdict.${verdict}`;
}

/** The i18n key for a sharing refusal's unsupported reason, or null for one this page does not know. */
export function unsupportedKey(reason: string | null | undefined): string | null {
  switch (reason) {
    case 'type_not_carried':
    case 'not_asset_field':
    case 'mirrored':
    case 'code_too_long':
    case 'definition_unreadable':
      return `admin.field_detail.sharing.unsupported.${reason}`;
    default:
      return null;
  }
}

/** A lower-case UUID, as every mapping route requires. */
export function isLowerUuid(s: string): boolean {
  return /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/.test(s);
}

/** The peers a system administrator may choose from; any other operator types a peer id. */
export type PeerChoice = { id: string; label: string; url: string; status: string; enabled: boolean };

export async function readPeers(): Promise<PeerChoice[] | null> {
  try {
    const r = await api.GET('/admin/federation/peers', { params: { query: { limit: 500 } } });
    if (r.response?.status !== 200 || !r.data) return null;
    return r.data.items.map((p) => ({
      id: p.id,
      label: p.display_name || p.instance_url,
      url: p.instance_url,
      status: p.status,
      enabled: p.enabled,
    }));
  } catch {
    return null;
  }
}
