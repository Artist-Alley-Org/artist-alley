<!-- SPDX-License-Identifier: AGPL-3.0-only -->
<!-- Copyright (C) 2026 Kenneth Blossom -->
<script lang="ts">
  // One post another studio shared with this instance for conversation
  // (#1608), by its local received id.
  //
  // GET /federation/received-posts/{id} answers only while the caller may
  // read the post (the rule is evaluated on every request); anything else
  // is the same 404, shown as "not available" with nothing of the post.
  // The conversation is shown only when the server says it is visible
  // (`conversation_visible`): both the share the post arrived under and
  // the share in effect now allow commenting. Otherwise `comments` is
  // empty and the page says the share doesn't include the conversation.
  // With a visible conversation the server also sends
  // `conversation_like_count`: how many people of the sharing studio have
  // a Like of the post in effect under that same share (zero included),
  // shown as a number next to the conversation and never naming anyone.
  // It does not include the caller's own Like below. A view-only answer
  // omits it and nothing is shown.
  // Every title, description, author and comment is the sending studio's
  // text and is rendered as plain text; nothing links to the sending
  // studio.
  //
  // The comment form (POST /federation/received-posts/{id}/comments) is
  // rendered only for a signed-in account that holds `posts.comment`, on a
  // post whose conversation is visible and which takes comments. A 201
  // means the comment is RECORDED here for asynchronous delivery to the
  // studio that shared the post: the page says so, does not claim it
  // arrived, and does not add it to the conversation shown. One
  // submission at a time: the button is disabled while one is in flight
  // and a second submit is ignored.
  //
  // A refused comment fails closed:
  //   404  the post is no longer readable: the post, the conversation,
  //        the draft and any notice are cleared and the page shows "not
  //        available";
  //   401  the session no longer grants access: the post, the
  //        conversation, the draft and any notice are cleared AT ONCE and
  //        the signed-out view is shown; nothing is read again;
  //   403  commenting is no longer authorised: the conversation already
  //        shown is withheld AT ONCE and the form closes, then the post is
  //        read again. Only that read, if it succeeds, shows a
  //        conversation again, and only the one it authorises: a view-only
  //        answer shows none, a 404 or 401 clears the post as above, and a
  //        failed read leaves the conversation withheld;
  //   409  the post takes no comments: the form closes with that notice.
  //        Reading is not refused, so the conversation stays and nothing
  //        is read again.
  // A closed form reopens only when the user asks ("Check again"), which
  // clears the view and reads the post afresh. Nothing is retried in the
  // background.
  //
  // The caller's own Like (GET, POST and DELETE
  // /federation/received-posts/{id}/like) is read after the post, for the
  // same id and account, and only while the post is readable: the server
  // reads the Like state only once the post's read rule allows it. It is
  // the caller's own state, apart from the sharing studio's count above,
  // and is shown by the action it offers: "Like" to an account holding
  // `posts.like`, and "Withdraw like" for a recorded Like whatever the account's
  // capabilities, while the post is shown. Neither depends on the
  // conversation being visible. A state read that fails offers only a
  // retry of that read, for the post shown: it leaves the post, the
  // conversation and a comment draft as they are.
  // The page shows the new state only after the 204, and says the Like or
  // its withdrawal is RECORDED here for asynchronous delivery, not that it
  // arrived. One Like action at a time; a 404 or 401 clears the post as
  // for a comment; a 403 closes the Like action and reads the state again;
  // any other failure reads the state again, since the outcome is unknown.
  //
  // Every read and every submission is bound to the route id and the
  // signed-in account it started for, and the form only submits for the
  // id and account the shown post was loaded for. Both are compared with
  // the CURRENT id and account when a submit is attempted and when any
  // answer arrives, so the result does not depend on when Svelte runs the
  // effect below: a submit for a stale route or account is not sent, and
  // a late read or submission result for an earlier id or account is
  // dropped. The effect itself still clears everything shown at once on
  // either change, including a draft, a recorded notice and a refusal.
  import { untrack } from 'svelte';
  import { api } from '$api/client';
  import type { components } from '$api/schema';
  import { auth } from '$stores/auth.svelte';
  import { t } from '$stores/lang.svelte';

  type ReceivedPostDetail = components['schemas']['ReceivedPostDetail'];
  type LikeState = components['schemas']['PostLikeState'];
  type CommentCreated = components['schemas']['ReceivedPostCommentCreated'];
  type Refusal = 'forbidden' | 'disabled';

  let { id }: { id: string } = $props();

  let detail = $state<ReceivedPostDetail | null>(null);
  let loading = $state(true);
  let missing = $state(false);
  let signedOut = $state(false);
  let error = $state<string | null>(null);

  let draft = $state('');
  let submitting = $state(false);
  let recorded = $state<CommentCreated | null>(null);
  let refusal = $state<Refusal | null>(null);
  let submitError = $state<string | null>(null);
  // True from a refused comment (403) until a read authorises what to show:
  // the conversation already on the page is not shown meanwhile.
  let withheld = $state(false);

  // The caller's own Like state for the shown post: known only after its
  // read answered 200 for this id and account.
  let liked = $state(false);
  let likeLoaded = $state(false);
  let likeLoadFailed = $state(false);
  let likeBusy = $state(false);
  let likeNotice = $state<'liked' | 'withdrawn' | null>(null);
  let likeError = $state<string | null>(null);
  // Set by a 403 on Like: the account can no longer like, so the action
  // stays closed until the post is read afresh.
  let likeRefused = $state(false);
  // Set synchronously when a Like action starts.
  let likeInFlight = false;
  // A retry of a failed Like state read is running (shown on its button);
  // set synchronously with likeReading, so a second retry is not started.
  let likeRetrying = $state(false);
  let likeReading = false;

  // The route id and account the shown post was read for.
  let loadedId: string | null = null;
  let loadedViewer: number | null = null;

  // The current view's number: bumped by every (re)load and every change
  // of id or account.
  let seq = 0;
  // Set synchronously when a submission starts, so a second submit in the
  // same tick cannot start another request.
  let inFlight = false;

  function currentViewer(): number | null {
    return auth.user?.ref ?? null;
  }

  /** Whether an answer for view `mine`, id `want` and account `who` may still write. */
  function isCurrent(mine: number, want: string, who: number | null): boolean {
    return mine === seq && want === id && who === currentViewer();
  }

  /** isCurrent, and the post it was for is still the one shown. */
  function stillShown(mine: number, want: string, who: number | null): boolean {
    return isCurrent(mine, want, who) && loadedId === want && loadedViewer === who;
  }

  const viewer = $derived(auth.user?.ref ?? null);

  $effect(() => {
    const want = id;
    const who = viewer;
    untrack(() => void open(want, who));
    return () => {
      seq++;
    };
  });

  /** Drop everything shown for the previous post or account, then read. */
  async function open(want: string, who: number | null): Promise<void> {
    const mine = ++seq;
    detail = null;
    loadedId = null;
    loadedViewer = null;
    missing = false;
    signedOut = false;
    error = null;
    draft = '';
    submitting = false;
    inFlight = false;
    recorded = null;
    refusal = null;
    submitError = null;
    withheld = false;
    clearLike();
    likeBusy = false;
    likeInFlight = false;
    likeRetrying = false;
    likeReading = false;
    loading = true;
    if (who === null) {
      signedOut = true;
      loading = false;
      return;
    }
    await read(want, who, mine, false);
  }

  /** Keep nothing of the caller's Like state for the post. */
  function clearLike(): void {
    liked = false;
    likeLoaded = false;
    likeLoadFailed = false;
    likeNotice = null;
    likeError = null;
    likeRefused = false;
  }

  /** Keep nothing of the post, its conversation, the Like state or a comment in progress. */
  function clearPost(): void {
    clearLike();
    detail = null;
    loadedId = null;
    loadedViewer = null;
    draft = '';
    recorded = null;
    refusal = null;
    submitError = null;
    withheld = false;
    error = null;
  }

  /** The post is not (or no longer) readable. */
  function forget(): void {
    clearPost();
    signedOut = false;
    missing = true;
  }

  /** The session no longer grants access to anything here. */
  function signOutView(): void {
    clearPost();
    missing = false;
    signedOut = true;
  }

  /**
   * Read the post for view `mine`. `quiet` is the recheck after a refused
   * comment: the post's own details stay shown while it runs, the
   * conversation stays withheld, and only a successful answer shows one.
   */
  async function read(want: string, who: number, mine: number, quiet: boolean): Promise<void> {
    try {
      const r = await api.GET('/federation/received-posts/{id}', {
        params: { path: { id: want } },
      });
      if (!isCurrent(mine, want, who)) return;
      if (r.response?.status === 404) {
        forget();
        return;
      }
      if (r.response?.status === 401) {
        signOutView();
        return;
      }
      if (r.error || !r.data) {
        if (!quiet) error = (r.error as { error?: string } | undefined)?.error ?? t('common.failed_to_load');
        return;
      }
      detail = r.data as ReceivedPostDetail;
      loadedId = want;
      loadedViewer = who;
      withheld = false;
      if (!quiet) void loadLike(want, who, mine);
    } catch (e) {
      if (!isCurrent(mine, want, who)) return;
      if (!quiet) error = e instanceof Error ? e.message : t('common.failed_to_load');
    } finally {
      if (!quiet && isCurrent(mine, want, who)) loading = false;
    }
  }

  /**
   * Read the caller's own Like state for the shown post. A 404 or 401
   * clears the post; any other failure leaves the state unknown, with no
   * Like action offered.
   */
  async function loadLike(want: string, who: number, mine: number): Promise<void> {
    try {
      const r = await api.GET('/federation/received-posts/{id}/like', {
        params: { path: { id: want } },
      });
      if (!stillShown(mine, want, who)) return;
      const status = r.response?.status;
      if (status === 404) {
        forget();
        return;
      }
      if (status === 401) {
        signOutView();
        return;
      }
      if (status !== 200 || !r.data) {
        likeUnknown();
        return;
      }
      liked = (r.data as LikeState).liked === true;
      likeLoaded = true;
      likeLoadFailed = false;
    } catch {
      if (stillShown(mine, want, who)) likeUnknown();
    }
  }

  /** The caller's Like state could not be read: offer no Like action. */
  function likeUnknown(): void {
    liked = false;
    likeLoaded = false;
    likeLoadFailed = true;
  }

  /**
   * Read the caller's Like state again after a failed read, for the post
   * shown, as read for this id and this account. Nothing else is cleared
   * or read: the post, its conversation and a comment draft stay. A second
   * retry while one runs does nothing.
   */
  async function retryLike(): Promise<void> {
    if (likeReading || likeInFlight) return;
    const want = id;
    const who = currentViewer();
    if (who === null || detail === null || loadedId !== want || loadedViewer !== who) return;
    const mine = seq;
    likeReading = true;
    likeRetrying = true;
    try {
      await loadLike(want, who, mine);
    } finally {
      if (isCurrent(mine, want, who)) {
        likeReading = false;
        likeRetrying = false;
      }
    }
  }

  const canLike = $derived(auth.user !== null && auth.can('posts.like') && !likeRefused);

  /** Like the shown post, or withdraw the caller's recorded Like of it. */
  async function toggleLike(): Promise<void> {
    if (likeInFlight || !likeLoaded) return;
    const want = id;
    const who = currentViewer();
    // Only for the post shown, as read for this id and this account.
    if (who === null || detail === null || loadedId !== want || loadedViewer !== who) return;
    const withdraw = liked;
    if (!withdraw && !canLike) return;
    likeInFlight = true;
    likeBusy = true;
    likeNotice = null;
    likeError = null;
    const mine = seq;
    const params = { params: { path: { id: want } } };
    try {
      const r = withdraw
        ? await api.DELETE('/federation/received-posts/{id}/like', params)
        : await api.POST('/federation/received-posts/{id}/like', params);
      if (!stillShown(mine, want, who)) return;
      const status = r.response?.status;
      if (status === 204) {
        liked = !withdraw;
        likeNotice = withdraw ? 'withdrawn' : 'liked';
        return;
      }
      if (status === 404) {
        forget();
        return;
      }
      if (status === 401) {
        signOutView();
        return;
      }
      if (status === 403) {
        likeRefused = true;
      } else {
        likeError = t('account.received_posts.like_failed');
      }
      await loadLike(want, who, mine);
    } catch {
      if (!stillShown(mine, want, who)) return;
      likeError = t('account.received_posts.like_failed');
      await loadLike(want, who, mine);
    } finally {
      if (isCurrent(mine, want, who)) {
        likeInFlight = false;
        likeBusy = false;
      }
    }
  }

  const likeShown = $derived(likeLoadFailed || (likeLoaded && (liked || canLike || likeRefused || likeNotice !== null)));

  const canComment = $derived(
    auth.user !== null &&
      auth.can('posts.comment') &&
      detail !== null &&
      detail.conversation_visible &&
      detail.post.comments_enabled,
  );
  const composerOpen = $derived(canComment && refusal === null && !withheld);

  async function submit(e: SubmitEvent): Promise<void> {
    e.preventDefault();
    if (inFlight || !composerOpen) return;
    const want = id;
    const who = currentViewer();
    // Only for the post shown, as read for this id and this account.
    if (who === null || detail === null || loadedId !== want || loadedViewer !== who) return;
    const text = draft.trim();
    if (!text) return;
    inFlight = true;
    submitting = true;
    recorded = null;
    submitError = null;
    const mine = seq;
    try {
      const r = await api.POST('/federation/received-posts/{id}/comments', {
        params: { path: { id: want } },
        body: { body: text },
      });
      if (!isCurrent(mine, want, who)) return;
      const status = r.response?.status;
      if (status === 201 && r.data) {
        recorded = r.data as CommentCreated;
        draft = '';
        return;
      }
      if (status === 404) {
        forget();
        return;
      }
      if (status === 401) {
        signOutView();
        return;
      }
      if (status === 403) {
        refusal = 'forbidden';
        withheld = true;
        void read(want, who, mine, true);
        return;
      }
      if (status === 409) {
        refusal = 'disabled';
        return;
      }
      submitError = (r.error as { error?: string } | undefined)?.error ?? t('account.received_posts.comment_failed');
    } catch {
      if (!isCurrent(mine, want, who)) return;
      submitError = t('account.received_posts.comment_failed');
    } finally {
      if (isCurrent(mine, want, who)) {
        inFlight = false;
        submitting = false;
      }
    }
  }

  function checkAgain(): void {
    void open(id, currentViewer());
  }

  const post = $derived(detail?.post);
