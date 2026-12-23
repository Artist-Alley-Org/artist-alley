// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// #1518 / ADR 0107 — the admin update-check endpoints, driven through the
// real generated strict router (request decoding, response encoding) with
// an injected identity, against the disposable test database. Assertions
// read the raw JSON a client would see and the stored rows directly.
//
// Skips without AA_DB_PASSWORD, same convention as the rest of the
// sysconfig suite.

package sysconfig_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/audit"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/auth"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/openapi"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/openapi/strictservershim"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/sysconfig"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/updatecheck"
)

const ucNotes13 = "https://github.com/Artist-Alley-Org/artist-alley/releases/tag/v0.13.0"

type ucShim struct {
	*strictservershim.PanicShim
	h       *sysconfig.Handler
	version string
}

func (s ucShim) GetUpdateCheck(ctx context.Context, req openapi.GetUpdateCheckRequestObject) (openapi.GetUpdateCheckResponseObject, error) {
	return s.h.GetUpdateCheck(ctx, req, s.version)
}

func (s ucShim) UpdateUpdateCheck(ctx context.Context, req openapi.UpdateUpdateCheckRequestObject) (openapi.UpdateUpdateCheckResponseObject, error) {
	return s.h.UpdateUpdateCheck(ctx, req, s.version)
}

func (s ucShim) DismissUpdateCheck(ctx context.Context, req openapi.DismissUpdateCheckRequestObject) (openapi.DismissUpdateCheckResponseObject, error) {
	return s.h.DismissUpdateCheck(ctx, req, s.version)
}

// ucRouter serves the update-check operations as the build version, with
// id injected (nil means anonymous).
func ucRouter(h *sysconfig.Handler, version string, id *auth.Identity) chi.Router {
	router := chi.NewRouter()
	router.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if id != nil {
				r = r.WithContext(auth.WithIdentity(r.Context(), id))
			}
			next.ServeHTTP(w, r)
		})
	})
	openapi.HandlerFromMux(openapi.NewStrictHandler(ucShim{PanicShim: &strictservershim.PanicShim{}, h: h, version: version}, nil), router)
	return router
}

func ucIdentity(caps ...string) *auth.Identity {
	return &auth.Identity{UserRef: 1, Username: "uc-admin", AuthMethod: "session", Capabilities: caps}
}

// withUpdateCheckHandler returns a pool and a handler wired like
// production (audit recorder, the updatecheck release rules), with the
// update-check keys and their audit rows cleared before and after.
func withUpdateCheckHandler(t *testing.T) (*pgxpool.Pool, *sysconfig.Handler) {
	t.Helper()
	pwd := os.Getenv("AA_DB_PASSWORD")
	if pwd == "" {
		t.Skip("AA_DB_PASSWORD not set; update check handler test skipped")
	}
	pool := openPool(t, pwd)
	t.Cleanup(pool.Close)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	h := sysconfig.NewHTTPHandler(pool, sysconfig.NewStore(pool), logger)
	h.SetAuditRecorder(&audit.Recorder{Pool: pool, Logger: logger})
	h.UpdateCheck = updatecheck.Rules()
	clean := func() {
		c := context.Background()
		_, _ = pool.Exec(c, `DELETE FROM system_config WHERE key IN ($1, $2)`,
			sysconfig.KeyUpdateCheck, sysconfig.KeyUpdateCheckState)
		_, _ = pool.Exec(c, `DELETE FROM audit_events WHERE event_type IN ($1, $2)`,
			audit.EventAdminUpdateCheckUpdated, audit.EventAdminUpdateCheckDismissed)
	}
	clean()
	t.Cleanup(clean)
	return pool, h
}

type ucResult struct {
	code int
	body map[string]any
	raw  string
}

