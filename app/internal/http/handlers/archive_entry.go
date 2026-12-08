// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

package handlers

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"path"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/archive"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/assets"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/storage"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/http/middleware"
)

// ArchiveEntryHandler serves a single entry out of a ZIP / TAR /
// 7z / RAR archive without ever extracting the whole thing. The
// user picks an entry in the ArchiveView's file tree, the frontend
// hits GET /assets/{id}/archive/entry?path=<relpath>, and this
// handler streams just that file's decompressed bytes back.
//
// Per-archive-kind cost:
//   - ZIP: O(1) — central directory parse + seek to local header.
//     We slurp the whole archive into memory (capped) since
//     archive/zip needs io.ReaderAt; future optimisation:
//     DownloadRange the tail + the entry's data range only.
//   - 7z: O(1) — header at end-of-file, same slurp-into-RAM path.
//   - TAR: O(entries before target) — must scan forward until we
//     hit the matching header. A 1k-entry tar feels instant; a
//     100k-entry tar will take seconds per click. Defer optimisation
//     until we see one in the wild.
//   - RAR: O(entries before target) — solid-archive mode makes
//     random access unreliable so streaming is the only safe path.
//
// MIME inference reuses the same extension table other media
// surfaces use (DocView opens text/code inline; ImageView opens
// pictures; everything else gets a download prompt via the
// Content-Disposition header in the future).
type ArchiveEntryHandler struct {
	Pool    *pgxpool.Pool
	Storage *storage.Service
	Logger  *slog.Logger

	// MaxArchiveBytes caps the in-memory ZIP slurp. 4 GiB matches
	// the audiobook + archive preview caps.
	MaxArchiveBytes int64
	// MaxEntryBytes caps a single entry read. Stops a 10 GB tar
	// member from blowing the response writer; we surface a 416
	// "too large — download original archive" instead.
	MaxEntryBytes int64
}

func NewArchiveEntryHandler(pool *pgxpool.Pool, st *storage.Service, logger *slog.Logger) *ArchiveEntryHandler {
	return &ArchiveEntryHandler{
		Pool:            pool,
		Storage:         st,
		Logger:          logger,
		MaxArchiveBytes: 4 * 1024 * 1024 * 1024,
		MaxEntryBytes:   512 * 1024 * 1024,
	}
}

