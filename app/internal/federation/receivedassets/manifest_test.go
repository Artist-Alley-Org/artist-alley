// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// #1575: the received IIIF manifest (manifest.go) against a live database,
// real stored bytes and the production inbound grant record, through the
// handler and through the generated strict router behind NoStore. Benign
// fixtures only. Skips without AA_DB_PASSWORD.

package receivedassets_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/mscrnt/artist-alley/app/internal/auth"
	"github.com/mscrnt/artist-alley/app/internal/federation/assetingest"
	"github.com/mscrnt/artist-alley/app/internal/federation/receivedassets"
	"github.com/mscrnt/artist-alley/app/internal/openapi"
	"github.com/mscrnt/artist-alley/app/internal/openapi/strictservershim"
	"github.com/mscrnt/artist-alley/app/internal/storage"
)

// manifestHandler is the fixture's handler with the configured site base.
func (f *fx) manifestHandler(base string) *receivedassets.Handler {
	return &receivedassets.Handler{Pool: f.pool, Storage: f.svc,
		SiteBaseURL: func(context.Context) string { return base }}
}

// fileSpec is one entry of a multi-file record: an original (measured
// when w and h are set) or a claim of another role.
type fileSpec struct {
	role string
	w, h int
}

// multi writes a record from p with the files in specs at positions 0..n,
// in state complete or pending, as the receiver core leaves one: every
// original uploaded, pinned, verified, identified and (when given)
// measured in the one transaction that completes the record.
func (f *fx) multi(p peer, sensitivity, state string, specs ...fileSpec) record {
	f.t.Helper()
	ctx := context.Background()
	r := record{id: uuid.New(), peer: p}
	r.object = p.url + "/assets/" + uuid.NewString()
	type held struct {
		hash string
		size int
	}
	files := make([]held, len(specs))
	for i, s := range specs {
		body := make([]byte, 2048)
		_, _ = rand.Read(body)
		copy(body, []byte("\x89PNG\r\n\x1a\n"))
		sum := sha256.Sum256(body)
		files[i] = held{hex.EncodeToString(sum[:]), len(body)}
		if s.role != "original" {
			continue
		}
		temp := storage.PinRef{SubjectType: "ra-test", SubjectID: r.id.String() + "-" + strconv.Itoa(i)}
		if _, err := f.svc.UploadOriginal(ctx, bytes.NewReader(body), "image/png", temp); err != nil {
			f.t.Fatal(err)
		}
		hash := files[i].hash
		f.cleanup = append(f.cleanup, func() {
			c := context.Background()
			_, _ = f.pool.Exec(c, `DELETE FROM storage_pins WHERE object_hash = $1`, hash)
			_, _ = f.pool.Exec(c, `DELETE FROM storage_variants WHERE object_hash = $1`, hash)
			_, _ = f.pool.Exec(c, `DELETE FROM storage_objects WHERE hash = $1`, hash)
		})
		defer func() { _ = f.svc.RemovePin(ctx, temp, hash) }()
		if r.hash == "" {
			r.hash = hash
		}
	}
	member := fmt.Sprintf(`{"id":%q,"rights":"http://rightsstatements.org/vocab/InC/1.0/","description":{"title":"Harbour at dusk"},"mature":false}`, r.object)
	if err := pgx.BeginFunc(ctx, f.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `INSERT INTO federation_received_assets
			(id, peer_id, activity_uri, actor_uri, origin_asset_uri, origin_asset_id, version_uri, version_number,
			 file_set_sha256, record, sensitivity, signer_key_id)
			VALUES ($1, $2, $3, $4, $5, gen_random_uuid(), $6, 1, $7, $8::jsonb, $9, 'k')`,
			r.id, p.id, p.url+"/activities/"+uuid.NewString(), p.url+"/users/alice", r.object,
			r.object+"/versions/1", strings.Repeat("0", 64), member, sensitivity); err != nil {
			return err
		}
		for i, s := range specs {
			fileState := "pending"
			if s.role != "original" {
				fileState = "not_transferred"
			}
			if _, err := tx.Exec(ctx, `INSERT INTO federation_received_asset_files
				(received_asset_id, position, role, object_hash, size_bytes, checksums, declared_media_type, declared_original_filename, state)
				VALUES ($1, $2, $3, $4, $5, '[]'::jsonb, 'image/png', $6, $7)`,
				r.id, i, s.role, files[i].hash, files[i].size, fmt.Sprintf("harbour-%d.png", i), fileState); err != nil {
				return err
			}
		}
		if state != "complete" {
			return nil
		}
		for i, s := range specs {
			if s.role != "original" {
				continue
			}
			var w, h *int
			var by *string
			if s.w > 0 {
				gb := assetingest.GeometryBy
				w, h, by = &specs[i].w, &specs[i].h, &gb
			}
			if _, err := tx.Exec(ctx, `INSERT INTO storage_pins (object_hash, pin_subject_type, pin_subject_id)
				VALUES ($2, 'federation_received_asset', $1::text)`, r.id, files[i].hash); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `UPDATE storage_objects SET gc_eligible_at = NULL WHERE hash = $1`, files[i].hash); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `UPDATE federation_received_asset_files SET state = 'verified', verified_at = now(),
				    detected_media_type = 'image/png', detected_by = 'net/http.DetectContentType',
				    pixel_width = $3, pixel_height = $4, geometry_by = $5
				  WHERE received_asset_id = $1 AND position = $2`, r.id, i, w, h, by); err != nil {
				return err
			}
		}
		_, err := tx.Exec(ctx, `UPDATE federation_received_assets SET state = 'complete', completed_at = now(),
			authorizing_grant_id = gen_random_uuid() WHERE id = $1`, r.id)
		return err
	}); err != nil {
		f.t.Fatalf("multi %s record: %v", state, err)
	}
	return r
}

