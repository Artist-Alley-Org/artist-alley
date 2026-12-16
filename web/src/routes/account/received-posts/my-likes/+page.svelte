<!-- SPDX-License-Identifier: AGPL-3.0-only -->
<!-- Copyright (C) 2026 Kenneth Blossom -->
<script lang="ts">
  // /account/received-posts/my-likes: the signed-in account's own Likes of
  // posts other studios shared with this instance (#1608, ADR 0108
  // "Retracting one's own contribution"). It is the author's own list of
  // contributions, not a view of the posts: a Like stays here, and can be
  // withdrawn, after its post has left the Received posts list because the
  // share ended or the snapshot is gone.
  //
  // Backed by GET /federation/received-post-contributions/likes (newest
  // first, a page at a time through next_cursor) and DELETE
  // /federation/received-post-contributions/likes/{id}. Each item is only
  // the Like record's opaque id and when it was recorded, so nothing of the
  // post, its studio, its author or the Like's activity is shown. Neither
  // needs a capability beyond being signed in: an account without
  // posts.like can still withdraw its own Like.
  //
  // A withdrawal is acknowledged ("Like withdrawn"), and its row removed,
  // only after the 204. The acknowledgement is the local result only: the
  // same empty 204 also answers a Like already withdrawn or absent, so it
  // promises no send to the other studio. One withdrawal at a time, so a
  // row is never withdrawn twice. A
  // failed withdrawal keeps the row and says so next to it; a failed
  // further page keeps the rows already shown. A 401 shows the signed-out
  // view.
  //
  // The list belongs to the signed-in account: a change of account (sign
  // out, or another sign-in in this tab) clears it at once and loads it
  // again. An action is sent only for the account the list was loaded for,
  // compared with the CURRENT account when it starts, and an answer for an
  // earlier account or an earlier load (a page or a withdrawal) is dropped.
  import { untrack } from 'svelte';
  import { api } from '$api/client';
  import type { components } from '$api/schema';
  import { auth } from '$stores/auth.svelte';
  import { site } from '$stores/site.svelte';
  import { t } from '$stores/lang.svelte';

  type OwnLike = components['schemas']['OwnReceivedPostLike'];

  let items = $state<OwnLike[]>([]);
  let nextCursor = $state<string | null>(null);
  let loading = $state(true);
  let loaded = $state(false);
  let signedOut = $state(false);
  let error = $state<string | null>(null);
  let moreLoading = $state(false);
  let moreError = $state<string | null>(null);
  // The id of the Like being withdrawn; one at a time.
  let withdrawing = $state<string | null>(null);
  // The last withdrawal that failed, shown next to its row.
  let rowError = $state<{ id: string; message: string } | null>(null);
  // Set by the last withdrawal's 204.
  let withdrawn = $state(false);
  // Set synchronously when an action starts, so a second one in the same
  // tick cannot start another request.
  let moreInFlight = false;
  let withdrawInFlight = false;
  // The account the shown list was loaded for.
  let loadedViewer: number | null = null;
  // The current view's number: bumped by every (re)load, every change of
  // account and a sign-out; an answer for any other is dropped.
  let seq = 0;

  function currentViewer(): number | null {
    return auth.user?.ref ?? null;
  }

  /** Whether an answer for view `mine` and account `who` may still write. */
  function isCurrent(mine: number, who: number | null): boolean {
    return mine === seq && who === currentViewer() && loadedViewer === who;
  }

  const viewer = $derived(auth.user?.ref ?? null);

  $effect(() => {
    const who = viewer;
    untrack(() => void load(who));
    return () => {
      seq++;
    };
  });

  /** Keep nothing of the list, its pages or an action. */
  function clear(): void {
    items = [];
    nextCursor = null;
    loaded = false;
    signedOut = false;
    error = null;
    moreLoading = false;
    moreError = null;
    withdrawing = null;
    rowError = null;
    withdrawn = false;
    moreInFlight = false;
    withdrawInFlight = false;
    loadedViewer = null;
  }

  /** The signed-out view: nothing of the list is kept, and any answer still on its way is dropped. */
  function signOutView(): void {
    seq++;
    clear();
    signedOut = true;
    loading = false;
    loaded = true;
  }

  async function load(who: number | null): Promise<void> {
    const mine = ++seq;
    clear();
    loading = true;
    if (who === null) {
      signedOut = true;
      loading = false;
      return;
    }
    try {
      const r = await api.GET('/federation/received-post-contributions/likes');
      if (mine !== seq || who !== currentViewer()) return;
      if (r.response?.status === 401) {
        signOutView();
        return;
      }
      if (r.error || !r.data) {
        error = (r.error as { error?: string } | undefined)?.error ?? t('common.failed_to_load');
        return;
      }
      items = r.data.items ?? [];
      nextCursor = r.data.next_cursor ?? null;
      loadedViewer = who;
    } catch (e) {
      if (mine !== seq || who !== currentViewer()) return;
      error = e instanceof Error ? e.message : t('common.failed_to_load');
    } finally {
      // An answer for an account no longer signed in leaves the view
      // loading: the change of account loads it again at once.
      if (mine === seq && who === currentViewer()) {
        loading = false;
        loaded = true;
      }
    }
  }

  function retry(): void {
    void load(currentViewer());
  }

  /** The next page, after the rows shown; the rows shown are kept whatever the answer. */
  async function more(): Promise<void> {
    if (moreInFlight) return;
    const who = currentViewer();
    const cursor = nextCursor;
    // Only for the list shown, as loaded for this account.
    if (who === null || loadedViewer !== who || !cursor) return;
    moreInFlight = true;
    moreLoading = true;
    moreError = null;
    const mine = seq;
    try {
      const r = await api.GET('/federation/received-post-contributions/likes', { params: { query: { cursor } } });
      if (!isCurrent(mine, who)) return;
      if (r.response?.status === 401) {
        signOutView();
        return;
      }
      if (r.error || !r.data) {
        moreError = t('account.received_posts.my_likes_more_failed');
        return;
      }
      const shown = new Set(items.map((l) => l.id));
      items = [...items, ...(r.data.items ?? []).filter((l) => !shown.has(l.id))];
      nextCursor = r.data.next_cursor ?? null;
    } catch {
      if (!isCurrent(mine, who)) return;
      moreError = t('account.received_posts.my_likes_more_failed');
    } finally {
      if (mine === seq) {
        moreInFlight = false;
        moreLoading = false;
      }
    }
  }

  /** Withdraw the caller's own Like `id`; its row goes only after the 204. */
  async function withdraw(id: string): Promise<void> {
    if (withdrawInFlight) return;
    const who = currentViewer();
    // Only a row of the list shown, as loaded for this account.
    if (who === null || loadedViewer !== who || !items.some((l) => l.id === id)) return;
    withdrawInFlight = true;
    withdrawing = id;
    rowError = null;
    withdrawn = false;
    const mine = seq;
    try {
      const r = await api.DELETE('/federation/received-post-contributions/likes/{id}', { params: { path: { id } } });
      if (!isCurrent(mine, who)) return;
      const status = r.response?.status;
      if (status === 204) {
        items = items.filter((l) => l.id !== id);
        withdrawn = true;
        return;
      }
      if (status === 401) {
        signOutView();
        return;
      }
      rowError = { id, message: t('account.received_posts.my_likes_withdraw_failed') };
    } catch {
      if (!isCurrent(mine, who)) return;
      rowError = { id, message: t('account.received_posts.my_likes_withdraw_failed') };
    } finally {
      if (mine === seq) {
        withdrawInFlight = false;
        withdrawing = null;
      }
    }
  }

  const showEmpty = $derived(loaded && !signedOut && !error && items.length === 0 && nextCursor === null);
