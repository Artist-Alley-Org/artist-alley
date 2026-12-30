// viewer-3d-camera-1845.spec.ts
//
// #1845: the 3D camera reset and the 3D panel's labels and groups.
//
// Camera: after a named view (Front) or a pointer orbit, the shared
// Reset camera (header button on desktop, More on a phone), the R
// shortcut and the panel's Reset camera return the camera to the
// model's starting view and select Isometric again; Fit model frames
// the model; every command repeats without a remount; a direct orbit
// leaves no named view selected. An image keeps its own Reset view.
//
// Groups: View comes first and is visible without scrolling; Lighting
// and environment, Display, Materials and (with clips) Animation are
// labelled groups; fine tuning and statistics are collapsed in their
// own group, whose controls still work; a phone sheet has comfortable
// targets and no sideways overflow; Marmoset keeps its limited
// boundary (no panel, Reset camera only).
//
// The camera is read from what the canvas shows: a screenshot of the
// middle of the rendered view is compared with the starting view, pixel by
// pixel, in the test process. The camera checks run as two independent
// tests per viewport and route (named views; pointer orbits), each a list
// of named, timed steps, so a hosted run stays well inside its time limit.
// Portable: any readable GLB member of a recent post. Nothing is written.
//
// #1849, viewport looks: the View group's Viewport look picker offers
// Artist Alley, Unity, Maya and 3ds Max (and Custom once saved), shows
// Modified after a manual edit, saves and restores one Custom look across
// a reload, asks before replacing it, reports a failed save without
// touching the old one, and returns to Artist Alley on Reset to defaults.
// Each built-in is shown to change the rendered canvas and Artist Alley to
// come back; that is evidence the look applies, not a claim of exact
// vendor parity. Looks live in each test's own browser context (local
// storage), so nothing on the instance is written. Framing (#1849 C1): with
// the narrowest look on a portrait canvas, the starting view, Fit model,
// Reset camera and Isometric show the whole model on the whole canvas, also
// when the look is in effect at load and after the canvas changes shape.

import type { Browser, BrowserContext, Locator, Page } from '@playwright/test';
import zlib from 'node:zlib';
import { test, expect } from '../../helpers/test';
import { ADMIN_STATE_PATH } from '../../helpers/auth';

type Member = { restricted?: boolean; asset?: { id: string; file_extension?: string; file_hash?: string; preview_available?: boolean } };

async function pickMember(page: Page, ext: string): Promise<{ postId: string; assetId: string }> {
  const res = await page.request.get('/api/v1/posts?limit=50');
  expect(res.status()).toBe(200);
  const items = ((await res.json()).items ?? []) as Array<{ id: string; members?: Member[] }>;
  for (const p of items) {
    const m = (p.members ?? []).find(
      (x) => !x.restricted && !!x.asset?.file_hash && (x.asset.file_extension ?? '').toLowerCase() === ext,
    );
    if (m) return { postId: p.id, assetId: m.asset!.id };
  }
  throw new Error(`none of the newest 50 posts has a readable ${ext} member; seed the instance`);
}

const PHONE = { name: 'phone 390x844', width: 390, height: 844, phone: true };
const DESKTOP = { name: 'desktop 1920x1080', width: 1920, height: 1080, phone: false };
type Viewport = typeof PHONE;

async function newContext(browser: Browser, vp: Viewport, theme: 'light' | 'dark' = 'dark'): Promise<BrowserContext> {
  const ctx = await browser.newContext({
    storageState: ADMIN_STATE_PATH,
    viewport: { width: vp.width, height: vp.height },
    hasTouch: vp.phone,
    isMobile: vp.phone,
    colorScheme: theme,
  });
  // The app's own theme preference, as a visitor would have set it.
  const baseURL = (test.info().project.use as { baseURL?: string }).baseURL ?? '';
  await ctx.addCookies([{ name: 'aa_theme', value: theme, url: baseURL, sameSite: 'Lax' }]);
  return ctx;
}
async function closeOwned(ctx: BrowserContext) {
  for (const p of ctx.pages()) await p.unrouteAll({ behavior: 'wait' }).catch(() => undefined);
  await ctx.close();
}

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

// ---- What the camera shows ------------------------------------------------
async function viewClip(dialog: Locator) {
  const canvas = dialog.locator('canvas').first();
  await expect(canvas).toBeVisible();
  const b = (await canvas.boundingBox())!;
  return {
    x: Math.floor(b.x + b.width * 0.2),
    y: Math.floor(b.y + b.height * 0.25),
    width: Math.floor(b.width * 0.6),
    height: Math.floor(b.height * 0.5),
  };
}
type Clip = Awaited<ReturnType<typeof viewClip>>;

/** An 8-bit RGB or RGBA PNG (what page.screenshot writes), decoded in the
 *  test process (#1845 C2). Decoding in the page competed with the WebGL
 *  canvas for the page's main thread, which made every comparison slow on a
 *  GPU-less hosted runner. */
function decodePng(buf: Buffer): { width: number; height: number; channels: number; data: Uint8Array } {
  if (buf.readUInt32BE(0) !== 0x89504e47) throw new Error('not a PNG');
  let off = 8;
  let width = 0, height = 0, channels = 0;
  const idat: Buffer[] = [];
  while (off < buf.length) {
    const len = buf.readUInt32BE(off);
    const type = buf.toString('ascii', off + 4, off + 8);
    const body = buf.subarray(off + 8, off + 8 + len);
    if (type === 'IHDR') {
      width = body.readUInt32BE(0);
      height = body.readUInt32BE(4);
      const depth = body[8], colour = body[9], interlace = body[12];
      if (depth !== 8 || interlace !== 0 || (colour !== 2 && colour !== 6)) throw new Error(`unsupported PNG (depth ${depth}, colour ${colour}, interlace ${interlace})`);
      channels = colour === 6 ? 4 : 3;
    } else if (type === 'IDAT') idat.push(body);
    else if (type === 'IEND') break;
    off += 12 + len;
  }
  const raw = zlib.inflateSync(Buffer.concat(idat));
  const stride = width * channels;
  const out = new Uint8Array(height * stride);
  for (let y = 0; y < height; y++) {
    const f = raw[y * (stride + 1)];
    const src = y * (stride + 1) + 1;
    const dst = y * stride;
    for (let x = 0; x < stride; x++) {
      const a = x >= channels ? out[dst + x - channels] : 0;
      const b = y > 0 ? out[dst - stride + x] : 0;
      const c = x >= channels && y > 0 ? out[dst - stride + x - channels] : 0;
      let v = raw[src + x];
      if (f === 1) v += a;
      else if (f === 2) v += b;
      else if (f === 3) v += (a + b) >> 1;
      else if (f === 4) {
        const p = a + b - c, pa = Math.abs(p - a), pb = Math.abs(p - b), pc = Math.abs(p - c);
        v += pa <= pb && pa <= pc ? a : pb <= pc ? b : c;
      }
      out[dst + x] = v & 0xff;
    }
  }
  return { width, height, channels, data: out };
}

/** Share of pixels that differ noticeably between two PNG screenshots: the
 *  same rule as before (summed RGB difference above 48), computed here. */
