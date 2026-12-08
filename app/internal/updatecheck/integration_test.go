// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

package updatecheck_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/sysconfig"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/testdb"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/updatecheck"
)

// End-to-end proof on the real store: checkers on separate pools
// (separate nodes) share one database and one loopback TLS receiver,
// and the receiver counts what actually arrived.

const okAnswer = `{"latest_version":"v0.13.0","release_notes_url":"https://github.com/Artist-Alley-Org/artist-alley/releases/tag/v0.13.0"}`

func envOr(key, def string) string {
	if v, ok := os.LookupEnv(key); ok && v != "" {
		return v
	}
	return def
}

func openPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	pwd := os.Getenv("AA_DB_PASSWORD")
	if pwd == "" {
		t.Skip("AA_DB_PASSWORD not set; update check integration test skipped")
	}
	dsn := "host=" + envOr("AA_DB_HOST", "postgres") + " port=" + envOr("AA_DB_PORT", "5432") +
		" user=" + envOr("AA_DB_USER", "artist_alley") + " dbname=" + testdb.Name(t) +
		" sslmode=disable password=" + pwd
	pool, err := pgxpool.New(t.Context(), dsn)
	if err != nil {
		t.Fatalf("pool: %v", err)
	}
	if err := pool.Ping(t.Context()); err != nil {
		pool.Close()
		t.Fatalf("ping: %v", err)
	}
	t.Cleanup(pool.Close)
	return pool
}

