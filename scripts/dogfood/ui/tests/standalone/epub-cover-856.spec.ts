// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// #856: an EPUB's cover page shows its image in the reader.
//
// Real books keep the package document in a folder (OEBPS/), chapters
// beside or below it, and the cover image somewhere else in the zip. The
// chapter's `<img src="../images/...">` is rewritten server-side to
// /api/v1/assets/{id}/epub/resources/{path}, and that route captures
// {path} as ONE segment. Before #856 the rewriter kept the zip path's
// slashes, the router answered 404 before the handler ran, and the cover
// page rendered as an empty 0x0 image.
//
// The fixture is built here (helpers/epub-fixture.ts buildCoverEpub): a
// nested OPF, the cover under a name that has to be percent-encoded, a
// real 160x240 PNG, and two plain text chapters. Nothing is intercepted:
// the browser fetches the chapter and the image through the normal app.
//
// The opening (#856, second slice): a book whose first spine entries are
// genuinely empty markup opens on its first page with content, without
// persisting the pages it passed; a normal image-only cover is not
// skipped; a resumed chapter stays put; an all-empty book shows a status;
// and an HTTP error or a stale response never moves the reader on. Only
// the error, stale, CSS-cover, probe and scroll cases intercept, and only
// the chapter (or stylesheet) requests they are about.

import { test, expect, type APIRequestContext, type Page } from '../../helpers/test';
import { buildCoverEpub, type CoverEpubFixture, type CoverEpubOptions } from '../../helpers/epub-fixture';

const TITLE = 'ostrafel quindemar';

async function uploadEpub(request: APIRequestContext, fx: CoverEpubFixture): Promise<string> {
  const up = await request.post('/api/v1/storage/objects', {
    headers: { 'Content-Type': 'application/octet-stream', 'X-Content-Type': 'application/epub+zip' },
    data: fx.bytes,
  });
  expect(up.ok(), `upload: ${up.status()} ${await up.text().catch(() => '')}`).toBeTruthy();
  const { hash } = (await up.json()) as { hash: string };
  const created = await request.post('/api/v1/assets', {
    data: {
      title: TITLE,
      description: `856 fixture ${fx.nonce}`,
      asset_type: 2,
      status: 'active',
      file_hash: hash,
      file_extension: 'epub',
      original_filename: 'cover-856.epub',
    },
  });
  expect(created.ok(), `create: ${created.status()} ${await created.text().catch(() => '')}`).toBeTruthy();
  return ((await created.json()) as { id: string }).id;
}

async function waitForReady(request: APIRequestContext, id: string): Promise<void> {
  const deadline = Date.now() + 180_000;
  let last: Record<string, unknown> = {};
  while (Date.now() < deadline) {
    const res = await request.get(`/api/v1/assets/${id}`);
    if (res.ok()) {
      last = (await res.json()) as Record<string, unknown>;
      if (last.processing_status === 'ready') return;
      if (last.processing_status === 'failed') break;
    }
    await new Promise((r) => setTimeout(r, 2000));
  }
  throw new Error(`epub ${id} never reached processing_status=ready; last seen ${JSON.stringify(last)}`);
}

/** Build, upload and wait for one fixture book. */
async function makeBook(request: APIRequestContext, chapters: number, opts: CoverEpubOptions = {}) {
  const fx = buildCoverEpub(TITLE, chapters, opts);
  const id = await uploadEpub(request, fx);
  await waitForReady(request, id);
  return { fx, id };
}

/** Every chapter index the page requests, in order. */
function watchChapters(page: Page, id: string): number[] {
  const seen: number[] = [];
  page.on('request', (r) => {
    const m = new URL(r.url()).pathname.match(new RegExp(`^/api/v1/assets/${id}/epub/chapters/(\\d+)$`));
    if (m) seen.push(Number(m[1]));
  });
  return seen;
}

/** Serve `body` for one chapter of book `id`, nothing else. */
async function serveChapter(page: Page, id: string, idx: number, body: string) {
  await page.route((u) => u.pathname === `/api/v1/assets/${id}/epub/chapters/${idx}`, (r) =>
    r.fulfill({ status: 200, contentType: 'text/html; charset=utf-8', body }));
}

