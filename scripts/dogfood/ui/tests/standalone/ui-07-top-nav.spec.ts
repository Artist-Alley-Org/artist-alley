// ui-07-top-nav.spec.ts
//
// Top navbar: logo, brand text, primary nav links, search box,
// upload button, notifications, messages, user menu, admin menu.
//
// Every button is asserted clickable. Every link's destination is
// asserted. The user + admin menus open and contain the documented
// menu items.

import { test, expect } from '../../helpers/test';
import { loginAsAdminViaUI } from '../../helpers/auth';
import { tid } from '../../helpers/testids';
import { ADMIN_PROFILE_LOCK } from '../../helpers/admin-profile';
import { acquireInstanceLock } from '../../helpers/instance-lock';

test.describe('UI-07 top navbar', () => {
  test.beforeEach(async ({ page }) => {
    await loginAsAdminViaUI(page);
  });

  test('logo + brand link to home', async ({ page }) => {
    await page.goto('/admin/federation/peers');
    const brand = page.getByRole('link', { name: 'Artist Alley' }).first();
    await expect(brand).toBeVisible();
    await brand.click();
    await expect(page).toHaveURL(/\/$/);
  });

  test('primary nav: Explore, Collections, Review', async ({ page }) => {
    // Scope to the banner so feed-grid post titles named "Review …"
    // don't collide with the nav link.
    const nav = page.getByRole('banner');
    await expect(nav.getByRole('button', { name: 'Explore' })).toBeVisible();
    await expect(nav.getByRole('link', { name: 'Collections', exact: true })).toHaveAttribute('href', '/collections');
    await expect(nav.getByRole('link', { name: 'Review', exact: true })).toHaveAttribute('href', '/review');
  });

  test('search box accepts input and lands on browse with ?q=', async ({ page }) => {
    await page.goto('/admin/federation/peers');
    const searchbox = page.locator(tid('nav-search'));
    await expect(searchbox).toBeVisible();
    await searchbox.fill('test query');
    await searchbox.press('Enter');
    // Per +layout.svelte's handleSearch: from non-browse pages,
    // navigate TO browse (/) with the query.
    await expect(page).toHaveURL(/\/\?.*q=/);
  });

  // #1157 gave this control a destination of its own again.
  //
  // #850 had renamed it "Advanced search" -> "Search" and pointed it at
  // /search, because at that time the builder had moved into a panel and
  // `/search/advanced` was an empty shell. There is now a page's worth
  // of form on that route — the conditional search, a filter per
  // searchable metadata field, the search-by-image arm — so the label
  // and the destination went back together. Beside a search input that
  // already goes to /search, a control also labelled "Search" named
  // nothing the caller could not already do.
  //
  // Located by test id AND asserted for its accessible name: the id is
  // what stops the next rename from breaking the spec, and the name
  // assertion is what keeps the control an advertised affordance rather
  // than a bare icon.
  test('advanced-search link is named and goes to /search/advanced', async ({ page }) => {
    const link = page.locator(tid('nav-search-page'));
    await expect(link).toBeVisible();
    await expect(link).toHaveAccessibleName('Advanced search');
    await expect(link).toHaveAttribute('href', '/search/advanced');
  });

  // The other half. A control beside a search input that navigates away
  // and drops what you had typed would be a trap, so the link carries
  // the box's contents (#850, kept by #1157).
  test('advanced-search link carries what is typed in the nav search box', async ({ page }) => {
    await page.goto('/');
    await page.locator(tid('nav-search')).fill('quenlibrium');
    await expect(page.locator(tid('nav-search-page'))).toHaveAttribute(
      'href',
      '/search/advanced?q=quenlibrium',
    );
  });

  test('upload button is visible', async ({ page }) => {
    await expect(page.locator(tid('nav-upload-button'))).toBeVisible();
  });

  test('notifications button is visible', async ({ page }) => {
    await expect(page.getByRole('button', { name: 'Notifications' }).first()).toBeVisible();
  });

  test('messages button is visible', async ({ page }) => {
    await expect(page.getByRole('button', { name: 'Messages' }).first()).toBeVisible();
  });

  test('user menu opens and contains Sign out', async ({ page }) => {
    await page.locator(tid('nav-user-menu-trigger')).click();
    await expect(page.locator(tid('user-menu-sign-out'))).toBeVisible();
  });

  // #1419: choosing System, Light or Dark closes the WHOLE user menu and
  // hands focus back to its trigger, like every other item in a shared
  // Menu. Before the fix each theme choice stopped propagation, so
  // Menu's item auto-close never saw the click: the inline list folded
  // away but the panel stayed open with aria-expanded still true. The
  // Theme and Language EXPANDERS keep stopping propagation on purpose
  // (opening an inline list must not dismiss the parent), and so do
  // the language choices, which this issue does not change.
  //
  // Keyboard only, because that is the path that strands focus: a mouse
  // user can click away, a keyboard user is left inside an open panel.
  //
  // ⚠️ THIS WRITES THE SHARED ADMIN'S THEME. ThemeState.set() mirrors the
  // choice to the account with an un-awaited PATCH /users/{ref}, so it
  // is held under the same instance lock as ui-30's language switch
  // (helpers/admin-profile) and the original is read INSIDE the lock.
  // Cleanup, in `finally`, before the lock is released:
  //   1. wait for in-flight theme PATCHes to settle (bounded);
  //   2. if that wait failed OR the test body failed, close the page
  //      first, so no live browser can write over the restore;
  //   3. restore the original through the independent API context and
  //      read it back.
  // A failed drain or restore is never swallowed: it fails the test, or,
  // when the body already failed, is attached to the report beside that
  // failure. An empty theme ("never chose") is a valid value to restore.
  test('#1419 picking a theme closes the user menu and returns focus to its trigger', async ({
    page,
    request,
  }) => {
    await page.setViewportSize({ width: 1440, height: 900 });
    const lock = await acquireInstanceLock(ADMIN_PROFILE_LOCK, 'ui-07-top-nav #1419');
    let ref: number | undefined;
    let original: string | undefined;
    let bodyError: unknown;
    let inflight = 0;
    const isUserPatch = (method: string, url: string) =>
      method === 'PATCH' && /\/api\/v1\/users\/\d+$/.test(new URL(url).pathname);
    page.on('request', (r) => {
      if (isUserPatch(r.method(), r.url())) inflight += 1;
    });
    const settle = (r: import('@playwright/test').Request) => {
      if (isUserPatch(r.method(), r.url())) inflight -= 1;
    };
    page.on('requestfinished', settle);
    page.on('requestfailed', settle);

    try {
      const me = await request.get('/api/v1/auth/me');
      expect(me.status()).toBe(200);
      const mine = (await me.json()) as { ref: number; theme?: string; language?: string };
      ref = mine.ref;
      original = mine.theme ?? '';
      const languageBefore = mine.language ?? '';

      await page.goto('/');
      const trigger = page.getByTestId('nav-user-menu-trigger');
      const panel = page.getByTestId('user-menu-panel');
      const html = page.locator('html');

      // Apply a theme DIFFERENT from what is painted now, so the paint
      // and the cookie are seen to change rather than read as already
      // being right.
      const painted = await html.getAttribute('data-theme');
      const target = painted === 'dark' ? 'light' : 'dark';
      const label = target === 'dark' ? 'Dark' : 'Light';
      const option = panel.getByRole('menuitem', { name: new RegExp(`^${label}(\\s*✓)?$`) });
      const themeRow = panel.getByRole('menuitem', { name: /^Theme\b/ });

      /** Open the menu and the inline theme list from the keyboard. */
      async function openThemeList() {
        await trigger.focus();
        await page.keyboard.press('Enter');
        await expect(panel).toBeVisible();
        await themeRow.focus();
        await page.keyboard.press('Enter');
        // The EXPANDER keeps the parent open; that half is unchanged.
        await expect(themeRow).toHaveAttribute('aria-expanded', 'true');
        await expect(panel).toBeVisible();
      }

      /** Pick `option` with Enter and prove the whole menu closed.
       *
       *  The response waiter and the keypress are awaited TOGETHER, so
       *  the waiter always has a consumer: if the keypress fails, or no
       *  matching PATCH arrives within the bound, this step fails here
       *  rather than leaving a rejected promise behind it. It matches
       *  this admin's ref AND the theme being chosen, so an unrelated
       *  profile write cannot satisfy it. */
      async function pickAndExpectClosed(what: string) {
        const [patched] = await Promise.all([
          page.waitForResponse(
            (r) =>
              r.request().method() === 'PATCH' &&
              new URL(r.url()).pathname === `/api/v1/users/${ref}` &&
              (r.request().postDataJSON() as { theme?: string } | null)?.theme === target,
            { timeout: 10_000 },
          ),
          (async () => {
            await option.focus();
            await page.keyboard.press('Enter');
          })(),
        ]);
        expect(patched.ok(), `${what}: the account mirror PATCH failed`).toBe(true);
        await expect(panel, `${what}: the user menu stayed open`).toHaveCount(0);
        await expect(trigger).toHaveAttribute('aria-expanded', 'false');
        await expect(trigger, `${what}: focus did not return to the menu trigger`).toBeFocused();
      }

      async function expectThemeEverywhere(what: string) {
        await expect(html, `${what}: the page is not painted ${target}`).toHaveAttribute(
          'data-theme',
          target,
        );
        const cookie = (await page.context().cookies()).find((c) => c.name === 'aa_theme');
        expect(cookie?.value, `${what}: the aa_theme cookie`).toBe(target);
        const back = (await (await request.get('/api/v1/auth/me')).json()) as { theme?: string };
        expect(back.theme, `${what}: the account did not keep the theme`).toBe(target);
      }

      // 1. A different theme.
      await openThemeList();
      await pickAndExpectClosed(`picking ${label}`);
      await expectThemeEverywhere(`picking ${label}`);

      // 2. The SAME theme again, the row that carries the checkmark.
      await openThemeList();
      await expect(option, 'the applied theme should carry the checkmark').toHaveText(/✓/);
      await pickAndExpectClosed(`re-picking the active ${label}`);
      await expectThemeEverywhere(`re-picking the active ${label}`);

      // 3. The Language expander still keeps the parent open, and opening
      //    it changes no language.
      await trigger.focus();
      await page.keyboard.press('Enter');
      const languageRow = panel.getByRole('menuitem', { name: /^Language\b/ });
      await languageRow.focus();
      await page.keyboard.press('Enter');
      await expect(languageRow).toHaveAttribute('aria-expanded', 'true');
      await expect(panel, 'the Language expander dismissed the menu').toBeVisible();
      await page.keyboard.press('Escape');
      await expect(panel).toHaveCount(0);
      const after = (await (await request.get('/api/v1/auth/me')).json()) as { language?: string };
      expect(after.language ?? '', 'opening the Language list changed the language').toBe(
        languageBefore,
      );
    } catch (e) {
      bodyError = e;
      throw e;
    } finally {
      const cleanupErrors: unknown[] = [];
      try {
        try {
          await expect
            .poll(() => inflight, { message: 'a theme PATCH never settled', timeout: 10_000 })
            .toBeLessThanOrEqual(0);
        } catch (e) {
          cleanupErrors.push(e);
        }
        // No live browser may write over the restore.
        if (bodyError !== undefined || cleanupErrors.length > 0) {
          await page.close().catch(() => undefined);
        }
        if (ref !== undefined && original !== undefined) {
          try {
            const r = await request.patch(`/api/v1/users/${ref}`, { data: { theme: original } });
            expect(r.ok(), `restoring the admin's theme to "${original}" failed`).toBe(true);
            const back = (await (await request.get('/api/v1/auth/me')).json()) as {
              theme?: string;
            };
            expect(back.theme ?? '', 'the admin theme restore did not stick').toBe(original);
          } catch (e) {
            cleanupErrors.push(e);
          }
        }
      } finally {
        lock.release();
      }
      if (cleanupErrors.length > 0) {
        for (const e of cleanupErrors) {
          const description = e instanceof Error ? e.message : String(e);
          test.info().annotations.push({ type: '#1419 admin-profile cleanup', description });
          console.error(`#1419 admin-profile cleanup: ${description}`);
        }
        // The body's own failure, if any, is the one that propagates;
        // otherwise the cleanup failure fails the test.
        if (bodyError === undefined) throw cleanupErrors[0];
      }
    }
  });

  test('admin menu opens and contains every section', async ({ page }) => {
    await page.locator(tid('nav-admin-menu-trigger')).click();
    await expect(page.locator(tid('admin-menu-panel'))).toBeVisible();
    const expectedSections = [
      'Identity & access',
      'Content & metadata',
      'Federation',
      'System',
    ];
    for (const label of expectedSections) {
      await expect(page.getByRole('menuitem', { name: label })).toBeVisible();
    }
  });
});
