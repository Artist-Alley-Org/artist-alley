// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// #1837: the header's Notifications and Messages dropdowns are readable
// in every theme. Their text actions ("Mark all read", "See all
// notifications", "See all messages") used the brand accent as small
// text, about 4.1:1 on the light panel, and an unread thread's initials
// chip about 3.1:1 (light) / 3.8:1 (dark). The normal-text minimum is
// 4.5:1 (https://www.w3.org/WAI/WCAG22/Understanding/contrast-minimum.html).
//
// Contrast is the browser's own computed colours: the text colour
// against the background actually behind it, every translucent layer
// (the unread row tint, the chip tint) composited down to the first
// opaque one; a 1x1 canvas converts oklch to sRGB. Same method as
// viewer-themes-1837.
//
// Determinism and safety: the four header reads (both unread counts,
// the recent notifications, the message threads) are answered in the
// browser with fixed GET fixtures, so the case does not depend on the
// preview database. Nothing is clicked that writes: the test fails if
// the page sends any non-GET to those endpoints. Themes come from the
// aa_theme cookie and the device scheme, never the picker, so the shared
// account preference is untouched.
//
// Phone fit (#1837): below the md breakpoint both panels were 24rem wide
// and anchored to their trigger's right edge, so they ran off the left
// of a phone screen (Notifications from x=-67 at 390 px). They now span
// the header with a gutter each side, at most 24rem, still opening
// under their own trigger; from md up they keep the trigger alignment.
//
// Account menu (#1837): the selected Theme and Language rows in the
// desktop user menu used the brand accent as small text (about 4.3:1 on
// the light panel). Nothing here writes the account: the #1419 case
// answers the exact theme PATCH in the browser, and every other case
// fails on any account PATCH at all.

import { test, expect, type Page, type Locator } from '@playwright/test';
import { ADMIN_STATE_PATH } from '../../helpers/auth';

test.use({ storageState: ADMIN_STATE_PATH });

const MIN = 4.5;
const NOW = new Date().toISOString();

