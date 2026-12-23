// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// Pure helpers for the operator's preservation-history view (#1598,
// /admin/storage/history): fixity checks, and format identification
// (#1594). Kept out of the component so the wording and the paging
// rules are unit-tested, not just rendered.

import type { components } from '$api/schema';

export type PreservationEvent = components['schemas']['PreservationEvent'];
export type PreservationEventPage = components['schemas']['PreservationEventPage'];
export type FormatIdentificationResult = components['schemas']['FormatIdentificationResult'];
export type FormatIdentificationHistoryPage = components['schemas']['FormatIdentificationHistoryPage'];
export type FormatIdentificationVersion = components['schemas']['FormatIdentificationVersion'];

/** The closed vocabularies of a result's outcome and reason. The API
 *  sends them as strings; anything else is shown as unrecognised, never
 *  as a known outcome. */
export type IdentificationOutcome = 'identified' | 'ambiguous' | 'unknown' | 'failed';
export type IdentificationReason =
  | 'unique_byte_match'
  | 'multiple_matches'
  | 'weak_match'
  | 'no_match'
  | 'empty_input'
  | 'too_large'
  | 'timeout'
  | 'canceled'
  | 'resource_limit'
  | 'detector_error'
  | 'tool_error'
  | 'protocol_error'
  | 'output_overflow'
  | 'input_error'
  | 'helper_unavailable'
  | 'unsupported_platform';

/** Events per page. The API allows up to 200; a page this size stays
 *  readable and keeps the rendered list bounded. */
export const HISTORY_PAGE_SIZE = 25;

const UUID_RE = /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/i;

/** The asset id an operator typed or pasted, normalised, or null when
 *  it is not a UUID. Surrounding whitespace is forgiven. */
export function parseAssetId(input: string): string | null {
  const s = input.trim().toLowerCase();
  return UUID_RE.test(s) ? s : null;
}

export type OutcomeTone = 'success' | 'warning' | 'failure';

/** The visible outcome word. Colour is never the only signal: the word
 *  and an icon travel with it. */
export function outcomeLabel(outcome: PreservationEvent['outcome']): string {
  switch (outcome) {
    case 'success':
      return 'Passed';
    case 'warning':
      return 'Warning';
    case 'failure':
      return 'Failed';
  }
}

/** What the reason means, in plain words. */
export function reasonLabel(reason: PreservationEvent['outcome_reason']): string {
  switch (reason) {
    case 'digest_match':
      return 'The bytes match the checksum recorded for this file.';
    case 'no_recorded_digest':
      return 'The bytes were read and hashed, but this file has no recorded checksum to compare them with, so they could not be confirmed.';
    case 'checksum_mismatch':
      return 'The bytes do not match the checksum this file should have.';
    case 'size_mismatch':
      return 'The file is not the size it should be.';
    case 'missing_object':
      return 'The file is missing from storage.';
    case 'read_error':
      return 'Storage could not deliver the file, so it was not checked.';
    case 'unique_byte_match':
      return "Exactly one format's byte signature matched the stored file, so its format was identified.";
  }
}

/** What kind of event it is. A format identification is not a fixity
 *  check: it compares no checksum and no sweep made it. */
export function eventTypeLabel(type: PreservationEvent['event_type']): string {
  switch (type) {
    case 'fixity-check':
      return 'Fixity check';
    case 'format-identification':
      return 'Format identification';
  }
}

/** "Original" or "Derivative: <variant>". */
export function variantLabel(e: Pick<PreservationEvent, 'is_original' | 'variant_key'>): string {
  return e.is_original ? 'Original' : `Derivative: ${e.variant_key}`;
}

/** The row's fixity status after the check, in plain words. Neutral
 *  about WHY a row is unverifiable (no recorded checksum, an interrupted
 *  write, a failed read): the event's reason says that, not the status. */
export function statusLabel(status: PreservationEvent['fixity_status']): string {
  switch (status) {
    case 'verified':
      return 'verified';
    case 'unverifiable':
      return 'not verified';
    case 'mismatch':
      return 'does not match';
    case 'missing':
      return 'missing';
  }
}

/** A digest shortened for display; the full value goes in a title. */
export function shortDigest(d: string | null | undefined): string {
  if (!d) return 'none';
  return d.length > 16 ? `${d.slice(0, 12)}…${d.slice(-4)}` : d;
}

export function bytesLabel(n: number | null | undefined): string {
  if (n == null) return 'none';
  if (n < 1024) return `${n} B`;
  const units = ['KiB', 'MiB', 'GiB', 'TiB'];
  let v = n / 1024;
  let i = 0;
  while (v >= 1024 && i < units.length - 1) {
    v /= 1024;
    i++;
  }
  return `${v.toFixed(v < 10 ? 1 : 0)} ${units[i]}`;
}

