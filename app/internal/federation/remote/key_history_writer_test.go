// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// Integration tests for the #1581 inline observation writer (ADR 0105,
// proposed, milestone 3b), against the disposable test database: switch
// off and missing capture, binding mismatch, first-seen, repeat and
// conflict, lower versions, the cap with its protection, order and skip,
// atomic cleanup, concurrent writers and the sweep, a recoverable ledger
// error, a failed switch read, a failed savepoint creation or rollback, a
// cancelled transaction and its released resources, rolled-back and
// unknown commits, unchanged mirror and cache behavior, the conflict audit
// after a confirmed commit, and fixed-only error logging in Upsert.
//
// Failure injection uses test-only triggers on the ledger table, scoped to
// one version and dropped at cleanup, and a deterministic wrapper around
// SetEncryptionKey's real transaction (Handler.wrapTx). It reuses the sweep
// tests' fixture. Skips when AA_DB_PASSWORD is unset.

package remote

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/audit"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/cache"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/inbox"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/testdb"
)

func writerKey(t *testing.T) []byte {
	t.Helper()
	k := make([]byte, 32)
	if _, err := rand.Read(k); err != nil {
		t.Fatal(err)
	}
	return k
}

func newWriterHandler(pool *pgxpool.Pool) *Handler {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	return NewHandler(pool, logger, cache.NewRegistry(pool, logger))
}

// pinned creates an actor of the fixture's peer, pins a signing key on it
// (a new lifetime) and returns the URI and the capture an envelope from
// it would carry.
func (f *sweepFixture) pinned(name string) (string, *inbox.VerifiedKeySnapshot) {
	f.t.Helper()
	uri, _ := f.actor(name)
	pin := writerKey(f.t)
	kid := uri + "#main-key"
	if _, err := New(f.pool).PinRemoteActorSigningKey(f.t.Context(), PinRemoteActorSigningKeyParams{
		ActorUri: uri, PeerID: pgUUID(f.peer), SigningPublicKey: pin, SigningKeyID: &kid,
	}); err != nil {
		f.t.Fatal(err)
	}
	return uri, &inbox.VerifiedKeySnapshot{SigningKey: pin, Lifetime: f.lifetime(uri), PeerID: f.peer, ReceivedAt: time.Now().UTC().Truncate(time.Microsecond)}
}

type obsRow struct {
	key            []byte
	first, last    time.Time
	source         string
	listed, delist bool
}

func (f *sweepFixture) obsRows(uri string, lifetime int64) map[int32]obsRow {
	f.t.Helper()
	rs, err := f.pool.Query(f.t.Context(), `SELECT version, public_key, first_observed_at, last_observed_at, first_source, last_listed_at IS NOT NULL, delisted_at IS NOT NULL
		FROM federation_remote_encryption_key_observations WHERE actor_uri = $1 AND key_lifetime = $2`, uri, lifetime)
	if err != nil {
		f.t.Fatal(err)
	}
	defer rs.Close()
	out := map[int32]obsRow{}
	for rs.Next() {
		var v int32
		var r obsRow
		if err := rs.Scan(&v, &r.key, &r.first, &r.last, &r.source, &r.listed, &r.delist); err != nil {
			f.t.Fatal(err)
		}
		out[v] = r
	}
	if err := rs.Err(); err != nil {
		f.t.Fatal(err)
	}
	return out
}

func (f *sweepFixture) mirror(uri string) (int32, []byte) {
	f.t.Helper()
	var v *int32
	var k []byte
	if err := f.pool.QueryRow(f.t.Context(), `SELECT encryption_public_key_version, encryption_public_key FROM federation_remote_actors WHERE actor_uri = $1`, uri).Scan(&v, &k); err != nil {
		f.t.Fatal(err)
	}
	if v == nil {
		return 0, nil
	}
	return *v, k
}

// injectTrigger installs a test-only trigger on the ledger table and drops
// it at cleanup. body is the plpgsql statement list; when is the WHEN
// clause; deferred makes it a deferred constraint trigger (fires at
// commit).
func injectTrigger(t *testing.T, pool *pgxpool.Pool, name, timing, when, body string, deferred bool) {
	t.Helper()
	ctx := t.Context()
	if _, err := pool.Exec(ctx, fmt.Sprintf(`CREATE FUNCTION %s() RETURNS trigger LANGUAGE plpgsql AS $f$ BEGIN %s RETURN NEW; END $f$`, name, body)); err != nil {
		t.Fatal(err)
	}
	kind := "TRIGGER"
	extra := ""
	if deferred {
		kind, extra = "CONSTRAINT TRIGGER", "DEFERRABLE INITIALLY DEFERRED"
	}
	if _, err := pool.Exec(ctx, fmt.Sprintf(`CREATE %s %s_trg %s ON federation_remote_encryption_key_observations %s FOR EACH ROW WHEN (%s) EXECUTE FUNCTION %s()`,
		kind, name, timing, extra, when, name)); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		for _, q := range []string{
			fmt.Sprintf(`DROP TRIGGER IF EXISTS %s_trg ON federation_remote_encryption_key_observations`, name),
			fmt.Sprintf(`DROP FUNCTION IF EXISTS %s()`, name),
		} {
			if _, err := pool.Exec(context.Background(), q); err != nil {
				t.Errorf("teardown failed: %s: %v", q, err)
			}
		}
	})
}

