-- SPDX-License-Identifier: AGPL-3.0-only
-- Copyright (C) 2026 Kenneth Blossom

-- 00118_federation_received_post_likes.sql
--
-- #1608: a local user's Like of a post another instance shared with this one
-- and that this instance received (federation_received_posts), and its
-- withdrawal. The Like itself is the federation v1 Like (#1611) and its
-- withdrawal the v1 Undo of that Like (#1572); this table is only the
-- liking user's own state here, never a count and never the owner's ledger.
--
-- federation_received_post_likes: one row per Like the user sent.
--
--   - actor_user_ref: the local user who liked.
--   - peer_id and object_uri: the post, by the peer it was received from and
--     its URI on that peer, never by a received snapshot's id, so the same
--     post received under two grants is one target.
--   - author_uri: the post's author on that peer, the Like's `to`, kept so
--     the withdrawal is addressed exactly like the Like even after the grant
--     has ended.
--   - like_activity_uri: the Like's activity id, the handle its Undo names.
--   - liked_at.
--   - withdrawn_at and undo_activity_uri: when the user withdrew it and the
--     id of that Undo, set together. A withdrawn row is kept; a later Like is
--     a new row with a new activity id.
--
-- At most one Like that is not withdrawn per user, peer and post
-- (federation_received_post_likes_active_key).
--
-- Additive: a new table, no existing row changes.

-- +goose Up
CREATE TABLE public.federation_received_post_likes (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    actor_user_ref bigint NOT NULL,
    peer_id uuid NOT NULL,
    object_uri text NOT NULL,
    author_uri text NOT NULL,
    like_activity_uri text NOT NULL,
    liked_at timestamp with time zone DEFAULT now() NOT NULL,
    withdrawn_at timestamp with time zone,
    undo_activity_uri text,
    CONSTRAINT federation_received_post_likes_pkey PRIMARY KEY (id),
    CONSTRAINT federation_received_post_likes_like_activity_uri_key UNIQUE (like_activity_uri),
    CONSTRAINT federation_received_post_likes_actor_user_ref_fkey FOREIGN KEY (actor_user_ref) REFERENCES public."user"(ref) ON DELETE CASCADE,
    CONSTRAINT federation_received_post_likes_peer_id_fkey FOREIGN KEY (peer_id) REFERENCES public.federation_peers(id) ON DELETE CASCADE,
    CONSTRAINT federation_received_post_likes_withdrawn_check CHECK (((withdrawn_at IS NULL) = (undo_activity_uri IS NULL)))
);

CREATE UNIQUE INDEX federation_received_post_likes_active_key ON public.federation_received_post_likes USING btree (actor_user_ref, peer_id, object_uri) WHERE (withdrawn_at IS NULL);

COMMENT ON TABLE public.federation_received_post_likes IS '#1608: a local user''s Like of a received post, by the peer and the post''s URI there (never a snapshot id), with the Like''s activity id and author kept for its Undo. At most one not withdrawn per user, peer and post. The user''s own state only: never a count or the owner''s ledger.';

-- +goose Down
DROP TABLE public.federation_received_post_likes;
