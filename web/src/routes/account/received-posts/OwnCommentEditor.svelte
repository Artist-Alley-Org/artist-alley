<!-- SPDX-License-Identifier: AGPL-3.0-only -->
<!-- Copyright (C) 2026 Kenneth Blossom -->
<script lang="ts">
  // The editor of one of the signed-in account's own comments on a post
  // another studio shared here (#1608), under its row on My comments.
  //
  // "Edit comment" is offered only to an account holding posts.comment (or
  // system.admin), as the API requires. Opening it reads that comment's
  // current text (GET /federation/received-post-contributions/comments/{id},
  // the newest edit or the posted text), and only an authorised 200 puts it
  // in the textarea. "Save edit" sends just {body} (PATCH, the same path):
  // trimmed, not blank and at most 10000 characters (code points, as the
  // server counts them), one save at a time. A 204 closes the editor with
  // "Edit recorded", the local result only: it promises no delivery to the
  // other studio. A 401, 403 or 404 (the comment no longer editable here:
  // access ended or changed, or it was retracted) closes the editor and
  // drops the text it showed; the row's own retraction is unaffected. Any
  // other failure keeps what is there and offers a retry.
  //
  // It belongs to the account the list was loaded for (viewer), while that
  // account may edit (posts.comment or system.admin): an action is sent only
  // while both still hold, a change of account or a loss of that capability
  // closes the editor and drops its text at once, and an answer for an
  // earlier opening, account, eligibility or a removed row is dropped. Once
  // eligible again, only a new opening reads the text again.
  //
  // `kind` names which contribution the row is, fixed when the editor is
  // created: 'post' (the default, My comments of received posts) reads and
  // edits through /federation/received-post-contributions/comments/{id};
  // 'asset' (My comments of received assets, #1608) through
  // /federation/received-asset-contributions/comments/{id}. Each kind only
  // ever calls its own typed path, so an edit can never go to the other.
  import { untrack } from 'svelte';
  import { api } from '$api/client';
  import { auth } from '$stores/auth.svelte';
  import { t } from '$stores/lang.svelte';

  let { id, viewer, kind = 'post' }: { id: string; viewer: number; kind?: 'post' | 'asset' } = $props();

  // Fixed for this editor's life: a later prop change never retargets it.
  const target: 'post' | 'asset' = untrack(() => kind);

  /** The server's bound on a comment body, in code points (runes). */
  const maxBody = 10000;

  let editing = $state(false);
  let loading = $state(false);
  let saving = $state(false);
  let draft = $state('');
  // A transient failure, offered with a retry: 'load' or 'save'.
  let failed = $state<'load' | 'save' | null>(null);
  // A body the server would refuse, caught before sending.
  let invalid = $state<string | null>(null);
  // The comment can no longer be edited here (401, 403, 404).
  let unavailable = $state(false);
  // Set by the last save's 204.
  let recorded = $state(false);
  // Set synchronously when a request starts, so a second one in the same
  // tick cannot start another.
  let inFlight = false;
  // Bumped by every opening, close, change of account and unmount; an
  // answer for any other is dropped.
  let seq = 0;

  /** Whether the signed-in account is still `viewer` and may edit, read now. */
  function eligibleNow(): boolean {
    return auth.user?.ref === viewer && (auth.can('posts.comment') || auth.can('system.admin'));
  }

  const canEdit = $derived(auth.user?.ref === viewer && (auth.can('posts.comment') || auth.can('system.admin')));

  /** Whether an answer for view `mine` may still write: same opening, same eligible account. */
  function isCurrent(mine: number): boolean {
    return mine === seq && eligibleNow();
  }

  /** Keep nothing of the editor: no text, no pending answer. */
  function reset(): void {
    seq++;
    editing = false;
    loading = false;
    saving = false;
    draft = '';
    failed = null;
    invalid = null;
    inFlight = false;
  }

  // A change of account, or of this account's capability to edit, closes the
  // editor and drops its text and any pending answer at once; an unmount
  // (the row retracted, the list reloaded) drops any late answer. Keyed on
  // the eligibility as a boolean: a new user object of the same eligible
  // account changes nothing.
  $effect(() => {
    if (!canEdit) {
      reset();
      unavailable = false;
      recorded = false;
    }
    return () => {
      seq++;
    };
  });

  /** The comment is not editable here any more: close and drop its text. */
  function refuse(): void {
    reset();
    unavailable = true;
  }

  async function open(): Promise<void> {
    if (inFlight || !eligibleNow()) return;
    reset();
    unavailable = false;
    recorded = false;
    inFlight = true;
    loading = true;
    const mine = seq;
    try {
      const r =
        target === 'asset'
          ? await api.GET('/federation/received-asset-contributions/comments/{id}', { params: { path: { id } } })
          : await api.GET('/federation/received-post-contributions/comments/{id}', { params: { path: { id } } });
      if (!isCurrent(mine)) return;
      const status = r.response?.status;
      if (status === 200 && typeof r.data?.body === 'string') {
        draft = r.data.body;
        editing = true;
        return;
      }
      if (status === 401 || status === 403 || status === 404) {
        refuse();
        return;
      }
      failed = 'load';
    } catch {
      if (!isCurrent(mine)) return;
      failed = 'load';
    } finally {
      if (mine === seq) {
        inFlight = false;
        loading = false;
      }
    }
  }

  async function save(): Promise<void> {
    if (inFlight || !editing || !eligibleNow()) return;
    invalid = null;
    failed = null;
    const body = draft.trim();
    if (body === '') {
      invalid = t('account.received_posts.my_comments_edit_required');
      return;
    }
    if ([...body].length > maxBody) {
      invalid = t('account.received_posts.my_comments_edit_too_long');
      return;
    }
    inFlight = true;
    saving = true;
    const mine = seq;
    try {
      const r =
        target === 'asset'
          ? await api.PATCH('/federation/received-asset-contributions/comments/{id}', { params: { path: { id } }, body: { body } })
          : await api.PATCH('/federation/received-post-contributions/comments/{id}', { params: { path: { id } }, body: { body } });
      if (!isCurrent(mine)) return;
      const status = r.response?.status;
      if (status === 204) {
        reset();
        recorded = true;
        return;
      }
      if (status === 401 || status === 403 || status === 404) {
        refuse();
        return;
      }
      if (status === 400) {
        invalid = (r.error as { error?: string } | undefined)?.error ?? t('account.received_posts.my_comments_edit_save_failed');
        return;
      }
      failed = 'save';
    } catch {
      if (!isCurrent(mine)) return;
      failed = 'save';
    } finally {
      if (mine === seq) {
        inFlight = false;
        saving = false;
      }
    }
  }

  function cancel(): void {
    reset();
  }

  function retry(): void {
    if (failed === 'save') void save();
    else void open();
  }

  const fieldId = $derived(`own-received-comment-${id}-edit`);
