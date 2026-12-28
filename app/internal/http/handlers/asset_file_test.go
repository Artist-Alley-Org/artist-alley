// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

package handlers

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/auth"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/storage"
	storagefs "github.com/Artist-Alley-Org/artist-alley/app/internal/storage/fs"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/testdb"
)

// #729: Repr-Digest (RFC 9530) on the original's range responses.

func TestReprDigestSHA256_Canonical(t *testing.T) {
	sum := sha256.Sum256([]byte("artist alley"))
	h := hex.EncodeToString(sum[:])
	want := "sha-256=:" + base64.StdEncoding.EncodeToString(sum[:]) + ":"
	if got := reprDigestSHA256(h); got != want {
		t.Fatalf("reprDigestSHA256(%s) = %q, want %q", h, got, want)
	}
	// Upper-case hex is the same 32 bytes, so the same digest.
	if got := reprDigestSHA256(strings.ToUpper(h)); got != want {
		t.Fatalf("upper-case hex: got %q", got)
	}
	for _, bad := range []string{"", "abc", h[:62], h + "00", strings.Repeat("g", 64), " " + h[1:]} {
		if got := reprDigestSHA256(bad); got != "" {
			t.Errorf("malformed %q produced %q", bad, got)
		}
	}
}

// TestAssetFile_ReprDigest drives the real handler over a real stored
// original (a tiny disposable fixture) as its owner: the digest appears
// on successful ranges only, equal to the stored hash; the full download,
// HEAD, an unsatisfiable or malformed range, a denied read and a missing
// original never carry it.
func TestAssetFile_ReprDigest(t *testing.T) {
	pwd := os.Getenv("AA_DB_PASSWORD")
	if pwd == "" {
		t.Skip("AA_DB_PASSWORD not set; integration test skipped")
	}
	ctx := t.Context()
	dsn := "host=" + envOr("AA_DB_HOST", "postgres") + " port=" + envOr("AA_DB_PORT", "5432") +
		" user=" + envOr("AA_DB_USER", "artist_alley") + " dbname=" + testdb.Name(t) +
		" sslmode=disable password=" + pwd
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("pool: %v", err)
	}
	t.Cleanup(pool.Close)

	backend, err := storagefs.New(t.TempDir())
	if err != nil {
		t.Fatalf("fs: %v", err)
	}
	svc := storage.NewService(backend, pool)
	svc.TempDir = t.TempDir()

	const owner int64 = 729729
	payload := make([]byte, 64)
	if _, err := rand.Read(payload); err != nil {
		t.Fatal(err)
	}
	assetID := uuid.New()
	res, err := svc.UploadOriginal(ctx, bytes.NewReader(payload), "video/mp4",
		storage.PinRef{SubjectType: "asset", SubjectID: assetID.String()})
	if err != nil {
		t.Fatalf("upload: %v", err)
	}
	sum := sha256.Sum256(payload)
	if res.Hash != hex.EncodeToString(sum[:]) {
		t.Fatalf("stored hash %s is not the payload's sha-256", res.Hash)
	}
	wantDigest := "sha-256=:" + base64.StdEncoding.EncodeToString(sum[:]) + ":"

	// A well-formed hash with a storage_objects row but no stored bytes:
	// the original is unavailable.
	missingHash := strings.Repeat("ab", 32)
	if _, err := pool.Exec(ctx,
		`INSERT INTO storage_objects (hash, size_bytes, content_type, backend) VALUES ($1, 1, 'video/mp4', 'fs')`,
		missingHash); err != nil {
		t.Fatalf("seed missing object: %v", err)
	}
	deniedID, missingID := uuid.New(), uuid.New()
	seed := func(id uuid.UUID, ownerRef int64, hash, sensitivity string) {
		if _, err := pool.Exec(ctx,
			`INSERT INTO assets (id, owner_user_ref, title, asset_type, status, processing_status, sensitivity, file_hash, file_extension)
			 VALUES ($1, $2, 'repr digest fixture', (SELECT MIN(ref) FROM asset_types), 'active', 'ready', $3, $4, 'mp4')`,
			id, ownerRef, sensitivity, hash); err != nil {
			t.Fatalf("seed asset: %v", err)
		}
	}
	seed(assetID, owner, res.Hash, "public")
	// (owner, file_hash) is unique, so the restricted copy has another owner.
	seed(deniedID, owner+1, res.Hash, "restricted")
	seed(missingID, owner, missingHash, "public")
	t.Cleanup(func() {
		c := context.Background()
		_, _ = pool.Exec(c, `DELETE FROM assets WHERE id = ANY($1)`, []uuid.UUID{assetID, deniedID, missingID})
		_, _ = pool.Exec(c, `DELETE FROM storage_pins WHERE pin_subject_type = 'asset' AND pin_subject_id = $1`, assetID.String())
		_, _ = pool.Exec(c, `DELETE FROM storage_objects WHERE hash = ANY($1)`, []string{res.Hash, missingHash})
	})

	h := NewAssetFileHandler(pool, svc, slog.New(slog.NewTextHandler(io.Discard, nil)))
	do := func(method string, id uuid.UUID, rng string, asOwner bool) *httptest.ResponseRecorder {
		req := chiCtxRequest(method, "/assets/"+id.String()+"/file", id.String())
		if rng != "" {
			req.Header.Set("Range", rng)
		}
		if asOwner {
			req = req.WithContext(auth.WithIdentity(req.Context(), &auth.Identity{UserRef: owner, AuthMethod: "session"}))
		}
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, req)
		return rr
	}

	// Successful ranges: 206, the canonical digest of the WHOLE stored object.
	for _, c := range []struct {
		rng       string
		cr        string
		from, len int
	}{
		{"bytes=0-0", "bytes 0-0/64", 0, 1},
		{"bytes=10-19", "bytes 10-19/64", 10, 10},
		{"bytes=60-", "bytes 60-63/64", 60, 4},
	} {
		rr := do(http.MethodGet, assetID, c.rng, true)
		if rr.Code != http.StatusPartialContent {
			t.Fatalf("%s: status %d body %q", c.rng, rr.Code, rr.Body.String())
		}
		if got := rr.Header().Get("Repr-Digest"); got != wantDigest {
			t.Errorf("%s: Repr-Digest %q, want %q", c.rng, got, wantDigest)
		}
		if got := rr.Header().Get("Content-Range"); got != c.cr {
			t.Errorf("%s: Content-Range %q, want %q", c.rng, got, c.cr)
		}
		if rr.Header().Get("Content-Encoding") != "" || rr.Header().Get("ETag") == "" {
			t.Errorf("%s: Content-Encoding %q ETag %q", c.rng, rr.Header().Get("Content-Encoding"), rr.Header().Get("ETag"))
		}
		if !bytes.Equal(rr.Body.Bytes(), payload[c.from:c.from+c.len]) {
			t.Errorf("%s: wrong body", c.rng)
		}
	}

	// Legacy full download and HEAD: unchanged, no digest.
	full := do(http.MethodGet, assetID, "", true)
	if full.Code != http.StatusOK || !bytes.Equal(full.Body.Bytes(), payload) || full.Header().Get("Repr-Digest") != "" {
		t.Errorf("full GET: status %d, %d bytes, Repr-Digest %q", full.Code, full.Body.Len(), full.Header().Get("Repr-Digest"))
	}
	head := do(http.MethodHead, assetID, "bytes=0-0", true)
	if head.Code != http.StatusOK || head.Header().Get("Repr-Digest") != "" {
		t.Errorf("HEAD: status %d, Repr-Digest %q", head.Code, head.Header().Get("Repr-Digest"))
	}

	// No digest on any failure.
	for name, rr := range map[string]*httptest.ResponseRecorder{
		"unsatisfiable range":            do(http.MethodGet, assetID, "bytes=1000-2000", true),
		"malformed range":                do(http.MethodGet, assetID, "bytes=abc", true),
		"denied (anonymous, restricted)": do(http.MethodGet, deniedID, "bytes=0-0", false),
		"missing original":               do(http.MethodGet, missingID, "bytes=0-0", true),
	} {
		if rr.Code == http.StatusPartialContent || rr.Code == http.StatusOK {
			t.Errorf("%s: unexpected success %d", name, rr.Code)
		}
		if got := rr.Header().Get("Repr-Digest"); got != "" {
			t.Errorf("%s (status %d): Repr-Digest %q, want none", name, rr.Code, got)
		}
	}
}
