<!-- SPDX-License-Identifier: AGPL-3.0-only -->
<!-- Copyright (C) 2026 Kenneth Blossom -->
<script lang="ts">
  // PostHost — the post-specific host for AssetPlaylist.
  //
  // A Post is, structurally, an AssetPlaylist with social skin: its
  // members ARE the playlist, and the sidebar of author / description
  // / likes / comments / tags / edit-delete is the skin painted on
  // top. PostHost builds the PostPlaylistSource and provides the
  // social-skin snippet; the generic AssetPlaylist shell handles all
  // the playlist behaviour (cursor, filmstrip, navigation, etc).
  //
  // Replaces the old PostModal: same UX, same data, but the playlist
  // concerns are now in AssetPlaylist + the post concerns are isolated
  // here so the shell is reusable for CollectionHost / ReviewHost /
  // SearchHost in follow-up commits.

  import { onMount, onDestroy, tick } from 'svelte';
  import { goto } from '$app/navigation';
  import { page } from '$app/state';
  import { api } from '$api/client';
  import { auth } from '$stores/auth.svelte';
  import AssetPlaylist from './AssetPlaylist.svelte';
  import CollectionPicker from './CollectionPicker.svelte';
  import CommentsThread from './CommentsThread.svelte';
  import FollowButton from './FollowButton.svelte';
  import Menu from './Menu.svelte';
  import EditPostModal from './EditPostModal.svelte';
  import ShareEntityModal from './ShareEntityModal.svelte';
  import WhiteboardCanvas from './whiteboard/WhiteboardCanvas.svelte';
  import BrushCanvas from './whiteboard/BrushCanvas.svelte';
  import DetailsIcon from './viewers/tools/DetailsTool/Icon.svelte';
  import { DetailsTips } from './viewers/tools/DetailsTool';
  import { defineSnippetTool } from './viewers/tools/snippet-tool';
  import { snippetToolHookKey } from './viewers/tools/contract';
  import { createPostPlaylistSource } from '$lib/playlist/postSource.svelte';
  import { createWhiteboardSession } from '$lib/whiteboard/session.svelte';
  import { normalizeDoc, type BrushContent } from '$lib/whiteboard/types';
  import { formatFieldValue, type AssetFieldValue } from '$lib/fieldDisplay';
  import { t } from '$stores/lang.svelte';
  import ConfirmDeleteDialog from './ConfirmDeleteDialog.svelte';
  import { toasts } from '$stores/toasts.svelte';
  import { canDelete, deleteEntity, restoreEntity, shouldAskReason } from '$lib/deletable';

  interface Props {
    postId: string;
    onClose: () => void;
    standalone?: boolean;
    /** Optional sibling-post navigator. Wired by the browse-feed
        overlay (sibling = next/prev post in the current feed page);
        the standalone /posts/{id} route omits it since there's no
        sibling context. AssetPlaylist binds ← / → to this. */
    onNavigateSibling?: (dir: 'prev' | 'next') => void;
    /** Standalone only: where the page goes once this post is deleted
        (#994). Resolves when the destination is showing; the delete
        toast is raised after it. Without it the standalone page goes to
        the browse feed. The overlay never needs it: it closes in place. */
    onDeleted?: (postId: string) => Promise<void>;
  }

  let { postId, onClose, standalone = false, onNavigateSibling, onDeleted }: Props = $props();

  // ── Source ────────────────────────────────────────────────────────
  // The PostPlaylistSource owns the post fetch + member list. The
  // shell binds to `pl.source`; we read `pl.aux.post` to render the
  // social skin.
  //
  // We keep the same source instance for the host's whole lifetime
  // and re-target it via setPostId() on postId change. That preserves
  // the shell's mounted state (AssetViewer, ViewerMenuBar, dialog
  // chrome) — old post stays on screen until the new data arrives,
  // then swaps atomically. Browse-feed ←/→ navigation looks "static"
  // to the user: only the asset / sidebar contents change, not the
  // surrounding chrome.
  const pl = createPostPlaylistSource(postId);
  $effect(() => {
    pl.setPostId(postId);
  });

  // ── Post-specific side state ──────────────────────────────────────

  interface UserPublic {
    ref: number;
    username: string;
    display_name: string;
    bio?: string;
    avatar_url?: string | null;
    location?: string;
    member_since: string;
    post_count: number;
  }

  // AssetFieldValue + the formatter that reads it live in
  // $lib/fieldDisplay — display logic with no component state, and
  // (the reason it moved out) the only place a unit test can reach the
  // timezone and reference-resolution rules. See that module.

  let author = $state<UserPublic | null>(null);
  let liked = $state(false);
  let likeBusy = $state(false);

  // Per-asset field values, keyed by asset_id so going back to a
  // previously-viewed member serves from cache. Refetched as the
  // cursor moves to a not-yet-loaded asset.
  let fieldsByAsset = $state<Map<string, AssetFieldValue[]>>(new Map());

  // ── Whiteboard state ──────────────────────────────────────────────
  // Whiteboards are per-post brush sketches. The Tools dropdown's
  // Whiteboard item flips `whiteboardOpen`; the overlay component
  // owns the drawing surface and POSTs on Save, then onSaved fires
  // back here to refresh the sidebar list. We treat the API response
  // as a generic Comment row (annotation_type='whiteboard',
  // annotation_data carries the BrushContent JSON) and unpack here.
  interface WhiteboardRow {
    id: string;
    author_user_ref: number;
    body: string; // title (empty if untitled)
    created_at: string;
    annotation_data?: BrushContent | null;
  }
  let whiteboardOpen = $state(false);
  let whiteboards = $state<WhiteboardRow[]>([]);
  let whiteboardLoading = $state(false);
  let previewedWhiteboard = $state<WhiteboardRow | null>(null);
  // The session is the single source of truth for the whiteboard
  // canvas + tool panel. Created lazily so we don't allocate one
  // unless the user opens the surface; recreated on close so the
  // next session starts fresh (drafts aren't preserved across
  // close/reopen — that lands with the autosave phase).
  const WB_SOURCE_W = 1920;
  const WB_SOURCE_H = 1080;
  let whiteboardSession = $state<ReturnType<typeof createWhiteboardSession> | null>(null);
  let whiteboardSaving = $state(false);
  let whiteboardSaveError = $state<string | null>(null);
  // Whiteboard compact / rail state retired here — ToolPanelShell
  // owns the toggle (chevron in the panel header) + the localStorage
  // persistence under its own key (aa.viewer.paneCompact). Removing
  // the duplicate keeps a single source of truth for the flag.


  // OVERRIDE the built-in Details tool. The merge logic in
  // AssetViewer replaces any built-in tool whose id matches a host-
  // injected one, so registering Details here with id='details' takes
  // the Details slot entirely — post info / likes / comments /
  // whiteboard list / metadata are what "Details" means in the post
  // context. The standalone /assets/[id] route doesn't register this
  // and falls back to the generic asset-info Details body.
  //
  // Body lives as a snippet in this file's scope (postSocialPane
  // below) so the 25+ reactive references to PostHost-local state
  // (post, author, isOwner, whiteboards, currentFields, …) stay in
  // scope without a giant props surface. The SnippetBody adapter
  // resolves the snippet through hostHooks under the conventional
  // `tool:details` key.
  const postDetailsTool = defineSnippetTool({
    id: 'details',
    label: 'Details',
    order: 0,
    Icon: DetailsIcon,
    // Dynamic label — panel header + menubar trigger read
    // "{post title} Details" so the user always knows which post
    // they're viewing without the title also being duplicated in
    // the body. Falls back to plain "Details" on the brief render
    // tick before `post` has loaded.
    labelFn: () => (post?.title ? `${post.title} Details` : 'Details'),
    // Share the built-in Details Tips so the global gestures
    // (pan / zoom / reset / fullscreen / tile-toggle) stay
    // documented when PostHost takes the Details slot.
    Tips: DetailsTips,
  });

  // Read-only session for the sidebar-click preview overlay. Lazily
  // built from the previewed whiteboard's annotation_data; null when
  // no whiteboard is being previewed.
  let previewSession = $state<ReturnType<typeof createWhiteboardSession> | null>(null);
  $effect(() => {
    const wb = previewedWhiteboard;
    if (wb?.annotation_data) {
      const normalized = normalizeDoc(wb.annotation_data);
      const s = createWhiteboardSession(normalized.source_w || 1920, normalized.source_h || 1080);
      s.load(normalized);
      previewSession = s;
    } else {
      previewSession = null;
    }
  });

  function toggleWhiteboard() {
    if (previewedWhiteboard) previewedWhiteboard = null;
    if (whiteboardOpen) {
      // Closing — let the session die.
      whiteboardOpen = false;
      whiteboardSession = null;
      whiteboardSaveError = null;
    } else {
      // Opening — fresh session.
      whiteboardSession = createWhiteboardSession(WB_SOURCE_W, WB_SOURCE_H);
      whiteboardSaveError = null;
      whiteboardOpen = true;
    }
  }

  async function saveWhiteboard() {
    if (!whiteboardSession || !post || whiteboardSaving) return;
    const doc = whiteboardSession.doc;
    const empty = doc.layers.every((l) => l.items.length === 0);
    if (empty) {
      whiteboardSaveError = 'Draw something first.';
      return;
    }
    whiteboardSaving = true;
    whiteboardSaveError = null;
    try {
      const { error } = await api.POST('/posts/{id}/whiteboards', {
        params: { path: { id: post.id } },
        body: {
          content: {
            source_w: doc.source_w,
            source_h: doc.source_h,
            layers: doc.layers.map((l) => ({
              id: l.id,
              name: l.name,
              visible: l.visible,
              opacity: l.opacity,
              locked: l.locked ?? false,
              items: l.items.map((it) => ({ ...it })),
            })),
          },
        } as unknown as never,
      });
      if (error) {
        whiteboardSaveError = (error as { error?: string } | undefined)?.error ?? 'Save failed.';
        return;
      }
      // Refresh the sidebar list, then close the whiteboard back to
      // the regular sidebar — the user explicitly saved so they're
      // done with this sketch. They can open a fresh one anytime.
      onWhiteboardSaved();
      whiteboardOpen = false;
      whiteboardSession = null;
    } catch (e) {
      whiteboardSaveError = e instanceof Error ? e.message : 'Save failed.';
    } finally {
      whiteboardSaving = false;
    }
  }

  async function loadWhiteboards(id: string) {
    whiteboardLoading = true;
    try {
      const { data } = await api.GET('/posts/{id}/whiteboards', {
        params: { path: { id } },
      });
      if (data) {
        whiteboards = (data as unknown as WhiteboardRow[]).map((c) => ({
          id: c.id,
          author_user_ref: c.author_user_ref,
          body: c.body ?? '',
          created_at: c.created_at,
          annotation_data: c.annotation_data ?? null,
        }));
      }
    } catch {
      whiteboards = [];
    } finally {
      whiteboardLoading = false;
    }
  }

  // Refetch when the post id changes.
  $effect(() => {
    if (!post) return;
    void loadWhiteboards(post.id);
  });

  function onWhiteboardSaved() {
    if (post) void loadWhiteboards(post.id);
  }

  async function deleteWhiteboard(id: string) {
    if (!confirm('Delete this whiteboard?')) return;
    await api.DELETE('/comments/{id}', { params: { path: { id } } });
    if (post) void loadWhiteboards(post.id);
    if (previewedWhiteboard?.id === id) previewedWhiteboard = null;
  }

  const post = $derived(pl.aux.post);
  // #994: the post on screen is the one ASKED for. On an in-app move to
  // another post the host keeps showing the previous post until the new
  // data arrives (see the source comment above), so for that interval the
  // loaded post is not the requested one. Post-scoped actions act only on
  // the requested post: while the two disagree they are unavailable.
  const postCurrent = $derived(!!post && post.id.toLowerCase() === postId.toLowerCase());
  // The Post actions trigger and its pending stand-in swap when the post
  // changes. If focus was on one, it moves to the other rather than being
  // dropped to the page.
  let postActionsEl: HTMLElement | undefined = $state();
  let postActionsHadFocus = false;
  $effect.pre(() => {
    void postCurrent;
    postActionsHadFocus = !!postActionsEl && postActionsEl.contains(document.activeElement);
  });
  $effect(() => {
    void postCurrent;
    if (postActionsHadFocus) {
      postActionsHadFocus = false;
      postActionsEl?.querySelector<HTMLElement>('button')?.focus({ preventScroll: true });
    }
  });
  const currentItem = $derived(pl.source.items[pl.source.cursor] ?? null);
  const currentAssetId = $derived(currentItem?.id ?? null);
  // Title of the asset under the cursor, trimmed. Empty when there's
  // no item or the asset has no title set. The title surfaces in both
  // the top-bar title slot and the sidebar h1's subhead so the user
  // sees feedback as they navigate ↑/↓ through a multi-asset post.
  const currentAssetTitle = $derived((currentItem?.asset?.title ?? '').trim());
  // Whether to surface the asset title as distinct from the post
  // title — for single-asset posts they're often identical and
  // duplicating the text just adds noise.
  const showAssetSubtitle = $derived(
    currentAssetTitle !== '' && currentAssetTitle !== (post?.title ?? '').trim(),
  );
  // #1831 — a withheld member shows no fields, even ones cached from a
  // time it was readable: the plate renders instead, and nothing about
  // the asset may sit beside it.
  const memberWithheld = $derived(!!currentItem?.restricted);
  // #1828 header identity: the artwork under the cursor leads ("{asset}"
  // then a lighter "in {post}"), when the selected member is readable and
  // has its own name. A withheld member contributes nothing, so no title
  // cached from a readable moment leaks into the header.
  const headerAssetTitle = $derived(memberWithheld ? '' : currentAssetTitle);
  const headerPostTitle = $derived((post?.title ?? '').trim());
  const headerAssetFirst = $derived(headerAssetTitle !== '' && headerAssetTitle !== headerPostTitle);
  const currentFields = $derived<AssetFieldValue[]>(
    currentAssetId && !memberWithheld ? (fieldsByAsset.get(currentAssetId) ?? []) : [],
  );
  // #1831 — the current member's attribution claims, promoted out of the
  // generic list. Plain text only (`text`, never `html`): a credit or a
  // copyright notice is a claim someone typed, not markup. They describe
  // the MEMBER asset, which is not the post author. Empty when unset or
  // not readable by this caller (the server drops unreadable rows), and
  // then simply not shown.
  const PROMOTED_FIELDS = new Set(['credit', 'copyright']);
  const promotedText = (code: string) => {
    const f = currentFields.find((x) => x.field_code === code);
    return f ? formatFieldValue(f, t).text : '';
  };
  const memberCredit = $derived(promotedText('credit'));
  const memberCopyright = $derived(promotedText('copyright'));
  // The rest, for Technical details: everything except a PROMOTED claim
  // that is actually shown above, so nothing appears twice.
  const technicalFields = $derived(
    currentFields.filter(
      (f) => !(PROMOTED_FIELDS.has(f.field_code) && formatFieldValue(f, t).text !== ''),
    ),
  );

  // #1831 — "Comments" jump. Scrolls the Details panel (the docked aside
  // or the phone sheet: whichever scroll container holds the thread) to
  // the thread heading and focuses it. Never the page, the canvas or the
  // URL, and no new overlay: it finds the nearest scrollable ancestor and
  // scrolls only that, then focuses without letting the browser scroll
  // anything else.
  let commentsHeading: HTMLElement | undefined = $state();
  function jumpToComments() {
    const h = commentsHeading;
    if (!h) return;
    let el: HTMLElement | null = h.parentElement;
    while (el) {
      const oy = getComputedStyle(el).overflowY;
      if ((oy === 'auto' || oy === 'scroll') && el.scrollHeight > el.clientHeight) break;
      el = el.parentElement;
    }
    if (el) {
      const top = h.getBoundingClientRect().top - el.getBoundingClientRect().top + el.scrollTop - 8;
      el.scrollTo({ top: Math.max(0, top) });
    }
    h.focus({ preventScroll: true });
  }
  const isOwner = $derived(
    !!auth.user && !!post && auth.user.ref === post.author_user_ref,
  );
  // #981 — "delete this post" asks about the POST's author, not about
  // `isOwner`-as-a-proxy for anything else. It is spelled through
  // canDelete() rather than reusing isOwner directly so the global
  // posts.admin holder gets the item too.
  //
  // It falls back to the caller's GLOBAL capability set, which is the
  // documented ceiling: a TEAM-scoped grant is invisible to the client
  // and its holder sees no button even though the API would accept
  // them. See $lib/deletable for why that is not worked around.
  //
  // "Delete asset" is NOT here, and its absence is the #987 fix rather
  // than an omission. It asks about the asset's own owner_user_ref — a
  // post author does not automatically own every member, and an asset
  // owner may not have authored the post it appears in — so it was
  // never a post-shaped question. It now lives in AssetPlaylist, which
  // is the shell that always has an asset under the cursor, so the
  // asset-shaped /assets/{id} route gets the same affordance instead of
  // none at all.
  const canDeleteThisPost = $derived(
    !!post && canDelete('post', post.author_user_ref),
  );
  // #918 — two separate questions the header menu used to conflate.
  // `hasVisibleMembers` gates the items that ACT on the members ("add
  // all", "download all", "tag all"). `hasMenuItems` exists only so the
  // trigger doesn't open an empty panel — the single case where neither
  // an owner action nor a member action qualifies.
  const hasVisibleMembers = $derived(pl.source.items.length > 0);
  // Any signed-in reader now has at least one item — "save this post"
  // (#882) — so the empty-panel case narrowed to anonymous readers of
  // a memberless post they did not write.
  const hasMenuItems = $derived(
    hasVisibleMembers || isOwner || canDeleteThisPost || !!auth.user,
  );
  const postedRelative = $derived(post ? relativeTime(post.posted_at) : '');
  const postedAbsolute = $derived(post ? new Date(post.posted_at).toLocaleString() : '');

  // Load author + like state once the post resolves.
  $effect(() => {
    if (!post) return;
    void loadAuthor(post.author_user_ref);
    void loadLikeState(post.id);
  });

  // Load per-asset field values as the cursor moves.
  $effect(() => {
    const aid = currentAssetId;
    if (!aid) return;
    // #1831 — a withheld member is never asked about: its fields are not
    // this caller's to read, and the plate is all that renders.
    if (currentItem?.restricted) return;
    if (fieldsByAsset.has(aid)) return;
    void loadFields(aid);
  });

  async function loadAuthor(ref: number) {
    try {
      const { data } = await api.GET('/users/{ref}', {
        params: { path: { ref } },
      });
      if (data) author = data as UserPublic;
    } catch {
      // Soft-fail — author header renders a placeholder.
    }
  }

  async function loadLikeState(id: string) {
    try {
      const { data } = await api.GET('/posts/{id}/like', {
        params: { path: { id } },
      });
      if (data) liked = data.liked;
    } catch {
      liked = false;
    }
  }

  async function loadFields(assetId: string) {
    try {
      const { data } = await api.GET('/assets/{id}/fields', {
        params: { path: { id: assetId } },
      });
      if (data) {
        fieldsByAsset.set(assetId, data as AssetFieldValue[]);
        // Reassign to trigger reactive update.
        fieldsByAsset = new Map(fieldsByAsset);
      }
    } catch {
      // Soft-fail.
    }
  }

  async function toggleLike() {
    if (!post || likeBusy) return;
    likeBusy = true;
    const wasLiked = liked;
    liked = !wasLiked;
    post.like_count = Math.max(post.like_count + (wasLiked ? -1 : 1), 0);
    try {
      const path = { id: post.id };
      const { error: apiErr } = wasLiked
        ? await api.DELETE('/posts/{id}/like', { params: { path } })
        : await api.POST('/posts/{id}/like', { params: { path } });
      if (apiErr) {
        liked = wasLiked;
        post.like_count = Math.max(post.like_count + (wasLiked ? 1 : -1), 0);
      }
    } catch {
      liked = wasLiked;
      if (post) post.like_count = Math.max(post.like_count + (wasLiked ? 1 : -1), 0);
    } finally {
      likeBusy = false;
    }
  }

  async function gotoTag(tag: string) {
    const target = new URL(page.url.href);
    target.pathname = '/';
    target.searchParams.delete('post');
    target.searchParams.set('tag', tag);
    await goto(target.pathname + target.search);
  }

  // ── Formatters ────────────────────────────────────────────────────

  function relativeTime(iso: string): string {
    const d = new Date(iso).getTime();
    const now = Date.now();
    const sec = Math.round((now - d) / 1000);
    if (sec < 60) return 'just now';
    const min = Math.round(sec / 60);
    if (min < 60) return `${min}m ago`;
    const hr = Math.round(min / 60);
    if (hr < 24) return `${hr}h ago`;
    const day = Math.round(hr / 24);
    if (day < 30) return `${day}d ago`;
    const mo = Math.round(day / 30);
    if (mo < 12) return `${mo}mo ago`;
    return `${Math.round(mo / 12)}y ago`;
  }

  function initials(name: string): string {
    const parts = name.trim().split(/\s+/).slice(0, 2);
    return parts.map((p) => p[0]?.toUpperCase() ?? '').join('') || '?';
  }

  // Lifecycle housekeeping the shell doesn't own (the host owns body
  // scroll-lock indirectly via shell's onMount; nothing post-specific
  // to do here at the moment).
  onMount(() => {});
  onDestroy(() => {});

  // ── Collection-picker state ───────────────────────────────────────
  // The working set the picker operates on: the POST (#882). Saving the
  // post keeps the author's framing — title, description, the carousel's
  // order — as a reference that dies with their post.
  //
  // #1185 — there were two more entry points here, both writing ASSET
  // rows: "Add to collection…" in the viewer's Edit menu (the current
  // member) and "Add all to collection" in the playlist menu (every
  // member). They are gone. The reasoning against them is the one that
  // removed the collection page's asset grid: "the other lifts the
  // images out into your own shelf" was the pitch, and there is no shelf
  // to lift them onto any more — a collection shows posts only, so both
  // wrote `collection_resources` rows that nothing displays. Turning a
  // selection of members into a POST in a collection is the replacement
  // and it is #1161's.
  let pickerPostIds = $state<string[]>([]);
  let pickerOpen = $state(false);

  function openPickerForPost() {
    if (!post) return;
    pickerPostIds = [post.id];
    pickerOpen = true;
  }
  function closePicker() {
    pickerOpen = false;
  }

  // ── Recreate previews ─────────────────────────────────────────────
  // Calls POST /assets/{id}/preview — the server enqueues the right
  // preview.<kind> job at PriorityHigh with force=true (the endpoint's
  // default), which re-renders outputs that already exist.
  //
  // It did not always. Until #760 the job hit each handler's "this
  // variant is already in storage" check, skipped everything and
  // completed successfully, so this menu item returned 202 and changed
  // nothing — the click was a no-op wearing a success response. Do not
  // pass force:false here without meaning it.
  let recreating = $state<Record<string, boolean>>({});
  async function recreatePreviews(assetId: string) {
    if (recreating[assetId]) return;
    recreating[assetId] = true;
    const { error } = await api.POST('/assets/{id}/preview', {
      params: { path: { id: assetId } },
    });
    recreating[assetId] = false;
    if (error) {
      // Loud-fail so the user knows the click didn't take effect.
      // No toast utility yet; alert is the simplest visible feedback
      // until a proper notifications system lands.
      alert(
        'Recreate previews failed: ' +
          ((error as { error?: string }).error ?? 'unknown error'),
      );
    }
    // Success is silent — the variant URLs will refresh on next
    // browser load; the worker writes new bytes when it finishes.
  }

  // ── Stub actions ──────────────────────────────────────────────────
  // Hook slots exist so AssetViewer's Edit/File menus surface every
  // planned per-asset action. PostHost stubs each here with an alert
  // until the real implementations land. When a real implementation
  // arrives, swap the stub here — no component changes needed.
  function stubAction(label: string) {
    alert(`${label} — coming soon (stub).`);
  }
  // No longer a stub (#549): the viewer's Edit ▸ Edit tags is the
  // in-context entry to the asset edit route, which is where tags are
  // edited. Edit metadata stays stubbed on purpose — that route
  // deliberately does not offer `metadata`, because PATCH /assets/{id}
  // REPLACES the blob and the blob is extractor-written; per-field
  // metadata editing is #552. Pointing this item at a page that does
  // not do what it says would be the worse half of a stub.
  function editTags(id: string) {
    void goto(`/assets/${id}/edit`);
  }
  function editMetadata(_assetId: string) {
    stubAction('Edit metadata');
  }
  function downloadVariant(_assetId: string) {
    stubAction('Download variant');
  }
  function shareAsset(_assetId: string) {
    stubAction('Share asset');
  }
  function bulkDownloadZip() {
    stubAction('Download all as ZIP');
  }
  function bulkTag() {
    stubAction('Tag all');
  }
  function sharePlaylist() {
    stubAction('Share playlist');
  }
  // Manage access — the author-facing entry point onto post_acls
  // (#880). #667 made a `post_acls` row confer read and #875 notified
  // the grantee, but nothing in the product could write the row; this
  // menu item is that missing entry point. It sits with edit / delete
  // because it is an author-only mutation of the post, not a read-only
  // affordance like "share playlist" (which copies a link).
  let shareOpen = $state(false);

  function manageAccess() {
    shareOpen = true;
  }
  // ── Edit post (#1119) ─────────────────────────────────────────────
  //
  // This was `stubAction('Edit post')`. Every column the dialog writes
  // has been accepted by `PATCH /posts/{id}` for sprints, and no shipped
  // client sent that request except the cover dialog, which sent three
  // of them, so an author who wanted to fix a typo in a published title
  // had the API and no product.
  //
  // ⚠️ THE COVER ITEM WENT WITH IT, and that is the same decision #1264
  // made on the collection side rather than a cleanup taken in passing.
  // This menu carried a REAL "Cover and framing…" beside a STUBBED "Edit
  // post…", and the cover dialog's own note said what to do when the
  // editor arrived: "this becomes a section of it exactly as
  // CollectionCoverEditor is a section of EditCollectionModal (ADR 0091's
  // one-editing-surface ruling)". A second door onto one room is what
  // the owner's ruling refuses ("we shouldn't have more than one menu
  // to edit"), so there is one item and `PostCoverEditor` is a block
  // inside what it opens. Nothing about the cover's SEMANTICS moved with
  // it; see that component and EditPostModal's `coverBody`.
  let editOpen = $state(false);

  function editPost() {
    editOpen = true;
  }

  /** Re-read the post after a cover save, from the server rather than
   *  by patching the local copy: the write may have moved more than the
   *  two columns this dialog sent (`updated_at` at minimum, and the
   *  derived AI provenance whenever the cover changes), and a client
   *  that stitched its own answer would show a post that never existed.
   *  Same reasoning as the publish toggle above. */
  async function reloadPost() {
    if (!post) return;
    const { data } = await api.GET('/posts/{id}', { params: { path: { id: post.id } } });
    if (data) pl.aux.post = data as typeof pl.aux.post;
  }

  // ── Publish / unpublish (#1161, ADR 0091 decisions 6 + 7) ────────────
  // A post is a draft or it is published, and moving between the two is
  // a deliberate act with its own control. Before this the only way a
  // post reached the world was "the upload finished", and the only way
  // to take it back was to delete it.
  //
  // The item is author-and-moderator, mirroring the API: publishing
  // widens who can reach the post, so the server holds it to the same
  // narrow gate a change of `visibility` takes. `canDelete('post', …)`
  // is the client's existing spelling of "author, global posts.admin or
  // system.admin" — the same three the publish endpoint accepts — so it
  // is reused rather than restated. A team-scoped holder sees no button
  // and would be refused anyway; see $lib/deletable for why that
  // ceiling is not worked around.
  let publishBusy = $state(false);
  let publishError = $state<string | null>(null);

  const canPublishThisPost = $derived(
    !!post && canDelete('post', post.author_user_ref),
  );

  async function togglePublication() {
    if (!post || publishBusy) return;
    publishBusy = true;
    publishError = null;
    const path = post.draft ? '/posts/{id}/publish' : '/posts/{id}/unpublish';
    const { data, error } = await api.POST(path, {
      params: { path: { id: post.id } },
    });
    publishBusy = false;
    if (error || !data) {
      publishError =
        (error as { error?: string } | undefined)?.error ?? t('post_menu.publish_failed');
      return;
    }
    // Take the SERVER's post rather than flipping the flag locally. The
    // response is the same shape a GET returns, so whatever else the
    // move changed arrives with it — and a client that toggled its own
    // copy would keep showing "Unpublish" after a refusal the user
    // never saw.
    pl.aux.post = data as typeof pl.aux.post;
  }

  // ── Delete this post (#981) ───────────────────────────────────────
  // "Delete post" was stubAction() until that issue: the whole soft-
  // delete/restore arc (#930 ownership gates, #936 self-restore,
  // #920/#935 cache fan-out, #937 the trash page) was reachable only
  // through the API. It now opens the shared ConfirmDeleteDialog and
  // calls the real endpoint through $lib/deletable, which is also what
  // the collection page uses.
  //
  // The asset half of this moved to AssetPlaylist in #987 — see the
  // canDeleteThisPost comment above for why it was never post-shaped.

  let deleteTarget = $state<{
    id: string;
    title: string;
    ownerRef: number | null | undefined;
  } | null>(null);
  let deleteBusy = $state(false);
  let deleteError = $state<string | null>(null);

  function deletePost() {
    // #994: never offer to delete a post that is no longer the one asked for.
    if (!post || !postCurrent) return;
    deleteError = null;
    deleteTarget = {
      id: post.id,
      title: post.title ?? '',
      ownerRef: post.author_user_ref,
    };
  }

  function closeDeleteDialog() {
    if (deleteBusy) return;
    deleteTarget = null;
    deleteError = null;
  }

  // #994: a confirmation opened for one post does not survive a move to
  // another. Once a delete has been sent it is left to finish: its outcome
  // belongs to the post it was sent for.
  //
  // Closing it here cannot hand focus back the usual way: Modal returns it
  // to the Delete item or the Post actions trigger it came from, and the
  // move has removed both. So once Modal has had its turn, focus that
  // ended up nowhere (on the page body) goes to the pending Post actions,
  // which stays in the viewer. Focus on anything else is left alone.
  $effect(() => {
    if (deleteTarget && !deleteBusy && deleteTarget.id.toLowerCase() !== postId.toLowerCase()) {
      deleteTarget = null;
      deleteError = null;
      void tick().then(() => {
        const a = document.activeElement;
        if (!a || a === document.body) postActionsEl?.querySelector<HTMLElement>('button')?.focus({ preventScroll: true });
      });
    }
  });

  async function confirmDelete(reason: string) {
    const target = deleteTarget;
    if (!target || deleteBusy) return;
    // #994: the confirmation names a post that is no longer the one asked
    // for (the effect above closes it; this is the last line of defence).
    if (target.id.toLowerCase() !== postId.toLowerCase()) {
      deleteTarget = null;
      deleteError = null;
      return;
    }
    deleteBusy = true;
    deleteError = null;
    const err = await deleteEntity('post', target.id, reason);
    deleteBusy = false;
    if (err) {
      // Keep the dialog open so the message lands beside the button
      // that produced it.
      deleteError = err;
      return;
    }
    deleteTarget = null;

    // The post is gone; the surface showing it cannot stay. The
    // standalone route navigates away through `onDeleted` (back to where
    // the user came from, else the feed, replacing the viewer's history
    // entry, #994); the feed overlay closes back onto the feed underneath.
    // A failed exit still reaches the toast: the delete happened, and it
    // is acknowledged exactly once.
    //
    // Before the toast, so the acknowledgement arrives on the surface
    // the user lands on rather than over the one they just left. It is
    // not what keeps the toast alive: a toast raised while the viewer
    // dialog is still open is parented INTO it (it has to be — the
    // dialog owns the top layer), and no ordering here can guarantee
    // the dialog is gone, because `onClose` below may be the
    // close-to-origin policy and that `history.back()`s. Surviving a
    // host that ends is $lib/portal's job (#991).
    //
    // #994: if the user has meanwhile moved to another post, this surface
    // now shows that post, and the deleted one is already off screen. The
    // delete is still acknowledged (with Undo for the post it was sent
    // for), but the newer post is not routed away or closed.
    if (target.id.toLowerCase() === postId.toLowerCase()) {
      if (standalone) {
        try {
          await (onDeleted ? onDeleted(target.id) : goto('/', { replaceState: true }));
        } catch {
          // Wherever routing ended, the deletion is still reported below.
        }
      } else onClose();
    }
    await tick();

    toasts.push({
      message: t('delete_confirm.deleted_post'),
      href: '/account/trash',
      linkLabel: t('delete_confirm.view_trash'),
      action: {
        label: t('delete_confirm.undo'),
        run: () => undoDelete(target.id),
      },
    });
  }

  // The Undo in the delete toast. Safe to offer unconditionally: we
  // just performed the delete, so we ARE the deleter, and
  // auth.CanRestoreDeleted grants restore to the deleter. It can never
  // be an affordance the server refuses.
  async function undoDelete(id: string) {
    const err = await restoreEntity('post', id);
    if (err) {
      toasts.push({
        message: t('delete_confirm.undo_error'),
        tone: 'error',
        href: '/account/trash',
        linkLabel: t('delete_confirm.view_trash'),
      });
      return;
    }
    toasts.push({ message: t('delete_confirm.undone') });
  }
