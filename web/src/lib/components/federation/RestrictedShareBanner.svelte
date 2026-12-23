<!-- SPDX-License-Identifier: AGPL-3.0-only -->
<!-- Copyright (C) 2026 Kenneth Blossom -->
<!--
  How restricted and embargoed content is sent to peers (#1583).

  The delivery worker sends content whose tier requires encryption only
  encrypted: to a named recipient whose key this instance holds, on a
  peer that negotiated end-to-end encryption. Anything else is refused
  for that recipient, never sent in plaintext, and nothing resends it
  later on its own. This component states that rule; it does not predict
  what will happen to one share. What happened is the share list's
  per-share delivery (GET /admin/federation/shares, `delivery`).

  Two render modes:
    - mode="page"   at the top of /admin/federation/shares, always shown.
    - mode="grant"  in the grant form, only when the looked-up object is
                    restricted or embargo (`sensitivity`).
-->

<script lang="ts">
  import { t } from '$stores/lang.svelte';

  type Props = {
    mode?: 'page' | 'grant';
    /** restricted | embargo trigger the grant-mode note; others render nothing */
    sensitivity?: string;
  };

  const { mode = 'page', sensitivity = '' }: Props = $props();

  const needsBanner = $derived(
    mode === 'page' ||
      (mode === 'grant' && (sensitivity === 'restricted' || sensitivity === 'embargo'))
  );

  const tierLabel = $derived.by(() => {
    const key = `admin.federation.shares.tier_${sensitivity}`;
    const lit = t(key);
    return lit === key ? sensitivity : lit;
  });
</script>

{#if needsBanner}
  <div
    class="rounded-md border border-border bg-bg-soft px-4 py-3 text-sm text-fg"
    role="note"
    aria-label={t('federation.banner_aria_label')}
    data-testid="restricted-share-note"
  >
    <div class="space-y-1">
      {#if mode === 'page'}
        <p class="font-medium">{t('federation.page_headline')}</p>
        <p class="text-fg-muted">{t('federation.page_body')}</p>
      {:else}
        <p class="font-medium">{t('federation.grant_headline', { sensitivity: tierLabel })}</p>
        <p class="text-fg-muted">{t('federation.grant_body')}</p>
      {/if}
    </div>
  </div>
{/if}
