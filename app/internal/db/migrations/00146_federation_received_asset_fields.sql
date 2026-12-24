-- SPDX-License-Identifier: AGPL-3.0-only
-- Copyright (C) 2026 Kenneth Blossom

-- 00146_federation_received_asset_fields.sql
--
-- #1776 (spec v1 §19.6, ADR 0110 §3, §7): the complete custom-value
-- snapshot of an asset-fields-1 Update, as this instance received it.
--
-- One row per accepted aa:fields member, linked one to one to the
-- immutable revision (migration 00094) its activity left, exactly as an
-- aa:metadata snapshot is (00098). The revision holds the activity's
-- identity (peer, activity URI), actor, version, file set and flags; this
-- row holds what the profile adds:
--
--   - member: the validated member in its RFC 8785 form, the form a sender
--     writes (§19.4), so a redelivery compares byte for byte; snapshot is
--     the same value as jsonb, for reading. An empty set is a snapshot (a
--     deliberate clear), not its absence. The wire rules are the
--     validator's (federation.ParseAssetFields); the checks below only keep
--     the stored form honest;
--   - published_seconds and published_nanos: the activity's signed
--     published to the nanosecond, for ordering and the duplicate check;
--     published_text is the same instant in UTC, as RFC 3339;
--   - the FIRST accepted origin signature as declared on the envelope, and
--     recipient_signer_key_id, THIS instance's identity the grant names.
--
-- These are the peer's claims. A row is immutable and goes with its
-- revision (and so with its peer). It is kept apart from the descriptive
-- snapshot and from every local table: no field definition, value, value
-- history, default or permission is created or changed from it, and
-- nothing that decides access reads it. Which snapshot is current, and
-- whether a claim may be shown, are derived when read.

-- +goose Up

CREATE TABLE IF NOT EXISTS public.federation_received_asset_fields (
    revision_id uuid NOT NULL,
    profile_token text NOT NULL,
    member text NOT NULL,
    snapshot jsonb NOT NULL,
    published_seconds bigint NOT NULL,
    published_nanos integer NOT NULL,
    published_text text NOT NULL,
    origin_signer_key_id text NOT NULL,
    origin_signature_algorithm text NOT NULL,
    origin_signature_value text NOT NULL,
    recipient_signer_key_id text NOT NULL,
    received_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT federation_received_asset_fields_pkey PRIMARY KEY (revision_id),
    CONSTRAINT federation_received_asset_fields_revision_id_fkey FOREIGN KEY (revision_id)
        REFERENCES public.federation_received_asset_revisions(id) ON DELETE CASCADE,
    CONSTRAINT federation_received_asset_fields_profile_check CHECK (profile_token = 'asset-fields-1'::text),
    CONSTRAINT federation_received_asset_fields_nanos_check CHECK (published_nanos >= 0 AND published_nanos <= 999999999),
    CONSTRAINT federation_received_asset_fields_member_check CHECK (octet_length(member) <= 65536 AND snapshot = member::jsonb),
    CONSTRAINT federation_received_asset_fields_snapshot_check CHECK (
        jsonb_typeof(snapshot) = 'object'::text
        AND (snapshot - 'fields'::text) = '{}'::jsonb
        AND jsonb_typeof(snapshot -> 'fields') = 'array'::text
        AND jsonb_array_length(snapshot -> 'fields') <= 64),
    CONSTRAINT federation_received_asset_fields_signers_check CHECK (origin_signer_key_id <> ''::text
        AND origin_signature_algorithm <> ''::text AND origin_signature_value <> ''::text
        AND recipient_signer_key_id <> ''::text)
);

COMMENT ON TABLE public.federation_received_asset_fields IS 'The complete custom-value snapshot of an asset-fields-1 Update as this instance received it (#1776, spec v1 §19.6): one immutable row per accepted aa:fields member, linked to its revision, in its RFC 8785 form, with the signed published to the nanosecond, the first accepted origin signature as declared, and this instance''s recipient identity. The peer''s claims: no local definition, value or permission is created from it, which snapshot is current and whether a claim may be shown are derived when read, and nothing that decides access reads it.';

-- +goose StatementBegin
CREATE OR REPLACE FUNCTION public.federation_received_asset_fields_immutable() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    RAISE EXCEPTION 'received asset fields %: a snapshot is immutable (#1776)', OLD.revision_id
        USING ERRCODE = 'integrity_constraint_violation';
END;
$$;
-- +goose StatementEnd

DROP TRIGGER IF EXISTS federation_received_asset_fields_immutable_trg ON public.federation_received_asset_fields;
CREATE TRIGGER federation_received_asset_fields_immutable_trg BEFORE UPDATE ON public.federation_received_asset_fields
    FOR EACH ROW EXECUTE FUNCTION public.federation_received_asset_fields_immutable();

-- +goose Down

-- Down refuses while a snapshot is kept, rather than discard what a peer
-- told this instance: once no row is left (each removed with its revision
-- and peer), it drops the table.
-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM public.federation_received_asset_fields) THEN
        RAISE EXCEPTION '00146 down: received asset fields are kept; Down would discard what peers told this instance (#1776)'
            USING ERRCODE = 'object_not_in_prerequisite_state';
    END IF;
END;
$$;
-- +goose StatementEnd

DROP TRIGGER IF EXISTS federation_received_asset_fields_immutable_trg ON public.federation_received_asset_fields;
DROP FUNCTION IF EXISTS public.federation_received_asset_fields_immutable();
DROP TABLE IF EXISTS public.federation_received_asset_fields;
