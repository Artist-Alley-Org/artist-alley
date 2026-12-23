// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// Integration tests for the #1581 stale-lifetime sweep (ADR 0105,
// proposed), against the disposable test database: the switch and its
// lookup, stale versus current rows, chunk, tick and cursor bounds, the
// busy lock, competing sweepers, a writer's row lock, a concurrent display
// update, a lifetime change, a statement timeout, a cancelled chunk and
// the query plan. An internal test so it can read the in-memory cursor.
//
// The sweep walks every actor of the database, so counts are taken
// relative to the actors present when a test starts (remote tests do not
// run in parallel).
//
// Skips when AA_DB_PASSWORD is unset, like the rest of the package.

package remote

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/testdb"
)

func sweepPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	pwd := os.Getenv("AA_DB_PASSWORD")
	if pwd == "" {
		t.Skip("AA_DB_PASSWORD not set; integration test skipped")
	}
	env := func(k, def string) string {
		if v := os.Getenv(k); v != "" {
			return v
		}
		return def
	}
	dsn := "host=" + env("AA_DB_HOST", "postgres") + " port=" + env("AA_DB_PORT", "5432") +
		" user=" + env("AA_DB_USER", "artist_alley") + " dbname=" + testdb.Name(t) +
		" sslmode=disable password=" + pwd
	pool, err := pgxpool.New(t.Context(), dsn)
	if err != nil {
		t.Fatalf("pool: %v", err)
	}
	t.Cleanup(pool.Close)
	if err := pool.Ping(t.Context()); err != nil {
		t.Fatalf("ping: %v", err)
	}
	return pool
}

func sweepHex(t *testing.T, n int) string {
	t.Helper()
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(b)
}

// sweepFixture owns one peer and its actors; cleanup deletes the peer,
// which cascades to the actors, their observations and list state.
type sweepFixture struct {
	t      *testing.T
	pool   *pgxpool.Pool
	peer   uuid.UUID
	prefix string
}

