// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// #1596 (slice 2): version reconciliation, on a real database and the fs
// backend.
//
//   - a draft is sealed with its original and the verified copies the
//     policy chose (each its own pinned object); an unverified or missing
//     copy is omitted, and nothing is sealed over an unverified original;
//   - a changed SELECTED rendition makes exactly one sealed rendition
//     successor (the unchanged copy carried forward); the predecessor
//     keeps its file set, pins and bytes; a rerun, and a change to a
//     variant the policy never chooses, change nothing;
//   - assets sharing the bytes each get their own sealed version on the
//     same copies; an asset still processing is skipped, and a failed
//     one is sealed;
//   - every transient promotion pin is gone after success and after a
//     failure, and stale ones are recovered;
//   - a regeneration during a reconcile seals the copy that was promoted,
//     and the next reconcile adds exactly one successor;
//   - reconcile requests coalesce, a request during a running job is
//     queued after it, terminal processing events and ready inserts make
//     requests, and a verified candidate-key variant write requests one
//     only when no preview job is in flight (never for HLS, sprites or
//     covers);
//   - the database refuses an access copy without provenance (an
//     unrelated held, verified object under the real original and key),
//     one not derived from the version's original, an unheld or an
//     unverified one, and a seal over an unverified original; it accepts
//     the genuine held copy;
//   - a verified variant record and its reconcile request commit together:
//     a request that cannot be made fails the record;
//   - the SQL candidate-key rule matches assets.IsAccessCandidateKey;
//   - the operator query separates backfilled drafts by original fixity.

package assets_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/assets"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/jobs"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/storage"
)

func rbytes(t *testing.T, n int) []byte {
	t.Helper()
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return b
}