// manifestOf calls the handler for caller and record id.
func manifestOf(t *testing.T, h *receivedassets.Handler, caller int64, id uuid.UUID) openapi.GetReceivedAssetManifestResponseObject {
	t.Helper()
	got, err := h.GetReceivedAssetManifest(as(caller), openapi.GetReceivedAssetManifestRequestObject{Id: id})
	if err != nil {
		t.Fatalf("manifest of %s for %d: %v", id, caller, err)
	}
	return got
}

// canvases is "position:WxH" for each canvas of a 200, in order, after
// checking the manifest's own shape, ids and no-store; "404" or "410"
// for a refusal.
func canvases(t *testing.T, h *receivedassets.Handler, caller int64, r record) string {
	t.Helper()
	switch got := manifestOf(t, h, caller, r.id).(type) {
	case openapi.GetReceivedAssetManifest200JSONResponse:
		noStore(t, "manifest", got.Headers.CacheControl)
		m := got.Body
		recordURL := localBase + "/api/v1/federation/received-assets/" + r.id.String()
		if m.Context != "http://iiif.io/api/presentation/3/context.json" || m.Id != recordURL+"/manifest" ||
			m.Type != openapi.Manifest || len(m.Label["en"]) != 1 || m.Label["en"][0] == "" || len(m.Items) == 0 {
			t.Fatalf("manifest %+v", m)
		}
		var out []string
		for _, c := range m.Items {
			pos, ok := strings.CutPrefix(c.Id, recordURL+"/canvas/")
			n, err := strconv.Atoi(pos)
			if !ok || err != nil || strings.ContainsAny(c.Id, "#?") || c.Type != openapi.Canvas ||
				len(c.Label["en"]) != 1 || c.Label["en"][0] != "Original "+strconv.Itoa(n+1) {
				t.Fatalf("canvas %+v", c)
			}
			out = append(out, fmt.Sprintf("%d:%dx%d", n, c.Width, c.Height))
		}
		return strings.Join(out, ",")
	case openapi.GetReceivedAssetManifest404JSONResponse:
		return "404"
	case openapi.GetReceivedAssetManifest410JSONResponse:
		return "410"
	default:
		t.Fatalf("manifest answer %T", got)
		return ""
	}
}

