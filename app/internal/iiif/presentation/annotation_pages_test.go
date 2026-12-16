// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// #1578: the federated annotations of a local canvas on the authenticated
// asset manifest, through the real Presentation handler and PostgreSQL.
// Every annotation is created through the real receiver
// (annotations.Service), with a peer, an annotate share and a measured
// canvas, as the inbox applies them.

package presentation_test

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/auth"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/annotations"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/shares"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/iiif/presentation"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/visibility"
)

const annBase = "https://art.example.test"

type annFx struct {
	t             *testing.T
	pool          *pgxpool.Pool
	owner, reader int64
	peer          uuid.UUID
	peerAt        string
	svc           annotations.Service
}

func newAnnFx(t *testing.T) *annFx {
	t.Helper()
	pool := dimsPool(t)
	ctx := context.Background()
	f := &annFx{t: t, pool: pool, peerAt: "https://peer-" + uuid.NewString()[:8] + ".example"}
	for _, ref := range []*int64{&f.owner, &f.reader} {
		if err := pool.QueryRow(ctx, `INSERT INTO "user" (username, fullname, approved) VALUES ($1, 'U', 1) RETURNING ref`,
			"pa-"+uuid.NewString()[:8]).Scan(ref); err != nil {
			t.Fatal(err)
		}
	}
	if err := pool.QueryRow(ctx, `INSERT INTO federation_peers (instance_url, display_name, instance_public_key, enabled, status,
		    handshake_by_user_ref, capabilities) VALUES ($1, 'peer', 'k', TRUE, 'connected', $2, '["archival-1"]'::jsonb) RETURNING id`,
		f.peerAt, f.owner).Scan(&f.peer); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		c := context.Background()
		_, _ = pool.Exec(c, `DELETE FROM federation_peers WHERE id = $1`, f.peer)
		_, _ = pool.Exec(c, `DELETE FROM activities WHERE actor_user_ref = $1`, f.owner)
	})
	f.svc = annotations.Service{Pool: pool, Shares: shares.NewRegistry(pool, slog.New(slog.NewTextHandler(io.Discard, nil)), nil),
		Origin: func(context.Context) string { return annBase }}
	return f
}

func (f *annFx) exec(sql string, args ...any) {
	f.t.Helper()
	if _, err := f.pool.Exec(context.Background(), sql, args...); err != nil {
		f.t.Fatal(err)
	}
}

// stored plants an object and its verified original variant, as an upload
// leaves them (sealing a version needs verified bytes, #1596).
func (f *annFx) stored(hash string) {
	f.t.Helper()
	f.exec(`INSERT INTO storage_objects (hash, size_bytes, content_type, backend) VALUES ($1, 1024, 'image/png', 'fs')`, hash)
	f.exec(`INSERT INTO storage_variants (object_hash, variant_key, size_bytes, content_type, content_sha256, content_size_bytes,
		    digest_source, fixity_status) VALUES ($1, 'original', 1024, 'image/png', $1, 1024, 'write', 'verified')`, hash)
	f.t.Cleanup(func() {
		c := context.Background()
		_, _ = f.pool.Exec(c, `DELETE FROM storage_pins WHERE object_hash = $1`, hash)
		_, _ = f.pool.Exec(c, `DELETE FROM storage_variants WHERE object_hash = $1`, hash)
		_, _ = f.pool.Exec(c, `DELETE FROM storage_objects WHERE hash = $1`, hash)
	})
}

