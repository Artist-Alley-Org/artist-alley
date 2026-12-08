// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

package assets_test

// #1639: the operator preview retry (assets.PreviewRetryRequest, `aa
// reconcile-asset-versions -asset -preview-retry`) against real Postgres:
// what it classifies, what it queues, what it records, and how it behaves
// next to the preview workers' processing-state fence.

import (
	"context"
	"encoding/json"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/assets"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/audit"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/jobs"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/openapi"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/preview"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/sysconfig"
)

func (rr *reconcileRig) previewRetry(a uuid.UUID, version *uuid.UUID, apply bool, overdue time.Duration) *assets.PreviewRetry {
	rr.t.Helper()
	res, err := assets.PreviewRetryRequest(rr.ctx, rr.pool, a, version, apply, overdue, nil)
	if err != nil {
		rr.t.Fatalf("preview retry: %v", err)
	}
	return res
}

// retryAudits counts this version's preview-retry audit rows of eventType,
// and removes the asset's rows when the test ends.
func (rr *reconcileRig) retryAudits(a, version uuid.UUID, eventType string) int {
	rr.t.Helper()
	rr.t.Cleanup(func() {
		_, _ = rr.pool.Exec(context.Background(), `DELETE FROM audit_events WHERE event_type LIKE 'asset.version.preview_retry_%' AND metadata->>'asset_id' = $1`, a.String())
	})
	var n int
	if err := rr.pool.QueryRow(rr.ctx, `SELECT count(*) FROM audit_events WHERE event_type = $1 AND metadata->>'version_id' = $2`,
		eventType, version.String()).Scan(&n); err != nil {
		rr.t.Fatal(err)
	}
	return n
}

type previewJob struct {
	ID      uuid.UUID
	Type    string
	Status  string
	Key     *string
	Version *string
}

// previewJobsOf is every preview row for the asset, oldest first.
func (rr *reconcileRig) previewJobsOf(a uuid.UUID) []previewJob {
	rr.t.Helper()
	rows, err := rr.pool.Query(rr.ctx, `SELECT id, type, status, idempotency_key, payload->>'version_id' FROM jobs
		WHERE type LIKE 'preview.%' AND payload->>'asset_id' = $1 ORDER BY enqueued_at, id`, a.String())
	if err != nil {
		rr.t.Fatal(err)
	}
	out, err := pgx.CollectRows(rows, pgx.RowToStructByPos[previewJob])
	if err != nil {
		rr.t.Fatal(err)
	}
	return out
}

// claimJob claims exactly row id through the real queue, as a worker would
// (its priority is raised first so no other pending row of the type wins).
func (rr *reconcileRig) claimJob(id uuid.UUID, worker string) (*jobs.Claim, *jobs.Service) {
	rr.t.Helper()
	var typ string
	if err := rr.pool.QueryRow(rr.ctx, `UPDATE jobs SET priority = -2000000000 WHERE id = $1 RETURNING type`, id).Scan(&typ); err != nil {
		rr.t.Fatal(err)
	}
	svc := jobs.NewService(rr.pool, slog.New(slog.DiscardHandler), jobs.NewRegistry())
	c, err := svc.ClaimNext(rr.ctx, worker, []jobs.JobType{jobs.JobType(typ)})
	if err != nil || c == nil || c.ID != id {
		rr.t.Fatalf("claim %s: %v %+v", id, err, c)
	}
	return c, svc
}

// missingDraft is a pending draft whose preview job was never queued (the
// fixture's handler has no jobs service, as an upload whose enqueue failed).
func (rr *reconcileRig) missingDraft(owner int64) (uuid.UUID, uuid.UUID, string) {
	rr.t.Helper()
	h := rr.uploadPNG(owner, 26, 18)
	a := rr.createWithFile(owner, h)
	rr.clearJobsFor(a)
	hash, v, status := rr.assetRow(a)
	if hash != h || status != "pending" || len(rr.previewJobsOf(a)) != 0 {
		rr.t.Fatalf("missingDraft: %s %s %d jobs", hash, status, len(rr.previewJobsOf(a)))
	}
	return a, v, h
}

// replacedDraft is version 2 of an asset, with the preview job the
// replacement queued for it. Its bytes carry 24 random bytes each (the
// rig's upload), so many drafts of one owner never share bytes; nothing
// here renders them.
func (rr *reconcileRig) replacedDraft(owner int64) (a, v2 uuid.UUID, h2 string, job uuid.UUID) {
	rr.t.Helper()
	h1 := rr.freshUpload(owner, "replaced-v1")
	a = rr.createWithFile(owner, h1)
	rr.clearJobsFor(a)
	h2 = rr.freshUpload(owner, "replaced-v2")
	v2 = uuid.UUID(is201(rr.t, "replace", rr.replace(rr.identity(owner), a, h2, rr.receipt(owner, h2, nil, time.Hour), 1, "png")).Id)
	js := rr.previewJobsOf(a)
	if len(js) != 1 || js[0].Version == nil || *js[0].Version != v2.String() {
		rr.t.Fatalf("replacedDraft: jobs %+v", js)
	}
	return a, v2, h2, js[0].ID
}

func requireOutcome(t *testing.T, res *assets.PreviewRetry, want string) {
	t.Helper()
	if res.Outcome != want {
		t.Fatalf("outcome %s (%s), want %s; steps %+v", res.Outcome, res.Detail, want, res.Steps)
	}
}

// Missing initial-ingest work: the dry run writes nothing; apply needs the
// version and queues one bound job with one record; a repeated apply adds
// nothing; the queued job, run by the real raster handler under its real
// claim, ends processing and the ordinary reconcile seals the version.
func TestPreviewRetry_MissingIngestWork_RequestOnceThenTheOrdinaryPathSeals(t *testing.T) {
	rr := newReconcileRig(t)
	owner := rr.user("prv-missing")
	a, v, h := rr.missingDraft(owner)

	dry := rr.previewRetry(a, nil, false, 0)
	requireOutcome(t, dry, assets.PreviewRetryEligible)
	if len(dry.Steps) != 1 || dry.Steps[0].State != assets.PreviewStepMissing || dry.Steps[0].Action != "queue" || !dry.Steps[0].Driver {
		t.Fatalf("dry run steps %+v", dry.Steps)
	}
	if *dry.VersionID != v || dry.OriginalHash != h || dry.ProcessingStatus != "pending" {
		t.Fatalf("dry run: %+v", dry)
	}
	if n := len(rr.previewJobsOf(a)); n != 0 || rr.retryAudits(a, v, audit.EventAssetVersionPreviewRetryRequested) != 0 {
		t.Fatal("the dry run wrote")
	}
	if _, err := assets.PreviewRetryRequest(rr.ctx, rr.pool, a, nil, true, 0, nil); err == nil {
		t.Fatal("apply without the expected version")
	}
	wrong := uuid.New()
	requireOutcome(t, rr.previewRetry(a, &wrong, true, 0), assets.PreviewRetryVersionMismatch)

	res := rr.previewRetry(a, &v, true, 0)
	requireOutcome(t, res, assets.PreviewRetryEligible)
	js := rr.previewJobsOf(a)
	if !res.Requested || res.AuditEventID == nil || len(js) != 1 || js[0].Type != string(jobs.TypePreviewRaster) ||
		js[0].Key == nil || *js[0].Key != "preview-retry:"+v.String() || js[0].Version == nil || *js[0].Version != v.String() ||
		res.Steps[0].RequestedJobID == nil || *res.Steps[0].RequestedJobID != js[0].ID {
		t.Fatalf("apply: %+v jobs %+v", res, js)
	}
	if n := rr.retryAudits(a, v, audit.EventAssetVersionPreviewRetryRequested); n != 1 {
		t.Fatalf("%d request records", n)
	}
	// A restart or a second operator: the queued work is found, nothing added.
	again := rr.previewRetry(a, &v, true, 0)
	requireOutcome(t, again, assets.PreviewRetryQueued)
	if len(rr.previewJobsOf(a)) != 1 || rr.retryAudits(a, v, audit.EventAssetVersionPreviewRetryRequested) != 1 || again.AuditEventID != nil {
		t.Fatal("a repeated apply added work or records")
	}

	c, _ := rr.claimJob(js[0].ID, "w1")
	h1 := preview.NewRasterHandler(rr.pool, rr.h.Storage, sysconfig.NewStore(rr.pool), slog.New(slog.DiscardHandler))
	if _, err := h1.Handle(rr.ctx, c); err != nil {
		t.Fatalf("raster job: %v", err)
	}
	if _, _, status := rr.assetRow(a); status != "ready" || rr.reconcileJobs(h) < 1 {
		t.Fatalf("after the retried job: %s", status)
	}
	rr.reconcile(h)
	if !rr.sealed(v) {
		t.Fatal("the version was not sealed after its retried processing ended")
	}
	if _, cur, _ := rr.assetRow(a); cur != v {
		t.Fatal("the current version moved")
	}
}

