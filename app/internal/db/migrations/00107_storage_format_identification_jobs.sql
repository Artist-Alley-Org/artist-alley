-- SPDX-License-Identifier: AGPL-3.0-only
-- Copyright (C) 2026 Kenneth Blossom

-- 00107_storage_format_identification_jobs.sql
--
-- #1594 (worker): ask for a format identification of a stored original
-- when it becomes eligible: a verified original that a LOCAL asset has
-- as a version's original (migration 00106's eligibility). The request is
-- made in the transaction that makes the object eligible, so a rollback
-- leaves no request and a crash after commit loses none. Both orders are
-- covered:
--
--   - storage_variants, the 'original' row becoming verified (an upload,
--     an explicit recheck of a legacy original): asks if a local asset
--     already has it. A re-verification that changes nothing (a fixity
--     sweep: same status, digest and generation) asks nothing and takes
--     no lock.
--   - asset_versions, a new version: asks if its original is already
--     verified. Only local assets have versions (migration 00084); the
--     asset is checked anyway. A new asset taking bytes already
--     identified asks too: the job then only adds that asset's event.
--
-- Concurrent transitions. Each trigger reads the other side, and under
-- READ COMMITTED an uncommitted change is invisible: a version inserted
-- while the original is being verified would see "not verified", and the
-- verification would see "no local version", and neither would ask. So
-- both triggers first take one transaction-scoped advisory lock per
-- object ('storage-format-identify:' || hash), held to commit, and only
-- then read the other side. Whichever transaction takes it second waits
-- for the first to finish, and its next statement (a new snapshot, in a
-- VOLATILE function under READ COMMITTED) sees the first one's committed
-- change, so at least one of them asks. Under REPEATABLE READ or
-- SERIALIZABLE the snapshot is older than the lock, so the trigger asks
-- whenever its own side changed and leaves eligibility to the job, which
-- re-reads it and skips an ineligible object.
--
-- Lock order. The advisory lock is taken after the row locks the
-- statement already holds (the original's storage_variants row; for a
-- version, the asset row from asset_versions_insert_check and the
-- storage_objects row from the version pin, migrations 00084/00085; for
-- an import, the storage_objects row from its upsert, then the
-- original's row) and before the jobs row lock below. After it the
-- triggers only read and lock that jobs row; the existing order
-- (storage_objects, then storage_variants, then the pin) is unchanged.
-- Two writers that both reach it for one object through a version or an
-- import already queue on that object's storage_objects row first. A
-- derived variant, a sweep and a remote asset's version never take it.
--
-- storage_format_identify_enqueue(hash) asks for one
-- 'storage.format_identify' job per object (payload: object_hash only),
-- keyed 'format-identify:' || hash, and coalesces only with a job that
-- cannot start reading before this transaction commits:
--
--   - a PENDING job that a claim can still start is locked FOR KEY SHARE
--     (re-checked under the lock) until commit. The claim (ClaimNextJob,
--     FOR UPDATE SKIP LOCKED) skips a row held so, so the job starts only
--     after this transaction's change is committed and visible to it. If
--     the claim got there first, the lock waits for the claim, the
--     re-check fails and the job is looked at again. FOR KEY SHARE does
--     not conflict with the worker's own updates of its row (heartbeat,
--     completion, failure), so a row that stays locked after a failed
--     re-check never holds up the job it was claimed for.
--   - a RUNNING job (it may have read its asset list already) or a
--     pending job no claim will start (its attempts are used up, as the
--     lease watchdog can leave one) is not coalesced with: the request is
--     keyed after it ('...:after:' || its id), as
--     asset_version_reconcile_enqueue does (migration 00085), and the
--     successor, inserted by this transaction, is invisible to every
--     claim until it commits.
--   - otherwise a new job is inserted. A concurrent insert of the same
--     key resolves the unique index first; if it committed, the loop
--     looks again.
--
-- Nothing is dropped on the way: the loop ends only by coalescing as
-- above or by inserting, and a request that cannot be placed after 1000
-- steps raises (the transaction fails) rather than committing without a
-- request. The job is fulfilled locally only: the external batch claim
-- (jobs/queries.sql ClaimJobBatch) never hands it out. A type concurrency
-- of 1 and the default attempt budget (3) bound it.
--
-- No backfill: objects already eligible before this migration are not
-- queued (an operator-controlled run is a later slice).
--
-- Down removes the triggers, the functions, the concurrency setting and
-- every job of this type that has not finished.

-- +goose Up

-- +goose StatementBegin
CREATE FUNCTION public.storage_format_identify_enqueue(p_hash text) RETURNS void
    LANGUAGE plpgsql
    AS $$
DECLARE
    k text;
    j record;
    inserted uuid;
    i int := 0;