func digest(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

type reconcileRig struct {
	*maFixture
	r     *assets.VersionReconciler
	mu    sync.Mutex
	clean []string
}

func newReconcileRig(t *testing.T) *reconcileRig {
	rr := &reconcileRig{maFixture: newMAFixture(t)}
	rr.r = &assets.VersionReconciler{Pool: rr.pool, Storage: rr.h.Storage}
	// Registered first, so it runs last: after every asset (and with it
	// every version pin) is gone.
	t.Cleanup(func() {
		c := context.Background()
		rr.mu.Lock()
		defer rr.mu.Unlock()
		for _, h := range rr.clean {
			_, _ = rr.pool.Exec(c, `DELETE FROM jobs WHERE type = 'asset.version_reconcile' AND payload->>'object_hash' = $1`, h)
			_, _ = rr.pool.Exec(c, `DELETE FROM storage_pins WHERE object_hash = $1 AND pin_subject_type <> 'asset_version'`, h)
			_, _ = rr.pool.Exec(c, `DELETE FROM storage_variants WHERE object_hash = $1`, h)
			_, _ = rr.pool.Exec(c, `DELETE FROM storage_objects WHERE hash = $1`, h)
		}
	})
	return rr
}

func (rr *reconcileRig) track(hashes ...string) {
	rr.mu.Lock()
	rr.clean = append(rr.clean, hashes...)
	rr.mu.Unlock()
}

// readyImage is a local PNG asset with fresh bytes, processing done.
func (rr *reconcileRig) readyImage(owner int64) (uuid.UUID, string) {
	rr.t.Helper()
	h, _ := rr.upload(owner, "reconcile")
	rr.track(h)
	a := rr.createWithFile(owner, h)
	rr.setProcessing(a, "ready")
	return a, h
}

func (rr *reconcileRig) setProcessing(a uuid.UUID, status string) {
	rr.t.Helper()
	if _, err := rr.pool.Exec(rr.ctx, `UPDATE assets SET processing_status = $2 WHERE id = $1`, a, status); err != nil {
		rr.t.Fatal(err)
	}
}

// ladder writes the given variants of hash; returns their bytes.
func (rr *reconcileRig) ladder(hash string, keys ...string) map[string][]byte {
	rr.t.Helper()
	out := map[string][]byte{}
	for _, k := range keys {
		b := rbytes(rr.t, 900+len(k)*37)
		out[k] = b
		rr.track(digest(b))
		if _, err := rr.h.Storage.PutVariant(rr.ctx, hash, k, bytes.NewReader(b), "image/webp"); err != nil {
			rr.t.Fatalf("PutVariant %s: %v", k, err)
		}
	}
	return out
}

func (rr *reconcileRig) reconcile(hash string) *assets.ReconcileResult {
	rr.t.Helper()
	res, err := rr.r.Reconcile(rr.ctx, hash)
	if err != nil {
		rr.t.Fatalf("Reconcile: %v", err)
	}
	return res
}

// copies returns a version's non-original rows, role -> object hash.
func (rr *reconcileRig) copies(version uuid.UUID) map[string]string {
	rr.t.Helper()
	rows, err := rr.pool.Query(rr.ctx, `SELECT role, object_hash FROM asset_version_files WHERE version_id = $1 AND role <> 'original'`, version)
	if err != nil {
		rr.t.Fatal(err)
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var role, h string
		if err := rows.Scan(&role, &h); err != nil {
			rr.t.Fatal(err)
		}
		out[role] = h
	}
	return out
}

func (rr *reconcileRig) promotePins(hashes ...string) int {
	rr.t.Helper()
	var n int
	if err := rr.pool.QueryRow(rr.ctx, `SELECT count(*) FROM storage_pins WHERE pin_subject_type = 'version_promote' AND object_hash = ANY($1)`, hashes).Scan(&n); err != nil {
		rr.t.Fatal(err)
	}
	return n
}

func (rr *reconcileRig) storedOriginal(hash string) []byte {
	rr.t.Helper()
	rc, _, err := rr.h.Storage.Backend.Get(rr.ctx, hash, storage.VariantOriginal)
	if err != nil {
		rr.t.Fatal(err)
	}
	defer rc.Close()
	var buf bytes.Buffer
	if _, err := buf.ReadFrom(rc); err != nil {
		rr.t.Fatal(err)
	}
	return buf.Bytes()
}

func (rr *reconcileRig) requireSealedWith(who string, v versionRow, want map[string]string) {
	rr.t.Helper()
	if v.SealedAt == nil {
		rr.t.Fatalf("%s: version %d is still a draft", who, v.Number)
	}
	got := rr.copies(v.ID)
	if len(got) != len(want) {
		rr.t.Fatalf("%s: copies %v, want %v", who, got, want)
	}
	for role, h := range want {
		if got[role] != h {
			rr.t.Fatalf("%s: %s copy %s, want %s", who, role, got[role], h)
		}
		if !rr.versionPinned(h, v.ID) || rr.gcEligibleAt(h) != nil {
			rr.t.Fatalf("%s: the %s copy is not pinned to its version, or GC-eligible", who, role)
		}
	}
}

func TestReconcile_SealsDraftWithVerifiedCopies(t *testing.T) {
	rr := newReconcileRig(t)
	a, h := rr.readyImage(rr.user("rc-seal"))
	b := rr.ladder(h, "col", "preview", "screen", "hires", "hls/master.m3u8")
	res := rr.reconcile(h)
	if res.Sealed != 1 || res.Promoted != 2 || res.Omitted != 0 {
		t.Fatalf("result %+v, want 1 sealed from 2 promotions", res)
	}
	vs := rr.versions(a)
	if len(vs) != 1 {
		t.Fatalf("%d versions, want v1 only", len(vs))
	}
	rr.requireSealedWith("v1", vs[0], map[string]string{"preview": digest(b["preview"]), "access": digest(b["hires"])})
	if rr.promotePins(digest(b["preview"]), digest(b["hires"])) != 0 {
		t.Fatal("transient promotion pins survived a successful reconcile")
	}
}

func TestReconcile_UnverifiedCopiesAndOriginalsAreNeverSealed(t *testing.T) {
	rr := newReconcileRig(t)
	owner := rr.user("rc-unverified")

	a, h := rr.readyImage(owner)
	b := rr.ladder(h, "preview", "hires")
	if _, err := rr.pool.Exec(rr.ctx, `UPDATE storage_variants SET fixity_status = 'unverifiable', content_sha256 = NULL, content_size_bytes = NULL, digest_source = NULL
		WHERE object_hash = $1 AND variant_key = 'hires'`, h); err != nil {
		t.Fatal(err)
	}
	res := rr.reconcile(h)
	if res.Sealed != 1 || res.Omitted != 1 {
		t.Fatalf("result %+v, want sealed with the unverified hires omitted", res)
	}
	rr.requireSealedWith("v1", rr.versions(a)[0], map[string]string{"preview": digest(b["preview"])})

	// An original whose stored bytes are not verified: nothing is sealed.
	a2, h2 := rr.readyImage(owner)
	rr.ladder(h2, "preview", "hires")
	if _, err := rr.pool.Exec(rr.ctx, `UPDATE storage_variants SET fixity_status = 'unverifiable', content_sha256 = NULL, content_size_bytes = NULL, digest_source = NULL
		WHERE object_hash = $1 AND variant_key = 'original'`, h2); err != nil {
		t.Fatal(err)
	}
	res = rr.reconcile(h2)
	if res.Skipped != 1 || res.Sealed != 0 || res.Promoted != 0 {
		t.Fatalf("result %+v, want the asset skipped and nothing promoted", res)
	}
	if v := rr.versions(a2)[0]; v.SealedAt != nil {
		t.Fatal("a version was sealed over an unverified original")
	}
}

func TestReconcile_RerenderMakesExactlyOneSuccessorAndKeepsOldBytes(t *testing.T) {
	rr := newReconcileRig(t)
	a, h := rr.readyImage(rr.user("rc-rerender"))
	b := rr.ladder(h, "preview", "screen", "hires")
	rr.reconcile(h)
	v1 := rr.versions(a)[0]
	oldHires := digest(b["hires"])

	nb := rr.ladder(h, "hires") // a re-render changes the selected access rung
	res := rr.reconcile(h)
	if res.Successors != 1 {
		t.Fatalf("result %+v, want exactly one successor", res)
	}
	vs := rr.versions(a)
	if len(vs) != 2 {
		t.Fatalf("%d versions, want 2", len(vs))
	}
	v2 := vs[1]
	if v2.Number != 2 || v2.Origin != "rendition" || v2.Predecessor == nil || *v2.Predecessor != v1.ID || v2.OriginalHash != h {
		t.Fatalf("v2 = %+v, want a rendition successor of v1 on the same original", v2)
	}
	if cur := rr.currentVersion(a); cur == nil || *cur != v2.ID {
		t.Fatal("the asset did not move to the successor")
	}
	rr.requireSealedWith("v2", v2, map[string]string{"preview": digest(b["preview"]), "access": digest(nb["hires"])})
	// The predecessor keeps its file set, its pins and its bytes.
	rr.requireSealedWith("v1", rr.versions(a)[0], map[string]string{"preview": digest(b["preview"]), "access": oldHires})
	if got := rr.storedOriginal(oldHires); !bytes.Equal(got, b["hires"]) {
		t.Fatal("the old access copy's bytes changed")
	}
	// A rerun is a no-op.
	if res := rr.reconcile(h); res.Unchanged != 1 || res.Successors != 0 || len(rr.versions(a)) != 2 {
		t.Fatalf("rerun result %+v with %d versions, want unchanged", res, len(rr.versions(a)))
	}
}

func TestReconcile_NonSelectedVariantsNeverMakeASuccessor(t *testing.T) {
	rr := newReconcileRig(t)
	a, h := rr.readyImage(rr.user("rc-nonselected"))
	rr.ladder(h, "col", "preview", "screen", "hires")
	rr.reconcile(h)
	rr.ladder(h, "col", "screen", "hls/master.m3u8", "sprites.jpg", "cover")
	if res := rr.reconcile(h); res.Unchanged != 1 || len(rr.versions(a)) != 1 {
		t.Fatalf("result %+v with %d versions, want unchanged", res, len(rr.versions(a)))
	}
}

func TestReconcile_SharedBytesFanOutPerAsset(t *testing.T) {
	rr := newReconcileRig(t)
	o1, o2 := rr.user("rc-share-1"), rr.user("rc-share-2")
	h, _ := rr.upload(o1, "shared")
	rr.track(h)
	a1 := rr.createWithFile(o1, h)
	a2 := rr.createWithFile(o2, h)
	rr.setProcessing(a1, "ready")
	rr.setProcessing(a2, "ready")
	b := rr.ladder(h, "preview", "hires")
	if res := rr.reconcile(h); res.Assets != 2 || res.Sealed != 2 || res.Promoted != 2 {
		t.Fatalf("result %+v, want both assets sealed from one promotion per key", res)
	}
	want := map[string]string{"preview": digest(b["preview"]), "access": digest(b["hires"])}
	rr.requireSealedWith("first asset", rr.versions(a1)[0], want)
	rr.requireSealedWith("second asset", rr.versions(a2)[0], want)
}

func TestReconcile_ProcessingInFlightIsSkipped_FailedIsSealed(t *testing.T) {
	rr := newReconcileRig(t)
	a, h := rr.readyImage(rr.user("rc-processing"))
	rr.setProcessing(a, "processing")
	b := rr.ladder(h, "preview", "hires")
	if res := rr.reconcile(h); res.Skipped != 1 || res.Promoted != 0 || rr.versions(a)[0].SealedAt != nil {
		t.Fatalf("result %+v: an asset in processing must be left as it is", res)
	}
	// Processing fails: the terminal event requests a reconcile, which
	// seals with whatever verified copy exists.
	if err := assets.New(rr.pool).MarkAssetFailed(rr.ctx, assets.MarkAssetFailedParams{ID: pgtype.UUID{Bytes: a, Valid: true}, FileHash: h, ProcessingError: "boom"}); err != nil {
		t.Fatal(err)
	}
	if n := rr.reconcileJobs(h); n < 1 {
		t.Fatal("a failed processing event requested no reconcile")
	}
	if res := rr.reconcile(h); res.Sealed != 1 {
		t.Fatalf("result %+v, want the failed asset sealed", res)
	}
	rr.requireSealedWith("v1", rr.versions(a)[0], map[string]string{"preview": digest(b["preview"]), "access": digest(b["hires"])})
}

func (rr *reconcileRig) reconcileJobs(hash string) int {
	rr.t.Helper()
	var n int
	if err := rr.pool.QueryRow(rr.ctx, `SELECT count(*) FROM jobs WHERE type = 'asset.version_reconcile' AND status = 'pending'
		AND payload->>'object_hash' = $1`, hash).Scan(&n); err != nil {
		rr.t.Fatal(err)
	}
	return n
}

func TestReconcile_TransientPinsAreReleasedOnFailureAndRecoveredWhenStale(t *testing.T) {
	rr := newReconcileRig(t)
	a, h := rr.readyImage(rr.user("rc-pins"))
	b := rr.ladder(h, "preview", "hires")
	injected := errors.New("injected before the seal")
	rr.r.SetReconcileBeforeAssetTxHook(func(uuid.UUID) error { return injected })
	_, err := rr.r.Reconcile(rr.ctx, h)
	rr.r.SetReconcileBeforeAssetTxHook(nil)
	if !errors.Is(err, injected) {
		t.Fatalf("Reconcile: %v, want the injected failure", err)
	}
	if rr.promotePins(digest(b["preview"]), digest(b["hires"])) != 0 {
		t.Fatal("a failed reconcile left its promotion pins")
	}
	if rr.versions(a)[0].SealedAt != nil {
		t.Fatal("a failed reconcile sealed the version")
	}
	// A pin left by a process that died between promotion and release.
	if _, err := rr.pool.Exec(rr.ctx, `INSERT INTO storage_pins (object_hash, pin_subject_type, pin_subject_id, created_at)
		VALUES ($1, 'version_promote', 'crashed', now() - interval '2 hours')`, digest(b["hires"])); err != nil {
		t.Fatal(err)
	}
	res := rr.reconcile(h)
	if res.StalePinsReleased < 1 || rr.promotePins(digest(b["hires"])) != 0 || res.Sealed != 1 {
		t.Fatalf("result %+v: the stale pin must be released and the version sealed", res)
	}
}

func TestReconcile_RegenerationDuringAReconcile(t *testing.T) {
	// The access rung is regenerated after the reconcile promoted it and
	// before it sealed: the seal uses the promoted (old, immutable) copy,
	// and the next reconcile adds exactly one successor with the new one.
	rr := newReconcileRig(t)
	a, h := rr.readyImage(rr.user("rc-concurrent"))
	b := rr.ladder(h, "preview", "hires")
	var nb map[string][]byte
	rr.r.SetReconcileAfterPromoteHook(func(string) { nb = rr.ladder(h, "hires") })
	rr.reconcile(h)
	rr.r.SetReconcileAfterPromoteHook(nil)
	rr.requireSealedWith("v1", rr.versions(a)[0], map[string]string{"preview": digest(b["preview"]), "access": digest(b["hires"])})
	if res := rr.reconcile(h); res.Successors != 1 {
		t.Fatalf("result %+v, want one successor for the regenerated rung", res)
	}
	vs := rr.versions(a)
	rr.requireSealedWith("v2", vs[1], map[string]string{"preview": digest(b["preview"]), "access": digest(nb["hires"])})
	if res := rr.reconcile(h); res.Unchanged != 1 || len(rr.versions(a)) != 2 {
		t.Fatalf("rerun %+v, want unchanged", res)
	}
}

func TestReconcile_RequestsCoalesceAndFollowARunningJob(t *testing.T) {
	rr := newReconcileRig(t)
	h := strings.Repeat("e", 63) + "1"
	rr.track(h)
	for i := 0; i < 3; i++ {
		if err := assets.EnqueueVersionReconcile(rr.ctx, rr.pool, h); err != nil {
			t.Fatal(err)
		}
	}
	if n := rr.reconcileJobs(h); n != 1 {
		t.Fatalf("%d pending reconciles after three requests, want 1", n)
	}
	// The job starts: a request now must not be absorbed by it.
	var id uuid.UUID
	if err := rr.pool.QueryRow(rr.ctx, `UPDATE jobs SET status = 'running', started_at = now()
		WHERE type = 'asset.version_reconcile' AND payload->>'object_hash' = $1 RETURNING id`, h).Scan(&id); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if err := assets.EnqueueVersionReconcile(rr.ctx, rr.pool, h); err != nil {
			t.Fatal(err)
		}
	}
	var key string
	if err := rr.pool.QueryRow(rr.ctx, `SELECT idempotency_key FROM jobs WHERE type = 'asset.version_reconcile' AND status = 'pending'
		AND payload->>'object_hash' = $1`, h).Scan(&key); err != nil {
		t.Fatalf("no single follow-up request queued after the running job: %v", err)
	}
	if key != "version-reconcile:"+h+":after:"+id.String() {
		t.Fatalf("follow-up key %q, want it keyed after the running job", key)
	}
}

