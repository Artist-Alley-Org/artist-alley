// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// #1837 (first slice): the viewer's SELECTED labels are readable in every
// theme. Selected rows and toggles used the brand accent as small text;
// on the light panel that measured about 4.1:1 (More menu) and 4.0:1
// (phone Details button), under the 4.5:1 normal-text minimum
// (https://www.w3.org/WAI/WCAG22/Understanding/contrast-minimum.html).
//
// Contrast is measured from the browser's own computed colours: the
// label's colour against the background actually behind it, with every
// translucent layer (the selected tint) composited down to the first
// opaque one. A 1x1 canvas converts any CSS colour (oklch included) to
// sRGB, so nothing here re-implements a colour space.
//
// Themes come from separate contexts: the aa_theme cookie for Light and
// Dark, and aa_theme=system plus the device colour scheme for System.
// Nothing calls the theme picker, so the shared account's saved
// preference is never written.
//
// The System case switches the device scheme while a real seeded video
// (the same HLS fixture #1836's spec plays) is playing, and proves the
// viewer stayed put: the same media element, time still advancing,
// still playing, and the same focused control.

import { test, expect, type Page, type Locator } from '@playwright/test';
import { ADMIN_STATE_PATH } from '../../helpers/auth';

test.use({ storageState: ADMIN_STATE_PATH });

const MIN = 4.5;

async function setTheme(page: Page, value: 'light' | 'dark' | 'system') {
  const base = new URL(test.info().project.use.baseURL ?? 'http://localhost:5200');
  await page.context().addCookies([{ name: 'aa_theme', value, domain: base.hostname, path: '/' }]);
}

/** WCAG contrast of an element's text colour against what is behind it. */
function contrastOf(loc: Locator): Promise<{ ratio: number; fg: string; bg: string }> {
  return loc.evaluate((el) => {
    const cv = document.createElement('canvas');
    cv.width = cv.height = 1;
    const ctx = cv.getContext('2d', { willReadFrequently: true })!;
    const rgba = (c: string): [number, number, number, number] => {
      ctx.clearRect(0, 0, 1, 1);
      ctx.fillStyle = '#000';
      ctx.fillStyle = c;
      ctx.fillRect(0, 0, 1, 1);
      const d = ctx.getImageData(0, 0, 1, 1).data;
      return [d[0], d[1], d[2], d[3] / 255];
    };
    const over = (top: number[], under: number[]) => {
      const a = top[3];
      return [0, 1, 2].map((i) => top[i] * a + under[i] * (1 - a)).concat(1);
    };
    // Background layers from the element outwards, to the first opaque one.
    const layers: number[][] = [];
    for (let n: Element | null = el; n; n = n.parentElement) {
      const c = rgba(getComputedStyle(n).backgroundColor);
      if (c[3] > 0) layers.push(c);
      if (c[3] >= 1) break;
    }
    let bg = [255, 255, 255, 1];
    for (let i = layers.length - 1; i >= 0; i--) bg = layers[i][3] >= 1 ? layers[i] : over(layers[i], bg);
    const fg = over(rgba(getComputedStyle(el).color), bg);
    const lum = (c: number[]) => {
      const [r, g, b] = c.slice(0, 3).map((v) => {
        const s = v / 255;
        return s <= 0.03928 ? s / 12.92 : ((s + 0.055) / 1.055) ** 2.4;
      });
      return 0.2126 * r + 0.7152 * g + 0.0722 * b;
    };
    const [l1, l2] = [lum(fg), lum(bg)].sort((a, b) => b - a);
    const hex = (c: number[]) => '#' + c.slice(0, 3).map((v) => Math.round(v).toString(16).padStart(2, '0')).join('');
    return { ratio: Math.round(((l1 + 0.05) / (l2 + 0.05)) * 100) / 100, fg: hex(fg), bg: hex(bg) };
  });
}

