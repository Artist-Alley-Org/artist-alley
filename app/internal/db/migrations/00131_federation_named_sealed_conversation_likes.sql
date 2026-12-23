-- SPDX-License-Identifier: AGPL-3.0-only
-- Copyright (C) 2026 Kenneth Blossom
-- 00131_federation_named_sealed_conversation_likes.sql
--
-- #1608, the receiver of a named sealed conversation Like and its Undo for
-- the proposed profile conversation-1 (spec v1 §16.8, ADR 0108; not
-- advertised). A Like of a post its peer shared with one local account,
-- under that account's named grant, arrives sealed to that account, and the
-- same logical Like may arrive again sealed to another named account under
-- that account's grant (a secondary claim, 00128); its Undo likewise.
--
-- Each is written once with its inbox row as 00129 writes a comment's: its
-- logical identity, its evidence and its receipt under its grant naming
-- the account it was opened for, so a later grant's claim is compared with
-- that identity and never with the first account's evidence or key. The
-- kind says which activity the identity and the evidence are of, so a Like
-- is never read as its Undo or as a comment:
--
--   like      a named sealed conversation Like
--   like_undo a named sealed Undo of such a Like
--
-- Additive: no row is rewritten and no stored row gains an identity.
-- +goose Up
ALTER TABLE public.federation_inbox_conversation_identities DROP CONSTRAINT federation_inbox_conversation_identities_kind_check;
ALTER TABLE public.federation_inbox_conversation_identities
    ADD CONSTRAINT federation_inbox_conversation_identities_kind_check CHECK ((kind = ANY (ARRAY['comment'::text, 'comment_edit'::text, 'comment_retraction'::text, 'like'::text, 'like_undo'::text])));
ALTER TABLE public.federation_inbox_sealed_post_evidence DROP CONSTRAINT federation_inbox_sealed_post_evidence_kind_check;
ALTER TABLE public.federation_inbox_sealed_post_evidence
    ADD CONSTRAINT federation_inbox_sealed_post_evidence_kind_check CHECK ((kind = ANY (ARRAY['share'::text, 'revision'::text, 'retraction'::text, 'comment'::text, 'comment_edit'::text, 'comment_retraction'::text, 'like'::text, 'like_undo'::text])));
-- +goose Down
-- The earlier checks cannot hold the rows this migration admits. First the
-- per-grant receipts of the inbox rows whose identity is a named Like or
-- Undo are removed, and the receipt foreign key (00128, ON DELETE CASCADE)
-- removes their claims with them. Then the named sealed secondary claims of
-- a Like or an Undo stored first in clear: on a Like or Undo row only this
-- migration gives a receipt an account; its claim goes with it, and the
-- row's clear receipts and claims are kept. A receipt or claim of any other
-- inbox row (a comment and its follow-ups, named or not, a plaintext or
-- owner-directed activity) is kept. Then the identities and evidence of the
-- two kinds are removed, and the shape is restored. Their inbox rows stay,
-- sealed and without an identity, so they are never read as named Likes
-- again; the received Likes, their associations and tombstones already
-- applied stay as recorded.
DELETE FROM public.federation_inbox_conversation_receipts r
 USING public.federation_inbox_conversation_identities i
 WHERE i.inbox_id = r.inbox_id AND i.kind IN ('like', 'like_undo');
DELETE FROM public.federation_inbox_conversation_receipts r
 USING public.federation_inbox i
 WHERE i.id = r.inbox_id AND i.activity_type IN ('Like', 'Undo') AND r.recipient_user_ref IS NOT NULL;
DELETE FROM public.federation_inbox_conversation_identities WHERE kind IN ('like', 'like_undo');
DELETE FROM public.federation_inbox_sealed_post_evidence WHERE kind IN ('like', 'like_undo');
ALTER TABLE public.federation_inbox_sealed_post_evidence DROP CONSTRAINT federation_inbox_sealed_post_evidence_kind_check;
ALTER TABLE public.federation_inbox_sealed_post_evidence
    ADD CONSTRAINT federation_inbox_sealed_post_evidence_kind_check CHECK ((kind = ANY (ARRAY['share'::text, 'revision'::text, 'retraction'::text, 'comment'::text, 'comment_edit'::text, 'comment_retraction'::text])));
ALTER TABLE public.federation_inbox_conversation_identities DROP CONSTRAINT federation_inbox_conversation_identities_kind_check;
ALTER TABLE public.federation_inbox_conversation_identities
    ADD CONSTRAINT federation_inbox_conversation_identities_kind_check CHECK ((kind = ANY (ARRAY['comment'::text, 'comment_edit'::text, 'comment_retraction'::text])));
