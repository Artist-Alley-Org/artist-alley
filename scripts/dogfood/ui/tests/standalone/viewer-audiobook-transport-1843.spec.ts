// viewer-audiobook-transport-1843.spec.ts
//
// #1843: the audiobook transport on phones and desktop.
//
// The audiobook used the old flat transport row: at 390 px its speed
// choices and loop controls ran off the right edge (Loop out ended at
// x = 576). It now uses the compact media transport: play or pause, one
// seek rail with chapter ticks, the elapsed / total clock and labelled
// skips on the bar, with speed, long skips, jump and loop in Playback
// settings (or directly where the bar is wide). The skips are the
// audiobook's own: the configured skip-back and skip-forward intervals
// for a short skip and 30 s for a long one, and each control is labelled
// with exactly the seek it makes.
//
// Fixture: an original, silent, 120 s PCM WAV built here and served at
// the asset's own file URL, with the asset presented as a three-chapter
// M4B audiobook (Opening 0-40 s, Middle 40-80 s, Closing 80-120 s). Any
// readable audio member of a recent post is used as the host record, so
// no seeded UUID is assumed. Every non-GET API request is answered in
// the browser, so nothing is written to the instance.

import type { Browser, BrowserContext, Locator, Page } from '@playwright/test';
import { test, expect } from '../../helpers/test';
import { ADMIN_STATE_PATH } from '../../helpers/auth';

const DURATION_S = 120;
const CHAPTERS = [
  { id: 0, start_s: 0, end_s: 40, title: 'Opening' },
  { id: 1, start_s: 40, end_s: 80, title: 'Middle' },
  { id: 2, start_s: 80, end_s: 120, title: 'Closing' },
];
const AUDIO_EXTS = ['mp3', 'ogg', 'oga', 'opus', 'wav', 'flac', 'm4a', 'aac'];

type Member = { restricted?: boolean; asset?: { id: string; file_extension?: string; file_hash?: string; asset_type?: number } };
type Pick = { postId: string; assetId: string };

async function pickAudio(page: Page): Promise<Pick> {
  for (const q of ['/api/v1/posts?kind=audio&limit=50', '/api/v1/posts?limit=50']) {
    const res = await page.request.get(q);
    expect(res.status()).toBe(200);
    const items = ((await res.json()).items ?? []) as Array<{ id: string; members?: Member[] }>;
    for (const p of items) {
      const m = (p.members ?? []).find(
        (x) => !x.restricted && !!x.asset?.file_hash && AUDIO_EXTS.includes((x.asset.file_extension ?? '').toLowerCase()),
      );
      if (m) return { postId: p.id, assetId: m.asset!.id };
    }
  }
  throw new Error('none of the newest 50 posts has a readable audio member; seed the instance');
}

/** A silent 8-bit mono PCM WAV of `seconds` (original; no recording). */
function silentWav(seconds: number, rate = 8000): Buffer {
  const n = Math.round(seconds * rate);
  const data = Buffer.alloc(n, 128);
  const h = Buffer.alloc(44);
  h.write('RIFF', 0); h.writeUInt32LE(36 + data.length, 4); h.write('WAVE', 8); h.write('fmt ', 12);
  h.writeUInt32LE(16, 16); h.writeUInt16LE(1, 20); h.writeUInt16LE(1, 22); h.writeUInt32LE(rate, 24);
  h.writeUInt32LE(rate, 28); h.writeUInt16LE(1, 32); h.writeUInt16LE(8, 34); h.write('data', 36); h.writeUInt32LE(data.length, 40);
  return Buffer.concat([h, data]);
}
const WAV = silentWav(DURATION_S);

function asAudiobook(a: Record<string, unknown>) {
  a.file_extension = 'm4b';
  a.asset_type = 11;
  const meta = { ...((a.metadata as Record<string, unknown> | null | undefined) ?? {}) };
  meta.audio = { duration_s: DURATION_S, chapters: CHAPTERS, chapter_source: 'embedded', tags: { title: 'Silent chapters fixture' }, has_cover: false };
  a.metadata = meta;
}

