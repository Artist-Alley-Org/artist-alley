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
//
// The navbar being usable over the viewer raised the next question
// (#513): a search SUBMITTED there used to run behind the open post. The
// last group pins that a submitted search closes the viewer, and that
// typing, suggestions and clearing the box do not.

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

/** A browse post whose title has a word that finds it, and two tags. */
async function searchablePost(page: Page) {
  const res = await page.request.get('/api/v1/posts?limit=50');
  expect(res.status()).toBe(200);
  const items = ((await res.json()).items ?? []) as Array<{ id: string; title?: string | null; tags?: string[] }>;
  for (const p of items) {
    const word = (p.title ?? '').match(/[A-Za-z]{5,}/g)?.sort((a, b) => b.length - a.length)[0]?.toLowerCase();
    if (!word || (p.tags?.length ?? 0) < 2) continue;
    const found = await page.request.get(`/api/v1/posts?limit=50&q=${encodeURIComponent(word)}`);
    if (found.ok() && ((await found.json()).items ?? []).some((x: { id: string }) => x.id === p.id)) {
      return { id: p.id, word, tags: p.tags! };
    }
  }
  throw new Error('none of the newest 50 posts has two tags and a searchable title word; seed the instance');
}

for (const vp of [
  { name: 'desktop', use: { viewport: DESKTOP } },
  { name: 'phone', use: { viewport: PHONE, hasTouch: true } },
]) {
  test.describe(`#513 a submitted search closes the windowed viewer: ${vp.name}`, () => {
    test.use(vp.use);

    const query = (page: Page) => new URL(page.url()).searchParams;

    /** The post open over `path`, windowed. Opened by its address, so the
     *  navbar is in view however far down the feed the post is. */
    async function openOver(page: Page, path: string, id: string, history: string[] = HISTORY): Promise<Locator> {
      await page.addInitScript(
        ([hist]) => {
          localStorage.setItem('assetPlaylist.maximized', '0');
          localStorage.setItem('search_history', hist);
        },
        [JSON.stringify(history)] as const,
      );
      const url = new URL(path, 'http://x');
      url.searchParams.set('post', id);
      await page.goto(url.pathname + url.search);
      const dialog = await expectViewerMode(page, 'windowed');
      await expect(dialog).toBeFocused();
      return dialog;
    }

    /** Where the browser is: the address and how many entries led here. */
    const place = (page: Page) => page.evaluate(() => ({ url: location.href, entries: history.length }));

    /** Nothing navigated. A navigation reads the setup status before
     *  it lands, so this gives one time to show up. */
    async function staysAt(page: Page, at: { url: string; entries: number }) {
      await page.waitForTimeout(1_000);
      expect(await place(page)).toEqual(at);
    }

    /** No viewer, and a result card is what a press on it reaches. */
    async function expectResults(page: Page, dialog: Locator, id: string) {
      await expect(dialog, 'the viewer still covers the results').toHaveCount(0);
      const card = page.locator(`main a[href="/posts/${id}"]`).first();
      await expect(card).toBeVisible();
      await card.scrollIntoViewIfNeeded();
      const reached = await card.evaluate((el) => {
        const b = el.getBoundingClientRect();
        const hit = document.elementFromPoint(b.left + b.width / 2, b.top + Math.min(b.height / 2, 60));
        return !!hit && (el.contains(hit) || hit.contains(el) || !!hit.closest('article, li')?.contains(el));
      });
      expect(reached, 'something covers the result card').toBe(true);
    }

    test('Browse: typing and dismissing suggestions keep it open, Enter shows the results, Back returns to the post', async ({ page }) => {
      const post = await searchablePost(page);
      const tag = post.tags[0];
      const dialog = await openOver(page, `/?tag=${encodeURIComponent(tag)}`, post.id);
      const box = page.getByTestId('nav-search');

      // Before a commit nothing moves: not on focus, typing or Escape.
      await box.click();
      await expect(page.getByTestId('search-history')).toBeVisible();
      await box.pressSequentially(post.word);
      await expect(page.getByTestId('search-history')).toBeVisible();
      await expect(dialog).toHaveAttribute('open', '');
      expect(query(page).get('post')).toBe(post.id);
      expect(query(page).has('q')).toBe(false);
      await page.keyboard.press('Tab');
      await expect(page.getByTestId('search-history')).toHaveCount(0);
      await expect(dialog, 'dismissing the suggestions closed the viewer').toHaveAttribute('open', '');
      expect(query(page).get('post')).toBe(post.id);

      await box.click();
      await expect(box).toHaveValue(post.word);
      await page.keyboard.press('Enter');
      await expect.poll(() => query(page).get('q')).toBe(post.word);
      expect(query(page).has('post'), 'the post is still in the address').toBe(false);
      expect(query(page).get('tag'), 'the tag filter was lost').toBe(tag);
      await expectResults(page, dialog, post.id);
      await expect(page.getByText(`Results for ${post.word}`)).toBeVisible();
      await expect(box, 'the search box lost focus').toBeFocused();

      await page.goBack();
      await expectViewerMode(page, 'windowed');
      expect(query(page).get('post')).toBe(post.id);
      expect(query(page).has('q')).toBe(false);

      // Throwing away a draft is not a search: Escape empties the box and
      // the address, the history and the post stay as they are.
      await expect(dialog).toBeFocused();
      const before = await place(page);
      await box.fill('draft');
      await page.keyboard.press('Tab');
      await expect(page.getByTestId('search-history')).toHaveCount(0);
      await expect(box).toHaveValue('draft');
      await box.focus();
      await page.keyboard.press('Escape');
      await expect(box).toHaveValue('');
      await staysAt(page, before);
      await expect(dialog, 'clearing a draft closed the viewer').toHaveAttribute('open', '');
    });

    test('Browse: picking a recent search closes it', async ({ page }) => {
      const post = await searchablePost(page);
      const dialog = await openOver(page, '/', post.id, [post.word]);
      await page.getByTestId('nav-search').click();
      await page.getByTestId('search-history-item').first().click();
      await expect.poll(() => query(page).get('q')).toBe(post.word);
      expect(query(page).has('post')).toBe(false);
      await expectResults(page, dialog, post.id);
    });

    test('/search: a query closes it and keeps the filter', async ({ page }) => {
      const post = await searchablePost(page);
      const filter = `tag:${post.tags[0]}`;
      const dialog = await openOver(page, `/search?filter=${encodeURIComponent(filter)}`, post.id);
      const box = page.getByTestId('nav-search');
      await box.click();
      await box.fill(post.word);
      await page.keyboard.press('Enter');
      await expect.poll(() => query(page).get('q')).toBe(post.word);
      expect(query(page).has('post')).toBe(false);
      expect(query(page).getAll('filter')).toEqual([filter]);
      await expectResults(page, dialog, post.id);
      await expect(page.getByTestId('search-total-count')).toBeVisible();
    });

    test('/search: picking a suggested tag closes it and adds to the filter', async ({ page }) => {
      const post = await searchablePost(page);
      const [first, second] = post.tags;
      // One fixed suggestion, so the pick does not depend on the corpus.
      await page.route('**/api/v1/search/suggest?*', (r) =>
        r.fulfill({ json: { suggestions: [{ value: second, kind: 'tag', similarity: 1 }] } }));
      const dialog = await openOver(page, `/search?filter=${encodeURIComponent(`tag:${first}`)}`, post.id);
      const box = page.getByTestId('nav-search');
      await box.click();
      await box.fill(second.slice(0, 3));
      const row = page.getByTestId('search-suggestion').first();
      await expect(row).toBeVisible();
      await expect(dialog, 'opening suggestions closed the viewer').toHaveAttribute('open', '');
      await row.click();
      await expect.poll(() => query(page).getAll('filter')).toEqual([`tag:${first}`, `tag:${second}`]);
      expect(query(page).has('post')).toBe(false);
      expect(query(page).has('q')).toBe(false);
      await expectResults(page, dialog, post.id);
    });

    test('Browse: Enter on the same query again closes a result opened from it, and adds nothing once it is showing', async ({ page }) => {
      const post = await searchablePost(page);
      await page.addInitScript(() => localStorage.setItem('assetPlaylist.maximized', '0'));
      await page.goto('/');
      const box = page.getByTestId('nav-search');
      await box.fill(post.word);
      await page.keyboard.press('Enter');
      await expect.poll(() => query(page).get('q')).toBe(post.word);

      await page.locator('main a[href^="/posts/"]').first().click();
      const dialog = await expectViewerMode(page, 'windowed');
      await expect(dialog).toBeFocused();
      const opened = query(page).get('post')!;
      expect(opened).toBeTruthy();
      await expect(box).toHaveValue(post.word);
      await box.click();
      await page.keyboard.press('Enter');
      await expect.poll(() => query(page).has('post'), 'the repeated query left the post open').toBe(false);
      expect(query(page).get('q')).toBe(post.word);
      await expectResults(page, dialog, opened);

      // The same query once more, with nothing left to close.
      const before = await place(page);
      await box.click();
      await page.keyboard.press('Enter');
      await staysAt(page, before);

      await page.goBack();
      await expectViewerMode(page, 'windowed');
      expect(query(page).get('post')).toBe(opened);
    });

    test('Browse: the same query runs again after Back has undone it', async ({ page }) => {
      const post = await searchablePost(page);
      await page.goto('/');
      const box = page.getByTestId('nav-search');
      await box.fill(post.word);
      await page.keyboard.press('Enter');
      await expect(page.getByText(`Results for ${post.word}`)).toBeVisible();
      await page.goBack();
      await expect.poll(() => query(page).has('q')).toBe(false);
      await expect(box).toHaveValue('');

      await box.fill(post.word);
      await page.keyboard.press('Enter');
      await expect.poll(() => query(page).get('q'), 'the repeated query did not run').toBe(post.word);
      await expect(page.getByText(`Results for ${post.word}`)).toBeVisible();
    });

    test('Browse: Clear resets a query that came from the address and keeps the post open', async ({ page }) => {
      const post = await searchablePost(page);
      const dialog = await openOver(page, `/?q=${encodeURIComponent(post.word)}`, post.id);
      const box = page.getByTestId('nav-search');
      const clear = page.getByRole('button', { name: 'Clear search', exact: true });
      await expect(box).toHaveValue(post.word);
      await clear.click();
      await expect.poll(() => query(page).has('q'), 'the query is still in the address').toBe(false);
      await expect(box).toHaveValue('');
      await expect(page.getByText(`Results for ${post.word}`)).toHaveCount(0);
      await expect(dialog, 'clearing the query closed the viewer').toHaveAttribute('open', '');
      expect(query(page).get('post')).toBe(post.id);

      // Now there is no query, so Clear only empties the box.
      const before = await place(page);
      await box.fill('draft');
      await clear.click();
      await expect(box).toHaveValue('');
      await staysAt(page, before);
      await expect(dialog).toHaveAttribute('open', '');
    });

    test('Browse: Enter on a picked tag repeats the tag, not a text search for the word', async ({ page }) => {
      const post = await searchablePost(page);
      const tag = post.tags[0];
      await page.route('**/api/v1/search/suggest?*', (r) =>
        r.fulfill({ json: { suggestions: [{ value: tag, kind: 'tag', similarity: 1 }] } }));
      const dialog = await openOver(page, '/', post.id);
      const box = page.getByTestId('nav-search');
      await box.fill(tag.slice(0, 3));
      await expect(page.getByTestId('search-suggestion').first()).toBeVisible();
      await page.keyboard.press('ArrowDown');
      await page.keyboard.press('Enter');
      await expect.poll(() => query(page).get('tag')).toBe(tag);
      expect(query(page).has('post')).toBe(false);
      await expectResults(page, dialog, post.id);
      await expect(box).toHaveValue(tag);

      const before = await place(page);
      await page.keyboard.press('Enter');
      await staysAt(page, before);
    });

    test('Browse: a second Enter or a Clear while the search is still loading acts on that search', async ({ page }) => {
      const post = await searchablePost(page);
      await page.goto('/');
      const box = page.getByTestId('nav-search');
      await expect(page.locator('main a[href^="/posts/"]').first()).toBeVisible();
      const start = await place(page);

      // Every navigation reads the setup status first; hold that answer.
      let held = 0;
      await page.route('**/api/v1/setup/status', async (r) => {
        held += 1;
        await new Promise((done) => setTimeout(done, 1_500));
        await r.continue().catch(() => {});
      });
      await box.fill(post.word);
      await page.keyboard.press('Enter');
      await expect.poll(() => held, 'the search did not wait for the setup status').toBeGreaterThan(0);
      await page.getByRole('button', { name: 'Clear search', exact: true }).click();
      await page.waitForTimeout(4_000);
      expect(await place(page), 'clearing a search still loading left a trace').toEqual(start);
      await expect(box).toHaveValue('');

      held = 0;
      await box.fill(post.word);
      await page.keyboard.press('Enter');
      await expect.poll(() => held).toBeGreaterThan(0);
      await page.keyboard.press('Enter');
      await expect.poll(() => query(page).get('q')).toBe(post.word);
      await page.waitForTimeout(2_500);
      expect((await place(page)).entries, 'one search added more than one entry').toBe(start.entries + 1);
    });

    /** Hold every navigation at the setup status it reads first. */
    async function holdNavigation(page: Page) {
      let open!: () => void;
      const gate = new Promise<void>((done) => (open = done));
      const seen = { held: 0 };
      await page.route('**/api/v1/setup/status', async (r) => {
        seen.held += 1;
        await gate;
        await r.continue().catch(() => {});
      });
      return { seen, release: () => open() };
    }

    // `keeps` is the address Clear must end on. A query on screen is reset,
    // which is a new entry; with none, the entry on screen is kept.
    for (const c of [
      { name: 'Browse', path: () => '/', keeps: () => '/', added: 0 },
      {
        name: 'Browse with a tag and a query showing',
        path: (tag: string, word: string) => `/?tag=${encodeURIComponent(tag)}&q=${encodeURIComponent(word)}`,
        keeps: (tag: string) => `/?tag=${encodeURIComponent(tag)}`,
        added: 1,
      },
      {
        name: '/search with a filter',
        path: (tag: string) => `/search?filter=${encodeURIComponent(`tag:${tag}`)}`,
        keeps: (tag: string) => `/search?filter=${encodeURIComponent(`tag:${tag}`)}`,
        added: 0,
      },
    ]) {
      test(`${c.name}: Clear while a search is loading cancels it and keeps the post open`, async ({ page }) => {
        const post = await searchablePost(page);
        const tag = post.tags[0];
        const dialog = await openOver(page, c.path(tag, post.word), post.id);
        const box = page.getByTestId('nav-search');
        const start = await place(page);
        // Marks this very element: a viewer that closed and came back
        // would be a new one without it.
        await dialog.evaluate((el) => el.setAttribute('data-still-open', ''));

        const nav = await holdNavigation(page);
        await box.fill('somethingelse');
        await page.keyboard.press('Enter');
        await expect.poll(() => nav.seen.held, 'the search did not start loading').toBe(1);
        await expect(dialog).toHaveAttribute('open', '');
        await page.getByRole('button', { name: 'Clear search', exact: true }).click();
        await expect(box).toHaveValue('');
        nav.release();
        if (c.added) await expect.poll(() => query(page).has('q')).toBe(false);
        await page.waitForTimeout(1_000);

        const want = new URL(c.keeps(tag), page.url());
        want.searchParams.set('post', post.id);
        const now = new URL(page.url());
        expect(now.pathname).toBe(want.pathname);
        expect([...now.searchParams].sort()).toEqual([...want.searchParams].sort());
        expect((await place(page)).entries).toBe(start.entries + c.added);
        await expect(box).toHaveValue('');
        await expect(dialog, 'the viewer closed').toHaveAttribute('data-still-open', '');
        await expect(dialog).toHaveAttribute('open', '');
      });
    }

    test('Browse: a post still being opened is not a search, so a repeated query or a cleared draft leaves it alone', async ({ page }) => {
      const post = await searchablePost(page);
      const card = page.locator(`main a[href="/posts/${post.id}"]`).first();
      const box = page.getByTestId('nav-search');
      await page.addInitScript(() => localStorage.setItem('assetPlaylist.maximized', '0'));
      for (const commit of ['repeat', 'clear'] as const) {
        const path = commit === 'repeat' ? `/?q=${encodeURIComponent(post.word)}` : `/?tag=${encodeURIComponent(post.tags[0])}`;
        await page.goto(path);
        await expect(card).toBeVisible();
        const nav = await holdNavigation(page);
        await card.click();
        // More than one: pointing at a card preloads its own page as well.
        await expect.poll(() => nav.seen.held, 'the post did not start opening').toBeGreaterThan(0);
        expect(query(page).has('post')).toBe(false);
        if (commit === 'repeat') {
          await box.focus();
          await page.keyboard.press('Enter');
        } else {
          await box.fill('draft');
          await page.getByRole('button', { name: 'Clear search', exact: true }).click();
          await expect(box).toHaveValue('');
        }
        await page.waitForTimeout(500);
        nav.release();
        await expect.poll(() => query(page).get('post'), `${commit}: the post did not open`).toBe(post.id);
        await expectViewerMode(page, 'windowed');
        await page.unroute('**/api/v1/setup/status');
      }
    });

    // A viewer on its own page closes to the page it was reached from, or
    // to Browse when there is none (closeToOrigin). Cancelling a search
    // navigates to the address already showing, and that must not count
    // as having come from inside the app: Close would go Back out of it.
    for (const kind of ['posts', 'assets'] as const) {
      /** The page to open: a post, or the first asset in it. */
      async function standalonePath(page: Page) {
        const post = await searchablePost(page);
        if (kind === 'posts') return { path: `/posts/${post.id}`, tag: post.tags[0] };
        const res = await page.request.get(`/api/v1/posts/${post.id}`);
        expect(res.status()).toBe(200);
        const asset = ((await res.json()).members as Array<{ asset_id: string }>)[0].asset_id;
        return { path: `/assets/${asset}`, tag: post.tags[0] };
      }

      /** Restore to windowed, start a search, cancel it, then Close. */
      async function cancelSearchThenClose(page: Page, path: string) {
        const dialog = await expectViewerMode(page, 'maximized');
        // On a phone Restore is a row in the header's More menu.
        if (vp.name === 'phone') {
          await page.getByTestId('viewer-header').getByRole('button', { name: /more/i }).first().click();
          await page.getByRole('menuitem', { name: 'Restore', exact: true }).click();
        } else {
          await dialog.getByRole('button', { name: 'Restore' }).click();
        }
        await expectViewerMode(page, 'windowed');
        const box = page.getByTestId('nav-search');
        const before = await place(page);
        const nav = await holdNavigation(page);
        await box.fill('somethingelse');
        await page.keyboard.press('Enter');
        await expect.poll(() => nav.seen.held, 'the search did not start loading').toBeGreaterThan(0);
        await page.getByRole('button', { name: 'Clear search', exact: true }).click();
        await expect(box).toHaveValue('');
        nav.release();
        await staysAt(page, before);
        expect(new URL(page.url()).pathname).toBe(path);
        await expect(dialog).toHaveAttribute('open', '');
        await dialog.getByRole('button', { name: 'Close (Esc)' }).click();
      }

      test(`/${kind}/{id} opened by its address: Close goes to Browse after a cancelled search`, async ({ page }) => {
        const { path } = await standalonePath(page);
        await page.goto(path);
        await cancelSearchThenClose(page, path);
        await expect
          .poll(() => page.evaluate(() => location.pathname + location.search), 'Close did not go to Browse')
          .toBe('/');
        await expect(page.getByTestId('asset-playlist')).toHaveCount(0);
        await expect(page.locator('main a[href^="/posts/"]').first()).toBeVisible();
      });

      test(`/${kind}/{id} reached from a page in the app: Close returns to that page after a cancelled search`, async ({ page }) => {
        const { path, tag } = await standalonePath(page);
        const origin = `/?tag=${encodeURIComponent(tag)}`;
        await page.goto(origin);
        await expect(page.locator('main a[href^="/posts/"]').first()).toBeVisible();
        // A link the router follows. Back and Forward reach it again by
        // history, which counts as coming from the app just the same.
        await page.evaluate((href) => {
          const a = Object.assign(document.createElement('a'), { href });
          document.body.append(a);
          a.click();
          a.remove();
        }, path);
        await page.waitForURL((u) => u.pathname === path);
        await expectViewerMode(page, 'maximized');
        await page.goBack();
        await page.waitForURL((u) => u.pathname === '/');
        await page.goForward();
        await page.waitForURL((u) => u.pathname === path);

        await cancelSearchThenClose(page, path);
        await page.waitForURL((u) => u.pathname === '/');
        const url = new URL(page.url());
        expect(url.pathname + url.search).toBe(new URL(origin, url).pathname + new URL(origin, url).search);
        await expect(page.getByTestId('asset-playlist')).toHaveCount(0);
      });
    }
  });
}