</script>

<svelte:head><title>{t('account.received_posts.my_likes_title')} - {site.name}</title></svelte:head>

<p class="mb-4 text-sm">
  <a href="/account/received-posts" class="text-accent hover:underline">{t('account.received_posts.back')}</a>
</p>

<header class="mb-6">
  <h2 class="text-2xl font-semibold">{t('account.received_posts.my_likes_title')}</h2>
  <p class="mt-1 text-sm text-fg-muted">{t('account.received_posts.my_likes_intro')}</p>
</header>

{#if loading}
  <p class="text-sm text-fg-muted" data-testid="own-received-likes-loading">{t('common.loading')}</p>
{:else if signedOut}
  <p class="rounded border border-border px-3 py-2 text-sm text-fg-muted" data-testid="own-received-likes-signed-out">
    {t('account.received_posts.my_likes_signed_out')}
  </p>
{:else if error}
  <div class="flex flex-wrap items-center gap-3">
    <p role="alert" class="rounded border border-danger/40 bg-danger/10 px-3 py-2 text-sm text-danger" data-testid="own-received-likes-error">
      {error}
    </p>
    <button
      type="button"
      class="rounded-md border border-border bg-surface px-3 py-1.5 text-sm hover:bg-state-hover"
      onclick={retry}
      data-testid="own-received-likes-retry"
    >
      {t('account.received_posts.like_retry')}
    </button>
  </div>
{:else}
  {#if withdrawn}
    <p role="status" class="mb-4 rounded border border-border px-3 py-2 text-sm" data-testid="own-received-like-withdrawn">
      {t('account.received_posts.my_likes_withdrawn')}
    </p>
  {/if}
  {#if showEmpty}
    <div class="rounded-xl border border-dashed border-border p-12 text-center" data-testid="own-received-likes-empty">
      <p class="font-medium text-fg">{t('account.received_posts.my_likes_empty')}</p>
      <p class="mt-1 text-sm text-fg-muted">{t('account.received_posts.my_likes_empty_hint')}</p>
    </div>
  {:else}
    {#if items.length > 0}
      <ul
        class="divide-y divide-border rounded-xl border border-border"
        aria-label={t('account.received_posts.my_likes_title')}
        aria-busy={withdrawing !== null}
        data-testid="own-received-likes-list"
      >
        {#each items as item (item.id)}
          <li class="px-4 py-3" data-testid="own-received-like" data-id={item.id}>
            <div class="flex flex-wrap items-center justify-between gap-x-6 gap-y-2">
              <span class="text-sm text-fg" id={`own-received-like-${item.id}-time`}>
                {t('account.received_posts.my_likes_liked_at')}
                <time datetime={item.liked_at} data-testid="own-received-like-time">{new Date(item.liked_at).toLocaleString()}</time>
              </span>
              <button
                type="button"
                class="rounded-md border border-border bg-surface px-3 py-1.5 text-sm hover:bg-state-hover disabled:opacity-50"
                disabled={withdrawing !== null}
                aria-busy={withdrawing === item.id}
                aria-describedby={`own-received-like-${item.id}-time`}
                onclick={() => withdraw(item.id)}
                data-testid="own-received-like-withdraw"
              >
                {withdrawing === item.id ? t('account.received_posts.like_sending') : t('account.received_posts.unlike_submit')}
              </button>
            </div>
            {#if rowError && rowError.id === item.id}
              <p role="alert" class="mt-2 rounded border border-danger/40 bg-danger/10 px-3 py-2 text-sm text-danger" data-testid="own-received-like-error">
                {rowError.message}
              </p>
            {/if}
          </li>
        {/each}
      </ul>
    {/if}
    {#if nextCursor !== null}
      <div class="mt-4 flex flex-wrap items-center gap-3">
        <button
          type="button"
          class="rounded-md border border-border bg-surface px-3 py-1.5 text-sm hover:bg-state-hover disabled:opacity-50"
          disabled={moreLoading}
          aria-busy={moreLoading}
          onclick={more}
          data-testid="own-received-likes-more"
        >
          {moreLoading ? t('common.loading') : t('common.load_more')}
        </button>
        {#if moreError}
          <p role="alert" class="text-sm text-danger" data-testid="own-received-likes-more-error">{moreError}</p>
        {/if}
      </div>
    {/if}
  {/if}
{/if}
