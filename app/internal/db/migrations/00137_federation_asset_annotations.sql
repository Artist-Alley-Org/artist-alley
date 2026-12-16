-- SPDX-License-Identifier: AGPL-3.0-only
-- Copyright (C) 2026 Kenneth Blossom

-- 00137_federation_asset_annotations.sql
--
-- #1578 (spec v1 §17.5, ADR 0053 amendment 2026-11-17): a W3C Web
-- Annotation a peer's grantee made on the canonical IIIF canvas of one of
-- this instance's own assets, received as an aa:Annotation under archival-1
-- and applied after the share, peer and asset checks
-- (annotations.Service.Apply).
--
-- federation_asset_annotations: one immutable row per accepted remote
-- activity. It is the remote claim as received, apart from every local
-- whiteboard, text-range annotation and comment.
--
--   - peer_id, actor_uri, activity_uri: the activity's immutable identity
--     (the bound peer, its signing actor and the envelope id); one row per
--     peer and envelope id.
--   - asset_id, canvas_uri: the local asset (the envelope object) and the
--     canonical canvas URI the annotation targets, as this instance names
--     it.
--   - asset_file_hash, asset_version_id: a non-public snapshot, taken under
--     the asset row lock with the geometry, of the backing original's hash
--     and the current version (#1596) the annotation was checked against;
--     a later replacement of the asset's media never stands in for them.
--     No foreign key on the version: it is history of what was annotated.
--   - published, published_seconds, published_nanos: the signed published
--     time, exactly (a timestamptz keeps only microseconds), so a replay is
--     recognised to the nanosecond.
--   - motivation, body_value, body_language: the annotation's motivation and
--     its text/plain body, as sent.
--   - selector_value, region_x, region_y, region_w, region_h: the xywh=
--     region in canvas pixels, checked against the asset's measured canvas;
--     all NULL for the whole canvas, all present otherwise (the CHECK is
--     false, never NULL, for anything in between). No time selector is
--     accepted.
--   - annotation: the aa:annotation member exactly as received.
--   - received_at: when this row was written.
--
-- Immutable: an UPDATE is refused; a row goes with its asset or its peer.
-- Nothing here is shown or sent; edits and withdrawal need lifecycle rules
-- first.
--
-- Additive: a new table, no existing row changes.

-- +goose Up
CREATE TABLE public.federation_asset_annotations (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    peer_id uuid NOT NULL,
    actor_uri text NOT NULL,
    activity_uri text NOT NULL,
    asset_id uuid NOT NULL,
    canvas_uri text NOT NULL,
    asset_file_hash text NOT NULL,
    asset_version_id uuid,
    published timestamp with time zone NOT NULL,
    published_seconds bigint NOT NULL,
    published_nanos integer NOT NULL,
    motivation text NOT NULL,
    body_value text NOT NULL,
    body_language text,
    selector_value text,
    region_x integer,
    region_y integer,
    region_w integer,
    region_h integer,
    annotation jsonb NOT NULL,
    received_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT federation_asset_annotations_pkey PRIMARY KEY (id),
    CONSTRAINT federation_asset_annotations_activity_key UNIQUE (peer_id, activity_uri),
    CONSTRAINT federation_asset_annotations_peer_id_fkey FOREIGN KEY (peer_id) REFERENCES public.federation_peers(id) ON DELETE CASCADE,
    CONSTRAINT federation_asset_annotations_asset_id_fkey FOREIGN KEY (asset_id) REFERENCES public.assets(id) ON DELETE CASCADE,
    CONSTRAINT federation_asset_annotations_motivation_check CHECK ((motivation = ANY (ARRAY['commenting'::text, 'highlighting'::text, 'describing'::text, 'tagging'::text]))),
    CONSTRAINT federation_asset_annotations_body_check CHECK (((body_value <> ''::text) AND (octet_length(body_value) <= 4096))),
    CONSTRAINT federation_asset_annotations_nanos_check CHECK (((published_nanos >= 0) AND (published_nanos < 1000000000))),
    CONSTRAINT federation_asset_annotations_region_check CHECK (COALESCE((((selector_value IS NULL) AND (region_x IS NULL) AND (region_y IS NULL) AND (region_w IS NULL) AND (region_h IS NULL)) OR ((selector_value IS NOT NULL) AND (region_x IS NOT NULL) AND (region_y IS NOT NULL) AND (region_w IS NOT NULL) AND (region_h IS NOT NULL) AND (selector_value ~ '^xywh='::text) AND (region_x >= 0) AND (region_y >= 0) AND (region_w > 0) AND (region_h > 0))), false)),
    CONSTRAINT federation_asset_annotations_file_hash_check CHECK ((asset_file_hash ~ '^[0-9a-f]{64}$'::text)),
    CONSTRAINT federation_asset_annotations_annotation_check CHECK ((jsonb_typeof(annotation) = 'object'::text))
);

CREATE INDEX federation_asset_annotations_asset_idx ON public.federation_asset_annotations USING btree (asset_id, received_at);

-- +goose StatementBegin
CREATE FUNCTION public.federation_asset_annotations_immutable() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    RAISE EXCEPTION 'remote annotation %: a received annotation is immutable (#1578)', OLD.id
        USING ERRCODE = 'integrity_constraint_violation';
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER federation_asset_annotations_immutable_trg BEFORE UPDATE ON public.federation_asset_annotations
    FOR EACH ROW EXECUTE FUNCTION public.federation_asset_annotations_immutable();

COMMENT ON TABLE public.federation_asset_annotations IS 'archival-1 (#1578, spec v1 §17.5): one immutable row per accepted aa:Annotation, a peer grantee''s W3C Web Annotation on the canonical IIIF canvas of a local asset: the bound peer, actor and envelope id, the asset and canvas, a non-public snapshot of the backing file hash and version annotated, the signed published time, the motivation and plain text body, the checked xywh region (or none for the whole canvas) and the member as received. Apart from local whiteboards, text annotations and comments; not shown or sent.';

-- +goose Down

-- Down refuses while an annotation is kept, rather than discard what peers
-- sent: once no row is left, it drops the table.
-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM public.federation_asset_annotations) THEN
        RAISE EXCEPTION '00137 down: received annotations are kept; Down would discard them (#1578)'
            USING ERRCODE = 'object_not_in_prerequisite_state';
    END IF;
END;
$$;
-- +goose StatementEnd

DROP TABLE IF EXISTS public.federation_asset_annotations;
DROP FUNCTION IF EXISTS public.federation_asset_annotations_immutable();
