<!-- SPDX-License-Identifier: AGPL-3.0-only -->
<!-- Copyright (C) 2026 Kenneth Blossom -->
<script lang="ts">
  // One field's federation settings on its detail page (#1776, ADR 0110 §5
  // and §1): the outgoing opt-in and a way to the incoming mappings.
  //
  // Outgoing: whether an operator opted this definition in to share its
  // values with peers (GET and PUT /fields/federation-sharing/{field_id}).
  // The opt-in is necessary, never sufficient: a value is offered only
  // while the field, the asset, the peer and its grant all qualify, and
  // only to a peer whose stored intersection holds asset-fields-1 and its
  // three prerequisites. A definition whose values can never travel
  // says why and offers no opt-in; opting out is always offered. The page
  // shows the state the server answered, never an optimistic one, and a
  // failed change reads the state again.
  //
  // Incoming: a peer's values for this code are shown only under an
  // approval given from a reviewed import receipt; the mappings page lists
  // them per peer, narrowed to this code.
  import { untrack } from 'svelte';
  import { api } from '$api/client';
  import { auth } from '$stores/auth.svelte';
  import { t } from '$stores/lang.svelte';
  import { unsupportedKey, type FieldSharing, type FieldSharingRefusal } from '$lib/admin/fieldMappings';

  let { fieldId, code }: { fieldId: string; code: string } = $props();

  const x = (k: string, v?: Record<string, string | number>) => t(`admin.field_detail.sharing.${k}`, v);
  const allowed = $derived(auth.ready && !auth.capsUnavailable && auth.can('fields.admin'));
  const key = $derived(allowed ? `${auth.user?.ref ?? 'none'}:${fieldId}` : 'none');

  let seq = 0;
  let sharing = $state<FieldSharing | null>(null);
  let loading = $state(false);
  let loadError = $state('');
  let saving = $state(false);
  let saveError = $state('');
  let saved = $state<'on' | 'off' | 'unchanged' | null>(null);

  async function load(): Promise<void> {
    const mine = ++seq;
    const want = fieldId;
    sharing = null;
    loadError = '';
    if (!allowed) return;
    loading = true;
    try {
      const r = await api.GET('/fields/federation-sharing/{field_id}', { params: { path: { field_id: want } } });
      if (mine !== seq) return;
      if (r.response?.status !== 200 || !r.data) {
        loadError = x('load_failed', { status: r.response?.status ?? '?' });
        return;
      }
      sharing = r.data;
    } catch {
      if (mine === seq) loadError = x('load_failed', { status: 'network' });
    } finally {
      if (mine === seq) loading = false;
    }
  }

  $effect(() => {
    void key;
    untrack(() => {
      saved = null;
      saveError = '';
      saving = false;
      void load();
    });
    return () => {
      seq++;
    };
  });

  async function set(shared: boolean): Promise<void> {
    if (saving || !allowed || sharing === null) return;
    const mine = seq;
    saving = true;
    saveError = '';
    saved = null;
    try {
      const r = await api.PUT('/fields/federation-sharing/{field_id}', {
        params: { path: { field_id: fieldId } },
        body: { shared },
      });
      if (mine !== seq) return;
      if (r.response?.status === 200 && r.data) {
        sharing = r.data.sharing;
        saved = r.data.changed ? (r.data.sharing.shared ? 'on' : 'off') : 'unchanged';
        return;
      }
      const ref = (r.error ?? {}) as Partial<FieldSharingRefusal>;
      const uk = unsupportedKey(ref.unsupported_reason);
      saveError = ref.reason === 'unsupported' && uk ? x('refused_unsupported', { why: t(uk) }) : x('save_failed', { detail: ref.reason ?? 'HTTP ' + (r.response?.status ?? '?') });
    } catch {
      if (mine !== seq) return;
      saveError = x('save_failed', { detail: 'network' });
    } finally {
      if (mine === seq) saving = false;
    }
    // Not saved: show the state the server holds now.
    if (mine === seq && saveError !== '') void load();
  }

  function when(s: string | null | undefined): string {
    if (!s) return '';
    const d = new Date(s);
    return Number.isNaN(d.getTime()) ? s : d.toLocaleString();
  }
</script>

{#if allowed}
  <section class="mt-4 space-y-2 rounded border border-border bg-bg-soft p-3 text-sm" data-testid="field-sharing" aria-busy={loading || saving}>
    <h3 class="text-sm font-semibold">{x('title')}</h3>
    <p class="text-xs text-fg-muted">{x('intro')}</p>
    {#if loading && sharing === null}
      <p role="status" class="text-fg-muted">{t('common.loading')}</p>
    {:else if loadError}
      <p role="alert" class="text-danger" data-testid="field-sharing-load-error">
        {loadError}
        <button type="button" class="ml-2 underline" onclick={load}>{x('retry')}</button>
      </p>
    {:else if sharing}
      <p data-testid="field-sharing-state" data-shared={sharing.shared ? 'true' : 'false'} data-supported={sharing.supported ? 'true' : 'false'}>
        {#if sharing.shared}
          {x('state_on', { when: when(sharing.shared_at) })}
          {#if sharing.shared_by !== null}<span class="text-fg-muted">{x('by', { ref: sharing.shared_by })}</span>{/if}
        {:else}
          {x('state_off')}
        {/if}
      </p>
      {#if !sharing.supported}
        {@const uk = unsupportedKey(sharing.unsupported_reason)}
        <p class="text-xs text-warning" data-testid="field-sharing-unsupported" data-reason={sharing.unsupported_reason ?? ''}>
          {x('unsupported_label')} {uk ? t(uk) : ''} <code>({sharing.unsupported_reason ?? ''})</code>
        </p>
      {/if}
      <p class="text-xs text-fg-muted">{x('necessary_note')}</p>
      <div class="flex flex-wrap gap-2">
        {#if sharing.shared}
          <button type="button" class="rounded border border-border px-3 py-1.5 hover:bg-bg disabled:opacity-50" disabled={saving} onclick={() => set(false)} data-testid="field-sharing-off">{x('turn_off')}</button>
        {:else if sharing.supported}
          <button type="button" class="rounded border border-border px-3 py-1.5 hover:bg-bg disabled:opacity-50" disabled={saving} onclick={() => set(true)} data-testid="field-sharing-on">{x('turn_on')}</button>
        {/if}
      </div>
      {#if saved}
        <p role="status" class="text-xs" data-testid="field-sharing-saved" data-saved={saved}>{x('saved_' + saved)}</p>
      {/if}
      {#if saveError}
        <p role="alert" class="text-xs text-danger" data-testid="field-sharing-save-error">{saveError}</p>
      {/if}
    {/if}
    <h3 class="pt-2 text-sm font-semibold">{x('incoming_title')}</h3>
    <p class="text-xs text-fg-muted">{x('incoming_intro')}</p>
    <a class="text-xs text-accent hover:underline" href={`/admin/fields/federation-mappings?code=${encodeURIComponent(code)}`} data-testid="field-sharing-mappings-link">{x('incoming_link')}</a>
  </section>
{/if}
