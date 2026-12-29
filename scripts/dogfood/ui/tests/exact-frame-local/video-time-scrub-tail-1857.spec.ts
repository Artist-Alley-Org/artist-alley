// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// #1857: a time seek past the last picture must show the last picture.
//
// Sound can outlast the picture, and the viewer's 1 ms timeline can round
// up to the exact end of the video. Chromium draws nothing for a seek at or
// past the end of the VIDEO track, so the picture from before the seek
// stayed on screen.
//
// Fixtures. Generated here with FFmpeg into a temp directory, never
// committed: grey 160x96 frames, each carrying its own ordinal as 8
// black/white bars, so a test reads the painted frame from pixels.
//   tail: 144 frames at 24 fps (6 s) with 14 s of digital silence.
//   vfr:  the same frames with uneven durations and no audio track; it has
//         no review timing, and its length rounds up on the 1 ms timeline.
// Both are packaged like the worker's previews (MPEG-TS, 4 s segments) and
// served, with the original file, by browser routes: no upload, no stored
// data. The sound is silence, so these tests check positions, pictures and
// play state, not what a person hears.
//
// LOCAL OPT-IN ONLY, like its neighbour: it needs FFmpeg on the machine.
// Run it from scripts/dogfood/ui:
//   STUDIO_A_HOST=http://localhost:5200 npx playwright test -c playwright.exact-frame-local.config.ts video-time-scrub-tail-1857

