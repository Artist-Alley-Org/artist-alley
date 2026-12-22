-- SPDX-License-Identifier: AGPL-3.0-only
-- Copyright (C) 2026 Kenneth Blossom

-- 00127_federation_received_contribution_lifetime.sql
--
-- #1608, conversation-1 receiver (spec v1 §16.8, ADR 0108; not
-- advertised): a received comment or conversation Like is one logical
-- contribution of its peer, associated with each received post (grant)
-- it was applied under (00126). Its lifetime no longer depends on the
-- first of those received posts.
--
-- federation_received_post_comments.received_post_id and
-- federation_received_conversation_likes.received_post_id stay the
-- received post the contribution was first applied under, now nullable
-- with ON DELETE SET NULL: removing that received post removes only its
-- own associations (their ON DELETE CASCADE), and the contribution stays
-- for any other association. The contribution is still owned by its peer
-- (peer_id ON DELETE CASCADE): removing the peer removes it and all its
-- associations. A contribution whose first received post is gone is
-- never applied to again through that pointer (the receiver refuses a
-- follow-up or a reply that names it), and is shown only through an
-- association of the caller's current grant.
--
-- The existing partial index of the Like table covers Likes not undone
-- only; the new one serves the ON DELETE SET NULL lookup for every Like.

-- +goose Up
ALTER TABLE public.federation_received_post_comments ALTER COLUMN received_post_id DROP NOT NULL;
ALTER TABLE public.federation_received_post_comments DROP CONSTRAINT federation_received_post_comments_post_fkey;
ALTER TABLE public.federation_received_post_comments ADD CONSTRAINT federation_received_post_comments_post_fkey FOREIGN KEY (received_post_id) REFERENCES public.federation_received_posts(id) ON DELETE SET NULL;

ALTER TABLE public.federation_received_conversation_likes ALTER COLUMN received_post_id DROP NOT NULL;
ALTER TABLE public.federation_received_conversation_likes DROP CONSTRAINT federation_received_conversation_likes_post_fkey;
ALTER TABLE public.federation_received_conversation_likes ADD CONSTRAINT federation_received_conversation_likes_post_fkey FOREIGN KEY (received_post_id) REFERENCES public.federation_received_posts(id) ON DELETE SET NULL;
CREATE INDEX federation_received_conv_likes_post_ref_idx ON public.federation_received_conversation_likes USING btree (received_post_id);

-- +goose Down
-- Restores the first-post ownership; it fails while a contribution's
-- first received post is gone (a NULL pointer), which only this shape
-- can hold.
DROP INDEX public.federation_received_conv_likes_post_ref_idx;
ALTER TABLE public.federation_received_conversation_likes DROP CONSTRAINT federation_received_conversation_likes_post_fkey;
ALTER TABLE public.federation_received_conversation_likes ADD CONSTRAINT federation_received_conversation_likes_post_fkey FOREIGN KEY (received_post_id) REFERENCES public.federation_received_posts(id) ON DELETE CASCADE;
ALTER TABLE public.federation_received_conversation_likes ALTER COLUMN received_post_id SET NOT NULL;
ALTER TABLE public.federation_received_post_comments DROP CONSTRAINT federation_received_post_comments_post_fkey;
ALTER TABLE public.federation_received_post_comments ADD CONSTRAINT federation_received_post_comments_post_fkey FOREIGN KEY (received_post_id) REFERENCES public.federation_received_posts(id) ON DELETE CASCADE;
ALTER TABLE public.federation_received_post_comments ALTER COLUMN received_post_id SET NOT NULL;
