-- SPDX-License-Identifier: AGPL-3.0-only
-- Copyright (C) 2026 Kenneth Blossom

-- 00140_federation_peer_block.sql
--
-- #73: a persistent, administrator-controlled block of an existing
-- federation peer, distinct from pause (enabled = FALSE). A blocked peer
-- keeps its row, identity, grants, notes and history, and is always
-- disabled: the check below makes "blocked and enabled" impossible, so
-- every existing enabled-and-connected gate (inbound, delivery, file
-- transfer) already stops it. Unblocking clears only the block; the peer
-- stays paused until an administrator resumes it.
--
-- Additive: every existing peer starts unblocked, and no existing row
-- changes.
--
-- Down drops the check and the column. A peer blocked at that point stays
-- disabled (its enabled flag is untouched), so Down never re-enables a
-- blocked peer; it only forgets that the stop was a block.

-- +goose Up

ALTER TABLE public.federation_peers
    ADD COLUMN blocked boolean DEFAULT false NOT NULL,
    ADD CONSTRAINT federation_peers_blocked_disabled_check CHECK ((NOT (blocked AND enabled)));

COMMENT ON COLUMN public.federation_peers.blocked IS 'An administrator''s persistent block of this peer (#73), distinct from pause. A blocked peer is always disabled (federation_peers_blocked_disabled_check); while blocked it cannot be resumed, defederated, re-offered, accepted or renegotiated, and its inbound handshake is refused. Unblocking leaves the peer disabled until it is resumed.';

-- +goose Down

ALTER TABLE public.federation_peers
    DROP CONSTRAINT federation_peers_blocked_disabled_check,
    DROP COLUMN blocked;
