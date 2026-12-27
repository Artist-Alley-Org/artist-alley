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

/** An observing single-range server for the fixture at the expected path. */
async function serve(page: Page, fx: Fixture, mode: { value: Mode }) {
  const log: Served[] = [];
  const etag = `"${fx.hash.slice(0, 16)}"`;
  await page.route((u) => u.pathname === `/api/v1/assets/${FAKE_ASSET}/file`, async (route: Route) => {
    const req = route.request();
    const range = req.headers()['range'] ?? '';
    const m = /^bytes=(\d+)-(\d+)$/.exec(range);
    const total = fx.bytes.length;
    if (mode.value === 'status200' || !m) {
      log.push({ range, status: 200, bytes: total });
      return route.fulfill({ status: 200, headers: { 'Content-Type': 'video/mp4', ETag: etag, 'Accept-Ranges': 'bytes' }, body: fx.bytes });
    }
    const start = Number(m[1]);
    const end = Math.min(Number(m[2]), total - 1);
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
    return route.fulfill({ status: 206, headers, body });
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
  async getPrimaryVideoTrack() {
    if (g.reads.length) await Promise.all(g.reads.map(([s, e]) => this.o.source.o.read(s, e)));
    return null;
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
    // After the 1-byte probe, two 8-byte reads at once, with maxBytes 10.
    await startOpen(page, { timing: fx.timing, hash: fx.hash, maxBytes: 10, reads: [[10, 18], [20, 28]] });
    const o = await openOutcome(page);
    const served = log.reduce((n, l) => n + l.bytes, 0);
    expect(o.result).toBe('budget');
    expect(served, 'bytes on the wire within the cap').toBeLessThanOrEqual(10);
    expect(log.map((l) => l.range)).toEqual(['bytes=0-0', 'bytes=10-17']);
    expect(o.stub.inputs).toBe(o.stub.disposed);
    console.log('EXACT-729 budget-overlap', JSON.stringify({ ...o, served, ranges: log.map((l) => l.range) }));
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
