-- SPDX-License-Identifier: AGPL-3.0-only
-- Copyright (C) 2026 Kenneth Blossom

-- 00110_federation_remote_encryption_key_observations.sql
--
-- #1581 (ADR 0105, proposed): milestone 1 of the remote encryption key
-- ledger. It creates two empty tables and nothing else:
--
--   federation_remote_encryption_key_observations  one row per observed
--       version of a remote actor's encryption public key, within one
--       lifetime of the actor's pairing and signing pin
--   federation_remote_encryption_key_lists         the list state of one
--       actor and lifetime: the ordering token of the last applied
--       aa:encryptionPublicKeys list
--
-- The tables are inert. Nothing writes or reads them, and nothing is
-- backfilled: the current key on federation_remote_actors has no
-- verifiable pairing provenance, and its update time is a last write,
-- not a first observation. There is no trigger, no sequence and no
-- change to federation_remote_actors; the lifetime identifier
-- (key_lifetime), the list-token sequence and every writer belong to a
-- later milestone. Every timestamp column is a local receipt time kept
-- as metadata. None of them orders anything or states when a remote key
-- expires.
--
-- The two foreign keys of each table only prove that the peer and the
-- actor exist, and delete the rows with them. They do not tie a row to
-- the actor's current pairing; that is the lifetime identifier's job.
--
-- Down drops both tables. They hold no data before a later milestone.

-- +goose Up
CREATE TABLE public.federation_remote_encryption_key_observations (
    actor_uri text NOT NULL,
    key_lifetime bigint NOT NULL,
    peer_id uuid NOT NULL,
    version integer NOT NULL,
    public_key bytea NOT NULL,
    first_source text NOT NULL,
    first_observed_at timestamp with time zone NOT NULL,
    last_observed_at timestamp with time zone NOT NULL,
    last_listed_at timestamp with time zone,
    delisted_at timestamp with time zone,
    CONSTRAINT federation_remote_encryption_key_observations_pkey PRIMARY KEY (actor_uri, key_lifetime, version),
    CONSTRAINT federation_remote_encryption_key_observations_version_check CHECK ((version >= 1)),
    CONSTRAINT federation_remote_encryption_key_observations_public_key_check CHECK ((octet_length(public_key) = 32)),
    CONSTRAINT federation_remote_encryption_key_observations_source_check CHECK ((first_source = ANY (ARRAY['inline'::text, 'actor_document'::text]))),
    CONSTRAINT federation_remote_encryption_key_observations_peer_id_fkey FOREIGN KEY (peer_id) REFERENCES public.federation_peers(id) ON DELETE CASCADE,
    CONSTRAINT federation_remote_encryption_key_observations_actor_uri_fkey FOREIGN KEY (actor_uri) REFERENCES public.federation_remote_actors(actor_uri) ON DELETE CASCADE
);

COMMENT ON TABLE public.federation_remote_encryption_key_observations IS 'Observed versions of a remote actor''s encryption public key, one row per version within one lifetime of the actor''s pairing and signing pin (#1581, ADR 0105, proposed). Inert in milestone 1: nothing writes or reads it. Timestamps are local receipt metadata, never a remote expiry.';

CREATE TABLE public.federation_remote_encryption_key_lists (
    actor_uri text NOT NULL,
    key_lifetime bigint NOT NULL,
    peer_id uuid NOT NULL,
    last_list_token bigint NOT NULL,
    last_list_received_at timestamp with time zone NOT NULL,
    CONSTRAINT federation_remote_encryption_key_lists_pkey PRIMARY KEY (actor_uri, key_lifetime),
    CONSTRAINT federation_remote_encryption_key_lists_last_list_token_check CHECK ((last_list_token >= 0)),
    CONSTRAINT federation_remote_encryption_key_lists_peer_id_fkey FOREIGN KEY (peer_id) REFERENCES public.federation_peers(id) ON DELETE CASCADE,
    CONSTRAINT federation_remote_encryption_key_lists_actor_uri_fkey FOREIGN KEY (actor_uri) REFERENCES public.federation_remote_actors(actor_uri) ON DELETE CASCADE
);

COMMENT ON TABLE public.federation_remote_encryption_key_lists IS 'List state of one remote actor and lifetime: the ordering token of the last applied aa:encryptionPublicKeys list (#1581, ADR 0105, proposed). Inert in milestone 1: nothing writes or reads it. last_list_received_at is local receipt metadata; order comes only from the token.';

-- +goose Down
DROP TABLE public.federation_remote_encryption_key_lists;
DROP TABLE public.federation_remote_encryption_key_observations;
