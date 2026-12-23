-- SPDX-License-Identifier: AGPL-3.0-only
-- Copyright (C) 2026 Kenneth Blossom

-- 00119_federation_received_post_revisions.sql
--
-- #1608, the next receiver slice of the proposed profile conversation-1
-- (spec v1 §16.8, ADR 0108; not advertised): a peer's Update of a post it
-- shared (a revision), applied to the received post of exactly the grant
-- its aa:audience names, in place, so the record keeps its id and its
-- grant.
--
-- federation_received_posts gains the version the record shows:
--
--   - version_published_seconds, version_published_nanos and
--     version_activity_uri: the signed published time, to the nanosecond
--     (a timestamptz keeps microseconds; the same representation as
--     00117's comment edits), and the id of the activity whose snapshot
--     the record shows: the bootstrap aa:Share, or the latest revision
--     applied. A revision, or a bootstrap aa:Share arriving after one,
--     applies only when its (published, id) is greater, comparing the id
--     byte by byte only on an equal time, so every delivery order ends on
--     the same snapshot.
--
-- A record stored before these columns has NULL in all three and is not
-- rewritten. Its version is its bootstrap aa:Share, whose id is the
-- record's grant_activity_uri and whose signed published time the receiver
-- reads from that aa:Share's stored inbox delivery when it compares; so it
-- is ordered exactly as a record stored now would be.
--
-- Additive: no existing row changes. Nothing writes these columns unless
-- both peers negotiated conversation-1, which nothing advertises.

-- +goose Up
ALTER TABLE public.federation_received_posts
    ADD COLUMN version_published_seconds bigint,
    ADD COLUMN version_published_nanos integer,
    ADD COLUMN version_activity_uri text,
    ADD CONSTRAINT federation_received_posts_version_check CHECK ((((version_published_seconds IS NULL) = (version_activity_uri IS NULL)) AND ((version_published_nanos IS NULL) = (version_activity_uri IS NULL)))),
    ADD CONSTRAINT federation_received_posts_version_nanos_check CHECK (((version_published_nanos >= 0) AND (version_published_nanos <= 999999999)));

COMMENT ON COLUMN public.federation_received_posts.version_activity_uri IS 'conversation-1 (#1608, spec v1 §16.8): the bootstrap aa:Share or the latest applied Update of the post whose snapshot the record shows, with its signed published time to the nanosecond in version_published_seconds and version_published_nanos. A later revision applies only when its (published, id) is greater. NULL on a record stored before it, whose version is its bootstrap aa:Share (grant_activity_uri), at the published time of that stored delivery.';

-- +goose Down
ALTER TABLE public.federation_received_posts
    DROP CONSTRAINT federation_received_posts_version_nanos_check,
    DROP CONSTRAINT federation_received_posts_version_check,
    DROP COLUMN version_activity_uri,
    DROP COLUMN version_published_nanos,
    DROP COLUMN version_published_seconds;