function difference(a: Buffer, b: Buffer): number {
  const A = decodePng(a);
  const B = decodePng(b);
  if (A.width !== B.width || A.height !== B.height) return 1;
  const n = A.width * A.height;
  let differing = 0;
  for (let i = 0; i < n; i++) {
    const ia = i * A.channels, ib = i * B.channels;
    if (Math.abs(A.data[ia] - B.data[ib]) + Math.abs(A.data[ia + 1] - B.data[ib + 1]) + Math.abs(A.data[ia + 2] - B.data[ib + 2]) > 48) differing++;
  }
  return differing / n;
}

/** A screenshot of the view once the camera has stopped moving: two
 *  consecutive captures 250 ms apart that agree. */
async function settledView(page: Page, clip: Clip): Promise<Buffer> {
  let prev = await page.screenshot({ clip });
  for (let i = 0; i < 20; i++) {
    await page.waitForTimeout(250);
    const next = await page.screenshot({ clip });
    if (difference(prev, next) < 0.002) return next;
    prev = next;
  }
  return prev;
}

// Same view: under 1% of the middle differs. Moved: over 3% differs.
const SAME = 0.01;
const MOVED = 0.03;

// ---- Controls ---------------------------------------------------------------
async function openModelTool(page: Page, dialog: Locator) {
  const front = page.locator('button[title="Front view"]').first();
  if (await front.isVisible()) return;
  await dialog.getByTestId('viewer-more-trigger').click();
  await page.getByTestId('viewer-more-panel').getByRole('menuitem', { name: /^3D Viewer/ }).first().click();
  await expect(front).toBeVisible();
}
async function closeSheet(page: Page) {
  const sheet = page.getByTestId('viewer-details-sheet-body');
  if (await sheet.isVisible()) {
    await page.keyboard.press('Escape');
    await expect(sheet).toBeHidden();
  }
}
/** The named views currently presented as selected. */
async function selectedPreset(page: Page): Promise<string[]> {
  return page.getByRole('group', { name: 'Named views' }).first().getByRole('button').evaluateAll((els) =>
    els.filter((e) => e.getAttribute('aria-pressed') === 'true').map((e) => (e.textContent ?? '').trim()),
  );
}

/** Front, from the 3D panel; the panel is closed again on a phone. */
async function chooseFront(page: Page, dialog: Locator, vp: Viewport) {
  await openModelTool(page, dialog);
  await page.locator('button[title="Front view"]').first().click();
  expect(await selectedPreset(page)).toEqual(['Front']);
  if (vp.phone) await closeSheet(page);
}

/** The shared Reset camera: the header button on desktop, More on a phone. */
async function sharedReset(page: Page, dialog: Locator, vp: Viewport) {
  if (vp.phone) {
    const more = dialog.getByTestId('viewer-more-trigger');
    await more.click();
    const item = page.getByTestId('viewer-more-panel').getByRole('menuitem', { name: 'Reset camera (R)', exact: true });
    await expect(item, 'More has no Reset camera (R) item').toBeVisible({ timeout: 15_000 });
    await item.click();
    await expect(page.getByTestId('viewer-more-panel')).toHaveCount(0);
    await expect(more, 'focus did not return to More after Reset camera').toBeFocused();
  } else {
    const button = dialog.getByRole('button', { name: 'Reset camera (R)', exact: true });
    await expect(button, 'the header has no Reset camera (R) button').toBeVisible({ timeout: 15_000 });
    await button.click();
  }
}

async function panelButton(page: Page, dialog: Locator, name: 'Reset camera' | 'Fit model', vp: Viewport) {
  await openModelTool(page, dialog);
  await page.getByRole('button', { name, exact: true }).first().click();
  if (vp.phone) await closeSheet(page);
}

async function orbit(page: Page, dialog: Locator) {
  const b = (await dialog.locator('canvas').first().boundingBox())!;
  const x = b.x + b.width * 0.5;
  const y = b.y + b.height * 0.52;
  await page.mouse.move(x, y);
  await page.mouse.down();
  await page.mouse.move(x + Math.min(160, b.width * 0.3), y + 60, { steps: 12 });
  await page.mouse.up();
}

// ---- A tiny animated GLB, built here ---------------------------------------
/** One triangle on a node with one rotation clip ("Spin", 1 s). */
function animatedGlb(): Buffer {
  const bin = Buffer.alloc(76);
  [-0.5, -0.5, 0, 0.5, -0.5, 0, 0, 0.5, 0].forEach((v, i) => bin.writeFloatLE(v, i * 4));
  [0, 1].forEach((v, i) => bin.writeFloatLE(v, 36 + i * 4));
  [0, 0, 0, 1, 0, 0.7071, 0, 0.7071].forEach((v, i) => bin.writeFloatLE(v, 44 + i * 4));
  const gltf = {
    asset: { version: '2.0' },
    scene: 0,
    scenes: [{ nodes: [0] }],
    nodes: [{ mesh: 0, name: 'Spinner' }],
    meshes: [{ primitives: [{ attributes: { POSITION: 0 } }] }],
    buffers: [{ byteLength: 76 }],
    bufferViews: [
      { buffer: 0, byteOffset: 0, byteLength: 36, target: 34962 },
      { buffer: 0, byteOffset: 36, byteLength: 8 },
      { buffer: 0, byteOffset: 44, byteLength: 32 },
    ],
    accessors: [
      { bufferView: 0, componentType: 5126, count: 3, type: 'VEC3', min: [-0.5, -0.5, 0], max: [0.5, 0.5, 0] },
      { bufferView: 1, componentType: 5126, count: 2, type: 'SCALAR', min: [0], max: [1] },
      { bufferView: 2, componentType: 5126, count: 2, type: 'VEC4' },
    ],
    animations: [{ name: 'Spin', channels: [{ sampler: 0, target: { node: 0, path: 'rotation' } }], samplers: [{ input: 1, output: 2, interpolation: 'LINEAR' }] }],
  };
  let json = Buffer.from(JSON.stringify(gltf));
  if (json.length % 4) json = Buffer.concat([json, Buffer.alloc(4 - (json.length % 4), 0x20)]);
  const chunk = (type: number, data: Buffer) => {
    const h = Buffer.alloc(8);
    h.writeUInt32LE(data.length, 0);
    h.writeUInt32LE(type, 4);
    return Buffer.concat([h, data]);
  };
  const body = Buffer.concat([chunk(0x4e4f534a, json), chunk(0x004e4942, bin)]);
  const header = Buffer.alloc(12);
  header.writeUInt32LE(0x46546c67, 0);
  header.writeUInt32LE(2, 4);
  header.writeUInt32LE(12 + body.length, 8);
  return Buffer.concat([header, body]);
}

/** The visible group headings of the open 3D panel, top to bottom. */
async function groupHeadings(page: Page): Promise<string[]> {
  const view = page.getByTestId('model-tool-view').first();
  await expect(view, 'the 3D panel has no View group').toBeVisible({ timeout: 15_000 });
  const root = view.locator('xpath=..');
  return root.evaluate((el) =>
    [...el.querySelectorAll(':scope > section h3, :scope > details > summary')]
      .filter((n) => (n as HTMLElement).offsetParent !== null)
      .map((n) => ((n.querySelector('span') ?? n).textContent ?? '').trim()),
  );
}

