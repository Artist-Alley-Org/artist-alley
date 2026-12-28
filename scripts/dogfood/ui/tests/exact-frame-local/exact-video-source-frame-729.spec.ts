// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// #729 (prerequisite for #1836): exact original-video frame decode.
//
// web/src/lib/components/viewers/sourceFrameDecoder.ts decodes one frame
// of an original video by its source frame ordinal and proves it is that
// frame. A UI time value cannot prove that (seeking an HTMLMediaElement to
// a frame's midpoint showed the wrong frame 1 time in 12), so this spec
// proves it with PIXELS.
//
// Fixture. Generated here with FFmpeg into a temp directory, never
// committed: 144 grey 160x96 frames at 24 fps, each carrying its own
// ordinal as 8 black/white bars at fixed x positions, plus a band of
// deterministic noise so the file is large enough for partial reads to be
// measurable. H.264 High, 3 B-frames, GOP 48 (keyframes at frames 0, 48
// and 96: three fragments), fragmented MP4, a nonzero first presentation
// timestamp (the B-frame delay). FFprobe's
// presentation-order frame list is the independent reference for the
// timing document and for every frame's time.
//
// Serving. The fixture is served at the module's expected path,
// /api/v1/assets/{id}/file, by a browser route that implements single
// byte ranges with a strong ETag, records every request and the bytes it
// actually put on the wire, and can misbehave on demand (200, a wrong
// Content-Range, a replaced ETag). Pixels are read back inside the page;
// only small numbers cross to the test.
//
// Browsers. The cases run in Playwright's Chromium (required) and, when it
// is installed, in Google Chrome as an optional cross-check; the WebCodecs
// support each reports is logged.
//
// LOCAL OPT-IN ONLY. This file is outside tests/standalone on purpose: it
// imports a Vite source module, needs a secure context for WebCodecs and
// FFmpeg on the machine, none of which the embedded-build CI suite has.
// Run it from scripts/dogfood/ui with its own config:
//   STUDIO_A_HOST=http://localhost:5200 npx playwright test -c playwright.exact-frame-local.config.ts
//
// Lifecycle and budget cases replace the Mediabunny module (its Vite
// dependency URL) with a tiny browser-only stub that counts Input
// construction and disposal and issues reads on demand, so the races are
// driven deterministically by held requests, never by sleeps.