async function setup(page: Page, theme: 'light' | 'dark' | 'system', device: 'light' | 'dark') {
  const base = new URL(test.info().project.use.baseURL ?? 'http://localhost:5200');
  await page.context().addCookies([{ name: 'aa_theme', value: theme, domain: base.hostname, path: '/' }]);
  await page.emulateMedia({ colorScheme: device });
  const writes: string[] = [];
  page.on('request', (r) => {
    const p = new URL(r.url()).pathname;
    if (r.method() !== 'GET' && /^\/api\/v1\/account\/(notifications|messages)/.test(p)) writes.push(`${r.method()} ${p}`);
  });
  const json = (body: unknown) => ({ status: 200, contentType: 'application/json', body: JSON.stringify(body) });
  const getOnly = (path: string, body: unknown) =>
    page.route((u) => u.pathname === path, (r) => (r.request().method() === 'GET' ? r.fulfill(json(body)) : r.continue()));
  await getOnly('/api/v1/account/notifications/unread-count', { count: 3 });
  await getOnly('/api/v1/account/notifications', {
    items: [{
      id: '00000000-0000-4000-8000-000000001837', verb: 'comment_on_my_post', payload: { post_title: 'Fixture post', excerpt: 'A fixture comment' },
      read_at: null, delivered_at: NOW, created_at: NOW,
    }],
  });
  await getOnly('/api/v1/account/messages/unread-count', { count: 1 });
  await getOnly('/api/v1/account/messages', {
    threads: [{
      peer_user_ref: 991837, peer_username: 'fixture.peer', peer_display_name: 'Quill Zephyr', peer_avatar_url: null,
      last_message_id: '00000000-0000-4000-8000-000000001838', last_sender_user_ref: 991837, last_body: 'A fixture message',
      last_sent_at: NOW, last_read_at: null, unread_count: 2,
    }],
  });
  return writes;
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

const trigger = (page: Page, label: 'Notifications' | 'Messages') =>
  page.locator('button[aria-haspopup="menu"]').filter({ has: page.locator(`[aria-label="${label}"]`) }).first();

/** Open one dropdown, measure its affected texts, close it. */
async function measureMenus(page: Page, tag: string) {
  const out: Record<string, { ratio: number; fg: string; bg: string }> = {};
  await trigger(page, 'Notifications').click();
  const markAll = page.getByRole('button', { name: 'Mark all read' });
  await expect(markAll).toBeVisible();
  await page.mouse.move(1, 1);
  out.markAll = await contrastOf(markAll);
  out.seeAllNotifications = await contrastOf(page.getByRole('link', { name: 'See all notifications' }));
  await page.keyboard.press('Escape');
  await expect(markAll).toBeHidden();

  await trigger(page, 'Messages').click();
  const seeAll = page.getByRole('link', { name: 'See all messages' });
  await expect(seeAll).toBeVisible();
  await page.mouse.move(1, 1);
  out.seeAllMessages = await contrastOf(seeAll);
  out.initials = await contrastOf(page.getByText('QZ', { exact: true }));
  await page.keyboard.press('Escape');
  await expect(seeAll).toBeHidden();

  console.log(`HEADER-1837 ${tag}`, JSON.stringify(out));
  for (const [k, v] of Object.entries(out)) expect.soft(v.ratio, `${tag} ${k} ${v.fg} on ${v.bg}`).toBeGreaterThanOrEqual(MIN);
  return out;
}

for (const vp of [{ name: 'desktop', width: 1440, height: 900 }, { name: 'phone', width: 390, height: 844 }]) {
  test.describe(`#1837 header dropdowns, ${vp.name}`, () => {
    test.use({ viewport: { width: vp.width, height: vp.height } });

    for (const [pref, device] of [['light', 'dark'], ['dark', 'light']] as const) {
      test(`${pref} preference on a ${device} device: the text actions and the unread initials clear ${MIN}:1`, async ({ page }) => {
        test.setTimeout(60_000);
        const writes = await setup(page, pref, device);
        await page.goto('/');
        await expect(page.locator('html')).toHaveClass(new RegExp(`\\b${pref}\\b`));
        await expect(trigger(page, 'Notifications')).toBeVisible();
        await measureMenus(page, `${vp.name}-${pref}-on-${device}`);
        expect(writes, 'no writes').toEqual([]);
      });
    }

    test(`System follows a device switch: both schemes clear ${MIN}:1`, async ({ page }) => {
      test.setTimeout(60_000);
      const writes = await setup(page, 'system', 'light');
      await page.goto('/');
      await expect(page.locator('html')).toHaveClass(/\blight\b/);
      await measureMenus(page, `${vp.name}-system-light`);
      await page.emulateMedia({ colorScheme: 'dark' });
      await expect(page.locator('html')).toHaveClass(/\bdark\b/);
      await measureMenus(page, `${vp.name}-system-dark`);
      expect(writes, 'no writes').toEqual([]);
    });
  });
}

test.describe('#1837 header dropdowns, hover and keyboard', () => {
  test.use({ viewport: { width: 1440, height: 900 } });

  test('a hovered link keeps its contrast and gains its underline; keyboard open and Escape return focus to the real trigger', async ({ page }) => {
    test.setTimeout(60_000);
    const writes = await setup(page, 'light', 'dark');
    await page.goto('/');
    await expect(page.locator('html')).toHaveClass(/\blight\b/);
    const res: Record<string, unknown> = {};
    for (const [label, linkName] of [['Notifications', 'See all notifications'], ['Messages', 'See all messages']] as const) {
      const t = trigger(page, label);
      await t.focus();
      await page.keyboard.press('Enter');
      const link = page.getByRole('link', { name: linkName });
      await expect(link).toBeVisible();
      await link.hover();
      const hovered = await contrastOf(link);
      const underline = await link.evaluate((el) => getComputedStyle(el).textDecorationLine);
      expect(hovered.ratio, `hovered ${linkName}`).toBeGreaterThanOrEqual(MIN);
      expect(underline).toContain('underline');
      await page.keyboard.press('Escape');
      await expect(link).toBeHidden();
      expect(await t.evaluate((el) => document.activeElement === el), `focus returned to the ${label} trigger`).toBe(true);
      res[label] = { hovered, underline };
    }
    expect(writes, 'no writes').toEqual([]);
    console.log('HEADER-1837 hover-keyboard', JSON.stringify(res));
  });
});

/** Bounds of a trigger, its open panel and the given texts inside it. */
async function boundsOf(page: Page, label: 'Notifications' | 'Messages', texts: Locator[]) {
  const t = trigger(page, label);
  const panel = page.locator(`[role="menu"][aria-labelledby="${await t.getAttribute('id')}"]`);
  await expect(panel).toBeVisible();
  const r = async (l: Locator) => {
    const b = (await l.boundingBox())!;
    return { left: Math.round(b.x), right: Math.round(b.x + b.width), top: Math.round(b.y), bottom: Math.round(b.y + b.height) };
  };
  return { trigger: await r(t), panel: await r(panel), texts: await Promise.all(texts.map(r)) };
}

test.describe('#1837 header dropdowns fit phone widths', () => {
  for (const width of [320, 390]) {
    for (const theme of ['light', 'dark'] as const) {
      test(`${width} px ${theme}: each panel stays inside the screen with a gutter, opens under its trigger, and its actions are visible and readable`, async ({ page }) => {
        test.setTimeout(60_000);
        await page.setViewportSize({ width, height: 844 });
        const writes = await setup(page, theme, theme);
        await page.goto('/');
        await expect(page.locator('html')).toHaveClass(new RegExp(`\\b${theme}\\b`));
        const res: Record<string, unknown> = {};
        for (const [label, texts] of [
          ['Notifications', [page.getByRole('button', { name: 'Mark all read' }), page.getByRole('link', { name: 'See all notifications' })]],
          ['Messages', [page.getByText('QZ', { exact: true }), page.getByRole('link', { name: 'See all messages' })]],
        ] as const) {
          await trigger(page, label).click();
          await page.mouse.move(1, 1);
          const b = await boundsOf(page, label, [...texts]);
          expect(b.panel.left, `${label} left gutter`).toBeGreaterThanOrEqual(8);
          expect(b.panel.right, `${label} right gutter`).toBeLessThanOrEqual(width - 8);
          expect(b.panel.right - b.panel.left, `${label} width`).toBeLessThanOrEqual(384);
          expect(b.panel.top, `${label} opens under its trigger`).toBeGreaterThanOrEqual(b.trigger.bottom);
          expect(b.panel.top - b.trigger.bottom).toBeLessThanOrEqual(8);
          for (const [i, tb] of b.texts.entries()) {
            expect(tb.left >= b.panel.left && tb.right <= b.panel.right && tb.left >= 0 && tb.right <= width, `${label} text ${i} inside panel and screen ${JSON.stringify(tb)}`).toBe(true);
            const c = await contrastOf(texts[i]);
            expect.soft(c.ratio, `${label} text ${i} contrast ${c.fg} on ${c.bg}`).toBeGreaterThanOrEqual(MIN);
          }
          res[label] = b;
          await page.keyboard.press('Escape');
        }
        expect(writes).toEqual([]);
        console.log(`HEADER-FIT-1837 ${width}-${theme}`, JSON.stringify(res));
      });
    }
  }

  test('desktop keeps the trigger-aligned 24rem panel; an open panel follows a resize across the breakpoint and Escape returns focus', async ({ page }) => {
    test.setTimeout(60_000);
    await page.setViewportSize({ width: 1440, height: 900 });
    const writes = await setup(page, 'light', 'light');
    await page.goto('/');
    const res: Record<string, unknown> = {};
    for (const label of ['Notifications', 'Messages'] as const) {
      await trigger(page, label).click();
      const b = await boundsOf(page, label, []);
      expect(b.panel.right - b.panel.left, `${label} desktop width`).toBe(384);
      expect(Math.abs(b.panel.right - b.trigger.right), `${label} right-aligned to its trigger`).toBeLessThanOrEqual(1);
      res[`desktop-${label}`] = b;
      await page.keyboard.press('Escape');
    }
    // Open on desktop, shrink to a phone, widen again: the open panel follows.
    const t = trigger(page, 'Notifications');
    await t.focus();
    await page.keyboard.press('Enter');
    await page.setViewportSize({ width: 390, height: 844 });
    const narrow = await boundsOf(page, 'Notifications', []);
    expect(narrow.panel.left).toBeGreaterThanOrEqual(8);
    expect(narrow.panel.right).toBeLessThanOrEqual(390 - 8);
    expect(narrow.panel.top).toBeGreaterThanOrEqual(narrow.trigger.bottom);
    await page.setViewportSize({ width: 1024, height: 768 });
    const wide = await boundsOf(page, 'Notifications', []);
    expect(wide.panel.right - wide.panel.left).toBe(384);
    expect(Math.abs(wide.panel.right - wide.trigger.right)).toBeLessThanOrEqual(1);
    await page.keyboard.press('Escape');
    await expect(page.getByRole('link', { name: 'See all notifications' })).toBeHidden();
    expect(await t.evaluate((el) => document.activeElement === el), 'focus returned to the trigger').toBe(true);
    res.resize = { narrow, wide };
    expect(writes).toEqual([]);
    console.log('HEADER-FIT-1837 desktop-resize', JSON.stringify(res));
  });
});

/** Every account write the page sends (users and preferences). */
function watchAccountWrites(page: Page): string[] {
  const seen: string[] = [];
  page.on('request', (r) => {
    const p = new URL(r.url()).pathname;
    if (r.method() !== 'GET' && /^\/api\/v1\/(users\/|account\/preferences)/.test(p)) seen.push(`${r.method()} ${p} ${r.postData() ?? ''}`);
  });
  return seen;
}

/** Open the desktop user menu with its Theme and Language lists expanded;
 *  return the panel and its selected rows. */
async function openPreferences(page: Page) {
  await page.getByTestId('nav-user-menu-trigger').click();
  const panel = page.getByTestId('user-menu-panel');
  await expect(panel).toBeVisible();
  await panel.getByRole('menuitem', { name: /^Theme/ }).click();
  await panel.getByRole('menuitem', { name: /^Language/ }).click();
  await page.mouse.move(1, 1);
  const selected = panel.locator('[role="menuitem"]').filter({ has: page.locator('span', { hasText: /^✓$/ }) });
  await expect(selected).toHaveCount(2); // one theme, one language
  return { panel, themeRow: selected.nth(0), langRow: selected.nth(1) };
}

const THEME_LABEL = { light: 'Light', dark: 'Dark', system: 'System' } as const;

test.describe('#1837 account menu: selected Theme and Language', () => {
  test.use({ viewport: { width: 1440, height: 900 } });

  for (const [pref, device] of [['light', 'dark'], ['dark', 'light']] as const) {
    test(`${pref} preference on a ${device} device: the selected rows clear ${MIN}:1 at rest, on hover and on focus`, async ({ page }) => {
      test.setTimeout(60_000);
      const writes = watchAccountWrites(page);
      await setup(page, pref, device);
      await page.goto('/');
      await expect(page.locator('html')).toHaveClass(new RegExp(`\\b${pref}\\b`));
      const { themeRow, langRow } = await openPreferences(page);
      await expect(themeRow).toContainText(THEME_LABEL[pref]);
      const out: Record<string, unknown> = {};
      for (const [name, row] of [['theme', themeRow], ['language', langRow]] as const) {
        const rest = await contrastOf(row);
        await row.hover();
        const hover = await contrastOf(row);
        await page.mouse.move(1, 1);
        await row.focus();
        const focus = await contrastOf(row);
        out[name] = { label: (await row.innerText()).replace(/\s+/g, ' ').trim(), rest, hover, focus };
        for (const [state, c] of Object.entries({ rest, hover, focus })) {
          expect.soft(c.ratio, `${pref} ${name} ${state} ${c.fg} on ${c.bg}`).toBeGreaterThanOrEqual(MIN);
        }
      }
      console.log(`ACCOUNT-1837 ${pref}-on-${device}`, JSON.stringify(out));
      expect(writes, 'no account writes').toEqual([]);
    });
  }

  test(`System: the selected row stays readable when the device switches with the menu open`, async ({ page }) => {
    test.setTimeout(60_000);
    const writes = watchAccountWrites(page);
    await setup(page, 'system', 'light');
    await page.goto('/');
    await expect(page.locator('html')).toHaveClass(/\blight\b/);
    const { panel, themeRow } = await openPreferences(page);
    await expect(themeRow).toContainText('System');
    const light = await contrastOf(themeRow);
    await page.emulateMedia({ colorScheme: 'dark' });
    await expect(page.locator('html')).toHaveClass(/\bdark\b/);
    await expect(panel).toBeVisible();
    const dark = await contrastOf(themeRow);
    expect.soft(light.ratio, `system/light ${light.fg} on ${light.bg}`).toBeGreaterThanOrEqual(MIN);
    expect.soft(dark.ratio, `system/dark ${dark.fg} on ${dark.bg}`).toBeGreaterThanOrEqual(MIN);
    console.log('ACCOUNT-1837 system-switch', JSON.stringify({ light, dark }));
    expect(writes, 'no account writes').toEqual([]);
  });

  test('#1419 still holds: picking a theme closes the menu and returns focus to its trigger (the account PATCH is answered in the browser)', async ({ page }) => {
    test.setTimeout(60_000);
    const writes = watchAccountWrites(page);
    await setup(page, 'light', 'light');
    const answered: string[] = [];
    await page.route((u) => /^\/api\/v1\/users\/\d+$/.test(u.pathname), (r) => {
      if (r.request().method() !== 'PATCH') return r.continue();
      answered.push(r.request().postData() ?? '');
      return r.fulfill({ status: 200, contentType: 'application/json', body: '{}' });
    });
    await page.goto('/');
    const trigger = page.getByTestId('nav-user-menu-trigger');
    const { panel } = await openPreferences(page);
    await panel.getByRole('menuitem', { name: /^Dark/ }).click();
    await expect(panel).toBeHidden();
    await expect(page.locator('html')).toHaveClass(/\bdark\b/);
    expect(await trigger.evaluate((el) => document.activeElement === el), 'focus returned to the user menu trigger').toBe(true);
    await expect.poll(() => answered.length).toBe(1);
    expect(JSON.parse(answered[0])).toEqual({ theme: 'dark' });
    expect(writes.length, 'the only account write is the answered theme PATCH').toBe(1);
  });
});

test.describe('#1837 mobile drawer theme value (reference, already readable)', () => {
  test.use({ viewport: { width: 390, height: 844 } });
  for (const theme of ['light', 'dark'] as const) {
    test(`${theme}: the drawer's current theme value clears ${MIN}:1`, async ({ page }) => {
      test.setTimeout(60_000);
      const writes = watchAccountWrites(page);
      await setup(page, theme, theme);
      await page.goto('/');
      await page.getByRole('button', { name: 'Menu', exact: true }).click();
      const row = page.getByRole('button', { name: /^Theme/ });
      await expect(row).toBeVisible();
      const value = row.locator('span').nth(1);
      await expect(value).toHaveText(THEME_LABEL[theme]);
      const c = await contrastOf(value);
      expect(c.ratio, `drawer ${theme} ${c.fg} on ${c.bg}`).toBeGreaterThanOrEqual(MIN);
      console.log(`ACCOUNT-1837 drawer-${theme}`, JSON.stringify(c));
      expect(writes, 'no account writes').toEqual([]);
    });
  }
});
