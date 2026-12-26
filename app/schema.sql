--
-- app/schema.sql — sqlc's schema input (app/sqlc.yaml points EVERY package
-- entry at this one file, so drift here affects generated types codebase-wide).
--
-- GENERATED, do not hand-edit. Regenerate from the migrations (#420):
--
--   createdb schema_ref && <run app migrations against it>
--   pg_dump --schema-only --no-owner --no-privileges -d schema_ref
--
-- pg_dump's \restrict/\unrestrict lines are stripped: they are psql
-- meta-commands rather than DDL, and their per-invocation random token would
-- otherwise make this file differ on every regeneration.
--
--
-- PostgreSQL database dump
--


-- Dumped from database version 16.13 (Debian 16.13-1.pgdg12+1)
-- Dumped by pg_dump version 16.13 (Debian 16.13-1.pgdg12+1)

SET statement_timeout = 0;
SET lock_timeout = 0;
SET idle_in_transaction_session_timeout = 0;
SET client_encoding = 'UTF8';
SET standard_conforming_strings = on;
SELECT pg_catalog.set_config('search_path', '', false);
SET check_function_bodies = false;
SET xmloption = content;
SET client_min_messages = warning;
SET row_security = off;

--
-- Name: pg_trgm; Type: EXTENSION; Schema: -; Owner: -
--

CREATE EXTENSION IF NOT EXISTS pg_trgm WITH SCHEMA public;


--
-- Name: EXTENSION pg_trgm; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON EXTENSION pg_trgm IS 'text similarity measurement and index searching based on trigrams';


--
-- Name: pgcrypto; Type: EXTENSION; Schema: -; Owner: -
--

CREATE EXTENSION IF NOT EXISTS pgcrypto WITH SCHEMA public;


--
-- Name: EXTENSION pgcrypto; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON EXTENSION pgcrypto IS 'cryptographic functions';


--
-- Name: uuid-ossp; Type: EXTENSION; Schema: -; Owner: -
--

CREATE EXTENSION IF NOT EXISTS "uuid-ossp" WITH SCHEMA public;


--
-- Name: EXTENSION "uuid-ossp"; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON EXTENSION "uuid-ossp" IS 'generate universally unique identifiers (UUIDs)';


--
-- Name: vector; Type: EXTENSION; Schema: -; Owner: -
--

CREATE EXTENSION IF NOT EXISTS vector WITH SCHEMA public;


--
-- Name: EXTENSION vector; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON EXTENSION vector IS 'vector data type and ivfflat and hnsw access methods';


--
-- Name: ai_embedding_modality; Type: DOMAIN; Schema: public; Owner: -
--

CREATE DOMAIN public.ai_embedding_modality AS text
	CONSTRAINT ai_embedding_modality_check CHECK ((VALUE = ANY (ARRAY['text'::text, 'image'::text, 'multimodal'::text])));


--
-- Name: acl_sweep_on_role_delete(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.acl_sweep_on_role_delete() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    DELETE FROM post_acls
     WHERE principal_type = 'role' AND principal_id = OLD.id::text;
    DELETE FROM collection_acls
     WHERE principal_type = 'role' AND principal_id = OLD.id::text;
    RETURN OLD;
END;
$$;


--
-- Name: acl_sweep_on_team_delete(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.acl_sweep_on_team_delete() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    DELETE FROM post_acls
     WHERE principal_type = 'team' AND principal_id = OLD.id::text;
    DELETE FROM collection_acls
     WHERE principal_type = 'team' AND principal_id = OLD.id::text;
    RETURN OLD;
END;
$$;


--
-- Name: asset_changed_trigger(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.asset_changed_trigger() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF (NEW.title IS DISTINCT FROM OLD.title)
       OR (NEW.description IS DISTINCT FROM OLD.description)
       -- #1417: the document derives its kind from these two columns.
       OR (NEW.asset_type IS DISTINCT FROM OLD.asset_type)
       OR (NEW.file_extension IS DISTINCT FROM OLD.file_extension)
       OR (OLD.search_text IS NULL) THEN
        PERFORM rebuild_asset_search_text(NEW.id);
    END IF;
    RETURN NEW;
END;
$$;


--
-- Name: asset_field_value_trigger(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.asset_field_value_trigger() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
DECLARE
    target_asset UUID;
BEGIN
    IF (TG_OP = 'DELETE') THEN
        target_asset := OLD.asset_id;
    ELSE
        target_asset := NEW.asset_id;
    END IF;

    PERFORM rebuild_asset_search_text(target_asset);

    -- Broadcast invalidation so app-instance LRUs can drop their copy.
    PERFORM pg_notify(
        'cache_invalidate',
        json_build_object(
            'domain', 'asset_by_id',
            'key',    target_asset::TEXT,
            'op',     'upsert'
        )::TEXT
    );

    -- #196: the asset's IIIF manifests (canvas size, navPlace, metadata
    -- pairs) are built from these rows. Drop both cached variants.
    PERFORM pg_notify(
        'cache_invalidate',
        json_build_object(
            'domain', 'iiif.presentation',
            'key',    'asset::' || target_asset::TEXT || '::anon',
            'op',     'upsert'
        )::TEXT
    );
    PERFORM pg_notify(
        'cache_invalidate',
        json_build_object(
            'domain', 'iiif.presentation',
            'key',    'asset::' || target_asset::TEXT || '::auth',
            'op',     'upsert'
        )::TEXT
    );

    IF (TG_OP = 'DELETE') THEN RETURN OLD; ELSE RETURN NEW; END IF;
END;
$$;


--
-- Name: asset_member_post_search_text_trigger(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.asset_member_post_search_text_trigger() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
DECLARE r RECORD;
BEGIN
    FOR r IN SELECT post_id FROM public.post_assets WHERE asset_id = NEW.id LOOP
        PERFORM public.rebuild_post_search_text(r.post_id);
    END LOOP;
    RETURN NULL;
END;
$$;


--
-- Name: asset_mirror_fill(uuid, text, text); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.asset_mirror_fill(p_asset uuid, p_column text, p_value text) RETURNS TABLE(mirrored_value text, mirrored_at timestamp with time zone)
    LANGUAGE plpgsql
    AS $_$
BEGIN
    IF p_asset IS NULL OR p_column IS NULL THEN
        RETURN;
    END IF;
    RETURN QUERY EXECUTE format(
        'UPDATE public.assets SET %I = $1, updated_at = now() '
        || 'WHERE id = $2 AND deleted_at IS NULL AND %I = '''' RETURNING %I, updated_at',
        p_column, p_column, p_column)
        USING coalesce(p_value, ''), p_asset;
END;
$_$;


--
-- Name: FUNCTION asset_mirror_fill(p_asset uuid, p_column text, p_value text); Type: COMMENT; Schema: public; Owner: -
--

COMMENT ON FUNCTION public.asset_mirror_fill(p_asset uuid, p_column text, p_value text) IS 'The if-absent counterpart of asset_mirror_write, for the upload-defaults pass: writes only when the column is still empty. Returns no row when something was already there, which is InsertAssetFieldValueIfAbsent''s zero-rows answer in the mirrored plane.';


--
-- Name: asset_mirror_read(uuid, text); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.asset_mirror_read(p_asset uuid, p_column text) RETURNS text
    LANGUAGE plpgsql STABLE
    AS $_$
DECLARE
    v text;
BEGIN
    IF p_asset IS NULL OR p_column IS NULL THEN
        RETURN NULL;
    END IF;
    EXECUTE format('SELECT %I FROM public.assets WHERE id = $1 AND deleted_at IS NULL', p_column)
        INTO v
        USING p_asset;
    RETURN v;
END;
$_$;


--
-- Name: FUNCTION asset_mirror_read(p_asset uuid, p_column text); Type: COMMENT; Schema: public; Owner: -
--

COMMENT ON FUNCTION public.asset_mirror_read(p_asset uuid, p_column text) IS 'Projects the column a mirrored field declares. Soft-deleted assets read NULL, which is exactly ListAssetFieldValues'' existing visibility rule for the row plane (ADR 0063/0064).';


--
-- Name: asset_mirror_write(uuid, text, text); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.asset_mirror_write(p_asset uuid, p_column text, p_value text) RETURNS TABLE(mirrored_value text, mirrored_at timestamp with time zone)
    LANGUAGE plpgsql
    AS $_$
BEGIN
    IF p_asset IS NULL OR p_column IS NULL THEN
        RETURN;
    END IF;
    -- The columns are NOT NULL DEFAULT '' — clearing a mirrored field is
    -- the empty string, never a NULL the column would reject.
    RETURN QUERY EXECUTE format(
        'UPDATE public.assets SET %I = $1, updated_at = now() '
        || 'WHERE id = $2 AND deleted_at IS NULL RETURNING %I, updated_at',
        p_column, p_column)
        USING coalesce(p_value, ''), p_asset;
END;
$_$;


--
-- Name: FUNCTION asset_mirror_write(p_asset uuid, p_column text, p_value text); Type: COMMENT; Schema: public; Owner: -
--

COMMENT ON FUNCTION public.asset_mirror_write(p_asset uuid, p_column text, p_value text) IS 'Writes the column a mirrored field declares, returning the persisted value and the row''s new updated_at. Returns no row when the asset is absent or soft-deleted, which the caller reports as 404.';


--
-- Name: asset_preservation_events_append_only(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.asset_preservation_events_append_only() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF TG_OP = 'INSERT' THEN
        -- A run snapshot is taken from a run that exists (the FK checks
        -- sweep_run_ref), never asserted on its own.
        IF NEW.sweep_run_id IS DISTINCT FROM NEW.sweep_run_ref THEN
            RAISE EXCEPTION 'asset_preservation_events: sweep_run_id must name an existing run (#1598)'
                USING ERRCODE = 'integrity_constraint_violation';
        END IF;
        RETURN NEW;
    END IF;
    IF TG_OP = 'UPDATE' THEN
        -- The one allowed change: the run row is gone and its ON DELETE
        -- SET NULL clears the live reference. Everything else, the
        -- snapshot included, stays as recorded.
        IF OLD.sweep_run_ref IS NOT NULL AND NEW.sweep_run_ref IS NULL
           AND (to_jsonb(NEW) - 'sweep_run_ref') = (to_jsonb(OLD) - 'sweep_run_ref')
           AND NOT EXISTS (SELECT 1 FROM public.storage_sweep_runs WHERE id = OLD.sweep_run_ref) THEN
            RETURN NEW;
        END IF;
        RAISE EXCEPTION 'asset_preservation_events is append-only (#1598)'
            USING ERRCODE = 'integrity_constraint_violation';
    END IF;
    -- A DELETE is allowed only as its asset goes (the cascade runs after
    -- the asset row is gone).
    IF EXISTS (SELECT 1 FROM public.assets WHERE id = OLD.asset_id) THEN
        RAISE EXCEPTION 'asset_preservation_events is append-only (#1598)'
            USING ERRCODE = 'integrity_constraint_violation';
    END IF;
    RETURN OLD;
END;
$$;


--
-- Name: asset_preservation_events_format_identification_check(); Type: FUNCTION; Schema: public; Owner: -
--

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


--
-- Name: asset_type_acl_sweep_on_role_delete(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.asset_type_acl_sweep_on_role_delete() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    DELETE FROM asset_type_acls
     WHERE principal_type = 'role' AND principal_id = OLD.id::text;
    RETURN OLD;
END;
$$;


--
-- Name: asset_type_acl_sweep_on_team_delete(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.asset_type_acl_sweep_on_team_delete() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    DELETE FROM asset_type_acls
     WHERE principal_type = 'team' AND principal_id = OLD.id::text;
    RETURN OLD;
END;
$$;


--
-- Name: asset_view_kind(bigint, text); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.asset_view_kind(asset_type bigint, file_extension text) RETURNS text
    LANGUAGE sql IMMUTABLE
    AS $$
SELECT CASE
            WHEN asset_type = 6 THEN 'archive'
            WHEN asset_type = 11 THEN 'audiobook'
            WHEN asset_type = 13 THEN 'sprite'
            ELSE COALESCE(CASE regexp_replace(lower(btrim(file_extension)), '^\.', '')
              WHEN 'epub' THEN 'ebook'
              WHEN 'm4b' THEN 'audiobook'
              WHEN 'aax' THEN 'audiobook'
              WHEN 'jpg' THEN 'image'
              WHEN 'jpeg' THEN 'image'
              WHEN 'png' THEN 'image'
              WHEN 'gif' THEN 'image'
              WHEN 'webp' THEN 'image'
              WHEN 'bmp' THEN 'image'
              WHEN 'tiff' THEN 'image'
              WHEN 'tif' THEN 'image'
              WHEN 'avif' THEN 'image'
              WHEN 'heic' THEN 'image'
              WHEN 'heif' THEN 'image'
              WHEN 'svg' THEN 'image'
              WHEN 'hdr' THEN 'image'
              WHEN 'exr' THEN 'image'
              WHEN 'pic' THEN 'image'
              WHEN 'cr2' THEN 'image'
              WHEN 'nef' THEN 'image'
              WHEN 'dng' THEN 'image'
              WHEN 'arw' THEN 'image'
              WHEN 'rw2' THEN 'image'
              WHEN 'eps' THEN 'image'
              WHEN 'ps' THEN 'image'
              WHEN 'psd' THEN 'image'
              WHEN 'psb' THEN 'image'
              WHEN 'mobi' THEN 'image'
              WHEN 'cbz' THEN 'image'
              WHEN 'cbr' THEN 'image'
              WHEN 'cb7' THEN 'image'
              WHEN 'mp4' THEN 'video'
              WHEN 'mov' THEN 'video'
              WHEN 'mkv' THEN 'video'
              WHEN 'webm' THEN 'video'
              WHEN 'avi' THEN 'video'
              WHEN 'wmv' THEN 'video'
              WHEN 'mpg' THEN 'video'
              WHEN 'mpeg' THEN 'video'
              WHEN '3gp' THEN 'video'
              WHEN 'flv' THEN 'video'
              WHEN 'm4v' THEN 'video'
              WHEN 'ts' THEN 'video'
              WHEN 'lrv' THEN 'video'
              WHEN 'insv' THEN 'video'
              WHEN 'mts' THEN 'video'
              WHEN 'm2ts' THEN 'video'
              WHEN 'vob' THEN 'video'
              WHEN 'f4v' THEN 'video'
              WHEN 'mxf' THEN 'video'
              WHEN 'mp3' THEN 'audio'
              WHEN 'wav' THEN 'audio'
              WHEN 'flac' THEN 'audio'
              WHEN 'ogg' THEN 'audio'
              WHEN 'oga' THEN 'audio'
              WHEN 'm4a' THEN 'audio'
              WHEN 'aac' THEN 'audio'
              WHEN 'opus' THEN 'audio'
              WHEN 'pdf' THEN 'pdf'
              WHEN 'ttf' THEN 'font'
              WHEN 'otf' THEN 'font'
              WHEN 'ttc' THEN 'font'
              WHEN 'otc' THEN 'font'
              WHEN 'woff' THEN 'font'
              WHEN 'woff2' THEN 'font'
              WHEN 'glb' THEN '3d'
              WHEN 'gltf' THEN '3d'
              WHEN 'obj' THEN '3d'
              WHEN 'fbx' THEN '3d'
              WHEN 'blend' THEN '3d'
              WHEN 'mview' THEN '3d'
              WHEN 'dae' THEN '3d'
              WHEN 'ply' THEN '3d'
              WHEN 'stl' THEN '3d'
              WHEN '3ds' THEN '3d'
              WHEN 'x3d' THEN '3d'
              WHEN 'wrl' THEN '3d'
              WHEN 'usd' THEN '3d'
              WHEN 'usda' THEN '3d'
              WHEN 'usdc' THEN '3d'
              WHEN 'usdz' THEN '3d'
              WHEN 'abc' THEN '3d'
              WHEN 'md2' THEN '3d'
              WHEN 'md3' THEN '3d'
              WHEN 'mdl' THEN '3d'
              WHEN 'ms3d' THEN '3d'
              WHEN 'mb' THEN '3d'
              WHEN 'ma' THEN '3d'
              WHEN 'max' THEN '3d'
              WHEN 'txt' THEN 'doc'
              WHEN 'log' THEN 'doc'
              WHEN 'csv' THEN 'doc'
              WHEN 'tsv' THEN 'doc'
              WHEN 'md' THEN 'doc'
              WHEN 'markdown' THEN 'doc'
              WHEN 'mdx' THEN 'doc'
              WHEN 'rst' THEN 'doc'
              WHEN 'adoc' THEN 'doc'
              WHEN 'org' THEN 'doc'
              WHEN 'json' THEN 'doc'
              WHEN 'jsonc' THEN 'doc'
              WHEN 'yaml' THEN 'doc'
              WHEN 'yml' THEN 'doc'
              WHEN 'toml' THEN 'doc'
              WHEN 'ini' THEN 'doc'
              WHEN 'cfg' THEN 'doc'
              WHEN 'conf' THEN 'doc'
              WHEN 'env' THEN 'doc'
              WHEN 'properties' THEN 'doc'
              WHEN 'sh' THEN 'doc'
              WHEN 'bash' THEN 'doc'
              WHEN 'zsh' THEN 'doc'
              WHEN 'fish' THEN 'doc'
              WHEN 'ps1' THEN 'doc'
              WHEN 'makefile' THEN 'doc'
              WHEN 'mk' THEN 'doc'
              WHEN 'dockerfile' THEN 'doc'
              WHEN 'gitignore' THEN 'doc'
              WHEN 'gitattributes' THEN 'doc'
              WHEN 'py' THEN 'doc'
              WHEN 'pyi' THEN 'doc'
              WHEN 'rb' THEN 'doc'
              WHEN 'lua' THEN 'doc'
              WHEN 'pl' THEN 'doc'
              WHEN 'pm' THEN 'doc'
              WHEN 'js' THEN 'doc'
              WHEN 'mjs' THEN 'doc'
              WHEN 'cjs' THEN 'doc'
              WHEN 'jsx' THEN 'doc'
              WHEN 'tsx' THEN 'doc'
              WHEN 'go' THEN 'doc'
              WHEN 'rs' THEN 'doc'
              WHEN 'java' THEN 'doc'
              WHEN 'kt' THEN 'doc'
              WHEN 'kts' THEN 'doc'
              WHEN 'scala' THEN 'doc'
              WHEN 'swift' THEN 'doc'
              WHEN 'dart' THEN 'doc'
              WHEN 'c' THEN 'doc'
              WHEN 'h' THEN 'doc'
              WHEN 'cpp' THEN 'doc'
              WHEN 'cc' THEN 'doc'
              WHEN 'cxx' THEN 'doc'
              WHEN 'hpp' THEN 'doc'
              WHEN 'hh' THEN 'doc'
              WHEN 'm' THEN 'doc'
              WHEN 'mm' THEN 'doc'
              WHEN 'cs' THEN 'doc'
              WHEN 'php' THEN 'doc'
              WHEN 'hs' THEN 'doc'
              WHEN 'erl' THEN 'doc'
              WHEN 'ex' THEN 'doc'
              WHEN 'exs' THEN 'doc'
              WHEN 'clj' THEN 'doc'
              WHEN 'cljs' THEN 'doc'
              WHEN 'edn' THEN 'doc'
              WHEN 'html' THEN 'doc'
              WHEN 'htm' THEN 'doc'
              WHEN 'css' THEN 'doc'
              WHEN 'scss' THEN 'doc'
              WHEN 'sass' THEN 'doc'
              WHEN 'less' THEN 'doc'
              WHEN 'vue' THEN 'doc'
              WHEN 'svelte' THEN 'doc'
              WHEN 'sql' THEN 'doc'
              WHEN 'graphql' THEN 'doc'
              WHEN 'gql' THEN 'doc'
              WHEN 'xml' THEN 'doc'
              WHEN 'plist' THEN 'doc'
              WHEN 'patch' THEN 'doc'
              WHEN 'diff' THEN 'doc'
              WHEN 'zip' THEN 'archive'
              WHEN 'jar' THEN 'archive'
              WHEN 'war' THEN 'archive'
              WHEN 'ear' THEN 'archive'
              WHEN 'apk' THEN 'archive'
              WHEN 'ipa' THEN 'archive'
              WHEN '7z' THEN 'archive'
              WHEN 'rar' THEN 'archive'
              WHEN 'tar' THEN 'archive'
              WHEN 'tgz' THEN 'archive'
              WHEN 'tbz2' THEN 'archive'
              WHEN 'txz' THEN 'archive'
            END, 'placeholder')
          END
$$;


--
-- Name: FUNCTION asset_view_kind(asset_type bigint, file_extension text); Type: COMMENT; Schema: public; Owner: -
--

COMMENT ON FUNCTION public.asset_view_kind(asset_type bigint, file_extension text) IS 'The SQL twin of viewkind.ForAsset (#1417, sprint 24): resolves an asset row to the badge kind its card draws, from asset_type and file_extension. The body is viewkind.KindSQL("") spliced verbatim by migration 00071 and pinned to the Go authority by two tests (a full-vocabulary oracle and a byte-equality drift guard). Change the vocabulary in app/internal/viewkind and cut a migration; never edit this body by hand. Consumed by rebuild_asset_search_text only; the two kind: filter arms render KindSQL inline.';


--
-- Name: asset_version_pin(text, uuid, bigint); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.asset_version_pin(p_hash text, p_version uuid, p_size bigint) RETURNS void
    LANGUAGE plpgsql
    AS $$
DECLARE
    v_size bigint;
BEGIN
    SELECT size_bytes INTO v_size FROM public.storage_objects WHERE hash = p_hash FOR UPDATE;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'asset version %: storage object % does not exist (#1596)', p_version, p_hash
            USING ERRCODE = 'foreign_key_violation';
    END IF;
    IF p_size IS NOT NULL AND v_size <> p_size THEN
        RAISE EXCEPTION 'asset version %: storage object % is % bytes, not % (#1596)', p_version, p_hash, v_size, p_size
            USING ERRCODE = 'integrity_constraint_violation';
    END IF;
    UPDATE public.storage_objects SET gc_eligible_at = NULL WHERE hash = p_hash;
    INSERT INTO public.storage_pins (object_hash, pin_subject_type, pin_subject_id)
    VALUES (p_hash, 'asset_version', p_version::text)
    ON CONFLICT (object_hash, pin_subject_type, pin_subject_id) DO NOTHING;
END;
$$;


--
-- Name: asset_version_create(uuid, uuid, bigint, uuid, text, text, text, text, text, bigint); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.asset_version_create(p_asset uuid, p_version uuid, p_number bigint, p_predecessor uuid, p_origin text,
                                            p_hash text, p_extension text, p_basename text, p_basename_source text,
                                            p_by bigint) RETURNS void
    LANGUAGE plpgsql
    AS $$
DECLARE
    v_size bigint;
    v_type text;
BEGIN
    SELECT size_bytes, content_type INTO v_size, v_type FROM public.storage_objects WHERE hash = p_hash FOR UPDATE;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'asset %: storage object % does not exist (#1596)', p_asset, p_hash
            USING ERRCODE = 'foreign_key_violation';
    END IF;
    INSERT INTO public.asset_versions (id, asset_id, number, predecessor_id, origin, created_by_user_ref,
                                       original_hash, original_size_bytes, original_media_type, original_extension,
                                       original_basename, original_basename_source)
    VALUES (p_version, p_asset, p_number, p_predecessor, p_origin, p_by,
            p_hash, v_size, v_type, p_extension, p_basename, COALESCE(p_basename_source, 'unknown'));
END;
$$;


--
-- Name: asset_versions_insert_check(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.asset_versions_insert_check() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
DECLARE
    prev record;
BEGIN
    IF NEW.sealed_xid IS NOT NULL OR NEW.sealed_at IS NOT NULL OR NEW.announced_at IS NOT NULL THEN
        RAISE EXCEPTION 'asset version %: a version is created as a draft (#1596)', NEW.id
            USING ERRCODE = 'integrity_constraint_violation';
    END IF;
    IF EXISTS (SELECT 1 FROM public.assets WHERE id = NEW.asset_id AND origin_server_id IS NOT NULL) THEN
        RAISE EXCEPTION 'asset %: remote assets are versioned by their origin, not here (#1596)', NEW.asset_id
            USING ERRCODE = 'integrity_constraint_violation';
    END IF;
    -- Serialise chain growth per asset.
    PERFORM 1 FROM public.assets WHERE id = NEW.asset_id FOR UPDATE;
    IF NEW.number = 1 THEN
        IF EXISTS (SELECT 1 FROM public.asset_versions WHERE asset_id = NEW.asset_id) THEN
            RAISE EXCEPTION 'asset %: already has a version 1 (#1596)', NEW.asset_id
                USING ERRCODE = 'integrity_constraint_violation';
        END IF;
        RETURN NEW;
    END IF;
    SELECT number, original_hash INTO prev FROM public.asset_versions
     WHERE id = NEW.predecessor_id AND asset_id = NEW.asset_id;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'asset version %: predecessor % is not a version of asset % (#1596)', NEW.id, NEW.predecessor_id, NEW.asset_id
            USING ERRCODE = 'integrity_constraint_violation';
    END IF;
    IF prev.number <> NEW.number - 1
       OR EXISTS (SELECT 1 FROM public.asset_versions WHERE asset_id = NEW.asset_id AND number > prev.number) THEN
        RAISE EXCEPTION 'asset version %: number % must follow the asset''s latest version (#1596)', NEW.id, NEW.number
            USING ERRCODE = 'integrity_constraint_violation';
    END IF;
    IF NEW.origin = 'rendition' AND NEW.original_hash <> prev.original_hash THEN
        RAISE EXCEPTION 'asset version %: a rendition keeps its predecessor''s original (#1596)', NEW.id
            USING ERRCODE = 'integrity_constraint_violation';
    END IF;
    RETURN NEW;
END;
$$;


--
-- Name: asset_versions_after_insert(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.asset_versions_after_insert() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    PERFORM public.asset_version_pin(NEW.original_hash, NEW.id, NEW.original_size_bytes);
    RETURN NULL;
END;
$$;


--
-- Name: asset_version_require_pinned(uuid); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.asset_version_require_pinned(p_version uuid) RETURNS void
    LANGUAGE plpgsql
    AS $$
DECLARE
    v_hash text;
BEGIN
    SELECT h.hash INTO v_hash
      FROM public.asset_versions v
      CROSS JOIN LATERAL (SELECT v.original_hash AS hash
                          UNION
                          SELECT f.object_hash FROM public.asset_version_files f WHERE f.version_id = v.id) h
     WHERE v.id = p_version
       AND NOT EXISTS (SELECT 1 FROM public.storage_pins p
                        WHERE p.object_hash = h.hash AND p.pin_subject_type = 'asset_version'
                          AND p.pin_subject_id = v.id::text)
     LIMIT 1;
    IF FOUND THEN
        RAISE EXCEPTION 'asset version %: storage object % is not pinned to it (#1596)', p_version, v_hash
            USING ERRCODE = 'integrity_constraint_violation';
    END IF;
END;
$$;


--
-- Name: asset_versions_update_check(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.asset_versions_update_check() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF (to_jsonb(NEW) - 'sealed_xid' - 'sealed_at' - 'announced_at')
       IS DISTINCT FROM (to_jsonb(OLD) - 'sealed_xid' - 'sealed_at' - 'announced_at') THEN
        RAISE EXCEPTION 'asset version %: a version is immutable (#1596)', OLD.id
            USING ERRCODE = 'integrity_constraint_violation';
    END IF;
    IF NEW.sealed_xid IS DISTINCT FROM OLD.sealed_xid
       AND (OLD.sealed_xid IS NOT NULL OR NEW.sealed_xid IS DISTINCT FROM pg_current_xact_id()) THEN
        RAISE EXCEPTION 'asset version %: only the sealing transaction may claim it, once (#1596)', OLD.id
            USING ERRCODE = 'integrity_constraint_violation';
    END IF;
    IF NEW.sealed_at IS DISTINCT FROM OLD.sealed_at THEN
        IF OLD.sealed_at IS NOT NULL OR NEW.sealed_at IS NULL OR NEW.sealed_xid IS DISTINCT FROM pg_current_xact_id() THEN
            RAISE EXCEPTION 'asset version %: only the transaction that claimed it may seal it, once (#1596)', OLD.id
                USING ERRCODE = 'integrity_constraint_violation';
        END IF;
        IF NOT EXISTS (SELECT 1 FROM public.asset_version_files WHERE version_id = OLD.id AND role = 'original') THEN
            RAISE EXCEPTION 'asset version %: a sealed file set includes its original (#1596)', OLD.id
                USING ERRCODE = 'integrity_constraint_violation';
        END IF;
        -- Only the latest version is sealed (#1575), checked under the
        -- asset row lock version creation takes (see the file header).
        PERFORM 1 FROM public.assets WHERE id = OLD.asset_id FOR UPDATE;
        IF EXISTS (SELECT 1 FROM public.asset_versions WHERE asset_id = OLD.asset_id AND number > OLD.number) THEN
            RAISE EXCEPTION 'asset version %: a later version exists; only the latest version is sealed (#1575)', OLD.id
                USING ERRCODE = 'integrity_constraint_violation';
        END IF;
    END IF;
    IF NEW.announced_at IS DISTINCT FROM OLD.announced_at AND (OLD.announced_at IS NOT NULL OR NEW.sealed_at IS NULL) THEN
        RAISE EXCEPTION 'asset version %: only a sealed version is announced, once (#1596)', OLD.id
            USING ERRCODE = 'integrity_constraint_violation';
    END IF;
    RETURN NEW;
END;
$$;


--
-- Name: asset_versions_delete_check(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.asset_versions_delete_check() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF EXISTS (SELECT 1 FROM public.assets WHERE id = OLD.asset_id) THEN
        RAISE EXCEPTION 'asset version %: versions are removed only with their asset (#1596)', OLD.id
            USING ERRCODE = 'integrity_constraint_violation';
    END IF;
    RETURN OLD;
END;
$$;


--
-- Name: asset_version_release_pins(text[]); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.asset_version_release_pins(p_version_ids text[]) RETURNS void
    LANGUAGE plpgsql
    AS $$
DECLARE
    v_grace interval := COALESCE(NULLIF(current_setting('aa.storage_gc_grace', true), '')::interval, interval '24 hours');
    v_hashes text[];
BEGIN
    -- The order every pin writer uses: lock the object rows first (in
    -- hash order, so concurrent releases cannot deadlock), then change
    -- the pin rows, then decide GC in a separate statement. A transaction
    -- pinning one of these objects holds its lock until it commits; the
    -- final UPDATE then runs with a fresh snapshot and sees that pin. A
    -- single UPDATE ... NOT EXISTS would re-check the row after waiting,
    -- but with its old snapshot, and schedule a just-pinned object.
    SELECT array_agg(DISTINCT object_hash ORDER BY object_hash) INTO v_hashes
      FROM public.storage_pins
     WHERE pin_subject_type = 'asset_version' AND pin_subject_id = ANY (p_version_ids);
    IF v_hashes IS NULL THEN
        RETURN;
    END IF;
    PERFORM 1 FROM public.storage_objects WHERE hash = ANY (v_hashes) ORDER BY hash FOR UPDATE;
    DELETE FROM public.storage_pins
     WHERE pin_subject_type = 'asset_version' AND pin_subject_id = ANY (p_version_ids);
    UPDATE public.storage_objects o
       SET gc_eligible_at = now() + v_grace
     WHERE o.hash = ANY (v_hashes)
       AND NOT EXISTS (SELECT 1 FROM public.storage_pins p WHERE p.object_hash = o.hash);
END;
$$;


--
-- Name: asset_versions_after_delete(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.asset_versions_after_delete() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    PERFORM public.asset_version_release_pins(ARRAY[OLD.id::text]);
    RETURN NULL;
END;
$$;


--
-- Name: asset_versions_after_truncate(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.asset_versions_after_truncate() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    PERFORM public.asset_version_release_pins(ARRAY(
        SELECT p.pin_subject_id FROM public.storage_pins p
         WHERE p.pin_subject_type = 'asset_version'
           AND NOT EXISTS (SELECT 1 FROM public.asset_versions v WHERE v.id::text = p.pin_subject_id)));
    RETURN NULL;
END;
$$;


--
-- Name: asset_versions_commit_check(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.asset_versions_commit_check() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        IF EXISTS (SELECT 1 FROM public.storage_pins WHERE pin_subject_type = 'asset_version' AND pin_subject_id = OLD.id::text)
           AND NOT EXISTS (SELECT 1 FROM public.asset_versions WHERE id = OLD.id) THEN
            RAISE EXCEPTION 'asset version %: removed with its pins still in place (#1596)', OLD.id
                USING ERRCODE = 'integrity_constraint_violation';
        END IF;
        RETURN NULL;
    END IF;
    IF EXISTS (SELECT 1 FROM public.asset_versions WHERE id = NEW.id AND sealed_xid IS NOT NULL AND sealed_at IS NULL) THEN
        RAISE EXCEPTION 'asset version %: claimed for sealing but not sealed in the same transaction (#1596)', NEW.id
            USING ERRCODE = 'integrity_constraint_violation';
    END IF;
    PERFORM public.asset_version_require_pinned(NEW.id);
    RETURN NULL;
END;
$$;


--
-- Name: asset_version_files_write_check(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.asset_version_files_write_check() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
DECLARE
    v record;
BEGIN
    IF TG_OP = 'UPDATE' THEN
        RAISE EXCEPTION 'asset version file: a file set is immutable (#1596)'
            USING ERRCODE = 'integrity_constraint_violation';
    END IF;
    IF TG_OP = 'DELETE' THEN
        IF EXISTS (SELECT 1 FROM public.asset_versions WHERE id = OLD.version_id) THEN
            RAISE EXCEPTION 'asset version %: a file set is immutable (#1596)', OLD.version_id
                USING ERRCODE = 'integrity_constraint_violation';
        END IF;
        RETURN OLD;
    END IF;
    SELECT sealed_xid, sealed_at, original_hash, original_size_bytes INTO v
      FROM public.asset_versions WHERE id = NEW.version_id FOR UPDATE;
    IF v.sealed_at IS NOT NULL THEN
        RAISE EXCEPTION 'asset version %: sealed; its file set cannot change (#1596)', NEW.version_id
            USING ERRCODE = 'integrity_constraint_violation';
    END IF;
    IF v.sealed_xid IS DISTINCT FROM pg_current_xact_id() THEN
        RAISE EXCEPTION 'asset version %: files are written only by asset_version_seal() in the sealing transaction (#1596)', NEW.version_id
            USING ERRCODE = 'integrity_constraint_violation';
    END IF;
    IF NEW.role = 'original' THEN
        IF NEW.object_hash <> v.original_hash OR NEW.size_bytes <> v.original_size_bytes THEN
            RAISE EXCEPTION 'asset version %: the original file is the version''s own original (#1596)', NEW.version_id
                USING ERRCODE = 'integrity_constraint_violation';
        END IF;
    ELSE
        PERFORM public.asset_version_copy_check(NEW.version_id, NEW.role, NEW.object_hash, NEW.size_bytes,
                                                NEW.derived_from_hash, NEW.derived_variant_key);
    END IF;
    PERFORM public.asset_version_pin(NEW.object_hash, NEW.version_id, NEW.size_bytes);
    RETURN NEW;
END;
$$;


--
-- Name: asset_version_copy_check(uuid, text, text, bigint, text, text); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.asset_version_copy_check(p_version uuid, p_role text, p_hash text, p_size bigint,
                                                p_from text, p_key text) RETURNS void
    LANGUAGE plpgsql
    AS $$
DECLARE
    v record;
    o record;
BEGIN
    SELECT asset_id, number, original_hash INTO v FROM public.asset_versions WHERE id = p_version;
    IF p_role NOT IN ('preview', 'access') THEN
        RAISE EXCEPTION 'asset version %: % is not an access role (#1596)', p_version, p_role
            USING ERRCODE = 'integrity_constraint_violation';
    END IF;
    IF p_from IS DISTINCT FROM v.original_hash OR p_key IS NULL THEN
        RAISE EXCEPTION 'asset version %: an access copy is a named derivative of the version''s own original (#1596)', p_version
            USING ERRCODE = 'integrity_constraint_violation';
    END IF;
    SELECT so.size_bytes AS object_size, sv.fixity_status, sv.content_sha256, sv.content_size_bytes INTO o
      FROM public.storage_objects so
      LEFT JOIN public.storage_variants sv ON sv.object_hash = so.hash AND sv.variant_key = 'original'
     WHERE so.hash = p_hash;
    IF NOT FOUND OR o.object_size <> p_size OR o.fixity_status IS DISTINCT FROM 'verified'
       OR o.content_sha256 IS DISTINCT FROM p_hash OR o.content_size_bytes IS DISTINCT FROM p_size THEN
        RAISE EXCEPTION 'asset version %: access copy % is not a verified object of its own (#1596)', p_version, p_hash
            USING ERRCODE = 'integrity_constraint_violation';
    END IF;
    IF NOT EXISTS (SELECT 1 FROM public.storage_variant_digest_history
                    WHERE object_hash = v.original_hash AND variant_key = p_key
                      AND content_sha256 = p_hash AND content_size_bytes = p_size) THEN
        RAISE EXCEPTION 'asset version %: access copy % has no recorded provenance as variant % of this original (#1596)', p_version, p_hash, p_key
            USING ERRCODE = 'integrity_constraint_violation';
    END IF;
    IF NOT EXISTS (SELECT 1 FROM public.storage_pins
                    WHERE object_hash = p_hash AND pin_subject_type = 'version_promote')
       AND NOT EXISTS (SELECT 1 FROM public.asset_version_files f
                         JOIN public.asset_versions pv ON pv.id = f.version_id
                        WHERE pv.asset_id = v.asset_id AND pv.number < v.number AND pv.sealed_at IS NOT NULL
                          AND f.role = p_role AND f.object_hash = p_hash) THEN
        RAISE EXCEPTION 'asset version %: access copy % is neither a held promotion nor carried forward from an earlier version (#1596)', p_version, p_hash
            USING ERRCODE = 'integrity_constraint_violation';
    END IF;
END;
$$;


--
-- Name: asset_access_candidate_key(text); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.asset_access_candidate_key(p_key text) RETURNS boolean
    LANGUAGE sql IMMUTABLE
    AS $$
    SELECT p_key ~ '^[a-z0-9][a-z0-9_-]{0,63}$'
       AND p_key <> ALL (ARRAY['original', 'poster', 'cover', 'embedded-preview', 'iso']);
$$;


--
-- Name: asset_version_files_commit_check(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.asset_version_files_commit_check() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    PERFORM public.asset_version_require_pinned(NEW.version_id);
    RETURN NULL;
END;
$$;


--
-- Name: storage_pins_version_commit_check(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.storage_pins_version_commit_check() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF OLD.pin_subject_id ~ '^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$' THEN
        PERFORM public.asset_version_require_pinned(OLD.pin_subject_id::uuid);
    END IF;
    RETURN NULL;
END;
$$;


--
-- Name: storage_pins_after_truncate(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.storage_pins_after_truncate() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF EXISTS (SELECT 1 FROM public.asset_versions) THEN
        RAISE EXCEPTION 'storage_pins: cannot be truncated while asset versions exist (#1596)'
            USING ERRCODE = 'integrity_constraint_violation';
    END IF;
    RETURN NULL;
END;
$$;


--
-- Name: asset_version_seal(uuid, jsonb); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.asset_version_seal(p_version uuid, p_access jsonb DEFAULT '[]'::jsonb) RETURNS void
    LANGUAGE plpgsql
    AS $$
DECLARE
    v_asset uuid;
    v record;
    e jsonb;
BEGIN
    -- The asset row first (the order version creation uses), then the
    -- version row.
    SELECT asset_id INTO v_asset FROM public.asset_versions WHERE id = p_version;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'asset version % does not exist (#1596)', p_version USING ERRCODE = 'no_data_found';
    END IF;
    PERFORM 1 FROM public.assets WHERE id = v_asset FOR UPDATE;
    SELECT id, number, sealed_at, original_hash, original_size_bytes, original_media_type INTO v
      FROM public.asset_versions WHERE id = p_version FOR UPDATE;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'asset version % does not exist (#1596)', p_version USING ERRCODE = 'no_data_found';
    END IF;
    IF v.sealed_at IS NOT NULL THEN
        RAISE EXCEPTION 'asset version %: already sealed (#1596)', p_version USING ERRCODE = 'integrity_constraint_violation';
    END IF;
    IF EXISTS (SELECT 1 FROM public.asset_versions WHERE asset_id = v_asset AND number > v.number) THEN
        RAISE EXCEPTION 'asset version %: a later version exists; only the latest version is sealed (#1575)', p_version
            USING ERRCODE = 'integrity_constraint_violation';
    END IF;
    IF NOT EXISTS (SELECT 1 FROM public.storage_variants
                    WHERE object_hash = v.original_hash AND variant_key = 'original' AND fixity_status = 'verified'
                      AND content_sha256 = v.original_hash AND content_size_bytes = v.original_size_bytes) THEN
        RAISE EXCEPTION 'asset version %: the original''s stored bytes are not verified (#1596)', p_version
            USING ERRCODE = 'integrity_constraint_violation';
    END IF;
    IF p_access IS NOT NULL AND jsonb_typeof(p_access) <> 'array' THEN
        RAISE EXCEPTION 'asset version %: access entries are an array (#1596)', p_version
            USING ERRCODE = 'invalid_parameter_value';
    END IF;
    UPDATE public.asset_versions SET sealed_xid = pg_current_xact_id() WHERE id = p_version;
    INSERT INTO public.asset_version_files (version_id, role, object_hash, size_bytes, media_type)
    VALUES (p_version, 'original', v.original_hash, v.original_size_bytes, v.original_media_type);
    FOR e IN SELECT * FROM jsonb_array_elements(COALESCE(p_access, '[]'::jsonb)) LOOP
        INSERT INTO public.asset_version_files (version_id, role, object_hash, size_bytes, media_type, derived_from_hash, derived_variant_key)
        VALUES (p_version, e->>'role', e->>'object_hash', (e->>'size_bytes')::bigint, e->>'media_type',
                e->>'derived_from_hash', e->>'derived_variant_key');
    END LOOP;
    UPDATE public.asset_versions SET sealed_at = now() WHERE id = p_version;
END;
$$;


--
-- Name: asset_version_reconcile_enqueue(text); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.asset_version_reconcile_enqueue(p_hash text) RETURNS void
    LANGUAGE plpgsql
    AS $$
DECLARE
    k text;
    running uuid;
    i int := 0;
BEGIN
    IF p_hash IS NULL THEN
        RETURN;
    END IF;
    k := 'version-reconcile:' || p_hash;
    LOOP
        SELECT id INTO running FROM public.jobs
         WHERE type = 'asset.version_reconcile' AND idempotency_key = k AND status = 'running'
         LIMIT 1;
        EXIT WHEN running IS NULL OR i >= 8;
        k := k || ':after:' || running::text;
        i := i + 1;
    END LOOP;
    INSERT INTO public.jobs (type, payload, priority, idempotency_key)
    VALUES ('asset.version_reconcile', jsonb_build_object('object_hash', p_hash), 200, k)
    ON CONFLICT (type, idempotency_key)
       WHERE ((idempotency_key IS NOT NULL) AND (status = ANY (ARRAY['pending'::text, 'running'::text])))
    DO NOTHING;
END;
$$;


--
-- Name: storage_variants_recorded(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.storage_variants_recorded() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF NEW.variant_key = 'original' OR NEW.fixity_status <> 'verified' OR NEW.content_sha256 IS NULL
       OR NOT public.asset_access_candidate_key(NEW.variant_key) THEN
        RETURN NULL;
    END IF;
    IF TG_OP = 'UPDATE' AND OLD.fixity_status = 'verified' AND OLD.content_sha256 IS NOT DISTINCT FROM NEW.content_sha256
       AND OLD.generation = NEW.generation THEN
        RETURN NULL;
    END IF;
    INSERT INTO public.storage_variant_digest_history (object_hash, variant_key, generation, content_sha256, content_size_bytes)
    VALUES (NEW.object_hash, NEW.variant_key, NEW.generation, NEW.content_sha256, NEW.content_size_bytes)
    ON CONFLICT (object_hash, variant_key, generation) DO NOTHING;
    IF NOT EXISTS (SELECT 1 FROM public.jobs
                    WHERE type LIKE 'preview.%' AND status IN ('pending', 'running')
                      AND payload->>'file_hash' = NEW.object_hash) THEN
        PERFORM public.asset_version_reconcile_enqueue(NEW.object_hash);
    END IF;
    RETURN NULL;
END;
$$;


--
-- Name: storage_variant_digest_history_guard(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.storage_variant_digest_history_guard() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF TG_OP <> 'INSERT' THEN
        RAISE EXCEPTION 'storage variant digest history is immutable (#1596)'
            USING ERRCODE = 'integrity_constraint_violation';
    END IF;
    IF NOT EXISTS (SELECT 1 FROM public.storage_variants
                    WHERE object_hash = NEW.object_hash AND variant_key = NEW.variant_key AND generation = NEW.generation
                      AND fixity_status = 'verified' AND content_sha256 = NEW.content_sha256
                      AND content_size_bytes = NEW.content_size_bytes) THEN
        RAISE EXCEPTION 'storage variant digest history: %/% generation % is not a verified variant row with that digest (#1596)',
            NEW.object_hash, NEW.variant_key, NEW.generation
            USING ERRCODE = 'integrity_constraint_violation';
    END IF;
    RETURN NEW;
END;
$$;


--
-- Name: assets_version_assign(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.assets_version_assign() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF NEW.current_version_id IS NOT NULL THEN
        RAISE EXCEPTION 'asset %: current_version_id is set by the version machinery (#1596)', NEW.id
            USING ERRCODE = 'integrity_constraint_violation';
    END IF;
    IF NEW.origin_server_id IS NULL AND NEW.file_hash IS NOT NULL THEN
        NEW.current_version_id := gen_random_uuid();
    END IF;
    RETURN NEW;
END;
$$;


--
-- Name: assets_version_one(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.assets_version_one() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF NEW.current_version_id IS NOT NULL THEN
        PERFORM public.asset_version_create(NEW.id, NEW.current_version_id, 1, NULL, 'ingest', NEW.file_hash, NEW.file_extension,
                                            NEW.original_basename, NEW.original_basename_source, NEW.owner_user_ref);
        IF NEW.processing_status IN ('ready', 'failed') THEN
            PERFORM public.asset_version_reconcile_enqueue(NEW.file_hash);
        END IF;
    END IF;
    RETURN NULL;
END;
$$;


--
-- Name: assets_version_terminal(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.assets_version_terminal() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF NEW.origin_server_id IS NULL AND NEW.file_hash IS NOT NULL AND NEW.processing_status IN ('ready', 'failed') THEN
        PERFORM public.asset_version_reconcile_enqueue(NEW.file_hash);
    END IF;
    RETURN NULL;
END;
$$;


--
-- Name: assets_version_guard(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.assets_version_guard() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
DECLARE
    nv record;
    old_number bigint;
BEGIN
    IF NEW.file_hash IS NOT DISTINCT FROM OLD.file_hash
       AND NEW.current_version_id IS NOT DISTINCT FROM OLD.current_version_id
       AND NEW.origin_server_id IS NOT DISTINCT FROM OLD.origin_server_id THEN
        RETURN NEW;
    END IF;
    IF NEW.origin_server_id IS NOT NULL THEN
        IF NEW.current_version_id IS NOT NULL OR OLD.current_version_id IS NOT NULL THEN
            RAISE EXCEPTION 'asset %: a versioned local asset cannot become remote (#1596)', NEW.id
                USING ERRCODE = 'integrity_constraint_violation';
        END IF;
        RETURN NEW;
    END IF;
    IF NEW.current_version_id IS NULL THEN
        RAISE EXCEPTION 'asset %: file_hash is changed only by creating a new version (#1596)', NEW.id
            USING ERRCODE = 'integrity_constraint_violation';
    END IF;
    SELECT number, original_hash INTO nv FROM public.asset_versions WHERE id = NEW.current_version_id AND asset_id = NEW.id;
    IF NOT FOUND OR nv.original_hash IS DISTINCT FROM NEW.file_hash THEN
        RAISE EXCEPTION 'asset %: file_hash is changed only by creating a new version (#1596)', NEW.id
            USING ERRCODE = 'integrity_constraint_violation';
    END IF;
    IF OLD.current_version_id IS NOT NULL THEN
        SELECT number INTO old_number FROM public.asset_versions WHERE id = OLD.current_version_id;
        IF nv.number <= old_number THEN
            RAISE EXCEPTION 'asset %: the current version only moves forward (#1596)', NEW.id
                USING ERRCODE = 'integrity_constraint_violation';
        END IF;
    END IF;
    RETURN NEW;
END;
$$;


--
-- Name: assets_version_commit_check(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.assets_version_commit_check() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
DECLARE
    a record;
BEGIN
    SELECT id, file_hash, origin_server_id, current_version_id INTO a FROM public.assets WHERE id = NEW.id;
    IF NOT FOUND OR a.origin_server_id IS NOT NULL THEN
        RETURN NULL;
    END IF;
    IF (a.file_hash IS NULL) <> (a.current_version_id IS NULL) THEN
        RAISE EXCEPTION 'asset %: a local asset has a current version exactly when it has bytes (#1596)', a.id
            USING ERRCODE = 'integrity_constraint_violation';
    END IF;
    IF a.current_version_id IS NOT NULL AND NOT EXISTS (
        SELECT 1 FROM public.asset_versions WHERE id = a.current_version_id AND asset_id = a.id AND original_hash = a.file_hash) THEN
        RAISE EXCEPTION 'asset %: its bytes are not its current version''s original (#1596)', a.id
            USING ERRCODE = 'integrity_constraint_violation';
    END IF;
    RETURN NULL;
END;
$$;


--
-- Name: assets_ai_provenance_sync(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.assets_ai_provenance_sync() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
DECLARE
    r record;
BEGIN
    IF NEW.ai_provenance IS NOT DISTINCT FROM OLD.ai_provenance
       AND (NEW.deleted_at IS NULL) IS NOT DISTINCT FROM (OLD.deleted_at IS NULL) THEN
        RETURN NULL;
    END IF;
    FOR r IN
        SELECT post_id FROM public.post_assets WHERE asset_id = NEW.id
        UNION
        SELECT id AS post_id FROM public.posts
         WHERE cover_asset_id = NEW.id
            OR cover_thumbnail_asset_id = NEW.id
    LOOP
        PERFORM public.recompute_post_ai_provenance(r.post_id);
    END LOOP;
    RETURN NULL;
END;
$$;


--
-- Name: assets_mature_sync(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.assets_mature_sync() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
DECLARE
    r record;
BEGIN
    IF NEW.mature IS NOT DISTINCT FROM OLD.mature
       AND (NEW.deleted_at IS NULL) IS NOT DISTINCT FROM (OLD.deleted_at IS NULL) THEN
        RETURN NULL;
    END IF;
    FOR r IN
        SELECT post_id FROM public.post_assets WHERE asset_id = NEW.id
        UNION
        SELECT id AS post_id FROM public.posts
         WHERE cover_asset_id = NEW.id
            OR cover_thumbnail_asset_id = NEW.id
    LOOP
        PERFORM public.recompute_post_mature(r.post_id);
    END LOOP;
    RETURN NULL;
END;
$$;


--
-- Name: assets_original_basename_write_once(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.assets_original_basename_write_once() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF NEW.original_basename IS DISTINCT FROM OLD.original_basename
       OR NEW.original_basename_source IS DISTINCT FROM OLD.original_basename_source THEN
        RAISE EXCEPTION 'assets.original_basename and original_basename_source are write-once (#1595)'
            USING ERRCODE = 'integrity_constraint_violation';
    END IF;
    RETURN NEW;
END;
$$;


--
-- Name: collections_search_text_trigger(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.collections_search_text_trigger() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN PERFORM rebuild_collection_search_text(NEW.id); RETURN NEW; END;
$$;


--
-- Name: comments_after_delete(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.comments_after_delete() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    -- Only decrement for comments that were live; soft-deleted ones
    -- were already decremented when soft-deleted.
    IF OLD.deleted_at IS NULL THEN
        IF OLD.target_kind = 'post' THEN
            UPDATE posts SET comment_count = GREATEST(comment_count - 1, 0) WHERE id = OLD.target_id;
        END IF;
    END IF;
    RETURN OLD;
END;
$$;


--
-- Name: comments_after_insert(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.comments_after_insert() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF NEW.target_kind = 'post' THEN
        UPDATE posts SET comment_count = comment_count + 1 WHERE id = NEW.target_id;
    END IF;
    -- asset/collection comment counters land with the columns themselves.
    RETURN NEW;
END;
$$;


--
-- Name: comments_after_update(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.comments_after_update() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    -- Transitioned from live to soft-deleted.
    IF OLD.deleted_at IS NULL AND NEW.deleted_at IS NOT NULL THEN
        IF NEW.target_kind = 'post' THEN
            UPDATE posts SET comment_count = GREATEST(comment_count - 1, 0) WHERE id = NEW.target_id;
        END IF;
    -- Transitioned the other way (un-delete) — unlikely in MVP but safe.
    ELSIF OLD.deleted_at IS NOT NULL AND NEW.deleted_at IS NULL THEN
        IF NEW.target_kind = 'post' THEN
            UPDATE posts SET comment_count = comment_count + 1 WHERE id = NEW.target_id;
        END IF;
    END IF;
    RETURN NEW;
END;
$$;


--
-- Name: federation_asset_annotation_changes_append_only(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.federation_asset_annotation_changes_append_only() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    RAISE EXCEPTION 'remote annotation change %: the lifecycle ledger is append-only (#1578)', OLD.id
        USING ERRCODE = 'integrity_constraint_violation';
END;
$$;


--
-- Name: federation_asset_annotations_immutable(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.federation_asset_annotations_immutable() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    RAISE EXCEPTION 'remote annotation %: a received annotation is immutable (#1578)', OLD.id
        USING ERRCODE = 'integrity_constraint_violation';
END;
$$;


--
-- Name: federation_dispatch_notify(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.federation_dispatch_notify() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    PERFORM pg_notify('federation_dispatch_pending', NEW.id::text);
    RETURN NEW;
END;
$$;


--
-- Name: federation_dispatch_work_schedule(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.federation_dispatch_work_schedule() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    INSERT INTO public.federation_dispatch_work (activity_id, activity_created_at) VALUES (NEW.id, NEW.created_at);
    RETURN NULL;
END;
$$;


--
-- Name: federation_field_mapping_approvals_history(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.federation_field_mapping_approvals_history() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    -- What was decided never changes.
    IF NEW.id IS DISTINCT FROM OLD.id OR NEW.peer_id IS DISTINCT FROM OLD.peer_id
       OR NEW.field_code IS DISTINCT FROM OLD.field_code OR NEW.local_field_id IS DISTINCT FROM OLD.local_field_id
       OR NEW.source_definition IS DISTINCT FROM OLD.source_definition OR NEW.source_digest IS DISTINCT FROM OLD.source_digest
       OR NEW.receipt_id IS DISTINCT FROM OLD.receipt_id OR NEW.receipt_ordinal IS DISTINCT FROM OLD.receipt_ordinal
       OR NEW.approved_at IS DISTINCT FROM OLD.approved_at OR NEW.predecessor_id IS DISTINCT FROM OLD.predecessor_id
       OR (NEW.approved_by_user_ref IS DISTINCT FROM OLD.approved_by_user_ref AND NEW.approved_by_user_ref IS NOT NULL) THEN
        RAISE EXCEPTION 'field mapping approval %: only its end is recorded (#1776)', OLD.id
            USING ERRCODE = 'integrity_constraint_violation';
    END IF;
    -- An ended approval never changes again; a removed account only clears
    -- its reference (the user foreign keys' SET NULL).
    IF OLD.state <> 'active' AND (NEW.state IS DISTINCT FROM OLD.state OR NEW.ended_at IS DISTINCT FROM OLD.ended_at
       OR (NEW.ended_by_user_ref IS DISTINCT FROM OLD.ended_by_user_ref AND NEW.ended_by_user_ref IS NOT NULL)) THEN
        RAISE EXCEPTION 'field mapping approval %: an ended approval never changes (#1776)', OLD.id
            USING ERRCODE = 'integrity_constraint_violation';
    END IF;
    RETURN NEW;
END;
$$;


--
-- Name: federation_fields_asset_changed(); Type: FUNCTION; Schema: public; Owner: -
--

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


--
-- Name: federation_fields_carryable(); Type: FUNCTION; Schema: public; Owner: -
--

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


--
-- Name: federation_fields_definition_changed(); Type: FUNCTION; Schema: public; Owner: -
--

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


--
-- Name: federation_fields_opted_in(uuid); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.federation_fields_opted_in(f uuid) RETURNS boolean
    LANGUAGE plpgsql
    AS $$
BEGIN
    PERFORM pg_advisory_xact_lock_shared(17760, hashtext(f::text));
    RETURN EXISTS (SELECT 1 FROM public.federation_field_value_sharing s WHERE s.field_id = f);
END;
$$;


--
-- Name: federation_fields_peer_carryable(); Type: FUNCTION; Schema: public; Owner: -
--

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


--
-- Name: federation_fields_share_changed(); Type: FUNCTION; Schema: public; Owner: -
--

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


--
-- Name: federation_fields_sharing_changed(); Type: FUNCTION; Schema: public; Owner: -
--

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


--
-- Name: federation_fields_value_changed(); Type: FUNCTION; Schema: public; Owner: -
--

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


--
-- Name: federation_fields_version_sealed(); Type: FUNCTION; Schema: public; Owner: -
--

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


--
-- Name: federation_inbox_dispatch_notify(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.federation_inbox_dispatch_notify() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    PERFORM pg_notify('federation_inbox_pending', NEW.id::text);
    RETURN NEW;
END;
$$;


--
-- Name: federation_metadata_asset_changed(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.federation_metadata_asset_changed() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    INSERT INTO public.federation_metadata_work (kind, asset_id) VALUES ('asset', NEW.id);
    RETURN NULL;
END;
$$;


--
-- Name: federation_metadata_definition_changed(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.federation_metadata_definition_changed() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
DECLARE
    seeded CONSTANT uuid[] := ARRAY['56d71791-189d-429c-b7e4-e837baf91ddb', '6c3e25be-83ed-4762-b636-a1e37cdbb74c']::uuid[];
BEGIN
    IF TG_OP = 'UPDATE' THEN
        IF NOT (OLD.id = ANY (seeded) OR OLD.mirrors_column IS NOT NULL
                OR NEW.id = ANY (seeded) OR NEW.mirrors_column IS NOT NULL) THEN
            RETURN NULL;
        END IF;
        IF OLD.id IS NOT DISTINCT FROM NEW.id AND OLD.code IS NOT DISTINCT FROM NEW.code
           AND OLD.status IS NOT DISTINCT FROM NEW.status AND OLD.type IS NOT DISTINCT FROM NEW.type
           AND OLD.subject_kind IS NOT DISTINCT FROM NEW.subject_kind
           AND OLD.mirrors_column IS NOT DISTINCT FROM NEW.mirrors_column
           AND OLD.read_capability IS NOT DISTINCT FROM NEW.read_capability
           AND OLD.applies_to IS NOT DISTINCT FROM NEW.applies_to THEN
            RETURN NULL;
        END IF;
    ELSIF TG_OP = 'INSERT' THEN
        IF NOT (NEW.id = ANY (seeded) OR NEW.mirrors_column IS NOT NULL) THEN
            RETURN NULL;
        END IF;
    ELSIF NOT (OLD.id = ANY (seeded) OR OLD.mirrors_column IS NOT NULL) THEN
        RETURN NULL;
    END IF;
    INSERT INTO public.federation_metadata_work (kind) VALUES ('all');
    RETURN NULL;
END;
$$;


--
-- Name: federation_metadata_peer_eligible(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.federation_metadata_peer_eligible() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
DECLARE
    -- asset-metadata-1, archival-1 and original-transfer-1, as stored.
    now_eligible boolean := NEW.enabled AND NEW.status = 'connected'
        AND NEW.capabilities ? 'asset-metadata-1' AND NEW.capabilities ? 'archival-1'
        AND NEW.capabilities ? 'original-transfer-1';
BEGIN
    IF NOT now_eligible THEN
        RETURN NULL;
    END IF;
    IF TG_OP = 'UPDATE' THEN
        IF OLD.enabled AND OLD.status = 'connected'
           AND OLD.capabilities ? 'asset-metadata-1' AND OLD.capabilities ? 'archival-1'
           AND OLD.capabilities ? 'original-transfer-1' THEN
            RETURN NULL;
        END IF;
    END IF;
    INSERT INTO public.federation_metadata_work (kind) VALUES ('all');
    RETURN NULL;
END;
$$;


--
-- Name: federation_metadata_share_changed(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.federation_metadata_share_changed() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF TG_OP = 'INSERT' THEN
        IF NEW.object_kind = 'asset' THEN
            INSERT INTO public.federation_metadata_work (kind, asset_id) VALUES ('asset', NEW.object_id);
        END IF;
        RETURN NULL;
    END IF;
    IF TG_OP = 'DELETE' THEN
        IF OLD.object_kind = 'asset' THEN
            INSERT INTO public.federation_metadata_work (kind, asset_id) VALUES ('asset', OLD.object_id);
        END IF;
        RETURN NULL;
    END IF;
    IF OLD.object_kind IS NOT DISTINCT FROM NEW.object_kind
       AND OLD.object_id IS NOT DISTINCT FROM NEW.object_id
       AND OLD.peer_id IS NOT DISTINCT FROM NEW.peer_id AND OLD.target_user_url IS NOT DISTINCT FROM NEW.target_user_url
       AND OLD.scope IS NOT DISTINCT FROM NEW.scope AND OLD.allow_original IS NOT DISTINCT FROM NEW.allow_original
       AND OLD.revoked_at IS NOT DISTINCT FROM NEW.revoked_at AND OLD.expires_at IS NOT DISTINCT FROM NEW.expires_at
       AND OLD.granted_activity_id IS NOT DISTINCT FROM NEW.granted_activity_id THEN
        RETURN NULL;
    END IF;
    IF OLD.object_kind = 'asset' THEN
        INSERT INTO public.federation_metadata_work (kind, asset_id) VALUES ('asset', OLD.object_id);
    END IF;
    IF NEW.object_kind = 'asset' AND NOT (OLD.object_kind = 'asset' AND OLD.object_id = NEW.object_id) THEN
        INSERT INTO public.federation_metadata_work (kind, asset_id) VALUES ('asset', NEW.object_id);
    END IF;
    RETURN NULL;
END;
$$;


--
-- Name: federation_metadata_value_changed(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.federation_metadata_value_changed() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
DECLARE
    -- The seeded rights_uri and required_statement fields (migration 00097).
    seeded CONSTANT uuid[] := ARRAY['56d71791-189d-429c-b7e4-e837baf91ddb', '6c3e25be-83ed-4762-b636-a1e37cdbb74c']::uuid[];
    old_seeded boolean := FALSE;
    new_seeded boolean := FALSE;
BEGIN
    IF TG_OP <> 'INSERT' THEN
        old_seeded := OLD.field_id = ANY (seeded);
    END IF;
    IF TG_OP <> 'DELETE' THEN
        new_seeded := NEW.field_id = ANY (seeded);
    END IF;
    IF TG_OP = 'UPDATE' AND OLD.asset_id = NEW.asset_id AND OLD.field_id = NEW.field_id
       AND OLD.value_text IS NOT DISTINCT FROM NEW.value_text THEN
        RETURN NULL;
    END IF;
    IF old_seeded THEN
        -- A value deleted with its definition: the definition queues one
        -- 'all' row in this transaction, so the cascade adds none per value.
        IF TG_OP = 'DELETE' AND NOT EXISTS (SELECT 1 FROM public.field_definition WHERE id = OLD.field_id) THEN
            RETURN NULL;
        END IF;
        INSERT INTO public.federation_metadata_work (kind, asset_id) VALUES ('asset', OLD.asset_id);
        IF TG_OP = 'UPDATE' AND OLD.asset_id = NEW.asset_id THEN
            RETURN NULL;
        END IF;
    END IF;
    IF new_seeded THEN
        INSERT INTO public.federation_metadata_work (kind, asset_id) VALUES ('asset', NEW.asset_id);
    END IF;
    RETURN NULL;
END;
$$;


--
-- Name: federation_origin_fixity_cutoff_fixed(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.federation_origin_fixity_cutoff_fixed() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    RAISE EXCEPTION 'origin fixity cutoff: it never changes (#1776)'
        USING ERRCODE = 'integrity_constraint_violation';
END;
$$;


--
-- Name: federation_origin_fixity_enqueue(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.federation_origin_fixity_enqueue() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF NEW.occurred_at <= (SELECT c.cutoff FROM public.federation_origin_fixity_cutoff c) THEN
        RETURN NULL;
    END IF;
    INSERT INTO public.federation_origin_fixity_work
        (preservation_event_id, peer_id, asset_id, owner_user_ref, share_id, share_activity_id, announcement_activity_id, announced_at)
    SELECT NEW.id, pe.id, a.id, a.owner_user_ref, sh.id, sh.granted_activity_id, ann.activity_id, ann.sent_at
      FROM public.assets a
      JOIN public.federation_peers pe
        ON pe.enabled AND pe.status = 'connected' AND NOT pe.blocked AND jsonb_typeof(pe.capabilities) = 'array'
       AND pe.capabilities ?& ARRAY['archival-1', 'original-transfer-1']
      JOIN LATERAL (
            SELECT s.id, s.granted_activity_id
              FROM public.federation_shares s
             WHERE s.peer_id = pe.id AND s.object_kind = 'asset' AND s.object_id = a.id AND s.allow_original
               AND s.target_user_url IS NULL AND s.revoked_at IS NULL AND (s.expires_at IS NULL OR s.expires_at > now())
               AND s.granted_activity_id IS NOT NULL
             ORDER BY s.created_at, s.id
             LIMIT 1) sh ON TRUE
      JOIN LATERAL (
            SELECT c.activity_id, o.sent_at
              FROM public.federation_asset_announcement_claims c
              JOIN public.activities act ON act.id = c.activity_id AND act.activity_type = 'aa:AssetVersion' AND act.source = 'local'
                                        AND act.object_kind = 'asset' AND act.object_local_id = a.id::text
              JOIN public.federation_outbox o ON o.activity_id = c.activity_id AND o.peer_id = c.peer_id AND o.target_user_url IS NULL
                                             AND o.status = 'sent' AND o.sent_at IS NOT NULL AND o.sent_at < NEW.occurred_at
             WHERE c.peer_id = pe.id AND c.asset_id = a.id
               AND c.files @> jsonb_build_array(jsonb_build_object('role', 'original', 'sha256', NEW.object_hash))
             ORDER BY c.version_number DESC, o.sent_at DESC, c.activity_id
             LIMIT 1) ann ON TRUE
     WHERE a.id = NEW.asset_id AND a.origin_server_id IS NULL AND a.deleted_at IS NULL AND a.owner_user_ref IS NOT NULL
       AND a.sensitivity = ANY (ARRAY['public'::text, 'team'::text]);
    RETURN NULL;
END;
$$;


--
-- Name: federation_origin_fixity_work_decided(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.federation_origin_fixity_work_decided() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF OLD.state <> 'pending' THEN
        RAISE EXCEPTION 'origin fixity work % %: a decided row never changes (#1776)', OLD.preservation_event_id, OLD.peer_id
            USING ERRCODE = 'integrity_constraint_violation';
    END IF;
    IF (NEW.preservation_event_id, NEW.peer_id, NEW.asset_id, NEW.owner_user_ref, NEW.share_id, NEW.share_activity_id,
        NEW.announcement_activity_id, NEW.announced_at, NEW.created_at)
       IS DISTINCT FROM (OLD.preservation_event_id, OLD.peer_id, OLD.asset_id, OLD.owner_user_ref, OLD.share_id, OLD.share_activity_id,
        OLD.announcement_activity_id, OLD.announced_at, OLD.created_at) THEN
        RAISE EXCEPTION 'origin fixity work % %: the eligible authority never changes (#1776)', OLD.preservation_event_id, OLD.peer_id
            USING ERRCODE = 'integrity_constraint_violation';
    END IF;
    RETURN NEW;
END;
$$;


--
-- Name: federation_origin_provenance_work_decided(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.federation_origin_provenance_work_decided() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF OLD.state <> 'pending' THEN
        RAISE EXCEPTION 'origin provenance work %: a decided row never changes (#1577)', OLD.transfer_event_id
            USING ERRCODE = 'integrity_constraint_violation';
    END IF;
    RETURN NEW;
END;
$$;


--
-- Name: federation_origin_transfer_events_immutable(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.federation_origin_transfer_events_immutable() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    RAISE EXCEPTION 'origin transfer event %: an event is immutable (#1577)', OLD.id
        USING ERRCODE = 'integrity_constraint_violation';
END;
$$;


--
-- Name: federation_outbox_dispatch_notify(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.federation_outbox_dispatch_notify() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    PERFORM pg_notify('federation_outbox_pending', NEW.id::text);
    RETURN NEW;
END;
$$;


--
-- Name: federation_policy_asset_changed(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.federation_policy_asset_changed() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF public.federation_policy_live() THEN
        INSERT INTO public.federation_policy_work (kind, asset_id, cause) VALUES ('asset', NEW.id, 'object_changed');
    END IF;
    RETURN NULL;
END;
$$;


--
-- Name: federation_policy_criterion_changed(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.federation_policy_criterion_changed() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
DECLARE
    c record;
    s uuid;
BEGIN
    IF TG_OP = 'DELETE' THEN
        c := OLD;
    ELSE
        c := NEW;
        IF c.field_id IS NOT NULL THEN
            PERFORM pg_advisory_xact_lock(17910, hashtext(c.field_id::text));
        END IF;
        IF c.state_ids IS NOT NULL THEN
            FOR s IN SELECT DISTINCT u FROM unnest(c.state_ids) AS u ORDER BY u LOOP
                PERFORM pg_advisory_xact_lock(17910, hashtext(s::text));
            END LOOP;
        END IF;
    END IF;
    INSERT INTO public.federation_policy_work (kind, policy_id, peer_id, stage, cause)
    SELECT 'policy', p.id, p.peer_id, 'linked', 'policy_changed'
      FROM public.federation_share_policies p WHERE p.id = c.policy_id;
    RETURN NULL;
END;
$$;


--
-- Name: federation_policy_exclusion_changed(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.federation_policy_exclusion_changed() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
DECLARE
    ex record;
BEGIN
    IF TG_OP = 'DELETE' THEN
        ex := OLD;
    ELSE
        ex := NEW;
    END IF;
    IF ex.object_kind = 'asset' THEN
        INSERT INTO public.federation_policy_work (kind, asset_id, peer_id, cause)
        SELECT 'asset', ex.object_id, p.peer_id, 'policy_changed' FROM public.federation_share_policies p WHERE p.id = ex.policy_id;
    ELSE
        INSERT INTO public.federation_policy_work (kind, post_id, peer_id, cause)
        SELECT 'post', ex.object_id, p.peer_id, 'policy_changed' FROM public.federation_share_policies p WHERE p.id = ex.policy_id;
    END IF;
    RETURN NULL;
END;
$$;


--
-- Name: federation_policy_field_named(uuid); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.federation_policy_field_named(f uuid) RETURNS boolean
    LANGUAGE plpgsql
    AS $$
BEGIN
    PERFORM pg_advisory_xact_lock_shared(17910, 0);
    PERFORM pg_advisory_xact_lock_shared(17910, hashtext(f::text));
    RETURN EXISTS (SELECT 1 FROM public.federation_share_policy_criteria c
        JOIN public.federation_share_policies p ON p.id = c.policy_id
        WHERE c.field_id = f AND p.revoked_at IS NULL AND (p.expires_at IS NULL OR p.expires_at > now()));
END;
$$;


--
-- Name: federation_policy_live(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.federation_policy_live() RETURNS boolean
    LANGUAGE plpgsql
    AS $$
BEGIN
    PERFORM pg_advisory_xact_lock_shared(17910, 0);
    RETURN EXISTS (SELECT 1 FROM public.federation_share_policies p
        WHERE p.revoked_at IS NULL AND (p.expires_at IS NULL OR p.expires_at > now()));
END;
$$;


--
-- Name: federation_policy_live_for_peer(uuid); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.federation_policy_live_for_peer(peer uuid) RETURNS boolean
    LANGUAGE plpgsql
    AS $$
BEGIN
    PERFORM pg_advisory_xact_lock_shared(17910, 0);
    RETURN EXISTS (SELECT 1 FROM public.federation_share_policies p
        WHERE p.peer_id = peer AND p.revoked_at IS NULL AND (p.expires_at IS NULL OR p.expires_at > now()));
END;
$$;


--
-- Name: federation_policy_peer_changed(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.federation_policy_peer_changed() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF public.federation_policy_live_for_peer(NEW.id) THEN
        INSERT INTO public.federation_policy_work (kind, peer_id, cause, reissue_bytes)
        VALUES ('peer', NEW.id, 'peer_changed',
                public.federation_policy_wire_bytes(OLD.capabilities) IS DISTINCT FROM public.federation_policy_wire_bytes(NEW.capabilities));
    END IF;
    RETURN NULL;
END;
$$;


--
-- Name: federation_policy_policy_changed(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.federation_policy_policy_changed() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF TG_OP = 'INSERT' THEN
        PERFORM pg_advisory_xact_lock(17910, 0);
    END IF;
    INSERT INTO public.federation_policy_work (kind, policy_id, peer_id, stage, cause)
    VALUES ('policy', NEW.id, NEW.peer_id, 'linked', CASE WHEN TG_OP = 'INSERT' THEN 'backfill' ELSE 'policy_changed' END);
    IF NEW.expires_at IS NOT NULL AND NEW.revoked_at IS NULL
       AND (TG_OP = 'INSERT' OR OLD.expires_at IS DISTINCT FROM NEW.expires_at) THEN
        INSERT INTO public.federation_policy_work (kind, policy_id, peer_id, stage, not_before, cause)
        VALUES ('policy', NEW.id, NEW.peer_id, 'linked', NEW.expires_at, 'policy_changed');
    END IF;
    RETURN NULL;
END;
$$;


--
-- Name: federation_policy_post_assets_changed(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.federation_policy_post_assets_changed() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF TG_OP = 'UPDATE' AND OLD.post_id = NEW.post_id AND OLD.asset_id = NEW.asset_id THEN
        RETURN NULL;
    END IF;
    IF NOT public.federation_policy_live() THEN
        RETURN NULL;
    END IF;
    IF TG_OP <> 'INSERT' THEN
        INSERT INTO public.federation_policy_work (kind, post_id, cause) VALUES ('post', OLD.post_id, 'object_changed');
    END IF;
    IF TG_OP <> 'DELETE' AND NOT (TG_OP = 'UPDATE' AND OLD.post_id = NEW.post_id) THEN
        INSERT INTO public.federation_policy_work (kind, post_id, cause) VALUES ('post', NEW.post_id, 'object_changed');
    END IF;
    RETURN NULL;
END;
$$;


--
-- Name: federation_policy_post_changed(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.federation_policy_post_changed() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF public.federation_policy_live() THEN
        INSERT INTO public.federation_policy_work (kind, post_id, cause) VALUES ('post', NEW.id, 'object_changed');
    END IF;
    RETURN NULL;
END;
$$;


--
-- Name: federation_policy_reference_deleted(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.federation_policy_reference_deleted() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    PERFORM pg_advisory_xact_lock_shared(17910, 0);
    PERFORM pg_advisory_xact_lock_shared(17910, hashtext(OLD.id::text));
    INSERT INTO public.federation_policy_work (kind, policy_id, peer_id, stage, cause)
    SELECT 'policy', p.id, p.peer_id, 'linked', 'policy_changed'
      FROM public.federation_share_policies p
     WHERE p.revoked_at IS NULL AND (p.expires_at IS NULL OR p.expires_at > now())
       AND EXISTS (SELECT 1 FROM public.federation_share_policy_criteria c
                    WHERE c.policy_id = p.id
                      AND CASE WHEN TG_TABLE_NAME = 'field_definition' THEN c.field_id = OLD.id
                               ELSE c.state_ids @> ARRAY[OLD.id] END)
     ORDER BY p.id;
    RETURN NULL;
END;
$$;


--
-- Name: federation_policy_share_ended(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.federation_policy_share_ended() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF current_setting('aa.policy_processor', true) IS NOT DISTINCT FROM 'on' THEN
        RETURN NULL;
    END IF;
    IF NOT public.federation_policy_live_for_peer(NEW.peer_id) THEN
        RETURN NULL;
    END IF;
    IF NEW.object_kind = 'asset' THEN
        INSERT INTO public.federation_policy_work (kind, asset_id, peer_id, cause)
        VALUES ('asset', NEW.object_id, NEW.peer_id, CASE WHEN NEW.policy_made THEN 'object_changed' ELSE 'manual_share_ended' END);
    ELSE
        INSERT INTO public.federation_policy_work (kind, post_id, peer_id, cause)
        VALUES ('post', NEW.object_id, NEW.peer_id, CASE WHEN NEW.policy_made THEN 'object_changed' ELSE 'manual_share_ended' END);
    END IF;
    RETURN NULL;
END;
$$;


--
-- Name: federation_policy_team_changed(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.federation_policy_team_changed() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF TG_OP = 'UPDATE' AND OLD.deleted_at IS NOT DISTINCT FROM NEW.deleted_at THEN
        RETURN NULL;
    END IF;
    IF NOT public.federation_policy_live() THEN
        RETURN NULL;
    END IF;
    INSERT INTO public.federation_policy_work (kind, policy_id, peer_id, stage, cause)
    SELECT 'policy', p.id, p.peer_id, 'linked', 'policy_changed'
      FROM public.federation_share_policies p
     WHERE p.team_id = OLD.id AND p.revoked_at IS NULL AND (p.expires_at IS NULL OR p.expires_at > now());
    RETURN NULL;
END;
$$;


--
-- Name: federation_policy_value_changed(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.federation_policy_value_changed() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF TG_OP = 'UPDATE' AND OLD.asset_id = NEW.asset_id AND OLD.field_id = NEW.field_id
       AND OLD.value_text IS NOT DISTINCT FROM NEW.value_text AND OLD.value_num IS NOT DISTINCT FROM NEW.value_num
       AND OLD.value_date IS NOT DISTINCT FROM NEW.value_date AND OLD.value_options IS NOT DISTINCT FROM NEW.value_options
       AND OLD.value_ref IS NOT DISTINCT FROM NEW.value_ref THEN
        RETURN NULL;
    END IF;
    IF TG_OP <> 'INSERT' AND public.federation_policy_field_named(OLD.field_id) THEN
        INSERT INTO public.federation_policy_work (kind, asset_id, cause) VALUES ('asset', OLD.asset_id, 'object_changed');
    END IF;
    IF TG_OP <> 'DELETE' AND NOT (TG_OP = 'UPDATE' AND OLD.asset_id = NEW.asset_id AND OLD.field_id = NEW.field_id)
       AND public.federation_policy_field_named(NEW.field_id) THEN
        INSERT INTO public.federation_policy_work (kind, asset_id, cause) VALUES ('asset', NEW.asset_id, 'object_changed');
    END IF;
    RETURN NULL;
END;
$$;


--
-- Name: federation_policy_wire_bytes(jsonb); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.federation_policy_wire_bytes(caps jsonb) RETURNS text
    LANGUAGE sql IMMUTABLE
    AS $$
    SELECT CASE WHEN jsonb_typeof(caps) = 'array' AND caps ? 'original-transfer-1' THEN 'o' ELSE '' END
        || CASE WHEN jsonb_typeof(caps) = 'array'
                 AND caps ?& ARRAY['archival-1', 'original-transfer-1', 'share-lifecycle-1', 'derived-transfer-1'] THEN 'd' ELSE '' END;
$$;


--
-- Name: FUNCTION federation_policy_wire_bytes(caps jsonb); Type: COMMENT; Schema: public; Owner: -
--

COMMENT ON FUNCTION public.federation_policy_wire_bytes(caps jsonb) IS 'Which byte grants an aa:Share can tell a peer with these stored capabilities (#1791, ADR 0111 section 12): ''o'' when aa:originalTransfer travels (original-transfer-1), ''d'' when aa:accessTransfer does (derived-transfer-1 in effect, federation.DerivedTransferProfiles). A change of it re-issues the policy-made shares that carry a byte grant.';


--
-- Name: federation_received_asset_fields_immutable(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.federation_received_asset_fields_immutable() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    RAISE EXCEPTION 'received asset fields %: a snapshot is immutable (#1776)', OLD.revision_id
        USING ERRCODE = 'integrity_constraint_violation';
END;
$$;


--
-- Name: federation_received_asset_release_pins(p_record_ids text[]); Type: FUNCTION; Schema: public; Owner: -
--

-- Release the pins of removed records, scheduling every object left
-- without a pin for GC (storage.Service.RemovePin semantics; the same
-- lock order as asset_version_release_pins).
CREATE FUNCTION public.federation_received_asset_release_pins(p_record_ids text[]) RETURNS void
    LANGUAGE plpgsql
    AS $$
DECLARE
    v_grace interval := COALESCE(NULLIF(current_setting('aa.storage_gc_grace', true), '')::interval, interval '24 hours');
    v_hashes text[];
BEGIN
    SELECT array_agg(DISTINCT object_hash ORDER BY object_hash) INTO v_hashes
      FROM public.storage_pins
     WHERE pin_subject_type = 'federation_received_asset' AND pin_subject_id = ANY (p_record_ids);
    IF v_hashes IS NULL THEN
        RETURN;
    END IF;
    PERFORM 1 FROM public.storage_objects WHERE hash = ANY (v_hashes) ORDER BY hash FOR UPDATE;
    DELETE FROM public.storage_pins
     WHERE pin_subject_type = 'federation_received_asset' AND pin_subject_id = ANY (p_record_ids);
    UPDATE public.storage_objects o
       SET gc_eligible_at = now() + v_grace
     WHERE o.hash = ANY (v_hashes)
       AND NOT EXISTS (SELECT 1 FROM public.storage_pins p WHERE p.object_hash = o.hash);
END;
$$;


--
-- Name: federation_received_assets_after_delete(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.federation_received_assets_after_delete() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    PERFORM public.federation_received_asset_release_pins(ARRAY[OLD.id::text]);
    RETURN NULL;
END;
$$;


--
-- Name: federation_received_assets_after_truncate(); Type: FUNCTION; Schema: public; Owner: -
--

-- TRUNCATE fires no row triggers: release every record pin whose record
-- no longer exists.
CREATE FUNCTION public.federation_received_assets_after_truncate() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    PERFORM public.federation_received_asset_release_pins(ARRAY(
        SELECT p.pin_subject_id FROM public.storage_pins p
         WHERE p.pin_subject_type = 'federation_received_asset'
           AND NOT EXISTS (SELECT 1 FROM public.federation_received_assets r WHERE r.id::text = p.pin_subject_id)));
    RETURN NULL;
END;
$$;


--
-- Name: federation_received_asset_require_consistent(p_record uuid); Type: FUNCTION; Schema: public; Owner: -
--

-- The commit-time invariant of one record: a complete or superseded
-- record has at least one original and every original verified, pinned
-- under it at its size and identified, and a superseded one has its
-- successor; a pending, rejected or withdrawn record holds no pin and no
-- verified file. A record that no longer exists is not checked.
CREATE FUNCTION public.federation_received_asset_require_consistent(p_record uuid) RETURNS void
    LANGUAGE plpgsql
    AS $$
DECLARE
    r record;
BEGIN
    SELECT id, state INTO r FROM public.federation_received_assets WHERE id = p_record;
    IF NOT FOUND THEN
        RETURN;
    END IF;
    IF r.state = ANY (ARRAY['complete'::text, 'superseded'::text]) THEN
        IF NOT EXISTS (SELECT 1 FROM public.federation_received_asset_files WHERE received_asset_id = r.id AND role = 'original') THEN
            RAISE EXCEPTION 'received asset %: % without an original file (#1574)', r.id, r.state
                USING ERRCODE = 'integrity_constraint_violation';
        END IF;
        IF EXISTS (
            SELECT 1 FROM public.federation_received_asset_files f
             WHERE f.received_asset_id = r.id AND f.role = 'original'
               AND (f.state <> 'verified' OR NOT EXISTS (
                    SELECT 1 FROM public.storage_pins p
                      JOIN public.storage_objects o ON o.hash = p.object_hash
                     WHERE p.pin_subject_type = 'federation_received_asset' AND p.pin_subject_id = r.id::text
                       AND p.object_hash = f.object_hash AND o.size_bytes = f.size_bytes))) THEN
            RAISE EXCEPTION 'received asset %: % with an original that is not verified and pinned (#1574)', r.id, r.state
                USING ERRCODE = 'integrity_constraint_violation';
        END IF;
        IF EXISTS (SELECT 1 FROM public.federation_received_asset_files f
                    WHERE f.received_asset_id = r.id AND f.role = 'original' AND f.detected_media_type IS NULL) THEN
            RAISE EXCEPTION 'received asset %: % with an original that was not identified (#1574)', r.id, r.state
                USING ERRCODE = 'integrity_constraint_violation';
        END IF;
        IF EXISTS (
            SELECT 1 FROM public.federation_received_asset_files f
             WHERE f.received_asset_id = r.id AND f.role = 'access' AND f.state = 'verified'
               AND NOT EXISTS (
                    SELECT 1 FROM public.storage_pins p
                      JOIN public.storage_objects o ON o.hash = p.object_hash
                     WHERE p.pin_subject_type = 'federation_received_asset' AND p.pin_subject_id = r.id::text
                       AND p.object_hash = f.object_hash AND o.size_bytes = f.size_bytes)) THEN
            RAISE EXCEPTION 'received asset %: % with a verified access copy that is not pinned (#1597)', r.id, r.state
                USING ERRCODE = 'integrity_constraint_violation';
        END IF;
        IF r.state = 'superseded' AND NOT EXISTS (
            SELECT 1 FROM public.federation_received_assets s
             WHERE s.predecessor_id = r.id AND s.state = ANY (ARRAY['complete'::text, 'superseded'::text, 'withdrawn'::text])) THEN
            RAISE EXCEPTION 'received asset %: superseded without a successor (#1575)', r.id
                USING ERRCODE = 'integrity_constraint_violation';
        END IF;
        RETURN;
    END IF;
    IF EXISTS (SELECT 1 FROM public.storage_pins WHERE pin_subject_type = 'federation_received_asset' AND pin_subject_id = r.id::text)
       OR EXISTS (SELECT 1 FROM public.federation_received_asset_files WHERE received_asset_id = r.id AND state = 'verified') THEN
        RAISE EXCEPTION 'received asset %: % but holding a pin or a verified file (#1574)', r.id, r.state
            USING ERRCODE = 'integrity_constraint_violation';
    END IF;
END;
$$;


--
-- Name: federation_received_assets_commit_check(); Type: FUNCTION; Schema: public; Owner: -
--

-- Deferred, on the record.
CREATE FUNCTION public.federation_received_assets_commit_check() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    PERFORM public.federation_received_asset_require_consistent(NEW.id);
    RETURN NULL;
END;
$$;


--
-- Name: storage_pins_received_asset_commit_check(); Type: FUNCTION; Schema: public; Owner: -
--

-- Deferred, on a record pin: a pin is added only by the completing
-- transaction and removed only with its record. A pin that does not
-- name an existing record is refused.
CREATE FUNCTION public.storage_pins_received_asset_commit_check() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF TG_OP IN ('INSERT', 'UPDATE') AND NEW.pin_subject_type = 'federation_received_asset' THEN
        IF NEW.pin_subject_id !~ '^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$'
           OR NOT EXISTS (SELECT 1 FROM public.federation_received_assets WHERE id = NEW.pin_subject_id::uuid) THEN
            RAISE EXCEPTION 'storage pin %: a federation_received_asset pin names an existing record (#1574)', NEW.pin_subject_id
                USING ERRCODE = 'integrity_constraint_violation';
        END IF;
        PERFORM public.federation_received_asset_require_consistent(NEW.pin_subject_id::uuid);
    END IF;
    IF TG_OP IN ('UPDATE', 'DELETE') AND OLD.pin_subject_type = 'federation_received_asset'
       AND OLD.pin_subject_id ~ '^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$' THEN
        PERFORM public.federation_received_asset_require_consistent(OLD.pin_subject_id::uuid);
    END IF;
    RETURN NULL;
END;
$$;


--
-- Name: federation_received_assets_chain_check(); Type: FUNCTION; Schema: public; Owner: -
--

-- The predecessor link names the same peer's record of the same asset, a
-- lower version number, with the version id the record must follow, and
-- no version this instance holds of the asset lies between the two.
CREATE FUNCTION public.federation_received_assets_chain_check() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
DECLARE
    p record;
BEGIN
    IF NEW.predecessor_id IS NULL THEN
        RETURN NEW;
    END IF;
    SELECT peer_id, origin_asset_uri, version_number, version_uri INTO p
      FROM public.federation_received_assets WHERE id = NEW.predecessor_id;
    IF NOT FOUND OR p.peer_id <> NEW.peer_id OR p.origin_asset_uri <> NEW.origin_asset_uri
       OR p.version_number >= NEW.version_number OR p.version_uri IS DISTINCT FROM NEW.predecessor_version_uri THEN
        RAISE EXCEPTION 'received asset %: % is not an earlier version of the same asset from the same peer (#1575)', NEW.id, NEW.predecessor_id
            USING ERRCODE = 'integrity_constraint_violation';
    END IF;
    IF EXISTS (SELECT 1 FROM public.federation_received_assets r
                WHERE r.peer_id = NEW.peer_id AND r.origin_asset_uri = NEW.origin_asset_uri AND r.state <> 'rejected'
                  AND r.version_number > p.version_number AND r.version_number < NEW.version_number) THEN
        RAISE EXCEPTION 'received asset %: a version held between it and its predecessor % is passed over (#1575)', NEW.id, NEW.predecessor_id
            USING ERRCODE = 'integrity_constraint_violation';
    END IF;
    RETURN NEW;
END;
$$;


--
-- Name: federation_received_assets_update_check(); Type: FUNCTION; Schema: public; Owner: -
--

-- A complete record is final: its claims, file set and grant are never
-- rewritten, and it never goes back to pending or rejected. It is
-- withdrawn (00091) or superseded by its verified successor (00092);
-- superseded is final except for a withdrawal. A record is linked to its
-- predecessor once, as it completes.
CREATE FUNCTION public.federation_received_assets_update_check() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF OLD.state = 'withdrawn' THEN
        RAISE EXCEPTION 'received asset %: a withdrawn record is not changed (#1575)', OLD.id
            USING ERRCODE = 'integrity_constraint_violation';
    END IF;
    IF OLD.state = 'rejected' THEN
        RAISE EXCEPTION 'received asset %: a rejected record is not changed (#1574)', OLD.id
            USING ERRCODE = 'integrity_constraint_violation';
    END IF;
    IF OLD.state = 'superseded' AND (NEW.state <> 'withdrawn'
       OR NEW.completed_at IS DISTINCT FROM OLD.completed_at
       OR NEW.authorizing_grant_id IS DISTINCT FROM OLD.authorizing_grant_id
       OR NEW.attempts <> OLD.attempts
       OR NEW.superseded_at IS DISTINCT FROM OLD.superseded_at) THEN
        RAISE EXCEPTION 'received asset %: a superseded version is kept as it is, only withdrawn (#1575)', OLD.id
            USING ERRCODE = 'integrity_constraint_violation';
    END IF;
    IF OLD.state = 'complete' AND (NEW.state <> ALL (ARRAY['withdrawn'::text, 'superseded'::text])
       OR NEW.completed_at IS DISTINCT FROM OLD.completed_at
       OR NEW.authorizing_grant_id IS DISTINCT FROM OLD.authorizing_grant_id
       OR NEW.attempts <> OLD.attempts) THEN
        RAISE EXCEPTION 'received asset %: a complete record is not changed, only withdrawn or superseded (#1574, #1575)', OLD.id
            USING ERRCODE = 'integrity_constraint_violation';
    END IF;
    IF NEW.predecessor_id IS DISTINCT FROM OLD.predecessor_id
       AND NOT (OLD.state = 'pending' AND NEW.state = 'complete' AND OLD.predecessor_id IS NULL) THEN
        RAISE EXCEPTION 'received asset %: a record is linked to its predecessor once, as it completes (#1575)', OLD.id
            USING ERRCODE = 'integrity_constraint_violation';
    END IF;
    IF NEW.superseded_at IS DISTINCT FROM OLD.superseded_at
       AND NOT (OLD.state = 'complete' AND NEW.state = 'superseded') THEN
        RAISE EXCEPTION 'received asset %: superseded_at is set only as a complete version is superseded (#1575)', OLD.id
            USING ERRCODE = 'integrity_constraint_violation';
    END IF;
    IF NEW.peer_id <> OLD.peer_id OR NEW.activity_uri <> OLD.activity_uri OR NEW.actor_uri <> OLD.actor_uri
       OR NEW.origin_asset_uri <> OLD.origin_asset_uri OR NEW.origin_asset_id <> OLD.origin_asset_id
       OR NEW.version_uri <> OLD.version_uri OR NEW.version_number <> OLD.version_number
       OR NEW.file_set_sha256 <> OLD.file_set_sha256 OR NEW.record <> OLD.record
       OR NEW.sensitivity <> OLD.sensitivity OR NEW.signer_key_id <> OLD.signer_key_id
       OR NEW.signer_actor_uri IS DISTINCT FROM OLD.signer_actor_uri OR NEW.received_at <> OLD.received_at
       OR NEW.created_xid <> OLD.created_xid
       OR NEW.predecessor_version_uri IS DISTINCT FROM OLD.predecessor_version_uri THEN
        RAISE EXCEPTION 'received asset %: only its state, reason, attempts and commit are updated (#1574)', OLD.id
            USING ERRCODE = 'integrity_constraint_violation';
    END IF;
    RETURN NEW;
END;
$$;


--
-- Name: federation_remote_actors_key_lifetime_on_insert(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.federation_remote_actors_key_lifetime_on_insert() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    -- Always a new lifetime: a supplied value is overwritten.
    NEW.key_lifetime := nextval('public.federation_remote_actor_key_lifetime_seq'::regclass);
    RETURN NEW;
END;
$$;


--
-- Name: federation_remote_actors_key_lifetime_on_update(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.federation_remote_actors_key_lifetime_on_update() RETURNS trigger
    LANGUAGE plpgsql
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


--
-- Name: federation_shares_policy_made_fixed(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.federation_shares_policy_made_fixed() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    RAISE EXCEPTION 'federation_shares.policy_made is set at insert and never changed (#1791)'
        USING ERRCODE = 'check_violation';
END;
$$;


--
-- Name: federation_received_asset_files_write_check(); Type: FUNCTION; Schema: public; Owner: -
--

-- The file set is the record's claim and is never edited: its rows are
-- written only by the transaction that created the record (created_xid),
-- and removed only as the record goes (the FK cascade runs after the
-- record row is gone; a TRUNCATE fires no row trigger).
CREATE FUNCTION public.federation_received_asset_files_write_check() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF TG_OP = 'INSERT' THEN
        IF NOT EXISTS (SELECT 1 FROM public.federation_received_assets
                        WHERE id = NEW.received_asset_id AND created_xid = pg_current_xact_id()) THEN
            RAISE EXCEPTION 'received asset file %/%: the file set is written only by the transaction that created its record (#1574)', NEW.received_asset_id, NEW."position"
                USING ERRCODE = 'integrity_constraint_violation';
        END IF;
        IF NEW.role = 'access' AND (NEW.state <> 'not_transferred' OR NEW.access_failure_reason IS NOT NULL OR NEW.verified_at IS NOT NULL) THEN
            RAISE EXCEPTION 'received asset file %/%: an access copy is written as an unattempted claim (#1597)', NEW.received_asset_id, NEW."position"
                USING ERRCODE = 'integrity_constraint_violation';
        END IF;
        RETURN NEW;
    END IF;
    IF EXISTS (SELECT 1 FROM public.federation_received_assets WHERE id = OLD.received_asset_id) THEN
        RAISE EXCEPTION 'received asset file %/%: the file set is removed only with its record (#1574)', OLD.received_asset_id, OLD."position"
            USING ERRCODE = 'integrity_constraint_violation';
    END IF;
    RETURN OLD;
END;
$$;


--
-- Name: federation_received_asset_metadata_immutable(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.federation_received_asset_metadata_immutable() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    RAISE EXCEPTION 'received asset metadata %: a snapshot is immutable (#1577)', OLD.revision_id
        USING ERRCODE = 'integrity_constraint_violation';
END;
$$;


--
-- Name: federation_received_asset_provenance_file_check(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.federation_received_asset_provenance_file_check() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF NEW.content_hash IS NOT NULL AND NOT EXISTS (
        SELECT 1 FROM public.federation_received_asset_files f
         WHERE f.received_asset_id = NEW.received_asset_id AND f.object_hash = NEW.content_hash
           AND (NEW.file_position IS NULL OR f."position" = NEW.file_position)) THEN
        RAISE EXCEPTION 'received asset provenance: the content is not that file of record % (#1577)', NEW.received_asset_id
            USING ERRCODE = 'integrity_constraint_violation';
    END IF;
    RETURN NEW;
END;
$$;


--
-- Name: federation_received_asset_provenance_immutable(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.federation_received_asset_provenance_immutable() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    RAISE EXCEPTION 'received asset provenance %: a peer claim is immutable (#1577)', OLD.id
        USING ERRCODE = 'integrity_constraint_violation';
END;
$$;


--
-- Name: federation_received_asset_revisions_immutable(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.federation_received_asset_revisions_immutable() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    RAISE EXCEPTION 'received asset revision %: a revision is immutable (#1575)', OLD.id
        USING ERRCODE = 'integrity_constraint_violation';
END;
$$;


--
-- Name: federation_received_asset_files_commit_check(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.federation_received_asset_files_commit_check() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    PERFORM public.federation_received_asset_require_consistent(NEW.received_asset_id);
    RETURN NULL;
END;
$$;


--
-- Name: federation_received_asset_files_update_check(); Type: FUNCTION; Schema: public; Owner: -
--

-- The file set is written with its record and changes only by an original
-- being verified while the record is pending (and, 00108, measured in the
-- same update), by an original or a verified access copy being withdrawn
-- with its record (keeping when it was verified, identified and
-- measured), or (00104) by an access copy of the asset's current complete
-- version recording a failure or being verified, once.
CREATE FUNCTION public.federation_received_asset_files_update_check() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF NEW.received_asset_id <> OLD.received_asset_id OR NEW."position" <> OLD."position" OR NEW.role <> OLD.role
       OR NEW.object_hash <> OLD.object_hash OR NEW.size_bytes <> OLD.size_bytes OR NEW.checksums <> OLD.checksums
       OR NEW.declared_media_type <> OLD.declared_media_type
       OR NEW.declared_original_filename IS DISTINCT FROM OLD.declared_original_filename THEN
        RAISE EXCEPTION 'received asset file %/%: the file set is not rewritten (#1574)', OLD.received_asset_id, OLD."position"
            USING ERRCODE = 'integrity_constraint_violation';
    END IF;
    IF OLD.state = 'pending' AND NEW.state = 'verified' THEN
        IF NOT EXISTS (SELECT 1 FROM public.federation_received_assets WHERE id = OLD.received_asset_id AND state = 'pending') THEN
            RAISE EXCEPTION 'received asset file %/%: its record is not pending (#1574)', OLD.received_asset_id, OLD."position"
                USING ERRCODE = 'integrity_constraint_violation';
        END IF;
        RETURN NEW;
    END IF;
    IF OLD.state = ANY (ARRAY['pending'::text, 'verified'::text]) AND NEW.state = 'withdrawn'
       AND NEW.verified_at IS NOT DISTINCT FROM OLD.verified_at
       AND NEW.detected_media_type IS NOT DISTINCT FROM OLD.detected_media_type
       AND NEW.detected_by IS NOT DISTINCT FROM OLD.detected_by
       AND NEW.pixel_width IS NOT DISTINCT FROM OLD.pixel_width
       AND NEW.pixel_height IS NOT DISTINCT FROM OLD.pixel_height
       AND NEW.geometry_by IS NOT DISTINCT FROM OLD.geometry_by
       AND NEW.display_validated_by IS NOT DISTINCT FROM OLD.display_validated_by THEN
        IF NOT EXISTS (SELECT 1 FROM public.federation_received_assets WHERE id = OLD.received_asset_id AND state = 'withdrawn') THEN
            RAISE EXCEPTION 'received asset file %/%: its record is not withdrawn (#1575)', OLD.received_asset_id, OLD."position"
                USING ERRCODE = 'integrity_constraint_violation';
        END IF;
        RETURN NEW;
    END IF;
    IF OLD.role = 'access' AND OLD.state = 'not_transferred'
       AND NEW.detected_media_type IS NULL AND NEW.detected_by IS NULL
       AND NEW.pixel_width IS NULL AND NEW.pixel_height IS NULL AND NEW.geometry_by IS NULL
       AND NEW.display_validated_by IS NULL
       AND ((NEW.state = 'not_transferred' AND NEW.access_failure_reason IS NOT NULL AND NEW.verified_at IS NULL)
            OR (NEW.state = 'verified' AND NEW.access_failure_reason IS NULL AND NEW.verified_at IS NOT NULL)) THEN
        IF NOT EXISTS (SELECT 1 FROM public.federation_received_assets WHERE id = OLD.received_asset_id AND state = 'complete') THEN
            RAISE EXCEPTION 'received asset file %/%: an access copy is recorded only for the current complete version (#1597)', OLD.received_asset_id, OLD."position"
                USING ERRCODE = 'integrity_constraint_violation';
        END IF;
        RETURN NEW;
    END IF;
    RAISE EXCEPTION 'received asset file %/%: only a pending original is updated, to verified, an original or verified access copy withdrawn with its record, or an unverified access copy of the current version recorded (#1574, #1575, #1597)', OLD.received_asset_id, OLD."position"
        USING ERRCODE = 'integrity_constraint_violation';
END;
$$;


--
-- Name: likes_after_delete(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.likes_after_delete() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF OLD.target_kind = 'post' THEN
        UPDATE posts SET like_count = GREATEST(like_count - 1, 0) WHERE id = OLD.target_id;
    ELSIF OLD.target_kind = 'comment' THEN
        UPDATE comments SET like_count = GREATEST(like_count - 1, 0) WHERE id = OLD.target_id;
    END IF;
    RETURN OLD;
END;
$$;


--
-- Name: likes_after_insert(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.likes_after_insert() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF NEW.target_kind = 'post' THEN
        UPDATE posts SET like_count = like_count + 1 WHERE id = NEW.target_id;
    ELSIF NEW.target_kind = 'comment' THEN
        UPDATE comments SET like_count = like_count + 1 WHERE id = NEW.target_id;
    END IF;
    -- 'asset' target lands when we add assets.like_count later.
    RETURN NEW;
END;
$$;


--
-- Name: post_ai_contributors(uuid); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.post_ai_contributors(p_post_id uuid) RETURNS TABLE(declaration text)
    LANGUAGE sql STABLE
    AS $$
    SELECT a.ai_provenance
      FROM public.post_assets pa
      JOIN public.assets a ON a.id = pa.asset_id
     WHERE pa.post_id = p_post_id
       AND a.deleted_at IS NULL
    UNION ALL
    SELECT a.ai_provenance
      FROM public.posts p
      JOIN public.assets a
        ON a.id IN (p.cover_asset_id, p.cover_thumbnail_asset_id)
     WHERE p.id = p_post_id
       AND a.deleted_at IS NULL;
$$;


--
-- Name: post_ai_provenance(uuid); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.post_ai_provenance(p_post_id uuid) RETURNS text
    LANGUAGE sql STABLE
    AS $$
    SELECT CASE
        -- ANY, strongest first.
        WHEN count(*) FILTER (WHERE declaration = 'generated') > 0 THEN 'generated'
        WHEN count(*) FILTER (WHERE declaration = 'assisted')  > 0 THEN 'assisted'
        -- ALL, and only over a non-empty set.
        WHEN count(*) > 0
             AND count(*) FILTER (WHERE declaration = 'none') = count(*) THEN 'none'
        -- Undeclared: no contributors, or at least one nobody asked.
        ELSE NULL
    END
      FROM public.post_ai_contributors(p_post_id);
$$;


--
-- Name: post_ai_pure(uuid); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.post_ai_pure(p_post_id uuid) RETURNS boolean
    LANGUAGE sql STABLE
    AS $$
    SELECT count(*) > 0
       AND count(*) FILTER (WHERE declaration = 'generated') = count(*)
      FROM public.post_ai_contributors(p_post_id);
$$;


--
-- Name: post_assets_ai_provenance_sync(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.post_assets_ai_provenance_sync() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF TG_OP IN ('UPDATE', 'DELETE') THEN
        PERFORM public.recompute_post_ai_provenance(OLD.post_id);
    END IF;
    IF TG_OP IN ('INSERT', 'UPDATE') THEN
        PERFORM public.recompute_post_ai_provenance(NEW.post_id);
    END IF;
    RETURN NULL;
END;
$$;


--
-- Name: post_assets_mature_sync(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.post_assets_mature_sync() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF TG_OP IN ('UPDATE', 'DELETE') THEN
        PERFORM public.recompute_post_mature(OLD.post_id);
    END IF;
    IF TG_OP IN ('INSERT', 'UPDATE') THEN
        PERFORM public.recompute_post_mature(NEW.post_id);
    END IF;
    RETURN NULL;
END;
$$;


--
-- Name: post_assets_search_text_trigger(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.post_assets_search_text_trigger() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    PERFORM rebuild_post_search_text(COALESCE(NEW.post_id, OLD.post_id));
    RETURN NULL;
END;
$$;


--
-- Name: post_initial_state_id(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.post_initial_state_id() RETURNS uuid
    LANGUAGE sql STABLE
    AS $$
    SELECT id FROM public.workflow_states
     WHERE domain = 'post' AND is_initial
     LIMIT 1
$$;


--
-- Name: FUNCTION post_initial_state_id(); Type: COMMENT; Schema: public; Owner: -
--

COMMENT ON FUNCTION public.post_initial_state_id() IS 'The `post` workflow domain''s entry-point state, as the DEFAULT for posts.state_id (ADR 0091 decision 7). A function because a column DEFAULT cannot hold a sub-select. Its job is to make "a post is born published" true of the SCHEMA rather than of each INSERT path in turn — the seeder, the API handler and every test fixture would otherwise each have to remember, and under the fail-closed read rule forgetting means the post is invisible to everybody including its author. Explicit writers (posts.createStateID) still choose, which is how a draft gets created.';


--
-- Name: post_is_mature(uuid); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.post_is_mature(p_post_id uuid) RETURNS boolean
    LANGUAGE sql STABLE
    AS $$
    SELECT EXISTS (
        SELECT 1
          FROM public.post_assets pa
          JOIN public.assets a ON a.id = pa.asset_id
         WHERE pa.post_id = p_post_id
           AND a.deleted_at IS NULL
           AND a.mature
    ) OR EXISTS (
        SELECT 1
          FROM public.posts p
          JOIN public.assets a
            ON a.id IN (p.cover_asset_id, p.cover_thumbnail_asset_id)
         WHERE p.id = p_post_id
           AND a.deleted_at IS NULL
           AND a.mature
    );
$$;


--
-- Name: post_tags_search_text_trigger(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.post_tags_search_text_trigger() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    PERFORM rebuild_post_search_text(COALESCE(NEW.post_id, OLD.post_id));
    RETURN NULL;
END;
$$;


--
-- Name: posts_cover_ai_provenance_sync(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.posts_cover_ai_provenance_sync() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF TG_OP = 'UPDATE'
       AND NEW.cover_asset_id IS NOT DISTINCT FROM OLD.cover_asset_id
       AND NEW.cover_thumbnail_asset_id IS NOT DISTINCT FROM OLD.cover_thumbnail_asset_id THEN
        RETURN NULL;
    END IF;
    PERFORM public.recompute_post_ai_provenance(NEW.id);
    RETURN NULL;
END;
$$;


--
-- Name: posts_cover_mature_sync(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.posts_cover_mature_sync() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF TG_OP = 'UPDATE'
       AND NEW.cover_asset_id IS NOT DISTINCT FROM OLD.cover_asset_id
       AND NEW.cover_thumbnail_asset_id IS NOT DISTINCT FROM OLD.cover_thumbnail_asset_id THEN
        RETURN NULL;
    END IF;
    PERFORM public.recompute_post_mature(NEW.id);
    RETURN NULL;
END;
$$;


--
-- Name: posts_search_text_trigger(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.posts_search_text_trigger() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    PERFORM rebuild_post_search_text(NEW.id);
    RETURN NEW;
END;
$$;


--
-- Name: rebuild_asset_search_text(uuid); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.rebuild_asset_search_text(p_asset_id uuid) RETURNS void
    LANGUAGE plpgsql
    AS $$
DECLARE field_text TEXT;
BEGIN
    SELECT COALESCE(STRING_AGG(CASE WHEN v.value_text IS NOT NULL THEN v.value_text WHEN v.value_options IS NOT NULL THEN array_to_string(v.value_options, ' ') ELSE NULL END, ' '), '')
    INTO field_text
    FROM asset_field_value v JOIN field_definition f ON f.id = v.field_id
    WHERE v.asset_id = p_asset_id AND f.searchable = TRUE AND f.status = 'active';
    UPDATE assets SET search_text =
        setweight(to_tsvector('english', COALESCE(title, '')), 'A') ||
        setweight(to_tsvector('english', COALESCE(description, '')), 'B') ||
        setweight(to_tsvector('english', ''), 'C') ||
        setweight(to_tsvector('english', COALESCE(field_text, '')), 'D') ||
        -- #1417: the resolved kind is vocabulary. One lexeme at D, or
        -- nothing at all when the resolver could not tell.
        setweight(to_tsvector('english',
            COALESCE(NULLIF(public.asset_view_kind(asset_type, file_extension), 'placeholder'), '')), 'D')
     WHERE id = p_asset_id;
END; $$;


--
-- Name: rebuild_collection_search_text(uuid); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.rebuild_collection_search_text(p_collection_id uuid) RETURNS void
    LANGUAGE plpgsql
    AS $$
BEGIN
    UPDATE collections SET search_text =
        setweight(to_tsvector('english', COALESCE(name, '')), 'A') ||
        setweight(to_tsvector('english', COALESCE(description, '')), 'B')
     WHERE id = p_collection_id;
END; $$;


--
-- Name: rebuild_post_search_text(uuid); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.rebuild_post_search_text(p_post_id uuid) RETURNS void
    LANGUAGE plpgsql
    AS $$
DECLARE member_docs TSVECTOR; post_tag_text TEXT;
BEGIN
    -- THE ENTRY LOCK (00067). First statement, before any aggregate: the
    -- document below is computed from three reads, and a row lock taken
    -- after them would order the writes while still letting the value
    -- be built from a world that had already moved.
    PERFORM 1 FROM public.posts WHERE id = p_post_id FOR NO KEY UPDATE;

    -- #1417: fold the member DOCUMENTS, not their text form. Serialising
    -- a tsvector and re-tokenising it turns its position and weight
    -- markers into lexemes (`1a`, `2a`, bare `3`); concatenation keeps
    -- each lexeme as the lexeme it is. Ordered by member id so a rebuild
    -- is deterministic whatever the membership order or the cover.
    SELECT COALESCE(public.tsvector_agg(COALESCE(a.search_text, ''::tsvector) ORDER BY a.id), ''::tsvector)
      INTO member_docs
      FROM post_assets pa JOIN assets a ON a.id = pa.asset_id
     WHERE pa.post_id = p_post_id
       AND a.deleted_at IS NULL
       -- #883: only members every caller could see standalone
       -- contribute their words to the shared post document.
       AND a.sensitivity = 'public'
       AND a.status = 'active'
       AND a.processing_status = 'ready';
    SELECT COALESCE(string_agg(tag, ' '), '') INTO post_tag_text FROM post_tags WHERE post_id = p_post_id;
    UPDATE posts SET search_text =
        setweight(to_tsvector('english', COALESCE(title, '')), 'A') ||
        setweight(to_tsvector('english', COALESCE(description, '')), 'B') ||
        setweight(to_tsvector('english', COALESCE(post_tag_text, '')), 'C') ||
        setweight(member_docs, 'D')
     WHERE id = p_post_id;
END; $$;


--
-- Name: recompute_post_ai_provenance(uuid); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.recompute_post_ai_provenance(p_post_id uuid) RETURNS void
    LANGUAGE plpgsql
    AS $$
DECLARE
    v_provenance text;
    v_pure       boolean;
BEGIN
    IF p_post_id IS NULL THEN
        RETURN;
    END IF;
    SELECT public.post_ai_provenance(p_post_id), public.post_ai_pure(p_post_id)
      INTO v_provenance, v_pure;
    UPDATE public.posts p
       SET ai_provenance = v_provenance,
           ai_pure       = v_pure
     WHERE p.id = p_post_id
       AND (p.ai_provenance IS DISTINCT FROM v_provenance
            OR p.ai_pure IS DISTINCT FROM v_pure);
END;
$$;


--
-- Name: recompute_post_mature(uuid); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.recompute_post_mature(p_post_id uuid) RETURNS void
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF p_post_id IS NULL THEN
        RETURN;
    END IF;
    UPDATE public.posts p
       SET mature = public.post_is_mature(p_post_id)
     WHERE p.id = p_post_id
       AND p.mature IS DISTINCT FROM public.post_is_mature(p_post_id);
END;
$$;


--
-- Name: refuse_mirror_over_existing_values(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.refuse_mirror_over_existing_values() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
DECLARE
    n bigint;
BEGIN
    IF NEW.mirrors_column IS NULL THEN
        RETURN NEW;
    END IF;
    IF TG_OP = 'UPDATE' AND OLD.mirrors_column IS NOT DISTINCT FROM NEW.mirrors_column THEN
        RETURN NEW;
    END IF;
    SELECT count(*) INTO n FROM public.asset_field_value WHERE field_id = NEW.id;
    IF n > 0 THEN
        RAISE EXCEPTION
            'field % already holds % stored value(s); clear them before declaring it a view onto assets.%',
            NEW.id, n, NEW.mirrors_column
            USING ERRCODE = '23514';
    END IF;
    SELECT count(*) INTO n FROM public.asset_field_value_history WHERE field_id = NEW.id;
    IF n > 0 THEN
        RAISE EXCEPTION
            'field % already holds % history row(s); clear them before declaring it a view onto assets.%',
            NEW.id, n, NEW.mirrors_column
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;


--
-- Name: refuse_mirrored_field_value(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.refuse_mirrored_field_value() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
DECLARE
    col text;
BEGIN
    SELECT mirrors_column INTO col
      FROM public.field_definition
     WHERE id = NEW.field_id;
    IF col IS NOT NULL THEN
        RAISE EXCEPTION
            'field % is a view onto assets.% and stores no value of its own; write the column',
            NEW.field_id, col
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;


--
-- Name: social_sweep_on_post_delete(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.social_sweep_on_post_delete() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    DELETE FROM likes WHERE target_kind = 'post' AND target_id = OLD.id;
    -- Comments cascade via comments.target then their replies via the
    -- parent_id FK (ON DELETE CASCADE).
    DELETE FROM comments WHERE target_kind = 'post' AND target_id = OLD.id;
    RETURN OLD;
END;
$$;


--
-- Name: storage_format_identification_puids_valid(text[]); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.storage_format_identification_puids_valid(p text[]) RETURNS boolean
    LANGUAGE sql IMMUTABLE
    AS $_$
    SELECT coalesce(bool_and(x ~ '^(x-)?fmt/[0-9]{1,6}$'), true) AND cardinality(p) <= 32
           AND cardinality(p) = (SELECT count(DISTINCT x) FROM unnest(p) AS x)
      FROM unnest(p) AS x;
$_$;


--
-- Name: storage_format_identifications_guard(); Type: FUNCTION; Schema: public; Owner: -
--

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


--
-- Name: storage_format_identify_enqueue(text); Type: FUNCTION; Schema: public; Owner: -
--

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


--
-- Name: storage_format_identify_on_original(); Type: FUNCTION; Schema: public; Owner: -
--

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


--
-- Name: storage_format_identify_on_version(); Type: FUNCTION; Schema: public; Owner: -
--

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


--
-- Name: team_closure_rebuild(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.team_closure_rebuild() RETURNS void
    LANGUAGE plpgsql
    AS $$
BEGIN
    TRUNCATE team_closure;
    -- Self-rows for every team
    INSERT INTO team_closure (ancestor_id, descendant_id, depth)
    SELECT id, id, 0 FROM teams;
    -- Transitive pairs via recursive walk
    INSERT INTO team_closure (ancestor_id, descendant_id, depth)
    SELECT ancestor, descendant, MIN(depth)
      FROM (
        WITH RECURSIVE walk(ancestor, descendant, depth) AS (
            SELECT parent_id, child_id, 1 FROM team_parents
            UNION ALL
            SELECT w.ancestor, tp.child_id, w.depth + 1
              FROM walk w
              JOIN team_parents tp ON tp.parent_id = w.descendant
        )
        SELECT * FROM walk
      ) AS pairs
    GROUP BY ancestor, descendant
    ON CONFLICT DO NOTHING;
END;
$$;


--
-- Name: team_parents_after_delete(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.team_parents_after_delete() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    PERFORM team_closure_rebuild();
    RETURN NULL;
END;
$$;


--
-- Name: team_parents_after_insert(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.team_parents_after_insert() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    INSERT INTO team_closure (ancestor_id, descendant_id, depth)
    SELECT ca.ancestor_id, cd.descendant_id, ca.depth + cd.depth + 1
      FROM team_closure ca
     CROSS JOIN team_closure cd
     WHERE ca.descendant_id = NEW.parent_id
       AND cd.ancestor_id   = NEW.child_id
    ON CONFLICT DO NOTHING;
    RETURN NULL;
END;
$$;


--
-- Name: team_parents_before_insert(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.team_parents_before_insert() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF EXISTS (
        SELECT 1 FROM team_closure
        WHERE ancestor_id   = NEW.child_id
          AND descendant_id = NEW.parent_id
    ) THEN
        RAISE EXCEPTION
            'team_parents: cycle detected (child % is already an ancestor of parent %)',
            NEW.child_id, NEW.parent_id
            USING ERRCODE = 'check_violation';
    END IF;
    RETURN NEW;
END;
$$;


--
-- Name: teams_insert_self_closure(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.teams_insert_self_closure() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    INSERT INTO team_closure (ancestor_id, descendant_id, depth)
    VALUES (NEW.id, NEW.id, 0)
    ON CONFLICT DO NOTHING;
    RETURN NEW;
END;
$$;


--
-- Name: tsvector_agg(tsvector); Type: AGGREGATE; Schema: public; Owner: -
--

CREATE AGGREGATE public.tsvector_agg(tsvector) (
    SFUNC = tsvector_concat,
    STYPE = tsvector
);


SET default_tablespace = '';

SET default_table_access_method = heap;

--
-- Name: activities; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.activities (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    activity_uri text NOT NULL,
    activity_type text NOT NULL,
    actor_uri text NOT NULL,
    actor_user_ref bigint,
    object_uri text,
    object_kind text,
    object_local_id text,
    target_uri text,
    to_uris jsonb DEFAULT '[]'::jsonb NOT NULL,
    cc_uris jsonb DEFAULT '[]'::jsonb NOT NULL,
    bto_uris jsonb DEFAULT '[]'::jsonb NOT NULL,
    bcc_uris jsonb DEFAULT '[]'::jsonb NOT NULL,
    audience_uris jsonb DEFAULT '[]'::jsonb NOT NULL,
    payload jsonb NOT NULL,
    signature_value text,
    signature_pubkey text,
    source text DEFAULT 'local'::text NOT NULL,
    published_at timestamp with time zone DEFAULT now() NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT activities_activity_type_check CHECK ((activity_type = ANY (ARRAY['Create'::text, 'Update'::text, 'Delete'::text, 'Follow'::text, 'Accept'::text, 'Reject'::text, 'Undo'::text, 'Like'::text, 'Announce'::text, 'Block'::text, 'Add'::text, 'Remove'::text, 'aa:Share'::text, 'aa:Unshare'::text, 'aa:RevokeShare'::text, 'aa:Approve'::text, 'aa:RequestChanges'::text, 'aa:MarkReviewed'::text, 'aa:Annotation'::text, 'aa:WorkflowTransition'::text, 'aa:AssetVersion'::text, 'aa:Subscribe'::text, 'aa:Mention'::text, 'aa:Provenance'::text]))),
    CONSTRAINT activities_object_kind_check CHECK (((object_kind IS NULL) OR (object_kind = ANY (ARRAY['post'::text, 'comment'::text, 'asset'::text, 'user'::text, 'collection'::text, 'workspace'::text, 'brand_kit'::text, 'message'::text, 'activity'::text])))),
    CONSTRAINT activities_source_check CHECK (((source = 'local'::text) OR (source ~~ 'https://%'::text)))
);


--
-- Name: ai_provider_call; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.ai_provider_call (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    provider text NOT NULL,
    model text NOT NULL,
    concern text NOT NULL,
    prompt_template text,
    prompt_version text,
    asset_id uuid,
    job_id uuid,
    input_hash text,
    input_tokens integer,
    output_tokens integer,
    duration_ms integer NOT NULL,
    estimated_cost_usd_micros bigint,
    status text DEFAULT 'success'::text NOT NULL,
    error_message text,
    actor_user_ref bigint,
    triggered_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT ai_provider_call_concern_check CHECK ((concern = ANY (ARRAY['complete'::text, 'embed'::text, 'transcribe'::text, 'tag'::text, 'caption'::text]))),
    CONSTRAINT ai_provider_call_status_check CHECK ((status = ANY (ARRAY['success'::text, 'rate_limited'::text, 'transient_error'::text, 'permanent_error'::text, 'budget_blocked'::text, 'privacy_blocked'::text])))
);


--
-- Name: api_tokens; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.api_tokens (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    user_ref bigint NOT NULL,
    name text NOT NULL,
    token_hash bytea NOT NULL,
    scopes text[] DEFAULT '{}'::text[] NOT NULL,
    expires_at timestamp with time zone,
    last_used_at timestamp with time zone,
    revoked_at timestamp with time zone,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    origin_server_id uuid
);


--
-- Name: asset_alternates; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.asset_alternates (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    asset_id uuid NOT NULL,
    label text NOT NULL,
    kind text DEFAULT 'authored'::text NOT NULL,
    object_hash text NOT NULL,
    content_type text DEFAULT 'application/octet-stream'::text NOT NULL,
    size_bytes bigint NOT NULL,
    origin_server_id uuid,
    created_by_user_ref bigint,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    metadata jsonb DEFAULT '{}'::jsonb NOT NULL,
    CONSTRAINT asset_alternates_kind_check CHECK (((length(kind) >= 1) AND (length(kind) <= 64))),
    CONSTRAINT asset_alternates_label_check CHECK (((length(label) >= 1) AND (length(label) <= 256))),
    CONSTRAINT asset_alternates_size_bytes_check CHECK ((size_bytes >= 0))
);


--
-- Name: asset_companions; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.asset_companions (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    asset_id uuid NOT NULL,
    companion_path text NOT NULL,
    object_hash text NOT NULL,
    content_type text DEFAULT 'application/octet-stream'::text NOT NULL,
    size_bytes bigint NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT asset_companions_companion_path_check CHECK (((length(companion_path) >= 1) AND (length(companion_path) <= 512))),
    CONSTRAINT asset_companions_size_bytes_check CHECK ((size_bytes >= 0))
);


--
-- Name: asset_embedding_d768; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.asset_embedding_d768 (
    asset_id uuid NOT NULL,
    provider text NOT NULL,
    model text NOT NULL,
    modality public.ai_embedding_modality NOT NULL,
    embedding public.vector(768) NOT NULL,
    content_hash text,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL
);


--
-- Name: asset_field_value; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.asset_field_value (
    asset_id uuid NOT NULL,
    field_id uuid NOT NULL,
    value_text text,
    value_num double precision,
    value_date timestamp with time zone,
    value_options text[],
    value_ref uuid,
    set_by text DEFAULT 'manual'::text NOT NULL,
    set_at timestamp with time zone DEFAULT now() NOT NULL,
    set_by_user_ref bigint,
    CONSTRAINT asset_field_value_set_by_check CHECK ((set_by = ANY (ARRAY['manual'::text, 'exif'::text, 'iptc'::text, 'xmp'::text, 'api'::text, 'import'::text, 'computed'::text, 'default'::text])))
);


--
-- Name: COLUMN asset_field_value.value_ref; Type: COMMENT; Schema: public; Owner: -
--

COMMENT ON COLUMN public.asset_field_value.value_ref IS 'UUID reference value for ref-typed fields. The _ref suffix follows the table''s local multi-type value-column convention (sibling to value_text / value_num / value_date / value_options), distinct from the schema-wide BIGINT-FK _ref rule.';


--
-- Name: asset_field_value_history; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.asset_field_value_history (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    asset_id uuid NOT NULL,
    field_id uuid NOT NULL,
    old_value jsonb,
    new_value jsonb,
    changed_at timestamp with time zone DEFAULT now() NOT NULL,
    changed_by_user_ref bigint,
    set_by text DEFAULT 'manual'::text NOT NULL
);


--
-- Name: asset_preservation_events; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.asset_preservation_events (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    asset_id uuid NOT NULL,
    source text DEFAULT 'local'::text NOT NULL,
    event_type text DEFAULT 'fixity-check'::text NOT NULL,
    occurred_at timestamp with time zone DEFAULT now() NOT NULL,
    outcome text NOT NULL,
    outcome_reason text NOT NULL,
    algorithm text,
    object_hash text NOT NULL,
    variant_key text NOT NULL,
    observed_generation bigint NOT NULL,
    observed_sha256 text,
    observed_size_bytes bigint,
    recorded_sha256 text,
    fixity_status text NOT NULL,
    sweep_run_id uuid,
    sweep_run_ref uuid,
    agent_name text NOT NULL,
    agent_version text,
    format_identification_id uuid,
    puid text,
    CONSTRAINT asset_preservation_events_pkey PRIMARY KEY (id),
    CONSTRAINT asset_preservation_events_asset_id_fkey FOREIGN KEY (asset_id) REFERENCES public.assets(id) ON DELETE CASCADE,
    CONSTRAINT asset_preservation_events_sweep_run_ref_fkey FOREIGN KEY (sweep_run_ref) REFERENCES public.storage_sweep_runs(id) ON DELETE SET NULL,
    -- #1594 (migration 00106): the identification a format-identification event records.
    CONSTRAINT asset_preservation_events_format_identification_fkey FOREIGN KEY (format_identification_id) REFERENCES public.storage_format_identifications(id),
    -- Only this instance's own events: fixity checks and, since 00106, format identifications.
    CONSTRAINT asset_preservation_events_source_check CHECK (source = 'local'::text),
    CONSTRAINT asset_preservation_events_event_type_check CHECK (event_type = ANY (ARRAY['fixity-check'::text, 'format-identification'::text])),
    -- Each fixity-check reason is bound to its outcome and to the evidence it claims.
    CONSTRAINT asset_preservation_events_outcome_check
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
    CONSTRAINT asset_preservation_events_algorithm_check
        CHECK (algorithm IS NULL OR algorithm = 'sha256'::text),
    -- A digest is reported with its algorithm and size, or not at all.
    CONSTRAINT asset_preservation_events_observed_check
        CHECK (((observed_sha256 IS NULL) = (algorithm IS NULL)) AND ((observed_sha256 IS NULL) = (observed_size_bytes IS NULL))),
    CONSTRAINT asset_preservation_events_hash_check
        CHECK (object_hash ~ '^[0-9a-f]{64}$'::text
               AND (observed_sha256 IS NULL OR observed_sha256 ~ '^[0-9a-f]{64}$'::text)
               AND (recorded_sha256 IS NULL OR recorded_sha256 ~ '^[0-9a-f]{64}$'::text)),
    CONSTRAINT asset_preservation_events_variant_key_check
        CHECK (length(variant_key) >= 1 AND length(variant_key) <= 256),
    CONSTRAINT asset_preservation_events_sizes_check
        CHECK (observed_generation >= 0 AND (observed_size_bytes IS NULL OR observed_size_bytes >= 0)),
    CONSTRAINT asset_preservation_events_fixity_status_check
        CHECK (fixity_status = ANY (ARRAY['verified'::text, 'unverifiable'::text, 'mismatch'::text, 'missing'::text])),
    -- The live reference, while it exists, is the snapshot.
    CONSTRAINT asset_preservation_events_sweep_run_check
        CHECK (sweep_run_ref IS NULL OR sweep_run_ref = sweep_run_id),
    CONSTRAINT asset_preservation_events_agent_check
        CHECK (length(agent_name) >= 1 AND length(agent_name) <= 128 AND (agent_version IS NULL OR length(agent_version) <= 64)),
    -- Each type's own columns (00106).
    CONSTRAINT asset_preservation_events_kind_check
        CHECK ((event_type = 'fixity-check'::text AND format_identification_id IS NULL AND puid IS NULL)
               OR (event_type = 'format-identification'::text AND format_identification_id IS NOT NULL
                   AND puid IS NOT NULL AND puid ~ '^(x-)?fmt/[0-9]{1,6}$'::text AND outcome = 'success'::text
                   AND outcome_reason = 'unique_byte_match'::text AND variant_key = 'original'::text
                   AND algorithm IS NOT NULL AND algorithm = 'sha256'::text
                   AND observed_sha256 IS NOT NULL AND observed_sha256 = object_hash AND recorded_sha256 IS NULL
                   AND fixity_status = 'verified'::text AND sweep_run_id IS NULL AND sweep_run_ref IS NULL))
);


--
-- Name: TABLE asset_preservation_events; Type: COMMENT; Schema: public; Owner: -
--

COMMENT ON TABLE public.asset_preservation_events IS 'An asset''s preservation history (#1598, ADR 0101, spec v1 §17.4): append-only PREMIS-style events, one per asset per observation. Local fixity-check events, and local format-identification events for a verified identification of the asset''s original (#1594), each type with its own constraints. object_hash/variant_key are the only file reference: no storage path or free text. sweep_run_id is an immutable snapshot that outlives the run row; sweep_run_ref is the live FK.';


--
-- Name: asset_preservation_events_sweep_item_key; Type: INDEX; Schema: public; Owner: -
--

CREATE UNIQUE INDEX asset_preservation_events_sweep_item_key
    ON public.asset_preservation_events USING btree (sweep_run_id, asset_id, object_hash, variant_key, observed_generation, outcome_reason)
    WHERE (sweep_run_id IS NOT NULL);


--
-- Name: asset_preservation_events_asset_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX asset_preservation_events_asset_idx
    ON public.asset_preservation_events USING btree (asset_id, occurred_at DESC);


--
-- Name: asset_preservation_events_format_identification_key; Type: INDEX; Schema: public; Owner: -
--

CREATE UNIQUE INDEX asset_preservation_events_format_identification_key ON public.asset_preservation_events USING btree (asset_id, format_identification_id) WHERE (event_type = 'format-identification'::text);


--
-- Name: asset_preservation_events_sweep_run_ref_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX asset_preservation_events_sweep_run_ref_idx
    ON public.asset_preservation_events USING btree (sweep_run_ref) WHERE (sweep_run_ref IS NOT NULL);


--
-- Name: asset_subtitle_tracks; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.asset_subtitle_tracks (
    asset_id uuid NOT NULL,
    lang text NOT NULL,
    label text DEFAULT ''::text NOT NULL,
    file_hash text NOT NULL,
    source_format text NOT NULL,
    confidence real DEFAULT 1.0 NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT asset_subtitle_tracks_confidence_check CHECK (((confidence >= (0)::double precision) AND (confidence <= (1)::double precision))),
    CONSTRAINT asset_subtitle_tracks_lang_check CHECK (((lang ~ '^[A-Za-z]{1,8}(-[A-Za-z0-9]{1,8}){0,4}$'::text) OR (lang = 'und'::text))),
    CONSTRAINT asset_subtitle_tracks_source_format_check CHECK ((source_format = ANY (ARRAY['vtt'::text, 'srt'::text, 'ssa'::text, 'ass'::text, 'sub'::text, 'idx'::text, 'whisper'::text])))
);


--
-- Name: TABLE asset_subtitle_tracks; Type: COMMENT; Schema: public; Owner: -
--

COMMENT ON TABLE public.asset_subtitle_tracks IS 'Subtitle / caption tracks attached to video or audio assets. NOT first-class assets — excluded from asset counts. FK + CASCADE binds tracks to their parent. Phase 1.18.B-3.';


--
-- Name: COLUMN asset_subtitle_tracks.confidence; Type: COMMENT; Schema: public; Owner: -
--

COMMENT ON COLUMN public.asset_subtitle_tracks.confidence IS 'Quality of the source-to-VTT conversion. 1.0 for text-based sources; lower for OCR''d bitmap sources (IDX). UI surfaces a warning below 0.8.';


--
-- Name: asset_tag; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.asset_tag (
    asset_id uuid NOT NULL,
    tag text NOT NULL,
    added_at timestamp with time zone DEFAULT now() NOT NULL,
    source text DEFAULT 'manual'::text NOT NULL,
    confidence real,
    created_by_provider text,
    created_by_model text,
    CONSTRAINT asset_tag_confidence_check CHECK (((confidence IS NULL) OR ((confidence >= (0.0)::double precision) AND (confidence <= (1.0)::double precision)))),
    CONSTRAINT asset_tag_source_check CHECK ((source = ANY (ARRAY['manual'::text, 'ai'::text, 'import'::text])))
);


--
-- Name: asset_type_acls; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.asset_type_acls (
    asset_type_ref bigint NOT NULL,
    principal_type text NOT NULL,
    principal_id text NOT NULL,
    permission text NOT NULL,
    granted_at timestamp with time zone DEFAULT now() NOT NULL,
    granted_by_user_ref bigint,
    expires_at timestamp with time zone,
    CONSTRAINT asset_type_acls_permission_check CHECK ((permission = ANY (ARRAY['read'::text, 'write'::text, 'admin'::text]))),
    CONSTRAINT asset_type_acls_principal_type_check CHECK ((principal_type = ANY (ARRAY['user'::text, 'role'::text, 'team'::text])))
);


--
-- Name: asset_types; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.asset_types (
    ref bigint NOT NULL,
    name character varying(200),
    allowed_extensions text,
    order_by bigint,
    config_options text,
    push_metadata integer,
    colour bigint,
    icon text,
    tab bigint,
    pull_images smallint
);


--
-- Name: asset_visual_embedding; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.asset_visual_embedding (
    asset_id uuid NOT NULL,
    embedding public.vector(768) NOT NULL,
    model text NOT NULL,
    checkpoint text NOT NULL,
    provider text NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL
);


--
-- Name: asset_version_files; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.asset_version_files (
    version_id uuid NOT NULL,
    role text NOT NULL,
    object_hash text NOT NULL,
    size_bytes bigint NOT NULL,
    media_type text NOT NULL,
    derived_from_hash text,
    derived_variant_key text,
    CONSTRAINT asset_version_files_pkey PRIMARY KEY (version_id, role),
    CONSTRAINT asset_version_files_version_id_fkey FOREIGN KEY (version_id) REFERENCES public.asset_versions(id) ON DELETE CASCADE,
    CONSTRAINT asset_version_files_object_hash_fkey FOREIGN KEY (object_hash) REFERENCES public.storage_objects(hash) ON DELETE RESTRICT,
    CONSTRAINT asset_version_files_role_check CHECK (role = ANY (ARRAY['original'::text, 'preview'::text, 'access'::text])),
    CONSTRAINT asset_version_files_derived_check
        CHECK ((role = 'original'::text) = ((derived_from_hash IS NULL) AND (derived_variant_key IS NULL))),
    CONSTRAINT asset_version_files_hash_check
        CHECK ((object_hash ~ '^[0-9a-f]{64}$'::text) AND ((derived_from_hash IS NULL) OR (derived_from_hash ~ '^[0-9a-f]{64}$'::text))),
    CONSTRAINT asset_version_files_size_check CHECK ((size_bytes >= 0) AND (length(media_type) >= 1)),
    CONSTRAINT asset_version_files_variant_key_check
        CHECK ((derived_variant_key IS NULL) OR ((length(derived_variant_key) >= 1) AND (length(derived_variant_key) <= 256)))
);


--
-- Name: TABLE asset_version_files; Type: COMMENT; Schema: public; Owner: -
--

COMMENT ON TABLE public.asset_version_files IS 'The sealed file set of an asset version (#1596): written only by asset_version_seal() in the transaction that claimed the version, and never changed afterwards.';


--
-- Name: asset_version_files_object_hash_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX asset_version_files_object_hash_idx ON public.asset_version_files USING btree (object_hash);


--
-- Name: asset_versions; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.asset_versions (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    asset_id uuid NOT NULL,
    number bigint NOT NULL,
    predecessor_id uuid,
    origin text NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    created_by_user_ref bigint,
    original_hash text NOT NULL,
    original_size_bytes bigint NOT NULL,
    original_media_type text NOT NULL,
    original_extension text,
    original_basename text,
    original_basename_source text DEFAULT 'unknown'::text NOT NULL,
    sealed_xid xid8,
    sealed_at timestamp with time zone,
    announced_at timestamp with time zone,
    CONSTRAINT asset_versions_pkey PRIMARY KEY (id),
    CONSTRAINT asset_versions_asset_id_fkey FOREIGN KEY (asset_id) REFERENCES public.assets(id) ON DELETE CASCADE,
    CONSTRAINT asset_versions_asset_number_key UNIQUE (asset_id, number),
    CONSTRAINT asset_versions_asset_id_id_key UNIQUE (asset_id, id),
    CONSTRAINT asset_versions_predecessor_fkey FOREIGN KEY (asset_id, predecessor_id) REFERENCES public.asset_versions(asset_id, id),
    CONSTRAINT asset_versions_original_hash_fkey FOREIGN KEY (original_hash) REFERENCES public.storage_objects(hash) ON DELETE RESTRICT,
    CONSTRAINT asset_versions_number_check CHECK (number >= 1),
    CONSTRAINT asset_versions_chain_check CHECK (((number = 1) = (predecessor_id IS NULL)) AND (predecessor_id IS DISTINCT FROM id)),
    CONSTRAINT asset_versions_origin_check
        CHECK (origin = ANY (ARRAY['ingest'::text, 'replacement'::text, 'rendition'::text, 'backfill_current'::text])),
    CONSTRAINT asset_versions_origin_number_check
        CHECK ((origin <> ALL (ARRAY['replacement'::text, 'rendition'::text])) OR (number > 1)),
    CONSTRAINT asset_versions_original_check
        CHECK ((original_hash ~ '^[0-9a-f]{64}$'::text) AND (original_size_bytes >= 0) AND (length(original_media_type) >= 1)),
    CONSTRAINT asset_versions_original_basename_known_check
        CHECK ((original_basename IS NULL) = (original_basename_source = 'unknown'::text)),
    CONSTRAINT asset_versions_original_basename_source_check
        CHECK (original_basename_source = ANY (ARRAY['upload_request'::text, 'client_reported'::text, 'unknown'::text])),
    CONSTRAINT asset_versions_original_basename_safe_check
        CHECK ((original_basename IS NULL) OR ((octet_length(original_basename) >= 1) AND (octet_length(original_basename) <= 255)
               AND (original_basename <> ALL (ARRAY['.'::text, '..'::text])) AND (strpos(original_basename, '/'::text) = 0)
               AND (strpos(original_basename, '\'::text) = 0)
               AND (original_basename !~ '[\x01-\x1f\x7f-\x9f؜‎‏‪-‮⁦-⁩]'::text))),
    CONSTRAINT asset_versions_seal_check CHECK ((sealed_at IS NULL) OR (sealed_xid IS NOT NULL)),
    CONSTRAINT asset_versions_announced_check CHECK ((announced_at IS NULL) OR (sealed_at IS NOT NULL))
);


--
-- Name: TABLE asset_versions; Type: COMMENT; Schema: public; Owner: -
--

COMMENT ON TABLE public.asset_versions IS 'Immutable, numbered, predecessor-linked versions of a LOCAL asset (#1596). A version is a draft until asset_version_seal() fixes its file set; nothing is announced to peers yet. origin backfill_current is a snapshot of the bytes present when migration 00084 ran, not an ingest record.';


--
-- Name: asset_versions_one_successor; Type: INDEX; Schema: public; Owner: -
--

CREATE UNIQUE INDEX asset_versions_one_successor
    ON public.asset_versions USING btree (predecessor_id) WHERE (predecessor_id IS NOT NULL);


--
-- Name: asset_versions_original_hash_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX asset_versions_original_hash_idx ON public.asset_versions USING btree (original_hash);


--
-- Name: assets; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.assets (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    title text DEFAULT ''::text NOT NULL,
    description text DEFAULT ''::text NOT NULL,
    asset_type bigint NOT NULL,
    owner_user_ref bigint,
    status text DEFAULT 'active'::text NOT NULL,
    file_hash text,
    file_extension text,
    file_size_bytes bigint,
    access integer DEFAULT 0 NOT NULL,
    is_transcoding boolean DEFAULT false NOT NULL,
    metadata jsonb DEFAULT '{}'::jsonb NOT NULL,
    origin_server_id uuid,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    deleted_at timestamp with time zone,
    search_text tsvector,
    state_id uuid,
    team_id uuid,
    processing_status text DEFAULT 'ready'::text NOT NULL,
    thumbhash bytea,
    processing_attempts integer DEFAULT 0 NOT NULL,
    processing_error text,
    processing_started_at timestamp with time zone,
    processing_finished_at timestamp with time zone,
    sensitivity text DEFAULT 'public'::text NOT NULL,
    page_count integer,
    deleted_reason text,
    deleted_by_user_ref bigint,
    mature boolean DEFAULT false NOT NULL,
    ai_provenance text,
    original_basename text,
    original_basename_source text DEFAULT 'unknown'::text NOT NULL,
    current_version_id uuid,
    CONSTRAINT assets_ai_provenance_check CHECK (((ai_provenance IS NULL) OR (ai_provenance = ANY (ARRAY['none'::text, 'assisted'::text, 'generated'::text])))),
    CONSTRAINT assets_original_basename_known_check CHECK (((original_basename IS NULL) = (original_basename_source = 'unknown'::text))),
    CONSTRAINT assets_original_basename_safe_check CHECK (((original_basename IS NULL) OR ((octet_length(original_basename) >= 1) AND (octet_length(original_basename) <= 255) AND (original_basename <> ALL (ARRAY['.'::text, '..'::text])) AND (strpos(original_basename, '/'::text) = 0) AND (strpos(original_basename, '\'::text) = 0) AND (original_basename !~ '[\x01-\x1f\x7f-\x9f\u061c\u200e\u200f\u202a-\u202e\u2066-\u2069]'::text)))),
    CONSTRAINT assets_original_basename_source_check CHECK ((original_basename_source = ANY (ARRAY['upload_request'::text, 'client_reported'::text, 'unknown'::text]))),
    CONSTRAINT assets_processing_status_check CHECK ((processing_status = ANY (ARRAY['pending'::text, 'processing'::text, 'ready'::text, 'failed'::text]))),
    CONSTRAINT assets_sensitivity_check CHECK ((sensitivity = ANY (ARRAY['public'::text, 'team'::text, 'restricted'::text, 'embargo'::text]))),
    CONSTRAINT assets_status_check CHECK ((status = ANY (ARRAY['draft'::text, 'active'::text, 'archived'::text])))
);


--
-- Name: COLUMN assets.current_version_id; Type: COMMENT; Schema: public; Owner: -
--

COMMENT ON COLUMN public.assets.current_version_id IS 'The version whose original is this asset''s file (#1596). Set only by the version machinery; a local asset has one exactly when it has bytes.';


--
-- Name: COLUMN assets.sensitivity; Type: COMMENT; Schema: public; Owner: -
--

COMMENT ON COLUMN public.assets.sensitivity IS 'Intrinsic sensitivity tier (public / team / restricted / embargo). Consumed by the federation outbox sender-refusal gate (1.22.I-g) + the inbox receiver-defense gate (1.22.I-h activated at I-i) when activities target this asset. Default ''public'' matches the pre-arc plaintext-everywhere behavior; operator-explicit upgrades are the load-bearing flow.';


--
-- Name: COLUMN assets.page_count; Type: COMMENT; Schema: public; Owner: -
--

COMMENT ON COLUMN public.assets.page_count IS 'For paginated assets (PDF today; comics + ebooks later), the total page count extracted by the metadata pipeline. NULL = not paginated OR extractor has not run yet; both are read the same way by clients.';


--
-- Name: COLUMN assets.ai_provenance; Type: COMMENT; Schema: public; Owner: -
--

COMMENT ON COLUMN public.assets.ai_provenance IS 'The MAKER''S DECLARATION about generative-AI involvement in this work (#1167, ADR 0094). Three declared values — `none` (the maker declares no generative AI was involved), `assisted` (AI used in part: upscaling, inpainting, an AI-generated texture on hand-made geometry), `generated` (substantially AI-generated) — plus NULL, which means UNDECLARED: nobody was asked. ⚠️ NULL IS NOT `none`. The column is nullable and unbackfilled precisely so the rows predating the feature do not assert a disclaimer their makers never made; a reader that renders NULL as "no AI" is lying on the artist''s behalf. ⚠️ A DECLARATION IS NOT A PERMISSION (ADR 0094 §4): this is orthogonal to `sensitivity` and to `mature`; it is a FILTER a viewer may apply to their own feed and never a GATE that withholds the work from others, and nothing derived from the asset — search text, facets, suggest, thumbhash, embeddings, counts, covers — is withheld on account of it. That property is what keeps this column cheap and it holds only while nothing gates on it. Extraction may one day CORROBORATE `generated`/`assisted` from `Iptc4xmpExt:DigitalSourceType` on an UNDECLARED work, and may NEVER establish `none`: the IPTC vocabulary has no term meaning "no AI", so absence of an AI term is not evidence of absence (ADR 0094 §3). Does not federate yet — the v1 envelope rejects unknown top-level fields; the wire mapping is pre-decided in ADR 0094 §6.';


--
-- Name: COLUMN assets.original_basename; Type: COMMENT; Schema: public; Owner: -
--

COMMENT ON COLUMN public.assets.original_basename IS 'The base name the upload request carried (#1595): untrusted, never a path, never an attestation of a name on a user''s disk. Write-once. NULL exactly when original_basename_source is unknown.';


--
-- Name: COLUMN assets.original_basename_source; Type: COMMENT; Schema: public; Owner: -
--

COMMENT ON COLUMN public.assets.original_basename_source IS 'Where original_basename came from (#1595): upload_request (the upload request itself, via its receipt), client_reported (backfilled from editable metadata.original_filename), unknown. Write-once.';


--
-- Name: audit_events; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.audit_events (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    event_type text NOT NULL,
    occurred_at timestamp with time zone DEFAULT now() NOT NULL,
    subject_user_ref bigint,
    actor_user_ref bigint,
    ip inet,
    user_agent text,
    metadata jsonb DEFAULT '{}'::jsonb NOT NULL,
    legal_hold boolean DEFAULT false NOT NULL,
    category text GENERATED ALWAYS AS (split_part(event_type, '.'::text, 1)) STORED
);


--
-- Name: audit_retention_policy; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.audit_retention_policy (
    category text NOT NULL,
    retention interval NOT NULL,
    updated_by bigint,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT audit_retention_policy_positive CHECK ((retention > '00:00:00'::interval))
);


--
-- Name: brush_pack_stamps; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.brush_pack_stamps (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    pack_id uuid NOT NULL,
    abr_id text,
    label text,
    width integer NOT NULL,
    height integer NOT NULL,
    storage_key text NOT NULL,
    spacing double precision DEFAULT 0.1 NOT NULL,
    align_to_path boolean DEFAULT false NOT NULL,
    size_jitter double precision,
    opacity_jitter double precision,
    angle_jitter double precision,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT brush_pack_stamps_angle_jitter_check CHECK (((angle_jitter IS NULL) OR ((angle_jitter >= (0)::double precision) AND (angle_jitter <= (360)::double precision)))),
    CONSTRAINT brush_pack_stamps_height_check CHECK ((height > 0)),
    CONSTRAINT brush_pack_stamps_opacity_jitter_check CHECK (((opacity_jitter IS NULL) OR ((opacity_jitter >= (0)::double precision) AND (opacity_jitter <= (1)::double precision)))),
    CONSTRAINT brush_pack_stamps_size_jitter_check CHECK (((size_jitter IS NULL) OR ((size_jitter >= (0)::double precision) AND (size_jitter <= (1)::double precision)))),
    CONSTRAINT brush_pack_stamps_spacing_check CHECK (((spacing > (0)::double precision) AND (spacing <= (10)::double precision))),
    CONSTRAINT brush_pack_stamps_width_check CHECK ((width > 0))
);


--
-- Name: brush_packs; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.brush_packs (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    owner_user_ref bigint NOT NULL,
    name text NOT NULL,
    source_file text,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    origin_server_id uuid
);


--
-- Name: capabilities; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.capabilities (
    code text NOT NULL,
    description text DEFAULT ''::text NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    required_license_feature text
);


--
-- Name: collection_acls; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.collection_acls (
    collection_id uuid NOT NULL,
    principal_type text NOT NULL,
    principal_id text NOT NULL,
    permission text NOT NULL,
    granted_at timestamp with time zone DEFAULT now() NOT NULL,
    granted_by_user_ref bigint,
    expires_at timestamp with time zone,
    CONSTRAINT collection_acls_permission_check CHECK ((permission = ANY (ARRAY['read'::text, 'write'::text, 'admin'::text]))),
    CONSTRAINT collection_acls_principal_type_check CHECK ((principal_type = ANY (ARRAY['user'::text, 'role'::text, 'team'::text])))
);


--
-- Name: collection_field_value; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.collection_field_value (
    collection_id uuid NOT NULL,
    field_id uuid NOT NULL,
    value_text text,
    value_num double precision,
    value_date timestamp with time zone,
    value_options text[],
    value_ref uuid,
    set_by text DEFAULT 'manual'::text NOT NULL,
    set_at timestamp with time zone DEFAULT now() NOT NULL,
    set_by_user_ref bigint,
    CONSTRAINT collection_field_value_set_by_check CHECK ((set_by = ANY (ARRAY['manual'::text, 'api'::text, 'import'::text, 'computed'::text])))
);


--
-- Name: collection_field_value_history; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.collection_field_value_history (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    collection_id uuid NOT NULL,
    field_id uuid NOT NULL,
    old_value jsonb,
    new_value jsonb,
    set_by text DEFAULT 'manual'::text NOT NULL,
    changed_by_user_ref bigint,
    changed_at timestamp with time zone DEFAULT now() NOT NULL
);


--
-- Name: collection_posts; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.collection_posts (
    collection_id uuid NOT NULL,
    post_id uuid NOT NULL,
    sort_order integer DEFAULT 0 NOT NULL,
    pinned boolean DEFAULT true NOT NULL,
    expires_at timestamp with time zone,
    added_at timestamp with time zone DEFAULT now() NOT NULL
);


--
-- Name: collection_resources; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.collection_resources (
    collection_id uuid NOT NULL,
    asset_id uuid NOT NULL,
    sort_order integer DEFAULT 0 NOT NULL,
    pinned boolean DEFAULT true NOT NULL,
    expires_at timestamp with time zone,
    added_at timestamp with time zone DEFAULT now() NOT NULL
);


--
-- Name: collections; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.collections (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    owner_user_ref bigint NOT NULL,
    name text NOT NULL,
    description text DEFAULT ''::text NOT NULL,
    visibility text DEFAULT 'private'::text NOT NULL,
    membership text DEFAULT 'manual'::text NOT NULL,
    expires_at timestamp with time zone,
    purpose text,
    origin_server_id uuid,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    search_text tsvector,
    smart_query text,
    deleted_at timestamp with time zone,
    deleted_reason text,
    deleted_by_user_ref bigint,
    cover_asset_id uuid,
    featured_cover_asset_id uuid,
    featured_cover_focal_x double precision,
    featured_cover_focal_y double precision,
    cover_focal_x double precision,
    cover_focal_y double precision,
    featured_cover_zoom double precision,
    cover_zoom double precision,
    CONSTRAINT collections_cover_focal_check CHECK ((((cover_focal_x IS NULL) AND (cover_focal_y IS NULL)) OR (((cover_focal_x >= (0)::double precision) AND (cover_focal_x <= (1)::double precision)) AND ((cover_focal_y >= (0)::double precision) AND (cover_focal_y <= (1)::double precision))))),
    CONSTRAINT collections_cover_zoom_check CHECK (((cover_zoom IS NULL) OR ((cover_zoom >= (1)::double precision) AND (cover_zoom <= (4)::double precision)))),
    CONSTRAINT collections_featured_cover_focal_check CHECK ((((featured_cover_focal_x IS NULL) AND (featured_cover_focal_y IS NULL)) OR (((featured_cover_focal_x >= (0)::double precision) AND (featured_cover_focal_x <= (1)::double precision)) AND ((featured_cover_focal_y >= (0)::double precision) AND (featured_cover_focal_y <= (1)::double precision))))),
    CONSTRAINT collections_featured_cover_zoom_check CHECK (((featured_cover_zoom IS NULL) OR ((featured_cover_zoom >= (1)::double precision) AND (featured_cover_zoom <= (4)::double precision)))),
    CONSTRAINT collections_membership_check CHECK ((membership = ANY (ARRAY['manual'::text, 'query'::text, 'hybrid'::text]))),
    CONSTRAINT collections_visibility_check CHECK ((visibility = ANY (ARRAY['private'::text, 'org-only'::text, 'followers'::text, 'explicit-share'::text, 'public'::text])))
);


--
-- Name: COLUMN collections.smart_query; Type: COMMENT; Schema: public; Owner: -
--

COMMENT ON COLUMN public.collections.smart_query IS 'DSL query string that was executed to populate this collection. PROVENANCE ONLY (ADR 0091, #1259): it records which search produced this STATIC set, for display and for a refresh the reader invokes deliberately. It is never an input to a read path. Membership in collection_resources is the only membership truth, and a collection saved from a search materialises its members at save time.';


--
-- Name: COLUMN collections.cover_asset_id; Type: COMMENT; Schema: public; Owner: -
--

COMMENT ON COLUMN public.collections.cover_asset_id IS 'Curator-chosen cover picture (#1027): any asset the curator may PICTURE, not necessarily a member. NULL means compose the derived mosaic from members instead. Read path (collections.ComposeCovers) re-checks the viewer''s picture plane and falls back to the mosaic when the override is unrenderable for them — a withheld cover must never render blank. ON DELETE SET NULL so a hard-deleted asset reverts the collection to its mosaic rather than dangling. Does NOT federate: a local asset id names something that exists only on this server (ADR 0083''s exclusion criterion, applied by analogy).';


--
-- Name: COLUMN collections.featured_cover_asset_id; Type: COMMENT; Schema: public; Owner: -
--

COMMENT ON COLUMN public.collections.featured_cover_asset_id IS 'Curator-chosen cover for the FEATURED RAIL specifically (#1207). The rail card is locked to 890:500 while a collection card is 4:3 (#1334), so one picture is not the best answer for both. NULL means no separate choice: the rail falls back to cover_asset_id, then to the derived hero-card cover, each rung re-checked against the viewer''s picture plane so a withheld cover falls back rather than rendering blank. ON DELETE SET NULL, and does NOT federate — same reasoning as cover_asset_id (see migration 00046).';


--
-- Name: COLUMN collections.featured_cover_focal_x; Type: COMMENT; Schema: public; Owner: -
--

COMMENT ON COLUMN public.collections.featured_cover_focal_x IS 'Horizontal focal point for the featured rail''s 890:500 crop, as a FRACTION of the picture''s width (0 = left edge, 1 = right edge). Maps directly to CSS object-position, and is a fraction rather than a pixel offset so it stays correct across preview rungs and viewport sizes. NULL means centre (the CSS default), which is distinct from an explicit 0.5 so the editor''s reset is a clear rather than a re-set. Paired with featured_cover_focal_y by collections_featured_cover_focal_check: both NULL or both in 0..1.';


--
-- Name: COLUMN collections.featured_cover_focal_y; Type: COMMENT; Schema: public; Owner: -
--

COMMENT ON COLUMN public.collections.featured_cover_focal_y IS 'Vertical focal point for the featured rail''s 890:500 crop, as a FRACTION of the picture''s height (0 = top edge, 1 = bottom edge). See featured_cover_focal_x for why it is a fraction, why NULL means centre, and why the two are constrained together.';


--
-- Name: COLUMN collections.cover_focal_x; Type: COMMENT; Schema: public; Owner: -
--

COMMENT ON COLUMN public.collections.cover_focal_x IS 'Horizontal focal point for the collection cover''s 4:3 crop, as a FRACTION of the picture''s width (0 = left edge, 1 = right edge, #1207). THE DESTINATION IS 4:3, NOT A SQUARE (#1334): CollectionCard paints a chosen cover inside an `aspect-[4/3]` tile on the hub, on a profile and in search, and that tile is the only collection surface that crops this picture. The square is the tempting wrong answer because `col` IS one (fit=cover at 320px, a 320x320 centre-crop, the rendition every small collection thumbnail is made of), but `col` is a SOURCE and not a destination; a curator positioned against it would be shown a region the card never displays. A crop marquee locks to the dimensions of the thing that renders it. Separate from featured_cover_focal_x because the rail card is 890:500, and one fraction cannot be right for two shapes. Maps directly to CSS object-position, and is a fraction rather than a pixel offset so it stays correct across preview rungs and viewport sizes. NULL means centre (the CSS default), distinct from an explicit 0.5 so the editor''s reset is a clear rather than a re-set. Paired with cover_focal_y by collections_cover_focal_check: both NULL or both in 0..1. Cleared when the cover picture is swapped or removed and no new framing is supplied (#1333), because a fraction chosen against one photograph means nothing on the next. ⚠️ Chosen against the ORIGINAL picture, so a consumer honours it by rendering a `contain` rung with object-position; applying it to `col` crops an already-centre-cropped square and lands somewhere nobody picked.';


--
-- Name: COLUMN collections.cover_focal_y; Type: COMMENT; Schema: public; Owner: -
--

COMMENT ON COLUMN public.collections.cover_focal_y IS 'Vertical focal point for the collection cover''s 4:3 crop, as a FRACTION of the picture''s height (0 = top edge, 1 = bottom edge, #1207). See cover_focal_x for the destination shape (4:3, not a square, #1334), why it is a fraction, why NULL means centre, why the two are constrained together, when a cover swap clears them, and why it must be painted from a contain rung.';


--
-- Name: COLUMN collections.featured_cover_zoom; Type: COMMENT; Schema: public; Owner: -
--

COMMENT ON COLUMN public.collections.featured_cover_zoom IS 'How far the featured rail''s 890:500 crop is tightened, as a multiplier on the fitting rectangle (#1212). The crop window is the fit window divided by this, so 1 is the fit itself and 2 shows a quarter of the area. NULL means fit — what every collection rendered before this column existed, and what a client that has never heard of zoom keeps rendering. NULL and an explicit 1 paint the same picture and are stored differently on purpose, so the editor''s reset stays a clear. Bounded 1..4 by collections_featured_cover_zoom_check: below 1 the window would exceed the picture, and above 4 the preview ladder has no further contain rung to climb to (`hires` 4096 is 4x `preview` 1024, the rung a cover is guaranteed).';


--
-- Name: COLUMN collections.cover_zoom; Type: COMMENT; Schema: public; Owner: -
--

COMMENT ON COLUMN public.collections.cover_zoom IS 'How far the collection card''s 4:3 crop is tightened (#1212). Separate from featured_cover_zoom because the two destinations are different shapes and the tightening that frames a subject in a wide band is not the one that frames it in a 4:3 tile. See featured_cover_zoom for why NULL means fit, why NULL differs from 1, and where the 1..4 bound comes from. ⚠️ Chosen against the ORIGINAL picture, like the focal pair it travels with, so a consumer honours it by painting a `contain` rung.';


--
-- Name: comments; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.comments (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    target_kind text NOT NULL,
    target_id uuid NOT NULL,
    parent_id uuid,
    root_id uuid NOT NULL,
    depth integer DEFAULT 0 NOT NULL,
    author_user_ref bigint,
    body text NOT NULL,
    body_html text DEFAULT ''::text NOT NULL,
    annotation_type text,
    annotation_data jsonb,
    like_count bigint DEFAULT 0 NOT NULL,
    edited_at timestamp with time zone,
    deleted_at timestamp with time zone,
    origin_server_id uuid,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    peer_id uuid,
    actor_uri text,
    activity_uri text,
    CONSTRAINT comments_annotation_type_check CHECK ((annotation_type = ANY (ARRAY['point'::text, 'rect'::text, 'timestamp'::text, 'frame'::text, 'whiteboard'::text, 'text-range'::text]))),
    CONSTRAINT comments_origin_check CHECK ((((author_user_ref IS NOT NULL) AND (peer_id IS NULL) AND (actor_uri IS NULL)) OR ((author_user_ref IS NULL) AND (peer_id IS NOT NULL) AND (actor_uri IS NOT NULL)))),
    CONSTRAINT comments_target_kind_check CHECK ((target_kind = ANY (ARRAY['post'::text, 'asset'::text, 'collection'::text])))
);


--
-- Name: creative_lineage; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.creative_lineage (
    derivative_asset_id uuid NOT NULL,
    source_asset_id uuid NOT NULL,
    generation_metadata jsonb NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL
);


--
-- Name: digest_queue; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.digest_queue (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    user_ref bigint NOT NULL,
    topic text NOT NULL,
    cadence text NOT NULL,
    notification_id uuid NOT NULL,
    queued_at timestamp with time zone DEFAULT now() NOT NULL,
    sent_at timestamp with time zone,
    CONSTRAINT digest_queue_cadence_check CHECK ((cadence = ANY (ARRAY['hourly'::text, 'daily'::text, 'weekly'::text])))
);


--
-- Name: direct_messages; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.direct_messages (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    sender_user_ref bigint NOT NULL,
    recipient_user_ref bigint NOT NULL,
    body text NOT NULL,
    sent_at timestamp with time zone DEFAULT now() NOT NULL,
    read_at timestamp with time zone,
    origin_server_id uuid,
    CONSTRAINT direct_messages_body_check CHECK ((length(body) > 0)),
    CONSTRAINT direct_messages_check CHECK ((sender_user_ref <> recipient_user_ref))
);


--
-- Name: email_template; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.email_template (
    template_name text NOT NULL,
    part text NOT NULL,
    body text NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_by_user_ref bigint
);


--
-- Name: email_verification_token; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.email_verification_token (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    user_ref bigint NOT NULL,
    token_hash bytea NOT NULL,
    purpose text DEFAULT 'register'::text NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    expires_at timestamp with time zone NOT NULL,
    consumed_at timestamp with time zone,
    CONSTRAINT email_verification_token_purpose_check CHECK ((purpose = ANY (ARRAY['register'::text, 'email_change'::text])))
);


--
-- Name: extraction_failure; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.extraction_failure (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    asset_id uuid NOT NULL,
    format text NOT NULL,
    error_kind text NOT NULL,
    message text NOT NULL,
    field_key text DEFAULT ''::text NOT NULL,
    raw_value jsonb DEFAULT '{}'::jsonb NOT NULL,
    occurred_at timestamp with time zone DEFAULT now() NOT NULL,
    dismissed_at timestamp with time zone,
    CONSTRAINT extraction_failure_error_kind_check CHECK ((error_kind = ANY (ARRAY['unsupported_format'::text, 'malformed_file'::text, 'library_panic'::text, 'validation'::text, 'no_metadata'::text])))
);


--
-- Name: featured_items; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.featured_items (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    subject_kind text NOT NULL,
    subject_id uuid NOT NULL,
    "position" integer DEFAULT 0 NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    created_by_user_ref bigint,
    scope text DEFAULT 'org'::text NOT NULL,
    team_id uuid,
    band_id uuid,
    CONSTRAINT featured_items_scope_check CHECK ((scope = ANY (ARRAY['public'::text, 'org'::text, 'team'::text]))),
    CONSTRAINT featured_items_subject_kind_check CHECK ((subject_kind = ANY (ARRAY['asset'::text, 'collection'::text, 'team'::text]))),
    CONSTRAINT featured_items_team_scope_check CHECK ((((scope = 'team'::text) AND (team_id IS NOT NULL)) OR ((scope <> 'team'::text) AND (team_id IS NULL))))
);


--
-- Name: COLUMN featured_items.subject_kind; Type: COMMENT; Schema: public; Owner: -
--

COMMENT ON COLUMN public.featured_items.subject_kind IS 'What kind of thing this placement points at: ''asset'', ''collection'' or ''team'' (#1084). There is deliberately no foreign key — the subject is polymorphic — so the read path resolves the subject by joining the matching table and DROPS the placement when that join finds nothing the caller may see. Adding a kind here is never sufficient on its own: the same enumeration is restated in SIX places (enumerated in featured/http.go''s AddFeaturedItem) — this CHECK, that handler''s validation, its error string, the OpenAPI FeaturedItemInput enum, the FeaturedItem RESPONSE enum, and the admin curation list''s title resolution plus the page that renders it. Miss any one and the failure is asymmetric: a 500 instead of a 400, a client that refuses to send the value, or an operator staring at an untitled row with a dead link.';


--
-- Name: COLUMN featured_items.band_id; Type: COMMENT; Schema: public; Owner: -
--

COMMENT ON COLUMN public.featured_items.band_id IS 'Which surface this placement belongs to (#1118): NULL is the featured rail — every row that existed before this column — and a band id makes the row a card in that promo band. There is no second membership table on purpose (ADR 0065; see migration 00053''s header). ⚠️ For a band row the `scope` column is NOT the audience: the BAND carries the audience, and this row''s scope keeps its table default. Reading scope on a band row would be a second, stale copy of a visibility input.';


--
-- Name: federation_cas_fetch_leases; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.federation_cas_fetch_leases (
    peer_id uuid NOT NULL,
    asset_id uuid NOT NULL,
    object_hash text NOT NULL,
    signer text NOT NULL,
    lease_id uuid NOT NULL,
    owner text NOT NULL,
    expires_at timestamp with time zone NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT federation_cas_fetch_leases_pkey PRIMARY KEY (peer_id, asset_id, object_hash, signer),
    CONSTRAINT federation_cas_fetch_leases_hash_check CHECK ((object_hash ~ '^[0-9a-f]{64}$'::text)),
    CONSTRAINT federation_cas_fetch_leases_peer_id_fkey FOREIGN KEY (peer_id) REFERENCES public.federation_peers(id) ON DELETE CASCADE
);


--
-- Name: TABLE federation_cas_fetch_leases; Type: COMMENT; Schema: public; Owner: -
--

COMMENT ON TABLE public.federation_cas_fetch_leases IS 'One in-progress original-file download per (peer, origin asset, hash, signer) across all workers (#72). Never keyed by hash alone. Taken in a short transaction, renewed by heartbeat, released on commit or failure, taken over after expires_at.';


--
-- Name: federation_directories; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.federation_directories (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    directory_url text NOT NULL,
    operator_name text DEFAULT ''::text NOT NULL,
    operator_public_key text NOT NULL,
    operator_fingerprint text NOT NULL,
    operator_contact text DEFAULT ''::text NOT NULL,
    subscribed_at timestamp with time zone DEFAULT now() NOT NULL,
    subscribed_by_user_ref bigint NOT NULL,
    enabled boolean DEFAULT true NOT NULL,
    last_polled_at timestamp with time zone,
    last_poll_status text DEFAULT 'never_polled'::text NOT NULL,
    last_poll_error text DEFAULT ''::text NOT NULL,
    poll_interval_seconds integer DEFAULT 21600 NOT NULL,
    notes text DEFAULT ''::text NOT NULL,
    publish_status text DEFAULT 'not_published'::text NOT NULL,
    publish_pending_token text DEFAULT ''::text NOT NULL,
    publish_token_expires_at timestamp with time zone,
    publish_record_name text DEFAULT ''::text NOT NULL,
    publish_record_value text DEFAULT ''::text NOT NULL,
    publish_listing_id text DEFAULT ''::text NOT NULL,
    publish_last_attempt_at timestamp with time zone,
    publish_last_error text DEFAULT ''::text NOT NULL,
    publish_display_name text DEFAULT ''::text NOT NULL,
    publish_region text DEFAULT ''::text NOT NULL,
    publish_description text DEFAULT ''::text NOT NULL,
    publish_tags jsonb DEFAULT '[]'::jsonb NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT federation_directories_last_poll_status_check CHECK ((last_poll_status = ANY (ARRAY['never_polled'::text, 'ok'::text, 'unreachable'::text, 'signature_failed'::text, 'malformed'::text, 'spec_version_mismatch'::text]))),
    CONSTRAINT federation_directories_poll_interval_seconds_check CHECK ((poll_interval_seconds >= 300)),
    CONSTRAINT federation_directories_publish_status_check CHECK ((publish_status = ANY (ARRAY['not_published'::text, 'pending_dns'::text, 'pending_register'::text, 'listed'::text, 'failed'::text])))
);


--
-- Name: federation_directory_entries; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.federation_directory_entries (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    directory_id uuid NOT NULL,
    instance_url text NOT NULL,
    display_name text NOT NULL,
    instance_public_key text NOT NULL,
    fingerprint text NOT NULL,
    region text DEFAULT ''::text NOT NULL,
    description text DEFAULT ''::text NOT NULL,
    tags jsonb DEFAULT '[]'::jsonb NOT NULL,
    verified_at timestamp with time zone NOT NULL,
    verified_via text NOT NULL,
    listing_id text DEFAULT ''::text NOT NULL,
    cached_at timestamp with time zone DEFAULT now() NOT NULL
);


--
-- Name: federation_dispatch_state; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.federation_dispatch_state (
    id integer NOT NULL,
    last_dispatched_activity_id uuid,
    last_dispatched_at timestamp with time zone,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT federation_dispatch_state_id_check CHECK ((id = 1))
);


--
-- Name: TABLE federation_dispatch_state; Type: COMMENT; Schema: public; Owner: -
--

COMMENT ON TABLE public.federation_dispatch_state IS 'Single-row cursor for the outbox dispatcher. Atomically advanced with the outbox INSERTs in one transaction; restart picks up at the cursor without duplicates.';


--
-- Name: federation_dispatch_work; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.federation_dispatch_work (
    activity_id uuid NOT NULL,
    activity_created_at timestamp with time zone NOT NULL
);


--
-- Name: TABLE federation_dispatch_work; Type: COMMENT; Schema: public; Owner: -
--

COMMENT ON TABLE public.federation_dispatch_work IS 'Local activities still to be dispatched to the federation outbox (#1577): one row per local activity, written by a trigger in the activity''s own transaction and deleted by the dispatcher in the transaction that writes its outbox rows (or records its skip). activity_created_at only orders pending rows; membership alone decides what is pending. Holds UUID references and that time only.';


--
-- Name: federation_field_mapping_approvals; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.federation_field_mapping_approvals (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    peer_id uuid NOT NULL,
    field_code text NOT NULL,
    local_field_id uuid NOT NULL,
    source_definition text NOT NULL,
    source_digest text NOT NULL,
    receipt_id uuid NOT NULL,
    receipt_ordinal smallint NOT NULL,
    state text DEFAULT 'active'::text NOT NULL,
    approved_at timestamp with time zone DEFAULT now() NOT NULL,
    approved_by_user_ref bigint,
    ended_at timestamp with time zone,
    ended_by_user_ref bigint,
    predecessor_id uuid,
    CONSTRAINT federation_field_mapping_approvals_code_check CHECK ((field_code ~ '^[a-z][a-z0-9_]*$'::text)),
    CONSTRAINT federation_field_mapping_approvals_digest_check CHECK ((source_digest = ('sha256:'::text || encode(sha256(convert_to(source_definition, 'UTF8'::name)), 'hex'::text)))),
    CONSTRAINT federation_field_mapping_approvals_ended_by_check CHECK (((ended_by_user_ref IS NULL) OR (ended_at IS NOT NULL))),
    CONSTRAINT federation_field_mapping_approvals_ended_check CHECK (((state = 'active'::text) = (ended_at IS NULL))),
    CONSTRAINT federation_field_mapping_approvals_predecessor_check CHECK (((predecessor_id IS NULL) OR (predecessor_id <> id))),
    CONSTRAINT federation_field_mapping_approvals_state_check CHECK ((state = ANY (ARRAY['active'::text, 'revoked'::text, 'replaced'::text])))
);


--
-- Name: federation_field_send_state; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.federation_field_send_state (
    asset_id uuid NOT NULL,
    pages bigint DEFAULT 1 NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL
);


--
-- Name: TABLE federation_field_send_state; Type: COMMENT; Schema: public; Owner: -
--

COMMENT ON TABLE public.federation_field_send_state IS 'One row per asset the fields work processor paged (#1776), bumped by every page so two REPEATABLE READ pages of one asset serialize. No values; no foreign key, on purpose.';


--
-- Name: federation_field_value_sharing; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.federation_field_value_sharing (
    field_id uuid NOT NULL,
    shared_at timestamp with time zone DEFAULT now() NOT NULL,
    shared_by_user_ref bigint
);


--
-- Name: federation_field_work; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.federation_field_work (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    kind text NOT NULL,
    asset_id uuid,
    field_id uuid,
    peer_id uuid,
    asset_cursor uuid,
    peer_cursor uuid,
    created_at timestamp with time zone DEFAULT clock_timestamp() NOT NULL,
    CONSTRAINT federation_field_work_kind_check CHECK ((kind = ANY (ARRAY['asset'::text, 'field'::text, 'all'::text]))),
    CONSTRAINT federation_field_work_shape_check CHECK ((((kind = 'asset'::text) AND (asset_id IS NOT NULL) AND (field_id IS NULL) AND (asset_cursor IS NULL) AND ((peer_id IS NULL) OR (peer_cursor IS NULL))) OR ((kind = 'field'::text) AND (asset_id IS NULL) AND (field_id IS NOT NULL) AND (peer_id IS NULL) AND (peer_cursor IS NULL)) OR ((kind = 'all'::text) AND (asset_id IS NULL) AND (field_id IS NULL) AND (peer_id IS NOT NULL) AND (peer_cursor IS NULL))))
);


--
-- Name: TABLE federation_field_work; Type: COMMENT; Schema: public; Owner: -
--

COMMENT ON TABLE public.federation_field_work IS 'Durable local obligations to send asset fields Updates (#1776, spec v1 §19): ''asset'' rows (send asset_id''s current custom values to its peers from peer_cursor on, or to peer_id only), ''field'' rows (add an ''asset'' row for every local asset holding a value of field_id) and ''all'' rows (add an ''asset'' row for peer_id for every local asset). UUID references and cursors only, no values. Deleted when its last page commits. No foreign keys, on purpose.';


--
-- Name: federation_inbound_grants; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.federation_inbound_grants (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    peer_id uuid NOT NULL,
    grant_activity_uri text NOT NULL,
    grantor_actor_uri text NOT NULL,
    object_kind text NOT NULL,
    object_uri text NOT NULL,
    target_user_uri text,
    recipient_user_ref bigint,
    scope text NOT NULL,
    allow_original boolean DEFAULT false NOT NULL,
    expires_at timestamp with time zone,
    supersedes_activity_uri text,
    state text NOT NULL,
    end_reason text,
    ended_by_activity_uri text,
    received_at timestamp with time zone DEFAULT now() NOT NULL,
    ended_at timestamp with time zone,
    allow_access_copies boolean DEFAULT false NOT NULL,
    CONSTRAINT federation_inbound_grants_pkey PRIMARY KEY (id),
    CONSTRAINT federation_inbound_grants_activity_key UNIQUE (peer_id, grant_activity_uri),
    CONSTRAINT federation_inbound_grants_peer_id_fkey FOREIGN KEY (peer_id) REFERENCES public.federation_peers(id) ON DELETE CASCADE,
    CONSTRAINT federation_inbound_grants_recipient_user_ref_fkey FOREIGN KEY (recipient_user_ref) REFERENCES public."user"(ref) ON DELETE CASCADE,
    CONSTRAINT federation_inbound_grants_object_kind_check CHECK ((object_kind = ANY (ARRAY['asset'::text, 'post'::text, 'collection'::text, 'workspace'::text, 'brand_kit'::text, 'user'::text]))),
    CONSTRAINT federation_inbound_grants_scope_check CHECK ((scope = ANY (ARRAY['view'::text, 'comment'::text, 'annotate'::text, 'remix'::text]))),
    CONSTRAINT federation_inbound_grants_allow_access_copies_kind_check CHECK (((NOT allow_access_copies) OR (object_kind = ANY (ARRAY['asset'::text, 'collection'::text])))),
    CONSTRAINT federation_inbound_grants_allow_original_kind_check CHECK (((NOT allow_original) OR (object_kind = ANY (ARRAY['asset'::text, 'collection'::text])))),
    CONSTRAINT federation_inbound_grants_state_check CHECK ((state = ANY (ARRAY['live'::text, 'ended'::text]))),
    CONSTRAINT federation_inbound_grants_end_reason_check CHECK ((end_reason = ANY (ARRAY['revoked'::text, 'superseded'::text, 'ambiguous_supersede'::text, 'recipient_unbound'::text, 'tombstoned_on_arrival'::text, 'expired_on_arrival'::text]))),
    CONSTRAINT federation_inbound_grants_state_reason_check CHECK ((((state = 'live'::text) AND (end_reason IS NULL) AND (ended_at IS NULL)) OR ((state = 'ended'::text) AND (end_reason IS NOT NULL) AND (ended_at IS NOT NULL)))),
    CONSTRAINT federation_inbound_grants_unbound_check CHECK (((recipient_user_ref IS NULL) OR (target_user_uri IS NOT NULL)))
);


--
-- Name: TABLE federation_inbound_grants; Type: COMMENT; Schema: public; Owner: -
--

COMMENT ON TABLE public.federation_inbound_grants IS 'Grants a paired peer gave this instance (#1571), one row per applied aa:Share under share-lifecycle-1. Live or ended; ordered only by the signed aa:supersedes / aa:revokes references. Tuple (peer, grantor, object, recipient) has at most one live grant. Read on every authorisation (no positive cache), with expiry by this database clock and the peer enabled and connected. Ending a grant stops new access; it recalls nothing already delivered.';


--
-- Name: COLUMN federation_inbound_grants.recipient_user_ref; Type: COMMENT; Schema: public; Owner: -
--

COMMENT ON COLUMN public.federation_inbound_grants.recipient_user_ref IS 'The local user the grant is for, bound once at apply time from target_user_uri to the immutable user ref. NULL with target_user_uri NULL: any local user (peer-wide). NULL with target_user_uri set: the name did not resolve, so the grant is ended (recipient_unbound) and never activates.';


--
-- Name: COLUMN federation_inbound_grants.allow_access_copies; Type: COMMENT; Schema: public; Owner: -
--

COMMENT ON COLUMN public.federation_inbound_grants.allow_access_copies IS 'The peer''s grant carries the access-copy grant (aa:accessTransfer, #1597, spec v1 §16.7): the receiver may fetch the access copies of the granted asset''s sealed versions, or of each member asset of a granted collection, while the grant is live. Independent of scope and of allow_original. Default false; only asset and collection grants may carry it.';


--
-- Name: federation_inbound_memberships; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.federation_inbound_memberships (
    peer_id uuid NOT NULL,
    container_uri text NOT NULL,
    member_uri text NOT NULL,
    recorded_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT federation_inbound_memberships_pkey PRIMARY KEY (peer_id, container_uri, member_uri),
    CONSTRAINT federation_inbound_memberships_peer_id_fkey FOREIGN KEY (peer_id) REFERENCES public.federation_peers(id) ON DELETE CASCADE
);


--
-- Name: TABLE federation_inbound_memberships; Type: COMMENT; Schema: public; Owner: -
--

COMMENT ON TABLE public.federation_inbound_memberships IS 'Origin assets a peer''s container (collection) holds, as that peer announced them (#1571 schema; written only by authenticated membership ingest, #1574). Empty until then: a container grant authorises a file only through a recorded membership.';


--
-- Name: federation_inbound_tombstones; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.federation_inbound_tombstones (
    peer_id uuid NOT NULL,
    grant_activity_uri text NOT NULL,
    kind text NOT NULL,
    by_activity_uri text NOT NULL,
    received_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT federation_inbound_tombstones_pkey PRIMARY KEY (peer_id, grant_activity_uri),
    CONSTRAINT federation_inbound_tombstones_peer_id_fkey FOREIGN KEY (peer_id) REFERENCES public.federation_peers(id) ON DELETE CASCADE,
    CONSTRAINT federation_inbound_tombstones_kind_check CHECK ((kind = ANY (ARRAY['revoked'::text, 'superseded'::text])))
);


--
-- Name: TABLE federation_inbound_tombstones; Type: COMMENT; Schema: public; Owner: -
--

COMMENT ON TABLE public.federation_inbound_tombstones IS 'An aa:Share a peer revoked (aa:revokes) or superseded (aa:supersedes) before it arrived here (#1571). The grant is stored ended when it arrives, so a reordered delivery never grants.';


--
-- Name: federation_inbox; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.federation_inbox (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    activity_uri text NOT NULL,
    peer_id uuid NOT NULL,
    actor_uri text NOT NULL,
    activity_type text NOT NULL,
    object_kind text,
    object_id uuid,
    envelope_json jsonb NOT NULL,
    http_sig_key text NOT NULL,
    received_at timestamp with time zone DEFAULT now() NOT NULL,
    status text DEFAULT 'pending'::text NOT NULL,
    reject_reason text,
    dispatch_attempts integer DEFAULT 0 NOT NULL,
    last_attempt_at timestamp with time zone,
    last_error text DEFAULT ''::text NOT NULL,
    processed_at timestamp with time zone,
    correlation_activity_id uuid,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    was_encrypted boolean DEFAULT false NOT NULL,
    decrypted_with_key_version integer,
    verified_key_lifetime bigint,
    verified_signing_key bytea,
    CONSTRAINT federation_inbox_status_check CHECK ((status = ANY (ARRAY['pending'::text, 'processed'::text, 'rejected'::text, 'failed'::text]))),
    CONSTRAINT federation_inbox_verified_actor_key_check CHECK ((((verified_key_lifetime IS NULL) AND (verified_signing_key IS NULL)) OR ((verified_key_lifetime IS NOT NULL) AND (verified_signing_key IS NOT NULL) AND (verified_key_lifetime >= 1) AND (octet_length(verified_signing_key) = 32))))
);


--
-- Name: TABLE federation_inbox; Type: COMMENT; Schema: public; Owner: -
--

COMMENT ON TABLE public.federation_inbox IS 'One row per inbound federation activity. Pipeline ingest persists status=pending; background worker transitions to processed/rejected/failed per §2.2 of the 1.22.D design proposal. activity_uri UNIQUE is the load-bearing replay guard.';


--
-- Name: COLUMN federation_inbox.was_encrypted; Type: COMMENT; Schema: public; Owner: -
--

COMMENT ON COLUMN public.federation_inbox.was_encrypted IS 'Phase 1.22.I-f: TRUE when the dispatcher took the decrypt branch for this row (envelope had a non-empty encryption block). FALSE for the legacy 1.22.D plaintext path. Mirrors federation_outbox.was_encrypted on the sender side.';


--
-- Name: COLUMN federation_inbox.decrypted_with_key_version; Type: COMMENT; Schema: public; Owner: -
--

COMMENT ON COLUMN public.federation_inbox.decrypted_with_key_version IS 'Phase 1.22.I-f: which version of the receiver''s X25519 key successfully decrypted the envelope. NULL when was_encrypted=false. Surfaces rotation health to operator analytics via the I-h admin federation page.';


--
-- Name: COLUMN federation_inbox.verified_key_lifetime; Type: COMMENT; Schema: public; Owner: -
--

COMMENT ON COLUMN public.federation_inbox.verified_key_lifetime IS 'Lifetime (federation_remote_actors.key_lifetime) of the actor row whose pinned key verified this envelope at stage 10b (#1581, ADR 0105, proposed). NULL with verified_signing_key when nothing was captured.';


--
-- Name: COLUMN federation_inbox.verified_signing_key; Type: COMMENT; Schema: public; Owner: -
--

COMMENT ON COLUMN public.federation_inbox.verified_signing_key IS 'Pinned Ed25519 public key (32 octets) that verified this envelope at stage 10b, read with verified_key_lifetime from the same actor row (#1581, ADR 0105, proposed). NULL with verified_key_lifetime when nothing was captured.';


--
-- Name: federation_inbox_conversation_claims; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.federation_inbox_conversation_claims (
    inbox_id uuid NOT NULL,
    grant_activity_uri text NOT NULL,
    envelope_json jsonb NOT NULL,
    http_sig_key text NOT NULL,
    verified_key_lifetime bigint NOT NULL,
    verified_signing_key bytea NOT NULL,
    received_at timestamp with time zone DEFAULT now() NOT NULL,
    status text DEFAULT 'pending'::text NOT NULL,
    reject_reason text,
    dispatch_attempts integer DEFAULT 0 NOT NULL,
    last_attempt_at timestamp with time zone,
    last_error text DEFAULT ''::text NOT NULL,
    processed_at timestamp with time zone,
    wait_reason text,
    waiting_for text,
    wait_not_before timestamp with time zone,
    wait_expires_at timestamp with time zone,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT federation_inbox_conversation_claims_pkey PRIMARY KEY (inbox_id, grant_activity_uri),
    CONSTRAINT federation_inbox_conversation_claims_receipt_fkey FOREIGN KEY (inbox_id, grant_activity_uri) REFERENCES public.federation_inbox_conversation_receipts(inbox_id, grant_activity_uri) ON DELETE CASCADE,
    CONSTRAINT federation_inbox_conversation_claims_envelope_check CHECK (((jsonb_typeof(envelope_json) = 'object'::text) AND ((COALESCE(((jsonb_typeof((envelope_json -> 'aa:audience'::text)) = 'string'::text) AND ((envelope_json ->> 'aa:audience'::text) = grant_activity_uri)), false) AND (NOT (envelope_json ? 'encryption'::text)) AND (NOT (envelope_json ? 'encrypted'::text))) OR (COALESCE((jsonb_typeof((envelope_json -> 'encryption'::text)) = 'object'::text), false) AND (NOT (envelope_json ? 'aa:audience'::text)) AND (NOT (envelope_json ? 'encrypted'::text)))))),
    CONSTRAINT federation_inbox_conversation_claims_verified_key_check CHECK (((verified_key_lifetime >= 1) AND (octet_length(verified_signing_key) = 32))),
    CONSTRAINT federation_inbox_conversation_claims_status_check CHECK ((status = ANY (ARRAY['pending'::text, 'processed'::text, 'rejected'::text, 'failed'::text]))),
    CONSTRAINT federation_inbox_conversation_claims_outcome_check CHECK ((((status = 'processed'::text) = (processed_at IS NOT NULL)) AND ((reject_reason IS NULL) OR (status = 'rejected'::text)) AND (dispatch_attempts >= 0))),
    CONSTRAINT federation_inbox_conversation_claims_wait_check CHECK ((((wait_reason IS NULL) = (waiting_for IS NULL)) AND ((wait_reason IS NULL) = (wait_not_before IS NULL)) AND ((wait_reason IS NULL) = (wait_expires_at IS NULL)) AND ((wait_reason IS NULL) OR ((status = 'pending'::text) AND (wait_reason = ANY (ARRAY['awaiting_grant'::text, 'awaiting_post'::text, 'awaiting_parent'::text, 'awaiting_original'::text])) AND (wait_not_before <= wait_expires_at) AND (wait_expires_at > received_at) AND (wait_expires_at <= (received_at + '24:00:00'::interval))))))
);


--
-- Name: federation_inbox_conversation_claims_pending_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX federation_inbox_conversation_claims_pending_idx ON public.federation_inbox_conversation_claims USING btree (received_at) WHERE (status = 'pending'::text);


--
-- Name: federation_inbox_conversation_claims_waiting_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX federation_inbox_conversation_claims_waiting_idx ON public.federation_inbox_conversation_claims USING btree (waiting_for) WHERE (wait_reason IS NOT NULL);


--
-- Name: federation_inbox_conversation_claims_wait_grant_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX federation_inbox_conversation_claims_wait_grant_idx ON public.federation_inbox_conversation_claims USING btree (grant_activity_uri) WHERE (wait_reason IS NOT NULL);


--
-- Name: TABLE federation_inbox_conversation_claims; Type: COMMENT; Schema: public; Owner: -
--

COMMENT ON TABLE public.federation_inbox_conversation_claims IS 'conversation-1 receiver (#1608, spec v1 §16.8 Repeated id): a second authenticated claim of a stored conversation activity under one more exact grant, stored at receipt and applied by the dispatcher, owned by that delivery''s receipt (00125), with its own verified envelope as received (plaintext, or sealed to the account its receipt names), dispatch outcome and bounded wait. The first claim stays the inbox row.';


--
-- Name: federation_inbox_conversation_identities; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.federation_inbox_conversation_identities (
    inbox_id uuid NOT NULL,
    kind text NOT NULL,
    logical_digest text NOT NULL,
    first_grant_activity_uri text NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT federation_inbox_conversation_identities_pkey PRIMARY KEY (inbox_id),
    CONSTRAINT federation_inbox_conversation_identities_inbox_id_fkey FOREIGN KEY (inbox_id) REFERENCES public.federation_inbox(id) ON DELETE CASCADE,
    CONSTRAINT federation_inbox_conversation_identities_kind_check CHECK ((kind = ANY (ARRAY['comment'::text, 'comment_edit'::text, 'comment_retraction'::text, 'like'::text, 'like_undo'::text]))),
    CONSTRAINT federation_inbox_conversation_identities_digest_check CHECK ((logical_digest ~ '^[0-9a-f]{64}$'::text)),
    CONSTRAINT federation_inbox_conversation_identities_grant_check CHECK ((first_grant_activity_uri ~ '^https://'::text))
);


--
-- Name: TABLE federation_inbox_conversation_identities; Type: COMMENT; Schema: public; Owner: -
--

COMMENT ON TABLE public.federation_inbox_conversation_identities IS 'conversation-1 receiver (#1608, spec v1 §16.8): the authenticated logical identity of a stored sealed conversation comment (its logical digest and the grant of its first delivery), written once with the inbox row. It keeps no recipient and no content and outlives the account the first delivery was sealed to, so a claim of another named grant is compared with it.';


--
-- Name: federation_inbox_conversation_receipts; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.federation_inbox_conversation_receipts (
    inbox_id uuid NOT NULL,
    grant_activity_uri text NOT NULL,
    logical_digest text NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    recipient_user_ref bigint,
    CONSTRAINT federation_inbox_conversation_receipts_pkey PRIMARY KEY (inbox_id, grant_activity_uri),
    CONSTRAINT federation_inbox_conversation_receipts_inbox_id_fkey FOREIGN KEY (inbox_id) REFERENCES public.federation_inbox(id) ON DELETE CASCADE,
    CONSTRAINT federation_inbox_conversation_receipts_grant_check CHECK ((grant_activity_uri ~ '^https://'::text)),
    CONSTRAINT federation_inbox_conversation_receipts_digest_check CHECK ((logical_digest ~ '^[0-9a-f]{64}$'::text)),
    CONSTRAINT federation_inbox_conversation_receipts_recipient_user_ref_fkey FOREIGN KEY (recipient_user_ref) REFERENCES public."user"(ref) ON DELETE CASCADE
);


--
-- Name: TABLE federation_inbox_conversation_receipts; Type: COMMENT; Schema: public; Owner: -
--

COMMENT ON TABLE public.federation_inbox_conversation_receipts IS 'conversation-1 receiver (#1608, spec v1 §16.8): the authenticated receipt of a stored conversation activity under one exact grant (its aa:audience), with its logical digest and, for a sealed delivery, the local account it was opened for (NULL: plaintext), written once with the inbox row or with a secondary claim and read by the repeated-id comparison. No content is kept here.';


--
-- Name: federation_inbox_sealed_post_evidence; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.federation_inbox_sealed_post_evidence (
    inbox_id uuid NOT NULL,
    kind text NOT NULL,
    logical_digest text NOT NULL,
    audience_activity_uri text,
    recipient_user_ref bigint NOT NULL,
    share_has_snapshot boolean,
    snapshot_author_uri text,
    share_scope text,
    share_target_user_uri text,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT federation_inbox_sealed_post_evidence_pkey PRIMARY KEY (inbox_id),
    CONSTRAINT federation_inbox_sealed_post_evidence_inbox_id_fkey FOREIGN KEY (inbox_id) REFERENCES public.federation_inbox(id) ON DELETE CASCADE,
    CONSTRAINT federation_inbox_sealed_post_evidence_recipient_user_ref_fkey FOREIGN KEY (recipient_user_ref) REFERENCES public."user"(ref) ON DELETE CASCADE,
    CONSTRAINT federation_inbox_sealed_post_evidence_kind_check CHECK ((kind = ANY (ARRAY['share'::text, 'revision'::text, 'retraction'::text, 'comment'::text, 'comment_edit'::text, 'comment_retraction'::text, 'like'::text, 'like_undo'::text]))),
    CONSTRAINT federation_inbox_sealed_post_evidence_digest_check CHECK ((logical_digest ~ '^[0-9a-f]{64}$'::text)),
    CONSTRAINT federation_inbox_sealed_post_evidence_shape_check CHECK ((((kind = 'share'::text) AND (audience_activity_uri IS NULL) AND (share_has_snapshot IS NOT NULL) AND (share_has_snapshot = (snapshot_author_uri IS NOT NULL)) AND (share_scope IS NOT NULL)) OR ((kind <> 'share'::text) AND (audience_activity_uri IS NOT NULL) AND (share_has_snapshot IS NULL) AND (snapshot_author_uri IS NULL) AND (share_scope IS NULL) AND (share_target_user_uri IS NULL))))
);


--
-- Name: TABLE federation_inbox_sealed_post_evidence; Type: COMMENT; Schema: public; Owner: -
--

COMMENT ON TABLE public.federation_inbox_sealed_post_evidence IS 'conversation-1 receiver (#1608, spec v1 §16.8): the derived facts of a sealed aa:Share of a post, revision or retraction of a post, opened and admitted at receipt: its logical digest, audience, the local account it was opened for and, for a share, its snapshot author and route. The inbox row keeps the sealed envelope as received; no content is kept here.';


--
-- Name: federation_metadata_work; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.federation_metadata_work (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    kind text NOT NULL,
    asset_id uuid,
    asset_cursor uuid,
    peer_cursor uuid,
    created_at timestamp with time zone DEFAULT clock_timestamp() NOT NULL,
    CONSTRAINT federation_metadata_work_kind_check CHECK ((kind = ANY (ARRAY['asset'::text, 'all'::text]))),
    CONSTRAINT federation_metadata_work_shape_check CHECK ((((kind = 'asset'::text) AND (asset_id IS NOT NULL) AND (asset_cursor IS NULL)) OR ((kind = 'all'::text) AND (asset_id IS NULL) AND (peer_cursor IS NULL))))
);


--
-- Name: TABLE federation_metadata_work; Type: COMMENT; Schema: public; Owner: -
--

COMMENT ON TABLE public.federation_metadata_work IS 'Durable local obligations to send asset metadata Updates (#1577, spec v1 §18.3): ''asset'' rows (send asset_id''s current metadata to its peers, from peer_cursor on) and ''all'' rows (add an ''asset'' row for every local asset, from asset_cursor on). UUID references and cursors only, no metadata values. A new row per change; deleted when its last page commits. No foreign keys, on purpose.';


--
-- Name: federation_origin_fixity_cutoff; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.federation_origin_fixity_cutoff (
    singleton boolean DEFAULT true NOT NULL,
    cutoff timestamp with time zone DEFAULT clock_timestamp() NOT NULL,
    CONSTRAINT federation_origin_fixity_cutoff_singleton_check CHECK (singleton)
);


--
-- Name: TABLE federation_origin_fixity_cutoff; Type: COMMENT; Schema: public; Owner: -
--

COMMENT ON TABLE public.federation_origin_fixity_cutoff IS 'archival-1 origin (#1776, ADR 0110 §6): the one instant (written by migration 00147) a fixity check must be strictly after to travel to a peer: no earlier history is ever broadcast. Never changes.';


--
-- Name: federation_origin_fixity_work; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.federation_origin_fixity_work (
    preservation_event_id uuid NOT NULL,
    peer_id uuid NOT NULL,
    asset_id uuid NOT NULL,
    owner_user_ref bigint NOT NULL,
    share_id uuid NOT NULL,
    share_activity_id uuid NOT NULL,
    announcement_activity_id uuid NOT NULL,
    announced_at timestamp with time zone NOT NULL,
    state text DEFAULT 'pending'::text NOT NULL,
    attempts integer DEFAULT 0 NOT NULL,
    next_attempt_at timestamp with time zone DEFAULT now() NOT NULL,
    last_reason text,
    activity_id uuid,
    reason text,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    decided_at timestamp with time zone,
    CONSTRAINT federation_origin_fixity_work_attempts_check CHECK ((attempts >= 0)),
    CONSTRAINT federation_origin_fixity_work_decision_check CHECK (
CASE state
    WHEN 'pending'::text THEN ((decided_at IS NULL) AND (activity_id IS NULL) AND (reason IS NULL))
    WHEN 'recorded'::text THEN ((decided_at IS NOT NULL) AND (activity_id IS NOT NULL) AND (reason IS NULL))
    ELSE ((decided_at IS NOT NULL) AND (activity_id IS NULL) AND (reason IS NOT NULL) AND (reason <> ''::text))
END),
    CONSTRAINT federation_origin_fixity_work_state_check CHECK ((state = ANY (ARRAY['pending'::text, 'recorded'::text, 'declined'::text])))
);


--
-- Name: TABLE federation_origin_fixity_work; Type: COMMENT; Schema: public; Owner: -
--

COMMENT ON TABLE public.federation_origin_fixity_work IS 'archival-1 origin (#1776, ADR 0110 §6, spec v1 §17.4): the obligation to send one aa:Provenance for one local fixity check of an asset original to one peer, written with the check for exactly the peers then eligible (delivered an announcement listing those bytes strictly before the check, after the cutoff); pending, then recorded once (activity_id) or declined (reason), never changed after. Local work, not authority to send.';


--
-- Name: federation_origin_provenance_work; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.federation_origin_provenance_work (
    transfer_event_id uuid NOT NULL,
    state text DEFAULT 'pending'::text NOT NULL,
    attempts integer DEFAULT 0 NOT NULL,
    next_attempt_at timestamp with time zone DEFAULT now() NOT NULL,
    last_reason text,
    activity_id uuid,
    reason text,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    decided_at timestamp with time zone,
    CONSTRAINT federation_origin_provenance_work_pkey PRIMARY KEY (transfer_event_id),
    CONSTRAINT federation_origin_provenance_work_event_fkey FOREIGN KEY (transfer_event_id) REFERENCES public.federation_origin_transfer_events(id) ON DELETE CASCADE,
    CONSTRAINT federation_origin_provenance_work_activity_key UNIQUE (activity_id),
    CONSTRAINT federation_origin_provenance_work_state_check CHECK ((state = ANY (ARRAY['pending'::text, 'recorded'::text, 'declined'::text]))),
    CONSTRAINT federation_origin_provenance_work_attempts_check CHECK ((attempts >= 0)),
    CONSTRAINT federation_origin_provenance_work_decision_check CHECK (CASE state
        WHEN 'pending'::text THEN ((decided_at IS NULL) AND (activity_id IS NULL) AND (reason IS NULL))
        WHEN 'recorded'::text THEN ((decided_at IS NOT NULL) AND (activity_id IS NOT NULL) AND (reason IS NULL))
        ELSE ((decided_at IS NOT NULL) AND (activity_id IS NULL) AND (reason IS NOT NULL) AND (reason <> ''::text))
    END)
);


--
-- Name: TABLE federation_origin_provenance_work; Type: COMMENT; Schema: public; Owner: -
--

COMMENT ON TABLE public.federation_origin_provenance_work IS 'archival-1 origin (#1577, spec v1 §17.4, ADR 0101): the obligation to send one aa:Provenance for one origin transfer event, inserted with the event; pending, then recorded once (activity_id) or declined (reason), never changed after. Local work, not authority to send: the live peer, share, asset and announcement are checked again.';


--
-- Name: federation_origin_transfer_events; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.federation_origin_transfer_events (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    event_type text DEFAULT 'transfer'::text NOT NULL,
    asset_id uuid NOT NULL,
    owner_user_ref bigint NOT NULL,
    peer_id uuid NOT NULL,
    share_id uuid NOT NULL,
    signer_key_id text NOT NULL,
    requester_actor_uri text,
    byte_class text NOT NULL,
    object_hash text NOT NULL,
    size_bytes bigint NOT NULL,
    bytes_sent bigint NOT NULL,
    started_at timestamp with time zone NOT NULL,
    completed_at timestamp with time zone NOT NULL,
    recorded_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT federation_origin_transfer_events_pkey PRIMARY KEY (id),
    CONSTRAINT federation_origin_transfer_events_asset_id_fkey FOREIGN KEY (asset_id) REFERENCES public.assets(id) ON DELETE CASCADE,
    CONSTRAINT federation_origin_transfer_events_event_type_check CHECK ((event_type = 'transfer'::text)),
    CONSTRAINT federation_origin_transfer_events_byte_class_check CHECK ((byte_class = 'original'::text)),
    CONSTRAINT federation_origin_transfer_events_hash_check CHECK ((object_hash ~ '^[0-9a-f]{64}$'::text)),
    CONSTRAINT federation_origin_transfer_events_size_check CHECK (((size_bytes >= 0) AND (bytes_sent = size_bytes))),
    CONSTRAINT federation_origin_transfer_events_signer_check CHECK (((signer_key_id <> ''::text) AND ((requester_actor_uri IS NULL) OR (requester_actor_uri <> ''::text)))),
    CONSTRAINT federation_origin_transfer_events_time_check CHECK ((completed_at >= started_at))
);


--
-- Name: federation_origin_provenance_work_due_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX federation_origin_provenance_work_due_idx ON public.federation_origin_provenance_work USING btree (next_attempt_at, transfer_event_id) WHERE (state = 'pending'::text);


--
-- Name: federation_origin_transfer_events_asset_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX federation_origin_transfer_events_asset_idx ON public.federation_origin_transfer_events USING btree (asset_id, completed_at);


--
-- Name: TABLE federation_origin_transfer_events; Type: COMMENT; Schema: public; Owner: -
--

COMMENT ON TABLE public.federation_origin_transfer_events IS 'archival-1 origin (#1577, spec v1 §17.4, ADR 0101): one immutable row per completed signed GET of the original file route, written after the whole body was copied: the asset (the row goes with it), snapshots of its owner, the peer and the share the CAS decision allowed (no foreign key: history, not a live permission), the signer, the validated hash and size, and the bytes written. This instance''s own transfer record, not proof of receipt or fixity; nothing sends it yet.';


--
-- Name: federation_outbox; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.federation_outbox (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    activity_id uuid NOT NULL,
    peer_id uuid NOT NULL,
    target_user_url text,
    status text DEFAULT 'queued'::text NOT NULL,
    attempts smallint DEFAULT 0 NOT NULL,
    next_attempt_at timestamp with time zone DEFAULT now() NOT NULL,
    last_attempt_at timestamp with time zone,
    last_error text DEFAULT ''::text NOT NULL,
    sent_at timestamp with time zone,
    delivered_with_key_id text,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    was_encrypted boolean DEFAULT false NOT NULL,
    sensitivity text,
    refused_reason text,
    conversation_share_id uuid,
    CONSTRAINT federation_outbox_status_check CHECK ((status = ANY (ARRAY['queued'::text, 'sent'::text, 'failed'::text, 'cancelled'::text, 'refused'::text])))
);


--
-- Name: TABLE federation_outbox; Type: COMMENT; Schema: public; Owner: -
--

COMMENT ON TABLE public.federation_outbox IS 'Per-recipient outbound queue. Derived from activities ledger via the dispatcher (Phase 1.22.D-b). Idempotent on (activity_id, peer_id, target_user_url) so the dispatcher is re-runnable. Sender-side emission refusal for restricted/embargo content (until 1.22.I ships X25519) is enforced at the dispatcher; refused activities never get an outbox row, they emit federation.emission.skipped audit instead.';


--
-- Name: COLUMN federation_outbox.was_encrypted; Type: COMMENT; Schema: public; Owner: -
--

COMMENT ON COLUMN public.federation_outbox.was_encrypted IS 'Phase 1.22.I-e: TRUE when the dispatcher took the encryption branch for this row (peer.Capabilities.SupportsE2E + recipient key cached). FALSE for the legacy 1.22.D plaintext path. The wire envelope is the source of truth; this column is an observability mirror for scenario 09 + the admin federation surface.';


--
-- Name: COLUMN federation_outbox.conversation_share_id; Type: COMMENT; Schema: public; Owner: -
--

COMMENT ON COLUMN public.federation_outbox.conversation_share_id IS 'conversation-1 sender (#1608, spec v1 §16.8): the exact share a conversation row is queued under, with its route (federation_conversation_deliveries.outbox_id). NULL for every other row, which keeps the one-row dedup per (activity, peer[, target_user_url]).';


--
-- Name: federation_peer_suggestions; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.federation_peer_suggestions (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    source_peer_id uuid NOT NULL,
    suggested_url text NOT NULL,
    suggested_display_name text NOT NULL,
    suggested_public_key text NOT NULL,
    suggested_fingerprint text NOT NULL,
    cached_at timestamp with time zone DEFAULT now() NOT NULL
);


--
-- Name: federation_peers; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.federation_peers (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    instance_url text NOT NULL,
    display_name text NOT NULL,
    instance_public_key text NOT NULL,
    trust_tier text DEFAULT 'connected'::text NOT NULL,
    encryption_policy text DEFAULT 'plaintext'::text NOT NULL,
    enabled boolean DEFAULT true NOT NULL,
    status text DEFAULT 'connected'::text NOT NULL,
    handshake_at timestamp with time zone DEFAULT now() NOT NULL,
    handshake_by_user_ref bigint NOT NULL,
    last_seen_at timestamp with time zone,
    notes text DEFAULT ''::text NOT NULL,
    share_in_visible_list boolean DEFAULT false NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    capabilities jsonb DEFAULT '[]'::jsonb NOT NULL,
    capabilities_negotiated_at timestamp with time zone,
    blocked boolean DEFAULT false NOT NULL,
    inbound_muted boolean DEFAULT false NOT NULL,
    inbound_filters text[] DEFAULT '{}'::text[] NOT NULL,
    CONSTRAINT federation_peers_blocked_disabled_check CHECK ((NOT (blocked AND enabled))),
    CONSTRAINT federation_peers_encryption_policy_check CHECK ((encryption_policy = ANY (ARRAY['plaintext'::text, 'e2e-encrypted'::text]))),
    CONSTRAINT federation_peers_inbound_filters_check CHECK ((inbound_filters <@ ARRAY['post_snapshots'::text, 'comments'::text, 'reactions'::text, 'annotations'::text, 'asset_versions'::text, 'mature_asset_versions'::text])),
    CONSTRAINT federation_peers_status_check CHECK ((status = ANY (ARRAY['pending_outbound'::text, 'pending_inbound'::text, 'connected'::text]))),
    CONSTRAINT federation_peers_trust_tier_check CHECK ((trust_tier = ANY (ARRAY['connected'::text, 'directory-listed'::text, 'auto-sync'::text])))
);


--
-- Name: COLUMN federation_peers.capabilities; Type: COMMENT; Schema: public; Owner: -
--

COMMENT ON COLUMN public.federation_peers.capabilities IS 'Bilateral capability intersection (what BOTH peers support). JSONB array of typed strings per federation/peer.Capability. Open vocabulary on the wire, closed dispatch in code. See ADR 0049 §Track B Decision 3.';


--
-- Name: COLUMN federation_peers.capabilities_negotiated_at; Type: COMMENT; Schema: public; Owner: -
--

COMMENT ON COLUMN public.federation_peers.capabilities_negotiated_at IS 'When the handshake completed with capability exchange. NULL means "never negotiated" (pre-1.22.I-d peer); peers in that state are surfaced via ListPeersMissingCapabilities for operator re-pairing. Distinct from `capabilities = ''[]''` which means "we negotiated and got an empty intersection" — also legal.';


--
-- Name: COLUMN federation_peers.blocked; Type: COMMENT; Schema: public; Owner: -
--

COMMENT ON COLUMN public.federation_peers.blocked IS 'An administrator''s persistent block of this peer (#73), distinct from pause. A blocked peer is always disabled (federation_peers_blocked_disabled_check); while blocked it cannot be resumed, defederated, re-offered, accepted or renegotiated, and its inbound handshake is refused. Unblocking leaves the peer disabled until it is resumed.';


--
-- Name: COLUMN federation_peers.inbound_muted; Type: COMMENT; Schema: public; Owner: -
--

COMMENT ON COLUMN public.federation_peers.inbound_muted IS 'An administrator''s inbound social mute of this peer (#73): new or edited incoming post snapshots and revisions, comments and revisions, Likes and new or revised annotations are refused (peer_muted). Withdrawals, transport, handshakes, stored content and outward traffic are unaffected. Distinct from blocked and enabled.';


--
-- Name: COLUMN federation_peers.inbound_filters; Type: COMMENT; Schema: public; Owner: -
--

COMMENT ON COLUMN public.federation_peers.inbound_filters IS 'An administrator''s inbound content filters for this peer (#73), from a closed catalogue: post_snapshots, comments, reactions, annotations, asset_versions, mature_asset_versions. Incoming material of a named kind is refused (content_filtered); withdrawals and stored content are unaffected.';


--
-- Name: federation_policy_work; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.federation_policy_work (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    kind text NOT NULL,
    asset_id uuid,
    post_id uuid,
    policy_id uuid,
    peer_id uuid,
    stage text,
    cursor_id uuid,
    not_before timestamp with time zone,
    cause text NOT NULL,
    reissue_bytes boolean DEFAULT false NOT NULL,
    created_at timestamp with time zone DEFAULT clock_timestamp() NOT NULL,
    CONSTRAINT federation_policy_work_cause_check CHECK ((cause = ANY (ARRAY['backfill'::text, 'object_changed'::text, 'policy_changed'::text, 'peer_changed'::text, 'manual_share_ended'::text]))),
    CONSTRAINT federation_policy_work_kind_check CHECK ((kind = ANY (ARRAY['asset'::text, 'post'::text, 'policy'::text, 'peer'::text]))),
    CONSTRAINT federation_policy_work_reissue_bytes_check CHECK (((NOT reissue_bytes) OR (kind = ANY (ARRAY['policy'::text, 'peer'::text])))),
    CONSTRAINT federation_policy_work_shape_check CHECK ((((kind = 'asset'::text) AND (asset_id IS NOT NULL) AND (post_id IS NULL) AND (policy_id IS NULL) AND (stage IS NULL) AND ((peer_id IS NULL) OR (cursor_id IS NULL))) OR ((kind = 'post'::text) AND (post_id IS NOT NULL) AND (asset_id IS NULL) AND (policy_id IS NULL) AND (stage IS NULL) AND ((peer_id IS NULL) OR (cursor_id IS NULL))) OR ((kind = 'policy'::text) AND (policy_id IS NOT NULL) AND (peer_id IS NOT NULL) AND (asset_id IS NULL) AND (post_id IS NULL) AND (stage IS NOT NULL)) OR ((kind = 'peer'::text) AND (peer_id IS NOT NULL) AND (asset_id IS NULL) AND (post_id IS NULL) AND (policy_id IS NULL) AND (stage IS NULL)))),
    CONSTRAINT federation_policy_work_stage_check CHECK (((stage IS NULL) OR (stage = ANY (ARRAY['linked'::text, 'asset'::text, 'post'::text]))))
);


--
-- Name: TABLE federation_policy_work; Type: COMMENT; Schema: public; Owner: -
--

COMMENT ON TABLE public.federation_policy_work IS 'Durable local work of the sharing policy processor (#1791, ADR 0111 section 14): ''asset'' and ''post'' rows (decide one object, for peer_id or every peer with a live policy), ''policy'' rows (a full pass of policy_id by stage, due at not_before when set) and ''peer'' rows (a full pass of every live policy of peer_id). UUID references and cursors only, no values. Deleted when its last page commits. No foreign keys, on purpose.';


--
-- Name: federation_received_assets; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.federation_received_assets (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    peer_id uuid NOT NULL,
    activity_uri text NOT NULL,
    actor_uri text NOT NULL,
    origin_asset_uri text NOT NULL,
    origin_asset_id uuid NOT NULL,
    version_uri text NOT NULL,
    version_number bigint NOT NULL,
    file_set_sha256 text NOT NULL,
    record jsonb NOT NULL,
    sensitivity text NOT NULL,
    signer_key_id text NOT NULL,
    signer_actor_uri text,
    state text DEFAULT 'pending'::text NOT NULL,
    reason text,
    attempts integer DEFAULT 0 NOT NULL,
    authorizing_grant_id uuid,
    received_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    completed_at timestamp with time zone,
    created_xid xid8 DEFAULT pg_current_xact_id() NOT NULL,
    next_attempt_at timestamp with time zone DEFAULT now() NOT NULL,
    withdrawn_at timestamp with time zone,
    predecessor_version_uri text,
    predecessor_id uuid,
    superseded_at timestamp with time zone,
    CONSTRAINT federation_received_assets_pkey PRIMARY KEY (id),
    CONSTRAINT federation_received_assets_peer_id_fkey FOREIGN KEY (peer_id) REFERENCES public.federation_peers(id) ON DELETE CASCADE,
    CONSTRAINT federation_received_assets_predecessor_fkey FOREIGN KEY (predecessor_id) REFERENCES public.federation_received_assets(id),
    CONSTRAINT federation_received_assets_state_check CHECK (state = ANY (ARRAY['pending'::text, 'complete'::text, 'superseded'::text, 'rejected'::text, 'withdrawn'::text])),
    -- complete: no reason, a commit time and the grant; superseded
    -- (00092): the same and when it was replaced; rejected: a reason;
    -- withdrawn (00091): reason withdrawn and its time; pending: possibly
    -- the last transient reason.
    CONSTRAINT federation_received_assets_state_shape_check CHECK (CASE state
        WHEN 'complete' THEN reason IS NULL AND completed_at IS NOT NULL AND authorizing_grant_id IS NOT NULL AND withdrawn_at IS NULL AND superseded_at IS NULL
        WHEN 'superseded' THEN reason IS NULL AND completed_at IS NOT NULL AND authorizing_grant_id IS NOT NULL AND withdrawn_at IS NULL AND superseded_at IS NOT NULL
        WHEN 'rejected' THEN reason IS NOT NULL AND completed_at IS NULL AND authorizing_grant_id IS NULL AND withdrawn_at IS NULL AND superseded_at IS NULL
        WHEN 'withdrawn' THEN reason = 'withdrawn'::text AND withdrawn_at IS NOT NULL
        ELSE completed_at IS NULL AND authorizing_grant_id IS NULL AND withdrawn_at IS NULL AND superseded_at IS NULL
    END),
    -- 00092: a record links a predecessor only if it was bound as a
    -- successor, and a successor that holds its bytes is linked.
    CONSTRAINT federation_received_assets_chain_check CHECK (
        (predecessor_id IS NULL OR predecessor_version_uri IS NOT NULL)
        AND (predecessor_version_uri IS NULL OR version_number > 1)
        AND (state <> ALL (ARRAY['complete'::text, 'superseded'::text]) OR predecessor_version_uri IS NULL OR predecessor_id IS NOT NULL)),
    CONSTRAINT federation_received_assets_reason_check CHECK (reason IS NULL OR reason = ANY (ARRAY[
        'no_inbound_grant'::text, 'fixity_mismatch'::text, 'length_mismatch'::text, 'origin_refused'::text,
        'revoked_during_fetch'::text, 'too_large'::text, 'sensitivity_refused'::text, 'version_conflict'::text,
        'version_unsupported'::text, 'redirect_refused'::text, 'class_not_available'::text, 'foreign_origin'::text,
        'foreign_signer'::text, 'invalid_request'::text, 'http_status'::text, 'timeout'::text,
        'transport_error'::text, 'lease_lost'::text, 'storage_error'::text, 'peer_unavailable'::text,
        'profile_not_negotiated'::text, 'archival_invalid'::text, 'awaiting_grant'::text, 'withdrawn'::text,
        'awaiting_predecessor'::text, 'predecessor_missing'::text, 'version_stale'::text])),
    CONSTRAINT federation_received_assets_sensitivity_check CHECK (sensitivity = ANY (ARRAY['public'::text, 'team'::text, 'restricted'::text, 'embargo'::text])),
    -- Only public and team records are ever held (§7.5.7.4: v1 has no
    -- encrypted file transport).
    CONSTRAINT federation_received_assets_held_tier_check CHECK (state = 'rejected'::text OR sensitivity = ANY (ARRAY['public'::text, 'team'::text])),
    CONSTRAINT federation_received_assets_version_number_check CHECK (version_number >= 1 AND version_number <= 9007199254740991),
    CONSTRAINT federation_received_assets_file_set_check CHECK (file_set_sha256 ~ '^[0-9a-f]{64}$'::text),
    CONSTRAINT federation_received_assets_attempts_check CHECK (attempts >= 0),
    CONSTRAINT federation_received_assets_record_check CHECK (jsonb_typeof(record) = 'object'::text),
    CONSTRAINT federation_received_assets_activity_key UNIQUE (peer_id, activity_uri)
);


--
-- Name: federation_received_assets_version_key; Type: INDEX; Schema: public; Owner: -
--

-- 00092: one record per version number and per version id of an asset
-- (a rejected one never blocks a later announcement); one current
-- version, one first version, one successor per version.
CREATE UNIQUE INDEX federation_received_assets_version_key
    ON public.federation_received_assets USING btree (peer_id, origin_asset_uri, version_number)
    WHERE (state <> 'rejected'::text);


--
-- Name: federation_received_assets_version_uri_key; Type: INDEX; Schema: public; Owner: -
--

CREATE UNIQUE INDEX federation_received_assets_version_uri_key
    ON public.federation_received_assets USING btree (peer_id, origin_asset_uri, version_uri)
    WHERE (state <> 'rejected'::text);


--
-- Name: federation_received_assets_current_key; Type: INDEX; Schema: public; Owner: -
--

CREATE UNIQUE INDEX federation_received_assets_current_key
    ON public.federation_received_assets USING btree (peer_id, origin_asset_uri)
    WHERE (state = 'complete'::text);


--
-- Name: federation_received_assets_first_key; Type: INDEX; Schema: public; Owner: -
--

CREATE UNIQUE INDEX federation_received_assets_first_key
    ON public.federation_received_assets USING btree (peer_id, origin_asset_uri)
    WHERE (state <> 'rejected'::text AND predecessor_version_uri IS NULL);


--
-- Name: federation_received_assets_successor_key; Type: INDEX; Schema: public; Owner: -
--

CREATE UNIQUE INDEX federation_received_assets_successor_key
    ON public.federation_received_assets USING btree (predecessor_id)
    WHERE (predecessor_id IS NOT NULL);


--
-- Name: federation_received_assets_peer_asset_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX federation_received_assets_peer_asset_idx
    ON public.federation_received_assets USING btree (peer_id, origin_asset_uri, received_at DESC);


--
-- Name: federation_received_assets_due_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX federation_received_assets_due_idx
    ON public.federation_received_assets USING btree (next_attempt_at, id)
    WHERE (state = 'pending'::text);


--
-- Name: TABLE federation_received_assets; Type: COMMENT; Schema: public; Owner: -
--

COMMENT ON TABLE public.federation_received_assets IS 'An aa:asset record a paired peer announced under archival-1 (#1574, spec v1 §17.2, §17.6), one row per announcing activity. complete = every original fetched under a live inbound grant, verified here and pinned under this record in one transaction; pending and rejected hold no pin. Held, not shown: no assets row, no reader yet. record and declared_* values are the sender''s untrusted claims.';


--
-- Name: COLUMN federation_received_assets.next_attempt_at; Type: COMMENT; Schema: public; Owner: -
--

COMMENT ON COLUMN public.federation_received_assets.next_attempt_at IS 'When a pending record may be started (#1574): now() when bound, a lease ahead while an attempt runs, a capped backoff ahead after a transient failure. assetingest.Worker claims due pending records with FOR UPDATE SKIP LOCKED.';


--
-- Name: COLUMN federation_received_assets.predecessor_version_uri; Type: COMMENT; Schema: public; Owner: -
--

COMMENT ON COLUMN public.federation_received_assets.predecessor_version_uri IS 'The version id this record must follow (#1575, spec v1 §17.2.1): set when it was bound as the successor of a version this instance had accepted of the asset; NULL for the first version received of it.';


--
-- Name: COLUMN federation_received_assets.predecessor_id; Type: COMMENT; Schema: public; Owner: -
--

COMMENT ON COLUMN public.federation_received_assets.predecessor_id IS 'The record of that predecessor, linked once, as this record completes and the predecessor becomes superseded (#1575).';


--
-- Name: COLUMN federation_received_assets.superseded_at; Type: COMMENT; Schema: public; Owner: -
--

COMMENT ON COLUMN public.federation_received_assets.superseded_at IS 'When a verified successor replaced this complete version (#1575). A superseded record keeps its originals verified and pinned.';


--
-- Name: federation_received_asset_files; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.federation_received_asset_files (
    received_asset_id uuid NOT NULL,
    "position" integer NOT NULL,
    role text NOT NULL,
    object_hash text NOT NULL,
    size_bytes bigint NOT NULL,
    checksums jsonb NOT NULL,
    declared_media_type text NOT NULL,
    declared_original_filename text,
    state text DEFAULT 'pending'::text NOT NULL,
    verified_at timestamp with time zone,
    detected_media_type text,
    detected_by text,
    access_failure_reason text,
    pixel_width integer,
    pixel_height integer,
    geometry_by text,
    display_validated_by text,
    CONSTRAINT federation_received_asset_files_pkey PRIMARY KEY (received_asset_id, "position"),
    CONSTRAINT federation_received_asset_files_received_asset_id_fkey FOREIGN KEY (received_asset_id) REFERENCES public.federation_received_assets(id) ON DELETE CASCADE,
    CONSTRAINT federation_received_asset_files_position_check CHECK ("position" >= 0 AND "position" < 256),
    CONSTRAINT federation_received_asset_files_role_check CHECK (role = ANY (ARRAY['original'::text, 'preservation'::text, 'access'::text])),
    CONSTRAINT federation_received_asset_files_hash_check CHECK (object_hash ~ '^[0-9a-f]{64}$'::text),
    CONSTRAINT federation_received_asset_files_size_check CHECK (size_bytes >= 0 AND size_bytes <= 9007199254740991),
    CONSTRAINT federation_received_asset_files_checksums_check CHECK (jsonb_typeof(checksums) = 'array'::text),
    CONSTRAINT federation_received_asset_files_media_type_check CHECK (octet_length(declared_media_type) >= 3 AND octet_length(declared_media_type) <= 255),
    CONSTRAINT federation_received_asset_files_filename_check CHECK (declared_original_filename IS NULL OR (
        octet_length(declared_original_filename) >= 1 AND octet_length(declared_original_filename) <= 255
        AND declared_original_filename <> ALL (ARRAY['.'::text, '..'::text])
        AND strpos(declared_original_filename, '/'::text) = 0 AND strpos(declared_original_filename, '\'::text) = 0
        AND declared_original_filename !~ '[\x01-\x1f\x7f]'::text)),
    CONSTRAINT federation_received_asset_files_state_check CHECK (state = ANY (ARRAY['pending'::text, 'verified'::text, 'not_transferred'::text, 'withdrawn'::text])),
    -- Originals are fetched and verified (and withdrawn with their record,
    -- 00091); an access copy is a claim until received and verified, and
    -- withdrawn with its record (00104); preservation entries are claims
    -- only.
    CONSTRAINT federation_received_asset_files_role_state_check CHECK (CASE role
        WHEN 'original' THEN state = ANY (ARRAY['pending'::text, 'verified'::text, 'withdrawn'::text])
        WHEN 'access' THEN state = ANY (ARRAY['not_transferred'::text, 'verified'::text, 'withdrawn'::text])
        ELSE state = 'not_transferred'::text
    END),
    CONSTRAINT federation_received_asset_files_verified_check CHECK (CASE state
        WHEN 'verified' THEN verified_at IS NOT NULL
        WHEN 'withdrawn' THEN TRUE
        ELSE verified_at IS NULL
    END),
    CONSTRAINT federation_received_asset_files_detected_check CHECK (
        ((detected_media_type IS NULL) = (detected_by IS NULL))
        AND (detected_media_type IS NULL OR (role = 'original'::text AND state = ANY (ARRAY['verified'::text, 'withdrawn'::text])
             AND octet_length(detected_media_type) >= 3 AND octet_length(detected_media_type) <= 255
             AND octet_length(detected_by) >= 1 AND octet_length(detected_by) <= 128))),
    CONSTRAINT federation_received_asset_files_access_reason_check CHECK (
        access_failure_reason IS NULL OR (role = 'access'::text AND state = 'not_transferred'::text AND access_failure_reason = ANY (ARRAY[
        'invalid_request'::text, 'peer_unavailable'::text, 'profile_not_negotiated'::text, 'foreign_origin'::text,
        'foreign_signer'::text, 'class_not_available'::text, 'sensitivity_refused'::text, 'too_large'::text,
        'no_inbound_grant'::text, 'origin_refused'::text, 'redirect_refused'::text, 'http_status'::text,
        'length_mismatch'::text, 'fixity_mismatch'::text, 'timeout'::text, 'transport_error'::text,
        'revoked_during_fetch'::text, 'lease_lost'::text, 'storage_error'::text]))),
    -- A withdrawn access row was verified, and keeps when.
    CONSTRAINT federation_received_asset_files_access_withdrawn_check CHECK (
        role <> 'access'::text OR state <> 'withdrawn'::text OR verified_at IS NOT NULL),
    -- The receiver's measured geometry of a verified original (00108):
    -- all or nothing, bounded, kept on withdrawal.
    CONSTRAINT federation_received_asset_files_geometry_check CHECK (
        ((pixel_width IS NULL) = (pixel_height IS NULL)) AND ((pixel_width IS NULL) = (geometry_by IS NULL))
        AND (pixel_width IS NULL OR (role = 'original'::text AND state = ANY (ARRAY['verified'::text, 'withdrawn'::text])
             AND pixel_width >= 1 AND pixel_width <= 65535 AND pixel_height >= 1 AND pixel_height <= 65535
             AND octet_length(geometry_by) >= 1 AND octet_length(geometry_by) <= 128))),
    -- The receiver's display validation of a verified original (00109):
    -- only on a measured JPEG, bounded, kept on withdrawal.
    CONSTRAINT federation_received_asset_files_display_check CHECK (
        display_validated_by IS NULL OR (role = 'original'::text AND state = ANY (ARRAY['verified'::text, 'withdrawn'::text])
             AND detected_media_type IS NOT DISTINCT FROM 'image/jpeg'::text AND pixel_width IS NOT NULL
             AND octet_length(display_validated_by) >= 1 AND octet_length(display_validated_by) <= 128))
);


--
-- Name: COLUMN federation_received_asset_files.detected_media_type; Type: COMMENT; Schema: public; Owner: -
--

COMMENT ON COLUMN public.federation_received_asset_files.detected_media_type IS 'The receiver''s own identification of a verified original''s bytes (#1574), written when the record completes; declared_media_type is the sender''s claim.';


--
-- Name: COLUMN federation_received_asset_files.detected_by; Type: COMMENT; Schema: public; Owner: -
--

COMMENT ON COLUMN public.federation_received_asset_files.detected_by IS 'The tool that produced detected_media_type (#1574).';


--
-- Name: COLUMN federation_received_asset_files.pixel_width; Type: COMMENT; Schema: public; Owner: -
--

COMMENT ON COLUMN public.federation_received_asset_files.pixel_width IS 'The receiver''s measurement of a verified original''s displayed width in pixels (#1575, ADR 0104): the header''s width, swapped with its height for an EXIF orientation of 5 to 8. Set with its verification, never changed; NULL when not measured.';


--
-- Name: COLUMN federation_received_asset_files.pixel_height; Type: COMMENT; Schema: public; Owner: -
--

COMMENT ON COLUMN public.federation_received_asset_files.pixel_height IS 'The receiver''s measurement of a verified original''s displayed height in pixels (#1575, ADR 0104). Set with pixel_width, never changed; NULL when not measured.';


--
-- Name: COLUMN federation_received_asset_files.geometry_by; Type: COMMENT; Schema: public; Owner: -
--

COMMENT ON COLUMN public.federation_received_asset_files.geometry_by IS 'The measurement that produced pixel_width and pixel_height (#1575).';


--
-- Name: COLUMN federation_received_asset_files.display_validated_by; Type: COMMENT; Schema: public; Owner: -
--

COMMENT ON COLUMN public.federation_received_asset_files.display_validated_by IS 'The receiver''s display validation of a verified original (#1575, ADR 0104): the validation that decoded the whole image, here, to exactly pixel_width by pixel_height. Set with its verification, never changed; NULL when not validated, which says nothing else about the original.';


--
-- Name: COLUMN federation_received_asset_files.access_failure_reason; Type: COMMENT; Schema: public; Owner: -
--

COMMENT ON COLUMN public.federation_received_asset_files.access_failure_reason IS 'Why the last attempt to receive this access copy failed (#1597, spec v1 §16.7): a bounded transfer reason, only on a not_transferred access row. NULL: unattempted (every row written before 00104), or not an access row.';


--
-- Name: federation_received_access_work; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.federation_received_access_work (
    received_asset_id uuid NOT NULL,
    "position" integer NOT NULL,
    attempts integer DEFAULT 0 NOT NULL,
    next_attempt_at timestamp with time zone DEFAULT now() NOT NULL,
    claim_token uuid,
    claim_expires_at timestamp with time zone,
    last_reason text,
    admitted_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT federation_received_access_work_attempts_check CHECK (((attempts >= 0) AND (attempts <= 100))),
    CONSTRAINT federation_received_access_work_claim_check CHECK (((claim_token IS NULL) = (claim_expires_at IS NULL))),
    CONSTRAINT federation_received_access_work_last_reason_check CHECK (((last_reason IS NULL) OR (last_reason = ANY (ARRAY['timeout'::text, 'transport_error'::text, 'http_status'::text, 'lease_lost'::text]))))
);


--
-- Name: TABLE federation_received_access_work; Type: COMMENT; Schema: public; Owner: -
--

COMMENT ON TABLE public.federation_received_access_work IS 'Admitted, undecided access-copy work (#1597, spec v1 §16.7): one row per access entry being fetched, bounded in number, with its due time, attempts and claim. The file row (federation_received_asset_files) is the candidate and the outcome; this row only schedules it and is deleted when the work is decided or stale.';


--
-- Name: COLUMN federation_received_access_work.claim_token; Type: COMMENT; Schema: public; Owner: -
--

COMMENT ON COLUMN public.federation_received_access_work.claim_token IS 'The current claim (#1597): set with claim_expires_at when a worker takes the row; every write that decides the work requires this token, unexpired.';


--
-- Name: COLUMN federation_received_access_work.last_reason; Type: COMMENT; Schema: public; Owner: -
--

COMMENT ON COLUMN public.federation_received_access_work.last_reason IS 'The last transient failure that rescheduled the row (#1597): timeout, transport_error, http_status (429/5xx) or lease_lost.';


--


--
-- Name: federation_received_asset_fields; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.federation_received_asset_fields (
    revision_id uuid NOT NULL,
    profile_token text NOT NULL,
    member text NOT NULL,
    snapshot jsonb NOT NULL,
    published_seconds bigint NOT NULL,
    published_nanos integer NOT NULL,
    published_text text NOT NULL,
    origin_signer_key_id text NOT NULL,
    origin_signature_algorithm text NOT NULL,
    origin_signature_value text NOT NULL,
    recipient_signer_key_id text NOT NULL,
    received_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT federation_received_asset_fields_member_check CHECK (((octet_length(member) <= 65536) AND (snapshot = (member)::jsonb))),
    CONSTRAINT federation_received_asset_fields_nanos_check CHECK (((published_nanos >= 0) AND (published_nanos <= 999999999))),
    CONSTRAINT federation_received_asset_fields_profile_check CHECK ((profile_token = 'asset-fields-1'::text)),
    CONSTRAINT federation_received_asset_fields_signers_check CHECK (((origin_signer_key_id <> ''::text) AND (origin_signature_algorithm <> ''::text) AND (origin_signature_value <> ''::text) AND (recipient_signer_key_id <> ''::text))),
    CONSTRAINT federation_received_asset_fields_snapshot_check CHECK (((jsonb_typeof(snapshot) = 'object'::text) AND ((snapshot - 'fields'::text) = '{}'::jsonb) AND (jsonb_typeof((snapshot -> 'fields'::text)) = 'array'::text) AND (jsonb_array_length((snapshot -> 'fields'::text)) <= 64)))
);


--
-- Name: TABLE federation_received_asset_fields; Type: COMMENT; Schema: public; Owner: -
--

COMMENT ON TABLE public.federation_received_asset_fields IS 'The complete custom-value snapshot of an asset-fields-1 Update as this instance received it (#1776, spec v1 §19.6): one immutable row per accepted aa:fields member, linked to its revision, in its RFC 8785 form, with the signed published to the nanosecond, the first accepted origin signature as declared, and this instance''s recipient identity. The peer''s claims: no local definition, value or permission is created from it, which snapshot is current and whether a claim may be shown are derived when read, and nothing that decides access reads it.';


--
-- Name: federation_received_access_work federation_received_access_work_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.federation_received_access_work
    ADD CONSTRAINT federation_received_access_work_pkey PRIMARY KEY (received_asset_id, "position");


--


--
-- Name: federation_received_asset_fields federation_received_asset_fields_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.federation_received_asset_fields
    ADD CONSTRAINT federation_received_asset_fields_pkey PRIMARY KEY (revision_id);


--
-- Name: federation_received_access_work_due_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX federation_received_access_work_due_idx ON public.federation_received_access_work USING btree (next_attempt_at, received_asset_id, "position");


--
-- Name: federation_received_asset_files_access_unattempted_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX federation_received_asset_files_access_unattempted_idx ON public.federation_received_asset_files USING btree (received_asset_id, "position") WHERE ((role = 'access'::text) AND (state = 'not_transferred'::text) AND (access_failure_reason IS NULL));


--


--
-- Name: federation_received_access_work federation_received_access_work_file_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.federation_received_access_work
    ADD CONSTRAINT federation_received_access_work_file_fkey FOREIGN KEY (received_asset_id, "position") REFERENCES public.federation_received_asset_files(received_asset_id, "position") ON DELETE CASCADE;


--
-- Name: federation_received_asset_fields federation_received_asset_fields_revision_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.federation_received_asset_fields
    ADD CONSTRAINT federation_received_asset_fields_revision_id_fkey FOREIGN KEY (revision_id) REFERENCES public.federation_received_asset_revisions(id) ON DELETE CASCADE;


--
-- Name: federation_conversation_deliveries; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.federation_conversation_deliveries (
    activity_id uuid NOT NULL,
    peer_id uuid NOT NULL,
    share_id uuid NOT NULL,
    audience_activity_uri text NOT NULL,
    parent_activity_uri text,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    outbox_id uuid,
    CONSTRAINT federation_conversation_deliveries_pkey PRIMARY KEY (activity_id, peer_id, share_id),
    CONSTRAINT federation_conversation_deliveries_outbox_id_key UNIQUE (outbox_id),
    CONSTRAINT federation_conversation_deliveries_activity_id_fkey FOREIGN KEY (activity_id) REFERENCES public.activities(id) ON DELETE CASCADE,
    CONSTRAINT federation_conversation_deliveries_outbox_id_fkey FOREIGN KEY (outbox_id) REFERENCES public.federation_outbox(id) ON DELETE SET NULL,
    CONSTRAINT federation_conversation_deliveries_peer_id_fkey FOREIGN KEY (peer_id) REFERENCES public.federation_peers(id) ON DELETE CASCADE,
    CONSTRAINT federation_conversation_deliveries_share_id_fkey FOREIGN KEY (share_id) REFERENCES public.federation_shares(id) ON DELETE CASCADE,
    CONSTRAINT federation_conversation_deliveries_audience_check CHECK ((audience_activity_uri ~ '^https://'::text))
);


--
-- Name: TABLE federation_conversation_deliveries; Type: COMMENT; Schema: public; Owner: -
--

COMMENT ON TABLE public.federation_conversation_deliveries IS 'conversation-1 sender (#1608, spec v1 §16.8): the exact share, and its aa:Share id (aa:audience), one queued conversation activity is sent under to one peer.';


--
-- Name: COLUMN federation_conversation_deliveries.outbox_id; Type: COMMENT; Schema: public; Owner: -
--

COMMENT ON COLUMN public.federation_conversation_deliveries.outbox_id IS 'conversation-1 sender (#1608): the one outbox row this route belongs to. NULL only for a route 00124 could not link to a row; the delivery worker then reads it by activity and peer, as before.';


--
-- Name: federation_conversation_snapshot_deliveries; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.federation_conversation_snapshot_deliveries (
    activity_id uuid NOT NULL,
    peer_id uuid NOT NULL,
    share_id uuid NOT NULL,
    audience_activity_uri text NOT NULL,
    post_id uuid NOT NULL,
    author_user_ref bigint NOT NULL,
    carried_snapshot boolean NOT NULL,
    unconfirmed_attempts integer DEFAULT 0 NOT NULL,
    first_projected_at timestamp with time zone DEFAULT now() NOT NULL,
    last_projected_at timestamp with time zone DEFAULT now() NOT NULL,
    delivered_at timestamp with time zone,
    CONSTRAINT federation_conversation_snapshot_deliveries_pkey PRIMARY KEY (activity_id, peer_id),
    CONSTRAINT federation_conversation_snapshot_deliveries_activity_id_fkey FOREIGN KEY (activity_id) REFERENCES public.activities(id) ON DELETE CASCADE,
    CONSTRAINT federation_conversation_snapshot_deliveries_peer_id_fkey FOREIGN KEY (peer_id) REFERENCES public.federation_peers(id) ON DELETE CASCADE,
    CONSTRAINT federation_conversation_snapshot_deliveries_audience_check CHECK ((audience_activity_uri ~ '^https://'::text)),
    CONSTRAINT federation_conversation_snapshot_deliveries_attempts_check CHECK ((unconfirmed_attempts >= 0)),
    CONSTRAINT federation_conversation_snapshot_deliveries_shape_check CHECK ((carried_snapshot OR ((delivered_at IS NULL) AND (unconfirmed_attempts = 0))))
);


--
-- Name: federation_conversation_snapshot_deliveries_post_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX federation_conversation_snapshot_deliveries_post_idx ON public.federation_conversation_snapshot_deliveries USING btree (post_id, author_user_ref);


--
-- Name: TABLE federation_conversation_snapshot_deliveries; Type: COMMENT; Schema: public; Owner: -
--

COMMENT ON TABLE public.federation_conversation_snapshot_deliveries IS 'conversation-1 sender (#1608, spec v1 §16.8): one outbox delivery (activity, peer) of a bootstrap aa:Share of a post or a revision of it, with its association (share, aa:Share id), post and author. carried_snapshot: the first attempt carried aa:post (fixed for the delivery). delivered_at: an acknowledged attempt carried it; unconfirmed_attempts: attempts that carried it whose storage is unknown. Deleting or unpublishing the post retracts it under exactly the associations that carried one.';


--
-- Name: federation_received_posts; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.federation_received_posts (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    peer_id uuid NOT NULL,
    grant_activity_uri text NOT NULL,
    object_uri text NOT NULL,
    author_actor_uri text NOT NULL,
    title text NOT NULL,
    description text NOT NULL,
    sensitivity text NOT NULL,
    comments_enabled boolean NOT NULL,
    published_at timestamp with time zone NOT NULL,
    updated_at timestamp with time zone NOT NULL,
    logical_digest text NOT NULL,
    received_at timestamp with time zone DEFAULT now() NOT NULL,
    version_published_seconds bigint,
    version_published_nanos integer,
    version_activity_uri text,
    retracted_at timestamp with time zone,
    retracted_activity_uri text,
    CONSTRAINT federation_received_posts_pkey PRIMARY KEY (id),
    CONSTRAINT federation_received_posts_grant_key UNIQUE (peer_id, grant_activity_uri),
    CONSTRAINT federation_received_posts_peer_id_fkey FOREIGN KEY (peer_id) REFERENCES public.federation_peers(id) ON DELETE CASCADE,
    CONSTRAINT federation_received_posts_sensitivity_check CHECK ((sensitivity = ANY (ARRAY['public'::text, 'team'::text]))),
    CONSTRAINT federation_received_posts_dates_check CHECK ((updated_at >= published_at)),
    CONSTRAINT federation_received_posts_version_check CHECK ((((version_published_seconds IS NULL) = (version_activity_uri IS NULL)) AND ((version_published_nanos IS NULL) = (version_activity_uri IS NULL)))),
    CONSTRAINT federation_received_posts_version_nanos_check CHECK (((version_published_nanos >= 0) AND (version_published_nanos <= 999999999))),
    CONSTRAINT federation_received_posts_retracted_check CHECK (((retracted_at IS NULL) = (retracted_activity_uri IS NULL)))
);


--
-- Name: federation_received_posts_object_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX federation_received_posts_object_idx ON public.federation_received_posts USING btree (peer_id, object_uri);


--
-- Name: federation_received_posts_recent_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX federation_received_posts_recent_idx ON public.federation_received_posts USING btree (received_at DESC, id);


--
-- Name: TABLE federation_received_posts; Type: COMMENT; Schema: public; Owner: -
--

COMMENT ON TABLE public.federation_received_posts IS 'conversation-1 receiver (#1608, spec v1 §16.8): a peer''s aa:post snapshot from the bootstrap aa:Share, bound to that exact grant (peer_id, grant_activity_uri). Never a local post; read only through the received-post API under the live grant. The text values are the sender''s untrusted claims.';


--
-- Name: COLUMN federation_received_posts.version_activity_uri; Type: COMMENT; Schema: public; Owner: -
--

COMMENT ON COLUMN public.federation_received_posts.version_activity_uri IS 'conversation-1 (#1608, spec v1 §16.8): the bootstrap aa:Share or the latest applied Update of the post whose snapshot the record shows, with its signed published time to the nanosecond in version_published_seconds and version_published_nanos. A later revision applies only when its (published, id) is greater. NULL on a record stored before it, whose version is its bootstrap aa:Share (grant_activity_uri), at the published time of that stored delivery.';


--
-- Name: COLUMN federation_received_posts.retracted_activity_uri; Type: COMMENT; Schema: public; Owner: -
--

COMMENT ON COLUMN public.federation_received_posts.retracted_activity_uri IS 'conversation-1 (#1608, spec v1 §16.8): the author''s Delete of the post that retracted this record, at retracted_at. The title and description are cleared and the record and its conversation are no longer read; a retraction is final for this grant association.';


--
-- Name: federation_received_post_comments; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.federation_received_post_comments (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    received_post_id uuid,
    peer_id uuid NOT NULL,
    activity_uri text NOT NULL,
    grant_activity_uri text NOT NULL,
    actor_uri text NOT NULL,
    content text NOT NULL,
    parent_activity_uri text,
    published_at timestamp with time zone NOT NULL,
    logical_digest text NOT NULL,
    received_at timestamp with time zone DEFAULT now() NOT NULL,
    published_seconds bigint,
    published_nanos integer,
    revision_published_seconds bigint,
    revision_published_nanos integer,
    revision_activity_uri text,
    deleted_at timestamp with time zone,
    deleted_activity_uri text,
    CONSTRAINT federation_received_post_comments_pkey PRIMARY KEY (id),
    CONSTRAINT federation_received_post_comments_activity_key UNIQUE (peer_id, activity_uri),
    CONSTRAINT federation_received_post_comments_post_fkey FOREIGN KEY (received_post_id) REFERENCES public.federation_received_posts(id) ON DELETE SET NULL,
    CONSTRAINT federation_received_post_comments_peer_id_fkey FOREIGN KEY (peer_id) REFERENCES public.federation_peers(id) ON DELETE CASCADE,
    CONSTRAINT federation_received_post_comments_parent_check CHECK (((parent_activity_uri IS NULL) OR (parent_activity_uri <> activity_uri))),
    CONSTRAINT federation_received_post_comments_published_check CHECK (((published_seconds IS NULL) = (published_nanos IS NULL))),
    CONSTRAINT federation_received_post_comments_published_nanos_check CHECK (((published_nanos >= 0) AND (published_nanos <= 999999999))),
    CONSTRAINT federation_received_post_comments_revision_check CHECK ((((revision_published_seconds IS NULL) = (revision_activity_uri IS NULL)) AND ((revision_published_nanos IS NULL) = (revision_activity_uri IS NULL)))),
    CONSTRAINT federation_received_post_comments_revision_nanos_check CHECK (((revision_published_nanos >= 0) AND (revision_published_nanos <= 999999999))),
    CONSTRAINT federation_received_post_comments_deleted_check CHECK (((deleted_at IS NULL) = (deleted_activity_uri IS NULL)))
);


--
-- Name: federation_received_post_comments_post_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX federation_received_post_comments_post_idx ON public.federation_received_post_comments USING btree (received_post_id, published_at);


--
-- Name: TABLE federation_received_post_comments; Type: COMMENT; Schema: public; Owner: -
--

COMMENT ON TABLE public.federation_received_post_comments IS 'conversation-1 receiver (#1608, spec v1 §16.8): one comment or reply a peer sent under the exact grant its aa:audience named, with the logical digest a repeated delivery of the same activity must match. Read only through the received-post API under that live grant at comment scope.';


--
-- Name: COLUMN federation_received_post_comments.published_nanos; Type: COMMENT; Schema: public; Owner: -
--

COMMENT ON COLUMN public.federation_received_post_comments.published_nanos IS 'conversation-1 (#1608, spec v1 §16.8): with published_seconds, the Create''s signed published time to the nanosecond, the comment''s initial version in the edit order. NULL on a row stored before it, ordered by published_at to the microsecond.';


--
-- Name: COLUMN federation_received_post_comments.revision_activity_uri; Type: COMMENT; Schema: public; Owner: -
--

COMMENT ON COLUMN public.federation_received_post_comments.revision_activity_uri IS 'conversation-1 (#1608, spec v1 §16.8): the Update whose text the comment shows, with its signed published time to the nanosecond in revision_published_seconds and revision_published_nanos. A later Update applies only when its (published, id) is greater. NULL until the first edit.';


--
-- Name: COLUMN federation_received_post_comments.deleted_activity_uri; Type: COMMENT; Schema: public; Owner: -
--

COMMENT ON COLUMN public.federation_received_post_comments.deleted_activity_uri IS 'conversation-1 (#1608, spec v1 §16.8): the sender''s Delete that removed the comment, at deleted_at. The text is cleared and the comment is no longer read; a deletion is final.';


--
-- Name: federation_received_post_comment_tombstones; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.federation_received_post_comment_tombstones (
    peer_id uuid NOT NULL,
    original_activity_uri text NOT NULL,
    actor_uri text NOT NULL,
    grant_activity_uri text NOT NULL,
    delete_activity_uri text NOT NULL,
    recorded_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT federation_received_post_comment_tombstones_pkey PRIMARY KEY (peer_id, original_activity_uri, actor_uri, grant_activity_uri),
    CONSTRAINT federation_received_post_comment_tombstones_peer_id_fkey FOREIGN KEY (peer_id) REFERENCES public.federation_peers(id) ON DELETE CASCADE
);


--
-- Name: TABLE federation_received_post_comment_tombstones; Type: COMMENT; Schema: public; Owner: -
--

COMMENT ON TABLE public.federation_received_post_comment_tombstones IS 'conversation-1 receiver (#1608, spec v1 §16.8): a Delete of a comment that arrived before the Create it names, for that peer, actor, original id and grant. A matching Create arriving later is stored deleted; an Update waiting for it is dropped.';


--
-- Name: federation_received_post_likes; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.federation_received_post_likes (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    actor_user_ref bigint NOT NULL,
    peer_id uuid NOT NULL,
    object_uri text NOT NULL,
    author_uri text NOT NULL,
    like_activity_uri text NOT NULL,
    liked_at timestamp with time zone DEFAULT now() NOT NULL,
    withdrawn_at timestamp with time zone,
    undo_activity_uri text,
    CONSTRAINT federation_received_post_likes_pkey PRIMARY KEY (id),
    CONSTRAINT federation_received_post_likes_like_activity_uri_key UNIQUE (like_activity_uri),
    CONSTRAINT federation_received_post_likes_actor_user_ref_fkey FOREIGN KEY (actor_user_ref) REFERENCES public."user"(ref) ON DELETE CASCADE,
    CONSTRAINT federation_received_post_likes_peer_id_fkey FOREIGN KEY (peer_id) REFERENCES public.federation_peers(id) ON DELETE CASCADE,
    CONSTRAINT federation_received_post_likes_withdrawn_check CHECK (((withdrawn_at IS NULL) = (undo_activity_uri IS NULL)))
);


--
-- Name: federation_received_post_likes_active_key; Type: INDEX; Schema: public; Owner: -
--

CREATE UNIQUE INDEX federation_received_post_likes_active_key ON public.federation_received_post_likes USING btree (actor_user_ref, peer_id, object_uri) WHERE (withdrawn_at IS NULL);


--
-- Name: TABLE federation_received_post_likes; Type: COMMENT; Schema: public; Owner: -
--

COMMENT ON TABLE public.federation_received_post_likes IS '#1608: a local user''s Like of a received post, by the peer and the post''s URI there (never a snapshot id), with the Like''s activity id and author kept for its Undo. At most one not withdrawn per user, peer and post. The user''s own state only: never a count or the owner''s ledger.';


--
-- Name: federation_received_asset_likes; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.federation_received_asset_likes (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    actor_user_ref bigint NOT NULL,
    peer_id uuid NOT NULL,
    origin_asset_uri text NOT NULL,
    recipient_uri text NOT NULL,
    like_activity_uri text NOT NULL,
    liked_at timestamp with time zone DEFAULT now() NOT NULL,
    withdrawn_at timestamp with time zone,
    undo_activity_uri text,
    CONSTRAINT federation_received_asset_likes_pkey PRIMARY KEY (id),
    CONSTRAINT federation_received_asset_likes_like_activity_uri_key UNIQUE (like_activity_uri),
    CONSTRAINT federation_received_asset_likes_actor_user_ref_fkey FOREIGN KEY (actor_user_ref) REFERENCES public."user"(ref) ON DELETE CASCADE,
    CONSTRAINT federation_received_asset_likes_peer_id_fkey FOREIGN KEY (peer_id) REFERENCES public.federation_peers(id) ON DELETE CASCADE,
    CONSTRAINT federation_received_asset_likes_withdrawn_check CHECK (((withdrawn_at IS NULL) = (undo_activity_uri IS NULL)))
);


--
-- Name: federation_received_asset_likes_active_key; Type: INDEX; Schema: public; Owner: -
--

CREATE UNIQUE INDEX federation_received_asset_likes_active_key ON public.federation_received_asset_likes USING btree (actor_user_ref, peer_id, origin_asset_uri) WHERE (withdrawn_at IS NULL);


--
-- Name: TABLE federation_received_asset_likes; Type: COMMENT; Schema: public; Owner: -
--

COMMENT ON TABLE public.federation_received_asset_likes IS '#1608: a local user''s Like of a received asset, by the peer and the asset''s URI on its origin (never a received record id), with the Like''s activity id and recipient kept for its Undo. At most one not withdrawn per user, peer and asset. The user''s own state only: never a count or the owner''s ledger.';


--
-- Name: federation_received_post_retractions; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.federation_received_post_retractions (
    peer_id uuid NOT NULL,
    grant_activity_uri text NOT NULL,
    object_uri text NOT NULL,
    actor_uri text NOT NULL,
    delete_activity_uri text NOT NULL,
    recorded_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT federation_received_post_retractions_pkey PRIMARY KEY (peer_id, grant_activity_uri, object_uri, actor_uri),
    CONSTRAINT federation_received_post_retractions_peer_id_fkey FOREIGN KEY (peer_id) REFERENCES public.federation_peers(id) ON DELETE CASCADE
);


--
-- Name: TABLE federation_received_post_retractions; Type: COMMENT; Schema: public; Owner: -
--

COMMENT ON TABLE public.federation_received_post_retractions IS 'conversation-1 receiver (#1608, spec v1 §16.8): a Delete of a post that arrived before its grant had a received post, for that peer, grant, post and signing actor. A snapshot arriving later under that grant from that author is stored retracted; one from another author is not affected.';


--
-- Name: federation_received_conversation_likes; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.federation_received_conversation_likes (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    received_post_id uuid,
    peer_id uuid NOT NULL,
    activity_uri text NOT NULL,
    grant_activity_uri text NOT NULL,
    actor_uri text NOT NULL,
    logical_digest text NOT NULL,
    received_at timestamp with time zone DEFAULT now() NOT NULL,
    undone_at timestamp with time zone,
    undo_activity_uri text,
    CONSTRAINT federation_received_conversation_likes_pkey PRIMARY KEY (id),
    CONSTRAINT federation_received_conversation_likes_activity_key UNIQUE (peer_id, activity_uri),
    CONSTRAINT federation_received_conversation_likes_post_fkey FOREIGN KEY (received_post_id) REFERENCES public.federation_received_posts(id) ON DELETE SET NULL,
    CONSTRAINT federation_received_conversation_likes_peer_id_fkey FOREIGN KEY (peer_id) REFERENCES public.federation_peers(id) ON DELETE CASCADE,
    CONSTRAINT federation_received_conversation_likes_undone_check CHECK (((undone_at IS NULL) = (undo_activity_uri IS NULL)))
);


--
-- Name: federation_received_conversation_likes_post_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX federation_received_conversation_likes_post_idx ON public.federation_received_conversation_likes USING btree (received_post_id) WHERE (undone_at IS NULL);


--
-- Name: federation_received_conv_likes_post_ref_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX federation_received_conv_likes_post_ref_idx ON public.federation_received_conversation_likes USING btree (received_post_id);


--
-- Name: TABLE federation_received_conversation_likes; Type: COMMENT; Schema: public; Owner: -
--

COMMENT ON TABLE public.federation_received_conversation_likes IS 'conversation-1 receiver (#1608, spec v1 §16.8): a Like a peer delivered of the post it shared, under the grant its aa:audience named, by its signed actor and Like id; its Undo by the same peer, actor and grant marks it undone, finally. Separate from local users'' Likes of a received post (federation_received_post_likes) and from Likes of local objects.';


--
-- Name: federation_received_conversation_like_tombstones; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.federation_received_conversation_like_tombstones (
    peer_id uuid NOT NULL,
    original_activity_uri text NOT NULL,
    actor_uri text NOT NULL,
    grant_activity_uri text NOT NULL,
    undo_activity_uri text NOT NULL,
    recorded_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT federation_received_conversation_like_tombstones_pkey PRIMARY KEY (peer_id, original_activity_uri, actor_uri, grant_activity_uri),
    CONSTRAINT federation_received_conversation_like_tombstones_peer_id_fkey FOREIGN KEY (peer_id) REFERENCES public.federation_peers(id) ON DELETE CASCADE
);


--
-- Name: TABLE federation_received_conversation_like_tombstones; Type: COMMENT; Schema: public; Owner: -
--

COMMENT ON TABLE public.federation_received_conversation_like_tombstones IS 'conversation-1 receiver (#1608, spec v1 §16.8): an Undo of a Like that arrived before the Like it names, for that peer, Like id, actor and grant; that Like, if it arrives later from that actor under that grant, is stored already undone.';


--
-- Name: federation_conversation_waits; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.federation_conversation_waits (
    inbox_id uuid NOT NULL,
    peer_id uuid NOT NULL,
    reason text NOT NULL,
    waiting_for text NOT NULL,
    grant_activity_uri text NOT NULL,
    not_before timestamp with time zone NOT NULL,
    expires_at timestamp with time zone NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT federation_conversation_waits_pkey PRIMARY KEY (inbox_id),
    CONSTRAINT federation_conversation_waits_inbox_id_fkey FOREIGN KEY (inbox_id) REFERENCES public.federation_inbox(id) ON DELETE CASCADE,
    CONSTRAINT federation_conversation_waits_peer_id_fkey FOREIGN KEY (peer_id) REFERENCES public.federation_peers(id) ON DELETE CASCADE,
    CONSTRAINT federation_conversation_waits_reason_check CHECK ((reason = ANY (ARRAY['awaiting_grant'::text, 'awaiting_post'::text, 'awaiting_parent'::text, 'awaiting_original'::text])))
);


--
-- Name: federation_conversation_waits_dependency_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX federation_conversation_waits_dependency_idx ON public.federation_conversation_waits USING btree (peer_id, waiting_for);


--
-- Name: federation_conversation_waits_grant_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX federation_conversation_waits_grant_idx ON public.federation_conversation_waits USING btree (peer_id, grant_activity_uri);


--
-- Name: TABLE federation_conversation_waits; Type: COMMENT; Schema: public; Owner: -
--

COMMENT ON TABLE public.federation_conversation_waits IS 'conversation-1 receiver (#1608, spec v1 §16.8): a stored, admitted conversation activity waiting for its exact in-profile dependency (awaiting_grant, awaiting_post, awaiting_parent), bounded by expires_at (24 hours from receipt). The inbox dispatcher skips its inbox row until not_before, without counting an attempt.';


--
-- Name: federation_inbound_grants_successor_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX federation_inbound_grants_successor_idx ON public.federation_inbound_grants USING btree (peer_id, supersedes_activity_uri) WHERE (supersedes_activity_uri IS NOT NULL);


--
-- Name: federation_received_comment_associations; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.federation_received_comment_associations (
    comment_id uuid NOT NULL,
    received_post_id uuid NOT NULL,
    grant_activity_uri text NOT NULL,
    content text NOT NULL,
    revision_published_seconds bigint,
    revision_published_nanos integer,
    revision_activity_uri text,
    deleted_at timestamp with time zone,
    deleted_activity_uri text,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT federation_received_comment_associations_pkey PRIMARY KEY (comment_id, received_post_id),
    CONSTRAINT federation_received_comment_associations_comment_id_fkey FOREIGN KEY (comment_id) REFERENCES public.federation_received_post_comments(id) ON DELETE CASCADE,
    CONSTRAINT federation_received_comment_associations_received_post_id_fkey FOREIGN KEY (received_post_id) REFERENCES public.federation_received_posts(id) ON DELETE CASCADE,
    CONSTRAINT federation_received_comment_associations_deleted_check CHECK (((deleted_at IS NULL) = (deleted_activity_uri IS NULL)))
);


--
-- Name: federation_received_comment_assoc_post_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX federation_received_comment_assoc_post_idx ON public.federation_received_comment_associations USING btree (received_post_id, grant_activity_uri);


--
-- Name: TABLE federation_received_comment_associations; Type: COMMENT; Schema: public; Owner: -
--

COMMENT ON TABLE public.federation_received_comment_associations IS 'conversation-1 receiver (#1608, spec v1 §16.8): a received comment associated with the received post (one grant''s record) it was applied under, with what that grant shows: the latest edit admitted under it and its retraction.';


--
-- Name: federation_received_conversation_notifications; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.federation_received_conversation_notifications (
    comment_id uuid NOT NULL,
    user_ref bigint NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT federation_received_conversation_notifications_pkey PRIMARY KEY (comment_id, user_ref),
    CONSTRAINT federation_received_conversation_notifications_comment_id_fkey FOREIGN KEY (comment_id) REFERENCES public.federation_received_post_comments(id) ON DELETE CASCADE,
    CONSTRAINT federation_received_conversation_notifications_user_ref_fkey FOREIGN KEY (user_ref) REFERENCES public."user"(ref) ON DELETE CASCADE
);


--
-- Name: federation_received_conversation_notifications_user_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX federation_received_conversation_notifications_user_idx ON public.federation_received_conversation_notifications USING btree (user_ref);


--
-- Name: TABLE federation_received_conversation_notifications; Type: COMMENT; Schema: public; Owner: -
--

COMMENT ON TABLE public.federation_received_conversation_notifications IS 'conversation-1 receiver (#1608, ADR 0108): a local user was considered for the in-app notice of one received conversation comment, recorded with the association that applied it (also when muted), so the notice is written at most once per logical comment and user. Identities only: no text, title, actor, origin or grant.';


--
-- Name: federation_received_conversation_like_associations; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.federation_received_conversation_like_associations (
    like_id uuid NOT NULL,
    received_post_id uuid NOT NULL,
    grant_activity_uri text NOT NULL,
    undone_at timestamp with time zone,
    undo_activity_uri text,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT federation_received_conversation_like_associations_pkey PRIMARY KEY (like_id, received_post_id),
    CONSTRAINT federation_received_conversation_like_associations_like_id_fkey FOREIGN KEY (like_id) REFERENCES public.federation_received_conversation_likes(id) ON DELETE CASCADE,
    CONSTRAINT federation_received_conv_like_assoc_post_id_fkey FOREIGN KEY (received_post_id) REFERENCES public.federation_received_posts(id) ON DELETE CASCADE,
    CONSTRAINT federation_received_conversation_like_associations_undone_check CHECK (((undone_at IS NULL) = (undo_activity_uri IS NULL)))
);


--
-- Name: federation_received_conv_like_assoc_post_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX federation_received_conv_like_assoc_post_idx ON public.federation_received_conversation_like_associations USING btree (received_post_id, grant_activity_uri);


--
-- Name: TABLE federation_received_conversation_like_associations; Type: COMMENT; Schema: public; Owner: -
--

COMMENT ON TABLE public.federation_received_conversation_like_associations IS 'conversation-1 receiver (#1608, spec v1 §16.8): a received conversation Like associated with the received post (one grant''s record) it was applied under, and that grant''s Undo.';


--
-- Name: federation_received_asset_metadata; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.federation_received_asset_metadata (
    revision_id uuid NOT NULL,
    profile_token text NOT NULL,
    snapshot jsonb NOT NULL,
    published_seconds bigint NOT NULL,
    published_nanos integer NOT NULL,
    published_text text NOT NULL,
    origin_signer_key_id text NOT NULL,
    origin_signature_algorithm text NOT NULL,
    origin_signature_value text NOT NULL,
    recipient_signer_key_id text NOT NULL,
    received_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT federation_received_asset_metadata_nanos_check CHECK (((published_nanos >= 0) AND (published_nanos <= 999999999))),
    CONSTRAINT federation_received_asset_metadata_profile_check CHECK ((profile_token = 'asset-metadata-1'::text)),
    CONSTRAINT federation_received_asset_metadata_signers_check CHECK (((origin_signer_key_id <> ''::text) AND (origin_signature_algorithm <> ''::text) AND (origin_signature_value <> ''::text) AND (recipient_signer_key_id <> ''::text))),
    CONSTRAINT federation_received_asset_metadata_snapshot_check CHECK (((jsonb_typeof(snapshot) = 'object'::text) AND (snapshot ?& ARRAY['title'::text, 'description'::text, 'rights'::text, 'requiredStatement'::text]) AND ((snapshot - ARRAY['title'::text, 'description'::text, 'rights'::text, 'requiredStatement'::text]) = '{}'::jsonb) AND (jsonb_typeof((snapshot -> 'title'::text)) = ANY (ARRAY['string'::text, 'null'::text])) AND (jsonb_typeof((snapshot -> 'description'::text)) = ANY (ARRAY['string'::text, 'null'::text])) AND (jsonb_typeof((snapshot -> 'rights'::text)) = ANY (ARRAY['string'::text, 'null'::text])) AND (jsonb_typeof((snapshot -> 'requiredStatement'::text)) = ANY (ARRAY['object'::text, 'null'::text]))))
);


--
-- Name: TABLE federation_received_asset_metadata; Type: COMMENT; Schema: public; Owner: -
--

COMMENT ON TABLE public.federation_received_asset_metadata IS 'The complete descriptive snapshot of an asset-metadata-1 Update as this instance received it (#1577, spec v1 §18.4): one immutable row per accepted aa:metadata member, linked to its revision, with the signed published to the nanosecond, the first accepted origin signature as declared, and this instance''s recipient identity. Which snapshot is current is derived when read; nothing that decides access reads it.';


--
-- Name: federation_received_asset_provenance; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.federation_received_asset_provenance (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    peer_id uuid NOT NULL,
    activity_uri text NOT NULL,
    actor_uri text NOT NULL,
    published timestamp with time zone NOT NULL,
    published_seconds bigint NOT NULL,
    published_nanos integer NOT NULL,
    origin_asset_uri text NOT NULL,
    received_asset_id uuid NOT NULL,
    version_uri text,
    content_hash text,
    file_position integer,
    event_id text NOT NULL,
    event_type text NOT NULL,
    event_date_time timestamp with time zone NOT NULL,
    outcome text NOT NULL,
    event jsonb NOT NULL,
    grant_id uuid NOT NULL,
    received_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT federation_received_asset_provenance_pkey PRIMARY KEY (id),
    CONSTRAINT federation_received_asset_provenance_activity_key UNIQUE (peer_id, activity_uri),
    CONSTRAINT federation_received_asset_provenance_event_key UNIQUE (peer_id, event_id),
    CONSTRAINT federation_received_asset_provenance_peer_id_fkey FOREIGN KEY (peer_id) REFERENCES public.federation_peers(id) ON DELETE CASCADE,
    CONSTRAINT federation_received_asset_provenance_received_asset_id_fkey FOREIGN KEY (received_asset_id) REFERENCES public.federation_received_assets(id) ON DELETE CASCADE,
    CONSTRAINT federation_received_asset_provenance_file_fkey FOREIGN KEY (received_asset_id, file_position) REFERENCES public.federation_received_asset_files(received_asset_id, "position") ON DELETE CASCADE,
    CONSTRAINT federation_received_asset_provenance_event_type_check CHECK ((event_type = ANY (ARRAY['ingestion'::text, 'fixity-check'::text, 'format-identification'::text, 'virus-check'::text, 'migration'::text, 'replication'::text, 'transfer'::text, 'deaccession'::text]))),
    CONSTRAINT federation_received_asset_provenance_outcome_check CHECK ((outcome = ANY (ARRAY['success'::text, 'failure'::text, 'warning'::text]))),
    CONSTRAINT federation_received_asset_provenance_content_check CHECK ((((file_position IS NULL) OR (content_hash IS NOT NULL)) AND ((content_hash IS NULL) OR (content_hash ~ '^[0-9a-f]{64}$'::text)))),
    CONSTRAINT federation_received_asset_provenance_nanos_check CHECK (((published_nanos >= 0) AND (published_nanos <= 999999999))),
    CONSTRAINT federation_received_asset_provenance_event_check CHECK ((jsonb_typeof(event) = 'object'::text))
);


--
-- Name: federation_received_asset_provenance_record_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX federation_received_asset_provenance_record_idx ON public.federation_received_asset_provenance USING btree (received_asset_id);


--
-- Name: TABLE federation_received_asset_provenance; Type: COMMENT; Schema: public; Owner: -
--

COMMENT ON TABLE public.federation_received_asset_provenance IS 'archival-1 receiver (#1577, spec v1 §17.4, ADR 0101): a preservation event a peer sent about an asset received from it, kept as that peer''s claim, associated with the exact received record and actor (and its bytes, with the file when unique), never copied into this instance''s own fixity results, ledger or history, and granting no read. Immutable; one per (peer, activity) and per (peer, event id).';


--
-- Name: federation_received_asset_revisions; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.federation_received_asset_revisions (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    peer_id uuid NOT NULL,
    origin_asset_uri text NOT NULL,
    activity_uri text NOT NULL,
    activity_type text NOT NULL,
    actor_uri text NOT NULL,
    published timestamp with time zone NOT NULL,
    version_uri text NOT NULL,
    file_set_sha256 text NOT NULL,
    mature boolean NOT NULL,
    ai_provenance text,
    record jsonb NOT NULL,
    received_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT federation_received_asset_revisions_ai_check CHECK (((ai_provenance IS NULL) OR (ai_provenance = ANY (ARRAY['none'::text, 'assisted'::text, 'generated'::text])))),
    CONSTRAINT federation_received_asset_revisions_digest_check CHECK ((file_set_sha256 ~ '^[0-9a-f]{64}$'::text)),
    CONSTRAINT federation_received_asset_revisions_type_check CHECK ((activity_type = ANY (ARRAY['aa:AssetVersion'::text, 'Create'::text, 'Update'::text])))
);


--
-- Name: TABLE federation_received_asset_revisions; Type: COMMENT; Schema: public; Owner: -
--

COMMENT ON TABLE public.federation_received_asset_revisions IS 'An origin''s mature and aiProvenance flags of an asset as this instance received them (#1575, spec v1 §17.2.8): one immutable row per accepted aa:AssetVersion, Create of an asset (#1574, §17.1) or flag Update, ordered by the activity''s signed published, then its URI. activity_type is the type the activity was signed as. The flags shown are the greatest row''s. Read by nothing that decides access.';


--
-- Name: federation_received_asset_files_hash_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX federation_received_asset_files_hash_idx
    ON public.federation_received_asset_files USING btree (object_hash);


--
-- Name: federation_received_asset_revisions_order_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX federation_received_asset_revisions_order_idx ON public.federation_received_asset_revisions USING btree (peer_id, origin_asset_uri, published DESC, activity_uri DESC);


--
-- Name: TABLE federation_received_asset_files; Type: COMMENT; Schema: public; Owner: -
--

COMMENT ON TABLE public.federation_received_asset_files IS 'The file set of a received asset record (#1574, spec v1 §17.2.2). Originals are fetched and verified (state verified only on a complete record); preservation and access entries are declared claims (not_transferred, #1597). declared_* are untrusted sender claims, never a path.';


--
-- Name: federation_asset_annotation_changes; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.federation_asset_annotation_changes (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    peer_id uuid NOT NULL,
    actor_uri text NOT NULL,
    create_activity_uri text NOT NULL,
    activity_uri text NOT NULL,
    revision bigint NOT NULL,
    operation text NOT NULL,
    asset_id uuid NOT NULL,
    canvas_uri text NOT NULL,
    asset_file_hash text NOT NULL,
    asset_version_id uuid NOT NULL,
    published timestamp with time zone NOT NULL,
    published_seconds bigint NOT NULL,
    published_nanos integer NOT NULL,
    motivation text,
    body_value text,
    body_language text,
    selector_value text,
    region_x integer,
    region_y integer,
    region_w integer,
    region_h integer,
    annotation jsonb,
    received_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT federation_asset_annotation_changes_pkey PRIMARY KEY (id),
    CONSTRAINT federation_asset_annotation_changes_activity_key UNIQUE (peer_id, activity_uri),
    CONSTRAINT federation_asset_annotation_changes_revision_key UNIQUE (peer_id, actor_uri, create_activity_uri, asset_version_id, revision),
    CONSTRAINT federation_asset_annotation_changes_peer_id_fkey FOREIGN KEY (peer_id) REFERENCES public.federation_peers(id) ON DELETE CASCADE,
    CONSTRAINT federation_asset_annotation_changes_asset_id_fkey FOREIGN KEY (asset_id) REFERENCES public.assets(id) ON DELETE CASCADE,
    CONSTRAINT federation_asset_annotation_changes_revision_check CHECK (((revision >= 2) AND (revision <= '9007199254740991'::bigint))),
    CONSTRAINT federation_asset_annotation_changes_operation_check CHECK ((operation = ANY (ARRAY['revise'::text, 'withdraw'::text]))),
    CONSTRAINT federation_asset_annotation_changes_create_check CHECK (((create_activity_uri <> activity_uri) AND (create_activity_uri ~ '^https://'::text))),
    CONSTRAINT federation_asset_annotation_changes_file_hash_check CHECK ((asset_file_hash ~ '^[0-9a-f]{64}$'::text)),
    CONSTRAINT federation_asset_annotation_changes_nanos_check CHECK (((published_nanos >= 0) AND (published_nanos < 1000000000))),
    CONSTRAINT federation_asset_annotation_changes_body_check CHECK (COALESCE(
        CASE operation
            WHEN 'withdraw'::text THEN ((motivation IS NULL) AND (body_value IS NULL) AND (body_language IS NULL) AND (selector_value IS NULL) AND (region_x IS NULL) AND (region_y IS NULL) AND (region_w IS NULL) AND (region_h IS NULL) AND (annotation IS NULL))
            ELSE ((motivation = ANY (ARRAY['commenting'::text, 'highlighting'::text, 'describing'::text, 'tagging'::text])) AND (body_value <> ''::text) AND (octet_length(body_value) <= 4096) AND (jsonb_typeof(annotation) = 'object'::text)
                AND (((selector_value IS NULL) AND (region_x IS NULL) AND (region_y IS NULL) AND (region_w IS NULL) AND (region_h IS NULL)) OR ((selector_value IS NOT NULL) AND (selector_value ~ '^xywh='::text) AND (region_x >= 0) AND (region_y >= 0) AND (region_w > 0) AND (region_h > 0))))
        END, false))
);


--
-- Name: TABLE federation_asset_annotation_changes; Type: COMMENT; Schema: public; Owner: -
--

COMMENT ON TABLE public.federation_asset_annotation_changes IS 'archival-1 (#1578, spec v1 §17.5 aa:annotationChange): the append-only lifecycle ledger of received canvas annotations. One row per accepted revision or withdrawal (or a withdrawal received before its create), named by the bound peer, the verified original author and the create activity id, with the asset, canvas and media binding of that create, the signed published time and, for a revision, the whole new annotation as checked. The create stays immutable; a view shows the latest accepted revision, or nothing once withdrawn.';


--
-- Name: federation_asset_annotations; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.federation_asset_annotations (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    peer_id uuid NOT NULL,
    actor_uri text NOT NULL,
    activity_uri text NOT NULL,
    asset_id uuid NOT NULL,
    canvas_uri text NOT NULL,
    asset_file_hash text NOT NULL,
    asset_version_id uuid,
    published timestamp with time zone NOT NULL,
    published_seconds bigint NOT NULL,
    published_nanos integer NOT NULL,
    motivation text NOT NULL,
    body_value text NOT NULL,
    body_language text,
    selector_value text,
    region_x integer,
    region_y integer,
    region_w integer,
    region_h integer,
    annotation jsonb NOT NULL,
    received_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT federation_asset_annotations_pkey PRIMARY KEY (id),
    CONSTRAINT federation_asset_annotations_activity_key UNIQUE (peer_id, activity_uri),
    CONSTRAINT federation_asset_annotations_peer_id_fkey FOREIGN KEY (peer_id) REFERENCES public.federation_peers(id) ON DELETE CASCADE,
    CONSTRAINT federation_asset_annotations_asset_id_fkey FOREIGN KEY (asset_id) REFERENCES public.assets(id) ON DELETE CASCADE,
    CONSTRAINT federation_asset_annotations_motivation_check CHECK ((motivation = ANY (ARRAY['commenting'::text, 'highlighting'::text, 'describing'::text, 'tagging'::text]))),
    CONSTRAINT federation_asset_annotations_body_check CHECK (((body_value <> ''::text) AND (octet_length(body_value) <= 4096))),
    CONSTRAINT federation_asset_annotations_nanos_check CHECK (((published_nanos >= 0) AND (published_nanos < 1000000000))),
    CONSTRAINT federation_asset_annotations_region_check CHECK (COALESCE((((selector_value IS NULL) AND (region_x IS NULL) AND (region_y IS NULL) AND (region_w IS NULL) AND (region_h IS NULL)) OR ((selector_value IS NOT NULL) AND (region_x IS NOT NULL) AND (region_y IS NOT NULL) AND (region_w IS NOT NULL) AND (region_h IS NOT NULL) AND (selector_value ~ '^xywh='::text) AND (region_x >= 0) AND (region_y >= 0) AND (region_w > 0) AND (region_h > 0))), false)),
    CONSTRAINT federation_asset_annotations_file_hash_check CHECK ((asset_file_hash ~ '^[0-9a-f]{64}$'::text)),
    CONSTRAINT federation_asset_annotations_annotation_check CHECK ((jsonb_typeof(annotation) = 'object'::text))
);


--
-- Name: TABLE federation_asset_annotations; Type: COMMENT; Schema: public; Owner: -
--

COMMENT ON TABLE public.federation_asset_annotations IS 'archival-1 (#1578, spec v1 §17.5): one immutable row per accepted aa:Annotation, a peer grantee''s W3C Web Annotation on the canonical IIIF canvas of a local asset: the bound peer, actor and envelope id, the asset and canvas, a non-public snapshot of the backing file hash and version annotated, the signed published time, the motivation and plain text body, the checked xywh region (or none for the whole canvas) and the member as received. Apart from local whiteboards, text annotations and comments; not shown or sent.';


--
-- Name: federation_asset_announcement_claims; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.federation_asset_announcement_claims (
    activity_id uuid NOT NULL,
    peer_id uuid NOT NULL,
    asset_id uuid NOT NULL,
    version_number bigint NOT NULL,
    files jsonb NOT NULL,
    recorded_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT federation_asset_announcement_claims_pkey PRIMARY KEY (activity_id, peer_id),
    CONSTRAINT federation_asset_announcement_claims_activity_id_fkey FOREIGN KEY (activity_id) REFERENCES public.activities(id) ON DELETE CASCADE,
    CONSTRAINT federation_asset_announcement_claims_peer_id_fkey FOREIGN KEY (peer_id) REFERENCES public.federation_peers(id) ON DELETE CASCADE,
    CONSTRAINT federation_asset_announcement_claims_version_check CHECK (version_number >= 1),
    CONSTRAINT federation_asset_announcement_claims_files_check CHECK (jsonb_typeof(files) = 'array'::text AND jsonb_array_length(files) >= 1 AND jsonb_array_length(files) <= 256)
);


--
-- Name: TABLE federation_asset_announcement_claims; Type: COMMENT; Schema: public; Owner: -
--

COMMENT ON TABLE public.federation_asset_announcement_claims IS 'What each aa:AssetVersion delivery told its peer (#1575): the version number and the sealed files (wire role and sha256) of the aa:asset member, written by the sender as it builds the member, under a share lock of the live asset row, before the request. An asset''s withdrawal names the highest of these whose announcement was delivered. No foreign key to the asset: kept after a purge, removed with the activity or the peer.';


--
-- Name: federation_asset_annotations_asset_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX federation_asset_annotations_asset_idx ON public.federation_asset_annotations USING btree (asset_id, received_at);


--
-- Name: federation_asset_announcement_claims_asset_peer_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX federation_asset_announcement_claims_asset_peer_idx ON public.federation_asset_announcement_claims USING btree (asset_id, peer_id);


--
-- Name: federation_received_tombstones; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.federation_received_tombstones (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    peer_id uuid NOT NULL,
    origin_asset_uri text NOT NULL,
    activity_uri text NOT NULL,
    actor_uri text NOT NULL,
    tombstone jsonb NOT NULL,
    deleted text NOT NULL,
    reason text,
    last_version text NOT NULL,
    received_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT federation_received_tombstones_pkey PRIMARY KEY (id),
    CONSTRAINT federation_received_tombstones_peer_id_fkey FOREIGN KEY (peer_id) REFERENCES public.federation_peers(id) ON DELETE CASCADE,
    CONSTRAINT federation_received_tombstones_asset_key UNIQUE (peer_id, origin_asset_uri),
    CONSTRAINT federation_received_tombstones_reason_check CHECK (reason IS NULL OR octet_length(reason) <= 4096)
);


--
-- Name: TABLE federation_received_tombstones; Type: COMMENT; Schema: public; Owner: -
--

COMMENT ON TABLE public.federation_received_tombstones IS 'The aa:tombstone an origin sent for an asset (#1575, spec v1 §17.3), kept once per (peer, asset), also before any announcement of it. Its presence withdraws every record of that asset from that peer and refuses later announcements.';


--
-- Name: federation_transfer_events; Type: TABLE; Schema: public; Owner: -
-- (migration 00089, #1574 slice 2: the durable transfer and fixity event
-- ledger; no foreign keys, by design)
--

CREATE TABLE public.federation_transfer_events (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    occurred_at timestamp with time zone DEFAULT now() NOT NULL,
    -- Snapshots: no foreign keys, by design.
    peer_id uuid NOT NULL,
    peer_instance_url text NOT NULL,
    peer_display_name text,
    received_asset_id uuid NOT NULL,
    activity_uri text NOT NULL,
    origin_asset_uri text NOT NULL,
    version_uri text NOT NULL,
    version_number bigint NOT NULL,
    sensitivity text NOT NULL,
    -- The file, for transfer and fixity-check events.
    file_position integer,
    file_role text,
    object_hash text,
    declared_media_type text,
    -- What happened.
    event_type text NOT NULL,
    outcome text NOT NULL,
    reason text,
    expected_sha256 text,
    expected_size_bytes bigint,
    observed_basis text,
    observed_sha256 text,
    observed_size_bytes bigint,
    observed_truncated boolean DEFAULT false NOT NULL,
    mismatch_algorithm text,
    mismatch_expected text,
    mismatch_observed text,
    attempt integer NOT NULL,
    agent_name text NOT NULL,
    agent_version text,
    record_state_after text NOT NULL,
    detail text,
    CONSTRAINT federation_transfer_events_pkey PRIMARY KEY (id),
    CONSTRAINT federation_transfer_events_event_type_check CHECK (event_type = ANY (ARRAY['transfer'::text, 'fixity-check'::text, 'ingestion'::text, 'deaccession'::text])),
    CONSTRAINT federation_transfer_events_outcome_check CHECK (outcome = ANY (ARRAY['success'::text, 'failure'::text, 'warning'::text])),
    CONSTRAINT federation_transfer_events_state_check CHECK (CASE event_type
        WHEN 'deaccession' THEN outcome = 'success'::text AND record_state_after = 'withdrawn'::text
        ELSE record_state_after = CASE outcome
            WHEN 'success' THEN 'complete'::text WHEN 'failure' THEN 'rejected'::text ELSE 'pending'::text END
    END),
    -- The same closed reason set as the record (00086, plus archival_invalid
    -- added to both below).
    CONSTRAINT federation_transfer_events_reason_check CHECK ((outcome = 'success'::text) = (reason IS NULL) AND (reason IS NULL OR reason = ANY (ARRAY[
        'no_inbound_grant'::text, 'fixity_mismatch'::text, 'length_mismatch'::text, 'origin_refused'::text,
        'revoked_during_fetch'::text, 'too_large'::text, 'sensitivity_refused'::text, 'version_conflict'::text,
        'version_unsupported'::text, 'redirect_refused'::text, 'class_not_available'::text, 'foreign_origin'::text,
        'foreign_signer'::text, 'invalid_request'::text, 'http_status'::text, 'timeout'::text,
        'transport_error'::text, 'lease_lost'::text, 'storage_error'::text, 'peer_unavailable'::text,
        'profile_not_negotiated'::text, 'archival_invalid'::text, 'awaiting_grant'::text, 'withdrawn'::text,
        'awaiting_predecessor'::text, 'predecessor_missing'::text, 'version_stale'::text]))),
    -- A file is named whole or not at all; transfer and fixity-check events
    -- always name one, and its expected digest is its listed one.
    CONSTRAINT federation_transfer_events_file_check CHECK (
        (file_position IS NULL AND file_role IS NULL AND object_hash IS NULL AND declared_media_type IS NULL
         AND expected_sha256 IS NULL AND expected_size_bytes IS NULL AND event_type = ANY (ARRAY['ingestion'::text, 'deaccession'::text]))
        OR (file_position IS NOT NULL AND file_role IS NOT NULL AND object_hash IS NOT NULL
            AND declared_media_type IS NOT NULL AND expected_sha256 IS NOT NULL AND expected_size_bytes IS NOT NULL
            AND expected_sha256 = object_hash AND file_position >= 0 AND file_position < 256
            AND file_role = ANY (ARRAY['original'::text, 'preservation'::text, 'access'::text])
            AND event_type <> ALL (ARRAY['ingestion'::text, 'deaccession'::text]))),
    -- An observation needs a file and says where it came from.
    CONSTRAINT federation_transfer_events_observed_check CHECK (COALESCE(
        (observed_basis IS NULL AND observed_sha256 IS NULL AND observed_size_bytes IS NULL
         AND NOT observed_truncated AND mismatch_algorithm IS NULL)
        OR (object_hash IS NOT NULL AND observed_basis = ANY (ARRAY['received_bytes'::text, 'stored_bytes'::text,
            'response_header'::text, 'unavailable'::text])), false)),
    CONSTRAINT federation_transfer_events_basis_check CHECK (CASE observed_basis
        WHEN 'unavailable' THEN observed_sha256 IS NULL AND observed_size_bytes IS NULL AND NOT observed_truncated
        WHEN 'response_header' THEN observed_sha256 IS NULL AND observed_size_bytes IS NOT NULL AND NOT observed_truncated
        WHEN 'received_bytes' THEN observed_size_bytes IS NOT NULL
        WHEN 'stored_bytes' THEN observed_size_bytes IS NOT NULL
        ELSE true END),
    -- Read only to one byte past the listed size: a lower bound, no digest.
    CONSTRAINT federation_transfer_events_truncated_check CHECK (COALESCE(NOT observed_truncated
        OR (observed_size_bytes = expected_size_bytes + 1 AND observed_sha256 IS NULL), false)),
    -- A mismatch on an additional listed checksum (sha256 is observed_sha256).
    CONSTRAINT federation_transfer_events_mismatch_check CHECK (COALESCE(
        (mismatch_algorithm IS NULL AND mismatch_expected IS NULL AND mismatch_observed IS NULL)
        OR (mismatch_algorithm = ANY (ARRAY['sha512'::text, 'md5'::text])
            AND mismatch_expected ~ '^[0-9a-f]{32,128}$'::text AND mismatch_observed ~ '^[0-9a-f]{32,128}$'::text
            AND mismatch_expected <> mismatch_observed AND reason = 'fixity_mismatch'::text), false)),
    -- Each outcome and reason is bound to the evidence it claims. Every
    -- evidence rule is COALESCEd to false: a CHECK that evaluates to NULL
    -- passes, so a missing value must never read as evidence.
    CONSTRAINT federation_transfer_events_evidence_check CHECK (COALESCE(CASE
        -- A fixity check is a success or a size/checksum mismatch, nothing else.
        WHEN event_type = 'fixity-check'::text AND outcome = 'success'::text THEN
            observed_basis = ANY (ARRAY['received_bytes'::text, 'stored_bytes'::text])
            AND observed_sha256 = expected_sha256 AND observed_size_bytes = expected_size_bytes
            AND NOT observed_truncated AND mismatch_algorithm IS NULL
        WHEN event_type = 'fixity-check'::text THEN reason = ANY (ARRAY['fixity_mismatch'::text, 'length_mismatch'::text])
            AND observed_basis IS NOT NULL
        WHEN reason = ANY (ARRAY['fixity_mismatch'::text, 'length_mismatch'::text]) THEN false
        ELSE observed_basis IS NULL END, false)),
    CONSTRAINT federation_transfer_events_fixity_check CHECK (reason IS DISTINCT FROM 'fixity_mismatch'::text
        OR COALESCE(observed_basis = 'unavailable'::text
        OR (observed_basis = ANY (ARRAY['received_bytes'::text, 'stored_bytes'::text])
            AND (observed_size_bytes <> expected_size_bytes
                 OR (observed_sha256 IS NOT NULL AND observed_sha256 <> expected_sha256)
                 OR mismatch_algorithm IS NOT NULL)), false)),
    CONSTRAINT federation_transfer_events_length_check CHECK (reason IS DISTINCT FROM 'length_mismatch'::text
        OR COALESCE(observed_basis = 'unavailable'::text
        OR (observed_size_bytes IS NOT NULL AND observed_size_bytes <> expected_size_bytes), false)),
    CONSTRAINT federation_transfer_events_hash_check CHECK ((object_hash IS NULL OR object_hash ~ '^[0-9a-f]{64}$'::text)
        AND (observed_sha256 IS NULL OR observed_sha256 ~ '^[0-9a-f]{64}$'::text)),
    CONSTRAINT federation_transfer_events_size_check CHECK ((expected_size_bytes IS NULL OR (expected_size_bytes >= 0 AND expected_size_bytes <= 9007199254740991))
        AND (observed_size_bytes IS NULL OR (observed_size_bytes >= 0 AND observed_size_bytes <= 9007199254740992))),
    CONSTRAINT federation_transfer_events_attempt_check CHECK (attempt >= 0),
    CONSTRAINT federation_transfer_events_version_number_check CHECK (version_number >= 1 AND version_number <= 9007199254740991),
    CONSTRAINT federation_transfer_events_sensitivity_check CHECK (sensitivity = ANY (ARRAY['public'::text, 'team'::text, 'restricted'::text, 'embargo'::text])),
    CONSTRAINT federation_transfer_events_agent_check CHECK (octet_length(agent_name) >= 1 AND octet_length(agent_name) <= 128
        AND (agent_version IS NULL OR (octet_length(agent_version) >= 1 AND octet_length(agent_version) <= 128))),
    CONSTRAINT federation_transfer_events_detail_check CHECK (detail IS NULL OR octet_length(detail) <= 2000)
);

COMMENT ON TABLE public.federation_transfer_events IS 'The receiver''s durable ledger of transfer and fixity events (#1574): snapshots with no foreign key, immutable, deleted only past the retention period (aa.federation_event_retention, default 365 days, at least 30).';
COMMENT ON COLUMN public.federation_transfer_events.observed_basis IS 'Where the observation came from: received_bytes, stored_bytes, response_header (Content-Length, no byte read) or unavailable.';
COMMENT ON COLUMN public.federation_transfer_events.observed_truncated IS 'The body was read only to one byte past its listed size: observed_size_bytes is a lower bound and there is no digest.';

CREATE INDEX federation_transfer_events_occurred_idx ON public.federation_transfer_events USING btree (occurred_at DESC, id DESC);
CREATE INDEX federation_transfer_events_peer_idx ON public.federation_transfer_events USING btree (peer_id, occurred_at DESC);
CREATE INDEX federation_transfer_events_record_idx ON public.federation_transfer_events USING btree (received_asset_id, occurred_at DESC);

-- The retention period in force: the transaction's
-- aa.federation_event_retention, default 365 days, never under 30 days.
CREATE FUNCTION public.federation_transfer_event_retention() RETURNS interval
    LANGUAGE sql STABLE
    AS $$
    SELECT GREATEST(
        COALESCE(NULLIF(current_setting('aa.federation_event_retention', true), '')::interval, interval '365 days'),
        interval '30 days')
$$;

CREATE FUNCTION public.federation_transfer_events_guard() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF TG_OP = 'UPDATE' THEN
        RAISE EXCEPTION 'federation transfer event %: events are immutable (#1574)', OLD.id
            USING ERRCODE = 'integrity_constraint_violation';
    END IF;
    IF OLD.occurred_at >= now() - public.federation_transfer_event_retention() THEN
        RAISE EXCEPTION 'federation transfer event %: kept until it is older than the retention period (%)',
            OLD.id, public.federation_transfer_event_retention()
            USING ERRCODE = 'integrity_constraint_violation';
    END IF;
    RETURN OLD;
END;
$$;

CREATE TRIGGER federation_transfer_events_guard_trg
    BEFORE UPDATE OR DELETE ON public.federation_transfer_events
    FOR EACH ROW EXECUTE FUNCTION public.federation_transfer_events_guard();


--
-- Name: federation_remote_actors; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.federation_remote_actors (
    actor_uri text NOT NULL,
    peer_id uuid NOT NULL,
    display_name text DEFAULT ''::text NOT NULL,
    avatar_url text DEFAULT ''::text NOT NULL,
    first_seen_at timestamp with time zone DEFAULT now() NOT NULL,
    last_seen_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    encryption_public_key bytea,
    encryption_public_key_version integer,
    encryption_public_key_updated_at timestamp with time zone,
    signing_public_key bytea,
    signing_key_id text,
    signing_key_pinned_at timestamp with time zone,
    key_lifetime bigint NOT NULL,
    CONSTRAINT federation_remote_actors_encryption_key_atomic CHECK ((((encryption_public_key IS NULL) AND (encryption_public_key_version IS NULL) AND (encryption_public_key_updated_at IS NULL)) OR ((encryption_public_key IS NOT NULL) AND (octet_length(encryption_public_key) = 32) AND (encryption_public_key_version IS NOT NULL) AND (encryption_public_key_version >= 1) AND (encryption_public_key_updated_at IS NOT NULL)))),
    CONSTRAINT federation_remote_actors_key_lifetime_check CHECK ((key_lifetime >= 1)),
    CONSTRAINT federation_remote_actors_signing_key_atomic CHECK ((((signing_public_key IS NULL) AND (signing_key_id IS NULL) AND (signing_key_pinned_at IS NULL)) OR ((signing_public_key IS NOT NULL) AND (octet_length(signing_public_key) = 32) AND (signing_key_id IS NOT NULL) AND (signing_key_pinned_at IS NOT NULL))))
);


--
-- Name: TABLE federation_remote_actors; Type: COMMENT; Schema: public; Owner: -
--

COMMENT ON TABLE public.federation_remote_actors IS 'Display cache for remote actors surfaced in UI. The inbound dispatch handler upserts on every activity from a remote actor; display fields refresh naturally on each interaction. Keyed on actor_uri (globally unique per spec §8.3).';


--
-- Name: COLUMN federation_remote_actors.encryption_public_key; Type: COMMENT; Schema: public; Owner: -
--

COMMENT ON COLUMN public.federation_remote_actors.encryption_public_key IS 'X25519 public key advertised by the remote actor in their envelope''s aa:encryptionPublicKey block. NULL when the peer is on a pre-1.22.I-c build. 32 bytes when populated.';


--
-- Name: COLUMN federation_remote_actors.encryption_public_key_version; Type: COMMENT; Schema: public; Owner: -
--

COMMENT ON COLUMN public.federation_remote_actors.encryption_public_key_version IS 'Per-actor version number, monotonic. Bumped by the remote side on key rotation (1.22.I-h on their end); we just observe the value + persist alongside the key bytes.';


--
-- Name: COLUMN federation_remote_actors.encryption_public_key_updated_at; Type: COMMENT; Schema: public; Owner: -
--

COMMENT ON COLUMN public.federation_remote_actors.encryption_public_key_updated_at IS 'When we last observed a key for this actor. Updated on every inbound envelope carrying the block (even when the value did not change) so an operator can see how stale our knowledge is.';

--
-- Name: COLUMN federation_remote_actors.signing_public_key; Type: COMMENT; Schema: public; Owner: -
--

COMMENT ON COLUMN public.federation_remote_actors.signing_public_key IS 'Pinned raw 32-byte Ed25519 public key of the remote actor (#1526), from its actor document. Envelopes from this actor must verify against it. Never replaced automatically.';


--
-- Name: COLUMN federation_remote_actors.signing_key_id; Type: COMMENT; Schema: public; Owner: -
--

COMMENT ON COLUMN public.federation_remote_actors.signing_key_id IS 'Key id the actor document published with the pinned key: <actor_uri>#main-key.';


--
-- Name: COLUMN federation_remote_actors.signing_key_pinned_at; Type: COMMENT; Schema: public; Owner: -
--

COMMENT ON COLUMN public.federation_remote_actors.signing_key_pinned_at IS 'When the signing key was first fetched and pinned.';


--
-- Name: COLUMN federation_remote_actors.key_lifetime; Type: COMMENT; Schema: public; Owner: -
--

COMMENT ON COLUMN public.federation_remote_actors.key_lifetime IS 'Lifetime of this actor row (#1581, ADR 0105, proposed): a new value from federation_remote_actor_key_lifetime_seq on every insert and on every change of peer_id or signing_public_key, kept on any other update. Never reused while the sequence is not reset.';


--
-- Name: federation_remote_actor_key_lifetime_seq; Type: SEQUENCE; Schema: public; Owner: -
--

CREATE SEQUENCE public.federation_remote_actor_key_lifetime_seq
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1;


--
-- Name: federation_remote_actor_key_lifetime_seq; Type: SEQUENCE OWNED BY; Schema: public; Owner: -
--

ALTER SEQUENCE public.federation_remote_actor_key_lifetime_seq OWNED BY public.federation_remote_actors.key_lifetime;


--
-- Name: federation_remote_comment_edits; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.federation_remote_comment_edits (
    comment_id uuid NOT NULL,
    update_activity_uri text NOT NULL,
    published timestamp with time zone NOT NULL,
    applied_at timestamp with time zone DEFAULT now() NOT NULL
);


--
-- Name: TABLE federation_remote_comment_edits; Type: COMMENT; Schema: public; Owner: -
--

COMMENT ON TABLE public.federation_remote_comment_edits IS 'The federated Update (#1572) a remote comment currently shows: its signed published time and id, the order key. An Update applies only when its (published, id) is greater. No row until the first edit, and never for a local comment.';


--
-- Name: federation_remote_comment_pending_edits; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.federation_remote_comment_pending_edits (
    peer_id uuid NOT NULL,
    actor_uri text NOT NULL,
    create_activity_uri text NOT NULL,
    update_activity_uri text NOT NULL,
    content text NOT NULL,
    published timestamp with time zone NOT NULL,
    received_at timestamp with time zone DEFAULT now() NOT NULL
);


--
-- Name: TABLE federation_remote_comment_pending_edits; Type: COMMENT; Schema: public; Owner: -
--

COMMENT ON TABLE public.federation_remote_comment_pending_edits IS 'The newest federated Update of a comment whose Create has not arrived (#1572), keyed by (peer, signed actor, Create id). The Create is stored with this content. A Delete of the comment discards it. Goes only with its peer.';


--
-- Name: federation_remote_comment_tombstones; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.federation_remote_comment_tombstones (
    peer_id uuid NOT NULL,
    actor_uri text NOT NULL,
    create_activity_uri text NOT NULL,
    delete_activity_uri text NOT NULL,
    received_at timestamp with time zone DEFAULT now() NOT NULL
);


--
-- Name: TABLE federation_remote_comment_tombstones; Type: COMMENT; Schema: public; Owner: -
--

COMMENT ON TABLE public.federation_remote_comment_tombstones IS 'A federated Delete of a comment whose Create this instance has not received (#1572), keyed by (peer, signed actor, Create activity id). A Create with exactly that identity is processed with no comment and no notification. Another actor or peer never matches. Goes only with its peer.';


--
-- Name: federation_remote_encryption_key_list_token_seq; Type: SEQUENCE; Schema: public; Owner: -
--

CREATE SEQUENCE public.federation_remote_encryption_key_list_token_seq
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1;


--
-- Name: SEQUENCE federation_remote_encryption_key_list_token_seq; Type: COMMENT; Schema: public; Owner: -
--

COMMENT ON SEQUENCE public.federation_remote_encryption_key_list_token_seq IS 'List token of an applied aa:encryptionPublicKeys list (#1581, ADR 0105): allocated explicitly with nextval, once per received and parsed list. Unique and strictly increasing in database allocation order across sessions (CACHE 1, NO CYCLE); order between lists comes only from this token. Gaps are harmless. Never reset while federation_remote_encryption_key_lists holds a row.';


--
-- Name: federation_remote_encryption_key_lists; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.federation_remote_encryption_key_lists (
    actor_uri text NOT NULL,
    key_lifetime bigint NOT NULL,
    peer_id uuid NOT NULL,
    last_list_token bigint NOT NULL,
    last_list_received_at timestamp with time zone NOT NULL,
    CONSTRAINT federation_remote_encryption_key_lists_last_list_token_check CHECK ((last_list_token >= 0))
);


--
-- Name: TABLE federation_remote_encryption_key_lists; Type: COMMENT; Schema: public; Owner: -
--

COMMENT ON TABLE public.federation_remote_encryption_key_lists IS 'List state of one remote actor and lifetime: the ordering token of the last applied aa:encryptionPublicKeys list (#1581, ADR 0105, proposed). Inert in milestone 1: nothing writes or reads it. last_list_received_at is local receipt metadata; order comes only from the token.';


--
-- Name: federation_remote_encryption_key_observations; Type: TABLE; Schema: public; Owner: -
--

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
    CONSTRAINT federation_remote_encryption_key_observations_public_key_check CHECK ((octet_length(public_key) = 32)),
    CONSTRAINT federation_remote_encryption_key_observations_source_check CHECK ((first_source = ANY (ARRAY['inline'::text, 'actor_document'::text]))),
    CONSTRAINT federation_remote_encryption_key_observations_version_check CHECK ((version >= 1))
);


--
-- Name: TABLE federation_remote_encryption_key_observations; Type: COMMENT; Schema: public; Owner: -
--

COMMENT ON TABLE public.federation_remote_encryption_key_observations IS 'Observed versions of a remote actor''s encryption public key, one row per version within one lifetime of the actor''s pairing and signing pin (#1581, ADR 0105, proposed). Inert in milestone 1: nothing writes or reads it. Timestamps are local receipt metadata, never a remote expiry.';


--
-- Name: federation_remote_likes; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.federation_remote_likes (
    peer_id uuid NOT NULL,
    actor_uri text NOT NULL,
    activity_uri text NOT NULL,
    target_kind text,
    target_id uuid,
    binding text NOT NULL,
    received_at timestamp with time zone DEFAULT now() NOT NULL,
    undone_at timestamp with time zone,
    undo_activity_uri text,
    CONSTRAINT federation_remote_likes_binding_check CHECK ((binding = ANY (ARRAY['received'::text, 'backfilled'::text, 'legacy_unbound'::text, 'tombstone'::text]))),
    CONSTRAINT federation_remote_likes_legacy_live_check CHECK (((binding <> 'legacy_unbound'::text) OR (undone_at IS NULL))),
    CONSTRAINT federation_remote_likes_target_check CHECK (((target_kind IS NULL) = (target_id IS NULL))),
    CONSTRAINT federation_remote_likes_target_kind_check CHECK (((target_kind IS NULL) OR (target_kind = ANY (ARRAY['post'::text, 'asset'::text, 'comment'::text])))),
    CONSTRAINT federation_remote_likes_tombstone_check CHECK (((binding = 'tombstone'::text) = (target_kind IS NULL))),
    CONSTRAINT federation_remote_likes_tombstone_undone_check CHECK (((binding <> 'tombstone'::text) OR (undone_at IS NOT NULL))),
    CONSTRAINT federation_remote_likes_undo_check CHECK (((undone_at IS NULL) = (undo_activity_uri IS NULL)))
);


--
-- Name: TABLE federation_remote_likes; Type: COMMENT; Schema: public; Owner: -
--

COMMENT ON TABLE public.federation_remote_likes IS 'Inbound Like activities bound to (peer, signed actor, Like activity id) (#1572). The aggregate likes row for (target, peer, actor) exists while at least one record is live. An Undo of an unseen id stores a tombstone (binding tombstone, no target, undone); a later matching Like is recorded undone and creates no like and no notification. Retractions need no live share.';


--
-- Name: COLUMN federation_remote_likes.binding; Type: COMMENT; Schema: public; Owner: -
--

COMMENT ON COLUMN public.federation_remote_likes.binding IS 'received: recorded on arrival. backfilled: from a processed federation_inbox Like row (migration 00078). legacy_unbound: a like received before 00078 with no inbox evidence, bound to the synthetic urn:aa:legacy-like:<likes.id>, which no Undo can name. tombstone: an Undo whose Like has not arrived.';


--
-- Name: federation_share_dispatch_unsupported; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.federation_share_dispatch_unsupported (
    activity_id uuid NOT NULL,
    peer_id uuid NOT NULL,
    target_user_url text,
    reason text NOT NULL,
    observed_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT federation_share_dispatch_unsupported_reason_check CHECK ((reason = 'profile_not_negotiated'::text)),
    CONSTRAINT federation_share_dispatch_unsupported_target_check CHECK (((target_user_url IS NULL) OR (target_user_url <> ''::text)))
);


--
-- Name: TABLE federation_share_dispatch_unsupported; Type: COMMENT; Schema: public; Owner: -
--

COMMENT ON TABLE public.federation_share_dispatch_unsupported IS 'Observed terminal dispatch outcome of a grant''s aa:Share (#1583): the dispatcher did not queue it because the exact addressed peer had not negotiated share-lifecycle-1. One row per aa:Share activity, with the peer and recipient (NULL = the peer as a whole) it was addressed to, written in the transaction that acknowledges the activity''s dispatch work. Lives as long as the activity and the peer. No row means no such observation (grants dispatched before 00115 included), never inferred from current peer state.';


--
-- Name: federation_share_policies; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.federation_share_policies (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    peer_id uuid NOT NULL,
    level text NOT NULL,
    team_id uuid,
    scope text DEFAULT 'view'::text NOT NULL,
    expires_at timestamp with time zone,
    allow_original boolean DEFAULT false NOT NULL,
    allow_access_copies boolean DEFAULT false NOT NULL,
    created_by_user_ref bigint NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_by_user_ref bigint,
    updated_at timestamp with time zone,
    revoked_by_user_ref bigint,
    revoked_at timestamp with time zone,
    suspended_reason text,
    CONSTRAINT federation_share_policies_level_check CHECK ((level = ANY (ARRAY['library'::text, 'team'::text, 'rule'::text]))),
    CONSTRAINT federation_share_policies_revoked_check CHECK (((revoked_at IS NULL) = (revoked_by_user_ref IS NULL))),
    CONSTRAINT federation_share_policies_scope_check CHECK ((scope = ANY (ARRAY['view'::text, 'comment'::text, 'annotate'::text, 'remix'::text]))),
    CONSTRAINT federation_share_policies_suspended_reason_check CHECK (((suspended_reason IS NULL) OR (suspended_reason = ANY (ARRAY['peer_not_auto_sync'::text, 'creator_lacks_authority'::text, 'team_unavailable'::text, 'criterion_reference_missing'::text])))),
    CONSTRAINT federation_share_policies_team_check CHECK (((level = 'team'::text) = (team_id IS NOT NULL))),
    CONSTRAINT federation_share_policies_updated_check CHECK (((updated_at IS NULL) = (updated_by_user_ref IS NULL)))
);


--
-- Name: TABLE federation_share_policies; Type: COMMENT; Schema: public; Owner: -
--

COMMENT ON TABLE public.federation_share_policies IS 'Sharing policies (#1791, #1792, ADR 0111): one peer, a level (library; team with team_id; or rule, with its include criteria in federation_share_policy_criteria), the attributes every share it makes carries (scope, expiry, allow_original, allow_access_copies), and its creator, who is the grantor of those shares for the policy''s whole life. Evaluated on this instance only; never sent. suspended_reason records the last suspension the processor noticed; coverage is always computed from current state. team_id has no foreign key on purpose: a policy whose team is gone is suspended.';


--
-- Name: federation_share_policy_criteria; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.federation_share_policy_criteria (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    policy_id uuid NOT NULL,
    mode text NOT NULL,
    kind text NOT NULL,
    "position" integer NOT NULL,
    field_id uuid,
    value_column text,
    value_texts text[],
    value_nums double precision[],
    value_dates timestamp with time zone[],
    value_refs uuid[],
    state_ids uuid[],
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT federation_share_policy_criteria_kind_check CHECK ((kind = ANY (ARRAY['field_value'::text, 'workflow_state'::text]))),
    CONSTRAINT federation_share_policy_criteria_mode_check CHECK ((mode = ANY (ARRAY['include'::text, 'exclude'::text]))),
    CONSTRAINT federation_share_policy_criteria_shape_check CHECK (COALESCE((((kind = 'field_value'::text) AND (field_id IS NOT NULL) AND (state_ids IS NULL) AND (((value_column = ANY (ARRAY['value_text'::text, 'value_options'::text])) AND (cardinality(value_texts) > 0) AND (value_nums IS NULL) AND (value_dates IS NULL) AND (value_refs IS NULL)) OR ((value_column = 'value_num'::text) AND (cardinality(value_nums) > 0) AND (value_texts IS NULL) AND (value_dates IS NULL) AND (value_refs IS NULL)) OR ((value_column = 'value_date'::text) AND (cardinality(value_dates) > 0) AND (value_texts IS NULL) AND (value_nums IS NULL) AND (value_refs IS NULL)) OR ((value_column = 'value_ref'::text) AND (cardinality(value_refs) > 0) AND (value_texts IS NULL) AND (value_nums IS NULL) AND (value_dates IS NULL)))) OR ((kind = 'workflow_state'::text) AND (field_id IS NULL) AND (value_column IS NULL) AND (cardinality(state_ids) > 0) AND (value_texts IS NULL) AND (value_nums IS NULL) AND (value_dates IS NULL) AND (value_refs IS NULL))), false))
);


--
-- Name: TABLE federation_share_policy_criteria; Type: COMMENT; Schema: public; Owner: -
--

COMMENT ON TABLE public.federation_share_policy_criteria IS 'The criteria of a sharing policy (#1792, ADR 0111 section 8): includes (rule level only, ANDed) and excludes (any level, ORed), each a field value set or a workflow state set, its values ORed. value_column is the asset_field_value column compared, fixed from the field type at write; only its typed array is set. field_id and state_ids have no foreign key on purpose: a criterion whose field or state is deleted suspends its policy (criterion_reference_missing) instead of vanishing and widening the share. Local only; never sent.';


--
-- Name: federation_share_policy_exclusions; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.federation_share_policy_exclusions (
    policy_id uuid NOT NULL,
    object_kind text NOT NULL,
    object_id uuid NOT NULL,
    created_by_user_ref bigint NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    from_share_id uuid,
    CONSTRAINT federation_share_policy_exclusions_object_kind_check CHECK ((object_kind = ANY (ARRAY['asset'::text, 'post'::text])))
);


--
-- Name: TABLE federation_share_policy_exclusions; Type: COMMENT; Schema: public; Owner: -
--

COMMENT ON TABLE public.federation_share_policy_exclusions IS 'Objects a sharing policy never covers (#1791, ADR 0111 section 9). from_share_id is the policy-made share whose revoke made the exclusion, when one did. object_id has no foreign key on purpose: an exclusion of an object that is gone matches nothing.';


--
-- Name: federation_share_policy_links; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.federation_share_policy_links (
    share_id uuid NOT NULL,
    policy_id uuid NOT NULL,
    linked_at timestamp with time zone DEFAULT now() NOT NULL,
    unlinked_at timestamp with time zone
);


--
-- Name: TABLE federation_share_policy_links; Type: COMMENT; Schema: public; Owner: -
--

COMMENT ON TABLE public.federation_share_policy_links IS 'The link set of policy-made shares (#1791, ADR 0111 sections 1 and 4): which policies a share was made or kept for. unlinked_at is set when a policy stops being one a live share is kept for; the rows of an ended share stay as the per-policy share history.';


--
-- Name: federation_shares; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.federation_shares (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    grantor_user_ref bigint NOT NULL,
    object_kind text NOT NULL,
    object_id uuid NOT NULL,
    peer_id uuid NOT NULL,
    target_user_url text,
    scope text DEFAULT 'view'::text NOT NULL,
    expires_at timestamp with time zone,
    notes text DEFAULT ''::text NOT NULL,
    granted_activity_id uuid NOT NULL,
    granted_at timestamp with time zone DEFAULT now() NOT NULL,
    revoked_at timestamp with time zone,
    revoked_activity_id uuid,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    allow_original boolean DEFAULT false NOT NULL,
    allow_access_copies boolean DEFAULT false NOT NULL,
    policy_made boolean DEFAULT false NOT NULL,
    CONSTRAINT federation_shares_allow_access_copies_kind_check CHECK (((NOT allow_access_copies) OR (object_kind = ANY (ARRAY['asset'::text, 'collection'::text])))),
    CONSTRAINT federation_shares_allow_original_kind_check CHECK (((NOT allow_original) OR (object_kind = ANY (ARRAY['asset'::text, 'collection'::text])))),
    CONSTRAINT federation_shares_object_kind_check CHECK ((object_kind = ANY (ARRAY['asset'::text, 'post'::text, 'collection'::text, 'workspace'::text, 'brand_kit'::text, 'user'::text]))),
    CONSTRAINT federation_shares_policy_made_check CHECK (((NOT policy_made) OR ((target_user_url IS NULL) AND (notes = ''::text) AND (object_kind = ANY (ARRAY['asset'::text, 'post'::text]))))),
    CONSTRAINT federation_shares_scope_check CHECK ((scope = ANY (ARRAY['view'::text, 'comment'::text, 'annotate'::text, 'remix'::text])))
);


--
-- Name: COLUMN federation_shares.allow_original; Type: COMMENT; Schema: public; Owner: -
--

COMMENT ON COLUMN public.federation_shares.allow_original IS 'Explicit grant for the peer to receive the ORIGINAL bytes of the shared asset, or of each member asset of a shared collection (#1573). Independent of scope: no scope, remix included, implies it. Default false; only asset and collection shares may set it. Public and team assets only, checked at grant time and at every fetch decision; restricted, embargoed and unresolved tiers are refused even when this is true. Ends with the share (revoke, expiry). Does not recall bytes already delivered.';


--
-- Name: COLUMN federation_shares.allow_access_copies; Type: COMMENT; Schema: public; Owner: -
--

COMMENT ON COLUMN public.federation_shares.allow_access_copies IS 'Explicit grant for the peer to receive the ACCESS COPIES of the shared asset''s sealed versions, or of each member asset of a shared collection (#1597, spec v1 §7.5.7). Independent of scope and of allow_original: neither implies the other. Default false; only asset and collection shares may set it. Public and team assets only, checked at every fetch decision. Ends with the share (revoke, expiry). Does not recall bytes already delivered.';


--
-- Name: COLUMN federation_shares.policy_made; Type: COMMENT; Schema: public; Owner: -
--

COMMENT ON COLUMN public.federation_shares.policy_made IS 'True for a share a sharing policy made (#1791, ADR 0111 section 1). Set at insert and never changed (federation_shares_policy_made_fixed); the policies it was made for are in federation_share_policy_links. Nothing about it is sent: on the wire a policy-made share is an ordinary aa:Share from its grantor.';


--
-- Name: federation_user_keys; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.federation_user_keys (
    user_ref bigint NOT NULL,
    version integer NOT NULL,
    algorithm text DEFAULT 'naclbox-x25519-v1'::text NOT NULL,
    public_key bytea NOT NULL,
    private_key_enc bytea NOT NULL,
    is_current boolean NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    retained_until timestamp with time zone,
    rotated_at timestamp with time zone,
    rotated_by_user_ref bigint,
    CONSTRAINT federation_user_keys_current_xor_retained CHECK ((((is_current = true) AND (retained_until IS NULL)) OR ((is_current = false) AND (retained_until IS NOT NULL)))),
    CONSTRAINT federation_user_keys_private_key_enc_check CHECK ((octet_length(private_key_enc) >= 13)),
    CONSTRAINT federation_user_keys_public_key_check CHECK ((octet_length(public_key) = 32)),
    CONSTRAINT federation_user_keys_version_check CHECK ((version >= 1))
);


--
-- Name: TABLE federation_user_keys; Type: COMMENT; Schema: public; Owner: -
--

COMMENT ON TABLE public.federation_user_keys IS 'Per-user X25519 keypairs for NaCl-box encrypted federation. Phase 1.22.I-b. Private key column is atrest-wrapped (AES-GCM, host master key per app/internal/atrest). See ADR 0049 §Track B.';


--
-- Name: COLUMN federation_user_keys.algorithm; Type: COMMENT; Schema: public; Owner: -
--

COMMENT ON COLUMN public.federation_user_keys.algorithm IS 'Algorithm-version token. Single value today: naclbox-x25519-v1. Future algorithms add new tokens without a schema migration.';


--
-- Name: COLUMN federation_user_keys.is_current; Type: COMMENT; Schema: public; Owner: -
--

COMMENT ON COLUMN public.federation_user_keys.is_current IS 'Exactly one row per user has is_current=true (enforced by partial unique index federation_user_keys_one_current_idx).';


--
-- Name: COLUMN federation_user_keys.retained_until; Type: COMMENT; Schema: public; Owner: -
--

COMMENT ON COLUMN public.federation_user_keys.retained_until IS 'Inbound-decrypt window for a rotated-aside key. NULL on the current key; NOW()+grace_period when a rotation flips this row aside.';


--
-- Name: COLUMN federation_user_keys.rotated_at; Type: COMMENT; Schema: public; Owner: -
--

COMMENT ON COLUMN public.federation_user_keys.rotated_at IS 'When the rotation that produced (or flipped aside) this row occurred. NULL on pre-I-h rows. Non-NULL on the new current row AND on the previously-current row that was demoted in the same rotation.';


--
-- Name: COLUMN federation_user_keys.rotated_by_user_ref; Type: COMMENT; Schema: public; Owner: -
--

COMMENT ON COLUMN public.federation_user_keys.rotated_by_user_ref IS 'user.ref of whoever triggered the rotation. Equals user_ref for self-rotation (/account/security); differs for admin-initiated compromised-key recovery (/admin/federation/users/{ref}/rotate-keys). NULL on pre-I-h rows.';


--
-- Name: field_default_override; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.field_default_override (
    field_id uuid NOT NULL,
    team_id uuid NOT NULL,
    default_value jsonb NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_by_user_ref bigint
);


--
-- Name: TABLE field_default_override; Type: COMMENT; Schema: public; Owner: -
--

COMMENT ON TABLE public.field_default_override IS 'Per-team override of field_definition.default_value, applied to that team''s uploads. Same document shape and same validation as the field default. Does NOT federate: a field definition travels to a peer, a team does not.';


--
-- Name: field_schema_import_receipt; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.field_schema_import_receipt (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    preview_id uuid NOT NULL,
    actor_ref bigint,
    applied_at timestamp with time zone NOT NULL,
    format text NOT NULL,
    document_digest text NOT NULL,
    decisions_digest text NOT NULL,
    decisions jsonb NOT NULL,
    source_label text,
    source_uri text,
    changed integer NOT NULL,
    CONSTRAINT field_schema_import_receipt_changed_check CHECK ((changed >= 0))
);


--
-- Name: field_schema_import_receipt_item; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.field_schema_import_receipt_item (
    receipt_id uuid NOT NULL,
    ordinal smallint NOT NULL,
    code text NOT NULL,
    decision text NOT NULL,
    outcome text NOT NULL,
    field_id uuid,
    incoming_field_digest text NOT NULL,
    CONSTRAINT field_schema_import_receipt_item_ordinal_check CHECK (((ordinal >= 0) AND (ordinal <= 99))),
    CONSTRAINT field_schema_import_receipt_item_decision_check CHECK ((decision = ANY (ARRAY['create'::text, 'use_existing'::text, 'keep_local'::text, 'skip'::text]))),
    CONSTRAINT field_schema_import_receipt_item_outcome_check CHECK ((outcome = ANY (ARRAY['created'::text, 'matched'::text, 'kept_local'::text, 'skipped'::text])))
);


--
-- Name: field_schema_import_preview; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.field_schema_import_preview (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    actor_ref bigint NOT NULL,
    created_at timestamp with time zone NOT NULL,
    expires_at timestamp with time zone NOT NULL,
    state text NOT NULL,
    document bytea,
    document_digest text NOT NULL,
    source_label text,
    source_uri text,
    allowed jsonb,
    bound_state jsonb,
    tombstone_until timestamp with time zone,
    CONSTRAINT field_schema_import_preview_state_check CHECK ((state = ANY (ARRAY['live'::text, 'expired'::text]))),
    CONSTRAINT field_schema_import_preview_expiry_check CHECK ((expires_at > created_at)),
    CONSTRAINT field_schema_import_preview_payload_check CHECK ((((state = 'live'::text) AND (document IS NOT NULL) AND (allowed IS NOT NULL) AND (bound_state IS NOT NULL) AND (tombstone_until IS NULL)) OR ((state = 'expired'::text) AND (document IS NULL) AND (allowed IS NULL) AND (bound_state IS NULL) AND (tombstone_until IS NOT NULL)))),
    CONSTRAINT field_schema_import_preview_label_check CHECK (((source_label IS NULL) OR ((char_length(source_label) >= 1) AND (char_length(source_label) <= 200)))),
    CONSTRAINT field_schema_import_preview_uri_check CHECK (((source_uri IS NULL) OR ((octet_length(source_uri) >= 1) AND (octet_length(source_uri) <= 2048))))
);


--
-- Name: field_definition; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.field_definition (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    code text NOT NULL,
    label text NOT NULL,
    description text DEFAULT ''::text NOT NULL,
    type text NOT NULL,
    options jsonb DEFAULT '{}'::jsonb NOT NULL,
    required boolean DEFAULT false NOT NULL,
    searchable boolean DEFAULT true NOT NULL,
    applies_to bigint[] DEFAULT '{}'::bigint[] NOT NULL,
    read_capability text,
    write_capability text,
    display_order integer DEFAULT 100 NOT NULL,
    display_group text DEFAULT 'general'::text NOT NULL,
    status text DEFAULT 'active'::text NOT NULL,
    deprecated_replacement_id uuid,
    origin_server_id uuid,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    created_by_user_ref bigint,
    updated_by_user_ref bigint,
    subject_kind text DEFAULT 'asset'::text NOT NULL,
    extraction_source text DEFAULT ''::text NOT NULL,
    extraction_mode text DEFAULT 'skip_if_set'::text NOT NULL,
    default_value jsonb,
    open_vocabulary boolean DEFAULT false NOT NULL,
    mirrors_column text,
    show_on_card boolean DEFAULT false NOT NULL,
    show_in_advanced_search boolean DEFAULT true NOT NULL,
    show_on_upload boolean DEFAULT true NOT NULL,
    edit_tab text,
    read_only boolean DEFAULT false NOT NULL,
    regexp_filter text,
    display_condition jsonb,
    CONSTRAINT field_definition_display_condition_shape_check CHECK (((display_condition IS NULL) OR ((jsonb_typeof(display_condition) = 'array'::text) AND (jsonb_array_length(display_condition) > 0) AND (NOT jsonb_path_exists(display_condition, '$[*]?(@.type() != "string")'::jsonpath)) AND (NOT jsonb_path_exists(display_condition, '$[*]?(@ like_regex "^\\s*$")'::jsonpath))))),
    CONSTRAINT field_definition_edit_tab_nonblank_check CHECK (((edit_tab IS NULL) OR (btrim(edit_tab) <> ''::text))),
    CONSTRAINT field_definition_extraction_mode_check CHECK ((extraction_mode = ANY (ARRAY['skip_if_set'::text, 'replace'::text, 'append'::text, 'prepend'::text]))),
    CONSTRAINT field_definition_mirrors_column_check CHECK (((mirrors_column IS NULL) OR (mirrors_column = ANY (ARRAY['title'::text, 'description'::text])))),
    CONSTRAINT field_definition_mirrors_column_subject_check CHECK (((mirrors_column IS NULL) OR (subject_kind = 'asset'::text))),
    CONSTRAINT field_definition_mirrored_input_rules_check CHECK (((mirrors_column IS NULL) OR ((read_only IS FALSE) AND (regexp_filter IS NULL)))),
    CONSTRAINT field_definition_regexp_filter_nonempty_check CHECK (((regexp_filter IS NULL) OR (regexp_filter <> ''::text))),
    CONSTRAINT field_definition_show_on_card_ungated_check CHECK ((NOT (show_on_card AND (COALESCE(read_capability, ''::text) <> ''::text)))),
    CONSTRAINT field_definition_status_check CHECK ((status = ANY (ARRAY['active'::text, 'deprecated'::text, 'archived'::text]))),
    CONSTRAINT field_definition_subject_kind_check CHECK ((subject_kind = ANY (ARRAY['asset'::text, 'collection'::text]))),
    CONSTRAINT field_definition_type_check CHECK ((type = ANY (ARRAY['text'::text, 'longtext'::text, 'rich_text'::text, 'number'::text, 'boolean'::text, 'date'::text, 'datetime'::text, 'select'::text, 'multi_select'::text, 'tree'::text, 'reference'::text])))
);


--
-- Name: COLUMN field_definition.default_value; Type: COMMENT; Schema: public; Owner: -
--

COMMENT ON COLUMN public.field_definition.default_value IS 'Declarative default applied at asset creation. Either {"kind":"literal", value_*: …} or {"kind":"context","context":…} naming a member of a closed server-resolved set. Never an expression. NULL = no default. Validated on write against the field''s type and, for vocabulary types, against the live options document — a default naming a deprecated or archived option is rejected. Federates with the field definition.';


--
-- Name: COLUMN field_definition.open_vocabulary; Type: COMMENT; Schema: public; Owner: -
--

COMMENT ON COLUMN public.field_definition.open_vocabulary IS 'When true, a write naming a term this field does not have CREATES the term instead of being refused. Honoured for multi_select only (#830).';


--
-- Name: COLUMN field_definition.mirrors_column; Type: COMMENT; Schema: public; Owner: -
--

COMMENT ON COLUMN public.field_definition.mirrors_column IS 'When set, this field is a VIEW onto that column of `assets` rather than storage of its own: reads project the column and writes update it, gated by the column''s own mutation rule. A mirrored field can hold no asset_field_value / _history row — the triggers below refuse one — so the field and the column cannot disagree. NULL (the default) = ordinary field-owned storage. Local declaration: it names a column of THIS server''s schema, so per ADR 0083''s exclusion criterion it does NOT travel in a federated field-schema envelope (#822).';


--
-- Name: COLUMN field_definition.show_on_card; Type: COMMENT; Schema: public; Owner: -
--

COMMENT ON COLUMN public.field_definition.show_on_card IS 'Display hint (#552): render this field at a glance on an asset card. Same class as display_order / display_group — UI may use it, nothing may gate access, filtering or correctness on it, and a client that ignores it must still be correct, merely plainer. FEDERATES with the definition: it names the field, not the server (ADR 0012 amendment 2026-08-10, against ADR 0083''s exclusion criterion). Refused on a field carrying a read_capability, because the card renders on browse where no per-field capability has been evaluated.';


--
-- Name: COLUMN field_definition.show_in_advanced_search; Type: COMMENT; Schema: public; Owner: -
--

COMMENT ON COLUMN public.field_definition.show_in_advanced_search IS 'Participation flag (ADR 0092 §3, #1173): offer this field as a filter control on the advanced search page. TRUE by default, because every field appeared there before this column existed and an install that never sets it must render unchanged. It governs the CONTROL only — it does not touch `searchable` (which decides whether the field''s text feeds the search index), does not change any query result, and does not stop a caller composing `filter=field:<code>=<value>` by hand. The read capability still gates on top: a flag can never offer a field the caller may not read. FEDERATES with the definition: it names the field, not the server (ADR 0083 exclusion criterion).';


--
-- Name: COLUMN field_definition.show_on_upload; Type: COMMENT; Schema: public; Owner: -
--

COMMENT ON COLUMN public.field_definition.show_on_upload IS 'Participation flag (ADR 0092 §3, #1173): offer this field on the upload / create surface. TRUE by default for the same reason as show_in_advanced_search — the upload composer rendered every active field for the asset type before this column existed. Consumed by the create/edit work (#1119); this column is the declaration, the surfaces obey it there. Not constrained against `required`, because required-ness is enforced on the value-write path and not at asset creation. FEDERATES with the definition.';


--
-- Name: COLUMN field_definition.edit_tab; Type: COMMENT; Schema: public; Owner: -
--

COMMENT ON COLUMN public.field_definition.edit_tab IS 'Participation flag (ADR 0092 §3, #1173): which tab of the edit surface this field sits in. NULL (the default) = unassigned, which is today''s behaviour — no surface has tabs yet, and fields group by display_group. Distinct from an empty string, which the CHECK constraint refuses so that "no tab" has exactly one representation. A coarser grouping than display_group, not a replacement for it: a tab holds groups. FEDERATES with the definition.';


--
-- Name: COLUMN field_definition.read_only; Type: COMMENT; Schema: public; Owner: -
--

COMMENT ON COLUMN public.field_definition.read_only IS 'Refuse HUMAN writes to this field''s values (#1173, ADR 0012). FALSE by default, which is today''s behaviour. Enforced on the four identity-bearing value handlers: setting and clearing an asset value, and setting and clearing a collection value. It is NOT a freeze on the row — upload defaults, the extraction pipeline and the mirror filler still write, because a read-only field is normally one the SYSTEM owns; those writers are distinct Go functions with no HTTP route, so the exemption is a property of the call site rather than a flag any caller can send. On an ASSET the refusal applies immediately, including where no value exists yet, because asset creation writes no field-value rows and so has no human first-write seam. On a COLLECTION the create body MAY seed an initial value, and every later set or clear is refused. Refused on a field declaring mirrors_column: those carry a second human write plane on the assets row that would not obey it. Does NOT federate — it is an access rule, the same class ADR 0083 keeps out of a schema envelope.';


--
-- Name: COLUMN field_definition.regexp_filter; Type: COMMENT; Schema: public; Owner: -
--

COMMENT ON COLUMN public.field_definition.regexp_filter IS 'Pattern a HUMAN-supplied value of this field must match (#1173, ADR 0012). NULL (the default) = no constraint, and NULL is the ONLY representation of that: the empty string is refused by the CHECK, and removing a pattern travels as an explicit clear_regexp_filter on the update body, exactly as clear_edit_tab does for the tab. Go RE2, anchored by the SERVER as \A(?:<pattern>)\z so it always matches the WHOLE value — operators do not write ^…$, which would be line anchors under (?m) and would bind to only the outer branches of an alternation. Stored verbatim: never trimmed, because whitespace inside a pattern is meaningful and a whitespace-only pattern is a legitimate configuration. Honoured for `text` and `longtext` only; the narrowing lives in Go (regexpFilterApplies) so widening it stays a decision rather than a migration. `rich_text` is excluded deliberately even though it shares value_text: that column holds sanitised HTML, so a pattern would match markup rather than anything the operator can see. Validates HUMAN INPUT, not the stored row — system writers (defaults, extraction, mirror fill) are not checked, so a stored value may legitimately fail it. Refused on a field declaring mirrors_column. FEDERATES with the definition: it names the field, not the server.';


--
-- Name: COLUMN field_definition.display_condition; Type: COMMENT; Schema: public; Owner: -
--

COMMENT ON COLUMN public.field_definition.display_condition IS 'When this field should be OFFERED on a composition surface (#1173, #1119, ADR 0099). NULL (the default) = always, and NULL is the ONLY representation of that: the CHECK refuses [], {}, "" and JSON null, so no reader has to know a second spelling of unset. Otherwise a JSON array of bare <code><op><value> strings with NO field: prefix, combined with AND, parsed by the EXISTING search term grammar (facet.SplitFieldTerm) — the search grammar is NOT extended. A FORM HINT and never authorization: it decides whether a CONTROL is drawn and nothing about access, filtering, indexing or write validity, so a hidden field keeps its values and can still be written through PUT /assets/{id}/fields/{field_id}. Hiding a field emits no Set, no Clear and no empty row, and revealing it restores the persisted value byte for byte. Update-only on the API (display_condition + clear_display_condition on FieldDefinitionUpdate, neither on FieldDefinitionCreate), because a create body cannot reference a graph that does not exist yet. At runtime the condition is CONJUNCTIVE, and if ANY term is unevaluable — controller definition missing or unresolvable, or unreadable by this caller on this subject — the WHOLE condition fails open and the dependent is SHOWN; a readable controller with genuinely no value is a real FALSE and still hides. Configuration refuses malformed terms, unsupported operator/type pairings, unknown or mirrored or already-archived controllers, mirrored dependents, subject-kind mismatches, cycles walked across the WHOLE subject-kind graph, an empty N-way applies_to intersection, and distinct = literals on one single-valued controller. Archiving a controller later does NOT rewrite or clear a stored condition; the dependent fails open and ordinary evaluation resumes if the controller is restored. The acyclicity invariant is NOT expressible as a constraint on this column and is held by a transaction-scoped advisory lock in UpdateField. FEDERATES with the definition (ADR 0083, amendment 2026-09-03): it names the field rather than the server, and it is the first such property to reference a SECOND field, so a missing referent is preserved verbatim and its cycle and applicability checks are deferred.';


--
-- Name: goose_db_version; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.goose_db_version (
    id integer NOT NULL,
    version_id bigint NOT NULL,
    is_applied boolean NOT NULL,
    tstamp timestamp without time zone DEFAULT now() NOT NULL
);


--
-- Name: goose_db_version_id_seq; Type: SEQUENCE; Schema: public; Owner: -
--

ALTER TABLE public.goose_db_version ALTER COLUMN id ADD GENERATED BY DEFAULT AS IDENTITY (
    SEQUENCE NAME public.goose_db_version_id_seq
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1
);


--
-- Name: jobs; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.jobs (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    type text NOT NULL,
    payload jsonb DEFAULT '{}'::jsonb NOT NULL,
    status text DEFAULT 'pending'::text NOT NULL,
    priority integer DEFAULT 100 NOT NULL,
    attempts integer DEFAULT 0 NOT NULL,
    max_attempts integer DEFAULT 3 NOT NULL,
    claimed_by text,
    claimed_at timestamp with time zone,
    lease_expires_at timestamp with time zone,
    last_error text,
    result jsonb,
    origin_server_id uuid,
    scheduled_for timestamp with time zone,
    enqueued_at timestamp with time zone DEFAULT now() NOT NULL,
    started_at timestamp with time zone,
    finished_at timestamp with time zone,
    idempotency_key text,
    CONSTRAINT jobs_status_check CHECK ((status = ANY (ARRAY['pending'::text, 'running'::text, 'done'::text, 'failed'::text, 'cancelled'::text])))
);


--
-- Name: likes; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.likes (
    target_kind text NOT NULL,
    target_id uuid NOT NULL,
    user_ref bigint,
    liked_at timestamp with time zone DEFAULT now() NOT NULL,
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    peer_id uuid,
    actor_uri text,
    CONSTRAINT likes_origin_check CHECK ((((user_ref IS NOT NULL) AND (peer_id IS NULL) AND (actor_uri IS NULL)) OR ((user_ref IS NULL) AND (peer_id IS NOT NULL) AND (actor_uri IS NOT NULL)))),
    CONSTRAINT likes_target_kind_check CHECK ((target_kind = ANY (ARRAY['post'::text, 'asset'::text, 'comment'::text])))
);


--
-- Name: mcp_server_registration; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.mcp_server_registration (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    name text NOT NULL,
    url text NOT NULL,
    transport text DEFAULT 'http'::text NOT NULL,
    auth_kind text DEFAULT 'none'::text NOT NULL,
    auth_secret_ref text,
    auth_header_name text,
    privacy_class text DEFAULT 'cloud'::text NOT NULL,
    enabled boolean DEFAULT false NOT NULL,
    rate_limit_per_second integer DEFAULT 2 NOT NULL,
    rate_limit_per_minute integer DEFAULT 60 NOT NULL,
    health_check_interval_s integer DEFAULT 60 NOT NULL,
    last_health_check_at timestamp with time zone,
    last_health_status text,
    last_health_error text,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    registered_by_user_ref bigint,
    CONSTRAINT mcp_server_registration_auth_kind_check CHECK ((auth_kind = ANY (ARRAY['none'::text, 'bearer'::text, 'header'::text, 'mtls'::text]))),
    CONSTRAINT mcp_server_registration_health_check_interval_s_check CHECK ((health_check_interval_s > 0)),
    CONSTRAINT mcp_server_registration_last_health_status_check CHECK (((last_health_status IS NULL) OR (last_health_status = ANY (ARRAY['healthy'::text, 'degraded'::text, 'unreachable'::text])))),
    CONSTRAINT mcp_server_registration_privacy_class_check CHECK ((privacy_class = ANY (ARRAY['local'::text, 'cloud'::text]))),
    CONSTRAINT mcp_server_registration_rate_limit_per_minute_check CHECK ((rate_limit_per_minute > 0)),
    CONSTRAINT mcp_server_registration_rate_limit_per_second_check CHECK ((rate_limit_per_second > 0)),
    CONSTRAINT mcp_server_registration_transport_check CHECK ((transport = ANY (ARRAY['http'::text, 'stdio'::text])))
);


--
-- Name: mcp_server_tool_grant; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.mcp_server_tool_grant (
    server_id uuid NOT NULL,
    tool_name text NOT NULL,
    additional_capability text,
    cost_estimate_micros bigint DEFAULT 0 NOT NULL,
    enabled boolean DEFAULT true NOT NULL,
    CONSTRAINT mcp_server_tool_grant_cost_estimate_micros_check CHECK ((cost_estimate_micros >= 0))
);


--
-- Name: metadata_backfill_run; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.metadata_backfill_run (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    scope jsonb DEFAULT '{}'::jsonb NOT NULL,
    total bigint DEFAULT 0 NOT NULL,
    processed bigint DEFAULT 0 NOT NULL,
    succeeded bigint DEFAULT 0 NOT NULL,
    failed bigint DEFAULT 0 NOT NULL,
    started_at timestamp with time zone DEFAULT now() NOT NULL,
    completed_at timestamp with time zone,
    cancelled_at timestamp with time zone,
    started_by_user_ref bigint
);


--
-- Name: metadata_batch_preview; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.metadata_batch_preview (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    token_hash bytea NOT NULL,
    caller_user_ref bigint NOT NULL,
    field_id uuid NOT NULL,
    mode text NOT NULL,
    would_change integer NOT NULL,
    payload jsonb DEFAULT '{}'::jsonb NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    expires_at timestamp with time zone NOT NULL,
    consumed_at timestamp with time zone,
    CONSTRAINT metadata_batch_preview_mode_check CHECK ((mode = ANY (ARRAY['overwrite'::text, 'fill_empties'::text, 'append'::text, 'remove'::text]))),
    CONSTRAINT metadata_batch_preview_would_change_check CHECK ((would_change >= 0))
);


--
-- Name: notifications; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.notifications (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    recipient_user_ref bigint NOT NULL,
    actor_user_ref bigint,
    verb text NOT NULL,
    target_kind text,
    target_id text,
    payload jsonb DEFAULT '{}'::jsonb NOT NULL,
    read_at timestamp with time zone,
    delivered_at timestamp with time zone DEFAULT now() NOT NULL,
    email_sent_at timestamp with time zone,
    origin_server_id uuid,
    created_at timestamp with time zone DEFAULT now() NOT NULL
);


--
-- Name: post_acls; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.post_acls (
    post_id uuid NOT NULL,
    principal_type text NOT NULL,
    principal_id text NOT NULL,
    permission text NOT NULL,
    granted_at timestamp with time zone DEFAULT now() NOT NULL,
    granted_by_user_ref bigint,
    expires_at timestamp with time zone,
    CONSTRAINT post_acls_permission_check CHECK ((permission = ANY (ARRAY['read'::text, 'write'::text, 'admin'::text]))),
    CONSTRAINT post_acls_principal_type_check CHECK ((principal_type = ANY (ARRAY['user'::text, 'role'::text, 'team'::text])))
);


--
-- Name: post_assets; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.post_assets (
    post_id uuid NOT NULL,
    asset_id uuid NOT NULL,
    sort_order integer DEFAULT 0 NOT NULL,
    added_at timestamp with time zone DEFAULT now() NOT NULL
);


--
-- Name: post_tags; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.post_tags (
    post_id uuid NOT NULL,
    tag text NOT NULL
);


--
-- Name: posts; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.posts (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    author_user_ref bigint NOT NULL,
    title text DEFAULT ''::text NOT NULL,
    description text DEFAULT ''::text NOT NULL,
    visibility text DEFAULT 'org-only'::text NOT NULL,
    cover_asset_id uuid,
    posted_at timestamp with time zone DEFAULT now() NOT NULL,
    like_count bigint DEFAULT 0 NOT NULL,
    comment_count bigint DEFAULT 0 NOT NULL,
    search_text tsvector,
    origin_server_id uuid,
    deleted_at timestamp with time zone,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    state_id uuid DEFAULT public.post_initial_state_id(),
    team_id uuid,
    cover_thumbnail_asset_id uuid,
    subtitle_track_override jsonb,
    deleted_reason text,
    deleted_by_user_ref bigint,
    mature boolean DEFAULT false NOT NULL,
    ai_provenance text,
    ai_pure boolean DEFAULT false NOT NULL,
    cover_focal_x double precision,
    cover_focal_y double precision,
    comments_enabled boolean DEFAULT true NOT NULL,
    CONSTRAINT posts_ai_provenance_check CHECK (((ai_provenance IS NULL) OR (ai_provenance = ANY (ARRAY['none'::text, 'assisted'::text, 'generated'::text])))),
    CONSTRAINT posts_cover_focal_check CHECK ((((cover_focal_x IS NULL) AND (cover_focal_y IS NULL)) OR (((cover_focal_x >= (0)::double precision) AND (cover_focal_x <= (1)::double precision)) AND ((cover_focal_y >= (0)::double precision) AND (cover_focal_y <= (1)::double precision))))),
    CONSTRAINT posts_visibility_check CHECK ((visibility = ANY (ARRAY['private'::text, 'org-only'::text, 'followers'::text, 'explicit-share'::text, 'public'::text])))
);


--
-- Name: COLUMN posts.state_id; Type: COMMENT; Schema: public; Owner: -
--

COMMENT ON COLUMN public.posts.state_id IS 'The post''s workflow state, domain = ''post'' (ADR 0091 decision 7). Two states are reachable: `published` — the post is on shared surfaces — and `wip`, the DRAFT state, which is visible to its author and to a posts.admin holder and appears on no shared surface at all. Set by POST /posts from the request''s `draft` flag and moved only by workflow.Service.Transition (POST /posts/{id}/publish and /unpublish), which validates the edge and writes workflow_audit; no request body accepts this column. READ FAIL-CLOSED: visibility.postPublishedExpr asks `state_id = <published>`, so a NULL or unrecognised state withholds the post rather than showing it — the FK is ON DELETE SET NULL, and the other spelling would publish every draft the moment a state row was deleted. This is the ONE place a workflow state decides publication, and it is deliberate: the `post` domain has exactly these two states and ADR 0091 identifies them with draft/published. An ASSET''s workflow state means something else entirely — where the file is in its production process — and must never be read this way.';


--
-- Name: COLUMN posts.subtitle_track_override; Type: COMMENT; Schema: public; Owner: -
--

COMMENT ON COLUMN public.posts.subtitle_track_override IS 'Per-post override for the parent asset''s subtitle tracks. NULL means use the asset''s intrinsic tracks (99% case). Non-NULL JSONB carries director-cut overrides — see the subtitles package for the consumed shape. Phase 1.18.B-3.';


--
-- Name: COLUMN posts.ai_provenance; Type: COMMENT; Schema: public; Owner: -
--

COMMENT ON COLUMN public.posts.ai_provenance IS 'DERIVED from the post''s live CONTRIBUTORS — its member assets AND its two cover pictures (#1167, ADR 0094). Never written by a request body; maintained by `public.post_ai_provenance` via triggers on `post_assets`, `assets` and `posts`, exactly as `posts.mature` is. The rule is asymmetric: a POSITIVE claim propagates on ANY (one `generated` contributor makes the post `generated`, else one `assisted` contributor makes it `assisted`), and the NEGATIVE claim requires ALL (the post reads `none` only when it has at least one live contributor and every one of them declares `none`). One undeclared contributor makes the post undeclared, because deriving `none` over a contributor nobody asked would fabricate that maker''s disclaimer at the post level. A post with no live contributors is NULL. The covers arm is present from the first migration deliberately: `posts.mature` shipped without it and #1147 was the bill.';


--
-- Name: COLUMN posts.ai_pure; Type: COMMENT; Schema: public; Owner: -
--

COMMENT ON COLUMN public.posts.ai_pure IS 'DERIVED — TRUE when this post has at least one live CONTRIBUTOR and EVERY one of them declares `generated` (#1242, ADR 0094 fourth amendment). Contributors are the member assets UNION the two cover pictures, exactly as `ai_provenance` counts them. ⚠️ THIS IS THE FILTERING FACT AND `ai_provenance` IS THE LABELLING FACT; they are not interchangeable. `ai_provenance` propagates a positive claim on ANY member, so `{generated, none}`, `{generated, undeclared}` and `{generated, assisted}` all read `generated` — a "hide AI work" filter keyed on it would exclude exactly the MIXED posts the owner''s ruling protects, because excluding a post for one member''s declaration punishes the honest declaration the design depends on. `assisted` NEVER contributes to purity: an all-`assisted` post is human work made with AI help. An UNDECLARED contributor makes the post NOT pure, because not-knowing must never hide an artist''s work. A post with no live contributors is not pure. NOT NULL is correct here where `assets.ai_provenance` is nullable: `false` is a statement about OUR KNOWLEDGE ("we cannot say this post is purely AI"), not a disclaimer written on a maker''s behalf. ⛔ A FILTER, NEVER A GATE (ADR 0094 §4): nothing withholds on this column, nothing is subtracted from counts, facets or suggest, and it carries no derived-copies obligation for exactly that reason.';


--
-- Name: COLUMN posts.cover_focal_x; Type: COMMENT; Schema: public; Owner: -
--

COMMENT ON COLUMN public.posts.cover_focal_x IS 'Horizontal focal point for the post cover''s SQUARE crop, as a FRACTION of the picture''s width (0 = left edge, 1 = right edge, #1210). The square is the destination shape because the browse GRID tile is the only post surface that crops: PostCard sets CardThumb''s `fill` in grid alone, and that is `object-fit: cover` on an `aspect-square` frame. Masonry takes the picture''s own shape and feed, thumbnail, band and list letterbox it whole, so none of them can act on this. Maps directly to CSS object-position, and is a fraction rather than a pixel offset so it stays correct across preview rungs and viewport sizes. NULL means centre (the CSS default), distinct from an explicit 0.5 so the editor''s reset is a clear rather than a re-set. Paired with cover_focal_y by posts_cover_focal_check: both NULL or both in 0..1. ⚠️ Chosen against the ORIGINAL picture, so a consumer honours it by rendering a `contain` rung with object-position; applying it to `col` crops an already-centre-cropped square and lands somewhere nobody picked.';


--
-- Name: COLUMN posts.cover_focal_y; Type: COMMENT; Schema: public; Owner: -
--

COMMENT ON COLUMN public.posts.cover_focal_y IS 'Vertical focal point for the post cover''s square crop, as a FRACTION of the picture''s height (0 = top edge, 1 = bottom edge, #1210). See cover_focal_x for the destination shape, why it is a fraction, why NULL means centre, why the two are constrained together, and why it must be painted from a contain rung.';

--
-- Name: COLUMN posts.comments_enabled; Type: COMMENT; Schema: public; Owner: -
--

COMMENT ON COLUMN public.posts.comments_enabled IS 'Whether this post accepts NEW ordinary comments and replies (#1119 sprint 21d). A setting of the post, chosen by whoever may edit it: not a user preference (two posts by one author differ independently), not a capability (`posts.comment` says whether a caller may comment at all; this says whether THIS post takes one from anybody, and `system.admin` does not bypass it), and not a workflow state. NOT NULL because "unset" is not a product state; DEFAULT true because that is how every post behaved before the column existed. CREATION ONLY: false refuses POST /posts/{id}/comments with 409 `comments_disabled` and nothing else changes, so existing comments stay readable wherever the thread was readable, and listing, deletion and moderation are untouched. Whiteboards and annotations are separate paths and do not read this column. The comment-create transaction reads it FOR NO KEY UPDATE before inserting, so a committed disable is never raced by a check-then-insert.';


--
-- Name: promo_bands; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.promo_bands (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    title text DEFAULT ''::text NOT NULL,
    blurb text DEFAULT ''::text NOT NULL,
    cta_label text DEFAULT ''::text NOT NULL,
    cta_url text DEFAULT ''::text NOT NULL,
    enabled boolean DEFAULT false NOT NULL,
    after_page integer DEFAULT 1 NOT NULL,
    scope text DEFAULT 'org'::text NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    created_by_user_ref bigint,
    CONSTRAINT promo_bands_after_page_check CHECK ((after_page >= 1)),
    CONSTRAINT promo_bands_cta_pair_check CHECK ((((cta_label = ''::text) AND (cta_url = ''::text)) OR ((cta_label <> ''::text) AND (cta_url <> ''::text)))),
    CONSTRAINT promo_bands_cta_url_check CHECK (((cta_url = ''::text) OR (cta_url ~ '^(https?://[^/]|/[^/])'::text))),
    CONSTRAINT promo_bands_scope_check CHECK ((scope = ANY (ARRAY['public'::text, 'org'::text])))
);


--
-- Name: TABLE promo_bands; Type: COMMENT; Schema: public; Owner: -
--

COMMENT ON TABLE public.promo_bands IS 'Operator-authored full-width promo strips rendered BETWEEN feed pages (#1118). The cards are ordinary featured_items rows carrying this band''s id — see featured_items.band_id — so curation, ordering and visibility composition have one home (ADR 0065). `scope` is the whole band''s audience, read by featured.ScopeVisibleSQL; the cards'' own scope column is not consulted. An empty or disabled band renders nothing at all (ADR 0030''s collapse rule, which governs a full-width band; ADR 0079 §2''s substitution rule is scoped to in-grid sized slots).';


--
-- Name: COLUMN promo_bands.after_page; Type: COMMENT; Schema: public; Owner: -
--

COMMENT ON COLUMN public.promo_bands.after_page IS 'Where the band falls in the feed, counted in whole loaded pages: 1 renders it after the first page. The PAGE SIZE is the client''s (the browse feed requests 36), so this is a position in the reader''s scroll rather than a row count — deliberately, because it is what the operator can predict without knowing the API''s limit.';


--
-- Name: resource_request; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.resource_request (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    requester_user_ref bigint NOT NULL,
    target_id uuid NOT NULL,
    requested_capability text NOT NULL,
    reason text DEFAULT ''::text NOT NULL,
    state text DEFAULT 'pending'::text NOT NULL,
    decided_at timestamp with time zone,
    decided_by_user_ref bigint,
    decision_reason text DEFAULT ''::text NOT NULL,
    expires_at timestamp with time zone,
    requested_at timestamp with time zone DEFAULT now() NOT NULL,
    target_kind text DEFAULT 'asset'::text NOT NULL,
    CONSTRAINT resource_request_state_check CHECK ((state = ANY (ARRAY['pending'::text, 'granted'::text, 'denied'::text, 'expired'::text]))),
    CONSTRAINT resource_request_target_kind_check CHECK ((target_kind = ANY (ARRAY['asset'::text, 'post'::text, 'collection'::text])))
);


--
-- Name: resource_type_ref_seq; Type: SEQUENCE; Schema: public; Owner: -
--

ALTER TABLE public.asset_types ALTER COLUMN ref ADD GENERATED BY DEFAULT AS IDENTITY (
    SEQUENCE NAME public.resource_type_ref_seq
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1
);


--
-- Name: role_capabilities; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.role_capabilities (
    role_id uuid NOT NULL,
    capability_code text NOT NULL
);


--
-- Name: roles; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.roles (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    parent_id uuid,
    name text NOT NULL,
    description text DEFAULT ''::text NOT NULL,
    origin_server_id uuid,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL
);


--
-- Name: saved_search; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.saved_search (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    owner_user_ref bigint NOT NULL,
    name text NOT NULL,
    dsl text NOT NULL,
    notify_channel text DEFAULT 'email'::text NOT NULL,
    notify_interval_minutes integer DEFAULT 60 NOT NULL,
    enabled boolean DEFAULT true NOT NULL,
    last_result_hash text,
    last_result_ids uuid[],
    last_run_at timestamp with time zone,
    last_notified_at timestamp with time zone,
    origin_server_id uuid,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT saved_search_notify_channel_check CHECK ((notify_channel = ANY (ARRAY['email'::text, 'none'::text]))),
    CONSTRAINT saved_search_notify_interval_minutes_check CHECK ((notify_interval_minutes >= 1))
);


--
-- Name: scheduled_actions; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.scheduled_actions (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    action text NOT NULL,
    target_kind text NOT NULL,
    target_id text NOT NULL,
    params jsonb DEFAULT '{}'::jsonb NOT NULL,
    scheduled_for timestamp with time zone NOT NULL,
    state text DEFAULT 'pending'::text NOT NULL,
    error text,
    created_by bigint,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    executed_at timestamp with time zone,
    origin text DEFAULT 'generic'::text NOT NULL,
    CONSTRAINT scheduled_actions_action_check CHECK ((action = ANY (ARRAY['restrict'::text, 'delete'::text, 'change_state'::text, 'change_sensitivity'::text, 'notify'::text]))),
    CONSTRAINT scheduled_actions_origin_check CHECK ((origin = ANY (ARRAY['generic'::text, 'author'::text]))),
    CONSTRAINT scheduled_actions_state_check CHECK ((state = ANY (ARRAY['pending'::text, 'done'::text, 'cancelled'::text, 'failed'::text]))),
    CONSTRAINT scheduled_actions_target_kind_check CHECK ((target_kind = ANY (ARRAY['asset'::text, 'post'::text, 'collection'::text, 'user'::text])))
);


--
-- Name: search_feedback; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.search_feedback (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    query_hash text NOT NULL,
    dsl_query text NOT NULL,
    hit_asset_id uuid NOT NULL,
    hit_position integer NOT NULL,
    direction text NOT NULL,
    user_ref bigint NOT NULL,
    ip_hash text,
    feedback_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT search_feedback_direction_check CHECK ((direction = ANY (ARRAY['up'::text, 'down'::text]))),
    CONSTRAINT search_feedback_hit_position_check CHECK ((hit_position >= 1))
);


--
-- Name: search_reindex_run; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.search_reindex_run (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    started_at timestamp with time zone DEFAULT now() NOT NULL,
    completed_at timestamp with time zone,
    cancelled_at timestamp with time zone,
    scope jsonb DEFAULT '{}'::jsonb NOT NULL,
    target text NOT NULL,
    total_estimated bigint,
    processed bigint DEFAULT 0 NOT NULL,
    succeeded bigint DEFAULT 0 NOT NULL,
    failed bigint DEFAULT 0 NOT NULL,
    started_by_user_ref bigint,
    last_error text,
    CONSTRAINT search_reindex_run_target_check CHECK ((target = ANY (ARRAY['tsvector'::text, 'embedding'::text, 'both'::text])))
);


--
-- Name: search_visual_backfill_run; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.search_visual_backfill_run (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    started_at timestamp with time zone DEFAULT now() NOT NULL,
    completed_at timestamp with time zone,
    cancelled_at timestamp with time zone,
    scope jsonb DEFAULT '{}'::jsonb NOT NULL,
    total_estimated bigint,
    processed bigint DEFAULT 0 NOT NULL,
    succeeded bigint DEFAULT 0 NOT NULL,
    failed bigint DEFAULT 0 NOT NULL,
    started_by_user_ref bigint,
    last_error text
);


--
-- Name: sessions; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.sessions (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    user_ref bigint NOT NULL,
    token_hash bytea NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    last_used_at timestamp with time zone DEFAULT now() NOT NULL,
    expires_at timestamp with time zone,
    revoked_at timestamp with time zone,
    ip inet,
    user_agent text,
    origin_server_id uuid,
    impersonated_by_user_ref bigint
);


--
-- Name: site_text; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.site_text (
    key text NOT NULL,
    language text NOT NULL,
    value text NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_by_user_ref bigint
);


--
-- Name: storage_format_identifications; Type: TABLE; Schema: public; Owner: -
--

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
    CONSTRAINT storage_format_identifications_candidates_check CHECK (public.storage_format_identification_puids_valid(candidate_puids)),
    CONSTRAINT storage_format_identifications_format_check CHECK ((((outcome = 'identified'::text) AND (format_name IS NOT NULL) AND (length(format_name) <= 512) AND (COALESCE(length(format_version), 0) <= 512) AND (COALESCE(length(mime), 0) <= 512) AND (length(basis) <= 512)) OR ((outcome <> 'identified'::text) AND (format_name IS NULL) AND (format_version IS NULL) AND (mime IS NULL) AND (basis IS NULL)))),
    CONSTRAINT storage_format_identifications_identifier_check CHECK (((length(tool) >= 1) AND (length(tool) <= 64) AND (length(tool_version) >= 1) AND (length(tool_version) <= 64) AND (fingerprint ~ '^formatid-v1:[0-9a-f]{64}$'::text) AND (signature_sha256 ~ '^[0-9a-f]{64}$'::text))),
    CONSTRAINT storage_format_identifications_observed_check CHECK (((object_hash ~ '^[0-9a-f]{64}$'::text) AND (observed_generation >= 1) AND ((observed_sha256 IS NULL) = (observed_size_bytes IS NULL)) AND ((observed_sha256 IS NULL) OR ((observed_sha256 = object_hash) AND (observed_size_bytes >= 0))) AND ((outcome = 'failed'::text) OR (observed_sha256 IS NOT NULL)))),
    CONSTRAINT storage_format_identifications_outcome_check CHECK (
CASE outcome
    WHEN 'identified'::text THEN ((reason = 'unique_byte_match'::text) AND (puid IS NOT NULL) AND (puid ~ '^(x-)?fmt/[0-9]{1,6}$'::text) AND (basis IS NOT NULL) AND (basis ~~ 'byte match%'::text) AND (cardinality(candidate_puids) = 0))
    WHEN 'ambiguous'::text THEN ((reason = 'multiple_matches'::text) AND (puid IS NULL) AND (cardinality(candidate_puids) >= 2))
    WHEN 'unknown'::text THEN ((puid IS NULL) AND
    CASE reason
        WHEN 'weak_match'::text THEN (cardinality(candidate_puids) >= 1)
        WHEN 'no_match'::text THEN (cardinality(candidate_puids) = 0)
        WHEN 'empty_input'::text THEN ((cardinality(candidate_puids) = 0) AND (observed_size_bytes IS NOT NULL) AND (observed_size_bytes = 0))
        ELSE false
    END)
    WHEN 'failed'::text THEN ((puid IS NULL) AND (cardinality(candidate_puids) = 0) AND (reason = ANY (ARRAY['too_large'::text, 'timeout'::text, 'canceled'::text, 'resource_limit'::text, 'detector_error'::text, 'tool_error'::text, 'protocol_error'::text, 'output_overflow'::text, 'input_error'::text, 'helper_unavailable'::text, 'unsupported_platform'::text])))
    ELSE false
END)
);


--
-- Name: TABLE storage_format_identifications; Type: COMMENT; Schema: public; Owner: -
--

COMMENT ON TABLE public.storage_format_identifications IS 'This instance''s format identifications of its local stored originals (#1594): append-only; one terminal result per (object, fingerprint), the first written; observed digest and size only from a complete read. The declared media type is elsewhere and unchanged.';


--
-- Name: storage_objects; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.storage_objects (
    hash text NOT NULL,
    size_bytes bigint NOT NULL,
    content_type text DEFAULT 'application/octet-stream'::text NOT NULL,
    backend text NOT NULL,
    backend_bucket text,
    origin_server_id uuid,
    gc_eligible_at timestamp with time zone,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT storage_objects_hash_check CHECK ((hash ~ '^[0-9a-f]{64}$'::text)),
    CONSTRAINT storage_objects_size_bytes_check CHECK ((size_bytes >= 0))
);


--
-- Name: storage_import_intents; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.storage_import_intents (
    lease_id uuid NOT NULL,
    object_hash text NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT storage_import_intents_pkey PRIMARY KEY (lease_id),
    CONSTRAINT storage_import_intents_hash_check CHECK ((object_hash ~ '^[0-9a-f]{64}$'::text))
);


--
-- Name: TABLE storage_import_intents; Type: COMMENT; Schema: public; Owner: -
--

COMMENT ON TABLE public.storage_import_intents IS 'A verified import about to Put bytes to the backend (#72). Inserted before the Put, deleted in the transaction that records object, variant and pin. A stale intent is reconciled under the per-hash import lock: the bytes are deleted only when no storage_objects row and no live intent for the hash exist.';


--
-- Name: storage_import_intents_hash_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX storage_import_intents_hash_idx ON public.storage_import_intents USING btree (object_hash);


--
-- Name: storage_pins; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.storage_pins (
    object_hash text NOT NULL,
    pin_subject_type text NOT NULL,
    pin_subject_id text NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL
);


--
-- Name: storage_sweep_findings; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.storage_sweep_findings (
    id uuid NOT NULL,
    run_id uuid NOT NULL,
    finding text NOT NULL,
    object_hash text NOT NULL,
    variant_key text NOT NULL,
    detail text DEFAULT ''::text NOT NULL,
    detected_at timestamp with time zone DEFAULT now() NOT NULL,
    resolved_at timestamp with time zone,
    CONSTRAINT storage_sweep_findings_finding_check CHECK ((finding = ANY (ARRAY['missing_object'::text, 'orphan_object'::text, 'checksum_mismatch'::text, 'size_mismatch'::text])))
);


--
-- Name: storage_sweep_runs; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.storage_sweep_runs (
    id uuid NOT NULL,
    kind text NOT NULL,
    status text DEFAULT 'running'::text NOT NULL,
    cursor text,
    objects_scanned bigint DEFAULT 0 NOT NULL,
    findings_count bigint DEFAULT 0 NOT NULL,
    started_at timestamp with time zone DEFAULT now() NOT NULL,
    finished_at timestamp with time zone,
    error text,
    triggered_by_user_ref bigint,
    CONSTRAINT storage_sweep_runs_counts_check CHECK (((objects_scanned >= 0) AND (findings_count >= 0))),
    CONSTRAINT storage_sweep_runs_kind_check CHECK ((kind = ANY (ARRAY['orphan_scan'::text, 'checksum_verify'::text]))),
    CONSTRAINT storage_sweep_runs_status_check CHECK ((status = ANY (ARRAY['running'::text, 'completed'::text, 'failed'::text])))
);


--
-- Name: storage_variant_digest_history; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.storage_variant_digest_history (
    object_hash text NOT NULL,
    variant_key text NOT NULL,
    generation bigint NOT NULL,
    content_sha256 text NOT NULL,
    content_size_bytes bigint NOT NULL,
    recorded_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT storage_variant_digest_history_pkey PRIMARY KEY (object_hash, variant_key, generation),
    CONSTRAINT storage_variant_digest_history_check CHECK ((content_sha256 ~ '^[0-9a-f]{64}$'::text)
        AND (content_size_bytes >= 0) AND (variant_key <> 'original'::text))
);


--
-- Name: TABLE storage_variant_digest_history; Type: COMMENT; Schema: public; Owner: -
--

COMMENT ON TABLE public.storage_variant_digest_history IS 'Every verified digest recorded for a derived variant the access policy can choose (#1596): (object, key, generation) -> digest. Insert-only, each row mirroring a verified storage_variants row; the provenance an access copy is sealed against.';


--
-- Name: storage_variant_digest_history_digest_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX storage_variant_digest_history_digest_idx ON public.storage_variant_digest_history USING btree (content_sha256);


--
-- Name: storage_variants; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.storage_variants (
    object_hash text NOT NULL,
    variant_key text NOT NULL,
    size_bytes bigint NOT NULL,
    content_type text DEFAULT 'application/octet-stream'::text NOT NULL,
    metadata jsonb DEFAULT '{}'::jsonb NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    content_sha256 text,
    content_size_bytes bigint,
    digest_source text,
    generation bigint DEFAULT 0 NOT NULL,
    fixity_status text DEFAULT 'unverifiable'::text NOT NULL,
    fixity_checked_at timestamp with time zone,
    CONSTRAINT storage_variants_content_sha256_check CHECK (((content_sha256 IS NULL) OR (content_sha256 ~ '^[0-9a-f]{64}$'::text))),
    CONSTRAINT storage_variants_content_size_bytes_check CHECK (((content_size_bytes IS NULL) OR (content_size_bytes >= 0))),
    CONSTRAINT storage_variants_digest_complete_check CHECK ((((content_sha256 IS NULL) = (content_size_bytes IS NULL)) AND ((content_sha256 IS NULL) = (digest_source IS NULL)))),
    CONSTRAINT storage_variants_digest_size_check CHECK (((content_sha256 IS NULL) OR (content_size_bytes = size_bytes))),
    CONSTRAINT storage_variants_digest_source_check CHECK (((digest_source IS NULL) OR (digest_source = ANY (ARRAY['write'::text, 'recheck'::text])))),
    CONSTRAINT storage_variants_fixity_digest_check CHECK (
CASE fixity_status
    WHEN 'verified'::text THEN (content_sha256 IS NOT NULL)
    WHEN 'mismatch'::text THEN (content_sha256 IS NOT NULL)
    WHEN 'unverifiable'::text THEN (content_sha256 IS NULL)
    ELSE true
END),
    CONSTRAINT storage_variants_fixity_status_check CHECK ((fixity_status = ANY (ARRAY['verified'::text, 'unverifiable'::text, 'mismatch'::text, 'missing'::text]))),
    CONSTRAINT storage_variants_generation_check CHECK ((generation >= 0)),
    CONSTRAINT storage_variants_size_bytes_check CHECK ((size_bytes >= 0))
);


--
-- Name: system_config; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.system_config (
    key text NOT NULL,
    value jsonb DEFAULT '{}'::jsonb NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL
);


--
-- Name: tag_follows; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.tag_follows (
    user_ref bigint NOT NULL,
    tag text NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT tag_follows_tag_length CHECK (((length(tag) > 0) AND (length(tag) <= 200)))
);


--
-- Name: team_closure; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.team_closure (
    ancestor_id uuid NOT NULL,
    descendant_id uuid NOT NULL,
    depth integer NOT NULL
);


--
-- Name: team_follows; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.team_follows (
    user_ref bigint NOT NULL,
    team_id uuid NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL
);


--
-- Name: team_memberships; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.team_memberships (
    team_id uuid NOT NULL,
    user_ref bigint NOT NULL,
    added_at timestamp with time zone DEFAULT now() NOT NULL,
    added_by_user_ref bigint
);


--
-- Name: team_parents; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.team_parents (
    child_id uuid NOT NULL,
    parent_id uuid NOT NULL,
    CONSTRAINT team_parents_check CHECK ((child_id <> parent_id))
);


--
-- Name: teams; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.teams (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    slug text NOT NULL,
    name text NOT NULL,
    description text DEFAULT ''::text NOT NULL,
    origin_server_id uuid,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    deleted_at timestamp with time zone,
    hero_asset_id uuid
);


--
-- Name: COLUMN teams.hero_asset_id; Type: COMMENT; Schema: public; Owner: -
--

COMMENT ON COLUMN public.teams.hero_asset_id IS 'The team''s chosen hero picture (#982): a pointer at an ordinary asset, NULL means fall back to the derived initials tile. Admissible only if the asset is sensitivity=''public'' AND its team_id is this team — validated at SELECTION by the write endpoint and RE-CHECKED AT RENDER, because an asset that qualifies today can be set to ''restricted'' tomorrow and must then drop out of the rail rather than linger. This narrows ADR 0088: a team hero is NOT gated per viewer, because a navigation strip that shows some teams'' pictures and not others depending on who is looking is noise rather than security. ON DELETE SET NULL so a hard-deleted asset reverts the team to its initials rather than dangling. Does NOT federate: a local asset id names something that exists only on this server (ADR 0083''s exclusion criterion, applied by analogy).';


--
-- Name: upload_receipts; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.upload_receipts (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    user_ref bigint NOT NULL,
    file_hash text NOT NULL,
    original_basename text,
    original_basename_source text NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    expires_at timestamp with time zone NOT NULL,
    CONSTRAINT upload_receipts_pkey PRIMARY KEY (id),
    CONSTRAINT upload_receipts_file_hash_fkey FOREIGN KEY (file_hash) REFERENCES public.storage_objects(hash) ON DELETE CASCADE,
    CONSTRAINT upload_receipts_basename_safe_check CHECK (((original_basename IS NULL) OR ((octet_length(original_basename) >= 1) AND (octet_length(original_basename) <= 255) AND (original_basename <> ALL (ARRAY['.'::text, '..'::text])) AND (strpos(original_basename, '/'::text) = 0) AND (strpos(original_basename, '\'::text) = 0) AND (original_basename !~ '[\x01-\x1f\x7f-\x9f\u061c\u200e\u200f\u202a-\u202e\u2066-\u2069]'::text)))),
    CONSTRAINT upload_receipts_expiry_check CHECK ((expires_at > created_at)),
    CONSTRAINT upload_receipts_known_check CHECK (((original_basename IS NULL) = (original_basename_source = 'unknown'::text))),
    CONSTRAINT upload_receipts_source_check CHECK ((original_basename_source = ANY (ARRAY['upload_request'::text, 'unknown'::text])))
);


--
-- Name: TABLE upload_receipts; Type: COMMENT; Schema: public; Owner: -
--

COMMENT ON TABLE public.upload_receipts IS 'One per successful POST /storage/objects (#1595): the uploading user, the exact hash and the base name that request carried. Consumed once by POST /assets inside its transaction (user and hash must match); expired rows are swept in bounded batches by later uploads. Never on storage_objects or storage_pins, which are shared by every upload of the same bytes.';


--
-- Name: upload_receipts_expires_at_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX upload_receipts_expires_at_idx ON public.upload_receipts USING btree (expires_at);


--
-- Name: upload_receipts_file_hash_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX upload_receipts_file_hash_idx ON public.upload_receipts USING btree (file_hash);


--
-- Name: user; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public."user" (
    ref bigint NOT NULL,
    username character varying(50),
    password character varying(255),
    fullname character varying(100),
    email character varying(100),
    usergroup bigint,
    last_active timestamp with time zone,
    account_expires timestamp with time zone,
    comments text,
    password_last_change timestamp with time zone,
    approved bigint DEFAULT 1 NOT NULL,
    lang character varying(11),
    created timestamp with time zone DEFAULT now(),
    password_reset_hash character varying(100),
    origin character varying(50),
    actor_uri text,
    signing_public_key_pem text,
    signing_private_key_enc bytea,
    encryption_public_key bytea,
    encryption_private_key_enc bytea,
    email_verified_at timestamp with time zone,
    failed_login_count integer DEFAULT 0 NOT NULL,
    lockout_until timestamp with time zone,
    CONSTRAINT user_approved_check CHECK ((approved = ANY (ARRAY[(0)::bigint, (1)::bigint, (2)::bigint, (3)::bigint])))
);


--
-- Name: federation_abuse_reports; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.federation_abuse_reports (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    reporter_user_ref bigint NOT NULL,
    target_kind text NOT NULL,
    target_id uuid NOT NULL,
    peer_id uuid NOT NULL,
    category text NOT NULL,
    note text,
    state text DEFAULT 'open'::text NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    decided_at timestamp with time zone,
    decided_by_user_ref bigint,
    CONSTRAINT federation_abuse_reports_pkey PRIMARY KEY (id),
    CONSTRAINT federation_abuse_reports_target_kind_check CHECK ((target_kind = ANY (ARRAY['received_post'::text, 'received_asset'::text]))),
    CONSTRAINT federation_abuse_reports_category_check CHECK ((category = ANY (ARRAY['spam'::text, 'harassment'::text, 'unsafe_content'::text, 'rights_violation'::text, 'other'::text]))),
    CONSTRAINT federation_abuse_reports_note_check CHECK (((note IS NULL) OR ((char_length(note) >= 1) AND (char_length(note) <= 1000)))),
    CONSTRAINT federation_abuse_reports_state_check CHECK ((state = ANY (ARRAY['open'::text, 'resolved'::text, 'dismissed'::text]))),
    CONSTRAINT federation_abuse_reports_decision_check CHECK (((state = 'open'::text) = (decided_at IS NULL)))
);


--
-- Name: federation_abuse_reports_open_key; Type: INDEX; Schema: public; Owner: -
--

CREATE UNIQUE INDEX federation_abuse_reports_open_key ON public.federation_abuse_reports USING btree (reporter_user_ref, target_kind, target_id) WHERE (state = 'open'::text);


--
-- Name: federation_abuse_reports_queue_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX federation_abuse_reports_queue_idx ON public.federation_abuse_reports USING btree (state, created_at DESC, id DESC);


--
-- Name: TABLE federation_abuse_reports; Type: COMMENT; Schema: public; Owner: -
--

COMMENT ON TABLE public.federation_abuse_reports IS '#73: local abuse reports by this instance''s users about received posts and assets, for this instance''s administrators only. Never sent to the peer. The target is the local received record by id (no content copied, no foreign key so the report outlives the record); the peer is derived from the record when reported. At most one open report per reporter and record. Removed with the reporter''s account.';


--
-- Name: user_blocks; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.user_blocks (
    blocker_user_ref bigint NOT NULL,
    blocked_user_ref bigint NOT NULL,
    reason text,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    origin_server_id uuid,
    CONSTRAINT user_blocks_check CHECK ((blocker_user_ref <> blocked_user_ref))
);


--
-- Name: user_capability_grants; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.user_capability_grants (
    user_ref bigint NOT NULL,
    capability_code text NOT NULL,
    granted_at timestamp with time zone DEFAULT now() NOT NULL,
    granted_by_user_ref bigint,
    note text DEFAULT ''::text NOT NULL,
    team_id uuid,
    expires_at timestamp with time zone,
    request_ref uuid
);


--
-- Name: user_capability_revokes; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.user_capability_revokes (
    user_ref bigint NOT NULL,
    capability_code text NOT NULL,
    revoked_at timestamp with time zone DEFAULT now() NOT NULL,
    revoked_by_user_ref bigint,
    note text DEFAULT ''::text NOT NULL,
    team_id uuid,
    expires_at timestamp with time zone
);


--
-- Name: user_follows; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.user_follows (
    follower_user_ref bigint NOT NULL,
    followee_user_ref bigint NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    origin_server_id uuid,
    CONSTRAINT user_follows_check CHECK ((follower_user_ref <> followee_user_ref))
);


--
-- Name: user_password_history; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.user_password_history (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    user_ref bigint NOT NULL,
    password_hash character varying(255) NOT NULL,
    changed_at timestamp with time zone DEFAULT now() NOT NULL,
    origin_server_id uuid
);


--
-- Name: user_preferences; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.user_preferences (
    user_ref bigint NOT NULL,
    notification_channels jsonb DEFAULT '{}'::jsonb NOT NULL,
    default_views jsonb DEFAULT '{}'::jsonb NOT NULL,
    origin_server_id uuid,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    email_cadence jsonb DEFAULT '{}'::jsonb NOT NULL,
    feed_filters jsonb DEFAULT '{}'::jsonb NOT NULL,
    browse_rail jsonb DEFAULT '{}'::jsonb NOT NULL,
    mature_content jsonb DEFAULT '{}'::jsonb NOT NULL
);


--
-- Name: user_profiles; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.user_profiles (
    user_ref bigint NOT NULL,
    display_name text,
    bio text DEFAULT ''::text NOT NULL,
    avatar_url text,
    location text DEFAULT ''::text NOT NULL,
    website_url text,
    social_links jsonb DEFAULT '{}'::jsonb NOT NULL,
    origin_server_id uuid,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    language text DEFAULT ''::text NOT NULL,
    theme text DEFAULT ''::text NOT NULL,
    hide_from_anonymous boolean DEFAULT false NOT NULL,
    CONSTRAINT user_profiles_theme_check CHECK ((theme = ANY (ARRAY[''::text, 'light'::text, 'dark'::text, 'system'::text])))
);


--
-- Name: user_ref_seq; Type: SEQUENCE; Schema: public; Owner: -
--

ALTER TABLE public."user" ALTER COLUMN ref ADD GENERATED BY DEFAULT AS IDENTITY (
    SEQUENCE NAME public.user_ref_seq
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1
);


--
-- Name: user_roles; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.user_roles (
    user_ref bigint NOT NULL,
    role_id uuid NOT NULL,
    assigned_at timestamp with time zone DEFAULT now() NOT NULL,
    assigned_by_user_ref bigint,
    team_id uuid
);


--
-- Name: user_totp; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.user_totp (
    user_ref bigint NOT NULL,
    secret_enc bytea NOT NULL,
    confirmed_at timestamp with time zone,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    last_used_at timestamp with time zone
);


--
-- Name: user_totp_recovery_code; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.user_totp_recovery_code (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    user_ref bigint NOT NULL,
    code_hash bytea NOT NULL,
    used_at timestamp with time zone,
    created_at timestamp with time zone DEFAULT now() NOT NULL
);


--
-- Name: workflow_audit; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.workflow_audit (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    resource_kind text NOT NULL,
    resource_id uuid NOT NULL,
    from_state_id uuid,
    to_state_id uuid NOT NULL,
    actor_user_ref bigint,
    note text DEFAULT ''::text NOT NULL,
    transitioned_at timestamp with time zone DEFAULT now() NOT NULL
);


--
-- Name: workflow_states; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.workflow_states (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    domain text NOT NULL,
    code text NOT NULL,
    label text NOT NULL,
    sort_order integer DEFAULT 0 NOT NULL,
    is_initial boolean DEFAULT false NOT NULL,
    is_terminal boolean DEFAULT false NOT NULL,
    visible_by_default boolean DEFAULT true NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    icon text DEFAULT ''::text NOT NULL,
    color text DEFAULT ''::text NOT NULL,
    requires_note boolean DEFAULT false NOT NULL
);


--
-- Name: workflow_transitions; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.workflow_transitions (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    from_state_id uuid,
    to_state_id uuid NOT NULL,
    required_capability text,
    requires_team_scope boolean DEFAULT false NOT NULL
);


--
-- Name: activities activities_activity_uri_key; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.activities
    ADD CONSTRAINT activities_activity_uri_key UNIQUE (activity_uri);


--
-- Name: activities activities_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.activities
    ADD CONSTRAINT activities_pkey PRIMARY KEY (id);


--
-- Name: ai_provider_call ai_provider_call_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.ai_provider_call
    ADD CONSTRAINT ai_provider_call_pkey PRIMARY KEY (id);


--
-- Name: api_tokens api_tokens_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.api_tokens
    ADD CONSTRAINT api_tokens_pkey PRIMARY KEY (id);


--
-- Name: api_tokens api_tokens_token_hash_key; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.api_tokens
    ADD CONSTRAINT api_tokens_token_hash_key UNIQUE (token_hash);


--
-- Name: asset_alternates asset_alternates_asset_id_label_key; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.asset_alternates
    ADD CONSTRAINT asset_alternates_asset_id_label_key UNIQUE (asset_id, label);


--
-- Name: asset_alternates asset_alternates_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.asset_alternates
    ADD CONSTRAINT asset_alternates_pkey PRIMARY KEY (id);


--
-- Name: asset_companions asset_companions_asset_id_companion_path_key; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.asset_companions
    ADD CONSTRAINT asset_companions_asset_id_companion_path_key UNIQUE (asset_id, companion_path);


--
-- Name: asset_companions asset_companions_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.asset_companions
    ADD CONSTRAINT asset_companions_pkey PRIMARY KEY (id);


--
-- Name: asset_embedding_d768 asset_embedding_d768_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.asset_embedding_d768
    ADD CONSTRAINT asset_embedding_d768_pkey PRIMARY KEY (asset_id, provider, model, modality);


--
-- Name: asset_field_value_history asset_field_value_history_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.asset_field_value_history
    ADD CONSTRAINT asset_field_value_history_pkey PRIMARY KEY (id);


--
-- Name: asset_field_value asset_field_value_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.asset_field_value
    ADD CONSTRAINT asset_field_value_pkey PRIMARY KEY (asset_id, field_id);


--
-- Name: asset_subtitle_tracks asset_subtitle_tracks_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.asset_subtitle_tracks
    ADD CONSTRAINT asset_subtitle_tracks_pkey PRIMARY KEY (asset_id, lang);


--
-- Name: asset_tag asset_tag_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.asset_tag
    ADD CONSTRAINT asset_tag_pkey PRIMARY KEY (asset_id, tag);


--
-- Name: asset_type_acls asset_type_acls_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.asset_type_acls
    ADD CONSTRAINT asset_type_acls_pkey PRIMARY KEY (asset_type_ref, principal_type, principal_id, permission);


--
-- Name: asset_visual_embedding asset_visual_embedding_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.asset_visual_embedding
    ADD CONSTRAINT asset_visual_embedding_pkey PRIMARY KEY (asset_id);


--
-- Name: assets assets_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.assets
    ADD CONSTRAINT assets_pkey PRIMARY KEY (id);


--
-- Name: audit_events audit_events_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.audit_events
    ADD CONSTRAINT audit_events_pkey PRIMARY KEY (id);


--
-- Name: audit_retention_policy audit_retention_policy_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.audit_retention_policy
    ADD CONSTRAINT audit_retention_policy_pkey PRIMARY KEY (category);


--
-- Name: brush_pack_stamps brush_pack_stamps_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.brush_pack_stamps
    ADD CONSTRAINT brush_pack_stamps_pkey PRIMARY KEY (id);


--
-- Name: brush_packs brush_packs_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.brush_packs
    ADD CONSTRAINT brush_packs_pkey PRIMARY KEY (id);


--
-- Name: capabilities capabilities_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.capabilities
    ADD CONSTRAINT capabilities_pkey PRIMARY KEY (code);


--
-- Name: collection_acls collection_acls_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.collection_acls
    ADD CONSTRAINT collection_acls_pkey PRIMARY KEY (collection_id, principal_type, principal_id, permission);


--
-- Name: collection_field_value_history collection_field_value_history_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.collection_field_value_history
    ADD CONSTRAINT collection_field_value_history_pkey PRIMARY KEY (id);


--
-- Name: collection_field_value collection_field_value_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.collection_field_value
    ADD CONSTRAINT collection_field_value_pkey PRIMARY KEY (collection_id, field_id);


--
-- Name: collection_posts collection_posts_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.collection_posts
    ADD CONSTRAINT collection_posts_pkey PRIMARY KEY (collection_id, post_id);


--
-- Name: collection_resources collection_resources_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.collection_resources
    ADD CONSTRAINT collection_resources_pkey PRIMARY KEY (collection_id, asset_id);


--
-- Name: collections collections_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.collections
    ADD CONSTRAINT collections_pkey PRIMARY KEY (id);


--
-- Name: comments comments_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.comments
    ADD CONSTRAINT comments_pkey PRIMARY KEY (id);


--
-- Name: creative_lineage creative_lineage_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.creative_lineage
    ADD CONSTRAINT creative_lineage_pkey PRIMARY KEY (derivative_asset_id);


--
-- Name: digest_queue digest_queue_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.digest_queue
    ADD CONSTRAINT digest_queue_pkey PRIMARY KEY (id);


--
-- Name: direct_messages direct_messages_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.direct_messages
    ADD CONSTRAINT direct_messages_pkey PRIMARY KEY (id);


--
-- Name: email_template email_template_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.email_template
    ADD CONSTRAINT email_template_pkey PRIMARY KEY (template_name, part);


--
-- Name: email_verification_token email_verification_token_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.email_verification_token
    ADD CONSTRAINT email_verification_token_pkey PRIMARY KEY (id);


--
-- Name: email_verification_token email_verification_token_token_hash_key; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.email_verification_token
    ADD CONSTRAINT email_verification_token_token_hash_key UNIQUE (token_hash);


--
-- Name: extraction_failure extraction_failure_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.extraction_failure
    ADD CONSTRAINT extraction_failure_pkey PRIMARY KEY (id);


--
-- Name: featured_items featured_items_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.featured_items
    ADD CONSTRAINT featured_items_pkey PRIMARY KEY (id);


--
-- Name: featured_items featured_items_placement_unique; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.featured_items
    ADD CONSTRAINT featured_items_placement_unique UNIQUE NULLS NOT DISTINCT (subject_kind, subject_id, scope, team_id, band_id);


--
-- Name: federation_directories federation_directories_directory_url_key; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.federation_directories
    ADD CONSTRAINT federation_directories_directory_url_key UNIQUE (directory_url);


--
-- Name: federation_directories federation_directories_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.federation_directories
    ADD CONSTRAINT federation_directories_pkey PRIMARY KEY (id);


--
-- Name: federation_directory_entries federation_directory_entries_directory_id_instance_url_key; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.federation_directory_entries
    ADD CONSTRAINT federation_directory_entries_directory_id_instance_url_key UNIQUE (directory_id, instance_url);


--
-- Name: federation_directory_entries federation_directory_entries_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.federation_directory_entries
    ADD CONSTRAINT federation_directory_entries_pkey PRIMARY KEY (id);


--
-- Name: federation_dispatch_state federation_dispatch_state_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.federation_dispatch_state
    ADD CONSTRAINT federation_dispatch_state_pkey PRIMARY KEY (id);


--
-- Name: federation_dispatch_work federation_dispatch_work_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.federation_dispatch_work
    ADD CONSTRAINT federation_dispatch_work_pkey PRIMARY KEY (activity_id);


--
-- Name: federation_field_mapping_approvals federation_field_mapping_approvals_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.federation_field_mapping_approvals
    ADD CONSTRAINT federation_field_mapping_approvals_pkey PRIMARY KEY (id);


--
-- Name: federation_field_mapping_approvals federation_field_mapping_approvals_predecessor_key; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.federation_field_mapping_approvals
    ADD CONSTRAINT federation_field_mapping_approvals_predecessor_key UNIQUE (predecessor_id);


--
-- Name: federation_field_mapping_approvals federation_field_mapping_approvals_scope_key; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.federation_field_mapping_approvals
    ADD CONSTRAINT federation_field_mapping_approvals_scope_key UNIQUE (id, peer_id, field_code);


--
-- Name: federation_field_send_state federation_field_send_state_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.federation_field_send_state
    ADD CONSTRAINT federation_field_send_state_pkey PRIMARY KEY (asset_id);


--
-- Name: federation_field_value_sharing federation_field_value_sharing_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.federation_field_value_sharing
    ADD CONSTRAINT federation_field_value_sharing_pkey PRIMARY KEY (field_id);


--
-- Name: federation_field_work federation_field_work_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.federation_field_work
    ADD CONSTRAINT federation_field_work_pkey PRIMARY KEY (id);


--
-- Name: federation_inbox federation_inbox_activity_uri_key; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.federation_inbox
    ADD CONSTRAINT federation_inbox_activity_uri_key UNIQUE (activity_uri);


--
-- Name: federation_inbox federation_inbox_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.federation_inbox
    ADD CONSTRAINT federation_inbox_pkey PRIMARY KEY (id);


--
-- Name: federation_metadata_work federation_metadata_work_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.federation_metadata_work
    ADD CONSTRAINT federation_metadata_work_pkey PRIMARY KEY (id);


--
-- Name: federation_origin_fixity_cutoff federation_origin_fixity_cutoff_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.federation_origin_fixity_cutoff
    ADD CONSTRAINT federation_origin_fixity_cutoff_pkey PRIMARY KEY (singleton);


--
-- Name: federation_origin_fixity_work federation_origin_fixity_work_activity_key; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.federation_origin_fixity_work
    ADD CONSTRAINT federation_origin_fixity_work_activity_key UNIQUE (activity_id);


--
-- Name: federation_origin_fixity_work federation_origin_fixity_work_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.federation_origin_fixity_work
    ADD CONSTRAINT federation_origin_fixity_work_pkey PRIMARY KEY (preservation_event_id, peer_id);


--
-- Name: federation_outbox federation_outbox_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.federation_outbox
    ADD CONSTRAINT federation_outbox_pkey PRIMARY KEY (id);


--
-- Name: federation_peer_suggestions federation_peer_suggestions_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.federation_peer_suggestions
    ADD CONSTRAINT federation_peer_suggestions_pkey PRIMARY KEY (id);


--
-- Name: federation_peer_suggestions federation_peer_suggestions_source_peer_id_suggested_url_key; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.federation_peer_suggestions
    ADD CONSTRAINT federation_peer_suggestions_source_peer_id_suggested_url_key UNIQUE (source_peer_id, suggested_url);


--
-- Name: federation_peers federation_peers_instance_url_key; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.federation_peers
    ADD CONSTRAINT federation_peers_instance_url_key UNIQUE (instance_url);


--
-- Name: federation_peers federation_peers_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.federation_peers
    ADD CONSTRAINT federation_peers_pkey PRIMARY KEY (id);


--
-- Name: federation_policy_work federation_policy_work_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.federation_policy_work
    ADD CONSTRAINT federation_policy_work_pkey PRIMARY KEY (id);


--
-- Name: federation_received_asset_metadata federation_received_asset_metadata_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.federation_received_asset_metadata
    ADD CONSTRAINT federation_received_asset_metadata_pkey PRIMARY KEY (revision_id);


--
-- Name: federation_received_asset_revisions federation_received_asset_revisions_activity_key; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.federation_received_asset_revisions
    ADD CONSTRAINT federation_received_asset_revisions_activity_key UNIQUE (peer_id, activity_uri);


--
-- Name: federation_received_asset_revisions federation_received_asset_revisions_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.federation_received_asset_revisions
    ADD CONSTRAINT federation_received_asset_revisions_pkey PRIMARY KEY (id);


--
-- Name: federation_remote_actors federation_remote_actors_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.federation_remote_actors
    ADD CONSTRAINT federation_remote_actors_pkey PRIMARY KEY (actor_uri);


--
-- Name: federation_remote_comment_edits federation_remote_comment_edits_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.federation_remote_comment_edits
    ADD CONSTRAINT federation_remote_comment_edits_pkey PRIMARY KEY (comment_id);


--
-- Name: federation_remote_comment_pending_edits federation_remote_comment_pending_edits_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.federation_remote_comment_pending_edits
    ADD CONSTRAINT federation_remote_comment_pending_edits_pkey PRIMARY KEY (peer_id, actor_uri, create_activity_uri);


--
-- Name: federation_remote_comment_tombstones federation_remote_comment_tombstones_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.federation_remote_comment_tombstones
    ADD CONSTRAINT federation_remote_comment_tombstones_pkey PRIMARY KEY (peer_id, actor_uri, create_activity_uri);


--
-- Name: federation_remote_encryption_key_lists federation_remote_encryption_key_lists_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.federation_remote_encryption_key_lists
    ADD CONSTRAINT federation_remote_encryption_key_lists_pkey PRIMARY KEY (actor_uri, key_lifetime);


--
-- Name: federation_remote_encryption_key_observations federation_remote_encryption_key_observations_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.federation_remote_encryption_key_observations
    ADD CONSTRAINT federation_remote_encryption_key_observations_pkey PRIMARY KEY (actor_uri, key_lifetime, version);


--
-- Name: federation_remote_likes federation_remote_likes_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.federation_remote_likes
    ADD CONSTRAINT federation_remote_likes_pkey PRIMARY KEY (peer_id, actor_uri, activity_uri);


--
-- Name: federation_share_dispatch_unsupported federation_share_dispatch_unsupported_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.federation_share_dispatch_unsupported
    ADD CONSTRAINT federation_share_dispatch_unsupported_pkey PRIMARY KEY (activity_id);


--
-- Name: federation_share_policies federation_share_policies_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.federation_share_policies
    ADD CONSTRAINT federation_share_policies_pkey PRIMARY KEY (id);


--
-- Name: federation_share_policy_criteria federation_share_policy_criteria_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.federation_share_policy_criteria
    ADD CONSTRAINT federation_share_policy_criteria_pkey PRIMARY KEY (id);


--
-- Name: federation_share_policy_criteria federation_share_policy_criteria_position_key; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.federation_share_policy_criteria
    ADD CONSTRAINT federation_share_policy_criteria_position_key UNIQUE (policy_id, mode, "position");


--
-- Name: federation_share_policy_exclusions federation_share_policy_exclusions_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.federation_share_policy_exclusions
    ADD CONSTRAINT federation_share_policy_exclusions_pkey PRIMARY KEY (policy_id, object_kind, object_id);


--
-- Name: federation_share_policy_links federation_share_policy_links_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.federation_share_policy_links
    ADD CONSTRAINT federation_share_policy_links_pkey PRIMARY KEY (share_id, policy_id);


--
-- Name: federation_shares federation_shares_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.federation_shares
    ADD CONSTRAINT federation_shares_pkey PRIMARY KEY (id);


--
-- Name: federation_user_keys federation_user_keys_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.federation_user_keys
    ADD CONSTRAINT federation_user_keys_pkey PRIMARY KEY (user_ref, version);


--
-- Name: field_default_override field_default_override_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.field_default_override
    ADD CONSTRAINT field_default_override_pkey PRIMARY KEY (field_id, team_id);


--
-- Name: field_definition field_definition_code_key; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.field_definition
    ADD CONSTRAINT field_definition_code_key UNIQUE (code);


--
-- Name: field_definition field_definition_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.field_definition
    ADD CONSTRAINT field_definition_pkey PRIMARY KEY (id);


--
-- Name: goose_db_version goose_db_version_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.goose_db_version
    ADD CONSTRAINT goose_db_version_pkey PRIMARY KEY (id);


--
-- Name: jobs jobs_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.jobs
    ADD CONSTRAINT jobs_pkey PRIMARY KEY (id);


--
-- Name: likes likes_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.likes
    ADD CONSTRAINT likes_pkey PRIMARY KEY (id);


--
-- Name: mcp_server_registration mcp_server_registration_name_key; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.mcp_server_registration
    ADD CONSTRAINT mcp_server_registration_name_key UNIQUE (name);


--
-- Name: mcp_server_registration mcp_server_registration_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.mcp_server_registration
    ADD CONSTRAINT mcp_server_registration_pkey PRIMARY KEY (id);


--
-- Name: mcp_server_tool_grant mcp_server_tool_grant_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.mcp_server_tool_grant
    ADD CONSTRAINT mcp_server_tool_grant_pkey PRIMARY KEY (server_id, tool_name);


--
-- Name: metadata_backfill_run metadata_backfill_run_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.metadata_backfill_run
    ADD CONSTRAINT metadata_backfill_run_pkey PRIMARY KEY (id);


--
-- Name: metadata_batch_preview metadata_batch_preview_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.metadata_batch_preview
    ADD CONSTRAINT metadata_batch_preview_pkey PRIMARY KEY (id);


--
-- Name: metadata_batch_preview metadata_batch_preview_token_hash_key; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.metadata_batch_preview
    ADD CONSTRAINT metadata_batch_preview_token_hash_key UNIQUE (token_hash);


--
-- Name: notifications notifications_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.notifications
    ADD CONSTRAINT notifications_pkey PRIMARY KEY (id);


--
-- Name: post_acls post_acls_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.post_acls
    ADD CONSTRAINT post_acls_pkey PRIMARY KEY (post_id, principal_type, principal_id, permission);


--
-- Name: post_assets post_assets_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.post_assets
    ADD CONSTRAINT post_assets_pkey PRIMARY KEY (post_id, asset_id);


--
-- Name: post_tags post_tags_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.post_tags
    ADD CONSTRAINT post_tags_pkey PRIMARY KEY (post_id, tag);


--
-- Name: posts posts_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.posts
    ADD CONSTRAINT posts_pkey PRIMARY KEY (id);


--
-- Name: promo_bands promo_bands_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.promo_bands
    ADD CONSTRAINT promo_bands_pkey PRIMARY KEY (id);


--
-- Name: resource_request resource_request_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.resource_request
    ADD CONSTRAINT resource_request_pkey PRIMARY KEY (id);


--
-- Name: asset_types resource_type_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.asset_types
    ADD CONSTRAINT resource_type_pkey PRIMARY KEY (ref);


--
-- Name: role_capabilities role_capabilities_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.role_capabilities
    ADD CONSTRAINT role_capabilities_pkey PRIMARY KEY (role_id, capability_code);


--
-- Name: roles roles_name_key; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.roles
    ADD CONSTRAINT roles_name_key UNIQUE (name);


--
-- Name: roles roles_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.roles
    ADD CONSTRAINT roles_pkey PRIMARY KEY (id);


--
-- Name: saved_search saved_search_owner_user_ref_name_key; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.saved_search
    ADD CONSTRAINT saved_search_owner_user_ref_name_key UNIQUE (owner_user_ref, name);


--
-- Name: saved_search saved_search_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.saved_search
    ADD CONSTRAINT saved_search_pkey PRIMARY KEY (id);


--
-- Name: scheduled_actions scheduled_actions_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.scheduled_actions
    ADD CONSTRAINT scheduled_actions_pkey PRIMARY KEY (id);


--
-- Name: search_feedback search_feedback_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.search_feedback
    ADD CONSTRAINT search_feedback_pkey PRIMARY KEY (id);


--
-- Name: search_feedback search_feedback_user_ref_hit_asset_id_query_hash_key; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.search_feedback
    ADD CONSTRAINT search_feedback_user_ref_hit_asset_id_query_hash_key UNIQUE (user_ref, hit_asset_id, query_hash);


--
-- Name: search_reindex_run search_reindex_run_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.search_reindex_run
    ADD CONSTRAINT search_reindex_run_pkey PRIMARY KEY (id);


--
-- Name: search_visual_backfill_run search_visual_backfill_run_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.search_visual_backfill_run
    ADD CONSTRAINT search_visual_backfill_run_pkey PRIMARY KEY (id);


--
-- Name: sessions sessions_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.sessions
    ADD CONSTRAINT sessions_pkey PRIMARY KEY (id);


--
-- Name: sessions sessions_token_hash_key; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.sessions
    ADD CONSTRAINT sessions_token_hash_key UNIQUE (token_hash);


--
-- Name: site_text site_text_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.site_text
    ADD CONSTRAINT site_text_pkey PRIMARY KEY (key, language);


--
-- Name: storage_format_identifications storage_format_identifications_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.storage_format_identifications
    ADD CONSTRAINT storage_format_identifications_pkey PRIMARY KEY (id);


--
-- Name: storage_objects storage_objects_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.storage_objects
    ADD CONSTRAINT storage_objects_pkey PRIMARY KEY (hash);


--
-- Name: storage_pins storage_pins_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.storage_pins
    ADD CONSTRAINT storage_pins_pkey PRIMARY KEY (object_hash, pin_subject_type, pin_subject_id);


--
-- Name: storage_sweep_findings storage_sweep_findings_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.storage_sweep_findings
    ADD CONSTRAINT storage_sweep_findings_pkey PRIMARY KEY (id);


--
-- Name: storage_sweep_runs storage_sweep_runs_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.storage_sweep_runs
    ADD CONSTRAINT storage_sweep_runs_pkey PRIMARY KEY (id);


--
-- Name: storage_variants storage_variants_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.storage_variants
    ADD CONSTRAINT storage_variants_pkey PRIMARY KEY (object_hash, variant_key);


--
-- Name: system_config system_config_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.system_config
    ADD CONSTRAINT system_config_pkey PRIMARY KEY (key);


--
-- Name: tag_follows tag_follows_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.tag_follows
    ADD CONSTRAINT tag_follows_pkey PRIMARY KEY (user_ref, tag);


--
-- Name: team_closure team_closure_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.team_closure
    ADD CONSTRAINT team_closure_pkey PRIMARY KEY (ancestor_id, descendant_id);


--
-- Name: team_follows team_follows_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.team_follows
    ADD CONSTRAINT team_follows_pkey PRIMARY KEY (user_ref, team_id);


--
-- Name: team_memberships team_memberships_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.team_memberships
    ADD CONSTRAINT team_memberships_pkey PRIMARY KEY (team_id, user_ref);


--
-- Name: team_parents team_parents_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.team_parents
    ADD CONSTRAINT team_parents_pkey PRIMARY KEY (child_id, parent_id);


--
-- Name: teams teams_origin_server_id_slug_key; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.teams
    ADD CONSTRAINT teams_origin_server_id_slug_key UNIQUE NULLS NOT DISTINCT (origin_server_id, slug);


--
-- Name: teams teams_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.teams
    ADD CONSTRAINT teams_pkey PRIMARY KEY (id);


--
-- Name: user_blocks user_blocks_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.user_blocks
    ADD CONSTRAINT user_blocks_pkey PRIMARY KEY (blocker_user_ref, blocked_user_ref);


--
-- Name: user_capability_grants user_capability_grants_unique; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.user_capability_grants
    ADD CONSTRAINT user_capability_grants_unique UNIQUE NULLS NOT DISTINCT (user_ref, capability_code, team_id);


--
-- Name: user_capability_revokes user_capability_revokes_unique; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.user_capability_revokes
    ADD CONSTRAINT user_capability_revokes_unique UNIQUE NULLS NOT DISTINCT (user_ref, capability_code, team_id);


--
-- Name: user_follows user_follows_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.user_follows
    ADD CONSTRAINT user_follows_pkey PRIMARY KEY (follower_user_ref, followee_user_ref);


--
-- Name: user_password_history user_password_history_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.user_password_history
    ADD CONSTRAINT user_password_history_pkey PRIMARY KEY (id);


--
-- Name: user user_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public."user"
    ADD CONSTRAINT user_pkey PRIMARY KEY (ref);


--
-- Name: user_preferences user_preferences_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.user_preferences
    ADD CONSTRAINT user_preferences_pkey PRIMARY KEY (user_ref);


--
-- Name: user_profiles user_profiles_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.user_profiles
    ADD CONSTRAINT user_profiles_pkey PRIMARY KEY (user_ref);


--
-- Name: user_roles user_roles_unique; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.user_roles
    ADD CONSTRAINT user_roles_unique UNIQUE NULLS NOT DISTINCT (user_ref, role_id, team_id);


--
-- Name: user_totp user_totp_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.user_totp
    ADD CONSTRAINT user_totp_pkey PRIMARY KEY (user_ref);


--
-- Name: user_totp_recovery_code user_totp_recovery_code_code_hash_key; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.user_totp_recovery_code
    ADD CONSTRAINT user_totp_recovery_code_code_hash_key UNIQUE (code_hash);


--
-- Name: user_totp_recovery_code user_totp_recovery_code_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.user_totp_recovery_code
    ADD CONSTRAINT user_totp_recovery_code_pkey PRIMARY KEY (id);


--
-- Name: workflow_audit workflow_audit_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.workflow_audit
    ADD CONSTRAINT workflow_audit_pkey PRIMARY KEY (id);


--
-- Name: workflow_states workflow_states_domain_code_key; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.workflow_states
    ADD CONSTRAINT workflow_states_domain_code_key UNIQUE (domain, code);


--
-- Name: workflow_states workflow_states_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.workflow_states
    ADD CONSTRAINT workflow_states_pkey PRIMARY KEY (id);


--
-- Name: workflow_transitions workflow_transitions_from_state_id_to_state_id_key; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.workflow_transitions
    ADD CONSTRAINT workflow_transitions_from_state_id_to_state_id_key UNIQUE NULLS NOT DISTINCT (from_state_id, to_state_id);


--
-- Name: workflow_transitions workflow_transitions_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.workflow_transitions
    ADD CONSTRAINT workflow_transitions_pkey PRIMARY KEY (id);


--
-- Name: activities_actor_outbox_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX activities_actor_outbox_idx ON public.activities USING btree (actor_user_ref, published_at DESC, id DESC) WHERE ((source = 'local'::text) AND (actor_user_ref IS NOT NULL));


--
-- Name: activities_object_recent_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX activities_object_recent_idx ON public.activities USING btree (object_kind, object_local_id, published_at DESC) WHERE ((object_kind IS NOT NULL) AND (object_local_id IS NOT NULL));


--
-- Name: activities_source_recent_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX activities_source_recent_idx ON public.activities USING btree (source, published_at DESC) WHERE (source <> 'local'::text);


--
-- Name: activities_type_recent_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX activities_type_recent_idx ON public.activities USING btree (activity_type, published_at DESC);


--
-- Name: afvh_asset_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX afvh_asset_idx ON public.asset_field_value_history USING btree (asset_id, changed_at DESC);


--
-- Name: afvh_field_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX afvh_field_idx ON public.asset_field_value_history USING btree (field_id, changed_at DESC);


--
-- Name: api_tokens__active_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX api_tokens__active_idx ON public.api_tokens USING btree (token_hash) WHERE (revoked_at IS NULL);


--
-- Name: api_tokens__user_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX api_tokens__user_idx ON public.api_tokens USING btree (user_ref);


--
-- Name: asset_alternates__asset_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX asset_alternates__asset_idx ON public.asset_alternates USING btree (asset_id);


--
-- Name: asset_alternates__hash_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX asset_alternates__hash_idx ON public.asset_alternates USING btree (object_hash);


--
-- Name: asset_alternates__kind_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX asset_alternates__kind_idx ON public.asset_alternates USING btree (asset_id, kind);


--
-- Name: asset_companions__asset_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX asset_companions__asset_idx ON public.asset_companions USING btree (asset_id);


--
-- Name: asset_companions__hash_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX asset_companions__hash_idx ON public.asset_companions USING btree (object_hash);


--
-- Name: asset_field_value_asset_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX asset_field_value_asset_idx ON public.asset_field_value USING btree (asset_id);


--
-- Name: asset_field_value_date_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX asset_field_value_date_idx ON public.asset_field_value USING btree (field_id, value_date) WHERE (value_date IS NOT NULL);


--
-- Name: asset_field_value_field_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX asset_field_value_field_idx ON public.asset_field_value USING btree (field_id);


--
-- Name: asset_field_value_num_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX asset_field_value_num_idx ON public.asset_field_value USING btree (field_id, value_num) WHERE (value_num IS NOT NULL);


--
-- Name: asset_field_value_options_gin; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX asset_field_value_options_gin ON public.asset_field_value USING gin (value_options) WHERE (value_options IS NOT NULL);


--
-- Name: asset_field_value_ref_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX asset_field_value_ref_idx ON public.asset_field_value USING btree (value_ref) WHERE (value_ref IS NOT NULL);


--
-- Name: asset_field_value_text_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX asset_field_value_text_idx ON public.asset_field_value USING btree (field_id, value_text) WHERE (value_text IS NOT NULL);


--
-- Name: asset_tag_tag_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX asset_tag_tag_idx ON public.asset_tag USING btree (tag);


--
-- Name: asset_type_acls_expires_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX asset_type_acls_expires_idx ON public.asset_type_acls USING btree (expires_at) WHERE (expires_at IS NOT NULL);


--
-- Name: asset_type_acls_principal_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX asset_type_acls_principal_idx ON public.asset_type_acls USING btree (principal_type, principal_id);


--
-- Name: assets_ai_provenance_declared_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX assets_ai_provenance_declared_idx ON public.assets USING btree (ai_provenance) WHERE (ai_provenance = ANY (ARRAY['assisted'::text, 'generated'::text]));


--
-- Name: assets_created_at_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX assets_created_at_idx ON public.assets USING btree (created_at DESC) WHERE (deleted_at IS NULL);


--
-- Name: assets_deleted_at_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX assets_deleted_at_idx ON public.assets USING btree (deleted_at) WHERE (deleted_at IS NOT NULL);


--
-- Name: assets_file_hash_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX assets_file_hash_idx ON public.assets USING btree (file_hash) WHERE (file_hash IS NOT NULL);


--
-- Name: assets_mature_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX assets_mature_idx ON public.assets USING btree (id) WHERE mature;


--
-- Name: assets_metadata_gin; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX assets_metadata_gin ON public.assets USING gin (metadata);


--
-- Name: assets_owner_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX assets_owner_idx ON public.assets USING btree (owner_user_ref) WHERE ((deleted_at IS NULL) AND (owner_user_ref IS NOT NULL));


--
-- Name: assets_processing_status_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX assets_processing_status_idx ON public.assets USING btree (processing_status) WHERE (processing_status <> 'ready'::text);


--
-- Name: assets_search_text_gin; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX assets_search_text_gin ON public.assets USING gin (search_text) WHERE (deleted_at IS NULL);


--
-- Name: assets_state_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX assets_state_idx ON public.assets USING btree (state_id) WHERE (state_id IS NOT NULL);


--
-- Name: assets_status_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX assets_status_idx ON public.assets USING btree (status) WHERE (deleted_at IS NULL);


--
-- Name: assets_team_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX assets_team_idx ON public.assets USING btree (team_id) WHERE (team_id IS NOT NULL);


--
-- Name: assets_title_trgm; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX assets_title_trgm ON public.assets USING gin (title public.gin_trgm_ops) WHERE ((deleted_at IS NULL) AND (title <> ''::text));


--
-- Name: assets_type_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX assets_type_idx ON public.assets USING btree (asset_type) WHERE (deleted_at IS NULL);


--
-- Name: audit_events__actor_time_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX audit_events__actor_time_idx ON public.audit_events USING btree (actor_user_ref, occurred_at DESC) WHERE (actor_user_ref IS NOT NULL);


--
-- Name: audit_events__subject_time_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX audit_events__subject_time_idx ON public.audit_events USING btree (subject_user_ref, occurred_at DESC) WHERE (subject_user_ref IS NOT NULL);


--
-- Name: audit_events__type_time_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX audit_events__type_time_idx ON public.audit_events USING btree (event_type, occurred_at DESC);


--
-- Name: audit_events_retention_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX audit_events_retention_idx ON public.audit_events USING btree (category, occurred_at) WHERE (legal_hold = false);


--
-- Name: brush_pack_stamps_pack_abr_uniq; Type: INDEX; Schema: public; Owner: -
--

CREATE UNIQUE INDEX brush_pack_stamps_pack_abr_uniq ON public.brush_pack_stamps USING btree (pack_id, abr_id) WHERE (abr_id IS NOT NULL);


--
-- Name: brush_pack_stamps_pack_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX brush_pack_stamps_pack_idx ON public.brush_pack_stamps USING btree (pack_id);


--
-- Name: brush_packs_owner_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX brush_packs_owner_idx ON public.brush_packs USING btree (owner_user_ref);


--
-- Name: cfvh_collection_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX cfvh_collection_idx ON public.collection_field_value_history USING btree (collection_id, changed_at DESC);


--
-- Name: cfvh_field_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX cfvh_field_idx ON public.collection_field_value_history USING btree (field_id, changed_at DESC);


--
-- Name: collection_acls_expires_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX collection_acls_expires_idx ON public.collection_acls USING btree (expires_at) WHERE (expires_at IS NOT NULL);


--
-- Name: collection_acls_principal_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX collection_acls_principal_idx ON public.collection_acls USING btree (principal_type, principal_id);


--
-- Name: collection_posts_expires_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX collection_posts_expires_idx ON public.collection_posts USING btree (expires_at) WHERE (expires_at IS NOT NULL);


--
-- Name: collection_posts_post_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX collection_posts_post_idx ON public.collection_posts USING btree (post_id);


--
-- Name: collection_posts_sort_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX collection_posts_sort_idx ON public.collection_posts USING btree (collection_id, sort_order, added_at);


--
-- Name: collection_resources_asset_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX collection_resources_asset_idx ON public.collection_resources USING btree (asset_id);


--
-- Name: collection_resources_expires_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX collection_resources_expires_idx ON public.collection_resources USING btree (expires_at) WHERE (expires_at IS NOT NULL);


--
-- Name: collection_resources_sort_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX collection_resources_sort_idx ON public.collection_resources USING btree (collection_id, sort_order);


--
-- Name: collections_cover_asset_id_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX collections_cover_asset_id_idx ON public.collections USING btree (cover_asset_id) WHERE (cover_asset_id IS NOT NULL);


--
-- Name: collections_created_at_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX collections_created_at_idx ON public.collections USING btree (created_at DESC);


--
-- Name: collections_deleted_at_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX collections_deleted_at_idx ON public.collections USING btree (deleted_at) WHERE (deleted_at IS NOT NULL);


--
-- Name: collections_expires_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX collections_expires_idx ON public.collections USING btree (expires_at) WHERE (expires_at IS NOT NULL);


--
-- Name: collections_featured_cover_asset_id_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX collections_featured_cover_asset_id_idx ON public.collections USING btree (featured_cover_asset_id) WHERE (featured_cover_asset_id IS NOT NULL);


--
-- Name: collections_name_trgm; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX collections_name_trgm ON public.collections USING gin (name public.gin_trgm_ops) WHERE (name <> ''::text);


--
-- Name: collections_owner_active_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX collections_owner_active_idx ON public.collections USING btree (owner_user_ref) WHERE (deleted_at IS NULL);


--
-- Name: collections_owner_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX collections_owner_idx ON public.collections USING btree (owner_user_ref);


--
-- Name: collections_search_text_gin; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX collections_search_text_gin ON public.collections USING gin (search_text);


--
-- Name: collections_visibility_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX collections_visibility_idx ON public.collections USING btree (visibility);


--
-- Name: comments_activity_uri_uniq_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE UNIQUE INDEX comments_activity_uri_uniq_idx ON public.comments USING btree (activity_uri) WHERE (activity_uri IS NOT NULL);


--
-- Name: comments_annotation_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX comments_annotation_idx ON public.comments USING btree (target_kind, target_id, annotation_type) WHERE ((annotation_type IS NOT NULL) AND (deleted_at IS NULL));


--
-- Name: comments_author_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX comments_author_idx ON public.comments USING btree (author_user_ref, created_at DESC) WHERE (deleted_at IS NULL);


--
-- Name: comments_parent_id_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX comments_parent_id_idx ON public.comments USING btree (parent_id) WHERE ((parent_id IS NOT NULL) AND (deleted_at IS NULL));


--
-- Name: comments_peer_id_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX comments_peer_id_idx ON public.comments USING btree (peer_id) WHERE (peer_id IS NOT NULL);


--
-- Name: comments_target_active_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX comments_target_active_idx ON public.comments USING btree (target_kind, target_id, created_at DESC) WHERE (deleted_at IS NULL);


--
-- Name: comments_text_annotations_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX comments_text_annotations_idx ON public.comments USING btree (target_kind, target_id, created_at DESC) WHERE ((annotation_type = 'text-range'::text) AND (deleted_at IS NULL));


--
-- Name: comments_thread_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX comments_thread_idx ON public.comments USING btree (root_id, depth, created_at) WHERE (deleted_at IS NULL);


--
-- Name: comments_whiteboards_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX comments_whiteboards_idx ON public.comments USING btree (target_kind, target_id, created_at DESC) WHERE ((annotation_type = 'whiteboard'::text) AND (deleted_at IS NULL));


--
-- Name: digest_queue_pending_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX digest_queue_pending_idx ON public.digest_queue USING btree (cadence, user_ref) WHERE (sent_at IS NULL);


--
-- Name: featured_items_band_order_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX featured_items_band_order_idx ON public.featured_items USING btree (band_id, "position", created_at);


--
-- Name: featured_items_order_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX featured_items_order_idx ON public.featured_items USING btree ("position", created_at);


--
-- Name: featured_items_scope_order_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX featured_items_scope_order_idx ON public.featured_items USING btree (scope, "position", created_at);


--
-- Name: federation_directories_due_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX federation_directories_due_idx ON public.federation_directories USING btree (last_polled_at NULLS FIRST) WHERE (enabled = true);


--
-- Name: federation_directory_entries_by_dir_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX federation_directory_entries_by_dir_idx ON public.federation_directory_entries USING btree (directory_id, verified_at DESC);


--
-- Name: federation_directory_entries_by_url_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX federation_directory_entries_by_url_idx ON public.federation_directory_entries USING btree (instance_url);


--
-- Name: federation_dispatch_work_order_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX federation_dispatch_work_order_idx ON public.federation_dispatch_work USING btree (activity_created_at, activity_id);


--
-- Name: federation_field_mapping_approvals_active_key; Type: INDEX; Schema: public; Owner: -
--

CREATE UNIQUE INDEX federation_field_mapping_approvals_active_key ON public.federation_field_mapping_approvals USING btree (peer_id, field_code) WHERE (state = 'active'::text);


--
-- Name: federation_field_mapping_approvals_field_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX federation_field_mapping_approvals_field_idx ON public.federation_field_mapping_approvals USING btree (local_field_id);


--
-- Name: federation_field_mapping_approvals_first_key; Type: INDEX; Schema: public; Owner: -
--

CREATE UNIQUE INDEX federation_field_mapping_approvals_first_key ON public.federation_field_mapping_approvals USING btree (peer_id, field_code) WHERE (predecessor_id IS NULL);


--
-- Name: federation_field_mapping_approvals_history_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX federation_field_mapping_approvals_history_idx ON public.federation_field_mapping_approvals USING btree (peer_id, field_code, approved_at DESC, id DESC);


--
-- Name: federation_field_mapping_approvals_receipt_item_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX federation_field_mapping_approvals_receipt_item_idx ON public.federation_field_mapping_approvals USING btree (receipt_id, receipt_ordinal);


--
-- Name: federation_field_work_oldest_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX federation_field_work_oldest_idx ON public.federation_field_work USING btree (created_at, id);


--
-- Name: federation_field_work_target_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX federation_field_work_target_idx ON public.federation_field_work USING btree (kind, asset_id, field_id, peer_id);


--
-- Name: federation_inbound_grants_authz_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX federation_inbound_grants_authz_idx ON public.federation_inbound_grants USING btree (peer_id, object_uri) WHERE (state = 'live'::text);


--
-- Name: federation_inbound_grants_live_tuple_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE UNIQUE INDEX federation_inbound_grants_live_tuple_idx ON public.federation_inbound_grants USING btree (peer_id, grantor_actor_uri, object_uri, COALESCE(target_user_uri, ''::text)) WHERE (state = 'live'::text);


--
-- Name: federation_inbound_memberships_member_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX federation_inbound_memberships_member_idx ON public.federation_inbound_memberships USING btree (peer_id, member_uri);


--
-- Name: federation_inbox_by_peer_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX federation_inbox_by_peer_idx ON public.federation_inbox USING btree (peer_id, received_at DESC);


--
-- Name: federation_inbox_by_status_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX federation_inbox_by_status_idx ON public.federation_inbox USING btree (status, received_at DESC);


--
-- Name: federation_inbox_correlation_activity_id_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX federation_inbox_correlation_activity_id_idx ON public.federation_inbox USING btree (correlation_activity_id) WHERE (correlation_activity_id IS NOT NULL);


--
-- Name: federation_inbox_pending_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX federation_inbox_pending_idx ON public.federation_inbox USING btree (received_at) WHERE (status = 'pending'::text);


--
-- Name: federation_metadata_work_oldest_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX federation_metadata_work_oldest_idx ON public.federation_metadata_work USING btree (created_at, id);


--
-- Name: federation_origin_fixity_work_due_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX federation_origin_fixity_work_due_idx ON public.federation_origin_fixity_work USING btree (next_attempt_at, preservation_event_id, peer_id) WHERE (state = 'pending'::text);


--
-- Name: federation_outbox_by_peer_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX federation_outbox_by_peer_idx ON public.federation_outbox USING btree (peer_id, created_at DESC);


--
-- Name: federation_outbox_dedup_broadcast_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE UNIQUE INDEX federation_outbox_dedup_broadcast_idx ON public.federation_outbox USING btree (activity_id, peer_id) WHERE ((target_user_url IS NULL) AND (conversation_share_id IS NULL));


--
-- Name: federation_outbox_dedup_conversation_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE UNIQUE INDEX federation_outbox_dedup_conversation_idx ON public.federation_outbox USING btree (activity_id, peer_id, conversation_share_id) WHERE (conversation_share_id IS NOT NULL);


--
-- Name: federation_outbox_dedup_targeted_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE UNIQUE INDEX federation_outbox_dedup_targeted_idx ON public.federation_outbox USING btree (activity_id, peer_id, target_user_url) WHERE ((target_user_url IS NOT NULL) AND (conversation_share_id IS NULL));


--
-- Name: federation_outbox_due_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX federation_outbox_due_idx ON public.federation_outbox USING btree (next_attempt_at) WHERE (status = 'queued'::text);


--
-- Name: federation_outbox_queued_peer_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX federation_outbox_queued_peer_idx ON public.federation_outbox USING btree (peer_id) WHERE (status = 'queued'::text);


--
-- Name: federation_peer_suggestions_by_source_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX federation_peer_suggestions_by_source_idx ON public.federation_peer_suggestions USING btree (source_peer_id, cached_at DESC);


--
-- Name: federation_peer_suggestions_by_url_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX federation_peer_suggestions_by_url_idx ON public.federation_peer_suggestions USING btree (suggested_url);


--
-- Name: federation_peers_enabled_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX federation_peers_enabled_idx ON public.federation_peers USING btree (instance_url) WHERE ((enabled = true) AND (status = 'connected'::text));


--
-- Name: federation_peers_handshake_at_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX federation_peers_handshake_at_idx ON public.federation_peers USING btree (handshake_at DESC);


--
-- Name: federation_peers_pending_inbound_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX federation_peers_pending_inbound_idx ON public.federation_peers USING btree (handshake_at DESC) WHERE (status = 'pending_inbound'::text);


--
-- Name: federation_peers_unnegotiated_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX federation_peers_unnegotiated_idx ON public.federation_peers USING btree (id) WHERE (capabilities_negotiated_at IS NULL);


--
-- Name: federation_peers_visible_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX federation_peers_visible_idx ON public.federation_peers USING btree (instance_url) WHERE ((enabled = true) AND (status = 'connected'::text) AND (share_in_visible_list = true));


--
-- Name: federation_policy_work_oldest_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX federation_policy_work_oldest_idx ON public.federation_policy_work USING btree (created_at, id);


--
-- Name: federation_policy_work_target_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX federation_policy_work_target_idx ON public.federation_policy_work USING btree (kind, asset_id, post_id, policy_id, peer_id);


--
-- Name: federation_remote_actors_by_peer_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX federation_remote_actors_by_peer_idx ON public.federation_remote_actors USING btree (peer_id, last_seen_at DESC);


--
-- Name: federation_remote_actors_missing_encryption_key_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX federation_remote_actors_missing_encryption_key_idx ON public.federation_remote_actors USING btree (peer_id) WHERE (encryption_public_key IS NULL);


--
-- Name: federation_remote_likes_live_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX federation_remote_likes_live_idx ON public.federation_remote_likes USING btree (target_kind, target_id, peer_id, actor_uri) WHERE ((undone_at IS NULL) AND (target_id IS NOT NULL));


--
-- Name: federation_share_dispatch_unsupported_peer_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX federation_share_dispatch_unsupported_peer_idx ON public.federation_share_dispatch_unsupported USING btree (peer_id);


--
-- Name: federation_share_policies_peer_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX federation_share_policies_peer_idx ON public.federation_share_policies USING btree (peer_id) WHERE (revoked_at IS NULL);


--
-- Name: federation_share_policies_team_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX federation_share_policies_team_idx ON public.federation_share_policies USING btree (team_id) WHERE ((team_id IS NOT NULL) AND (revoked_at IS NULL));


--
-- Name: federation_share_policy_criteria_field_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX federation_share_policy_criteria_field_idx ON public.federation_share_policy_criteria USING btree (field_id) WHERE (field_id IS NOT NULL);


--
-- Name: federation_share_policy_criteria_states_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX federation_share_policy_criteria_states_idx ON public.federation_share_policy_criteria USING gin (state_ids) WHERE (state_ids IS NOT NULL);


--
-- Name: federation_share_policy_links_policy_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX federation_share_policy_links_policy_idx ON public.federation_share_policy_links USING btree (policy_id, share_id);


--
-- Name: federation_shares_active_uniq_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE UNIQUE INDEX federation_shares_active_uniq_idx ON public.federation_shares USING btree (grantor_user_ref, object_kind, object_id, peer_id, COALESCE(target_user_url, ''::text)) WHERE (revoked_at IS NULL);


--
-- Name: federation_shares_by_grantor_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX federation_shares_by_grantor_idx ON public.federation_shares USING btree (grantor_user_ref, granted_at DESC) WHERE (revoked_at IS NULL);


--
-- Name: federation_shares_by_peer_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX federation_shares_by_peer_idx ON public.federation_shares USING btree (peer_id) WHERE (revoked_at IS NULL);


--
-- Name: federation_shares_delivery_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX federation_shares_delivery_idx ON public.federation_shares USING btree (object_kind, object_id) WHERE (revoked_at IS NULL);


--
-- Name: federation_shares_expiring_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX federation_shares_expiring_idx ON public.federation_shares USING btree (expires_at) WHERE ((revoked_at IS NULL) AND (expires_at IS NOT NULL));


--
-- Name: federation_shares_granted_activity_id_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX federation_shares_granted_activity_id_idx ON public.federation_shares USING btree (granted_activity_id) WHERE (granted_activity_id IS NOT NULL);


--
-- Name: federation_shares_lookup_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX federation_shares_lookup_idx ON public.federation_shares USING btree (object_kind, object_id, peer_id) WHERE (revoked_at IS NULL);


--
-- Name: federation_shares_revoked_activity_id_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX federation_shares_revoked_activity_id_idx ON public.federation_shares USING btree (revoked_activity_id) WHERE (revoked_activity_id IS NOT NULL);


--
-- Name: federation_user_keys_one_current_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE UNIQUE INDEX federation_user_keys_one_current_idx ON public.federation_user_keys USING btree (user_ref) WHERE (is_current = true);


--
-- Name: federation_user_keys_retained_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX federation_user_keys_retained_idx ON public.federation_user_keys USING btree (retained_until) WHERE (retained_until IS NOT NULL);


--
-- Name: federation_user_keys_rotated_by_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX federation_user_keys_rotated_by_idx ON public.federation_user_keys USING btree (rotated_by_user_ref) WHERE (rotated_by_user_ref IS NOT NULL);


--
-- Name: field_default_override_team_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX field_default_override_team_idx ON public.field_default_override USING btree (team_id);


--
-- Name: field_definition_applies_to_gin; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX field_definition_applies_to_gin ON public.field_definition USING gin (applies_to);


--
-- Name: field_definition_deprecated_replacement_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX field_definition_deprecated_replacement_idx ON public.field_definition USING btree (deprecated_replacement_id) WHERE (deprecated_replacement_id IS NOT NULL);


--
-- Name: field_definition_group_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX field_definition_group_idx ON public.field_definition USING btree (display_group, display_order);


--
-- Name: field_schema_import_receipt_applied_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX field_schema_import_receipt_applied_idx ON public.field_schema_import_receipt USING btree (applied_at DESC, id DESC);


--
-- Name: field_definition_mirrors_column_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX field_definition_mirrors_column_idx ON public.field_definition USING btree (mirrors_column) WHERE (mirrors_column IS NOT NULL);


--
-- Name: field_definition_options_gin; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX field_definition_options_gin ON public.field_definition USING gin (options);


--
-- Name: field_definition_show_on_card_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX field_definition_show_on_card_idx ON public.field_definition USING btree (display_group, display_order, code) WHERE show_on_card;


--
-- Name: field_definition_status_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX field_definition_status_idx ON public.field_definition USING btree (status) WHERE (status = 'active'::text);


--
-- Name: idx_ai_provider_call_asset; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_ai_provider_call_asset ON public.ai_provider_call USING btree (asset_id, concern, triggered_at DESC) WHERE (asset_id IS NOT NULL);


--
-- Name: idx_ai_provider_call_billing; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_ai_provider_call_billing ON public.ai_provider_call USING btree (provider, triggered_at DESC);


--
-- Name: idx_ai_provider_call_job; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_ai_provider_call_job ON public.ai_provider_call USING btree (job_id) WHERE (job_id IS NOT NULL);


--
-- Name: idx_asset_embedding_d768_asset; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_asset_embedding_d768_asset ON public.asset_embedding_d768 USING btree (asset_id);


--
-- Name: idx_asset_embedding_d768_hnsw_cosine; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_asset_embedding_d768_hnsw_cosine ON public.asset_embedding_d768 USING hnsw (embedding public.vector_cosine_ops) WITH (m='16', ef_construction='64');


--
-- Name: idx_asset_tag_ai_provenance; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_asset_tag_ai_provenance ON public.asset_tag USING btree (created_by_model, added_at DESC) WHERE (source = 'ai'::text);


--
-- Name: idx_asset_tag_asset_source; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_asset_tag_asset_source ON public.asset_tag USING btree (asset_id, source);


--
-- Name: idx_asset_visual_embedding_hnsw_cosine; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_asset_visual_embedding_hnsw_cosine ON public.asset_visual_embedding USING hnsw (embedding public.vector_cosine_ops) WITH (m='16', ef_construction='64');


--
-- Name: idx_asset_visual_embedding_provider; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_asset_visual_embedding_provider ON public.asset_visual_embedding USING btree (provider, model);


--
-- Name: idx_assets_owner_hash_unique; Type: INDEX; Schema: public; Owner: -
--

CREATE UNIQUE INDEX idx_assets_owner_hash_unique ON public.assets USING btree (owner_user_ref, file_hash) WHERE ((file_hash IS NOT NULL) AND (deleted_at IS NULL));


--
-- Name: idx_assets_sensitivity_restricted; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_assets_sensitivity_restricted ON public.assets USING btree (sensitivity) WHERE (sensitivity = ANY (ARRAY['restricted'::text, 'embargo'::text]));


--
-- Name: idx_collection_field_value_collection_id; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_collection_field_value_collection_id ON public.collection_field_value USING btree (collection_id);


--
-- Name: idx_collection_field_value_field_id; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_collection_field_value_field_id ON public.collection_field_value USING btree (field_id);


--
-- Name: idx_creative_lineage_source; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_creative_lineage_source ON public.creative_lineage USING btree (source_asset_id);


--
-- Name: idx_dm_recipient_recent; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_dm_recipient_recent ON public.direct_messages USING btree (recipient_user_ref, sent_at DESC);


--
-- Name: idx_dm_sender_recent; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_dm_sender_recent ON public.direct_messages USING btree (sender_user_ref, sent_at DESC);


--
-- Name: idx_dm_unread; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_dm_unread ON public.direct_messages USING btree (recipient_user_ref) WHERE (read_at IS NULL);


--
-- Name: idx_email_verification_token_active; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_email_verification_token_active ON public.email_verification_token USING btree (user_ref, expires_at) WHERE (consumed_at IS NULL);


--
-- Name: idx_extraction_failure_asset; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_extraction_failure_asset ON public.extraction_failure USING btree (asset_id);


--
-- Name: idx_extraction_failure_pending; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_extraction_failure_pending ON public.extraction_failure USING btree (occurred_at DESC) WHERE (dismissed_at IS NULL);


--
-- Name: idx_field_definition_extraction_source; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_field_definition_extraction_source ON public.field_definition USING btree (extraction_source) WHERE (extraction_source <> ''::text);


--
-- Name: idx_field_definition_subject_kind; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_field_definition_subject_kind ON public.field_definition USING btree (subject_kind, status, display_order);


--
-- Name: idx_mcp_server_enabled; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_mcp_server_enabled ON public.mcp_server_registration USING btree (enabled) WHERE (enabled = true);


--
-- Name: idx_metadata_backfill_run_active; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_metadata_backfill_run_active ON public.metadata_backfill_run USING btree (started_at DESC) WHERE ((completed_at IS NULL) AND (cancelled_at IS NULL));


--
-- Name: idx_notifications_actor; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_notifications_actor ON public.notifications USING btree (actor_user_ref, created_at DESC) WHERE (actor_user_ref IS NOT NULL);


--
-- Name: idx_notifications_recipient_recent; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_notifications_recipient_recent ON public.notifications USING btree (recipient_user_ref, created_at DESC, id DESC);


--
-- Name: idx_notifications_unread; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_notifications_unread ON public.notifications USING btree (recipient_user_ref) WHERE (read_at IS NULL);


--
-- Name: idx_resource_request_by_requester; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_resource_request_by_requester ON public.resource_request USING btree (requester_user_ref, requested_at DESC);


--
-- Name: idx_resource_request_by_target; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_resource_request_by_target ON public.resource_request USING btree (target_kind, target_id);


--
-- Name: idx_resource_request_pending_oldest_first; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_resource_request_pending_oldest_first ON public.resource_request USING btree (requested_at) WHERE (state = 'pending'::text);


--
-- Name: idx_sessions_impersonated_by_active; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_sessions_impersonated_by_active ON public.sessions USING btree (impersonated_by_user_ref, created_at DESC) WHERE ((impersonated_by_user_ref IS NOT NULL) AND (revoked_at IS NULL));


--
-- Name: idx_user_blocks_blocked; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_user_blocks_blocked ON public.user_blocks USING btree (blocked_user_ref);


--
-- Name: idx_user_capability_grants_expires_at; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_user_capability_grants_expires_at ON public.user_capability_grants USING btree (expires_at) WHERE (expires_at IS NOT NULL);


--
-- Name: idx_user_capability_grants_request_ref; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_user_capability_grants_request_ref ON public.user_capability_grants USING btree (request_ref) WHERE (request_ref IS NOT NULL);


--
-- Name: idx_user_capability_revokes_expires_at; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_user_capability_revokes_expires_at ON public.user_capability_revokes USING btree (expires_at) WHERE (expires_at IS NOT NULL);


--
-- Name: idx_user_follows_followee; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_user_follows_followee ON public.user_follows USING btree (followee_user_ref, created_at DESC);


--
-- Name: idx_user_totp_confirmed; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_user_totp_confirmed ON public.user_totp USING btree (user_ref) WHERE (confirmed_at IS NOT NULL);


--
-- Name: idx_user_totp_recovery_active; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_user_totp_recovery_active ON public.user_totp_recovery_code USING btree (user_ref) WHERE (used_at IS NULL);


--
-- Name: idx_users_lockout_active; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_users_lockout_active ON public."user" USING btree (lockout_until) WHERE (lockout_until IS NOT NULL);


--
-- Name: jobs_lease_expiry_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX jobs_lease_expiry_idx ON public.jobs USING btree (lease_expires_at) WHERE (status = 'running'::text);


--
-- Name: jobs_pending_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX jobs_pending_idx ON public.jobs USING btree (priority, enqueued_at) WHERE (status = 'pending'::text);


--
-- Name: jobs_type_status_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX jobs_type_status_idx ON public.jobs USING btree (type, status);


--
-- Name: likes_local_uniq_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE UNIQUE INDEX likes_local_uniq_idx ON public.likes USING btree (target_kind, target_id, user_ref) WHERE (user_ref IS NOT NULL);


--
-- Name: likes_remote_uniq_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE UNIQUE INDEX likes_remote_uniq_idx ON public.likes USING btree (target_kind, target_id, peer_id, actor_uri) WHERE (peer_id IS NOT NULL);


--
-- Name: likes_target_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX likes_target_idx ON public.likes USING btree (target_kind, target_id);


--
-- Name: likes_user_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX likes_user_idx ON public.likes USING btree (user_ref, liked_at DESC);


--
-- Name: metadata_backfill_run_started_by_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX metadata_backfill_run_started_by_idx ON public.metadata_backfill_run USING btree (started_by_user_ref) WHERE (started_by_user_ref IS NOT NULL);


--
-- Name: metadata_batch_preview_expires_at_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX metadata_batch_preview_expires_at_idx ON public.metadata_batch_preview USING btree (expires_at);


--
-- Name: post_acls_expires_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX post_acls_expires_idx ON public.post_acls USING btree (expires_at) WHERE (expires_at IS NOT NULL);


--
-- Name: post_acls_principal_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX post_acls_principal_idx ON public.post_acls USING btree (principal_type, principal_id);


--
-- Name: post_assets_asset_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX post_assets_asset_idx ON public.post_assets USING btree (asset_id);


--
-- Name: post_assets_sort_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX post_assets_sort_idx ON public.post_assets USING btree (post_id, sort_order, added_at);


--
-- Name: post_tags_tag_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX post_tags_tag_idx ON public.post_tags USING btree (tag);


--
-- Name: post_tags_tag_trgm; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX post_tags_tag_trgm ON public.post_tags USING gin (tag public.gin_trgm_ops);


--
-- Name: posts_ai_provenance_declared_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX posts_ai_provenance_declared_idx ON public.posts USING btree (ai_provenance) WHERE (ai_provenance = ANY (ARRAY['assisted'::text, 'generated'::text]));


--
-- Name: posts_ai_pure_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX posts_ai_pure_idx ON public.posts USING btree (ai_pure) WHERE ai_pure;


--
-- Name: posts_author_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX posts_author_idx ON public.posts USING btree (author_user_ref, posted_at DESC) WHERE (deleted_at IS NULL);


--
-- Name: posts_cover_asset_id_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX posts_cover_asset_id_idx ON public.posts USING btree (cover_asset_id) WHERE (cover_asset_id IS NOT NULL);


--
-- Name: posts_cover_thumbnail_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX posts_cover_thumbnail_idx ON public.posts USING btree (cover_thumbnail_asset_id) WHERE (cover_thumbnail_asset_id IS NOT NULL);


--
-- Name: posts_deleted_at_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX posts_deleted_at_idx ON public.posts USING btree (deleted_at) WHERE (deleted_at IS NOT NULL);


--
-- Name: posts_mature_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX posts_mature_idx ON public.posts USING btree (id) WHERE mature;


--
-- Name: posts_public_feed_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX posts_public_feed_idx ON public.posts USING btree (posted_at DESC) WHERE ((deleted_at IS NULL) AND (visibility = 'public'::text));


--
-- Name: posts_recent_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX posts_recent_idx ON public.posts USING btree (posted_at DESC, id DESC) WHERE (deleted_at IS NULL);


--
-- Name: posts_search_text_gin; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX posts_search_text_gin ON public.posts USING gin (search_text) WHERE (deleted_at IS NULL);


--
-- Name: posts_state_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX posts_state_idx ON public.posts USING btree (state_id) WHERE (state_id IS NOT NULL);


--
-- Name: posts_team_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX posts_team_idx ON public.posts USING btree (team_id) WHERE (team_id IS NOT NULL);


--
-- Name: posts_title_trgm; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX posts_title_trgm ON public.posts USING gin (title public.gin_trgm_ops) WHERE ((deleted_at IS NULL) AND (title <> ''::text));


--
-- Name: posts_visibility_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX posts_visibility_idx ON public.posts USING btree (visibility) WHERE (deleted_at IS NULL);


--
-- Name: resource_request_decided_by_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX resource_request_decided_by_idx ON public.resource_request USING btree (decided_by_user_ref) WHERE (decided_by_user_ref IS NOT NULL);


--
-- Name: resource_request_one_pending_per_ask; Type: INDEX; Schema: public; Owner: -
--

CREATE UNIQUE INDEX resource_request_one_pending_per_ask ON public.resource_request USING btree (requester_user_ref, target_kind, target_id, requested_capability) WHERE (state = 'pending'::text);


--
-- Name: roles__parent_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX roles__parent_idx ON public.roles USING btree (parent_id);


--
-- Name: saved_search_due_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX saved_search_due_idx ON public.saved_search USING btree (last_run_at NULLS FIRST) WHERE (enabled = true);


--
-- Name: saved_search_owner_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX saved_search_owner_idx ON public.saved_search USING btree (owner_user_ref, id);


--
-- Name: scheduled_actions_author_pending_post_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE UNIQUE INDEX scheduled_actions_author_pending_post_idx ON public.scheduled_actions USING btree (target_id) WHERE ((state = 'pending'::text) AND (origin = 'author'::text) AND (action = 'change_state'::text) AND (target_kind = 'post'::text));


--
-- Name: scheduled_actions_created_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX scheduled_actions_created_idx ON public.scheduled_actions USING btree (created_at DESC);


--
-- Name: scheduled_actions_due_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX scheduled_actions_due_idx ON public.scheduled_actions USING btree (scheduled_for) WHERE (state = 'pending'::text);


--
-- Name: search_feedback_feedback_at_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX search_feedback_feedback_at_idx ON public.search_feedback USING btree (feedback_at DESC);


--
-- Name: search_feedback_hit_asset_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX search_feedback_hit_asset_idx ON public.search_feedback USING btree (hit_asset_id);


--
-- Name: search_feedback_query_hash_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX search_feedback_query_hash_idx ON public.search_feedback USING btree (query_hash);


--
-- Name: search_feedback_user_ref_at_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX search_feedback_user_ref_at_idx ON public.search_feedback USING btree (user_ref, feedback_at DESC);


--
-- Name: search_reindex_run_active_uniq; Type: INDEX; Schema: public; Owner: -
--

CREATE UNIQUE INDEX search_reindex_run_active_uniq ON public.search_reindex_run USING btree ((true)) WHERE ((completed_at IS NULL) AND (cancelled_at IS NULL));


--
-- Name: search_reindex_run_started_by_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX search_reindex_run_started_by_idx ON public.search_reindex_run USING btree (started_by_user_ref) WHERE (started_by_user_ref IS NOT NULL);


--
-- Name: search_reindex_run_started_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX search_reindex_run_started_idx ON public.search_reindex_run USING btree (started_at DESC);


--
-- Name: search_visual_backfill_run_active_uniq; Type: INDEX; Schema: public; Owner: -
--

CREATE UNIQUE INDEX search_visual_backfill_run_active_uniq ON public.search_visual_backfill_run USING btree ((true)) WHERE ((completed_at IS NULL) AND (cancelled_at IS NULL));


--
-- Name: search_visual_backfill_run_started_by_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX search_visual_backfill_run_started_by_idx ON public.search_visual_backfill_run USING btree (started_by_user_ref) WHERE (started_by_user_ref IS NOT NULL);


--
-- Name: search_visual_backfill_run_started_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX search_visual_backfill_run_started_idx ON public.search_visual_backfill_run USING btree (started_at DESC);


--
-- Name: sessions__last_used_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX sessions__last_used_idx ON public.sessions USING btree (last_used_at) WHERE (revoked_at IS NULL);


--
-- Name: sessions__user_ref_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX sessions__user_ref_idx ON public.sessions USING btree (user_ref) WHERE (revoked_at IS NULL);


--
-- Name: storage_format_identifications_object_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX storage_format_identifications_object_idx ON public.storage_format_identifications USING btree (object_hash, observed_at DESC);


--
-- Name: storage_format_identifications_result_key; Type: INDEX; Schema: public; Owner: -
--

CREATE UNIQUE INDEX storage_format_identifications_result_key ON public.storage_format_identifications USING btree (object_hash, fingerprint);


--
-- Name: storage_objects__gc_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX storage_objects__gc_idx ON public.storage_objects USING btree (gc_eligible_at) WHERE (gc_eligible_at IS NOT NULL);


--
-- Name: storage_pins__subject_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX storage_pins__subject_idx ON public.storage_pins USING btree (pin_subject_type, pin_subject_id);


--
-- Name: storage_sweep_findings_run_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX storage_sweep_findings_run_idx ON public.storage_sweep_findings USING btree (run_id, detected_at DESC);


--
-- Name: storage_sweep_findings_item_key; Type: INDEX; Schema: public; Owner: -
--

CREATE UNIQUE INDEX storage_sweep_findings_item_key ON public.storage_sweep_findings USING btree (run_id, object_hash, variant_key, finding);


--
-- Name: storage_sweep_findings_subject_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX storage_sweep_findings_subject_idx ON public.storage_sweep_findings USING btree (object_hash, variant_key) WHERE (resolved_at IS NULL);


--
-- Name: storage_sweep_runs_kind_started_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX storage_sweep_runs_kind_started_idx ON public.storage_sweep_runs USING btree (kind, started_at DESC);


--
-- Name: storage_variants_updated_at_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX storage_variants_updated_at_idx ON public.storage_variants USING btree (updated_at DESC);


--
-- Name: tag_follows_tag_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX tag_follows_tag_idx ON public.tag_follows USING btree (tag, created_at DESC);


--
-- Name: team_closure_descendant_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX team_closure_descendant_idx ON public.team_closure USING btree (descendant_id);


--
-- Name: team_follows_team_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX team_follows_team_idx ON public.team_follows USING btree (team_id, created_at DESC);


--
-- Name: team_memberships_user_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX team_memberships_user_idx ON public.team_memberships USING btree (user_ref);


--
-- Name: team_parents_parent_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX team_parents_parent_idx ON public.team_parents USING btree (parent_id);


--
-- Name: teams_active_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX teams_active_idx ON public.teams USING btree (id) WHERE (deleted_at IS NULL);


--
-- Name: teams_hero_asset_id_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX teams_hero_asset_id_idx ON public.teams USING btree (hero_asset_id) WHERE (hero_asset_id IS NOT NULL);


--
-- Name: teams_origin_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX teams_origin_idx ON public.teams USING btree (origin_server_id) WHERE (origin_server_id IS NOT NULL);


--
-- Name: uq_jobs_idempotency_key; Type: INDEX; Schema: public; Owner: -
--

CREATE UNIQUE INDEX uq_jobs_idempotency_key ON public.jobs USING btree (type, idempotency_key) WHERE ((idempotency_key IS NOT NULL) AND (status = ANY (ARRAY['pending'::text, 'running'::text])));


--
-- Name: user_actor_uri_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE UNIQUE INDEX user_actor_uri_idx ON public."user" USING btree (actor_uri) WHERE (actor_uri IS NOT NULL);


--
-- Name: user_approved_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX user_approved_idx ON public."user" USING btree (approved);


--
-- Name: user_capability_grants_team_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX user_capability_grants_team_idx ON public.user_capability_grants USING btree (team_id) WHERE (team_id IS NOT NULL);


--
-- Name: user_capability_grants_user_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX user_capability_grants_user_idx ON public.user_capability_grants USING btree (user_ref);


--
-- Name: user_capability_revokes_team_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX user_capability_revokes_team_idx ON public.user_capability_revokes USING btree (team_id) WHERE (team_id IS NOT NULL);


--
-- Name: user_capability_revokes_user_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX user_capability_revokes_user_idx ON public.user_capability_revokes USING btree (user_ref);


--
-- Name: user_created_ref_desc_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX user_created_ref_desc_idx ON public."user" USING btree (created DESC NULLS LAST, ref DESC);


--
-- Name: user_email_lower_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX user_email_lower_idx ON public."user" USING btree (lower((email)::text));


--
-- Name: user_fullname_lower_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX user_fullname_lower_idx ON public."user" USING btree (lower((fullname)::text));


--
-- Name: user_password_history_user_changed_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX user_password_history_user_changed_idx ON public.user_password_history USING btree (user_ref, changed_at DESC);


--
-- Name: user_profiles_origin_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX user_profiles_origin_idx ON public.user_profiles USING btree (origin_server_id) WHERE (origin_server_id IS NOT NULL);


--
-- Name: user_roles_role_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX user_roles_role_idx ON public.user_roles USING btree (role_id);


--
-- Name: user_roles_team_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX user_roles_team_idx ON public.user_roles USING btree (team_id) WHERE (team_id IS NOT NULL);


--
-- Name: user_roles_user_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX user_roles_user_idx ON public.user_roles USING btree (user_ref);


--
-- Name: user_username_lower_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX user_username_lower_idx ON public."user" USING btree (lower((username)::text));


--
-- Name: user_username_uniq_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE UNIQUE INDEX user_username_uniq_idx ON public."user" USING btree (username);


--
-- Name: workflow_audit_from_state_id_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX workflow_audit_from_state_id_idx ON public.workflow_audit USING btree (from_state_id) WHERE (from_state_id IS NOT NULL);


--
-- Name: workflow_audit_resource_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX workflow_audit_resource_idx ON public.workflow_audit USING btree (resource_kind, resource_id, transitioned_at DESC);


--
-- Name: workflow_audit_to_state_id_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX workflow_audit_to_state_id_idx ON public.workflow_audit USING btree (to_state_id) WHERE (to_state_id IS NOT NULL);


--
-- Name: workflow_states_domain_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX workflow_states_domain_idx ON public.workflow_states USING btree (domain, sort_order);


--
-- Name: workflow_states_one_initial_per_domain; Type: INDEX; Schema: public; Owner: -
--

CREATE UNIQUE INDEX workflow_states_one_initial_per_domain ON public.workflow_states USING btree (domain) WHERE is_initial;


--
-- Name: workflow_transitions_from_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX workflow_transitions_from_idx ON public.workflow_transitions USING btree (from_state_id);


--
-- Name: workflow_transitions_required_capability_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX workflow_transitions_required_capability_idx ON public.workflow_transitions USING btree (required_capability) WHERE (required_capability IS NOT NULL);


--
-- Name: workflow_transitions_to_idx; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX workflow_transitions_to_idx ON public.workflow_transitions USING btree (to_state_id);


--
-- Name: roles acl_sweep_after_role_delete; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER acl_sweep_after_role_delete AFTER DELETE ON public.roles FOR EACH ROW EXECUTE FUNCTION public.acl_sweep_on_role_delete();


--
-- Name: teams acl_sweep_after_team_delete; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER acl_sweep_after_team_delete AFTER DELETE ON public.teams FOR EACH ROW EXECUTE FUNCTION public.acl_sweep_on_team_delete();


--
-- Name: asset_field_value_history asset_field_value_history_refuse_mirrored; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER asset_field_value_history_refuse_mirrored BEFORE INSERT OR UPDATE ON public.asset_field_value_history FOR EACH ROW EXECUTE FUNCTION public.refuse_mirrored_field_value();


--
-- Name: asset_field_value asset_field_value_refuse_mirrored; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER asset_field_value_refuse_mirrored BEFORE INSERT OR UPDATE ON public.asset_field_value FOR EACH ROW EXECUTE FUNCTION public.refuse_mirrored_field_value();


--
-- Name: asset_field_value asset_field_value_search_text; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER asset_field_value_search_text AFTER INSERT OR DELETE OR UPDATE ON public.asset_field_value FOR EACH ROW EXECUTE FUNCTION public.asset_field_value_trigger();


--
-- Name: asset_preservation_events asset_preservation_events_append_only_trg; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER asset_preservation_events_append_only_trg BEFORE INSERT OR DELETE OR UPDATE ON public.asset_preservation_events FOR EACH ROW EXECUTE FUNCTION public.asset_preservation_events_append_only();


--
-- Name: asset_preservation_events asset_preservation_events_format_identification_trg; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER asset_preservation_events_format_identification_trg BEFORE INSERT ON public.asset_preservation_events FOR EACH ROW EXECUTE FUNCTION public.asset_preservation_events_format_identification_check();


--
-- Name: roles asset_type_acl_sweep_after_role_delete; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER asset_type_acl_sweep_after_role_delete AFTER DELETE ON public.roles FOR EACH ROW EXECUTE FUNCTION public.asset_type_acl_sweep_on_role_delete();


--
-- Name: teams asset_type_acl_sweep_after_team_delete; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER asset_type_acl_sweep_after_team_delete AFTER DELETE ON public.teams FOR EACH ROW EXECUTE FUNCTION public.asset_type_acl_sweep_on_team_delete();


--
-- Name: asset_versions asset_versions_insert_check_trg; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER asset_versions_insert_check_trg BEFORE INSERT ON public.asset_versions FOR EACH ROW EXECUTE FUNCTION public.asset_versions_insert_check();


--
-- Name: asset_versions asset_versions_pin_trg; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER asset_versions_pin_trg AFTER INSERT ON public.asset_versions FOR EACH ROW EXECUTE FUNCTION public.asset_versions_after_insert();


--
-- Name: asset_versions asset_versions_update_check_trg; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER asset_versions_update_check_trg BEFORE UPDATE ON public.asset_versions FOR EACH ROW EXECUTE FUNCTION public.asset_versions_update_check();


--
-- Name: asset_versions asset_versions_delete_check_trg; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER asset_versions_delete_check_trg BEFORE DELETE ON public.asset_versions FOR EACH ROW EXECUTE FUNCTION public.asset_versions_delete_check();


--
-- Name: asset_versions asset_versions_release_pins_trg; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER asset_versions_release_pins_trg AFTER DELETE ON public.asset_versions FOR EACH ROW EXECUTE FUNCTION public.asset_versions_after_delete();


--
-- Name: asset_versions asset_versions_truncate_trg; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER asset_versions_truncate_trg AFTER TRUNCATE ON public.asset_versions FOR EACH STATEMENT EXECUTE FUNCTION public.asset_versions_after_truncate();


--
-- Name: asset_versions asset_versions_commit_check_trg; Type: TRIGGER; Schema: public; Owner: -
--

CREATE CONSTRAINT TRIGGER asset_versions_commit_check_trg AFTER INSERT OR UPDATE OR DELETE ON public.asset_versions DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION public.asset_versions_commit_check();


--
-- Name: asset_version_files asset_version_files_write_check_trg; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER asset_version_files_write_check_trg BEFORE INSERT OR UPDATE OR DELETE ON public.asset_version_files FOR EACH ROW EXECUTE FUNCTION public.asset_version_files_write_check();


--
-- Name: asset_version_files asset_version_files_commit_check_trg; Type: TRIGGER; Schema: public; Owner: -
--

CREATE CONSTRAINT TRIGGER asset_version_files_commit_check_trg AFTER INSERT ON public.asset_version_files DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION public.asset_version_files_commit_check();


--
-- Name: storage_pins storage_pins_version_commit_check_trg; Type: TRIGGER; Schema: public; Owner: -
--

CREATE CONSTRAINT TRIGGER storage_pins_version_commit_check_trg AFTER DELETE OR UPDATE ON public.storage_pins DEFERRABLE INITIALLY DEFERRED FOR EACH ROW WHEN ((old.pin_subject_type = 'asset_version'::text)) EXECUTE FUNCTION public.storage_pins_version_commit_check();


--
-- Name: storage_pins storage_pins_truncate_trg; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER storage_pins_truncate_trg AFTER TRUNCATE ON public.storage_pins FOR EACH STATEMENT EXECUTE FUNCTION public.storage_pins_after_truncate();


--
-- Name: assets assets_version_assign_trg; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER assets_version_assign_trg BEFORE INSERT ON public.assets FOR EACH ROW EXECUTE FUNCTION public.assets_version_assign();


--
-- Name: assets assets_version_one_trg; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER assets_version_one_trg AFTER INSERT ON public.assets FOR EACH ROW EXECUTE FUNCTION public.assets_version_one();


--
-- Name: assets assets_version_terminal_trg; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER assets_version_terminal_trg AFTER UPDATE OF processing_status ON public.assets FOR EACH ROW EXECUTE FUNCTION public.assets_version_terminal();


--
-- Name: storage_variants storage_variants_recorded_trg; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER storage_variants_recorded_trg AFTER INSERT OR UPDATE ON public.storage_variants FOR EACH ROW EXECUTE FUNCTION public.storage_variants_recorded();


--
-- Name: storage_variant_digest_history storage_variant_digest_history_guard_trg; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER storage_variant_digest_history_guard_trg BEFORE INSERT OR UPDATE OR DELETE ON public.storage_variant_digest_history FOR EACH ROW EXECUTE FUNCTION public.storage_variant_digest_history_guard();


--
-- Name: assets assets_version_guard_trg; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER assets_version_guard_trg BEFORE UPDATE OF file_hash, current_version_id, origin_server_id ON public.assets FOR EACH ROW EXECUTE FUNCTION public.assets_version_guard();


--
-- Name: assets assets_version_commit_check_trg; Type: TRIGGER; Schema: public; Owner: -
--

CREATE CONSTRAINT TRIGGER assets_version_commit_check_trg AFTER INSERT OR UPDATE OF file_hash, current_version_id, origin_server_id ON public.assets DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION public.assets_version_commit_check();


--
-- Name: assets assets_ai_provenance_sync_trg; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER assets_ai_provenance_sync_trg AFTER UPDATE ON public.assets FOR EACH ROW EXECUTE FUNCTION public.assets_ai_provenance_sync();


--
-- Name: assets assets_mature_sync_trg; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER assets_mature_sync_trg AFTER UPDATE ON public.assets FOR EACH ROW EXECUTE FUNCTION public.assets_mature_sync();


--
-- Name: assets assets_original_basename_write_once_trg; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER assets_original_basename_write_once_trg BEFORE UPDATE ON public.assets FOR EACH ROW EXECUTE FUNCTION public.assets_original_basename_write_once();


--
-- Name: assets assets_member_post_search_text; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER assets_member_post_search_text AFTER UPDATE OF search_text, sensitivity, status, processing_status, deleted_at ON public.assets FOR EACH ROW EXECUTE FUNCTION public.asset_member_post_search_text_trigger();


--
-- Name: assets assets_search_text_trigger; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER assets_search_text_trigger AFTER INSERT OR UPDATE ON public.assets FOR EACH ROW EXECUTE FUNCTION public.asset_changed_trigger();


--
-- Name: collections collections_search_text; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER collections_search_text AFTER INSERT OR UPDATE OF name, description ON public.collections FOR EACH ROW EXECUTE FUNCTION public.collections_search_text_trigger();


--
-- Name: comments comments_maintain_counter_delete; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER comments_maintain_counter_delete AFTER DELETE ON public.comments FOR EACH ROW EXECUTE FUNCTION public.comments_after_delete();


--
-- Name: comments comments_maintain_counter_insert; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER comments_maintain_counter_insert AFTER INSERT ON public.comments FOR EACH ROW EXECUTE FUNCTION public.comments_after_insert();


--
-- Name: comments comments_maintain_counter_update; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER comments_maintain_counter_update AFTER UPDATE OF deleted_at ON public.comments FOR EACH ROW EXECUTE FUNCTION public.comments_after_update();


--
-- Name: activities federation_dispatch_notify_trg; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER federation_dispatch_notify_trg AFTER INSERT ON public.activities FOR EACH ROW EXECUTE FUNCTION public.federation_dispatch_notify();


--
-- Name: activities federation_dispatch_work_schedule_trg; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER federation_dispatch_work_schedule_trg AFTER INSERT ON public.activities FOR EACH ROW WHEN ((new.source = 'local'::text)) EXECUTE FUNCTION public.federation_dispatch_work_schedule();


--
-- Name: federation_field_mapping_approvals federation_field_mapping_approvals_history_trg; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER federation_field_mapping_approvals_history_trg BEFORE UPDATE ON public.federation_field_mapping_approvals FOR EACH ROW EXECUTE FUNCTION public.federation_field_mapping_approvals_history();


--
-- Name: assets federation_fields_asset_changed; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER federation_fields_asset_changed AFTER UPDATE ON public.assets FOR EACH ROW WHEN ((((old.origin_server_id IS NULL) OR (new.origin_server_id IS NULL)) AND ((old.origin_server_id IS DISTINCT FROM new.origin_server_id) OR (old.deleted_at IS DISTINCT FROM new.deleted_at) OR (old.sensitivity IS DISTINCT FROM new.sensitivity) OR (old.owner_user_ref IS DISTINCT FROM new.owner_user_ref) OR (old.asset_type IS DISTINCT FROM new.asset_type)))) EXECUTE FUNCTION public.federation_fields_asset_changed();


--
-- Name: field_definition federation_fields_definition_changed; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER federation_fields_definition_changed AFTER UPDATE ON public.field_definition FOR EACH ROW EXECUTE FUNCTION public.federation_fields_definition_changed();


--
-- Name: federation_peers federation_fields_peer_carryable; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER federation_fields_peer_carryable AFTER INSERT OR UPDATE ON public.federation_peers FOR EACH ROW EXECUTE FUNCTION public.federation_fields_peer_carryable();


--
-- Name: federation_shares federation_fields_share_changed; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER federation_fields_share_changed AFTER INSERT OR DELETE OR UPDATE ON public.federation_shares FOR EACH ROW EXECUTE FUNCTION public.federation_fields_share_changed();


--
-- Name: federation_field_value_sharing federation_fields_sharing_changed; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER federation_fields_sharing_changed AFTER INSERT OR DELETE OR UPDATE ON public.federation_field_value_sharing FOR EACH ROW EXECUTE FUNCTION public.federation_fields_sharing_changed();


--
-- Name: asset_field_value federation_fields_value_changed; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER federation_fields_value_changed AFTER INSERT OR DELETE OR UPDATE ON public.asset_field_value FOR EACH ROW EXECUTE FUNCTION public.federation_fields_value_changed();


--
-- Name: asset_versions federation_fields_version_sealed; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER federation_fields_version_sealed AFTER UPDATE OF sealed_at ON public.asset_versions FOR EACH ROW WHEN (((old.sealed_at IS NULL) AND (new.sealed_at IS NOT NULL))) EXECUTE FUNCTION public.federation_fields_version_sealed();


--
-- Name: federation_asset_annotation_changes federation_asset_annotation_changes_append_only_trg; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER federation_asset_annotation_changes_append_only_trg BEFORE UPDATE ON public.federation_asset_annotation_changes FOR EACH ROW EXECUTE FUNCTION public.federation_asset_annotation_changes_append_only();


--
-- Name: federation_asset_annotations federation_asset_annotations_immutable_trg; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER federation_asset_annotations_immutable_trg BEFORE UPDATE ON public.federation_asset_annotations FOR EACH ROW EXECUTE FUNCTION public.federation_asset_annotations_immutable();


--
-- Name: federation_inbox federation_inbox_dispatch_notify_trg; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER federation_inbox_dispatch_notify_trg AFTER INSERT ON public.federation_inbox FOR EACH ROW EXECUTE FUNCTION public.federation_inbox_dispatch_notify();


--
-- Name: assets federation_metadata_asset_changed; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER federation_metadata_asset_changed AFTER UPDATE ON public.assets FOR EACH ROW WHEN ((((old.origin_server_id IS NULL) OR (new.origin_server_id IS NULL)) AND ((old.title IS DISTINCT FROM new.title) OR (old.description IS DISTINCT FROM new.description) OR (old.origin_server_id IS DISTINCT FROM new.origin_server_id) OR (old.deleted_at IS DISTINCT FROM new.deleted_at) OR (old.sensitivity IS DISTINCT FROM new.sensitivity) OR (old.owner_user_ref IS DISTINCT FROM new.owner_user_ref) OR (old.asset_type IS DISTINCT FROM new.asset_type)))) EXECUTE FUNCTION public.federation_metadata_asset_changed();


--
-- Name: field_definition federation_metadata_definition_changed; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER federation_metadata_definition_changed AFTER INSERT OR DELETE OR UPDATE ON public.field_definition FOR EACH ROW EXECUTE FUNCTION public.federation_metadata_definition_changed();


--
-- Name: federation_peers federation_metadata_peer_eligible; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER federation_metadata_peer_eligible AFTER INSERT OR UPDATE ON public.federation_peers FOR EACH ROW EXECUTE FUNCTION public.federation_metadata_peer_eligible();


--
-- Name: federation_shares federation_metadata_share_changed; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER federation_metadata_share_changed AFTER INSERT OR DELETE OR UPDATE ON public.federation_shares FOR EACH ROW EXECUTE FUNCTION public.federation_metadata_share_changed();


--
-- Name: asset_field_value federation_metadata_value_changed; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER federation_metadata_value_changed AFTER INSERT OR DELETE OR UPDATE ON public.asset_field_value FOR EACH ROW EXECUTE FUNCTION public.federation_metadata_value_changed();


--
-- Name: federation_origin_fixity_cutoff federation_origin_fixity_cutoff_fixed_trg; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER federation_origin_fixity_cutoff_fixed_trg BEFORE DELETE OR UPDATE ON public.federation_origin_fixity_cutoff FOR EACH ROW EXECUTE FUNCTION public.federation_origin_fixity_cutoff_fixed();


--
-- Name: asset_preservation_events federation_origin_fixity_enqueue_trg; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER federation_origin_fixity_enqueue_trg AFTER INSERT ON public.asset_preservation_events FOR EACH ROW WHEN (((new.source = 'local'::text) AND (new.event_type = 'fixity-check'::text) AND (new.variant_key = 'original'::text))) EXECUTE FUNCTION public.federation_origin_fixity_enqueue();


--
-- Name: federation_origin_fixity_work federation_origin_fixity_work_decided_trg; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER federation_origin_fixity_work_decided_trg BEFORE UPDATE ON public.federation_origin_fixity_work FOR EACH ROW EXECUTE FUNCTION public.federation_origin_fixity_work_decided();


--
-- Name: federation_origin_provenance_work federation_origin_provenance_work_decided_trg; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER federation_origin_provenance_work_decided_trg BEFORE UPDATE ON public.federation_origin_provenance_work FOR EACH ROW EXECUTE FUNCTION public.federation_origin_provenance_work_decided();


--
-- Name: federation_origin_transfer_events federation_origin_transfer_events_immutable_trg; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER federation_origin_transfer_events_immutable_trg BEFORE UPDATE ON public.federation_origin_transfer_events FOR EACH ROW EXECUTE FUNCTION public.federation_origin_transfer_events_immutable();


--
-- Name: federation_outbox federation_outbox_dispatch_notify_trg; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER federation_outbox_dispatch_notify_trg AFTER INSERT ON public.federation_outbox FOR EACH ROW EXECUTE FUNCTION public.federation_outbox_dispatch_notify();


--
-- Name: assets federation_policy_asset_inserted; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER federation_policy_asset_inserted AFTER INSERT ON public.assets FOR EACH ROW WHEN ((new.origin_server_id IS NULL)) EXECUTE FUNCTION public.federation_policy_asset_changed();


--
-- Name: assets federation_policy_asset_updated; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER federation_policy_asset_updated AFTER UPDATE ON public.assets FOR EACH ROW WHEN ((((old.origin_server_id IS NULL) OR (new.origin_server_id IS NULL)) AND ((old.origin_server_id IS DISTINCT FROM new.origin_server_id) OR (old.deleted_at IS DISTINCT FROM new.deleted_at) OR (old.sensitivity IS DISTINCT FROM new.sensitivity) OR (old.team_id IS DISTINCT FROM new.team_id) OR (old.state_id IS DISTINCT FROM new.state_id) OR (old.asset_type IS DISTINCT FROM new.asset_type)))) EXECUTE FUNCTION public.federation_policy_asset_changed();


--
-- Name: federation_share_policy_criteria federation_policy_criterion_changed; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER federation_policy_criterion_changed AFTER INSERT OR DELETE ON public.federation_share_policy_criteria FOR EACH ROW EXECUTE FUNCTION public.federation_policy_criterion_changed();


--
-- Name: federation_share_policy_exclusions federation_policy_exclusion_changed; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER federation_policy_exclusion_changed AFTER INSERT OR DELETE ON public.federation_share_policy_exclusions FOR EACH ROW EXECUTE FUNCTION public.federation_policy_exclusion_changed();


--
-- Name: field_definition federation_policy_field_deleted; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER federation_policy_field_deleted AFTER DELETE ON public.field_definition FOR EACH ROW EXECUTE FUNCTION public.federation_policy_reference_deleted();


--
-- Name: federation_peers federation_policy_peer_changed; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER federation_policy_peer_changed AFTER UPDATE ON public.federation_peers FOR EACH ROW WHEN (((old.trust_tier IS DISTINCT FROM new.trust_tier) OR (old.enabled IS DISTINCT FROM new.enabled) OR (old.status IS DISTINCT FROM new.status) OR (old.blocked IS DISTINCT FROM new.blocked) OR (old.capabilities IS DISTINCT FROM new.capabilities))) EXECUTE FUNCTION public.federation_policy_peer_changed();


--
-- Name: federation_share_policies federation_policy_policy_inserted; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER federation_policy_policy_inserted AFTER INSERT ON public.federation_share_policies FOR EACH ROW EXECUTE FUNCTION public.federation_policy_policy_changed();


--
-- Name: federation_share_policies federation_policy_policy_updated; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER federation_policy_policy_updated AFTER UPDATE ON public.federation_share_policies FOR EACH ROW WHEN (((old.scope IS DISTINCT FROM new.scope) OR (old.expires_at IS DISTINCT FROM new.expires_at) OR (old.allow_original IS DISTINCT FROM new.allow_original) OR (old.allow_access_copies IS DISTINCT FROM new.allow_access_copies) OR (old.revoked_at IS DISTINCT FROM new.revoked_at))) EXECUTE FUNCTION public.federation_policy_policy_changed();


--
-- Name: post_assets federation_policy_post_assets_changed; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER federation_policy_post_assets_changed AFTER INSERT OR DELETE OR UPDATE ON public.post_assets FOR EACH ROW EXECUTE FUNCTION public.federation_policy_post_assets_changed();


--
-- Name: posts federation_policy_post_inserted; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER federation_policy_post_inserted AFTER INSERT ON public.posts FOR EACH ROW WHEN ((new.origin_server_id IS NULL)) EXECUTE FUNCTION public.federation_policy_post_changed();


--
-- Name: posts federation_policy_post_updated; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER federation_policy_post_updated AFTER UPDATE ON public.posts FOR EACH ROW WHEN ((((old.origin_server_id IS NULL) OR (new.origin_server_id IS NULL)) AND ((old.origin_server_id IS DISTINCT FROM new.origin_server_id) OR (old.deleted_at IS DISTINCT FROM new.deleted_at) OR (old.visibility IS DISTINCT FROM new.visibility) OR (old.state_id IS DISTINCT FROM new.state_id) OR (old.team_id IS DISTINCT FROM new.team_id) OR (old.cover_asset_id IS DISTINCT FROM new.cover_asset_id) OR (old.cover_thumbnail_asset_id IS DISTINCT FROM new.cover_thumbnail_asset_id)))) EXECUTE FUNCTION public.federation_policy_post_changed();


--
-- Name: federation_shares federation_policy_share_ended; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER federation_policy_share_ended AFTER UPDATE OF revoked_at ON public.federation_shares FOR EACH ROW WHEN (((old.revoked_at IS NULL) AND (new.revoked_at IS NOT NULL) AND (new.target_user_url IS NULL) AND (new.object_kind = ANY (ARRAY['asset'::text, 'post'::text])))) EXECUTE FUNCTION public.federation_policy_share_ended();


--
-- Name: workflow_states federation_policy_state_deleted; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER federation_policy_state_deleted AFTER DELETE ON public.workflow_states FOR EACH ROW EXECUTE FUNCTION public.federation_policy_reference_deleted();


--
-- Name: teams federation_policy_team_changed; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER federation_policy_team_changed AFTER DELETE OR UPDATE OF deleted_at ON public.teams FOR EACH ROW EXECUTE FUNCTION public.federation_policy_team_changed();


--
-- Name: asset_field_value federation_policy_value_changed; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER federation_policy_value_changed AFTER INSERT OR DELETE OR UPDATE ON public.asset_field_value FOR EACH ROW EXECUTE FUNCTION public.federation_policy_value_changed();


--
-- Name: federation_received_asset_fields federation_received_asset_fields_immutable_trg; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER federation_received_asset_fields_immutable_trg BEFORE UPDATE ON public.federation_received_asset_fields FOR EACH ROW EXECUTE FUNCTION public.federation_received_asset_fields_immutable();


--
-- Name: federation_received_assets federation_received_assets_chain_check_trg; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER federation_received_assets_chain_check_trg BEFORE INSERT OR UPDATE OF predecessor_id ON public.federation_received_assets
    FOR EACH ROW EXECUTE FUNCTION public.federation_received_assets_chain_check();


--
-- Name: federation_received_assets federation_received_assets_update_check_trg; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER federation_received_assets_update_check_trg BEFORE UPDATE ON public.federation_received_assets
    FOR EACH ROW EXECUTE FUNCTION public.federation_received_assets_update_check();


--
-- Name: federation_remote_actors federation_remote_actors_key_lifetime_insert_trg; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER federation_remote_actors_key_lifetime_insert_trg BEFORE INSERT ON public.federation_remote_actors FOR EACH ROW EXECUTE FUNCTION public.federation_remote_actors_key_lifetime_on_insert();


--
-- Name: federation_remote_actors federation_remote_actors_key_lifetime_update_trg; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER federation_remote_actors_key_lifetime_update_trg BEFORE UPDATE ON public.federation_remote_actors FOR EACH ROW WHEN (((old.peer_id IS DISTINCT FROM new.peer_id) OR (old.signing_public_key IS DISTINCT FROM new.signing_public_key) OR (old.key_lifetime IS DISTINCT FROM new.key_lifetime))) EXECUTE FUNCTION public.federation_remote_actors_key_lifetime_on_update();


--
-- Name: federation_shares federation_shares_policy_made_fixed; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER federation_shares_policy_made_fixed BEFORE UPDATE OF policy_made ON public.federation_shares FOR EACH ROW WHEN ((old.policy_made IS DISTINCT FROM new.policy_made)) EXECUTE FUNCTION public.federation_shares_policy_made_fixed();


--
-- Name: federation_received_asset_files federation_received_asset_files_commit_check_trg; Type: TRIGGER; Schema: public; Owner: -
--

CREATE CONSTRAINT TRIGGER federation_received_asset_files_commit_check_trg AFTER UPDATE ON public.federation_received_asset_files DEFERRABLE INITIALLY DEFERRED FOR EACH ROW WHEN (((new.role = 'access'::text) AND (old.state <> 'verified'::text) AND (new.state = 'verified'::text))) EXECUTE FUNCTION public.federation_received_asset_files_commit_check();


--
-- Name: federation_received_asset_files federation_received_asset_files_update_check_trg; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER federation_received_asset_files_update_check_trg BEFORE UPDATE ON public.federation_received_asset_files
    FOR EACH ROW EXECUTE FUNCTION public.federation_received_asset_files_update_check();


--
-- Name: federation_received_asset_files federation_received_asset_files_write_check_trg; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER federation_received_asset_files_write_check_trg BEFORE INSERT OR DELETE ON public.federation_received_asset_files
    FOR EACH ROW EXECUTE FUNCTION public.federation_received_asset_files_write_check();


--
-- Name: federation_received_asset_metadata federation_received_asset_metadata_immutable_trg; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER federation_received_asset_metadata_immutable_trg BEFORE UPDATE ON public.federation_received_asset_metadata FOR EACH ROW EXECUTE FUNCTION public.federation_received_asset_metadata_immutable();


--
-- Name: federation_received_asset_provenance federation_received_asset_provenance_file_check_trg; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER federation_received_asset_provenance_file_check_trg BEFORE INSERT ON public.federation_received_asset_provenance FOR EACH ROW EXECUTE FUNCTION public.federation_received_asset_provenance_file_check();


--
-- Name: federation_received_asset_provenance federation_received_asset_provenance_immutable_trg; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER federation_received_asset_provenance_immutable_trg BEFORE UPDATE ON public.federation_received_asset_provenance FOR EACH ROW EXECUTE FUNCTION public.federation_received_asset_provenance_immutable();


--
-- Name: federation_received_asset_revisions federation_received_asset_revisions_immutable_trg; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER federation_received_asset_revisions_immutable_trg BEFORE UPDATE ON public.federation_received_asset_revisions FOR EACH ROW EXECUTE FUNCTION public.federation_received_asset_revisions_immutable();


--
-- Name: federation_received_assets federation_received_assets_commit_check_trg; Type: TRIGGER; Schema: public; Owner: -
--

CREATE CONSTRAINT TRIGGER federation_received_assets_commit_check_trg AFTER INSERT OR UPDATE ON public.federation_received_assets
    DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION public.federation_received_assets_commit_check();


--
-- Name: storage_pins storage_pins_received_asset_insert_check_trg; Type: TRIGGER; Schema: public; Owner: -
--

CREATE CONSTRAINT TRIGGER storage_pins_received_asset_insert_check_trg AFTER INSERT ON public.storage_pins
    DEFERRABLE INITIALLY DEFERRED FOR EACH ROW WHEN ((new.pin_subject_type = 'federation_received_asset'::text))
    EXECUTE FUNCTION public.storage_pins_received_asset_commit_check();


--
-- Name: storage_pins storage_pins_received_asset_update_check_trg; Type: TRIGGER; Schema: public; Owner: -
--

CREATE CONSTRAINT TRIGGER storage_pins_received_asset_update_check_trg AFTER UPDATE ON public.storage_pins
    DEFERRABLE INITIALLY DEFERRED FOR EACH ROW
    WHEN (((old.pin_subject_type = 'federation_received_asset'::text) OR (new.pin_subject_type = 'federation_received_asset'::text)))
    EXECUTE FUNCTION public.storage_pins_received_asset_commit_check();


--
-- Name: storage_pins storage_pins_received_asset_delete_check_trg; Type: TRIGGER; Schema: public; Owner: -
--

CREATE CONSTRAINT TRIGGER storage_pins_received_asset_delete_check_trg AFTER DELETE ON public.storage_pins
    DEFERRABLE INITIALLY DEFERRED FOR EACH ROW WHEN ((old.pin_subject_type = 'federation_received_asset'::text))
    EXECUTE FUNCTION public.storage_pins_received_asset_commit_check();


--
-- Name: federation_received_assets federation_received_assets_after_delete_trg; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER federation_received_assets_after_delete_trg AFTER DELETE ON public.federation_received_assets
    FOR EACH ROW EXECUTE FUNCTION public.federation_received_assets_after_delete();


--
-- Name: federation_received_assets federation_received_assets_truncate_trg; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER federation_received_assets_truncate_trg AFTER TRUNCATE ON public.federation_received_assets
    FOR EACH STATEMENT EXECUTE FUNCTION public.federation_received_assets_after_truncate();


--
-- Name: field_definition field_definition_refuse_mirror_over_values; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER field_definition_refuse_mirror_over_values BEFORE INSERT OR UPDATE ON public.field_definition FOR EACH ROW EXECUTE FUNCTION public.refuse_mirror_over_existing_values();


--
-- Name: likes likes_maintain_counter_delete; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER likes_maintain_counter_delete AFTER DELETE ON public.likes FOR EACH ROW EXECUTE FUNCTION public.likes_after_delete();


--
-- Name: likes likes_maintain_counter_insert; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER likes_maintain_counter_insert AFTER INSERT ON public.likes FOR EACH ROW EXECUTE FUNCTION public.likes_after_insert();


--
-- Name: post_assets post_assets_ai_provenance_sync_trg; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER post_assets_ai_provenance_sync_trg AFTER INSERT OR DELETE OR UPDATE ON public.post_assets FOR EACH ROW EXECUTE FUNCTION public.post_assets_ai_provenance_sync();


--
-- Name: post_assets post_assets_mature_sync_trg; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER post_assets_mature_sync_trg AFTER INSERT OR DELETE OR UPDATE ON public.post_assets FOR EACH ROW EXECUTE FUNCTION public.post_assets_mature_sync();


--
-- Name: post_assets post_assets_search_text; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER post_assets_search_text AFTER INSERT OR DELETE OR UPDATE ON public.post_assets FOR EACH ROW EXECUTE FUNCTION public.post_assets_search_text_trigger();


--
-- Name: post_tags post_tags_search_text; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER post_tags_search_text AFTER INSERT OR DELETE OR UPDATE ON public.post_tags FOR EACH ROW EXECUTE FUNCTION public.post_tags_search_text_trigger();


--
-- Name: posts posts_cover_ai_provenance_sync_trg; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER posts_cover_ai_provenance_sync_trg AFTER INSERT OR UPDATE ON public.posts FOR EACH ROW EXECUTE FUNCTION public.posts_cover_ai_provenance_sync();


--
-- Name: posts posts_cover_mature_sync_trg; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER posts_cover_mature_sync_trg AFTER INSERT OR UPDATE ON public.posts FOR EACH ROW EXECUTE FUNCTION public.posts_cover_mature_sync();


--
-- Name: posts posts_search_text; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER posts_search_text AFTER INSERT OR UPDATE OF title, description ON public.posts FOR EACH ROW EXECUTE FUNCTION public.posts_search_text_trigger();


--
-- Name: posts social_sweep_after_post_delete; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER social_sweep_after_post_delete AFTER DELETE ON public.posts FOR EACH ROW EXECUTE FUNCTION public.social_sweep_on_post_delete();


--
-- Name: storage_format_identifications storage_format_identifications_guard_trg; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER storage_format_identifications_guard_trg BEFORE INSERT OR DELETE OR UPDATE ON public.storage_format_identifications FOR EACH ROW EXECUTE FUNCTION public.storage_format_identifications_guard();


--
-- Name: storage_variants storage_format_identify_on_original_trg; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER storage_format_identify_on_original_trg AFTER INSERT OR UPDATE ON public.storage_variants FOR EACH ROW EXECUTE FUNCTION public.storage_format_identify_on_original();


--
-- Name: asset_versions storage_format_identify_on_version_trg; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER storage_format_identify_on_version_trg AFTER INSERT ON public.asset_versions FOR EACH ROW EXECUTE FUNCTION public.storage_format_identify_on_version();


--
-- Name: team_parents team_parents_propagate_closure; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER team_parents_propagate_closure AFTER INSERT ON public.team_parents FOR EACH ROW EXECUTE FUNCTION public.team_parents_after_insert();


--
-- Name: team_parents team_parents_rebuild_on_delete; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER team_parents_rebuild_on_delete AFTER DELETE ON public.team_parents FOR EACH ROW EXECUTE FUNCTION public.team_parents_after_delete();


--
-- Name: team_parents team_parents_reject_cycle; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER team_parents_reject_cycle BEFORE INSERT ON public.team_parents FOR EACH ROW EXECUTE FUNCTION public.team_parents_before_insert();


--
-- Name: teams teams_self_closure; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER teams_self_closure AFTER INSERT ON public.teams FOR EACH ROW EXECUTE FUNCTION public.teams_insert_self_closure();


--
-- Name: ai_provider_call ai_provider_call_job_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.ai_provider_call
    ADD CONSTRAINT ai_provider_call_job_id_fkey FOREIGN KEY (job_id) REFERENCES public.jobs(id) ON DELETE SET NULL;


--
-- Name: asset_alternates asset_alternates_asset_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.asset_alternates
    ADD CONSTRAINT asset_alternates_asset_id_fkey FOREIGN KEY (asset_id) REFERENCES public.assets(id) ON DELETE CASCADE;


--
-- Name: asset_alternates asset_alternates_object_hash_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.asset_alternates
    ADD CONSTRAINT asset_alternates_object_hash_fkey FOREIGN KEY (object_hash) REFERENCES public.storage_objects(hash) ON DELETE RESTRICT;


--
-- Name: asset_companions asset_companions_asset_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.asset_companions
    ADD CONSTRAINT asset_companions_asset_id_fkey FOREIGN KEY (asset_id) REFERENCES public.assets(id) ON DELETE CASCADE;


--
-- Name: asset_companions asset_companions_object_hash_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.asset_companions
    ADD CONSTRAINT asset_companions_object_hash_fkey FOREIGN KEY (object_hash) REFERENCES public.storage_objects(hash) ON DELETE RESTRICT;


--
-- Name: asset_embedding_d768 asset_embedding_d768_asset_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.asset_embedding_d768
    ADD CONSTRAINT asset_embedding_d768_asset_id_fkey FOREIGN KEY (asset_id) REFERENCES public.assets(id) ON DELETE CASCADE;


--
-- Name: asset_field_value asset_field_value_asset_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.asset_field_value
    ADD CONSTRAINT asset_field_value_asset_id_fkey FOREIGN KEY (asset_id) REFERENCES public.assets(id) ON DELETE CASCADE;


--
-- Name: asset_field_value asset_field_value_field_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.asset_field_value
    ADD CONSTRAINT asset_field_value_field_id_fkey FOREIGN KEY (field_id) REFERENCES public.field_definition(id) ON DELETE CASCADE;


--
-- Name: asset_field_value_history asset_field_value_history_asset_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.asset_field_value_history
    ADD CONSTRAINT asset_field_value_history_asset_id_fkey FOREIGN KEY (asset_id) REFERENCES public.assets(id) ON DELETE CASCADE;


--
-- Name: asset_field_value_history asset_field_value_history_field_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.asset_field_value_history
    ADD CONSTRAINT asset_field_value_history_field_id_fkey FOREIGN KEY (field_id) REFERENCES public.field_definition(id) ON DELETE CASCADE;


--
-- Name: asset_subtitle_tracks asset_subtitle_tracks_asset_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.asset_subtitle_tracks
    ADD CONSTRAINT asset_subtitle_tracks_asset_id_fkey FOREIGN KEY (asset_id) REFERENCES public.assets(id) ON DELETE CASCADE;


--
-- Name: asset_tag asset_tag_asset_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.asset_tag
    ADD CONSTRAINT asset_tag_asset_id_fkey FOREIGN KEY (asset_id) REFERENCES public.assets(id) ON DELETE CASCADE;


--
-- Name: asset_type_acls asset_type_acls_asset_type_ref_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.asset_type_acls
    ADD CONSTRAINT asset_type_acls_asset_type_ref_fkey FOREIGN KEY (asset_type_ref) REFERENCES public.asset_types(ref) ON DELETE CASCADE;


--
-- Name: asset_visual_embedding asset_visual_embedding_asset_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.asset_visual_embedding
    ADD CONSTRAINT asset_visual_embedding_asset_id_fkey FOREIGN KEY (asset_id) REFERENCES public.assets(id) ON DELETE CASCADE;


--
-- Name: assets assets_asset_type_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.assets
    ADD CONSTRAINT assets_asset_type_fkey FOREIGN KEY (asset_type) REFERENCES public.asset_types(ref) ON DELETE RESTRICT;


--
-- Name: assets assets_current_version_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.assets
    ADD CONSTRAINT assets_current_version_fkey FOREIGN KEY (id, current_version_id) REFERENCES public.asset_versions(asset_id, id) DEFERRABLE INITIALLY DEFERRED;


--
-- Name: assets assets_file_hash_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.assets
    ADD CONSTRAINT assets_file_hash_fkey FOREIGN KEY (file_hash) REFERENCES public.storage_objects(hash) ON DELETE SET NULL;


--
-- Name: assets assets_state_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.assets
    ADD CONSTRAINT assets_state_id_fkey FOREIGN KEY (state_id) REFERENCES public.workflow_states(id) ON DELETE SET NULL;


--
-- Name: assets assets_team_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.assets
    ADD CONSTRAINT assets_team_id_fkey FOREIGN KEY (team_id) REFERENCES public.teams(id) ON DELETE SET NULL;


--
-- Name: brush_pack_stamps brush_pack_stamps_pack_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.brush_pack_stamps
    ADD CONSTRAINT brush_pack_stamps_pack_id_fkey FOREIGN KEY (pack_id) REFERENCES public.brush_packs(id) ON DELETE CASCADE;


--
-- Name: brush_packs brush_packs_owner_user_ref_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.brush_packs
    ADD CONSTRAINT brush_packs_owner_user_ref_fkey FOREIGN KEY (owner_user_ref) REFERENCES public."user"(ref) ON DELETE CASCADE;


--
-- Name: collection_acls collection_acls_collection_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.collection_acls
    ADD CONSTRAINT collection_acls_collection_id_fkey FOREIGN KEY (collection_id) REFERENCES public.collections(id) ON DELETE CASCADE;


--
-- Name: collection_field_value collection_field_value_collection_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.collection_field_value
    ADD CONSTRAINT collection_field_value_collection_id_fkey FOREIGN KEY (collection_id) REFERENCES public.collections(id) ON DELETE CASCADE;


--
-- Name: collection_field_value collection_field_value_field_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.collection_field_value
    ADD CONSTRAINT collection_field_value_field_id_fkey FOREIGN KEY (field_id) REFERENCES public.field_definition(id) ON DELETE CASCADE;


--
-- Name: collection_field_value_history collection_field_value_history_collection_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.collection_field_value_history
    ADD CONSTRAINT collection_field_value_history_collection_id_fkey FOREIGN KEY (collection_id) REFERENCES public.collections(id) ON DELETE CASCADE;


--
-- Name: collection_field_value_history collection_field_value_history_field_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.collection_field_value_history
    ADD CONSTRAINT collection_field_value_history_field_id_fkey FOREIGN KEY (field_id) REFERENCES public.field_definition(id) ON DELETE CASCADE;


--
-- Name: collection_posts collection_posts_collection_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.collection_posts
    ADD CONSTRAINT collection_posts_collection_id_fkey FOREIGN KEY (collection_id) REFERENCES public.collections(id) ON DELETE CASCADE;


--
-- Name: collection_posts collection_posts_post_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.collection_posts
    ADD CONSTRAINT collection_posts_post_id_fkey FOREIGN KEY (post_id) REFERENCES public.posts(id) ON DELETE CASCADE;


--
-- Name: collection_resources collection_resources_asset_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.collection_resources
    ADD CONSTRAINT collection_resources_asset_id_fkey FOREIGN KEY (asset_id) REFERENCES public.assets(id) ON DELETE CASCADE;


--
-- Name: collection_resources collection_resources_collection_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.collection_resources
    ADD CONSTRAINT collection_resources_collection_id_fkey FOREIGN KEY (collection_id) REFERENCES public.collections(id) ON DELETE CASCADE;


--
-- Name: collections collections_cover_asset_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.collections
    ADD CONSTRAINT collections_cover_asset_id_fkey FOREIGN KEY (cover_asset_id) REFERENCES public.assets(id) ON DELETE SET NULL;


--
-- Name: collections collections_featured_cover_asset_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.collections
    ADD CONSTRAINT collections_featured_cover_asset_id_fkey FOREIGN KEY (featured_cover_asset_id) REFERENCES public.assets(id) ON DELETE SET NULL;


--
-- Name: comments comments_parent_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.comments
    ADD CONSTRAINT comments_parent_id_fkey FOREIGN KEY (parent_id) REFERENCES public.comments(id) ON DELETE CASCADE;


--
-- Name: comments comments_peer_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.comments
    ADD CONSTRAINT comments_peer_id_fkey FOREIGN KEY (peer_id) REFERENCES public.federation_peers(id) ON DELETE CASCADE;


--
-- Name: creative_lineage creative_lineage_derivative_asset_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.creative_lineage
    ADD CONSTRAINT creative_lineage_derivative_asset_id_fkey FOREIGN KEY (derivative_asset_id) REFERENCES public.assets(id) ON DELETE CASCADE;


--
-- Name: creative_lineage creative_lineage_source_asset_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.creative_lineage
    ADD CONSTRAINT creative_lineage_source_asset_id_fkey FOREIGN KEY (source_asset_id) REFERENCES public.assets(id) ON DELETE CASCADE;


--
-- Name: digest_queue digest_queue_notification_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.digest_queue
    ADD CONSTRAINT digest_queue_notification_id_fkey FOREIGN KEY (notification_id) REFERENCES public.notifications(id) ON DELETE CASCADE;


--
-- Name: digest_queue digest_queue_user_ref_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.digest_queue
    ADD CONSTRAINT digest_queue_user_ref_fkey FOREIGN KEY (user_ref) REFERENCES public."user"(ref) ON DELETE CASCADE;


--
-- Name: email_template email_template_updated_by_user_ref_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.email_template
    ADD CONSTRAINT email_template_updated_by_user_ref_fkey FOREIGN KEY (updated_by_user_ref) REFERENCES public."user"(ref) ON DELETE SET NULL;


--
-- Name: email_verification_token email_verification_token_user_ref_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.email_verification_token
    ADD CONSTRAINT email_verification_token_user_ref_fkey FOREIGN KEY (user_ref) REFERENCES public."user"(ref) ON DELETE CASCADE;


--
-- Name: extraction_failure extraction_failure_asset_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.extraction_failure
    ADD CONSTRAINT extraction_failure_asset_id_fkey FOREIGN KEY (asset_id) REFERENCES public.assets(id) ON DELETE CASCADE;


--
-- Name: featured_items featured_items_band_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.featured_items
    ADD CONSTRAINT featured_items_band_id_fkey FOREIGN KEY (band_id) REFERENCES public.promo_bands(id) ON DELETE CASCADE;


--
-- Name: featured_items featured_items_team_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.featured_items
    ADD CONSTRAINT featured_items_team_id_fkey FOREIGN KEY (team_id) REFERENCES public.teams(id) ON DELETE CASCADE;


--
-- Name: federation_abuse_reports federation_abuse_reports_decided_by_user_ref_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.federation_abuse_reports
    ADD CONSTRAINT federation_abuse_reports_decided_by_user_ref_fkey FOREIGN KEY (decided_by_user_ref) REFERENCES public."user"(ref) ON DELETE SET NULL;


--
-- Name: federation_abuse_reports federation_abuse_reports_reporter_user_ref_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.federation_abuse_reports
    ADD CONSTRAINT federation_abuse_reports_reporter_user_ref_fkey FOREIGN KEY (reporter_user_ref) REFERENCES public."user"(ref) ON DELETE CASCADE;


--
-- Name: federation_directory_entries federation_directory_entries_directory_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.federation_directory_entries
    ADD CONSTRAINT federation_directory_entries_directory_id_fkey FOREIGN KEY (directory_id) REFERENCES public.federation_directories(id) ON DELETE CASCADE;


--
-- Name: federation_dispatch_work federation_dispatch_work_activity_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.federation_dispatch_work
    ADD CONSTRAINT federation_dispatch_work_activity_id_fkey FOREIGN KEY (activity_id) REFERENCES public.activities(id) ON DELETE CASCADE;


--
-- Name: federation_field_mapping_approvals federation_field_mapping_approvals_approved_by_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.federation_field_mapping_approvals
    ADD CONSTRAINT federation_field_mapping_approvals_approved_by_fkey FOREIGN KEY (approved_by_user_ref) REFERENCES public."user"(ref) ON DELETE SET NULL;


--
-- Name: federation_field_mapping_approvals federation_field_mapping_approvals_ended_by_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.federation_field_mapping_approvals
    ADD CONSTRAINT federation_field_mapping_approvals_ended_by_fkey FOREIGN KEY (ended_by_user_ref) REFERENCES public."user"(ref) ON DELETE SET NULL;


--
-- Name: federation_field_mapping_approvals federation_field_mapping_approvals_field_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.federation_field_mapping_approvals
    ADD CONSTRAINT federation_field_mapping_approvals_field_fkey FOREIGN KEY (local_field_id) REFERENCES public.field_definition(id) ON DELETE CASCADE;


--
-- Name: federation_field_mapping_approvals federation_field_mapping_approvals_peer_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.federation_field_mapping_approvals
    ADD CONSTRAINT federation_field_mapping_approvals_peer_fkey FOREIGN KEY (peer_id) REFERENCES public.federation_peers(id) ON DELETE CASCADE;


--
-- Name: federation_field_mapping_approvals federation_field_mapping_approvals_predecessor_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.federation_field_mapping_approvals
    ADD CONSTRAINT federation_field_mapping_approvals_predecessor_fkey FOREIGN KEY (predecessor_id, peer_id, field_code) REFERENCES public.federation_field_mapping_approvals(id, peer_id, field_code) ON DELETE CASCADE;


--
-- Name: federation_field_mapping_approvals federation_field_mapping_approvals_receipt_item_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.federation_field_mapping_approvals
    ADD CONSTRAINT federation_field_mapping_approvals_receipt_item_fkey FOREIGN KEY (receipt_id, receipt_ordinal) REFERENCES public.field_schema_import_receipt_item(receipt_id, ordinal) ON DELETE RESTRICT;


--
-- Name: federation_field_value_sharing federation_field_value_sharing_field_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.federation_field_value_sharing
    ADD CONSTRAINT federation_field_value_sharing_field_fkey FOREIGN KEY (field_id) REFERENCES public.field_definition(id) ON DELETE CASCADE;


--
-- Name: federation_field_value_sharing federation_field_value_sharing_shared_by_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.federation_field_value_sharing
    ADD CONSTRAINT federation_field_value_sharing_shared_by_fkey FOREIGN KEY (shared_by_user_ref) REFERENCES public."user"(ref) ON DELETE SET NULL;


--
-- Name: federation_inbox federation_inbox_correlation_activity_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.federation_inbox
    ADD CONSTRAINT federation_inbox_correlation_activity_id_fkey FOREIGN KEY (correlation_activity_id) REFERENCES public.activities(id) ON DELETE SET NULL;


--
-- Name: federation_inbox federation_inbox_peer_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.federation_inbox
    ADD CONSTRAINT federation_inbox_peer_id_fkey FOREIGN KEY (peer_id) REFERENCES public.federation_peers(id) ON DELETE CASCADE;


--
-- Name: federation_origin_fixity_work federation_origin_fixity_work_event_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.federation_origin_fixity_work
    ADD CONSTRAINT federation_origin_fixity_work_event_fkey FOREIGN KEY (preservation_event_id) REFERENCES public.asset_preservation_events(id) ON DELETE CASCADE;


--
-- Name: federation_origin_fixity_work federation_origin_fixity_work_peer_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.federation_origin_fixity_work
    ADD CONSTRAINT federation_origin_fixity_work_peer_fkey FOREIGN KEY (peer_id) REFERENCES public.federation_peers(id) ON DELETE CASCADE;


--
-- Name: federation_outbox federation_outbox_activity_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.federation_outbox
    ADD CONSTRAINT federation_outbox_activity_id_fkey FOREIGN KEY (activity_id) REFERENCES public.activities(id) ON DELETE CASCADE;


--
-- Name: federation_outbox federation_outbox_peer_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.federation_outbox
    ADD CONSTRAINT federation_outbox_peer_id_fkey FOREIGN KEY (peer_id) REFERENCES public.federation_peers(id) ON DELETE CASCADE;


--
-- Name: federation_peer_suggestions federation_peer_suggestions_source_peer_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.federation_peer_suggestions
    ADD CONSTRAINT federation_peer_suggestions_source_peer_id_fkey FOREIGN KEY (source_peer_id) REFERENCES public.federation_peers(id) ON DELETE CASCADE;


--
-- Name: federation_received_asset_metadata federation_received_asset_metadata_revision_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.federation_received_asset_metadata
    ADD CONSTRAINT federation_received_asset_metadata_revision_id_fkey FOREIGN KEY (revision_id) REFERENCES public.federation_received_asset_revisions(id) ON DELETE CASCADE;


--
-- Name: federation_received_asset_revisions federation_received_asset_revisions_peer_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.federation_received_asset_revisions
    ADD CONSTRAINT federation_received_asset_revisions_peer_id_fkey FOREIGN KEY (peer_id) REFERENCES public.federation_peers(id) ON DELETE CASCADE;


--
-- Name: federation_remote_actors federation_remote_actors_peer_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.federation_remote_actors
    ADD CONSTRAINT federation_remote_actors_peer_id_fkey FOREIGN KEY (peer_id) REFERENCES public.federation_peers(id) ON DELETE CASCADE;


--
-- Name: federation_remote_comment_edits federation_remote_comment_edits_comment_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.federation_remote_comment_edits
    ADD CONSTRAINT federation_remote_comment_edits_comment_id_fkey FOREIGN KEY (comment_id) REFERENCES public.comments(id) ON DELETE CASCADE;


--
-- Name: federation_remote_comment_pending_edits federation_remote_comment_pending_edits_peer_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.federation_remote_comment_pending_edits
    ADD CONSTRAINT federation_remote_comment_pending_edits_peer_id_fkey FOREIGN KEY (peer_id) REFERENCES public.federation_peers(id) ON DELETE CASCADE;


--
-- Name: federation_remote_comment_tombstones federation_remote_comment_tombstones_peer_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.federation_remote_comment_tombstones
    ADD CONSTRAINT federation_remote_comment_tombstones_peer_id_fkey FOREIGN KEY (peer_id) REFERENCES public.federation_peers(id) ON DELETE CASCADE;


--
-- Name: federation_remote_encryption_key_lists federation_remote_encryption_key_lists_actor_uri_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.federation_remote_encryption_key_lists
    ADD CONSTRAINT federation_remote_encryption_key_lists_actor_uri_fkey FOREIGN KEY (actor_uri) REFERENCES public.federation_remote_actors(actor_uri) ON DELETE CASCADE;


--
-- Name: federation_remote_encryption_key_lists federation_remote_encryption_key_lists_peer_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.federation_remote_encryption_key_lists
    ADD CONSTRAINT federation_remote_encryption_key_lists_peer_id_fkey FOREIGN KEY (peer_id) REFERENCES public.federation_peers(id) ON DELETE CASCADE;


--
-- Name: federation_remote_encryption_key_observations federation_remote_encryption_key_observations_actor_uri_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.federation_remote_encryption_key_observations
    ADD CONSTRAINT federation_remote_encryption_key_observations_actor_uri_fkey FOREIGN KEY (actor_uri) REFERENCES public.federation_remote_actors(actor_uri) ON DELETE CASCADE;


--
-- Name: federation_remote_encryption_key_observations federation_remote_encryption_key_observations_peer_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.federation_remote_encryption_key_observations
    ADD CONSTRAINT federation_remote_encryption_key_observations_peer_id_fkey FOREIGN KEY (peer_id) REFERENCES public.federation_peers(id) ON DELETE CASCADE;


--
-- Name: federation_remote_likes federation_remote_likes_peer_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.federation_remote_likes
    ADD CONSTRAINT federation_remote_likes_peer_id_fkey FOREIGN KEY (peer_id) REFERENCES public.federation_peers(id) ON DELETE CASCADE;


--
-- Name: federation_share_dispatch_unsupported federation_share_dispatch_unsupported_activity_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.federation_share_dispatch_unsupported
    ADD CONSTRAINT federation_share_dispatch_unsupported_activity_id_fkey FOREIGN KEY (activity_id) REFERENCES public.activities(id) ON DELETE CASCADE;


--
-- Name: federation_share_dispatch_unsupported federation_share_dispatch_unsupported_peer_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.federation_share_dispatch_unsupported
    ADD CONSTRAINT federation_share_dispatch_unsupported_peer_id_fkey FOREIGN KEY (peer_id) REFERENCES public.federation_peers(id) ON DELETE CASCADE;


--
-- Name: federation_share_policies federation_share_policies_peer_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.federation_share_policies
    ADD CONSTRAINT federation_share_policies_peer_id_fkey FOREIGN KEY (peer_id) REFERENCES public.federation_peers(id) ON DELETE CASCADE;


--
-- Name: federation_share_policy_criteria federation_share_policy_criteria_policy_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.federation_share_policy_criteria
    ADD CONSTRAINT federation_share_policy_criteria_policy_id_fkey FOREIGN KEY (policy_id) REFERENCES public.federation_share_policies(id) ON DELETE CASCADE;


--
-- Name: federation_share_policy_exclusions federation_share_policy_exclusions_policy_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.federation_share_policy_exclusions
    ADD CONSTRAINT federation_share_policy_exclusions_policy_id_fkey FOREIGN KEY (policy_id) REFERENCES public.federation_share_policies(id) ON DELETE CASCADE;


--
-- Name: federation_share_policy_links federation_share_policy_links_policy_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.federation_share_policy_links
    ADD CONSTRAINT federation_share_policy_links_policy_id_fkey FOREIGN KEY (policy_id) REFERENCES public.federation_share_policies(id) ON DELETE CASCADE;


--
-- Name: federation_share_policy_links federation_share_policy_links_share_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.federation_share_policy_links
    ADD CONSTRAINT federation_share_policy_links_share_id_fkey FOREIGN KEY (share_id) REFERENCES public.federation_shares(id) ON DELETE CASCADE;


--
-- Name: federation_shares federation_shares_granted_activity_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.federation_shares
    ADD CONSTRAINT federation_shares_granted_activity_id_fkey FOREIGN KEY (granted_activity_id) REFERENCES public.activities(id) ON DELETE RESTRICT;


--
-- Name: federation_shares federation_shares_peer_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.federation_shares
    ADD CONSTRAINT federation_shares_peer_id_fkey FOREIGN KEY (peer_id) REFERENCES public.federation_peers(id) ON DELETE CASCADE;


--
-- Name: federation_shares federation_shares_revoked_activity_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.federation_shares
    ADD CONSTRAINT federation_shares_revoked_activity_id_fkey FOREIGN KEY (revoked_activity_id) REFERENCES public.activities(id) ON DELETE RESTRICT;


--
-- Name: federation_user_keys federation_user_keys_rotated_by_user_ref_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.federation_user_keys
    ADD CONSTRAINT federation_user_keys_rotated_by_user_ref_fkey FOREIGN KEY (rotated_by_user_ref) REFERENCES public."user"(ref) ON DELETE SET NULL;


--
-- Name: federation_user_keys federation_user_keys_user_ref_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.federation_user_keys
    ADD CONSTRAINT federation_user_keys_user_ref_fkey FOREIGN KEY (user_ref) REFERENCES public."user"(ref) ON DELETE CASCADE;


--
-- Name: field_default_override field_default_override_field_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.field_default_override
    ADD CONSTRAINT field_default_override_field_id_fkey FOREIGN KEY (field_id) REFERENCES public.field_definition(id) ON DELETE CASCADE;


--
-- Name: field_default_override field_default_override_team_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.field_default_override
    ADD CONSTRAINT field_default_override_team_id_fkey FOREIGN KEY (team_id) REFERENCES public.teams(id) ON DELETE CASCADE;


--
-- Name: field_definition field_definition_deprecated_replacement_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.field_definition
    ADD CONSTRAINT field_definition_deprecated_replacement_id_fkey FOREIGN KEY (deprecated_replacement_id) REFERENCES public.field_definition(id) ON DELETE RESTRICT;


--
-- Name: likes likes_peer_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.likes
    ADD CONSTRAINT likes_peer_id_fkey FOREIGN KEY (peer_id) REFERENCES public.federation_peers(id) ON DELETE CASCADE;


--
-- Name: mcp_server_tool_grant mcp_server_tool_grant_server_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.mcp_server_tool_grant
    ADD CONSTRAINT mcp_server_tool_grant_server_id_fkey FOREIGN KEY (server_id) REFERENCES public.mcp_server_registration(id) ON DELETE CASCADE;


--
-- Name: metadata_backfill_run metadata_backfill_run_started_by_user_ref_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.metadata_backfill_run
    ADD CONSTRAINT metadata_backfill_run_started_by_user_ref_fkey FOREIGN KEY (started_by_user_ref) REFERENCES public."user"(ref) ON DELETE SET NULL;


--
-- Name: metadata_batch_preview metadata_batch_preview_field_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.metadata_batch_preview
    ADD CONSTRAINT metadata_batch_preview_field_id_fkey FOREIGN KEY (field_id) REFERENCES public.field_definition(id) ON DELETE CASCADE;


--
-- Name: post_acls post_acls_post_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.post_acls
    ADD CONSTRAINT post_acls_post_id_fkey FOREIGN KEY (post_id) REFERENCES public.posts(id) ON DELETE CASCADE;


--
-- Name: post_assets post_assets_asset_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.post_assets
    ADD CONSTRAINT post_assets_asset_id_fkey FOREIGN KEY (asset_id) REFERENCES public.assets(id) ON DELETE CASCADE;


--
-- Name: post_assets post_assets_post_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.post_assets
    ADD CONSTRAINT post_assets_post_id_fkey FOREIGN KEY (post_id) REFERENCES public.posts(id) ON DELETE CASCADE;


--
-- Name: post_tags post_tags_post_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.post_tags
    ADD CONSTRAINT post_tags_post_id_fkey FOREIGN KEY (post_id) REFERENCES public.posts(id) ON DELETE CASCADE;


--
-- Name: posts posts_cover_asset_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.posts
    ADD CONSTRAINT posts_cover_asset_id_fkey FOREIGN KEY (cover_asset_id) REFERENCES public.assets(id) ON DELETE SET NULL;


--
-- Name: posts posts_cover_thumbnail_asset_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.posts
    ADD CONSTRAINT posts_cover_thumbnail_asset_id_fkey FOREIGN KEY (cover_thumbnail_asset_id) REFERENCES public.assets(id) ON DELETE SET NULL;


--
-- Name: posts posts_state_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.posts
    ADD CONSTRAINT posts_state_id_fkey FOREIGN KEY (state_id) REFERENCES public.workflow_states(id) ON DELETE SET NULL;


--
-- Name: posts posts_team_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.posts
    ADD CONSTRAINT posts_team_id_fkey FOREIGN KEY (team_id) REFERENCES public.teams(id) ON DELETE SET NULL;


--
-- Name: resource_request resource_request_decided_by_user_ref_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.resource_request
    ADD CONSTRAINT resource_request_decided_by_user_ref_fkey FOREIGN KEY (decided_by_user_ref) REFERENCES public."user"(ref) ON DELETE SET NULL;


--
-- Name: resource_request resource_request_requested_capability_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.resource_request
    ADD CONSTRAINT resource_request_requested_capability_fkey FOREIGN KEY (requested_capability) REFERENCES public.capabilities(code) ON DELETE RESTRICT;


--
-- Name: resource_request resource_request_requester_user_ref_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.resource_request
    ADD CONSTRAINT resource_request_requester_user_ref_fkey FOREIGN KEY (requester_user_ref) REFERENCES public."user"(ref) ON DELETE CASCADE;


--
-- Name: role_capabilities role_capabilities_capability_code_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.role_capabilities
    ADD CONSTRAINT role_capabilities_capability_code_fkey FOREIGN KEY (capability_code) REFERENCES public.capabilities(code) ON DELETE CASCADE;


--
-- Name: role_capabilities role_capabilities_role_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.role_capabilities
    ADD CONSTRAINT role_capabilities_role_id_fkey FOREIGN KEY (role_id) REFERENCES public.roles(id) ON DELETE CASCADE;


--
-- Name: roles roles_parent_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.roles
    ADD CONSTRAINT roles_parent_id_fkey FOREIGN KEY (parent_id) REFERENCES public.roles(id) ON DELETE SET NULL;


--
-- Name: saved_search saved_search_owner_user_ref_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.saved_search
    ADD CONSTRAINT saved_search_owner_user_ref_fkey FOREIGN KEY (owner_user_ref) REFERENCES public."user"(ref) ON DELETE CASCADE;


--
-- Name: search_feedback search_feedback_hit_asset_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.search_feedback
    ADD CONSTRAINT search_feedback_hit_asset_id_fkey FOREIGN KEY (hit_asset_id) REFERENCES public.assets(id) ON DELETE CASCADE;


--
-- Name: search_feedback search_feedback_user_ref_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.search_feedback
    ADD CONSTRAINT search_feedback_user_ref_fkey FOREIGN KEY (user_ref) REFERENCES public."user"(ref) ON DELETE CASCADE;


--
-- Name: search_reindex_run search_reindex_run_started_by_user_ref_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.search_reindex_run
    ADD CONSTRAINT search_reindex_run_started_by_user_ref_fkey FOREIGN KEY (started_by_user_ref) REFERENCES public."user"(ref) ON DELETE SET NULL;


--
-- Name: search_visual_backfill_run search_visual_backfill_run_started_by_user_ref_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.search_visual_backfill_run
    ADD CONSTRAINT search_visual_backfill_run_started_by_user_ref_fkey FOREIGN KEY (started_by_user_ref) REFERENCES public."user"(ref) ON DELETE SET NULL;


--
-- Name: sessions sessions_impersonated_by_user_ref_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.sessions
    ADD CONSTRAINT sessions_impersonated_by_user_ref_fkey FOREIGN KEY (impersonated_by_user_ref) REFERENCES public."user"(ref) ON DELETE SET NULL;


--
-- Name: site_text site_text_updated_by_user_ref_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.site_text
    ADD CONSTRAINT site_text_updated_by_user_ref_fkey FOREIGN KEY (updated_by_user_ref) REFERENCES public."user"(ref) ON DELETE SET NULL;


--
-- Name: storage_format_identifications storage_format_identifications_object_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.storage_format_identifications
    ADD CONSTRAINT storage_format_identifications_object_fkey FOREIGN KEY (object_hash) REFERENCES public.storage_objects(hash) ON DELETE CASCADE;


--
-- Name: storage_pins storage_pins_object_hash_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.storage_pins
    ADD CONSTRAINT storage_pins_object_hash_fkey FOREIGN KEY (object_hash) REFERENCES public.storage_objects(hash) ON DELETE RESTRICT;


--
-- Name: storage_sweep_findings storage_sweep_findings_run_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.storage_sweep_findings
    ADD CONSTRAINT storage_sweep_findings_run_id_fkey FOREIGN KEY (run_id) REFERENCES public.storage_sweep_runs(id) ON DELETE CASCADE;


--
-- Name: storage_variants storage_variants_object_hash_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.storage_variants
    ADD CONSTRAINT storage_variants_object_hash_fkey FOREIGN KEY (object_hash) REFERENCES public.storage_objects(hash) ON DELETE CASCADE;


--
-- Name: tag_follows tag_follows_user_ref_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.tag_follows
    ADD CONSTRAINT tag_follows_user_ref_fkey FOREIGN KEY (user_ref) REFERENCES public."user"(ref) ON DELETE CASCADE;


--
-- Name: team_closure team_closure_ancestor_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.team_closure
    ADD CONSTRAINT team_closure_ancestor_id_fkey FOREIGN KEY (ancestor_id) REFERENCES public.teams(id) ON DELETE CASCADE;


--
-- Name: team_closure team_closure_descendant_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.team_closure
    ADD CONSTRAINT team_closure_descendant_id_fkey FOREIGN KEY (descendant_id) REFERENCES public.teams(id) ON DELETE CASCADE;


--
-- Name: team_follows team_follows_team_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.team_follows
    ADD CONSTRAINT team_follows_team_id_fkey FOREIGN KEY (team_id) REFERENCES public.teams(id) ON DELETE CASCADE;


--
-- Name: team_follows team_follows_user_ref_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.team_follows
    ADD CONSTRAINT team_follows_user_ref_fkey FOREIGN KEY (user_ref) REFERENCES public."user"(ref) ON DELETE CASCADE;


--
-- Name: team_memberships team_memberships_team_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.team_memberships
    ADD CONSTRAINT team_memberships_team_id_fkey FOREIGN KEY (team_id) REFERENCES public.teams(id) ON DELETE CASCADE;


--
-- Name: team_parents team_parents_child_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.team_parents
    ADD CONSTRAINT team_parents_child_id_fkey FOREIGN KEY (child_id) REFERENCES public.teams(id) ON DELETE CASCADE;


--
-- Name: team_parents team_parents_parent_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.team_parents
    ADD CONSTRAINT team_parents_parent_id_fkey FOREIGN KEY (parent_id) REFERENCES public.teams(id) ON DELETE CASCADE;


--
-- Name: teams teams_hero_asset_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.teams
    ADD CONSTRAINT teams_hero_asset_id_fkey FOREIGN KEY (hero_asset_id) REFERENCES public.assets(id) ON DELETE SET NULL;


--
-- Name: user_capability_grants user_capability_grants_capability_code_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.user_capability_grants
    ADD CONSTRAINT user_capability_grants_capability_code_fkey FOREIGN KEY (capability_code) REFERENCES public.capabilities(code) ON DELETE CASCADE;


--
-- Name: user_capability_grants user_capability_grants_request_ref_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.user_capability_grants
    ADD CONSTRAINT user_capability_grants_request_ref_fkey FOREIGN KEY (request_ref) REFERENCES public.resource_request(id) ON DELETE SET NULL;


--
-- Name: user_capability_grants user_capability_grants_team_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.user_capability_grants
    ADD CONSTRAINT user_capability_grants_team_id_fkey FOREIGN KEY (team_id) REFERENCES public.teams(id) ON DELETE CASCADE;


--
-- Name: user_capability_revokes user_capability_revokes_capability_code_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.user_capability_revokes
    ADD CONSTRAINT user_capability_revokes_capability_code_fkey FOREIGN KEY (capability_code) REFERENCES public.capabilities(code) ON DELETE CASCADE;


--
-- Name: user_capability_revokes user_capability_revokes_team_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.user_capability_revokes
    ADD CONSTRAINT user_capability_revokes_team_id_fkey FOREIGN KEY (team_id) REFERENCES public.teams(id) ON DELETE CASCADE;


--
-- Name: user_roles user_role_role_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.user_roles
    ADD CONSTRAINT user_role_role_id_fkey FOREIGN KEY (role_id) REFERENCES public.roles(id) ON DELETE CASCADE;


--
-- Name: user_roles user_roles_team_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.user_roles
    ADD CONSTRAINT user_roles_team_id_fkey FOREIGN KEY (team_id) REFERENCES public.teams(id) ON DELETE CASCADE;


--
-- Name: user_totp_recovery_code user_totp_recovery_code_user_ref_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.user_totp_recovery_code
    ADD CONSTRAINT user_totp_recovery_code_user_ref_fkey FOREIGN KEY (user_ref) REFERENCES public."user"(ref) ON DELETE CASCADE;


--
-- Name: user_totp user_totp_user_ref_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.user_totp
    ADD CONSTRAINT user_totp_user_ref_fkey FOREIGN KEY (user_ref) REFERENCES public."user"(ref) ON DELETE CASCADE;


--
-- Name: workflow_audit workflow_audit_from_state_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.workflow_audit
    ADD CONSTRAINT workflow_audit_from_state_id_fkey FOREIGN KEY (from_state_id) REFERENCES public.workflow_states(id) ON DELETE SET NULL;


--
-- Name: workflow_audit workflow_audit_to_state_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.workflow_audit
    ADD CONSTRAINT workflow_audit_to_state_id_fkey FOREIGN KEY (to_state_id) REFERENCES public.workflow_states(id) ON DELETE SET NULL;


--
-- Name: workflow_transitions workflow_transitions_from_state_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.workflow_transitions
    ADD CONSTRAINT workflow_transitions_from_state_id_fkey FOREIGN KEY (from_state_id) REFERENCES public.workflow_states(id) ON DELETE CASCADE;


--
-- Name: workflow_transitions workflow_transitions_required_capability_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.workflow_transitions
    ADD CONSTRAINT workflow_transitions_required_capability_fkey FOREIGN KEY (required_capability) REFERENCES public.capabilities(code) ON DELETE SET NULL;


--
-- Name: workflow_transitions workflow_transitions_to_state_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.workflow_transitions
    ADD CONSTRAINT workflow_transitions_to_state_id_fkey FOREIGN KEY (to_state_id) REFERENCES public.workflow_states(id) ON DELETE CASCADE;


--
-- PostgreSQL database dump complete
--


