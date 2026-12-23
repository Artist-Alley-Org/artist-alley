// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// #1518 / ADR 0107 — the first-run opt-in to the release update check.
// Driven through the real strict router with the same fixture as the
// rest of the setup suite (admins snapshotted and restored).

package setup_test

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/audit"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/openapi"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/openapi/strictservershim"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/setup"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/sysconfig"
)

// installUpdateCheckHandler rebuilds the fixture's handler with an audit
// recorder and the given AA_UPDATE_CHECK lock, and clears the update
// check keys and their audit rows before and after the test.
func installUpdateCheckHandler(t *testing.T, fx *fixture, locked bool) {
	t.Helper()
	clean := func() {
		c := context.Background()
		_, _ = fx.pool.Exec(c, `DELETE FROM system_config WHERE key IN ($1, $2)`,
			sysconfig.KeyUpdateCheck, sysconfig.KeyUpdateCheckState)
		_, _ = fx.pool.Exec(c, `DELETE FROM audit_events WHERE event_type = $1`, audit.EventAdminUpdateCheckUpdated)
	}
	clean()
	t.Cleanup(clean)
	fx.cfg.UpdateCheckLocked = locked
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	h := setup.NewHandler(fx.pool, logger, fx.cfg, fx.sysCfg, "fs", audit.NewRecorder(fx.pool, logger))
	router := chi.NewRouter()
	openapi.HandlerFromMux(openapi.NewStrictHandler(shimImpl{PanicShim: &strictservershim.PanicShim{}, h: h}, nil), router)
	fx.router = router
}

// setupBody is a complete, valid first-run request as a plain map, so a
// test can omit update_check exactly as an older client does.
func setupBody(fx *fixture) map[string]any {
	return map[string]any{
		"admin": map[string]any{"username": fx.adminUsername, "password": "setup-test-PASSWORD-2026", "email": "setup-test@example.com"},
		"site":  map[string]any{"name": "Update Check Test Site"},
	}
}

func storedConsent(t *testing.T, fx *fixture) string {
	t.Helper()
	var v string
	if err := fx.pool.QueryRow(t.Context(), `SELECT value::text FROM system_config WHERE key = $1`, sysconfig.KeyUpdateCheck).Scan(&v); err != nil {
		return ""
	}
	return v
}

func TestCompleteSetup_UpdateCheckOmittedOrFalseStaysOff(t *testing.T) {
	for _, tc := range []struct {
		name  string
		value any // nil means the field is omitted
	}{
		{"omitted, as an older client sends it", nil},
		{"explicit false", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			withFixture(t, func(ctx context.Context, fx *fixture) {
				installUpdateCheckHandler(t, fx, false)
				body := setupBody(fx)
				if tc.value != nil {
					body["update_check"] = tc.value
				}
				resp := fx.call(t, http.MethodPost, "/setup/complete", body)
				if resp.StatusCode != http.StatusCreated {
					t.Fatalf("setup = %d %s", resp.StatusCode, readBody(resp))
				}
				if row := storedConsent(t, fx); row != "" {
					t.Fatalf("setup without the opt-in stored consent %s; want absent", row)
				}
				var n int
				_ = fx.pool.QueryRow(ctx, `SELECT count(*) FROM audit_events WHERE event_type = $1`, audit.EventAdminUpdateCheckUpdated).Scan(&n)
				if n != 0 {
					t.Fatalf("setup without the opt-in wrote %d consent audit rows", n)
				}
			})
		})
	}
}

func TestCompleteSetup_UpdateCheckOptInStoresConsent(t *testing.T) {
	withFixture(t, func(ctx context.Context, fx *fixture) {
		installUpdateCheckHandler(t, fx, false)
		body := setupBody(fx)
		body["update_check"] = true
		resp := fx.call(t, http.MethodPost, "/setup/complete", body)
		if resp.StatusCode != http.StatusCreated {
			t.Fatalf("setup = %d %s", resp.StatusCode, readBody(resp))
		}
		var me openapi.CurrentUser
		mustDecode(t, resp, &me)
		if row := storedConsent(t, fx); row != `{"enabled": true}` {
			t.Fatalf("stored consent = %q; want enabled", row)
		}
		var actor *int64
		var raw []byte
		if err := fx.pool.QueryRow(ctx, `SELECT actor_user_ref, metadata FROM audit_events WHERE event_type = $1`,
			audit.EventAdminUpdateCheckUpdated).Scan(&actor, &raw); err != nil {
			t.Fatalf("consent audit row: %v", err)
		}
		var md map[string]any
		if err := json.Unmarshal(raw, &md); err != nil {
			t.Fatal(err)
		}
		cs, _ := md["changeset"].(map[string]any)
		en, _ := cs["Enabled"].(map[string]any)
		if actor == nil || *actor != me.Ref || md["source"] != "setup" || en["before"] != false || en["after"] != true || len(md) != 2 {
			t.Fatalf("consent audit = actor %v metadata %v; want the new admin %d, source setup, Enabled false->true", actor, md, me.Ref)
		}
	})
}

func TestCompleteSetup_UpdateCheckWhileLocked(t *testing.T) {
	t.Run("opt-in is refused before anything is written", func(t *testing.T) {
		withFixture(t, func(ctx context.Context, fx *fixture) {
			installUpdateCheckHandler(t, fx, true)
			body := setupBody(fx)
			body["update_check"] = true
			resp := fx.call(t, http.MethodPost, "/setup/complete", body)
			if resp.StatusCode != http.StatusBadRequest {
				t.Fatalf("setup with opt-in while locked = %d %s; want 400", resp.StatusCode, readBody(resp))
			}
			var users, sites int
			_ = fx.pool.QueryRow(ctx, `SELECT count(*) FROM "user" WHERE username = $1`, fx.adminUsername).Scan(&users)
			_ = fx.pool.QueryRow(ctx, `SELECT count(*) FROM system_config WHERE key = 'site'`).Scan(&sites)
			if users != 0 || sites != 0 || storedConsent(t, fx) != "" {
				t.Fatalf("a refused setup wrote: users %d, site rows %d, consent %q", users, sites, storedConsent(t, fx))
			}
			status := fx.call(t, http.MethodGet, "/setup/status", nil)
			var st openapi.SetupStatus
			mustDecode(t, status, &st)
			if !st.NeedsSetup {
				t.Fatal("a refused setup completed setup")
			}
		})
	})
	t.Run("setup without the opt-in still works", func(t *testing.T) {
		withFixture(t, func(ctx context.Context, fx *fixture) {
			installUpdateCheckHandler(t, fx, true)
			resp := fx.call(t, http.MethodPost, "/setup/complete", setupBody(fx))
			if resp.StatusCode != http.StatusCreated {
				t.Fatalf("setup while locked without opt-in = %d %s", resp.StatusCode, readBody(resp))
			}
			if row := storedConsent(t, fx); row != "" {
				t.Fatalf("stored consent = %q; want absent", row)
			}
		})
	})
}
