-- SPDX-License-Identifier: AGPL-3.0-only
-- Copyright (C) 2026 Kenneth Blossom

-- 00108_federation_received_asset_geometry.sql
--
-- #1575 (ADR 0104): the receiver's own measurement of a received
-- original's pixel geometry, kept on its existing file row beside the
-- receiver's media type identification (00088). Nothing on the wire
-- carries dimensions (spec v1 §17.2.2), so a received version has none
-- until this instance measures the bytes it verified.
--
--   pixel_width, pixel_height  the image's size as displayed: the size
--                              its header declares, with width and
--                              height swapped for an EXIF orientation of
--                              5 to 8, the same definition the local
--                              preview pipeline records (asset/pixeldims)
--   geometry_by                the bounded name of the measurement
--
-- All three are set together or not at all. They are set only on an
-- original, only by the update that verifies it (pending to verified,
-- in the transaction that completes its record), and never change
-- afterwards: a withdrawal keeps them, as it keeps verified_at and the
-- identification. An original that could not be measured (an
-- unsupported format, an unreadable header, an orientation that could
-- not be established within the bounded probe) keeps them NULL; no
-- default size is ever stored. Rows written before this migration read
-- as not measured. Nothing is backfilled.
--
-- The dimension bound, 1 to 65535, is this table's own: the measurement
-- refuses anything outside it, and the check enforces the same range.
--
-- Down drops the columns and their check, and restores the 00104 update
-- check. Measurements are derived data; a rollback discards them.

-- +goose Up
ALTER TABLE public.federation_received_asset_files
    ADD COLUMN pixel_width integer,
    ADD COLUMN pixel_height integer,
    ADD COLUMN geometry_by text;

ALTER TABLE public.federation_received_asset_files ADD CONSTRAINT federation_received_asset_files_geometry_check CHECK (
    ((pixel_width IS NULL) = (pixel_height IS NULL)) AND ((pixel_width IS NULL) = (geometry_by IS NULL))
    AND (pixel_width IS NULL OR (role = 'original'::text AND state = ANY (ARRAY['verified'::text, 'withdrawn'::text])
         AND pixel_width >= 1 AND pixel_width <= 65535 AND pixel_height >= 1 AND pixel_height <= 65535
         AND octet_length(geometry_by) >= 1 AND octet_length(geometry_by) <= 128)));

COMMENT ON COLUMN public.federation_received_asset_files.pixel_width IS 'The receiver''s measurement of a verified original''s displayed width in pixels (#1575, ADR 0104): the header''s width, swapped with its height for an EXIF orientation of 5 to 8. Set with its verification, never changed; NULL when not measured.';
COMMENT ON COLUMN public.federation_received_asset_files.pixel_height IS 'The receiver''s measurement of a verified original''s displayed height in pixels (#1575, ADR 0104). Set with pixel_width, never changed; NULL when not measured.';
COMMENT ON COLUMN public.federation_received_asset_files.geometry_by IS 'The measurement that produced pixel_width and pixel_height (#1575).';

-- +goose StatementBegin
-- The file set is written with its record and changes only by an original
-- being verified while the record is pending (and, 00108, measured in the
-- same update), by an original or a verified access copy being withdrawn
-- with its record (keeping when it was verified, identified and
-- measured), or (00104) by an access copy of the asset's current complete
-- version recording a failure or being verified, once.
CREATE OR REPLACE FUNCTION public.federation_received_asset_files_update_check() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF NEW.received_asset_id <> OLD.received_asset_id OR NEW."position" <> OLD."position" OR NEW.role <> OLD.role
       OR NEW.object_hash <> OLD.object_hash OR NEW.size_bytes <> OLD.size_bytes OR NEW.checksums <> OLD.checksums
       OR NEW.declared_media_type <> OLD.declared_media_type
       OR NEW.declared_original_filename IS DISTINCT FROM OLD.declared_original_filename THEN
        RAISE EXCEPTION 'received asset file %/%: the file set is not rewritten (#1574)', OLD.received_asset_id, OLD."position"
            USING ERRCODE = 'integrity_constraint_violation';
    END IF;
    IF OLD.state = 'pending' AND NEW.state = 'verified' THEN
        IF NOT EXISTS (SELECT 1 FROM public.federation_received_assets WHERE id = OLD.received_asset_id AND state = 'pending') THEN
            RAISE EXCEPTION 'received asset file %/%: its record is not pending (#1574)', OLD.received_asset_id, OLD."position"
                USING ERRCODE = 'integrity_constraint_violation';
        END IF;
        RETURN NEW;
    END IF;
    IF OLD.state = ANY (ARRAY['pending'::text, 'verified'::text]) AND NEW.state = 'withdrawn'
       AND NEW.verified_at IS NOT DISTINCT FROM OLD.verified_at
       AND NEW.detected_media_type IS NOT DISTINCT FROM OLD.detected_media_type
       AND NEW.detected_by IS NOT DISTINCT FROM OLD.detected_by
       AND NEW.pixel_width IS NOT DISTINCT FROM OLD.pixel_width
       AND NEW.pixel_height IS NOT DISTINCT FROM OLD.pixel_height
       AND NEW.geometry_by IS NOT DISTINCT FROM OLD.geometry_by THEN
        IF NOT EXISTS (SELECT 1 FROM public.federation_received_assets WHERE id = OLD.received_asset_id AND state = 'withdrawn') THEN
            RAISE EXCEPTION 'received asset file %/%: its record is not withdrawn (#1575)', OLD.received_asset_id, OLD."position"
                USING ERRCODE = 'integrity_constraint_violation';
        END IF;
        RETURN NEW;
    END IF;
    IF OLD.role = 'access' AND OLD.state = 'not_transferred'
       AND NEW.detected_media_type IS NULL AND NEW.detected_by IS NULL
       AND NEW.pixel_width IS NULL AND NEW.pixel_height IS NULL AND NEW.geometry_by IS NULL
       AND ((NEW.state = 'not_transferred' AND NEW.access_failure_reason IS NOT NULL AND NEW.verified_at IS NULL)
            OR (NEW.state = 'verified' AND NEW.access_failure_reason IS NULL AND NEW.verified_at IS NOT NULL)) THEN
        IF NOT EXISTS (SELECT 1 FROM public.federation_received_assets WHERE id = OLD.received_asset_id AND state = 'complete') THEN
            RAISE EXCEPTION 'received asset file %/%: an access copy is recorded only for the current complete version (#1597)', OLD.received_asset_id, OLD."position"
                USING ERRCODE = 'integrity_constraint_violation';
        END IF;
        RETURN NEW;
    END IF;
    RAISE EXCEPTION 'received asset file %/%: only a pending original is updated, to verified, an original or verified access copy withdrawn with its record, or an unverified access copy of the current version recorded (#1574, #1575, #1597)', OLD.received_asset_id, OLD."position"
        USING ERRCODE = 'integrity_constraint_violation';
