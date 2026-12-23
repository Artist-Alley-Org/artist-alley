// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

package sysconfig_test

import (
	"context"
	"errors"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/sysconfig"
)

// Database proof of the update check storage contract (#1518, ADR
// 0107): consent fails closed, the UTC day is claimed once for the
// whole install (across pools, goroutines and restarts) and only with
// consent, and the answer record merges without touching other fields.

var (
	ucDay1 = time.Date(2026, 12, 6, 9, 30, 0, 0, time.UTC)
	ucDay2 = ucDay1.Add(24 * time.Hour)
)

// withUpdateCheckStore opens a pool on the disposable test database and
// clears both update check keys before and after the test.
func withUpdateCheckStore(t *testing.T) (*pgxpool.Pool, *sysconfig.Store) {
	t.Helper()
	pwd := os.Getenv("AA_DB_PASSWORD")
	if pwd == "" {
		t.Skip("AA_DB_PASSWORD not set; sysconfig update check integration test skipped")
	}
	pool := openPool(t, pwd)
	t.Cleanup(pool.Close)
	clean := func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM system_config WHERE key IN ($1, $2)`,
			sysconfig.KeyUpdateCheck, sysconfig.KeyUpdateCheckState)
	}
	clean()
	t.Cleanup(clean)
	return pool, sysconfig.NewStore(pool)
}

func stateRows(t *testing.T, pool *pgxpool.Pool) int {
	t.Helper()
	var n int
	if err := pool.QueryRow(t.Context(), `SELECT count(*) FROM system_config WHERE key = $1`,
		sysconfig.KeyUpdateCheckState).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestUpdateCheckConsent_AbsentAndMalformedFailClosed(t *testing.T) {
	pool, store := withUpdateCheckStore(t)
	ctx := t.Context()

	if on, err := store.UpdateCheckEnabled(ctx); err != nil || on {
		t.Fatalf("absent consent: UpdateCheckEnabled = %v, %v; want false", on, err)
	}
	if won, err := store.ClaimUpdateCheckDay(ctx, ucDay1); err != nil || won {
		t.Fatalf("absent consent: claim = %v, %v; want false", won, err)
	}
	for _, raw := range []string{
		`{"enabled": "true"}`, `{"enabled": 1}`, `{"enabled": null}`, `{}`,
		`{"Enabled": true}`, `true`, `[true]`, `"enabled"`,
	} {
		if _, err := pool.Exec(ctx, `INSERT INTO system_config (key, value) VALUES ($1, $2::jsonb)
			ON CONFLICT (key) DO UPDATE SET value = EXCLUDED.value`, sysconfig.KeyUpdateCheck, raw); err != nil {
			t.Fatalf("seed %s: %v", raw, err)
		}
		if on, err := store.UpdateCheckEnabled(ctx); err != nil || on {
			t.Errorf("consent %s: UpdateCheckEnabled = %v, %v; want false", raw, on, err)
		}
		if won, err := store.ClaimUpdateCheckDay(ctx, ucDay1); err != nil || won {
			t.Errorf("consent %s: claim = %v, %v; want false", raw, won, err)
		}
	}
	if n := stateRows(t, pool); n != 0 {
		t.Fatalf("a claim without consent created %d state rows", n)
	}

	if err := store.SetUpdateCheckConsent(ctx, sysconfig.UpdateCheckConsent{Enabled: false}); err != nil {
		t.Fatal(err)
	}
	if on, _ := store.UpdateCheckEnabled(ctx); on {
		t.Fatal("explicit opt-out reads as enabled")
	}
	if err := store.SetUpdateCheckConsent(ctx, sysconfig.UpdateCheckConsent{Enabled: true}); err != nil {
		t.Fatal(err)
	}
	if on, err := store.UpdateCheckEnabled(ctx); err != nil || !on {
		t.Fatalf("consent on: UpdateCheckEnabled = %v, %v; want true", on, err)
	}
}

func TestClaimUpdateCheckDay_OncePerDayAcrossRestarts(t *testing.T) {
	pool, store := withUpdateCheckStore(t)
	ctx := t.Context()
	if err := store.SetUpdateCheckConsent(ctx, sysconfig.UpdateCheckConsent{Enabled: true}); err != nil {
		t.Fatal(err)
	}
	if won, err := store.ClaimUpdateCheckDay(ctx, ucDay1); err != nil || !won {
		t.Fatalf("first claim = %v, %v; want true", won, err)
	}
	if won, _ := store.ClaimUpdateCheckDay(ctx, ucDay1.Add(14*time.Hour)); won {
		t.Fatal("second claim on the same UTC day won")
	}
	// A restart: a new pool and a new Store over the same database.
	restarted := sysconfig.NewStore(openPool(t, os.Getenv("AA_DB_PASSWORD")))
	t.Cleanup(restarted.Pool.Close)
	if won, _ := restarted.ClaimUpdateCheckDay(ctx, ucDay1); won {
		t.Fatal("a restarted node re-claimed the same day")
	}
	if won, err := restarted.ClaimUpdateCheckDay(ctx, ucDay2); err != nil || !won {
		t.Fatalf("next-day claim = %v, %v; want true", won, err)
	}
	// A node whose clock is behind cannot claim an earlier day back.
	if won, _ := store.ClaimUpdateCheckDay(ctx, ucDay1); won {
		t.Fatal("an earlier day was claimed after a later one")
	}
	st, err := store.GetUpdateCheckState(ctx)
	if err != nil || st.LastAttemptDay != "2026-12-07" {
		t.Fatalf("state = %+v, %v; want last_attempt_day 2026-12-07", st, err)
	}
	if n := stateRows(t, pool); n != 1 {
		t.Fatalf("state rows = %d; want 1", n)
	}
}

func TestClaimUpdateCheckDay_ConcurrentNodesClaimOnce(t *testing.T) {
	_, store := withUpdateCheckStore(t)
	ctx := t.Context()
	if err := store.SetUpdateCheckConsent(ctx, sysconfig.UpdateCheckConsent{Enabled: true}); err != nil {
		t.Fatal(err)
	}
	// Two independent pools stand in for two application nodes.
	other := sysconfig.NewStore(openPool(t, os.Getenv("AA_DB_PASSWORD")))
	t.Cleanup(other.Pool.Close)
	nodes := []*sysconfig.Store{store, other}

	for _, day := range []time.Time{ucDay1, ucDay2} {
		const perNode = 16
		var (
			wg    sync.WaitGroup
			mu    sync.Mutex
			wins  int
			errs  []error
			start = make(chan struct{})
		)
		for _, n := range nodes {
			for range perNode {
				wg.Add(1)
				go func(s *sysconfig.Store) {
					defer wg.Done()
					<-start
					won, err := s.ClaimUpdateCheckDay(ctx, day)
					mu.Lock()
					defer mu.Unlock()
					if err != nil {
						errs = append(errs, err)
					}
					if won {
						wins++
					}
				}(n)
			}
		}
		close(start)
		wg.Wait()
		if len(errs) != 0 {
			t.Fatalf("%s: claim errors: %v", day.Format(time.DateOnly), errs)
		}
		if wins != 1 {
			t.Fatalf("%s: %d of %d concurrent claims won; want exactly 1", day.Format(time.DateOnly), wins, perNode*len(nodes))
		}
	}
}

func TestClaimUpdateCheckDay_OptOutObservedLive(t *testing.T) {
	_, store := withUpdateCheckStore(t)
	ctx := t.Context()
	if err := store.SetUpdateCheckConsent(ctx, sysconfig.UpdateCheckConsent{Enabled: true}); err != nil {
		t.Fatal(err)
	}
	if won, _ := store.ClaimUpdateCheckDay(ctx, ucDay1); !won {
		t.Fatal("first claim lost")
	}
	if err := store.SetUpdateCheckConsent(ctx, sysconfig.UpdateCheckConsent{Enabled: false}); err != nil {
		t.Fatal(err)
	}
	if won, err := store.ClaimUpdateCheckDay(ctx, ucDay2); err != nil || won {
		t.Fatalf("claim after opt-out = %v, %v; want false", won, err)
	}
	err := store.RecordUpdateCheckResult(ctx, ucDay1, "v0.13.0", "https://artist-alley.org/releases/v0.13.0", ucDay1)
	if !errors.Is(err, sysconfig.ErrUpdateCheckNotRecorded) {
		t.Fatalf("record after opt-out = %v; want ErrUpdateCheckNotRecorded", err)
	}
	st, _ := store.GetUpdateCheckState(ctx)
	if st.LastAttemptDay != "2026-12-06" || st.LatestVersion != "" {
		t.Fatalf("state after opt-out = %+v", st)
	}
}

func TestRecordUpdateCheckResult_MergesWithoutTouchingOtherFields(t *testing.T) {
	pool, store := withUpdateCheckStore(t)
	ctx := t.Context()
	if err := store.SetUpdateCheckConsent(ctx, sysconfig.UpdateCheckConsent{Enabled: true}); err != nil {
		t.Fatal(err)
	}
	// Nothing claimed yet: nothing to record into.
	if err := store.RecordUpdateCheckResult(ctx, ucDay1, "v0.13.0", "https://artist-alley.org/r", ucDay1); !errors.Is(err, sysconfig.ErrUpdateCheckNotRecorded) {
		t.Fatalf("record before any claim = %v; want ErrUpdateCheckNotRecorded", err)
	}
	if won, _ := store.ClaimUpdateCheckDay(ctx, ucDay1); !won {
		t.Fatal("claim lost")
	}
	// A field a later slice writes (the admin's dismissed version) must
	// survive both the answer record and the next day's claim.
	if _, err := pool.Exec(ctx, `UPDATE system_config SET value = value || '{"dismissed_version":"v0.12.5"}'::jsonb WHERE key = $1`,
		sysconfig.KeyUpdateCheckState); err != nil {
		t.Fatal(err)
	}
	if err := store.RecordUpdateCheckResult(ctx, ucDay1, "v0.13.0", "https://artist-alley.org/releases/v0.13.0", ucDay1); err != nil {
		t.Fatalf("record: %v", err)
	}
	if won, _ := store.ClaimUpdateCheckDay(ctx, ucDay2); !won {
		t.Fatal("next-day claim lost")
	}
	var lastDay, latest, notes, checkedAt, dismissed string
	if err := pool.QueryRow(ctx, `SELECT value->>'last_attempt_day', value->>'latest_version',
		value->>'release_notes_url', value->>'checked_at', value->>'dismissed_version'
		FROM system_config WHERE key = $1`, sysconfig.KeyUpdateCheckState).
		Scan(&lastDay, &latest, &notes, &checkedAt, &dismissed); err != nil {
		t.Fatal(err)
	}
	if lastDay != "2026-12-07" || latest != "v0.13.0" || notes != "https://artist-alley.org/releases/v0.13.0" ||
		checkedAt != "2026-12-06T09:30:00Z" || dismissed != "v0.12.5" {
		t.Fatalf("state = day %q latest %q notes %q checked %q dismissed %q", lastDay, latest, notes, checkedAt, dismissed)
	}
}

// TestRecordUpdateCheckResult_PriorDayCannotOverwriteNewerDay: a worker
// claimed 2026-12-06 and its answer is late; meanwhile another worker
// claimed 2026-12-07 and recorded a newer answer. The late 2026-12-06
// answer must be refused atomically, leaving the newer day's state, its
// day marker and unrelated fields exactly as they were.
func TestRecordUpdateCheckResult_PriorDayCannotOverwriteNewerDay(t *testing.T) {
	pool, store := withUpdateCheckStore(t)
	ctx := t.Context()
	if err := store.SetUpdateCheckConsent(ctx, sysconfig.UpdateCheckConsent{Enabled: true}); err != nil {
		t.Fatal(err)
	}
	if won, _ := store.ClaimUpdateCheckDay(ctx, ucDay1); !won {
		t.Fatal("day 1 claim lost")
	}
	// A second node (its own pool) owns the new day.
	other := sysconfig.NewStore(openPool(t, os.Getenv("AA_DB_PASSWORD")))
	t.Cleanup(other.Pool.Close)
	if won, _ := other.ClaimUpdateCheckDay(ctx, ucDay2); !won {
		t.Fatal("day 2 claim lost")
	}
	if _, err := pool.Exec(ctx, `UPDATE system_config SET value = value || '{"dismissed_version":"v0.12.5"}'::jsonb WHERE key = $1`,
		sysconfig.KeyUpdateCheckState); err != nil {
		t.Fatal(err)
	}
	if err := other.RecordUpdateCheckResult(ctx, ucDay2, "v0.14.0", "https://artist-alley.org/releases/v0.14.0", ucDay2); err != nil {
		t.Fatalf("day 2 record: %v", err)
	}
	before := stateJSON(t, pool)

	// The late answer to the day 1 request.
	err := store.RecordUpdateCheckResult(ctx, ucDay1, "v0.13.0", "https://artist-alley.org/releases/v0.13.0", ucDay2.Add(time.Minute))
	if !errors.Is(err, sysconfig.ErrUpdateCheckNotRecorded) {
		t.Fatalf("late day 1 record = %v; want ErrUpdateCheckNotRecorded", err)
	}
	if after := stateJSON(t, pool); after != before {
		t.Fatalf("a prior-day answer changed newer state:\nbefore %s\nafter  %s", before, after)
	}
	st, err := store.GetUpdateCheckState(ctx)
	if err != nil || st.LastAttemptDay != "2026-12-07" || st.LatestVersion != "v0.14.0" ||
		st.ReleaseNotesURL != "https://artist-alley.org/releases/v0.14.0" {
		t.Fatalf("state = %+v, %v; want the 2026-12-07 answer", st, err)
	}
	// A record for a day that was never claimed is refused too.
	if err := store.RecordUpdateCheckResult(ctx, ucDay2.Add(24*time.Hour), "v0.15.0", "https://artist-alley.org/r", ucDay2); !errors.Is(err, sysconfig.ErrUpdateCheckNotRecorded) {
		t.Fatalf("unclaimed-day record = %v; want ErrUpdateCheckNotRecorded", err)
	}
}

func stateJSON(t *testing.T, pool *pgxpool.Pool) string {
	t.Helper()
	var v string
	if err := pool.QueryRow(t.Context(), `SELECT value::text FROM system_config WHERE key = $1`,
		sysconfig.KeyUpdateCheckState).Scan(&v); err != nil {
		t.Fatal(err)
	}
	return v
}

// seedUpdateCheckAnswer claims day and records a validated answer through
// the same store calls the checker uses.
func seedUpdateCheckAnswer(t *testing.T, store *sysconfig.Store, day time.Time, latest, notes string) {
	t.Helper()
	ctx := t.Context()
	if won, err := store.ClaimUpdateCheckDay(ctx, day); err != nil || !won {
		t.Fatalf("claim %s = %v, %v", day.Format(time.DateOnly), won, err)
	}
	if err := store.RecordUpdateCheckResult(ctx, day, latest, notes, day); err != nil {
		t.Fatalf("record %s: %v", latest, err)
	}
}

// TestDismissUpdateCheckVersion_BindsToLatestAndMergesOnlyTheDismissal:
// a dismissal is recorded only for the stored latest release, and it
// leaves the claimed day, the answer and unrelated fields untouched.
func TestDismissUpdateCheckVersion_BindsToLatestAndMergesOnlyTheDismissal(t *testing.T) {
	pool, store := withUpdateCheckStore(t)
	ctx := t.Context()
	if ok, err := store.DismissUpdateCheckVersion(ctx, "v0.13.0"); err != nil || ok {
		t.Fatalf("dismiss with no state = %v, %v; want false", ok, err)
	}
	if err := store.SetUpdateCheckConsent(ctx, sysconfig.UpdateCheckConsent{Enabled: true}); err != nil {
		t.Fatal(err)
	}
	seedUpdateCheckAnswer(t, store, ucDay1, "v0.13.0", "https://artist-alley.org/releases/v0.13.0")
	if _, err := pool.Exec(ctx, `UPDATE system_config SET value = value || '{"unrelated":"kept"}'::jsonb WHERE key = $1`,
		sysconfig.KeyUpdateCheckState); err != nil {
		t.Fatal(err)
	}
	before := stateJSON(t, pool)

	for _, v := range []string{"v0.12.0", "v0.14.0", ""} {
		if ok, err := store.DismissUpdateCheckVersion(ctx, v); err != nil || ok {
			t.Fatalf("dismiss %q (not the stored latest) = %v, %v; want false", v, ok, err)
		}
	}
	if after := stateJSON(t, pool); after != before {
		t.Fatalf("a refused dismissal changed state:\nbefore %s\nafter  %s", before, after)
	}

	if ok, err := store.DismissUpdateCheckVersion(ctx, "v0.13.0"); err != nil || !ok {
		t.Fatalf("dismiss the stored latest = %v, %v; want true", ok, err)
	}
	var day, latest, notes, checked, dismissed, unrelated string
	if err := pool.QueryRow(ctx, `SELECT value->>'last_attempt_day', value->>'latest_version', value->>'release_notes_url',
		value->>'checked_at', value->>'dismissed_version', value->>'unrelated' FROM system_config WHERE key = $1`,
		sysconfig.KeyUpdateCheckState).Scan(&day, &latest, &notes, &checked, &dismissed, &unrelated); err != nil {
		t.Fatal(err)
	}
	if day != "2026-12-06" || latest != "v0.13.0" || notes != "https://artist-alley.org/releases/v0.13.0" ||
		checked != "2026-12-06T09:30:00Z" || dismissed != "v0.13.0" || unrelated != "kept" {
		t.Fatalf("state after dismissal = day %q latest %q notes %q checked %q dismissed %q unrelated %q",
			day, latest, notes, checked, dismissed, unrelated)
	}
}

// TestDismissUpdateCheckVersion_LateDismissalCannotHideNewerAnswer: an
// admin dismisses v0.13.0 after the checker has already recorded
// v0.14.0. The dismissal is refused and the newer answer stays visible.
// And a dismissal of v0.13.0 made in time does not hide a later v0.14.0.
func TestDismissUpdateCheckVersion_LateDismissalCannotHideNewerAnswer(t *testing.T) {
	pool, store := withUpdateCheckStore(t)
	ctx := t.Context()
	if err := store.SetUpdateCheckConsent(ctx, sysconfig.UpdateCheckConsent{Enabled: true}); err != nil {
		t.Fatal(err)
	}
	seedUpdateCheckAnswer(t, store, ucDay1, "v0.13.0", "https://artist-alley.org/releases/v0.13.0")
	seedUpdateCheckAnswer(t, store, ucDay2, "v0.14.0", "https://artist-alley.org/releases/v0.14.0")
	before := stateJSON(t, pool)
	if ok, err := store.DismissUpdateCheckVersion(ctx, "v0.13.0"); err != nil || ok {
		t.Fatalf("late dismissal = %v, %v; want false", ok, err)
	}
	if after := stateJSON(t, pool); after != before {
		t.Fatalf("a late dismissal changed state:\nbefore %s\nafter  %s", before, after)
	}

	// In-time dismissal, then a newer answer: the dismissal stays bound
	// to the old release and the new answer is recorded beside it.
	if ok, _ := store.DismissUpdateCheckVersion(ctx, "v0.14.0"); !ok {
		t.Fatal("in-time dismissal refused")
	}
	seedUpdateCheckAnswer(t, store, ucDay2.Add(24*time.Hour), "v0.15.0", "https://artist-alley.org/releases/v0.15.0")
	st, err := store.GetUpdateCheckState(ctx)
	if err != nil || st.LatestVersion != "v0.15.0" || st.DismissedVersion != "v0.14.0" || st.LastAttemptDay != "2026-12-08" {
		t.Fatalf("state = %+v, %v; want latest v0.15.0 with v0.14.0 still the dismissed one", st, err)
	}
}

// TestSetUpdateCheckConsentTx_OnlyLandsWithTheCommit: setup writes the
// opt-in inside its transaction, so a rollback leaves consent absent.
func TestSetUpdateCheckConsentTx_OnlyLandsWithTheCommit(t *testing.T) {
	pool, store := withUpdateCheckStore(t)
	ctx := t.Context()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SetUpdateCheckConsentTx(ctx, tx, sysconfig.UpdateCheckConsent{Enabled: true}); err != nil {
		t.Fatal(err)
	}
	if err := tx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if on, _ := store.UpdateCheckEnabled(ctx); on {
		t.Fatal("a rolled-back setup left consent on")
	}
	tx, err = pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SetUpdateCheckConsentTx(ctx, tx, sysconfig.UpdateCheckConsent{Enabled: true}); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if on, err := store.UpdateCheckEnabled(ctx); err != nil || !on {
		t.Fatalf("committed consent = %v, %v; want true", on, err)
	}
}
