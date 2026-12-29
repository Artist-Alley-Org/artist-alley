// sprite-viewer-fit-1844.spec.ts
//
// #1844: Sprite Viewer's Fit shows the whole sheet inside the preview's
// actual bounds, in both directions, on phones and desktop, from the
// asset route and from a post. It keeps following the preview while Fit
// is on (resizing, the phone tool sheet opening and closing), and an
// integer preset is an intentional zoom that Fit no longer overrides.
//
// Portable: any readable raster member of a recent post is opened as a
// sprite, and its original is replaced in this browser only by a PNG of
// a chosen size, so the case does not depend on a dataset UUID or on the
// sizes of the images a corpus happens to hold. Nothing is written.

import type { Browser, BrowserContext, Locator, Page } from '@playwright/test';
import { deflateSync } from 'node:zlib';
import { test, expect } from '../../helpers/test';
import { ADMIN_STATE_PATH } from '../../helpers/auth';

// ---- A real PNG of any size, built here ---------------------------------
const CRC_TABLE = (() => {
  const t = new Uint32Array(256);
  for (let n = 0; n < 256; n++) {
    let c = n;
    for (let k = 0; k < 8; k++) c = c & 1 ? 0xedb88320 ^ (c >>> 1) : c >>> 1;
    t[n] = c >>> 0;
  }
  return t;
})();
function crc32(buf: Buffer): number {
  let c = 0xffffffff;
  for (const b of buf) c = CRC_TABLE[(c ^ b) & 0xff] ^ (c >>> 8);
  return (c ^ 0xffffffff) >>> 0;
}
function chunk(type: string, data: Buffer): Buffer {
  const len = Buffer.alloc(4);
  len.writeUInt32BE(data.length);
  const td = Buffer.concat([Buffer.from(type, 'ascii'), data]);
  const crc = Buffer.alloc(4);
  crc.writeUInt32BE(crc32(td));
  return Buffer.concat([len, td, crc]);
}
/** An opaque RGBA sheet with a 2 px border, so its edges are real pixels. */
function sheetPng(w: number, h: number): Buffer {
  const row = 1 + w * 4;
  const raw = Buffer.alloc(row * h);
  for (let y = 0; y < h; y++) {
    raw[y * row] = 0;
    for (let x = 0; x < w; x++) {
      const edge = x < 2 || y < 2 || x >= w - 2 || y >= h - 2;
      const o = y * row + 1 + x * 4;
      raw[o] = edge ? 255 : 40;
      raw[o + 1] = edge ? 200 : 110;
      raw[o + 2] = edge ? 0 : 220;
      raw[o + 3] = 255;
    }
  }
  const ihdr = Buffer.alloc(13);
  ihdr.writeUInt32BE(w, 0);
  ihdr.writeUInt32BE(h, 4);
  ihdr[8] = 8;
  ihdr[9] = 6;
  return Buffer.concat([
    Buffer.from([0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a]),
    chunk('IHDR', ihdr),
    chunk('IDAT', deflateSync(raw)),
    chunk('IEND', Buffer.alloc(0)),
  ]);
}

// Wider than any viewport here; taller than any viewport here; and the
// 512 x 144 sheet the viewer sweep measured at x = -61..451 on a phone.
const WIDE = { w: 2400, h: 160 };
const TALL = { w: 96, h: 2200 };
const REPORTED = { w: 512, h: 144 };

const PHONE = { name: 'phone 390x844', width: 390, height: 844, mobile: true };
const LANDSCAPE = { name: 'short landscape 844x390', width: 844, height: 390, mobile: true };
const DESKTOP = { name: 'desktop 1920x1080', width: 1920, height: 1080, mobile: false };
type Viewport = typeof PHONE;

type Member = { restricted?: boolean; asset?: { id: string; file_extension?: string; preview_available?: boolean } };
// The viewer offers Sprite Viewer on PNG images (and on assets typed as
// sprites); a photo format never offers it.
const RASTER = ['png'];

