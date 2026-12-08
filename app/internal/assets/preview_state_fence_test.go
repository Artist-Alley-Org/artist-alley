// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

package assets_test

// #1639: a preview job moves its asset's processing state only for the
// asset's current version and its own live queue claim. These tests run
// against the real queue (every claim below is made by
// jobs.Service.ClaimNext, as a worker's is), the real enqueue sites and
// the real raster handler.

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/assets"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/jobs"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/openapi"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/preview"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/preview/dispatch"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/sysconfig"
	openapi_types "github.com/oapi-codegen/runtime/types"
)

// queueClaim enqueues one job of a type no other test uses and claims
// it through the real queue, so the Claim carries the queue's fence
// exactly as a worker's does. The row is deleted when the test ends.
func queueClaim(t *testing.T, pool *pgxpool.Pool, worker string, payload any) *jobs.Claim {
	t.Helper()
	svc := jobs.NewService(pool, slog.New(slog.DiscardHandler), jobs.NewRegistry())
	typ := jobs.JobType("test.preview_state_fence." + uuid.NewString())
	if payload == nil {
		payload = map[string]string{}
	}
	id, err := svc.Enqueue(t.Context(), typ, payload, jobs.EnqueueOpts{})
	if err != nil {
		t.Fatalf("enqueue: %v", err)
	}
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM jobs WHERE id = $1`, id) })
	c, err := svc.ClaimNext(t.Context(), worker, []jobs.JobType{typ})
	if err != nil || c == nil || c.ID != id {
		t.Fatalf("claim: %v %+v (want job %s)", err, c, id)
	}
	if _, ok := c.Fence(); !ok {
		t.Fatal("a queue claim carries no fence")
	}
	return c
}

// claimArgs are the Mark* claim arguments of c.
type claimArgs struct {
	job     pgtype.UUID
	by      string
	attempt int32
	at      pgtype.Timestamptz
}

func argsOf(t *testing.T, c *jobs.Claim) claimArgs {
	t.Helper()
	f, ok := c.Fence()
	if !ok {
		t.Fatal("claim has no fence")
	}
	return claimArgs{job: pgtype.UUID{Bytes: f.JobID, Valid: true}, by: f.ClaimedBy, attempt: f.Attempt, at: pgtype.Timestamptz{Time: f.ClaimedAt, Valid: true}}
}

// claimedReady / claimedFailed are MarkAssetReady / MarkAssetFailed
// arguments under a fresh live claim, for tests that stand in for the
// end of a preview job by calling the query directly. No version: the
// binding is the bytes', as for a payload queued before version_id.
func claimedReady(t *testing.T, pool *pgxpool.Pool, id pgtype.UUID, hash string) assets.MarkAssetReadyParams {
	t.Helper()
	a := argsOf(t, queueClaim(t, pool, "test-worker", nil))
	return assets.MarkAssetReadyParams{ID: id, FileHash: hash, JobID: a.job, ClaimedBy: a.by, Attempt: a.attempt, ClaimedAt: a.at}
}

func claimedFailed(t *testing.T, pool *pgxpool.Pool, id pgtype.UUID, hash, msg string) assets.MarkAssetFailedParams {
	t.Helper()
	a := argsOf(t, queueClaim(t, pool, "test-worker", nil))
	return assets.MarkAssetFailedParams{ID: id, FileHash: hash, ProcessingError: msg, JobID: a.job, ClaimedBy: a.by, Attempt: a.attempt, ClaimedAt: a.at}
}

// logSink collects a handler's log records.
type logSink struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (s *logSink) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.Write(p)
}

// refusals is every "..._refused" record's reason.
func (s *logSink) refusals(t *testing.T) []string {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for _, line := range strings.Split(strings.TrimSpace(s.buf.String()), "\n") {
		if line == "" {
			continue
		}
		var rec map[string]any
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("log line: %q", line)
		}
		if msg, _ := rec["msg"].(string); strings.HasSuffix(msg, "_refused") {
			r, _ := rec["reason"].(string)
			out = append(out, msg+":"+r)
		}
	}
	return out
}

// runRasterClaimed runs the real preview.raster handler on payload p
// under a real queue claim and returns the refusals it logged.
func (rr *reconcileRig) runRasterClaimed(p dispatch.Payload) []string {
	rr.t.Helper()
	sink := &logSink{}
	h := preview.NewRasterHandler(rr.pool, rr.h.Storage, sysconfig.NewStore(rr.pool), slog.New(slog.NewJSONHandler(sink, nil)))
	if _, err := h.Handle(rr.ctx, queueClaim(rr.t, rr.pool, "test-raster", p)); err != nil {
		rr.t.Fatalf("raster job: %v", err)
	}
	return sink.refusals(rr.t)
}

// queuedPayloads is every preview payload queued for the asset.
func (rr *reconcileRig) queuedPayloads(a uuid.UUID) []dispatch.Payload {
	rr.t.Helper()
	rows, err := rr.pool.Query(rr.ctx, `SELECT payload FROM jobs WHERE type LIKE 'preview.%' AND payload->>'asset_id' = $1 ORDER BY enqueued_at`, a.String())
	if err != nil {
		rr.t.Fatal(err)
	}
	defer rows.Close()
	var out []dispatch.Payload
	for rows.Next() {
		var b []byte
		var p dispatch.Payload
		if err := rows.Scan(&b); err != nil {
			rr.t.Fatal(err)
		}
		if err := json.Unmarshal(b, &p); err != nil {
			rr.t.Fatal(err)
		}
		out = append(out, p)
	}
	return out
}

// procSnap is everything a processing-state transition writes, plus the
// version pins: what a refusal must leave exactly as it was. (Other
// same-hash writers a preview job makes, such as the source-shape stamp,
// are outside this fence; see the stage report.)
type procSnap struct {
	status   string
	attempts int32
	errText  *string
	started  *time.Time
	finished *time.Time
	pins     int
}

func (rr *reconcileRig) procState(a uuid.UUID) procSnap {
	rr.t.Helper()
	var s procSnap
	if err := rr.pool.QueryRow(rr.ctx, `SELECT processing_status, processing_attempts, processing_error, processing_started_at, processing_finished_at,
		(SELECT count(*) FROM storage_pins p JOIN asset_versions v ON p.pin_subject_type = 'asset_version' AND p.pin_subject_id = v.id::text WHERE v.asset_id = a.id)::INT
		FROM assets a WHERE a.id = $1`, a).Scan(&s.status, &s.attempts, &s.errText, &s.started, &s.finished, &s.pins); err != nil {
		rr.t.Fatal(err)
	}
	return s
}

func sameProc(x, y procSnap) bool {
	eqT := func(a, b *time.Time) bool { return (a == nil) == (b == nil) && (a == nil || a.Equal(*b)) }
	eqS := func(a, b *string) bool { return (a == nil) == (b == nil) && (a == nil || *a == *b) }
	return x.status == y.status && x.attempts == y.attempts && eqS(x.errText, y.errText) &&
		eqT(x.started, y.started) && eqT(x.finished, y.finished) && x.pins == y.pins
}

func requireBound(t *testing.T, who string, ps []dispatch.Payload, version uuid.UUID, hash string) {
	t.Helper()
	if len(ps) == 0 {
		t.Fatalf("%s queued no preview job", who)
	}
	for _, p := range ps {
		if p.VersionID == nil || *p.VersionID != version || p.FileHash != hash {
			t.Fatalf("%s queued %+v, want version %s and hash %s", who, p, version, hash)
		}
	}
}

// Every ordinary place that queues preview work names the asset's current
// version with the bytes it read with it: upload, replacement, the admin
// "recreate preview" request and the bulk rebuild. (Seed queues through the
// same binding query; it is covered by build and its own suite.)
func TestPreviewStateFence_EnqueueSitesBindTheCurrentVersion(t *testing.T) {
	rr := newReconcileRig(t)
	rr.h.Jobs = jobs.NewService(rr.pool, slog.New(slog.DiscardHandler), jobs.NewRegistry())
	owner := rr.user("psf-enqueue")
	ctx := rr.identity(owner)

	// Upload.
	h1 := rr.uploadPNG(owner, 32, 24)
	a := rr.createWithFile(owner, h1)
	rr.clearJobsFor(a)
	_, v1, _ := rr.assetRow(a)
	requireBound(t, "upload", rr.queuedPayloads(a), v1, h1)

	// Replacement.
	h2 := rr.uploadPNG(owner, 20, 18)
	v2 := uuid.UUID(is201(t, "replace", rr.replace(ctx, a, h2, rr.receipt(owner, h2, nil, time.Hour), 1, "png")).Id)
	ps := rr.queuedPayloads(a)
	requireBound(t, "replacement", ps[len(ps)-1:], v2, h2)

	// Admin recreate.
	if _, err := rr.pool.Exec(rr.ctx, `DELETE FROM jobs WHERE type LIKE 'preview.%' AND payload->>'asset_id' = $1`, a.String()); err != nil {
		t.Fatal(err)
	}
	if resp, err := rr.h.RecreateAssetPreview(ctx, openapi.RecreateAssetPreviewRequestObject{Id: openapi_types.UUID(a)}); err != nil {
		t.Fatalf("recreate: %v", err)
	} else if _, ok := resp.(openapi.RecreateAssetPreview202JSONResponse); !ok {
		t.Fatalf("recreate: %T %+v", resp, resp)
	}
	requireBound(t, "recreate", rr.queuedPayloads(a), v2, h2)

	// Bulk rebuild, over an extension no other test uses; only the rows
	// it queued are removed afterwards.
	h3 := rr.uploadPNG(owner, 12, 10)
	rw := uuid.New()
	if _, err := rr.pool.Exec(rr.ctx, `INSERT INTO assets (id, title, asset_type, status, file_hash, file_extension, file_size_bytes, sensitivity)
		VALUES ($1, 'psf rebuild', 1, 'active', $2, 'rw2', 1, 'public')`, rw, h3); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = rr.pool.Exec(context.Background(), `DELETE FROM assets WHERE id = $1`, rw) })
	rr.clearJobsFor(rw)
	since := time.Now().Add(-time.Second)
	t.Cleanup(func() {
		_, _ = rr.pool.Exec(context.Background(), `DELETE FROM jobs WHERE type LIKE 'preview.%' AND payload->>'file_extension' = 'rw2' AND enqueued_at >= $1`, since)
	})
	if _, err := preview.Rebuild(rr.ctx, rr.pool, rr.h.Jobs, preview.RebuildOptions{Extensions: []string{"rw2"}, Limit: 10000}); err != nil {
		t.Fatalf("rebuild: %v", err)
	}
	_, v3, _ := rr.assetRow(rw)
	requireBound(t, "rebuild", rr.queuedPayloads(rw), v3, h3)
}

// A to B to A: version 3 holds version 1's bytes again. Only version 3's
// own job finishes it. A job queued for version 1 is refused because its
// version is not current; a job with no version is refused because two
// versions hold its bytes. Neither changes the asset or requests a seal.
func TestPreviewStateFence_ABA_OnlyTheCurrentVersionsJobFinishesIt(t *testing.T) {
	rr := newReconcileRig(t)
	owner := rr.user("psf-aba")
	ctx := rr.identity(owner)

	hA := rr.uploadPNG(owner, 30, 20)
	a := rr.createWithFile(owner, hA)
	rr.clearJobsFor(a)
	_, v1, _ := rr.assetRow(a)
	hB := rr.uploadPNG(owner, 22, 16)
	is201(t, "A to B", rr.replace(ctx, a, hB, rr.receipt(owner, hB, nil, time.Hour), 1, "png"))
	v3 := uuid.UUID(is201(t, "B to A", rr.replace(ctx, a, hA, rr.receipt(owner, hA, nil, time.Hour), 2, "png")).Id)
	if hash, cur, status := rr.assetRow(a); hash != hA || cur != v3 || status != "pending" {
		t.Fatalf("after A to B to A: %s %s %s", hash, cur, status)
	}
	if _, err := rr.pool.Exec(rr.ctx, `DELETE FROM jobs WHERE type = 'asset.version_reconcile' AND payload->>'object_hash' = $1`, hA); err != nil {
		t.Fatal(err)
	}
	before := rr.procState(a)

	stale := dispatch.NewPayload(a, uuid.NullUUID{UUID: v1, Valid: true}, hA, ptr("png"), false)
	if got := rr.runRasterClaimed(stale); len(got) != 2 || got[0] != "preview.raster.mark_processing_refused:version_not_current" ||
		got[1] != "preview.raster.mark_ready_refused:version_not_current" {
		t.Fatalf("a version-1 job on version 3: refusals %v", got)
	}
	legacy := dispatch.NewPayload(a, uuid.NullUUID{}, hA, ptr("png"), false)
	if got := rr.runRasterClaimed(legacy); len(got) != 2 || got[0] != "preview.raster.mark_processing_refused:legacy_ambiguous" ||
		got[1] != "preview.raster.mark_ready_refused:legacy_ambiguous" {
		t.Fatalf("a job without a version on bytes two versions hold: refusals %v", got)
	}
	if after := rr.procState(a); !sameProc(before, after) {
		t.Fatalf("a refused job changed the asset's processing state or pins: %+v -> %+v", before, after)
	}
	if n := rr.reconcileJobs(hA); n != 0 || rr.sealed(v3) {
		t.Fatalf("a refused job requested %d reconciles or sealed version 3", n)
	}

	// Version 3's own job, as the replacement queued it, finishes it.
	ps := rr.queuedPayloads(a)
	own := ps[len(ps)-1]
	if own.VersionID == nil || *own.VersionID != v3 {
		t.Fatalf("the replacement queued %+v, want version 3", own)
	}
	if got := rr.runRasterClaimed(own); len(got) != 0 {
		t.Fatalf("version 3's own job was refused: %v", got)
	}
	if s := rr.procState(a); s.status != "ready" || s.attempts != before.attempts+1 || s.finished == nil {
		t.Fatalf("version 3's own job: %+v", s)
	}
	if rr.reconcileJobs(hA) < 1 {
		t.Fatal("version 3 finishing requested no reconcile")
	}
}

// A payload queued before version_id existed still finishes an asset whose
// bytes only one version holds, including after a replacement to new bytes.
func TestPreviewStateFence_LegacyPayloadOnUnambiguousBytesStillWorks(t *testing.T) {
	rr := newReconcileRig(t)
	owner := rr.user("psf-legacy")
	ctx := rr.identity(owner)

	h1 := rr.uploadPNG(owner, 28, 20)
	a := rr.createWithFile(owner, h1)
	rr.clearJobsFor(a)
	h2 := rr.uploadPNG(owner, 18, 14)
	is201(t, "replace", rr.replace(ctx, a, h2, rr.receipt(owner, h2, nil, time.Hour), 1, "png"))
	if got := rr.runRasterClaimed(dispatch.NewPayload(a, uuid.NullUUID{}, h2, ptr("png"), false)); len(got) != 0 {
		t.Fatalf("a legacy job on unambiguous bytes was refused: %v", got)
	}
	if s := rr.state(a); s.status != "ready" {
		t.Fatalf("legacy job: %+v", s)
	}
	// The replaced bytes' legacy job: the asset no longer holds them.
	before := rr.procState(a)
	if got := rr.runRasterClaimed(dispatch.NewPayload(a, uuid.NullUUID{}, h1, ptr("png"), false)); len(got) != 2 ||
		got[0] != "preview.raster.mark_processing_refused:bytes_replaced" || got[1] != "preview.raster.mark_ready_refused:bytes_replaced" {
		t.Fatalf("an old-bytes legacy job: refusals %v", got)
	}
	if after := rr.procState(a); !sameProc(before, after) {
		t.Fatalf("an old-bytes job changed the asset: %+v -> %+v", before, after)
	}
}
