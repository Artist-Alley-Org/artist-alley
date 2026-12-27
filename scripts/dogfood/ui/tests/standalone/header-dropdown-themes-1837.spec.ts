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
