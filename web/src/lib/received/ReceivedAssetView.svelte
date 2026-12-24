<!-- SPDX-License-Identifier: AGPL-3.0-only -->
<!-- Copyright (C) 2026 Kenneth Blossom -->
<script lang="ts">
  // One asset another studio shared with this instance (#1574), by id.
  //
  // GET /federation/received-assets/{id} answers only while the caller may
  // view it (the rule is evaluated on every request); anything else is the
  // same 404, shown as "not available". What the sender declared (file
  // name, type, rights, description) is labelled as declared. Only a
  // verified original carries values this instance established (its size,
  // SHA-256 and detected type); every other file's size and SHA-256 are
  // labelled declared. The download link is offered only when the share
  // carries the original file (original_available), and the download
  // itself is checked again by the server.
  //
  // A record its sending studio withdrew (#1575, spec v1 §17.3) answers
  // 410 with the withdrawal notice, only to a caller who could view it:
  // when it was withdrawn, the studio's own reason if it gave one
  // (labelled as theirs), and what was withdrawn. Nothing of the record
  // is shown and no download is offered.
  //
  // `id` can change while this component stays mounted (a client
  // navigation from one received asset to another reuses the page). Each
  // change clears the previous record AT ONCE, so neither it nor its
  // download link is shown for the new id, and only the newest request
  // may write: a late answer for an earlier id is dropped.
  //
  // When the server shows the asset's latest received metadata (#1577,
  // `current_metadata`), ReceivedMetadata renders it before the original
  // declared details, which are then labelled as the original record's,
  // with that record's own activity and actor. It is part of `detail`, so
  // it disappears with the record, and it never selects files.
  //
  // The caller's own Like of the asset (#1608; GET, POST and DELETE
  // /federation/received-assets/{id}/like) is read after the record, for the
  // same id and signed-in account, and only once the record was shown: the
  // server reads the Like state only while the record is viewable. It is
  // the caller's own state, never a count, shown by the one action it
  // offers: "Like" to an account holding `posts.like`, and "Withdraw like"
  // for a recorded Like whatever the account's capabilities, while the
  // record is shown. The page shows the new state only after the 204 and
  // says the Like or its withdrawal is RECORDED here, not that it arrived.
  // One Like action at a time. A Like refused 404 hides the record at once
  // and reads it again (a withdrawal then shows its notice, a refusal "not
  // available"); a 401 hides it; a 403 closes the Like action and reads
  // the state again; any other failure reads the state again. A state read
  // that fails offers only a retry of that read, and never a guessed state.
  // A state read answered 404 (the record not viewable any more) drops the
  // record at once and reads it again, once: a withdrawal then shows its
  // notice, a refusal "not available", and a record viewable again its
  // current details, with its state read once more and no action unless
  // that read answers; a second 404 leaves the details with no action and
  // reads nothing more. A withdrawal's 204 says nothing about whether the
  // record is still viewable (it is answered even after the grant ended), so
  // the record is read again, hidden meanwhile, and the withdrawn notice is
  // shown only once that read and the state read answer for it. That bound
  // of one reread belongs to one chain of reads: the page's own read, a
  // retry the user asks for, and the state read after a Like action each
  // start their own, so an earlier reread (a completed withdrawal's, say)
  // never stops a later 404 from being checked against the record.
  //
  // Every read and action is bound to the id and the signed-in account it
  // started for: a change of either clears what was shown at once, an
  // action for a stale id or account is not sent, and a late answer for an
  // earlier id or account is dropped. With no signed-in account (signed
  // out, or between two accounts) nothing is read and nothing of a record
  // is shown.
  //
  // The top-level comment form (ReceivedAssetCommentComposer) is shown only
  // while the record read for this id and account says `can_comment` and the
  // signed-in account holds posts.comment (or system.admin); a detail without
  // the flag keeps it closed. Each read renders a fresh form, so a draft, a
  // pending answer and a refusal never outlive the record, account or read.
  // The form is bound to the read that authorised it (commentCtx: the
  // record's id, the account and the read's number): it may start a request
  // and act on an answer only while that read still owns the page
  // (ownsComment: the same loaded record, the current id, the signed-in
  // account, the newest read, its flag and the capability, read now). A
  // comment refused 404 then hides the record and reads it again once, as a
  // Like refused 404 does; a 401 hides the record. An answer for a read that
  // no longer owns the page changes nothing.
  //
  // The annotation form (ReceivedAssetAnnotationComposer, #1578) follows the
  // same rules with the read's `can_annotate` flag (ownsAnnotation), bound to
  // the same read (commentCtx): the record's id is one version, so a draft
  // never outlives the version it was written for. Its rectangle input is
  // offered only with the verified original's own measured size, and only
  // while that original is readable here (original_available); otherwise it
  // takes the whole canvas.
  //
  // The asset's custom values from its origin (#1776, `current_fields`) are
  // ReceivedFields', shown only as the server lists them: values it maps
  // onto this instance's own definitions for this caller. Unmapped claims
  // are never shown here; a field administrator gets a link to the claims
  // review instead (the server checks that page's capability itself).
  //
  // The preservation history (#1776, ReceivedPreservation) is read when
  // asked for, bound to the read that showed the record (commentCtx and
  // ownsRecord): a 404 or 410 hides the record and reads it again once, as
  // a Like refused 404 does, and a 401 hides it.
  import { untrack } from 'svelte';
  import { api } from '$api/client';
  import type { components } from '$api/schema';
  import { auth } from '$stores/auth.svelte';
  import { t } from '$stores/lang.svelte';
  import ReceivedMetadata from '$lib/received/ReceivedMetadata.svelte';
  import ReceivedAssetCommentComposer from '$lib/received/ReceivedAssetCommentComposer.svelte';
  import ReceivedAssetAnnotationComposer from '$lib/received/ReceivedAssetAnnotationComposer.svelte';
  import ReceivedFields from '$lib/received/ReceivedFields.svelte';
  import ReceivedPreservation from '$lib/received/ReceivedPreservation.svelte';
  import {
    declaredEntries,
    formatBytes,
    originalUrl,
    verifiedHere,
    type ReceivedAssetDetail,
    type ReceivedAssetWithdrawal,
  } from '$lib/received/received';
  import FederationReportDialog from '$lib/components/FederationReportDialog.svelte';

  type LikeState = components['schemas']['PostLikeState'];

  let { id }: { id: string } = $props();

  let detail = $state<ReceivedAssetDetail | null>(null);
  let loading = $state(true);
  let missing = $state(false);
  let withdrawn = $state<ReceivedAssetWithdrawal | null>(null);
  let error = $state<string | null>(null);

  // The caller's own Like state for the shown record: known only after its
  // read answered 200 for this id and account.
  let liked = $state(false);
  let likeLoaded = $state(false);
  let likeLoadFailed = $state(false);
  let likeBusy = $state(false);
  let likeNotice = $state<'liked' | 'withdrawn' | null>(null);
  let likeError = $state<string | null>(null);
  // Set by a 403 on Like: the account can no longer like, so the action
  // stays closed until the record is read afresh.
  let likeRefused = $state(false);
  // Set synchronously when a Like action starts.
  let likeInFlight = false;
  // A retry of a failed Like state read is running; set synchronously with
  // likeReading, so a second retry is not started.
  let likeRetrying = $state(false);
  let likeReading = false;

  // Bumped by every record read that answered 200: the comment form is
  // rendered afresh for each.
  let detailKey = $state(0);
  // The read the comment form belongs to, set with each 200.
  let commentCtx = $state<{ id: string; viewer: number; read: number } | null>(null);

  // The id and account the shown record was read for.
  let loadedId: string | null = null;
  let loadedViewer: number | null = null;

  // The current view's number: bumped by every (re)load and every change of
  // id or account; a response for any other is dropped.
  let seq = 0;

  function currentViewer(): number | null {
    return auth.user?.ref ?? null;
  }

  /** Whether an answer for view `mine`, id `want` and account `who` may still write. */
  function isCurrent(mine: number, want: string, who: number | null): boolean {
    return mine === seq && want === id && who === currentViewer();
  }

  /** isCurrent, and the record it was for is still the one shown. */
  function stillShown(mine: number, want: string, who: number | null): boolean {
    return isCurrent(mine, want, who) && loadedId === want && loadedViewer === who && detail !== null;
  }

  const viewer = $derived(auth.user?.ref ?? null);

  $effect(() => {
    const want = id;
    const who = viewer;
    untrack(() => void load(want, who));
    return () => {
      seq++;
    };
  });

  /** Keep nothing of the caller's Like state. */
  function clearLike(): void {
    liked = false;
    likeLoaded = false;
    likeLoadFailed = false;
    likeNotice = null;
    likeError = null;
    likeRefused = false;
  }

  /**
   * How a read of the record continues: mayRecheck, whether a Like state
   * answered 404 may read the record again once; notice, the Like notice to
   * show once the record and its state both answered for this read.
   */
  type ReadOptions = { mayRecheck: boolean; notice: 'liked' | 'withdrawn' | null };
  const firstRead: ReadOptions = { mayRecheck: true, notice: null };
  // The state read after a Like action answered 403 or failed: a new chain,
  // with its own one reread of the record.
  const afterAction: ReadOptions = { mayRecheck: true, notice: null };

  // The notice a read of the record was made to show and has not shown yet
  // (its state read failed): a retry of that state read shows it once the
  // read answers. Cleared once shown and when a Like action starts; only
  // the notice carries over, never the bound of the read that set it.
  let pendingNotice: 'liked' | 'withdrawn' | null = null;

  /** Drop everything shown, then read record `want` for account `who`. */
  async function load(want: string, who: number | null, opts: ReadOptions = firstRead): Promise<void> {
    const mine = ++seq;
    detail = null;
    loadedId = null;
    loadedViewer = null;
    missing = false;
    withdrawn = null;
    error = null;
    clearLike();
    likeBusy = false;
    likeInFlight = false;
    likeRetrying = false;
    likeReading = false;
    pendingNotice = opts.notice;
    if (who === null) {
      // No signed-in account: no record is read or shown.
      missing = true;
      loading = false;
      return;
    }
    loading = true;
    try {
      const r = await api.GET('/federation/received-assets/{id}', {
        params: { path: { id: want } },
      });
      if (!isCurrent(mine, want, who)) return;
      if (r.response?.status === 404) {
        missing = true;
        return;
      }
      if (r.response?.status === 410) {
        withdrawn = r.error as ReceivedAssetWithdrawal;
        return;
      }
      if (r.error || !r.data) {
        error = (r.error as { error?: string } | undefined)?.error ?? t('common.failed_to_load');
        return;
      }
      detail = r.data as ReceivedAssetDetail;
      loadedId = want;
      loadedViewer = who;
      detailKey++;
      commentCtx = who === null ? null : { id: want, viewer: who, read: detailKey };
      void loadLike(want, who, mine, opts);
    } catch (e) {
      if (!isCurrent(mine, want, who)) return;
      error = e instanceof Error ? e.message : t('common.failed_to_load');
    } finally {
      if (isCurrent(mine, want, who)) loading = false;
    }
  }

  /** The record is no longer viewable by this account: show nothing of it. */
  function hideRecord(): void {
    detail = null;
    loadedId = null;
    loadedViewer = null;
    clearLike();
    missing = true;
  }

  /**
   * Read the caller's own Like state for the shown record. A 404 drops the
   * record and reads it again once (opts.mayRecheck), or else leaves the
   * details with no action; a 401 hides the record; any other failure
   * leaves the state unknown, with only a retry offered. opts.notice is
   * shown once the state answered.
   */
  async function loadLike(want: string, who: number, mine: number, opts: ReadOptions): Promise<void> {
    try {
      const r = await api.GET('/federation/received-assets/{id}/like', {
        params: { path: { id: want } },
      });
      if (!stillShown(mine, want, who)) return;
      const status = r.response?.status;
      if (status === 401) {
        hideRecord();
        return;
      }
      if (status === 404) {
        if (opts.mayRecheck) {
          // The record changed since it was read: drop it and read it once more.
          void load(want, who, { mayRecheck: false, notice: null });
        } else {
          // Already read again: keep its details, offer no action, read nothing more.
          clearLike();
        }
        return;
      }
      if (status !== 200 || !r.data) {
        likeUnknown();
        return;
      }
      liked = (r.data as LikeState).liked === true;
      likeLoaded = true;
      likeLoadFailed = false;
      likeNotice = opts.notice;
      pendingNotice = null;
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

  /** Read the Like state again after a failed read, for the record shown; nothing else. */
  async function retryLike(): Promise<void> {
    if (likeReading || likeInFlight) return;
    const want = id;
    const who = currentViewer();
    if (who === null || detail === null || loadedId !== want || loadedViewer !== who) return;
    const mine = seq;
    likeReading = true;
    likeRetrying = true;
    try {
      // A retry the user asks for is a new chain of reads: one reread of the
      // record allowed, whatever an earlier read already used.
      await loadLike(want, who, mine, { mayRecheck: true, notice: pendingNotice });
    } finally {
      if (isCurrent(mine, want, who)) {
        likeReading = false;
        likeRetrying = false;
      }
    }
  }

  const canLike = $derived(auth.user !== null && auth.can('posts.like') && !likeRefused);

  /** Like the shown record's asset, or withdraw the caller's recorded Like of it. */
  async function toggleLike(): Promise<void> {
    if (likeInFlight || !likeLoaded) return;
    const want = id;
    const who = currentViewer();
    // Only for the record shown, as read for this id and this account.
    if (who === null || detail === null || loadedId !== want || loadedViewer !== who) return;
    const withdraw = liked;
    // A new Like needs the capability now; a recorded Like can always be withdrawn.
    if (!withdraw && !(auth.user !== null && auth.can('posts.like') && !likeRefused)) return;
    likeInFlight = true;
    likeBusy = true;
    likeNotice = null;
    likeError = null;
    pendingNotice = null;
    const mine = seq;
    const params = { params: { path: { id: want } } };
    try {
      const r = withdraw
        ? await api.DELETE('/federation/received-assets/{id}/like', params)
        : await api.POST('/federation/received-assets/{id}/like', params);
      if (!stillShown(mine, want, who)) return;
      const status = r.response?.status;
      if (status === 204 && withdraw) {
        // Answered whether or not the record is still viewable: read it again
        // (hidden meanwhile) before showing it, its state or the notice.
        void load(want, who, { mayRecheck: false, notice: 'withdrawn' });
        return;
      }
      if (status === 204) {
        liked = true;
        likeNotice = 'liked';
        return;
      }
      if (status === 404) {
        // Not viewable any more: nothing stale stays shown, and the record
        // is read again once (a withdrawal shows its notice, a refusal "not
        // available").
        void load(want, who, { mayRecheck: false, notice: null });
        return;
      }
      if (status === 401) {
        hideRecord();
        return;
      }
      if (status === 403) {
        likeRefused = true;
      } else {
        likeError = t('account.received_posts.like_failed');
      }
      await loadLike(want, who, mine, afterAction);
    } catch {
      if (!stillShown(mine, want, who)) return;
      likeError = t('account.received_posts.like_failed');
      await loadLike(want, who, mine, afterAction);
    } finally {
      if (isCurrent(mine, want, who)) {
        likeInFlight = false;
        likeBusy = false;
      }
    }
  }

  // The comment form: the read's own flag, for the signed-in account, while it
  // may comment. A missing or false flag keeps it closed.
  const commentShown = $derived(
    detail !== null && detail.can_comment === true && viewer !== null && (auth.can('posts.comment') || auth.can('system.admin')),
  );

  /**
   * Whether the comment form bound to read `ctx` still owns the page, read
   * now: the record shown is the one that read loaded, for the current id
   * and the signed-in account, no later read replaced it, its detail says
   * can_comment, and the account holds posts.comment or system.admin.
   */
  function ownsComment(ctx: { id: string; viewer: number; read: number }): boolean {
    return (
      detail !== null &&
      detail.can_comment === true &&
      ctx.read === detailKey &&
      ctx.id === id &&
      ctx.id === loadedId &&
      ctx.viewer === loadedViewer &&
      ctx.viewer === currentViewer() &&
      (auth.can('posts.comment') || auth.can('system.admin'))
    );
  }

  /** A comment refused 404 for read `ctx`: hide the record now and read it again, once. */
  function commentGone(ctx: { id: string; viewer: number; read: number }): void {
    if (!ownsComment(ctx)) return;
    void load(ctx.id, ctx.viewer, { mayRecheck: false, notice: null });
  }

  /** A comment refused 401 for read `ctx`: hide the record. */
  function commentSignedOut(ctx: { id: string; viewer: number; read: number }): void {
    if (!ownsComment(ctx)) return;
    hideRecord();
  }

  /** "Check again" after a refused comment of read `ctx`: a new read of the record. */
  function commentCheckAgain(ctx: { id: string; viewer: number; read: number }): void {
    if (!ownsComment(ctx)) return;
    void load(ctx.id, ctx.viewer);
  }

  // The annotation form: the read's own flag, for the signed-in account,
  // while it may annotate. A missing or false flag keeps it closed.
  const annotationShown = $derived(
    detail !== null && detail.can_annotate === true && viewer !== null && (auth.can('posts.comment') || auth.can('system.admin')),
  );

  // The verified original's own measured size, offered for a rectangle only
  // while the original is readable here; never an access copy's or a preview's.
  const annotationGeometry = $derived.by(() => {
    const o = detail?.asset.original;
    if (!detail?.original_available || !o || o.role !== 'original' || o.state !== 'verified') return null;
    const w = o.pixel_width;
    const h = o.pixel_height;
    return typeof w === 'number' && typeof h === 'number' && w > 0 && h > 0 ? { width: w, height: h } : null;
  });

  /** ownsComment for the annotation form: the same read, with its can_annotate flag. */
  function ownsAnnotation(ctx: { id: string; viewer: number; read: number }): boolean {
    return (
      detail !== null &&
      detail.can_annotate === true &&
      ctx.read === detailKey &&
      ctx.id === id &&
      ctx.id === loadedId &&
      ctx.viewer === loadedViewer &&
      ctx.viewer === currentViewer() &&
      (auth.can('posts.comment') || auth.can('system.admin'))
    );
  }

  /** An annotation refused 404 for read `ctx`: hide the record now and read it again, once. */
  function annotationGone(ctx: { id: string; viewer: number; read: number }): void {
    if (!ownsAnnotation(ctx)) return;
    void load(ctx.id, ctx.viewer, { mayRecheck: false, notice: null });
  }

  /** An annotation refused 401 for read `ctx`: hide the record. */
  function annotationSignedOut(ctx: { id: string; viewer: number; read: number }): void {
    if (!ownsAnnotation(ctx)) return;
    hideRecord();
  }

  /** "Check again" after a refused annotation of read `ctx`: a new read of the record. */
  function annotationCheckAgain(ctx: { id: string; viewer: number; read: number }): void {
    if (!ownsAnnotation(ctx)) return;
    void load(ctx.id, ctx.viewer);
  }

  /**
   * Whether the read `ctx` still owns the page, read now: the record shown
   * is the one that read loaded, for the current id and the signed-in
   * account, and no later read replaced it. The preservation history needs
   * nothing more than the record's own rule.
   */
  function ownsRecord(ctx: { id: string; viewer: number; read: number }): boolean {
    return (
      detail !== null &&
      ctx.read === detailKey &&
      ctx.id === id &&
      ctx.id === loadedId &&
      ctx.viewer === loadedViewer &&
      ctx.viewer === currentViewer()
    );
  }

  /** The preservation read for `ctx` answered 404 or 410: hide the record now and read it again, once. */
  function preservationGone(ctx: { id: string; viewer: number; read: number }): void {
    if (!ownsRecord(ctx)) return;
    void load(ctx.id, ctx.viewer, { mayRecheck: false, notice: null });
  }

  /** The preservation read for `ctx` answered 401: hide the record. */
  function preservationSignedOut(ctx: { id: string; viewer: number; read: number }): void {
    if (!ownsRecord(ctx)) return;
    hideRecord();
  }

  // A field administrator may open the claims review of this record; the
  // server decides whether it answers.
  const canReviewClaims = $derived(viewer !== null && auth.can('fields.admin'));

  const likeShown = $derived(likeLoadFailed || (likeLoaded && (liked || canLike || likeRefused || likeNotice !== null)));

  function stateLabel(state: string): string {
    switch (state) {
      case 'verified':
        return t('account.received.state_verified');
      case 'not_transferred':
        return t('account.received.state_not_transferred');
      default:
        return t('account.received.state_pending');
    }
  }

  const original = $derived(detail?.asset.original);
  const claims = $derived(declaredEntries(detail?.declared as Record<string, unknown> | undefined));
  const current = $derived(detail?.current_metadata);
</script>

{#if loading}
  <p class="text-sm text-fg-muted" data-testid="received-loading">{t('common.loading')}</p>
{:else if missing}
  <p class="rounded border border-border px-3 py-2 text-sm text-fg-muted" data-testid="received-missing">
    {t('account.received.not_found')}
  </p>
{:else if withdrawn}
  <section class="rounded border border-border px-4 py-3 text-sm" data-testid="received-withdrawn">
    <h2 class="mb-1 text-lg font-semibold">{t('account.received.withdrawn_title')}</h2>
    <p class="mb-3 text-fg-muted">{t('account.received.withdrawn_body')}</p>
    <dl class="grid grid-cols-[max-content_1fr] gap-x-6 gap-y-1">
      <dt class="text-fg-muted">{t('account.received.withdrawn_on')}</dt>
      <dd data-testid="received-withdrawn-deleted">{new Date(withdrawn.deleted).toLocaleString()}</dd>
      {#if withdrawn.reason}
        <dt class="text-fg-muted">{t('account.received.withdrawn_reason')}</dt>
        <dd class="break-words" data-testid="received-withdrawn-reason">{withdrawn.reason}</dd>
      {/if}
      <dt class="text-fg-muted">{t('account.received.source')}</dt>
      <dd class="break-all">{withdrawn.origin_asset_uri}</dd>
      <dt class="text-fg-muted">{t('account.received.withdrawn_last_version')}</dt>
      <dd class="break-all">{withdrawn.last_version}</dd>
    </dl>
  </section>
{:else if error}
  <p role="alert" class="rounded border border-danger/40 bg-danger/10 px-3 py-2 text-sm text-danger">
    {error}
  </p>
{:else if detail && original}
  <header class="mb-6">
    <h2 class="text-2xl font-semibold" data-testid="received-title">
      {original.declared_original_filename ?? original.sha256.slice(0, 12)}
    </h2>
    {#if original.declared_original_filename}
      <p class="mt-1 text-xs text-fg-muted">{t('account.received.declared_name')}: {t('account.received.declared_label')}</p>
    {/if}
  </header>

  <dl class="mb-6 grid grid-cols-[max-content_1fr] gap-x-6 gap-y-2 text-sm">
    <dt class="text-fg-muted">{t('account.received.peer')}</dt>
    <dd>{detail.asset.peer_name ?? detail.asset.peer_url}</dd>
    <dt class="text-fg-muted">{t('account.received.source')}</dt>
    <dd class="break-all" data-testid="received-source">{detail.asset.origin_asset_uri}</dd>
    <dt class="text-fg-muted">{t('account.received.version')}</dt>
    <dd class="break-all">{detail.asset.version_number} ({detail.asset.version_uri})</dd>
    <dt class="text-fg-muted">{t('account.received.received_at')}</dt>
    <dd>{new Date(detail.asset.completed_at).toLocaleString()}</dd>
  </dl>

  <div class="mb-6">
    {#if detail.original_available}
      <a
        href={originalUrl(detail.asset.id)}
        download={original.declared_original_filename ?? undefined}
        class="inline-block rounded-md border border-border bg-surface px-4 py-2 text-sm hover:bg-state-hover"
        data-testid="received-download"
      >
        {t('account.received.download')}
      </a>
    {:else}
      <p class="text-sm text-fg-muted" data-testid="received-download-unavailable">
        {t('account.received.download_unavailable')}
      </p>
    {/if}
  </div>

  <!-- #73: report the shown asset to this instance's administrators (local
       only), from inside the authorized detail and bound to its own id: a
       new record is a new dialog. -->
  {#key detail.asset.id}
    <FederationReportDialog kind="asset" id={detail.asset.id} />
  {/key}

  {#if likeShown}
    <section class="mb-6" aria-labelledby="received-like-heading" aria-busy={likeBusy} data-testid="received-like">
      <h3 id="received-like-heading" class="mb-2 text-lg font-semibold">{t('account.received_posts.like_heading')}</h3>
      {#if likeLoadFailed}
        <p role="alert" class="mb-2 text-sm text-fg-muted" data-testid="received-like-unknown">
          {t('account.received.like_state_failed')}
        </p>
        <button
          type="button"
          class="rounded-md border border-border bg-surface px-3 py-1.5 text-sm hover:bg-state-hover disabled:opacity-50"
          disabled={likeRetrying}
          aria-busy={likeRetrying}
          onclick={retryLike}
          data-testid="received-like-retry"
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
            data-testid="received-unlike"
          >
            {likeBusy ? t('account.received_posts.like_sending') : t('account.received_posts.unlike_submit')}
          </button>
        {:else if canLike}
          <button
            type="button"
            class="rounded-md border border-border bg-surface px-4 py-2 text-sm hover:bg-state-hover disabled:opacity-50"
            disabled={likeBusy}
            onclick={toggleLike}
            data-testid="received-like-submit"
          >
            {likeBusy ? t('account.received_posts.like_sending') : t('account.received_posts.like_submit')}
          </button>
        {:else if likeRefused}
          <p role="status" class="text-sm text-fg-muted" data-testid="received-like-refused">
            {t('account.received.like_refused')}
          </p>
        {/if}
        {#if likeNotice}
          <p role="status" class="mt-3 rounded border border-border px-3 py-2 text-sm" data-testid="received-like-notice" data-notice={likeNotice}>
            {likeNotice === 'liked' ? t('account.received.like_recorded') : t('account.received.like_withdrawn')}
          </p>
        {/if}
        {#if likeError}
          <p role="alert" class="mt-3 rounded border border-danger/40 bg-danger/10 px-3 py-2 text-sm text-danger" data-testid="received-like-error">
            {likeError}
          </p>
        {/if}
      {/if}
    </section>
  {/if}

  {#if commentShown && commentCtx !== null}
    {#key detailKey}
      <ReceivedAssetCommentComposer
        ctx={commentCtx}
        owns={ownsComment}
        onGone={commentGone}
        onSignedOut={commentSignedOut}
        onCheckAgain={commentCheckAgain}
      />
    {/key}
  {/if}

  {#if annotationShown && commentCtx !== null}
    {#key detailKey}
      <ReceivedAssetAnnotationComposer
        ctx={commentCtx}
        geometry={annotationGeometry}
        owns={ownsAnnotation}
        onGone={annotationGone}
        onSignedOut={annotationSignedOut}
        onCheckAgain={annotationCheckAgain}
      />
    {/key}
  {/if}

  <h3 class="mb-1 text-lg font-semibold">{t('account.received.files')}</h3>
  <p class="mb-2 text-xs text-fg-muted">{t('account.received.files_note')}</p>
  <table class="mb-6 w-full text-left text-sm" data-testid="received-files">
    <thead class="text-xs text-fg-muted">
      <tr>
        <th class="py-1 pr-4">{t('account.received.role')}</th>
        <th class="py-1 pr-4">{t('account.received.declared_type')}</th>
        <th class="py-1 pr-4">{t('account.received.detected_type')}</th>
        <th class="py-1 pr-4">{t('account.received.size')}</th>
        <th class="py-1 pr-4">{t('account.received.sha256')}</th>
        <th class="py-1">{t('account.received.file')}</th>
      </tr>
    </thead>
    <tbody>
      {#each detail.files as file (file.position)}
        {@const established = verifiedHere(file)}
        {@const basis = established ? t('account.received.value_verified') : t('account.received.value_declared')}
        <tr
          class="border-t border-border align-top"
          data-testid="received-file"
          data-role={file.role}
          data-verified={established ? 'true' : 'false'}
        >
          <td class="py-1 pr-4">{file.role}</td>
          <td class="py-1 pr-4">{file.declared_media_type}</td>
          <td class="py-1 pr-4" data-testid="received-detected">
            {file.detected_media_type ?? t('account.received.not_detected')}
          </td>
          <td class="py-1 pr-4">
            {formatBytes(file.size_bytes)}
            <span class="block text-xs text-fg-muted" data-testid="received-size-basis">{basis}</span>
          </td>
          <td class="py-1 pr-4">
            <span class="font-mono text-xs break-all">{file.sha256}</span>
            <span class="block text-xs text-fg-muted" data-testid="received-sha256-basis">{basis}</span>
          </td>
          <td class="py-1">{stateLabel(file.state)}</td>
        </tr>
      {/each}
    </tbody>
  </table>

  {#if commentCtx !== null}
    {#key detailKey}
      <ReceivedPreservation
        ctx={commentCtx}
        peerName={detail.asset.peer_name ?? detail.asset.peer_url}
        owns={ownsRecord}
        onGone={preservationGone}
        onSignedOut={preservationSignedOut}
      />
    {/key}
  {/if}

  {#if current}
    <ReceivedMetadata metadata={current} peerName={detail.asset.peer_name ?? detail.asset.peer_url} />
  {/if}

  {#if detail.current_fields}
    <ReceivedFields fields={detail.current_fields} peerName={detail.asset.peer_name ?? detail.asset.peer_url} />
  {/if}
  {#if canReviewClaims}
    <p class="mb-6 text-xs" data-testid="received-field-claims-link">
      <a href={`/admin/federation/received/${encodeURIComponent(detail.asset.id)}/field-claims`} class="text-accent hover:underline">
        {t('account.received.fields.review_link')}
      </a>
    </p>
  {/if}

  <h3 class="mb-1 text-lg font-semibold" data-testid="received-claims-title">{current ? t('account.received.metadata.original_title') : t('account.received.declared_claims')}</h3>
  <p class="mb-2 text-xs text-fg-muted">{t('account.received.declared_label')}</p>
  {#if current}
    <dl class="mb-2 grid grid-cols-[max-content_1fr] gap-x-6 gap-y-1 text-xs" data-testid="received-original-provenance">
      <dt class="text-fg-muted">{t('account.received.metadata.original_activity')}</dt>
      <dd class="break-all" data-testid="received-original-activity">{detail.activity_uri}</dd>
      <dt class="text-fg-muted">{t('account.received.metadata.original_actor')}</dt>
      <dd class="break-all" data-testid="received-original-actor">{detail.actor_uri}</dd>
    </dl>
  {/if}
  {#if claims.length === 0}
    <p class="text-sm text-fg-muted">{t('account.received.no_claims')}</p>
  {:else}
    <dl class="grid grid-cols-[max-content_1fr] gap-x-6 gap-y-1 text-sm" data-testid="received-claims">
      {#each claims as c (c.key)}
        <dt class="text-fg-muted">{c.key}</dt>
        <dd class="break-all">{c.value}</dd>
      {/each}
    </dl>
  {/if}
{/if}