/** The reader frame's scrollY, or null while the frame is being
 *  replaced (a chapter change swaps the keyed iframe element). */
const frameScrollY = (page: Page) =>
  reader(page)
    .evaluate((el) => {
      const w = (el as HTMLIFrameElement).contentWindow;
      return w ? Math.round(w.scrollY) : null;
    })
    .catch(() => null);

/** The persisted per-chapter scroll map. */
const storedScroll = (page: Page, id: string) =>
  page.evaluate((k) => JSON.parse(localStorage.getItem(k) ?? '{}') as Record<string, number>, `aa.ebook.${id}.scroll`);

/** The persisted reading position, or null when none was written. */
const storedChapter = (page: Page, id: string) =>
  page.evaluate((k) => localStorage.getItem(k), `aa.ebook.${id}.chapter`);

const reader = (page: Page) => page.locator('iframe[sandbox="allow-same-origin"]');
const counter = (page: Page) => page.getByTitle('Chapter picker');

/** What the reader's iframe shows right now: its text and its images. */
function frameState(page: Page) {
  return reader(page).evaluate((el) => {
    const d = (el as HTMLIFrameElement).contentDocument;
    if (!d) return null;
    const imgs = Array.from(d.images).map((i) => ({
      src: i.getAttribute('src'),
      complete: i.complete,
      w: i.naturalWidth,
      h: i.naturalHeight,
    }));
    return { text: (d.body?.innerText ?? '').trim(), imgs };
  });
}