func TestKeyHistoryWriter_OffAndMissingCaptureBehaveAsBefore(t *testing.T) {
	pool := sweepPool(t)
	f := newSweepFixture(t, pool)
	h := newWriterHandler(pool)
	uri, obs := f.pinned("off")
	ctx := t.Context()
	// Earlier-lifetime rows in both tables: with the switch off or no
	// capture, no cleanup runs and both stay.
	f.observe(uri, staleLifetime(obs.Lifetime, 1), 1)
	f.list(uri, staleLifetime(obs.Lifetime, 1))

	f.clearSwitch()
	k1 := writerKey(t)
	changed, prev, ledger, err := h.SetEncryptionKey(ctx, uri, k1, 3, obs)
	if err != nil || !changed || prev != 0 || ledger.Outcome != LedgerDisabled || ledger.Ran || ledger.Commit != CommitConfirmed {
		t.Fatalf("switch absent: changed=%v prev=%d ledger=%+v err=%v", changed, prev, ledger, err)
	}
	for _, raw := range []string{`false`, `"true"`, `1`, `null`} {
		f.setSwitch(raw)
		if _, _, l, err := h.SetEncryptionKey(ctx, uri, writerKey(t), 2, obs); err != nil || l.Outcome != LedgerDisabled || l.Ran || l.Commit != CommitNotAttempted {
			t.Fatalf("switch %s on a lower version: %+v %v", raw, l, err)
		}
	}
	f.setSwitch(`true`)
	// No stored capture: nothing runs, exactly as before.
	changed, prev, ledger, err = h.SetEncryptionKey(ctx, uri, writerKey(t), 4, nil)
	if err != nil || !changed || prev != 3 || ledger != (LedgerResult{}) {
		t.Fatalf("no capture: changed=%v prev=%d ledger=%+v err=%v", changed, prev, ledger, err)
	}
	if got := f.obsRows(uri, obs.Lifetime); len(got) != 0 {
		t.Fatalf("ledger rows without an enabled switch or a capture: %d", len(got))
	}
	if got := f.rows(uri); len(got) != 1 || !got[[2]int64{staleLifetime(obs.Lifetime, 1), 1}] {
		t.Fatalf("earlier-lifetime observation touched without an enabled switch or a capture: %v", got)
	}
	if got := f.listLifetimes(uri); len(got) != 1 || !got[staleLifetime(obs.Lifetime, 1)] {
		t.Fatalf("earlier-lifetime list state touched without an enabled switch or a capture: %v", got)
	}
	if v, _ := f.mirror(uri); v != 4 {
		t.Fatalf("mirror version %d, want 4", v)
	}
}

func TestKeyHistoryWriter_BindingMismatchWritesNothing(t *testing.T) {
	pool := sweepPool(t)
	f := newSweepFixture(t, pool)
	h := newWriterHandler(pool)
	f.setSwitch(`true`)
	uri, obs := f.pinned("binding")
	f.observe(uri, staleLifetime(obs.Lifetime, 1), 1)
	f.list(uri, staleLifetime(obs.Lifetime, 1))
	other := newSweepFixture(t, pool)
	cases := map[string]*inbox.VerifiedKeySnapshot{
		"lifetime": {SigningKey: obs.SigningKey, Lifetime: obs.Lifetime + 1, PeerID: obs.PeerID, ReceivedAt: obs.ReceivedAt},
		"pin":      {SigningKey: writerKey(t), Lifetime: obs.Lifetime, PeerID: obs.PeerID, ReceivedAt: obs.ReceivedAt},
		"peer":     {SigningKey: obs.SigningKey, Lifetime: obs.Lifetime, PeerID: other.peer, ReceivedAt: obs.ReceivedAt},
	}
	v := int32(1)
	for name, c := range cases {
		changed, _, ledger, err := h.SetEncryptionKey(t.Context(), uri, writerKey(t), v, c)
		if err != nil || !changed || ledger.Outcome != LedgerBindingMismatch || ledger.Ran || ledger.Cleaned != 0 || ledger.CleanedLists != 0 {
			t.Fatalf("%s mismatch: changed=%v ledger=%+v err=%v", name, changed, ledger, err)
		}
		v++
	}
	if got := f.obsRows(uri, obs.Lifetime); len(got) != 0 {
		t.Fatalf("rows written on a binding mismatch: %d", len(got))
	}
	if got := f.rows(uri); len(got) != 1 {
		t.Fatalf("earlier-lifetime observation cleaned on a binding mismatch: %v", got)
	}
	if got := f.listLifetimes(uri); len(got) != 1 || !got[staleLifetime(obs.Lifetime, 1)] {
		t.Fatalf("earlier-lifetime list state cleaned on a binding mismatch: %v", got)
	}
}

func TestKeyHistoryWriter_FirstSeenRepeatAndConflict(t *testing.T) {
	pool := sweepPool(t)
	f := newSweepFixture(t, pool)
	h := newWriterHandler(pool)
	f.setSwitch(`true`)
	uri, obs := f.pinned("first-seen")
	ctx := t.Context()
	k := writerKey(t)
	t1 := obs.ReceivedAt

	if _, _, l, err := h.SetEncryptionKey(ctx, uri, k, 1, obs); err != nil || l.Outcome != LedgerInserted || l.Commit != CommitConfirmed {
		t.Fatalf("first observation: %+v %v", l, err)
	}
	got := f.obsRows(uri, obs.Lifetime)[1]
	if !bytes.Equal(got.key, k) || !got.first.Equal(t1) || !got.last.Equal(t1) || got.source != "inline" || got.listed || got.delist {
		t.Fatalf("first row: %+v", got)
	}
	// An earlier receipt time never moves last_observed_at back.
	early := *obs
	early.ReceivedAt = t1.Add(-time.Hour)
	if _, _, l, err := h.SetEncryptionKey(ctx, uri, k, 1, &early); err != nil || l.Outcome != LedgerRepeat {
		t.Fatalf("earlier repeat: %+v %v", l, err)
	}
	if r := f.obsRows(uri, obs.Lifetime)[1]; !r.last.Equal(t1) || !r.first.Equal(t1) {
		t.Fatalf("earlier repeat moved times: %+v", r)
	}
	later := *obs
	later.ReceivedAt = t1.Add(time.Hour)
	if _, _, l, err := h.SetEncryptionKey(ctx, uri, k, 1, &later); err != nil || l.Outcome != LedgerRepeat {
		t.Fatalf("later repeat: %+v %v", l, err)
	}
	if r := f.obsRows(uri, obs.Lifetime)[1]; !r.last.Equal(later.ReceivedAt) || !r.first.Equal(t1) {
		t.Fatalf("later repeat: %+v", r)
	}
	// The same version with other bytes: the mirror refuses as before,
	// the ledger keeps the first bytes and reports the conflict.
	changed, prev, l, err := h.SetEncryptionKey(ctx, uri, writerKey(t), 1, obs)
	if !errors.Is(err, ErrEncryptionKeyVersionConflict) || changed || prev != 1 || l.Outcome != LedgerConflict || l.Commit != CommitConfirmed {
		t.Fatalf("conflict: changed=%v prev=%d ledger=%+v err=%v", changed, prev, l, err)
	}
	if r := f.obsRows(uri, obs.Lifetime); len(r) != 1 || !bytes.Equal(r[1].key, k) {
		t.Fatalf("conflict changed the ledger: %d rows", len(r))
	}
	if v, mk := f.mirror(uri); v != 1 || !bytes.Equal(mk, k) {
		t.Fatal("conflict changed the mirror")
	}
}

