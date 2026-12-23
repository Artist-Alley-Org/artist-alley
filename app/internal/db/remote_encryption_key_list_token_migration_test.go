// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// #1581 (ADR 0105, accepted), the milestone 4 prerequisite: migration 00114
// adds the list-token sequence. Pinned against real, fresh databases, using
// the exact text of the allocation statement in federation/remote/queries.sql:
//
//   - the sequence is bigint, starts at 1, increments by 1, caches 1, does
//     not cycle and has never been called after up; no column owns it, and
//     no column default or trigger uses it; the 00110 to 00113 objects are
//     unchanged by up and by down;
//   - allocation is strictly increasing within a session and unique across
//     concurrent sessions, follows allocation order rather than commit
//     order, and a rolled-back allocation leaves a gap;
//   - down with no list state drops only the sequence, and up again starts
//     a new epoch at 1;
//   - down refuses with dependent_objects_still_exist (2BP01) while any list
//     state exists, changing nothing: version, sequence position, comment
//     and the list row all stay;
//   - down gives up after the five-second lock timeout (55P03), changing
//     nothing, while a list write or an allocating transaction is in
//     flight, and refuses again once that write has committed.
//
// Skips without AA_DB_PASSWORD, like the other migration tests.

package db

import (
	"context"
	"database/sql"
	"fmt"
	"sync"
	"testing"
	"time"
)

const (
	listTokenBeforeVersion = 113 // 00113_validate_federation_inbox_verified_actor_key
	listTokenAtVersion     = 114 // 00114_federation_remote_encryption_key_list_token
	listTokenSeqName       = "federation_remote_encryption_key_list_token_seq"
)

// listTokenAllocate is today's allocation statement, verbatim from the
// remote package's sqlc source.
func listTokenAllocate(t *testing.T) string {
	t.Helper()
	return sqlcQueries(t, "../federation/remote/queries.sql", "AllocateKeyListToken")["AllocateKeyListToken"]
}

// listTokenSeqProps describes the sequence as pg_sequences reports it, or ""
// when it does not exist.
func listTokenSeqProps(t *testing.T, sqlDB *sql.DB) string {
	t.Helper()
	var s sql.NullString
	if err := sqlDB.QueryRowContext(t.Context(), `SELECT concat_ws(' ', data_type::text, start_value, min_value, max_value,
		increment_by, cycle::text, cache_size, coalesce(last_value::text, 'uncalled'))
		FROM pg_sequences WHERE schemaname = 'public' AND sequencename = $1`, listTokenSeqName).Scan(&s); err != nil && err != sql.ErrNoRows {
		t.Fatal(err)
	}
	return s.String
}

// ledgerShape snapshots the objects 00110 to 00113 created that 00114 must
// leave alone: both ledger tables' columns and constraints, the lifetime
// sequence, the actor triggers and the inbox capture check.
func ledgerShape(t *testing.T, sqlDB *sql.DB) string {
	t.Helper()
	var cols, cons, seq, trg sql.NullString
	ctx := t.Context()
	if err := sqlDB.QueryRowContext(ctx, `SELECT string_agg(concat_ws(' ', table_name, column_name, data_type, is_nullable,
		coalesce(column_default, '-')), ', ' ORDER BY table_name, ordinal_position) FROM information_schema.columns
		WHERE table_schema = 'public' AND table_name IN ('federation_remote_encryption_key_observations', 'federation_remote_encryption_key_lists')`).Scan(&cols); err != nil {
		t.Fatal(err)
	}
	if err := sqlDB.QueryRowContext(ctx, `SELECT string_agg(conname || ' ' || pg_get_constraintdef(oid), ', ' ORDER BY conname) FROM pg_constraint
		WHERE conrelid IN ('public.federation_remote_encryption_key_observations'::regclass, 'public.federation_remote_encryption_key_lists'::regclass)
		   OR conname = 'federation_inbox_verified_actor_key_check' OR conname = 'federation_remote_actors_key_lifetime_check'`).Scan(&cons); err != nil {
		t.Fatal(err)
	}
	if err := sqlDB.QueryRowContext(ctx, `SELECT concat_ws(' ', data_type::text, start_value, increment_by, cycle::text, cache_size)
		FROM pg_sequences WHERE schemaname = 'public' AND sequencename = 'federation_remote_actor_key_lifetime_seq'`).Scan(&seq); err != nil {
		t.Fatal(err)
	}
	if err := sqlDB.QueryRowContext(ctx, `SELECT string_agg(tgrelid::regclass::text || ' ' || tgname, ', ' ORDER BY tgname) FROM pg_trigger
		WHERE NOT tgisinternal AND tgrelid IN ('public.federation_remote_actors'::regclass,
		'public.federation_remote_encryption_key_observations'::regclass, 'public.federation_remote_encryption_key_lists'::regclass)`).Scan(&trg); err != nil {
		t.Fatal(err)
	}
	return fmt.Sprintf("columns: %s\nconstraints: %s\nlifetime sequence: %s\ntriggers: %s", cols.String, cons.String, seq.String, trg.String)
}

