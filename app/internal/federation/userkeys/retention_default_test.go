// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// #1581, ADR 0049 Decision 4, ADR 0105 O7 (owner ruling 2026-12-14): a
// rotation through the real admin handlers retains the previous key for
// the 7-day default unless federation.user_keys.retained_until_days holds
// a positive whole number of days; the response reports the window the
// rotation stored; and a key retained earlier keeps its stored
// retained_until. Real Postgres; skips without AA_DB_PASSWORD.

package userkeys_test

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/auth"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/userkeys"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/openapi"
)

// retentionSetting sets (or, for nil, removes) the shared system_config
// row for the retention window for the rest of the test, and restores
// the row exactly as it was when the test ends: absent stays absent, and
// an existing row gets back both its JSON value and its updated_at. A
// read error other than absence fails the setup, and a failed cleanup
// step or a restored row that differs fails the test. Cases using it run
// serially (no t.Parallel): the row is shared by the whole database.
func retentionSetting(t *testing.T, ctx context.Context, pool *pgxpool.Pool, value *string) {
	t.Helper()
	key := userkeys.RetentionDaysSysconfigKey
	var priorValue string
	var priorUpdated time.Time
	had := true
	err := pool.QueryRow(ctx, `SELECT value::text, updated_at FROM system_config WHERE key = $1`, key).Scan(&priorValue, &priorUpdated)
	if errors.Is(err, pgx.ErrNoRows) {
		had = false
	} else if err != nil {
		t.Fatalf("read %s before the test: %v", key, err)
	}
	t.Cleanup(func() {
		c := context.Background()
		if _, err := pool.Exec(c, `DELETE FROM system_config WHERE key = $1`, key); err != nil {
			t.Errorf("cleanup: remove %s: %v", key, err)
			return
		}
		if had {
			if _, err := pool.Exec(c, `INSERT INTO system_config (key, value, updated_at) VALUES ($1, $2::jsonb, $3)`, key, priorValue, priorUpdated); err != nil {
				t.Errorf("cleanup: restore %s: %v", key, err)
				return
			}
		}
		var v string
		var u time.Time
		err := pool.QueryRow(c, `SELECT value::text, updated_at FROM system_config WHERE key = $1`, key).Scan(&v, &u)
		switch {
		case !had && !errors.Is(err, pgx.ErrNoRows):
			t.Errorf("cleanup: %s should be absent again: value %q (%v)", key, v, err)
		case had && (err != nil || v != priorValue || !u.Equal(priorUpdated)):
			t.Errorf("cleanup: %s restored as %q at %s (%v); want %q at %s", key, v, u, err, priorValue, priorUpdated)
		}
	})
	if _, err := pool.Exec(ctx, `DELETE FROM system_config WHERE key = $1`, key); err != nil {
		t.Fatalf("clear %s: %v", key, err)
	}
	if value != nil {
		if _, err := pool.Exec(ctx, `INSERT INTO system_config (key, value) VALUES ($1, $2::jsonb)`, key, *value); err != nil {
			t.Fatalf("set %s to %s: %v", key, *value, err)
		}
	}
}

// storedWindow is how long the demoted key version of ref is retained,
// as stored: retained_until minus the rotated_at the same statement wrote.
func storedWindow(t *testing.T, ctx context.Context, pool *pgxpool.Pool, ref int64, version int32) (time.Duration, time.Time) {
	t.Helper()
	var micros int64
	var until time.Time
	var current bool
	if err := pool.QueryRow(ctx, `SELECT (EXTRACT(EPOCH FROM retained_until - rotated_at) * 1000000)::bigint, retained_until, is_current
		  FROM federation_user_keys WHERE user_ref = $1 AND version = $2`, ref, version).Scan(&micros, &until, &current); err != nil {
		t.Fatalf("v%d of %d: %v", version, ref, err)
	}
	if current {
		t.Fatalf("v%d of %d is still current", version, ref)
	}
	return time.Duration(micros) * time.Microsecond, until
}

func days(n int) time.Duration { return time.Duration(n) * 24 * time.Hour }

// reported is the response's retained_until_days for a failure message.
func reported(p *int32) any {
	if p == nil {
		return "absent"
	}
	return *p
}

func selfRotate(t *testing.T, ctx context.Context, h *userkeys.AdminHandler, ref int64) openapi.UserKeyRotationResult {
	t.Helper()
	resp, err := h.RotateOwnFederationKeys(auth.WithIdentity(ctx, &auth.Identity{UserRef: ref, Username: "retention-self"}),
		openapi.RotateOwnFederationKeysRequestObject{})
	ok, isOK := resp.(openapi.RotateOwnFederationKeys200JSONResponse)
	if err != nil || !isOK {
		t.Fatalf("self-rotation of %d: %T %v", ref, resp, err)
	}
	return openapi.UserKeyRotationResult(ok)
}