/** A readable PNG member of a recent post with two or more members. */
async function pickRaster(page: Page): Promise<{ postId: string; assetId: string }> {
  const res = await page.request.get('/api/v1/posts?limit=50');
  expect(res.status()).toBe(200);
  const items = ((await res.json()).items ?? []) as Array<{ id: string; members?: Member[] }>;
  for (const p of items) {
    const ms = p.members ?? [];
    if (ms.length < 2) continue;
    const m = ms.find(
      (x) => !x.restricted && !!x.asset?.preview_available && RASTER.includes((x.asset.file_extension ?? '').toLowerCase()),
    );
    if (m) return { postId: p.id, assetId: m.asset!.id };
  }
  throw new Error('none of the newest 50 posts has a readable PNG member next to another member; seed the instance');
}

async function newPhoneOrDesktop(browser: Browser, vp: Viewport): Promise<BrowserContext> {
  return browser.newContext({
    storageState: ADMIN_STATE_PATH,
    viewport: { width: vp.width, height: vp.height },
    hasTouch: vp.mobile,
    isMobile: vp.mobile && vp.width < 500,
  });
}
async function closeOwned(ctx: BrowserContext) {
  for (const p of ctx.pages()) await p.unrouteAll({ behavior: 'wait' }).catch(() => undefined);
  await ctx.close();
}

/** Serve `sheet` as this asset's original, in this browser only. */
async function serveSheet(page: Page, assetId: string, sheet: { w: number; h: number }) {
  const body = sheetPng(sheet.w, sheet.h);
  await page.route(
    (u) => u.pathname === `/api/v1/assets/${assetId}/file`,
    (route) =>
      route.request().method() === 'GET'
        ? route.fulfill({ status: 200, contentType: 'image/png', body })
        : route.continue(),
  );
}

/** Open the viewer from the asset route or as the selected member of a post. */
async function openViewer(page: Page, entry: 'asset' | 'post', pick: { postId: string; assetId: string }) {
  if (entry === 'post') {
    await page.route(
      (u) => u.pathname === `/api/v1/posts/${pick.postId}`,
      async (route) => {
        if (route.request().method() !== 'GET') return route.continue();
        const r = await route.fetch();
        const body = (await r.json()) as { cover_asset_id?: string };
        body.cover_asset_id = pick.assetId;
        await route.fulfill({ response: r, json: body });
      },
    );
    await page.goto(`/?post=${pick.postId}`);
  } else {
    await page.goto(`/assets/${pick.assetId}`);
  }
  const dialog = page.getByTestId('asset-playlist');
  await expect(dialog).toBeVisible();
  return dialog;
}

// The preview canvas, found by the markup the viewer has had since before
// #1844 (the checker wrapper around one block canvas), so this case also
// runs against a build without the fix and fails on the crop itself.
const MAIN_CANVAS = 'div.relative.inline-block > canvas.block';

/** More -> Sprite Viewer: the tool opens (a sheet on a phone). */
async function openSpriteViewer(page: Page, dialog: Locator, sheet: { w: number; h: number }) {
  await dialog.getByTestId('viewer-more-trigger').click();
  await page.getByTestId('viewer-more-panel').getByRole('menuitem', { name: /Sprite Viewer/ }).first().click();
  await expect(dialog.locator(MAIN_CANVAS)).toBeVisible();
  await expect(dialog.getByText(`${sheet.w}×${sheet.h}px`)).toBeVisible();
}

/** Click Fit and let the layout settle (a frame or two). */
async function chooseFit(page: Page) {
  await fitButton(page).click();
  await page.waitForTimeout(300);
}

const fitButton = (page: Page) => page.getByRole('button', { name: 'Fit', exact: true }).last();

type Box = { left: number; top: number; right: number; bottom: number; width: number; height: number };
async function geometry(dialog: Locator) {
  return dialog.locator(MAIN_CANVAS).first().evaluate((el) => {
    const canvas = el as HTMLCanvasElement;
    const box = (e: Element): Box => {
      const b = e.getBoundingClientRect();
      return { left: b.left, top: b.top, right: b.right, bottom: b.bottom, width: b.width, height: b.height };
    };
    // canvas -> checker wrapper -> stage -> the preview column.
    const stage = canvas.parentElement!.parentElement!;
    const column = stage.parentElement!;
    const zoom = [...column.querySelectorAll('span.font-mono')]
      .map((s) => (s.textContent ?? '').trim())
      .find((t) => t.startsWith('zoom')) ?? '';
    const viewer = canvas.closest('[data-testid="asset-playlist"]')!;
    return { stage: box(stage), canvas: box(canvas), viewer: box(viewer), px: { w: canvas.width, h: canvas.height }, zoom, vw: window.innerWidth, vh: window.innerHeight };
  });
}

