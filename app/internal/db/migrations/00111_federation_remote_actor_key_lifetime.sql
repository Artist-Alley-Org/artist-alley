-- SPDX-License-Identifier: AGPL-3.0-only
-- Copyright (C) 2026 Kenneth Blossom

-- 00111_federation_remote_actor_key_lifetime.sql
--
-- #1581 (ADR 0105, proposed): the lifetime identifier of a remote actor
-- row, the prerequisite every later key-history writer checks. It adds
-- nothing that writes or reads the ledger tables of 00110.
--
--   key_lifetime  a positive bigint from a dedicated, non-cycling
--                 sequence. A lifetime is a maximal period in which the
--                 row exists and neither peer_id nor signing_public_key
--                 (including NULL) changes.
--
-- Assignment is enforced by two triggers, and the column has no default:
--
--   insert  every inserted row gets the next sequence value, overwriting
--           any value the statement supplied. Statements that omit the
--           column (all of today's) are unchanged.
--   update  a change of peer_id or signing_public_key, including to or
--           from NULL, gets the next value. Any other update keeps the
--           old value, including one that tries to set key_lifetime.
--
-- Sequence accounting: an INSERT ... ON CONFLICT runs the insert trigger
-- for the proposed row before the conflict is found, so every attempted
-- upsert of a remote actor consumes one value even when the stored row
-- keeps its lifetime. Gaps carry no meaning.
--
-- Values are never reused within one schema epoch: while this sequence is
-- not dropped, moved backwards or restored to an earlier state. Disabling
-- these triggers, moving the sequence, or loading data with triggers
-- disabled are unsupported and not enforced here. A down then up of this
-- migration starts a new epoch.
--
-- Down keeps every row of data. It drops only this column (with its
-- sequence), the check and the triggers, and refuses while either ledger
-- table of 00110 holds a row, because those rows name lifetimes. It locks
-- federation_remote_actors before the two ledger tables (parent before
-- ledger), so no row can be added to a ledger table between the check
-- and the drop.

-- +goose Up
CREATE SEQUENCE public.federation_remote_actor_key_lifetime_seq
    AS bigint
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1
    NO CYCLE;

ALTER TABLE public.federation_remote_actors
    ADD COLUMN key_lifetime bigint;

UPDATE public.federation_remote_actors
   SET key_lifetime = nextval('public.federation_remote_actor_key_lifetime_seq'::regclass);

ALTER TABLE public.federation_remote_actors
    ALTER COLUMN key_lifetime SET NOT NULL,
    ADD CONSTRAINT federation_remote_actors_key_lifetime_check CHECK ((key_lifetime >= 1));

ALTER SEQUENCE public.federation_remote_actor_key_lifetime_seq
    OWNED BY public.federation_remote_actors.key_lifetime;

COMMENT ON COLUMN public.federation_remote_actors.key_lifetime IS 'Lifetime of this actor row (#1581, ADR 0105, proposed): a new value from federation_remote_actor_key_lifetime_seq on every insert and on every change of peer_id or signing_public_key, kept on any other update. Never reused while the sequence is not reset.';

-- +goose StatementBegin
CREATE FUNCTION public.federation_remote_actors_key_lifetime_on_insert() RETURNS trigger
    LANGUAGE plpgsql SECURITY INVOKER
    AS $$
BEGIN
    -- Always a new lifetime: a supplied value is overwritten.
    NEW.key_lifetime := nextval('public.federation_remote_actor_key_lifetime_seq'::regclass);
    RETURN NEW;
END;
$$;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE FUNCTION public.federation_remote_actors_key_lifetime_on_update() RETURNS trigger
    LANGUAGE plpgsql SECURITY INVOKER
    AS $$
BEGIN
    IF NEW.peer_id IS DISTINCT FROM OLD.peer_id
       OR NEW.signing_public_key IS DISTINCT FROM OLD.signing_public_key THEN
        NEW.key_lifetime := nextval('public.federation_remote_actor_key_lifetime_seq'::regclass);
    ELSE
        -- Anything else, including an attempt to set key_lifetime,
        -- keeps the current lifetime.
        NEW.key_lifetime := OLD.key_lifetime;
    END IF;
    RETURN NEW;
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER federation_remote_actors_key_lifetime_insert_trg
    BEFORE INSERT ON public.federation_remote_actors
    FOR EACH ROW EXECUTE FUNCTION public.federation_remote_actors_key_lifetime_on_insert();

CREATE TRIGGER federation_remote_actors_key_lifetime_update_trg
    BEFORE UPDATE ON public.federation_remote_actors
    FOR EACH ROW
    WHEN (((old.peer_id IS DISTINCT FROM new.peer_id) OR (old.signing_public_key IS DISTINCT FROM new.signing_public_key) OR (old.key_lifetime IS DISTINCT FROM new.key_lifetime)))
    EXECUTE FUNCTION public.federation_remote_actors_key_lifetime_on_update();

-- +goose Down
-- Parent before ledger: the actor table first (DROP COLUMN needs this
-- lock anyway), then both ledger tables in SHARE mode, which blocks any
-- insert into them until this transaction ends.
LOCK TABLE public.federation_remote_actors IN ACCESS EXCLUSIVE MODE;
LOCK TABLE public.federation_remote_encryption_key_observations,
           public.federation_remote_encryption_key_lists IN SHARE MODE;

-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM public.federation_remote_encryption_key_observations) THEN
        RAISE EXCEPTION 'federation_remote_encryption_key_observations holds rows that name key lifetimes; roll back their writer first (#1581)'
            USING ERRCODE = 'dependent_objects_still_exist';
    END IF;
    IF EXISTS (SELECT 1 FROM public.federation_remote_encryption_key_lists) THEN
        RAISE EXCEPTION 'federation_remote_encryption_key_lists holds rows that name key lifetimes; roll back their writer first (#1581)'
            USING ERRCODE = 'dependent_objects_still_exist';
    END IF;
END;
$$;
-- +goose StatementEnd

DROP TRIGGER federation_remote_actors_key_lifetime_update_trg ON public.federation_remote_actors;
DROP TRIGGER federation_remote_actors_key_lifetime_insert_trg ON public.federation_remote_actors;
DROP FUNCTION public.federation_remote_actors_key_lifetime_on_update();
DROP FUNCTION public.federation_remote_actors_key_lifetime_on_insert();
ALTER TABLE public.federation_remote_actors
    DROP CONSTRAINT federation_remote_actors_key_lifetime_check,
    DROP COLUMN key_lifetime;
