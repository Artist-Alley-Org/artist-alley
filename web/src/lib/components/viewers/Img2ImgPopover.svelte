<!-- SPDX-License-Identifier: AGPL-3.0-only -->
<!-- Copyright (C) 2026 Kenneth Blossom -->
<script lang="ts">
  /* Phase 1.14.E-1 — "Generate variation (AI)", the img2img form.

     #1828 moved the TRIGGER off the image canvas: it is an item in the
     viewer header's More menu (ViewerMenuBar `onGenerateVariation`), so
     the artwork is unobstructed until someone asks for the tool. This
     component is now only the form, in the shared Modal, opened by the
     host through `open`. It lives OUTSIDE the More dropdown on purpose:
     Menu closes on any item click, and a form inside it would be torn
     down mid-prompt. Modal brings the portal (top layer when the viewer
     is maximized), the focus trap, Escape, and focus restore to the
     menu trigger the item came from (#1287).

     Still owns the prompt, the async-job lifecycle, status feedback and
     the redirect on success, unchanged. Dismissing the form does not
     stop a job that is polling: the host keeps this mounted per asset
     (keyed on the asset id), and the timer is cleared when the asset
     changes and this is destroyed, so a late result can never navigate
     away from an asset the viewer has already left. */

  import { onDestroy } from 'svelte';
  import { api } from '$api/client';
  import { t } from '$stores/lang.svelte';
  import { goto } from '$app/navigation';
  import Modal from '$components/Modal.svelte';

  interface Props {
    /** Source asset id — what the variation derives from. */
    assetId: string;
    /** Whether the form is showing. The host opens it from More; the
        form closes itself on Cancel or Escape. */
    open?: boolean;
    /** Optional callback fired when a derivative asset id is
        known. Default behaviour navigates to the new asset; hosts
        can override (e.g. swap the carousel position). */
    onDerivative?: (id: string) => void;
  }

  let { assetId, open = $bindable(false), onDerivative }: Props = $props();

  /* UI state */
  let prompt = $state('');
  let status: 'idle' | 'submitting' | 'polling' | 'done' | 'error' = $state('idle');
  let error = $state<string | null>(null);
  let jobId = $state<string | null>(null);
  let pollTimer: ReturnType<typeof setTimeout> | null = null;
  /** The asset a submitted job belongs to, and whether this instance is
   *  still alive. A poll that resolves after either changes does
   *  nothing: no state update, no navigation. */
  let jobAssetId: string | null = null;
  let destroyed = false;

  onDestroy(() => {
    destroyed = true;
    if (pollTimer) clearTimeout(pollTimer);
    pollTimer = null;
  });

  // A fresh open starts without the previous error.
  $effect(() => {
    if (open) error = null;
  });

  function close() {
    open = false;
  }

  async function submit(e: Event) {
    e.preventDefault();
    if (status === 'submitting' || status === 'polling') return;
    if (!prompt.trim()) {
      error = t('aiedit.img2img.prompt_required');
      return;
    }
    status = 'submitting';
    error = null;
    jobAssetId = assetId;
    try {
      const { data, error: apiErr, response } = await api.POST(
        '/assets/{id}/edit/img2img',
        {
          params: { path: { id: assetId } },
          body: { prompt: prompt.trim() },
        }
      );
      // The asset changed (this instance is gone) while the request was
      // in flight: nothing here is this screen's to update.
      if (destroyed) return;
      if (apiErr) {
        const code = response?.status ?? 0;
        const msg = (apiErr as { error?: string }).error ?? '';
        error = explainError(code, msg);
        status = 'error';
        return;
      }
      jobId = data?.job_id ?? null;
      status = 'polling';
      schedulePoll();
    } catch (e) {
      if (destroyed) return;
      error = (e as Error).message;
      status = 'error';
    }
  }

  function schedulePoll() {
    if (destroyed) return;
    if (pollTimer) clearTimeout(pollTimer);
    pollTimer = setTimeout(() => { void poll(); }, 2000);
  }

  async function poll() {
    if (!jobId) return;
    const { data, error: apiErr } = await api.GET('/jobs/{id}', {
      params: { path: { id: jobId } },
    });
    // The viewer moved on (or this instance went away) while the request
    // was in flight: the result is no longer this screen's to act on.
    if (destroyed || jobAssetId !== assetId) return;
    if (apiErr || !data) {
      // Transient — keep polling, give up after ~5 minutes
      // wall-clock. The job worker's own retry policy handles
      // bridge transient errors; we just observe.
      schedulePoll();
      return;
    }
    const state = (data as { state?: string }).state ?? '';
    switch (state) {
      case 'done': {
        status = 'done';
        const result = (data as { result?: { derivative_asset_id?: string } }).result;
        const derivID = result?.derivative_asset_id;
        if (derivID) {
          if (onDerivative) {
            onDerivative(derivID);
          } else {
            void goto(`/assets/${derivID}`);
          }
        }
        return;
      }
      case 'failed':
      case 'failed_terminal':
      case 'failed_max_attempts':
        status = 'error';
        error = (data as { last_error?: string }).last_error ?? t('aiedit.img2img.job_failed');
        return;
      default:
        // queued / running / etc.
        schedulePoll();
    }
  }

  function explainError(code: number, msg: string): string {
    switch (code) {
      case 401: return t('aiedit.img2img.err_unauth');
      case 403: return t('aiedit.img2img.err_forbidden');
      case 404: return t('aiedit.img2img.err_not_found');
      case 409: return t('aiedit.img2img.err_server_not_configured');
      case 422: return t('aiedit.img2img.err_not_image');
      default:  return msg || t('aiedit.img2img.err_generic');
    }
  }
