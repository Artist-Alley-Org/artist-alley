// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

package http

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/auth"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/config"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/openapi"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/sysconfig"
)

// updateCheckRouter serves the full generated strict interface from an
// apiServer, the same object production mounts, with id injected (nil
// means anonymous).
func updateCheckRouter(s *apiServer, id *auth.Identity) chi.Router {
	r := chi.NewRouter()
	r.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			if id != nil {
				req = req.WithContext(auth.WithIdentity(req.Context(), id))
			}
			next.ServeHTTP(w, req)
		})
	})
	openapi.HandlerFromMux(openapi.NewStrictHandler(s, nil), r)
	return r
}

func serve(r chi.Router, method, path, body string) *httptest.ResponseRecorder {
	var rd io.Reader
	if body != "" {
		rd = strings.NewReader(body)
	}
	req := httptest.NewRequest(method, path, rd)
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	rr := httptest.NewRecorder()
	r.ServeHTTP(rr, req)
	return rr
}

// TestBuildInfoStaysAnonymousAndVersionOnly: GET /build-info is anonymous
// and carries exactly the version, with no update state, while the
// update-check operations, reached through the same apiServer, refuse
// anonymous and capability-less callers before touching any data.
func TestBuildInfoStaysAnonymousAndVersionOnly(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	s := &apiServer{version: "v0.12.0", sysconfigH: sysconfig.NewHTTPHandler(nil, nil, logger)}
	wireUpdateCheck(s.sysconfigH, config.Config{})

	anon := updateCheckRouter(s, nil)
	rr := serve(anon, http.MethodGet, "/build-info", "")
	if rr.Code != http.StatusOK {
		t.Fatalf("GET /build-info = %d %s", rr.Code, rr.Body.String())
	}
	var body map[string]any
	if err := json.Unmarshal(rr.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	var keys []string
	for k := range body {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	if strings.Join(keys, ",") != "version" || body["version"] != "v0.12.0" {
		t.Fatalf("GET /build-info = %s; want exactly the version", rr.Body.String())
	}

	none := updateCheckRouter(s, &auth.Identity{UserRef: 1, Capabilities: []string{"assets.read"}})
	for _, tc := range []struct{ method, path, body string }{
		{http.MethodGet, "/admin/system/update-check", ""},
		{http.MethodPut, "/admin/system/update-check", `{"enabled":true}`},
		{http.MethodPost, "/admin/system/update-check/dismiss", `{"version":"v0.13.0"}`},
	} {
		if rr := serve(anon, tc.method, tc.path, tc.body); rr.Code != http.StatusUnauthorized {
			t.Fatalf("anonymous %s %s = %d %s; want 401", tc.method, tc.path, rr.Code, rr.Body.String())
		}
		if rr := serve(none, tc.method, tc.path, tc.body); rr.Code != http.StatusForbidden {
			t.Fatalf("no-capability %s %s = %d %s; want 403", tc.method, tc.path, rr.Code, rr.Body.String())
		}
	}
}

// TestUpdateCheckUsesTheServersBuildVersionAndLock: through the
// production wiring, GET reports the apiServer's own version and the
// AA_UPDATE_CHECK lock from config, and a release notice is judged
// against that version.
func TestUpdateCheckUsesTheServersBuildVersionAndLock(t *testing.T) {
	pool := openPoolForJobs(t)
	t.Cleanup(pool.Close)
	ctx := t.Context()
	clean := func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM system_config WHERE key IN ($1, $2)`,
			sysconfig.KeyUpdateCheck, sysconfig.KeyUpdateCheckState)
	}
	clean()
	t.Cleanup(clean)
	store := sysconfig.NewStore(pool)
	if err := store.SetUpdateCheckConsent(ctx, sysconfig.UpdateCheckConsent{Enabled: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO system_config (key, value) VALUES ($1, $2::jsonb)`, sysconfig.KeyUpdateCheckState,
		`{"last_attempt_day":"2026-12-06","latest_version":"v0.13.0","release_notes_url":"https://github.com/Artist-Alley-Org/artist-alley/releases/tag/v0.13.0"}`); err != nil {
		t.Fatal(err)
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	admin := &auth.Identity{UserRef: 1, Capabilities: []string{sysconfig.CapConfigRead}}

	for _, tc := range []struct {
		version string
		locked  bool
		notice  bool
	}{
		{"v0.12.0", false, true},
		{"v0.13.0", false, false},
		{"v0.12.0", true, false},
	} {
		s := &apiServer{version: tc.version, sysconfigH: sysconfig.NewHTTPHandler(pool, store, logger)}
		wireUpdateCheck(s.sysconfigH, config.Config{UpdateCheckLocked: tc.locked})
		rr := serve(updateCheckRouter(s, admin), http.MethodGet, "/admin/system/update-check", "")
		var got map[string]any
		_ = json.Unmarshal(rr.Body.Bytes(), &got)
		if rr.Code != http.StatusOK || got["current_version"] != tc.version || got["locked"] != tc.locked ||
			(got["notice"] != nil) != tc.notice {
			t.Fatalf("version %s locked %v: GET = %d %s; want notice %v", tc.version, tc.locked, rr.Code, rr.Body.String(), tc.notice)
		}
	}
}