func TestKeyHistoryWriter_LowerVersionRecordedMirrorAndCacheUnchanged(t *testing.T) {
	pool := sweepPool(t)
	f := newSweepFixture(t, pool)
	h := newWriterHandler(pool)
	f.setSwitch(`true`)
	uri, obs := f.pinned("lower")
	ctx := t.Context()
	k5 := writerKey(t)
	if _, _, _, err := h.SetEncryptionKey(ctx, uri, k5, 5, obs); err != nil {
		t.Fatal(err)
	}
	if _, err := h.GetEncryptionKey(ctx, uri); err != nil {
		t.Fatal(err)
	}
	if _, ok := h.encryptionKeys.Get(uri); !ok {
		t.Fatal("cache not warmed")
	}
	changed, prev, l, err := h.SetEncryptionKey(ctx, uri, writerKey(t), 3, obs)
	if err != nil || changed || prev != 5 || l.Outcome != LedgerInserted || l.Commit != CommitConfirmed {
		t.Fatalf("late lower version: changed=%v prev=%d ledger=%+v err=%v", changed, prev, l, err)
	}
	if rows := f.obsRows(uri, obs.Lifetime); len(rows) != 2 {
		t.Fatalf("rows %d, want versions 5 and 3", len(rows))
	}
	if v, mk := f.mirror(uri); v != 5 || !bytes.Equal(mk, k5) {
		t.Fatal("a lower version moved the mirror")
	}
	// No current-key statement ran, so the cache was not invalidated.
	if c, ok := h.encryptionKeys.Get(uri); !ok || c.Version != 5 {
		t.Fatalf("cache entry after a ledger-only commit: %+v %v", c, ok)
	}
}

func TestKeyHistoryWriter_PruneOrderAndProtection(t *testing.T) {
	row := func(v int32, source string, listed, delisted bool) ListLifetimeKeyObservationsRow {
		r := ListLifetimeKeyObservationsRow{Version: v, FirstSource: source}
		if listed || delisted {
			r.LastListedAt = pgtype.Timestamptz{Time: time.Now(), Valid: true}
		}
		if delisted {
			r.DelistedAt = pgtype.Timestamptz{Time: time.Now(), Valid: true}
		}
		return r
	}
	rows := []ListLifetimeKeyObservationsRow{
		row(2, "inline", false, false), row(3, "actor_document", true, false), row(9, "inline", false, true),
		row(5, "actor_document", false, false), row(7, "inline", false, false),
	}
	// Delisted rows go first, whatever their version.
	if v, skip := pruneCandidate(rows, 20, 20); skip || v != 9 {
		t.Fatalf("delisted first: %d %v", v, skip)
	}
	// The effective current version is protected even when delisted.
	if v, skip := pruneCandidate(rows, 20, 9); skip || v != 2 {
		t.Fatalf("effective protected: %d %v", v, skip)
	}
	// Listed rows are protected; inline never-listed rows come before
	// other unprotected rows; lowest version first.
	noDelisted := []ListLifetimeKeyObservationsRow{row(3, "actor_document", true, false), row(4, "actor_document", false, false), row(6, "inline", false, false)}
	if v, skip := pruneCandidate(noDelisted, 20, 20); skip || v != 6 {
		t.Fatalf("inline-only before others, listed protected: %d %v", v, skip)
	}
	// The incoming inline row ranks first: skip.
	if _, skip := pruneCandidate([]ListLifetimeKeyObservationsRow{row(6, "inline", false, false)}, 1, 6); !skip {
		t.Fatal("incoming ranking first was not skipped")
	}
	// The incoming row as the effective version is protected, so a
	// retained row is pruned instead.
	if v, skip := pruneCandidate([]ListLifetimeKeyObservationsRow{row(6, "inline", false, false)}, 1, 1); skip || v != 6 {
		t.Fatalf("protected incoming: %d %v", v, skip)
	}
}