/** One labelled detail of an event, as the page renders it. */
export type EventDetail = { label: string; value: string; title?: string; mono?: boolean };

/** The details shown under an event, in order. Each says only what the
 *  event records: an absent recorded checksum is named as absent, a
 *  present one is shown, whatever the row's status. */
export function eventDetails(e: PreservationEvent): EventDetail[] {
  if (e.event_type === 'format-identification') return formatEventDetails(e);
  const run = e.sweep_run_id
    ? `${e.sweep_run_id.slice(0, 8)}${e.sweep_run_present ? '' : ' (run record deleted)'}`
    : 'none';
  return [
    { label: 'File', value: shortDigest(e.object_hash), title: e.object_hash, mono: true },
    { label: 'Status after the check', value: statusLabel(e.fixity_status) },
    {
      label: 'Read',
      value: e.observed_sha256
        ? `${e.algorithm ?? 'sha256'} ${shortDigest(e.observed_sha256)} · ${bytesLabel(e.observed_size_bytes)}`
        : 'nothing read',
      title: e.observed_sha256 ?? undefined,
      mono: true,
    },
    {
      label: 'Recorded',
      value: e.recorded_sha256 ? shortDigest(e.recorded_sha256) : 'no recorded checksum',
      title: e.recorded_sha256 ?? undefined,
      mono: true,
    },
    { label: 'Sweep run', value: run, title: e.sweep_run_id ?? undefined },
    { label: 'Recorded by', value: e.agent.version ? `${e.agent.name} ${e.agent.version}` : e.agent.name },
  ];
}

/** A format-identification event's details: the identified format and
 *  the bytes read. No "recorded checksum" or "sweep run" row, because
 *  the event has neither. */
function formatEventDetails(e: PreservationEvent): EventDetail[] {
  const fi = e.format_identification ?? null;
  const details: EventDetail[] = [
    { label: 'File', value: shortDigest(e.object_hash), title: e.object_hash, mono: true },
    { label: 'Identified format', value: fi ? formatNameLabel(fi.format_name, fi.format_version) : 'not recorded' },
  ];
  if (fi) {
    details.push({ label: 'PUID', value: fi.puid, mono: true });
    details.push({ label: 'Identified MIME', value: fi.mime || 'none for this format', mono: !!fi.mime });
  }
  details.push({
    label: 'Read',
    value: e.observed_sha256
      ? `${e.algorithm ?? 'sha256'} ${shortDigest(e.observed_sha256)} · ${bytesLabel(e.observed_size_bytes)}`
      : 'nothing read',
    title: e.observed_sha256 ?? undefined,
    mono: true,
  });
  details.push({ label: 'Identified by', value: e.agent.version ? `${e.agent.name} ${e.agent.version}` : e.agent.name });
  return details;
}

function formatNameLabel(name: string, version: string | null | undefined): string {
  return version ? `${name} ${version}` : name;
}

// --- format identification results (#1594) -----------------------------

/** The visible outcome word of an identification attempt. */
export function identificationOutcomeLabel(outcome: IdentificationOutcome | string): string {
  switch (outcome) {
    case 'identified':
      return 'Identified';
    case 'ambiguous':
      return 'Ambiguous';
    case 'unknown':
      return 'Not identified';
    case 'failed':
      return 'Attempt failed';
    default:
      return 'Unrecognised outcome';
  }
}

/** The tone an attempt's outcome is shown in: only an identified format
 *  is a success; anything else is an attempt that did not identify one. */
export function identificationTone(outcome: IdentificationOutcome | string): OutcomeTone {
  switch (outcome) {
    case 'identified':
      return 'success';
    case 'ambiguous':
    case 'unknown':
      return 'warning';
    default:
      return 'failure';
  }
}

/** What an attempt's reason means, in plain words. Never the helper's
 *  or the backend's own text (the API carries none). */
