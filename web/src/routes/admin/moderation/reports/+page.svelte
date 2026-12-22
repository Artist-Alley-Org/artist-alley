<!-- SPDX-License-Identifier: AGPL-3.0-only -->
<!-- Copyright (C) 2026 Kenneth Blossom -->
<script lang="ts">
  // Admin, Community & moderation, Reports (#73): the local abuse reports
  // this instance's users made about received posts and assets.
  //
  // system.admin only (the API refuses everyone else, and the page then
  // says so). Two views: open reports, and processed ones (resolved or
  // dismissed), newest first, a page at a time. A report names the received
  // record by kind and local id and the peer it came from; the page never
  // loads or previews the received content. The reporter's explanation is
  // shown here only. An open report can be resolved or dismissed once: if
  // another administrator decided it first, the page says so and reloads.
  // Reports stay on this instance; nothing here contacts the peer.
  //
  // Each list request belongs to a generation: a view switch clears the
  // list, cursor and messages at once and starts a new one, and only the
  // current generation's answer changes items, cursor, loading, refusal or
  // error, so a late answer for the other view, or a page for an older
  // list, is dropped. A refusal (401 or 403), of a list or of a decision,
  // clears the rows and the cursor, shows the refused state and invalidates
  // every outstanding list request, so a delayed earlier answer cannot bring
  // the rows back. A decision belongs to the view it was made in: its
  // conflict notice, error or refresh is dropped once the view changed,
  // and in that view its success removes the row and confirms, even when a
  // next page started loading meanwhile.
  import { onMount } from 'svelte';
  import { site } from '$stores/site.svelte';
  import { api } from '$api/client';
  import { t } from '$stores/lang.svelte';
  import type { components } from '$api/schema';

  type Report = components['schemas']['FederationReport'];
  type View = 'open' | 'processed';

  let view = $state<View>('open');
  let items = $state<Report[]>([]);
  let cursor = $state<string | null>(null);
  let loading = $state(false);
  let forbidden = $state(false);
  let error = $state<string | null>(null);
  let notice = $state<string | null>(null);
  let deciding = $state<string | null>(null);
  // The current list generation (see above), and the view generation a
  // decision is made under: bumped by a view switch and by a refusal.
  let generation = 0;
  let viewGeneration = 0;

  // refuse puts the queue in its refused state: no private rows, no next
  // page, and no outstanding list request that may still change the page.
  function refuse(): void {
    generation++;
    viewGeneration++;
    forbidden = true;
    items = [];
    cursor = null;
    notice = null;
    error = null;
    loading = false;
  }

  async function load(append = false): Promise<void> {
    if (append && !cursor) return;
    const mine = ++generation;
    const forView = view;
    const after = append ? cursor : null;
    loading = true;
    error = null;
    try {
      const query: { state: View; limit: number; cursor?: string } = { state: forView, limit: 50 };
      if (after) query.cursor = after;
      const r = await api.GET('/admin/federation/reports', { params: { query } });
      if (mine !== generation) return; // a later request owns the page
      if (r.response?.status === 403 || r.response?.status === 401) {
        refuse();
        return;
      }
      if (r.error || !r.data) {
        error = t('admin.moderation_reports.load_error');
        return;
      }
      forbidden = false;
      items = append ? [...items, ...r.data.items] : r.data.items;
      cursor = r.data.next_cursor ?? null;
    } catch {
      if (mine === generation) error = t('admin.moderation_reports.load_error');
    } finally {
      if (mine === generation) loading = false;
    }
  }

  function show(v: View): void {
    if (view === v) return;
    view = v;
    viewGeneration++;
    items = [];
    cursor = null;
    notice = null;
    error = null;
    void load(false);
  }

  async function decide(report: Report, decision: 'resolved' | 'dismissed'): Promise<void> {
    if (deciding) return;
    const forView = viewGeneration;
    deciding = report.id;
    notice = null;
    error = null;
    try {
      const r = await api.POST('/admin/federation/reports/{id}/decision', {
        params: { path: { id: report.id } },
        body: { decision },
      });
      const status = r.response?.status;
      if (status === 401 || status === 403) {
        refuse(); // whatever view is shown: the rows are no longer ours to show
        return;
      }
      if (forView !== viewGeneration) return; // made in a view since left
      if (status === 409) {
        notice = t('admin.moderation_reports.decided_elsewhere');
        await load(false);
        return;
      }
      if (r.error || !r.data || r.data.id !== report.id || r.data.state !== decision) {
        error = t('admin.moderation_reports.decide_error');
        return;
      }
      // Same view: remove the decided row from whatever the list holds now,
      // also while a next page is loading (its cursor follows this page, so
      // it never brings the row back).
      items = items.filter((x) => x.id !== report.id);
      notice = t(decision === 'resolved' ? 'admin.moderation_reports.resolved_notice' : 'admin.moderation_reports.dismissed_notice');
    } catch {
      if (forView === viewGeneration) error = t('admin.moderation_reports.decide_error');
    } finally {
      deciding = null;
    }
  }

  onMount(() => {
    void load(false);
  });
</script>

<svelte:head><title>{t('admin.moderation_reports.title')} - {site.name}</title></svelte:head>