func randomHash() string {
	b := make([]byte, 32)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// asset is a live, public, ready, measured (800x600) local asset of the
// owner, shared to the peer at annotate.
func (f *annFx) asset() uuid.UUID {
	f.t.Helper()
	id := uuid.New()
	hash := randomHash()
	f.stored(hash)
	f.exec(`INSERT INTO assets (id, title, owner_user_ref, asset_type, status, sensitivity, processing_status, file_hash, file_extension)
		VALUES ($1, 'Harbour', $2, (SELECT MIN(ref) FROM asset_types), 'active', 'public', 'ready', $3, 'png')`, id, f.owner, hash)
	f.t.Cleanup(func() {
		c := context.Background()
		_, _ = f.pool.Exec(c, `DELETE FROM asset_field_value WHERE asset_id = $1`, id)
		_, _ = f.pool.Exec(c, `DELETE FROM assets WHERE id = $1`, id)
	})
	for code, v := range map[string]int{"pixel_width": 800, "pixel_height": 600} {
		f.exec(`INSERT INTO asset_field_value (asset_id, field_id, value_num, set_by)
			SELECT $1, id, $2, 'computed' FROM field_definition WHERE code = $3`, id, v, code)
	}
	// The authoritative version is sealed before it is shared (#1578).
	f.exec(`SELECT asset_version_seal(current_version_id, '[]'::jsonb) FROM assets WHERE id = $1`, id)
	var act uuid.UUID
	if err := f.pool.QueryRow(context.Background(), `INSERT INTO activities (activity_uri, activity_type, actor_uri, actor_user_ref, payload)
		VALUES ($1, 'aa:Share', $2, $3, '{}'::jsonb) RETURNING id`, annBase+"/activities/"+uuid.NewString(), annBase+"/users/owner", f.owner).Scan(&act); err != nil {
		f.t.Fatal(err)
	}
	f.exec(`INSERT INTO federation_shares (grantor_user_ref, object_kind, object_id, peer_id, scope, granted_activity_id)
		VALUES ($1, 'asset', $2, $3, 'annotate', $4)`, f.owner, id, f.peer, act)
	return id
}

// media is the aa:annotationMedia (#1578) of id's current version: the
// exact version reference and its original, from the sealed fixture.
func (f *annFx) media(id uuid.UUID) json.RawMessage {
	f.t.Helper()
	var number int64
	var hash string
	if err := f.pool.QueryRow(context.Background(), `SELECT v.number, v.original_hash FROM assets a JOIN asset_versions v ON v.id = a.current_version_id
		WHERE a.id = $1`, id).Scan(&number, &hash); err != nil {
		f.t.Fatal(err)
	}
	raw, _ := json.Marshal(map[string]string{"version": annBase + "/assets/" + id.String() + "/versions/" + strconv.FormatInt(number, 10),
		"contentUri": "cas://" + hash})
	return raw
}

// annotate applies one annotation through the real receiver.
func (f *annFx) annotate(id uuid.UUID, selector, text string) {
	f.t.Helper()
	target := map[string]any{"source": presentation.AssetCanvasURI(annBase, id)}
	if selector != "" {
		target["selector"] = map[string]any{"type": "FragmentSelector", "conformsTo": "http://www.w3.org/TR/media-frags/", "value": selector}
	}
	raw, _ := json.Marshal(map[string]any{"type": "Annotation", "motivation": "commenting",
		"body": map[string]any{"type": "TextualBody", "value": text, "format": "text/plain", "language": "en"}, "target": target})
	env := &federation.Envelope{Context: federation.ContextV1, Type: federation.ActivityAAAnnotation, ID: f.peerAt + "/activities/" + uuid.NewString(),
		Actor: f.peerAt + "/users/grantee", Object: annBase + "/assets/" + id.String(), Published: time.Now().UTC(),
		Extra: map[string]json.RawMessage{federation.MemberArchivalAnnotation: raw, federation.MemberArchivalAnnotationMedia: f.media(id)}}
	if _, err := f.svc.Apply(context.Background(), f.peer, env); err != nil {
		f.t.Fatalf("apply: %v", err)
	}
}

// router is the real handler, with the configured origin, as user ref (nil
// for anonymous).
func (f *annFx) router(ref *int64, canonical bool) chi.Router {
	h := &presentation.Handler{
		Loader: presentation.NewLoader(f.pool),
		Builder: presentation.NewBuilder(presentation.BuilderConfig{SiteBaseURL: annBase,
			Provider: presentation.Provider{Label: presentation.EN("Test"), Type: "Agent"}}),
		Logger: slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError})),
	}
	if canonical {
		h.CanonicalBase = func(context.Context) string { return annBase }
	}
	r := chi.NewRouter()
	if ref != nil {
		id := &auth.Identity{UserRef: *ref, AuthMethod: "session"}
		r.Use(func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				next.ServeHTTP(w, req.WithContext(auth.WithIdentity(req.Context(), id)))
			})
		})
	}
	h.Mount(r)
	return r
}

func get(r chi.Router, path string) *httptest.ResponseRecorder {
	rr := httptest.NewRecorder()
	r.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, annBase+path, nil))
	return rr
}

type pageJSON struct {
	ID    string `json:"id"`
	Type  string `json:"type"`
	Items []struct {
		ID         string          `json:"id"`
		Type       string          `json:"type"`
		Motivation string          `json:"motivation"`
		Body       map[string]any  `json:"body"`
		Target     json.RawMessage `json:"target"`
	} `json:"items"`
	Next *struct {
		ID string `json:"id"`
	} `json:"next"`
}