export function identificationReasonLabel(reason: IdentificationReason | string): string {
  switch (reason) {
    case 'unique_byte_match':
      return "Exactly one format's byte signature matched the stored file.";
    case 'multiple_matches':
      return 'Several formats matched the stored file equally well, so none was chosen.';
    case 'weak_match':
      return 'Only a weak match (such as the file name extension) was found, which is not enough to identify the format.';
    case 'no_match':
      return 'No known format matched the stored file.';
    case 'empty_input':
      return 'The stored file is empty, so it has no format to identify.';
    case 'too_large':
      return 'The file is larger than the identifier reads, so it was not identified.';
    case 'timeout':
      return 'The identifier ran out of time on this file.';
    case 'canceled':
      return 'The attempt was stopped before it finished.';
    case 'resource_limit':
      return 'The identifier reached its memory or processing limit on this file.';
    case 'detector_error':
      return 'The identifier could not process this file.';
    case 'tool_error':
      return 'The identification tool failed while running.';
    case 'protocol_error':
      return 'The identification tool returned an answer the server could not read.';
    case 'output_overflow':
      return 'The identification tool produced more output than the server accepts.';
    case 'input_error':
      return 'The server could not hand the file to the identifier.';
    case 'helper_unavailable':
      return 'The identification tool was not available on the server.';
    case 'unsupported_platform':
      return 'Format identification is not supported on this server.';
    default:
      return 'The server recorded a reason this page does not recognise.';
  }
}

/** "Version 2 declared image/heic", or one entry per media type when the
 *  versions sharing this original declared different ones. The declared
 *  type is what was claimed when the file was stored; it is never the
 *  identified format. */
export function declaredLabel(versions: FormatIdentificationVersion[], count: number): string {
  if (versions.length === 0) return 'no version of this asset has this file as its original';
  const byType = new Map<string, number[]>();
  for (const v of versions) byType.set(v.declared_media_type, [...(byType.get(v.declared_media_type) ?? []), v.number]);
  const parts = [...byType.entries()].map(([type, numbers]) =>
    `${numbers.length === 1 ? 'Version' : 'Versions'} ${numbers.join(', ')} declared ${type}`,
  );
  const more = count > versions.length ? ` (and ${count - versions.length} older version${count - versions.length === 1 ? '' : 's'})` : '';
  return parts.join('; ') + more;
}

/** The details shown under one identification result, in order. The
 *  identified format, its PUID and MIME appear only on an identified
 *  result; the declared media type is always listed separately. */
export function identificationDetails(r: FormatIdentificationResult): EventDetail[] {
  const details: EventDetail[] = [{ label: 'File', value: shortDigest(r.object_hash), title: r.object_hash, mono: true }];
  if (r.outcome === 'identified' && r.format_name) {
    details.push({ label: 'Identified format', value: formatNameLabel(r.format_name, r.format_version) });
    if (r.puid) details.push({ label: 'PUID', value: r.puid, mono: true });
    details.push({ label: 'Identified MIME', value: r.mime || 'none for this format', mono: !!r.mime });
  }
  details.push({ label: 'Declared media type', value: declaredLabel(r.versions, r.version_count) });
  details.push({
    label: 'Read',
    value: r.observed_sha256
      ? `sha256 ${shortDigest(r.observed_sha256)} · ${bytesLabel(r.observed_size_bytes)}`
      : 'not read completely',
    title: r.observed_sha256 ?? undefined,
    mono: true,
  });
  details.push({ label: 'Identifier', value: `${r.tool} ${r.tool_version}` });
  details.push({
    label: 'Fingerprint',
    value: `${shortDigest(r.fingerprint)}${r.is_current_fingerprint ? ' (current)' : ' (an earlier tool or signature version)'}`,
    title: r.fingerprint,
    mono: true,
  });
  return details;
}

/**
 * Keyset paging only moves forward (older), so "Newer" is a stack of
 * the cursors that opened each page. Page 1 has no cursor. The page
 * changes the trail only after the page it asked for has loaded, so a
 * failed request leaves the trail, the page number and the rendered
 * page in agreement.
 */
export class CursorTrail {
  private trail: (string | null)[] = [null];

  /** The cursor that opened the current page (null for the newest). */
  get current(): string | null {
    return this.trail[this.trail.length - 1];
  }

  /** 1-based page number. */
  get page(): number {
    return this.trail.length;
  }

  get canGoNewer(): boolean {
    return this.trail.length > 1;
  }

  /** The cursor that opened the page before this one (null for the
   *  newest), i.e. what "Newer" will request. */
  get previous(): string | null {
    return this.trail.length > 1 ? this.trail[this.trail.length - 2] : null;
  }

  older(next: string): void {
    this.trail.push(next);
  }

  newer(): void {
    if (this.trail.length > 1) this.trail.pop();
  }

  reset(): void {
    this.trail = [null];
  }
}

/** "Events 26–50 of 120", for the page header. `noun` names what is
 *  counted ("Results" for identification results). */
export function rangeLabel(page: number, shown: number, total: number, noun = 'Events'): string {
  if (total === 0 || shown === 0) return `No ${noun.toLowerCase()} (${total} in total)`;
  const first = (page - 1) * HISTORY_PAGE_SIZE + 1;
  return `${noun} ${first}–${first + shown - 1} of ${total}`;
}