/** The whole sheet is inside the stage and the viewport, with its aspect
 *  ratio, and Fit used the space (one side meets the stage, or the sheet
 *  shows at a whole zoom when it is smaller than the stage). */
function expectFitted(g: Awaited<ReturnType<typeof geometry>>, sheet: { w: number; h: number }, where: string) {
  const { stage, canvas } = g;
  const tol = 0.75;
  expect(canvas.left, `${where}: cropped on the left (${JSON.stringify(g)})`).toBeGreaterThanOrEqual(stage.left - tol);
  expect(canvas.right, `${where}: cropped on the right (${JSON.stringify(g)})`).toBeLessThanOrEqual(stage.right + tol);
  expect(canvas.top, `${where}: cropped at the top (${JSON.stringify(g)})`).toBeGreaterThanOrEqual(stage.top - tol);
  expect(canvas.bottom, `${where}: cropped at the bottom (${JSON.stringify(g)})`).toBeLessThanOrEqual(stage.bottom + tol);
  // And inside the viewer itself: a stage that grew to the sheet's own
  // size would contain the sheet while the viewer still cut it off.
  // (The viewer, not the window: the page shell behind it can be
  // scrolled sideways by an unrelated overflow.)
  const v = g.viewer;
  expect(canvas.left, `${where}: past the viewer's left edge`).toBeGreaterThanOrEqual(v.left - tol);
  expect(canvas.right, `${where}: past the viewer's right edge`).toBeLessThanOrEqual(v.right + tol);
  expect(canvas.top, `${where}: past the viewer's top edge`).toBeGreaterThanOrEqual(v.top - tol);
  expect(canvas.bottom, `${where}: past the viewer's bottom edge (${JSON.stringify(g)})`).toBeLessThanOrEqual(v.bottom + tol);
  // Aspect ratio kept: the short side matches the long side's scale to
  // within a pixel of rounding.
  const z = sheet.w >= sheet.h ? g.px.w / sheet.w : g.px.h / sheet.h;
  const shortSide = sheet.w >= sheet.h ? g.px.h - sheet.h * z : g.px.w - sheet.w * z;
  expect(Math.abs(shortSide), `${where}: aspect ratio changed (${JSON.stringify(g.px)})`).toBeLessThanOrEqual(1);
  expect(g.zoom, `${where}: Fit mode is not shown`).toContain('fit');
  const fillsW = stage.width - canvas.width <= 2;
  const fillsH = stage.height - canvas.height <= 2;
  const whole = /zoom \d+× · fit/.test(g.zoom);
  expect(fillsW || fillsH || whole, `${where}: Fit left the sheet smaller than the space (${JSON.stringify(g)})`).toBe(true);
}

