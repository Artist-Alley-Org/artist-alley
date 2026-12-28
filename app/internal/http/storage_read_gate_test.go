// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// The by-hash storage read gate (#1575, storage_read_gate.go), through
// the real strict handler chain against a live database and an fs
// backend: ordinary local uploads and reads, objects a peer's bytes were
// imported into the way the receiver imports them, received records as
// the receiver core leaves them, and local subtitle tracks. Skips without
// AA_DB_PASSWORD.

package http

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/assets"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/auth"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/assetingest"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/casfetch"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/openapi"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/openapi/strictservershim"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/storage"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/storage/fs"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/subtitles"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/visibility"
)

// storageGateShim routes only the storage methods to the real handler.
type storageGateShim struct {
	*strictservershim.PanicShim
	h *storage.Handler
}

func (s storageGateShim) UploadStorageObject(ctx context.Context, req openapi.UploadStorageObjectRequestObject) (openapi.UploadStorageObjectResponseObject, error) {
	return s.h.UploadStorageObject(ctx, req)
}
func (s storageGateShim) DownloadStorageObject(ctx context.Context, req openapi.DownloadStorageObjectRequestObject) (openapi.DownloadStorageObjectResponseObject, error) {
	return s.h.DownloadStorageObject(ctx, req)
}
func (s storageGateShim) DownloadStorageObjectVariant(ctx context.Context, req openapi.DownloadStorageObjectVariantRequestObject) (openapi.DownloadStorageObjectVariantResponseObject, error) {
	return s.h.DownloadStorageObjectVariant(ctx, req)
}

// gateFx is one test's database, store, router and owned rows.
type gateFx struct {
	t       *testing.T
	pool    *pgxpool.Pool
	svc     *storage.Service
	router  http.Handler
	peer    uuid.UUID
	peerURL string
	owner   int64 // a local user who owns the fixture assets
	other   int64 // a signed-in user who owns nothing
	admin   int64
	cleanup []func()
}

// caller describes the request's identity: ref 0 is anonymous.
type caller struct {
	ref    int64
	admin  bool
	mature bool // a viewer who qualifies for mature content
}

func newGateFx(t *testing.T) *gateFx {
	t.Helper()
	pool := openPoolForSensitivity(t)
	t.Cleanup(pool.Close)
	backend, err := fs.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	f := &gateFx{t: t, pool: pool, svc: storage.NewService(backend, pool)}
	f.svc.TempDir = t.TempDir()
	f.owner, f.other, f.admin = f.user("gate-owner"), f.user("gate-other"), f.user("gate-admin")
	f.peerURL = "https://origin-" + uuid.NewString()[:8] + ".example"
	if err := pool.QueryRow(t.Context(), `INSERT INTO federation_peers (instance_url, display_name, instance_public_key, enabled, status,
		    handshake_by_user_ref, capabilities)
		VALUES ($1, 'origin', 'k', TRUE, 'connected', $2, '["share-lifecycle-1","archival-1","original-transfer-1"]'::jsonb) RETURNING id`,
		f.peerURL, f.admin).Scan(&f.peer); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		c := context.Background()
		_, _ = pool.Exec(c, `DELETE FROM federation_peers WHERE id = $1`, f.peer) // records cascade, their pins are released
		for i := len(f.cleanup) - 1; i >= 0; i-- {
			f.cleanup[i]()
		}
		_, _ = pool.Exec(c, `DELETE FROM "user" WHERE ref = ANY($1)`, []int64{f.owner, f.other, f.admin})
	})

	h := storage.NewHandler(f.svc, slog.New(slog.NewTextHandler(io.Discard, nil)), newStorageReadGate(pool))
	r := chi.NewRouter()
	r.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			ctx := req.Context()
			if ref, _ := strconv.ParseInt(req.Header.Get("X-Test-User"), 10, 64); ref > 0 {
				id := &auth.Identity{UserRef: ref, AuthMethod: "session"}
				if req.Header.Get("X-Test-Admin") == "1" {
					id.Capabilities = []string{visibility.SystemAdmin}
				}
				ctx = auth.WithIdentity(ctx, id)
				ctx = visibility.WithMatureViewer(ctx, visibility.MatureViewer{
					SignedIn: true, OptedIn: req.Header.Get("X-Test-Mature") == "1", InstanceAllows: true})
			}
			next.ServeHTTP(w, req.WithContext(ctx))
		})
	})
	r.Use(storageObjectsNoStore)
	openapi.HandlerFromMuxWithBaseURL(openapi.NewStrictHandler(storageGateShim{PanicShim: &strictservershim.PanicShim{}, h: h}, nil), r, "/api/v1")
	f.router = r
	return f
}

