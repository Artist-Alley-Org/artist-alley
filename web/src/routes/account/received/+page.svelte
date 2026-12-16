<!-- SPDX-License-Identifier: AGPL-3.0-only -->
<!-- Copyright (C) 2026 Kenneth Blossom -->
<script lang="ts">
  // /account/received: assets another studio shared with this instance
  // (#1574).
  //
  // Backed by GET /federation/received-assets, whose rule the server
  // evaluates on every request: a complete record, of public tier, from an
  // enabled and connected peer, under a live inbound grant from that peer
  // that names no recipient or names the caller. A revoked or expired
  // share drops the record off this page on the next load.
  //
  // Like /account/shared, this is the ONLY place these appear: received
  // records are not local assets and never reach browse or search. File
  // names and types here are the sender's claims unless labelled detected.
  //
  // Search (#1575): `q` in the URL narrows the same list on the server (the
  // first original's file name or the current title the detail shows). The
  // committed URL is the only source of the query: submitting or Clear
  // navigates, and results load only once that navigation has committed
  // (afterNavigate), so a cancelled or failed navigation leaves the results
  // that belong to the address still shown. Back and forward and a shared
  // link load their query the same way. Other parameters and the fragment
  // are kept as they are. An absent `q` is the full list; a `q` present in
  // the URL is sent as it stands, even empty, and the server answers for
  // it. A committed change of query drops the previous results and cursor
  // at once, "load more" keeps the committed query, and an answer for an
  // older request never replaces or extends a newer one. The length limit
  // is the server's (200 characters after trimming), so the box sets none.
  import { afterNavigate, goto } from '$app/navigation';
  import { page } from '$app/state';
  import { site } from '$stores/site.svelte';
  import { api } from '$api/client';
  import { t } from '$stores/lang.svelte';
  import { formatBytes, type ReceivedAsset } from '$lib/received/received';

  const PAGE = 50;

  let items = $state<ReceivedAsset[]>([]);
  let nextCursor = $state<string | null>(null);
  let loading = $state(true);
  let loadingMore = $state(false);
  let loaded = $state(false);
  let error = $state<string | null>(null);
  // The committed URL's `q` the shown results are for (null when the URL
  // has none), and the text in the box.
  let activeQ = $state<string | null>(null);
  let draft = $state('');
  let started = false;
  // Every request carries the sequence number current when it was made;
  // an answer for an older one is dropped.
  let seq = 0;

  /** The committed URL's `q`: null when absent, otherwise as it stands. */
  function committedQ(): string | null {
    return page.url.searchParams.has('q') ? page.url.searchParams.get('q') : null;
  }

  afterNavigate(() => {
    const q = committedQ();
    if (!started || q !== activeQ) start(q);
  });

  /** Show the committed q's first page, dropping whatever was shown before. */
  function start(q: string | null): void {
    started = true;
    activeQ = q;
    draft = q ?? '';
    seq++;
    items = [];
    nextCursor = null;
    error = null;
    loaded = false;
    loadingMore = false;
    void load(q, null, seq);
  }

  async function load(q: string | null, cursor: string | null, mine: number): Promise<void> {
    if (cursor) loadingMore = true;
    else loading = true;
    error = null;
    try {
      const query: Record<string, string | number> = { limit: PAGE };
      if (cursor) query.cursor = cursor;
      if (q !== null) query.q = q;
      const r = await api.GET('/federation/received-assets', {
        params: { query: query as never },
      });
      if (mine !== seq) return;
      if (r.error || !r.data) {
        error = (r.error as { error?: string } | undefined)?.error ?? t('common.failed_to_load');
        return;
      }
      const got = (r.data.items ?? []) as ReceivedAsset[];
      items = cursor ? [...items, ...got] : got;
      nextCursor = (r.data.next_cursor as string | null | undefined) ?? null;
    } catch (e) {
      if (mine !== seq) return;
      error = e instanceof Error ? e.message : t('common.failed_to_load');
    } finally {
      if (mine === seq) {
        loading = false;
        loadingMore = false;
        loaded = true;
      }
    }
  }

  /**
   * The committed address with `q` set (or removed for null). Every other
   * parameter is kept byte for byte and in place, and so is the fragment.
   */
  function addressWith(q: string | null): string {
    const url = page.url;
    const kept: string[] = [];
    let placed = false;
    for (const part of url.search.slice(1).split('&')) {
      if (!part) continue;
      if (!new URLSearchParams(part).has('q')) {
        kept.push(part);
      } else if (q !== null && !placed) {
        kept.push(`q=${encodeURIComponent(q)}`);
        placed = true;
      }
    }
    if (q !== null && !placed) kept.push(`q=${encodeURIComponent(q)}`);
    return `${url.pathname}${kept.length ? `?${kept.join('&')}` : ''}${url.hash}`;
  }

  /**
   * Navigate to the trimmed text as q, or to the full list for a blank one.
   * Nothing is loaded here: afterNavigate loads once the address commits.
   */
  function search(text: string): void {
    const next = text.trim() || null;
    if (next === committedQ()) return;
    // A cancelled or failed navigation commits nothing, so the shown
    // results still belong to the address in the bar.
    goto(addressWith(next), { reset: false }).catch(() => {});
  }

  function onSubmit(e: SubmitEvent): void {
    e.preventDefault();
    search(draft);
  }

  const showEmpty = $derived(loaded && items.length === 0 && !error);