// freshStore clears both update check keys and returns a store.
func freshStore(t *testing.T) *sysconfig.Store {
	t.Helper()
	pool := openPool(t)
	clean := func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM system_config WHERE key IN ($1, $2)`,
			sysconfig.KeyUpdateCheck, sysconfig.KeyUpdateCheckState)
	}
	clean()
	t.Cleanup(clean)
	return sysconfig.NewStore(pool)
}

type countingReceiver struct {
	*httptest.Server
	hits atomic.Int64
}

func newCountingReceiver(t *testing.T, status int) *countingReceiver {
	t.Helper()
	r := &countingReceiver{}
	r.Server = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		_, _ = io.Copy(io.Discard, req.Body)
		r.hits.Add(1)
		if status != http.StatusOK {
			w.WriteHeader(status)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, okAnswer)
	}))
	t.Cleanup(r.Close)
	return r
}

type clock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *clock) Now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.now }
func (c *clock) add(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

func newClock() *clock { return &clock{now: time.Date(2026, 12, 6, 9, 30, 0, 0, time.UTC)} }

func checker(t *testing.T, r *countingReceiver, st *sysconfig.Store, clk *clock) *updatecheck.Checker {
	t.Helper()
	c, err := updatecheck.New(updatecheck.Options{
		Version: "v0.12.0", Endpoint: r.URL + "/v1/check", Transport: r.Client().Transport,
		Store: st, Now: clk.Now, Timeout: 2 * time.Second,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return c
}

func TestIntegration_DefaultOffSendsNothing(t *testing.T) {
	st := freshStore(t)
	r := newCountingReceiver(t, http.StatusOK)
	c := checker(t, r, st, newClock())
	if out, err := c.Attempt(t.Context()); err != nil || out != updatecheck.OutcomeNoConsent {
		t.Fatalf("Attempt = %v, %v; want no_consent", out, err)
	}
	if r.hits.Load() != 0 {
		t.Fatalf("receiver saw %d requests; want 0", r.hits.Load())
	}
}

func TestIntegration_LockedNeverSendsDespiteStoredConsent(t *testing.T) {
	st := freshStore(t)
	if err := st.SetUpdateCheckConsent(t.Context(), sysconfig.UpdateCheckConsent{Enabled: true}); err != nil {
		t.Fatal(err)
	}
	r := newCountingReceiver(t, http.StatusOK)
	c, err := updatecheck.New(updatecheck.Options{Locked: true, Version: "v0.12.0",
		Endpoint: r.URL + "/v1/check", Transport: r.Client().Transport, Store: st})
	if !errors.Is(err, updatecheck.ErrLocked) || c != nil {
		t.Fatalf("New(Locked) = %v, %v; want ErrLocked", c, err)
	}
	if r.hits.Load() != 0 {
		t.Fatalf("receiver saw %d requests; want 0", r.hits.Load())
	}
	if s, _ := st.GetUpdateCheckState(t.Context()); s.LastAttemptDay != "" {
		t.Fatalf("a locked install claimed a day: %+v", s)
	}
}

func TestIntegration_ConcurrentNodesSendOnce(t *testing.T) {
	st := freshStore(t)
	if err := st.SetUpdateCheckConsent(t.Context(), sysconfig.UpdateCheckConsent{Enabled: true}); err != nil {
		t.Fatal(err)
	}
	other := sysconfig.NewStore(openPool(t))
	r := newCountingReceiver(t, http.StatusOK)
	clk := newClock()
	nodes := []*updatecheck.Checker{checker(t, r, st, clk), checker(t, r, other, clk)}

	const perNode = 8
	var (
		wg      sync.WaitGroup
		mu      sync.Mutex
		outs    = map[updatecheck.Outcome]int{}
		errs    []error
		release = make(chan struct{})
	)
	for _, c := range nodes {
		for range perNode {
			wg.Add(1)
			go func(c *updatecheck.Checker) {
				defer wg.Done()
				<-release
				out, err := c.Attempt(t.Context())
				mu.Lock()
				defer mu.Unlock()
				if err != nil {
					errs = append(errs, err)
				}
				outs[out]++
			}(c)
		}
	}
	close(release)
	wg.Wait()
	if len(errs) != 0 {
		t.Fatalf("errors: %v", errs)
	}
	if outs[updatecheck.OutcomeChecked] != 1 || outs[updatecheck.OutcomeAlreadyAttempted] != perNode*len(nodes)-1 {
		t.Fatalf("outcomes = %v; want 1 checked, the rest already_attempted", outs)
	}
	if r.hits.Load() != 1 {
		t.Fatalf("receiver saw %d requests; want exactly 1", r.hits.Load())
	}
	s, err := st.GetUpdateCheckState(t.Context())
	if err != nil || s.LastAttemptDay != "2026-12-06" || s.LatestVersion != "v0.13.0" {
		t.Fatalf("state = %+v, %v", s, err)
	}
}

func TestIntegration_FailedAttemptIsNotRetriedAfterRestart(t *testing.T) {
	st := freshStore(t)
	if err := st.SetUpdateCheckConsent(t.Context(), sysconfig.UpdateCheckConsent{Enabled: true}); err != nil {
		t.Fatal(err)
	}
	failing := newCountingReceiver(t, http.StatusServiceUnavailable)
	clk := newClock()
	if out, err := checker(t, failing, st, clk).Attempt(t.Context()); err != nil || out != updatecheck.OutcomeFailed {
		t.Fatalf("Attempt = %v, %v; want failed", out, err)
	}
	// Restart: a new pool, store and checker, the same UTC day, and a
	// receiver that would now answer.
	healthy := newCountingReceiver(t, http.StatusOK)
	restarted := checker(t, healthy, sysconfig.NewStore(openPool(t)), clk)
	if out, err := restarted.Attempt(t.Context()); err != nil || out != updatecheck.OutcomeAlreadyAttempted {
		t.Fatalf("after restart = %v, %v; want already_attempted", out, err)
	}
	if failing.hits.Load() != 1 || healthy.hits.Load() != 0 {
		t.Fatalf("requests: failing %d, healthy %d; want 1, 0", failing.hits.Load(), healthy.hits.Load())
	}
	if s, _ := st.GetUpdateCheckState(t.Context()); s.LatestVersion != "" {
		t.Fatalf("a failed attempt stored an answer: %+v", s)
	}
	clk.add(24 * time.Hour)
	if out, err := restarted.Attempt(t.Context()); err != nil || out != updatecheck.OutcomeChecked {
		t.Fatalf("next day = %v, %v; want checked", out, err)
	}
	if healthy.hits.Load() != 1 {
		t.Fatalf("healthy receiver saw %d requests; want 1", healthy.hits.Load())
	}
}

func TestIntegration_OptOutTakesEffectWithoutRestart(t *testing.T) {
	st := freshStore(t)
	if err := st.SetUpdateCheckConsent(t.Context(), sysconfig.UpdateCheckConsent{Enabled: true}); err != nil {
		t.Fatal(err)
	}
	r := newCountingReceiver(t, http.StatusOK)
	clk := newClock()
	c := checker(t, r, st, clk)
	if out, _ := c.Attempt(t.Context()); out != updatecheck.OutcomeChecked {
		t.Fatalf("first = %v", out)
	}
	// The admin opts out through another node's store.
	other := sysconfig.NewStore(openPool(t))
	if err := other.SetUpdateCheckConsent(t.Context(), sysconfig.UpdateCheckConsent{Enabled: false}); err != nil {
		t.Fatal(err)
	}
	clk.add(24 * time.Hour)
	if out, err := c.Attempt(t.Context()); err != nil || out != updatecheck.OutcomeNoConsent {
		t.Fatalf("after opt-out = %v, %v; want no_consent", out, err)
	}
	if r.hits.Load() != 1 {
		t.Fatalf("receiver saw %d requests; want 1", r.hits.Load())
	}
	if s, _ := st.GetUpdateCheckState(t.Context()); s.LastAttemptDay != "2026-12-06" {
		t.Fatalf("state after opt-out = %+v", s)
	}
}

// hookedStore delegates to the real database store and runs a hook once,
// right after the first winning claim, to place a second worker or a
// clock change exactly between the claim and the send decision.
type hookedStore struct {
	*sysconfig.Store
	fired atomic.Bool
	after func()
}

func (h *hookedStore) ClaimUpdateCheckDay(ctx context.Context, day time.Time) (bool, error) {
	won, err := h.Store.ClaimUpdateCheckDay(ctx, day)
	if won && err == nil && h.after != nil && h.fired.CompareAndSwap(false, true) {
		h.after()
	}
	return won, err
}

// TestIntegration_RolloverAfterClaimDefersToTheNewDaysOwner: node A
// claims 2026-12-06 just before midnight in the real database; the clock
// passes midnight and node B claims and checks 2026-12-07 before A's send
// decision. A must send nothing, so the receiver sees only B.
func TestIntegration_RolloverAfterClaimDefersToTheNewDaysOwner(t *testing.T) {
	st := freshStore(t)
	if err := st.SetUpdateCheckConsent(t.Context(), sysconfig.UpdateCheckConsent{Enabled: true}); err != nil {
		t.Fatal(err)
	}
	r := newCountingReceiver(t, http.StatusOK)
	clk := &clock{now: time.Date(2026, 12, 6, 23, 59, 59, 900_000_000, time.UTC)}
	b := checker(t, r, sysconfig.NewStore(openPool(t)), clk)
	var bOut updatecheck.Outcome
	var bErr error
	hs := &hookedStore{Store: st, after: func() {
		clk.add(200 * time.Millisecond)
		bOut, bErr = b.Attempt(t.Context())
	}}
	a, err := updatecheck.New(updatecheck.Options{Version: "v0.12.0", Endpoint: r.URL + "/v1/check",
		Transport: r.Client().Transport, Store: hs, Now: clk.Now, Timeout: 2 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	if out, err := a.Attempt(t.Context()); err != nil || out != updatecheck.OutcomeDayChanged {
		t.Fatalf("node A = %v, %v; want day_changed", out, err)
	}
	if bErr != nil || bOut != updatecheck.OutcomeChecked {
		t.Fatalf("node B = %v, %v; want checked", bOut, bErr)
	}
	if r.hits.Load() != 1 {
		t.Fatalf("receiver saw %d requests; want exactly node B's 1", r.hits.Load())
	}
	if s, _ := st.GetUpdateCheckState(t.Context()); s.LastAttemptDay != "2026-12-07" || s.LatestVersion != "v0.13.0" {
		t.Fatalf("state = %+v; want node B's 2026-12-07 answer", s)
	}
}

// TestIntegration_DelayedPriorDayResponseCannotOverwriteNewerDay: node A
// sends on 2026-12-06 and its answer is held; after midnight node B
// claims, sends and records 2026-12-07 with v0.14.0. A's late v0.13.0
// answer must be discarded by the database, leaving B's state.
//
// Teardown never stalls on the held response: the handler also returns
// when its request ends, and a cleanup registered after the server's
// Close (so it runs first) releases it on every exit. Every wait is
// bounded, and node A finishing before its request reaches the receiver
// is reported as such.
func TestIntegration_DelayedPriorDayResponseCannotOverwriteNewerDay(t *testing.T) {
	st := freshStore(t)
	if err := st.SetUpdateCheckConsent(t.Context(), sysconfig.UpdateCheckConsent{Enabled: true}); err != nil {
		t.Fatal(err)
	}
	const (
		newer    = `{"latest_version":"v0.14.0","release_notes_url":"https://github.com/Artist-Alley-Org/artist-alley/releases/tag/v0.14.0"}`
		newerURL = "https://github.com/Artist-Alley-Org/artist-alley/releases/tag/v0.14.0"
		limit    = 10 * time.Second
	)
	arrivedA := make(chan struct{})
	releaseA := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseA) }) }
	var n atomic.Int64
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		_, _ = io.Copy(io.Discard, req.Body)
		w.Header().Set("Content-Type", "application/json")
		if n.Add(1) == 1 {
			close(arrivedA)
			select {
			case <-releaseA:
			case <-req.Context().Done():
				return
			}
			_, _ = io.WriteString(w, okAnswer) // v0.13.0, the prior day's answer
			return
		}
		_, _ = io.WriteString(w, newer)
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(release) // runs before srv.Close
	r := &countingReceiver{Server: srv}
	clk := &clock{now: time.Date(2026, 12, 6, 23, 59, 59, 0, time.UTC)}
	a := checker(t, r, st, clk)
	b := checker(t, r, sysconfig.NewStore(openPool(t)), clk)

	type result struct {
		out updatecheck.Outcome
		err error
	}
	aDone := make(chan result, 1)
	go func() {
		out, err := a.Attempt(t.Context())
		aDone <- result{out, err}
	}()
	select {
	case <-arrivedA:
	case ra := <-aDone:
		t.Fatalf("node A finished before its request reached the receiver: %v, %v", ra.out, ra.err)
	case <-time.After(limit):
		t.Fatalf("node A's request did not reach the receiver within %v", limit)
	}

	clk.add(2 * time.Second)
	if out, err := b.Attempt(t.Context()); err != nil || out != updatecheck.OutcomeChecked {
		t.Fatalf("node B = %v, %v; want checked", out, err)
	}
	// B's answer is in the database while A's is still held.
	if s, err := st.GetUpdateCheckState(t.Context()); err != nil || s.LastAttemptDay != "2026-12-07" ||
		s.LatestVersion != "v0.14.0" || s.ReleaseNotesURL != newerURL {
		t.Fatalf("state while A is held = %+v, %v; want node B's 2026-12-07 answer", s, err)
	}

	release()
	var ra result
	select {
	case ra = <-aDone:
	case <-time.After(limit):
		t.Fatalf("node A did not finish within %v of its answer being released", limit)
	}
	if ra.err != nil || ra.out != updatecheck.OutcomeNotRecorded {
		t.Fatalf("node A = %v, %v; want not_recorded", ra.out, ra.err)
	}
	s, err := st.GetUpdateCheckState(t.Context())
	if err != nil || s.LastAttemptDay != "2026-12-07" || s.LatestVersion != "v0.14.0" || s.ReleaseNotesURL != newerURL {
		t.Fatalf("state = %+v, %v; want node B's 2026-12-07 answer", s, err)
	}
}
