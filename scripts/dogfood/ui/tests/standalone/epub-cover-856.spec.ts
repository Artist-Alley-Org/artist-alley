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

import { test, expect, type APIRequestContext, type Page } from '../../helpers/test';
import { buildCoverEpub, type CoverEpubFixture } from '../../helpers/epub-fixture';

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
