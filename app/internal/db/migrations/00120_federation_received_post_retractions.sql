-- SPDX-License-Identifier: AGPL-3.0-only
-- Copyright (C) 2026 Kenneth Blossom

-- 00120_federation_received_post_retractions.sql
--
-- #1608, the next receiver slice of the proposed profile conversation-1
-- (spec v1 §16.8, ADR 0108; not advertised): a peer's Delete of a post it
-- shared (a retraction), signed by the post's author and naming in
-- aa:audience the grant its snapshot was sent under, applied to the
-- received post of exactly that grant. It carries no content and is final
-- for that association.
--
-- federation_received_posts gains its retraction:
--
--   - retracted_at and retracted_activity_uri: when the author's Delete
--     retracted the record, and that Delete's id. The title and
--     description are cleared, the record keeps its id, peer, grant, post,
--     author and version, and it is never read again, nor its
--     conversation. No bootstrap or revision changes it afterwards.
--
-- federation_received_post_retractions (receiver): a retraction that
-- arrived before its grant had a received post (the grant's aa:Share still
-- pending, or a live grant whose snapshot has not arrived), recorded for
-- that peer, grant, post and the actor that signed it. A snapshot that
-- arrives later under that grant from that author is stored already
-- retracted; one from another author is not touched by it.
--
-- Additive: no existing row changes. Nothing writes these columns or the
-- table unless both peers negotiated conversation-1, which nothing
-- advertises.

-- +goose Up
ALTER TABLE public.federation_received_posts
    ADD COLUMN retracted_at timestamp with time zone,
    ADD COLUMN retracted_activity_uri text,
    ADD CONSTRAINT federation_received_posts_retracted_check CHECK (((retracted_at IS NULL) = (retracted_activity_uri IS NULL)));

COMMENT ON COLUMN public.federation_received_posts.retracted_activity_uri IS 'conversation-1 (#1608, spec v1 §16.8): the author''s Delete of the post that retracted this record, at retracted_at. The title and description are cleared and the record and its conversation are no longer read; a retraction is final for this grant association.';

CREATE TABLE public.federation_received_post_retractions (
    peer_id uuid NOT NULL,
    grant_activity_uri text NOT NULL,
    object_uri text NOT NULL,
    actor_uri text NOT NULL,
    delete_activity_uri text NOT NULL,
    recorded_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT federation_received_post_retractions_pkey PRIMARY KEY (peer_id, grant_activity_uri, object_uri, actor_uri),
    CONSTRAINT federation_received_post_retractions_peer_id_fkey FOREIGN KEY (peer_id) REFERENCES public.federation_peers(id) ON DELETE CASCADE
);

COMMENT ON TABLE public.federation_received_post_retractions IS 'conversation-1 receiver (#1608, spec v1 §16.8): a Delete of a post that arrived before its grant had a received post, for that peer, grant, post and signing actor. A snapshot arriving later under that grant from that author is stored retracted; one from another author is not affected.';

-- +goose Down
DROP TABLE public.federation_received_post_retractions;

ALTER TABLE public.federation_received_posts
    DROP CONSTRAINT federation_received_posts_retracted_check,
    DROP COLUMN retracted_activity_uri,
    DROP COLUMN retracted_at;
