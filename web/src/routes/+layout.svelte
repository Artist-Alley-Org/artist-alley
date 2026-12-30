<!-- SPDX-License-Identifier: AGPL-3.0-only -->
<!-- Copyright (C) 2026 Kenneth Blossom -->
<script lang="ts">
  import '../app.css';
  import { onMount } from 'svelte';
  import { theme } from '$stores/theme.svelte';
  import { auth } from '$stores/auth.svelte';
  import { browseView } from '$stores/browseView.svelte';
  import { site } from '$stores/site.svelte';
  import BrandMark from '$components/BrandMark.svelte';
  import { lang, t } from '$stores/lang.svelte';
  import { upload } from '$stores/upload.svelte';
  import { appearance } from '$stores/appearance.svelte';
  import { goto } from '$app/navigation';
  import { navigating, page } from '$app/state';
  import SearchBar from '$components/SearchBar.svelte';
  import {
    commitIsInPlace,
    commitStep,
    consumesGlobalQuery,
    type CommitTerm,
  } from '$lib/search/commitTarget';
  import { chromeScroll } from '$stores/chromeScroll.svelte';
  import MobileNavDrawer from '$components/MobileNavDrawer.svelte';
  import NavUploadButton from '$components/NavUploadButton.svelte';
  import UploadModal from '$components/upload/UploadModal.svelte';
  import UploadDropZone from '$components/upload/UploadDropZone.svelte';
  import UserMenu from '$components/UserMenu.svelte';
  import AdminMenu from '$components/AdminMenu.svelte';
  import ImpersonationBanner from '$components/ImpersonationBanner.svelte';
  import MessagesButton from '$components/MessagesButton.svelte';
  import NotificationsButton from '$components/NotificationsButton.svelte';
  import ExploreMenu from '$components/ExploreMenu.svelte';
  import CardTooltip from '$components/CardTooltip.svelte';
  import ToastHost from '$components/ToastHost.svelte';
  import SelectionBar from '$components/SelectionBar.svelte';

  let { children } = $props();

  onMount(() => {
    theme.init();
    // Appearance (admin-chosen font slots). Applies cached picks
    // synchronously then refreshes from /appearance in the background.
    // Public endpoint — runs even for anonymous visitors so logged-out
    // pages get the right brand fonts.
    appearance.init();
    // i18n: must run AFTER auth state has hydrated so user pref wins
    // over the cookie. +layout.ts has populated the auth store by now
    // via hydrateFrom, capabilities included (#871) — there is
    // deliberately no follow-up capability fetch here. One used to
    // live at this spot, and because it landed AFTER +layout.ts had
    // already flipped `ready`, the /admin gate got to decide with an
    // empty capability set and rendered "you don't have permission"
    // at real administrators until the second response arrived.
    lang.init();
    // Which browse layouts this install offers (#709). Public boot
    // payload like appearance: applies the cached set synchronously so
    // the switcher's first paint is right, then refreshes. Resolved
    // here rather than per browse page because it also filters the
    // mode every page hydrates with, and a page that resolved its own
    // mode before this landed would show a layout the operator
    // disabled. `void` — nothing downstream waits on it, and a failure
    // leaves every layout offered, which is what shipped before.
    void browseView.loadEnabledModes();
    // Drop-anywhere-to-upload — install once globally. The store
    // returns a cleanup but layouts don't unmount in normal use, so
    // we ignore it.
    upload.installGlobalDragListeners();
  });

  // Re-apply the account's appearance + browse preferences when the
  // session identity changes (#677, #706).
  //
  // onMount above is not enough on its own. This layout mounts once and
  // never unmounts, so a visitor who lands on /login — or browses a
  // public install as a guest — has already run `theme.init()` and
  // possibly `browseView.init()` with no account to consult. Signing in
  // is a client-side navigation, so without this the preferences they
  // set on another device do not appear until a full reload.
  //
  // Keyed on `ref` rather than the preference values themselves: this
  // fires when WHO is signed in changes, not when what they prefer
  // does. Both callees are no-ops for any setting this device has made
  // locally, so re-running them can never overwrite a choice made here.
  $effect(() => {
    void auth.user?.ref;
    theme.syncFromAccount();
    browseView.applyAccountDefaults();
  });

  // Pages that show the global nav chrome. Login/setup keep the bare
  // layout; everything else gets the header.
  //
  // No longer gated on a session (#416). It was `!!auth.user` because
  // before public mode an anonymous visitor could not reach any page
  // that rendered chrome — so the condition was equivalent to "not
  // login/setup" and the auth term was free. With public routes it
  // stopped being free: a guest on /collections got a page with no
  // header at all, no way to search, and no way to sign in. The route
  // gate in +layout.ts decides who may be here; this only decides
  // whether the page has chrome, and every page that is not
  // login/setup does.
  const showChrome = $derived(
    page.url.pathname !== '/login' && page.url.pathname !== '/setup'
  );

  // The navbar search input is present on every authenticated page
  // — including /account/* and /admin/* — per memory
  // `feedback_navbar_search_always_visible`. Search is the primary
  // discovery affordance in a media library this size; gating it to
  // the browse page friction-trained users to leave settings/admin
  // just to look something up. Submitting from a page that does not
  // itself render results navigates to `/?q=...` — see handleSearch
  // and consumesGlobalQuery below.
  const showSearch = $derived(showChrome);

  // Active-state for the Collections nav link. Derived in script so we
  // don't run a {@const} inside <nav> (Svelte forbids that placement).
  const collectionsActive = $derived(page.url.pathname.startsWith('/collections'));
  const reviewActive = $derived(page.url.pathname.startsWith('/review'));

  // Search query is the source-of-truth in the URL so a refresh or
  // shared link reproduces the same result set.
  const urlQuery = $derived(page.url.searchParams.get('q') ?? '');
  let searchValue = $state('');

  // Keep the local input mirror in sync with the URL whenever the
  // location changes (e.g. back/forward, programmatic navigation).
  $effect(() => {
    searchValue = urlQuery;
  });

  /** Which corpus a commit from the nav box will actually be executed
   *  against (#1155).
   *
   *  This is derived from `handleSearch`'s own destination, deliberately:
   *  the suggest endpoint completes only terms that would return a result
   *  under the executing surface's match rule, and "the executing surface"
   *  is whatever `handleSearch` navigates to. `/search` runs the Engine
   *  over assets, posts and collections; EVERY other surface — browse
   *  itself, and every page whose commit is sent to browse — runs
   *  `GET /posts`, which matches `posts.search_text` alone.
   *
   *  Deriving it rather than hardcoding `pathname === '/search'` is what
   *  keeps the two in step: the next surface added to
   *  `consumesGlobalQuery` gets its scope from the same line that gets it
   *  a destination, instead of silently inheriting `browse` and offering
   *  completions its feed cannot answer. */
  const searchScope = $derived(
    consumesGlobalQuery(page.url.pathname) && page.url.pathname === '/search'
      ? ('search' as const)
      : ('browse' as const),
  );

  /** The commit still on its way to its address, if there is one.
   *  `navigating` cannot say whose a navigation is: it reports a link,
   *  Back and a card being opened the same way. */
  let searching: { href: string } | null = null;

  /** Execute a commit from the nav box.
   *
   *  The destination is computed by `commitTarget` rather than here, so
   *  that #1077's acceptance can be asserted on the resulting URL — see
   *  that module for the two kinds of commit and where each one lands.
   *  This function is the side effect and nothing else.
   *
   *  `term` is present only for a picked suggestion that carries a
   *  dimension (today, a tag). Free text — typing plus Enter, the clear
   *  button, Escape, a history row — arrives with it undefined and is
   *  routed exactly as it always was.
   *
   *  Focus and scroll are kept when the user is not being moved to a
   *  different surface, which is a question about the TARGET rather than
   *  about the current page: picking a tag from `/account` lands on
   *  browse and should scroll to the top, while picking one on browse
   *  should not.
   *
   *  The box reports every commit; whether one changes anything is decided
   *  by `commitStep`, against the page shown and the search still loading,
   *  if there is one. */
  async function handleSearch(q: string, term?: CommitTerm) {
    // `page.url` is a read-only URL in SvelteKit 3; the helpers take a URL.
    const shown = new URL(page.url.href);
    const loading =
      searching && navigating.type === 'goto' && navigating.to?.url.href === searching.href
        ? new URL(searching.href)
        : null;
    const step = commitStep(shown, loading, q, term);
    if (!step) return;
    const { target, replace } = step;
    // A replaced entry is the one on screen, so it keeps its hash too.
    if (!replace) target.hash = '';
    const mine = { href: target.href };
    searching = mine;
    try {
      await goto(target.pathname + target.search + target.hash, {
        reset: !commitIsInPlace(shown, target),
        replace,
      });
    } finally {
      if (searching === mine) searching = null;
    }
  }

  // Sign-out + theme cycling moved into UserMenu.

  // Auto-hiding chrome. The store owns the single scroll listener on
  // <main>; the browse footer attaches to the same one. Ref-counted, so
  // whichever mounts first installs it and the last to leave removes it.
  $effect(() => chromeScroll.attach());
  const chromeHidden = $derived(chromeScroll.hidden);
  /** Mobile nav drawer (below md). Holds the left-nav links, account
   *  menu, and admin sections — everything the bar drops on a phone. */
  let drawerOpen = $state(false);
  /** Measured height of the chrome layer (banners + header). Drives
   *  <main>'s padding-top — see the markup for why it's measured. */
  let chromeH = $state(0);

  // Publish the chrome layer's BOTTOM EDGE as --aa-chrome-bottom on the
  // root so overlays that want to sit under the chrome (the asset
  // viewer's windowed mode) can position against it in CSS.
  //
  // This lives here, not in the overlay, because this is the only place
  // that knows what the layer contains. The viewer used to measure
  // `document.querySelector('header')` itself and take its HEIGHT — a
  // number that is only the chrome's bottom edge when the header is the
  // *first* thing in the layer. Add a bar above it (the demo banner, the
  // impersonation banner) and the viewer's top chrome slid up behind the
  // navbar by exactly the bar's height (#688). Deriving it from the same
  // measured box <main> already pads by means the next bar added up
  // there is free — nothing to keep in sync, no second constant.
  //
  // Three inputs, and each is load-bearing:
  //   - chromeH      — the measured layer height (bind:clientHeight
  //                    below), so banners appearing/disappearing and the
  //                    header reflowing between one and two rows all
  //                    move the edge.
  //   - chromeHidden — the layer auto-hides via translateY(-100%), which
  //                    moves its bottom edge to 0 WITHOUT changing its
  //                    height. Nothing re-measures on a transform, so
  //                    this term is what makes the hide reactive
  //                    (#628/#629).
  //   - showChrome   — login/setup render no chrome at all; there is
  //                    nothing to sit below.
  const chromeBottom = $derived(showChrome && !chromeHidden ? chromeH : 0);
  $effect(() => {
    document.documentElement.style.setProperty('--aa-chrome-bottom', `${chromeBottom}px`);
  });
