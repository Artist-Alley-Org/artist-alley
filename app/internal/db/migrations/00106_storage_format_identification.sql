-- SPDX-License-Identifier: AGPL-3.0-only
-- Copyright (C) 2026 Kenneth Blossom

-- 00106_storage_format_identification.sql
--
-- #1594 (persistence): this instance's own format identifications of
-- the local original files it stores, and a preservation event for each
-- verified one.
--
-- storage_format_identifications: append-only history, one row per
-- identification attempt of one stored ORIGINAL object (internal
-- formatid.Runner results). The declared media type is not here and is
-- not touched: storage_objects.content_type and the immutable
-- asset_versions / asset_version_files media types (migration 00084)
-- stay the client's claim. A row records:
--   object_hash / observed_generation
--                    the catalog identity: the verified original and the
--                    generation of its 'original' row, read FOR SHARE when
--                    the row is written (guard trigger below). Always set.
--   observed_sha256 / observed_size_bytes
--                    the input evidence: the digest and size of the
--                    COMPLETE bytes the identifier was given, both or
--                    neither. An original is addressed by its own SHA-256,
--                    so a present digest must BE the object hash and a
--                    present size the verified size. Both are NULL when
--                    no complete read happened (an attempt that failed
--                    before or during the read: too_large, a read error,
--                    a timeout); they are never filled from the catalog
--                    or from partial bytes. Every conclusive outcome,
--                    empty input included, has complete evidence.
--   tool / tool_version / fingerprint / signature_sha256
--                    the identifier: fingerprint is the semantic key
--                    (formatid.ExpectedFingerprint, the manifest's
--                    SHA-256); signature_sha256 is the packaged
--                    signature file's digest, recorded separately as
--                    packaging evidence and never a key.
--   outcome / reason a closed vocabulary (formatid), each reason bound to
--                    its outcome.
--   puid, format_name, format_version, mime, basis
--                    only for identified: exactly one PRONOM format by
--                    byte signature.
--   candidate_puids  the distinct candidates of an ambiguous or weak
--                    result, never a claim; empty otherwise.
--
-- Eligibility, enforced by the guard trigger at write time: the object's
-- 'original' storage_variants row is verified with its own address as
-- digest and this generation (migration 00082), its recorded size and
-- the storage_objects row's size equal the observed size when one is
-- present, and a LOCAL asset (origin_server_id IS NULL) has the object
-- as its file or as a version's original. A derived variant, a legacy
-- unverified original and an object only received from a peer are not
-- eligible. A peer's identification claim is never written here.
--
-- History and idempotency: one TERMINAL result per (object,
-- fingerprint), whatever its outcome, failed included: the first one
-- written stays, and a retry, a duplicate delivery or a competing
-- attempt writes nothing (ON CONFLICT DO NOTHING on the unique key) and
-- reads the stored one. A worker retries transient infrastructure
-- failures before it writes a terminal result; a helper timeout is
-- terminal. A new fingerprint appends a new row; older rows are never
-- changed. No UPDATE; DELETE only as the object goes.
--
-- asset_preservation_events (migration 00083) widens to a second event
-- type, format-identification, written only for an identified row, in
-- the same transaction, one per local asset that has the object as an
-- original (so several versions of one asset sharing the bytes give one
-- event). Every fixity-check constraint now applies to fixity-check rows
-- only, and format-identification rows have their own: success /
-- unique_byte_match, the identification row, its PUID, the original's
-- digest, size and generation, fixity_status verified (the original was
-- verified when it was identified), no sweep run. A trigger binds each
-- one to its identification row and its asset at insert time.
--
-- No backfill: nothing is identified by this migration.
--
-- Down (development only): deletes every format-identification event and
-- every identification row, then restores the fixity-only constraints of
-- 00083. Fixity-check events are kept unchanged.

-- +goose Up

-- +goose StatementBegin
CREATE FUNCTION public.storage_format_identification_puids_valid(p text[]) RETURNS boolean
    LANGUAGE sql IMMUTABLE
    AS $$
    SELECT coalesce(bool_and(x ~ '^(x-)?fmt/[0-9]{1,6}$'), true) AND cardinality(p) <= 32
           AND cardinality(p) = (SELECT count(DISTINCT x) FROM unnest(p) AS x)
      FROM unnest(p) AS x;