func (f *gateFx) user(prefix string) int64 {
	f.t.Helper()
	var ref int64
	if err := f.pool.QueryRow(context.Background(), `INSERT INTO "user" (username, fullname, approved) VALUES ($1, 'Gate', 1) RETURNING ref`,
		prefix+"-"+uuid.NewString()[:6]).Scan(&ref); err != nil {
		f.t.Fatal(err)
	}
	return ref
}

// read is one by-hash GET as c; rng is an optional Range header.
func (f *gateFx) read(c caller, path, rng string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, "/api/v1/storage/objects/"+path, nil)
	if c.ref > 0 {
		req.Header.Set("X-Test-User", strconv.FormatInt(c.ref, 10))
	}
	if c.admin {
		req.Header.Set("X-Test-Admin", "1")
	}
	if c.mature {
		req.Header.Set("X-Test-Mature", "1")
	}
	if rng != "" {
		req.Header.Set("Range", rng)
	}
	rr := httptest.NewRecorder()
	f.router.ServeHTTP(rr, req)
	if got := rr.Header().Get("Cache-Control"); got != "no-store" {
		f.t.Errorf("GET %s: Cache-Control %q, want no-store", path, got)
	}
	return rr
}

// unknown is the answer for a hash this server does not have.
func (f *gateFx) unknown(c caller) *httptest.ResponseRecorder {
	return f.read(c, strings.Repeat("0", 64), "")
}

// expect asserts the original and range reads of hash as c: served (the
// bytes) or refused exactly like an unknown hash. The variant route is
// unavailable, so it always answers that same 404, for every object.
func (f *gateFx) expect(c caller, what, hash string, body []byte, original bool) {
	f.t.Helper()
	unknown := f.unknown(c)
	check := func(kind string, rr *httptest.ResponseRecorder, allowed bool, wantStatus int, want []byte) {
		f.t.Helper()
		if allowed {
			if rr.Code != wantStatus || !bytes.Equal(rr.Body.Bytes(), want) {
				f.t.Errorf("%s, %s: status=%d len=%d, want %d with the bytes", what, kind, rr.Code, rr.Body.Len(), wantStatus)
			}
			return
		}
		if rr.Code != http.StatusNotFound || rr.Body.String() != unknown.Body.String() {
			f.t.Errorf("%s, %s: status=%d body=%q, want the unknown hash's %d %q", what, kind, rr.Code, rr.Body.String(), unknown.Code, unknown.Body.String())
		}
	}
	check("original", f.read(c, hash, ""), original, http.StatusOK, body)
	check("range", f.read(c, hash, "bytes=2-9"), original, http.StatusPartialContent, body[2:10])
	check("variant", f.read(c, hash+"/variants/original", ""), false, 0, nil)
	check("variant range", f.read(c, hash+"/variants/original", "bytes=2-9"), false, 0, nil)
}

// bytesOf is fresh content and its hash.
func bytesOf(t *testing.T, prefix string) ([]byte, string) {
	t.Helper()
	b := make([]byte, 1024)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	copy(b, prefix)
	sum := sha256.Sum256(b)
	return b, hex.EncodeToString(sum[:])
}

