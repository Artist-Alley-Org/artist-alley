<!-- SPDX-License-Identifier: AGPL-3.0-only -->
<!-- Copyright (C) 2026 Kenneth Blossom -->
<script lang="ts">
  // /account/received/my-annotations: the signed-in account's own annotations
  // of images other studios shared with this instance (#1578), as the account
  // last recorded them here. It is the author's own list of contributions,
  // not a view of the assets: an annotation stays here, and can be withdrawn,
  // after its asset has left the Received list because the share ended or the
  // asset was withdrawn or replaced. A withdrawn annotation is not listed.
  //
  // Backed by GET /federation/received-asset-contributions/annotations (newest
  // first, a page at a time through next_cursor), GET and PATCH of
  // .../annotations/{id} (read again, revise) and DELETE of the same (withdraw).
  // The list, its account lifecycle, paging and the withdrawal are
  // OwnContributionList's; a withdrawal is acknowledged as recorded here only.
  //
  // Each row shows the annotation's own text as plain text, its selection
  // (the whole image or the recorded area) and its local revision, and a link
  // to the received asset only while the server says the account can still
  // view it. "Edit annotation" is offered only while the server says a
  // revision would be recorded (can_revise) and the account holds
  // posts.comment (or system.admin). The editor sends the revision the row
  // was read at (expected_revision): a 202 updates the row and says the edit
  // is recorded here, not that it was delivered; a 409 keeps the draft and
  // offers to read the annotation again, after which saving sends the newest
  // revision; a 404 or 403 closes the editor (the withdrawal stays); a 400
  // keeps the draft and says why; any other failure keeps the draft for a
  // retry. A rectangle is offered only when the server gives the verified
  // original's measured size (original_size: the account may also receive
  // that original), and must lie inside it. Without it, a save keeps the
  // rectangle already recorded, unchanged (or the whole image), so editing
  // the text never drops or moves an area the account cannot see.
  //
  // Everything here belongs to the account the list was loaded for: a change
  // of account drops every row's details, the open editor and its draft, and
  // an answer for an earlier account or opening is dropped.
  import { untrack } from 'svelte';
  import { api } from '$api/client';
  import type { components } from '$api/schema';
  import { auth } from '$stores/auth.svelte';
  import { site } from '$stores/site.svelte';
  import { t } from '$stores/lang.svelte';
  import OwnContributionList, { type ContributionPage } from '../../received-posts/OwnContributionList.svelte';

  type Item = components['schemas']['OwnReceivedAssetAnnotation'];
  type Motivation = 'commenting' | 'highlighting' | 'describing' | 'tagging';
  type Editor = {
    id: string;
    viewer: number;
    expected: number;
    draft: string;
    motivation: Motivation;
    language: string;
    size: { width: number; height: number } | null;
    marking: boolean;
    rx: number;
    ry: number;
    rw: number;
    rh: number;
  };
  type Notice = { id: string; kind: 'recorded' | 'stale' | 'unavailable' | 'failed' | 'invalid'; message?: string };

  const maxBytes = 4096;
  const motivations: Motivation[] = ['commenting', 'highlighting', 'describing', 'tagging'];
  const languages = ['en', 'fr', 'es'] as const;

  // Each listed annotation as the server last answered it, by record id, for
  // the account the list was loaded for.
  let details = $state<Record<string, Item>>({});
  let detailsFor = $state<number | null>(null);
  let editor = $state<Editor | null>(null);
  let notice = $state<Notice | null>(null);
  let saving = $state(false);
  let reloading = $state(false);
  let inFlight = false;
  // Bumped by every change of account and every opening or closing of the
  // editor; an answer for any other is dropped.
  let seq = 0;

  const viewer = $derived(auth.user?.ref ?? null);
  $effect(() => {
    const who = viewer;
    untrack(() => {
      if (who !== detailsFor) {
        seq++;
        details = {};
        detailsFor = who;
        editor = null;
        notice = null;
        saving = false;
        reloading = false;
        inFlight = false;
      }
    });
  });

  function canEdit(): boolean {
    return auth.can('posts.comment') || auth.can('system.admin');
  }

  async function loadPage(cursor: string | null): Promise<ContributionPage> {
    const who = auth.user?.ref ?? null;
    const r = cursor
      ? await api.GET('/federation/received-asset-contributions/annotations', { params: { query: { cursor } } })
      : await api.GET('/federation/received-asset-contributions/annotations');
    if (r.response?.status === 200 && r.data?.items && who !== null && who === (auth.user?.ref ?? null)) {
      const next = cursor ? { ...details } : {};
      for (const item of r.data.items) next[item.id] = item;
      details = next;
      detailsFor = who;
    }
    return {
      status: r.response?.status,
      items: r.data?.items?.map((a) => ({ id: a.id, at: a.recorded_at })),
      next: r.data?.next_cursor ?? null,
      error: (r.error as { error?: string } | undefined)?.error,
    };
  }

  async function withdraw(id: string): Promise<number | undefined> {
    const r = await api.DELETE('/federation/received-asset-contributions/annotations/{id}', { params: { path: { id } } });
    if (r.response?.status === 204 && editor?.id === id) {
      seq++;
      editor = null;
    }
    return r.response?.status;
  }

  function asMotivation(v: string | undefined): Motivation {
    return (motivations as string[]).includes(v ?? '') ? (v as Motivation) : 'commenting';
  }

  function asLanguage(v: string | undefined): string {
    return (languages as readonly string[]).includes(v ?? '') ? (v as string) : '';
  }

  function setMotivation(v: string): void {
    if (editor) editor.motivation = asMotivation(v);
  }

  function setLanguage(v: string): void {
    if (editor) editor.language = asLanguage(v);
  }

  function open(id: string, rowViewer: number): void {
    const item = details[id];
    if (!item || !item.can_revise || item.withdrawn || rowViewer !== viewer || !canEdit()) return;
    seq++;
    const size = item.original_size && item.original_size.width > 0 && item.original_size.height > 0 ? { ...item.original_size } : null;
    const region = size ? item.region : undefined;
    editor = {
      id,
      viewer: rowViewer,
      expected: item.revision,
      draft: item.body ?? '',
      motivation: asMotivation(item.motivation),
      language: asLanguage(item.language),
      size,
      marking: !!region,
      rx: region?.x ?? 0,
      ry: region?.y ?? 0,
      rw: region?.w ?? 1,
      rh: region?.h ?? 1,
    };
    notice = null;
  }

  function close(): void {
    seq++;
    editor = null;
    saving = false;
    reloading = false;
    inFlight = false;
  }

  /** Whether the open editor still belongs to the signed-in account, which may edit. */
  function eligible(e: Editor): boolean {
    return e.viewer === (auth.user?.ref ?? null) && canEdit() && details[e.id] !== undefined;
  }

  function regionOf(e: Editor): { x: number; y: number; w: number; h: number } | null {
    if (!e.size) return null;
    const [x, y, w, h] = [e.rx, e.ry, e.rw, e.rh].map(Number);
    if (![x, y, w, h].every(Number.isInteger) || x < 0 || y < 0 || w < 1 || h < 1 || x + w > e.size.width || y + h > e.size.height) {
      return null;
    }
    return { x, y, w, h };
  }

  async function save(ev: SubmitEvent): Promise<void> {
    ev.preventDefault();
    const e = editor;
    if (!e || inFlight || !eligible(e)) return;
    const body = e.draft.trim();
    if (body === '') {
      notice = { id: e.id, kind: 'invalid', message: t('account.received.annotation_required') };
      return;
    }
    if (new TextEncoder().encode(body).length > maxBytes) {
      notice = { id: e.id, kind: 'invalid', message: t('account.received.annotation_too_long') };
      return;
    }
    let region: { x: number; y: number; w: number; h: number } | undefined;
    if (e.size) {
      if (e.marking) {
        const r = regionOf(e);
        if (!r) {
          notice = { id: e.id, kind: 'invalid', message: t('account.received.annotation_region_invalid') };
          return;
        }
        region = r;
      }
    } else {
      // No rectangle offered: keep the recorded one exactly.
      const kept = details[e.id]?.region;
      if (kept) region = { x: kept.x, y: kept.y, w: kept.w, h: kept.h };
    }
    inFlight = true;
    saving = true;
    notice = null;
    const mine = seq;
    const current = () => mine === seq && editor === e && eligible(e);
    try {
      const r = await api.PATCH('/federation/received-asset-contributions/annotations/{id}', {
        params: { path: { id: e.id } },
        body: {
          expected_revision: e.expected,
          annotation: { body, motivation: e.motivation, ...(e.language ? { language: e.language } : {}), ...(region ? { region } : {}) },
        },
      });
      if (!current()) return;
      const status = r.response?.status;
      if (status === 202 && r.data) {
        const prev = details[e.id];
        details = {
          ...details,
          [e.id]: { ...prev, body, motivation: e.motivation, language: e.language || undefined, region, revision: r.data.revision },
        };
        editor = null;
        notice = { id: e.id, kind: 'recorded' };
        return;
      }
      if (status === 409) {
        notice = { id: e.id, kind: 'stale' };
        return;
      }
      if (status === 404 || status === 403 || status === 401) {
        details = { ...details, [e.id]: { ...details[e.id], can_revise: false } };
        editor = null;
        notice = { id: e.id, kind: 'unavailable' };
        return;
      }
      if (status === 400) {
        notice = { id: e.id, kind: 'invalid', message: (r.error as { error?: string } | undefined)?.error ?? t('account.received.my_annotations_save_failed') };
        return;
      }
      notice = { id: e.id, kind: 'failed' };
    } catch {
      if (!current()) return;
      notice = { id: e.id, kind: 'failed' };
    } finally {
      if (mine === seq) {
        inFlight = false;
        saving = false;
      }
    }
  }

  /** Read the annotation again after a 409; the draft is kept and the next save sends the newest revision. */
  async function reload(): Promise<void> {
    const e = editor;
    if (!e || inFlight || !eligible(e)) return;
    inFlight = true;
    reloading = true;
    const mine = seq;
    try {
      const r = await api.GET('/federation/received-asset-contributions/annotations/{id}', { params: { path: { id: e.id } } });
      if (mine !== seq || editor !== e || !eligible(e)) return;
      if (r.response?.status === 200 && r.data && !r.data.withdrawn && r.data.can_revise) {
        details = { ...details, [e.id]: r.data };
        editor = { ...e, expected: r.data.revision };
        notice = null;
        return;
      }
      if (r.response?.status === 200 || r.response?.status === 404 || r.response?.status === 401) {
        if (r.data) details = { ...details, [e.id]: { ...r.data, can_revise: false } };
        editor = null;
        notice = { id: e.id, kind: 'unavailable' };
        return;
      }
      notice = { id: e.id, kind: 'failed' };
    } catch {
      if (mine !== seq || editor !== e) return;
      notice = { id: e.id, kind: 'failed' };
    } finally {
      if (mine === seq) {
        inFlight = false;
        reloading = false;
      }
    }
  }

  const text = $derived({
    title: t('account.received.my_annotations_title'),
    signedOut: t('account.received.my_annotations_signed_out'),
    recordedAt: t('account.received.my_annotations_recorded_at'),
    action: t('account.received.my_annotations_withdraw'),
    acting: t('account.received.my_annotations_withdrawing'),
    done: t('account.received.my_annotations_withdrawn'),
    actionFailed: t('account.received.my_annotations_withdraw_failed'),
    moreFailed: t('account.received.my_annotations_more_failed'),
    empty: t('account.received.my_annotations_empty'),
    emptyHint: t('account.received.my_annotations_empty_hint'),
  });