</script>

{#if canEdit || editing || unavailable || recorded}
  <div class="mt-2" data-testid="own-received-comment-editor">
    {#if editing}
      <form
        class="space-y-2"
        aria-busy={saving}
        onsubmit={(e) => {
          e.preventDefault();
          void save();
        }}
      >
        <label class="block text-sm font-medium" for={fieldId}>{t('account.received_posts.comment_label')}</label>
        <textarea
          id={fieldId}
          class="w-full rounded-md border border-border bg-surface px-3 py-2 text-sm"
          rows="4"
          bind:value={draft}
          disabled={saving}
          data-testid="own-received-comment-edit-body"
        ></textarea>
        <div class="flex flex-wrap items-center gap-2">
          <button
            type="submit"
            class="rounded-md border border-border bg-surface px-3 py-1.5 text-sm hover:bg-state-hover disabled:opacity-50"
            disabled={saving}
            data-testid="own-received-comment-edit-save"
          >
            {saving ? t('account.received_posts.like_sending') : t('account.received_posts.my_comments_edit_save')}
          </button>
          <button
            type="button"
            class="rounded-md border border-border bg-surface px-3 py-1.5 text-sm hover:bg-state-hover disabled:opacity-50"
            disabled={saving}
            onclick={cancel}
            data-testid="own-received-comment-edit-cancel"
          >
            {t('common.cancel')}
          </button>
        </div>
      </form>
    {:else if canEdit}
      <button
        type="button"
        class="rounded-md border border-border bg-surface px-3 py-1.5 text-sm hover:bg-state-hover disabled:opacity-50"
        disabled={loading}
        aria-busy={loading}
        onclick={open}
        data-testid="own-received-comment-edit"
      >
        {loading ? t('common.loading') : t('account.received_posts.my_comments_edit')}
      </button>
    {/if}
    {#if invalid}
      <p role="alert" class="mt-2 text-sm text-danger" data-testid="own-received-comment-edit-invalid">{invalid}</p>
    {/if}
    {#if failed}
      <div class="mt-2 flex flex-wrap items-center gap-2">
        <p role="alert" class="text-sm text-danger" data-testid="own-received-comment-edit-error">
          {failed === 'load'
            ? t('account.received_posts.my_comments_edit_load_failed')
            : t('account.received_posts.my_comments_edit_save_failed')}
        </p>
        <button
          type="button"
          class="rounded-md border border-border bg-surface px-3 py-1.5 text-sm hover:bg-state-hover"
          onclick={retry}
          data-testid="own-received-comment-edit-retry"
        >
          {t('account.received_posts.like_retry')}
        </button>
      </div>
    {/if}
    {#if unavailable}
      <p role="status" class="mt-2 text-sm text-fg-muted" data-testid="own-received-comment-edit-unavailable">
        {t('account.received_posts.my_comments_edit_unavailable')}
      </p>
    {/if}
    {#if recorded}
      <p role="status" class="mt-2 rounded border border-border px-3 py-2 text-sm" data-testid="own-received-comment-edit-recorded">
        {t('account.received_posts.my_comments_edit_recorded')}
      </p>
    {/if}
  </div>
{/if}
