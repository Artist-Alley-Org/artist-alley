// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// #1639: the lease watchdog (Service.RequeueStuck) and a lease that
// expires on a job's final attempt.
//
// Before the fix the watchdog returned every expired running row to
// pending, whatever its attempts. A job whose worker died on its last
// attempt became a pending row that no claim can take (ClaimNextJob
// requires attempts < max_attempts), that never failed, and that kept its
// in-flight idempotency key, so every later enqueue of the key was
// absorbed by it. These tests drive the real queue methods against
// Postgres. A worker that died is modelled by moving its row's lease
// into the past, which is the state the process leaves behind.
package jobs_test

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/jobs"
)

const (
	// exhaustedReason is the suffix the watchdog appends when the lease
	// of a final attempt expires.
	exhaustedReason = " [lease expired on the final attempt; no attempts left, failed by the lease watchdog]"
	// requeuedReason is the suffix it appends when attempts are left.
	requeuedReason = " [lease expired]"
)

// watchdogRig is one test's fixture: its own job type and key prefix, so
// it reads, claims and deletes only the rows it made.
type watchdogRig struct {
	t      *testing.T
	pool   *pgxpool.Pool
	svc    *jobs.Service
	typ    jobs.JobType
	prefix string
}

func newWatchdogRig(t *testing.T) *watchdogRig {
	t.Helper()
	pool := openTestPool(t)
	t.Cleanup(pool.Close) // registered first, so it runs after the row cleanup
	id := strings.ReplaceAll(uuid.NewString(), "-", "")[:12]
	r := &watchdogRig{
		t:      t,
		pool:   pool,
		svc:    jobs.NewService(pool, slog.New(slog.NewTextHandler(os.Stderr, nil)), jobs.NewRegistry()),
		typ:    jobs.JobType("watchdog_test_" + id),
		prefix: "watchdog-test:" + id + ":",
	}
	clean := func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM jobs WHERE type = $1`, string(r.typ))
	}
	clean()
	t.Cleanup(clean)
	return r
}

// enqueue adds a job of the rig's type with maxAttempts and an
// idempotency key (key "" for none).
func (r *watchdogRig) enqueue(maxAttempts int, key string) uuid.UUID {
	r.t.Helper()
	opts := jobs.EnqueueOpts{MaxAttempts: &maxAttempts}
	if key != "" {
		opts.IdempotencyKey = r.prefix + key
	}
	id, err := r.svc.Enqueue(r.t.Context(), r.typ, map[string]any{"fixture": "watchdog"}, opts)
	if err != nil {
		r.t.Fatalf("enqueue: %v", err)
	}
	return id
}

// claim claims the rig's next job as worker, which must be want.
func (r *watchdogRig) claim(worker string, want uuid.UUID) *jobs.Claim {
	r.t.Helper()
	c, err := r.svc.ClaimNext(r.t.Context(), worker, []jobs.JobType{r.typ})
	if err != nil {
		r.t.Fatalf("claim: %v", err)
	}
	if c == nil || c.ID != want {
		r.t.Fatalf("claim by %s: got %+v, want job %s", worker, c, want)
	}
	return c
}

// noClaim asserts that no job of the rig's type can be claimed.
func (r *watchdogRig) noClaim() {
	r.t.Helper()
	c, err := r.svc.ClaimNext(r.t.Context(), "aa://watchdog-test/probe", []jobs.JobType{r.typ})
	if err != nil {
		r.t.Fatalf("claim: %v", err)
	}
	if c != nil {
		r.t.Fatalf("job %s (attempt %d) was claimable", c.ID, c.Attempts)
	}
}

// workerDied moves the lease of a running job into the past, as a worker
// that died (or stopped heartbeating) leaves it.
func (r *watchdogRig) workerDied(id uuid.UUID) {
	r.t.Helper()
	tag, err := r.pool.Exec(r.t.Context(), `UPDATE jobs SET lease_expires_at = NOW() - INTERVAL '1 second'
		WHERE id = $1 AND status = 'running'`, id)
	if err != nil || tag.RowsAffected() != 1 {
		r.t.Fatalf("expire the lease of %s: %v (rows %d)", id, err, tag.RowsAffected())
	}
}

func (r *watchdogRig) watchdog() {
	r.t.Helper()
	if _, err := r.svc.RequeueStuck(r.t.Context()); err != nil {
		r.t.Fatalf("watchdog: %v", err)
	}
}

// jobRow is the persisted state of one job.
type jobRow struct {
	Status         string
	Attempts       int32
	MaxAttempts    int32
	ClaimedBy      *string
	ClaimedAt      bool
	LeaseSet       bool
	FinishedAt     bool
	LastError      *string
	Result         *string
	IdempotencyKey *string
}

func (r *watchdogRig) row(id uuid.UUID) jobRow {
	r.t.Helper()
	var j jobRow
	if err := r.pool.QueryRow(r.t.Context(), `SELECT status, attempts, max_attempts, claimed_by, claimed_at IS NOT NULL,
		lease_expires_at IS NOT NULL, finished_at IS NOT NULL, last_error, result::text, idempotency_key
		FROM jobs WHERE id = $1`, id).Scan(&j.Status, &j.Attempts, &j.MaxAttempts, &j.ClaimedBy, &j.ClaimedAt,
		&j.LeaseSet, &j.FinishedAt, &j.LastError, &j.Result, &j.IdempotencyKey); err != nil {
		r.t.Fatalf("read job %s: %v", id, err)
	}
	return j
}

// snapshot is the whole row, every column, for an unchanged-row check.
func (r *watchdogRig) snapshot(id uuid.UUID) string {
	r.t.Helper()
	var s string
	if err := r.pool.QueryRow(r.t.Context(), `SELECT to_jsonb(j)::text FROM jobs j WHERE id = $1`, id).Scan(&s); err != nil {
		r.t.Fatalf("snapshot %s: %v", id, err)
	}
	return s
}

func str(p *string) string {
	if p == nil {
		return "<nil>"
	}
	return *p
}

// TestWatchdog_FinalAttemptLeaseExpiryFailsTheJob: a job whose worker
// died on its final attempt is failed, with finished_at and the
// lease-exhaustion reason. Its attempts and key are kept, it is never
// claimable, the old worker's late completion, failure and heartbeat all
// lose, and the key it held is free for a new job.
func TestWatchdog_FinalAttemptLeaseExpiryFailsTheJob(t *testing.T) {
	r := newWatchdogRig(t)
	ctx := t.Context()
	id := r.enqueue(1, "final")
	old := "aa://watchdog-test/old"
	r.claim(old, id)
	r.workerDied(id)
	r.watchdog()

	got := r.row(id)
	if got.Status != "failed" || !got.FinishedAt || got.Attempts != 1 || got.MaxAttempts != 1 ||
		got.ClaimedBy != nil || got.ClaimedAt || got.LeaseSet || got.Result != nil ||
		str(got.LastError) != exhaustedReason || str(got.IdempotencyKey) != r.prefix+"final" {
		t.Fatalf("after the watchdog: %+v (last_error %q, key %q)", got, str(got.LastError), str(got.IdempotencyKey))
	}
	r.noClaim()

	// The old worker wakes up: none of its writes match the row any more.
	before := r.snapshot(id)
	if err := r.svc.Complete(ctx, id, old, json.RawMessage(`{"late":true}`)); !errors.Is(err, jobs.ErrLeaseLost) {
		t.Fatalf("late completion: %v, want ErrLeaseLost", err)
	}
	if err := r.svc.Fail(ctx, id, old, "late failure", false); !errors.Is(err, jobs.ErrLeaseLost) {
		t.Fatalf("late failure: %v, want ErrLeaseLost", err)
	}
	if err := r.svc.Heartbeat(ctx, id, old); !errors.Is(err, jobs.ErrLeaseLost) {
		t.Fatalf("late heartbeat: %v, want ErrLeaseLost", err)
	}
	if after := r.snapshot(id); after != before {
		t.Fatalf("the old worker changed the failed row:\nbefore %s\nafter  %s", before, after)
	}

	// The key is released: the same key now makes a new, claimable job.
	again := r.enqueue(1, "final")
	if again == id {
		t.Fatal("the enqueue was absorbed by the failed job")
	}
	if j := r.row(again); j.Status != "pending" || j.Attempts != 0 {
		t.Fatalf("new job with the released key: %+v", j)
	}
	r.claim("aa://watchdog-test/new", again)
}

// TestWatchdog_ExhaustedJobCanBeAdminRequeued: the failed row is one the
// existing admin requeue accepts, and the requeued job is claimable.
func TestWatchdog_ExhaustedJobCanBeAdminRequeued(t *testing.T) {
	r := newWatchdogRig(t)
	id := r.enqueue(1, "admin")
	r.claim("aa://watchdog-test/old", id)
	r.workerDied(id)
	r.watchdog()
	if j := r.row(id); j.Status != "failed" {
		t.Fatalf("after the watchdog: %+v", j)
	}
	if err := jobs.NewAdminHandler(r.pool).RequeueJob(t.Context(), id); err != nil {
		t.Fatalf("admin requeue: %v", err)
	}
	if j := r.row(id); j.Status != "pending" || j.Attempts != 0 || j.FinishedAt || j.LastError != nil ||
		str(j.IdempotencyKey) != r.prefix+"admin" {
		t.Fatalf("after the admin requeue: %+v", j)
	}
	r.claim("aa://watchdog-test/new", id)
}

// TestWatchdog_AttemptsLeftAreRequeuedAndTheLastExpiryFails: with
// attempts left, an expired lease still goes back to pending exactly as
// before and is claimed again; when the next attempt's lease expires too
// and none are left, the job fails, keeping both reasons.
func TestWatchdog_AttemptsLeftAreRequeuedAndTheLastExpiryFails(t *testing.T) {
	r := newWatchdogRig(t)
	ctx := t.Context()
	id := r.enqueue(2, "retry")
	first := "aa://watchdog-test/first"
	r.claim(first, id)
	r.workerDied(id)
	r.watchdog()
	if j := r.row(id); j.Status != "pending" || j.FinishedAt || j.Attempts != 1 || j.ClaimedBy != nil || j.ClaimedAt ||
		j.LeaseSet || str(j.LastError) != requeuedReason || str(j.IdempotencyKey) != r.prefix+"retry" {
		t.Fatalf("after the first expiry: %+v (last_error %q)", j, str(j.LastError))
	}

	second := "aa://watchdog-test/second"
	if c := r.claim(second, id); c.Attempts != 2 {
		t.Fatalf("second claim is attempt %d, want 2", c.Attempts)
	}
	// The first worker's late completion loses to the second claim.
	if err := r.svc.Complete(ctx, id, first, nil); !errors.Is(err, jobs.ErrLeaseLost) {
		t.Fatalf("first worker's late completion: %v, want ErrLeaseLost", err)
	}
	if j := r.row(id); j.Status != "running" || str(j.ClaimedBy) != second {
		t.Fatalf("after the late completion: %+v", j)
	}

	r.workerDied(id)
	r.watchdog()
	if j := r.row(id); j.Status != "failed" || !j.FinishedAt || j.Attempts != 2 || j.ClaimedBy != nil || j.LeaseSet ||
		str(j.LastError) != requeuedReason+exhaustedReason {
		t.Fatalf("after the final expiry: %+v (last_error %q)", j, str(j.LastError))
	}
	r.noClaim()
}

// TestWatchdog_LeavesLiveAndFinishedRowsAlone: an unexpired lease, a
// pending job, a done job and a cancelled job are not changed, even with
// an expired lease timestamp left on the done row; and a second watchdog
// run changes nothing it already handled.
func TestWatchdog_LeavesLiveAndFinishedRowsAlone(t *testing.T) {
	r := newWatchdogRig(t)
	ctx := t.Context()

	live := r.enqueue(1, "live")
	r.claim("aa://watchdog-test/live", live)

	done := r.enqueue(3, "done")
	r.claim("aa://watchdog-test/done", done)
	if err := r.svc.Complete(ctx, done, "aa://watchdog-test/done", json.RawMessage(`{"ok":true}`)); err != nil {
		t.Fatal(err)
	}
	// CompleteJob keeps lease_expires_at; let it lie in the past.
	if _, err := r.pool.Exec(ctx, `UPDATE jobs SET lease_expires_at = NOW() - INTERVAL '1 hour' WHERE id = $1`, done); err != nil {
		t.Fatal(err)
	}

	cancelled := r.enqueue(3, "cancelled")
	if err := jobs.NewAdminHandler(r.pool).CancelJob(ctx, cancelled); err != nil {
		t.Fatal(err)
	}

	exhausted := r.enqueue(1, "exhausted")
	r.claim("aa://watchdog-test/exhausted", exhausted)
	requeued := r.enqueue(3, "requeued")
	r.claim("aa://watchdog-test/requeued", requeued)
	r.workerDied(exhausted)
	r.workerDied(requeued)

	// Enqueued after every claim, so no claim above could take it.
	pending := r.enqueue(1, "pending")

	untouched := []uuid.UUID{live, done, cancelled, pending}
	before := map[uuid.UUID]string{}
	for _, id := range untouched {
		before[id] = r.snapshot(id)
	}
	r.watchdog()
	for _, id := range untouched {
		if after := r.snapshot(id); after != before[id] {
			t.Fatalf("the watchdog changed a row it must leave alone:\nbefore %s\nafter  %s", before[id], after)
		}
	}
	if j := r.row(exhausted); j.Status != "failed" {
		t.Fatalf("exhausted: %+v", j)
	}
	if j := r.row(requeued); j.Status != "pending" {
		t.Fatalf("requeued: %+v", j)
	}

	// Idempotent: a second run changes none of the rows.
	all := []uuid.UUID{live, done, cancelled, pending, exhausted, requeued}
	settled := map[uuid.UUID]string{}
	for _, id := range all {
		settled[id] = r.snapshot(id)
	}
	r.watchdog()
	for _, id := range all {
		if after := r.snapshot(id); after != settled[id] {
			t.Fatalf("a second watchdog run changed a row:\nbefore %s\nafter  %s", settled[id], after)
		}
	}
	if j := r.row(live); j.Status != "running" || str(j.ClaimedBy) != "aa://watchdog-test/live" || !j.LeaseSet {
		t.Fatalf("live job: %+v", j)
	}
}