test.describe('#856 EPUB cover resource', () => {
  test.describe.configure({ mode: 'serial' });

  let fx: CoverEpubFixture;
  let epubId = '';

  test.beforeAll(async ({ request }) => {
    test.setTimeout(240_000);
    fx = buildCoverEpub(TITLE, 2);
    epubId = await uploadEpub(request, fx);
    await waitForReady(request, epubId);
  });

  test.afterAll(async ({ request }) => {
    if (epubId) await request.delete(`/api/v1/assets/${epubId}`).catch(() => undefined);
  });

  test('the cover page loads its nested image through the normal resource route: 200, the PNG\'s bytes, and its natural size in the reader', async ({ page }) => {
    test.setTimeout(90_000);
    const resources: Array<{ url: string; status: number; type: string; bytes: number; same: boolean }> = [];
    page.on('response', async (r) => {
      if (!r.url().includes(`/api/v1/assets/${epubId}/epub/resources/`)) return;
      const body = await r.body().catch(() => Buffer.alloc(0));
      resources.push({
        url: r.url(),
        status: r.status(),
        type: r.headers()['content-type'] ?? '',
        bytes: body.length,
        same: body.equals(fx.cover.bytes),
      });
    });

    const chapters = watchChapters(page, epubId);
    await page.goto(`/assets/${epubId}`);
    await expect(reader(page)).toBeVisible({ timeout: 30_000 });
    await expect(counter(page)).toContainText('1 / 3');

    // The image is fully loaded at its own size, not a broken 0x0.
    await expect.poll(async () => {
      const s = await frameState(page);
      const img = s?.imgs[0];
      return img && img.complete ? [img.w, img.h] : null;
    }, { timeout: 20_000 }).toEqual([fx.cover.width, fx.cover.height]);

    const s = (await frameState(page))!;
    expect(s.imgs).toHaveLength(1);
    // One escaped route segment: the zip path's slashes travel as %2F.
    const wantSrc = `/api/v1/assets/${epubId}/epub/resources/${encodeURIComponent(fx.coverZipPath)}`;
    expect(s.imgs[0].src).toBe(wantSrc);

    await expect.poll(() => resources.length, { timeout: 10_000 }).toBeGreaterThan(0);
    const cover = resources.find((r) => new URL(r.url).pathname === wantSrc);
    expect(cover, `no response for ${wantSrc}; saw ${JSON.stringify(resources)}`).toBeTruthy();
    expect(cover).toMatchObject({ status: 200, bytes: fx.cover.bytes.length, same: true });
    expect(cover!.type).toMatch(/^image\/png/);
    // An image-only cover is content: no skip, and the opening chapter
    // is fetched exactly once.
    await page.waitForTimeout(1500);
    await expect(counter(page)).toContainText('1 / 3');
    expect(chapters, 'chapter requests').toEqual([0]);
    console.log('EPUB-COVER', JSON.stringify({ src: s.imgs[0].src, natural: [s.imgs[0].w, s.imgs[0].h], response: cover }));
  });

  test('plain text chapters render, and reopening the book resumes at the last chapter read', async ({ page }) => {
    test.setTimeout(90_000);
    await page.goto(`/assets/${epubId}`);
    await expect(reader(page)).toBeVisible({ timeout: 30_000 });
    await expect(counter(page)).toContainText('1 / 3');

    await page.getByRole('button', { name: 'Next chapter' }).click();
    await expect(counter(page)).toContainText('2 / 3');
    await expect.poll(async () => (await frameState(page))?.text ?? '').toContain(fx.chapterTexts[0]);
    await page.getByRole('button', { name: 'Next chapter' }).click();
    await expect(counter(page)).toContainText('3 / 3');
    await expect.poll(async () => (await frameState(page))?.text ?? '').toContain(fx.chapterTexts[1]);

    // Reload: the reader resumes where the user left off.
    await page.reload();
    await expect(reader(page)).toBeVisible({ timeout: 30_000 });
    await expect(counter(page)).toContainText('3 / 3');
    await expect.poll(async () => (await frameState(page))?.text ?? '').toContain(fx.chapterTexts[1]);

    // Leave and reopen: still resumes.
    await page.goto('/');
    await page.goto(`/assets/${epubId}`);
    await expect(reader(page)).toBeVisible({ timeout: 30_000 });
    await expect(counter(page)).toContainText('3 / 3');
    await expect.poll(async () => (await frameState(page))?.text ?? '').toContain(fx.chapterTexts[1]);

    // Back to the cover from the resumed position: the image loads again.
    await page.getByRole('button', { name: 'Previous chapter' }).click();
    await page.getByRole('button', { name: 'Previous chapter' }).click();
    await expect(counter(page)).toContainText('1 / 3');
    await expect.poll(async () => {
      const img = (await frameState(page))?.imgs[0];
      return img && img.complete ? [img.w, img.h] : null;
    }, { timeout: 20_000 }).toEqual([fx.cover.width, fx.cover.height]);
    console.log('EPUB-RESUME', JSON.stringify({ resumedAt: '3 / 3', chapters: fx.chapterTexts.length }));
  });
});

