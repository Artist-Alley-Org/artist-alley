-- SPDX-License-Identifier: AGPL-3.0-only
-- Copyright (C) 2026 Kenneth Blossom

-- 00145_federation_field_work.sql
--
-- #1776 (spec v1 §19, ADR 0110 §5, §7): durable obligations to send asset
-- fields Updates (assetsend.FieldsWork), and their producers. It is the
-- metadata ledger's pattern (00099, 00100) in its own tables, because a
-- fields page captures under REPEATABLE READ and the descriptive
-- obligations stay as they were.
--
-- federation_field_work: UUID references and cursors only, no values.
--
--   - 'asset' rows: send asset_id's current custom values to its peers,
--     from peer_cursor on, or, with peer_id, to that one peer only;
--   - 'field' rows: add an 'asset' row for every local asset holding a
--     value of field_id, from asset_cursor on;
--   - 'all' rows: add an 'asset' row for peer_id (always set) for every
--     local asset, from asset_cursor on.
--
-- A change that concerns one peer (a share's grant, a peer that becomes
-- able to carry the profile) queues work for that peer only, so it never
-- resends to the others. A row is deleted when its last page commits. A
-- not-started row may absorb the not-started rows of the same kind and
-- target that its page's snapshot sees, an 'asset' row for every peer also
-- those for one peer (assetsend coalesce); nothing else merges.
--
-- federation_field_send_state: one row per asset the processor has paged,
-- bumped by every 'asset' page, so two REPEATABLE READ pages of one asset
-- serialize (the later snapshot always records the later Update).
--
-- Producers. Each adds rows in the transaction of the change, so the
-- obligation commits or rolls back with it. Each first checks, cheaply,
-- that some peer can carry the profile (enabled, connected, not blocked,
-- all four stored tokens: asset-fields-1, asset-metadata-1, archival-1,
-- original-transfer-1) and, for a value or a definition, that the field is
-- opted in, and adds nothing otherwise: in production no peer holds
-- asset-fields-1, so an ordinary write adds no row.
--
-- The checks cannot race the change that would make them true. A change
-- that makes a peer carryable takes the exclusive advisory lock
-- (17760, 0), and an opt-in or opt-out takes the exclusive lock
-- (17760, hashtext(field_id)), each held until its commit, and queues work
-- itself; every check takes the shared form of the same lock first, always
-- the peer lock before a field lock. So a check either runs after such a
-- change committed (and sees it) or holds it back until the checking
-- transaction committed (and the change's own work, processed later, sees
-- the checked write). Under READ COMMITTED, the application's level, each
-- check reads a snapshot taken after its lock was granted.
--
--   1. asset_field_value INSERT / UPDATE / DELETE: when a value column, the
--      asset or the field changed, an 'asset' row for each affected asset
--      whose field is opted in. A value deleted with its definition queues
--      its asset too: the opt-in is gone in the same cascade.
--   2. field_definition UPDATE of an opted-in definition, when any column
--      but its update stamps changed: one 'field' row. (An insert has no
--      opt-in; a deletion cascades to the opt-in, which queues.)
--   3. federation_field_value_sharing INSERT / UPDATE / DELETE: one 'field'
--      row per affected field (an opt-in or opt-out).
--   4. assets UPDATE of a column the policy reads (origin_server_id,
--      deleted_at, sensitivity, owner_user_ref, asset_type): one 'asset'
--      row.
--   5. federation_shares INSERT / UPDATE / DELETE of an asset share, when an
--      attribute of the grant changed: an 'asset' row for the share's peer
--      per affected (asset, peer).
--   6. federation_peers INSERT / UPDATE that makes a peer carryable when it
--      was not (a pairing or a renegotiation): one 'all' row for that peer.
--   7. asset_versions UPDATE that seals a version: one 'asset' row. A fields
--      Update names a sealed version announced to its peer, and work that
--      found none is dropped (assetsend.RecordFieldsUpdate). A grant can
--      announce a version before it is sealed, and the seal records no new
--      announcement then, so the seal itself queues the asset again; a
--      seal's own catch-up announcements are covered by the same row.
--
-- Up also queues one 'all' row for each peer that can already carry the
-- profile, as its pairing would have (none on an instance whose pairings
-- never negotiated asset-fields-1, so nothing is queued or scanned).
--
-- The functions run as the invoker; no role or privilege changes.

-- +goose Up

