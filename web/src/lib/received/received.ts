// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// #1574 received assets: the shapes /federation/received-assets returns
// and the small formatting the two account pages share.
//
// Every name and type a sender put in its announcement is a CLAIM. Only
// a VERIFIED ORIGINAL (role original, state verified) has facts this
// instance established: its bytes were fetched and matched its `sha256`
// and `size_bytes`, and `detected_media_type` identifies them. Any other
// file (a preservation or access entry, state not_transferred) was never
// transferred: its `sha256` and `size_bytes` are the sender's claims and
// no fixity check was run on them. See [verifiedHere].

import type { components } from '$api/schema';

export type ReceivedAsset = components['schemas']['ReceivedAsset'];
export type ReceivedAssetDetail = components['schemas']['ReceivedAssetDetail'];
export type ReceivedAssetFile = components['schemas']['ReceivedAssetFile'];
/** The notice a withdrawn record answers (410) to a caller who could view it (#1575). */
export type ReceivedAssetWithdrawal = components['schemas']['ReceivedAssetWithdrawal'];
/**
 * The asset's latest received metadata (#1577, `current_metadata`): the
 * sending studio's newest snapshot and its provenance. Present only when
 * the server shows one to this caller. Its title, description and rights
 * are plain text or null; only the required statement's label and value
 * are language maps.
 */
export type ReceivedAssetCurrentMetadata = components['schemas']['ReceivedAssetCurrentMetadata'];
export type ReceivedAssetMetadataLanguageMap = components['schemas']['ReceivedAssetMetadataLanguageMap'];

/**
 * A language map's entries in a stable order (tags sorted by code unit),
 * each with every text in the order received. Nothing is dropped, merged
 * or changed, and the map is not modified.
 */
export function languageEntries(map: ReceivedAssetMetadataLanguageMap | null | undefined): [string, string[]][] {
  if (!map) return [];
  return Object.keys(map)
    .sort()
    .map((tag): [string, string[]] => [tag, map[tag] ?? []]);
}

/** Human byte size, base 1024. */
export function formatBytes(n: number): string {
  if (!Number.isFinite(n) || n < 0) return '';
  const units = ['B', 'KiB', 'MiB', 'GiB', 'TiB'];
  let v = n;
  let i = 0;
  while (v >= 1024 && i < units.length - 1) {
    v /= 1024;
    i++;
  }
  return i === 0 ? `${v} ${units[i]}` : `${v.toFixed(1)} ${units[i]}`;
}

/**
 * The sender's declared descriptive claims as label/value rows, in a
 * stable order. Objects (a description, a required statement) are shown
 * as their JSON; nothing here is interpreted or trusted.
 */
export function declaredEntries(declared: Record<string, unknown> | undefined): { key: string; value: string }[] {
  if (!declared) return [];
  return Object.keys(declared)
    .sort()
    .map((key) => {
      const v = declared[key];
      return { key, value: typeof v === 'string' ? v : JSON.stringify(v) };
    });
}

/** The original-file download URL; offered only when original_available. */
export function originalUrl(id: string): string {
  return `/api/v1/federation/received-assets/${encodeURIComponent(id)}/original`;
}

/**
 * Whether this instance itself established a file's size and SHA-256 (a
 * verified original). Anything else is shown as declared.
 */
export function verifiedHere(file: Pick<ReceivedAssetFile, 'role' | 'state'>): boolean {
  return file.role === 'original' && file.state === 'verified';
}

/**
 * The asset's custom values from its origin (#1776, `current_fields`):
 * only those the server maps onto this instance's own definitions and lets
 * this caller read now. `label` and `option_labels` are local; `code`,
 * `type` and `value` are the origin's claim as received.
 */
export type ReceivedAssetCurrentFields = components['schemas']['ReceivedAssetCurrentFields'];
export type ReceivedAssetFieldValue = components['schemas']['ReceivedAssetFieldValue'];
/** The record's two preservation sources (#1776): the origin's reports and this instance's own checks. */
export type ReceivedAssetPreservation = components['schemas']['ReceivedAssetPreservation'];
export type ReceivedAssetReportedEvent = components['schemas']['ReceivedAssetReportedEvent'];
export type ReceivedAssetCheckedFile = components['schemas']['ReceivedAssetCheckedFile'];
export type ReceivedAssetCheckedEvent = components['schemas']['ReceivedAssetCheckedEvent'];

/**
 * How one received custom value reads, from its declared type and the
 * value as received (spec v1 §19.3). Nothing is converted: a date or a
 * date-time is the received string, a number its plain decimal form
 * (`0` included), a boolean `false` stays false. A vocabulary value is its
 * codes in the value's order, each with the local label the server gave
 * (null when it gave none). A shape the type does not allow is `other`,
 * shown as its JSON text, never interpreted.
 */
export type ReceivedFieldReading =
  | { kind: 'text'; text: string }
  | { kind: 'boolean'; value: boolean }
  | { kind: 'options'; options: { code: string; label: string | null }[] }
  | { kind: 'other'; text: string };

export function readReceivedField(f: Pick<ReceivedAssetFieldValue, 'type' | 'value' | 'option_labels'>): ReceivedFieldReading {
  const v: unknown = f.value;
  const other = (): ReceivedFieldReading => ({ kind: 'other', text: v === undefined ? '' : JSON.stringify(v) });
  switch (f.type) {
    case 'text':
    case 'longtext':
    case 'date':
    case 'datetime':
      return typeof v === 'string' ? { kind: 'text', text: v } : other();
    case 'number':
      return typeof v === 'number' && Number.isFinite(v) ? { kind: 'text', text: String(v) } : other();
    case 'boolean':
      return typeof v === 'boolean' ? { kind: 'boolean', value: v } : other();
    case 'select':
    case 'multi_select':
    case 'tree': {
      const codes = typeof v === 'string' ? [v] : Array.isArray(v) && v.every((c) => typeof c === 'string') ? (v as string[]) : null;
      if (codes === null) return other();
      const labels = f.option_labels ?? [];
      return { kind: 'options', options: codes.map((code, i) => ({ code, label: typeof labels[i] === 'string' ? labels[i] : null })) };
    }
    default:
      return other();
  }
}

/** The i18n suffix for a reported or checked outcome, or null for one the contract does not name. */
export function outcomeKey(outcome: string): 'success' | 'warning' | 'failure' | null {
  return outcome === 'success' || outcome === 'warning' || outcome === 'failure' ? outcome : null;
}

/** The i18n suffix for a preservation event type, or null for a token shown as received. */
export function eventTypeKey(eventType: string): 'transfer' | 'fixity_check' | 'ingestion' | null {
  switch (eventType) {
    case 'transfer':
      return 'transfer';
    case 'fixity-check':
      return 'fixity_check';
    case 'ingestion':
      return 'ingestion';
    default:
      return null;
  }
}
