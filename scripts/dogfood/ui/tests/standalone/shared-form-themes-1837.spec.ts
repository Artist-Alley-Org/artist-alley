// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// #1837: shared form surfaces are readable in every theme.
//
// /account/preferences: the selected Theme and Language chips used the
// brand accent on its own 10% tint (3.62:1 in Light), the "Saved" status
// used the success colour on the success container (4.39:1), and the
// notification preferences load error used the danger colour on its tint
// (4.02:1). /search/advanced: the enabled sticky Search button faded the
// whole button on hover (opacity 0.9), about 3.9:1 in Light.
// The normal-text minimum is 4.5:1
// (https://www.w3.org/WAI/WCAG22/Understanding/contrast-minimum.html).
//
// Contrast is the browser's own computed colours, the text against what
// is actually behind it: translucent background layers are composited
// down to the first opaque one, and an element with opacity below 1 is
// composited as a group (text and fill together) over what lies behind
// it, which is what a hover fade does. A 1x1 canvas converts oklch to
// sRGB.
//
// No shared writes: themes come from the aa_theme cookie, the "Saved"
// case answers the exact self theme PATCH in the browser, the load error
// aborts the preferences GET in the browser, and any other account write
// fails the test.

import { test, expect, type Page, type Locator } from '@playwright/test';
import { ADMIN_STATE_PATH } from '../../helpers/auth';

test.use({ storageState: ADMIN_STATE_PATH });

const MIN = 4.5;

async function setTheme(page: Page, theme: 'light' | 'dark', device: 'light' | 'dark') {
  const base = new URL(test.info().project.use.baseURL ?? 'http://localhost:5200');
  await page.context().addCookies([{ name: 'aa_theme', value: theme, domain: base.hostname, path: '/' }]);
  await page.emulateMedia({ colorScheme: device });
}

/** Account writes the page sends (users and preferences). */
function watchAccountWrites(page: Page): string[] {
  const seen: string[] = [];
  page.on('request', (r) => {
    const p = new URL(r.url()).pathname;
    if (r.method() !== 'GET' && /^\/api\/v1\/(users\/|account\/preferences)/.test(p)) seen.push(`${r.method()} ${p} ${r.postData() ?? ''}`);
  });
  return seen;
}

/** WCAG contrast of an element's text against what is behind it,
 *  including a group opacity on the element or an ancestor. */
function contrastOf(loc: Locator): Promise<{ ratio: number; fg: string; bg: string; opacity: number }> {
  return loc.evaluate((el) => {
    const cv = document.createElement('canvas');
    cv.width = cv.height = 1;
    const ctx = cv.getContext('2d', { willReadFrequently: true })!;
    const rgba = (c: string): number[] => {
      ctx.clearRect(0, 0, 1, 1);
      ctx.fillStyle = '#000';
      ctx.fillStyle = c;
      ctx.fillRect(0, 0, 1, 1);
      const d = ctx.getImageData(0, 0, 1, 1).data;
      return [d[0], d[1], d[2], d[3] / 255];
    };
    const over = (top: number[], under: number[], extra = 1) => {
      const a = top[3] * extra;
      return [0, 1, 2].map((i) => top[i] * a + under[i] * (1 - a)).concat(1);
    };
    const chain: Element[] = [];
    for (let n: Element | null = el; n; n = n.parentElement) chain.push(n);
    // The nearest element with opacity below 1 is a compositing group.
    const gi = chain.findIndex((n) => parseFloat(getComputedStyle(n).opacity) < 1);
    const opacity = gi >= 0 ? parseFloat(getComputedStyle(chain[gi]).opacity) : 1;
    // Background behind a list of elements (innermost first), down to the
    // first opaque layer, over `base`.
    const behind = (nodes: Element[], base: number[]) => {
      const layers: number[][] = [];
      for (const n of nodes) {
        const c = rgba(getComputedStyle(n).backgroundColor);
        if (c[3] > 0) layers.push(c);
        if (c[3] >= 1) break;
      }
      let bg = base;
      for (let i = layers.length - 1; i >= 0; i--) bg = layers[i][3] >= 1 ? layers[i] : over(layers[i], bg);
      return bg;
    };
    let bg: number[];
    let fg: number[];
    const text = rgba(getComputedStyle(el).color);
    if (gi < 0) {
      bg = behind(chain, [255, 255, 255, 1]);
      fg = over(text, bg);
    } else {
      const outside = behind(chain.slice(gi + 1), [255, 255, 255, 1]);
      const insideBg = behind(chain.slice(0, gi + 1), outside); // the group's own fill
      const insideFg = over(text, insideBg);
      bg = over(insideBg, outside, opacity);
      fg = over(insideFg, outside, opacity);
    }
    const lum = (c: number[]) => {
      const [r, g, b] = c.slice(0, 3).map((v) => {
        const s = v / 255;
        return s <= 0.03928 ? s / 12.92 : ((s + 0.055) / 1.055) ** 2.4;
      });
      return 0.2126 * r + 0.7152 * g + 0.0722 * b;
    };
    const [l1, l2] = [lum(fg), lum(bg)].sort((a, b) => b - a);
    const hex = (c: number[]) => '#' + c.slice(0, 3).map((v) => Math.round(v).toString(16).padStart(2, '0')).join('');
    return { ratio: Math.round(((l1 + 0.05) / (l2 + 0.05)) * 100) / 100, fg: hex(fg), bg: hex(bg), opacity };
  });
}