// forget removes every row of hash when the test ends.
func (f *gateFx) forget(hash string) {
	f.cleanup = append(f.cleanup, func() {
		c := context.Background()
		_, _ = f.pool.Exec(c, `DELETE FROM storage_pins WHERE object_hash = $1`, hash)
		_, _ = f.pool.Exec(c, `DELETE FROM storage_variants WHERE object_hash = $1`, hash)
		_, _ = f.pool.Exec(c, `DELETE FROM storage_objects WHERE hash = $1`, hash)
	})
}

// upload stores b as a local upload of user ref (the ordinary
// POST /storage/objects path's service call).
func (f *gateFx) upload(ref int64, b []byte) storage.PinRef {
	f.t.Helper()
	pin := storage.PinRef{SubjectType: storage.PinSubjectTypeUser, SubjectID: strconv.FormatInt(ref, 10)}
	res, err := f.svc.UploadOriginal(context.Background(), bytes.NewReader(b), "text/plain", pin)
	if err != nil {
		f.t.Fatal(err)
	}
	f.forget(res.Hash)
	return pin
}

// fetchImport imports b as the receiver's fetch does (casfetch): a
// verified import from the peer, held under a fetch pin.
func (f *gateFx) fetchImport(b []byte, hash string) storage.PinRef {
	f.t.Helper()
	tmp := filepath.Join(f.t.TempDir(), "fetched")
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		f.t.Fatal(err)
	}
	pin := storage.PinRef{SubjectType: casfetch.IngestPinType, SubjectID: uuid.NewString()}
	if _, err := f.svc.ImportVerified(context.Background(), storage.ImportRequest{
		TempPath: tmp, Hash: hash, Size: int64(len(b)), ContentType: "application/octet-stream",
		OriginServerID: f.peer, IntentID: uuid.New(), Pin: pin,
	}); err != nil {
		f.t.Fatal(err)
	}
	f.forget(hash)
	return pin
}

