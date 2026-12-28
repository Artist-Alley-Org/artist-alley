// windowed-viewer-overlays-1418.spec.ts
//
// #1418: with the asset viewer open WINDOWED, everything opened from
// the navbar (search history and suggestions, the user menu, the admin
// menu and the other shared `Menu` surfaces) must paint above it.
//
// The cause was a stacking context, not a small number. The chrome
// layer (banners + header) is `absolute z-30`, so it forms a context,
// and every navbar overlay is a descendant of it. The windowed viewer
// is a non-modal `<dialog>` at z-index 40 outside that context. The
// browser compares 30 with 40, and a panel's own z-40 never enters
// into it.
//
// ⚠️ Why every assertion here is a HIT TEST. The panel is in the DOM,
// reports a non-zero box and passes `toBeVisible()` while it paints
// underneath the viewer. Only `document.elementFromPoint()` at a point
// where the panel and the viewer actually overlap says which one is on
// top, so that is what each case reads. Each case also asserts the
// overlap exists first: a hit test at a point the viewer does not cover
// passes on the bug.
//
// The constraints the fix must keep, each pinned below:
//   - the windowed viewer stays above ordinary page content;
//   - the MAXIMIZED viewer (showModal, the native top layer) still owns
//     the viewport, navbar included;
//   - a modal raised FROM the windowed viewer (delete confirm) still
//     covers the navbar, even though the navbar now covers the viewer;
//   - #688's measured top edge: the windowed viewer starts at the
//     chrome's visible bottom, at rest, after auto-hide and on reveal;
//   - the full-screen overlays that cover the navbar (the phone nav
//     drawer, the search slide-over) still cover it, now that the
//     chrome layer sits higher.

import type { Locator, Page } from '@playwright/test';
import { test, expect } from '../../helpers/test';

const DESKTOP = { width: 1440, height: 900 };
const PHONE = { width: 390, height: 844 };

// Enough history rows that the dropdown runs well past the header and
// into the viewer's box. History is on-device only (SearchBar's
// `search_history` key), so seeding it writes nothing to the server.
const HISTORY = Array.from({ length: 8 }, (_, i) => `aa-1418 history ${i + 1}`);

type HitPoint = { x: number; y: number; inPanel: boolean; inDialog: boolean; top: string };
type HitReport = {
  overlap: boolean;
  box: { left: number; top: number; right: number; bottom: number };
  points: HitPoint[];
};

/** Open the first browse post in the viewer, in the requested mode.
 *  The mode comes from the viewer's own stored preference, which is
 *  what a returning user has. */
async function openViewer(page: Page, mode: 'windowed' | 'maximized'): Promise<Locator> {
  await page.addInitScript(
    ([max, hist]) => {
      localStorage.setItem('assetPlaylist.maximized', max);
      localStorage.setItem('search_history', hist);
    },
    [mode === 'maximized' ? '1' : '0', JSON.stringify(HISTORY)] as const,
  );
  await page.goto('/');
  const card = page.locator('main a[href^="/posts/"]').first();
  await expect(card, 'browse shows no post to open; seed the instance').toBeVisible();
  await card.click();
  return expectViewerMode(page, mode);
}

async function expectViewerMode(page: Page, mode: 'windowed' | 'maximized'): Promise<Locator> {
  const dialog = page.getByTestId('asset-playlist');
  await expect(dialog).toHaveAttribute('open', '');
  // `:modal` is true only for a showModal() dialog in the top layer,
  // which is exactly the windowed/maximized split.
  await expect
    .poll(() => dialog.evaluate((d) => d.matches(':modal')), {
      message: `viewer should be ${mode}`,
    })
    .toBe(mode === 'maximized');
  return dialog;
}

/** Hit-test a 3 x 3 grid inside the region where `panel` overlaps the
 *  viewer, below the chrome's bottom edge. */
async function hitTestOverlap(panel: Locator, dialog: Locator): Promise<HitReport> {
  const dialogHandle = await dialog.elementHandle();
  return panel.evaluate((p, d) => {
    const describe = (el: Element | null) => {
      if (!el) return 'null';
      const id = el.getAttribute('data-testid');
      return `${el.tagName.toLowerCase()}${id ? `[data-testid=${id}]` : ''}`;
    };
    const chrome = document.querySelector('[data-testid="chrome-layer"]')!.getBoundingClientRect();
    const pr = p.getBoundingClientRect();
    const dr = (d as Element).getBoundingClientRect();
    const box = {
      left: Math.max(pr.left, dr.left) + 4,
      top: Math.max(pr.top, dr.top, chrome.bottom) + 4,
      right: Math.min(pr.right, dr.right) - 4,
      bottom: Math.min(pr.bottom, dr.bottom) - 4,
    };
    const overlap = box.right > box.left && box.bottom > box.top;
    const points = [];
    if (overlap) {
      for (const fx of [0, 0.5, 1]) {
        for (const fy of [0, 0.5, 1]) {
          const x = box.left + (box.right - box.left) * fx;
          const y = box.top + (box.bottom - box.top) * fy;
          const el = document.elementFromPoint(x, y);
          points.push({
            x: Math.round(x),
            y: Math.round(y),
            inPanel: !!el && p.contains(el),
            inDialog: !!el && (d as Element).contains(el),
            top: describe(el),
          });
        }
      }
    }
    return { overlap, box, points };
  }, dialogHandle);
}

