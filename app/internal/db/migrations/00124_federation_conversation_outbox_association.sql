-- SPDX-License-Identifier: AGPL-3.0-only
-- Copyright (C) 2026 Kenneth Blossom

-- 00124_federation_conversation_outbox_association.sql
--
-- #1608, the sender's per-association queue for the proposed profile
-- conversation-1 (spec v1 §16.8, ADR 0108 "One activity, several
-- audiences"; not advertised). One local conversation activity keeps one
-- activity id, and may be queued to one peer under several grants of the
-- post, even to one recipient URI (two grantors naming the same user, or
-- several peer-wide grants). Each such delivery is one outbox row with its
-- own attempts and status, and one route naming its exact share.
--
-- federation_outbox.conversation_share_id: the exact share a conversation
--   row is queued under (NULL for every other row). Rows without it keep
--   the existing dedup, one row per (activity, peer) or (activity, peer,
--   target_user_url); a conversation row is unique per (activity, peer,
--   share). No foreign key: the queue row keeps its history whatever
--   happens to the share; the route below holds the share's foreign key.
-- federation_conversation_deliveries: keyed by (activity, peer, share),
--   no longer one per (activity, peer). outbox_id is the one outbox row
--   the route belongs to, so the delivery worker reads exactly that
--   row's association. NULL only for a route this migration could not
--   prove a row for (see the backfill), which the worker reads as before.
--
-- Backfill: before this migration a route was unique per (activity,
-- peer), and an outbox row was unique per (activity, peer) or (activity,
-- peer, target_user_url). A route is linked to the one queued row of its
-- activity and peer whose recipient is its share's own (target_user_url,
-- or none for a peer-wide share), which marks that row with the share.
-- A route with no such row, or a row with no route, is left as it was:
-- nothing is guessed.

-- +goose Up
ALTER TABLE public.federation_outbox ADD COLUMN conversation_share_id uuid;

DROP INDEX public.federation_outbox_dedup_broadcast_idx;
DROP INDEX public.federation_outbox_dedup_targeted_idx;
CREATE UNIQUE INDEX federation_outbox_dedup_broadcast_idx ON public.federation_outbox USING btree (activity_id, peer_id) WHERE ((target_user_url IS NULL) AND (conversation_share_id IS NULL));
CREATE UNIQUE INDEX federation_outbox_dedup_targeted_idx ON public.federation_outbox USING btree (activity_id, peer_id, target_user_url) WHERE ((target_user_url IS NOT NULL) AND (conversation_share_id IS NULL));
CREATE UNIQUE INDEX federation_outbox_dedup_conversation_idx ON public.federation_outbox USING btree (activity_id, peer_id, conversation_share_id) WHERE (conversation_share_id IS NOT NULL);

ALTER TABLE public.federation_conversation_deliveries ADD COLUMN outbox_id uuid;
ALTER TABLE public.federation_conversation_deliveries ADD CONSTRAINT federation_conversation_deliveries_outbox_id_key UNIQUE (outbox_id);
ALTER TABLE public.federation_conversation_deliveries ADD CONSTRAINT federation_conversation_deliveries_outbox_id_fkey FOREIGN KEY (outbox_id) REFERENCES public.federation_outbox(id) ON DELETE SET NULL;

-- backfill:begin
UPDATE public.federation_outbox o
   SET conversation_share_id = d.share_id
  FROM public.federation_conversation_deliveries d
  JOIN public.federation_shares s ON s.id = d.share_id
 WHERE d.outbox_id IS NULL
   AND o.activity_id = d.activity_id AND o.peer_id = d.peer_id
   AND o.target_user_url IS NOT DISTINCT FROM s.target_user_url
   AND o.conversation_share_id IS NULL;

UPDATE public.federation_conversation_deliveries d
   SET outbox_id = o.id
  FROM public.federation_outbox o
 WHERE d.outbox_id IS NULL
   AND o.activity_id = d.activity_id AND o.peer_id = d.peer_id
   AND o.conversation_share_id = d.share_id;
-- backfill:end

ALTER TABLE public.federation_conversation_deliveries DROP CONSTRAINT federation_conversation_deliveries_pkey;
ALTER TABLE public.federation_conversation_deliveries ADD CONSTRAINT federation_conversation_deliveries_pkey PRIMARY KEY (activity_id, peer_id, share_id);

COMMENT ON COLUMN public.federation_outbox.conversation_share_id IS 'conversation-1 sender (#1608, spec v1 §16.8): the exact share a conversation row is queued under, with its route (federation_conversation_deliveries.outbox_id). NULL for every other row, which keeps the one-row dedup per (activity, peer[, target_user_url]).';

COMMENT ON COLUMN public.federation_conversation_deliveries.outbox_id IS 'conversation-1 sender (#1608): the one outbox row this route belongs to. NULL only for a route 00124 could not link to a row; the delivery worker then reads it by activity and peer, as before.';

-- +goose Down
-- Restores the one-route-per-(activity, peer) shape; it fails when an
-- activity has several routes or conversation rows to one peer, which
-- only this shape can hold.
COMMENT ON COLUMN public.federation_conversation_deliveries.outbox_id IS NULL;
COMMENT ON COLUMN public.federation_outbox.conversation_share_id IS NULL;
ALTER TABLE public.federation_conversation_deliveries DROP CONSTRAINT federation_conversation_deliveries_pkey;
ALTER TABLE public.federation_conversation_deliveries ADD CONSTRAINT federation_conversation_deliveries_pkey PRIMARY KEY (activity_id, peer_id);
ALTER TABLE public.federation_conversation_deliveries DROP CONSTRAINT federation_conversation_deliveries_outbox_id_fkey;
ALTER TABLE public.federation_conversation_deliveries DROP CONSTRAINT federation_conversation_deliveries_outbox_id_key;
ALTER TABLE public.federation_conversation_deliveries DROP COLUMN outbox_id;
DROP INDEX public.federation_outbox_dedup_conversation_idx;
DROP INDEX public.federation_outbox_dedup_targeted_idx;
DROP INDEX public.federation_outbox_dedup_broadcast_idx;
ALTER TABLE public.federation_outbox DROP COLUMN conversation_share_id;
CREATE UNIQUE INDEX federation_outbox_dedup_broadcast_idx ON public.federation_outbox USING btree (activity_id, peer_id) WHERE (target_user_url IS NULL);
CREATE UNIQUE INDEX federation_outbox_dedup_targeted_idx ON public.federation_outbox USING btree (activity_id, peer_id, target_user_url) WHERE (target_user_url IS NOT NULL);