func TestKeyHistoryWriter_CapPrunesOneAndSkipsLowest(t *testing.T) {
	pool := sweepPool(t)
	f := newSweepFixture(t, pool)
	h := newWriterHandler(pool)
	f.setSwitch(`true`)
	uri, obs := f.pinned("cap")
	ctx := t.Context()
	if _, _, _, err := h.SetEncryptionKey(ctx, uri, writerKey(t), 200, nil); err != nil {
		t.Fatal(err)
	}
	// 64 retained rows, versions 10..73, inline and never listed.
	if _, err := pool.Exec(ctx, `INSERT INTO federation_remote_encryption_key_observations
		(actor_uri, key_lifetime, peer_id, version, public_key, first_source, first_observed_at, last_observed_at)
		SELECT $1, $2, $3, v, decode(repeat('cd', 32), 'hex'), 'inline', now(), now() FROM generate_series(10, 73) v`, uri, obs.Lifetime, f.peer); err != nil {
		t.Fatal(err)
	}
	// Lower than every retained row: it would be pruned first, so it is skipped.
	if _, _, l, err := h.SetEncryptionKey(ctx, uri, writerKey(t), 5, obs); err != nil || l.Outcome != LedgerSkippedAtCap || l.Pruned {
		t.Fatalf("lowest incoming at the cap: %+v %v", l, err)
	}
	if rows := f.obsRows(uri, obs.Lifetime); len(rows) != keyHistoryCap {
		t.Fatalf("rows %d after a skip", len(rows))
	}
	// Mark 10 listed and 40 delisted: the delisted row goes first; the
	// listed one is protected.
	if _, err := pool.Exec(ctx, `UPDATE federation_remote_encryption_key_observations SET last_listed_at = now() WHERE actor_uri = $1 AND version IN (10, 40)`, uri); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE federation_remote_encryption_key_observations SET delisted_at = now() WHERE actor_uri = $1 AND version = 40`, uri); err != nil {
		t.Fatal(err)
	}
	if _, _, l, err := h.SetEncryptionKey(ctx, uri, writerKey(t), 80, obs); err != nil || l.Outcome != LedgerInserted || !l.Pruned {
		t.Fatalf("incoming 80 at the cap: %+v %v", l, err)
	}
	rows := f.obsRows(uri, obs.Lifetime)
	if len(rows) != keyHistoryCap {
		t.Fatalf("rows %d, want the cap", len(rows))
	}
	if _, ok := rows[40]; ok {
		t.Fatal("the delisted row was not pruned first")
	}
	// Next: 10 is listed (protected), so 11, the lowest inline row, goes.
	if _, _, l, err := h.SetEncryptionKey(ctx, uri, writerKey(t), 81, obs); err != nil || !l.Pruned {
		t.Fatalf("incoming 81: %+v %v", l, err)
	}
	rows = f.obsRows(uri, obs.Lifetime)
	if _, ok := rows[10]; !ok {
		t.Fatal("a listed row was pruned")
	}
	if _, ok := rows[11]; ok {
		t.Fatal("the lowest unprotected row was kept")
	}
	if _, ok := rows[81]; !ok || len(rows) != keyHistoryCap {
		t.Fatalf("incoming 81 missing or cap exceeded: %d rows", len(rows))
	}
}

func TestKeyHistoryWriter_CleanupBeforeInsertRemovesStaleListState(t *testing.T) {
	pool := sweepPool(t)
	f := newSweepFixture(t, pool)
	h := newWriterHandler(pool)
	f.setSwitch(`true`)
	uri, obs := f.pinned("cleanup")
	ctx := t.Context()
	f.observe(uri, staleLifetime(obs.Lifetime, 1), 1)
	f.observe(uri, staleLifetime(obs.Lifetime, 2), 2)
	// List state of two earlier lifetimes and of the current one: the
	// atomic cleanup removes the earlier ones with the earlier observations
	// and keeps the current one (ADR 0105, milestone 4).
	f.list(uri, staleLifetime(obs.Lifetime, 1))
	f.list(uri, staleLifetime(obs.Lifetime, 2))
	f.list(uri, obs.Lifetime)
	_, _, l, err := h.SetEncryptionKey(ctx, uri, writerKey(t), 1, obs)
	if err != nil || l.Outcome != LedgerInserted || l.Cleaned != 2 || l.CleanedLists != 2 || l.Commit != CommitConfirmed {
		t.Fatalf("write after a lifetime change: %+v %v", l, err)
	}
	if got := f.rows(uri); len(got) != 1 || !got[[2]int64{obs.Lifetime, 1}] {
		t.Fatalf("rows after cleanup: %v", got)
	}
	if got := f.listLifetimes(uri); len(got) != 1 || !got[obs.Lifetime] {
		t.Fatalf("list state after cleanup: %v, want only the current lifetime", got)
	}
	// A repeat finds nothing left to clean in either table.
	if _, _, l, err := h.SetEncryptionKey(ctx, uri, writerKey(t), 2, obs); err != nil || l.Outcome != LedgerInserted || l.Cleaned != 0 || l.CleanedLists != 0 {
		t.Fatalf("second write: %+v %v", l, err)
	}
	if got := f.listLifetimes(uri); len(got) != 1 || !got[obs.Lifetime] {
		t.Fatalf("current list state after a second write: %v", got)
	}
}

func TestKeyHistoryWriter_ConcurrentWritersAndSweep(t *testing.T) {
	pool := sweepPool(t)
	f := newSweepFixture(t, pool)
	h := newWriterHandler(pool)
	f.setSwitch(`true`)
	uri, obs := f.pinned("concurrent")
	f.observe(uri, staleLifetime(obs.Lifetime, 1), 1)
	s := newTestSweeper(pool, KeyHistorySweepConfig{ChunkActors: 3, MaxChunks: 2})
	var wg sync.WaitGroup
	errs := make(chan error, 64)
	for v := int32(1); v <= 20; v++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, _, l, err := h.SetEncryptionKey(t.Context(), uri, writerKey(t), v, obs); err != nil && !errors.Is(err, ErrEncryptionKeyVersionConflict) {
				errs <- fmt.Errorf("v%d: %w", v, err)
			} else if l.Outcome == LedgerRolledBack {
				errs <- fmt.Errorf("v%d rolled back: %s", v, l.ErrorClass)
			}
		}()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 40; i++ {
			if r := s.SweepOnce(t.Context()); r.Err != nil {
				errs <- fmt.Errorf("sweep: %w", r.Err)
				return
			}
		}
	}()
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
	if got := f.obsRows(uri, obs.Lifetime); len(got) != 20 {
		t.Fatalf("current-lifetime rows %d, want 20", len(got))
	}
	if got := f.rows(uri); len(got) != 20 {
		t.Fatalf("stale row kept or current row lost: %d rows", len(got))
	}
	if v, _ := f.mirror(uri); v != 20 {
		t.Fatalf("mirror %d, want 20", v)
	}
}

func TestKeyHistoryWriter_RecoverableLedgerErrorKeepsCurrentKeyPath(t *testing.T) {
	pool := sweepPool(t)
	f := newSweepFixture(t, pool)
	h := newWriterHandler(pool)
	f.setSwitch(`true`)
	uri, obs := f.pinned("recoverable")
	ctx := t.Context()
	if _, _, _, err := h.SetEncryptionKey(ctx, uri, writerKey(t), 1, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := h.GetEncryptionKey(ctx, uri); err != nil {
		t.Fatal(err)
	}
	// Earlier-lifetime rows in both tables: the cleanup deletes them before
	// the insert fails, and the rollback to the savepoint restores both.
	f.observe(uri, staleLifetime(obs.Lifetime, 1), 1)
	f.list(uri, staleLifetime(obs.Lifetime, 1))
	injectTrigger(t, pool, "r1033_ledger_error", "BEFORE INSERT", "NEW.version = 77", `RAISE EXCEPTION 'r1033 injected ledger error';`, false)
	k := writerKey(t)
	changed, prev, l, err := h.SetEncryptionKey(ctx, uri, k, 77, obs)
	if err != nil || !changed || prev != 1 || l.Outcome != LedgerRolledBack || l.ErrorClass != "P0001" || l.Commit != CommitConfirmed {
		t.Fatalf("recoverable ledger error: changed=%v prev=%d ledger=%+v err=%v", changed, prev, l, err)
	}
	if v, mk := f.mirror(uri); v != 77 || !bytes.Equal(mk, k) {
		t.Fatal("the current key was not written after a recovered ledger error")
	}
	if _, ok := h.encryptionKeys.Get(uri); ok {
		t.Fatal("cache not invalidated after the committed current-key write")
	}
	if rows := f.obsRows(uri, obs.Lifetime); len(rows) != 0 {
		t.Fatalf("ledger rows after a rolled-back savepoint: %d", len(rows))
	}
	if got := f.rows(uri); len(got) != 1 || !got[[2]int64{staleLifetime(obs.Lifetime, 1), 1}] {
		t.Fatalf("earlier-lifetime observation not restored by the savepoint rollback: %v", got)
	}
	if got := f.listLifetimes(uri); len(got) != 1 || !got[staleLifetime(obs.Lifetime, 1)] {
		t.Fatalf("earlier-lifetime list state not restored by the savepoint rollback: %v", got)
	}
}

func TestKeyHistoryWriter_CancelledLedgerWritesAndCommitsNothing(t *testing.T) {
	pool := sweepPool(t)
	f := newSweepFixture(t, pool)
	h := newWriterHandler(pool)
	f.setSwitch(`true`)
	uri, obs := f.pinned("cancel")
	if _, _, _, err := h.SetEncryptionKey(t.Context(), uri, writerKey(t), 1, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := h.GetEncryptionKey(t.Context(), uri); err != nil {
		t.Fatal(err)
	}
	// The ledger insert sleeps; the caller's context ends first, the
	// connection is closed, and the savepoint cannot be rolled back.
	injectTrigger(t, pool, "r1033_ledger_sleep", "BEFORE INSERT", "NEW.version = 88", `PERFORM pg_sleep(2);`, false)
	ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer cancel()
	changed, _, l, err := h.SetEncryptionKey(ctx, uri, writerKey(t), 88, obs)
	if err == nil || changed || l.Outcome != LedgerRollbackFailed || l.Commit != CommitNotAttempted {
		t.Fatalf("cancelled ledger: changed=%v ledger=%+v err=%v", changed, l, err)
	}
	// pgx's cleanup on cancellation: the deferred rollback fails on the
	// dead connection, which is closed and given back to the pool, and the
	// server ends the orphaned transaction, freeing the actor row lock.
	waitReleased(t, pool, uri, 10*time.Second)
	if v, _ := f.mirror(uri); v != 1 {
		t.Fatalf("mirror %d after a failed savepoint rollback, want 1", v)
	}
	if c, ok := h.encryptionKeys.Get(uri); !ok || c.Version != 1 {
		t.Fatal("cache invalidated without a commit")
	}
	if rows := f.obsRows(uri, obs.Lifetime); len(rows) != 0 {
		t.Fatalf("ledger rows after a cancelled transaction: %d", len(rows))
	}
}

func TestKeyHistoryWriter_FailedCommitIsReportedAndChangesNothing(t *testing.T) {
	pool := sweepPool(t)
	f := newSweepFixture(t, pool)
	h := newWriterHandler(pool)
	f.setSwitch(`true`)
	uri, obs := f.pinned("commit")
	ctx := t.Context()
	if _, _, _, err := h.SetEncryptionKey(ctx, uri, writerKey(t), 1, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := h.GetEncryptionKey(ctx, uri); err != nil {
		t.Fatal(err)
	}
	// A deferred integrity check that fails at COMMIT: the server rejects
	// the transaction, so nothing is persisted (a confirmed rollback).
	injectTrigger(t, pool, "r1033_commit_fail", "AFTER INSERT", "NEW.version = 99", `RAISE EXCEPTION 'r1033 injected commit failure' USING ERRCODE = '23000';`, true)
	changed, _, l, err := h.SetEncryptionKey(ctx, uri, writerKey(t), 99, obs)
	if err == nil || changed || l.Outcome != LedgerInserted || l.Commit != CommitRolledBack || l.CommitErrorClass != "23000" {
		t.Fatalf("failed commit: changed=%v ledger=%+v err=%v", changed, l, err)
	}
	// Any other server error at COMMIT is not taken as proof of a
	// rollback: it is reported unknown, with the same lack of effects.
	injectTrigger(t, pool, "r1034_commit_other", "AFTER INSERT", "NEW.version = 98", `RAISE EXCEPTION 'r1034 injected commit failure';`, true)
	changed, _, l, err = h.SetEncryptionKey(ctx, uri, writerKey(t), 98, obs)
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "P0001" || changed || l.Outcome != LedgerInserted || l.Commit != CommitUnknown || l.CommitErrorClass != "P0001" {
		t.Fatalf("other commit error: changed=%v ledger=%+v err=%v", changed, l, err)
	}
	if v, _ := f.mirror(uri); v != 1 {
		t.Fatalf("mirror %d after a failed commit, want 1", v)
	}
	if c, ok := h.encryptionKeys.Get(uri); !ok || c.Version != 1 {
		t.Fatal("cache invalidated after a failed commit")
	}
	if rows := f.obsRows(uri, obs.Lifetime); len(rows) != 0 {
		t.Fatalf("ledger rows after a failed commit: %d", len(rows))
	}
}

func TestKeyHistoryWriter_ConflictAuditOnlyAfterConfirmedCommit(t *testing.T) {
	pool := sweepPool(t)
	f := newSweepFixture(t, pool)
	h := newWriterHandler(pool)
	f.setSwitch(`true`)
	buf := &logBuffer{}
	logger := slog.New(slog.NewTextHandler(buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	rec := audit.NewRecorder(pool, logger)
	u := NewUpserter(pool, h, rec, logger)
	ctx := t.Context()
	uri, obs := f.pinned("audit")
	t.Cleanup(func() {
		testdb.Purge(t, pool, uri, `DELETE FROM audit_events WHERE metadata->>'actor_uri' = $1`)
	})
	k := writerKey(t)
	if err := u.Upsert(ctx, uri, f.peer, "", "", &inbox.EncryptionKeyInline{PublicKey: k, Version: 1, Verified: obs}); err != nil {
		t.Fatal(err)
	}
	if err := u.Upsert(ctx, uri, f.peer, "", "", &inbox.EncryptionKeyInline{PublicKey: writerKey(t), Version: 1, Verified: obs}); err != nil {
		t.Fatal(err)
	}
	if n := eventCount(t, pool, audit.EventFederationRemoteActorKeyObservationConflict, uri); n != 1 {
		t.Fatalf("conflict audits after a confirmed commit: %d, want 1", n)
	}
	var meta string
	if err := pool.QueryRow(ctx, `SELECT metadata::text FROM audit_events WHERE event_type = $1 AND metadata->>'actor_uri' = $2`,
		audit.EventFederationRemoteActorKeyObservationConflict, uri).Scan(&meta); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(meta, `"reason": "same_version_different_key"`) || strings.Contains(meta, "public_key") {
		t.Fatalf("conflict audit metadata: %s", meta)
	}
	// A conflict whose commit fails (a stale row's cleanup trips a deferred
	// check) is not audited.
	f.observe(uri, staleLifetime(obs.Lifetime, 1), 1)
	injectTrigger(t, pool, "r1033_cleanup_commit_fail", "AFTER DELETE", "OLD.key_lifetime <> 0", `RAISE EXCEPTION 'r1033 injected commit failure' USING ERRCODE = '23000';`, true)
	if err := u.Upsert(ctx, uri, f.peer, "", "", &inbox.EncryptionKeyInline{PublicKey: writerKey(t), Version: 1, Verified: obs}); err != nil {
		t.Fatal(err)
	}
	if n := eventCount(t, pool, audit.EventFederationRemoteActorKeyObservationConflict, uri); n != 1 {
		t.Fatalf("conflict audits after a failed commit: %d, want still 1", n)
	}
	// No log line carries the server's error text: the failed commit's
	// key-write error line has fixed values only.
	if strings.Contains(buf.String(), "r1033 injected") || !strings.Contains(buf.String(), "reason=commit_rolled_back error_class=23000 current_key_refused=true") {
		t.Fatalf("key-write error line:\n%s", buf.String())
	}
	// The ledger log lines carry fixed values only.
	var ledgerLines []string
	for _, line := range strings.Split(buf.String(), "\n") {
		if strings.Contains(line, "msg=inbox.remote_actor.key_history") {
			ledgerLines = append(ledgerLines, line)
		}
	}
	logs := strings.Join(ledgerLines, "\n")
	if !strings.Contains(logs, "outcome=conflict") || !strings.Contains(logs, "commit=rolled_back") {
		t.Fatalf("ledger log lines missing:\n%s", buf.String())
	}
	if strings.Contains(logs, "r1033 injected") || strings.Contains(logs, fmt.Sprintf("%x", k)) || strings.Contains(logs, uri) {
		t.Fatalf("ledger logs carry raw error text, key bytes or the actor:\n%s", logs)
	}
}

// waitReleased waits, within limit, until the test pool holds no acquired
// connection and a fresh transaction can lock the actor row at once.
func waitReleased(t *testing.T, pool *pgxpool.Pool, uri string, limit time.Duration) {
	t.Helper()
	deadline := time.Now().Add(limit)
	for pool.Stat().AcquiredConns() != 0 {
		if time.Now().After(deadline) {
			t.Fatalf("pool connections still acquired after %s", limit)
		}
		time.Sleep(20 * time.Millisecond)
	}
	for {
		err := pgx.BeginFunc(t.Context(), pool, func(tx pgx.Tx) error {
			_, err := tx.Exec(t.Context(), `SELECT 1 FROM federation_remote_actors WHERE actor_uri = $1 FOR UPDATE NOWAIT`, uri)
			return err
		})
		if err == nil {
			return
		}
		var pgErr *pgconn.PgError
		if !errors.As(err, &pgErr) || pgErr.Code != "55P03" {
			t.Fatal(err)
		}
		if time.Now().After(deadline) {
			t.Fatalf("actor row still locked after %s", limit)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// faultMarker is a distinctive synthetic marker carried by injected error
// text; no log line may contain it.
const faultMarker = "R1034MARKERzq7"

// faultTx wraps SetEncryptionKey's real transaction (Handler.wrapTx) to
// inject deterministic faults; everything else runs on the real
// transaction against the disposable database.
type faultTx struct {
	pgx.Tx
	beginErr    error // returned in place of creating the savepoint
	failSwitch  bool  // the switch read runs a statement that fails on the server
	rollbackErr error // returned in place of rolling back to the savepoint
	commitErr   error // returned after the real commit succeeded (a lost acknowledgement)
	commits     int
}

func (f *faultTx) Begin(ctx context.Context) (pgx.Tx, error) {
	if f.beginErr != nil {
		return nil, f.beginErr
	}
	sp, err := f.Tx.Begin(ctx)
	if err != nil {
		return nil, err
	}
	return &faultSavepoint{Tx: sp, f: f}, nil
}

func (f *faultTx) Commit(ctx context.Context) error {
	f.commits++
	if err := f.Tx.Commit(ctx); err != nil {
		return err
	}
	return f.commitErr
}

type faultSavepoint struct {
	pgx.Tx
	f *faultTx
}

func (s *faultSavepoint) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	if s.f.failSwitch && strings.Contains(sql, "FROM system_config") {
		// A genuine server error (22P02) whose text carries the marker.
		return s.Tx.QueryRow(ctx, `SELECT ('`+faultMarker+` ' || $1::text)::int::text::jsonb`, args...)
	}
	return s.Tx.QueryRow(ctx, sql, args...)
}

func (s *faultSavepoint) Rollback(ctx context.Context) error {
	if s.f.rollbackErr != nil {
		return s.f.rollbackErr
	}
	return s.Tx.Rollback(ctx)
}

// withFaults routes h's next transactions through ft.
func withFaults(h *Handler, ft *faultTx) {
	h.wrapTx = func(tx pgx.Tx) pgx.Tx {
		ft.Tx = tx
		return ft
	}
}

// eventCount counts audit rows of one event for one actor.
func eventCount(t *testing.T, pool *pgxpool.Pool, event, uri string) int {
	t.Helper()
	var n int
	if err := pool.QueryRow(t.Context(), `SELECT count(*) FROM audit_events WHERE event_type = $1 AND metadata->>'actor_uri' = $2`, event, uri).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// faultUpserter is an Upserter with a captured debug logger and the audit
// recorder, over h.
func faultUpserter(t *testing.T, pool *pgxpool.Pool, h *Handler, uri string) (*Upserter, *logBuffer) {
	t.Helper()
	buf := &logBuffer{}
	logger := slog.New(slog.NewTextHandler(buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	t.Cleanup(func() {
		testdb.Purge(t, pool, uri, `DELETE FROM audit_events WHERE metadata->>'actor_uri' = $1`)
	})
	return NewUpserter(pool, h, audit.NewRecorder(pool, logger), logger), buf
}

// noMarker fails when a log line carries injected error text or key bytes.
func noMarker(t *testing.T, buf *logBuffer, keys ...[]byte) {
	t.Helper()
	logs := buf.String()
	if strings.Contains(logs, faultMarker) || strings.Contains(logs, "invalid input syntax") {
		t.Fatalf("logs carry injected error text:\n%s", logs)
	}
	for _, k := range keys {
		if strings.Contains(logs, fmt.Sprintf("%x", k)) {
			t.Fatalf("logs carry key bytes:\n%s", logs)
		}
	}
}

func TestKeyHistoryWriter_CommitClassification(t *testing.T) {
	pg := func(code string) error {
		return fmt.Errorf("commit: %w", &pgconn.PgError{Code: code, Message: faultMarker})
	}
	for _, c := range []struct {
		name string
		err  error
		want LedgerCommit
	}{
		{"nil", nil, CommitConfirmed},
		{"pgx rollback result", pgx.ErrTxCommitRollback, CommitRolledBack},
		{"wrapped pgx rollback result", fmt.Errorf("x: %w", pgx.ErrTxCommitRollback), CommitRolledBack},
		{"deferred unique", pg("23505"), CommitRolledBack},
		{"deferred integrity", pg("23000"), CommitRolledBack},
		{"serialization", pg("40001"), CommitRolledBack},
		{"deadlock", pg("40P01"), CommitRolledBack},
		{"completion unknown", pg("40003"), CommitUnknown},
		{"admin shutdown", pg("57P01"), CommitUnknown},
		{"crash shutdown", pg("57P02"), CommitUnknown},
		{"query canceled", pg("57014"), CommitUnknown},
		{"connection failure", pg("08006"), CommitUnknown},
		{"io error", pg("58030"), CommitUnknown},
		{"raise", pg("P0001"), CommitUnknown},
		{"internal", pg("XX000"), CommitUnknown},
		{"malformed code", pg("23"), CommitUnknown},
		{"canceled", context.Canceled, CommitUnknown},
		{"deadline", context.DeadlineExceeded, CommitUnknown},
		{"eof", io.ErrUnexpectedEOF, CommitUnknown},
		{"net", &net.OpError{Op: "read", Net: "tcp", Err: errors.New(faultMarker)}, CommitUnknown},
		{"closed", pgx.ErrTxClosed, CommitUnknown},
	} {
		if got := classifyCommit(c.err); got != c.want {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
	}
	for _, c := range []struct {
		err  error
		want string
	}{
		{pg("22P02"), "22P02"},
		{pg("bad code with text"), "other"},
		{pg("2200z"), "other"},
		{context.DeadlineExceeded, "deadline"},
		{context.Canceled, "canceled"},
		{&net.OpError{Op: "read", Net: "tcp", Err: errors.New(faultMarker)}, "transport"},
		{io.EOF, "transport"},
		{errors.New(faultMarker), "other"},
	} {
		if got := ledgerErrorClass(c.err); got != c.want || strings.Contains(got, faultMarker) {
			t.Errorf("class of %v: %q, want %q", c.err, got, c.want)
		}
	}
}

func TestKeyHistoryWriter_FailedSwitchLookupRecovers(t *testing.T) {
	pool := sweepPool(t)
	f := newSweepFixture(t, pool)
	h := newWriterHandler(pool)
	f.setSwitch(`true`)
	uri, obs := f.pinned("switchfail")
	ctx := t.Context()
	u, buf := faultUpserter(t, pool, h, uri)
	if _, _, _, err := h.SetEncryptionKey(ctx, uri, writerKey(t), 1, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := h.GetEncryptionKey(ctx, uri); err != nil {
		t.Fatal(err)
	}
	ft := &faultTx{failSwitch: true}
	withFaults(h, ft)
	k := writerKey(t)
	changed, prev, l, err := h.SetEncryptionKey(ctx, uri, k, 2, obs)
	if err != nil || !changed || prev != 1 || l.Outcome != LedgerRolledBack || l.ErrorClass != "22P02" || l.Commit != CommitConfirmed || ft.commits != 1 {
		t.Fatalf("failed switch read: changed=%v prev=%d ledger=%+v err=%v commits=%d", changed, prev, l, err, ft.commits)
	}
	if v, mk := f.mirror(uri); v != 2 || !bytes.Equal(mk, k) {
		t.Fatal("the current key was not written after a recovered switch read")
	}
	if _, ok := h.encryptionKeys.Get(uri); ok {
		t.Fatal("cache not invalidated after the committed current-key write")
	}
	// Through Upsert: the same recovery, with fixed-only logs.
	k3 := writerKey(t)
	if err := u.Upsert(ctx, uri, f.peer, "", "", &inbox.EncryptionKeyInline{PublicKey: k3, Version: 3, Verified: obs}); err != nil {
		t.Fatal(err)
	}
	if v, _ := f.mirror(uri); v != 3 {
		t.Fatalf("mirror %d after Upsert, want 3", v)
	}
	if rows := f.obsRows(uri, obs.Lifetime); len(rows) != 0 {
		t.Fatalf("ledger rows after rolled-back switch reads: %d", len(rows))
	}
	if !strings.Contains(buf.String(), "outcome=rolled_back commit=committed") || !strings.Contains(buf.String(), "error_class=22P02") {
		t.Fatalf("ledger log line:\n%s", buf.String())
	}
	if eventCount(t, pool, audit.EventFederationRemoteActorKeyUpdated, uri) != 1 {
		t.Fatal("key_updated audit missing after the committed write")
	}
	noMarker(t, buf, k, k3)
}

func TestKeyHistoryWriter_FatalSavepointFailuresWriteNothing(t *testing.T) {
	for _, c := range []struct {
		name    string
		ft      faultTx
		outcome LedgerOutcome
		reason  string
		class   string
	}{
		{"savepoint creation", faultTx{beginErr: &pgconn.PgError{Code: "08006", Message: faultMarker + " savepoint"}}, LedgerSavepointFailed, "key_history_savepoint_failed", "08006"},
		{"savepoint rollback", faultTx{failSwitch: true, rollbackErr: fmt.Errorf("%s rollback: %w", faultMarker, io.ErrUnexpectedEOF)}, LedgerRollbackFailed, "key_history_rollback_failed", "22P02"},
	} {
		t.Run(c.name, func(t *testing.T) {
			pool := sweepPool(t)
			f := newSweepFixture(t, pool)
			h := newWriterHandler(pool)
			f.setSwitch(`true`)
			uri, obs := f.pinned("fatal")
			ctx := t.Context()
			u, buf := faultUpserter(t, pool, h, uri)
			k1 := writerKey(t)
			if _, _, _, err := h.SetEncryptionKey(ctx, uri, k1, 1, nil); err != nil {
				t.Fatal(err)
			}
			if _, err := h.GetEncryptionKey(ctx, uri); err != nil {
				t.Fatal(err)
			}
			ft := c.ft
			withFaults(h, &ft)
			k := writerKey(t)
			changed, _, l, err := h.SetEncryptionKey(ctx, uri, k, 2, obs)
			if err == nil || changed || l.Outcome != c.outcome || l.ErrorClass != c.class || l.Commit != CommitNotAttempted || ft.commits != 0 {
				t.Fatalf("changed=%v ledger=%+v err=%v commits=%d", changed, l, err, ft.commits)
			}
			// The caller keeps the underlying error.
			if c.ft.beginErr != nil && !errors.Is(err, c.ft.beginErr) || c.ft.rollbackErr != nil && !errors.Is(err, io.ErrUnexpectedEOF) {
				t.Fatalf("underlying error lost: %v", err)
			}
			if r, _ := l.failure(); r != c.reason {
				t.Fatalf("failure reason %q, want %q", r, c.reason)
			}
			// Through Upsert: nothing written, committed, invalidated or
			// audited, and the logs carry fixed values only.
			if err := u.Upsert(ctx, uri, f.peer, "", "", &inbox.EncryptionKeyInline{PublicKey: writerKey(t), Version: 3, Verified: obs}); err != nil {
				t.Fatal(err)
			}
			if ft.commits != 0 {
				t.Fatalf("commit attempted after a fatal savepoint failure: %d", ft.commits)
			}
			if v, mk := f.mirror(uri); v != 1 || !bytes.Equal(mk, k1) {
				t.Fatalf("mirror %d after a fatal savepoint failure, want 1", v)
			}
			if cv, ok := h.encryptionKeys.Get(uri); !ok || cv.Version != 1 {
				t.Fatal("cache invalidated after a fatal savepoint failure")
			}
			if rows := f.obsRows(uri, obs.Lifetime); len(rows) != 0 {
				t.Fatalf("ledger rows after a fatal savepoint failure: %d", len(rows))
			}
			if n := eventCount(t, pool, audit.EventFederationRemoteActorKeyUpdated, uri) + eventCount(t, pool, audit.EventFederationRemoteActorKeyObservationConflict, uri); n != 0 {
				t.Fatalf("audits after a fatal savepoint failure: %d", n)
			}
			want := "msg=inbox.remote_actor.encryption_key_set.error reason=" + c.reason + " error_class=" + c.class + " current_key_refused=false"
			if !strings.Contains(buf.String(), want) || !strings.Contains(buf.String(), "outcome="+string(c.outcome)) {
				t.Fatalf("log lines, want %q:\n%s", want, buf.String())
			}
			noMarker(t, buf, k)
			waitReleased(t, pool, uri, 10*time.Second)
		})
	}
}

func TestKeyHistoryWriter_UnknownCommitHasNoSuccessEffects(t *testing.T) {
	pool := sweepPool(t)
	f := newSweepFixture(t, pool)
	h := newWriterHandler(pool)
	f.setSwitch(`true`)
	uri, obs := f.pinned("unknown")
	ctx := t.Context()
	u, buf := faultUpserter(t, pool, h, uri)
	k1 := writerKey(t)
	if err := u.Upsert(ctx, uri, f.peer, "", "", &inbox.EncryptionKeyInline{PublicKey: k1, Version: 1, Verified: obs}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.GetEncryptionKey(ctx, uri); err != nil {
		t.Fatal(err)
	}
	updated := eventCount(t, pool, audit.EventFederationRemoteActorKeyUpdated, uri)
	// The commit reaches the server but its acknowledgement is lost.
	lost := &net.OpError{Op: "read", Net: "tcp", Err: errors.New(faultMarker + " connection reset")}
	ft := &faultTx{commitErr: lost}
	withFaults(h, ft)

	// A higher version: reported unknown, the error kept, and no cache
	// invalidation or key_updated audit, although the server committed.
	k2 := writerKey(t)
	changed, _, l, err := h.SetEncryptionKey(ctx, uri, k2, 2, obs)
	if !errors.Is(err, lost) || changed || l.Outcome != LedgerInserted || l.Commit != CommitUnknown || l.CommitErrorClass != "transport" {
		t.Fatalf("unknown commit: changed=%v ledger=%+v err=%v", changed, l, err)
	}
	if cv, ok := h.encryptionKeys.Get(uri); !ok || cv.Version != 1 {
		t.Fatal("cache invalidated after an unknown commit")
	}
	k3 := writerKey(t)
	if err := u.Upsert(ctx, uri, f.peer, "", "", &inbox.EncryptionKeyInline{PublicKey: k3, Version: 3, Verified: obs}); err != nil {
		t.Fatal(err)
	}
	if cv, ok := h.encryptionKeys.Get(uri); !ok || cv.Version != 1 {
		t.Fatal("cache invalidated after an unknown commit through Upsert")
	}
	if n := eventCount(t, pool, audit.EventFederationRemoteActorKeyUpdated, uri); n != updated {
		t.Fatalf("key_updated audits after unknown commits: %d, want %d", n, updated)
	}

	// A same-version conflict: the refused current key stays
	// distinguishable from the unknown commit of the ledger's work, and no
	// conflict audit is emitted.
	changed, prev, l, err := h.SetEncryptionKey(ctx, uri, writerKey(t), 3, obs)
	if !errors.Is(err, ErrEncryptionKeyVersionConflict) || !errors.Is(err, lost) || changed || prev != 0 || l.Outcome != LedgerConflict || l.Commit != CommitUnknown {
		t.Fatalf("unknown conflict commit: changed=%v prev=%d ledger=%+v err=%v", changed, prev, l, err)
	}
	if err := u.Upsert(ctx, uri, f.peer, "", "", &inbox.EncryptionKeyInline{PublicKey: writerKey(t), Version: 3, Verified: obs}); err != nil {
		t.Fatal(err)
	}
	if n := eventCount(t, pool, audit.EventFederationRemoteActorKeyObservationConflict, uri); n != 0 {
		t.Fatalf("conflict audits after unknown commits: %d", n)
	}
	logs := buf.String()
	for _, want := range []string{
		"reason=commit_unknown error_class=transport current_key_refused=false",
		"reason=commit_unknown error_class=transport current_key_refused=true",
		"outcome=conflict commit=unknown",
	} {
		if !strings.Contains(logs, want) {
			t.Fatalf("log lines missing %q:\n%s", want, logs)
		}
	}
	noMarker(t, buf, k1, k2, k3)

	// With the acknowledgement intact, the same conflict is a confirmed
	// commit: the refusal alone is returned and the audit is emitted once.
	ft.commitErr = nil
	changed, prev, l, err = h.SetEncryptionKey(ctx, uri, writerKey(t), 3, obs)
	if err != ErrEncryptionKeyVersionConflict || changed || prev != 3 || l.Outcome != LedgerConflict || l.Commit != CommitConfirmed {
		t.Fatalf("confirmed conflict: changed=%v prev=%d ledger=%+v err=%v", changed, prev, l, err)
	}
	if err := u.Upsert(ctx, uri, f.peer, "", "", &inbox.EncryptionKeyInline{PublicKey: writerKey(t), Version: 3, Verified: obs}); err != nil {
		t.Fatal(err)
	}
	if n := eventCount(t, pool, audit.EventFederationRemoteActorKeyObservationConflict, uri); n != 1 {
		t.Fatalf("conflict audits after a confirmed commit: %d, want 1", n)
	}
	waitReleased(t, pool, uri, 10*time.Second)
}