func allocateOn(t *testing.T, ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, stmt string) int64 {
	t.Helper()
	var v int64
	if err := q.QueryRowContext(ctx, stmt).Scan(&v); err != nil {
		t.Fatalf("allocate: %v", err)
	}
	return v
}

func TestMigration00114_ListToken_SequenceProperties(t *testing.T) {
	sqlDB := openCfg(t, freshDatabase(t))
	p := afvhProvider(t, sqlDB)
	ctx := t.Context()
	if _, err := p.UpTo(ctx, listTokenBeforeVersion); err != nil {
		t.Fatalf("up to %d: %v", listTokenBeforeVersion, err)
	}
	before := ledgerShape(t, sqlDB)
	if got := listTokenSeqProps(t, sqlDB); got != "" {
		t.Fatalf("sequence present before 00114: %q", got)
	}
	if _, err := p.UpTo(ctx, listTokenAtVersion); err != nil {
		t.Fatalf("up to %d: %v", listTokenAtVersion, err)
	}
	if got, want := listTokenSeqProps(t, sqlDB), "bigint 1 1 9223372036854775807 1 false 1 uncalled"; got != want {
		t.Fatalf("sequence = %q, want %q", got, want)
	}
	if got := ledgerShape(t, sqlDB); got != before {
		t.Fatalf("00114 up changed 00110 to 00113 objects:\n got %s\nwant %s", got, before)
	}
	var owned, defaults int
	if err := sqlDB.QueryRowContext(ctx, `SELECT count(*) FROM pg_depend WHERE classid = 'pg_class'::regclass
		AND objid = ('public.' || $1)::regclass AND refclassid = 'pg_class'::regclass AND deptype IN ('a', 'i')`, listTokenSeqName).Scan(&owned); err != nil {
		t.Fatal(err)
	}
	if err := sqlDB.QueryRowContext(ctx, `SELECT count(*) FROM pg_attrdef WHERE pg_get_expr(adbin, adrelid) LIKE '%' || $1 || '%'`, listTokenSeqName).Scan(&defaults); err != nil {
		t.Fatal(err)
	}
	if owned != 0 || defaults != 0 {
		t.Fatalf("sequence owned by a column (%d) or used by a column default (%d); allocation must stay explicit", owned, defaults)
	}
	var comment sql.NullString
	if err := sqlDB.QueryRowContext(ctx, `SELECT obj_description(('public.' || $1)::regclass, 'pg_class')`, listTokenSeqName).Scan(&comment); err != nil || !comment.Valid {
		t.Fatalf("sequence comment missing: %v", err)
	}
	var lists int
	if err := sqlDB.QueryRowContext(ctx, `SELECT count(*) FROM federation_remote_encryption_key_lists`).Scan(&lists); err != nil || lists != 0 {
		t.Fatalf("list rows after up = %d (%v), want 0", lists, err)
	}
}

