// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// #976: Find in the document viewer. A real user clicks the Document
// panel's Find box and types; matches highlight as they type, focus and
// caret stay put, and Next / Previous (buttons, Ctrl/⌘ G, ⇧ Ctrl/⌘ G) step
// one match each and wrap. The keys belong to a visible Document Find only.
//
// The seeded text asset is the fixture; for determinism its GET /file is
// intercepted with a small synthetic multi-line text (the asset row, its
// route and the viewer are the real ones). One case runs on the asset's
// real bytes, unmodified.

import { test, expect, type Page } from '@playwright/test';
import { ADMIN_STATE_PATH } from '../../helpers/auth';

test.use({ storageState: ADMIN_STATE_PATH });

const DOC_ASSET = '6f88fc10-2b66-5adf-c16a-955ddd92b375';

// Case-insensitive "8px": lines 1, 3, 4 (twice) and 5 → 5 matches.
// Case-sensitive: 4 (not line 3). Whole word: 4 (not line 5).
const TEXT = [
  'line one has alpha 8px beta',
  'line two has nothing',
  'line three shouts 8PX here',
  'line four: the 8px-wide gap and 8px again',
  'line five glued word8pxglued',
  'line six ends',
].join('\n');
const MATCH_LINES = [1, 3, 4, 4, 5];

async function serveText(page: Page, body: string, ext?: string, assetId = DOC_ASSET) {
  await page.route((u) => u.pathname === `/api/v1/assets/${assetId}/file`, (route) =>
    route.fulfill({ status: 200, contentType: 'text/plain; charset=utf-8', body }));
  if (ext) {
    await page.route((u) => u.pathname === `/api/v1/assets/${assetId}`, async (route) => {
      if (route.request().method() !== 'GET') return route.continue();
      const r = await route.fetch();
      const json = (await r.json()) as Record<string, unknown>;
      json.file_extension = ext;
      await route.fulfill({ response: r, json });
    });
  }
}

function watchErrors(page: Page): string[] {
  const errs: string[] = [];
  page.on('pageerror', (e) => errs.push(String(e)));
  page.on('console', (m) => { if (m.type() === 'error') errs.push(m.text()); });
  return errs;
}

// Located the way a user finds them, and the way the controls have always
// been labelled, so the same steps run against the old viewer too.
const findBox = (page: Page) => page.getByPlaceholder('Find in document…');
const nextBtn = (page: Page) => page.getByRole('button', { name: 'Next match' });
const prevBtn = (page: Page) => page.getByRole('button', { name: 'Previous match' });

/** Open the Document panel through the normal menu: More → Document. */
async function openDocumentPanel(page: Page) {
  await expect(page.locator('.cm-content')).toBeVisible({ timeout: 20_000 });
  await page.getByTestId('viewer-more-trigger').click();
  await page.getByTestId('viewer-more-panel').locator('button, [role=menuitem]').filter({ hasText: /^\s*Document\s*$/ }).first().click();
  await expect(findBox(page)).toBeVisible();
}

/** The line (1-based) the current match is on, 0 when none is current. */
const currentMatchLine = (page: Page) =>
  page.evaluate(() => {
    const sel = document.querySelector('.cm-searchMatch-selected');
    const line = sel?.closest('.cm-line');
    return line ? Array.from(document.querySelectorAll('.cm-content .cm-line')).indexOf(line) + 1 : 0;
  });
const marks = (page: Page) => page.locator('.cm-content .cm-searchMatch');
const status = (page: Page) => page.getByTestId('doc-find-status');

/** Whether a real key press was taken (defaultPrevented) by the page. */
async function keyTaken(page: Page, combo: string): Promise<boolean> {
  await page.evaluate(() => {
    const w = window as unknown as { __aaTaken: boolean | null };
    w.__aaTaken = null;
    // The combo's modifier keys arrive as their own keydowns first; record
    // the real key's.
    const on = (e: KeyboardEvent) => {
      if (['Control', 'Meta', 'Shift', 'Alt'].includes(e.key)) return;
      window.removeEventListener('keydown', on);
      setTimeout(() => (w.__aaTaken = e.defaultPrevented));
    };
    window.addEventListener('keydown', on);
  });
  await page.keyboard.press(combo);
  await expect.poll(() => page.evaluate(() => (window as unknown as { __aaTaken: boolean | null }).__aaTaken)).not.toBeNull();
  return page.evaluate(() => !!(window as unknown as { __aaTaken: boolean | null }).__aaTaken);
}

