// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

package http

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/asset/pixeldims"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/auth"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/config"
)

// #1577: the IIIF Presentation manifest and IIIF Content Search hand out
// an asset's columns and field values. Against the real server (New),
// with synthetic data, they and GET /assets/{id}/fields follow the two
// rules GET /assets/{id} withholds by:
//
//   - the row and FIELD planes (visibility.AdmitAssetFields: the
//     EntityAsset predicate, then visibility.FieldsReadable): a caller
//     who cannot reach or open the asset gets 404 from all three, before
//     any value is read or matched, so no title, description, metadata,
//     GPS or canvas size leaves;
//   - each value then passes its field's read gate
//     (auth.FieldValueReadable).
//
// Public, restricted, team, draft and soft-deleted assets in one team,
// each with a title, a description, a field gated by fields.admin, an ungated one, gated GPS and a gated
// recorded pixel size. Callers: the owner, a signed-in stranger, a team
// member, fields.admin scoped to the team and global, assets.admin scoped
// to the team and global (the field plane's mutation disjunct),
// system.admin, and anonymous with public mode off and on. Then the cache
// and header contract, and a field gate tightened after an anonymous
// manifest was served.
func TestIIIF_FieldValuesPassTheirReadGate(t *testing.T) {
	pool, _ := openServerPool(t)
	initAtrestForOutboxWiring(t)
	ctx := context.Background()
	s, err := New(config.Config{StorageBackend: "fs", StorageFSRoot: t.TempDir(), HTTPAddr: "127.0.0.1:0"},
		slog.New(slog.NewTextHandler(io.Discard, nil)), pool, "test")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	ts := httptest.NewServer(s.Handler())
	t.Cleanup(ts.Close)

	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	marker := "ifg" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16]
	user := func(name string) (int64, string) {
		t.Helper()
		var ref int64
		if err := pool.QueryRow(ctx, `INSERT INTO "user" (username, fullname, approved) VALUES ($1, $1, 1) RETURNING ref`,
			name+"-"+marker[:10]).Scan(&ref); err != nil {
			t.Fatal(err)
		}
		tok, _ := auth.NewAPIToken()
		exec(`INSERT INTO api_tokens (user_ref, name, token_hash) VALUES ($1, 'iiif gate', $2)`, ref, auth.HashAPIToken(tok))
		t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM "user" WHERE ref = $1`, ref) })
		return ref, tok
	}
	team := uuid.New()
	exec(`INSERT INTO teams (id, slug, name) VALUES ($1, $2, 'IIIF gate team')`, team, "ifg-"+team.String()[:8])
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM team_memberships WHERE team_id = $1`, team)
		_, _ = pool.Exec(context.Background(), `DELETE FROM teams WHERE id = $1`, team)
	})
	grant := func(ref int64, code string, scoped bool) {
		t.Helper()
		if scoped {
			exec(`INSERT INTO user_capability_grants (user_ref, capability_code, team_id) VALUES ($1, $2, $3)`, ref, code, team)
			return
		}
		exec(`INSERT INTO user_capability_grants (user_ref, capability_code) VALUES ($1, $2)`, ref, code)
	}
	owner, ownerTok := user("ifg-owner")
	_, strangerTok := user("ifg-stranger")
	teammate, teammateTok := user("ifg-teammate")
	exec(`INSERT INTO team_memberships (team_id, user_ref) VALUES ($1, $2)`, team, teammate)
	fScoped, fScopedTok := user("ifg-fscoped")
	grant(fScoped, "fields.admin", true)
	fGlobal, fGlobalTok := user("ifg-fglobal")
	grant(fGlobal, "fields.admin", false)
	aScoped, aScopedTok := user("ifg-ascoped")
	grant(aScoped, "assets.admin", true)
	aGlobal, aGlobalTok := user("ifg-aglobal")
	grant(aGlobal, "assets.admin", false)
	admin, adminTok := user("ifg-admin")
	grant(admin, "system.admin", false)

	field := func(code, extraction string, gated bool) uuid.UUID {
		t.Helper()
		var gate any
		if gated {
			gate = "fields.admin"
		}
		typ := "text"
		if extraction != "" {
			typ = "number"
		}
		var id uuid.UUID
		if err := pool.QueryRow(ctx, `INSERT INTO field_definition (code, label, type, read_capability, extraction_source)
			VALUES ($1, $2, $3, $4, $5) RETURNING id`, marker+"_"+code, "IIIF gate "+code, typ, gate, extraction).Scan(&id); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			_, _ = pool.Exec(context.Background(), `DELETE FROM asset_field_value WHERE field_id = $1`, id)
			_, _ = pool.Exec(context.Background(), `DELETE FROM field_definition WHERE id = $1`, id)
		})
		return id
	}
	gated, open, tight := field("gated", "", true), field("open", "", false), field("tight", "", false)
	lat, lon := field("lat", "gps_latitude", true), field("lon", "gps_longitude", true)

	// The recorded pixel size rides the shipped pixel_width/pixel_height
	// definitions; gate them for this test and restore them after.
	var wCap, hCap *string
	if err := pool.QueryRow(ctx, `SELECT (SELECT read_capability FROM field_definition WHERE code = $1),
		(SELECT read_capability FROM field_definition WHERE code = $2)`, pixeldims.Width, pixeldims.Height).Scan(&wCap, &hCap); err != nil {
		t.Fatal(err)
	}
	exec(`UPDATE field_definition SET read_capability = 'fields.admin' WHERE code IN ($1, $2)`, pixeldims.Width, pixeldims.Height)
	t.Cleanup(func() {
		bg := context.Background()
		_, _ = pool.Exec(bg, `UPDATE field_definition SET read_capability = $2 WHERE code = $1`, pixeldims.Width, wCap)
		_, _ = pool.Exec(bg, `UPDATE field_definition SET read_capability = $2 WHERE code = $1`, pixeldims.Height, hCap)
	})

	asset := func(name, sensitivity, status string) uuid.UUID {
		t.Helper()
		id := uuid.New()
		hash := fmt.Sprintf("%064x", id[:])
		exec(`INSERT INTO storage_objects (hash, size_bytes, content_type, backend) VALUES ($1, 1024, 'image/png', 'fs')
			ON CONFLICT (hash) DO NOTHING`, hash)
		exec(`INSERT INTO assets (id, title, description, asset_type, owner_user_ref, team_id, sensitivity, status, processing_status, file_hash, file_extension)
			VALUES ($1, $2, $3, 1, $4, $5, $6, $7, 'ready', $8, 'png')`, id, "TITLE-"+name+"-"+marker, "DESC-"+name+"-"+marker, owner, team, sensitivity, status, hash)
		t.Cleanup(func() {
			_, _ = pool.Exec(context.Background(), `DELETE FROM asset_field_value WHERE asset_id = $1`, id)
			_, _ = pool.Exec(context.Background(), `DELETE FROM assets WHERE id = $1`, id)
		})
		exec(`INSERT INTO asset_field_value (asset_id, field_id, value_text) VALUES ($1, $2, $3)`, id, gated, "SECRET-"+marker)
		exec(`INSERT INTO asset_field_value (asset_id, field_id, value_text) VALUES ($1, $2, $3)`, id, open, "OPEN-"+marker)
		exec(`INSERT INTO asset_field_value (asset_id, field_id, value_num) VALUES ($1, $2, 12.3456789)`, id, lat)
		exec(`INSERT INTO asset_field_value (asset_id, field_id, value_num) VALUES ($1, $2, 98.7654321)`, id, lon)
		if err := pixeldims.Record(ctx, pool, id, hash, 7919, 6007); err != nil {
			t.Fatalf("pixeldims.Record: %v", err)
		}
		return id
	}
	pub := asset("public", "public", "active")
	restricted := asset("restricted", "restricted", "active")
	teamTier := asset("team", "team", "active")
	draft := asset("draft", "public", "draft")
	// Soft-deleted: the EntityAsset row predicate drops it for every
	// caller, system.admin included (visibility.FieldsReadable does not
	// look at deleted_at, so this is the row plane's case alone).
	deleted := asset("deleted", "public", "active")
	exec(`UPDATE assets SET deleted_at = NOW() WHERE id = $1`, deleted)
	exec(`INSERT INTO asset_field_value (asset_id, field_id, value_text) VALUES ($1, $2, $3)`, pub, tight, "TIGHT-"+marker)

	get := func(tok, path string) (int, string, http.Header) {
		t.Helper()
		req, _ := http.NewRequest(http.MethodGet, ts.URL+path, nil)
		if tok != "" {
			req.Header.Set("Authorization", "Bearer "+tok)
		}
		resp, err := (&http.Client{Timeout: 30 * time.Second}).Do(req)
		if err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b), resp.Header
	}
	manifest := func(id uuid.UUID) string { return "/iiif/3/asset/" + id.String() + "/manifest.json" }
	search := func(id uuid.UUID, q string) string { return "/iiif/3/asset/" + id.String() + "/search?q=" + q }
	fields := func(id uuid.UUID) string { return "/api/v1/assets/" + id.String() + "/fields" }
	type want struct {
		status       int
		secret, open bool
	}
	// secret: a gated value of any kind (text, GPS, the recorded size).
	// open: an ungated asset-derived value (the ungated field, the title,
	// the description).
	check := func(name, tok, path string, w want) string {
		t.Helper()
		st, body, _ := get(tok, path)
		secret := strings.Contains(body, "SECRET-"+marker) || strings.Contains(body, "12.3456789") ||
			strings.Contains(body, "98.7654321") || strings.Contains(body, `"width":7919`) || strings.Contains(body, `"height":6007`)
		opened := strings.Contains(body, "OPEN-"+marker) || strings.Contains(body, "TITLE-") || strings.Contains(body, "DESC-")
		if st != w.status || secret != w.secret || opened != w.open {
			t.Errorf("%s %s: status %d secret %v open %v, want %+v\n%s", name, path, st, secret, opened, w, body)
		}
		return body
	}
	hidden := want{http.StatusNotFound, false, false}

	// Cache order: a holder's manifest first, then a stranger's, then a
	// scoped holder's: no caller receives another's answer.
	check("global fields holder first", fGlobalTok, manifest(pub), want{200, true, true})
	check("stranger after the holder", strangerTok, manifest(pub), want{200, false, true})
	check("scoped fields holder after the stranger", fScopedTok, manifest(pub), want{200, true, true})

	type assetCase struct {
		name string
		id   uuid.UUID
	}
	assets := []assetCase{{"public", pub}, {"restricted", restricted}, {"team", teamTier}, {"draft", draft}, {"deleted", deleted}}
	all := map[string]bool{"public": true, "restricted": true, "team": true, "draft": true}
	// opens: the assets whose columns the caller may read under
	// visibility.FieldsReadable. A draft is public-tier, and the
	// authenticated row plane admits every workflow state, so a signed-in
	// caller opens it (as GET /assets/{id} does).
	pubDraft := map[string]bool{"public": true, "draft": true}
	for _, c := range []struct {
		name  string
		tok   string
		opens map[string]bool
		gate  bool // holds fields.admin for the team's assets
	}{
		{"owner", ownerTok, all, false},
		{"stranger", strangerTok, pubDraft, false},
		{"team member", teammateTok, map[string]bool{"public": true, "team": true, "draft": true}, false},
		{"scoped fields holder", fScopedTok, pubDraft, true},
		{"global fields holder", fGlobalTok, pubDraft, true},
		{"scoped assets holder", aScopedTok, all, false},
		{"global assets holder", aGlobalTok, all, false},
		{"system admin", adminTok, all, true},
	} {
		for _, a := range assets {
			label := c.name + "/" + a.name
			// GET /assets/{id}/fields: the same admission, then the
			// per-field gate. Mirrored title and description included.
			fieldsWant := hidden
			if c.opens[a.name] {
				fieldsWant = want{200, c.gate, true}
			}
			fbody := check(label+" /fields", c.tok, fields(a.id), fieldsWant)
			if c.opens[a.name] && (!strings.Contains(fbody, "TITLE-"+a.name) || !strings.Contains(fbody, "DESC-"+a.name) || !strings.Contains(fbody, "OPEN-"+marker)) {
				t.Errorf("%s /fields: an openable asset must list its mirrored title, description and ungated value:\n%s", label, fbody)
			}
			if !c.opens[a.name] {
				check(label+" manifest", c.tok, manifest(a.id), hidden)
				check(label+" search", c.tok, search(a.id, marker), hidden)
				check(label+" search, empty query", c.tok, search(a.id, ""), hidden)
				check(label+" search, one letter", c.tok, search(a.id, "e"), hidden)
				continue
			}
			body := check(label+" manifest", c.tok, manifest(a.id), want{200, c.gate, true})
			if !c.gate && !strings.Contains(body, `"width":1200`) {
				t.Errorf("%s manifest: a gated pixel size must leave the placeholder canvas (1200x900)", label)
			}
			check(label+" search", c.tok, search(a.id, marker), want{200, c.gate, true})
			check(label+" search, empty query", c.tok, search(a.id, ""), want{200, false, false})
		}
	}
	check("stranger, a missing asset's manifest", strangerTok, manifest(uuid.New()), hidden)
	check("stranger, a missing asset's search", strangerTok, search(uuid.New(), marker), hidden)
	check("stranger, a missing asset's /fields", strangerTok, fields(uuid.New()), hidden)

	// GET /collections/{id}/fields admits the collection first, by the
	// rule GET /collections/{id} applies (visibility.CanReadCollection).
	var cfield uuid.UUID
	if err := pool.QueryRow(ctx, `INSERT INTO field_definition (code, label, type, subject_kind)
		VALUES ($1, 'IIIF gate collection', 'text', 'collection') RETURNING id`, marker+"_coll").Scan(&cfield); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM collection_field_value WHERE field_id = $1`, cfield)
		_, _ = pool.Exec(context.Background(), `DELETE FROM field_definition WHERE id = $1`, cfield)
	})
	collection := func(name, vis string) uuid.UUID {
		t.Helper()
		id := uuid.New()
		exec(`INSERT INTO collections (id, owner_user_ref, name, visibility) VALUES ($1, $2, $3, $4)`, id, owner, "IIIF gate "+name, vis)
		t.Cleanup(func() {
			_, _ = pool.Exec(context.Background(), `DELETE FROM collection_field_value WHERE collection_id = $1`, id)
			_, _ = pool.Exec(context.Background(), `DELETE FROM collections WHERE id = $1`, id)
		})
		exec(`INSERT INTO collection_field_value (collection_id, field_id, value_text) VALUES ($1, $2, $3)`, id, cfield, "CVAL-"+name+"-"+marker)
		return id
	}
	privColl, pubColl := collection("private", "private"), collection("public", "public")
	for _, c := range []struct {
		name, tok string
		id        uuid.UUID
		see       bool
	}{
		{"owner/private", ownerTok, privColl, true},
		{"stranger/private", strangerTok, privColl, false},
		{"team member/private", teammateTok, privColl, false},
		{"global assets holder/private", aGlobalTok, privColl, false},
		{"system admin/private", adminTok, privColl, true},
		{"stranger/public", strangerTok, pubColl, true},
		{"stranger/missing", strangerTok, uuid.New(), false},
	} {
		st, body, _ := get(c.tok, "/api/v1/collections/"+c.id.String()+"/fields")
		wantSt := http.StatusNotFound
		if c.see {
			wantSt = http.StatusOK
		}
		if st != wantSt || strings.Contains(body, "CVAL-") != c.see {
			t.Errorf("collection fields %s: status %d value present %v, want %d %v\n%s", c.name, st, strings.Contains(body, "CVAL-"), wantSt, c.see, body)
		}
	}

	// No asset manifest may be stored by a shared cache, for any caller.
	noStore := func(name, tok string) {
		t.Helper()
		if _, _, h := get(tok, manifest(pub)); h.Get("Cache-Control") != "private, no-store" {
			t.Errorf("%s asset manifest Cache-Control = %q, want private, no-store", name, h.Get("Cache-Control"))
		}
	}
	noStore("authenticated", strangerTok)

	// Anonymous, public mode off: the routes refuse.
	check("anonymous off manifest", "", manifest(pub), want{http.StatusUnauthorized, false, false})
	check("anonymous off search", "", search(pub, marker), want{http.StatusUnauthorized, false, false})

	// Anonymous, public mode on (through the real admin API, which
	// invalidates the cached switch).
	setPublicMode := func(on bool) {
		t.Helper()
		body, _ := json.Marshal(map[string]bool{"enabled": on})
		req, _ := http.NewRequest(http.MethodPatch, ts.URL+"/api/v1/admin/system/public-mode", bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+adminTok)
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("public mode %v: %d", on, resp.StatusCode)
		}
	}
	setPublicMode(true)
	t.Cleanup(func() { setPublicMode(false) })
	body := check("anonymous public manifest", "", manifest(pub), want{200, false, true})
	if !strings.Contains(body, `"width":1200`) {
		t.Errorf("anonymous public manifest: a gated pixel size must leave the placeholder canvas (1200x900)")
	}
	check("anonymous public search", "", search(pub, marker), want{200, false, true})
	check("anonymous public search, empty query", "", search(pub, ""), want{200, false, false})
	noStore("anonymous", "")
	for _, a := range []assetCase{{"restricted", restricted}, {"team", teamTier}, {"draft", draft}, {"deleted", deleted}, {"missing", uuid.New()}} {
		check("anonymous "+a.name+" manifest", "", manifest(a.id), hidden)
		check("anonymous "+a.name+" search", "", search(a.id, marker), hidden)
		check("anonymous "+a.name+" search, empty query", "", search(a.id, ""), hidden)
		check("anonymous "+a.name+" search, one letter", "", search(a.id, "e"), hidden)
	}
	// A holder's request after the anonymous one, and anonymous again:
	// the anonymous answer carries no gated value.
	check("global fields holder after anonymous", fGlobalTok, manifest(pub), want{200, true, true})
	check("anonymous again", "", manifest(pub), want{200, false, true})

	// A field gate tightened after an anonymous manifest was served,
	// through the normal admin path (PATCH /fields/{id}). It writes
	// field_definition and no asset_field_value row, so none of the
	// manifest cache's invalidations fires: the next manifest must still
	// not carry the value.
	tightened := "TIGHT-" + marker
	if _, b, h := get("", manifest(pub)); !strings.Contains(b, tightened) || h.Get("Cache-Control") != "private, no-store" {
		t.Fatalf("fixture: the anonymous manifest before tightening (Cache-Control %q) must carry the ungated value and forbid storing it:\n%s",
			h.Get("Cache-Control"), b)
	}
	// The search response echoes its query, so the query is a prefix of
	// the value, never the value itself.
	if _, b, _ := get("", search(pub, "TIGHT")); !strings.Contains(b, tightened) {
		t.Fatalf("fixture: anonymous search does not match the ungated value before tightening:\n%s", b)
	}
	{
		body, _ := json.Marshal(map[string]string{"read_capability": "fields.admin"})
		req, _ := http.NewRequest(http.MethodPatch, ts.URL+"/api/v1/fields/"+tight.String(), bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+adminTok)
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		rb, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("tighten the field gate: %d %s", resp.StatusCode, rb)
		}
	}
	for _, c := range []struct {
		name string
		tok  string
		see  bool
	}{{"anonymous", "", false}, {"stranger", strangerTok, false}, {"global fields holder", fGlobalTok, true}} {
		paths := []string{manifest(pub), search(pub, "TIGHT")}
		if c.tok != "" {
			paths = append(paths, fields(pub))
		}
		for _, path := range paths {
			if _, b, _ := get(c.tok, path); strings.Contains(b, tightened) != c.see {
				t.Errorf("%s after the gate tightened, %s: value present %v, want %v", c.name, path, !c.see, c.see)
			}
		}
	}
}
