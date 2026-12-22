// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// #73: the abuse report routes through the generated strict router, served
// by the production apiServer methods. The server under test has a report
// service with no database and no read rules: a report it is asked to
// record is always the read's not-found answer, and the admin queue's
// store access panics on the nil pool, caught and reported as "reached the
// store". So:
//
//   - Anonymous requests to all four routes get 401, no-store.
//   - The admin list and decision refuse every identity without
//     system.admin itself (an ordinary member, an auditor holding
//     system.audit.read, a federation read and write operator) with 403
//     before the store is touched; system.admin passes the gate.
//   - A member's report of a record the read rules do not allow is the
//     record's own opaque 404; a malformed body is 400.
//
// The behaviour with real records, grants and rows is moderationreports'
// package tests and the two-instance gate (twostack
// moderation_report_gate_test.go).

package http

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/audit"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/auth"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/moderationreports"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/openapi"
)

func TestFederationReportRoutes_GatesBeforeTheStore(t *testing.T) {
	s := &apiServer{reports: &moderationreports.Handler{Service: &moderationreports.Service{}}}
	id := uuid.NewString()
	report := `{"category":"spam","note":"see the attached"}`
	routes := []struct{ method, path, body string }{
		{"POST", "/federation/received-posts/" + id + "/report", report},
		{"POST", "/federation/received-assets/" + id + "/report", report},
		{"GET", "/admin/federation/reports?state=processed&limit=5", ""},
		{"POST", "/admin/federation/reports/" + id + "/decision", `{"decision":"resolved"}`},
	}
	// call serves one request as who; -1 when it reached the store.
	call := func(t *testing.T, who *auth.Identity, method, path, body string) (code int, cache, out string) {
		t.Helper()
		defer func() {
			if r := recover(); r != nil {
				code = -1
			}
		}()
		rr := serve(updateCheckRouter(s, who), method, path, body)
		return rr.Code, rr.Header().Get("Cache-Control"), rr.Body.String()
	}
	for _, r := range routes {
		if code, cache, _ := call(t, nil, r.method, r.path, r.body); code != 401 || cache != "no-store" {
			t.Errorf("anonymous %s %s: %d %q, want 401 no-store", r.method, r.path, code, cache)
		}
	}
	member := &auth.Identity{UserRef: 7, AuthMethod: "session"}
	for _, who := range []struct {
		name string
		id   *auth.Identity
	}{
		{"an ordinary member", member},
		{"an auditor", &auth.Identity{UserRef: 8, AuthMethod: "session", Capabilities: []string{"system.audit.read"}}},
		{"a federation operator", &auth.Identity{UserRef: 9, AuthMethod: "session", Capabilities: []string{"federation.read", "federation.write"}}},
	} {
		for _, r := range routes[2:] {
			if code, cache, _ := call(t, who.id, r.method, r.path, r.body); code != 403 || cache != "no-store" {
				t.Errorf("%s %s %s: %d %q, want 403 before the store", who.name, r.method, r.path, code, cache)
			}
		}
	}
	admin := &auth.Identity{UserRef: 10, AuthMethod: "session", Capabilities: []string{auth.SuperAdminCapability}}
	for _, r := range routes[2:] {
		if code, _, _ := call(t, admin, r.method, r.path, r.body); code != -1 {
			t.Errorf("system.admin %s %s: %d, want the gate passed (the store reached)", r.method, r.path, code)
		}
	}
	if code, cache, out := call(t, member, "POST", routes[0].path, report); code != 404 || cache != "no-store" || out != "{\"error\":\"received post not found\"}\n" {
		t.Errorf("a member's report of a record the rules refuse: %d %q %q, want the read's opaque 404", code, cache, out)
	}
	if code, _, out := call(t, member, "POST", routes[1].path, report); code != 404 || out != "{\"error\":\"received asset not found\"}\n" {
		t.Errorf("asset route: %d %q", code, out)
	}
	if code, _, _ := call(t, member, "POST", routes[0].path, `{"category":`); code != 400 {
		t.Errorf("a malformed body: %d, want 400", code)
	}
}