func ucDo(t *testing.T, router chi.Router, method, path string, body any) ucResult {
	t.Helper()
	var r io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		r = bytes.NewReader(b)
	}
	req := httptest.NewRequest(method, path, r)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	rr := httptest.NewRecorder()
	router.ServeHTTP(rr, req)
	out := ucResult{code: rr.Code, raw: rr.Body.String()}
	_ = json.Unmarshal(rr.Body.Bytes(), &out.body)
	return out
}

func ucGet(t *testing.T, router chi.Router) ucResult {
	t.Helper()
	return ucDo(t, router, http.MethodGet, "/admin/system/update-check", nil)
}

func ucPut(t *testing.T, router chi.Router, enabled bool) ucResult {
	t.Helper()
	return ucDo(t, router, http.MethodPut, "/admin/system/update-check", map[string]any{"enabled": enabled})
}

func ucDismiss(t *testing.T, router chi.Router, version string) ucResult {
	t.Helper()
	return ucDo(t, router, http.MethodPost, "/admin/system/update-check/dismiss", map[string]any{"version": version})
}

// ucRaw sends body bytes exactly as given (no marshalling), with a JSON
// content type when body is non-empty.
func ucRaw(t *testing.T, router chi.Router, method, path, body string) ucResult {
	t.Helper()
	var r io.Reader
	if body != "" {
		r = bytes.NewReader([]byte(body))
	}
	req := httptest.NewRequest(method, path, r)
	req.Header.Set("Content-Type", "application/json")
	rr := httptest.NewRecorder()
	router.ServeHTTP(rr, req)
	out := ucResult{code: rr.Code, raw: rr.Body.String()}
	_ = json.Unmarshal(rr.Body.Bytes(), &out.body)
	return out
}

// assertNoContent requires a bodyless 204: a mutation never returns the
// status or the notice.
func assertNoContent(t *testing.T, what string, got ucResult) {
	t.Helper()
	if got.code != http.StatusNoContent || got.raw != "" {
		t.Fatalf("%s = %d %q; want 204 with an empty body", what, got.code, got.raw)
	}
}

// consentRow returns the raw stored consent JSON, or "" when absent.
func consentRow(t *testing.T, pool *pgxpool.Pool) string {
	t.Helper()
	var v string
	err := pool.QueryRow(t.Context(), `SELECT value::text FROM system_config WHERE key = $1`, sysconfig.KeyUpdateCheck).Scan(&v)
	if err != nil {
		return ""
	}
	return v
}

func seedRaw(t *testing.T, pool *pgxpool.Pool, key, raw string) {
	t.Helper()
	if _, err := pool.Exec(t.Context(), `INSERT INTO system_config (key, value) VALUES ($1, $2::jsonb)
		ON CONFLICT (key) DO UPDATE SET value = EXCLUDED.value`, key, raw); err != nil {
		t.Fatalf("seed %s: %v", key, err)
	}
}

func auditRows(t *testing.T, pool *pgxpool.Pool, eventType string) []map[string]any {
	t.Helper()
	rows, err := pool.Query(t.Context(), `SELECT metadata FROM audit_events WHERE event_type = $1 ORDER BY occurred_at`, eventType)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []map[string]any
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			t.Fatal(err)
		}
		var m map[string]any
		if err := json.Unmarshal(raw, &m); err != nil {
			t.Fatal(err)
		}
		out = append(out, m)
	}
	return out
}

