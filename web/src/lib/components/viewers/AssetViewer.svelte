<!-- SPDX-License-Identifier: AGPL-3.0-only -->
<!-- Copyright (C) 2026 Kenneth Blossom -->
<script lang="ts" module>
  /** THE phone-viewer predicate (#1829), shared by the viewer and the
   *  playlist layout around it, so the two can never disagree about
   *  which layout is on screen.
   *
   *  Phone means the layout cannot spare the docked inspector's width:
   *    - a narrow viewport (below Tailwind's `md`, 768px), any pointer; or
   *    - a short viewport with a coarse pointer: a phone turned to
   *      landscape (844x390) is wide but has no height for both.
   *  Pointer capability and viewport size only; no user-agent sniffing.
   *  A tablet in portrait (768+ wide) keeps the docked panel. */
  export const PHONE_VIEWER_QUERY = '(max-width: 767px), (pointer: coarse) and (max-height: 500px)';

  /** A short viewport (#1834): a phone in landscape, a short window. The
   *  playlist gives an audio member's canvas back some of the thumbnail
   *  strip's height there (display only), so a caption and the seek strip
   *  both fit. */
  export const SHORT_VIEWER_QUERY = '(max-height: 420px)';

  class ViewerMatch {
    matches = $state(false);
    constructor(query: string) {
      if (typeof window === 'undefined' || typeof window.matchMedia !== 'function') return;
      const mql = window.matchMedia(query);
      this.matches = mql.matches;
      // App-lifetime singleton: one listener for every viewer mount.
      mql.addEventListener('change', (e) => (this.matches = e.matches));
    }
  }
  /** Reactive: read `phoneViewer.matches` inside markup or an effect. */
  export const phoneViewer = new ViewerMatch(PHONE_VIEWER_QUERY);
  /** Reactive: read `shortViewer.matches` inside markup or an effect. */
  export const shortViewer = new ViewerMatch(SHORT_VIEWER_QUERY);
  /** Reactive: no room on the header's one slim row (#1828) for the
   *  playlist's Assets group (#513) beside the title and the actions. */
  export const narrowViewer = new ViewerMatch('(max-width: 479px)');
</script>