// completeRecord writes a complete received record whose original is
// hash, in one transaction, as the receiver core leaves one: verified and
// pinned under the record.
func (f *gateFx) completeRecord(hash string, size int) uuid.UUID {
	f.t.Helper()
	ctx := context.Background()
	id := uuid.New()
	object := f.peerURL + "/assets/" + uuid.NewString()
	member := fmt.Sprintf(`{"id":%q,"description":{"title":"Gate"}}`, object)
	if err := pgx.BeginFunc(ctx, f.pool, func(tx pgx.Tx) error {
		for _, q := range []struct {
			sql  string
			args []any
		}{
			{`INSERT INTO federation_received_assets
				(id, peer_id, activity_uri, actor_uri, origin_asset_uri, origin_asset_id, version_uri, version_number,
				 file_set_sha256, record, sensitivity, signer_key_id)
				VALUES ($1, $2, $3, $4, $5, gen_random_uuid(), $6, 1, $7, $8::jsonb, 'public', 'k')`,
				[]any{id, f.peer, f.peerURL + "/activities/" + uuid.NewString(), f.peerURL + "/users/alice", object,
					object + "/versions/1", strings.Repeat("0", 64), member}},
			{`INSERT INTO federation_received_asset_files
				(received_asset_id, position, role, object_hash, size_bytes, checksums, declared_media_type)
				VALUES ($1, 0, 'original', $2, $3, '[]'::jsonb, 'text/plain')`, []any{id, hash, size}},
			{`INSERT INTO storage_pins (object_hash, pin_subject_type, pin_subject_id) VALUES ($2, $3, $1::text)`,
				[]any{id, hash, assetingest.PinSubjectType}},
			{`UPDATE storage_objects SET gc_eligible_at = NULL WHERE hash = $1`, []any{hash}},
			{`UPDATE federation_received_asset_files SET state = 'verified', verified_at = now(),
			    detected_media_type = 'text/plain', detected_by = 'net/http.DetectContentType'
			  WHERE received_asset_id = $1`, []any{id}},
			{`UPDATE federation_received_assets SET state = 'complete', completed_at = now(), authorizing_grant_id = gen_random_uuid()
			  WHERE id = $1`, []any{id}},
		} {
			if _, err := tx.Exec(ctx, q.sql, q.args...); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		f.t.Fatalf("complete record: %v", err)
	}
	return id
}

// withdraw applies the origin's tombstone as the receiver does: the
// record's pins released, the record and its original withdrawn (the
// original keeps its verified_at).
func (f *gateFx) withdraw(id uuid.UUID) {
	f.t.Helper()
	ctx := context.Background()
	if err := pgx.BeginFunc(ctx, f.pool, func(tx pgx.Tx) error {
		var object string
		if err := tx.QueryRow(ctx, `SELECT origin_asset_uri FROM federation_received_assets WHERE id = $1`, id).Scan(&object); err != nil {
			return err
		}
		tomb := fmt.Sprintf(`{"id":%q,"formerType":"aa:Asset","deleted":"2026-11-21T09:00:00Z","lastVersion":%q}`, object, object+"/versions/1")
		for _, q := range []struct {
			sql  string
			args []any
		}{
			{`INSERT INTO federation_received_tombstones (peer_id, origin_asset_uri, activity_uri, actor_uri, tombstone, deleted, last_version)
			  VALUES ($1, $2, $3, $4, $5::jsonb, '2026-11-21T09:00:00Z', $6)`,
				[]any{f.peer, object, f.peerURL + "/activities/" + uuid.NewString(), f.peerURL + "/users/alice", tomb, object + "/versions/1"}},
			{`SELECT federation_received_asset_release_pins(ARRAY[$1::text])`, []any{id.String()}},
			{`UPDATE federation_received_assets SET state = 'withdrawn', reason = 'withdrawn', withdrawn_at = now() WHERE id = $1`, []any{id}},
			{`UPDATE federation_received_asset_files SET state = 'withdrawn' WHERE received_asset_id = $1 AND role = 'original'`, []any{id}},
		} {
			if _, err := tx.Exec(ctx, q.sql, q.args...); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		f.t.Fatalf("withdraw: %v", err)
	}
}

// asset is a local asset row owned by f.owner.
func (f *gateFx) asset(id uuid.UUID, sensitivity string, mature bool) uuid.UUID {
	f.t.Helper()
	if _, err := f.pool.Exec(context.Background(), `INSERT INTO assets (id, title, asset_type, status, owner_user_ref, sensitivity, mature)
		VALUES ($1, 'gate subtitle asset', 1, 'active', $2, $3, $4)`, id, f.owner, sensitivity, mature); err != nil {
		f.t.Fatal(err)
	}
	f.cleanup = append(f.cleanup, func() {
		_, _ = f.pool.Exec(context.Background(), `DELETE FROM assets WHERE id = $1`, id)
	})
	return id
}

// track attaches hash as asset's subtitle track for lang, with the
// track's pin, as the subtitles handler records one.
func (f *gateFx) track(asset uuid.UUID, lang, hash string) {
	f.t.Helper()
	ctx := context.Background()
	if _, err := f.pool.Exec(ctx, `INSERT INTO asset_subtitle_tracks (asset_id, lang, file_hash, source_format) VALUES ($1, $2, $3, 'vtt')`,
		asset, lang, hash); err != nil {
		f.t.Fatal(err)
	}
	if err := f.svc.AddPin(ctx, storage.PinRef{SubjectType: subtitles.PinSubjectTypeTrack, SubjectID: subtitles.TrackPinSubjectID(asset, lang)}, hash); err != nil {
		f.t.Fatal(err)
	}
}

// Local objects keep their by-hash original behaviour: any signed-in
// caller reads the original and a range; the variant route is 404 for
// them too; anonymous is 401; every answer is no-store.
func TestStorageReadGate_LocalObjectsUnchanged(t *testing.T) {
	f := newGateFx(t)
	b, hash := bytesOf(t, "local")
	f.upload(f.owner, b)
	for _, c := range []caller{{ref: f.owner}, {ref: f.other}, {ref: f.admin, admin: true}} {
		f.expect(c, fmt.Sprintf("local object, user %d", c.ref), hash, b, true)
	}
	for _, path := range []string{hash, hash + "/variants/original"} {
		for _, rng := range []string{"", "bytes=2-9"} {
			if rr := f.read(caller{}, path, rng); rr.Code != http.StatusUnauthorized {
				t.Errorf("anonymous %s (range %q): status=%d, want 401", path, rng, rr.Code)
			}
		}
	}
	if rr := f.unknown(caller{ref: f.other}); rr.Code != http.StatusNotFound {
		t.Errorf("unknown hash: status=%d, want 404", rr.Code)
	}
}

// Each durable received-provenance source refuses the object on every
// route, to every caller, through the receiver's lifecycle: a fetch in
// progress, a failed fetch, a complete record, and a withdrawal.
func TestStorageReadGate_ReceivedProvenanceIsRefused(t *testing.T) {
	f := newGateFx(t)
	everyone := []caller{{ref: f.owner}, {ref: f.other}, {ref: f.admin, admin: true}}

	// A fetch in progress: origin_server_id and the fetch pin.
	fetched, fhash := bytesOf(t, "fetched")
	pin := f.fetchImport(fetched, fhash)
	for _, c := range everyone {
		f.expect(c, "fetch in progress", fhash, fetched, false)
	}
	// The fetch failed and released its pin: origin_server_id alone.
	if err := f.svc.RemovePin(context.Background(), pin, fhash); err != nil {
		t.Fatal(err)
	}
	for _, c := range everyone {
		f.expect(c, "failed fetch", fhash, fetched, false)
	}

	// Bytes that were local first, then received: a complete record's
	// pin and its verified original. The uploader's own pin gives no
	// permission here.
	held, hhash := bytesOf(t, "held")
	upPin := f.upload(f.owner, held)
	f.expect(caller{ref: f.owner}, "local before the record", hhash, held, true)
	rec := f.completeRecord(hhash, len(held))
	for _, c := range everyone {
		f.expect(c, "complete record", hhash, held, false)
	}
	// Withdrawn: the record's pins are released and the upload pin is
	// gone too; the verified original row still marks the bytes.
	if err := f.svc.RemovePin(context.Background(), upPin, hhash); err != nil {
		t.Fatal(err)
	}
	f.withdraw(rec)
	for _, c := range everyone {
		f.expect(c, "withdrawn record", hhash, held, false)
	}
}

// A fetch that reused an object which was local first, and then failed,
// never accepted the bytes: once its pin is released, the object is the
// local object it was.
func TestStorageReadGate_AFailedFetchOfLocalBytesRestoresLocalBehaviour(t *testing.T) {
	f := newGateFx(t)
	b, hash := bytesOf(t, "reused")
	f.upload(f.owner, b)
	pin := f.fetchImport(b, hash) // dedups onto the local object; its origin stays as first recorded
	f.expect(caller{ref: f.other}, "reused by a fetch in progress", hash, b, false)
	if err := f.svc.RemovePin(context.Background(), pin, hash); err != nil {
		t.Fatal(err)
	}
	f.expect(caller{ref: f.other}, "after the failed fetch", hash, b, true)
}

// The local subtitle exception: the original route only, for a caller who
// may reach the track's local asset (row, bytes and the mature axis), with
// the track's pin on this exact object.
func TestStorageReadGate_LocalSubtitleException(t *testing.T) {
	f := newGateFx(t)
	vtt, hash := bytesOf(t, "WEBVTT\n\n")
	f.fetchImport(vtt, hash) // the same bytes also arrived from the peer

	// No track: refused, admin included.
	f.expect(caller{ref: f.admin, admin: true}, "no track, admin", hash, vtt, false)

	public := f.asset(uuid.New(), "public", false)
	f.track(public, "en", hash)
	for _, c := range []caller{{ref: f.owner}, {ref: f.other}} {
		f.expect(c, "public asset's track", hash, vtt, true)
	}

	// The track's asset deleted: the row plane refuses.
	if _, err := f.pool.Exec(context.Background(), `UPDATE assets SET deleted_at = now() WHERE id = $1`, public); err != nil {
		t.Fatal(err)
	}
	f.expect(caller{ref: f.other}, "deleted asset's track", hash, vtt, false)
}

// The exception follows the content plane and the mature axis of the
// track's asset, and its pin.
func TestStorageReadGate_SubtitleExceptionFollowsLocalRules(t *testing.T) {
	f := newGateFx(t)
	vtt, hash := bytesOf(t, "WEBVTT\n\n")
	f.fetchImport(vtt, hash)

	restricted := f.asset(uuid.New(), "restricted", false)
	f.track(restricted, "en", hash)
	f.expect(caller{ref: f.other}, "restricted asset, another user", hash, vtt, false)
	f.expect(caller{ref: f.owner}, "restricted asset, its owner", hash, vtt, true)
	f.expect(caller{ref: f.admin, admin: true}, "restricted asset, admin under the local rule", hash, vtt, true)
	if _, err := f.pool.Exec(context.Background(), `DELETE FROM asset_subtitle_tracks WHERE asset_id = $1`, restricted); err != nil {
		t.Fatal(err)
	}

	mature := f.asset(uuid.New(), "public", true)
	f.track(mature, "en", hash)
	f.expect(caller{ref: f.other}, "mature asset, viewer not opted in", hash, vtt, false)
	f.expect(caller{ref: f.other, mature: true}, "mature asset, qualified viewer", hash, vtt, true)

	// The pin of the track is on this object: without it, no exception.
	if err := f.svc.RemovePin(context.Background(), storage.PinRef{SubjectType: subtitles.PinSubjectTypeTrack,
		SubjectID: subtitles.TrackPinSubjectID(mature, "en")}, hash); err != nil {
		t.Fatal(err)
	}
	f.expect(caller{ref: f.other, mature: true}, "track without its pin", hash, vtt, false)
}

// Shared content: every asset whose track has these bytes is considered,
// with no cutoff, and one the caller may reach is enough; the remote
// asset kind never is.
func TestStorageReadGate_SharedSubtitleBytes(t *testing.T) {
	f := newGateFx(t)
	vtt, hash := bytesOf(t, "WEBVTT\n\n")
	f.fetchImport(vtt, hash)
	for i := 0; i < 20; i++ {
		f.track(f.asset(uuid.New(), "restricted", false), "en", hash)
	}
	f.expect(caller{ref: f.other}, "twenty restricted tracks", hash, vtt, false)
	// A readable asset that sorts after every other candidate.
	readable := f.asset(uuid.MustParse("ffffffff-ffff-4fff-bfff-"+fmt.Sprintf("%012x", uint64(f.other))), "public", false)
	f.track(readable, "fr", hash)
	f.expect(caller{ref: f.other}, "one readable among twenty-one", hash, vtt, true)
}

// A lookup that cannot complete fails closed as the same 404, and still
// no-store.
func TestStorageReadGate_FailedLookupFailsClosed(t *testing.T) {
	f := newGateFx(t)
	b, hash := bytesOf(t, "local")
	f.upload(f.owner, b)
	closed := openPoolForSensitivity(t)
	closed.Close()
	h := storage.NewHandler(f.svc, slog.New(slog.NewTextHandler(io.Discard, nil)), newStorageReadGate(closed))
	r := chi.NewRouter()
	r.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			next.ServeHTTP(w, req.WithContext(auth.WithIdentity(req.Context(), &auth.Identity{UserRef: f.other, AuthMethod: "session"})))
		})
	})
	r.Use(storageObjectsNoStore)
	openapi.HandlerFromMuxWithBaseURL(openapi.NewStrictHandler(storageGateShim{PanicShim: &strictservershim.PanicShim{}, h: h}, nil), r, "/api/v1")
	for _, path := range []string{hash, hash + "/variants/original"} {
		rr := httptest.NewRecorder()
		r.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/api/v1/storage/objects/"+path, nil))
		if rr.Code != http.StatusNotFound || rr.Header().Get("Cache-Control") != "no-store" {
			t.Errorf("%s with a failed lookup: status=%d cache=%q, want 404 no-store", path, rr.Code, rr.Header().Get("Cache-Control"))
		}
	}
}