// The terminal job's state decides: live (even overdue), an expired lease,
// queued or scheduled work refuse; exhausted, failed, cancelled and done
// (while the draft is still pending) are eligible, and the old row stays.
func TestPreviewRetry_ReplacementWorkStates(t *testing.T) {
	rr := newReconcileRig(t)
	owner := rr.user("prv-states")

	t.Run("queued", func(t *testing.T) {
		a, _, _, job := rr.replacedDraft(owner)
		res := rr.previewRetry(a, nil, false, 0)
		requireOutcome(t, res, assets.PreviewRetryQueued)
		if len(res.Steps[0].JobIDs) != 1 || res.Steps[0].JobIDs[0] != job {
			t.Fatalf("steps %+v", res.Steps)
		}
	})
	t.Run("scheduled", func(t *testing.T) {
		a, _, _, job := rr.replacedDraft(owner)
		rr.execJobs(`UPDATE jobs SET scheduled_for = now() + interval '1 hour' WHERE id = $1`, job)
		requireOutcome(t, rr.previewRetry(a, nil, false, 0), assets.PreviewRetryScheduled)
	})
	t.Run("live, and overdue but still protected", func(t *testing.T) {
		a, v, _, job := rr.replacedDraft(owner)
		rr.claimJob(job, "w1")
		res := rr.previewRetry(a, &v, true, 0)
		requireOutcome(t, res, assets.PreviewRetryLiveClaim)
		if res.Steps[0].Overdue {
			t.Fatal("a fresh claim reported overdue")
		}
		time.Sleep(20 * time.Millisecond)
		res = rr.previewRetry(a, &v, true, time.Millisecond)
		requireOutcome(t, res, assets.PreviewRetryLiveClaim)
		if !res.Steps[0].Overdue || len(rr.previewJobsOf(a)) != 1 {
			t.Fatalf("overdue live claim: %+v", res.Steps)
		}
	})
	t.Run("lease expired, the watchdog's", func(t *testing.T) {
		a, v, _, job := rr.replacedDraft(owner)
		rr.claimJob(job, "w1")
		rr.execJobs(`UPDATE jobs SET lease_expires_at = now() - interval '1 second' WHERE id = $1`, job)
		requireOutcome(t, rr.previewRetry(a, &v, true, 0), assets.PreviewRetryLeaseExpired)
		if len(rr.previewJobsOf(a)) != 1 {
			t.Fatal("queued work under an expired lease")
		}
	})
	eligible := func(t *testing.T, a, v, old uuid.UUID, state string) {
		t.Helper()
		res := rr.previewRetry(a, &v, true, 0)
		requireOutcome(t, res, assets.PreviewRetryEligible)
		if res.Steps[0].State != state || !res.Requested {
			t.Fatalf("steps %+v", res.Steps)
		}
		js := rr.previewJobsOf(a)
		if len(js) != 2 || js[0].ID != old || js[1].Key == nil {
			t.Fatalf("jobs %+v: want the old row kept and one retry row", js)
		}
	}
	t.Run("exhausted", func(t *testing.T) {
		a, v, _, job := rr.replacedDraft(owner)
		rr.execJobs(`UPDATE jobs SET attempts = max_attempts WHERE id = $1`, job)
		eligible(t, a, v, job, assets.PreviewStepExhausted)
		var status string
		var attempts, max int32
		if err := rr.pool.QueryRow(rr.ctx, `SELECT status, attempts, max_attempts FROM jobs WHERE id = $1`, job).Scan(&status, &attempts, &max); err != nil ||
			status != "pending" || attempts != max {
			t.Fatalf("the exhausted row changed: %s %d/%d %v", status, attempts, max, err)
		}
	})
	t.Run("failed", func(t *testing.T) {
		a, v, _, job := rr.replacedDraft(owner)
		_, svc := rr.claimJob(job, "w1")
		if err := svc.Fail(rr.ctx, job, "w1", "boom", true); err != nil {
			t.Fatal(err)
		}
		eligible(t, a, v, job, assets.PreviewStepFailed)
	})
	t.Run("cancelled", func(t *testing.T) {
		a, v, _, job := rr.replacedDraft(owner)
		if n, err := jobs.New(rr.pool).AdminCancelJob(rr.ctx, pgtype.UUID{Bytes: job, Valid: true}); err != nil || n != 1 {
			t.Fatal(n, err)
		}
		eligible(t, a, v, job, assets.PreviewStepCancelled)
	})
	t.Run("done while the draft is still pending", func(t *testing.T) {
		a, v, _, job := rr.replacedDraft(owner)
		_, svc := rr.claimJob(job, "w1")
		if err := svc.Complete(rr.ctx, job, "w1", nil); err != nil {
			t.Fatal(err)
		}
		eligible(t, a, v, job, assets.PreviewStepDone)
	})
}