// One canvas per measured verified original, in file-position order, each
// id keeping its file's position, so the omitted files (an unmeasured
// original and the claims of other roles) renumber nothing. The body
// carries identity and bounds only: none of the sender's claims, hashes
// or byte links.
func TestManifest_CanvasesOfTheMeasuredOriginalsInPositionOrder(t *testing.T) {
	f := newFx(t)
	h := f.manifestHandler(localBase + "/")
	r := f.multi(f.peerA, "public", "complete",
		fileSpec{"original", 640, 480},
		fileSpec{"preservation", 0, 0},
		fileSpec{"original", 0, 0},
		fileSpec{"original", 90, 160},
		fileSpec{"access", 0, 0})
	f.grant(r, false, "", "")
	if got := canvases(t, h, f.u1, r); got != "0:640x480,3:90x160" {
		t.Fatalf("canvases %q", got)
	}
	if got := canvases(t, h, f.u2, r); got != "0:640x480,3:90x160" {
		t.Fatalf("peer-wide grant, another user: canvases %q", got)
	}
	// The same answer again: identities are stable across reads.
	if a, b := canvases(t, h, f.u1, r), canvases(t, h, f.u1, r); a != b {
		t.Fatalf("two reads differ: %q, %q", a, b)
	}

	body, err := json.Marshal(manifestOf(t, h, f.u1, r.id).(openapi.GetReceivedAssetManifest200JSONResponse).Body)
	if err != nil {
		t.Fatal(err)
	}
	var shape map[string]any
	if err := json.Unmarshal(body, &shape); err != nil {
		t.Fatal(err)
	}
	if len(shape) != 5 || shape["@context"] == nil || shape["items"] == nil {
		t.Fatalf("manifest keys %s", body)
	}
	for _, c := range shape["items"].([]any) {
		if keys := c.(map[string]any); len(keys) != 5 || keys["items"] != nil || keys["service"] != nil {
			t.Fatalf("canvas keys %v", keys)
		}
	}
	var hashes []string
	if err := f.pool.QueryRow(context.Background(), `SELECT array_agg(object_hash) FROM federation_received_asset_files WHERE received_asset_id = $1`, r.id).Scan(&hashes); err != nil {
		t.Fatal(err)
	}
	for _, leak := range append(hashes, "harbour", "Harbour", f.peerA.url, r.object, "/original", "cas://", "rightsstatements", "painting", "image/png") {
		if bytes.Contains(body, []byte(leak)) {
			t.Fatalf("manifest carries %q: %s", leak, body)
		}
	}

	// A record whose only original was not measured has no canvas: 404,
	// while its detail is served.
	unmeasured := f.complete(f.peerA, "public")
	f.grant(unmeasured, true, "", "")
	if got := canvases(t, h, f.u1, unmeasured); got != "404" {
		t.Fatalf("no measured original: %q, want 404", got)
	}
	if _, ok := mustGet(t, f, f.u1, unmeasured.id).(openapi.GetReceivedAsset200JSONResponse); !ok {
		t.Fatal("the unmeasured record's detail is not served")
	}
}

// Only the committed current version has a manifest: a pending record
// none, a superseded one the same 404 as its detail, and its successor
// its own canvases under its own record id.
func TestManifest_PendingSupersededAndTheSuccessor(t *testing.T) {
	f := newFx(t)
	h := f.manifestHandler(localBase)
	pending := f.multi(f.peerA, "public", "pending", fileSpec{"original", 0, 0})
	f.grant(pending, true, "", "")
	if got := canvases(t, h, f.u1, pending); got != "404" {
		t.Fatalf("pending: %q, want 404", got)
	}

	v1 := f.complete(f.peerA, "public", 300, 200)
	f.grant(v1, true, "", "")
	if got := canvases(t, h, f.u1, v1); got != "0:300x200" {
		t.Fatalf("version 1: %q", got)
	}
	v2 := f.supersede(v1, "public", 120, 80)
	if got := canvases(t, h, f.u1, v1); got != "404" {
		t.Fatalf("version 1 after it was replaced: %q, want 404", got)
	}
	if _, ok := mustGet(t, f, f.u1, v1.id).(openapi.GetReceivedAsset404JSONResponse); !ok {
		t.Fatal("version 1's detail after it was replaced is not 404")
	}
	if got := canvases(t, h, f.u1, v2); got != "0:120x80" {
		t.Fatalf("version 2: %q", got)
	}
	// A successor that was not measured has no manifest, and its
	// predecessor's canvases are not shown in its place.
	w1 := f.complete(f.peerA, "public", 300, 200)
	f.grant(w1, true, "", "")
	w2 := f.supersede(w1, "public")
	if got := canvases(t, h, f.u1, w2); got != "404" {
		t.Fatalf("an unmeasured successor: %q, want 404", got)
	}
	if got := canvases(t, h, f.u1, w1); got != "404" {
		t.Fatalf("its predecessor after it was replaced: %q, want 404", got)
	}
	if _, ok := mustGet(t, f, f.u1, w2.id).(openapi.GetReceivedAsset200JSONResponse); !ok {
		t.Fatal("the unmeasured successor's detail is not served")
	}
}