</script>

{#if loading}
  <p class="text-sm text-fg-muted" data-testid="received-post-loading">{t('common.loading')}</p>
{:else if signedOut}
  <p class="rounded border border-border px-3 py-2 text-sm text-fg-muted" data-testid="received-post-signed-out">
    {t('account.received_posts.signed_out')}
  </p>
{:else if missing}
  <p class="rounded border border-border px-3 py-2 text-sm text-fg-muted" data-testid="received-post-missing">
    {t('account.received_posts.not_found')}
  </p>
{:else if error}
  <p role="alert" class="rounded border border-danger/40 bg-danger/10 px-3 py-2 text-sm text-danger" data-testid="received-post-error">
    {error}
  </p>
{:else if detail && post}
  <article data-testid="received-post">
    <header class="mb-4">
      <h2 class="break-words text-2xl font-semibold" data-testid="received-post-title">
        {post.title || t('account.received_posts.untitled')}
      </h2>
    </header>

    {#if post.description}
      <p class="mb-6 whitespace-pre-wrap break-words text-sm" data-testid="received-post-description">{post.description}</p>
    {:else}
      <p class="mb-6 text-sm text-fg-muted">{t('account.received_posts.no_description')}</p>
    {/if}

    <dl class="mb-8 grid grid-cols-[max-content_1fr] gap-x-6 gap-y-2 text-sm">
      <dt class="text-fg-muted">{t('account.received_posts.author')}</dt>
      <dd class="break-all" data-testid="received-post-author">{post.author_actor_uri}</dd>
      <dt class="text-fg-muted">{t('account.received_posts.source')}</dt>
      <dd class="break-all" data-testid="received-post-source">{post.object_uri}</dd>
      <dt class="text-fg-muted">{t('account.received_posts.published')}</dt>
      <dd>{new Date(post.published_at).toLocaleString()}</dd>
      <dt class="text-fg-muted">{t('account.received_posts.updated')}</dt>
      <dd>{new Date(post.updated_at).toLocaleString()}</dd>
    </dl>
  </article>

  {#if likeShown}
    <section class="mb-8" aria-labelledby="received-post-like-heading" aria-busy={likeBusy} data-testid="received-post-like">
      <h3 id="received-post-like-heading" class="mb-2 text-lg font-semibold">{t('account.received_posts.like_heading')}</h3>
      {#if likeLoadFailed}
        <p role="alert" class="mb-2 text-sm text-fg-muted" data-testid="received-post-like-unknown">
          {t('account.received_posts.like_state_failed')}
        </p>
        <button
          type="button"
          class="rounded-md border border-border bg-surface px-3 py-1.5 text-sm hover:bg-state-hover disabled:opacity-50"
          disabled={likeRetrying}
          aria-busy={likeRetrying}
          onclick={retryLike}
          data-testid="received-post-like-retry"
        >
          {likeRetrying ? t('common.loading') : t('account.received_posts.like_retry')}
        </button>
      {:else}
        {#if liked}
          <button
            type="button"
            class="rounded-md border border-border bg-surface px-4 py-2 text-sm hover:bg-state-hover disabled:opacity-50"
            disabled={likeBusy}
            onclick={toggleLike}
            data-testid="received-post-unlike"
          >
            {likeBusy ? t('account.received_posts.like_sending') : t('account.received_posts.unlike_submit')}
          </button>
        {:else if canLike}
          <button
            type="button"
            class="rounded-md border border-border bg-surface px-4 py-2 text-sm hover:bg-state-hover disabled:opacity-50"
            disabled={likeBusy}
            onclick={toggleLike}
            data-testid="received-post-like-submit"
          >
            {likeBusy ? t('account.received_posts.like_sending') : t('account.received_posts.like_submit')}
          </button>
        {:else if likeRefused}
          <p role="status" class="text-sm text-fg-muted" data-testid="received-post-like-refused">
            {t('account.received_posts.like_refused')}
          </p>
        {/if}
        {#if likeNotice}
          <p role="status" class="mt-3 rounded border border-border px-3 py-2 text-sm" data-testid="received-post-like-notice" data-notice={likeNotice}>
            {likeNotice === 'liked' ? t('account.received_posts.like_recorded') : t('account.received_posts.like_withdrawn')}
          </p>
        {/if}
        {#if likeError}
          <p role="alert" class="mt-3 rounded border border-danger/40 bg-danger/10 px-3 py-2 text-sm text-danger" data-testid="received-post-like-error">
            {likeError}
          </p>
        {/if}
      {/if}
    </section>
  {/if}

  <section class="mb-8" aria-labelledby="received-post-conversation-heading" data-testid="received-post-conversation">
    <h3 id="received-post-conversation-heading" class="mb-2 text-lg font-semibold">{t('account.received_posts.conversation')}</h3>
    {#if !withheld && detail.conversation_visible && typeof detail.conversation_like_count === 'number'}
      <p class="mb-2 text-sm text-fg-muted" data-testid="received-post-conversation-likes" data-count={detail.conversation_like_count}>
        {t('card.feed.likes', { count: detail.conversation_like_count })}
      </p>
    {/if}
    {#if withheld}
      <p class="text-sm text-fg-muted" data-testid="received-post-conversation-withheld">
        {t('account.received_posts.conversation_withheld')}
      </p>
    {:else if !detail.conversation_visible}
      <p class="text-sm text-fg-muted" data-testid="received-post-conversation-hidden">
        {t('account.received_posts.conversation_hidden')}
      </p>
    {:else if detail.comments.length === 0}
      <p class="text-sm text-fg-muted" data-testid="received-post-no-comments">{t('account.received_posts.no_comments')}</p>
    {:else}
      <ol class="divide-y divide-border rounded-xl border border-border" data-testid="received-post-comments">
        {#each detail.comments as comment (comment.activity_uri)}
          <li class="px-4 py-3 text-sm" data-testid="received-post-comment" data-reply={comment.in_reply_to ? 'true' : 'false'}>
            <p class="mb-1 flex flex-wrap gap-x-3 text-xs text-fg-muted">
              <span class="break-all">{comment.actor_uri}</span>
              <span>{new Date(comment.published_at).toLocaleString()}</span>
              {#if comment.in_reply_to}
                <span>{t('account.received_posts.reply')}</span>
              {/if}
            </p>
            <p class="whitespace-pre-wrap break-words">{comment.content}</p>
          </li>
        {/each}
      </ol>
    {/if}
  </section>

  {#if detail.conversation_visible || refusal}
    <section aria-labelledby="received-post-comment-heading" data-testid="received-post-commenting">
      <h3 id="received-post-comment-heading" class="mb-2 text-lg font-semibold">{t('account.received_posts.comment_heading')}</h3>

      {#if recorded}
        <p role="status" class="mb-3 rounded border border-border px-3 py-2 text-sm" data-testid="received-post-comment-recorded">
          {t('account.received_posts.comment_recorded')}
        </p>
      {/if}

      {#if refusal}
        <div class="rounded border border-border px-3 py-2 text-sm" data-testid="received-post-comment-refused" data-reason={refusal}>
          <p role="status">
            {#if refusal === 'forbidden'}
              {t('account.received_posts.refused_forbidden')}
            {:else}
              {t('account.received_posts.comments_off')}
            {/if}
          </p>
          <button
            type="button"
            class="mt-2 rounded-md border border-border bg-surface px-3 py-1.5 text-sm hover:bg-state-hover"
            onclick={checkAgain}
            data-testid="received-post-check-again"
          >
            {t('account.received_posts.check_again')}
          </button>
        </div>
      {:else if composerOpen}
        <form class="space-y-2" onsubmit={submit} aria-busy={submitting} data-testid="received-post-comment-form">
          <label for="received-post-comment-body" class="block text-sm font-medium">{t('account.received_posts.comment_label')}</label>
          <textarea
            id="received-post-comment-body"
            class="block min-h-24 w-full rounded-md border border-border bg-surface px-3 py-2 text-sm"
            bind:value={draft}
            disabled={submitting}
            aria-describedby="received-post-comment-note"
            data-testid="received-post-comment-body"
          ></textarea>
          <p id="received-post-comment-note" class="text-xs text-fg-muted">{t('account.received_posts.comment_note')}</p>
          {#if submitError}
            <p role="alert" class="rounded border border-danger/40 bg-danger/10 px-3 py-2 text-sm text-danger" data-testid="received-post-comment-error">
              {submitError}
            </p>
          {/if}
          <button
            type="submit"
            class="rounded-md border border-border bg-surface px-4 py-2 text-sm hover:bg-state-hover disabled:opacity-50"
            disabled={submitting || draft.trim() === ''}
            data-testid="received-post-comment-submit"
          >
            {submitting ? t('account.received_posts.comment_sending') : t('account.received_posts.comment_submit')}
          </button>
        </form>
      {:else if !post.comments_enabled}
        <p class="text-sm text-fg-muted" data-testid="received-post-comments-off">{t('account.received_posts.comments_off')}</p>
      {:else}
        <p class="text-sm text-fg-muted" data-testid="received-post-no-permission">{t('account.received_posts.no_permission')}</p>
      {/if}
    </section>
  {/if}
{/if}