func TestReconcile_TriggersRequestReconciles(t *testing.T) {
	rr := newReconcileRig(t)
	owner := rr.user("rc-triggers")
	// A local asset inserted with bytes and nothing to process.
	h, _ := rr.upload(owner, "trigger-insert")
	rr.track(h)
	if _, err := rr.pool.Exec(rr.ctx, `INSERT INTO assets (title, asset_type, owner_user_ref, file_hash, file_extension)
		VALUES ('ready insert', (SELECT MIN(ref) FROM asset_types), $1, $2, 'zip')`, owner, h); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = rr.pool.Exec(context.Background(), `DELETE FROM assets WHERE file_hash = $1`, h) })
	if rr.reconcileJobs(h) != 1 {
		t.Fatal("a ready insert requested no reconcile")
	}
	// A terminal success event (MarkAssetReady).
	h2, _ := rr.upload(owner, "trigger-ready")
	rr.track(h2)
	a2 := rr.createWithFile(owner, h2)
	if rr.reconcileJobs(h2) != 0 {
		t.Fatal("a pending asset requested a reconcile before processing ended")
	}
	if err := assets.New(rr.pool).MarkAssetReady(rr.ctx, assets.MarkAssetReadyParams{ID: pgtype.UUID{Bytes: a2, Valid: true}, FileHash: h2}); err != nil {
		t.Fatal(err)
	}
	if rr.reconcileJobs(h2) != 1 {
		t.Fatal("MarkAssetReady requested no reconcile")
	}

	// A verified variant write requests one in its own statement, only
	// for keys the policy can choose and only when no preview job for the
	// bytes is in flight (the database trigger, migration 00085).
	h3, _ := rr.upload(owner, "trigger-variant")
	rr.track(h3)
	if _, err := rr.pool.Exec(rr.ctx, `INSERT INTO jobs (type, payload) VALUES ('preview.raster', jsonb_build_object('file_hash', $1::text))`, h3); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = rr.pool.Exec(context.Background(), `DELETE FROM jobs WHERE type = 'preview.raster' AND payload->>'file_hash' = $1`, h3)
	})
	rr.ladder(h3, "hires", "hls/seg_000.ts")
	if n := rr.reconcileJobs(h3); n != 0 {
		t.Fatalf("%d reconciles queued while a preview job was in flight, want none", n)
	}
	if _, err := rr.pool.Exec(rr.ctx, `UPDATE jobs SET status = 'done' WHERE type = 'preview.raster' AND payload->>'file_hash' = $1`, h3); err != nil {
		t.Fatal(err)
	}
	rr.ladder(h3, "hls/seg_001.ts", "sprites.jpg", "cover")
	if n := rr.reconcileJobs(h3); n != 0 {
		t.Fatalf("%d reconciles queued by keys the policy never chooses, want none", n)
	}
	rr.ladder(h3, "hires")
	if rr.reconcileJobs(h3) != 1 {
		t.Fatal("a verified candidate-key write with no preview job in flight requested no reconcile")
	}
}

func TestReconcile_VerifiedRecordAndRequestCommitTogether(t *testing.T) {
	// The request is made inside the statement that records the verified
	// digest: if it cannot be made, the record is not made either, so no
	// successful verified write can leave a rendition change unrequested.
	rr := newReconcileRig(t)
	owner := rr.user("rc-atomic")
	a, h := rr.readyImage(owner)
	rr.ladder(h, "preview", "hires")
	rr.reconcile(h)
	v1 := rr.versions(a)[0]
	if _, err := rr.pool.Exec(rr.ctx, `DELETE FROM jobs WHERE type = 'asset.version_reconcile' AND payload->>'object_hash' = $1`, h); err != nil {
		t.Fatal(err)
	}
	// Every new reconcile request now fails.
	if _, err := rr.pool.Exec(rr.ctx, `ALTER TABLE jobs ADD CONSTRAINT rc_atomic_inject CHECK (type <> 'asset.version_reconcile') NOT VALID`); err != nil {
		t.Fatal(err)
	}
	dropped := false
	drop := func() {
		if !dropped {
			dropped = true
			if _, err := rr.pool.Exec(context.Background(), `ALTER TABLE jobs DROP CONSTRAINT IF EXISTS rc_atomic_inject`); err != nil {
				t.Errorf("drop injected constraint: %v", err)
			}
		}
	}
	t.Cleanup(drop)
	nb := rbytes(t, 2222)
	rr.track(digest(nb))
	_, err := rr.h.Storage.PutVariant(rr.ctx, h, "hires", bytes.NewReader(nb), "image/webp")
	if err == nil {
		t.Fatal("a verified record committed although its reconcile request could not be made")
	}
	fx, ferr := rr.h.Storage.ReadVariantFixity(rr.ctx, h, "hires")
	if ferr != nil {
		t.Fatal(ferr)
	}
	if fx.Status == storage.FixityVerified && fx.SHA256 == digest(nb) {
		t.Fatal("the new bytes are recorded as verified without a reconcile request")
	}
	var hist int
	if err := rr.pool.QueryRow(rr.ctx, `SELECT count(*) FROM storage_variant_digest_history WHERE object_hash = $1 AND content_sha256 = $2`, h, digest(nb)).Scan(&hist); err != nil || hist != 0 {
		t.Fatalf("%d history rows for the unrecorded digest (%v), want 0", hist, err)
	}
	// Once requests can be made again, the same write records and requests.
	drop()
	if _, err := rr.h.Storage.PutVariant(rr.ctx, h, "hires", bytes.NewReader(nb), "image/webp"); err != nil {
		t.Fatalf("PutVariant: %v", err)
	}
	if rr.reconcileJobs(h) != 1 {
		t.Fatal("the recorded write requested no reconcile")
	}
	if res := rr.reconcile(h); res.Successors != 1 {
		t.Fatalf("result %+v, want the requested change as one successor", res)
	}
	if vs := rr.versions(a); len(vs) != 2 || vs[0].ID != v1.ID || rr.copies(vs[1].ID)["access"] != digest(nb) {
		t.Fatal("the successor does not carry the new access copy")
	}
}

