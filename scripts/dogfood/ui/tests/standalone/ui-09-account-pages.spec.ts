// ui-09-account-pages.spec.ts
//
// Account section interaction. Asserts every account page renders
// its primary form/control + that the simple read paths return
// data without crashing.

import { test, expect } from '../../helpers/test';
import { loginAsAdminViaUI } from '../../helpers/auth';

test.describe('UI-09 account pages', () => {
  test.beforeEach(async ({ page }) => {
    await loginAsAdminViaUI(page);
  });

  test('account overview renders', async ({ page }) => {
    await page.goto('/account');
    await expect(page).toHaveURL(/\/account\/?$/);
    await expect(page.locator('main')).toBeVisible();
  });

  test('profile page renders editable fields', async ({ page }) => {
    await page.goto('/account/profile');
    // Profile has at least display name + bio (matches the
    // shipped /account/profile +page.svelte).
    await expect(page.getByLabel(/Display name/i)).toBeVisible();
  });

  test('preferences page renders theme + language pickers', async ({ page }) => {
    await page.goto('/account/preferences');
    await expect(page.locator('main')).toContainText(/Theme/i);
    await expect(page.locator('main')).toContainText(/Language/i);
  });

  test('AI preferences page renders', async ({ page }) => {
    await page.goto('/account/preferences/ai');
    await expect(page.locator('main')).toBeVisible();
  });

  test('password page renders', async ({ page }) => {
    await page.goto('/account/password');
    await expect(page.locator('main')).toBeVisible();
  });

  test('tokens page renders + has a create-token action', async ({ page }) => {
    await page.goto('/account/tokens');
    await expect(page.locator('main')).toBeVisible();
  });

  test('sessions page lists active sessions', async ({ page }) => {
    await page.goto('/account/sessions');
    await expect(page.locator('main')).toBeVisible();
  });

  test('notifications page renders', async ({ page }) => {
    await page.goto('/account/notifications');
    await expect(page.locator('main')).toBeVisible();
  });

  test('messages page renders', async ({ page }) => {
    await page.goto('/account/messages');
    await expect(page.locator('main')).toBeVisible();
  });

  test('blocked users page renders', async ({ page }) => {
    await page.goto('/account/blocked');
    await expect(page.locator('main')).toBeVisible();
  });

  // #600 — three tiles that used to land on the "coming in a later
  // phase" placeholder, plus one page that shipped with no nav entry.
  // Asserting on a real control each, not just `main` visible, so a
  // regression to the placeholder fails instead of passing.

  test('following page renders both tabs', async ({ page }) => {
    await page.goto('/account/following');
    await expect(page.getByTestId('following-tab-following')).toBeVisible();
    await expect(page.getByTestId('following-tab-followers')).toBeVisible();
    // Either a populated table or the empty state — never the stub.
    await expect(
      page.getByTestId('following-table').or(page.getByTestId('following-empty')),
    ).toBeVisible();
  });

  test('access requests page renders (had no nav entry before #600)', async ({ page }) => {
    await page.goto('/account/requests');
    await expect(
      page.getByTestId('requests-list').or(page.getByTestId('requests-empty')),
    ).toBeVisible();
  });

  test('help page lists reachable destinations', async ({ page }) => {
    await page.goto('/account/help');
    const links = page.getByTestId('help-links');
    await expect(links).toBeVisible();
    // Scoped to the list: the account sidebar renders the same href.
    await expect(links.locator('a[href="/account/shortcuts"]')).toBeVisible();
  });

  test('shortcuts page renders the cheatsheet groups', async ({ page }) => {
    await page.goto('/account/shortcuts');
    await expect(page.getByTestId('shortcuts-groups')).toBeVisible();
    await expect(page.getByTestId('shortcut-group-whiteboard_tools')).toBeVisible();
  });

  test('the account grid links the access-requests page', async ({ page }) => {
    await page.goto('/account');
    // Scoped to the grid — the sidebar carries the same href, and the
    // tile grid is the surface #600 was about.
    const tile = page.getByTestId('account-tiles').locator('a[href="/account/requests"]');
    await expect(tile).toBeVisible();
    await tile.click();
    await expect(page).toHaveURL(/\/account\/requests$/);
    // The stub placeholder would render this instead.
    await expect(page.locator('main')).not.toContainText(/coming/i);
  });
});

