<!-- SPDX-License-Identifier: AGPL-3.0-only -->
<!-- Copyright (C) 2026 Kenneth Blossom -->
<script lang="ts">
  // /account/received-posts: posts another studio shared with this
  // instance for conversation (#1608).
  //
  // Backed by GET /federation/received-posts, whose rule the server
  // evaluates on every request: a snapshot from an enabled and connected
  // peer, under a share that is still in effect, has not expired and
  // names everyone on this instance or the caller. A revoked or expired
  // share drops the post off this page on the next load.
  //
  // Everything shown is the sending studio's text, rendered as plain
  // text. Each entry links only to its local received id; nothing here
  // links to the sending studio.
  //
  // The list belongs to the signed-in account: a change of account (sign
  // out, or another sign-in in this tab) clears it at once and loads it
  // again, and an answer for an earlier account or an earlier load is
  // dropped.
  import { untrack } from 'svelte';
  import { api } from '$api/client';
  import type { components } from '$api/schema';
  import { auth } from '$stores/auth.svelte';
  import { site } from '$stores/site.svelte';
  import { t } from '$stores/lang.svelte';

  type ReceivedPost = components['schemas']['ReceivedPost'];

  let items = $state<ReceivedPost[]>([]);
  let loading = $state(true);
  let loaded = $state(false);
  let signedOut = $state(false);
  let error = $state<string | null>(null);
  // The newest load's number; an answer for any other is dropped.
  let seq = 0;

  const viewer = $derived(auth.user?.ref ?? null);

  $effect(() => {
    const who = viewer;
    untrack(() => void load(who));
    return () => {
      seq++;
    };
  });

  async function load(who: number | null): Promise<void> {
    const mine = ++seq;
    items = [];
    loaded = false;
    signedOut = false;
    error = null;
    loading = true;
    if (who === null) {
      signedOut = true;
      loading = false;
      return;
    }
    try {
      const r = await api.GET('/federation/received-posts');
      if (mine !== seq) return;
      if (r.response?.status === 401) {
        signedOut = true;
        return;
      }
      if (r.error || !r.data) {
        error = (r.error as { error?: string } | undefined)?.error ?? t('common.failed_to_load');
        return;
      }
      items = (r.data.items ?? []) as ReceivedPost[];
    } catch (e) {
      if (mine !== seq) return;
      error = e instanceof Error ? e.message : t('common.failed_to_load');
    } finally {
      if (mine === seq) {
        loading = false;
        loaded = true;
      }
    }
  }

  const showEmpty = $derived(loaded && !signedOut && !error && items.length === 0);
</script>

<svelte:head><title>{t('account.received_posts.title')} - {site.name}</title></svelte:head>

<header class="mb-6">
  <div class="flex flex-wrap items-baseline justify-between gap-x-6 gap-y-2">
    <h2 class="text-2xl font-semibold">{t('account.received_posts.title')}</h2>
    <!-- The caller's own Likes and comments of received posts, withdrawable even after a post is gone from this list. -->
    <div class="flex flex-wrap gap-2">
      <a
        href="/account/received-posts/my-likes"
        class="rounded-md border border-border bg-surface px-3 py-1.5 text-sm hover:bg-state-hover"
        data-testid="received-posts-my-likes-link"
      >
        {t('account.received_posts.my_likes_link')}
      </a>
      <a
        href="/account/received-posts/my-comments"
        class="rounded-md border border-border bg-surface px-3 py-1.5 text-sm hover:bg-state-hover"
        data-testid="received-posts-my-comments-link"
      >
        {t('account.received_posts.my_comments_link')}
      </a>
    </div>
  </div>
  <p class="mt-1 text-sm text-fg-muted">{t('account.received_posts.intro')}</p>
</header>

{#if loading}
  <p class="text-sm text-fg-muted" data-testid="received-posts-loading">{t('common.loading')}</p>
{:else if signedOut}
  <p class="rounded border border-border px-3 py-2 text-sm text-fg-muted" data-testid="received-posts-signed-out">
    {t('account.received_posts.signed_out')}
  </p>
{:else if error}
  <p role="alert" class="rounded border border-danger/40 bg-danger/10 px-3 py-2 text-sm text-danger" data-testid="received-posts-error">
    {error}
  </p>
{:else if showEmpty}
  <div class="rounded-xl border border-dashed border-border p-12 text-center" data-testid="received-posts-empty">
    <p class="font-medium text-fg">{t('account.received_posts.empty')}</p>
    <p class="mt-1 text-sm text-fg-muted">{t('account.received_posts.empty_hint')}</p>
  </div>
{:else}
  <ul class="divide-y divide-border rounded-xl border border-border" data-testid="received-posts-list">
    {#each items as item (item.id)}
      <li>
        <a
          href={`/account/received-posts/${encodeURIComponent(item.id)}`}
          class="flex flex-wrap items-baseline justify-between gap-x-6 gap-y-1 px-4 py-3 hover:bg-state-hover"
          data-testid="received-post-item"
        >
          <span class="min-w-0">
            <span class="block truncate font-medium text-fg">{item.title || t('account.received_posts.untitled')}</span>
            <span class="block break-all text-xs text-fg-muted">
              {t('account.received_posts.from')} {item.author_actor_uri}
            </span>
          </span>
          <span class="text-xs text-fg-muted">
            {t('account.received_posts.published')}
            {new Date(item.published_at).toLocaleString()}
          </span>
        </a>
      </li>
    {/each}
  </ul>
{/if}