// A to B to A: version 3 holds version 1's bytes. Version 1's live work, a
// legacy row for those bytes (two versions hold them, so it is ambiguous)
// and another origin's row never stand in for version 3's.
func TestPreviewRetry_ABA_OnlyThisVersionsWorkCounts(t *testing.T) {
	rr := newReconcileRig(t)
	owner := rr.user("prv-aba")
	ctx := rr.identity(owner)
	hA := rr.uploadPNG(owner, 28, 20)
	a := rr.createWithFile(owner, hA)
	rr.clearJobsFor(a)
	_, v1, _ := rr.assetRow(a)
	hB := rr.uploadPNG(owner, 20, 14)
	is201(t, "A to B", rr.replace(ctx, a, hB, rr.receipt(owner, hB, nil, time.Hour), 1, "png"))
	v3 := uuid.UUID(is201(t, "B to A", rr.replace(ctx, a, hA, rr.receipt(owner, hA, nil, time.Hour), 2, "png")).Id)
	var own uuid.UUID
	for _, j := range rr.previewJobsOf(a) {
		if j.Version != nil && *j.Version == v3.String() {
			own = j.ID
		}
	}
	_, svc := rr.claimJob(own, "w1")
	if err := svc.Fail(rr.ctx, own, "w1", "boom", true); err != nil {
		t.Fatal(err)
	}
	ins := func(payload string, origin *uuid.UUID) uuid.UUID {
		var id uuid.UUID
		if err := rr.pool.QueryRow(rr.ctx, `INSERT INTO jobs (type, payload, origin_server_id) VALUES ('preview.raster', $1::jsonb, $2) RETURNING id`, payload, origin).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	legacy := ins(`{"asset_id":"`+a.String()+`","file_hash":"`+hA+`","file_extension":"png"}`, nil)
	v1live := ins(`{"asset_id":"`+a.String()+`","file_hash":"`+hA+`","file_extension":"png","version_id":"`+v1.String()+`"}`, nil)
	rr.claimJob(v1live, "w2")
	other := uuid.New()
	remote := ins(`{"asset_id":"`+a.String()+`","file_hash":"`+hA+`","file_extension":"png","version_id":"`+v3.String()+`"}`, &other)

	res := rr.previewRetry(a, &v3, false, 0)
	requireOutcome(t, res, assets.PreviewRetryEligible)
	if res.Steps[0].State != assets.PreviewStepFailed || len(res.Steps[0].JobIDs) != 1 || res.Steps[0].JobIDs[0] != own {
		t.Fatalf("version 3's work: %+v (legacy %s, v1 %s, remote %s must not count)", res.Steps, legacy, v1live, remote)
	}
}

// A legacy row (no version id) counts as this version's work when only this
// version holds its bytes.
func TestPreviewRetry_LegacyRowOfUnambiguousBytesCounts(t *testing.T) {
	rr := newReconcileRig(t)
	a, _, h := rr.missingDraft(rr.user("prv-legacy"))
	var id uuid.UUID
	if err := rr.pool.QueryRow(rr.ctx, `INSERT INTO jobs (type, payload) VALUES ('preview.raster', $1::jsonb) RETURNING id`,
		`{"asset_id":"`+a.String()+`","file_hash":"`+h+`","file_extension":"png"}`).Scan(&id); err != nil {
		t.Fatal(err)
	}
	res := rr.previewRetry(a, nil, false, 0)
	requireOutcome(t, res, assets.PreviewRetryQueued)
	if res.Steps[0].JobIDs[0] != id {
		t.Fatalf("steps %+v", res.Steps)
	}
}

// Video: the full ladder is the terminal step, not the poster. Steps with
// active work are kept; the others are queued.
func TestPreviewRetry_VideoStepsByType(t *testing.T) {
	rr := newReconcileRig(t)
	owner := rr.user("prv-video")
	h, _ := rr.upload(owner, "video")
	rr.track(h)
	ext := "mp4"
	resp, err := rr.h.CreateAsset(rr.identity(owner), openapi.CreateAssetRequestObject{Body: &openapi.AssetCreate{
		Title: "preview retry video", AssetType: 1, FileHash: &h, FileExtension: &ext}})
	if err != nil {
		t.Fatal(err)
	}
	a := uuid.UUID(resp.(openapi.CreateAsset201JSONResponse).Id)
	t.Cleanup(func() { _, _ = rr.pool.Exec(context.Background(), `DELETE FROM assets WHERE id = $1`, a) })
	rr.clearJobsFor(a)
	_, v, status := rr.assetRow(a)
	if status != "pending" {
		t.Fatalf("video asset %s", status)
	}

	res := rr.previewRetry(a, nil, false, 0)
	requireOutcome(t, res, assets.PreviewRetryEligible)
	if len(res.Steps) != 2 || res.Steps[0].Type != jobs.TypePreviewVideoPoster || res.Steps[0].Driver ||
		res.Steps[1].Type != jobs.TypePreviewVideo || !res.Steps[1].Driver {
		t.Fatalf("video plan %+v", res.Steps)
	}

	// The poster is queued (active); the full ladder failed.
	var poster uuid.UUID
	pl := `{"asset_id":"` + a.String() + `","file_hash":"` + h + `","file_extension":"mp4","version_id":"` + v.String() + `"}`
	if err := rr.pool.QueryRow(rr.ctx, `INSERT INTO jobs (type, payload) VALUES ('preview.video.poster', $1::jsonb) RETURNING id`, pl).Scan(&poster); err != nil {
		t.Fatal(err)
	}
	var full uuid.UUID
	if err := rr.pool.QueryRow(rr.ctx, `INSERT INTO jobs (type, payload, status, finished_at) VALUES ('preview.video', $1::jsonb, 'failed', now()) RETURNING id`, pl).Scan(&full); err != nil {
		t.Fatal(err)
	}
	res = rr.previewRetry(a, &v, true, 0)
	requireOutcome(t, res, assets.PreviewRetryEligible)
	if res.Steps[0].Action != "keep" || res.Steps[0].RequestedJobID != nil || res.Steps[1].Action != "queue" || res.Steps[1].RequestedJobID == nil {
		t.Fatalf("steps %+v", res.Steps)
	}
	n := 0
	for _, j := range rr.previewJobsOf(a) {
		if j.Key != nil {
			n++
			if j.Type != string(jobs.TypePreviewVideo) {
				t.Fatalf("queued %s; the poster had active work", j.Type)
			}
		}
	}
	if n != 1 {
		t.Fatalf("%d retry rows", n)
	}
}

// Concurrent applies for one draft queue one job and one record.
func TestPreviewRetry_ConcurrentAppliesQueueOnce(t *testing.T) {
	rr := newReconcileRig(t)
	a, v, _ := rr.missingDraft(rr.user("prv-concurrent"))
	var wg sync.WaitGroup
	results := make([]*assets.PreviewRetry, 4)
	for i := range results {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			res, err := assets.PreviewRetryRequest(context.Background(), rr.pool, a, &v, true, 0, nil)
			if err != nil {
				t.Error(err)
				return
			}
			results[i] = res
		}(i)
	}
	wg.Wait()
	requested := 0
	for _, r := range results {
		if r != nil && r.Requested {
			requested++
		} else if r != nil && r.Outcome != assets.PreviewRetryQueued {
			t.Fatalf("a concurrent apply: %s", r.Outcome)
		}
	}
	if requested != 1 || len(rr.previewJobsOf(a)) != 1 || rr.retryAudits(a, v, audit.EventAssetVersionPreviewRetryRequested) != 1 {
		t.Fatalf("%d requests, %d jobs", requested, len(rr.previewJobsOf(a)))
	}
}