func (h *ArchiveEntryHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	assetID, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		http.Error(w, `{"error":"invalid asset id"}`, http.StatusBadRequest)
		return
	}

	entryPath := strings.TrimSpace(r.URL.Query().Get("path"))
	if entryPath == "" {
		http.Error(w, `{"error":"missing path query parameter"}`, http.StatusBadRequest)
		return
	}
	// Reject path-traversal attempts up-front — entries are always
	// rooted inside the archive; nothing outside can ever match.
	if strings.HasPrefix(entryPath, "/") || strings.Contains(entryPath, "..") {
		http.Error(w, `{"error":"invalid entry path"}`, http.StatusBadRequest)
		return
	}

	// #433 — sensitivity gates CONTENT. Placed after request-shape
	// validation (which discloses nothing) and before any archive is
	// opened, so no byte of a gated asset is touched.
	if !requireContentAccess(w, r, h.Pool, assetID) {
		return
	}

	hash, ext, ok, err := h.resolveHashExt(r.Context(), assetID)
	if err != nil {
		http.Error(w, `{"error":"internal error"}`, http.StatusInternalServerError)
		return
	}
	if !ok {
		http.NotFound(w, r)
		return
	}
	format := archive.ParseFormat(ext)
	if format == "" {
		http.Error(w, `{"error":"asset is not an archive"}`, http.StatusUnprocessableEntity)
		return
	}

	body, info, err := h.Storage.Download(r.Context(), hash, storage.VariantOriginal)
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			http.NotFound(w, r)
			return
		}
		h.Logger.LogAttrs(r.Context(), slog.LevelWarn, "archive_entry.download_failed",
			slog.String("asset_id", assetID.String()),
			slog.String("err", err.Error()))
		http.Error(w, `{"error":"download failed"}`, http.StatusInternalServerError)
		return
	}
	defer body.Close()
	if info != nil && info.Size > h.MaxArchiveBytes {
		http.Error(w, `{"error":"archive too large to browse — download original"}`, http.StatusRequestEntityTooLarge)
		return
	}

	var rc io.ReadCloser
	var size int64
	switch {
	case format == "zip" || format == "7z":
		// Both need io.ReaderAt + total size — slurp into memory.
		raw, err := io.ReadAll(io.LimitReader(body, h.MaxArchiveBytes+1))
		if err != nil {
			http.Error(w, `{"error":"archive read failed"}`, http.StatusInternalServerError)
			return
		}
		if int64(len(raw)) > h.MaxArchiveBytes {
			http.Error(w, `{"error":"archive exceeds size cap"}`, http.StatusRequestEntityTooLarge)
			return
		}
		if format == "zip" {
			entryRC, zf, err := archive.OpenZIPEntry(bytes.NewReader(raw), int64(len(raw)), entryPath)
			if err != nil {
				http.Error(w, `{"error":"entry not found"}`, http.StatusNotFound)
				return
			}
			if entryRC == nil {
				http.Error(w, `{"error":"entry is a directory"}`, http.StatusBadRequest)
				return
			}
			rc = entryRC
			size = int64(zf.UncompressedSize64)
		} else {
			entryRC, zf, err := archive.OpenSevenZipEntry(bytes.NewReader(raw), int64(len(raw)), entryPath)
			if err != nil {
				http.Error(w, `{"error":"entry not found"}`, http.StatusNotFound)
				return
			}
			if entryRC == nil {
				http.Error(w, `{"error":"entry is a directory"}`, http.StatusBadRequest)
				return
			}
			rc = entryRC
			size = int64(zf.UncompressedSize)
		}
	case format == "rar":
		// Streaming — walks from byte 0 each call. Solid-mode
		// archives can't seek so this is the only safe baseline.
		entryRC, hdr, err := archive.OpenRARStreamEntry(body, entryPath)
		if err != nil {
			http.Error(w, `{"error":"entry not found"}`, http.StatusNotFound)
			return
		}
		rc = entryRC
		size = hdr.UnPackedSize
	case strings.HasPrefix(format, "tar"):
		compressed := ""
		if format != "tar" {
			compressed = strings.TrimPrefix(format, "tar.")
		}
		entryRC, hdr, err := archive.OpenTARStreamEntry(body, compressed, entryPath)
		if err != nil {
			http.Error(w, `{"error":"entry not found"}`, http.StatusNotFound)
			return
		}
		rc = entryRC
		size = hdr.Size
	default:
		http.Error(w, `{"error":"format not handled"}`, http.StatusUnprocessableEntity)
		return
	}
	defer rc.Close()

	if size > h.MaxEntryBytes {
		http.Error(w, `{"error":"entry too large to stream — download original archive"}`, http.StatusRequestEntityTooLarge)
		return
	}

	// MIME inference from the entry's extension. Falls back to
	// octet-stream so the browser at least offers download.
	ct := mime.TypeByExtension(strings.ToLower(path.Ext(entryPath)))
	if ct == "" {
		ct = "application/octet-stream"
	}
	w.Header().Set("Content-Type", ct)
	if size > 0 {
		w.Header().Set("Content-Length", fmt.Sprintf("%d", size))
	}
	// Cache by the ARCHIVE's stored identity + the entry path (#620).
	//
	// The comment here already described this design — "cache by archive
	// hash + entry path" — while the code keyed on assetID and the URL,
	// producing a validator that could not change. The archive's bytes
	// really are content-addressed under `hash`, so including it makes
	// the header honest: replace the archive attached to an asset and
	// every entry's validator moves with it.
	//
	// `immutable` is gone for the same reason as the other two sites: it
	// suppresses the revalidation that the validator exists to answer.
	w.Header().Set("Cache-Control", middleware.VariantCacheControl())
	w.Header().Set("ETag", `"`+middleware.VariantETag(
		hash, "archive:"+entryPath, size, 0)+`"`)
	if _, err := io.Copy(w, io.LimitReader(rc, h.MaxEntryBytes)); err != nil {
		// Connection closed mid-stream — log + move on. Headers
		// already flushed; not much else to do.
		h.Logger.LogAttrs(r.Context(), slog.LevelDebug, "archive_entry.copy_short",
			slog.String("err", err.Error()))
	}
}

func (h *ArchiveEntryHandler) resolveHashExt(ctx context.Context, id uuid.UUID) (string, string, bool, error) {
	row, err := assets.New(h.Pool).GetAsset(ctx, pgtype.UUID{Bytes: id, Valid: true})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return "", "", false, nil
		}
		return "", "", false, err
	}
	if row.FileHash == nil || *row.FileHash == "" {
		return "", "", false, nil
	}
	ext := ""
	if row.FileExtension != nil {
		ext = strings.ToLower(strings.TrimPrefix(*row.FileExtension, "."))
	}
	return *row.FileHash, ext, true, nil
}