func TestUpdateCheckAPI_Authorization(t *testing.T) {
	pool, h := withUpdateCheckHandler(t)
	cases := []struct {
		name                 string
		id                   *auth.Identity
		get, put, dismissReq int
	}{
		{"anonymous", nil, 401, 401, 401},
		{"no capabilities", ucIdentity(), 403, 403, 403},
		{"config read only", ucIdentity(sysconfig.CapConfigRead), 200, 403, 403},
		{"config write only", ucIdentity(sysconfig.CapConfigWrite), 403, 204, 409},
		{"config read and write", ucIdentity(sysconfig.CapConfigRead, sysconfig.CapConfigWrite), 200, 204, 409},
		{"system admin", ucIdentity(sysconfig.CapSystemAdmin), 200, 204, 409},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			router := ucRouter(h, "v0.12.0", tc.id)
			if got := ucGet(t, router); got.code != tc.get {
				t.Fatalf("GET = %d (%s); want %d", got.code, got.raw, tc.get)
			}
			if got := ucPut(t, router, false); got.code != tc.put || (got.code == http.StatusNoContent && got.raw != "") {
				t.Fatalf("PUT = %d (%q); want %d", got.code, got.raw, tc.put)
			}
			// v0.13.0 is a valid newer release but there is no stored answer,
			// so an authorised caller gets 409 and an unauthorised one 401/403.
			if got := ucDismiss(t, router, "v0.13.0"); got.code != tc.dismissReq {
				t.Fatalf("POST dismiss = %d (%s); want %d", got.code, got.raw, tc.dismissReq)
			}
		})
	}
	// Refused writes stored nothing: only the authorised PUTs (false)
	// wrote, and a refused enable never did.
	if row := consentRow(t, pool); row != "" && row != `{"enabled": false}` {
		t.Fatalf("consent after authorisation matrix = %s", row)
	}
	router := ucRouter(h, "v0.12.0", ucIdentity(sysconfig.CapConfigRead))
	if got := ucPut(t, router, true); got.code != 403 {
		t.Fatalf("read-only PUT true = %d", got.code)
	}
	if row := consentRow(t, pool); row == `{"enabled": true}` {
		t.Fatal("a refused PUT turned consent on")
	}
}

func TestUpdateCheckAPI_DefaultOffAndExplicitConsent(t *testing.T) {
	pool, h := withUpdateCheckHandler(t)
	router := ucRouter(h, "v0.12.0", ucIdentity(sysconfig.CapConfigRead, sysconfig.CapConfigWrite))

	got := ucGet(t, router)
	if got.code != 200 {
		t.Fatalf("GET = %d %s", got.code, got.raw)
	}
	want := map[string]any{"enabled": false, "locked": false, "effective": false, "current_version": "v0.12.0", "release_build": true}
	for k, v := range want {
		if got.body[k] != v {
			t.Fatalf("default %s = %v; want %v (%s)", k, got.body[k], v, got.raw)
		}
	}
	for _, k := range []string{"notice", "lock_reason"} {
		if v, present := got.body[k]; present && v != nil {
			t.Fatalf("default %s = %v; want absent", k, v)
		}
	}
	if row := consentRow(t, pool); row != "" {
		t.Fatalf("a GET wrote consent: %s", row)
	}

	assertNoContent(t, "PUT true", ucPut(t, router, true))
	if row := consentRow(t, pool); row != `{"enabled": true}` {
		t.Fatalf("stored consent = %s", row)
	}
	if got := ucGet(t, router); got.body["enabled"] != true || got.body["effective"] != true {
		t.Fatalf("GET after PUT true = %s", got.raw)
	}
	assertNoContent(t, "PUT false", ucPut(t, router, false))
	if row := consentRow(t, pool); row != `{"enabled": false}` {
		t.Fatalf("stored opt-out = %s", row)
	}
	if got := ucGet(t, router); got.body["enabled"] != false || got.body["effective"] != false {
		t.Fatalf("GET after PUT false = %s", got.raw)
	}

	rows := auditRows(t, pool, audit.EventAdminUpdateCheckUpdated)
	if len(rows) != 2 {
		t.Fatalf("audit rows = %d; want 2", len(rows))
	}
	for i, wantAfter := range []bool{true, false} {
		cs, _ := rows[i]["changeset"].(map[string]any)
		en, _ := cs["Enabled"].(map[string]any)
		if len(rows[i]) != 1 || len(cs) != 1 || en["before"] != !wantAfter || en["after"] != wantAfter {
			t.Fatalf("audit row %d = %v; want only the Enabled change to %v", i, rows[i], wantAfter)
		}
	}
}

