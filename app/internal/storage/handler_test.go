// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

package storage_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/auth"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/openapi"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/openapi/strictservershim"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/storage"
	storagefs "github.com/Artist-Alley-Org/artist-alley/app/internal/storage/fs"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/testdb"
)

// End-to-end integration: real DB + fs backend, wired through the
// strict-handler chain just like the production server.
func TestUploadDownload_RoundTrip(t *testing.T) {
	pwd := os.Getenv("AA_DB_PASSWORD")
	if pwd == "" {
		t.Skip("AA_DB_PASSWORD not set; integration test skipped")
	}

	pool := openPool(t, pwd)
	t.Cleanup(pool.Close)

	root := t.TempDir()
	backend, err := storagefs.New(root)
	if err != nil {
		t.Fatalf("fs.New: %v", err)
	}
	svc := storage.NewService(backend, pool)
	svc.TempDir = t.TempDir()
	svc.GCGracePeriod = time.Second

	const userRef int64 = 424242
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	// The policy itself is the HTTP wiring's (internal/http
	// storage_read_gate.go, tested there); this suite is the byte plane,
	// so its gate admits every read and records which route asked.
	asked := 0
	handler := storage.NewHandler(svc, logger, func(context.Context, string) (bool, error) {
		asked++
		return true, nil
	})

	router := chi.NewRouter()
	router.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			id := &auth.Identity{UserRef: userRef, AuthMethod: "session"}
			next.ServeHTTP(w, r.WithContext(auth.WithIdentity(r.Context(), id)))
		})
	})
	openapi.HandlerFromMux(openapi.NewStrictHandler(shimImpl{PanicShim: &strictservershim.PanicShim{}, h: handler}, nil), router)

	payload := make([]byte, 12*1024)
	if _, err := rand.Read(payload); err != nil {
		t.Fatalf("rand: %v", err)
	}
	want := sha256.Sum256(payload)
	wantHex := hex.EncodeToString(want[:])

	t.Cleanup(func() {
		ctx := context.Background()
		_, _ = pool.Exec(ctx, `DELETE FROM storage_pins WHERE pin_subject_type='user' AND pin_subject_id=$1`, "424242")
		_, _ = pool.Exec(ctx, `DELETE FROM storage_variants WHERE object_hash=$1`, wantHex)
		_, _ = pool.Exec(ctx, `DELETE FROM storage_objects WHERE hash=$1`, wantHex)
	})

	// --- upload ---
	req := httptest.NewRequest(http.MethodPost, "/storage/objects", bytes.NewReader(payload))
	req.Header.Set("Content-Type", "application/octet-stream")
	req.Header.Set("X-Content-Type", "text/plain")
	rr := httptest.NewRecorder()
	router.ServeHTTP(rr, req)
	if rr.Code != http.StatusCreated {
		t.Fatalf("upload: status=%d body=%s", rr.Code, rr.Body.String())
	}
	var ur openapi.UploadResult
	if err := json.Unmarshal(rr.Body.Bytes(), &ur); err != nil {
		t.Fatalf("decode upload result: %v body=%s", err, rr.Body.String())
	}
	if ur.Hash != wantHex {
		t.Errorf("hash mismatch: got %s want %s", ur.Hash, wantHex)
	}
	if ur.Size != int64(len(payload)) {
		t.Errorf("size: got %d want %d", ur.Size, len(payload))
	}
	if ur.ContentType != "text/plain" {
		t.Errorf("content_type: got %q want text/plain", ur.ContentType)
	}
	if ur.Deduped {
		t.Errorf("first upload should not be deduped")
	}

	// --- second upload of same bytes: dedup hit ---
	req2 := httptest.NewRequest(http.MethodPost, "/storage/objects", bytes.NewReader(payload))
	req2.Header.Set("Content-Type", "application/octet-stream")
	req2.Header.Set("X-Content-Type", "text/plain")
	rr2 := httptest.NewRecorder()
	router.ServeHTTP(rr2, req2)
	if rr2.Code != http.StatusCreated {
		t.Fatalf("second upload: status=%d body=%s", rr2.Code, rr2.Body.String())
	}
	var ur2 openapi.UploadResult
	if err := json.Unmarshal(rr2.Body.Bytes(), &ur2); err != nil {
		t.Fatalf("decode second upload: %v", err)
	}
	if !ur2.Deduped {
		t.Errorf("second upload of same bytes should report deduped=true")
	}

	// --- full download ---
	get := httptest.NewRequest(http.MethodGet, "/storage/objects/"+wantHex, nil)
	gr := httptest.NewRecorder()
	router.ServeHTTP(gr, get)
	if gr.Code != http.StatusOK {
		t.Fatalf("download: status=%d body=%s", gr.Code, gr.Body.String())
	}
	if !bytes.Equal(gr.Body.Bytes(), payload) {
		t.Errorf("download body did not match upload (%d vs %d bytes)", gr.Body.Len(), len(payload))
	}

	// --- range download (middle 100 bytes) ---
	rng := httptest.NewRequest(http.MethodGet, "/storage/objects/"+wantHex, nil)
	rng.Header.Set("Range", "bytes=10-109")
	rnr := httptest.NewRecorder()
	router.ServeHTTP(rnr, rng)
	if rnr.Code != http.StatusPartialContent {
		t.Fatalf("range download: status=%d body=%s", rnr.Code, rnr.Body.String())
	}
	if rnr.Body.Len() != 100 {
		t.Errorf("range body len=%d want 100", rnr.Body.Len())
	}
	if !bytes.Equal(rnr.Body.Bytes(), payload[10:110]) {
		t.Errorf("range body content mismatch")
	}

	// --- 404 for missing hash ---
	missing := strings.Repeat("0", 64)
	mr := httptest.NewRecorder()
	router.ServeHTTP(mr, httptest.NewRequest(http.MethodGet, "/storage/objects/"+missing, nil))
	if mr.Code != http.StatusNotFound {
		t.Errorf("missing hash: status=%d want 404", mr.Code)
	}

	// --- every read asked the gate, naming its route ---
	if asked != 3 {
		t.Errorf("gate asked %d times, want 3 (full, range, missing)", asked)
	}

	// --- unauthenticated upload ---
	bareRouter := chi.NewRouter()
	openapi.HandlerFromMux(openapi.NewStrictHandler(shimImpl{PanicShim: &strictservershim.PanicShim{}, h: handler}, nil), bareRouter)
	ur3 := httptest.NewRecorder()
	bareRouter.ServeHTTP(ur3, httptest.NewRequest(http.MethodPost, "/storage/objects", bytes.NewReader([]byte("x"))))
	if ur3.Code != http.StatusUnauthorized {
		t.Errorf("anonymous upload: status=%d want 401", ur3.Code)
	}
}

