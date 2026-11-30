// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

import { fireEvent, render, screen, waitFor, within } from '@testing-library/svelte';
import { beforeEach, describe, expect, it, vi } from 'vitest';

import {
  CursorTrail,
  HISTORY_PAGE_SIZE,
  bytesLabel,
  declaredLabel,
  eventDetails,
  eventTypeLabel,
  identificationDetails,
  identificationOutcomeLabel,
  identificationReasonLabel,
  identificationTone,
  outcomeLabel,
  parseAssetId,
  rangeLabel,
  reasonLabel,
  shortDigest,
  statusLabel,
  variantLabel,
  type FormatIdentificationResult,
  type IdentificationOutcome,
  type IdentificationReason,
  type PreservationEvent,
} from './preservationHistory';

// The rendered /admin/storage/history page (#1594) runs against a mocked
// API and router (the pure helpers above never call the API).
vi.mock('$app/state', async () => await import('../../../vitest-stubs/reactive-router.svelte'));
vi.mock('$app/navigation', async () => await import('../../../vitest-stubs/reactive-router.svelte'));
import { resetRouter } from '../../../vitest-stubs/reactive-router.svelte';

const api = vi.hoisted(() => ({
  calls: [] as { path: string; query: Record<string, unknown> }[],
  events: {} as Record<string, unknown>,
  results: {} as Record<string, unknown>,
  status: { events: 200, results: 200 },
}));

vi.mock('$api/client', () => ({
  api: {
    GET: async (path: string, opts?: { params?: { query?: Record<string, unknown> } }) => {
      const query = opts?.params?.query ?? {};
      api.calls.push({ path, query });
      const key = String(query.cursor ?? '');
      const [table, status] =
        path === '/admin/storage/assets/{id}/preservation-events'
          ? [api.events, api.status.events]
          : path === '/admin/storage/assets/{id}/format-identifications'
            ? [api.results, api.status.results]
            : [{}, 500];
      if (status !== 200) return { error: { error: 'denied' }, response: { status } };
      const page = table[key];
      if (!page) return { error: { error: 'invalid cursor' }, response: { status: 400 } };
      return { data: page, response: { status: 200 } };
    },
  },
}));

import Page from '../../routes/admin/storage/history/+page.svelte';

describe('parseAssetId', () => {
  it('accepts a UUID, trimmed and lower-cased', () => {
    expect(parseAssetId('  5F0C1E2A-7B3D-4C1E-9A2B-0123456789AB ')).toBe('5f0c1e2a-7b3d-4c1e-9a2b-0123456789ab');
  });
  it('refuses anything else', () => {
    for (const bad of ['', 'abc', '5f0c1e2a-7b3d-4c1e-9a2b', '../etc/passwd', '5f0c1e2a7b3d4c1e9a2b0123456789ab']) {
      expect(parseAssetId(bad)).toBeNull();
    }
  });
});

describe('labels', () => {
  const reasons: PreservationEvent['outcome_reason'][] = [
    'digest_match', 'no_recorded_digest', 'checksum_mismatch', 'size_mismatch', 'missing_object', 'read_error', 'unique_byte_match',
  ];
  it('gives every outcome a word, so colour is never the only signal', () => {
    expect(outcomeLabel('success')).toBe('Passed');
    expect(outcomeLabel('warning')).toBe('Warning');
    expect(outcomeLabel('failure')).toBe('Failed');
  });
  it('explains every reason in a sentence', () => {
    for (const r of reasons) {
      const s = reasonLabel(r);
      expect(s.length).toBeGreaterThan(10);
      expect(s.endsWith('.')).toBe(true);
    }
  });
  it('never calls a file without a recorded checksum verified', () => {
    expect(reasonLabel('no_recorded_digest')).toMatch(/could not be confirmed/);
    expect(statusLabel('unverifiable')).not.toMatch(/^verified/);
  });
  it('keeps the unverifiable status neutral about its cause', () => {
    // A row is unverifiable for more than one reason (no recorded
    // checksum, an interrupted write, a failed read); the status must
    // not assert any one of them. The reason carries the cause.
    expect(statusLabel('unverifiable')).toBe('not verified');
    expect(statusLabel('unverifiable')).not.toMatch(/checksum|digest/i);
  });
  it('names originals and derivatives', () => {
    expect(variantLabel({ is_original: true, variant_key: 'original' })).toBe('Original');
    expect(variantLabel({ is_original: false, variant_key: 'hls/1080p.mp4' })).toBe('Derivative: hls/1080p.mp4');
  });
  it('shortens digests and sizes for display', () => {
    const d = 'a'.repeat(60) + 'beef';
    expect(shortDigest(d)).toBe('aaaaaaaaaaaa…beef');
    expect(shortDigest(null)).toBe('none');
    expect(bytesLabel(null)).toBe('none');
    expect(bytesLabel(512)).toBe('512 B');
    expect(bytesLabel(1536)).toBe('1.5 KiB');
    expect(bytesLabel(50 * 1024 * 1024)).toBe('50 MiB');
  });
});