test.describe('#1844 Sprite Viewer Fit', () => {
  for (const vp of [PHONE, LANDSCAPE, DESKTOP]) {
    for (const entry of ['asset', 'post'] as const) {
      for (const [label, sheet] of [['a wide sheet', WIDE], ['a tall sheet', TALL]] as const) {
        test(`${vp.name}, ${entry} route, ${label} (${sheet.w}x${sheet.h}): Fit shows all of it, and it stays fitted when the tool sheet closes`, async ({ browser }) => {
          const ctx = await newPhoneOrDesktop(browser, vp);
          try {
            const page = await ctx.newPage();
            const pick = await pickRaster(page);
            await serveSheet(page, pick.assetId, sheet);
            const dialog = await openViewer(page, entry, pick);
            await openSpriteViewer(page, dialog, sheet);
            await chooseFit(page);
            const open = await geometry(dialog);
            console.log('SPRITE-FIT', vp.name, entry, label, 'tool open', JSON.stringify(open));
            expectFitted(open, sheet, 'with the tool open');
            await expect(fitButton(page)).toHaveAttribute('aria-pressed', 'true');
            const sheetBody = page.getByTestId('viewer-details-sheet-body');
            if (await sheetBody.isVisible()) {
              await page.keyboard.press('Escape');
              await expect(sheetBody).toBeHidden();
            }
            await expect.poll(async () => {
              const g = await geometry(dialog);
              return g.canvas.left >= g.stage.left - 0.75 && g.canvas.right <= g.stage.right + 0.75;
            }).toBe(true);
            const closed = await geometry(dialog);
            console.log('SPRITE-FIT', vp.name, entry, label, 'tool closed', JSON.stringify(closed));
            expectFitted(closed, sheet, 'after the tool closed');
          } finally {
            await closeOwned(ctx);
          }
        });
      }
    }
  }

  test('phone 390x844: the reported 512x144 sheet fits inside x 0..390 after Fit and after the tool sheet closes', async ({ browser }) => {
    const ctx = await newPhoneOrDesktop(browser, PHONE);
    try {
      const page = await ctx.newPage();
      const pick = await pickRaster(page);
      await serveSheet(page, pick.assetId, REPORTED);
      const dialog = await openViewer(page, 'asset', pick);
      await openSpriteViewer(page, dialog, REPORTED);
      const before = await geometry(dialog);
      console.log('SPRITE-FIT reported before Fit', JSON.stringify(before));
      await chooseFit(page);
      await page.keyboard.press('Escape');
      await expect(page.getByTestId('viewer-details-sheet-body')).toBeHidden();
      await page.waitForTimeout(300);
      const after = await geometry(dialog);
      console.log('SPRITE-FIT reported after Fit', JSON.stringify(after));
      expectFitted(after, REPORTED, 'reported sheet');
    } finally {
      await closeOwned(ctx);
    }
  });

  for (const vp of [PHONE, DESKTOP]) {
    test(`${vp.name}: an integer preset is kept through a resize and stays reachable; Fit then follows the next resize`, async ({ browser }) => {
      const ctx = await newPhoneOrDesktop(browser, vp);
      try {
        const page = await ctx.newPage();
        const pick = await pickRaster(page);
        await serveSheet(page, pick.assetId, WIDE);
        const dialog = await openViewer(page, 'asset', pick);
        await openSpriteViewer(page, dialog, WIDE);
        await chooseFit(page);
        expectFitted(await geometry(dialog), WIDE, 'first Fit');

        // 2x is an intentional, pixel-perfect zoom: exact size, no Fit,
        // and a sheet larger than the stage starts at the stage's left
        // edge (reachable by scrolling) rather than past it.
        const two = page.getByRole('button', { name: '2×', exact: true }).last();
        await two.click();
        await expect.poll(async () => (await geometry(dialog)).zoom).toBe('zoom 2×');
        const g2 = await geometry(dialog);
        expect(g2.px).toEqual({ w: WIDE.w * 2, h: WIDE.h * 2 });
        expect(g2.canvas.left, `the zoomed sheet starts past the stage's left edge (${JSON.stringify(g2)})`).toBeGreaterThanOrEqual(g2.stage.left - 0.75);
        await expect(two).toHaveAttribute('aria-pressed', 'true');
        await expect(fitButton(page)).toHaveAttribute('aria-pressed', 'false');

        // A resize does not undo the preset.
        await page.setViewportSize({ width: vp.height > vp.width ? 844 : 1280, height: vp.height > vp.width ? 390 : 720 });
        await page.waitForTimeout(300);
        expect((await geometry(dialog)).zoom).toBe('zoom 2×');

        // Fit again, then resize back: Fit follows.
        await chooseFit(page);
        expectFitted(await geometry(dialog), WIDE, 'Fit after the preset');
        const zoomBefore = (await geometry(dialog)).zoom;
        await page.setViewportSize({ width: vp.width, height: vp.height });
        await expect.poll(async () => (await geometry(dialog)).zoom).not.toBe(zoomBefore);
        const sheetBody = page.getByTestId('viewer-details-sheet-body');
        if (await sheetBody.isVisible()) {
          await page.keyboard.press('Escape');
          await expect(sheetBody).toBeHidden();
        }
        await expect.poll(async () => {
          const g = await geometry(dialog);
          return g.canvas.right <= g.stage.right + 0.75 && g.canvas.left >= g.stage.left - 0.75;
        }).toBe(true);
        expectFitted(await geometry(dialog), WIDE, 'Fit after the resize');
      } finally {
        await closeOwned(ctx);
      }
    });
  }

  // #1844 C1: side by side, 45 pins of 64 x 64 carry 352 px of gutters at
  // zoom 1, more than a 342 px phone stage. Below 1x the gutters shrink
  // with the frames, so Fit fits the whole comparison instead of staying
  // pressed over an overflowing one.
  test('phone 390x844: Fit fits a side-by-side lightbox whose fixed gutters alone are wider than the preview', async ({ browser }) => {
    test.setTimeout(120_000);
    const ctx = await newPhoneOrDesktop(browser, PHONE);
    try {
      const page = await ctx.newPage();
      const pick = await pickRaster(page);
      const cols = 9;
      const rows = 5;
      const cell = 64;
      const frames = cols * rows;
      const sheet = { w: cols * cell, h: rows * cell };
      await serveSheet(page, pick.assetId, sheet);
      const companion = { id: 'fit-1844-pins', asset_id: pick.assetId, path: 'pins.json', content_type: 'application/json', size_bytes: 2000 };
      const atlas = {
        frames: Array.from({ length: frames }, (_, i) => ({
          filename: `f${String(i).padStart(2, '0')}`,
          frame: { x: (i % cols) * cell, y: Math.floor(i / cols) * cell, w: cell, h: cell },
          duration: 100,
        })),
        meta: { size: { w: sheet.w, h: sheet.h } },
      };
      await page.route(
        (u) => u.pathname === `/api/v1/assets/${pick.assetId}/companions`,
        (route) => (route.request().method() === 'GET' ? route.fulfill({ json: [companion] }) : route.continue()),
      );
      await page.route(
        (u) => u.pathname === `/api/v1/assets/${pick.assetId}/companions/${companion.id}`,
        (route) => (route.request().method() === 'GET' ? route.fulfill({ json: atlas }) : route.continue()),
      );
      const dialog = await openViewer(page, 'asset', pick);
      await openSpriteViewer(page, dialog, sheet);
      await expect(dialog.getByText(new RegExp(`^frame \\d+ / ${frames}$`))).toBeVisible();

      // Pin every frame: pin the current one, then "." steps to the next and
      // pauses. 45 rounds cover all 45 frames whatever the first one was.
      const pin = page.getByRole('button', { name: 'Pin to lightbox', exact: true });
      for (let i = 0; i < frames; i++) {
        if (await pin.isEnabled()) await pin.click();
        await page.keyboard.press('.');
      }
      const lightbox = page.locator('section', { has: page.getByRole('heading', { name: 'Lightbox', exact: true }) });
      await expect(lightbox.getByRole('button', { name: '×' })).toHaveCount(frames);
      await lightbox.getByRole('checkbox').check();
      await expect(lightbox.getByRole('button', { name: 'Side', exact: true })).toBeVisible();

      await chooseFit(page);
      // Checked while the phone sheet (and its Fit button) is still open.
      await expect(fitButton(page)).toHaveAttribute('aria-pressed', 'true');
      await page.keyboard.press('Escape');
      await expect(page.getByTestId('viewer-details-sheet-body')).toBeHidden();
      await page.waitForTimeout(300);
      const g = await geometry(dialog);
      console.log('SPRITE-FIT lightbox side 45 pins', JSON.stringify(g));
      const tol = 0.75;
      expect(g.canvas.left, `the comparison is cropped on the left (${JSON.stringify(g)})`).toBeGreaterThanOrEqual(g.stage.left - tol);
      expect(g.canvas.right, `the comparison is cropped on the right (${JSON.stringify(g)})`).toBeLessThanOrEqual(g.stage.right + tol);
      expect(g.canvas.top).toBeGreaterThanOrEqual(g.stage.top - tol);
      expect(g.canvas.bottom).toBeLessThanOrEqual(g.stage.bottom + tol);
      expect(g.canvas.right).toBeLessThanOrEqual(g.viewer.right + tol);
      // Width is the limiting side: Fit uses all of it.
      expect(g.stage.width - g.canvas.width, `Fit left the comparison narrower than the space (${JSON.stringify(g)})`).toBeLessThanOrEqual(2);
      // One zoom for frames and gutters: (45 x 64 + 44 x 8) x zoom wide.
      const z = g.px.h / cell;
      expect(Math.abs(g.px.w - (frames * cell + (frames - 1) * 8) * z)).toBeLessThanOrEqual(cell * 0.5 + 1);
      expect(g.zoom).toMatch(/· fit$/);
    } finally {
      await closeOwned(ctx);
    }
  });

  test('phone 390x844: a slice outline stays on its pixels at the fitted scale', async ({ browser }) => {
    const ctx = await newPhoneOrDesktop(browser, PHONE);
    try {
      const page = await ctx.newPage();
      const pick = await pickRaster(page);
      const sheet = REPORTED;
      await serveSheet(page, pick.assetId, sheet);
      // A companion atlas with one whole-sheet frame and one slice over the
      // middle half, served in this browser only.
      const companion = { id: 'fit-1844-atlas', asset_id: pick.assetId, path: 'sheet.json', content_type: 'application/json', size_bytes: 200 };
      const atlas = {
        frames: [{ filename: 'all', frame: { x: 0, y: 0, w: sheet.w, h: sheet.h }, duration: 100 }],
        meta: { size: { w: sheet.w, h: sheet.h }, slices: [{ name: 'hit', color: '#ff0000', keys: [{ frame: 0, bounds: { x: 128, y: 36, w: 256, h: 72 } }] }] },
      };
      await page.route(
        (u) => u.pathname === `/api/v1/assets/${pick.assetId}/companions`,
        (route) => (route.request().method() === 'GET' ? route.fulfill({ json: [companion] }) : route.continue()),
      );
      await page.route(
        (u) => u.pathname === `/api/v1/assets/${pick.assetId}/companions/${companion.id}`,
        (route) => (route.request().method() === 'GET' ? route.fulfill({ json: atlas }) : route.continue()),
      );
      const dialog = await openViewer(page, 'asset', pick);
      await openSpriteViewer(page, dialog, sheet);
      await chooseFit(page);
      await page.keyboard.press('Escape');
      await expect(page.getByTestId('viewer-details-sheet-body')).toBeHidden();
      await page.waitForTimeout(300);
      const rect = dialog.locator('div.relative.inline-block > svg rect').first();
      await expect(rect).toBeAttached();
      const g = await geometry(dialog);
      expectFitted(g, sheet, 'with a slice');
      const r = await rect.evaluate((el) => {
        const b = el.getBoundingClientRect();
        return { left: b.left, top: b.top, width: b.width, height: b.height };
      });
      const sx = g.canvas.width / sheet.w;
      const sy = g.canvas.height / sheet.h;
      console.log('SPRITE-FIT slice', JSON.stringify({ g, r, sx, sy }));
      // The stroke is not scaled, so allow its width either side.
      expect(Math.abs(r.left - (g.canvas.left + 128 * sx))).toBeLessThanOrEqual(2);
      expect(Math.abs(r.top - (g.canvas.top + 36 * sy))).toBeLessThanOrEqual(2);
      expect(Math.abs(r.width - 256 * sx)).toBeLessThanOrEqual(3);
      expect(Math.abs(r.height - 72 * sy)).toBeLessThanOrEqual(3);
    } finally {
      await closeOwned(ctx);
    }
  });
});

