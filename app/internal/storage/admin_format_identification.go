// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

package storage

// The operator's read of one asset's format identification history
// (#1594, /admin/storage/history).
//
// The scope is the asset, never a bare object hash: the results of the
// objects that the asset's own versions have as their original, under
// every fingerprint (an earlier tool or signature version's results stay
// listed), and only for a LOCAL asset. A remote asset is identified by
// its origin, so its scope is empty and the page says it is not local.
// Each result is what this instance observed of its stored bytes; the
// media type each version DECLARED for its original is listed beside it,
// never merged into it. Results carry only closed-vocabulary fields: no
// storage path, helper output, backend error or credential exists in the
// table to leak, and the identifier's basis and candidate list are not
// read.

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/formatid"
)

// MaxVersionsPerOriginal is how many of an asset's versions sharing one
// original a result lists (newest first); VersionCount says how many
// there are.
const MaxVersionsPerOriginal = 20

// FormatIdentificationVersion is one of the asset's versions that has a
// result's object as its original, with the media type it declared.
type FormatIdentificationVersion struct {
	ID                uuid.UUID
	Number            int64
	Origin            string
	DeclaredMediaType string
	CreatedAt         time.Time
}

// FormatIdentificationEntry is one stored result.
type FormatIdentificationEntry struct {
	ID         uuid.UUID
	ObjectHash string
	Outcome    string // identified | ambiguous | unknown | failed
	Reason     string // formatid's closed vocabulary
	// PUID, FormatName, FormatVersion and MIME are set on an
	// identified result only.
	PUID          *string
	FormatName    *string
	FormatVersion *string
	MIME          *string
	Tool          string
	ToolVersion   string
	Fingerprint   string
	// SignatureSHA256 is the digest of the signature file in use.
	SignatureSHA256 string
	// IsCurrentFingerprint: the result is under the fingerprint this
	// server's worker uses (formatid.ExpectedFingerprint).
	IsCurrentFingerprint bool
	ObservedAt           time.Time
	ObservedGeneration   int64
	// ObservedSHA256 and ObservedSize are the bytes read, set only after
	// a complete read (absent on a failure without one).
	ObservedSHA256 *string
	ObservedSize   *int64
	// Versions are the asset's versions with this original (at most
	// MaxVersionsPerOriginal, newest first); VersionCount is all of them.
	Versions     []FormatIdentificationVersion
	VersionCount int64
}

// FormatIdentificationHistory is one page of an asset's results, newest
// first. NextCursor is "" on the last page; Total counts the whole scope.
type FormatIdentificationHistory struct {
	AssetIsLocal       bool
	CurrentFingerprint string
	Items              []FormatIdentificationEntry
	Total              int64
	NextCursor         string
}

// ListFormatIdentifications returns one page of an asset's format
// identification results (see the file header). limit is clamped to
// 1..200 (default 50). ErrHistoryAssetNotFound: no asset row has the id;
// ErrHistoryCursor: the cursor is malformed or another asset's or
// listing's.
func (h *AdminHandler) ListFormatIdentifications(ctx context.Context, assetID uuid.UUID, cursor string, limit int32) (FormatIdentificationHistory, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	out := FormatIdentificationHistory{CurrentFingerprint: formatid.ExpectedFingerprint, Items: []FormatIdentificationEntry{}}
	asset := pgtype.UUID{Bytes: assetID, Valid: true}
	params := ListAssetFormatIdentificationsParams{AssetID: asset, PageLimit: limit + 1}
	if cursor != "" {
		at, id, err := parseKeysetCursor(formatIdentificationCursorVersion, assetID, cursor)
		if err != nil {
			return out, err
		}
		params.BeforeAt = pgtype.Timestamptz{Time: at, Valid: true}
		params.BeforeID = pgtype.UUID{Bytes: id, Valid: true}
	}
	local, err := h.q.GetAssetLocality(ctx, asset)
	if errors.Is(err, pgx.ErrNoRows) {
		return out, ErrHistoryAssetNotFound
	}
	if err != nil {
		return out, fmt.Errorf("storage.ListFormatIdentifications: asset: %w", err)
	}
	out.AssetIsLocal = local
	if !local {
		// Not this instance's original: nothing here is a local result.
		return out, nil
	}
	rows, err := h.q.ListAssetFormatIdentifications(ctx, params)
	if err != nil {
		return out, fmt.Errorf("storage.ListFormatIdentifications: %w", err)
	}
	if out.Total, err = h.q.CountAssetFormatIdentifications(ctx, asset); err != nil {
		return out, fmt.Errorf("storage.ListFormatIdentifications: count: %w", err)
	}
	if len(rows) > int(limit) {
		rows = rows[:limit]
		last := rows[len(rows)-1]
		out.NextCursor = keysetCursor(formatIdentificationCursorVersion, assetID, last.ObservedAt.Time, uuid.UUID(last.ID.Bytes))
	}
	var hashes []string
	seen := map[string]bool{}
	for _, r := range rows {
		if !seen[r.ObjectHash] {
			seen[r.ObjectHash] = true
			hashes = append(hashes, r.ObjectHash)
		}
	}
	versions := map[string][]FormatIdentificationVersion{}
	counts := map[string]int64{}
	if len(hashes) > 0 {
		vr, err := h.q.ListAssetVersionsOfOriginals(ctx, ListAssetVersionsOfOriginalsParams{
			AssetID: asset, ObjectHashes: hashes, MaxPerOriginal: MaxVersionsPerOriginal,
		})
		if err != nil {
			return out, fmt.Errorf("storage.ListFormatIdentifications: versions: %w", err)
		}
		for _, v := range vr {
			versions[v.OriginalHash] = append(versions[v.OriginalHash], FormatIdentificationVersion{
				ID: uuid.UUID(v.ID.Bytes), Number: v.Number, Origin: v.Origin,
				DeclaredMediaType: v.OriginalMediaType, CreatedAt: v.CreatedAt.Time.UTC(),
			})
			counts[v.OriginalHash] = v.VersionCount
		}
	}
	for _, r := range rows {
		e := FormatIdentificationEntry{
			ID: uuid.UUID(r.ID.Bytes), ObjectHash: r.ObjectHash, Outcome: r.Outcome, Reason: r.Reason,
			Tool: r.Tool, ToolVersion: r.ToolVersion, Fingerprint: r.Fingerprint, SignatureSHA256: r.SignatureSha256,
			IsCurrentFingerprint: r.Fingerprint == formatid.ExpectedFingerprint,
			ObservedAt:           r.ObservedAt.Time.UTC(), ObservedGeneration: r.ObservedGeneration,
			ObservedSHA256: r.ObservedSha256, ObservedSize: r.ObservedSizeBytes,
			Versions: versions[r.ObjectHash], VersionCount: counts[r.ObjectHash],
		}
		if e.Versions == nil {
			e.Versions = []FormatIdentificationVersion{}
		}
		if r.Outcome == formatid.Identified {
			e.PUID, e.FormatName, e.FormatVersion, e.MIME = r.Puid, r.FormatName, r.FormatVersion, r.Mime
		}
		out.Items = append(out.Items, e)
	}
	return out, nil
}
