// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// #73: the outbox side of a persistent peer block, against the test
// database, with the production peer registry making the block.
//
//   - The block retires every row still queued for the peer, a scheduled
//     retry included, as a failed row with the blocked reason, in the
//     block's transaction; rows of other peers are untouched.
//   - The dispatcher's enqueue adds no row for a blocked peer, and still
//     does for a paused one. An enqueue that holds the peer's share lock
//     makes a concurrent block wait; the block then retires the row the
//     enqueue added.
//   - Re-queue of a blocked peer's row is refused and leaves it failed;
//     after unblock and resume it is re-queued deliberately, once. A
//     paused peer's failed row is re-queued as before.
//   - At delivery time a blocked peer's row fails with its own local
//     reason, and nothing is sent.

package outbox_test

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/inbox"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/outbox"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/peer"
)

const blockedRetiredReason = "peer blocked by an administrator"

// blockFx is the association fixture with the production registry and
// a log of the control changes it reports.
type blockFx struct {
	*assocFixture
	reg *peer.Registry

	mu      sync.Mutex
	changes []peer.ControlChange
}

func newBlockFx(t *testing.T) *blockFx {
	t.Helper()
	f := &blockFx{assocFixture: newAssocFixture(t)}
	f.reg = peer.NewRegistry(f.pool, slog.New(slog.NewTextHandler(io.Discard, nil)), nil)
	f.reg.SetControlChangeAudit(func(_ context.Context, _ pgx.Tx, c peer.ControlChange) {
		f.mu.Lock()
		f.changes = append(f.changes, c)
		f.mu.Unlock()
	})
	return f
}

func (f *blockFx) setBlocked(id uuid.UUID, v bool) {
	f.t.Helper()
	if _, err := f.reg.Update(context.Background(), id, peer.UpdateInput{Blocked: &v, ActorUserRef: f.g1}); err != nil {
		f.t.Fatalf("blocked=%v: %v", v, err)
	}
}

func (f *blockFx) setEnabled(id uuid.UUID, v bool) {
	f.t.Helper()
	if _, err := f.reg.Update(context.Background(), id, peer.UpdateInput{Enabled: &v, ActorUserRef: f.g1}); err != nil {
		f.t.Fatalf("enabled=%v: %v", v, err)
	}
}

func (f *blockFx) takeChanges() []peer.ControlChange {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := f.changes
	f.changes = nil
	return out
}

// otherPeer is a second enabled, connected peer, removed at cleanup.
func (f *blockFx) otherPeer() uuid.UUID {
	f.t.Helper()
	var id uuid.UUID
	if err := f.pool.QueryRow(context.Background(), `INSERT INTO federation_peers (instance_url, display_name, instance_public_key,
		    trust_tier, encryption_policy, enabled, status, handshake_by_user_ref)
		 VALUES ($1, 'Other Peer', '', 'connected', 'plaintext', TRUE, 'connected', $2) RETURNING id`,
		"https://other-"+randHex(4)+".example", f.g1).Scan(&id); err != nil {
		f.t.Fatal(err)
	}
	f.t.Cleanup(func() {
		c := context.Background()
		_, _ = f.pool.Exec(c, `DELETE FROM federation_outbox WHERE peer_id = $1`, id)
		_, _ = f.pool.Exec(c, `DELETE FROM federation_peers WHERE id = $1`, id)
	})
	return id
}

type blockRow struct {
	Status, LastError string
	Attempts          int32
	Future            bool
}

func (f *blockFx) row(id uuid.UUID) blockRow {
	f.t.Helper()
	var r blockRow
	if err := f.pool.QueryRow(context.Background(), `SELECT status, COALESCE(last_error, ''), attempts, next_attempt_at > now()
		  FROM federation_outbox WHERE id = $1`, id).Scan(&r.Status, &r.LastError, &r.Attempts, &r.Future); err != nil {
		f.t.Fatal(err)
	}
	return r
}

// queue enqueues one broadcast row of a fresh Like to peerID and returns
// its id.
func (f *blockFx) queue(peerID uuid.UUID) uuid.UUID {
	f.t.Helper()
	act, _ := f.activity(f.g1, "Like")
	ctx := context.Background()
	tx, err := f.pool.Begin(ctx)
	if err != nil {
		f.t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	sen := "public"
	if err := outbox.EnqueueRecipient(ctx, outbox.New(tx), tx, pgtype.UUID{Bytes: act, Valid: true}, outbox.Recipient{PeerID: peerID}, &sen); err != nil {
		f.t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		f.t.Fatal(err)
	}
	var id uuid.UUID
	err = f.pool.QueryRow(ctx, `SELECT id FROM federation_outbox WHERE activity_id = $1 AND peer_id = $2`, act, peerID).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return uuid.Nil
	}
	if err != nil {
		f.t.Fatal(err)
	}
	return id
}