// A stable refusal is recorded once; repeating it, or a dry run, adds
// nothing; a refusal due to active work is never recorded.
func TestPreviewRetry_StableRefusalIsRecordedOnce(t *testing.T) {
	rr := newReconcileRig(t)
	a, v, h := rr.missingDraft(rr.user("prv-refuse"))
	rr.execJobs(`UPDATE storage_variants SET fixity_status = 'mismatch' WHERE object_hash = $1 AND variant_key = 'original'`, h)
	requireOutcome(t, rr.previewRetry(a, nil, false, 0), assets.PreviewRetryOriginalUnverified)
	if rr.retryAudits(a, v, audit.EventAssetVersionPreviewRetryRefused) != 0 {
		t.Fatal("a dry run recorded")
	}
	first := rr.previewRetry(a, &v, true, 0)
	requireOutcome(t, first, assets.PreviewRetryOriginalUnverified)
	if first.AuditEventID == nil || first.Requested || rr.retryAudits(a, v, audit.EventAssetVersionPreviewRetryRefused) != 1 {
		t.Fatalf("first refusal: %+v", first)
	}
	again := rr.previewRetry(a, &v, true, 0)
	if again.AuditEventID != nil || rr.retryAudits(a, v, audit.EventAssetVersionPreviewRetryRefused) != 1 || len(rr.previewJobsOf(a)) != 0 {
		t.Fatal("a repeated refusal was recorded again, or work was queued")
	}
}

// Drafts the mode does not handle: processing ended (the default terminal
// mode's), sealed.
func TestPreviewRetry_TerminalAndSealedDraftsAreRefused(t *testing.T) {
	rr := newReconcileRig(t)
	owner := rr.user("prv-terminal")
	a, v, h := rr.terminalDraft(owner, "failed")
	requireOutcome(t, rr.previewRetry(a, &v, true, 0), assets.PreviewRetryProcessingEnded)
	rr.reconcile(h)
	if !rr.sealed(v) {
		t.Fatal("setup: not sealed")
	}
	rr.setProcessing(a, "pending")
	requireOutcome(t, rr.previewRetry(a, &v, true, 0), assets.PreviewRetryAlreadySealed)
	if len(rr.previewJobsOf(a)) != 0 {
		t.Fatal("work queued for a refused draft")
	}
}

// Lock order next to the processing-state fence (a preview worker holds its
// job row, then locks the asset). The retry locks the asset and only reads
// job rows, so it never waits on a held job row; and when a transition
// holds the asset, the retry waits for it and then decides on what it sees.
func TestPreviewRetry_LockOrderWithTheProcessingFence(t *testing.T) {
	rr := newReconcileRig(t)
	owner := rr.user("prv-locks")
	pid := func(tx pgx.Tx) int32 {
		var p int32
		if err := tx.QueryRow(rr.ctx, `SELECT pg_backend_pid()`).Scan(&p); err != nil {
			t.Fatal(err)
		}
		return p
	}
	blockedBy := func(holder int32) bool {
		deadline := time.Now().Add(10 * time.Second)
		for time.Now().Before(deadline) {
			var n int
			if err := rr.pool.QueryRow(rr.ctx, `SELECT count(*) FROM pg_stat_activity WHERE $1 = ANY(pg_blocking_pids(pid))`, holder).Scan(&n); err != nil {
				t.Fatal(err)
			}
			if n > 0 {
				return true
			}
			time.Sleep(20 * time.Millisecond)
		}
		return false
	}

	t.Run("a held job row never blocks the retry", func(t *testing.T) {
		a, v, _, job := rr.replacedDraft(owner)
		rr.claimJob(job, "w1")
		tx, err := rr.pool.Begin(rr.ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback(context.Background()) }()
		if _, err := tx.Exec(rr.ctx, `SELECT id FROM jobs WHERE id = $1 FOR SHARE`, job); err != nil {
			t.Fatal(err)
		}
		bounded, cancel := context.WithTimeout(rr.ctx, 10*time.Second)
		defer cancel()
		res, err := assets.PreviewRetryRequest(bounded, rr.pool, a, &v, true, 0, nil)
		if err != nil {
			t.Fatalf("the retry waited on the held job row: %v", err)
		}
		requireOutcome(t, res, assets.PreviewRetryLiveClaim)
		if _, err := tx.Exec(rr.ctx, `SELECT id FROM assets WHERE id = $1 FOR UPDATE`, a); err != nil {
			t.Fatalf("the transition could not take the asset afterwards: %v", err)
		}
	})
	t.Run("a transition holding the asset makes the retry wait", func(t *testing.T) {
		a, v, _, job := rr.replacedDraft(owner)
		rr.claimJob(job, "w1")
		tx, err := rr.pool.Begin(rr.ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback(context.Background()) }()
		holder := pid(tx)
		if _, err := tx.Exec(rr.ctx, `SELECT id FROM jobs WHERE id = $1 FOR SHARE`, job); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(rr.ctx, `SELECT id FROM assets WHERE id = $1 FOR UPDATE`, a); err != nil {
			t.Fatal(err)
		}
		done := make(chan *assets.PreviewRetry, 1)
		go func() {
			res, err := assets.PreviewRetryRequest(context.Background(), rr.pool, a, &v, true, 0, nil)
			if err != nil {
				t.Error(err)
			}
			done <- res
		}()
		if !blockedBy(holder) {
			t.Fatal("the retry did not wait for the transition holding the asset")
		}
		if err := tx.Commit(rr.ctx); err != nil {
			t.Fatal(err)
		}
		select {
		case res := <-done:
			requireOutcome(t, res, assets.PreviewRetryLiveClaim)
		case <-time.After(10 * time.Second):
			t.Fatal("the retry never resumed")
		}
	})
}

// The request record names the asset, version and steps, and no payload.
func TestPreviewRetry_RecordContent(t *testing.T) {
	rr := newReconcileRig(t)
	a, v, h := rr.missingDraft(rr.user("prv-record"))
	res := rr.previewRetry(a, &v, true, 0)
	if !res.Requested {
		t.Fatalf("%+v", res)
	}
	rr.retryAudits(a, v, audit.EventAssetVersionPreviewRetryRequested)
	var raw []byte
	if err := rr.pool.QueryRow(rr.ctx, `SELECT metadata FROM audit_events WHERE id = $1`, *res.AuditEventID).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	if m["asset_id"] != a.String() || m["version_id"] != v.String() || m["original_hash"] != h || m["outcome"] != assets.PreviewRetryEligible {
		t.Fatalf("record %v", m)
	}
	if _, has := m["payload"]; has {
		t.Fatal("the record carries a payload")
	}
}

// insertRetryKeyRow puts a preview row holding version v's retry key, with
// the given payload, origin and attempts, and returns its id.
func (rr *reconcileRig) insertRetryKeyRow(typ string, v uuid.UUID, payload string, origin *uuid.UUID, attempts int, scheduled bool) uuid.UUID {
	rr.t.Helper()
	var id uuid.UUID
	if err := rr.pool.QueryRow(rr.ctx, `INSERT INTO jobs (type, payload, origin_server_id, idempotency_key, attempts, scheduled_for)
		VALUES ($1, $2::jsonb, $3, $4, $5, CASE WHEN $6 THEN now() + interval '1 hour' END) RETURNING id`,
		typ, payload, origin, "preview-retry:"+v.String(), attempts, scheduled).Scan(&id); err != nil {
		rr.t.Fatal(err)
	}
	return id
}