test.describe('#856 EPUB opening skips leading empty pages', () => {
  test.describe.configure({ mode: 'serial' });
  let book: Awaited<ReturnType<typeof makeBook>>;

  test.beforeAll(async ({ request }) => {
    test.setTimeout(240_000);
    // Spine: empty, empty, cover, text, text.
    book = await makeBook(request, 2, { leadingEmpty: 2 });
    expect(book.fx.spineKinds).toEqual(['empty', 'empty', 'cover', 'text', 'text']);
  });
  test.afterAll(async ({ request }) => {
    if (book?.id) await request.delete(`/api/v1/assets/${book.id}`).catch(() => undefined);
  });

  test('opening lands on the authored cover (3 / 5) with its image, one sequential request per page, nothing persisted', async ({ page }) => {
    test.setTimeout(90_000);
    const { fx, id } = book;
    const chapters = watchChapters(page, id);
    await page.goto(`/assets/${id}`);
    await expect(counter(page)).toContainText('3 / 5', { timeout: 30_000 });
    await expect.poll(async () => {
      const img = (await frameState(page))?.imgs[0];
      return img && img.complete ? [img.w, img.h] : null;
    }, { timeout: 20_000 }).toEqual([fx.cover.width, fx.cover.height]);
    await page.waitForTimeout(1500);
    expect(chapters, 'one request per page, in order, no duplicates').toEqual([0, 1, 2]);
    expect(await storedChapter(page, id), 'the skipped and landing indexes are not persisted').toBeNull();
    console.log('EPUB-OPENING', JSON.stringify({ counter: await counter(page).innerText(), chapters }));
  });

  test('navigating back still shows an empty entry; a resumed chapter stays put on reload and reopen', async ({ page }) => {
    test.setTimeout(120_000);
    const { fx, id } = book;
    await page.goto(`/assets/${id}`);
    await expect(counter(page)).toContainText('3 / 5', { timeout: 30_000 });
    // Back onto an empty entry: shown, and persisted as the reader's choice.
    await page.getByRole('button', { name: 'Previous chapter' }).click();
    await expect(counter(page)).toContainText('2 / 5');
    // The empty page itself: no text and no image (the cover has an image).
    await expect.poll(async () => {
      const st = await frameState(page);
      return st ? [st.text, st.imgs.length] : null;
    }).toEqual(['', 0]);
    expect(await storedChapter(page, id)).toBe('1');
    // Reload: resumes on that empty entry (not the opening), no skip.
    await page.reload();
    await expect(counter(page)).toContainText('2 / 5', { timeout: 30_000 });
    await page.waitForTimeout(1500);
    await expect(counter(page)).toContainText('2 / 5');
    // Forward to a text chapter, then reopen: resumes there.
    for (const want of ['3 / 5', '4 / 5']) {
      await page.getByRole('button', { name: 'Next chapter' }).click();
      await expect(counter(page)).toContainText(want);
    }
    await expect.poll(async () => (await frameState(page))?.text ?? '').toContain(fx.chapterTexts[0]);
    await page.goto('/');
    await page.goto(`/assets/${id}`);
    await expect(counter(page)).toContainText('4 / 5', { timeout: 30_000 });
    await expect.poll(async () => (await frameState(page))?.text ?? '').toContain(fx.chapterTexts[0]);
    expect(await storedChapter(page, id)).toBe('3');
  });

  test('an HTTP error during the opening stops there and shows it; it never moves past', async ({ page }) => {
    test.setTimeout(90_000);
    const { id } = book;
    await page.route((u) => u.pathname === `/api/v1/assets/${id}/epub/chapters/1`, (r) =>
      r.fulfill({ status: 500, contentType: 'application/json', body: '{"error":"boom"}' }));
    const chapters = watchChapters(page, id);
    await page.goto(`/assets/${id}`);
    await expect(page.getByText("Couldn't load chapter: chapter HTTP 500")).toBeVisible({ timeout: 30_000 });
    await page.waitForTimeout(2000);
    await expect(counter(page)).toContainText('2 / 5');
    expect(chapters).toEqual([0, 1]);
    expect(await storedChapter(page, id)).toBeNull();
  });

  test('a stale opening response after the reader navigates is ignored: the reader stays where it went', async ({ page }) => {
    test.setTimeout(90_000);
    const { id } = book;
    // Only the FIRST request for chapter 1 (the opening scan's) is held back.
    let held = 0;
    await page.route((u) => u.pathname === `/api/v1/assets/${id}/epub/chapters/1`, async (r) => {
      if (held++ === 0) {
        await new Promise((res) => setTimeout(res, 3000));
        await r.continue().catch(() => undefined);
      } else {
        await r.continue();
      }
    });
    const chapters = watchChapters(page, id);
    await page.goto(`/assets/${id}`);
    await expect.poll(() => chapters.includes(1), { timeout: 30_000 }).toBe(true);
    // The scan is waiting on chapter 1: the reader moves on by hand.
    await page.getByRole('button', { name: 'Next chapter' }).click();
    await expect(counter(page)).toContainText('2 / 5');
    expect(await storedChapter(page, id)).toBe('1');
    // Long after the held response could land: still where the reader went.
    await page.waitForTimeout(4500);
    await expect(counter(page)).toContainText('2 / 5');
    expect(await storedChapter(page, id)).toBe('1');
    expect(chapters.filter((c) => c === 2), 'the stale scan never continued to chapter 2').toEqual([]);
  });
});