func (f *blockFx) admin() *outbox.AdminHandler {
	return outbox.NewAdminHandler(f.pool, inbox.New(f.pool), nil, nil, nil)
}

func TestBlock_RetiresQueuedRowsAndRefusesRequeueUntilUnblockedAndResumed(t *testing.T) {
	f := newBlockFx(t)
	ctx := context.Background()
	other := f.otherPeer()

	due := f.queue(f.peer)
	retry := f.queue(f.peer)
	// A scheduled retry: one attempt made, the next an hour away.
	if _, err := f.pool.Exec(ctx, `UPDATE federation_outbox SET attempts = 1, next_attempt_at = now() + interval '1 hour',
		    last_error = 'HTTP 503 (retryable)' WHERE id = $1`, retry); err != nil {
		t.Fatal(err)
	}
	unrelated := f.queue(other)
	if r := f.row(retry); r.Status != "queued" || !r.Future {
		t.Fatalf("fixture retry row %+v, want queued and not yet due", r)
	}

	f.setBlocked(f.peer, true)
	ch := f.takeChanges()
	if len(ch) != 1 || ch[0].RetiredOutbox != 2 || !ch[0].BlockChanged() {
		t.Fatalf("block changes %+v, want one block change retiring 2 rows", ch)
	}
	for _, id := range []uuid.UUID{due, retry} {
		if r := f.row(id); r.Status != "failed" || r.LastError != blockedRetiredReason {
			t.Fatalf("row %s after the block: %+v, want failed with %q", id, r, blockedRetiredReason)
		}
	}
	if r := f.row(unrelated); r.Status != "queued" {
		t.Fatalf("another peer's row changed: %+v", r)
	}

	// Re-queue is refused against the blocked peer and changes nothing.
	h := f.admin()
	if _, err := h.RequeueOutbox(ctx, nil, f.g1, retry); !errors.Is(err, outbox.ErrOutboxPeerBlocked) {
		t.Fatalf("requeue while blocked: err = %v, want ErrOutboxPeerBlocked", err)
	}
	if r := f.row(retry); r.Status != "failed" || r.Attempts != 1 {
		t.Fatalf("refused requeue changed the row: %+v", r)
	}
	// An unrelated row's own rules are unchanged: not failed, not re-queued.
	if _, err := h.RequeueOutbox(ctx, nil, f.g1, unrelated); !errors.Is(err, outbox.ErrOutboxNotFailed) {
		t.Fatalf("requeue of a queued row: err = %v, want ErrOutboxNotFailed", err)
	}

	// Unblock and resume replay nothing.
	f.setBlocked(f.peer, false)
	f.setEnabled(f.peer, true)
	for _, id := range []uuid.UUID{due, retry} {
		if r := f.row(id); r.Status != "failed" {
			t.Fatalf("row %s after unblock and resume: %+v, want still failed", id, r)
		}
	}

	// One deliberate recovery.
	got, err := h.RequeueOutbox(ctx, nil, f.g1, retry)
	if err != nil {
		t.Fatalf("requeue after unblock and resume: %v", err)
	}
	if got.Status != "queued" || got.Attempts != 0 {
		t.Fatalf("requeued row %+v, want queued with attempts 0", got)
	}
	if r := f.row(due); r.Status != "failed" {
		t.Fatalf("requeueing one row changed another: %+v", r)
	}
}

func TestBlock_RequeueOfAPausedPeerIsUnchanged(t *testing.T) {
	f := newBlockFx(t)
	ctx := context.Background()
	id := f.queue(f.peer)
	f.setEnabled(f.peer, false)
	if _, err := f.pool.Exec(ctx, `UPDATE federation_outbox SET status = 'failed', last_error = 'peer disabled or not connected at delivery time' WHERE id = $1`, id); err != nil {
		t.Fatal(err)
	}
	got, err := f.admin().RequeueOutbox(ctx, nil, f.g1, id)
	if err != nil || got.Status != "queued" {
		t.Fatalf("requeue of a paused peer's row: %v %+v, want queued", err, got)
	}
}

