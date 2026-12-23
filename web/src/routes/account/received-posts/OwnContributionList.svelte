<!-- SPDX-License-Identifier: AGPL-3.0-only -->
<!-- Copyright (C) 2026 Kenneth Blossom -->
<script lang="ts" module>
  /** One page of an own contribution list, as the page's typed request answered it. */
  export type ContributionPage = {
    status: number | undefined;
    /** Each item's opaque record id (a row handle, never shown) and when it was recorded. */
    items?: { id: string; at: string }[];
    next?: string | null;
    error?: string;
  };

  /** The texts a page shows its list with, already translated by the page (its own t() calls). */
  export type ContributionText = {
    title: string;
    signedOut: string;
    recordedAt: string;
    action: string;
    acting: string;
    done: string;
    actionFailed: string;
    moreFailed: string;
    empty: string;
    emptyHint: string;
  };
</script>

<script lang="ts">
  // The signed-in account's own list of contributions to posts other studios
  // shared with this instance (#1608, ADR 0108 "Retracting one's own
  // contribution"), as My likes and My comments show it: the author's own
  // list, not a view of the posts. A contribution stays here, and can be
  // withdrawn, after its post has left the Received posts list because the
  // share ended or the snapshot is gone.
  //
  // The page passes its typed requests: loadPage (the first page with no
  // cursor, then next_cursor), and withdraw (the DELETE of one record id),
  // which answers its HTTP status. Each item is only its opaque record id,
  // used as the row's handle and never shown, and when it was recorded, so
  // nothing of the post, its studio, its author or the activity is shown.
  // Neither needs a capability beyond being signed in.
  //
  // A withdrawal is acknowledged, and its row removed, only after the 204.
  // The acknowledgement is the local result only: the same empty 204 also
  // answers a record already withdrawn or absent, so it promises no send to
  // the other studio. One withdrawal at a time, so a row is never withdrawn
  // twice. A failed withdrawal keeps the row and says so next to it; a
  // failed further page keeps the rows already shown. A 401 shows the
  // signed-out view.
  //
  // The list belongs to the signed-in account: a change of account (sign
  // out, or another sign-in in this tab) clears it at once and loads it
  // again. An action is sent only for the account the list was loaded for,
  // compared with the CURRENT account when it starts, and an answer for an
  // earlier account or an earlier load (a page or a withdrawal) is dropped.
  import { untrack, type Snippet } from 'svelte';
  import { auth } from '$stores/auth.svelte';
  import { t } from '$stores/lang.svelte';

  let {
    loadPage,
    withdraw: send,
    text,
    item: itemId,
    list: listId,
    rowAction,
  }: {
    loadPage: (cursor: string | null) => Promise<ContributionPage>;
    withdraw: (id: string) => Promise<number | undefined>;
    text: ContributionText;
    /** The test-id prefix of a row (and its parts). */
    item: string;
    /** The test-id prefix of the list and its states. */
    list: string;
    /**
     * An optional action of the page's own under each row (My comments'
     * editor): given the row's record id and the account the list was
     * loaded for, which it checks again before anything it sends.
     */
    rowAction?: Snippet<[{ id: string; viewer: number }]>;
  } = $props();

  let items = $state<{ id: string; at: string }[]>([]);
  let nextCursor = $state<string | null>(null);
  let loading = $state(true);
  let loaded = $state(false);
  let signedOut = $state(false);
  let error = $state<string | null>(null);
  let moreLoading = $state(false);
  let moreError = $state<string | null>(null);
  // The id of the record being withdrawn; one at a time.
  let withdrawing = $state<string | null>(null);
  // The last withdrawal that failed, shown next to its row.
  let rowError = $state<{ id: string; message: string } | null>(null);
  // Set by the last withdrawal's 204.
  let withdrawn = $state(false);
  // Set synchronously when an action starts, so a second one in the same
  // tick cannot start another request.
  let moreInFlight = false;
  let withdrawInFlight = false;
  // The account the shown list was loaded for (reactive: a row's action is
  // rendered with it).
  let loadedViewer = $state<number | null>(null);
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
      const r = await loadPage(null);
      if (mine !== seq || who !== currentViewer()) return;
      if (r.status === 401) {
        signOutView();
        return;
      }
      if (r.status !== 200 || !r.items) {
        error = r.error ?? t('common.failed_to_load');
        return;
      }
      loadedViewer = who;
      items = r.items;
      nextCursor = r.next ?? null;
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
      const r = await loadPage(cursor);
      if (!isCurrent(mine, who)) return;
      if (r.status === 401) {
        signOutView();
        return;
      }
      if (r.status !== 200 || !r.items) {
        moreError = text.moreFailed;
        return;
      }
      const shown = new Set(items.map((c) => c.id));
      items = [...items, ...r.items.filter((c) => !shown.has(c.id))];
      nextCursor = r.next ?? null;
    } catch {
      if (!isCurrent(mine, who)) return;
      moreError = text.moreFailed;
    } finally {
      if (mine === seq) {
        moreInFlight = false;
        moreLoading = false;
      }
    }
  }

  /** Withdraw the caller's own record `id`; its row goes only after the 204. */
  async function withdraw(id: string): Promise<void> {
    if (withdrawInFlight) return;
    const who = currentViewer();
    // Only a row of the list shown, as loaded for this account.
    if (who === null || loadedViewer !== who || !items.some((c) => c.id === id)) return;
    withdrawInFlight = true;
    withdrawing = id;
    rowError = null;
    withdrawn = false;
    const mine = seq;
    try {
      const status = await send(id);
      if (!isCurrent(mine, who)) return;
      if (status === 204) {
        items = items.filter((c) => c.id !== id);
        withdrawn = true;
        return;
      }
      if (status === 401) {
        signOutView();
        return;
      }
      rowError = { id, message: text.actionFailed };
    } catch {
      if (!isCurrent(mine, who)) return;
      rowError = { id, message: text.actionFailed };
    } finally {
      if (mine === seq) {
        withdrawInFlight = false;
        withdrawing = null;
      }
    }
  }

  const showEmpty = $derived(loaded && !signedOut && !error && items.length === 0 && nextCursor === null);