func TestAccessCandidateKey_SQLMatchesGo(t *testing.T) {
	rr := newReconcileRig(t)
	for _, k := range []string{"col", "preview", "screen", "hires", "display-4k", "thumb_s", "4k",
		"original", "poster", "cover", "embedded-preview", "iso", "iso/source.png", "hls/master.m3u8",
		"turntable/0000.png", "views/top.png", "sprites.jpg", "sprites.vtt", "sub.en.vtt", "Hires", "with space", "",
		strings.Repeat("a", 64), strings.Repeat("a", 65), "-lead", "_lead"} {
		var sqlOK bool
		if err := rr.pool.QueryRow(rr.ctx, `SELECT asset_access_candidate_key($1)`, k).Scan(&sqlOK); err != nil {
			t.Fatal(err)
		}
		if sqlOK != assets.IsAccessCandidateKey(k) {
			t.Errorf("key %q: SQL says %v, Go says %v", k, sqlOK, assets.IsAccessCandidateKey(k))
		}
	}
}

func TestSeal_DatabaseRefusesUnheldUnverifiedOrForeignCopies(t *testing.T) {
	rr := newReconcileRig(t)
	owner := rr.user("rc-dbrules")
	a, h := rr.readyImage(owner)
	v1 := rr.versions(a)[0]
	rr.ladder(h, "hires") // h's real hires: recorded, so it has provenance
	seal := `SELECT asset_version_seal($1, $2::jsonb)`
	entry := func(hash string, size int64, from, key string) string {
		return `[{"role":"access","object_hash":"` + hash + `","size_bytes":` + strconv.FormatInt(size, 10) +
			`,"media_type":"image/webp","derived_from_hash":"` + from + `","derived_variant_key":"` + key + `"}]`
	}
	refusedWith := func(what, want string, args ...any) {
		t.Helper()
		_, err := rr.pool.Exec(rr.ctx, seal, args...)
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: err %v, want %q", what, err, want)
		}
	}

	// An unrelated object: verified, held by a promotion pin, presented
	// with the right original and a real key. Its digest was never that
	// variant's, so it has no provenance.
	forged, forgedSize := rr.upload(owner, "forged")
	rr.track(forged)
	if err := rr.h.Storage.AddPin(rr.ctx, storage.PinRef{SubjectType: storage.PinSubjectTypeVersionPromote, SubjectID: "rc-forged"}, forged); err != nil {
		t.Fatal(err)
	}
	refusedWith("a forged copy under the real key", "has no recorded provenance", v1.ID, entry(forged, forgedSize, h, "hires"))
	refusedWith("a forged copy under a key never written", "has no recorded provenance", v1.ID, entry(forged, forgedSize, h, "screen"))
	refusedWith("a copy derived from other bytes", "named derivative of the version's own original", v1.ID, entry(forged, forgedSize, forged, "hires"))

	// The genuine copy, but no longer held (its promotion was released).
	p, err := rr.h.Storage.PromoteVariant(rr.ctx, h, "hires")
	if err != nil {
		t.Fatal(err)
	}
	rr.track(p.Hash)
	if err := rr.h.Storage.ReleasePromotion(rr.ctx, p); err != nil {
		t.Fatal(err)
	}
	refusedWith("an unheld genuine copy", "neither a held promotion nor carried forward", v1.ID, entry(p.Hash, p.Size, h, "hires"))

	// Held again, but its own stored bytes are not verified.
	p, err = rr.h.Storage.PromoteVariant(rr.ctx, h, "hires")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rr.h.Storage.ReleasePromotion(context.Background(), p) }()
	if _, err := rr.pool.Exec(rr.ctx, `UPDATE storage_variants SET fixity_status = 'unverifiable', content_sha256 = NULL, content_size_bytes = NULL, digest_source = NULL
		WHERE object_hash = $1 AND variant_key = 'original'`, p.Hash); err != nil {
		t.Fatal(err)
	}
	refusedWith("an unverified copy", "is not a verified object of its own", v1.ID, entry(p.Hash, p.Size, h, "hires"))
	if rr.versions(a)[0].SealedAt != nil {
		t.Fatal("a refused seal sealed the version")
	}
	// Verified again: the genuine, held copy seals.
	if out, err := rr.h.Storage.RecheckVariant(rr.ctx, p.Hash, storage.VariantOriginal); err != nil || out != storage.RecheckVerified {
		t.Fatalf("recheck the copy: %s %v", out, err)
	}
	if _, err := rr.pool.Exec(rr.ctx, seal, v1.ID, entry(p.Hash, p.Size, h, "hires")); err != nil {
		t.Fatalf("the genuine held copy: %v", err)
	}

	// And no seal over an unverified original.
	a2, h2 := rr.readyImage(owner)
	if _, err := rr.pool.Exec(rr.ctx, `UPDATE storage_variants SET fixity_status = 'unverifiable', content_sha256 = NULL, content_size_bytes = NULL, digest_source = NULL
		WHERE object_hash = $1 AND variant_key = 'original'`, h2); err != nil {
		t.Fatal(err)
	}
	rr.maFixture.refused("a seal over an unverified original", `SELECT asset_version_seal($1)`, rr.versions(a2)[0].ID)
}

func TestBackfilledDrafts_SplitByOriginalFixity(t *testing.T) {
	rr := newReconcileRig(t)
	owner := rr.user("rc-backfill")
	mkDraft := func(label string, verified bool) string {
		h, _ := rr.upload(owner, label)
		rr.track(h)
		if !verified {
			if _, err := rr.pool.Exec(rr.ctx, `UPDATE storage_variants SET fixity_status = 'unverifiable', content_sha256 = NULL, content_size_bytes = NULL, digest_source = NULL
				WHERE object_hash = $1 AND variant_key = 'original'`, h); err != nil {
				t.Fatal(err)
			}
		}
		// A version as migration 00084's backfill made it: the insert
		// trigger off for this transaction, v1 created as backfill_current.
		rr.keepTriggerEnabled("assets", "assets_version_one_trg")
		tx, err := rr.pool.Begin(rr.ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback(context.Background()) }()
		if _, err := tx.Exec(rr.ctx, `ALTER TABLE assets DISABLE TRIGGER assets_version_one_trg`); err != nil {
			t.Fatal(err)
		}
		var id, v uuid.UUID
		if err := tx.QueryRow(rr.ctx, `INSERT INTO assets (title, asset_type, owner_user_ref, file_hash, file_extension)
			VALUES ('backfilled', (SELECT MIN(ref) FROM asset_types), $1, $2, 'png') RETURNING id, current_version_id`, owner, h).Scan(&id, &v); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(rr.ctx, `SELECT asset_version_create($1, $2, 1, NULL, 'backfill_current', $3, 'png', NULL, NULL, NULL)`, id, v, h); err != nil {
			t.Fatal(err)
		}
		// The deferred checks run now, so the trigger can be re-enabled
		// before the commit (ALTER TABLE refuses pending trigger events).
		if _, err := tx.Exec(rr.ctx, `SET CONSTRAINTS ALL IMMEDIATE`); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(rr.ctx, `ALTER TABLE assets ENABLE TRIGGER assets_version_one_trg`); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(rr.ctx); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _, _ = rr.pool.Exec(context.Background(), `DELETE FROM assets WHERE id = $1`, id) })
		return h
	}
	ok, notYet := mkDraft("verified", true), mkDraft("unverified", false)
	eligible, ineligible, drafts, err := assets.BackfilledDrafts(rr.ctx, rr.pool)
	if err != nil {
		t.Fatal(err)
	}
	has := func(list []string, h string) bool {
		for _, x := range list {
			if x == h {
				return true
			}
		}
		return false
	}
	if !has(eligible, ok) || has(ineligible, ok) || !has(ineligible, notYet) || has(eligible, notYet) || drafts < 2 {
		t.Fatalf("eligible %d / ineligible %d / drafts %d: the verified hash must be eligible and the other not", len(eligible), len(ineligible), drafts)
	}
}