/** Open the viewer on a GLB and return a camera check bound to its starting
 *  view. Each check is a named step: it waits for the view to settle, then
 *  compares it with the start (same, or moved), and records the difference
 *  and the time it took. */
async function openCamera(ctx: BrowserContext, vp: Viewport, entry: 'asset' | 'post') {
  const page = await ctx.newPage();
  const dialog = await test.step('open the viewer on a GLB', async () => {
    const pick = await pickMember(page, 'glb');
    const d = await openViewer(page, entry, pick);
    await expect(d.locator('canvas').first()).toBeVisible({ timeout: 20_000 });
    await expect(d.getByText(/^Loading GLB/)).toHaveCount(0, { timeout: 20_000 });
    if (vp.phone) await closeSheet(page);
    return d;
  });
  const clip = await viewClip(dialog);
  const start = await test.step('starting view', () => settledView(page, clip));
  const report: Record<string, number | string> = {};
  const t0 = Date.now();
  const check = (label: string, expectSame: boolean) =>
    test.step(`camera: ${label} (${expectSame ? 'same as start' : 'moved'})`, async () => {
      const began = Date.now();
      const now = await settledView(page, clip);
      const d = difference(start, now);
      report[label] = Math.round(d * 10000) / 10000;
      report[`${label} ms`] = Date.now() - began;
      if (expectSame) expect(d, `${label}: the camera did not return to the starting view (${d.toFixed(4)} differs)`).toBeLessThan(SAME);
      else expect(d, `${label}: the camera did not move (${d.toFixed(4)} differs)`).toBeGreaterThan(MOVED);
    });
  Object.defineProperty(report, 'total ms', { enumerable: true, get: () => Date.now() - t0 });
  return { page, dialog, check, report };
}

