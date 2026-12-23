<!-- SPDX-License-Identifier: AGPL-3.0-only -->
<!-- Copyright (C) 2026 Kenneth Blossom -->
<script lang="ts">
  // The annotation form of one received asset version (#1578), under the
  // asset's details on its page (ReceivedAssetView), beside the comment form.
  //
  // The page renders it only for the read that authorised it (`ctx`: the
  // record's id, the account and the read's number) while that read's detail
  // says `can_annotate` and the signed-in account holds posts.comment (or
  // system.admin), and it renders a fresh instance for every read, so a
  // draft, a pending answer, a notice and a refusal never outlive the record
  // (one version), account or read they belong to. The form keeps the context
  // it was created with and asks the page (`owns`) whether that read still
  // owns the page, read now: before it starts a request and again when the
  // answer arrives. An answer for a read that no longer owns the page paints
  // nothing.
  //
  // "Send annotation" sends {body, motivation, language?, region?} (POST
  // /federation/received-assets/{id}/annotations): the text trimmed, not
  // blank and at most 4096 bytes of UTF-8, one request at a time. The target
  // (the asset, its version and original, the canvas, the studio) is the
  // server's, never the form's. A rectangle is offered only when the page
  // passes `geometry`: the verified original's own measured size, shown only
  // when its original is readable here; it is never derived from an access
  // copy or a preview, and it must lie inside that size. A 202 says the
  // annotation is recorded on this instance for asynchronous dispatch,
  // nothing more (not sent, delivered or accepted), and clears the draft. A 404 is the page's (`onGone`), a 401 the page's
  // sign-out (`onSignedOut`). A 403 closes the form and drops the draft until a
  // new read authorises it (`onCheckAgain`). A 400 keeps the draft and says
  // why. Any other failure keeps the draft for a retry the user starts.
  import { onDestroy, untrack } from 'svelte';
  import { api } from '$api/client';
  import { auth } from '$stores/auth.svelte';
  import { t } from '$stores/lang.svelte';

  type AnnotationContext = { id: string; viewer: number; read: number };
  type Motivation = 'commenting' | 'highlighting' | 'describing' | 'tagging';

  let {
    ctx,
    geometry = null,
    owns,
    onGone,
    onSignedOut,
    onCheckAgain,
  }: {
    ctx: AnnotationContext;
    geometry?: { width: number; height: number } | null;
    owns: (ctx: AnnotationContext) => boolean;
    onGone: (ctx: AnnotationContext) => void;
    onSignedOut: (ctx: AnnotationContext) => void;
    onCheckAgain: (ctx: AnnotationContext) => void;
  } = $props();

  // The read this form belongs to, and the size it was offered, fixed when
  // it is created: later changes of the page's props never retarget it.
  const bound: AnnotationContext = untrack(() => ({ id: ctx.id, viewer: ctx.viewer, read: ctx.read }));
  const size = untrack(() => (geometry && geometry.width > 0 && geometry.height > 0 ? { ...geometry } : null));

  /** The protocol's bound on the text, in UTF-8 bytes. */
  const maxBytes = 4096;
  const motivations: Motivation[] = ['commenting', 'highlighting', 'describing', 'tagging'];
  const languages = ['en', 'fr', 'es'] as const;

  let draft = $state('');
  let motivation = $state<Motivation>('commenting');
  let language = $state('');
  let marking = $state(false);
  let rx = $state(0);
  let ry = $state(0);
  let rw = $state(1);
  let rh = $state(1);
  let submitting = $state(false);
  let recorded = $state(false);
  let refused = $state(false);
  let invalid = $state<string | null>(null);
  let failed = $state<string | null>(null);
  let inFlight = false;
  let seq = 0;
  onDestroy(() => {
    seq++;
  });

  /** A select's value as one of the closed motivations (commenting otherwise). */
  function asMotivation(v: string): Motivation {
    return (motivations as string[]).includes(v) ? (v as Motivation) : 'commenting';
  }

  /** A select's value as one of the closed languages ('' for none). */
  function asLanguage(v: string): string {
    return (languages as readonly string[]).includes(v) ? v : '';
  }

  /** Whether this form's read still owns the page and the account may annotate, read now. */
  function eligibleNow(): boolean {
    return auth.user?.ref === bound.viewer && (auth.can('posts.comment') || auth.can('system.admin')) && owns(bound);
  }

  /** The rectangle to send, or null when it is not inside the offered size. */
  function region(): { x: number; y: number; w: number; h: number } | null {
    if (!size) return null;
    const [x, y, w, h] = [rx, ry, rw, rh].map(Number);
    if (![x, y, w, h].every(Number.isInteger) || x < 0 || y < 0 || w < 1 || h < 1 || x + w > size.width || y + h > size.height) {
      return null;
    }
    return { x, y, w, h };
  }

  async function submit(e: SubmitEvent): Promise<void> {
    e.preventDefault();
    if (inFlight || refused || !eligibleNow()) return;
    invalid = null;
    failed = null;
    const body = draft.trim();
    if (body === '') {
      invalid = t('account.received.annotation_required');
      return;
    }
    if (new TextEncoder().encode(body).length > maxBytes) {
      invalid = t('account.received.annotation_too_long');
      return;
    }
    let rect: { x: number; y: number; w: number; h: number } | undefined;
    if (marking && size) {
      const r = region();
      if (!r) {
        invalid = t('account.received.annotation_region_invalid');
        return;
      }
      rect = r;
    }
    inFlight = true;
    submitting = true;
    recorded = false;
    const mine = seq;
    const current = () => mine === seq && eligibleNow();
    try {
      const r = await api.POST('/federation/received-assets/{id}/annotations', {
        params: { path: { id: bound.id } },
        body: { body, motivation, ...(language ? { language } : {}), ...(rect ? { region: rect } : {}) },
      });
      if (!current()) return;
      const status = r.response?.status;
      if (status === 202) {
        draft = '';
        marking = false;
        recorded = true;
        return;
      }
      if (status === 404) {
        onGone(bound);
        return;
      }
      if (status === 401) {
        onSignedOut(bound);
        return;
      }
      if (status === 403) {
        refused = true;
        draft = '';
        return;
      }
      if (status === 400) {
        invalid = (r.error as { error?: string } | undefined)?.error ?? t('account.received.annotation_failed');
        return;
      }
      failed = t('account.received.annotation_failed');
    } catch {
      if (!current()) return;
      failed = t('account.received.annotation_failed');
    } finally {
      if (mine === seq) {
        inFlight = false;
        submitting = false;
      }
    }
  }
