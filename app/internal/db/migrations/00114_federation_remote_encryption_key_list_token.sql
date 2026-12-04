-- SPDX-License-Identifier: AGPL-3.0-only
-- Copyright (C) 2026 Kenneth Blossom

-- 00114_federation_remote_encryption_key_list_token.sql
--
-- #1581 (ADR 0105, accepted), the milestone 4 prerequisite: the list token.
-- One explicit bigint sequence orders the applications of a remote actor's
-- aa:encryptionPublicKeys list in federation_remote_encryption_key_lists
-- (00110). CACHE 1 makes every session draw from the one shared counter, so
-- tokens are unique and strictly increasing in the order the database
-- allocated them; NO CYCLE means a value is never issued twice. A caller
-- allocates a token explicitly, with nextval, once per received and parsed
-- list. There is no column default and no trigger. A token whose list is
-- never applied, including one from a rolled-back transaction, is a
-- harmless gap.
--
-- This migration adds the sequence and nothing else. Nothing allocates or
-- applies a token yet, and 00110 to 00113 are unchanged.
--
-- Down drops the sequence, and refuses with nothing changed while any list
-- state exists. Dropping and recreating the sequence starts a new epoch at
-- 1. A token kept from the old epoch, stored or still in flight, would then
-- outrank every new list for its actor and lifetime, so every later list
-- would be judged stale and silently dropped. Down therefore:
--
--   1. bounds every lock wait to five seconds (lock_timeout);
--   2. drops the sequence first, which waits for every transaction that
--      has allocated from it and blocks any new allocation until this
--      transaction ends;
--   3. takes the list table in SHARE mode, which waits for every write in
--      flight there and blocks new inserts, updates and deletes until this
--      transaction ends;
--   4. raises dependent_objects_still_exist (SQLSTATE 2BP01) if any list
--      state exists, which rolls back the drop as well.
--
-- The sequence is taken before the list table because a caller allocates
-- before it applies, so the two waits cannot cross.
--
-- Operational precondition: before running down, stop every binary that
-- allocates or applies list tokens and let in-flight work drain. A token a
-- process allocated but never applied lives only in that process's memory,
-- which the database cannot see; the precondition is what keeps such a
-- token out of a new epoch. No deployed code allocates or applies a token
-- yet.

-- +goose Up
CREATE SEQUENCE public.federation_remote_encryption_key_list_token_seq
    AS bigint
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1
    NO CYCLE;

COMMENT ON SEQUENCE public.federation_remote_encryption_key_list_token_seq IS 'List token of an applied aa:encryptionPublicKeys list (#1581, ADR 0105): allocated explicitly with nextval, once per received and parsed list. Unique and strictly increasing in database allocation order across sessions (CACHE 1, NO CYCLE); order between lists comes only from this token. Gaps are harmless. Never reset while federation_remote_encryption_key_lists holds a row.';

-- +goose Down
SET LOCAL lock_timeout = '5s';

DROP SEQUENCE public.federation_remote_encryption_key_list_token_seq;

LOCK TABLE public.federation_remote_encryption_key_lists IN SHARE MODE;

-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM public.federation_remote_encryption_key_lists) THEN
        RAISE EXCEPTION 'federation_remote_encryption_key_lists holds list state ordered by list tokens; a new token epoch would make every later list stale. Stop list writers, drain, and remove list state by an approved procedure first (#1581)'
            USING ERRCODE = 'dependent_objects_still_exist';
    END IF;
END;
$$;
-- +goose StatementEnd