</script>

{#if loading}
  <p class="text-sm text-fg-muted" data-testid={`${listId}-loading`}>{t('common.loading')}</p>
{:else if signedOut}
  <p class="rounded border border-border px-3 py-2 text-sm text-fg-muted" data-testid={`${listId}-signed-out`}>
    {text.signedOut}
  </p>
{:else if error}
  <div class="flex flex-wrap items-center gap-3">
    <p role="alert" class="rounded border border-danger/40 bg-danger/10 px-3 py-2 text-sm text-danger" data-testid={`${listId}-error`}>
      {error}
    </p>
    <button
      type="button"
      class="rounded-md border border-border bg-surface px-3 py-1.5 text-sm hover:bg-state-hover"
      onclick={retry}
      data-testid={`${listId}-retry`}
    >
      {t('account.received_posts.like_retry')}
    </button>
  </div>
{:else}
  {#if withdrawn}
    <p role="status" class="mb-4 rounded border border-border px-3 py-2 text-sm" data-testid={`${itemId}-withdrawn`}>
      {text.done}
    </p>
  {/if}
  {#if showEmpty}
    <div class="rounded-xl border border-dashed border-border p-12 text-center" data-testid={`${listId}-empty`}>
      <p class="font-medium text-fg">{text.empty}</p>
      <p class="mt-1 text-sm text-fg-muted">{text.emptyHint}</p>
    </div>
  {:else}
    {#if items.length > 0}
      <ul
        class="divide-y divide-border rounded-xl border border-border"
        aria-label={text.title}
        aria-busy={withdrawing !== null}
        data-testid={`${listId}-list`}
      >
        {#each items as entry (entry.id)}
          <li class="px-4 py-3" data-testid={itemId} data-id={entry.id}>
            <div class="flex flex-wrap items-center justify-between gap-x-6 gap-y-2">
              <span class="text-sm text-fg" id={`${itemId}-${entry.id}-time`}>
                {text.recordedAt}
                <time datetime={entry.at} data-testid={`${itemId}-time`}>{new Date(entry.at).toLocaleString()}</time>
              </span>
              <button
                type="button"
                class="rounded-md border border-border bg-surface px-3 py-1.5 text-sm hover:bg-state-hover disabled:opacity-50"
                disabled={withdrawing !== null}
                aria-busy={withdrawing === entry.id}
                aria-describedby={`${itemId}-${entry.id}-time`}
                onclick={() => withdraw(entry.id)}
                data-testid={`${itemId}-withdraw`}
              >
                {withdrawing === entry.id ? text.acting : text.action}
              </button>
            </div>
            {#if rowAction && loadedViewer !== null}
              {@render rowAction({ id: entry.id, viewer: loadedViewer })}
            {/if}
            {#if rowError && rowError.id === entry.id}
              <p role="alert" class="mt-2 rounded border border-danger/40 bg-danger/10 px-3 py-2 text-sm text-danger" data-testid={`${itemId}-error`}>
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
          data-testid={`${listId}-more`}
        >
          {moreLoading ? t('common.loading') : t('common.load_more')}
        </button>
        {#if moreError}
          <p role="alert" class="text-sm text-danger" data-testid={`${listId}-more-error`}>{moreError}</p>
        {/if}
      </div>
    {/if}
  {/if}
{/if}
