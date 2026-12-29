<!-- SPDX-License-Identifier: AGPL-3.0-only -->
<!-- Copyright (C) 2026 Kenneth Blossom -->
<script lang="ts">
  // The viewer's header (#1828): the artwork comes first.
  //
  //   [ title / member · author   AI label ] [ Assets ‹ › ] [ Edit · view toggles · More · window ]
  //
  // The title block is the primary text: the post title, or the asset's
  // own name on the standalone route, with the current member, the
  // author or the file's type and size underneath. Below `sm` it takes a
  // row of its own so a phone gets a readable title instead of a
  // zero-width one squeezed between two menus (it measured 0px at 390px
  // before #1828, with the bar 10px wider than the screen).
  //
  // One row of common actions, at the end on desktop:
  //   - Edit: a menu of the edit actions the host wired, rendered only
  //     when there is at least one. A viewer who cannot edit sees no
  //     disabled "coming soon" stubs.
  //   - Tile, reset, fullscreen, side panel: direct toggles with pressed
  //     states. The panel toggle names the tool the panel is showing.
  //   - More: the side-panel tool picker, the file actions and the file
  //     info that used to be spread across File, About and Tools.
  //   - Maximize/Restore and Close: the window's own controls, last.
  //
  // Colours come from the theme tokens, so the header follows light and
  // dark like the rest of the app.

  import type { Snippet } from 'svelte';
  import Menu from '$components/Menu.svelte';
  import { t } from '$stores/lang.svelte';
  import type { ViewAsset, ViewController } from './controller';
  import { formatElapsed } from './controller';
  import type { ToolContext, ToolDef } from './tools/contract';
  import AiProvenanceBadge from '$components/AiProvenanceBadge.svelte';

  interface Props {
    asset: ViewAsset;
    controller: ViewController;
    paneCollapsed: boolean;
    paneEnabled: boolean;
    isFullscreen: boolean;
    /** The header's title block. Replaces the default filename + type
        and size lines; PostHost passes the post title over the current
        member and the author. Render a primary line and an optional
        secondary line: the block stacks them. */
    titleSlot?: Snippet;
    /** #513: the playlist's previous / next asset group, only when there
     *  is more than one asset. On the title's row; the playlist leaves
     *  it out on a narrow phone, where it is a bar under this header. */
    assetNav?: Snippet;
    /** Window-chrome state — drives the maximize / restore icon. The
        shell owns the actual dialog mode; the bar just fires the
        toggle callback. */
    maximized?: boolean;
    onToggleMaximize?: () => void;
    onResetView: () => void;
    onToggleFullscreen: () => void;
    onTogglePane: () => void;
    /** Optional — when set, ViewerMenuBar shows a Close button as the
        last window control. Hosts that own their own close affordance
        omit this. */
    onClose?: () => void;
    /* #1185 — the Edit menu's "Add to collection…" item is gone, and so
       is the `onAddToCollection` hook that enabled it. This menu bar is
       always in ASSET context, and a collection shows posts only, so the
       item wrote a `collection_resources` row that nothing renders. The
       endpoints are gone as well now (#1161 the writes, #1236 the read);
       the replacement flow — turn this asset into a post in a
       collection — is #1161's too, and
       a disabled "coming soon" stub in its place would advertise it
       before it exists. */
    /** Optional — Edit menu's "Recreate previews" item appears when
        wired. Triggers the host's re-enqueue logic for the current
        asset's preview job. */
    onRecreatePreviews?: () => void;
    /** Optional per-asset hooks. Each adds its item when the host
        wires it; without the hook the item is absent (#1828: no
        disabled stubs). The edit hooks populate the Edit menu, which
        is not rendered at all when none of them is wired. */
    onEditTags?: () => void;
    onEditMetadata?: () => void;
    onDownloadVariant?: () => void;
    onShareAsset?: () => void;
    onDeleteAsset?: () => void;
    /** #1828 — Generate variation (AI). The viewer wires it only for an
     *  image it may show; the item is absent otherwise. It opens the
     *  img2img form the viewer keeps mounted outside this menu. */
    onGenerateVariation?: () => void;
    /** #1829 — phone layout. The docked panel is not shown there, so the
     *  panel toggle becomes a labelled Details action that opens the
     *  tools in a sheet. `detailsOpen` reflects that sheet. */
    phoneLayout?: boolean;
    /** #1830: the media transport carries Fullscreen for an active
        audio/video timeline, so the header leaves its own out (it
        appears once). Inactive or unavailable timelines and other kinds
        keep the header control. */
    fullscreenInTransport?: boolean;
    detailsOpen?: boolean;
    onOpenDetails?: () => void;
    /** #1831 — canvas Fit and zoom levels, offered in More as one Zoom
     *  group. The viewer passes them only for media that renders inside
     *  its pan/zoom transform; absent means no group. `zoom` is the
     *  current scale (1 = fit), so the matching level can be marked. */
    zoomPresets?: Array<{ label: string; factor: number | null }>;
    zoom?: number;
    onZoomPreset?: (factor: number | null) => void;
    /** Side-panel tool picker. Populated by the viewer with the
     *  current asset's available tools (Details / Sprite /
     *  Whiteboard / host-injected, etc). Renders as the top
     *  section of this Tools dropdown — selecting one swaps the
     *  side panel's active tool. Each item shows the tool's
     *  Icon + label with a check on whichever is currently
     *  active. Empty array = no tool picker (e.g. placeholder
     *  asset with no available tools). */
    sidePanelTools?: ToolDef[];
    /** Context object the tool icons read so they can react
     *  (badge an unsaved dot, etc.). Forwarded to each item's
     *  Icon component. */
    sidePanelToolCtx?: ToolContext;
    /** Currently-active tool id. Drives the check indicator. */
    sidePanelActiveTool?: string;
    /** Display label for the active tool — appended to the Tools
     *  trigger as "Tools • {label}" so the menubar advertises
     *  what's currently in the side panel without the user having
     *  to look. Provided by the viewer so labelFn (per-tool
     *  dynamic labels) resolves with the same ctx the panel uses. */
    sidePanelActiveToolLabel?: string;
    /** Called when the user picks a tool from the menu. The
     *  viewer updates its activeToolId state and the side panel
     *  re-renders with the new tool's Body. */
    onSelectSidePanelTool?: (id: string) => void;
    /** Tile-mode controls — texture-style asset feature. The viewer
     *  enables this for image-kind assets so users can preview
     *  seamless tileability. Toggle: off ↔ tile (both directions).
     *  Hidden when canTile is false. */
    canTile?: boolean;
    tileMode?: 'off' | 'tile';
    onToggleTileMode?: () => void;
  }

  let {
    asset,
    controller,
    paneCollapsed,
    paneEnabled,
    isFullscreen,
    titleSlot,
    assetNav,
    maximized = false,
    onToggleMaximize,
    onResetView,
    onToggleFullscreen,
    onTogglePane,
    onClose,
    onRecreatePreviews,
    onEditTags,
    onEditMetadata,
    onDownloadVariant,
    onShareAsset,
    onDeleteAsset,
    onGenerateVariation,
    phoneLayout = false,
    fullscreenInTransport = false,
    detailsOpen = false,
    onOpenDetails,
    zoomPresets,
    zoom = 1,
    onZoomPreset,
    sidePanelTools = [],
    sidePanelToolCtx,
    sidePanelActiveTool,
    sidePanelActiveToolLabel,
    onSelectSidePanelTool,
    canTile = false,
    tileMode = 'off',
    onToggleTileMode,
  }: Props = $props();

  // ── Derived asset display values ──────────────────────────────────
  const ext = $derived(asset.file_extension?.toLowerCase() ?? '');
  const filename = $derived(() => {
    const title = (asset.title ?? '').trim() || t('viewer_menu.untitled');
    // Don't double-append the extension if the title already includes it.
    if (ext && !title.toLowerCase().endsWith('.' + ext)) return `${title}.${ext}`;
    return title;
  });
  const extLabel = $derived(ext ? ext.toUpperCase() : '');

  // hudExtra is the per-kind dimension/codec readout (W×H for images,
  // sample rate for audio, page count for PDF, etc) the view body
  // writes into the controller on mount.
  const dimensions = $derived(controller.hudExtra ?? '');

  // Any edit action at all. The Edit menu exists only when there is
  // something in it (#1828): a viewer who cannot edit gets no stubs.
  const hasEditActions = $derived(
    !!(onEditTags || onEditMetadata || onRecreatePreviews || onDeleteAsset),
  );

  // The panel toggle names what the panel holds, so it is honest about
  // what it will show or hide.
  const paneLabel = $derived(() => {
    const action = paneCollapsed ? t('viewer_menu.pane_show') : t('viewer_menu.pane_hide');
    return sidePanelActiveToolLabel ? `${action} · ${sidePanelActiveToolLabel}` : action;
  });

  // ── Actions ───────────────────────────────────────────────────────
  function downloadOriginal() {
    window.open(`/api/v1/assets/${asset.id}/file`, '_blank');
  }
  function copyLink() {
    void navigator.clipboard?.writeText(window.location.href);
  }
  function openInNewTab() {
    window.open(window.location.href, '_blank');
  }
  // Phase 1.16.B-3 — vector similarity. Navigates to the unified
  // /search results view with a similar_to:<id> DSL query; the
  // backend fetches the anchor's stored embedding + returns
  // nearest neighbours by cosine similarity, visibility-gated
  // through the shared filter.
  function findSimilar() {
    window.location.href = `/search?dsl=${encodeURIComponent('similar_to:' + asset.id)}`;
  }

  // One size and one set of states for every header control: a 36px
  // square (comfortable for a finger), the theme's hover and focus
  // ring, and the selected tokens when a toggle is on. Built in JS
  // because Tailwind's slash utilities trip Svelte's `class:` parser.
  //
  // #1837: a selected TEXT label (the Details button, the checked rows
  // in More) uses on-accent-container, the readable member of the accent
  // pair: the brand accent itself measured about 4:1 as small text on the
  // light panel. The icon-only toggles here keep the brand accent, which
  // clears the 3:1 non-text bar.
  const CONTROL =
    'inline-flex h-9 w-9 shrink-0 items-center justify-center rounded-md hover:bg-state-hover hover:text-fg focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring';
  function control(pressed = false): string {
    return pressed ? `${CONTROL} bg-state-selected text-accent` : `${CONTROL} text-fg-muted`;
  }

  // The BUTTON `Menu` wraps each trigger in (#1109): it must generate a
  // box, and it carries the focus ring. The snippet inside carries the
  // padding and the hover ground.
  const MENU_TRIGGER_BOX =
    'inline-flex shrink-0 rounded-md focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring';

  const ITEM =
    'block w-full px-3 py-1.5 text-left text-sm text-fg hover:bg-surface-elevated';
  // #1845: for a 3D model the view IS the camera, so the same command
  // (and its R shortcut) says so. Every other kind keeps "Reset view".
  const resetLabel = $derived(
    controller?.kind === '3d' ? t('viewer_menu.reset_camera') : t('viewer_menu.reset_view'),
  );
  const SECTION =
    'px-3 pb-1 pt-2 text-[11px] font-medium uppercase tracking-wide text-fg-muted';
