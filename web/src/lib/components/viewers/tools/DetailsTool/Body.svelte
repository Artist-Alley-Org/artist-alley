<!-- SPDX-License-Identifier: AGPL-3.0-only -->
<!-- Copyright (C) 2026 Kenneth Blossom -->
<script lang="ts">
  // DetailsTool body — the generic "what is this asset" surface.
  // Always available; this is the default body the standalone
  // /assets/[id] route gets when no host has overridden Details.
  // Hosts (PostHost) override by registering id='details' in their
  // customTools — the registry's merge-by-id replaces this body.
  //
  // Zoom presets no longer render here (#1831: they are a header
  // command in More, beside the other viewing controls). Per-
  // kind rich tools live in their own ToolDef now — 3D controls
  // moved to ModelTool, sprite controls to SpriteTool, etc — so
  // this body stays free of kind-specific surface code.

  // #1831 — artwork first: the title, the description and the facts a
  // reader wants (type, size, version, credit, copyright) lead; the
  // asset ID, the full file hash and the ingest name move under a
  // default-closed "Technical details" disclosure, still one tap away.
  // Absent facts are omitted, never guessed: no default version, and no
  // authorship inferred from who stores the file (credit is a claim
  // someone entered, which is not the same as owner or uploader).

  import type { ToolContext } from '../contract';
  import SimilarAssetsPanel from '$components/SimilarAssetsPanel.svelte';
  import { api } from '$api/client';
  import { t } from '$stores/lang.svelte';
  import { formatFieldValue, type AssetFieldValue } from '$lib/fieldDisplay';

  let { ctx }: { ctx: ToolContext } = $props();


  // Derived, not read off `ctx` in the effect below: the viewer rebuilds
  // ctx on every reactive tick (zoom, playback), and a derived only
  // notifies when its VALUE changes, so the rights read runs once per
  // asset rather than once per zoom step.
  const assetId = $derived(ctx.asset.id);
  const restricted = $derived(!!ctx.asset.restricted);

  const title = $derived((ctx.asset.title ?? '').trim() || t('viewer_menu.untitled'));
  const description = $derived((ctx.asset.description ?? '').trim());
  const typeLabel = $derived((ctx.asset.file_extension ?? '').replace(/^\./, '').toUpperCase());
  const dimensions = $derived(
    ctx.asset.pixel_width && ctx.asset.pixel_height
      ? `${ctx.asset.pixel_width} × ${ctx.asset.pixel_height}`
      : '',
  );
  const version = $derived(ctx.asset.current_version ?? null);

  // Credit and copyright: the existing field plane, read-only. The
  // server already drops fields this caller may not read, so a missing
  // row is "not shown", never "not set". Plain text only (`text`, never
  // `html`). Keyed on the asset: a reply for an asset the viewer has
  // left is discarded, and a withheld asset is not asked at all.
  let credit = $state('');
  let copyright = $state('');
  $effect(() => {
    const id = assetId;
    credit = '';
    copyright = '';
    if (restricted) return;
    let current = true;
    void (async () => {
      try {
        const { data, error } = await api.GET('/assets/{id}/fields', {
          params: { path: { id } },
        });
        if (!current || error || !Array.isArray(data)) return;
        const rows = data as AssetFieldValue[];
        const read = (code: string) => {
          const f = rows.find((r) => r.field_code === code);
          return f ? formatFieldValue(f, t).text : '';
        };
        credit = read('credit');
        copyright = read('copyright');
      } catch {
        // Optional facts: on failure there is simply nothing to show.
      }
    })();
    return () => {
      current = false;
    };
  });

  const hasFacts = $derived(!!(typeLabel || dimensions || version != null || credit || copyright));
</script>

