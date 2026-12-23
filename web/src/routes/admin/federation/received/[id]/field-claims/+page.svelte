<!-- SPDX-License-Identifier: AGPL-3.0-only -->
<!-- Copyright (C) 2026 Kenneth Blossom -->
<script lang="ts">
  // Admin: the custom-value claims of one received asset (#1776, ADR 0110
  // §3; GET /federation/received-assets/{id}/field-claims). For field
  // administrators: every claim of the asset's current snapshot as the
  // origin declared it, with the verdict the server decided on this request
  // and why it is or is not shown to readers, and the exact mapping
  // decision recorded for the origin peer and the code.
  //
  // The server decides who may read this (fields.admin or system.admin, and
  // the record viewable by the caller) and answers every refusal with the
  // same 404, shown as "not available". Reading changes nothing. Each claim
  // says whose finding its verdict is: the origin's claim, the approval, or
  // this instance's own definition. The mapping state is read from the
  // peer's whole chain of decisions; when it cannot be read whole the page
  // says so and shows none. Every value is the origin's claim, shown as its
  // JSON text.
  //
  // The page belongs to one id and one signed-in operator: a change of
  // either clears it and drops every late answer. Refresh reads it all
  // again.
  import { untrack } from 'svelte';
  import { page } from '$app/state';
  import { site } from '$stores/site.svelte';
  import { auth } from '$stores/auth.svelte';
  import { t } from '$stores/lang.svelte';
  import { api } from '$api/client';
  import type { ReceivedAssetDetail } from '$lib/received/received';
  import {
    readDecisions,
    verdictKey,
    verdictSide,
    type CodeDecisions,
    type FieldClaims,
  } from '$lib/admin/fieldMappings';

  const x = (k: string, v?: Record<string, string | number>) => t(`admin.fields.claims.${k}`, v);

  const id = $derived(page.params.id ?? '');
  const allowed = $derived(auth.ready && !auth.capsUnavailable && auth.can('fields.admin'));
  const key = $derived(allowed ? `${auth.user?.ref ?? 'none'}:${id}` : 'none');

  let seq = 0;
  let loading = $state(false);
  let missing = $state(false);
  let error = $state('');
  let detail = $state<ReceivedAssetDetail | null>(null);
  let claims = $state<FieldClaims | null>(null);
  let decisions = $state<Map<string, CodeDecisions> | null>(null);
  let decisionsProblem = $state('');
  let localCodes = $state<Map<string, { id: string; label: string }> | null>(null);

  function clear(): void {
    loading = false;
    missing = false;
    error = '';
    detail = null;
    claims = null;
    decisions = null;
    decisionsProblem = '';
    localCodes = null;
  }

  async function load(): Promise<void> {
    const mine = ++seq;
    const want = id;
    clear();
    if (!allowed || want === '') return;
    loading = true;
    const live = () => mine === seq && want === id;
    try {
      const [d, c] = await Promise.all([
        api.GET('/federation/received-assets/{id}', { params: { path: { id: want } } }),
        api.GET('/federation/received-assets/{id}/field-claims', { params: { path: { id: want } } }),
      ]);
      if (!live()) return;
      if (c.response?.status === 404 || d.response?.status === 404 || d.response?.status === 410) {
        missing = true;
        return;
      }
      if (c.response?.status !== 200 || !c.data || d.response?.status !== 200 || !d.data) {
        error = x('failed', { status: c.response?.status ?? d.response?.status ?? '?' });
        return;
      }
      detail = d.data as ReceivedAssetDetail;
      claims = c.data;
      const peerId = detail.asset.peer_id;
      const [dr, fl] = await Promise.all([
        readDecisions(peerId, live),
        api.GET('/fields', { params: { query: {} } }).catch(() => null),
      ]);
      if (!live()) return;
      if (dr === null) return;
      if (dr.kind === 'ok') decisions = dr.byCode;
      else decisionsProblem = dr.kind === 'incomplete' ? x('decisions_incomplete') : x('decisions_failed');
      if (fl && fl.response?.status === 200 && Array.isArray(fl.data)) {
        localCodes = new Map((fl.data as { id: string; code: string; label: string }[]).map((f) => [f.code, { id: f.id, label: f.label }]));
      }
    } catch {
      if (live()) error = x('failed', { status: 'network' });
    } finally {
      if (live()) loading = false;
    }
  }

  $effect(() => {
    void key;
    untrack(() => void load());
    return () => {
      seq++;
    };
  });

  function sideLabel(verdict: string): string {
    return x(`side_${verdictSide(verdict)}`);
  }

  function when(s: string | null | undefined): string {
    if (!s) return '';
    const d = new Date(s);
    return Number.isNaN(d.getTime()) ? s : d.toLocaleString();
  }

  let retryingAuth = $state(false);
  async function retryAuth() {
    if (retryingAuth) return;
    retryingAuth = true;
    try {
      await auth.refresh();
    } finally {
      retryingAuth = false;
    }
  }