<h1 class="mb-2 text-2xl font-semibold">{t('admin.moderation_reports.title')}</h1>
<p class="mb-1 max-w-3xl text-sm text-fg-muted">{t('admin.moderation_reports.intro')}</p>
<p class="mb-4 max-w-3xl text-sm text-fg-muted" data-testid="reports-privacy">{t('admin.moderation_reports.privacy')}</p>

<div class="mb-4 flex gap-2" role="group" aria-label={t('admin.moderation_reports.view_label')}>
  {#each [['open', 'admin.moderation_reports.view_open'], ['processed', 'admin.moderation_reports.view_processed']] as [v, key] (v)}
    <button
      type="button"
      aria-pressed={view === v}
      data-testid={`reports-view-${v}`}
      class={view === v
        ? 'rounded-md bg-accent-container px-3 py-1.5 text-sm text-on-accent-container'
        : 'rounded-md border border-border bg-surface px-3 py-1.5 text-sm hover:bg-state-hover'}
      onclick={() => show(v as View)}
    >{t(key)}</button>
  {/each}
</div>

{#if notice}
  <p role="status" class="mb-3 rounded border border-border px-3 py-2 text-sm" data-testid="reports-notice">{notice}</p>
{/if}
{#if error}
  <p role="alert" class="mb-3 rounded border border-danger/40 bg-danger/10 px-3 py-2 text-sm text-danger" data-testid="reports-error">{error}</p>
{/if}

{#if forbidden}
  <p class="rounded border border-border px-3 py-2 text-sm text-fg-muted" data-testid="reports-forbidden">{t('admin.moderation_reports.forbidden')}</p>
{:else if loading && items.length === 0}
  <p class="text-sm text-fg-muted">{t('common.loading')}</p>
{:else if items.length === 0}
  <p class="text-sm text-fg-muted" data-testid="reports-empty">
    {t(view === 'open' ? 'admin.moderation_reports.empty_open' : 'admin.moderation_reports.empty_processed')}
  </p>
{:else}
  <ul class="space-y-3" data-testid="reports-list">
    {#each items as r (r.id)}
      <li class="rounded-md border border-border bg-surface p-3 text-sm" data-testid="report-row" data-report={r.id}>
        <div class="mb-1 flex flex-wrap items-center gap-2">
          <span class="rounded bg-warning/20 px-1.5 py-0.5 text-[11px] font-medium text-warning" data-testid="report-category">
            {t(`admin.moderation_reports.category_${r.category}`)}
          </span>
          <span class="rounded border border-border px-1.5 py-0.5 text-[11px]" data-testid="report-state">
            {t(`admin.moderation_reports.state_${r.state}`)}
          </span>
          <span class="text-xs text-fg-muted">{new Date(r.created_at).toLocaleString()}</span>
        </div>
        <dl class="grid grid-cols-[max-content_1fr] gap-x-4 gap-y-1 text-xs">
          <dt class="text-fg-muted">{t('admin.moderation_reports.target')}</dt>
          <dd data-testid="report-target">
            {t(`admin.moderation_reports.target_${r.target_kind}`)}
            <span class="font-mono">{r.target_id}</span>
          </dd>
          <dt class="text-fg-muted">{t('admin.moderation_reports.peer')}</dt>
          <dd data-testid="report-peer">{r.peer_display_name ?? t('admin.moderation_reports.peer_removed')}</dd>
          <dt class="text-fg-muted">{t('admin.moderation_reports.reporter')}</dt>
          <dd data-testid="report-reporter">{r.reporter_username ?? ''}</dd>
          {#if r.decided_at}
            <dt class="text-fg-muted">{t('admin.moderation_reports.decided')}</dt>
            <dd>{new Date(r.decided_at).toLocaleString()}{r.decided_by_username ? ` (${r.decided_by_username})` : ''}</dd>
          {/if}
        </dl>
        {#if r.note}
          <p class="mt-2 whitespace-pre-wrap break-words rounded bg-bg-soft px-2 py-1 text-sm" data-testid="report-note">{r.note}</p>
        {/if}
        {#if r.state === 'open'}
          <div class="mt-2 flex gap-2">
            <button
              type="button"
              class="rounded-md border border-border bg-surface px-2 py-1 text-xs hover:bg-state-hover disabled:opacity-50"
              disabled={deciding !== null}
              data-testid="report-resolve"
              onclick={() => decide(r, 'resolved')}
            >{t('admin.moderation_reports.resolve')}</button>
            <button
              type="button"
              class="rounded-md border border-border bg-surface px-2 py-1 text-xs hover:bg-state-hover disabled:opacity-50"
              disabled={deciding !== null}
              data-testid="report-dismiss"
              onclick={() => decide(r, 'dismissed')}
            >{t('admin.moderation_reports.dismiss')}</button>
          </div>
        {/if}
      </li>
    {/each}
  </ul>
  {#if cursor}
    <button
      type="button"
      class="mt-4 rounded-md border border-border bg-surface px-3 py-1.5 text-sm hover:bg-state-hover disabled:opacity-50"
      disabled={loading}
      data-testid="reports-more"
      onclick={() => load(true)}
    >{loading ? t('common.loading') : t('admin.moderation_reports.load_more')}</button>
  {/if}
{/if}