// The viewing rule decides, in the read itself: anonymous, a targeted
// grant to another user, another peer's grant, the team tier, a disabled
// peer, an expiry and a revoke all answer 404, and a regrant or an
// unexpired grant serves it again on the next request.
func TestManifest_TheReadRuleDecidesEveryRequest(t *testing.T) {
	f := newFx(t)
	ctx := context.Background()
	h := f.manifestHandler(localBase)
	r := f.complete(f.peerA, "public", 64, 48)
	g1 := f.grant(r, false, "", "")
	if got := canvases(t, h, f.u1, r); got != "0:64x48" {
		t.Fatalf("view grant: %q", got)
	}
	if got := canvases(t, h, 0, r); got != "404" {
		t.Fatalf("anonymous: %q", got)
	}

	targeted := f.complete(f.peerA, "public", 64, 48)
	f.grant(targeted, false, localBase+"/users/"+f.u1Name, "")
	if a, b := canvases(t, h, f.u1, targeted), canvases(t, h, f.u2, targeted); a != "0:64x48" || b != "404" {
		t.Fatalf("targeted grant: recipient %q, another user %q", a, b)
	}
	unrelated := f.complete(f.peerA, "public", 64, 48)
	f.grantFrom(f.peerX, unrelated)
	if got := canvases(t, h, f.u1, unrelated); got != "404" {
		t.Fatalf("another peer's grant: %q", got)
	}
	team := f.complete(f.peerA, "team", 64, 48)
	f.grant(team, true, "", "")
	if got := canvases(t, h, f.u1, team); got != "404" {
		t.Fatalf("team tier: %q", got)
	}

	if _, err := f.pool.Exec(ctx, `UPDATE federation_peers SET enabled = FALSE WHERE id = $1`, f.peerA.id); err != nil {
		t.Fatal(err)
	}
	if got := canvases(t, h, f.u1, r); got != "404" {
		t.Fatalf("peer disabled: %q", got)
	}
	if _, err := f.pool.Exec(ctx, `UPDATE federation_peers SET enabled = TRUE WHERE id = $1`, f.peerA.id); err != nil {
		t.Fatal(err)
	}
	if _, err := f.pool.Exec(ctx, `UPDATE federation_inbound_grants SET expires_at = now() - interval '1 minute'
		WHERE peer_id = $1 AND object_uri = $2 AND state = 'live'`, f.peerA.id, r.object); err != nil {
		t.Fatal(err)
	}
	if got := canvases(t, h, f.u1, r); got != "404" {
		t.Fatalf("expired: %q", got)
	}
	if _, err := f.pool.Exec(ctx, `UPDATE federation_inbound_grants SET expires_at = NULL
		WHERE peer_id = $1 AND object_uri = $2 AND state = 'live'`, f.peerA.id, r.object); err != nil {
		t.Fatal(err)
	}
	if got := canvases(t, h, f.u1, r); got != "0:64x48" {
		t.Fatalf("unexpired again: %q", got)
	}
	f.revoke(r, g1)
	if got := canvases(t, h, f.u1, r); got != "404" {
		t.Fatalf("revoked: %q", got)
	}
	f.grant(r, false, "", "")
	if got := canvases(t, h, f.u1, r); got != "0:64x48" {
		t.Fatalf("regranted: %q", got)
	}
}

