<!-- SPDX-License-Identifier: AGPL-3.0-only -->
<!-- Copyright (C) 2026 Kenneth Blossom -->
<script lang="ts">
  // #73: report a received post or asset to this instance's administrators.
  //
  // A Report button opens a dialog with the closed category list and an
  // optional plain-text explanation (at most 1000 characters once trimmed).
  // It sends one POST to the record's report route, by its local id only;
  // the server decides from its own record whether the caller may report it.
  // The report stays on this instance: the confirmation says it was sent to
  // this instance's administrators and not to the studio that shared the
  // item. A repeat while the earlier report is open is the same report and
  // gets the same confirmation. A 404 means the item is no longer available
  // to the caller; a 401, that they are signed out.
  //
  // Each submission belongs to the record it was sent for: a change of
  // record (kind or id) starts a new generation, and an answer from an
  // earlier one changes nothing shown, so a late reply for the previous
  // item never says this one was reported or failed. The detail views also
  // mount one dialog per record ({#key}), which this guard backs up.
  import { api } from '$api/client';
  import { t } from '$stores/lang.svelte';
  import Modal from '$lib/components/Modal.svelte';

  type Kind = 'post' | 'asset';
  type Category = 'spam' | 'harassment' | 'unsafe_content' | 'rights_violation' | 'other';

  let { kind, id }: { kind: Kind; id: string } = $props();

  const CATEGORIES: Category[] = ['spam', 'harassment', 'unsafe_content', 'rights_violation', 'other'];
  const NOTE_LIMIT = 1000;

  let open = $state(false);
  let category = $state<Category | null>(null);
  let note = $state('');
  let busy = $state(false);
  let error = $state<string | null>(null);
  let sent = $state(false);
  // The generation of the record shown: bumped on every change of record.
  let generation = 0;

  // A new item is a fresh report: nothing carries over from the last one.
  $effect(() => {
    void id;
    void kind;
    generation++;
    busy = false;
    open = false;
    category = null;
    note = '';
    error = null;
    sent = false;
  });

  const trimmedLength = $derived([...note.trim()].length);
  const tooLong = $derived(trimmedLength > NOTE_LIMIT);

  function openDialog(): void {
    open = true;
    error = null;
  }

  function close(): void {
    if (busy) return;
    open = false;
    error = null;
  }

  async function send(): Promise<void> {
    if (busy || !category || tooLong) return;
    const mine = generation;
    const forKind = kind;
    const forId = id;
    busy = true;
    error = null;
    const body: { category: Category; note?: string } = { category };
    const n = note.trim();
    if (n) body.note = n;
    try {
      const r =
        forKind === 'post'
          ? await api.POST('/federation/received-posts/{id}/report', { params: { path: { id: forId } }, body })
          : await api.POST('/federation/received-assets/{id}/report', { params: { path: { id: forId } }, body });
      if (mine !== generation) return; // an answer for an earlier record
      const status = r.response?.status;
      if (r.error || !r.data || r.data.state !== 'open') {
        if (status === 404) error = t('federation_report.not_found');
        else if (status === 401) error = t('federation_report.signed_out');
        else if (status === 400) error = t('federation_report.invalid');
        else error = t('federation_report.error');
        return;
      }
      sent = true;
      open = false;
    } catch {
      if (mine === generation) error = t('federation_report.error');
    } finally {
      if (mine === generation) busy = false;
    }
  }
</script>

<div class="mb-8" data-testid="federation-report">
  {#if sent}
    <p role="status" class="rounded border border-border px-3 py-2 text-sm" data-testid="federation-report-sent">
      {t('federation_report.sent')}
    </p>
  {:else}
    <button
      type="button"
      class="rounded-md border border-border bg-surface px-3 py-1.5 text-sm hover:bg-state-hover"
      aria-haspopup="dialog"
      data-testid="federation-report-open"
      onclick={openDialog}
    >{t('federation_report.open')}</button>
  {/if}
</div>

<Modal title={t(kind === 'post' ? 'federation_report.title_post' : 'federation_report.title_asset')} {open} onclose={close}>
  {#if open}
    <form
      id="federation-report-form"
      class="space-y-3 text-sm"
      data-testid="federation-report-dialog"
      onsubmit={(e) => { e.preventDefault(); void send(); }}
    >
      <p class="text-fg">{t('federation_report.intro')}</p>
      <fieldset class="space-y-1">
        <legend class="mb-1 text-xs font-medium text-fg-muted">{t('federation_report.category_label')}</legend>
        {#each CATEGORIES as c (c)}
          <label class="flex items-center gap-2">
            <input
              type="radio"
              name="federation-report-category"
              value={c}
              checked={category === c}
              disabled={busy}
              data-testid={`federation-report-category-${c}`}
              onchange={() => (category = c)}
            />
            <span>{t(`federation_report.category_${c}`)}</span>
          </label>
        {/each}
      </fieldset>
      <label class="block">
        <span class="mb-1 block text-xs font-medium text-fg-muted">{t('federation_report.note_label')}</span>
        <textarea
          bind:value={note}
          rows="4"
          disabled={busy}
          data-testid="federation-report-note"
          placeholder={t('common.optional_note_placeholder')}
          aria-invalid={tooLong}
          class="w-full rounded-md border border-border bg-surface px-3 py-2 text-sm focus:outline-none focus:ring-2 focus:ring-ring"
        ></textarea>
        <span class={tooLong ? 'mt-1 block text-xs text-danger' : 'mt-1 block text-xs text-fg-muted'} data-testid="federation-report-count">
          {t('federation_report.note_help', { count: trimmedLength, limit: NOTE_LIMIT })}
        </span>
      </label>
      {#if error}
        <p role="alert" class="rounded border border-danger/40 bg-danger/10 px-2 py-1 text-xs text-danger" data-testid="federation-report-error">
          {error}
        </p>
      {/if}
    </form>
  {/if}
  {#snippet footer()}
    <button
      type="button"
      class="rounded border border-border px-4 py-2 text-sm hover:bg-bg-soft disabled:opacity-50"
      disabled={busy}
      onclick={close}
    >{t('common.cancel')}</button>
    <button
      type="submit"
      form="federation-report-form"
      data-testid="federation-report-send"
      class="rounded bg-accent px-4 py-2 text-sm text-on-accent hover:bg-accent-strong disabled:opacity-50"
      disabled={busy || !category || tooLong}
    >{busy ? t('federation_report.sending') : t('federation_report.send')}</button>
  {/snippet}
</Modal>