</script>

<svelte:head><title>{t('account.received.title')} — {site.name}</title></svelte:head>

<header class="mb-6">
  <div class="flex flex-wrap items-baseline justify-between gap-x-6 gap-y-2">
    <h2 class="text-2xl font-semibold">{t('account.received.title')}</h2>
    <!-- The caller's own likes, comments and annotations on received assets, each withdrawable even after an asset is gone from this list. -->
    <div class="flex flex-wrap gap-2">
      <a
        href="/account/received/my-likes"
        class="rounded-md border border-border bg-surface px-3 py-1.5 text-sm hover:bg-state-hover"
        data-testid="received-my-likes-link"
      >
        {t('account.received_posts.my_likes_link')}
      </a>
      <a
        href="/account/received/my-comments"
        class="rounded-md border border-border bg-surface px-3 py-1.5 text-sm hover:bg-state-hover"
        data-testid="received-my-comments-link"
      >
        {t('account.received_posts.my_comments_link')}
      </a>
      <a
        href="/account/received/my-annotations"
        class="rounded-md border border-border bg-surface px-3 py-1.5 text-sm hover:bg-state-hover"
        data-testid="received-my-annotations-link"
      >
        {t('account.received.my_annotations_link')}
      </a>
    </div>
  </div>
  <p class="mt-1 text-sm text-fg-muted">{t('account.received.intro')}</p>
  <!-- What can be done with shared items here (#1608): likes, comments and withdrawals; replies on posts only; other kinds unsupported. -->
  <p class="mt-1 text-sm text-fg-muted" data-testid="received-support-note">{t('account.received.support_note')}</p>
</header>

<form role="search" class="mb-4 flex flex-wrap items-center gap-2" onsubmit={onSubmit} data-testid="received-search">
  <label for="received-search-q" class="sr-only">{t('account.received.search_label')}</label>
  <input
    id="received-search-q"
    type="search"
    class="min-w-0 flex-1 rounded-md border border-border bg-surface px-3 py-2 text-sm"
    placeholder={t('account.received.search_placeholder')}
    bind:value={draft}
    data-testid="received-search-input"
  />
  <button type="submit" class="rounded-md border border-border bg-surface px-4 py-2 text-sm hover:bg-state-hover">
    {t('account.received.search_submit')}
  </button>
  {#if activeQ !== null}
    <button
      type="button"
      class="rounded-md px-3 py-2 text-sm text-fg-muted hover:bg-state-hover"
      onclick={() => search('')}
      data-testid="received-search-clear"
    >
      {t('account.received.search_clear')}
    </button>
  {/if}
</form>

{#if loading}
  <p class="text-sm text-fg-muted">{t('common.loading')}</p>
{:else if error}
  <p role="alert" class="rounded border border-danger/40 bg-danger/10 px-3 py-2 text-sm text-danger">
    {error}
  </p>
{:else if showEmpty && activeQ !== null}
  <div class="rounded-xl border border-dashed border-border p-12 text-center" data-testid="received-search-empty">
    <p class="font-medium text-fg">{t('account.received.search_empty', { q: activeQ })}</p>
    <p class="mt-1 text-sm text-fg-muted">{t('account.received.search_hint')}</p>
  </div>
{:else if showEmpty}
  <div class="rounded-xl border border-dashed border-border p-12 text-center" data-testid="received-empty">
    <p class="font-medium text-fg">{t('account.received.empty')}</p>
    <p class="mt-1 text-sm text-fg-muted">{t('account.received.empty_hint')}</p>
  </div>
{:else}
  <ul class="divide-y divide-border rounded-xl border border-border" data-testid="received-list">
    {#each items as item (item.id)}
      <li>
        <a
          href={`/account/received/${item.id}`}
          class="flex flex-wrap items-baseline justify-between gap-x-6 gap-y-1 px-4 py-3 hover:bg-state-hover"
          data-testid="received-item"
        >
          <span class="min-w-0">
            <span class="block truncate font-medium text-fg">
              {item.original.declared_original_filename ?? item.original.sha256.slice(0, 12)}
            </span>
            <span class="block text-xs text-fg-muted">
              {t('account.received.from')} {item.peer_name ?? item.peer_url}
            </span>
          </span>
          <span class="text-xs text-fg-muted">
            {item.original.detected_media_type ?? item.original.declared_media_type}
            · {formatBytes(item.original.size_bytes)}
            · {t('account.received.received_at')}
            {new Date(item.completed_at).toLocaleString()}
          </span>
        </a>
      </li>
    {/each}
  </ul>

  {#if nextCursor}
    <div class="mt-4 flex justify-center">
      <button
        type="button"
        class="rounded-md border border-border bg-surface px-4 py-2 text-sm hover:bg-state-hover disabled:opacity-50"
        onclick={() => void load(activeQ, nextCursor, seq)}
        disabled={loadingMore}
      >
        {loadingMore ? t('common.loading') : t('account.received.load_more')}
      </button>
    </div>
  {/if}
{/if}
