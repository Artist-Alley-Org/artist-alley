-- SPDX-License-Identifier: AGPL-3.0-only
-- Copyright (C) 2026 Kenneth Blossom

-- 00134_federation_received_asset_provenance.sql
--
-- #1577 (spec v1 §17.4, ADR 0101): a preservation event a peer sent about
-- an asset this instance received from it, in an aa:Provenance carrying
-- aa:event. ADR 0101: "receiver-stored events are sender claims". A row is
-- the peer's claim, kept apart from everything this instance observed
-- itself: it never changes a received record, a file, a grant, the
-- receiver's own transfer and fixity ledger (federation_transfer_events) or
-- the local preservation history (asset_preservation_events), and it grants
-- no read.
--
-- federation_received_asset_provenance: one immutable row per accepted
-- claim.
--
--   - peer_id, activity_uri: the sending peer and the aa:Provenance id. One
--     claim per (peer, activity): a repeated delivery adds nothing, and the
--     same id with another payload is refused, never overwritten.
--   - actor_uri: the envelope's actor (on the peer's origin, its signature
--     verified at receipt), the actor the received record was announced by.
--   - published, published_seconds, published_nanos: the envelope's signed
--     published time; published keeps it to the microsecond for ordinary
--     use, the seconds and nanoseconds keep it exactly (a repeated delivery
--     is compared on them).
--   - origin_asset_uri: the asset the event is about (aa:event.object.asset,
--     equal to the envelope object), on the peer's origin.
--   - received_asset_id: the exact received record the claim is associated
--     with: the version aa:event.object.version names, or, without one, the
--     asset's current complete record.
--   - version_uri: aa:event.object.version as sent, or NULL.
--   - content_hash, file_position: the sha256 of aa:event.object.contentUri
--     (cas://), bytes of that record's file set, and the position of the one
--     file of the record with those bytes. The same bytes can stand in
--     several roles of one version: then the claim is about the bytes and
--     has no position. A position is never kept without a hash, and an
--     INSERT is refused unless the hash, and the position when kept, match
--     the record's files.
--   - event_id, event_type, event_date_time, outcome: aa:event's id,
--     eventType, dateTime and outcome. One claim per (peer, event id): an
--     event id kept under another activity is refused, never overwritten.
--   - event: the aa:event member as received (§17.4), the claim itself.
--   - grant_id: the live inbound grant that covered the asset when the claim
--     was accepted.
--   - received_at: when it was accepted.
--
-- Immutable: an UPDATE is refused. A row goes only with its peer or its
-- received record (or, with a position, its file).
--
-- Additive: a new table, no existing row changes.

-- +goose Up
CREATE TABLE public.federation_received_asset_provenance (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    peer_id uuid NOT NULL,
    activity_uri text NOT NULL,
    actor_uri text NOT NULL,
    published timestamp with time zone NOT NULL,
    published_seconds bigint NOT NULL,
    published_nanos integer NOT NULL,
    origin_asset_uri text NOT NULL,
    received_asset_id uuid NOT NULL,
    version_uri text,
    content_hash text,
    file_position integer,
    event_id text NOT NULL,
    event_type text NOT NULL,
    event_date_time timestamp with time zone NOT NULL,
    outcome text NOT NULL,
    event jsonb NOT NULL,
    grant_id uuid NOT NULL,
    received_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT federation_received_asset_provenance_pkey PRIMARY KEY (id),
    CONSTRAINT federation_received_asset_provenance_activity_key UNIQUE (peer_id, activity_uri),
    CONSTRAINT federation_received_asset_provenance_event_key UNIQUE (peer_id, event_id),
    CONSTRAINT federation_received_asset_provenance_peer_id_fkey FOREIGN KEY (peer_id) REFERENCES public.federation_peers(id) ON DELETE CASCADE,
    CONSTRAINT federation_received_asset_provenance_received_asset_id_fkey FOREIGN KEY (received_asset_id) REFERENCES public.federation_received_assets(id) ON DELETE CASCADE,
    CONSTRAINT federation_received_asset_provenance_file_fkey FOREIGN KEY (received_asset_id, file_position) REFERENCES public.federation_received_asset_files(received_asset_id, "position") ON DELETE CASCADE,
    CONSTRAINT federation_received_asset_provenance_event_type_check CHECK ((event_type = ANY (ARRAY['ingestion'::text, 'fixity-check'::text, 'format-identification'::text, 'virus-check'::text, 'migration'::text, 'replication'::text, 'transfer'::text, 'deaccession'::text]))),
    CONSTRAINT federation_received_asset_provenance_outcome_check CHECK ((outcome = ANY (ARRAY['success'::text, 'failure'::text, 'warning'::text]))),
    CONSTRAINT federation_received_asset_provenance_content_check CHECK ((((file_position IS NULL) OR (content_hash IS NOT NULL)) AND ((content_hash IS NULL) OR (content_hash ~ '^[0-9a-f]{64}$'::text)))),
    CONSTRAINT federation_received_asset_provenance_nanos_check CHECK (((published_nanos >= 0) AND (published_nanos <= 999999999))),
    CONSTRAINT federation_received_asset_provenance_event_check CHECK ((jsonb_typeof(event) = 'object'::text))
);

CREATE INDEX federation_received_asset_provenance_record_idx ON public.federation_received_asset_provenance USING btree (received_asset_id);

-- +goose StatementBegin
CREATE FUNCTION public.federation_received_asset_provenance_immutable() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    RAISE EXCEPTION 'received asset provenance %: a peer claim is immutable (#1577)', OLD.id
        USING ERRCODE = 'integrity_constraint_violation';
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER federation_received_asset_provenance_immutable_trg BEFORE UPDATE ON public.federation_received_asset_provenance
    FOR EACH ROW EXECUTE FUNCTION public.federation_received_asset_provenance_immutable();

-- +goose StatementBegin
CREATE FUNCTION public.federation_received_asset_provenance_file_check() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF NEW.content_hash IS NOT NULL AND NOT EXISTS (
        SELECT 1 FROM public.federation_received_asset_files f
         WHERE f.received_asset_id = NEW.received_asset_id AND f.object_hash = NEW.content_hash
           AND (NEW.file_position IS NULL OR f."position" = NEW.file_position)) THEN
        RAISE EXCEPTION 'received asset provenance: the content is not that file of record % (#1577)', NEW.received_asset_id
            USING ERRCODE = 'integrity_constraint_violation';
    END IF;
    RETURN NEW;
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER federation_received_asset_provenance_file_check_trg BEFORE INSERT ON public.federation_received_asset_provenance
    FOR EACH ROW EXECUTE FUNCTION public.federation_received_asset_provenance_file_check();

COMMENT ON TABLE public.federation_received_asset_provenance IS 'archival-1 receiver (#1577, spec v1 §17.4, ADR 0101): a preservation event a peer sent about an asset received from it, kept as that peer''s claim, associated with the exact received record and actor (and its bytes, with the file when unique), never copied into this instance''s own fixity results, ledger or history, and granting no read. Immutable; one per (peer, activity) and per (peer, event id).';

-- +goose Down

-- Down refuses while a claim is kept, rather than discard what a peer told
-- this instance: once no row is left (each removed with its peer or its
-- received record), it drops the table and its trigger function.
-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM public.federation_received_asset_provenance) THEN
        RAISE EXCEPTION '00134 down: received asset provenance claims are kept; Down would discard what peers told this instance (#1577)'
            USING ERRCODE = 'object_not_in_prerequisite_state';
    END IF;
END;
$$;
-- +goose StatementEnd

DROP TABLE IF EXISTS public.federation_received_asset_provenance;
DROP FUNCTION IF EXISTS public.federation_received_asset_provenance_file_check();
DROP FUNCTION IF EXISTS public.federation_received_asset_provenance_immutable();
