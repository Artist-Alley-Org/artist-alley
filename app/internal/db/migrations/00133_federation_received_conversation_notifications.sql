-- SPDX-License-Identifier: AGPL-3.0-only
-- Copyright (C) 2026 Kenneth Blossom

-- 00133_federation_received_conversation_notifications.sql
--
-- #1608 (ADR 0108, Audience binding, "Notifications"): the marker that a
-- local user was considered for the in-app notice of one received
-- conversation comment (a comment or a reply a peer sent under conversation-1
-- and this receiver applied), so the notice is written at most once per
-- logical comment and user, whatever the number of grants, repeated
-- deliveries and later claims it is applied under.
--
-- federation_received_conversation_notifications: one row per logical
-- comment and local user.
--
--   - comment_id: the logical received comment
--     (federation_received_post_comments, one row per peer and activity id,
--     shared by every grant association it has). The marker goes with it.
--   - user_ref: the local user the comment was delivered to under a grant
--     bound to that user. The marker goes with the account.
--   - created_at: when the marker was recorded.
--
-- A marker is recorded in the transaction that applies the comment's
-- association, also when the user muted the notice, so a later delivery of
-- the same comment never writes one. It holds no text, title, actor, origin
-- or grant: only the two identities.
--
-- Additive: a new table, no existing row changes.

-- +goose Up
CREATE TABLE public.federation_received_conversation_notifications (
    comment_id uuid NOT NULL,
    user_ref bigint NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT federation_received_conversation_notifications_pkey PRIMARY KEY (comment_id, user_ref),
    CONSTRAINT federation_received_conversation_notifications_comment_id_fkey FOREIGN KEY (comment_id) REFERENCES public.federation_received_post_comments(id) ON DELETE CASCADE,
    CONSTRAINT federation_received_conversation_notifications_user_ref_fkey FOREIGN KEY (user_ref) REFERENCES public."user"(ref) ON DELETE CASCADE
);

CREATE INDEX federation_received_conversation_notifications_user_idx ON public.federation_received_conversation_notifications USING btree (user_ref);

COMMENT ON TABLE public.federation_received_conversation_notifications IS 'conversation-1 receiver (#1608, ADR 0108): a local user was considered for the in-app notice of one received conversation comment, recorded with the association that applied it (also when muted), so the notice is written at most once per logical comment and user. Identities only: no text, title, actor, origin or grant.';

-- +goose Down
DROP TABLE public.federation_received_conversation_notifications;