$$;
-- +goose StatementEnd

CREATE TABLE public.storage_format_identifications (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    object_hash text NOT NULL,
    observed_sha256 text,
    observed_size_bytes bigint,
    observed_generation bigint NOT NULL,
    tool text NOT NULL,
    tool_version text NOT NULL,
    fingerprint text NOT NULL,
    signature_sha256 text NOT NULL,
    outcome text NOT NULL,
    reason text NOT NULL,
    puid text,
    format_name text,
    format_version text,
    mime text,
    basis text,
    candidate_puids text[] DEFAULT '{}'::text[] NOT NULL,
    observed_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT storage_format_identifications_pkey PRIMARY KEY (id),
    CONSTRAINT storage_format_identifications_object_fkey FOREIGN KEY (object_hash) REFERENCES public.storage_objects(hash) ON DELETE CASCADE,
    -- Complete evidence is a digest and a size together, and the digest is
    -- the object's own (an original's digest is its address); a
    -- conclusive outcome has it.
    CONSTRAINT storage_format_identifications_observed_check
        CHECK (object_hash ~ '^[0-9a-f]{64}$'::text AND observed_generation >= 1
               AND (observed_sha256 IS NULL) = (observed_size_bytes IS NULL)
               AND (observed_sha256 IS NULL OR (observed_sha256 = object_hash AND observed_size_bytes >= 0))
               AND (outcome = 'failed'::text OR observed_sha256 IS NOT NULL)),
    CONSTRAINT storage_format_identifications_identifier_check
        CHECK (length(tool) >= 1 AND length(tool) <= 64 AND length(tool_version) >= 1 AND length(tool_version) <= 64
               AND fingerprint ~ '^formatid-v1:[0-9a-f]{64}$'::text AND signature_sha256 ~ '^[0-9a-f]{64}$'::text),
    -- Each reason is bound to its outcome, and only identified names a PUID.
    -- Every comparison on a nullable column is guarded by IS NOT NULL: a
    -- CHECK that evaluates to NULL passes.
    CONSTRAINT storage_format_identifications_outcome_check
        CHECK (CASE outcome
                   WHEN 'identified' THEN reason = 'unique_byte_match'::text
                        AND puid IS NOT NULL AND puid ~ '^(x-)?fmt/[0-9]{1,6}$'::text
                        AND basis IS NOT NULL AND basis LIKE 'byte match%'
                        AND cardinality(candidate_puids) = 0
                   WHEN 'ambiguous' THEN reason = 'multiple_matches'::text AND puid IS NULL
                        AND cardinality(candidate_puids) >= 2
                   WHEN 'unknown' THEN puid IS NULL AND CASE reason
                        WHEN 'weak_match' THEN cardinality(candidate_puids) >= 1
                        WHEN 'no_match' THEN cardinality(candidate_puids) = 0
                        WHEN 'empty_input' THEN cardinality(candidate_puids) = 0
                             AND observed_size_bytes IS NOT NULL AND observed_size_bytes = 0
                        ELSE false END
                   WHEN 'failed' THEN puid IS NULL AND cardinality(candidate_puids) = 0
                        AND reason = ANY (ARRAY['too_large'::text, 'timeout'::text, 'canceled'::text, 'resource_limit'::text,
                            'detector_error'::text, 'tool_error'::text, 'protocol_error'::text, 'output_overflow'::text,
                            'input_error'::text, 'helper_unavailable'::text, 'unsupported_platform'::text])
                   ELSE false
               END),
    CONSTRAINT storage_format_identifications_format_check
        CHECK ((outcome = 'identified'::text AND format_name IS NOT NULL AND length(format_name) <= 512
                AND coalesce(length(format_version), 0) <= 512 AND coalesce(length(mime), 0) <= 512 AND length(basis) <= 512)
               OR (outcome <> 'identified'::text AND format_name IS NULL AND format_version IS NULL AND mime IS NULL AND basis IS NULL)),
    CONSTRAINT storage_format_identifications_candidates_check
        CHECK (public.storage_format_identification_puids_valid(candidate_puids))
);

