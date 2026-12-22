<!-- SPDX-License-Identifier: AGPL-3.0-only -->
<!-- Copyright (C) 2026 Kenneth Blossom -->
<script lang="ts">
  // The top-level comment form of one received asset (#1608), under the
  // asset's details on its page (ReceivedAssetView).
  //
  // The page renders it only for the read that authorised it (`ctx`: the
  // record's id, the account and the read's number) while that read's detail
  // says `can_comment` and the signed-in account holds posts.comment (or
  // system.admin), and it renders a fresh instance for every read, so a
  // draft, a pending answer, a notice and a refusal never outlive the
  // record, account or read they belong to. The form keeps the context it
  // was created with, even while the page's props are already changing, and
  // asks the page (`owns`) whether that read still owns the page, read now:
  // before it starts a request and again when the answer arrives. A request
  // is only ever for that record and account, and an answer for a read that
  // no longer owns the page paints nothing and neither hides nor reloads.
  //
  // "Post comment" sends just {body} (POST
  // /federation/received-assets/{id}/comments): trimmed, not blank and at
  // most 10000 characters (code points, as the server counts them), one at a
  // time, and only while the same account is still signed in and may
  // comment. A 201 says the comment is recorded here for delivery to the
  // studio that shared the asset, nothing more, and clears the draft. A 404
  // (the asset is no longer available to this account) is the page's: it
  // hides the record at once and reads it again once (`onGone`). A 401 is
  // the page's sign-out (`onSignedOut`). A 403 closes the form and drops the
  // draft until a new read authorises it ("Check again" asks the page for
  // that read, `onCheckAgain`). Any other failure keeps the draft for a retry
  // the user starts. Comments on assets take no replies here, and no other
  // comments are shown.
  import { onDestroy, untrack } from 'svelte';
  import { api } from '$api/client';
  import { auth } from '$stores/auth.svelte';
  import { t } from '$stores/lang.svelte';

  type CommentContext = { id: string; viewer: number; read: number };

  let {
    ctx,
    owns,
    onGone,
    onSignedOut,
    onCheckAgain,
  }: {
    ctx: CommentContext;
    owns: (ctx: CommentContext) => boolean;
    onGone: (ctx: CommentContext) => void;
    onSignedOut: (ctx: CommentContext) => void;
    onCheckAgain: (ctx: CommentContext) => void;
  } = $props();

  // The read this form belongs to, fixed when it is created: later changes
  // of the page's props never retarget it.
  const bound: CommentContext = untrack(() => ({ id: ctx.id, viewer: ctx.viewer, read: ctx.read }));

  /** The server's bound on a comment body, in code points (runes). */
  const maxBody = 10000;

  let draft = $state('');
  let submitting = $state(false);
  let recorded = $state(false);
  let refused = $state(false);
  let invalid = $state<string | null>(null);
  let failed = $state<string | null>(null);
  // Set synchronously when a request starts, so a second one in the same
  // tick cannot start another.
  let inFlight = false;
  // Bumped when the form is replaced or closed; an answer for any other is dropped.
  let seq = 0;
  onDestroy(() => {
    seq++;
  });

  /** Whether this form's read still owns the page and the account may comment, read now. */
  function eligibleNow(): boolean {
    return auth.user?.ref === bound.viewer && (auth.can('posts.comment') || auth.can('system.admin')) && owns(bound);
  }

  async function submit(e: SubmitEvent): Promise<void> {
    e.preventDefault();
    if (inFlight || refused || !eligibleNow()) return;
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
    submitting = true;
    recorded = false;
    const mine = seq;
    // The answer is this form's only while the form is the same and its read
    // still owns the page, read when the answer arrives.
    const current = () => mine === seq && eligibleNow();
    try {
      const r = await api.POST('/federation/received-assets/{id}/comments', {
        params: { path: { id: bound.id } },
        body: { body },
      });
      if (!current()) return;
      const status = r.response?.status;
      if (status === 201) {
        draft = '';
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
      failed = (r.error as { error?: string } | undefined)?.error ?? t('account.received_posts.comment_failed');
    } catch {
      if (!current()) return;
      failed = t('account.received_posts.comment_failed');
    } finally {
      if (mine === seq) {
        inFlight = false;
        submitting = false;
      }
    }
  }
</script>

<section class="mb-6" aria-labelledby="received-comment-heading" data-testid="received-commenting">
  <h3 id="received-comment-heading" class="mb-2 text-lg font-semibold">{t('account.received_posts.comment_heading')}</h3>
  {#if recorded}
    <p role="status" class="mb-3 rounded border border-border px-3 py-2 text-sm" data-testid="received-comment-recorded">
      {t('account.received.comment_recorded')}
    </p>
  {/if}
  {#if refused}
    <div class="rounded border border-border px-3 py-2 text-sm" data-testid="received-comment-refused">
      <p role="status">{t('account.received.comment_refused')}</p>
      <button
        type="button"
        class="mt-2 rounded-md border border-border bg-surface px-3 py-1.5 text-sm hover:bg-state-hover"
        onclick={() => onCheckAgain(bound)}
        data-testid="received-comment-check-again"
      >
        {t('account.received_posts.check_again')}
      </button>
    </div>
  {:else}
    <form class="space-y-2" onsubmit={submit} aria-busy={submitting} data-testid="received-comment-form">
      <label for="received-comment-body" class="block text-sm font-medium">{t('account.received_posts.comment_label')}</label>
      <textarea
        id="received-comment-body"
        class="block min-h-24 w-full rounded-md border border-border bg-surface px-3 py-2 text-sm"
        bind:value={draft}
        disabled={submitting}
        aria-describedby="received-comment-note"
        data-testid="received-comment-body"
      ></textarea>
      <p id="received-comment-note" class="text-xs text-fg-muted">{t('account.received.comment_note')}</p>
      {#if invalid}
        <p role="alert" class="rounded border border-danger/40 bg-danger/10 px-3 py-2 text-sm text-danger" data-testid="received-comment-invalid">
          {invalid}
        </p>
      {/if}
      {#if failed}
        <p role="alert" class="rounded border border-danger/40 bg-danger/10 px-3 py-2 text-sm text-danger" data-testid="received-comment-error">
          {failed}
        </p>
      {/if}
      <button
        type="submit"
        class="rounded-md border border-border bg-surface px-4 py-2 text-sm hover:bg-state-hover disabled:opacity-50"
        disabled={submitting || draft.trim() === ''}
        data-testid="received-comment-submit"
      >
        {submitting ? t('account.received_posts.comment_sending') : t('account.received_posts.comment_submit')}
      </button>
    </form>
  {/if}
</section>
