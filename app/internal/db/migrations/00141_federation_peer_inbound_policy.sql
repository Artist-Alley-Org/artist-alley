-- SPDX-License-Identifier: AGPL-3.0-only
-- Copyright (C) 2026 Kenneth Blossom

-- 00141_federation_peer_inbound_policy.sql
--
-- #73: an administrator's inbound policy for one peer, separate from the
-- persistent block (00140), the temporary pause (enabled) and any user's
-- presentation preferences.
--
--   inbound_muted   refuses new or edited incoming social material from the
--                   peer: post snapshots and revisions, comments and their
--                   revisions, Likes, and new or revised annotations.
--                   Transport, handshakes, withdrawals, stored content and
--                   outward traffic are unaffected.
--   inbound_filters refuses the incoming kinds it names, from a closed
--                   catalogue: post_snapshots, comments, reactions,
--                   annotations, asset_versions (archival asset versions),
--                   and mature_asset_versions (only those whose verified
--                   asset member declares mature).
--
-- Both default off, for new rows and every existing one. Nothing that is
-- already held changes, and clearing either replays nothing.
--
-- Down drops the columns and the check: the peer is then unmuted and
-- unfiltered, which is the default.

-- +goose Up

ALTER TABLE public.federation_peers
    ADD COLUMN inbound_muted boolean DEFAULT false NOT NULL,
    ADD COLUMN inbound_filters text[] DEFAULT '{}'::text[] NOT NULL,
    ADD CONSTRAINT federation_peers_inbound_filters_check CHECK ((inbound_filters <@ ARRAY['post_snapshots'::text, 'comments'::text, 'reactions'::text, 'annotations'::text, 'asset_versions'::text, 'mature_asset_versions'::text]));

COMMENT ON COLUMN public.federation_peers.inbound_muted IS 'An administrator''s inbound social mute of this peer (#73): new or edited incoming post snapshots and revisions, comments and revisions, Likes and new or revised annotations are refused (peer_muted). Withdrawals, transport, handshakes, stored content and outward traffic are unaffected. Distinct from blocked and enabled.';

COMMENT ON COLUMN public.federation_peers.inbound_filters IS 'An administrator''s inbound content filters for this peer (#73), from a closed catalogue: post_snapshots, comments, reactions, annotations, asset_versions, mature_asset_versions. Incoming material of a named kind is refused (content_filtered); withdrawals and stored content are unaffected.';

-- +goose Down

ALTER TABLE public.federation_peers
    DROP CONSTRAINT federation_peers_inbound_filters_check,
    DROP COLUMN inbound_filters,
    DROP COLUMN inbound_muted;
