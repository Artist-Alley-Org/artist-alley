// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// #1581 (ADR 0105, accepted), the milestone 4 prerequisite: the two list-token
// primitives, AllocateKeyListToken and ApplyKeyListState, exercised directly
// on synthetic fixtures. Nothing in production calls either yet.
//
//   - the first list of a lifetime inserts, a newer token advances, and a
//     smaller or equal token is stale and changes nothing (no column, no new
//     row version);
//   - receipt time is metadata: a later token received earlier still wins
//     and moves last_list_received_at backwards;
//   - lifetimes are independent;
//   - allocation is unique across sessions and follows allocation order, not
//     commit order; an earlier token completing after a later one is dropped
//     as stale, harmlessly; a rolled-back allocation is a gap;
//   - adverse concurrent application, with the waiting applier observed
//     blocked before the holder commits: under the actor row lock and on the
//     statement's own conflict alike, whichever token the holder carries the
//     larger one ends up stored and nothing is lost.
//
// Skips without AA_DB_PASSWORD.

package remote

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

// listState is one federation_remote_encryption_key_lists row as stored,
// with its current row version.
type listState struct {
	peer     uuid.UUID
	token    int64
	received time.Time
	xmin     string
}

func (f *sweepFixture) listState(uri string, lifetime int64) (listState, bool) {
	f.t.Helper()
	var s listState
	err := f.pool.QueryRow(f.t.Context(), `SELECT peer_id, last_list_token, last_list_received_at, xmin::text
		FROM federation_remote_encryption_key_lists WHERE actor_uri = $1 AND key_lifetime = $2`, uri, lifetime).Scan(&s.peer, &s.token, &s.received, &s.xmin)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return listState{}, false
		}
		f.t.Fatal(err)
	}
	return s, true
}

// same reports whether two snapshots are the same stored row version.
func (s listState) same(o listState) bool {
	return s.peer == o.peer && s.token == o.token && s.received.Equal(o.received) && s.xmin == o.xmin
}

func listParams(uri string, lifetime int64, peer uuid.UUID, token int64, at time.Time) ApplyKeyListStateParams {
	return ApplyKeyListStateParams{ActorUri: uri, KeyLifetime: lifetime, PeerID: pgUUID(peer), ListToken: token,
		ReceivedAt: pgtype.Timestamptz{Time: at, Valid: true}}
}

var listT0 = time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)