type LMember = {
  asset_id: string;
  restricted?: boolean;
  asset?: {
    id: string; asset_type?: number | null; file_extension?: string; file_hash?: string;
    preview_available?: boolean; restricted?: boolean; status?: string; pixel_width?: number; pixel_height?: number;
  };
};
// A plain raster the image viewer shows as itself: a browser-native
// format, not an asset type that routes elsewhere (6 archive, 11
// audiobook, 13 sprite atlas), readable (not withheld, original hash,
// servable preview, real pixel size) and in the ordinary active state.
const RASTER_EXTS = /^(png|jpe?g|webp)$/i;
const OTHER_VIEW_TYPES = new Set([6, 11, 13]);
const isPlainRaster = (m: LMember) => {
  const a = m.asset;
  return !!a && !m.restricted && !a.restricted && !!a.file_hash && !!a.preview_available && a.status === 'active' &&
    RASTER_EXTS.test(a.file_extension ?? '') && !(a.asset_type != null && OTHER_VIEW_TYPES.has(a.asset_type)) &&
    (a.pixel_width ?? 0) > 0 && (a.pixel_height ?? 0) > 0;
};

/** The image the selected-label checks run on: a real readable raster
 *  from the current corpus, chosen by what it is rather than by id. The
 *  list is newest first, so the LAST match is the oldest (seeded) one,
 *  never a fixture another spec is creating and deleting meanwhile. Its
 *  real post is opened on it (cover pinned browser-locally, as the
 *  video specs do), and the test proves the viewer shows that image:
 *  the More menu's zoom rows (100% among them) only exist once the
 *  wrapped image is really on screen. */
async function openImagePost(page: Page) {
  const res = await page.request.get('/api/v1/posts?kind=image&limit=50');
  expect(res.status()).toBe(200);
  const posts = ((await res.json()).items ?? []) as Array<{ id: string; members?: LMember[] }>;
  let pick: { postId: string; assetId: string; ext: string } | null = null;
  for (const p of posts) {
    const m = (p.members ?? []).find(isPlainRaster);
    if (m) pick = { postId: p.id, assetId: m.asset!.id, ext: (m.asset!.file_extension ?? '').toLowerCase() };
  }
  expect(pick, 'no readable plain raster among the newest 50 image posts').toBeTruthy();
  const chosen = pick!;
  await page.route((u) => u.pathname === `/api/v1/posts/${chosen.postId}`, async (route) => {
    if (route.request().method() !== 'GET') return route.continue();
    const r = await route.fetch();
    const body = (await r.json()) as { cover_asset_id?: string };
    body.cover_asset_id = chosen.assetId;
    await route.fulfill({ response: r, json: body });
  });
  await page.goto(`/?post=${chosen.postId}`);
  await expect(page.getByTestId('asset-playlist')).toHaveAttribute('open', '', { timeout: 30_000 });
  await expect(page.getByTestId('viewer-header')).toBeVisible();
  await expectImageShown(page, chosen.assetId);
  console.log('THEME-1837 image', JSON.stringify(chosen));
  return chosen;
}

/** The chosen image is the mounted member and has really decoded. */
async function expectImageShown(page: Page, assetId: string) {
  const img = page.getByTestId('asset-playlist').locator(`img[src="/api/v1/assets/${assetId}/file"]`);
  await expect(img).toBeVisible({ timeout: 30_000 });
  await expect.poll(() => img.evaluate((i) => (i as HTMLImageElement).complete && (i as HTMLImageElement).naturalWidth > 0), { timeout: 30_000 }).toBe(true);
}

/** Open More and return its selected rows (the ones carrying a check). */
async function moreSelectedRows(page: Page) {
  await page.getByTestId('viewer-more-trigger').click();
  const panel = page.getByTestId('viewer-more-panel');
  await expect(panel).toBeVisible();
  await page.mouse.move(1, 1); // no hover tint on the measured rows
  return panel.locator('[role="menuitem"]').filter({ has: page.locator('span[aria-hidden="true"]', { hasText: '✓' }) });
}

