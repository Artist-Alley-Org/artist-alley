-- SPDX-License-Identifier: AGPL-3.0-only
-- Copyright (C) 2026 Kenneth Blossom

-- 00143_federation_field_mapping_approvals.sql
--
-- #1776 (ADR 0110 §1 to §3): an operator's explicit approval that a peer's
-- custom field values, for one field code, map onto one local field
-- definition. An approval is bound to exactly what was reviewed: the
-- peer's stored id, the reviewed aa-field-schema/1 source definition and
-- its digest, the local definition it was reviewed against, and the schema
-- import receipt item that proves the review. Nothing reads approvals to
-- accept or show a value yet: asset-fields-1 stays disabled.
--
-- federation_field_mapping_approvals: one row per decision, kept as history.
--
--   - peer_id: the peer, by its stored id. ON DELETE CASCADE: a removed peer
--     takes its approvals with it, and a peer paired again is a new row with
--     a new id, so an approval never carries over to it.
--   - field_code: the field's stable code, the code of the reviewed source
--     definition and of the local definition.
--   - local_field_id: the local definition the approval was given for.
--     ON DELETE CASCADE: a definition deleted and created again under the
--     same code is a new row with a new id, so no approval carries over; the
--     classifier also refuses a local row whose id or code differs.
--   - source_definition: the reviewed portable field, as the exact bytes
--     whose SHA-256 is source_digest (spec §19.2), kept as text, never jsonb,
--     so the bytes and the digest stay reproducible. A CHECK binds the two.
--   - receipt_id, receipt_ordinal: the receipt item the approval was given
--     from. ON DELETE RESTRICT: the evidence of a review cannot be removed
--     while a decision made from it is kept.
--   - approved_at, approved_by_user_ref: when and by whom (SET NULL when the
--     account is removed).
--   - state: active, then at most one terminal state, revoked or replaced,
--     with ended_at and ended_by_user_ref.
--   - predecessor_id: the decision this one followed in the same (peer,
--     code) scope: the active approval it replaced, or the revoked approval
--     after which the operator chose to approve again; NULL for the first
--     approval of the scope. Fixed when the row is written.
--
-- The decisions of one scope form one chain, ordered by predecessor_id and
-- nothing else (never by time or by id): each decision has at most one
-- successor (a unique key), each scope at most one first decision (a partial
-- unique index), and a predecessor is always in the same scope (a composite
-- foreign key). The scope's current decision is the one with no successor.
-- An approve request names the decision it expects to be current, so a
-- delayed request can never act on a newer or ended state. At most one
-- approval is active per scope (a partial unique index). Every other column
-- is immutable, and an ended row never changes again (trigger below), so the
-- history is exactly what was decided.
--
-- Additive: a new table, no existing row changes.

-- +goose Up

CREATE TABLE public.federation_field_mapping_approvals (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    peer_id uuid NOT NULL,
    field_code text NOT NULL,
    local_field_id uuid NOT NULL,
    source_definition text NOT NULL,
    source_digest text NOT NULL,
    receipt_id uuid NOT NULL,
    receipt_ordinal smallint NOT NULL,
    state text DEFAULT 'active'::text NOT NULL,
    approved_at timestamp with time zone DEFAULT now() NOT NULL,
    approved_by_user_ref bigint,
    ended_at timestamp with time zone,
    ended_by_user_ref bigint,
    predecessor_id uuid,
    CONSTRAINT federation_field_mapping_approvals_pkey PRIMARY KEY (id),
    CONSTRAINT federation_field_mapping_approvals_scope_key UNIQUE (id, peer_id, field_code),
    CONSTRAINT federation_field_mapping_approvals_predecessor_key UNIQUE (predecessor_id),
    CONSTRAINT federation_field_mapping_approvals_peer_fkey FOREIGN KEY (peer_id) REFERENCES public.federation_peers(id) ON DELETE CASCADE,
    CONSTRAINT federation_field_mapping_approvals_field_fkey FOREIGN KEY (local_field_id) REFERENCES public.field_definition(id) ON DELETE CASCADE,
    CONSTRAINT federation_field_mapping_approvals_receipt_item_fkey FOREIGN KEY (receipt_id, receipt_ordinal) REFERENCES public.field_schema_import_receipt_item(receipt_id, ordinal) ON DELETE RESTRICT,
    CONSTRAINT federation_field_mapping_approvals_approved_by_fkey FOREIGN KEY (approved_by_user_ref) REFERENCES public."user"(ref) ON DELETE SET NULL,
    CONSTRAINT federation_field_mapping_approvals_ended_by_fkey FOREIGN KEY (ended_by_user_ref) REFERENCES public."user"(ref) ON DELETE SET NULL,
    CONSTRAINT federation_field_mapping_approvals_predecessor_fkey FOREIGN KEY (predecessor_id, peer_id, field_code) REFERENCES public.federation_field_mapping_approvals(id, peer_id, field_code) ON DELETE CASCADE,
    CONSTRAINT federation_field_mapping_approvals_code_check CHECK ((field_code ~ '^[a-z][a-z0-9_]*$'::text)),
    CONSTRAINT federation_field_mapping_approvals_state_check CHECK ((state = ANY (ARRAY['active'::text, 'revoked'::text, 'replaced'::text]))),
    CONSTRAINT federation_field_mapping_approvals_ended_check CHECK (((state = 'active'::text) = (ended_at IS NULL))),
    CONSTRAINT federation_field_mapping_approvals_ended_by_check CHECK (((ended_by_user_ref IS NULL) OR (ended_at IS NOT NULL))),
    CONSTRAINT federation_field_mapping_approvals_predecessor_check CHECK (((predecessor_id IS NULL) OR (predecessor_id <> id))),
    CONSTRAINT federation_field_mapping_approvals_digest_check CHECK ((source_digest = ('sha256:'::text || encode(sha256(convert_to(source_definition, 'UTF8'::name)), 'hex'::text))))
);

