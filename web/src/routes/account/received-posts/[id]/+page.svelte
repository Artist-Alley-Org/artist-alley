<!-- SPDX-License-Identifier: AGPL-3.0-only -->
<!-- Copyright (C) 2026 Kenneth Blossom -->
<script lang="ts">
  // /account/received-posts/[id]: one post another studio shared with
  // this instance for conversation (#1608). The post, the conversation
  // the caller may read and the comment form are ReceivedPostView's. It
  // is handed the route's id reactively: a client navigation to another
  // received post reuses this page, and the view clears the previous
  // post, its conversation and any comment in progress, then loads the
  // new one.
  import { page } from '$app/state';
  import { site } from '$stores/site.svelte';
  import { t } from '$stores/lang.svelte';
  import ReceivedPostView from '../ReceivedPostView.svelte';
</script>

<svelte:head><title>{t('account.received_posts.title')} - {site.name}</title></svelte:head>

<p class="mb-4 text-sm">
  <a href="/account/received-posts" class="text-accent hover:underline">{t('account.received_posts.back')}</a>
</p>

<ReceivedPostView id={page.params.id ?? ''} />