for (const vp of [{ name: 'desktop', width: 1440, height: 900 }, { name: 'phone', width: 390, height: 844 }]) {
  test.describe(`#1837 shared forms, ${vp.name}`, () => {
    test.use({ viewport: { width: vp.width, height: vp.height } });

    for (const [pref, device] of [['light', 'dark'], ['dark', 'light']] as const) {
      test(`${pref} on a ${device} device: Preferences selected chips, Saved status and load error clear ${MIN}:1`, async ({ page }) => {
        test.setTimeout(60_000);
        const writes = watchAccountWrites(page);
        await setTheme(page, pref, device);
        // The self theme PATCH the Saved flash rides on, answered here.
        const answered: string[] = [];
        await page.route((u) => /^\/api\/v1\/users\/\d+$/.test(u.pathname), (r) => {
          if (r.request().method() !== 'PATCH') return r.continue();
          answered.push(r.request().postData() ?? '');
          return r.fulfill({ status: 200, contentType: 'application/json', body: '{}' });
        });
        await page.goto('/account/preferences');
        await expect(page.locator('html')).toHaveClass(new RegExp(`\\b${pref}\\b`));
        const selected = page.locator('button[aria-pressed="true"]');
        await expect(selected).toHaveCount(2); // one theme chip, one language chip
        const out: Record<string, unknown> = {};
        for (let i = 0; i < 2; i++) {
          const chip = selected.nth(i);
          const c = await contrastOf(chip);
          out[`chip-${(await chip.innerText()).trim()}`] = c;
          expect.soft(c.ratio, `${pref} chip ${await chip.innerText()} ${c.fg} on ${c.bg}`).toBeGreaterThanOrEqual(MIN);
        }
        // Re-pick the current theme: the page flashes Saved, the theme does not change.
        await selected.nth(0).click();
        const status = page.getByRole('status').filter({ hasText: 'Saved' });
        await expect(status).toBeVisible();
        const s = await contrastOf(status);
        out.saved = s;
        expect.soft(s.ratio, `${pref} Saved ${s.fg} on ${s.bg}`).toBeGreaterThanOrEqual(MIN);
        await expect.poll(() => answered.length).toBe(1);
        expect(JSON.parse(answered[0])).toEqual({ theme: pref });
        expect(writes.length, 'the only account write is the answered theme PATCH').toBe(1);
        console.log(`FORMS-1837 ${vp.name}-${pref}-prefs`, JSON.stringify(out));
      });

      test(`${pref} on a ${device} device: the notification preferences load error clears ${MIN}:1`, async ({ page }) => {
        test.setTimeout(60_000);
        const writes = watchAccountWrites(page);
        await setTheme(page, pref, device);
        await page.route((u) => u.pathname === '/api/v1/account/preferences', (r) =>
          r.request().method() === 'GET' ? r.abort('failed') : r.continue());
        await page.goto('/account/preferences');
        await expect(page.locator('html')).toHaveClass(new RegExp(`\\b${pref}\\b`));
        const alert = page.getByRole('alert').first();
        await expect(alert).toBeVisible();
        const c = await contrastOf(alert);
        expect.soft(c.ratio, `${pref} load error ${c.fg} on ${c.bg}`).toBeGreaterThanOrEqual(MIN);
        console.log(`FORMS-1837 ${vp.name}-${pref}-load-error`, JSON.stringify({ text: (await alert.innerText()).trim(), ...c }));
        expect(writes).toEqual([]);
      });

      test(`${pref} on a ${device} device: Advanced Search's enabled Search clears ${MIN}:1 at rest and on hover; without a query it stays disabled`, async ({ page }) => {
        test.setTimeout(60_000);
        await setTheme(page, pref, device);
        await page.goto('/search/advanced');
        await expect(page.locator('html')).toHaveClass(new RegExp(`\\b${pref}\\b`));
        const submit = page.getByTestId('advanced-submit');
        await expect(submit).toBeDisabled();
        const disabledOpacity = await submit.evaluate((el) => getComputedStyle(el).opacity);
        expect(disabledOpacity, 'disabled styling unchanged').toBe('0.5');

        await page.goto('/search/advanced?q=palette');
        await expect(submit).toBeEnabled();
        await page.mouse.move(1, 1);
        const rest = await contrastOf(submit);
        const restDecoration = await submit.evaluate((el) => getComputedStyle(el).textDecorationLine);
        await submit.hover();
        const hover = await contrastOf(submit);
        const hoverDecoration = await submit.evaluate((el) => getComputedStyle(el).textDecorationLine);
        expect.soft(rest.ratio, `${pref} Search rest ${rest.fg} on ${rest.bg}`).toBeGreaterThanOrEqual(MIN);
        expect.soft(hover.ratio, `${pref} Search hover ${hover.fg} on ${hover.bg} (opacity ${hover.opacity})`).toBeGreaterThanOrEqual(MIN);
        // A hover still shows: something visibly changes besides contrast.
        expect.soft(hover.opacity < 1 || hoverDecoration !== restDecoration, 'hover is visible').toBe(true);
        console.log(`FORMS-1837 ${vp.name}-${pref}-search`, JSON.stringify({ rest, hover, restDecoration, hoverDecoration, disabledOpacity }));
      });
    }
  });
}