// A withdrawn record answers the detail's notice to a caller who could
// view it, and 404 to anyone else.
func TestManifest_WithdrawalAnswersTheDetailsNotice(t *testing.T) {
	f := newFx(t)
	h := f.manifestHandler(localBase)
	reason := "withdrawn by the artist"
	r := f.complete(f.peerA, "public", 64, 48)
	f.grant(r, false, localBase+"/users/"+f.u1Name, "")
	f.withdraw(r, &reason)
	got, ok := manifestOf(t, h, f.u1, r.id).(openapi.GetReceivedAssetManifest410JSONResponse)
	if !ok {
		t.Fatalf("recipient after withdrawal: %T, want 410", manifestOf(t, h, f.u1, r.id))
	}
	detail, ok := mustGet(t, f, f.u1, r.id).(openapi.GetReceivedAsset410JSONResponse)
	if !ok {
		t.Fatal("the detail does not answer the notice")
	}
	a, _ := json.Marshal(got)
	b, _ := json.Marshal(detail)
	if !bytes.Equal(a, b) {
		t.Fatalf("manifest notice %s, detail notice %s", a, b)
	}
	for _, caller := range []int64{f.u2, 0} {
		if got := canvases(t, h, caller, r); got != "404" {
			t.Fatalf("caller %d after withdrawal: %q, want 404", caller, got)
		}
	}
	if got := canvases(t, h, f.u1, record{id: uuid.New()}); got != "404" {
		t.Fatalf("no such record: %q", got)
	}
}

// Ids are built only on the configured site base URL, serialized from its
// parsed form: with none, or one that is not a plain absolute http(s) URL
// with a host name, the manifest is not served (an error, so 500), after
// the rule has refused who may not see it. An accepted base is written as
// net/url serializes it: the authority escaped (an IPv6 zone as %25, a
// non-ASCII host name percent-encoded), the path keeping its valid escapes
// and escaping what needs it, and a trailing slash dropped, in both the
// manifest's and the canvas's complete ids.
func TestManifest_IdsAreNeverGuessed(t *testing.T) {
	f := newFx(t)
	r := f.complete(f.peerA, "public", 64, 48)
	f.grant(r, false, "", "")
	for _, base := range []string{"", "receiver.example", "ftp://receiver.example", "https://", "https://user:pw@receiver.example",
		"https://receiver.example/?q=1", "https://receiver.example/?", "https://receiver.example/#top", "https://receiver.example/#",
		"https://receiver.example#", "https://:8443/", "http://:80", "mailto:ops@receiver.example", "//receiver.example"} {
		h := f.manifestHandler(base)
		if _, err := h.GetReceivedAssetManifest(as(f.u1), openapi.GetReceivedAssetManifestRequestObject{Id: r.id}); err == nil {
			t.Fatalf("site base %q: served", base)
		}
		if got := canvases(t, h, 0, r); got != "404" { // a refused caller is refused first
			t.Fatalf("site base %q, anonymous: %q", base, got)
		}
	}
	h := &receivedassets.Handler{Pool: f.pool, Storage: f.svc}
	if _, err := h.GetReceivedAssetManifest(as(f.u1), openapi.GetReceivedAssetManifestRequestObject{Id: r.id}); err == nil {
		t.Fatal("no site base configured: served")
	}
	rest := "/api/v1/federation/received-assets/" + r.id.String()
	for base, want := range map[string]string{
		"https://receiver.example":               "https://receiver.example",
		"https://receiver.example/":              "https://receiver.example",
		"http://receiver.example/aa/":            "http://receiver.example/aa",
		"https://receiver.example:8443/aa/bb":    "https://receiver.example:8443/aa/bb",
		"https://receiver.example/a%20b/":        "https://receiver.example/a%20b",
		"https://receiver.example/a b/":          "https://receiver.example/a%20b",
		"https://receiver.example/caf%C3%A9":     "https://receiver.example/caf%C3%A9",
		"https://receiver.example/x%2Fy/":        "https://receiver.example/x%2Fy",
		"https://receiver.example/art<gallery>/": "https://receiver.example/art%3Cgallery%3E",
		" https://receiver.example/aa/ ":         "https://receiver.example/aa",
		"https://[2001:db8::1]:8443/aa/":         "https://[2001:db8::1]:8443/aa",
		"https://[fe80::1%25en0]:8443/aa/":       "https://[fe80::1%25en0]:8443/aa",
		"https://bücher.example/aa/":             "https://b%C3%BCcher.example/aa",
		"https://b%C3%BCcher.example/aa/":        "https://b%C3%BCcher.example/aa",
		"https://Receiver.Example:8443/":         "https://Receiver.Example:8443",
	} {
		got := manifestOf(t, f.manifestHandler(base), f.u1, r.id).(openapi.GetReceivedAssetManifest200JSONResponse).Body
		if got.Id != want+rest+"/manifest" || len(got.Items) != 1 || got.Items[0].Id != want+rest+"/canvas/0" {
			t.Errorf("site base %q: manifest %q, canvas %v; want the base %q", base, got.Id, got.Items, want)
		}
	}
}