<div class="space-y-3 p-3 text-xs" data-testid="asset-details">
  <!-- The work itself first. -->
  <section class="space-y-1">
    <h3 class="text-sm font-semibold text-fg [overflow-wrap:anywhere]" data-testid="asset-details-title">{title}</h3>
    {#if description}
      <p class="whitespace-pre-line text-xs text-fg-muted [overflow-wrap:anywhere]">{description}</p>
    {/if}
  </section>

  {#if hasFacts}
    <!-- C1: the value track is minmax(0, 1fr) and every value is min-w-0
         with overflow-wrap:anywhere. A grid item's automatic minimum is
         its min-content width, so with a plain `1fr` one long unbroken
         credit grew the track past the sheet (measured: to x≈872 in a
         388px panel); `break-words` does not lower min-content, `anywhere`
         does. Labels are `auto` so a long translated label wraps at its
         words instead of pushing the values off screen. Nothing is
         clipped: the whole value wraps onto as many lines as it needs. -->
    <dl class="grid grid-cols-[auto_minmax(0,1fr)] gap-x-3 gap-y-1" data-testid="asset-details-facts">
      {#if typeLabel}
        <dt class="text-fg-muted">{t('viewer_menu.about_type')}</dt>
        <dd class="min-w-0 text-fg [overflow-wrap:anywhere]">{typeLabel}</dd>
      {/if}
      {#if dimensions}
        <dt class="text-fg-muted">{t('viewer_menu.about_dimensions')}</dt>
        <dd class="min-w-0 text-fg">{dimensions}</dd>
      {/if}
      {#if version != null}
        <dt class="text-fg-muted">{t('asset_details.version')}</dt>
        <dd class="min-w-0 text-fg">{version}</dd>
      {/if}
      {#if credit}
        <dt class="text-fg-muted">{t('asset_details.credit')}</dt>
        <dd class="min-w-0 whitespace-pre-line text-fg [overflow-wrap:anywhere]" data-testid="asset-details-credit">{credit}</dd>
      {/if}
      {#if copyright}
        <dt class="text-fg-muted">{t('asset_details.copyright')}</dt>
        <dd class="min-w-0 whitespace-pre-line text-fg [overflow-wrap:anywhere]" data-testid="asset-details-copyright">{copyright}</dd>
      {/if}
    </dl>
  {/if}

  <!-- #899 — withheld assets get no download affordance; the bytes
       404 for this caller. -->
  {#if !ctx.asset.restricted}
    <div class="flex gap-2">
      <a
        href={`/api/v1/assets/${ctx.asset.id}/file`}
        download
        class="rounded border border-border bg-surface-elevated px-2 py-1 text-fg hover:border-accent"
      >{t('viewer_preview.download_original')}</a>
    </div>
  {/if}

  <!-- #1831: Fit and zoom moved to the viewer header's More menu. -->


  <!-- #1831 — the low-level facts, closed by default. A native
       <details>: keyboard (Enter/Space on the summary) and touch
       operable without script. The full hash stays reachable. -->
  <details class="group rounded-md border border-border bg-surface-elevated" data-testid="asset-details-technical">
    <summary
      class="cursor-pointer select-none rounded-md px-3 py-2 text-[11px] font-medium text-fg-muted hover:text-fg focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring"
    >
      {t('asset_details.technical')}
    </summary>
    <dl class="grid grid-cols-[auto_minmax(0,1fr)] gap-x-3 gap-y-1 px-3 pb-3">
      <dt class="text-fg-muted">{t('asset_details.asset_id')}</dt>
      <dd class="min-w-0 break-all font-mono text-[10px] text-fg" data-testid="asset-details-id">{ctx.asset.id}</dd>
      {#if ctx.asset.file_hash}
        <dt class="text-fg-muted">{t('asset_details.file_hash')}</dt>
        <dd class="min-w-0 break-all font-mono text-[10px] text-fg" data-testid="asset-details-hash">{ctx.asset.file_hash}</dd>
      {/if}
      {#if ctx.asset.original_basename}
        <dt class="text-fg-muted">{t('asset_details.original_name')}</dt>
        <dd class="min-w-0 break-all text-fg" data-testid="asset-details-original-name">{ctx.asset.original_basename}</dd>
      {/if}
    </dl>
  </details>

  <!-- Phase 1.14.B — vector similarity neighbours. Lazy-loads from
       /assets/{id}/similar; renders empty state when the embedding
       hasn't been computed yet (just-uploaded asset). -->
  <SimilarAssetsPanel assetId={ctx.asset.id} />

  {#if ctx.controller.kind === '3d' && ctx.modelSession && (ctx.asset.file_extension || '').toLowerCase().replace(/^\./, '') !== 'mview'}
    <!-- Kind-specific hint: when a richer tool exists for this asset,
         nudge the user toward it. ModelTool owns the rich 3D surface
         for glTF/FBX/OBJ; this fallback only renders the asset
         identity above. Hidden for .mview since Marmoset's WebViewer
         is closed-source and we don't surface a ModelTool for it. -->
    <p class="rounded border border-border bg-surface-elevated/60 p-2 text-[10px] leading-snug text-fg-muted">
      Switch to the <span class="font-medium text-fg">3D Viewer</span> tool above for camera / lighting / display / material controls.
    </p>
  {:else if ctx.controller.kind === '3d' && (ctx.asset.file_extension || '').toLowerCase().replace(/^\./, '') === 'mview'}
    <p class="rounded border border-border bg-surface-elevated/60 p-2 text-[10px] leading-snug text-fg-muted">
      <span class="font-medium text-fg">.mview</span> renders through Marmoset Toolbag's WebViewer. Hover the canvas for its built-in orbit, lighting, animation, and material controls.
    </p>
  {/if}
</div>
