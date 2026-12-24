<!-- SPDX-License-Identifier: AGPL-3.0-only -->
<!-- Copyright (C) 2026 Kenneth Blossom -->
<script lang="ts">
  // A received record's preservation history (#1776, ADR 0110 §6;
  // GET /federation/received-assets/{id}/preservation), in two groups that
  // are never merged:
  //   - "Reported by origin": the events the sending studio reported about
  //     this record (its transfers and its own fixity checks). They are its
  //     claims; a failure it reports changes nothing checked here.
  //   - "Checked here": this instance's own state of each file and its own
  //     checks when the files arrived.
  // Each list is the server's newest window, newest first, with its own
  // "older entries exist" flag, and each is said separately.
  //
  // The history is read only when asked for (it is up to two thousand
  // rows), under the record's own rule, by the read that showed the record
  // (ctx). It answers only while that read still owns the page (owns(ctx)):
  // the view renders this component afresh for every read, so a new id, a
  // new account or a new read starts from nothing, and a late answer for an
  // earlier one is dropped. A 404 or 410 means the record is not viewable
  // as it was: the view hides it and reads it again once (onGone); a 401
  // hides it (onSignedOut). Any other failure keeps nothing and offers a
  // retry. Every value is text.
  import { onDestroy } from 'svelte';
  import { api } from '$api/client';
  import { t } from '$stores/lang.svelte';
  import { eventTypeKey, outcomeKey, type ReceivedAssetPreservation } from '$lib/received/received';

  type Ctx = { id: string; viewer: number; read: number };

  let {
    ctx,
    peerName,
    owns,
    onGone,
    onSignedOut,
  }: {
    ctx: Ctx;
    peerName: string;
    owns: (ctx: Ctx) => boolean;
    onGone: (ctx: Ctx) => void;
    onSignedOut: (ctx: Ctx) => void;
  } = $props();

  let phase = $state<'idle' | 'loading' | 'loaded' | 'error'>('idle');
  let history = $state<ReceivedAssetPreservation | null>(null);
  let error = $state('');
  let seq = 0;
  let destroyed = false;
  onDestroy(() => {
    destroyed = true;
    seq++;
  });

  async function load(): Promise<void> {
    if (phase === 'loading' || !owns(ctx)) return;
    const mine = ++seq;
    const at = ctx;
    phase = 'loading';
    error = '';
    const live = () => !destroyed && mine === seq && owns(at);
    try {
      const r = await api.GET('/federation/received-assets/{id}/preservation', { params: { path: { id: at.id } } });
      if (!live()) return;
      const status = r.response?.status;
      if (status === 404 || status === 410) {
        history = null;
        phase = 'idle';
        onGone(at);
        return;
      }
      if (status === 401) {
        history = null;
        phase = 'idle';
        onSignedOut(at);
        return;
      }
      if (status !== 200 || !r.data || r.data.record_id !== at.id) {
        history = null;
        phase = 'error';
        error = t('account.received.preservation.failed', { status: status ?? '?' });
        return;
      }
      history = r.data;
      phase = 'loaded';
    } catch {
      if (!live()) return;
      history = null;
      phase = 'error';
      error = t('account.received.preservation.failed', { status: 'network' });
    }
  }

  function outcomeLabel(outcome: string): string {
    const k = outcomeKey(outcome);
    return k === null ? outcome : t(`account.received.preservation.outcome_${k}`);
  }

  function eventLabel(eventType: string): string {
    const k = eventTypeKey(eventType);
    return k === null ? eventType : t(`account.received.preservation.event_${k}`);
  }

  function when(s: string | undefined): string {
    if (!s) return '';
    const d = new Date(s);
    return Number.isNaN(d.getTime()) ? s : d.toLocaleString();
  }

  function stateLabel(state: string): string {
    switch (state) {
      case 'verified':
        return t('account.received.state_verified');
      case 'not_transferred':
        return t('account.received.state_not_transferred');
      default:
        return state;
    }
  }
</script>

