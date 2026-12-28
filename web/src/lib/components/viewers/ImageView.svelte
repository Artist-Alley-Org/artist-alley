<!-- SPDX-License-Identifier: AGPL-3.0-only -->
<!-- Copyright (C) 2026 Kenneth Blossom -->
<script lang="ts">
  // Static-image body for the AssetViewer.
  //
  // Renders the original (/file) when the caller has a servable preview
  // and the browser can decode the format; otherwise says why there is
  // nothing to show (#1828, PreviewState). The backend's VariantCache
  // middleware sets long-immutable cache headers on the 200, so
  // navigation back to the same asset is free.
  //
  // Pan + zoom are owned by the AssetViewer shell — this body just
  // renders the <img>.

  import { onMount } from 'svelte';
  import type { ViewController } from './controller';
  import { isLayeredWorkExt } from './controller';
  import { previewLadder } from '$stores/previewLadder.svelte';
  import PreviewState, { type PreviewStateKind } from './PreviewState.svelte';

  type Asset = import('./controller').ViewAsset;

  type TileMode = 'off' | 'tile';

  interface Props {
    asset: Asset;
    controller: ViewController;
    /** Tile mode for texture-style assets. 'off' = single
     *  pan-zoomable image (default). 'tile' = fill the canvas
     *  with the image repeated both directions at native size so
     *  the user can preview seamless tileability. */
    tileMode?: TileMode;
    /** #1831 — true only while a real image is ON SCREEN: this asset's
     *  bytes decoded (`load` fired) and nothing has failed since. False
     *  for every PreviewState card (no preview, undecodable format, or an
     *  async decode error) and until the first load. The viewer reads it
     *  to decide whether canvas zoom applies. Bindable, one-way out. */
    surfaceReady?: boolean;
  }

  let {
    asset,
    controller = $bindable(),
    tileMode = 'off',
    surfaceReady = $bindable(false),
  }: Props = $props();

  const hiresUrl = $derived(`/api/v1/assets/${asset.id}/variants/hires`);
  const fileUrl = $derived(`/api/v1/assets/${asset.id}/file`);

  let imgEl: HTMLImageElement | undefined = $state();
  // Extensions the browser can natively render as <img>. For these
  // a hires-variant 404 is OK to fall back to /file — the browser
  // will sniff and render the source bytes directly. For anything
  // else (eps / psd / epub / mobi / cbz / …) the source bytes
  // aren't browser-renderable, so we skip the file fallback when
  // hires is missing and go straight to the friendly placeholder
  // state with the format name + download link.
  const NATIVE_BROWSER_EXTS = new Set([
    'jpg', 'jpeg', 'png', 'gif', 'webp', 'bmp', 'avif', 'svg',
  ]);
  const sourceExt = $derived(
    (asset.file_extension ?? '').toLowerCase().replace(/^\./, ''),
  );
  const sourceIsRenderable = $derived(NATIVE_BROWSER_EXTS.has(sourceExt));

  let imgError = $state(false);
  let naturalW = $state(0);
  let naturalH = $state(0);

  // The server tells us whether the caller has a servable preview
  // (preview_available, #471). For a renderable image that resolves
  // true, the original `/file` is guaranteed served (same content gate),
  // so we render it directly — no probe, no `hires`/`/file` 404 race.
  // We use `/file` rather than `hires` because preview_available only
  // guarantees `col`; `hires` need not exist for a small image, and
  // requesting a missing one is the 404 this removes. A non-renderable
  // source, or one with no preview, shows the friendly placeholder.
  // #1835 — a layered work file (Krita / OpenRaster) is never opened as
  // its original: no `/file` request, before or after anything fails. Its
  // canvas is the largest `contain` rung of the install's CONFIGURED
  // ladder (previewLadder, read once per page): uncropped, the most pixels
  // for zoom, and no rung key is guessed. It is requested only when the
  // caller-scoped `ladder_available` says every configured rung exists and
  // is readable; `preview_available` only promises the cropped `col` and
  // licenses nothing here. The URL carries the file hash as a version, so
  // a replaced file (same asset id) never paints the previous canvas from
  // the variant route's short, id-keyed cache.
  const layered = $derived(isLayeredWorkExt(sourceExt));
  const ladderReady = $derived(previewLadder.loaded);
  const canvasRung = $derived(
    previewLadder.rungs.length > 0 ? previewLadder.rungs[previewLadder.rungs.length - 1].key : null,
  );
  const layeredSrc = $derived(
    layered && asset.ladder_available === true && canvasRung && asset.file_hash
      ? `/api/v1/assets/${asset.id}/variants/${encodeURIComponent(canvasRung)}?v=${encodeURIComponent(asset.file_hash)}`
      : null,
  );
  // While the ladder config is still loading there is nothing to decide
  // yet: draw nothing rather than flash a terminal card.
  const layeredWaiting = $derived(layered && !ladderReady && !asset.restricted);

  const showImage = $derived(layered ? !!layeredSrc : sourceIsRenderable && !!asset.preview_available);
  const imgSrc = $derived(layered ? (layeredSrc ?? '') : fileUrl);

  // Why there is no image, when there is none (#1828), in this order:
  //   a load error          → unavailable (the bytes would not decode)
  //   a format <img> cannot → unsupported (this view never shows it,
  //     decode                so "preparing" would promise a preview
  //                           that is not coming)
  //   no servable preview   → preparing ONLY while processing_status is
  //                           `pending`; unavailable otherwise
  //
  // A layered work file (#1835), once the ladder config is known:
  //   pending processing         → preparing
  //   a load error, no contain   → unavailable (a failed preview, a ladder
  //   rung configured, or no       this configuration cannot serve, or a
  //   full ladder for the caller   broken derivative)
  const previewState = $derived<PreviewStateKind | null>(
    layered
      ? layeredWaiting
        ? null
        : asset.processing_status === 'pending' && !(imgError || layeredSrc)
          ? 'preparing'
          : imgError || !layeredSrc
            ? 'unavailable'
            : null
      : imgError
        ? 'unavailable'
        : !sourceIsRenderable
          ? 'unsupported'
          : !asset.preview_available
            ? asset.processing_status === 'pending'
              ? 'preparing'
              : 'unavailable'
            : null,
  );
  // The original, for a readable item that has one. Never for a
  // withheld or file-less row (#899: those bytes 404).
  const downloadUrl = $derived(!asset.restricted && asset.file_hash ? fileUrl : null);
  // Whether the current asset's image has loaded. Reset with imgError
  // whenever the asset changes, so a previous asset's load or failure
  // never speaks for this one.
  let loaded = $state(false);
  // Keyed on the SOURCE identity, not just the asset id: a replacement
  // keeps the id and changes the file, and the previous file's load or
  // error must not speak for the new one (#1835). The <img> below is keyed
  // the same way, so a late event from the old element has nowhere to land.
  const sourceKey = $derived(`${asset.id}|${asset.file_hash ?? ''}|${imgSrc}`);
  $effect(() => {
    void sourceKey;
    imgError = false;
    loaded = false;
  });
  $effect(() => {
    surfaceReady = previewState === null && showImage && loaded && !imgError;
  });

  function onLoad() {
    if (!imgEl) return;
    naturalW = imgEl.naturalWidth;
    naturalH = imgEl.naturalHeight;
    // Tell the shell what to put in the HUD subtitle.
    controller.hudExtra =
      naturalW > 0 && naturalH > 0 ? `${naturalW}×${naturalH}` : '';
    loaded = true;
  }

  // Defensive only: preview_available guarantees a servable /file for a
  // readable image, so this fires only on undecodable bytes — degrade to
  // the placeholder.
  function onError() {
    imgError = true;
  }

  onMount(() => {
    previewLadder.init();
    controller.kind = 'image';
    controller.hasTimeline = false;
    controller.totalFrames = 0;
    controller.fps = 0;
    controller.duration = 0;
    controller.playing = false;
    controller.spritesUrl = null;
    controller.spritesVttUrl = null;
    controller.formatAnchor = () => '';
    // Static images have no transport; the shell hides the bar
    // when hasTimeline is false. We still install no-op fns so the
    // shell can call them safely if a hotkey is pressed.
    controller.play = () => {};
    controller.pause = () => {};
    controller.togglePlay = () => {};
    controller.seekToFrame = () => {};
    controller.stepFrames = () => {};
    controller.setRate = () => {};
  });