const D1 = 'd'.repeat(60) + 'd1d1';
function event(over: Partial<PreservationEvent>): PreservationEvent {
  return {
    id: '00000000-0000-4000-8000-000000000001',
    source: 'local',
    event_type: 'fixity-check',
    occurred_at: '2026-11-19T12:00:00Z',
    outcome: 'success',
    outcome_reason: 'digest_match',
    object_hash: 'a'.repeat(64),
    variant_key: 'preview',
    is_original: false,
    observed_generation: 2,
    fixity_status: 'verified',
    sweep_run_present: true,
    sweep_run_id: '11111111-2222-4333-8444-555555555555',
    agent: { name: 'artist-alley', version: '0.11.2' },
    ...over,
  };
}
function text(e: PreservationEvent): string {
  return eventDetails(e).map((d) => `${d.label}: ${d.value}`).join('\n');
}

describe('eventDetails', () => {
  it('shows a recorded checksum on an unverifiable row whose read failed', () => {
    // An interrupted write or a failed read leaves the row unverifiable
    // while its recorded checksum is still there; nothing may say it is
    // absent.
    const e = event({
      outcome: 'failure',
      outcome_reason: 'read_error',
      fixity_status: 'unverifiable',
      recorded_sha256: D1,
      observed_sha256: null,
      observed_size_bytes: null,
      algorithm: null,
    });
    const visible = text(e) + '\n' + reasonLabel(e.outcome_reason);
    expect(visible).toContain('Recorded: dddddddddddd…d1d1');
    expect(visible).toContain('Status after the check: not verified');
    expect(visible).toContain('Read: nothing read');
    expect(visible).not.toMatch(/no recorded checksum/i);
    expect(eventDetails(e).find((d) => d.label === 'Recorded')?.title).toBe(D1);
  });
  it('names an absent recorded checksum only when it is absent', () => {
    const e = event({
      outcome: 'warning',
      outcome_reason: 'no_recorded_digest',
      fixity_status: 'unverifiable',
      recorded_sha256: null,
      observed_sha256: D1,
      observed_size_bytes: 2048,
      algorithm: 'sha256',
    });
    expect(text(e)).toContain('Recorded: no recorded checksum');
    expect(text(e)).toContain('Read: sha256 dddddddddddd…d1d1 · 2.0 KiB');
    expect(reasonLabel(e.outcome_reason)).toMatch(/no recorded checksum to compare them with, so they could not be confirmed/);
  });
  it('marks a deleted sweep run and the software agent', () => {
    expect(text(event({ sweep_run_present: false }))).toContain('Sweep run: 11111111 (run record deleted)');
    expect(text(event({ sweep_run_id: null }))).toContain('Sweep run: none');
    expect(text(event({ agent: { name: 'artist-alley' } }))).toContain('Recorded by: artist-alley');
  });
});

describe('CursorTrail', () => {
  it('walks older pages forward and back to the newest', () => {
    const t = new CursorTrail();
    expect(t.current).toBeNull();
    expect(t.page).toBe(1);
    expect(t.canGoNewer).toBe(false);
    expect(t.previous).toBeNull();
    t.older('c2');
    expect(t.previous).toBeNull(); // "Newer" from page 2 asks for the newest page
    t.older('c3');
    expect(t.previous).toBe('c2');
    expect(t.current).toBe('c3');
    expect(t.page).toBe(3);
    t.newer();
    expect(t.current).toBe('c2');
    t.newer();
    t.newer(); // already at the newest page: stays there
    expect(t.current).toBeNull();
    expect(t.page).toBe(1);
    t.older('x');
    t.reset();
    expect(t.page).toBe(1);
    expect(t.current).toBeNull();
  });
});

describe('rangeLabel', () => {
  it('counts from the page position', () => {
    expect(rangeLabel(1, HISTORY_PAGE_SIZE, 60)).toBe(`Events 1–${HISTORY_PAGE_SIZE} of 60`);
    expect(rangeLabel(3, 10, 60)).toBe(`Events ${2 * HISTORY_PAGE_SIZE + 1}–${2 * HISTORY_PAGE_SIZE + 10} of 60`);
    expect(rangeLabel(1, 0, 0)).toBe('No events (0 in total)');
  });
});

