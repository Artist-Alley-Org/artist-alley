-- SPDX-License-Identifier: AGPL-3.0-only
-- Copyright (C) 2026 Kenneth Blossom

-- 00144_federation_field_value_sharing.sql
--
-- #1776 (ADR 0110 §5): an operator's explicit choice that the values of one
-- local field definition may be offered to peers. It is the sender's own
-- policy, never part of the definition: it is a table of its own, not a
-- field_definition column, so the portable aa-field-schema/1 projection, an
-- import and the schema digest cannot see it, and no query that reads a
-- definition changes.
--
-- federation_field_value_sharing: one row per opted-in definition.
--
--   - field_id: the definition. A row is the opt-in; no row is the default,
--     not shared, for every definition that exists now or is created later.
--     ON DELETE CASCADE: a definition deleted and created again under the
--     same code is a new id with no row, so an opt-in never carries over.
--   - shared_at, shared_by_user_ref: when and by whom the field was opted in
--     (SET NULL when the account is removed).
--
-- Opting out deletes the row. A row says only that an operator chose to
-- share the field: it is never sufficient by itself. Every capture and every
-- re-check still requires an active, unmirrored, ungated asset definition of
-- a carried type that applies to the asset, and the asset, peer and grant
-- checks of ADR 0110 §5. Nothing captures or sends values yet:
-- asset-fields-1 stays disabled.
--
-- Additive: a new table, no existing row changes.

-- +goose Up

CREATE TABLE public.federation_field_value_sharing (
    field_id uuid NOT NULL,
    shared_at timestamp with time zone DEFAULT now() NOT NULL,
    shared_by_user_ref bigint,
    CONSTRAINT federation_field_value_sharing_pkey PRIMARY KEY (field_id),
    CONSTRAINT federation_field_value_sharing_field_fkey FOREIGN KEY (field_id) REFERENCES public.field_definition(id) ON DELETE CASCADE,
    CONSTRAINT federation_field_value_sharing_shared_by_fkey FOREIGN KEY (shared_by_user_ref) REFERENCES public."user"(ref) ON DELETE SET NULL
);

-- +goose Down

DROP TABLE IF EXISTS public.federation_field_value_sharing;