</script>

<!-- #1828 compact header: ONE slim row at every normal width. The title
     area takes whatever the actions leave (`flex: 1 1 0`, so a long title
     never claims its own line); the row wraps only as a fallback when the
     actions plus the title area's floor cannot fit, as at extreme text
     scaling. The floor belongs to the TITLE (3rem) and the area's own
     minimum is that floor plus the AI label when one shows, so the label
     can never squeeze the title to nothing, and the floor is low enough
     that a system font a few percent wider than ours (a 320px window
     with a classic scrollbar leaves about 289px) does not wrap the row. -->
<div
  data-testid="viewer-header"
  class="relative z-30 flex shrink-0 flex-wrap items-center gap-x-2 gap-y-1 border-b border-border bg-surface-elevated px-2 py-1 text-fg sm:gap-x-3 sm:px-3"
>
  <!-- Title block, one line. `id` is what the playlist dialog's
       aria-labelledby has always pointed at, so the dialog is named by
       its title. The primary text comes first and is as wide as its
       text, up to the whole area; the secondary (current member,
       whiteboard, or type and dimensions) is muted, follows after the
       normal gap, takes what is left and gives way first. Full text
       stays in the DOM and in `title`; only the paint ellipsizes. -->
  <!-- No explicit min-width here: the automatic minimum is the content's,
       which is the title's fixed floor (`w-0` keeps its intrinsic
       contribution at that floor, not its full unwrapped text) plus the
       label. -->
  <div class="flex grow basis-0 items-center gap-2">
    <div
      id="asset-playlist-title"
      data-testid="viewer-title"
      class="flex w-0 min-w-[3rem] flex-1 items-baseline gap-1.5 overflow-hidden whitespace-nowrap leading-tight"
    >
      {#if titleSlot}
        {@render titleSlot()}
      {:else}
        <span
          class="truncate text-sm font-medium text-fg"
          style="flex: 0 0 auto; min-width: 0; max-width: 100%"
          title={filename()}
          data-testid="viewer-title-primary">{filename()}</span
        >
        {#if extLabel || dimensions}
          <span
            class="truncate text-xs text-fg-muted"
            style="flex: 0 1 auto; min-width: 0"
            data-testid="viewer-title-secondary"
            ><span aria-hidden="true">· </span>{[extLabel, dimensions].filter(Boolean).join(' · ')}</span
          >
        {/if}
      {/if}
    </div>
    <!-- #1243: the viewer's AI label, outside the title slot so it shows
         on the post route and the standalone route alike. It reads the
         ASSET under the cursor, not the post: a mixed post's members
         each say what their own maker declared. `none` and `null`
         render nothing (the component's own gate). -->
    <AiProvenanceBadge value={asset.ai_provenance} variant="label" />
  </div>

  {@render assetNav?.()}

  <!-- One controlled group of actions, on the title's row. On a phone
       layout the least-used view and window controls (tile, reset view,
       fullscreen, maximize/restore) move into More's View section
       instead, so the title keeps a readable width and nothing is
       duplicated; Edit, Details, More and Close stay here at full size.
       Beside an Assets group on desktop, the actions keep at least the
       docked panel's width (w-96, at most 40vw, less this header's own
       padding): the group then ends where the artwork does, right above
       the viewport's tool pill, and stays put from one asset to the next
       although each kind has its own set of actions. -->
  <div
    class={`ml-auto flex shrink-0 items-center justify-end gap-0.5 ${assetNav && !phoneLayout ? 'min-w-[min(23.25rem,calc(40vw-0.75rem))]' : ''}`}
    data-testid="viewer-actions"
  >
    {#if hasEditActions}
      <Menu align="left" panelClass="max-w-[calc(100vw-1rem)]" triggerClass={MENU_TRIGGER_BOX}>
        {#snippet trigger({ open })}
          <span
            class={`inline-flex h-9 min-w-9 items-center justify-center rounded-md px-2 text-sm hover:bg-state-hover sm:px-3 ${open ? 'bg-state-selected text-fg' : 'text-fg-muted'}`}
            >{t('viewer_menu.edit')}</span
          >
        {/snippet}
        {#if onEditTags}
          <button type="button" role="menuitem" onclick={onEditTags} class={ITEM}>
            {t('viewer_menu.edit_tags')}
          </button>
        {/if}
        {#if onEditMetadata}
          <button type="button" role="menuitem" onclick={onEditMetadata} class={ITEM}>
            {t('viewer_menu.edit_metadata')}
          </button>
        {/if}
        {#if onRecreatePreviews}
          {#if onEditTags || onEditMetadata}<div class="my-1 h-px bg-border"></div>{/if}
          <button type="button" role="menuitem" onclick={onRecreatePreviews} class={ITEM}>
            {t('viewer_menu.recreate_previews')}
          </button>
        {/if}
        {#if onDeleteAsset}
          {#if onEditTags || onEditMetadata || onRecreatePreviews}<div class="my-1 h-px bg-border"></div>{/if}
          <button
            type="button"
            role="menuitem"
            onclick={onDeleteAsset}
            class="block w-full px-3 py-1.5 text-left text-sm text-danger hover:bg-danger-container"
          >
            {t('viewer_menu.delete_asset')}
          </button>
        {/if}
      </Menu>
    {/if}

    {#if canTile && !phoneLayout}
      {@const tileTitle = tileMode === 'tile' ? t('viewer_menu.tile_on') : t('viewer_menu.tile_off')}
      <button
        type="button"
        onclick={() => onToggleTileMode?.()}
        class={control(tileMode === 'tile')}
        title={tileTitle}
        aria-label={tileTitle}
        aria-pressed={tileMode === 'tile'}
      >
        <svg xmlns="http://www.w3.org/2000/svg" width="16" height="16" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true">
          <rect x="3" y="3" width="8" height="8" />
          <rect x="13" y="3" width="8" height="8" />
          <rect x="3" y="13" width="8" height="8" />
          <rect x="13" y="13" width="8" height="8" />
        </svg>
      </button>
    {/if}
    {#if !phoneLayout}
    <button
      type="button"
      onclick={onResetView}
      class={control()}
      title={resetLabel}
      aria-label={resetLabel}
    >
      <svg xmlns="http://www.w3.org/2000/svg" width="16" height="16" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true">
        <polyline points="1 4 1 10 7 10" />
        <path d="M3.51 15a9 9 0 1 0 2.13-9.36L1 10" />
      </svg>
    </button>
    {#if !fullscreenInTransport}
    <button
      type="button"
      onclick={onToggleFullscreen}
      class={control(isFullscreen)}
      title={isFullscreen ? t('viewer_menu.fullscreen_exit') : t('viewer_menu.fullscreen_enter')}
      aria-label={isFullscreen ? t('viewer_menu.fullscreen_exit') : t('viewer_menu.fullscreen_enter')}
      aria-pressed={isFullscreen}
    >
      {#if isFullscreen}
        <svg xmlns="http://www.w3.org/2000/svg" width="16" height="16" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true">
          <path d="M8 3v3a2 2 0 0 1-2 2H3" />
          <path d="M21 8h-3a2 2 0 0 1-2-2V3" />
          <path d="M3 16h3a2 2 0 0 1 2 2v3" />
          <path d="M16 21v-3a2 2 0 0 1 2-2h3" />
        </svg>
      {:else}
        <svg xmlns="http://www.w3.org/2000/svg" width="16" height="16" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true">
          <path d="M3 7V3h4" />
          <path d="M21 7V3h-4" />
          <path d="M3 17v4h4" />
          <path d="M21 17v4h-4" />
        </svg>
      {/if}
    </button>
    {/if}
    {/if}
    {#if paneEnabled && phoneLayout && onOpenDetails}
      <!-- #1829: text, not an icon — on a phone this is THE way to the
           details, so it has to say what it is. Opens a dialog. -->
      <button
        type="button"
        onclick={onOpenDetails}
        class={`inline-flex h-9 min-w-9 shrink-0 items-center justify-center rounded-md px-2 text-sm hover:bg-state-hover focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring sm:px-3 ${detailsOpen ? 'bg-state-selected text-on-accent-container' : 'text-fg-muted'}`}
        aria-haspopup="dialog"
        aria-expanded={detailsOpen}
        data-testid="viewer-details-open"
      >
        {t('viewer_menu.details')}
      </button>
    {:else if paneEnabled}
      <!-- #513: the one way back to a collapsed panel outside the panel's
           own edge, so it says whether the panel is open (a disclosure,
           like the phone's Details), not just that it is pressed. -->
      <button
        type="button"
        onclick={onTogglePane}
        class={control(!paneCollapsed)}
        title={paneLabel()}
        aria-label={paneLabel()}
        aria-expanded={!paneCollapsed}
      >
        <svg xmlns="http://www.w3.org/2000/svg" width="16" height="16" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true">
          <rect x="3" y="3" width="18" height="18" rx="2" />
          <line x1="15" y1="3" x2="15" y2="21" />
        </svg>
      </button>
    {/if}

    <!-- More: the side-panel tool picker, the file actions and the file
         info (formerly Tools, File and About). Right-aligned to its
         trigger, which sits left of Close. The width therefore leaves room
         for everything to the trigger's right (Close 36px, the gap, the
         header padding; the windowed viewer has no side inset) plus a
         margin, so the panel's LEFT edge stays on screen too: 18rem
         wherever the viewport allows it (every desktop and anything wider
         than 360px), 100vw - 4.5rem below that (#1828: 248px at 320px,
         where a fixed 18rem started 14-29px off the left edge). -->
    <Menu
      align="right"
      triggerTestId="viewer-more-trigger"
      panelTestId="viewer-more-panel"
      panelClass="w-[min(18rem,calc(100vw-4.5rem))] max-h-[min(70vh,32rem)] overflow-y-auto"
      triggerClass={MENU_TRIGGER_BOX}
    >
      {#snippet trigger({ open })}
        <span
          class={open ? `${CONTROL} bg-state-selected text-fg` : `${CONTROL} text-fg-muted`}
          title={t('viewer_menu.more')}
          aria-label={t('viewer_menu.more')}
        >
          <svg xmlns="http://www.w3.org/2000/svg" width="16" height="16" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true">
            <circle cx="5" cy="12" r="1" />
            <circle cx="12" cy="12" r="1" />
            <circle cx="19" cy="12" r="1" />
          </svg>
        </span>
      {/snippet}

      {#if phoneLayout}
        <!-- #1828: the phone header's least-used view controls, here
             instead of in the row (never both). Reset view is left out
             when the Zoom group below offers Fit, which is the same
             command. -->
        <div role="group" aria-labelledby="viewer-view-heading" data-testid="viewer-view-group">
          <div class={SECTION} id="viewer-view-heading">{t('shortcuts.group.view')}</div>
          {#if !fullscreenInTransport}
            <button
              type="button"
              role="menuitem"
              onclick={() => onToggleFullscreen?.()}
              class={ITEM}
              data-testid="viewer-menu-fullscreen"
            >
              {isFullscreen ? t('viewer_menu.fullscreen_exit') : t('viewer_menu.fullscreen_enter')}
            </button>
          {/if}
          {#if !(zoomPresets && zoomPresets.length > 0 && onZoomPreset)}
            <button type="button" role="menuitem" onclick={() => onResetView?.()} class={ITEM}>
              {resetLabel}
            </button>
          {/if}
          {#if onToggleMaximize}
            <button type="button" role="menuitem" onclick={onToggleMaximize} class={ITEM} data-testid="viewer-menu-maximize">
              {maximized ? t('viewer_menu.window_restore') : t('viewer_menu.window_maximize')}
            </button>
          {/if}
          {#if canTile}
            <button
              type="button"
              role="menuitem"
              onclick={() => onToggleTileMode?.()}
              class={`flex w-full items-center justify-between px-3 py-1.5 text-left text-sm hover:bg-surface-elevated ${tileMode === 'tile' ? 'text-on-accent-container' : 'text-fg'}`}
            >
              <span>{tileMode === 'tile' ? t('viewer_menu.tile_on') : t('viewer_menu.tile_off')}</span>
              {#if tileMode === 'tile'}
                <span aria-hidden="true">✓</span>
                <span class="sr-only">{t('viewer_menu.tool_active')}</span>
              {/if}
            </button>
          {/if}
        </div>
        <div class="my-1 h-px bg-border"></div>
      {/if}

      {#if sidePanelTools.length > 0 && sidePanelToolCtx}
        <div class={SECTION}>{t('viewer_menu.side_panel')}</div>
        {#each sidePanelTools as tool (tool.id)}
          {@const ToolIcon = tool.Icon}
          <button
            type="button"
            role="menuitem"
            onclick={() => onSelectSidePanelTool?.(tool.id)}
            class={`flex w-full items-center justify-between px-3 py-1.5 text-left text-sm hover:bg-surface-elevated ${tool.id === sidePanelActiveTool ? 'text-on-accent-container' : 'text-fg'}`}
          >
            <span class="inline-flex items-center gap-2">
              <ToolIcon ctx={sidePanelToolCtx} />
              {tool.label}
            </span>
            {#if tool.id === sidePanelActiveTool}
              <span aria-hidden="true">✓</span>
              <span class="sr-only">{t('viewer_menu.tool_active')}</span>
            {/if}
          </button>
        {/each}
        <div class="my-1 h-px bg-border"></div>
      {/if}

      {#if zoomPresets && zoomPresets.length > 0 && onZoomPreset}
        <!-- #1831: Fit and zoom, moved here from the Details body so they
             sit with the other viewing controls. One labelled group of
             ordinary menu commands (Menu's own focus, arrows and
             activation); the current NUMERIC level carries a check.
             Fit is a command (it resets scale and pan), never a state,
             so it is never marked: at the fitted scale only 100% is. -->
        <div role="group" aria-labelledby="viewer-zoom-heading" data-testid="viewer-zoom-group">
          <div class={SECTION} id="viewer-zoom-heading">{t('viewer_menu.zoom')}</div>
          {#each zoomPresets as p (p.label)}
            {@const current = p.factor !== null && Math.abs(zoom - p.factor) < 0.001}
            <button
              type="button"
              role="menuitem"
              onclick={() => onZoomPreset(p.factor)}
              class={`flex w-full items-center justify-between px-3 py-1.5 text-left text-sm hover:bg-surface-elevated ${current ? 'text-on-accent-container' : 'text-fg'}`}
              data-testid="viewer-zoom-{p.factor ?? 'fit'}"
            >
              <span>{p.label}</span>
              {#if current}
                <span aria-hidden="true">✓</span>
                <span class="sr-only">{t('viewer_menu.tool_active')}</span>
              {/if}
            </button>
          {/each}
        </div>
        <div class="my-1 h-px bg-border"></div>
      {/if}

      {#if onGenerateVariation}
        <!-- Image-only, moved here from a floating button on the canvas
             (#1828). Existing label; server-side permission unchanged. -->
        <button
          type="button"
          role="menuitem"
          onclick={onGenerateVariation}
          class={ITEM}
          title={t('aiedit.img2img.button_title')}
          data-testid="viewer-generate-variation"
        >
          {t('aiedit.img2img.button_label')}
        </button>
        <div class="my-1 h-px bg-border"></div>
      {/if}

      <div class={SECTION}>{t('viewer_menu.file')}</div>
      <!-- #899 — not offered for an asset the caller cannot open: the
           bytes 404 for them (ADR 0064 gates the binary plane). -->
      {#if !asset.restricted}
        <button type="button" role="menuitem" onclick={downloadOriginal} class={ITEM}>
          {t('viewer_menu.download_original')}
        </button>
      {/if}
      {#if onDownloadVariant}
        <button type="button" role="menuitem" onclick={onDownloadVariant} class={ITEM}>
          {t('viewer_menu.download_variant')}
        </button>
      {/if}
      <button type="button" role="menuitem" onclick={copyLink} class={ITEM}>
        {t('viewer_menu.copy_link')}
      </button>
      <button type="button" role="menuitem" onclick={openInNewTab} class={ITEM}>
        {t('viewer_menu.open_in_new_tab')}
      </button>
      <button
        type="button"
        role="menuitem"
        onclick={findSimilar}
        class={ITEM}
        data-testid="viewer-find-similar"
      >
        {t('viewer_menu.find_similar')}
      </button>
      {#if onShareAsset}
        <button type="button" role="menuitem" onclick={onShareAsset} class={ITEM}>
          {t('viewer_menu.share_asset')}
        </button>
      {/if}

      <div class="my-1 h-px bg-border"></div>
      <div class={SECTION}>{t('viewer_menu.about')}</div>
      <div class="px-3 pb-2 text-xs leading-relaxed text-fg-muted">
        <div class="mb-1 break-all text-sm font-medium text-fg">{filename()}</div>
        {#if extLabel}
          <div>{t('viewer_menu.about_type')}: {extLabel}</div>
        {/if}
        {#if dimensions}
          <div>{t('viewer_menu.about_dimensions')}: {dimensions}</div>
        {/if}
        {#if controller.hasTimeline && controller.addressing === 'time'}
          <!-- #729: a time-addressed video has no proven frame timing, so
               no frame count or FPS: its duration, and one short line on
               why positions are times. -->
          {#if controller.duration > 0}
            <div>{t('viewer_menu.about_duration')}: {formatElapsed(controller.duration)}</div>
          {/if}
          <div data-testid="viewer-about-time-mode">{t('viewer_menu.about_time_mode')}</div>
        {:else if controller.hasTimeline && controller.totalFrames > 0}
          <div>{t('viewer_menu.about_frames')}: {controller.totalFrames}</div>
          <div>{t('viewer_menu.about_fps')}: {controller.fps}</div>
        {/if}
        {#if asset.file_hash}
          <div class="mt-1 font-mono text-[10px]">
            {t('viewer_menu.about_sha256')}: {asset.file_hash.slice(0, 16)}…
          </div>
        {/if}
      </div>
    </Menu>

    <!-- Window controls, last: the rightmost icons belong to the window,
         not the document. -->
    {#if onToggleMaximize && !phoneLayout}
      <button
        type="button"
        onclick={onToggleMaximize}
        class={control()}
        title={maximized ? t('viewer_menu.window_restore') : t('viewer_menu.window_maximize')}
        aria-label={maximized ? t('viewer_menu.window_restore') : t('viewer_menu.window_maximize')}
      >
        {#if maximized}
          <svg xmlns="http://www.w3.org/2000/svg" width="16" height="16" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true">
            <rect x="8" y="3" width="13" height="13" rx="1" />
            <path d="M3 8h2v13h13v-2" />
          </svg>
        {:else}
          <svg xmlns="http://www.w3.org/2000/svg" width="16" height="16" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true">
            <rect x="3" y="3" width="18" height="18" rx="1" />
          </svg>
        {/if}
      </button>
    {/if}
    {#if onClose}
      <button
        type="button"
        onclick={onClose}
        class={`${CONTROL} text-fg-muted hover:bg-danger hover:text-on-danger`}
        title={t('viewer_menu.window_close')}
        aria-label={t('viewer_menu.window_close')}
      >
        <svg xmlns="http://www.w3.org/2000/svg" width="16" height="16" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true">
          <line x1="18" y1="6" x2="6" y2="18" />
          <line x1="6" y1="6" x2="18" y2="18" />
        </svg>
      </button>
    {/if}
  </div>
</div>