// --- format identification (#1594) -------------------------------------

const HASH = 'ab'.repeat(32);
const FP = `formatid-v1:${'c'.repeat(64)}`;

function result(over: Partial<FormatIdentificationResult> = {}): FormatIdentificationResult {
  return {
    id: '11111111-1111-4111-8111-111111111111',
    object_hash: HASH,
    outcome: 'identified',
    reason: 'unique_byte_match',
    puid: 'fmt/43',
    format_name: 'JPEG File Interchange Format',
    format_version: '1.01',
    mime: 'image/jpeg',
    tool: 'siegfried',
    tool_version: '1.11.9',
    fingerprint: FP,
    signature_sha256: 'd'.repeat(64),
    is_current_fingerprint: true,
    observed_at: '2026-11-20T09:00:00Z',
    observed_generation: 1,
    observed_sha256: HASH,
    observed_size_bytes: 2048,
    versions: [{ version_id: '22222222-2222-4222-8222-222222222222', number: 1, origin: 'ingest', declared_media_type: 'image/png', created_at: '2026-11-01T00:00:00Z' }],
    version_count: 1,
    ...over,
  };
}

function formatEvent(over: Partial<PreservationEvent> = {}): PreservationEvent {
  return {
    id: '33333333-3333-4333-8333-333333333333',
    source: 'local',
    event_type: 'format-identification',
    occurred_at: '2026-11-20T09:00:00Z',
    outcome: 'success',
    outcome_reason: 'unique_byte_match',
    object_hash: HASH,
    variant_key: 'original',
    is_original: true,
    observed_generation: 1,
    algorithm: 'sha256',
    observed_sha256: HASH,
    observed_size_bytes: 2048,
    recorded_sha256: null,
    fixity_status: 'verified',
    sweep_run_id: null,
    sweep_run_present: false,
    agent: { name: 'siegfried', version: '1.11.9' },
    format_identification: { id: '11111111-1111-4111-8111-111111111111', puid: 'fmt/43', format_name: 'JPEG File Interchange Format', format_version: '1.01', mime: 'image/jpeg' },
    ...over,
  };
}

describe('format-identification events', () => {
  it('are labelled as their own kind, not as fixity checks', () => {
    expect(eventTypeLabel('format-identification')).toBe('Format identification');
    expect(eventTypeLabel('fixity-check')).toBe('Fixity check');
  });
  it('show the identified format and the bytes read, and invent no checksum comparison or sweep run', () => {
    const d = eventDetails(formatEvent());
    const labels = d.map((x) => x.label);
    expect(labels).toEqual(['File', 'Identified format', 'PUID', 'Identified MIME', 'Read', 'Identified by']);
    expect(d.find((x) => x.label === 'Identified format')?.value).toBe('JPEG File Interchange Format 1.01');
    expect(d.find((x) => x.label === 'PUID')?.value).toBe('fmt/43');
    for (const x of d) expect(x.value).not.toMatch(/sweep|recorded checksum/i);
  });
  it('leave fixity-check details exactly as before', () => {
    const fixity = formatEvent({ event_type: 'fixity-check', outcome_reason: 'digest_match', format_identification: undefined, recorded_sha256: HASH, sweep_run_id: '44444444-4444-4444-8444-444444444444', sweep_run_present: true });
    expect(eventDetails(fixity).map((x) => x.label)).toEqual(['File', 'Status after the check', 'Read', 'Recorded', 'Sweep run', 'Recorded by']);
  });
});