<section class="mb-6 rounded border border-border px-4 py-3 text-sm" data-testid="received-preservation" aria-busy={phase === 'loading'}>
  <h3 class="mb-1 text-lg font-semibold">{t('account.received.preservation.title')}</h3>
  <p class="mb-3 text-xs text-fg-muted">{t('account.received.preservation.note')}</p>
  {#if phase === 'idle'}
    <button
      type="button"
      class="rounded-md border border-border bg-surface px-3 py-1.5 text-sm hover:bg-state-hover"
      onclick={load}
      data-testid="received-preservation-show"
    >
      {t('account.received.preservation.show')}
    </button>
  {:else if phase === 'loading'}
    <p role="status" class="text-fg-muted" data-testid="received-preservation-loading">{t('common.loading')}</p>
  {:else if phase === 'error'}
    <p role="alert" class="mb-2 rounded border border-danger/40 bg-danger/10 px-3 py-2 text-danger" data-testid="received-preservation-error">{error}</p>
    <button
      type="button"
      class="rounded-md border border-border bg-surface px-3 py-1.5 text-sm hover:bg-state-hover"
      onclick={load}
      data-testid="received-preservation-retry"
    >
      {t('account.received.preservation.retry')}
    </button>
  {:else if history}
    <div class="mb-4 rounded border border-warning/40 px-3 py-2" data-testid="received-preservation-reported">
      <h4 class="font-semibold">{t('account.received.preservation.reported_title')}</h4>
      <p class="mb-2 text-xs text-fg-muted">{t('account.received.preservation.reported_note', { peer: peerName })}</p>
      {#if history.reported_by_origin_truncated}
        <p role="note" class="mb-2 text-xs" data-testid="received-preservation-reported-truncated">
          {t('account.received.preservation.reported_truncated', { n: history.reported_by_origin.length })}
        </p>
      {/if}
      {#if history.reported_by_origin.length === 0}
        <p class="text-fg-muted" data-testid="received-preservation-reported-empty">{t('account.received.preservation.reported_empty')}</p>
      {:else}
        <div class="overflow-x-auto">
          <table class="w-full text-left text-xs">
            <thead class="text-fg-muted">
              <tr>
                <th class="py-1 pr-3">{t('account.received.preservation.col_event')}</th>
                <th class="py-1 pr-3">{t('account.received.preservation.col_outcome')}</th>
                <th class="py-1 pr-3">{t('account.received.preservation.col_reported_when')}</th>
                <th class="py-1 pr-3">{t('account.received.preservation.col_file')}</th>
                <th class="py-1">{t('account.received.preservation.col_received')}</th>
              </tr>
            </thead>
            <tbody>
              {#each history.reported_by_origin as e, i (i)}
                <tr class="border-t border-border align-top" data-testid="received-preservation-report" data-event={e.event_type} data-outcome={e.outcome}>
                  <td class="py-1 pr-3 break-words">{eventLabel(e.event_type)}</td>
                  <td class="py-1 pr-3" data-testid="received-preservation-report-outcome">{outcomeLabel(e.outcome)}</td>
                  <td class="py-1 pr-3"><time datetime={e.date_time}>{when(e.date_time)}</time></td>
                  <td class="py-1 pr-3">
                    {#if e.sha256 !== undefined}
                      {#if e.file_position !== undefined}
                        <span class="block">{t('account.received.preservation.file_position', { n: e.file_position })}</span>
                      {/if}
                      <code class="break-all">{e.sha256}</code>
                    {:else}
                      <span class="text-fg-muted" data-testid="received-preservation-report-no-file">{t('account.received.preservation.no_file')}</span>
                    {/if}
                  </td>
                  <td class="py-1"><time datetime={e.received_at}>{when(e.received_at)}</time></td>
                </tr>
              {/each}
            </tbody>
          </table>
        </div>
      {/if}
    </div>

    <div class="rounded border border-accent/40 px-3 py-2" data-testid="received-preservation-checked">
      <h4 class="font-semibold">{t('account.received.preservation.checked_title')}</h4>
      <p class="mb-2 text-xs text-fg-muted">{t('account.received.preservation.checked_note')}</p>
      <h5 class="mt-2 text-xs font-semibold">{t('account.received.preservation.files_title')}</h5>
      {#if history.checked_here.files.length === 0}
        <p class="text-fg-muted" data-testid="received-preservation-files-empty">{t('account.received.preservation.files_empty')}</p>
      {:else}
        <div class="overflow-x-auto">
          <table class="w-full text-left text-xs">
            <thead class="text-fg-muted">
              <tr>
                <th class="py-1 pr-3">{t('account.received.preservation.col_position')}</th>
                <th class="py-1 pr-3">{t('account.received.role')}</th>
                <th class="py-1 pr-3">{t('account.received.preservation.col_state')}</th>
                <th class="py-1 pr-3">{t('account.received.sha256')}</th>
                <th class="py-1">{t('account.received.preservation.col_verified')}</th>
              </tr>
            </thead>
            <tbody>
              {#each history.checked_here.files as f (f.position)}
                <tr class="border-t border-border align-top" data-testid="received-preservation-file" data-state={f.state}>
                  <td class="py-1 pr-3">{f.position}</td>
                  <td class="py-1 pr-3">{f.role}</td>
                  <td class="py-1 pr-3">{stateLabel(f.state)}</td>
                  <td class="py-1 pr-3"><code class="break-all">{f.sha256}</code></td>
                  <td class="py-1">
                    {#if f.verified_at}<time datetime={f.verified_at}>{when(f.verified_at)}</time>{:else}<span class="text-fg-muted">{t('account.received.preservation.not_verified')}</span>{/if}
                  </td>
                </tr>
              {/each}
            </tbody>
          </table>
        </div>
      {/if}
      <h5 class="mt-3 text-xs font-semibold">{t('account.received.preservation.events_title')}</h5>
      {#if history.checked_here.events_truncated}
        <p role="note" class="mb-2 text-xs" data-testid="received-preservation-events-truncated">
          {t('account.received.preservation.events_truncated', { n: history.checked_here.events.length })}
        </p>
      {/if}
      {#if history.checked_here.events.length === 0}
        <p class="text-fg-muted" data-testid="received-preservation-events-empty">{t('account.received.preservation.events_empty')}</p>
      {:else}
        <div class="overflow-x-auto">
          <table class="w-full text-left text-xs">
            <thead class="text-fg-muted">
              <tr>
                <th class="py-1 pr-3">{t('account.received.preservation.col_event')}</th>
                <th class="py-1 pr-3">{t('account.received.preservation.col_outcome')}</th>
                <th class="py-1 pr-3">{t('account.received.preservation.col_reason')}</th>
                <th class="py-1 pr-3">{t('account.received.preservation.col_checked_when')}</th>
                <th class="py-1">{t('account.received.preservation.col_file')}</th>
              </tr>
            </thead>
            <tbody>
              {#each history.checked_here.events as e, i (i)}
                <tr class="border-t border-border align-top" data-testid="received-preservation-check" data-event={e.event_type} data-outcome={e.outcome}>
                  <td class="py-1 pr-3 break-words">{eventLabel(e.event_type)}</td>
                  <td class="py-1 pr-3" data-testid="received-preservation-check-outcome">{outcomeLabel(e.outcome)}</td>
                  <td class="py-1 pr-3"><code class="break-all">{e.reason ?? ''}</code></td>
                  <td class="py-1 pr-3"><time datetime={e.occurred_at}>{when(e.occurred_at)}</time></td>
                  <td class="py-1">
                    {#if e.file_position !== undefined}<span class="block">{t('account.received.preservation.file_position', { n: e.file_position })}</span>{/if}
                    {#if e.sha256 !== undefined}<code class="break-all">{e.sha256}</code>{/if}
                  </td>
                </tr>
              {/each}
            </tbody>
          </table>
        </div>
      {/if}
    </div>
    <button
      type="button"
      class="mt-3 rounded-md border border-border bg-surface px-3 py-1.5 text-sm hover:bg-state-hover"
      onclick={load}
      data-testid="received-preservation-refresh"
    >
      {t('account.received.preservation.refresh')}
    </button>
  {/if}
</section>