</script>

<section class="mb-6" aria-labelledby="received-annotation-heading" data-testid="received-annotating">
  <h3 id="received-annotation-heading" class="mb-2 text-lg font-semibold">{t('account.received.annotation_heading')}</h3>
  {#if recorded}
    <p role="status" class="mb-3 rounded border border-border px-3 py-2 text-sm" data-testid="received-annotation-recorded">
      {t('account.received.annotation_recorded')}
    </p>
  {/if}
  {#if refused}
    <div class="rounded border border-border px-3 py-2 text-sm" data-testid="received-annotation-refused">
      <p role="status">{t('account.received.annotation_refused')}</p>
      <button
        type="button"
        class="mt-2 rounded-md border border-border bg-surface px-3 py-1.5 text-sm hover:bg-state-hover"
        onclick={() => onCheckAgain(bound)}
        data-testid="received-annotation-check-again"
      >
        {t('account.received_posts.check_again')}
      </button>
    </div>
  {:else}
    <form class="space-y-2" onsubmit={submit} aria-busy={submitting} data-testid="received-annotation-form">
      <label for="received-annotation-body" class="block text-sm font-medium">{t('account.received.annotation_label')}</label>
      <textarea
        id="received-annotation-body"
        class="block min-h-24 w-full rounded-md border border-border bg-surface px-3 py-2 text-sm"
        bind:value={draft}
        disabled={submitting}
        aria-describedby="received-annotation-note"
        data-testid="received-annotation-body"
      ></textarea>
      <p id="received-annotation-note" class="text-xs text-fg-muted">{t('account.received.annotation_note')}</p>
      <div class="flex flex-wrap gap-4">
        <label class="text-sm">
          <span class="mb-1 block font-medium">{t('account.received.annotation_motivation')}</span>
          <select
            class="rounded-md border border-border bg-surface px-2 py-1.5 text-sm"
            value={motivation}
            onchange={(e) => (motivation = asMotivation(e.currentTarget.value))}
            disabled={submitting}
            data-testid="received-annotation-motivation"
          >
            {#each motivations as m (m)}
              <option value={m} selected={m === motivation}>{t(`account.received.annotation_motivation_${m}`)}</option>
            {/each}
          </select>
        </label>
        <label class="text-sm">
          <span class="mb-1 block font-medium">{t('account.received.annotation_language')}</span>
          <select
            class="rounded-md border border-border bg-surface px-2 py-1.5 text-sm"
            value={language}
            onchange={(e) => (language = asLanguage(e.currentTarget.value))}
            disabled={submitting}
            data-testid="received-annotation-language"
          >
            <option value="" selected={language === ''}>{t('account.received.annotation_language_none')}</option>
            {#each languages as l (l)}
              <option value={l} selected={l === language}>{t(`account.received.annotation_language_${l}`)}</option>
            {/each}
          </select>
        </label>
      </div>
      {#if size}
        <fieldset class="space-y-2" data-testid="received-annotation-region">
          <label class="flex items-center gap-2 text-sm">
            <input type="checkbox" bind:checked={marking} disabled={submitting} data-testid="received-annotation-region-toggle" />
            {t('account.received.annotation_region_toggle')}
          </label>
          {#if marking}
            <p id="received-annotation-region-hint" class="text-xs text-fg-muted">
              {t('account.received.annotation_region_hint', { width: String(size.width), height: String(size.height) })}
            </p>
            <div class="flex flex-wrap gap-3">
              {#each [['x', size.width - 1], ['y', size.height - 1], ['w', size.width], ['h', size.height]] as [k, max] (k)}
                <label class="text-sm">
                  <span class="mb-1 block">{t(`account.received.annotation_region_${k}`)}</span>
                  {#if k === 'x'}
                    <input type="number" class="w-24 rounded-md border border-border bg-surface px-2 py-1 text-sm" min="0" max={max} step="1" bind:value={rx} disabled={submitting} aria-describedby="received-annotation-region-hint" data-testid="received-annotation-region-x" />
                  {:else if k === 'y'}
                    <input type="number" class="w-24 rounded-md border border-border bg-surface px-2 py-1 text-sm" min="0" max={max} step="1" bind:value={ry} disabled={submitting} aria-describedby="received-annotation-region-hint" data-testid="received-annotation-region-y" />
                  {:else if k === 'w'}
                    <input type="number" class="w-24 rounded-md border border-border bg-surface px-2 py-1 text-sm" min="1" max={max} step="1" bind:value={rw} disabled={submitting} aria-describedby="received-annotation-region-hint" data-testid="received-annotation-region-w" />
                  {:else}
                    <input type="number" class="w-24 rounded-md border border-border bg-surface px-2 py-1 text-sm" min="1" max={max} step="1" bind:value={rh} disabled={submitting} aria-describedby="received-annotation-region-hint" data-testid="received-annotation-region-h" />
                  {/if}
                </label>
              {/each}
            </div>
          {/if}
        </fieldset>
      {/if}
      {#if invalid}
        <p role="alert" class="rounded border border-danger/40 bg-danger/10 px-3 py-2 text-sm text-danger" data-testid="received-annotation-invalid">
          {invalid}
        </p>
      {/if}
      {#if failed}
        <p role="alert" class="rounded border border-danger/40 bg-danger/10 px-3 py-2 text-sm text-danger" data-testid="received-annotation-error">
          {failed}
        </p>
      {/if}
      <button
        type="submit"
        class="rounded-md border border-border bg-surface px-4 py-2 text-sm hover:bg-state-hover disabled:opacity-50"
        disabled={submitting || draft.trim() === ''}
        data-testid="received-annotation-submit"
      >
        {submitting ? t('account.received.annotation_sending') : t('account.received.annotation_submit')}
      </button>
    </form>
  {/if}
</section>