</script>

<!-- `h-dvh`, not `h-screen`. Tailwind's h-screen is 100vh, which on
     mobile Safari/Chrome means the viewport WITHOUT the browser chrome
     subtracted — so the shell runs taller than the visible area and the
     bottom of the page hides behind the URL bar. dvh tracks the chrome
     as it collapses. -->
<div class="relative flex h-dvh flex-col overflow-hidden bg-surface text-fg">
  {#if showChrome}
    <!--
      The chrome layer (banners + header) overlays <main> rather than
      sitting in the flex flow, so hiding it costs one transform and
      zero layout. If it stayed in flow, translating it up would leave
      a hole, and closing that hole means animating margin or height —
      main-thread layout on every frame, i.e. exactly the jank this is
      meant to remove.

      <main> carries the layer's measured height, split between its own
      margin-top and padding-top so that the first screenful starts
      below the chrome AND the scroll container's box does too (#1122).
      See the comment on <main> for why the split is what keeps the
      slide free of layout.

      bind:clientHeight measures instead of hardcoding: the header is
      two rows on a phone and one from md up, and the banners come and
      go. A constant would be wrong in at least three states.
    -->
    <!-- data-testid, on a layer that renders nothing itself: the
         auto-hide is a TRANSFORM, so a test that needs to know whether
         the chrome is up or down has nothing else to read. The box's own
         rectangle is not that signal — it lags the state by a pending
         scroll event and again by the 200ms transition (#1061). -->
    <!-- z-[45] is a stacking ORDER, not a bigger number (#1418). This
         layer forms a stacking context, so every navbar overlay inside
         it (search history, the shared Menu panels) paints exactly as
         high as the layer does, whatever its own z-index. The windowed
         asset viewer is a non-modal dialog at 40 outside it, so the
         layer has to sit above 40 for those overlays to paint over the
         viewer. The order this fixes, low to high:
           page content (≤ 30) < windowed viewer (40) < this layer (45)
             < full-screen overlays that cover the navbar (50: the phone
               nav drawer, the search slide-over, Modal) < toasts (60)
         A maximized viewer is showModal(), in the top layer, and covers
         this layer whatever its number. The layer only occupies the
         chrome's own box, which the windowed viewer starts below
         (--aa-chrome-bottom), so the viewer loses nothing but the
         overflowing dropdowns. A Modal raised from the windowed viewer
         portals to the body (see $lib/portal) so it still covers the
         navbar. -->
    <div
      class="chrome-slide absolute inset-x-0 top-0 z-[45] transition-transform duration-200 ease-out"
      class:chrome-hidden-top={chromeHidden}
      data-testid="chrome-layer"
      bind:clientHeight={chromeH}
    >
    <!-- Persistent impersonation banner — only renders when the
         active session was minted via /admin/users/{ref}/impersonate.
         Above the header so it stays visible across navigation. -->
    <ImpersonationBanner />
    {#if site.demoMode}
      <!-- Read-only demo banner (AA_DEMO_MODE). Only inside showChrome,
           so it's signed-in only; anonymous visitors see the login
           card's demo hint instead. Write-blocking is enforced at the
           edge — this is the visible half of that contract. -->
      <div
        class="shrink-0 border-b border-amber-500/40 bg-amber-500/15 px-6 py-1.5 text-center text-xs font-medium text-amber-700 dark:text-amber-300"
        data-testid="demo-banner"
        role="status"
      >
        {t('demo.banner')}
      </div>
    {/if}
    <!-- Header anchors at the top of the fixed-height shell. <main>
         is the scroll context for normal pages; admin overrides main
         with its own h-full / overflow-hidden flex container.
         backdrop-blur softens the boundary against image-heavy pages
         when scroll content sits underneath. -->
    <!--
      The header hides on scroll-down and returns on scroll-up (see
      $stores/chromeScroll). Maximum image real estate — and it's an
      ultrawide win before it's a phone one: a 3840x1080 32:9 panel has
      less vertical room than a tablet, and the chrome eats exactly
      that axis.

      Implemented with a transform + a negative margin rather than a
      height animation: transform is compositable (no main-thread
      layout per frame), and the margin lets <main> reclaim the space
      instead of leaving a hole where the header was.
    -->
    <header class="shrink-0 border-b border-border bg-surface-elevated text-base">
      <!-- Two rows on a narrow viewport, one row from `md` up. This is
           a genuine STRUCTURAL change (the shape of the header), which
           is what breakpoints are for — every size in here is fluid. -->
      <div class="flex flex-wrap items-center gap-x-3 gap-y-2 px-4 py-2 md:flex-nowrap md:gap-x-4 md:px-6 md:py-3">
        <!-- Hamburger — below md only. Opens the nav drawer that holds
             what the bar drops on a phone (nav links, account, admin).
             44x44 on coarse pointers via tap-target. -->
        <button
          type="button"
          onclick={() => (drawerOpen = true)}
          aria-label={t('nav.menu')}
          aria-expanded={drawerOpen}
          class="tap-target -ml-1 inline-flex h-9 w-9 shrink-0 items-center justify-center rounded-md text-fg hover:bg-state-hover focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring md:hidden"
        >
          <svg xmlns="http://www.w3.org/2000/svg" width="22" height="22" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round">
            <line x1="3" y1="6" x2="21" y2="6" />
            <line x1="3" y1="12" x2="21" y2="12" />
            <line x1="3" y1="18" x2="21" y2="18" />
          </svg>
        </button>
        <a href="/" class="font-brand flex shrink-0 items-center gap-2 text-xl tracking-tight md:text-2xl">
          <BrandMark class="h-8 w-8 md:h-10 md:w-10" />
          {site.name}
        </a>

        <!-- Left nav: Explore dropdown (Gallery + Blogs) + Collections.
             Hidden on small screens so the navbar doesn't crowd; a
             mobile drawer lands as the responsive sweep starts. -->
        <nav class="hidden items-center gap-1 md:flex">
          <ExploreMenu />
          <a
            href="/collections"
            class={`rounded-md px-3 py-1.5 text-sm font-medium ${collectionsActive ? 'bg-state-selected text-fg' : 'text-fg hover:bg-state-hover'}`}
          >
            {t('nav.collections')}
          </a>
          <!-- Review is members-only (#416): offering it to a guest
               produces a nav entry that bounces to the sign-in page,
               which reads as broken rather than as gated. Same rule as
               the drawer's link filter. -->
          {#if auth.user}
            <a
              href="/review"
              class={`rounded-md px-3 py-1.5 text-sm font-medium ${reviewActive ? 'bg-state-selected text-fg' : 'text-fg hover:bg-state-hover'}`}
            >
              {t('nav.review')}
            </a>
          {/if}
        </nav>

        {#if showSearch}
          <!-- Search gets its OWN FULL-WIDTH ROW below `md`, and shares
               the row from `md` up.
               `order-last basis-full` wraps it onto a second flex line;
               `md:order-none md:basis-auto` puts it back inline.

               The standing rule is that search is never hidden. On a
               390px phone, sharing one row with the brand + five icon
               buttons honoured that rule to the letter and produced an
               82px input — visible, and useless. Its own row is the
               first time the rule is honoured in substance.

               (Scrolling away with the header is a different thing: the
               rule means "never route-gated", not "never scrolls".) -->
          <div class="order-last flex basis-full items-center gap-2 min-w-0 md:order-none md:flex-1 md:basis-auto">
            <div class="flex-1 min-w-0">
              <SearchBar
                bind:value={searchValue}
                onsearch={handleSearch}
                placeholder={t('nav.search_placeholder')}
                scope={searchScope}
              />
            </div>
            <!-- The entry point to the ADVANCED SEARCH page (#1157).
                 It read "Search" and opened the result surface, which is
                 where the nav box already goes — so beside a search
                 input it named nothing the caller could not already do.
                 #1157 gives it a destination of its own again: a form
                 with the conditional search, a filter per searchable
                 metadata field, and the search-by-image arm.

                 (The label "Advanced search" pointed at a
                 `/search/advanced` route once before and #850 deleted
                 it, because at the time the builder had moved into a
                 panel and the route was an empty shell. The route is
                 back because there is now a page's worth of form to put
                 on it, not because the old one is being restored.)

                 It CARRIES whatever is in the box beside it. A control
                 sitting next to a search input that navigates away and
                 silently drops what you typed is a trap. Empty box ⇒
                 plain `/search/advanced`. -->
            <a
              href={searchValue.trim()
                ? `/search/advanced?q=${encodeURIComponent(searchValue.trim())}`
                : '/search/advanced'}
              title={t('nav.search_page')}
              aria-label={t('nav.search_page')}
              data-testid="nav-search-page"
              class="inline-flex h-9 shrink-0 items-center gap-1.5 rounded-md border border-border bg-surface px-3 py-1.5 text-sm text-fg-muted hover:bg-state-hover hover:text-fg"
            >
              <svg xmlns="http://www.w3.org/2000/svg" width="16" height="16" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round">
                <line x1="4" y1="6"  x2="20" y2="6" />
                <line x1="4" y1="12" x2="14" y2="12" />
                <line x1="4" y1="18" x2="9"  y2="18" />
                <circle cx="17" cy="12" r="1.5" />
                <circle cx="12" cy="18" r="1.5" />
                <circle cx="19" cy="6"  r="1.5" />
              </svg>
              <span class="hidden lg:inline">{t('nav.search_page')}</span>
            </a>
          </div>
        {:else}
          <div class="hidden flex-1 md:block"></div>
        {/if}

        <!-- Right cluster, in order: upload (primary CTA), notifications,
             messages, user menu (avatar + name → settings dropdown),
             admin overflow menu. Theme + sign-out + language live
             inside the user menu. AdminMenu self-gates on system.admin
             so non-admins never see it. -->
        <!-- ml-auto so the cluster stays right-aligned when search
             wraps to its own row and no longer provides the flex push. -->
        <div class="ml-auto flex shrink-0 items-center gap-1.5 md:ml-0">
          <!-- Member-only controls (#416). Each one opens a surface a
               guest cannot use, so showing them signed-out would offer
               three buttons that all dead-end. UserMenu below renders
               its own signed-out state (a sign-in link) rather than
               disappearing, and AdminMenu already self-gates on
               capabilities a guest never has. -->
          {#if auth.user}
            <NavUploadButton />
            <NotificationsButton />
            <MessagesButton />
          {/if}
          <!-- UserMenu + AdminMenu are dropdown triggers; below md their
               CONTENTS move into the drawer, so hide the triggers there
               to avoid two ways in. Upload / notifications / messages
               stay inline at every width. -->
          <div class="hidden md:contents">
            <UserMenu />
            <AdminMenu />
          </div>
        </div>
      </div>
    </header>
    </div>
  {/if}

  <!--
    THE SCROLL CONTAINER STARTS AT THE CHROME'S BOTTOM EDGE (#1122).

    It used to span the full viewport and carry the whole chrome height
    as `padding-top`. Padding moves the CONTENT down; it does not move
    the BOX, and the scrollbar is painted on the box. So the track began
    at y=0, underneath the fixed chrome, and its top segment — thumb
    included, at scrollTop 0 — was unreachable. The demo banner and the
    impersonation banner made `chromeH` taller and hid more of it, which
    is why the report ("worse with demo mode") pointed straight at the
    measurement rather than at a style.

    The fix splits `chromeH` in two, with an invariant sum:

      margin-top on <main>  = chromeBottom            (where the box starts)
      a SPACER inside it    = chromeH - chromeBottom  (the rest)

    `chromeBottom` is the chrome's VISIBLE bottom edge — chromeH while
    the layer is on screen, 0 once it has slid away — i.e. the same
    number `--aa-chrome-bottom` publishes, now read twice instead of
    computed twice. `flex-1` accounts for the margin, so the box height
    follows without a `calc()` and without measuring the viewport.

    ## Why the sum has to stay constant

    That invariant is the whole reason the auto-hide still works. On the
    flip the box top moves by chromeH and every content offset inside it
    moves by chromeH the other way, so `scrollTop` stays valid and NOT
    ONE PIXEL OF CONTENT MOVES — the render is identical to the old
    padding version at every scroll offset, in both chrome states. The
    scroll RANGE is unchanged too (scrollHeight and clientHeight both
    grow by chromeH), so there is no anchor loss and no jump on reveal.

    Get the split wrong in either direction and you get a bug: margin
    alone leaves a blank band when the chrome hides, and all-of-it as
    the box offset is what shipped.

    ## Why the second half is a SPACER ELEMENT and not padding-top

    Padding is the obvious spelling and it is the wrong one, measured:
    Blink resolves a descendant's `position: sticky` against the scroll
    container's CONTENT box, i.e. inset by its padding. With the
    remainder as padding, the content box's top sits at a constant
    `chromeH` in both chrome states, so every sticky descendant pinned
    at a fixed 73px — correct while the chrome was up, and 73px BELOW
    the top of the reclaimed viewport once it had slid away, with the
    feed scrolling through the gap above it. #1113's rail found this the
    first time it was pinned through a chrome-hide.

    A spacer moves the same pixels through the flow instead of through
    the box model, so the padding box, the content box and the border
    box all coincide and the sticky rectangle IS the visible top of the
    scroll container — in every engine, with no reliance on which box a
    given browser resolves sticky against.

    ## The container resizes on chrome-hide, and does it INSTANTLY

    Stated because the issue asked for the choice: the box does resize —
    an inset container under a chrome that auto-hides would otherwise
    reclaim nothing, just uncover the shell's background. The resize is
    NOT transitioned. Animating margin/height on the scroll container
    would reflow the entire feed on every frame for 200ms, which is the
    jank the chrome's transform-only slide exists to avoid (see the
    layer's comment above). Untransitioned, the box is already where the
    chrome is going while the chrome takes 200ms to get there, so the
    only visible difference is a scrollbar top edge that leads the slide
    rather than trailing it. Content, again, does not move either way.

    ## What this buys the page beneath

    `position: sticky; top: 0` inside <main> now pins to the chrome's
    bottom edge while the chrome is up and to the top of the viewport
    once it has hidden — with no JS and no magic offset, because the box
    itself moved. #1113's sticky teams rail is built on exactly that.

    (The browse page's SelectionBar used to be the other beneficiary
    named here. It is no longer a sticky descendant of anything: it
    moved to the shell as a fixed bar in #1119, because a selection
    that survives navigation cannot have its only handle on one page.)
  -->
  <!-- `data-testid` because `main` alone is not a unique handle on this
       app. /admin/integrations/api embeds Scalar's API reference, a Vue
       app that renders `<main class="references-rendered">` of its own,
       so `locator('main')` there resolves to more than one element and
       any strict-mode assertion on it throws. We do not author Scalar's
       DOM and cannot fix its landmarks; what we can do is give OUR shell
       a name, so "did the app shell render" is asked of the app shell.
       See helpers/assertions.ts. -->
  <main
    data-testid="app-shell-main"
    class="flex flex-1 flex-col overflow-y-auto"
    style={showChrome ? `margin-top:${chromeBottom}px` : undefined}
  >
    <!-- The chrome-compensation spacer. Holds whatever part of the
         chrome's height the margin above is not currently holding, so
         the first screenful starts below the chrome in both states and
         nothing moves when they swap. `shrink-0` because <main> is a
         flex column and a zero-content box is the first thing flex
         would collapse. `aria-hidden` + no content: it is a measured
         gap, not a region. -->
    {#if showChrome && chromeH > chromeBottom}
      <div
        class="shrink-0"
        style={`height:${chromeH - chromeBottom}px`}
        data-testid="chrome-spacer"
        aria-hidden="true"
      ></div>
    {/if}
    {@render children?.()}
  </main>

  <MobileNavDrawer bind:open={drawerOpen} onclose={() => (drawerOpen = false)} />

  <!-- Masonry's hover tooltip (#652) — one instance for the whole app,
       fed by whichever card the pointer is over. NOT gated on auth: the
       browse wall is public, and the tooltip only surfaces facts the
       card already renders. Mounted here rather than per-card so moving
       between adjacent tiles swaps its contents instead of unmounting
       and re-running the show delay, which is what made a per-card
       tooltip strobe. -->
  <CardTooltip />

  <!-- Transient action feedback (#981) — one instance for the whole
       app, same reasoning as CardTooltip. Not gated on auth: it is
       raised by whatever the user just did, and each toast portals
       itself to the right host at push time (a viewer dialog occupies
       the top layer, where a body-level node is invisible). -->
  <ToastHost />

  <!-- The selection's count / Clear / batch action (#515, #1119). ONE
       instance for the whole app, same reasoning as CardTooltip and
       ToastHost, and here it is load-bearing rather than tidy: the
       selection store is a global singleton that survives navigation,
       ten surfaces can add to it, and a per-page mount left every
       surface but browse with a selection nobody could see, clear or
       act on. It renders nothing while the selection is empty. -->
  <SelectionBar />

  {#if !!auth.user}
    <!-- Upload modal + drop overlay are gated on auth: only signed-in
         users can upload. Mounted globally so a drop anywhere on any
         page can open the modal. -->
    <UploadModal />
    <UploadDropZone />
  {/if}
</div>

<style>
  /* Slide the chrome layer up out of view. transform only — compositable,
     off the main thread, no layout per frame. 100% is the layer's own
     height, so this stays correct as the header reflows between one and
     two rows and as banners appear. */
  .chrome-hidden-top {
    transform: translateY(-100%);
  }
</style>