type jobSnap struct {
	ID       uuid.UUID
	Status   string
	Attempts int32
}

// jobSnaps is every row for the asset (any type), by id.
func (rr *reconcileRig) jobSnaps(a uuid.UUID) map[uuid.UUID]jobSnap {
	rr.t.Helper()
	rows, err := rr.pool.Query(rr.ctx, `SELECT id, status, attempts FROM jobs WHERE payload->>'asset_id' = $1`, a.String())
	if err != nil {
		rr.t.Fatal(err)
	}
	out := map[uuid.UUID]jobSnap{}
	for rows.Next() {
		var j jobSnap
		if err := rows.Scan(&j.ID, &j.Status, &j.Attempts); err != nil {
			rr.t.Fatal(err)
		}
		out[j.ID] = j
	}
	return out
}

// The row holding a version's retry key decides what an apply may do: an
// exhausted retry row of exactly this version is retired and replaced by a
// runnable one; a holder that is not this version's local work (another
// origin, version or bytes) is refused and recorded once, never reused or
// changed. Unrelated rows and the current version stay as they were.
func TestPreviewRetry_RetryKeyHolders(t *testing.T) {
	rr := newReconcileRig(t)
	owner := rr.user("prv-holders")
	exact := func(a, v uuid.UUID, h string) string {
		return `{"asset_id":"` + a.String() + `","file_hash":"` + h + `","file_extension":"png","version_id":"` + v.String() + `"}`
	}

	t.Run("this version's exhausted retry row is retired and replaced", func(t *testing.T) {
		a, v, _ := rr.missingDraft(owner)
		first := rr.previewRetry(a, &v, true, 0)
		if !first.Requested {
			t.Fatalf("first apply: %+v", first)
		}
		old := *first.Steps[0].RequestedJobID
		rr.execJobs(`UPDATE jobs SET attempts = max_attempts WHERE id = $1`, old)
		dry := rr.previewRetry(a, nil, false, 0)
		requireOutcome(t, dry, assets.PreviewRetryEligible)
		if dry.Steps[0].State != assets.PreviewStepExhausted {
			t.Fatalf("dry run: %+v", dry.Steps)
		}
		res := rr.previewRetry(a, &v, true, 0)
		requireOutcome(t, res, assets.PreviewRetryEligible)
		st := res.Steps[0]
		if !res.Requested || st.RetiredJobID == nil || *st.RetiredJobID != old || st.RequestedJobID == nil || *st.RequestedJobID == old || st.Absorbed {
			t.Fatalf("apply over an exhausted retry row: %+v", st)
		}
		var oldStatus, newStatus string
		var newAttempts int32
		if err := rr.pool.QueryRow(rr.ctx, `SELECT (SELECT status FROM jobs WHERE id = $1), status, attempts FROM jobs WHERE id = $2`, old, *st.RequestedJobID).
			Scan(&oldStatus, &newStatus, &newAttempts); err != nil {
			t.Fatal(err)
		}
		if oldStatus != "failed" || newStatus != "pending" || newAttempts != 0 {
			t.Fatalf("old row %s, new row %s with %d attempts", oldStatus, newStatus, newAttempts)
		}
		if n := rr.retryAudits(a, v, audit.EventAssetVersionPreviewRetryRequested); n != 2 {
			t.Fatalf("%d request records, want one per real request", n)
		}
		if _, cur, _ := rr.assetRow(a); cur != v {
			t.Fatal("the current version moved")
		}
	})

	refused := func(t *testing.T, a, v uuid.UUID, holder uuid.UUID) {
		t.Helper()
		before := rr.jobSnaps(a)
		res := rr.previewRetry(a, &v, true, 0)
		requireOutcome(t, res, assets.PreviewRetryKeyConflict)
		if res.Requested || res.AuditEventID == nil || !strings.Contains(res.Detail, holder.String()) {
			t.Fatalf("refusal: %+v", res)
		}
		after := rr.jobSnaps(a)
		if len(after) != len(before) {
			t.Fatalf("rows %d -> %d: something was queued", len(before), len(after))
		}
		for id, b := range before {
			if after[id] != b {
				t.Fatalf("row %s changed: %+v -> %+v", id, b, after[id])
			}
		}
		if rr.retryAudits(a, v, audit.EventAssetVersionPreviewRetryRequested) != 0 || rr.retryAudits(a, v, audit.EventAssetVersionPreviewRetryRefused) != 1 {
			t.Fatal("ledger: want no request and one refusal")
		}
		again := rr.previewRetry(a, &v, true, 0)
		requireOutcome(t, again, assets.PreviewRetryKeyConflict)
		if again.AuditEventID != nil || rr.retryAudits(a, v, audit.EventAssetVersionPreviewRetryRefused) != 1 {
			t.Fatal("a repeated refusal was recorded again")
		}
		if _, cur, _ := rr.assetRow(a); cur != v {
			t.Fatal("the current version moved")
		}
	}
	t.Run("another origin's row holding the key is refused", func(t *testing.T) {
		a, v, h := rr.missingDraft(owner)
		other := uuid.New()
		refused(t, a, v, rr.insertRetryKeyRow("preview.raster", v, exact(a, v, h), &other, 0, false))
	})
	t.Run("an exhausted row of another origin is refused, not retired", func(t *testing.T) {
		a, v, h := rr.missingDraft(owner)
		other := uuid.New()
		refused(t, a, v, rr.insertRetryKeyRow("preview.raster", v, exact(a, v, h), &other, 3, false))
	})
	t.Run("a row for another version holding the key is refused", func(t *testing.T) {
		a, v, h := rr.missingDraft(owner)
		refused(t, a, v, rr.insertRetryKeyRow("preview.raster", v, exact(a, uuid.New(), h), nil, 0, false))
	})
	t.Run("a row for other bytes holding the key is refused", func(t *testing.T) {
		a, v, _ := rr.missingDraft(owner)
		refused(t, a, v, rr.insertRetryKeyRow("preview.raster", v, exact(a, v, "00"+strings.Repeat("ab", 31)), nil, 0, false))
	})
}

// A valid scheduled retry row of this version is kept; only the step with no
// active work is queued.
func TestPreviewRetry_ScheduledRetryRowIsKept(t *testing.T) {
	rr := newReconcileRig(t)
	owner := rr.user("prv-sched")
	h, _ := rr.upload(owner, "video-sched")
	rr.track(h)
	ext := "mp4"
	resp, err := rr.h.CreateAsset(rr.identity(owner), openapi.CreateAssetRequestObject{Body: &openapi.AssetCreate{
		Title: "preview retry scheduled", AssetType: 1, FileHash: &h, FileExtension: &ext}})
	if err != nil {
		t.Fatal(err)
	}
	a := uuid.UUID(resp.(openapi.CreateAsset201JSONResponse).Id)
	t.Cleanup(func() { _, _ = rr.pool.Exec(context.Background(), `DELETE FROM assets WHERE id = $1`, a) })
	rr.clearJobsFor(a)
	_, v, _ := rr.assetRow(a)
	pl := `{"asset_id":"` + a.String() + `","file_hash":"` + h + `","file_extension":"mp4","version_id":"` + v.String() + `"}`
	poster := rr.insertRetryKeyRow("preview.video.poster", v, pl, nil, 0, true)
	if _, err := rr.pool.Exec(rr.ctx, `INSERT INTO jobs (type, payload, status, finished_at) VALUES ('preview.video', $1::jsonb, 'failed', now())`, pl); err != nil {
		t.Fatal(err)
	}
	res := rr.previewRetry(a, &v, true, 0)
	requireOutcome(t, res, assets.PreviewRetryEligible)
	if res.Steps[0].State != assets.PreviewStepScheduled || res.Steps[0].Action != "keep" || res.Steps[0].JobIDs[0] != poster ||
		res.Steps[1].Action != "queue" || res.Steps[1].RequestedJobID == nil || !res.Requested {
		t.Fatalf("steps %+v", res.Steps)
	}
	var status string
	if err := rr.pool.QueryRow(rr.ctx, `SELECT status FROM jobs WHERE id = $1`, poster).Scan(&status); err != nil || status != "pending" {
		t.Fatalf("the scheduled poster row: %s %v", status, err)
	}
}