</script>

<AssetPlaylist
  source={pl.source}
  {onClose}
  {standalone}
  {onNavigateSibling}
  customTools={[postDetailsTool]}
  whiteboardSession={whiteboardOpen ? (whiteboardSession ?? undefined) : undefined}
  hostHooks={{
    [snippetToolHookKey('details')]: { body: postSocialPane },
    whiteboard: {
      // onActivate fires when the user picks Whiteboard from the
      // menubar's Tools picker. Open the overlay only if it isn't
      // already on so re-selecting the active tool stays a no-op.
      onActivate: () => { if (!whiteboardOpen) toggleWhiteboard(); },
      // onClose fires when the user switches away from Whiteboard
      // (picks Details / Sprite). Toggle the overlay off.
      onClose: toggleWhiteboard,
      // Save state — only meaningful while the overlay is mounted.
      // Compact pane state moved out of hostHooks: the shell owns
      // paneCompact now (bindable on AssetPlaylist below) so
      // there's a single source of truth across tools.
      saving: whiteboardSaving,
      saveError: whiteboardSaveError,
      onSave: whiteboardSession ? saveWhiteboard : undefined,
    },
  }}
  canvasOverlay={whiteboardOpen && whiteboardSession ? whiteboardCanvasSlot : undefined}
  titleSlot={postTitleSlot}
  fallbackTitle={headerPostTitle}
  onRecreatePreviews={isOwner ? recreatePreviews : undefined}
  onEditTags={isOwner ? editTags : undefined}
  onEditMetadata={isOwner ? editMetadata : undefined}
  onDownloadVariant={downloadVariant}
  onShareAsset={shareAsset}
