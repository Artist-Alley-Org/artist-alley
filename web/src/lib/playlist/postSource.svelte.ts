// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// Post → AssetPlaylist source adapter.
//
// A Post is, structurally, an AssetPlaylist with social skin:
//   - items[]  = post.members
//   - cursor   = which member is showing
//   - title    = post.title
// Plus a sidebar of author / description / likes / comments / tags
// that the host (PostHost.svelte) provides via the contextSlot prop.
//
// This file is just the wiring: fetch the post, map members to
// PlaylistItem shape, expose the post object so the host can build
// its sidebar. The actual playlist behaviour (navigation, cursor
// persistence, filmstrip render) lives in AssetPlaylist.svelte.

import { api } from '$api/client';
import { t } from '$stores/lang.svelte';
import type { PlaylistSource, PlaylistItem } from './types';
import type { ViewAsset } from '$components/viewers/controller';

// Subset of the API's Post shape we actually use here. Keeping it
// local avoids importing the full openapi-generated type just to
// read four fields.
export interface PostForPlaylist {
  id: string;
  author_user_ref: number;
  title: string;
  description: string;
  visibility: 'private' | 'followers' | 'public';
  /** The post is unpublished (#1161, ADR 0091 decision 7). Present on
   *  every post the API returns; declared optional here only because
   *  this local mirror of the schema is hand-written and older cached
   *  payloads may predate the field. */
  draft?: boolean;
  /** Whether the post takes new ordinary comments (#1119 sprint 21d).
   *  Present on every post the API returns; optional here for the same
   *  reason `draft` is. Absent reads as true, which is what every post
   *  was before the setting existed. */
  comments_enabled?: boolean;
  cover_asset_id?: string | null;
  posted_at: string;
  like_count: number;
  comment_count: number;
  tags: string[];
  members: Array<{
    asset_id: string;
    sort_order: number;
    /** #883 — true when the viewer may not see this member. `asset` is
     *  then ABSENT (hence optional below) and `owner_display_name` is the
     *  only asset-derived value present. */
    restricted?: boolean;
    owner_display_name?: string;
    asset?: {
      id: string;
      title?: string;
      file_hash?: string | null;
      file_extension?: string | null;
      asset_type?: number | null;
      metadata?: Record<string, unknown> | null;
      preview_available?: boolean;
      /** #1828 — this member's pipeline state (PostMember.asset is the
       *  Asset schema). Absent with the rest of `asset` when withheld. */
      processing_status?: ViewAsset['processing_status'];
      /** #981 — the ASSET's owner, which is not the post's author.
       *  Absent on a withheld member (the whole `asset` object is). */
      owner_user_ref?: number | null;
      /** #1243 / ADR 0094 — THIS MEMBER'S OWN declaration, which is not
       *  the post's derived one below. In a mixed post they disagree by
       *  design: the post says `generated` because one contributor
       *  does, and the member beside it says nothing at all. Absent
       *  means UNDECLARED, never `none`. */
      ai_provenance?: string | null;
      /** #1830 — uploaded subtitle tracks, if a payload ever carries
       *  them. Post members do not today (only GET /assets/{id} attaches
       *  them), so this is normally absent, which means NOT KNOWN. */
      subtitle_tracks?: ViewAsset['subtitle_tracks'];
      /** #1835 — every configured rung exists and is readable for the
       *  caller (the server sets it per member). */
      ladder_available?: boolean;
    };
  }>;
  team_id?: string | null;
  created_at: string;
  updated_at: string;
}

/** Reactive PostPlaylistSource. The state object satisfies the
 *  PlaylistSource contract and exposes the underlying post object
 *  separately so the host can build its sidebar without re-fetching.
 *
 *  Usage in a host:
 *    const src = createPostPlaylistSource(postId);
 *    <AssetPlaylist source={src.source} contextSlot={...}>
 *      {#if src.post}...author header etc...{/if}
 *
 *  Why a factory + reactive state object instead of a class: Svelte 5
 *  `$state` rune semantics work best on plain reactive objects. The
 *  factory closes over the fetch + writes into the same state object
 *  the shell is bound to.
 */
