-- SPDX-License-Identifier: AGPL-3.0-only
-- Copyright (C) 2026 Kenneth Blossom

-- 00109_federation_received_asset_display_validation.sql
--
-- #1575 (ADR 0104): the receiver's display validation of a received
-- original, kept on its existing file row beside its identification
-- (00088) and its measured geometry (00108).
--
--   display_validated_by  the bounded name of the validation that decoded
--                         the whole verified original, on this instance,
--                         to exactly its measured size; NULL when it was
--                         not validated
--
-- It is distinct from fixity (the bytes are the ones listed) and from the
-- header measurement (the size the header declares): only it says the
-- image decodes to its canvas size. The first scope is a JPEG this
-- instance identified (detected_media_type image/jpeg) and measured; the
-- check below enforces that a value is set only on such an original. Its
-- type test is IS NOT DISTINCT FROM, so an original with no
-- identification is refused rather than passed as UNKNOWN. Like
-- the geometry, it is set only by the update that verifies the original
-- (pending to verified, in the transaction that completes its record),
-- and never changes afterwards: a withdrawal keeps it, and an access copy
-- never has one. NULL means "not validated", never "invalid", and leaves
-- everything else about the original as it is. Rows written before this
-- migration read as not validated. Nothing is backfilled.
--
-- Down drops the column and its check, and restores the 00108 update
-- check. The validation is derived data; a rollback discards it.

-- +goose Up
ALTER TABLE public.federation_received_asset_files
    ADD COLUMN display_validated_by text;

ALTER TABLE public.federation_received_asset_files ADD CONSTRAINT federation_received_asset_files_display_check CHECK (
    display_validated_by IS NULL OR (role = 'original'::text AND state = ANY (ARRAY['verified'::text, 'withdrawn'::text])
         AND detected_media_type IS NOT DISTINCT FROM 'image/jpeg'::text AND pixel_width IS NOT NULL
         AND octet_length(display_validated_by) >= 1 AND octet_length(display_validated_by) <= 128));

COMMENT ON COLUMN public.federation_received_asset_files.display_validated_by IS 'The receiver''s display validation of a verified original (#1575, ADR 0104): the validation that decoded the whole image, here, to exactly pixel_width by pixel_height. Set with its verification, never changed; NULL when not validated, which says nothing else about the original.';

-- +goose StatementBegin
-- The file set is written with its record and changes only by an original
-- being verified while the record is pending (and, 00108, measured, and,
-- 00109, display-validated, in the same update), by an original or a
-- verified access copy being withdrawn with its record (keeping when it
-- was verified, identified, measured and display-validated), or (00104)
-- by an access copy of the asset's current complete version recording a
-- failure or being verified, once.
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
       AND NEW.geometry_by IS NOT DISTINCT FROM OLD.geometry_by
       AND NEW.display_validated_by IS NOT DISTINCT FROM OLD.display_validated_by THEN
        IF NOT EXISTS (SELECT 1 FROM public.federation_received_assets WHERE id = OLD.received_asset_id AND state = 'withdrawn') THEN
            RAISE EXCEPTION 'received asset file %/%: its record is not withdrawn (#1575)', OLD.received_asset_id, OLD."position"
                USING ERRCODE = 'integrity_constraint_violation';
        END IF;
        RETURN NEW;
    END IF;
    IF OLD.role = 'access' AND OLD.state = 'not_transferred'
       AND NEW.detected_media_type IS NULL AND NEW.detected_by IS NULL
       AND NEW.pixel_width IS NULL AND NEW.pixel_height IS NULL AND NEW.geometry_by IS NULL
       AND NEW.display_validated_by IS NULL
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
-- The 00108 update check, unchanged.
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

ALTER TABLE public.federation_received_asset_files DROP CONSTRAINT federation_received_asset_files_display_check;
ALTER TABLE public.federation_received_asset_files DROP COLUMN display_validated_by;