func TestBlock_EnqueueAddsNoRowForABlockedPeer(t *testing.T) {
	f := newBlockFx(t)

	// A paused peer still gets its row (the delivery gate fails it).
	f.setEnabled(f.peer, false)
	if id := f.queue(f.peer); id == uuid.Nil {
		t.Fatal("a paused peer got no outbox row")
	}
	f.setBlocked(f.peer, true)
	f.takeChanges()
	if id := f.queue(f.peer); id != uuid.Nil {
		t.Fatalf("a blocked peer got outbox row %s", id)
	}
	// Unblocked but still paused: rows are queued again, as for a pause.
	f.setBlocked(f.peer, false)
	if id := f.queue(f.peer); id == uuid.Nil {
		t.Fatal("an unblocked, paused peer got no outbox row")
	}
}

func TestBlock_WaitsForAnEnqueueAndRetiresItsRow(t *testing.T) {
	f := newBlockFx(t)
	ctx := context.Background()
	act, _ := f.activity(f.g1, "Like")

	// The dispatcher's transaction: the row is enqueued, the peer's share
	// lock held until commit.
	tx, err := f.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	sen := "public"
	if err := outbox.EnqueueRecipient(ctx, outbox.New(tx), tx, pgtype.UUID{Bytes: act, Valid: true}, outbox.Recipient{PeerID: f.peer}, &sen); err != nil {
		t.Fatal(err)
	}

	var done atomic.Bool
	blocked := make(chan error, 1)
	go func() {
		v := true
		_, err := f.reg.Update(context.Background(), f.peer, peer.UpdateInput{Blocked: &v, ActorUserRef: f.g1})
		done.Store(true)
		blocked <- err
	}()
	// The block waits on the peer's lock: observed in pg_stat_activity.
	deadline := time.Now().Add(10 * time.Second)
	for {
		var waiting int
		if err := f.pool.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity
			  WHERE datname = current_database() AND wait_event_type = 'Lock' AND query LIKE '%FROM federation_peers WHERE id = $1 FOR UPDATE%'`).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting > 0 {
			break
		}
		if done.Load() || time.Now().After(deadline) {
			t.Fatalf("the block did not wait for the enqueue (done=%v)", done.Load())
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-blocked; err != nil {
		t.Fatalf("block: %v", err)
	}
	var status, lastErr string
	if err := f.pool.QueryRow(ctx, `SELECT status, COALESCE(last_error, '') FROM federation_outbox WHERE activity_id = $1 AND peer_id = $2`,
		act, f.peer).Scan(&status, &lastErr); err != nil {
		t.Fatal(err)
	}
	if status != "failed" || lastErr != blockedRetiredReason {
		t.Fatalf("the enqueued row after the block: %s %q, want failed %q", status, lastErr, blockedRetiredReason)
	}
	if ch := f.takeChanges(); len(ch) != 1 || ch[0].RetiredOutbox != 1 {
		t.Fatalf("block changes %+v, want one retiring the enqueued row", ch)
	}
}

func TestBlock_DeliveryRecordsTheBlockedReasonAndSendsNothing(t *testing.T) {
	for _, rows := range []int{1, 2} { // the single and the batched path
		pool := openTestPool(t)
		var posts atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			posts.Add(1)
			w.WriteHeader(http.StatusAccepted)
		}))
		peerID := seedTwoQueuedForPeer(t, pool, srv.URL)
		if rows == 1 {
			if _, err := pool.Exec(context.Background(), `DELETE FROM federation_outbox WHERE id = (SELECT id FROM federation_outbox WHERE peer_id = $1 LIMIT 1)`, peerID); err != nil {
				t.Fatal(err)
			}
		}
		_, priv, _ := ed25519.GenerateKey(rand.Reader)
		w := outbox.NewWorker(outbox.DeliveryConfig{Interval: time.Hour, BatchSize: 100, RequestTimeout: 5 * time.Second},
			pool, &outbox.IdentitySigner{PrivateKey: priv, KeyURL: "https://local.example/instance#main-key"},
			func(_ context.Context, id uuid.UUID) (outbox.PeerInfo, error) {
				if id == peerID {
					return outbox.PeerInfo{ID: id, InstanceURL: srv.URL, Enabled: false, Connected: true, Blocked: true}, nil
				}
				return outbox.PeerInfo{ID: id}, errors.New("not this test's peer")
			}, slog.New(slog.NewTextHandler(io.Discard, nil)))
		wireTestActorSigner(t, w)
		w.RunOnce(context.Background())
		var n int
		if err := pool.QueryRow(context.Background(), `SELECT count(*) FROM federation_outbox
			  WHERE peer_id = $1 AND status = 'failed' AND last_error = 'peer blocked at delivery time'`, peerID).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n != rows || posts.Load() != 0 {
			t.Fatalf("%d row(s): %d failed with the blocked reason, %d POST(s) sent; want %d and 0", rows, n, posts.Load(), rows)
		}
		srv.Close()
	}
}