func TestMigration00114_ListToken_AllocationOrderAndGaps(t *testing.T) {
	sqlDB := openCfg(t, freshDatabase(t))
	p := afvhProvider(t, sqlDB)
	ctx := t.Context()
	if _, err := p.UpTo(ctx, listTokenAtVersion); err != nil {
		t.Fatalf("up to %d: %v", listTokenAtVersion, err)
	}
	stmt := listTokenAllocate(t)

	// Within one session: 1, 2, 3 on a fresh epoch.
	for want := int64(1); want <= 3; want++ {
		if got := allocateOn(t, ctx, sqlDB, stmt); got != want {
			t.Fatalf("allocation %d = %d", want, got)
		}
	}

	// Allocation order, not commit order: A allocates first and commits
	// last, B allocates second and commits first.
	txA, err := sqlDB.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer txA.Rollback() // a no-op once committed or rolled back below
	a := allocateOn(t, ctx, txA, stmt)
	txB, err := sqlDB.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer txB.Rollback() // a no-op once committed or rolled back below
	b := allocateOn(t, ctx, txB, stmt)
	if err := txB.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := txA.Commit(); err != nil {
		t.Fatal(err)
	}
	if a >= b {
		t.Fatalf("earlier allocation %d not below later allocation %d", a, b)
	}

	// A rolled-back allocation leaves a gap that is never issued again.
	txC, err := sqlDB.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer txC.Rollback() // a no-op once committed or rolled back below
	c := allocateOn(t, ctx, txC, stmt)
	if err := txC.Rollback(); err != nil {
		t.Fatal(err)
	}
	if d := allocateOn(t, ctx, sqlDB, stmt); d != c+1 {
		t.Fatalf("after a rolled-back %d the next value is %d, want %d (a gap, not a reuse)", c, d, c+1)
	}

	// Concurrent sessions: unique, and increasing within each session.
	const sessions, each = 8, 100
	got := make([][]int64, sessions)
	var wg sync.WaitGroup
	errs := make(chan error, sessions)
	for i := range sessions {
		conn, err := sqlDB.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer conn.Close()
			for range each {
				var v int64
				if err := conn.QueryRowContext(ctx, stmt).Scan(&v); err != nil {
					errs <- err
					return
				}
				got[i] = append(got[i], v)
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent allocation: %v", err)
	}
	seen := map[int64]bool{}
	for i, vs := range got {
		for j, v := range vs {
			if seen[v] {
				t.Fatalf("token %d issued twice", v)
			}
			seen[v] = true
			if j > 0 && v <= vs[j-1] {
				t.Fatalf("session %d: token %d after %d", i, v, vs[j-1])
			}
		}
	}
	if len(seen) != sessions*each {
		t.Fatalf("%d distinct tokens, want %d", len(seen), sessions*each)
	}
}

func TestMigration00114_ListToken_DownUpAndGuard(t *testing.T) {
	sqlDB := openCfg(t, freshDatabase(t))
	p := afvhProvider(t, sqlDB)
	ctx := t.Context()
	if _, err := p.UpTo(ctx, listTokenBeforeVersion); err != nil {
		t.Fatalf("up to %d: %v", listTokenBeforeVersion, err)
	}
	shape := ledgerShape(t, sqlDB)
	if _, err := p.UpTo(ctx, listTokenAtVersion); err != nil {
		t.Fatalf("up to %d: %v", listTokenAtVersion, err)
	}
	stmt := listTokenAllocate(t)

	// No list state: down drops only the sequence; up again restarts at 1.
	allocateOn(t, ctx, sqlDB, stmt)
	allocateOn(t, ctx, sqlDB, stmt)
	if _, err := p.DownTo(ctx, listTokenBeforeVersion); err != nil {
		t.Fatalf("down with no list state: %v", err)
	}
	if got := listTokenSeqProps(t, sqlDB); got != "" {
		t.Fatalf("sequence left after down: %q", got)
	}
	if got := ledgerShape(t, sqlDB); got != shape {
		t.Fatalf("00114 down changed 00110 to 00113 objects:\n got %s\nwant %s", got, shape)
	}
	if _, err := p.UpTo(ctx, listTokenAtVersion); err != nil {
		t.Fatalf("up again: %v", err)
	}
	if got := allocateOn(t, ctx, sqlDB, stmt); got != 1 {
		t.Fatalf("first token after up again = %d, want 1 (a new epoch)", got)
	}

	f := newKeyLifetimeFixture(t, sqlDB)
	peer := f.peer()
	actor := "https://m114.example/users/l"
	f.upsert(actor, peer)
	lt := f.lifetime(actor)
	token := allocateOn(t, ctx, sqlDB, stmt)
	f.exec(`INSERT INTO federation_remote_encryption_key_lists (actor_uri, key_lifetime, peer_id, last_list_token, last_list_received_at)
		VALUES ($1, $2, $3, $4, '2026-12-01T00:00:00Z')`, actor, lt, peer, token)
	listRow := func() string {
		t.Helper()
		var s sql.NullString
		if err := sqlDB.QueryRowContext(ctx, `SELECT string_agg(concat_ws('|', actor_uri, key_lifetime, peer_id, last_list_token, last_list_received_at), E'\n' ORDER BY actor_uri)
			FROM federation_remote_encryption_key_lists`).Scan(&s); err != nil {
			t.Fatal(err)
		}
		return s.String
	}
	rows := listRow()
	props := listTokenSeqProps(t, sqlDB)

	unchanged := func(stage string) {
		t.Helper()
		if v := dbVersion(t, p); v != listTokenAtVersion {
			t.Fatalf("%s: version %d, want %d", stage, v, listTokenAtVersion)
		}
		if got := listTokenSeqProps(t, sqlDB); got != props {
			t.Fatalf("%s: sequence %q, want %q", stage, got, props)
		}
		if got := listRow(); got != rows {
			t.Fatalf("%s: list rows\n%s\nwant\n%s", stage, got, rows)
		}
		var comment sql.NullString
		if err := sqlDB.QueryRowContext(ctx, `SELECT obj_description(('public.' || $1)::regclass, 'pg_class')`, listTokenSeqName).Scan(&comment); err != nil || !comment.Valid {
			t.Fatalf("%s: sequence comment lost: %v", stage, err)
		}
	}
	refused := func(stage string) {
		t.Helper()
		_, err := p.DownTo(ctx, listTokenBeforeVersion)
		if code, _ := pgCode(err); code != "2BP01" {
			t.Fatalf("%s: down err %v, want dependent_objects_still_exist (2BP01)", stage, err)
		}
		unchanged(stage)
	}
	timedOut := func(stage string, start time.Time, err error) {
		t.Helper()
		took := time.Since(start)
		if code, _ := pgCode(err); code != "55P03" {
			t.Fatalf("%s: down err %v, want lock_not_available (55P03)", stage, err)
		}
		if took < 4500*time.Millisecond || took > 30*time.Second {
			t.Fatalf("%s: gave up after %v, want about 5s", stage, took)
		}
		unchanged(stage)
	}

	// Stored list state: refused, nothing changed.
	refused("list row")

	// A list write in flight: down waits at most the lock timeout, changes
	// nothing, and refuses once that write has committed.
	actor2 := "https://m114.example/users/m"
	f.upsert(actor2, peer)
	token2 := allocateOn(t, ctx, sqlDB, stmt)
	props = listTokenSeqProps(t, sqlDB)
	writer, err := sqlDB.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Rollback() // a no-op once committed or rolled back below
	if _, err := writer.ExecContext(ctx, `INSERT INTO federation_remote_encryption_key_lists (actor_uri, key_lifetime, peer_id, last_list_token, last_list_received_at)
		VALUES ($1, $2, $3, $4, '2026-12-02T00:00:00Z')`, actor2, f.lifetime(actor2), peer, token2); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	_, err = p.DownTo(ctx, listTokenBeforeVersion)
	timedOut("list write in flight", start, err)
	if err := writer.Commit(); err != nil {
		t.Fatal(err)
	}
	rows = listRow()
	refused("committed in-flight list write")

	// An allocating transaction in flight: down waits at most the lock
	// timeout and changes nothing, even after the list state is removed.
	f.exec(`DELETE FROM federation_remote_encryption_key_lists`) // fixture cleanup, not the migration
	rows = listRow()
	allocator, err := sqlDB.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer allocator.Rollback() // a no-op once committed or rolled back below
	inFlight := allocateOn(t, ctx, allocator, stmt)
	props = listTokenSeqProps(t, sqlDB)
	start = time.Now()
	_, err = p.DownTo(ctx, listTokenBeforeVersion)
	timedOut("allocation in flight", start, err)
	if err := allocator.Rollback(); err != nil {
		t.Fatal(err)
	}

	// Drained and empty: down succeeds; up again starts a new epoch below
	// every token of the old one, which is why down refuses while list
	// state exists.
	if _, err := p.DownTo(ctx, listTokenBeforeVersion); err != nil {
		t.Fatalf("down when drained and empty: %v", err)
	}
	if got := ledgerShape(t, sqlDB); got != shape {
		t.Fatalf("00114 down changed 00110 to 00113 objects:\n got %s\nwant %s", got, shape)
	}
	if _, err := p.UpTo(ctx, listTokenAtVersion); err != nil {
		t.Fatalf("up again: %v", err)
	}
	if got := allocateOn(t, ctx, sqlDB, stmt); got != 1 || got >= inFlight {
		t.Fatalf("first token of the new epoch = %d, want 1 (below the old epoch's %d)", got, inFlight)
	}
}
