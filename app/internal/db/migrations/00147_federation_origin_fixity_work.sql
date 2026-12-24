-- SPDX-License-Identifier: AGPL-3.0-only
-- Copyright (C) 2026 Kenneth Blossom

-- 00147_federation_origin_fixity_work.sql
--
-- #1776 (ADR 0110 §6, spec v1 §17.4, ADR 0101): the obligation to tell a
-- peer about one of this instance's own fixity checks of an asset original
-- it was told about, as one aa:Provenance carrying a PREMIS `fixity-check`
-- event. The transfer obligation (00136) is unchanged and separate.
--
-- federation_origin_fixity_cutoff: one row, written by Up, holding the
-- instant before which no check ever travels. A check is considered only
-- when its occurred_at is strictly after it, so neither the history kept
-- before this migration nor a row inserted later with an older occurred_at
-- is ever broadcast. It never changes.
--
-- federation_origin_fixity_work: one row per (fixity event, peer), written
-- by the trigger on asset_preservation_events in the transaction that
-- records the check, so a check and its obligations commit or roll back
-- together. The peers are decided once, there and then, and never added
-- later: a later announcement, regrant or upgrade makes no earlier check
-- eligible. A row is written only when, in that statement's snapshot:
--
--   - the check is this instance's own (source local), a fixity-check, of
--     the `original` variant, after the cutoff;
--   - the asset is local, live, public or team and owned;
--   - the peer is enabled, connected and not blocked, with archival-1 and
--     original-transfer-1 in its stored intersection;
--   - a live, unexpired, peer-wide original-file share of the asset to the
--     peer has its aa:Share recorded (the oldest such: share_id,
--     share_activity_id);
--   - an aa:AssetVersion of the asset was delivered to the peer (its outbox
--     row sent) strictly before the check (sent_at < occurred_at: equal is
--     not after), and its delivered claims list the checked bytes as an
--     original (the highest such: announcement_activity_id, announced_at).
--
-- Each row is pending, then recorded once (activity_id) or declined
-- (reason), and never changes after, so a check is recorded at most once
-- per peer, whatever the workers, claims, restarts or retries. The row is
-- local work, never authority to send: the processor
-- (assetsend.FixityWork) and the delivery worker check the asset, owner,
-- tier, peer, profiles, share and announcement again with these ids.
--
-- Additive: two new tables, one trigger; no existing row changes.

-- +goose Up
CREATE TABLE public.federation_origin_fixity_cutoff (
    singleton boolean DEFAULT true NOT NULL,
    cutoff timestamp with time zone DEFAULT clock_timestamp() NOT NULL,
    CONSTRAINT federation_origin_fixity_cutoff_pkey PRIMARY KEY (singleton),
    CONSTRAINT federation_origin_fixity_cutoff_singleton_check CHECK (singleton)
);

INSERT INTO public.federation_origin_fixity_cutoff DEFAULT VALUES;

-- +goose StatementBegin
CREATE FUNCTION public.federation_origin_fixity_cutoff_fixed() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    RAISE EXCEPTION 'origin fixity cutoff: it never changes (#1776)'
        USING ERRCODE = 'integrity_constraint_violation';
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER federation_origin_fixity_cutoff_fixed_trg BEFORE UPDATE OR DELETE ON public.federation_origin_fixity_cutoff
    FOR EACH ROW EXECUTE FUNCTION public.federation_origin_fixity_cutoff_fixed();

COMMENT ON TABLE public.federation_origin_fixity_cutoff IS 'archival-1 origin (#1776, ADR 0110 §6): the one instant (written by migration 00147) a fixity check must be strictly after to travel to a peer: no earlier history is ever broadcast. Never changes.';

