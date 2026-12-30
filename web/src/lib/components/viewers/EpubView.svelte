<!-- SPDX-License-Identifier: AGPL-3.0-only -->
<!-- Copyright (C) 2026 Kenneth Blossom -->
<script lang="ts">
  // EpubView — page-by-page EPUB reader.
  //
  // Reading state (current chapter, font size, theme, bookmarks,
  // search) lives in a shared EbookSession that AssetViewer
  // builds per asset; the EbookTool's side-panel body binds the
  // same instance, so picking a TOC entry in the panel flips
  // currentIdx here without an event bus.
  //
  // The body fetches one chapter at a time and renders it
  // inside a sandboxed iframe srcdoc — same-origin so cookies
  // travel and the rewritten /resources URLs load through us,
  // sandbox locked-down (no scripts, no top-nav) so a hostile
  // EPUB can't run JS in our origin.
  //
  // Controls in the top bar: chapter prev / next + TOC picker.
  // Page-down / ← / → / PgUp + PgDn handled inside the iframe
  // by scroll; chapter boundaries flip on ← / → at chapter ends.

  import { onMount, onDestroy, untrack } from 'svelte';
  import type { ViewController } from './controller';
  import type { EbookSessionInstance } from '$lib/ebook/session.svelte';

  type Asset = import('./controller').ViewAsset;

  interface Props {
    asset: Asset;
    controller: ViewController;
    /** Shared reactive state with the EbookTool — AssetViewer
     *  builds one per asset and binds both sides. */
    session: EbookSessionInstance;
  }
  let { asset, controller = $bindable(), session = $bindable<EbookSessionInstance>() }: Props = $props();

  let chapterHTML = $state<string | null>(null);
  /** The served markup behind chapterHTML, kept so a typography or
   *  theme change re-wraps it without fetching the chapter again. */
  let rawChapter: string | null = null;
  /** The opening scan found no page with content anywhere in the
   *  spine: a stable status instead of a blank reader. */
  let noReadablePages = $state(false);
  // Chapter request lifecycle. Every load takes a ticket and aborts the
  // one before it; a late result (or error) from a superseded load is
  // ignored. Navigation, an asset change (the {#key} remounts us) and
  // unmount all supersede.
  let loadTicket = 0;
  let loadAbort: AbortController | null = null;
  /** The opening load has started. It runs once per mounted book. */
  let opened = false;
  /** An index the opening scan has already loaded and adopted, so the
   *  currentIdx effect it triggers must not fetch it a second time. */
  let adoptedIdx = -1;
  /** The chapter index whose content chapterHTML holds right now. */
  let shownIdx = -1;
  /** The chapter the iframe has actually LOADED, with its window and its
   *  scroll listener. Scroll restore, the throttled persist and the flush
   *  all address this chapter, never session.currentIdx, which moves to
   *  the target as soon as the reader navigates while the frame still
   *  shows the previous chapter. Null until a document has loaded. */
  let frame: { idx: number; gen: number; el: HTMLIFrameElement; win: Window; onScroll: () => void } | null = null;
  /** Display generation: bumped whenever the displayed chapter or its
   *  markup actually changes. The iframe is keyed on it, so a logical
   *  chapter change always gets a fresh document, even when two chapters
   *  serve byte-identical HTML (an unchanged srcdoc never reloads). */
  let shownGen = $state(0);
  /** A style re-wrap of the SAME chapter carries the live scroll here,
   *  for the new document to restore. */
  let carryScroll = 0;
  let tocOpen = $state(false);
  /** Throttle handle for scroll persistence — fires at most once
   *  per 250 ms while the user is scrolling, plus one final write
   *  on chapter change so the last position isn't lost. */
  let scrollTimer: ReturnType<typeof setTimeout> | undefined;

  async function fetchChapter(idx: number, signal: AbortSignal): Promise<string> {
    const r = await fetch(
      `/api/v1/assets/${asset.id}/epub/chapters/${idx}`,
      { credentials: 'include', signal },
    );
    if (!r.ok) throw new Error(`chapter HTTP ${r.status}`);
    return r.text();
  }

  // Load and show chapter `idx`.
  //
  // Opening (#856): when the book OPENS on the first spine entry and
  // that page is clearly empty, the reader moves on, one request at a
  // time, to the first entry with content, so the first page a reader
  // sees is a real one (usually the cover). Only the opening does
  // this: a resumed or directly chosen chapter stays put, and a reader
  // who navigates back to an empty entry sees it. The landing index is
  // a display position, not a reading position: it is not persisted,
  // so a reopen opens the same way and the stored position still only
  // changes when the reader navigates. A failed fetch stops the scan
  // and shows the error; an all-empty spine shows a status.
  async function loadChapter(idx: number) {
    if (idx < 0 || idx >= session.spine.length) return;
    if (idx === adoptedIdx) {
      adoptedIdx = -1;
      return;
    }
    adoptedIdx = -1;
    const ticket = ++loadTicket;
    loadAbort?.abort();
    const ctl = new AbortController();
    loadAbort = ctl;
    const opening = !opened && idx === 0;
    opened = true;
    session.chapterLoading = true;
    session.chapterError = null;
    noReadablePages = false;
    let at = idx;
    // Show `at` (when the scan moved) without persisting it.
    const adopt = () => {
      if (at !== idx) {
        adoptedIdx = at;
        session.currentIdx = at;
      }
    };
    try {
      let html = await fetchChapter(at, ctl.signal);
      if (ticket !== loadTicket) return;
      if (opening) {
        while (isBlankChapter(html)) {
          if (at + 1 >= session.spine.length) {
            // Nothing in the whole spine has content: stay on the
            // first entry and say so.
            rawChapter = null;
            setShown(-1, null);
            noReadablePages = true;
            return;
          }
          at++;
          html = await fetchChapter(at, ctl.signal);
          if (ticket !== loadTicket) return;
        }
      }
      // currentIdx first, so the iframe's scroll restore and persist
      // address the chapter it is actually showing.
      adopt();
      rawChapter = html;
      setShown(at, wrapForIframe(html));
    } catch (e) {
      if (ticket !== loadTicket) return;
      adopt();
      // The error view replaces the iframe. Settle the frame first, while
      // it is still connected: a real scroll the reader just made (a
      // pending throttle) is written under the frame's own chapter, never
      // the failed one, and nothing can later read the dead document.
      releaseFrame();
      session.chapterError = e instanceof Error ? e.message : String(e);
    } finally {
      if (ticket === loadTicket) {
        session.chapterLoading = false;
        loadAbort = null;
      }
    }
  }

  // A page is BLANK only when its served markup clearly renders
  // nothing. Anything uncertain counts as content, because skipping a
  // real cover is worse than showing an empty page.
  //
  // The markup is parsed into a DETACHED template element: its contents
  // are inert by specification (nothing runs, no image, frame, script or
  // stylesheet is fetched), and it is never attached anywhere. The
  // document-level tags are renamed first so the template keeps them
  // (and the body's attributes) as ordinary elements. No resource URL is
  // probed and nothing is rendered to decide.
  //
  // Content is any of: text outside metadata, comments, scripts and
  // styles; a visual element (an image that has not loaded yet still
  // counts); a LINKED stylesheet or @import (it cannot be read without
  // fetching, and it may paint an empty element or the body itself); or
  // in-page CSS (a style element or a style attribute) that could paint.
  // CSS that only lays out or breaks pages does not count.
  const VISUAL_CONTENT = 'img, svg, image, picture, video, audio, canvas, object, embed, iframe, math, [background], [bgcolor]';
  /** CSS properties that cannot paint anything on a page with no text. */
  const NON_PAINTING_CSS = /^(?:page-break-(?:before|after|inside)|break-(?:before|after|inside)|page|orphans|widows|margin(?:-\w+)*|padding(?:-\w+)*|font(?:-\w+)*|line-height|letter-spacing|word-spacing|white-space|text-(?:align|indent|transform|justify|align-last)|hyphens|-\w+-hyphens|direction|unicode-bidi|vertical-align|color|display|position|top|right|bottom|left|float|clear|width|height|(?:min|max)-(?:width|height)|box-sizing|overflow(?:-\w+)?|-epub-[\w-]+)$/;
  function cssCouldPaint(css: string): boolean {
    const text = css.replace(/\/\*[\s\S]*?\*\//g, '');
    if (/@import|url\(/i.test(text)) return true;
    // Declarations live inside the innermost braces; a style attribute
    // has no braces at all.
    const blocks = text.includes('{') ? Array.from(text.matchAll(/\{([^{}]*)\}/g), (m) => m[1]) : [text];
    for (const block of blocks) {
      for (const decl of block.split(';')) {
        const colon = decl.indexOf(':');
        if (colon < 0) continue;
        const prop = decl.slice(0, colon).trim().toLowerCase();
        if (prop && !NON_PAINTING_CSS.test(prop)) return true;
      }
    }
    return false;
  }
  function isBlankChapter(html: string): boolean {
    let root: DocumentFragment;
    try {
      const tpl = document.createElement('template');
      tpl.innerHTML = html.replace(/<(\/?)(html|head|body)(?=[\s/>])/gi, '<$1aa-epub-$2');
      root = tpl.content;
    } catch {
      return false;
    }
    if (root.querySelector('link')) {
      for (const l of Array.from(root.querySelectorAll('link'))) {
        if (/(^|\s)stylesheet(\s|$)/i.test(l.getAttribute('rel') ?? '')) return false;
      }
    }
    for (const st of Array.from(root.querySelectorAll('style'))) {
      if (cssCouldPaint(st.textContent ?? '')) return false;
    }
    const body = root.querySelector('aa-epub-body') ?? root;
    if (body.querySelector(VISUAL_CONTENT)) return false;
    const styled = [body, ...Array.from(body.querySelectorAll('[style]'))];
    for (const el of styled) {
      if (el instanceof Element && (el.hasAttribute('background') || el.hasAttribute('bgcolor'))) return false;
      const inline = el instanceof Element ? el.getAttribute('style') : null;
      if (inline && cssCouldPaint(inline)) return false;
    }
    const walker = document.createTreeWalker(body, NodeFilter.SHOW_TEXT);
    for (let n = walker.nextNode(); n; n = walker.nextNode()) {
      if (n.parentElement?.closest('script, style, template, noscript, title, aa-epub-head')) continue;
      if (/\S/.test(n.nodeValue ?? '')) return false;
    }
    return true;
  }

  // Splice our typography + theme overrides into <head>. Tokens
  // come from the session so the EbookTool's pickers flip the
  // iframe styling live. We use !important sparingly — the
  // EPUB's own stylesheet often hardcodes font-family on body
  // (Calibre exports do this) so our overrides need to win
  // without nuking the EPUB's structural CSS.
  //
  // This block lands before the book's own stylesheets, so anything the
  // reader owns has to be !important or the book wins: the page column
  // (centred, equal gutters, the Reading width setting) and the rhythm
  // of ordinary paragraphs. A fixed-layout page places everything
  // itself, so it keeps the book's own geometry.
  const PLAIN_PROSE = `p:where(:not([class], [style], [align]), .pfirst, .noindent, .p2):not(:where(
    blockquote, figure, table, li, dd, pre, [class*="poem" i], [class*="poetry" i],
    [class*="verse" i], [class*="stanza" i], [class*="fig" i], [class*="caption" i]) p)`;
  function isFixedLayout(raw: string): boolean {
    const meta = (raw.match(/<meta\b[^>]*>/gi) ?? []).find((m) => /\bname\s*=\s*["']?viewport\b/i.test(m)) ?? '';
    return /\bwidth\s*=\s*\d/i.test(meta) && /\bheight\s*=\s*\d/i.test(meta);
  }
  function wrapForIframe(raw: string): string {
    const t = themeTokens(session.theme);
    const ff = fontFamilyStack(session.fontFamily);
    const own = isFixedLayout(raw) ? '' : ' !important';
    // text-justify, not text-align: it evens out justified text and
    // leaves every centred or right-aligned line where the book put it.
    const prose = own && `
  body { width: auto !important; text-indent: 0 !important; text-justify: none !important; }
  /* A run with no place to break (a row of asterisks joined by
     non-breaking spaces, one long title word) wraps only when it would
     otherwise push the whole page sideways. */
  body { overflow-wrap: break-word !important; }
  /* A book title is often three times the text size and letter-spaced,
     so on a narrow page its long words split. Drop the spacing first,
     then take a quarter off the book's own size, and a little more on the
     smallest phones, where a wide system font still split a long word.
     Widths follow the chosen font size. */
  @media (max-width: ${session.fontSize * 28}px) { h1 { letter-spacing: normal !important; } }
  @media (max-width: ${session.fontSize * 22}px) { h1 { zoom: 0.75; } }
  @media (max-width: ${session.fontSize * 18}px) { h1 { zoom: 0.7; } }
  ${PLAIN_PROSE} {
    margin: 0 0 1em !important;
    text-indent: 0 !important;
    font-size: inherit !important;
    line-height: inherit !important;
  }
  p.p2 { margin-top: 2em !important; }`;
    const override = `
<style>
  :root { color-scheme: ${session.theme === 'dark' ? 'dark' : 'light'}; }
  html, body { background: ${t.bg} !important; color: ${t.fg} !important; }
  body {
    font-family: ${ff} !important;
    font-size: ${session.fontSize}px !important;
    line-height: 1.7${own};
    max-width: ${session.maxWidth}rem${own};
    margin: 0 auto${own};
    padding: 2rem 1.5rem 4rem${own};
  }${prose}
  /* Inherit the body font down into headings + lists + tables
     so a Calibre export's "font-family: serif" on <h1> doesn't
     fight the user's choice. */
  h1, h2, h3, h4, h5, h6, p, li, blockquote, span, div, em, strong,
  td, th, dt, dd { font-family: inherit !important; }
  img { max-width: 100%; height: auto; }
  p { margin: 0 0 1em; }
  h1, h2, h3 { line-height: 1.25; }
  /* Only real links: a book's bare <a id> anchor often ends up wrapped
     around whole paragraphs. */
  a[href] { color: ${t.link}; }
  ::selection { background: ${t.selection}; }
</style>`;
    const headRe = /<head[^>]*>/i;
    if (headRe.test(raw)) return raw.replace(headRe, (m) => m + override);
    return override + raw;
  }

  function fontFamilyStack(f: string): string {
    switch (f) {
      case 'serif':
        return '"Iowan Old Style", "Palatino Linotype", "Book Antiqua", Palatino, Georgia, "Times New Roman", serif';
      case 'mono':
        return '"JetBrains Mono", "Fira Code", "SF Mono", Menlo, Consolas, monospace';
      case 'system':
      default:
        return 'system-ui, -apple-system, "Segoe UI", Roboto, "Helvetica Neue", Arial, sans-serif';
    }
  }

  function themeTokens(theme: string) {
    switch (theme) {
      case 'light':
        return { bg: '#ffffff', fg: '#1a1a1a', link: '#1a73e8', selection: '#ffeb3b66' };
      case 'sepia':
        return { bg: '#f4ecd8', fg: '#3b2f1d', link: '#8b5e34', selection: '#d4af3766' };
      case 'dark':
      default:
        return { bg: '#1a1a1a', fg: '#d8d8d8', link: '#8ab4f8', selection: '#5a4a1066' };
    }
  }

  function onKey(e: KeyboardEvent) {
    const t = e.target as HTMLElement | null;
    if (t && (t.tagName === 'INPUT' || t.tagName === 'TEXTAREA' || t.isContentEditable)) return;
    if (e.metaKey || e.ctrlKey || e.altKey) return;
    // stopPropagation, not just preventDefault (#885): AssetPlaylist
    // listens for ← / → on `window` to flip between sibling posts. This
    // listener is on `document`, which bubbles first, so claiming the
    // key here keeps the reader's chapter turn from also changing the
    // post. Same ownership rule as AssetViewer.handleKey: the reader
    // owns the arrows because it acts on them.
    if (e.key === 'ArrowLeft') { e.preventDefault(); e.stopPropagation(); flushScroll(); session.goPrev(); }
    else if (e.key === 'ArrowRight') { e.preventDefault(); e.stopPropagation(); flushScroll(); session.goNext(); }
  }

  // Read a loaded chapter window's scroll position (0 when it is gone).
  function scrollOf(w: Window): number {
    try {
      // scrollY for windows that scroll naturally; the EPUB body
      // sets max-width via our wrapper so the document scrolls.
      return Math.round(w.scrollY ?? w.document.documentElement.scrollTop ?? 0);
    } catch {
      return 0;
    }
  }

  // Throttled persist, fires at most every 250 ms while the user drags
  // the scrollbar / hits PgDn. It persists the frame it was scheduled
  // for, and only while that frame is still the loaded one.
  function schedulePersistScroll() {
    if (scrollTimer) return;
    const f = frame;
    if (!f) return;
    scrollTimer = setTimeout(() => {
      scrollTimer = undefined;
      // Only the same, still connected frame: a dead document reads 0,
      // which would erase the chapter's saved position.
      if (frame === f && f.el.isConnected) session.setScroll(f.idx, scrollOf(f.win));
    }, 250);
  }

  // Synchronous persist before the reader navigates: the LOADED
  // chapter's position, under its own index.
  function flushScroll() {
    if (scrollTimer) { clearTimeout(scrollTimer); scrollTimer = undefined; }
    // Only a frame still on screen has a position (an error view
    // replaces the iframe; its window then reads 0).
    if (frame && frame.el.isConnected) session.setScroll(frame.idx, scrollOf(frame.win));
  }

  // Let go of the loaded frame: a scroll the reader made (a pending
  // throttle) is written under that frame's own chapter first, then its
  // listener goes. Nothing of it can reach a new or aborted chapter.
  function releaseFrame() {
    const f = frame;
    if (!f) return;
    if (scrollTimer) {
      clearTimeout(scrollTimer);
      scrollTimer = undefined;
      if (f.el.isConnected) session.setScroll(f.idx, scrollOf(f.win));
    }
    try { f.win.removeEventListener('scroll', f.onScroll); } catch { /* ignore */ }
    frame = null;
  }

  // Put new content (or none) in the iframe. The same chapter with the
  // same markup is a no-op: the loaded document and its binding stay.
  // Anything else releases the old frame (still loaded at this point)
  // and bumps the generation, so the keyed iframe is a new element with
  // a new document, which binds when it loads.
  function setShown(idx: number, wrapped: string | null) {
    if (idx === shownIdx && wrapped === chapterHTML) return;
    // A re-wrap of the chapter on screen keeps its live scroll.
    carryScroll = idx === shownIdx && frame && frame.idx === idx && frame.el.isConnected ? scrollOf(frame.win) : 0;
    releaseFrame();
    shownIdx = idx;
    chapterHTML = wrapped;
    shownGen++;
  }

  // Bind restore + scroll listening to the document that just loaded,
  // and only if it is the current generation's: a late load from a
  // replaced iframe is ignored.
  function onFrameLoad(el: HTMLIFrameElement) {
    try {
      const gen = Number(el.dataset.gen);
      const w = el.contentWindow;
      if (gen !== shownGen || shownIdx < 0 || !w) return;
      releaseFrame();
      const idx = shownIdx;
      const onScroll = () => schedulePersistScroll();
      frame = { idx, gen, el, win: w, onScroll };
      // A re-wrap restores the position it carried; otherwise this
      // chapter's saved position (if any).
      const restore = carryScroll > 0 ? carryScroll : (session.scrollByChapter[idx] ?? 0);
      carryScroll = 0;
      if (restore > 0) {
        // Defer one frame so the iframe's layout is settled —
        // setting scrollY before paint scrolls a zero-height
        // doc and the value gets lost.
        requestAnimationFrame(() => {
          try { if (frame?.gen === gen && frame.idx === idx && frame.el === el && el.isConnected) w.scrollTo(0, restore); } catch { /* ignore */ }
        });
      }
      w.addEventListener('scroll', onScroll, { passive: true });
    } catch { /* cross-origin shouldn't happen on srcdoc — ignore */ }
  }

  onMount(() => {
    controller.kind = 'ebook';
    controller.hasTimeline = false;
    controller.totalFrames = 0;
    controller.fps = 0;
    controller.duration = 0;
    controller.playing = false;
    controller.spritesUrl = null;
    controller.spritesVttUrl = null;
    controller.formatAnchor = () => '';
    controller.play = () => {};
    controller.pause = () => {};
    controller.togglePlay = () => {};
    controller.seekToFrame = () => {};
    controller.stepFrames = () => {};
    controller.setRate = () => {};
    document.addEventListener('keydown', onKey);
    void session.loadSpine();
  });
  onDestroy(() => {
    document.removeEventListener('keydown', onKey);
    // Supersede any chapter load still in flight, and settle the
    // loaded frame's scroll under its own chapter.
    loadTicket++;
    loadAbort?.abort();
    loadAbort = null;
    releaseFrame();
  });

  // Re-fetch chapter on session.currentIdx change (driven by ← /
  // → here OR by goTo() from the EbookTool side panel).
  $effect(() => {
    if (!session.spineLoading && !session.spineError && session.spine.length > 0) {
      const idx = session.currentIdx;
      untrack(() => void loadChapter(idx));
    }
  });

  // Re-render chapter HTML (re-wrap) when font/theme change so
  // the iframe picks up the new styling without a chapter refetch.
  $effect(() => {
    void session.fontSize;
    void session.theme;
    void session.fontFamily;
    void session.maxWidth;
    // Re-wrap the last served chapter. No refetch: refetching here
    // fetched every chapter twice (this effect also tracked
    // chapterHTML) and would rerun the opening.
    untrack(() => {
      // Same chapter (shownIdx), restyled: never the pending target.
      if (rawChapter !== null && chapterHTML) setShown(shownIdx, wrapForIframe(rawChapter));
    });
  });

  $effect(() => {
    controller.hudExtra = session.spine.length > 0
      ? `${session.currentIdx + 1} / ${session.spine.length}`
      : '';
  });

  const activeLabel = $derived(session.spine[session.currentIdx]?.label ?? '');
</script>

<div class="relative flex h-full w-full flex-col bg-surface text-fg">
  <!-- Top bar: prev / TOC / next. Always visible so the user has
       deterministic navigation; iframe scroll happens beneath. -->
  <div class="flex shrink-0 items-center gap-2 border-b border-border bg-surface-elevated px-3 py-1.5 text-sm">
    <button
      type="button"
      onclick={() => { flushScroll(); session.goPrev(); }}
      disabled={session.currentIdx <= 0}
      class="rounded p-1.5 text-fg-muted hover:bg-white/10 hover:text-fg disabled:opacity-30 disabled:hover:bg-transparent"
      title="Previous chapter (←)"
      aria-label="Previous chapter"
    >
      <svg xmlns="http://www.w3.org/2000/svg" width="14" height="14" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round"><path d="m15 18-6-6 6-6"/></svg>
    </button>
    <div class="relative flex-1">
      <button
        type="button"
        onclick={() => (tocOpen = !tocOpen)}
        disabled={session.spine.length === 0}
        class="flex w-full items-center justify-between rounded px-2 py-1 text-left hover:bg-white/5 disabled:opacity-50"
        title="Chapter picker"
      >
        <span class="truncate">{activeLabel || (session.spineLoading ? 'Loading…' : 'No chapters')}</span>
        <span class="ml-2 shrink-0 font-mono text-xs text-fg-muted">{session.spine.length > 0 ? `${session.currentIdx + 1} / ${session.spine.length}` : ''}</span>
      </button>
      {#if tocOpen && session.spine.length > 0}
        <button
          type="button"
          class="fixed inset-0 z-10 cursor-default bg-transparent"
          onclick={() => (tocOpen = false)}
          aria-label="Close TOC"
        ></button>
        <div class="absolute left-0 right-0 top-full z-20 mt-1 max-h-80 overflow-y-auto rounded border border-border bg-surface-elevated shadow-2xl">
          {#each session.spine as e (e.idx)}
            <button
              type="button"
              onclick={() => { flushScroll(); session.goTo(e.idx); tocOpen = false; }}
              class={`flex w-full items-center justify-between px-3 py-1.5 text-left text-sm hover:bg-surface ${e.idx === session.currentIdx ? 'text-accent' : 'text-fg'}`}
            >
              <span class="truncate">{e.label}</span>
              <span class="ml-2 shrink-0 font-mono text-xs text-fg-muted">{e.idx + 1}</span>
            </button>
          {/each}
        </div>
      {/if}
    </div>
    <button
      type="button"
      onclick={() => { flushScroll(); session.goNext(); }}
      disabled={session.currentIdx >= session.spine.length - 1}
      class="rounded p-1.5 text-fg-muted hover:bg-white/10 hover:text-fg disabled:opacity-30 disabled:hover:bg-transparent"
      title="Next chapter (→)"
      aria-label="Next chapter"
    >
      <svg xmlns="http://www.w3.org/2000/svg" width="14" height="14" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round"><path d="m9 18 6-6-6-6"/></svg>
    </button>
  </div>

  <div class="relative flex-1 overflow-hidden bg-surface">
    {#if session.spineLoading}
      <div class="flex h-full w-full items-center justify-center text-sm text-fg-muted">
        <p>Loading EPUB…</p>
      </div>
    {:else if session.spineError}
      <div class="flex h-full w-full items-center justify-center p-8 text-center text-sm text-danger">
        <p>Couldn't open EPUB: {session.spineError}</p>
      </div>
    {:else if session.chapterError}
      <div class="flex h-full w-full items-center justify-center p-8 text-center text-sm text-danger">
        <p>Couldn't load chapter: {session.chapterError}</p>
      </div>
    {:else if noReadablePages}
      <div class="flex h-full w-full items-center justify-center p-8 text-center text-sm text-fg-muted" data-testid="epub-no-readable-pages">
        <p>This EPUB has no pages with content to show.</p>
      </div>
    {:else if !chapterHTML && session.chapterLoading}
      <div class="flex h-full w-full items-center justify-center text-sm text-fg-muted">
        <p>Loading chapter…</p>
      </div>
    {:else if chapterHTML}
      {#key shownGen}
        <iframe
          data-gen={shownGen}
          onload={(e) => onFrameLoad(e.currentTarget as HTMLIFrameElement)}
          title={asset.title || 'EPUB chapter'}
          srcdoc={chapterHTML}
          sandbox="allow-same-origin"
          class="h-full w-full border-0 bg-transparent"
        ></iframe>
      {/key}
      {#if session.chapterLoading}
        <div class="pointer-events-none absolute right-3 top-3 rounded bg-black/60 px-2 py-1 text-xs text-white">Loading…</div>
      {/if}
    {/if}
  </div>
</div>