// keyRowStates are the states a row holding a version's retry key can be
// put in, all by the database clock: queued, scheduled (an hour ahead), a
// live claim (lease an hour ahead), an expired claim (lease ended a second
// ago), a running row with no lease, and exhausted.
const keyRowSQL = `INSERT INTO jobs (type, payload, origin_server_id, idempotency_key, status, attempts, scheduled_for, claimed_by, claimed_at, lease_expires_at)
	SELECT $1, $2::jsonb, $3, $4,
	       CASE WHEN $5::text IN ('live', 'expired', 'unleased') THEN 'running' ELSE 'pending' END,
	       CASE $5::text WHEN 'exhausted' THEN 3 WHEN 'queued' THEN 0 WHEN 'scheduled' THEN 0 ELSE 1 END,
	       CASE WHEN $5::text = 'scheduled' THEN clock_timestamp() + interval '1 hour' END,
	       CASE WHEN $5::text IN ('live', 'expired', 'unleased') THEN 'w-test' END,
	       CASE WHEN $5::text IN ('live', 'expired', 'unleased') THEN clock_timestamp() - interval '1 minute' END,
	       CASE $5::text WHEN 'live' THEN clock_timestamp() + interval '1 hour' WHEN 'expired' THEN clock_timestamp() - interval '1 second' END
	RETURNING id`

// keyRow puts, through q (the pool, or a transaction left uncommitted), a
// typ row holding version v's retry key in state.
func keyRow(t *testing.T, ctx context.Context, q interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, typ string, v uuid.UUID, payload string, origin *uuid.UUID, state string) uuid.UUID {
	t.Helper()
	var id uuid.UUID
	if err := q.QueryRow(ctx, keyRowSQL, typ, payload, origin, "preview-retry:"+v.String(), state).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

// applyWhileHeld runs an apply for (a, v) while another transaction holds
// an uncommitted change made by hold (invisible to the request's reads).
// The request must wait on it (pg_blocking_pids); the change then commits
// and the request decides on what it finds.
func (rr *reconcileRig) applyWhileHeld(t *testing.T, a, v uuid.UUID, hold func(tx pgx.Tx)) *assets.PreviewRetry {
	t.Helper()
	tx, err := rr.pool.Begin(rr.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	var holder int32
	if err := tx.QueryRow(rr.ctx, `SELECT pg_backend_pid()`).Scan(&holder); err != nil {
		t.Fatal(err)
	}
	hold(tx)
	type result struct {
		res *assets.PreviewRetry
		err error
	}
	done := make(chan result, 1)
	go func() {
		res, err := assets.PreviewRetryRequest(context.Background(), rr.pool, a, &v, true, 0, nil)
		done <- result{res, err}
	}()
	waited := false
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline) && !waited; time.Sleep(20 * time.Millisecond) {
		if err := rr.pool.QueryRow(rr.ctx, `SELECT count(*) > 0 FROM pg_stat_activity WHERE $1 = ANY(pg_blocking_pids(pid))`, holder).Scan(&waited); err != nil {
			t.Fatal(err)
		}
	}
	if !waited {
		t.Fatal("the request never waited on the held change")
	}
	if err := tx.Commit(rr.ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case r := <-done:
		if r.err != nil {
			t.Fatalf("apply: %v", r.err)
		}
		return r.res
	case <-time.After(10 * time.Second):
		t.Fatal("the request never resumed")
	}
	return nil
}

// noRequestEffects: a refused or no-op result names no requested, absorbed
// or retired row.
func noRequestEffects(t *testing.T, res *assets.PreviewRetry) {
	t.Helper()
	for _, st := range res.Steps {
		if st.RequestedJobID != nil || st.Absorbed || st.RetiredJobID != nil {
			t.Fatalf("a refused request reports %s's effects: %+v", st.Type, st)
		}
	}
}

// refusalRecord is the version's one refusal record for outcome; it must
// name no requested, absorbed or retired row.
func (rr *reconcileRig) refusalRecord(t *testing.T, a, v uuid.UUID, outcome string) {
	t.Helper()
	if n := rr.retryAudits(a, v, audit.EventAssetVersionPreviewRetryRequested); n != 0 {
		t.Fatalf("%d request records for a refused request", n)
	}
	var raw []string
	rows, err := rr.pool.Query(rr.ctx, `SELECT metadata::text FROM audit_events WHERE event_type = $1 AND metadata->>'version_id' = $2`,
		audit.EventAssetVersionPreviewRetryRefused, v.String())
	if err != nil {
		t.Fatal(err)
	}
	raw, err = pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatal(err)
	}
	if len(raw) != 1 || !strings.Contains(raw[0], `"outcome": "`+outcome+`"`) {
		t.Fatalf("refusal records %v, want one %s", raw, outcome)
	}
	for _, field := range []string{"requested_job_id", "retired_job_id", "absorbed"} {
		if strings.Contains(raw[0], field) {
			t.Fatalf("the refusal record names %s of a write that was rolled back: %s", field, raw[0])
		}
	}
}

// unchanged: the asset's rows are exactly before plus the extra ids, and
// the current version is v.
func (rr *reconcileRig) unchanged(t *testing.T, a, v uuid.UUID, before map[uuid.UUID]jobSnap, extra ...uuid.UUID) {
	t.Helper()
	after := rr.jobSnaps(a)
	if len(after) != len(before)+len(extra) {
		t.Fatalf("rows %d -> %d (+%d expected): a queue write was kept", len(before), len(after), len(extra))
	}
	for id, b := range before {
		if after[id] != b {
			t.Fatalf("row %s changed: %+v -> %+v", id, b, after[id])
		}
	}
	for _, id := range extra {
		if _, ok := after[id]; !ok {
			t.Fatalf("row %s is gone", id)
		}
	}
	if _, cur, _ := rr.assetRow(a); cur != v {
		t.Fatal("the current version moved")
	}
}