<script lang="ts">
  // Universal asset viewer — one shell for image / video / PDF /
  // audio / 3D / sequence. The shell owns chrome (HUD, scrubber,
  // transport bar, fullscreen, hotkeys, jump-to-frame, pan + zoom)
  // and delegates the actual surface to a per-kind <ViewBody>
  // component that writes into a shared ViewController.
  //
  // Why this shape: when annotations (1.18.B-6) and presentation
  // rooms (1.18.B-5) land, they wire to the shell ONCE; every kind
  // of asset gets them for free.

  import { onMount, onDestroy, tick, untrack, type Snippet } from 'svelte';
  import type { TimelineAddressing, ViewController } from './controller';
  import {
    defaultController,
    formatElapsed,
    isLayeredWorkExt,
    kindForAsset,
    parseElapsedTime,
    stepUnits,
    timeStepSeconds,
  } from './controller';
  import ImageView from './ImageView.svelte';
  import MediaView from './MediaView.svelte';
  import ModelView from './ModelView.svelte';
  import PDFView from './PDFView.svelte';
  import FontView from './FontView.svelte';
  import EpubView from './EpubView.svelte';
  import DocView from './DocView.svelte';
  import AudiobookView from './AudiobookView.svelte';
  import ArchiveView from './ArchiveView.svelte';
  import SpriteCanvas from './SpriteCanvas.svelte';
  import { createSpriteSession, type SpriteSessionInstance } from '$lib/sprite/session.svelte';
  import { createEbookSession, type EbookSessionInstance } from '$lib/ebook/session.svelte';
  import { createModelSession, type ModelSessionInstance } from '$lib/3d/session.svelte';
  import { createDocSession, type DocSessionInstance } from '$lib/doc/session.svelte';
  import { createAudiobookSession, type AudiobookSessionInstance } from '$lib/audiobook/session.svelte';
  import { createArchiveSession, type ArchiveSessionInstance } from '$lib/archive/session.svelte';
  import type { WhiteboardSession } from '$lib/whiteboard/session.svelte';
  import PlaceholderView from './PlaceholderView.svelte';
  import ViewerMenuBar from './ViewerMenuBar.svelte';
  import Menu from '$components/Menu.svelte';
  import ToolPanelShell from './ToolPanelShell.svelte';
  import Modal from '$components/Modal.svelte';
  import { t } from '$stores/lang.svelte';
  import Img2ImgPopover from './Img2ImgPopover.svelte';
  import { TOOLS } from './tools/registry';
  import type { ToolContext, ToolDef } from './tools/contract';

  // Native + three-loader 3D paths we ship today. Other 3D
  // extensions (mview, blend, mb, ma, max, usd*) fall through to
  // the placeholder until 1.18.B-10/11 ship dedicated paths.
  // 'mview' is here too — ModelView routes that one to marmoset.js
  // instead of the three.js stack.
  const SUPPORTED_3D = new Set(['glb', 'gltf', 'fbx', 'obj', 'mview']);

  // Shared shape lives in controller.ts so every view body sees
  // the exact same Asset and TS can prop-bind without drift.
  type Asset = import('./controller').ViewAsset;

  interface Props {
    asset: Asset;
    /** True when this viewer is the focused slide. Hotkeys + autoplay
        only fire for the focused viewer so two carousel slides don't
        fight for the keyboard. */
    active?: boolean;
    /** Centered title bar content. Threaded to ViewerMenuBar to
        replace the default filename strip in the title bar (post
        hosts use this for "title — by author"). */
    titleSlot?: Snippet;
    /** The host's previous / next asset group (#513), threaded to the
        header. Set only when there is more than one asset. */
    assetNav?: Snippet;
    /** The same group as a bar of its own right under the header, for a
        screen too narrow for it on the header's row. The host sets one
        or the other. */
    assetNavBar?: Snippet;
    /** Extra Tips rows rendered below the active tool's Tips in
        the shell footer. Hosts use this for nav shortcuts (A/D
        within-playlist, ←/→ sibling-nav) that aren't owned by any
        specific tool. */
    extraTips?: Snippet;
    /** Host-injected tools that merge into the registry at shell
        mount. Hosts that own richer surfaces (PostHost has post
        details with likes / comments / cover-picker) register
        their own ToolDef with the appropriate order. The built-in
        Details tool stays in the dropdown alongside — the user
        picks which surface they want from the dropdown. */
    customTools?: ToolDef[];
    /** Whiteboard session — wired by hosts that mount a whiteboard
        surface (post-anchored today; any asset eventually). Passed
        through into the ToolContext so the WhiteboardTool body
        picks it up. */
    whiteboardSession?: WhiteboardSession;
    /** Host hook bag forwarded to every tool via ToolContext.
        Conventions:
          - `hostHooks.whiteboard`: { saving, saveError, onSave,
            onClose, compact, onToggleCompact } consumed by
            WhiteboardTool.
          - `hostHooks.details`: free-form host-specific surface
            for custom DetailsTool bodies.
        Other tools that want host integration claim their own
        namespace key. */
    hostHooks?: Record<string, unknown>;
    /** Overlay rendered ABOVE the asset canvas (between the asset
        and the annotation layer) so tool surfaces — whiteboard,
        annotations — can paint over the asset without hiding the
        sidebar or top toolbar. The host gets a positioned canvas
        area to fill. Rendered inside the same container the asset
        sits in; absolute-position it to `inset-0` to take the
        whole canvas region. */
    canvasOverlay?: Snippet;
    /** Window-chrome state. When true the host's dialog covers the
        whole viewport; when false it sits inside the host's chrome.
        The shell owns the dialog mode — the viewer just renders the
        restore / maximize icon and fires onToggleMaximize. */
    maximized?: boolean;
    onToggleMaximize?: () => void;
    /** Bindable pane open/closed state so the host can persist the
        user's preference in its own localStorage. Default open. */
    paneCollapsed?: boolean;
    /** Bindable compact-rail state for tools that opt in
        (Whiteboard). Shell shrinks the aside to ~3.5rem and the
        tool body switches to its icon-rail layout. */
    paneCompact?: boolean;
    /** Optional close handler. When set, ViewerMenuBar shows a close
        button in the window-controls zone *and* a "Close" entry in
        the File menu. Hosts that own their own close affordance
        (a fullscreen non-dialog page, e.g.) omit this. */
    onClose?: () => void;
    /** Optional per-asset action hooks. Each enables the
        corresponding ViewerMenuBar item; without a hook the item
        stays disabled / hidden depending on the menu. Host typically
        opens its own modal (TagsEditor / MetadataEditor / etc.) for
        the assetId the cursor is on.

        `onAddToCollection` was one of these until #1185 — see
        ViewerMenuBar, which no longer has an item for it to enable. */
    onRecreatePreviews?: () => void;
    onEditTags?: () => void;
    onEditMetadata?: () => void;
    onDownloadVariant?: () => void;
    onShareAsset?: () => void;
    onDeleteAsset?: () => void;
    /** Read-only mirror of the mounted body's timeline addressing
        (#729): `'time'` for a video without proven frame timing. Hosts
        bind it to label their own shortcut rows (the playlist legend)
        with the same rule the viewer acts on. */
    addressing?: TimelineAddressing;
  }

  let {
    asset,
    active = true,
    titleSlot,
    assetNav,
    assetNavBar,
    extraTips,
    customTools = [],
    whiteboardSession,
    hostHooks,
    canvasOverlay,
    maximized = false,
    onToggleMaximize,
    paneCollapsed = $bindable(false),
    paneCompact = $bindable(false),
    onClose,
    onRecreatePreviews,
    onEditTags,
    onEditMetadata,
    onDownloadVariant,
    onShareAsset,
    onDeleteAsset,
    addressing = $bindable('frames'),
  }: Props = $props();

  // Derived: is whiteboard mode currently active? Source-of-truth
  // is the session existing. The selection-orchestration effect
  // below uses this to decide whether to fire onActivate / onClose.
  const whiteboardOpen = $derived(!!whiteboardSession);

  // User-driven "treat this as a sprite" override. Lets the user
  // open SpriteCanvas's slicer + playback tools on any raster
  // image, not just assets explicitly classified as Sprite. Resets
  // when the mounted asset changes — the override is per-view-
  // session, not persisted on the asset.
  let spriteOverride = $state(false);
  let lastAssetIdForSprite = '';
  $effect(() => {
    if (asset.id !== lastAssetIdForSprite) {
      lastAssetIdForSprite = asset.id;
      spriteOverride = false;
    }
  });
  const detectedKind = $derived(kindForAsset(asset));
  const kind = $derived(spriteOverride && detectedKind === 'image' ? 'sprite' : detectedKind);

  // #1828 — Generate variation (AI) is an image-only action, offered from
  // More. Never for a withheld asset (the playlist does not mount this
  // viewer for one; the check keeps the rule local). Closed whenever the
  // asset changes, so the next member never opens with the form up.
  // #1835: not for a layered work file (Krita / OpenRaster) either. It is
  // `image` kind only so its saved canvas shows; variation expects an
  // original it can read as an image, which a .kra / .ora is not.
  const canGenerateVariation = $derived(kind === 'image' && !asset.restricted && !isLayeredWorkExt(asset.file_extension));
  let img2imgOpen = $state(false);
  $effect(() => {
    void asset.id;
    img2imgOpen = false;
  });

  // The pane shows whenever the registry + host-injected tools
  // have at least one available entry for this asset. Built-in
  // tools (Details) are always available, so the pane shows for
  // every non-placeholder kind. The shell handles the collapse-
  // to-rail state internally.
  // Side panel always shows — Details tool is unconditionally
  // available, so even placeholder-kind assets (formats with no
  // viewer body, formats whose preview pipeline hasn't run yet)
  // get the metadata + download link surface. Hiding the panel
  // left those assets with no chrome to act on.
  const paneEnabled = true;
  // Auto-expand once when a sprite or 3D kind comes into view so
  // the user sees the dedicated tool immediately. Only force-open
  // on the transition INTO a tools kind; the user can re-collapse.
  // A 3D file ModelView can draw; the rest show the placeholder.
  const modelSupported = $derived(
    detectedKind === '3d' && SUPPORTED_3D.has((asset.file_extension || '').toLowerCase().replace(/^\./, '')),
  );
  const kindHasRichTools = $derived(kind === 'sprite' || kind === '3d' || kind === 'doc' || kind === 'ebook' || kind === 'audiobook' || kind === 'archive');
  let hadRichToolsKind = false;
  $effect(() => {
    // Not on a phone (#1829): there is no docked pane to open there, and
    // flipping the DESKTOP preference just because a tools kind came into
    // view on a phone would rewrite it behind the user's back.
    if (kindHasRichTools && !hadRichToolsKind && paneCollapsed && !phoneViewer.matches) {
      paneCollapsed = false;
    }
    hadRichToolsKind = kindHasRichTools;
  });
  const paneOpen = $derived(paneEnabled && !paneCollapsed);

  // ── #1829: phone layout ─────────────────────────────────────────────
  // On a phone the preview is full width and the inspector is a sheet
  // over it, opened from the header's Details action. The sheet's open
  // state is its own and is never persisted: it starts closed whatever
  // the desktop preference says, and opening, closing or rotating never
  // writes paneCollapsed, paneCompact or the active tool. Leaving the
  // phone layout closes it; the docked pane then shows exactly as the
  // desktop preference left it.
  const phone = $derived(phoneViewer.matches);
  let detailsSheetOpen = $state(false);
  $effect(() => {
    if (!phone) detailsSheetOpen = false;
  });
  // WHICH body the sheet shows, kept apart from `activeToolId` (C1). The
  // header's Details action always shows Details (the host's replacement
  // on a post, which registers under the same id), whatever specialist
  // is selected or saved; More shows the tool it picked. Neither touches
  // the selected canvas tool or any desktop preference by itself.
  let sheetToolId = $state('details');
  function openDetailsSheet() {
    sheetToolId = 'details';
    detailsSheetOpen = true;
  }
  const sheetToolLabel = $derived.by(() => {
    const tool = availableTools.find((x) => x.id === sheetToolId);
    if (!tool) return '';
    return tool.labelFn ? tool.labelFn(toolCtx) : tool.label;
  });

  function togglePane() {
    paneCollapsed = !paneCollapsed;
  }
  // A fresh sprite session per mounted asset. Both SpriteCanvas
  // (in the canvas area) and SpriteToolPanel (in the outer right
  // pane) read + write through this same object — change cell
  // width in the panel and the canvas re-slices instantly. The
  // session is rebuilt whenever the asset changes so navigating
  // between sprites doesn't bleed slicer / playhead state.
  let spriteSession = $state<SpriteSessionInstance | null>(null);
  let lastAssetIdForSession = '';
  $effect(() => {
    if (kind === 'sprite' && asset.id !== lastAssetIdForSession) {
      lastAssetIdForSession = asset.id;
      spriteSession = createSpriteSession({ assetId: asset.id });
    } else if (kind !== 'sprite' && spriteSession) {
      spriteSession = null;
      lastAssetIdForSession = '';
    }
  });

  // Ebook session — same per-asset rebuild pattern. EpubView reads
  // / writes currentIdx + chapter state; the EbookTool's side-panel
  // body binds the same instance for TOC / search / bookmarks /
  // reading settings.
  let ebookSession = $state<EbookSessionInstance | null>(null);
  let lastAssetIdForEbook = '';
  $effect(() => {
    if (kind === 'ebook' && asset.id !== lastAssetIdForEbook) {
      lastAssetIdForEbook = asset.id;
      ebookSession = createEbookSession({ assetId: asset.id });
    } else if (kind !== 'ebook' && ebookSession) {
      ebookSession = null;
      lastAssetIdForEbook = '';
    }
  });

  // Model session — same per-asset rebuild pattern. ModelView reads
  // / writes camera + env + lighting state; the ModelTool side panel
  // binds the same instance for the rich 3D viewer surface.
  let modelSession = $state<ModelSessionInstance | null>(null);
  let lastAssetIdForModel = '';
  $effect(() => {
    if (kind === '3d' && asset.id !== lastAssetIdForModel) {
      lastAssetIdForModel = asset.id;
      modelSession = createModelSession({ assetId: asset.id });
    } else if (kind !== '3d' && modelSession) {
      modelSession = null;
      lastAssetIdForModel = '';
    }
  });

  // Doc session — same per-asset rebuild for txt / md / code files.
  // DocView reads + writes through it for CodeMirror state; the
  // DocTool side panel binds the same instance for reading prefs /
  // outline / find / bookmarks / stats.
  let docSession = $state<DocSessionInstance | null>(null);
  let lastAssetIdForDoc = '';
  $effect(() => {
    if (kind === 'doc' && asset.id !== lastAssetIdForDoc) {
      lastAssetIdForDoc = asset.id;
      docSession = createDocSession({ assetId: asset.id });
    } else if (kind !== 'doc' && docSession) {
      docSession = null;
      lastAssetIdForDoc = '';
    }
  });

  // Audiobook session — per-asset rebuild for .m4b / asset_type=11.
  // AudiobookView reads + writes through it for playback state;
  // the AudiobookTool side panel binds the same instance for the
  // chapter list / speed / sleep timer / bookmarks.
  let audiobookSession = $state<AudiobookSessionInstance | null>(null);
  let lastAssetIdForAudiobook = '';
  $effect(() => {
    if (kind === 'audiobook' && asset.id !== lastAssetIdForAudiobook) {
      lastAssetIdForAudiobook = asset.id;
      audiobookSession = createAudiobookSession({ assetId: asset.id });
    } else if (kind !== 'audiobook' && audiobookSession) {
      audiobookSession = null;
      lastAssetIdForAudiobook = '';
    }
  });

  // Archive session — per-asset rebuild for .zip / .tar / .tar.gz
  // and the rest of the archive family. ArchiveView renders the
  // file tree + entry preview; the ArchiveTool side panel reads
  // the same instance for Stats / filter helpers.
  let archiveSession = $state<ArchiveSessionInstance | null>(null);
  let lastAssetIdForArchive = '';
  $effect(() => {
    if (kind === 'archive' && asset.id !== lastAssetIdForArchive) {
      lastAssetIdForArchive = asset.id;
      archiveSession = createArchiveSession({ assetId: asset.id });
    } else if (kind !== 'archive' && archiveSession) {
      archiveSession = null;
      lastAssetIdForArchive = '';
    }
  });
  // The Tools-menu "Slice as sprite" entry only makes sense for
  // PNGs. Sprite sheets in the wild are essentially all PNG (lossless
  // + alpha); JPG/WEBP/etc. images may be photos / illustrations
  // where treating them as a sliced grid would be nonsense. Locking
  // to .png keeps the menu item out of users' way except where it
  // actually applies.
  const canOverrideToSprite = $derived(
    detectedKind === 'image'
    && (asset.file_extension?.toLowerCase().replace(/^\./, '') === 'png'),
  );
  let controller = $state(defaultController());

  // ---- timeline addressing (#729, ADR 0076) ------------------------------
  // A time-addressed timeline (video until frame timing is proven) shows
  // elapsed media time and steps by relative time seeks. Its `fps` is an
  // internal 1000 units/second base, never a frame rate, so nothing below
  // may present a frame index, frame count or FPS for it.
  const timeAddressed = $derived(controller.hasTimeline && controller.addressing === 'time');
  $effect(() => {
    addressing = controller.addressing;
  });
  /** One step back (-1) or forward (+1): a frame (or the kind's unit), or
   *  on a time-addressed timeline a short or long time seek. Keys,
   *  transport buttons and the canvas wheel all go through this. */
  function step(dir: 1 | -1, long: boolean) {
    if (!seekAvailable) return;
    // Frame review (#729): the same controls step exact SOURCE frames.
    if (reviewing && controller.frameReview) {
      controller.frameReview.step(dir * (long ? 10 : 1));
      return;
    }
    controller.stepFrames(dir * stepUnits(controller, long, dir));
  }
  // Frame review (#729, #1836): offered by the body (MediaView) only for a
  // plausible original MP4. While it is opening or active, step controls,
  // arrow keys and the wheel step source frames; Play and time seeks leave
  // it (MediaView ends the session).
  const frameReview = $derived(controller.frameReview);
  const reviewing = $derived(frameReview?.state === 'active' || frameReview?.state === 'opening');
  function toggleFrameReview() {
    const rv = controller.frameReview;
    if (!rv) return;
    if (rv.state === 'active' || rv.state === 'opening') rv.exit();
    else rv.enter();
  }

  // ---- direct frame counter (#729) --------------------------------------
  // For a plausible exact source the transport shows a Go to frame control
  // beside the clock, even with review off. Activated, it becomes a labelled
  // field: a whole frame number (0-based, as the source counts) and Enter
  // goes there through the review capability, which opens exact review
  // lazily with that frame first. Nothing is fetched until a valid submit.
  let frameEditing = $state(false);
  let frameDraft = $state('');
  let frameError = $state<string | null>(null);
  let frameInputEl: HTMLInputElement | undefined = $state();
  let frameOpenerEl: HTMLButtonElement | undefined = $state();
  let frameEditorEl: HTMLElement | undefined = $state();
  let frameErrorEl: HTMLElement | undefined = $state();
  /** Advanced by every submit, a fresh edit and another asset, so only the
   *  newest submit may report back. */
  let frameSubmitSeq = 0;

  /** Strict: base-10 digits only (surrounding spaces ignored), a safe
   *  integer. No sign, fraction or exponent. */
  function parseFrameNumber(s: string): number | null {
    const v = s.trim();
    if (!/^[0-9]+$/.test(v)) return null;
    const n = Number(v);
    return Number.isSafeInteger(n) ? n : null;
  }

  async function openFrameEdit(draft = '', error: string | null = null) {
    frameDraft = draft;
    frameError = error;
    frameEditing = true;
    await tick();
    frameInputEl?.focus();
    frameInputEl?.select();
  }

  async function closeFrameEdit(focusOpener: boolean) {
    frameEditing = false;
    frameError = null;
    frameDraft = '';
    if (!focusOpener) return;
    await tick();
    frameOpenerEl?.focus();
  }

  async function submitFrame() {
    const fr = controller.frameReview;
    if (!fr) return;
    const k = parseFrameNumber(frameDraft);
    // Rejected input keeps the typed value and the focus.
    if (k === null) {
      frameError = t('viewer_menu.frame_error_format');
      return;
    }
    if (fr.frameCount !== null && k >= fr.frameCount) {
      frameError = t('viewer_menu.frame_error_range', { max: fr.frameCount - 1 });
      return;
    }
    const seq = ++frameSubmitSeq;
    const id = asset.id;
    const hash = asset.file_hash;
    const draft = frameDraft; // exactly what was submitted
    await closeFrameEdit(true);
    const res = await fr.goTo(k);
    if (seq !== frameSubmitSeq || asset.id !== id || asset.file_hash !== hash || controller.frameReview !== fr) return;
    // Bounds verified only now (the first open): show them with the value,
    // verbatim, as the synchronous checks do.
    if (res.kind === 'out_of_range') void openFrameEdit(draft, t('viewer_menu.frame_error_range', { max: res.max }));
  }

  function onFrameKey(e: KeyboardEvent) {
    // The field owns these keys: no viewer shortcut, no enclosing form.
    if (e.key === 'Enter') {
      e.preventDefault();
      e.stopPropagation();
      void submitFrame();
    } else if (e.key === 'Escape') {
      e.preventDefault();
      e.stopPropagation();
      void closeFrameEdit(true);
    }
  }

  function onFrameBlur() {
    // Leaving the field (Tab, a click elsewhere) is not a trap: an
    // untouched edit closes; a shown error stays readable.
    if (frameEditing && frameError === null) void closeFrameEdit(false);
  }

  // Another asset or file: no edit, error or late answer carries over.
  $effect(() => {
    void asset.id;
    void asset.file_hash;
    untrack(() => {
      frameSubmitSeq++;
      frameEditing = false;
      frameError = null;
      frameDraft = '';
    });
  });

  // Keep the error bubble inside the viewport (it sits above the field).
  $effect(() => {
    const el = frameErrorEl;
    const host = frameEditorEl;
    void frameError;
    if (!el || !host) return;
    el.style.left = '0px';
    const vw = document.documentElement.clientWidth;
    const h = host.getBoundingClientRect();
    const w = el.getBoundingClientRect().width;
    let left = 0;
    if (h.left + w > vw - 8) left = vw - 8 - w - h.left;
    if (h.left + left < 8) left = 8 - h.left;
    el.style.left = `${left}px`;
  });

  // ---- pan + zoom (shell-owned) -----------------------------------------

  let canvasEl: HTMLDivElement | undefined = $state();
  let containerEl: HTMLDivElement | undefined = $state();
  let zoom = $state(1);
  let panX = $state(0);
  let panY = $state(0);
  let dragging = $state(false);

  function onCanvasWheel(e: WheelEvent) {
    // 3D bodies own all input (orbit controls handle wheel-as-dolly
    // natively — the camera moves toward the model rather than the
    // viewport canvas scaling, which is the per-kind "pan/zoom on the
    // object, not the viewer" semantics 3D needs). Skip our outer
    // transform entirely.
    if (kind === '3d') return;
    // Font view has its own scroll + size-slider UX. Wheel-zooming
    // the whole pane would fight the user's scroll through the
    // specimen page and the in-view size control. Let the inner
    // overflow-auto handle the wheel.
    if (kind === 'font') return;
    // Sprite view owns its own integer-step zoom + scroll for the
    // canvas; outer wheel-zoom would smush the pixel-perfect rendering.
    if (kind === 'sprite') return;
    // Doc view (CodeMirror) owns wheel/select for scroll + drag-to-
    // mark and Cmd+wheel-zoom comes from the editor's own keymap.
    // Skip the shell's outer transform entirely.
    if (kind === 'doc') return;
    // Archive view (file tree + entry preview) scrolls inside both
    // panes — outer wheel-zoom would fight it.
    if (kind === 'archive') return;
    // Timeline kinds (video, audio, paged PDF later) treat plain wheel
    // as one frame's worth of scrub — the muscle memory for review
    // work. Ctrl/⌘ + wheel still zooms so the user can inspect a
    // single frame without losing the scrub gesture.
    if (controller.hasTimeline && !e.ctrlKey && !e.metaKey) {
      e.preventDefault();
      step(e.deltaY > 0 ? 1 : -1, false);
      return;
    }
    // Static kinds (image, font, PDF when we drop scroll-paged in a
    // later commit): wheel always zooms. No modifier required, no
    // "enter review mode first" gate — the user expects to inspect
    // the asset the moment it loads.
    e.preventDefault();
    const next = Math.max(1, Math.min(20, zoom * (e.deltaY > 0 ? 0.9 : 1.1)));
    if (canvasEl) {
      const rect = canvasEl.getBoundingClientRect();
      const cx = e.clientX - rect.left - rect.width / 2;
      const cy = e.clientY - rect.top - rect.height / 2;
      const factor = next / zoom;
      panX = cx - (cx - panX) * factor;
      panY = cy - (cy - panY) * factor;
    }
    zoom = next;
  }

  // Pending single-click toggle. We delay timeline-kind togglePlay()
  // by ~220ms so a quick second click resolves as a dblclick (review-
  // mode toggle) without also flipping play state. 220ms is the
  // browser-default dblclick interval on most platforms.
  let pendingClickTimer: ReturnType<typeof setTimeout> | undefined;

  function onCanvasMouseDown(e: MouseEvent) {
    if (e.button !== 0) return;
    // 3D bodies own all drag (orbit). Leave the outer transform alone.
    if (kind === '3d') return;
    // Font view is a scrollable specimen page, not a draggable
    // raster. Drag-to-pan would slide the whole page around like
    // an image, which reads as broken UX. Skip.
    if (kind === 'font') return;
    // Sprite view: scrollable canvas centred in the viewport;
    // drag-to-pan doesn't apply. Same reasoning as font.
    if (kind === 'sprite') return;
    // Doc view (CodeMirror) handles its own selection / drag-to-
    // select gestures. Outer pan/drag would fight the text-select
    // behaviour users expect from an editor surface.
    if (kind === 'doc') return;
    // Archive view owns its tree + preview pane click/drag.
    if (kind === 'archive') return;
    // Timeline kinds (video, audio) don't need pan/zoom — the wheel
    // already specialises to scrub frames, and the canvas surface is
    // a video frame or a waveform-with-cover, neither of which is a
    // scrollable / panable image. Dragging would slide the cover art
    // around like it's a static image, which reads as broken UX. We
    // still need the click-to-toggle-play gesture, so do that here
    // directly (no need to track movement when there's no pan to
    // arm); the 220 ms defer keeps double-click-to-review working.
    if (controller.hasTimeline) {
      pendingClickTimer = setTimeout(() => {
        controller.togglePlay();
        pendingClickTimer = undefined;
      }, 220);
      return;
    }
    const startX = e.clientX;
    const startY = e.clientY;
    const initialPanX = panX;
    const initialPanY = panY;
    dragging = false;
    const move = (mv: MouseEvent) => {
      const dx = mv.clientX - startX;
      const dy = mv.clientY - startY;
      if (!dragging && Math.hypot(dx, dy) > 4) dragging = true;
      if (dragging) {
        panX = initialPanX + dx;
        panY = initialPanY + dy;
      }
    };
    const up = () => {
      window.removeEventListener('mousemove', move);
      window.removeEventListener('mouseup', up);
      setTimeout(() => { dragging = false; }, 0);
    };
    window.addEventListener('mousemove', move);
    window.addEventListener('mouseup', up);
  }

  function resetView() {
    zoom = 1;
    panX = 0;
    panY = 0;
  }

  // The user's Reset view (header button, More, R). A 3D model's view
  // is its camera, so it is reset too (#1845). resetView() alone stays
  // the outer pan/zoom reset that zoom Fit and other callers use.
  function resetViewAction() {
    resetView();
    if (kind === '3d' && modelSession) modelSession.resetCamera();
  }

  // ── Tile mode (image / texture only) ───────────────────────────
  // Two states: off (single pan-zoomable image, default) and
  // tile (repeat across the full canvas, both directions, so the
  // user can preview seamless tileability). Driven by the 't'
  // hotkey + a small menubar button. Persisted per-tab in
  // localStorage so navigating to the next texture keeps the
  // user's last preference — they probably want to review a
  // batch of textures the same way. Only the 'image' kind exposes
  // it; for other kinds the menubar button is hidden and the
  // hotkey is a no-op (the stored state still survives so the
  // next image asset picks it up).
  type TileMode = 'off' | 'tile';
  const TILE_KEY = 'aa.viewer.tileMode';
  let tileMode = $state<TileMode>('off');
  const canTile = $derived(kind === 'image');
  onMount(() => {
    try {
      if (localStorage.getItem(TILE_KEY) === 'tile') tileMode = 'tile';
    } catch { /* ignore */ }
  });
  $effect(() => {
    try {
      localStorage.setItem(TILE_KEY, tileMode);
    } catch { /* ignore */ }
  });
  function toggleTileMode() {
    if (!canTile) return;
    tileMode = tileMode === 'off' ? 'tile' : 'off';
  }

  // setZoom keeps the visual centre stable while changing scale —
  // same arithmetic the wheel handler uses, factored out so the
  // tools panel's zoom-preset buttons land consistently with the
  // wheel gesture (no jump-to-corner surprises).
  function setZoom(next: number) {
    const clamped = Math.max(0.05, Math.min(20, next));
    if (canvasEl) {
      const factor = clamped / zoom;
      panX = panX * factor;
      panY = panY * factor;
    }
    zoom = clamped;
  }

  // Zoom presets, offered from the header's More menu (#1831; they used
  // to sit in the Details body). Fit is resetView(), which also recentres
  // the pan; the percentages go through setZoom() like the wheel, and
  // stay relative to fit (zoom=1 is the scale-to-fit the inset-0 wrapper
  // already gives). No preference: like the wheel, it resets per asset.
  const zoomPresets = $derived<Array<{ label: string; factor: number | null }>>([
    { label: t('viewer_menu.zoom_fit'), factor: null },
    { label: '50%', factor: 0.5 },
    { label: '100%', factor: 1 },
    { label: '200%', factor: 2 },
    { label: '400%', factor: 4 },
  ]);
  function applyZoomPreset(factor: number | null) {
    if (factor === null) resetView();
    else setZoom(factor);
  }
  // Only where the media actually renders inside the pan/zoom wrapper
  // below: a raster image (not tiled, with a servable preview), video or
  // audio, or a PDF. Never for a withheld or file-less row, and never
  // for kinds that own their own zoom or layout (3D orbit, sprite,
  // tiled image, font, document, ebook, audiobook, archive) or that fall
  // back to a placeholder.
  // Whether the WRAPPED image (the non-tiled ImageView below) has a real
  // image on screen: ImageView owns that answer, including a decode
  // failure after metadata said a preview exists. Reset per asset so a
  // previous image's load or failure never speaks for a different one;
  // also when tile mode flips, which mounts a fresh wrapped instance.
  let imageSurfaceReady = $state(false);
  $effect(() => {
    void asset.id;
    void tileMode;
    imageSurfaceReady = false;
  });
  const imageRendersAsImage = $derived(kind === 'image' && tileMode === 'off' && imageSurfaceReady);
  const canZoomCanvas = $derived(
    !asset.restricted &&
      !!asset.file_hash &&
      (kind === 'video' || kind === 'audio' || kind === 'pdf' || imageRendersAsImage),
  );

  // ToolPanelShell consumes this. Built fresh on every reactive
  // change so the shell's $derived(isAvailable) fires when sessions
  // come / go (sprite spin-up, whiteboard open).
  const toolCtx = $derived<ToolContext>({
    asset,
    controller,
    spriteSession: spriteSession ?? undefined,
    ebookSession: ebookSession ?? undefined,
    modelSession: modelSession ?? undefined,
    docSession: docSession ?? undefined,
    audiobookSession: audiobookSession ?? undefined,
    archiveSession: archiveSession ?? undefined,
    whiteboardSession,
    hostHooks,
    shellState: {
      // #1831: the zoom fields left with the Details body's View block;
      // zoom is a header command now. paneCompact is a placeholder here — the shell overrides
      // it with the resolved (and tool-gated) value before
      // mounting the active Body so tools don't have to know
      // about supportsCompact.
      paneCompact: false,
    },
  });
  // Built-in registry + host-injected tools. Hosts REPLACE built-in
  // tools by id (PostHost overrides Details so the body renders
  // post info instead of the generic asset-info stub). Unmatched
  // host tools simply append.
  const mergedTools = $derived.by<ToolDef[]>(() => {
    const customIds = new Set(customTools.map((t) => t.id));
    return [...TOOLS.filter((t) => !customIds.has(t.id)), ...customTools];
  });
  // Filter to what's available for the current asset, sorted in
  // dropdown order. Shared by the menubar (picker items) + the
  // shell (Body / Tips mounter) so both ends agree on what the
  // user can switch to.
  const availableTools = $derived(
    mergedTools.filter((t) => t.isAvailable(toolCtx)).sort((a, b) => a.order - b.order),
  );
  // Active tool id — persisted per-tab in localStorage and shared
  // with the menubar's Tools menu. Auto-falls-back when the
  // persisted id isn't valid for the current asset (shell does
  // the write-back).
  const ACTIVE_TOOL_KEY = 'aa.viewer.activeTool';
  let activeToolId = $state<string>('details');
  onMount(() => {
    try {
      const stored = localStorage.getItem(ACTIVE_TOOL_KEY);
      if (stored) activeToolId = stored;
    } catch { /* ignore — private browsing */ }
  });
  $effect(() => {
    try {
      localStorage.setItem(ACTIVE_TOOL_KEY, activeToolId);
    } catch { /* ignore */ }
  });
  function selectTool(id: string) {
    activeToolId = id;
    // On a phone the picked tool has nowhere to show but the sheet, under
    // its own label. The selection itself (and its side effects) is the
    // same as on desktop.
    if (phone) {
      sheetToolId = id;
      detailsSheetOpen = true;
    }
  }
  // ── #513: the viewport's tool pill ──────────────────────────────────
  // A 3D model and an asset typed as a sprite sheet each have a dedicated
  // tool in the side panel, which often opens on Details, so nothing over
  // the artwork said the tool existed. The pill names it and opens it.
  // It follows the asset's own type (`detectedKind`), never the "treat
  // this image as a sprite" override: a plain PNG keeps its Sprite Viewer
  // entry in More and gets no pill. `availableTools` stays the authority
  // on whether the tool applies (an .mview scene has no 3D tool).
  const discoverableTool = $derived.by(() => {
    const id = detectedKind === 'sprite' ? 'sprite' : modelSupported ? 'model' : null;
    return (id && availableTools.find((x) => x.id === id)) || null;
  });
  const discoverableToolShown = $derived(
    !!discoverableTool &&
      (phone
        ? detailsSheetOpen && sheetToolId === discoverableTool.id
        : paneOpen && activeToolId === discoverableTool.id),
  );
  let dockedPaneEl: HTMLElement | undefined = $state();
  async function openDiscoverableTool() {
    if (!discoverableTool) return;
    if (phone) {
      // Only the sheet: the saved tool and panel state are the desktop's,
      // and the model or sprite canvas is already showing.
      sheetToolId = discoverableTool.id;
      detailsSheetOpen = true;
      return;
    }
    activeToolId = discoverableTool.id;
    paneCollapsed = false;
    // The pill goes away now that its tool shows, so focus moves into the
    // panel it opened, ahead of the tool's own controls.
    await tick();
    dockedPaneEl?.querySelector<HTMLElement>('button')?.focus({ preventScroll: true });
  }
  /** The keys that press the pill go no further: the sprite canvas takes
   *  Space for play / pause and would cancel the press. */
  function onToolPillKey(e: KeyboardEvent) {
    if (e.key === ' ' || e.key === 'Enter') e.stopPropagation();
  }
  // Resolved label for the active tool — labelFn overrides label
  // when present so the menubar trigger ("Tools • Details" / "Tools
  // • Sprite Viewer" / etc.) reflects what the panel header shows.
  const activeToolLabel = $derived.by(() => {
    const t = availableTools.find((x) => x.id === activeToolId);
    if (!t) return '';
    return t.labelFn ? t.labelFn(toolCtx) : t.label;
  });

  // Tool-selection orchestration. Two tools need side effects on
  // becoming active (or going inactive):
  //
  //   Sprite Viewer — flips spriteOverride so the canvas re-mounts
  //   as SpriteCanvas and a session spawns. Reverts on deselection
  //   so picking Details / Whiteboard restores the original kind.
  //
  //   Whiteboard — calls the host's onActivate hook to open the
  //   canvas overlay + create the WhiteboardSession. Calls onClose
  //   on deselection so picking Details / Sprite Viewer also exits
  //   whiteboard mode.
  //
  // Effect reads activeToolId reactively + the previous value via a
  // closure so we only fire on transitions, not on every reactive
  // tick.
  let lastActiveTool: string | null = null;
  $effect(() => {
    const next = activeToolId;
    const prev = lastActiveTool;
    if (next === prev) return;
    lastActiveTool = next;
    // Sprite Viewer transitions
    if (next === 'sprite' && detectedKind === 'image' && !spriteOverride) {
      spriteOverride = true;
    } else if (prev === 'sprite' && spriteOverride) {
      spriteOverride = false;
    }
    // Whiteboard transitions
    const wb = hostHooks?.whiteboard as { onActivate?: () => void; onClose?: () => void } | undefined;
    if (next === 'whiteboard' && wb?.onActivate && !whiteboardOpen) {
      wb.onActivate();
    } else if (prev === 'whiteboard' && wb?.onClose && whiteboardOpen) {
      wb.onClose();
    }
  });

  // Canvas double-click as a review-mode toggle was retired —
  // users kept landing on it accidentally (panel swap mid-scroll,
  // sprite-slice override flipped under them, etc.) and the
  // Tools-menu "Review" entry plus its hotkey already cover the
  // gesture. The handler binding below is left wired so timeline
  // kinds can still cancel their pending-click before a dblclick
  // resolves as something else; it no longer touches review mode.
  function onCanvasDoubleClick(e: MouseEvent) {
    if (kind === '3d') return;
    if (pendingClickTimer !== undefined) {
      clearTimeout(pendingClickTimer);
      pendingClickTimer = undefined;
    }
    e.preventDefault();
  }

  // ---- fullscreen --------------------------------------------------------

  let isFullscreen = $state(false);
  function toggleFullscreen() {
    if (!containerEl) return;
    if (!document.fullscreenElement) {
      void containerEl.requestFullscreen?.();
    } else {
      void document.exitFullscreen?.();
    }
  }
  function onFullscreenChange() {
    isFullscreen = !!document.fullscreenElement;
  }

  // ---- scrubber (sprite preview) ----------------------------------------

  interface SpriteCue { start: number; end: number; src: string; x: number; y: number; w: number; h: number; }
  let sprites = $state<SpriteCue[]>([]);
  let hoverLeftPx = $state(0);
  /** Media time under the pointer, or null when there is nothing to show. */
  let hoverTime = $state<number | null>(null);
  let scrubberHovering = $state(false);
  /** The pointer's last place over the rail, in window coordinates. */
  let hoverAt: { clientX: number; clientY: number } | null = null;
  let scrubberEl: HTMLDivElement | undefined = $state();
  // Derived, so cues that arrive while the pointer rests on the rail show.
  const hoverSprite = $derived(hoverTime === null ? null : cueAt(hoverTime));

  $effect(() => {
    const vttUrl = controller.spritesVttUrl;
    const baseHref = controller.spritesUrl ?? '';
    // The previous file's cues must not describe this one while it loads.
    sprites = [];
    if (!vttUrl) return;
    let current = true;
    void loadSprites(vttUrl, baseHref).then((cues) => {
      if (current) sprites = cues;
    });
    return () => { current = false; };
  });

  async function loadSprites(vttUrl: string, baseHref: string): Promise<SpriteCue[]> {
    try {
      const r = await fetch(vttUrl, { credentials: 'include' });
      return r.ok ? parseVTTSprites(await r.text(), baseHref) : [];
    } catch {
      return [];
    }
  }

  /** The cue that covers `time`. Cue ends are exclusive and the player's
   *  duration can run slightly past the last one (a stream's clock is not
   *  the source's), so the very end of the media belongs to the last cue,
   *  but only when that cue really is the end: a remainder longer than one
   *  cue is missing coverage, and gets no thumbnail (#1836). The last cue is
   *  cut to the source's duration, so the one before it can be the measure. */
  function cueAt(time: number): SpriteCue | null {
    const hit = sprites.find((c) => time >= c.start && time < c.end);
    if (hit) return hit;
    const last = sprites.at(-1);
    if (!last || time < last.end) return null;
    const length = Math.max(...sprites.slice(-2).map((c) => c.end - c.start));
    return controller.duration - last.end <= length ? last : null;
  }

  // ---- hover preview (#1836) --------------------------------------------
  // The timestamp shows whenever the pointer is on a seekable video rail.
  // The thumbnail joins it once its sheet has actually loaded, so a slow or
  // missing sheet never shows as an empty box.
  let previewEl: HTMLDivElement | undefined = $state();
  let previewTimeEl: HTMLSpanElement | undefined = $state();
  let previewLeft = $state(0);
  let previewScale = $state(1);
  /** The sheet last asked for; w and h stay 0 until it has loaded. */
  let sheet = $state<{ src: string; w: number; h: number } | null>(null);
  const previewOpen = $derived(
    scrubberHovering && hoverTime !== null && !reviewing && (kind === 'video' || hoverSprite !== null),
  );
  const wantedSheet = $derived(previewOpen ? (hoverSprite?.src ?? null) : null);
  const previewCell = $derived(hoverSprite && sheet?.src === hoverSprite.src && sheet.w > 0 ? hoverSprite : null);

  $effect(() => {
    const src = wantedSheet;
    if (!src || untrack(() => sheet?.src === src)) return;
    const img = new Image();
    sheet = { src, w: 0, h: 0 };
    img.onload = () => {
      if (sheet?.src === src) sheet = { src, w: img.naturalWidth, h: img.naturalHeight };
    };
    // Forgotten, so the next visit to the rail tries again.
    img.onerror = () => {
      if (sheet?.src === src) sheet = null;
    };
    img.src = src;
  });

  // Centre the preview on the pointer, then keep all of it inside the part
  // of the rail that is on screen. Only the box moves: the time under the
  // pointer is untouched. A picture larger than the room is scaled down
  // evenly, or left out (scale 0) once it would be too small to read. Runs
  // before paint, from the box's own measurements.
  const PREVIEW_MARGIN = 4;
  const PREVIEW_MIN_SIDE = 40;
  /** Bumped when the layout moved: a height change alone alters no time. */
  let previewLayout = $state(0);
  $effect(() => {
    const cell = previewCell;
    const x = hoverLeftPx;
    void hoverTime;
    void previewLayout;
    if (!previewEl || !previewTimeEl || !scrubberScrollEl) return;
    const rail = scrubberScrollEl.getBoundingClientRect();
    const lo = Math.max(rail.left, 0) + PREVIEW_MARGIN - rail.left;
    const hi = Math.min(rail.right, document.documentElement.clientWidth) - PREVIEW_MARGIN - rail.left;
    const css = getComputedStyle(previewEl);
    const px = (...v: string[]) => v.reduce((sum, n) => sum + (parseFloat(n) || 0), 0);
    const frameW = px(css.paddingLeft, css.paddingRight, css.borderLeftWidth, css.borderRightWidth);
    const frameH = px(css.paddingTop, css.paddingBottom, css.borderTopWidth, css.borderBottomWidth);
    const label = previewTimeEl.getBoundingClientRect();
    const top = Math.max(containerEl?.getBoundingClientRect().top ?? 0, 0) + PREVIEW_MARGIN;
    const roomH = previewEl.getBoundingClientRect().bottom - top - frameH - label.height;
    const fit = cell ? Math.min(1, (hi - lo - frameW) / cell.w, roomH / cell.h) : 1;
    const scale = cell && fit < 1 && Math.min(cell.w, cell.h) * fit < PREVIEW_MIN_SIDE ? 0 : fit;
    const width = Math.max(cell ? cell.w * scale : 0, label.width) + frameW;
    previewScale = scale;
    previewLeft = Math.max(lo, Math.min(x - width / 2, hi - width));
  });

  // The rail can move under a pointer that stays still (window, phone
  // turned, fullscreen, Details panel), and no pointer event says so. The
  // transport is watched too: when it wraps, the rail moves up.
  $effect(() => {
    if (!previewOpen) return;
    const ro = new ResizeObserver(refreshScrubHover);
    for (const el of [scrubberScrollEl, containerEl, transportEl]) if (el) ro.observe(el);
    window.addEventListener('resize', refreshScrubHover);
    return () => {
      ro.disconnect();
      window.removeEventListener('resize', refreshScrubHover);
    };
  });

  // Another file under a resting pointer: its time replaces the previous
  // file's as soon as its length is known, also when the lengths match. A
  // file without a rail ends the hover, since no leave event will come.
  $effect(() => {
    void asset.id;
    void controller.duration;
    if (!scrubberEl) {
      untrack(onScrubberLeave);
      return;
    }
    untrack(refreshScrubHover);
    const media = containerEl?.querySelector('video');
    if (!media || videoLengthKnown()) return;
    media.addEventListener('loadedmetadata', refreshScrubHover, { once: true });
    return () => media.removeEventListener('loadedmetadata', refreshScrubHover);
  });

  function parseVTTSprites(vtt: string, baseHref: string): SpriteCue[] {
    const out: SpriteCue[] = [];
    const lines = vtt.split(/\r?\n/);
    for (let i = 0; i < lines.length; i++) {
      const line = lines[i];
      const m = line.match(/(\d+:\d+:\d+\.\d+)\s+-->\s+(\d+:\d+:\d+\.\d+)/);
      if (!m) continue;
      const start = parseVTTTime(m[1]);
      const end = parseVTTTime(m[2]);
      const xy = (lines[i + 1] || '').match(/#xywh=(\d+),(\d+),(\d+),(\d+)/);
      if (!xy) continue;
      // Sheets from before #832 end with a zero-length cue on a blank
      // padding cell. It covers no time, so it must not stand for the end.
      if (!(end > start)) continue;
      out.push({ start, end, src: baseHref, x: +xy[1], y: +xy[2], w: +xy[3], h: +xy[4] });
    }
    return out;
  }
  function parseVTTTime(s: string): number {
    const [h, m, rest] = s.split(':');
    return +h * 3600 + +m * 60 + parseFloat(rest);
  }

  function clamp(n: number, lo: number, hi: number) { return Math.max(lo, Math.min(hi, n)); }

  /** Position on the ACTUAL inner track (wider than the rail and
   *  scrolled when zoomed), clamped to the playable range. */
  function scrubPct(clientX: number): number {
    if (!scrubberEl) return 0;
    const rect = scrubberEl.getBoundingClientRect();
    return rect.width > 0 ? clamp((clientX - rect.left) / rect.width, 0, 1) : 0;
  }
  /** The controller keeps the previous video's duration until the open one
   *  reports its own; a time worked out from it would be the wrong file's. */
  function videoLengthKnown(): boolean {
    const media = containerEl?.querySelector('video');
    return !!media && media.readyState >= HTMLMediaElement.HAVE_METADATA;
  }
  function updateScrubHover(at: { clientX: number; clientY: number }) {
    if (!scrubberEl) return;
    const { clientX, clientY } = at;
    hoverAt = { clientX, clientY };
    if (!seekAvailable || (kind === 'video' && !videoLengthKnown())) {
      hoverTime = null;
      return;
    }
    const pct = scrubPct(clientX);
    // Pixel offset from the scrubber RAIL's left edge, not a percentage of
    // the zoomed inner track. The tooltip lives outside the scroll
    // container (it has to — see the markup), so a percentage would drift
    // from the pointer as soon as the rail is zoomed and scrolled.
    hoverLeftPx = clientX - (scrubberScrollEl?.getBoundingClientRect().left ?? scrubberEl.getBoundingClientRect().left);
    const time = pct * controller.duration;
    hoverTime = Number.isFinite(time) ? time : null;
  }
  /** Work the hover out again for a pointer that has not moved. A pointer
   *  the rail moved away from is no longer hovering; a held drag still is.
   *  Never seeks. */
  function refreshScrubHover() {
    if (!scrubberHovering || !hoverAt || !scrubberScrollEl) return;
    const { clientX: x, clientY: y } = hoverAt;
    const rail = scrubberScrollEl.getBoundingClientRect();
    if (!scrubDrag && (x < rail.left || x >= rail.right || y < rail.top || y >= rail.bottom)) {
      onScrubberLeave();
      return;
    }
    updateScrubHover(hoverAt);
    previewLayout++;
  }
  function onScrubberMove(e: MouseEvent) {
    updateScrubHover(e);
  }
  function onScrubberLeave() {
    // Captured drags keep their preview until release.
    if (scrubDrag) return;
    scrubberHovering = false;
    hoverTime = null;
  }
  function seekToPct(pct: number) {
    if (!seekAvailable) return;
    controller.seekToFrame(Math.round(pct * controller.totalFrames));
  }
  function onScrubberClick(e: MouseEvent) {
    if (!scrubberEl || !seekAvailable) return;
    // The click that follows a pointer scrub's release: that release
    // already seeked to this point.
    if (suppressScrubClick) {
      suppressScrubClick = false;
      return;
    }
    // In exact Frame review a click targets a source frame and stays in
    // review (#1836).
    const exact = exactScrubSession();
    if (exact !== null) {
      const fr = controller.frameReview;
      if (fr?.scrubTo(scrubPct(e.clientX) * controller.duration, exact)) fr.endScrub(true, exact);
      return;
    }
    seekToPct(scrubPct(e.clientX));
  }

  // ---- pointer scrub (video; #1836) -------------------------------------
  // Press-and-drag on the timeline follows the pointer. A press seeks at
  // once; held moves seek at most once per animation frame (the latest
  // position wins); release cancels any pending frame and seeks exactly
  // to the release point, wherever the pointer is vertically (the drag
  // holds pointer capture, and only the horizontal position counts). A
  // playing clip pauses for the drag and resumes after a release or a
  // cancel, only if the same asset is still open; a paused clip stays
  // paused. Audio, flipbooks and audiobooks keep the plain click.
  //
  // In active exact Frame review the same gesture is exact (#1836): every
  // position targets the source frame whose interval holds it, through the
  // review session's decoder. Nothing unconfirmed is painted or labelled,
  // the media clock is synced once when the release's frame is confirmed,
  // and review stays open and paused. The drag is bound to the session it
  // started in; once that session ends (Play, a refusal, another file) the
  // rest of the gesture does nothing.
  interface ScrubDrag {
    pointerId: number;
    assetId: string;
    wasPlaying: boolean;
    pendingPct: number | null;
    raf: number | null;
    /** The exact review session the drag started in, or null (time). */
    exact: number | null;
  }
  let scrubDrag: ScrubDrag | null = null;
  /** Reactive mirror of `scrubDrag !== null`, for markup and effects. */
  let scrubbing = $state(false);
  let suppressScrubClick = false;

  /** The active exact review session, when a rail gesture should be exact. */
  function exactScrubSession(): number | null {
    const fr = controller.frameReview;
    return kind === 'video' && fr?.state === 'active' && typeof fr.session === 'number' ? fr.session : null;
  }

  /** One rail position: exact while the drag's session lives, else time. */
  function scrubPoint(d: ScrubDrag, pct: number) {
    if (d.exact !== null) {
      controller.frameReview?.scrubTo(pct * controller.duration, d.exact);
      return;
    }
    seekToPct(pct);
  }

  function onScrubberPointerDown(e: PointerEvent) {
    if (kind !== 'video' || !controller.hasTimeline || !scrubberEl || !seekAvailable) return;
    if (!e.isPrimary || e.button !== 0 || scrubDrag) return;
    try {
      scrubberEl.setPointerCapture(e.pointerId);
    } catch {
      return;
    }
    const exact = exactScrubSession();
    // Exact review is already paused, so there is nothing to resume.
    const wasPlaying = exact === null && controller.playing;
    scrubDrag = { pointerId: e.pointerId, assetId: asset.id, wasPlaying, pendingPct: null, raf: null, exact };
    scrubbing = true;
    if (wasPlaying) controller.pause();
    scrubberHovering = true;
    updateScrubHover(e);
    scrubPoint(scrubDrag, scrubPct(e.clientX));
  }

  function flushScrub() {
    const d = scrubDrag;
    if (!d) return;
    d.raf = null;
    if (d.assetId !== asset.id || d.pendingPct === null) return;
    const pct = d.pendingPct;
    d.pendingPct = null;
    scrubPoint(d, pct);
  }

  function onScrubberPointerMove(e: PointerEvent) {
    const d = scrubDrag;
    if (!d || e.pointerId !== d.pointerId) {
      if (e.pointerType !== 'mouse') return;
      updateScrubHover(e);
      return;
    }
    scrubberHovering = true;
    updateScrubHover(e);
    d.pendingPct = scrubPct(e.clientX);
    if (d.raf === null) d.raf = requestAnimationFrame(flushScrub);
  }

  /** End the active drag. `resume` restores the clip's playback when the
   *  drag paused it and the same asset is still open; `commit` (a release)
   *  keeps an exact drag's final frame, anything else cancels it back to
   *  the last confirmed frame. */
  function endScrub(resume: boolean, commit = false) {
    const d = scrubDrag;
    if (!d) return;
    scrubDrag = null;
    scrubbing = false;
    if (d.raf !== null) cancelAnimationFrame(d.raf);
    if (d.exact !== null) controller.frameReview?.endScrub(commit && d.assetId === asset.id, d.exact);
    try {
      if (scrubberEl?.hasPointerCapture(d.pointerId)) scrubberEl.releasePointerCapture(d.pointerId);
    } catch { /* already released */ }
    if (resume && d.wasPlaying && d.assetId === asset.id && kind === 'video') controller.play();
  }

  function onScrubberPointerUp(e: PointerEvent) {
    const d = scrubDrag;
    if (!d || e.pointerId !== d.pointerId) return;
    if (d.raf !== null) cancelAnimationFrame(d.raf);
    d.raf = null;
    d.pendingPct = null;
    if (d.assetId === asset.id) scrubPoint(d, scrubPct(e.clientX));
    // The click event follows this one in the same dispatch; drop it, and
    // forget the flag afterwards in case no click comes (touch, or a
    // release off the rail).
    suppressScrubClick = true;
    setTimeout(() => (suppressScrubClick = false), 0);
    if (e.pointerType !== 'mouse') {
      scrubberHovering = false;
      hoverTime = null;
    }
    endScrub(true, true);
  }

  function onScrubberPointerCancel(e: PointerEvent) {
    if (!scrubDrag || e.pointerId !== scrubDrag.pointerId) return;
    scrubberHovering = false;
    hoverTime = null;
    endScrub(true);
  }

  // A different asset (or kind) under an active drag: drop the drag
  // without touching the new asset's playback.
  $effect(() => {
    const id = asset.id;
    void kind;
    if (scrubDrag && (scrubDrag.assetId !== id || kind !== 'video')) endScrub(false);
  });
  onDestroy(() => endScrub(false));

  // ---- loop region ------------------------------------------------------

  // Loop state lives on the controller now so view bodies (MediaView's
  // waveform with shift-drag region) can read + write the same range
  // the shell's transport bar shows. Local aliases keep the existing
  // template + hotkey + button bindings concise.
  const loopIn = $derived(controller.loopIn);
  const loopOut = $derived(controller.loopOut);

  // Scrubber zoom — same idiom as MediaView's waveform zoom, but on
  // the shell's narrow timeline bar so video gets the zoom-into-a-
  // section affordance too. Ctrl/Cmd + wheel on the scrubber zooms;
  // bare wheel falls through to the canvas wheel handler (which
  // step-scrubs one frame for timeline kinds). Container becomes
  // overflow-x-auto when zoomed > 1×; an auto-scroll keeps the
  // playhead in the visible band.
  let scrubberScrollEl: HTMLDivElement | undefined = $state();
  let scrubberZoom = $state(1);
  const SCRUBBER_ZOOM_MIN = 1;
  const SCRUBBER_ZOOM_MAX = 16;

  function onScrubberWheel(e: WheelEvent) {
    if (!(e.ctrlKey || e.metaKey)) return;
    e.preventDefault();
    e.stopPropagation();
    if (!scrubberScrollEl) return;
    const inner = e.currentTarget as HTMLElement;
    const innerRect = inner.getBoundingClientRect();
    const pointerRatio = Math.max(0, Math.min(1,
      (e.clientX - innerRect.left) / innerRect.width));
    const prev = scrubberZoom;
    const next = Math.max(SCRUBBER_ZOOM_MIN,
      Math.min(SCRUBBER_ZOOM_MAX,
        scrubberZoom * (e.deltaY > 0 ? 0.8 : 1.25)));
    scrubberZoom = next;
    if (prev === next) return;
    requestAnimationFrame(() => {
      if (!scrubberScrollEl) return;
      const containerW = scrubberScrollEl.clientWidth;
      const newInnerW = containerW * next;
      const pointerLocal = e.clientX - scrubberScrollEl.getBoundingClientRect().left;
      scrubberScrollEl.scrollLeft = (pointerRatio * newInnerW) - pointerLocal;
    });
  }

  $effect(() => {
    if (!scrubberScrollEl || scrubberZoom <= 1) return;
    // Never scroll the rail out from under an active drag (#1836): the
    // pointer would then sit over a different time.
    if (scrubbing) return;
    const viewportW = scrubberScrollEl.clientWidth;
    const innerW = viewportW * scrubberZoom;
    const playheadX = (playheadPct / 100) * innerW;
    const left = scrubberScrollEl.scrollLeft;
    const right = left + viewportW;
    const margin = viewportW * 0.15;
    if (playheadX < left + margin) {
      scrubberScrollEl.scrollLeft = Math.max(0, playheadX - margin);
    } else if (playheadX > right - margin) {
      scrubberScrollEl.scrollLeft = Math.min(innerW - viewportW, playheadX - viewportW + margin);
    }
  });

  function resetScrubberZoom() {
    scrubberZoom = 1;
    if (scrubberScrollEl) scrubberScrollEl.scrollLeft = 0;
  }

  function enforceLoop() {
    if (!controller.hasTimeline || !seekAvailable) return;
    if (controller.loopIn === null || controller.loopOut === null || controller.loopOut <= controller.loopIn) return;
    if (controller.currentFrame > controller.loopOut) controller.seekToFrame(controller.loopIn);
  }
  $effect(enforceLoop);

  // ---- jump-to-frame ----------------------------------------------------

  let goToOpen = $state(false);
  let goToValue = $state('');
  function commitGoTo() {
    const s = goToValue.trim();
    // No valid total yet: a jump would clamp to zero, so it does nothing.
    if (!s || !seekAvailable) { goToValue = ''; goToOpen = false; return; }
    let frame = NaN;
    if (timeAddressed) {
      // Elapsed time only: a bare number is seconds, never a frame.
      const sec = parseElapsedTime(s);
      if (sec !== null) {
        controller.seekToFrame(clamp(Math.round(sec * controller.fps), 0, controller.totalFrames));
      }
      goToValue = '';
      goToOpen = false;
      return;
    }
    const tcM = s.match(/^(?:(\d+):)?(?:(\d+):)?(\d+)[:.,](\d+)$/);
    const secM = s.match(/^(\d+(?:\.\d+)?)\s*s?$/);
    if (/^\d+$/.test(s)) {
      frame = parseInt(s, 10);
    } else if (tcM) {
      const h = parseInt(tcM[1] || '0', 10);
      const m = parseInt(tcM[2] || '0', 10);
      const sec = parseInt(tcM[3], 10);
      const f = parseInt(tcM[4], 10);
      const fpsR = Math.max(1, Math.round(controller.fps));
      frame = ((h * 3600 + m * 60 + sec) * fpsR) + f;
    } else if (secM) {
      const fpsR = Math.max(1, controller.fps || 1);
      frame = Math.round(parseFloat(secM[1]) * fpsR);
    }
    if (Number.isFinite(frame)) {
      controller.seekToFrame(clamp(Math.round(frame), 0, controller.totalFrames));
    }
    goToValue = '';
    goToOpen = false;
  }

  // ---- hotkeys ----------------------------------------------------------

  // Key ownership (#885). preventDefault() suppresses the BROWSER's
  // default action; it does nothing about other listeners. This viewer
  // and the surrounding AssetPlaylist both listen globally, so before
  // this change every key they shared fired twice: ← stepped a video
  // frame AND moved to the previous post, `i` marked a loop-in AND
  // toggled the playlist's side panel.
  //
  // The rule shipped here: THE VIEWER OWNS A KEY ONLY WHEN IT ACTUALLY
  // ACTED ON IT. `own()` records that, and the tail of the function
  // stops propagation for exactly those keys. Every case below is
  // already gated on the capability it needs (`controller.hasTimeline`
  // for playback/loop/frame keys, `canTile` for T), so the gate doubles
  // as the per-asset-kind discriminator for free:
  //
  //   video / audio (hasTimeline) → viewer owns ← →, keeps the frame
  //                                 step, playlist does not navigate
  //   image / doc / 3D / whiteboard / sprite (no timeline) → the case
  //                                 body never runs, nothing is owned,
  //                                 ← → reach the playlist unchanged
  //
  // A blanket stop would have eaten arrows for every asset kind and
  // traded one bug for a worse one.
  //
  // Plain stopPropagation() is enough, and is not registration-order
  // dependent: this listener is on `document`, AssetPlaylist's is on
  // `window` via <svelte:window>, and document precedes window in the
  // bubble path. (stopImmediatePropagation would additionally silence
  // same-node listeners, which is not what we want — WhiteboardCanvas
  // legitimately shares `window` with the playlist.)
  function handleKey(e: KeyboardEvent) {
    if (!active) return;
    // While the whiteboard overlay is up, its keymap wins outright.
    // This is what /account/shortcuts has always claimed ("While the
    // whiteboard is open its keys win") and it was never true: our
    // listener is on `document` and WhiteboardCanvas's is on `window`,
    // so F ran fullscreen here BEFORE the whiteboard's fit-to-content,
    // and R / T / G / O / I / L / Space all double-fired the same way.
    // Bailing is required for correctness now that the tail of this
    // function stops propagation — without it the stop would swallow
    // the whiteboard's entire tool keymap.
    if (whiteboardOpen) return;
    if (e.target instanceof HTMLInputElement || e.target instanceof HTMLTextAreaElement) return;
    // A menu owns the keyboard while focus is in it (#1828): this
    // listener is on `document`, ahead of Menu's on `window`, so without
    // this a letter or an arrow typed in the header's More menu would
    // also run a viewer shortcut. Focus inside an open menu panel, or on
    // a trigger whose menu is open. The same goes for a shared modal
    // dialog (the Generate variation form): its controls own the keys.
    if (
      e.target instanceof Element &&
      e.target.closest(
        '[role="menu"], [aria-haspopup="menu"][aria-expanded="true"], [role="dialog"][aria-modal="true"]',
      )
    ) {
      return;
    }
    if (e.metaKey || e.ctrlKey || e.altKey) return;
    const k = e.key.toLowerCase();
    let owned = false;
    /** Claim the key: take the browser default AND the key itself. */
    const own = () => { owned = true; e.preventDefault(); };
    switch (k) {
      case ' ': if (controller.hasTimeline) { own(); controller.togglePlay(); } break;
      case 'k': if (controller.hasTimeline) { own(); controller.pause(); } break;
      case 'l': if (controller.hasTimeline) { own(); controller.play(); } break;
      case 'j': if (controller.hasTimeline) { own(); step(-1, false); } break;
      case ',':
      case 'arrowleft': if (controller.hasTimeline) { own(); step(-1, e.shiftKey); } break;
      case '.':
      case 'arrowright': if (controller.hasTimeline) { own(); step(1, e.shiftKey); } break;
      case 'i': if (controller.hasTimeline) { own(); if (seekAvailable) controller.loopIn = controller.currentFrame; } break;
      case 'o': if (controller.hasTimeline) { own(); if (seekAvailable) controller.loopOut = controller.currentFrame; } break;
      case 'backspace': own(); controller.loopIn = null; controller.loopOut = null; break;
      // Rate keys deliberately do NOT preventDefault (they never did —
      // a digit has no browser default worth suppressing), but they are
      // still consumed, so mark ownership without touching the default.
      case '1': if (controller.hasTimeline) { owned = true; controller.setRate(0.25); } break;
      case '2': if (controller.hasTimeline) { owned = true; controller.setRate(0.5); } break;
      case '3': if (controller.hasTimeline) { owned = true; controller.setRate(1); } break;
      case '4': if (controller.hasTimeline) { owned = true; controller.setRate(2); } break;
      case '5': if (controller.hasTimeline) { owned = true; controller.setRate(4); } break;
      case 'f': own(); toggleFullscreen(); break;
      case 'r': own(); resetViewAction(); break;
      case 'g': if (controller.hasTimeline) { own(); goToOpen = true; } break;
      case 't': if (canTile) { own(); toggleTileMode(); } break;
    }
    if (owned) e.stopPropagation();
  }

  onMount(() => {
    document.addEventListener('keydown', handleKey);
    document.addEventListener('fullscreenchange', onFullscreenChange);
  });
  onDestroy(() => {
    document.removeEventListener('keydown', handleKey);
    document.removeEventListener('fullscreenchange', onFullscreenChange);
  });

  // Derived UI values
  const playheadPct = $derived(controller.totalFrames > 0 ? (controller.currentFrame / controller.totalFrames) * 100 : 0);
  const loopInPct = $derived(controller.totalFrames > 0 && loopIn !== null ? (loopIn / controller.totalFrames) * 100 : 0);
  const loopOutPct = $derived(controller.totalFrames > 0 && loopOut !== null ? (loopOut / controller.totalFrames) * 100 : 0);
  const playRateChips = [0.25, 0.5, 1, 2, 4];

  // #1830: an ACTIVE audio/video timeline gets the artist-facing media
  // transport (primary controls on one compact row, the rest in Playback
  // settings) and a taller seek rail. #1843: the audiobook uses it too,
  // with its own skip amounts (controller.timeSteps) and speeds
  // (controller.rateChoices), and its chapter ticks on the rail. Every
  // other timeline (animation, documents) keeps the existing transport.
  const mediaTransport = $derived(
    controller.hasTimeline &&
      (controller.kind === 'video' || controller.kind === 'audio' || controller.kind === 'audiobook'),
  );
  // Relative seeks on a time timeline, in seconds: what each control is
  // labelled with is what step() seeks (#1843).
  const seekBackS = $derived(timeStepSeconds(controller, -1, false));
  const seekForwardS = $derived(timeStepSeconds(controller, 1, false));
  const seekLongS = $derived(timeStepSeconds(controller, 1, true));
  // A body with its own skip amounts (the audiobook) shows them on the
  // skip buttons as well as in their names.
  const numberedSkips = $derived(timeAddressed && !!controller.timeSteps);
  // The audiobook chapter under the playhead, for the rail's spoken value.
  const railChapter = $derived.by(() => {
    if (kind !== 'audiobook' || !audiobookSession || audiobookSession.chapters.length < 2) return null;
    const ch = audiobookSession.chapters;
    const now = railNowS;
    let i = ch.findIndex((c) => now >= c.start && now < c.end);
    if (i < 0) i = now >= ch[ch.length - 1].start ? ch.length - 1 : 0;
    return ch[i].title || t('viewer_menu.chapter_number', { n: i + 1 });
  });
  // #1830: audio or video whose duration is not known yet (no finite,
  // positive total since load) has no seek range. The media layer clamps
  // every seek to the total, so any seek would jump to zero: the rail,
  // seeks, Jump and loop marks stand down, and the clock shows elapsed
  // over an unknown total. Play, mute and fullscreen are unaffected. Both
  // recover as soon as a valid duration arrives (totalFrames is set from
  // it). Every other timeline keeps its own total and is always seekable.
  const seekAvailable = $derived(!mediaTransport || controller.totalFrames > 0);
  const UNKNOWN_TOTAL = '\u2013';
  // The time-mode rail's value, maximum and text share the clock's basis
  // (#1830): whole timeline units (milliseconds), not the raw native
  // duration, so a clip of 1.2346 s reads 1.235 for both the end position
  // and the maximum, exactly as the clock does. Display only: playback and
  // seeks keep the native duration.
  const railNowS = $derived(Math.round(controller.currentFrame) / controller.fps);
  const railMaxS = $derived(controller.totalFrames > 0 ? controller.totalFrames / controller.fps : 0);
  const transportTotal = $derived(seekAvailable ? controller.formatAnchor(controller.totalFrames) : UNKNOWN_TOTAL);
  // Width tiers for the media transport, measured on the transport bar
  // itself (its width is the viewer's usable width in every dialog,
  // maximize and Details configuration). One row needs the six 36px
  // controls plus a readable clock; the wide tier adds three direct
  // speed choices and loop in / out.
  let transportEl: HTMLDivElement | undefined = $state();
  let transportWidth = $state(0);
  $effect(() => {
    const el = transportEl;
    if (!el) return;
    const ro = new ResizeObserver((entries) => {
      transportWidth = entries[0]?.contentRect.width ?? el.clientWidth;
    });
    ro.observe(el);
    transportWidth = el.clientWidth;
    return () => ro.disconnect();
  });
  const TRANSPORT_ONE_ROW_MIN = 420;
  const TRANSPORT_WIDE_MIN = 640;
  // Captions (#1830): offered only when the body installed a usable
  // track; the extra direct control raises both width tiers by its room.
  const captions = $derived(mediaTransport && controller.captions && controller.captions.tracks.length > 0 ? controller.captions : null);
  const CAPTIONS_ROOM = 40;
  // Frame counter (#729): for an eligible source one row also has to fit
  // the Go to frame control, the readout ("Frame 143 of 144"), the field
  // while editing ("0–143" beside it), and the opening/unavailable status,
  // so both tiers rise by that room. Below the one-row tier it sits in the
  // stacked time row instead, and the control row keeps all of its width.
  const FRAME_GOTO_ROOM = 100;
  const FRAME_READOUT_ROOM = 130;
  const FRAME_EDIT_ROOM = 130;
  const FRAME_STATUS_ROOM = 130;
  // Volume (#1830): the slider sits beside Mute only where the wide tier
  // also fits its room; below that it lives behind Playback settings.
  const VOLUME_ROOM = 104;
  const reviewRoom = $derived(
    !frameReview
      ? 0
      : (frameEditing ? FRAME_EDIT_ROOM : frameReview.state === 'active' ? FRAME_READOUT_ROOM : FRAME_GOTO_ROOM) +
          (frameReview.state === 'opening' || frameReview.state === 'unavailable' ? FRAME_STATUS_ROOM : 0),
  );
  const transportOneRow = $derived(transportWidth >= TRANSPORT_ONE_ROW_MIN + (captions ? CAPTIONS_ROOM : 0) + reviewRoom);
  const transportWide = $derived(transportWidth >= TRANSPORT_WIDE_MIN + (captions ? CAPTIONS_ROOM : 0) + reviewRoom);
  const volumeInline = $derived(
    !!controller.mute && transportWidth >= TRANSPORT_WIDE_MIN + (captions ? CAPTIONS_ROOM : 0) + reviewRoom + VOLUME_ROOM,
  );
  const captionLang = $derived(captions ? captions.tracks[captions.selected]?.lang || undefined : undefined);
  // #1834: audio captions sit just above MediaView's seek strip, whatever
  // height it has (full, or compact on a short canvas): measured, not
  // assumed, while captions show.
  let audioStripH = $state(0);
  // A short audio canvas (short landscape) gets the compact caption band:
  // smaller type, at most two lines, close above the strip, so a two-line
  // cue still fits inside the canvas instead of being clipped above it.
  let canvasH = $state(0);
  const AUDIO_CAPTION_COMPACT_BELOW = 160;
  const compactAudioCaption = $derived(kind === 'audio' && canvasH > 0 && canvasH < AUDIO_CAPTION_COMPACT_BELOW);
  $effect(() => {
    if (kind !== 'audio' || !captions?.enabled || !canvasEl) return;
    const el = canvasEl.querySelector<HTMLElement>('[data-audio-strip]');
    if (!el) return;
    const read = () => (audioStripH = el.getBoundingClientRect().height);
    const ro = new ResizeObserver(read);
    ro.observe(el);
    read();
    return () => ro.disconnect();
  });
  /** The speeds shown directly when wide; the rest stay in settings. */
  // The speeds offered: the body's own where it has a narrower range
  // (#1843, the audiobook), else the standard set.
  const rateChips = $derived(controller.rateChoices ?? playRateChips);
  const DIRECT_RATES = [0.5, 1, 2];
  const directRates = $derived(DIRECT_RATES.filter((r) => rateChips.includes(r)));
  const menuRates = $derived(transportWide ? rateChips.filter((r) => !directRates.includes(r)) : rateChips);

  /** Open Jump after the settings menu has closed and handed focus back. */
  function openJumpFromMenu() {
    setTimeout(() => (goToOpen = true), 0);
  }

  // ---- volume (#1830) ---------------------------------------------------
  // One native range slider over the media element's own level (via the
  // sound capability). On a comfortably wide transport it sits beside Mute;
  // otherwise Playback settings has a Volume item that opens a small
  // viewer-owned panel with the same slider (never a raw slider inside the
  // role=menu panel, whose key handling would fight it). Escape closes the
  // panel, not the viewer, and focus returns to Playback settings.
  let volumeOpen = $state(false);
  let volumePanelEl: HTMLElement | undefined = $state();
  const volumePct = $derived(controller.mute ? Math.round(controller.mute.volume * 100) : 0);
  const volumeText = $derived(
    controller.mute?.muted
      ? t('viewer_menu.transport_volume_muted', { percent: volumePct })
      : t('viewer_menu.transport_volume_value', { percent: volumePct }),
  );
  function onVolumeInput(e: Event) {
    const input = e.currentTarget as HTMLInputElement;
    controller.mute?.setVolume(Number(input.value) / 100);
    // The thumb shows the level the element really has: where a write was
    // ignored the reactive value did not change, so put the DOM back.
    const real = String(controller.mute ? Math.round(controller.mute.volume * 100) : 0);
    if (input.value !== real) input.value = real;
  }
  /** The slider's own keys move the level and go no further (no seek,
   *  frame step or post navigation). */
  function onVolumeKey(e: KeyboardEvent) {
    if (['ArrowLeft', 'ArrowRight', 'ArrowUp', 'ArrowDown', 'Home', 'End', 'PageUp', 'PageDown'].includes(e.key)) {
      e.stopPropagation();
    }
  }
  function openVolumeFromMenu() {
    // After the menu has closed and restored its own focus; not for another
    // asset, a lost sound capability, or a layout that went wide meanwhile.
    const id = asset.id;
    setTimeout(async () => {
      if (asset.id !== id || !controller.mute || volumeInline) return;
      volumeOpen = true;
      await tick();
      volumePanelEl?.querySelector<HTMLInputElement>('input[type="range"]')?.focus();
    }, 0);
  }
  /** A non-modal surface: when keyboard focus moves outside it (Tab), it
   *  closes and leaves the new focus where it is. */
  function onVolumePanelFocusOut(e: FocusEvent) {
    const to = e.relatedTarget;
    if (to instanceof Node && !(e.currentTarget as HTMLElement).contains(to)) volumeOpen = false;
  }
  // Layout or capability changes: the compact panel never survives a switch
  // to the inline slider (or the loss of sound), and focus follows. A PRE
  // effect: it runs before the DOM update, while the control that is about
  // to go away still holds focus.
  $effect.pre(() => {
    const inline = volumeInline;
    const hasSound = !!controller.mute;
    untrack(() => {
      const a = document.activeElement;
      if (volumeOpen && (inline || !hasSound)) {
        const hadFocus = !!volumePanelEl && !!a && volumePanelEl.contains(a);
        volumeOpen = false;
        if (hadFocus) {
          void tick().then(() => {
            const target = inline
              ? transportEl?.querySelector<HTMLElement>('[data-testid="viewer-transport-volume"]')
              : transportMenuAnchor?.querySelector<HTMLElement>('[data-testid="viewer-transport-settings"]');
            target?.focus();
          });
        }
      } else if (!inline && a instanceof HTMLElement && a.dataset.testid === 'viewer-transport-volume') {
        // The focused inline slider is going away with the wide layout.
        void tick().then(() => transportMenuAnchor?.querySelector<HTMLElement>('[data-testid="viewer-transport-settings"]')?.focus());
      }
    });
  });
  async function closeVolume(focusSettings: boolean) {
    volumeOpen = false;
    if (!focusSettings) return;
    await tick();
    transportMenuAnchor?.querySelector<HTMLElement>('[data-testid="viewer-transport-settings"]')?.focus();
  }
  function onVolumePanelKey(e: KeyboardEvent) {
    if (e.key === 'Escape') {
      // The panel's Escape: not the viewer's, not the dialog's cancel.
      e.preventDefault();
      e.stopPropagation();
      void closeVolume(true);
    }
  }
  // A press outside the panel closes it (focus stays where it went).
  $effect(() => {
    if (!volumeOpen) return;
    const onDown = (e: PointerEvent) => {
      if (volumePanelEl && !volumePanelEl.contains(e.target as Node)) volumeOpen = false;
    };
    document.addEventListener('pointerdown', onDown, true);
    return () => document.removeEventListener('pointerdown', onDown, true);
  });
  // Another asset closes it.
  $effect(() => {
    void asset.id;
    untrack(() => (volumeOpen = false));
  });

  // Playback settings placement (#1830). The panel opens UPWARD from its
  // anchor, so its usable height is the room between the anchor and the
  // top of the viewer's dialog (or the viewport), not a share of the
  // viewport: a short landscape screen, or a windowed viewer with the
  // thumbnail strip under the transport, left a 60vh panel starting above
  // the screen. Measured when the anchor is pressed or focused (before the
  // menu opens) and on resize, into --transport-menu-room, which the
  // panel's max-height reads alongside its 60vh / 28rem caps.
  let transportMenuAnchor: HTMLElement | undefined = $state();
  let transportMenuRoom = $state<number | null>(null);
  function measureTransportMenuRoom() {
    const anchor = transportMenuAnchor;
    if (!anchor) return;
    const host = anchor.closest('dialog') ?? document.documentElement;
    const top = Math.max(0, host.getBoundingClientRect().top);
    transportMenuRoom = Math.max(0, Math.floor(anchor.getBoundingClientRect().top - top - 8));
  }
  $effect(() => {
    if (!mediaTransport) return;
    window.addEventListener('resize', measureTransportMenuRoom);
    return () => window.removeEventListener('resize', measureTransportMenuRoom);
  });
  const TRANSPORT_CONTROL =
    'inline-flex h-9 w-9 shrink-0 items-center justify-center rounded-md text-fg-muted hover:bg-state-hover hover:text-fg focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring disabled:cursor-default disabled:opacity-40 disabled:hover:bg-transparent disabled:hover:text-fg-muted';
  const TRANSPORT_ITEM =
    'flex w-full items-center justify-between gap-2 px-3 py-1.5 text-left text-sm text-fg hover:bg-state-hover focus-visible:bg-state-hover focus-visible:outline-none disabled:cursor-default disabled:opacity-50 disabled:hover:bg-transparent';
  const TRANSPORT_SECTION =
    'px-3 pb-1 pt-2 text-[11px] font-medium uppercase tracking-wide text-fg-muted';
</script>

<div bind:this={containerEl} class="flex h-full w-full flex-col bg-black text-white">
  <!-- Top toolbar — File / Edit / About menus + asset info strip +
       Review toggle + reset/fullscreen/pane quick-actions. Replaces
       the old floating top-right button column (which overlaid the
       asset and had no home for non-icon actions). -->
  <ViewerMenuBar
    {asset}
    {controller}
    {paneCollapsed}
    {paneEnabled}
    phoneLayout={phone}
    detailsOpen={detailsSheetOpen}
    onOpenDetails={openDetailsSheet}
    {isFullscreen}
    fullscreenInTransport={mediaTransport}
    {titleSlot}
    {assetNav}
    {maximized}
    {onToggleMaximize}
    onResetView={resetViewAction}
    onToggleFullscreen={toggleFullscreen}
    onTogglePane={togglePane}
    {onClose}
    {onRecreatePreviews}
    {onEditTags}
    {onEditMetadata}
    {onDownloadVariant}
    {onShareAsset}
    {onDeleteAsset}
    onGenerateVariation={canGenerateVariation ? () => (img2imgOpen = true) : undefined}
    zoomPresets={canZoomCanvas ? zoomPresets : undefined}
    {zoom}
    onZoomPreset={applyZoomPreset}
    sidePanelTools={availableTools}
    sidePanelToolCtx={toolCtx}
    sidePanelActiveTool={activeToolId}
    sidePanelActiveToolLabel={activeToolLabel}
    onSelectSidePanelTool={selectTool}
    {canTile}
    {tileMode}
    onToggleTileMode={toggleTileMode}
  />
  {@render assetNavBar?.()}

  <!-- Canvas + pane row. The pane is a flex sibling so it pushes the
       canvas's width rather than overlaying part of it — otherwise the
       asset visually drifts off-center every time the user opens the
       pane. Width-animated slide-in keeps the smooth transition the
       overlay version had. -->
  <div class="flex min-h-0 flex-1">

  <!-- Canvas (pan + zoom transform wraps the view body) -->
  <!-- svelte-ignore a11y_no_static_element_interactions -->
  <div
    bind:this={canvasEl}
    bind:clientHeight={canvasH}
    class="relative min-w-0 flex-1 overflow-hidden bg-black"
    class:cursor-grabbing={dragging}
    class:cursor-grab={!dragging && zoom > 1}
    onwheel={onCanvasWheel}
    onmousedown={onCanvasMouseDown}
    ondblclick={onCanvasDoubleClick}
  >
    <!-- Font + Sprite views bypass the pan/zoom transform wrapper.
         Both own their own zoom semantics (the font has a size
         slider; the sprite uses integer-step pixel-perfect zoom),
         and both render scrollable bodies that want the full canvas
         area, not a centred raster behind the viewer's outer
         translate/scale. Each lives as an absolute sibling layer
         to the transform; on those kinds the transform layer is
         empty. -->
    {#if kind === 'font'}
      {#key asset.id}
        <div class="absolute inset-0">
          <FontView {asset} bind:controller />
        </div>
      {/key}
    {:else if kind === 'ebook' && ebookSession}
      <!-- Ebook reader bypasses pan/zoom — the body owns its own
           page-by-page layout (chapter iframe + TOC popdown).
           Session is shared with the side-panel EbookTool. -->
      {#key asset.id}
        <div class="absolute inset-0">
          <EpubView {asset} bind:controller bind:session={ebookSession} />
        </div>
      {/key}
    {:else if kind === 'doc' && docSession}
      <!-- Document viewer (CodeMirror) bypasses pan/zoom — the
           editor owns wheel/drag/select for find/replace etc.
           Session shared with the side-panel DocTool. -->
      {#key asset.id}
        <div class="absolute inset-0">
          <DocView {asset} bind:controller bind:session={docSession} />
        </div>
      {/key}
    {:else if kind === 'audiobook' && audiobookSession}
      <!-- Audiobook reader (large cover + chapter strip + big skip
           buttons) bypasses pan/zoom — the surface is its own
           Audiobookshelf-style chrome. Session shared with the
           side-panel AudiobookTool. -->
      {#key asset.id}
        <div class="absolute inset-0">
          <AudiobookView {asset} bind:controller bind:session={audiobookSession} />
        </div>
      {/key}
    {:else if kind === 'archive' && archiveSession}
      <!-- Archive browser (file tree + entry preview) bypasses
           pan/zoom — owns its own scrollable layout. Session shared
           with the side-panel ArchiveTool. -->
      {#key asset.id}
        <div class="absolute inset-0">
          <ArchiveView {asset} bind:controller bind:session={archiveSession} />
        </div>
      {/key}
    {:else if kind === 'sprite' && spriteSession}
      {#key asset.id}
        <div class="absolute inset-0">
          <SpriteCanvas {asset} bind:session={spriteSession} bind:controller />
        </div>
      {/key}
    {:else if kind === 'image' && tileMode !== 'off'}
      <!-- Tile mode bypasses the pan/zoom transform — a repeating
           texture wrapped in translate/scale would have edges
           flying around as the user panned. The tile fills the
           full canvas area so the user can preview seamless
           tileability at a real on-screen size. -->
      {#key asset.id}
        <div class="absolute inset-0">
          <ImageView {asset} bind:controller {tileMode} />
        </div>
      {/key}
    {:else}
    <div
      class="absolute inset-0 flex items-center justify-center"
      style="transform: translate({panX}px, {panY}px) scale({zoom}); transform-origin: center center;"
    >
      <!-- {#key} forces a fresh view-body mount when the asset id
           changes. Without this, the three.js viewer keeps the old
           scene loaded when a host swaps assets without unmounting
           the AssetViewer (the common multi-asset carousel pattern).
           Side-effect: pan/zoom resets per asset, which is what users
           expect when navigating to a new image anyway. -->
      {#key asset.id}
        {#if kind === 'video' || kind === 'audio'}
          <MediaView {asset} bind:controller />
        {:else if kind === 'image'}
          <ImageView {asset} bind:controller {tileMode} bind:surfaceReady={imageSurfaceReady} />
        {:else if kind === 'pdf'}
          <PDFView {asset} bind:controller />
        {:else if modelSupported && modelSession}
          <ModelView {asset} bind:controller bind:session={modelSession} />
        {:else}
          <PlaceholderView {asset} bind:controller />
        {/if}
      {/key}
    </div>
    {/if}

    <!-- Captions (#1830): the one caption surface, for video and audio.
         A sibling of the pan/zoom layer so zoom never scales or clips it,
         inside the canvas so it follows fullscreen, and above the audio
         seek strip (measured: audioStripH). Plain text from the native active cues,
         escaped by Svelte; pre-line keeps the cue's line breaks. -->
    {#if captions?.enabled}
      <div
        class="pointer-events-none absolute inset-x-0 z-20 flex justify-center px-3"
        style:bottom={kind === 'audio' ? `${audioStripH + (compactAudioCaption ? 3 : 8)}px` : '0.75rem'}
        aria-live="polite"
        data-testid="viewer-captions"
      >
        {#if captions.cue}
          <div
            class={compactAudioCaption
              ? 'line-clamp-2 max-w-[min(96%,48rem)] whitespace-pre-line rounded bg-black/80 px-2 py-0.5 text-center text-xs leading-tight text-white'
              : 'max-w-[min(92%,48rem)] whitespace-pre-line rounded bg-black/80 px-3 py-1 text-center text-base leading-snug text-white sm:text-lg'}
            lang={captionLang}
            data-testid="viewer-captions-text"
          >{captions.cue}</div>
        {/if}
      </div>
    {/if}

    <!-- Phase 1.14.E-1 — Generate variation (AI). #1828: no longer a
         floating button over the image; it opens from the header's More
         menu (onGenerateVariation below). The form is mounted here, per
         image asset, OUTSIDE the dropdown, so Menu's item auto-close
         cannot tear it down; keyed on the asset so a job's polling ends
         with the asset it belongs to. Server-side permission and
         configuration errors still surface in the form. -->
    {#if canGenerateVariation}
      {#key asset.id}
        <Img2ImgPopover assetId={asset.id} bind:open={img2imgOpen} />
      {/key}
    {/if}

    <!-- HUD: live frame counter / zoom %. The static asset info
         (filename, dimensions, codec) is in the toolbar above; the
         HUD here only shows values that change as the user
         interacts — frame position on timeline kinds, zoom % when
         it's not 100%. Bottom-left so it doesn't fight the toolbar
         or the pane. -->
    <!-- #1830: an active audio/video transport carries the ONE visible
         clock, so the HUD drops its position there and appears only for a
         real zoom readout. Other timelines keep their HUD clock. -->
    {#if (controller.hasTimeline && !mediaTransport) || zoom !== 1}
      <div
        class="pointer-events-none absolute bottom-3 left-3 rounded bg-black/70 px-2 py-1 font-mono text-xs"
        data-testid="viewer-hud"
      >
        {#if controller.hasTimeline && !mediaTransport}
          {controller.formatAnchor(controller.currentFrame)}
          {#if controller.kind !== 'audio' && controller.kind !== 'audiobook' && !timeAddressed}
            <!-- Frame counter — only meaningful for video / pdf / etc.
                 Audio + audiobook run at 1000 fps (1 ms per "frame")
                 so "f95000" reads as noise; the M:SS.mmm timecode
                 already carries the precise position. -->
            · f{controller.currentFrame}{controller.totalFrames > 0 ? `/${controller.totalFrames}` : ''}
          {/if}
          {#if timeAddressed && controller.duration > 0}
            <span class="text-white/60"> / {formatElapsed(controller.duration)}</span>
          {/if}
        {/if}
        {#if zoom !== 1}
          {controller.hasTimeline && !mediaTransport ? ' · ' : ''}{Math.round(zoom * 100)}%
        {/if}
      </div>
    {/if}

    <!-- Jump-to-frame quick-action — only visible on timeline kinds.
         Floated top-right of the canvas (under the toolbar). Reset
         and fullscreen used to live here too; they moved into the
         toolbar's quick-action group. -->
    {#if controller.hasTimeline && !mediaTransport}
      <button
        type="button"
        onclick={() => (goToOpen = !goToOpen)}
        class="absolute top-3 right-3 rounded bg-black/70 p-1.5 text-xs hover:bg-black/90"
        class:right-[25rem]={paneOpen && !phone}
        title={timeAddressed ? t('viewer_menu.jump_to_time') : 'Jump to frame (G)'}
        aria-label={timeAddressed ? t('viewer_menu.jump_to_time') : 'Jump to frame'}
        data-testid="viewer-jump-open"
      >
        <svg xmlns="http://www.w3.org/2000/svg" width="14" height="14" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round"><line x1="5" y1="12" x2="19" y2="12" /><polyline points="12 5 19 12 12 19" /></svg>
      </button>
    {/if}

    <!-- Jump-to-frame input -->
    {#if goToOpen}
      <div class="absolute left-1/2 top-12 -translate-x-1/2 rounded bg-black/85 p-2 text-xs shadow-xl">
        <form onsubmit={(e) => { e.preventDefault(); commitGoTo(); }} class="flex items-center gap-2">
          <span class="text-zinc-400">{t('viewer_menu.go_to')}</span>
          <input
            type="text"
            bind:value={goToValue}
            placeholder={timeAddressed ? t('viewer_menu.jump_time_placeholder') : 'frame, mm:ss, or 5.2s'}
            aria-label={timeAddressed ? t('viewer_menu.jump_to_time') : t('viewer_menu.go_to')}
            data-testid="viewer-jump-input"
            class="w-44 rounded border border-zinc-700 bg-zinc-900 px-2 py-1 font-mono text-xs text-white focus:border-accent focus:outline-none"
            autofocus
            onkeydown={(e) => { if (e.key === 'Escape') { goToOpen = false; goToValue = ''; } }}
          />
          <button type="submit" class="rounded bg-accent px-2 py-1 text-xs font-medium text-on-accent">{t('viewer_menu.go')}</button>
        </form>
      </div>
    {/if}

    <!-- #513: the pill that opens the asset's own tool, top right, on the
         side its panel opens from. A model or sprite sheet has no other
         control in that corner. Below the host overlay, and gone while
         the whiteboard is open. On a phone it is only hidden while its
         sheet is up, so closing the sheet can give it focus back. The
         playlist's previous / next asset buttons are in the header
         above it, never on the canvas. -->
    {#if discoverableTool && !whiteboardOpen && (phone || !discoverableToolShown)}
      {@const PillIcon = discoverableTool.Icon}
      <button
        type="button"
        onclick={openDiscoverableTool}
        onkeydown={onToolPillKey}
        class="absolute right-3 top-3 z-10 inline-flex h-9 items-center gap-1.5 rounded-md border border-white/35 bg-black/50 px-3 text-sm text-white backdrop-blur-sm hover:bg-black/75 focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring"
        class:invisible={discoverableToolShown}
        aria-haspopup={phone ? 'dialog' : undefined}
        data-testid="viewer-tool-pill"
      >
        <PillIcon ctx={toolCtx} />
        {discoverableTool.id === 'sprite' ? t('viewer_menu.open_sprite_tools') : t('viewer_menu.open_3d_controls')}
      </button>
    {/if}

    <!-- Annotation overlay layer (placeholder for Phase 1.18.B-6).
         Sized to the viewport for now; B-6 will narrow it to the
         asset's rendered rect (image bounds, video frame, etc.) so
         annotations land on content, not letterboxing. -->
    <div class="pointer-events-none absolute inset-0 z-20" data-role="annotation-layer"></div>

    <!-- Host-provided canvas overlay (whiteboard, annotations).
         Renders OVER the asset. The side panel is reopened from the
         header, never from the canvas edge (#513). The host is
         responsible for the overlay's own positioning + pointer-event
         handling. -->
    {#if canvasOverlay}
      <div class="absolute inset-0 z-25">
        {@render canvasOverlay()}
      </div>
    {/if}
  </div><!-- /canvas -->

    <!-- Right pane: flex sibling of the canvas so opening it shrinks
         the canvas (asset stays centred in the visible region rather
         than drifting behind an overlay). Width-animates between
         w-96 (open) and w-0 (collapsed) for the same smooth slide the
         old translate-based overlay gave us. -->
    {#if paneEnabled && !phone}
      <div bind:this={dockedPaneEl} class="contents">
        <ToolPanelShell
          ctx={toolCtx}
          tools={mergedTools}
          bind:activeToolId
          bind:paneCollapsed
          bind:paneCompact
          onTogglePane={togglePane}
          {extraTips}
        />
      </div>
    {/if}
  </div><!-- /canvas+pane row -->

  <!-- #1829 — phone Details: the same tools and bodies, in a sheet over
       the full-width preview. Fixed overlay, so opening or closing it
       never resizes the canvas. Shared Modal: labelled dialog, visible
       Close, Escape (the viewer stays open; both key handlers defer to
       an aria-modal dialog), focus trap and restore to the Details
       button, and the fullscreen-aware portal so it shows inside
       browser fullscreen. Declared inside containerEl for that reason. -->
  {#if paneEnabled && phone}
    <Modal
      title={sheetToolLabel || t('viewer_menu.details')}
      open={detailsSheetOpen}
      onclose={() => (detailsSheetOpen = false)}
      variant="sheet"
      fullscreenAware
    >
      <!-- One-way `activeToolId`: the sheet DISPLAYS `sheetToolId` and
           never writes a selection back (the sheet variant skips the
           fallback write too). -->
      <ToolPanelShell
        ctx={toolCtx}
        tools={mergedTools}
        activeToolId={sheetToolId}
        {paneCollapsed}
        {paneCompact}
        onTogglePane={() => (detailsSheetOpen = false)}
        {extraTips}
        variant="sheet"
      />
    </Modal>
  {/if}

  <!-- Transport rail (only when the body has a timeline). Wrapped in
       a horizontally-scrollable container so Ctrl/Cmd + wheel can
       zoom the scrubber into a section of the timeline — same idiom
       MediaView uses on its waveform. The reset chip appears only
       when zoomed > 1×.

       Audiobook routes the same rail too — AudiobookView delegates
       transport to the shell so users get one consistent set of
       controls across video / audio / audiobook. The view itself
       just renders cover + meta + chapter-strip context. -->
  {#if controller.hasTimeline}
    {#if controller.kind !== 'audio'}
    <!-- #1834: audio has ONE seek control, the strip MediaView draws in
         the canvas (waveform, or a plain rail), so no second rail here.
         Video (#1836) and every other timeline keep this one. -->
    <!-- The rail wrapper exists so the hover thumbnail can escape the
         scroll container below it. `overflow-x-auto` (added with scrubber
         zoom) makes that container a clipping context on BOTH axes — CSS
         forces the other axis to `auto` when one is not `visible` — and it
         is `h-3`, so a 90-190px tall preview inside it was clipped to 12px
         and never appeared at all. -->
    <div class="relative">
    <!-- The zoom reset sits OUTSIDE the scroll container (#1836). Inside
         it, in normal flow, it pushed the inner track onto a second line
         that the 12px, overflow-hidden rail clipped away, so a zoomed rail
         could be neither clicked nor dragged. Positioned on the wrapper it
         stays pinned to the rail's left edge, as `sticky` kept it. -->
    {#if scrubberZoom > 1}
      <button
        type="button"
        onclick={resetScrubberZoom}
        class="absolute left-2 top-0 z-30 inline-flex h-3 items-center gap-1 rounded-b bg-black/80 px-1.5 text-[10px] font-mono leading-none text-white/90 hover:bg-black"
        title="Reset scrubber zoom (Ctrl/Cmd + Wheel to zoom)"
      >
        {scrubberZoom.toFixed(1)}× — reset
      </button>
    {/if}
    <div
      bind:this={scrubberScrollEl}
      class={`relative overflow-x-auto overflow-y-hidden bg-zinc-900 ${mediaTransport ? 'h-6' : 'h-3'}`}
    >
      <!-- The rail is a focusable slider while the media has a seek range;
           with no valid total yet it is an indeterminate, disabled
           progressbar with tabindex -1 (#1830). The dynamic role hides
           that pairing from the static tabindex check. -->
      <!-- svelte-ignore a11y_click_events_have_key_events, a11y_no_static_element_interactions, a11y_no_noninteractive_tabindex -->
      <div
        bind:this={scrubberEl}
        class={`relative h-full select-none ${seekAvailable ? 'cursor-crosshair' : 'cursor-default'}`}
        style:width={`${100 * scrubberZoom}%`}
        style:touch-action={kind === 'video' ? 'pan-y' : undefined}
        onmouseenter={() => (scrubberHovering = true)}
        onmousemove={onScrubberMove}
        onmouseleave={onScrubberLeave}
        onwheel={onScrubberWheel}
        onclick={onScrubberClick}
        onpointerdown={onScrubberPointerDown}
        onpointermove={onScrubberPointerMove}
        onpointerup={onScrubberPointerUp}
        onpointercancel={onScrubberPointerCancel}
        onlostpointercapture={onScrubberPointerCancel}
        data-scrubbing={scrubbing ? 'true' : undefined}
        role={seekAvailable ? 'slider' : 'progressbar'}
        aria-disabled={seekAvailable ? undefined : 'true'}
        aria-valuenow={!seekAvailable ? undefined : timeAddressed ? railNowS : controller.currentFrame}
        aria-valuemin={seekAvailable ? 0 : undefined}
        aria-valuemax={!seekAvailable ? undefined : timeAddressed ? railMaxS : controller.totalFrames || 0}
        aria-valuetext={timeAddressed && seekAvailable
          ? railChapter
            ? t('viewer_menu.scrub_position_chapter', {
                position: formatElapsed(railNowS),
                duration: formatElapsed(railMaxS),
                chapter: railChapter,
              })
            : t('viewer_menu.scrub_position', {
                position: formatElapsed(railNowS),
                duration: formatElapsed(railMaxS),
              })
          : undefined}
        aria-label="Scrubber"
        data-testid="viewer-scrubber"
        tabindex={seekAvailable ? 0 : -1}
      >
        <div class="absolute inset-y-0 left-0 bg-accent/60" style="width: {playheadPct}%"></div>
        {#if loopIn !== null && loopOut !== null && loopOut > loopIn}
          <div class="absolute inset-y-0 bg-yellow-500/30" style="left: {loopInPct}%; width: {loopOutPct - loopInPct}%"></div>
        {/if}
        <!-- Chapter ticks (audiobook only) — thin vertical lines at
             each chapter boundary so the user can visually orient
             "I'm 2/3 through chapter 4" without scrubbing. The
             dedicated AudiobookView used to ship its own scrubber
             with these ticks; we moved them onto the shell's rail
             so there's exactly one progress bar. -->
        {#if kind === 'audiobook' && audiobookSession && audiobookSession.chapters.length > 1 && audiobookSession.durationS > 0}
          {#each audiobookSession.chapters as ch, i (i)}
            {#if i > 0}
              <span
                class="pointer-events-none absolute inset-y-0 w-px bg-white/40"
                style="left: {(ch.start / audiobookSession.durationS) * 100}%"
                data-testid="viewer-chapter-tick"
              ></span>
            {/if}
          {/each}
        {/if}
        <!-- Bookmark diamonds (audiobook only). Click to jump back. -->
        {#if kind === 'audiobook' && audiobookSession && audiobookSession.durationS > 0}
          {#each audiobookSession.bookmarks as bm (bm.createdAt)}
            <button
              type="button"
              onclick={(ev) => { ev.stopPropagation(); audiobookSession?.seekTo?.(bm.time); }}
              class="absolute top-[-3px] h-[9px] w-[9px] -translate-x-1/2 rotate-45 cursor-pointer rounded-sm bg-yellow-400 shadow hover:scale-150"
              style="left: {(bm.time / audiobookSession.durationS) * 100}%"
              title={bm.note ? `${Math.round(bm.time)}s — ${bm.note}` : `Bookmark at ${Math.round(bm.time)}s`}
              aria-label="Jump to bookmark"
            ></button>
          {/each}
        {/if}
        <div class="absolute inset-y-0 w-px bg-white" style="left: {playheadPct}%"></div>
      </div>
    </div>
    <!-- In Frame review the full-size canvas is the preview; the sampled
         sprite (cells at least 0.2 s apart) would disagree with it. -->
    {#if previewOpen && hoverTime !== null}
      <!-- Sized from the VTT's own `#xywh` rectangle, never from a
           hardcoded cell size — the sheet's cells take the source's
           aspect ratio (#761), so a portrait clip's preview is a
           portrait box, and the cell's pixel size is free to move (it
           went 160 -> 240 in #811 with no change here). -->
      <div
        bind:this={previewEl}
        class={`pointer-events-none absolute z-30 whitespace-nowrap rounded border border-zinc-700 bg-black p-1 shadow-xl ${mediaTransport ? 'bottom-7' : 'bottom-4'}`}
        style="left: {previewLeft}px"
        data-testid="viewer-scrub-preview"
      >
        {#if previewCell && sheet && previewScale > 0}
          <div class="mx-auto bg-zinc-950" style="width: {previewCell.w * previewScale}px; height: {previewCell.h * previewScale}px; background-image: url({previewCell.src}); background-position: -{previewCell.x * previewScale}px -{previewCell.y * previewScale}px; background-size: {sheet.w * previewScale}px {sheet.h * previewScale}px;"></div>
        {/if}
        <div class="flex justify-center font-mono text-[10px]">
          <span bind:this={previewTimeEl} class={previewCell ? 'pt-1' : ''} data-testid="viewer-scrub-preview-time">{controller.formatAnchor(Math.round(hoverTime * controller.fps))}</span>
        </div>
      </div>
    {/if}
    </div>
    {/if}
    {#if mediaTransport}
    <!-- #1830 media transport, width-aware. Always one click, at every
         width down to 320px: play/pause, short back and forward seek, the
         one elapsed / total clock, mute, Playback settings and fullscreen.
         Where the transport is wide enough (measured on the transport
         itself, so the dialog, maximize and the Details pane all count) it
         also shows direct speed choices and loop in / out. Settings holds
         only what is not shown directly: the remaining rates, the long
         seeks or steps, Jump, clear loop and the shortcut hints, and a
         group with nothing in it is not drawn. Below the one-row width the
         clock takes a compact row of its own above the buttons. -->
    {#snippet volumeSlider(testId: string, widthClass: string)}
      <input
        type="range"
        min="0"
        max="100"
        step="1"
        value={volumePct}
        oninput={onVolumeInput}
        onkeydown={onVolumeKey}
        aria-label={t('viewer_menu.transport_volume')}
        aria-valuetext={volumeText}
        class={`h-9 shrink-0 cursor-pointer rounded-md accent-accent focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring ${widthClass}`}
        data-testid={testId}
      />
    {/snippet}
    {#snippet frameCounter()}
      {#if frameReview}
        {#if frameEditing}
          <span bind:this={frameEditorEl} class="relative flex shrink-0 items-center gap-1" data-testid="viewer-frame-editor">
            <input
              bind:this={frameInputEl}
              bind:value={frameDraft}
              type="text"
              inputmode="numeric"
              autocomplete="off"
              spellcheck="false"
              aria-label={t('viewer_menu.frame_input_label')}
              aria-invalid={frameError ? 'true' : undefined}
              aria-describedby={frameError ? 'viewer-frame-error' : frameReview.frameCount !== null ? 'viewer-frame-range' : undefined}
              class={`h-9 w-16 rounded border bg-surface px-1.5 font-mono text-xs tabular-nums text-fg focus:outline-none focus-visible:ring-2 focus-visible:ring-ring ${frameError ? 'border-danger' : 'border-border focus:border-accent'}`}
              data-testid="viewer-frame-input"
              onkeydown={onFrameKey}
              onblur={onFrameBlur}
            />
            {#if frameReview.frameCount !== null}
              <span id="viewer-frame-range" class="shrink-0 font-mono text-xs text-fg-muted" aria-label={t('viewer_menu.frame_range_label', { max: frameReview.frameCount - 1 })} data-testid="viewer-frame-range"
                >{t('viewer_menu.frame_range', { max: frameReview.frameCount - 1 })}</span
              >
            {/if}
            {#if frameError}
              <span
                bind:this={frameErrorEl}
                id="viewer-frame-error"
                role="alert"
                class="absolute bottom-full z-30 mb-2 w-max max-w-[calc(100vw-1rem)] rounded border border-danger/40 bg-surface-elevated px-2 py-1 text-xs text-danger shadow-lg"
                data-testid="viewer-frame-error">{frameError}</span
              >
            {/if}
          </span>
        {:else}
          {@const shown = frameReview.state === 'active' && frameReview.ordinal !== null && frameReview.frameCount !== null ? frameReview.ordinal : null}
          <button
            bind:this={frameOpenerEl}
            type="button"
            onclick={() => { frameSubmitSeq++; void openFrameEdit(); }}
            class={`inline-flex h-9 min-w-9 shrink-0 items-center rounded-md px-1.5 font-mono text-xs tabular-nums hover:bg-state-hover focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring ${shown !== null ? 'bg-state-selected text-fg' : 'border border-border text-fg-muted'}`}
            title={t('viewer_menu.frame_goto')}
            aria-label={shown !== null ? t('viewer_menu.frame_goto_current', { n: shown, total: frameReview.frameCount ?? 0 }) : t('viewer_menu.frame_goto')}
            data-testid="viewer-frame-goto"
          >
            {#if shown !== null}
              <!-- The source frame on screen (0-based) of the verified count,
                   shown only after it was painted. -->
              <span data-testid="viewer-frame-readout">{t('viewer_menu.frame_readout', { n: shown, total: frameReview.frameCount ?? 0 })}</span>
            {:else}
              {t('viewer_menu.frame_goto')}
            {/if}
          </button>
        {/if}
        {#if frameReview.state === 'opening'}
          <span class="min-w-0 truncate text-xs text-fg-muted" role="status" data-testid="viewer-frame-status">{t('viewer_menu.frame_review_opening')}</span>
        {:else if frameReview.state === 'unavailable'}
          <span class="min-w-0 truncate text-xs text-fg-muted" role="status" data-testid="viewer-frame-status">{t('viewer_menu.frame_review_unavailable')}</span>
        {/if}
      {/if}
    {/snippet}
    <div
      bind:this={transportEl}
      class="min-w-0 border-t border-border bg-surface-elevated px-2 py-1 text-fg"
      style:--transport-menu-room={transportMenuRoom !== null ? `${transportMenuRoom}px` : null}
      data-testid="viewer-transport"
      data-layout={transportWide ? 'wide' : transportOneRow ? 'row' : 'stacked'}
    >
      {#if !transportOneRow}
        <div class="flex min-w-0 items-center gap-2">
          <div class="min-w-0 truncate px-1 font-mono text-xs leading-5 tabular-nums text-fg-muted" data-testid="viewer-transport-time"
            >{controller.formatAnchor(controller.currentFrame)} / {transportTotal}</div
          >
          {@render frameCounter()}
        </div>
      {/if}
      <div class="flex min-w-0 items-center gap-1">
        <button
          type="button"
          onclick={() => controller.togglePlay()}
          class={TRANSPORT_CONTROL}
          title="{controller.playing ? t('viewer_menu.transport_pause') : t('viewer_menu.transport_play')} (K)"
          aria-label={controller.playing ? t('viewer_menu.transport_pause') : t('viewer_menu.transport_play')}
          data-testid="viewer-transport-play"
        >
          {#if controller.playing}
            <svg xmlns="http://www.w3.org/2000/svg" width="16" height="16" viewBox="0 0 24 24" fill="currentColor" aria-hidden="true"><rect x="6" y="4" width="4" height="16" rx="1" /><rect x="14" y="4" width="4" height="16" rx="1" /></svg>
          {:else}
            <svg xmlns="http://www.w3.org/2000/svg" width="16" height="16" viewBox="0 0 24 24" fill="currentColor" aria-hidden="true"><path d="M7 4.5v15a1 1 0 0 0 1.5.86l12-7.5a1 1 0 0 0 0-1.72l-12-7.5A1 1 0 0 0 7 4.5z" /></svg>
          {/if}
        </button>
        {#if timeAddressed}
          <button type="button" onclick={() => step(-1, false)} class={TRANSPORT_CONTROL} disabled={!seekAvailable} title="{reviewing ? t('viewer_menu.frame_prev') : t('viewer_menu.seek_back', { seconds: seekBackS })} (←)" aria-label={reviewing ? t('viewer_menu.frame_prev') : t('viewer_menu.seek_back', { seconds: seekBackS })} data-testid="viewer-seek-back">
            {#if numberedSkips}
              <!-- #1843: the skip amount, shown as well as named. -->
              <span class="relative inline-flex h-7 w-7 items-center justify-center" aria-hidden="true">
                <svg xmlns="http://www.w3.org/2000/svg" width="26" height="26" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.75" stroke-linecap="round" stroke-linejoin="round" class="absolute inset-0 m-auto"><path d="M3 12a9 9 0 1 0 3-6.7" /><polyline points="3 3 3 8 8 8" /></svg>
                <span class="relative mt-0.5 font-mono text-[9px] font-semibold leading-none tabular-nums" data-testid="viewer-seek-back-amount">{seekBackS}</span>
              </span>
            {:else}
              <svg xmlns="http://www.w3.org/2000/svg" width="16" height="16" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true"><polyline points="11 17 6 12 11 7" /><polyline points="18 17 13 12 18 7" /></svg>
            {/if}
          </button>
          <button type="button" onclick={() => step(1, false)} class={TRANSPORT_CONTROL} disabled={!seekAvailable} title="{reviewing ? t('viewer_menu.frame_next') : t('viewer_menu.seek_forward', { seconds: seekForwardS })} (→)" aria-label={reviewing ? t('viewer_menu.frame_next') : t('viewer_menu.seek_forward', { seconds: seekForwardS })} data-testid="viewer-seek-forward">
            {#if numberedSkips}
              <span class="relative inline-flex h-7 w-7 items-center justify-center" aria-hidden="true">
                <svg xmlns="http://www.w3.org/2000/svg" width="26" height="26" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.75" stroke-linecap="round" stroke-linejoin="round" class="absolute inset-0 m-auto"><path d="M21 12a9 9 0 1 1-3-6.7" /><polyline points="21 3 21 8 16 8" /></svg>
                <span class="relative mt-0.5 font-mono text-[9px] font-semibold leading-none tabular-nums" data-testid="viewer-seek-forward-amount">{seekForwardS}</span>
              </span>
            {:else}
              <svg xmlns="http://www.w3.org/2000/svg" width="16" height="16" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true"><polyline points="13 17 18 12 13 7" /><polyline points="6 17 11 12 6 7" /></svg>
            {/if}
          </button>
        {:else}
          <button type="button" onclick={() => step(-1, false)} class={TRANSPORT_CONTROL} disabled={!seekAvailable} title="{t('viewer_menu.transport_step_back')} (,)" aria-label={t('viewer_menu.transport_step_back')} data-testid="viewer-seek-back">
            <svg xmlns="http://www.w3.org/2000/svg" width="16" height="16" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true"><polyline points="11 17 6 12 11 7" /><polyline points="18 17 13 12 18 7" /></svg>
          </button>
          <button type="button" onclick={() => step(1, false)} class={TRANSPORT_CONTROL} disabled={!seekAvailable} title="{t('viewer_menu.transport_step_forward')} (.)" aria-label={t('viewer_menu.transport_step_forward')} data-testid="viewer-seek-forward">
            <svg xmlns="http://www.w3.org/2000/svg" width="16" height="16" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true"><polyline points="13 17 18 12 13 7" /><polyline points="6 17 11 12 6 7" /></svg>
          </button>
        {/if}
        {#if transportOneRow}
          <span
            class="min-w-0 truncate px-1 font-mono text-xs tabular-nums text-fg-muted"
            data-testid="viewer-transport-time"
            >{controller.formatAnchor(controller.currentFrame)} / {transportTotal}</span
          >
        {/if}
        {#if transportOneRow}
          {@render frameCounter()}
        {/if}
        <span class="flex-1"></span>
        {#if transportWide}
          <div class="flex shrink-0 items-center gap-0.5" role="group" aria-label={t('viewer_menu.transport_speed')}>
            {#each directRates as r (r)}
              <button
                type="button"
                onclick={() => controller.setRate(r)}
                class={`inline-flex h-9 min-w-9 shrink-0 items-center justify-center rounded-md px-1.5 font-mono text-xs hover:bg-state-hover focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring ${controller.rate === r ? 'bg-state-selected text-on-accent-container' : 'text-fg-muted'}`}
                aria-pressed={controller.rate === r}
                >{r}×</button
              >
            {/each}
          </div>
          <span class="mx-1 h-5 w-px shrink-0 bg-border" aria-hidden="true"></span>
          <button
            type="button"
            onclick={() => (controller.loopIn = controller.currentFrame)}
            disabled={!seekAvailable}
            class={`${TRANSPORT_CONTROL} ${loopIn !== null ? 'bg-state-selected text-accent' : ''}`}
            title={t('viewer_menu.transport_loop_in')}
            aria-label={t('viewer_menu.transport_loop_in')}
            data-testid="viewer-loop-in"
          >
            <svg xmlns="http://www.w3.org/2000/svg" width="16" height="16" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true"><path d="M9 4H6v16h3" /><path d="M13 12h6" /><polyline points="16 9 19 12 16 15" /></svg>
            {#if loopIn !== null}<span class="sr-only">({controller.formatAnchor(loopIn)})</span>{/if}
          </button>
          <button
            type="button"
            onclick={() => (controller.loopOut = controller.currentFrame)}
            disabled={!seekAvailable}
            class={`${TRANSPORT_CONTROL} ${loopOut !== null ? 'bg-state-selected text-accent' : ''}`}
            title={t('viewer_menu.transport_loop_out')}
            aria-label={t('viewer_menu.transport_loop_out')}
            data-testid="viewer-loop-out"
          >
            <svg xmlns="http://www.w3.org/2000/svg" width="16" height="16" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true"><path d="M15 4h3v16h-3" /><path d="M5 12h6" /><polyline points="8 9 11 12 8 15" /></svg>
            {#if loopOut !== null}<span class="sr-only">({controller.formatAnchor(loopOut)})</span>{/if}
          </button>
        {/if}
        {#if captions}
          <button
            type="button"
            onclick={() => captions.setEnabled(!captions.enabled)}
            class={`${TRANSPORT_CONTROL} ${captions.enabled ? 'bg-state-selected text-accent' : ''}`}
            title={t('viewer_menu.transport_captions')}
            aria-label={t('viewer_menu.transport_captions')}
            aria-pressed={captions.enabled}
            data-testid="viewer-transport-captions"
          >
            <svg xmlns="http://www.w3.org/2000/svg" width="18" height="18" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true"><rect x="2" y="5" width="20" height="14" rx="2" /><path d="M10 10.2a2 2 0 1 0 0 3.6" /><path d="M17 10.2a2 2 0 1 0 0 3.6" /></svg>
          </button>
        {/if}
        {#if controller.mute}
          {@const muteLabel = controller.mute.muted ? t('viewer_menu.transport_unmute') : t('viewer_menu.transport_mute')}
          <button
            type="button"
            onclick={() => controller.mute?.toggle()}
            class={TRANSPORT_CONTROL}
            title={muteLabel}
            aria-label={muteLabel}
            data-testid="viewer-transport-mute"
          >
            {#if controller.mute.muted}
              <svg xmlns="http://www.w3.org/2000/svg" width="16" height="16" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true"><polygon points="11 5 6 9 2 9 2 15 6 15 11 19 11 5" /><line x1="23" y1="9" x2="17" y2="15" /><line x1="17" y1="9" x2="23" y2="15" /></svg>
            {:else}
              <svg xmlns="http://www.w3.org/2000/svg" width="16" height="16" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true"><polygon points="11 5 6 9 2 9 2 15 6 15 11 19 11 5" /><path d="M15.54 8.46a5 5 0 0 1 0 7.07" /><path d="M19.07 4.93a10 10 0 0 1 0 14.14" /></svg>
            {/if}
          </button>
          {#if volumeInline}
            {@render volumeSlider('viewer-transport-volume', 'w-24')}
          {/if}
        {/if}
        <!-- Width: right-aligned to this anchor, which sits left of the
             Fullscreen control. The same reserve as the compact header's
             More (everything to the anchor's right plus a margin) keeps the
             LEFT edge on screen at 320px too, classic scrollbar included;
             17rem wherever there is room. Height: see transportMenuRoom. -->
        <!-- A measuring hook, not a control: the Menu's own button inside is
             the interactive element; pointerdown/focusin only record the room
             above before the menu opens. -->
        <!-- svelte-ignore a11y_no_static_element_interactions -->
        <span
          bind:this={transportMenuAnchor}
          class="relative inline-flex shrink-0"
          onpointerdown={measureTransportMenuRoom}
          onfocusin={measureTransportMenuRoom}
        >
        <Menu
          align="right"
          triggerTestId="viewer-transport-settings"
          panelTestId="viewer-transport-menu"
          panelClass="bottom-full mb-1 w-[min(17rem,calc(100vw-4.5rem))] max-h-[min(var(--transport-menu-room,60vh),60vh,28rem)] overflow-y-auto"
          triggerClass="inline-flex shrink-0 rounded-md focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring"
        >
          {#snippet trigger({ open })}
            <span
              class={`${TRANSPORT_CONTROL} ${open ? 'bg-state-selected text-fg' : ''}`}
              title={t('viewer_menu.transport_settings')}
              aria-label={t('viewer_menu.transport_settings')}
            >
              <svg xmlns="http://www.w3.org/2000/svg" width="16" height="16" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true"><circle cx="12" cy="12" r="3" /><path d="M19.4 15a1.65 1.65 0 0 0 .33 1.82l.06.06a2 2 0 1 1-2.83 2.83l-.06-.06a1.65 1.65 0 0 0-1.82-.33 1.65 1.65 0 0 0-1 1.51V21a2 2 0 1 1-4 0v-.09A1.65 1.65 0 0 0 9 19.4a1.65 1.65 0 0 0-1.82.33l-.06.06a2 2 0 1 1-2.83-2.83l.06-.06A1.65 1.65 0 0 0 4.68 15a1.65 1.65 0 0 0-1.51-1H3a2 2 0 1 1 0-4h.09A1.65 1.65 0 0 0 4.6 9a1.65 1.65 0 0 0-.33-1.82l-.06-.06a2 2 0 1 1 2.83-2.83l.06.06A1.65 1.65 0 0 0 9 4.68a1.65 1.65 0 0 0 1-1.51V3a2 2 0 1 1 4 0v.09a1.65 1.65 0 0 0 1 1.51 1.65 1.65 0 0 0 1.82-.33l.06-.06a2 2 0 1 1 2.83 2.83l-.06.06A1.65 1.65 0 0 0 19.4 9a1.65 1.65 0 0 0 1.51 1H21a2 2 0 1 1 0 4h-.09a1.65 1.65 0 0 0-1.51 1z" /></svg>
            </span>
          {/snippet}

          {#if frameReview}
            <div role="group" aria-labelledby="viewer-transport-review">
              <div class={TRANSPORT_SECTION} id="viewer-transport-review">{t('viewer_menu.frame_review_section')}</div>
              <button type="button" role="menuitem" onclick={toggleFrameReview} class={TRANSPORT_ITEM} data-testid="viewer-frame-review">
                <span>{t('viewer_menu.frame_review')}</span>
                {#if reviewing}
                  <span aria-hidden="true">✓</span>
                  <span class="sr-only">{t('viewer_menu.tool_active')}</span>
                {/if}
              </button>
            </div>
            <div class="my-1 h-px bg-border"></div>
          {/if}
          {#if controller.mute && !volumeInline}
            <button type="button" role="menuitem" aria-haspopup="dialog" onclick={openVolumeFromMenu} class={TRANSPORT_ITEM} data-testid="viewer-transport-volume-item">
              <span>{t('viewer_menu.transport_volume')}</span>
              <span class="font-mono text-xs text-fg-muted">{volumeText}</span>
            </button>
            <div class="my-1 h-px bg-border"></div>
          {/if}
          <div role="group" aria-labelledby="viewer-transport-speed">
            <div class={TRANSPORT_SECTION} id="viewer-transport-speed">{t('viewer_menu.transport_speed')}</div>
            {#each menuRates as r (r)}
              <button type="button" role="menuitem" onclick={() => controller.setRate(r)} class={TRANSPORT_ITEM}>
                <span>{r}×</span>
                {#if controller.rate === r}
                  <span aria-hidden="true">✓</span>
                  <span class="sr-only">{t('viewer_menu.tool_active')}</span>
                {/if}
              </button>
            {/each}
          </div>
          {#if captions && captions.tracks.length > 1}
            <!-- Captions (#1830): which declared track, or off. A choice
                 applies at once and leaves play state, volume and time
                 alone; the menu stays open on the checked item. -->
            <div class="my-1 h-px bg-border"></div>
            <div role="group" aria-labelledby="viewer-transport-captions-group" data-testid="viewer-captions-menu">
              <div class={TRANSPORT_SECTION} id="viewer-transport-captions-group">{t('viewer_menu.transport_captions')}</div>
              <button type="button" role="menuitemradio" aria-checked={!captions.enabled} onclick={() => captions.setEnabled(false)} class={TRANSPORT_ITEM}>
                <span>{t('viewer_menu.transport_captions_off')}</span>
                {#if !captions.enabled}<span aria-hidden="true">✓</span>{/if}
              </button>
              {#each captions.tracks as tr (tr.id)}
                {@const on = captions.enabled && captions.selected === tr.id}
                <button type="button" role="menuitemradio" aria-checked={on} onclick={() => captions.select(tr.id)} class={TRANSPORT_ITEM} lang={tr.lang || undefined}>
                  <span>{tr.label}</span>
                  {#if on}<span aria-hidden="true">✓</span>{/if}
                </button>
              {/each}
            </div>
          {/if}
          <div class="my-1 h-px bg-border"></div>
          <div role="group" aria-labelledby="viewer-transport-seek">
            <div class={TRANSPORT_SECTION} id="viewer-transport-seek">{t('viewer_menu.transport_seek')}</div>
            {#if timeAddressed}
              <button type="button" role="menuitem" onclick={() => step(-1, true)} class={TRANSPORT_ITEM} disabled={!seekAvailable} data-testid="viewer-seek-back-long">{reviewing ? t('viewer_menu.frame_back_10') : t('viewer_menu.seek_back', { seconds: seekLongS })}<span class="font-mono text-xs text-fg-muted">⇧←</span></button>
              <button type="button" role="menuitem" onclick={() => step(1, true)} class={TRANSPORT_ITEM} disabled={!seekAvailable} data-testid="viewer-seek-forward-long">{reviewing ? t('viewer_menu.frame_forward_10') : t('viewer_menu.seek_forward', { seconds: seekLongS })}<span class="font-mono text-xs text-fg-muted">⇧→</span></button>
            {:else}
              <button type="button" role="menuitem" onclick={() => step(-1, true)} class={TRANSPORT_ITEM} disabled={!seekAvailable}>{t('viewer_menu.transport_step_back_long')}<span class="font-mono text-xs text-fg-muted">⇧←</span></button>
              <button type="button" role="menuitem" onclick={() => step(1, true)} class={TRANSPORT_ITEM} disabled={!seekAvailable}>{t('viewer_menu.transport_step_forward_long')}<span class="font-mono text-xs text-fg-muted">⇧→</span></button>
            {/if}
            <button type="button" role="menuitem" onclick={openJumpFromMenu} class={TRANSPORT_ITEM} disabled={!seekAvailable} data-testid="viewer-transport-jump">
              {timeAddressed ? t('viewer_menu.jump_to_time') : t('viewer_menu.transport_jump')}
            </button>
          </div>
          {#if !transportWide || loopIn !== null || loopOut !== null}
            <div class="my-1 h-px bg-border"></div>
            <div role="group" aria-labelledby="viewer-transport-loop">
              <div class={TRANSPORT_SECTION} id="viewer-transport-loop">{t('viewer_menu.transport_loop')}</div>
              {#if !transportWide}
                <button type="button" role="menuitem" onclick={() => (controller.loopIn = controller.currentFrame)} class={TRANSPORT_ITEM} disabled={!seekAvailable} data-testid="viewer-loop-in">
                  <span>{t('viewer_menu.transport_loop_in')}</span>
                  {#if loopIn !== null}<span class="font-mono text-xs text-fg-muted">({controller.formatAnchor(loopIn)})</span>{/if}
                </button>
                <button type="button" role="menuitem" onclick={() => (controller.loopOut = controller.currentFrame)} class={TRANSPORT_ITEM} disabled={!seekAvailable} data-testid="viewer-loop-out">
                  <span>{t('viewer_menu.transport_loop_out')}</span>
                  {#if loopOut !== null}<span class="font-mono text-xs text-fg-muted">({controller.formatAnchor(loopOut)})</span>{/if}
                </button>
              {/if}
              {#if loopIn !== null || loopOut !== null}
                <button type="button" role="menuitem" onclick={() => { controller.loopIn = null; controller.loopOut = null; }} class={TRANSPORT_ITEM}>
                  {t('viewer_menu.transport_loop_clear')}
                </button>
              {/if}
            </div>
          {/if}
          <div class="my-1 h-px bg-border"></div>
          <div class={TRANSPORT_SECTION}>{t('viewer_menu.transport_shortcuts')}</div>
          <p class="px-3 pb-2 text-xs leading-relaxed text-fg-muted" data-testid="viewer-transport-shortcuts">
            {t('viewer_menu.transport_shortcuts_hint', {
              arrows: !timeAddressed
                ? t('viewer_menu.transport_arrows_frames')
                : seekBackS === seekForwardS
                  ? t('viewer_menu.transport_arrows_time', { short: seekBackS, long: seekLongS })
                  : t('viewer_menu.transport_arrows_time_split', { back: seekBackS, forward: seekForwardS, long: seekLongS }),
            })}
          </p>
        </Menu>
        {#if volumeOpen && controller.mute && !volumeInline}
          <!-- Volume panel (#1830): viewer-owned, opened from Playback
               settings; same placement and width rule as that menu. -->
          <div
            bind:this={volumePanelEl}
            role="dialog"
            aria-label={t('viewer_menu.transport_volume')}
            tabindex="-1"
            class="absolute bottom-full right-0 z-40 mb-1 w-[min(17rem,calc(100vw-4.5rem))] rounded-md border border-border bg-surface-elevated p-2 text-fg shadow-lg"
            onkeydown={onVolumePanelKey}
            onfocusout={onVolumePanelFocusOut}
            data-testid="viewer-volume-panel"
          >
            <div class="flex items-center gap-2">
              <span class="pl-1 text-sm font-medium">{t('viewer_menu.transport_volume')}</span>
              <span class="flex-1 text-right font-mono text-xs text-fg-muted" aria-hidden="true">{volumeText}</span>
              <button
                type="button"
                onclick={() => closeVolume(true)}
                class={TRANSPORT_CONTROL}
                aria-label={t('viewer_menu.close')}
                title={t('viewer_menu.close')}
                data-testid="viewer-volume-close"
              >
                <svg xmlns="http://www.w3.org/2000/svg" width="16" height="16" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true"><line x1="18" y1="6" x2="6" y2="18" /><line x1="6" y1="6" x2="18" y2="18" /></svg>
              </button>
            </div>
            {@render volumeSlider('viewer-volume-slider', 'w-full')}
          </div>
        {/if}
        </span>
        <button
          type="button"
          onclick={toggleFullscreen}
          class={TRANSPORT_CONTROL}
          title={isFullscreen ? t('viewer_menu.fullscreen_exit') : t('viewer_menu.fullscreen_enter')}
          aria-label={isFullscreen ? t('viewer_menu.fullscreen_exit') : t('viewer_menu.fullscreen_enter')}
          aria-pressed={isFullscreen}
          data-testid="viewer-transport-fullscreen"
        >
          {#if isFullscreen}
            <svg xmlns="http://www.w3.org/2000/svg" width="16" height="16" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true"><path d="M8 3v3a2 2 0 0 1-2 2H3" /><path d="M21 8h-3a2 2 0 0 1-2-2V3" /><path d="M3 16h3a2 2 0 0 1 2 2v3" /><path d="M16 21v-3a2 2 0 0 1 2-2h3" /></svg>
          {:else}
            <svg xmlns="http://www.w3.org/2000/svg" width="16" height="16" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true"><path d="M3 7V3h4" /><path d="M21 7V3h-4" /><path d="M3 17v4h4" /><path d="M21 17v4h-4" /></svg>
          {/if}
        </button>
      </div>
    </div>
    {:else}
    <div class="flex items-center gap-3 border-t border-zinc-800 bg-zinc-950 px-3 py-2 text-sm">
      {#if timeAddressed}
        <button type="button" onclick={() => step(-1, true)} class="px-1.5 py-0.5 hover:bg-zinc-800" title="{t('viewer_menu.seek_back', { seconds: seekLongS })} (Shift+←)" aria-label={t('viewer_menu.seek_back', { seconds: seekLongS })} data-testid="viewer-seek-back-long">⏮</button>
        <button type="button" onclick={() => step(-1, false)} class="px-1.5 py-0.5 hover:bg-zinc-800" title="{t('viewer_menu.seek_back', { seconds: seekBackS })} (←)" aria-label={t('viewer_menu.seek_back', { seconds: seekBackS })} data-testid="viewer-seek-back">◀|</button>
      {:else}
        <button type="button" onclick={() => step(-1, true)} class="px-1.5 py-0.5 hover:bg-zinc-800" title="−10 (Shift+←)">⏮</button>
        <button type="button" onclick={() => step(-1, false)} class="px-1.5 py-0.5 hover:bg-zinc-800" title="Step back (,)">◀|</button>
      {/if}
      <button type="button" onclick={() => controller.togglePlay()} class="rounded bg-zinc-800 px-3 py-1 font-medium hover:bg-zinc-700" title="Play/Pause (K)">
        {controller.playing ? '⏸' : '▶'}
      </button>
      {#if timeAddressed}
        <button type="button" onclick={() => step(1, false)} class="px-1.5 py-0.5 hover:bg-zinc-800" title="{t('viewer_menu.seek_forward', { seconds: seekForwardS })} (→)" aria-label={t('viewer_menu.seek_forward', { seconds: seekForwardS })} data-testid="viewer-seek-forward">|▶</button>
        <button type="button" onclick={() => step(1, true)} class="px-1.5 py-0.5 hover:bg-zinc-800" title="{t('viewer_menu.seek_forward', { seconds: seekLongS })} (Shift+→)" aria-label={t('viewer_menu.seek_forward', { seconds: seekLongS })} data-testid="viewer-seek-forward-long">⏭</button>
      {:else}
        <button type="button" onclick={() => step(1, false)} class="px-1.5 py-0.5 hover:bg-zinc-800" title="Step fwd (.)">|▶</button>
        <button type="button" onclick={() => step(1, true)} class="px-1.5 py-0.5 hover:bg-zinc-800" title="+10 (Shift+→)">⏭</button>
      {/if}
      <span class="mx-2 h-4 w-px bg-zinc-800"></span>
      {#each playRateChips as r}
        <button type="button" onclick={() => controller.setRate(r)} class="px-1.5 py-0.5 text-xs hover:bg-zinc-800" class:bg-zinc-800={controller.rate === r} title="Speed {r}×">{r}×</button>
      {/each}
      <span class="mx-2 h-4 w-px bg-zinc-800"></span>
      <button type="button" onclick={() => (controller.loopIn = controller.currentFrame)} class="px-1.5 py-0.5 text-xs hover:bg-zinc-800" title="Mark loop in (I)" data-testid="viewer-loop-in">
        Loop in {loopIn !== null ? (timeAddressed ? `(${controller.formatAnchor(loopIn)})` : `(f${loopIn})`) : ''}
      </button>
      <button type="button" onclick={() => (controller.loopOut = controller.currentFrame)} class="px-1.5 py-0.5 text-xs hover:bg-zinc-800" title="Mark loop out (O)" data-testid="viewer-loop-out">
        Loop out {loopOut !== null ? (timeAddressed ? `(${controller.formatAnchor(loopOut)})` : `(f${loopOut})`) : ''}
      </button>
      {#if loopIn !== null || loopOut !== null}
        <button type="button" onclick={() => { controller.loopIn = null; controller.loopOut = null; }} class="px-1.5 py-0.5 text-xs text-zinc-400 hover:text-white" title="Clear loop (⌫)">clear</button>
      {/if}
      <span class="ml-auto font-mono text-xs text-zinc-400">
        JKL · ⇧← → · I/O loop · 1-5 speed · G goto · F fullscreen · ⌘wheel zoom
      </span>
    </div>
    {/if}
  {/if}
</div>