CREATE UNIQUE INDEX federation_field_mapping_approvals_active_key
    ON public.federation_field_mapping_approvals USING btree (peer_id, field_code) WHERE (state = 'active'::text);

CREATE UNIQUE INDEX federation_field_mapping_approvals_first_key
    ON public.federation_field_mapping_approvals USING btree (peer_id, field_code) WHERE (predecessor_id IS NULL);

CREATE INDEX federation_field_mapping_approvals_history_idx
    ON public.federation_field_mapping_approvals USING btree (peer_id, field_code, approved_at DESC, id DESC);

CREATE INDEX federation_field_mapping_approvals_field_idx
    ON public.federation_field_mapping_approvals USING btree (local_field_id);

CREATE INDEX federation_field_mapping_approvals_receipt_item_idx
    ON public.federation_field_mapping_approvals USING btree (receipt_id, receipt_ordinal);

-- +goose StatementBegin
CREATE FUNCTION public.federation_field_mapping_approvals_history() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    -- What was decided never changes.
    IF NEW.id IS DISTINCT FROM OLD.id OR NEW.peer_id IS DISTINCT FROM OLD.peer_id
       OR NEW.field_code IS DISTINCT FROM OLD.field_code OR NEW.local_field_id IS DISTINCT FROM OLD.local_field_id
       OR NEW.source_definition IS DISTINCT FROM OLD.source_definition OR NEW.source_digest IS DISTINCT FROM OLD.source_digest
       OR NEW.receipt_id IS DISTINCT FROM OLD.receipt_id OR NEW.receipt_ordinal IS DISTINCT FROM OLD.receipt_ordinal
       OR NEW.approved_at IS DISTINCT FROM OLD.approved_at OR NEW.predecessor_id IS DISTINCT FROM OLD.predecessor_id
       OR (NEW.approved_by_user_ref IS DISTINCT FROM OLD.approved_by_user_ref AND NEW.approved_by_user_ref IS NOT NULL) THEN
        RAISE EXCEPTION 'field mapping approval %: only its end is recorded (#1776)', OLD.id
            USING ERRCODE = 'integrity_constraint_violation';
    END IF;
    -- An ended approval never changes again; a removed account only clears
    -- its reference (the user foreign keys' SET NULL).
    IF OLD.state <> 'active' AND (NEW.state IS DISTINCT FROM OLD.state OR NEW.ended_at IS DISTINCT FROM OLD.ended_at
       OR (NEW.ended_by_user_ref IS DISTINCT FROM OLD.ended_by_user_ref AND NEW.ended_by_user_ref IS NOT NULL)) THEN
        RAISE EXCEPTION 'field mapping approval %: an ended approval never changes (#1776)', OLD.id
            USING ERRCODE = 'integrity_constraint_violation';
    END IF;
    RETURN NEW;
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER federation_field_mapping_approvals_history_trg BEFORE UPDATE ON public.federation_field_mapping_approvals
    FOR EACH ROW EXECUTE FUNCTION public.federation_field_mapping_approvals_history();

-- +goose Down

DROP TABLE IF EXISTS public.federation_field_mapping_approvals;
DROP FUNCTION IF EXISTS public.federation_field_mapping_approvals_history();