CREATE TABLE public.federation_field_work (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    kind text NOT NULL,
    asset_id uuid,
    field_id uuid,
    peer_id uuid,
    asset_cursor uuid,
    peer_cursor uuid,
    created_at timestamp with time zone DEFAULT clock_timestamp() NOT NULL,
    CONSTRAINT federation_field_work_pkey PRIMARY KEY (id),
    CONSTRAINT federation_field_work_kind_check CHECK (kind = ANY (ARRAY['asset'::text, 'field'::text, 'all'::text])),
    CONSTRAINT federation_field_work_shape_check CHECK (
        (kind = 'asset' AND asset_id IS NOT NULL AND field_id IS NULL AND asset_cursor IS NULL
            AND (peer_id IS NULL OR peer_cursor IS NULL))
        OR (kind = 'field' AND asset_id IS NULL AND field_id IS NOT NULL AND peer_id IS NULL AND peer_cursor IS NULL)
        OR (kind = 'all' AND asset_id IS NULL AND field_id IS NULL AND peer_id IS NOT NULL AND peer_cursor IS NULL))
);

CREATE INDEX federation_field_work_oldest_idx
    ON public.federation_field_work USING btree (created_at, id);

CREATE INDEX federation_field_work_target_idx
    ON public.federation_field_work USING btree (kind, asset_id, field_id, peer_id);

COMMENT ON TABLE public.federation_field_work IS 'Durable local obligations to send asset fields Updates (#1776, spec v1 §19): ''asset'' rows (send asset_id''s current custom values to its peers from peer_cursor on, or to peer_id only), ''field'' rows (add an ''asset'' row for every local asset holding a value of field_id) and ''all'' rows (add an ''asset'' row for peer_id for every local asset). UUID references and cursors only, no values. Deleted when its last page commits. No foreign keys, on purpose.';

CREATE TABLE public.federation_field_send_state (
    asset_id uuid NOT NULL,
    pages bigint DEFAULT 1 NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT federation_field_send_state_pkey PRIMARY KEY (asset_id)
);

COMMENT ON TABLE public.federation_field_send_state IS 'One row per asset the fields work processor paged (#1776), bumped by every page so two REPEATABLE READ pages of one asset serialize. No values; no foreign key, on purpose.';

-- +goose StatementBegin
CREATE FUNCTION public.federation_fields_carryable() RETURNS boolean
    LANGUAGE plpgsql
    AS $$
BEGIN
    PERFORM pg_advisory_xact_lock_shared(17760, 0);
    RETURN EXISTS (SELECT 1 FROM public.federation_peers p
        WHERE p.enabled AND p.status = 'connected' AND NOT p.blocked AND jsonb_typeof(p.capabilities) = 'array'
          AND p.capabilities ?& ARRAY['asset-fields-1', 'asset-metadata-1', 'archival-1', 'original-transfer-1']);
END;
$$;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE FUNCTION public.federation_fields_opted_in(f uuid) RETURNS boolean
    LANGUAGE plpgsql
    AS $$
BEGIN
    PERFORM pg_advisory_xact_lock_shared(17760, hashtext(f::text));
    RETURN EXISTS (SELECT 1 FROM public.federation_field_value_sharing s WHERE s.field_id = f);
END;
$$;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE FUNCTION public.federation_fields_value_changed() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF TG_OP = 'UPDATE' AND OLD.asset_id = NEW.asset_id AND OLD.field_id = NEW.field_id
       AND OLD.value_text IS NOT DISTINCT FROM NEW.value_text AND OLD.value_num IS NOT DISTINCT FROM NEW.value_num
       AND OLD.value_date IS NOT DISTINCT FROM NEW.value_date AND OLD.value_options IS NOT DISTINCT FROM NEW.value_options
       AND OLD.value_ref IS NOT DISTINCT FROM NEW.value_ref THEN
        RETURN NULL;
    END IF;
    IF NOT public.federation_fields_carryable() THEN
        RETURN NULL;
    END IF;
    IF TG_OP <> 'INSERT'
       AND (public.federation_fields_opted_in(OLD.field_id)
            OR NOT EXISTS (SELECT 1 FROM public.field_definition d WHERE d.id = OLD.field_id)) THEN
        INSERT INTO public.federation_field_work (kind, asset_id) VALUES ('asset', OLD.asset_id);
    END IF;
    IF TG_OP <> 'DELETE' AND NOT (TG_OP = 'UPDATE' AND OLD.asset_id = NEW.asset_id AND OLD.field_id = NEW.field_id)
       AND public.federation_fields_opted_in(NEW.field_id) THEN
        INSERT INTO public.federation_field_work (kind, asset_id) VALUES ('asset', NEW.asset_id);
    END IF;
    RETURN NULL;
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER federation_fields_value_changed
    AFTER INSERT OR UPDATE OR DELETE ON public.asset_field_value
    FOR EACH ROW
    EXECUTE FUNCTION public.federation_fields_value_changed();