// The no-store middleware covers only the two by-hash GET routes.
func TestStorageObjectsNoStore_Scope(t *testing.T) {
	h := storageObjectsNoStore(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }))
	for _, c := range []struct {
		method, path string
		want         string
	}{
		{http.MethodGet, "/api/v1/storage/objects/" + strings.Repeat("a", 64), "no-store"},
		{http.MethodGet, "/api/v1/storage/objects/" + strings.Repeat("a", 64) + "/variants/preview_2048", "no-store"},
		{http.MethodPost, "/api/v1/storage/objects", ""},
		{http.MethodGet, "/api/v1/assets", ""},
	} {
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, httptest.NewRequest(c.method, c.path, nil))
		if got := rr.Header().Get("Cache-Control"); got != c.want {
			t.Errorf("%s %s: Cache-Control %q, want %q", c.method, c.path, got, c.want)
		}
	}
}

// GetAsset attaches an asset's uploaded subtitle tracks to a readable
// response only (#1830). A caller who may list the asset but not open it
// gets the withheld placeholder, and a track's language, label and CAS
// hash are content the placeholder's allow-list does not carry.
func TestGetAsset_SubtitleTracksOnlyOnReadableResponse(t *testing.T) {
	f := newGateFx(t)
	vtt, hash := bytesOf(t, "WEBVTT\n\n")
	f.upload(f.owner, vtt)
	id := f.asset(uuid.New(), "restricted", false)
	f.track(id, "en", hash)

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	s := &apiServer{
		assets:    assets.NewHandler(f.pool, f.svc, logger, nil, nil, nil),
		subtitles: subtitles.NewHandler(f.pool, nil, logger),
	}
	get := func(ref int64) openapi.Asset {
		t.Helper()
		ctx := auth.WithIdentity(context.Background(), &auth.Identity{UserRef: ref, AuthMethod: "session"})
		ctx = visibility.WithMatureViewer(ctx, visibility.MatureViewer{SignedIn: true, InstanceAllows: true})
		resp, err := s.GetAsset(ctx, openapi.GetAssetRequestObject{Id: id})
		if err != nil {
			t.Fatalf("GetAsset as %d: %v", ref, err)
		}
		r, ok := resp.(openapi.GetAsset200JSONResponse)
		if !ok {
			t.Fatalf("GetAsset as %d: %T, want 200", ref, resp)
		}
		return openapi.Asset(r)
	}

	// The owner reads the asset: its track rides along.
	own := get(f.owner)
	if own.Restricted {
		t.Fatal("owner: got a withheld placeholder")
	}
	if own.SubtitleTracks == nil || len(*own.SubtitleTracks) != 1 ||
		(*own.SubtitleTracks)[0].Lang != "en" || (*own.SubtitleTracks)[0].FileHash != hash {
		t.Fatalf("owner: subtitle_tracks = %+v, want the one en track", own.SubtitleTracks)
	}

	// Another user may list it but not open it: the placeholder, unchanged.
	other := get(f.other)
	if !other.Restricted {
		t.Fatal("other user: want the withheld placeholder")
	}
	if other.SubtitleTracks != nil {
		t.Fatalf("other user: placeholder carries subtitle_tracks %+v", *other.SubtitleTracks)
	}
	if other.Title != nil || other.FileHash != nil || other.Metadata != nil {
		t.Fatalf("other user: placeholder carries content fields (title %v, file_hash %v, metadata %v)",
			other.Title != nil, other.FileHash != nil, other.Metadata != nil)
	}
}
