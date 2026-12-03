-- SPDX-License-Identifier: AGPL-3.0-only
-- Copyright (C) 2026 Kenneth Blossom

-- 00112_federation_inbox_verified_actor_key.sql
--
-- #1581 (ADR 0105, proposed), capture only: the actor key an inbox
-- envelope's signature was verified against at stage 10b, stored on the
-- inbox row with the envelope.
--
--   verified_key_lifetime  federation_remote_actors.key_lifetime of the
--                          actor row the key was read from (00111)
--   verified_signing_key   the pinned Ed25519 public key, 32 octets
--
-- Both come from the same actor row in the same read and are written by
-- the ordinary inbox insert, after verification succeeded, never later.
-- Both are NULL on a row with no capture: rows stored before this
-- migration, rows written by an older binary, and rows recorded as
-- unsupported. NULL means "no observation", never "no key". Nothing reads
-- the pair yet.
--
-- The check accepts only both NULL, or both present with a positive
-- lifetime and a 32-octet key. Every branch is written so the expression
-- is never NULL, so a half-populated row fails it (a CHECK passes on
-- NULL). It is added NOT VALID: new and updated rows are checked at once,
-- existing rows are not scanned here. 00113 validates it in its own
-- migration, under a weaker lock.
--
-- Locking: ADD COLUMN without a default and ADD CONSTRAINT ... NOT VALID
-- rewrite and scan nothing, but need a brief ACCESS EXCLUSIVE lock on
-- federation_inbox. lock_timeout bounds the wait for it to five seconds,
-- for this transaction only. On timeout the whole migration rolls back
-- with nothing applied and can be run again.
--
-- Down drops only the check and the two columns, after no binary
-- references them. Every inbox row is kept.

-- +goose Up
SET LOCAL lock_timeout = '5s';

ALTER TABLE public.federation_inbox
    ADD COLUMN verified_key_lifetime bigint,
    ADD COLUMN verified_signing_key bytea,
    ADD CONSTRAINT federation_inbox_verified_actor_key_check CHECK (
        (verified_key_lifetime IS NULL AND verified_signing_key IS NULL)
        OR (verified_key_lifetime IS NOT NULL AND verified_signing_key IS NOT NULL
            AND verified_key_lifetime >= 1 AND octet_length(verified_signing_key) = 32)
    ) NOT VALID;

COMMENT ON COLUMN public.federation_inbox.verified_key_lifetime IS 'Lifetime (federation_remote_actors.key_lifetime) of the actor row whose pinned key verified this envelope at stage 10b (#1581, ADR 0105, proposed). NULL with verified_signing_key when nothing was captured.';
COMMENT ON COLUMN public.federation_inbox.verified_signing_key IS 'Pinned Ed25519 public key (32 octets) that verified this envelope at stage 10b, read with verified_key_lifetime from the same actor row (#1581, ADR 0105, proposed). NULL with verified_key_lifetime when nothing was captured.';

-- +goose Down
SET LOCAL lock_timeout = '5s';

ALTER TABLE public.federation_inbox
    DROP CONSTRAINT federation_inbox_verified_actor_key_check,
    DROP COLUMN verified_signing_key,
    DROP COLUMN verified_key_lifetime;