-- One terminal result per object and identifier, any outcome; the first stays.
CREATE UNIQUE INDEX storage_format_identifications_result_key
    ON public.storage_format_identifications USING btree (object_hash, fingerprint);
CREATE INDEX storage_format_identifications_object_idx
    ON public.storage_format_identifications USING btree (object_hash, observed_at DESC);

COMMENT ON TABLE public.storage_format_identifications IS 'This instance''s format identifications of its local stored originals (#1594): append-only; one terminal result per (object, fingerprint), the first written; observed digest and size only from a complete read. The declared media type is elsewhere and unchanged.';

-- +goose StatementBegin
-- Eligibility at write time, and append-only afterwards.
CREATE FUNCTION public.storage_format_identifications_guard() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF TG_OP = 'INSERT' THEN
        PERFORM 1
           FROM public.storage_variants sv
           JOIN public.storage_objects so ON so.hash = sv.object_hash
          WHERE sv.object_hash = NEW.object_hash AND sv.variant_key = 'original'
            AND sv.fixity_status = 'verified' AND sv.content_sha256 = NEW.object_hash
            AND sv.generation = NEW.observed_generation
            AND (NEW.observed_size_bytes IS NULL
                 OR (sv.content_size_bytes = NEW.observed_size_bytes AND so.size_bytes = NEW.observed_size_bytes))
            FOR SHARE OF sv, so;
        IF NOT FOUND THEN
            RAISE EXCEPTION 'storage_format_identifications: % is not a verified original with that generation and observed size (#1594)', NEW.object_hash
                USING ERRCODE = 'integrity_constraint_violation';
        END IF;
        IF NOT EXISTS (SELECT 1 FROM public.assets a
                        WHERE a.origin_server_id IS NULL
                          AND (a.file_hash = NEW.object_hash
                               OR EXISTS (SELECT 1 FROM public.asset_versions v
                                           WHERE v.asset_id = a.id AND v.original_hash = NEW.object_hash))) THEN
            RAISE EXCEPTION 'storage_format_identifications: % is not the original of a local asset (#1594)', NEW.object_hash
                USING ERRCODE = 'integrity_constraint_violation';
        END IF;
        RETURN NEW;
    END IF;
    IF TG_OP = 'UPDATE' THEN
        RAISE EXCEPTION 'storage_format_identifications is append-only (#1594)'
            USING ERRCODE = 'integrity_constraint_violation';
    END IF;
    -- A DELETE only as its object goes (the cascade runs after the
    -- object row is gone).
    IF EXISTS (SELECT 1 FROM public.storage_objects WHERE hash = OLD.object_hash) THEN
        RAISE EXCEPTION 'storage_format_identifications is append-only (#1594)'
            USING ERRCODE = 'integrity_constraint_violation';
    END IF;
    RETURN OLD;
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER storage_format_identifications_guard_trg
    BEFORE INSERT OR UPDATE OR DELETE ON public.storage_format_identifications
    FOR EACH ROW EXECUTE FUNCTION public.storage_format_identifications_guard();

