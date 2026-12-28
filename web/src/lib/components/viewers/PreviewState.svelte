<!-- SPDX-License-Identifier: AGPL-3.0-only -->
<!-- Copyright (C) 2026 Kenneth Blossom -->
<script lang="ts" module>
  export type PreviewStateKind = 'preparing' | 'unavailable' | 'unsupported' | 'no_file';
</script>

<script lang="ts">
  // What the viewer canvas says when it has no preview to show (#1828).
  // One small card, the same for every case, so the states read as the
  // same kind of message:
  //
  //   preparing   — processing_status is `pending`: background jobs are
  //                 still running. Never inferred from a missing preview
  //                 alone; most missing previews are not being made.
  //   unavailable — the preview could not be shown (a load error, or no
  //                 servable preview and no job in flight).
  //   unsupported — this viewer does not display the format at all.
  //   no_file     — a readable item with no file behind it.
  //
  // It claims no timing, no retry and no success. The download link is
  // the caller's decision: pass `downloadUrl` only for a readable item
  // that has a file. A restricted item never reaches this component —
  // the playlist renders its own refusal first, with no byte request.
  //
  // A card on the canvas rather than bare text: the canvas is black in
  // both themes, and the card's surface tokens keep the text readable on
  // it in light and dark alike.
  import { t } from '$stores/lang.svelte';

  interface Props {
    state: PreviewStateKind;
    /** File extension for the unsupported message, without the dot. */
    format?: string;
    /** Offer the original. Only for a readable item with a file. */
    downloadUrl?: string | null;
  }

  let { state, format = '', downloadUrl = null }: Props = $props();

  const fmt = $derived(format.replace(/^\./, '').toUpperCase());
  const title = $derived(t(`viewer_preview.${state}_title`));
  const body = $derived(
    state === 'unsupported'
      ? fmt
        ? t('viewer_preview.unsupported_body', { format: fmt })
        : t('viewer_preview.unsupported_body_unknown')
      : t(`viewer_preview.${state}_body`),
  );
</script>

<div
  class="flex h-full w-full items-center justify-center p-4 sm:p-8"
  data-testid="preview-state"
  data-state={state}
>
  <div
    role="status"
    class="w-full max-w-sm rounded-xl border border-border bg-surface-elevated px-5 py-4 text-center text-fg shadow-lg"
  >
    <p class="text-sm font-medium">{title}</p>
    <p class="mt-1 text-sm text-fg-muted">{body}</p>
    {#if downloadUrl}
      <a
        href={downloadUrl}
        download
        data-testid="preview-state-download"
        class="mt-3 inline-flex items-center rounded-md border border-border bg-surface px-3 py-1.5 text-sm text-fg hover:border-accent focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring"
        >{t('viewer_preview.download_original')}</a
      >
    {/if}
  </div>
</div>
