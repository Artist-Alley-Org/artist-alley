// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

package assets_test

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"log/slog"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	openapi_types "github.com/oapi-codegen/runtime/types"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/assets"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/auth"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/openapi"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/storage"
	storagefs "github.com/Artist-Alley-Org/artist-alley/app/internal/storage/fs"
)

// seedAssetForEditSafety inserts a minimal asset directly + returns
// its id + updated_at. Bypasses the upload pipeline since the
// edit-safety check is orthogonal to file bytes.
func seedAssetForEditSafety(t *testing.T) (uuid.UUID, time.Time, *assets.Handler) {
	t.Helper()
	pwd := os.Getenv("AA_DB_PASSWORD")
	if pwd == "" {
		t.Skip("AA_DB_PASSWORD not set")
	}
	pool := openPool(t, pwd)
	backend, err := storagefs.New(t.TempDir())
	if err != nil {
		t.Fatalf("fs.New: %v", err)
	}
	svc := storage.NewService(backend, pool)
	h := assets.NewHandler(pool, svc, slog.New(slog.NewTextHandler(io.Discard, nil)), nil, nil, nil)

	const userRef int64 = 525252
	id := uuid.New()
	// Random file_hash to avoid colliding with the per-user dedup
	// unique index from migration 00001.
	hb := make([]byte, 16)
	_, _ = rand.Read(hb)
	hashHex := hex.EncodeToString(sha256.New().Sum(hb))[:64]

	ctx := context.Background()
	_, err = pool.Exec(ctx, `
		INSERT INTO storage_objects (hash, size_bytes, content_type, backend)
		VALUES ($1, 1024, 'image/png', 'fs') ON CONFLICT (hash) DO NOTHING
	`, hashHex)
	if err != nil {
		t.Fatalf("seed storage_object: %v", err)
	}
	_, err = pool.Exec(ctx, `
		INSERT INTO assets (id, title, asset_type, owner_user_ref, status, file_hash, file_extension, file_size_bytes, sensitivity)
		VALUES ($1, 'edit-safety-test', 1, $2, 'active', $3, 'png', 1024, 'public')
	`, id, userRef, hashHex)
	if err != nil {
		t.Fatalf("seed asset: %v", err)
	}
	var updatedAt time.Time
	if err := pool.QueryRow(ctx,
		`SELECT updated_at FROM assets WHERE id = $1`, id,
	).Scan(&updatedAt); err != nil {
		t.Fatalf("read updated_at: %v", err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM assets WHERE id = $1`, id)
		_, _ = pool.Exec(context.Background(), `DELETE FROM storage_objects WHERE hash = $1`, hashHex)
	})
	return id, updatedAt, h
}

func authedCtx(userRef int64) context.Context {
	return auth.WithIdentity(context.Background(), &auth.Identity{
		UserRef: userRef, AuthMethod: "session",
	})
}

func TestUpdateAsset_EditSafety_AbsentTimestampIsLegacyBehavior(t *testing.T) {
	id, _, h := seedAssetForEditSafety(t)
	newTitle := "no-check"
	resp, err := h.UpdateAsset(authedCtx(525252),
		openapi.UpdateAssetRequestObject{
			Id:   openapi_types.UUID(id),
			Body: &openapi.AssetUpdate{Title: &newTitle},
		})
	if err != nil {
		t.Fatalf("UpdateAsset: %v", err)
	}
	if _, ok := resp.(openapi.UpdateAsset200JSONResponse); !ok {
		t.Errorf("absent if_unchanged_since should pass through (legacy); got %T", resp)
	}
}

func TestUpdateAsset_EditSafety_MatchingTimestampPasses(t *testing.T) {
	id, ts, h := seedAssetForEditSafety(t)
	newTitle := "matched"
	resp, err := h.UpdateAsset(authedCtx(525252),
		openapi.UpdateAssetRequestObject{
			Id: openapi_types.UUID(id),
			Body: &openapi.AssetUpdate{
				Title:            &newTitle,
				IfUnchangedSince: &ts,
			},
		})
	if err != nil {
		t.Fatalf("UpdateAsset: %v", err)
	}
	if _, ok := resp.(openapi.UpdateAsset200JSONResponse); !ok {
		t.Errorf("matching if_unchanged_since should 200; got %T", resp)
	}
}

func TestUpdateAsset_EditSafety_StaleTimestampReturns409(t *testing.T) {
	id, ts, h := seedAssetForEditSafety(t)
	ctx := authedCtx(525252)

	// First update bumps updated_at — simulates the "other admin
	// just saved" race.
	first := "first-write"
	if _, err := h.UpdateAsset(ctx, openapi.UpdateAssetRequestObject{
		Id:   openapi_types.UUID(id),
		Body: &openapi.AssetUpdate{Title: &first},
	}); err != nil {
		t.Fatalf("first update: %v", err)
	}

	// Second update uses the ORIGINAL ts — should 409 because the
	// row's updated_at has advanced.
	second := "second-write"
	resp, err := h.UpdateAsset(ctx, openapi.UpdateAssetRequestObject{
		Id: openapi_types.UUID(id),
		Body: &openapi.AssetUpdate{
			Title:            &second,
			IfUnchangedSince: &ts,
		},
	})
	if err != nil {
		t.Fatalf("second update: %v", err)
	}
	conflict, ok := resp.(openapi.UpdateAsset409JSONResponse)
	if !ok {
		t.Fatalf("stale if_unchanged_since should 409; got %T", resp)
	}
	if conflict.UpdatedAt.Before(ts) || conflict.UpdatedAt.Equal(ts) {
		t.Errorf("409 should carry the advanced updated_at; got %v vs original %v", conflict.UpdatedAt, ts)
	}
	if conflict.Error == "" {
		t.Errorf("409 should carry a human-readable error message")
	}
}

func TestUpdateAsset_EditSafety_MicrosecondPrecisionTolerated(t *testing.T) {
	// Postgres stores timestamptz at microsecond precision, but
	// Go's JSON marshal round-trip preserves nanoseconds. The
	// handler must truncate both sides before comparing or every
	// real-world client will 409 on the FIRST PATCH after a GET.
	id, ts, h := seedAssetForEditSafety(t)
	// Add a sub-microsecond delta to simulate the JSON round-trip
	// (Go's time.Now() generally returns ns-precision; the µs
	// boundary is below the stored value).
	with500ns := ts.Add(500 * time.Nanosecond)
	newTitle := "ns-tolerance"
	resp, err := h.UpdateAsset(authedCtx(525252),
		openapi.UpdateAssetRequestObject{
			Id: openapi_types.UUID(id),
			Body: &openapi.AssetUpdate{
				Title:            &newTitle,
				IfUnchangedSince: &with500ns,
			},
		})
	if err != nil {
		t.Fatalf("UpdateAsset: %v", err)
	}
	if _, ok := resp.(openapi.UpdateAsset200JSONResponse); !ok {
		t.Errorf("sub-µs delta should not trigger 409 (truncate both sides); got %T", resp)
	}
}

// #1575: an edit tells the federation flag recorder, in its own
// transaction, exactly when it changes mature or aiProvenance, and never
// for an edit that leaves both as they were or touches neither.
func TestUpdateAsset_RecordsAFlagUpdateOnlyWhenAFlagChanges(t *testing.T) {
	id, _, h := seedAssetForEditSafety(t)
	ctx := authedCtx(525252)
	var calls []uuid.UUID
	var failNext error
	h.SetFlagUpdateRecorder(func(ctx context.Context, tx pgx.Tx, assetID uuid.UUID) error {
		var mature bool
		if err := tx.QueryRow(ctx, `SELECT mature FROM assets WHERE id = $1`, assetID).Scan(&mature); err != nil {
			return err
		}
		calls = append(calls, assetID)
		err := failNext
		failNext = nil
		return err
	})
	patch := func(body openapi.AssetUpdate) openapi.UpdateAssetResponseObject {
		t.Helper()
		resp, err := h.UpdateAsset(ctx, openapi.UpdateAssetRequestObject{Id: openapi_types.UUID(id), Body: &body})
		if err != nil && failNext == nil && !errors.Is(err, errFlagRecorder) {
			t.Fatalf("UpdateAsset: %v", err)
		}
		return resp
	}
	yes, no := true, false
	title := "retitled"
	gen := openapi.AssetUpdateAiProvenance("generated")
	steps := []struct {
		name  string
		body  openapi.AssetUpdate
		calls int
	}{
		{"a title only", openapi.AssetUpdate{Title: &title}, 0},
		{"mature unchanged (false)", openapi.AssetUpdate{Mature: &no}, 0},
		{"mature raised", openapi.AssetUpdate{Mature: &yes}, 1},
		{"mature again true", openapi.AssetUpdate{Mature: &yes}, 1},
		{"aiProvenance declared", openapi.AssetUpdate{AiProvenance: &gen}, 2},
		{"aiProvenance the same", openapi.AssetUpdate{AiProvenance: &gen}, 2},
		{"aiProvenance cleared", openapi.AssetUpdate{ClearAiProvenance: &yes}, 3},
	}
	for _, s := range steps {
		patch(s.body)
		if len(calls) != s.calls {
			t.Fatalf("%s: %d recorder calls, want %d", s.name, len(calls), s.calls)
		}
	}
	for _, c := range calls {
		if c != id {
			t.Fatalf("the recorder was called for %s", c)
		}
	}
	// The recorder's error rolls the edit back.
	failNext = errFlagRecorder
	if _, err := h.UpdateAsset(ctx, openapi.UpdateAssetRequestObject{Id: openapi_types.UUID(id), Body: &openapi.AssetUpdate{Mature: &no}}); !errors.Is(err, errFlagRecorder) {
		t.Fatalf("an edit whose recorder failed: %v", err)
	}
	var mature bool
	if err := h.Pool.QueryRow(context.Background(), `SELECT mature FROM assets WHERE id = $1`, id).Scan(&mature); err != nil || !mature {
		t.Fatalf("mature is %v after a failed recorder (%v), want the edit rolled back", mature, err)
	}
}

var errFlagRecorder = errors.New("the flag recorder failed")