func TestDigestHistory_IsInsertOnlyAndMirrorsVerifiedRows(t *testing.T) {
	rr := newReconcileRig(t)
	_, h := rr.readyImage(rr.user("rc-history"))
	b := rr.ladder(h, "hires")
	var gen int64
	if err := rr.pool.QueryRow(rr.ctx, `SELECT generation FROM storage_variant_digest_history WHERE object_hash = $1 AND variant_key = 'hires' AND content_sha256 = $2`,
		h, digest(b["hires"])).Scan(&gen); err != nil {
		t.Fatalf("the verified hires write left no provenance row: %v", err)
	}
	f := rr.maFixture
	// A row that no verified variant row backs: a forged provenance claim.
	f.refused("a forged history row", `INSERT INTO storage_variant_digest_history (object_hash, variant_key, generation, content_sha256, content_size_bytes)
		VALUES ($1, 'hires', $2, $3, 10)`, h, gen+7, strings.Repeat("f", 64))
	f.refused("changing a history row", `UPDATE storage_variant_digest_history SET content_sha256 = $2 WHERE object_hash = $1`, h, strings.Repeat("f", 64))
	f.refused("removing a history row", `DELETE FROM storage_variant_digest_history WHERE object_hash = $1`, h)
	// A regeneration adds a row and keeps the old one.
	nb := rr.ladder(h, "hires")
	var n int
	if err := rr.pool.QueryRow(rr.ctx, `SELECT count(*) FROM storage_variant_digest_history WHERE object_hash = $1 AND variant_key = 'hires'
		AND content_sha256 IN ($2, $3)`, h, digest(b["hires"]), digest(nb["hires"])).Scan(&n); err != nil || n != 2 {
		t.Fatalf("%d provenance rows after a regeneration (%v), want both generations", n, err)
	}
}

// --- #1639: operator reconcile request for a terminal draft -------------

// terminalDraft is a local asset whose processing ended (status), with
// its unsealed version 1 and NO asset.version_reconcile job: the terminal
// event's request is removed, as when the job was lost.
func (rr *reconcileRig) terminalDraft(owner int64, status string) (uuid.UUID, uuid.UUID, string) {
	rr.t.Helper()
	a, h := rr.readyImage(owner)
	if status != "ready" {
		rr.setProcessing(a, status)
	}
	rr.execJobs(`DELETE FROM jobs WHERE type = 'asset.version_reconcile' AND payload->>'object_hash' = $1`, h)
	v := rr.versions(a)
	if len(v) != 1 || v[0].SealedAt != nil {
		rr.t.Fatalf("terminalDraft: versions %+v, want one draft", v)
	}
	return a, v[0].ID, h
}

func (rr *reconcileRig) execJobs(sql string, args ...any) {
	rr.t.Helper()
	if _, err := rr.pool.Exec(rr.ctx, sql, args...); err != nil {
		rr.t.Fatal(err)
	}
}

type reconcileJobRow struct {
	ID        uuid.UUID
	Status    string
	Attempts  int32
	Key       string
	LastError string
	Finished  bool
	ClaimedBy string
}

// jobsOf lists the asset.version_reconcile jobs for hash, oldest first.
// (Other types name the same bytes too, such as storage.format_identify;
// allJobsOf lists those.)
func (rr *reconcileRig) jobsOf(hash string) []reconcileJobRow {
	return rr.jobsWhere(hash, true)
}

// allJobsOf lists every job whose payload names hash, of any type.
func (rr *reconcileRig) allJobsOf(hash string) []reconcileJobRow {
	return rr.jobsWhere(hash, false)
}

func (rr *reconcileRig) jobsWhere(hash string, reconcileOnly bool) []reconcileJobRow {
	rr.t.Helper()
	rows, err := rr.pool.Query(rr.ctx, `SELECT id, status, attempts, COALESCE(idempotency_key, ''), COALESCE(last_error, ''),
		finished_at IS NOT NULL, COALESCE(claimed_by, '') FROM jobs
		WHERE (payload->>'object_hash' = $1 OR payload->>'file_hash' = $1)
		  AND (NOT $2 OR type = 'asset.version_reconcile') ORDER BY enqueued_at, id`, hash, reconcileOnly)
	if err != nil {
		rr.t.Fatal(err)
	}
	defer rows.Close()
	var out []reconcileJobRow
	for rows.Next() {
		var j reconcileJobRow
		if err := rows.Scan(&j.ID, &j.Status, &j.Attempts, &j.Key, &j.LastError, &j.Finished, &j.ClaimedBy); err != nil {
			rr.t.Fatal(err)
		}
		out = append(out, j)
	}
	return out
}

// queueSnapshot is every column of every job naming hash, as text.
func (rr *reconcileRig) queueSnapshot(hash string) string {
	rr.t.Helper()
	var s string
	if err := rr.pool.QueryRow(rr.ctx, `SELECT COALESCE(string_agg(to_jsonb(j)::text, ',' ORDER BY id), '') FROM jobs j
		WHERE payload->>'object_hash' = $1 OR payload->>'file_hash' = $1`, hash).Scan(&s); err != nil {
		rr.t.Fatal(err)
	}
	return s
}

// draftState is the asset's processing and version state the request must
// never change: processing status and error, current version, and each
// version's seal and announcement.
func (rr *reconcileRig) draftState(a uuid.UUID) string {
	rr.t.Helper()
	var s string
	if err := rr.pool.QueryRow(rr.ctx, `SELECT COALESCE((SELECT a.processing_status || '|' || COALESCE(a.processing_error, '') || '|' ||
		COALESCE(a.current_version_id::text, '') || '|' || COALESCE((SELECT string_agg(v.id::text || ':' ||
		COALESCE(v.sealed_at::text, '') || ':' || COALESCE(v.announced_at::text, ''), ',' ORDER BY v.number)
		FROM asset_versions v WHERE v.asset_id = a.id), '') FROM assets a WHERE a.id = $1), '')`, a).Scan(&s); err != nil {
		rr.t.Fatal(err)
	}
	return s
}

func (rr *reconcileRig) terminalRequest(a uuid.UUID, version *uuid.UUID, apply bool) *assets.TerminalDraftReconcile {
	rr.t.Helper()
	res, err := assets.TerminalDraftReconcileRequest(rr.ctx, rr.pool, a, version, apply)
	if err != nil {
		rr.t.Fatalf("TerminalDraftReconcileRequest: %v", err)
	}
	return res
}

// runRequestedJob hands the requested job's own payload to the ordinary
// reconcile handler, as a worker that claimed it would.
func (rr *reconcileRig) runRequestedJob(id uuid.UUID) {
	rr.t.Helper()
	var payload []byte
	if err := rr.pool.QueryRow(rr.ctx, `SELECT payload FROM jobs WHERE id = $1`, id).Scan(&payload); err != nil {
		rr.t.Fatal(err)
	}
	if _, err := rr.r.Handle(rr.ctx, &jobs.Claim{ID: id, Type: jobs.TypeAssetVersionReconcile, Payload: payload}); err != nil {
		rr.t.Fatalf("reconcile handler: %v", err)
	}
}