test.describe('#856 EPUB with no pages with content', () => {
  let book: Awaited<ReturnType<typeof makeBook>>;

  test.beforeAll(async ({ request }) => {
    test.setTimeout(240_000);
    book = await makeBook(request, 3, { emptyOnly: true });
    expect(book.fx.spineKinds).toEqual(['empty', 'empty', 'empty']);
  });
  test.afterAll(async ({ request }) => {
    if (book?.id) await request.delete(`/api/v1/assets/${book.id}`).catch(() => undefined);
  });

  test('the opening scan stops at the end of the spine and shows a stable status on the first entry', async ({ page }) => {
    test.setTimeout(90_000);
    const { id } = book;
    const chapters = watchChapters(page, id);
    await page.goto(`/assets/${id}`);
    const status = page.getByTestId('epub-no-readable-pages');
    await expect(status).toHaveText('This EPUB has no pages with content to show.', { timeout: 30_000 });
    await expect(counter(page)).toContainText('1 / 3');
    await page.waitForTimeout(2500);
    expect(chapters, 'finite: each entry once').toEqual([0, 1, 2]);
    await expect(status).toBeVisible();
    expect(await storedChapter(page, id)).toBeNull();
  });
});

test.describe('#856 EPUB opening: CSS covers, no classification fetch, scroll bound to the shown chapter', () => {
  test.describe.configure({ mode: 'serial' });
  let normal: Awaited<ReturnType<typeof makeBook>>;
  let leading: Awaited<ReturnType<typeof makeBook>>;

  test.beforeAll(async ({ request }) => {
    test.setTimeout(300_000);
    normal = await makeBook(request, 2); // cover, text, text
    leading = await makeBook(request, 2, { leadingEmpty: 2 }); // empty, empty, cover, text, text
  });
  test.afterAll(async ({ request }) => {
    for (const b of [normal, leading]) if (b?.id) await request.delete(`/api/v1/assets/${b.id}`).catch(() => undefined);
  });

  test('a CSS-only cover (a linked stylesheet painting an empty element) stays on its first entry and renders; its stylesheet is fetched once, by the rendering', async ({ page }) => {
    test.setTimeout(90_000);
    const { id } = normal;
    const CSS = '/aa-856-css-cover.css';
    let cssHits = 0;
    await page.route((u) => u.pathname === CSS, (r) => {
      cssHits++;
      return r.fulfill({
        status: 200,
        contentType: 'text/css',
        body: '.front-cover { width: 240px; height: 320px; background: linear-gradient(135deg, #c33, #36c); }',
      });
    });
    await serveChapter(page, id, 0,
      `<html><head><title>Cover</title><link rel="stylesheet" href="${CSS}"></head><body><div class="front-cover"></div></body></html>`);
    const chapters = watchChapters(page, id);
    await page.goto(`/assets/${id}`);
    await expect(counter(page)).toContainText('1 / 3', { timeout: 30_000 });
    await expect.poll(() => reader(page).evaluate((el) => {
      const d = (el as HTMLIFrameElement).contentDocument;
      const c = d?.querySelector('.front-cover');
      if (!c) return null;
      const b = c.getBoundingClientRect();
      return [Math.round(b.width), Math.round(b.height), /linear-gradient/.test(getComputedStyle(c).backgroundImage)];
    }), { timeout: 20_000 }).toEqual([240, 320, true]);
    await page.waitForTimeout(1500);
    await expect(counter(page)).toContainText('1 / 3');
    expect(chapters, 'no skip, one request').toEqual([0]);
    expect(cssHits, 'the stylesheet is fetched by the rendering only').toBe(1);
    console.log('EPUB-CSS-COVER', JSON.stringify({ chapters, cssHits }));
  });

  test('a skipped empty page that references resources is classified without fetching any of them', async ({ page }) => {
    test.setTimeout(90_000);
    const { id } = leading;
    const probes: string[] = [];
    page.on('request', (r) => { if (new URL(r.url()).pathname.startsWith('/aa-856-probe')) probes.push(r.url()); });
    await serveChapter(page, id, 0,
      '<html><head><title>Blank</title><link rel="preload" as="image" href="/aa-856-probe.png"><style>.b { page-break-after: always; margin: 0; }</style></head>' +
      '<body><!-- blank --><div class="b">  </div><script src="/aa-856-probe.js"></script></body></html>');
    const chapters = watchChapters(page, id);
    await page.goto(`/assets/${id}`);
    await expect(counter(page)).toContainText('3 / 5', { timeout: 30_000 });
    await page.waitForTimeout(1500);
    expect(chapters).toEqual([0, 1, 2]);
    expect(probes, 'no resource of a classified page was requested').toEqual([]);
  });

  test('scroll is persisted under the chapter the frame shows: navigating twice while the next chapter is in flight does not copy it to that chapter, and it still restores', async ({ page }) => {
    test.setTimeout(120_000);
    const { id } = normal;
    const long = Array.from({ length: 200 }, (_, i) => `<p>para ${i + 1} of a long first chapter</p>`).join('');
    await serveChapter(page, id, 0, `<html><head><title>Long</title></head><body>${long}</body></html>`);
    let hold = false;
    await page.route((u) => u.pathname === `/api/v1/assets/${id}/epub/chapters/1`, async (r) => {
      if (hold) await new Promise((res) => setTimeout(res, 4000));
      await r.continue().catch(() => undefined);
    });
    await page.goto(`/assets/${id}`);
    await expect(counter(page)).toContainText('1 / 3', { timeout: 30_000 });
    await expect.poll(async () => (await frameState(page))?.text ?? '').toContain('para 200');
    await reader(page).evaluate((el) => (el as HTMLIFrameElement).contentWindow!.scrollTo(0, 570));
    await expect.poll(() => storedScroll(page, id)).toEqual({ 0: 570 });

    // Chapter 1 is held in flight; the reader presses Next twice.
    hold = true;
    await page.getByRole('button', { name: 'Next chapter' }).click();
    await expect(counter(page)).toContainText('2 / 3');
    await page.getByRole('button', { name: 'Next chapter' }).click();
    await expect(counter(page)).toContainText('3 / 3');
    expect(await storedScroll(page, id), 'chapter 1 never rendered: no position for it').toEqual({ 0: 570 });
    await expect.poll(async () => (await frameState(page))?.text ?? '').toContain(normal.fx.chapterTexts[1]);
    await page.waitForTimeout(4500);
    expect(await storedScroll(page, id)).toEqual({ 0: 570 });

    // The real position still restores.
    hold = false;
    await page.getByRole('button', { name: 'Previous chapter' }).click();
    await expect(counter(page)).toContainText('2 / 3');
    await expect.poll(async () => (await frameState(page))?.text ?? '').toContain(normal.fx.chapterTexts[0]);
    await page.getByRole('button', { name: 'Previous chapter' }).click();
    await expect(counter(page)).toContainText('1 / 3');
    await expect.poll(() => frameScrollY(page), { timeout: 10_000 }).toBe(570);
    console.log('EPUB-SCROLL', JSON.stringify(await storedScroll(page, id)));
  });

  test('two adjacent chapters with byte-identical HTML each get their own document and keep their own scroll', async ({ page }) => {
    test.setTimeout(120_000);
    const { id } = normal;
    const same = `<html><head><title>Same</title></head><body>${Array.from({ length: 200 }, (_, i) => `<p>identical line ${i + 1}</p>`).join('')}</body></html>`;
    await serveChapter(page, id, 0, same);
    await serveChapter(page, id, 1, same);
    const scrollY = () => frameScrollY(page);
    const settledAt = async (want: number) => {
      await expect.poll(scrollY, { timeout: 10_000 }).toBe(want);
      await page.waitForTimeout(400);
      expect(await scrollY()).toBe(want);
    };
    await page.goto(`/assets/${id}`);
    await expect(counter(page)).toContainText('1 / 3', { timeout: 30_000 });
    await expect.poll(async () => (await frameState(page))?.text ?? '').toContain('identical line 200');
    await reader(page).evaluate((el) => (el as HTMLIFrameElement).contentWindow!.scrollTo(0, 430));
    await expect.poll(() => storedScroll(page, id)).toEqual({ 0: 430 });

    // The unvisited next chapter, same bytes, opens at the top.
    await page.getByRole('button', { name: 'Next chapter' }).click();
    await expect(counter(page)).toContainText('2 / 3');
    await expect.poll(async () => (await frameState(page))?.text ?? '').toContain('identical line 200');
    await settledAt(0);
    // Its own scroll is recorded under its own index.
    await reader(page).evaluate((el) => (el as HTMLIFrameElement).contentWindow!.scrollTo(0, 610));
    await expect.poll(() => storedScroll(page, id)).toEqual({ 0: 430, 1: 610 });

    // Each restores its own value, both ways.
    await page.getByRole('button', { name: 'Previous chapter' }).click();
    await expect(counter(page)).toContainText('1 / 3');
    await settledAt(430);
    await page.getByRole('button', { name: 'Next chapter' }).click();
    await expect(counter(page)).toContainText('2 / 3');
    await settledAt(610);

    // And after a reload (resumes on chapter 2 at its own position).
    await page.reload();
    await expect(counter(page)).toContainText('2 / 3', { timeout: 30_000 });
    await settledAt(610);
    await page.getByRole('button', { name: 'Previous chapter' }).click();
    await expect(counter(page)).toContainText('1 / 3');
    await settledAt(430);
    expect(await storedScroll(page, id)).toEqual({ 0: 430, 1: 610 });
    console.log('EPUB-IDENTICAL', JSON.stringify(await storedScroll(page, id)));
  });

  test('a chapter that fails while the previous one is still on screen keeps that chapter\'s real last scroll, and nothing is written for the failed one', async ({ page }) => {
    test.setTimeout(120_000);
    const { id } = normal;
    const long = Array.from({ length: 200 }, (_, i) => `<p>row ${i + 1} of a long first chapter</p>`).join('');
    await serveChapter(page, id, 0, `<html><head><title>Long</title></head><body>${long}</body></html>`);
    // Chapter 1 is held until the test releases it, then fails.
    let release: () => void = () => undefined;
    const gate = new Promise<void>((res) => { release = res; });
    await page.route((u) => u.pathname === `/api/v1/assets/${id}/epub/chapters/1`, async (r) => {
      await gate;
      await r.fulfill({ status: 500, contentType: 'application/json', body: '{"error":"boom"}' }).catch(() => undefined);
    });
    const scrollY = () => frameScrollY(page);
    await page.goto(`/assets/${id}`);
    await expect(counter(page)).toContainText('1 / 3', { timeout: 30_000 });
    await expect.poll(async () => (await frameState(page))?.text ?? '').toContain('row 200');
    await reader(page).evaluate((el) => (el as HTMLIFrameElement).contentWindow!.scrollTo(0, 570));
    await expect.poll(() => storedScroll(page, id)).toEqual({ 0: 570 });

    // Next: chapter 1 is in flight, chapter 0 stays on screen.
    await page.getByRole('button', { name: 'Next chapter' }).click();
    await expect(counter(page)).toContainText('2 / 3');
    await expect(reader(page)).toBeVisible();
    // A real scroll on the still-shown frame (its scroll event observed),
    // then the held chapter fails inside the 250 ms persist window.
    await reader(page).evaluate((el) => new Promise<void>((res) => {
      const w = (el as HTMLIFrameElement).contentWindow!;
      w.addEventListener('scroll', () => res(), { once: true });
      w.scrollTo(0, 720);
    }));
    release();
    await expect(page.getByText("Couldn't load chapter: chapter HTTP 500")).toBeVisible({ timeout: 10_000 });
    await page.waitForTimeout(800); // well past the throttle
    expect(await storedScroll(page, id), 'the real last scroll, under chapter 0 only').toEqual({ 0: 720 });

    // Back to chapter 0: its real position restores.
    await page.getByRole('button', { name: 'Previous chapter' }).click();
    await expect(counter(page)).toContainText('1 / 3');
    await expect.poll(scrollY, { timeout: 10_000 }).toBe(720);
    expect(await storedScroll(page, id)).toEqual({ 0: 720 });
    console.log('EPUB-ERROR-SCROLL', JSON.stringify(await storedScroll(page, id)));
  });
});