type manifestJSON struct {
	Items []struct {
		ID          string            `json:"id"`
		Items       []json.RawMessage `json:"items"`
		Annotations []pageJSON        `json:"annotations"`
	} `json:"items"`
}

func manifestOf(t *testing.T, rr *httptest.ResponseRecorder) manifestJSON {
	t.Helper()
	var m manifestJSON
	if rr.Code != http.StatusOK || json.Unmarshal(rr.Body.Bytes(), &m) != nil || len(m.Items) != 1 {
		t.Fatalf("manifest: %d %s", rr.Code, rr.Body.String())
	}
	return m
}

func path(id uuid.UUID) string { return "/iiif/3/asset/" + id.String() + "/manifest.json" }

func TestAnnotationPages_OnTheAuthenticatedManifest(t *testing.T) {
	f := newAnnFx(t)
	id := f.asset()
	f.annotate(id, "", "the horizon is tilted")
	f.annotate(id, "xywh=700,500,100,100", "a gull")
	rr := get(f.router(&f.owner, true), path(id))
	if cc := rr.Header().Get("Cache-Control"); cc != "private, no-store" {
		t.Fatalf("Cache-Control %q", cc)
	}
	m := manifestOf(t, rr)
	canvas := m.Items[0]
	if canvas.ID != presentation.AssetCanvasURI(annBase, id) || len(canvas.Items) != 1 || len(canvas.Annotations) != 1 {
		t.Fatalf("canvas %s: %d painting pages, %d annotation pages", canvas.ID, len(canvas.Items), len(canvas.Annotations))
	}
	page := canvas.Annotations[0]
	if page.Type != "AnnotationPage" || page.ID != presentation.AnnotationPageURL(annBase, id, uuid.Nil) || len(page.Items) != 2 || page.Next != nil {
		t.Fatalf("page %+v", page)
	}
	whole, region := page.Items[0], page.Items[1]
	var target string
	if json.Unmarshal(whole.Target, &target) != nil || target != canvas.ID || whole.Motivation != "commenting" || whole.Type != "Annotation" ||
		whole.Body["type"] != "TextualBody" || whole.Body["format"] != "text/plain" || whole.Body["value"] != "the horizon is tilted" ||
		whole.Body["language"] != "en" {
		t.Fatalf("whole canvas item %+v", whole)
	}
	var sr struct {
		Type, Source string
		Selector     struct{ Type, ConformsTo, Value string }
	}
	if json.Unmarshal(region.Target, &sr) != nil || sr.Type != "SpecificResource" || sr.Source != canvas.ID ||
		sr.Selector.Type != "FragmentSelector" || sr.Selector.ConformsTo != "http://www.w3.org/TR/media-frags/" || sr.Selector.Value != "xywh=700,500,100,100" {
		t.Fatalf("region item %+v", region)
	}
	// Nothing about the peer, its actor, the share or the stored row.
	for _, private := range []string{f.peerAt, "grantee", f.peer.String(), "activities", "asset_file_hash", "peer"} {
		if strings.Contains(rr.Body.String(), private) {
			t.Fatalf("the manifest names %q", private)
		}
	}
	// The page route answers the same page, never cached.
	pr := get(f.router(&f.owner, true), strings.TrimPrefix(page.ID, annBase))
	var got pageJSON
	if pr.Code != http.StatusOK || pr.Header().Get("Cache-Control") != "private, no-store" || json.Unmarshal(pr.Body.Bytes(), &got) != nil ||
		len(got.Items) != 2 || got.Items[0].ID != whole.ID {
		t.Fatalf("page route: %d %s", pr.Code, pr.Body.String())
	}
}