// TestDownload_ReadGateFailsClosed: with no gate, a refusing gate or a
// failing gate, a stored object's original and range reads answer the
// same 404 as a hash this server does not have.
func TestDownload_ReadGateFailsClosed(t *testing.T) {
	pwd := os.Getenv("AA_DB_PASSWORD")
	if pwd == "" {
		t.Skip("AA_DB_PASSWORD not set; integration test skipped")
	}
	pool := openPool(t, pwd)
	t.Cleanup(pool.Close)
	backend, err := storagefs.New(t.TempDir())
	if err != nil {
		t.Fatalf("fs.New: %v", err)
	}
	svc := storage.NewService(backend, pool)
	svc.TempDir = t.TempDir()

	payload := make([]byte, 2048)
	if _, err := rand.Read(payload); err != nil {
		t.Fatalf("rand: %v", err)
	}
	pin := storage.PinRef{SubjectType: storage.PinSubjectTypeUser, SubjectID: "424244"}
	res, err := svc.UploadOriginal(t.Context(), bytes.NewReader(payload), "text/plain", pin)
	if err != nil {
		t.Fatalf("upload: %v", err)
	}
	t.Cleanup(func() {
		ctx := context.Background()
		_, _ = pool.Exec(ctx, `DELETE FROM storage_pins WHERE object_hash=$1`, res.Hash)
		_, _ = pool.Exec(ctx, `DELETE FROM storage_variants WHERE object_hash=$1`, res.Hash)
		_, _ = pool.Exec(ctx, `DELETE FROM storage_objects WHERE hash=$1`, res.Hash)
	})

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	missing := strings.Repeat("0", 64)
	for name, gate := range map[string]storage.ReadGate{
		"no gate":  nil,
		"refusing": func(context.Context, string) (bool, error) { return false, nil },
		"failing": func(context.Context, string) (bool, error) {
			return false, errors.New("lookup failed")
		},
	} {
		router := chi.NewRouter()
		router.Use(func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				id := &auth.Identity{UserRef: 424244, AuthMethod: "session"}
				next.ServeHTTP(w, r.WithContext(auth.WithIdentity(r.Context(), id)))
			})
		})
		h := storage.NewHandler(svc, logger, gate)
		openapi.HandlerFromMux(openapi.NewStrictHandler(shimImpl{PanicShim: &strictservershim.PanicShim{}, h: h}, nil), router)

		read := func(path, rng string) *httptest.ResponseRecorder {
			req := httptest.NewRequest(http.MethodGet, path, nil)
			if rng != "" {
				req.Header.Set("Range", rng)
			}
			rr := httptest.NewRecorder()
			router.ServeHTTP(rr, req)
			return rr
		}
		unknown := read("/storage/objects/"+missing, "")
		for what, rr := range map[string]*httptest.ResponseRecorder{
			"original": read("/storage/objects/"+res.Hash, ""),
			"range":    read("/storage/objects/"+res.Hash, "bytes=0-9"),
		} {
			if rr.Code != http.StatusNotFound || rr.Body.String() != unknown.Body.String() {
				t.Errorf("%s, %s: status=%d body=%q, want the unknown hash's 404 %q", name, what, rr.Code, rr.Body.String(), unknown.Body.String())
			}
		}
	}
}