/** Every painted match, and the current one: [line, offset in line, text]. */
function paintedMatches(page: Page) {
  return page.evaluate(() => {
    const offsetIn = (el: Element) => {
      const line = el.closest('.cm-line')!;
      const r = document.createRange();
      r.setStart(line, 0);
      r.setEndBefore(el);
      return r.toString().length;
    };
    const lineNo = (el: Element) => Array.from(document.querySelectorAll('.cm-content .cm-line')).indexOf(el.closest('.cm-line')!) + 1;
    const all = Array.from(document.querySelectorAll('.cm-content .cm-searchMatch')).map((el) => [lineNo(el), offsetIn(el), el.textContent]);
    const cur = document.querySelector('.cm-content .cm-searchMatch-selected');
    return { all, current: cur ? [lineNo(cur), offsetIn(cur), cur.textContent] : null };
  });
}

type LMember = {
  asset_id: string;
  restricted?: boolean;
  sort_order?: number;
  asset?: {
    id: string; asset_type?: number | null; file_extension?: string; file_hash?: string;
    preview_available?: boolean; restricted?: boolean; status?: string; pixel_width?: number; pixel_height?: number;
  };
};
type LPost = { id: string; members?: LMember[] };
// Readable, ordinary members: not withheld, an original hash, a servable
// preview, the active state, and no asset type that routes the view
// elsewhere (6 archive, 11 audiobook, 13 sprite atlas).
const OTHER_VIEW_TYPES = new Set([6, 11, 13]);
const readable = (m: LMember) => {
  const a = m.asset;
  return !!a && !m.restricted && !a.restricted && !!a.file_hash && !!a.preview_available && a.status === 'active' &&
    !(a.asset_type != null && OTHER_VIEW_TYPES.has(a.asset_type));
};
/** Plain text: the document viewer opens it in its source view. */
const isSourceDoc = (m: LMember) => readable(m) && /^(txt|log)$/i.test(m.asset!.file_extension ?? '');
/** A browser-native raster the image viewer shows as itself. */
const isPlainRaster = (m: LMember) => readable(m) && /^(png|jpe?g|webp)$/i.test(m.asset!.file_extension ?? '') &&
  (m.asset!.pixel_width ?? 0) > 0 && (m.asset!.pixel_height ?? 0) > 0;
const lastWith = (posts: LPost[], pred: (m: LMember) => boolean) => {
  // The lists are newest first: the last match is the oldest (seeded)
  // one, never a fixture another spec is creating and deleting meanwhile.
  let hit: { post: LPost; member: LMember } | null = null;
  for (const p of posts) {
    const m = (p.members ?? []).find(pred);
    if (m) hit = { post: p, member: m };
  }
  return hit;
};

/** A real post container with one real source-view document and one real
 *  raster, chosen by what they are (read-only list and detail reads). The
 *  container is the document's own post; the raster is its own member
 *  when it has one (a real mixed post), else one from the image list.
 *  Either way the test serves [document, raster] browser-locally, so ↓
 *  from the document always reaches that raster and ↑ returns. */
