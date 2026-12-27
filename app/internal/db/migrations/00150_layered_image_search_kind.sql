-- SPDX-License-Identifier: AGPL-3.0-only
-- Copyright (C) 2026 Kenneth Blossom

-- 00150_layered_image_search_kind.sql
--
-- #1835 follow-through: Krita (.kra) and OpenRaster (.ora) are images.
--
-- The layered-image viewer added "kra" and "ora" to the image list in
-- app/internal/viewkind (the sole authority). The database-resident twin,
-- public.asset_view_kind, still carried 00071's rendering, so those files
-- resolved to 'placeholder' in SQL while ForAsset and the live KindSQL
-- said 'image'. posts.TestKindVocabulary_ResidentDerivationMatchesGo and
-- posts.TestKindVocabulary_ResidentDerivationTextIsKindSQL caught it.
--
-- ## What changes
--
-- 1. asset_view_kind is replaced (CREATE OR REPLACE, so signature,
--    IMMUTABLE, non-STRICT NULL handling, owner and privileges stay) with
--    viewkind.KindSQL("") spliced verbatim, exactly as 00071 documents.
--    The only difference from 00071's body is the two lines
--    `WHEN 'kra' THEN 'image'` and `WHEN 'ora' THEN 'image'` after 'psb'.
--    Do not edit by hand; the byte-equality drift test pins it.
--
-- 2. The stored search documents that derive from it are refreshed, and
--    only those: assets whose normalized extension (the function's own
--    regexp_replace(lower(btrim(...)), '^\.', '')) is kra or ora and whose
--    asset_type does not pin another kind (6 archive, 11 audiobook,
--    13 sprite), then the distinct posts that contain them. Asset
--    documents first, then posts, both ascending by id (00067's lock
--    order), with the per-asset post propagation suppressed for the pass
--    by 00067's transaction-local flag, exactly as 00071's backfill does.
--    The existing builders decide everything else (#883 eligibility of
--    withheld, private, deleted or non-ready members); no ACL, schema or
--    unrelated row changes, and no rebuild of every asset or post.
--
-- Down restores 00071's body byte for byte and refreshes the same rows,
-- so stored documents agree with the function that maintains them.

-- +goose Up

-- +goose StatementBegin
CREATE OR REPLACE FUNCTION public.asset_view_kind(asset_type bigint, file_extension text) RETURNS text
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
              WHEN 'kra' THEN 'image'
              WHEN 'ora' THEN 'image'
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
-- +goose StatementEnd

-- +goose StatementBegin
COMMENT ON FUNCTION public.asset_view_kind(bigint, text) IS
    'The SQL twin of viewkind.ForAsset (#1417, sprint 24): resolves an asset row to the badge kind its card draws, from asset_type and file_extension. The body is viewkind.KindSQL("") spliced verbatim by migration 00071 and re-spliced by 00150 (#1835: kra, ora) and pinned to the Go authority by two tests (a full-vocabulary oracle and a byte-equality drift guard). Change the vocabulary in app/internal/viewkind and cut a migration; never edit this body by hand. Consumed by rebuild_asset_search_text only; the two kind: filter arms render KindSQL inline.';
-- +goose StatementEnd

-- The affected documents, under the new derivation.
-- +goose StatementBegin
DO $$
DECLARE r RECORD;
BEGIN
    PERFORM set_config('aa.suppress_asset_post_search', 'on', true);
    FOR r IN SELECT a.id FROM public.assets a
              WHERE regexp_replace(lower(btrim(a.file_extension)), '^\.', '') IN ('kra', 'ora')
                AND (a.asset_type IS NULL OR a.asset_type NOT IN (6, 11, 13))
              ORDER BY a.id LOOP
        PERFORM public.rebuild_asset_search_text(r.id);
    END LOOP;
    FOR r IN SELECT DISTINCT pa.post_id AS id
               FROM public.post_assets pa JOIN public.assets a ON a.id = pa.asset_id
              WHERE regexp_replace(lower(btrim(a.file_extension)), '^\.', '') IN ('kra', 'ora')
                AND (a.asset_type IS NULL OR a.asset_type NOT IN (6, 11, 13))
              ORDER BY 1 LOOP
        PERFORM public.rebuild_post_search_text(r.id);
    END LOOP;
    PERFORM set_config('aa.suppress_asset_post_search', 'off', true);
END $$;
-- +goose StatementEnd

-- +goose Down

-- +goose StatementBegin
CREATE OR REPLACE FUNCTION public.asset_view_kind(asset_type bigint, file_extension text) RETURNS text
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
-- +goose StatementEnd

-- +goose StatementBegin
COMMENT ON FUNCTION public.asset_view_kind(bigint, text) IS
    'The SQL twin of viewkind.ForAsset (#1417, sprint 24): resolves an asset row to the badge kind its card draws, from asset_type and file_extension. The body is viewkind.KindSQL("") spliced verbatim by migration 00071 and pinned to the Go authority by two tests (a full-vocabulary oracle and a byte-equality drift guard). Change the vocabulary in app/internal/viewkind and cut a migration; never edit this body by hand. Consumed by rebuild_asset_search_text only; the two kind: filter arms render KindSQL inline.';
-- +goose StatementEnd

-- The same rows, back under the restored derivation.
-- +goose StatementBegin
DO $$
DECLARE r RECORD;
BEGIN
    PERFORM set_config('aa.suppress_asset_post_search', 'on', true);
    FOR r IN SELECT a.id FROM public.assets a
              WHERE regexp_replace(lower(btrim(a.file_extension)), '^\.', '') IN ('kra', 'ora')
                AND (a.asset_type IS NULL OR a.asset_type NOT IN (6, 11, 13))
              ORDER BY a.id LOOP
        PERFORM public.rebuild_asset_search_text(r.id);
    END LOOP;
    FOR r IN SELECT DISTINCT pa.post_id AS id
               FROM public.post_assets pa JOIN public.assets a ON a.id = pa.asset_id
              WHERE regexp_replace(lower(btrim(a.file_extension)), '^\.', '') IN ('kra', 'ora')
                AND (a.asset_type IS NULL OR a.asset_type NOT IN (6, 11, 13))
              ORDER BY 1 LOOP
        PERFORM public.rebuild_post_search_text(r.id);
    END LOOP;
    PERFORM set_config('aa.suppress_asset_post_search', 'off', true);
END $$;
-- +goose StatementEnd