// readCountingBackend counts the reads that reach the backend.
type readCountingBackend struct {
	storage.Backend
	reads int
}

func (b *readCountingBackend) Get(ctx context.Context, hash, variant string) (io.ReadCloser, *storage.ObjectInfo, error) {
	b.reads++
	return b.Backend.Get(ctx, hash, variant)
}

func (b *readCountingBackend) GetRange(ctx context.Context, hash, variant string, offset, length int64) (io.ReadCloser, error) {
	b.reads++
	return b.Backend.GetRange(ctx, hash, variant, offset, length)
}

func (b *readCountingBackend) Stat(ctx context.Context, hash, variant string) (*storage.ObjectInfo, error) {
	b.reads++
	return b.Backend.Stat(ctx, hash, variant)
}

// TestDownloadVariant_Unavailable: the by-hash variant route never serves.
// Anonymous is 401; every signed-in read, with or without Range, of a
// stored object's variant or of an unknown hash is the same 404 as the
// original route's unknown hash, without asking the gate or reading the
// backend, even with a gate that admits everything.
func TestDownloadVariant_Unavailable(t *testing.T) {
	pwd := os.Getenv("AA_DB_PASSWORD")
	if pwd == "" {
		t.Skip("AA_DB_PASSWORD not set; integration test skipped")
	}
	pool := openPool(t, pwd)
	t.Cleanup(pool.Close)
	fsb, err := storagefs.New(t.TempDir())
	if err != nil {
		t.Fatalf("fs.New: %v", err)
	}
	backend := &readCountingBackend{Backend: fsb}
	svc := storage.NewService(backend, pool)
	svc.TempDir = t.TempDir()

	payload := make([]byte, 2048)
	if _, err := rand.Read(payload); err != nil {
		t.Fatalf("rand: %v", err)
	}
	pin := storage.PinRef{SubjectType: storage.PinSubjectTypeUser, SubjectID: "424245"}
	res, err := svc.UploadOriginal(t.Context(), bytes.NewReader(payload), "text/plain", pin)
	if err != nil {
		t.Fatalf("upload: %v", err)
	}
	t.Cleanup(func() {
		ctx := context.Background()
		_, _ = pool.Exec(ctx, `DELETE FROM storage_pins WHERE object_hash=$1`, res.Hash)
		_, _ = pool.Exec(ctx, `DELETE FROM storage_variants WHERE object_hash=$1`, res.Hash)
		_, _ = pool.Exec(ctx, `DELETE FROM storage_objects WHERE hash=$1`, res.Hash)
	})

	asked := 0
	h := storage.NewHandler(svc, slog.New(slog.NewTextHandler(io.Discard, nil)), func(context.Context, string) (bool, error) {
		asked++
		return true, nil
	})
	signedIn := chi.NewRouter()
	signedIn.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			id := &auth.Identity{UserRef: 424245, AuthMethod: "session"}
			next.ServeHTTP(w, r.WithContext(auth.WithIdentity(r.Context(), id)))
		})
	})
	openapi.HandlerFromMux(openapi.NewStrictHandler(shimImpl{PanicShim: &strictservershim.PanicShim{}, h: h}, nil), signedIn)
	anonymous := chi.NewRouter()
	openapi.HandlerFromMux(openapi.NewStrictHandler(shimImpl{PanicShim: &strictservershim.PanicShim{}, h: h}, nil), anonymous)

	read := func(r http.Handler, path, rng string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		if rng != "" {
			req.Header.Set("Range", rng)
		}
		rr := httptest.NewRecorder()
		r.ServeHTTP(rr, req)
		return rr
	}
	// The original route's unknown-hash answer, with a refusing gate: the
	// body every variant read must match.
	refuse := storage.NewHandler(svc, slog.New(slog.NewTextHandler(io.Discard, nil)), nil)
	refuseRouter := chi.NewRouter()
	refuseRouter.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			next.ServeHTTP(w, r.WithContext(auth.WithIdentity(r.Context(), &auth.Identity{UserRef: 424245, AuthMethod: "session"})))
		})
	})
	openapi.HandlerFromMux(openapi.NewStrictHandler(shimImpl{PanicShim: &strictservershim.PanicShim{}, h: refuse}, nil), refuseRouter)
	unknown := read(refuseRouter, "/storage/objects/"+strings.Repeat("0", 64), "")

	before := backend.reads
	for _, path := range []string{
		"/storage/objects/" + res.Hash + "/variants/original",
		"/storage/objects/" + res.Hash + "/variants/preview_2048",
		"/storage/objects/" + strings.Repeat("0", 64) + "/variants/original",
	} {
		for _, rng := range []string{"", "bytes=0-9"} {
			if rr := read(signedIn, path, rng); rr.Code != http.StatusNotFound || rr.Body.String() != unknown.Body.String() {
				t.Errorf("%s (range %q): status=%d body=%q, want the unknown hash's 404 %q", path, rng, rr.Code, rr.Body.String(), unknown.Body.String())
			}
			if rr := read(anonymous, path, rng); rr.Code != http.StatusUnauthorized {
				t.Errorf("%s (range %q), anonymous: status=%d, want 401", path, rng, rr.Code)
			}
		}
	}
	if asked != 0 {
		t.Errorf("the variant route asked the gate %d times, want 0", asked)
	}
	if backend.reads != before {
		t.Errorf("the variant route read the backend %d times, want 0", backend.reads-before)
	}
	// The original route of the same object still serves through the gate.
	if rr := read(signedIn, "/storage/objects/"+res.Hash, ""); rr.Code != http.StatusOK || !bytes.Equal(rr.Body.Bytes(), payload) {
		t.Errorf("original: status=%d", rr.Code)
	}
	if asked != 1 {
		t.Errorf("the original route asked the gate %d times, want 1", asked)
	}
}

