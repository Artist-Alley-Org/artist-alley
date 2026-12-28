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
// The camera is read from what the canvas shows: the middle of the
// rendered view is compared with the starting view, in the browser.
// Portable: any readable GLB member of a recent post. Nothing is written.

import type { Browser, BrowserContext, Locator, Page } from '@playwright/test';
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

/** Share of pixels that differ noticeably between two PNG screenshots. */
async function difference(page: Page, a: Buffer, b: Buffer): Promise<number> {
  return page.evaluate(async ({ a, b }) => {
    const decode = async (s: string) => {
      const bin = atob(s);
      const u = new Uint8Array(bin.length);
      for (let i = 0; i < bin.length; i++) u[i] = bin.charCodeAt(i);
      const bmp = await createImageBitmap(new Blob([u], { type: 'image/png' }));
      const c = new OffscreenCanvas(bmp.width, bmp.height);
      const x = c.getContext('2d')!;
      x.drawImage(bmp, 0, 0);
      return x.getImageData(0, 0, bmp.width, bmp.height).data;
    };
    const A = await decode(a);
    const B = await decode(b);
    if (A.length !== B.length) return 1;
    let n = 0;
    for (let i = 0; i < A.length; i += 4) {
      if (Math.abs(A[i] - B[i]) + Math.abs(A[i + 1] - B[i + 1]) + Math.abs(A[i + 2] - B[i + 2]) > 48) n++;
    }
    return n / (A.length / 4);
  }, { a: a.toString('base64'), b: b.toString('base64') });
}

/** A screenshot of the view once the camera has stopped moving. */
async function settledView(page: Page, clip: Clip): Promise<Buffer> {
  let prev = await page.screenshot({ clip });
  for (let i = 0; i < 20; i++) {
    await page.waitForTimeout(250);
    const next = await page.screenshot({ clip });
    if ((await difference(page, prev, next)) < 0.002) return next;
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

test.describe('#1845 3D camera reset', () => {
  for (const vp of [DESKTOP, PHONE]) {
    for (const entry of ['asset', 'post'] as const) {
      test(`${vp.name}, ${entry} route: Reset camera (header or More), R and the panel Reset camera return the camera from Front or an orbit; Fit model and repeats work`, async ({ browser }) => {
        test.setTimeout(150_000);
        const ctx = await newContext(browser, vp);
        try {
          const page = await ctx.newPage();
          const pick = await pickMember(page, 'glb');
          const dialog = await openViewer(page, entry, pick);
          await expect(dialog.locator('canvas').first()).toBeVisible({ timeout: 20_000 });
          await expect(dialog.getByText(/^Loading GLB/)).toHaveCount(0, { timeout: 20_000 });
          if (vp.phone) await closeSheet(page);
          const clip = await viewClip(dialog);
          const start = await settledView(page, clip);
          const report: Record<string, number> = {};
          const check = async (label: string, expectSame: boolean) => {
            const now = await settledView(page, clip);
            const d = await difference(page, start, now);
            report[label] = Math.round(d * 10000) / 10000;
            if (expectSame) expect(d, `${label}: the camera did not return to the starting view (${d.toFixed(4)} differs)`).toBeLessThan(SAME);
            else expect(d, `${label}: the camera did not move (${d.toFixed(4)} differs)`).toBeGreaterThan(MOVED);
          };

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

          console.log('CAMERA-1845', vp.name, entry, JSON.stringify(report));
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
    } finally {
      await closeOwned(ctx);
    }
  });
});
