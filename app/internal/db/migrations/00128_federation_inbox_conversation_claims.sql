-- SPDX-License-Identifier: AGPL-3.0-only
-- Copyright (C) 2026 Kenneth Blossom

-- 00128_federation_inbox_conversation_claims.sql
--
-- #1608, storage for a second authenticated claim of one stored
-- conversation activity under another exact grant (spec v1 §16.8 Repeated
-- id: a matching delivery "adds one association with its own grant at
-- dispatch"; ADR 0108 "Repeated deliveries of one activity"; the profile
-- is not advertised). Inert in this step: nothing writes or reads the
-- table yet, and the receiver still refuses a second grant's claim at
-- receipt.
--
-- The first claim of an activity stays what it is: its federation_inbox
-- row (one per activity id) and that delivery's receipt (00125). A
-- secondary claim is one row here per (inbox row, grant), owned by the
-- receipt of that same delivery under that grant (00125, written in the
-- same transaction): the composite foreign key supplies the peer, the
-- logical activity, the logical digest and the lifetime, all by joining
-- that receipt and its inbox row; nothing here repeats them.
--
-- federation_inbox_conversation_claims:
--   inbox_id, grant_activity_uri: the receipt this claim is.
--   envelope_json: the claim's own verified plaintext envelope, as
--     received: a JSON object whose aa:audience is a string equal to this
--     grant (a missing or other audience fails the check, never passes as
--     unknown), with neither encryption member (encryption, encrypted).
--     The checks back up the receipt that verifies it; they authenticate
--     nothing.
--   http_sig_key, verified_key_lifetime, verified_signing_key: what its
--     receipt verified it under (#1581), as on the inbox row, always set.
--   received_at: this claim's own receipt time; its wait is bounded from
--     it, never from the inbox row's.
--   status ... processed_at: this claim's own dispatch outcome and retry
--     evidence, in the inbox row's vocabulary.
--   wait_reason, waiting_for, wait_not_before, wait_expires_at: this
--     claim's own wait for an exact dependency, only while it is pending,
--     bounded at 24 hours from received_at (ConversationWaitBound).
--
-- Additive: no existing table, row or query changes, and nothing is
-- backfilled (no secondary claim exists anywhere).

-- +goose Up
CREATE TABLE public.federation_inbox_conversation_claims (
    inbox_id uuid NOT NULL,
    grant_activity_uri text NOT NULL,
    envelope_json jsonb NOT NULL,
    http_sig_key text NOT NULL,
    verified_key_lifetime bigint NOT NULL,
    verified_signing_key bytea NOT NULL,
    received_at timestamp with time zone DEFAULT now() NOT NULL,
    status text DEFAULT 'pending'::text NOT NULL,
    reject_reason text,
    dispatch_attempts integer DEFAULT 0 NOT NULL,
    last_attempt_at timestamp with time zone,
    last_error text DEFAULT ''::text NOT NULL,
    processed_at timestamp with time zone,
    wait_reason text,
    waiting_for text,
    wait_not_before timestamp with time zone,
    wait_expires_at timestamp with time zone,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT federation_inbox_conversation_claims_pkey PRIMARY KEY (inbox_id, grant_activity_uri),
    CONSTRAINT federation_inbox_conversation_claims_receipt_fkey FOREIGN KEY (inbox_id, grant_activity_uri) REFERENCES public.federation_inbox_conversation_receipts(inbox_id, grant_activity_uri) ON DELETE CASCADE,
    CONSTRAINT federation_inbox_conversation_claims_envelope_check CHECK (((jsonb_typeof(envelope_json) = 'object'::text) AND COALESCE(((jsonb_typeof((envelope_json -> 'aa:audience'::text)) = 'string'::text) AND ((envelope_json ->> 'aa:audience'::text) = grant_activity_uri)), false) AND (NOT (envelope_json ? 'encryption'::text)) AND (NOT (envelope_json ? 'encrypted'::text)))),
    CONSTRAINT federation_inbox_conversation_claims_verified_key_check CHECK (((verified_key_lifetime >= 1) AND (octet_length(verified_signing_key) = 32))),
    CONSTRAINT federation_inbox_conversation_claims_status_check CHECK ((status = ANY (ARRAY['pending'::text, 'processed'::text, 'rejected'::text, 'failed'::text]))),
    CONSTRAINT federation_inbox_conversation_claims_outcome_check CHECK ((((status = 'processed'::text) = (processed_at IS NOT NULL)) AND ((reject_reason IS NULL) OR (status = 'rejected'::text)) AND (dispatch_attempts >= 0))),
    CONSTRAINT federation_inbox_conversation_claims_wait_check CHECK ((((wait_reason IS NULL) = (waiting_for IS NULL)) AND ((wait_reason IS NULL) = (wait_not_before IS NULL)) AND ((wait_reason IS NULL) = (wait_expires_at IS NULL)) AND ((wait_reason IS NULL) OR ((status = 'pending'::text) AND (wait_reason = ANY (ARRAY['awaiting_grant'::text, 'awaiting_post'::text, 'awaiting_parent'::text, 'awaiting_original'::text])) AND (wait_not_before <= wait_expires_at) AND (wait_expires_at > received_at) AND (wait_expires_at <= (received_at + '24:00:00'::interval))))))
);

-- The later dispatcher's lookups: the next pending claims in receipt order
-- (their wait checked by the same query), and the waits a dependency or a
-- grant wakes (its peer read through the inbox row).
CREATE INDEX federation_inbox_conversation_claims_pending_idx ON public.federation_inbox_conversation_claims USING btree (received_at) WHERE (status = 'pending'::text);

CREATE INDEX federation_inbox_conversation_claims_waiting_idx ON public.federation_inbox_conversation_claims USING btree (waiting_for) WHERE (wait_reason IS NOT NULL);

CREATE INDEX federation_inbox_conversation_claims_wait_grant_idx ON public.federation_inbox_conversation_claims USING btree (grant_activity_uri) WHERE (wait_reason IS NOT NULL);

COMMENT ON TABLE public.federation_inbox_conversation_claims IS 'conversation-1 receiver (#1608, spec v1 §16.8 Repeated id): a second authenticated claim of a stored plaintext conversation activity under one more exact grant, owned by that delivery''s receipt (00125), with its own verified envelope, dispatch outcome and bounded wait. The first claim stays the inbox row. Inert until the receipt and dispatch steps use it.';

-- +goose Down
DROP TABLE public.federation_inbox_conversation_claims;