test.describe('#1845 3D camera reset', () => {
  for (const vp of [DESKTOP, PHONE]) {
    for (const entry of ['asset', 'post'] as const) {
      // #1845 C2: the camera checks are split in two independent tests (named
      // views, then pointer orbits), each from a fresh viewer, so neither
      // runs near the time limit on a GPU-less hosted runner. Every check is
      // a named step with its time in the CAMERA-1845 line.
      test(`${vp.name}, ${entry} route: named views: Reset camera (header or More), the panel Reset camera, R and Fit model return the camera from Front; repeats work`, async ({ browser }) => {
        test.setTimeout(150_000);
        const ctx = await newContext(browser, vp);
        try {
          const { page, dialog, check, report } = await openCamera(ctx, vp, entry);

          // Front, then the shared Reset view.
          await chooseFront(page, dialog, vp);
          await check('front', false);
          await sharedReset(page, dialog, vp);
          await check('shared reset after front', true);
          await openModelTool(page, dialog);
          expect(await selectedPreset(page), 'Front stayed selected after Reset view').toEqual(['Isometric']);
          if (vp.phone) await closeSheet(page);

          // Front again, then the panel Reset: a repeat without a remount.
          await chooseFront(page, dialog, vp);
          await check('front again', false);
          await panelButton(page, dialog, 'Reset camera', vp);
          await check('panel reset after front', true);
          await openModelTool(page, dialog);
          expect(await selectedPreset(page), 'Front stayed selected after the panel Reset').toEqual(['Isometric']);
          await expect(page.locator('button[title="Isometric view"]').first()).toHaveAttribute('aria-pressed', 'true');
          if (vp.phone) await closeSheet(page);

          // Front once more, then R.
          await chooseFront(page, dialog, vp);
          await check('front a third time', false);
          await page.keyboard.press('r');
          await check('R after front', true);

          // Front, then Fit model: the camera returns to the starting
          // (Isometric) pose, so Isometric is shown, not Front. Front again
          // must then move the camera back to Front.
          await chooseFront(page, dialog, vp);
          await check('front before Fit model', false);
          await panelButton(page, dialog, 'Fit model', vp);
          await check('Fit model after front', true);
          await openModelTool(page, dialog);
          expect(await selectedPreset(page), 'Front stayed selected after Fit model returned the camera to Isometric').toEqual(['Isometric']);
          if (vp.phone) await closeSheet(page);
          await chooseFront(page, dialog, vp);
          await check('front again after Fit model', false);
          await panelButton(page, dialog, 'Reset camera', vp);
          await check('panel reset after the second front', true);

          console.log('CAMERA-1845', vp.name, entry, 'named views', JSON.stringify(report));
        } finally {
          await closeOwned(ctx);
        }
      });

      test(`${vp.name}, ${entry} route: pointer orbit: Reset camera (header or More) and R return the camera, no named view stays selected, Fit model frames twice`, async ({ browser }) => {
        test.setTimeout(150_000);
        const ctx = await newContext(browser, vp);
        try {
          const { page, dialog, check, report } = await openCamera(ctx, vp, entry);

          // A pointer orbit, reset by Reset camera; a second orbit, reset by R.
          await orbit(page, dialog);
          await check('orbit', false);
          await openModelTool(page, dialog);
          expect(await selectedPreset(page), 'a named view stayed selected after a manual orbit').toEqual([]);
          if (vp.phone) await closeSheet(page);
          await sharedReset(page, dialog, vp);
          await check('shared reset after orbit', true);
          await orbit(page, dialog);
          await check('second orbit', false);
          await page.keyboard.press('r');
          await check('R after the second orbit', true);

          // After the reset the starting view is Isometric again.
          await openModelTool(page, dialog);
          expect(await selectedPreset(page)).toEqual(['Isometric']);
          if (vp.phone) await closeSheet(page);

          // Fit model frames the model, twice in a row.
          await orbit(page, dialog);
          await check('orbit before Frame all', false);
          await panelButton(page, dialog, 'Fit model', vp);
          await check('Frame all', true);
          await orbit(page, dialog);
          await check('orbit before the second Frame all', false);
          await panelButton(page, dialog, 'Fit model', vp);
          await check('second Frame all', true);

          console.log('CAMERA-1845', vp.name, entry, 'pointer orbit', JSON.stringify(report));
        } finally {
          await closeOwned(ctx);
        }
      });
    }
  }

  test('desktop 1920x1080: an image keeps its own Reset view label and behaviour (zoom returns to 100%)', async ({ browser }) => {
    const ctx = await newContext(browser, DESKTOP);
    try {
      const page = await ctx.newPage();
      const pick = await pickMember(page, 'png');
      const dialog = await openViewer(page, 'asset', pick);
      const more = dialog.getByTestId('viewer-more-trigger');
      const panel = page.getByTestId('viewer-more-panel');
      await more.click();
      await panel.getByRole('menuitem', { name: /^200%/ }).click();
      await more.click();
      await expect(panel.getByRole('menuitem', { name: /^200%.*active/ })).toBeVisible();
      await page.keyboard.press('Escape');
      await expect(dialog.getByRole('button', { name: 'Reset camera (R)', exact: true })).toHaveCount(0);
      await dialog.getByRole('button', { name: 'Reset view (R)', exact: true }).click();
      await more.click();
      await expect(panel.getByRole('menuitem', { name: /^100%.*active/ })).toBeVisible();
    } finally {
      await closeOwned(ctx);
    }
  });

  for (const [vp, theme] of [[DESKTOP, 'dark'], [DESKTOP, 'light'], [PHONE, 'light'], [PHONE, 'dark']] as const) {
    for (const entry of ['asset', 'post'] as const) {
      test(`${vp.name}, ${theme}, ${entry} route: View is the first group, groups are labelled, fine tuning is collapsed and usable, targets fit`, async ({ browser }) => {
        test.setTimeout(120_000);
        const ctx = await newContext(browser, vp, theme);
        try {
          const page = await ctx.newPage();
          const pick = await pickMember(page, 'glb');
          const dialog = await openViewer(page, entry, pick);
          await expect(dialog.locator('canvas').first()).toBeVisible({ timeout: 20_000 });
          await expect(dialog.getByText(/^Loading GLB/)).toHaveCount(0, { timeout: 20_000 });
          await openModelTool(page, dialog);
          const view = page.getByTestId('model-tool-view').first();
          await expect(page.locator('html')).toHaveAttribute('data-theme', theme);
          await page.screenshot({ path: test.info().outputPath(`groups-${vp.phone ? 'phone' : 'desktop'}-${theme}-${entry}-opened.png`) });

          // View first, with its everyday actions, visible before any scrolling.
          const headings = await groupHeadings(page);
          expect(headings[0], `the first group is not View (${headings.join(' | ')})`).toBe('View');
          for (const h of ['Lighting and environment', 'Display', 'Fine tuning and statistics']) expect(headings).toContain(h);
          expect(headings.indexOf('Fine tuning and statistics')).toBeGreaterThan(headings.indexOf('Display'));
          await expect(page.getByRole('group', { name: 'Named views' }).first().getByRole('button')).toHaveCount(7);
          const fit = view.getByRole('button', { name: 'Fit model', exact: true });
          const reset = view.getByRole('button', { name: 'Reset camera', exact: true });
          for (const b of [fit, reset, view.getByRole('button', { name: 'Front', exact: true })]) {
            await expect(b).toBeInViewport();
            const box = (await b.boundingBox())!;
            expect(box.height, 'a primary View control is smaller than a comfortable target').toBeGreaterThanOrEqual(36);
          }
          // Reset to defaults is a separate control from Reset camera.
          await expect(page.getByRole('button', { name: 'Reset to defaults', exact: true })).toHaveCount(1);
          await expect(view.getByRole('button', { name: 'Reset to defaults' })).toHaveCount(0);

          // The fine-tuning group starts collapsed, opens from the keyboard, and
          // an existing control in it (Projection) still works.
          const advanced = page.getByTestId('model-tool-advanced').first();
          await expect(advanced).not.toHaveAttribute('open', '');
          await advanced.locator('summary').focus();
          await page.keyboard.press('Enter');
          await expect(advanced).toHaveAttribute('open', '');
          const ortho = advanced.getByRole('button', { name: 'Ortho', exact: true });
          await ortho.click();
          await expect(ortho).toHaveAttribute('aria-pressed', 'true');
          await advanced.getByRole('button', { name: 'Persp', exact: true }).click();
          await expect(advanced.getByRole('button', { name: 'Persp', exact: true })).toHaveAttribute('aria-pressed', 'true');

          if (vp.phone) {
            const sheet = page.getByTestId('viewer-details-sheet-body');
            const overflow = await sheet.evaluate((el) => el.scrollWidth - el.clientWidth);
            expect(overflow, 'the phone tool sheet scrolls sideways').toBeLessThanOrEqual(0);
            expect(await page.evaluate(() => document.documentElement.scrollWidth - document.documentElement.clientWidth)).toBeLessThanOrEqual(0);
          }
          // An unanimated model shows no Animation group.
          expect(headings).not.toContain('Animation');
          await page.screenshot({ path: test.info().outputPath(`groups-${vp.phone ? 'phone' : 'desktop'}-${theme}-${entry}-fine-tuning.png`) });
          console.log('GROUPS-1845', vp.name, theme, entry, JSON.stringify(headings));
        } finally {
          await closeOwned(ctx);
        }
      });
    }
  }

  test('desktop 1920x1080: a model with a clip gets an Animation group that plays', async ({ browser }) => {
    test.setTimeout(90_000);
    const ctx = await newContext(browser, DESKTOP);
    try {
      const page = await ctx.newPage();
      const pick = await pickMember(page, 'glb');
      const glb = animatedGlb();
      await page.route(
        (u) => u.pathname === `/api/v1/assets/${pick.assetId}/file`,
        (route) => (route.request().method() === 'GET' ? route.fulfill({ status: 200, contentType: 'model/gltf-binary', body: glb }) : route.continue()),
      );
      const dialog = await openViewer(page, 'asset', pick);
      await expect(dialog.locator('canvas').first()).toBeVisible({ timeout: 20_000 });
      await openModelTool(page, dialog);
      const anim = page.getByTestId('model-tool-animation').first();
      await expect(anim).toBeVisible({ timeout: 20_000 });
      await expect(anim.locator('summary')).toContainText('Animation');
      expect((await groupHeadings(page))[0]).toBe('View');
      const select = anim.getByRole('combobox');
      await expect(select.locator('option', { hasText: 'Spin' })).toHaveCount(1);
      await select.selectOption({ index: 1 });
      const play = anim.getByRole('button', { name: /▶|⏸/ }).first();
      await expect(play).toBeVisible();
      const titleBefore = await play.getAttribute('title');
      await play.click();
      await expect(play).not.toHaveAttribute('title', titleBefore ?? '');
      await page.screenshot({ path: test.info().outputPath('groups-desktop-animation.png') });
    } finally {
      await closeOwned(ctx);
    }
  });

  test('desktop 1920x1080: Marmoset keeps its boundary (no 3D panel; Reset camera calls its own reset)', async ({ browser }) => {
    test.setTimeout(60_000);
    const ctx = await newContext(browser, DESKTOP);
    try {
      const page = await ctx.newPage();
      await page.addInitScript(() => {
        (window as unknown as { __mvResets: number }).__mvResets = 0;
        (window as unknown as { marmoset: unknown }).marmoset = {
          WebViewer: class {
            domRoot: HTMLDivElement;
            constructor() {
              this.domRoot = document.createElement('div');
              this.domRoot.setAttribute('data-testid', 'mview-stub');
            }
            loadScene() {}
            resize() {}
            unload() {}
            resetCamera() {
              (window as unknown as { __mvResets: number }).__mvResets++;
            }
          },
        };
      });
      const pick = await pickMember(page, 'glb');
      await page.route(
        (u) => u.pathname === `/api/v1/assets/${pick.assetId}`,
        async (route) => {
          if (route.request().method() !== 'GET') return route.continue();
          const r = await route.fetch();
          const body = await r.json();
          body.file_extension = 'mview';
          await route.fulfill({ response: r, json: body });
        },
      );
      const dialog = await openViewer(page, 'asset', pick);
      await expect(dialog.locator('[data-testid="mview-stub"]')).toBeAttached({ timeout: 20_000 });
      const resets = () => page.evaluate(() => (window as unknown as { __mvResets: number }).__mvResets);
      const before = await resets();
      await dialog.getByTestId('viewer-more-trigger').click();
      await expect(page.getByTestId('viewer-more-panel').getByRole('menuitem', { name: /^3D Viewer/ })).toHaveCount(0);
      await page.keyboard.press('Escape');
      const reset = dialog.getByRole('button', { name: 'Reset camera (R)', exact: true });
      await expect(reset, 'the header has no Reset camera (R) button').toBeVisible({ timeout: 10_000 });
      await reset.click();
      await expect.poll(resets).toBe(before + 1);
      await page.keyboard.press('r');
      await expect.poll(resets).toBe(before + 2);
      // #513: and no pill offering 3D controls it does not have.
      await expect(dialog.getByTestId('viewer-tool-pill')).toHaveCount(0);
      // #1849: no viewport look picker for a viewer it cannot drive.
      await expect(page.getByRole('combobox', { name: 'Viewport look' })).toHaveCount(0);
    } finally {
      await closeOwned(ctx);
    }
  });
});