func TestKeyListState_InsertAdvanceAndStale(t *testing.T) {
	pool := sweepPool(t)
	f := newSweepFixture(t, pool)
	ctx := t.Context()
	q := New(pool)
	uri, lt := f.actor("list-basic")
	k1, err := q.AllocateKeyListToken(ctx)
	if err != nil {
		t.Fatal(err)
	}
	k2, err := q.AllocateKeyListToken(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if k1 < 1 || k2 <= k1 {
		t.Fatalf("tokens %d then %d, want positive and increasing", k1, k2)
	}

	if _, ok := f.listState(uri, lt); ok {
		t.Fatal("list state before any application")
	}
	if n, err := q.ApplyKeyListState(ctx, listParams(uri, lt, f.peer, k1, listT0)); err != nil || n != 1 {
		t.Fatalf("first application: %d rows, %v; want 1 (inserted)", n, err)
	}
	if s, ok := f.listState(uri, lt); !ok || s.peer != f.peer || s.token != k1 || !s.received.Equal(listT0) {
		t.Fatalf("after insert: %+v %v", s, ok)
	}
	at2 := listT0.Add(time.Minute)
	if n, err := q.ApplyKeyListState(ctx, listParams(uri, lt, f.peer, k2, at2)); err != nil || n != 1 {
		t.Fatalf("newer token: %d rows, %v; want 1 (advanced)", n, err)
	}
	stored, _ := f.listState(uri, lt)
	if stored.token != k2 || !stored.received.Equal(at2) || stored.peer != f.peer {
		t.Fatalf("after advance: %+v", stored)
	}

	// Smaller and equal tokens are stale: zero rows, and the row keeps every
	// column and its row version.
	for _, c := range []struct {
		name  string
		token int64
		at    time.Time
	}{{"smaller token", k1, listT0.Add(time.Hour)}, {"equal token", k2, listT0.Add(2 * time.Hour)}} {
		if n, err := q.ApplyKeyListState(ctx, listParams(uri, lt, f.peer, c.token, c.at)); err != nil || n != 0 {
			t.Fatalf("%s: %d rows, %v; want 0 (stale)", c.name, n, err)
		}
		if got, _ := f.listState(uri, lt); !got.same(stored) {
			t.Fatalf("%s changed the list state: %+v, want %+v", c.name, got, stored)
		}
	}
}

func TestKeyListState_ReceiptTimeIsMetadataAndLifetimesAreIndependent(t *testing.T) {
	pool := sweepPool(t)
	f := newSweepFixture(t, pool)
	ctx := t.Context()
	q := New(pool)
	uri, lt := f.actor("list-time")
	var tok [4]int64
	for i := range tok {
		v, err := q.AllocateKeyListToken(ctx)
		if err != nil {
			t.Fatal(err)
		}
		tok[i] = v
	}

	// The later token was received an hour earlier: it still wins, and the
	// receipt time moves backwards.
	if n, err := q.ApplyKeyListState(ctx, listParams(uri, lt, f.peer, tok[0], listT0)); err != nil || n != 1 {
		t.Fatalf("first: %d, %v", n, err)
	}
	earlier := listT0.Add(-time.Hour)
	if n, err := q.ApplyKeyListState(ctx, listParams(uri, lt, f.peer, tok[1], earlier)); err != nil || n != 1 {
		t.Fatalf("later token received earlier: %d rows, %v; want 1", n, err)
	}
	if s, _ := f.listState(uri, lt); s.token != tok[1] || !s.received.Equal(earlier) {
		t.Fatalf("after a later token received earlier: %+v", s)
	}
	if n, err := q.ApplyKeyListState(ctx, listParams(uri, lt, f.peer, tok[0], listT0.Add(time.Hour))); err != nil || n != 0 {
		t.Fatalf("earlier token received later: %d rows, %v; want 0", n, err)
	}

	// Another lifetime of the same actor has its own state: a token below
	// this lifetime's stored one still inserts there, and advances only
	// against that lifetime's own token.
	other := staleLifetime(lt, 1)
	stored, _ := f.listState(uri, lt)
	if n, err := q.ApplyKeyListState(ctx, listParams(uri, other, f.peer, tok[0], listT0)); err != nil || n != 1 {
		t.Fatalf("other lifetime, smaller token: %d rows, %v; want 1 (inserted)", n, err)
	}
	if n, err := q.ApplyKeyListState(ctx, listParams(uri, other, f.peer, tok[2], listT0)); err != nil || n != 1 {
		t.Fatalf("other lifetime, newer token: %d rows, %v; want 1 (advanced)", n, err)
	}
	if s, _ := f.listState(uri, other); s.token != tok[2] {
		t.Fatalf("other lifetime token %d, want %d", s.token, tok[2])
	}
	if got, _ := f.listState(uri, lt); !got.same(stored) {
		t.Fatalf("applying to another lifetime changed this one: %+v, want %+v", got, stored)
	}
}

func TestKeyListState_AllocationOrderGapsAndReverseCompletion(t *testing.T) {
	pool := sweepPool(t)
	f := newSweepFixture(t, pool)
	ctx := t.Context()
	q := New(pool)
	uri, lt := f.actor("list-order")

	// A allocates first and commits last; B allocates second and commits
	// first. The tokens follow allocation order.
	txA, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer txA.Rollback(context.Background())
	a, err := New(txA).AllocateKeyListToken(ctx)
	if err != nil {
		t.Fatal(err)
	}
	txB, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer txB.Rollback(context.Background())
	b, err := New(txB).AllocateKeyListToken(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := txB.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := txA.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if a >= b {
		t.Fatalf("earlier allocation %d not below later allocation %d", a, b)
	}

	// Reverse completion: the later token is applied first; the earlier one,
	// completing afterwards, is stale and harmless.
	if n, err := q.ApplyKeyListState(ctx, listParams(uri, lt, f.peer, b, listT0)); err != nil || n != 1 {
		t.Fatalf("later token first: %d, %v", n, err)
	}
	if n, err := q.ApplyKeyListState(ctx, listParams(uri, lt, f.peer, a, listT0.Add(time.Minute))); err != nil || n != 0 {
		t.Fatalf("earlier token completing later: %d rows, %v; want 0", n, err)
	}
	if s, _ := f.listState(uri, lt); s.token != b {
		t.Fatalf("token %d after reverse completion, want %d", s.token, b)
	}

	// A rolled-back allocation is a gap: never issued again, and a later
	// token still applies.
	txC, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer txC.Rollback(context.Background())
	c, err := New(txC).AllocateKeyListToken(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := txC.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	d, err := q.AllocateKeyListToken(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if d <= c {
		t.Fatalf("after a rolled-back %d the next token is %d", c, d)
	}
	if n, err := q.ApplyKeyListState(ctx, listParams(uri, lt, f.peer, d, listT0)); err != nil || n != 1 {
		t.Fatalf("token after a gap: %d rows, %v; want 1", n, err)
	}

	// Concurrent sessions: unique, and increasing within each session.
	const sessions, each = 8, 50
	got := make([][]int64, sessions)
	errs := make(chan error, sessions)
	var wg sync.WaitGroup
	for i := range sessions {
		conn, err := pool.Acquire(ctx)
		if err != nil {
			t.Fatal(err)
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer conn.Release()
			cq := New(conn)
			for range each {
				v, err := cq.AllocateKeyListToken(ctx)
				if err != nil {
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
			if seen[v] || v == c {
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

// waitLockBlocked waits until backend pid is waiting on a heavyweight lock.
func waitLockBlocked(ctx context.Context, f *sweepFixture, pid int32) error {
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		var waiting bool
		if err := f.pool.QueryRow(ctx, `SELECT coalesce(wait_event_type = 'Lock', false) FROM pg_stat_activity WHERE pid = $1`, pid).Scan(&waiting); err != nil {
			return err
		}
		if waiting {
			return nil
		}
		time.Sleep(20 * time.Millisecond)
	}
	return fmt.Errorf("backend %d never waited on a lock", pid)
}

func TestKeyListState_AdverseConcurrentApplication(t *testing.T) {
	pool := sweepPool(t)
	f := newSweepFixture(t, pool)
	ctx := t.Context()
	q := New(pool)

	type outcome struct {
		n   int64
		err error
	}
	for _, c := range []struct {
		name        string
		actorLock   bool // both appliers take the actor row lock first
		holderLater bool // the lock holder carries the larger token
	}{
		{"actor lock, holder applies the later token", true, true},
		{"actor lock, holder applies the earlier token", true, false},
		{"statement conflict, holder applies the later token", false, true},
		{"statement conflict, holder applies the earlier token", false, false},
	} {
		func() {
			uri, lt := f.actor(fmt.Sprintf("list-race-%t-%t", c.actorLock, c.holderLater))
			k1, err := q.AllocateKeyListToken(ctx)
			if err != nil {
				t.Fatal(err)
			}
			k2, err := q.AllocateKeyListToken(ctx)
			if err != nil {
				t.Fatal(err)
			}
			holderTok, waiterTok := k1, k2
			if c.holderLater {
				holderTok, waiterTok = k2, k1
			}

			holder, err := pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			// One cleanup for every path out of this case, run before the next
			// case, the fixture's peer delete and pool.Close: roll the holder
			// back (a no-op once committed), which releases a blocked waiter,
			// then give the waiter a bounded time to exit.
			var exited chan struct{}
			defer func() {
				_ = holder.Rollback(context.Background())
				if exited == nil {
					return
				}
				select {
				case <-exited:
				case <-time.After(15 * time.Second):
					t.Errorf("%s: waiter still running 15s after the holder was released", c.name)
				}
			}()
			if c.actorLock {
				if _, err := New(holder).LockRemoteActorEncryptionKey(ctx, uri); err != nil {
					t.Fatalf("%s: holder lock: %v", c.name, err)
				}
			}
			if n, err := New(holder).ApplyKeyListState(ctx, listParams(uri, lt, f.peer, holderTok, listT0)); err != nil || n != 1 {
				t.Fatalf("%s: holder apply: %d, %v", c.name, n, err)
			}

			pids := make(chan int32, 1)
			done := make(chan outcome, 1)
			exited = make(chan struct{})
			go func() {
				defer close(exited)
				tx, err := pool.Begin(ctx)
				if err != nil {
					pids <- 0
					done <- outcome{err: err}
					return
				}
				defer tx.Rollback(context.Background())
				var pid int32
				if err := tx.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&pid); err != nil {
					pids <- 0
					done <- outcome{err: err}
					return
				}
				pids <- pid
				wq := New(tx)
				if c.actorLock {
					if _, err := wq.LockRemoteActorEncryptionKey(ctx, uri); err != nil {
						done <- outcome{err: err}
						return
					}
				}
				n, err := wq.ApplyKeyListState(ctx, listParams(uri, lt, f.peer, waiterTok, listT0.Add(time.Minute)))
				if err == nil {
					err = tx.Commit(ctx)
				}
				done <- outcome{n: n, err: err}
			}()

			pid := <-pids
			if pid == 0 {
				r := <-done
				t.Fatalf("%s: waiter setup: %v", c.name, r.err)
			}
			if err := waitLockBlocked(ctx, f, pid); err != nil {
				t.Fatalf("%s: %v", c.name, err)
			}
			select {
			case r := <-done:
				t.Fatalf("%s: waiter finished while the holder was open: %+v", c.name, r)
			default:
			}
			if err := holder.Commit(ctx); err != nil {
				t.Fatalf("%s: holder commit: %v", c.name, err)
			}
			var r outcome
			select {
			case r = <-done:
			case <-time.After(15 * time.Second):
				t.Fatalf("%s: waiter did not finish after the holder committed", c.name)
			}
			want := int64(0)
			if waiterTok > holderTok {
				want = 1
			}
			if r.err != nil || r.n != want {
				t.Fatalf("%s: waiter %d rows, %v; want %d", c.name, r.n, r.err, want)
			}
			if s, ok := f.listState(uri, lt); !ok || s.token != k2 {
				t.Fatalf("%s: stored token %d, want the larger %d", c.name, s.token, k2)
			}
		}()
	}
}
