// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// #1578: annotations.Service against PostgreSQL. Each test builds a local
// asset (with or without measured canvas dimensions), a peer with
// archival-1, a share at a chosen scope and the plaintext envelope the
// inbox would hand over.

package annotations_test

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/annotations"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/shares"
)

const origin = "https://origin.example"

func env(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

type fx struct {
	t      *testing.T
	pool   *pgxpool.Pool
	owner  int64
	peer   uuid.UUID
	peerAt string
	svc    annotations.Service
}

func newFx(t *testing.T) *fx {
	t.Helper()
	pwd := os.Getenv("AA_DB_PASSWORD")
	if pwd == "" {
		t.Skip("AA_DB_PASSWORD not set; integration test skipped")
	}
	pool, err := pgxpool.New(context.Background(), fmt.Sprintf(
		"host=%s port=%s user=%s password=%s dbname=%s sslmode=disable pool_max_conns=12",
		env("AA_DB_HOST", "postgres"), env("AA_DB_PORT", "5432"), env("AA_DB_USER", "artist_alley"),
		pwd, env("AA_DB_NAME", "artist_alley")))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	f := &fx{t: t, pool: pool, peerAt: "https://peer-" + uuid.NewString()[:8] + ".example"}
	ctx := context.Background()
	if err := pool.QueryRow(ctx, `INSERT INTO "user" (username, fullname, approved) VALUES ($1, 'Owner', 1) RETURNING ref`,
		"an-"+uuid.NewString()[:8]).Scan(&f.owner); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO federation_peers (instance_url, display_name, instance_public_key, enabled, status,
		    handshake_by_user_ref, capabilities)
		VALUES ($1, 'peer', 'k', TRUE, 'connected', $2, '["archival-1"]'::jsonb) RETURNING id`, f.peerAt, f.owner).Scan(&f.peer); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		c := context.Background()
		_, _ = pool.Exec(c, `DELETE FROM federation_peers WHERE id = $1`, f.peer)
		_, _ = pool.Exec(c, `DELETE FROM activities WHERE actor_user_ref = $1`, f.owner)
	})
	f.svc = annotations.Service{Pool: pool, Shares: shares.NewRegistry(pool, slog.New(slog.NewTextHandler(io.Discard, nil)), nil),
		Origin: func(context.Context) string { return origin }}
	return f
}

func (f *fx) exec(sql string, args ...any) {
	f.t.Helper()
	if _, err := f.pool.Exec(context.Background(), sql, args...); err != nil {
		f.t.Fatal(err)
	}
}

// asset is a local live asset; measured records its canvas as w x h.
func (f *fx) asset(w, h int, measured bool) uuid.UUID {
	f.t.Helper()
	return f.assetSealed(w, h, measured, true)
}

// assetSealed is asset with its version 1 sealed (the authoritative,
// shareable state) or left unfinished.
func (f *fx) assetSealed(w, h int, measured, sealed bool) uuid.UUID {
	f.t.Helper()
	b := make([]byte, 32)
	_, _ = rand.Read(b)
	hash := hex.EncodeToString(b)
	f.exec(`INSERT INTO storage_objects (hash, size_bytes, content_type, backend) VALUES ($1, 3, 'image/png', 'fs')`, hash)
	f.exec(`INSERT INTO storage_variants (object_hash, variant_key, size_bytes, content_type, content_sha256, content_size_bytes,
		    digest_source, fixity_status) VALUES ($1, 'original', 3, 'image/png', $1, 3, 'write', 'verified')`, hash)
	id := uuid.New()
	f.exec(`INSERT INTO assets (id, title, asset_type, owner_user_ref, file_hash, file_size_bytes, sensitivity)
		VALUES ($1, 'Harbour', 1, $2, $3, 3, 'public')`, id, f.owner, hash)
	f.t.Cleanup(func() {
		c := context.Background()
		_, _ = f.pool.Exec(c, `DELETE FROM assets WHERE id = $1`, id)
		_, _ = f.pool.Exec(c, `DELETE FROM storage_variants WHERE object_hash = $1`, hash)
		_, _ = f.pool.Exec(c, `DELETE FROM storage_objects WHERE hash = $1`, hash)
	})
	if measured {
		for code, v := range map[string]int{"pixel_width": w, "pixel_height": h} {
			f.exec(`INSERT INTO asset_field_value (asset_id, field_id, value_num, set_by)
				VALUES ($1, (SELECT id FROM field_definition WHERE code = $2 LIMIT 1), $3, 'computed')`, id, code, v)
		}
	}
	if sealed {
		f.exec(`SELECT asset_version_seal(current_version_id, '[]'::jsonb) FROM assets WHERE id = $1`, id)
	}
	return id
}

// media is the aa:annotationMedia of asset's current version (#1578), or
// of version 1 and some bytes when it has none.
func (f *fx) media(asset uuid.UUID) map[string]any {
	f.t.Helper()
	number, hash := int64(1), strings.Repeat("ab", 32)
	_ = f.pool.QueryRow(context.Background(), `SELECT v.number, v.original_hash FROM assets a JOIN asset_versions v ON v.id = a.current_version_id
		WHERE a.id = $1`, asset).Scan(&number, &hash)
	return map[string]any{"version": origin + "/assets/" + asset.String() + "/versions/" + strconv.FormatInt(number, 10), "contentUri": "cas://" + hash}
}

// setMedia replaces e's aa:annotationMedia.
func setMedia(e *federation.Envelope, m map[string]any) {
	e.Extra[federation.MemberArchivalAnnotationMedia], _ = json.Marshal(m)
}

// share grants asset to the fixture's peer at scope, to target (or the
// peer as a whole when ""), with expires (or none).
func (f *fx) share(asset uuid.UUID, scope, target string, expires *time.Time) uuid.UUID {
	f.t.Helper()
	ctx := context.Background()
	var act, id uuid.UUID
	if err := f.pool.QueryRow(ctx, `INSERT INTO activities (activity_uri, activity_type, actor_uri, actor_user_ref, payload)
		VALUES ($1, 'aa:Share', $2, $3, '{}'::jsonb) RETURNING id`, origin+"/activities/"+uuid.NewString(), origin+"/users/owner", f.owner).Scan(&act); err != nil {
		f.t.Fatal(err)
	}
	var t *string
	if target != "" {
		t = &target
	}
	if err := f.pool.QueryRow(ctx, `INSERT INTO federation_shares (grantor_user_ref, object_kind, object_id, peer_id, scope, target_user_url,
		    expires_at, granted_activity_id) VALUES ($1, 'asset', $2, $3, $4, $5, $6, $7) RETURNING id`,
		f.owner, asset, f.peer, scope, t, expires, act).Scan(&id); err != nil {
		f.t.Fatal(err)
	}
	return id
}

func (f *fx) actor() string { return f.peerAt + "/users/grantee" }

func canvas(asset uuid.UUID) string {
	return origin + "/iiif/3/asset/" + asset.String() + "/manifest.json/canvas/1"
}

func member(source, selector, text string) map[string]any {
	target := map[string]any{"source": source}
	if selector != "" {
		target["selector"] = map[string]any{"type": "FragmentSelector", "conformsTo": "http://www.w3.org/TR/media-frags/", "value": selector}
	}
	return map[string]any{"type": "Annotation", "motivation": "commenting",
		"body": map[string]any{"type": "TextualBody", "value": text, "format": "text/plain", "language": "en"}, "target": target}
}

// envelope is the verified plaintext envelope the inbox hands over.
func (f *fx) envelope(actor string, asset uuid.UUID, m map[string]any) *federation.Envelope {
	f.t.Helper()
	raw, err := json.Marshal(m)
	if err != nil {
		f.t.Fatal(err)
	}
	media, err := json.Marshal(f.media(asset))
	if err != nil {
		f.t.Fatal(err)
	}
	return &federation.Envelope{Context: federation.ContextV1, Type: federation.ActivityAAAnnotation,
		ID: f.peerAt + "/activities/" + uuid.NewString(), Actor: actor, Object: origin + "/assets/" + asset.String(),
		Published: time.Date(2026, 12, 16, 10, 0, 0, 123456789, time.UTC),
		Extra:     map[string]json.RawMessage{federation.MemberArchivalAnnotation: raw, federation.MemberArchivalAnnotationMedia: media}}
}

type row struct {
	actor, activity, canvasURI, motivation, body, lang string
	selector                                           *string
	x, y, w, h                                         *int32
	nanos                                              int32
	annotation                                         []byte
}

func (f *fx) rows(asset uuid.UUID) []row {
	f.t.Helper()
	rs, err := f.pool.Query(context.Background(), `SELECT actor_uri, activity_uri, canvas_uri, motivation, body_value, COALESCE(body_language, ''),
		selector_value, region_x, region_y, region_w, region_h, published_nanos, annotation::text
		FROM federation_asset_annotations WHERE asset_id = $1 ORDER BY received_at`, asset)
	if err != nil {
		f.t.Fatal(err)
	}
	defer rs.Close()
	var out []row
	for rs.Next() {
		var r row
		var ann string
		if err := rs.Scan(&r.actor, &r.activity, &r.canvasURI, &r.motivation, &r.body, &r.lang, &r.selector, &r.x, &r.y, &r.w, &r.h,
			&r.nanos, &ann); err != nil {
			f.t.Fatal(err)
		}
		r.annotation = []byte(ann)
		out = append(out, r)
	}
	return out
}

func TestApply_KeepsTheAnnotationOnTheCanvas(t *testing.T) {
	f := newFx(t)
	a := f.asset(800, 600, true)
	f.share(a, "annotate", "", nil)
	// The whole canvas, then an in-bounds region touching both edges.
	whole := f.envelope(f.actor(), a, member(canvas(a), "", "the horizon is tilted"))
	if res, err := f.svc.Apply(context.Background(), f.peer, whole); err != nil || res.Duplicate || res.ID == uuid.Nil {
		t.Fatalf("whole canvas: %+v %v", res, err)
	}
	region := f.envelope(f.actor(), a, member(canvas(a), "xywh=700,500,100,100", "a gull"))
	if _, err := f.svc.Apply(context.Background(), f.peer, region); err != nil {
		t.Fatalf("region: %v", err)
	}
	rs := f.rows(a)
	if len(rs) != 2 {
		t.Fatalf("%d rows", len(rs))
	}
	w, r := rs[0], rs[1]
	if w.actor != f.actor() || w.activity != whole.ID || w.canvasURI != canvas(a) || w.motivation != "commenting" ||
		w.body != "the horizon is tilted" || w.lang != "en" || w.selector != nil || w.x != nil || w.nanos != 123456789 {
		t.Fatalf("whole canvas row %+v", w)
	}
	if r.selector == nil || *r.selector != "xywh=700,500,100,100" || *r.x != 700 || *r.y != 500 || *r.w != 100 || *r.h != 100 {
		t.Fatalf("region row %+v", r)
	}
	var kept, sent map[string]any
	_ = json.Unmarshal(r.annotation, &kept)
	_ = json.Unmarshal(region.Extra[federation.MemberArchivalAnnotation], &sent)
	if fmt.Sprint(kept) != fmt.Sprint(sent) {
		t.Fatalf("member kept %v, sent %v", kept, sent)
	}
	// Apart from comments: nothing in the comment tables names it.
	var comments int
	if err := f.pool.QueryRow(context.Background(), `SELECT count(*) FROM comments WHERE activity_uri IN ($1, $2)`,
		whole.ID, region.ID).Scan(&comments); err != nil || comments != 0 {
		t.Fatalf("%d comments for the annotations (%v)", comments, err)
	}
	// Immutable.
	if _, err := f.pool.Exec(context.Background(), `UPDATE federation_asset_annotations SET body_value = 'x' WHERE activity_uri = $1`, whole.ID); err == nil {
		t.Fatal("an annotation was updated")
	}
}

func TestApply_ReplayAndIdentity(t *testing.T) {
	f := newFx(t)
	a := f.asset(800, 600, true)
	f.share(a, "annotate", "", nil)
	e := f.envelope(f.actor(), a, member(canvas(a), "xywh=0,0,10,10", "first"))
	first, err := f.svc.Apply(context.Background(), f.peer, e)
	if err != nil {
		t.Fatal(err)
	}
	again, err := f.svc.Apply(context.Background(), f.peer, e)
	if err != nil || !again.Duplicate || again.ID != first.ID {
		t.Fatalf("replay: %+v %v", again, err)
	}
	// The same id with another body, actor or published time is refused.
	other := f.envelope(f.actor(), a, member(canvas(a), "xywh=0,0,10,10", "rewritten"))
	other.ID = e.ID
	if _, err := f.svc.Apply(context.Background(), f.peer, other); !errors.Is(err, annotations.ErrConflict) {
		t.Fatalf("same id, other body: %v", err)
	}
	later := *e
	later.Published = e.Published.Add(time.Nanosecond)
	if _, err := f.svc.Apply(context.Background(), f.peer, &later); !errors.Is(err, annotations.ErrConflict) {
		t.Fatalf("same id, other published nanosecond: %v", err)
	}
	if rs := f.rows(a); len(rs) != 1 || rs[0].body != "first" {
		t.Fatalf("rows %+v", rs)
	}
	// Concurrent deliveries of one new activity keep one row.
	c := f.envelope(f.actor(), a, member(canvas(a), "", "concurrent"))
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := f.svc.Apply(context.Background(), f.peer, c); err != nil {
				errs <- err
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	if rs := f.rows(a); len(rs) != 2 {
		t.Fatalf("%d rows after concurrent deliveries", len(rs))
	}
}

func TestApply_CanvasGeometry(t *testing.T) {
	f := newFx(t)
	a := f.asset(800, 600, true)
	f.share(a, "annotate", "", nil)
	unmeasured := f.asset(0, 0, false)
	f.share(unmeasured, "annotate", "", nil)
	other := f.asset(800, 600, true)
	cases := []struct {
		name  string
		asset uuid.UUID
		m     map[string]any
		want  error
	}{
		{"region past the right edge", a, member(canvas(a), "xywh=701,0,100,10", "x"), annotations.ErrInvalid},
		{"region past the bottom edge", a, member(canvas(a), "xywh=0,500,10,101", "x"), annotations.ErrInvalid},
		{"region on an unmeasured canvas", unmeasured, member(canvas(unmeasured), "xywh=0,0,1,1", "x"), annotations.ErrInvalid},
		{"time selector, no verified duration", a, member(canvas(a), "t=1,2", "x"), annotations.ErrInvalid},
		{"another asset's canvas on this origin", a, member(canvas(other), "", "x"), annotations.ErrInvalid},
		{"a canvas on another origin", a, member("https://elsewhere.example/iiif/3/asset/"+a.String()+"/manifest.json/canvas/1", "", "x"), annotations.ErrInvalid},
		{"the manifest, not its canvas", a, member(origin+"/iiif/3/asset/"+a.String()+"/manifest.json", "", "x"), annotations.ErrInvalid},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if _, err := f.svc.Apply(context.Background(), f.peer, f.envelope(f.actor(), c.asset, c.m)); !errors.Is(err, c.want) {
				t.Fatalf("%v, want %v", err, c.want)
			}
		})
	}
	// The whole canvas of an unmeasured asset is known: kept.
	if _, err := f.svc.Apply(context.Background(), f.peer, f.envelope(f.actor(), unmeasured, member(canvas(unmeasured), "", "whole"))); err != nil {
		t.Fatalf("whole unmeasured canvas: %v", err)
	}
	if n := len(f.rows(a)); n != 0 {
		t.Fatalf("%d refused annotations kept", n)
	}
}

func TestApply_Authorization(t *testing.T) {
	past := time.Now().Add(-time.Hour)
	cases := []struct {
		name  string
		setup func(f *fx, a uuid.UUID) (actor string, object func(*federation.Envelope))
		want  error
	}{
		{"comment scope is below annotate", func(f *fx, a uuid.UUID) (string, func(*federation.Envelope)) {
			f.share(a, "comment", "", nil)
			return f.actor(), nil
		}, annotations.ErrUnshared},
		{"an expired share", func(f *fx, a uuid.UUID) (string, func(*federation.Envelope)) {
			f.share(a, "annotate", "", &past)
			return f.actor(), nil
		}, annotations.ErrUnshared},
		{"a revoked share", func(f *fx, a uuid.UUID) (string, func(*federation.Envelope)) {
			s := f.share(a, "annotate", "", nil)
			f.exec(`UPDATE federation_shares SET revoked_at = now(), revoked_activity_id = granted_activity_id WHERE id = $1`, s)
			return f.actor(), nil
		}, annotations.ErrUnshared},
		{"a share named to another user", func(f *fx, a uuid.UUID) (string, func(*federation.Envelope)) {
			f.share(a, "annotate", f.peerAt+"/users/someone-else", nil)
			return f.actor(), nil
		}, annotations.ErrUnshared},
		{"an actor on another origin", func(f *fx, a uuid.UUID) (string, func(*federation.Envelope)) {
			f.share(a, "annotate", "", nil)
			return "https://impostor.example/users/grantee", nil
		}, annotations.ErrUnshared},
		{"a disabled peer", func(f *fx, a uuid.UUID) (string, func(*federation.Envelope)) {
			f.share(a, "annotate", "", nil)
			f.exec(`UPDATE federation_peers SET enabled = FALSE WHERE id = $1`, f.peer)
			return f.actor(), nil
		}, annotations.ErrUnshared},
		{"a peer without archival-1", func(f *fx, a uuid.UUID) (string, func(*federation.Envelope)) {
			f.share(a, "annotate", "", nil)
			f.exec(`UPDATE federation_peers SET capabilities = '[]'::jsonb WHERE id = $1`, f.peer)
			return f.actor(), nil
		}, annotations.ErrProfile},
		{"a deleted asset", func(f *fx, a uuid.UUID) (string, func(*federation.Envelope)) {
			f.share(a, "annotate", "", nil)
			f.exec(`UPDATE assets SET deleted_at = now() WHERE id = $1`, a)
			return f.actor(), nil
		}, annotations.ErrUnknownTarget},
		{"an object that is no asset here", func(f *fx, a uuid.UUID) (string, func(*federation.Envelope)) {
			f.share(a, "annotate", "", nil)
			return f.actor(), func(e *federation.Envelope) {
				other := uuid.New()
				e.Object = origin + "/assets/" + other.String()
				e.Extra[federation.MemberArchivalAnnotation], _ = json.Marshal(member(canvas(other), "", "x"))
				setMedia(e, map[string]any{"version": e.Object + "/versions/1", "contentUri": "cas://" + strings.Repeat("ab", 32)})
			}
		}, annotations.ErrUnknownTarget},
		{"an object on another origin", func(f *fx, a uuid.UUID) (string, func(*federation.Envelope)) {
			f.share(a, "annotate", "", nil)
			return f.actor(), func(e *federation.Envelope) {
				e.Object = "https://elsewhere.example/assets/" + a.String()
				e.Extra[federation.MemberArchivalAnnotation], _ = json.Marshal(member("https://elsewhere.example/iiif/3/asset/"+a.String()+"/manifest.json/canvas/1", "", "x"))
				setMedia(e, map[string]any{"version": e.Object + "/versions/1", "contentUri": "cas://" + strings.Repeat("ab", 32)})
			}
		}, annotations.ErrUnknownTarget},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newFx(t)
			a := f.asset(800, 600, true)
			actor, mutate := c.setup(f, a)
			e := f.envelope(actor, a, member(canvas(a), "xywh=0,0,10,10", "x"))
			if mutate != nil {
				mutate(e)
			}
			if _, err := f.svc.Apply(context.Background(), f.peer, e); !errors.Is(err, c.want) {
				t.Fatalf("%v, want %v", err, c.want)
			}
			if n := len(f.rows(a)); n != 0 {
				t.Fatalf("%d rows kept", n)
			}
		})
	}
	// A share named to this actor, or remix (above annotate), admits it.
	for _, c := range []struct{ scope, target string }{{"annotate", "/users/grantee"}, {"remix", ""}} {
		f := newFx(t)
		a := f.asset(800, 600, true)
		target := ""
		if c.target != "" {
			target = f.peerAt + c.target
		}
		f.share(a, c.scope, target, nil)
		if _, err := f.svc.Apply(context.Background(), f.peer, f.envelope(f.actor(), a, member(canvas(a), "", "x"))); err != nil {
			t.Fatalf("%s %q: %v", c.scope, c.target, err)
		}
	}
}

// #1578 C1: a partial region is never a row: the CHECK is false, not NULL,
// for anything between the whole canvas and a complete xywh region.
func TestTable_RefusesAPartialRegion(t *testing.T) {
	f := newFx(t)
	a := f.asset(800, 600, true)
	var hash string
	if err := f.pool.QueryRow(context.Background(), `SELECT file_hash FROM assets WHERE id = $1`, a).Scan(&hash); err != nil {
		t.Fatal(err)
	}
	insert := func(selector *string, x, y, w, h *int) error {
		_, err := f.pool.Exec(context.Background(), `INSERT INTO federation_asset_annotations (peer_id, actor_uri, activity_uri, asset_id,
		    canvas_uri, asset_file_hash, published, published_seconds, published_nanos, motivation, body_value, selector_value,
		    region_x, region_y, region_w, region_h, annotation)
		  VALUES ($1, $2, $3, $4, $5, $6, now(), 0, 0, 'commenting', 'x', $7, $8, $9, $10, $11, '{}'::jsonb)`,
			f.peer, f.actor(), f.peerAt+"/activities/"+uuid.NewString(), a, canvas(a), hash, selector, x, y, w, h)
		return err
	}
	sel := "xywh=1,2,3,4"
	one, two := 1, 2
	for name, err := range map[string]error{
		"region without a selector":      insert(nil, &one, &one, &one, &one),
		"selector without a region":      insert(&sel, nil, nil, nil, nil),
		"selector with a partial region": insert(&sel, &one, &two, &one, nil),
		"one coordinate alone":           insert(nil, nil, nil, &one, nil),
	} {
		if err == nil {
			t.Errorf("%s: kept", name)
		}
	}
	if err := insert(nil, nil, nil, nil, nil); err != nil {
		t.Fatalf("the whole canvas: %v", err)
	}
	if err := insert(&sel, &one, &two, &one, &two); err != nil {
		t.Fatalf("a complete region: %v", err)
	}
}

// #1578 C1: the canvas must exist now, on a tier this receiver applies.
func TestApply_TheCanvasMustExistNow(t *testing.T) {
	f := newFx(t)
	ctx := context.Background()
	whole := func(a uuid.UUID) error {
		_, err := f.svc.Apply(ctx, f.peer, f.envelope(f.actor(), a, member(canvas(a), "", "x")))
		return err
	}
	// No backing original: no canvas.
	bare := uuid.New()
	f.exec(`INSERT INTO assets (id, title, asset_type, owner_user_ref, sensitivity) VALUES ($1, 'Empty', 1, $2, 'public')`, bare, f.owner)
	t.Cleanup(func() { _, _ = f.pool.Exec(context.Background(), `DELETE FROM assets WHERE id = $1`, bare) })
	f.share(bare, "annotate", "", nil)
	if err := whole(bare); !errors.Is(err, annotations.ErrUnknownTarget) {
		t.Fatalf("no backing original: %v", err)
	}
	// Restricted and embargo stay unsupported; team is applied.
	for tier, want := range map[string]error{"restricted": annotations.ErrUnshared, "embargo": annotations.ErrUnshared, "team": nil} {
		a := f.asset(800, 600, true)
		f.share(a, "annotate", "", nil)
		f.exec(`UPDATE assets SET sensitivity = $2 WHERE id = $1`, a, tier)
		if err := whole(a); (want == nil) != (err == nil) || (want != nil && !errors.Is(err, want)) {
			t.Fatalf("%s: %v, want %v", tier, err, want)
		}
	}
	// A non-canonical or plain http origin applies nothing.
	a := f.asset(800, 600, true)
	f.share(a, "annotate", "", nil)
	for _, o := range []string{"http://origin.example", "https://ORIGIN.example", "https://origin.example/base", ""} {
		svc := f.svc
		svc.Origin = func(context.Context) string { return o }
		if _, err := svc.Apply(ctx, f.peer, f.envelope(f.actor(), a, member(canvas(a), "", "x"))); !errors.Is(err, annotations.ErrUnknownTarget) {
			t.Fatalf("origin %q: %v", o, err)
		}
	}
}

// #1578 C1: each row keeps the media it was checked against. After a normal
// replacement (a new sealed version with other bytes and another canvas),
// the earlier row still names the earlier hash and version, and a new claim
// is checked against the current canvas.
func TestApply_KeepsTheAnnotatedMedia(t *testing.T) {
	f := newFx(t)
	ctx := context.Background()
	a := f.asset(800, 600, true)
	f.share(a, "annotate", "", nil)
	var hash1 string
	var v1 uuid.UUID
	if err := f.pool.QueryRow(ctx, `SELECT file_hash, current_version_id FROM assets WHERE id = $1`, a).Scan(&hash1, &v1); err != nil {
		t.Fatal(err)
	}
	first := f.envelope(f.actor(), a, member(canvas(a), "xywh=600,400,100,100", "the old corner"))
	if _, err := f.svc.Apply(ctx, f.peer, first); err != nil {
		t.Fatal(err)
	}
	// A normal replacement: v1 sealed, v2 with other bytes, made current,
	// sealed, and its canvas measured smaller.
	b := make([]byte, 32)
	_, _ = rand.Read(b)
	hash2 := hex.EncodeToString(b)
	f.exec(`INSERT INTO storage_objects (hash, size_bytes, content_type, backend) VALUES ($1, 3, 'image/png', 'fs')`, hash2)
	f.exec(`INSERT INTO storage_variants (object_hash, variant_key, size_bytes, content_type, content_sha256, content_size_bytes,
		    digest_source, fixity_status) VALUES ($1, 'original', 3, 'image/png', $1, 3, 'write', 'verified')`, hash2)
	t.Cleanup(func() {
		c := context.Background()
		_, _ = f.pool.Exec(c, `DELETE FROM assets WHERE id = $1`, a)
		_, _ = f.pool.Exec(c, `DELETE FROM storage_pins WHERE object_hash = $1`, hash2)
		_, _ = f.pool.Exec(c, `DELETE FROM storage_variants WHERE object_hash = $1`, hash2)
		_, _ = f.pool.Exec(c, `DELETE FROM storage_objects WHERE hash = $1`, hash2)
	})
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
		{`SELECT asset_version_create($1, $2, 2, $3, 'replacement', $4, 'png', NULL, 'unknown', NULL)`, []any{a, v2, v1, hash2}},
		{`UPDATE assets SET current_version_id = $2, file_hash = $3 WHERE id = $1`, []any{a, v2, hash2}},
		{`SELECT asset_version_seal($1, '[]'::jsonb)`, []any{v2}},
		{`UPDATE asset_field_value SET value_num = 400 WHERE asset_id = $1 AND field_id = (SELECT id FROM field_definition WHERE code = 'pixel_width')`, []any{a}},
		{`UPDATE asset_field_value SET value_num = 300 WHERE asset_id = $1 AND field_id = (SELECT id FROM field_definition WHERE code = 'pixel_height')`, []any{a}},
	} {
		if _, err := tx.Exec(ctx, q.sql, q.args...); err != nil {
			_ = tx.Rollback(ctx)
			t.Fatalf("replacement: %v", err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	// The earlier row names the earlier media.
	var gotHash string
	var gotVersion *uuid.UUID
	if err := f.pool.QueryRow(ctx, `SELECT asset_file_hash, asset_version_id FROM federation_asset_annotations WHERE activity_uri = $1`,
		first.ID).Scan(&gotHash, &gotVersion); err != nil || gotHash != hash1 || gotVersion == nil || *gotVersion != v1 {
		t.Fatalf("the earlier row: %s %v (%v), want %s %s", gotHash, gotVersion, err, hash1, v1)
	}
	// A new claim is checked against the current canvas (400x300).
	if _, err := f.svc.Apply(ctx, f.peer, f.envelope(f.actor(), a, member(canvas(a), "xywh=600,400,100,100", "the old place"))); !errors.Is(err, annotations.ErrInvalid) {
		t.Fatalf("a region of the replaced canvas: %v", err)
	}
	next := f.envelope(f.actor(), a, member(canvas(a), "xywh=300,200,100,100", "the new corner"))
	if _, err := f.svc.Apply(ctx, f.peer, next); err != nil {
		t.Fatalf("a region of the current canvas: %v", err)
	}
	if err := f.pool.QueryRow(ctx, `SELECT asset_file_hash, asset_version_id FROM federation_asset_annotations WHERE activity_uri = $1`,
		next.ID).Scan(&gotHash, &gotVersion); err != nil || gotHash != hash2 || gotVersion == nil || *gotVersion != v2 {
		t.Fatalf("the new row: %s %v (%v), want %s %s", gotHash, gotVersion, err, hash2, v2)
	}
}

// replaceWith makes a new sealed version of asset current, with original
// hash (the same bytes as before, or new ones), returning its id.
func (f *fx) replaceWith(asset uuid.UUID, hash string) uuid.UUID {
	f.t.Helper()
	ctx := context.Background()
	var v1 uuid.UUID
	var number int64
	if err := f.pool.QueryRow(ctx, `SELECT v.id, v.number FROM assets a JOIN asset_versions v ON v.id = a.current_version_id WHERE a.id = $1`,
		asset).Scan(&v1, &number); err != nil {
		f.t.Fatal(err)
	}
	var exists bool
	_ = f.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM storage_objects WHERE hash = $1)`, hash).Scan(&exists)
	if !exists {
		f.exec(`INSERT INTO storage_objects (hash, size_bytes, content_type, backend) VALUES ($1, 3, 'image/png', 'fs')`, hash)
		f.exec(`INSERT INTO storage_variants (object_hash, variant_key, size_bytes, content_type, content_sha256, content_size_bytes,
		    digest_source, fixity_status) VALUES ($1, 'original', 3, 'image/png', $1, 3, 'write', 'verified')`, hash)
		f.t.Cleanup(func() {
			c := context.Background()
			_, _ = f.pool.Exec(c, `DELETE FROM assets WHERE id = $1`, asset)
			_, _ = f.pool.Exec(c, `DELETE FROM storage_pins WHERE object_hash = $1`, hash)
			_, _ = f.pool.Exec(c, `DELETE FROM storage_variants WHERE object_hash = $1`, hash)
			_, _ = f.pool.Exec(c, `DELETE FROM storage_objects WHERE hash = $1`, hash)
		})
	}
	v2 := uuid.New()
	tx, err := f.pool.Begin(ctx)
	if err != nil {
		f.t.Fatal(err)
	}
	for _, q := range []struct {
		sql  string
		args []any
	}{
		{`SELECT asset_version_create($1, $2, $3, $4, 'replacement', $5, 'png', NULL, 'unknown', NULL)`, []any{asset, v2, number + 1, v1, hash}},
		{`UPDATE assets SET current_version_id = $2, file_hash = $3 WHERE id = $1`, []any{asset, v2, hash}},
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
	return v2
}

// #1578: the annotation's media (aa:annotationMedia) must be the asset's
// current sealed version and its original, exactly; a moved version (even
// to the same bytes), other bytes, another number or an unfinished version
// is refused as invalid with nothing written, and a replay is decided on
// the kept binding, not the asset's media now.
func TestApply_TheMediaMustBeTheCurrentVersion(t *testing.T) {
	f := newFx(t)
	ctx := context.Background()
	a := f.asset(800, 600, true)
	f.share(a, "annotate", "", nil)
	var hash1 string
	if err := f.pool.QueryRow(ctx, `SELECT file_hash FROM assets WHERE id = $1`, a).Scan(&hash1); err != nil {
		t.Fatal(err)
	}
	// Another number, or other bytes, for the current version.
	wrongNumber := f.envelope(f.actor(), a, member(canvas(a), "", "x"))
	setMedia(wrongNumber, map[string]any{"version": origin + "/assets/" + a.String() + "/versions/7", "contentUri": "cas://" + hash1})
	wrongBytes := f.envelope(f.actor(), a, member(canvas(a), "", "x"))
	setMedia(wrongBytes, map[string]any{"version": origin + "/assets/" + a.String() + "/versions/1", "contentUri": "cas://" + strings.Repeat("cd", 32)})
	for name, e := range map[string]*federation.Envelope{"another number": wrongNumber, "other bytes": wrongBytes} {
		if _, err := f.svc.Apply(ctx, f.peer, e); !errors.Is(err, annotations.ErrInvalid) {
			t.Fatalf("%s: %v", name, err)
		}
	}
	// Kept on version 1.
	kept := f.envelope(f.actor(), a, member(canvas(a), "", "on version 1"))
	first, err := f.svc.Apply(ctx, f.peer, kept)
	if err != nil {
		t.Fatal(err)
	}
	queued := f.envelope(f.actor(), a, member(canvas(a), "", "queued for version 1"))
	// The media moves to a new version of the SAME bytes.
	f.replaceWith(a, hash1)
	if _, err := f.svc.Apply(ctx, f.peer, queued); !errors.Is(err, annotations.ErrInvalid) {
		t.Fatalf("a version moved to the same bytes: %v", err)
	}
	// The kept one is a duplicate still, on its own binding.
	if again, err := f.svc.Apply(ctx, f.peer, kept); err != nil || !again.Duplicate || again.ID != first.ID {
		t.Fatalf("the replay after the move: %+v %v", again, err)
	}
	// The same id with the new binding conflicts.
	rebound := *kept
	rebound.Extra = map[string]json.RawMessage{federation.MemberArchivalAnnotation: kept.Extra[federation.MemberArchivalAnnotation]}
	setMedia(&rebound, f.media(a))
	if _, err := f.svc.Apply(ctx, f.peer, &rebound); !errors.Is(err, annotations.ErrConflict) {
		t.Fatalf("the same id with another binding: %v", err)
	}
	// The media moves to other bytes: refused too.
	stale := f.envelope(f.actor(), a, member(canvas(a), "", "queued for version 2"))
	f.replaceWith(a, strings.Repeat("ef", 32))
	if _, err := f.svc.Apply(ctx, f.peer, stale); !errors.Is(err, annotations.ErrInvalid) {
		t.Fatalf("a version moved to other bytes: %v", err)
	}
	// Only the kept annotation, on version 1's media.
	rs := f.rows(a)
	var keptHash string
	var keptVersion int64
	if err := f.pool.QueryRow(ctx, `SELECT x.asset_file_hash, v.number FROM federation_asset_annotations x JOIN asset_versions v ON v.id = x.asset_version_id
		WHERE x.activity_uri = $1`, kept.ID).Scan(&keptHash, &keptVersion); err != nil || len(rs) != 1 || keptHash != hash1 || keptVersion != 1 {
		t.Fatalf("rows %d, kept %s %d (%v)", len(rs), keptHash, keptVersion, err)
	}
	// An unfinished (unsealed) current version: refused.
	draft := f.assetSealed(800, 600, true, false)
	f.share(draft, "annotate", "", nil)
	if _, err := f.svc.Apply(ctx, f.peer, f.envelope(f.actor(), draft, member(canvas(draft), "", "x"))); !errors.Is(err, annotations.ErrInvalid) {
		t.Fatalf("an unsealed version: %v", err)
	}
}
