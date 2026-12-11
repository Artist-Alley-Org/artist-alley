-- SPDX-License-Identifier: AGPL-3.0-only
-- Copyright (C) 2026 Kenneth Blossom

-- 00121_federation_conversation_snapshot_deliveries.sql
--
-- #1608, the sender of the retraction of a post in the proposed profile
-- conversation-1 (spec v1 §16.8, ADR 0108; not advertised): durable,
-- positive evidence of which exact associations an author's post
-- snapshot (aa:post) was actually sent under, so that deleting or
-- unpublishing the post retracts it from exactly those peers and grants.
--
-- federation_conversation_snapshot_deliveries (sender): one row per
-- outbox delivery (activity, peer) of a bootstrap aa:Share of a post or of
-- a revision of the post, written at its first attempt. It names the
-- association (share_id and its aa:Share id, audience_activity_uri), the
-- post and the post's author, and carried_snapshot: whether that first
-- attempt's plaintext envelope, as built for that peer before any
-- sealing, carried aa:post. That shape is fixed for the delivery: an
-- aa:Share first sent without a snapshot is never sent again with one
-- under the same id (a receiver holding it would answer the changed
-- repeat as a replay without comparing it), so a snapshot reaches that
-- grant only through a later revision. Nor is an aa:Share reserved with a
-- snapshot ever sent without one: once its post no longer qualifies, its
-- remaining attempts end unsent.
--
--   - For an attempt that carries aa:post, the row is written, or its
--     unconfirmed_attempts counted up, right before it is sent, in one
--     statement that holds the post row FOR SHARE and requires the post to
--     be live, public and published: a deletion or an unpublication of
--     the post either sees the row or happens first, and then no snapshot
--     is sent.
--   - delivered_at is set, for an attempt that carried aa:post and was
--     acknowledged (202 or 200, or exactly one batch entry accepted or
--     replayed for that id), in the transaction that locks the outbox row
--     and moves it from queued to sent; when the row had already settled,
--     the acknowledgement is still recorded and the row is left as it is.
--   - An attempt the receiver definitely did not store (a 4xx answer, a
--     rejected batch entry, a whole batch refused) counts back down.
--     Anything else (a network error, a 5xx, another 2xx, an entry missing
--     from or repeated in a batch answer) stays counted: the snapshot may
--     have been stored.
--
-- A retraction is recorded only for an association whose delivery carried
-- a snapshot and has delivered_at set or an attempt still counted, and it
-- is sent only once the association's aa:Share was recorded sent to that
-- peer (the §16.8 sender prerequisite). Nothing here is inferred from a share
-- list, an outbox status alone or the post's current content, and no
-- evidence is written for history before this migration: the profile was
-- never advertised. Deliveries of an aa:Share of a post that already exist
-- are only reserved share-only (below), a shape constraint and nothing
-- more. The supported upgrade stops every instance running an earlier
-- binary before this migration applies (the server migrates at startup,
-- before its dispatcher and delivery worker start): an earlier binary
-- still running against the migrated database could send an aa:Share
-- share-only without reserving it, and that mixed rollout is unsupported.
--
-- Additive: no existing table or row changes. The first attempt of every
-- aa:Share of a post records its shape here (share-only for a peer without
-- conversation-1); nothing else changes for such a peer, and nothing is
-- retracted unless both peers negotiated conversation-1, which nothing
-- advertises.

-- +goose Up
CREATE TABLE public.federation_conversation_snapshot_deliveries (
    activity_id uuid NOT NULL,
    peer_id uuid NOT NULL,
    share_id uuid NOT NULL,
    audience_activity_uri text NOT NULL,
    post_id uuid NOT NULL,
    author_user_ref bigint NOT NULL,
    carried_snapshot boolean NOT NULL,
    unconfirmed_attempts integer DEFAULT 0 NOT NULL,
    first_projected_at timestamp with time zone DEFAULT now() NOT NULL,
    last_projected_at timestamp with time zone DEFAULT now() NOT NULL,
    delivered_at timestamp with time zone,
    CONSTRAINT federation_conversation_snapshot_deliveries_pkey PRIMARY KEY (activity_id, peer_id),
    CONSTRAINT federation_conversation_snapshot_deliveries_activity_id_fkey FOREIGN KEY (activity_id) REFERENCES public.activities(id) ON DELETE CASCADE,
    CONSTRAINT federation_conversation_snapshot_deliveries_peer_id_fkey FOREIGN KEY (peer_id) REFERENCES public.federation_peers(id) ON DELETE CASCADE,
    CONSTRAINT federation_conversation_snapshot_deliveries_audience_check CHECK ((audience_activity_uri ~ '^https://'::text)),
    CONSTRAINT federation_conversation_snapshot_deliveries_attempts_check CHECK ((unconfirmed_attempts >= 0)),
    CONSTRAINT federation_conversation_snapshot_deliveries_shape_check CHECK ((carried_snapshot OR ((delivered_at IS NULL) AND (unconfirmed_attempts = 0))))
);

CREATE INDEX federation_conversation_snapshot_deliveries_post_idx ON public.federation_conversation_snapshot_deliveries USING btree (post_id, author_user_ref);

-- Deliveries that predate this table: every retained outbox delivery of
-- an aa:Share whose share_id names a share row of a post for that same
-- peer (the only deliveries a bootstrap can ever add aa:post to), in any
-- status, is reserved share-only. Any of them may already have reached
-- its peer without aa:post (an attempt whose answer was lost, or a failed
-- row an operator requeues later with its attempts reset), and the
-- receiver would answer a later attempt carrying aa:post as a replay of
-- that stored row. Nothing else is inferred: no receipt, no snapshot, no
-- attempt; outbox rows keep their status and routing. A snapshot reaches
-- such a grant through a revision, under its own id.
INSERT INTO public.federation_conversation_snapshot_deliveries
    (activity_id, peer_id, share_id, audience_activity_uri, post_id, author_user_ref, carried_snapshot)
SELECT DISTINCT o.activity_id, o.peer_id, s.id, a.activity_uri, p.id, p.author_user_ref, FALSE
  FROM public.federation_outbox o
  JOIN public.activities a ON a.id = o.activity_id
  JOIN public.federation_shares s
    ON s.id = CASE WHEN (a.payload ->> 'share_id') ~* '^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$'
                   THEN (a.payload ->> 'share_id')::uuid END
   AND s.peer_id = o.peer_id AND s.object_kind = 'post'
  JOIN public.posts p ON p.id = s.object_id
 WHERE a.activity_type = 'aa:Share' AND a.activity_uri ~ '^https://'
ON CONFLICT (activity_id, peer_id) DO NOTHING;

COMMENT ON TABLE public.federation_conversation_snapshot_deliveries IS 'conversation-1 sender (#1608, spec v1 §16.8): one outbox delivery (activity, peer) of a bootstrap aa:Share of a post or a revision of it, with its association (share, aa:Share id), post and author. carried_snapshot: the first attempt carried aa:post (fixed for the delivery). delivered_at: an acknowledged attempt carried it; unconfirmed_attempts: attempts that carried it whose storage is unknown. Deleting or unpublishing the post retracts it under exactly the associations that carried one.';

-- +goose Down
DROP TABLE public.federation_conversation_snapshot_deliveries;