func TestTerminalDraftReconcile_LostRequest_DryRunThenOneRequestThenWorkerSealsTheSameVersion(t *testing.T) {
	rr := newReconcileRig(t)
	a, v, h := rr.terminalDraft(rr.user("td-lost"), "ready")
	before := rr.draftState(a)

	dry := rr.terminalRequest(a, nil, false)
	if dry.Outcome != assets.TerminalDraftEligible || dry.RequestedJobID != nil || dry.VersionID == nil || *dry.VersionID != v ||
		dry.OriginalHash != h || dry.ProcessingStatus != "ready" || dry.Retired != 0 {
		t.Fatalf("dry run %+v, want eligible for version %s", dry, v)
	}
	if j := rr.jobsOf(h); len(j) != 0 {
		t.Fatalf("a dry run wrote jobs %+v", j)
	}
	if _, err := assets.TerminalDraftReconcileRequest(rr.ctx, rr.pool, a, nil, true); err == nil {
		t.Fatal("apply without the expected version was accepted")
	}

	got := rr.terminalRequest(a, &v, true)
	if got.Outcome != assets.TerminalDraftEligible || got.RequestedJobID == nil || got.Retired != 0 {
		t.Fatalf("apply %+v, want one request", got)
	}
	j := rr.jobsOf(h)
	if len(j) != 1 || j[0].ID != *got.RequestedJobID || j[0].Status != "pending" || j[0].Key != "version-reconcile:"+h {
		t.Fatalf("queue %+v, want one pending version-reconcile:%s", j, h)
	}
	if after := rr.draftState(a); after != before {
		t.Fatalf("the request changed the asset or its versions: %s -> %s", before, after)
	}

	// A repeat is a no-op: the queued job already covers the draft.
	again := rr.terminalRequest(a, &v, true)
	if again.RequestedJobID != nil || again.Outcome != assets.TerminalDraftReconcilePending {
		t.Fatalf("repeat %+v, want reconcile_pending", again)
	}
	if n := len(rr.jobsOf(h)); n != 1 {
		t.Fatalf("repeat left %d jobs, want 1", n)
	}

	// The ordinary worker seals the same immutable version.
	rr.runRequestedJob(*got.RequestedJobID)
	vs := rr.versions(a)
	if len(vs) != 1 || vs[0].ID != v || vs[0].SealedAt == nil || vs[0].OriginalHash != h {
		t.Fatalf("after the worker: versions %+v, want version %s sealed", vs, v)
	}
	if res := rr.terminalRequest(a, &v, false); res.Outcome != assets.TerminalDraftAlreadySealed {
		t.Fatalf("after sealing: %+v, want already_sealed", res)
	}
}

func TestTerminalDraftReconcile_ExhaustedPendingRowIsRetiredThenRequested(t *testing.T) {
	rr := newReconcileRig(t)
	a, v, h := rr.terminalDraft(rr.user("td-exhausted"), "failed")
	// The shape the lease watchdog left before #1639: pending, attempts
	// used up, holding the in-flight key, so every new request coalesced
	// into it and nothing ran.
	if err := assets.EnqueueVersionReconcile(rr.ctx, rr.pool, h); err != nil {
		t.Fatal(err)
	}
	rr.execJobs(`UPDATE jobs SET attempts = max_attempts, last_error = 'boom [lease expired]'
		WHERE type = 'asset.version_reconcile' AND payload->>'object_hash' = $1`, h)
	old := rr.jobsOf(h)
	if len(old) != 1 || old[0].Status != "pending" {
		t.Fatalf("seed %+v", old)
	}
	if err := assets.EnqueueVersionReconcile(rr.ctx, rr.pool, h); err != nil {
		t.Fatal(err)
	}
	if j := rr.jobsOf(h); len(j) != 1 {
		t.Fatalf("precondition: the exhausted row should absorb a normal request, queue %+v", j)
	}
	// A chained key, as the enqueue function writes after a running job
	// ("...:after:<id>"), also left exhausted.
	chained := uuid.New()
	rr.execJobs(`INSERT INTO jobs (id, type, payload, priority, attempts, max_attempts, idempotency_key, enqueued_at)
		VALUES ($1, 'asset.version_reconcile', jsonb_build_object('object_hash', $2::text), 200, 3, 3,
		        'version-reconcile:' || $2::text || ':after:' || $3::text, now() + interval '1 second')`, chained, h, old[0].ID)

	before := rr.queueSnapshot(h)
	dry := rr.terminalRequest(a, &v, false)
	if dry.Outcome != assets.TerminalDraftEligible || dry.Retired != 2 || dry.RequestedJobID != nil {
		t.Fatalf("dry run %+v, want eligible with both exhausted rows to retire", dry)
	}
	if rr.queueSnapshot(h) != before {
		t.Fatal("a dry run changed the queue")
	}
	got := rr.terminalRequest(a, &v, true)
	if got.RequestedJobID == nil || *got.RequestedJobID == old[0].ID || got.Retired != 2 {
		t.Fatalf("apply %+v, want a new request", got)
	}
	j := rr.jobsOf(h)
	if len(j) != 3 {
		t.Fatalf("queue %+v, want the two retired rows and one new request", j)
	}
	byID := map[uuid.UUID]reconcileJobRow{}
	for _, r := range j {
		byID[r.ID] = r
	}
	retired, chainedRow, fresh := byID[old[0].ID], byID[chained], byID[*got.RequestedJobID]
	if retired.ID != old[0].ID || retired.Status != "failed" || !retired.Finished ||
		!strings.HasPrefix(retired.LastError, "boom [lease expired]") || !strings.Contains(retired.LastError, "retired by aa reconcile-asset-versions") {
		t.Fatalf("retired row %+v", retired)
	}
	if chainedRow.ID != chained || chainedRow.Status != "failed" || !chainedRow.Finished {
		t.Fatalf("chained row %+v, want retired", chainedRow)
	}
	if fresh.ID != *got.RequestedJobID || fresh.Status != "pending" || fresh.Attempts != 0 || fresh.Key != "version-reconcile:"+h {
		t.Fatalf("new request %+v", fresh)
	}
	rr.runRequestedJob(fresh.ID)
	if vs := rr.versions(a); len(vs) != 1 || vs[0].ID != v || vs[0].SealedAt == nil {
		t.Fatalf("after the worker: %+v, want version %s sealed", vs, v)
	}
}

func TestTerminalDraftReconcile_ConcurrentRequestsOnSharedBytesQueueOneJob(t *testing.T) {
	rr := newReconcileRig(t)
	a, va, h := rr.terminalDraft(rr.user("td-share-a"), "ready")
	b := rr.createWithFile(rr.user("td-share-b"), h)
	rr.setProcessing(b, "failed")
	rr.execJobs(`DELETE FROM jobs WHERE type = 'asset.version_reconcile' AND payload->>'object_hash' = $1`, h)
	vb := rr.versions(b)[0].ID

	type req struct {
		asset, version uuid.UUID
	}
	reqs := []req{{a, va}, {a, va}, {b, vb}, {b, vb}}
	results := make([]*assets.TerminalDraftReconcile, len(reqs))
	errs := make([]error, len(reqs))
	var wg sync.WaitGroup
	for i, r := range reqs {
		wg.Add(1)
		go func(i int, r req) {
			defer wg.Done()
			v := r.version
			results[i], errs[i] = assets.TerminalDraftReconcileRequest(rr.ctx, rr.pool, r.asset, &v, true)
		}(i, r)
	}
	wg.Wait()
	applied := 0
	for i, res := range results {
		if errs[i] != nil {
			t.Fatalf("request %d: %v", i, errs[i])
		}
		switch {
		case res.RequestedJobID != nil:
			applied++
		case res.Outcome != assets.TerminalDraftReconcilePending:
			t.Fatalf("request %d: %+v, want applied or reconcile_pending", i, res)
		}
	}
	j := rr.jobsOf(h)
	if applied != 1 || len(j) != 1 || j[0].Status != "pending" {
		t.Fatalf("applied %d, queue %+v; want exactly one request for the shared bytes", applied, j)
	}
	rr.runRequestedJob(j[0].ID)
	for who, id := range map[string]uuid.UUID{"a": a, "b": b} {
		if vs := rr.versions(id); len(vs) != 1 || vs[0].SealedAt == nil {
			t.Fatalf("asset %s: %+v, want its version sealed by the one job", who, vs)
		}
	}
}