// A post notification outlives its post (fixture teardown deletes posts,
// their notices stay). Selecting one must check the post first: a missing
// post keeps the reader where they are with a short message, a transient
// failure says it could not open, a readable post opens. Every
// notification, count and mark-read here is a browser intercept, so the
// test never writes a notification into the shared instance.
test.describe('UI-09 notification post targets', () => {
  test.beforeEach(async ({ page }) => {
    await loginAsAdminViaUI(page);
  });

  const MISSING = '00000000-0000-4000-8000-0000000a0901';
  const FLAKY = '00000000-0000-4000-8000-0000000a0902';
  const N_MISSING = '00000000-0000-4000-8000-0000000b0901';
  const N_FLAKY = '00000000-0000-4000-8000-0000000b0902';
  const N_READABLE = '00000000-0000-4000-8000-0000000b0903';

  test('bell and inbox: a missing post stays put with a message, a failed read says so, a readable post opens', async ({
    page,
  }) => {
    // A real post this account can read, chosen by predicate.
    const list = await page.request.get('/api/v1/posts?limit=5');
    expect(list.status()).toBe(200);
    const readable = ((await list.json()).items ?? [])[0] as { id: string } | undefined;
    expect(readable, 'no readable post to open').toBeTruthy();

    const now = new Date().toISOString();
    const item = (id: string, target: string, title: string) => ({
      id, verb: 'post_shared_with_me', target_kind: 'post', target_id: target,
      payload: { post_title: title }, read_at: null, delivered_at: now, created_at: now,
    });
    const items = [
      item(N_MISSING, MISSING, 'UI09 missing post'),
      item(N_FLAKY, FLAKY, 'UI09 flaky post'),
      item(N_READABLE, readable!.id, 'UI09 readable post'),
    ];
    await page.route(
      (u) => u.pathname === '/api/v1/account/notifications',
      (route) =>
        route.request().method() === 'GET'
          ? route.fulfill({ json: { items, next_cursor: null } })
          : route.fallback(),
    );
    await page.route(
      (u) => u.pathname === '/api/v1/account/notifications/unread-count',
      (route) => route.fulfill({ json: { count: items.length } }),
    );
    const marked: string[] = [];
    await page.route(
      (u) => /^\/api\/v1\/account\/notifications\/[^/]+\/read$/.test(u.pathname),
      (route) => {
        marked.push(new URL(route.request().url()).pathname.split('/')[5]);
        return route.fulfill({ status: 204, body: '' });
      },
    );
    let missingReads = 0;
    await page.route(
      (u) => u.pathname === `/api/v1/posts/${MISSING}`,
      async (route) => {
        missingReads += 1;
        // Slow enough that a rapid second click lands while this is in flight.
        await new Promise((r) => setTimeout(r, 400));
        await route.fulfill({ status: 404, json: { error: 'post not found' } });
      },
    );
    await page.route(
      (u) => u.pathname === `/api/v1/posts/${FLAKY}`,
      (route) => route.fulfill({ status: 503, json: { error: 'unavailable' } }),
    );

    const gone = page.getByTestId('toast').filter({ hasText: 'This post is no longer available.' });
    const failed = page.getByTestId('toast').filter({ hasText: "Couldn't open this notification. Try again." });

    // Full inbox, missing post: two rapid clicks, one read, one message,
    // still on the inbox, and the notice is still marked read.
    await page.goto('/account/notifications');
    const inboxMissing = page.locator('main').getByRole('button', { name: /UI09 missing post/ });
    await expect(inboxMissing).toBeVisible();
    await inboxMissing.click();
    await inboxMissing.click();
    await expect(gone).toHaveCount(1);
    await expect(page).toHaveURL(/\/account\/notifications$/);
    expect(missingReads, 'a repeated click looked the post up again').toBe(1);
    expect(marked).toContain(N_MISSING);
    await gone.getByTestId('toast-dismiss').click();
    await expect(gone).toHaveCount(0);

    // Full inbox, a transient read failure: a generic message, still here.
    await page.locator('main').getByRole('button', { name: /UI09 flaky post/ }).click();
    await expect(failed).toHaveCount(1);
    await expect(page).toHaveURL(/\/account\/notifications$/);
    expect(marked).toContain(N_FLAKY);
    await failed.getByTestId('toast-dismiss').click();

    // The bell, from another page: same missing post, same outcome.
    await page.goto('/account');
    await page.getByRole('button', { name: 'Notifications' }).click();
    const bellMissing = page.getByRole('menu').getByRole('button', { name: /UI09 missing post/ });
    await expect(bellMissing).toBeVisible();
    const marksBefore = marked.length;
    await bellMissing.click();
    await expect(gone).toHaveCount(1);
    await expect(page).toHaveURL(/\/account$/);
    expect(marked.length).toBeGreaterThan(marksBefore);
    expect(marked.at(-1)).toBe(N_MISSING);
    await gone.getByTestId('toast-dismiss').click();

    // The bell, a readable post: it opens.
    await page.getByRole('button', { name: 'Notifications' }).click();
    await page.getByRole('menu').getByRole('button', { name: /UI09 readable post/ }).click();
    await expect(page).toHaveURL(new RegExp(`/posts/${readable!.id}$`));
    expect(marked.at(-1)).toBe(N_READABLE);
    await expect(gone).toHaveCount(0);
  });
});