BEGIN
    IF p_hash IS NULL THEN
        RETURN;
    END IF;
    k := 'format-identify:' || p_hash;
    LOOP
        i := i + 1;
        IF i > 1000 THEN
            RAISE EXCEPTION 'format identification of %: the request could not be queued (#1594)', p_hash
                USING ERRCODE = 'lock_not_available';
        END IF;
        SELECT id, status, attempts, max_attempts INTO j FROM public.jobs
         WHERE type = 'storage.format_identify' AND idempotency_key = k AND status IN ('pending', 'running');
        IF FOUND THEN
            IF j.status = 'pending' AND j.attempts < j.max_attempts THEN
                PERFORM 1 FROM public.jobs
                 WHERE id = j.id AND status = 'pending' AND attempts < max_attempts
                   FOR KEY SHARE;
                IF FOUND THEN
                    RETURN;
                END IF;
                CONTINUE;
            END IF;
            k := k || ':after:' || j.id::text;
            CONTINUE;
        END IF;
        INSERT INTO public.jobs (type, payload, priority, max_attempts, idempotency_key)
        VALUES ('storage.format_identify', jsonb_build_object('object_hash', p_hash), 200, 3, k)
        ON CONFLICT (type, idempotency_key)
           WHERE ((idempotency_key IS NOT NULL) AND (status = ANY (ARRAY['pending'::text, 'running'::text])))
        DO NOTHING
        RETURNING id INTO inserted;
        IF inserted IS NOT NULL THEN
            RETURN;
        END IF;
    END LOOP;
END;
$$;
-- +goose StatementEnd

-- +goose StatementBegin
-- An original becoming verified asks for an identification if a local
-- asset has it as a version's original.
CREATE FUNCTION public.storage_format_identify_on_original() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF NEW.variant_key <> 'original' OR NEW.fixity_status <> 'verified' OR NEW.content_sha256 IS DISTINCT FROM NEW.object_hash THEN
        RETURN NULL;
    END IF;
    IF TG_OP = 'UPDATE' AND OLD.fixity_status = 'verified' AND OLD.content_sha256 IS NOT DISTINCT FROM NEW.content_sha256
       AND OLD.generation = NEW.generation THEN
        RETURN NULL;
    END IF;
    PERFORM pg_advisory_xact_lock(hashtextextended('storage-format-identify:' || NEW.object_hash, 0));
    IF current_setting('transaction_isolation') <> 'read committed'
       OR EXISTS (SELECT 1 FROM public.asset_versions v JOIN public.assets a ON a.id = v.asset_id
                   WHERE v.original_hash = NEW.object_hash AND a.origin_server_id IS NULL) THEN
        PERFORM public.storage_format_identify_enqueue(NEW.object_hash);
    END IF;
    RETURN NULL;
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER storage_format_identify_on_original_trg AFTER INSERT OR UPDATE ON public.storage_variants
    FOR EACH ROW EXECUTE FUNCTION public.storage_format_identify_on_original();

-- +goose StatementBegin
-- A local asset's new version asks for an identification of its
-- original if that original is already verified.
CREATE FUNCTION public.storage_format_identify_on_version() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF NOT EXISTS (SELECT 1 FROM public.assets a WHERE a.id = NEW.asset_id AND a.origin_server_id IS NULL) THEN
        RETURN NULL;
    END IF;
    PERFORM pg_advisory_xact_lock(hashtextextended('storage-format-identify:' || NEW.original_hash, 0));
    IF current_setting('transaction_isolation') <> 'read committed'
       OR EXISTS (SELECT 1 FROM public.storage_variants sv
                   WHERE sv.object_hash = NEW.original_hash AND sv.variant_key = 'original'
                     AND sv.fixity_status = 'verified' AND sv.content_sha256 = NEW.original_hash) THEN
        PERFORM public.storage_format_identify_enqueue(NEW.original_hash);
    END IF;
    RETURN NULL;
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER storage_format_identify_on_version_trg AFTER INSERT ON public.asset_versions
    FOR EACH ROW EXECUTE FUNCTION public.storage_format_identify_on_version();

-- +goose StatementBegin
INSERT INTO public.system_config (key, value) VALUES
    ('jobs.type_concurrency.storage.format_identify', '1')
ON CONFLICT (key) DO NOTHING;
-- +goose StatementEnd

-- +goose Down

DELETE FROM public.jobs WHERE type = 'storage.format_identify' AND status IN ('pending', 'running');
DELETE FROM public.system_config WHERE key = 'jobs.type_concurrency.storage.format_identify';
DROP TRIGGER IF EXISTS storage_format_identify_on_version_trg ON public.asset_versions;
DROP FUNCTION IF EXISTS public.storage_format_identify_on_version();
DROP TRIGGER IF EXISTS storage_format_identify_on_original_trg ON public.storage_variants;
DROP FUNCTION IF EXISTS public.storage_format_identify_on_original();
DROP FUNCTION IF EXISTS public.storage_format_identify_enqueue(text);
