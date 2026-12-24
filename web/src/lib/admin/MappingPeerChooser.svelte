<!-- SPDX-License-Identifier: AGPL-3.0-only -->
<!-- Copyright (C) 2026 Kenneth Blossom -->
<script lang="ts">
  // Choose the peer a field mapping is for (#1776, ADR 0110 §1). The peer is
  // always the operator's explicit choice: a schema receipt's source note is
  // never taken as one. A system administrator picks from the stored peers;
  // any other field administrator, who cannot list peers, types the peer's
  // id (the server answers 404 for one it does not store). Nothing is chosen
  // until the operator chooses, and a typed id is used only once it is a
  // lower-case UUID.
  import { onMount } from 'svelte';
  import { auth } from '$stores/auth.svelte';
  import { t } from '$stores/lang.svelte';
  import { isLowerUuid, readPeers, type PeerChoice } from '$lib/admin/fieldMappings';

  let {
    value,
    disabled = false,
    onchoose,
    testid = 'mapping-peer',
  }: {
    value: string | null;
    disabled?: boolean;
    // The chosen id, and its stored display name when it was picked from the list.
    onchoose: (peerId: string | null, label: string | null) => void;
    testid?: string;
  } = $props();

  const canList = $derived(auth.can('system.admin'));
  let peers = $state<PeerChoice[] | null>(null);
  let peersFailed = $state(false);
  let typed = $state('');
  let typedBad = $state(false);

  onMount(() => {
    typed = value ?? '';
    if (canList) void load();
  });

  async function load(): Promise<void> {
    peersFailed = false;
    const p = await readPeers();
    if (p === null) {
      peersFailed = true;
      return;
    }
    peers = p;
  }

  function pick(e: Event): void {
    const v = (e.currentTarget as HTMLSelectElement).value;
    const p = peers?.find((x) => x.id === v) ?? null;
    onchoose(v === '' ? null : v, p ? p.label : null);
  }

  function useTyped(): void {
    const v = typed.trim().toLowerCase();
    typedBad = v !== '' && !isLowerUuid(v);
    onchoose(v === '' || typedBad ? null : v, null);
  }
</script>

{#if canList && peers !== null}
  <label class="block text-sm">
    <span class="mb-1 block text-fg-muted">{t('admin.fields.mappings.peer')}</span>
    <select class="rounded border border-border-strong bg-bg p-2 text-fg" {disabled} value={value ?? ''} onchange={pick} data-testid={testid}>
      <option value="">{t('admin.fields.mappings.peer_choose')}</option>
      {#each peers as p (p.id)}
        <option value={p.id}>{p.label} ({p.url}){p.enabled ? '' : ' ' + t('admin.fields.mappings.peer_disabled')}</option>
      {/each}
    </select>
  </label>
{:else}
  <div class="text-sm">
    <label class="block">
      <span class="mb-1 block text-fg-muted">{t('admin.fields.mappings.peer_id')}</span>
      <input
        type="text"
        class="w-full max-w-md rounded border border-border-strong bg-bg p-2 font-mono text-fg"
        {disabled}
        bind:value={typed}
        placeholder="00000000-0000-4000-8000-000000000000"
        data-testid="{testid}-id"
      />
    </label>
    <button type="button" class="mt-1 rounded border border-border px-2 py-1 text-xs hover:bg-bg disabled:opacity-50" {disabled} onclick={useTyped} data-testid="{testid}-use">
      {t('admin.fields.mappings.peer_use')}
    </button>
    {#if typedBad}<p class="text-xs text-danger" role="alert">{t('admin.fields.mappings.peer_id_invalid')}</p>{/if}
    {#if canList && peersFailed}
      <p class="text-xs text-fg-muted" data-testid="{testid}-list-failed">
        {t('admin.fields.mappings.peers_failed')}
        <button type="button" class="underline" onclick={load}>{t('admin.fields.mappings.retry')}</button>
      </p>
    {:else if !canList}
      <p class="text-xs text-fg-muted">{t('admin.fields.mappings.peer_id_help')}</p>
    {/if}
  </div>
{/if}