-- The events table gains the second event type.
ALTER TABLE public.asset_preservation_events
    ADD COLUMN format_identification_id uuid,
    ADD COLUMN puid text,
    ADD CONSTRAINT asset_preservation_events_format_identification_fkey
        FOREIGN KEY (format_identification_id) REFERENCES public.storage_format_identifications(id),
    DROP CONSTRAINT asset_preservation_events_event_type_check,
    ADD CONSTRAINT asset_preservation_events_event_type_check
        CHECK (event_type = ANY (ARRAY['fixity-check'::text, 'format-identification'::text])),
    -- 00083's reason binding, now for fixity-check rows only.
    DROP CONSTRAINT asset_preservation_events_outcome_check,
    ADD CONSTRAINT asset_preservation_events_outcome_check
        CHECK (event_type <> 'fixity-check'::text OR CASE outcome_reason
                   WHEN 'digest_match' THEN outcome = 'success'::text AND recorded_sha256 IS NOT NULL
                        AND observed_sha256 IS NOT NULL AND observed_sha256 = recorded_sha256
                        AND fixity_status = 'verified'::text
                   WHEN 'no_recorded_digest' THEN outcome = 'warning'::text AND recorded_sha256 IS NULL
                        AND observed_sha256 IS NOT NULL AND fixity_status = 'unverifiable'::text
                   WHEN 'checksum_mismatch' THEN outcome = 'failure'::text AND observed_sha256 IS NOT NULL
                        AND ((variant_key = 'original'::text AND observed_sha256 <> object_hash)
                             OR (recorded_sha256 IS NOT NULL AND observed_sha256 <> recorded_sha256))
                   WHEN 'size_mismatch' THEN outcome = 'failure'::text AND observed_sha256 IS NOT NULL
                   WHEN 'missing_object' THEN outcome = 'failure'::text AND observed_sha256 IS NULL AND fixity_status = 'missing'::text
                   WHEN 'read_error' THEN outcome = 'failure'::text AND observed_sha256 IS NULL
                   ELSE false
               END),
    -- Each type's own columns.
    ADD CONSTRAINT asset_preservation_events_kind_check
        CHECK ((event_type = 'fixity-check'::text AND format_identification_id IS NULL AND puid IS NULL)
               OR (event_type = 'format-identification'::text AND format_identification_id IS NOT NULL
                   AND puid IS NOT NULL AND puid ~ '^(x-)?fmt/[0-9]{1,6}$'::text AND outcome = 'success'::text
                   AND outcome_reason = 'unique_byte_match'::text AND variant_key = 'original'::text
                   AND algorithm IS NOT NULL AND algorithm = 'sha256'::text
                   AND observed_sha256 IS NOT NULL AND observed_sha256 = object_hash AND recorded_sha256 IS NULL
                   AND fixity_status = 'verified'::text AND sweep_run_id IS NULL AND sweep_run_ref IS NULL));

-- One format-identification event per asset per identification.
CREATE UNIQUE INDEX asset_preservation_events_format_identification_key
    ON public.asset_preservation_events USING btree (asset_id, format_identification_id)
    WHERE (event_type = 'format-identification'::text);

-- +goose StatementBegin
-- A format-identification event is the identified row's, for a local
-- asset that has the object as an original.
CREATE FUNCTION public.asset_preservation_events_format_identification_check() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    -- A row without its identification or PUID is left to
    -- asset_preservation_events_kind_check, which refuses it as the check
    -- violation every malformed event is.
    IF NEW.event_type <> 'format-identification' OR NEW.format_identification_id IS NULL OR NEW.puid IS NULL THEN
        RETURN NEW;
    END IF;
    IF NOT EXISTS (SELECT 1 FROM public.storage_format_identifications fi
                    WHERE fi.id = NEW.format_identification_id AND fi.outcome = 'identified'
                      AND fi.object_hash = NEW.object_hash AND fi.puid = NEW.puid
                      AND fi.observed_size_bytes = NEW.observed_size_bytes
                      AND fi.observed_generation = NEW.observed_generation
                      AND fi.observed_at = NEW.occurred_at
                      AND fi.tool = NEW.agent_name AND fi.tool_version IS NOT DISTINCT FROM NEW.agent_version) THEN
        RAISE EXCEPTION 'asset_preservation_events: format-identification event does not match identification % (#1594)', NEW.format_identification_id
            USING ERRCODE = 'integrity_constraint_violation';
    END IF;
    IF NOT EXISTS (SELECT 1 FROM public.assets a
                    WHERE a.id = NEW.asset_id AND a.origin_server_id IS NULL
                      AND (a.file_hash = NEW.object_hash
                           OR EXISTS (SELECT 1 FROM public.asset_versions v
                                       WHERE v.asset_id = a.id AND v.original_hash = NEW.object_hash))) THEN
        RAISE EXCEPTION 'asset_preservation_events: asset % has no local original % (#1594)', NEW.asset_id, NEW.object_hash
            USING ERRCODE = 'integrity_constraint_violation';
    END IF;
    RETURN NEW;
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER asset_preservation_events_format_identification_trg
    BEFORE INSERT ON public.asset_preservation_events
    FOR EACH ROW EXECUTE FUNCTION public.asset_preservation_events_format_identification_check();

