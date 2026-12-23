// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

package receivedassets_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/auth"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/receivedassets"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/openapi"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/openapi/strictservershim"
)

// annotationRoute serves the generated received-asset detail and annotation
// routes over h, behind the received routes' NoStore, with the identity a
// browser session would carry (X-Test-User and X-Test-Caps stand in for the
// session cookie), as /api/v1 mounts them.
type annotationRoute struct {
	*strictservershim.PanicShim
	h *receivedassets.Handler
}

func (a annotationRoute) GetReceivedAsset(ctx context.Context, req openapi.GetReceivedAssetRequestObject) (openapi.GetReceivedAssetResponseObject, error) {
	return a.h.GetReceivedAsset(ctx, req)
}

func (a annotationRoute) CreateReceivedAssetAnnotation(ctx context.Context, req openapi.CreateReceivedAssetAnnotationRequestObject) (openapi.CreateReceivedAssetAnnotationResponseObject, error) {
	return a.h.CreateReceivedAssetAnnotation(ctx, req)
}

func (f *annFx) annotationRoutes(h *receivedassets.Handler) http.Handler {
	r := chi.NewRouter()
	r.Route("/api/v1", func(r chi.Router) {
		r.Use(func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				if ref, err := strconv.ParseInt(req.Header.Get("X-Test-User"), 10, 64); err == nil && ref > 0 {
					var name string
					if err := f.pool.QueryRow(req.Context(), `SELECT username FROM "user" WHERE ref = $1`, ref).Scan(&name); err != nil {
						f.t.Error(err)
					}
					var caps []string
					if c := req.Header.Get("X-Test-Caps"); c != "" {
						caps = strings.Split(c, ",")
					}
					req = req.WithContext(auth.WithIdentity(req.Context(), &auth.Identity{UserRef: ref, Username: name, AuthMethod: "session", Capabilities: caps}))
				}
				next.ServeHTTP(w, req)
			})
		})
		r.Use(receivedassets.NoStore)
		openapi.HandlerFromMux(openapi.NewStrictHandler(annotationRoute{h: h}, nil), r)
	})
	return r
}

// call is one browser-shaped request: status and body, failing unless the
// answer is no-store.
func call(t *testing.T, h http.Handler, method, path string, caller int64, caps string, body []byte) (int, []byte) {
	t.Helper()
	req := httptest.NewRequest(method, path, bytes.NewReader(body))
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if caller > 0 {
		req.Header.Set("X-Test-User", strconv.FormatInt(caller, 10))
		req.Header.Set("X-Test-Caps", caps)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
		t.Fatalf("%s %s (caller %d): %d with Cache-Control %q", method, path, caller, rec.Code, cc)
	}
	return rec.Code, rec.Body.Bytes()
}

func jsonBody(v any) []byte {
	b, _ := json.Marshal(v)
	return b
}

