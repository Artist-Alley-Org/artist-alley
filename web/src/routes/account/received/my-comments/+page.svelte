<!-- SPDX-License-Identifier: AGPL-3.0-only -->
<!-- Copyright (C) 2026 Kenneth Blossom -->
<script lang="ts">
  // /account/received/my-comments: the signed-in account's own top-level
  // comments on assets other studios shared with this instance (#1608, ADR
  // 0108 "Retracting one's own contribution"). It is the author's own list
  // of contributions, not a view of the assets: a comment stays here, and
  // can be retracted, after its asset has left the Received list because the
  // share ended or the asset was withdrawn or replaced. Replying is not
  // offered.
  //
  // Backed by GET /federation/received-asset-contributions/comments (newest
  // first, a page at a time through next_cursor) and DELETE
  // /federation/received-asset-contributions/comments/{id}. Each item is
  // only the comment record's opaque id and when it was recorded
  // (recorded_at): no comment text, asset, studio, recipient or link is
  // shown, and nothing of the asset is looked up. Neither needs a capability
  // beyond being signed in. The list, its account lifecycle, paging and the
  // retraction are OwnContributionList's; a retraction is acknowledged as
  // "Comment retracted", the local result only.
  //
  // Each row also offers its OwnCommentEditor for an asset comment
  // (kind="asset", to an account holding posts.comment or system.admin): it
  // reads the comment's current text when opened and records an edit (GET
  // and PATCH of the same record id on the asset path, never the post path).
  // A comment that can no longer be edited here can still be retracted.
  import { api } from '$api/client';
  import { site } from '$stores/site.svelte';
  import { t } from '$stores/lang.svelte';
  import OwnContributionList, { type ContributionPage } from '../../received-posts/OwnContributionList.svelte';
  import OwnCommentEditor from '../../received-posts/OwnCommentEditor.svelte';

  async function loadPage(cursor: string | null): Promise<ContributionPage> {
    const r = cursor
      ? await api.GET('/federation/received-asset-contributions/comments', { params: { query: { cursor } } })
      : await api.GET('/federation/received-asset-contributions/comments');
    return {
      status: r.response?.status,
      items: r.data?.items?.map((c) => ({ id: c.id, at: c.recorded_at })),
      next: r.data?.next_cursor ?? null,
      error: (r.error as { error?: string } | undefined)?.error,
    };
  }

  async function retract(id: string): Promise<number | undefined> {
    const r = await api.DELETE('/federation/received-asset-contributions/comments/{id}', { params: { path: { id } } });
    return r.response?.status;
  }

  const text = $derived({
    title: t('account.received_posts.my_comments_title'),
    signedOut: t('account.received_posts.my_comments_signed_out'),
    recordedAt: t('account.received_posts.my_comments_commented_at'),
    action: t('account.received_posts.my_comments_retract'),
    acting: t('account.received_posts.my_comments_retracting'),
    done: t('account.received_posts.my_comments_retracted'),
    actionFailed: t('account.received_posts.my_comments_retract_failed'),
    moreFailed: t('account.received_posts.my_comments_more_failed'),
    empty: t('account.received_posts.my_comments_empty'),
    emptyHint: t('account.received.my_comments_empty_hint'),
  });
</script>

<svelte:head><title>{t('account.received_posts.my_comments_title')} - {site.name}</title></svelte:head>

<p class="mb-4 text-sm">
  <a href="/account/received" class="text-accent hover:underline">{t('account.received.back')}</a>
</p>

<header class="mb-6">
  <h2 class="text-2xl font-semibold">{t('account.received_posts.my_comments_title')}</h2>
  <p class="mt-1 text-sm text-fg-muted">{t('account.received.my_comments_intro')}</p>
</header>

{#snippet editor(row: { id: string; viewer: number })}
  <OwnCommentEditor id={row.id} viewer={row.viewer} kind="asset" />
{/snippet}

<OwnContributionList {loadPage} withdraw={retract} {text} item="own-asset-comment" list="own-asset-comments" rowAction={editor} />