</script>

<!-- fullscreenAware: the viewer's Fullscreen button makes its container
     the browser's fullscreen element, and the form must render inside it
     there (#1828). -->
<Modal title={t('aiedit.img2img.heading')} {open} onclose={close} panelClass="max-w-md" fullscreenAware>
  <form class="img2img-form" onsubmit={submit} data-testid="img2img-form">
    <p class="hint">{t('aiedit.img2img.hint')}</p>

    <label class="block">
      <span class="label">{t('aiedit.img2img.prompt_label')}</span>
      <textarea
        bind:value={prompt}
        rows="3"
        maxlength="2000"
        placeholder={t('aiedit.img2img.prompt_placeholder')}
        disabled={status === 'submitting' || status === 'polling'}
      ></textarea>
    </label>

    {#if error}
      <p role="alert" class="error">{error}</p>
    {/if}

    {#if status === 'polling'}
      <p class="status">{t('aiedit.img2img.status_polling')}</p>
    {:else if status === 'done'}
      <p class="status-ok">{t('aiedit.img2img.status_done')}</p>
    {/if}

    <div class="row">
      <button type="button" class="ghost" onclick={close}>
        {t('common.cancel')}
      </button>
      <button
        type="submit"
        class="primary"
        disabled={status === 'submitting' || status === 'polling' || status === 'done'}
      >
        {#if status === 'submitting'}{t('aiedit.img2img.btn_submitting')}
        {:else if status === 'polling'}{t('aiedit.img2img.btn_polling')}
        {:else}{t('aiedit.img2img.btn_submit')}{/if}
      </button>
    </div>
  </form>
</Modal>

<style>
  .img2img-form {
    display: flex;
    flex-direction: column;
    gap: 0.5rem;
  }
  .hint { margin: 0; font-size: 0.8rem; color: var(--color-fg-muted); }
  .label { display: block; font-size: 0.75rem; color: var(--color-fg-muted); margin-bottom: 0.25rem; }
  textarea {
    width: 100%;
    padding: 0.375rem 0.5rem;
    border: 1px solid var(--color-border);
    border-radius: 0.25rem;
    background: var(--color-surface);
    color: var(--color-fg);
    font-size: 0.875rem;
    resize: vertical;
  }
  textarea:disabled { opacity: 0.6; cursor: not-allowed; }
  .error {
    margin: 0;
    padding: 0.375rem 0.5rem;
    background: var(--color-danger-container);
    color: var(--color-danger);
    border: 1px solid var(--color-danger);
    border-radius: 0.25rem;
    font-size: 0.7rem;
  }
  .status, .status-ok {
    margin: 0;
    font-size: 0.7rem;
    color: var(--color-fg-muted);
  }
  .status-ok { color: var(--color-success); }
  .row {
    display: flex;
    justify-content: flex-end;
    gap: 0.375rem;
  }
  .ghost, .primary {
    padding: 0.375rem 0.75rem;
    border-radius: 0.375rem;
    font-size: 0.875rem;
    cursor: pointer;
  }
  .ghost {
    border: 1px solid var(--color-border);
    background: transparent;
    color: var(--color-fg);
  }
  .ghost:disabled { opacity: 0.5; cursor: not-allowed; }
  .primary {
    border: 1px solid var(--color-accent);
    background: var(--color-accent);
    color: var(--color-on-accent, white);
  }
  .primary:disabled { opacity: 0.5; cursor: not-allowed; }
</style>