END;
$$;
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
-- The 00104 update check, unchanged.
CREATE OR REPLACE FUNCTION public.federation_received_asset_files_update_check() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF NEW.received_asset_id <> OLD.received_asset_id OR NEW."position" <> OLD."position" OR NEW.role <> OLD.role
       OR NEW.object_hash <> OLD.object_hash OR NEW.size_bytes <> OLD.size_bytes OR NEW.checksums <> OLD.checksums
       OR NEW.declared_media_type <> OLD.declared_media_type
       OR NEW.declared_original_filename IS DISTINCT FROM OLD.declared_original_filename THEN
        RAISE EXCEPTION 'received asset file %/%: the file set is not rewritten (#1574)', OLD.received_asset_id, OLD."position"
            USING ERRCODE = 'integrity_constraint_violation';
    END IF;
    IF OLD.state = 'pending' AND NEW.state = 'verified' THEN
        IF NOT EXISTS (SELECT 1 FROM public.federation_received_assets WHERE id = OLD.received_asset_id AND state = 'pending') THEN
            RAISE EXCEPTION 'received asset file %/%: its record is not pending (#1574)', OLD.received_asset_id, OLD."position"
                USING ERRCODE = 'integrity_constraint_violation';
        END IF;
        RETURN NEW;
    END IF;
    IF OLD.state = ANY (ARRAY['pending'::text, 'verified'::text]) AND NEW.state = 'withdrawn'
       AND NEW.verified_at IS NOT DISTINCT FROM OLD.verified_at
       AND NEW.detected_media_type IS NOT DISTINCT FROM OLD.detected_media_type
       AND NEW.detected_by IS NOT DISTINCT FROM OLD.detected_by THEN
        IF NOT EXISTS (SELECT 1 FROM public.federation_received_assets WHERE id = OLD.received_asset_id AND state = 'withdrawn') THEN
            RAISE EXCEPTION 'received asset file %/%: its record is not withdrawn (#1575)', OLD.received_asset_id, OLD."position"
                USING ERRCODE = 'integrity_constraint_violation';
        END IF;
        RETURN NEW;
    END IF;
    IF OLD.role = 'access' AND OLD.state = 'not_transferred'
       AND NEW.detected_media_type IS NULL AND NEW.detected_by IS NULL
       AND ((NEW.state = 'not_transferred' AND NEW.access_failure_reason IS NOT NULL AND NEW.verified_at IS NULL)
            OR (NEW.state = 'verified' AND NEW.access_failure_reason IS NULL AND NEW.verified_at IS NOT NULL)) THEN
        IF NOT EXISTS (SELECT 1 FROM public.federation_received_assets WHERE id = OLD.received_asset_id AND state = 'complete') THEN
            RAISE EXCEPTION 'received asset file %/%: an access copy is recorded only for the current complete version (#1597)', OLD.received_asset_id, OLD."position"
                USING ERRCODE = 'integrity_constraint_violation';
        END IF;
        RETURN NEW;
    END IF;
    RAISE EXCEPTION 'received asset file %/%: only a pending original is updated, to verified, an original or verified access copy withdrawn with its record, or an unverified access copy of the current version recorded (#1574, #1575, #1597)', OLD.received_asset_id, OLD."position"
        USING ERRCODE = 'integrity_constraint_violation';
END;
$$;
-- +goose StatementEnd

ALTER TABLE public.federation_received_asset_files DROP CONSTRAINT IF EXISTS federation_received_asset_files_geometry_check;
ALTER TABLE public.federation_received_asset_files
    DROP COLUMN IF EXISTS geometry_by,
    DROP COLUMN IF EXISTS pixel_height,
    DROP COLUMN IF EXISTS pixel_width;
