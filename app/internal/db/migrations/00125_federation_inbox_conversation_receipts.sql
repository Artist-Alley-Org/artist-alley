-- SPDX-License-Identifier: AGPL-3.0-only
-- Copyright (C) 2026 Kenneth Blossom

-- 00125_federation_inbox_conversation_receipts.sql
--
-- #1608, the receiver's first per-grant receipt evidence for the proposed
-- profile conversation-1 (spec v1 §16.8, ADR 0108 "Repeated deliveries of
-- one activity"; not advertised). ADR 0108 keys a logical activity by the
-- sending peer and its id, stored once, and associates it with each grant
-- it is delivered under. This table is the first step: the authenticated
-- receipt of an activity under one exact grant, written once, in the same
-- transaction as the inbox row that stored the activity, and read by the
-- repeated-id comparison. The inbox row stays the one row per activity id.
--
-- federation_inbox_conversation_receipts: one row per (inbox row, grant).
--   inbox_id: the inbox row that stored the activity.
--   grant_activity_uri: the exact aa:Share id (aa:audience) the signed
--     delivery named.
--   logical_digest: the §16.8 logical digest of that delivery (the same
--     digest the repeated-id comparison computes), never a copy of its
--     content.
-- Written only for a plaintext conversation comment Create, its Update or
-- Delete, a conversation Like and its Undo, newly stored after admission.
-- The code inserts and never updates it; it is removed with its inbox row.
--
-- Additive: no existing table or row changes, and nothing writes this
-- table unless both peers negotiated conversation-1, which nothing
-- advertises. Rows stored before this migration have no receipt and keep
-- the comparison they had.

-- +goose Up
CREATE TABLE public.federation_inbox_conversation_receipts (
    inbox_id uuid NOT NULL,
    grant_activity_uri text NOT NULL,
    logical_digest text NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT federation_inbox_conversation_receipts_pkey PRIMARY KEY (inbox_id, grant_activity_uri),
    CONSTRAINT federation_inbox_conversation_receipts_inbox_id_fkey FOREIGN KEY (inbox_id) REFERENCES public.federation_inbox(id) ON DELETE CASCADE,
    CONSTRAINT federation_inbox_conversation_receipts_grant_check CHECK ((grant_activity_uri ~ '^https://'::text)),
    CONSTRAINT federation_inbox_conversation_receipts_digest_check CHECK ((logical_digest ~ '^[0-9a-f]{64}$'::text))
);

COMMENT ON TABLE public.federation_inbox_conversation_receipts IS 'conversation-1 receiver (#1608, spec v1 §16.8): the authenticated receipt of a stored plaintext conversation activity under one exact grant (its aa:audience), with its logical digest, written once with the inbox row and read by the repeated-id comparison. No content is kept here.';

-- +goose Down
DROP TABLE public.federation_inbox_conversation_receipts;