async function mixedPost(page: Page) {
  const list = async (kind: string) => {
    const res = await page.request.get(`/api/v1/posts?kind=${kind}&limit=50`);
    expect(res.status()).toBe(200);
    return ((await res.json()).items ?? []) as LPost[];
  };
  const doc = lastWith(await list('doc'), isSourceDoc);
  expect(doc, 'no readable plain-text document among the newest 50 doc posts').toBeTruthy();
  const own = (doc!.post.members ?? []).find(isPlainRaster);
  const raster = own ? { post: doc!.post, member: own } : lastWith(await list('image'), isPlainRaster);
  expect(raster, 'no readable plain raster among the newest 50 image posts').toBeTruthy();
  // The members as the post detail carries them, with this session's access.
  const detail = async (id: string) => {
    const res = await page.request.get(`/api/v1/posts/${id}`);
    expect(res.status()).toBe(200);
    return (await res.json()) as LPost;
  };
  const docDetail = await detail(doc!.post.id);
  const rasterDetail = raster!.post.id === doc!.post.id ? docDetail : await detail(raster!.post.id);
  const docMember = (docDetail.members ?? []).find((m) => m.asset_id === doc!.member.asset_id);
  const rasterMember = (rasterDetail.members ?? []).find((m) => m.asset_id === raster!.member.asset_id);
  expect(docMember && isSourceDoc(docMember), 'the document member as the post detail serves it').toBeTruthy();
  expect(rasterMember && isPlainRaster(rasterMember), 'the raster member as the post detail serves it').toBeTruthy();
  const picked = {
    postId: doc!.post.id, docId: docMember!.asset_id, rasterId: rasterMember!.asset_id,
    rasterPostId: raster!.post.id, realMixed: !!own,
    docExt: docMember!.asset!.file_extension, rasterExt: rasterMember!.asset!.file_extension,
  };
  console.log('DOC-FIND mixed', JSON.stringify(picked));
  return { ...picked, docMember: docMember!, rasterMember: rasterMember! };
}

