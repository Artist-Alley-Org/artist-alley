-- SPDX-License-Identifier: AGPL-3.0-only
-- Copyright (C) 2026 Kenneth Blossom

-- 00138_federation_asset_annotation_changes.sql
--
-- #1578 (spec v1 §17.5 aa:annotationChange, ADR 0053 amendment 2026-12-16):
-- the lifecycle of a peer grantee's canvas annotation, received as an
-- aa:Annotation carrying aa:annotationChange under archival-1 and applied
-- by annotations.Service (lifecycle.go). The create (00137) stays
-- immutable; this is the append-only ledger of what its author changed.
--
-- federation_asset_annotation_changes: one row per accepted revision or
-- withdrawal, or a withdrawal that arrived before its create (a marker).
--
--   - peer_id, actor_uri, create_activity_uri: the annotation's identity,
--     the bound peer, the verified original author and the id of the
--     create activity. Nothing else names an annotation: a row applies to
--     a create only when all three, the asset, the canvas and the media
--     binding are equal.
--   - activity_uri: the change activity's own envelope id; one row per
--     peer and id.
--   - revision, operation: the author's sequence number (2 to 2^53-1, the
--     create being 1) and revise or withdraw; one row per identity, media
--     version and revision. A sequence is per exact binding: an early
--     withdrawal on other media never takes or outranks the revisions of the
--     actual create. That UNIQUE constraint's index also serves the
--     lifecycle's reads by identity and binding (the highest revision, the
--     withdrawn check).
--   - asset_id, canvas_uri, asset_file_hash, asset_version_id: the local
--     asset, its canonical canvas and the media binding the change names,
--     which is the original create's (for a revision, also the asset's
--     current media when it was accepted). No foreign key on the version:
--     it is history.
--   - published, published_seconds, published_nanos: the signed published
--     time, exactly.
--   - motivation, body_value, body_language, selector_value, region_*,
--     annotation: a revision's whole new annotation, as checked; all NULL
--     for a withdrawal, which carries no body.
--   - received_at: when this row was written.
--
-- Append-only: an UPDATE is refused, and nothing here deletes a row (a
-- row goes only with its asset or its peer). A view shows the latest
-- accepted revision of a create, or nothing once a withdrawal of it is
-- kept.
--
-- Additive: a new table, no existing row changes.

-- +goose Up
CREATE TABLE public.federation_asset_annotation_changes (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    peer_id uuid NOT NULL,
    actor_uri text NOT NULL,
    create_activity_uri text NOT NULL,
    activity_uri text NOT NULL,
    revision bigint NOT NULL,
    operation text NOT NULL,
    asset_id uuid NOT NULL,
    canvas_uri text NOT NULL,
    asset_file_hash text NOT NULL,
    asset_version_id uuid NOT NULL,
    published timestamp with time zone NOT NULL,
    published_seconds bigint NOT NULL,
    published_nanos integer NOT NULL,
    motivation text,
    body_value text,
    body_language text,
    selector_value text,
    region_x integer,
    region_y integer,
    region_w integer,
    region_h integer,
    annotation jsonb,
    received_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT federation_asset_annotation_changes_pkey PRIMARY KEY (id),
    CONSTRAINT federation_asset_annotation_changes_activity_key UNIQUE (peer_id, activity_uri),
    CONSTRAINT federation_asset_annotation_changes_revision_key UNIQUE (peer_id, actor_uri, create_activity_uri, asset_version_id, revision),
    CONSTRAINT federation_asset_annotation_changes_peer_id_fkey FOREIGN KEY (peer_id) REFERENCES public.federation_peers(id) ON DELETE CASCADE,
    CONSTRAINT federation_asset_annotation_changes_asset_id_fkey FOREIGN KEY (asset_id) REFERENCES public.assets(id) ON DELETE CASCADE,
    CONSTRAINT federation_asset_annotation_changes_revision_check CHECK (((revision >= 2) AND (revision <= '9007199254740991'::bigint))),
    CONSTRAINT federation_asset_annotation_changes_operation_check CHECK ((operation = ANY (ARRAY['revise'::text, 'withdraw'::text]))),
    CONSTRAINT federation_asset_annotation_changes_create_check CHECK (((create_activity_uri <> activity_uri) AND (create_activity_uri ~ '^https://'::text))),
    CONSTRAINT federation_asset_annotation_changes_file_hash_check CHECK ((asset_file_hash ~ '^[0-9a-f]{64}$'::text)),
    CONSTRAINT federation_asset_annotation_changes_nanos_check CHECK (((published_nanos >= 0) AND (published_nanos < 1000000000))),
    CONSTRAINT federation_asset_annotation_changes_body_check CHECK (COALESCE(
        CASE operation
            WHEN 'withdraw'::text THEN ((motivation IS NULL) AND (body_value IS NULL) AND (body_language IS NULL) AND (selector_value IS NULL) AND (region_x IS NULL) AND (region_y IS NULL) AND (region_w IS NULL) AND (region_h IS NULL) AND (annotation IS NULL))
            ELSE ((motivation = ANY (ARRAY['commenting'::text, 'highlighting'::text, 'describing'::text, 'tagging'::text])) AND (body_value <> ''::text) AND (octet_length(body_value) <= 4096) AND (jsonb_typeof(annotation) = 'object'::text)
                AND (((selector_value IS NULL) AND (region_x IS NULL) AND (region_y IS NULL) AND (region_w IS NULL) AND (region_h IS NULL)) OR ((selector_value IS NOT NULL) AND (selector_value ~ '^xywh='::text) AND (region_x >= 0) AND (region_y >= 0) AND (region_w > 0) AND (region_h > 0))))
        END, false))
);

-- +goose StatementBegin
CREATE FUNCTION public.federation_asset_annotation_changes_append_only() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    RAISE EXCEPTION 'remote annotation change %: the lifecycle ledger is append-only (#1578)', OLD.id
        USING ERRCODE = 'integrity_constraint_violation';
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER federation_asset_annotation_changes_append_only_trg BEFORE UPDATE ON public.federation_asset_annotation_changes
    FOR EACH ROW EXECUTE FUNCTION public.federation_asset_annotation_changes_append_only();

COMMENT ON TABLE public.federation_asset_annotation_changes IS 'archival-1 (#1578, spec v1 §17.5 aa:annotationChange): the append-only lifecycle ledger of received canvas annotations. One row per accepted revision or withdrawal (or a withdrawal received before its create), named by the bound peer, the verified original author and the create activity id, with the asset, canvas and media binding of that create, the signed published time and, for a revision, the whole new annotation as checked. The create stays immutable; a view shows the latest accepted revision, or nothing once withdrawn.';

-- +goose Down

-- Down refuses while a change is kept, rather than discard what peers
-- sent: once no row is left, it drops the table.
-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM public.federation_asset_annotation_changes) THEN
        RAISE EXCEPTION '00138 down: received annotation changes are kept; Down would discard them (#1578)'
            USING ERRCODE = 'object_not_in_prerequisite_state';
    END IF;
END;
$$;
-- +goose StatementEnd

DROP TABLE IF EXISTS public.federation_asset_annotation_changes;
DROP FUNCTION IF EXISTS public.federation_asset_annotation_changes_append_only();