// videoDraft is a pending video draft with no preview rows, and the exact
// payload of its version's work.
func (rr *reconcileRig) videoDraft(t *testing.T, owner int64, name string) (a, v uuid.UUID, payload string) {
	t.Helper()
	h, _ := rr.upload(owner, name)
	rr.track(h)
	ext := "mp4"
	resp, err := rr.h.CreateAsset(rr.identity(owner), openapi.CreateAssetRequestObject{Body: &openapi.AssetCreate{
		Title: name, AssetType: 1, FileHash: &h, FileExtension: &ext}})
	if err != nil {
		t.Fatal(err)
	}
	a = uuid.UUID(resp.(openapi.CreateAsset201JSONResponse).Id)
	t.Cleanup(func() { _, _ = rr.pool.Exec(context.Background(), `DELETE FROM assets WHERE id = $1`, a) })
	rr.clearJobsFor(a)
	_, v, _ = rr.assetRow(a)
	return a, v, `{"asset_id":"` + a.String() + `","file_hash":"` + h + `","file_extension":"mp4","version_id":"` + v.String() + `"}`
}

// A row of this version's own work that takes the retry key after the
// request read it (the insert fallback) is reused only when it is runnable:
// queued, scheduled or a live claim. A running row whose lease has expired,
// or that has none, is the lease watchdog's: the request reports
// lease_expired, queues and records nothing, and reports no reused row.
func TestPreviewRetry_KeyTakenWhileTheRequestRan(t *testing.T) {
	rr := newReconcileRig(t)
	owner := rr.user("prv-taken")
	exact := func(a, v uuid.UUID, h string) string {
		return `{"asset_id":"` + a.String() + `","file_hash":"` + h + `","file_extension":"png","version_id":"` + v.String() + `"}`
	}
	for _, state := range []string{"queued", "scheduled", "live"} {
		t.Run("a "+state+" row of this version's is reused", func(t *testing.T) {
			a, v, h := rr.missingDraft(owner)
			var taken uuid.UUID
			res := rr.applyWhileHeld(t, a, v, func(tx pgx.Tx) { taken = keyRow(t, rr.ctx, tx, "preview.raster", v, exact(a, v, h), nil, state) })
			requireOutcome(t, res, assets.PreviewRetryAlreadyRequested)
			if st := res.Steps[0]; st.RequestedJobID == nil || *st.RequestedJobID != taken || !st.Absorbed || res.Requested || res.AuditEventID != nil {
				t.Fatalf("reuse of a %s row: %+v %+v", state, res, st)
			}
			if rr.retryAudits(a, v, audit.EventAssetVersionPreviewRetryRequested) != 0 || len(rr.jobSnaps(a)) != 1 {
				t.Fatal("a reused row must add no row and no record")
			}
		})
	}
	for _, state := range []string{"expired", "unleased"} {
		t.Run("an "+state+" claim of this version's is left to the watchdog", func(t *testing.T) {
			a, v, h := rr.missingDraft(owner)
			var taken uuid.UUID
			res := rr.applyWhileHeld(t, a, v, func(tx pgx.Tx) { taken = keyRow(t, rr.ctx, tx, "preview.raster", v, exact(a, v, h), nil, state) })
			requireOutcome(t, res, assets.PreviewRetryLeaseExpired)
			noRequestEffects(t, res)
			if res.Requested || res.AuditEventID != nil || !strings.Contains(res.Detail, taken.String()) {
				t.Fatalf("expired holder: %+v", res)
			}
			snaps := rr.jobSnaps(a)
			if len(snaps) != 1 || snaps[taken].Status != "running" || snaps[taken].Attempts != 1 {
				t.Fatalf("rows %+v: want only the untouched running row", snaps)
			}
			if rr.retryAudits(a, v, audit.EventAssetVersionPreviewRetryRequested) != 0 || rr.retryAudits(a, v, audit.EventAssetVersionPreviewRetryRefused) != 0 {
				t.Fatal("a watchdog case records nothing")
			}
		})
	}
}

// The row holding this version's retry key when the request reads it is
// read in the same statement as the step's rows, so it is classified with
// them by the database clock: a queued, scheduled, live or expired retry
// row of this version keeps its step (for the terminal step, the matching
// refusal), and only an exhausted one is retired and replaced.
func TestPreviewRetry_KeyHolderStatesWhenRead(t *testing.T) {
	rr := newReconcileRig(t)
	owner := rr.user("prv-keyread")
	exact := func(a, v uuid.UUID, h string) string {
		return `{"asset_id":"` + a.String() + `","file_hash":"` + h + `","file_extension":"png","version_id":"` + v.String() + `"}`
	}
	for state, want := range map[string]string{
		"queued":    assets.PreviewRetryQueued,
		"scheduled": assets.PreviewRetryScheduled,
		"live":      assets.PreviewRetryLiveClaim,
		"expired":   assets.PreviewRetryLeaseExpired,
		"unleased":  assets.PreviewRetryLeaseExpired,
	} {
		t.Run("a "+state+" retry row of the terminal step", func(t *testing.T) {
			a, v, h := rr.missingDraft(owner)
			keyRow(t, rr.ctx, rr.pool, "preview.raster", v, exact(a, v, h), nil, state)
			before := rr.jobSnaps(a)
			res := rr.previewRetry(a, &v, true, 0)
			requireOutcome(t, res, want)
			noRequestEffects(t, res)
			rr.unchanged(t, a, v, before)
			if rr.retryAudits(a, v, audit.EventAssetVersionPreviewRetryRequested) != 0 || rr.retryAudits(a, v, audit.EventAssetVersionPreviewRetryRefused) != 0 {
				t.Fatal("active work records nothing")
			}
		})
	}
	t.Run("an exhausted retry row of the terminal step is retired and replaced", func(t *testing.T) {
		a, v, h := rr.missingDraft(owner)
		old := keyRow(t, rr.ctx, rr.pool, "preview.raster", v, exact(a, v, h), nil, "exhausted")
		res := rr.previewRetry(a, &v, true, 0)
		requireOutcome(t, res, assets.PreviewRetryEligible)
		if st := res.Steps[0]; !res.Requested || st.RetiredJobID == nil || *st.RetiredJobID != old || st.RequestedJobID == nil || st.Absorbed {
			t.Fatalf("%+v", st)
		}
	})
	for _, state := range []string{"live", "expired"} {
		t.Run("a "+state+" poster retry row is kept while the failed ladder is queued", func(t *testing.T) {
			a, v, pl := rr.videoDraft(t, owner, "video-keyread-"+state)
			poster := keyRow(t, rr.ctx, rr.pool, "preview.video.poster", v, pl, nil, state)
			rr.execJobs(`INSERT INTO jobs (type, payload, status, finished_at) VALUES ('preview.video', $1::jsonb, 'failed', now())`, pl)
			before := rr.jobSnaps(a)
			res := rr.previewRetry(a, &v, true, 0)
			requireOutcome(t, res, assets.PreviewRetryEligible)
			if res.Steps[0].Action != "keep" || res.Steps[0].RequestedJobID != nil || res.Steps[1].Action != "queue" || res.Steps[1].RequestedJobID == nil || !res.Requested {
				t.Fatalf("steps %+v", res.Steps)
			}
			if after := rr.jobSnaps(a); after[poster] != before[poster] || len(after) != len(before)+1 {
				t.Fatalf("the %s poster row changed or more than the ladder was queued: %+v", state, after)
			}
		})
	}
}