func TestUpdateCheckAPI_EnvironmentLockWins(t *testing.T) {
	pool, h := withUpdateCheckHandler(t)
	h.UpdateCheckLocked = true
	router := ucRouter(h, "v0.12.0", ucIdentity(sysconfig.CapSystemAdmin))

	// No stored consent: enabling is refused and nothing is written.
	if got := ucPut(t, router, true); got.code != 409 {
		t.Fatalf("PUT true while locked = %d %s; want 409", got.code, got.raw)
	}
	if row := consentRow(t, pool); row != "" {
		t.Fatalf("a refused enable wrote consent: %s", row)
	}
	// Stored consent on (from before the lock) and a newer answer: the
	// lock still wins, and a refused enable leaves the row exactly as is.
	seedRaw(t, pool, sysconfig.KeyUpdateCheck, `{"enabled": true}`)
	seedRaw(t, pool, sysconfig.KeyUpdateCheckState,
		`{"last_attempt_day":"2026-12-06","latest_version":"v0.13.0","release_notes_url":"`+ucNotes13+`","checked_at":"2026-12-06T09:30:00Z"}`)
	got := ucGet(t, router)
	if got.code != 200 || got.body["enabled"] != true || got.body["locked"] != true ||
		got.body["lock_reason"] != "environment" || got.body["effective"] != false {
		t.Fatalf("GET while locked = %d %s", got.code, got.raw)
	}
	if v, present := got.body["notice"]; present && v != nil {
		t.Fatalf("a locked install showed a notice: %s", got.raw)
	}
	if got := ucPut(t, router, true); got.code != 409 {
		t.Fatalf("PUT true while locked = %d; want 409", got.code)
	}
	if row := consentRow(t, pool); row != `{"enabled": true}` {
		t.Fatalf("refused enable changed consent: %s", row)
	}
	if n := len(auditRows(t, pool, audit.EventAdminUpdateCheckUpdated)); n != 0 {
		t.Fatalf("refused enables wrote %d audit rows", n)
	}
	// Opting out is always accepted, locked or not.
	assertNoContent(t, "PUT false while locked", ucPut(t, router, false))
	if row := consentRow(t, pool); row != `{"enabled": false}` {
		t.Fatalf("opt-out while locked stored %s", row)
	}
	if got := ucGet(t, router); got.body["enabled"] != false || got.body["locked"] != true || got.body["lock_reason"] != "environment" {
		t.Fatalf("GET after the locked opt-out = %s", got.raw)
	}
}

func TestUpdateCheckAPI_NoticeVersionsAndFailClosed(t *testing.T) {
	pool, h := withUpdateCheckHandler(t)
	seedRaw(t, pool, sysconfig.KeyUpdateCheck, `{"enabled": true}`)
	router := ucRouter(h, "v0.12.0", ucIdentity(sysconfig.CapConfigRead))
	state := func(latest, notes string) string {
		return `{"last_attempt_day":"2026-12-06","latest_version":"` + latest + `","release_notes_url":"` + notes + `","checked_at":"2026-12-06T09:30:00Z"}`
	}
	cases := []struct {
		name, raw string
		notice    bool
	}{
		{"newer release", state("v0.13.0", ucNotes13), true},
		{"equal release", state("v0.12.0", ucNotes13), false},
		{"older release", state("v0.11.0", ucNotes13), false},
		{"malformed latest", state("next", ucNotes13), false},
		{"unsafe link", state("v0.13.0", "javascript:alert(1)"), false},
		{"state not an object", `"garbage"`, false},
		{"wrong field type", `{"latest_version": 13}`, false},
		{"no answer yet", `{"last_attempt_day":"2026-12-06"}`, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			seedRaw(t, pool, sysconfig.KeyUpdateCheckState, tc.raw)
			got := ucGet(t, router)
			if got.code != 200 {
				t.Fatalf("GET = %d %s; malformed data must not be an error", got.code, got.raw)
			}
			n, _ := got.body["notice"].(map[string]any)
			if (n != nil) != tc.notice {
				t.Fatalf("notice = %v; want present=%v (%s)", got.body["notice"], tc.notice, got.raw)
			}
			if n != nil && (n["latest_version"] != "v0.13.0" || n["release_notes_url"] != ucNotes13) {
				t.Fatalf("notice = %v", n)
			}
		})
	}
	// Consent off or a non-release build: no notice even for a newer release.
	seedRaw(t, pool, sysconfig.KeyUpdateCheckState, state("v0.13.0", ucNotes13))
	devRouter := ucRouter(h, "dev", ucIdentity(sysconfig.CapConfigRead))
	if got := ucGet(t, devRouter); got.body["release_build"] != false || got.body["notice"] != nil || got.body["current_version"] != "dev" {
		t.Fatalf("dev build GET = %s", got.raw)
	}
	seedRaw(t, pool, sysconfig.KeyUpdateCheck, `{"enabled": "true"}`) // malformed consent fails closed
	if got := ucGet(t, router); got.body["enabled"] != false || got.body["notice"] != nil {
		t.Fatalf("malformed consent GET = %s", got.raw)
	}
}

