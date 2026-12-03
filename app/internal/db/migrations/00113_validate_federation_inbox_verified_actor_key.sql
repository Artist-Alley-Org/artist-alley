-- SPDX-License-Identifier: AGPL-3.0-only
-- Copyright (C) 2026 Kenneth Blossom

-- 00113_validate_federation_inbox_verified_actor_key.sql
--
-- #1581 (ADR 0105, proposed): validates the capture shape check that
-- 00112 added NOT VALID, in its own migration, so it runs only after
-- 00112 has committed.
--
-- VALIDATE CONSTRAINT scans every federation_inbox row under a SHARE
-- UPDATE EXCLUSIVE lock, which does not block inbox inserts, updates or
-- reads. lock_timeout bounds only the wait to acquire that lock, to five
-- seconds, for this transaction only; the scan itself runs under the
-- ordinary statement and migration limits. A failed or timed-out run
-- rolls back with the check still NOT VALID and can be run again.
--
-- Down returns the check to NOT VALID: one ALTER TABLE drops it and adds
-- it back NOT VALID with the identical predicate. No row is written.

-- +goose Up
SET LOCAL lock_timeout = '5s';

ALTER TABLE public.federation_inbox
    VALIDATE CONSTRAINT federation_inbox_verified_actor_key_check;

-- +goose Down
SET LOCAL lock_timeout = '5s';

ALTER TABLE public.federation_inbox
    DROP CONSTRAINT federation_inbox_verified_actor_key_check,
    ADD CONSTRAINT federation_inbox_verified_actor_key_check CHECK (
        (verified_key_lifetime IS NULL AND verified_signing_key IS NULL)
        OR (verified_key_lifetime IS NOT NULL AND verified_signing_key IS NOT NULL
            AND verified_key_lifetime >= 1 AND octet_length(verified_signing_key) = 32)
    ) NOT VALID;