func newSweepFixture(t *testing.T, pool *pgxpool.Pool) *sweepFixture {
	t.Helper()
	ctx := t.Context()
	f := &sweepFixture{t: t, pool: pool, peer: uuid.New(), prefix: "https://sweep-" + sweepHex(t, 4) + ".local/users/"}
	var owner int64
	if err := pool.QueryRow(ctx, `INSERT INTO "user" (username) VALUES ($1) RETURNING ref`, "sweep_owner_"+sweepHex(t, 4)).Scan(&owner); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO federation_peers (id, instance_url, display_name, instance_public_key, trust_tier, encryption_policy, handshake_by_user_ref)
		VALUES ($1, $2, 'SWEEP', 'k', 'connected', 'plaintext', $3)`, f.peer, "https://sweep-peer-"+sweepHex(t, 4)+".local", owner); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		// The peer delete cascades to its actors, their observations and
		// list state. The switch row exists only in this disposable test
		// database and is removed with the fixture.
		testdb.Purge(t, pool, f.peer, `DELETE FROM federation_peers WHERE id = $1`)
		testdb.Purge(t, pool, owner, `DELETE FROM "user" WHERE ref = $1`)
		testdb.Purge(t, pool, KeyHistorySwitchKey, `DELETE FROM system_config WHERE key = $1`)
	})
	return f
}

// actor inserts an actor of this fixture's peer through the display
// upsert (the 00111 trigger gives it a lifetime) and returns its URI and
// lifetime.
func (f *sweepFixture) actor(name string) (string, int64) {
	f.t.Helper()
	uri := f.prefix + name
	if _, err := New(f.pool).UpsertRemoteActor(f.t.Context(), UpsertRemoteActorParams{ActorUri: uri, PeerID: pgUUID(f.peer)}); err != nil {
		f.t.Fatal(err)
	}
	return uri, f.lifetime(uri)
}

func (f *sweepFixture) lifetime(uri string) int64 {
	f.t.Helper()
	var lt int64
	if err := f.pool.QueryRow(f.t.Context(), `SELECT key_lifetime FROM federation_remote_actors WHERE actor_uri = $1`, uri).Scan(&lt); err != nil {
		f.t.Fatal(err)
	}
	return lt
}

// observe inserts one observation row for (uri, lifetime, version).
func (f *sweepFixture) observe(uri string, lifetime int64, version int32) {
	f.t.Helper()
	key := make([]byte, 32)
	_, _ = rand.Read(key)
	if _, err := f.pool.Exec(f.t.Context(), `INSERT INTO federation_remote_encryption_key_observations
		(actor_uri, key_lifetime, peer_id, version, public_key, first_source, first_observed_at, last_observed_at)
		VALUES ($1, $2, $3, $4, $5, 'inline', now(), now())`, uri, lifetime, f.peer, version, key); err != nil {
		f.t.Fatal(err)
	}
}

// list inserts one list-state row for (uri, lifetime).
func (f *sweepFixture) list(uri string, lifetime int64) {
	f.t.Helper()
	if _, err := f.pool.Exec(f.t.Context(), `INSERT INTO federation_remote_encryption_key_lists
		(actor_uri, key_lifetime, peer_id, last_list_token, last_list_received_at)
		VALUES ($1, $2, $3, 1, now())`, uri, lifetime, f.peer); err != nil {
		f.t.Fatal(err)
	}
}

// listLifetimes returns the lifetimes holding list state for uri.
func (f *sweepFixture) listLifetimes(uri string) map[int64]bool {
	f.t.Helper()
	rs, err := f.pool.Query(f.t.Context(), `SELECT key_lifetime FROM federation_remote_encryption_key_lists WHERE actor_uri = $1`, uri)
	if err != nil {
		f.t.Fatal(err)
	}
	defer rs.Close()
	out := map[int64]bool{}
	for rs.Next() {
		var lt int64
		if err := rs.Scan(&lt); err != nil {
			f.t.Fatal(err)
		}
		out[lt] = true
	}
	if err := rs.Err(); err != nil {
		f.t.Fatal(err)
	}
	return out
}

// rows returns the (lifetime, version) pairs held for uri.
func (f *sweepFixture) rows(uri string) map[[2]int64]bool {
	f.t.Helper()
	rs, err := f.pool.Query(f.t.Context(), `SELECT key_lifetime, version FROM federation_remote_encryption_key_observations WHERE actor_uri = $1`, uri)
	if err != nil {
		f.t.Fatal(err)
	}
	defer rs.Close()
	out := map[[2]int64]bool{}
	for rs.Next() {
		var lt int64
		var v int32
		if err := rs.Scan(&lt, &v); err != nil {
			f.t.Fatal(err)
		}
		out[[2]int64{lt, int64(v)}] = true
	}
	if err := rs.Err(); err != nil {
		f.t.Fatal(err)
	}
	return out
}

func (f *sweepFixture) setSwitch(raw string) {
	f.t.Helper()
	if _, err := f.pool.Exec(f.t.Context(), `INSERT INTO system_config (key, value) VALUES ($1, $2::jsonb)
		ON CONFLICT (key) DO UPDATE SET value = EXCLUDED.value`, KeyHistorySwitchKey, raw); err != nil {
		f.t.Fatal(err)
	}
}

func (f *sweepFixture) clearSwitch() {
	f.t.Helper()
	if _, err := f.pool.Exec(f.t.Context(), `DELETE FROM system_config WHERE key = $1`, KeyHistorySwitchKey); err != nil {
		f.t.Fatal(err)
	}
}

func (f *sweepFixture) totalActors() int64 {
	f.t.Helper()
	var n int64
	if err := f.pool.QueryRow(f.t.Context(), `SELECT count(*) FROM federation_remote_actors`).Scan(&n); err != nil {
		f.t.Fatal(err)
	}
	return n
}

func newTestSweeper(pool *pgxpool.Pool, cfg KeyHistorySweepConfig) *KeyHistorySweeper {
	return NewKeyHistorySweeper(pool, slog.New(slog.NewTextHandler(io.Discard, nil)), cfg)
}

// logBuffer is a goroutine-safe log sink for asserting what the sweeper
// logs.
type logBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *logBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *logBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

func newLoggedSweeper(pool *pgxpool.Pool, cfg KeyHistorySweepConfig) (*KeyHistorySweeper, *logBuffer) {
	buf := &logBuffer{}
	return NewKeyHistorySweeper(pool, slog.New(slog.NewTextHandler(buf, nil)), cfg), buf
}

// assertFixedReasonLog checks that the warning carries the fixed reason and
// the expected SQLSTATE or error class, and none of the raw error text.
func assertFixedReasonLog(t *testing.T, logs string, err error, reason, detail string) {
	t.Helper()
	if !strings.Contains(logs, "reason="+reason) || !strings.Contains(logs, detail) {
		t.Fatalf("log lacks reason=%s / %s:\n%s", reason, detail, logs)
	}
	if err == nil {
		t.Fatal("no error to compare the log against")
	}
	if strings.Contains(logs, err.Error()) || strings.Contains(logs, " err=") {
		t.Fatalf("log carries raw error text %q:\n%s", err.Error(), logs)
	}
	for _, line := range strings.Split(strings.TrimSpace(logs), "\n") {
		for _, part := range strings.Fields(line) {
			k, _, ok := strings.Cut(part, "=")
			if !ok {
				continue
			}
			switch k {
			case "time", "level", "msg", "reason", "sqlstate", "error_class", "chunks", "actors", "deleted", "lists_deleted", "pass_complete", "timeouts":
			default:
				t.Fatalf("unexpected log attribute %q in %q", k, line)
			}
		}
	}
}

// staleLifetime is a lifetime value that is never an actor's current one
// in these tests: lifetimes come from a sequence starting at 1.
func staleLifetime(current int64, n int64) int64 { return current + 1_000_000_000 + n }

// drain runs ticks until a pass completes, failing after limit ticks.
func drain(t *testing.T, s *KeyHistorySweeper, limit int) []KeyHistorySweepResult {
	t.Helper()
	var out []KeyHistorySweepResult
	for i := 0; i < limit; i++ {
		r := s.SweepOnce(t.Context())
		out = append(out, r)
		if r.Err != nil || r.Busy {
			t.Fatalf("tick %d: %+v", i, r)
		}
		if r.PassComplete {
			return out
		}
	}
	t.Fatalf("no pass completed in %d ticks", limit)
	return nil
}

func TestKeyHistorySweep_SwitchOnlyJSONTrue(t *testing.T) {
	pool := sweepPool(t)
	f := newSweepFixture(t, pool)
	uri, lt := f.actor("switch")
	f.observe(uri, staleLifetime(lt, 1), 1)
	f.observe(uri, lt, 1)
	f.list(uri, staleLifetime(lt, 1))
	f.list(uri, lt)
	s := newTestSweeper(pool, KeyHistorySweepConfig{})

	f.clearSwitch()
	if r := s.SweepOnce(t.Context()); r.Outcome != KeyHistorySweepDisabled || r.Chunks != 0 {
		t.Fatalf("absent switch: %+v", r)
	}
	for _, raw := range []string{`false`, `"true"`, `1`, `null`, `{"enabled": true}`, `[true]`, `"yes"`} {
		f.setSwitch(raw)
		if r := s.SweepOnce(t.Context()); r.Outcome != KeyHistorySweepDisabled || r.Chunks != 0 {
			t.Fatalf("switch %s: %+v", raw, r)
		}
	}
	if got := f.rows(uri); len(got) != 2 {
		t.Fatalf("rows touched while disabled: %v", got)
	}
	if got := f.listLifetimes(uri); len(got) != 2 {
		t.Fatalf("list state touched while disabled: %v", got)
	}
	f.setSwitch(`true`)
	r := drain(t, s, 50)
	last := r[len(r)-1]
	if last.Outcome != KeyHistorySweepSwept {
		t.Fatalf("enabled: %+v", last)
	}
	if got := f.rows(uri); len(got) != 1 || !got[[2]int64{lt, 1}] {
		t.Fatalf("after sweep: %v, want only the current-lifetime row", got)
	}
	if got := f.listLifetimes(uri); len(got) != 1 || !got[lt] {
		t.Fatalf("list state after sweep: %v, want only the current lifetime", got)
	}
}

func TestKeyHistorySweep_SwitchLookupDeadlineSkipsTick(t *testing.T) {
	pool := sweepPool(t)
	f := newSweepFixture(t, pool)
	uri, lt := f.actor("lookup-wait")
	f.observe(uri, lt, 1)
	f.observe(uri, staleLifetime(lt, 1), 1)
	f.setSwitch(`true`)
	s, logs := newLoggedSweeper(pool, KeyHistorySweepConfig{StatementTimeout: 300 * time.Millisecond})
	s.cursor = "https://kept-cursor.example/"

	// A legitimate wait: another session holds system_config, so the switch
	// read blocks until the tick's own lookup deadline ends it.
	blocker, err := pool.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = blocker.Rollback(context.Background()) }()
	if _, err := blocker.Exec(t.Context(), `LOCK TABLE system_config IN ACCESS EXCLUSIVE MODE`); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	r := s.SweepOnce(t.Context())
	took := time.Since(start)
	if r.Outcome != KeyHistorySweepLookupError || r.Chunks != 0 || r.Deleted != 0 || !errors.Is(r.Err, context.DeadlineExceeded) {
		t.Fatalf("lookup past its deadline: %+v", r)
	}
	if took < 250*time.Millisecond || took > 3*time.Second {
		t.Fatalf("lookup ended after %s, want about the 300ms deadline", took)
	}
	if s.cursor != "https://kept-cursor.example/" {
		t.Fatalf("cursor moved on a skipped tick: %q", s.cursor)
	}
	if err := blocker.Rollback(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := f.rows(uri); len(got) != 2 {
		t.Fatalf("rows touched on a skipped tick: %v", got)
	}
	assertFixedReasonLog(t, logs.String(), r.Err, "switch_lookup_failed", "error_class=deadline")
	// With the lock released the next tick reads the switch and sweeps.
	s.cursor = ""
	drain(t, s, 1000)
	if got := f.rows(uri); len(got) != 1 || !got[[2]int64{lt, 1}] {
		t.Fatalf("rows after the next tick: %v", got)
	}
}

func TestKeyHistorySweep_LookupErrorSkipsTick(t *testing.T) {
	pool := sweepPool(t)
	f := newSweepFixture(t, pool)
	uri, lt := f.actor("lookup")
	f.observe(uri, staleLifetime(lt, 1), 1)
	f.setSwitch(`true`)
	s := newTestSweeper(pool, KeyHistorySweepConfig{})
	s.cursor = "https://kept-cursor.example/"
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	r := s.SweepOnce(ctx)
	if r.Outcome != KeyHistorySweepLookupError || r.Err == nil || r.Chunks != 0 {
		t.Fatalf("cancelled lookup: %+v", r)
	}
	if s.cursor != "https://kept-cursor.example/" {
		t.Fatalf("cursor moved on a skipped tick: %q", s.cursor)
	}
	if got := f.rows(uri); len(got) != 1 {
		t.Fatalf("rows deleted on a skipped tick: %v", got)
	}
}

func TestKeyHistorySweep_StaleObservationsAndListStateOnly(t *testing.T) {
	pool := sweepPool(t)
	f := newSweepFixture(t, pool)
	a, la := f.actor("a")
	b, lb := f.actor("b")
	f.observe(a, la, 1)
	f.observe(a, la, 2)
	f.observe(a, staleLifetime(la, 1), 1)
	f.observe(a, staleLifetime(la, 2), 3)
	f.observe(b, lb, 7)
	// List state of two earlier lifetimes and of the current one: the sweep
	// removes the earlier ones with the stale observations and keeps the
	// current one (ADR 0105, milestone 4).
	f.list(a, staleLifetime(la, 1))
	f.list(a, staleLifetime(la, 2))
	f.list(a, la)
	f.list(b, lb)
	f.setSwitch(`true`)
	res := drain(t, newTestSweeper(pool, KeyHistorySweepConfig{}), 50)
	var deleted, listsDeleted int64
	for _, r := range res {
		deleted += r.Deleted
		listsDeleted += r.ListsDeleted
	}
	if deleted < 2 {
		t.Fatalf("deleted %d rows, want at least this test's 2 stale rows", deleted)
	}
	if listsDeleted < 2 {
		t.Fatalf("deleted %d list-state rows, want at least this test's 2 stale ones", listsDeleted)
	}
	if got := f.rows(a); len(got) != 2 || !got[[2]int64{la, 1}] || !got[[2]int64{la, 2}] {
		t.Fatalf("actor a rows: %v, want the two current-lifetime rows", got)
	}
	if got := f.rows(b); len(got) != 1 || !got[[2]int64{lb, 7}] {
		t.Fatalf("actor b rows: %v", got)
	}
	if got := f.listLifetimes(a); len(got) != 1 || !got[la] {
		t.Fatalf("actor a list state: %v, want only the current lifetime", got)
	}
	if got := f.listLifetimes(b); len(got) != 1 || !got[lb] {
		t.Fatalf("actor b list state: %v", got)
	}
}

func TestKeyHistorySweep_ChunkTickAndCursorBounds(t *testing.T) {
	pool := sweepPool(t)
	f := newSweepFixture(t, pool)
	var mine []string
	for i := range 9 {
		uri, lt := f.actor(fmt.Sprintf("bound-%02d", i))
		f.observe(uri, lt, 1)
		f.observe(uri, staleLifetime(lt, 1), 1)
		mine = append(mine, uri)
	}
	f.setSwitch(`true`)
	total := f.totalActors()
	const chunk, maxChunks = 2, 3
	s := newTestSweeper(pool, KeyHistorySweepConfig{ChunkActors: chunk, MaxChunks: maxChunks})

	var seen int64
	ticks := 0
	for {
		before := s.cursor
		r := s.SweepOnce(t.Context())
		ticks++
		if r.Err != nil || r.Busy {
			t.Fatalf("tick %d: %+v", ticks, r)
		}
		if r.Chunks > maxChunks || r.Actors > chunk*maxChunks {
			t.Fatalf("tick %d exceeded its bound: %+v", ticks, r)
		}
		seen += r.Actors
		if r.PassComplete {
			if s.cursor != "" {
				t.Fatalf("pass complete but cursor %q not reset", s.cursor)
			}
			break
		}
		// A full tick: exactly maxChunks full chunks, cursor advanced.
		if r.Chunks != maxChunks || r.Actors != chunk*maxChunks || s.cursor <= before {
			t.Fatalf("tick %d: %+v cursor %q -> %q", ticks, r, before, s.cursor)
		}
		if ticks > 1000 {
			t.Fatal("no pass completed")
		}
	}
	if seen != total {
		t.Fatalf("pass selected %d actors, the table holds %d", seen, total)
	}
	// The pass needs ceil((total+1)/chunk) chunks: a final short (possibly
	// empty) chunk ends it, and no tick restarted from the start.
	wantChunks := total/chunk + 1
	if wantTicks := (wantChunks + maxChunks - 1) / maxChunks; int64(ticks) != wantTicks {
		t.Fatalf("pass took %d ticks, want %d for %d actors", ticks, wantTicks, total)
	}
	for _, uri := range mine {
		if got := f.rows(uri); len(got) != 1 {
			t.Fatalf("%s rows after the pass: %v", uri[len(f.prefix):], got)
		}
	}
	// The next tick starts a new pass from the beginning.
	r := s.SweepOnce(t.Context())
	if r.Chunks == 0 || r.Actors == 0 {
		t.Fatalf("new pass after wrap: %+v", r)
	}
}

func TestKeyHistorySweep_BusyLockEndsTickWithoutSpinning(t *testing.T) {
	pool := sweepPool(t)
	f := newSweepFixture(t, pool)
	uri, lt := f.actor("busy")
	f.observe(uri, staleLifetime(lt, 1), 1)
	f.setSwitch(`true`)
	s := newTestSweeper(pool, KeyHistorySweepConfig{})
	s.cursor = ""

	holder, err := pool.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = holder.Rollback(context.Background()) }()
	var got bool
	if err := holder.QueryRow(t.Context(), keyHistorySweepLock).Scan(&got); err != nil || !got {
		t.Fatalf("holder lock: %v %v", got, err)
	}
	start := time.Now()
	r := s.SweepOnce(t.Context())
	if r.Outcome != KeyHistorySweepBusy || !r.Busy || r.Chunks != 0 || time.Since(start) > 2*time.Second {
		t.Fatalf("busy tick: %+v after %s", r, time.Since(start))
	}
	if s.cursor != "" || len(f.rows(uri)) != 1 {
		t.Fatalf("busy tick moved the cursor or deleted rows")
	}
	if err := holder.Rollback(t.Context()); err != nil {
		t.Fatal(err)
	}
	drain(t, s, 50)
	if len(f.rows(uri)) != 0 {
		t.Fatal("stale row kept after the lock was released")
	}
}

func TestKeyHistorySweep_CompetingSweepersKeepCurrentRows(t *testing.T) {
	pool := sweepPool(t)
	f := newSweepFixture(t, pool)
	type pair struct {
		uri string
		lt  int64
	}
	var mine []pair
	for i := range 20 {
		uri, lt := f.actor(fmt.Sprintf("compete-%02d", i))
		f.observe(uri, lt, 1)
		f.observe(uri, staleLifetime(lt, 1), 1)
		f.observe(uri, staleLifetime(lt, 2), 2)
		mine = append(mine, pair{uri, lt})
	}
	f.setSwitch(`true`)
	// Each worker sweeps until it has completed two passes, within one
	// bounded wait. A tick that meets the advisory lock held by another
	// worker reports Busy, possibly after committing some chunks; that is
	// normal contention, so the worker waits briefly (cancellably) and
	// tries again rather than spending a fixed attempt budget. A real error
	// stops every worker; the deadline fails with each worker's counts.
	const limit = 90 * time.Second
	ctx, cancel := context.WithTimeout(t.Context(), limit)
	defer cancel()
	start := time.Now()
	var wg sync.WaitGroup
	errs := make(chan error, 3)
	for w := range 3 {
		s := newTestSweeper(pool, KeyHistorySweepConfig{ChunkActors: 3, MaxChunks: 2})
		wg.Add(1)
		go func() {
			defer wg.Done()
			var ticks, busy, chunks, passes int
			for {
				r := s.SweepOnce(ctx)
				ticks++
				chunks += r.Chunks
				if r.PassComplete {
					passes++
				}
				if passes >= 2 {
					return
				}
				if err := ctx.Err(); err != nil {
					if errors.Is(err, context.DeadlineExceeded) {
						errs <- fmt.Errorf("worker %d: %d of 2 passes within %s (ticks %d, busy %d, committed chunks %d)",
							w, passes, limit, ticks, busy, chunks)
					}
					return // canceled: another worker already reported its error
				}
				if r.Err != nil {
					errs <- fmt.Errorf("worker %d: tick %d after %s (passes %d, busy %d, committed chunks %d): %w",
						w, ticks, time.Since(start).Round(time.Millisecond), passes, busy, chunks, r.Err)
					cancel()
					return
				}
				if r.Busy {
					busy++
					select {
					case <-ctx.Done():
					case <-time.After(10 * time.Millisecond):
					}
				}
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
	for _, p := range mine {
		if got := f.rows(p.uri); len(got) != 1 || !got[[2]int64{p.lt, 1}] {
			t.Fatalf("%s rows: %v, want only the current-lifetime row", p.uri[len(f.prefix):], got)
		}
	}
}

func TestKeyHistorySweep_SkipsWriterLockedActorAndRevisitsNextPass(t *testing.T) {
	pool := sweepPool(t)
	f := newSweepFixture(t, pool)
	held, lh := f.actor("held")
	free, lf := f.actor("free")
	f.observe(held, lh, 1)
	f.observe(held, staleLifetime(lh, 1), 1)
	f.observe(free, lf, 1)
	f.observe(free, staleLifetime(lf, 1), 1)
	f.list(held, lh)
	f.list(held, staleLifetime(lh, 1))
	f.list(free, lf)
	f.list(free, staleLifetime(lf, 1))
	f.setSwitch(`true`)
	s := newTestSweeper(pool, KeyHistorySweepConfig{})

	// A writer's lock: SetEncryptionKey takes the actor row FOR UPDATE.
	writer, err := pool.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = writer.Rollback(context.Background()) }()
	if _, err := New(pool).WithTx(writer).LockRemoteActorEncryptionKey(t.Context(), held); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	r := s.SweepOnce(ctx)
	for !r.PassComplete && r.Err == nil {
		r = s.SweepOnce(ctx)
	}
	if r.Err != nil {
		t.Fatalf("sweep with a held actor: %+v", r)
	}
	if got := f.rows(held); len(got) != 2 {
		t.Fatalf("held actor rows during its writer's lock: %v, want both kept", got)
	}
	if got := f.listLifetimes(held); len(got) != 2 {
		t.Fatalf("held actor list state during its writer's lock: %v, want both kept", got)
	}
	if got := f.rows(free); len(got) != 1 || !got[[2]int64{lf, 1}] {
		t.Fatalf("free actor rows: %v", got)
	}
	if got := f.listLifetimes(free); len(got) != 1 || !got[lf] {
		t.Fatalf("free actor list state: %v", got)
	}
	if err := writer.Rollback(t.Context()); err != nil {
		t.Fatal(err)
	}
	drain(t, s, 50)
	if got := f.rows(held); len(got) != 1 || !got[[2]int64{lh, 1}] {
		t.Fatalf("held actor rows on the next pass: %v, want only the current row", got)
	}
	if got := f.listLifetimes(held); len(got) != 1 || !got[lh] {
		t.Fatalf("held actor list state on the next pass: %v, want only the current lifetime", got)
	}
}

func TestKeyHistorySweep_DisplayUpdateNeitherBlocksNorIsSkipped(t *testing.T) {
	pool := sweepPool(t)
	f := newSweepFixture(t, pool)
	uri, lt := f.actor("display")
	f.observe(uri, lt, 1)
	f.observe(uri, staleLifetime(lt, 1), 1)
	f.setSwitch(`true`)

	// The display upsert's no-key update, held open.
	upd, err := pool.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = upd.Rollback(context.Background()) }()
	if _, err := New(pool).WithTx(upd).UpsertRemoteActor(t.Context(), UpsertRemoteActorParams{ActorUri: uri, PeerID: pgUUID(f.peer), DisplayName: "renamed"}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	s := newTestSweeper(pool, KeyHistorySweepConfig{})
	r := s.SweepOnce(ctx)
	for !r.PassComplete && r.Err == nil {
		r = s.SweepOnce(ctx)
	}
	if r.Err != nil {
		t.Fatalf("sweep beside an open display update: %+v", r)
	}
	if got := f.rows(uri); len(got) != 1 || !got[[2]int64{lt, 1}] {
		t.Fatalf("rows beside an open display update: %v, want only the current row", got)
	}
	if err := upd.Commit(t.Context()); err != nil {
		t.Fatal(err)
	}
	if f.lifetime(uri) != lt {
		t.Fatal("a display-only update changed the lifetime")
	}
}

func TestKeyHistorySweep_LifetimeChangeMakesEarlierRowsStale(t *testing.T) {
	pool := sweepPool(t)
	f := newSweepFixture(t, pool)
	uri, lt := f.actor("moved")
	f.observe(uri, lt, 1)
	f.observe(uri, lt, 2)
	// The actor moves to another peer: a new lifetime.
	other := newSweepFixture(t, pool)
	if _, err := New(pool).UpsertRemoteActor(t.Context(), UpsertRemoteActorParams{ActorUri: uri, PeerID: pgUUID(other.peer)}); err != nil {
		t.Fatal(err)
	}
	lt2 := f.lifetime(uri)
	if lt2 == lt {
		t.Fatal("peer change kept the lifetime")
	}
	f.observe(uri, lt2, 3)
	f.setSwitch(`true`)
	drain(t, newTestSweeper(pool, KeyHistorySweepConfig{}), 50)
	if got := f.rows(uri); len(got) != 1 || !got[[2]int64{lt2, 3}] {
		t.Fatalf("rows after the move: %v, want only the new lifetime's row", got)
	}
}

func TestKeyHistorySweep_StatementTimeoutKeepsCursorAndHalvesChunk(t *testing.T) {
	pool := sweepPool(t)
	f := newSweepFixture(t, pool)
	uri, lt := f.actor("timeout")
	f.observe(uri, lt, 1)
	f.observe(uri, staleLifetime(lt, 1), 1)
	f.setSwitch(`true`)
	s, logs := newLoggedSweeper(pool, KeyHistorySweepConfig{ChunkActors: 8, StatementTimeout: 300 * time.Millisecond, ChunkBackstop: 10 * time.Second})
	s.cursor = ""

	// Another session holds the ledger exclusively: the chunk's delete
	// waits and the server statement timeout ends it.
	blocker, err := pool.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = blocker.Rollback(context.Background()) }()
	if _, err := blocker.Exec(t.Context(), `LOCK TABLE federation_remote_encryption_key_observations IN ACCESS EXCLUSIVE MODE`); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	r := s.SweepOnce(t.Context())
	if r.Timeouts != 1 || r.Chunks != 0 || r.Deleted != 0 || !isStatementTimeout(r.Err) || time.Since(start) > 5*time.Second {
		t.Fatalf("timed-out tick: %+v after %s", r, time.Since(start))
	}
	if s.cursor != "" || s.chunk != 4 {
		t.Fatalf("after a timeout: cursor %q chunk %d, want unchanged cursor and chunk 4", s.cursor, s.chunk)
	}
	assertFixedReasonLog(t, logs.String(), r.Err, "chunk_statement_timeout", "sqlstate=57014")
	if err := blocker.Rollback(t.Context()); err != nil {
		t.Fatal(err)
	}
	// The pooled connections are still usable, and the retry completes.
	drain(t, s, 1000)
	if got := f.rows(uri); len(got) != 1 {
		t.Fatalf("rows after the retry: %v", got)
	}
	// That pass had a timeout, so the halved size stays until a pass
	// completes without one.
	drain(t, s, 1000)
	if s.chunk != 8 {
		t.Fatalf("chunk size %d after a clean pass, want 8", s.chunk)
	}
}

func TestKeyHistorySweep_CancelledChunkRollsBackWithoutProgress(t *testing.T) {
	pool := sweepPool(t)
	f := newSweepFixture(t, pool)
	uri, lt := f.actor("cancel")
	f.observe(uri, staleLifetime(lt, 1), 1)
	f.setSwitch(`true`)
	s, logs := newLoggedSweeper(pool, KeyHistorySweepConfig{})
	s.cursor = ""

	blocker, err := pool.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = blocker.Rollback(context.Background()) }()
	if _, err := blocker.Exec(t.Context(), `LOCK TABLE federation_remote_encryption_key_observations IN ACCESS EXCLUSIVE MODE`); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
	defer cancel()
	r := s.SweepOnce(ctx)
	if r.Err == nil || r.Chunks != 0 || r.Deleted != 0 || r.Outcome != KeyHistorySweepChunkError {
		t.Fatalf("cancelled chunk: %+v", r)
	}
	if s.cursor != "" {
		t.Fatalf("cursor moved on a cancelled chunk: %q", s.cursor)
	}
	assertFixedReasonLog(t, logs.String(), r.Err, "chunk_failed", "error_class=")
	if err := blocker.Rollback(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := f.rows(uri); len(got) != 1 {
		t.Fatalf("rows after a cancelled chunk: %v, want the stale row kept", got)
	}
	// The client deadline closed the connection while the server backend
	// still waited on the blocked statement; that backend holds the
	// transaction's advisory lock until its statement ends (bounded by the
	// statement timeout) and then aborts. Meanwhile a tick reports busy and
	// does nothing; it never spins and never commits.
	rctx, rcancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer rcancel()
	for i := 0; ; i++ {
		if rctx.Err() != nil {
			t.Fatal("recovery did not complete within 30 s")
		}
		r := s.SweepOnce(rctx)
		if !r.Busy {
			if r.Err != nil {
				t.Fatalf("recovery tick: %+v", r)
			}
			if r.PassComplete {
				break
			}
			continue
		}
		if r.Chunks != 0 {
			t.Fatalf("busy recovery tick committed chunks: %+v", r)
		}
		if i > 100 {
			t.Fatal("sweep lock still held 10 s after the cancelled chunk")
		}
		time.Sleep(100 * time.Millisecond)
	}
	if got := f.rows(uri); len(got) != 0 {
		t.Fatalf("rows after recovery: %v", got)
	}
}

func TestKeyHistorySweep_QueryPlanIsIndexed(t *testing.T) {
	pool := sweepPool(t)
	f := newSweepFixture(t, pool)
	ctx := t.Context()
	// A 250-actor chunk in a substantially larger population: 20,000
	// actors, three observation rows each, one of them stale, and two
	// list-state rows each, one current and one stale. With the
	// chunk a small share of the actors (1.25%), reading it in keyset order
	// through the primary key is clearly cheaper than a full scan and sort.
	// A chunk that is most of a small table (250 of 600 before) is a near
	// tie the planner may decide either way once a reused database holds
	// dead rows, so that fixture tested the database's history, not the
	// query. The fixture is generated set-based, in two statements.
	const population, chunk = 20000, 250
	if _, err := pool.Exec(ctx, `INSERT INTO federation_remote_actors (actor_uri, peer_id, display_name, avatar_url)
		SELECT $1 || 'plan-' || lpad(g::text, 6, '0'), $2, '', '' FROM generate_series(0, $3 - 1) AS g`,
		f.prefix, f.peer, population); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO federation_remote_encryption_key_observations
		(actor_uri, key_lifetime, peer_id, version, public_key, first_source, first_observed_at, last_observed_at)
		SELECT a.actor_uri, l.lt, a.peer_id, l.v, decode(repeat('ab', 32), 'hex'), 'inline', now(), now()
		  FROM federation_remote_actors a
		 CROSS JOIN LATERAL (VALUES (a.key_lifetime, 1), (a.key_lifetime, 2), (a.key_lifetime + 1000000000, 1)) AS l(lt, v)
		 WHERE a.peer_id = $1`, f.peer); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO federation_remote_encryption_key_lists
		(actor_uri, key_lifetime, peer_id, last_list_token, last_list_received_at)
		SELECT a.actor_uri, l.lt, a.peer_id, 1, now()
		  FROM federation_remote_actors a
		 CROSS JOIN LATERAL (VALUES (a.key_lifetime), (a.key_lifetime + 1000000000)) AS l(lt)
		 WHERE a.peer_id = $1`, f.peer); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `ANALYZE federation_remote_actors, federation_remote_encryption_key_observations, federation_remote_encryption_key_lists`); err != nil {
		t.Fatal(err)
	}
	// Fixture sizes and the statistics the planner sees, for diagnosis.
	var stats string
	if err := pool.QueryRow(ctx, `SELECT format('fixture actors=%s observations=%s lists=%s; actor table relpages=%s reltuples=%s dead=%s actor_uri correlation=%s',
		(SELECT count(*) FROM federation_remote_actors WHERE peer_id = $1),
		(SELECT count(*) FROM federation_remote_encryption_key_observations WHERE peer_id = $1),
		(SELECT count(*) FROM federation_remote_encryption_key_lists WHERE peer_id = $1),
		c.relpages, c.reltuples::bigint, s.n_dead_tup,
		(SELECT correlation FROM pg_stats WHERE tablename = 'federation_remote_actors' AND attname = 'actor_uri'))
		FROM pg_class c JOIN pg_stat_user_tables s ON s.relid = c.oid WHERE c.relname = 'federation_remote_actors'`, f.peer).Scan(&stats); err != nil {
		t.Fatal(err)
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	rs, err := tx.Query(ctx, `EXPLAIN (ANALYZE, BUFFERS, COSTS OFF, TIMING OFF) `+sweepStaleKeyObservations, f.prefix, int32(chunk))
	if err != nil {
		t.Fatal(err)
	}
	var plan []string
	for rs.Next() {
		var line string
		if err := rs.Scan(&line); err != nil {
			t.Fatal(err)
		}
		plan = append(plan, line)
	}
	rs.Close()
	if err := rs.Err(); err != nil {
		t.Fatal(err)
	}
	text := strings.Join(plan, "\n")
	t.Logf("sweep chunk plan (%d actors of %d, rolled back; %s):\n%s", chunk, population, stats, text)
	if !strings.Contains(text, "federation_remote_actors_pkey") {
		t.Fatalf("the actor keyset does not use federation_remote_actors_pkey (%s):\n%s", stats, text)
	}
	if strings.Contains(text, "Seq Scan on federation_remote_actors") {
		t.Fatalf("sequential scan of the actor table (%s):\n%s", stats, text)
	}
	if !strings.Contains(text, "federation_remote_encryption_key_observations_pkey") && !strings.Contains(text, "Seq Scan on federation_remote_encryption_key_observations") {
		t.Fatalf("unexpected ledger access:\n%s", text)
	}
	if !strings.Contains(text, "federation_remote_encryption_key_lists_pkey") && !strings.Contains(text, "Seq Scan on federation_remote_encryption_key_lists") {
		t.Fatalf("unexpected list-state access:\n%s", text)
	}
	// The analyzed chunk did its work at the intended scale: inside the
	// same transaction, exactly the first 250 actors lost their stale row
	// and every other row is still there.
	var stale, total int
	if err := tx.QueryRow(ctx, `SELECT count(*) FILTER (WHERE o.key_lifetime <> a.key_lifetime), count(*)
		FROM federation_remote_encryption_key_observations o JOIN federation_remote_actors a USING (actor_uri)
		WHERE a.peer_id = $1`, f.peer).Scan(&stale, &total); err != nil {
		t.Fatal(err)
	}
	if stale != population-chunk || total != 3*population-chunk {
		t.Fatalf("after the analyzed chunk: %d stale of %d rows, want %d of %d:\n%s", stale, total, population-chunk, 3*population-chunk, text)
	}
	// The same chunk's stale list state went in the same statement; every
	// current list-state row is still there.
	var staleLists, totalLists int
	if err := tx.QueryRow(ctx, `SELECT count(*) FILTER (WHERE l.key_lifetime <> a.key_lifetime), count(*)
		FROM federation_remote_encryption_key_lists l JOIN federation_remote_actors a USING (actor_uri)
		WHERE a.peer_id = $1`, f.peer).Scan(&staleLists, &totalLists); err != nil {
		t.Fatal(err)
	}
	if staleLists != population-chunk || totalLists != 2*population-chunk {
		t.Fatalf("after the analyzed chunk: %d stale of %d list-state rows, want %d of %d:\n%s", staleLists, totalLists, population-chunk, 2*population-chunk, text)
	}
}

func pgUUID(id uuid.UUID) pgtype.UUID { return pgtype.UUID{Bytes: id, Valid: true} }
