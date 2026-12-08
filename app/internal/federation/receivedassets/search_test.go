// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// #1575 search of the received list (search.go), against a live
// database: what matches (the listed file name, the current title the
// detail shows), what never does (a null or withheld title, an older
// snapshot, the declared claims, a withdrawn asset), the input bounds,
// the cursor, versions and grants. Skips without AA_DB_PASSWORD.

package receivedassets_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	openapi_types "github.com/oapi-codegen/runtime/types"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/receivedassets"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/openapi"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/storage"
)

// completeNamed is f.complete with the original's declared file name.
func (f *fx) completeNamed(p peer, sensitivity, filename string) record {
	f.t.Helper()
	ctx := context.Background()
	body := make([]byte, 2048)
	_, _ = rand.Read(body)
	copy(body, []byte("\x89PNG\r\n\x1a\n"))
	sum := sha256.Sum256(body)
	r := record{id: uuid.New(), hash: hex.EncodeToString(sum[:]), body: body, peer: p}
	r.object = p.url + "/assets/" + uuid.NewString()
	temp := storage.PinRef{SubjectType: "ra-test", SubjectID: r.id.String()}
	if _, err := f.svc.UploadOriginal(ctx, bytes.NewReader(body), "image/png", temp); err != nil {
		f.t.Fatal(err)
	}
	f.cleanup = append(f.cleanup, func() {
		c := context.Background()
		_, _ = f.pool.Exec(c, `DELETE FROM storage_pins WHERE object_hash = $1`, r.hash)
		_, _ = f.pool.Exec(c, `DELETE FROM storage_variants WHERE object_hash = $1`, r.hash)
		_, _ = f.pool.Exec(c, `DELETE FROM storage_objects WHERE hash = $1`, r.hash)
	})
	member := fmt.Sprintf(`{"id":%q,"description":{"title":"Declared title %s"}}`, r.object, filename)
	if err := pgx.BeginFunc(ctx, f.pool, func(tx pgx.Tx) error {
		for _, q := range []struct {
			sql  string
			args []any
		}{
			{`INSERT INTO federation_received_assets
				(id, peer_id, activity_uri, actor_uri, origin_asset_uri, origin_asset_id, version_uri, version_number,
				 file_set_sha256, record, sensitivity, signer_key_id)
				VALUES ($1, $2, $3, $4, $5, gen_random_uuid(), $6, 1, $7, $8::jsonb, $9, 'k')`,
				[]any{r.id, p.id, p.url + "/activities/" + uuid.NewString(), p.url + "/users/alice", r.object,
					r.object + "/versions/1", fileSet0, member, sensitivity}},
			{`INSERT INTO federation_received_asset_files
				(received_asset_id, position, role, object_hash, size_bytes, checksums, declared_media_type, declared_original_filename)
				VALUES ($1, 0, 'original', $2, $3, '[]'::jsonb, 'image/png', $4)`, []any{r.id, r.hash, len(body), filename}},
			{`INSERT INTO storage_pins (object_hash, pin_subject_type, pin_subject_id) VALUES ($2, 'federation_received_asset', $1::text)`,
				[]any{r.id, r.hash}},
			{`UPDATE storage_objects SET gc_eligible_at = NULL WHERE hash = $1`, []any{r.hash}},
			{`UPDATE federation_received_asset_files SET state = 'verified', verified_at = now(),
			    detected_media_type = 'image/png', detected_by = 'net/http.DetectContentType'
			  WHERE received_asset_id = $1`, []any{r.id}},
			{`UPDATE federation_received_assets SET state = 'complete', completed_at = now(), authorizing_grant_id = gen_random_uuid()
			  WHERE id = $1`, []any{r.id}},
		} {
			if _, err := tx.Exec(ctx, q.sql, q.args...); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		f.t.Fatalf("complete %s: %v", filename, err)
	}
	if err := f.svc.RemovePin(ctx, temp, r.hash); err != nil {
		f.t.Fatal(err)
	}
	return r
}

// searchPage is one page of the list for caller with q (and cursor).
func (f *fx) searchPage(caller int64, q *string, limit int, cursor *string) (ids []uuid.UUID, next *string, status int) {
	f.t.Helper()
	params := openapi.ListReceivedAssetsParams{Q: q, Cursor: cursor}
	if limit > 0 {
		params.Limit = &limit
	}
	resp, err := f.h.ListReceivedAssets(as(caller), openapi.ListReceivedAssetsRequestObject{Params: params})
	if err != nil {
		f.t.Fatal(err)
	}
	switch r := resp.(type) {
	case openapi.ListReceivedAssets200JSONResponse:
		noStore(f.t, "search", r.Headers.CacheControl)
		for _, it := range r.Body.Items {
			ids = append(ids, uuid.UUID(it.Id))
		}
		return ids, r.Body.NextCursor, http.StatusOK
	case openapi.ListReceivedAssets400JSONResponse:
		return nil, nil, http.StatusBadRequest
	case openapi.ListReceivedAssets401JSONResponse:
		return nil, nil, http.StatusUnauthorized
	}
	f.t.Fatalf("search: %T", resp)
	return nil, nil, 0
}

// found is which of rs the search q finds for caller (every page).
func (f *fx) found(caller int64, q string, rs ...record) map[uuid.UUID]bool {
	f.t.Helper()
	got := map[uuid.UUID]bool{}
	var cursor *string
	for page := 0; page < 100; page++ {
		ids, next, status := f.searchPage(caller, &q, 200, cursor)
		if status != http.StatusOK {
			f.t.Fatalf("search %q: status %d", q, status)
		}
		for _, id := range ids {
			for _, r := range rs {
				if r.id == id {
					got[id] = true
				}
			}
		}
		if next == nil {
			return got
		}
		cursor = next
	}
	f.t.Fatal("search: too many pages")
	return nil
}

// wantFound asserts exactly which of rs q finds for caller.
func (f *fx) wantFound(name string, caller int64, q string, want []record, rs ...record) {
	f.t.Helper()
	got := f.found(caller, q, rs...)
	wanted := map[uuid.UUID]bool{}
	for _, r := range want {
		wanted[r.id] = true
	}
	for _, r := range rs {
		if got[r.id] != wanted[r.id] {
			f.t.Errorf("%s: q %q found %s = %v, want %v", name, q, r.id, got[r.id], wanted[r.id])
		}
	}
}

// detailTitle is the title of the detail's current_metadata for caller,
// and whether one is shown.
func (f *fx) detailTitle(caller int64, r record) (string, bool) {
	f.t.Helper()
	resp, err := f.h.GetReceivedAsset(as(caller), openapi.GetReceivedAssetRequestObject{Id: openapi_types.UUID(r.id)})
	if err != nil {
		f.t.Fatal(err)
	}
	d, ok := resp.(openapi.GetReceivedAsset200JSONResponse)
	if !ok || d.Body.CurrentMetadata == nil || d.Body.CurrentMetadata.Snapshot.Title == nil {
		return "", false
	}
	return *d.Body.CurrentMetadata.Snapshot.Title, true
}

func title(t *testing.T, s string) string {
	return mustJSON(t, map[string]any{"title": s, "description": nil, "rights": nil, "requiredStatement": nil})
}

// The first original's listed file name and the current title match, as
// case-insensitive substrings; the declared description never does, and
// without q the list is unchanged.
func TestSearch_FileNameAndCurrentTitle(t *testing.T) {
	f := newFx(t)
	f.profiles(f.peerA, allProfiles)
	tok := "sq" + uuid.NewString()[:8]
	named := f.completeNamed(f.peerA, "public", "Dusk-"+tok+"-Harbour.JPG")
	titled := f.completeNamed(f.peerA, "public", "plain-"+uuid.NewString()[:8]+".png")
	bare := f.completeNamed(f.peerA, "public", "other-"+uuid.NewString()[:8]+".png")
	for _, r := range []record{named, titled, bare} {
		f.grant(r, false, "", "")
	}
	f.keep(titled, "Update", "t-"+tok, v1(titled), fileSet0, t0, title(t, "Night "+tok+" Market"))
	all := []record{named, titled, bare}

	f.wantFound("file name, other case", f.u1, "dusk-"+strings.ToUpper(tok)+"-harbour.jpg", []record{named}, all...)
	f.wantFound("file name fragment", f.u1, tok+"-harb", []record{named}, all...)
	f.wantFound("current title", f.u1, "NIGHT "+tok, []record{titled}, all...)
	f.wantFound("the token in both", f.u1, tok, []record{named, titled}, all...)
	if got, ok := f.detailTitle(f.u1, titled); !ok || got != "Night "+tok+" Market" {
		t.Fatalf("the detail's current title: %q %v", got, ok)
	}
	// The declared description title is the original record's claim, never
	// the current one: it matches nothing, and nor does any declared claim
	// of a record with no snapshot.
	f.wantFound("a declared title", f.u1, "Declared title other-", nil, all...)
	f.wantFound("a declared title of a titled record", f.u1, "Declared title plain-", nil, all...)
	// Surrounding white space is trimmed.
	f.wantFound("trimmed", f.u1, "  \t"+tok+"-harb \n", []record{named}, all...)
	// Without q, every one is listed, as before.
	for _, r := range all {
		if v := f.view(f.u1, r); !v.listed {
			t.Fatalf("the unfiltered list lost %s: %+v", r.id, v)
		}
	}
}

// A null title clears the claim, and a withheld newest snapshot hides
// every older one: neither matches by an older title.
func TestSearch_NullAndWithheldTitles(t *testing.T) {
	f := newFx(t)
	f.profiles(f.peerA, allProfiles)
	tok := "sn" + uuid.NewString()[:8]

	cleared := f.completeNamed(f.peerA, "public", "c-"+uuid.NewString()[:8]+".png")
	f.grant(cleared, false, "", "")
	f.keep(cleared, "Update", "c1-"+tok, v1(cleared), fileSet0, t0, title(t, "Alpha "+tok))
	f.wantFound("before the clear", f.u1, "alpha "+tok, []record{cleared}, cleared)
	f.keep(cleared, "Update", "c2-"+tok, v1(cleared), fileSet0, t0.Add(time.Second), clearAll)
	f.wantFound("after the clear", f.u1, "alpha "+tok, nil, cleared)
	if _, ok := f.detailTitle(f.u1, cleared); ok {
		t.Fatal("the detail shows a title after the clear")
	}

	// Version 1 team, version 2 public: the newest snapshot, bound to the
	// team version, is withheld, and the older public one does not stand in.
	team := f.complete(f.peerA, "team")
	f.grant(team, false, "", "")
	pub := f.supersede(team, "public")
	f.keep(team, "Update", "w1-"+tok, v2(team), fileSet1, t0, title(t, "Beta "+tok))
	f.wantFound("a public binding", f.u1, "beta "+tok, []record{pub}, pub, team)
	f.keep(team, "Update", "w2-"+tok, v1(team), fileSet0, t0.Add(time.Second), title(t, "Gamma "+tok))
	f.wantFound("withheld newest, older title", f.u1, "beta "+tok, nil, pub, team)
	f.wantFound("withheld newest, its own title", f.u1, "gamma "+tok, nil, pub, team)
	if _, ok := f.detailTitle(f.u1, pub); ok {
		t.Fatal("the detail shows a withheld snapshot")
	}
}

// Matching is literal: %, _ and \ are ordinary characters, case folds
// beyond ASCII, and q is a bound parameter.
func TestSearch_LiteralMatching(t *testing.T) {
	f := newFx(t)
	f.profiles(f.peerA, allProfiles)
	tok := "sl" + uuid.NewString()[:8]
	special := f.completeNamed(f.peerA, "public", "s-"+uuid.NewString()[:8]+".png")
	plain := f.completeNamed(f.peerA, "public", "p-"+uuid.NewString()[:8]+".png")
	unicode := f.completeNamed(f.peerA, "public", "u-"+uuid.NewString()[:8]+".png")
	for _, r := range []record{special, plain, unicode} {
		f.grant(r, false, "", "")
	}
	f.keep(special, "Update", "s-"+tok, v1(special), fileSet0, t0, title(t, tok+" 50%_off\\deal'; --"))
	f.keep(plain, "Update", "p-"+tok, v1(plain), fileSet0, t0, title(t, tok+" 50 percent off deal"))
	f.keep(unicode, "Update", "u-"+tok, v1(unicode), fileSet0, t0, title(t, tok+" ÉCOLE Øst"))
	all := []record{special, plain, unicode}
	f.wantFound("percent and underscore", f.u1, "50%_off", []record{special}, all...)
	f.wantFound("a lone percent", f.u1, tok+" 50%", []record{special}, all...)
	f.wantFound("an underscore is not a wildcard", f.u1, tok+" 50 _", nil, all...)
	f.wantFound("backslash", f.u1, "off\\deal", []record{special}, all...)
	f.wantFound("quote and comment", f.u1, "'; --", []record{special}, all...)
	f.wantFound("unicode case", f.u1, "école øst", []record{unicode}, all...)
}

// q is 1 to 200 characters of valid text once trimmed, or 400; without a
// session it is the list's 401.
func TestSearch_InputBounds(t *testing.T) {
	f := newFx(t)
	str := func(s string) *string { return &s }
	for name, c := range map[string]struct {
		q    *string
		want int
	}{
		"empty":            {str(""), http.StatusBadRequest},
		"white space":      {str(" \t\n "), http.StatusBadRequest},
		"201 characters":   {str(strings.Repeat("é", 201)), http.StatusBadRequest},
		"200 characters":   {str(strings.Repeat("é", 200)), http.StatusOK},
		"200 plus padding": {str("  " + strings.Repeat("a", 200) + "  "), http.StatusOK},
		"one character":    {str("x"), http.StatusOK},
		"invalid UTF-8":    {str("a\xffb"), http.StatusBadRequest},
		"a NUL":            {str("a\x00b"), http.StatusBadRequest},
	} {
		if _, _, got := f.searchPage(f.u1, c.q, 0, nil); got != c.want {
			t.Errorf("%s: status %d, want %d", name, got, c.want)
		}
	}
	if _, _, got := f.searchPage(0, str("x"), 0, nil); got != http.StatusUnauthorized {
		t.Errorf("anonymous: %d, want 401", got)
	}
	// Every answer of the route, a search's 400 included, is no-store.
	h := receivedassets.NoStore(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusBadRequest) }))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/federation/received-assets?q=%20", nil))
	if rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("a search refusal: Cache-Control %q", rec.Header().Get("Cache-Control"))
	}
}

