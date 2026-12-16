// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// The read gate of the by-hash storage original route (#1575, ADR 0104
// "The by-hash storage routes", ADR 0008 amendment):
//
//	GET /storage/objects/{hash}
//
// Its sibling GET /storage/objects/{hash}/variants/{variant} is unavailable
// and answers every signed-in caller 404 without asking this gate
// (storage.Handler). Both answer no-store (storageObjectsNoStore below).
//
// A content hash is not a permission (spec v1 §16.6: "identical bytes are
// never a grant"). Bytes this instance received from a peer are read
// through the received-asset routes, under the received rule, and never
// by their hash here.
//
// # The decision, deny by default
//
// One read-only REPEATABLE READ transaction, so every step sees the same
// committed state:
//
//  1. No storage_objects row for the hash: refused. Bytes with no row are
//     an import before its commit, or a partial write the reconciler has
//     not removed; nothing local reads those by hash.
//  2. The object has received provenance: any of
//     - storage_objects.origin_server_id, set only by the federation
//     fetch's import and kept as first recorded;
//     - a pin of the fetch (federation_ingest) or of a received record
//     (federation_received_asset) on this object;
//     - a received file row for this object that this instance verified
//     (verified_at set; it stays set when the record is withdrawn).
//     Then only the subtitle exception below can allow the read.
//  3. Otherwise: allowed, as before this gate. This is the scoped interim
//     for local objects; their by-hash authorization is a separate local
//     decision.
//
// # The local subtitle exception
//
// The web player reads an uploaded subtitle track's VTT by its hash
// (there is no asset-scoped subtitle byte route). An object that also has
// received provenance stays readable for that use only when ALL hold:
//
//   - an asset_subtitle_tracks row has this file_hash, its asset is local
//     (origin_server_id IS NULL), and the track's own pin is on this exact
//     object;
//   - the caller may reach that asset's row and its bytes,
//     visibility.CanSeeAssetContent (row plane, content plane and the
//     mature axis), as every other surface that speaks about an asset's
//     content asks.
//
// Every candidate track is considered; no cutoff. Admin capability, an
// upload pin and a received grant give no permission of their own here.
package http

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/auth"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/assetingest"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/casfetch"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/storage"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/subtitles"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/visibility"
)

// storageObjectsPrefix is the path both by-hash GET routes start with.
const storageObjectsPrefix = "/api/v1/storage/objects/"

// newStorageReadGate is the by-hash read decision over pool.
func newStorageReadGate(pool *pgxpool.Pool) storage.ReadGate {
	return func(ctx context.Context, hash string) (bool, error) {
		id := auth.IdentityFromContext(ctx)
		if id == nil {
			return false, nil
		}
		var allowed bool
		err := pgx.BeginTxFunc(ctx, pool, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly},
			func(tx pgx.Tx) error {
				var err error
				allowed, err = storageReadAllowed(ctx, tx, id, hash)
				return err
			})
		if err != nil {
			return false, fmt.Errorf("storage read gate: %w", err)
		}
		return allowed, nil
	}
}

// storageProvenanceSQL answers, for the object $1, whether it has
// received provenance; no row when this server has no object row.
const storageProvenanceSQL = `SELECT o.origin_server_id IS NOT NULL
	    OR EXISTS (SELECT 1 FROM storage_pins p
	                WHERE p.object_hash = o.hash AND p.pin_subject_type IN ($2, $3))
	    OR EXISTS (SELECT 1 FROM federation_received_asset_files f
	                WHERE f.object_hash = o.hash AND f.verified_at IS NOT NULL)
	  FROM storage_objects o
	 WHERE o.hash = $1`

// storageReadAllowed is the decision inside the gate's transaction.
func storageReadAllowed(ctx context.Context, tx pgx.Tx, id *auth.Identity, hash string) (bool, error) {
	var received bool
	err := tx.QueryRow(ctx, storageProvenanceSQL, hash, casfetch.IngestPinType, assetingest.PinSubjectType).Scan(&received)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !received {
		return true, nil
	}
	return localSubtitleReadable(ctx, tx, id, hash)
}

// subtitleCandidate is one track row whose file is the object.
type subtitleCandidate struct {
	asset uuid.UUID
	lang  string
}

// localSubtitleReadable reports whether hash is the file of a local
// asset's subtitle track, pinned by that track, whose asset the caller
// may reach (row and bytes).
func localSubtitleReadable(ctx context.Context, tx pgx.Tx, id *auth.Identity, hash string) (bool, error) {
	rows, err := tx.Query(ctx, `SELECT t.asset_id, t.lang
		  FROM asset_subtitle_tracks t
		  JOIN assets a ON a.id = t.asset_id
		 WHERE t.file_hash = $1 AND a.origin_server_id IS NULL
		 ORDER BY t.asset_id, t.lang`, hash)
	if err != nil {
		return false, err
	}
	var candidates []subtitleCandidate
	for rows.Next() {
		var c subtitleCandidate
		if err := rows.Scan(&c.asset, &c.lang); err != nil {
			rows.Close()
			return false, err
		}
		candidates = append(candidates, c)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return false, err
	}
	caller := visibility.NewCaller(&id.UserRef)
	caps := visibility.CapabilityChecker(func(code string) bool { return id.Can(code) })
	mature := visibility.MatureFromContext(ctx)
	decided := map[uuid.UUID]bool{}
	for _, c := range candidates {
		var pinned bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM storage_pins
			   WHERE object_hash = $1 AND pin_subject_type = $2 AND pin_subject_id = $3)`,
			hash, subtitles.PinSubjectTypeTrack, subtitles.TrackPinSubjectID(c.asset, c.lang)).Scan(&pinned); err != nil {
			return false, err
		}
		if !pinned {
			continue
		}
		if _, seen := decided[c.asset]; seen {
			continue
		}
		ok, err := visibility.CanSeeAssetContent(ctx, tx, caller, caps, c.asset, mature)
		if err != nil {
			return false, err
		}
		if ok {
			return true, nil
		}
		decided[c.asset] = false
	}
	return false, nil
}

// storageObjectsNoStore sets Cache-Control: no-store on every answer of
// the two by-hash GET routes, before any handler runs: full and partial
// bodies, 401, 404 and the parameter binder's 400. The original route's
// answer depends on the caller and on the object's provenance at the time
// of the request, so no cache may keep it, and the same header on every
// answer of both routes reveals nothing about which case applied.
func storageObjectsNoStore(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if (r.Method == http.MethodGet || r.Method == http.MethodHead) && strings.HasPrefix(r.URL.Path, storageObjectsPrefix) {
			w.Header().Set("Cache-Control", "no-store")
		}
		next.ServeHTTP(w, r)
	})
}