</script>

<svelte:head><title>{x('title')} - {site.name}</title></svelte:head>

<header class="mb-4">
  <a href="/admin/federation/received" class="text-sm text-fg-muted hover:underline">{x('back')}</a>
  <h2 class="text-2xl font-semibold">{x('title')}</h2>
  <p class="text-sm text-fg-muted">{x('intro')}</p>
</header>

{#if !auth.ready}
  <p class="text-fg-muted" role="status">{t('common.loading')}</p>
{:else if auth.capsUnavailable}
  <div class="rounded border border-warning/40 bg-warning/10 p-3 text-sm" role="alert" data-testid="field-claims-caps-unavailable">
    {x('caps_unavailable')}
    <button type="button" onclick={retryAuth} disabled={retryingAuth} class="ml-2 underline disabled:opacity-50">{x('retry')}</button>
  </div>
{:else if !allowed}
  <div class="rounded border border-danger/40 bg-danger/10 p-3 text-sm text-danger" role="alert" data-testid="field-claims-denied">{x('denied')}</div>
{:else if loading}
  <p class="text-fg-muted" role="status" data-testid="field-claims-loading">{t('common.loading')}</p>
{:else if missing}
  <p class="rounded border border-border px-3 py-2 text-sm text-fg-muted" data-testid="field-claims-missing">{x('missing')}</p>
{:else if error}
  <p role="alert" class="rounded border border-danger/40 bg-danger/10 px-3 py-2 text-sm text-danger" data-testid="field-claims-error">
    {error}
    <button type="button" class="ml-2 underline" onclick={load} data-testid="field-claims-retry">{x('retry')}</button>
  </p>
{:else if detail && claims}
  <section class="mb-4 rounded border border-border bg-bg-soft p-3 text-sm" data-testid="field-claims-record">
    <dl class="grid gap-x-4 gap-y-1 sm:grid-cols-[max-content_1fr]">
      <dt class="text-fg-muted">{x('record')}</dt>
      <dd><a class="text-accent hover:underline" href={`/account/received/${encodeURIComponent(detail.asset.id)}`}><code class="break-all">{detail.asset.id}</code></a></dd>
      <dt class="text-fg-muted">{x('peer')}</dt>
      <dd class="break-words" data-testid="field-claims-peer" data-peer={detail.asset.peer_id}>{detail.asset.peer_name ?? detail.asset.peer_url} <code class="text-xs text-fg-muted">{detail.asset.peer_id}</code></dd>
      {#if claims.revision_id}
        <dt class="text-fg-muted">{x('revision')}</dt><dd><code class="break-all text-xs">{claims.revision_id}</code></dd>
      {/if}
      {#if claims.activity_uri}
        <dt class="text-fg-muted">{x('activity')}</dt><dd class="break-all text-xs">{claims.activity_uri}</dd>
      {/if}
      {#if claims.published}
        <dt class="text-fg-muted">{x('published')}</dt><dd class="break-all text-xs">{claims.published}</dd>
      {/if}
    </dl>
    <p class="mt-2 text-xs text-fg-muted">{x('negotiation_note')}</p>
    <p class="mt-1 text-xs">
      <a class="text-accent hover:underline" href={`/admin/fields/federation-mappings?peer=${encodeURIComponent(detail.asset.peer_id)}`} data-testid="field-claims-mappings-link">{x('mappings_link')}</a>
    </p>
  </section>
  {#if decisionsProblem}
    <p role="alert" class="mb-3 rounded border border-warning/40 bg-warning/10 px-3 py-2 text-sm" data-testid="field-claims-decisions-problem">{decisionsProblem}</p>
  {/if}
  {#if claims.claims.length === 0}
    <p class="text-sm text-fg-muted" data-testid="field-claims-empty">{x('empty')}</p>
  {:else}
    <ul class="space-y-3">
      {#each claims.claims as c (c.code)}
        {@const side = verdictSide(c.verdict)}
        {@const vk = verdictKey(c.verdict)}
        {@const g = decisions?.get(c.code)}
        {@const local = localCodes?.get(c.code)}
        <li class="rounded border p-3 text-sm {side === 'compatible' ? 'border-accent/40' : 'border-warning/40'}" data-testid="field-claim" data-code={c.code} data-verdict={c.verdict} data-side={side}>
          <div class="flex flex-wrap items-baseline justify-between gap-2">
            <h3 class="font-semibold"><code>{c.code}</code></h3>
            <span class="text-xs" data-testid="field-claim-shown">{side === 'compatible' ? x('shown_yes') : x('shown_no')}</span>
          </div>
          <dl class="mt-2 grid gap-x-4 gap-y-1 text-xs sm:grid-cols-[max-content_1fr]">
            <dt class="text-fg-muted">{x('declared_type')}</dt><dd><code>{c.type}</code></dd>
            <dt class="text-fg-muted">{x('declared_schema')}</dt><dd><code class="break-all">{c.schema}</code></dd>
            <dt class="text-fg-muted">{x('value')}</dt><dd><code class="break-all whitespace-pre-wrap" data-testid="field-claim-value">{JSON.stringify(c.value)}</code></dd>
            <dt class="text-fg-muted">{x('verdict_label')}</dt>
            <dd data-testid="field-claim-verdict">
              <code>{c.verdict}</code>
              <span class="ml-1 rounded border border-border px-1 text-[10px] uppercase" data-testid="field-claim-side">{sideLabel(c.verdict)}</span>
              {#if vk}<span class="block text-fg-muted">{t(vk)}</span>{/if}
            </dd>
            <dt class="text-fg-muted">{x('local_definition')}</dt>
            <dd data-testid="field-claim-local">
              {#if c.field_id}
                <code class="break-all">{c.field_id}</code>
              {/if}
              {#if local}
                <a class="ml-1 text-accent hover:underline" href={`/admin/fields/${encodeURIComponent(c.code)}`}>{local.label}</a>
              {:else if localCodes !== null}
                <span class="text-fg-muted">{x('local_none')}</span>
              {/if}
            </dd>
            <dt class="text-fg-muted">{x('mapping')}</dt>
            <dd data-testid="field-claim-mapping" data-state={decisions === null ? 'unknown' : g?.current?.state ?? 'none'}>
              {#if decisions === null}
                <span class="text-fg-muted">{x('mapping_unknown')}</span>
              {:else if !g || g.decisions.length === 0}
                {x('mapping_none')}
              {:else if g.current}
                {@const a = g.current}
                <span class="block">{x('mapping_' + a.state, { id: a.approval_id })}</span>
                <span class="block text-fg-muted">{x('mapping_local', { id: a.local_field_id })}</span>
                <span class="block text-fg-muted">{x('mapping_approved', { when: when(a.approved_at) })}{#if a.ended_at} {x('mapping_ended', { when: when(a.ended_at) })}{/if}</span>
                <span class="block" data-testid="field-claim-digest-match" data-match={a.source_digest === c.schema ? 'true' : 'false'}>
                  {a.source_digest === c.schema ? x('digest_same') : x('digest_differs', { digest: a.source_digest })}
                </span>
              {:else}
                <span class="text-warning">{x('mapping_unclear')}</span>
              {/if}
            </dd>
          </dl>
        </li>
      {/each}
    </ul>
  {/if}
  <button type="button" class="mt-4 rounded border border-border px-3 py-1.5 text-sm hover:bg-bg" onclick={load} data-testid="field-claims-refresh">{x('refresh')}</button>
{/if}