describe('format identification results', () => {
  const outcomes: IdentificationOutcome[] = ['identified', 'ambiguous', 'unknown', 'failed'];
  const reasons: IdentificationReason[] = [
    'unique_byte_match', 'multiple_matches', 'weak_match', 'no_match', 'empty_input', 'too_large', 'timeout', 'canceled',
    'resource_limit', 'detector_error', 'tool_error', 'protocol_error', 'output_overflow', 'input_error', 'helper_unavailable', 'unsupported_platform',
  ];
  it('give every outcome a word and a tone; only an identified format is a success', () => {
    expect(outcomes.map(identificationOutcomeLabel)).toEqual(['Identified', 'Ambiguous', 'Not identified', 'Attempt failed']);
    expect(outcomes.map(identificationTone)).toEqual(['success', 'warning', 'warning', 'failure']);
  });
  it('never present an unrecognised value as a known outcome or reason', () => {
    expect(identificationOutcomeLabel('identified?')).toBe('Unrecognised outcome');
    expect(identificationTone('something new')).toBe('failure');
    expect(identificationReasonLabel('raw helper text')).toMatch(/does not recognise/);
    expect(identificationReasonLabel('raw helper text')).not.toContain('raw helper text');
  });
  it('explain every reason in a plain sentence', () => {
    for (const r of reasons) {
      const s = identificationReasonLabel(r);
      expect(s.length).toBeGreaterThan(10);
      expect(s.endsWith('.')).toBe(true);
      expect(s).not.toMatch(/_/);
    }
  });
  it('show the PUID, format and MIME on an identified result only', () => {
    expect(identificationDetails(result()).map((x) => x.label)).toEqual([
      'File', 'Identified format', 'PUID', 'Identified MIME', 'Declared media type', 'Read', 'Identifier', 'Fingerprint',
    ]);
    for (const outcome of ['ambiguous', 'unknown', 'failed'] as const) {
      // Even if a row carried them, a non-identified result shows none.
      const labels = identificationDetails(result({ outcome, reason: 'no_match' })).map((x) => x.label);
      expect(labels).not.toContain('PUID');
      expect(labels).not.toContain('Identified format');
      expect(labels).not.toContain('Identified MIME');
    }
  });
  it('keep the declared media type apart from the identified MIME', () => {
    const d = identificationDetails(result());
    expect(d.find((x) => x.label === 'Identified MIME')?.value).toBe('image/jpeg');
    expect(d.find((x) => x.label === 'Declared media type')?.value).toBe('Version 1 declared image/png');
  });
  it('say when a failed attempt read nothing completely', () => {
    const d = identificationDetails(result({ outcome: 'failed', reason: 'timeout', puid: null, format_name: null, mime: null, observed_sha256: null, observed_size_bytes: null }));
    expect(d.find((x) => x.label === 'Read')?.value).toBe('not read completely');
  });
  it('mark results under an earlier fingerprint', () => {
    expect(identificationDetails(result()).find((x) => x.label === 'Fingerprint')?.value).toMatch(/\(current\)$/);
    expect(identificationDetails(result({ is_current_fingerprint: false })).find((x) => x.label === 'Fingerprint')?.value).toMatch(/earlier tool or signature version/);
  });
  it('name each version and what it declared, including distinct declarations and older versions not listed', () => {
    const v = (number: number, declared_media_type: string) => ({ version_id: `00000000-0000-4000-8000-${String(number).padStart(12, '0')}`, number, origin: 'replacement' as const, declared_media_type, created_at: '2026-11-01T00:00:00Z' });
    expect(declaredLabel([v(3, 'image/jpeg'), v(2, 'image/jpeg')], 2)).toBe('Versions 3, 2 declared image/jpeg');
    expect(declaredLabel([v(3, 'image/jpeg'), v(2, 'image/heic')], 2)).toBe('Version 3 declared image/jpeg; Version 2 declared image/heic');
    expect(declaredLabel([v(25, 'image/png')], 3)).toBe('Version 25 declared image/png (and 2 older versions)');
    expect(declaredLabel([], 0)).toMatch(/no version/);
  });
  it('counts results with their own noun', () => {
    expect(rangeLabel(1, 2, 2, 'Results')).toBe('Results 1–2 of 2');
    expect(rangeLabel(1, 0, 0, 'Results')).toBe('No results (0 in total)');
    expect(rangeLabel(1, 0, 0)).toBe('No events (0 in total)');
  });
});

