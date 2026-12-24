<!-- SPDX-License-Identifier: AGPL-3.0-only -->
<!-- Copyright (C) 2026 Kenneth Blossom -->
<script lang="ts">
  // The asset's custom values from its origin (#1776, ADR 0110 §5,
  // `current_fields`). The server lists only the values it maps onto this
  // instance's own field definitions and lets this caller read now; every
  // other claim is omitted unnamed and uncounted, so nothing here says
  // whether unmapped claims exist (operators review those on their own
  // page). The label and the option labels are this instance's; the code,
  // the type and the value are the origin's claim as received.
  //
  // Every value is shown as text: no markup, links or fetches, nothing
  // trimmed. A date or a date-time is the received string, a number its
  // plain form (0 included), a boolean Yes or No (false included), a
  // vocabulary value each code with its local label. A shape its type does
  // not allow is shown as its JSON text and marked, never interpreted. The
  // provenance is what was received with the snapshot, not a verification
  // of the values, and none of it is a local value.
  import { t } from '$stores/lang.svelte';
  import { readReceivedField, type ReceivedAssetCurrentFields } from '$lib/received/received';

  let { fields, peerName }: { fields: ReceivedAssetCurrentFields; peerName: string } = $props();

  const rows = $derived(fields.fields.map((f) => ({ f, reading: readReceivedField(f) })));
  const provenance = $derived([
    { key: 'revision', label: t('account.received.metadata.revision'), value: fields.revision_id },
    { key: 'activity', label: t('account.received.metadata.activity'), value: fields.activity_uri },
    { key: 'actor', label: t('account.received.metadata.actor'), value: fields.actor_uri },
    { key: 'bound_version', label: t('account.received.metadata.bound_version'), value: fields.version_uri },
    { key: 'file_set', label: t('account.received.metadata.file_set'), value: fields.file_set_sha256 },
    { key: 'published', label: t('account.received.metadata.published'), value: fields.published },
  ]);
</script>

<section class="mb-6 rounded border border-border px-4 py-3 text-sm" data-testid="received-fields">
  <h3 class="mb-1 text-lg font-semibold">{t('account.received.fields.title')}</h3>
  <p class="mb-3 text-xs text-fg-muted">{t('account.received.fields.note', { peer: peerName })}</p>
  <dl class="grid grid-cols-[max-content_1fr] gap-x-6 gap-y-2">
    {#each rows as { f, reading } (f.code)}
      <dt class="text-fg-muted break-words" data-testid="received-field-label" data-code={f.code}>{f.label}</dt>
      <dd data-testid="received-field" data-code={f.code} data-type={f.type} data-kind={reading.kind}>
        {#if reading.kind === 'text'}
          <span class="whitespace-pre-wrap break-words" dir="auto" data-testid="received-field-text">{reading.text}</span>
        {:else if reading.kind === 'boolean'}
          <span data-testid="received-field-boolean" data-value={reading.value ? 'true' : 'false'}>
            {reading.value ? t('account.received.fields.yes') : t('account.received.fields.no')}
          </span>
        {:else if reading.kind === 'options'}
          {#if reading.options.length === 0}
            <span class="italic text-fg-muted" data-testid="received-field-no-options">{t('account.received.fields.no_options')}</span>
          {:else}
            <ul class="flex flex-wrap gap-1">
              {#each reading.options as o, i (i)}
                <li class="rounded border border-border px-1.5 py-0.5" data-testid="received-field-option" data-option={o.code}>
                  <span dir="auto" class="break-words">{o.label ?? o.code}</span>
                  {#if o.label !== null}
                    <code class="ml-1 text-xs text-fg-muted">{o.code}</code>
                  {/if}
                </li>
              {/each}
            </ul>
          {/if}
        {:else}
          <code class="break-all text-xs" data-testid="received-field-other">{reading.text}</code>
          <span class="block text-xs text-fg-muted">{t('account.received.fields.other_shape')}</span>
        {/if}
      </dd>
    {/each}
  </dl>
  <details class="mt-3" data-testid="received-fields-provenance">
    <summary class="cursor-pointer text-xs text-fg-muted">{t('account.received.metadata.provenance')}</summary>
    <dl class="mt-2 grid grid-cols-[max-content_1fr] gap-x-6 gap-y-1 text-xs">
      {#each provenance as p (p.key)}
        <dt class="text-fg-muted">{p.label}</dt>
        <dd class="break-all font-mono" data-testid="received-fields-provenance-field" data-field={p.key}>{p.value}</dd>
      {/each}
    </dl>
  </details>
</section>