// The cursor pages through one query's results, newest first, and only
// them.
func TestSearch_CursorKeepsTheQuery(t *testing.T) {
	f := newFx(t)
	tok := "sc" + uuid.NewString()[:8]
	var want []record
	for i := 0; i < 3; i++ {
		r := f.completeNamed(f.peerA, "public", fmt.Sprintf("%s-%d.png", tok, i))
		f.grant(r, false, "", "")
		want = append(want, r)
	}
	other := f.completeNamed(f.peerA, "public", "unrelated-"+uuid.NewString()[:8]+".png")
	f.grant(other, false, "", "")
	q := tok
	var got []uuid.UUID
	var cursor *string
	for page := 0; page < 10; page++ {
		ids, next, status := f.searchPage(f.u1, &q, 1, cursor)
		if status != http.StatusOK {
			t.Fatalf("page %d: %d", page, status)
		}
		if len(ids) > 1 {
			t.Fatalf("page %d holds %d items, want at most 1", page, len(ids))
		}
		got = append(got, ids...)
		if next == nil {
			break
		}
		cursor = next
	}
	if len(got) != 3 || got[0] != want[2].id || got[1] != want[1].id || got[2] != want[0].id {
		t.Fatalf("paged results %v, want the three newest first", got)
	}
}

// Versions: a pending successor matches nothing, the current version
// matches by its own file name and the current title, and after the
// cutover the superseded version matches nothing.
func TestSearch_FollowsTheCurrentVersion(t *testing.T) {
	f := newFx(t)
	ctx := context.Background()
	f.profiles(f.peerA, allProfiles)
	tok := "sv" + uuid.NewString()[:8]
	r := f.completeNamed(f.peerA, "public", "v1-"+tok+".png")
	f.grant(r, false, "", "")
	f.keep(r, "Update", "v-"+tok, v1(r), fileSet0, t0, title(t, "Version title "+tok))

	pending := uuid.New()
	if _, err := f.pool.Exec(ctx, `INSERT INTO federation_received_assets
		(id, peer_id, activity_uri, actor_uri, origin_asset_uri, origin_asset_id, version_uri, version_number,
		 file_set_sha256, record, sensitivity, signer_key_id, predecessor_version_uri)
		SELECT $1, peer_id, $2, actor_uri, origin_asset_uri, origin_asset_id, $3, 2, $4, record, sensitivity, 'k', version_uri
		  FROM federation_received_assets WHERE id = $5`, pending, r.peer.url+"/activities/"+uuid.NewString(), v2(r), fileSet1, r.id); err != nil {
		t.Fatal(err)
	}
	pend := record{id: pending}
	f.wantFound("pending successor, title", f.u1, "version title "+tok, []record{r}, r, pend)
	f.wantFound("pending successor, version 1's name", f.u1, "v1-"+tok, []record{r}, r, pend)
	if _, err := f.pool.Exec(ctx, `DELETE FROM federation_received_assets WHERE id = $1`, pending); err != nil {
		t.Fatal(err)
	}

	next := f.supersede(r, "public")
	f.wantFound("after the cutover, title", f.u1, "version title "+tok, []record{next}, r, next)
	f.wantFound("after the cutover, the old name", f.u1, "v1-"+tok, nil, r, next)
	f.wantFound("after the cutover, the new name", f.u1, "harbour-2", []record{next}, r, next)
}