-- +goose StatementBegin
CREATE FUNCTION public.federation_fields_definition_changed() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF (to_jsonb(OLD) - 'updated_at' - 'updated_by_user_ref') = (to_jsonb(NEW) - 'updated_at' - 'updated_by_user_ref') THEN
        RETURN NULL;
    END IF;
    IF NOT public.federation_fields_carryable() THEN
        RETURN NULL;
    END IF;
    IF public.federation_fields_opted_in(OLD.id) THEN
        INSERT INTO public.federation_field_work (kind, field_id) VALUES ('field', OLD.id);
    END IF;
    IF NEW.id <> OLD.id AND public.federation_fields_opted_in(NEW.id) THEN
        INSERT INTO public.federation_field_work (kind, field_id) VALUES ('field', NEW.id);
    END IF;
    RETURN NULL;
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER federation_fields_definition_changed
    AFTER UPDATE ON public.field_definition
    FOR EACH ROW
    EXECUTE FUNCTION public.federation_fields_definition_changed();

-- +goose StatementBegin
CREATE FUNCTION public.federation_fields_sharing_changed() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
DECLARE
    carryable boolean := public.federation_fields_carryable();
BEGIN
    IF TG_OP <> 'INSERT' THEN
        PERFORM pg_advisory_xact_lock(17760, hashtext(OLD.field_id::text));
        IF carryable THEN
            INSERT INTO public.federation_field_work (kind, field_id) VALUES ('field', OLD.field_id);
        END IF;
    END IF;
    IF TG_OP <> 'DELETE' AND NOT (TG_OP = 'UPDATE' AND OLD.field_id = NEW.field_id) THEN
        PERFORM pg_advisory_xact_lock(17760, hashtext(NEW.field_id::text));
        IF carryable THEN
            INSERT INTO public.federation_field_work (kind, field_id) VALUES ('field', NEW.field_id);
        END IF;
    END IF;
    RETURN NULL;
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER federation_fields_sharing_changed
    AFTER INSERT OR UPDATE OR DELETE ON public.federation_field_value_sharing
    FOR EACH ROW
    EXECUTE FUNCTION public.federation_fields_sharing_changed();

-- +goose StatementBegin
CREATE FUNCTION public.federation_fields_asset_changed() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF public.federation_fields_carryable() THEN
        INSERT INTO public.federation_field_work (kind, asset_id) VALUES ('asset', NEW.id);
    END IF;
    RETURN NULL;
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER federation_fields_asset_changed
    AFTER UPDATE ON public.assets
    FOR EACH ROW
    WHEN ((OLD.origin_server_id IS NULL OR NEW.origin_server_id IS NULL)
          AND (OLD.origin_server_id IS DISTINCT FROM NEW.origin_server_id
               OR OLD.deleted_at IS DISTINCT FROM NEW.deleted_at
               OR OLD.sensitivity IS DISTINCT FROM NEW.sensitivity
               OR OLD.owner_user_ref IS DISTINCT FROM NEW.owner_user_ref
               OR OLD.asset_type IS DISTINCT FROM NEW.asset_type))
    EXECUTE FUNCTION public.federation_fields_asset_changed();

-- +goose StatementBegin
CREATE FUNCTION public.federation_fields_share_changed() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF TG_OP = 'UPDATE'
       AND OLD.object_kind IS NOT DISTINCT FROM NEW.object_kind
       AND OLD.object_id IS NOT DISTINCT FROM NEW.object_id
       AND OLD.peer_id IS NOT DISTINCT FROM NEW.peer_id AND OLD.target_user_url IS NOT DISTINCT FROM NEW.target_user_url
       AND OLD.scope IS NOT DISTINCT FROM NEW.scope AND OLD.allow_original IS NOT DISTINCT FROM NEW.allow_original
       AND OLD.revoked_at IS NOT DISTINCT FROM NEW.revoked_at AND OLD.expires_at IS NOT DISTINCT FROM NEW.expires_at
       AND OLD.granted_activity_id IS NOT DISTINCT FROM NEW.granted_activity_id THEN
        RETURN NULL;
    END IF;
    IF NOT ((TG_OP <> 'INSERT' AND OLD.object_kind = 'asset') OR (TG_OP <> 'DELETE' AND NEW.object_kind = 'asset')) THEN
        RETURN NULL;
    END IF;
    IF NOT public.federation_fields_carryable() THEN
        RETURN NULL;
    END IF;
    IF TG_OP <> 'INSERT' AND OLD.object_kind = 'asset' THEN
        INSERT INTO public.federation_field_work (kind, asset_id, peer_id) VALUES ('asset', OLD.object_id, OLD.peer_id);
    END IF;
    IF TG_OP <> 'DELETE' AND NEW.object_kind = 'asset'
       AND NOT (TG_OP = 'UPDATE' AND OLD.object_kind = 'asset' AND OLD.object_id = NEW.object_id AND OLD.peer_id = NEW.peer_id) THEN
        INSERT INTO public.federation_field_work (kind, asset_id, peer_id) VALUES ('asset', NEW.object_id, NEW.peer_id);
    END IF;
    RETURN NULL;
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER federation_fields_share_changed
    AFTER INSERT OR UPDATE OR DELETE ON public.federation_shares
    FOR EACH ROW
    EXECUTE FUNCTION public.federation_fields_share_changed();