CREATE TABLE public.federation_origin_fixity_work (
    preservation_event_id uuid NOT NULL,
    peer_id uuid NOT NULL,
    asset_id uuid NOT NULL,
    owner_user_ref bigint NOT NULL,
    share_id uuid NOT NULL,
    share_activity_id uuid NOT NULL,
    announcement_activity_id uuid NOT NULL,
    announced_at timestamp with time zone NOT NULL,
    state text DEFAULT 'pending'::text NOT NULL,
    attempts integer DEFAULT 0 NOT NULL,
    next_attempt_at timestamp with time zone DEFAULT now() NOT NULL,
    last_reason text,
    activity_id uuid,
    reason text,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    decided_at timestamp with time zone,
    CONSTRAINT federation_origin_fixity_work_pkey PRIMARY KEY (preservation_event_id, peer_id),
    CONSTRAINT federation_origin_fixity_work_event_fkey FOREIGN KEY (preservation_event_id) REFERENCES public.asset_preservation_events(id) ON DELETE CASCADE,
    CONSTRAINT federation_origin_fixity_work_peer_fkey FOREIGN KEY (peer_id) REFERENCES public.federation_peers(id) ON DELETE CASCADE,
    CONSTRAINT federation_origin_fixity_work_activity_key UNIQUE (activity_id),
    CONSTRAINT federation_origin_fixity_work_state_check CHECK ((state = ANY (ARRAY['pending'::text, 'recorded'::text, 'declined'::text]))),
    CONSTRAINT federation_origin_fixity_work_attempts_check CHECK ((attempts >= 0)),
    CONSTRAINT federation_origin_fixity_work_decision_check CHECK (CASE state
        WHEN 'pending'::text THEN ((decided_at IS NULL) AND (activity_id IS NULL) AND (reason IS NULL))
        WHEN 'recorded'::text THEN ((decided_at IS NOT NULL) AND (activity_id IS NOT NULL) AND (reason IS NULL))
        ELSE ((decided_at IS NOT NULL) AND (activity_id IS NULL) AND (reason IS NOT NULL) AND (reason <> ''::text))
    END)
);

CREATE INDEX federation_origin_fixity_work_due_idx ON public.federation_origin_fixity_work USING btree (next_attempt_at, preservation_event_id, peer_id) WHERE (state = 'pending'::text);

-- +goose StatementBegin
CREATE FUNCTION public.federation_origin_fixity_work_decided() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF OLD.state <> 'pending' THEN
        RAISE EXCEPTION 'origin fixity work % %: a decided row never changes (#1776)', OLD.preservation_event_id, OLD.peer_id
            USING ERRCODE = 'integrity_constraint_violation';
    END IF;
    IF (NEW.preservation_event_id, NEW.peer_id, NEW.asset_id, NEW.owner_user_ref, NEW.share_id, NEW.share_activity_id,
        NEW.announcement_activity_id, NEW.announced_at, NEW.created_at)
       IS DISTINCT FROM (OLD.preservation_event_id, OLD.peer_id, OLD.asset_id, OLD.owner_user_ref, OLD.share_id, OLD.share_activity_id,
        OLD.announcement_activity_id, OLD.announced_at, OLD.created_at) THEN
        RAISE EXCEPTION 'origin fixity work % %: the eligible authority never changes (#1776)', OLD.preservation_event_id, OLD.peer_id
            USING ERRCODE = 'integrity_constraint_violation';
    END IF;
    RETURN NEW;
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER federation_origin_fixity_work_decided_trg BEFORE UPDATE ON public.federation_origin_fixity_work
    FOR EACH ROW EXECUTE FUNCTION public.federation_origin_fixity_work_decided();

COMMENT ON TABLE public.federation_origin_fixity_work IS 'archival-1 origin (#1776, ADR 0110 §6, spec v1 §17.4): the obligation to send one aa:Provenance for one local fixity check of an asset original to one peer, written with the check for exactly the peers then eligible (delivered an announcement listing those bytes strictly before the check, after the cutoff); pending, then recorded once (activity_id) or declined (reason), never changed after. Local work, not authority to send.';