func TestUpdateCheckAPI_DismissalIsVersionChecked(t *testing.T) {
	pool, h := withUpdateCheckHandler(t)
	store := h.Store
	ctx := t.Context()
	day1 := time.Date(2026, 12, 6, 9, 30, 0, 0, time.UTC)
	day2 := day1.Add(24 * time.Hour)
	if err := store.SetUpdateCheckConsent(ctx, sysconfig.UpdateCheckConsent{Enabled: true}); err != nil {
		t.Fatal(err)
	}
	if won, _ := store.ClaimUpdateCheckDay(ctx, day1); !won {
		t.Fatal("claim day 1")
	}
	if err := store.RecordUpdateCheckResult(ctx, day1, "v0.13.0", ucNotes13, day1); err != nil {
		t.Fatal(err)
	}
	admin := ucRouter(h, "v0.12.0", ucIdentity(sysconfig.CapConfigRead, sysconfig.CapConfigWrite))
	if n, _ := ucGet(t, admin).body["notice"].(map[string]any); n == nil || n["latest_version"] != "v0.13.0" {
		t.Fatal("expected a v0.13.0 notice before dismissal")
	}

	before := stateJSON(t, pool)
	for _, tc := range []struct {
		v    string
		code int
	}{
		{"latest", 400}, {"0.13.0", 400}, {"v0.13.0-rc.1", 400},
		{"v0.12.0", 409}, // not newer than the running build
		{"v0.11.0", 409},
		{"v0.14.0", 409}, // newer, but not the stored latest
	} {
		if got := ucDismiss(t, admin, tc.v); got.code != tc.code {
			t.Fatalf("dismiss %q = %d %s; want %d", tc.v, got.code, got.raw, tc.code)
		}
	}
	if after := stateJSON(t, pool); after != before {
		t.Fatalf("refused dismissals changed state:\nbefore %s\nafter  %s", before, after)
	}

	assertNoContent(t, "dismiss v0.13.0", ucDismiss(t, admin, "v0.13.0"))
	if got := ucGet(t, admin); got.code != 200 || got.body["notice"] != nil {
		t.Fatalf("GET after dismissal = %d %s; want no notice", got.code, got.raw)
	}
	st, err := store.GetUpdateCheckState(ctx)
	if err != nil || st.LastAttemptDay != "2026-12-06" || st.LatestVersion != "v0.13.0" || st.ReleaseNotesURL != ucNotes13 ||
		st.CheckedAt != "2026-12-06T09:30:00Z" || st.DismissedVersion != "v0.13.0" {
		t.Fatalf("state after dismissal = %+v, %v", st, err)
	}
	rows := auditRows(t, pool, audit.EventAdminUpdateCheckDismissed)
	if len(rows) != 1 || len(rows[0]) != 1 || rows[0]["version"] != "v0.13.0" {
		t.Fatalf("dismissal audit = %v; want one row with only the version", rows)
	}

	// A newer answer arrives (claimed and recorded the checker's way) and
	// shows despite the old dismissal; an admin's late dismissal of the
	// old release is refused and cannot hide it.
	if won, _ := store.ClaimUpdateCheckDay(ctx, day2); !won {
		t.Fatal("claim day 2")
	}
	notes14 := "https://github.com/Artist-Alley-Org/artist-alley/releases/tag/v0.14.0"
	if err := store.RecordUpdateCheckResult(ctx, day2, "v0.14.0", notes14, day2); err != nil {
		t.Fatal(err)
	}
	if got := ucDismiss(t, admin, "v0.13.0"); got.code != 409 {
		t.Fatalf("late dismissal = %d %s; want 409", got.code, got.raw)
	}
	n, _ := ucGet(t, admin).body["notice"].(map[string]any)
	if n == nil || n["latest_version"] != "v0.14.0" || n["release_notes_url"] != notes14 {
		t.Fatalf("notice after a late dismissal = %v; want v0.14.0", n)
	}
	if rows := auditRows(t, pool, audit.EventAdminUpdateCheckDismissed); len(rows) != 1 {
		t.Fatalf("refused dismissals wrote audit rows: %v", rows)
	}
}