// shimImpl routes only storage methods to the real handler;
// every other StrictServerInterface method panics via the
// embedded *strictservershim.PanicShim so a misrouted test
// surfaces loudly.
type shimImpl struct {
	*strictservershim.PanicShim
	h *storage.Handler
}

func (s shimImpl) UploadStorageObject(ctx context.Context, req openapi.UploadStorageObjectRequestObject) (openapi.UploadStorageObjectResponseObject, error) {
	return s.h.UploadStorageObject(ctx, req)
}
func (s shimImpl) DownloadStorageObject(ctx context.Context, req openapi.DownloadStorageObjectRequestObject) (openapi.DownloadStorageObjectResponseObject, error) {
	return s.h.DownloadStorageObject(ctx, req)
}
func (s shimImpl) DownloadStorageObjectVariant(ctx context.Context, req openapi.DownloadStorageObjectVariantRequestObject) (openapi.DownloadStorageObjectVariantResponseObject, error) {
	return s.h.DownloadStorageObjectVariant(ctx, req)
}

func openPool(t *testing.T, pwd string) *pgxpool.Pool {
	t.Helper()
	host := envOr("AA_DB_HOST", "postgres")
	port := envOr("AA_DB_PORT", "5432")
	user := envOr("AA_DB_USER", "artist_alley")
	name := testdb.Name(t)
	dsn := "host=" + host + " port=" + port + " user=" + user +
		" dbname=" + name + " sslmode=disable password=" + pwd
	ctx := t.Context()

	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("pool: %v", err)
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		t.Fatalf("ping: %v", err)
	}
	return pool
}

func envOr(key, def string) string {
	if v, ok := os.LookupEnv(key); ok && v != "" {
		return v
	}
	return def
}
