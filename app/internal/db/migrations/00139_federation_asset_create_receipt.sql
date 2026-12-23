-- SPDX-License-Identifier: AGPL-3.0-only
-- Copyright (C) 2026 Kenneth Blossom

-- 00139_federation_asset_create_receipt.sql
--
-- #1574 (spec v1 §17.1): the receiver applies an origin's Create of its
-- own asset, a plaintext Create carrying aa:asset, as the same version
-- announcement as an aa:AssetVersion. Its revision (00094) is the
-- durable record of the type it was signed as: one immutable row per
-- (peer, activity), kept in the binding transaction of every announcement
-- bound to a record that is not rejected (a new version, or a version
-- already held, announced again), so a later attempt rebuilds the announcement as a
-- Create and an activity id kept as one type is never taken as the other.
--
-- Only the revision's type check widens, to add 'Create'. No column is
-- added and no existing row changes: every existing row is an
-- aa:AssetVersion or an Update, still allowed, and a record without a
-- revision (bound before 00094) stays an aa:AssetVersion.
--
-- Down restores the narrower check only while no 'Create' revision
-- exists. A kept revision is immutable (00094) and is the one record of
-- that activity's signed type, so Down refuses rather than delete or
-- relabel it.

-- +goose Up

ALTER TABLE public.federation_received_asset_revisions
    DROP CONSTRAINT federation_received_asset_revisions_type_check,
    ADD CONSTRAINT federation_received_asset_revisions_type_check CHECK (activity_type = ANY (ARRAY['aa:AssetVersion'::text, 'Create'::text, 'Update'::text]));

COMMENT ON TABLE public.federation_received_asset_revisions IS 'An origin''s mature and aiProvenance flags of an asset as this instance received them (#1575, spec v1 §17.2.8): one immutable row per accepted aa:AssetVersion, Create of an asset (#1574, §17.1) or flag Update, ordered by the activity''s signed published, then its URI. activity_type is the type the activity was signed as. The flags shown are the greatest row''s. Read by nothing that decides access.';

-- +goose Down

-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM public.federation_received_asset_revisions WHERE activity_type = 'Create') THEN
        RAISE EXCEPTION '00139 down: a received Create of an asset is kept as a revision; its immutable row cannot be removed or relabelled';
    END IF;
END
$$;
-- +goose StatementEnd

ALTER TABLE public.federation_received_asset_revisions
    DROP CONSTRAINT federation_received_asset_revisions_type_check,
    ADD CONSTRAINT federation_received_asset_revisions_type_check CHECK (activity_type = ANY (ARRAY['aa:AssetVersion'::text, 'Update'::text]));

COMMENT ON TABLE public.federation_received_asset_revisions IS 'An origin''s mature and aiProvenance flags of an asset as this instance received them (#1575, spec v1 §17.2.8): one immutable row per accepted aa:AssetVersion or flag Update, ordered by the activity''s signed published, then its URI. The flags shown are the greatest row''s. Read by nothing that decides access.';