type Prefs = { skipBackS?: number; skipFwdS?: number; resumeS?: number; bookmarkS?: number };

/** Present the picked audio member as the silent three-chapter audiobook. */
async function installAudiobook(page: Page, pick: Pick, prefs: Prefs = {}) {
  await page.addInitScript(
    ({ id, prefs }) => {
      const set = (k: string, v: unknown) => localStorage.setItem(k, JSON.stringify(v));
      // A fresh listener unless a case says otherwise.
      localStorage.removeItem(`aa.audiobook.${id}.resume`);
      localStorage.removeItem(`aa.audiobook.${id}.bookmarks`);
      localStorage.removeItem('aa.audiobook.speed');
      localStorage.removeItem('aa.audiobook.skipBackS');
      localStorage.removeItem('aa.audiobook.skipFwdS');
      if (prefs.skipBackS) set('aa.audiobook.skipBackS', prefs.skipBackS);
      if (prefs.skipFwdS) set('aa.audiobook.skipFwdS', prefs.skipFwdS);
      if (prefs.resumeS) set(`aa.audiobook.${id}.resume`, prefs.resumeS);
      if (prefs.bookmarkS)
        set(`aa.audiobook.${id}.bookmarks`, [{ time: prefs.bookmarkS, chapterId: 0, note: '', createdAt: '2026-12-28T00:00:00Z' }]);
    },
    { id: pick.assetId, prefs },
  );
  // Nothing is written: every non-GET API call is answered here.
  await page.route('**/api/**', (route) => {
    const m = route.request().method();
    if (m === 'GET' || m === 'HEAD') return route.fallback();
    return route.fulfill({ status: 204, body: '' });
  });
  await page.route(
    (u) => u.pathname === `/api/v1/assets/${pick.assetId}/file`,
    (route) => {
      const range = route.request().headers()['range'];
      const m = range?.match(/bytes=(\d+)-(\d*)/);
      if (!m) return route.fulfill({ status: 200, contentType: 'audio/wav', body: WAV, headers: { 'accept-ranges': 'bytes' } });
      const start = +m[1];
      const end = m[2] ? Math.min(+m[2], WAV.length - 1) : WAV.length - 1;
      return route.fulfill({
        status: 206, contentType: 'audio/wav', body: WAV.subarray(start, end + 1),
        headers: { 'accept-ranges': 'bytes', 'content-range': `bytes ${start}-${end}/${WAV.length}` },
      });
    },
  );
  await page.route(
    (u) => u.pathname === `/api/v1/assets/${pick.assetId}`,
    async (route) => {
      if (route.request().method() !== 'GET') return route.fallback();
      // A request the page cancels mid-fetch (a remount) is already gone.
      try {
        const r = await route.fetch();
        const json = (await r.json()) as Record<string, unknown>;
        asAudiobook(json);
        await route.fulfill({ response: r, json });
      } catch { /* cancelled by the page */ }
    },
  );
  await page.route(
    (u) => u.pathname === `/api/v1/posts/${pick.postId}`,
    async (route) => {
      if (route.request().method() !== 'GET') return route.fallback();
      try {
        const r = await route.fetch();
        const body = (await r.json()) as { cover_asset_id?: string; members?: Member[] };
        body.cover_asset_id = pick.assetId;
        for (const m of body.members ?? []) if (m.asset?.id === pick.assetId) asAudiobook(m.asset as Record<string, unknown>);
        await route.fulfill({ response: r, json: body });
      } catch { /* cancelled by the page */ }
    },
  );
}

type Viewport = { name: string; width: number; height: number; touch: boolean };
const PHONE = { name: 'phone 390x844', width: 390, height: 844, touch: true };
const LANDSCAPE = { name: 'phone landscape 844x390', width: 844, height: 390, touch: true };
const DESKTOP = { name: 'desktop 1920x1080', width: 1920, height: 1080, touch: false };

