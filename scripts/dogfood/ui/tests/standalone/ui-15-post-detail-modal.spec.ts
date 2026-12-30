// ui-15-post-detail-modal.spec.ts
//
// Post detail surface — the most-used view in the app. Verifies
// the modal/page opens from the feed, the asset viewer renders,
// the details sidebar populates, comments load, and the like
// button toggles.
//
// We don't pin specific copy or asset metadata; we just assert
// the structural elements are present so renames don't break
// the test, but a real regression (modal stops opening, sidebar
// blank) does.

import type { APIRequestContext, BrowserContext, Page } from '@playwright/test';
import { test, expect } from '../../helpers/test';
import { loginAsAdminViaUI, ADMIN_STATE_PATH } from '../../helpers/auth';

// ---- Test-owned contexts and pages with asynchronous route handlers ----
// Many cases below rewrite real responses (route.fetch, then fulfil) or
// hold one behind a gate, on a context or page the case opened itself. A
// handler can still be running when the case's last assertion passes; if
// the case then closes its context or page, the pending route.fetch fails
// ("Request context disposed", "Test ended") outside any test, and the
// next case on that worker never runs. These close at the owner's
// boundary only after its pages' handlers have finished:
// unrouteAll({ behavior: 'wait' }) waits for the invocations in flight and
// does not swallow their errors. A case that holds a gate releases it in
// its finally first, so the wait stays bounded.
async function closeOwnedPage(page: Page) {
  try {
    await page.unrouteAll({ behavior: 'wait' });
  } finally {
    await page.close();
  }
}
async function closeOwnedContext(ctx: BrowserContext) {
  let failure: unknown = null;
  for (const page of ctx.pages()) {
    try {
      await page.unrouteAll({ behavior: 'wait' });
    } catch (e) {
      failure ??= e; // still drain the other pages and close the context
    }
  }
  await ctx.close();
  if (failure) throw failure;
}

// The header cases that wait for the network to go idle or for
// document.fonts.ready also waited on Google's font hosts, which the app
// asks for its brand face; one stalled font file ran a case into its
// timeout. The header's own text uses the system stack, so for those cases
// an empty stylesheet stands in: no web face is declared and none is
// fetched. Call it before the context's first navigation.
async function stubGoogleFonts(ctx: BrowserContext) {
  await ctx.route(/^https:\/\/fonts\.(googleapis|gstatic)\.com\//, (route) =>
    route.fulfill({ contentType: 'text/css', body: '' }),
  );
}

test.describe('UI-15 post detail', () => {
  test.beforeEach(async ({ page }) => {
    await loginAsAdminViaUI(page);
  });

  test('clicking a feed card opens the post detail surface', async ({ page }) => {
    await page.goto('/');
    const firstPost = page.locator('a[href^="/posts/"]').first();
    await expect(firstPost).toBeVisible();
    await firstPost.click();
    // Either the modal (dialog role) opens or the URL switches
    // to /posts/{id}. Both are valid shells for the same content.
    await page.waitForURL(/(posts\/|post=)/);
  });

  test('post detail page loads + shell stays mounted', async ({ page }) => {
    // SELECTED BY PREDICATE, not by position (#1227). This used to take
    // `items[0]` from `?limit=1` and then assert the title only `if
    // (postTitle)` — so on a run where the newest post happened to be
    // untitled, the one content assertion in this test silently did not
    // happen and the summary line said "passed" either way. Which post
    // it is does not matter; that it HAS a title does, because that is
    // what the assertion reads. So ask for a window and take the first
    // post that satisfies the precondition, and fail loudly rather than
    // quietly if the instance holds none.
    const list = await page.request.get('/api/v1/posts?limit=20');
    expect(list.status()).toBe(200);
    const items = ((await list.json()).items ?? []) as Array<{ id: string; title?: string }>;
    expect(items.length, 'no posts on this instance').toBeGreaterThan(0);
    const titled = items.find((p) => (p.title ?? '').trim().length > 0);
    expect(
      titled,
      'not one of the newest 20 posts carries a title, so the render assertion below has ' +
        'nothing to look for — seed the instance rather than letting this pass vacuously',
    ).toBeTruthy();

    await page.goto(`/posts/${titled!.id}`);
    // Shell stays mounted (proves SvelteKit didn't crash mid-route).
    await expect(page.getByRole('banner')).toBeVisible();
    await expect(page.locator('main')).toBeVisible();
    // Title appears somewhere on the page. Specific viewer element
    // (img/canvas/video/etc) varies by asset kind and load timing;
    // we don't pin which one renders.
    await expect(page.locator('body')).toContainText(titled!.title!.trim());
  });

  test('comments endpoint feeds the thread on every visible post', async ({ page }) => {
    // Walk the first 5 visible posts and confirm the comments
    // endpoint feeds successfully. Sentinel for the bug class
    // shipped earlier this week (null-scan crash on the LEFT
    // JOIN against federation_remote_actors).
    const list = await page.request.get('/api/v1/posts?limit=5');
    const items = (await list.json()).items ?? [];
    expect(items.length).toBeGreaterThan(0);
    for (const p of items) {
      const r = await page.request.get(`/api/v1/posts/${p.id}/comments`);
      expect(r.status(), `comments failed for post ${p.id}`).toBeLessThan(400);
    }
  });

  test('like API toggles state on a post', async ({ page }) => {
    const list = await page.request.get('/api/v1/posts?limit=1');
    const post = (await list.json()).items[0];

    // Capture the like-count before.
    const before = await page.request.get(`/api/v1/posts/${post.id}`);
    const beforeJson = await before.json();
    const beforeLikes = beforeJson.like_count ?? 0;

    // Like.
    const like = await page.request.post(`/api/v1/posts/${post.id}/like`);
    expect([200, 201, 204]).toContain(like.status());

    const after = await page.request.get(`/api/v1/posts/${post.id}`);
    const afterJson = await after.json();
    // Either the like count incremented or it stayed the same
    // (the test admin may already have liked this post). What
    // we don't allow is a decrement.
    expect(afterJson.like_count ?? 0).toBeGreaterThanOrEqual(beforeLikes);
  });

  // #1828: the viewer header on a phone. Measured before the fix at
  // 390x844: the toolbar was 375px wide with a scrollWidth of 385px, and
  // the post title between the menus was 0px wide. The title is the
  // primary text now and gets a row of its own below `sm`.
  //
  // The post is chosen by PREDICATE (it has a title, and at least three
  // members the viewer can open), for the same reason as the shell test
  // above: an untitled post would make the title assertions vacuous, and
  // a one-member post cannot show that ↑ / ↓ stayed out of the menu.
  //
  // C1 (#1828): the viewer's own key handlers run BEFORE Menu's (the
  // playlist's is on window and added first; the viewer's is on
  // document), so ↓ in More also changed the member and Escape closed
  // the whole viewer. Both now defer to a menu that has focus.
  /** A post with a long title and three or more openable, titled members. */
  async function pickLongTitledPost(page: import('@playwright/test').Page) {
    const list = await page.request.get('/api/v1/posts?limit=50');
    expect(list.status()).toBe(200);
    const items = ((await list.json()).items ?? []) as Array<{
      id: string;
      title?: string;
      members?: Array<{ restricted?: boolean; asset?: { title?: string } }>;
    }>;
    const ms = (p: (typeof items)[number]) => p.members ?? [];
    const pick =
      items.find(
        (p) =>
          (p.title ?? '').trim().length >= 40 &&
          ms(p).length >= 3 &&
          ms(p).every((m) => !m.restricted && (m.asset?.title ?? '').trim() !== ''),
      ) ??
      items.find((p) => (p.title ?? '').trim().length > 0 && ms(p).length >= 3 && ms(p).every((m) => !m.restricted));
    expect(pick, 'none of the newest 50 posts has a title and three or more openable members; seed the instance').toBeTruthy();
    return { id: pick!.id, title: pick!.title!.trim() };
  }

  /** The member the viewer opens a post on: the pinned cover, else the
   *  first; its trimmed title, '' when withheld or unnamed. */
  async function openingMember(page: import('@playwright/test').Page, postId: string) {
    const r = await page.request.get(`/api/v1/posts/${postId}`);
    expect(r.status()).toBe(200);
    const d = (await r.json()) as { cover_asset_id?: string | null; members?: Array<{ restricted?: boolean; asset?: { id: string; title?: string } }> };
    const ms = d.members ?? [];
    const m = ms.find((x) => !!d.cover_asset_id && x.asset?.id === d.cover_asset_id) ?? ms[0];
    return { id: m?.asset?.id ?? '', title: m?.restricted ? '' : (m?.asset?.title ?? '').trim() };
  }

  /** The header as laid out: one row or not, its height and the room the title gets. */
  async function headerGeometry(dialog: import('@playwright/test').Locator) {
    return dialog.getByTestId('viewer-header').evaluate((h) => {
      const box = (el: Element | null) => (el ? el.getBoundingClientRect() : null);
      const title = h.querySelector('[data-testid="viewer-title"]');
      const actions = h.querySelector('[data-testid="viewer-actions"]');
      const primary = h.querySelector('[data-testid="viewer-title-primary"]');
      const secondary = h.querySelector('[data-testid="viewer-title-secondary"]');
      const r = h.getBoundingClientRect();
      const tr = box(title)!;
      const ar = box(actions)!;
      const buttons = Array.from(actions!.querySelectorAll('button')).filter((b) => {
        const bb = b.getBoundingClientRect();
        return bb.width > 0 && bb.height > 0;
      });
      return {
        height: Math.round(r.height * 10) / 10,
        sameRow: Math.abs((tr.top + tr.bottom) / 2 - (ar.top + ar.bottom) / 2) < 4 && tr.bottom <= ar.bottom + 4 && ar.top <= tr.bottom,
        scrollWidth: h.scrollWidth,
        clientWidth: h.clientWidth,
        right: Math.round(r.right),
        titleWidth: Math.round(tr.width),
        primaryWidth: Math.round(box(primary)?.width ?? 0),
        primaryNatural: primary ? Math.round((primary as HTMLElement).scrollWidth) : 0,
        secondaryWidth: Math.round(box(secondary)?.width ?? 0),
        primaryText: (primary?.textContent ?? '').trim(),
        primaryTitle: primary?.getAttribute('title') ?? '',
        secondaryText: (secondary?.textContent ?? '').replace(/^\s*·\s*/, '').replace(/\s+/g, ' ').trim(),
        smallestTarget: Math.round(Math.min(...buttons.map((b) => Math.min(b.getBoundingClientRect().width, b.getBoundingClientRect().height)))),
        actionLabels: buttons.map((b) => b.getAttribute('aria-label') || b.textContent?.trim() || ''),
      };
    });
  }

  /** A post with five or more readable members, all titled, the first
   *  titled differently from the post, for the identity sequence. */
  async function pickIdentityPost(page: import('@playwright/test').Page) {
    const list = await page.request.get('/api/v1/posts?limit=50');
    expect(list.status()).toBe(200);
    const items = ((await list.json()).items ?? []) as Array<{ id: string; title?: string; members?: Array<{ restricted?: boolean; asset?: { id: string; title?: string } }> }>;
    const pick = items.find((p) => {
      const ms = p.members ?? [];
      const t = (p.title ?? '').trim();
      const titles = ms.map((m) => (m.asset?.title ?? '').trim());
      return t.length > 0 && ms.length >= 5 && ms.every((m) => !m.restricted && !!m.asset) &&
        titles.slice(0, 5).every((x) => x !== '' && x !== t) && new Set(titles.slice(0, 2)).size === 2;
    });
    expect(pick, 'none of the newest 50 posts has five readable, titled members; seed the instance').toBeTruthy();
    return { id: pick!.id, title: (pick!.title ?? '').trim() };
  }
  /** Serve the post with a controlled member list: the cover pinned to the
   *  first member, and `edit` applied to the members and the post. */
  async function routePost(
    page: import('@playwright/test').Page, postId: string,
    edit: (body: { title?: string; cover_asset_id?: string | null; members: Array<{ asset_id?: string; restricted?: boolean; asset?: { id: string; title?: string } }> }) => void,
  ) {
    await page.route((u) => u.pathname === `/api/v1/posts/${postId}`, async (route) => {
      if (route.request().method() !== 'GET') return route.continue();
      const r = await route.fetch();
      const body = await r.json();
      body.cover_asset_id = body.members?.[0]?.asset?.id ?? null;
      edit(body);
      await route.fulfill({ response: r, json: body });
    });
  }
  const titleTexts = (dialog: import('@playwright/test').Locator) => dialog.getByTestId('viewer-title').evaluate((el) => ({
    primary: (el.querySelector('[data-testid="viewer-title-primary"]')?.textContent ?? '').trim(),
    secondary: (el.querySelector('[data-testid="viewer-title-secondary"]')?.textContent ?? '').trim(),
    all: (el.textContent ?? '').replace(/\s+/g, ' ').trim(),
  }));

  test('#1828 header identity: the artwork leads with "in {post}"; ↓ through two titled members; duplicate, nameless and withheld members fall back to the post title with no leak; an unnamed post leaves the asset alone', async ({ browser }) => {
    const ctx = await browser.newContext({ storageState: ADMIN_STATE_PATH, viewport: { width: 1440, height: 900 } });
    try {
      const page = await ctx.newPage();
      const post = await pickIdentityPost(page);
      const real = await (await page.request.get(`/api/v1/posts/${post.id}`)).json() as { members: Array<{ asset?: { title?: string } }> };
      const t0 = (real.members[0].asset?.title ?? '').trim();
      const t1 = (real.members[1].asset?.title ?? '').trim();
      const t4 = (real.members[4].asset?.title ?? '').trim();
      await routePost(page, post.id, (b) => {
        b.members[2].asset!.title = b.title; // duplicate of the post title
        b.members[3].asset!.title = '   '; // nameless
        b.members[4] = { asset_id: b.members[4].asset_id, restricted: true }; // withheld: no asset, as served
      });
      await page.goto(`/?post=${post.id}`);
      const dialog = page.getByTestId('asset-playlist');
      await expect(dialog).toHaveAttribute('open', '');
      await expect.poll(async () => (await titleTexts(dialog)).primary).toBe(t0);
      expect((await titleTexts(dialog)).secondary).toBe(`in ${post.title}`);
      await expect(dialog, 'one name from the labelled title').toHaveAccessibleName(`${t0} in ${post.title}`);
      await expect(dialog.getByTestId('viewer-title-primary')).toHaveAttribute('title', t0);
      await expect(dialog.getByTestId('viewer-title-secondary')).toHaveAttribute('title', post.title);
      const steps: Array<{ primary: string; secondary: string }> = [
        { primary: t1, secondary: `in ${post.title}` }, // the next titled member
        { primary: post.title, secondary: '' }, // same as the post: no duplicate
        { primary: post.title, secondary: '' }, // nameless
      ];
      for (const [i, want] of steps.entries()) {
        await page.keyboard.press('ArrowDown');
        await expect.poll(async () => (await titleTexts(dialog)).primary, { message: `step ${i + 1}` }).toBe(want.primary);
        const got = await titleTexts(dialog);
        expect(got.secondary, `step ${i + 1}`).toBe(want.secondary);
        expect(got.all.includes(t1) && i > 0, 'no earlier member title leaks').toBe(false);
        expect(got.all.includes(t4), 'the withheld member is not named').toBe(false);
      }
      await expect(dialog).toHaveAccessibleName(post.title);
      // Withheld: the playlist replaces the viewer with its restricted
      // plate (no title row at all); nothing names the withheld asset, and
      // stepping back shows the post title with no leak.
      await page.keyboard.press('ArrowDown');
      await expect(dialog.getByTestId('request-access-open')).toBeVisible();
      await expect(dialog.getByTestId('viewer-title')).toHaveCount(0);
      expect(await dialog.innerText(), 'the withheld asset is not named').not.toContain(t4);
      // No header: the dialog is named by the available post title alone,
      // never by the withheld member or a previous one (#1828 C1).
      await expect(dialog, 'withheld: the post title names the dialog').toHaveAccessibleName(post.title);
      expect(await dialog.getAttribute('aria-labelledby'), 'no reference to an absent label').toBeNull();
      await page.keyboard.press('ArrowUp');
      await expect.poll(async () => (await titleTexts(dialog)).primary).toBe(post.title);
      expect((await titleTexts(dialog)).all.includes(t4)).toBe(false);
      await expect(dialog).toHaveAttribute('aria-labelledby', 'asset-playlist-title');
      await expect(dialog, 'back to the header name').toHaveAccessibleName(post.title);
      // Back up to the second titled member: the composed name returns.
      await page.keyboard.press('ArrowUp');
      await page.keyboard.press('ArrowUp');
      await expect.poll(async () => (await titleTexts(dialog)).primary).toBe(t1);
      await expect(dialog).toHaveAccessibleName(`${t1} in ${post.title}`);
      // An unnamed post: the asset stands alone, no padded context.
      await page.unroute((u) => u.pathname === `/api/v1/posts/${post.id}`);
      await routePost(page, post.id, (b) => { b.title = ''; });
      await page.reload();
      const again = page.getByTestId('asset-playlist');
      await expect(again).toHaveAttribute('open', '');
      await expect.poll(async () => (await titleTexts(again)).primary).toBe(t0);
      await expect(again.getByTestId('viewer-title-secondary')).toHaveCount(0);
      await expect(again).toHaveAccessibleName(t0);
      console.log('HEADER-IDENTITY', JSON.stringify({ post: post.title, t0, t1 }));
    } finally {
      await closeOwnedContext(ctx);
    }
  });

  // #513: with the side panel closed, the viewer drew its own "Show panel"
  // tab on the canvas edge, on top of the playlist's next-asset arrow, so
  // most of the arrow opened the panel instead of moving on. The header's
  // panel toggle is the way back now, and the arrows have since left the
  // canvas edges for the header; nothing may cover them there either.
  /** A post that starts with two images: the viewer opens the panel by
   *  itself for an ebook, a document or a 3D model, never for an image. */
  async function pickImagePair(page: import('@playwright/test').Page) {
    const list = await page.request.get('/api/v1/posts?limit=50');
    expect(list.status()).toBe(200);
    const items = ((await list.json()).items ?? []) as Array<{ id: string; members?: Array<{ restricted?: boolean; asset?: { id: string; title?: string; file_hash?: string; file_extension?: string } }> }>;
    const image = (m?: NonNullable<(typeof items)[number]['members']>[number]) =>
      !!m && !m.restricted && !!m.asset?.file_hash && (m.asset.title ?? '').trim() !== '' && /^(png|jpe?g|webp)$/i.test(m.asset.file_extension ?? '');
    const pick = items.find((p) => {
      const [a, b] = p.members ?? [];
      return image(a) && image(b) && a.asset!.title!.trim() !== b.asset!.title!.trim();
    });
    expect(pick, 'none of the newest 50 posts starts with two titled images; seed the instance').toBeTruthy();
    return { id: pick!.id, titles: pick!.members!.slice(0, 2).map((m) => m.asset!.title!.trim()) };
  }
  for (const vp of [
    { w: 1024, h: 768 },
    { w: 1440, h: 900 },
    { w: 2560, h: 1440 },
  ]) {
    test(`#513 multi-asset post at ${vp.w}x${vp.h}, panel closed: nothing covers the asset buttons, and the header toggle closes and reopens the panel`, async ({ browser }) => {
      const ctx = await browser.newContext({ storageState: ADMIN_STATE_PATH, viewport: { width: vp.w, height: vp.h } });
      try {
        const page = await ctx.newPage();
        const { id, titles: [t0, t1] } = await pickImagePair(page);
        await routePost(page, id, () => {}); // open on the first member
        await page.goto(`/?post=${id}`);
        const dialog = page.getByTestId('asset-playlist');
        await expect(dialog).toHaveAttribute('open', '');
        await expect.poll(async () => (await titleTexts(dialog)).primary).toBe(t0);
        const docked = dialog.locator('aside[aria-label="Asset tools"]');
        const toggle = dialog.getByTestId('viewer-actions').getByRole('button', { name: /^(Show|Hide) panel/ });
        const next = dialog.getByRole('button', { name: 'Next asset' });
        const previous = dialog.getByRole('button', { name: 'Previous asset' });
        await expect(docked, 'a fresh browser starts with the panel open').toBeVisible();

        await toggle.click();
        await expect(docked).toHaveCount(0);
        await expect(toggle).toHaveAccessibleName(/^Show panel/);
        for (const button of [next, previous]) {
          const g = await button.evaluate((el) => {
            const n = el.getBoundingClientRect();
            const name = (x: Element) => x.getAttribute('aria-label') || (x.textContent ?? '').trim().slice(0, 40);
            const overlapping = Array.from(el.closest('dialog')!.querySelectorAll('button')).filter((b) => {
              const r = b.getBoundingClientRect();
              return b !== el && r.width > 0 && r.height > 0 && r.left < n.right && r.right > n.left && r.top < n.bottom && r.bottom > n.top;
            }).map(name);
            // Every 4px across the button (a round one has no corners):
            // who gets the press?
            const round = parseFloat(getComputedStyle(el).borderTopLeftRadius) >= n.width / 2;
            let points = 0;
            let covered = 0;
            for (let x = 2; x < n.width - 1; x += 4) {
              for (let y = 2; y < n.height - 1; y += 4) {
                if (round && Math.hypot(x - n.width / 2, y - n.height / 2) > n.width / 2 - 1) continue;
                points += 1;
                const hit = document.elementFromPoint(n.left + x, n.top + y);
                if (!hit || !el.contains(hit)) covered += 1;
              }
            }
            return { box: { x: n.left, y: n.top, w: n.width, h: n.height }, overlapping, points, covered };
          });
          console.log('PANEL-NEXT-513', `${vp.w}x${vp.h}`, JSON.stringify(g));
          expect(g.overlapping, 'another control overlaps an asset button').toEqual([]);
          expect(g.points).toBeGreaterThan(50);
          expect(g.covered, 'part of an asset button does not receive the press').toBe(0);
        }

        // A press near the button's lower left corner, not its middle.
        const at = (await next.boundingBox())!;
        await page.mouse.click(at.x + 6, at.y + at.height - 6);
        await expect.poll(async () => (await titleTexts(dialog)).primary, { message: 'next did not move on' }).toBe(t1);
        await expect(docked, 'the press opened the panel').toHaveCount(0);
        await previous.click();
        await expect.poll(async () => (await titleTexts(dialog)).primary, { message: 'previous did not go back' }).toBe(t0);
        await expect(docked).toHaveCount(0);

        // From the keyboard: the state is announced, the ring shows, and
        // focus stays on the toggle both ways.
        await expect(toggle).toHaveAttribute('aria-expanded', 'false');
        await dialog.getByTestId('viewer-more-trigger').focus();
        await page.keyboard.press('Shift+Tab');
        await expect(toggle).toBeFocused();
        expect(await toggle.evaluate((el) => el.matches(':focus-visible') && getComputedStyle(el).boxShadow !== 'none'), 'no visible focus ring').toBe(true);
        await page.keyboard.press('Enter');
        await expect(docked).toBeVisible();
        await expect(toggle).toHaveAttribute('aria-expanded', 'true');
        await expect(toggle).toHaveAccessibleName(/^Hide panel/);
        await expect(toggle).toBeFocused();
        await page.keyboard.press('Enter');
        await expect(docked).toHaveCount(0);
        await expect(toggle).toHaveAttribute('aria-expanded', 'false');
        await expect(toggle).toBeFocused();
        // The I shortcut still does the same.
        await page.keyboard.press('i');
        await expect(docked).toBeVisible();
        await expect(toggle).toHaveAttribute('aria-expanded', 'true');
      } finally {
        await closeOwnedContext(ctx);
      }
    });
  }

  test('#1828 headerless states name the dialog: a readable member with no file uses the post title, an unnamed post the generic "Asset viewer"; a member with a file restores the header name', async ({ browser }) => {
    const ctx = await browser.newContext({ storageState: ADMIN_STATE_PATH, viewport: { width: 1440, height: 900 } });
    try {
      const page = await ctx.newPage();
      const post = await pickIdentityPost(page);
      const real = await (await page.request.get(`/api/v1/posts/${post.id}`)).json() as { members: Array<{ asset?: { title?: string } }> };
      const t0 = (real.members[0].asset?.title ?? '').trim();
      const t1 = (real.members[1].asset?.title ?? '').trim();
      await routePost(page, post.id, (b) => {
        (b.members[0].asset as Record<string, unknown>).file_hash = null; // readable, no file
      });
      await page.goto(`/?post=${post.id}`);
      const dialog = page.getByTestId('asset-playlist');
      await expect(dialog).toHaveAttribute('open', '');
      await expect(dialog.getByTestId('viewer-title')).toHaveCount(0);
      await expect(dialog, 'no file: the post title names the dialog').toHaveAccessibleName(post.title);
      expect(await dialog.innerText(), 'not the member title').not.toContain(t0);
      await page.keyboard.press('ArrowDown');
      await expect.poll(async () => (await titleTexts(dialog)).primary).toBe(t1);
      await expect(dialog).toHaveAccessibleName(`${t1} in ${post.title}`);
      // An unnamed post: the generic localized label.
      await page.unroute((u) => u.pathname === `/api/v1/posts/${post.id}`);
      await routePost(page, post.id, (b) => {
        b.title = '';
        (b.members[0].asset as Record<string, unknown>).file_hash = null;
      });
      await page.reload();
      const again = page.getByTestId('asset-playlist');
      await expect(again).toHaveAttribute('open', '');
      await expect(again.getByTestId('viewer-title')).toHaveCount(0);
      await expect(again).toHaveAccessibleName('Asset viewer');
    } finally {
      await closeOwnedContext(ctx);
    }
  });

  for (const vp of [
    { w: 320, h: 740, touch: true, mobile: false, lang: 'en' },
    { w: 390, h: 844, touch: true, mobile: true, lang: 'en' },
    { w: 390, h: 844, touch: true, mobile: true, lang: 'es' },
  ]) {
    test(`#1828 header at ${vp.w}x${vp.h} (${vp.lang}): the artwork title keeps usable room before its context, one row, no overflow`, async ({ browser }) => {
      const ctx = await browser.newContext({ storageState: ADMIN_STATE_PATH, viewport: { width: vp.w, height: vp.h }, hasTouch: vp.touch, isMobile: vp.mobile });
      try {
        await stubGoogleFonts(ctx);
        const page = await ctx.newPage();
        if (vp.lang !== 'en') {
          // This browser only: the account reports Spanish.
          await page.route((u) => u.pathname === '/api/v1/auth/me', async (route) => {
            const r = await route.fetch();
            const body = await r.json();
            body.language = vp.lang;
            await route.fulfill({ response: r, json: body });
          });
        }
        const post = await pickIdentityPost(page);
        const real = await (await page.request.get(`/api/v1/posts/${post.id}`)).json() as { members: Array<{ asset?: { title?: string } }> };
        const t0 = (real.members[0].asset?.title ?? '').trim();
        await routePost(page, post.id, () => undefined);
        await page.goto(`/?post=${post.id}`);
        const dialog = page.getByTestId('asset-playlist');
        await expect(dialog).toHaveAttribute('open', '');
        await page.waitForLoadState('networkidle');
        await expect.poll(async () => (await titleTexts(dialog)).primary).toBe(t0);
        const ctxWord = vp.lang === 'es' ? 'en' : 'in';
        expect((await titleTexts(dialog)).secondary).toBe(`${ctxWord} ${post.title}`);
        await expect(dialog).toHaveAccessibleName(`${t0} ${ctxWord} ${post.title}`);
        const g = await headerGeometry(dialog);
        console.log('HEADER-METRICS', `${vp.w}x${vp.h} ${vp.lang}`, JSON.stringify(g));
        expect(g.sameRow).toBe(true);
        expect(g.height).toBeLessThanOrEqual(50);
        expect(g.scrollWidth).toBeLessThanOrEqual(g.clientWidth);
        expect(g.primaryText).toBe(t0);
        // A useful part of the actual artwork title is painted; the
        // context gives way first (it may get no width at all).
        expect(g.primaryWidth, 'the artwork title keeps usable room').toBeGreaterThanOrEqual(Math.min(90, g.primaryNatural));
        expect(g.primaryWidth).toBeGreaterThanOrEqual(g.secondaryWidth);
      } finally {
        await closeOwnedContext(ctx);
      }
    });
  }

  // The row above must not depend on a few pixels of font metrics. The
  // hosted runner's system sans set the actions about 6px wider than a
  // local one, and at 320px with a classic scrollbar (289px for the row)
  // that wrapped the header to two rows (UI run on PR #1838). These cases
  // do not depend on the machine's font: one widens the header's text by a
  // fixed amount, the other shows the viewer's AI label. Either way the
  // header keeps one slim row, the controls keep their size, and the
  // artwork title keeps at least its 3rem floor.
  for (const vp of [
    { w: 320, h: 740, mobile: false },
    { w: 390, h: 844, mobile: true },
  ]) {
    for (const scenario of ['wider system text', 'an AI label'] as const) {
      test(`#1828 header at ${vp.w}x${vp.h} with ${scenario}: still one row, the title keeps its floor`, async ({ browser }) => {
        const ctx = await browser.newContext({
          storageState: ADMIN_STATE_PATH,
          viewport: { width: vp.w, height: vp.h },
          hasTouch: true,
          isMobile: vp.mobile,
        });
        try {
          await stubGoogleFonts(ctx);
          const page = await ctx.newPage();
          const post = await pickIdentityPost(page);
          const real = (await (await page.request.get(`/api/v1/posts/${post.id}`)).json()) as {
            members: Array<{ asset?: { title?: string } }>;
          };
          const t0 = (real.members[0].asset?.title ?? '').trim();
          if (scenario === 'wider system text') {
            // About 9px more across Edit and Details, a little over the
            // hosted runner's difference.
            await page.addInitScript(() => {
              const add = () => {
                const s = document.createElement('style');
                s.textContent = '[data-testid="viewer-header"] { letter-spacing: 0.06em; }';
                document.head.appendChild(s);
              };
              if (document.head) add();
              else document.addEventListener('DOMContentLoaded', add);
            });
            await routePost(page, post.id, () => undefined);
          } else {
            // Every member declared generated, in the post and in each
            // asset's own record, so the label shows for the opening member.
            await routePost(page, post.id, (body) => {
              for (const m of body.members) if (m.asset) (m.asset as { ai_provenance?: string }).ai_provenance = 'generated';
            });
            await page.route(
              (u) => /^\/api\/v1\/assets\/[0-9a-f-]{36}$/.test(u.pathname),
              async (route) => {
                if (route.request().method() !== 'GET') return route.continue();
                const r = await route.fetch();
                const body = await r.json();
                body.ai_provenance = 'generated';
                await route.fulfill({ response: r, json: body });
              },
            );
          }
          await page.goto(`/?post=${post.id}`);
          const dialog = page.getByTestId('asset-playlist');
          await expect(dialog).toHaveAttribute('open', '');
          await page.waitForLoadState('networkidle');
          await expect.poll(async () => (await titleTexts(dialog)).primary).toBe(t0);
          if (scenario === 'an AI label') {
            await expect(dialog.getByTestId('viewer-ai-provenance')).toBeVisible();
            await expect(dialog.getByTestId('viewer-ai-provenance')).toHaveAttribute('data-ai', 'generated');
          }
          const g = await headerGeometry(dialog);
          console.log('HEADER-METRICS', `${vp.w}x${vp.h} ${scenario}`, JSON.stringify(g));
          expect(g.sameRow, `the header wrapped with ${scenario}`).toBe(true);
          expect(g.height).toBeLessThanOrEqual(50);
          expect(g.scrollWidth).toBeLessThanOrEqual(g.clientWidth);
          expect(g.primaryText).toBe(t0);
          expect(g.primaryWidth, 'the artwork title keeps its 3rem floor').toBeGreaterThanOrEqual(Math.min(48, g.primaryNatural));
          expect(g.smallestTarget, 'a header control shrank below 36px').toBeGreaterThanOrEqual(36);
          await expect(dialog.getByRole('button', { name: 'Close (Esc)' })).toBeVisible();
          await expect(dialog.getByTestId('viewer-details-open')).toBeVisible();
        } finally {
          await closeOwnedContext(ctx);
        }
      });
    }
  }

  for (const vp of [
    { name: '1440x900', width: 1440, height: 900, touch: false },
    { name: '844x390 touch', width: 844, height: 390, touch: true },
    { name: '390x844 touch', width: 390, height: 844, touch: true },
  ]) {
    test(`#1828 compact header at ${vp.name}: one slim row, full title, actions in reach`, async ({ browser }) => {
      const ctx = await browser.newContext({
        storageState: ADMIN_STATE_PATH,
        viewport: { width: vp.width, height: vp.height },
        hasTouch: vp.touch,
        isMobile: vp.touch,
      });
      try {
        await stubGoogleFonts(ctx);
        const page = await ctx.newPage();
        const post = await pickLongTitledPost(page);
        // The member the viewer opens on (the cover, else the first) leads
        // the header when it has its own readable title (#1828).
        const opening = await openingMember(page, post.id);
        const assetFirst = opening.title !== '' && opening.title !== post.title;
        await page.goto(`/?post=${post.id}`);
        const dialog = page.getByTestId('asset-playlist');
        await expect(dialog).toHaveAttribute('open', '');
        await expect(dialog.getByTestId('viewer-actions')).toBeVisible();
        await page.waitForLoadState('networkidle');
        // Measured (and logged) before any layout assertion.
        console.log('HEADER-METRICS', vp.name, JSON.stringify(await headerGeometry(dialog)));
        if (assetFirst) await expect(dialog.getByTestId('viewer-title-secondary')).toHaveText(`in ${post.title}`);
        const g = await headerGeometry(dialog);
        expect(g.sameRow, 'the title and the actions are not on one row').toBe(true);
        expect(g.height, 'the header is not a single slim row').toBeLessThanOrEqual(50);
        expect(g.scrollWidth, 'the viewer header overflows horizontally').toBeLessThanOrEqual(g.clientWidth);
        expect(g.right, 'the viewer header runs past the viewport').toBeLessThanOrEqual(vp.width);
        expect(g.titleWidth, 'the title has no room to be read').toBeGreaterThanOrEqual(Math.min(0.4 * vp.width, 400));
        expect(g.primaryWidth, 'the primary title was squeezed before the secondary').toBeGreaterThanOrEqual(Math.min(150, g.titleWidth, g.primaryNatural));
        const expected = assetFirst ? opening.title : post.title;
        expect(g.primaryText, 'the artwork under the cursor leads').toBe(expected);
        expect(g.primaryTitle).toBe(expected);
        if (assetFirst) expect(g.secondaryText, 'the post follows as context').toBe(`in ${post.title}`);
        expect(g.smallestTarget, 'a header control is smaller than 36px').toBeGreaterThanOrEqual(36);
        // More and Close are always in the row; Details is reachable.
        const more = dialog.getByTestId('viewer-more-trigger');
        await expect(more).toBeVisible();
        await expect(dialog.getByRole('button', { name: 'Close (Esc)' })).toBeVisible();
        if (vp.touch) {
          await expect(dialog.getByTestId('viewer-details-open')).toBeVisible();
          // The least-used view controls live in More on a phone, once.
          await expect(dialog.getByTestId('viewer-actions').getByRole('button', { name: 'Reset view (R)' })).toHaveCount(0);
          await expect(dialog.getByTestId('viewer-actions').getByRole('button', { name: 'Fullscreen (F)' })).toHaveCount(0);
          await expect(dialog.getByTestId('viewer-actions').getByRole('button', { name: /^(Maximize|Restore)$/ })).toHaveCount(0);
          await more.click();
          const panel = dialog.getByTestId('viewer-more-panel');
          await expect(panel.getByTestId('viewer-view-group')).toBeVisible();
          await expect(panel.getByTestId('viewer-menu-fullscreen')).toHaveCount(1);
          await expect(panel.getByTestId('viewer-menu-maximize')).toHaveCount(1);
          const box = (await panel.boundingBox())!;
          expect(box.x).toBeGreaterThanOrEqual(0);
          expect(box.x + box.width).toBeLessThanOrEqual(vp.width);
          await page.keyboard.press('Escape');
          await expect(panel).toHaveCount(0);
        } else {
          await expect(dialog.getByTestId('viewer-actions').getByRole('button', { name: 'Reset view (R)' })).toBeVisible();
          await expect(dialog.getByTestId('viewer-actions').getByRole('button', { name: 'Fullscreen (F)' })).toBeVisible();
          await expect(dialog.getByTestId('viewer-view-group')).toHaveCount(0);
        }
      } finally {
        await ctx.close();
      }
    });
  }

  for (const lang of ['en', 'es'] as const) {
    test(`#1828 compact header at 320x740 touch (${lang}): one row, and More stays on screen windowed and maximized`, async ({ browser }) => {
      const ctx = await browser.newContext({
        storageState: ADMIN_STATE_PATH,
        viewport: { width: 320, height: 740 },
        hasTouch: true,
        isMobile: true,
      });
      try {
        await stubGoogleFonts(ctx);
        const page = await ctx.newPage();
        await page.addInitScript(() => localStorage.setItem('assetPlaylist.maximized', '0'));
        if (lang === 'es') {
          // The account language, for this browser context only.
          await page.route(
            (u) => u.pathname === '/api/v1/auth/me',
            async (route) => {
              const r = await route.fetch();
              const body = (await r.json()) as Record<string, unknown>;
              await route.fulfill({ response: r, json: { ...body, language: 'es' } });
            },
          );
          await page.route(
            (u) => /^\/api\/v1\/users\/[^/]+$/.test(u.pathname),
            (route) => (route.request().method() === 'PATCH' ? route.fulfill({ status: 200, json: {} }) : route.continue()),
          );
        }
        const post = await pickLongTitledPost(page);
        await page.goto(`/?post=${post.id}`);
        const dialog = page.getByTestId('asset-playlist');
        await expect(dialog).toHaveAttribute('open', '');
        await expect.poll(() => dialog.evaluate((d) => d.matches(':modal'))).toBe(false);
        await expect(dialog.getByTestId('viewer-actions')).toBeVisible();
        await page.waitForLoadState('networkidle');
        const g = await headerGeometry(dialog);
        console.log('HEADER-METRICS', `320x740 ${lang}`, JSON.stringify(g));
        const pageOverflow = await page.evaluate(() => document.documentElement.scrollWidth - document.documentElement.clientWidth);
        expect(pageOverflow, 'the page scrolls sideways').toBeLessThanOrEqual(0);
        expect(g.scrollWidth, 'the viewer header overflows horizontally').toBeLessThanOrEqual(g.clientWidth);
        expect(g.right).toBeLessThanOrEqual(320);
        expect(g.sameRow, 'the header wrapped at 320px').toBe(true);
        expect(g.height).toBeLessThanOrEqual(50);
        // The artwork under the cursor leads when it has its own title.
        const opening = await openingMember(page, post.id);
        const lead = opening.title !== '' && opening.title !== post.title ? opening.title : post.title;
        expect(g.primaryWidth, 'no useful room for the leading title').toBeGreaterThanOrEqual(Math.min(90, g.primaryNatural));
        expect(g.primaryText).toBe(lead);
        expect(g.smallestTarget).toBeGreaterThanOrEqual(36);
        await expect(dialog.getByRole('button', { name: 'Close (Esc)' })).toBeVisible();
        await expect(dialog.getByTestId('viewer-details-open')).toBeVisible();

        const more = dialog.getByTestId('viewer-more-trigger');
        const panel = dialog.getByTestId('viewer-more-panel');
        /** Open More by keyboard and check every menu control lies on screen. */
        const openAndMeasure = async (when: string) => {
          await more.focus();
          await page.keyboard.press('Enter');
          await expect(panel).toBeVisible();
          const m = await panel.evaluate((p) => {
            const r = p.getBoundingClientRect();
            const items = Array.from(p.querySelectorAll('[role="menuitem"]')).map((i) => i.getBoundingClientRect());
            return {
              left: Math.round(r.left * 10) / 10,
              right: Math.round(r.right * 10) / 10,
              width: Math.round(r.width),
              items: items.length,
              itemsOff: items.filter((b) => b.left < 0 || b.right > window.innerWidth).length,
            };
          });
          console.log('MORE-GEOMETRY', `320x740 ${lang} ${when}`, JSON.stringify(m));
          expect(m.left, `${when}: the More menu opens off the left edge`).toBeGreaterThanOrEqual(0);
          expect(m.right, `${when}: the More menu opens off the right edge`).toBeLessThanOrEqual(320);
          expect(m.itemsOff, `${when}: menu controls lie off screen`).toBe(0);
          return m;
        };

        // Windowed: reach Maximize by keyboard and activate it.
        await openAndMeasure('windowed');
        const maximize = panel.getByTestId('viewer-menu-maximize');
        for (let i = 0; i < 30; i += 1) {
          if (await maximize.evaluate((el) => el === document.activeElement)) break;
          await page.keyboard.press('ArrowDown');
        }
        await expect(maximize, 'Maximize was not reachable by keyboard').toBeFocused();
        await page.keyboard.press('Enter');
        await expect.poll(() => dialog.evaluate((d) => d.matches(':modal'))).toBe(true);

        // Maximized: the menu still fits, Fullscreen is reachable by keyboard,
        // and Escape closes only the menu.
        await openAndMeasure('maximized');
        const fullscreen = panel.getByTestId('viewer-menu-fullscreen');
        for (let i = 0; i < 30; i += 1) {
          if (await fullscreen.evaluate((el) => el === document.activeElement)) break;
          await page.keyboard.press('ArrowDown');
        }
        await expect(fullscreen, 'Fullscreen was not reachable by keyboard').toBeFocused();
        await page.keyboard.press('Escape');
        await expect(panel).toHaveCount(0);
        await expect(more).toBeFocused();
        await expect(dialog).toHaveAttribute('open', '');
        const g2 = await headerGeometry(dialog);
        expect(g2.sameRow, 'the maximized header wrapped at 320px').toBe(true);
        expect(g2.scrollWidth).toBeLessThanOrEqual(g2.clientWidth);
      } finally {
        await closeOwnedContext(ctx);
      }
    });
  }

  test('#1828 compact header in Spanish at 390px: one row, translated controls, no overflow', async ({ browser }) => {
    const ctx = await browser.newContext({
      storageState: ADMIN_STATE_PATH,
      viewport: { width: 390, height: 844 },
      hasTouch: true,
      isMobile: true,
    });
    try {
      const page = await ctx.newPage();
      // The account language, for this browser context only: rewrite the
      // read that carries it, and swallow any profile write.
      await page.route(
        (u) => u.pathname === '/api/v1/auth/me',
        async (route) => {
          const r = await route.fetch();
          const body = (await r.json()) as Record<string, unknown>;
          await route.fulfill({ response: r, json: { ...body, language: 'es' } });
        },
      );
      await page.route(
        (u) => /^\/api\/v1\/users\/[^/]+$/.test(u.pathname),
        (route) => (route.request().method() === 'PATCH' ? route.fulfill({ status: 200, json: {} }) : route.continue()),
      );
      const post = await pickLongTitledPost(page);
      await page.goto(`/?post=${post.id}`);
      const dialog = page.getByTestId('asset-playlist');
      await expect(dialog).toHaveAttribute('open', '');
      await expect(dialog.getByTestId('viewer-details-open')).toHaveText('Detalles');
      await expect(dialog.getByTestId('viewer-more-trigger').locator('[aria-label]').first()).toHaveAttribute('aria-label', 'Más acciones');
      const g = await headerGeometry(dialog);
      console.log('HEADER-METRICS', '390x844 es', JSON.stringify(g));
      expect(g.sameRow).toBe(true);
      expect(g.height).toBeLessThanOrEqual(50);
      expect(g.scrollWidth).toBeLessThanOrEqual(g.clientWidth);
      expect(g.titleWidth).toBeGreaterThanOrEqual(156);
      const opening = await openingMember(page, post.id);
      const assetFirst = opening.title !== '' && opening.title !== post.title;
      expect(g.primaryText).toBe(assetFirst ? opening.title : post.title);
      if (assetFirst) expect(g.secondaryText, 'the context is translated').toBe(`en ${post.title}`);
    } finally {
      await closeOwnedContext(ctx);
    }
  });

  test('#1828 compact header, standalone asset: the asset title with type and size inline, one row', async ({ browser }) => {
    for (const vp of [
      { width: 1440, height: 900, touch: false },
      { width: 390, height: 844, touch: true },
    ]) {
      const ctx = await browser.newContext({
        storageState: ADMIN_STATE_PATH,
        viewport: { width: vp.width, height: vp.height },
        hasTouch: vp.touch,
        isMobile: vp.touch,
      });
      try {
        await stubGoogleFonts(ctx);
        const page = await ctx.newPage();
        const list = await page.request.get('/api/v1/posts?limit=20');
        const members = (((await list.json()).items ?? []) as Array<{ members?: Array<{ restricted?: boolean; asset?: { id: string; title?: string; file_extension?: string; preview_available?: boolean } }> }>)
          .flatMap((p) => p.members ?? [])
          .filter((m) => !m.restricted && m.asset?.preview_available && ['jpg', 'jpeg', 'png'].includes((m.asset.file_extension ?? '').toLowerCase()));
        expect(members.length, 'no readable seeded raster among the newest 20 posts').toBeGreaterThan(0);
        const a = members[0].asset!;
        await page.goto(`/assets/${a.id}`);
        const dialog = page.getByTestId('asset-playlist');
        await expect(dialog).toHaveAttribute('open', '');
        await expect(dialog.getByTestId('viewer-actions')).toBeVisible();
        await page.waitForLoadState('networkidle');
        console.log('HEADER-METRICS', `standalone ${vp.width}x${vp.height}`, JSON.stringify(await headerGeometry(dialog)));
        await expect(dialog.getByTestId('viewer-title-secondary')).toContainText(/PNG|JPG|JPEG/i);
        const g = await headerGeometry(dialog);
        expect(g.sameRow).toBe(true);
        expect(g.height).toBeLessThanOrEqual(50);
        expect(g.scrollWidth).toBeLessThanOrEqual(g.clientWidth);
        expect(g.primaryText.length).toBeGreaterThan(0);
        expect(g.primaryTitle).toBe(g.primaryText);
      } finally {
        await ctx.close();
      }
    }
  });

  // #513: a pill over the artwork names the asset's own tool and opens it.
  // One post holds a model, an asset typed as a sprite sheet and a plain
  // image (made in this browser from readable members of recent posts).
  type PillAsset = { id: string; title?: string; file_hash?: string; file_extension?: string; asset_type?: number; preview_available?: boolean };
  async function pickAssetsByExtension(page: import('@playwright/test').Page, wanted: RegExp[]): Promise<PillAsset[]> {
    const list = await page.request.get('/api/v1/posts?limit=50');
    expect(list.status()).toBe(200);
    const items = ((await list.json()).items ?? []) as Array<{ members?: Array<{ restricted?: boolean; asset?: PillAsset }> }>;
    const all = items.flatMap((p) => p.members ?? []).filter((m) => !m.restricted && !!m.asset?.file_hash).map((m) => m.asset!);
    const taken = new Set<string>();
    return wanted.map((re) => {
      const a = all.find((x) => re.test(x.file_extension ?? '') && !taken.has(x.id));
      expect(a, `none of the newest 50 posts has a readable ${re} member; seed the instance`).toBeTruthy();
      taken.add(a!.id);
      return a!;
    });
  }
  /** Where the pill is, what else is there, and who receives a press on it. */
  const pillFacts = (pill: import('@playwright/test').Locator) => pill.evaluate((el) => {
    const p = el.getBoundingClientRect();
    const overlapping = Array.from(el.closest('dialog')!.querySelectorAll('button, input, select, a'))
      .filter((b) => {
        const r = b.getBoundingClientRect();
        return b !== el && r.width > 0 && r.height > 0 && r.left < p.right && r.right > p.left && r.top < p.bottom && r.bottom > p.top;
      })
      .map((b) => b.getAttribute('aria-label') || (b.textContent ?? '').trim().slice(0, 40));
    let covered = 0;
    for (let x = 3; x < p.width - 2; x += 4) {
      for (let y = 3; y < p.height - 2; y += 4) {
        const hit = document.elementFromPoint(p.left + x, p.top + y);
        if (!hit || !el.contains(hit)) covered += 1;
      }
    }
    return { box: { x: p.left, y: p.top, w: p.width, h: p.height }, overlapping, covered, vw: innerWidth };
  });
  /** Presses on an asset button that something else would take. */
  const arrowCovered = (arrow: import('@playwright/test').Locator) => arrow.evaluate((el) => {
    const n = el.getBoundingClientRect();
    const round = parseFloat(getComputedStyle(el).borderTopLeftRadius) >= n.width / 2;
    let covered = 0;
    for (let x = 2; x < n.width - 1; x += 4) {
      for (let y = 2; y < n.height - 1; y += 4) {
        if (round && Math.hypot(x - n.width / 2, y - n.height / 2) > n.width / 2 - 1) continue;
        const hit = document.elementFromPoint(n.left + x, n.top + y);
        if (!hit || !el.contains(hit)) covered += 1;
      }
    }
    return covered;
  });
  // Two cases per size, so neither runs long where the 3D canvas is drawn
  // without a GPU: the model, then the sprite sheet and the image.
  for (const vp of [
    { w: 1024, h: 768 },
    { w: 1440, h: 900 },
    { w: 2560, h: 1440 },
  ]) for (const part of ['model', 'sprite sheet and image'] as const) {
    test(`#513 viewport tool pills at ${vp.w}x${vp.h}, ${part}: the pill names and opens the asset's own tool, an image has none, and nothing overlaps`, async ({ browser }) => {
      test.setTimeout(60_000);
      const ctx = await browser.newContext({ storageState: ADMIN_STATE_PATH, viewport: { width: vp.w, height: vp.h } });
      try {
        await stubGoogleFonts(ctx);
        const page = await ctx.newPage();
        const post = await pickIdentityPost(page);
        const [model, sheet, image] = await pickAssetsByExtension(page, [/^glb$/i, /^png$/i, /^(png|jpe?g|webp)$/i]);
        await routePost(page, post.id, (b) => {
          b.members = b.members.slice(0, 3);
          const use = [
            { ...model, title: 'Pill model' },
            { ...sheet, title: 'Pill sheet', asset_type: 13 },
            { ...image, title: 'Pill image' },
          ];
          b.members.forEach((m, i) => { m.asset = use[i]; m.asset_id = use[i].id; });
          b.cover_asset_id = part === 'model' ? model.id : sheet.id;
        });
        await page.goto(`/?post=${post.id}`);
        const dialog = page.getByTestId('asset-playlist');
        await expect(dialog).toHaveAttribute('open', '');
        const shown = (title: string) => expect.poll(async () => (await titleTexts(dialog)).primary).toBe(title);
        const pill = dialog.getByTestId('viewer-tool-pill');
        const docked = dialog.locator('aside[aria-label="Asset tools"]');
        const heading = docked.locator(':scope > header');
        const toggle = dialog.getByTestId('viewer-actions').getByRole('button', { name: /^(Show|Hide) panel/ });
        const next = dialog.getByRole('button', { name: 'Next asset' });
        const previous = dialog.getByRole('button', { name: 'Previous asset' });
        const pickTool = async (name: RegExp) => {
          await dialog.getByTestId('viewer-more-trigger').click();
          await dialog.getByTestId('viewer-more-panel').getByRole('menuitem', { name }).first().click();
        };
        const free = async (where: string) => {
          const f = await pillFacts(pill);
          console.log('PILL-513', `${vp.w}x${vp.h}`, where, JSON.stringify(f));
          expect(f.overlapping, `${where}: another control overlaps the pill`).toEqual([]);
          expect(f.covered, `${where}: part of the pill does not receive the press`).toBe(0);
          expect(await arrowCovered(next), `${where}: part of the next button is covered`).toBe(0);
          expect(await arrowCovered(previous), `${where}: part of the previous button is covered`).toBe(0);
          // Top right of the canvas, below the asset buttons.
          const n = (await next.boundingBox())!;
          expect(n.y + n.height, `${where}: the pill is not below the asset buttons`).toBeLessThanOrEqual(f.box.y);
          const edge = await pill.evaluate((el) => el.offsetParent!.getBoundingClientRect().right);
          expect(edge - (f.box.x + f.box.w), `${where}: the pill is not at the right edge`).toBeCloseTo(12, 0);
        };

        if (part === 'model') {
          // The model: the panel is open on Details, another tool.
          await shown('Pill model');
          await expect(docked).toBeVisible();
          await expect(heading).not.toContainText('3D Viewer');
          await expect(pill, 'a model has no 3D controls pill').toHaveText('3D controls');
          await free('model, panel on Details');
          await pill.click();
          await expect(heading).toContainText('3D Viewer');
          await expect(pill, 'the pill stayed although its tool shows').toHaveCount(0);
          expect(await docked.evaluate((el) => el.contains(document.activeElement)), 'focus is not in the panel the pill opened').toBe(true);

          // Closed with the tool still selected: the pill is back.
          await toggle.click();
          await expect(docked).toHaveCount(0);
          await expect(pill).toHaveText('3D controls');
          await free('model, panel closed');
          // By keyboard, with a visible ring; focus follows into the panel.
          await dialog.getByTestId('viewer-more-trigger').focus();
          for (let i = 0; i < 12 && !(await pill.evaluate((el) => el === document.activeElement)); i++) await page.keyboard.press('Tab');
          await expect(pill, 'Tab from the header does not reach the pill').toBeFocused();
          expect(await pill.evaluate((el) => el.matches(':focus-visible') && getComputedStyle(el).boxShadow !== 'none'), 'no visible focus ring').toBe(true);
          await page.keyboard.press('Enter');
          await expect(heading).toContainText('3D Viewer');
          await expect(pill).toHaveCount(0);
          expect(await docked.evaluate((el) => el.contains(document.activeElement)), 'focus was dropped by Enter on the pill').toBe(true);

          // Another tool chosen in More brings it back.
          await pickTool(/Details/);
          await expect(heading).not.toContainText('3D Viewer');
          await expect(pill).toHaveText('3D controls');

          // Never while the whiteboard is open.
          await pickTool(/^Whiteboard/);
          await expect.poll(async () => (await titleTexts(dialog)).secondary).toMatch(/Whiteboard$/);
          await expect(pill, 'the pill shows over the whiteboard').toHaveCount(0);
          return;
        }

        // The sprite sheet, panel closed.
        await shown('Pill sheet');
        await expect(docked).toBeVisible();
        await toggle.click();
        await expect(docked).toHaveCount(0);
        await expect(dialog.locator('div.relative.inline-block > canvas.block')).toBeVisible();
        await expect(pill, 'a sprite sheet has no Sprite tools pill').toHaveText('Sprite tools');
        await free('sprite sheet');
        await pill.click();
        await expect(heading).toContainText('Sprite Viewer');
        await expect(pill).toHaveCount(0);

        // The image: no pill, panel open or closed.
        await next.click();
        await shown('Pill image');
        await expect(pill).toHaveCount(0);
        await toggle.click();
        await expect(docked).toHaveCount(0);
        await expect(pill).toHaveCount(0);

        // Back through the post: each asset offers its own tool again.
        await previous.click();
        await shown('Pill sheet');
        await expect(pill).toHaveText('Sprite tools');
        await previous.click();
        await shown('Pill model');
        await expect(pill).toHaveText('3D controls');
      } finally {
        await closeOwnedContext(ctx);
      }
    });
  }
  // #513, the owner's revision: arrows at the two edges of the artwork read
  // as page turns, most of all over an ebook. The previous / next asset
  // buttons are one named group at the upper right, above the tool pill,
  // and page, chapter and playback controls stay in the artwork's own area.
  /** Where the two asset buttons are. Only their names are used, so the
   *  same measurement runs on a layout without the group. */
  const navFacts = (dialog: import('@playwright/test').Locator) => dialog.evaluate((dlg) => {
    const named = (name: string) => Array.from(dlg.querySelectorAll<HTMLButtonElement>(`button[aria-label="${name}"]`)).filter((b) => b.getClientRects().length > 0);
    const [p, n] = [named('Previous asset'), named('Next asset')];
    const box = (el?: Element | null) => { if (!el) return null; const r = el.getBoundingClientRect(); return { l: r.left, t: r.top, r: r.right, b: r.bottom, w: r.width, h: r.height }; };
    const more = dlg.querySelector('[data-testid="viewer-more-trigger"]');
    const group = p[0]?.closest('[role="group"]');
    return {
      counts: [p.length, n.length], prev: box(p[0])!, next: box(n[0])!, disabled: [p[0]?.disabled, n[0]?.disabled],
      sameGroup: !!group && group.contains(n[0] ?? null), groupName: group?.getAttribute('aria-label') ?? null,
      title: box(dlg.querySelector('[data-testid="viewer-title"]')), more: box(more),
      pill: box(dlg.querySelector('[data-testid="viewer-tool-pill"]')), vw: innerWidth,
      positions: Array.from(dlg.querySelectorAll('[data-testid="playlist-position"]')).map((x) => (x.textContent ?? '').trim()),
    };
  });
  for (const vp of [
    { w: 1440, h: 900, phone: false },
    { w: 1024, h: 768, phone: false },
    { w: 390, h: 844, phone: true },
    { w: 320, h: 568, phone: true },
    { w: 844, h: 390, phone: true },
    { w: 844, h: 320, phone: true },
  ]) {
    test(`#513 asset navigation at ${vp.w}x${vp.h}: one Assets group at the upper right moves through the post, apart from an ebook's chapters, and stays for members without a viewer`, async ({ browser }) => {
      test.setTimeout(60_000);
      const ctx = await browser.newContext({ storageState: ADMIN_STATE_PATH, viewport: { width: vp.w, height: vp.h }, hasTouch: vp.phone, isMobile: vp.phone });
      try {
        await stubGoogleFonts(ctx);
        const page = await ctx.newPage();
        const post = await pickIdentityPost(page);
        const [image, sheet, book] = await pickAssetsByExtension(page, [/^(jpe?g|webp)$/i, /^png$/i, /^epub$/i]);
        await routePost(page, post.id, (b) => {
          b.members = b.members.slice(0, 5);
          const use = [{ ...image, title: 'Nav image' }, { ...sheet, title: 'Nav sheet', asset_type: 13 }, { ...book, title: 'Nav book' }];
          use.forEach((a, i) => { b.members[i].asset = a; b.members[i].asset_id = a.id; });
          b.members[3] = { asset_id: b.members[3].asset_id, restricted: true }; // withheld, as served
          (b.members[4].asset as Record<string, unknown>).file_hash = null; // readable, no file
          b.cover_asset_id = image.id;
        });
        await page.goto(`/?post=${post.id}`);
        const dialog = page.getByTestId('asset-playlist');
        await expect(dialog).toHaveAttribute('open', '');
        const shown = (title: string) => expect.poll(async () => (await titleTexts(dialog)).primary).toBe(title);
        const next = dialog.getByRole('button', { name: 'Next asset' });
        const previous = dialog.getByRole('button', { name: 'Previous asset' });
        const pill = dialog.getByTestId('viewer-tool-pill');
        const press = (b: import('@playwright/test').Locator) => (vp.phone ? b.tap() : b.click());
        /** The group's place, whatever the member; returns the facts. */
        const placed = async (where: string, at: number) => {
          const f = await navFacts(dialog);
          console.log('NAV-513', `${vp.w}x${vp.h}`, where, JSON.stringify(f));
          expect(f.counts, `${where}: not exactly one of each button`).toEqual([1, 1]);
          expect(Math.abs(f.prev.t - f.next.t), `${where}: the buttons are not on one row`).toBeLessThan(1);
          expect(f.next.l - f.prev.r, `${where}: the buttons are not side by side`).toBeLessThan(8);
          expect(f.next.l, `${where}: the buttons overlap`).toBeGreaterThanOrEqual(f.prev.r - 1);
          expect(f.prev.l, `${where}: the group is not on the right`).toBeGreaterThan(vp.w / 2);
          expect(f.next.r, `${where}: the group is off screen`).toBeLessThanOrEqual(f.vw);
          expect([f.sameGroup, f.groupName], `${where}: no named group`).toEqual([true, 'Assets']);
          for (const b of [f.prev, f.next]) expect(Math.min(b.w, b.h), `${where}: a small target`).toBeGreaterThanOrEqual(32);
          expect(await arrowCovered(next), `${where}: next is covered`).toBe(0);
          expect(await arrowCovered(previous), `${where}: previous is covered`).toBe(0);
          expect(f.disabled, `${where}: first / last state`).toEqual([at === 1, at === 5]);
          expect(f.positions, `${where}: one position count`).toEqual([`${at} / 5`]);
          return f;
        };

        // First member, an image. The title and the actions keep their room.
        await shown('Nav image');
        const first = await placed('image', 1);
        expect(first.title!.w, 'the title is squeezed').toBeGreaterThan(vp.w < 360 ? 60 : 110);
        if (vp.w < 480) {
          expect(first.prev.t, 'the group is not on its own row').toBeGreaterThanOrEqual(first.more!.b);
          const alone = await dialog.evaluate((dlg) => {
            const g = dlg.querySelector<HTMLElement>('[data-testid="viewer-asset-nav"]')!;
            g.style.display = 'none';
            const w = dlg.querySelector('[data-testid="viewer-title"]')!.getBoundingClientRect().width;
            g.style.display = '';
            return w;
          });
          expect(first.title!.w, 'the group takes width from the title').toBeCloseTo(alone, 0);
        } else {
          expect(Math.abs(first.prev.t - first.more!.t), 'the group is not on the header row').toBeLessThan(4);
        }

        // The sprite sheet: its pill is right below the group.
        await press(next);
        await shown('Nav sheet');
        await expect(pill).toHaveText('Sprite tools');
        const second = await placed('sprite sheet', 2);
        expect(second.pill!.t, 'the pill is not below the group').toBeGreaterThanOrEqual(second.next.b);
        expect((await pillFacts(pill)).covered).toBe(0);
        if (!vp.phone) {
          expect(second.next.l, 'the group moved between assets').toBeCloseTo(first.next.l, 0);
          expect(Math.abs(second.pill!.r - second.next.r), 'the group is not right above the pill').toBeLessThanOrEqual(2);
          const toggle = dialog.getByTestId('viewer-actions').getByRole('button', { name: /^(Show|Hide) panel/ });
          await toggle.click();
          await expect(dialog.locator('aside[aria-label="Asset tools"]')).toHaveCount(0);
          const closed = await placed('sprite sheet, panel closed', 2);
          expect(closed.next.l, 'the group moved with the panel').toBeCloseTo(first.next.l, 0);
          expect(closed.pill!.t).toBeGreaterThanOrEqual(closed.next.b);
          expect((await pillFacts(pill)).overlapping).toEqual([]);
          await toggle.click();
        }

        // The ebook: its chapter buttons turn the book, never the post.
        await press(next);
        await shown('Nav book');
        const chapter = dialog.getByRole('button', { name: 'Next chapter' });
        await expect(chapter).toBeEnabled({ timeout: 20_000 });
        const third = await placed('ebook', 3);
        const count = dialog.locator('button[title="Chapter picker"] span.font-mono');
        const from = (await count.innerText()).trim();
        const c = (await chapter.boundingBox())!;
        expect(c.y, 'a chapter control shares the group\'s row').toBeGreaterThanOrEqual(third.next.b);
        await press(chapter);
        await expect(count).not.toHaveText(from);
        const turned = (await count.innerText()).trim();
        await shown('Nav book');
        await placed('ebook, next chapter', 3);

        // By keyboard onto a withheld member, then one with no file: no
        // viewer header there, and the group, its place and focus stay.
        await previous.focus();
        await page.keyboard.press('Tab');
        await expect(next, 'Tab does not go from previous to next').toBeFocused();
        expect(await next.evaluate((el) => el.matches(':focus-visible') && getComputedStyle(el).boxShadow !== 'none'), 'no visible focus ring').toBe(true);
        await page.keyboard.press('Enter');
        await expect(dialog.getByTestId('request-access-open')).toBeVisible();
        await expect(dialog.getByTestId('viewer-header')).toHaveCount(0);
        await expect(dialog.getByTestId('request-access-open'), 'the request is cut off').toBeInViewport({ ratio: 1 });
        const fourth = await placed('withheld', 4);
        await expect(next, 'focus was dropped').toBeFocused();
        if (!vp.phone) expect(fourth.next.l, 'the group moved for a withheld member').toBeCloseTo(first.next.l, 0);
        await page.keyboard.press('Enter');
        await expect(dialog.getByTestId('request-access-open')).toHaveCount(0);
        const fifth = await placed('no file', 5);
        expect(fifth.next.l).toBeCloseTo(fourth.next.l, 0);
        await expect(previous, 'focus stayed on a disabled button').toBeFocused();

        // Back by press and by the shell's own keys.
        await press(previous);
        await expect(dialog.getByTestId('request-access-open')).toBeVisible();
        await press(previous);
        await shown('Nav book');
        await placed('ebook again', 3);
        await page.keyboard.press('ArrowUp');
        await shown('Nav sheet');
        await page.keyboard.press('ArrowDown');
        await shown('Nav book');
        console.log('NAV-513 chapters', `${vp.w}x${vp.h}`, from, '->', turned);
      } finally {
        await closeOwnedContext(ctx);
      }
    });
  }
  // The ebook reader owns its page: one centred column, and ordinary
  // paragraphs that look the same in every chapter. A book's own styles
  // load after the reader's, and most set off-centre side margins,
  // justified text and paragraph indents. Chapters here are served by the
  // test, each with its own conflicting styles; the book and the reader
  // are real.
  const LONG = ['a', 'some', 'twenty', 'very few', 'a hundred and one', 'extraordinarily many'].map((n) => `The brown fox jumps over ${n} lazy dogs while ${n} quiet wizards mix a jug of liquid.`).join(' ');
  const bookPage = (n: number, o: { css: string; meta?: string }) => `<!DOCTYPE html><html lang="en"><head>${o.meta ?? ''}<title>t</title><style>${o.css}
    h2 { text-align: center; font-size: 150%; } .center { text-align: center; text-indent: 0; } .right { text-align: right; } .titles p { text-align: center; }
    .poem { margin-left: 10%; font-size: 90%; } .p2 { margin-top: 2em; } blockquote { margin: 1em 12%; } td { padding: 4px; } .stars { margin-left: 25%; }
    h1 { text-align: center; font-size: 300%; font-weight: normal; letter-spacing: 0.12em; }</style></head>
    <body class="book"><h2 id="head">Chapter ${n}</h2><p class="center" id="centred">A centred line</p><p class="right" id="right">A signature</p>
    <a id="mark${n}"><p class="pfirst">${LONG}</p><p id="prose">${LONG}</p><p>${LONG.slice(0, 40)}<em id="em">stressed</em> <a href="#head" id="link">a link</a></p></a>
    <div class="titles"><p id="incentred">A title line</p></div><p class="poem" id="poem">A line of verse<br/>and another</p>
    <blockquote><p id="quoted">${LONG}</p></blockquote><p class="p2" id="gap">${LONG}</p><table><tr><td><p id="cell">One</p></td></tr></table><h1 id="title">Frankenstein; or, the Wonderland Adventures</h1><p class="stars" id="stars">${Array(9).fill('*').join('&nbsp;'.repeat(6))}</p><p dir="rtl" id="rtl">${LONG}</p></body></html>`;
  const BOOK_PAGES = [
    bookPage(1, { css: 'body.book { margin: 0 20% 0 5%; padding: 0; max-width: none; line-height: 2.4; text-align: justify } p { text-indent: 1em; margin: .25em 0 } .pfirst { text-indent: 0 }' }),
    bookPage(2, { css: 'body.book { margin: 0 0 0 15%; padding: 3px; width: 70%; text-indent: 2em; line-height: 1.1 } p { text-align: justify; text-indent: 3em; margin: 0; font-size: 80%; line-height: 1.2 }' }),
    // A fixed-layout page: it says how large it is and places things itself.
    bookPage(3, { css: 'body.book { margin: 0; width: 600px; height: 800px; max-width: none; padding: 0 } p { text-indent: 1em; margin: .25em 0 }', meta: '<meta name="viewport" content="width=600, height=800"/>' }),
  ];
  for (const vp of [{ w: 1440, h: 900, phone: false }, { w: 390, h: 844, phone: true }]) {
    test(`ebook reader at ${vp.w}x${vp.h}: the text column is centred and plain paragraphs match across chapters, whatever the book's styles say`, async ({ browser }) => {
      test.setTimeout(60_000);
      const ctx = await browser.newContext({ storageState: ADMIN_STATE_PATH, viewport: { width: vp.w, height: vp.h }, hasTouch: vp.phone, isMobile: vp.phone });
      try {
        await stubGoogleFonts(ctx);
        const page = await ctx.newPage();
        const post = await pickIdentityPost(page);
        const [book] = await pickAssetsByExtension(page, [/^epub$/i]);
        await routePost(page, post.id, (b) => {
          b.members = b.members.slice(0, 1);
          b.members[0].asset = { ...book, title: 'Page book' };
          b.members[0].asset_id = book.id;
          b.cover_asset_id = book.id;
        });
        await page.route((u) => u.pathname.startsWith(`/api/v1/assets/${book.id}/epub/chapters/`), (r) => {
          const n = Number(new URL(r.request().url()).pathname.split('/').pop());
          return r.fulfill({ status: 200, contentType: 'text/html; charset=utf-8', body: BOOK_PAGES[Math.min(n, 2)] });
        });
        await page.goto(`/?post=${post.id}`);
        const dialog = page.getByTestId('asset-playlist');
        await expect(dialog).toHaveAttribute('open', '');
        const frame = dialog.frameLocator('iframe[sandbox="allow-same-origin"]');
        const measure = async (n: number, where: string) => {
          await expect(frame.locator('#head')).toHaveText(`Chapter ${n}`, { timeout: 20_000 });
          const f = await frame.locator('body').evaluate((body) => {
            const pane = document.documentElement.clientWidth;
            const css = (el: Element) => getComputedStyle(el);
            const at = (id: string) => document.getElementById(id)!;
            /** Left and right edges of each full line of a paragraph. */
            const lines = (el: Element) => {
              const r = document.createRange();
              r.selectNodeContents(el);
              return Array.from(r.getClientRects()).slice(0, -1).map((x) => [x.left, x.right]);
            };
            const text = (el: Element) => { const r = document.createRange(); r.selectNodeContents(el); const b = r.getBoundingClientRect(); return [b.left, pane - b.right]; };
            const b = css(body);
            const box = body.getBoundingClientRect();
            const column = body.clientWidth - parseFloat(b.paddingLeft) - parseFloat(b.paddingRight);
            const plain = [document.querySelector('.pfirst')!, at('prose')];
            const style = (el: Element) => { const s = css(el); return [s.fontFamily, s.fontSize, s.lineHeight, s.textIndent, s.marginTop, s.marginRight, s.marginBottom, s.marginLeft].join(' | '); };
            /** How many of a heading's words are split over two lines. */
            const splitWords = (el: Element) => {
              const t = el.firstChild as Text;
              return Array.from(t.data.matchAll(/\S+/g)).filter((m) => {
                const r = document.createRange();
                r.setStart(t, m.index);
                r.setEnd(t, m.index + m[0].length);
                return new Set(Array.from(r.getClientRects()).map((x) => Math.round(x.top))).size > 1;
              }).length;
            };
            const title = css(at('title'));
            const ends = plain.flatMap((el) => lines(el).map((l) => Math.round(l[1])));
            return {
              pane, column, sideways: document.documentElement.scrollWidth - pane,
              gutters: [box.left + parseFloat(b.paddingLeft), pane - box.right + parseFloat(b.paddingRight)],
              plain: plain.map(style), starts: Array.from(new Set(plain.flatMap((el) => lines(el).map((l) => Math.round(l[0]))))),
              ragged: new Set(ends).size, body: [b.fontFamily, b.fontSize],
              centred: text(at('centred')), incentred: text(at('incentred')), headSize: css(at('head')).fontSize,
              title: { split: splitWords(at('title')), px: parseFloat(title.fontSize) * parseFloat(title.zoom || '1'), spacing: title.letterSpacing }, head: css(at('head')).textAlign,
              right: css(at('right')).textAlign, em: css(at('em')).fontStyle, poem: [parseFloat(css(at('poem')).marginLeft), css(at('poem')).fontSize],
              quoted: at('quoted').getBoundingClientRect().left, gap: css(at('gap')).marginTop, cell: css(at('cell')).marginBottom,
              rtl: css(at('rtl')).direction, stars: [parseFloat(css(at('stars')).marginLeft), at('stars').getBoundingClientRect().height / parseFloat(css(at('stars')).lineHeight), pane - text(at('stars'))[1]], prose: css(at('prose')).color, text: b.color, link: css(at('link')).color,
            };
          });
          console.log('EBOOK-PAGE', `${vp.w}x${vp.h}`, where, JSON.stringify(f));
          return f;
        };
        type Facts = Awaited<ReturnType<typeof measure>>;
        const check = (f: Facts, where: string, want: { size: number; rem: number }) => {
          expect(Math.abs(f.gutters[0] - f.gutters[1]), `${where}: the column is off centre`).toBeLessThanOrEqual(1);
          expect(f.gutters[0], `${where}: no gutter`).toBeGreaterThanOrEqual(16);
          expect(f.column, `${where}: not the chosen reading width`).toBeCloseTo(Math.min(want.rem * 16, f.pane - 48), 0);
          expect(f.sideways, `${where}: the page scrolls sideways`).toBeLessThanOrEqual(0);
          // Ordinary paragraphs: one look, the reader's font and size.
          expect(new Set(f.plain).size, `${where}: plain paragraphs differ`).toBe(1);
          expect(f.plain[0], where).toBe([f.body[0], `${want.size}px`, `${Math.round(want.size * 17) / 10}px`, '0px', '0px', '0px', `${want.size}px`, '0px'].join(' | '));
          expect(f.starts, `${where}: lines start in different places`).toHaveLength(1);
          expect(f.ragged, `${where}: text is still stretched to both edges`).toBeGreaterThan(1);
          // What the book means by its styles stays.
          for (const [what, g] of [['a centred line', f.centred], ['a centred block', f.incentred]] as const) {
            expect(Math.abs(g[0] - g[1]), `${where}: ${what} is off centre`).toBeLessThanOrEqual(2);
          }
          expect([f.head, f.right, f.em, f.rtl], where).toEqual(['center', 'right', 'italic', 'rtl']);
          expect(parseFloat(f.headSize), `${where}: the heading lost its size`).toBeCloseTo(want.size * 1.5, 0);
          // A large spaced-out book title: as the book has it where there is
          // room, smaller on a phone so its words stay whole.
          expect(f.title.split, `${where}: a title word is split over two lines`).toBe(0);
          expect(f.title.px, `${where}: the title is no larger than the chapter heading`).toBeGreaterThan(parseFloat(f.headSize));
          if (!vp.phone) expect([f.title.px, f.title.spacing], `${where}: the title changed on a wide page`).toEqual([want.size * 3, `${Math.round(want.size * 36) / 100}px`]);
          expect(f.poem[0], `${where}: verse lost its margin`).toBeGreaterThan(20);
          expect(f.poem[1], `${where}: verse lost its size`).toBe(`${Math.round(want.size * 9) / 10}px`);
          expect(f.quoted, `${where}: the quotation lost its margin`).toBeGreaterThan(f.gutters[0] + 20);
          expect(parseFloat(f.gap), `${where}: the section break closed up`).toBeCloseTo(want.size * 2, 0);
          // A scene break of asterisks held together by non-breaking spaces:
          // one row where it fits, wrapped (not cut off) where it does not.
          expect(f.stars[0], `${where}: the scene break lost its margin`).toBeCloseTo(f.column / 4, 0);
          expect(f.stars[1], `${where}: the scene break's rows`).toBeCloseTo(vp.phone ? 2 : 1, 1);
          expect(f.stars[2], `${where}: the scene break runs past the column`).toBeLessThanOrEqual(f.pane - f.gutters[1] + 1);
          expect(f.prose, `${where}: a bookmark anchor paints its paragraphs as links`).toBe(f.text);
          expect(f.link, `${where}: links lost their colour`).not.toBe(f.text);
        };
        const next = dialog.getByRole('button', { name: 'Next chapter' });
        const previous = dialog.getByRole('button', { name: 'Previous chapter' });
        const press = (b: import('@playwright/test').Locator) => (vp.phone ? b.tap() : b.click());

        const one = await measure(1, 'chapter 1');
        check(one, 'chapter 1', { size: 18, rem: 56 });
        await press(next);
        const two = await measure(2, 'chapter 2');
        check(two, 'chapter 2', { size: 18, rem: 56 });
        expect(two.plain[0], 'the two chapters set prose differently').toBe(one.plain[0]);
        expect(two.gutters).toEqual(one.gutters);

        // The fixed-layout page keeps its own geometry.
        await press(next);
        const fixed = await measure(3, 'fixed layout');
        expect(fixed.gutters[0], 'a fixed-layout page was moved').toBeCloseTo(0, 0);
        expect(fixed.column, 'a fixed-layout page was resized').toBeCloseTo(600, 0);
        expect([fixed.title.px, fixed.title.spacing], 'a fixed-layout title was restyled').toEqual([54, '6.48px']);
        await press(previous);
        await measure(2, 'chapter 2 again');

        if (vp.phone) {
          await page.setViewportSize({ width: 320, height: 740 });
          await expect.poll(() => frame.locator('body').evaluate(() => innerWidth)).toBe(320);
          check(await measure(2, 'at 320px'), 'at 320px', { size: 18, rem: 56 });
        } else {
          // More room with the panel closed, and still centred.
          const toggle = dialog.getByTestId('viewer-actions').getByRole('button', { name: /^(Show|Hide) panel/ });
          await toggle.click();
          await expect(dialog.locator('aside[aria-label="Asset tools"]')).toHaveCount(0);
          const wide = await measure(2, 'panel closed');
          expect(wide.pane, 'the reader did not grow').toBeGreaterThan(two.pane + 100);
          check(wide, 'panel closed', { size: 18, rem: 56 });
          await toggle.click();

          // The reader's own settings win over the book, in both chapters.
          await dialog.getByTestId('viewer-more-trigger').click();
          await dialog.getByTestId('viewer-more-panel').getByRole('menuitem', { name: 'Reader' }).click();
          await dialog.getByLabel('Column width').fill('40');
          await dialog.getByLabel('Font size').fill('24');
          await dialog.getByRole('button', { name: 'Serif' }).click();
          await expect(frame.locator('body')).toHaveCSS('font-size', '24px');
          await expect(frame.locator('body')).toHaveCSS('font-family', /Palatino/);
          const set = await measure(2, 'settings');
          check(set, 'settings', { size: 24, rem: 40 });
          await press(previous);
          check(await measure(1, 'settings, chapter 1'), 'settings, chapter 1', { size: 24, rem: 40 });
        }
      } finally {
        await closeOwnedContext(ctx);
      }
    });
  }
  for (const [lang, name, prev, next] of [
    ['es', 'Recursos', 'Recurso anterior', 'Recurso siguiente'],
    ['fr', 'Ressources', 'Ressource précédente', 'Ressource suivante'],
  ] as const) {
    test(`#513 asset navigation in ${lang} at 320x568: the group and its buttons are translated, fit and work`, async ({ browser }) => {
      const ctx = await browser.newContext({ storageState: ADMIN_STATE_PATH, viewport: { width: 320, height: 568 }, hasTouch: true, isMobile: true });
      try {
        await stubGoogleFonts(ctx);
        const page = await ctx.newPage();
        // The account language, for this browser context only.
        await page.route((u) => u.pathname === '/api/v1/auth/me', async (route) => {
          const r = await route.fetch();
          await route.fulfill({ response: r, json: { ...(await r.json()), language: lang } });
        });
        await page.route((u) => /^\/api\/v1\/users\/[^/]+$/.test(u.pathname), (route) => (route.request().method() === 'PATCH' ? route.fulfill({ status: 200, json: {} }) : route.continue()));
        const { id, titles: [t0, t1] } = await pickImagePair(page);
        await routePost(page, id, () => {});
        await page.goto(`/?post=${id}`);
        const dialog = page.getByTestId('asset-playlist');
        const group = dialog.getByRole('group', { name, exact: true });
        await expect(group).toBeVisible();
        await expect.poll(async () => (await titleTexts(dialog)).primary).toBe(t0);
        const b = (await group.boundingBox())!;
        expect(b.x).toBeGreaterThanOrEqual(0);
        expect(b.x + b.width).toBeLessThanOrEqual(320);
        expect(b.height, 'the label wraps').toBeLessThanOrEqual(37);
        await group.getByRole('button', { name: next }).tap();
        await expect.poll(async () => (await titleTexts(dialog)).primary).toBe(t1);
        await group.getByRole('button', { name: prev }).tap();
        await expect.poll(async () => (await titleTexts(dialog)).primary).toBe(t0);
        await expect(group.getByRole('button', { name: prev })).toBeDisabled();
      } finally {
        await closeOwnedContext(ctx);
      }
    });
  }
  test('#513 a post with one asset has no Assets group', async ({ browser }) => {
    const ctx = await browser.newContext({ storageState: ADMIN_STATE_PATH, viewport: { width: 1440, height: 900 } });
    try {
      const page = await ctx.newPage();
      const { id, titles: [t0] } = await pickImagePair(page);
      await routePost(page, id, (b) => { b.members = b.members.slice(0, 1); });
      await page.goto(`/?post=${id}`);
      const dialog = page.getByTestId('asset-playlist');
      await expect.poll(async () => (await titleTexts(dialog)).primary).toBe(t0);
      await expect(dialog.getByRole('button', { name: /^(Previous|Next) asset$/ })).toHaveCount(0);
      await expect(dialog.getByTestId('viewer-asset-nav')).toHaveCount(0);
    } finally {
      await closeOwnedContext(ctx);
    }
  });

  test('#513 viewport tool pills: video, audio and image assets have none, panel open or closed', async ({ browser }) => {
    test.setTimeout(60_000);
    const ctx = await browser.newContext({ storageState: ADMIN_STATE_PATH, viewport: { width: 1440, height: 900 } });
    try {
      await stubGoogleFonts(ctx);
      const page = await ctx.newPage();
      const assets = await pickAssetsByExtension(page, [/^(mp4|webm|mov)$/i, /^(mp3|wav|ogg|flac|m4a)$/i, /^(jpe?g|webp)$/i]);
      for (const a of assets) {
        await page.goto(`/assets/${a.id}`);
        const dialog = page.getByTestId('asset-playlist');
        await expect(dialog).toHaveAttribute('open', '');
        await expect(dialog.getByTestId('viewer-title')).toBeVisible();
        const toggle = dialog.getByTestId('viewer-actions').getByRole('button', { name: /^(Show|Hide) panel/ });
        await expect(toggle).toBeVisible();
        for (let i = 0; i < 2; i++) {
          await expect(dialog.getByTestId('viewer-tool-pill'), `${a.file_extension}: a pill without a tool`).toHaveCount(0);
          await toggle.click();
          await page.waitForTimeout(300);
        }
      }
    } finally {
      await closeOwnedContext(ctx);
    }
  });

  // #1828 title spacing. The primary title used to keep a 10rem minimum
  // width, so a name narrower than that left the rest of it blank before
  // its context ("Moth" sat about 120px from "in {post}" on a desktop),
  // and on a phone the blank squeezed the context down to "i…". These
  // cases measure the painted glyphs, not the style: the primary is as
  // wide as its text up to the whole title area, the context starts one
  // normal gap after it, and the context gets whatever room is left.
  const SPACING_VIEWPORTS = [
    { name: '1440x900', width: 1440, height: 900, touch: false },
    { name: '844x390 touch', width: 844, height: 390, touch: true },
    { name: '390x844 touch', width: 390, height: 844, touch: true },
    { name: '320x740 touch', width: 320, height: 740, touch: true },
  ];
  const LONG_TITLE =
    'Harbor study at first light over still water, final colour pass for the opening sequence, revision twelve, approved for the reference board and the print set';

  /** Where the title's text is really painted, from Range rectangles. */
  async function titleSpacing(dialog: import('@playwright/test').Locator) {
    return dialog.getByTestId('viewer-title').evaluate((area) => {
      const primary = area.querySelector('[data-testid="viewer-title-primary"]')!;
      const secondary = area.querySelector('[data-testid="viewer-title-secondary"]');
      const glyphs = (el: Element) => {
        const rects: DOMRect[] = [];
        const walk = document.createTreeWalker(el, NodeFilter.SHOW_TEXT);
        while (walk.nextNode()) {
          const node = walk.currentNode as Text;
          for (let i = 0; i < node.length; i += 1) {
            if (/\s/.test(node.data[i])) continue;
            const r = document.createRange();
            r.setStart(node, i);
            r.setEnd(node, i + 1);
            rects.push(r.getBoundingClientRect());
          }
        }
        return { left: rects[0].left, right: rects[rects.length - 1].right };
      };
      const p = primary.getBoundingClientRect();
      const pg = glyphs(primary);
      const s = secondary?.getBoundingClientRect() ?? null;
      const sg = secondary ? glyphs(secondary) : null;
      const label = document.querySelector('[data-testid="viewer-header"] [data-testid="viewer-ai-provenance"]');
      return {
        area: area.getBoundingClientRect().width,
        areaRight: area.getBoundingClientRect().right,
        gap: parseFloat(getComputedStyle(area).columnGap),
        primaryWidth: p.width,
        primaryText: pg.right - pg.left,
        secondaryWidth: s?.width ?? null,
        secondaryText: sg ? sg.right - sg.left : null,
        // Last painted glyph of the title to the first of its context.
        painted: sg ? sg.left - Math.min(pg.right, p.right) : null,
        labelLeft: label?.getBoundingClientRect().left ?? null,
        pageOverflow: document.documentElement.scrollWidth - document.documentElement.clientWidth,
      };
    });
  }

  /** The allocation every header shares, whatever its title and width. */
  async function expectTitleSpacing(dialog: import('@playwright/test').Locator, what: string) {
    const m = await titleSpacing(dialog);
    const g = await headerGeometry(dialog);
    console.log('TITLE-SPACING', what, JSON.stringify(m));
    const near = (got: number, want: number, msg: string) =>
      expect(Math.abs(got - want), `${what}: ${msg} (got ${got}, want ${want})`).toBeLessThanOrEqual(1.5);
    near(m.primaryWidth, Math.min(m.primaryText, m.area), 'the title is as wide as its text, up to the title area');
    if (m.secondaryWidth !== null) {
      const left = Math.max(0, m.area - m.primaryWidth - m.gap);
      near(m.secondaryWidth, Math.min(m.secondaryText!, left), 'the context gets the room the title leaves');
      if (left > 0) near(m.painted!, m.gap, 'one normal gap between the title and its context');
    }
    if (m.labelLeft !== null) {
      expect(m.labelLeft, `${what}: the AI label overlaps the title area`).toBeGreaterThanOrEqual(m.areaRight);
    }
    expect(g.sameRow, `${what}: the title and the actions are not on one row`).toBe(true);
    expect(g.height, `${what}: the header is not a single slim row`).toBeLessThanOrEqual(50);
    expect(g.scrollWidth, `${what}: the header overflows`).toBeLessThanOrEqual(g.clientWidth);
    expect(m.pageOverflow, `${what}: the page overflows`).toBeLessThanOrEqual(0);
    expect(g.smallestTarget, `${what}: a header control is smaller than 36px`).toBeGreaterThanOrEqual(36);
    return { ...m, clipped: m.primaryText > m.primaryWidth + 0.5 };
  }

  for (const vp of SPACING_VIEWPORTS) {
    test(`#1828 title spacing at ${vp.name}, post: a short name sits beside its context, a long one ellipsizes, and the whiteboard leads with the post`, async ({ browser }) => {
      const ctx = await browser.newContext({
        storageState: ADMIN_STATE_PATH,
        viewport: { width: vp.width, height: vp.height },
        hasTouch: vp.touch,
        isMobile: vp.touch,
      });
      try {
        await stubGoogleFonts(ctx);
        const page = await ctx.newPage();
        // The viewer reopens the last side tool; start every load on Details
        // so a whiteboard opened below does not come back with the next post.
        await page.addInitScript(() => localStorage.setItem('aa.viewer.activeTool', 'details'));
        const post = await pickIdentityPost(page);
        // Titles only, in this browser only: every other field is served.
        const served = { post: 'Evening set', first: 'Moth', second: 'Lantern', ai: false };
        await routePost(page, post.id, (b) => {
          b.title = served.post;
          b.members[0].asset!.title = served.first;
          b.members[1].asset!.title = served.second;
          if (served.ai) for (const m of b.members) if (m.asset) (m.asset as { ai_provenance?: string }).ai_provenance = 'generated';
        });
        const dialog = page.getByTestId('asset-playlist');
        const open = async (next: Partial<typeof served>) => {
          Object.assign(served, next);
          await page.goto(`/?post=${post.id}`);
          await expect(dialog).toHaveAttribute('open', '');
          await expect.poll(async () => (await titleTexts(dialog)).primary).toBe(served.first.trim());
          await page.evaluate(() => document.fonts.ready.then(() => undefined));
        };

        await open({});
        const short = await expectTitleSpacing(dialog, `${vp.name} short`);
        expect(short.clipped, 'a short name is painted whole').toBe(false);
        expect(await titleTexts(dialog)).toMatchObject({ primary: 'Moth', secondary: 'in Evening set' });
        await expect(dialog).toHaveAccessibleName('Moth in Evening set');

        // Stepping to the next member keeps the spacing.
        await page.keyboard.press('ArrowDown');
        await expect.poll(async () => (await titleTexts(dialog)).primary).toBe('Lantern');
        await expectTitleSpacing(dialog, `${vp.name} next member`);

        // Trailing whitespace, ordinary or non-breaking, changes nothing.
        await open({ first: 'Moth \u00a0 ' });
        const trailing = await expectTitleSpacing(dialog, `${vp.name} trailing whitespace`);
        expect(Math.abs(trailing.painted! - short.painted!)).toBeLessThanOrEqual(0.5);

        await open({ first: 'Moth', ai: true });
        await expect(dialog.getByTestId('viewer-ai-provenance')).toBeVisible();
        await expectTitleSpacing(dialog, `${vp.name} AI label`);

        // A long name takes the area; the context gives way first, and the
        // full text stays in the DOM, the tooltip and the dialog's name.
        await open({ first: LONG_TITLE, ai: false });
        const long = await expectTitleSpacing(dialog, `${vp.name} long`);
        expect(long.clipped, 'the long name is wider than the title area').toBe(true);
        expect(await titleTexts(dialog)).toMatchObject({ primary: LONG_TITLE, secondary: 'in Evening set' });
        await expect(dialog.getByTestId('viewer-title-primary')).toHaveAttribute('title', LONG_TITLE);
        await expect(dialog.getByTestId('viewer-title-secondary')).toHaveAttribute('title', 'Evening set');
        await expect(dialog).toHaveAccessibleName(`${LONG_TITLE} in Evening set`);

        // The whiteboard belongs to the post, so the post's title leads.
        for (const title of ['Dusk', LONG_TITLE]) {
          await open({ first: 'Moth', post: title });
          await dialog.getByTestId('viewer-more-trigger').click();
          await dialog.getByTestId('viewer-more-panel').getByRole('menuitem', { name: 'Whiteboard' }).click();
          await expect.poll(async () => (await titleTexts(dialog)).primary).toBe(title);
          expect((await titleTexts(dialog)).secondary).toMatch(/^·\s*Whiteboard$/);
          await expect(dialog.getByTestId('viewer-title-primary')).toHaveAttribute('title', title);
          const wb = await expectTitleSpacing(dialog, `${vp.name} whiteboard ${title === LONG_TITLE ? 'long' : 'short'}`);
          expect(wb.clipped).toBe(title === LONG_TITLE);
        }
      } finally {
        await closeOwnedContext(ctx);
      }
    });

    test(`#1828 title spacing at ${vp.name}, standalone: type and size follow a short file name, a long one ellipsizes`, async ({ browser }) => {
      const ctx = await browser.newContext({
        storageState: ADMIN_STATE_PATH,
        viewport: { width: vp.width, height: vp.height },
        hasTouch: vp.touch,
        isMobile: vp.touch,
      });
      try {
        await stubGoogleFonts(ctx);
        const page = await ctx.newPage();
        const list = await page.request.get('/api/v1/posts?limit=20');
        const a = (((await list.json()).items ?? []) as Array<{ members?: Array<{ restricted?: boolean; asset?: { id: string; file_extension?: string; preview_available?: boolean } }> }>)
          .flatMap((p) => p.members ?? [])
          .find((m) => !m.restricted && m.asset?.preview_available && ['jpg', 'jpeg', 'png'].includes((m.asset.file_extension ?? '').toLowerCase()))?.asset;
        expect(a, 'no readable seeded raster among the newest 20 posts').toBeTruthy();
        const ext = a!.file_extension!.toLowerCase();
        const served = { title: '', ai: 'none' };
        await page.route((u) => u.pathname === `/api/v1/assets/${a!.id}`, async (route) => {
          if (route.request().method() !== 'GET') return route.continue();
          const r = await route.fetch();
          await route.fulfill({ response: r, json: { ...(await r.json()), title: served.title, ai_provenance: served.ai } });
        });
        const dialog = page.getByTestId('asset-playlist');
        for (const c of [
          { what: 'short', title: 'Moth', ai: 'none', shown: `Moth.${ext}`, clipped: false },
          { what: 'already named', title: `Moth.${ext}  `, ai: 'none', shown: `Moth.${ext}`, clipped: false },
          { what: 'AI label', title: 'Moth', ai: 'generated', shown: `Moth.${ext}`, clipped: null },
          { what: 'long', title: LONG_TITLE, ai: 'none', shown: `${LONG_TITLE}.${ext}`, clipped: true },
        ]) {
          Object.assign(served, { title: c.title, ai: c.ai });
          await page.goto(`/assets/${a!.id}`);
          await expect(dialog).toHaveAttribute('open', '');
          await expect.poll(async () => (await titleTexts(dialog)).primary).toBe(c.shown);
          await expect(dialog.getByTestId('viewer-title-secondary')).toContainText(ext.toUpperCase());
          if (c.ai === 'generated') await expect(dialog.getByTestId('viewer-ai-provenance')).toBeVisible();
          await page.evaluate(() => document.fonts.ready.then(() => undefined));
          const m = await expectTitleSpacing(dialog, `${vp.name} standalone ${c.what}`);
          if (c.clipped !== null) expect(m.clipped, `${c.what}: painted whole or ellipsized`).toBe(c.clipped);
          await expect(dialog.getByTestId('viewer-title-primary')).toHaveAttribute('title', c.shown);
        }
      } finally {
        await closeOwnedContext(ctx);
      }
    });
  }

  test('#1828 at 390px: member identity follows ↓, More stays on screen, and arrow and Escape keep their scope', async ({
    page,
  }) => {
    await page.setViewportSize({ width: 390, height: 844 });
    // The clipboard API exists only in a secure context. CI serves this
    // suite over plain HTTP (http://app.aa:8080), where navigator.clipboard
    // is undefined; there, and only there, this case installs a page-local
    // stand-in so Copy link's real activation is still observed. A secure
    // origin (localhost, 127.0.0.1, https) keeps the native clipboard.
    await page.addInitScript(() => {
      if (window.isSecureContext) return;
      let text = '';
      Object.defineProperty(navigator, 'clipboard', {
        configurable: true,
        value: {
          writeText: async (t: string) => {
            text = String(t);
          },
          readText: async () => text,
        },
      });
    });
    const post = await pickLongTitledPost(page);
    await page.goto(`/?post=${post.id}`);
    const dialog = page.getByTestId('asset-playlist');
    await expect(dialog).toHaveAttribute('open', '');
    const secure = await page.evaluate(() => window.isSecureContext);
    test.info().annotations.push({
      type: 'clipboard',
      description: secure ? 'native (secure context)' : 'page-local stand-in (plain HTTP origin)',
    });
    const header = dialog.getByTestId('viewer-header');
    await expect(header).toBeVisible();
    const g = await headerGeometry(dialog);
    expect(g.sameRow).toBe(true);
    expect(g.scrollWidth, 'the viewer header overflows horizontally').toBeLessThanOrEqual(g.clientWidth);
    const opening = await openingMember(page, post.id);
    const lead = opening.title !== '' && opening.title !== post.title ? opening.title : post.title;
    expect(g.primaryText).toBe(lead);
    expect(g.primaryTitle).toBe(lead);

    /** The member under the cursor: it leads the title row (#1828). */
    const member = async () => (await headerGeometry(dialog)).primaryText;
    const startMember = await member();
    expect(startMember, 'the header shows no current member').not.toBe('');

    // Keyboard reach to a real action in More that every viewer has.
    const more = dialog.getByTestId('viewer-more-trigger');
    await more.focus();
    await page.keyboard.press('Enter');
    const panel = dialog.getByTestId('viewer-more-panel');
    await expect(panel).toBeVisible();
    const box = (await panel.boundingBox())!;
    expect(box.x, 'the More menu opens off the left edge').toBeGreaterThanOrEqual(0);
    expect(box.x + box.width, 'the More menu opens off the right edge').toBeLessThanOrEqual(390);

    // ↓ inside the menu moves through the MENU and leaves the member.
    const focusedIndex = () =>
      panel.evaluate((p) =>
        Array.from(p.querySelectorAll('[role="menuitem"]')).indexOf(
          document.activeElement as Element,
        ),
      );
    await expect.poll(focusedIndex, { message: 'More did not focus its first item' }).toBe(0);
    await page.keyboard.press('ArrowDown');
    await expect.poll(focusedIndex, { message: 'ArrowDown did not move within More' }).toBe(1);
    expect(await member(), 'ArrowDown inside More changed the member').toBe(startMember);

    // Escape closes MORE, not the viewer, and focus returns to More.
    await page.keyboard.press('Escape');
    await expect(panel).toHaveCount(0);
    await expect(more).toBeFocused();
    await expect(dialog, 'Escape in More closed the whole viewer').toHaveAttribute('open', '');
    expect(await member()).toBe(startMember);

    await page.keyboard.press('Enter');
    await expect(panel).toBeVisible();

    const copy = panel.getByRole('menuitem', { name: 'Copy link' });
    for (let i = 0; i < 20; i += 1) {
      if (await copy.evaluate((el) => el === document.activeElement)) break;
      await page.keyboard.press('ArrowDown');
    }
    await expect(copy, 'Copy link was not reachable with the arrow keys').toBeFocused();
    // Activate it for real: the link lands on the clipboard, the menu
    // closes and focus returns to More. (Not Escape: Escape inside a
    // viewer menu also reaches the playlist's own Escape handler.)
    await page.context().grantPermissions(['clipboard-read', 'clipboard-write']);
    await page.keyboard.press('Enter');
    await expect(panel).toHaveCount(0);
    await expect(more).toBeFocused();
    await expect
      .poll(() => page.evaluate(() => navigator.clipboard.readText()))
      .toBe(page.url());

    // With the menu CLOSED the viewer's own keys still work: ↓ from the
    // (collapsed) More trigger moves to the next member, and the header's
    // member text follows.
    await expect(more).toHaveAttribute('aria-expanded', 'false');
    await page.keyboard.press('ArrowDown');
    await expect
      .poll(member, { message: 'ArrowDown outside a menu no longer changes the member' })
      .not.toBe(startMember);

    // The maximized window contract is unchanged: Escape in More closes
    // only More (the modal dialog stays open and modal), and Escape
    // outside a menu still closes the viewer.
    // On the phone layout Maximize lives in More's View section (#1828).
    await more.click();
    await panel.getByTestId('viewer-menu-maximize').click();
    await expect.poll(() => dialog.evaluate((d) => d.matches(':modal'))).toBe(true);
    await more.focus();
    await page.keyboard.press('Enter');
    await expect(panel).toBeVisible();
    await page.keyboard.press('Escape');
    await expect(panel).toHaveCount(0);
    await expect(dialog).toHaveAttribute('open', '');
    expect(await dialog.evaluate((d) => d.matches(':modal'))).toBe(true);
    await page.keyboard.press('Escape');
    await expect(dialog, 'Escape outside a menu no longer closes the viewer').not.toHaveAttribute(
      'open',
      '',
    );
  });
});

// #1828 — what the standalone viewer says when it has no preview.
//
// Driven by intercepting ONE request: the exact standalone asset read,
// GET /api/v1/assets/{id}. Its real response is fetched and only the
// fields under test are changed (preview_available, processing_status,
// file_hash, restricted), so every other field is the seeded asset's
// own. Sidebar, card and variant traffic is never touched, and the
// byte-request assertions name the asset's exact /file and /variants
// paths, so other traffic cannot satisfy or mask them.
test.describe('UI-15 #1828 viewer preview states (standalone)', () => {
  const EN = {
    preparing: 'Preparing the preview',
    unavailable: 'Preview unavailable',
    noFile: 'No file attached',
    download: 'Download original',
  };

  /** A readable seeded raster with a servable preview, by predicate. */
  async function pickRaster(page: import('@playwright/test').Page): Promise<string> {
    const list = await page.request.get('/api/v1/posts?limit=20');
    expect(list.status()).toBe(200);
    const posts = ((await list.json()).items ?? []) as Array<{
      members?: Array<{
        restricted?: boolean;
        asset?: { id: string; file_extension?: string; file_hash?: string; preview_available?: boolean };
      }>;
    }>;
    for (const p of posts) {
      for (const m of p.members ?? []) {
        const a = m.asset;
        if (
          !m.restricted &&
          a?.file_hash &&
          a.preview_available &&
          ['jpg', 'jpeg', 'png'].includes((a.file_extension ?? '').toLowerCase())
        ) {
          return a.id;
        }
      }
    }
    throw new Error('no readable seeded JPG/PNG with a preview among the newest 20 posts');
  }

  /** Rewrite the exact standalone asset read; leave everything else. */
  async function patchAsset(
    page: import('@playwright/test').Page,
    id: string,
    patch: (a: Record<string, unknown>) => Record<string, unknown>,
  ) {
    await page.route(
      (url) => url.pathname === `/api/v1/assets/${id}`,
      async (route) => {
        if (route.request().method() !== 'GET') return route.continue();
        const res = await route.fetch();
        const body = (await res.json()) as Record<string, unknown>;
        await route.fulfill({ response: res, json: patch(body) });
      },
    );
  }

  /** Requests for this asset's bytes: its exact /file and /variants/*. */
  function watchBytes(page: import('@playwright/test').Page, id: string) {
    const seen: string[] = [];
    page.on('request', (r) => {
      const path = new URL(r.url()).pathname;
      if (path === `/api/v1/assets/${id}/file` || path.startsWith(`/api/v1/assets/${id}/variants/`)) {
        if (r.resourceType() === 'image' || r.resourceType() === 'media') seen.push(path);
      }
    });
    return seen;
  }

  test.beforeEach(async ({ page }) => {
    await page.setViewportSize({ width: 390, height: 844 });
  });

  test('an unmodified raster renders its image', async ({ page }) => {
    const id = await pickRaster(page);
    await page.goto(`/assets/${id}`);
    const img = page.locator(`[data-testid="asset-playlist"] img[src="/api/v1/assets/${id}/file"]`);
    await expect(img).toBeVisible();
    await expect.poll(() => img.evaluate((el: HTMLImageElement) => el.naturalWidth)).toBeGreaterThan(0);
    await expect(page.getByTestId('preview-state')).toHaveCount(0);
  });

  test('no servable preview and no job: unavailable, with the original', async ({ page }) => {
    const id = await pickRaster(page);
    await patchAsset(page, id, (a) => ({ ...a, preview_available: false, processing_status: 'ready' }));
    const bytes = watchBytes(page, id);
    await page.goto(`/assets/${id}`);
    const state = page.getByTestId('preview-state');
    await expect(state).toHaveAttribute('data-state', 'unavailable');
    await expect(state).toContainText(EN.unavailable);
    const dl = state.getByTestId('preview-state-download');
    await expect(dl).toHaveText(EN.download);
    await expect(dl).toHaveAttribute('href', `/api/v1/assets/${id}/file`);
    expect(bytes, 'the viewer requested bytes it said it would not show').toEqual([]);
  });

  test('processing pending: preparing, with the original', async ({ page }) => {
    const id = await pickRaster(page);
    await patchAsset(page, id, (a) => ({ ...a, preview_available: false, processing_status: 'pending' }));
    await page.goto(`/assets/${id}`);
    const state = page.getByTestId('preview-state');
    await expect(state).toHaveAttribute('data-state', 'preparing');
    await expect(state).toContainText(EN.preparing);
    await expect(state.getByTestId('preview-state-download')).toHaveAttribute(
      'href',
      `/api/v1/assets/${id}/file`,
    );
  });

  // The POST route maps each member through postSource, a separate
  // hand-written mapper from the standalone route's, so it gets its own
  // proof.
  //
  // Which member the viewer opens on is NOT members[0]: postSource puts
  // the cursor on `cover_asset_id` when it names a member. So the
  // intercept PINS the cover to the exact member it patches, and that
  // member is deliberately chosen at index 1 or later, so the case only
  // passes if the pinned cover, not position 0, decides what is shown.
  // Intercepts only GET /api/v1/posts/{id} for the chosen post.
  test('post route: a pending pinned-cover member shows preparing, with the original', async ({
    page,
  }) => {
    const list = await page.request.get('/api/v1/posts?limit=20');
    expect(list.status()).toBe(200);
    type Member = {
      asset_id: string;
      restricted?: boolean;
      asset?: {
        id: string;
        title?: string;
        file_extension?: string;
        file_hash?: string;
        preview_available?: boolean;
      };
    };
    const posts = ((await list.json()).items ?? []) as Array<{ id: string; members?: Member[] }>;
    const readableRaster = (m: Member) =>
      !m.restricted &&
      !!m.asset?.file_hash &&
      !!m.asset.preview_available &&
      (m.asset.title ?? '').trim().length > 0 &&
      ['jpg', 'jpeg', 'png'].includes((m.asset.file_extension ?? '').toLowerCase());
    let post: { id: string; members?: Member[] } | undefined;
    let target: Member | undefined;
    for (const p of posts) {
      const idx = (p.members ?? []).findIndex((m, i) => i >= 1 && readableRaster(m));
      if (idx >= 1) {
        post = p;
        target = p.members![idx];
        break;
      }
    }
    expect(
      target,
      'no post among the newest 20 has a titled, readable JPG/PNG with a preview at member index 1 or later; seed the instance',
    ).toBeTruthy();
    const memberId = target!.asset_id;
    const memberTitle = target!.asset!.title!.trim();
    expect(post!.members![0].asset_id, 'the chosen member must not be the first one').not.toBe(memberId);

    let patched = false;
    await page.route(
      (url) => url.pathname === `/api/v1/posts/${post!.id}`,
      async (route) => {
        if (route.request().method() !== 'GET') return route.continue();
        const res = await route.fetch();
        const body = (await res.json()) as { cover_asset_id?: string | null; members?: Member[] };
        body.cover_asset_id = memberId;
        for (const m of body.members ?? []) {
          if (m.asset_id === memberId && m.asset) {
            Object.assign(m.asset, { preview_available: false, processing_status: 'pending' });
            patched = true;
          }
        }
        await route.fulfill({ response: res, json: body });
      },
    );
    // The browse grid BEHIND the viewer legitimately loads post covers
    // (MasonryColumns' preview ladder: /variants/preview), so on this
    // route the byte check is the viewer's own: the image view's only
    // source is the exact /file, and no <img> inside the dialog may
    // point at this member.
    const fileRequests: string[] = [];
    page.on('request', (r) => {
      if (new URL(r.url()).pathname === `/api/v1/assets/${memberId}/file`) fileRequests.push(r.url());
    });
    await page.goto(`/?post=${post!.id}`);
    const dialog = page.getByTestId('asset-playlist');
    await expect(dialog).toHaveAttribute('open', '');
    const state = dialog.getByTestId('preview-state');
    await expect(state).toHaveAttribute('data-state', 'preparing');
    expect(patched, 'the intercept never saw the chosen member').toBe(true);
    await expect(state).toContainText(EN.preparing);

    // The viewer is on the PINNED member, not members[0]: the header's
    // current-member line names it, and the original is its exact /file.
    await expect(dialog.getByTestId('viewer-title')).toContainText(memberTitle);
    await expect(state.getByTestId('preview-state-download')).toHaveAttribute(
      'href',
      `/api/v1/assets/${memberId}/file`,
    );
    expect(fileRequests, 'the viewer requested the original it said it would not show').toEqual([]);
    expect(
      await dialog.evaluate(
        (d, id) => Array.from(d.querySelectorAll('img')).filter((i) => i.src.includes(`/api/v1/assets/${id}/`)).length,
        memberId,
      ),
      'an image inside the viewer points at the pending member',
    ).toBe(0);
  });

  test('a readable row with no file: no-file state and no download', async ({ page }) => {
    const id = await pickRaster(page);
    await patchAsset(page, id, (a) => ({ ...a, file_hash: null }));
    const bytes = watchBytes(page, id);
    await page.goto(`/assets/${id}`);
    const state = page.getByTestId('preview-state');
    await expect(state).toHaveAttribute('data-state', 'no_file');
    await expect(state).toContainText(EN.noFile);
    await expect(page.getByTestId('preview-state-download')).toHaveCount(0);
    expect(bytes).toEqual([]);
  });

  test('a restricted row keeps the refusal: no state card, no bytes, no title', async ({ page }) => {
    const id = await pickRaster(page);
    let title = '';
    await patchAsset(page, id, (a) => {
      title = String(a.title ?? '');
      return { id: a.id, restricted: true, owner_display_name: 'Fixture Owner' };
    });
    const bytes = watchBytes(page, id);
    await page.goto(`/assets/${id}`);
    await expect(page.getByTestId('request-access-open')).toBeVisible();
    await expect(page.getByTestId('preview-state')).toHaveCount(0);
    await expect(page.getByTestId('preview-state-download')).toHaveCount(0);
    expect(title, 'the seeded raster has no title, so the withheld-title check is vacuous').not.toBe('');
    await expect(page.getByTestId('asset-playlist')).not.toContainText(title);
    expect(bytes).toEqual([]);
  });
});

// #1828: the whiteboard on a plain http address. Browsers offer
// crypto.randomUUID only on https and localhost, so on http://host the
// first Whiteboard click threw, the page became "500 Internal Error", and
// the saved choice broke every post opened after it. A run against
// 127.0.0.1 has the function and cannot see that, so these contexts drop
// that one function before the app loads and keep getRandomValues.
//
// Each case draws on its own throwaway post, through the real controls and
// the real save. Seeded posts are only opened.
test.describe('UI-15 #1828 whiteboard ids', () => {
  const V4 = /^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$/;
  type MapNode = { id: string; label: string; children: MapNode[] };
  type Doc = { layers: Array<{ id: string; items: Array<{ kind: string; root?: MapNode }> }> };
  const mapNodes = (n: MapNode): MapNode[] => [n, ...n.children.flatMap(mapNodes)];
  const drawn = (doc: Doc) => doc.layers.flatMap((l) => l.items);

  for (const c of [
    { name: '1440x900, no randomUUID', width: 1440, height: 900, touch: false, native: false },
    { name: '390x844 touch, no randomUUID', width: 390, height: 844, touch: true, native: false },
    { name: "1440x900, the browser's own randomUUID", width: 1440, height: 900, touch: false, native: true },
  ]) {
    test(`${c.name}: opens, comes back with later posts, and draws, comments, maps and saves`, async ({ browser, request }) => {
      let postId = '';
      let assetId = '';
      const ctx = await browser.newContext({
        storageState: ADMIN_STATE_PATH,
        viewport: { width: c.width, height: c.height },
        hasTouch: c.touch,
        isMobile: c.touch,
      });
      try {
        // ---- Fixtures: this case's own post, and two seeded ones ----
        const title = `ui15-1828 ${Date.now().toString(36)}${Math.random().toString(36).slice(2, 6)}`;
        const up = await request.post('/api/v1/storage/objects', {
          data: Buffer.from(`ui15-1828 bytes for "${title}"`),
          headers: { 'Content-Type': 'application/octet-stream', 'X-Content-Type': 'text/plain' },
        });
        expect(up.status()).toBe(201);
        const a = await request.post('/api/v1/assets', {
          data: { title: `${title} file`, asset_type: 2, file_extension: 'txt', file_hash: (await up.json()).hash, original_filename: 'ui15-1828.txt' },
        });
        expect(a.status()).toBe(201);
        assetId = String((await a.json()).id);
        const p = await request.post('/api/v1/posts', {
          data: { title, description: 'ui15-1828', visibility: 'org-only', members: [{ asset_id: assetId }] },
        });
        expect(p.status()).toBe(201);
        postId = String((await p.json()).id);
        const seeded = (((await (await request.get('/api/v1/posts?limit=50')).json()).items ?? []) as Array<{ id: string; title?: string; members?: Array<{ restricted?: boolean; asset?: unknown }> }>)
          .filter((x) => (x.title ?? '').trim() !== '' && !(x.title ?? '').startsWith('ui15-') && (x.members ?? []).length > 0 && x.members!.every((m) => !m.restricted && !!m.asset))
          .slice(0, 2);
        expect(seeded.length, 'two titled, readable posts are needed; seed the instance').toBe(2);

        // ---- The browser under test ----
        const page = await ctx.newPage();
        const failures: string[] = [];
        page.on('pageerror', (e) => failures.push(String(e)));
        page.on('console', (m) => {
          if (m.type() === 'error' && /TypeError|randomUUID/.test(m.text())) failures.push(m.text());
        });
        await page.addInitScript((native) => {
          let n = 0;
          if (native) {
            // Stands in for the browser's function, on http and https alike,
            // with ids the save can be checked against.
            Object.defineProperty(Crypto.prototype, 'randomUUID', {
              configurable: true,
              value: () => `00000000-0000-4000-8000-${(n += 1).toString(16).padStart(12, '0')}`,
            });
          } else {
            delete (Crypto.prototype as { randomUUID?: unknown }).randomUUID;
          }
        }, c.native);
        const dialog = page.getByTestId('asset-playlist');
        const surface = page.locator('#aa-whiteboard-surface');
        const sheet = page.locator('[role="dialog"][data-variant="sheet"]');
        // The tool panel: a sheet on a phone, the side pane on a desktop.
        const panel = c.touch ? sheet : dialog;
        const showPanel = async () => {
          if (!c.touch) return;
          await dialog.getByTestId('viewer-more-trigger').click();
          await dialog.getByTestId('viewer-more-panel').getByRole('menuitem', { name: 'Whiteboard' }).click();
          await expect(sheet).toBeVisible();
        };
        const hidePanel = async () => {
          if (!c.touch) return;
          await sheet.getByRole('button', { name: 'Close' }).click();
          await expect(sheet).toHaveCount(0);
        };
        const pickCanvasTool = async (name: string | RegExp) => {
          await showPanel();
          const tool = panel.getByRole('button', { name, exact: true });
          await tool.click();
          await expect(tool).toHaveAttribute('aria-pressed', 'true');
          await hidePanel();
        };

        // ---- One pick opens it, and it comes back with the next posts ----
        await page.goto(`/?post=${postId}`);
        await expect(dialog.getByTestId('viewer-title-primary')).toBeVisible();
        expect(await page.evaluate(() => [typeof crypto.randomUUID, typeof crypto.getRandomValues])).toEqual([
          c.native ? 'function' : 'undefined',
          'function',
        ]);
        await dialog.getByTestId('viewer-more-trigger').click();
        await dialog.getByTestId('viewer-more-panel').getByRole('menuitem', { name: 'Whiteboard' }).click();
        await expect(surface).toBeVisible();
        for (const next of [...seeded.map((x) => ({ id: x.id, title: x.title!.trim() })), { id: postId, title }]) {
          await page.goto(`/?post=${next.id}`);
          await expect(surface, `the whiteboard did not come back with "${next.title}"`).toBeVisible();
          await expect(dialog.getByTestId('viewer-title-primary')).toHaveText(next.title);
        }
        expect(await page.evaluate(() => localStorage.getItem('aa.viewer.activeTool'))).toBe('whiteboard');
        if (await sheet.count()) await hidePanel();

        // ---- Draw a stroke, then pick it up again ----
        const box = (await surface.boundingBox())!;
        const at = (fx: number, fy: number) => ({ x: Math.round(box.x + box.width * fx), y: Math.round(box.y + box.height * fy) });
        const from = at(0.2, 0.45);
        const to = at(0.45, 0.45);
        if (c.touch) {
          const cdp = await ctx.newCDPSession(page);
          const touch = (type: 'touchStart' | 'touchMove' | 'touchEnd', pt?: { x: number; y: number }) =>
            cdp.send('Input.dispatchTouchEvent', { type, touchPoints: pt ? [{ ...pt, id: 1 }] : [] });
          await touch('touchStart', from);
          for (let i = 1; i <= 8; i += 1) await touch('touchMove', { x: Math.round(from.x + ((to.x - from.x) * i) / 8), y: from.y });
          await touch('touchEnd');
        } else {
          await page.mouse.move(from.x, from.y);
          await page.mouse.down();
          await page.mouse.move(to.x, to.y, { steps: 8 });
          await page.mouse.up();
        }
        const press = (pt: { x: number; y: number }) => (c.touch ? page.touchscreen.tap(pt.x, pt.y) : page.mouse.click(pt.x, pt.y));
        await pickCanvasTool('Select (V)');
        await press({ x: Math.round((from.x + to.x) / 2), y: from.y });

        // ---- Comments on it: separate messages, deleted one at a time ----
        await showPanel();
        const draft = panel.getByPlaceholder(/^Add a comment/);
        for (const text of ['Warmer light here', 'Softer edge']) {
          await draft.fill(text);
          await panel.getByRole('button', { name: 'Post', exact: true }).click();
          await expect(panel.getByText(text, { exact: true })).toBeVisible();
        }
        await panel.getByRole('button', { name: 'Delete message' }).first().click();
        await expect(panel.getByText('Warmer light here', { exact: true })).toHaveCount(0);
        await expect(panel.getByText('Softer edge', { exact: true })).toBeVisible();
        await hidePanel();

        // ---- A mindmap: one more branch, and one branch renamed ----
        await pickCanvasTool('Mindmap');
        await press(at(0.2, 0.65));
        await showPanel();
        const branches = panel.locator('li').filter({ has: page.getByRole('button', { name: 'Add child node' }) });
        await expect(branches).toHaveCount(4);
        await branches.first().getByRole('button', { name: 'Add child node' }).click();
        await expect(branches).toHaveCount(5);
        await branches.nth(2).getByRole('textbox').fill('Colour');
        await branches.nth(2).getByRole('textbox').press('Tab');
        const labels = () => branches.getByRole('textbox').evaluateAll((els) => els.map((e) => (e as HTMLInputElement).value));
        await expect.poll(labels).toEqual(['Central idea', 'Idea 1', 'Colour', 'Idea 3', 'Idea']);
        await panel.getByRole('button', { name: 'Add layer' }).click();

        // ---- Save: the ids sent, and the layers and items kept ----
        const saved = page.waitForResponse((r) => r.request().method() === 'POST' && new URL(r.url()).pathname === `/api/v1/posts/${postId}/whiteboards`);
        await panel.getByRole('button', { name: 'Save', exact: true }).click();
        const reply = await saved;
        expect(reply.ok(), `saving the whiteboard answered ${reply.status()}`).toBe(true);
        const sent = (reply.request().postDataJSON() as { content: Doc }).content;
        expect(sent.layers.length).toBe(2);
        expect(drawn(sent).map((i) => i.kind)).toEqual(['stroke', 'mindmap']);
        const ids = [...sent.layers.map((l) => l.id), ...drawn(sent).flatMap((i) => (i.root ? mapNodes(i.root).map((n) => n.id) : []))];
        expect(ids.length).toBe(7);
        for (const id of ids) expect(id).toMatch(V4);
        expect(new Set(ids).size, 'every id is distinct').toBe(7);
        expect(ids.every((id) => id.startsWith('00000000-0000-4000-8000-')), "the browser's own function is used when there is one").toBe(c.native);
        const kept = (await (await request.get(`/api/v1/posts/${postId}/whiteboards`)).json()) as Array<{ annotation_data: Doc }>;
        expect(kept.length).toBe(1);
        expect(kept[0].annotation_data.layers.map((l) => l.id)).toEqual(sent.layers.map((l) => l.id));
        expect(drawn(kept[0].annotation_data).map((i) => i.kind)).toEqual(['stroke', 'mindmap']);

        expect(failures).toEqual([]);
      } finally {
        await closeOwnedContext(ctx);
        if (postId) await request.delete(`/api/v1/posts/${postId}`).catch(() => undefined);
        if (assetId) await request.delete(`/api/v1/assets/${assetId}`).catch(() => undefined);
      }
    });
  }
});

// #1828 — Generate variation (AI) moved off the image canvas into More.
//
// One case, three shells. The member the viewer opens on is decided by
// pinning `cover_asset_id` in an intercept of the exact post read (the
// cursor follows the pinned cover, not members[0]). No job is submitted:
// any request to …/edit/img2img fails the case.
test('#1828 Generate variation opens from More on an image only, and Escape closes just the form', async ({
  page,
}) => {
  const LABEL = 'Generate variation (AI)';
  await page.setViewportSize({ width: 390, height: 844 });

  type Member = {
    asset_id: string;
    restricted?: boolean;
    asset?: { file_extension?: string; file_hash?: string; preview_available?: boolean };
  };
  const list = await page.request.get('/api/v1/posts?limit=20');
  expect(list.status()).toBe(200);
  const posts = ((await list.json()).items ?? []) as Array<{ id: string; members?: Member[] }>;
  const isImage = (m: Member) =>
    !m.restricted &&
    !!m.asset?.file_hash &&
    !!m.asset.preview_available &&
    ['jpg', 'jpeg', 'png'].includes((m.asset.file_extension ?? '').toLowerCase());
  const isNonImage = (m: Member) =>
    !m.restricted && !!m.asset?.file_hash && ['epub', 'glb'].includes((m.asset.file_extension ?? '').toLowerCase());
  const post = posts.find((p) => (p.members ?? []).some(isImage) && (p.members ?? []).some(isNonImage));
  expect(post, 'no post among the newest 20 has both a readable JPG/PNG and an EPUB/GLB member').toBeTruthy();
  const imageId = post!.members!.find(isImage)!.asset_id;
  const otherId = post!.members!.find(isNonImage)!.asset_id;

  let cover = imageId;
  await page.route(
    (url) => url.pathname === `/api/v1/posts/${post!.id}`,
    async (route) => {
      if (route.request().method() !== 'GET') return route.continue();
      const res = await route.fetch();
      const body = (await res.json()) as Record<string, unknown>;
      await route.fulfill({ response: res, json: { ...body, cover_asset_id: cover } });
    },
  );
  const jobs: string[] = [];
  page.on('request', (r) => {
    if (/\/api\/v1\/assets\/[^/]+\/edit\/img2img$/.test(new URL(r.url()).pathname)) jobs.push(r.url());
  });

  const dialog = page.getByTestId('asset-playlist');
  const more = dialog.getByTestId('viewer-more-trigger');
  const panel = dialog.getByTestId('viewer-more-panel');
  const form = page.getByTestId('img2img-form');

  /** Open More and Enter on the Generate item, by keyboard. */
  async function openForm() {
    await more.focus();
    await page.keyboard.press('Enter');
    await expect(panel).toBeVisible();
    const item = panel.getByTestId('viewer-generate-variation');
    await expect(item).toHaveText(LABEL);
    for (let i = 0; i < 20; i += 1) {
      if (await item.evaluate((el) => el === document.activeElement)) break;
      await page.keyboard.press('ArrowDown');
    }
    await expect(item).toBeFocused();
    await page.keyboard.press('Enter');
    await expect(panel).toHaveCount(0);
    await expect(form).toBeVisible();
  }

  /** Escape closes ONLY the form; focus returns to More; viewer stays. */
  async function escapeForm(modal: boolean) {
    await page.keyboard.press('Escape');
    await expect(form).toHaveCount(0);
    await expect(more).toBeFocused();
    await expect(dialog, 'Escape in the form closed the viewer').toHaveAttribute('open', '');
    expect(await dialog.evaluate((d) => d.matches(':modal'))).toBe(modal);
  }

  // 1. Windowed post, opened on the image member.
  await page.addInitScript(() => localStorage.setItem('assetPlaylist.maximized', '0'));
  await page.goto(`/?post=${post!.id}`);
  await expect(dialog).toHaveAttribute('open', '');
  await expect.poll(() => dialog.evaluate((d) => d.matches(':modal'))).toBe(false);
  await expect(
    dialog.getByRole('button', { name: LABEL }),
    'a floating Generate trigger is still on the canvas',
  ).toHaveCount(0);
  await openForm();
  const box = (await form.boundingBox())!;
  expect(box.x, 'the form starts off screen').toBeGreaterThanOrEqual(0);
  expect(box.x + box.width, 'the form is wider than the phone').toBeLessThanOrEqual(390);
  await escapeForm(false);

  // 2. Maximized, same image: the modal form sits in the top layer with
  //    the viewer and Escape still closes only the form.
  // 390px phone layout: Maximize lives in More's View section (#1828).
  await dialog.getByTestId('viewer-more-trigger').click();
  await dialog.getByTestId('viewer-more-panel').getByTestId('viewer-menu-maximize').click();
  await expect.poll(() => dialog.evaluate((d) => d.matches(':modal'))).toBe(true);
  await openForm();
  await escapeForm(true);

  // 2b. BROWSER fullscreen (the viewer's Fullscreen button), distinct
  //     from the window's Maximize. It is a top layer of its own, so the
  //     form must live INSIDE the fullscreen element and win a real hit
  //     test there, then follow the viewer back out when fullscreen ends.
  const formFacts = () =>
    page.evaluate(() => {
      const f = document.querySelector('[data-testid="img2img-form"]');
      const ta = f?.querySelector('textarea');
      const r = ta?.getBoundingClientRect();
      const hit = r ? document.elementFromPoint(r.left + r.width / 2, r.top + r.height / 2) : null;
      return {
        inFullscreen: !!document.fullscreenElement && !!f && document.fullscreenElement.contains(f),
        hitsPrompt: !!hit && !!f && f.contains(hit),
        focusInForm: !!f && !!document.activeElement && f.closest('[role="dialog"]')!.contains(document.activeElement),
        fullscreen: !!document.fullscreenElement,
      };
    });
  // 390px phone layout: Fullscreen lives in More's View section (#1828).
  await dialog.getByTestId('viewer-more-trigger').click();
  await dialog.getByTestId('viewer-more-panel').getByTestId('viewer-menu-fullscreen').click();
  await expect.poll(() => page.evaluate(() => !!document.fullscreenElement)).toBe(true);
  //   Open, check, and DISMISS inside fullscreen: focus back on More.
  await openForm();
  expect(await formFacts(), 'the form is not hosted and hit-testable in fullscreen').toMatchObject({
    inFullscreen: true,
    hitsPrompt: true,
    fullscreen: true,
  });
  await page.getByTestId('img2img-form').getByRole('button', { name: 'Cancel' }).click();
  await expect(form).toHaveCount(0);
  await expect(more).toBeFocused();
  expect(await page.evaluate(() => !!document.fullscreenElement)).toBe(true);
  //   Open again and LEAVE fullscreen with the form up: it moves to its
  //   normal host, stays visible, clickable and focused, and Escape then
  //   closes only the form.
  await openForm();
  await page.evaluate(() => document.exitFullscreen());
  await expect.poll(() => page.evaluate(() => !!document.fullscreenElement)).toBe(false);
  await expect(form).toBeVisible();
  await expect
    .poll(formFacts, { message: 'the form did not come back out of fullscreen usable' })
    .toMatchObject({ inFullscreen: false, hitsPrompt: true, focusInForm: true, fullscreen: false });
  await escapeForm(true);

  // 3. A non-image member: More has no Generate entry.
  cover = otherId;
  await page.goto(`/?post=${post!.id}`);
  await expect(dialog).toHaveAttribute('open', '');
  await more.focus();
  await page.keyboard.press('Enter');
  await expect(panel).toBeVisible();
  await expect(panel.getByTestId('viewer-generate-variation')).toHaveCount(0);
  await expect(panel).not.toContainText(LABEL);
  await page.keyboard.press('Escape');
  await expect(panel).toHaveCount(0);

  expect(jobs, 'an image-generation request was made').toEqual([]);
});

// #1829 — phone Details. On a touch phone, portrait and landscape, the
// preview is full width and the inspector is a sheet over it, opened
// from the header's labelled Details action. Opening and closing never
// resizes the artwork, Escape and Close leave the viewer open with
// focus back on Details, and none of it writes the DESKTOP pane
// preferences: widening afterwards shows the docked panel exactly as
// the desktop preference left it.
test.describe('UI-15 #1829 phone Details sheet', () => {
  test.use({ viewport: { width: 390, height: 844 }, hasTouch: true, isMobile: true });

  test('portrait and landscape: full-width preview, Details sheet, desktop prefs untouched', async ({
    page,
  }) => {
    // A readable seeded raster, by predicate.
    const list = await page.request.get('/api/v1/posts?limit=20');
    expect(list.status()).toBe(200);
    const posts = ((await list.json()).items ?? []) as Array<{
      members?: Array<{
        restricted?: boolean;
        asset?: { id: string; file_extension?: string; file_hash?: string; preview_available?: boolean };
      }>;
    }>;
    const raster = posts
      .flatMap((p) => p.members ?? [])
      .find(
        (m) =>
          !m.restricted &&
          !!m.asset?.file_hash &&
          !!m.asset.preview_available &&
          ['jpg', 'jpeg', 'png'].includes((m.asset.file_extension ?? '').toLowerCase()),
      );
    expect(raster, 'no readable seeded JPG/PNG with a preview among the newest 20 posts').toBeTruthy();
    const id = raster!.asset!.id;

    // The desktop preferences as a desktop user left them: pane OPEN,
    // full width, Details active. The phone must start closed anyway
    // and must leave all three exactly as they are.
    const PREFS = {
      'assetPlaylist.paneCollapsed': '0',
      'aa.viewer.paneCompact': '0',
      'aa.viewer.activeTool': 'details',
    };
    await page.addInitScript((prefs) => {
      if (sessionStorage.getItem('aa-1829-seeded')) return;
      for (const [k, v] of Object.entries(prefs)) localStorage.setItem(k, v);
      sessionStorage.setItem('aa-1829-seeded', '1');
    }, PREFS);
    const readPrefs = () =>
      page.evaluate((keys) => Object.fromEntries(keys.map((k) => [k, localStorage.getItem(k)])), Object.keys(PREFS));

    await page.goto(`/assets/${id}`);
    const dialog = page.getByTestId('asset-playlist');
    await expect(dialog).toHaveAttribute('open', '');
    const docked = dialog.locator('aside[aria-label="Asset tools"]');
    const details = dialog.getByTestId('viewer-details-open');
    const sheet = page.locator('[role="dialog"][data-variant="sheet"]');
    const img = dialog.locator(`img[src="/api/v1/assets/${id}/file"]`);
    const imgBox = async () => {
      const b = (await img.boundingBox())!;
      return { x: Math.round(b.x), y: Math.round(b.y), w: Math.round(b.width), h: Math.round(b.height) };
    };

    for (const vp of [
      { label: 'portrait', width: 390, height: 844 },
      { label: 'landscape', width: 844, height: 390 },
    ]) {
      await page.setViewportSize({ width: vp.width, height: vp.height });
      await expect(docked, `${vp.label}: the docked inspector is still taking canvas width`).toHaveCount(0);
      await expect(details, `${vp.label}: no Details action in the header`).toBeVisible();
      await expect(details).toHaveText('Details');
      await expect(sheet, `${vp.label}: Details starts open`).toHaveCount(0);
      await expect(img).toBeVisible();
      const before = await imgBox();
      if (vp.label === 'portrait') {
        expect(before.w, 'the preview is not full width on a portrait phone').toBe(vp.width);
      }

      // Open by keyboard; the sheet is a labelled dialog with Close and
      // the real Details body, and the artwork does not move.
      await details.focus();
      await page.keyboard.press('Enter');
      await expect(sheet).toBeVisible();
      await expect(sheet).toHaveAttribute('aria-label', /\S/);
      await expect(sheet.getByTestId('viewer-details-sheet-body')).toBeVisible();
      await expect(sheet.getByRole('button', { name: 'Close' })).toBeVisible();
      await expect(details).toHaveAttribute('aria-expanded', 'true');
      await expect
        .poll(() => sheet.evaluate((d) => d.contains(document.activeElement)), {
          message: `${vp.label}: focus did not move into the sheet`,
        })
        .toBe(true);
      const sheetBox = (await sheet.locator('> div').boundingBox())!;
      expect(sheetBox.y + sheetBox.height, `${vp.label}: the sheet runs off screen`).toBeLessThanOrEqual(vp.height + 1);
      expect(await imgBox(), `${vp.label}: opening Details resized the artwork`).toEqual(before);

      // Close: Escape in portrait, the visible Close button in landscape.
      if (vp.label === 'portrait') await page.keyboard.press('Escape');
      else await sheet.getByRole('button', { name: 'Close' }).click();
      await expect(sheet).toHaveCount(0);
      await expect(details, `${vp.label}: focus did not return to Details`).toBeFocused();
      await expect(dialog, `${vp.label}: closing Details closed the viewer`).toHaveAttribute('open', '');
      expect(await imgBox(), `${vp.label}: closing Details resized the artwork`).toEqual(before);
      expect(await readPrefs(), `${vp.label}: the phone wrote a desktop preference`).toEqual(PREFS);
    }

    // Widen to a desktop: the docked inspector is back, open, exactly as
    // the desktop preference says, and the phone action is gone.
    await page.setViewportSize({ width: 1440, height: 900 });
    await expect(details).toHaveCount(0);
    await expect(docked, 'the docked inspector did not come back on desktop').toBeVisible();
    expect(Math.round((await docked.boundingBox())!.width)).toBeGreaterThan(300);
    expect(await readPrefs()).toEqual(PREFS);
  });

  // C1: the header's Details action shows DETAILS, whatever specialist is
  // selected. With the 3D Viewer saved as the active tool, Details used
  // to open a sheet titled "3D Viewer". The saved selection must survive
  // opening Details, and More must still open the specialist on demand.
  test('Details shows Details even with a saved specialist; More still opens the specialist', async ({
    page,
  }) => {
    const list = await page.request.get('/api/v1/posts?limit=20');
    expect(list.status()).toBe(200);
    const posts = ((await list.json()).items ?? []) as Array<{
      members?: Array<{
        restricted?: boolean;
        asset?: { id: string; title?: string; file_extension?: string; file_hash?: string };
      }>;
    }>;
    const glb = posts
      .flatMap((p) => p.members ?? [])
      .find(
        (m) =>
          !m.restricted &&
          !!m.asset?.file_hash &&
          (m.asset.title ?? '').trim().length > 0 &&
          (m.asset.file_extension ?? '').toLowerCase() === 'glb',
      );
    expect(glb, 'no readable, titled seeded GLB among the newest 20 posts').toBeTruthy();
    const id = glb!.asset!.id;
    // The asset's own Details is marked by its title heading (#1831 moved
    // the raw ID behind a closed Technical details disclosure).
    const glbTitle = glb!.asset!.title!.trim();

    await page.addInitScript(() => {
      if (sessionStorage.getItem('aa-1829-c1-seeded')) return;
      localStorage.setItem('aa.viewer.activeTool', 'model');
      sessionStorage.setItem('aa-1829-c1-seeded', '1');
    });
    const savedTool = () => page.evaluate(() => localStorage.getItem('aa.viewer.activeTool'));

    await page.goto(`/assets/${id}`);
    const dialog = page.getByTestId('asset-playlist');
    await expect(dialog).toHaveAttribute('open', '');
    const details = dialog.getByTestId('viewer-details-open');
    const sheet = page.locator('[role="dialog"][data-variant="sheet"]');
    const more = dialog.getByTestId('viewer-more-trigger');
    const panel = dialog.getByTestId('viewer-more-panel');
    const MODEL = '3D Viewer';

    // 1. Details, with the 3D Viewer saved: the real Details body.
    await details.click();
    await expect(sheet).toBeVisible();
    await expect(sheet).toHaveAttribute('aria-label', 'Details');
    await expect(sheet.getByTestId('asset-details-title')).toHaveText(glbTitle);
    await sheet.getByRole('button', { name: 'Close' }).click();
    await expect(sheet).toHaveCount(0);
    expect(await savedTool(), 'opening Details changed the saved active tool').toBe('model');
    // ...and the 3D Viewer is still the selected tool.
    await more.click();
    await expect(panel.getByRole('menuitem', { name: new RegExp(`^${MODEL}.*\\(active\\)`) })).toBeVisible();

    // 2. More opens the specialist in the sheet, under its own label.
    await panel.getByRole('menuitem', { name: new RegExp(`^${MODEL}`) }).click();
    await expect(sheet).toBeVisible();
    await expect(sheet).toHaveAttribute('aria-label', MODEL);
    await sheet.getByRole('button', { name: 'Close' }).click();
    await expect(sheet).toHaveCount(0);

    // 3. Details after the specialist: Details again.
    await details.click();
    await expect(sheet).toHaveAttribute('aria-label', 'Details');
    await expect(sheet.getByTestId('asset-details-title')).toHaveText(glbTitle);
    await page.keyboard.press('Escape');
    await expect(sheet).toHaveCount(0);
    await expect(details).toBeFocused();
    expect(await savedTool()).toBe('model');
  });
});

// #1831 — the standalone Details body: the work first, the raw ID and
// hash behind a default-closed Technical details disclosure that opens
// from the keyboard, and nothing of it (nor the rights read) for a
// withheld asset.
test.describe('UI-15 #1831 standalone Details', () => {
  test.use({ viewport: { width: 1440, height: 900 } });

  async function pickTitledRaster(page: import('@playwright/test').Page) {
    const list = await page.request.get('/api/v1/posts?limit=20');
    expect(list.status()).toBe(200);
    const posts = ((await list.json()).items ?? []) as Array<{
      members?: Array<{
        restricted?: boolean;
        asset?: { id: string; title?: string; file_extension?: string; file_hash?: string; preview_available?: boolean };
      }>;
    }>;
    const m = posts
      .flatMap((p) => p.members ?? [])
      .find(
        (x) =>
          !x.restricted &&
          !!x.asset?.file_hash &&
          !!x.asset.preview_available &&
          (x.asset.title ?? '').trim().length > 0 &&
          ['jpg', 'jpeg', 'png'].includes((x.asset.file_extension ?? '').toLowerCase()),
      );
    expect(m, 'no readable, titled seeded JPG/PNG among the newest 20 posts').toBeTruthy();
    return { id: m!.asset!.id, title: m!.asset!.title!.trim(), hash: m!.asset!.file_hash! };
  }

  test('Technical details starts closed and opens from the keyboard with the full ID and hash', async ({
    page,
  }) => {
    const a = await pickTitledRaster(page);
    await page.goto(`/assets/${a.id}`);
    const details = page.getByTestId('asset-details');
    await expect(details).toBeVisible();
    await expect(details.getByTestId('asset-details-title')).toHaveText(a.title);
    // Ordinary facts fit the docked panel (C1).
    expect(
      await details.evaluate((d) => d.scrollWidth <= d.clientWidth),
      'the Details body overflows the desktop panel',
    ).toBe(true);

    const technical = details.getByTestId('asset-details-technical');
    await expect(technical).not.toHaveAttribute('open', '');
    await expect(technical.getByTestId('asset-details-hash')).toBeHidden();
    await expect(technical.getByTestId('asset-details-id')).toBeHidden();

    await technical.locator('summary').focus();
    await page.keyboard.press('Enter');
    await expect(technical).toHaveAttribute('open', '');
    await expect(technical.getByTestId('asset-details-id')).toHaveText(a.id);
    // The FULL authorized hash, not a prefix.
    await expect(technical.getByTestId('asset-details-hash')).toHaveText(a.hash);
  });

  test('a restricted asset gets no Details body, no Technical details and no rights read', async ({
    page,
  }) => {
    const a = await pickTitledRaster(page);
    await page.route(
      (url) => url.pathname === `/api/v1/assets/${a.id}`,
      async (route) => {
        if (route.request().method() !== 'GET') return route.continue();
        const res = await route.fetch();
        const body = (await res.json()) as Record<string, unknown>;
        await route.fulfill({
          response: res,
          json: { id: body.id, restricted: true, owner_display_name: 'Fixture Owner' },
        });
      },
    );
    const fieldReads: string[] = [];
    page.on('request', (r) => {
      if (new URL(r.url()).pathname === `/api/v1/assets/${a.id}/fields`) fieldReads.push(r.url());
    });
    await page.goto(`/assets/${a.id}`);
    await expect(page.getByTestId('request-access-open')).toBeVisible();
    await expect(page.getByTestId('asset-details')).toHaveCount(0);
    await expect(page.getByTestId('asset-details-technical')).toHaveCount(0);
    await expect(page.getByTestId('asset-playlist')).not.toContainText(a.hash);
    await expect(page.getByTestId('asset-playlist')).not.toContainText(a.title);
    expect(fieldReads, 'the rights fields were read for a withheld asset').toEqual([]);
  });
});

// #1831 C1 — long unbroken values must wrap inside the phone sheet, not
// widen it. Deterministic: the exact asset read and its exact /fields
// read are intercepted to carry a 110-character unbroken credit and a
// 120-character unbroken original file name; everything else is the
// seeded asset's own.
test.describe('UI-15 #1831 standalone Details: phone', () => {
  test.use({ viewport: { width: 390, height: 844 }, hasTouch: true, isMobile: true });

  test('a long unbroken credit and file name wrap inside the Details sheet', async ({ page }) => {
    const list = await page.request.get('/api/v1/posts?limit=20');
    expect(list.status()).toBe(200);
    const posts = ((await list.json()).items ?? []) as Array<{
      members?: Array<{
        restricted?: boolean;
        asset?: { id: string; title?: string; file_extension?: string; file_hash?: string; preview_available?: boolean };
      }>;
    }>;
    const m = posts
      .flatMap((p) => p.members ?? [])
      .find(
        (x) =>
          !x.restricted &&
          !!x.asset?.file_hash &&
          !!x.asset.preview_available &&
          (x.asset.title ?? '').trim().length > 0 &&
          ['jpg', 'jpeg', 'png'].includes((x.asset.file_extension ?? '').toLowerCase()),
      );
    expect(m, 'no readable, titled seeded JPG/PNG among the newest 20 posts').toBeTruthy();
    const id = m!.asset!.id;
    const LONG_CREDIT = 'C'.repeat(10) + 'x'.repeat(100); // 110 chars, no break opportunity
    const LONG_NAME = 'n'.repeat(116) + '.png'; // 120 chars
    expect(LONG_CREDIT.length).toBe(110);

    await page.route(
      (url) => url.pathname === `/api/v1/assets/${id}`,
      async (route) => {
        if (route.request().method() !== 'GET') return route.continue();
        const res = await route.fetch();
        const body = (await res.json()) as Record<string, unknown>;
        await route.fulfill({ response: res, json: { ...body, original_basename: LONG_NAME } });
      },
    );
    await page.route(
      (url) => url.pathname === `/api/v1/assets/${id}/fields`,
      async (route) => {
        if (route.request().method() !== 'GET') return route.continue();
        const res = await route.fetch();
        const rows = ((await res.json()) as Array<Record<string, unknown>>).filter(
          (r) => r.field_code !== 'credit',
        );
        rows.push({
          field_id: '00000000-0000-0000-0000-000000001831',
          field_code: 'credit',
          field_label: 'Credit',
          type: 'text',
          value_text: LONG_CREDIT,
          set_by: 'fixture',
          set_at: '2026-12-26T00:00:00Z',
        });
        await route.fulfill({ response: res, json: rows });
      },
    );

    await page.goto(`/assets/${id}`);
    await expect(page.getByTestId('asset-playlist')).toHaveAttribute('open', '');
    await page.getByTestId('viewer-details-open').tap();
    const sheet = page.locator('[role="dialog"][data-variant="sheet"]');
    await expect(sheet).toBeVisible();
    const details = sheet.getByTestId('asset-details');
    const credit = details.getByTestId('asset-details-credit');
    // The whole value, as plain text.
    await expect(credit).toHaveText(LONG_CREDIT);

    const fits = () =>
      sheet.evaluate((d) => {
        const panel = d.firstElementChild as HTMLElement;
        const body = d.querySelector('[data-testid="asset-details"]') as HTMLElement;
        const pr = panel.getBoundingClientRect();
        const offenders = Array.from(body.querySelectorAll('dd')).filter((dd) => {
          const r = dd.getBoundingClientRect();
          return r.width > 0 && (r.right > pr.right + 0.5 || dd.scrollWidth > dd.clientWidth + 1);
        });
        return {
          bodyFits: body.scrollWidth <= body.clientWidth,
          scrollerFits: (panel.children[1] as HTMLElement).scrollWidth <= (panel.children[1] as HTMLElement).clientWidth,
          offenders: offenders.map((o) => o.getAttribute('data-testid') ?? o.textContent?.slice(0, 20)),
        };
      });
    expect(await fits(), 'a facts value overflows the phone sheet').toEqual({
      bodyFits: true,
      scrollerFits: true,
      offenders: [],
    });
    // It wrapped (several lines), rather than being clipped to one.
    expect(await credit.evaluate((el) => el.getBoundingClientRect().height)).toBeGreaterThan(30);

    // Technical details: the long file name and the full hash wrap too.
    const technical = details.getByTestId('asset-details-technical');
    await technical.locator('summary').tap();
    await expect(technical).toHaveAttribute('open', '');
    await expect(technical.getByTestId('asset-details-original-name')).toHaveText(LONG_NAME);
    expect(await fits(), 'a technical value overflows the phone sheet').toEqual({
      bodyFits: true,
      scrollerFits: true,
      offenders: [],
    });
  });
});

// #1831 — the POST Details (PostHost's pane), on a phone. One labelled
// Comments action that takes the reader to the thread inside the sheet,
// the current member's own credit promoted (and not repeated in the
// Technical details list), and no field carried from one member to the
// next. Deterministic: the exact post read pins the cover; the exact
// /fields reads of the two members are rewritten (member one gets a
// fixture credit, member two none).
test.describe('UI-15 #1831 post Details: phone', () => {
  test.use({ viewport: { width: 390, height: 844 }, hasTouch: true, isMobile: true });

  // The post and fields routes below rewrite real responses (fetch, then
  // fulfill). A read can still be inside its handler when a test's last
  // assertion passes; when the page fixture then closes, that fetch fails
  // with "Test ended" outside any test and the next test on the worker
  // never runs. Drain them while the page is still alive: unroute every
  // handler and wait for the invocations in flight to finish ('wait' does
  // not swallow their errors, so a real fetch, JSON or fulfil failure
  // still fails this test).
  test.afterEach(async ({ page }) => {
    await page.unrouteAll({ behavior: 'wait' });
  });

  type Member = {
    asset_id: string;
    restricted?: boolean;
    owner_display_name?: string;
    asset?: { id: string; title?: string; file_hash?: string };
  };

  /** A post with two consecutive readable, titled members. */
  async function pickPair(page: import('@playwright/test').Page) {
    const list = await page.request.get('/api/v1/posts?limit=20');
    expect(list.status()).toBe(200);
    const posts = ((await list.json()).items ?? []) as Array<{ id: string; members?: Member[] }>;
    const ok = (m?: Member) => !!m && !m.restricted && !!m.asset?.file_hash && (m.asset.title ?? '').trim() !== '';
    for (const p of posts) {
      const ms = p.members ?? [];
      for (let i = 0; i + 1 < ms.length; i += 1) {
        if (ok(ms[i]) && ok(ms[i + 1]) && ms[i].asset!.title!.trim() !== ms[i + 1].asset!.title!.trim()) {
          return { post: p, one: ms[i], two: ms[i + 1] };
        }
      }
    }
    throw new Error('no post among the newest 20 has two consecutive readable, titled members');
  }

  async function pinCover(
    page: import('@playwright/test').Page,
    postId: string,
    coverId: string,
    withhold?: string,
  ) {
    await page.route(
      (url) => url.pathname === `/api/v1/posts/${postId}`,
      async (route) => {
        if (route.request().method() !== 'GET') return route.continue();
        const res = await route.fetch();
        const body = (await res.json()) as { cover_asset_id?: string; members?: Member[] };
        body.cover_asset_id = coverId;
        if (withhold) {
          body.members = (body.members ?? []).map((m) =>
            m.asset_id === withhold
              ? { asset_id: m.asset_id, sort_order: (m as { sort_order?: number }).sort_order, restricted: true, owner_display_name: 'Fixture Owner' }
              : m,
          ) as Member[];
        }
        await route.fulfill({ response: res, json: body });
      },
    );
  }

  async function rewriteFields(
    page: import('@playwright/test').Page,
    assetId: string,
    credit: string | null,
  ) {
    await page.route(
      (url) => url.pathname === `/api/v1/assets/${assetId}/fields`,
      async (route) => {
        if (route.request().method() !== 'GET') return route.continue();
        const res = await route.fetch();
        const rows = ((await res.json()) as Array<Record<string, unknown>>).filter(
          (r) => r.field_code !== 'credit' && r.field_code !== 'copyright',
        );
        if (credit) {
          rows.push({
            field_id: '00000000-0000-0000-0000-000000001831',
            field_code: 'credit',
            field_label: 'Credit',
            type: 'text',
            value_text: credit,
            set_by: 'fixture',
            set_at: '2026-12-26T00:00:00Z',
          });
        }
        await route.fulfill({ response: res, json: rows });
      },
    );
  }

  test('Comments jump focuses the thread in the sheet; member fields do not carry over', async ({ page }) => {
    const { post, one, two } = await pickPair(page);
    const CREDIT = 'AA-1831 fixture credit for member one';
    await pinCover(page, post.id, one.asset_id);
    await rewriteFields(page, one.asset_id, CREDIT);
    await rewriteFields(page, two.asset_id, null);
    await page.addInitScript(() => localStorage.setItem('assetPlaylist.maximized', '0'));

    await page.goto(`/?post=${post.id}`);
    const dialog = page.getByTestId('asset-playlist');
    await expect(dialog).toHaveAttribute('open', '');
    const url0 = page.url();
    const details = dialog.getByTestId('viewer-details-open');
    const sheet = page.locator('[role="dialog"][data-variant="sheet"]');

    // Member one: its own credit, promoted, and not repeated below.
    await details.tap();
    await expect(sheet).toBeVisible();
    await expect(sheet.getByTestId('post-member-details')).toContainText(one.asset!.title!.trim());
    await expect(sheet.getByTestId('post-member-credit')).toHaveText(CREDIT);
    await expect(sheet.getByTestId('post-field-credit')).toHaveCount(0);

    // The Comments action: labelled, and it lands on the thread heading
    // inside the sheet, with no new overlay and no URL change.
    const jump = sheet.getByTestId('post-comments-jump');
    await expect(jump).toContainText('Comments');
    await jump.tap();
    const heading = sheet.getByTestId('post-comments-heading');
    await expect(heading).toBeFocused();
    expect(
      await sheet.evaluate((d) => {
        const h = d.querySelector('[data-testid="post-comments-heading"]')!.getBoundingClientRect();
        const panel = (d.firstElementChild as HTMLElement).getBoundingClientRect();
        return h.top >= panel.top && h.bottom <= panel.bottom;
      }),
      'the thread heading is not in view inside the sheet',
    ).toBe(true);
    await expect(page.locator('[role="dialog"][aria-modal="true"]')).toHaveCount(1);
    expect(page.url()).toBe(url0);

    // Close (native Escape), move to member two, reopen: member two's
    // context, and member one's credit is gone.
    await page.keyboard.press('Escape');
    await expect(sheet).toHaveCount(0);
    await expect(dialog).toHaveAttribute('open', '');
    await expect(details).toBeFocused();
    // Member two's own fields answer, so "no credit" is about its fields
    // and not about a read still on its way.
    const twoFields = page.waitForResponse(
      (r) => r.request().method() === 'GET' && new URL(r.url()).pathname === `/api/v1/assets/${two.asset_id}/fields`,
    );
    await page.keyboard.press('ArrowDown');
    await expect(dialog.getByTestId('viewer-title')).toContainText(two.asset!.title!.trim());
    await details.tap();
    await expect(sheet.getByTestId('post-member-details')).toContainText(two.asset!.title!.trim());
    expect((await twoFields).status(), 'member two\'s fields read').toBe(200);
    await expect(sheet.getByTestId('post-member-credit')).toHaveCount(0);
    await expect(sheet).not.toContainText(CREDIT);
  });

  // C2: a menu inside the sheet owns Escape. Modal's handler runs before
  // Menu's, and used to close the whole sheet on the Escape meant for the
  // menu. Now: Escape in Post actions closes ONLY the menu (focus back on
  // its trigger, sheet still open); the next Escape closes ONLY the sheet
  // (focus back on Details, viewer still open). Both the focused-menuitem
  // path and the focused-open-trigger path, and the withheld fallback.
  test('Escape in Post actions closes only the menu, then only the sheet', async ({ page }) => {
    const { post, one, two } = await pickPair(page);
    await pinCover(page, post.id, one.asset_id, two.asset_id);
    await page.addInitScript(() => localStorage.setItem('assetPlaylist.maximized', '0'));
    await page.goto(`/?post=${post.id}`);
    const dialog = page.getByTestId('asset-playlist');
    await expect(dialog).toHaveAttribute('open', '');
    const sheet = page.locator('[role="dialog"][data-variant="sheet"]');
    const menu = sheet.locator('[role="menu"]');

    /** Details → Post actions (menu open), then Escape twice. */
    async function check(where: string, focusTrigger: boolean) {
      const details = dialog.getByTestId('viewer-details-open');
      await details.tap();
      await expect(sheet, `${where}: the sheet did not open`).toBeVisible();
      const trigger = sheet.getByRole('button', { name: 'Post actions' });
      await trigger.tap();
      await expect(menu).toBeVisible();
      if (focusTrigger) {
        await trigger.focus();
        await expect(trigger).toHaveAttribute('aria-expanded', 'true');
      } else {
        await expect
          .poll(() => menu.evaluate((m) => m.contains(document.activeElement)), {
            message: `${where}: focus did not move into the menu`,
          })
          .toBe(true);
      }
      await page.keyboard.press('Escape');
      await expect(menu, `${where}: Escape left the menu open`).toHaveCount(0);
      await expect(sheet, `${where}: Escape in the menu closed the sheet`).toBeVisible();
      await expect(trigger).toBeFocused();
      await page.keyboard.press('Escape');
      await expect(sheet, `${where}: the second Escape did not close the sheet`).toHaveCount(0);
      await expect(details).toBeFocused();
      await expect(dialog, `${where}: the second Escape closed the viewer`).toHaveAttribute('open', '');
    }

    // Readable member: menuitem path, then open-trigger path.
    await check('readable, focus in menu', false);
    await check('readable, focus on open trigger', true);
    // Withheld member (the AssetPlaylist fallback sheet).
    await page.keyboard.press('ArrowDown');
    await expect(dialog.getByTestId('request-access-open')).toBeVisible();
    await check('withheld fallback, focus in menu', false);
  });

  test('a withheld member is never asked for fields and shows the request-access plate', async ({ page }) => {
    const { post, one, two } = await pickPair(page);
    const CREDIT = 'AA-1831 fixture credit for member one';
    await pinCover(page, post.id, one.asset_id, two.asset_id);
    await rewriteFields(page, one.asset_id, CREDIT);
    const withheldReads: string[] = [];
    page.on('request', (r) => {
      const path = new URL(r.url()).pathname;
      // The withheld member's fields, original or any rendition.
      if (
        path === `/api/v1/assets/${two.asset_id}/fields` ||
        path === `/api/v1/assets/${two.asset_id}/file` ||
        path.startsWith(`/api/v1/assets/${two.asset_id}/variants/`)
      ) {
        withheldReads.push(path);
      }
    });
    await page.addInitScript(() => localStorage.setItem('assetPlaylist.maximized', '0'));

    await page.goto(`/?post=${post.id}`);
    const dialog = page.getByTestId('asset-playlist');
    await expect(dialog).toHaveAttribute('open', '');
    await expect(dialog.getByTestId('viewer-details-open')).toBeVisible();
    // Member two is withheld: the plate, and no fields read for it.
    await page.keyboard.press('ArrowDown');
    await expect(dialog.getByTestId('request-access-open')).toBeVisible();
    await expect(dialog).not.toContainText(CREDIT);

    // C1: the POST is still reachable beside the plate. The same labelled
    // Details action opens the post pane in the sheet, its Comments jump
    // lands on the thread, and Escape closes only the sheet, back on
    // Details with the plate and its control intact.
    const details = dialog.getByTestId('viewer-details-open');
    await expect(details).toBeVisible();
    await details.tap();
    const sheet = page.locator('[role="dialog"][data-variant="sheet"]');
    await expect(sheet).toBeVisible();
    await expect(sheet.getByTestId('post-member-details')).toHaveCount(0);
    await sheet.getByTestId('post-comments-jump').tap();
    await expect(sheet.getByTestId('post-comments-heading')).toBeFocused();
    await expect(sheet.getByTestId('comments-thread')).toBeVisible();
    await page.keyboard.press('Escape');
    await expect(sheet).toHaveCount(0);
    await expect(dialog).toHaveAttribute('open', '');
    await expect(details).toBeFocused();
    await expect(dialog.getByTestId('request-access-open')).toBeVisible();
    // Back to member one: its Details and credit are still there.
    await page.keyboard.press('ArrowUp');
    await dialog.getByTestId('viewer-details-open').tap();
    await expect(page.getByTestId('post-member-credit')).toHaveText(CREDIT);
    expect(withheldReads, 'the withheld member\'s fields or media were requested').toEqual([]);
  });
});

// #1831 — Fit and zoom are header commands now (More → Zoom), not a View
// block in Details. At phone width, chosen by touch: 200% doubles the
// raster's on-screen box, Fit brings it back exactly; the Details sheet
// no longer carries zoom buttons; and a kind that owns its own zoom (a
// 3D model) gets no Zoom group at all.
test.describe('UI-15 #1831 viewer zoom: phone', () => {
  test.use({ viewport: { width: 390, height: 844 }, hasTouch: true, isMobile: true });

  test('More → Zoom 200% then Fit changes and restores the raster geometry; 3D has no group', async ({
    page,
    browser,
  }) => {
    const list = await page.request.get('/api/v1/posts?limit=20');
    expect(list.status()).toBe(200);
    const posts = ((await list.json()).items ?? []) as Array<{
      members?: Array<{
        restricted?: boolean;
        asset?: { id: string; file_extension?: string; file_hash?: string; preview_available?: boolean };
      }>;
    }>;
    const members = posts.flatMap((p) => p.members ?? []);
    const raster = members.find(
      (m) =>
        !m.restricted &&
        !!m.asset?.file_hash &&
        !!m.asset.preview_available &&
        ['jpg', 'jpeg', 'png'].includes((m.asset.file_extension ?? '').toLowerCase()),
    );
    const glb = members.find(
      (m) => !m.restricted && !!m.asset?.file_hash && (m.asset.file_extension ?? '').toLowerCase() === 'glb',
    );
    expect(raster, 'no readable seeded JPG/PNG with a preview among the newest 20 posts').toBeTruthy();
    expect(glb, 'no readable seeded GLB among the newest 20 posts').toBeTruthy();
    const id = raster!.asset!.id;
    const dialog = page.getByTestId('asset-playlist');
    const more = dialog.getByTestId('viewer-more-trigger');
    const panel = dialog.getByTestId('viewer-more-panel');

    // C1: a readable raster whose bytes FAIL to decode. Only its exact
    // /file GET is fulfilled with synthetic non-image bytes; the detail
    // still says preview_available. The unavailable card shows and More
    // has no Zoom group: there is no image to zoom. Its own context, so
    // the deliberately bad bytes never share an image cache with the
    // normal flow below.
    {
      const bad = await browser.newContext({
        storageState: ADMIN_STATE_PATH,
        viewport: { width: 390, height: 844 },
        hasTouch: true,
        isMobile: true,
      });
      try {
        const p2 = await bad.newPage();
        await p2.route(
          (url) => url.pathname === `/api/v1/assets/${id}/file`,
          (route) =>
            route.request().method() === 'GET'
              ? route.fulfill({ status: 200, contentType: 'image/png', body: 'not an image, deliberately' })
              : route.continue(),
        );
        await p2.goto(`/assets/${id}`);
        const d2 = p2.getByTestId('asset-playlist');
        await expect(d2).toHaveAttribute('open', '');
        await expect(d2.getByTestId('preview-state')).toHaveAttribute('data-state', 'unavailable');
        await d2.getByTestId('viewer-more-trigger').tap();
        const panel2 = d2.getByTestId('viewer-more-panel');
        await expect(panel2).toBeVisible();
        await expect(panel2.getByTestId('viewer-zoom-group')).toHaveCount(0);
      } finally {
        await bad.close();
      }
    }

    // The same raster, decoding normally: zoom works.
    await page.goto(`/assets/${id}`);
    await expect(dialog).toHaveAttribute('open', '');
    const img = dialog.locator(`img[src="/api/v1/assets/${id}/file"]`);
    await expect(img).toBeVisible();
    await expect.poll(() => img.evaluate((el: HTMLImageElement) => el.naturalWidth)).toBeGreaterThan(0);
    const box = async () => {
      const b = (await img.boundingBox())!;
      return { x: b.x, y: b.y, w: b.width, h: b.height };
    };
    const fit = await box();
    const group = panel.getByTestId('viewer-zoom-group');

    // 200%: the box doubles about the same centre.
    await more.tap();
    await expect(group).toBeVisible();
    // Fit is a command, never a state: at the fitted scale only 100% is
    // marked active (C1).
    await expect(group.getByRole('menuitem')).toHaveText(['Fit', '50%', '100% ✓ (active)', '200%', '400%']);
    await group.getByTestId('viewer-zoom-2').tap();
    await expect(panel).toHaveCount(0);
    await expect.poll(async () => Math.round((await box()).w)).toBe(Math.round(fit.w * 2));
    const zoomed = await box();
    expect(Math.round(zoomed.h)).toBe(Math.round(fit.h * 2));
    expect(Math.round(zoomed.x + zoomed.w / 2)).toBe(Math.round(fit.x + fit.w / 2));

    // Fit: exactly the original geometry.
    await more.tap();
    await expect(group.getByTestId('viewer-zoom-2')).toContainText('✓');
    await group.getByTestId('viewer-zoom-fit').tap();
    await expect.poll(async () => Math.round((await box()).w)).toBe(Math.round(fit.w));
    const back = await box();
    expect(Math.round(back.x)).toBe(Math.round(fit.x));
    expect(Math.round(back.y)).toBe(Math.round(fit.y));
    expect(Math.round(back.h)).toBe(Math.round(fit.h));

    // The Details sheet is about the work: no duplicate zoom buttons.
    await dialog.getByTestId('viewer-details-open').tap();
    const sheet = page.locator('[role="dialog"][data-variant="sheet"]');
    await expect(sheet.getByTestId('asset-details')).toBeVisible();
    await expect(sheet.getByRole('button', { name: '200%' })).toHaveCount(0);
    await page.keyboard.press('Escape');
    await expect(sheet).toHaveCount(0);

    // A 3D model owns its own zoom (orbit): no Zoom group in More.
    await page.goto(`/assets/${glb!.asset!.id}`);
    await expect(dialog).toHaveAttribute('open', '');
    await more.tap();
    await expect(panel).toBeVisible();
    await expect(panel.getByTestId('viewer-zoom-group')).toHaveCount(0);
  });
});

// #994: deleting a post from its standalone page returns to the page the
// user came from, else the browse feed. Each case makes its own throwaway
// post (one novel text asset, org-only, owned by the admin) through the
// API; the afterAll removes them whatever state a case left them in.
test.describe('UI-15 #994 delete from the standalone post page', () => {
  const made: Array<{ post: string; asset: string }> = [];

  test.afterAll(async ({ request }) => {
    for (const m of made.splice(0)) {
      await request.delete(`/api/v1/posts/${m.post}`).catch(() => undefined);
      await request.delete(`/api/v1/assets/${m.asset}`).catch(() => undefined);
    }
  });

  async function throwaway(request: APIRequestContext, tag: string): Promise<{ post: string; asset: string }> {
    const title = `ui15-994 ${tag} ${Date.now().toString(36)}`;
    const up = await request.post('/api/v1/storage/objects', {
      data: Buffer.from(`ui15-994 bytes for "${title}" ${Math.random()}`),
      headers: { 'Content-Type': 'application/octet-stream', 'X-Content-Type': 'text/plain' },
    });
    expect(up.status(), `uploading bytes for "${title}"`).toBe(201);
    const hash = String(((await up.json()) as { hash: string }).hash);
    const a = await request.post('/api/v1/assets', {
      data: { title, asset_type: 2, file_extension: 'txt', file_hash: hash, original_filename: 'ui15-994.txt' },
    });
    expect(a.status(), `creating asset "${title}"`).toBe(201);
    const asset = String(((await a.json()) as { id: string }).id);
    const p = await request.post('/api/v1/posts', {
      data: { title, description: 'ui15-994', visibility: 'org-only', members: [{ asset_id: asset }] },
    });
    expect(p.status(), `creating post "${title}"`).toBe(201);
    const m = { post: String(((await p.json()) as { id: string }).id), asset };
    made.push(m);
    return m;
  }

  /** A real in-app link click into the standalone route: an anchor the
   *  SvelteKit router intercepts, clicked from script so a modal open on
   *  the origin page cannot intercept the pointer. */
  async function followInApp(page: Page, href: string) {
    await page.evaluate((h) => {
      const a = document.createElement('a');
      a.href = h;
      a.textContent = 'ui15-994 link';
      a.setAttribute('data-testid', 'ui15-994-link');
      document.body.appendChild(a);
      a.click();
    }, href);
    await page.waitForURL((u) => u.pathname === href);
  }

  /** Post actions → Delete post… → confirm, on whichever surface shows it. */
  async function deleteThroughUi(page: Page) {
    const dialog = page.getByTestId('asset-playlist');
    await expect(dialog).toHaveAttribute('open', '');
    await dialog.getByRole('button', { name: 'Post actions' }).click();
    await page.getByTestId('post-delete').click();
    await page.getByTestId('delete-confirm-submit').click();
  }

  /** The one delete toast, with its trash link and Undo. */
  async function expectDeletedToast(page: Page) {
    const toast = page.getByTestId('toast').filter({ hasText: 'Post deleted.' });
    await expect(toast).toHaveCount(1);
    await expect(toast.getByTestId('toast-link')).toHaveText('View trash');
    await expect(toast.getByTestId('toast-action')).toHaveText('Undo');
    return toast;
  }

  async function postStatus(request: APIRequestContext, id: string) {
    return (await request.get(`/api/v1/posts/${id}`)).status();
  }

  test('in-app entry from a non-Browse page returns there with its query and hash; Undo restores', async ({
    page,
    request,
  }) => {
    const { post, asset } = await throwaway(request, 'origin');
    const origin = `/assets/${asset}/usage?ui15=994#ui15-994`;
    await page.goto(origin);
    await expect(page.getByTestId('asset-usage-heading')).toBeVisible();
    await followInApp(page, `/posts/${post}`);

    await deleteThroughUi(page);
    await page.waitForURL((u) => u.pathname === `/assets/${asset}/usage`);
    const url = new URL(page.url());
    expect(url.pathname + url.search + url.hash).toBe(origin);
    await expect(page.getByTestId('asset-playlist')).toHaveCount(0);
    await expect(page.getByTestId('asset-usage-heading')).toBeVisible();
    const toast = await expectDeletedToast(page);
    expect(await postStatus(request, post)).toBe(404);

    await toast.getByTestId('toast-action').click();
    await expect.poll(() => postStatus(request, post), { message: 'Undo did not restore the post' }).toBe(200);

    // The viewer's history entry was replaced: neither Back nor Forward
    // lands on the deleted post's page.
    await page.goBack();
    await expect.poll(() => new URL(page.url()).pathname).not.toBe(`/posts/${post}`);
    await page.goForward();
    await expect.poll(() => new URL(page.url()).pathname).toBe(`/assets/${asset}/usage`);
  });

  test('cold entry returns to Browse with the toast; Undo restores', async ({ page, request }) => {
    const { post } = await throwaway(request, 'cold');
    await page.goto(`/posts/${post}`);
    await deleteThroughUi(page);
    await page.waitForURL((u) => u.pathname === '/' && u.search === '' && u.hash === '');
    const toast = await expectDeletedToast(page);
    expect(await postStatus(request, post)).toBe(404);
    await toast.getByTestId('toast-action').click();
    await expect.poll(() => postStatus(request, post)).toBe(200);
  });

  test('an origin that now resolves to an error page falls back to Browse, toast once', async ({
    page,
    request,
  }) => {
    const { post, asset } = await throwaway(request, 'errored');
    await page.goto(`/assets/${asset}/usage`);
    await expect(page.getByTestId('asset-usage-heading')).toBeVisible();
    await followInApp(page, `/posts/${post}`);
    // From here on the origin's own load is refused, so returning to it
    // would render the 404 page.
    await page.route(
      (u) => u.pathname === `/api/v1/assets/${asset}/posts`,
      (route) => route.fulfill({ status: 404, contentType: 'application/json', body: '{"error":"not found"}' }),
    );
    await deleteThroughUi(page);
    await page.waitForURL((u) => u.pathname === '/' && u.search === '');
    await expectDeletedToast(page);
    expect(await postStatus(request, post)).toBe(404);
  });

  test('an origin showing the deleted post as its overlay returns without the overlay parameter', async ({
    page,
    request,
  }) => {
    const { post } = await throwaway(request, 'overlay-origin');
    await page.goto(`/?post=${post}&ui15=994#ui15-994`);
    await expect(page.getByTestId('asset-playlist')).toHaveAttribute('open', '');
    await followInApp(page, `/posts/${post}`);
    await deleteThroughUi(page);
    await page.waitForURL((u) => u.pathname === '/' && u.searchParams.get('ui15') === '994');
    const url = new URL(page.url());
    expect(url.searchParams.has('post'), 'the deleted post is still the overlay parameter').toBe(false);
    expect(url.hash).toBe('#ui15-994');
    await expect(page.getByTestId('asset-playlist')).toHaveCount(0);
    await expectDeletedToast(page);
  });

  test('controls: Close still returns to the origin, and the overlay delete still closes in place', async ({
    page,
    request,
  }) => {
    const { post, asset } = await throwaway(request, 'controls');
    const origin = `/assets/${asset}/usage?ui15=close`;
    await page.goto(origin);
    await expect(page.getByTestId('asset-usage-heading')).toBeVisible();
    await followInApp(page, `/posts/${post}`);
    await page.getByTestId('asset-playlist').getByRole('button', { name: 'Close (Esc)' }).click();
    await page.waitForURL((u) => u.pathname === `/assets/${asset}/usage`);
    expect(new URL(page.url()).search).toBe('?ui15=close');

    await page.goto(`/?post=${post}&ui15=overlay`);
    await deleteThroughUi(page);
    await page.waitForURL((u) => u.pathname === '/' && !u.searchParams.has('post'));
    expect(new URL(page.url()).searchParams.get('ui15')).toBe('overlay');
    await expect(page.getByTestId('asset-playlist')).toHaveCount(0);
    const toast = await expectDeletedToast(page);
    await toast.getByTestId('toast-action').click();
    await expect.poll(() => postStatus(request, post)).toBe(200);
  });

  /** From here on the post's own read answers 404, exactly as a post
   *  that was deleted or withdrawn meanwhile would. */
  async function refuseRead(page: Page, id: string) {
    await page.route(
      (u) => u.pathname === `/api/v1/posts/${id}`,
      (route) =>
        route.request().method() === 'GET'
          ? route.fulfill({ status: 404, contentType: 'application/json', body: '{"error":"not found"}' })
          : route.continue(),
    );
  }

  test('a prior standalone post that became unreadable falls back to Browse; toast once, Undo works', async ({
    page,
    request,
  }) => {
    const first = await throwaway(request, 'prior-gone');
    const second = await throwaway(request, 'prior-gone-del');
    await page.goto(`/posts/${first.post}?ui15=prior#ui15-994`);
    await expect(page.getByTestId('asset-playlist')).toHaveAttribute('open', '');
    await followInApp(page, `/posts/${second.post}`);
    await expect(page.getByTestId('asset-playlist')).toHaveAttribute('open', '');
    await refuseRead(page, first.post);
    await deleteThroughUi(page);
    await page.waitForURL((u) => u.pathname === '/' && u.search === '' && u.hash === '');
    await expect(page.getByTestId('asset-playlist')).toHaveCount(0);
    await expect(page.getByRole('alert').filter({ hasText: /not found|could not|unavailable/i })).toHaveCount(0);
    const toast = await expectDeletedToast(page);
    expect(await postStatus(request, second.post)).toBe(404);
    await toast.getByTestId('toast-action').click();
    await expect.poll(() => postStatus(request, second.post), { message: 'Undo did not restore the post' }).toBe(200);
  });

  test('control: a prior standalone post that is still readable stays the destination with its URL state', async ({
    page,
    request,
  }) => {
    const first = await throwaway(request, 'prior-ok');
    const second = await throwaway(request, 'prior-ok-del');
    const origin = `/posts/${first.post}?ui15=prior#ui15-994`;
    await page.goto(origin);
    await expect(page.getByTestId('asset-playlist')).toHaveAttribute('open', '');
    await followInApp(page, `/posts/${second.post}`);
    await deleteThroughUi(page);
    await page.waitForURL((u) => u.pathname === `/posts/${first.post}`);
    const url = new URL(page.url());
    expect(url.pathname + url.search + url.hash).toBe(origin);
    await expect(page.getByTestId('asset-playlist')).toHaveAttribute('open', '');
    await expect(page.getByTestId('asset-playlist').getByRole('alert')).toHaveCount(0);
    await expectDeletedToast(page);
    expect(await postStatus(request, second.post)).toBe(404);
  });

  /** The focused element, described for the run log. */
  async function focused(page: Page) {
    return page.evaluate(() => {
      const a = document.activeElement as HTMLElement | null;
      if (!a || a === document.body) return 'body (focus dropped)';
      const id = a.getAttribute('data-testid');
      const name = a.getAttribute('aria-label') || (a.textContent ?? '').trim().slice(0, 30);
      return `${a.tagName.toLowerCase()}${id ? `[data-testid=${id}]` : ''} "${name}"${a.isConnected ? '' : ' (detached)'}`;
    });
  }

  test('while the destination post is still loading, nothing deletes the previous post: an open confirmation closes, Post actions stand down; then Delete reaches the destination', async ({
    page,
    request,
  }) => {
    const first = await throwaway(request, 'stale-src');
    const second = await throwaway(request, 'stale-dst');
    const titleOf = async (id: string) => String(((await (await request.get(`/api/v1/posts/${id}`)).json()) as { title: string }).title);
    const firstTitle = await titleOf(first.post);
    const secondTitle = await titleOf(second.post);
    // Every DELETE the page sends, and what it got back.
    const deletes: Array<{ path: string; status: number | null }> = [];
    page.on('request', (r) => {
      if (r.method() === 'DELETE') deletes.push({ path: new URL(r.url()).pathname, status: null });
    });
    page.on('response', (r) => {
      if (r.request().method() !== 'DELETE') return;
      const d = deletes.find((x) => x.path === new URL(r.url()).pathname && x.status === null);
      if (d) d.status = r.status();
    });
    // The destination's own read is held until the test releases it, so
    // the previous post stays on screen for as long as the case needs.
    let release!: () => void;
    const held = new Promise<void>((r) => (release = r));
    let heldReads = 0;
    await page.route(
      (u) => u.pathname === `/api/v1/posts/${second.post}`,
      async (route) => {
        if (route.request().method() !== 'GET') return route.fallback();
        heldReads++;
        await held;
        await route.fallback();
      },
    );

    await page.goto(`/posts/${first.post}?ui15=stale#ui15-994`);
    const dialog = page.getByTestId('asset-playlist');
    await expect(dialog).toHaveAttribute('open', '');
    await expect(dialog).toContainText(firstTitle);
    // A confirmation is open for the first post when the move starts.
    await dialog.getByRole('button', { name: 'Post actions' }).click();
    await page.getByTestId('post-delete').click();
    await expect(page.getByTestId('delete-confirm-submit')).toBeVisible();
    // Keyboard focus is inside the confirmation when the move starts.
    await expect.poll(() => page.evaluate(() => !!document.activeElement?.closest('[role="dialog"][aria-modal="true"]')), {
      message: 'focus is not in the confirmation',
    }).toBe(true);
    console.log('FOCUS-994', 'in confirmation', await focused(page));

    await followInApp(page, `/posts/${second.post}`);
    await expect.poll(() => heldReads, { message: 'the destination read was not requested' }).toBeGreaterThan(0);
    await expect(page.getByTestId('delete-confirm-submit'), 'the confirmation for the previous post stayed open after moving to another').toHaveCount(0);
    // The previous post is still shown (continuity) but cannot be acted on.
    await expect(dialog).toContainText(firstTitle);
    const actions = dialog.getByRole('button', { name: 'Post actions' });
    await expect(actions).toHaveAttribute('aria-disabled', 'true');
    // Focus is not dropped with the confirmation: it lands on the pending
    // Post actions, still in the viewer. Enter and Space there do nothing.
    console.log('FOCUS-994', 'after the stale confirmation closed', await focused(page));
    await expect(page.getByTestId('post-actions-pending'), 'focus was dropped when the stale confirmation closed').toBeFocused();
    await page.keyboard.press('Enter');
    await page.keyboard.press('Space');
    await expect(page.getByTestId('post-delete')).toHaveCount(0);
    await actions.click({ force: true });
    await expect(page.getByTestId('post-delete')).toHaveCount(0);
    expect(deletes, 'a DELETE was sent while the destination was loading').toEqual([]);

    // The destination arrives: its own actions, focus carried over, and its
    // own Delete, opened from the keyboard.
    release();
    await expect(dialog).toContainText(secondTitle);
    await expect(actions).not.toHaveAttribute('aria-disabled', 'true');
    await expect(actions, 'focus did not move to the real Post actions').toBeFocused();
    console.log('FOCUS-994', 'destination shown', await focused(page));
    await page.keyboard.press('Enter');
    await page.getByTestId('post-delete').click();
    await page.getByTestId('delete-confirm-submit').click();
    await page.waitForURL((u) => u.pathname === `/posts/${first.post}`);
    const toast = await expectDeletedToast(page);
    expect(deletes, 'Delete did not reach exactly the destination post').toEqual([{ path: `/api/v1/posts/${second.post}`, status: 204 }]);
    expect(await postStatus(request, second.post)).toBe(404);
    expect(await postStatus(request, first.post), 'the previous post was deleted').toBe(200);
    await toast.getByTestId('toast-action').click();
    await expect.poll(() => postStatus(request, second.post), { message: 'Undo did not restore the post' }).toBe(200);
  });

  test('a Delete already sent finishes for its own post: moving to another post meanwhile keeps that post on screen; one toast, Undo restores the deleted one', async ({
    page,
    request,
  }) => {
    const first = await throwaway(request, 'inflight-del');
    const second = await throwaway(request, 'inflight-next');
    const titleOf = async (id: string) => String(((await (await request.get(`/api/v1/posts/${id}`)).json()) as { title: string }).title);
    const secondTitle = await titleOf(second.post);
    const deletes: Array<{ method: string; path: string; status: number | null }> = [];
    page.on('request', (r) => {
      if (r.method() === 'DELETE') deletes.push({ method: r.method(), path: new URL(r.url()).pathname, status: null });
    });
    page.on('response', (r) => {
      if (r.request().method() !== 'DELETE') return;
      const d = deletes.find((x) => x.path === new URL(r.url()).pathname && x.status === null);
      if (d) d.status = r.status();
    });
    // The first post's DELETE, once sent, is held until the test releases it.
    let release!: () => void;
    const barrier = new Promise<void>((r) => (release = r));
    let heldDeletes = 0;
    await page.route(
      (u) => u.pathname === `/api/v1/posts/${first.post}`,
      async (route) => {
        if (route.request().method() !== 'DELETE') return route.fallback();
        heldDeletes++;
        await barrier;
        await route.fallback();
      },
    );
    try {
      await page.goto(`/posts/${first.post}?ui15=inflight#ui15-994`);
      const dialog = page.getByTestId('asset-playlist');
      await expect(dialog).toHaveAttribute('open', '');
      await deleteThroughUi(page);
      await expect.poll(() => heldDeletes, { message: 'the DELETE was not sent' }).toBe(1);

      // While it is in flight, the user moves on to another post.
      await followInApp(page, `/posts/${second.post}`);
      await expect(dialog).toContainText(secondTitle);

      // The DELETE resolves: acknowledged once, for the post it was sent for,
      // and the newer post stays on screen with no exit navigation.
      release();
      const toast = await expectDeletedToast(page);
      await expect(dialog).toHaveAttribute('open', '');
      expect(new URL(page.url()).pathname, 'the newer post was routed away').toBe(`/posts/${second.post}`);
      await expect(dialog).toContainText(secondTitle);
      expect(deletes).toEqual([{ method: 'DELETE', path: `/api/v1/posts/${first.post}`, status: 204 }]);
      expect(await postStatus(request, first.post)).toBe(404);
      expect(await postStatus(request, second.post), 'the newer post was deleted').toBe(200);
      await toast.getByTestId('toast-action').click();
      await expect.poll(() => postStatus(request, first.post), { message: 'Undo did not restore the deleted post' }).toBe(200);
      expect(new URL(page.url()).pathname).toBe(`/posts/${second.post}`);
    } finally {
      release();
    }
  });

  test('an origin whose overlay post became unreadable returns to the page without that overlay', async ({
    page,
    request,
  }) => {
    const first = await throwaway(request, 'overlay-gone');
    const second = await throwaway(request, 'overlay-gone-del');
    await page.goto(`/?post=${first.post}&ui15=overlay#ui15-994`);
    await expect(page.getByTestId('asset-playlist')).toHaveAttribute('open', '');
    await followInApp(page, `/posts/${second.post}`);
    await refuseRead(page, first.post);
    await deleteThroughUi(page);
    await page.waitForURL((u) => u.pathname === '/' && u.searchParams.get('ui15') === 'overlay');
    const url = new URL(page.url());
    expect(url.searchParams.has('post'), 'the unreadable post is still the overlay parameter').toBe(false);
    expect(url.hash).toBe('#ui15-994');
    await expect(page.getByTestId('asset-playlist')).toHaveCount(0);
    const toast = await expectDeletedToast(page);
    await toast.getByTestId('toast-action').click();
    await expect.poll(() => postStatus(request, second.post)).toBe(200);
  });
});

// #729 / ADR 0076: until frame timing is proven for the source being
// played, a video is time-addressed. No FPS, frame index or frame count
// anywhere; steps are labelled relative time seeks; positions come from
// the media element's own currentTime. Audio keeps its 1 ms unit.
test.describe('UI-15 #729 video time mode (no timing evidence)', () => {
  type TMember = {
    asset_id?: string;
    restricted?: boolean;
    asset?: { id: string; file_extension?: string; file_hash?: string; preview_available?: boolean };
  };
  const VIDEO_EXTS = ['mp4', 'webm', 'mov', 'mkv', 'm4v'];
  const AUDIO_EXTS = ['mp3', 'ogg', 'oga', 'wav', 'flac', 'm4a', 'aac', 'opus'];

  /** A post holding a readable member of the kind, chosen by predicate.
   *  For video: two or more members, so ← / → could move somewhere.
   *  `prefer` (optional) is tried first across every post, then any
   *  extension of the kind. */
  async function pickPostWith(page: Page, kind: 'video' | 'audio', prefer: string[] = []) {
    const exts = kind === 'video' ? VIDEO_EXTS : AUDIO_EXTS;
    const res = await page.request.get(`/api/v1/posts?kind=${kind}&limit=50`);
    expect(res.status()).toBe(200);
    const posts = ((await res.json()).items ?? []) as Array<{ id: string; members?: TMember[] }>;
    for (const want of [prefer, exts]) {
      if (want.length === 0) continue;
      for (const p of posts) {
        const ms = p.members ?? [];
        if (kind === 'video' && ms.length < 2) continue;
        const m = ms.find(
          (x) =>
            !x.restricted &&
            !!x.asset?.file_hash &&
            (kind === 'audio' || !!x.asset.preview_available) &&
            want.includes((x.asset.file_extension ?? '').toLowerCase()),
        );
        if (m)
          return {
            postId: p.id,
            assetId: m.asset!.id,
            ext: (m.asset!.file_extension ?? '').toLowerCase(),
            hash: m.asset!.file_hash ?? '',
          };
      }
    }
    throw new Error(`no post among the newest 50 ${kind} posts fits the ${kind} fixture predicate`);
  }

  /** Open the post on that member: postSource starts at cover_asset_id. */
  async function openOn(page: Page, postId: string, assetId: string) {
    await page.route(
      (url) => url.pathname === `/api/v1/posts/${postId}`,
      async (route) => {
        if (route.request().method() !== 'GET') return route.continue();
        const res = await route.fetch();
        const body = (await res.json()) as { cover_asset_id?: string };
        body.cover_asset_id = assetId;
        await route.fulfill({ response: res, json: body });
      },
    );
    await page.goto(`/?post=${postId}`);
    const dialog = page.getByTestId('asset-playlist');
    await expect(dialog).toHaveAttribute('open', '');
    return dialog;
  }

  const media = (page: Page) => page.getByTestId('asset-playlist').locator('video, audio').first();
  const now = (page: Page) => media(page).evaluate((m) => (m as HTMLMediaElement).currentTime);
  async function loaded(page: Page): Promise<number> {
    await expect
      .poll(() => media(page).evaluate((m) => ((m as HTMLMediaElement).readyState >= 1 ? (m as HTMLMediaElement).duration : 0)), {
        timeout: 30_000,
        message: 'the media element never loaded metadata',
      })
      .toBeGreaterThan(0);
    return media(page).evaluate((m) => (m as HTMLMediaElement).duration);
  }
  async function jumpTo(page: Page, value: string) {
    await page.keyboard.press('g');
    const input = page.getByTestId('viewer-jump-input');
    await expect(input).toBeVisible();
    await input.fill(value);
    await input.press('Enter');
    await expect(input).toHaveCount(0);
  }
  const ELAPSED = /^\d+:\d{2}\.\d{3}/;

  test('desktop: time display, labelled seeks, jump to a second, loop; arrows never leave the video', async ({ page }) => {
    // A real exact-frame-eligible original (MP4/M4V) when the corpus has
    // one, so the offered Go to frame control is exercised against the
    // absent timing; any readable video otherwise.
    const { postId, assetId, ext, hash } = await pickPostWith(page, 'video', ['mp4', 'm4v']);
    // The absent-timing condition is controlled, not assumed from how the
    // corpus was rendered: this page's GET for this asset's timing
    // document answers 404. Nothing else is routed.
    let timingReads = 0;
    await page.route(
      (url) => url.pathname === `/api/v1/assets/${assetId}/variants/review-timing-v1.json`,
      (route) => {
        if (route.request().method() !== 'GET') return route.continue();
        timingReads++;
        return route.fulfill({ status: 404, contentType: 'application/json', body: '{"error":"not found"}' });
      },
    );
    const dialog = await openOn(page, postId, assetId);
    const duration = await loaded(page);
    expect(duration, 'fixture: the video must be at least 4 s long').toBeGreaterThanOrEqual(4);
    await page.keyboard.press('k');
    await expect.poll(() => media(page).evaluate((m) => (m as HTMLMediaElement).paused)).toBe(true);

    // No FPS, frame index or frame count: elapsed time only.
    const hud = dialog.getByTestId('viewer-transport-time');
    await expect(hud).toHaveText(ELAPSED);
    await expect(hud).not.toHaveText(/\bf\d|fps/i);
    // Whether exact frames are OFFERED is decided from setup evidence, the
    // same conditions the viewer applies, never from whether the control
    // rendered: an unrestricted MP4/M4V original with a full source hash and
    // a positive duration (the fixture, checked above), in a secure context
    // with WebCodecs. CI serves this suite over plain HTTP
    // (http://app.aa:8080), which is not a secure context, so there the
    // capability is deliberately absent; on localhost it is present.
    const env = await page.evaluate(() => ({
      secure: window.isSecureContext,
      decoder: typeof (window as unknown as { VideoDecoder?: unknown }).VideoDecoder === 'function',
    }));
    const eligibleFixture = ['mp4', 'm4v'].includes(ext) && /^[0-9a-f]{64}$/.test(hash) && duration > 0;
    const offered = eligibleFixture && env.secure && env.decoder;
    test.info().annotations.push({
      type: 'frame-review',
      description: offered
        ? `offered: ${ext} original, secure context, WebCodecs`
        : `withheld: ${[
            !eligibleFixture && `${ext} original is not exact-frame eligible`,
            !env.secure && 'not a secure context',
            !env.decoder && 'no WebCodecs VideoDecoder',
          ]
            .filter(Boolean)
            .join(', ')}`,
    });
    // Where the UI offers exact frames, a typed frame reads the timing
    // document, meets the 404 and falls back: elapsed time only, a short
    // unavailable status, never a frame index. Where it does not, there is
    // no frame control, no frame readout and no timing read at all.
    const goto = dialog.getByTestId('viewer-frame-goto');
    if (offered) {
      await expect(goto, `Go to frame is offered for a ${ext} original`).toHaveText('Go to frame');
      await goto.click();
      await dialog.getByTestId('viewer-frame-input').fill('10');
      await dialog.getByTestId('viewer-frame-input').press('Enter');
      await expect(dialog.getByTestId('viewer-frame-status')).toHaveText("Frame review isn't available for this video", { timeout: 15_000 });
      expect(timingReads, 'the typed frame read the (absent) timing document once').toBe(1);
      await expect(dialog.getByTestId('viewer-frame-readout')).toHaveCount(0);
      await expect(goto).toHaveText('Go to frame');
      await expect(hud).toHaveText(ELAPSED);
      await expect(hud).not.toHaveText(/\bf\d|fps|Frame \d/i);
    } else {
      await expect(goto, `no exact-frame control for a ${ext} original here`).toHaveCount(0);
      await expect(dialog.getByTestId('viewer-frame-readout')).toHaveCount(0);
      expect(timingReads, 'no timing document is read where frames are not offered').toBe(0);
    }
    await dialog.getByTestId('viewer-more-trigger').click();
    const panel = dialog.getByTestId('viewer-more-panel');
    await expect(panel.getByTestId('viewer-about-time-mode')).toBeVisible();
    await expect(panel).not.toContainText('FPS');
    await expect(panel).not.toContainText('Frames:');
    await page.keyboard.press('Escape');
    await expect(panel).toHaveCount(0);

    // Time-labelled controls (#1830): the short seeks are direct on the
    // transport; the long seeks and Jump are in Playback settings.
    const settings = dialog.getByTestId('viewer-transport-settings');
    const tmenu = page.getByTestId('viewer-transport-menu');
    await expect(dialog.getByTestId('viewer-seek-back')).toHaveAttribute('aria-label', 'Back 1 s');
    await expect(dialog.getByTestId('viewer-seek-forward')).toHaveAttribute('aria-label', 'Forward 1 s');
    await settings.click();
    await expect(tmenu).toBeVisible();
    for (const [id, name] of [
      ['viewer-seek-back-long', 'Back 10 s'],
      ['viewer-seek-forward-long', 'Forward 10 s'],
    ] as const) {
      await expect(tmenu.getByTestId(id)).toHaveText(new RegExp(`^${name}`));
    }
    await expect(tmenu.getByTestId('viewer-transport-jump')).toHaveText('Jump to time (G)');
    await page.keyboard.press('Escape');
    await expect(tmenu).toHaveCount(0);
    await expect(dialog.getByTestId('viewer-scrubber')).toHaveAttribute(
      'aria-valuetext',
      /^\d+:\d{2}\.\d{3} of \d+:\d{2}\.\d{3}$/,
    );
    await expect(dialog.getByText('Seek back / forward 1 s')).toHaveCount(1);

    // Jump to a known second: plain seconds, then the colon form.
    await jumpTo(page, '2.5');
    await expect.poll(() => now(page)).toBeCloseTo(2.5, 1);
    await expect(hud).toHaveText(/^0:02\.\d{3}/);
    await jumpTo(page, '0:01.250');
    await expect.poll(() => now(page)).toBeCloseTo(1.25, 1);

    // Arrow seeks are relative time seeks, owned by the viewer: the post,
    // the URL and the selected member all stay put.
    const urlBefore = page.url();
    const selected = dialog.locator('[aria-current="true"]');
    const selectedLabel = await selected.getAttribute('aria-label');
    const t0 = await now(page);
    await page.keyboard.press('ArrowRight');
    await expect.poll(() => now(page)).toBeCloseTo(t0 + 1, 1);
    await page.keyboard.press('Shift+ArrowLeft');
    await expect.poll(() => now(page)).toBeCloseTo(0, 1);
    await page.keyboard.press('ArrowLeft');
    await expect.poll(() => now(page)).toBeCloseTo(0, 1);
    expect(page.url()).toBe(urlBefore);
    await expect(selected).toHaveAttribute('aria-label', selectedLabel ?? '');
    await expect(media(page)).toHaveCount(1);

    // The direct seek buttons use the same rule.
    await dialog.getByTestId('viewer-seek-forward').click();
    await expect.poll(() => now(page)).toBeCloseTo(1, 1);
    await dialog.getByTestId('viewer-seek-back').click();
    await expect.poll(() => now(page)).toBeCloseTo(0, 1);

    // A bounded loop, labelled by time, holds playback inside it.
    await jumpTo(page, '1');
    await page.keyboard.press('i');
    await jumpTo(page, '2');
    await page.keyboard.press('o');
    // Desktop: loop in / out are direct transport buttons (#1830).
    await expect(dialog.getByTestId('viewer-loop-in')).toHaveText(/\(0:01\.\d{3}\)/);
    await expect(dialog.getByTestId('viewer-loop-out')).toHaveText(/\(0:02\.\d{3}\)/);
    await jumpTo(page, '1');
    await page.keyboard.press('l');
    await expect.poll(() => media(page).evaluate((m) => (m as HTMLMediaElement).paused)).toBe(false);
    await page.waitForTimeout(2500);
    const looped = await now(page);
    expect(looped, `playback left the 1 s – 2 s loop (at ${looped})`).toBeGreaterThanOrEqual(0.9);
    expect(looped).toBeLessThanOrEqual(2.4);
    await page.keyboard.press('k');
    // Time navigation never touched frame timing: one read where a frame
    // was typed, none where frames are not offered.
    expect(timingReads, 'time navigation read the timing document').toBe(offered ? 1 : 0);
  });

  test('390px: the jump control stays on screen with the default pane, and seeks by time', async ({ browser }) => {
    const ctx = await browser.newContext({
      storageState: ADMIN_STATE_PATH,
      viewport: { width: 390, height: 844 },
      hasTouch: true,
      isMobile: true,
    });
    try {
      const page = await ctx.newPage();
      const { postId, assetId } = await pickPostWith(page, 'video');
      const dialog = await openOn(page, postId, assetId);
      await loaded(page);
      const hud = dialog.getByTestId('viewer-transport-time');
      await expect(hud).toHaveText(ELAPSED);
      await expect(hud).not.toHaveText(/\bf\d|fps/i);
      // Jump lives in Playback settings since #1830; both stay on screen.
      await dialog.getByTestId('viewer-transport-settings').tap();
      const jump = page.getByTestId('viewer-transport-menu').getByTestId('viewer-transport-jump');
      await expect(jump).toBeVisible();
      const box = await jump.boundingBox();
      expect(box, 'jump control has no box').toBeTruthy();
      expect(box!.x, 'jump control is off the left edge').toBeGreaterThanOrEqual(0);
      expect(box!.x + box!.width, 'jump control is off the right edge').toBeLessThanOrEqual(390);
      await jump.tap();
      const input = dialog.getByTestId('viewer-jump-input');
      await expect(input).toBeVisible();
      const ib = (await input.boundingBox())!;
      expect(ib.x).toBeGreaterThanOrEqual(0);
      expect(ib.x + ib.width).toBeLessThanOrEqual(390);
      await input.fill('2');
      await input.press('Enter');
      await expect.poll(() => now(page)).toBeCloseTo(2, 1);
    } finally {
      await closeOwnedContext(ctx);
    }
  });

  test('audio keeps its 1 ms step and millisecond display', async ({ page }) => {
    const { postId, assetId } = await pickPostWith(page, 'audio');
    const dialog = await openOn(page, postId, assetId);
    const duration = await loaded(page);
    await page.keyboard.press('k');
    await expect.poll(() => media(page).evaluate((m) => (m as HTMLMediaElement).paused)).toBe(true);
    // Audio's jump keeps its existing parser ("5.2s" is seconds). Inside
    // the clip, leaving room for the two steps below.
    const target = Math.round(Math.min(1, duration / 2) * 1000) / 1000;
    await jumpTo(page, `${target.toFixed(3)}s`);
    await expect.poll(() => now(page)).toBeCloseTo(target, 2);
    const t0 = await now(page);
    await page.keyboard.press('ArrowRight');
    await expect.poll(() => now(page)).toBeCloseTo(t0 + 0.001, 3);
    const t1 = await now(page);
    await page.keyboard.press('Shift+ArrowRight');
    await expect.poll(() => now(page)).toBeCloseTo(t1 + 0.01, 3);
    await expect(dialog.getByTestId('viewer-transport-time')).toHaveText(ELAPSED);
    await expect(dialog.getByRole('button', { name: 'Forward 1 s', exact: true })).toHaveCount(0);
  });
});

// #1836: press-and-drag on the video timeline follows the pointer. Real
// playable video (seeded HLS), real pointer input: the media element's
// own currentTime is the measure, and it must move while the button or
// finger is still down.
test.describe('UI-15 #1836 video pointer scrub', () => {
  type SMember = {
    restricted?: boolean;
    asset?: { id: string; file_extension?: string; file_hash?: string; preview_available?: boolean };
  };

  async function openVideo(page: Page) {
    const res = await page.request.get('/api/v1/posts?kind=video&limit=50');
    expect(res.status()).toBe(200);
    const posts = ((await res.json()).items ?? []) as Array<{ id: string; members?: SMember[] }>;
    let pick: { postId: string; assetId: string } | null = null;
    for (const p of posts) {
      const m = (p.members ?? []).find(
        (x) =>
          !x.restricted &&
          !!x.asset?.file_hash &&
          !!x.asset.preview_available &&
          ['mp4', 'webm', 'mov', 'mkv', 'm4v'].includes((x.asset.file_extension ?? '').toLowerCase()),
      );
      if (m) {
        pick = { postId: p.id, assetId: m.asset!.id };
        break;
      }
    }
    expect(pick, 'no readable seeded video among the newest 50 video posts').toBeTruthy();
    await page.route(
      (url) => url.pathname === `/api/v1/posts/${pick!.postId}`,
      async (route) => {
        if (route.request().method() !== 'GET') return route.continue();
        const r = await route.fetch();
        const body = (await r.json()) as { cover_asset_id?: string };
        body.cover_asset_id = pick!.assetId;
        await route.fulfill({ response: r, json: body });
      },
    );
    await page.goto(`/?post=${pick!.postId}`);
    const dialog = page.getByTestId('asset-playlist');
    await expect(dialog).toHaveAttribute('open', '');
    const video = dialog.locator('video').first();
    await expect
      .poll(() => video.evaluate((v) => ((v as HTMLVideoElement).readyState >= 1 ? (v as HTMLVideoElement).duration : 0)), {
        timeout: 30_000,
      })
      .toBeGreaterThan(0);
    const duration = await video.evaluate((v) => (v as HTMLVideoElement).duration);
    expect(duration, 'fixture: the video must be at least 4 s long').toBeGreaterThanOrEqual(4);
    const rail = dialog.getByTestId('viewer-scrubber');
    await expect(rail).toBeVisible();
    return { dialog, video, rail, duration };
  }

  const t = (video: import('@playwright/test').Locator) => video.evaluate((v) => (v as HTMLVideoElement).currentTime);
  const paused = (video: import('@playwright/test').Locator) => video.evaluate((v) => (v as HTMLVideoElement).paused);
  async function railPoint(rail: import('@playwright/test').Locator, pct: number) {
    const b = (await rail.boundingBox())!;
    return { x: b.x + b.width * pct, y: b.y + b.height / 2, box: b };
  }
  /** Within 2 % of the clip or 0.3 s, whichever is larger. */
  const near = (duration: number) => Math.max(0.3, duration * 0.02);

  test('mouse, paused: press seeks, a held drag follows, a move off the rail still applies x, release settles once', async ({ page }) => {
    const { dialog, video, rail, duration } = await openVideo(page);
    await page.keyboard.press('k');
    await expect.poll(() => paused(video)).toBe(true);
    const hud = dialog.getByTestId('viewer-transport-time');
    const times: Record<string, number> = { duration, before_press: await t(video) };

    const a = await railPoint(rail, 0.2);
    await page.mouse.move(a.x, a.y);
    await page.mouse.down();
    await expect.poll(async () => Math.abs((await t(video)) - 0.2 * duration)).toBeLessThan(near(duration));
    times.after_press_20 = await t(video);
    const hudAtPress = await hud.textContent();

    // Still held: the media time and the time label follow the pointer.
    const b = await railPoint(rail, 0.61);
    await page.mouse.move(b.x, b.y, { steps: 6 });
    await expect.poll(async () => Math.abs((await t(video)) - 0.61 * duration)).toBeLessThan(near(duration));
    await expect(hud).not.toHaveText(hudAtPress ?? '');
    await expect(rail).toHaveAttribute('data-scrubbing', 'true');
    times.held_at_61 = await t(video);

    // Off the rail vertically: only the horizontal position counts.
    const c = await railPoint(rail, 0.4);
    await page.mouse.move(c.x, c.y - 150, { steps: 4 });
    await expect.poll(async () => Math.abs((await t(video)) - 0.4 * duration)).toBeLessThan(near(duration));
    times.held_off_rail_at_40 = await t(video);

    // Release there: settles at that point, exactly one seek, still paused.
    await video.evaluate((v) => {
      (window as unknown as { __seeks: number }).__seeks = 0;
      v.addEventListener('seeking', () => ((window as unknown as { __seeks: number }).__seeks += 1));
    });
    await page.mouse.up();
    await expect(rail).not.toHaveAttribute('data-scrubbing', 'true');
    await expect.poll(async () => Math.abs((await t(video)) - 0.4 * duration)).toBeLessThan(near(duration));
    await expect.poll(() => page.evaluate(() => (window as unknown as { __seeks: number }).__seeks)).toBeGreaterThanOrEqual(1);
    await page.evaluate(() => new Promise((r) => requestAnimationFrame(() => requestAnimationFrame(r))));
    expect(await page.evaluate(() => (window as unknown as { __seeks: number }).__seeks), 'a click seeked again after the drag').toBe(1);
    expect(await paused(video)).toBe(true);
    times.after_release = await t(video);
    console.log('SCRUB-TIMES', JSON.stringify(times));
    await expect(dialog.getByTestId('viewer-scrubber')).toHaveAttribute('aria-valuetext', /^\d+:\d{2}\.\d{3} of \d+:\d{2}\.\d{3}$/);

    // An ordinary click still seeks.
    const d = await railPoint(rail, 0.75);
    await page.mouse.click(d.x, d.y);
    await expect.poll(async () => Math.abs((await t(video)) - 0.75 * duration)).toBeLessThan(near(duration));
  });

  test('mouse, playing: the drag pauses the clip and release resumes it', async ({ page }) => {
    const { video, rail, duration } = await openVideo(page);
    await page.keyboard.press('l');
    await expect.poll(() => paused(video)).toBe(false);
    const a = await railPoint(rail, 0.3);
    await page.mouse.move(a.x, a.y);
    await page.mouse.down();
    await expect.poll(() => paused(video)).toBe(true);
    const b = await railPoint(rail, 0.55);
    await page.mouse.move(b.x, b.y, { steps: 5 });
    await expect.poll(async () => Math.abs((await t(video)) - 0.55 * duration)).toBeLessThan(near(duration));
    expect(await paused(video), 'playback ran during the drag').toBe(true);
    await page.mouse.up();
    await expect.poll(() => paused(video)).toBe(false);
    const landed = await t(video);
    expect(landed).toBeGreaterThanOrEqual(0.55 * duration - near(duration));
  });

  test('zoomed rail: the pointer maps on the inner track and the rail does not scroll under the drag', async ({ page }) => {
    const { video, rail, duration } = await openVideo(page);
    await page.keyboard.press('k');
    await expect.poll(() => paused(video)).toBe(true);
    const outer = rail.locator('xpath=..');
    const ob = (await outer.boundingBox())!;
    // Zoom around the right side so the inner track is scrolled, not flush left.
    await page.mouse.move(ob.x + ob.width * 0.8, ob.y + ob.height / 2);
    // One Ctrl+wheel step (1.25×) through the viewer's own zoom handler.
    await page.keyboard.down('Control');
    await page.mouse.wheel(0, -100);
    await page.keyboard.up('Control');
    await expect.poll(async () => (await rail.boundingBox())!.width).toBeGreaterThan(ob.width * 1.2);
    // The zoomed track stays ON the rail (it used to be pushed below it and
    // clipped, so nothing on a zoomed rail could be pressed).
    await expect.poll(async () => Math.abs((await rail.boundingBox())!.y - ob.y)).toBeLessThan(1);
    // The zoom handler scrolls on the next frame: wait until the rail is still.
    await outer.evaluate(
      (el) =>
        new Promise<void>((resolve) => {
          let last = el.scrollLeft;
          let still = 0;
          const tick = () => {
            if (el.scrollLeft === last) still += 1;
            else { still = 0; last = el.scrollLeft; }
            if (still >= 5) resolve();
            else requestAnimationFrame(tick);
          };
          requestAnimationFrame(tick);
        }),
    );
    const pctAt = async (x: number) => {
      const ib = (await rail.boundingBox())!;
      return (x - ib.x) / ib.width;
    };
    const y = ob.y + ob.height / 2;
    const x1 = ob.x + ob.width * 0.3;
    // Past the auto-scroll margin (85 % of the visible rail): without the
    // drag guard the rail would scroll to chase the playhead.
    const x2 = ob.x + ob.width * 0.92;
    await page.mouse.move(x1, y);
    await page.mouse.down();
    const scrollAtPress = await outer.evaluate((el) => el.scrollLeft);
    await page.mouse.move(x2, y, { steps: 5 });
    // Measured on the inner track as it stands during the held drag.
    const p2 = await pctAt(x2);
    expect(Math.abs(p2 - (x2 - ob.x) / ob.width), 'the zoomed map must differ from the plain rail map').toBeGreaterThan(0.01);
    await expect.poll(async () => Math.abs((await t(video)) - p2 * duration)).toBeLessThan(near(duration));
    expect(await outer.evaluate((el) => el.scrollLeft), 'the rail scrolled under the drag').toBe(scrollAtPress);
    await page.mouse.up();
    await expect.poll(async () => Math.abs((await t(video)) - p2 * duration)).toBeLessThan(near(duration));
  });

  test('a late pre-seek frame callback cannot pull the clock back, held or just after release', async ({ page }) => {
    // Browser-side harness: record each real presented-frame callback, and
    // on demand HOLD the app's next registration instead of delivering it,
    // so a pre-seek frame's metadata can be delivered after a later seek.
    await page.addInitScript(() => {
      type Cb = (now: number, meta: VideoFrameCallbackMetadata) => void;
      const w = window as unknown as {
        __rvfc: { hold: boolean; held: Cb[]; last: VideoFrameCallbackMetadata | null; stale: VideoFrameCallbackMetadata | null };
      };
      w.__rvfc = { hold: false, held: [], last: null, stale: null };
      const native = HTMLVideoElement.prototype.requestVideoFrameCallback;
      HTMLVideoElement.prototype.requestVideoFrameCallback = function (this: HTMLVideoElement, cb: Cb) {
        if (w.__rvfc.hold) {
          w.__rvfc.held.push(cb);
          return 0;
        }
        return native.call(this, (now: number, meta: VideoFrameCallbackMetadata) => {
          w.__rvfc.last = { ...meta };
          cb(now, meta);
        });
      };
    });
    const { dialog, video, rail, duration } = await openVideo(page);
    await page.keyboard.press('k');
    await expect.poll(() => paused(video)).toBe(true);
    const hud = dialog.getByTestId('viewer-transport-time');

    // A real presented frame from BEFORE any seek: keep its metadata.
    await expect.poll(() => page.evaluate(() => (window as unknown as { __rvfc: { last: unknown } }).__rvfc.last !== null)).toBe(true);
    const staleTime = await page.evaluate(() => {
      const r = (window as unknown as { __rvfc: { last: { mediaTime: number }; stale: unknown } }).__rvfc;
      r.stale = { ...r.last };
      return r.last.mediaTime;
    });

    /** Video time, slider value and HUD time: all three, in seconds. */
    const clocks = async () => ({
      media: await t(video),
      slider: Number(await rail.getAttribute('aria-valuenow')),
      hud: await hud.textContent().then((txt) => {
        const m = (txt ?? '').match(/(?:(\d+):)?(\d+):(\d{2})\.(\d{3})/);
        if (!m) return NaN;
        return (m[1] ? +m[1] * 3600 : 0) + +m[2] * 60 + +m[3] + +m[4] / 1000;
      }),
    });
    const deliverStale = () =>
      page.evaluate(() => {
        const r = (window as unknown as {
          __rvfc: { hold: boolean; held: Array<(n: number, m: unknown) => void>; stale: unknown };
        }).__rvfc;
        // Still holding: the app's re-registration is captured again, so no
        // fresh frame can correct whatever this stale delivery writes.
        const cb = r.held.shift()!;
        cb(performance.now(), r.stale);
      });
    const heldCount = () => page.evaluate(() => (window as unknown as { __rvfc: { held: unknown[] } }).__rvfc.held.length);
    const target = 0.61 * duration;
    const agree = async (want: number) => {
      await expect.poll(async () => Math.abs((await clocks()).media - want)).toBeLessThan(near(duration));
      await expect
        .poll(async () => {
          const c = await clocks();
          return Math.max(Math.abs(c.slider - c.media), Math.abs(c.hud - c.media));
        }, { message: 'the slider or HUD disagrees with the video (a stale frame time won)' })
        .toBeLessThan(0.25);
    };

    // Hold the chain, press at 20 %: the seek's frame re-registers the
    // app's callback, and that registration is held.
    await page.evaluate(() => {
      (window as unknown as { __rvfc: { hold: boolean } }).__rvfc.hold = true;
    });
    const a = await railPoint(rail, 0.2);
    await page.mouse.move(a.x, a.y);
    await page.mouse.down();
    await expect.poll(heldCount).toBeGreaterThanOrEqual(1);
    // Still held, drag to 61 %, then deliver the PRE-seek frame's callback.
    const b = await railPoint(rail, 0.61);
    await page.mouse.move(b.x, b.y, { steps: 5 });
    await expect.poll(async () => Math.abs((await t(video)) - target)).toBeLessThan(near(duration));
    expect(staleTime, 'fixture: the stale frame must be far from the target').toBeLessThan(target - 2 * near(duration));
    await deliverStale();
    await page.evaluate(() => new Promise((r) => requestAnimationFrame(() => requestAnimationFrame(r))));
    console.log('STALE-CLOCKS held', JSON.stringify({ staleTime, target, ...(await clocks()) }));
    await agree(target);

    // Just after release: move to 45 % (still held, callbacks still held),
    // release there, then deliver the stale frame once more.
    const target2 = 0.45 * duration;
    const c = await railPoint(rail, 0.45);
    await page.mouse.move(c.x, c.y, { steps: 3 });
    await page.mouse.up();
    await expect.poll(async () => Math.abs((await t(video)) - target2)).toBeLessThan(near(duration));
    await expect.poll(heldCount).toBeGreaterThanOrEqual(1);
    await deliverStale();
    await page.evaluate(() => new Promise((r) => requestAnimationFrame(() => requestAnimationFrame(r))));
    console.log('STALE-CLOCKS released', JSON.stringify({ staleTime, target: target2, ...(await clocks()) }));
    await agree(target2);
    expect(await paused(video)).toBe(true);
  });

  test('touch, 390px: a held finger drag follows and release settles', async ({ browser }) => {
    const ctx = await browser.newContext({
      storageState: ADMIN_STATE_PATH,
      viewport: { width: 390, height: 844 },
      hasTouch: true,
      isMobile: true,
    });
    try {
      const page = await ctx.newPage();
      const { video, rail, duration } = await openVideo(page);
      await video.evaluate((v) => (v as HTMLVideoElement).pause());
      await expect.poll(() => paused(video)).toBe(true);
      const cdp = await ctx.newCDPSession(page);
      const touch = (type: 'touchStart' | 'touchMove' | 'touchEnd', x: number, y: number) =>
        cdp.send('Input.dispatchTouchEvent', {
          type,
          touchPoints: type === 'touchEnd' ? [] : [{ x: Math.round(x), y: Math.round(y), id: 1 }],
        });
      const a = await railPoint(rail, 0.2);
      await touch('touchStart', a.x, a.y);
      await expect.poll(async () => Math.abs((await t(video)) - 0.2 * duration)).toBeLessThan(near(duration));
      for (const pct of [0.3, 0.45, 0.6, 0.7]) {
        const p = await railPoint(rail, pct);
        await touch('touchMove', p.x, p.y);
      }
      await expect.poll(async () => Math.abs((await t(video)) - 0.7 * duration)).toBeLessThan(near(duration));
      await touch('touchEnd', 0, 0);
      await expect.poll(async () => Math.abs((await t(video)) - 0.7 * duration)).toBeLessThan(near(duration));
      expect(await paused(video)).toBe(true);
    } finally {
      await closeOwnedContext(ctx);
    }
  });

  // ---- hover preview placement, end cue and timestamp ----
  // The cue file and sheet are generated here, cut to the open clip's own
  // duration, so every case knows which cell belongs to which time and none
  // depends on what the corpus's worker has rendered.
  const COLS = 5;
  const CUES = 20;
  type Shape = { name: string; w: number; h: number };
  const LANDSCAPE: Shape = { name: 'landscape', w: 240, h: 134 };
  const PORTRAIT: Shape = { name: 'portrait', w: 134, h: 240 };

  /** `CUES` equal cues over [0, end]. `padding` appends the zero-length cue older sheets carry. */
  function cueFile(shape: Shape, end: number, padding = false) {
    const stamp = (s: number) => new Date(Math.round(s * 1000)).toISOString().slice(11, 23);
    const row = (a: number, b: number, i: number) =>
      `${stamp(a)} --> ${stamp(b)}\nsprites.jpg#xywh=${(i % COLS) * shape.w},${Math.floor(i / COLS) * shape.h},${shape.w},${shape.h}\n`;
    const rows = Array.from({ length: CUES }, (_, i) => row((end * i) / CUES, (end * (i + 1)) / CUES, i));
    if (padding) rows.push(row(end, end, CUES));
    return `WEBVTT\n\n${rows.join('\n')}`;
  }
  /** One flat colour per cell. SVG, so no binary fixture is needed. */
  function sheetSvg(shape: Shape) {
    const cell = (_: unknown, i: number) =>
      `<rect x="${(i % COLS) * shape.w}" y="${Math.floor(i / COLS) * shape.h}" width="${shape.w}" height="${shape.h}" fill="hsl(${i * 17} 70% 50%)"/>`;
    const w = COLS * shape.w;
    const h = (CUES / COLS + 1) * shape.h;
    return `<svg xmlns="http://www.w3.org/2000/svg" width="${w}" height="${h}">${Array.from({ length: CUES }, cell).join('')}</svg>`;
  }
  type Sprites = { vtt: string | null; sheet: string | null; hold?: Promise<void> };
  async function serveSprites(page: Page, s: Sprites) {
    await page.route(/\/variants\/sprites\.vtt$/, (r) =>
      s.vtt === null ? r.fulfill({ status: 404, body: '' }) : r.fulfill({ status: 200, contentType: 'text/vtt', body: s.vtt }));
    await page.route(/\/variants\/sprites\.jpg$/, async (r) => {
      if (s.hold) await s.hold;
      if (s.sheet === null) return r.fulfill({ status: 404, body: '' });
      return r.fulfill({ status: 200, contentType: 'image/svg+xml', body: s.sheet });
    });
  }

  /** The preview as drawn: its box, the cell it shows and its timestamp. The
   *  thumbnail is found by its sheet, the box around it is its parent. */
  async function readPreview(page: Page) {
    return page.evaluate(() => {
      const thumb = document.querySelector<HTMLElement>('div[style*="variants/sprites.jpg"]');
      const box = thumb?.parentElement ?? document.querySelector<HTMLElement>('[data-testid="viewer-scrub-preview"]');
      const rect = (e: Element) => {
        const b = e.getBoundingClientRect();
        return { left: b.left, top: b.top, right: b.right, bottom: b.bottom, width: b.width, height: b.height };
      };
      const m = /(\d+):(\d{2})\.(\d{3})/.exec(box?.textContent ?? '');
      const pos = thumb ? getComputedStyle(thumb).backgroundPosition.split(' ').map(parseFloat) : null;
      return {
        box: box ? rect(box) : null,
        thumb: thumb ? rect(thumb) : null,
        pos,
        seconds: m ? +m[1] * 60 + +m[2] + +m[3] / 1000 : null,
        view: { w: document.documentElement.clientWidth, h: document.documentElement.clientHeight },
      };
    });
  }
  /** Settled: the thumbnail's sheet has loaded, or there is none to wait for. */
  async function preview(page: Page, withThumb: boolean) {
    await expect.poll(async () => {
      const p = await readPreview(page);
      return { shown: p.box !== null, thumb: p.thumb !== null };
    }, { message: withThumb ? 'the preview shows its thumbnail and time' : 'the time shows without a thumbnail' })
      .toEqual({ shown: true, thumb: withThumb });
    return readPreview(page);
  }
  type Preview = Awaited<ReturnType<typeof preview>>;
  function expectWhole(p: Preview, where: string) {
    const b = p.box!;
    expect(b.left, `${where}: cut off on the left`).toBeGreaterThanOrEqual(0);
    expect(b.right, `${where}: cut off on the right`).toBeLessThanOrEqual(p.view.w);
    expect(b.top, `${where}: cut off at the top`).toBeGreaterThanOrEqual(0);
    expect(b.bottom, `${where}: cut off at the bottom`).toBeLessThanOrEqual(p.view.h);
  }
  /** Which cue the thumbnail shows, from its position on the sheet. */
  function shownCue(p: Preview, shape: Shape) {
    const scale = p.thumb!.width / shape.w;
    return Math.round(Math.abs(p.pos![0]) / (shape.w * scale)) + COLS * Math.round(Math.abs(p.pos![1]) / (shape.h * scale));
  }

  type Pointer = { to: (pct: number) => Promise<number>; press: () => Promise<void>; end: () => Promise<void> };
  /** A held drag with real mouse or real touch input; `to` returns the x it used. */
  async function pointer(page: Page, rail: import('@playwright/test').Locator, touch: boolean): Promise<Pointer> {
    const cdp = touch ? await page.context().newCDPSession(page) : null;
    const send = (type: 'touchStart' | 'touchMove' | 'touchEnd', x = 0, y = 0) =>
      cdp!.send('Input.dispatchTouchEvent', { type, touchPoints: type === 'touchEnd' ? [] : [{ x, y, id: 1 }] });
    const at = async (pct: number) => {
      const b = (await rail.locator('xpath=..').boundingBox())!;
      return { x: b.x + b.width * pct, y: b.y + b.height / 2 };
    };
    return {
      press: async () => {
        const p = await at(0.5);
        if (touch) return void (await send('touchStart', p.x, p.y));
        await page.mouse.move(p.x, p.y);
        await page.mouse.down();
      },
      to: async (pct) => {
        const p = await at(pct);
        if (touch) await send('touchMove', p.x, p.y);
        else await page.mouse.move(p.x, p.y, { steps: 3 });
        return p.x;
      },
      end: async () => void (touch ? await send('touchEnd') : await page.mouse.up()),
    };
  }
  async function openPaused(page: Page) {
    const v = await openVideo(page);
    await v.video.evaluate((e) => (e as HTMLVideoElement).pause());
    await expect.poll(() => paused(v.video)).toBe(true);
    return v;
  }
  /** Open once to learn the clip's duration, then again over sprites cut to it. */
  async function openWithSprites(page: Page, sprites: (duration: number) => Sprites) {
    const first = await openPaused(page);
    await serveSprites(page, sprites(first.duration));
    return openPaused(page);
  }

  for (const device of [
    { name: 'desktop mouse', touch: false, viewport: { width: 1440, height: 900 } },
    { name: '390px touch', touch: true, viewport: { width: 390, height: 844 } },
  ]) {
    for (const shape of [LANDSCAPE, PORTRAIT]) {
      test(`${device.name}, ${shape.name}: the preview stays whole at both ends, windowed and fullscreen, and the end keeps the last cue`, async ({ browser }) => {
        const ctx = await browser.newContext({
          storageState: ADMIN_STATE_PATH, viewport: device.viewport, hasTouch: device.touch, isMobile: device.touch,
        });
        try {
          const page = await ctx.newPage();
          // The last cue stops just short of the end, as it does when the
          // stream's clock runs past the source's; 99.9 % and 100 % lie past it.
          const covered = 0.995;
          const { dialog, video, rail, duration } = await openWithSprites(page, (d) => ({ vtt: cueFile(shape, covered * d, true), sheet: sheetSvg(shape) }));
          for (const layout of ['windowed', 'fullscreen']) {
            if (layout === 'fullscreen') {
              const button = dialog.getByTestId('viewer-transport-fullscreen');
              await (device.touch ? button.tap() : button.click());
              await expect.poll(() => rail.evaluate((r) => !!document.fullscreenElement?.contains(r))).toBe(true);
            }
            const p = await pointer(page, rail, device.touch);
            await p.press();
            const seen: Record<string, unknown> = {};
            for (const pct of [0.52, 0.02, 0, 0.98, 0.999, 1]) {
              const where = `${layout} ${pct * 100}%`;
              const x = await p.to(pct);
              // Moves are delivered per frame: let this one arrive.
              await page.evaluate(() => new Promise((r) => requestAnimationFrame(() => requestAnimationFrame(r))));
              const want = pct * duration;
              await expect.poll(async () => Math.abs(((await readPreview(page)).seconds ?? NaN) - want), { message: `${where}: the time follows the pointer` })
                .toBeLessThan(0.003 * duration);
              const got = await preview(page, true);
              seen[String(pct)] = { left: +got.box!.left.toFixed(1), right: +got.box!.right.toFixed(1), seconds: got.seconds, cue: shownCue(got, shape) };
              expect.soft(got.thumb!.width / got.thumb!.height, `${where}: the crop keeps its shape`).toBeCloseTo(shape.w / shape.h, 2);
              expect.soft(shownCue(got, shape), `${where}: the thumbnail of this time`).toBe(Math.min(CUES - 1, Math.floor((pct / covered) * CUES)));
              expectWhole(got, where);
              if (pct === 0.52) expect(Math.abs((got.box!.left + got.box!.right) / 2 - x), `${where}: centred when there is room`).toBeLessThanOrEqual(1);
              // Only the box moves: the seek still lands under the pointer.
              await expect.poll(async () => Math.abs((await t(video)) - want)).toBeLessThan(near(duration));
            }
            await p.end();
            console.log('PREVIEW-BOUNDS', device.name, shape.name, layout, JSON.stringify(seen));
          }
        } finally {
          await closeOwnedContext(ctx);
        }
      });
    }
  }

  test('zoomed and scrolled rail: the preview is whole at both visible ends and shows the zoomed time', async ({ page }) => {
    const { rail, duration } = await openWithSprites(page, (d) => ({ vtt: cueFile(LANDSCAPE, d), sheet: sheetSvg(LANDSCAPE) }));
    const outer = rail.locator('xpath=..');
    const ob = (await outer.boundingBox())!;
    const y = ob.y + ob.height / 2;
    await page.mouse.move(ob.x + ob.width * 0.6, y);
    await page.keyboard.down('Control');
    for (let i = 0; i < 4; i++) await page.mouse.wheel(0, -100);
    await page.keyboard.up('Control');
    await expect.poll(async () => (await rail.boundingBox())!.width).toBeGreaterThan(ob.width * 2);
    await expect.poll(() => outer.evaluate((e) => e.scrollLeft)).toBeGreaterThan(100);
    for (const pct of [0.002, 0.5, 0.998]) {
      const x = ob.x + ob.width * pct;
      await page.mouse.move(x, y, { steps: 3 });
      const inner = (await rail.boundingBox())!;
      const want = ((x - inner.x) / inner.width) * duration;
      expect(Math.abs(want / duration - pct), 'the zoomed map must differ from the plain one').toBeGreaterThan(pct === 0.5 ? 0.001 : 0.05);
      await expect.poll(async () => Math.abs(((await readPreview(page)).seconds ?? NaN) - want)).toBeLessThan(0.01 * duration);
      const got = await preview(page, true);
      console.log('PREVIEW-ZOOMED', JSON.stringify({ pct, want, ...got }));
      expectWhole(got, `zoomed ${pct}`);
      expect(shownCue(got, LANDSCAPE)).toBe(Math.floor((want / duration) * CUES));
    }
  });

  test('a phone on its side: a tall thumbnail shrinks evenly and stays whole', async ({ page }) => {
    await page.setViewportSize({ width: 844, height: 390 });
    const { rail } = await openWithSprites(page, (d) => ({ vtt: cueFile(PORTRAIT, d), sheet: sheetSvg(PORTRAIT) }));
    for (const pct of [0.001, 0.52, 0.998]) {
      const b = (await rail.locator('xpath=..').boundingBox())!;
      await page.mouse.move(b.x + b.width * pct, b.y + b.height / 2, { steps: 3 });
      const want = Math.floor(pct * CUES);
      await expect.poll(async () => {
        const p = await readPreview(page);
        return p.thumb ? shownCue(p, PORTRAIT) : null;
      }).toBe(want);
      const got = await preview(page, true);
      console.log('PREVIEW-SHORT', JSON.stringify({ pct, ...got }));
      expectWhole(got, `phone on its side ${pct}`);
      expect(got.thumb!.height, 'fixture: there must be no room for the full cell').toBeLessThan(PORTRAIT.h);
      expect(got.thumb!.height).toBeGreaterThan(100);
      expect(got.thumb!.width / got.thumb!.height).toBeCloseTo(PORTRAIT.w / PORTRAIT.h, 2);
    }
  });

  for (const missing of ['cue file', 'sheet'] as const) {
    test(`no ${missing}: hovering and dragging still show the time, without an empty box`, async ({ page }) => {
      const { video, rail, duration } = await openWithSprites(page, (d) => ({
        vtt: missing === 'cue file' ? null : cueFile(LANDSCAPE, d),
        sheet: null,
      }));
      const b = (await rail.boundingBox())!;
      const y = b.y + b.height / 2;
      const check = async (pct: number, how: string) => {
        await page.mouse.move(b.x + b.width * pct, y, { steps: 3 });
        const time = page.getByTestId('viewer-scrub-preview-time');
        await expect(time, `${how} ${pct}: a timestamp`).toBeInViewport({ ratio: 0.99 });
        await expect.poll(async () => Math.abs(((await readPreview(page)).seconds ?? NaN) - pct * duration)).toBeLessThan(0.01 * duration);
        const got = await preview(page, false);
        expectWhole(got, `${how} ${pct}`);
        expect(got.box!.height, 'only the time, no thumbnail-sized box').toBeLessThan(40);
        console.log('PREVIEW-TIME-ONLY', missing, how, JSON.stringify({ pct, ...got }));
      };
      const before = await t(video);
      for (const pct of [0.001, 0.4, 0.999]) await check(pct, 'hover');
      expect(await t(video), 'hovering must not seek').toBe(before);
      await page.mouse.down();
      for (const pct of [0.3, 1]) await check(pct, 'drag');
      await expect.poll(async () => Math.abs((await t(video)) - duration)).toBeLessThan(near(duration));
      await page.mouse.up();
    });
  }

  test('a sheet still loading shows the time, then the thumbnail under the resting pointer', async ({ page }) => {
    let release!: () => void;
    const hold = new Promise<void>((r) => (release = r));
    try {
      const { rail, duration } = await openWithSprites(page, (d) => ({ vtt: cueFile(LANDSCAPE, d), sheet: sheetSvg(LANDSCAPE), hold }));
      const b = (await rail.boundingBox())!;
      const asked = page.waitForRequest(/\/variants\/sprites\.jpg$/);
      await page.mouse.move(b.x + b.width * 0.52, b.y + b.height / 2, { steps: 3 });
      await asked;
      const waiting = await preview(page, false);
      expect(Math.abs(waiting.seconds! - 0.52 * duration)).toBeLessThan(0.01 * duration);
      release();
      const got = await preview(page, true);
      expect(shownCue(got, LANDSCAPE)).toBe(10);
      expectWhole(got, 'after the sheet arrived');
    } finally {
      release();
    }
  });

  test('cues that stop early: past them the time shows and no thumbnail is made up, not even at the end', async ({ page }) => {
    const { rail, duration } = await openWithSprites(page, (d) => ({ vtt: cueFile(LANDSCAPE, d / 2), sheet: sheetSvg(LANDSCAPE) }));
    const b = (await rail.boundingBox())!;
    const at = async (pct: number, thumb: boolean) => {
      await page.mouse.move(b.x + b.width * pct, b.y + b.height / 2, { steps: 3 });
      const got = await preview(page, thumb);
      expect(Math.abs(got.seconds! - pct * duration)).toBeLessThan(0.01 * duration);
    };
    await at(0.4, true);
    await at(0.75, false);
    await at(0.999, false);
  });

  // ---- the rail moves, or the file changes, under a pointer that stays ----

  /** The time under window position `x`, by the rail's own geometry. */
  async function timeAt(rail: import('@playwright/test').Locator, x: number, duration: number) {
    const b = (await rail.boundingBox())!;
    return Math.max(0, Math.min(1, (x - b.x) / b.width)) * duration;
  }

  test('the window narrows under a still pointer: the preview stays whole and on its time, goes when the rail does, and nothing seeks until release', async ({ page }) => {
    await page.setViewportSize({ width: 1280, height: 720 });
    const { video, rail, duration } = await openWithSprites(page, (d) => ({ vtt: cueFile(LANDSCAPE, d), sheet: sheetSvg(LANDSCAPE) }));
    const x = 550;
    const settled = async (where: string) => {
      await expect.poll(async () => {
        const p = await readPreview(page);
        return p.box !== null && p.box.right <= p.view.w && Math.abs((p.seconds ?? NaN) - (await timeAt(rail, x, duration))) < 0.01 * duration;
      }, { message: `${where}: whole, and showing the time now under the pointer` }).toBe(true);
      const got = await preview(page, true);
      expectWhole(got, where);
      console.log('PREVIEW-RESIZE', where, JSON.stringify(got));
      return got;
    };
    const y = (await railPoint(rail, 0.5)).y;
    await page.mouse.move(x - 5, y);
    await page.mouse.move(x, y);
    const wide = await settled('resting, 1280 wide');
    const before = await t(video);
    await page.setViewportSize({ width: 600, height: 720 });
    const narrow = await settled('resting, 600 wide');
    expect(wide.box!.right, 'fixture: the old place must not fit the new window').toBeGreaterThan(600);
    expect(narrow.seconds!, 'the same x is a later time on a shorter rail').toBeGreaterThan(wide.seconds! + 0.2 * duration);
    await page.setViewportSize({ width: 500, height: 720 });
    await expect(page.getByTestId('viewer-scrub-preview'), 'the rail no longer reaches the pointer').toHaveCount(0);
    expect(await t(video), 'a resize must not seek').toBe(before);

    // A held drag keeps its preview, and release seeks to the time shown.
    await page.setViewportSize({ width: 1280, height: 720 });
    await expect.poll(async () => (await rail.boundingBox())!.width).toBeGreaterThan(1000);
    const y2 = (await railPoint(rail, 0.5)).y;
    await page.mouse.move(x - 5, y2);
    await page.mouse.down();
    await page.mouse.move(x, y2);
    await expect.poll(async () => Math.abs((await t(video)) - (await timeAt(rail, x, duration)))).toBeLessThan(near(duration));
    const held = await t(video);
    await page.setViewportSize({ width: 600, height: 720 });
    const dragged = await settled('held, 600 wide');
    expect(await t(video), 'a resize during a drag must not seek').toBe(held);
    await page.mouse.up();
    await expect.poll(async () => Math.abs((await t(video)) - dragged.seconds!)).toBeLessThan(near(duration));
  });

  test('the window gets shorter under a held drag: a tall thumbnail shrinks, then gives way to the time alone', async ({ page }) => {
    await page.setViewportSize({ width: 1280, height: 720 });
    const { rail } = await openWithSprites(page, (d) => ({ vtt: cueFile(PORTRAIT, d), sheet: sheetSvg(PORTRAIT) }));
    const p = await pointer(page, rail, false);
    await p.press();
    await p.to(0.52);
    const full = await preview(page, true);
    expect(full.thumb!.height).toBeCloseTo(PORTRAIT.h, 0);
    await page.setViewportSize({ width: 1280, height: 400 });
    await expect.poll(async () => (await readPreview(page)).box?.top ?? -1, { message: 'moved down into the shorter window' }).toBeGreaterThanOrEqual(0);
    const small = await preview(page, true);
    expectWhole(small, '400 high');
    expect(small.thumb!.height).toBeLessThan(PORTRAIT.h - 5);
    expect(small.thumb!.width / small.thumb!.height).toBeCloseTo(PORTRAIT.w / PORTRAIT.h, 2);
    // Shorter still. How low it can go depends on what else the post shows,
    // so step down until the thumbnail gives way; it must do so while it is
    // still readable, and the time must stay whole all the way.
    let bare: Preview | null = null;
    for (let height = 380; height >= 180 && !bare; height -= 20) {
      await page.setViewportSize({ width: 1280, height });
      await expect.poll(async () => {
        const q = await readPreview(page);
        const r = (await rail.boundingBox())!;
        return q.box !== null && q.view.h === height && q.box.bottom <= r.y + 1;
      }, { message: `${height} high: the preview sits above the rail` }).toBe(true);
      await expect(page.getByTestId('viewer-scrub-preview-time'), `${height} high: the time`).toBeInViewport({ ratio: 0.99 });
      const q = await readPreview(page);
      expectWhole(q, `${height} high`);
      expect(q.seconds).not.toBeNull();
      if (q.thumb) expect(q.thumb.width, `${height} high: a thumbnail this small is left out`).toBeGreaterThanOrEqual(39.5);
      else bare = q;
    }
    expect(bare, 'the thumbnail never gave way').not.toBeNull();
    console.log('PREVIEW-HEIGHT', JSON.stringify({ full: full.box, small, bare }));
    await p.end();
  });

  test('straight to another video under a resting pointer: never the previous video\'s time or thumbnail, even when its cues arrive late', async ({ page }) => {
    type Post = { id: string; members?: SMember[] };
    const list = async (kind: string) => ((await (await page.request.get(`/api/v1/posts?kind=${kind}&limit=50`)).json()).items ?? []) as Post[];
    const usable = (posts: Post[], exts: string[]) =>
      posts.flatMap((p) => (p.members ?? []).map((m) => ({ post: p.id, m })))
        .filter(({ m }) => !m.restricted && !!m.asset?.file_hash && !!m.asset.preview_available && exts.includes((m.asset.file_extension ?? '').toLowerCase()));
    const videos = usable(await list('video'), ['mp4', 'webm', 'mov', 'mkv', 'm4v']);
    // The rendered cue file ends at the video's length.
    const seconds = async (id: string) => {
      const vtt = await (await page.request.get(`/api/v1/assets/${id}/variants/sprites.vtt`)).text();
      const end = [...vtt.matchAll(/--> (\d+):(\d+):([\d.]+)/g)].at(-1);
      return end ? +end[1] * 3600 + +end[2] * 60 + +end[3] : 0;
    };
    const first = videos[0];
    const firstLength = first ? await seconds(first.m.asset!.id) : 0;
    let second: (typeof videos)[number] | undefined;
    for (const v of videos) {
      const s = await seconds(v.m.asset!.id);
      if (firstLength > 0 && s > 0 && Math.abs(s - firstLength) > 0.2 * firstLength) {
        second = v;
        break;
      }
    }
    const still = usable(await list('image'), ['jpg', 'jpeg', 'png'])[0];
    expect(first && second && still, 'fixture: two seeded videos of different lengths and an image').toBeTruthy();
    const [a, b] = [first.m.asset!.id, second!.m.asset!.id];

    let releaseCues!: () => void;
    let releaseMedia!: () => void;
    const cuesHeld = new Promise<void>((r) => (releaseCues = r));
    const mediaHeld = new Promise<void>((r) => (releaseMedia = r));
    try {
      await page.route((u) => u.pathname === `/api/v1/posts/${first.post}`, async (r) => {
        if (r.request().method() !== 'GET') return r.continue();
        const res = await r.fetch();
        const body = await res.json();
        body.cover_asset_id = a;
        body.members = [first.m, second!.m, still.m];
        await r.fulfill({ response: res, json: body });
      });
      // Only the shape tells the two sheets apart; one long cue file serves both.
      await page.route(/\/variants\/sprites\.(vtt|jpg)$/, async (r) => {
        const url = r.request().url();
        const shape = url.includes(a) ? LANDSCAPE : PORTRAIT;
        if (url.endsWith('.jpg')) return r.fulfill({ contentType: 'image/svg+xml', body: sheetSvg(shape) });
        if (shape === LANDSCAPE) await cuesHeld;
        await r.fulfill({ contentType: 'text/vtt', body: cueFile(shape, 7200) }).catch(() => undefined);
      });
      await page.route((u) => u.pathname.includes(b) && /\/hls\/|\/file$/.test(u.pathname), async (r) => {
        await mediaHeld;
        await r.continue().catch(() => undefined);
      });

      await page.goto(`/?post=${first.post}`);
      const dialog = page.getByTestId('asset-playlist');
      const video = dialog.locator('video').first();
      const rail = dialog.getByTestId('viewer-scrubber');
      const length = () => video.evaluate((v) => ((v as HTMLVideoElement).readyState >= 1 ? (v as HTMLVideoElement).duration : 0));
      await expect.poll(length, { timeout: 30_000 }).toBeGreaterThan(0);
      const lengthA = await length();
      const p = await railPoint(rail, 0.7);
      await page.mouse.move(p.x - 5, p.y);
      await page.mouse.move(p.x, p.y);
      const onA = await preview(page, false);
      expect(Math.abs(onA.seconds! - (await timeAt(rail, p.x, lengthA)))).toBeLessThan(0.01 * lengthA);

      await page.keyboard.press('ArrowDown');
      const tip = page.getByTestId('viewer-scrub-preview');
      await expect(tip, 'the second video has no known length yet').toHaveCount(0);
      await page.mouse.move(p.x + 5, p.y);
      await page.mouse.move(p.x, p.y);
      await expect(tip, 'a move must not bring back the first video\'s time').toHaveCount(0);

      releaseMedia();
      await expect.poll(length, { timeout: 30_000 }).toBeGreaterThan(0);
      const belongsToB = async (where: string) => {
        const lengthB = await length();
        expect(Math.abs(lengthB - lengthA), 'fixture: the lengths must differ').toBeGreaterThan(0.05 * lengthA);
        const want = await timeAt(rail, p.x, lengthB);
        await expect.poll(async () => Math.abs(((await readPreview(page)).seconds ?? NaN) - want), { message: `${where}: the second video's time` }).toBeLessThan(0.01 * lengthB);
        const got = await preview(page, true);
        console.log('PREVIEW-SWITCH', where, JSON.stringify({ lengthA, lengthB, onA: onA.seconds, want, ...got }));
        expect(got.thumb!.width / got.thumb!.height, `${where}: the second video's thumbnail`).toBeCloseTo(PORTRAIT.w / PORTRAIT.h, 2);
        await expect(page.locator(`div[style*="${b}/variants/sprites.jpg"]`)).toHaveCount(1);
      };
      await belongsToB('switched');
      const late = page.waitForResponse((r) => r.url().includes(`${a}/variants/sprites.vtt`), { timeout: 3_000 }).catch(() => null);
      releaseCues();
      await late;
      await page.evaluate(() => new Promise((r) => requestAnimationFrame(() => requestAnimationFrame(r))));
      await belongsToB('after the first video\'s cues arrived');

      // By way of an image, which has no rail for the pointer to leave.
      await page.keyboard.press('ArrowDown');
      await expect(rail).toHaveCount(0);
      const box = (await dialog.boundingBox())!;
      await page.mouse.move(box.x + box.width / 2, box.y + box.height / 3, { steps: 3 });
      await page.keyboard.press('ArrowUp');
      await expect(rail).toBeVisible();
      await expect.poll(length, { timeout: 30_000 }).toBeGreaterThan(0);
      await page.evaluate(() => new Promise((r) => requestAnimationFrame(() => requestAnimationFrame(r))));
      await expect(tip, 'the pointer is not on the rail').toHaveCount(0);
    } finally {
      releaseCues();
      releaseMedia();
    }
  });
});

// #1830: the artist-facing media transport. Play/pause, elapsed/total
// time, the seek rail, mute and fullscreen are primary and always on
// screen; speed, loop, fine seek, Jump and the shortcut hints live in the
// labelled Playback settings menu. Real seeded audio and video.
test.describe('UI-15 #1830 media transport', () => {
  type TMember = {
    restricted?: boolean;
    asset?: { id: string; file_extension?: string; file_hash?: string; preview_available?: boolean };
  };
  const VIDEO = ['mp4', 'webm', 'mov', 'mkv', 'm4v'];
  const AUDIO = ['mp3', 'ogg', 'oga', 'wav', 'flac', 'm4a', 'aac', 'opus'];

  async function pick(page: Page, kind: 'video' | 'audio', minMembers = 1) {
    const res = await page.request.get(`/api/v1/posts?kind=${kind}&limit=50`);
    expect(res.status()).toBe(200);
    const posts = ((await res.json()).items ?? []) as Array<{ id: string; members?: TMember[] }>;
    for (const p of posts) {
      if ((p.members ?? []).length < minMembers) continue;
      const m = (p.members ?? []).find(
        (x) =>
          !x.restricted &&
          !!x.asset?.file_hash &&
          (kind === 'audio' || !!x.asset.preview_available) &&
          (kind === 'video' ? VIDEO : AUDIO).includes((x.asset.file_extension ?? '').toLowerCase()),
      );
      if (m) return { postId: p.id, assetId: m.asset!.id };
    }
    throw new Error(`no readable seeded ${kind} among the newest 50 ${kind} posts`);
  }
  async function openOn(page: Page, postId: string, assetId: string) {
    await page.route(
      (url) => url.pathname === `/api/v1/posts/${postId}`,
      async (route) => {
        if (route.request().method() !== 'GET') return route.continue();
        const r = await route.fetch();
        const body = (await r.json()) as { cover_asset_id?: string };
        body.cover_asset_id = assetId;
        await route.fulfill({ response: r, json: body });
      },
    );
    await page.goto(`/?post=${postId}`);
    const dialog = page.getByTestId('asset-playlist');
    await expect(dialog).toHaveAttribute('open', '');
    const media = dialog.locator('video, audio').first();
    await expect
      .poll(() => media.evaluate((m) => ((m as HTMLMediaElement).readyState >= 1 ? (m as HTMLMediaElement).duration : 0)), { timeout: 30_000 })
      .toBeGreaterThan(0);
    return { dialog, media };
  }
  async function context(browser: import('@playwright/test').Browser, w: number, h: number, touch: boolean, mobile = touch) {
    return browser.newContext({ storageState: ADMIN_STATE_PATH, viewport: { width: w, height: h }, hasTouch: touch, isMobile: mobile });
  }
  /** The transport bar: the new one by test id, the old one by its play button. */
  const bar = (dialog: import('@playwright/test').Locator) =>
    dialog.locator('[data-testid="viewer-transport"], div:has(> button[title="Play/Pause (K)"])').first();
  async function transportGeometry(page: Page, dialog: import('@playwright/test').Locator) {
    const g = await bar(dialog).evaluate((b) => {
      const r = b.getBoundingClientRect();
      const vw = window.innerWidth;
      const buttons = Array.from(b.querySelectorAll('button')).map((x) => {
        const bb = x.getBoundingClientRect();
        return { name: x.getAttribute('aria-label') || x.getAttribute('title') || x.textContent?.trim() || '', left: bb.left, right: bb.right, w: bb.width, h: bb.height };
      });
      // Video: the shared rail. Audio (#1834): its one seek strip slider.
      const rail = (document.querySelector('[data-testid="viewer-scrubber"]')?.parentElement
        ?? document.querySelector('[data-testid="audio-seek"]'))?.getBoundingClientRect();
      return {
        width: Math.round(r.width),
        clientWidth: b.clientWidth,
        scrollWidth: b.scrollWidth,
        right: Math.round(r.right),
        buttons: buttons.length,
        offscreen: buttons.filter((x) => x.left < 0 || x.right > vw + 0.5).map((x) => x.name),
        smallest: Math.round(Math.min(...buttons.map((x) => Math.min(x.w, x.h)))),
        railHeight: rail ? Math.round(rail.height) : 0,
        text: (b.textContent ?? '').replace(/\s+/g, ' ').trim().slice(0, 80),
      };
    });
    const pageOverflow = await page.evaluate(() => document.documentElement.scrollWidth - document.documentElement.clientWidth);
    return { ...g, pageOverflow };
  }
  async function expectPrimary(page: Page, dialog: import('@playwright/test').Locator, where: string) {
    const g = await transportGeometry(page, dialog);
    console.log('TRANSPORT-GEOMETRY', where, JSON.stringify(g));
    const t = bar(dialog);
    expect(g.scrollWidth, `${where}: the transport overflows sideways`).toBeLessThanOrEqual(g.clientWidth);
    expect(g.pageOverflow, `${where}: the page scrolls sideways`).toBeLessThanOrEqual(0);
    expect(g.offscreen, `${where}: transport controls lie off screen`).toEqual([]);
    expect(g.railHeight, `${where}: the seek rail is not a comfortable target`).toBeGreaterThanOrEqual(24);
    await expect(t.getByRole('button', { name: /^(Play|Pause)$/ }), `${where}: no play/pause`).toBeVisible();
    await expect(t.getByRole('button', { name: /^(Mute|Unmute)$/ }), `${where}: no mute control`).toBeVisible();
    await expect(t.getByRole('button', { name: /^(Fullscreen|Exit fullscreen) \(F\)$/ }), `${where}: no fullscreen`).toBeVisible();
    await expect(t.getByRole('button', { name: 'Playback settings' }), `${where}: no settings`).toBeVisible();
    await expect(t.getByTestId('viewer-transport-time')).toHaveText(/^\d+:\d{2}\.\d{3} \/ \d+:\d{2}\.\d{3}$/);
    expect(g.smallest, `${where}: a transport control is smaller than 36px`).toBeGreaterThanOrEqual(36);
  }

  test('390x844 video: primary controls on screen, no overflow; Jump from settings stays on screen and seeks', async ({ browser }) => {
    const ctx = await context(browser, 390, 844, true);
    try {
      const page = await ctx.newPage();
      const { postId, assetId } = await pick(page, 'video');
      const { dialog, media } = await openOn(page, postId, assetId);
      await expectPrimary(page, dialog, 'video 390x844');
      const t = bar(dialog);
      await t.getByRole('button', { name: 'Playback settings' }).click();
      const menu = page.getByTestId('viewer-transport-menu');
      await expect(menu).toBeVisible();
      const mb = (await menu.boundingBox())!;
      expect(mb.x).toBeGreaterThanOrEqual(0);
      expect(mb.x + mb.width).toBeLessThanOrEqual(390);
      expect(mb.y).toBeGreaterThanOrEqual(0);
      await menu.getByRole('menuitem', { name: 'Jump to time (G)' }).click();
      const input = dialog.getByTestId('viewer-jump-input');
      await expect(input).toBeVisible();
      const ib = (await input.boundingBox())!;
      expect(ib.x).toBeGreaterThanOrEqual(0);
      expect(ib.x + ib.width).toBeLessThanOrEqual(390);
      await input.fill('2');
      await input.press('Enter');
      await expect.poll(() => media.evaluate((m) => (m as HTMLMediaElement).currentTime)).toBeCloseTo(2, 1);
      // The Details sheet opens and closes; the transport is whole after.
      await dialog.getByTestId('viewer-details-open').click();
      await page.keyboard.press('Escape');
      await expectPrimary(page, dialog, 'video 390x844 after Details');
    } finally {
      await closeOwnedContext(ctx);
    }
  });

  test('844x390 touch video (short landscape): primary controls on screen, no overflow', async ({ browser }) => {
    const ctx = await context(browser, 844, 390, true);
    try {
      const page = await ctx.newPage();
      const { postId, assetId } = await pick(page, 'video');
      const { dialog } = await openOn(page, postId, assetId);
      await expectPrimary(page, dialog, 'video 844x390');
    } finally {
      await closeOwnedContext(ctx);
    }
  });

  test('desktop video: pane open and closed, keyboard reaches settings, speed and loop apply, header has no second Fullscreen', async ({ browser }) => {
    const ctx = await context(browser, 1440, 900, false);
    try {
      const page = await ctx.newPage();
      const { postId, assetId } = await pick(page, 'video');
      const { dialog, media } = await openOn(page, postId, assetId);
      await page.keyboard.press('k');
      await expect.poll(() => media.evaluate((m) => (m as HTMLMediaElement).paused)).toBe(true);
      await expectPrimary(page, dialog, 'video 1440x900 pane default');
      const paneToggle = dialog.getByTestId('viewer-actions').getByRole('button', { name: /^(Hide|Show) panel/ });
      await paneToggle.click();
      await expectPrimary(page, dialog, 'video 1440x900 pane toggled');
      await paneToggle.click();
      // Fullscreen appears once, on the transport.
      await expect(dialog.getByTestId('viewer-actions').getByRole('button', { name: 'Fullscreen (F)' })).toHaveCount(0);

      // Keyboard: settings reachable, then speed 4x (2x is a direct chip
      // on desktop since the direct-controls follow-up).
      const settings = bar(dialog).getByRole('button', { name: 'Playback settings' });
      await settings.focus();
      await page.keyboard.press('Enter');
      const menu = page.getByTestId('viewer-transport-menu');
      await expect(menu).toBeVisible();
      const urlBefore = page.url();
      const two = menu.getByRole('menuitem', { name: /^4×/ });
      for (let i = 0; i < 20; i += 1) {
        if (await two.evaluate((el) => el === document.activeElement)) break;
        await page.keyboard.press('ArrowDown');
      }
      await expect(two).toBeFocused();
      expect(page.url(), 'arrows inside the menu navigated').toBe(urlBefore);
      await page.keyboard.press('Enter');
      await expect.poll(() => media.evaluate((m) => (m as HTMLMediaElement).playbackRate)).toBe(4);
      await expect(menu).toHaveCount(0);

      // Loop by the direct buttons: in at 1 s, out at 2 s, labelled by time.
      const openMenu = async () => {
        await settings.click();
        await expect(menu).toBeVisible();
      };
      const jump = async (v: string) => {
        await page.keyboard.press('g');
        const input = dialog.getByTestId('viewer-jump-input');
        await input.fill(v);
        await input.press('Enter');
        await expect(input).toHaveCount(0);
      };
      await jump('1');
      await bar(dialog).getByTestId('viewer-loop-in').click();
      await jump('2');
      await bar(dialog).getByTestId('viewer-loop-out').click();
      await expect(bar(dialog).getByTestId('viewer-loop-in')).toHaveText(/\(0:01\.\d{3}\)/);
      await expect(bar(dialog).getByTestId('viewer-loop-out')).toHaveText(/\(0:02\.\d{3}\)/);
      await openMenu();
      await expect(menu.getByTestId('viewer-transport-shortcuts')).toBeVisible();
      await page.keyboard.press('Escape');
      await expect(menu).toHaveCount(0);
      await expect(dialog).toHaveAttribute('open', '');
    } finally {
      await closeOwnedContext(ctx);
    }
  });

  test('mute toggles the real element, keeps the volume, and survives a new mount; fullscreen round-trips', async ({ browser }) => {
    const ctx = await context(browser, 1440, 900, false);
    try {
      const page = await ctx.newPage();
      const { postId, assetId } = await pick(page, 'video');
      const { dialog, media } = await openOn(page, postId, assetId);
      const before = await media.evaluate((m) => ({ muted: (m as HTMLMediaElement).muted, volume: (m as HTMLMediaElement).volume }));
      const btn = bar(dialog).getByRole('button', { name: before.muted ? 'Unmute' : 'Mute' });
      await btn.click();
      await expect.poll(() => media.evaluate((m) => (m as HTMLMediaElement).muted)).toBe(!before.muted);
      expect(await media.evaluate((m) => (m as HTMLMediaElement).volume), 'muting changed the volume').toBe(before.volume);
      await expect(bar(dialog).getByRole('button', { name: before.muted ? 'Mute' : 'Unmute' })).toBeVisible();
      // A new mount reads the persisted state.
      await page.reload();
      const again = await openOn(page, postId, assetId);
      await expect.poll(() => again.media.evaluate((m) => (m as HTMLMediaElement).muted)).toBe(!before.muted);
      await expect(bar(again.dialog).getByRole('button', { name: before.muted ? 'Mute' : 'Unmute' })).toBeVisible();
      // Fullscreen from the transport, and back.
      await bar(again.dialog).getByRole('button', { name: 'Fullscreen (F)' }).click();
      await expect.poll(() => page.evaluate(() => !!document.fullscreenElement)).toBe(true);
      await bar(again.dialog).getByRole('button', { name: 'Exit fullscreen (F)' }).click();
      await expect.poll(() => page.evaluate(() => !!document.fullscreenElement)).toBe(false);
    } finally {
      await closeOwnedContext(ctx);
    }
  });

  // Volume (#1830): one native slider over the element's real level.
  // Wide: beside Mute. Compact: Playback settings, Volume, a small panel.
  const level = (media: import('@playwright/test').Locator) =>
    media.evaluate((m) => ({ volume: (m as HTMLMediaElement).volume, muted: (m as HTMLMediaElement).muted, t: (m as HTMLMediaElement).currentTime, paused: (m as HTMLMediaElement).paused }));
  async function setThemeCookie(ctx: import('@playwright/test').BrowserContext, theme: 'light' | 'dark') {
    const base = new URL(test.info().project.use.baseURL!);
    await ctx.addCookies([{ name: 'aa_theme', value: theme, domain: base.hostname, path: '/' }]);
  }
  /** WCAG contrast of an element's text over the nearest painted
   *  background. Colours go through a 1x1 canvas, so any CSS colour form
   *  (oklch included) resolves to sRGB. */
  const textContrast = (loc: import('@playwright/test').Locator) => loc.evaluate((el) => {
    const cv = document.createElement('canvas');
    cv.width = cv.height = 1;
    const x = cv.getContext('2d', { willReadFrequently: true })!;
    const toRgba = (c: string) => {
      x.clearRect(0, 0, 1, 1);
      x.fillStyle = '#000';
      x.fillStyle = c;
      x.fillRect(0, 0, 1, 1);
      return Array.from(x.getImageData(0, 0, 1, 1).data);
    };
    const lum = ([r, g, b]: number[]) => {
      const f = (v: number) => { v /= 255; return v <= 0.03928 ? v / 12.92 : ((v + 0.055) / 1.055) ** 2.4; };
      return 0.2126 * f(r) + 0.7152 * f(g) + 0.0722 * f(b);
    };
    let bgEl: Element | null = el;
    let bg = [0, 0, 0, 0];
    while (bgEl) {
      const c = getComputedStyle(bgEl).backgroundColor;
      if (c !== 'transparent' && !/^rgba\(\s*0,\s*0,\s*0,\s*0\s*\)$/.test(c)) {
        bg = toRgba(c);
        if (bg[3] > 0) break;
      }
      bgEl = bgEl.parentElement;
    }
    const a = lum(toRgba(getComputedStyle(el).color)), b = lum(bg);
    return Math.round(((Math.max(a, b) + 0.05) / (Math.min(a, b) + 0.05)) * 100) / 100;
  });

  for (const theme of ['dark', 'light'] as const) {
    test(`volume, wide (${theme}): the slider beside Mute sets the real level by keys and pointer; zero is silent, a positive level unmutes, Mute keeps the level, a remount keeps both; no seek`, async ({ browser }) => {
      const ctx = await context(browser, 1440, 900, false);
      await setThemeCookie(ctx, theme);
      try {
        const page = await ctx.newPage();
        const { postId, assetId } = await pick(page, 'video');
        const { dialog, media } = await openOn(page, postId, assetId);
        await expect(page.locator('html')).toHaveClass(new RegExp(`\\b${theme}\\b`));
        const slider = bar(dialog).getByTestId('viewer-transport-volume');
        await expect(slider).toBeVisible();
        await expect(slider).toHaveAttribute('aria-label', 'Volume');
        await expect(bar(dialog).getByTestId('viewer-transport-volume-item')).toHaveCount(0);
        const sb = (await slider.boundingBox())!;
        const mb = (await bar(dialog).getByTestId('viewer-transport-mute').boundingBox())!;
        expect(sb.x, 'beside Mute').toBeGreaterThan(mb.x);
        expect(Math.abs((sb.y + sb.height / 2) - (mb.y + mb.height / 2)), 'on the Mute row').toBeLessThanOrEqual(4);
        expect(sb.height, 'a 36px target').toBeGreaterThanOrEqual(36);
        expect(await slider.evaluate((el) => getComputedStyle(el).accentColor), 'themed track').not.toBe('auto');
        await media.evaluate((m) => (m as HTMLMediaElement).pause());
        const t0 = (await level(media)).t;
        await slider.focus();
        await page.keyboard.press('Home');
        await expect.poll(async () => (await level(media)).volume, { message: 'zero is silent' }).toBe(0);
        await expect(slider).toHaveAttribute('aria-valuetext', /^0%/);
        await page.keyboard.press('ArrowRight');
        await expect.poll(async () => (await level(media)).volume).toBeCloseTo(0.01, 5);
        expect((await level(media)).muted, 'a positive level can be heard').toBe(false);
        // Pointer: the middle of the track is about half.
        await page.mouse.click(sb.x + sb.width / 2, sb.y + sb.height / 2);
        await expect.poll(async () => Math.abs((await level(media)).volume - 0.5)).toBeLessThan(0.1);
        const chosen = (await level(media)).volume;
        // The arrows moved the level only: same time, still paused, dialog open.
        const after = await level(media);
        expect(after.t, 'no seek').toBe(t0);
        expect(after.paused).toBe(true);
        await expect(dialog).toHaveAttribute('open', '');
        // Mute keeps the chosen level; the slider says so.
        await bar(dialog).getByTestId('viewer-transport-mute').click();
        await expect.poll(async () => (await level(media)).muted).toBe(true);
        expect((await level(media)).volume).toBe(chosen);
        await expect(slider).toHaveAttribute('aria-valuetext', `${Math.round(chosen * 100)}%, muted`);
        // A remount reads both back.
        await page.reload();
        const again = await openOn(page, postId, assetId);
        await expect.poll(async () => (await level(again.media)).muted).toBe(true);
        expect(Math.abs((await level(again.media)).volume - chosen)).toBeLessThan(1e-6);
        await expect(bar(again.dialog).getByTestId('viewer-transport-volume')).toHaveValue(String(Math.round(chosen * 100)));
        await bar(again.dialog).getByTestId('viewer-transport-mute').click();
        await expect.poll(async () => (await level(again.media)).muted).toBe(false);
        expect(Math.abs((await level(again.media)).volume - chosen), 'unmute keeps the level').toBeLessThan(1e-6);
        console.log(`VOLUME-1830 wide-${theme}`, JSON.stringify({ chosen, slider: sb }));
      } finally {
        await closeOwnedContext(ctx);
      }
    });
  }

  const compact = [
    { w: 320, h: 740, touch: true, mobile: false, kind: 'video' as const, theme: 'dark' as const },
    { w: 390, h: 844, touch: true, mobile: true, kind: 'audio' as const, theme: 'light' as const },
    // Short landscape below the inline-slider tier even when the picked file
    // offers no exact-frame control (640 + 104 = 744 px of transport, before
    // captions or the frame counter): 700 px is compact for any video.
    { w: 700, h: 390, touch: true, mobile: true, kind: 'video' as const, theme: 'light' as const },
  ];
  for (const vp of compact) {
    test(`volume, compact ${vp.w}x${vp.h} ${vp.kind} (${vp.theme}): Playback settings, Volume opens a panel on screen; touch and keys set the real level; Escape returns to Playback settings and keeps the viewer`, async ({ browser }) => {
      const ctx = await context(browser, vp.w, vp.h, vp.touch, vp.mobile);
      await setThemeCookie(ctx, vp.theme);
      try {
        const page = await ctx.newPage();
        const { postId, assetId } = await pick(page, vp.kind);
        const { dialog, media } = await openOn(page, postId, assetId);
        await expect(bar(dialog).getByTestId('viewer-transport-volume'), 'no inline slider here').toHaveCount(0);
        await expect(bar(dialog).getByTestId('viewer-transport-mute'), 'Mute stays direct').toBeVisible();
        await media.evaluate((m) => (m as HTMLMediaElement).pause());
        const t0 = (await level(media)).t;
        const settings = bar(dialog).getByTestId('viewer-transport-settings');
        await settings.click();
        const item = page.getByTestId('viewer-transport-volume-item');
        await expect(item).toBeVisible();
        await expect(item).toHaveAttribute('aria-haspopup', 'dialog');
        await item.click();
        const panel = page.getByTestId('viewer-volume-panel');
        await expect(panel).toBeVisible();
        await expect(panel).toHaveAttribute('role', 'dialog');
        const slider = page.getByTestId('viewer-volume-slider');
        await expect(slider).toBeFocused();
        const pb = await panel.evaluate((el) => { const r = el.getBoundingClientRect(); return { l: r.left, r: r.right, t: r.top, b: r.bottom, vw: document.documentElement.clientWidth, vh: window.innerHeight }; });
        expect(pb.l >= 0 && pb.r <= pb.vw && pb.t >= 0 && pb.b <= pb.vh, `panel on screen ${JSON.stringify(pb)}`).toBe(true);
        expect(await textContrast(panel.getByText('Volume', { exact: true })), `${vp.theme} label contrast`).toBeGreaterThanOrEqual(4.5);
        // Keys: the slider's own, never the viewer's seek.
        await page.keyboard.press('End');
        await expect.poll(async () => (await level(media)).volume).toBe(1);
        await page.keyboard.press('PageDown');
        await expect.poll(async () => (await level(media)).volume).toBeLessThan(1);
        // Touch: a tap near the start of the track sets a low level.
        const sb = (await slider.boundingBox())!;
        await page.touchscreen.tap(sb.x + sb.width * 0.2, sb.y + sb.height / 2);
        await expect.poll(async () => Math.abs((await level(media)).volume - 0.2)).toBeLessThan(0.12);
        expect((await level(media)).t, 'no seek').toBe(t0);
        // Escape closes the panel only; focus returns to Playback settings.
        await slider.focus();
        await page.keyboard.press('Escape');
        await expect(panel).toHaveCount(0);
        await expect(settings).toBeFocused();
        await expect(dialog).toHaveAttribute('open', '');
        console.log(`VOLUME-1830 compact-${vp.w}x${vp.h}-${vp.kind}`, JSON.stringify({ panel: pb, volume: (await level(media)).volume }));
      } finally {
        await closeOwnedContext(ctx);
      }
    });
  }

  test('volume: a level write the browser ignores keeps mute and the real level, and the thumb and value text stay truthful; a real write unmutes', async ({ browser }) => {
    const ctx = await context(browser, 1440, 900, false);
    try {
      const page = await ctx.newPage();
      // A browser-local volume setter that ignores writes while a flag is
      // set (the native getter and mute stay real).
      await page.addInitScript(() => {
        const d = Object.getOwnPropertyDescriptor(HTMLMediaElement.prototype, 'volume')!;
        Object.defineProperty(HTMLMediaElement.prototype, 'volume', {
          configurable: true,
          get(this: HTMLMediaElement) { return d.get!.call(this); },
          set(this: HTMLMediaElement, v: number) {
            if ((window as unknown as { __aaIgnoreVolume?: boolean }).__aaIgnoreVolume) return;
            d.set!.call(this, v);
          },
        });
      });
      const { postId, assetId } = await pick(page, 'video');
      const { dialog, media } = await openOn(page, postId, assetId);
      const slider = bar(dialog).getByTestId('viewer-transport-volume');
      await expect.poll(async () => await level(media)).toMatchObject({ volume: 1, muted: true });
      await page.evaluate(() => { (window as unknown as { __aaIgnoreVolume: boolean }).__aaIgnoreVolume = true; });
      await slider.focus();
      await page.keyboard.press('PageDown');
      await expect(slider, 'the thumb goes back to the real level').toHaveValue('100');
      await expect(slider).toHaveAttribute('aria-valuetext', '100%, muted');
      expect(await level(media), 'still muted at the real level').toMatchObject({ volume: 1, muted: true });
      // A write the element takes: the level applies and can be heard.
      await page.evaluate(() => { (window as unknown as { __aaIgnoreVolume: boolean }).__aaIgnoreVolume = false; });
      await page.keyboard.press('PageDown');
      await expect.poll(async () => (await level(media)).volume).toBeCloseTo(0.9, 5);
      expect((await level(media)).muted).toBe(false);
      await expect(slider).toHaveValue('90');
      await expect(slider).toHaveAttribute('aria-valuetext', '90%');
    } finally {
      await closeOwnedContext(ctx);
    }
  });

  test('volume: compact panel, widen to the inline slider, narrow again: the panel never reopens and focus follows (inline slider, then Playback settings)', async ({ browser }) => {
    const ctx = await context(browser, 390, 844, false);
    try {
      const page = await ctx.newPage();
      const { postId, assetId } = await pick(page, 'video');
      const { dialog } = await openOn(page, postId, assetId);
      await bar(dialog).getByTestId('viewer-transport-settings').click();
      await page.getByTestId('viewer-transport-volume-item').click();
      await expect(page.getByTestId('viewer-volume-slider')).toBeFocused();
      await page.setViewportSize({ width: 1440, height: 900 });
      await expect(page.getByTestId('viewer-volume-panel')).toHaveCount(0);
      const inline = bar(dialog).getByTestId('viewer-transport-volume');
      await expect(inline).toBeVisible();
      await expect(inline, 'focus moves to the inline slider').toBeFocused();
      await page.setViewportSize({ width: 390, height: 844 });
      await expect(inline).toHaveCount(0);
      await expect(bar(dialog).getByTestId('viewer-transport-settings'), 'focus lands on Playback settings').toBeFocused();
      await page.evaluate(() => new Promise((r) => requestAnimationFrame(() => requestAnimationFrame(r))));
      await expect(page.getByTestId('viewer-volume-panel'), 'no stale reopen').toHaveCount(0);
      await expect(dialog).toHaveAttribute('open', '');
    } finally {
      await closeOwnedContext(ctx);
    }
  });

  test('volume: the compact panel is not a trap: Shift+Tab stays inside, Tab out closes it and keeps the new focus; Close returns to Playback settings; the viewer stays open', async ({ browser }) => {
    const ctx = await context(browser, 390, 844, true);
    try {
      const page = await ctx.newPage();
      const { postId, assetId } = await pick(page, 'video');
      const { dialog } = await openOn(page, postId, assetId);
      const settings = bar(dialog).getByTestId('viewer-transport-settings');
      const panel = page.getByTestId('viewer-volume-panel');
      await settings.click();
      await page.getByTestId('viewer-transport-volume-item').click();
      await expect(page.getByTestId('viewer-volume-slider')).toBeFocused();
      await page.keyboard.press('Shift+Tab');
      await expect(page.getByTestId('viewer-volume-close')).toBeFocused();
      await expect(panel).toBeVisible();
      await page.keyboard.press('Tab');
      await expect(page.getByTestId('viewer-volume-slider')).toBeFocused();
      await page.keyboard.press('Tab');
      await expect(panel, 'focus left: the panel closes').toHaveCount(0);
      await expect(bar(dialog).getByTestId('viewer-transport-fullscreen'), 'the new focus is kept').toBeFocused();
      await expect(dialog).toHaveAttribute('open', '');
      // Close from inside returns to Playback settings.
      await settings.click();
      await page.getByTestId('viewer-transport-volume-item').click();
      await expect(panel).toBeVisible();
      await page.getByTestId('viewer-volume-close').click();
      await expect(panel).toHaveCount(0);
      await expect(settings).toBeFocused();
      await expect(dialog).toHaveAttribute('open', '');
    } finally {
      await closeOwnedContext(ctx);
    }
  });

  test('volume: an invalid stored level falls back to full', async ({ browser }) => {
    const ctx = await context(browser, 1440, 900, false);
    try {
      const page = await ctx.newPage();
      await page.addInitScript(() => { try { localStorage.setItem('media.volume', 'NaN-garbage'); } catch { /* */ } });
      const { postId, assetId } = await pick(page, 'video');
      const { dialog, media } = await openOn(page, postId, assetId);
      await expect.poll(async () => (await level(media)).volume).toBe(1);
      await expect(bar(dialog).getByTestId('viewer-transport-volume')).toHaveValue('100');
    } finally {
      await closeOwnedContext(ctx);
    }
  });

  // 320 portrait as a narrowed desktop browser with touch (classic
  // scrollbars take width, which is what shifts the anchor left); 568x320
  // as a phone in landscape (mobile emulation).
  for (const vp of [
    { name: '320x740 portrait', w: 320, h: 740, mobile: false },
    { name: '568x320 landscape', w: 568, h: 320, mobile: true },
  ]) {
    test(`Playback settings stays inside the viewport at ${vp.name}, windowed and maximized, and every item is reachable`, async ({ browser }) => {
      // Many real steps on a loading video: more than the default 30 s.
      test.setTimeout(120_000);
      const ctx = await context(browser, vp.w, vp.h, true, vp.mobile);
      try {
        const page = await ctx.newPage();
        await page.addInitScript(() => localStorage.setItem('assetPlaylist.maximized', '0'));
        // A multi-member post: its thumbnail strip sits under the transport
        // and its dialog can scroll, which is what moves the settings anchor.
        const { postId, assetId } = await pick(page, 'video', 3);
        const { dialog, media } = await openOn(page, postId, assetId);
        await expect.poll(() => dialog.evaluate((d) => d.matches(':modal'))).toBe(false);
        await page.keyboard.press('k');
        const settings = bar(dialog).getByRole('button', { name: 'Playback settings' });
        const menu = page.getByTestId('viewer-transport-menu');
        const urlBefore = page.url();
        // The strip (and its selected member) exists only for multi-member posts.
        const strip = dialog.locator('[aria-current="true"]');
        const selected = (await strip.count()) > 0 ? await strip.getAttribute('aria-label') : null;

        const bounds = async (when: string) => {
          const b = await menu.evaluate((m) => {
            const r = m.getBoundingClientRect();
            return { left: Math.round(r.left), right: Math.round(r.right), top: Math.round(r.top), bottom: Math.round(r.bottom), width: Math.round(r.width), height: Math.round(r.height), scrollable: m.scrollHeight > m.clientHeight };
          });
          console.log('SETTINGS-GEOMETRY', `${vp.name} ${when}`, JSON.stringify(b));
          expect(b.left, `${when}: the settings menu starts off the left edge`).toBeGreaterThanOrEqual(0);
          expect(b.right, `${when}: the settings menu ends off the right edge`).toBeLessThanOrEqual(vp.w);
          expect(b.top, `${when}: the settings menu starts above the viewport`).toBeGreaterThanOrEqual(0);
          expect(b.bottom, `${when}: the settings menu ends below the viewport`).toBeLessThanOrEqual(vp.h);
        };
        /** A menu item, scrolled into view inside the menu, lies on screen. */
        const onScreen = async (item: import('@playwright/test').Locator) => {
          await item.scrollIntoViewIfNeeded();
          const ib = (await item.boundingBox())!;
          expect(ib.x).toBeGreaterThanOrEqual(0);
          expect(ib.x + ib.width).toBeLessThanOrEqual(vp.w);
          expect(ib.y).toBeGreaterThanOrEqual(0);
          expect(ib.y + ib.height).toBeLessThanOrEqual(vp.h);
        };

        // Windowed, touch: an EARLY item (speed 0.25x) works.
        await settings.tap();
        await expect(menu).toBeVisible();
        await bounds('windowed');
        const quarter = menu.getByRole('menuitem', { name: /^0\.25×/ });
        await onScreen(quarter);
        await quarter.tap();
        await expect.poll(() => media.evaluate((m) => (m as HTMLMediaElement).playbackRate)).toBe(0.25);

        // Windowed, keyboard: a LATER item (Mark loop out) is reached by
        // arrows inside the scrolling menu and lies on screen when focused.
        await settings.focus();
        await page.keyboard.press('Enter');
        await expect(menu).toBeVisible();
        await bounds('windowed, keyboard');
        const loopOut = menu.getByTestId('viewer-loop-out');
        for (let i = 0; i < 30; i += 1) {
          if (await loopOut.evaluate((el) => el === document.activeElement)) break;
          await page.keyboard.press('ArrowDown');
        }
        await expect(loopOut).toBeFocused();
        await onScreen(loopOut);
        await page.keyboard.press('Escape');
        await expect(menu).toHaveCount(0);

        // Jump (a later item, by touch): the input is on screen and seeks,
        // with no navigation to another asset or post.
        await settings.tap();
        const jumpItem = menu.getByTestId('viewer-transport-jump');
        await onScreen(jumpItem);
        await jumpItem.tap();
        const input = dialog.getByTestId('viewer-jump-input');
        await expect(input).toBeVisible();
        const ib = (await input.boundingBox())!;
        expect(ib.x).toBeGreaterThanOrEqual(0);
        expect(ib.x + ib.width).toBeLessThanOrEqual(vp.w);
        expect(ib.y).toBeGreaterThanOrEqual(0);
        expect(ib.y + ib.height).toBeLessThanOrEqual(vp.h);
        await input.fill('1');
        await input.press('Enter');
        await expect.poll(() => media.evaluate((m) => (m as HTMLMediaElement).currentTime)).toBeCloseTo(1, 1);
        expect(page.url()).toBe(urlBefore);
        if (selected !== null) await expect(strip).toHaveAttribute('aria-label', selected);

        // Maximized: the same menu still fits.
        await dialog.getByTestId('viewer-more-trigger').tap();
        await dialog.getByTestId('viewer-more-panel').getByTestId('viewer-menu-maximize').tap();
        await expect.poll(() => dialog.evaluate((d) => d.matches(':modal'))).toBe(true);
        await settings.tap();
        await expect(menu).toBeVisible();
        await bounds('maximized');
        await onScreen(menu.getByTestId('viewer-loop-in'));
        await page.keyboard.press('Escape');
        await expect(menu).toHaveCount(0);
      } finally {
        await closeOwnedContext(ctx);
      }
    });
  }

  test('audio: primary controls with mute at 390px', async ({ browser }) => {
    const ctx = await context(browser, 390, 844, true);
    try {
      const page = await ctx.newPage();
      const { postId, assetId } = await pick(page, 'audio');
      const { dialog } = await openOn(page, postId, assetId);
      await expectPrimary(page, dialog, 'audio 390x844');
    } finally {
      await closeOwnedContext(ctx);
    }
  });

  test('an audiobook uses the compact transport without Mute or Volume; Fullscreen sits in that transport, not the header (#1843)', async ({ page }) => {
    const { assetId } = await pick(page, 'audio');
    await page.route(
      (url) => url.pathname === `/api/v1/assets/${assetId}`,
      async (route) => {
        if (route.request().method() !== 'GET') return route.continue();
        const r = await route.fetch();
        const body = (await r.json()) as Record<string, unknown>;
        await route.fulfill({ response: r, json: { ...body, file_extension: 'm4b' } });
      },
    );
    await page.goto(`/assets/${assetId}`);
    const dialog = page.getByTestId('asset-playlist');
    await expect(dialog).toHaveAttribute('open', '');
    await expect(dialog.getByTestId('viewer-scrubber')).toBeVisible({ timeout: 20_000 });
    await expect(dialog.getByRole('button', { name: /^(Mute|Unmute)$/ })).toHaveCount(0);
    await expect(dialog.getByRole('slider', { name: 'Volume' }), 'no volume on a non-media timeline').toHaveCount(0);
    // #1843: the audiobook has the compact media transport, with Fullscreen
    // reachable there and no duplicate Fullscreen in the header.
    const transport = dialog.getByTestId('viewer-transport');
    await expect(transport).toBeVisible();
    await expect(transport.getByTestId('viewer-transport-fullscreen')).toBeVisible();
    await expect(dialog.getByTestId('viewer-actions').getByRole('button', { name: 'Fullscreen (F)' })).toHaveCount(0);
    // The intercepted read can still be in flight (the audiobook view keeps
    // fetching); never let it end up in the next test on this worker.
    await page.unrouteAll({ behavior: 'ignoreErrors' });
  });
});

// #1830 follow-up (owner: "too many of the video controls" hidden; repeated
// counts and clocks). Short seek is always one click; speed and loop are
// direct where the transport has room; one clock; one position counter;
// the displayed time never passes the duration.
// ---- Shared browser-local audio fixture (#1830 audio captions, #1834) ----
// The local corpus' audio is a handful of short sound effects (the longest
// 1.41 s): too short for the cue positions, seeks and loops these cases
// check. So a real readable audio member of a real post opens through the
// normal post and player, and the browser is handed a synthesized,
// seekable, non-musical PCM WAV at that member's exact /file URL (byte
// ranges served, as the real /file does). The member's post and asset
// reads are made to say what the element plays (a mono 8 kHz PCM WAV of
// the fixture's length). Nothing is written, and no stored audio changes.
type AudioFxMember = {
  asset_id: string;
  restricted?: boolean;
  asset?: { id: string; file_extension?: string; file_hash?: string; status?: string; metadata?: Record<string, unknown> | null };
};
const AUDIO_FX_EXTS = /^(ogg|mp3|wav|flac|m4a|opus|aac)$/i;
const AUDIO_FX_SECONDS = 16;
const isReadableAudio = (m: AudioFxMember) =>
  !!m.asset && !m.restricted && !!m.asset.file_hash && m.asset.status === 'active' && AUDIO_FX_EXTS.test(m.asset.file_extension ?? '');
/** Real audio posts with a readable audio member, best first: the most
 *  members (a seeded multi-member post, so the member strip is real),
 *  then the oldest (the list is newest first; posts other specs create
 *  while this runs are the newest). Any length: the fixture plays. */
async function rankAudioPosts(page: Page) {
  const res = await page.request.get('/api/v1/posts?kind=audio&limit=50');
  expect(res.status()).toBe(200);
  const posts = ((await res.json()).items ?? []) as Array<{ id: string; members?: AudioFxMember[] }>;
  const ranked = posts
    .map((p, i) => ({ p, i, m: (p.members ?? []).find(isReadableAudio) }))
    .filter((x) => !!x.m)
    .sort((a, b) => (b.p.members?.length ?? 0) - (a.p.members?.length ?? 0) || b.i - a.i)
    .map((x) => ({
      postId: x.p.id, assetId: x.m!.asset!.id, ext: (x.m!.asset!.file_extension ?? '').toLowerCase(), members: x.p.members?.length ?? 0,
      storedDuration: Number(((x.m!.asset!.metadata?.audio ?? {}) as { duration_s?: number }).duration_s ?? 0),
    }));
  expect(ranked.length, 'no readable audio member among the newest 50 audio posts').toBeGreaterThan(0);
  return ranked;
}
// A short synthetic, non-music PCM WAV (a quiet 220 Hz tone), built here.
function wavOf(seconds: number, rate = 8000): Buffer {
  const n = Math.round(seconds * rate);
  const data = Buffer.alloc(n * 2);
  for (let i = 0; i < n; i++) data.writeInt16LE(Math.round(Math.sin((2 * Math.PI * 220 * i) / rate) * 1500), i * 2);
  const h = Buffer.alloc(44);
  h.write('RIFF', 0); h.writeUInt32LE(36 + data.length, 4); h.write('WAVE', 8); h.write('fmt ', 12);
  h.writeUInt32LE(16, 16); h.writeUInt16LE(1, 20); h.writeUInt16LE(1, 22); h.writeUInt32LE(rate, 24);
  h.writeUInt32LE(rate * 2, 28); h.writeUInt16LE(2, 32); h.writeUInt16LE(16, 34); h.write('data', 36); h.writeUInt32LE(data.length, 40);
  return Buffer.concat([h, data]);
}
// A small, valid, solid-colour PNG (a controlled cover, or a waveform
// mask), built here; no binary file in the tree.
function pngOf(w: number, h: number, rgb: [number, number, number]): Buffer {
  const zlib = require('node:zlib') as typeof import('node:zlib');
  const crcTable = Array.from({ length: 256 }, (_, n) => {
    let c = n;
    for (let k = 0; k < 8; k++) c = c & 1 ? 0xedb88320 ^ (c >>> 1) : c >>> 1;
    return c >>> 0;
  });
  const crc = (buf: Buffer) => {
    let c = 0xffffffff;
    for (const b of buf) c = crcTable[(c ^ b) & 0xff] ^ (c >>> 8);
    return (c ^ 0xffffffff) >>> 0;
  };
  const chunk = (type: string, data: Buffer) => {
    const len = Buffer.alloc(4);
    len.writeUInt32BE(data.length);
    const td = Buffer.concat([Buffer.from(type, 'ascii'), data]);
    const c = Buffer.alloc(4);
    c.writeUInt32BE(crc(td));
    return Buffer.concat([len, td, c]);
  };
  const ihdr = Buffer.alloc(13);
  ihdr.writeUInt32BE(w, 0);
  ihdr.writeUInt32BE(h, 4);
  ihdr[8] = 8; ihdr[9] = 2; ihdr[10] = 0; ihdr[11] = 0; ihdr[12] = 0;
  const row = Buffer.concat([Buffer.from([0]), Buffer.from(Array.from({ length: w }, () => rgb).flat())]);
  const raw = Buffer.concat(Array.from({ length: h }, () => row));
  return Buffer.concat([Buffer.from([0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a]), chunk('IHDR', ihdr), chunk('IDAT', zlib.deflateSync(raw)), chunk('IEND', Buffer.alloc(0))]);
}
// The waveform derivative for the success cases: a deterministic mask.
const WAVE_PNG = pngOf(480, 48, [255, 255, 255]);
/** The member's asset as the fixture file plays it (in place). */
function asFixtureAudio(asset: Record<string, unknown>, seconds: number) {
  const meta = { ...((asset.metadata as Record<string, unknown> | null | undefined) ?? {}) };
  meta.audio = { ...((meta.audio as Record<string, unknown> | undefined) ?? {}), duration_s: seconds, codec: 'pcm_s16le', sample_rate_hz: 8000, channels: 1, bitrate_kbps: 128 };
  asset.metadata = meta;
  asset.file_extension = 'wav';
}
/** Serve `body` (a WAV of `seconds`) at the asset's exact /file URL with
 *  byte ranges, and the asset's own detail read as that file. */
async function serveAudioFixture(page: Page, assetId: string, body: Buffer, seconds: number) {
  await page.route(
    (u) => u.pathname === `/api/v1/assets/${assetId}/file`,
    (route) => {
      const range = route.request().headers()['range'];
      const m = range?.match(/bytes=(\d+)-(\d*)/);
      if (!m) return route.fulfill({ status: 200, contentType: 'audio/wav', body, headers: { 'accept-ranges': 'bytes' } });
      const start = +m[1];
      const end = m[2] ? Math.min(+m[2], body.length - 1) : body.length - 1;
      return route.fulfill({
        status: 206, contentType: 'audio/wav', body: body.subarray(start, end + 1),
        headers: { 'accept-ranges': 'bytes', 'content-range': `bytes ${start}-${end}/${body.length}` },
      });
    },
  );
  await page.route(
    (u) => u.pathname === `/api/v1/assets/${assetId}`,
    async (route) => {
      if (route.request().method() !== 'GET') return route.continue();
      const r = await route.fetch();
      const json = (await r.json()) as Record<string, unknown>;
      asFixtureAudio(json, seconds);
      await route.fulfill({ response: r, json });
    },
  );
}

test.describe('UI-15 #1830 direct playback controls', () => {
  type DMember = {
    restricted?: boolean;
    asset?: { id: string; file_extension?: string; file_hash?: string; preview_available?: boolean };
  };
  async function pickVideo(page: Page) {
    const res = await page.request.get('/api/v1/posts?kind=video&limit=50');
    const posts = ((await res.json()).items ?? []) as Array<{ id: string; members?: DMember[] }>;
    for (const p of posts) {
      const m = (p.members ?? []).find(
        (x) => !x.restricted && !!x.asset?.file_hash && !!x.asset.preview_available &&
          ['mp4', 'webm', 'mov', 'mkv', 'm4v'].includes((x.asset.file_extension ?? '').toLowerCase()),
      );
      if (m) return { postId: p.id, assetId: m.asset!.id };
    }
    throw new Error('no readable seeded video among the newest 50 video posts');
  }
  async function openVideo(page: Page) {
    const { postId, assetId } = await pickVideo(page);
    await page.route(
      (url) => url.pathname === `/api/v1/posts/${postId}`,
      async (route) => {
        if (route.request().method() !== 'GET') return route.continue();
        const r = await route.fetch();
        const body = (await r.json()) as { cover_asset_id?: string };
        body.cover_asset_id = assetId;
        await route.fulfill({ response: r, json: body });
      },
    );
    await page.goto(`/?post=${postId}`);
    const dialog = page.getByTestId('asset-playlist');
    await expect(dialog).toHaveAttribute('open', '');
    const media = dialog.locator('video').first();
    await expect
      .poll(() => media.evaluate((m) => ((m as HTMLMediaElement).readyState >= 1 ? (m as HTMLMediaElement).duration : 0)), { timeout: 30_000 })
      .toBeGreaterThan(0);
    await page.keyboard.press('k');
    await expect.poll(() => media.evaluate((m) => (m as HTMLMediaElement).paused)).toBe(true);
    return { dialog, media, postId };
  }
  const ctxFor = (browser: import('@playwright/test').Browser, w: number, h: number, touch: boolean) =>
    browser.newContext({ storageState: ADMIN_STATE_PATH, viewport: { width: w, height: h }, hasTouch: touch, isMobile: touch });
  const now = (media: import('@playwright/test').Locator) => media.evaluate((m) => (m as HTMLMediaElement).currentTime);
  /** The transport clock as [elapsed, total] in seconds. */
  async function clock(dialog: import('@playwright/test').Locator): Promise<[number, number]> {
    const txt = (await dialog.getByTestId('viewer-transport-time').textContent()) ?? '';
    const parse = (s: string) => {
      const m = s.match(/(?:(\d+):)?(\d+):(\d{2})\.(\d{3})/);
      return m ? (m[1] ? +m[1] * 3600 : 0) + +m[2] * 60 + +m[3] + +m[4] / 1000 : NaN;
    };
    const [a, b] = txt.split('/');
    return [parse(a ?? ''), parse(b ?? '')];
  }

  for (const vp of [
    { w: 320, h: 740 },
    { w: 390, h: 844 },
  ]) {
    test(`${vp.w}x${vp.h}: short back and forward seek are one tap, with play, the clock, mute, settings and fullscreen, and nothing overflows`, async ({ browser }) => {
      test.setTimeout(90_000);
      const ctx = await ctxFor(browser, vp.w, vp.h, true);
      try {
        const page = await ctx.newPage();
        const { dialog, media } = await openVideo(page);
        const bar = dialog.getByTestId('viewer-transport');
        for (const name of [/^(Play|Pause)$/, /^Back 1 s$/, /^Forward 1 s$/, /^(Mute|Unmute)$/, /^Playback settings$/, /^(Fullscreen|Exit fullscreen) \(F\)$/]) {
          const b = bar.getByRole('button', { name });
          await expect(b, `missing direct control ${name}`).toBeVisible();
          const bb = (await b.boundingBox())!;
          expect(bb.x).toBeGreaterThanOrEqual(0);
          expect(bb.x + bb.width).toBeLessThanOrEqual(vp.w);
          expect(Math.min(bb.width, bb.height)).toBeGreaterThanOrEqual(36);
        }
        await expect(bar.getByTestId('viewer-transport-time')).toBeVisible();
        const g = await bar.evaluate((b) => ({ sw: b.scrollWidth, cw: b.clientWidth, h: Math.round(b.getBoundingClientRect().height) }));
        console.log('DIRECT-GEOMETRY', `${vp.w}x${vp.h}`, JSON.stringify(g));
        expect(g.sw).toBeLessThanOrEqual(g.cw);
        expect(await page.evaluate(() => document.documentElement.scrollWidth - document.documentElement.clientWidth)).toBeLessThanOrEqual(0);
        // One tap each, one action each.
        const t0 = await now(media);
        await bar.getByRole('button', { name: /^Forward 1 s$/ }).tap();
        await expect.poll(() => now(media)).toBeCloseTo(t0 + 1, 1);
        await bar.getByRole('button', { name: /^Back 1 s$/ }).tap();
        await expect.poll(() => now(media)).toBeCloseTo(t0, 1);
        // Settings keeps only what is not direct: no short seek in it.
        await bar.getByRole('button', { name: 'Playback settings' }).tap();
        const menu = page.getByTestId('viewer-transport-menu');
        await expect(menu).toBeVisible();
        await expect(menu.getByText(/^Back 1 s/)).toHaveCount(0);
        await expect(menu.getByText(/^Back 10 s/)).toHaveCount(1);
        await page.keyboard.press('Escape');
        // Details opened and closed: the transport is still whole.
        await dialog.getByTestId('viewer-details-open').click();
        await page.keyboard.press('Escape');
        const g2 = await bar.evaluate((b) => ({ sw: b.scrollWidth, cw: b.clientWidth }));
        expect(g2.sw).toBeLessThanOrEqual(g2.cw);
      } finally {
        await closeOwnedContext(ctx);
      }
    });
  }

  test('desktop: speed choices and loop in/out are direct, settings holds only the rest, and each acts once', async ({ browser }) => {
    test.setTimeout(90_000);
    const ctx = await ctxFor(browser, 1440, 900, false);
    try {
      const page = await ctx.newPage();
      const { dialog, media } = await openVideo(page);
      const bar = dialog.getByTestId('viewer-transport');
      const speed = bar.getByRole('group', { name: 'Speed' });
      await expect(speed).toBeVisible();
      for (const r of ['0.5×', '1×', '2×']) await expect(speed.getByRole('button', { name: r, exact: true })).toBeVisible();
      await speed.getByRole('button', { name: '2×', exact: true }).click();
      await expect.poll(() => media.evaluate((m) => (m as HTMLMediaElement).playbackRate)).toBe(2);
      await expect(speed.getByRole('button', { name: '2×', exact: true })).toHaveAttribute('aria-pressed', 'true');
      // Loop in at 1 s, out at 2 s, by the direct buttons.
      const jump = async (v: string) => {
        await page.keyboard.press('g');
        const input = dialog.getByTestId('viewer-jump-input');
        await input.fill(v);
        await input.press('Enter');
        await expect(input).toHaveCount(0);
      };
      await jump('1');
      await bar.getByTestId('viewer-loop-in').click();
      await jump('2');
      await bar.getByTestId('viewer-loop-out').click();
      await expect(bar.getByTestId('viewer-loop-in')).toHaveText(/\(0:01\.\d{3}\)/);
      await expect(bar.getByTestId('viewer-loop-out')).toHaveText(/\(0:02\.\d{3}\)/);
      // Settings: only the remaining rates, extended seek, Jump, clear loop,
      // shortcuts. Nothing that is already direct; no empty group.
      await bar.getByRole('button', { name: 'Playback settings' }).click();
      const menu = page.getByTestId('viewer-transport-menu');
      await expect(menu).toBeVisible();
      await expect(menu.getByRole('menuitem', { name: /^2×/ })).toHaveCount(0);
      await expect(menu.getByRole('menuitem', { name: /^4×/ })).toHaveCount(1);
      await expect(menu.getByTestId('viewer-loop-in')).toHaveCount(0);
      await expect(menu.getByText(/^Back 1 s/)).toHaveCount(0);
      await expect(menu.getByRole('menuitem', { name: /^Clear loop/ })).toHaveCount(1);
      const emptyGroups = await menu.evaluate((m) =>
        Array.from(m.querySelectorAll('[role="group"]')).filter((g) => g.querySelectorAll('[role="menuitem"]').length === 0).length,
      );
      expect(emptyGroups, 'an empty settings group').toBe(0);
      await menu.getByRole('menuitem', { name: /^4×/ }).click();
      await expect.poll(() => media.evaluate((m) => (m as HTMLMediaElement).playbackRate)).toBe(4);
      // Clear loop stays in settings and clears both direct markers (an
      // active 1-2 s loop would wrap the next seek back to loop in).
      await bar.getByRole('button', { name: 'Playback settings' }).click();
      await menu.getByRole('menuitem', { name: /^Clear loop/ }).click();
      await expect(bar.getByTestId('viewer-loop-in')).not.toHaveText(/\(\d/);
      await expect(bar.getByTestId('viewer-loop-out')).not.toHaveText(/\(\d/);
      // Short seek is direct here too, and acts once.
      const t0 = await now(media);
      await bar.getByRole('button', { name: /^Forward 1 s$/ }).click();
      await expect.poll(() => now(media)).toBeCloseTo(t0 + 1, 1);
    } finally {
      await closeOwnedContext(ctx);
    }
  });

  test('one clock: no canvas time for media; the HUD shows only zoom when zoomed', async ({ browser }) => {
    test.setTimeout(90_000);
    const ctx = await ctxFor(browser, 1440, 900, false);
    try {
      const page = await ctx.newPage();
      const { dialog } = await openVideo(page);
      await expect(dialog.getByTestId('viewer-transport-time')).toBeVisible();
      await expect(dialog.getByTestId('viewer-hud')).toHaveCount(0);
      await dialog.getByTestId('viewer-more-trigger').click();
      await dialog.getByTestId('viewer-more-panel').getByTestId('viewer-zoom-2').click();
      await expect(dialog.getByTestId('viewer-hud')).toHaveText(/^\s*200%\s*$/);
    } finally {
      await closeOwnedContext(ctx);
    }
  });

  test('one position counter with the strip expanded and collapsed, and it follows the member', async ({ page }) => {
    const list = await page.request.get('/api/v1/posts?limit=30');
    const posts = ((await list.json()).items ?? []) as Array<{ id: string; members?: Array<{ restricted?: boolean }> }>;
    const post = posts.find((p) => (p.members ?? []).length >= 3 && (p.members ?? []).every((m) => !m.restricted));
    expect(post, 'no post with three or more openable members').toBeTruthy();
    await page.goto(`/?post=${post!.id}`);
    const dialog = page.getByTestId('asset-playlist');
    await expect(dialog).toHaveAttribute('open', '');
    // A post-position counter reads "n / <member count>". A document page
    // counter on a member ("1 / 36") is a different quantity and is not counted.
    const n = post!.members!.length;
    const counters = () =>
      dialog.evaluate((d, n) =>
        Array.from(d.querySelectorAll('*'))
          .filter((el) => el.children.length === 0 && new RegExp(`^\\d+ / ${n}$`).test((el.textContent ?? '').trim()))
          .filter((el) => {
            const r = el.getBoundingClientRect();
            return r.width > 0 && r.height > 0 && getComputedStyle(el).visibility !== 'hidden';
          })
          .map((el) => (el.textContent ?? '').trim()), n);
    const toggle = dialog.getByRole('button', { name: /^(Hide|Show) asset strip$/ });
    await expect(toggle).toBeVisible();
    if ((await toggle.getAttribute('aria-expanded')) !== 'true') await toggle.click();
    await expect(toggle).toHaveAttribute('aria-expanded', 'true');
    expect(await counters(), 'strip expanded').toHaveLength(1);
    await toggle.click();
    await expect(toggle).toHaveAttribute('aria-expanded', 'false');
    const collapsed = await counters();
    expect(collapsed, 'strip collapsed').toHaveLength(1);
    await page.keyboard.press('ArrowDown');
    await expect.poll(async () => (await counters())[0]).not.toBe(collapsed[0]);
    expect(await counters()).toHaveLength(1);
    await toggle.click();
  });

  test('elapsed never passes the duration, and a corrected duration is adopted; an unknown one is not published', async ({ browser }) => {
    test.setTimeout(90_000);
    const ctx = await ctxFor(browser, 1440, 900, false);
    try {
      const page = await ctx.newPage();
      const { dialog, media } = await openVideo(page);
      const rail = dialog.getByTestId('viewer-scrubber');
      const real = await media.evaluate((m) => (m as HTMLMediaElement).duration);
      // A shorter reported duration, as an HLS playlist can report, then the
      // playhead past it (the element's own position; nothing is clamped in
      // the media).
      await media.evaluate((m, d) => {
        Object.defineProperty(m, 'duration', { configurable: true, get: () => d });
        m.dispatchEvent(new Event('loadedmetadata'));
        m.dispatchEvent(new Event('durationchange'));
      }, real - 1);
      await media.evaluate((m, t) => ((m as HTMLMediaElement).currentTime = t), real - 0.2);
      await expect.poll(() => now(media)).toBeCloseTo(real - 0.2, 1);
      // Wait for the clock to reflect that position (the old build then
      // showed it as is, past the total; it must not pass it).
      await expect.poll(async () => (await clock(dialog))[0], { timeout: 10_000 }).toBeGreaterThan(real - 2);
      const [a1, b1] = await clock(dialog);
      const v1 = Number(await rail.getAttribute('aria-valuenow'));
      const m1 = Number(await rail.getAttribute('aria-valuemax'));
      console.log('DURATION-EDGE short', JSON.stringify({ real, elapsed: a1, total: b1, valuenow: v1, valuemax: m1, media: await now(media) }));
      expect(a1, 'the shown elapsed passed the shown total').toBeLessThanOrEqual(b1);
      expect(v1, 'the slider value passed its maximum').toBeLessThanOrEqual(m1);
      // The corrected (real) duration arrives: adopted.
      await media.evaluate((m, d) => {
        Object.defineProperty(m, 'duration', { configurable: true, get: () => d });
        m.dispatchEvent(new Event('durationchange'));
      }, real);
      await expect.poll(async () => (await clock(dialog))[1]).toBeCloseTo(real, 2);
      await expect.poll(async () => (await clock(dialog))[0]).toBeCloseTo(real - 0.2, 1);
      // An unknown duration is not published.
      await media.evaluate((m) => {
        Object.defineProperty(m, 'duration', { configurable: true, get: () => Infinity });
        m.dispatchEvent(new Event('durationchange'));
      });
      await page.evaluate(() => new Promise((r) => requestAnimationFrame(() => requestAnimationFrame(r))));
      expect((await clock(dialog))[1]).toBeCloseTo(real, 2);
      expect(await media.evaluate((m) => (m as HTMLMediaElement).paused), 'the clamp paused or moved the media').toBe(true);
      // C2: a fractional-millisecond duration (1.2346 s, which rounds UP to
      // 1.235) with the paused playhead beyond it. The clock and every rail
      // value use the same millisecond basis, and rendering the bound does
      // not seek the media.
      await media.evaluate((m) => ((m as HTMLMediaElement).currentTime = 1.3));
      await expect.poll(() => now(media)).toBeCloseTo(1.3, 2);
      await media.evaluate((m) => {
        const w = window as unknown as { __aaSeeks: number };
        w.__aaSeeks = 0;
        m.addEventListener('seeking', () => (w.__aaSeeks += 1));
        Object.defineProperty(m, 'duration', { configurable: true, get: () => 1.2346 });
        m.dispatchEvent(new Event('durationchange'));
      });
      await expect(dialog.getByTestId('viewer-transport-time')).toHaveText('0:01.235 / 0:01.235');
      await page.evaluate(() => new Promise((r) => requestAnimationFrame(() => requestAnimationFrame(r))));
      const endpoint = await rail.evaluate((r) => ({
        valuenow: r.getAttribute('aria-valuenow'),
        valuemax: r.getAttribute('aria-valuemax'),
        valuetext: r.getAttribute('aria-valuetext'),
      }));
      const after = await media.evaluate((m) => ({
        currentTime: (m as HTMLMediaElement).currentTime,
        paused: (m as HTMLMediaElement).paused,
        seeks: (window as unknown as { __aaSeeks: number }).__aaSeeks,
      }));
      console.log('DURATION-EDGE fractional', JSON.stringify({ clock: await dialog.getByTestId('viewer-transport-time').textContent(), ...endpoint, media: after }));
      expect(endpoint.valuemax, 'the slider maximum is not on the clock basis').toBe('1.235');
      expect(endpoint.valuenow, 'the slider value is not on the clock basis').toBe('1.235');
      expect(endpoint.valuetext).toBe('0:01.235 of 0:01.235');
      expect(after.seeks, 'rendering the bound sought the media').toBe(0);
      expect(after.currentTime, 'rendering the bound moved the media').toBeCloseTo(1.3, 3);
      expect(after.paused).toBe(true);
    } finally {
      await closeOwnedContext(ctx);
    }
  });

  // ---- C1: the one position count sits clear of the playback bar ----------
  // The reference post from review (a multi-member post opened on a video),
  // or else any multi-member post with a readable video.
  const REFERENCE_POST = 'cca2ae55-c650-55c6-6266-dab506fd6baf';
  const isVideo = (x: DMember) =>
    !x.restricted && !!x.asset?.file_hash && !!x.asset.preview_available &&
    ['mp4', 'webm', 'mov', 'mkv', 'm4v'].includes((x.asset.file_extension ?? '').toLowerCase());
  async function pickMultiVideo(page: Page) {
    const ref = await page.request.get(`/api/v1/posts/${REFERENCE_POST}`);
    if (ref.ok()) {
      const p = (await ref.json()) as { id: string; members?: DMember[] };
      const v = (p.members ?? []).find(isVideo);
      if (v && (p.members ?? []).length >= 3) return { postId: p.id, assetId: v.asset!.id, count: p.members!.length };
    }
    const res = await page.request.get('/api/v1/posts?kind=video&limit=50');
    const posts = ((await res.json()).items ?? []) as Array<{ id: string; members?: DMember[] }>;
    for (const p of posts) {
      const v = (p.members ?? []).find(isVideo);
      if (v && (p.members ?? []).length >= 3) return { postId: p.id, assetId: v.asset!.id, count: p.members!.length };
    }
    throw new Error('no multi-member post with a readable video');
  }
  for (const vp of [
    { w: 320, h: 740 },
    { w: 390, h: 844 },
    { w: 480, h: 740 },
    { w: 700, h: 740 },
    { w: 1440, h: 900 },
  ]) {
    test(`${vp.w}x${vp.h}: one position count, clear of the playback bar, expanded and collapsed, following ArrowDown`, async ({ browser }) => {
      test.setTimeout(120_000);
      const touch = vp.w < 768;
      const ctx = await ctxFor(browser, vp.w, vp.h, touch);
      try {
        const page = await ctx.newPage();
        const { postId, assetId, count } = await pickMultiVideo(page);
        await page.route(
          (url) => url.pathname === `/api/v1/posts/${postId}`,
          async (route) => {
            if (route.request().method() !== 'GET') return route.continue();
            const r = await route.fetch();
            const body = (await r.json()) as { cover_asset_id?: string };
            body.cover_asset_id = assetId;
            await route.fulfill({ response: r, json: body });
          },
        );
        await page.goto(`/?post=${postId}`);
        const dialog = page.getByTestId('asset-playlist');
        await expect(dialog).toHaveAttribute('open', '');
        const bar = dialog.getByTestId('viewer-transport');
        await expect(bar).toBeVisible({ timeout: 30_000 });
        // Every visible leaf reading "n / <member count>", with its box and
        // whether it overlaps the playback bar.
        const positions = () =>
          dialog.evaluate((d, n) => {
            const t = d.querySelector('[data-testid="viewer-transport"]')?.getBoundingClientRect() ?? null;
            return Array.from(d.querySelectorAll('*'))
              .filter((el) => el.children.length === 0 && new RegExp(`^\\d+ / ${n}$`).test((el.textContent ?? '').trim()))
              .map((el) => ({ el, r: el.getBoundingClientRect() }))
              .filter(({ el, r }) => r.width > 0 && r.height > 0 && getComputedStyle(el).visibility !== 'hidden')
              .map(({ el, r }) => ({
                text: (el.textContent ?? '').trim(),
                box: { x: Math.round(r.left), y: Math.round(r.top), w: Math.round(r.width), h: Math.round(r.height) },
                overlapsBar: !!t && r.left < t.right && t.left < r.right && r.top < t.bottom && t.top < r.bottom,
                inViewport: r.left >= 0 && r.top >= 0 && r.right <= innerWidth && r.bottom <= innerHeight,
              }));
          }, count);
        const toggle = dialog.getByRole('button', { name: /^(Hide|Show) asset strip$/ });
        await expect(toggle).toBeVisible();
        for (const state of ['expanded', 'collapsed'] as const) {
          const want = state === 'expanded' ? 'true' : 'false';
          if ((await toggle.getAttribute('aria-expanded')) !== want) await toggle.click();
          await expect(toggle).toHaveAttribute('aria-expanded', want);
          await expect(bar).toBeVisible();
          const tb = (await bar.boundingBox())!;
          const pos = await positions();
          console.log('POSITION-GEOMETRY', `${vp.w}x${vp.h}`, state, JSON.stringify({ transport: { x: Math.round(tb.x), y: Math.round(tb.y), w: Math.round(tb.width), h: Math.round(tb.height) }, positions: pos }));
          expect(pos.map((p) => p.text), `${state}: exactly one current position`).toHaveLength(1);
          expect(pos[0].overlapsBar, `${state}: the position count paints over the playback bar`).toBe(false);
          expect(pos[0].inViewport, `${state}: the position count is off screen`).toBe(true);
          // Follows the member, and stays single.
          const before = pos[0].text;
          await page.keyboard.press('ArrowDown');
          await expect.poll(async () => (await positions()).map((p) => p.text).join('|')).not.toBe(before);
          expect(await positions(), `${state}: more than one position after ArrowDown`).toHaveLength(1);
          await page.keyboard.press('ArrowUp');
          await expect.poll(async () => (await positions()).map((p) => p.text).join('|')).toBe(before);
          await expect(bar).toBeVisible({ timeout: 30_000 });
        }
        // Both member arrows and the accessible toggle remain.
        await expect(dialog.getByRole('button', { name: 'Previous asset' })).toBeVisible();
        await expect(dialog.getByRole('button', { name: 'Next asset' })).toBeVisible();
      } finally {
        await closeOwnedContext(ctx);
      }
    });
  }

  // ---- C1: no seek range until the media has a valid duration ------------
  test('unknown duration from load: elapsed over an unknown total, no seek range, play and mute work; a valid duration restores seeking', async ({ browser }) => {
    test.setTimeout(120_000);
    const ctx = await ctxFor(browser, 1440, 900, false);
    try {
      const page = await ctx.newPage();
      // Every media element reports an unknown (Infinity) duration from its
      // first metadata until the test lifts it: a live or growing source.
      await page.addInitScript(() => {
        const desc = Object.getOwnPropertyDescriptor(HTMLMediaElement.prototype, 'duration')!;
        (window as unknown as { __aaDurationUnknown: boolean }).__aaDurationUnknown = true;
        Object.defineProperty(HTMLMediaElement.prototype, 'duration', {
          configurable: true,
          get() {
            return (window as unknown as { __aaDurationUnknown: boolean }).__aaDurationUnknown ? Infinity : desc.get!.call(this);
          },
        });
      });
      const { dialog, media } = await openVideo(page);
      const bar = dialog.getByTestId('viewer-transport');
      const rail = dialog.getByTestId('viewer-scrubber');
      const time = bar.getByTestId('viewer-transport-time');
      await media.evaluate((m) => ((m as HTMLMediaElement).currentTime = 1.5));
      await expect.poll(() => now(media)).toBeCloseTo(1.5, 1);
      await expect.poll(async () => (await clock(dialog))[0], { timeout: 10_000 }).toBeGreaterThan(1);
      const unknownText = ((await time.textContent()) ?? '').trim();
      const unknownRail = await rail.evaluate((r) => ({
        role: r.getAttribute('role'),
        disabled: r.getAttribute('aria-disabled'),
        valuenow: r.getAttribute('aria-valuenow'),
        valuemax: r.getAttribute('aria-valuemax'),
        tabindex: r.getAttribute('tabindex'),
      }));
      console.log('UNKNOWN-DURATION before', JSON.stringify({ clock: unknownText, rail: unknownRail }));
      // Elapsed stays visible; the total is neutral, never 0:00.000.
      expect(unknownText).toMatch(/^\d+:\d{2}\.\d{3} \/ \u2013$/);
      expect(unknownRail.role, 'an unknown range is still offered as a slider').not.toBe('slider');
      expect(unknownRail.disabled).toBe('true');
      expect(unknownRail.valuemax, 'a zero or invented maximum is exposed').toBeNull();
      expect(unknownRail.valuenow).toBeNull();
      for (const id of ['viewer-seek-back', 'viewer-seek-forward', 'viewer-loop-in', 'viewer-loop-out']) {
        await expect(bar.getByTestId(id), `${id} is usable with no range`).toBeDisabled();
      }
      // Pointer input on the rail does not jump to zero (click, then a drag).
      const rb = (await rail.boundingBox())!;
      await page.mouse.click(rb.x + rb.width * 0.75, rb.y + rb.height / 2);
      await page.mouse.move(rb.x + rb.width * 0.2, rb.y + rb.height / 2);
      await page.mouse.down();
      await page.mouse.move(rb.x + rb.width * 0.6, rb.y + rb.height / 2, { steps: 4 });
      await page.mouse.up();
      await page.keyboard.press('ArrowRight');
      await page.keyboard.press('ArrowLeft');
      await page.evaluate(() => new Promise((r) => requestAnimationFrame(() => requestAnimationFrame(r))));
      expect(await now(media), 'pointer or key input moved the media with no range').toBeCloseTo(1.5, 1);
      // Play and mute are unaffected; fullscreen stays available.
      await bar.getByRole('button', { name: 'Play', exact: true }).click();
      await expect.poll(() => media.evaluate((m) => (m as HTMLMediaElement).paused)).toBe(false);
      await bar.getByRole('button', { name: 'Pause', exact: true }).click();
      await expect.poll(() => media.evaluate((m) => (m as HTMLMediaElement).paused)).toBe(true);
      const wasMuted = await media.evaluate((m) => (m as HTMLMediaElement).muted);
      await bar.getByTestId('viewer-transport-mute').click();
      await expect.poll(() => media.evaluate((m) => (m as HTMLMediaElement).muted)).toBe(!wasMuted);
      await bar.getByTestId('viewer-transport-mute').click();
      await expect(bar.getByTestId('viewer-transport-fullscreen')).toBeEnabled();
      // A valid duration arrives: total and seeking come back.
      const pos = await now(media);
      await media.evaluate((m) => {
        (window as unknown as { __aaDurationUnknown: boolean }).__aaDurationUnknown = false;
        m.dispatchEvent(new Event('durationchange'));
      });
      const real = await media.evaluate((m) => (m as HTMLMediaElement).duration);
      await expect.poll(async () => (await clock(dialog))[1]).toBeCloseTo(real, 2);
      const validText = ((await time.textContent()) ?? '').trim();
      await expect(rail).toHaveAttribute('role', 'slider');
      await expect(rail).not.toHaveAttribute('aria-disabled', 'true');
      expect(Number(await rail.getAttribute('aria-valuemax'))).toBeCloseTo(real, 2);
      console.log('UNKNOWN-DURATION after', JSON.stringify({ clock: validText, real, valuemax: Number(await rail.getAttribute('aria-valuemax')), at: pos }));
      expect(validText).toMatch(/^\d+:\d{2}\.\d{3} \/ \d+:\d{2}\.\d{3}$/);
      await expect(bar.getByTestId('viewer-seek-forward')).toBeEnabled();
      await bar.getByTestId('viewer-seek-forward').click();
      await expect.poll(() => now(media)).toBeCloseTo(pos + 1, 1);
      const rb2 = (await rail.boundingBox())!;
      await page.mouse.click(rb2.x + rb2.width * 0.5, rb2.y + rb2.height / 2);
      await expect.poll(() => now(media)).toBeCloseTo(real / 2, 0);
      // A late unknown duration after a valid one keeps the valid total.
      await media.evaluate((m) => {
        (window as unknown as { __aaDurationUnknown: boolean }).__aaDurationUnknown = true;
        m.dispatchEvent(new Event('durationchange'));
      });
      await page.evaluate(() => new Promise((r) => requestAnimationFrame(() => requestAnimationFrame(r))));
      expect((await clock(dialog))[1]).toBeCloseTo(real, 2);
      await expect(rail).toHaveAttribute('role', 'slider');
    } finally {
      await closeOwnedContext(ctx);
    }
  });

  // ---- #1830 captions --------------------------------------------------
  // No local media carries subtitles, so these tests declare legacy
  // metadata tracks on the REAL post response for a real member and serve
  // two small original WebVTT files at the exact variant URLs the player
  // builds. Nothing is written; no request leaves the preview.
  const VTT_EN = [
    'WEBVTT', '',
    '00:00:00.000 --> 00:00:02.000', 'Lantern check one', 'second line', '',
    '00:00:02.000 --> 10:00:00.000', 'Harbor <b>bell</b> rings & <i>fades</i><img src=x>', '',
  ].join('\n');
  const VTT_FR = [
    'WEBVTT', '',
    '00:00:00.000 --> 00:00:02.000', 'Lanterne une', 'deuxième ligne', '',
    '00:00:02.000 --> 10:00:00.000', 'La cloche du port sonne', '',
  ].join('\n');
  type CapTrack = { lang: string; title: string; key: string; body: string };
  const EN: CapTrack = { lang: 'en', title: 'English', key: 'aa-test-cc-en.vtt', body: VTT_EN };
  const FR: CapTrack = { lang: 'fr', title: 'Français', key: 'aa-test-cc-fr.vtt', body: VTT_FR };
  /** The shared audio fixture (a real audio member, the 16 s WAV at its
   *  /file, the fixture waveform): long enough for the 1 s cue and the
   *  mid-file seek onto the second cue. `patch` makes the post read agree. */
  async function pickAudio(page: Page) {
    const p = (await rankAudioPosts(page))[0];
    await serveAudioFixture(page, p.assetId, wavOf(AUDIO_FX_SECONDS), AUDIO_FX_SECONDS);
    await page.route(
      (u) => u.pathname === `/api/v1/assets/${p.assetId}/variants/screen`,
      (route) => route.fulfill({ status: 200, contentType: 'image/png', body: WAVE_PNG }),
    );
    console.log('AUDIO-FIXTURE captions', JSON.stringify(p));
    return { postId: p.postId, assetId: p.assetId, patch: (a: Record<string, unknown>) => asFixtureAudio(a, AUDIO_FX_SECONDS) };
  }
  /** Pin the member as cover, declare `tracks` on it (legacy metadata
   *  shape) and serve each file at its exact variant URL. Returns the
   *  caption URLs the page requested. */
  async function declareCaptions(page: Page, pick: { postId: string; assetId: string; patch?: (a: Record<string, unknown>) => void }, metaKey: 'video' | 'audio', tracks: CapTrack[]) {
    const requested: string[] = [];
    await page.route(
      (url) => url.pathname === `/api/v1/posts/${pick.postId}`,
      async (route) => {
        if (route.request().method() !== 'GET') return route.continue();
        const r = await route.fetch();
        const body = (await r.json()) as { cover_asset_id?: string; members?: Array<{ asset_id: string; asset?: { metadata?: Record<string, Record<string, unknown>> | null } }> };
        body.cover_asset_id = pick.assetId;
        for (const m of body.members ?? []) {
          if (m.asset_id !== pick.assetId || !m.asset) continue;
          pick.patch?.(m.asset as Record<string, unknown>);
          const meta = { ...(m.asset.metadata ?? {}) } as Record<string, Record<string, unknown>>;
          meta[metaKey] = {
            ...(meta[metaKey] ?? {}),
            subtitle_tracks: tracks.map((t, i) => ({ index: i, lang: t.lang, title: t.title, format: 'vtt', variant_key: t.key, source: 'manual' })),
          };
          m.asset.metadata = meta;
        }
        await route.fulfill({ response: r, json: body });
      },
    );
    for (const t of tracks) {
      await page.route(
        (url) => url.pathname === `/api/v1/assets/${pick.assetId}/variants/${t.key}`,
        async (route) => {
          requested.push(new URL(route.request().url()).pathname);
          await route.fulfill({ status: 200, contentType: 'text/vtt; charset=utf-8', body: t.body });
        },
      );
    }
    return requested;
  }
  async function openMedia(page: Page, postId: string, tag: 'video' | 'audio') {
    await page.goto(`/?post=${postId}`);
    const dialog = page.getByTestId('asset-playlist');
    await expect(dialog).toHaveAttribute('open', '');
    const media = dialog.locator(tag).first();
    await expect
      .poll(() => media.evaluate((m) => ((m as HTMLMediaElement).readyState >= 1 ? (m as HTMLMediaElement).duration : 0)), { timeout: 30_000 })
      .toBeGreaterThan(0);
    await page.keyboard.press('k');
    await expect.poll(() => media.evaluate((m) => (m as HTMLMediaElement).paused)).toBe(true);
    return { dialog, media };
  }
  const trackModes = (media: import('@playwright/test').Locator) =>
    media.evaluate((m) => Array.from((m as HTMLMediaElement).textTracks).map((t) => `${t.kind}:${t.language}:${t.mode}`));
  const capText = (dialog: import('@playwright/test').Locator) =>
    dialog.getByTestId('viewer-captions-text').evaluate((e) => (e as HTMLElement).innerText);
  async function seekTo(media: import('@playwright/test').Locator, t: number) {
    await media.evaluate((m, v) => ((m as HTMLMediaElement).currentTime = v), t);
    await expect.poll(() => now(media)).toBeCloseTo(t, 2);
  }
  /** The visible caption box, the canvas it sits in, and the transport. */
  const capGeometry = (dialog: import('@playwright/test').Locator) =>
    dialog.evaluate((d) => {
      const box = (el: Element | null | undefined) => {
        if (!el) return null;
        const r = el.getBoundingClientRect();
        return { x: Math.round(r.left), y: Math.round(r.top), r: Math.round(r.right), b: Math.round(r.bottom), w: Math.round(r.width), h: Math.round(r.height) };
      };
      const text = d.querySelector('[data-testid="viewer-captions-text"]');
      const layer = d.querySelector('[data-testid="viewer-captions"]');
      return { text: box(text), canvas: box(layer?.parentElement), transport: box(d.querySelector('[data-testid="viewer-transport"]')), vw: innerWidth, vh: innerHeight };
    });
  type Box = { x: number; y: number; r: number; b: number } | null;
  const overlaps = (a: Box, b: Box) => !!a && !!b && a.x < b.r && b.x < a.r && a.y < b.b && b.y < a.b;
  const inside = (a: Box, b: Box) => !!a && !!b && a.x >= b.x && a.r <= b.r && a.y >= b.y && a.b <= b.b;

  test('captions on video: one click shows the native cue as text, a second language switches it in place, off releases it, zoom and fullscreen keep it', async ({ browser }) => {
    test.setTimeout(120_000);
    const ctx = await ctxFor(browser, 1440, 900, false);
    try {
      const page = await ctx.newPage();
      const pick = await pickVideo(page);
      const requested = await declareCaptions(page, pick, 'video', [EN, FR]);
      const { dialog, media } = await openMedia(page, pick.postId, 'video');
      const bar = dialog.getByTestId('viewer-transport');
      const cc = bar.getByTestId('viewer-transport-captions');
      await expect(cc).toBeVisible();
      await expect(cc).toHaveAccessibleName('Captions');
      await expect(cc).toHaveAttribute('aria-pressed', 'false');
      await expect(dialog.getByTestId('viewer-captions')).toHaveCount(0);
      const before = await trackModes(media);
      const sprite = before.find((m) => m.startsWith('metadata:'));
      expect(before.filter((m) => m.startsWith('subtitles:')).every((m) => m.endsWith(':disabled')), JSON.stringify(before)).toBe(true);
      await seekTo(media, 1);
      // One click: on, first declared track (English), with its line break.
      await cc.click();
      await expect(cc).toHaveAttribute('aria-pressed', 'true');
      await expect.poll(() => capText(dialog), { timeout: 10_000 }).toBe('Lantern check one\nsecond line');
      await expect(dialog.getByTestId('viewer-captions-text')).toHaveAttribute('lang', 'en');
      expect(await trackModes(media)).toEqual(expect.arrayContaining(['subtitles:en:hidden', 'subtitles:fr:disabled']));
      // Cue markup is dropped, never rendered.
      await seekTo(media, 3);
      await expect.poll(() => capText(dialog)).toBe('Harbor bell rings & fades');
      expect(await dialog.getByTestId('viewer-captions-text').evaluate((e) => e.children.length), 'cue markup rendered as elements').toBe(0);
      expect(requested).toEqual([`/api/v1/assets/${pick.assetId}/variants/${EN.key}`]);
      const g1 = await capGeometry(dialog);
      console.log('CAPTIONS-GEOMETRY video 1440', JSON.stringify(g1));
      expect(inside(g1.text, g1.canvas), 'caption outside the canvas').toBe(true);
      expect(overlaps(g1.text, g1.transport), 'caption over the transport').toBe(false);
      // Switch language from Playback settings: in place, no seek, no play.
      const state0 = await media.evaluate((m) => {
        const w = window as unknown as { __aaEv: string[] };
        w.__aaEv = [];
        for (const ev of ['seeking', 'play', 'playing', 'volumechange']) m.addEventListener(ev, () => w.__aaEv.push(ev));
        const e = m as HTMLMediaElement;
        return { t: e.currentTime, paused: e.paused, volume: e.volume, muted: e.muted };
      });
      await bar.getByRole('button', { name: 'Playback settings' }).click();
      const menu = page.getByTestId('viewer-transport-menu');
      const group = menu.getByTestId('viewer-captions-menu');
      await expect(group).toBeVisible();
      await expect(group.getByRole('menuitemradio')).toHaveText([/^Off/, /^English/, /^Français/]);
      await expect(group.getByRole('menuitemradio', { name: 'English' })).toHaveAttribute('aria-checked', 'true');
      await group.getByRole('menuitemradio', { name: 'Français' }).click();
      await expect.poll(() => capText(dialog), { timeout: 10_000 }).toBe('La cloche du port sonne');
      await expect(dialog.getByTestId('viewer-captions-text')).toHaveAttribute('lang', 'fr');
      await expect(group.getByRole('menuitemradio', { name: 'Français' })).toHaveAttribute('aria-checked', 'true');
      await expect(group.getByRole('menuitemradio', { name: 'English' })).toHaveAttribute('aria-checked', 'false');
      const state1 = await media.evaluate((m) => {
        const e = m as HTMLMediaElement;
        return { t: e.currentTime, paused: e.paused, volume: e.volume, muted: e.muted, ev: (window as unknown as { __aaEv: string[] }).__aaEv };
      });
      console.log('CAPTIONS-SWITCH', JSON.stringify({ state0, state1 }));
      expect(state1.ev, 'switching captions sought, played or changed volume').toEqual([]);
      expect(state1.t).toBe(state0.t);
      expect(state1.paused).toBe(true);
      expect([state1.volume, state1.muted]).toEqual([state0.volume, state0.muted]);
      expect(await trackModes(media)).toEqual(expect.arrayContaining(['subtitles:en:disabled', 'subtitles:fr:hidden']));
      await page.keyboard.press('Escape');
      await expect(menu).toHaveCount(0);
      // Zoom: the caption is not scaled or clipped by the pan/zoom layer.
      await dialog.getByTestId('viewer-more-trigger').click();
      await dialog.getByTestId('viewer-more-panel').getByTestId('viewer-zoom-2').click();
      await expect(dialog.getByTestId('viewer-hud')).toHaveText(/^\s*200%\s*$/);
      const g2 = await capGeometry(dialog);
      console.log('CAPTIONS-GEOMETRY video 1440 zoom 200%', JSON.stringify(g2));
      expect(inside(g2.text, g2.canvas)).toBe(true);
      expect(Math.abs((g2.text?.h ?? 0) - (g1.text?.h ?? 0)), 'zoom scaled the caption').toBeLessThanOrEqual(2);
      await page.keyboard.press('0');
      // Off releases the cue and every selectable track; the sprite track is untouched.
      await cc.click();
      await expect(cc).toHaveAttribute('aria-pressed', 'false');
      await expect(dialog.getByTestId('viewer-captions')).toHaveCount(0);
      const off = await trackModes(media);
      expect(off.filter((m) => m.startsWith('subtitles:')).every((m) => m.endsWith(':disabled')), JSON.stringify(off)).toBe(true);
      expect(off.find((m) => m.startsWith('metadata:'))).toBe(sprite);
      // On again: the last chosen language comes back.
      await cc.click();
      await expect.poll(() => capText(dialog), { timeout: 10_000 }).toBe('La cloche du port sonne');
      // Fullscreen keeps the caption on the canvas.
      await bar.getByTestId('viewer-transport-fullscreen').click();
      await expect.poll(() => page.evaluate(() => !!document.fullscreenElement)).toBe(true);
      await expect.poll(() => capText(dialog)).toBe('La cloche du port sonne');
      const fs = await page.evaluate(() => {
        const t = document.querySelector('[data-testid="viewer-captions-text"]');
        const r = t?.getBoundingClientRect();
        return { inFullscreen: !!t && !!document.fullscreenElement?.contains(t), visible: !!r && r.width > 0 && r.bottom <= innerHeight };
      });
      console.log('CAPTIONS-FULLSCREEN', JSON.stringify(fs));
      expect(fs).toEqual({ inFullscreen: true, visible: true });
      await bar.getByTestId('viewer-transport-fullscreen').click();
      await expect.poll(() => page.evaluate(() => !!document.fullscreenElement)).toBe(false);
    } finally {
      await closeOwnedContext(ctx);
    }
  });

  test('captions keyboard: Playback settings opens from the keyboard and a language is chosen with arrows and Enter', async ({ browser }) => {
    test.setTimeout(90_000);
    const ctx = await ctxFor(browser, 1440, 900, false);
    try {
      const page = await ctx.newPage();
      const pick = await pickVideo(page);
      await declareCaptions(page, pick, 'video', [EN, FR]);
      const { dialog, media } = await openMedia(page, pick.postId, 'video');
      await seekTo(media, 1);
      const settings = dialog.getByTestId('viewer-transport').getByRole('button', { name: 'Playback settings' });
      await settings.focus();
      await page.keyboard.press('Enter');
      const menu = page.getByTestId('viewer-transport-menu');
      await expect(menu).toBeVisible();
      let reached = false;
      for (let i = 0; i < 24 && !reached; i++) {
        reached = await page.evaluate(() => document.activeElement?.textContent?.trim() === 'Français');
        if (!reached) await page.keyboard.press('ArrowDown');
      }
      expect(reached, 'Français is not reachable by arrows').toBe(true);
      await page.keyboard.press('Enter');
      await expect.poll(() => capText(dialog), { timeout: 10_000 }).toBe('Lanterne une\ndeuxième ligne');
      await expect(dialog.getByTestId('viewer-transport-captions')).toHaveAttribute('aria-pressed', 'true');
      await page.keyboard.press('Escape');
      await expect(menu).toHaveCount(0);
      expect(await media.evaluate((m) => (m as HTMLMediaElement).paused)).toBe(true);
    } finally {
      await closeOwnedContext(ctx);
    }
  });

  test('captions on audio: one track, no language group, cue shown above the waveform, off releases it', async ({ browser }) => {
    test.setTimeout(90_000);
    const ctx = await ctxFor(browser, 1440, 900, false);
    try {
      const page = await ctx.newPage();
      const pick = await pickAudio(page);
      const requested = await declareCaptions(page, pick, 'audio', [EN]);
      const { dialog, media } = await openMedia(page, pick.postId, 'audio');
      const bar = dialog.getByTestId('viewer-transport');
      const cc = bar.getByTestId('viewer-transport-captions');
      await expect(cc).toBeVisible();
      await bar.getByRole('button', { name: 'Playback settings' }).click();
      await expect(page.getByTestId('viewer-transport-menu')).toBeVisible();
      await expect(page.getByTestId('viewer-captions-menu')).toHaveCount(0);
      await page.keyboard.press('Escape');
      await seekTo(media, 1);
      await cc.click();
      await expect.poll(() => capText(dialog), { timeout: 10_000 }).toBe('Lantern check one\nsecond line');
      expect(requested).toEqual([`/api/v1/assets/${pick.assetId}/variants/${EN.key}`]);
      const g = await capGeometry(dialog);
      const wave = await dialog.getByTestId('audio-strip').boundingBox();
      console.log('CAPTIONS-GEOMETRY audio 1440', JSON.stringify({ ...g, waveTop: wave ? Math.round(wave.y) : null }));
      expect(inside(g.text, g.canvas)).toBe(true);
      expect(overlaps(g.text, g.transport)).toBe(false);
      expect(g.text!.b, 'caption over the waveform').toBeLessThanOrEqual(Math.round(wave!.y));
      await cc.click();
      await expect(dialog.getByTestId('viewer-captions')).toHaveCount(0);
      const off = await trackModes(media);
      expect(off).toEqual(['subtitles:en:disabled']);
    } finally {
      await closeOwnedContext(ctx);
    }
  });

  // #1834 C1: an audio caption stays visible in a short window. The
  // shared audio fixture (a seeded multi-member audio post, so the member
  // strip is real), a browser-local two-line WebVTT cue, the member
  // strip EXPANDED; the caption must lie wholly inside the canvas that
  // clips it, clear of the seek strip and the transport.
  for (const st of [
    { w: 568, h: 320, mode: 'windowed' as const, label: 'short landscape, windowed, strip expanded' },
    { w: 390, h: 844, mode: 'windowed' as const, label: 'portrait' },
    { w: 568, h: 320, mode: 'fullscreen' as const, label: 'short landscape, fullscreen' },
  ]) {
    test(`audio caption ${st.label} ${st.w}x${st.h}: visible inside its canvas, clear of the seek strip and transport; seeking paused keeps it`, async ({ browser }) => {
      test.setTimeout(120_000);
      const ctx = await ctxFor(browser, st.w, st.h, true);
      try {
        const page = await ctx.newPage();
        const pick = await pickAudio(page);
        await declareCaptions(page, pick, 'audio', [EN]);
        const { dialog, media } = await openMedia(page, pick.postId, 'audio');
        const prefs = () => page.evaluate(() => Object.fromEntries(Object.keys(localStorage).filter((k) => k.startsWith('assetPlaylist.')).map((k) => [k, localStorage.getItem(k)])));
        if (st.mode === 'windowed') {
          const toggle = dialog.getByRole('button', { name: /^(Hide|Show) asset strip$/ });
          if (await toggle.count()) {
            if ((await toggle.getAttribute('aria-expanded')) !== 'true') await toggle.tap();
            await expect(toggle).toHaveAttribute('aria-expanded', 'true');
          }
        }
        const prefs0 = await prefs();
        const bar = dialog.getByTestId('viewer-transport');
        if (st.mode === 'fullscreen') {
          await bar.getByTestId('viewer-transport-fullscreen').tap();
          await expect.poll(() => page.evaluate(() => !!document.fullscreenElement)).toBe(true);
        }
        await seekTo(media, 1);
        const cc = bar.getByTestId('viewer-transport-captions');
        await cc.tap();
        await expect.poll(() => capText(dialog), { timeout: 10_000 }).toBe('Lantern check one\nsecond line');
        const geom = () =>
          page.evaluate(() => {
            const box = (el: Element | null | undefined) => {
              if (!el) return null;
              const r = el.getBoundingClientRect();
              return { x: r.left, y: r.top, r: r.right, b: r.bottom, h: Math.round(r.height) };
            };
            const text = document.querySelector('[data-testid="viewer-captions-text"]');
            const canvas = document.querySelector('[data-testid="viewer-captions"]')?.parentElement;
            const t = box(text), c = box(canvas);
            const visible = t && c ? Math.max(0, Math.min(t.r, c.r) - Math.max(t.x, c.x)) * Math.max(0, Math.min(t.b, c.b) - Math.max(t.y, c.y)) : 0;
            const area = t ? (t.r - t.x) * (t.b - t.y) : 0;
            return {
              caption: t, canvas: c, visibleRatio: area ? Math.round((visible / area) * 1000) / 1000 : 0,
              seek: box(document.querySelector('[data-testid="audio-seek"]')),
              strip: box(document.querySelector('[data-testid="audio-strip"]')),
              transport: box(document.querySelector('[data-testid="viewer-transport"]')),
              members: box(document.querySelector('[data-testid="playlist-strip"]')),
              capped: document.querySelector('[data-testid="playlist-strip"]')?.getAttribute('data-capped') ?? null,
              lines: text ? Math.round(text.getBoundingClientRect().height / parseFloat(getComputedStyle(text).lineHeight)) : 0,
            };
          });
        type G = Awaited<ReturnType<typeof geom>>;
        const hits = (a: G['caption'], b: G['caption']) => !!a && !!b && a.x < b.r && b.x < a.r && a.y < b.b && b.y < a.b;
        const check = (g: G, when: string) => {
          expect(g.visibleRatio, `${when}: the caption is not wholly visible in its canvas`).toBe(1);
          expect(hits(g.caption, g.strip), `${when}: caption over the seek strip`).toBe(false);
          expect(hits(g.caption, g.transport), `${when}: caption over the transport`).toBe(false);
          expect(hits(g.strip, g.transport), `${when}: seek strip over the transport`).toBe(false);
          expect(g.seek!.h, `${when}: seek surface too short`).toBeGreaterThanOrEqual(24);
        };
        const g1 = await geom();
        console.log('AUDIO-CAPTION-SHORT', `${st.w}x${st.h}`, st.label, JSON.stringify(g1));
        check(g1, st.label);
        expect(g1.lines, 'the two-line cue is not shown as two lines').toBe(2);
        // Seek while paused: lands there, stays paused, the caption stays clear.
        const dur = await media.evaluate((m) => (m as HTMLMediaElement).duration);
        const seek = dialog.getByTestId('audio-seek');
        const sb = (await seek.boundingBox())!;
        await seek.tap({ position: { x: sb.width * 0.5, y: sb.height / 2 } });
        await expect.poll(() => now(media)).toBeCloseTo(dur / 2, 0);
        expect(await media.evaluate((m) => (m as HTMLMediaElement).paused)).toBe(true);
        await expect.poll(() => capText(dialog), { timeout: 10_000 }).toBe('Harbor bell rings & fades');
        const g2 = await geom();
        console.log('AUDIO-CAPTION-SHORT after seek', `${st.w}x${st.h}`, st.label, JSON.stringify(g2));
        check(g2, `${st.label}, after seek`);
        // CC still clears it; the saved strip preferences were not touched.
        await cc.tap();
        await expect(dialog.getByTestId('viewer-captions')).toHaveCount(0);
        expect(await prefs(), 'saved strip preferences changed').toEqual(prefs0);
        if (st.mode === 'fullscreen') {
          await bar.getByTestId('viewer-transport-fullscreen').tap();
          await expect.poll(() => page.evaluate(() => !!document.fullscreenElement)).toBe(false);
        }
      } finally {
        await closeOwnedContext(ctx);
      }
    });
  }

  test('captions: no CC without a usable track (no tracks; video with only its sprite metadata track)', async ({ browser }) => {
    test.setTimeout(90_000);
    const ctx = await ctxFor(browser, 1440, 900, false);
    try {
      const page = await ctx.newPage();
      const { dialog, media } = await openVideo(page);
      const modes = await trackModes(media);
      console.log('CAPTIONS-NONE video tracks', JSON.stringify(modes));
      expect(modes.length, 'no sprite metadata track to prove against').toBeGreaterThan(0);
      expect(modes.every((m) => m.startsWith('metadata:'))).toBe(true);
      await expect(dialog.getByTestId('viewer-transport-captions')).toHaveCount(0);
      await dialog.getByTestId('viewer-transport').getByRole('button', { name: 'Playback settings' }).click();
      await expect(page.getByTestId('viewer-transport-menu')).toBeVisible();
      await expect(page.getByTestId('viewer-captions-menu')).toHaveCount(0);
      expect(await trackModes(media), 'opening the controls changed the sprite track').toEqual(modes);
    } finally {
      await closeOwnedContext(ctx);
    }
  });

  test('captions: changing member clears the cue and the control; coming back starts off with no leak', async ({ browser }) => {
    test.setTimeout(120_000);
    const ctx = await ctxFor(browser, 1440, 900, false);
    try {
      const page = await ctx.newPage();
      const pick = await pickMultiVideo(page);
      await declareCaptions(page, pick, 'video', [EN, FR]);
      const { dialog, media } = await openMedia(page, pick.postId, 'video');
      await seekTo(media, 1);
      await dialog.getByTestId('viewer-transport-captions').click();
      await expect.poll(() => capText(dialog), { timeout: 10_000 }).toBe('Lantern check one\nsecond line');
      await page.keyboard.press('ArrowDown');
      await expect(dialog.getByTestId('viewer-captions')).toHaveCount(0);
      await expect(dialog.getByTestId('viewer-transport-captions')).toHaveCount(0);
      await page.keyboard.press('ArrowUp');
      const media2 = dialog.locator('video').first();
      await expect.poll(() => media2.evaluate((m) => (m as HTMLMediaElement).readyState), { timeout: 30_000 }).toBeGreaterThanOrEqual(1);
      const cc = dialog.getByTestId('viewer-transport-captions');
      await expect(cc).toBeVisible();
      await expect(cc).toHaveAttribute('aria-pressed', 'false');
      await page.evaluate(() => new Promise((r) => setTimeout(r, 300)));
      await expect(dialog.getByTestId('viewer-captions')).toHaveCount(0);
      expect((await trackModes(media2)).filter((m) => m.startsWith('subtitles:')).every((m) => m.endsWith(':disabled'))).toBe(true);
    } finally {
      await closeOwnedContext(ctx);
    }
  });

  for (const vp of [
    { w: 320, h: 740, label: '320 narrow' },
    { w: 390, h: 844, label: '390 iOS-style' },
    { w: 412, h: 915, label: '412 Android-style' },
  ]) {
    test(`captions ${vp.label} ${vp.w}x${vp.h}: CC is one tap beside every direct control, nothing overflows, the cue clears the bar`, async ({ browser }) => {
      test.setTimeout(90_000);
      const ctx = await ctxFor(browser, vp.w, vp.h, true);
      try {
        const page = await ctx.newPage();
        const pick = await pickVideo(page);
        await declareCaptions(page, pick, 'video', [EN, FR]);
        const { dialog, media } = await openMedia(page, pick.postId, 'video');
        const bar = dialog.getByTestId('viewer-transport');
        for (const name of [/^(Play|Pause)$/, /^Back 1 s$/, /^Forward 1 s$/, /^Captions$/, /^(Mute|Unmute)$/, /^Playback settings$/, /^(Fullscreen|Exit fullscreen) \(F\)$/]) {
          const b = bar.getByRole('button', { name });
          await expect(b, `missing direct control ${name}`).toBeVisible();
          const bb = (await b.boundingBox())!;
          expect(bb.x).toBeGreaterThanOrEqual(0);
          expect(bb.x + bb.width).toBeLessThanOrEqual(vp.w);
          expect(Math.min(bb.width, bb.height)).toBeGreaterThanOrEqual(36);
        }
        const fit = await bar.evaluate((b) => ({ sw: b.scrollWidth, cw: b.clientWidth, layout: b.getAttribute('data-layout') }));
        console.log('CAPTIONS-TRANSPORT', `${vp.w}x${vp.h}`, JSON.stringify(fit));
        expect(fit.sw).toBeLessThanOrEqual(fit.cw);
        await seekTo(media, 1);
        await bar.getByTestId('viewer-transport-captions').tap();
        await expect.poll(() => capText(dialog), { timeout: 10_000 }).toBe('Lantern check one\nsecond line');
        const g = await capGeometry(dialog);
        console.log('CAPTIONS-GEOMETRY', `${vp.w}x${vp.h}`, JSON.stringify(g));
        expect(inside(g.text, g.canvas)).toBe(true);
        expect(overlaps(g.text, g.transport)).toBe(false);
        expect(g.text!.r).toBeLessThanOrEqual(vp.w);
      } finally {
        await closeOwnedContext(ctx);
      }
    });
  }

  for (const vp of [
    { w: 844, h: 390 },
    { w: 568, h: 320 },
  ]) {
    test(`captions short landscape ${vp.w}x${vp.h}: Playback settings with the language group stays on screen and a choice applies`, async ({ browser }) => {
      test.setTimeout(90_000);
      const ctx = await ctxFor(browser, vp.w, vp.h, true);
      try {
        const page = await ctx.newPage();
        const pick = await pickVideo(page);
        await declareCaptions(page, pick, 'video', [EN, FR]);
        const { dialog, media } = await openMedia(page, pick.postId, 'video');
        await seekTo(media, 1);
        const bar = dialog.getByTestId('viewer-transport');
        await expect(bar.getByTestId('viewer-transport-captions')).toBeVisible();
        await bar.getByRole('button', { name: 'Playback settings' }).tap();
        const menu = page.getByTestId('viewer-transport-menu');
        await expect(menu).toBeVisible();
        const mb = (await menu.boundingBox())!;
        console.log('CAPTIONS-MENU', `${vp.w}x${vp.h}`, JSON.stringify({ x: Math.round(mb.x), y: Math.round(mb.y), w: Math.round(mb.width), h: Math.round(mb.height) }));
        expect(mb.y).toBeGreaterThanOrEqual(0);
        expect(mb.x).toBeGreaterThanOrEqual(0);
        expect(mb.y + mb.height).toBeLessThanOrEqual(vp.h);
        expect(mb.x + mb.width).toBeLessThanOrEqual(vp.w);
        const fr = menu.getByRole('menuitemradio', { name: 'Français' });
        await fr.scrollIntoViewIfNeeded();
        await fr.tap();
        await expect(fr).toHaveAttribute('aria-checked', 'true');
        await expect.poll(() => capText(dialog), { timeout: 10_000 }).toBe('Lanterne une\ndeuxième ligne');
      } finally {
        await closeOwnedContext(ctx);
      }
    });
  }

  // ---- #1830 captions C1: real routes, uploaded tracks ------------------
  // Uploaded tracks reach the viewer only through the authorized
  // GET /assets/{id}. These tests add `subtitle_tracks` to that real
  // response (exact path, GET only) and serve the WebVTT at the exact CAS
  // path the player builds, /api/v1/storage/objects/{hash}. Nothing is
  // uploaded or written.
  const H_EN = 'aa'.repeat(32);
  const H_FR = 'bb'.repeat(32);
  const VTT_LEGACY = ['WEBVTT', '', '00:00:00.000 --> 10:00:00.000', 'Legacy line only', ''].join('\n');
  const uploaded = (langs: Array<'en' | 'fr'>) =>
    langs.map((l) => ({
      lang: l, label: l === 'en' ? 'English' : 'Français', file_hash: l === 'en' ? H_EN : H_FR,
      source_format: 'vtt', confidence: 1,
    }));
  const ASSET_PATH = /^\/api\/v1\/assets\/([0-9a-f-]{36})$/;
  /** Watch every GET /api/v1/assets/{id} and every CAS caption read. */
  function watchReads(page: Page) {
    const assetReads: string[] = [];
    const captionReads: string[] = [];
    page.on('request', (r) => {
      if (r.method() !== 'GET') return;
      const path = new URL(r.url()).pathname;
      const m = path.match(ASSET_PATH);
      if (m) assetReads.push(m[1]);
      if (path === `/api/v1/storage/objects/${H_EN}` || path === `/api/v1/storage/objects/${H_FR}`) captionReads.push(path);
    });
    return { assetReads, captionReads };
  }
  async function serveUploadedVtt(page: Page) {
    for (const [h, body] of [[H_EN, VTT_EN], [H_FR, VTT_FR]] as const) {
      await page.route(
        (url) => url.pathname === `/api/v1/storage/objects/${h}`,
        (route) => route.fulfill({ status: 200, contentType: 'text/vtt; charset=utf-8', body }),
      );
    }
  }
  type Gate = { release: () => void; wait: Promise<void> };
  const gate = (): Gate => {
    let release = () => {};
    const wait = new Promise<void>((r) => (release = r));
    return { release, wait };
  };
  /** Add uploaded tracks to the real GET /assets/{id} for `assetId`,
   *  optionally holding each response until a gate opens. Counts how many
   *  are in flight at once. */
  async function attachUploads(
    page: Page, assetId: string, tracks: ReturnType<typeof uploaded>,
    opts: { hold?: () => Gate | null; status?: number; patch?: (b: Record<string, unknown>) => void } = {},
  ) {
    const stats = { started: 0, inFlight: 0, maxInFlight: 0, fulfilled: 0, aborted: 0 };
    await page.route(
      (url) => url.pathname === `/api/v1/assets/${assetId}`,
      async (route) => {
        if (route.request().method() !== 'GET') return route.continue();
        stats.started++;
        stats.inFlight++;
        stats.maxInFlight = Math.max(stats.maxInFlight, stats.inFlight);
        try {
          const g = opts.hold?.();
          if (g) await g.wait;
          if (opts.status) {
            await route.fulfill({ status: opts.status, json: { error: 'test failure' } });
          } else {
            const r = await route.fetch();
            const body = (await r.json()) as Record<string, unknown>;
            body.subtitle_tracks = tracks;
            opts.patch?.(body);
            await route.fulfill({ response: r, json: body });
          }
          stats.fulfilled++;
        } catch {
          stats.aborted++; // the page cancelled the lookup
        } finally {
          stats.inFlight--;
        }
      },
    );
    return stats;
  }
  async function waitPlayable(media: import('@playwright/test').Locator) {
    await expect
      .poll(() => media.evaluate((m) => ((m as HTMLMediaElement).readyState >= 1 ? (m as HTMLMediaElement).duration : 0)), { timeout: 30_000 })
      .toBeGreaterThan(0);
  }

  test('captions C1 standalone /assets/{id}: uploaded tracks from the route read show CC, with no second metadata read and no VTT before selection', async ({ browser }) => {
    test.setTimeout(90_000);
    const ctx = await ctxFor(browser, 1440, 900, false);
    try {
      const page = await ctx.newPage();
      const pick = await pickVideo(page);
      const reads = watchReads(page);
      await serveUploadedVtt(page);
      const stats = await attachUploads(page, pick.assetId, uploaded(['en', 'fr']));
      await page.goto(`/assets/${pick.assetId}`);
      const media = page.locator('video').first();
      await waitPlayable(media);
      await page.keyboard.press('k');
      await expect.poll(() => media.evaluate((m) => (m as HTMLMediaElement).paused)).toBe(true);
      const cc = page.getByTestId('viewer-transport-captions');
      await expect(cc).toBeVisible();
      await page.evaluate(() => new Promise((r) => setTimeout(r, 500)));
      console.log('C1-STANDALONE reads', JSON.stringify({ assetReads: reads.assetReads, captionReads: reads.captionReads, stats }));
      expect(reads.assetReads.filter((id) => id === pick.assetId), 'the asset was read more than once').toHaveLength(1);
      expect(reads.captionReads, 'a caption file was fetched before selection').toEqual([]);
      await seekTo(media, 1);
      await cc.click();
      await expect.poll(() => page.getByTestId('viewer-captions-text').evaluate((e) => (e as HTMLElement).innerText), { timeout: 10_000 })
        .toBe('Lantern check one\nsecond line');
      expect(reads.captionReads).toEqual([`/api/v1/storage/objects/${H_EN}`]);
      await page.getByTestId('viewer-transport').getByRole('button', { name: 'Playback settings' }).click();
      await page.getByTestId('viewer-captions-menu').getByRole('menuitemradio', { name: 'Français' }).click();
      await expect.poll(() => page.getByTestId('viewer-captions-text').evaluate((e) => (e as HTMLElement).innerText)).toBe('Lanterne une\ndeuxième ligne');
      expect(reads.assetReads.filter((id) => id === pick.assetId)).toHaveLength(1);
    } finally {
      await closeOwnedContext(ctx);
    }
  });

  test('captions C1 post: one lookup for the selected member; uploaded beats legacy; metadata arriving late does not reset the media', async ({ browser }) => {
    test.setTimeout(90_000);
    const ctx = await ctxFor(browser, 1440, 900, false);
    const g = gate();
    try {
      const page = await ctx.newPage();
      const pick = await pickVideo(page);
      const reads = watchReads(page);
      await serveUploadedVtt(page);
      // The member also declares a legacy track, which must lose.
      const legacy = await declareCaptions(page, pick, 'video', [{ lang: 'en', title: 'Legacy', key: 'aa-test-cc-legacy.vtt', body: VTT_LEGACY }]);
      const stats = await attachUploads(page, pick.assetId, uploaded(['en', 'fr']), { hold: () => g });
      await page.goto(`/?post=${pick.postId}`);
      const dialog = page.getByTestId('asset-playlist');
      await expect(dialog).toHaveAttribute('open', '');
      const media = dialog.locator('video').first();
      await waitPlayable(media);
      await page.keyboard.press('k');
      await expect.poll(() => media.evaluate((m) => (m as HTMLMediaElement).paused)).toBe(true);
      await seekTo(media, 1);
      // Before the lookup answers: legacy only (the fallback), nothing fetched.
      await expect(dialog.getByTestId('viewer-transport-captions')).toBeVisible();
      await media.evaluate((m) => {
        const w = window as unknown as { __aaReset: string[] };
        w.__aaReset = [];
        for (const ev of ['emptied', 'loadstart', 'abort', 'seeking', 'play']) m.addEventListener(ev, () => w.__aaReset.push(ev));
      });
      g.release();
      await expect.poll(() => stats.fulfilled).toBe(1);
      await dialog.getByTestId('viewer-transport').getByRole('button', { name: 'Playback settings' }).click();
      const group = page.getByTestId('viewer-captions-menu');
      await expect(group.getByRole('menuitemradio')).toHaveText([/^Off/, /^English/, /^Français/]);
      await page.keyboard.press('Escape');
      const after = await media.evaluate((m) => ({
        t: (m as HTMLMediaElement).currentTime, paused: (m as HTMLMediaElement).paused,
        ev: (window as unknown as { __aaReset: string[] }).__aaReset,
      }));
      console.log('C1-POST lookup', JSON.stringify({ assetReads: reads.assetReads, stats, after, legacy, captionReads: reads.captionReads }));
      expect(after.ev, 'the metadata arrival reset or moved the media').toEqual([]);
      expect(after.t).toBeCloseTo(1, 2);
      expect(after.paused).toBe(true);
      expect(stats.started, 'more than one lookup for the mounted member').toBe(1);
      expect(stats.maxInFlight).toBe(1);
      expect(reads.assetReads, 'another asset was read').toEqual([pick.assetId]);
      expect(reads.captionReads, 'a caption file was fetched before selection').toEqual([]);
      await dialog.getByTestId('viewer-transport-captions').click();
      await expect.poll(() => capText(dialog), { timeout: 10_000 }).toBe('Lantern check one\nsecond line');
      expect(reads.captionReads).toEqual([`/api/v1/storage/objects/${H_EN}`]);
      expect(legacy, 'the legacy track was used over the upload').toEqual([]);
    } finally {
      g.release(); // a held lookup must not outlive the case
      await closeOwnedContext(ctx);
    }
  });

  test('captions C1 post: only the mounted member is looked up; a delayed lookup for a member left behind is dropped; withheld and other members are never read', async ({ browser }) => {
    test.setTimeout(120_000);
    const ctx = await ctxFor(browser, 1440, 900, false);
    const g = gate();
    try {
      const page = await ctx.newPage();
      const pick = await pickMultiVideo(page);
      const reads = watchReads(page);
      await serveUploadedVtt(page);
      // Pin the video as cover and withhold one other member, as the API
      // sends a member the viewer may not open.
      let withheldId = '';
      await page.route(
        (url) => url.pathname === `/api/v1/posts/${pick.postId}`,
        async (route) => {
          if (route.request().method() !== 'GET') return route.continue();
          const r = await route.fetch();
          const body = (await r.json()) as { cover_asset_id?: string; members?: Array<{ asset_id: string; restricted?: boolean; asset?: unknown; owner_display_name?: string }> };
          body.cover_asset_id = pick.assetId;
          const ms = body.members ?? [];
          const i = ms.findIndex((m) => m.asset_id === pick.assetId);
          const w = ms[(i + 1) % ms.length];
          withheldId = w.asset_id;
          w.restricted = true;
          w.owner_display_name = w.owner_display_name ?? 'Someone';
          delete w.asset;
          await route.fulfill({ response: r, json: body });
        },
      );
      let first = true;
      const stats = await attachUploads(page, pick.assetId, uploaded(['en']), {
        hold: () => {
          if (!first) return null;
          first = false;
          return g;
        },
      });
      await page.goto(`/?post=${pick.postId}`);
      const dialog = page.getByTestId('asset-playlist');
      await expect(dialog).toHaveAttribute('open', '');
      await waitPlayable(dialog.locator('video').first());
      await expect.poll(() => stats.started).toBe(1);
      // Leave while the first lookup is still held: to the withheld member.
      await page.keyboard.press('ArrowDown');
      await expect(dialog.getByTestId('viewer-transport-captions')).toHaveCount(0);
      g.release();
      await page.evaluate(() => new Promise((r) => setTimeout(r, 500)));
      await expect(dialog.getByTestId('viewer-transport-captions'), 'a late lookup set CC on another member').toHaveCount(0);
      await expect(dialog.getByTestId('viewer-captions')).toHaveCount(0);
      // Back: a fresh mount makes its own single lookup and gets CC.
      await page.keyboard.press('ArrowUp');
      await waitPlayable(dialog.locator('video').first());
      await expect(dialog.getByTestId('viewer-transport-captions')).toBeVisible({ timeout: 10_000 });
      await expect(dialog.getByTestId('viewer-transport-captions')).toHaveAttribute('aria-pressed', 'false');
      console.log('C1-POST navigation', JSON.stringify({ assetReads: reads.assetReads, withheldId, stats, captionReads: reads.captionReads }));
      expect(stats.started, 'one lookup per mount of the video').toBe(2);
      expect(stats.maxInFlight, 'two lookups in flight for one mounted member').toBe(1);
      expect(stats.aborted + stats.fulfilled).toBe(2);
      expect(new Set(reads.assetReads), 'a member other than the mounted video was read').toEqual(new Set([pick.assetId]));
      expect(reads.assetReads).not.toContain(withheldId);
      expect(reads.captionReads).toEqual([]);
    } finally {
      g.release(); // a held lookup must not outlive the case
      await closeOwnedContext(ctx);
    }
  });

  test('captions C1 post: legacy fallback when the lookup fails, and an answer for a different file is ignored', async ({ browser }) => {
    test.setTimeout(90_000);
    const ctx = await ctxFor(browser, 1440, 900, false);
    try {
      // A failing lookup keeps the declared legacy track.
      let page = await ctx.newPage();
      let pick = await pickVideo(page);
      const legacy = await declareCaptions(page, pick, 'video', [{ lang: 'en', title: 'Legacy', key: 'aa-test-cc-legacy.vtt', body: VTT_LEGACY }]);
      const failed = await attachUploads(page, pick.assetId, uploaded(['en']), { status: 500 });
      let open = await openMedia(page, pick.postId, 'video');
      await expect.poll(() => failed.fulfilled).toBe(1);
      await open.dialog.getByTestId('viewer-transport-captions').click();
      await expect.poll(() => capText(open.dialog), { timeout: 10_000 }).toBe('Legacy line only');
      expect(legacy).toEqual([`/api/v1/assets/${pick.assetId}/variants/aa-test-cc-legacy.vtt`]);
      await closeOwnedPage(page);
      // An answer whose file differs from the mounted member's is not its answer.
      page = await ctx.newPage();
      pick = await pickVideo(page);
      // Open the post ON the chosen video, as declareCaptions did for the
      // first branch: the post's own cover may be another kind.
      const pinned = pick;
      await page.route(
        (url) => url.pathname === `/api/v1/posts/${pinned.postId}`,
        async (route) => {
          if (route.request().method() !== 'GET') return route.continue();
          const r = await route.fetch();
          const body = (await r.json()) as { cover_asset_id?: string };
          body.cover_asset_id = pinned.assetId;
          await route.fulfill({ response: r, json: body });
        },
      );
      const reads = watchReads(page);
      await serveUploadedVtt(page);
      const other = await attachUploads(page, pick.assetId, uploaded(['en']), { patch: (b) => (b.file_hash = 'cc'.repeat(32)) });
      open = await openMedia(page, pick.postId, 'video');
      await expect.poll(() => other.fulfilled).toBe(1);
      // The pinned video is the mounted member: the only asset-detail read
      // on this page is its own (made by the mounted media body for its
      // caption lookup). Source-agnostic on purpose: with hls.js attached
      // through MSE the element's currentSrc is an opaque blob: URL.
      expect(new Set(reads.assetReads), 'the pinned video is the mounted member').toEqual(new Set([pick.assetId]));
      await page.evaluate(() => new Promise((r) => setTimeout(r, 300)));
      await expect(open.dialog.getByTestId('viewer-transport-captions'), 'tracks for another file were accepted').toHaveCount(0);
      expect(reads.captionReads).toEqual([]);
    } finally {
      await closeOwnedContext(ctx);
    }
  });

  test('captions C2: the same mounted asset id with a replacement file drops the old tracks and cue, ignores a late old reply, and looks the new file up once', async ({ browser }) => {
    test.setTimeout(120_000);
    const ctx = await ctxFor(browser, 1440, 900, false);
    // The two held lookups (A and C), released in finally if the case stops early.
    const gA = gate();
    const gC = gate();
    try {
      const page = await ctx.newPage();
      const pick = await pickVideo(page);
      // Other SEEDED posts to navigate to (the newest posts can be other
      // specs' fixtures, created and deleted while this runs).
      const list = (((await (await page.request.get('/api/v1/posts?kind=video&limit=50')).json()).items ?? []) as Array<{ id: string }>)
        .map((p) => p.id).filter((id) => id !== pick.postId);
      expect(list.length, 'need two other posts to navigate to').toBeGreaterThanOrEqual(2);
      const [postB, postC] = list;
      const HASH_B = 'dd'.repeat(32);
      const HASH_C = 'ee'.repeat(32);
      const reads = watchReads(page);
      await serveUploadedVtt(page);
      // Post A is the real post (pinned to the video). Posts B and C are
      // real post responses whose members are replaced by that same video
      // member, carrying a controlled replacement file hash.
      let memberA: Record<string, unknown> | null = null;
      await page.route(
        (url) => url.pathname === `/api/v1/posts/${pick.postId}`,
        async (route) => {
          if (route.request().method() !== 'GET') return route.continue();
          const r = await route.fetch();
          const body = (await r.json()) as { cover_asset_id?: string; members?: Array<Record<string, unknown> & { asset_id: string }> };
          body.cover_asset_id = pick.assetId;
          memberA = (body.members ?? []).find((m) => m.asset_id === pick.assetId) ?? null;
          await route.fulfill({ response: r, json: body });
        },
      );
      for (const [postId, hash] of [[postB, HASH_B], [postC, HASH_C]] as const) {
        await page.route(
          (url) => url.pathname === `/api/v1/posts/${postId}`,
          async (route) => {
            if (route.request().method() !== 'GET') return route.continue();
            const r = await route.fetch();
            const body = (await r.json()) as Record<string, unknown>;
            const m = JSON.parse(JSON.stringify(memberA)) as { asset: Record<string, unknown> };
            m.asset.file_hash = hash;
            body.members = [{ ...m, sort_order: 0 }];
            body.cover_asset_id = pick.assetId;
            await route.fulfill({ response: r, json: body });
          },
        );
      }
      // The asset lookups, in order: A (held), B, C (held). Each answers
      // for its own file, as the server would for that file.
      const plan = [
        { hash: null as string | null, tracks: uploaded(['en']), g: gA as Gate | null },
        { hash: HASH_B, tracks: uploaded(['fr']), g: null as Gate | null },
        { hash: HASH_C, tracks: uploaded(['en']), g: gC as Gate | null },
      ];
      const lookups: Array<{ n: number; done: boolean }> = [];
      await page.route(
        (url) => url.pathname === `/api/v1/assets/${pick.assetId}`,
        async (route) => {
          if (route.request().method() !== 'GET') return route.continue();
          const n = lookups.length;
          const rec = { n, done: false };
          lookups.push(rec);
          const step = plan[n];
          try {
            if (step?.g) await step.g.wait;
            const r = await route.fetch();
            const body = (await r.json()) as Record<string, unknown>;
            if (step) {
              body.subtitle_tracks = step.tracks;
              if (step.hash) body.file_hash = step.hash;
            }
            await route.fulfill({ response: r, json: body });
          } catch {
            /* the page cancelled it */
          } finally {
            rec.done = true;
          }
        },
      );
      const { dialog, media } = await openMedia(page, pick.postId, 'video');
      await seekTo(media, 1);
      await expect.poll(() => lookups.length).toBe(1);
      // Tag the one media element, and watch it for any reset.
      await media.evaluate((m) => {
        const w = window as unknown as { __aaReset: string[] };
        w.__aaReset = [];
        (m as unknown as { __aaTag: string }).__aaTag = 'original';
        for (const ev of ['emptied', 'loadstart', 'abort', 'seeking', 'play']) m.addEventListener(ev, () => w.__aaReset.push(ev));
      });
      const sameElement = () => dialog.locator('video').first().evaluate((m) => (m as unknown as { __aaTag?: string }).__aaTag === 'original');
      const navigate = async (postId: string) => {
        await page.evaluate((href) => {
          const a = document.createElement('a');
          a.href = href;
          a.id = 'aa-test-nav';
          a.textContent = 'nav';
          a.style.cssText = 'position:fixed;left:0;top:0;z-index:2147483647';
          document.body.appendChild(a);
        }, `/?post=${postId}`);
        await page.locator('#aa-test-nav').click();
        await page.evaluate(() => document.getElementById('aa-test-nav')?.remove());
        await expect.poll(() => new URL(page.url()).searchParams.get('post')).toBe(postId);
      };
      // A -> B while A's lookup is still held.
      await navigate(postB);
      await expect.poll(() => lookups.length, 'the replacement file was not looked up').toBe(2);
      const cc = dialog.getByTestId('viewer-transport-captions');
      await expect(cc).toBeVisible({ timeout: 10_000 });
      // Now release A's old reply: it must not bring English back.
      plan[0].g!.release();
      await expect.poll(() => lookups[0].done).toBe(true);
      await page.evaluate(() => new Promise((r) => setTimeout(r, 400)));
      await page.getByTestId('viewer-transport').getByRole('button', { name: 'Playback settings' }).click();
      await expect(page.getByTestId('viewer-captions-menu'), 'a second track (the old file\'s) is advertised').toHaveCount(0);
      await page.keyboard.press('Escape');
      await cc.click();
      await expect.poll(() => capText(dialog), { timeout: 10_000 }).toBe('Lanterne une\ndeuxième ligne');
      await expect(dialog.getByTestId('viewer-captions-text')).toHaveAttribute('lang', 'fr');
      const atB = {
        same: await sameElement(), t: await now(media), paused: await media.evaluate((m) => (m as HTMLMediaElement).paused),
        reset: await page.evaluate(() => (window as unknown as { __aaReset: string[] }).__aaReset),
        lookups: lookups.length, captionReads: [...reads.captionReads],
      };
      console.log('C2-REPLACE B', JSON.stringify(atB));
      expect(atB.same, 'the media element was remounted').toBe(true);
      expect(atB.reset, 'the media was reset or moved').toEqual([]);
      expect(atB.t).toBeCloseTo(1, 2);
      expect(atB.paused).toBe(true);
      expect(atB.captionReads, 'the old file\'s caption was fetched').toEqual([`/api/v1/storage/objects/${H_FR}`]);
      // B -> C with B's track resolved and showing: it clears at once,
      // before C's (held) lookup answers.
      await navigate(postC);
      await expect.poll(() => lookups.length).toBe(3);
      await expect(dialog.getByTestId('viewer-captions'), 'the old cue survived the file change').toHaveCount(0);
      await expect(cc, 'the old file\'s CC survived the file change').toHaveCount(0);
      plan[2].g!.release();
      await expect(cc).toBeVisible({ timeout: 10_000 });
      await expect(cc).toHaveAttribute('aria-pressed', 'false');
      await cc.click();
      await expect.poll(() => capText(dialog), { timeout: 10_000 }).toBe('Lantern check one\nsecond line');
      const atC = {
        same: await sameElement(), t: await now(media),
        reset: await page.evaluate(() => (window as unknown as { __aaReset: string[] }).__aaReset),
        lookups: lookups.length, assetReads: reads.assetReads, captionReads: reads.captionReads,
      };
      console.log('C2-REPLACE C', JSON.stringify(atC));
      expect(atC.same).toBe(true);
      expect(atC.reset).toEqual([]);
      expect(atC.t).toBeCloseTo(1, 2);
      expect(atC.lookups, 'one lookup per file identity').toBe(3);
      expect(new Set(atC.assetReads)).toEqual(new Set([pick.assetId]));
      expect(atC.captionReads).toEqual([`/api/v1/storage/objects/${H_FR}`, `/api/v1/storage/objects/${H_EN}`]);
    } finally {
      gA.release();
      gC.release();
      await closeOwnedContext(ctx);
    }
  });
});

// #1834: the audio waveform is audio's ONE seek surface. Real seeded Ogg
// from the local preview; the waveform derivative, cover art and other
// formats are controlled in the browser only (no uploads, no writes).
test.describe('UI-15 #1834 audio seek surface', () => {
  type AM = { asset_id: string; restricted?: boolean; asset?: { id: string; file_extension?: string; file_hash?: string; metadata?: Record<string, unknown> | null } };
  const ctxAt = (browser: import('@playwright/test').Browser, w: number, h: number, touch: boolean) =>
    browser.newContext({ storageState: ADMIN_STATE_PATH, viewport: { width: w, height: h }, hasTouch: touch, isMobile: touch });
  const cur = (m: import('@playwright/test').Locator) => m.evaluate((x) => (x as HTMLMediaElement).currentTime);
  const paused = (m: import('@playwright/test').Locator) => m.evaluate((x) => (x as HTMLMediaElement).paused);

  type Opts = {
    /** The waveform derivative: the fixture mask (default), missing,
     *  undecodable, or the fixture mask held until `stats.release()`. */
    wave?: 'mask' | '404' | 'garbage' | 'hold';
    cover?: Buffer | null;
    tags?: { title?: string; artist?: string };
    /** The file the element plays; default the shared 16 s fixture WAV. */
    file?: { body: Buffer; seconds: number };
    /** With wave 'hold': receives the hold's release at once, so the case
     *  can release it in finally even if opening fails. */
    held?: { release: () => void };
  };
  /** Open the shared audio fixture's member as the cover member, with the
   *  controlled pieces in `opts` (its cover and tags are exactly these).
   *  Counts waveform requests. */
  async function openAudio(page: Page, opts: Opts = {}) {
    const pick = (await rankAudioPosts(page))[0];
    const file = opts.file ?? { body: wavOf(AUDIO_FX_SECONDS), seconds: AUDIO_FX_SECONDS };
    const stats = { wave: 0, release: () => {} };
    let waveGate: Promise<void> = Promise.resolve();
    if (opts.wave === 'hold') waveGate = new Promise<void>((r) => {
      stats.release = r;
      if (opts.held) opts.held.release = r;
    });
    await page.route(
      (u) => u.pathname === `/api/v1/posts/${pick.postId}`,
      async (route) => {
        if (route.request().method() !== 'GET') return route.continue();
        const r = await route.fetch();
        const body = (await r.json()) as { cover_asset_id?: string; members?: AM[] };
        body.cover_asset_id = pick.assetId;
        for (const m of body.members ?? []) {
          if (m.asset_id !== pick.assetId || !m.asset) continue;
          asFixtureAudio(m.asset as Record<string, unknown>, file.seconds);
          const meta = { ...(m.asset.metadata ?? {}) } as Record<string, Record<string, unknown>>;
          const audio = { ...(meta.audio ?? {}) };
          audio.has_cover = !!opts.cover;
          audio.tags = { ...(opts.tags ?? {}) };
          meta.audio = audio;
          m.asset.metadata = meta;
        }
        await route.fulfill({ response: r, json: body });
      },
    );
    await page.route(
      (u) => u.pathname === `/api/v1/assets/${pick.assetId}/variants/screen`,
      async (route) => {
        stats.wave++;
        if (opts.wave === '404') return route.fulfill({ status: 404, json: { error: 'not found' } });
        if (opts.wave === 'garbage') return route.fulfill({ status: 200, contentType: 'image/png', body: 'not an image' });
        if (opts.wave === 'hold') await waveGate;
        try { await route.fulfill({ status: 200, contentType: 'image/png', body: WAVE_PNG }); } catch { /* cancelled by the page */ }
      },
    );
    if (opts.cover) {
      const cover = opts.cover;
      await page.route(
        (u) => u.pathname === `/api/v1/assets/${pick.assetId}/variants/cover`,
        (route) => route.fulfill({ status: 200, contentType: 'image/png', body: cover }),
      );
    }
    await serveAudioFixture(page, pick.assetId, file.body, file.seconds);
    await page.goto(`/?post=${pick.postId}`);
    const dialog = page.getByTestId('asset-playlist');
    await expect(dialog).toHaveAttribute('open', '');
    const media = dialog.locator('audio').first();
    await expect
      .poll(() => media.evaluate((m) => ((m as HTMLMediaElement).readyState >= 1 ? (m as HTMLMediaElement).duration : 0)), { timeout: 30_000 })
      .toBeGreaterThan(0);
    await page.keyboard.press('k');
    await expect.poll(() => paused(media)).toBe(true);
    console.log('AUDIO-FIXTURE', JSON.stringify({ ...pick, fixtureSeconds: file.seconds, observedDuration: await media.evaluate((m) => (m as HTMLMediaElement).duration) }));
    return { dialog, media, pick, stats };
  }
  /** Boxes of the audio parts, the transport and the canvas. */
  const audioGeometry = (dialog: import('@playwright/test').Locator) =>
    dialog.evaluate((d) => {
      const box = (sel: string) => {
        const el = d.querySelector(sel);
        if (!el) return null;
        const r = el.getBoundingClientRect();
        return { x: Math.round(r.left), y: Math.round(r.top), r: Math.round(r.right), b: Math.round(r.bottom), w: Math.round(r.width), h: Math.round(r.height) };
      };
      return {
        sliders: Array.from(d.querySelectorAll('[role="slider"]')).map((el) => el.getAttribute('data-testid') || el.getAttribute('aria-label')),
        seek: box('[data-testid="audio-seek"]'),
        strip: box('[data-testid="audio-strip"]'),
        title: box('[data-testid="audio-title"]'),
        cover: box('[data-testid="audio-cover"]'),
        transport: box('[data-testid="viewer-transport"]'),
        body: box('[data-testid="audio-body"]'),
        genericRail: box('[data-testid="viewer-scrubber"]'),
        surface: d.querySelector('[data-testid="audio-seek"]')?.getAttribute('data-surface') ?? null,
        vw: innerWidth,
        vh: innerHeight,
      };
    });
  type B = { x: number; y: number; r: number; b: number } | null;
  const meets = (a: B, b: B) => !!a && !!b && a.x < b.r && b.x < a.r && a.y < b.b && b.y < a.b;
  /** The ONE audio seek surface, visible, in the canvas, clear of the rest. */
  function expectOneSurface(g: Awaited<ReturnType<typeof audioGeometry>>, where: string, surface: 'waveform' | 'rail') {
    expect(g.genericRail, `${where}: a second (generic) seek rail is drawn for audio`).toBeNull();
    expect(g.sliders, `${where}: seek sliders`).toEqual(['audio-seek']);
    expect(g.surface, `${where}: surface`).toBe(surface);
    expect(g.seek!.h, `${where}: seek surface too short`).toBeGreaterThanOrEqual(24);
    expect(g.seek!.x).toBeGreaterThanOrEqual(g.body!.x);
    expect(g.seek!.r).toBeLessThanOrEqual(g.body!.r);
    expect(meets(g.strip, g.transport), `${where}: strip over the transport`).toBe(false);
    expect(meets(g.strip, g.title), `${where}: strip over the title`).toBe(false);
    expect(meets(g.strip, g.cover), `${where}: strip over the cover`).toBe(false);
  }
  async function clickAt(page: Page, el: import('@playwright/test').Locator, ratio: number, tap = false) {
    const b = (await el.boundingBox())!;
    const pos = { x: Math.max(1, Math.min(b.width - 1, b.width * ratio)), y: b.height / 2 };
    if (tap) await el.tap({ position: pos });
    else await el.click({ position: pos });
  }

  for (const vp of [
    { w: 390, h: 844, touch: true, details: false, label: 'phone portrait' },
    { w: 568, h: 320, touch: true, details: false, label: 'short landscape' },
    { w: 1440, h: 900, touch: false, details: false, label: 'desktop, Details closed' },
    { w: 1440, h: 900, touch: false, details: true, label: 'desktop, Details open' },
  ]) {
    test(`${vp.label} ${vp.w}x${vp.h}: one audio seek surface (the decoded waveform), clear of title and transport`, async ({ browser }) => {
      test.setTimeout(90_000);
      const ctx = await ctxAt(browser, vp.w, vp.h, vp.touch);
      try {
        const page = await ctx.newPage();
        const { dialog, stats } = await openAudio(page);
        // First, before anything waits on the new surface: how many seek
        // sliders does audio get? (The old source drew two.)
        await page.evaluate(() => new Promise((r) => setTimeout(r, 1000)));
        const first = await dialog.evaluate((d) => Array.from(d.querySelectorAll('[role="slider"]')).map((el) => {
          const r = el.getBoundingClientRect();
          return { id: el.getAttribute('data-testid') || el.getAttribute('aria-label'), w: Math.round(r.width), h: Math.round(r.height) };
        }));
        console.log('AUDIO-SLIDERS', `${vp.w}x${vp.h}`, vp.label, JSON.stringify(first));
        expect(first.map((x) => x.id), `${vp.label}: audio must have exactly one seek slider`).toEqual(['audio-seek']);
        const seek = dialog.getByTestId('audio-seek');
        await expect(seek).toHaveAttribute('data-surface', 'waveform', { timeout: 10_000 });
        if (!vp.touch) {
          // The Details pane remembers its state; drive it to the one this
          // case wants (desktop: the pane toggle, expanded = shown).
          const toggle = dialog.getByRole('button', { name: /^(Show|Hide) panel \(I\)/ });
          const want = vp.details ? 'true' : 'false';
          if ((await toggle.getAttribute('aria-expanded', { timeout: 10_000 })) !== want) await toggle.click({ timeout: 10_000 });
          await expect(toggle).toHaveAttribute('aria-expanded', want);
          await page.evaluate(() => new Promise((r) => setTimeout(r, 400))); // the pane's width transition
        }
        const g = await audioGeometry(dialog);
        console.log('AUDIO-GEOMETRY', `${vp.w}x${vp.h}`, vp.label, JSON.stringify(g));
        expectOneSurface(g, vp.label, 'waveform');
        expect(Math.abs(g.seek!.w - g.body!.w), 'the seek surface does not span the audio canvas').toBeLessThanOrEqual(2);
        expect(stats.wave, 'the waveform was requested more than once').toBe(1);
      } finally {
        await closeOwnedContext(ctx);
      }
    });
  }

  test('click, drag, tap-free keyboard: the shared position moves, paused stays paused, no duplicate seeks, the canvas does not take the press', async ({ browser }) => {
    test.setTimeout(90_000);
    const ctx = await ctxAt(browser, 1440, 900, false);
    try {
      const page = await ctx.newPage();
      const { dialog, media } = await openAudio(page);
      const seek = dialog.getByTestId('audio-seek');
      await expect(seek).toHaveAttribute('data-surface', 'waveform', { timeout: 10_000 });
      const dur = await media.evaluate((m) => (m as HTMLMediaElement).duration);
      await media.evaluate((m) => {
        const w = window as unknown as { __aaSeeks: number };
        w.__aaSeeks = 0;
        m.addEventListener('seeking', () => (w.__aaSeeks += 1));
      });
      // Click: one seek, paused kept, agrees with the clock and the slider.
      await clickAt(page, seek, 0.5);
      await expect.poll(() => cur(media)).toBeCloseTo(dur * 0.5, 0);
      expect(await paused(media), 'a click started playback').toBe(true);
      const now1 = await cur(media);
      await expect.poll(async () => Number(await seek.getAttribute('aria-valuenow'))).toBeCloseTo(Math.round(now1 * 1000) / 1000, 2);
      const clock = ((await dialog.getByTestId('viewer-transport-time').textContent()) ?? '').trim();
      console.log('AUDIO-CLICK', JSON.stringify({ dur, now1, clock, valuenow: await seek.getAttribute('aria-valuenow'), valuemax: await seek.getAttribute('aria-valuemax'), valuetext: await seek.getAttribute('aria-valuetext') }));
      expect(Number(await seek.getAttribute('aria-valuemax'))).toBeCloseTo(dur, 2);
      expect(await page.evaluate(() => (window as unknown as { __aaSeeks: number }).__aaSeeks), 'a click sought more than once').toBe(1);
      // Drag 20% → 60%: follows, ends exactly, at most one seek per step.
      const b = (await seek.boundingBox())!;
      await page.evaluate(() => ((window as unknown as { __aaSeeks: number }).__aaSeeks = 0));
      await page.mouse.move(b.x + b.width * 0.2, b.y + b.height / 2);
      await page.mouse.down();
      await page.mouse.move(b.x + b.width * 0.4, b.y + b.height / 2, { steps: 4 });
      await page.mouse.move(b.x + b.width * 0.6, b.y + b.height / 2, { steps: 4 });
      await page.mouse.up();
      await expect.poll(() => cur(media)).toBeCloseTo(dur * 0.6, 0);
      const seeks = await page.evaluate(() => (window as unknown as { __aaSeeks: number }).__aaSeeks);
      console.log('AUDIO-DRAG', JSON.stringify({ seeks, at: await cur(media) }));
      expect(seeks, 'duplicate seeks during the drag').toBeLessThanOrEqual(10);
      expect(seeks).toBeGreaterThanOrEqual(2);
      expect(await paused(media), 'the drag or the canvas started playback').toBe(true);
      // Keyboard: End / Home on the focused slider; arrows keep the shell's step.
      await seek.focus();
      await page.keyboard.press('End');
      await expect.poll(() => cur(media)).toBeCloseTo(dur, 1);
      await page.keyboard.press('Home');
      await expect.poll(() => cur(media)).toBeCloseTo(0, 2);
      await page.keyboard.press('ArrowRight');
      await expect.poll(() => cur(media)).toBeCloseTo(0.001, 3);
      expect(await paused(media)).toBe(true);
    } finally {
      await closeOwnedContext(ctx);
    }
  });

  test('touch: a tap seeks the shared position and keeps paused (phone portrait)', async ({ browser }) => {
    test.setTimeout(90_000);
    const ctx = await ctxAt(browser, 390, 844, true);
    try {
      const page = await ctx.newPage();
      const { dialog, media } = await openAudio(page);
      const seek = dialog.getByTestId('audio-seek');
      await expect(seek).toHaveAttribute('data-surface', 'waveform', { timeout: 10_000 });
      const dur = await media.evaluate((m) => (m as HTMLMediaElement).duration);
      await clickAt(page, seek, 0.25, true);
      await expect.poll(() => cur(media)).toBeCloseTo(dur * 0.25, 0);
      expect(await paused(media)).toBe(true);
      console.log('AUDIO-TAP', JSON.stringify({ dur, at: await cur(media) }));
    } finally {
      await closeOwnedContext(ctx);
    }
  });

  test('loop and zoom: shift+drag marks the loop; zoom controls are visible, the waveform stays put, reset restores it', async ({ browser }) => {
    test.setTimeout(90_000);
    const ctx = await ctxAt(browser, 1440, 900, false);
    try {
      const page = await ctx.newPage();
      const { dialog, media } = await openAudio(page);
      const seek = dialog.getByTestId('audio-seek');
      await expect(seek).toHaveAttribute('data-surface', 'waveform', { timeout: 10_000 });
      const dur = await media.evaluate((m) => (m as HTMLMediaElement).duration);
      const b = (await seek.boundingBox())!;
      const before = await cur(media);
      await page.keyboard.down('Shift');
      await page.mouse.move(b.x + b.width * 0.3, b.y + b.height / 2);
      await page.mouse.down();
      await page.mouse.move(b.x + b.width * 0.5, b.y + b.height / 2, { steps: 5 });
      await page.mouse.up();
      await page.keyboard.up('Shift');
      await expect(dialog.getByTestId('audio-loop-band')).toBeVisible();
      expect(await cur(media), 'shift+drag sought').toBeCloseTo(before, 2);
      const loopIn = await dialog.getByTestId('viewer-loop-in').textContent();
      const loopOut = await dialog.getByTestId('viewer-loop-out').textContent();
      const sec = (s: string | null) => {
        const m = (s ?? '').match(/(\d+):(\d{2})\.(\d{3})/);
        return m ? +m[1] * 60 + +m[2] + +m[3] / 1000 : NaN;
      };
      console.log('AUDIO-LOOP', JSON.stringify({ dur, loopIn, loopOut }));
      expect(sec(loopIn)).toBeCloseTo(dur * 0.3, 0);
      expect(sec(loopOut)).toBeCloseTo(dur * 0.5, 0);
      // Zoom: visible controls; the slider keeps its place and height.
      await expect(dialog.getByTestId('audio-zoom-in')).toBeVisible();
      await expect(dialog.getByTestId('audio-zoom-reset')).toBeDisabled();
      const s0 = (await seek.boundingBox())!;
      const view0 = (await dialog.getByTestId('audio-strip').boundingBox())!;
      await dialog.getByTestId('audio-zoom-in').click();
      await expect(dialog.getByTestId('audio-zoom-level')).toHaveText('1.5×');
      const s1 = (await seek.boundingBox())!;
      console.log('AUDIO-ZOOM', JSON.stringify({ before: s0, after: s1, strip: view0 }));
      expect(Math.round(s1.width)).toBeGreaterThan(Math.round(s0.width * 1.4));
      expect(Math.round(s1.y), 'zoom pushed the waveform').toBe(Math.round(s0.y));
      expect(Math.round(s1.height)).toBe(Math.round(s0.height));
      await expect(dialog.getByTestId('audio-zoom-reset')).toBeEnabled();
      await dialog.getByTestId('audio-zoom-reset').click();
      await expect(dialog.getByTestId('audio-zoom-level')).toHaveText('1.0×');
      expect(Math.round((await seek.boundingBox())!.width)).toBe(Math.round(s0.width));
      // Clearing the loop through the shell clears the band too.
      await page.keyboard.press('Backspace');
      await expect(dialog.getByTestId('audio-loop-band')).toHaveCount(0);
    } finally {
      await closeOwnedContext(ctx);
    }
  });

  for (const mode of ['404', 'garbage'] as const) {
    test(`fallback: a ${mode === '404' ? 'missing' : 'undecodable'} waveform derivative gives a visible plain rail that still seeks`, async ({ browser }) => {
      test.setTimeout(90_000);
      const ctx = await ctxAt(browser, 1440, 900, false);
      try {
        const page = await ctx.newPage();
        const { dialog, media, stats } = await openAudio(page, { wave: mode });
        // Before waiting on the new surface: is there any plain rail to see?
        await page.evaluate(() => new Promise((r) => setTimeout(r, 1000)));
        const visibleRail = await dialog.evaluate((d) => {
          const el = d.querySelector('[data-testid="audio-rail-track"]');
          const r = el?.getBoundingClientRect();
          return { railElement: !!el, w: r ? Math.round(r.width) : 0, h: r ? Math.round(r.height) : 0,
            sliders: Array.from(d.querySelectorAll('[role="slider"]')).map((x) => x.getAttribute('data-testid') || x.getAttribute('aria-label')) };
        });
        console.log('AUDIO-FALLBACK-FIRST', mode, JSON.stringify(visibleRail));
        expect(visibleRail.railElement, `waveform ${mode}: no visible plain rail; the control is left empty`).toBe(true);
        const seek = dialog.getByTestId('audio-seek');
        await expect(seek).toHaveAttribute('data-surface', 'rail', { timeout: 10_000 });
        await page.evaluate(() => new Promise((r) => setTimeout(r, 300)));
        await expect(dialog.getByTestId('audio-rail-track')).toBeVisible();
        const g = await audioGeometry(dialog);
        console.log('AUDIO-FALLBACK', mode, JSON.stringify({ surface: g.surface, seek: g.seek, waveRequests: stats.wave }));
        expectOneSurface(g, `fallback ${mode}`, 'rail');
        const dur = await media.evaluate((m) => (m as HTMLMediaElement).duration);
        await clickAt(page, seek, 0.75);
        await expect.poll(() => cur(media)).toBeCloseTo(dur * 0.75, 0);
        expect(await paused(media)).toBe(true);
        expect(stats.wave).toBe(1);
      } finally {
        await closeOwnedContext(ctx);
      }
    });
  }

  test('waveform arriving late: the rail becomes the waveform in place, focus and playback unchanged', async ({ browser }) => {
    test.setTimeout(90_000);
    const ctx = await ctxAt(browser, 1440, 900, false);
    const held = { release: () => {} };
    try {
      const page = await ctx.newPage();
      const { dialog, media, stats } = await openAudio(page, { wave: 'hold', held });
      const seek = dialog.getByTestId('audio-seek');
      await expect(seek).toHaveAttribute('data-surface', 'rail');
      await seek.focus();
      await media.evaluate((m) => {
        const w = window as unknown as { __aaReset: string[] };
        w.__aaReset = [];
        (m as unknown as { __aaTag: string }).__aaTag = 'one';
        for (const ev of ['emptied', 'loadstart', 'abort', 'play']) m.addEventListener(ev, () => w.__aaReset.push(ev));
      });
      await media.evaluate((m) => ((m as HTMLMediaElement).currentTime = 2));
      await expect.poll(() => cur(media)).toBeCloseTo(2, 2);
      stats.release();
      await expect(seek).toHaveAttribute('data-surface', 'waveform', { timeout: 10_000 });
      const after = await page.evaluate(() => ({
        focused: document.activeElement?.getAttribute('data-testid'),
        reset: (window as unknown as { __aaReset: string[] }).__aaReset,
        same: (document.querySelector('[data-testid="asset-playlist"] audio') as unknown as { __aaTag?: string })?.__aaTag === 'one',
      }));
      console.log('AUDIO-SWAP', JSON.stringify({ ...after, at: await cur(media), waveRequests: stats.wave }));
      expect(after).toEqual({ focused: 'audio-seek', reset: [], same: true });
      expect(await cur(media)).toBeCloseTo(2, 2);
      expect(await paused(media)).toBe(true);
      expect(stats.wave).toBe(1);
    } finally {
      held.release(); // the held waveform must not outlive the case
      await closeOwnedContext(ctx);
    }
  });

  test('cover and no cover: the cover sits with the title above the strip; without one the title stands alone', async ({ browser }) => {
    test.setTimeout(90_000);
    const ctx = await ctxAt(browser, 1440, 900, false);
    try {
      let page = await ctx.newPage();
      let open = await openAudio(page, { cover: pngOf(64, 64, [180, 90, 40]), tags: { title: 'Lantern test tone', artist: 'Harbor test' } });
      await expect(open.dialog.getByTestId('audio-cover')).toBeVisible();
      await expect(open.dialog.getByTestId('audio-title')).toContainText('Lantern test tone');
      await expect(open.dialog.getByTestId('audio-title')).toContainText('Harbor test');
      let g = await audioGeometry(open.dialog);
      console.log('AUDIO-COVER with', JSON.stringify({ cover: g.cover, title: g.title, strip: g.strip }));
      expectOneSurface(g, 'with cover', 'waveform');
      expect(meets(g.cover, g.title), 'cover over the title').toBe(false);
      expect(Math.abs((g.cover!.y + g.cover!.b) / 2 - (g.title!.y + g.title!.b) / 2), 'cover and title are not laid out together').toBeLessThanOrEqual(g.cover!.b - g.cover!.y);
      await closeOwnedPage(page);
      page = await ctx.newPage();
      open = await openAudio(page);
      await expect(open.dialog.getByTestId('audio-seek')).toHaveAttribute('data-surface', 'waveform', { timeout: 10_000 });
      await expect(open.dialog.getByTestId('audio-cover')).toHaveCount(0);
      g = await audioGeometry(open.dialog);
      console.log('AUDIO-COVER without', JSON.stringify({ title: g.title, strip: g.strip }));
      expectOneSurface(g, 'without cover', 'waveform');
    } finally {
      await closeOwnedContext(ctx);
    }
  });

  test('synthetic WAV playback: the surface reads its duration and seeks it (format check, browser-local)', async ({ browser }) => {
    test.setTimeout(90_000);
    const ctx = await ctxAt(browser, 1440, 900, false);
    try {
      const page = await ctx.newPage();
      const { dialog, media } = await openAudio(page, { file: { body: wavOf(3), seconds: 3 }, wave: '404' });
      const dur = await media.evaluate((m) => (m as HTMLMediaElement).duration);
      expect(dur).toBeCloseTo(3, 1);
      const seek = dialog.getByTestId('audio-seek');
      await expect(seek).toHaveAttribute('data-surface', 'rail', { timeout: 10_000 });
      await expect.poll(async () => Number(await seek.getAttribute('aria-valuemax'))).toBeCloseTo(3, 1);
      await clickAt(page, seek, 0.5);
      await expect.poll(() => cur(media)).toBeCloseTo(1.5, 0);
      console.log('AUDIO-FORMAT wav', JSON.stringify({ dur, at: await cur(media) }));
    } finally {
      await closeOwnedContext(ctx);
    }
  });

  test('unknown duration: an inert progress bar, no seek to zero; a valid duration makes it a slider', async ({ browser }) => {
    test.setTimeout(90_000);
    const ctx = await ctxAt(browser, 1440, 900, false);
    try {
      const page = await ctx.newPage();
      await page.addInitScript(() => {
        const desc = Object.getOwnPropertyDescriptor(HTMLMediaElement.prototype, 'duration')!;
        (window as unknown as { __aaDurationUnknown: boolean }).__aaDurationUnknown = true;
        Object.defineProperty(HTMLMediaElement.prototype, 'duration', {
          configurable: true,
          get() {
            return (window as unknown as { __aaDurationUnknown: boolean }).__aaDurationUnknown ? Infinity : desc.get!.call(this);
          },
        });
      });
      const { dialog, media } = await openAudio(page);
      const seek = dialog.getByTestId('audio-seek');
      await media.evaluate((m) => ((m as HTMLMediaElement).currentTime = 1.5));
      await expect.poll(() => cur(media)).toBeCloseTo(1.5, 2);
      await expect(seek).toHaveAttribute('role', 'progressbar');
      await expect(seek).toHaveAttribute('aria-disabled', 'true');
      expect(await seek.getAttribute('aria-valuemax')).toBeNull();
      await clickAt(page, seek, 0.75);
      await page.evaluate(() => new Promise((r) => requestAnimationFrame(() => requestAnimationFrame(r))));
      expect(await cur(media), 'a press sought with no range').toBeCloseTo(1.5, 2);
      await media.evaluate((m) => {
        (window as unknown as { __aaDurationUnknown: boolean }).__aaDurationUnknown = false;
        m.dispatchEvent(new Event('durationchange'));
      });
      await expect(seek).toHaveAttribute('role', 'slider');
      const dur = await media.evaluate((m) => (m as HTMLMediaElement).duration);
      await clickAt(page, seek, 0.5);
      await expect.poll(() => cur(media)).toBeCloseTo(dur / 2, 0);
    } finally {
      await closeOwnedContext(ctx);
    }
  });

  test('same asset id, replacement file: one waveform read per file, a late old read never paints the new file', async ({ browser }) => {
    test.setTimeout(120_000);
    const ctx = await ctxAt(browser, 1440, 900, false);
    let release = () => {};
    const held = new Promise<void>((r) => (release = r));
    try {
      const page = await ctx.newPage();
      const ranked = await rankAudioPosts(page);
      const pick = ranked[0];
      // Another SEEDED post to navigate to, by the same ranking (the newest
      // posts can be other specs' fixtures, created and deleted meanwhile).
      const other = ranked.find((r) => r.postId !== pick.postId)?.postId;
      expect(other, 'a second readable audio post to navigate to').toBeTruthy();
      // The same seekable fixture file serves both "files" of this asset.
      await serveAudioFixture(page, pick.assetId, wavOf(AUDIO_FX_SECONDS), AUDIO_FX_SECONDS);
      let memberA: Record<string, unknown> | null = null;
      await page.route((u) => u.pathname === `/api/v1/posts/${pick.postId}`, async (route) => {
        if (route.request().method() !== 'GET') return route.continue();
        const r = await route.fetch();
        const body = (await r.json()) as { cover_asset_id?: string; members?: Array<Record<string, unknown> & { asset_id: string; asset?: Record<string, unknown> }> };
        body.cover_asset_id = pick.assetId;
        memberA = (body.members ?? []).find((m) => m.asset_id === pick.assetId) ?? null;
        if (memberA?.asset) asFixtureAudio(memberA.asset as Record<string, unknown>, AUDIO_FX_SECONDS);
        await route.fulfill({ response: r, json: body });
      });
      await page.route((u) => u.pathname === `/api/v1/posts/${other}`, async (route) => {
        if (route.request().method() !== 'GET') return route.continue();
        const r = await route.fetch();
        const body = (await r.json()) as Record<string, unknown>;
        const m = JSON.parse(JSON.stringify(memberA)) as { asset: Record<string, unknown> };
        m.asset.file_hash = 'ab'.repeat(32);
        body.members = [{ ...m, sort_order: 0 }];
        body.cover_asset_id = pick.assetId;
        await route.fulfill({ response: r, json: body });
      });
      let reads = 0;
      // Distinguishable waveforms: the first file's is 320 px wide, the
      // replacement's 480 px.
      const FIRST_WAVE = pngOf(320, 48, [255, 255, 255]);
      await page.route((u) => u.pathname === `/api/v1/assets/${pick.assetId}/variants/screen`, async (route) => {
        reads++;
        const body = reads === 1 ? FIRST_WAVE : WAVE_PNG;
        if (reads === 1) await held; // the first file's read lands late
        try { await route.fulfill({ status: 200, contentType: 'image/png', body }); } catch { /* cancelled by the page */ }
      });
      // The first file's one uploaded-subtitle lookup (the media body's
      // GET of this asset while its tracks are unknown), answered through
      // the fixture's patched detail route. It must finish before the
      // post changes: the new file identity cancels it in the page, and a
      // read cancelled while its patch is still answering cannot be
      // fulfilled. The old waveform stays held across the navigation.
      const firstDetail = page.waitForResponse(
        (r) => r.request().method() === 'GET' && new URL(r.url()).pathname === `/api/v1/assets/${pick.assetId}`,
      );
      await page.goto(`/?post=${pick.postId}`);
      const dialog = page.getByTestId('asset-playlist');
      await expect(dialog).toHaveAttribute('open', '');
      const seek = dialog.getByTestId('audio-seek');
      await expect(seek).toHaveAttribute('data-surface', 'rail');
      await expect.poll(() => reads).toBe(1);
      expect((await firstDetail).status(), 'the first file\'s detail lookup').toBe(200);
      await dialog.locator('audio').first().evaluate((m) => ((m as unknown as { __aaTag: string }).__aaTag = 'one'));
      await page.evaluate((href) => {
        const a = document.createElement('a');
        a.href = href;
        a.id = 'aa-test-nav';
        a.textContent = 'nav';
        a.style.cssText = 'position:fixed;left:0;top:0;z-index:2147483647';
        document.body.appendChild(a);
      }, `/?post=${other}`);
      await page.locator('#aa-test-nav').click();
      await expect.poll(() => new URL(page.url()).searchParams.get('post')).toBe(other);
      await expect.poll(() => reads, 'the replacement file\'s waveform was not read').toBe(2);
      await expect(seek).toHaveAttribute('data-surface', 'waveform', { timeout: 10_000 });
      const maskOf = () => seek.evaluate((el) => {
        const layer = el.querySelector('div') as HTMLElement | null;
        return layer ? (layer.style.maskImage || layer.style.webkitMaskImage || '') : '';
      });
      // Which response a mask shows: the decoded width of its image.
      const maskWidth = (mask: string) => page.evaluate(async (m) => {
        const url = m.match(/url\("?([^")]+)"?\)/)?.[1];
        if (!url) return 0;
        const img = new Image();
        img.src = url;
        await img.decode();
        return img.naturalWidth;
      }, mask);
      const mask1 = await maskOf();
      expect(await maskWidth(mask1), 'the confirmed waveform is the replacement file\'s').toBe(480);
      release();
      await page.evaluate(() => new Promise((r) => setTimeout(r, 600)));
      const mask2 = await maskOf();
      const same = await dialog.locator('audio').first().evaluate((m) => (m as unknown as { __aaTag?: string }).__aaTag === 'one');
      console.log('AUDIO-IDENTITY', JSON.stringify({ pick, other, reads, mask1, mask2, same, width2: await maskWidth(mask2) }));
      expect(mask2, 'a late read for the old file replaced the waveform').toBe(mask1);
      expect(await maskWidth(mask2), 'the late first-file waveform is shown').toBe(480);
      expect(reads).toBe(2);
      expect(same, 'the audio element was remounted').toBe(true);
    } finally {
      release(); // the first file's held read must not outlive the case
      await closeOwnedContext(ctx);
    }
  });

  test('video is unchanged: its shared rail stays, no audio strip', async ({ browser }) => {
    test.setTimeout(90_000);
    const ctx = await ctxAt(browser, 1440, 900, false);
    try {
      const page = await ctx.newPage();
      const res = await page.request.get('/api/v1/posts?kind=video&limit=50');
      const posts = ((await res.json()).items ?? []) as Array<{ id: string; members?: AM[] }>;
      const p = posts.find((x) => (x.members ?? []).some((m) => !m.restricted && /^(mp4|webm|mov|mkv|m4v)$/i.test(m.asset?.file_extension ?? '')))!;
      const m = p.members!.find((x) => !x.restricted && /^(mp4|webm|mov|mkv|m4v)$/i.test(x.asset?.file_extension ?? ''))!;
      await page.route((u) => u.pathname === `/api/v1/posts/${p.id}`, async (route) => {
        if (route.request().method() !== 'GET') return route.continue();
        const r = await route.fetch();
        const body = (await r.json()) as { cover_asset_id?: string };
        body.cover_asset_id = m.asset_id;
        await route.fulfill({ response: r, json: body });
      });
      await page.goto(`/?post=${p.id}`);
      const dialog = page.getByTestId('asset-playlist');
      await expect(dialog.getByTestId('viewer-scrubber')).toHaveAttribute('role', 'slider', { timeout: 30_000 });
      await expect(dialog.getByTestId('audio-strip')).toHaveCount(0);
    } finally {
      await closeOwnedContext(ctx);
    }
  });
});

// #1835: Krita / OpenRaster open on their saved canvas, the largest
// configured CONTAIN rung, never the original. These cases are FRONTEND
// coverage by response intercept: a real seeded image member (whose real
// ladder exists) is presented as a `.kra` / `.ora` with a controlled file
// hash and flags, and `/previews` is replaced where a case needs another
// ladder. The proof against the actual Go worker on real Krita / MyPaint
// files is separate (the handoff evidence), not these tests.
test.describe('UI-15 #1835 layered image canvas', () => {
  type IM = { asset_id: string; restricted?: boolean; asset?: Record<string, unknown> & { id: string; file_extension?: string; file_hash?: string; preview_available?: boolean; ladder_available?: boolean } };
  const ctxAt = (browser: import('@playwright/test').Browser, w: number, h: number, touch: boolean) =>
    browser.newContext({ storageState: ADMIN_STATE_PATH, viewport: { width: w, height: h }, hasTouch: touch, isMobile: touch });
  const H1 = 'c1'.repeat(32);
  const H2 = 'c2'.repeat(32);
  async function pickImage(page: Page) {
    const res = await page.request.get('/api/v1/posts?limit=50');
    const posts = ((await res.json()).items ?? []) as Array<{ id: string; members?: IM[] }>;
    for (const p of posts) {
      const m = (p.members ?? []).find((x) => !x.restricted && x.asset?.ladder_available === true && /^(png|jpe?g|webp)$/i.test(x.asset.file_extension ?? ''));
      if (m && (p.members ?? []).length >= 2) return { postId: p.id, assetId: m.asset_id, memberCount: p.members!.length };
    }
    throw new Error('no seeded image member with a full ladder in a multi-member post');
  }
  type Present = { ext?: string; hash?: string; ladder?: boolean; preview?: boolean; status?: string; withholdOther?: boolean };
  /** Present the member as a layered file in the post response (and in its
   *  own GET for the standalone route); record every original and variant
   *  request for it. */
  async function presentLayered(page: Page, pick: { postId: string; assetId: string }, p: Present) {
    const reqs: string[] = [];
    page.on('request', (r) => {
      const u = new URL(r.url());
      if (u.pathname.startsWith(`/api/v1/assets/${pick.assetId}/file`) || u.pathname.startsWith(`/api/v1/assets/${pick.assetId}/variants/`)) reqs.push(u.pathname + u.search);
    });
    const patch = (a: Record<string, unknown>) => {
      a.file_extension = p.ext ?? 'kra';
      a.file_hash = p.hash ?? H1;
      if (p.ladder !== undefined) a.ladder_available = p.ladder;
      if (p.preview !== undefined) a.preview_available = p.preview;
      if (p.status !== undefined) a.processing_status = p.status;
    };
    let withheld = '';
    await page.route((u) => u.pathname === `/api/v1/posts/${pick.postId}`, async (route) => {
      if (route.request().method() !== 'GET') return route.continue();
      const r = await route.fetch();
      const body = (await r.json()) as { cover_asset_id?: string; members?: IM[] };
      body.cover_asset_id = pick.assetId;
      for (const m of body.members ?? []) {
        if (m.asset_id === pick.assetId && m.asset) patch(m.asset);
        else if (p.withholdOther && !withheld && m.asset) {
          withheld = m.asset_id;
          m.restricted = true;
          delete m.asset;
        }
      }
      await route.fulfill({ response: r, json: body });
    });
    await page.route((u) => u.pathname === `/api/v1/assets/${pick.assetId}`, async (route) => {
      if (route.request().method() !== 'GET') return route.continue();
      const r = await route.fetch();
      const body = (await r.json()) as Record<string, unknown>;
      patch(body);
      await route.fulfill({ response: r, json: body });
    });
    return { reqs, withheld: () => withheld };
  }
  /** Replace `/previews` with a controlled ladder; renamed rungs are served
   *  from the member's real `hires` bytes. */
  async function ladderConfig(page: Page, assetId: string, variants: Array<{ key: string; fit: 'cover' | 'contain'; max_dim: number }>, delayMs = 0) {
    let release = () => {};
    const held = delayMs > 0 ? new Promise<void>((r) => (release = r)) : Promise.resolve();
    await page.route((u) => u.pathname === '/api/v1/previews', async (route) => {
      await held;
      await route.fulfill({ json: { variants: variants.map((v) => ({ ...v, format: 'webp', quality: 82, skip_upscale: true })) } });
    });
    for (const v of variants) {
      if (['col', 'preview', 'screen', 'hires'].includes(v.key)) continue;
      await page.route((u) => u.pathname === `/api/v1/assets/${assetId}/variants/${v.key}`, async (route) => {
        const real = await page.request.get(`/api/v1/assets/${assetId}/variants/hires`);
        await route.fulfill({ status: 200, contentType: 'image/webp', body: await real.body() });
      });
    }
    return { release };
  }
  const canvasOf = (page: Page) => page.getByTestId('asset-playlist').getByTestId('layered-canvas');
  async function openPost(page: Page, postId: string) {
    await page.goto(`/?post=${postId}`);
    const dialog = page.getByTestId('asset-playlist');
    await expect(dialog).toHaveAttribute('open', '');
    return dialog;
  }
  const noOriginal = (reqs: string[]) => reqs.filter((r) => r.includes('/file'));
  const canvasReqs = (reqs: string[]) => reqs.filter((r) => /\/variants\/[^/?]+\?v=/.test(r));

  test('default ladder: the canvas is the largest contain rung, versioned by the file hash; no original, no cropped col as canvas; no AI variation', async ({ browser }) => {
    test.setTimeout(90_000);
    const ctx = await ctxAt(browser, 1440, 900, false);
    try {
      const page = await ctx.newPage();
      const pick = await pickImage(page);
      const { reqs } = await presentLayered(page, pick, { ext: 'kra', ladder: true });
      const dialog = await openPost(page, pick.postId);
      const canvas = canvasOf(page);
      await expect(canvas).toBeVisible({ timeout: 15_000 });
      await expect.poll(() => canvas.evaluate((i) => (i as HTMLImageElement).naturalWidth)).toBeGreaterThan(0);
      const src = await canvas.getAttribute('src');
      const geo = await canvas.evaluate((i) => {
        const r = i.getBoundingClientRect();
        return { w: Math.round(r.width), h: Math.round(r.height), nw: (i as HTMLImageElement).naturalWidth, nh: (i as HTMLImageElement).naturalHeight };
      });
      console.log('LAYERED-CANVAS default', JSON.stringify({ src, geo, reqs }));
      expect(src).toBe(`/api/v1/assets/${pick.assetId}/variants/hires?v=${H1}`);
      expect(noOriginal(reqs), 'the original was requested').toEqual([]);
      expect(canvasReqs(reqs)).toEqual([`/api/v1/assets/${pick.assetId}/variants/hires?v=${H1}`]);
      await expect(dialog.getByTestId('preview-state')).toHaveCount(0);
      // Canvas zoom still works on it.
      await dialog.getByTestId('viewer-more-trigger').click();
      await expect(dialog.getByTestId('viewer-more-panel').getByTestId('viewer-zoom-2')).toBeVisible();
      await expect(dialog.getByTestId('viewer-more-panel').getByText('Generate variation')).toHaveCount(0);
      await dialog.getByTestId('viewer-more-panel').getByTestId('viewer-zoom-2').click();
      await expect(dialog.getByTestId('viewer-hud')).toHaveText(/200%/);
    } finally {
      await closeOwnedContext(ctx);
    }
  });

  test('renamed contain keys and no col: the largest configured contain rung is used; a cover-only ladder shows unavailable without probing', async ({ browser }) => {
    test.setTimeout(90_000);
    const ctx = await ctxAt(browser, 1440, 900, false);
    try {
      let page = await ctx.newPage();
      let pick = await pickImage(page);
      await ladderConfig(page, pick.assetId, [
        { key: 'canvas-small', fit: 'contain', max_dim: 512 },
        { key: 'canvas-large', fit: 'contain', max_dim: 2400 },
      ]);
      let p = await presentLayered(page, pick, { ext: 'ora', ladder: true });
      await openPost(page, pick.postId);
      const canvas = canvasOf(page);
      await expect(canvas).toBeVisible({ timeout: 15_000 });
      await expect.poll(() => canvas.evaluate((i) => (i as HTMLImageElement).naturalWidth)).toBeGreaterThan(0);
      console.log('LAYERED-CANVAS renamed', JSON.stringify({ src: await canvas.getAttribute('src'), reqs: p.reqs }));
      expect(await canvas.getAttribute('src')).toBe(`/api/v1/assets/${pick.assetId}/variants/canvas-large?v=${H1}`);
      expect(p.reqs.filter((r) => r.includes('/variants/col') && r.includes('?v='))).toEqual([]);
      expect(noOriginal(p.reqs)).toEqual([]);
      await closeOwnedPage(page);
      // Cover-only ladder: nothing uncropped to show.
      page = await ctx.newPage();
      pick = await pickImage(page);
      await ladderConfig(page, pick.assetId, [{ key: 'col', fit: 'cover', max_dim: 320 }]);
      p = await presentLayered(page, pick, { ext: 'kra', ladder: true });
      const dialog = await openPost(page, pick.postId);
      await expect(dialog.getByTestId('preview-state')).toHaveAttribute('data-state', 'unavailable', { timeout: 15_000 });
      await expect(dialog.getByTestId('preview-state-download')).toHaveAttribute('href', `/api/v1/assets/${pick.assetId}/file`);
      await page.evaluate(() => new Promise((r) => setTimeout(r, 400)));
      console.log('LAYERED-CANVAS cover-only', JSON.stringify({ reqs: p.reqs }));
      expect(canvasReqs(p.reqs), 'a canvas URL was probed').toEqual([]);
      expect(noOriginal(p.reqs)).toEqual([]);
    } finally {
      await closeOwnedContext(ctx);
    }
  });

  test('states: pending shows preparing, failed or a partial ladder shows unavailable with the original download, and nothing flickers while the ladder config loads', async ({ browser }) => {
    test.setTimeout(120_000);
    const ctx = await ctxAt(browser, 1440, 900, false);
    let releaseLadder = () => {};
    try {
      for (const c of [
        { name: 'pending', present: { ladder: false, preview: false, status: 'pending' }, want: 'preparing' },
        { name: 'failed', present: { ladder: false, preview: false, status: 'failed' }, want: 'unavailable' },
        { name: 'partial ladder (col only)', present: { ladder: false, preview: true, status: 'ready' }, want: 'unavailable' },
      ] as const) {
        const page = await ctx.newPage();
        const pick = await pickImage(page);
        const p = await presentLayered(page, pick, { ext: 'kra', ...c.present });
        const dialog = await openPost(page, pick.postId);
        await expect(dialog.getByTestId('preview-state')).toHaveAttribute('data-state', c.want, { timeout: 15_000 });
        if (c.want === 'unavailable') {
          await expect(dialog.getByTestId('preview-state-download')).toBeVisible();
        }
        await page.evaluate(() => new Promise((r) => setTimeout(r, 400)));
        console.log('LAYERED-STATE', c.name, JSON.stringify({ reqs: p.reqs }));
        expect(canvasReqs(p.reqs), `${c.name}: a canvas URL was requested`).toEqual([]);
        expect(noOriginal(p.reqs), `${c.name}: the original was requested`).toEqual([]);
        await closeOwnedPage(page);
      }
      // Ladder config held: no terminal card while it loads, then the canvas.
      const page = await ctx.newPage();
      const pick = await pickImage(page);
      const { release } = await ladderConfig(page, pick.assetId, [
        { key: 'col', fit: 'cover', max_dim: 320 },
        { key: 'hires', fit: 'contain', max_dim: 4096 },
      ], 1);
      releaseLadder = release;
      await presentLayered(page, pick, { ext: 'kra', ladder: true });
      await page.addInitScript(() => {
        const w = window as unknown as { __aaStates: string[] };
        w.__aaStates = [];
        new MutationObserver(() => {
          for (const el of Array.from(document.querySelectorAll('[data-testid="preview-state"]'))) w.__aaStates.push(el.getAttribute('data-state') ?? '');
        }).observe(document, { subtree: true, childList: true, attributes: true });
      });
      const dialog = await openPost(page, pick.postId);
      await expect(dialog.getByTestId('image-view-waiting')).toBeVisible({ timeout: 15_000 });
      await page.evaluate(() => new Promise((r) => setTimeout(r, 500)));
      release();
      await expect(canvasOf(page)).toBeVisible({ timeout: 15_000 });
      const states = await page.evaluate(() => (window as unknown as { __aaStates: string[] }).__aaStates);
      console.log('LAYERED-WAITING', JSON.stringify({ states }));
      expect(states, 'a terminal card flashed while the ladder config loaded').toEqual([]);
    } finally {
      releaseLadder(); // the held ladder config must not outlive the case
      await closeOwnedContext(ctx);
    }
  });

  test('withheld member: plate only, no original, no variant and no download for it', async ({ browser }) => {
    test.setTimeout(90_000);
    const ctx = await ctxAt(browser, 1440, 900, false);
    try {
      const page = await ctx.newPage();
      const pick = await pickImage(page);
      const p = await presentLayered(page, pick, { ext: 'kra', ladder: true, withholdOther: true });
      const dialog = await openPost(page, pick.postId);
      await expect(canvasOf(page)).toBeVisible({ timeout: 15_000 });
      const withheld = p.withheld();
      expect(withheld).not.toBe('');
      const wreqs: string[] = [];
      page.on('request', (r) => {
        const u = new URL(r.url());
        if (u.pathname.startsWith(`/api/v1/assets/${withheld}/`)) wreqs.push(u.pathname + u.search);
      });
      // Walk to the withheld member.
      for (let i = 0; i < pick.memberCount && !(await dialog.getByTestId('preview-state-download').count()) && wreqs.length === 0; i++) {
        await page.keyboard.press('ArrowDown');
        const restrictedPlate = await page.evaluate((id) => !!document.querySelector(`[data-asset-id="${id}"]`), withheld);
        if (restrictedPlate) break;
      }
      await page.evaluate(() => new Promise((r) => setTimeout(r, 600)));
      // The Browse grid behind the modal still shows that post's card from
      // the unmodified feed, so its `col` may load; the VIEWER must never
      // ask for the withheld member's original or canvas, nor link it.
      const inDialog = await dialog.evaluate((d, id) => ({
        imgs: Array.from(d.querySelectorAll('img')).map((i) => i.getAttribute('src') ?? '').filter((s) => s.includes(id)),
        links: Array.from(d.querySelectorAll('a[href]')).map((a) => a.getAttribute('href') ?? '').filter((h) => h.includes(id)),
      }), withheld);
      console.log('LAYERED-WITHHELD', JSON.stringify({ withheld, wreqs, inDialog }));
      expect(wreqs.filter((r) => r.includes('/file') || /\/variants\/[^/?]+\?v=/.test(r)), 'the viewer requested the withheld member').toEqual([]);
      expect(inDialog, 'the viewer shows or links the withheld member').toEqual({ imgs: [], links: [] });
    } finally {
      await closeOwnedContext(ctx);
    }
  });

  test('same asset id, replacement file: the canvas URL and its load/error state follow the new file without a remount', async ({ browser }) => {
    test.setTimeout(120_000);
    const ctx = await ctxAt(browser, 1440, 900, false);
    try {
      const page = await ctx.newPage();
      const pick = await pickImage(page);
      const other = (((await (await page.request.get('/api/v1/posts?kind=image&limit=50')).json()).items ?? []) as Array<{ id: string }>)
        .map((p) => p.id).find((id) => id !== pick.postId)!;
      const { reqs } = await presentLayered(page, pick, { ext: 'kra', hash: H1, ladder: true });
      let memberA: Record<string, unknown> | null = null;
      await page.route((u) => u.pathname === `/api/v1/posts/${pick.postId}`, async (route) => {
        if (route.request().method() !== 'GET') return route.continue();
        const r = await route.fetch();
        const body = (await r.json()) as { cover_asset_id?: string; members?: Array<Record<string, unknown> & { asset_id: string; asset?: Record<string, unknown> }> };
        body.cover_asset_id = pick.assetId;
        for (const m of body.members ?? []) {
          if (m.asset_id === pick.assetId && m.asset) {
            Object.assign(m.asset, { file_extension: 'kra', file_hash: H1, ladder_available: true });
            memberA = m;
          }
        }
        await route.fulfill({ response: r, json: body });
      });
      await page.route((u) => u.pathname === `/api/v1/posts/${other}`, async (route) => {
        if (route.request().method() !== 'GET') return route.continue();
        const r = await route.fetch();
        const body = (await r.json()) as Record<string, unknown>;
        const m = JSON.parse(JSON.stringify(memberA)) as { asset: Record<string, unknown> };
        m.asset.file_hash = H2;
        body.members = [{ ...m, sort_order: 0 }];
        body.cover_asset_id = pick.assetId;
        await route.fulfill({ response: r, json: body });
      });
      // The replacement's canvas is BROKEN: a stale success must not stick.
      await page.route((u) => u.pathname === `/api/v1/assets/${pick.assetId}/variants/hires` && u.searchParams.get('v') === H2,
        (route) => route.fulfill({ status: 404, json: { error: 'not found' } }));
      const dialog = await openPost(page, pick.postId);
      const canvas = canvasOf(page);
      await expect(canvas).toBeVisible({ timeout: 15_000 });
      await expect.poll(() => canvas.evaluate((i) => (i as HTMLImageElement).naturalWidth)).toBeGreaterThan(0);
      await dialog.locator('div.absolute.inset-0').first().evaluate((el) => ((el as unknown as { __aaTag: string }).__aaTag = 'shell'));
      await page.evaluate((href) => {
        const a = document.createElement('a');
        a.href = href;
        a.id = 'aa-test-nav';
        a.textContent = 'nav';
        a.style.cssText = 'position:fixed;left:0;top:0;z-index:2147483647';
        document.body.appendChild(a);
      }, `/?post=${other}`);
      await page.locator('#aa-test-nav').click();
      await expect.poll(() => new URL(page.url()).searchParams.get('post')).toBe(other);
      await expect(dialog.getByTestId('preview-state')).toHaveAttribute('data-state', 'unavailable', { timeout: 15_000 });
      await expect(canvasOf(page)).toHaveCount(0);
      console.log('LAYERED-REPLACE', JSON.stringify({ reqs: canvasReqs(reqs) }));
      expect(canvasReqs(reqs)).toEqual([
        `/api/v1/assets/${pick.assetId}/variants/hires?v=${H1}`,
        `/api/v1/assets/${pick.assetId}/variants/hires?v=${H2}`,
      ]);
      expect(noOriginal(reqs)).toEqual([]);
    } finally {
      await closeOwnedContext(ctx);
    }
  });

  test('standalone /assets/{id}: the same canvas from the route read; phone portrait sizing and close', async ({ browser }) => {
    test.setTimeout(120_000);
    for (const vp of [{ w: 1440, h: 900, touch: false }, { w: 390, h: 844, touch: true }]) {
      const ctx = await ctxAt(browser, vp.w, vp.h, vp.touch);
      try {
        const page = await ctx.newPage();
        const pick = await pickImage(page);
        const { reqs } = await presentLayered(page, pick, { ext: 'ora', ladder: true });
        if (vp.touch) {
          // Phone: the post viewer, sized to the screen, then closed.
          const dialog = await openPost(page, pick.postId);
          const canvas = canvasOf(page);
          await expect(canvas).toBeVisible({ timeout: 15_000 });
          await expect.poll(() => canvas.evaluate((i) => (i as HTMLImageElement).naturalWidth)).toBeGreaterThan(0);
          const g = await canvas.evaluate((i) => {
            const r = i.getBoundingClientRect();
            return { x: r.left, y: r.top, r: r.right, b: r.bottom, vw: innerWidth, vh: innerHeight };
          });
          console.log('LAYERED-PHONE', JSON.stringify(g));
          expect(g.x).toBeGreaterThanOrEqual(0);
          expect(g.r).toBeLessThanOrEqual(g.vw + 0.5);
          expect(g.b).toBeLessThanOrEqual(g.vh + 0.5);
          await page.keyboard.press('Escape');
          await expect(dialog).not.toHaveAttribute('open', '', { timeout: 10_000 });
        } else {
          await page.goto(`/assets/${pick.assetId}`);
          const canvas = page.getByTestId('layered-canvas');
          await expect(canvas).toBeVisible({ timeout: 15_000 });
          await expect.poll(() => canvas.evaluate((i) => (i as HTMLImageElement).naturalWidth)).toBeGreaterThan(0);
          expect(await canvas.getAttribute('src')).toBe(`/api/v1/assets/${pick.assetId}/variants/hires?v=${H1}`);
        }
        console.log('LAYERED-STANDALONE/PHONE reqs', `${vp.w}x${vp.h}`, JSON.stringify(reqs));
        expect(noOriginal(reqs)).toEqual([]);
      } finally {
        await closeOwnedContext(ctx);
      }
    }
  });
});
