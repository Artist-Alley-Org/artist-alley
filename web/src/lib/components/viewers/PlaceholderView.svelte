<!-- SPDX-License-Identifier: AGPL-3.0-only -->
<!-- Copyright (C) 2026 Kenneth Blossom -->
<script lang="ts">
  // The body AssetViewer falls back to when no dedicated view mounts
  // (#1828): an unknown or extension-less file, an image sequence, or a
  // 3D format the model viewer does not load. It says so plainly through
  // PreviewState and offers the original when the caller may read it.
  // No roadmap promise: whether a viewer ever lands for a format is not
  // something this screen can know.
  //
  // Kinds that DO have a dedicated view (ebook, doc, audiobook, archive,
  // sprite) reach this body only for the moment before their session
  // effect runs, and say "unavailable" rather than "unsupported" if they
  // ever stay here, because the format itself is supported. A 3D file
  // stays here only when the model viewer does not load its format.
  //
  // The shell still wraps this in the AssetViewer chrome.

  import { onMount } from 'svelte';
  import type { ViewController, ViewKind } from './controller';
  import { kindForExtension } from './controller';
  import PreviewState from './PreviewState.svelte';

  type Asset = import('./controller').ViewAsset;

  interface Props {
    asset: Asset;
    controller: ViewController;
  }

  let { asset, controller = $bindable() }: Props = $props();
  const kind: ViewKind = $derived(kindForExtension(asset.file_extension));
  const fileUrl = $derived(`/api/v1/assets/${asset.id}/file`);

  onMount(() => {
    controller.kind = kind;
    controller.hasTimeline = false;
    controller.totalFrames = 0;
    controller.fps = 0;
    controller.duration = 0;
    controller.playing = false;
    controller.spritesUrl = null;
    controller.spritesVttUrl = null;
    controller.formatAnchor = () => '';
    controller.hudExtra = (asset.file_extension || '').toUpperCase();
    controller.play = () => {};
    controller.pause = () => {};
    controller.togglePlay = () => {};
    controller.seekToFrame = () => {};
    controller.stepFrames = () => {};
    controller.setRate = () => {};
  });

  // No dedicated view exists for these kinds at all.
  const UNSUPPORTED: ReadonlySet<ViewKind> = new Set(['placeholder', 'sequence', '3d']);
  const state = $derived(UNSUPPORTED.has(kind) ? 'unsupported' : 'unavailable');
  // #899 — never for a withheld row, whose bytes 404; never for a row
  // with no file.
  const downloadUrl = $derived(!asset.restricted && asset.file_hash ? fileUrl : null);
</script>

<PreviewState {state} format={asset.file_extension ?? ''} {downloadUrl} />