// ---- #513 viewport pill, phone ----------------------------------------------
test.describe('#513 3D controls pill on a phone', () => {
  for (const vp of [
    PHONE,
    { name: 'short landscape 844x390', width: 844, height: 390, phone: true },
    // The browser's own bars showing: the shortest preview. The asset
    // buttons are in the header, so the pill keeps its corner here too.
    { name: 'shorter landscape 844x320', width: 844, height: 320, phone: true },
  ]) {
    for (const entry of ['asset', 'post'] as const) {
      test(`${vp.name}, ${entry} route: the pill opens the 3D sheet, Escape returns to the pill, and the desktop tool and panel choices are untouched`, async ({ browser }) => {
        test.setTimeout(60_000);
        const ctx = await newContext(browser, vp);
        try {
          const page = await ctx.newPage();
          await page.addInitScript(() => {
            localStorage.setItem('aa.viewer.activeTool', 'details');
            localStorage.setItem('assetPlaylist.paneCollapsed', '1');
          });
          const prefs = () => page.evaluate(() => ({ tool: localStorage.getItem('aa.viewer.activeTool'), collapsed: localStorage.getItem('assetPlaylist.paneCollapsed') }));
          const dialog = await openViewer(page, entry, await pickMember(page, 'glb'));
          await expect(dialog.locator('canvas').first()).toBeVisible({ timeout: 20_000 });
          const pill = dialog.getByTestId('viewer-tool-pill');
          const sheet = page.locator('[role="dialog"][data-variant="sheet"]');
          await expect(pill, 'a model has no 3D controls pill').toHaveText('3D controls');
          const facts = await pill.evaluate((el) => {
            const p = el.getBoundingClientRect();
            const others = [...el.closest('dialog')!.querySelectorAll('button')].filter((b) => {
              const r = b.getBoundingClientRect();
              return b !== el && r.width > 0 && r.left < p.right && r.right > p.left && r.top < p.bottom && r.bottom > p.top;
            });
            const mid = document.elementFromPoint(p.left + p.width / 2, p.top + p.height / 2);
            return { box: [p.left, p.top, p.width, p.height], overlaps: others.length, pressable: !!mid && el.contains(mid), right: p.right, vw: innerWidth, inset: el.offsetParent!.getBoundingClientRect().right - p.right, nav: [...el.closest('dialog')!.querySelectorAll('[data-testid="viewer-asset-nav"]')].map((n) => n.getBoundingClientRect().bottom) };
          });
          console.log('PILL-513 phone', vp.name, entry, JSON.stringify(facts));
          expect(facts.overlaps, 'the pill overlaps another control').toBe(0);
          expect(facts.pressable).toBe(true);
          expect(facts.right).toBeLessThan(facts.vw);
          expect(facts.inset, 'the pill is not in the top right corner').toBeCloseTo(12, 0);
          for (const bottom of facts.nav) expect(bottom, 'the pill is not below the asset buttons').toBeLessThanOrEqual(facts.box[1]);

          for (const how of ['tap', 'Enter'] as const) {
            if (how === 'tap') await pill.tap();
            else await page.keyboard.press('Enter'); // focus came back to the pill
            await expect(sheet).toHaveAttribute('aria-label', '3D Viewer');
            await expect(sheet.locator('button[title="Front view"]')).toBeVisible();
            await expect(pill, `${how}: the pill still shows while its tool does`).toBeHidden();
            await page.keyboard.press('Escape');
            await expect(sheet).toHaveCount(0);
            await expect(dialog, 'Escape closed the viewer too').toHaveAttribute('open', '');
            await expect(pill).toBeVisible();
            await expect(pill, `${how}: focus did not return to the pill`).toBeFocused();
          }
          // Details stays Details, and the pill is offered again after it.
          await dialog.getByTestId('viewer-details-open').click();
          await expect(sheet).toHaveAttribute('aria-label', /Details$/); // on a post, led by its title
          await sheet.getByRole('button', { name: 'Close' }).click();
          await expect(sheet).toHaveCount(0);
          await expect(pill).toBeVisible();
          expect(await prefs(), 'the phone pill changed a desktop choice').toEqual({ tool: 'details', collapsed: '1' });
        } finally {
          await closeOwned(ctx);
        }
      });
    }
  }
});

// ---- #1849 viewport looks ---------------------------------------------------
const LOOK_OPTIONS = ['Artist Alley', 'Unity', 'Maya', '3ds Max'];
const LOOK_IDS = ['artist-alley', 'unity', 'maya', '3dsmax'] as const;

function lookPicker(page: Page): Locator {
  return page.getByTestId('model-tool-look').first().getByRole('combobox', { name: 'Viewport look' });
}
function lookStatus(page: Page): Locator {
  return page.getByTestId('model-tool-look-status').first();
}
async function optionLabels(picker: Locator): Promise<string[]> {
  return picker.locator('option').evaluateAll((els) => els.map((e) => (e.textContent ?? '').trim()));
}
/** Choose a look from the panel; the panel is closed again on a phone. */
async function chooseLook(page: Page, dialog: Locator, vp: Viewport, id: string) {
  await openModelTool(page, dialog);
  await lookPicker(page).selectOption(id);
  await expect(lookPicker(page)).toHaveValue(id);
  if (vp.phone) await closeSheet(page);
}
/** Share of the clip that is not the most common colour: the model is on
 *  screen when this is well above zero. */
function modelCoverage(buf: Buffer): number {
  const img = decodePng(buf);
  const n = img.width * img.height;
  const counts = new Map<number, number>();
  for (let i = 0; i < n; i++) {
    const o = i * img.channels;
    const key = ((img.data[o] >> 3) << 10) | ((img.data[o + 1] >> 3) << 5) | (img.data[o + 2] >> 3);
    counts.set(key, (counts.get(key) ?? 0) + 1);
  }
  let top = 0, bg = 0;
  for (const [k, c] of counts) if (c > top) { top = c; bg = k; }
  const br = (bg >> 10) << 3, bgG = ((bg >> 5) & 31) << 3, bb = (bg & 31) << 3;
  let fg = 0;
  for (let i = 0; i < n; i++) {
    const o = i * img.channels;
    if (Math.abs(img.data[o] - br) + Math.abs(img.data[o + 1] - bgG) + Math.abs(img.data[o + 2] - bb) > 48) fg++;
  }
  return fg / n;
}
/** Share of each canvas edge strip (3%) that is not background: a model cut
 *  off by the frame fills a long run of its edge; the grid's thin lines do
 *  not. */
