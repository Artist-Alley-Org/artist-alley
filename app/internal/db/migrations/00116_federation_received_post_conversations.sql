-- SPDX-License-Identifier: AGPL-3.0-only
-- Copyright (C) 2026 Kenneth Blossom

-- 00116_federation_received_post_conversations.sql
--
-- #1608, first slice of the proposed profile conversation-1 (spec v1 §16.8,
-- ADR 0108; not advertised). Four additive tables and two indexes on
-- existing or new tables:
--
-- federation_conversation_deliveries (sender): the exact grant one queued
-- conversation activity is sent under, per recipient peer, and for a reply
-- the Create that delivered its parent to that peer under the same grant. The outbox
-- dispatcher writes it with the activity's outbox row, from the live share
-- row it resolved; the delivery worker reads it to build aa:audience and to
-- check that share again at send. It lives as long as the activity, the peer
-- and the share (ON DELETE CASCADE on each).
--
-- federation_received_posts (receiver): the aa:post snapshot a peer sent on
-- the bootstrap aa:Share of one of its posts, bound to that exact grant
-- (peer, grant_activity_uri). It is never a row of posts: nothing local reads
-- it except the received-post API, which checks the live grant on every
-- request.
--
-- federation_received_post_comments (receiver): a comment or reply a peer
-- sent under conversation-1, bound to the exact grant its aa:audience named
-- and to the received post that grant carried. One row per (peer, activity),
-- with the logical digest that a repeated delivery must match.
--
-- federation_conversation_waits (receiver): a conversation activity that was
-- stored and admitted but whose in-profile dependency (the grant its
-- aa:audience names, that grant's snapshot, or a reply's parent) has not been
-- applied yet. One row per waiting inbox row: the exact dependency it waits
-- for, the grant it was delivered under, when the dispatcher may look at it
-- again, and when the wait ends (24 hours from receipt). While a row says
-- "not before" a later time, the inbox dispatcher leaves the inbox row alone
-- without counting an attempt; the arrival of the dependency, or the end of
-- the grant, brings that time forward. The row goes with its inbox row.
--
-- An index on federation_inbound_grants (peer_id, supersedes_activity_uri)
-- lets the received-post read rule follow a grant to its successor, and one
-- on federation_received_posts (received_at DESC, id) lets the list walk
-- posts newest first and stop at its limit.
--
-- Additive: no existing table, row or behaviour changes. Nothing writes these
-- tables unless both peers negotiated conversation-1, which nothing
-- advertises. Down drops the indexes and the four tables.

-- +goose Up
CREATE TABLE public.federation_conversation_deliveries (
    activity_id uuid NOT NULL,
    peer_id uuid NOT NULL,
    share_id uuid NOT NULL,
    audience_activity_uri text NOT NULL,
    parent_activity_uri text,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT federation_conversation_deliveries_pkey PRIMARY KEY (activity_id, peer_id),
    CONSTRAINT federation_conversation_deliveries_activity_id_fkey FOREIGN KEY (activity_id) REFERENCES public.activities(id) ON DELETE CASCADE,
    CONSTRAINT federation_conversation_deliveries_peer_id_fkey FOREIGN KEY (peer_id) REFERENCES public.federation_peers(id) ON DELETE CASCADE,
    CONSTRAINT federation_conversation_deliveries_share_id_fkey FOREIGN KEY (share_id) REFERENCES public.federation_shares(id) ON DELETE CASCADE,
    CONSTRAINT federation_conversation_deliveries_audience_check CHECK ((audience_activity_uri ~ '^https://'::text))
);

COMMENT ON TABLE public.federation_conversation_deliveries IS 'conversation-1 sender (#1608, spec v1 §16.8): the exact share, and its aa:Share id (aa:audience), one queued conversation activity is sent under to one peer.';

CREATE TABLE public.federation_received_posts (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    peer_id uuid NOT NULL,
    grant_activity_uri text NOT NULL,
    object_uri text NOT NULL,
    author_actor_uri text NOT NULL,
    title text NOT NULL,
    description text NOT NULL,
    sensitivity text NOT NULL,
    comments_enabled boolean NOT NULL,
    published_at timestamp with time zone NOT NULL,
    updated_at timestamp with time zone NOT NULL,
    logical_digest text NOT NULL,
    received_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT federation_received_posts_pkey PRIMARY KEY (id),
    CONSTRAINT federation_received_posts_grant_key UNIQUE (peer_id, grant_activity_uri),
    CONSTRAINT federation_received_posts_peer_id_fkey FOREIGN KEY (peer_id) REFERENCES public.federation_peers(id) ON DELETE CASCADE,
    CONSTRAINT federation_received_posts_sensitivity_check CHECK ((sensitivity = ANY (ARRAY['public'::text, 'team'::text]))),
    CONSTRAINT federation_received_posts_dates_check CHECK ((updated_at >= published_at))
);