async function measureRows(rows: Locator) {
  const out: Array<{ label: string; ratio: number; fg: string; bg: string }> = [];
  for (let i = 0; i < (await rows.count()); i++) {
    const row = rows.nth(i);
    out.push({ label: (await row.innerText()).replace(/\s+/g, ' ').trim(), ...(await contrastOf(row)) });
  }
  return out;
}

for (const theme of ['light', 'dark'] as const) {
  test.describe(`#1837 viewer selected labels, ${theme}`, () => {
    test(`desktop More: the active rows clear ${MIN}:1, windowed and maximized`, async ({ page }) => {
      test.setTimeout(90_000);
      await page.setViewportSize({ width: 1440, height: 900 });
      await setTheme(page, theme);
      const image = await openImagePost(page);
      await expect(page.locator('html')).toHaveClass(new RegExp(`\\b${theme}\\b`));
      const results: Record<string, unknown> = { image };
      for (const mode of ['windowed', 'maximized'] as const) {
        if (mode === 'maximized') {
          // Desktop: the window control in the header.
          const max = page.getByTestId('viewer-actions').getByRole('button', { name: 'Maximize' });
          if (!(await max.isVisible().catch(() => false))) {
            results.maximized = 'not offered';
            break;
          }
          await max.click();
          await expect(page.getByTestId('viewer-actions').getByRole('button', { name: 'Restore' })).toBeVisible();
          await expectImageShown(page, image.assetId);
        }
        const rows = await moreSelectedRows(page);
        const m = await measureRows(rows);
        expect(m.length, 'the More menu shows at least one selected row').toBeGreaterThan(0);
        expect(m.map((r) => r.label).join(' | ')).toMatch(/100%/);
        for (const r of m) expect(r.ratio, `${theme} ${mode} "${r.label}" ${r.fg} on ${r.bg}`).toBeGreaterThanOrEqual(MIN);
        results[mode] = m;
        await page.keyboard.press('Escape');
        await expect(page.getByTestId('viewer-more-panel')).toBeHidden();
      }
      console.log(`THEME-1837 desktop-${theme}`, JSON.stringify(results));
    });

    test(`phone 390x844: the open Details button and the More rows clear ${MIN}:1`, async ({ page }) => {
      test.setTimeout(90_000);
      await page.setViewportSize({ width: 390, height: 844 });
      await setTheme(page, theme);
      await openImagePost(page);
      const details = page.getByTestId('viewer-details-open');
      await expect(details).toBeVisible();
      await details.click();
      await expect(details).toHaveAttribute('aria-expanded', 'true');
      const d = await contrastOf(details);
      expect(d.ratio, `${theme} phone Details ${d.fg} on ${d.bg}`).toBeGreaterThanOrEqual(MIN);
      await page.keyboard.press('Escape');
      await expect(details).toHaveAttribute('aria-expanded', 'false');
      const m = await measureRows(await moreSelectedRows(page));
      expect(m.length).toBeGreaterThan(0);
      for (const r of m) expect(r.ratio, `${theme} phone More "${r.label}" ${r.fg} on ${r.bg}`).toBeGreaterThanOrEqual(MIN);
      console.log(`THEME-1837 phone-${theme}`, JSON.stringify({ details: d, more: m }));
    });
  });
}