// The default is 7 days, stored exactly and reported, on both rotation
// endpoints; a positive whole-number setting overrides it; a setting
// that is not a positive whole number falls back to 7 days.
func TestRotation_RetentionDefaultOverrideAndInvalidSetting(t *testing.T) {
	initAtrestOnce(t)
	pool := openPool(t)
	t.Cleanup(pool.Close)
	ctx := context.Background()
	h := userkeys.NewAdminHandler(pool, nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if userkeys.DefaultRetentionDays != 7 {
		t.Fatalf("DefaultRetentionDays %d; want 7", userkeys.DefaultRetentionDays)
	}
	str := func(s string) *string { return &s }
	for _, c := range []struct {
		name    string
		setting *string
		want    int
	}{
		{"no setting", nil, 7},
		{"a positive override", str(`14`), 14},
		{"a one-day override", str(`1`), 1},
		{"zero", str(`0`), 7},
		{"negative", str(`-3`), 7},
		{"a string", str(`"14"`), 7},
		{"a fraction", str(`7.5`), 7},
		{"JSON null", str(`null`), 7},
		{"an object", str(`{}`), 7},
	} {
		t.Run(c.name, func(t *testing.T) {
			retentionSetting(t, ctx, pool, c.setting)
			ref, _ := userWithKey(t, ctx, pool)
			res := selfRotate(t, ctx, h, ref)
			if res.RetainedUntilDays == nil || int(*res.RetainedUntilDays) != c.want || res.NewVersion != 2 {
				t.Fatalf("response: version %d, retained_until_days %v; want 2, %d", res.NewVersion, reported(res.RetainedUntilDays), c.want)
			}
			if got, _ := storedWindow(t, ctx, pool, ref, 1); got != days(c.want) {
				t.Fatalf("stored window %s; want exactly %s", got, days(c.want))
			}
		})
	}
	t.Run("admin rotation, no setting", func(t *testing.T) {
		retentionSetting(t, ctx, pool, nil)
		ref, _ := userWithKey(t, ctx, pool)
		admin := fixtureUser(t, ctx, pool)
		resp, err := h.RotateUserFederationKeysAsAdmin(
			auth.WithIdentity(ctx, &auth.Identity{UserRef: admin, Username: "retention-admin", Capabilities: []string{"system.admin"}}),
			openapi.RotateUserFederationKeysAsAdminRequestObject{Ref: ref})
		ok, isOK := resp.(openapi.RotateUserFederationKeysAsAdmin200JSONResponse)
		if err != nil || !isOK {
			t.Fatalf("admin rotation: %T %v", resp, err)
		}
		if ok.RetainedUntilDays == nil || *ok.RetainedUntilDays != 7 {
			t.Fatalf("admin response retained_until_days %v; want 7", reported(ok.RetainedUntilDays))
		}
		if got, _ := storedWindow(t, ctx, pool, ref, 1); got != days(7) {
			t.Fatalf("stored window %s; want exactly 7 days", got)
		}
	})
}

// A key retained before the default changed keeps its stored expiry: a
// later rotation under the 7-day default retains the newly demoted key
// for 7 days and leaves the earlier key's 30-day retained_until as it was.
func TestRotation_EarlierRetainedExpiryUnchanged(t *testing.T) {
	initAtrestOnce(t)
	pool := openPool(t)
	t.Cleanup(pool.Close)
	ctx := context.Background()
	h := userkeys.NewAdminHandler(pool, nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
	retentionSetting(t, ctx, pool, nil)
	ref, _ := userWithKey(t, ctx, pool)
	// The earlier default: v1 retained for 30 days.
	if _, err := userkeys.RotateForUser(ctx, pool, ref, ref, 30, nil); err != nil {
		t.Fatal(err)
	}
	w1, until1 := storedWindow(t, ctx, pool, ref, 1)
	if w1 != days(30) {
		t.Fatalf("v1 window %s; want 30 days", w1)
	}
	res := selfRotate(t, ctx, h, ref)
	if res.NewVersion != 3 || res.RetainedUntilDays == nil || *res.RetainedUntilDays != 7 {
		t.Fatalf("response: version %d, retained_until_days %v; want 3, 7", res.NewVersion, reported(res.RetainedUntilDays))
	}
	if w2, _ := storedWindow(t, ctx, pool, ref, 2); w2 != days(7) {
		t.Fatalf("v2 window %s; want exactly 7 days", w2)
	}
	if w1b, until1b := storedWindow(t, ctx, pool, ref, 1); w1b != days(30) || !until1b.Equal(until1) {
		t.Fatalf("v1 after the later rotation: window %s until %s; want 30 days until %s (unchanged)", w1b, until1b, until1)
	}
}

// retentionSetting leaves an existing setting row exactly as it found
// it: a case that sets another value, and a case that removes the row,
// each end with the row's JSON value and updated_at restored.
func TestRotation_RetentionSettingFixtureRestoresARow(t *testing.T) {
	pool := openPool(t)
	t.Cleanup(pool.Close)
	ctx := context.Background()
	str := func(s string) *string { return &s }
	// The outer fixture owns whatever row the database held; inside it a
	// known row is planted and must survive the inner cases untouched.
	retentionSetting(t, ctx, pool, nil)
	planted := time.Date(2026, 1, 2, 3, 4, 5, 678000, time.UTC)
	if _, err := pool.Exec(ctx, `INSERT INTO system_config (key, value, updated_at) VALUES ($1, '21'::jsonb, $2)`,
		userkeys.RetentionDaysSysconfigKey, planted); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name  string
		value *string
	}{{"set another value", str(`3`)}, {"remove the row", nil}} {
		t.Run(c.name, func(t *testing.T) { retentionSetting(t, ctx, pool, c.value) })
		var v string
		var u time.Time
		if err := pool.QueryRow(ctx, `SELECT value::text, updated_at FROM system_config WHERE key = $1`,
			userkeys.RetentionDaysSysconfigKey).Scan(&v, &u); err != nil || v != "21" || !u.Equal(planted) {
			t.Fatalf("after %q: row %q at %s (%v); want 21 at %s", c.name, v, u, err, planted)
		}
	}
	if _, err := pool.Exec(ctx, `DELETE FROM system_config WHERE key = $1`, userkeys.RetentionDaysSysconfigKey); err != nil {
		t.Fatal(err)
	}
}