function edgeCoverage(buf: Buffer): { left: number; right: number; top: number; bottom: number } {
  const img = decodePng(buf);
  const { width: w, height: h, channels: ch, data } = img;
  const counts = new Map<number, number>();
  for (let i = 0; i < w * h; i++) {
    const o = i * ch;
    const key = ((data[o] >> 3) << 10) | ((data[o + 1] >> 3) << 5) | (data[o + 2] >> 3);
    counts.set(key, (counts.get(key) ?? 0) + 1);
  }
  let top = 0, bg = 0;
  for (const [k, c] of counts) if (c > top) { top = c; bg = k; }
  const br = (bg >> 10) << 3, bgG = ((bg >> 5) & 31) << 3, bb = (bg & 31) << 3;
  const fg = (x: number, y: number) => {
    const o = (y * w + x) * ch;
    return Math.abs(data[o] - br) + Math.abs(data[o + 1] - bgG) + Math.abs(data[o + 2] - bb) > 48;
  };
  const strip = (x0: number, x1: number, y0: number, y1: number) => {
    let n = 0, f = 0;
    for (let y = y0; y < y1; y++) for (let x = x0; x < x1; x++) { n++; if (fg(x, y)) f++; }
    return Math.round((f / n) * 10000) / 10000;
  };
  const sx = Math.max(2, Math.floor(w * 0.03)), sy = Math.max(2, Math.floor(h * 0.03));
  return { left: strip(0, sx, 0, h), right: strip(w - sx, w, 0, h), top: strip(0, w, 0, sy), bottom: strip(0, w, h - sy, h) };
}
/** A settled screenshot of the whole canvas. */
async function wholeCanvas(page: Page, dialog: Locator): Promise<Buffer> {
  const b = (await dialog.locator('canvas').first().boundingBox())!;
  return settledView(page, { x: Math.ceil(b.x), y: Math.ceil(b.y), width: Math.floor(b.width) - 1, height: Math.floor(b.height) - 1 });
}
// A model cut off by the frame fills a long run of an edge strip; the grid's
// thin lines stay far below this.
const EDGE_MAX = 0.15;
/** The whole canvas shows the whole model: no edge strip is crowded. */
async function expectWholeCanvasFits(page: Page, dialog: Locator, name: string, label: string) {
  const whole = await wholeCanvas(page, dialog);
  await test.info().attach(name, { body: whole, contentType: 'image/png' });
  const edges = edgeCoverage(whole);
  expect(modelCoverage(whole), `${label}: the model is not on screen`).toBeGreaterThan(0.01);
  for (const side of ['left', 'right', 'top', 'bottom'] as const) {
    expect(edges[side], `${label}: the model is cut off at the ${side} edge (${JSON.stringify(edges)})`).toBeLessThan(EDGE_MAX);
  }
  return edges;
}
/** Poll the settled view until it matches a reference (software rendering
 *  can take a few frames to load an environment). */
async function expectViewNear(page: Page, clip: Clip, ref: Buffer, label: string, timeout = 30_000) {
  let last = 1;
  await expect
    .poll(async () => (last = difference(ref, await settledView(page, clip))), { timeout, intervals: [500, 1000, 2000], message: `${label}: the view did not return` })
    .toBeLessThan(SAME);
  return last;
}