-- +goose StatementBegin
CREATE FUNCTION public.federation_origin_fixity_enqueue() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF NEW.occurred_at <= (SELECT c.cutoff FROM public.federation_origin_fixity_cutoff c) THEN
        RETURN NULL;
    END IF;
    INSERT INTO public.federation_origin_fixity_work
        (preservation_event_id, peer_id, asset_id, owner_user_ref, share_id, share_activity_id, announcement_activity_id, announced_at)
    SELECT NEW.id, pe.id, a.id, a.owner_user_ref, sh.id, sh.granted_activity_id, ann.activity_id, ann.sent_at
      FROM public.assets a
      JOIN public.federation_peers pe
        ON pe.enabled AND pe.status = 'connected' AND NOT pe.blocked AND jsonb_typeof(pe.capabilities) = 'array'
       AND pe.capabilities ?& ARRAY['archival-1', 'original-transfer-1']
      JOIN LATERAL (
            SELECT s.id, s.granted_activity_id
              FROM public.federation_shares s
             WHERE s.peer_id = pe.id AND s.object_kind = 'asset' AND s.object_id = a.id AND s.allow_original
               AND s.target_user_url IS NULL AND s.revoked_at IS NULL AND (s.expires_at IS NULL OR s.expires_at > now())
               AND s.granted_activity_id IS NOT NULL
             ORDER BY s.created_at, s.id
             LIMIT 1) sh ON TRUE
      JOIN LATERAL (
            SELECT c.activity_id, o.sent_at
              FROM public.federation_asset_announcement_claims c
              JOIN public.activities act ON act.id = c.activity_id AND act.activity_type = 'aa:AssetVersion' AND act.source = 'local'
                                        AND act.object_kind = 'asset' AND act.object_local_id = a.id::text
              JOIN public.federation_outbox o ON o.activity_id = c.activity_id AND o.peer_id = c.peer_id AND o.target_user_url IS NULL
                                             AND o.status = 'sent' AND o.sent_at IS NOT NULL AND o.sent_at < NEW.occurred_at
             WHERE c.peer_id = pe.id AND c.asset_id = a.id
               AND c.files @> jsonb_build_array(jsonb_build_object('role', 'original', 'sha256', NEW.object_hash))
             ORDER BY c.version_number DESC, o.sent_at DESC, c.activity_id
             LIMIT 1) ann ON TRUE
     WHERE a.id = NEW.asset_id AND a.origin_server_id IS NULL AND a.deleted_at IS NULL AND a.owner_user_ref IS NOT NULL
       AND a.sensitivity = ANY (ARRAY['public'::text, 'team'::text]);
    RETURN NULL;
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER federation_origin_fixity_enqueue_trg AFTER INSERT ON public.asset_preservation_events
    FOR EACH ROW WHEN (NEW.source = 'local' AND NEW.event_type = 'fixity-check' AND NEW.variant_key = 'original')
    EXECUTE FUNCTION public.federation_origin_fixity_enqueue();

-- +goose Down

-- Down refuses while an obligation was recorded, rather than lose which
-- check an aa:Provenance was for; pending and declined rows go with it.
-- The refusal holds through the drops: in the producers' order (a check's
-- row, then its obligations), Down first takes asset_preservation_events
-- in SHARE ROW EXCLUSIVE mode, which stops new checks (and so new
-- obligations) without blocking any read, then the obligations in ACCESS
-- EXCLUSIVE mode, which waits for every processor or delivery holding one
-- and keeps out the next (each reads the obligations before the checks).
-- So no obligation becomes recorded between the check below and the drop,
-- and neither lock order can deadlock with a producer or a processor. The
-- one transaction goose runs Down in holds both until it commits or rolls
-- back.
LOCK TABLE public.asset_preservation_events IN SHARE ROW EXCLUSIVE MODE;
LOCK TABLE public.federation_origin_fixity_work IN ACCESS EXCLUSIVE MODE;

-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM public.federation_origin_fixity_work WHERE state = 'recorded') THEN
        RAISE EXCEPTION '00147 down: fixity provenance was recorded; Down would lose what it was for (#1776)'
            USING ERRCODE = 'object_not_in_prerequisite_state';
    END IF;
END;
$$;
-- +goose StatementEnd

DROP TRIGGER IF EXISTS federation_origin_fixity_enqueue_trg ON public.asset_preservation_events;
DROP FUNCTION IF EXISTS public.federation_origin_fixity_enqueue();
DROP TABLE IF EXISTS public.federation_origin_fixity_work;
DROP FUNCTION IF EXISTS public.federation_origin_fixity_work_decided();
DROP TABLE IF EXISTS public.federation_origin_fixity_cutoff;
DROP FUNCTION IF EXISTS public.federation_origin_fixity_cutoff_fixed();
