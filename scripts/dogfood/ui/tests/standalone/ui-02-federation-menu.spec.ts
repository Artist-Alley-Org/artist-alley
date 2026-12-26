// ui-02-federation-menu.spec.ts
//
// Verifies the /admin/federation tile grid renders the shipped
// surfaces as ENABLED links + the future surfaces as disabled
// tiles. Directly catches the bug class I caught manually this
// week — where the federation page showed 7 stale "Phase 1.22"
// disabled tiles instead of the 5 shipped + 2 future ones.
//
// #1788: blocking shipped in v0.12.0 (#73) as a per-peer update on the
// Peers page, so the Block list tile is a live link there now, and the
// one future tile left is the public fediverse one.

import { test, expect } from '../../helpers/test';
import { loginAsAdminViaUI } from '../../helpers/auth';

test.describe('UI-02 federation tile grid', () => {
  test.beforeEach(async ({ page }) => {
    await loginAsAdminViaUI(page);
    await page.goto('/admin/federation');
  });

  // The five surfaces that shipped in 1.22.D and must be reachable.
  const liveTiles: Array<{ name: string; href: string }> = [
    { name: 'Peers',        href: '/admin/federation/peers' },
    { name: 'Directories',  href: '/admin/federation/directories' },
    { name: 'Shares',       href: '/admin/federation/shares' },
    { name: 'Outbox',       href: '/admin/federation/outbox' },
    { name: 'Inbox',        href: '/admin/federation/inbox' },
    // #1788: blocking is done from the Peers page, which the tile opens.
    { name: 'Block list',   href: '/admin/federation/peers' },
  ];

  for (const tile of liveTiles) {
    test(`${tile.name} tile is a live link to ${tile.href}`, async ({ page }) => {
      const link = page.getByRole('link').filter({ hasText: new RegExp(`^${tile.name}\\b`) });
      await expect(link).toBeVisible();
      await expect(link).toHaveAttribute('href', tile.href);
      // Sanity: clicking it actually lands on the right page (not
      // a 404 placeholder).
      await link.click();
      await expect(page).toHaveURL(tile.href);
      // The page renders SOMETHING — a heading or table or filter
      // bar. We don't assert specific content here (each tile's
      // own UI test does that); we just confirm the page wasn't
      // an error fallback.
      await expect(page.locator('main')).toBeVisible();
    });
  }

  // #1788: the Block list tile was a disabled "future" tile until
  // v0.12.0 shipped blocking. It must not come back as one, and its copy
  // must say where blocking is done rather than promise a later release.
  test('Block list tile is live, not a disabled future tile', async ({ page }) => {
    await expect(page.locator('[aria-disabled="true"]').filter({ hasText: 'Block list' })).toHaveCount(0);
    const link = page.getByRole('link').filter({ hasText: /^Block list\b/ });
    await expect(link).toHaveAttribute('href', '/admin/federation/peers');
    await expect(link).toContainText('Peers page');
    await expect(link).not.toContainText(/future release|arrives/i);
  });

  // The surface that legitimately isn't shipped yet — it should
  // render as a DISABLED tile, not an enabled link. #801 removed
  // the internal "Phase X" pill it used to carry: the dimmed,
  // aria-disabled styling alone conveys "not built yet", and no internal
  // release identifier is shown to operators.
  const futureTiles = ['Public fediverse compatibility'];

  // Internal roadmap identifiers that must never render (e.g. "Phase
  // 1.22.G", "1.22.K"). Kept in step with phase-badge-801.spec.ts.
  const INTERNAL_ID = /\b(?:phase\s+)?\d+\.\d+(?:\.[A-Za-z0-9-]+)?\b/i;

  for (const name of futureTiles) {
    test(`${name} tile is disabled with no phase pill`, async ({ page }) => {
      const card = page.locator('[aria-disabled="true"]').filter({ hasText: name });
      await expect(card).toBeVisible();
      // Still a disabled tile, never an enabled link.
      await expect(card.getByRole('link')).toHaveCount(0);
      // ...and it carries no internal release identifier.
      expect(await card.innerText()).not.toMatch(INTERNAL_ID);
    });
  }
});
