-- SPDX-License-Identifier: AGPL-3.0-only
-- Copyright (C) 2026 Kenneth Blossom

-- 00126_federation_received_conversation_associations.sql
--
-- #1608, the receiver's exact-grant association of a received
-- conversation contribution for the proposed profile conversation-1 (spec
-- v1 §16.8, ADR 0108 "One activity, several audiences": the logical
-- activity is stored once and associated with each grant it is delivered
-- under; a user reads it only through its own association; a revision or
-- retraction under one grant never changes what another grant shows; not
-- advertised).
--
-- A received comment (federation_received_post_comments) and a received
-- conversation Like (federation_received_conversation_likes) stay one row
-- per (peer, activity id), with their first content and identity. These
-- tables hold, per received post (one grant's record), the association and
-- the state that grant shows:
--
-- federation_received_comment_associations: one row per (comment, received
--   post). content, revision_* and deleted_* are what that grant shows: the
--   latest edit admitted under it, and its retraction (content then '').
-- federation_received_conversation_like_associations: one row per (Like,
--   received post); undone_* is that grant's Undo.
-- grant_activity_uri is the received post's grant, kept for the reads that
-- name it. The receiver writes an association in the transaction that
-- applies the contribution, from the contribution it stored.
--
-- Backfill: every existing contribution whose stored grant is exactly the
-- grant of its received post is associated with that post, with its
-- current state and its receipt time; a contribution with no exact match
-- gets none.

-- +goose Up
CREATE TABLE public.federation_received_comment_associations (
    comment_id uuid NOT NULL,
    received_post_id uuid NOT NULL,
    grant_activity_uri text NOT NULL,
    content text NOT NULL,
    revision_published_seconds bigint,
    revision_published_nanos integer,
    revision_activity_uri text,
    deleted_at timestamp with time zone,
    deleted_activity_uri text,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT federation_received_comment_associations_pkey PRIMARY KEY (comment_id, received_post_id),
    CONSTRAINT federation_received_comment_associations_comment_id_fkey FOREIGN KEY (comment_id) REFERENCES public.federation_received_post_comments(id) ON DELETE CASCADE,
    CONSTRAINT federation_received_comment_associations_received_post_id_fkey FOREIGN KEY (received_post_id) REFERENCES public.federation_received_posts(id) ON DELETE CASCADE,
    CONSTRAINT federation_received_comment_associations_deleted_check CHECK (((deleted_at IS NULL) = (deleted_activity_uri IS NULL)))
);

-- Each read and each cleanup of a received post's associations is scoped
-- to that post: an index leading with received_post_id.
CREATE INDEX federation_received_comment_assoc_post_idx ON public.federation_received_comment_associations USING btree (received_post_id, grant_activity_uri);

COMMENT ON TABLE public.federation_received_comment_associations IS 'conversation-1 receiver (#1608, spec v1 §16.8): a received comment associated with the received post (one grant''s record) it was applied under, with what that grant shows: the latest edit admitted under it and its retraction.';

CREATE TABLE public.federation_received_conversation_like_associations (
    like_id uuid NOT NULL,
    received_post_id uuid NOT NULL,
    grant_activity_uri text NOT NULL,
    undone_at timestamp with time zone,
    undo_activity_uri text,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT federation_received_conversation_like_associations_pkey PRIMARY KEY (like_id, received_post_id),
    CONSTRAINT federation_received_conversation_like_associations_like_id_fkey FOREIGN KEY (like_id) REFERENCES public.federation_received_conversation_likes(id) ON DELETE CASCADE,
    CONSTRAINT federation_received_conv_like_assoc_post_id_fkey FOREIGN KEY (received_post_id) REFERENCES public.federation_received_posts(id) ON DELETE CASCADE,
    CONSTRAINT federation_received_conversation_like_associations_undone_check CHECK (((undone_at IS NULL) = (undo_activity_uri IS NULL)))
);

CREATE INDEX federation_received_conv_like_assoc_post_idx ON public.federation_received_conversation_like_associations USING btree (received_post_id, grant_activity_uri);

COMMENT ON TABLE public.federation_received_conversation_like_associations IS 'conversation-1 receiver (#1608, spec v1 §16.8): a received conversation Like associated with the received post (one grant''s record) it was applied under, and that grant''s Undo.';

-- backfill:begin
INSERT INTO public.federation_received_comment_associations
    (comment_id, received_post_id, grant_activity_uri, content, revision_published_seconds, revision_published_nanos,
     revision_activity_uri, deleted_at, deleted_activity_uri, created_at)
SELECT c.id, c.received_post_id, c.grant_activity_uri, c.content, c.revision_published_seconds, c.revision_published_nanos,
       c.revision_activity_uri, c.deleted_at, c.deleted_activity_uri, c.received_at
  FROM public.federation_received_post_comments c
  JOIN public.federation_received_posts rp
    ON rp.id = c.received_post_id AND rp.peer_id = c.peer_id AND rp.grant_activity_uri = c.grant_activity_uri
ON CONFLICT (comment_id, received_post_id) DO NOTHING;

INSERT INTO public.federation_received_conversation_like_associations
    (like_id, received_post_id, grant_activity_uri, undone_at, undo_activity_uri, created_at)
SELECT l.id, l.received_post_id, l.grant_activity_uri, l.undone_at, l.undo_activity_uri, l.received_at
  FROM public.federation_received_conversation_likes l
  JOIN public.federation_received_posts rp
    ON rp.id = l.received_post_id AND rp.peer_id = l.peer_id AND rp.grant_activity_uri = l.grant_activity_uri
ON CONFLICT (like_id, received_post_id) DO NOTHING;
-- backfill:end

-- +goose Down
DROP TABLE public.federation_received_conversation_like_associations;
DROP TABLE public.federation_received_comment_associations;