func TestAnnotationPages_NotForAnonymousOrDeniedReaders(t *testing.T) {
	f := newAnnFx(t)
	id := f.asset()
	f.annotate(id, "", "only for readers")
	// Anonymous: the public manifest, without annotations; no page.
	anon := get(f.router(nil, true), path(id))
	if m := manifestOf(t, anon); len(m.Items[0].Annotations) != 0 || strings.Contains(anon.Body.String(), "only for readers") {
		t.Fatal("an anonymous manifest carries annotations")
	}
	if pr := get(f.router(nil, true), "/iiif/3/asset/"+id.String()+"/annotations/federated/page.json"); pr.Code != http.StatusNotFound {
		t.Fatalf("anonymous page: %d", pr.Code)
	}
	// A restricted asset: its owner still reads them, another reader
	// gets no manifest and no page.
	f.exec(`UPDATE assets SET sensitivity = 'restricted' WHERE id = $1`, id)
	if m := manifestOf(t, get(f.router(&f.owner, true), path(id))); len(m.Items[0].Annotations) != 1 {
		t.Fatal("the owner lost the annotations of a restricted asset")
	}
	if rr := get(f.router(&f.reader, true), path(id)); rr.Code != http.StatusNotFound || strings.Contains(rr.Body.String(), "only for readers") {
		t.Fatalf("a denied reader: %d", rr.Code)
	}
	if pr := get(f.router(&f.reader, true), "/iiif/3/asset/"+id.String()+"/annotations/federated/page.json"); pr.Code != http.StatusNotFound {
		t.Fatalf("a denied reader's page: %d", pr.Code)
	}
	// A peer disabled now: nothing is shown.
	f.exec(`UPDATE assets SET sensitivity = 'public' WHERE id = $1`, id)
	f.exec(`UPDATE federation_peers SET enabled = FALSE WHERE id = $1`, f.peer)
	if m := manifestOf(t, get(f.router(&f.owner, true), path(id))); len(m.Items[0].Annotations) != 0 {
		t.Fatal("annotations of a disabled peer are shown")
	}
}

