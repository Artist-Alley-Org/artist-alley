-- SPDX-License-Identifier: AGPL-3.0-only
-- Copyright (C) 2026 Kenneth Blossom

-- 00122_federation_received_conversation_likes.sql
--
-- #1608, the next receiver slice of the proposed profile conversation-1
-- (spec v1 §16.8, ADR 0108; not advertised): a peer's Like of a post it
-- shared, and an Undo of that Like, each signed by an actor of that peer
-- and naming in aa:audience the grant they are sent under. They are the
-- origin's own conversation about its post, stored against exactly that
-- grant association, and are kept apart from the local users' own Likes
-- of a received post (federation_received_post_likes, 00118) and from
-- every Like of a local object (likes).
--
-- federation_received_conversation_likes (receiver): one Like a peer
-- delivered under one grant, accepted against that grant's received post
-- (a live, peer-wide grant at comment scope or above, and a public
-- snapshot that is not retracted), by its signed actor and Like id. Its
-- Undo, from the same peer and actor under the same grant, marks it
-- undone (undone_at, undo_activity_uri); that is final for the Like.
--
-- federation_received_conversation_like_tombstones (receiver): an Undo
-- that arrived before the Like it names, recorded for that peer, the
-- Like id, the actor that signed it and the grant it names, only while
-- that grant is a pending peer-wide aa:Share of a post or an applied,
-- live, peer-wide grant of a post at comment scope or above. A Like that
-- arrives later with that id, from that actor, under that grant is stored
-- already undone; a Like from another actor or under another grant is
-- not touched by it.
--
-- Additive: no existing table or row changes. Nothing writes these
-- tables unless both peers negotiated conversation-1, which nothing
-- advertises.

-- +goose Up
CREATE TABLE public.federation_received_conversation_likes (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    received_post_id uuid NOT NULL,
    peer_id uuid NOT NULL,
    activity_uri text NOT NULL,
    grant_activity_uri text NOT NULL,
    actor_uri text NOT NULL,
    logical_digest text NOT NULL,
    received_at timestamp with time zone DEFAULT now() NOT NULL,
    undone_at timestamp with time zone,
    undo_activity_uri text,
    CONSTRAINT federation_received_conversation_likes_pkey PRIMARY KEY (id),
    CONSTRAINT federation_received_conversation_likes_activity_key UNIQUE (peer_id, activity_uri),
    CONSTRAINT federation_received_conversation_likes_post_fkey FOREIGN KEY (received_post_id) REFERENCES public.federation_received_posts(id) ON DELETE CASCADE,
    CONSTRAINT federation_received_conversation_likes_peer_id_fkey FOREIGN KEY (peer_id) REFERENCES public.federation_peers(id) ON DELETE CASCADE,
    CONSTRAINT federation_received_conversation_likes_undone_check CHECK (((undone_at IS NULL) = (undo_activity_uri IS NULL)))
);

CREATE INDEX federation_received_conversation_likes_post_idx ON public.federation_received_conversation_likes USING btree (received_post_id) WHERE (undone_at IS NULL);

COMMENT ON TABLE public.federation_received_conversation_likes IS 'conversation-1 receiver (#1608, spec v1 §16.8): a Like a peer delivered of the post it shared, under the grant its aa:audience named, by its signed actor and Like id; its Undo by the same peer, actor and grant marks it undone, finally. Separate from local users'' Likes of a received post (federation_received_post_likes) and from Likes of local objects.';

CREATE TABLE public.federation_received_conversation_like_tombstones (
    peer_id uuid NOT NULL,
    original_activity_uri text NOT NULL,
    actor_uri text NOT NULL,
    grant_activity_uri text NOT NULL,
    undo_activity_uri text NOT NULL,
    recorded_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT federation_received_conversation_like_tombstones_pkey PRIMARY KEY (peer_id, original_activity_uri, actor_uri, grant_activity_uri),
    CONSTRAINT federation_received_conversation_like_tombstones_peer_id_fkey FOREIGN KEY (peer_id) REFERENCES public.federation_peers(id) ON DELETE CASCADE
);

COMMENT ON TABLE public.federation_received_conversation_like_tombstones IS 'conversation-1 receiver (#1608, spec v1 §16.8): an Undo of a Like that arrived before the Like it names, for that peer, Like id, actor and grant; that Like, if it arrives later from that actor under that grant, is stored already undone.';

-- +goose Down
DROP TABLE public.federation_received_conversation_like_tombstones;
DROP TABLE public.federation_received_conversation_likes;