test.describe('#976 document Find', () => {
  test('typing a real query highlights every match with focus and caret kept; buttons and both modifier directions step one match and wrap', async ({ page }) => {
    test.setTimeout(90_000);
    const errs = watchErrors(page);
    await serveText(page, TEXT);
    await page.goto(`/assets/${DOC_ASSET}`);
    await openDocumentPanel(page);
    const input = findBox(page);
    await input.click();
    const t0 = Date.now();
    await page.keyboard.type('8px', { delay: 60 });
    const typedMs = Date.now() - t0;
    // Before any direction press: every match highlighted, nothing current,
    // and no effect loop on the way.
    await page.evaluate(() => new Promise((r) => requestAnimationFrame(() => requestAnimationFrame(r))));
    const early = { typedMs, marks: await marks(page).count(), loopErrors: errs.filter((e) => /effect_update_depth_exceeded/.test(e)) };
    console.log('DOC-FIND typing', JSON.stringify(early));
    expect(early.loopErrors, 'typing tripped the effect loop').toEqual([]);
    expect(early.marks, 'typed query is not highlighted').toBe(5);
    await expect(status(page)).toHaveText('5 matches');
    await expect(marks(page)).toHaveCount(5);
    await expect(page.locator('.cm-searchMatch-selected')).toHaveCount(0);
    const caret = await input.evaluate((i) => ({
      focused: document.activeElement === i, value: (i as HTMLInputElement).value,
      start: (i as HTMLInputElement).selectionStart, end: (i as HTMLInputElement).selectionEnd,
    }));
    expect(caret).toEqual({ focused: true, value: '8px', start: 3, end: 3 });

    // Next button, one match per press, wrapping after the last.
    const seen: Array<[string, number]> = [];
    for (let i = 0; i < MATCH_LINES.length + 1; i++) {
      await nextBtn(page).click();
      const want = (i % MATCH_LINES.length) + 1;
      await expect(status(page)).toHaveText(`${want} of 5`);
      seen.push([await status(page).innerText(), await currentMatchLine(page)]);
      expect(await currentMatchLine(page)).toBe(MATCH_LINES[want - 1]);
    }
    console.log('DOC-FIND next button', JSON.stringify(seen));
    // Previous button from the first match wraps to the last.
    await prevBtn(page).click();
    await expect(status(page)).toHaveText('5 of 5');
    expect(await currentMatchLine(page)).toBe(5);

    // Keys, from the Find box: Ctrl/⌘ G forward (wraps), ⇧ Ctrl/⌘ G back.
    await input.click();
    for (const [combo, want, line] of [
      ['ControlOrMeta+g', 1, 1], ['ControlOrMeta+g', 2, 3],
      ['ControlOrMeta+Shift+g', 1, 1], ['ControlOrMeta+Shift+g', 5, 5],
    ] as const) {
      expect(await keyTaken(page, combo), `${combo} was not handled`).toBe(true);
      await expect(status(page)).toHaveText(`${want} of 5`);
      expect(await currentMatchLine(page)).toBe(line);
    }
    // Still typing in the box: focus never moved to the editor.
    expect(await input.evaluate((i) => document.activeElement === i)).toBe(true);
    expect(errs, 'uncaught errors (an effect loop shows here)').toEqual([]);
  });

  test('flags, invalid regex and clearing are safe; Ctrl/⌘ F focuses and selects the box', async ({ page }) => {
    test.setTimeout(90_000);
    const errs = watchErrors(page);
    await serveText(page, TEXT);
    await page.goto(`/assets/${DOC_ASSET}`);
    await openDocumentPanel(page);
    const input = findBox(page);
    await input.click();
    await page.keyboard.type('8px');
    await expect(status(page)).toHaveText('5 matches');
    await page.getByRole('button', { name: 'Aa' }).click();
    await expect(status(page)).toHaveText('4 matches');
    await expect(marks(page)).toHaveCount(4);
    await page.getByRole('button', { name: 'Aa' }).click();
    await page.getByRole('button', { name: 'W', exact: true }).click();
    await expect(status(page)).toHaveText('4 matches');
    await page.getByRole('button', { name: 'W', exact: true }).click();
    // Regex: a valid pattern, then an invalid one.
    await page.getByRole('button', { name: '.*' }).click();
    await input.fill('8p.');
    await expect(status(page)).toHaveText('5 matches');
    await input.fill('8p(');
    await expect(status(page)).toHaveText('Not a valid pattern');
    await expect(marks(page)).toHaveCount(0);
    await expect(nextBtn(page)).toBeDisabled();
    expect(await keyTaken(page, 'ControlOrMeta+g'), 'Ctrl+G acted on an invalid pattern').toBe(false);
    await page.getByRole('button', { name: '.*' }).click();
    // Clearing: no matches, no status, nothing to step.
    await input.fill('');
    await expect(marks(page)).toHaveCount(0);
    await expect(status(page)).toHaveText('');
    await expect(prevBtn(page)).toBeDisabled();
    // A query with no hits.
    await input.fill('zzz-none');
    await expect(status(page)).toHaveText('No matches');
    // Ctrl/⌘ F from the editor puts the caret in the box with its text selected.
    await page.locator('.cm-content').click();
    expect(await keyTaken(page, 'ControlOrMeta+f')).toBe(true);
    const sel = await input.evaluate((i) => ({
      focused: document.activeElement === i,
      selected: (i as HTMLInputElement).selectionStart === 0 && (i as HTMLInputElement).selectionEnd === (i as HTMLInputElement).value.length,
    }));
    expect(sel).toEqual({ focused: true, selected: true });
    // No native CodeMirror search panel ever opened beside it.
    await expect(page.locator('.cm-search')).toHaveCount(0);
    expect(errs).toEqual([]);
  });

  test('ownership: another field keeps its keys, a closed Document panel takes none, and the rendered Markdown view does not pretend', async ({ page }) => {
    test.setTimeout(90_000);
    await serveText(page, '# Title\n\nalpha 8px\n\n## Section\n\nmore 8px text\n', 'md');
    await page.goto(`/assets/${DOC_ASSET}`);
    await openDocumentPanel(page);
    const input = findBox(page);
    await input.click();
    await page.keyboard.type('8px');
    await expect(status(page)).toHaveText('2 matches');
    // Another text field in the panel (the bookmark note) keeps Ctrl/⌘ G.
    const other = page.getByPlaceholder('Optional note…');
    await other.click();
    expect(await keyTaken(page, 'ControlOrMeta+g'), 'Ctrl+G stolen from another field').toBe(false);
    await expect(status(page)).toHaveText('2 matches');
    // Rendered Markdown: the source is hidden, so no stepping and a note.
    const render = page.getByRole('switch', { name: 'Render markdown preview' });
    await render.click();
    await expect(page.locator('.prose-doc')).toBeVisible();
    await expect(status(page)).toContainText('matches are in the source view');
    await expect(nextBtn(page)).toBeDisabled();
    await input.click();
    expect(await keyTaken(page, 'ControlOrMeta+g'), 'Ctrl+G stepped a hidden source').toBe(false);
    await render.click();
    await expect(nextBtn(page)).toBeEnabled();
    // Close the Document panel: no Find surface, so the browser keeps the keys.
    await page.getByTestId('viewer-more-trigger').click();
    await page.getByTestId('viewer-more-panel').locator('button, [role=menuitem]').filter({ hasText: /^\s*Details/ }).first().click();
    await expect(findBox(page)).toHaveCount(0);
    await page.locator('.cm-content').click();
    expect(await keyTaken(page, 'ControlOrMeta+g'), 'Ctrl+G taken with the Document panel closed').toBe(false);
    expect(await keyTaken(page, 'ControlOrMeta+f'), 'Ctrl+F taken with the Document panel closed').toBe(false);
  });

  test('post Document: Find works in the mixed post; an image member keeps its keys and arrows still move between members', async ({ page }) => {
    test.setTimeout(90_000);
    const errs = watchErrors(page);
    const mixed = await mixedPost(page);
    await serveText(page, TEXT, undefined, mixed.docId);
    // The post as the viewer reads it, browser-locally: the real post with
    // just its document and the raster, in that order, the document as
    // cover. Both member payloads are the server's own, read with this
    // session's access; nothing is written and no access is invented.
    await page.route((u) => u.pathname === `/api/v1/posts/${mixed.postId}`, async (route) => {
      if (route.request().method() !== 'GET') return route.continue();
      const r = await route.fetch();
      const json = (await r.json()) as Record<string, unknown>;
      json.members = [{ ...mixed.docMember, sort_order: 0 }, { ...mixed.rasterMember, sort_order: 1 }];
      json.cover_asset_id = mixed.docId;
      await route.fulfill({ response: r, json });
    });
    await page.goto(`/?post=${mixed.postId}`);
    await expect(page.getByTestId('asset-playlist')).toHaveAttribute('open', '');
    await openDocumentPanel(page);
    await findBox(page).click();
    await page.keyboard.type('8px');
    await expect(status(page)).toHaveText('5 matches');
    await nextBtn(page).click();
    await expect(status(page)).toHaveText('1 of 5');
    // ↓ to the next member (a PNG): with focus outside the editor (whose
    // own cursor keys keep ↓ while it is focused), the playlist still owns
    // the arrows.
    await page.evaluate(() => (document.activeElement as HTMLElement | null)?.blur());
    await page.keyboard.press('ArrowDown');
    await expect(page.locator('.cm-content')).toHaveCount(0, { timeout: 10_000 });
    await expect(findBox(page)).toHaveCount(0);
    // The raster is the mounted member, really decoded, before its keys are tried.
    const img = page.getByTestId('asset-playlist').locator(`img[src="/api/v1/assets/${mixed.rasterId}/file"]`);
    await expect(img, 'the raster member is mounted').toBeVisible({ timeout: 15_000 });
    await expect.poll(() => img.evaluate((i) => (i as HTMLImageElement).complete && (i as HTMLImageElement).naturalWidth > 0), { timeout: 15_000 }).toBe(true);
    expect(await keyTaken(page, 'ControlOrMeta+g'), 'Ctrl+G taken on an image member').toBe(false);
    await page.keyboard.press('ArrowUp');
    await expect(page.locator('.cm-content')).toBeVisible({ timeout: 15_000 });
    expect(errs).toEqual([]);
  });

  test('a video member keeps its own keys: Ctrl/⌘ G is not taken and the arrow still steps the video', async ({ page }) => {
    test.setTimeout(90_000);
    const res = await page.request.get('/api/v1/posts?kind=video&limit=50');
    type M = { asset_id: string; restricted?: boolean; asset?: { file_extension?: string; preview_available?: boolean } };
    const posts = ((await res.json()).items ?? []) as Array<{ id: string; members?: M[] }>;
    const p = posts.find((x) => (x.members ?? []).some((m) => !m.restricted && m.asset?.preview_available && /^(mp4|webm|mov|mkv|m4v)$/i.test(m.asset.file_extension ?? '')))!;
    const m = p.members!.find((x) => !x.restricted && /^(mp4|webm|mov|mkv|m4v)$/i.test(x.asset?.file_extension ?? ''))!;
    await page.route((u) => u.pathname === `/api/v1/posts/${p.id}`, async (route) => {
      if (route.request().method() !== 'GET') return route.continue();
      const r = await route.fetch();
      const json = (await r.json()) as Record<string, unknown>;
      json.cover_asset_id = m.asset_id;
      await route.fulfill({ response: r, json });
    });
    await page.goto(`/?post=${p.id}`);
    const media = page.getByTestId('asset-playlist').locator('video').first();
    await expect.poll(() => media.evaluate((v) => ((v as HTMLMediaElement).readyState >= 1 ? (v as HTMLMediaElement).duration : 0)), { timeout: 30_000 }).toBeGreaterThan(0);
    await page.keyboard.press('k');
    await expect.poll(() => media.evaluate((v) => (v as HTMLMediaElement).paused)).toBe(true);
    await media.evaluate((v) => ((v as HTMLMediaElement).currentTime = 2));
    await expect.poll(() => media.evaluate((v) => (v as HTMLMediaElement).currentTime)).toBeCloseTo(2, 1);
    expect(await keyTaken(page, 'ControlOrMeta+g'), 'Ctrl+G taken on a video').toBe(false);
    await page.keyboard.press('ArrowRight');
    await expect.poll(() => media.evaluate((v) => (v as HTMLMediaElement).currentTime)).toBeGreaterThan(2.5);
  });

  // 10012 lines: more matches than the status counts (10000), so the cap
  // cannot be what bounds the search, and the count says "10000+" until a
  // step reaches the end. Exactly 10000: the count is exact from the start,
  // with no plus.
  for (const [LINES, typedStatus] of [[10_012, '10000+ matches'], [10_000, '10000 matches']] as const) test(`a long document (${LINES} matches): the count reads "${typedStatus}", ⇧ Ctrl/⌘ G from the top reaches the TRUE last match, and Ctrl/⌘ G wraps forward to the first`, async ({ page }) => {
    test.setTimeout(120_000);
    const errs = watchErrors(page);
    await serveText(page, Array.from({ length: LINES }, (_, i) => `row ${i + 1} needle`).join('\n'));
    await page.goto(`/assets/${DOC_ASSET}`);
    await openDocumentPanel(page);
    const input = findBox(page);
    await input.click();
    await page.keyboard.type('needle', { delay: 30 });
    await expect(status(page)).toHaveText(typedStatus, { timeout: 20_000 });
    // The current match's own line text (the editor renders only what is
    // on screen, so no line counting).
    const currentText = () =>
      page.evaluate(() => document.querySelector('.cm-searchMatch-selected')?.closest('.cm-line')?.textContent ?? '');
    expect(await keyTaken(page, 'ControlOrMeta+Shift+g')).toBe(true);
    await expect.poll(currentText).toBe(`row ${LINES} needle`);
    // Reaching the last match scanned to the end, so the total and the
    // ordinal are now both counted, not guessed.
    await expect(status(page)).toHaveText(`${LINES} of ${LINES}`);
    expect(await keyTaken(page, 'ControlOrMeta+g')).toBe(true);
    await expect.poll(currentText).toBe('row 1 needle');
    await expect(status(page)).toHaveText(`1 of ${LINES}`);
    expect(await keyTaken(page, 'ControlOrMeta+g')).toBe(true);
    await expect.poll(currentText).toBe('row 2 needle');
    await expect(status(page)).toHaveText(`2 of ${LINES}`);
    // Back across the wrap again, from the first match.
    expect(await keyTaken(page, 'ControlOrMeta+Shift+g')).toBe(true);
    await expect.poll(currentText).toBe('row 1 needle');
    expect(await keyTaken(page, 'ControlOrMeta+Shift+g')).toBe(true);
    await expect.poll(currentText).toBe(`row ${LINES} needle`);
    await expect(status(page)).toHaveText(`${LINES} of ${LINES}`);
    expect(await input.evaluate((i) => document.activeElement === i)).toBe(true);
    console.log('DOC-FIND long', JSON.stringify({ lines: LINES, last: `row ${LINES} needle`, status: await status(page).innerText() }));
    expect(errs).toEqual([]);
  });

  test('a context-sensitive regex: a lookbehind match is counted, painted and stepped as one range in both directions, with wrap', async ({ page }) => {
    test.setTimeout(90_000);
    const errs = watchErrors(page);
    // (?<=prefix\s) needs the text before the match, and \s makes the
    // search package read a slice that starts where its cursor starts.
    await serveText(page, 'prefix needle');
    await page.goto(`/assets/${DOC_ASSET}`);
    await openDocumentPanel(page);
    const input = findBox(page);
    const painted = () => paintedMatches(page);
    await page.getByRole('button', { name: '.*' }).click();
    await input.click();
    await page.keyboard.type('(?<=prefix\\s)needle');
    await expect(status(page)).toHaveText('1 match');
    expect(await painted()).toEqual({ all: [[1, 7, 'needle']], current: null });
    expect(await keyTaken(page, 'ControlOrMeta+Shift+g')).toBe(true);
    await expect(status(page)).toHaveText('1 of 1');
    expect(await painted()).toEqual({ all: [[1, 7, 'needle']], current: [1, 7, 'needle'] });
    expect(await keyTaken(page, 'ControlOrMeta+g')).toBe(true);
    await expect(status(page)).toHaveText('1 of 1');
    expect((await painted()).current).toEqual([1, 7, 'needle']);
    expect(await input.evaluate((i) => document.activeElement === i), 'focus left the Find box').toBe(true);
    expect(errs).toEqual([]);
  });

  test('a context-sensitive regex over several lines: only the lookbehind matches count, and both directions step and wrap over exactly those', async ({ page }) => {
    test.setTimeout(90_000);
    const errs = watchErrors(page);
    // Only the needles after "prefix " count (lines 1 and 3).
    await serveText(page, 'prefix needle\nother needle\nprefix needle');
    await page.goto(`/assets/${DOC_ASSET}`);
    await openDocumentPanel(page);
    const input = findBox(page);
    const painted = () => paintedMatches(page);
    await page.getByRole('button', { name: '.*' }).click();
    await input.click();
    await page.keyboard.type('(?<=prefix\\s)needle');
    await expect(status(page)).toHaveText('2 matches');
    const both = [[1, 7, 'needle'], [3, 7, 'needle']];
    expect((await painted()).all).toEqual(both);
    // Forward: 1, 3, wrap to 1.
    for (const [want, line] of [[1, 1], [2, 3], [1, 1]] as const) {
      expect(await keyTaken(page, 'ControlOrMeta+g')).toBe(true);
      await expect(status(page)).toHaveText(`${want} of 2`);
      expect((await painted()).current).toEqual([line, 7, 'needle']);
    }
    // Backward from line 1: wrap to 3, then 1.
    for (const [want, line] of [[2, 3], [1, 1]] as const) {
      expect(await keyTaken(page, 'ControlOrMeta+Shift+g')).toBe(true);
      await expect(status(page)).toHaveText(`${want} of 2`);
      const p = await painted();
      expect(p.current).toEqual([line, 7, 'needle']);
      expect(p.all).toEqual(both);
    }
    expect(await input.evaluate((i) => document.activeElement === i), 'focus left the Find box').toBe(true);
    console.log('DOC-FIND regex-lookbehind', JSON.stringify(await painted()));
    expect(errs).toEqual([]);
  });

  test('overlapping candidates: highlights, the count and both directions use one non-overlapping sequence, and the step paints the range it selects', async ({ page }) => {
    test.setTimeout(90_000);
    const errs = watchErrors(page);
    // Line 1: "banana" (ana at 1 and, overlapping, at 3). Line 2: "aaaaa"
    // (aa at 0, 1, 2, 3 overlapping; the sequence is 0 and 2).
    await serveText(page, 'banana\naaaaa');
    await page.goto(`/assets/${DOC_ASSET}`);
    await openDocumentPanel(page);
    const input = findBox(page);
    const painted = () => paintedMatches(page);

    await input.click();
    await page.keyboard.type('ana');
    await expect(status(page)).toHaveText('1 match');
    expect(await painted()).toEqual({ all: [[1, 1, 'ana']], current: null });
    // Previous from the top wraps to the ONE match, and paints it current.
    expect(await keyTaken(page, 'ControlOrMeta+Shift+g')).toBe(true);
    await expect(status(page)).toHaveText('1 of 1');
    expect(await painted()).toEqual({ all: [[1, 1, 'ana']], current: [1, 1, 'ana'] });
    expect(await keyTaken(page, 'ControlOrMeta+g')).toBe(true);
    await expect(status(page)).toHaveText('1 of 1');
    expect((await painted()).current).toEqual([1, 1, 'ana']);

    await input.fill('aa');
    await expect(status(page)).toHaveText('2 matches');
    expect((await painted()).all).toEqual([[2, 0, 'aa'], [2, 2, 'aa']]);
    // Forward: 0, 2, wrap to 0.
    for (const [want, off] of [[1, 0], [2, 2], [1, 0]] as const) {
      expect(await keyTaken(page, 'ControlOrMeta+g')).toBe(true);
      await expect(status(page)).toHaveText(`${want} of 2`);
      expect((await painted()).current).toEqual([2, off, 'aa']);
    }
    // Backward from 0: wrap to 2, then 0. Never an overlapping candidate (1 or 3).
    for (const [want, off] of [[2, 2], [1, 0]] as const) {
      expect(await keyTaken(page, 'ControlOrMeta+Shift+g')).toBe(true);
      await expect(status(page)).toHaveText(`${want} of 2`);
      const p = await painted();
      expect(p.current).toEqual([2, off, 'aa']);
      expect(p.all).toEqual([[2, 0, 'aa'], [2, 2, 'aa']]);
    }
    expect(await input.evaluate((i) => document.activeElement === i), 'focus left the Find box').toBe(true);
    console.log('DOC-FIND overlap', JSON.stringify(await painted()));
    expect(errs).toEqual([]);
  });

  test('an open menu keeps the keyboard: Ctrl/⌘ F and G do nothing while focus is in it, and work again once it is dismissed', async ({ page }) => {
    test.setTimeout(90_000);
    await serveText(page, TEXT);
    await page.goto(`/assets/${DOC_ASSET}`);
    await openDocumentPanel(page);
    await findBox(page).click();
    await page.keyboard.type('8px');
    await expect(status(page)).toHaveText('5 matches');
    // Reopen More; focus its first item.
    const trigger = page.getByTestId('viewer-more-trigger');
    await trigger.click();
    const firstItem = page.getByTestId('viewer-more-panel').locator('[role="menuitem"], button').first();
    await firstItem.focus();
    const where = () => page.evaluate(() => ({
      inMenu: !!document.activeElement?.closest('[role="menu"], [data-testid="viewer-more-panel"]'),
      inFind: document.activeElement?.getAttribute('placeholder') === 'Find in document…',
    }));
    expect(await keyTaken(page, 'ControlOrMeta+f'), 'Ctrl+F taken from an open menu').toBe(false);
    expect(await where()).toEqual({ inMenu: true, inFind: false });
    expect(await keyTaken(page, 'ControlOrMeta+g'), 'Ctrl+G taken from an open menu').toBe(false);
    await expect(status(page)).toHaveText('5 matches');
    // Dismissed: the Find shortcuts are back.
    await page.keyboard.press('Escape');
    await expect(page.getByTestId('viewer-more-panel')).toHaveCount(0);
    expect(await keyTaken(page, 'ControlOrMeta+f')).toBe(true);
    expect(await where()).toEqual({ inMenu: false, inFind: true });
    expect(await keyTaken(page, 'ControlOrMeta+g')).toBe(true);
    await expect(status(page)).toHaveText('1 of 5');
  });

  test('live: the seeded asset\'s real bytes, through the normal path', async ({ page }) => {
    test.setTimeout(90_000);
    const errs = watchErrors(page);
    await page.goto(`/assets/${DOC_ASSET}`);
    await openDocumentPanel(page);
    const input = findBox(page);
    await input.click();
    await page.keyboard.type('8px', { delay: 60 });
    await expect(status(page)).toHaveText(/^\d+ match(es)?$/, { timeout: 10_000 });
    const n = await marks(page).count();
    expect(n).toBeGreaterThan(0);
    await nextBtn(page).click();
    await expect(status(page)).toHaveText(/^1 of \d+$/);
    expect(await keyTaken(page, 'ControlOrMeta+g')).toBe(true);
    await expect(status(page)).toHaveText(/^(2|1) of \d+$/);
    console.log('DOC-FIND live', JSON.stringify({ status: await status(page).innerText(), visibleMarks: n }));
    expect(errs).toEqual([]);
  });
});
