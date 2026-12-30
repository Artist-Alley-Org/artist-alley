// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// Shared close policy for the standalone viewer routes (#581).
//
// ADR 0067 draws the line: a viewer entered COLD (shared link, bookmark,
// pasted URL, cmd-click into a new tab) has no return context, so closing
// lands on the browse feed; a viewer entered IN-APP should return to
// wherever the user was — the collection, search results, a profile.
//
// The previous implementation gated that on `document.referrer`, which is
// the wrong signal for a SvelteKit app: client-side navigation never
// performs a document load, so the referrer is NEVER set when a user
// clicks a collection tile. The "in-app" branch could therefore only fire
// after a full page load, and every in-app open closed to `/` — the bug
// this fixes. (`posts/[id]` even carried a comment acknowledging the
// referrer was empty for direct nav; the guard was known-fragile.)
//
// `afterNavigate` is the framework's own answer, but the signal to read
// is `nav.type`, NOT `nav.from`. On a cold load SvelteKit 2 fires
// afterNavigate with `type: 'enter'` and a `from` that is a non-null
// object carrying no `url` — so the intuitive `nav.from !== null` test
// reports "came from in-app" on a freshly opened tab (measured: a pasted
// /assets/{id} URL closed by walking back to about:blank). `type` is the
// documented discriminator: 'enter' is the initial document load;
// 'link' / 'goto' / 'popstate' / 'form' are all client-side navigation.
// Both are checked below so neither signal alone can mislead.
//
// Kept in ONE place because the policy is byte-identical across
// /assets/[id] and /posts/[id] and must not drift — same instinct as
// $lib/util/portal.ts (#580).
//
// `.svelte.ts` because this uses runes ($state) — a plain .ts would fail
// at runtime, not compile time.

import { afterNavigate, goto } from '$app/navigation';
import { page } from '$app/state';
import { api } from '$api/client';

/** Where a cold-entered viewer closes to. The browse feed (ADR 0067). */
const COLD_CLOSE_TARGET = '/';

/** Routes that are never somewhere to return to after a delete: the
 *  sign-in and setup flows only ever pass the user on. */
const NON_DESTINATIONS = ['/login', '/register', '/setup', '/auth'];

const UUID_RE = /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/i;
const POST_ROUTE_RE = /^\/posts\/([0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12})\/?$/i;

/** Where a delete exits to: `target`, unless `verifyPost` is set and that
 *  post can no longer be read, in which case `ifUnreadable`. */
interface DeleteExit {
  target: string;
  verifyPost?: string;
  ifUnreadable?: string;
}

/**
 * Where a viewer exits to after it deleted the post it was showing
 * (#994). The page the user came from, when there is one and it cannot
 * reopen the deleted post; otherwise the browse feed.
 *
 *  - No in-app origin (cold entry) or a foreign one: the feed.
 *  - A sign-in or setup route: the feed.
 *  - The deleted post's own route, or one under it: the feed. There is
 *    no page underneath that route to keep.
 *  - A page carrying the deleted post as its `?post=` overlay: that page
 *    with the parameter removed. Every other query value and the hash
 *    are kept.
 *  - Another post's standalone route, or a page whose `?post=` overlay is
 *    another post: kept, but only if that post can still be read. Those
 *    load their post after navigation and show a failed read as an
 *    in-viewer alert, not as a SvelteKit error page, so the generic
 *    error fallback cannot see it. An unreadable standalone post goes to
 *    the feed; an unreadable overlay is dropped from the page under it.
 *  - Anything else: exactly the URL the user left, path, query and hash.
 */
function deleteExitTarget(from: URL | null, deletedPostId: string): DeleteExit {
  if (!from || from.origin !== location.origin) return { target: COLD_CLOSE_TARGET };
  const path = from.pathname;
  if (NON_DESTINATIONS.some((r) => path === r || path.startsWith(`${r}/`))) return { target: COLD_CLOSE_TARGET };
  const id = deletedPostId.toLowerCase();
  const own = `/posts/${id}`;
  const lowerPath = path.toLowerCase();
  if (lowerPath === own || lowerPath.startsWith(`${own}/`)) return { target: COLD_CLOSE_TARGET };
  const kept = from.pathname + from.search + from.hash;
  const routePost = POST_ROUTE_RE.exec(path)?.[1];
  if (routePost) return { target: kept, verifyPost: routePost, ifUnreadable: COLD_CLOSE_TARGET };
  const target = new URL(from);
  const overlays = target.searchParams.getAll('post');
  if (overlays.length === 0) return { target: kept };
  target.searchParams.delete('post');
  const withoutOverlay = target.pathname + target.search + target.hash;
  if (overlays.some((v) => v.toLowerCase() === id)) return { target: withoutOverlay };
  const overlay = overlays[0];
  if (UUID_RE.test(overlay)) return { target: kept, verifyPost: overlay, ifUnreadable: withoutOverlay };
  return { target: kept };
}

