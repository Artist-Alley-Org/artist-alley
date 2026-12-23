// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

package preview

// #1639: setProcessingState writes only under the job's own live queue
// claim and only for the asset's current version. Every claim here is
// made by the real queue (jobs.Service.ClaimNext); the lifecycle cases
// use the queue's own Fail, Complete, RequeueStuck and admin requeue.
// Skips without AA_DB_PASSWORD, like the sibling suites.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"image"
	"image/png"
	"log/slog"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/assets"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/jobs"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/preview/dispatch"
)

// psfQueue is one test's private queue lane: a job type no other test
// uses, so every claim takes exactly the row the test enqueued.
type psfQueue struct {
	svc *jobs.Service
	typ jobs.JobType
}

func newPSFQueue(t *testing.T, pool *pgxpool.Pool) *psfQueue {
	t.Helper()
	q := &psfQueue{
		svc: jobs.NewService(pool, slog.New(slog.DiscardHandler), jobs.NewRegistry()),
		typ: jobs.JobType("test.processing_state." + uuid.NewString()),
	}
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM jobs WHERE type = $1`, string(q.typ)) })
	return q
}

func (q *psfQueue) enqueue(t *testing.T, p dispatch.Payload) uuid.UUID {
	t.Helper()
	id, err := q.svc.Enqueue(t.Context(), q.typ, p, jobs.EnqueueOpts{})
	if err != nil {
		t.Fatalf("enqueue: %v", err)
	}
	return id
}

func (q *psfQueue) claim(t *testing.T, worker string, want uuid.UUID) *jobs.Claim {
	t.Helper()
	c, err := q.svc.ClaimNext(t.Context(), worker, []jobs.JobType{q.typ})
	if err != nil || c == nil || c.ID != want {
		t.Fatalf("claim: %v %+v (want job %s)", err, c, want)
	}
	return c
}

type psfState struct {
	status   string
	attempts int32
	started  *time.Time
	finished *time.Time
	errText  *string
}

func psfStateOf(t *testing.T, pool *pgxpool.Pool, id uuid.UUID) psfState {
	t.Helper()
	var s psfState
	if err := pool.QueryRow(t.Context(), `SELECT processing_status, processing_attempts, processing_started_at, processing_finished_at, processing_error
		FROM assets WHERE id = $1`, id).Scan(&s.status, &s.attempts, &s.started, &s.finished, &s.errText); err != nil {
		t.Fatalf("read state: %v", err)
	}
	return s
}

func psfSame(x, y psfState) bool {
	eqT := func(a, b *time.Time) bool { return (a == nil) == (b == nil) && (a == nil || a.Equal(*b)) }
	return x.status == y.status && x.attempts == y.attempts && eqT(x.started, y.started) && eqT(x.finished, y.finished) &&
		(x.errText == nil) == (y.errText == nil)
}

func psfVersion(t *testing.T, pool *pgxpool.Pool, id uuid.UUID) uuid.UUID {
	t.Helper()
	var v uuid.UUID
	if err := pool.QueryRow(t.Context(), `SELECT current_version_id FROM assets WHERE id = $1`, id).Scan(&v); err != nil {
		t.Fatalf("read version: %v", err)
	}
	return v
}

func psfReconciles(t *testing.T, pool *pgxpool.Pool, hash string) int {
	t.Helper()
	var n int
	if err := pool.QueryRow(t.Context(), `SELECT count(*) FROM jobs WHERE type = 'asset.version_reconcile' AND payload->>'object_hash' = $1`, hash).Scan(&n); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM jobs WHERE type = 'asset.version_reconcile' AND payload->>'object_hash' = $1`, hash)
	})
	return n
}

