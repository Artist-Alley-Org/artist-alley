-- SPDX-License-Identifier: AGPL-3.0-only
-- Copyright (C) 2026 Kenneth Blossom

-- 00135_federation_origin_transfer_events.sql
--
-- #1577 (spec v1 §17.4, ADR 0101): what this instance, as the origin, sent
-- to a peer: one row per completed signed GET of the original file route
-- (GET /federation/assets/{asset_id}/files/original/{sha256}?size=N,
-- #72, §8.5), written after the whole body was copied. It is this
-- instance's own record of a transfer (the PREMIS `transfer` event the
-- sender records, §17.4), kept for a later projection to its peers; nothing
-- sends it yet. A completed copy does not say the peer received or verified
-- the bytes: the receiver records its own ingestion and fixity check, apart
-- from this.
--
-- federation_origin_transfer_events: one immutable row per completed copy.
--
--   - id: the event's stable identity.
--   - event_type: 'transfer' (the only event this table holds).
--   - asset_id: the local asset served (a foreign key: the row goes with
--     the asset).
--   - owner_user_ref, peer_id, share_id: snapshots of the CAS decision that
--     allowed the request (shares.CanPeerFetchOriginal): the asset's owner,
--     the paired peer the bytes went to and the share that authorized them.
--   - signer_key_id, requester_actor_uri: the key the request was signed
--     with, and the peer actor that signed it (NULL for the peer's instance
--     key).
--   - byte_class: 'original' (the only route recorded).
--   - object_hash, size_bytes: the stored original's sha256 and size, as the
--     decision validated them against the request.
--   - bytes_sent: the bytes actually written, equal to size_bytes (only a
--     complete copy is recorded).
--   - started_at, completed_at: when the request was decided and when the
--     body was written.
--   - recorded_at: when this row was written.
--
-- No version is recorded: the original route serves the asset's stored
-- original by hash, not a version, so no version association is guessed.
-- A HEAD, a refused request, an unavailable object, and a short or failed
-- copy are never recorded (the federation.cas.* audit keeps those).
--
-- Snapshots, no foreign keys (as the receiver's ledger, 00089): the
-- owner, peer and share are the decision's facts at that moment, so
-- removing the peer or the share, or changing or removing the owner, while
-- the asset remains leaves its history in place and never prevents
-- recording a copy already allowed. They are history, never a live
-- permission; a later projection checks the live peer, share, asset and
-- actor itself.
--
-- Immutable: an UPDATE is refused. A row goes only with its asset (the
-- asset's own deletion is unchanged); nothing else removes it.
--
-- Additive: a new table, no existing row changes.

-- +goose Up
CREATE TABLE public.federation_origin_transfer_events (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    event_type text DEFAULT 'transfer'::text NOT NULL,
    asset_id uuid NOT NULL,
    owner_user_ref bigint NOT NULL,
    peer_id uuid NOT NULL,
    share_id uuid NOT NULL,
    signer_key_id text NOT NULL,
    requester_actor_uri text,
    byte_class text NOT NULL,
    object_hash text NOT NULL,
    size_bytes bigint NOT NULL,
    bytes_sent bigint NOT NULL,
    started_at timestamp with time zone NOT NULL,
    completed_at timestamp with time zone NOT NULL,
    recorded_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT federation_origin_transfer_events_pkey PRIMARY KEY (id),
    CONSTRAINT federation_origin_transfer_events_asset_id_fkey FOREIGN KEY (asset_id) REFERENCES public.assets(id) ON DELETE CASCADE,
    CONSTRAINT federation_origin_transfer_events_event_type_check CHECK ((event_type = 'transfer'::text)),
    CONSTRAINT federation_origin_transfer_events_byte_class_check CHECK ((byte_class = 'original'::text)),
    CONSTRAINT federation_origin_transfer_events_hash_check CHECK ((object_hash ~ '^[0-9a-f]{64}$'::text)),
    CONSTRAINT federation_origin_transfer_events_size_check CHECK (((size_bytes >= 0) AND (bytes_sent = size_bytes))),
    CONSTRAINT federation_origin_transfer_events_signer_check CHECK (((signer_key_id <> ''::text) AND ((requester_actor_uri IS NULL) OR (requester_actor_uri <> ''::text)))),
    CONSTRAINT federation_origin_transfer_events_time_check CHECK ((completed_at >= started_at))
);

CREATE INDEX federation_origin_transfer_events_asset_idx ON public.federation_origin_transfer_events USING btree (asset_id, completed_at);

-- +goose StatementBegin
CREATE FUNCTION public.federation_origin_transfer_events_immutable() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    RAISE EXCEPTION 'origin transfer event %: an event is immutable (#1577)', OLD.id
        USING ERRCODE = 'integrity_constraint_violation';
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER federation_origin_transfer_events_immutable_trg BEFORE UPDATE ON public.federation_origin_transfer_events
    FOR EACH ROW EXECUTE FUNCTION public.federation_origin_transfer_events_immutable();

COMMENT ON TABLE public.federation_origin_transfer_events IS 'archival-1 origin (#1577, spec v1 §17.4, ADR 0101): one immutable row per completed signed GET of the original file route, written after the whole body was copied: the asset (the row goes with it), snapshots of its owner, the peer and the share the CAS decision allowed (no foreign key: history, not a live permission), the signer, the validated hash and size, and the bytes written. This instance''s own transfer record, not proof of receipt or fixity; nothing sends it yet.';

-- +goose Down

-- Down refuses while an event is kept, rather than discard this instance's
-- record of what it sent: once no row is left, it drops the table.
-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM public.federation_origin_transfer_events) THEN
        RAISE EXCEPTION '00135 down: origin transfer events are kept; Down would discard what this instance sent (#1577)'
            USING ERRCODE = 'object_not_in_prerequisite_state';
    END IF;
END;
$$;
-- +goose StatementEnd

DROP TABLE IF EXISTS public.federation_origin_transfer_events;
DROP FUNCTION IF EXISTS public.federation_origin_transfer_events_immutable();