export function createPostPlaylistSource(postId: string) {
  // Reactive state container. The shell binds to `state` directly;
  // we mutate its fields and the shell re-renders.
  const state = $state<PlaylistSource>({
    kind: 'post',
    id: postId,
    title: '',
    items: [],
    cursor: 0,
    loading: true,
    error: null,
    removeItem,
  });

  // Side-state the host (PostHost.svelte) needs for its sidebar but
  // the shell doesn't care about. Kept on the factory's return
  // value rather than on the PlaylistSource interface itself.
  const aux = $state<{
    post: PostForPlaylist | null;
  }>({
    post: null,
  });

  /** PlaylistSource.removeItem — see types.ts for why the source owns
   *  this instead of the shell splicing the array itself.
   *
   *  Drops the member locally rather than re-fetching the post. A
   *  reload would work and would reset the cursor to the first item,
   *  so deleting member 7 of 9 would silently jump the user back to
   *  member 1. The 204 is authority enough that the row is gone. */
  function removeItem(itemId: string): number {
    const idx = state.items.findIndex((i) => i.id === itemId);
    if (idx >= 0) {
      state.items.splice(idx, 1);
      // Clamp: dropping the item under the cursor would otherwise leave
      // it one past the end, and the shell would render nothing at all.
      if (state.cursor > state.items.length - 1) {
        state.cursor = Math.max(0, state.items.length - 1);
      }
    }
    return state.items.length;
  }

  // Generation counter for stale-fetch protection. When the user
  // navigates between posts faster than the network resolves (←/→
  // hammered through the feed), each fetch tags itself with `gen`
  // at the start and bails on commit if `gen !== generation` —
  // prevents the older slower fetch from overwriting the newer one.
  let generation = 0;

  // Tracked separately from postId-the-parameter so callers can
  // re-target without recreating the factory. setPostId() updates
  // this and triggers a non-destructive fetch (old items stay on
  // screen until the new data arrives — see load()'s atomic swap).
  let currentPostId = postId;

  async function load() {
    const gen = ++generation;
    // Atomic swap pattern: don't wipe `items` / `aux.post` here.
    // The shell keeps showing the previous post while the fetch
    // resolves, so the AssetViewer + ViewerMenuBar stay mounted and
    // there's no flicker. We only flip `loading` true on the very
    // first load (when there's nothing to show); subsequent
    // navigations between posts are silent from the viewer's POV.
    if (state.items.length === 0) state.loading = true;
    state.error = null;
    try {
      const { data, error: apiErr } = await api.GET('/posts/{id}', {
        params: { path: { id: currentPostId } },
      });
      if (gen !== generation) return; // stale — newer fetch in flight
      if (apiErr || !data) {
        throw new Error(
          (apiErr as { error?: string } | undefined)?.error ?? t('playlist.err_load_post'),
        );
      }
      const post = data as PostForPlaylist;
      // Commit phase — all-or-nothing swap so the shell never sees
      // a half-loaded post.
      aux.post = post;
      state.id = post.id;
      state.title = post.title || t('common.untitled');
      // #883 — a member the viewer may not see arrives WITHOUT its
      // `asset` object. The `?? ''` / `?? null` defaults below already
      // survive that, but silently: the item would render as an ordinary
      // untitled asset with no preview, indistinguishable from one whose
      // derivatives simply have not finished. The flag is what makes the
      // shell state the restriction instead of guessing.
      state.items = (post.members ?? []).map(
        (m): PlaylistItem => ({
          id: m.asset_id,
          restricted: !!m.restricted,
          ownerDisplayName: m.owner_display_name ?? null,
          asset: {
            id: m.asset_id,
            title: m.asset?.title ?? '',
            file_extension: m.asset?.file_extension ?? null,
            file_hash: m.asset?.file_hash ?? null,
            asset_type: m.asset?.asset_type ?? null,
            metadata: m.asset?.metadata ?? null,
            preview_available: m.asset?.preview_available ?? false,
            // #1828 — passed through as sent, never defaulted. A withheld
            // member has no `asset`, so this is null for it and nothing
            // is reconstructed; the restricted branch renders first.
            processing_status: m.asset?.processing_status ?? null,
            // #981 — the delete affordance asks about the ASSET's
            // owner, not the post's author. Undefined on a withheld
            // member, which is correct: no owner, no ownership claim.
            owner_user_ref: m.asset?.owner_user_ref ?? null,
            // #1243 — THE MEMBER'S OWN declaration, read off the member
            // and never off `post.ai_provenance`. This is the second of
            // the two hand-written ViewAsset mappers (assetSource's
            // `toItem` is the other); they share no code, so a field
            // added to one reaches one route.
            //
            // ⛔ Sourcing this from the post would mark every member of
            // a mixed post as AI, which is a fabricated claim about
            // whichever maker was never asked — the error ADR 0094
            // decision 2 exists to prevent, arriving through the UI
            // instead of through the column.
            ai_provenance: m.asset?.ai_provenance ?? null,
            // #1830 — kept when the member carries it; otherwise left
            // undefined (NOT KNOWN), never defaulted to [], so the media
            // body looks up the one member it mounts. A withheld member
            // has no `asset` and is never mounted as media.
            subtitle_tracks: m.asset?.subtitle_tracks,
            // #1835 — the member's own caller-scoped flag; absent on a
            // withheld member (no `asset`), which then assumes no rung.
            ladder_available: m.asset?.ladder_available ?? null,
          },
        }),
      );
      // Reset cursor on post change — default to the cover member if
      // pinned, else 0. Same policy PostModal used.
      state.cursor = 0;
      if (post.cover_asset_id) {
        const idx = state.items.findIndex((it) => it.id === post.cover_asset_id);
        if (idx >= 0) state.cursor = idx;
      }
    } catch (e) {
      if (gen !== generation) return;
      state.error = e instanceof Error ? e.message : t('common.failed_to_load');
    } finally {
      if (gen === generation) state.loading = false;
    }
  }

  /** Re-target the source at a different post. Triggers a fresh
   *  fetch but keeps the previous post's items + sidebar data visible
   *  until the new data arrives — the shell never tears down its
   *  viewer, so menu bar / dialog chrome stay static. Used by hosts
   *  that swap posts in-place (browse-feed sibling navigation). */
  function setPostId(nextPostId: string) {
    // The guard reads ONLY the id. It used to be
    // `nextPostId === currentPostId && state.items.length > 0`, and the
    // second half was an infinite loop waiting for a post with no
    // members (#918).
    //
    // Two things combine. `state.items` is `$state`, so reading its
    // length inside a function PostHost calls from an `$effect` makes
    // that effect depend on it — and `load()` writes `state.items`
    // every time. On any post with at least one member the write lands
    // a non-empty array, the guard returns early on the next pass and
    // it settles. On a post with NO members the array is empty after
    // every load, so the guard never returns, the effect re-runs, and
    // `load()` fires again — forever, re-requesting the post as fast as
    // the network allows. `load()` also sets `loading = true` whenever
    // items is empty, so the shell sits on its skeleton and the post
    // never renders at all: no empty state, no chrome, no ⋮ menu.
    //
    // A memberless post is not exotic — its last member gets
    // soft-deleted, or it never had one (an article, ADR 0073).
    //
    // Re-fetching the SAME post is `reload()`'s job, which is what an
    // error path should call; it was never this function's.
    if (nextPostId === currentPostId) return;
    currentPostId = nextPostId;
    void load();
  }

  // Fire the first fetch eagerly.
  void load();

  return {
    source: state,
    aux,
    reload: load,
    setPostId,
  };
}