// Grants and withdrawal decide every search like the list: a revoke, an
// expiry, a disabled peer and another user's targeted grant find nothing,
// a regrant finds it again, and a withdrawn asset never matches.
func TestSearch_GrantsAndWithdrawal(t *testing.T) {
	f := newFx(t)
	ctx := context.Background()
	tok := "sg" + uuid.NewString()[:8]
	r := f.completeNamed(f.peerA, "public", "g-"+tok+".png")
	share := f.grant(r, false, "", "")
	f.wantFound("granted", f.u1, tok, []record{r}, r)
	f.wantFound("granted, another user", f.u2, tok, []record{r}, r)
	f.revoke(r, share)
	f.wantFound("revoked", f.u1, tok, nil, r)
	f.grant(r, false, "", "")
	f.wantFound("regranted", f.u1, tok, []record{r}, r)
	if _, err := f.pool.Exec(ctx, `UPDATE federation_inbound_grants SET expires_at = now() - interval '1 minute' WHERE peer_id = $1 AND object_uri = $2`, r.peer.id, r.object); err != nil {
		t.Fatal(err)
	}
	f.wantFound("expired", f.u1, tok, nil, r)
	f.grant(r, false, "", "")
	if _, err := f.pool.Exec(ctx, `UPDATE federation_peers SET enabled = FALSE WHERE id = $1`, r.peer.id); err != nil {
		t.Fatal(err)
	}
	f.wantFound("peer disabled", f.u1, tok, nil, r)
	if _, err := f.pool.Exec(ctx, `UPDATE federation_peers SET enabled = TRUE WHERE id = $1`, r.peer.id); err != nil {
		t.Fatal(err)
	}

	targeted := f.completeNamed(f.peerA, "public", "t-"+tok+".png")
	f.grant(targeted, false, localBase+"/users/"+f.u1Name, "")
	f.wantFound("targeted, its recipient", f.u1, "t-"+tok, []record{targeted}, targeted)
	f.wantFound("targeted, another user", f.u2, "t-"+tok, nil, targeted)

	f.withdraw(r, nil)
	f.wantFound("withdrawn", f.u1, "g-"+tok, nil, r)
}