async function newContext(browser: Browser, vp: Viewport, theme: 'light' | 'dark' = 'dark'): Promise<BrowserContext> {
  const ctx = await browser.newContext({
    storageState: ADMIN_STATE_PATH,
    viewport: { width: vp.width, height: vp.height },
    hasTouch: vp.touch,
    isMobile: vp.touch,
    colorScheme: theme,
  });
  const baseURL = (test.info().project.use as { baseURL?: string }).baseURL ?? '';
  await ctx.addCookies([{ name: 'aa_theme', value: theme, url: baseURL, sameSite: 'Lax' }]);
  return ctx;
}
async function closeOwned(ctx: BrowserContext) {
  for (const p of ctx.pages()) await p.unrouteAll({ behavior: 'wait' }).catch(() => undefined);
  await ctx.close();
}

async function openAudiobook(page: Page, entry: 'asset' | 'post', pick: Pick) {
  await page.goto(entry === 'post' ? `/?post=${pick.postId}` : `/assets/${pick.assetId}`);
  const dialog = page.getByTestId('asset-playlist');
  await expect(dialog).toBeVisible();
  const audio = dialog.locator('audio').first();
  await expect
    .poll(() => audio.evaluate((a) => ((a as HTMLAudioElement).readyState >= 1 ? (a as HTMLAudioElement).duration : 0)), {
      timeout: 30_000,
      message: 'the silent audiobook did not load',
    })
    .toBeGreaterThan(DURATION_S - 1);
  await expect(dialog.getByText(/^Ch\s*\d\/3$/).first()).toBeVisible();
  return { dialog, audio };
}

const now = (audio: Locator) => audio.evaluate((a) => (a as HTMLAudioElement).currentTime);
const paused = (audio: Locator) => audio.evaluate((a) => (a as HTMLAudioElement).paused);
async function expectTime(audio: Locator, s: number, why: string, tol = 0.05) {
  let last = NaN;
  await expect
    .poll(async () => { last = await now(audio); return Math.abs(last - s) < tol; }, { message: `${why}: expected ${s} s`, timeout: 5_000 })
    .toBe(true)
    .catch((e: Error) => { throw new Error(`${why}: expected ${s} s, the audio is at ${last.toFixed(3)} s\n${e.message}`); });
}
async function setTime(audio: Locator, s: number) {
  await audio.evaluate((a, s) => { (a as HTMLAudioElement).currentTime = s; }, s);
  await expectTime(audio, s, 'setup');
}

/** Every visible control of the viewer lies inside the viewport, and
 *  neither the viewer nor the transport scrolls sideways. Controls inside
 *  a deliberate horizontal scroller (the post's member strip) are out of
 *  scope: that strip scrolls by design. The old transport row was not a
 *  scroller, so its overflow is caught. */
async function expectNoOverflow(_page: Page, dialog: Locator, vp: Viewport, where: string) {
  const out = await dialog.evaluate((root, w) => {
    const bad: string[] = [];
    const inScroller = (el: HTMLElement) => {
      for (let a = el.parentElement; a && a !== root; a = a.parentElement) {
        const ox = getComputedStyle(a).overflowX;
        if (ox === 'auto' || ox === 'scroll') return true;
      }
      return false;
    };
    for (const el of root.querySelectorAll<HTMLElement>('button, [role="slider"], input, select, a[href]')) {
      const r = el.getBoundingClientRect();
      if (r.width === 0 || r.height === 0) continue;
      const cs = getComputedStyle(el);
      if (cs.visibility === 'hidden' || cs.display === 'none') continue;
      if (inScroller(el)) continue;
      if (r.left < -1 || r.right > w + 1) {
        const name = el.getAttribute('aria-label') || el.getAttribute('title') || (el.textContent ?? '').trim().slice(0, 24);
        bad.push(`${name} [${Math.round(r.left)}..${Math.round(r.right)}]`);
      }
    }
    return bad;
  }, vp.width);
  expect(out, `${where}: controls outside the ${vp.width} px viewport: ${out.join(', ')}`).toEqual([]);
  // The viewer itself (the page behind the modal viewer is out of scope).
  const sideways = await dialog.evaluate((el) => el.scrollWidth - el.clientWidth);
  expect(sideways, `${where}: the viewer scrolls sideways`).toBeLessThanOrEqual(0);
  const transport = dialog.getByTestId('viewer-transport');
  if (await transport.count()) {
    const t = await transport.evaluate((el) => el.scrollWidth - el.clientWidth);
    expect(t, `${where}: the transport scrolls sideways`).toBeLessThanOrEqual(0);
  }
}

