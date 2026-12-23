-- SPDX-License-Identifier: AGPL-3.0-only
-- Copyright (C) 2026 Kenneth Blossom

-- 00117_federation_received_post_comment_lifecycle.sql
--
-- #1608, the next slice of the proposed profile conversation-1 (spec v1
-- §16.8, ADR 0108; not advertised): the edit and the retraction of a comment
-- a peer sent under conversation-1, applied to that comment's exact grant
-- association only.
--
-- federation_received_post_comments gains the signed time of its Create, the
-- edit it shows and its final deletion:
--
--   - published_seconds and published_nanos: the Create's signed published
--     time to the nanosecond, the comment's initial version in the edit
--     order. A row stored before this column has NULL here and is ordered by
--     published_at, to the microsecond.
--   - revision_published_seconds, revision_published_nanos and
--     revision_activity_uri: the signed published time, to the nanosecond
--     (a timestamptz keeps microseconds; the same representation as
--     00098's received metadata), and the id of the Update whose text the
--     comment shows. A later Update applies only when its (published, id)
--     is greater, comparing the id byte by byte only on an equal time, so
--     every delivery order ends on the same text. NULL until the first
--     edit; a comment with none shows its Create's text and the first edit
--     applies.
--   - deleted_at and deleted_activity_uri: when the sender's Delete removed
--     the comment, and that Delete's id. The text is cleared and the
--     comment is no longer read. A deletion is final: no later Update or
--     repeat brings the comment back.
--
-- federation_received_post_comment_tombstones (receiver): a Delete that
-- arrived before the Create it names, recorded for that peer, actor,
-- original id and grant. A matching Create that arrives later is stored
-- already deleted, and an Update waiting for it is dropped.
--
-- federation_conversation_waits.reason gains awaiting_original: an Update
-- of a comment waiting for the comment's Create, bounded like every other
-- wait (24 hours from receipt).
--
-- Additive: no existing row changes. Nothing writes these columns or the
-- table unless both peers negotiated conversation-1, which nothing
-- advertises.

-- +goose Up
ALTER TABLE public.federation_received_post_comments
    ADD COLUMN published_seconds bigint,
    ADD COLUMN published_nanos integer,
    ADD COLUMN revision_published_seconds bigint,
    ADD COLUMN revision_published_nanos integer,
    ADD COLUMN revision_activity_uri text,
    ADD COLUMN deleted_at timestamp with time zone,
    ADD COLUMN deleted_activity_uri text,
    ADD CONSTRAINT federation_received_post_comments_published_check CHECK (((published_seconds IS NULL) = (published_nanos IS NULL))),
    ADD CONSTRAINT federation_received_post_comments_published_nanos_check CHECK (((published_nanos >= 0) AND (published_nanos <= 999999999))),
    ADD CONSTRAINT federation_received_post_comments_revision_check CHECK ((((revision_published_seconds IS NULL) = (revision_activity_uri IS NULL)) AND ((revision_published_nanos IS NULL) = (revision_activity_uri IS NULL)))),
    ADD CONSTRAINT federation_received_post_comments_revision_nanos_check CHECK (((revision_published_nanos >= 0) AND (revision_published_nanos <= 999999999))),
    ADD CONSTRAINT federation_received_post_comments_deleted_check CHECK (((deleted_at IS NULL) = (deleted_activity_uri IS NULL)));

COMMENT ON COLUMN public.federation_received_post_comments.published_nanos IS 'conversation-1 (#1608, spec v1 §16.8): with published_seconds, the Create''s signed published time to the nanosecond, the comment''s initial version in the edit order. NULL on a row stored before it, ordered by published_at to the microsecond.';

COMMENT ON COLUMN public.federation_received_post_comments.revision_activity_uri IS 'conversation-1 (#1608, spec v1 §16.8): the Update whose text the comment shows, with its signed published time to the nanosecond in revision_published_seconds and revision_published_nanos. A later Update applies only when its (published, id) is greater. NULL until the first edit.';

COMMENT ON COLUMN public.federation_received_post_comments.deleted_activity_uri IS 'conversation-1 (#1608, spec v1 §16.8): the sender''s Delete that removed the comment, at deleted_at. The text is cleared and the comment is no longer read; a deletion is final.';

CREATE TABLE public.federation_received_post_comment_tombstones (
    peer_id uuid NOT NULL,
    original_activity_uri text NOT NULL,
    actor_uri text NOT NULL,
    grant_activity_uri text NOT NULL,
    delete_activity_uri text NOT NULL,
    recorded_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT federation_received_post_comment_tombstones_pkey PRIMARY KEY (peer_id, original_activity_uri, actor_uri, grant_activity_uri),
    CONSTRAINT federation_received_post_comment_tombstones_peer_id_fkey FOREIGN KEY (peer_id) REFERENCES public.federation_peers(id) ON DELETE CASCADE
);

COMMENT ON TABLE public.federation_received_post_comment_tombstones IS 'conversation-1 receiver (#1608, spec v1 §16.8): a Delete of a comment that arrived before the Create it names, for that peer, actor, original id and grant. A matching Create arriving later is stored deleted; an Update waiting for it is dropped.';

ALTER TABLE public.federation_conversation_waits
    DROP CONSTRAINT federation_conversation_waits_reason_check,
    ADD CONSTRAINT federation_conversation_waits_reason_check CHECK ((reason = ANY (ARRAY['awaiting_grant'::text, 'awaiting_post'::text, 'awaiting_parent'::text, 'awaiting_original'::text])));

-- +goose Down
DELETE FROM public.federation_conversation_waits WHERE reason = 'awaiting_original';

ALTER TABLE public.federation_conversation_waits
    DROP CONSTRAINT federation_conversation_waits_reason_check,
    ADD CONSTRAINT federation_conversation_waits_reason_check CHECK ((reason = ANY (ARRAY['awaiting_grant'::text, 'awaiting_post'::text, 'awaiting_parent'::text])));

DROP TABLE public.federation_received_post_comment_tombstones;

ALTER TABLE public.federation_received_post_comments
    DROP CONSTRAINT federation_received_post_comments_deleted_check,
    DROP CONSTRAINT federation_received_post_comments_revision_nanos_check,
    DROP CONSTRAINT federation_received_post_comments_revision_check,
    DROP CONSTRAINT federation_received_post_comments_published_nanos_check,
    DROP CONSTRAINT federation_received_post_comments_published_check,
    DROP COLUMN deleted_activity_uri,
    DROP COLUMN deleted_at,
    DROP COLUMN revision_activity_uri,
    DROP COLUMN revision_published_nanos,
    DROP COLUMN revision_published_seconds,
    DROP COLUMN published_nanos,
    DROP COLUMN published_seconds;