// TestUpdateCheckAPI_ConsentRequiresExplicitBoolean: through the generated
// strict router, a PUT without an explicit true or false is refused with
// 400 and changes nothing: not the stored consent, not the audit trail.
func TestUpdateCheckAPI_ConsentRequiresExplicitBoolean(t *testing.T) {
	pool, h := withUpdateCheckHandler(t)
	seedRaw(t, pool, sysconfig.KeyUpdateCheck, `{"enabled": true}`)
	router := ucRouter(h, "v0.12.0", ucIdentity(sysconfig.CapSystemAdmin))
	for _, tc := range []struct{ name, body string }{
		{"empty object", `{}`},
		{"enabled absent", `{"other": false}`},
		{"enabled null", `{"enabled": null}`},
		{"whole body null", `null`},
		{"empty body", ``},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := ucRaw(t, router, http.MethodPut, "/admin/system/update-check", tc.body)
			if got.code != http.StatusBadRequest {
				t.Fatalf("PUT %q = %d %q; want 400", tc.body, got.code, got.raw)
			}
			if row := consentRow(t, pool); row != `{"enabled": true}` {
				t.Fatalf("PUT %q changed consent to %s", tc.body, row)
			}
			if n := len(auditRows(t, pool, audit.EventAdminUpdateCheckUpdated)); n != 0 {
				t.Fatalf("PUT %q wrote %d audit rows", tc.body, n)
			}
		})
	}
	// Explicit values still work, unlocked and locked.
	assertNoContent(t, "PUT explicit false", ucRaw(t, router, http.MethodPut, "/admin/system/update-check", `{"enabled": false}`))
	if row := consentRow(t, pool); row != `{"enabled": false}` {
		t.Fatalf("explicit false stored %s", row)
	}
	assertNoContent(t, "PUT explicit true", ucRaw(t, router, http.MethodPut, "/admin/system/update-check", `{"enabled": true}`))
	if row := consentRow(t, pool); row != `{"enabled": true}` {
		t.Fatalf("explicit true stored %s", row)
	}
	h.UpdateCheckLocked = true
	if got := ucRaw(t, router, http.MethodPut, "/admin/system/update-check", `{"enabled": true}`); got.code != http.StatusConflict {
		t.Fatalf("locked explicit true = %d %q; want 409", got.code, got.raw)
	}
	if got := ucRaw(t, router, http.MethodPut, "/admin/system/update-check", `{"enabled": null}`); got.code != http.StatusBadRequest {
		t.Fatalf("locked null = %d %q; want 400", got.code, got.raw)
	}
	assertNoContent(t, "locked explicit false", ucRaw(t, router, http.MethodPut, "/admin/system/update-check", `{"enabled": false}`))
	if row := consentRow(t, pool); row != `{"enabled": false}` {
		t.Fatalf("locked explicit false stored %s", row)
	}
	if n := len(auditRows(t, pool, audit.EventAdminUpdateCheckUpdated)); n != 3 {
		t.Fatalf("audit rows = %d; want exactly the 3 accepted writes", n)
	}
}

