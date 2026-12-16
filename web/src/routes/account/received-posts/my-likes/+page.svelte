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
  // the Like record's opaque id and when it was recorded (liked_at). Neither
  // needs a capability beyond being signed in: an account without
  // posts.like can still withdraw its own Like. The list, its account
  // lifecycle, paging and the withdrawal are OwnContributionList's; a
  // withdrawal is acknowledged as "Like withdrawn", the local result only.
  import { api } from '$api/client';
  import { site } from '$stores/site.svelte';
  import { t } from '$stores/lang.svelte';
  import OwnContributionList, { type ContributionPage } from '../OwnContributionList.svelte';

  async function loadPage(cursor: string | null): Promise<ContributionPage> {
    const r = cursor
      ? await api.GET('/federation/received-post-contributions/likes', { params: { query: { cursor } } })
      : await api.GET('/federation/received-post-contributions/likes');
    return {
      status: r.response?.status,
      items: r.data?.items?.map((l) => ({ id: l.id, at: l.liked_at })),
      next: r.data?.next_cursor ?? null,
      error: (r.error as { error?: string } | undefined)?.error,
    };
  }

  async function withdraw(id: string): Promise<number | undefined> {
    const r = await api.DELETE('/federation/received-post-contributions/likes/{id}', { params: { path: { id } } });
    return r.response?.status;
  }

  const text = $derived({
    title: t('account.received_posts.my_likes_title'),
    signedOut: t('account.received_posts.my_likes_signed_out'),
    recordedAt: t('account.received_posts.my_likes_liked_at'),
    action: t('account.received_posts.unlike_submit'),
    acting: t('account.received_posts.like_sending'),
    done: t('account.received_posts.my_likes_withdrawn'),
    actionFailed: t('account.received_posts.my_likes_withdraw_failed'),
    moreFailed: t('account.received_posts.my_likes_more_failed'),
    empty: t('account.received_posts.my_likes_empty'),
    emptyHint: t('account.received_posts.my_likes_empty_hint'),
  });
</script>

<svelte:head><title>{t('account.received_posts.my_likes_title')} - {site.name}</title></svelte:head>

<p class="mb-4 text-sm">
  <a href="/account/received-posts" class="text-accent hover:underline">{t('account.received_posts.back')}</a>
</p>

<header class="mb-6">
  <h2 class="text-2xl font-semibold">{t('account.received_posts.my_likes_title')}</h2>
  <p class="mt-1 text-sm text-fg-muted">{t('account.received_posts.my_likes_intro')}</p>
</header>

<OwnContributionList {loadPage} {withdraw} {text} item="own-received-like" list="own-received-likes" />
