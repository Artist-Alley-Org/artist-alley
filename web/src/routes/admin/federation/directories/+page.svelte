<!-- SPDX-License-Identifier: AGPL-3.0-only -->
<!-- Copyright (C) 2026 Kenneth Blossom -->
<script lang="ts">
  // Admin federation directories — Phase 1.22.B-c.
  //
  // Two surfaces in one page:
  //   1. Top: subscribed directories + add-subscription form
  //   2. Bottom: when a directory is selected, the cached
  //      entries from that directory with "Pair" buttons that
  //      pre-fill the existing /admin/federation/peers handshake
  //      flow (the directory is purely advisory — actual trust
  //      is established by the per-peer handshake).
  //
  // Per docs/spec/federation-directory/v1.md the subscriber:
  //   - Trusts the operator pubkey ON FIRST USE (admin reviews
  //     fingerprint after fetch)
  //   - Caches entries locally so directory outages don't drop
  //     discovered peers
  //   - Verifies the signed listing on every poll against the
  //     pinned operator key
  //
  // #1520: the list can also name the operator's suggested directory
  // (admins only, while not subscribed). Showing it sends nothing; its
  // Subscribe button is the same subscription request as the form below.
  //
  // #1788: the page follows the viewer's capabilities (ADR 0061: a
  // control whose endpoint refuses the viewer is a bug). The directory
  // list and its entries are federation.read reads. Subscribe,
  // unsubscribe, poll and both publish steps are system.admin
  // (federation/directory/admin.go), and so is pairing with an entry
  // (the peers handshake), so without it those controls are absent and
  // a directory's publish state is shown as text.

  import { onMount } from 'svelte';
  import { site } from '$stores/site.svelte';
  import { goto } from '$app/navigation';
  import { api } from '$api/client';
  import { auth } from '$stores/auth.svelte';
  import { t } from '$stores/lang.svelte';

  interface Directory {
    id: string;
    directory_url: string;
    operator_name: string;
    operator_public_key: string;
    operator_fingerprint: string;
    operator_contact?: string | null;
    enabled: boolean;
    last_polled_at?: string | null;
    last_poll_status: string;
    last_poll_error: string;
    poll_interval_seconds: number;
    notes: string;
    subscribed_at: string;
    subscribed_by_user_ref: number;
    // Publish-side fields (1.22.B-c-bis).
    publish_status?: 'not_published' | 'pending_dns' | 'pending_register' | 'listed' | 'failed';
    publish_pending_token?: string | null;
    publish_token_expires_at?: string | null;
    publish_record_name?: string | null;
    publish_record_value?: string | null;
    publish_listing_id?: string | null;
    publish_last_attempt_at?: string | null;
    publish_last_error?: string | null;
    publish_display_name?: string | null;
    publish_region?: string | null;
    publish_description?: string | null;
    publish_tags?: string[];
  }

  interface Entry {
    id: string;
    directory_id: string;
    instance_url: string;
    display_name: string;
    instance_public_key: string;
    fingerprint: string;
    region?: string;
    description?: string;
    tags?: string[];
    verified_at: string;
    verified_via: string;
    listing_id?: string;
    cached_at: string;
  }

  let directories = $state<Directory[]>([]);
  let entries = $state<Entry[]>([]);
  let selectedID = $state<string | null>(null);
  let loading = $state(true);
  let error = $state<string | null>(null);

  // Subscribe form state.
  let showSubscribe = $state(false);
  let subscribeURL = $state('');
  let subscribeNotes = $state('');
  let subscribeError = $state<string | null>(null);
  let subscribing = $state(false);

  // Suggested directory (#1520): local configuration from the list read.
  let suggestedURL = $state<string | null>(null);
  let suggestionError = $state<string | null>(null);

  // Publish modal state (1.22.B-c-bis).
  let publishDir = $state<Directory | null>(null);
  let publishDisplayName = $state('');
  let publishRegion = $state('');
  let publishDescription = $state('');
  let publishTagsStr = $state('');
  let publishError = $state<string | null>(null);
  let publishBusy = $state(false);

  // #1788: system.admin is the capability every write on this page
  // needs. The server checks each request regardless.
  const canAdmin = $derived(auth.can('system.admin'));

  onMount(() => {
    void loadDirectories();
  });

  async function loadDirectories(): Promise<void> {
    loading = true;
    error = null;
    try {
      const r = await api.GET('/admin/federation/directories');
      if (r.error) {
        error = (r.error as { error?: string } | undefined)?.error ?? t('admin.federation.dir_load_error');
        return;
      }
      directories = (r.data?.items ?? []) as Directory[];
      suggestedURL = r.data?.suggested_directory_url ?? null;
    } finally {
      loading = false;
    }
  }

  async function loadEntries(dir: Directory): Promise<void> {
    selectedID = dir.id;
    const r = await api.GET('/admin/federation/directories/{id}/entries', {
      params: { path: { id: dir.id } },
    });
    if (!r.error) entries = (r.data?.items ?? []) as Entry[];
  }

  // subscribe is the one subscription request, used by the form and by
  // the suggested directory. It returns the error to show, or null.
  async function subscribe(directoryURL: string, notes: string): Promise<string | null> {
    subscribing = true;
    try {
      const body: Record<string, string> = { directory_url: directoryURL };
      if (notes) body.notes = notes;
      const r = await api.POST('/admin/federation/directories', { body: body as never });
      if (r.error) {
        return (r.error as { error?: string } | undefined)?.error ?? t('admin.federation.dir_subscribe_error');
      }
      await loadDirectories();
      return null;
    } finally {
      subscribing = false;
    }
  }

  async function submitSubscribe(): Promise<void> {
    subscribeError = null;
    subscribeError = await subscribe(subscribeURL.trim(), subscribeNotes.trim());
    if (subscribeError) return;
    subscribeURL = '';
    subscribeNotes = '';
    showSubscribe = false;
  }

  async function subscribeSuggested(): Promise<void> {
    if (!suggestedURL) return;
    suggestionError = null;
    suggestionError = await subscribe(suggestedURL, '');
  }

  async function pollNow(dir: Directory): Promise<void> {
    const r = await api.POST('/admin/federation/directories/{id}/poll', {
      params: { path: { id: dir.id } },
    });
    if (!r.error) {
      await loadDirectories();
      if (selectedID === dir.id) await loadEntries(dir);
    }
  }

  async function unsubscribe(dir: Directory): Promise<void> {
    if (!confirm(t('admin.federation.dir_confirm_unsubscribe', { name: dir.operator_name || dir.directory_url }))) return;
    const r = await api.DELETE('/admin/federation/directories/{id}', {
      params: { path: { id: dir.id } },
    });
    if (!r.error) {
      if (selectedID === dir.id) { selectedID = null; entries = []; }
      await loadDirectories();
    }
  }

  function openPublish(dir: Directory): void {
    publishDir = dir;
    publishDisplayName = dir.publish_display_name || dir.operator_name || '';
    publishRegion = dir.publish_region || '';
    publishDescription = dir.publish_description || '';
    publishTagsStr = (dir.publish_tags ?? []).join(', ');
    publishError = null;
  }

  function closePublish(): void {
    publishDir = null;
    publishError = null;
  }

  async function requestPublishChallenge(): Promise<void> {
    if (!publishDir) return;
    publishError = null;
    publishBusy = true;
    try {
      const r = await api.POST('/admin/federation/directories/{id}/publish/challenge', {
        params: { path: { id: publishDir.id } },
      });
      if (r.error) {
        publishError = (r.error as { error?: string } | undefined)?.error ?? t('admin.federation.dir_publish_challenge_error');
        return;
      }
      publishDir = r.data as Directory;
      await loadDirectories();
    } finally {
      publishBusy = false;
    }
  }

  async function registerListing(): Promise<void> {
    if (!publishDir) return;
    publishError = null;
    publishBusy = true;
    try {
      const tags = publishTagsStr
        .split(',')
        .map((t) => t.trim())
        .filter(Boolean);
      const body: Record<string, unknown> = {
        display_name: publishDisplayName.trim(),
      };
      if (publishRegion.trim()) body.region = publishRegion.trim();
      if (publishDescription.trim()) body.description = publishDescription.trim();
      if (tags.length > 0) body.tags = tags;
      const r = await api.POST('/admin/federation/directories/{id}/publish/register', {
        params: { path: { id: publishDir.id } },
        body: body as never,
      });
      if (r.error) {
        publishError = (r.error as { error?: string } | undefined)?.error ?? t('admin.federation.dir_publish_register_error');
        return;
      }
      publishDir = r.data as Directory;
      await loadDirectories();
    } finally {
      publishBusy = false;
    }
  }

  function publishStatusLabel(s: string | null | undefined): string {
    if (!s || s === 'not_published') return '';
    return t(`admin.federation.dir_publish_status_${s}`);
  }

  function pairFromEntry(entry: Entry): void {
    // Drop into the Peers page with a hash that tells it to pre-fill
    // the pair form. Peers reads window.location.hash on mount
    // (peers/+page.svelte prefillPairFromHash, #1797) and, for a
    // system.admin viewer, opens "Pair by URL" with this URL and
    // display name filled in. Nothing is sent until the admin sends
    // the handshake from that form.
    const url = encodeURIComponent(entry.instance_url);
    const name = encodeURIComponent(entry.display_name);
    void goto(`/admin/federation/peers#pair=${url}&name=${name}`);
  }

  function statusLabel(s: string): string {
    return t(`admin.federation.dir_status_${s}`, { fallback: s });
  }

  function timeAgo(iso: string | null | undefined): string {
    if (!iso) return t('admin.federation.dir_never_polled');
    return new Date(iso).toLocaleString();
  }