async function press(el: Locator, vp: Viewport) {
  if (vp.touch) await el.tap();
  else await el.click();
}

/** Close Playback settings if it is still open. A chosen item closes it
 *  itself, and an Escape with no menu open would close the viewer. */
async function closeSettings(page: Page) {
  const menu = page.getByTestId('viewer-transport-menu');
  if (await menu.isVisible()) {
    await page.keyboard.press('Escape');
    await expect(menu).toBeHidden();
  }
}

async function openSettings(page: Page, dialog: Locator, vp: Viewport) {
  await press(dialog.getByTestId('viewer-transport-settings'), vp);
  const menu = page.getByTestId('viewer-transport-menu');
  await expect(menu).toBeVisible();
  return menu;
}

test.describe('#1843 audiobook transport', () => {
  // ---- Layout: phone portrait, short landscape, desktop; asset and post; light and dark.
  for (const vp of [PHONE, LANDSCAPE, DESKTOP]) {
    for (const entry of ['asset', 'post'] as const) {
      for (const theme of ['light', 'dark'] as const) {
        test(`${vp.name}, ${entry}, ${theme}: one compact transport, nothing off screen, settings reachable`, async ({ browser }) => {
          test.setTimeout(120_000);
          const ctx = await newContext(browser, vp, theme);
          try {
            const page = await ctx.newPage();
            const pick = await pickAudio(page);
            await installAudiobook(page, pick);
            const { dialog, audio } = await openAudiobook(page, entry, pick);
            await expect(page.locator('html')).toHaveAttribute('data-theme', theme);
            const shot = (s: string) => test.info().outputPath(`audiobook-${vp.width}x${vp.height}-${entry}-${theme}-${s}.png`);

            // The old flat row overflowed here (the speed and loop controls).
            await expectNoOverflow(page, dialog, vp, 'opened');

            const transport = dialog.getByTestId('viewer-transport');
            await expect(transport, 'the audiobook has no compact transport').toBeVisible();
            for (const id of ['viewer-transport-play', 'viewer-seek-back', 'viewer-seek-forward', 'viewer-transport-settings', 'viewer-transport-fullscreen']) {
              const b = transport.getByTestId(id);
              await expect(b, `${id} is missing`).toBeVisible();
              const box = (await b.boundingBox())!;
              expect(box.width, `${id} is too small to tap`).toBeGreaterThanOrEqual(36);
              expect(box.height, `${id} is too small to tap`).toBeGreaterThanOrEqual(36);
              expect(box.y + box.height, `${id} is below the viewport`).toBeLessThanOrEqual(vp.height + 1);
            }
            // One rail, with the chapter boundaries, and the one clock.
            await expect(dialog.getByTestId('viewer-scrubber')).toHaveCount(1);
            await expect(dialog.getByTestId('viewer-chapter-tick')).toHaveCount(2);
            await expect(transport.getByTestId('viewer-transport-time').first()).toHaveText(/^0:00 \/ 2:00$/);
            // Skips are labelled with what they do (the defaults: 10 s back, 30 s forward).
            await expect(transport.getByTestId('viewer-seek-back')).toHaveAttribute('aria-label', 'Back 10 s');
            await expect(transport.getByTestId('viewer-seek-forward')).toHaveAttribute('aria-label', 'Forward 30 s');
            await expect(transport.getByTestId('viewer-seek-back-amount')).toHaveText('10');
            await expect(transport.getByTestId('viewer-seek-forward-amount')).toHaveText('30');
            // The current chapter stays in view above the transport, short landscape included.
            const pill = dialog.getByText(/^Ch\s1\/3$/).first();
            await expect(pill).toBeInViewport();
            const pb = (await pill.boundingBox())!;
            const tb = (await transport.boundingBox())!;
            const rbx = (await dialog.getByTestId('viewer-scrubber').boundingBox())!;
            expect(pb.y + pb.height, 'the chapter label is hidden behind the transport').toBeLessThanOrEqual(Math.min(tb.y, rbx.y) + 1);
            // No controls the audiobook does not have.
            await expect(dialog.getByTestId('viewer-transport-mute')).toHaveCount(0);
            await expect(dialog.getByTestId('viewer-transport-captions')).toHaveCount(0);
            await expect(dialog.getByTestId('viewer-frame-goto')).toHaveCount(0);
            await page.screenshot({ path: shot('opened') });

            // Playback settings: speed, long skips, jump and loop, all on screen.
            const menu = await openSettings(page, dialog, vp);
            const mb = (await menu.boundingBox())!;
            expect(mb.x, 'Playback settings starts off screen').toBeGreaterThanOrEqual(-1);
            expect(mb.x + mb.width, 'Playback settings ends off screen').toBeLessThanOrEqual(vp.width + 1);
            await expect(menu.getByTestId('viewer-seek-back-long')).toContainText('Back 30 s');
            await expect(menu.getByTestId('viewer-seek-forward-long')).toContainText('Forward 30 s');
            await expect(menu.getByTestId('viewer-transport-jump')).toContainText('Jump to time');
            await expect(menu.getByRole('menuitem', { name: /0\.25×/ })).toHaveCount(0);
            const wide = (await transport.getAttribute('data-layout')) === 'wide';
            if (!wide) {
              await expect(menu.getByTestId('viewer-loop-in')).toBeVisible();
              await expect(menu.getByTestId('viewer-loop-out')).toBeVisible();
            } else {
              await expect(transport.getByTestId('viewer-loop-in')).toBeVisible();
              await expect(transport.getByRole('group', { name: 'Speed' }).getByRole('button')).toHaveCount(3);
            }
            await expect(menu).toContainText('← back 10 s, → forward 30 s (Shift: 30 s)');
            await expectNoOverflow(page, dialog, vp, 'settings open');
            await page.screenshot({ path: shot('settings') });
            await closeSettings(page);

            // Details open, then closed: the transport still fits and works.
            if (vp.touch) {
              const open = dialog.getByTestId('viewer-details-open');
              if (await open.isVisible()) {
                await press(open, vp);
                await expect(page.getByTestId('viewer-details-sheet-body')).toBeVisible();
                await page.screenshot({ path: shot('details-open') });
                await page.keyboard.press('Escape');
                await expect(page.getByTestId('viewer-details-sheet-body')).toBeHidden();
              }
            } else {
              const pane = dialog.getByRole('button', { name: /^(Show|Hide) panel/ }).first();
              for (let i = 0; i < 2; i++) {
                await pane.click();
                await expectNoOverflow(page, dialog, vp, `panel toggled ${i + 1}`);
                await expect(transport.getByTestId('viewer-seek-forward')).toBeVisible();
                if (i === 0) await page.screenshot({ path: shot('panel-toggled') });
              }
            }
            await expectNoOverflow(page, dialog, vp, 'details closed');
            await press(transport.getByTestId('viewer-seek-forward'), vp);
            await expectTime(audio, 30, 'forward after Details');
            expect(await paused(audio)).toBe(true);
          } finally {
            await closeOwned(ctx);
          }
        });
      }
    }
  }

  // ---- Behaviour: real time, chapters, paused seeking, skips, keys, speed.
  for (const [vp, entry] of [[DESKTOP, 'asset'], [PHONE, 'post']] as const) {
    test(`${vp.name}, ${entry}: real playback, chapter-aware seeking while paused, exact skips by button, key and menu`, async ({ browser }) => {
      test.setTimeout(120_000);
      const ctx = await newContext(browser, vp);
      try {
        const page = await ctx.newPage();
        const pick = await pickAudio(page);
        await installAudiobook(page, pick);
        const { dialog, audio } = await openAudiobook(page, entry, pick);
        const transport = dialog.getByTestId('viewer-transport');
        const rail = dialog.getByTestId('viewer-scrubber');

        // Seeking on the rail while paused stays paused and lands in the right chapter.
        const rb = (await rail.boundingBox())!;
        const at = { x: rb.x + rb.width * 0.6, y: rb.y + rb.height / 2 };
        if (vp.touch) await page.touchscreen.tap(at.x, at.y);
        else await page.mouse.click(at.x, at.y);
        await expect.poll(() => now(audio)).toBeGreaterThan(70);
        expect(await now(audio)).toBeLessThan(74);
        expect(await paused(audio), 'seeking started playback').toBe(true);
        await expect(dialog.getByText(/^Ch\s2\/3$/).first()).toBeVisible();
        await expect(dialog.getByText('Middle').first()).toBeVisible();
        await expect(rail).toHaveAttribute('aria-valuetext', /of 2:00\.000, Middle$/);

        // Short skips by button: the configured 10 s back and 30 s forward.
        await setTime(audio, 60);
        await press(transport.getByTestId('viewer-seek-back'), vp);
        await expectTime(audio, 50, 'Back 10 s');
        await press(transport.getByTestId('viewer-seek-forward'), vp);
        await expectTime(audio, 80, 'Forward 30 s');
        await expect(dialog.getByText(/^Ch\s3\/3$/).first()).toBeVisible();
        // Long skips from Playback settings: 30 s both ways.
        let menu = await openSettings(page, dialog, vp);
        await press(menu.getByTestId('viewer-seek-back-long'), vp);
        await expectTime(audio, 50, 'Back 30 s');
        if (!(await menu.isVisible())) menu = await openSettings(page, dialog, vp);
        await press(menu.getByTestId('viewer-seek-forward-long'), vp);
        await expectTime(audio, 80, 'Forward 30 s (long)');
        await closeSettings(page);
        expect(await paused(audio), 'a skip started playback').toBe(true);

        // Keys (focus on the viewer, not in a menu).
        await dialog.locator('audio').evaluate(() => (document.activeElement as HTMLElement | null)?.blur());
        await page.keyboard.press('ArrowLeft');
        await expectTime(audio, 70, 'ArrowLeft');
        await page.keyboard.press('ArrowRight');
        await expectTime(audio, 100, 'ArrowRight');
        await page.keyboard.press('Shift+ArrowLeft');
        await expectTime(audio, 70, 'Shift+ArrowLeft');
        await page.keyboard.press('Shift+ArrowRight');
        await expectTime(audio, 100, 'Shift+ArrowRight');
        await page.keyboard.press('j');
        await expectTime(audio, 90, 'J');
        // Clamped at the ends.
        await setTime(audio, 5);
        await press(transport.getByTestId('viewer-seek-back'), vp);
        await expectTime(audio, 0, 'Back 10 s from 5 s');

        // Real playback moves time, and pause stops it.
        await press(transport.getByTestId('viewer-transport-play'), vp);
        await expect.poll(() => now(audio), { timeout: 10_000, message: 'time did not move while playing' }).toBeGreaterThan(1.2);
        await expect(transport.getByTestId('viewer-transport-play')).toHaveAttribute('aria-label', 'Pause');
        await press(transport.getByTestId('viewer-transport-play'), vp);
        await expect.poll(() => paused(audio)).toBe(true);
        const stopped = await now(audio);
        await page.waitForTimeout(600);
        expect(Math.abs((await now(audio)) - stopped), 'time moved while paused').toBeLessThan(0.01);
        await expect(transport.getByTestId('viewer-transport-time').first()).toHaveText(/^0:0[1-9] \/ 2:00$/);

        // Speed: the choice applies to the audio and shows as selected.
        menu = await openSettings(page, dialog, vp);
        const wide = (await transport.getAttribute('data-layout')) === 'wide';
        if (wide) {
          await closeSettings(page);
          await press(transport.getByRole('group', { name: 'Speed' }).getByRole('button', { name: '2×' }), vp);
          await expect(transport.getByRole('group', { name: 'Speed' }).getByRole('button', { name: '2×' })).toHaveAttribute('aria-pressed', 'true');
        } else {
          await press(menu.getByRole('menuitem', { name: /^2×/ }), vp);
          await closeSettings(page);
          menu = await openSettings(page, dialog, vp);
          await expect(menu.getByRole('menuitem', { name: /^2×/ })).toContainText('✓');
          await closeSettings(page);
        }
        await expect.poll(() => audio.evaluate((a) => (a as HTMLAudioElement).playbackRate)).toBe(2);
      } finally {
        await closeOwned(ctx);
      }
    });
  }

  // ---- Non-default skip settings: labels and seeks follow them.
  test('phone 390x844, asset: configured 15 s back / 45 s forward are what the skips say and do', async ({ browser }) => {
    test.setTimeout(90_000);
    const ctx = await newContext(browser, PHONE);
    try {
      const page = await ctx.newPage();
      const pick = await pickAudio(page);
      await installAudiobook(page, pick, { skipBackS: 15, skipFwdS: 45 });
      const { dialog, audio } = await openAudiobook(page, 'asset', pick);
      const transport = dialog.getByTestId('viewer-transport');
      await expect(transport.getByTestId('viewer-seek-back')).toHaveAttribute('aria-label', 'Back 15 s');
      await expect(transport.getByTestId('viewer-seek-forward')).toHaveAttribute('aria-label', 'Forward 45 s');
      await expect(transport.getByTestId('viewer-seek-back-amount')).toHaveText('15');
      await expect(transport.getByTestId('viewer-seek-forward-amount')).toHaveText('45');
      await setTime(audio, 60);
      await transport.getByTestId('viewer-seek-back').tap();
      await expectTime(audio, 45, 'Back 15 s');
      await transport.getByTestId('viewer-seek-forward').tap();
      await expectTime(audio, 90, 'Forward 45 s');
      await page.keyboard.press('ArrowLeft');
      await expectTime(audio, 75, 'ArrowLeft (15 s)');
      const menu = await openSettings(page, dialog, PHONE);
      await expect(menu.getByTestId('viewer-seek-back-long')).toContainText('Back 30 s');
      await expect(menu).toContainText('← back 15 s, → forward 45 s (Shift: 30 s)');
      await page.screenshot({ path: test.info().outputPath('audiobook-390x844-custom-skips-settings.png') });
    } finally {
      await closeOwned(ctx);
    }
  });

  // ---- Resume position and bookmarks are kept.
  test('desktop 1920x1080, asset: resume (with auto-rewind) and a bookmark on the rail still work', async ({ browser }) => {
    test.setTimeout(90_000);
    const ctx = await newContext(browser, DESKTOP);
    try {
      const page = await ctx.newPage();
      const pick = await pickAudio(page);
      await installAudiobook(page, pick, { resumeS: 70, bookmarkS: 30 });
      const { dialog, audio } = await openAudiobook(page, 'asset', pick);
      await expectTime(audio, 65, 'resume at 70 s less the 5 s auto-rewind', 0.2);
      const mark = dialog.getByRole('button', { name: 'Jump to bookmark' });
      await expect(mark).toHaveCount(1);
      await mark.click({ force: true });
      await expectTime(audio, 30, 'bookmark');
      expect(await paused(audio)).toBe(true);
    } finally {
      await closeOwned(ctx);
    }
  });
});