test.describe('#1837 System follows the device while a video plays', () => {
  test.use({ colorScheme: 'light', viewport: { width: 1440, height: 900 } });

  type SMember = { restricted?: boolean; asset?: { id: string; file_extension?: string; file_hash?: string; preview_available?: boolean } };

  test('switching the device scheme repaints the viewer in place: same video, still playing, time continuous, focus kept, the active speed readable in both', async ({ page }) => {
    test.setTimeout(120_000);
    await setTheme(page, 'system');
    // The playable seeded video, as #1836's spec opens it.
    const res = await page.request.get('/api/v1/posts?kind=video&limit=50');
    expect(res.status()).toBe(200);
    const posts = ((await res.json()).items ?? []) as Array<{ id: string; members?: SMember[] }>;
    let pick: { postId: string; assetId: string } | null = null;
    for (const p of posts) {
      const m = (p.members ?? []).find((x) => !x.restricted && !!x.asset?.file_hash && !!x.asset.preview_available &&
        ['mp4', 'webm', 'mov', 'mkv', 'm4v'].includes((x.asset.file_extension ?? '').toLowerCase()));
      if (m) { pick = { postId: p.id, assetId: m.asset!.id }; break; }
    }
    expect(pick, 'no readable seeded video among the newest 50 video posts').toBeTruthy();
    await page.route((u) => u.pathname === `/api/v1/posts/${pick!.postId}`, async (route) => {
      if (route.request().method() !== 'GET') return route.continue();
      const r = await route.fetch();
      const body = (await r.json()) as { cover_asset_id?: string };
      body.cover_asset_id = pick!.assetId;
      await route.fulfill({ response: r, json: body });
    });
    await page.goto(`/?post=${pick!.postId}`);
    const dialog = page.getByTestId('asset-playlist');
    await expect(dialog).toHaveAttribute('open', '');
    await expect(page.locator('html')).toHaveClass(/\blight\b/);
    const video = dialog.locator('video').first();
    await expect.poll(() => video.evaluate((v) => (v as HTMLVideoElement).readyState >= 2), { timeout: 30_000 }).toBe(true);

    // Playing (the viewer may autoplay; otherwise the real play control),
    // proven by the media clock, not by any DOM state.
    const state = () => video.evaluate((v) => {
      const m = v as HTMLVideoElement & { __aa1837?: string };
      return { t: m.currentTime, paused: m.paused, mark: m.__aa1837 ?? null };
    });
    if ((await state()).paused) await dialog.getByTestId('viewer-transport-play').click();
    await expect.poll(async () => (await state()).paused).toBe(false);
    const t0 = (await state()).t;
    await expect.poll(async () => (await state()).t, { timeout: 10_000 }).toBeGreaterThan(t0 + 0.3);
    await video.evaluate((v) => { (v as HTMLVideoElement & { __aa1837?: string }).__aa1837 = 'same-element'; });

    // The active speed: focused (the observable viewer control) and readable.
    const speed = dialog.getByRole('button', { name: '1×', pressed: true });
    await speed.focus();
    const focused = () => speed.evaluate((el) => document.activeElement === el);
    const light1 = await contrastOf(speed);
    expect(light1.ratio, `light 1× ${light1.fg} on ${light1.bg}`).toBeGreaterThanOrEqual(MIN);

    const steps: unknown[] = [{ scheme: 'light', contrast: light1, ...(await state()) }];
    for (const scheme of ['dark', 'light'] as const) {
      const before = await state();
      await page.emulateMedia({ colorScheme: scheme });
      await expect(page.locator('html')).toHaveClass(new RegExp(`\\b${scheme}\\b`));
      const after = await state();
      expect(after.mark, 'the same media element').toBe('same-element');
      expect(after.paused, 'still playing').toBe(false);
      expect(after.t, 'time did not jump back').toBeGreaterThanOrEqual(before.t);
      await expect.poll(async () => (await state()).t, { timeout: 10_000 }).toBeGreaterThan(after.t + 0.3);
      expect(await focused(), 'focus stayed on the active speed').toBe(true);
      const c = await contrastOf(speed);
      expect(c.ratio, `${scheme} 1× ${c.fg} on ${c.bg}`).toBeGreaterThanOrEqual(MIN);
      steps.push({ scheme, contrast: c, before, after });
    }
    console.log('THEME-1837 system-switch', JSON.stringify(steps));
  });
});