COMMENT ON TABLE public.asset_preservation_events IS 'An asset''s preservation history (#1598, ADR 0101, spec v1 §17.4): append-only PREMIS-style events, one per asset per observation. Local fixity-check events, and local format-identification events for a verified identification of the asset''s original (#1594), each type with its own constraints. object_hash/variant_key are the only file reference: no storage path or free text. sweep_run_id is an immutable snapshot that outlives the run row; sweep_run_ref is the live FK.';

-- +goose Down

-- Every format-identification event goes first (the append-only trigger
-- is paused for exactly this delete), so the restored fixity-only
-- constraints never meet one.
ALTER TABLE public.asset_preservation_events DISABLE TRIGGER asset_preservation_events_append_only_trg;
DELETE FROM public.asset_preservation_events WHERE event_type = 'format-identification';
ALTER TABLE public.asset_preservation_events ENABLE TRIGGER asset_preservation_events_append_only_trg;

DROP TRIGGER IF EXISTS asset_preservation_events_format_identification_trg ON public.asset_preservation_events;
DROP FUNCTION IF EXISTS public.asset_preservation_events_format_identification_check();
DROP INDEX IF EXISTS public.asset_preservation_events_format_identification_key;
ALTER TABLE public.asset_preservation_events
    DROP CONSTRAINT asset_preservation_events_kind_check,
    DROP CONSTRAINT asset_preservation_events_outcome_check,
    ADD CONSTRAINT asset_preservation_events_outcome_check
        CHECK (CASE outcome_reason
                   WHEN 'digest_match' THEN outcome = 'success'::text AND recorded_sha256 IS NOT NULL
                        AND observed_sha256 IS NOT NULL AND observed_sha256 = recorded_sha256
                        AND fixity_status = 'verified'::text
                   WHEN 'no_recorded_digest' THEN outcome = 'warning'::text AND recorded_sha256 IS NULL
                        AND observed_sha256 IS NOT NULL AND fixity_status = 'unverifiable'::text
                   WHEN 'checksum_mismatch' THEN outcome = 'failure'::text AND observed_sha256 IS NOT NULL
                        AND ((variant_key = 'original'::text AND observed_sha256 <> object_hash)
                             OR (recorded_sha256 IS NOT NULL AND observed_sha256 <> recorded_sha256))
                   WHEN 'size_mismatch' THEN outcome = 'failure'::text AND observed_sha256 IS NOT NULL
                   WHEN 'missing_object' THEN outcome = 'failure'::text AND observed_sha256 IS NULL AND fixity_status = 'missing'::text
                   WHEN 'read_error' THEN outcome = 'failure'::text AND observed_sha256 IS NULL
                   ELSE false
               END),
    DROP CONSTRAINT asset_preservation_events_event_type_check,
    ADD CONSTRAINT asset_preservation_events_event_type_check CHECK (event_type = 'fixity-check'::text),
    DROP CONSTRAINT asset_preservation_events_format_identification_fkey,
    DROP COLUMN puid,
    DROP COLUMN format_identification_id;

COMMENT ON TABLE public.asset_preservation_events IS 'An asset''s preservation history (#1598, ADR 0101, spec v1 §17.4): append-only PREMIS-style events, one per asset per observation. Only local fixity-check events today. object_hash/variant_key are the only file reference: no storage path or free text. sweep_run_id is an immutable snapshot that outlives the run row; sweep_run_ref is the live FK.';

-- The history goes with its table; its rows are development data only.
DROP TABLE IF EXISTS public.storage_format_identifications;
DROP FUNCTION IF EXISTS public.storage_format_identifications_guard();
DROP FUNCTION IF EXISTS public.storage_format_identification_puids_valid(text[]);