func TestTerminalDraftReconcile_LiveOrUnrelatedJobsAreLeftAlone(t *testing.T) {
	cases := []struct {
		name    string
		shape   string // SQL on the draft's own reconcile job ($1 = hash)
		outcome string
	}{
		{"claimable", ``, assets.TerminalDraftReconcilePending},
		{"scheduled", `UPDATE jobs SET scheduled_for = now() + interval '1 hour' WHERE type = 'asset.version_reconcile' AND payload->>'object_hash' = $1`, assets.TerminalDraftReconcileScheduled},
		{"running", `UPDATE jobs SET status = 'running', attempts = 1, claimed_by = 'aa://test/w0', claimed_at = now(),
			lease_expires_at = now() + interval '5 minutes' WHERE type = 'asset.version_reconcile' AND payload->>'object_hash' = $1`, assets.TerminalDraftReconcileRunning},
		{"running, lease expired", `UPDATE jobs SET status = 'running', attempts = 3, claimed_by = 'aa://test/w0', claimed_at = now(),
			lease_expires_at = now() - interval '1 minute' WHERE type = 'asset.version_reconcile' AND payload->>'object_hash' = $1`, assets.TerminalDraftReconcileRunning},
		// The handler runs a matching local row whatever its key, so these
		// block too (and a NULL key must not break the read).
		{"claimable, no key", `UPDATE jobs SET idempotency_key = NULL WHERE type = 'asset.version_reconcile' AND payload->>'object_hash' = $1`, assets.TerminalDraftReconcilePending},
		{"running, custom key", `UPDATE jobs SET idempotency_key = 'custom', status = 'running', attempts = 1, claimed_by = 'aa://test/w0',
			claimed_at = now(), lease_expires_at = now() + interval '5 minutes' WHERE type = 'asset.version_reconcile' AND payload->>'object_hash' = $1`, assets.TerminalDraftReconcileRunning},
		{"scheduled, malformed key", `UPDATE jobs SET idempotency_key = idempotency_key || ':after:not-a-uuid',
			scheduled_for = now() + interval '1 hour' WHERE type = 'asset.version_reconcile' AND payload->>'object_hash' = $1`, assets.TerminalDraftReconcileScheduled},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rr := newReconcileRig(t)
			a, v, h := rr.terminalDraft(rr.user("td-live"), "ready")
			if err := assets.EnqueueVersionReconcile(rr.ctx, rr.pool, h); err != nil {
				t.Fatal(err)
			}
			if tc.shape != "" {
				rr.execJobs(tc.shape, h)
			}
			before, state := rr.queueSnapshot(h), rr.draftState(a)
			for _, apply := range []bool{false, true} {
				res := rr.terminalRequest(a, &v, apply)
				if res.Outcome != tc.outcome || res.RequestedJobID != nil || res.Retired != 0 {
					t.Fatalf("apply=%v: %+v, want %s and no write", apply, res, tc.outcome)
				}
			}
			if after := rr.queueSnapshot(h); after != before {
				t.Fatalf("the queue changed:\n%s\n%s", before, after)
			}
			if after := rr.draftState(a); after != state {
				t.Fatalf("the draft changed: %s -> %s", state, after)
			}
		})
	}

	// Rows that cannot run and do not hold the enqueue function's key are
	// left alone and do not block: exhausted local rows with no key, a
	// custom key or a malformed suffix. Never touched either: another job
	// type naming the bytes, another origin's exhausted row, and an
	// exhausted row for OTHER bytes.
	rr := newReconcileRig(t)
	a, v, h := rr.terminalDraft(rr.user("td-scope"), "ready")
	_, _, other := rr.terminalDraft(rr.user("td-scope-other"), "ready")
	ins := `INSERT INTO jobs (type, payload, attempts, max_attempts, idempotency_key, origin_server_id)
		VALUES ('asset.version_reconcile', jsonb_build_object('object_hash', $1::text), 3, 3, $2, $3)`
	rr.execJobs(ins, h, nil, nil)
	rr.execJobs(ins, h, "someone-else", nil)
	rr.execJobs(ins, h, "version-reconcile:"+h+":after:not-a-uuid", nil)
	rr.execJobs(ins, h, "version-reconcile:"+h+":after:"+uuid.NewString(), uuid.New()) // another origin's
	rr.execJobs(`INSERT INTO jobs (type, payload, attempts, max_attempts) VALUES ('preview.raster', jsonb_build_object('file_hash', $1::text), 3, 3)`, h)
	if err := assets.EnqueueVersionReconcile(rr.ctx, rr.pool, other); err != nil {
		t.Fatal(err)
	}
	rr.execJobs(`UPDATE jobs SET attempts = max_attempts WHERE type = 'asset.version_reconcile' AND payload->>'object_hash' = $1`, other)
	t.Cleanup(func() {
		_, _ = rr.pool.Exec(context.Background(), `DELETE FROM jobs WHERE payload->>'file_hash' = $1`, h)
	})
	before, otherBefore := rr.allJobsOf(h), rr.queueSnapshot(other)
	dry := rr.terminalRequest(a, &v, false)
	if dry.Outcome != assets.TerminalDraftEligible || dry.Retired != 0 || dry.RequestedJobID != nil {
		t.Fatalf("dry run %+v, want eligible with nothing to retire", dry)
	}
	res := rr.terminalRequest(a, &v, true)
	if res.RequestedJobID == nil || res.Retired != 0 {
		t.Fatalf("apply %+v, want a request with nothing retired", res)
	}
	after := rr.allJobsOf(h)
	for _, b := range before {
		found := false
		for _, g := range after {
			if g == b {
				found = true
			}
		}
		if !found {
			t.Fatalf("job %+v changed; now %+v", b, after)
		}
	}
	if len(after) != len(before)+1 {
		t.Fatalf("jobs %d -> %d, want exactly one new request", len(before), len(after))
	}
	if s := rr.queueSnapshot(other); s != otherBefore {
		t.Fatal("another hash's exhausted row was touched")
	}
}

// More than a hundred old exhausted rows with no key, a custom key or a
// malformed suffix neither block recovery nor are touched by it: the queue
// is read as one aggregate, with no row cap, and only the row holding the
// enqueue function's key is retired.
func TestTerminalDraftReconcile_ManyOldUnkeyedRowsDoNotBlockRecovery(t *testing.T) {
	rr := newReconcileRig(t)
	a, v, h := rr.terminalDraft(rr.user("td-many"), "failed")
	const old = 150
	rr.execJobs(`INSERT INTO jobs (type, payload, attempts, max_attempts, idempotency_key, last_error, enqueued_at)
		SELECT 'asset.version_reconcile', jsonb_build_object('object_hash', $1::text), 3, 3,
		       CASE g % 3 WHEN 0 THEN NULL WHEN 1 THEN 'custom-' || g
		                  ELSE 'version-reconcile:' || $1::text || ':after:bad-' || g END,
		       'old ' || g, now() - interval '1 day' + g * interval '1 second'
		  FROM generate_series(1, $2::int) g`, h, old)
	if err := assets.EnqueueVersionReconcile(rr.ctx, rr.pool, h); err != nil {
		t.Fatal(err)
	}
	rr.execJobs(`UPDATE jobs SET attempts = max_attempts
		WHERE type = 'asset.version_reconcile' AND payload->>'object_hash' = $1 AND idempotency_key = 'version-reconcile:' || $1::text`, h)
	before := rr.jobsOf(h)
	var root uuid.UUID
	for _, j := range before {
		if j.Key == "version-reconcile:"+h {
			root = j.ID
		}
	}
	if len(before) != old+1 || root == uuid.Nil {
		t.Fatalf("seed: %d reconcile rows, want %d plus the exhausted root-key row", len(before), old+1)
	}
	snap := rr.queueSnapshot(h)
	dry := rr.terminalRequest(a, &v, false)
	if dry.Outcome != assets.TerminalDraftEligible || dry.Retired != 1 || dry.RequestedJobID != nil {
		t.Fatalf("dry run %+v, want eligible with the one root-key row to retire", dry)
	}
	if rr.queueSnapshot(h) != snap {
		t.Fatal("a dry run changed the queue")
	}
	got := rr.terminalRequest(a, &v, true)
	if got.Outcome != assets.TerminalDraftEligible || got.RequestedJobID == nil || got.Retired != 1 {
		t.Fatalf("apply %+v, want one request with one row retired", got)
	}
	after := map[uuid.UUID]reconcileJobRow{}
	for _, j := range rr.jobsOf(h) {
		after[j.ID] = j
	}
	if len(after) != old+2 {
		t.Fatalf("%d reconcile rows after, want %d (the old rows plus one request)", len(after), old+2)
	}
	for _, b := range before {
		g := after[b.ID]
		switch {
		case b.ID == root:
			if g.Status != "failed" || !g.Finished || !strings.Contains(g.LastError, "retired by aa reconcile-asset-versions") {
				t.Fatalf("root-key row %+v, want retired", g)
			}
		case g != b:
			t.Fatalf("old row changed: %+v -> %+v", b, g)
		}
	}
	fresh := after[*got.RequestedJobID]
	if fresh.Status != "pending" || fresh.Attempts != 0 || fresh.Key != "version-reconcile:"+h {
		t.Fatalf("new request %+v", fresh)
	}
	rr.runRequestedJob(fresh.ID)
	if vs := rr.versions(a); len(vs) != 1 || vs[0].ID != v || vs[0].SealedAt == nil {
		t.Fatalf("after the worker: %+v, want version %s sealed", vs, v)
	}
}