// manifestRoute is the generated strict router with only the manifest
// implemented, behind the received routes' NoStore and an identity taken
// from a test header, as /api/v1 mounts them.
type manifestRoute struct {
	*strictservershim.PanicShim
	h *receivedassets.Handler
}

func (m manifestRoute) GetReceivedAssetManifest(ctx context.Context, req openapi.GetReceivedAssetManifestRequestObject) (openapi.GetReceivedAssetManifestResponseObject, error) {
	return m.h.GetReceivedAssetManifest(ctx, req)
}

func routed(h *receivedassets.Handler) http.Handler {
	r := chi.NewRouter()
	r.Route("/api/v1", func(r chi.Router) {
		r.Use(func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				if ref, err := strconv.ParseInt(req.Header.Get("X-Test-User"), 10, 64); err == nil && ref > 0 {
					req = req.WithContext(auth.WithIdentity(req.Context(), &auth.Identity{UserRef: ref, AuthMethod: "session"}))
				}
				next.ServeHTTP(w, req)
			})
		})
		r.Use(receivedassets.NoStore)
		openapi.HandlerFromMux(openapi.NewStrictHandler(manifestRoute{h: h}, nil), r)
	})
	return r
}

// Through the generated route: the 200's wire body, and no-store on every
// answer, the binder's 400 for a malformed id and the 500 of a missing
// site base included.
func TestManifest_EveryAnswerOfTheRouteIsNoStore(t *testing.T) {
	f := newFx(t)
	r := f.complete(f.peerA, "public", 64, 48)
	f.grant(r, false, "", "")
	srv := routed(f.manifestHandler(localBase))
	get := func(h http.Handler, path string, caller int64) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		if caller > 0 {
			req.Header.Set("X-Test-User", strconv.FormatInt(caller, 10))
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
			t.Fatalf("GET %s (caller %d): %d with Cache-Control %q", path, caller, rec.Code, cc)
		}
		return rec
	}
	path := "/api/v1/federation/received-assets/" + r.id.String() + "/manifest"
	rec := get(srv, path, f.u1)
	var m map[string]any
	if rec.Code != http.StatusOK || !strings.HasPrefix(rec.Header().Get("Content-Type"), "application/json") || json.Unmarshal(rec.Body.Bytes(), &m) != nil ||
		m["@context"] != "http://iiif.io/api/presentation/3/context.json" || m["type"] != "Manifest" || m["id"] != localBase+path {
		t.Fatalf("200: %d %s %s", rec.Code, rec.Header().Get("Content-Type"), rec.Body.String())
	}
	items, _ := m["items"].([]any)
	if len(items) != 1 {
		t.Fatalf("items %v", m["items"])
	}
	c := items[0].(map[string]any)
	if c["id"] != localBase+"/api/v1/federation/received-assets/"+r.id.String()+"/canvas/0" || c["type"] != "Canvas" || c["width"] != 64.0 || c["height"] != 48.0 {
		t.Fatalf("canvas %v", c)
	}
	if rec := get(srv, path, 0); rec.Code != http.StatusNotFound {
		t.Fatalf("anonymous: %d", rec.Code)
	}
	if rec := get(srv, "/api/v1/federation/received-assets/not-a-uuid/manifest", f.u1); rec.Code != http.StatusBadRequest {
		t.Fatalf("malformed id: %d", rec.Code)
	}
	if rec := get(routed(f.manifestHandler("")), path, f.u1); rec.Code != http.StatusInternalServerError {
		t.Fatalf("no site base: %d", rec.Code)
	}
	reason := "withdrawn"
	f.withdraw(r, &reason)
	if rec := get(srv, path, f.u1); rec.Code != http.StatusGone {
		t.Fatalf("withdrawn: %d", rec.Code)
	}
}
