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

import { test, expect } from '../../helpers/test';
import { loginAsAdminViaUI } from '../../helpers/auth';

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
  test('#1828 at 390px the viewer header shows a readable title, does not overflow, and reaches More by keyboard', async ({
    page,
  }) => {
    await page.setViewportSize({ width: 390, height: 844 });
    const list = await page.request.get('/api/v1/posts?limit=20');
    expect(list.status()).toBe(200);
    const items = ((await list.json()).items ?? []) as Array<{
      id: string;
      title?: string;
      members?: Array<{ restricted?: boolean }>;
    }>;
    const titled = items.find(
      (p) =>
        (p.title ?? '').trim().length > 0 &&
        (p.members ?? []).length >= 3 &&
        (p.members ?? []).every((m) => !m.restricted),
    );
    expect(
      titled,
      'none of the newest 20 posts has a title and three or more openable members; seed the instance',
    ).toBeTruthy();
    const title = titled!.title!.trim();

    await page.goto(`/?post=${titled!.id}`);
    const dialog = page.getByTestId('asset-playlist');
    await expect(dialog).toHaveAttribute('open', '');
    const header = dialog.getByTestId('viewer-header');
    await expect(header).toBeVisible();

    const m = await header.evaluate((h) => {
      const t = h.querySelector('[data-testid="viewer-title"]') as HTMLElement | null;
      const primary = t?.firstElementChild as HTMLElement | null;
      return {
        scrollWidth: h.scrollWidth,
        clientWidth: h.clientWidth,
        right: h.getBoundingClientRect().right,
        titleWidth: t ? t.getBoundingClientRect().width : 0,
        primaryText: primary?.textContent?.trim() ?? '',
        primaryTitle: primary?.getAttribute('title') ?? '',
      };
    });
    expect(m.scrollWidth, 'the viewer header overflows horizontally').toBeLessThanOrEqual(
      m.clientWidth,
    );
    expect(m.right, 'the viewer header runs past the viewport').toBeLessThanOrEqual(390);
    expect(m.titleWidth, 'the title has no room to be read').toBeGreaterThanOrEqual(200);
    // The full title is in the DOM and in `title`, even when it
    // ellipsizes on screen.
    expect(m.primaryText).toBe(title);
    expect(m.primaryTitle).toBe(title);

    /** The member under the cursor: the title block's secondary line. */
    const member = () =>
      header.evaluate(
        (h) =>
          (h.querySelector('[data-testid="viewer-title"]')?.children[1]?.textContent ?? '')
            .replace(/\s+/g, ' ')
            .trim(),
      );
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
    // (collapsed) More trigger moves to the next member.
    await expect(more).toHaveAttribute('aria-expanded', 'false');
    await page.keyboard.press('ArrowDown');
    await expect
      .poll(member, { message: 'ArrowDown outside a menu no longer changes the member' })
      .not.toBe(startMember);

    // The maximized window contract is unchanged: Escape in More closes
    // only More (the modal dialog stays open and modal), and Escape
    // outside a menu still closes the viewer.
    await dialog.getByRole('button', { name: 'Maximize' }).click();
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
  await dialog.getByRole('button', { name: 'Maximize' }).click();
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
  await dialog.getByRole('button', { name: 'Fullscreen (F)' }).click();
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
      members?: Array<{ restricted?: boolean; asset?: { id: string; file_extension?: string; file_hash?: string } }>;
    }>;
    const glb = posts
      .flatMap((p) => p.members ?? [])
      .find((m) => !m.restricted && !!m.asset?.file_hash && (m.asset.file_extension ?? '').toLowerCase() === 'glb');
    expect(glb, 'no readable seeded GLB among the newest 20 posts').toBeTruthy();
    const id = glb!.asset!.id;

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
    await expect(sheet.getByTestId('viewer-details-sheet-body')).toContainText(id);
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
    await expect(sheet.getByTestId('viewer-details-sheet-body')).toContainText(id);
    await page.keyboard.press('Escape');
    await expect(sheet).toHaveCount(0);
    await expect(details).toBeFocused();
    expect(await savedTool()).toBe('model');
  });
});