/** One authorized read of the post, as the viewer would make it. Any
 *  refusal, absence or transport failure counts as unreadable. */
async function postReadable(id: string): Promise<boolean> {
  try {
    const { data, error } = await api.GET('/posts/{id}', { params: { path: { id } } });
    return !error && !!data;
  } catch {
    return false;
  }
}

/**
 * Wire up the standalone viewer close policy. Call at component init
 * (it registers an `afterNavigate` hook, so it inherits that lifecycle).
 *
 * @returns `handleClose`, to pass straight to the viewer's `onClose`, and
 *   `exitAfterDelete`, the exit for a viewer whose post was just deleted.
 */
export function createCloseToOrigin(): {
  handleClose: () => Promise<void>;
  exitAfterDelete: (deletedPostId: string) => Promise<void>;
} {
  // Whether this route was reached by in-app navigation. Starts false so
  // a cold load closes to the feed even if the hook never fires.
  let cameFromInApp = $state(false);
  // The in-app URL this route was reached from, as SvelteKit reported it.
  // Null on a cold entry. Not reactive: only read when exiting.
  let origin: URL | null = null;

  afterNavigate((nav) => {
    // 'enter' is the cold document load; anything else reached this route
    // from inside the app. The `from.url` check is the corroborating
    // signal — a real in-app navigation always names where it came from.
    if (nav.type === 'enter' || !nav.from?.url) {
      cameFromInApp = false;
      origin = null;
      return;
    }
    // A navigation that stays on this pathname (a hash or query change on
    // the viewer itself, or a search cancelled over it) is not how the
    // viewer was reached: a cold entry stays cold, and a warm one keeps
    // the page the user actually came from.
    if (nav.to?.url && nav.to.url.pathname === nav.from.url.pathname) return;
    cameFromInApp = true;
    origin = new URL(nav.from.url);
  });

  async function handleClose() {
    if (cameFromInApp) {
      // history.back() rather than goto(from.url): going back POPS the
      // viewer's entry instead of pushing a third one, so the stack
      // doesn't grow every time a user opens and closes something, and
      // the browser's own back button keeps meaning what the user
      // expects.
      //
      // The origin page's scroll offset comes back with it — see
      // $lib/util/scrollSnapshot (#584). That is a property of
      // history.back() specifically: SvelteKit only restores snapshots
      // on popstate, so switching this to goto() would silently drop
      // the offset AND the origin feed's loaded pages.
      history.back();
      return;
    }
    await goto(COLD_CLOSE_TARGET);
  }

  // After a successful delete (#994). Unlike handleClose this cannot use
  // history.back(): the step back is not awaitable, and the entry behind
  // a viewer can itself be the deleted post's overlay. So it navigates to
  // a computed target and REPLACES the viewer's entry, which is what
  // keeps Back and Forward from landing on the deleted post again.
  //
  // A prior post the origin would show is read once first (see
  // deleteExitTarget). An origin that is refused or renders an error page
  // falls back to the feed, so the caller always ends somewhere usable. The caller owns the
  // acknowledgement toast and raises it after this resolves.
  async function exitAfterDelete(deletedPostId: string) {
    const exit = deleteExitTarget(origin, deletedPostId);
    let target = exit.target;
    if (exit.verifyPost && !(await postReadable(exit.verifyPost))) {
      target = exit.ifUnreadable ?? COLD_CLOSE_TARGET;
    }
    if (target !== COLD_CLOSE_TARGET) {
      try {
        await goto(target, { replaceState: true });
        if (!page.error) return;
      } catch {
        // Refused or failed: the feed below.
      }
    }
    await goto(COLD_CLOSE_TARGET, { replaceState: true });
  }

  return {
    get handleClose() {
      return handleClose;
    },
    get exitAfterDelete() {
      return exitAfterDelete;
    },
  };
}