import { test, expect, chromium, type Page } from '@playwright/test';
import { spawnSync } from 'node:child_process';
import { createHash } from 'node:crypto';
import { existsSync, mkdirSync, mkdtempSync, readFileSync, rmSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { ADMIN_STATE_PATH } from '../../helpers/auth';

test.use({ storageState: ADMIN_STATE_PATH });

const W = 160, H = 96, N = 144, LAST = N - 1;
const PICTURE_SECONDS = 6;

interface Clip { id: string; dir: string; bytes: Buffer; hash: string; timing: Record<string, unknown> | null }
let dir = '';
let tail: Clip;
let vfr: Clip;

function run(bin: string, args: string[], input?: Buffer): string {
  const r = spawnSync(bin, args, { input, maxBuffer: 1 << 28 });
  if (r.status !== 0) throw new Error(`${bin}: ${r.stderr}`);
  return r.stdout.toString();
}

function rawFrames(): Buffer {
  const buf = Buffer.alloc(W * H * N, 128);
  for (let k = 0; k < N; k++)
    for (let b = 0; b < 8; b++)
      for (let y = 8; y < 88; y++) {
        const at = (k * H + y) * W + 8 + b * 18;
        buf.fill((k >> (7 - b)) & 1 ? 235 : 16, at, at + 14);
      }
  return buf;
}

function buildClip(name: 'tail' | 'vfr', id: string): Clip {
  const d = join(dir, name);
  mkdirSync(join(d, 'src'), { recursive: true });
  const file = join(d, 'original.mp4');
  const sound = name === 'tail';
  run('ffmpeg', [
    '-v', 'error', '-y', '-f', 'rawvideo', '-pix_fmt', 'gray', '-s', `${W}x${H}`, '-r', '24', '-i', '-',
    ...(sound
      ? ['-f', 'lavfi', '-t', '14', '-i', 'anullsrc=r=48000:cl=stereo', '-c:a', 'aac']
      // Durations cycle through 1, 1, 4 and 2 ticks of 1/24 s.
      : ['-an', '-vf', "settb=1/24,setpts='8*floor(N/4)+gte(mod(N,4),1)+gte(mod(N,4),2)+4*gte(mod(N,4),3)'", '-fps_mode', 'passthrough', '-enc_time_base', '1/24']),
    '-c:v', 'libx264', '-pix_fmt', 'yuv420p', '-profile:v', 'high', '-bf', '2', '-g', '48', '-keyint_min', '48',
    '-sc_threshold', '0', '-crf', '18', '-movflags', '+faststart', file,
  ], rawFrames());
  // The worker's preview settings (app/internal/preview/video.go).
  run('ffmpeg', [
    '-v', 'error', '-y', '-i', file, '-c:v', 'libx264', '-b:v', '1000k', '-profile:v', 'main', '-pix_fmt', 'yuv420p',
    '-g', '60', '-keyint_min', '60', '-sc_threshold', '0', ...(sound ? ['-c:a', 'aac', '-b:a', '96k'] : ['-an']),
    '-hls_time', '4', '-hls_playlist_type', 'vod', '-hls_segment_filename', join(d, 'src', 'seg%05d.ts'),
    '-f', 'hls', join(d, 'src', 'playlist.m3u8'),
  ]);
  const j = JSON.parse(run('ffprobe', [
    '-v', 'error', '-select_streams', 'v:0', '-show_entries', 'stream=time_base,r_frame_rate:frame=pts', '-of', 'json', file,
  ]));
  expect(j.frames).toHaveLength(N);
  const ratio = (s: string) => { const [num, den] = s.split('/').map(Number); return { num, den }; };
  const bytes = readFileSync(file);
  const hash = createHash('sha256').update(bytes).digest('hex');
  return {
    id, dir: d, bytes, hash,
    timing: sound ? {
      version: 1, source_file_hash: hash, basis: 'original', provenance: 'source_frame_pts',
      frame_rate: ratio(j.streams[0].r_frame_rate), frame_count: N,
      time_base: ratio(j.streams[0].time_base), first_pts: j.frames[0].pts,
    } : null,
  };
}

test.beforeAll(() => {
  dir = mkdtempSync(join(tmpdir(), 'aa-1857-'));
  tail = buildClip('tail', '00000000-0000-4000-8000-000000001857');
  vfr = buildClip('vfr', '00000000-0000-4000-8000-000000011857');
});
test.afterAll(() => {
  if (dir) rmSync(dir, { recursive: true, force: true });
});

/** Serve a clip as a viewer asset and open it, paused. */
async function openClip(page: Page, clip: Clip) {
  await page.setViewportSize({ width: 1440, height: 900 });
  const res = await page.request.get('/api/v1/posts?kind=video&limit=20');
  type M = { restricted?: boolean; asset?: { id: string } };
  const posts = ((await res.json()).items ?? []) as Array<{ members?: M[] }>;
  const template = posts.flatMap((p) => p.members ?? []).find((m) => !m.restricted && m.asset?.id)?.asset;
  expect(template, 'a seeded video to shape the fixture record').toBeTruthy();
  const real = await (await page.request.get(`/api/v1/assets/${template!.id}`)).json();
  const base = `/api/v1/assets/${clip.id}`;
  await page.route((u) => u.pathname === base, (r) => r.fulfill({ json: {
    ...real, id: clip.id, title: 'time scrub fixture 1857', file_hash: clip.hash, file_extension: 'mp4',
    original_basename: 'time-scrub-1857.mp4', restricted: false, subtitle_tracks: [], processing_status: 'ready',
  } }));
  await page.route((u) => u.pathname.startsWith(`${base}/variants/`), (r) => {
    const name = new URL(r.request().url()).pathname.slice(`${base}/variants/`.length);
    if (name === 'hls/master.m3u8')
      return r.fulfill({ contentType: 'application/vnd.apple.mpegurl', body: `#EXTM3U\n#EXT-X-VERSION:6\n#EXT-X-STREAM-INF:BANDWIDTH=1300000,RESOLUTION=${W}x${H}\nsrc/playlist.m3u8\n` });
    if (name === 'review-timing-v1.json' && clip.timing) return r.fulfill({ json: clip.timing });
    const hls = /^hls\/(src\/(?:playlist\.m3u8|seg\d+\.ts))$/.exec(name);
    if (hls && existsSync(join(clip.dir, hls[1])))
      return r.fulfill({ contentType: name.endsWith('.ts') ? 'video/mp2t' : 'application/vnd.apple.mpegurl', body: readFileSync(join(clip.dir, hls[1])) });
    return r.fulfill({ status: 404, json: { error: 'not found' } });
  });
  // The original, for Frame review: single ranges, strong ETag, digest.
  await page.route((u) => u.pathname === `${base}/file`, (r) => {
    const m = /^bytes=(\d+)-(\d*)$/.exec(r.request().headers()['range'] ?? '');
    const total = clip.bytes.length;
    const [a, b] = m ? [Number(m[1]), m[2] === '' ? total - 1 : Math.min(Number(m[2]), total - 1)] : [0, total - 1];
    return r.fulfill({
      status: m ? 206 : 200, body: clip.bytes.subarray(a, b + 1),
      headers: {
        'Content-Type': 'video/mp4', ETag: `"${clip.hash.slice(0, 16)}"`, 'Accept-Ranges': 'bytes',
        'Repr-Digest': `sha-256=:${Buffer.from(clip.hash, 'hex').toString('base64')}:`,
        ...(m ? { 'Content-Range': `bytes ${a}-${b}/${total}` } : {}),
      },
    }).catch(() => undefined);
  });
  await page.goto(`/assets/${clip.id}`);
  const video = page.locator('video').first();
  // The last segment is in: the length covers the whole clip.
  await expect.poll(() => video.evaluate((v) => (v as HTMLVideoElement).duration), { timeout: 30_000 }).toBeGreaterThan(clip === tail ? 14 : 12);
  expect(await video.evaluate((v) => (v as HTMLVideoElement).currentSrc), 'the preview plays through hls.js').toMatch(/^blob:/);
  if (!(await state(page)).paused) await page.getByTestId('viewer-transport-play').click();
  await expect.poll(async () => (await state(page)).paused).toBe(true);
}

/** The element, the shown time, and the ordinal in the painted pixels. */
function state(page: Page) {
  return page.evaluate(() => {
    const v = document.querySelector('video')!;
    const c = document.createElement('canvas');
    c.width = 160; c.height = 96;
    const g = c.getContext('2d')!;
    g.drawImage(v, 0, 0, 160, 96);
    let painted = 0;
    for (let b = 0; b < 8; b++) painted = (painted << 1) | (g.getImageData(8 + b * 18 + 7, 48, 1, 1).data[0] > 128 ? 1 : 0);
    const rail = document.querySelector('[data-testid="viewer-scrubber"]')!;
    return {
      painted, time: v.currentTime, duration: v.duration, seeking: v.seeking, paused: v.paused, ended: v.ended,
      shown: Number(rail.getAttribute('aria-valuenow')),
    };
  });
}

async function rail(page: Page) {
  const b = (await page.getByTestId('viewer-scrubber').boundingBox())!;
  return (fraction: number) => [b.x + b.width * fraction, b.y + b.height / 2] as const;
}

/** Click the rail and return the time that position stands for. */
async function clickAt(page: Page, seconds: number) {
  const at = await rail(page);
  await page.mouse.click(...at(seconds / (await state(page)).duration));
}

/** The seek has ended at `seconds`, shown and real, on picture `k`. */
async function expectAt(page: Page, seconds: number, k: number | ((painted: number) => boolean)) {
  await expect.poll(async () => {
    const s = await state(page);
    return !s.seeking && Math.abs(s.time - seconds) < 0.03 && Math.abs(s.shown - seconds) < 0.03
      && (typeof k === 'number' ? s.painted === k : k(s.painted)) ? 'there' : JSON.stringify(s);
  }).toBe('there');
}

/** Pictures near a time: a preview runs up to 3 frames behind its clock. */
const near = (seconds: number) => (painted: number) => painted <= seconds * 24 && painted >= seconds * 24 - 3;

function inBrowser(name: 'playwright-chromium' | 'chrome', title: string, body: (page: Page) => Promise<void>) {
  test(title, async ({ page, browser }) => {
    test.setTimeout(90_000);
    if (name === 'playwright-chromium') return body(page);
    // Optional cross-check: skipped, not failed, when Chrome is absent.
    let b;
    try {
      b = await chromium.launch({ channel: 'chrome' });
    } catch (e) {
      test.skip(true, `Google Chrome not available (optional cross-check): ${String(e).split('\n')[0]}`);
      return;
    }
    try {
      console.log(`#1857 chrome ${b.version()}, chromium ${browser.version()}`);
      const ctx = await b.newContext({ baseURL: test.info().project.use.baseURL, storageState: ADMIN_STATE_PATH, locale: 'en-US' });
      await body(await ctx.newPage());
    } finally {
      await b.close();
    }
  });
}

for (const browserName of ['playwright-chromium', 'chrome'] as const) {
  test.describe(`#1857 time seeks past the last picture, ${browserName}`, () => {
    inBrowser(browserName, 'sound outlasts the picture: a drag to the end and a click into the sound show the last picture at the requested time', async (page) => {
      await openClip(page, tail);
      const { duration } = await state(page);
      for (const steps of [1, 4, 9]) {
        await clickAt(page, 2);
        await expectAt(page, 2, near(2));
        const at = await rail(page);
        await page.mouse.down();
        await page.mouse.move(...at(1), { steps });
        await page.mouse.up();
        await expectAt(page, duration, LAST);
      }
      await clickAt(page, 2);
      await expectAt(page, 2, near(2));
      await clickAt(page, 10);
      await expectAt(page, 10, LAST);
      // The rest of the sound is still there to play, to its own end.
      await page.getByTestId('viewer-transport-play').click();
      await expect.poll(async () => (await state(page)).ended, { timeout: 15_000 }).toBe(true);
      expect((await state(page)).painted).toBe(LAST);
    });

    inBrowser(browserName, 'variable frame rate without sound: a drag to the end shows the last picture', async (page) => {
      await openClip(page, vfr);
      const { duration } = await state(page);
      expect(Math.round(duration * 1000) / 1000, 'the shown length rounds up past the real one').toBeGreaterThan(duration);
      await clickAt(page, 2);
      await expectAt(page, 2, (k) => k < 60);
      const at = await rail(page);
      await page.mouse.down();
      await page.mouse.move(...at(1), { steps: 4 });
      await page.mouse.up();
      await expectAt(page, duration, LAST);
    });

    inBrowser(browserName, 'released while playing: playback continues at the requested time only; a pause and a seek back win', async (page) => {
      await openClip(page, tail);
      await clickAt(page, 2);
      await expectAt(page, 2, near(2));
      // Every position the element had while it was really playing.
      const played = () => page.evaluate(() => {
        const w = window as unknown as { __played: number[] };
        const first = !w.__played;
        w.__played = [];
        if (!first) return;
        const v = document.querySelector('video')!;
        const note = () => { if (!v.paused) w.__played.push(v.currentTime); requestAnimationFrame(note); };
        note();
      });
      const positions = () => page.evaluate(() => (window as unknown as { __played: number[] }).__played);
      const dragPlaying = async () => {
        await page.getByTestId('viewer-transport-play').click();
        await expect.poll(async () => (await state(page)).time).toBeGreaterThan(2.3);
        const at = await rail(page);
        await page.mouse.move(...at(3 / 14));
        await page.mouse.down();
        await played();
        await page.mouse.move(...at(9 / (await state(page)).duration));
        await page.mouse.up();
      };
      await dragPlaying();
      await expect.poll(async () => (await positions()).length, { timeout: 5000 }).toBeGreaterThan(20);
      expect(Math.min(...(await positions())), 'nothing plays before the requested time').toBeGreaterThan(8.95);
      expect((await state(page)).painted).toBe(LAST);

      // Pause straight after the release.
      await page.keyboard.press('k');
      await clickAt(page, 2);
      await expectAt(page, 2, near(2));
      await dragPlaying();
      await page.keyboard.press('k');
      await page.waitForTimeout(600);
      const s = await state(page);
      expect(s.paused).toBe(true);
      expect(s.painted).toBe(LAST);
      expect(s.time).toBeGreaterThan(8.95);

      // A seek back straight after one past the picture.
      await clickAt(page, 12);
      await clickAt(page, 3);
      await expectAt(page, 3, near(3));
      await page.waitForTimeout(600);
      await expectAt(page, 3, near(3));
    });

    inBrowser(browserName, 'no last picture after the first try: the next seek tries again, and a picture that was seen is reused', async (page) => {
      // Records every seek. While `lost` is on, the seek to the last picture
      // lands past the end of the video instead, where the browser finishes
      // seeking and draws nothing: the old picture really stays up.
      await page.addInitScript(() => {
        const w = window as unknown as { __seeks: number[]; __lost: boolean };
        w.__seeks = [];
        w.__lost = false;
        const d = Object.getOwnPropertyDescriptor(HTMLMediaElement.prototype, 'currentTime')!;
        Object.defineProperty(HTMLMediaElement.prototype, 'currentTime', {
          ...d,
          set(t: number) {
            w.__seeks.push(t);
            d.set!.call(this, w.__lost && t > 5.9 && t < 6.5 ? 7 : t);
          },
        });
      });
      const lost = (on: boolean) => page.evaluate((v) => { (window as unknown as { __lost: boolean }).__lost = v; }, on);
      const clear = () => page.evaluate(() => { (window as unknown as { __seeks: number[] }).__seeks = []; });
      /** Seeks to the last picture since the last clear. */
      const tries = () => page.evaluate(() => (window as unknown as { __seeks: number[] }).__seeks.filter((t) => t > 5.9 && t < 6.5).length);
      await openClip(page, tail);
      // Once from a picture at rest, once while an earlier seek is still
      // running, whose picture may arrive during the wait.
      for (const busy of [false, true]) {
        await lost(false);
        await clickAt(page, 2);
        await expectAt(page, 2, near(2));
        await lost(true);
        if (busy) await clickAt(page, 4);
        await clear();
        await clickAt(page, 9);
        await expectAt(page, 9, busy ? (k) => k < LAST : near(2));
        expect(await tries()).toBe(1);

        // No seek back into the picture in between.
        await lost(false);
        await clear();
        await clickAt(page, 11);
        await expectAt(page, 11, LAST);
        expect(await tries(), 'the last picture was never seen, so it is tried again').toBe(1);
      }

      // Now it was seen: further seeks inside the sound go straight there.
      await clear();
      for (const t of [12, 8, 13]) {
        await clickAt(page, t);
        await expectAt(page, t, LAST);
      }
      expect(await tries(), 'a picture that is up is not fetched again').toBe(0);

      // A pause and a seek back win over a try that finds no picture.
      await clickAt(page, 2);
      await expectAt(page, 2, near(2));
      await lost(true);
      await page.getByTestId('viewer-transport-play').click();
      await clickAt(page, 10);
      await page.keyboard.press('k');
      await expect.poll(async () => (await state(page)).time).toBeGreaterThan(9.95);
      await page.waitForTimeout(400);
      const s = await state(page);
      expect(s.paused).toBe(true);
      expect(s.time).toBeLessThan(10.05);
      await clickAt(page, 12);
      await clickAt(page, 3);
      await page.waitForTimeout(600);
      await expectAt(page, 3, near(3));
    });

    inBrowser(browserName, 'controls: Frame review stays exact, also when opened from inside the sound', async (page) => {
      await openClip(page, tail);
      const review = async (k: number) => {
        await page.getByTestId('viewer-transport-settings').click();
        await page.getByTestId('viewer-frame-review').click();
        await expect(page.getByTestId('viewer-frame-readout')).toHaveText(`Frame ${k} of ${N}`, { timeout: 15_000 });
        await expect.poll(() => page.getByTestId('viewer-frame-canvas').evaluate((el) => {
          const g = (el as HTMLCanvasElement).getContext('2d', { willReadFrequently: true })!;
          let v = 0;
          for (let b = 0; b < 8; b++) v = (v << 1) | (g.getImageData(8 + b * 18 + 7, 48, 1, 1).data[0] > 128 ? 1 : 0);
          return v;
        })).toBe(k);
      };
      await clickAt(page, 3.02);
      await expectAt(page, 3.02, near(3.02));
      const from = Math.floor((await state(page)).time * 24);
      await review(from);
      await page.keyboard.press('ArrowRight');
      await expect(page.getByTestId('viewer-frame-readout')).toHaveText(`Frame ${from + 1} of ${N}`);
      // Leave it with Play, seek past the picture, and open it again there.
      await page.keyboard.press('l');
      await page.keyboard.press('k');
      await clickAt(page, 10);
      await review(LAST);
      await page.waitForTimeout(600);
      await expect(page.getByTestId('viewer-frame-readout')).toHaveText(`Frame ${LAST} of ${N}`);
      expect(Math.abs((await state(page)).time - LAST / 24), 'the clock stays on the exact frame').toBeLessThan(0.01);
      expect((await state(page)).time).toBeLessThan(PICTURE_SECONDS);
    });
  });
}
