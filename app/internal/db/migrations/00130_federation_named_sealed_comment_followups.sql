-- SPDX-License-Identifier: AGPL-3.0-only
-- Copyright (C) 2026 Kenneth Blossom
-- 00130_federation_named_sealed_comment_followups.sql
--
-- #1608, the receiver of a named sealed comment edit (Update) and
-- retraction (Delete) for the proposed profile conversation-1 (spec v1
-- §16.8, ADR 0108; not advertised). A follow-up of a comment that was
-- delivered sealed to one local account, under that account's named grant,
-- arrives sealed to that account too, and the same logical follow-up may
-- arrive again sealed to another named account under that account's grant
-- (a secondary claim, 00128).
--
-- Each such follow-up is its own activity with its own logical identity,
-- written once with its inbox row as 00129 writes a comment's, so a later
-- grant's claim is compared with it and never with the first account's
-- evidence or key. The kind says which activity the identity and the
-- per-recipient evidence are of, so a follow-up is never read as a
-- comment Create:
--
--   comment            a named sealed comment Create (00129)
--   comment_edit       a named sealed Update of such a comment
--   comment_retraction a named sealed Delete of such a comment
--
-- Additive: no row is rewritten and no stored row gains an identity.
-- +goose Up
ALTER TABLE public.federation_inbox_conversation_identities DROP CONSTRAINT federation_inbox_conversation_identities_kind_check;
ALTER TABLE public.federation_inbox_conversation_identities
    ADD CONSTRAINT federation_inbox_conversation_identities_kind_check CHECK ((kind = ANY (ARRAY['comment'::text, 'comment_edit'::text, 'comment_retraction'::text])));
ALTER TABLE public.federation_inbox_sealed_post_evidence DROP CONSTRAINT federation_inbox_sealed_post_evidence_kind_check;
ALTER TABLE public.federation_inbox_sealed_post_evidence
    ADD CONSTRAINT federation_inbox_sealed_post_evidence_kind_check CHECK ((kind = ANY (ARRAY['share'::text, 'revision'::text, 'retraction'::text, 'comment'::text, 'comment_edit'::text, 'comment_retraction'::text])));
-- +goose Down
-- The earlier checks cannot hold the rows this migration admits. First the
-- per-grant receipts of the follow-up inbox rows those identities name are
-- removed, and the receipt foreign key (00128, ON DELETE CASCADE) removes
-- their claims with them; a receipt or claim of any other inbox row (a
-- named comment Create, a plaintext or owner-directed activity) is kept.
-- Then the named sealed secondary claims of a follow-up stored first in
-- clear: on an Update or Delete row only a comment edit or retraction has a
-- receipt (a post revision or retraction keeps evidence instead), and only
-- this migration gives such a receipt an account; its claim goes with it,
-- and the row's clear receipts and claims are kept.
-- Then the identities and evidence of the two follow-up kinds are removed,
-- and the shape is restored. Their inbox rows stay, sealed and without an
-- identity, so they are never read as named follow-ups again.
DELETE FROM public.federation_inbox_conversation_receipts r
 USING public.federation_inbox_conversation_identities i
 WHERE i.inbox_id = r.inbox_id AND i.kind IN ('comment_edit', 'comment_retraction');
DELETE FROM public.federation_inbox_conversation_receipts r
 USING public.federation_inbox i
 WHERE i.id = r.inbox_id AND i.activity_type IN ('Update', 'Delete') AND r.recipient_user_ref IS NOT NULL;
DELETE FROM public.federation_inbox_conversation_identities WHERE kind IN ('comment_edit', 'comment_retraction');
DELETE FROM public.federation_inbox_sealed_post_evidence WHERE kind IN ('comment_edit', 'comment_retraction');
ALTER TABLE public.federation_inbox_sealed_post_evidence DROP CONSTRAINT federation_inbox_sealed_post_evidence_kind_check;
ALTER TABLE public.federation_inbox_sealed_post_evidence
    ADD CONSTRAINT federation_inbox_sealed_post_evidence_kind_check CHECK ((kind = ANY (ARRAY['share'::text, 'revision'::text, 'retraction'::text, 'comment'::text])));
ALTER TABLE public.federation_inbox_conversation_identities DROP CONSTRAINT federation_inbox_conversation_identities_kind_check;
ALTER TABLE public.federation_inbox_conversation_identities
    ADD CONSTRAINT federation_inbox_conversation_identities_kind_check CHECK ((kind = 'comment'::text));