// #73 C1: the report and decision bodies are bounded at 16 KiB ahead of the
// generated decoder, by the production registration
// (mountFederationReportRoutes) over the generated routes, as server.go
// mounts them. Against the test database, with the production audit
// Recorder and a read rule that admits the one record:
//
//   - the largest valid report (a 1000-character note written entirely as
//     JSON escapes of astral characters, about 12 KiB) is recorded;
//   - a body over 16 KiB, sent with and without a length hint, is refused
//     413 and nothing is recorded or audited; so is an oversized decision,
//     and the report stays open;
//   - without the registration the same oversized body reaches the
//     decoder and the handler (400, not 413): the bound is the mount's.
//
// Skips without AA_DB_PASSWORD.
func TestFederationReportRoutes_BodyBoundBeforeDecoding(t *testing.T) {
	pool := openPoolForSensitivity(t)
	t.Cleanup(pool.Close)
	ctx := context.Background()
	var reporter int64
	if err := pool.QueryRow(ctx, `INSERT INTO "user" (username, fullname, approved) VALUES ($1, 'Report cap', 1) RETURNING ref`,
		"report-cap-"+uuid.NewString()[:8]).Scan(&reporter); err != nil {
		t.Fatal(err)
	}
	record, peer := uuid.New(), uuid.New()
	t.Cleanup(func() {
		c := context.Background()
		_, _ = pool.Exec(c, `DELETE FROM audit_events WHERE metadata->>'peer_id' = $1`, peer.String())
		_, _ = pool.Exec(c, `DELETE FROM federation_abuse_reports WHERE peer_id = $1`, peer)
		_, _ = pool.Exec(c, `DELETE FROM "user" WHERE ref = $1`, reporter)
	})
	admits := func(_ context.Context, _ pgx.Tx, _ int64, id uuid.UUID) (uuid.UUID, bool, error) {
		return peer, id == record, nil
	}
	s := &apiServer{reports: &moderationreports.Handler{Service: &moderationreports.Service{Pool: pool,
		AuthorizePost: admits, AuthorizeAsset: admits,
		Audit: reportAudit{audit.NewRecorder(pool, slog.New(slog.NewTextHandler(io.Discard, nil)))}}}}
	router := func(who *auth.Identity, mounted bool) chi.Router {
		r := updateCheckRouter(s, who)
		if mounted {
			mountFederationReportRoutes(r, openapi.NewStrictHandler(s, nil))
		}
		return r
	}
	// send posts body, hiding its length when hint is false (a chunked
	// request: ContentLength -1).
	send := func(r chi.Router, path, body string, hint bool) *httptest.ResponseRecorder {
		var rd io.Reader = strings.NewReader(body)
		if !hint {
			rd = io.MultiReader(strings.NewReader(body))
		}
		req := httptest.NewRequest(http.MethodPost, path, rd)
		if !hint {
			req.ContentLength = -1
		}
		req.Header.Set("Content-Type", "application/json")
		rr := httptest.NewRecorder()
		r.ServeHTTP(rr, req)
		return rr
	}
	count := func(q string) int {
		t.Helper()
		var n int
		if err := pool.QueryRow(ctx, q, peer).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	reports := func() int { return count(`SELECT count(*) FROM federation_abuse_reports WHERE peer_id = $1`) }
	audits := func() int { return count(`SELECT count(*) FROM audit_events WHERE metadata->>'peer_id' = $1::text`) }
	member := &auth.Identity{UserRef: reporter, AuthMethod: "session"}
	postPath := "/federation/received-posts/" + record.String() + "/report"

	oversized := `{"category":"spam","note":"` + strings.Repeat("x", FederationReportMaxRequestBytes) + `"}`
	for _, hint := range []bool{true, false} {
		if rr := send(router(member, true), postPath, oversized, hint); rr.Code != http.StatusRequestEntityTooLarge {
			t.Fatalf("an oversized report (length hint %v): %d %s, want 413", hint, rr.Code, rr.Body.String())
		}
	}
	if reports() != 0 || audits() != 0 {
		t.Fatalf("a refused oversized report wrote %d report(s) and %d audit record(s)", reports(), audits())
	}
	// Control: without the registration the body reaches the decoder and
	// the handler, which refuses the note itself.
	if rr := send(router(member, false), postPath, oversized, false); rr.Code != http.StatusBadRequest {
		t.Fatalf("an oversized report without the bound: %d, want the handler's 400", rr.Code)
	}

	// The largest valid report: 1000 astral characters, each written as a
	// JSON surrogate pair escape (12 bytes).
	maxNote := strings.Repeat(`\ud83d\ude00`, moderationreports.NoteLimit)
	valid := `{"category":"other","note":"` + maxNote + `"}`
	if len(valid) >= FederationReportMaxRequestBytes || len(valid) < 12000 {
		t.Fatalf("fixture: the valid body is %d bytes", len(valid))
	}
	rr := send(router(member, true), postPath, valid, false)
	if rr.Code != http.StatusOK {
		t.Fatalf("the largest valid report: %d %s, want 200", rr.Code, rr.Body.String())
	}
	var note string
	var id uuid.UUID
	if err := pool.QueryRow(ctx, `SELECT id, note FROM federation_abuse_reports WHERE peer_id = $1`, peer).Scan(&id, &note); err != nil ||
		len([]rune(note)) != moderationreports.NoteLimit || reports() != 1 || audits() != 1 {
		t.Fatalf("the largest valid report as stored: %d characters (%v), %d reports, %d audits", len([]rune(note)), err, reports(), audits())
	}

	admin := &auth.Identity{UserRef: reporter, AuthMethod: "session", Capabilities: []string{auth.SuperAdminCapability}}
	decision := `{"decision":"resolved","pad":"` + strings.Repeat("x", FederationReportMaxRequestBytes) + `"}`
	if rr := send(router(admin, true), "/admin/federation/reports/"+id.String()+"/decision", decision, false); rr.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("an oversized decision: %d, want 413", rr.Code)
	}
	var state string
	if err := pool.QueryRow(ctx, `SELECT state FROM federation_abuse_reports WHERE id = $1`, id).Scan(&state); err != nil || state != "open" || audits() != 1 {
		t.Fatalf("after the refused decision: %s (%v), %d audits, want open and 1", state, err, audits())
	}
	if rr := send(router(admin, true), "/admin/federation/reports/"+id.String()+"/decision", `{"decision":"resolved"}`, true); rr.Code != http.StatusOK {
		t.Fatalf("an ordinary decision through the bounded route: %d", rr.Code)
	}
}