</script>

<svelte:head><title>{t('admin.federation.dir_title')} — {site.name}</title></svelte:head>

<header class="mb-4">
  <h2 class="text-2xl font-semibold">{t('admin.federation.dir_title')}</h2>
  <p class="text-sm text-fg-muted">{canAdmin ? t('admin.federation.dir_intro') : t('admin.federation.dir_intro_reader')}</p>
  <p class="mt-2 rounded border border-warning/40 bg-warning/10 px-3 py-2 text-xs text-warning">
    <strong>{t('admin.federation.dir_banner_label')}</strong>
    {canAdmin
      ? t('admin.federation.dir_banner', { button: t('admin.federation.dir_pair_with') })
      : t('admin.federation.dir_banner_reader')}
  </p>
</header>

<section class="mb-4 flex items-center justify-between">
  <h3 class="text-lg font-semibold">{t('admin.federation.dir_subscribed')}</h3>
  {#if canAdmin}
    <button
      type="button"
      class="rounded-md bg-accent px-3 py-1.5 text-sm font-medium text-on-accent hover:bg-accent/90"
      onclick={() => (showSubscribe = !showSubscribe)}
    >
      {showSubscribe ? t('admin.federation.dir_cancel') : t('admin.federation.dir_subscribe')}
    </button>
  {/if}
</section>

{#if canAdmin && showSubscribe}
  <form
    class="mb-6 space-y-3 rounded-lg border border-border bg-surface p-4"
    onsubmit={(e) => { e.preventDefault(); void submitSubscribe(); }}
  >
    <h4 class="text-sm font-semibold">{t('admin.federation.dir_subscribe')}</h4>
    <p class="text-xs text-fg-muted">{t('admin.federation.dir_subscribe_help')}</p>
    <label class="block">
      <span class="text-xs font-medium">{t('admin.federation.dir_url')}</span>
      <input
        bind:value={subscribeURL}
        type="url"
        required
        placeholder={t('admin.federation.dir_url_placeholder')}
        class="mt-1 block w-full rounded-md border border-border-strong bg-surface px-3 py-2 text-sm"
      />
    </label>
    <label class="block">
      <span class="text-xs font-medium">{t('admin.federation.dir_notes')}</span>
      <input
        bind:value={subscribeNotes}
        type="text"
        class="mt-1 block w-full rounded-md border border-border-strong bg-surface px-3 py-2 text-sm"
      />
    </label>
    {#if subscribeError}
      <p role="alert" class="rounded border border-danger/40 bg-danger/10 px-3 py-2 text-sm text-danger">{subscribeError}</p>
    {/if}
    <div class="flex justify-end gap-2">
      <button
        type="button"
        class="rounded-md border border-border bg-surface px-3 py-1.5 text-sm hover:bg-state-hover"
        onclick={() => (showSubscribe = false)}
      >{t('admin.federation.dir_cancel')}</button>
      <button
        type="submit"
        class="rounded-md bg-accent px-3 py-1.5 text-sm font-medium text-on-accent hover:bg-accent/90 disabled:opacity-50"
        disabled={subscribing}
      >{subscribing ? t('common.loading') : t('admin.federation.dir_subscribe_submit')}</button>
    </div>
  </form>
{/if}

{#if canAdmin && !loading && !error && suggestedURL}
  <section class="mb-6 rounded-lg border border-border bg-surface p-3" aria-labelledby="dir-suggested-title">
    <div class="flex items-start justify-between gap-3">
      <div class="min-w-0 flex-1">
        <h4 id="dir-suggested-title" class="text-sm font-semibold">{t('admin.federation.dir_suggested_title')}</h4>
        <div class="font-mono text-xs text-fg-muted">{suggestedURL}</div>
        <p class="mt-1 text-xs text-fg-muted">{t('admin.federation.dir_suggested_help')}</p>
      </div>
      <button
        type="button"
        class="flex-shrink-0 rounded-md bg-accent px-3 py-1.5 text-xs font-medium text-on-accent hover:bg-accent/90 disabled:opacity-50"
        disabled={subscribing}
        onclick={subscribeSuggested}
      >{subscribing ? t('common.loading') : t('admin.federation.dir_subscribe_submit')}</button>
    </div>
    {#if suggestionError}
      <p role="alert" class="mt-2 rounded border border-danger/40 bg-danger/10 px-3 py-2 text-sm text-danger">{suggestionError}</p>
    {/if}
  </section>
{/if}

{#if loading}
  <p class="text-sm text-fg-muted">{t('common.loading')}</p>
{:else if error}
  <p role="alert" class="rounded border border-danger/40 bg-danger/10 px-3 py-2 text-sm text-danger">{error}</p>
{:else if directories.length === 0}
  <p class="rounded-md border border-border bg-surface px-4 py-8 text-center text-sm text-fg-muted">
    {canAdmin ? t('admin.federation.dir_empty') : t('admin.federation.dir_empty_reader')}
  </p>
{:else}
  <ul class="mb-6 space-y-2">
    {#each directories as d (d.id)}
      <li class="rounded-lg border border-border bg-surface p-3">
        <div class="flex items-start justify-between gap-3">
          <div class="min-w-0 flex-1">
            <div class="font-medium">{d.operator_name || d.directory_url}</div>
            <div class="font-mono text-xs text-fg-muted">{d.directory_url}</div>
            <div class="mt-1 text-[11px] text-fg-muted">
              {t('admin.federation.dir_fingerprint')}: <span class="font-mono">{d.operator_fingerprint}</span>
            </div>
            <div class="mt-1 text-[11px] text-fg-muted">
              {t('admin.federation.dir_last_poll')}: {timeAgo(d.last_polled_at)} · {t('admin.federation.dir_status')}:
              {#if d.last_poll_status === 'ok'}
                <span class="rounded bg-accent-container px-1.5 py-0.5 text-on-accent-container">{statusLabel(d.last_poll_status)}</span>
              {:else if d.last_poll_status === 'never_polled'}
                <span class="text-fg-muted">{statusLabel(d.last_poll_status)}</span>
              {:else}
                <span class="rounded bg-danger/20 px-1.5 py-0.5 text-danger">{statusLabel(d.last_poll_status)}</span>
              {/if}
            </div>
            {#if d.last_poll_error}
              <div class="mt-1 text-[11px] text-danger">{d.last_poll_error}</div>
            {/if}
          </div>
          <div class="flex flex-shrink-0 flex-col gap-2">
            <button
              type="button"
              class="rounded-md border border-border bg-surface px-3 py-1 text-xs hover:bg-state-hover"
              onclick={() => loadEntries(d)}
            >{t('admin.federation.dir_browse')}</button>
            {#if canAdmin}
              <button
                type="button"
                class="rounded-md border border-border bg-surface px-3 py-1 text-xs hover:bg-state-hover"
                onclick={() => pollNow(d)}
              >{t('admin.federation.dir_poll_now')}</button>
              {#if d.publish_status === 'listed'}
                <button
                  type="button"
                  class="rounded-md border border-accent/40 bg-accent-container/40 px-3 py-1 text-xs text-on-accent-container hover:bg-accent-container/60"
                  onclick={() => openPublish(d)}
                >{t('admin.federation.dir_publish_listed_label')}</button>
              {:else if d.publish_status === 'pending_dns' || d.publish_status === 'pending_register'}
                <button
                  type="button"
                  class="rounded-md border border-warning/40 bg-warning/10 px-3 py-1 text-xs text-warning hover:bg-warning/20"
                  onclick={() => openPublish(d)}
                >{publishStatusLabel(d.publish_status)}</button>
              {:else}
                <button
                  type="button"
                  class="rounded-md border border-border bg-surface px-3 py-1 text-xs hover:bg-state-hover"
                  onclick={() => openPublish(d)}
                >{t('admin.federation.dir_publish_here')}</button>
              {/if}
              <button
                type="button"
                class="rounded-md border border-danger/40 bg-danger/10 px-3 py-1 text-xs text-danger hover:bg-danger/20"
                onclick={() => unsubscribe(d)}
              >{t('admin.federation.dir_unsubscribe')}</button>
            {:else}
              {#if d.publish_status === 'listed'}
                <span
                  data-testid="dir-publish-state"
                  class="rounded-md border border-accent/40 bg-accent-container/40 px-3 py-1 text-center text-xs text-on-accent-container"
                >{t('admin.federation.dir_publish_listed_label')}</span>
              {:else if d.publish_status === 'pending_dns' || d.publish_status === 'pending_register'}
                <span
                  data-testid="dir-publish-state"
                  class="rounded-md border border-warning/40 bg-warning/10 px-3 py-1 text-center text-xs text-warning"
                >{publishStatusLabel(d.publish_status)}</span>
              {/if}
            {/if}
          </div>
        </div>
      </li>
    {/each}
  </ul>
{/if}

{#if selectedID && entries.length > 0}
  <section class="rounded-lg border border-border bg-surface">
    <header class="border-b border-border p-3">
      <h3 class="text-sm font-semibold">{t('admin.federation.dir_entries_title', { count: entries.length })}</h3>
      <p class="text-xs text-fg-muted">{canAdmin
        ? t('admin.federation.dir_entries_help', { button: t('admin.federation.dir_pair_with') })
        : t('admin.federation.dir_entries_help_reader')}</p>
    </header>
    <ul class="divide-y divide-border">
      {#each entries as e (e.id)}
        <li class="flex items-start justify-between gap-3 p-3">
          <div class="min-w-0 flex-1">
            <div class="font-medium">{e.display_name}</div>
            <div class="font-mono text-xs">{e.instance_url}</div>
            {#if e.description}
              <div class="mt-1 text-xs">{e.description}</div>
            {/if}
            <div class="mt-1 flex flex-wrap gap-2 text-[11px] text-fg-muted">
              {#if e.region}
                <span>{e.region}</span>
              {/if}
              {#if e.tags && e.tags.length > 0}
                {#each e.tags as tag}
                  <span class="rounded bg-surface-elevated px-1.5 py-0.5">{tag}</span>
                {/each}
              {/if}
            </div>
            <div class="mt-1 text-[11px] text-fg-muted">
              {t('admin.federation.dir_fingerprint')}: <span class="font-mono">{e.fingerprint}</span> · {t('admin.federation.dir_verified_via')}: {e.verified_via}
            </div>
          </div>
          {#if canAdmin}
            <button
              type="button"
              class="flex-shrink-0 rounded-md bg-accent px-3 py-1.5 text-xs font-medium text-on-accent hover:bg-accent/90"
              onclick={() => pairFromEntry(e)}
            >{t('admin.federation.dir_pair_with')}</button>
          {/if}
        </li>
      {/each}
    </ul>
  </section>
{:else if selectedID}
  <p class="text-sm text-fg-muted">{canAdmin ? t('admin.federation.dir_entries_empty') : t('admin.federation.dir_entries_empty_reader')}</p>
{/if}

<!-- Publish modal (1.22.B-c-bis) -->
{#if publishDir}
  <div
    role="dialog"
    aria-modal="true"
    class="fixed inset-0 z-50 flex items-center justify-center bg-black/50 p-4"
    onclick={(e) => { if (e.target === e.currentTarget) closePublish(); }}
    onkeydown={(e) => { if (e.key === 'Escape') closePublish(); }}
  >
    <div class="max-h-[90vh] w-full max-w-2xl overflow-y-auto rounded-lg border border-border bg-surface p-6 shadow-xl">
      <header class="mb-4 flex items-start justify-between gap-3">
        <div>
          <h3 class="text-lg font-semibold">{t('admin.federation.dir_publish_title', { name: publishDir.operator_name || publishDir.directory_url })}</h3>
          <p class="text-xs text-fg-muted">{publishDir.directory_url}</p>
        </div>
        <button
          type="button"
          class="rounded-md border border-border bg-surface px-2 py-1 text-sm hover:bg-state-hover"
          onclick={closePublish}
        >{t('admin.federation.dir_publish_close')}</button>
      </header>

      {#if publishDir.publish_status === 'listed'}
        <div class="mb-4 rounded border border-accent/40 bg-accent-container/40 px-3 py-2 text-sm text-on-accent-container">
          <strong>{t('admin.federation.dir_publish_listed_banner_label')}</strong>
          {t('admin.federation.dir_publish_listed_banner', { id: publishDir.publish_listing_id || '' })}
        </div>
      {:else if publishDir.publish_status === 'pending_dns'}
        <section class="mb-4 rounded border border-warning/40 bg-warning/10 p-3 text-xs text-warning">
          <p class="mb-2 font-medium">{t('admin.federation.dir_publish_dns_instructions_title')}</p>
          <p class="mb-2">{t('admin.federation.dir_publish_dns_instructions')}</p>
          <dl class="space-y-1 font-mono text-[11px]">
            <div><dt class="inline font-medium">{t('admin.federation.dir_publish_dns_name')}</dt> <dd class="inline">{publishDir.publish_record_name}</dd></div>
            <div><dt class="inline font-medium">{t('admin.federation.dir_publish_dns_value')}</dt> <dd class="inline">{publishDir.publish_record_value}</dd></div>
            {#if publishDir.publish_token_expires_at}
              <div><dt class="inline font-medium">{t('admin.federation.dir_publish_expires')}</dt> <dd class="inline">{new Date(publishDir.publish_token_expires_at).toLocaleString()}</dd></div>
            {/if}
          </dl>
        </section>
      {:else if publishDir.publish_status === 'failed'}
        <p class="mb-4 rounded border border-danger/40 bg-danger/10 px-3 py-2 text-sm text-danger">
          {publishDir.publish_last_error}
        </p>
      {/if}

      <form
        class="space-y-3"
        onsubmit={(e) => { e.preventDefault(); void registerListing(); }}
      >
        <label class="block">
          <span class="text-xs font-medium">{t('admin.federation.dir_publish_display_name')}</span>
          <input
            bind:value={publishDisplayName}
            type="text"
            required
            maxlength="200"
            class="mt-1 block w-full rounded-md border border-border-strong bg-surface px-3 py-2 text-sm"
          />
        </label>
        <label class="block">
          <span class="text-xs font-medium">{t('admin.federation.dir_publish_region')}</span>
          <input
            bind:value={publishRegion}
            type="text"
            maxlength="100"
            placeholder={t('admin.federation.dir_publish_region_placeholder')}
            class="mt-1 block w-full rounded-md border border-border-strong bg-surface px-3 py-2 text-sm"
          />
        </label>
        <label class="block">
          <span class="text-xs font-medium">{t('admin.federation.dir_publish_description')}</span>
          <textarea
            bind:value={publishDescription}
            rows="3"
            maxlength="2000"
            class="mt-1 block w-full rounded-md border border-border-strong bg-surface px-3 py-2 text-sm"
          ></textarea>
        </label>
        <label class="block">
          <span class="text-xs font-medium">{t('admin.federation.dir_publish_tags')}</span>
          <input
            bind:value={publishTagsStr}
            type="text"
            placeholder={t('admin.federation.dir_publish_tags_placeholder')}
            class="mt-1 block w-full rounded-md border border-border-strong bg-surface px-3 py-2 text-sm"
          />
          <span class="mt-1 block text-[11px] text-fg-muted">{t('admin.federation.dir_publish_tags_help')}</span>
        </label>

        {#if publishError}
          <p role="alert" class="rounded border border-danger/40 bg-danger/10 px-3 py-2 text-sm text-danger">{publishError}</p>
        {/if}

        <div class="flex flex-wrap items-center justify-end gap-2">
          {#if publishDir.publish_status === 'not_published' || publishDir.publish_status === 'failed' || !publishDir.publish_status}
            <button
              type="button"
              class="rounded-md bg-accent px-3 py-1.5 text-sm font-medium text-on-accent hover:bg-accent/90 disabled:opacity-50"
              disabled={publishBusy}
              onclick={requestPublishChallenge}
            >{publishBusy ? t('common.loading') : t('admin.federation.dir_publish_request_challenge')}</button>
          {:else if publishDir.publish_status === 'pending_dns'}
            <button
              type="button"
              class="rounded-md border border-border bg-surface px-3 py-1.5 text-sm hover:bg-state-hover disabled:opacity-50"
              disabled={publishBusy}
              onclick={requestPublishChallenge}
            >{t('admin.federation.dir_publish_reissue')}</button>
            <button
              type="submit"
              class="rounded-md bg-accent px-3 py-1.5 text-sm font-medium text-on-accent hover:bg-accent/90 disabled:opacity-50"
              disabled={publishBusy}
            >{publishBusy ? t('common.loading') : t('admin.federation.dir_publish_register_submit')}</button>
          {:else if publishDir.publish_status === 'listed'}
            <button
              type="button"
              class="rounded-md border border-border bg-surface px-3 py-1.5 text-sm hover:bg-state-hover disabled:opacity-50"
              disabled={publishBusy}
              onclick={requestPublishChallenge}
            >{t('admin.federation.dir_publish_re_register')}</button>
          {/if}
        </div>
      </form>
    </div>
  </div>
{/if}