// #1578: POST /federation/received-assets/{id}/annotations through the
// generated route, as the browser calls it: 202 with exactly the record id,
// the recorded activity's id and "recorded"; the request's own faults 400;
// anonymous 401; no capability 403; every refusal of the record, grant or
// media the same opaque 404 as the detail; every answer no-store; nothing
// recorded for any refusal.
func TestAnnotationHTTP_Create(t *testing.T) {
	f := newAnnFx(t)
	h := f.lh
	h.SealedTransport = func() bool { return true }
	h.PeerSealable = func(context.Context, uuid.UUID) bool { return true }
	srv := f.annotationRoutes(h)
	r := f.record(f.peerA, 800, 600)
	f.share(r, federation.ShareScopeAnnotate, "")
	path := "/api/v1/federation/received-assets/" + r.id.String() + "/annotations"
	const caps = "posts.comment"

	st, raw := call(t, srv, http.MethodPost, path, f.u1, caps, jsonBody(map[string]any{"body": " the horizon is tilted ", "motivation": "describing", "language": "en-GB"}))
	var got map[string]any
	if st != http.StatusAccepted || json.Unmarshal(raw, &got) != nil {
		t.Fatalf("202: %d %s", st, raw)
	}
	keys := make([]string, 0, len(got))
	for k := range got {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	if strings.Join(keys, ",") != "activity_uri,received_asset_id,status" || got["received_asset_id"] != r.id.String() || got["status"] != "recorded" ||
		!strings.HasPrefix(got["activity_uri"].(string), localBase+"/") {
		t.Fatalf("the 202 body %s", raw)
	}
	a := f.activity(got["activity_uri"].(string))
	ann, err := federation.ParseArchivalAnnotation(a.Payload[federation.CanvasAnnotationMemberKey])
	if err != nil || ann.Body.Value != "the horizon is tilted" || ann.Motivation != "describing" || ann.Body.Language != "en-GB" || ann.Target.Selector != nil {
		t.Fatalf("recorded %+v (%v)", ann, err)
	}
	for _, leak := range []string{r.peer.url, r.peer.id.String(), "alice", r.hash, "cas://"} {
		if bytes.Contains(raw, []byte(leak)) {
			t.Fatalf("the 202 names %q: %s", leak, raw)
		}
	}

	// A region inside the original, and a time key, which is not a field
	// of this request and selects nothing.
	st, raw = call(t, srv, http.MethodPost, path, f.u1, caps, jsonBody(map[string]any{"body": "x", "region": map[string]any{"x": 0, "y": 0, "w": 800, "h": 600}}))
	if st != http.StatusAccepted {
		t.Fatalf("a region: %d %s", st, raw)
	}
	st, raw = call(t, srv, http.MethodPost, path, f.u1, caps, jsonBody(map[string]any{"body": "x", "time": "t=1,2", "selector": "t=1,2"}))
	_ = json.Unmarshal(raw, &got)
	if st != http.StatusAccepted {
		t.Fatalf("a time key: %d %s", st, raw)
	}
	if ann, err := federation.ParseArchivalAnnotation(f.activity(got["activity_uri"].(string)).Payload[federation.CanvasAnnotationMemberKey]); err != nil || ann.Target.Selector != nil {
		t.Fatalf("a time key selected %+v (%v)", ann, err)
	}
	// 4095 bytes of UTF-8 (1365 three-byte runes) pass; 4098 do not.
	if st, raw = call(t, srv, http.MethodPost, path, f.u1, caps, jsonBody(map[string]any{"body": strings.Repeat("€", 1365)})); st != http.StatusAccepted {
		t.Fatalf("4095 bytes: %d %s", st, raw)
	}
	recorded := f.annotations(f.u1, f.u2)

	refuse := func(what string, caller int64, caps, p string, body []byte, want int) []byte {
		t.Helper()
		st, raw := call(t, srv, http.MethodPost, p, caller, caps, body)
		if st != want {
			t.Fatalf("%s: %d %s, want %d", what, st, raw, want)
		}
		if n := f.annotations(f.u1, f.u2); n != recorded {
			t.Fatalf("%s recorded an annotation", what)
		}
		return raw
	}
	for what, body := range map[string][]byte{
		"a blank body":          jsonBody(map[string]any{"body": "   "}),
		"4098 bytes":            jsonBody(map[string]any{"body": strings.Repeat("€", 1366)}),
		"an unknown motivation": jsonBody(map[string]any{"body": "x", "motivation": "editing"}),
		"a malformed language":  jsonBody(map[string]any{"body": "x", "language": "x"}),
		"an empty rectangle":    jsonBody(map[string]any{"body": "x", "region": map[string]any{"x": 0, "y": 0, "w": 0, "h": 10}}),
		"a partial rectangle":   jsonBody(map[string]any{"body": "x", "region": map[string]any{"x": 0}}),
		"a negative offset":     jsonBody(map[string]any{"body": "x", "region": map[string]any{"x": -1, "y": 0, "w": 1, "h": 1}}),
		"past the original":     jsonBody(map[string]any{"body": "x", "region": map[string]any{"x": 1, "y": 0, "w": 800, "h": 1}}),
		"not JSON":              []byte(`{"body":`),
	} {
		refuse(what, f.u1, caps, path, body, http.StatusBadRequest)
	}
	refuse("anonymous", 0, "", path, jsonBody(map[string]any{"body": "x"}), http.StatusUnauthorized)
	refuse("no posts.comment", f.u1, "", path, jsonBody(map[string]any{"body": "x"}), http.StatusForbidden)

	// The opaque 404, the detail's own body: an unknown record, a view-only
	// grant, a superseded (no longer current) version.
	notFound := refuse("an unknown record", f.u1, caps, "/api/v1/federation/received-assets/"+uuid.NewString()+"/annotations",
		jsonBody(map[string]any{"body": "x"}), http.StatusNotFound)
	view := f.record(f.peerA, 800, 600)
	f.share(view, federation.ShareScopeView, "")
	if got := refuse("a view grant", f.u1, caps, "/api/v1/federation/received-assets/"+view.id.String()+"/annotations",
		jsonBody(map[string]any{"body": "x"}), http.StatusNotFound); !bytes.Equal(got, notFound) {
		t.Fatalf("a view grant answered %s, not the opaque %s", got, notFound)
	}
	old := f.record(f.peerA, 800, 600)
	f.share(old, federation.ShareScopeAnnotate, "")
	f.supersede(old)
	if got := refuse("a superseded version", f.u1, caps, "/api/v1/federation/received-assets/"+old.id.String()+"/annotations",
		jsonBody(map[string]any{"body": "x"}), http.StatusNotFound); !bytes.Equal(got, notFound) {
		t.Fatalf("a superseded version answered %s", got)
	}
	if st, raw := call(t, srv, http.MethodGet, "/api/v1/federation/received-assets/"+uuid.NewString(), f.u1, caps, nil); st != http.StatusNotFound || !bytes.Equal(raw, notFound) {
		t.Fatalf("the detail's own 404 differs from the annotation's: %d %s vs %s", st, raw, notFound)
	}
}

// #1578: the detail's can_annotate is true only for a caller with
// posts.comment, a live direct annotate grant, the current verified media,
// a local sealed transport and a peer that advertises end-to-end
// encryption; the detail never fetches a remote key for it.
func TestAnnotationHTTP_Affordance(t *testing.T) {
	f := newAnnFx(t)
	h := f.lh
	sealed, peerOK := true, true
	h.SealedTransport = func() bool { return sealed }
	h.PeerSealable = func(context.Context, uuid.UUID) bool { return peerOK }
	srv := f.annotationRoutes(h)
	r := f.record(f.peerA, 800, 600)
	f.share(r, federation.ShareScopeAnnotate, "")
	view := f.record(f.peerA, 800, 600)
	f.share(view, federation.ShareScopeView, "")
	flag := func(what string, rec record, caps string) bool {
		t.Helper()
		st, raw := call(t, srv, http.MethodGet, "/api/v1/federation/received-assets/"+rec.id.String(), f.u1, caps, nil)
		var d struct {
			CanAnnotate *bool `json:"can_annotate"`
		}
		if st != http.StatusOK || json.Unmarshal(raw, &d) != nil || d.CanAnnotate == nil {
			t.Fatalf("%s: %d %s", what, st, raw)
		}
		return *d.CanAnnotate
	}
	if !flag("annotate grant", r, "posts.comment") {
		t.Fatal("can_annotate false for an annotate grant")
	}
	if flag("view grant", view, "posts.comment") || flag("no capability", r, "") {
		t.Fatal("can_annotate true without annotate scope or capability")
	}
	sealed = false
	if flag("no local sealing", r, "posts.comment") {
		t.Fatal("can_annotate true without a local sealed transport")
	}
	sealed, peerOK = true, false
	if flag("a peer without end-to-end encryption", r, "posts.comment") {
		t.Fatal("can_annotate true for a peer that cannot receive sealed")
	}
	h.PeerSealable = nil
	if flag("unwired", r, "posts.comment") {
		t.Fatal("can_annotate true while unwired")
	}
}

// #1578: the create route checks the two transport facts this instance knows
// before it records anything: with local sealing unavailable, or the
// record's peer not advertising end-to-end encryption, or either check
// unwired, the POST answers the same opaque 404 as an unknown record, with
// no-store and no activity recorded; once both hold again it is 202.
func TestAnnotationHTTP_TransportUnavailable(t *testing.T) {
	f := newAnnFx(t)
	h := f.lh
	sealed, peerOK := true, true
	h.SealedTransport = func() bool { return sealed }
	h.PeerSealable = func(_ context.Context, peer uuid.UUID) bool { return peerOK && peer == f.peerA.id }
	srv := f.annotationRoutes(h)
	r := f.record(f.peerA, 800, 600)
	f.share(r, federation.ShareScopeAnnotate, "")
	path := "/api/v1/federation/received-assets/" + r.id.String() + "/annotations"
	body := jsonBody(map[string]any{"body": "the horizon is tilted"})
	_, notFound := call(t, srv, http.MethodPost, "/api/v1/federation/received-assets/"+uuid.NewString()+"/annotations", f.u1, "posts.comment", body)
	refused := func(what string) {
		t.Helper()
		st, raw := call(t, srv, http.MethodPost, path, f.u1, "posts.comment", body)
		if st != http.StatusNotFound || !bytes.Equal(raw, notFound) {
			t.Fatalf("%s: %d %s, want the opaque 404 %s", what, st, raw, notFound)
		}
		if n := f.annotations(f.u1, f.u2); n != 0 {
			t.Fatalf("%s recorded %d annotations", what, n)
		}
	}
	sealed = false
	refused("local sealing unavailable")
	sealed, peerOK = true, false
	refused("a peer without end-to-end encryption")
	peerOK = true
	h.SealedTransport = nil
	refused("local sealing unwired")
	h.SealedTransport = func() bool { return sealed }
	h.PeerSealable = nil
	refused("the peer check unwired")
	h.PeerSealable = func(_ context.Context, peer uuid.UUID) bool { return peerOK && peer == f.peerA.id }
	if st, raw := call(t, srv, http.MethodPost, path, f.u1, "posts.comment", body); st != http.StatusAccepted {
		t.Fatalf("both ready again: %d %s", st, raw)
	}
	if n := f.annotations(f.u1); n != 1 {
		t.Fatalf("%d annotations recorded, want 1", n)
	}
}