CREATE INDEX federation_received_posts_object_idx ON public.federation_received_posts USING btree (peer_id, object_uri);

CREATE INDEX federation_received_posts_recent_idx ON public.federation_received_posts USING btree (received_at DESC, id);

COMMENT ON TABLE public.federation_received_posts IS 'conversation-1 receiver (#1608, spec v1 §16.8): a peer''s aa:post snapshot from the bootstrap aa:Share, bound to that exact grant (peer_id, grant_activity_uri). Never a local post; read only through the received-post API under the live grant. The text values are the sender''s untrusted claims.';

CREATE TABLE public.federation_received_post_comments (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    received_post_id uuid NOT NULL,
    peer_id uuid NOT NULL,
    activity_uri text NOT NULL,
    grant_activity_uri text NOT NULL,
    actor_uri text NOT NULL,
    content text NOT NULL,
    parent_activity_uri text,
    published_at timestamp with time zone NOT NULL,
    logical_digest text NOT NULL,
    received_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT federation_received_post_comments_pkey PRIMARY KEY (id),
    CONSTRAINT federation_received_post_comments_activity_key UNIQUE (peer_id, activity_uri),
    CONSTRAINT federation_received_post_comments_post_fkey FOREIGN KEY (received_post_id) REFERENCES public.federation_received_posts(id) ON DELETE CASCADE,
    CONSTRAINT federation_received_post_comments_peer_id_fkey FOREIGN KEY (peer_id) REFERENCES public.federation_peers(id) ON DELETE CASCADE,
    CONSTRAINT federation_received_post_comments_parent_check CHECK (((parent_activity_uri IS NULL) OR (parent_activity_uri <> activity_uri)))
);

CREATE INDEX federation_received_post_comments_post_idx ON public.federation_received_post_comments USING btree (received_post_id, published_at);

COMMENT ON TABLE public.federation_received_post_comments IS 'conversation-1 receiver (#1608, spec v1 §16.8): one comment or reply a peer sent under the exact grant its aa:audience named, with the logical digest a repeated delivery of the same activity must match. Read only through the received-post API under that live grant at comment scope.';

CREATE TABLE public.federation_conversation_waits (
    inbox_id uuid NOT NULL,
    peer_id uuid NOT NULL,
    reason text NOT NULL,
    waiting_for text NOT NULL,
    grant_activity_uri text NOT NULL,
    not_before timestamp with time zone NOT NULL,
    expires_at timestamp with time zone NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT federation_conversation_waits_pkey PRIMARY KEY (inbox_id),
    CONSTRAINT federation_conversation_waits_inbox_id_fkey FOREIGN KEY (inbox_id) REFERENCES public.federation_inbox(id) ON DELETE CASCADE,
    CONSTRAINT federation_conversation_waits_peer_id_fkey FOREIGN KEY (peer_id) REFERENCES public.federation_peers(id) ON DELETE CASCADE,
    CONSTRAINT federation_conversation_waits_reason_check CHECK ((reason = ANY (ARRAY['awaiting_grant'::text, 'awaiting_post'::text, 'awaiting_parent'::text])))
);

CREATE INDEX federation_conversation_waits_dependency_idx ON public.federation_conversation_waits USING btree (peer_id, waiting_for);

CREATE INDEX federation_conversation_waits_grant_idx ON public.federation_conversation_waits USING btree (peer_id, grant_activity_uri);

COMMENT ON TABLE public.federation_conversation_waits IS 'conversation-1 receiver (#1608, spec v1 §16.8): a stored, admitted conversation activity waiting for its exact in-profile dependency (awaiting_grant, awaiting_post, awaiting_parent), bounded by expires_at (24 hours from receipt). The inbox dispatcher skips its inbox row until not_before, without counting an attempt.';

CREATE INDEX federation_inbound_grants_successor_idx ON public.federation_inbound_grants USING btree (peer_id, supersedes_activity_uri) WHERE (supersedes_activity_uri IS NOT NULL);

-- +goose Down
DROP INDEX public.federation_inbound_grants_successor_idx;
DROP TABLE public.federation_conversation_waits;
DROP TABLE public.federation_received_post_comments;
DROP TABLE public.federation_received_posts;
DROP TABLE public.federation_conversation_deliveries;