import { test, expect, chromium, type Page, type Route } from '@playwright/test';
import { spawnSync } from 'node:child_process';
import { createHash } from 'node:crypto';
import { mkdtempSync, readFileSync, rmSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { ADMIN_STATE_PATH } from '../../helpers/auth';

test.use({ storageState: ADMIN_STATE_PATH });

const MOD = '/src/lib/components/viewers/sourceFrameDecoder.ts';
const FAKE_ASSET = '00000000-0000-4000-8000-000000000729';
const W = 160, H = 96, N = 144, FPS = 24;

interface Fixture {
  bytes: Buffer;
  hash: string;
  timing: Record<string, unknown>;
  ptsSeconds: number[]; // presentation order, from ffprobe
  keyframes: number[];
}

/** Frame k carries k as 8 bars; rows 56..95 are deterministic noise. */
function rawFrames(): Buffer {
  const buf = Buffer.alloc(W * H * N);
  let seed = 0x729;
  const rnd = () => ((seed = (seed * 1103515245 + 12345) >>> 0) >>> 16) & 255;
  for (let k = 0; k < N; k++) {
    const f = buf.subarray(k * W * H, (k + 1) * W * H);
    f.fill(128);
    for (let b = 0; b < 8; b++) {
      const on = (k >> (7 - b)) & 1;
      for (let y = 8; y < 40; y++) for (let x = 8 + b * 18; x < 8 + b * 18 + 14; x++) f[y * W + x] = on ? 235 : 16;
    }
    for (let y = 56; y < H; y++) for (let x = 0; x < W; x++) f[y * W + x] = rnd();
  }
  return buf;
}

function buildFixture(dir: string): Fixture {
  const out = join(dir, 'h264.mp4');
  const enc = spawnSync('ffmpeg', [
    '-v', 'error', '-y', '-f', 'rawvideo', '-pix_fmt', 'gray', '-s', `${W}x${H}`, '-r', String(FPS), '-i', '-',
    '-c:v', 'libx264', '-pix_fmt', 'yuv420p', '-profile:v', 'high', '-bf', '3', '-g', '48', '-keyint_min', '48',
    '-sc_threshold', '0', '-crf', '20', '-movflags', 'frag_keyframe+empty_moov+default_base_moof', out,
  ], { input: rawFrames() });
  if (enc.status !== 0) throw new Error(`ffmpeg: ${enc.stderr}`);
  const probe = spawnSync('ffprobe', [
    '-v', 'error', '-select_streams', 'v:0',
    '-show_entries', 'stream=codec_name,time_base,r_frame_rate:frame=pts,key_frame', '-of', 'json', out,
  ]);
  if (probe.status !== 0) throw new Error(`ffprobe: ${probe.stderr}`);
  const j = JSON.parse(probe.stdout.toString());
  const [tbNum, tbDen] = String(j.streams[0].time_base).split('/').map(Number);
  const [rNum, rDen] = String(j.streams[0].r_frame_rate).split('/').map(Number);
  const pts: number[] = j.frames.map((f: { pts: number }) => f.pts);
  const keyframes = j.frames.map((f: { key_frame: number }, i: number) => (f.key_frame ? i : -1)).filter((i: number) => i >= 0);
  const bytes = readFileSync(out);
  const hash = createHash('sha256').update(bytes).digest('hex');
  return {
    bytes,
    hash,
    ptsSeconds: pts.map((p) => (p * tbNum) / tbDen),
    keyframes,
    timing: {
      version: 1, source_file_hash: hash, basis: 'original', provenance: 'source_frame_pts',
      frame_rate: { num: rNum, den: rDen }, frame_count: pts.length,
      time_base: { num: tbNum, den: tbDen }, first_pts: pts[0],
    },
  };
}

type Mode =
  | 'ok' | 'status200' | 'badRange' | 'etagAfterOpen'
  | 'digestMissing' | 'digestMalformed' | 'digestWrong' | 'digestAfterOpen' | 'contentEncoding';

/** RFC 9530 Repr-Digest for a sha-256 hex hash, computed independently. */
const digestFor = (hexHash: string) => `sha-256=:${Buffer.from(hexHash, 'hex').toString('base64')}:`;
const OTHER_HASH = 'f'.repeat(64);
interface Served { range: string; status: number; bytes: number }

/** Holds the decoder's explicit range reads (never the <video> element's
 *  open-ended ones) while `held`, so a decode is deterministically in
 *  flight until `release()` (#1836). */
interface RangeGate { held: boolean; readonly waiting: number; wait: () => Promise<void>; release: () => void }
function rangeGate(): RangeGate {
  let waiters: Array<() => void> = [];
  const g: RangeGate = {
    held: false,
    get waiting() { return waiters.length; },
    wait: () => new Promise<void>((r) => waiters.push(r)),
    release() {
      g.held = false;
      const w = waiters;
      waiters = [];
      w.forEach((r) => r());
    },
  };
  return g;
}

/** An observing single-range server for the fixture at the expected path. */
async function serve(page: Page, fx: Fixture, mode: { value: Mode }, gate?: RangeGate) {
  const log: Served[] = [];
  const etag = `"${fx.hash.slice(0, 16)}"`;
  await page.route((u) => u.pathname === `/api/v1/assets/${FAKE_ASSET}/file`, async (route: Route) => {
    const req = route.request();
    const range = req.headers()['range'] ?? '';
    // Explicit ranges (the decoder) and open-ended ones (the <video> element).
    const m = /^bytes=(\d+)-(\d*)$/.exec(range);
    const total = fx.bytes.length;
    if (mode.value === 'status200' || !m) {
      log.push({ range, status: 200, bytes: total });
      return route.fulfill({ status: 200, headers: { 'Content-Type': 'video/mp4', ETag: etag, 'Accept-Ranges': 'bytes' }, body: fx.bytes });
    }
    if (gate?.held && m[2] !== '') await gate.wait();
    const start = Number(m[1]);
    const end = m[2] === '' ? total - 1 : Math.min(Number(m[2]), total - 1);
    const body = fx.bytes.subarray(start, end + 1);
    const tag = mode.value === 'etagAfterOpen' && log.length > 0 ? `"replaced-${fx.hash.slice(0, 8)}"` : etag;
    const cr = mode.value === 'badRange' ? `bytes ${start + 1}-${end}/${total}` : `bytes ${start}-${end}/${total}`;
    // Source identity: the digest of the WHOLE original on every 206.
    const digest =
      mode.value === 'digestMissing' ? null
      : mode.value === 'digestMalformed' ? 'sha-256=:not base64:'
      : mode.value === 'digestWrong' ? digestFor(OTHER_HASH)
      : mode.value === 'digestAfterOpen' && log.length > 0 ? digestFor(OTHER_HASH) // same ETag and size
      : digestFor(fx.hash);
    const headers: Record<string, string> = {
      'Content-Type': 'video/mp4', ETag: tag, 'Accept-Ranges': 'bytes', 'Content-Range': cr, 'Content-Length': String(body.length),
    };
    if (digest !== null) headers['Repr-Digest'] = digest;
    if (mode.value === 'contentEncoding') headers['Content-Encoding'] = 'gzip';
    log.push({ range, status: 206, bytes: body.length });
    // A held read can outlive its page.
    return route.fulfill({ status: 206, headers, body }).catch(() => undefined);
  });
  return log;
}

/** The one expected Vite development hiccup: a cold dependency import
 *  that Vite invalidates (it re-optimises and reloads the page). */
const VITE_COLD_IMPORT = /Execution context was destroyed|Outdated Optimize Dep|dynamically imported module|Failed to fetch/i;

/** Run `fn`, retrying (at most twice) only for a Vite cold-import invalidation. */
async function viteRetry<T>(page: Page, fn: () => Promise<T>, failed?: (r: T) => string | null): Promise<T> {
  for (let attempt = 0; ; attempt++) {
    try {
      const r = await fn();
      const why = failed?.(r) ?? null;
      if (why && VITE_COLD_IMPORT.test(why) && attempt < 2) {
        await page.reload();
        continue;
      }
      return r;
    } catch (e) {
      if (attempt < 2 && VITE_COLD_IMPORT.test(String(e))) {
        await page.waitForLoadState('load');
        continue;
      }
      throw e;
    }
  }
}

/** Load the module in the app's origin (no fixed wait). */
async function loadModule(page: Page) {
  await page.goto('/');
  await viteRetry(page, () => page.evaluate((m) => import(/* @vite-ignore */ m).then(() => true), MOD));
}

/** In the page: open a decoder, run `ops`, read the painted ordinal of each. */
async function runInPage(page: Page, args: {
  timing: unknown; hash: string; ops: Array<{ ordinal: unknown; abortBefore?: boolean }>;
  concurrent?: boolean; maxBytes?: number; disposeAfterMs?: number;
}) {
  return viteRetry(page, () => runInPageOnce(page, args), (r) => (r.open === 'unsupported' ? r.message ?? '' : null));
}

async function runInPageOnce(page: Page, args: {
  timing: unknown; hash: string; ops: Array<{ ordinal: unknown; abortBefore?: boolean }>;
  concurrent?: boolean; maxBytes?: number; disposeAfterMs?: number;
}): Promise<{ open: string; message?: string; results: Array<{ asked: unknown; painted?: number; timestamp?: number; reason?: string }>; stats: { requests: number; bytes: number } | null; finalPainted?: number }> {
  return page.evaluate(async ({ mod, asset, a }) => {
    const m = await import(/* @vite-ignore */ mod);
    const canvas = new OffscreenCanvas(160, 96);
    const ctx = canvas.getContext('2d', { willReadFrequently: true })!;
    const read = () => {
      const px = ctx.getImageData(0, 0, 160, 96).data;
      let v = 0;
      for (let b = 0; b < 8; b++) v = (v << 1) | (px[(24 * 160 + 8 + b * 18 + 7) * 4] > 128 ? 1 : 0);
      return v;
    };
    // White reads as 255, which no frame carries: "nothing was painted".
    const blank = () => { ctx.fillStyle = 'rgb(255,255,255)'; ctx.fillRect(0, 0, 160, 96); };
    const reasonOf = (e: unknown) => (e && typeof e === 'object' && 'reason' in e ? String((e as { reason: unknown }).reason) : `error: ${String(e)}`);
    let dec;
    try {
      dec = await m.openSourceFrameDecoder({ assetId: asset, expectedFileHash: a.hash, timing: a.timing, maxBytes: a.maxBytes });
    } catch (e) {
      return { open: reasonOf(e), message: e instanceof Error ? e.message : String(e), results: [], stats: null };
    }
    const results: Array<{ asked: unknown; painted?: number; timestamp?: number; reason?: string }> = [];
    blank();
    if (a.concurrent) {
      // Fire every request without waiting; only the last may paint.
      const ps = a.ops.map((op) => {
        const c = new AbortController();
        if (op.abortBefore) c.abort();
        return dec.drawFrame(op.ordinal, ctx, { signal: c.signal }).then(
          (r: { ordinal: number; timestamp: number }) => ({ asked: op.ordinal, timestamp: r.timestamp }),
          (e: unknown) => ({ asked: op.ordinal, reason: reasonOf(e) }),
        );
      });
      if (a.disposeAfterMs !== undefined) setTimeout(() => dec.dispose(), a.disposeAfterMs);
      for (const r of await Promise.all(ps)) results.push(r);
      const stats = dec.stats;
      const finalPainted = read();
      dec.dispose();
      return { open: 'ok', results, stats, finalPainted };
    }
    for (const op of a.ops) {
      blank();
      const c = new AbortController();
      if (op.abortBefore) c.abort();
      try {
        const r = await dec.drawFrame(op.ordinal, ctx, { signal: c.signal });
        results.push({ asked: op.ordinal, painted: read(), timestamp: r.timestamp });
      } catch (e) {
        results.push({ asked: op.ordinal, painted: read(), reason: reasonOf(e) });
      }
    }
    const stats = dec.stats;
    dec.dispose();
    return { open: 'ok', results, stats };
  }, { mod: MOD, asset: FAKE_ASSET, a: args });
}

let fx: Fixture;
let dir = '';
test.beforeAll(() => {
  for (const bin of ['ffmpeg', 'ffprobe']) {
    if (spawnSync(bin, ['-version']).status !== 0) throw new Error(`${bin} is required on this machine for the exact-frame proof`);
  }
  dir = mkdtempSync(join(tmpdir(), 'aa-729-'));
  fx = buildFixture(dir);
});
test.afterAll(() => {
  if (dir) rmSync(dir, { recursive: true, force: true });
});

/** Run a case in Playwright's Chromium (the fixture page) or in the
 *  installed Google Chrome (launched here, same base URL and session). */
function inBrowser(name: 'playwright-chromium' | 'chrome', title: string, timeout: number, body: (page: Page, version: string) => Promise<void>) {
  test(title, async ({ page, browser }) => {
    test.setTimeout(timeout);
    if (name === 'playwright-chromium') return body(page, browser.version());
    // Optional cross-check: skipped, not failed, when Chrome is absent.
    let b;
    try {
      b = await chromium.launch({ channel: 'chrome' });
    } catch (e) {
      test.skip(true, `Google Chrome not available (optional cross-check): ${String(e).split('\n')[0]}`);
      return;
    }
    try {
      const ctx = await b.newContext({ baseURL: test.info().project.use.baseURL, storageState: ADMIN_STATE_PATH });
      await body(await ctx.newPage(), b.version());
    } finally {
      await b.close();
    }
  });
}

for (const browserName of ['playwright-chromium', 'chrome'] as const) {
  test.describe(`#729 exact source frames, ${browserName}`, () => {
    inBrowser(browserName, 'reference and decoder support', 60_000, async (page, version) => {
      expect(fx.timing.frame_count).toBe(N);
      expect(fx.keyframes).toEqual([0, 48, 96]);
      expect(fx.timing.first_pts, 'a nonzero first presentation timestamp').not.toBe(0);
      await loadModule(page);
      const support = await page.evaluate(async () => {
        const r: Record<string, boolean> = {};
        for (const codec of ['avc1.64000c', 'vp09.00.10.08', 'av01.0.04M.08']) {
          r[codec] = (await VideoDecoder.isConfigSupported({ codec, codedWidth: 160, codedHeight: 96 })).supported === true;
        }
        return r;
      });
      console.log(`EXACT-729 ${browserName} ${version}`, JSON.stringify({ support, timing: fx.timing, keyframes: fx.keyframes, bytes: fx.bytes.length }));
    });

    inBrowser(browserName, 'forward, backward, starts and ends: every painted frame carries the requested ordinal, at the ffprobe time', 120_000, async (page) => {
      const log = await serve(page, fx, { value: 'ok' });
      await loadModule(page);
      const forward = [0, 1, 2, 3, 23, 24, 46, 47, 48, 49, 50, 70, 95, 96, 97, 120, 142, 143];
      const backward = [143, 120, 97, 96, 95, 60, 49, 48, 47, 30, 4, 1, 0];
      const scattered = [35, 130, 5, 66, 101, 12, 52, 47, 49, 141];
      const r = await runInPage(page, { timing: fx.timing, hash: fx.hash, ops: [...forward, ...backward, ...scattered].map((ordinal) => ({ ordinal })) });
      expect(r.open).toBe('ok');
      for (const x of r.results) {
        expect(x.reason, `ordinal ${x.asked}`).toBeUndefined();
        expect(x.painted, `painted pixels for ordinal ${x.asked}`).toBe(x.asked);
        expect(Math.abs((x.timestamp as number) - fx.ptsSeconds[x.asked as number]), `time of ${x.asked}`).toBeLessThan(1e-6);
      }
      const served = log.reduce((s, l) => s + l.bytes, 0);
      expect(log.every((l) => l.status === 206), 'only ranges were served').toBe(true);
      expect(r.stats!.bytes, 'the decoder counted exactly what was served').toBe(served);
      console.log(`EXACT-729 ${browserName} frames`, JSON.stringify({ checked: r.results.length, requests: r.stats!.requests, bytes: r.stats!.bytes, file: fx.bytes.length }));
    });

    inBrowser(browserName, 'a frame in the last GOP is read without the whole file', 60_000, async (page) => {
      const log = await serve(page, fx, { value: 'ok' });
      await loadModule(page);
      const r = await runInPage(page, { timing: fx.timing, hash: fx.hash, ops: [{ ordinal: 120 }] });
      const served = log.reduce((s, l) => s + l.bytes, 0);
      console.log(`EXACT-729 ${browserName} partial`, JSON.stringify({ ordinal: 120, served, file: fx.bytes.length, requests: log.length, ranges: log.map((l) => l.range) }));
      expect(r.results[0]).toMatchObject({ asked: 120, painted: 120 });
      expect(served, 'partial transfer: under half the file').toBeLessThan(fx.bytes.length * 0.5);
      expect(r.stats!.bytes, 'decoder count equals the bytes served').toBe(served);
      expect(log.every((l) => l.status === 206)).toBe(true);
    });

    inBrowser(browserName, 'rapid requests: only the last paints; an aborted request paints nothing; dispose stops everything', 60_000, async (page) => {
      await serve(page, fx, { value: 'ok' });
      await loadModule(page);
      const rapid = await runInPage(page, { timing: fx.timing, hash: fx.hash, concurrent: true, ops: [{ ordinal: 10 }, { ordinal: 20 }, { ordinal: 65 }] });
      expect(rapid.results.slice(0, 2).map((x) => x.reason)).toEqual(['superseded', 'superseded']);
      expect(rapid.results[2].reason).toBeUndefined();
      expect(rapid.finalPainted, 'the canvas shows the last request only').toBe(65);
      const aborted = await runInPage(page, { timing: fx.timing, hash: fx.hash, ops: [{ ordinal: 33, abortBefore: true }, { ordinal: 34 }] });
      expect(aborted.results[0]).toMatchObject({ reason: 'aborted', painted: 255 });
      expect(aborted.results[1]).toMatchObject({ painted: 34 });
      const disposed = await runInPage(page, { timing: fx.timing, hash: fx.hash, concurrent: true, disposeAfterMs: 0, ops: [{ ordinal: 70 }] });
      expect(disposed.results[0].reason).toBe('disposed');
      expect(disposed.finalPainted, 'nothing painted after dispose').toBe(255);
      console.log(`EXACT-729 ${browserName} rapid`, JSON.stringify({ rapid: rapid.results, aborted: aborted.results, disposed: disposed.results }));
    });

    inBrowser(browserName, 'HTTP that is not the exact range, or whose validator changes, is refused and paints nothing', 60_000, async (page) => {
      const mode = { value: 'status200' as Mode };
      const log = await serve(page, fx, mode);
      await loadModule(page);
      const s200 = await runInPage(page, { timing: fx.timing, hash: fx.hash, ops: [{ ordinal: 1 }] });
      expect(s200.open).toBe('http');
      mode.value = 'badRange';
      const bad = await runInPage(page, { timing: fx.timing, hash: fx.hash, ops: [{ ordinal: 1 }] });
      expect(bad.open).toBe('http');
      mode.value = 'etagAfterOpen';
      log.length = 0;
      const replaced = await runInPage(page, { timing: fx.timing, hash: fx.hash, ops: [{ ordinal: 1 }] });
      expect(replaced.open, 'a replaced ETag after the probe').toBe('validator_changed');
      console.log(`EXACT-729 ${browserName} http`, JSON.stringify({ s200: s200.open, badRange: bad.open, replaced: replaced.open }));
    });

    inBrowser(browserName, 'source identity: a missing, malformed or wrong Repr-Digest, a digest that changes on a later range, or a content coding is refused before any pixel', 60_000, async (page) => {
      const mode = { value: 'digestMissing' as Mode };
      const log = await serve(page, fx, mode);
      await loadModule(page);
      const out: Record<string, unknown> = {};
      for (const m of ['digestMissing', 'digestMalformed', 'digestWrong', 'contentEncoding'] as const) {
        mode.value = m;
        log.length = 0;
        const r = await runInPage(page, { timing: fx.timing, hash: fx.hash, ops: [{ ordinal: 1 }] });
        out[m] = { open: r.open, results: r.results, requests: log.length };
        expect(r.open, `${m}: refused at the first response`).toBe('source_identity');
        expect(log.length, `${m}: nothing after the probe`).toBe(1);
      }
      // Valid probe, then the original changes under the same ETag and size.
      mode.value = 'digestAfterOpen';
      log.length = 0;
      const later = await runInPage(page, { timing: fx.timing, hash: fx.hash, ops: [{ ordinal: 1 }, { ordinal: 2 }] });
      out.digestAfterOpen = { open: later.open, results: later.results };
      const refusedLater = later.open === 'source_identity' || later.results.every((x) => x.reason === 'source_identity');
      expect(refusedLater, `changed digest on a later range is refused: ${JSON.stringify(later)}`).toBe(true);
      for (const x of later.results) expect(x.painted, 'no pixels from a refused original').toBe(255);
      console.log(`EXACT-729 ${browserName} identity`, JSON.stringify(out));
    });

    inBrowser(browserName, 'timing that does not hold, out-of-range or coerced ordinals, and a budget are refused', 60_000, async (page) => {
      await serve(page, fx, { value: 'ok' });
      await loadModule(page);
      const t = fx.timing as Record<string, unknown>;
      const cases: Record<string, unknown> = {
        hashMismatch: (await runInPage(page, { timing: { ...t, source_file_hash: 'f'.repeat(64) }, hash: fx.hash, ops: [] })).open,
        stringRate: (await runInPage(page, { timing: { ...t, frame_rate: { num: '24', den: 1 } }, hash: fx.hash, ops: [] })).open,
        version2: (await runInPage(page, { timing: { ...t, version: 2 }, hash: fx.hash, ops: [] })).open,
        shiftedTimeline: (await runInPage(page, { timing: { ...t, first_pts: (t.first_pts as number) + 512 }, hash: fx.hash, ops: [] })).open,
        budget: (await runInPage(page, { timing: t, hash: fx.hash, maxBytes: 4096, ops: [{ ordinal: 120 }] })),
      };
      const ord = await runInPage(page, { timing: t, hash: fx.hash, ops: [{ ordinal: N }, { ordinal: -1 }, { ordinal: '3' }, { ordinal: 2.5 }] });
      expect(cases.hashMismatch).toBe('hash_mismatch');
      expect(cases.stringRate).toBe('invalid_timing');
      expect(cases.version2).toBe('invalid_timing');
      expect(cases.shiftedTimeline).toBe('timeline_mismatch');
      const budget = cases.budget as { open: string; results: Array<{ reason?: string }> };
      expect(budget.open === 'budget' || budget.results[0]?.reason === 'budget', `budget ${JSON.stringify(budget)}`).toBe(true);
      expect(ord.results.map((x) => x.reason)).toEqual(['out_of_range', 'out_of_range', 'invalid_input', 'invalid_input']);
      console.log(`EXACT-729 ${browserName} refusals`, JSON.stringify({ ...cases, budget: budget.open === 'budget' ? 'budget at open' : budget.results[0]?.reason, ordinals: ord.results.map((x) => x.reason) }));
    });
  });
}

/** A browser-only stand-in for the Mediabunny module, served on its Vite
 *  dependency URL. Counts Input construction and disposal on
 *  globalThis.__mbStub; in mode 'reads' the track lookup issues the reads
 *  listed in __mbStub.reads, all at once. */
const MB_STUB = `
const g = (globalThis.__mbStub ??= { inputs: 0, disposed: 0, sources: 0, reads: [] });
export class CustomSource { constructor(o) { g.sources++; this.o = o; } }
export const MP4 = { name: 'mp4-stub' };
export class VideoSampleSink { constructor() {} }
export class Input {
  constructor(o) { g.inputs++; this.o = o; }
  dispose() { g.disposed++; }
  async getVideoTracks() {
    if (g.reads.length) await Promise.all(g.reads.map(([s, e]) => this.o.source.o.read(s, e)));
    return [];
  }
}`;

/** Serve MB_STUB for the Mediabunny dependency, optionally held until released. */
async function stubMediabunny(page: Page, opts: { hold?: boolean } = {}) {
  let requested!: () => void;
  const wasRequested = new Promise<void>((r) => (requested = r));
  let release!: () => void;
  const released = new Promise<void>((r) => (release = r));
  if (!opts.hold) release();
  await page.route((u) => /\/\.vite\/deps\/mediabunny\.js$/.test(u.pathname), async (route) => {
    requested();
    await released;
    await route.fulfill({ status: 200, contentType: 'text/javascript', body: MB_STUB }).catch(() => undefined);
  });
  return { wasRequested, release };
}

/** Start an open in the page with its own AbortController (window.__open*). */
function startOpen(page: Page, args: { timing: unknown; hash: string; maxBytes?: number; reads?: number[][] }) {
  return page.evaluate(({ mod, asset, a }) => {
    const w = window as unknown as Record<string, unknown>;
    (globalThis as unknown as { __mbStub?: unknown }).__mbStub = { inputs: 0, disposed: 0, sources: 0, reads: a.reads ?? [] };
    const c = new AbortController();
    w.__openAbort = c;
    w.__openResult = import(/* @vite-ignore */ mod).then((m) =>
      m.openSourceFrameDecoder({ assetId: asset, expectedFileHash: a.hash, timing: a.timing, signal: c.signal, maxBytes: a.maxBytes }).then(
        (d: { dispose(): void }) => { d.dispose(); return 'opened'; },
        (e: { reason?: string; message?: string }) => e?.reason ?? String(e),
      ),
    );
  }, { mod: MOD, asset: FAKE_ASSET, a: args });
}
/** Record, in this page only, the Range of every fetch for the fixture's
 *  original as the decoder issues it (the request intent), passing the
 *  call through untouched. The wire log (serve) records what reached the
 *  route; the two are asserted separately. */
function observeOriginalFetches(page: Page) {
  return page.evaluate((asset) => {
    const w = window as unknown as { __aaRequested: string[]; __aaFetchObserved?: boolean };
    w.__aaRequested = [];
    if (w.__aaFetchObserved) return;
    w.__aaFetchObserved = true;
    const orig = window.fetch;
    window.fetch = function (this: unknown, input: RequestInfo | URL, init?: RequestInit) {
      try {
        const url = typeof input === 'string' ? input : input instanceof URL ? input.href : input.url;
        if (new URL(url, location.href).pathname === `/api/v1/assets/${asset}/file`) {
          const h = new Headers(init?.headers ?? (input instanceof Request ? input.headers : undefined));
          w.__aaRequested.push(h.get('range') ?? '<none>');
        }
      } catch { /* observation only: never alter the call */ }
      return orig.call(this, input, init);
    } as typeof window.fetch;
  }, FAKE_ASSET);
}
const requestedRanges = (page: Page) => page.evaluate(() => (window as unknown as { __aaRequested: string[] }).__aaRequested);
const abortOpen = (page: Page) => page.evaluate(() => ((window as unknown as { __openAbort: AbortController }).__openAbort).abort());
const openOutcome = (page: Page) =>
  page.evaluate(async () => ({
    result: await (window as unknown as { __openResult: Promise<string> }).__openResult,
    stub: (globalThis as unknown as { __mbStub: { inputs: number; disposed: number; sources: number } }).__mbStub,
  }));

test.describe('#729 lifecycle and budget (deterministic, stubbed library)', () => {
  test('abort while the library import is in flight: rejects aborted, acquires no Input (or disposes it once)', async ({ page }) => {
    test.setTimeout(60_000);
    const log = await serve(page, fx, { value: 'ok' });
    const mb = await stubMediabunny(page, { hold: true });
    await loadModule(page);
    await startOpen(page, { timing: fx.timing, hash: fx.hash });
    await mb.wasRequested; // the probe is done and the import is held
    expect(log.map((l) => l.range)).toEqual(['bytes=0-0']);
    await abortOpen(page);
    mb.release();
    const o = await openOutcome(page);
    expect(o.result).toBe('aborted');
    expect(o.stub.inputs, 'Inputs acquired = Inputs disposed').toBe(o.stub.disposed);
    expect(o.stub.inputs, 'no Input acquired after the abort').toBe(0);
    console.log('EXACT-729 import-race', JSON.stringify(o));
  });

  test('abort while a range read is in flight: rejects aborted and disposes the acquired Input exactly once', async ({ page }) => {
    test.setTimeout(60_000);
    // Hold the first read after the probe.
    let held!: () => void;
    const isHeld = new Promise<void>((r) => (held = r));
    let release!: () => void;
    const released = new Promise<void>((r) => (release = r));
    const log = await serve(page, fx, { value: 'ok' });
    await page.route((u) => u.pathname === `/api/v1/assets/${FAKE_ASSET}/file`, async (route) => {
      if ((route.request().headers()['range'] ?? '') === 'bytes=0-0') return route.fallback();
      held();
      await released;
      await route.fallback().catch(() => undefined);
    });
    await stubMediabunny(page);
    await loadModule(page);
    await startOpen(page, { timing: fx.timing, hash: fx.hash, reads: [[100, 200]] });
    await isHeld;
    await abortOpen(page);
    release();
    const o = await openOutcome(page);
    expect(o.result).toBe('aborted');
    expect(o.stub.inputs).toBe(1);
    expect(o.stub.disposed, 'disposed exactly once').toBe(1);
    console.log('EXACT-729 read-race', JSON.stringify({ ...o, served: log.map((l) => l.range) }));
  });

  test('overlapping reads cannot pass the byte cap: refused as budget, and the wire never carries more than the cap', async ({ page }) => {
    test.setTimeout(60_000);
    const log = await serve(page, fx, { value: 'ok' });
    await stubMediabunny(page);
    await loadModule(page);
    await observeOriginalFetches(page);
    // After the 1-byte probe, two 8-byte reads at once, with maxBytes 10.
    await startOpen(page, { timing: fx.timing, hash: fx.hash, maxBytes: 10, reads: [[10, 18], [20, 28]] });
    const o = await openOutcome(page);
    const requested = await requestedRanges(page);
    const wire = log.map((l) => l.range);
    const served = log.reduce((n, l) => n + l.bytes, 0);
    console.log('EXACT-729 budget-overlap', JSON.stringify({ result: o.result, stub: o.stub, requested, wire, served }));
    expect(o.result).toBe('budget');
    // Intent, synchronous and deterministic: the probe, then the first
    // 8-byte read reserved and dispatched; the overlapping second read is
    // refused before it is ever asked for.
    expect(requested, 'requested ranges').toEqual(['bytes=0-0', 'bytes=10-17']);
    // Wire: the refusal aborts the first read in flight, so it may or may
    // not reach the route first. Exactly one of these two, in order.
    expect([['bytes=0-0'], ['bytes=0-0', 'bytes=10-17']], `wire ranges ${JSON.stringify(wire)}`).toContainEqual(wire);
    expect(served, 'bytes on the wire within the cap').toBeLessThanOrEqual(10);
    expect(o.stub.inputs, 'one Input acquired').toBe(1);
    expect(o.stub.disposed, 'and disposed once').toBe(1);
  });
});

test.describe('#729 the real original endpoint (read-only)', () => {
  test('a tiny authorized range of a seeded video answers 206 with a strong ETag and an exact Content-Range', async ({ page }) => {
    test.setTimeout(60_000);
    const res = await page.request.get('/api/v1/posts?kind=video&limit=20');
    expect(res.status()).toBe(200);
    type M = { restricted?: boolean; asset?: { id: string; file_hash?: string; file_extension?: string } };
    const posts = ((await res.json()).items ?? []) as Array<{ members?: M[] }>;
    const asset = posts.flatMap((p) => p.members ?? []).find((m) => !m.restricted && m.asset?.file_hash && /^(mp4|mov|m4v|webm|mkv)$/i.test(m.asset.file_extension ?? ''))?.asset;
    expect(asset, 'a readable seeded video').toBeTruthy();
    const url = `/api/v1/assets/${asset!.id}/file`;
    const probe = await page.request.get(url, { headers: { Range: 'bytes=0-0' } });
    const tiny = await page.request.get(url, { headers: { Range: 'bytes=0-15' } });
    const h0 = probe.headers();
    const h1 = tiny.headers();
    expect(probe.status()).toBe(206);
    expect(tiny.status()).toBe(206);
    expect(h0['etag']).toMatch(/^"[^"]*"$/);
    expect(h1['etag']).toBe(h0['etag']);
    expect(h0['content-range']).toMatch(/^bytes 0-0\/\d+$/);
    expect(h1['content-range']).toBe(h0['content-range'].replace('0-0', '0-15'));
    expect((await probe.body()).length).toBe(1);
    expect((await tiny.body()).length).toBe(16);
    // Source identity: both ranges name the asset's own file hash, exactly.
    const want = digestFor(asset!.file_hash!);
    expect(h0['repr-digest'], 'probe Repr-Digest equals the asset file_hash').toBe(want);
    expect(h1['repr-digest'], 'range Repr-Digest equals the asset file_hash').toBe(want);
    expect(h0['content-encoding'] ?? '').toBe('');
    console.log('EXACT-729 real-endpoint', JSON.stringify({ asset: asset!.id, file_hash: asset!.file_hash, etag: h0['etag'], range0: h0['content-range'], range16: h1['content-range'], acceptRanges: h0['accept-ranges'], reprDigest0: h0['repr-digest'] ?? null, reprDigest16: h1['repr-digest'] ?? null, expected: want }));
  });
});

// ---------------------------------------------------------------------------
// Frame review in the real viewer (#729, #1836).
// ---------------------------------------------------------------------------

type TimingMode = 'ok' | 'missing' | 'invalid' | 'vfr';

/** Serve the fixture as a viewer asset: its API record (shaped from a real
 *  seeded video's), no HLS (so the <video> plays the original), its
 *  review-timing sidecar, and the original's ranges. Records when the
 *  decoder's code, the library, the sidecar and the decoder's probe are
 *  first requested. */
async function routeViewer(
  page: Page, timing: { value: TimingMode }, hold?: { sidecar?: Promise<void> },
  opts: { gate?: RangeGate; sprites?: boolean } = {},
) {
  const res = await page.request.get('/api/v1/posts?kind=video&limit=20');
  type M = { restricted?: boolean; asset?: { id: string; file_extension?: string } };
  const posts = ((await res.json()).items ?? []) as Array<{ members?: M[] }>;
  const template = posts.flatMap((p) => p.members ?? []).find((m) => !m.restricted && m.asset?.id)?.asset;
  expect(template, 'a seeded video to shape the fixture record').toBeTruthy();
  const real = await (await page.request.get(`/api/v1/assets/${template!.id}`)).json();
  const record = {
    ...real, id: FAKE_ASSET, title: 'frame review fixture 729', file_hash: fx.hash, file_extension: 'mp4',
    original_basename: 'frame-review-729.mp4', restricted: false, subtitle_tracks: [], processing_status: 'ready',
  };
  const log = await serve(page, fx, { value: 'ok' }, opts.gate);
  const seen = { decoderModule: 0, library: 0, sidecar: 0 };
  if (opts.sprites) {
    // A sampled hover sheet: one 16x10 cell per 0.2 s, like the real one.
    let vtt = 'WEBVTT\n\n';
    for (let i = 0; i < 30; i++) {
      const ts = (x: number) => `00:00:${x.toFixed(3).padStart(6, '0')}`;
      vtt += `${ts(i * 0.2)} --> ${ts((i + 1) * 0.2)}\nsprites.jpg#xywh=${(i % 10) * 16},${Math.floor(i / 10) * 10},16,10\n\n`;
    }
    await page.route((u) => u.pathname === `/api/v1/assets/${FAKE_ASSET}/variants/sprites.vtt`, (r) =>
      r.fulfill({ status: 200, contentType: 'text/vtt', body: vtt }));
    await page.route((u) => u.pathname === `/api/v1/assets/${FAKE_ASSET}/variants/sprites.jpg`, (r) =>
      r.fulfill({ status: 200, contentType: 'image/gif', body: Buffer.from('R0lGODlhAQABAIAAAAAAAP///ywAAAAAAQABAAACAUwAOw==', 'base64') }));
  }
  page.on('request', (r) => {
    const path = new URL(r.url()).pathname;
    if (path.endsWith('/viewers/sourceFrameDecoder.ts')) seen.decoderModule++;
    if (/\/\.vite\/deps\/mediabunny\.js$/.test(path)) seen.library++;
  });
  await page.route((u) => u.pathname === `/api/v1/assets/${FAKE_ASSET}`, (r) =>
    r.request().method() === 'GET' ? r.fulfill({ json: record }) : r.continue());
  await page.route((u) => u.pathname === `/api/v1/assets/${FAKE_ASSET}/variants/hls/master.m3u8`, (r) =>
    r.fulfill({ status: 404, contentType: 'application/json', body: '{"error":"no hls"}' }));
  await page.route((u) => u.pathname === `/api/v1/assets/${FAKE_ASSET}/variants/review-timing-v1.json`, async (r) => {
    seen.sidecar++;
    if (hold?.sidecar) await hold.sidecar;
    const t = fx.timing as Record<string, unknown>;
    if (timing.value === 'missing') return r.fulfill({ status: 404, contentType: 'application/json', body: '{"error":"not found"}' }).catch(() => undefined);
    const body = timing.value === 'invalid' ? { ...t, version: 2 }
      : timing.value === 'vfr' ? { ...t, frame_rate: { num: 25, den: 1 } } // a rate the source does not have
      : t;
    return r.fulfill({ json: body }).catch(() => undefined);
  });
  return { log, seen, probes: () => log.filter((l) => l.range === 'bytes=0-0').length };
}

/** The viewer's frame-review canvas: its visibility and the ordinal its pixels carry. */
function reviewCanvasState(page: Page) {
  return page.getByTestId('viewer-frame-canvas').evaluate((el) => {
    const c = el as HTMLCanvasElement;
    const visible = !c.classList.contains('hidden') && c.getBoundingClientRect().width > 0;
    if (!visible || c.width < 160) return { visible, ordinal: null as number | null };
    const px = c.getContext('2d', { willReadFrequently: true })!.getImageData(0, 0, 160, 96).data;
    let v = 0;
    for (let b = 0; b < 8; b++) v = (v << 1) | (px[(24 * 160 + 8 + b * 18 + 7) * 4] > 128 ? 1 : 0);
    return { visible, ordinal: v };
  });
}

const readout = (page: Page) => page.getByTestId('viewer-frame-readout');

/** Readout and pixels must agree: "Frame k of 144" (k 0-based, as the
 *  source counts) over pixels carrying k. */
async function expectFrame(page: Page, k: number) {
  await expect(readout(page)).toHaveText(`Frame ${k} of ${N}`);
  await expect.poll(() => reviewCanvasState(page)).toEqual({ visible: true, ordinal: k });
}

async function openFixtureViewer(page: Page) {
  await page.goto(`/assets/${FAKE_ASSET}`);
  const video = page.locator('video').first();
  await expect.poll(() => video.evaluate((v) => (v as HTMLVideoElement).duration), { timeout: 30_000 }).toBeGreaterThan(5);
  return video;
}

/** Pause and park the element at an elapsed time, through the element. */
async function parkAt(video: import('@playwright/test').Locator, seconds: number) {
  await video.evaluate((v, t) => new Promise<void>((res) => {
    const el = v as HTMLVideoElement;
    el.pause();
    el.addEventListener('seeked', () => res(), { once: true });
    el.currentTime = t;
  }), seconds);
}

async function chooseFrameReview(page: Page) {
  await page.getByTestId('viewer-transport-settings').click();
  await page.getByTestId('viewer-frame-review').click();
}

for (const browserName of ['playwright-chromium', 'chrome'] as const) {
  test.describe(`#729 Frame review in the viewer, ${browserName}`, () => {
    inBrowser(browserName, 'desktop: nothing loads until chosen; two clicks enter; buttons, arrows and ±10 step exact frames to both ends; Play and a time seek leave it with rate and volume intact', 120_000, async (page) => {
      await page.setViewportSize({ width: 1440, height: 900 });
      const timing = { value: 'ok' as TimingMode };
      const v = await routeViewer(page, timing);
      const video = await openFixtureViewer(page);
      await parkAt(video, 1.02); // inside source frame 24
      await video.evaluate((el) => { (el as HTMLVideoElement).volume = 0.3; (el as HTMLVideoElement).playbackRate = 0.5; (el as HTMLVideoElement & { __mark?: string }).__mark = 'same'; });
      expect(v.seen, 'no decoder code, library or sidecar before Frame review').toEqual({ decoderModule: 0, library: 0, sidecar: 0 });
      expect(v.probes(), 'no decoder probe before Frame review').toBe(0);
      await expect(readout(page)).toHaveCount(0);

      await chooseFrameReview(page);
      await expectFrame(page, 24);
      expect(v.seen.sidecar).toBe(1);
      expect(v.probes()).toBe(1);
      await expect(page.getByTestId('viewer-seek-forward')).toHaveAttribute('aria-label', 'Next frame');

      await page.getByTestId('viewer-seek-forward').click();
      await expectFrame(page, 25);
      await page.getByTestId('viewer-seek-back').click();
      await expectFrame(page, 24);
      await page.keyboard.press('ArrowRight');
      await expectFrame(page, 25);
      await page.keyboard.press('Shift+ArrowLeft');
      await expectFrame(page, 15);
      // To the start, and past it (clamped).
      await page.keyboard.press('Shift+ArrowLeft');
      await page.keyboard.press('Shift+ArrowLeft');
      await expectFrame(page, 0);
      await page.keyboard.press('ArrowLeft');
      await expectFrame(page, 0);
      // Rapid steps: only the newest frame publishes, readout and pixels agree.
      for (let i = 0; i < 7; i++) await page.keyboard.press('ArrowRight');
      await expectFrame(page, 7);
      // To the end, and past it (clamped).
      for (let i = 0; i < 15; i++) await page.keyboard.press('Shift+ArrowRight');
      await expectFrame(page, N - 1);
      await page.keyboard.press('ArrowRight');
      await expectFrame(page, N - 1);
      // The elapsed position follows the confirmed frame.
      const parked = await video.evaluate((el) => (el as HTMLVideoElement).currentTime);
      expect(Math.abs(parked - (N - 1) / FPS)).toBeLessThan(0.01);

      // Play leaves review and resumes the same element near that point.
      await page.getByTestId('viewer-seek-back').click();
      await expectFrame(page, N - 2);
      await page.getByTestId('viewer-transport-play').click();
      await expect(readout(page)).toHaveCount(0);
      await expect.poll(() => reviewCanvasState(page)).toEqual({ visible: false, ordinal: null });
      const after = await video.evaluate((el) => ({ paused: (el as HTMLVideoElement).paused, t: (el as HTMLVideoElement).currentTime, vol: (el as HTMLVideoElement).volume, rate: (el as HTMLVideoElement).playbackRate, mark: (el as HTMLVideoElement & { __mark?: string }).__mark }));
      expect(after.mark, 'the same media element').toBe('same');
      expect(after.paused).toBe(false);
      expect(after.t).toBeGreaterThanOrEqual((N - 2) / FPS - 0.05);
      expect(after.vol).toBeCloseTo(0.3, 5);
      expect(after.rate).toBe(0.5);

      // Re-enter, then a Jump to time leaves review through the time path.
      // (#1836: a rail click inside review is exact and stays in review.)
      await parkAt(video, 2.5);
      await chooseFrameReview(page);
      await expectFrame(page, 60);
      await page.keyboard.press('g');
      await page.getByTestId('viewer-jump-input').fill('1.5');
      await page.getByTestId('viewer-jump-input').press('Enter');
      await expect(readout(page)).toHaveCount(0);
      await expect.poll(() => reviewCanvasState(page)).toEqual({ visible: false, ordinal: null });
      const seekT = await video.evaluate((el) => (el as HTMLVideoElement).currentTime);
      expect(Math.abs(seekT - 1.5)).toBeLessThan(0.5);
      await expect(page.getByTestId('viewer-seek-forward')).not.toHaveAttribute('aria-label', 'Next frame');
      console.log(`EXACT-729 ${browserName} viewer-desktop`, JSON.stringify({ seen: v.seen, probes: v.probes(), parked, after, seekT }));
    });

    inBrowser(browserName, 'phone 390: two taps enter, the readout shows, a step paints the next exact frame', 90_000, async (page) => {
      await page.setViewportSize({ width: 390, height: 844 });
      await routeViewer(page, { value: 'ok' });
      const video = await openFixtureViewer(page);
      await parkAt(video, 0.5);
      await chooseFrameReview(page);
      await expectFrame(page, 12);
      await page.getByTestId('viewer-seek-forward').click();
      await expectFrame(page, 13);
      const box = (await readout(page).boundingBox())!;
      expect(box.x >= 0 && box.x + box.width <= 390, 'readout inside the phone screen').toBe(true);
      console.log(`EXACT-729 ${browserName} viewer-phone`, JSON.stringify({ readout: await readout(page).innerText(), box }));
    });

    inBrowser(browserName, 'Play while Frame review is still opening wins: no frame or number appears later', 90_000, async (page) => {
      await page.setViewportSize({ width: 1440, height: 900 });
      let release!: () => void;
      const held = new Promise<void>((r) => (release = r));
      const v = await routeViewer(page, { value: 'ok' }, { sidecar: held });
      const video = await openFixtureViewer(page);
      await parkAt(video, 1.0);
      await chooseFrameReview(page);
      await expect(page.getByTestId('viewer-frame-status')).toHaveText('Opening frame review…');
      await expect.poll(() => v.seen.sidecar).toBe(1);
      await page.getByTestId('viewer-transport-play').click();
      release();
      await expect.poll(() => video.evaluate((el) => !(el as HTMLVideoElement).paused)).toBe(true);
      await page.waitForTimeout(1000); // long enough for a stale open to have painted
      await expect(readout(page)).toHaveCount(0);
      await expect(page.getByTestId('viewer-frame-status')).toHaveCount(0);
      expect(await reviewCanvasState(page)).toEqual({ visible: false, ordinal: null });
      console.log(`EXACT-729 ${browserName} viewer-play-while-opening`, JSON.stringify({ seen: v.seen, probes: v.probes() }));
    });

    for (const mode of ['missing', 'invalid', 'vfr'] as const) {
      inBrowser(browserName, `a ${mode} timing sidecar leaves the time controls with a short unavailable status and no frame number`, 90_000, async (page) => {
        await page.setViewportSize({ width: 1440, height: 900 });
        await routeViewer(page, { value: mode });
        const video = await openFixtureViewer(page);
        // 1.3 s: a wrong 25/1 grid cannot coincide with a real 24 fps frame here.
        await parkAt(video, 1.3);
        await chooseFrameReview(page);
        await expect(page.getByTestId('viewer-frame-status')).toHaveText("Frame review isn't available for this video", { timeout: 15_000 });
        await expect(readout(page)).toHaveCount(0);
        expect(await reviewCanvasState(page)).toEqual({ visible: false, ordinal: null });
        // The ordinary time step still works.
        const before = await video.evaluate((el) => (el as HTMLVideoElement).currentTime);
        await page.keyboard.press('ArrowRight');
        await expect.poll(() => video.evaluate((el) => (el as HTMLVideoElement).currentTime)).toBeGreaterThan(before + 0.5);
        // #1836: the rail stays a true time seek for an unavailable original.
        const rb = (await page.getByTestId('viewer-scrubber').boundingBox())!;
        await page.mouse.click(rb.x + rb.width * 0.75, rb.y + rb.height / 2);
        await expect.poll(() => video.evaluate((el) => (el as HTMLVideoElement).currentTime)).toBeGreaterThan(4);
        await expect(readout(page)).toHaveCount(0);
        console.log(`EXACT-729 ${browserName} viewer-${mode}`, 'unavailable');
      });
    }
  });
}

// ---------------------------------------------------------------------------
// C1: the track the timing describes, and reachable controls while reviewing.
// ---------------------------------------------------------------------------

/** Two 24 fps H.264 video streams on identical grids: stream 0 solid red
 *  (disposition 0), stream 1 solid green marked default. The timing is
 *  FFprobe's for V:0, the stream the server probes. */
function buildTwoTrack(dir: string): Fixture {
  const out = join(dir, 'two-track.mp4');
  const enc = spawnSync('ffmpeg', [
    '-v', 'error', '-y',
    '-f', 'lavfi', '-i', `color=c=red:s=${W}x${H}:r=${FPS}:d=3`,
    '-f', 'lavfi', '-i', `color=c=green:s=${W}x${H}:r=${FPS}:d=3`,
    '-map', '0:v', '-map', '1:v', '-c:v', 'libx264', '-pix_fmt', 'yuv420p', '-bf', '3', '-g', '48',
    '-disposition:v:0', '0', '-disposition:v:1', 'default', '-movflags', '+faststart', out,
  ]);
  if (enc.status !== 0) throw new Error(`ffmpeg two-track: ${enc.stderr}`);
  const probe = spawnSync('ffprobe', ['-v', 'error', '-select_streams', 'V:0', '-show_entries', 'stream=time_base,r_frame_rate:frame=pts', '-of', 'json', out]);
  const j = JSON.parse(probe.stdout.toString());
  const [tbNum, tbDen] = String(j.streams[0].time_base).split('/').map(Number);
  const [rNum, rDen] = String(j.streams[0].r_frame_rate).split('/').map(Number);
  const pts: number[] = j.frames.map((f: { pts: number }) => f.pts);
  const bytes = readFileSync(out);
  const hash = createHash('sha256').update(bytes).digest('hex');
  return {
    bytes, hash, keyframes: [], ptsSeconds: pts.map((p) => (p * tbNum) / tbDen),
    timing: { version: 1, source_file_hash: hash, basis: 'original', provenance: 'source_frame_pts', frame_rate: { num: rNum, den: rDen }, frame_count: pts.length, time_base: { num: tbNum, den: tbDen }, first_pts: pts[0] },
  };
}

/** Geometry and hit tests for the readout and the rightmost controls. */
async function transportGeometry(page: Page) {
  const box = async (testId: string) => page.getByTestId(testId).first().evaluate((el) => {
    const r = el.getBoundingClientRect();
    const hit = document.elementFromPoint(r.left + r.width / 2, r.top + r.height / 2);
    return { left: Math.round(r.left), right: Math.round(r.right), width: Math.round(r.width), hit: !!hit && (el === hit || el.contains(hit) || hit.contains(el)) };
  });
  const transport = await page.getByTestId('viewer-transport').evaluate((el) => ({ layout: el.getAttribute('data-layout'), client: el.clientWidth, scroll: el.scrollWidth, right: Math.round(el.getBoundingClientRect().right) }));
  return { transport, settings: await box('viewer-transport-settings'), fullscreen: await box('viewer-transport-fullscreen'), vw: page.viewportSize()!.width };
}
const assertReachable = (g: Awaited<ReturnType<typeof transportGeometry>>, label: string) => {
  expect(g.transport.scroll, `${label}: the transport does not overflow`).toBeLessThanOrEqual(g.transport.client);
  for (const k of ['settings', 'fullscreen'] as const) {
    expect(g[k].right, `${label}: ${k} inside the transport`).toBeLessThanOrEqual(g.transport.right);
    expect(g[k].right, `${label}: ${k} inside the viewport`).toBeLessThanOrEqual(g.vw);
    expect(g[k].hit, `${label}: ${k} is the element under its own centre`).toBe(true);
  }
};


for (const browserName of ['playwright-chromium', 'chrome'] as const) {
  test.describe(`#729 C1 track identity, ${browserName}`, () => {
    inBrowser(browserName, 'a file with two video tracks is refused (the v1 timing names none), never decoded from the default one; a single-track file still decodes', 60_000, async (page) => {
      const two = buildTwoTrack(dir);
      expect(spawnSync('ffprobe', ['-v', 'error', '-select_streams', 'v', '-show_entries', 'stream=index:stream_disposition=default', '-of', 'csv=p=0', join(dir, 'two-track.mp4')]).stdout.toString().trim().split('\n'), 'second stream is the default').toEqual(['0,0', '1,1']);
      await serve(page, two, { value: 'ok' });
      await loadModule(page);
      const r = await page.evaluate(async ({ mod, asset, timing, hash }) => {
        const m = await import(/* @vite-ignore */ mod);
        try {
          const d = await m.openSourceFrameDecoder({ assetId: asset, expectedFileHash: hash, timing });
          const c = new OffscreenCanvas(160, 96);
          const ctx = c.getContext('2d', { willReadFrequently: true })!;
          await d.drawFrame(24, ctx);
          const px = Array.from(ctx.getImageData(80, 48, 1, 1).data);
          d.dispose();
          return { open: 'ok', center: px };
        } catch (e) {
          return { open: (e as { reason?: string }).reason ?? String(e), center: null };
        }
      }, { mod: MOD, asset: FAKE_ASSET, timing: two.timing, hash: two.hash });
      console.log(`EXACT-729 ${browserName} two-track`, JSON.stringify(r));
      expect(r, 'refused, not decoded from a guessed track').toEqual({ open: 'unsupported', center: null });
      // The single-track fixture still decodes exactly.
      await page.unrouteAll({ behavior: 'ignoreErrors' });
      await serve(page, fx, { value: 'ok' });
      const one = await runInPage(page, { timing: fx.timing, hash: fx.hash, ops: [{ ordinal: 24 }] });
      expect(one.results[0]).toMatchObject({ asked: 24, painted: 24 });
    });
  });

  test.describe(`#729 C1 transport while reviewing, ${browserName}`, () => {
    for (const width of [320, 390]) {
      inBrowser(browserName, `${width}px: the readout sits with the time and Playback settings / Fullscreen stay fully usable, during and after review`, 90_000, async (page) => {
        await page.setViewportSize({ width, height: 844 });
        await routeViewer(page, { value: 'ok' });
        const video = await openFixtureViewer(page);
        await parkAt(video, 1.0);
        const before = await transportGeometry(page);
        assertReachable(before, `${width} before`);
        await chooseFrameReview(page);
        await expectFrame(page, 24);
        const during = await transportGeometry(page);
        const ro = await readout(page).evaluate((el) => { const r = el.getBoundingClientRect(); return { left: Math.round(r.left), right: Math.round(r.right), top: Math.round(r.top) }; });
        const time = await page.getByTestId('viewer-transport-time').first().evaluate((el) => Math.round(el.getBoundingClientRect().top));
        assertReachable(during, `${width} during`);
        expect(ro.right, 'readout inside the viewport').toBeLessThanOrEqual(width);
        expect(Math.abs(ro.top - time), 'readout on the time row').toBeLessThanOrEqual(4);
        // The settings control still opens its menu while reviewing.
        await page.getByTestId('viewer-transport-settings').click();
        await expect(page.getByTestId('viewer-frame-review')).toBeVisible();
        await page.keyboard.press('Escape');
        await page.getByTestId('viewer-transport-play').click();
        await expect(readout(page)).toHaveCount(0);
        const after = await transportGeometry(page);
        assertReachable(after, `${width} after`);
        console.log(`EXACT-729 ${browserName} layout-${width}`, JSON.stringify({ before: before.transport, during: during.transport, settings: during.settings, fullscreen: during.fullscreen, readout: ro, after: after.transport }));
      });
    }

    inBrowser(browserName, 'one-row tier: the Go to frame control fits one row just above it; the readout and the field move to the stacked layout with everything reachable; leaving review restores one row', 90_000, async (page) => {
      // The tiers read the transport's content width (viewport - 31): 534.
      // One row needs 420 + 100 (the control) = 520; the readout or the
      // field need 420 + 130 = 550.
      await page.setViewportSize({ width: 565, height: 844 });
      await routeViewer(page, { value: 'ok' });
      const video = await openFixtureViewer(page);
      await parkAt(video, 1.0);
      const before = await transportGeometry(page);
      expect(before.transport.layout, 'one row with the Go to frame control').toBe('row');
      await expect(page.getByTestId('viewer-frame-goto')).toHaveText('Go to frame');
      await chooseFrameReview(page);
      await expectFrame(page, 24);
      const during = await transportGeometry(page);
      expect(during.transport.layout, 'stacked while the readout is shown').toBe('stacked');
      assertReachable(during, '565 reviewing');
      await page.getByTestId('viewer-frame-goto').click();
      await expect(page.getByTestId('viewer-frame-input')).toBeFocused();
      const editing = await transportGeometry(page);
      expect(editing.transport.layout, 'stacked while editing').toBe('stacked');
      assertReachable(editing, '565 editing');
      await page.keyboard.press('Escape');
      await expect(page.getByTestId('viewer-frame-goto')).toBeFocused();
      await page.getByTestId('viewer-transport-play').click();
      await expect(readout(page)).toHaveCount(0);
      const after = await transportGeometry(page);
      expect(after.transport.layout, 'one row again after review').toBe('row');
      assertReachable(after, '565 after');
      console.log(`EXACT-729 ${browserName} layout-threshold`, JSON.stringify({ before: before.transport, during: during.transport, editing: editing.transport, after: after.transport }));
    });
  });
}

// ---------------------------------------------------------------------------
// #1836: pointer scrubbing stays exact while Frame review is active.
// ---------------------------------------------------------------------------

/** A rail point for an elapsed time on the element's own duration;
 *  seconds outside [0, duration] land outside the rail. */
async function railPoint(page: Page, seconds: number) {
  const box = (await page.getByTestId('viewer-scrubber').boundingBox())!;
  const d = await page.locator('video').first().evaluate((v) => (v as HTMLVideoElement).duration);
  return { x: box.x + box.width * (seconds / d), y: box.y + box.height / 2, box };
}

/** Count paints on the review canvas (VideoSample.draw is drawImage). */
async function countReviewDraws(page: Page) {
  await page.addInitScript(() => {
    const w = window as unknown as { __draws: number };
    w.__draws = 0;
    const orig = CanvasRenderingContext2D.prototype.drawImage;
    CanvasRenderingContext2D.prototype.drawImage = function (this: CanvasRenderingContext2D, ...a: unknown[]) {
      if ((this.canvas as HTMLCanvasElement | undefined)?.dataset?.testid === 'viewer-frame-canvas') w.__draws++;
      return (orig as (...x: unknown[]) => void).apply(this, a);
    } as typeof orig;
  });
}
const draws = (page: Page) => page.evaluate(() => (window as unknown as { __draws: number }).__draws);

/** Record every distinct readout text (null when absent), in order. */
async function recordReadout(page: Page) {
  await page.evaluate(() => {
    const w = window as unknown as { __ro: Array<string | null>; __roObs?: MutationObserver };
    w.__ro = [];
    const read = () => {
      const t = document.querySelector('[data-testid="viewer-frame-readout"]')?.textContent?.trim() ?? null;
      if (w.__ro[w.__ro.length - 1] !== t) w.__ro.push(t);
    };
    read();
    w.__roObs?.disconnect();
    w.__roObs = new MutationObserver(read);
    w.__roObs.observe(document.body, { subtree: true, childList: true, characterData: true });
  });
}
const readoutLog = (page: Page) => page.evaluate(() => (window as unknown as { __ro: Array<string | null> }).__ro);

/** Count native seeks the element performs from now on. */
async function countSeeks(video: import('@playwright/test').Locator) {
  await video.evaluate((v) => {
    const el = v as HTMLVideoElement & { __seeks?: number; __seekCounter?: () => void };
    el.__seeks = 0;
    if (!el.__seekCounter) {
      el.__seekCounter = () => { el.__seeks = (el.__seeks ?? 0) + 1; };
      el.addEventListener('seeking', el.__seekCounter);
    }
  });
}
const seeks = (video: import('@playwright/test').Locator) =>
  video.evaluate((v) => (v as HTMLVideoElement & { __seeks?: number }).__seeks ?? 0);
const elapsed = (video: import('@playwright/test').Locator) =>
  video.evaluate((v) => ({ t: (v as HTMLVideoElement).currentTime, paused: (v as HTMLVideoElement).paused }));
const label = (k: number) => `Frame ${k} of ${N}`;
/** The sampled hover thumbnail: the cell of the sprite sheet under the pointer. */
const scrubPreview = (page: Page) => page.locator('div[style*="variants/sprites.jpg"]');

/** Real touch input through the browser's own pipeline (CDP), so the rail
 *  receives genuine touch pointer events, including a cancel. */
async function touchInput(page: Page) {
  const cdp = await page.context().newCDPSession(page);
  await cdp.send('Emulation.setTouchEmulationEnabled', { enabled: true, maxTouchPoints: 1 });
  const at = (x: number, y: number) => [{ x, y, id: 1, radiusX: 1, radiusY: 1, force: 1 }];
  return {
    start: (x: number, y: number) => cdp.send('Input.dispatchTouchEvent', { type: 'touchStart', touchPoints: at(x, y) }),
    move: (x: number, y: number) => cdp.send('Input.dispatchTouchEvent', { type: 'touchMove', touchPoints: at(x, y) }),
    end: () => cdp.send('Input.dispatchTouchEvent', { type: 'touchEnd', touchPoints: [] }),
    cancel: () => cdp.send('Input.dispatchTouchEvent', { type: 'touchCancel', touchPoints: [] }),
  };
}

for (const browserName of ['playwright-chromium', 'chrome'] as const) {
  test.describe(`#1836 exact pointer scrub in Frame review, ${browserName}`, () => {
    inBrowser(browserName, 'mouse: press, drag and release paint exact source frames with the readout; no sampled tooltip; one clock sync; release off the rail; Play resumes the same element', 120_000, async (page) => {
      await page.setViewportSize({ width: 1440, height: 900 });
      await countReviewDraws(page);
      await routeViewer(page, { value: 'ok' }, undefined, { sprites: true });
      const video = await openFixtureViewer(page);
      await parkAt(video, 2.5);
      // Outside review the sampled hover thumbnail is instant, as before.
      const p0 = await railPoint(page, 1.319);
      await page.mouse.move(p0.x, p0.y);
      await expect(scrubPreview(page)).toBeVisible();
      await page.mouse.move(p0.x, p0.y - 300);
      await chooseFrameReview(page);
      await expectFrame(page, 60);
      await video.evaluate((el) => { (el as HTMLVideoElement & { __mark?: string }).__mark = 'same'; });
      await countSeeks(video);

      // The first exact gesture: press at 1.319 s, source ordinal 31
      // (31.66 frames at 24 fps). The readout must stay and agree.
      await page.mouse.move(p0.x, p0.y);
      await page.mouse.down();
      await expectFrame(page, 31);
      await expect(scrubPreview(page)).toHaveCount(0);
      const positions: Array<[number, number]> = [[3.02, 72], [0.6, 14], [4.2, 100]];
      for (const [t, k] of positions) {
        const p = await railPoint(page, t);
        await page.mouse.move(p.x, p.y, { steps: 4 });
        await expectFrame(page, k);
        await expect(scrubPreview(page)).toHaveCount(0);
      }
      const during = await seeks(video);
      // Release well above the rail at 4.5 s: only the horizontal position counts.
      const pr = await railPoint(page, 4.5);
      await page.mouse.move(pr.x, pr.y - 250, { steps: 4 });
      await page.mouse.up();
      await expectFrame(page, 108);
      await expect.poll(async () => Math.abs((await elapsed(video)).t - 108 / FPS)).toBeLessThan(0.01);
      const afterRelease = await elapsed(video);
      expect(afterRelease.paused, 'release stays paused in review').toBe(true);
      expect(during, 'no native seek per pointer frame while dragging').toBe(0);
      expect(await seeks(video), 'one clock sync on release').toBe(1);
      // Plain hover while review stays open: the canvas is the preview, no
      // sampled tooltip.
      await page.mouse.move(p0.x, p0.y);
      await page.waitForTimeout(200);
      await expect(scrubPreview(page)).toHaveCount(0);

      // Off both ends: clamped to the first and the last source frame.
      const s0 = await railPoint(page, 1.319);
      await page.mouse.move(s0.x, s0.y);
      await page.mouse.down();
      await expectFrame(page, 31);
      const right = await railPoint(page, 6.5);
      await page.mouse.move(right.x + 40, right.y, { steps: 4 });
      await expectFrame(page, N - 1);
      const left = await railPoint(page, -0.5);
      await page.mouse.move(left.x - 40, left.y, { steps: 4 });
      await expectFrame(page, 0);
      await page.mouse.up();
      await expectFrame(page, 0);

      // A real click (down, up, click): one publish, the click is not a second seek.
      const c = await railPoint(page, 2.0);
      const d0 = await draws(page);
      await page.mouse.click(c.x, c.y);
      await expectFrame(page, 48);
      await page.waitForTimeout(300);
      expect(await draws(page) - d0, 'press, release and click on one frame paint once').toBe(1);

      // Play leaves review and resumes the same element from the confirmed point.
      await page.getByTestId('viewer-transport-play').click();
      await expect(readout(page)).toHaveCount(0);
      await expect.poll(() => reviewCanvasState(page)).toEqual({ visible: false, ordinal: null });
      const played = await video.evaluate((el) => ({ paused: (el as HTMLVideoElement).paused, t: (el as HTMLVideoElement).currentTime, mark: (el as HTMLVideoElement & { __mark?: string }).__mark }));
      expect(played.mark, 'the same media element').toBe('same');
      expect(played.paused).toBe(false);
      expect(played.t).toBeGreaterThanOrEqual(48 / FPS - 0.05);
      // Hover thumbnails are back with review closed.
      await page.mouse.move(p0.x, p0.y);
      await expect(scrubPreview(page)).toBeVisible();
      console.log(`EXACT-1836 ${browserName} mouse`, JSON.stringify({ seeksDuringDrag: during, afterRelease, played }));
    });

    inBrowser(browserName, 'latest wins under a held decode: a superseded in-flight frame never paints, the release target paints once, the clock converges once, a release on the pending frame paints once', 120_000, async (page) => {
      await page.setViewportSize({ width: 1440, height: 900 });
      await countReviewDraws(page);
      const gate = rangeGate();
      const v = await routeViewer(page, { value: 'ok' }, undefined, { gate });
      const video = await openFixtureViewer(page);
      await parkAt(video, 0.2);
      await chooseFrameReview(page);
      await expectFrame(page, 4);
      await recordReadout(page);
      await countSeeks(video);
      const reads0 = v.log.length;

      // Hold the decoder's reads; frame 100 lies in a GOP not read yet, so
      // its decode cannot finish until the gate opens.
      gate.held = true;
      const d0 = await draws(page);
      const p100 = await railPoint(page, 4.19);
      await page.mouse.move(p100.x, p100.y);
      await page.mouse.down();
      await expect.poll(() => gate.waiting, { message: 'a decoder read is held' }).toBeGreaterThan(0);
      for (const t of [4.6, 5.02]) { // frames 110 and 120 while 100 is in flight
        const p = await railPoint(page, t);
        await page.mouse.move(p.x, p.y, { steps: 3 });
      }
      const p130 = await railPoint(page, 5.43);
      await page.mouse.move(p130.x, p130.y, { steps: 3 });
      await page.mouse.up();
      // The read is still held, so nothing can have decoded: the last
      // confirmed frame stays, unpainted over, and no native seek ran.
      expect(gate.waiting, 'the in-flight read is still held').toBeGreaterThan(0);
      await expect(readout(page)).toHaveText(label(4));
      expect(await reviewCanvasState(page)).toEqual({ visible: true, ordinal: 4 });
      expect(await draws(page)).toBe(d0);
      expect(await seeks(video), 'no native seek while waiting').toBe(0);

      gate.release();
      await expectFrame(page, 130);
      // The clock syncs only when the queue has drained, so after it
      // converges no decode is left that could still paint.
      await expect.poll(async () => Math.abs((await elapsed(video)).t - 130 / FPS)).toBeLessThan(0.01);
      await expectFrame(page, 130);
      const seq = await readoutLog(page);
      expect(seq, 'the superseded in-flight frame 100 never shows').toEqual([label(4), label(130)]);
      expect(await draws(page) - d0, 'exactly one new paint').toBe(1);
      expect(await seeks(video), 'one clock sync, on the final confirmed frame').toBe(1);
      expect((await elapsed(video)).paused).toBe(true);

      // Duplicate suppression: hold again, press on frame 60 (an unread GOP),
      // wiggle inside the same frame and release on it: one paint.
      gate.held = true;
      const d1 = await draws(page);
      const p60 = await railPoint(page, 2.52);
      await page.mouse.move(p60.x, p60.y);
      await page.mouse.down();
      await expect.poll(() => gate.waiting).toBeGreaterThan(0);
      const p60b = await railPoint(page, 2.53);
      await page.mouse.move(p60b.x, p60b.y);
      await page.mouse.up();
      gate.release();
      await expectFrame(page, 60);
      await expect.poll(async () => Math.abs((await elapsed(video)).t - 60 / FPS)).toBeLessThan(0.01);
      expect(await draws(page) - d1, 'the release on the pending frame requests nothing new').toBe(1);
      console.log(`EXACT-1836 ${browserName} held`, JSON.stringify({ seq, reads: v.log.length - reads0 }));
    });

    inBrowser(browserName, 'a step after a held pointer release counts from the release target; a pointer press supersedes a held step; nothing obsolete paints', 120_000, async (page) => {
      await page.setViewportSize({ width: 1440, height: 900 });
      await countReviewDraws(page);
      const gate = rangeGate();
      await routeViewer(page, { value: 'ok' }, undefined, { gate });
      const video = await openFixtureViewer(page);
      await parkAt(video, 0.2);
      await chooseFrameReview(page);
      await expectFrame(page, 4);
      await recordReadout(page);
      await countSeeks(video);

      // Held pointer decode for 96 (a GOP not read yet), release at 120,
      // then ArrowRight while 96 is still held: the step counts from 120.
      gate.held = true;
      const d0 = await draws(page);
      const p96 = await railPoint(page, 4.02);
      await page.mouse.move(p96.x, p96.y);
      await page.mouse.down();
      await expect.poll(() => gate.waiting, { message: 'the 96 read is held' }).toBeGreaterThan(0);
      const p120 = await railPoint(page, 5.02);
      await page.mouse.move(p120.x, p120.y, { steps: 3 });
      await page.mouse.up();
      await page.keyboard.press('ArrowRight');
      expect(gate.waiting, 'still held after the step').toBeGreaterThan(0);
      await expect(readout(page)).toHaveText(label(4));
      expect(await reviewCanvasState(page)).toEqual({ visible: true, ordinal: 4 });
      expect(await draws(page)).toBe(d0);
      expect(await seeks(video), 'no native seek while waiting').toBe(0);
      gate.release();
      await expectFrame(page, 121);
      await expect.poll(async () => Math.abs((await elapsed(video)).t - 121 / FPS)).toBeLessThan(0.01);
      await expectFrame(page, 121);
      const seq1 = await readoutLog(page);
      expect(seq1, 'neither 96 nor 120 nor 97 shows').toEqual([label(4), label(121)]);
      expect(await draws(page) - d0, 'exactly one new paint').toBe(1);
      expect(await seeks(video), 'one clock sync, at the newest confirmed frame').toBe(1);
      expect((await elapsed(video)).paused).toBe(true);

      // A pointer press after a held step: park on 47, the end of GOP 0, so
      // the step to 48 needs a read of a GOP not read yet.
      await page.keyboard.press('Shift+ArrowLeft'); // 111 (cached GOP)
      await expectFrame(page, 111);
      const p47 = await railPoint(page, 1.98);
      await page.mouse.click(p47.x, p47.y);
      await expectFrame(page, 47);
      await expect.poll(async () => Math.abs((await elapsed(video)).t - 47 / FPS)).toBeLessThan(0.01);
      await recordReadout(page);
      await countSeeks(video);
      gate.held = true;
      const d1 = await draws(page);
      await page.keyboard.press('ArrowRight');
      await expect.poll(() => gate.waiting, { message: 'the step to 48 is held' }).toBeGreaterThan(0);
      const p100 = await railPoint(page, 4.19); // 100, a GOP already read
      await page.mouse.click(p100.x, p100.y);
      // 100 cannot decode before the held 48: the producer runs one at a time.
      expect(gate.waiting).toBeGreaterThan(0);
      await expect(readout(page)).toHaveText(label(47));
      expect(await draws(page)).toBe(d1);
      gate.release();
      await expectFrame(page, 100);
      await expect.poll(async () => Math.abs((await elapsed(video)).t - 100 / FPS)).toBeLessThan(0.01);
      const seq2 = await readoutLog(page);
      expect(seq2, 'the superseded step 48 never shows').toEqual([label(47), label(100)]);
      expect(await draws(page) - d1).toBe(1);
      expect(await seeks(video), 'one clock sync').toBe(1);
      console.log(`EXACT-1836 ${browserName} step-after-release`, JSON.stringify({ seq1, seq2 }));
    });

    inBrowser(browserName, 'touch at 390: press, move and release paint exact frames; a real touch cancel drops the pending frame and keeps the confirmed one', 120_000, async (page) => {
      await page.setViewportSize({ width: 390, height: 844 });
      await countReviewDraws(page);
      const gate = rangeGate();
      await routeViewer(page, { value: 'ok' }, undefined, { gate, sprites: true });
      const video = await openFixtureViewer(page);
      await parkAt(video, 1.0);
      await chooseFrameReview(page);
      await expectFrame(page, 24);
      const touch = await touchInput(page);

      // Cancel while the target's decode is held.
      gate.held = true;
      const d0 = await draws(page);
      const p100 = await railPoint(page, 4.19);
      await touch.start(p100.x, p100.y);
      await expect.poll(() => gate.waiting).toBeGreaterThan(0);
      await touch.cancel();
      gate.release();
      await page.waitForTimeout(500);
      await expectFrame(page, 24);
      expect(await draws(page), 'the cancelled frame never paints').toBe(d0);
      expect(Math.abs((await elapsed(video)).t - 1.0)).toBeLessThan(0.05);

      // A full touch gesture.
      const p31 = await railPoint(page, 1.319);
      await touch.start(p31.x, p31.y);
      await expectFrame(page, 31);
      await expect(scrubPreview(page)).toHaveCount(0);
      const p72 = await railPoint(page, 3.02);
      await touch.move(p72.x, p72.y);
      await expectFrame(page, 72);
      const p108 = await railPoint(page, 4.5);
      await touch.move(p108.x, p108.y);
      await touch.end();
      await expectFrame(page, 108);
      await expect.poll(async () => Math.abs((await elapsed(video)).t - 108 / FPS)).toBeLessThan(0.01);
      expect((await elapsed(video)).paused).toBe(true);
      await expect(scrubPreview(page)).toHaveCount(0);
      console.log(`EXACT-1836 ${browserName} touch`, JSON.stringify({ final: await readout(page).innerText() }));
    });

    inBrowser(browserName, 'Play during an in-flight exact drag clears review; the late frame and the release change nothing', 120_000, async (page) => {
      await page.setViewportSize({ width: 1440, height: 900 });
      await countReviewDraws(page);
      const gate = rangeGate();
      await routeViewer(page, { value: 'ok' }, undefined, { gate });
      const video = await openFixtureViewer(page);
      await parkAt(video, 0.2);
      await chooseFrameReview(page);
      await expectFrame(page, 4);
      gate.held = true;
      const d0 = await draws(page);
      const p = await railPoint(page, 4.19);
      await page.mouse.move(p.x, p.y);
      await page.mouse.down();
      await expect.poll(() => gate.waiting).toBeGreaterThan(0);
      await page.keyboard.press(' ');
      await expect(readout(page)).toHaveCount(0);
      await expect.poll(async () => (await elapsed(video)).paused).toBe(false);
      gate.release();
      const q = await railPoint(page, 5.0);
      await page.mouse.move(q.x, q.y, { steps: 3 });
      await page.mouse.up();
      await page.waitForTimeout(800);
      await expect(readout(page)).toHaveCount(0);
      expect(await reviewCanvasState(page)).toEqual({ visible: false, ordinal: null });
      expect(await draws(page), 'the stale frame never paints').toBe(d0);
      const a = await elapsed(video);
      expect(a.paused, 'still playing').toBe(false);
      // Playing on from the confirmed point (frame 4), not seeked to the release point.
      expect(a.t).toBeLessThan(4.0);
      console.log(`EXACT-1836 ${browserName} play-during-drag`, JSON.stringify(a));
    });
  });
}

// ---------------------------------------------------------------------------
// #729: the frame counter is a direct Go to frame control (0-based).
// ---------------------------------------------------------------------------

const gotoButton = (page: Page) => page.getByTestId('viewer-frame-goto');
const frameInput = (page: Page) => page.getByTestId('viewer-frame-input');
const frameError = (page: Page) => page.getByTestId('viewer-frame-error');
const FORMAT_ERROR = 'Enter a whole frame number, 0 or higher.';
const rangeError = (max: number) => `Enter a frame from 0 to ${max}.`;
/** Published readouts: the field hides the readout while editing, so
 *  absences are dropped and repeats collapsed. Pixels are proven by the
 *  paint count and expectFrame. */
const published = (seq: Array<string | null>) =>
  seq.filter((x): x is string => x !== null).filter((x, i, a) => i === 0 || a[i - 1] !== x);
const focusedTestId = (page: Page) => page.evaluate(() => document.activeElement?.getAttribute('data-testid') ?? null);
/** The error bubble: inside the viewport and the element under its centre. */
const errorBox = (page: Page) => frameError(page).evaluate((el) => {
  const r = el.getBoundingClientRect();
  const hit = document.elementFromPoint(r.left + r.width / 2, r.top + r.height / 2);
  return { left: Math.round(r.left), right: Math.round(r.right), vw: document.documentElement.clientWidth, hit: !!hit && (el === hit || el.contains(hit)) };
});

for (const browserName of ['playwright-chromium', 'chrome'] as const) {
  test.describe(`#729 direct frame counter, ${browserName}`, () => {
    inBrowser(browserName, 'desktop: Go to frame from ordinary playback opens lazily with the typed frame first (no current-time paint); first and last frame; bounds while editing; focus returns', 120_000, async (page) => {
      await page.setViewportSize({ width: 1440, height: 900 });
      await countReviewDraws(page);
      const v = await routeViewer(page, { value: 'ok' });
      const video = await openFixtureViewer(page);
      await parkAt(video, 1.0);
      await page.getByTestId('viewer-transport-play').click();
      await expect.poll(async () => (await elapsed(video)).paused).toBe(false);
      await expect(gotoButton(page)).toHaveText('Go to frame');
      await expect(readout(page)).toHaveCount(0);
      await gotoButton(page).click();
      await expect(frameInput(page)).toBeFocused();
      await expect(page.getByTestId('viewer-frame-range'), 'no guessed bounds before verification').toHaveCount(0);
      expect(v.seen, 'opening the field loads nothing').toEqual({ decoderModule: 0, library: 0, sidecar: 0 });
      expect(v.probes()).toBe(0);

      await recordReadout(page);
      await frameInput(page).fill('72');
      await frameInput(page).press('Enter');
      await expectFrame(page, 72);
      await expect.poll(async () => Math.abs((await elapsed(video)).t - 72 / FPS)).toBeLessThan(0.01);
      expect(await draws(page), 'the typed frame is the first and only paint').toBe(1);
      expect(published(await readoutLog(page))).toEqual([label(72)]);
      expect((await elapsed(video)).paused).toBe(true);
      expect(await focusedTestId(page), 'focus returns to the control').toBe('viewer-frame-goto');
      expect(v.seen.sidecar).toBe(1);

      // First and last, with the verified bounds shown while editing.
      await gotoButton(page).click();
      await expect(page.getByTestId('viewer-frame-range')).toHaveText('0–143');
      await expect(frameInput(page)).toHaveAttribute('aria-describedby', 'viewer-frame-range');
      await frameInput(page).fill('0');
      await frameInput(page).press('Enter');
      await expectFrame(page, 0);
      await gotoButton(page).click();
      await frameInput(page).fill('143');
      await frameInput(page).press('Enter');
      await expectFrame(page, N - 1);
      await expect(gotoButton(page)).toHaveAttribute('aria-label', 'Go to frame, now on frame 143 of 144');
      console.log(`EXACT-729 ${browserName} goto-desktop`, JSON.stringify({ seen: v.seen, draws: await draws(page) }));
    });

    inBrowser(browserName, 'invalid values keep the text and focus with an accessible error and change nothing; typed keys run no shortcut; Escape cancels to the opener; shortcuts work after', 120_000, async (page) => {
      await page.setViewportSize({ width: 1440, height: 900 });
      await countReviewDraws(page);
      await routeViewer(page, { value: 'ok' });
      const video = await openFixtureViewer(page);
      await parkAt(video, 1.0);
      await chooseFrameReview(page);
      await expectFrame(page, 24);
      await countSeeks(video);
      const d0 = await draws(page);
      await gotoButton(page).click();
      for (const bad of ['', '   ', '-1', '1.5', '1e2', '+3', '0x10', '9007199254740993']) {
        await frameInput(page).fill(bad);
        await frameInput(page).press('Enter');
        await expect(frameError(page), `"${bad}"`).toHaveText(FORMAT_ERROR);
        await expect(frameError(page)).toHaveAttribute('role', 'alert');
        await expect(frameInput(page)).toHaveValue(bad);
        await expect(frameInput(page)).toBeFocused();
        await expect(frameInput(page)).toHaveAttribute('aria-invalid', 'true');
        await expect(frameInput(page)).toHaveAttribute('aria-describedby', 'viewer-frame-error');
      }
      await frameInput(page).fill('144');
      await frameInput(page).press('Enter');
      await expect(frameError(page)).toHaveText(rangeError(N - 1));
      const eb = await errorBox(page);
      expect(eb.left >= 0 && eb.right <= eb.vw && eb.hit, `error readable ${JSON.stringify(eb)}`).toBe(true);
      // Keys typed into the field are text, not viewer shortcuts (Space
      // would play and leave review, K would pause).
      await frameInput(page).fill('');
      await frameInput(page).pressSequentially('1 k');
      await expect(frameInput(page)).toHaveValue('1 k');
      expect((await elapsed(video)).paused).toBe(true);
      expect(await reviewCanvasState(page)).toEqual({ visible: true, ordinal: 24 });
      expect(await draws(page), 'nothing painted').toBe(d0);
      expect(await seeks(video), 'nothing seeked').toBe(0);
      // Escape cancels: no seek, the opener has focus, the viewer stays.
      await page.keyboard.press('Escape');
      await expect(frameInput(page)).toHaveCount(0);
      await expect(gotoButton(page)).toBeFocused();
      await expectFrame(page, 24);
      await expect(page.getByTestId('viewer-scrubber')).toBeVisible();
      expect(await seeks(video)).toBe(0);
      // The ordinary frame keys still work.
      await page.keyboard.press('ArrowRight');
      await expectFrame(page, 25);
      console.log(`EXACT-729 ${browserName} goto-invalid`, JSON.stringify({ errorBox: eb }));
    });

    inBrowser(browserName, 'a valid-format frame beyond the not-yet-known count: verified, refused with the real bounds, nothing painted, playback resumes where it was', 120_000, async (page) => {
      await page.setViewportSize({ width: 1440, height: 900 });
      await countReviewDraws(page);
      const v = await routeViewer(page, { value: 'ok' });
      const video = await openFixtureViewer(page);
      await parkAt(video, 1.0);
      await page.getByTestId('viewer-transport-play').click();
      await expect.poll(async () => (await elapsed(video)).paused).toBe(false);
      const t0 = (await elapsed(video)).t;
      await gotoButton(page).click();
      await frameInput(page).fill('000500');
      await frameInput(page).press('Enter');
      // The field comes back with the submitted text, verbatim, and the
      // verified bounds.
      await expect(frameError(page)).toHaveText(rangeError(N - 1), { timeout: 15_000 });
      await expect(frameInput(page)).toHaveValue('000500');
      await expect(frameInput(page)).toBeFocused();
      await expect(page.getByTestId('viewer-frame-range')).toHaveText('0–143');
      expect(await draws(page)).toBe(0);
      await expect(readout(page)).toHaveCount(0);
      expect(await reviewCanvasState(page)).toEqual({ visible: false, ordinal: null });
      await expect.poll(async () => (await elapsed(video)).paused, { message: 'playing again' }).toBe(false);
      expect((await elapsed(video)).t).toBeGreaterThanOrEqual(t0);
      expect(v.seen.sidecar).toBe(1);
      // A frame inside the now-known bounds works from here.
      await frameInput(page).fill('143');
      await frameInput(page).press('Enter');
      await expectFrame(page, N - 1);
      console.log(`EXACT-729 ${browserName} goto-beyond`, JSON.stringify({ t0, seen: v.seen }));
    });

    inBrowser(browserName, 'a missing timing sidecar: the typed request falls back to the time controls with the short status and no frame number', 90_000, async (page) => {
      await page.setViewportSize({ width: 1440, height: 900 });
      await routeViewer(page, { value: 'missing' });
      const video = await openFixtureViewer(page);
      await parkAt(video, 1.3);
      await gotoButton(page).click();
      await frameInput(page).fill('10');
      await frameInput(page).press('Enter');
      await expect(page.getByTestId('viewer-frame-status')).toHaveText("Frame review isn't available for this video", { timeout: 15_000 });
      await expect(readout(page)).toHaveCount(0);
      await expect(gotoButton(page)).toHaveText('Go to frame');
      expect((await elapsed(video)).paused, 'previously paused media stays paused').toBe(true);
      expect(await reviewCanvasState(page)).toEqual({ visible: false, ordinal: null });
      const before = (await elapsed(video)).t;
      await page.keyboard.press('ArrowRight');
      await expect.poll(async () => (await elapsed(video)).t).toBeGreaterThan(before + 0.5);
      console.log(`EXACT-729 ${browserName} goto-missing`, 'fallback');
    });

    inBrowser(browserName, 'held decodes: a key after a typed frame and a typed frame after a pointer press each win; the superseded frame never paints', 120_000, async (page) => {
      await page.setViewportSize({ width: 1440, height: 900 });
      await countReviewDraws(page);
      const gate = rangeGate();
      await routeViewer(page, { value: 'ok' }, undefined, { gate });
      const video = await openFixtureViewer(page);
      await parkAt(video, 0.2);
      await chooseFrameReview(page);
      await expectFrame(page, 4);
      await recordReadout(page);
      await countSeeks(video);

      // Typed 100 (an unread GOP) held, then ArrowRight: 101 wins.
      gate.held = true;
      const d0 = await draws(page);
      await gotoButton(page).click();
      await frameInput(page).fill('100');
      await frameInput(page).press('Enter');
      await expect.poll(() => gate.waiting, { message: 'the typed decode is held' }).toBeGreaterThan(0);
      await expect(gotoButton(page)).toBeFocused();
      await page.keyboard.press('ArrowRight');
      expect(gate.waiting).toBeGreaterThan(0);
      await expect(readout(page)).toHaveText(label(4));
      expect(await draws(page)).toBe(d0);
      gate.release();
      await expectFrame(page, 101);
      await expect.poll(async () => Math.abs((await elapsed(video)).t - 101 / FPS)).toBeLessThan(0.01);
      expect(published(await readoutLog(page))).toEqual([label(4), label(101)]);
      expect(await draws(page) - d0).toBe(1);

      // Pointer press on 60 (an unread GOP) held, then typed 20: 20 wins.
      await recordReadout(page);
      gate.held = true;
      const d1 = await draws(page);
      const p60 = await railPoint(page, 2.52);
      await page.mouse.click(p60.x, p60.y);
      await expect.poll(() => gate.waiting, { message: 'the pointer decode is held' }).toBeGreaterThan(0);
      await gotoButton(page).click();
      await frameInput(page).fill('20');
      await frameInput(page).press('Enter');
      expect(gate.waiting).toBeGreaterThan(0);
      await expect(readout(page)).toHaveText(label(101));
      expect(await draws(page)).toBe(d1);
      gate.release();
      await expectFrame(page, 20);
      await expect.poll(async () => Math.abs((await elapsed(video)).t - 20 / FPS)).toBeLessThan(0.01);
      expect(published(await readoutLog(page))).toEqual([label(101), label(20)]);
      expect(await draws(page) - d1).toBe(1);
      console.log(`EXACT-729 ${browserName} goto-held`, JSON.stringify({ seeks: await seeks(video) }));
    });

    inBrowser(browserName, 'phone 390: the control sits on the clock row, editing keeps Playback settings and Fullscreen usable, a typed frame paints, the error stays on screen', 120_000, async (page) => {
      await page.setViewportSize({ width: 390, height: 844 });
      await routeViewer(page, { value: 'ok' });
      const video = await openFixtureViewer(page);
      await parkAt(video, 0.5);
      const g = await gotoButton(page).evaluate((el) => { const r = el.getBoundingClientRect(); return { left: Math.round(r.left), right: Math.round(r.right), mid: Math.round(r.top + r.height / 2), h: Math.round(r.height) }; });
      const timeMid = await page.getByTestId('viewer-transport-time').first().evaluate((el) => { const r = el.getBoundingClientRect(); return Math.round(r.top + r.height / 2); });
      expect(g.right).toBeLessThanOrEqual(390);
      expect(g.h, 'a 36px touch target').toBeGreaterThanOrEqual(36);
      expect(Math.abs(g.mid - timeMid), 'on the clock row').toBeLessThanOrEqual(4);
      await gotoButton(page).click();
      await expect(frameInput(page)).toBeFocused();
      const editing = await transportGeometry(page);
      assertReachable(editing, '390 editing');
      const ib = await frameInput(page).evaluate((el) => { const r = el.getBoundingClientRect(); return { left: Math.round(r.left), right: Math.round(r.right) }; });
      expect(ib.left >= 0 && ib.right <= 390).toBe(true);
      await frameInput(page).fill('48');
      await frameInput(page).press('Enter');
      await expectFrame(page, 48);
      await gotoButton(page).click();
      await frameInput(page).fill('999');
      await frameInput(page).press('Enter');
      await expect(frameError(page)).toHaveText(rangeError(N - 1));
      const eb = await errorBox(page);
      expect(eb.left >= 0 && eb.right <= eb.vw && eb.hit, `error readable ${JSON.stringify(eb)}`).toBe(true);
      await page.keyboard.press('Escape');
      await expect(gotoButton(page)).toBeFocused();
      console.log(`EXACT-729 ${browserName} goto-phone`, JSON.stringify({ goto: g, input: ib, editing: editing.transport, errorBox: eb }));
    });
  });
}

// ---------------------------------------------------------------------------
// #729 C1: a refused typed frame leaves ordinary playback as it was.
// ---------------------------------------------------------------------------

const UNAVAILABLE = "Frame review isn't available for this video";

for (const browserName of ['playwright-chromium', 'chrome'] as const) {
  test.describe(`#729 direct frame counter C1, ${browserName}`, () => {
    // missing: the sidecar answers 404 (the open fails).
    // vfr: a 25/1 grid passes the open (only the first timestamp is
    // checked) and the typed frame 19 (0.76 s, between real 24 fps
    // frames) is refused at its first decode.
    for (const mode of ['missing', 'vfr'] as const) {
      inBrowser(browserName, `while playing, a typed frame refused (${mode}) keeps playing from where it was: no paint, no target seek, the unavailable status stays`, 90_000, async (page) => {
        await page.setViewportSize({ width: 1440, height: 900 });
        await countReviewDraws(page);
        const v = await routeViewer(page, { value: mode });
        const video = await openFixtureViewer(page);
        await parkAt(video, 1.0);
        await page.getByTestId('viewer-transport-play').click();
        await expect.poll(async () => (await elapsed(video)).paused).toBe(false);
        const t0 = (await elapsed(video)).t;
        await gotoButton(page).click();
        await frameInput(page).fill('19');
        await frameInput(page).press('Enter');
        await expect(page.getByTestId('viewer-frame-status')).toHaveText(UNAVAILABLE, { timeout: 15_000 });
        await expect.poll(async () => (await elapsed(video)).paused, { message: 'playing again' }).toBe(false);
        // Never seeked to the target (0.79 s), never painted.
        const a = await elapsed(video);
        expect(a.t, 'continues from where it was').toBeGreaterThanOrEqual(t0);
        expect(await draws(page)).toBe(0);
        expect(await reviewCanvasState(page)).toEqual({ visible: false, ordinal: null });
        await expect(readout(page)).toHaveCount(0);
        // The status survives our own restore of playback.
        await expect(page.getByTestId('viewer-frame-status')).toHaveText(UNAVAILABLE);
        if (mode === 'vfr') expect(v.probes(), 'the decoder opened before the refusal').toBeGreaterThan(0);
        console.log(`EXACT-729 ${browserName} refused-while-playing-${mode}`, JSON.stringify({ t0, after: a, probes: v.probes(), sidecar: v.seen.sidecar }));
      });
    }

    inBrowser(browserName, 'a late refusal after the user paused does not resume; a later edit supersedes an old out-of-range answer', 90_000, async (page) => {
      await page.setViewportSize({ width: 1440, height: 900 });
      await countReviewDraws(page);
      let release!: () => void;
      const held = new Promise<void>((r) => (release = r));
      const v = await routeViewer(page, { value: 'missing' }, { sidecar: held });
      const video = await openFixtureViewer(page);
      await parkAt(video, 1.0);
      await page.getByTestId('viewer-transport-play').click();
      await expect.poll(async () => (await elapsed(video)).paused).toBe(false);
      await gotoButton(page).click();
      await frameInput(page).fill('19');
      await frameInput(page).press('Enter');
      await expect.poll(() => v.seen.sidecar).toBe(1);
      await expect(gotoButton(page)).toBeFocused();
      await page.keyboard.press('k'); // the user pauses while it opens
      release();
      await expect(page.getByTestId('viewer-frame-status')).toHaveText(UNAVAILABLE, { timeout: 15_000 });
      expect((await elapsed(video)).paused, 'the user pause wins').toBe(true);
      expect(await draws(page)).toBe(0);
      console.log(`EXACT-729 ${browserName} late-refusal-after-pause`, JSON.stringify(await elapsed(video)));
    });

    inBrowser(browserName, 'a new edit during a first open: the old out-of-range answer never rewrites it', 90_000, async (page) => {
      await page.setViewportSize({ width: 1440, height: 900 });
      let release!: () => void;
      const held = new Promise<void>((r) => (release = r));
      const v = await routeViewer(page, { value: 'ok' }, { sidecar: held });
      const video = await openFixtureViewer(page);
      await parkAt(video, 1.0);
      await gotoButton(page).click();
      await frameInput(page).fill('000500');
      await frameInput(page).press('Enter');
      await expect.poll(() => v.seen.sidecar).toBe(1);
      await gotoButton(page).click();
      await frameInput(page).fill('12');
      release();
      // The verified out-of-range answer for 000500 arrives; the new draft
      // stays untouched, with no error.
      await expect.poll(async () => (await page.getByTestId('viewer-frame-range').count()), { timeout: 15_000 }).toBe(1);
      await expect(frameInput(page)).toHaveValue('12');
      await expect(frameError(page)).toHaveCount(0);
      await expect(frameInput(page)).toBeFocused();
      await frameInput(page).press('Enter');
      await expectFrame(page, 12);
      console.log(`EXACT-729 ${browserName} new-edit-supersedes`, JSON.stringify({ sidecar: v.seen.sidecar, t: (await elapsed(video)).t }));
    });
  });
}

// ---------------------------------------------------------------------------
// #729 C2: a replacing typed request carries the user's pause.
// ---------------------------------------------------------------------------

for (const browserName of ['playwright-chromium', 'chrome'] as const) {
  test.describe(`#729 direct frame counter C2, ${browserName}`, () => {
    // second: how the replacing request is refused. missing: its sidecar
    // is 404. range: 500 is beyond the verified 144. vfr: a 25/1 grid
    // refuses frame 20 (0.8 s) at its first decode.
    const cases: Array<{ second: 'missing' | 'range' | 'vfr'; pause: boolean }> = [
      { second: 'missing', pause: true },
      { second: 'range', pause: true },
      { second: 'vfr', pause: true },
      { second: 'missing', pause: false },
    ];
    for (const { second, pause } of cases) {
      inBrowser(browserName, `held first request, ${pause ? 'a user Pause, ' : ''}then a replacing request refused (${second}): ${pause ? 'stays paused' : 'playback resumes'}, no paint`, 90_000, async (page) => {
        await page.setViewportSize({ width: 1440, height: 900 });
        await countReviewDraws(page);
        const timing = { value: 'missing' as TimingMode };
        const v = await routeViewer(page, timing);
        // Hold only the FIRST sidecar request; later ones pass straight on
        // (registered after routeViewer's handler, so it runs first).
        let release!: () => void;
        const held = new Promise<void>((r) => (release = r));
        let sidecarRequests = 0;
        let firstDone!: () => void;
        const firstSettled = new Promise<void>((r) => (firstDone = r));
        await page.route((u) => u.pathname === `/api/v1/assets/${FAKE_ASSET}/variants/review-timing-v1.json`, async (r) => {
          sidecarRequests++;
          const first = sidecarRequests === 1;
          if (first) await held;
          // The superseded first fetch was aborted by the page; its late
          // answer may have nowhere to go.
          await r.fallback().catch(() => undefined);
          if (first) firstDone();
        });
        const video = await openFixtureViewer(page);
        await parkAt(video, 1.0);
        await page.getByTestId('viewer-transport-play').click();
        await expect.poll(async () => (await elapsed(video)).paused).toBe(false);
        await gotoButton(page).click();
        await frameInput(page).fill('19');
        await frameInput(page).press('Enter');
        await expect.poll(() => sidecarRequests, { message: 'the first request is held' }).toBe(1);
        if (pause) {
          await expect(gotoButton(page)).toBeFocused();
          await page.keyboard.press('k');
          expect((await elapsed(video)).paused).toBe(true);
        }
        const t1 = (await elapsed(video)).t;
        timing.value = second === 'range' ? 'ok' : second;
        await gotoButton(page).click();
        await frameInput(page).fill(second === 'range' ? '500' : '20');
        await frameInput(page).press('Enter');
        if (second === 'range') {
          await expect(frameError(page)).toHaveText(rangeError(N - 1), { timeout: 15_000 });
          await expect(frameInput(page)).toHaveValue('500');
        } else {
          await expect(page.getByTestId('viewer-frame-status')).toHaveText(UNAVAILABLE, { timeout: 15_000 });
        }
        release(); // the superseded first response lands late
        if (pause) {
          // Deterministic: the refusal has been reported; give the late
          // first response its round trip, then the pause must hold.
          await firstSettled;
          await page.evaluate(() => new Promise((r) => requestAnimationFrame(() => requestAnimationFrame(r))));
          const a = await elapsed(video);
          expect(a.paused, 'the user pause wins over the refusal').toBe(true);
          expect(Math.abs(a.t - t1), 'no seek').toBeLessThan(0.05);
        } else {
          await expect.poll(async () => (await elapsed(video)).paused, { message: 'playing again' }).toBe(false);
          expect((await elapsed(video)).t).toBeGreaterThanOrEqual(t1);
        }
        expect(await draws(page), 'nothing painted').toBe(0);
        expect(await reviewCanvasState(page)).toEqual({ visible: false, ordinal: null });
        await expect(readout(page)).toHaveCount(0);
        if (second !== 'range') await expect(page.getByTestId('viewer-frame-status')).toHaveText(UNAVAILABLE);
        console.log(`EXACT-729 ${browserName} replace-${second}-${pause ? 'paused' : 'playing'}`, JSON.stringify({ t1, after: await elapsed(video), sidecarRequests, seen: v.seen }));
      });
    }
  });
}
