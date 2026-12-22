-- SPDX-License-Identifier: AGPL-3.0-only
-- Copyright (C) 2026 Kenneth Blossom

-- 00129_federation_named_sealed_comment_receipts.sql
--
-- #1608, the receiver of a named sealed comment Create for the proposed
-- profile conversation-1 (spec v1 §16.8, ADR 0108 "One activity, several
-- audiences"; not advertised). A comment on a post of the sender's origin,
-- under a grant bound to one local account, arrives sealed to that account.
-- The same logical comment may arrive again sealed to another named account
-- under that account's own grant (a secondary claim, 00128).
--
-- federation_inbox_conversation_identities: the authenticated logical
--   identity of a stored sealed conversation comment, one row per inbox row,
--   written once in the transaction that stored the row. It keeps the §16.8
--   logical digest and the grant of the first delivery (the inbox row's own
--   receipt), and no recipient and no content, so it outlives the account
--   the first delivery was sealed to: a later claim of another named grant
--   is compared with it, never with the first account's evidence or key.
--
-- federation_inbox_conversation_receipts.recipient_user_ref: the local
--   account a sealed delivery was opened for under that receipt's grant;
--   NULL for a plaintext delivery (every receipt stored before this
--   migration). Removing the account removes that receipt (and a claim it
--   owns) only, never another grant's.
--
-- federation_inbox_sealed_post_evidence.kind also takes 'comment': the
--   first delivery's evidence (its digest, grant and account), so the
--   receipt stages, the pending bound and the stored-id checks that read it
--   treat the row as conversation work. It is removed with that account;
--   the identity above is not.
--
-- federation_inbox_conversation_claims.envelope_json also takes the sealed
--   form of a claim: the delivery exactly as received, an encryption block
--   and no clear aa:audience (its grant is inside the ciphertext). Its
--   receipt names the account it is sealed to, and dispatch opens it again
--   and checks it against that receipt before anything applies. The
--   plaintext form is unchanged.
--
-- Additive for every stored row: no row is rewritten, nothing is
-- backfilled, and a sealed row stored before this migration has no
-- identity, so it is never read as one of these comments.

-- +goose Up
CREATE TABLE public.federation_inbox_conversation_identities (
    inbox_id uuid NOT NULL,
    kind text NOT NULL,
    logical_digest text NOT NULL,
    first_grant_activity_uri text NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT federation_inbox_conversation_identities_pkey PRIMARY KEY (inbox_id),
    CONSTRAINT federation_inbox_conversation_identities_inbox_id_fkey FOREIGN KEY (inbox_id) REFERENCES public.federation_inbox(id) ON DELETE CASCADE,
    CONSTRAINT federation_inbox_conversation_identities_kind_check CHECK ((kind = 'comment'::text)),
    CONSTRAINT federation_inbox_conversation_identities_digest_check CHECK ((logical_digest ~ '^[0-9a-f]{64}$'::text)),
    CONSTRAINT federation_inbox_conversation_identities_grant_check CHECK ((first_grant_activity_uri ~ '^https://'::text))
);

COMMENT ON TABLE public.federation_inbox_conversation_identities IS 'conversation-1 receiver (#1608, spec v1 §16.8): the authenticated logical identity of a stored sealed conversation comment (its logical digest and the grant of its first delivery), written once with the inbox row. It keeps no recipient and no content and outlives the account the first delivery was sealed to, so a claim of another named grant is compared with it.';

ALTER TABLE public.federation_inbox_conversation_receipts ADD COLUMN recipient_user_ref bigint;

ALTER TABLE public.federation_inbox_conversation_receipts
    ADD CONSTRAINT federation_inbox_conversation_receipts_recipient_user_ref_fkey FOREIGN KEY (recipient_user_ref) REFERENCES public."user"(ref) ON DELETE CASCADE;

COMMENT ON TABLE public.federation_inbox_conversation_receipts IS 'conversation-1 receiver (#1608, spec v1 §16.8): the authenticated receipt of a stored conversation activity under one exact grant (its aa:audience), with its logical digest and, for a sealed delivery, the local account it was opened for (NULL: plaintext), written once with the inbox row or with a secondary claim and read by the repeated-id comparison. No content is kept here.';

ALTER TABLE public.federation_inbox_sealed_post_evidence DROP CONSTRAINT federation_inbox_sealed_post_evidence_kind_check;

ALTER TABLE public.federation_inbox_sealed_post_evidence
    ADD CONSTRAINT federation_inbox_sealed_post_evidence_kind_check CHECK ((kind = ANY (ARRAY['share'::text, 'revision'::text, 'retraction'::text, 'comment'::text])));

ALTER TABLE public.federation_inbox_conversation_claims DROP CONSTRAINT federation_inbox_conversation_claims_envelope_check;

ALTER TABLE public.federation_inbox_conversation_claims
    ADD CONSTRAINT federation_inbox_conversation_claims_envelope_check CHECK (((jsonb_typeof(envelope_json) = 'object'::text) AND ((COALESCE(((jsonb_typeof((envelope_json -> 'aa:audience'::text)) = 'string'::text) AND ((envelope_json ->> 'aa:audience'::text) = grant_activity_uri)), false) AND (NOT (envelope_json ? 'encryption'::text)) AND (NOT (envelope_json ? 'encrypted'::text))) OR (COALESCE((jsonb_typeof((envelope_json -> 'encryption'::text)) = 'object'::text), false) AND (NOT (envelope_json ? 'aa:audience'::text)) AND (NOT (envelope_json ? 'encrypted'::text))))));

COMMENT ON TABLE public.federation_inbox_conversation_claims IS 'conversation-1 receiver (#1608, spec v1 §16.8 Repeated id): a second authenticated claim of a stored conversation activity under one more exact grant, stored at receipt and applied by the dispatcher, owned by that delivery''s receipt (00125), with its own verified envelope as received (plaintext, or sealed to the account its receipt names), dispatch outcome and bounded wait. The first claim stays the inbox row.';

-- +goose Down
-- The earlier checks cannot hold the rows this migration admits: they are
-- removed first (a sealed claim, a receipt that names an account with the
-- claim it owns, the 'comment' evidence), then the shape is restored.
DELETE FROM public.federation_inbox_conversation_claims WHERE envelope_json ? 'encryption';
DELETE FROM public.federation_inbox_conversation_receipts WHERE recipient_user_ref IS NOT NULL;
DELETE FROM public.federation_inbox_sealed_post_evidence WHERE kind = 'comment';

ALTER TABLE public.federation_inbox_conversation_claims DROP CONSTRAINT federation_inbox_conversation_claims_envelope_check;

ALTER TABLE public.federation_inbox_conversation_claims
    ADD CONSTRAINT federation_inbox_conversation_claims_envelope_check CHECK (((jsonb_typeof(envelope_json) = 'object'::text) AND COALESCE(((jsonb_typeof((envelope_json -> 'aa:audience'::text)) = 'string'::text) AND ((envelope_json ->> 'aa:audience'::text) = grant_activity_uri)), false) AND (NOT (envelope_json ? 'encryption'::text)) AND (NOT (envelope_json ? 'encrypted'::text))));

COMMENT ON TABLE public.federation_inbox_conversation_claims IS 'conversation-1 receiver (#1608, spec v1 §16.8 Repeated id): a second authenticated claim of a stored plaintext conversation activity under one more exact grant, owned by that delivery''s receipt (00125), with its own verified envelope, dispatch outcome and bounded wait. The first claim stays the inbox row. Inert until the receipt and dispatch steps use it.';

ALTER TABLE public.federation_inbox_sealed_post_evidence DROP CONSTRAINT federation_inbox_sealed_post_evidence_kind_check;

ALTER TABLE public.federation_inbox_sealed_post_evidence
    ADD CONSTRAINT federation_inbox_sealed_post_evidence_kind_check CHECK ((kind = ANY (ARRAY['share'::text, 'revision'::text, 'retraction'::text])));

COMMENT ON TABLE public.federation_inbox_conversation_receipts IS 'conversation-1 receiver (#1608, spec v1 §16.8): the authenticated receipt of a stored plaintext conversation activity under one exact grant (its aa:audience), with its logical digest, written once with the inbox row and read by the repeated-id comparison. No content is kept here.';

ALTER TABLE public.federation_inbox_conversation_receipts DROP CONSTRAINT federation_inbox_conversation_receipts_recipient_user_ref_fkey;

ALTER TABLE public.federation_inbox_conversation_receipts DROP COLUMN recipient_user_ref;

DROP TABLE public.federation_inbox_conversation_identities;