/** The panel must win every point of its real overlap with the viewer. */
async function expectPanelPaintsAbove(panel: Locator, dialog: Locator, what: string) {
  await expect(panel, `${what} did not open`).toBeVisible();
  const r = await hitTestOverlap(panel, dialog);
  expect(
    r.overlap,
    `${what} does not reach into the viewer's box, so a hit test proves nothing: ${JSON.stringify(r.box)}`,
  ).toBe(true);
  const lost = r.points.filter((pt) => !pt.inPanel);
  expect(lost, `${what} lost the hit test to: ${JSON.stringify(lost)}`).toEqual([]);
}

/** The element on top at the centre of `target`'s box. */
async function topAt(target: Locator) {
  return target.evaluate((el) => {
    const r = el.getBoundingClientRect();
    const hit = document.elementFromPoint(r.left + r.width / 2, r.top + r.height / 2);
    const viewer = document.querySelector('[data-testid="asset-playlist"]');
    const chrome = document.querySelector('[data-testid="chrome-layer"]')!;
    const modal = hit?.closest('[role="dialog"][aria-modal="true"]');
    return {
      inViewer: !!hit && !!viewer && viewer.contains(hit),
      inChrome: !!hit && chrome.contains(hit),
      inAriaModal: !!modal && modal !== viewer,
    };
  });
}

/** The viewer's top edge against the chrome's visible bottom. */
async function edges(page: Page) {
  return page.evaluate(() => {
    const chrome = document.querySelector('[data-testid="chrome-layer"]')!;
    const viewer = document.querySelector('[data-testid="asset-playlist"]')!;
    return {
      viewerTop: Math.round(viewer.getBoundingClientRect().top),
      chromeBottom: Math.round(chrome.getBoundingClientRect().bottom),
      published: getComputedStyle(document.documentElement)
        .getPropertyValue('--aa-chrome-bottom')
        .trim(),
      hidden: chrome.classList.contains('chrome-hidden-top'),
    };
  });
}

/** Navbar search: focusing the empty input opens the history list. */
async function openSearchHistory(page: Page): Promise<Locator> {
  await page.getByTestId('nav-search').click();
  return page.getByTestId('search-history');
}