test.describe('#1849 3D viewport looks', () => {
  for (const vp of [DESKTOP, PHONE]) {
    test(`${vp.name}: each built-in changes the canvas, Artist Alley comes back, Fit model and camera commands still work`, async ({ browser }) => {
      test.setTimeout(180_000);
      const ctx = await newContext(browser, vp);
      try {
        const { page, dialog, report } = await openCamera(ctx, vp, 'asset');
        const clip = await viewClip(dialog);
        await openModelTool(page, dialog);
        const picker = lookPicker(page);
        await expect(picker).toHaveValue('artist-alley');
        expect(await optionLabels(picker)).toEqual(LOOK_OPTIONS);
        await expect(page.getByTestId('model-tool-look').first()).toContainText('approximations');
        if (vp.phone) await closeSheet(page);

        // Pairwise: every built-in renders differently from every other.
        const views: Record<string, Buffer> = {};
        views['artist-alley'] = await settledView(page, clip);
        for (const id of LOOK_IDS.slice(1)) {
          await chooseLook(page, dialog, vp, id);
          views[id] = await settledView(page, clip);
        }
        for (let i = 0; i < LOOK_IDS.length; i++) {
          for (let j = i + 1; j < LOOK_IDS.length; j++) {
            const [a, b] = [LOOK_IDS[i], LOOK_IDS[j]];
            const d = difference(views[a], views[b]);
            report[`${a} vs ${b}`] = Math.round(d * 10000) / 10000;
            expect(d, `${a} and ${b} render the same (${d.toFixed(4)} differs)`).toBeGreaterThan(MOVED);
          }
        }
        for (const id of LOOK_IDS) await test.info().attach(`look-${vp.phone ? 'phone' : 'desktop'}-${id}.png`, { body: views[id], contentType: 'image/png' });

        // Applying a look moves no camera: back on Artist Alley without any
        // camera command, the view is the starting view again.
        await chooseLook(page, dialog, vp, 'artist-alley');
        report['looks keep the pose'] = await expectViewNear(page, clip, views['artist-alley'], 'Artist Alley after Unity, Maya and 3ds Max (no camera command)');

        // 3ds Max is the narrowest field of view. Fit model frames the whole
        // model on the whole canvas (#1849 C1): not cut off at any edge.
        await chooseLook(page, dialog, vp, '3dsmax');
        expect(modelCoverage(views['3dsmax']), 'the model is not on screen with the 3ds Max look').toBeGreaterThan(0.02);
        await panelButton(page, dialog, 'Fit model', vp);
        const fitted = await settledView(page, clip);
        report['3dsmax fitted coverage'] = Math.round(modelCoverage(fitted) * 10000) / 10000;
        expect(modelCoverage(fitted), 'Fit model at the 3ds Max field of view lost the model').toBeGreaterThan(0.02);
        report['3dsmax Fit model edges'] = JSON.stringify(await expectWholeCanvasFits(page, dialog, `look-${vp.phone ? 'phone' : 'desktop'}-3dsmax-fit-whole-canvas.png`, 'Fit model at the 3ds Max field of view'));
        // Control: the same measure on the centre clip, which does crop the model.
        report['control: 3dsmax centre clip edges'] = JSON.stringify(edgeCoverage(views['3dsmax']));
        await chooseFront(page, dialog, vp);
        const front = await settledView(page, clip);
        expect(difference(fitted, front), 'Front did not move the camera under the 3ds Max look').toBeGreaterThan(MOVED);
        await panelButton(page, dialog, 'Reset camera', vp);
        report['3dsmax reset'] = await expectViewNear(page, clip, fitted, 'Reset camera under the 3ds Max look');
        report['3dsmax Reset camera edges'] = JSON.stringify(await expectWholeCanvasFits(page, dialog, `look-${vp.phone ? 'phone' : 'desktop'}-3dsmax-reset-whole-canvas.png`, 'Reset camera at the 3ds Max field of view'));

        // Artist Alley round trip from the same camera pose: switch back,
        // then Fit model again, and the view is the starting view.
        await chooseLook(page, dialog, vp, 'artist-alley');
        await panelButton(page, dialog, 'Fit model', vp);
        report['artist-alley round trip'] = await expectViewNear(page, clip, views['artist-alley'], 'Artist Alley round trip after Fit model');

        if (vp.phone) {
          await openModelTool(page, dialog);
          const sheet = page.getByTestId('viewer-details-sheet-body');
          expect(await sheet.evaluate((el) => el.scrollWidth - el.clientWidth), 'the phone tool sheet scrolls sideways').toBeLessThanOrEqual(0);
          expect(await page.evaluate(() => document.documentElement.scrollWidth - document.documentElement.clientWidth)).toBeLessThanOrEqual(0);
          const look = page.getByTestId('model-tool-look').first();
          await look.scrollIntoViewIfNeeded();
          for (const c of [picker, look.getByRole('button', { name: 'Save as Custom', exact: true })]) {
            const box = (await c.boundingBox())!;
            expect(box.x, 'a look control starts off screen').toBeGreaterThanOrEqual(0);
            expect(box.x + box.width, 'a look control ends off screen').toBeLessThanOrEqual(vp.width);
          }
          expect((await picker.boundingBox())!.height, 'the look picker is smaller than a comfortable target').toBeGreaterThanOrEqual(36);
          await page.screenshot({ path: test.info().outputPath('look-phone-sheet.png') });
        } else {
          await page.screenshot({ path: test.info().outputPath('look-desktop-panel.png') });
        }
        console.log('LOOKS-1849', vp.name, JSON.stringify(report));
      } finally {
        await closeOwned(ctx);
      }
    });

    test(`${vp.name}: Modified after a manual edit, Save as Custom, restore after a reload, confirm before replacing, Reset to defaults keeps Custom`, async ({ browser }) => {
      test.setTimeout(150_000);
      const ctx = await newContext(browser, vp);
      try {
        const page = await ctx.newPage();
        const pick = await pickMember(page, 'glb');
        let dialog = await openViewer(page, 'asset', pick);
        await expect(dialog.locator('canvas').first()).toBeVisible({ timeout: 20_000 });
        await openModelTool(page, dialog);
        const picker = lookPicker(page);
        const save = page.getByTestId('model-tool-look').first().getByRole('button', { name: 'Save as Custom', exact: true });
        const env = (name: string) => page.locator(`button[title="${name} HDRI"]`).first();

        if (vp.phone) {
          await picker.selectOption('unity');
        } else {
          // Keyboard: the picker is reachable and changes with the arrow keys.
          await picker.focus();
          await page.keyboard.press('ArrowDown');
          await expect(picker).toBeFocused();
        }
        await expect(picker).toHaveValue('unity');
        await expect(lookStatus(page)).toHaveText('');

        // A manual edit departs from Unity.
        await env('City').click();
        await expect(picker).toHaveValue('modified');
        await expect(picker.locator('option:checked')).toHaveText('Modified');
        await expect(lookStatus(page)).toHaveText('Changed from Unity');

        // Save as Custom (none saved yet: no question).
        await save.click();
        await expect(picker).toHaveValue('custom');
        await expect(lookStatus(page)).toHaveText('Saved as Custom.');
        expect(await optionLabels(picker)).toEqual([...LOOK_OPTIONS, 'Custom']);

        // A built-in, then Custom from the picker restores the saved look.
        await picker.selectOption('maya');
        await expect(env('Studio')).toHaveAttribute('aria-pressed', 'true');
        await picker.selectOption('custom');
        await expect(picker).toHaveValue('custom');
        await expect(env('City')).toHaveAttribute('aria-pressed', 'true');

        // Reload: the choice and the saved look come back.
        await page.reload();
        dialog = page.getByTestId('asset-playlist');
        await expect(dialog.locator('canvas').first()).toBeVisible({ timeout: 20_000 });
        await openModelTool(page, dialog);
        await expect(picker).toHaveValue('custom');
        await expect(env('City')).toHaveAttribute('aria-pressed', 'true');

        // Replacing a different saved look asks first; declining keeps it.
        await env('Night').click();
        await expect(picker).toHaveValue('modified');
        await expect(lookStatus(page)).toHaveText('Changed from Custom');
        let asked = '';
        page.once('dialog', (d) => { asked = d.message(); void d.dismiss(); });
        await save.click();
        await expect.poll(() => asked).toBe('Replace your saved Custom look with the current settings?');
        await expect(picker).toHaveValue('modified');
        await picker.selectOption('custom');
        await expect(env('City')).toHaveAttribute('aria-pressed', 'true');
        await env('Night').click();
        page.once('dialog', (d) => void d.accept());
        await save.click();
        await expect(picker).toHaveValue('custom');
        await picker.selectOption('artist-alley');
        await picker.selectOption('custom');
        await expect(env('Night')).toHaveAttribute('aria-pressed', 'true');

        // Reset to defaults: Artist Alley, with Custom still offered.
        page.once('dialog', (d) => void d.accept());
        await page.getByRole('button', { name: 'Reset to defaults', exact: true }).first().click();
        await expect(picker).toHaveValue('artist-alley');
        await expect(env('Studio')).toHaveAttribute('aria-pressed', 'true');
        expect(await optionLabels(picker)).toEqual([...LOOK_OPTIONS, 'Custom']);
        await picker.selectOption('custom');
        await expect(env('Night')).toHaveAttribute('aria-pressed', 'true');

        // The saved camera pose is a separate control and still works.
        await expect(page.getByRole('group', { name: 'Saved view' }).first().getByRole('button', { name: 'Save view', exact: true })).toBeEnabled();
        await page.screenshot({ path: test.info().outputPath(`look-${vp.phone ? 'phone' : 'desktop'}-custom.png`) });
      } finally {
        await closeOwned(ctx);
      }
    });
  }

  test('phone 390x844: a narrow look already chosen at load is framed, and Fit model, Reset camera and Isometric agree', async ({ browser }) => {
    test.setTimeout(150_000);
    const ctx = await newContext(browser, PHONE);
    try {
      const page = await ctx.newPage();
      const pick = await pickMember(page, 'glb');
      let dialog = await openViewer(page, 'asset', pick);
      await expect(dialog.locator('canvas').first()).toBeVisible({ timeout: 20_000 });
      await expect(dialog.getByText(/^Loading GLB/)).toHaveCount(0, { timeout: 20_000 });
      await closeSheet(page);
      await chooseLook(page, dialog, PHONE, '3dsmax');
      // Load again with 3ds Max already in effect.
      await page.reload();
      dialog = page.getByTestId('asset-playlist');
      await expect(dialog.locator('canvas').first()).toBeVisible({ timeout: 20_000 });
      await expect(dialog.getByText(/^Loading GLB/)).toHaveCount(0, { timeout: 20_000 });
      await closeSheet(page);
      await openModelTool(page, dialog);
      await expect(lookPicker(page)).toHaveValue('3dsmax');
      await closeSheet(page);
      const clip = await viewClip(dialog);
      const report: Record<string, number | string> = {};
      report['initial edges'] = JSON.stringify(await expectWholeCanvasFits(page, dialog, 'look-phone-3dsmax-initial-whole-canvas.png', 'the starting view with 3ds Max at load'));
      const start = await settledView(page, clip);
      await orbit(page, dialog);
      expect(difference(start, await settledView(page, clip)), 'the orbit did not move the camera').toBeGreaterThan(MOVED);
      await panelButton(page, dialog, 'Fit model', PHONE);
      report['Fit model'] = await expectViewNear(page, clip, start, 'Fit model with 3ds Max at load');
      report['Fit model edges'] = JSON.stringify(await expectWholeCanvasFits(page, dialog, 'look-phone-3dsmax-initial-fit-whole-canvas.png', 'Fit model with 3ds Max at load'));
      await chooseFront(page, dialog, PHONE);
      await panelButton(page, dialog, 'Reset camera', PHONE);
      report['Reset camera'] = await expectViewNear(page, clip, start, 'Reset camera with 3ds Max at load');
      await chooseFront(page, dialog, PHONE);
      await openModelTool(page, dialog);
      await page.locator('button[title="Isometric view"]').first().click();
      expect(await selectedPreset(page)).toEqual(['Isometric']);
      await closeSheet(page);
      report['Isometric'] = await expectViewNear(page, clip, start, 'the Isometric named view with 3ds Max at load');
      console.log('LOOKS-1849 initial narrow look', JSON.stringify(report));
    } finally {
      await closeOwned(ctx);
    }
  });

  test('desktop then portrait: after the canvas changes shape, Reset camera and Fit model frame for the new size; the saved view still restores', async ({ browser }) => {
    test.setTimeout(150_000);
    const ctx = await newContext(browser, DESKTOP);
    try {
      const page = await ctx.newPage();
      const pick = await pickMember(page, 'glb');
      const dialog = await openViewer(page, 'asset', pick);
      await expect(dialog.locator('canvas').first()).toBeVisible({ timeout: 20_000 });
      await expect(dialog.getByText(/^Loading GLB/)).toHaveCount(0, { timeout: 20_000 });
      const report: Record<string, number | string> = {};

      // The saved camera pose, under the default look: orbit, save, Fit
      // model, restore.
      await openModelTool(page, dialog);
      const deskClip = await viewClip(dialog);
      await orbit(page, dialog);
      const orbited = await settledView(page, deskClip);
      await page.getByRole('group', { name: 'Saved view' }).first().getByRole('button', { name: 'Save view', exact: true }).click();
      await panelButton(page, dialog, 'Fit model', DESKTOP);
      expect(difference(orbited, await settledView(page, deskClip)), 'Fit model did not move the camera from the orbit').toBeGreaterThan(MOVED);
      await page.getByRole('group', { name: 'Saved view' }).first().getByRole('button', { name: 'Restore', exact: true }).click();
      report['saved view restored'] = await expectViewNear(page, deskClip, orbited, 'restoring the saved view');
      await panelButton(page, dialog, 'Fit model', DESKTOP);

      // 3ds Max on the wide canvas, framed for it.
      await chooseLook(page, dialog, DESKTOP, '3dsmax');
      await panelButton(page, dialog, 'Fit model', DESKTOP);
      report['wide Fit model edges'] = JSON.stringify(await expectWholeCanvasFits(page, dialog, 'look-desktop-3dsmax-wide-fit-whole-canvas.png', 'Fit model on the wide canvas'));

      // The window becomes a portrait phone-sized one. A resize alone keeps
      // the pose; Reset camera (R) and Fit model must use the new shape.
      await page.setViewportSize({ width: 390, height: 844 });
      await closeSheet(page);
      // Wait for the new layout to settle (the canvas keeps one size over
      // several reads) before the command, so it measures the final shape.
      const canvasSize = async () => {
        const b = await dialog.locator('canvas').first().boundingBox();
        return b ? `${Math.round(b.width)}x${Math.round(b.height)}` : 'none';
      };
      let seen: string[] = [];
      await expect.poll(async () => {
        seen = [...seen.slice(-3), await canvasSize()];
        const [w, h] = seen[seen.length - 1].split('x').map(Number);
        return seen.length === 4 && seen.every((x) => x === seen[0]) && w / h < 0.8;
      }, { message: 'the canvas did not settle into a portrait shape', intervals: [400], timeout: 20_000 }).toBe(true);
      report['portrait canvas'] = seen[0];
      const portraitClip = await viewClip(dialog);
      await page.keyboard.press('r');
      report['R after resize edges'] = JSON.stringify(await expectWholeCanvasFits(page, dialog, 'look-portrait-3dsmax-reset-after-resize-whole-canvas.png', 'Reset camera (R) after the canvas became portrait'));
      const afterReset = await settledView(page, portraitClip);
      await orbit(page, dialog);
      // Let the orbit's damping come to rest first, as the other camera checks do.
      expect(difference(afterReset, await settledView(page, portraitClip)), 'the orbit did not move the camera').toBeGreaterThan(MOVED);
      await panelButton(page, dialog, 'Fit model', PHONE);
      report['Fit model after resize'] = await expectViewNear(page, portraitClip, afterReset, 'Fit model after the canvas became portrait');
      report['Fit model after resize edges'] = JSON.stringify(await expectWholeCanvasFits(page, dialog, 'look-portrait-3dsmax-fit-after-resize-whole-canvas.png', 'Fit model after the canvas became portrait'));
      console.log('LOOKS-1849 resize', JSON.stringify(report));
    } finally {
      await closeOwned(ctx);
    }
  });

  test('desktop 1920x1080: a save the viewer cannot keep reports failure and leaves the saved Custom look unchanged', async ({ browser }) => {
    test.setTimeout(90_000);
    const ctx = await newContext(browser, DESKTOP);
    try {
      const page = await ctx.newPage();
      const pick = await pickMember(page, 'glb');
      let dialog = await openViewer(page, 'asset', pick);
      await expect(dialog.locator('canvas').first()).toBeVisible({ timeout: 20_000 });
      await openModelTool(page, dialog);
      const picker = lookPicker(page);
      const save = page.getByTestId('model-tool-look').first().getByRole('button', { name: 'Save as Custom', exact: true });
      await picker.selectOption('maya');
      await save.click();
      await expect(picker).toHaveValue('custom');
      const stored = () => page.evaluate(() => localStorage.getItem('aa.model.viewport.custom'));
      const before = await stored();
      expect(before).toContain('"fov":38');

      // An older stored preference the viewer cannot show (a 120 degree field of view).
      await page.evaluate(() => localStorage.setItem('aa.model.fov', '120'));
      await page.reload();
      dialog = page.getByTestId('asset-playlist');
      await expect(dialog.locator('canvas').first()).toBeVisible({ timeout: 20_000 });
      await openModelTool(page, dialog);
      await expect(picker).toHaveValue('modified');
      page.once('dialog', (d) => void d.accept());
      await save.click();
      await expect(page.getByRole('alert').filter({ hasText: "Couldn't save" })).toBeVisible();
      await expect(picker).toHaveValue('modified');
      expect(await stored(), 'a failed save overwrote the saved Custom look').toBe(before);

      // The old Custom look still restores, and clears the notice.
      await picker.selectOption('custom');
      await expect(picker).toHaveValue('custom');
      await expect(page.getByRole('alert').filter({ hasText: "Couldn't save" })).toHaveCount(0);
      await page.screenshot({ path: test.info().outputPath('look-desktop-save-failed-recovered.png') });
    } finally {
      await closeOwned(ctx);
    }
  });
});