-- +goose StatementBegin
CREATE FUNCTION public.federation_fields_peer_carryable() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
DECLARE
    tokens CONSTANT text[] := ARRAY['asset-fields-1', 'asset-metadata-1', 'archival-1', 'original-transfer-1'];
    now_carryable boolean := NEW.enabled AND NEW.status = 'connected' AND NOT NEW.blocked
        AND jsonb_typeof(NEW.capabilities) = 'array' AND NEW.capabilities ?& tokens;
BEGIN
    IF NOT now_carryable THEN
        RETURN NULL;
    END IF;
    IF TG_OP = 'UPDATE' AND OLD.enabled AND OLD.status = 'connected' AND NOT OLD.blocked
       AND jsonb_typeof(OLD.capabilities) = 'array' AND OLD.capabilities ?& tokens THEN
        RETURN NULL;
    END IF;
    PERFORM pg_advisory_xact_lock(17760, 0);
    INSERT INTO public.federation_field_work (kind, peer_id) VALUES ('all', NEW.id);
    RETURN NULL;
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER federation_fields_peer_carryable
    AFTER INSERT OR UPDATE ON public.federation_peers
    FOR EACH ROW
    EXECUTE FUNCTION public.federation_fields_peer_carryable();

-- +goose StatementBegin
CREATE FUNCTION public.federation_fields_version_sealed() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF public.federation_fields_carryable() THEN
        INSERT INTO public.federation_field_work (kind, asset_id) VALUES ('asset', NEW.asset_id);
    END IF;
    RETURN NULL;
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER federation_fields_version_sealed
    AFTER UPDATE OF sealed_at ON public.asset_versions
    FOR EACH ROW
    WHEN (OLD.sealed_at IS NULL AND NEW.sealed_at IS NOT NULL)
    EXECUTE FUNCTION public.federation_fields_version_sealed();

-- The peers that can already carry the profile (file header).
INSERT INTO public.federation_field_work (kind, peer_id)
SELECT 'all', p.id FROM public.federation_peers p
 WHERE p.enabled AND p.status = 'connected' AND NOT p.blocked AND jsonb_typeof(p.capabilities) = 'array'
   AND p.capabilities ?& ARRAY['asset-fields-1', 'asset-metadata-1', 'archival-1', 'original-transfer-1'];

-- +goose Down

-- Down refuses while an obligation is pending, rather than discard work a
-- change committed, as 00099's does: the ACCESS EXCLUSIVE lock is taken
-- before the check and held through the drop. The send state holds no
-- obligation and goes with it.
LOCK TABLE public.federation_field_work IN ACCESS EXCLUSIVE MODE;

-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM public.federation_field_work) THEN
        RAISE EXCEPTION '00145 down: fields work is pending; Down would discard what committed changes require (#1776)'
            USING ERRCODE = 'object_not_in_prerequisite_state';
    END IF;
END;
$$;
-- +goose StatementEnd

DROP TRIGGER IF EXISTS federation_fields_version_sealed ON public.asset_versions;
DROP TRIGGER IF EXISTS federation_fields_peer_carryable ON public.federation_peers;
DROP TRIGGER IF EXISTS federation_fields_share_changed ON public.federation_shares;
DROP TRIGGER IF EXISTS federation_fields_asset_changed ON public.assets;
DROP TRIGGER IF EXISTS federation_fields_sharing_changed ON public.federation_field_value_sharing;
DROP TRIGGER IF EXISTS federation_fields_definition_changed ON public.field_definition;
DROP TRIGGER IF EXISTS federation_fields_value_changed ON public.asset_field_value;
DROP FUNCTION IF EXISTS public.federation_fields_version_sealed();
DROP FUNCTION IF EXISTS public.federation_fields_peer_carryable();
DROP FUNCTION IF EXISTS public.federation_fields_share_changed();
DROP FUNCTION IF EXISTS public.federation_fields_asset_changed();
DROP FUNCTION IF EXISTS public.federation_fields_sharing_changed();
DROP FUNCTION IF EXISTS public.federation_fields_definition_changed();
DROP FUNCTION IF EXISTS public.federation_fields_value_changed();
DROP FUNCTION IF EXISTS public.federation_fields_opted_in(uuid);
DROP FUNCTION IF EXISTS public.federation_fields_carryable();
DROP TABLE IF EXISTS public.federation_field_send_state;
DROP TABLE IF EXISTS public.federation_field_work;
