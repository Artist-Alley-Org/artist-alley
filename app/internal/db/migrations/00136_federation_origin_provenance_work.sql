-- SPDX-License-Identifier: AGPL-3.0-only
-- Copyright (C) 2026 Kenneth Blossom

-- 00136_federation_origin_provenance_work.sql
--
-- #1577 (spec v1 §17.4, ADR 0101): the obligation to tell the peer a
-- completed original transfer went to about it, as one aa:Provenance
-- carrying that transfer's PREMIS `transfer` event.
--
-- federation_origin_provenance_work: one row per origin transfer event
-- (migration 00135), inserted by the same statement that records the
-- event (cas.OriginTransferEvents), so an event and its obligation commit
-- or roll back together. Events recorded before this migration get no row:
-- old transfer history is never broadcast.
--
--   - transfer_event_id: the event; the row goes with it (and so with its
--     asset).
--   - state: 'pending' (to decide), 'recorded' (one aa:Provenance was
--     recorded for it: activity_id) or 'declined' (never sent: reason).
--     A decided row never changes again, so the event is recorded at most
--     once, whatever the workers, claims, restarts or retries.
--   - attempts, next_attempt_at: the bounded retry of a pending row whose
--     sending was not decidable yet (the peer's announcement not
--     delivered yet); last_reason is the last such cause.
--   - activity_id: the recorded aa:Provenance (activities.id); no foreign
--     key, so the record of what was recorded outlives the activity.
--   - created_at, decided_at: when the obligation was written and decided.
--
-- activities.activity_type gains 'aa:Provenance' (spec v1 §17.4), the type
-- of the activity a recorded obligation writes; every existing row already
-- satisfies the wider set.
--
-- The row is local work, never authority to send: the processor
-- (assetsend.ProvenanceWork) and the delivery worker each check the live
-- peer, share, asset, owner, tier, bytes and announcement again.
--
-- Additive: a new table and one more allowed activity type; no existing row
-- changes.

-- +goose Up
ALTER TABLE public.activities DROP CONSTRAINT activities_activity_type_check;
ALTER TABLE public.activities ADD CONSTRAINT activities_activity_type_check CHECK ((activity_type = ANY (ARRAY['Create'::text, 'Update'::text, 'Delete'::text, 'Follow'::text, 'Accept'::text, 'Reject'::text, 'Undo'::text, 'Like'::text, 'Announce'::text, 'Block'::text, 'Add'::text, 'Remove'::text, 'aa:Share'::text, 'aa:Unshare'::text, 'aa:RevokeShare'::text, 'aa:Approve'::text, 'aa:RequestChanges'::text, 'aa:MarkReviewed'::text, 'aa:Annotation'::text, 'aa:WorkflowTransition'::text, 'aa:AssetVersion'::text, 'aa:Subscribe'::text, 'aa:Mention'::text, 'aa:Provenance'::text])));

CREATE TABLE public.federation_origin_provenance_work (
    transfer_event_id uuid NOT NULL,
    state text DEFAULT 'pending'::text NOT NULL,
    attempts integer DEFAULT 0 NOT NULL,
    next_attempt_at timestamp with time zone DEFAULT now() NOT NULL,
    last_reason text,
    activity_id uuid,
    reason text,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    decided_at timestamp with time zone,
    CONSTRAINT federation_origin_provenance_work_pkey PRIMARY KEY (transfer_event_id),
    CONSTRAINT federation_origin_provenance_work_event_fkey FOREIGN KEY (transfer_event_id) REFERENCES public.federation_origin_transfer_events(id) ON DELETE CASCADE,
    CONSTRAINT federation_origin_provenance_work_activity_key UNIQUE (activity_id),
    CONSTRAINT federation_origin_provenance_work_state_check CHECK ((state = ANY (ARRAY['pending'::text, 'recorded'::text, 'declined'::text]))),
    CONSTRAINT federation_origin_provenance_work_attempts_check CHECK ((attempts >= 0)),
    CONSTRAINT federation_origin_provenance_work_decision_check CHECK (CASE state
        WHEN 'pending'::text THEN ((decided_at IS NULL) AND (activity_id IS NULL) AND (reason IS NULL))
        WHEN 'recorded'::text THEN ((decided_at IS NOT NULL) AND (activity_id IS NOT NULL) AND (reason IS NULL))
        ELSE ((decided_at IS NOT NULL) AND (activity_id IS NULL) AND (reason IS NOT NULL) AND (reason <> ''::text))
    END)
);

CREATE INDEX federation_origin_provenance_work_due_idx ON public.federation_origin_provenance_work USING btree (next_attempt_at, transfer_event_id) WHERE (state = 'pending'::text);

-- +goose StatementBegin
CREATE FUNCTION public.federation_origin_provenance_work_decided() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF OLD.state <> 'pending' THEN
        RAISE EXCEPTION 'origin provenance work %: a decided row never changes (#1577)', OLD.transfer_event_id
            USING ERRCODE = 'integrity_constraint_violation';
    END IF;
    RETURN NEW;
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER federation_origin_provenance_work_decided_trg BEFORE UPDATE ON public.federation_origin_provenance_work
    FOR EACH ROW EXECUTE FUNCTION public.federation_origin_provenance_work_decided();

COMMENT ON TABLE public.federation_origin_provenance_work IS 'archival-1 origin (#1577, spec v1 §17.4, ADR 0101): the obligation to send one aa:Provenance for one origin transfer event, inserted with the event; pending, then recorded once (activity_id) or declined (reason), never changed after. Local work, not authority to send: the live peer, share, asset and announcement are checked again.';

-- +goose Down

-- Down refuses while an aa:Provenance is kept, rather than discard what this
-- instance recorded: the narrower type set could not hold it.
-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM public.activities WHERE activity_type = 'aa:Provenance') THEN
        RAISE EXCEPTION '00136 down: aa:Provenance activities are kept; Down would discard them (#1577)'
            USING ERRCODE = 'object_not_in_prerequisite_state';
    END IF;
END;
$$;
-- +goose StatementEnd

DROP TABLE IF EXISTS public.federation_origin_provenance_work;
DROP FUNCTION IF EXISTS public.federation_origin_provenance_work_decided();
ALTER TABLE public.activities DROP CONSTRAINT activities_activity_type_check;
ALTER TABLE public.activities ADD CONSTRAINT activities_activity_type_check CHECK ((activity_type = ANY (ARRAY['Create'::text, 'Update'::text, 'Delete'::text, 'Follow'::text, 'Accept'::text, 'Reject'::text, 'Undo'::text, 'Like'::text, 'Announce'::text, 'Block'::text, 'Add'::text, 'Remove'::text, 'aa:Share'::text, 'aa:Unshare'::text, 'aa:RevokeShare'::text, 'aa:Approve'::text, 'aa:RequestChanges'::text, 'aa:MarkReviewed'::text, 'aa:Annotation'::text, 'aa:WorkflowTransition'::text, 'aa:AssetVersion'::text, 'aa:Subscribe'::text, 'aa:Mention'::text])));