test.describe('#1418 navbar overlays over the windowed viewer: desktop', () => {
  test.use({ viewport: DESKTOP });

  test('navbar search history paints above the windowed viewer', async ({ page }) => {
    const dialog = await openViewer(page, 'windowed');
    const panel = await openSearchHistory(page);
    await expectPanelPaintsAbove(panel, dialog, 'search history');
  });

  test('the user menu paints above the windowed viewer', async ({ page }) => {
    const dialog = await openViewer(page, 'windowed');
    await page.getByTestId('nav-user-menu-trigger').click();
    await expectPanelPaintsAbove(page.getByTestId('user-menu-panel'), dialog, 'user menu');
  });

  test('the admin menu, a second shared Menu, paints above the windowed viewer', async ({
    page,
  }) => {
    const dialog = await openViewer(page, 'windowed');
    await page.getByTestId('nav-admin-menu-trigger').click();
    await expectPanelPaintsAbove(page.getByTestId('admin-menu-panel'), dialog, 'admin menu');
  });

  test('the windowed viewer still paints above browse content', async ({ page }) => {
    const dialog = await openViewer(page, 'windowed');
    const hit = await topAt(dialog);
    expect(hit.inViewer, 'browse content paints over the viewer').toBe(true);
  });

  test('the maximized viewer still covers the navbar', async ({ page }) => {
    await openViewer(page, 'maximized');
    const hit = await topAt(page.getByTestId('nav-search'));
    expect(hit, 'the navbar paints over the maximized viewer').toEqual({
      inViewer: true,
      inChrome: false,
      inAriaModal: false,
    });
  });

  test('a modal raised from the windowed viewer still covers the navbar', async ({ page }) => {
    const dialog = await openViewer(page, 'windowed');
    await dialog.getByRole('button', { name: 'Edit', exact: true }).click();
    await dialog.getByRole('menuitem', { name: 'Delete asset…' }).click();
    await expect(page.getByTestId('delete-confirm-submit')).toBeVisible();
    // The navbar is still in the DOM under the scrim; whichever wins at
    // the search box's centre is what a click there would reach. Where
    // the modal is parented (inside the viewer or on the body) is not
    // the question, so `inViewer` is not asserted.
    const hit = await topAt(page.getByTestId('nav-search'));
    expect(hit.inChrome, 'the navbar paints over the delete confirm').toBe(false);
    expect(hit.inAriaModal, 'the delete confirm is not what a click there reaches').toBe(true);
    await page.getByRole('button', { name: 'Cancel', exact: true }).click();
    await expect(page.getByTestId('delete-confirm-submit')).toHaveCount(0);
  });

  test('#688: the viewer top edge follows the chrome at rest, after auto-hide and on reveal', async ({
    page,
  }) => {
    await page.addInitScript(
      ([hist]) => {
        localStorage.setItem('assetPlaylist.maximized', '0');
        localStorage.setItem('search_history', hist);
      },
      [JSON.stringify(HISTORY)] as const,
    );
    await page.goto('/');
    await expect(page.locator('main a[href^="/posts/"]').first()).toBeVisible();

    // Hide the chrome the way a user does, by scrolling the feed down.
    // Waits on the rendered class, never on a timer (see ui-13).
    const main = page.getByTestId('app-shell-main');
    await main.evaluate((el) => el.scrollTo(0, 600));
    await expect(page.getByTestId('chrome-layer')).toHaveClass(/chrome-hidden-top/);

    // Open a card that is already on screen, so the click does not
    // scroll the feed and bring the chrome back on its own.
    const onScreen = page.locator('main a[href^="/posts/"]');
    const idx = await onScreen.evaluateAll((links) =>
      links.findIndex((a) => {
        const r = a.getBoundingClientRect();
        return r.top > 120 && r.bottom < window.innerHeight - 120;
      }),
    );
    expect(idx, 'no post card fully on screen after scrolling').toBeGreaterThanOrEqual(0);
    await onScreen.nth(idx).click();
    const dialog = await expectViewerMode(page, 'windowed');

    // Hidden: the viewer is flush with the viewport top.
    await expect.poll(() => edges(page)).toMatchObject({ hidden: true, viewerTop: 0, published: '0px' });

    // Maximize then restore: restore reveals the chrome (#635), and the
    // windowed edge must come back down to the chrome's bottom.
    await dialog.getByRole('button', { name: 'Maximize' }).click();
    await expectViewerMode(page, 'maximized');
    await dialog.getByRole('button', { name: 'Restore' }).click();
    await expectViewerMode(page, 'windowed');
    await expect.poll(async () => (await edges(page)).hidden).toBe(false);
    await expect
      .poll(async () => {
        const e = await edges(page);
        return e.viewerTop === e.chromeBottom && e.published === `${e.chromeBottom}px` && e.viewerTop > 0;
      })
      .toBe(true);

    // And the navbar overlays still win once the chrome is back.
    const panel = await openSearchHistory(page);
    await expectPanelPaintsAbove(panel, dialog, 'search history after reveal');
  });

  test('the search slide-over still covers the navbar', async ({ page }) => {
    await page.goto('/search?advanced=1');
    await expect(page.getByRole('dialog', { name: 'Advanced search' })).toBeVisible();
    const hit = await topAt(page.getByTestId('nav-search'));
    expect(hit.inChrome, 'the navbar paints over the slide-over scrim').toBe(false);
  });
});

test.describe('#1418 navbar overlays over the windowed viewer: phone', () => {
  test.use({ viewport: PHONE, hasTouch: true });

  test('navbar search history paints above the windowed viewer', async ({ page }) => {
    const dialog = await openViewer(page, 'windowed');
    const panel = await openSearchHistory(page);
    await expectPanelPaintsAbove(panel, dialog, 'search history at 390px');
  });

  test('the windowed viewer starts at the chrome bottom and paints above browse content', async ({
    page,
  }) => {
    const dialog = await openViewer(page, 'windowed');
    await expect
      .poll(async () => {
        const e = await edges(page);
        return e.viewerTop === e.chromeBottom && e.published === `${e.chromeBottom}px` && e.viewerTop > 0;
      })
      .toBe(true);
    const hit = await topAt(dialog);
    expect(hit.inViewer, 'browse content paints over the viewer').toBe(true);
  });

  test('the nav drawer still covers the navbar', async ({ page }) => {
    await page.goto('/');
    await page.getByRole('banner').getByRole('button', { name: 'Menu', exact: true }).click();
    await expect(page.getByRole('banner').getByRole('button', { name: 'Menu', exact: true }))
      .toHaveAttribute('aria-expanded', 'true');
    const hit = await topAt(page.getByTestId('nav-search'));
    expect(hit.inChrome, 'the navbar paints over the open nav drawer').toBe(false);
  });
});