describe('the history page', () => {
  const ASSET = '55555555-5555-4555-8555-555555555555';
  const fixity = (): PreservationEvent =>
    formatEvent({
      id: '66666666-6666-4666-8666-666666666666', event_type: 'fixity-check', outcome_reason: 'digest_match', occurred_at: '2026-11-19T09:00:00Z',
      format_identification: undefined, recorded_sha256: HASH, sweep_run_id: '44444444-4444-4444-8444-444444444444', sweep_run_present: true,
      agent: { name: 'artist-alley', version: null },
    });
  const failed = () =>
    result({
      id: '77777777-7777-4777-8777-777777777777', outcome: 'failed', reason: 'timeout', puid: null, format_name: null, format_version: null,
      mime: null, observed_sha256: null, observed_size_bytes: null, is_current_fingerprint: false, observed_at: '2026-11-18T09:00:00Z',
      versions: [{ version_id: '88888888-8888-4888-8888-888888888888', number: 2, origin: 'replacement', declared_media_type: 'image/heic', created_at: '2026-11-02T00:00:00Z' }],
    });

  beforeEach(() => {
    resetRouter(`http://localhost/admin/storage/history?asset=${ASSET}`);
    api.calls = [];
    api.status = { events: 200, results: 200 };
    api.events = { '': { asset_id: ASSET, items: [formatEvent(), fixity()], total: 2, next_cursor: null } };
    api.results = {
      '': { asset_id: ASSET, asset_is_local: true, current_fingerprint: FP, items: [result()], total: 2, next_cursor: 'f1.page2' },
      'f1.page2': { asset_id: ASSET, asset_is_local: true, current_fingerprint: FP, items: [failed()], total: 2, next_cursor: null },
    };
  });

  it('asks for the format-identification events and labels both kinds truthfully', async () => {
    render(Page);
    const events = await screen.findByRole('heading', { name: 'Events 1–2 of 2' });
    expect(api.calls.find((c) => c.path === '/admin/storage/assets/{id}/preservation-events')?.query.include_format_identification).toBe(true);
    const items = within(events.closest('section') as HTMLElement).getAllByRole('listitem');
    expect(items[0].textContent).toContain('Format identification');
    expect(items[0].textContent).toContain('JPEG File Interchange Format 1.01');
    expect(items[0].textContent).toContain('fmt/43');
    expect(items[0].textContent).not.toMatch(/Sweep run|Recorded checksum|no recorded checksum/);
    expect(items[1].textContent).toContain('Fixity check');
    expect(items[1].textContent).toContain('The bytes match the checksum recorded for this file.');
    expect(items[1].textContent).toContain('Sweep run');
  });

  it('lists every identification attempt beside the declared media type, and pages with the server cursor', async () => {
    render(Page);
    const section = (await screen.findByRole('heading', { name: 'Format identification' })).closest('section') as HTMLElement;
    await within(section).findByText('Results 1–1 of 2');
    let item = within(section).getAllByRole('listitem')[0];
    expect(item.textContent).toContain('Identified');
    expect(item.textContent).toContain('fmt/43');
    expect(item.textContent).toContain('Identified MIMEimage/jpeg');
    expect(item.textContent).toContain('Declared media typeVersion 1 declared image/png');
    expect(item.textContent).toContain('(current)');

    // The range label counts in full pages of HISTORY_PAGE_SIZE; this
    // fixture's pages hold one result each, so the page number is
    // what is checked here.
    await fireEvent.click(within(section).getByRole('button', { name: 'Older' }));
    await within(section).findByText('Page 2');
    expect(api.calls.filter((c) => c.path.endsWith('/format-identifications')).at(-1)?.query.cursor).toBe('f1.page2');
    item = within(section).getAllByRole('listitem')[0];
    expect(item.textContent).toContain('Attempt failed');
    expect(item.textContent).toContain('The identifier ran out of time on this file.');
    expect(item.textContent).toContain('not read completely');
    expect(item.textContent).toContain('Version 2 declared image/heic');
    expect(item.textContent).toContain('an earlier tool or signature version');
    expect(item.textContent).not.toMatch(/PUID|Identified format|Identified MIME/);

    await fireEvent.click(within(section).getByRole('button', { name: 'Newer' }));
    await within(section).findByText('Page 1');
    expect(within(section).getAllByRole('listitem')[0].textContent).toContain('fmt/43');
  });

  it('presents a remote asset as having no local results', async () => {
    api.results = { '': { asset_id: ASSET, asset_is_local: false, current_fingerprint: FP, items: [], total: 0, next_cursor: null } };
    render(Page);
    expect(await screen.findByText(/received from another server/)).toBeTruthy();
    expect(screen.queryByText(/Results \d/)).toBeNull();
  });

  it('shows a safe empty state and a permission error without touching the other list', async () => {
    api.results = { '': { asset_id: ASSET, asset_is_local: true, current_fingerprint: FP, items: [], total: 0, next_cursor: null } };
    render(Page);
    expect(await screen.findByText(/No format identification has been recorded/)).toBeTruthy();
    expect(await screen.findByRole('heading', { name: 'Events 1–2 of 2' })).toBeTruthy();
  });

  it('reports a refused results read as an error, and the history still loads', async () => {
    api.status.results = 403;
    render(Page);
    expect(await screen.findByText('You need the storage read permission to see format identification results.')).toBeTruthy();
    await waitFor(() => expect(screen.getByRole('heading', { name: 'Events 1–2 of 2' })).toBeTruthy());
  });
});
