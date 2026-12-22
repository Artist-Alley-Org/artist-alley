-- SPDX-License-Identifier: AGPL-3.0-only
-- Copyright (C) 2026 Kenneth Blossom

-- 00123_federation_inbox_sealed_post_evidence.sql
--
-- #1608, the sealed post-record receipt prerequisite of the proposed
-- profile conversation-1 (spec v1 §16.8, ADR 0108; not advertised). A
-- sealed (per-recipient encrypted) aa:Share of a post, revision of a post
-- or retraction of a post from a peer with the profile is opened at
-- receipt with the receiver's authenticated open, and admitted on its
-- logical members. The inbox row keeps the envelope exactly as received,
-- still sealed; this table keeps only the derived facts later decisions
-- need and cannot read from the sealed bytes, written in the same
-- transaction as the row and removed with it.
--
-- federation_inbox_sealed_post_evidence: one row per such inbox row.
--   kind: share (an aa:Share of a post), revision (an Update carrying
--     aa:post) or retraction (a Delete carrying aa:audience).
--   logical_digest: the §16.8 logical digest of the opened envelope, for
--     the repeated-id comparison and the check at dispatch.
--   audience_activity_uri: a revision's or retraction's aa:audience (the
--     grant it names); NULL for a share, whose grant is the share itself.
--   recipient_user_ref: the local account the sealed block was opened for.
--   share_has_snapshot / snapshot_author_uri: for a share, whether it
--     carried aa:post and, if it did, the author that authenticated
--     snapshot names (the known author of the grant before it applies).
--   share_scope / share_target_user_uri: for a share, its scope and its
--     target_user (NULL: peer-wide), the route facts of a pending grant.
-- No content of the post or of the activity is kept here.
--
-- Additive: no existing table or row changes. Nothing writes this table
-- unless both peers negotiated conversation-1, which nothing advertises.

-- +goose Up
CREATE TABLE public.federation_inbox_sealed_post_evidence (
    inbox_id uuid NOT NULL,
    kind text NOT NULL,
    logical_digest text NOT NULL,
    audience_activity_uri text,
    recipient_user_ref bigint NOT NULL,
    share_has_snapshot boolean,
    snapshot_author_uri text,
    share_scope text,
    share_target_user_uri text,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT federation_inbox_sealed_post_evidence_pkey PRIMARY KEY (inbox_id),
    CONSTRAINT federation_inbox_sealed_post_evidence_inbox_id_fkey FOREIGN KEY (inbox_id) REFERENCES public.federation_inbox(id) ON DELETE CASCADE,
    CONSTRAINT federation_inbox_sealed_post_evidence_recipient_user_ref_fkey FOREIGN KEY (recipient_user_ref) REFERENCES public."user"(ref) ON DELETE CASCADE,
    CONSTRAINT federation_inbox_sealed_post_evidence_kind_check CHECK ((kind = ANY (ARRAY['share'::text, 'revision'::text, 'retraction'::text]))),
    CONSTRAINT federation_inbox_sealed_post_evidence_digest_check CHECK ((logical_digest ~ '^[0-9a-f]{64}$'::text)),
    CONSTRAINT federation_inbox_sealed_post_evidence_shape_check CHECK ((((kind = 'share'::text) AND (audience_activity_uri IS NULL) AND (share_has_snapshot IS NOT NULL) AND (share_has_snapshot = (snapshot_author_uri IS NOT NULL)) AND (share_scope IS NOT NULL)) OR ((kind <> 'share'::text) AND (audience_activity_uri IS NOT NULL) AND (share_has_snapshot IS NULL) AND (snapshot_author_uri IS NULL) AND (share_scope IS NULL) AND (share_target_user_uri IS NULL))))
);

COMMENT ON TABLE public.federation_inbox_sealed_post_evidence IS 'conversation-1 receiver (#1608, spec v1 §16.8): the derived facts of a sealed aa:Share of a post, revision or retraction of a post, opened and admitted at receipt: its logical digest, audience, the local account it was opened for and, for a share, its snapshot author and route. The inbox row keeps the sealed envelope as received; no content is kept here.';

-- +goose Down
DROP TABLE public.federation_inbox_sealed_post_evidence;
