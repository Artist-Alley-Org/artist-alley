<!-- SPDX-License-Identifier: AGPL-3.0-only -->
<!-- Copyright (C) 2026 Kenneth Blossom -->
<script lang="ts">
  // /account/received/my-likes: the signed-in account's own Likes of assets
  // other studios shared with this instance (#1608, ADR 0108 "Retracting
  // one's own contribution"). It is the author's own list of contributions,
  // not a view of the assets: a Like stays here, and can be withdrawn, after
  // its asset has left the Received list because the share ended or the
  // asset was withdrawn, replaced or is no longer held here.
  //
  // Backed by GET /federation/received-asset-contributions/likes (newest
  // first, a page at a time through next_cursor) and DELETE
  // /federation/received-asset-contributions/likes/{id}, where id is the
  // Like record's own id, never a received asset id. Each item is only that
  // opaque id and when it was recorded (liked_at): no asset, studio,
  // recipient or link is shown, and nothing of the asset is looked up.
  // Neither needs a capability beyond being signed in: an account without
  // posts.like can still withdraw its own Like. The list, its account
  // lifecycle, paging and the withdrawal are OwnContributionList's; a
  // withdrawal is acknowledged as "Like withdrawn", the local result only.
  // Likes of received posts have their own page (/account/received-posts/my-likes).
  import { api } from '$api/client';
  import { site } from '$stores/site.svelte';
  import { t } from '$stores/lang.svelte';
  import OwnContributionList, { type ContributionPage } from '../../received-posts/OwnContributionList.svelte';

  async function loadPage(cursor: string | null): Promise<ContributionPage> {
    const r = cursor
      ? await api.GET('/federation/received-asset-contributions/likes', { params: { query: { cursor } } })
      : await api.GET('/federation/received-asset-contributions/likes');
    return {
      status: r.response?.status,
      items: r.data?.items?.map((l) => ({ id: l.id, at: l.liked_at })),
      next: r.data?.next_cursor ?? null,
      error: (r.error as { error?: string } | undefined)?.error,
    };
  }

  async function withdraw(id: string): Promise<number | undefined> {
    const r = await api.DELETE('/federation/received-asset-contributions/likes/{id}', { params: { path: { id } } });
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
    emptyHint: t('account.received.my_likes_empty_hint'),
  });
</script>

<svelte:head><title>{t('account.received_posts.my_likes_title')} - {site.name}</title></svelte:head>

<p class="mb-4 text-sm">
  <a href="/account/received" class="text-accent hover:underline">{t('account.received.back')}</a>
</p>

<header class="mb-6">
  <h2 class="text-2xl font-semibold">{t('account.received_posts.my_likes_title')}</h2>
  <p class="mt-1 text-sm text-fg-muted">{t('account.received.my_likes_intro')}</p>
</header>

<OwnContributionList {loadPage} {withdraw} {text} item="own-asset-like" list="own-asset-likes" />