// Another origin's row holding the request's key absorbs the enqueue: the
// request leaves no claimable local job, so nothing is kept (not even the
// retire) and the refusal says which row holds the key.
func TestTerminalDraftReconcile_KeyHeldElsewhereIsReportedAndRolledBack(t *testing.T) {
	rr := newReconcileRig(t)
	a, v, h := rr.terminalDraft(rr.user("td-held"), "ready")
	holder := uuid.New()
	rr.execJobs(`INSERT INTO jobs (id, type, payload, idempotency_key, origin_server_id)
		VALUES ($1, 'asset.version_reconcile', jsonb_build_object('object_hash', $2::text), 'version-reconcile:' || $2::text, $3)`, holder, h, uuid.New())
	rr.execJobs(`INSERT INTO jobs (type, payload, attempts, max_attempts, idempotency_key)
		VALUES ('asset.version_reconcile', jsonb_build_object('object_hash', $1::text), 3, 3,
		        'version-reconcile:' || $1::text || ':after:' || $2::text)`, h, uuid.NewString())
	dry := rr.terminalRequest(a, &v, false)
	if dry.Outcome != assets.TerminalDraftEligible || dry.Retired != 1 {
		t.Fatalf("dry run %+v, want eligible with the local exhausted row to retire", dry)
	}
	before, state := rr.queueSnapshot(h), rr.draftState(a)
	res := rr.terminalRequest(a, &v, true)
	if res.RequestedJobID != nil || res.Retired != 0 || res.Outcome != assets.TerminalDraftRequestBlocked || !strings.Contains(res.Detail, holder.String()) {
		t.Fatalf("apply %+v, want request_blocked naming job %s", res, holder)
	}
	if rr.queueSnapshot(h) != before || rr.draftState(a) != state {
		t.Fatal("a blocked request changed the queue or the draft")
	}
}

func TestTerminalDraftReconcile_Refusals(t *testing.T) {
	rr := newReconcileRig(t)
	owner := rr.user("td-refuse")
	check := func(name string, a uuid.UUID, version *uuid.UUID, want string) {
		t.Helper()
		var hash string
		_ = rr.pool.QueryRow(rr.ctx, `SELECT COALESCE(file_hash, '') FROM assets WHERE id = $1`, a).Scan(&hash)
		before, state := rr.queueSnapshot(hash), rr.draftState(a)
		for _, apply := range []bool{false, true} {
			v := version
			if apply && v == nil {
				vv := uuid.New()
				v = &vv
			}
			res, err := assets.TerminalDraftReconcileRequest(rr.ctx, rr.pool, a, v, apply)
			if err != nil {
				t.Fatalf("%s apply=%v: %v", name, apply, err)
			}
			if want == assets.TerminalDraftVersionMismatch && !apply && version == nil {
				continue // a dry run without a version cannot mismatch
			}
			if res.Outcome != want || res.RequestedJobID != nil || res.Retired != 0 {
				t.Fatalf("%s apply=%v: %+v, want %s", name, apply, res, want)
			}
		}
		if hash != "" && rr.queueSnapshot(hash) != before {
			t.Fatalf("%s: the queue changed", name)
		}
		if rr.draftState(a) != state {
			t.Fatalf("%s: the draft changed", name)
		}
	}

	check("unknown asset", uuid.New(), nil, assets.TerminalDraftAssetNotFound)

	for _, status := range []string{"pending", "processing"} {
		a, v, _ := rr.terminalDraft(owner, "ready")
		rr.setProcessing(a, status)
		rr.execJobs(`DELETE FROM jobs WHERE type = 'asset.version_reconcile' AND payload->>'object_hash' = (SELECT file_hash FROM assets WHERE id = $1)`, a)
		check("processing "+status, a, &v, assets.TerminalDraftProcessingNotTerminal)
	}

	a, _, _ := rr.terminalDraft(owner, "failed")
	wrong := uuid.New()
	check("wrong version", a, &wrong, assets.TerminalDraftVersionMismatch)

	ua, uv, uh := rr.terminalDraft(owner, "ready")
	rr.execJobs(`UPDATE storage_variants SET fixity_status = 'unverifiable', content_sha256 = NULL, content_size_bytes = NULL, digest_source = NULL
		WHERE object_hash = $1 AND variant_key = 'original'`, uh)
	check("unverified original", ua, &uv, assets.TerminalDraftOriginalUnverified)

	sa, sv, sh := rr.terminalDraft(owner, "ready")
	rr.reconcile(sh)
	check("already sealed", sa, &sv, assets.TerminalDraftAlreadySealed)

	da, dv, _ := rr.terminalDraft(owner, "ready")
	rr.execJobs(`UPDATE assets SET deleted_at = now() WHERE id = $1`, da)
	check("deleted", da, &dv, assets.TerminalDraftAssetDeleted)

	rh, _ := rr.upload(owner, "td-remote")
	rr.track(rh)
	remote := uuid.New()
	rr.execJobs(`INSERT INTO assets (id, title, asset_type, file_hash, origin_server_id, processing_status)
		VALUES ($1, 'received', (SELECT MIN(ref) FROM asset_types), $2, $3, 'ready')`, remote, rh, uuid.New())
	t.Cleanup(func() { _, _ = rr.pool.Exec(context.Background(), `DELETE FROM assets WHERE id = $1`, remote) })
	check("remote", remote, nil, assets.TerminalDraftAssetRemote)
}

func TestTerminalDraftReconcile_AFailureAfterRetiringKeepsNothing(t *testing.T) {
	rr := newReconcileRig(t)
	a, v, h := rr.terminalDraft(rr.user("td-rollback"), "ready")
	if err := assets.EnqueueVersionReconcile(rr.ctx, rr.pool, h); err != nil {
		t.Fatal(err)
	}
	rr.execJobs(`UPDATE jobs SET attempts = max_attempts WHERE type = 'asset.version_reconcile' AND payload->>'object_hash' = $1`, h)
	// The request's INSERT fails AFTER the exhausted row was retired in
	// the same transaction (a trigger scoped to these test bytes).
	fn := "td_rollback_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	rr.execJobs(`CREATE FUNCTION ` + fn + `() RETURNS trigger LANGUAGE plpgsql AS $f$
		BEGIN IF NEW.payload->>'object_hash' = '` + h + `' THEN RAISE EXCEPTION 'injected failure'; END IF; RETURN NEW; END $f$`)
	rr.execJobs(`CREATE TRIGGER ` + fn + ` BEFORE INSERT ON jobs FOR EACH ROW EXECUTE FUNCTION ` + fn + `()`)
	t.Cleanup(func() {
		c := context.Background()
		_, _ = rr.pool.Exec(c, `DROP TRIGGER IF EXISTS `+fn+` ON jobs`)
		_, _ = rr.pool.Exec(c, `DROP FUNCTION IF EXISTS `+fn+`()`)
	})
	before, state := rr.queueSnapshot(h), rr.draftState(a)
	if _, err := assets.TerminalDraftReconcileRequest(rr.ctx, rr.pool, a, &v, true); err == nil || !strings.Contains(err.Error(), "injected failure") {
		t.Fatalf("err %v, want the injected failure", err)
	}
	if after := rr.queueSnapshot(h); after != before {
		t.Fatalf("a failed request left a partial change:\n%s\n%s", before, after)
	}
	if rr.draftState(a) != state {
		t.Fatal("a failed request changed the draft")
	}
}