// A refusal after some queue writes keeps none of them: the retired
// exhausted row is pending and exhausted again, no new row survives, the
// result and the one refusal record name no requested, absorbed or retired
// row, and there is no request record.
func TestPreviewRetry_LateRefusalKeepsNoQueueWrite(t *testing.T) {
	rr := newReconcileRig(t)
	owner := rr.user("prv-late")

	t.Run("another origin's row takes the ladder's key after the poster's exhausted row was retired", func(t *testing.T) {
		a, v, pl := rr.videoDraft(t, owner, "video-late-foreign")
		oldPoster := keyRow(t, rr.ctx, rr.pool, "preview.video.poster", v, pl, nil, "exhausted")
		rr.execJobs(`INSERT INTO jobs (type, payload, status, finished_at) VALUES ('preview.video', $1::jsonb, 'failed', now())`, pl)
		before := rr.jobSnaps(a)
		var lastError *string
		other := uuid.New()
		var foreign uuid.UUID
		res := rr.applyWhileHeld(t, a, v, func(tx pgx.Tx) { foreign = keyRow(t, rr.ctx, tx, "preview.video", v, pl, &other, "queued") })
		requireOutcome(t, res, assets.PreviewRetryKeyHolderChanged)
		noRequestEffects(t, res)
		if res.Requested || res.AuditEventID == nil {
			t.Fatalf("%+v", res)
		}
		rr.unchanged(t, a, v, before, foreign)
		if err := rr.pool.QueryRow(rr.ctx, `SELECT last_error FROM jobs WHERE id = $1`, oldPoster).Scan(&lastError); err != nil || lastError != nil {
			t.Fatalf("the exhausted poster row kept a retirement note: %v %v", lastError, err)
		}
		rr.refusalRecord(t, a, v, assets.PreviewRetryKeyHolderChanged)
	})

	t.Run("this version's exhausted ladder row changes before it is retired, after the poster was queued", func(t *testing.T) {
		a, v, pl := rr.videoDraft(t, owner, "video-late-changed")
		oldLadder := keyRow(t, rr.ctx, rr.pool, "preview.video", v, pl, nil, "exhausted")
		before := rr.jobSnaps(a)
		res := rr.applyWhileHeld(t, a, v, func(tx pgx.Tx) {
			if _, err := tx.Exec(rr.ctx, `UPDATE jobs SET status = 'cancelled', finished_at = now() WHERE id = $1`, oldLadder); err != nil {
				t.Fatal(err)
			}
		})
		requireOutcome(t, res, assets.PreviewRetryKeyHolderChanged)
		noRequestEffects(t, res)
		after := rr.jobSnaps(a)
		if len(after) != len(before) || after[oldLadder].Status != "cancelled" {
			t.Fatalf("rows %+v: want no poster row kept and the ladder row as the other change left it", after)
		}
		rr.refusalRecord(t, a, v, assets.PreviewRetryKeyHolderChanged)
	})

	t.Run("an expired claim of this version's takes the ladder's key after the poster was queued", func(t *testing.T) {
		a, v, pl := rr.videoDraft(t, owner, "video-late-expired")
		rr.execJobs(`INSERT INTO jobs (type, payload, status, finished_at) VALUES ('preview.video', $1::jsonb, 'failed', now())`, pl)
		before := rr.jobSnaps(a)
		var expired uuid.UUID
		res := rr.applyWhileHeld(t, a, v, func(tx pgx.Tx) { expired = keyRow(t, rr.ctx, tx, "preview.video", v, pl, nil, "expired") })
		requireOutcome(t, res, assets.PreviewRetryLeaseExpired)
		noRequestEffects(t, res)
		if res.Requested || res.AuditEventID != nil {
			t.Fatalf("%+v", res)
		}
		rr.unchanged(t, a, v, before, expired)
		if rr.retryAudits(a, v, audit.EventAssetVersionPreviewRetryRequested) != 0 || rr.retryAudits(a, v, audit.EventAssetVersionPreviewRetryRefused) != 0 {
			t.Fatal("a watchdog case records nothing")
		}
	})
}

// Concurrent applies refused for one version's misbound or unclaimable key
// holder record the refusal once. A test-only trigger slows this version's
// refusal record, so a record made outside the request's serialisation
// would be seen twice.
func TestPreviewRetry_ConcurrentRefusalsRecordOnce(t *testing.T) {
	rr := newReconcileRig(t)
	owner := rr.user("prv-concref")
	exact := func(a, v uuid.UUID, h string) string {
		return `{"asset_id":"` + a.String() + `","file_hash":"` + h + `","file_extension":"png","version_id":"` + v.String() + `"}`
	}
	slow := func(t *testing.T, v uuid.UUID) {
		t.Helper()
		fn := "test_slow_refusal_" + strings.ReplaceAll(v.String(), "-", "")
		rr.execJobs(`CREATE FUNCTION ` + fn + `() RETURNS trigger LANGUAGE plpgsql AS $f$
			BEGIN
			  IF NEW.event_type = 'asset.version.preview_retry_refused' AND NEW.metadata->>'version_id' = '` + v.String() + `' THEN
			    PERFORM pg_sleep(0.3);
			  END IF;
			  RETURN NEW;
			END $f$`)
		rr.execJobs(`CREATE TRIGGER ` + fn + ` BEFORE INSERT ON audit_events FOR EACH ROW EXECUTE FUNCTION ` + fn + `()`)
		t.Cleanup(func() {
			_, _ = rr.pool.Exec(context.Background(), `DROP TRIGGER IF EXISTS `+fn+` ON audit_events`)
			_, _ = rr.pool.Exec(context.Background(), `DROP FUNCTION IF EXISTS `+fn+`()`)
		})
	}
	run := func(t *testing.T, a, v uuid.UUID) {
		t.Helper()
		slow(t, v)
		before := rr.jobSnaps(a)
		var wg sync.WaitGroup
		results := make([]*assets.PreviewRetry, 6)
		for i := range results {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				res, err := assets.PreviewRetryRequest(context.Background(), rr.pool, a, &v, true, 0, nil)
				if err != nil {
					t.Error(err)
					return
				}
				results[i] = res
			}(i)
		}
		wg.Wait()
		recorded := 0
		for _, res := range results {
			if res == nil {
				t.FailNow()
			}
			requireOutcome(t, res, assets.PreviewRetryKeyConflict)
			noRequestEffects(t, res)
			if res.AuditEventID != nil {
				recorded++
			}
		}
		if n := rr.retryAudits(a, v, audit.EventAssetVersionPreviewRetryRefused); n != 1 || recorded != 1 {
			t.Fatalf("%d refusal records (%d results say recorded), want one", n, recorded)
		}
		rr.refusalRecord(t, a, v, assets.PreviewRetryKeyConflict)
		rr.unchanged(t, a, v, before)
	}
	t.Run("an exhausted row of another origin (unclaimable)", func(t *testing.T) {
		a, v, h := rr.missingDraft(owner)
		other := uuid.New()
		keyRow(t, rr.ctx, rr.pool, "preview.raster", v, exact(a, v, h), &other, "exhausted")
		run(t, a, v)
	})
	t.Run("a row bound to another version (misbound)", func(t *testing.T) {
		a, v, h := rr.missingDraft(owner)
		keyRow(t, rr.ctx, rr.pool, "preview.raster", v, exact(a, uuid.New(), h), nil, "queued")
		run(t, a, v)
	})
}
