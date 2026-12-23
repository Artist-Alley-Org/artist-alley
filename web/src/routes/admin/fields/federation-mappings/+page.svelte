<!-- SPDX-License-Identifier: AGPL-3.0-only -->
<!-- Copyright (C) 2026 Kenneth Blossom -->
<script lang="ts">
  // Admin: one peer's field mappings (#1776, ADR 0110 §1; the page beside
  // the import history). For field administrators: every decision recorded
  // for the chosen peer, by code, with the current one (the one nothing
  // follows) and its history, and a Revoke for the current approval while
  // it is active.
  //
  // An approval is given only from a reviewed schema import receipt (the
  // import history and the schema exchange page offer it per adopted
  // item), never here: importing a definition and approving a peer's values
  // for it stay separate acts. A revoke names its exact approval id; a
  // newer decision since is a 409, said as such, and the page reads the
  // decisions again after every definite answer. An answer that never
  // arrives says the outcome is unknown and offers the same revoke again
  // (a repeat of a revoke that took effect answers `replayed`).
  //
  // `?peer=` preselects the peer and `?code=` narrows the list to one code
  // (the field detail page links here with it). The page belongs to one
  // signed-in operator: a change of account, of rights or of peer clears
  // what it showed and drops every late answer.
  import { untrack } from 'svelte';
  import { page } from '$app/state';
  import { goto } from '$app/navigation';
  import { site } from '$stores/site.svelte';
  import { auth } from '$stores/auth.svelte';
  import { t } from '$stores/lang.svelte';
  import MappingPeerChooser from '$lib/admin/MappingPeerChooser.svelte';
  import { postText } from '$lib/admin/schemaExchange';
  import {
    MAPPING_ENDPOINTS,
    isLowerUuid,
    mappingReasonKey,
    readDecisions,
    type CodeDecisions,
    type MappingApprovalResult,
    type MappingRefusal,
  } from '$lib/admin/fieldMappings';

  const x = (k: string, v?: Record<string, string | number>) => t(`admin.fields.mappings.${k}`, v);

  const allowed = $derived(auth.ready && !auth.capsUnavailable && auth.can('fields.admin'));
  const peerParam = $derived.by(() => {
    const p = page.url.searchParams.get('peer');
    return p !== null && isLowerUuid(p) ? p : null;
  });
  const codeFilter = $derived(page.url.searchParams.get('code') ?? '');
  const key = $derived(allowed ? `${auth.user?.ref ?? 'none'}:${peerParam ?? ''}` : 'none');

  let seq = 0;
  // Bumped by every change of operator, rights or peer: a revoke answers
  // only within the view it was sent from.
  let view = 0;
  let loading = $state(false);
  let problem = $state('');
  let groups = $state<CodeDecisions[] | null>(null);

  // One revoke at a time, bound to its exact approval and to this view.
  let revoking = $state<string | null>(null);
  let unknownRevoke = $state<string | null>(null);
  let notice = $state<{ kind: 'revoked' | 'replayed'; id: string } | null>(null);
  let refusal = $state<{ id: string; status: number; reason: string } | null>(null);

  async function load(): Promise<void> {
    const mine = ++seq;
    const p = peerParam;
    loading = false;
    problem = '';
    groups = null;
    if (!allowed || p === null) return;
    loading = true;
    const r = await readDecisions(p, () => mine === seq && peerParam === p);
    if (r === null || mine !== seq) return;
    loading = false;
    if (r.kind === 'ok') {
      groups = [...r.byCode.values()].sort((a, b) => (a.code < b.code ? -1 : a.code > b.code ? 1 : 0));
      return;
    }
    problem =
      r.kind === 'no_peer' ? x('reason.peer_not_found') : r.kind === 'incomplete' ? x('decisions_incomplete') : x('decisions_failed', { status: r.status ?? 'network' });
  }

  $effect(() => {
    void key;
    untrack(() => {
      view++;
      revoking = null;
      unknownRevoke = null;
      notice = null;
      refusal = null;
      void load();
    });
    return () => {
      seq++;
      view++;
    };
  });

  function choosePeer(p: string | null, _label: string | null): void {
    if (p === peerParam) return;
    const url = new URL(page.url.href);
    if (p) url.searchParams.set('peer', p);
    else url.searchParams.delete('peer');
    void goto(url);
  }

  const shown = $derived(groups === null ? null : codeFilter === '' ? groups : groups.filter((g) => g.code === codeFilter));

  async function revoke(approvalId: string): Promise<void> {
    if (revoking !== null || !allowed) return;
    const mine = view;
    revoking = approvalId;
    notice = null;
    refusal = null;
    const r = await postText(MAPPING_ENDPOINTS.revoke(approvalId), '{}');
    if (mine !== view) return;
    revoking = null;
    if (r.kind === 'ambiguous') {
      unknownRevoke = approvalId;
      return;
    }
    unknownRevoke = null;
    if (r.status === 200) {
      const res = r.body as MappingApprovalResult;
      notice = { kind: res.replayed ? 'replayed' : 'revoked', id: res.approval.approval_id };
    } else {
      const b = (r.body ?? {}) as Partial<MappingRefusal>;
      refusal = { id: approvalId, status: r.status, reason: b.reason ?? '' };
    }
    void load();
  }

  function when(s: string | null | undefined): string {
    if (!s) return '';
    const d = new Date(s);
    return Number.isNaN(d.getTime()) ? s : d.toLocaleString();
  }

  function who(ref: number | null): string {
    return ref === null ? x('removed_account') : x('user_ref', { ref });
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
  <a href="/admin/fields" class="text-sm text-fg-muted hover:underline">{x('back')}</a>
  <h2 class="text-2xl font-semibold">{x('title')}</h2>
  <p class="text-sm text-fg-muted">
    {x('intro')}
    <a href="/admin/fields/import-history" class="text-accent hover:underline">{x('history_link')}</a>
  </p>
  <p class="mt-1 text-xs text-fg-muted">{x('negotiation_note')}</p>
</header>

{#if !auth.ready}
  <p class="text-fg-muted" role="status">{t('common.loading')}</p>
{:else if auth.capsUnavailable}
  <div class="rounded border border-warning/40 bg-warning/10 p-3 text-sm" role="alert" data-testid="mappings-caps-unavailable">
    {x('caps_unavailable')}
    <button type="button" onclick={retryAuth} disabled={retryingAuth} class="ml-2 underline disabled:opacity-50">{x('retry')}</button>
  </div>
{:else if !allowed}
  <div class="rounded border border-danger/40 bg-danger/10 p-3 text-sm text-danger" role="alert" data-testid="mappings-denied">{x('denied')}</div>
{:else}
  <section class="mb-4">
    {#key peerParam}
      <MappingPeerChooser value={peerParam} onchoose={choosePeer} testid="mappings-peer" />
    {/key}
    {#if codeFilter !== ''}
      <p class="mt-2 text-xs" data-testid="mappings-code-filter">
        {x('code_filter', { code: codeFilter })}
        <a class="ml-1 text-accent hover:underline" href={peerParam ? `/admin/fields/federation-mappings?peer=${encodeURIComponent(peerParam)}` : '/admin/fields/federation-mappings'}>{x('code_filter_clear')}</a>
      </p>
    {/if}
  </section>

  {#if notice}
    <p role="status" class="mb-3 rounded border border-border px-3 py-2 text-sm" data-testid="mappings-notice" data-kind={notice.kind}>
      {notice.kind === 'revoked' ? x('revoked', { id: notice.id }) : x('revoke_replayed', { id: notice.id })}
    </p>
  {/if}
  {#if refusal}
    <p role="alert" class="mb-3 rounded border border-danger/40 bg-danger/10 px-3 py-2 text-sm text-danger" data-testid="mappings-refusal" data-reason={refusal.reason}>
      {refusal.reason ? t(mappingReasonKey(refusal.reason)) : x('refused_status', { status: refusal.status })} <code>({refusal.reason || 'HTTP ' + refusal.status})</code>
    </p>
  {/if}
  {#if unknownRevoke}
    <div role="alert" class="mb-3 rounded border border-warning/40 bg-warning/10 px-3 py-2 text-sm" data-testid="mappings-revoke-unknown">
      {x('revoke_unknown', { id: unknownRevoke })}
      <button type="button" class="ml-2 underline" disabled={revoking !== null} onclick={() => unknownRevoke && revoke(unknownRevoke)} data-testid="mappings-revoke-retry">{x('revoke_retry')}</button>
    </div>
  {/if}

  {#if peerParam === null}
    <p class="text-sm text-fg-muted" data-testid="mappings-choose">{x('choose_peer')}</p>
  {:else if loading}
    <p class="text-fg-muted" role="status" data-testid="mappings-loading">{t('common.loading')}</p>
  {:else if problem}
    <p role="alert" class="rounded border border-danger/40 bg-danger/10 px-3 py-2 text-sm text-danger" data-testid="mappings-problem">
      {problem}
      <button type="button" class="ml-2 underline" onclick={load}>{x('retry')}</button>
    </p>
  {:else if shown !== null}
    {#if shown.length === 0}
      <p class="text-sm text-fg-muted" data-testid="mappings-empty">{x('empty')}</p>
    {:else}
      <ul class="space-y-3">
        {#each shown as g (g.code)}
          {@const c = g.current}
          <li class="rounded border border-border bg-bg-soft p-3 text-sm" data-testid="mapping-code" data-code={g.code} data-state={c?.state ?? 'unclear'}>
            <div class="flex flex-wrap items-baseline justify-between gap-2">
              <h3 class="font-semibold"><a class="hover:underline" href={`/admin/fields/${encodeURIComponent(g.code)}`}><code>{g.code}</code></a></h3>
              {#if c}
                <span class="rounded border border-border px-1.5 text-xs uppercase" data-testid="mapping-current-state">{x('state_' + c.state)}</span>
              {:else}
                <span class="text-xs text-warning">{x('decision_unclear')}</span>
              {/if}
            </div>
            {#if c}
              <dl class="mt-2 grid gap-x-4 gap-y-1 text-xs sm:grid-cols-[max-content_1fr]">
                <dt class="text-fg-muted">{x('approval')}</dt><dd><code class="break-all" data-testid="mapping-current-id">{c.approval_id}</code></dd>
                <dt class="text-fg-muted">{x('local_field')}</dt><dd><code class="break-all">{c.local_field_id}</code></dd>
                <dt class="text-fg-muted">{x('source_digest')}</dt><dd><code class="break-all">{c.source_digest}</code></dd>
                <dt class="text-fg-muted">{x('source_type')}</dt><dd><code>{c.source.type}</code></dd>
                <dt class="text-fg-muted">{x('receipt')}</dt>
                <dd><a class="text-accent hover:underline" href={`/admin/fields/import-history?receipt=${encodeURIComponent(c.receipt_id)}`}><code class="break-all">{c.receipt_id}</code></a></dd>
                <dt class="text-fg-muted">{x('approved')}</dt><dd>{when(c.approved_at)} ({who(c.approved_by)})</dd>
                {#if c.ended_at}
                  <dt class="text-fg-muted">{x('ended')}</dt><dd>{when(c.ended_at)} ({who(c.ended_by)})</dd>
                {/if}
              </dl>
              {#if c.state === 'active'}
                <button
                  type="button"
                  class="mt-2 rounded border border-danger/40 px-3 py-1 text-xs text-danger hover:bg-danger/10 disabled:opacity-50"
                  disabled={revoking !== null || unknownRevoke !== null}
                  onclick={() => revoke(c.approval_id)}
                  data-testid="mapping-revoke"
                >
                  {revoking === c.approval_id ? x('revoking') : x('revoke')}
                </button>
              {:else}
                <p class="mt-2 text-xs text-fg-muted">{x('approve_from_receipt')}</p>
              {/if}
            {/if}
            {#if g.decisions.length > 1}
              <details class="mt-2" data-testid="mapping-history">
                <summary class="cursor-pointer text-xs text-fg-muted">{x('history', { n: g.decisions.length })}</summary>
                <ol class="mt-1 space-y-1 text-xs">
                  {#each g.decisions as a (a.approval_id)}
                    <li data-testid="mapping-history-entry" data-state={a.state}>
                      <code>{a.approval_id}</code> {x('state_' + a.state)}, {when(a.approved_at)}
                      {#if a.predecessor_id}<span class="text-fg-muted">{x('after', { id: a.predecessor_id })}</span>{/if}
                    </li>
                  {/each}
                </ol>
              </details>
            {/if}
          </li>
        {/each}
      </ul>
    {/if}
  {/if}
{/if}