</script>

<svelte:head><title>{t('account.received.my_annotations_title')} - {site.name}</title></svelte:head>

<p class="mb-4 text-sm">
  <a href="/account/received" class="text-accent hover:underline">{t('account.received.back')}</a>
</p>

<header class="mb-6">
  <h2 class="text-2xl font-semibold">{t('account.received.my_annotations_title')}</h2>
  <p class="mt-1 text-sm text-fg-muted">{t('account.received.my_annotations_intro')}</p>
</header>

{#snippet annotation(row: { id: string; viewer: number })}
  {@const item = details[row.id]}
  {#if item && row.viewer === viewer}
    <div class="mt-2 space-y-1 text-sm" data-testid="own-asset-annotation-details">
      {#if item.body !== undefined}
        <p class="whitespace-pre-wrap" data-testid="own-asset-annotation-body">{item.body}</p>
      {/if}
      <p class="text-xs text-fg-muted">
        <span data-testid="own-asset-annotation-selection">
          {#if item.region}
            {t('account.received.my_annotations_region', {
              x: String(item.region.x),
              y: String(item.region.y),
              w: String(item.region.w),
              h: String(item.region.h),
            })}
          {:else}
            {t('account.received.my_annotations_whole')}
          {/if}
        </span>
        <span aria-hidden="true">·</span>
        <span data-testid="own-asset-annotation-revision">{t('account.received.my_annotations_revision', { n: String(item.revision) })}</span>
      </p>
      {#if item.received_asset_id}
        <a href={`/account/received/${item.received_asset_id}`} class="text-accent hover:underline" data-testid="own-asset-annotation-open">
          {t('account.received.my_annotations_open')}
        </a>
      {/if}
      {#if notice?.id === row.id && notice.kind === 'recorded'}
        <p role="status" class="rounded border border-border px-3 py-2" data-testid="own-asset-annotation-recorded">
          {t('account.received.my_annotations_edit_recorded')}
        </p>
      {/if}
      {#if notice?.id === row.id && notice.kind === 'unavailable'}
        <p role="status" class="rounded border border-border px-3 py-2" data-testid="own-asset-annotation-unavailable">
          {t('account.received.my_annotations_unavailable')}
        </p>
      {/if}
      {#if editor?.id === row.id}
        <form class="mt-2 space-y-2" onsubmit={save} aria-busy={saving} data-testid="own-asset-annotation-editor">
          <label for={`own-annotation-body-${row.id}`} class="block font-medium">{t('account.received.annotation_label')}</label>
          <textarea
            id={`own-annotation-body-${row.id}`}
            class="block min-h-24 w-full rounded-md border border-border bg-surface px-3 py-2 text-sm"
            bind:value={editor.draft}
            disabled={saving}
            data-testid="own-asset-annotation-draft"
          ></textarea>
          <div class="flex flex-wrap gap-4">
            <label>
              <span class="mb-1 block font-medium">{t('account.received.annotation_motivation')}</span>
              <select
                class="rounded-md border border-border bg-surface px-2 py-1.5 text-sm"
                value={editor.motivation}
                onchange={(ev) => setMotivation(ev.currentTarget.value)}
                disabled={saving}
                data-testid="own-asset-annotation-motivation"
              >
                {#each motivations as m (m)}
                  <option value={m} selected={m === editor.motivation}>{t(`account.received.annotation_motivation_${m}`)}</option>
                {/each}
              </select>
            </label>
            <label>
              <span class="mb-1 block font-medium">{t('account.received.annotation_language')}</span>
              <select
                class="rounded-md border border-border bg-surface px-2 py-1.5 text-sm"
                value={editor.language}
                onchange={(ev) => setLanguage(ev.currentTarget.value)}
                disabled={saving}
                data-testid="own-asset-annotation-language"
              >
                <option value="" selected={editor.language === ''}>{t('account.received.annotation_language_none')}</option>
                {#each languages as l (l)}
                  <option value={l} selected={l === editor.language}>{t(`account.received.annotation_language_${l}`)}</option>
                {/each}
              </select>
            </label>
          </div>
          {#if editor.size}
            <fieldset class="space-y-2" data-testid="own-asset-annotation-region">
              <label class="flex items-center gap-2">
                <input type="checkbox" bind:checked={editor.marking} disabled={saving} data-testid="own-asset-annotation-region-toggle" />
                {t('account.received.annotation_region_toggle')}
              </label>
              {#if editor.marking}
                <p class="text-xs text-fg-muted">
                  {t('account.received.annotation_region_hint', { width: String(editor.size.width), height: String(editor.size.height) })}
                </p>
                <div class="flex flex-wrap gap-3">
                  <label><span class="mb-1 block">{t('account.received.annotation_region_x')}</span>
                    <input type="number" class="w-24 rounded-md border border-border bg-surface px-2 py-1 text-sm" min="0" max={editor.size.width - 1} step="1" bind:value={editor.rx} disabled={saving} data-testid="own-asset-annotation-region-x" /></label>
                  <label><span class="mb-1 block">{t('account.received.annotation_region_y')}</span>
                    <input type="number" class="w-24 rounded-md border border-border bg-surface px-2 py-1 text-sm" min="0" max={editor.size.height - 1} step="1" bind:value={editor.ry} disabled={saving} data-testid="own-asset-annotation-region-y" /></label>
                  <label><span class="mb-1 block">{t('account.received.annotation_region_w')}</span>
                    <input type="number" class="w-24 rounded-md border border-border bg-surface px-2 py-1 text-sm" min="1" max={editor.size.width} step="1" bind:value={editor.rw} disabled={saving} data-testid="own-asset-annotation-region-w" /></label>
                  <label><span class="mb-1 block">{t('account.received.annotation_region_h')}</span>
                    <input type="number" class="w-24 rounded-md border border-border bg-surface px-2 py-1 text-sm" min="1" max={editor.size.height} step="1" bind:value={editor.rh} disabled={saving} data-testid="own-asset-annotation-region-h" /></label>
                </div>
              {/if}
            </fieldset>
          {/if}
          {#if notice?.id === row.id && notice.kind === 'invalid'}
            <p role="alert" class="rounded border border-danger/40 bg-danger/10 px-3 py-2 text-danger" data-testid="own-asset-annotation-invalid">{notice.message}</p>
          {/if}
          {#if notice?.id === row.id && notice.kind === 'failed'}
            <p role="alert" class="rounded border border-danger/40 bg-danger/10 px-3 py-2 text-danger" data-testid="own-asset-annotation-failed">
              {t('account.received.my_annotations_save_failed')}
            </p>
          {/if}
          {#if notice?.id === row.id && notice.kind === 'stale'}
            <div role="alert" class="rounded border border-border px-3 py-2" data-testid="own-asset-annotation-stale">
              <p>{t('account.received.my_annotations_stale')}</p>
              <button
                type="button"
                class="mt-2 rounded-md border border-border bg-surface px-3 py-1.5 text-sm hover:bg-state-hover disabled:opacity-50"
                onclick={reload}
                disabled={reloading}
                data-testid="own-asset-annotation-reload"
              >
                {t('account.received.my_annotations_reload')}
              </button>
            </div>
          {/if}
          <div class="flex flex-wrap gap-2">
            <button
              type="submit"
              class="rounded-md border border-border bg-surface px-4 py-2 text-sm hover:bg-state-hover disabled:opacity-50"
              disabled={saving || reloading || editor.draft.trim() === '' || notice?.kind === 'stale'}
              data-testid="own-asset-annotation-save"
            >
              {saving ? t('account.received.my_annotations_saving') : t('account.received.my_annotations_save')}
            </button>
            <button
              type="button"
              class="rounded-md border border-border bg-surface px-4 py-2 text-sm hover:bg-state-hover"
              onclick={close}
              disabled={saving}
              data-testid="own-asset-annotation-cancel"
            >
              {t('account.received.my_annotations_cancel')}
            </button>
          </div>
        </form>
      {:else if item.can_revise && !item.withdrawn && canEdit()}
        <button
          type="button"
          class="rounded-md border border-border bg-surface px-3 py-1.5 text-sm hover:bg-state-hover"
          onclick={() => open(row.id, row.viewer)}
          data-testid="own-asset-annotation-edit"
        >
          {t('account.received.my_annotations_edit')}
        </button>
      {/if}
    </div>
  {/if}
{/snippet}

<OwnContributionList {loadPage} {withdraw} {text} item="own-asset-annotation" list="own-asset-annotations" rowAction={annotation} />