func psfPNG(t *testing.T) []byte {
	t.Helper()
	img := image.NewNRGBA(image.Rect(0, 0, 24, 16))
	for i := range img.Pix {
		img.Pix[i] = byte(i * 13)
		if i%4 == 3 {
			img.Pix[i] = 0xff
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// psfAsset seeds a pending asset and its payload bound to its version.
func psfAsset(t *testing.T, rig *previewTestRig, ext string, body []byte) (uuid.UUID, dispatch.Payload) {
	t.Helper()
	id, hash := rig.seedPreviewAsset(t, ext, body)
	if _, err := rig.pool.Exec(t.Context(), `UPDATE assets SET processing_status = 'pending' WHERE id = $1`, id); err != nil {
		t.Fatal(err)
	}
	// The seed insert lands with the default status, which already asked
	// for a reconcile (00085's insert trigger). Clear it, so a count
	// afterwards measures only what the test's transitions request.
	if _, err := rig.pool.Exec(t.Context(), `DELETE FROM jobs WHERE type = 'asset.version_reconcile' AND payload->>'object_hash' = $1`, hash); err != nil {
		t.Fatal(err)
	}
	v := psfVersion(t, rig.pool, id)
	return id, dispatch.NewPayload(id, uuid.NullUUID{UUID: v, Valid: true}, hash, &ext, false)
}

func wantRefusal(t *testing.T, err error, reason string) {
	t.Helper()
	var r *stateRefusal
	if !errors.As(err, &r) || r.reason != reason {
		t.Fatalf("got %v, want refusal %q", err, reason)
	}
}

func TestSetProcessingState_TheLiveClaimOnTheCurrentVersionWrites(t *testing.T) {
	rig := newPreviewTestRig(t)
	q := newPSFQueue(t, rig.pool)
	id, p := psfAsset(t, rig, "png", []byte("x"))
	c := q.claim(t, "w1", q.enqueue(t, p))

	if err := setProcessingState(t.Context(), rig.pool, c, p, stateProcessing, ""); err != nil {
		t.Fatalf("processing: %v", err)
	}
	if s := psfStateOf(t, rig.pool, id); s.status != "processing" || s.attempts != 1 || s.started == nil {
		t.Fatalf("after processing: %+v", s)
	}
	if err := setProcessingState(t.Context(), rig.pool, c, p, stateReady, ""); err != nil {
		t.Fatalf("ready: %v", err)
	}
	if s := psfStateOf(t, rig.pool, id); s.status != "ready" || s.finished == nil {
		t.Fatalf("after ready: %+v", s)
	}
	if psfReconciles(t, rig.pool, p.FileHash) < 1 {
		t.Fatal("ready requested no reconcile")
	}
	// processing on a ready asset stays the quiet no-op it always was.
	wantRefusal(t, setProcessingState(t.Context(), rig.pool, c, p, stateProcessing, ""), refusedAlreadyReady)
}

// A Claim the queue did not make carries no fence and is refused before
// any database work, even when it copies a real job's id.
func TestSetProcessingState_AClaimWithoutTheQueueFenceIsRefused(t *testing.T) {
	rig := newPreviewTestRig(t)
	q := newPSFQueue(t, rig.pool)
	id, p := psfAsset(t, rig, "png", []byte("x"))
	jobID := q.enqueue(t, p)
	real := q.claim(t, "w1", jobID)
	before := psfStateOf(t, rig.pool, id)
	forged := &jobs.Claim{ID: real.ID, Type: real.Type, Payload: real.Payload, Attempts: real.Attempts, MaxAttempts: real.MaxAttempts}
	for _, c := range []*jobs.Claim{forged, nil} {
		wantRefusal(t, setProcessingState(t.Context(), rig.pool, c, p, stateReady, ""), refusedNoClaimFence)
	}
	if after := psfStateOf(t, rig.pool, id); !psfSame(before, after) {
		t.Fatalf("a refused transition changed the asset: %+v -> %+v", before, after)
	}
}

// Only the job row's live claim writes: not one whose lease has expired
// (with or without the watchdog having run), not one the worker already
// completed, and not an earlier claim of a row claimed again, including by
// the same stable worker id, with the attempt count reset by an admin.
func TestSetProcessingState_OnlyTheLiveClaimWrites(t *testing.T) {
	rig := newPreviewTestRig(t)
	expire := func(t *testing.T, job uuid.UUID) {
		t.Helper()
		if _, err := rig.pool.Exec(t.Context(), `UPDATE jobs SET lease_expires_at = now() - interval '1 second' WHERE id = $1`, job); err != nil {
			t.Fatal(err)
		}
	}
	refusedNoWrite := func(t *testing.T, id uuid.UUID, c *jobs.Claim, p dispatch.Payload) {
		t.Helper()
		before := psfStateOf(t, rig.pool, id)
		for _, to := range []processingState{stateProcessing, stateReady, stateFailed} {
			wantRefusal(t, setProcessingState(t.Context(), rig.pool, c, p, to, "late"), refusedClaimNotLive)
		}
		if after := psfStateOf(t, rig.pool, id); !psfSame(before, after) {
			t.Fatalf("a refused transition changed the asset: %+v -> %+v", before, after)
		}
		if n := psfReconciles(t, rig.pool, p.FileHash); n != 0 {
			t.Fatalf("a refused transition requested %d reconciles", n)
		}
	}

	t.Run("lease expired, no watchdog yet", func(t *testing.T) {
		q := newPSFQueue(t, rig.pool)
		id, p := psfAsset(t, rig, "png", []byte("x"))
		c := q.claim(t, "w1", q.enqueue(t, p))
		expire(t, c.ID)
		refusedNoWrite(t, id, c, p)
	})
	t.Run("watchdog requeued it", func(t *testing.T) {
		q := newPSFQueue(t, rig.pool)
		id, p := psfAsset(t, rig, "png", []byte("x"))
		c := q.claim(t, "w1", q.enqueue(t, p))
		expire(t, c.ID)
		if n, err := q.svc.RequeueStuck(t.Context()); err != nil || n < 1 {
			t.Fatalf("watchdog: %d %v", n, err)
		}
		refusedNoWrite(t, id, c, p)
	})
	t.Run("worker already completed it", func(t *testing.T) {
		q := newPSFQueue(t, rig.pool)
		id, p := psfAsset(t, rig, "png", []byte("x"))
		c := q.claim(t, "w1", q.enqueue(t, p))
		if err := q.svc.Complete(t.Context(), c.ID, "w1", nil); err != nil {
			t.Fatal(err)
		}
		refusedNoWrite(t, id, c, p)
	})
	t.Run("same worker id claims it again", func(t *testing.T) {
		q := newPSFQueue(t, rig.pool)
		id, p := psfAsset(t, rig, "png", []byte("x"))
		job := q.enqueue(t, p)
		c1 := q.claim(t, "w1", job)
		if err := q.svc.Fail(t.Context(), job, "w1", "retry", false); err != nil {
			t.Fatal(err)
		}
		c2 := q.claim(t, "w1", job)
		f1, _ := c1.Fence()
		f2, _ := c2.Fence()
		if f1.ClaimedBy != f2.ClaimedBy || f1.Attempt == f2.Attempt {
			t.Fatalf("fences %+v %+v: want the same worker id and a new attempt", f1, f2)
		}
		refusedNoWrite(t, id, c1, p)
		if err := setProcessingState(t.Context(), rig.pool, c2, p, stateReady, ""); err != nil {
			t.Fatalf("the live claim: %v", err)
		}
	})
	t.Run("admin reset the attempts and the same worker id claims it", func(t *testing.T) {
		q := newPSFQueue(t, rig.pool)
		id, p := psfAsset(t, rig, "png", []byte("x"))
		job := q.enqueue(t, p)
		c1 := q.claim(t, "w1", job)
		if err := q.svc.Fail(t.Context(), job, "w1", "dead", true); err != nil {
			t.Fatal(err)
		}
		if n, err := jobs.New(rig.pool).AdminRequeueJob(t.Context(), pgtype.UUID{Bytes: job, Valid: true}); err != nil || n != 1 {
			t.Fatalf("admin requeue: %d %v", n, err)
		}
		c2 := q.claim(t, "w1", job)
		f1, _ := c1.Fence()
		f2, _ := c2.Fence()
		if f1.ClaimedBy != f2.ClaimedBy || f1.Attempt != f2.Attempt || f1.ClaimedAt.Equal(f2.ClaimedAt) {
			t.Fatalf("fences %+v %+v: want the same worker id and attempt, a new claim time", f1, f2)
		}
		refusedNoWrite(t, id, c1, p)
		if err := setProcessingState(t.Context(), rig.pool, c2, p, stateReady, ""); err != nil {
			t.Fatalf("the live claim: %v", err)
		}
	})
}

// backendPID is the server process behind tx.
func backendPID(t *testing.T, tx pgx.Tx) int32 {
	t.Helper()
	var pid int32
	if err := tx.QueryRow(t.Context(), `SELECT pg_backend_pid()`).Scan(&pid); err != nil {
		t.Fatal(err)
	}
	return pid
}

// waitBlockedBy waits until a server process is waiting on a lock held by
// holder, as Postgres itself reports it (pg_blocking_pids), and returns
// that process. It is the proof that a statement is parked on the lock,
// not a guess from elapsed time.
func waitBlockedBy(t *testing.T, pool *pgxpool.Pool, holder int32) int32 {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		var pid int32
		err := pool.QueryRow(t.Context(), `SELECT pid FROM pg_stat_activity WHERE $1 = ANY(pg_blocking_pids(pid)) LIMIT 1`, holder).Scan(&pid)
		if err == nil {
			return pid
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			t.Fatal(err)
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("nothing waited on process %d's locks", holder)
	return 0
}

// stillBlockedBy reports whether pid is still waiting on holder's locks.
func stillBlockedBy(t *testing.T, pool *pgxpool.Pool, pid, holder int32) bool {
	t.Helper()
	var blocked bool
	if err := pool.QueryRow(t.Context(), `SELECT $2::INT = ANY(pg_blocking_pids($1::INT))`, pid, holder).Scan(&blocked); err != nil {
		t.Fatal(err)
	}
	return blocked
}

// leasePassed reports whether the database clock is past the job's lease.
// A read; it never touches the row.
func leasePassed(t *testing.T, pool *pgxpool.Pool, job uuid.UUID) bool {
	t.Helper()
	var passed bool
	if err := pool.QueryRow(t.Context(), `SELECT clock_timestamp() > lease_expires_at FROM jobs WHERE id = $1`, job).Scan(&passed); err != nil {
		t.Fatal(err)
	}
	return passed
}

func waitLeasePassed(t *testing.T, pool *pgxpool.Pool, job uuid.UUID) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for !leasePassed(t, pool, job) {
		if time.Now().After(deadline) {
			t.Fatal("the lease never passed")
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// psfPins counts the asset's version pins.
func psfPins(t *testing.T, pool *pgxpool.Pool, id uuid.UUID) int {
	t.Helper()
	var n int
	if err := pool.QueryRow(t.Context(), `SELECT count(*) FROM storage_pins p JOIN asset_versions v
		ON p.pin_subject_type = 'asset_version' AND p.pin_subject_id = v.id::text WHERE v.asset_id = $1`, id).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// holdTransition opens what setProcessingState's first two statements
// leave behind: the claim row held FOR SHARE and the asset row FOR NO KEY
// UPDATE.
func holdTransition(t *testing.T, pool *pgxpool.Pool, c *jobs.Claim, id uuid.UUID) (pgx.Tx, assets.LockPreviewJobClaimParams) {
	t.Helper()
	f, _ := c.Fence()
	tx, err := pool.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
	aq := assets.New(tx)
	claim := assets.LockPreviewJobClaimParams{JobID: pgtype.UUID{Bytes: f.JobID, Valid: true}, ClaimedBy: f.ClaimedBy, Attempt: f.Attempt,
		ClaimedAt: pgtype.Timestamptz{Time: f.ClaimedAt, Valid: true}}
	if _, err := aq.LockPreviewJobClaim(t.Context(), claim); err != nil {
		t.Fatalf("lock claim: %v", err)
	}
	if _, err := aq.LockAssetForPreviewState(t.Context(), pgtype.UUID{Bytes: id, Valid: true}); err != nil {
		t.Fatalf("lock asset: %v", err)
	}
	return tx, claim
}

func readyUnder(tx pgx.Tx, t *testing.T, id uuid.UUID, p dispatch.Payload, claim assets.LockPreviewJobClaimParams) int64 {
	t.Helper()
	n, err := assets.New(tx).MarkAssetReady(t.Context(), assets.MarkAssetReadyParams{ID: pgtype.UUID{Bytes: id, Valid: true}, FileHash: p.FileHash,
		VersionID: pgtype.UUID{Bytes: *p.VersionID, Valid: true}, JobID: claim.JobID, ClaimedBy: claim.ClaimedBy, Attempt: claim.Attempt, ClaimedAt: claim.ClaimedAt})
	if err != nil {
		t.Fatalf("write under the held claim: %v", err)
	}
	return n
}

// The transition's asset lock (#1520) is FOR NO KEY UPDATE: an ordinary
// reference to the asset (the FOR KEY SHARE a foreign key check takes, as
// a post update naming it as its cover does) neither waits for a held
// transition nor stops its write, so the two cannot deadlock; a
// replacement's lock, another transition's lock and an ordinary write of
// the asset still wait for it, as Postgres reports (pg_blocking_pids), and
// go on once it ends.
func TestSetProcessingState_TheAssetLockAdmitsAReferenceAndExcludesWriters(t *testing.T) {
	rig := newPreviewTestRig(t)
	q := newPSFQueue(t, rig.pool)
	id, p := psfAsset(t, rig, "png", []byte("x"))
	c := q.claim(t, "w1", q.enqueue(t, p))
	ctx := t.Context()

	t.Run("an ordinary reference to the asset does not wait", func(t *testing.T) {
		tx, claim := holdTransition(t, rig.pool, c, id)
		ref, err := rig.pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = ref.Rollback(context.Background()) }()
		// Defensive: a reference that had to wait for the held lock fails
		// here instead of hanging the test.
		if _, err := ref.Exec(ctx, `SET LOCAL lock_timeout = '5s'`); err != nil {
			t.Fatal(err)
		}
		if _, err := ref.Exec(ctx, `SELECT 1 FROM assets WHERE id = $1 FOR KEY SHARE`, id); err != nil {
			t.Fatalf("the foreign key check's lock waited for the transition: %v", err)
		}
		if _, err := ref.Exec(ctx, `INSERT INTO extraction_failure (asset_id, format, error_kind, message)
			 VALUES ($1, 'png', 'validation', 'processing-state lock test')`, id); err != nil {
			t.Fatalf("a row referencing the asset could not be written under the held transition: %v", err)
		}
		// With the reference still open, the transition's own write lands.
		if n := readyUnder(tx, t, id, p, claim); n != 1 {
			t.Fatalf("the transition's write under an open reference matched %d rows", n)
		}
		_ = ref.Rollback(ctx)
		_ = tx.Rollback(ctx)
	})

	for _, w := range []struct {
		name string
		run  func(context.Context) error
	}{
		{"a replacement's lock", func(ctx context.Context) error {
			tx, err := rig.pool.Begin(ctx)
			if err != nil {
				return err
			}
			defer func() { _ = tx.Rollback(context.Background()) }()
			_, err = assets.New(tx).LockAssetForReplace(ctx, pgtype.UUID{Bytes: id, Valid: true})
			return err
		}},
		{"another transition's lock", func(ctx context.Context) error {
			tx, err := rig.pool.Begin(ctx)
			if err != nil {
				return err
			}
			defer func() { _ = tx.Rollback(context.Background()) }()
			_, err = assets.New(tx).LockAssetForPreviewState(ctx, pgtype.UUID{Bytes: id, Valid: true})
			return err
		}},
		{"an ordinary write of the asset", func(ctx context.Context) error {
			_, err := rig.pool.Exec(ctx, `UPDATE assets SET updated_at = updated_at WHERE id = $1`, id)
			return err
		}},
	} {
		t.Run(w.name+" waits for the held transition", func(t *testing.T) {
			tx, _ := holdTransition(t, rig.pool, c, id)
			holder := backendPID(t, tx)
			done := make(chan error, 1)
			go func() { done <- w.run(context.Background()) }()
			waiter := waitBlockedBy(t, rig.pool, holder)
			if !stillBlockedBy(t, rig.pool, waiter, holder) {
				t.Fatalf("%s stopped waiting while the transition still held the asset", w.name)
			}
			if err := tx.Rollback(ctx); err != nil {
				t.Fatal(err)
			}
			if err := <-done; err != nil {
				t.Fatalf("%s after the transition ended: %v", w.name, err)
			}
		})
	}
}

// Nothing that changes the job row can land between a transition's claim
// check and its write, and the write itself checks the lease against the
// wall clock. Both lock directions, on real Postgres locks.
func TestSetProcessingState_NoQueueChangeInterleavesWithATransition(t *testing.T) {
	rig := newPreviewTestRig(t)

	// Positive control: while the lease is live, a transition holding the
	// claim makes the worker's completion wait, and its write lands.
	t.Run("a live-lease write lands while the queue waits", func(t *testing.T) {
		q := newPSFQueue(t, rig.pool)
		id, p := psfAsset(t, rig, "png", []byte("x"))
		c := q.claim(t, "w1", q.enqueue(t, p))
		tx, claim := holdTransition(t, rig.pool, c, id)
		holder := backendPID(t, tx)

		done := make(chan error, 1)
		go func() { done <- q.svc.Complete(context.Background(), c.ID, "w1", nil) }()
		waiter := waitBlockedBy(t, rig.pool, holder)
		if n := readyUnder(tx, t, id, p, claim); n != 1 {
			t.Fatalf("a live-lease write matched %d rows", n)
		}
		if !stillBlockedBy(t, rig.pool, waiter, holder) {
			t.Fatal("the completion stopped waiting before the transition ended")
		}
		if err := tx.Commit(t.Context()); err != nil {
			t.Fatal(err)
		}
		if err := <-done; err != nil {
			t.Fatalf("completion after the transition: %v", err)
		}
		if s := psfStateOf(t, rig.pool, id); s.status != "ready" {
			t.Fatalf("after: %+v", s)
		}
	})

	// A transition holding the claim makes the watchdog wait even once the
	// lease has passed; its write, now past the lease by the wall clock,
	// matches nothing and changes nothing. The watchdog moves the row only
	// when the transition's transaction ends.
	t.Run("past the lease the write matches nothing and the watchdog still waits", func(t *testing.T) {
		q := newPSFQueue(t, rig.pool)
		q.svc.LeaseSeconds = 2
		id, p := psfAsset(t, rig, "png", []byte("x"))
		c := q.claim(t, "w1", q.enqueue(t, p))
		before, pins := psfStateOf(t, rig.pool, id), psfPins(t, rig.pool, id)
		tx, claim := holdTransition(t, rig.pool, c, id)
		holder := backendPID(t, tx)
		waitLeasePassed(t, rig.pool, c.ID)

		done := make(chan int64, 1)
		go func() {
			n, _ := q.svc.RequeueStuck(context.Background())
			done <- n
		}()
		waiter := waitBlockedBy(t, rig.pool, holder)
		if n := readyUnder(tx, t, id, p, claim); n != 0 {
			t.Fatalf("a write past the lease matched %d rows", n)
		}
		if !stillBlockedBy(t, rig.pool, waiter, holder) {
			t.Fatal("the watchdog stopped waiting before the transition ended")
		}
		if err := tx.Commit(t.Context()); err != nil {
			t.Fatal(err)
		}
		if n := <-done; n < 1 {
			t.Fatalf("the watchdog released %d rows after the transition", n)
		}
		if after := psfStateOf(t, rig.pool, id); !psfSame(before, after) || psfPins(t, rig.pool, id) != pins {
			t.Fatalf("a write past the lease changed the asset: %+v -> %+v", before, after)
		}
		if n := psfReconciles(t, rig.pool, p.FileHash); n != 0 {
			t.Fatalf("a write past the lease requested %d reconciles", n)
		}
	})

	// A queue change in flight (the watchdog's own statement, not yet
	// committed) makes a transition wait; once it commits, the transition's
	// check runs again on the changed row and refuses.
	t.Run("a transition waits for the queue and then refuses", func(t *testing.T) {
		q := newPSFQueue(t, rig.pool)
		id, p := psfAsset(t, rig, "png", []byte("x"))
		c := q.claim(t, "w1", q.enqueue(t, p))
		before := psfStateOf(t, rig.pool, id)
		w, err := rig.pool.Begin(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = w.Rollback(context.Background()) }()
		holder := backendPID(t, w)
		if _, err := w.Exec(t.Context(), `UPDATE jobs SET status = 'pending', claimed_by = NULL, claimed_at = NULL, lease_expires_at = NULL,
			last_error = COALESCE(last_error, '') || ' [lease expired]' WHERE id = $1`, c.ID); err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() { done <- setProcessingState(context.Background(), rig.pool, c, p, stateReady, "") }()
		waitBlockedBy(t, rig.pool, holder)
		if err := w.Commit(t.Context()); err != nil {
			t.Fatal(err)
		}
		wantRefusal(t, <-done, refusedClaimNotLive)
		if after := psfStateOf(t, rig.pool, id); !psfSame(before, after) {
			t.Fatalf("a refused transition changed the asset: %+v -> %+v", before, after)
		}
	})
}

// The production entry point, with its lease running out while it waits
// for the asset row: another transaction holds the asset, the transition
// takes its live claim and parks on the asset (Postgres reports it blocked
// by that transaction before the lease ends), and the asset is released only
// after the database clock has passed the lease. The write then matches
// nothing: claim_not_live, nothing changed, nothing requested. The watchdog
// can then requeue the row, and the job claimed again writes normally.
func TestSetProcessingState_ALeaseThatEndsWhileWaitingForTheAssetWritesNothing(t *testing.T) {
	rig := newPreviewTestRig(t)
	q := newPSFQueue(t, rig.pool)
	q.svc.LeaseSeconds = 3
	id, p := psfAsset(t, rig, "png", []byte("x"))
	job := q.enqueue(t, p)
	c := q.claim(t, "w1", job)
	before, pins := psfStateOf(t, rig.pool, id), psfPins(t, rig.pool, id)

	h, err := rig.pool.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = h.Rollback(context.Background()) }()
	holder := backendPID(t, h)
	if _, err := h.Exec(t.Context(), `SELECT id FROM assets WHERE id = $1 FOR UPDATE`, id); err != nil {
		t.Fatal(err)
	}

	done := make(chan error, 1)
	go func() { done <- setProcessingState(context.Background(), rig.pool, c, p, stateReady, "") }()
	waitBlockedBy(t, rig.pool, holder)
	if leasePassed(t, rig.pool, job) {
		t.Fatal("the lease ended before the transition was seen waiting on the asset; nothing to prove")
	}
	waitLeasePassed(t, rig.pool, job)
	if err := h.Rollback(t.Context()); err != nil {
		t.Fatal(err)
	}
	wantRefusal(t, <-done, refusedClaimNotLive)
	if after := psfStateOf(t, rig.pool, id); !psfSame(before, after) || psfPins(t, rig.pool, id) != pins {
		t.Fatalf("a transition past its lease changed the asset: %+v -> %+v", before, after)
	}
	if n := psfReconciles(t, rig.pool, p.FileHash); n != 0 {
		t.Fatalf("a transition past its lease requested %d reconciles", n)
	}

	if n, err := q.svc.RequeueStuck(t.Context()); err != nil || n < 1 {
		t.Fatalf("watchdog after the transition: %d %v", n, err)
	}
	q.svc.LeaseSeconds = 300
	c2 := q.claim(t, "w1", job)
	if err := setProcessingState(t.Context(), rig.pool, c2, p, stateReady, ""); err != nil {
		t.Fatalf("the job claimed again: %v", err)
	}
	if s := psfStateOf(t, rig.pool, id); s.status != "ready" || s.finished == nil {
		t.Fatalf("after the job claimed again: %+v", s)
	}
}

// The ordinary raster job, under a real claim with a version-bound
// payload, finishes its asset exactly as before.
func TestRasterJob_UnderARealClaim_FinishesTheCurrentVersion(t *testing.T) {
	rig := newPreviewTestRig(t)
	q := newPSFQueue(t, rig.pool)
	id, p := psfAsset(t, rig, "png", psfPNG(t))
	h := NewRasterHandler(rig.pool, rig.storage, rig.sysCfg, rig.logger)
	if _, err := h.Handle(t.Context(), q.claim(t, "w1", q.enqueue(t, p))); err != nil {
		t.Fatalf("raster job: %v", err)
	}
	if s := psfStateOf(t, rig.pool, id); s.status != "ready" || s.attempts != 1 || s.finished == nil {
		t.Fatalf("after the raster job: %+v", s)
	}
}

// Video's two stages under real claims: the poster job leaves the state
// alone; the full job, as its own claim, finishes the asset. A full job for
// a version that is not current finishes nothing.
func TestVideoJobs_TwoStagesUnderRealClaims(t *testing.T) {
	rig := newPreviewTestRig(t)
	q := newPSFQueue(t, rig.pool)
	id, p := psfAsset(t, rig, "mp4", []byte("stand-in; the shims don't read it"))
	_, ffmpeg, ffprobe := videoShims(t, 600)

	poster := NewVideoPosterHandler(rig.pool, rig.storage, rig.sysCfg, rig.logger)
	poster.FFmpegPath, poster.FFprobePath, poster.TempDir = ffmpeg, ffprobe, t.TempDir()
	if _, err := poster.Handle(t.Context(), q.claim(t, "w1", q.enqueue(t, p))); err != nil {
		t.Fatalf("poster job: %v", err)
	}
	if s := psfStateOf(t, rig.pool, id); s.status != "pending" || s.attempts != 0 {
		t.Fatalf("the poster job moved the state: %+v", s)
	}

	full := NewVideoHandler(rig.pool, rig.storage, rig.sysCfg, rig.logger)
	full.FFmpegPath, full.FFprobePath, full.TempDir = ffmpeg, ffprobe, t.TempDir()
	stale := p
	other := uuid.New()
	stale.VersionID = &other
	if _, err := full.Handle(t.Context(), q.claim(t, "w1", q.enqueue(t, stale))); err != nil {
		t.Fatalf("stale full job: %v", err)
	}
	if s := psfStateOf(t, rig.pool, id); s.status != "pending" || s.attempts != 0 {
		t.Fatalf("a full job for another version moved the state: %+v", s)
	}
	raw, err := full.Handle(t.Context(), q.claim(t, "w1", q.enqueue(t, p)))
	if err != nil {
		t.Fatalf("full job: %v", err)
	}
	var res VideoResult
	_ = json.Unmarshal(raw, &res)
	if s := psfStateOf(t, rig.pool, id); s.status != "ready" || s.attempts != 1 {
		t.Fatalf("after the full job: %+v (result %+v)", s, res)
	}
}