// TestUpdateCheckAPI_WriteOnlyMutatesButCannotRead: a caller holding only
// system.config.write can change consent and dismiss an applicable
// release, gets empty 204s, and cannot read the status or the notice. A
// reader sees the notice, and a dismissal hides only that exact release.
func TestUpdateCheckAPI_WriteOnlyMutatesButCannotRead(t *testing.T) {
	pool, h := withUpdateCheckHandler(t)
	store := h.Store
	ctx := t.Context()
	day1 := time.Date(2026, 12, 6, 9, 30, 0, 0, time.UTC)
	writer := ucRouter(h, "v0.12.0", ucIdentity(sysconfig.CapConfigWrite))
	reader := ucRouter(h, "v0.12.0", ucIdentity(sysconfig.CapConfigRead))

	assertNoContent(t, "writer PUT true", ucPut(t, writer, true))
	if row := consentRow(t, pool); row != `{"enabled": true}` {
		t.Fatalf("writer PUT true stored %s", row)
	}
	if won, _ := store.ClaimUpdateCheckDay(ctx, day1); !won {
		t.Fatal("claim day 1")
	}
	if err := store.RecordUpdateCheckResult(ctx, day1, "v0.13.0", ucNotes13, day1); err != nil {
		t.Fatal(err)
	}
	if got := ucGet(t, writer); got.code != http.StatusForbidden || got.body["notice"] != nil || got.body["latest_version"] != nil {
		t.Fatalf("writer GET = %d %s; want 403 with no status", got.code, got.raw)
	}
	got := ucGet(t, reader)
	n, _ := got.body["notice"].(map[string]any)
	if got.code != 200 || got.body["enabled"] != true || n == nil || n["latest_version"] != "v0.13.0" || n["release_notes_url"] != ucNotes13 {
		t.Fatalf("reader GET = %d %s; want the v0.13.0 notice", got.code, got.raw)
	}

	assertNoContent(t, "writer dismiss v0.13.0", ucDismiss(t, writer, "v0.13.0"))
	if got := ucGet(t, reader); got.body["notice"] != nil {
		t.Fatalf("reader GET after dismissal = %s; want no notice", got.raw)
	}
	day2 := day1.Add(24 * time.Hour)
	if won, _ := store.ClaimUpdateCheckDay(ctx, day2); !won {
		t.Fatal("claim day 2")
	}
	notes14 := "https://github.com/Artist-Alley-Org/artist-alley/releases/tag/v0.14.0"
	if err := store.RecordUpdateCheckResult(ctx, day2, "v0.14.0", notes14, day2); err != nil {
		t.Fatal(err)
	}
	n, _ = ucGet(t, reader).body["notice"].(map[string]any)
	if n == nil || n["latest_version"] != "v0.14.0" || n["release_notes_url"] != notes14 {
		t.Fatalf("reader notice after a newer release = %v; want v0.14.0 (the dismissal covered only v0.13.0)", n)
	}
	assertNoContent(t, "writer PUT false", ucPut(t, writer, false))
	if got := ucGet(t, reader); got.body["enabled"] != false || got.body["notice"] != nil {
		t.Fatalf("reader GET after opt-out = %s", got.raw)
	}
	if u, d := len(auditRows(t, pool, audit.EventAdminUpdateCheckUpdated)), len(auditRows(t, pool, audit.EventAdminUpdateCheckDismissed)); u != 2 || d != 1 {
		t.Fatalf("audit rows: %d consent, %d dismissal; want 2 and 1", u, d)
	}
}