/>

<!-- Canvas overlay snippet — rendered INSIDE AssetViewer's canvas
     area via the canvasOverlay slot. Covers only the asset, leaves
     the sidebar + top toolbar reachable. The tool panel lives in
     the playlist's right pane via metadataSlot swap (the
     whiteboardToolsPane snippet below). -->
{#snippet whiteboardCanvasSlot()}
  {#if whiteboardSession}
    <WhiteboardCanvas
      session={whiteboardSession}
      onClose={toggleWhiteboard}
    />
  {/if}
{/snippet}

<!-- whiteboardToolsPane + whiteboardHotkeys snippets retired:
     - The tool body lives in WhiteboardTool/Body.svelte, which
       AssetViewer mounts through the registry. The session +
       save/close/compact hooks reach it via hostHooks.whiteboard.
     - The hotkey list lives in WhiteboardTool/Tips.svelte and
       renders into the global TipsSection footer the shell owns.
     PostHost only keeps the canvas overlay snippet above, which
     still threads through AssetViewer's canvasOverlay slot. -->


{#if previewedWhiteboard && previewedWhiteboard.annotation_data && previewSession}
  <!-- Read-only preview of a saved whiteboard. Lightweight modal
       wrapping a non-interactive BrushCanvas — no toolbar, just the
       sketch + a Close button. Clicking the backdrop closes. -->
  <!-- svelte-ignore a11y_click_events_have_key_events a11y_no_static_element_interactions -->
  <div
    class="fixed inset-0 z-[60] flex items-center justify-center bg-black/80 backdrop-blur-sm"
    onclick={(e) => { if (e.target === e.currentTarget) previewedWhiteboard = null; }}
    role="dialog"
    aria-label={t('whiteboard.preview_dialog_label')}
  >
    <div class="relative max-h-[90vh] max-w-[90vw] rounded-lg border border-border bg-surface shadow-2xl">
      <header class="flex items-center justify-between border-b border-border px-3 py-2 text-xs">
        <span class="truncate text-fg">{previewedWhiteboard.body || t('whiteboard.untitled_sketch')}</span>
        <button
          type="button"
          onclick={() => (previewedWhiteboard = null)}
          class="inline-flex h-7 w-7 items-center justify-center rounded text-fg-muted hover:bg-danger hover:text-white"
          title={t('whiteboard.close_esc_title')}
          aria-label={t('whiteboard.close_preview')}
        >
          <svg xmlns="http://www.w3.org/2000/svg" width="14" height="14" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round"><line x1="18" y1="6" x2="6" y2="18"/><line x1="6" y1="6" x2="18" y2="18"/></svg>
        </button>
      </header>
      <div
        class="relative bg-white"
        style:width="80vw"
        style:height="calc(80vw * {previewedWhiteboard.annotation_data.source_h / previewedWhiteboard.annotation_data.source_w})"
        style:max-height="80vh"
      >
        <BrushCanvas session={previewSession} readOnly />
      </div>
    </div>
  </div>
{/if}

{#if pickerOpen}
  <CollectionPicker
    postIds={pickerPostIds}
    onClose={closePicker}
  />
{/if}

<!-- The viewer header's title block (#1828, compact): ONE line inside the
     viewer's title area. The artwork under the cursor leads: its own title
     is primary and keeps its room, and the post follows as lighter context
     ("in {post}") that gives way first, changing with ↑ / ↓. Without a
     distinct readable member title (none, the same as the post, withheld)
     the post title stands alone; an unnamed post leaves the asset alone.
     While the whiteboard is open the post title leads with "Whiteboard".
     Each piece keeps its full text in the DOM and in `title`. The
     primary is as wide as its text, up to the whole title area, so a short
     name has its context right beside it; the context takes what is left
     and ellipsizes first (the same allocation as ViewerMenuBar). The author
     is not repeated here: it leads the post Details identity block. -->
{#snippet postTitleSlot()}
  {#if post}
    {#if whiteboardOpen || !headerAssetFirst}
      <span
        class="truncate text-sm font-medium text-fg sm:text-base"
        style="flex: 0 0 auto; min-width: 0; max-width: 100%"
        title={headerPostTitle || t('viewer_menu.untitled')}
        data-testid="viewer-title-primary"
      >
        {headerPostTitle || t('viewer_menu.untitled')}
      </span>
      {#if whiteboardOpen}
        <span
          class="truncate text-xs text-fg-muted sm:text-sm"
          style="flex: 0 1 auto; min-width: 0"
          data-testid="viewer-title-secondary"
          ><span aria-hidden="true">· </span>{t('whiteboard.title_slot_label')}</span
        >
      {/if}
    {:else}
      <span
        class="truncate text-sm font-medium text-fg sm:text-base"
        style="flex: 0 0 auto; min-width: 0; max-width: 100%"
        title={headerAssetTitle}
        data-testid="viewer-title-primary"
      >
        {headerAssetTitle}
      </span>
      {#if headerPostTitle}
        <span
          class="truncate text-xs text-fg-muted sm:text-sm"
          style="flex: 0 1 auto; min-width: 0"
          title={headerPostTitle}
          data-testid="viewer-title-secondary"
          >{' '}{t('viewer_menu.title_in_post', { post: headerPostTitle })}</span
        >
      {/if}
    {/if}
  {/if}
{/snippet}


<!-- Post-specific sidebar content. AssetPlaylist threads this through
     into AssetViewer's metadataSlot prop. Closure-captures post +
     author + currentFields so it stays reactive as the cursor moves
     through the playlist. -->
{#snippet postSocialPane()}
  {#if post}
    <!-- Sidebar header — avatar + author + 3-dot menu. The menu
         carries PLAYLIST-LEVEL actions (operate on every asset in the
         post, or on the post itself). Per-asset actions live in the
         top toolbar's File/Edit menus where they belong; keeping the
         two surfaces separated avoids accidentally bulk-editing
         when the user meant to touch just one asset. Owner-gated
         items render only when the viewer is the post owner — non-
         owners see a shorter menu of read-only actions. -->
    <header class="flex items-start gap-3 border-b border-border p-4">
      <div class="flex h-12 w-12 shrink-0 items-center justify-center rounded-full bg-accent/20 text-sm font-semibold text-accent">
        {#if author?.avatar_url}
          <img src={author.avatar_url} alt="" class="h-full w-full rounded-full object-cover" />
        {:else if author}
          {initials(author.display_name)}
        {:else}
          ?
        {/if}
      </div>
      <div class="min-w-0 flex-1">
        <a
          href="/users/by-username/{author?.username ?? ''}"
          class="block truncate text-sm font-semibold text-fg hover:underline"
          title={author?.display_name}
        >
          {author?.display_name ?? `user ${post.author_user_ref}`}
        </a>
        <p class="truncate text-xs text-fg-muted">
          {#if author}@{author.username} · {t('user_meta.post_count', { n: author.post_count })}{/if}
        </p>
        {#if post.author_user_ref}
          <!-- FollowButton self-hides when the viewer IS the author,
               so this surface stays clean for the post-owner case
               without a parent-side conditional. -->
          <div class="mt-1.5">
            <FollowButton targetRef={post.author_user_ref} compact />
          </div>
        {/if}
      </div>
      <!-- #918 — the menu is about the POST; only the items that act on
           the members are about the members. One `items.length > 0`
           around the whole panel meant a post rendering no visible
           members stripped its own author of edit, delete and (since
           #915 moved it in here) manage access.

           A post reaches zero members without anyone deleting it: its
           only asset gets soft-deleted, or it never had one (an article,
           ADR 0073). The author is then the one person who could still
           act on it and the only one shown nothing to act with.

           `hasMenuItems` keeps the trigger from opening an empty panel
           in the one case where nothing at all qualifies — a reader on a
           memberless post they did not write. -->
      <!-- #994: while the requested post is still loading, the previous post
           stays on screen but its actions do not: an aria-disabled
           stand-in with the same look and name takes the trigger's place
           (Menu has no disabled state), and focus moves between the two. -->
      {#if hasMenuItems}
       <span class="inline-flex" bind:this={postActionsEl}>
       {#if !postCurrent}
        <button
          type="button"
          aria-disabled="true"
          aria-label={t('post_menu.actions_button')}
          title={t('post_menu.actions_button')}
          data-testid="post-actions-pending"
          class="inline-flex cursor-default rounded-full focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring"
        >
          <span class="inline-flex h-8 w-8 items-center justify-center rounded-full text-fg-muted opacity-50">
            <svg xmlns="http://www.w3.org/2000/svg" width="16" height="16" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true">
              <circle cx="12" cy="5" r="1.5" />
              <circle cx="12" cy="12" r="1.5" />
              <circle cx="12" cy="19" r="1.5" />
            </svg>
          </span>
        </button>
       {:else}
        <Menu
          align="right"
          panelClass="min-w-[12rem]"
          triggerClass="inline-flex rounded-full focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring"
        >
          {#snippet trigger({ open })}
            <span
              class="inline-flex h-8 w-8 items-center justify-center rounded-full text-fg-muted hover:bg-surface-elevated hover:text-fg"
              class:bg-surface-elevated={open}
              aria-label={t('post_menu.actions_button')}
              title={t('post_menu.actions_button')}
            >
              <svg xmlns="http://www.w3.org/2000/svg" width="16" height="16" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round">
                <circle cx="12" cy="5" r="1.5" />
                <circle cx="12" cy="12" r="1.5" />
                <circle cx="12" cy="19" r="1.5" />
              </svg>
            </span>
          {/snippet}
          <!-- #882 — save the POST itself, as a reference. Above the
               member actions because it is the one people reach for:
               the whole post is what they saw. It is offered to every
               signed-in reader, not just the author — the server
               decides what may be collected by whether the caller can
               READ it, and this surface has already read it. -->
          {#if auth.user}
            <button type="button" role="menuitem" onclick={openPickerForPost} data-testid="post-add-to-collection" class="block w-full px-3 py-1.5 text-left text-sm text-fg hover:bg-surface-elevated">
              {t('post_menu.add_to_collection')}
            </button>
          {/if}
          {#if hasVisibleMembers}
            <button type="button" role="menuitem" onclick={bulkDownloadZip} class="block w-full px-3 py-1.5 text-left text-sm text-fg hover:bg-surface-elevated">
              {t('playlist_actions.download_all_zip')}
            </button>
            <button type="button" role="menuitem" onclick={sharePlaylist} class="block w-full px-3 py-1.5 text-left text-sm text-fg hover:bg-surface-elevated">
              {t('playlist_actions.share_playlist')}
            </button>
          {/if}
          {#if isOwner}
            {#if hasVisibleMembers}
              <div class="my-1 h-px bg-border"></div>
            {/if}
            <button type="button" role="menuitem" onclick={manageAccess} data-testid="post-manage-access" class="block w-full px-3 py-1.5 text-left text-sm text-fg hover:bg-surface-elevated">
              {t('post_menu.manage_access')}
            </button>
            {#if hasVisibleMembers}
              <button type="button" role="menuitem" onclick={bulkTag} class="block w-full px-3 py-1.5 text-left text-sm text-fg hover:bg-surface-elevated">
                {t('playlist_actions.bulk_tag')}
              </button>
            {/if}
            <button type="button" role="menuitem" onclick={editPost} data-testid="post-edit" class="block w-full px-3 py-1.5 text-left text-sm text-fg hover:bg-surface-elevated">
              {t('post_menu.edit_post')}
            </button>
          {/if}
          <!-- Delete sits OUTSIDE the isOwner block (#981). Every other
               item up there is author-only by design — manage access is
               a disclosure lever (canWidenPostAccess), edit is
               authorship. Delete is not: canMutatePost accepts a global
               posts.admin holder, which is the instance moderator role,
               and hiding the item from them would mean moderation had
               to happen through the API. -->
          {#if canPublishThisPost}
            {#if isOwner || hasVisibleMembers}
              <div class="my-1 h-px bg-border"></div>
            {/if}
            <button
              type="button"
              role="menuitem"
              onclick={togglePublication}
              disabled={publishBusy}
              data-testid="post-publish-toggle"
              class="block w-full px-3 py-1.5 text-left text-sm text-fg hover:bg-surface-elevated disabled:opacity-50"
            >
              {post?.draft ? t('post_menu.publish_post') : t('post_menu.unpublish_post')}
            </button>
          {/if}
          {#if canDeleteThisPost}
            {#if isOwner || hasVisibleMembers || canPublishThisPost}
              <div class="my-1 h-px bg-border"></div>
            {/if}
            <button type="button" role="menuitem" onclick={deletePost} data-testid="post-delete" class="block w-full px-3 py-1.5 text-left text-sm text-danger hover:bg-danger-container">
              {t('post_menu.delete_post')}
            </button>
          {/if}
        </Menu>
       {/if}
       </span>
      {/if}
    </header>

    <div class="p-4 text-sm">
      <!-- Post title retired from the body — the panel header now
           reads "{post title} Details" so duplicating it here was
           noise. Visibility chips + description stay (they're
           post-level, not redundant with the header). -->

      <div class="mb-3 flex flex-wrap gap-1.5">
        <!-- The draft badge sits FIRST and reads louder than the
             visibility chip beside it, because the two say different
             things and the loud one is the surprising one: `public`
             here means "who may read it once published", and a reader
             who saw only that chip on an unpublished post would
             reasonably conclude the work was live. #1161. -->
        {#if post.draft}
          <span
            data-testid="post-draft-badge"
            class="inline-flex items-center rounded-full bg-warning-container px-2 py-0.5 text-xs font-medium text-on-warning-container"
          >
            {t('post_menu.draft_badge')}
          </span>
        {/if}
        <span class="inline-flex items-center rounded-full bg-surface-elevated px-2 py-0.5 text-xs text-fg-muted">
          {post.visibility}
        </span>
        {#if post.team_id}
          <span class="inline-flex items-center rounded-full bg-accent/20 px-2 py-0.5 text-xs text-accent">
            {t('post_badges.team')}
          </span>
        {/if}
      </div>

      {#if post.description}
        <p class="mb-4 whitespace-pre-wrap text-fg-muted">{post.description}</p>
      {/if}

      <!-- #1831 — the conversation, findable from the top: one labelled
           action that takes the reader to the thread below (same panel,
           same thread instance) rather than making them scroll past the
           metadata to discover it exists. -->
      <div class="mb-4">
        <button
          type="button"
          onclick={jumpToComments}
          class="inline-flex items-center gap-1.5 rounded-md border border-border px-3 py-1.5 text-sm text-fg hover:border-fg-muted/60 hover:bg-surface-elevated focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring"
          data-testid="post-comments-jump"
        >
          <svg xmlns="http://www.w3.org/2000/svg" width="14" height="14" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true">
            <path d="M21 11.5a8.38 8.38 0 0 1-.9 3.8 8.5 8.5 0 0 1-7.6 4.7 8.38 8.38 0 0 1-3.8-.9L3 21l1.9-5.7a8.38 8.38 0 0 1-.9-3.8 8.5 8.5 0 0 1 4.7-7.6 8.38 8.38 0 0 1 3.8-.9h.5a8.48 8.48 0 0 1 8 8v.5z" />
          </svg>
          {t('post_host.comments_heading')}
          <span class="text-fg-muted">{post.comment_count}</span>
        </button>
      </div>

      {#if !memberWithheld && (showAssetSubtitle || memberCredit || memberCopyright)}
        <!-- Per-asset subhead — updates as ↑/↓ moves between assets
             within the post. Grouped under an "Asset Details"
             section header so the user sees this block is about the
             specific asset they're focused on (versus the post as a
             whole, which the header + chips above represent).
             #1831: the member's own credit and copyright lead here, as
             claims about THIS asset, kept apart from the post's author
             above. Never for a withheld member. -->
        <section class="mb-4 border-t border-border pt-3" data-testid="post-member-details">
          <h3 class="mb-1 text-xs font-medium uppercase tracking-wide text-fg-muted">{t('post_host.asset_details_heading')}</h3>
          {#if showAssetSubtitle}
            <p class="text-sm text-fg" title={currentAssetTitle}>
              {#if pl.source.items.length > 1}
                <span class="font-mono text-xs text-fg-muted/70">{pl.source.cursor + 1}/{pl.source.items.length}</span>
                <span class="mx-1.5 text-fg-muted/40">·</span>
              {/if}
              <span class="break-words">{currentAssetTitle}</span>
            </p>
          {/if}
          {#if memberCredit || memberCopyright}
            <dl class="mt-2 grid grid-cols-[auto_minmax(0,1fr)] gap-x-3 gap-y-1 text-xs">
              {#if memberCredit}
                <dt class="text-fg-muted">{t('asset_details.credit')}</dt>
                <dd class="min-w-0 whitespace-pre-line text-fg [overflow-wrap:anywhere]" data-testid="post-member-credit">{memberCredit}</dd>
              {/if}
              {#if memberCopyright}
                <dt class="text-fg-muted">{t('asset_details.copyright')}</dt>
                <dd class="min-w-0 whitespace-pre-line text-fg [overflow-wrap:anywhere]" data-testid="post-member-copyright">{memberCopyright}</dd>
              {/if}
            </dl>
          {/if}
        </section>
      {/if}

      {#if whiteboards.length > 0 || whiteboardLoading}
        <!-- Whiteboards section — list of saved brush sketches on
             this post. Collapsed by default so the sidebar leads
             with the social context. Click a row → mounts the
             read-only preview overlay. Owners get a small delete
             icon next to each row. -->
        <details class="mb-4 border-t border-border pt-3 text-xs aa-collapse">
          <summary class="cursor-pointer list-none text-xs font-medium uppercase tracking-wide text-fg-muted hover:text-fg">
            <span class="inline-flex items-center gap-1">
              <svg xmlns="http://www.w3.org/2000/svg" width="12" height="12" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2.5" stroke-linecap="round" stroke-linejoin="round" class="aa-chevron transition-transform">
                <polyline points="9 18 15 12 9 6" />
              </svg>
              {t('post_host.whiteboards_heading')}
              <span class="text-fg-muted/60">({whiteboards.length})</span>
            </span>
          </summary>
          <ul class="mt-3 space-y-1.5">
            {#each whiteboards as wb (wb.id)}
              <li class="group flex items-center gap-2 rounded p-1.5 hover:bg-surface-elevated">
                <button
                  type="button"
                  onclick={() => (previewedWhiteboard = previewedWhiteboard?.id === wb.id ? null : wb)}
                  class="flex flex-1 items-center gap-2 text-left"
                  title={t('whiteboard.preview_button_title')}
                >
                  <div class="flex h-10 w-14 shrink-0 items-center justify-center rounded border border-border bg-surface text-fg-muted">
                    <svg xmlns="http://www.w3.org/2000/svg" width="18" height="18" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round">
                      <rect x="2" y="3" width="20" height="14" rx="2" />
                      <line x1="8" y1="21" x2="16" y2="21" />
                      <line x1="12" y1="17" x2="12" y2="21" />
                    </svg>
                  </div>
                  <div class="min-w-0 flex-1">
                    <div class="truncate text-xs font-medium text-fg">
                      {wb.body || t('whiteboard.untitled_sketch')}
                    </div>
                    <div class="text-[10px] text-fg-muted">
                      {relativeTime(wb.created_at)}
                    </div>
                  </div>
                </button>
                {#if auth.user?.ref === wb.author_user_ref || isOwner}
                  <button
                    type="button"
                    onclick={() => deleteWhiteboard(wb.id)}
                    class="opacity-0 group-hover:opacity-100 hover:text-danger"
                    title={t('whiteboard.delete_button')}
                    aria-label={t('whiteboard.delete_button')}
                  >
                    <svg xmlns="http://www.w3.org/2000/svg" width="14" height="14" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round">
                      <polyline points="3 6 5 6 21 6" />
                      <path d="M19 6l-1 14a2 2 0 0 1-2 2H8a2 2 0 0 1-2-2L5 6" />
                    </svg>
                  </button>
                {/if}
              </li>
            {/each}
            {#if whiteboards.length === 0 && !whiteboardLoading}
              <li class="px-1 py-1 text-[11px] italic text-fg-muted">
                {t('post_host.whiteboards_empty')}
              </li>
            {/if}
          </ul>
        </details>
      {/if}

      {#if technicalFields.length > 0}
        <!-- Per-asset metadata — collapsed by default so the sidebar
             leads with the social context. Users who want the full
             field dump click to expand; their open/closed choice
             persists per-browser via <details>'s name attribute is
             scoped by Svelte's reactivity, so the OS keeps it the
             way they left it across reloads of the same key. -->
        <details class="mb-4 border-t border-border pt-3 text-xs aa-collapse">
          <summary class="cursor-pointer list-none text-xs font-medium uppercase tracking-wide text-fg-muted hover:text-fg">
            <span class="inline-flex items-center gap-1">
              <svg xmlns="http://www.w3.org/2000/svg" width="12" height="12" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2.5" stroke-linecap="round" stroke-linejoin="round" class="aa-chevron transition-transform">
                <polyline points="9 18 15 12 9 6" />
              </svg>
              <!-- #1831: labelled Technical details; the existing word
                   "Metadata" stays in the count so the field list is
                   still named for what it is. -->
              {t('asset_details.technical')}
              <span class="text-fg-muted/60 normal-case">({t('post_host.metadata_heading')} · {technicalFields.filter((f) => formatFieldValue(f, t).text !== '').length})</span>
            </span>
          </summary>
          <!-- Two columns only where there is room for them. The
               value column is 1fr next to a max-content label, so on
               a phone-width sidebar it collapses to a couple of
               characters and wraps every value one letter per line.
               Below sm the pair stacks instead. -->
          <dl
            class="mt-3 grid grid-cols-1 gap-x-3 gap-y-1 sm:grid-cols-[max-content_1fr]"
            data-testid="post-metadata"
          >
            {#each technicalFields as f (f.field_id)}
              {@const val = formatFieldValue(f, t)}
              {#if val.text}
                <dt
                  class="mt-2 truncate text-fg-muted first:mt-0 sm:mt-0"
                  title={f.field_label || f.field_code}
                >
                  {f.field_label || f.field_code}
                </dt>
                <dd
                  class="min-w-0 break-words text-fg"
                  class:whitespace-pre-wrap={f.type === 'longtext' || f.type === 'rich_text'}
                  class:aa-rich={!!val.html}
                  data-testid="post-field-{f.field_code}"
                >
                  <!-- href is set only for a value that points at an
                       in-app route (a resolved reference). Everything
                       else renders exactly as it did before the
                       contract changed. -->
                  {#if val.html}
                    <!-- The app's only {@html}, and the only field
                         type that has any business being one (#816).
                         `html` is present for rich_text alone, and the
                         markup in it was reduced to the allowed set by
                         the server — on write AND on read, so a value
                         that never met a handler is covered too. See
                         app/internal/richtext and the note on
                         FieldDisplay.html. There is deliberately no
                         client-side sanitiser: one policy, server-side,
                         or two policies that disagree.

                         whitespace-pre-wrap stays on (see the class
                         above): these values are typed into a plain
                         textarea, so most of them are prose whose line
                         breaks are the only formatting they have. -->
                    {@html val.html}
                  {:else if val.href}
                    <a
                      href={val.href}
                      class="underline decoration-fg-muted/40 underline-offset-2 transition-colors hover:decoration-fg"
                      data-testid="post-field-link-{f.field_code}"
                    >
                      {val.text}
                    </a>
                  {:else if val.parts}
                    <!-- A set renders as a set. `parts` is present for
                         multi_select only; every other type takes the
                         plain-text branch below and renders exactly as
                         it did. -->
                    <span class="flex flex-wrap gap-1">
                      {#each val.parts as part (part)}
                        <span
                          class="inline-flex items-center rounded-full bg-surface-elevated px-2 py-0.5 text-[11px] text-fg"
                          data-testid="post-field-chip"
                        >{part}</span>
                      {/each}
                    </span>
                  {:else}
                    {val.text}
                  {/if}
                </dd>
              {/if}
            {/each}
          </dl>
        </details>
      {/if}

      {#if post.tags.length > 0}
        <div class="mb-4 flex flex-wrap gap-1.5">
          {#each post.tags as tag}
            <button
              type="button"
              onclick={() => gotoTag(tag)}
              class="rounded-full border border-border bg-surface-elevated px-2 py-0.5 text-xs text-fg-muted transition-colors hover:border-fg-muted/60 hover:text-fg"
            >
              #{tag}
            </button>
          {/each}
        </div>
      {/if}

      <div class="mt-4 flex items-center gap-3 border-t border-border pt-4">
        <button
          type="button"
          onclick={toggleLike}
          disabled={likeBusy}
          class="inline-flex items-center gap-1.5 rounded-md border border-border px-3 py-1.5 text-sm transition-colors disabled:opacity-50"
          class:text-fg={!liked}
          class:text-danger={liked}
          class:border-danger={liked}
          class:bg-danger-container={liked}
          aria-pressed={liked}
          title={liked ? t('post_host.unlike_button') : t('post_host.like_button')}
        >
          <svg xmlns="http://www.w3.org/2000/svg" width="16" height="16" viewBox="0 0 24 24" fill={liked ? 'currentColor' : 'none'} stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round">
            <path d="M20.84 4.61a5.5 5.5 0 0 0-7.78 0L12 5.67l-1.06-1.06a5.5 5.5 0 0 0-7.78 7.78l1.06 1.06L12 21.23l7.78-7.78 1.06-1.06a5.5 5.5 0 0 0 0-7.78z" />
          </svg>
          {post.like_count}
        </button>
        <span class="inline-flex items-center gap-1 text-sm text-fg-muted">
          <svg xmlns="http://www.w3.org/2000/svg" width="14" height="14" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round">
            <path d="M21 11.5a8.38 8.38 0 0 1-.9 3.8 8.5 8.5 0 0 1-7.6 4.7 8.38 8.38 0 0 1-3.8-.9L3 21l1.9-5.7a8.38 8.38 0 0 1-.9-3.8 8.5 8.5 0 0 1 4.7-7.6 8.38 8.38 0 0 1 3.8-.9h.5a8.48 8.48 0 0 1 8 8v.5z" />
          </svg>
          {post.comment_count}
        </span>
        <span class="ml-auto text-xs text-fg-muted" title={postedAbsolute}>{postedRelative}</span>
      </div>

      <!-- The thread reads the POST's comments setting from the host's
           copy, which reloadPost refreshes after every editor save: turn
           comments off in the editor and the composer goes; turn them
           back on and it returns, with no navigation (#1119 21d). -->
      <div class="mt-6">
        <!-- #1831 — the jump target: a real heading, focusable by script
             only (tabindex -1), so a screen reader lands on "Comments". -->
        <h3
          bind:this={commentsHeading}
          tabindex="-1"
          class="mb-3 rounded text-xs font-medium uppercase tracking-wide text-fg-muted focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring"
          data-testid="post-comments-heading"
        >
          {t('post_host.comments_heading')} <span class="text-fg-muted/60">({post.comment_count})</span>
        </h3>
        <CommentsThread
          postId={post.id}
          commentsEnabled={post.comments_enabled ?? true}
          onstale={reloadPost}
        />
      </div>
    </div>

    <!-- Mounted INSIDE this snippet, not at the component's top level,
         and that placement is load-bearing. AssetPlaylist renders the
         social pane inside a native <dialog>, which the browser puts in
         the top layer; Modal.svelte portals itself to the nearest OPEN
         <dialog> and falls back to <body>. Declared at the top level of
         PostHost there is no such ancestor, so the dialog wins the
         stacking contest and the share modal renders UNDERNEATH the
         viewer — present in the DOM, invisible, and unclickable. Driven
         in a browser that reads as "the menu item does nothing". -->
    <ShareEntityModal
      open={shareOpen}
      kind="post"
      id={post.id}
      onclose={() => (shareOpen = false)}
    />

    <!-- Same placement rule as the two dialogs around it (#1210, #1119):
         raised from a menu that lives inside the viewer dialog, so it has
         to be declared where Modal's portal can find that dialog.
         Declared at the top level of PostHost there is no open <dialog>
         ancestor, the viewer wins the stacking contest, and the editor
         renders UNDERNEATH it: present, invisible and unclickable, which
         reads as "the menu item does nothing".

         `onsaved` is `reloadPost`, not a local patch: the editor reports
         that something changed and the SERVER says what the post now is.
         Several of a post's fields are derived there (`updated_at` at
         minimum, and the AI provenance whenever the cover moves). -->
    <EditPostModal
      {post}
      open={editOpen}
      onclose={() => (editOpen = false)}
      onsaved={reloadPost}
    />

    <!-- Same placement rule, same reason (#981): the delete confirm is
         raised from menus that live inside the viewer dialog, so it has
         to be declared where Modal's portal can find that dialog. -->
    <ConfirmDeleteDialog
      open={deleteTarget !== null}
      kind="post"
      title={deleteTarget?.title}
      askReason={deleteTarget ? shouldAskReason(deleteTarget.ownerRef) : false}
      busy={deleteBusy}
      error={deleteError}
      onconfirm={confirmDelete}
      onclose={closeDeleteDialog}
    />
  {/if}
{/snippet}

<style>
  /* Collapse-section chevron — points right when closed, rotates 90°
     down when the parent <details> is open. Plain CSS rather than a
     Tailwind arbitrary-variant because Tailwind v3 has no built-in
     `open:` modifier for native <details>. */
  details.aa-collapse[open] > summary .aa-chevron {
    transform: rotate(90deg);
  }
  details.aa-collapse > summary::-webkit-details-marker {
    display: none;
  }

  /* rich_text values (#816). Tailwind's preflight zeroes the margins,
     list markers and heading sizes these tags ship with, so markup
     that arrived correctly would still render as one undifferentiated
     block without this.

     :global is required, not sloppiness: {@html} content is inserted
     at runtime and never gets Svelte's scope class, so a scoped rule
     would not match it. Every selector is nested under .aa-rich, which
     only the one <dd> that renders markup carries, so nothing here can
     reach the rest of the panel. */
  .aa-rich :global(p),
  .aa-rich :global(ul),
  .aa-rich :global(ol),
  .aa-rich :global(blockquote) {
    margin: 0.5em 0;
  }
  .aa-rich > :global(:first-child) {
    margin-top: 0;
  }
  .aa-rich > :global(:last-child) {
    margin-bottom: 0;
  }
  .aa-rich :global(ul),
  .aa-rich :global(ol) {
    padding-left: 1.25em;
  }
  .aa-rich :global(ul) {
    list-style: disc;
  }
  .aa-rich :global(ol) {
    list-style: decimal;
  }
  .aa-rich :global(li) {
    margin: 0.15em 0;
  }
  /* h3/h4 are the deepest headings the policy allows — the panel owns
     everything above them — so they read as emphasis, not as titles
     competing with the post's own. */
  .aa-rich :global(h3),
  .aa-rich :global(h4) {
    margin: 0.75em 0 0.25em;
    font-weight: 600;
  }
  .aa-rich :global(h3) {
    font-size: 1.05em;
  }
  .aa-rich :global(blockquote) {
    border-left: 2px solid var(--color-border, currentColor);
    padding-left: 0.75em;
    opacity: 0.85;
  }
  .aa-rich :global(a) {
    text-decoration: underline;
    text-underline-offset: 2px;
  }
</style>