</script>

{#if layeredWaiting}
  <!-- #1835: the ladder config is still loading; nothing to show yet. -->
  <div class="h-full w-full" data-testid="image-view-waiting"></div>
{:else if previewState || !showImage}
  <PreviewState state={previewState ?? 'unavailable'} format={sourceExt} {downloadUrl} />
{:else if tileMode !== 'off'}
  <!-- Hidden loader IMG keeps natural-size + load-error handling
       working in tile mode (otherwise we'd duplicate the variant /
       fallback wiring). The background div is what the user sees. -->
  {#key sourceKey}
  <img
    bind:this={imgEl}
    src={imgSrc}
    alt=""
    onload={onLoad}
    onerror={onError}
    class="absolute h-0 w-0 opacity-0"
    aria-hidden="true"
  />
  {/key}
  <!-- Tile background — repeat both directions at native pixel
       size so the user can preview seamless tileability. The
       wrapper covers the full canvas area; AssetViewer bypasses
       the pan/zoom transform when tile mode is on (a repeated
       texture inside translate/scale would have edges flying
       around as the user panned). -->
  <div
    class="h-full w-full"
    role="img"
    aria-label={asset.title || ''}
    style:background-image={`url(${imgSrc})`}
    style:background-repeat="repeat"
    style:background-size="auto"
    style:background-position="center"
  ></div>
{:else}
  {#key sourceKey}
  <img
    bind:this={imgEl}
    src={imgSrc}
    alt={asset.title || ''}
    onload={onLoad}
    onerror={onError}
    draggable="false"
    class="pointer-events-none max-h-full max-w-full select-none object-contain"
    data-testid={layered ? 'layered-canvas' : undefined}
  />
  {/key}
{/if}