// #513: an asset typed as a sprite sheet gets a "Sprite tools" pill over the
// artwork; a plain PNG does not, also while it is opened as a sprite from
// More. Fit (above) is unchanged by the pill.
test.describe('#513 Sprite tools pill', () => {
  /** Type this asset as a sprite sheet, in this browser only. */
  async function typeAsSprite(page: Page, assetId: string) {
    await page.route(
      (u) => u.pathname === `/api/v1/assets/${assetId}`,
      async (route) => {
        if (route.request().method() !== 'GET') return route.continue();
        const r = await route.fetch();
        await route.fulfill({ response: r, json: { ...(await r.json()), asset_type: 13 } });
      },
    );
  }

  for (const vp of [DESKTOP, PHONE, LANDSCAPE]) {
    test(`${vp.name}: the pill opens Sprite Viewer by press and by Space, and goes while it shows`, async ({ browser }) => {
      const ctx = await newPhoneOrDesktop(browser, vp);
      try {
        const page = await ctx.newPage();
        const pick = await pickRaster(page);
        await serveSheet(page, pick.assetId, REPORTED);
        await typeAsSprite(page, pick.assetId);
        const dialog = await openViewer(page, 'asset', pick);
        await expect(dialog.locator(MAIN_CANVAS)).toBeVisible();
        const pill = dialog.getByTestId('viewer-tool-pill');
        const docked = dialog.locator('aside[aria-label="Asset tools"]');
        const sheet = page.locator('[role="dialog"][data-variant="sheet"]');
        await expect(pill, 'a sprite sheet has no Sprite tools pill').toHaveText('Sprite tools');
        const tool = vp.mobile ? sheet : docked;
        const shows = async () => {
          if (vp.mobile) await expect(sheet).toHaveAttribute('aria-label', 'Sprite Viewer');
          else await expect(docked.locator(':scope > header')).toContainText('Sprite Viewer');
          await expect(fitButton(page)).toBeVisible();
          await expect(pill, 'the pill still shows while its tool does').toBeHidden();
          expect(await tool.evaluate((el) => el.contains(document.activeElement)), 'focus is not in the tool the pill opened').toBe(true);
        };
        const close = async () => {
          if (vp.mobile) await page.keyboard.press('Escape');
          else await dialog.getByTestId('viewer-actions').getByRole('button', { name: /^Hide panel/ }).click();
          await expect(tool).toHaveCount(0);
          await expect(pill).toBeVisible();
        };
        await pill.click();
        await shows();
        await close();
        if (vp.mobile) await expect(pill, 'focus did not return to the pill').toBeFocused();
        // Space is the sprite canvas's play / pause; on the pill it presses it.
        await pill.focus();
        await page.keyboard.press('Space');
        await shows();
        await close();
      } finally {
        await closeOwned(ctx);
      }
    });
  }

  for (const vp of [DESKTOP, PHONE]) {
    test(`${vp.name}: a plain PNG has no pill, also while it is opened as a sprite from More`, async ({ browser }) => {
      const ctx = await newPhoneOrDesktop(browser, vp);
      try {
        const page = await ctx.newPage();
        const pick = await pickRaster(page);
        await serveSheet(page, pick.assetId, REPORTED);
        const dialog = await openViewer(page, 'asset', pick);
        const pill = dialog.getByTestId('viewer-tool-pill');
        await expect(dialog.getByTestId('viewer-more-trigger')).toBeVisible();
        await expect(pill).toHaveCount(0);
        await openSpriteViewer(page, dialog, REPORTED);
        await expect(pill).toHaveCount(0);
        if (vp.mobile) await page.keyboard.press('Escape');
        else await dialog.getByTestId('viewer-actions').getByRole('button', { name: /^Hide panel/ }).click();
        await expect(dialog.locator(MAIN_CANVAS)).toBeVisible();
        await expect(pill).toHaveCount(0);
      } finally {
        await closeOwned(ctx);
      }
    });
  }

  for (const [lang, text] of [['es', 'Herramientas de sprites'], ['fr', 'Outils de sprites']] as const) {
    test(`phone 390x844, ${lang}: the pill is translated and fits beside the canvas edge`, async ({ browser }) => {
      const ctx = await newPhoneOrDesktop(browser, PHONE);
      try {
        const page = await ctx.newPage();
        // The account language, for this browser context only.
        await page.route(
          (u) => u.pathname === '/api/v1/auth/me',
          async (route) => {
            const r = await route.fetch();
            await route.fulfill({ response: r, json: { ...(await r.json()), language: lang } });
          },
        );
        await page.route(
          (u) => /^\/api\/v1\/users\/[^/]+$/.test(u.pathname),
          (route) => (route.request().method() === 'PATCH' ? route.fulfill({ status: 200, json: {} }) : route.continue()),
        );
        const pick = await pickRaster(page);
        await serveSheet(page, pick.assetId, REPORTED);
        await typeAsSprite(page, pick.assetId);
        const dialog = await openViewer(page, 'asset', pick);
        const pill = dialog.getByTestId('viewer-tool-pill');
        await expect(pill).toHaveText(text);
        const b = (await pill.boundingBox())!;
        expect(b.x, 'the pill runs off the left').toBeGreaterThanOrEqual(12);
        expect(PHONE.width - (b.x + b.width), 'the pill is not at the right edge').toBeCloseTo(12, 0);
        expect(b.height, 'the label wraps').toBeLessThanOrEqual(37);
      } finally {
        await closeOwned(ctx);
      }
    });
  }
});