// After a normal replacement, the earlier media's annotations stay stored
// and are not painted on the new pixels; the new media's are.
func TestAnnotationPages_OnlyTheCurrentMedia(t *testing.T) {
	f := newAnnFx(t)
	ctx := context.Background()
	id := f.asset()
	f.annotate(id, "xywh=0,0,10,10", "on the old pixels")
	var v1 uuid.UUID
	if err := f.pool.QueryRow(ctx, `SELECT current_version_id FROM assets WHERE id = $1`, id).Scan(&v1); err != nil {
		t.Fatal(err)
	}
	hash2 := randomHash()
	f.stored(hash2)
	v2 := uuid.New()
	tx, err := f.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []struct {
		sql  string
		args []any
	}{
		{`SELECT asset_version_seal($1, '[]'::jsonb) WHERE NOT EXISTS (SELECT 1 FROM asset_versions WHERE id = $1 AND sealed_at IS NOT NULL)`, []any{v1}},
		{`SELECT asset_version_create($1, $2, 2, $3, 'replacement', $4, 'png', NULL, 'unknown', NULL)`, []any{id, v2, v1, hash2}},
		{`UPDATE assets SET current_version_id = $2, file_hash = $3 WHERE id = $1`, []any{id, v2, hash2}},
		{`SELECT asset_version_seal($1, '[]'::jsonb)`, []any{v2}},
	} {
		if _, err := tx.Exec(ctx, q.sql, q.args...); err != nil {
			_ = tx.Rollback(ctx)
			t.Fatalf("replacement: %v", err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	r := f.router(&f.owner, true)
	if m := manifestOf(t, get(r, path(id))); len(m.Items[0].Annotations) != 0 {
		t.Fatal("an annotation of the replaced media is shown")
	}
	var kept int
	if err := f.pool.QueryRow(ctx, `SELECT count(*) FROM federation_asset_annotations WHERE asset_id = $1`, id).Scan(&kept); err != nil || kept != 1 {
		t.Fatalf("the earlier annotation is gone: %d (%v)", kept, err)
	}
	f.annotate(id, "", "on the new pixels")
	m := manifestOf(t, get(r, path(id)))
	if len(m.Items[0].Annotations) != 1 || len(m.Items[0].Annotations[0].Items) != 1 ||
		m.Items[0].Annotations[0].Items[0].Body["value"] != "on the new pixels" {
		t.Fatalf("after the replacement: %+v", m.Items[0].Annotations)
	}
}

// Without annotations the manifest is exactly what it was.
func TestAnnotationPages_AnEmptyManifestKeepsItsShape(t *testing.T) {
	f := newAnnFx(t)
	id := f.asset()
	with := get(f.router(&f.owner, true), path(id))
	without := get(f.router(&f.owner, false), path(id))
	if with.Code != http.StatusOK || with.Body.String() != without.Body.String() || strings.Contains(with.Body.String(), `"annotations"`) {
		t.Fatalf("an empty manifest changed:\n%s\n%s", with.Body.String(), without.Body.String())
	}
}

// itemID is the annotation row id an item's local id ends with.
func itemID(t *testing.T, local string) uuid.UUID {
	t.Helper()
	id, err := uuid.Parse(local[strings.LastIndex(local, "/")+1:])
	if err != nil {
		t.Fatalf("item id %q: %v", local, err)
	}
	return id
}

// pages reads the manifest's first page and follows every next link,
// checking each link is the page after the previous page's last item.
func pages(t *testing.T, r chi.Router, id uuid.UUID) [][]string {
	t.Helper()
	m := manifestOf(t, get(r, path(id)))
	if len(m.Items[0].Annotations) == 0 {
		return nil
	}
	page := m.Items[0].Annotations[0]
	var out [][]string
	for n := 0; ; n++ {
		var values []string
		for _, it := range page.Items {
			values = append(values, it.Body["value"].(string))
		}
		out = append(out, values)
		if page.Next == nil {
			return out
		}
		last := itemID(t, page.Items[len(page.Items)-1].ID)
		if page.Next.ID != presentation.AnnotationPageURL(annBase, id, last) || n > 10 {
			t.Fatalf("next %s, want the page after %s", page.Next.ID, last)
		}
		pr := get(r, strings.TrimPrefix(page.Next.ID, annBase))
		page = pageJSON{}
		if pr.Code != http.StatusOK || pr.Header().Get("Cache-Control") != "private, no-store" || json.Unmarshal(pr.Body.Bytes(), &page) != nil {
			t.Fatalf("next page: %d %s", pr.Code, pr.Body.String())
		}
	}
}

// More than a page: the first page links the next by keyset, which the
// page route serves under the same gates; nothing is silently dropped, and
// a cursor past the end is not_found.
func TestAnnotationPages_Continue(t *testing.T) {
	f := newAnnFx(t)
	id := f.asset()
	for i := 0; i < presentation.AnnotationPageSize+1; i++ {
		f.annotate(id, "", "note")
	}
	r := f.router(&f.owner, true)
	got := pages(t, r, id)
	if len(got) != 2 || len(got[0]) != presentation.AnnotationPageSize || len(got[1]) != 1 {
		t.Fatalf("pages of %v", len(got))
	}
	second := manifestOf(t, get(r, path(id))).Items[0].Annotations[0].Next.ID
	var p2 pageJSON
	_ = json.Unmarshal(get(r, strings.TrimPrefix(second, annBase)).Body.Bytes(), &p2)
	last := itemID(t, p2.Items[0].ID)
	if pr := get(r, strings.TrimPrefix(presentation.AnnotationPageURL(annBase, id, last), annBase)); pr.Code != http.StatusNotFound {
		t.Fatalf("a cursor past the end: %d", pr.Code)
	}
	if pr := get(r, "/iiif/3/asset/"+id.String()+"/annotations/federated/page.json?after=nonsense"); pr.Code != http.StatusNotFound {
		t.Fatalf("a malformed cursor: %d", pr.Code)
	}
}

// replace makes a new sealed version of other bytes current (a normal
// replacement), leaving the measured canvas as it is.
func (f *annFx) replace(id uuid.UUID) {
	f.t.Helper()
	ctx := context.Background()
	var v1 uuid.UUID
	if err := f.pool.QueryRow(ctx, `SELECT current_version_id FROM assets WHERE id = $1`, id).Scan(&v1); err != nil {
		f.t.Fatal(err)
	}
	hash2 := randomHash()
	f.stored(hash2)
	v2 := uuid.New()
	tx, err := f.pool.Begin(ctx)
	if err != nil {
		f.t.Fatal(err)
	}
	for _, q := range []struct {
		sql  string
		args []any
	}{
		{`SELECT asset_version_seal($1, '[]'::jsonb) WHERE NOT EXISTS (SELECT 1 FROM asset_versions WHERE id = $1 AND sealed_at IS NOT NULL)`, []any{v1}},
		{`SELECT asset_version_create($1, $2, (SELECT max(number) + 1 FROM asset_versions WHERE asset_id = $1), $3, 'replacement', $4, 'png', NULL, 'unknown', NULL)`, []any{id, v2, v1, hash2}},
		{`UPDATE assets SET current_version_id = $2, file_hash = $3 WHERE id = $1`, []any{id, v2, hash2}},
		{`SELECT asset_version_seal($1, '[]'::jsonb)`, []any{v2}},
	} {
		if _, err := tx.Exec(ctx, q.sql, q.args...); err != nil {
			_ = tx.Rollback(ctx)
			f.t.Fatalf("replacement: %v", err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		f.t.Fatal(err)
	}
}

// A same-size replacement between the manifest's read of the asset and the
// annotation read attaches nothing: the projection is bound to the media
// the manifest was built from, never another version's annotations.
func TestAnnotationPages_BoundToTheManifestsMedia(t *testing.T) {
	f := newAnnFx(t)
	id := f.asset()
	f.annotate(id, "", "on the first media")
	ctx := auth.WithIdentity(context.Background(), &auth.Identity{UserRef: f.owner, AuthMethod: "session"})
	caller := visibility.NewCaller(&f.owner)
	loader := presentation.NewLoader(f.pool)
	query := func(e presentation.EntityRef) presentation.CanvasAnnotationQuery {
		canvas := presentation.AssetCanvasURI(annBase, id)
		return presentation.CanvasAnnotationQuery{Entity: e, Caller: caller, Mature: visibility.MatureFromContext(ctx),
			CanonicalCanvas: canvas, ManifestCanvas: canvas}
	}
	e, err := loader.LoadAsset(ctx, id, caller)
	if err != nil || e.Width != 800 || e.Height != 600 {
		t.Fatalf("the manifest's read: %v %dx%d", err, e.Width, e.Height)
	}
	// Between the two reads: a replacement with the same canvas size, and
	// an annotation of the new media.
	f.replace(id)
	f.annotate(id, "", "on the new media")
	if rows, _, attach, err := loader.LoadCanvasAnnotations(ctx, query(e)); err != nil || attach || len(rows) != 0 {
		t.Fatalf("the earlier manifest's projection: attach %v, %d rows (%v)", attach, len(rows), err)
	}
	fresh, err := loader.LoadAsset(ctx, id, caller)
	if err != nil {
		t.Fatal(err)
	}
	rows, _, attach, err := loader.LoadCanvasAnnotations(ctx, query(fresh))
	if err != nil || !attach || len(rows) != 1 || rows[0].Body != "on the new media" {
		t.Fatalf("a manifest of the new media: attach %v, %+v (%v)", attach, rows, err)
	}
}

// A canvas size the caller may not read (the computed field's read gate)
// is never used to place a region, even when it equals the placeholder
// size the manifest falls back to; the whole canvas is still shown.
func TestAnnotationPages_RegionsNeedAdmittedDimensions(t *testing.T) {
	f := newAnnFx(t)
	ctx := context.Background()
	id := f.asset()
	f.exec(`UPDATE asset_field_value SET value_num = CASE field_id WHEN (SELECT id FROM field_definition WHERE code = 'pixel_width') THEN 1200 ELSE 900 END
		WHERE asset_id = $1`, id)
	f.annotate(id, "xywh=0,0,10,10", "a region")
	f.annotate(id, "", "the whole canvas")
	var original *string
	if err := f.pool.QueryRow(ctx, `SELECT read_capability FROM field_definition WHERE code = 'pixel_width'`).Scan(&original); err != nil {
		t.Fatal(err)
	}
	f.exec(`UPDATE field_definition SET read_capability = 'test.dimensions.hidden' WHERE code = 'pixel_width'`)
	t.Cleanup(func() {
		_, _ = f.pool.Exec(context.Background(), `UPDATE field_definition SET read_capability = $1 WHERE code = 'pixel_width'`, original)
	})
	r := f.router(&f.owner, true)
	m := manifestOf(t, get(r, path(id)))
	got := pages(t, r, id)
	if len(got) != 1 || len(got[0]) != 1 || got[0][0] != "the whole canvas" || len(m.Items[0].Annotations[0].Items) != 1 {
		t.Fatalf("with the size hidden: %v", got)
	}
	f.exec(`UPDATE field_definition SET read_capability = $1 WHERE code = 'pixel_width'`, original)
	if got := pages(t, r, id); len(got) != 1 || len(got[0]) != 2 {
		t.Fatalf("with the size readable: %v", got)
	}
}

// A page's worth of regions outside the current canvas is filtered before
// the page is bounded: the eligible annotations after them fill the first
// page and continue on the next, and nothing ineligible is counted.
func TestAnnotationPages_IneligibleRegionsAreFilteredBeforeThePage(t *testing.T) {
	f := newAnnFx(t)
	id := f.asset()
	for i := 0; i < presentation.AnnotationPageSize; i++ {
		f.annotate(id, "xywh=700,500,100,100", "outside")
	}
	// The canvas is measured smaller: those regions are now outside it.
	f.exec(`UPDATE asset_field_value SET value_num = CASE field_id WHEN (SELECT id FROM field_definition WHERE code = 'pixel_width') THEN 400 ELSE 300 END
		WHERE asset_id = $1`, id)
	for i := 0; i < presentation.AnnotationPageSize+1; i++ {
		f.annotate(id, "", "eligible")
	}
	got := pages(t, f.router(&f.owner, true), id)
	if len(got) != 2 || len(got[0]) != presentation.AnnotationPageSize || len(got[1]) != 1 {
		t.Fatalf("pages: %d", len(got))
	}
	for _, p := range got {
		for _, v := range p {
			if v != "eligible" {
				t.Fatalf("an ineligible region was shown: %q", v)
			}
		}
	}
}

// A next link emitted for earlier media anchors nothing once the asset's
// media is replaced, even at the same canvas size and with annotations of
// the new media: it is not_found, and the current manifest and its own
// links carry only the current media's annotations.
func TestAnnotationPages_AnEarlierMediasCursorIsNotFound(t *testing.T) {
	f := newAnnFx(t)
	id := f.asset()
	for i := 0; i < presentation.AnnotationPageSize+1; i++ {
		f.annotate(id, "", "earlier media")
	}
	r := f.router(&f.owner, true)
	old := manifestOf(t, get(r, path(id))).Items[0].Annotations[0].Next
	if old == nil {
		t.Fatal("the earlier media's first page has no next link")
	}
	// The earlier link works while its media is current.
	if pr := get(r, strings.TrimPrefix(old.ID, annBase)); pr.Code != http.StatusOK {
		t.Fatalf("the earlier link before the replacement: %d", pr.Code)
	}
	f.replace(id) // the same 800x600 canvas
	for i := 0; i < presentation.AnnotationPageSize+1; i++ {
		f.annotate(id, "", "current media")
	}
	if pr := get(r, strings.TrimPrefix(old.ID, annBase)); pr.Code != http.StatusNotFound || strings.Contains(pr.Body.String(), "media") {
		t.Fatalf("the earlier media's link after the replacement: %d %s", pr.Code, pr.Body.String())
	}
	got := pages(t, r, id)
	if len(got) != 2 || len(got[0]) != presentation.AnnotationPageSize || len(got[1]) != 1 {
		t.Fatalf("the current pages: %d", len(got))
	}
	for _, p := range got {
		for _, v := range p {
			if v != "current media" {
				t.Fatalf("a current page carries %q", v)
			}
		}
	}
}

// annotateAs keeps one annotation by actor with envelope id eid through the
// real receiver and returns its envelope.
func (f *annFx) annotateAs(id uuid.UUID, actor, eid, selector, text string) *federation.Envelope {
	f.t.Helper()
	target := map[string]any{"source": presentation.AssetCanvasURI(annBase, id)}
	if selector != "" {
		target["selector"] = map[string]any{"type": "FragmentSelector", "conformsTo": "http://www.w3.org/TR/media-frags/", "value": selector}
	}
	raw, _ := json.Marshal(map[string]any{"type": "Annotation", "motivation": "commenting",
		"body": map[string]any{"type": "TextualBody", "value": text, "format": "text/plain", "language": "en"}, "target": target})
	env := &federation.Envelope{Context: federation.ContextV1, Type: federation.ActivityAAAnnotation, ID: eid,
		Actor: actor, Object: annBase + "/assets/" + id.String(), Published: time.Now().UTC(),
		Extra: map[string]json.RawMessage{federation.MemberArchivalAnnotation: raw, federation.MemberArchivalAnnotationMedia: f.media(id)}}
	if _, err := f.svc.Apply(context.Background(), f.peer, env); err != nil {
		f.t.Fatalf("apply: %v", err)
	}
	return env
}

// change applies a revision (with the whole new annotation) or a withdrawal
// of create by actor.
func (f *annFx) change(create *federation.Envelope, actor, op string, rev int64, selector, text string) {
	f.t.Helper()
	ch, _ := json.Marshal(map[string]any{"create": create.ID, "revision": rev, "operation": op})
	env := &federation.Envelope{Context: federation.ContextV1, Type: federation.ActivityAAAnnotation, ID: f.peerAt + "/activities/" + uuid.NewString(),
		Actor: actor, Object: create.Object, Published: time.Now().UTC(),
		Extra: map[string]json.RawMessage{federation.MemberArchivalAnnotationMedia: create.Extra[federation.MemberArchivalAnnotationMedia],
			federation.MemberArchivalAnnotationChange: ch}}
	if op == federation.AnnotationChangeRevise {
		target := map[string]any{"source": presentation.AssetCanvasURI(annBase, uuid.MustParse(create.Object[strings.LastIndex(create.Object, "/")+1:]))}
		if selector != "" {
			target["selector"] = map[string]any{"type": "FragmentSelector", "conformsTo": "http://www.w3.org/TR/media-frags/", "value": selector}
		}
		env.Extra[federation.MemberArchivalAnnotation], _ = json.Marshal(map[string]any{"type": "Annotation", "motivation": "describing",
			"body": map[string]any{"type": "TextualBody", "value": text, "format": "text/plain", "language": "fr"}, "target": target})
	}
	if _, err := f.svc.Apply(context.Background(), f.peer, env); err != nil {
		f.t.Fatalf("%s %d: %v", op, rev, err)
	}
}

// #1578: the view shows each annotation by its create's stable local id,
// with its latest accepted revision's content, and leaves it out entirely
// once withdrawn (no earlier body anywhere); a withdrawal that arrived
// before its create suppresses that author's create only, never another
// author's annotation with the same id; anonymous readers still get none.
func TestAnnotationPages_TheLifecycleProjection(t *testing.T) {
	f := newAnnFx(t)
	id := f.asset()
	grantee, other := f.peerAt+"/users/grantee", f.peerAt+"/users/other"
	a := f.annotateAs(id, grantee, f.peerAt+"/activities/a-"+uuid.NewString(), "", "a first")
	b := f.annotateAs(id, other, f.peerAt+"/activities/b-"+uuid.NewString(), "", "b withdrawn later")
	f.annotateAs(id, grantee, f.peerAt+"/activities/c-"+uuid.NewString(), "", "c untouched")
	r := f.router(&f.owner, true)
	before := manifestOf(t, get(r, path(id))).Items[0].Annotations[0]
	if len(before.Items) != 3 {
		t.Fatalf("before: %d items", len(before.Items))
	}
	aID := before.Items[0].ID

	f.change(a, grantee, federation.AnnotationChangeRevise, 2, "xywh=10,10,20,20", "a second")
	f.change(a, grantee, federation.AnnotationChangeRevise, 3, "", "a third")
	f.change(b, other, federation.AnnotationChangeWithdraw, 2, "", "")
	// An early withdrawal by the grantee of a create it sends later: that
	// create is kept and never shown. One by "other" of an id the grantee
	// later uses suppresses nothing of the grantee's.
	dID := f.peerAt + "/activities/d-" + uuid.NewString()
	eID := f.peerAt + "/activities/e-" + uuid.NewString()
	f.change(&federation.Envelope{ID: dID, Object: annBase + "/assets/" + id.String(),
		Extra: map[string]json.RawMessage{federation.MemberArchivalAnnotationMedia: f.media(id)}}, grantee, federation.AnnotationChangeWithdraw, 2, "", "")
	f.change(&federation.Envelope{ID: eID, Object: annBase + "/assets/" + id.String(),
		Extra: map[string]json.RawMessage{federation.MemberArchivalAnnotationMedia: f.media(id)}}, other, federation.AnnotationChangeWithdraw, 2, "", "")
	f.annotateAs(id, grantee, dID, "", "d withdrawn before it arrived")
	f.annotateAs(id, grantee, eID, "", "e is the grantee's own")

	rr := get(r, path(id))
	page := manifestOf(t, rr).Items[0].Annotations[0]
	var values []string
	for _, it := range page.Items {
		values = append(values, it.Body["value"].(string))
	}
	if strings.Join(values, "|") != "a third|c untouched|e is the grantee's own" {
		t.Fatalf("shown %v", values)
	}
	first := page.Items[0]
	var target string
	if first.ID != aID || first.Motivation != "describing" || first.Body["language"] != "fr" || json.Unmarshal(first.Target, &target) != nil ||
		target != presentation.AssetCanvasURI(annBase, id) {
		t.Fatalf("the revised annotation %+v (id %s, was %s)", first, first.ID, aID)
	}
	for _, gone := range []string{"a first", "a second", "b withdrawn later", "d withdrawn before it arrived"} {
		if strings.Contains(rr.Body.String(), gone) {
			t.Fatalf("the manifest still holds %q", gone)
		}
	}
	if got := pages(t, r, id); len(got) != 1 || len(got[0]) != 3 {
		t.Fatalf("pages %v", got)
	}
	if m := manifestOf(t, get(f.router(nil, true), path(id))); len(m.Items[0].Annotations) != 0 {
		t.Fatal("an anonymous reader received annotations")
	}
}
