// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

package storage

// #1594 worker: the database requests (migration 00107) and the
// 'storage.format_identify' handler, against a real migrated database.
// The identifier is a fake that really consumes the stream it is given
// (so the evidence is the bytes it read) and returns a fixed result,
// except TestFormatIdentifyJob_RealHelper, which runs the installed
// helper when AA_FORMATID_TEST_HELPER names it.

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"image"
	"image/color"
	"image/png"
	"io"
	"log/slog"
	"os"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/formatid"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/jobs"
)

// fakeIdentifier consumes up to readN bytes of the stream (-1: all of
// it), closes it, and returns result.
type fakeIdentifier struct {
	readN  int64
	result formatid.Result
	calls  atomic.Int32
	during func()
}

func (f *fakeIdentifier) Identify(_ context.Context, r io.ReadCloser) formatid.Result {
	defer r.Close()
	f.calls.Add(1)
	if f.readN < 0 {
		_, _ = io.Copy(io.Discard, r)
	} else {
		_, _ = io.CopyN(io.Discard, r, f.readN)
	}
	if f.during != nil {
		f.during()
	}
	return f.result
}

func identifiedResult() formatid.Result {
	return formatid.Result{Outcome: formatid.Identified, Reason: formatid.ReasonUniqueByteMatch, PUID: "fmt/11",
		FormatName: "Portable Network Graphics", FormatVersion: "1.0", MIME: "image/png", Basis: "byte match at [[0 16]]",
		Tool: formatid.Tool, ToolVersion: formatid.ToolVersion, Fingerprint: formatid.ExpectedFingerprint}
}

func failedResult(reason string) formatid.Result {
	return formatid.Result{Outcome: formatid.Failed, Reason: reason}
}

func (r *fiRig) handler(id FormatIdentifier, maxBytes int64) *FormatIdentifyHandler {
	return NewFormatIdentifyHandler(r.svc, id, maxBytes, nil)
}

func (r *fiRig) handle(t *testing.T, h *FormatIdentifyHandler, hash string) (FormatIdentifyResult, error) {
	t.Helper()
	payload, _ := json.Marshal(map[string]string{"object_hash": hash})
	out, err := h.Handle(context.Background(), &jobs.Claim{ID: uuid.New(), Type: jobs.TypeFormatIdentify, Payload: payload})
	var res FormatIdentifyResult
	if err == nil {
		if jerr := json.Unmarshal(out, &res); jerr != nil {
			t.Fatal(jerr)
		}
	}
	return res, err
}

type fiJob struct {
	ID       uuid.UUID
	Status   string
	Key      string
	Payload  string
	Attempts int32
	Priority int32
}

// jobs lists this object's format identification jobs, and removes them
// on cleanup.
func (r *fiRig) jobs(t *testing.T, hash string) []fiJob {
	t.Helper()
	rows, err := r.pool.Query(context.Background(), `SELECT id, status, idempotency_key, payload::text, max_attempts, priority FROM jobs
		WHERE type = 'storage.format_identify' AND payload->>'object_hash' = $1 ORDER BY enqueued_at, id`, hash)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []fiJob
	for rows.Next() {
		var j fiJob
		if err := rows.Scan(&j.ID, &j.Status, &j.Key, &j.Payload, &j.Attempts, &j.Priority); err != nil {
			t.Fatal(err)
		}
		out = append(out, j)
	}
	return out
}

func (r *fiRig) cleanJobs(t *testing.T, hash string) {
	t.Helper()
	t.Cleanup(func() {
		_, _ = r.pool.Exec(context.Background(), `DELETE FROM jobs WHERE type = 'storage.format_identify' AND payload->>'object_hash' = $1`, hash)
	})
}

// uploadAs uploads body as an original with the given declared type.
func (r *fiRig) uploadAs(t *testing.T, body []byte, declared string) string {
	t.Helper()
	res, err := r.svc.UploadOriginal(context.Background(), bytes.NewReader(body), declared, PinRef{SubjectType: "user", SubjectID: "1594"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		c := context.Background()
		_, _ = r.pool.Exec(c, `DELETE FROM storage_pins WHERE object_hash = $1`, res.Hash)
		_, _ = r.pool.Exec(c, `DELETE FROM storage_objects WHERE hash = $1`, res.Hash)
	})
	r.cleanJobs(t, res.Hash)
	return res.Hash
}

func uniqueBytes(t *testing.T, label string) []byte {
	t.Helper()
	tail := make([]byte, 16)
	if _, err := rand.Read(tail); err != nil {
		t.Fatal(err)
	}
	return append([]byte(label+": "), tail...)
}

// --- the database requests (migration 00107) ------------------------------

func TestFormatIdentifyJob_RequestedWhenALocalVersionHasAVerifiedOriginal(t *testing.T) {
	r := newFIRig(t)
	hash := r.uploadAs(t, uniqueBytes(t, "version boundary"), "image/png")
	if j := r.jobs(t, hash); len(j) != 0 {
		t.Fatalf("a verified original with no asset was queued: %+v", j)
	}
	r.asset(t, hash, false)
	j := r.jobs(t, hash)
	if len(j) != 1 || j[0].Status != "pending" || j[0].Key != "format-identify:"+hash || j[0].Attempts != 3 || j[0].Priority != jobs.PriorityLow {
		t.Fatalf("jobs %+v", j)
	}
	var payload map[string]any
	if err := json.Unmarshal([]byte(j[0].Payload), &payload); err != nil || len(payload) != 1 || payload["object_hash"] != hash {
		t.Fatalf("payload %s", j[0].Payload)
	}
	// A second local asset on the same bytes coalesces with the pending job.
	r.asset(t, hash, false)
	if j := r.jobs(t, hash); len(j) != 1 {
		t.Fatalf("%d jobs after a second asset", len(j))
	}
	// While that job runs, a new asset is not absorbed by it.
	r.exec(t, `UPDATE jobs SET status = 'running' WHERE id = $1`, j[0].ID)
	r.asset(t, hash, false)
	j = r.jobs(t, hash)
	if len(j) != 2 || j[1].Status != "pending" || j[1].Key != "format-identify:"+hash+":after:"+j[0].ID.String() {
		t.Fatalf("jobs after a third asset while running: %+v", j)
	}
}

func TestFormatIdentifyJob_RequestedWhenTheOriginalBecomesVerifiedLater(t *testing.T) {
	r := newFIRig(t)
	hash := r.uploadAs(t, uniqueBytes(t, "original boundary"), "image/png")
	// A legacy original: no recorded digest.
	r.exec(t, `UPDATE storage_variants SET content_sha256 = NULL, content_size_bytes = NULL, digest_source = NULL, fixity_status = 'unverifiable'
		WHERE object_hash = $1 AND variant_key = 'original'`, hash)
	r.asset(t, hash, false)
	if j := r.jobs(t, hash); len(j) != 0 {
		t.Fatalf("an unverified original was queued: %+v", j)
	}
	// The explicit recheck (the backfill path) verifies it.
	if out, err := r.svc.RecheckVariant(context.Background(), hash, VariantOriginal); err != nil || out != RecheckVerified {
		t.Fatalf("recheck %q %v", out, err)
	}
	if j := r.jobs(t, hash); len(j) != 1 || j[0].Status != "pending" {
		t.Fatalf("jobs after the recheck %+v", j)
	}
}

func TestFormatIdentifyJob_RolledBackWorkAsksNothing(t *testing.T) {
	r := newFIRig(t)
	ctx := context.Background()
	hash := r.uploadAs(t, uniqueBytes(t, "rollback"), "image/png")
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO assets (id, title, asset_type, file_hash) VALUES ($1, 'rolled back', (SELECT MIN(ref) FROM asset_types), $2)`,
		uuid.New(), hash); err != nil {
		t.Fatal(err)
	}
	if err := tx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if j := r.jobs(t, hash); len(j) != 0 {
		t.Fatalf("a rolled-back asset left jobs: %+v", j)
	}
}

func TestFormatIdentifyJob_NothingAskedForSweepsDerivedVariantsOrRemoteAssets(t *testing.T) {
	r := newFIRig(t)
	ctx := context.Background()
	hash := r.uploadAs(t, uniqueBytes(t, "sweep"), "image/png")
	r.asset(t, hash, false)
	r.exec(t, `DELETE FROM jobs WHERE type = 'storage.format_identify' AND payload->>'object_hash' = $1`, hash)
	// A fixity sweep re-verifying the same bytes asks nothing.
	if obs, err := r.svc.VerifyVariant(ctx, hash, VariantOriginal); err != nil || obs.Finding != "" {
		t.Fatalf("verify %+v %v", obs, err)
	}
	// A verified derived variant asks nothing.
	if _, err := r.svc.PutVariant(ctx, hash, "preview", bytes.NewReader([]byte("derived preview")), "image/webp"); err != nil {
		t.Fatal(err)
	}
	if j := r.jobs(t, hash); len(j) != 0 {
		t.Fatalf("a sweep or a derived variant asked: %+v", j)
	}
	// A remote asset on verified bytes asks nothing.
	remote := r.uploadAs(t, uniqueBytes(t, "remote only"), "image/png")
	r.asset(t, remote, true)
	if j := r.jobs(t, remote); len(j) != 0 {
		t.Fatalf("a remote asset asked: %+v", j)
	}
}

// Concurrent requests for one object coalesce into one job. (Creating
// assets on one object concurrently is not used here: the version
// machinery's storage_objects row lock deadlocks such inserts with or
// without 00107, a pre-existing behaviour reported in rev870.)
func TestFormatIdentifyJob_ConcurrentRequestsAskOnce(t *testing.T) {
	r := newFIRig(t)
	hash := r.uploadAs(t, uniqueBytes(t, "concurrent"), "image/png")
	r.asset(t, hash, false)
	r.exec(t, `DELETE FROM jobs WHERE type = 'storage.format_identify' AND payload->>'object_hash' = $1`, hash)
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := r.pool.Exec(context.Background(), `SELECT storage_format_identify_enqueue($1)`, hash); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if j := r.jobs(t, hash); len(j) != 1 {
		t.Fatalf("%d jobs for 8 concurrent requests", len(j))
	}
}

// --- the handler --------------------------------------------------------

// A mislabeled upload: the declared type is a claim and stays; the
// evidence is the bytes actually consumed.
func TestFormatIdentifyJob_RecordsTheObservedBytesAndLeavesTheDeclaredTypeAlone(t *testing.T) {
	r := newFIRig(t)
	ctx := context.Background()
	body := uniqueBytes(t, "mislabeled")
	hash := r.uploadAs(t, body, "image/jpeg")
	a := r.asset(t, hash, false)
	b := r.asset(t, hash, false)
	fake := &fakeIdentifier{readN: -1, result: identifiedResult()}
	res, err := r.handle(t, r.handler(fake, 1<<20), hash)
	if err != nil || res.Action != "recorded" || res.Outcome != formatid.Identified || res.PUID != "fmt/11" || res.Events != 2 {
		t.Fatalf("got %+v %v", res, err)
	}
	h := r.history(t, hash)
	if len(h) != 1 || h[0].ObservedSha256 == nil || *h[0].ObservedSha256 != hash || *h[0].ObservedSizeBytes != int64(len(body)) ||
		h[0].Fingerprint != formatid.ExpectedFingerprint || h[0].SignatureSha256 != formatid.ArtifactSHA256 || h[0].Tool != formatid.Tool {
		t.Fatalf("history %+v", h)
	}
	for _, x := range []uuid.UUID{a, b} {
		if ev := r.events(t, x); len(ev) != 1 {
			t.Fatalf("asset %s: %d events", x, len(ev))
		}
	}
	var declared string
	if err := r.pool.QueryRow(ctx, `SELECT content_type FROM storage_objects WHERE hash = $1`, hash).Scan(&declared); err != nil || declared != "image/jpeg" {
		t.Fatalf("declared %q %v", declared, err)
	}
}

func TestFormatIdentifyJob_UnknownAndAmbiguousAreRecordedWithoutEvents(t *testing.T) {
	for _, res := range []formatid.Result{
		{Outcome: formatid.Unknown, Reason: formatid.ReasonNoMatch},
		{Outcome: formatid.Ambiguous, Reason: formatid.ReasonMultipleMatches, Candidates: []formatid.Match{{PUID: "fmt/41"}, {PUID: "fmt/43"}}},
	} {
		r := newFIRig(t)
		hash := r.uploadAs(t, uniqueBytes(t, "unknown"), "application/octet-stream")
		a := r.asset(t, hash, false)
		got, err := r.handle(t, r.handler(&fakeIdentifier{readN: -1, result: res}, 1<<20), hash)
		if err != nil || got.Action != "recorded" || got.Outcome != res.Outcome || got.Events != 0 {
			t.Fatalf("%s: %+v %v", res.Outcome, got, err)
		}
		if h := r.history(t, hash); len(h) != 1 || h[0].Puid != nil || *h[0].ObservedSha256 != hash {
			t.Fatalf("history %+v", h)
		}
		if ev := r.events(t, a); len(ev) != 0 {
			t.Fatalf("%d events", len(ev))
		}
	}
}

// Stored bytes that are not the object: nothing is recorded.
func TestFormatIdentifyJob_MismatchedBytesRecordNothing(t *testing.T) {
	r := newFIRig(t)
	hash := r.uploadAs(t, uniqueBytes(t, "mismatch"), "image/png")
	r.asset(t, hash, false)
	if _, err := r.svc.Backend.Put(context.Background(), hash, VariantOriginal, bytes.NewReader([]byte("not the object's bytes at all"))); err != nil {
		t.Fatal(err)
	}
	_, err := r.handle(t, r.handler(&fakeIdentifier{readN: -1, result: identifiedResult()}, 1<<20), hash)
	if !errors.Is(err, errRetry) || jobs.IsTerminal(err) {
		t.Fatalf("got %v, want a retryable refusal", err)
	}
	if h := r.history(t, hash); len(h) != 0 {
		t.Fatalf("a mismatch was recorded: %+v", h)
	}
}

func TestFormatIdentifyJob_TerminalVersusRetryableFailures(t *testing.T) {
	cases := []struct {
		name     string
		fake     *fakeIdentifier
		maxBytes int64
		terminal bool
		evidence bool
	}{
		{"helper timeout after a complete read", &fakeIdentifier{readN: -1, result: failedResult(formatid.ReasonTimeout)}, 1 << 20, true, true},
		{"resource limit after a complete read", &fakeIdentifier{readN: -1, result: failedResult(formatid.ReasonResourceLimit)}, 1 << 20, true, true},
		{"over the byte cap, nothing read", &fakeIdentifier{readN: -1, result: identifiedResult()}, 4, true, false},
		{"timeout during the read", &fakeIdentifier{readN: 5, result: failedResult(formatid.ReasonTimeout)}, 1 << 20, false, false},
		{"identified after a partial read", &fakeIdentifier{readN: 5, result: identifiedResult()}, 1 << 20, false, false},
		{"helper missing", &fakeIdentifier{readN: -1, result: failedResult(formatid.ReasonHelperUnavailable)}, 1 << 20, false, false},
		{"helper protocol mismatch", &fakeIdentifier{readN: -1, result: failedResult(formatid.ReasonProtocolError)}, 1 << 20, false, false},
		{"helper crash", &fakeIdentifier{readN: -1, result: failedResult(formatid.ReasonToolError)}, 1 << 20, false, false},
		{"job canceled", &fakeIdentifier{readN: -1, result: failedResult(formatid.ReasonCanceled)}, 1 << 20, false, false},
		{"input error", &fakeIdentifier{readN: -1, result: failedResult(formatid.ReasonInputError)}, 1 << 20, false, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := newFIRig(t)
			body := uniqueBytes(t, "failure")
			hash := r.uploadAs(t, body, "image/png")
			a := r.asset(t, hash, false)
			res, err := r.handle(t, r.handler(c.fake, c.maxBytes), hash)
			h := r.history(t, hash)
			if !c.terminal {
				if !errors.Is(err, errRetry) || len(h) != 0 {
					t.Fatalf("got %+v %v with %d rows, want a retry and nothing recorded", res, err, len(h))
				}
				return
			}
			if err != nil || res.Action != "recorded" || res.Outcome != formatid.Failed || len(h) != 1 || h[0].Outcome != formatid.Failed {
				t.Fatalf("got %+v %v, history %+v", res, err, h)
			}
			if c.evidence != (h[0].ObservedSha256 != nil) || (c.evidence && (*h[0].ObservedSha256 != hash || *h[0].ObservedSizeBytes != int64(len(body)))) {
				t.Fatalf("evidence %v/%v, want present=%v", h[0].ObservedSha256, h[0].ObservedSizeBytes, c.evidence)
			}
			if c.maxBytes == 4 && c.fake.calls.Load() != 0 {
				t.Fatal("the identifier ran on an object over the cap")
			}
			if ev := r.events(t, a); len(ev) != 0 {
				t.Fatalf("%d events for a failure", len(ev))
			}
		})
	}
}

func TestFormatIdentifyJob_CanceledJobAndMissingBytesRecordNothing(t *testing.T) {
	r := newFIRig(t)
	hash := r.uploadAs(t, uniqueBytes(t, "canceled"), "image/png")
	r.asset(t, hash, false)
	ctx, cancel := context.WithCancel(context.Background())
	fake := &fakeIdentifier{readN: -1, result: identifiedResult(), during: cancel}
	payload, _ := json.Marshal(map[string]string{"object_hash": hash})
	if _, err := r.handler(fake, 1<<20).Handle(ctx, &jobs.Claim{Payload: payload}); !errors.Is(err, errRetry) {
		t.Fatalf("canceled job: %v", err)
	}
	if err := r.svc.Backend.Delete(context.Background(), hash, VariantOriginal); err != nil {
		t.Fatal(err)
	}
	if _, err := r.handle(t, r.handler(&fakeIdentifier{readN: -1, result: identifiedResult()}, 1<<20), hash); !errors.Is(err, errRetry) {
		t.Fatalf("missing bytes: %v", err)
	}
	if h := r.history(t, hash); len(h) != 0 {
		t.Fatalf("recorded %+v", h)
	}
}

// A restart or a replay reuses the stored result; a later local asset
// gets only its own event; the identifier never runs again.
func TestFormatIdentifyJob_ReplayReusesTheStoredResultAndAddsLaterAssetsEvents(t *testing.T) {
	r := newFIRig(t)
	hash := r.uploadAs(t, uniqueBytes(t, "replay"), "image/png")
	a := r.asset(t, hash, false)
	fake := &fakeIdentifier{readN: -1, result: identifiedResult()}
	h := r.handler(fake, 1<<20)
	if res, err := r.handle(t, h, hash); err != nil || res.Action != "recorded" || res.Events != 1 {
		t.Fatalf("first %+v %v", res, err)
	}
	if res, err := r.handle(t, h, hash); err != nil || res.Action != "reused" || res.Events != 0 {
		t.Fatalf("replay %+v %v", res, err)
	}
	c := r.asset(t, hash, false) // the database asks again for the new asset
	if j := r.jobs(t, hash); len(j) == 0 {
		t.Fatal("a new local asset did not ask")
	}
	if res, err := r.handle(t, h, hash); err != nil || res.Action != "reused" || res.Events != 1 {
		t.Fatalf("after a new asset %+v %v", res, err)
	}
	if fake.calls.Load() != 1 {
		t.Fatalf("the identifier ran %d times", fake.calls.Load())
	}
	for _, x := range []uuid.UUID{a, c} {
		if ev := r.events(t, x); len(ev) != 1 {
			t.Fatalf("asset %s: %d events", x, len(ev))
		}
	}
	if hist := r.history(t, hash); len(hist) != 1 {
		t.Fatalf("history %d rows", len(hist))
	}
}

func TestFormatIdentifyJob_ConcurrentRunsRecordOnce(t *testing.T) {
	r := newFIRig(t)
	hash := r.uploadAs(t, uniqueBytes(t, "concurrent runs"), "image/png")
	a := r.asset(t, hash, false)
	h := r.handler(&fakeIdentifier{readN: -1, result: identifiedResult()}, 1<<20)
	var wg sync.WaitGroup
	errs := make([]error, 4)
	for i := range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, errs[i] = r.handle(t, h, hash)
		}()
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	if hist := r.history(t, hash); len(hist) != 1 {
		t.Fatalf("%d rows", len(hist))
	}
	if ev := r.events(t, a); len(ev) != 1 {
		t.Fatalf("%d events", len(ev))
	}
}

func TestFormatIdentifyJob_IneligibleOrMalformedJobsRecordNothing(t *testing.T) {
	r := newFIRig(t)
	h := r.handler(&fakeIdentifier{readN: -1, result: identifiedResult()}, 1<<20)
	noAsset := r.uploadAs(t, uniqueBytes(t, "no asset"), "image/png")
	legacy := r.uploadAs(t, uniqueBytes(t, "legacy"), "image/png")
	r.asset(t, legacy, false)
	r.exec(t, `UPDATE storage_variants SET content_sha256 = NULL, content_size_bytes = NULL, digest_source = NULL, fixity_status = 'unverifiable'
		WHERE object_hash = $1 AND variant_key = 'original'`, legacy)
	remote := r.uploadAs(t, uniqueBytes(t, "remote"), "image/png")
	r.asset(t, remote, true)
	for name, hash := range map[string]string{"no asset": noAsset, "legacy": legacy, "remote only": remote, "no row": strings.Repeat("9", 64)} {
		res, err := r.handle(t, h, hash)
		if err != nil || res.Action != "skipped" {
			t.Fatalf("%s: %+v %v", name, res, err)
		}
		if hist := r.history(t, hash); len(hist) != 0 {
			t.Fatalf("%s: recorded", name)
		}
	}
	if _, err := h.Handle(context.Background(), &jobs.Claim{Payload: []byte(`{"object_hash":"../x"}`)}); !jobs.IsTerminal(err) {
		t.Fatalf("malformed payload: %v", err)
	}
}

// A moved original (another generation) between the read and the record
// is refused, and the job retries.
func TestFormatIdentifyJob_AMovedGenerationIsNotRecorded(t *testing.T) {
	r := newFIRig(t)
	hash := r.uploadAs(t, uniqueBytes(t, "generation"), "image/png")
	r.asset(t, hash, false)
	fake := &fakeIdentifier{readN: -1, result: identifiedResult(), during: func() {
		r.exec(t, `UPDATE storage_variants SET generation = generation + 1 WHERE object_hash = $1 AND variant_key = 'original'`, hash)
	}}
	if _, err := r.handle(t, r.handler(fake, 1<<20), hash); !errors.Is(err, errRetry) {
		t.Fatalf("got %v", err)
	}
	if h := r.history(t, hash); len(h) != 0 {
		t.Fatalf("recorded %+v", h)
	}
}

// The installed helper, when the gate provides it.
func TestFormatIdentifyJob_RealHelper(t *testing.T) {
	path := os.Getenv("AA_FORMATID_TEST_HELPER")
	if path == "" {
		t.Skip("AA_FORMATID_TEST_HELPER not set; the installed helper is exercised by the image gate")
	}
	r := newFIRig(t)
	runner := formatid.NewRunner(path)
	runner.TempDir = t.TempDir()
	runner.Timeout = time.Minute
	h := r.handler(runner, runner.MaxBytes)

	m := image.NewRGBA(image.Rect(0, 0, 4, 4))
	m.Set(1, 1, color.RGBA{200, 10, 10, 255})
	var pngBody bytes.Buffer
	if err := png.Encode(&pngBody, m); err != nil {
		t.Fatal(err)
	}
	pngHash := r.uploadAs(t, pngBody.Bytes(), "image/jpeg") // mislabeled
	a := r.asset(t, pngHash, false)
	res, err := r.handle(t, h, pngHash)
	if err != nil || res.Outcome != formatid.Identified || res.PUID != "fmt/11" || res.Events != 1 {
		t.Fatalf("png: %+v %v", res, err)
	}
	if ev := r.events(t, a); len(ev) != 1 {
		t.Fatalf("png events %d", len(ev))
	}
	unknown := make([]byte, 4096)
	if _, err := rand.Read(unknown); err != nil {
		t.Fatal(err)
	}
	copy(unknown, []byte{0x00, 0x13, 0x37, 0x42})
	unkHash := r.uploadAs(t, unknown, "image/png")
	r.asset(t, unkHash, false)
	res, err = r.handle(t, h, unkHash)
	if err != nil || res.Outcome != formatid.Unknown || res.PUID != "" || res.Events != 0 {
		t.Fatalf("unknown: %+v %v", res, err)
	}
	if hist := r.history(t, unkHash); len(hist) != 1 || *hist[0].ObservedSha256 != unkHash {
		t.Fatalf("unknown history %+v", hist)
	}
}

// --- rev871: requests made while a claim or a transition is in flight -----

// countingIdentifier counts the runs of the identifier it wraps.
type countingIdentifier struct {
	FormatIdentifier
	calls atomic.Int32
}

func (c *countingIdentifier) Identify(ctx context.Context, rc io.ReadCloser) formatid.Result {
	c.calls.Add(1)
	return c.FormatIdentifier.Identify(ctx, rc)
}

// makeLegacy turns hash's original into a legacy row: no digest,
// unverifiable. It returns the row's generation.
func (r *fiRig) makeLegacy(t *testing.T, hash string) int64 {
	t.Helper()
	var gen int64
	if err := r.pool.QueryRow(context.Background(), `UPDATE storage_variants SET content_sha256 = NULL, content_size_bytes = NULL,
		digest_source = NULL, fixity_status = 'unverifiable' WHERE object_hash = $1 AND variant_key = 'original' RETURNING generation`, hash).Scan(&gen); err != nil {
		t.Fatal(err)
	}
	return gen
}

// insertAsset creates a local asset on hash through db (a transaction
// the caller controls) and removes it on cleanup.
func (r *fiRig) insertAsset(t *testing.T, ctx context.Context, db DBTX, hash string) (uuid.UUID, error) {
	id := uuid.New()
	t.Cleanup(func() { _, _ = r.pool.Exec(context.Background(), `DELETE FROM assets WHERE id = $1`, id) })
	_, err := db.Exec(ctx, `INSERT INTO assets (id, title, asset_type, file_hash) VALUES ($1, 'format identification', (SELECT MIN(ref) FROM asset_types), $2)`, id, hash)
	return id, err
}

// recheckIn records a legacy original's digest through db, as
// RecheckVariant's RecordVariantRecheck does.
func recheckIn(ctx context.Context, db DBTX, hash string, size, gen int64) error {
	n, err := New(db).RecordVariantRecheck(ctx, RecordVariantRecheckParams{
		ContentSha256: &hash, ContentSizeBytes: &size, ObjectHash: hash, VariantKey: VariantOriginal, Generation: gen,
	})
	if err == nil && n != 1 {
		err = errors.New("the recheck touched no row")
	}
	return err
}

func txPID(t *testing.T, tx pgx.Tx) int32 {
	t.Helper()
	var pid int32
	if err := tx.QueryRow(context.Background(), `SELECT pg_backend_pid()`).Scan(&pid); err != nil {
		t.Fatal(err)
	}
	return pid
}

// waitForLockWait returns once backend pid is waiting for a lock (event,
// if not empty, names the kind), so an interleaving is reached for
// certain rather than by timing.
func (r *fiRig) waitForLockWait(t *testing.T, pid int32, event string) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for {
		var typ, ev *string
		if err := r.pool.QueryRow(context.Background(), `SELECT wait_event_type, wait_event FROM pg_stat_activity WHERE pid = $1`, pid).Scan(&typ, &ev); err != nil {
			t.Fatal(err)
		}
		if typ != nil && *typ == "Lock" && (event == "" || (ev != nil && *ev == event)) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("backend %d never waited for a %q lock (now %v/%v)", pid, event, typ, ev)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// waitBlockedOrRan returns once backend pid waits for a lock (ran
// false) or fn, running there, has returned (ran true, with its error):
// the second change of an interleaving has either been held back or has
// gone ahead, and the test can tell which.
func (r *fiRig) waitBlockedOrRan(t *testing.T, pid int32, fnRan <-chan error) (ran bool, err error) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for {
		select {
		case err := <-fnRan:
			return true, err
		default:
		}
		var typ *string
		if err := r.pool.QueryRow(context.Background(), `SELECT wait_event_type FROM pg_stat_activity WHERE pid = $1`, pid).Scan(&typ); err != nil {
			t.Fatal(err)
		}
		if typ != nil && *typ == "Lock" {
			return false, nil
		}
		if time.Now().After(deadline) {
			t.Fatalf("backend %d neither waited nor finished", pid)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// background runs fn in its own transaction on another connection and
// returns that backend's pid. The transaction commits (or rolls back on
// error) when release is called; done then receives fn's or the
// commit's error. A test that stops early rolls it back, so its locks
// never outlive the test.
func (r *fiRig) background(t *testing.T, fn func(ctx context.Context, tx pgx.Tx) error) (pid int32, ran, done <-chan error, release func()) {
	t.Helper()
	ctx := context.Background()
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	pid = txPID(t, tx)
	ranc, donec := make(chan error, 1), make(chan error, 1)
	proceed, abort := make(chan struct{}), make(chan struct{})
	var once sync.Once
	release = func() { once.Do(func() { close(proceed) }) }
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		err := fn(ctx, tx)
		ranc <- err
		select {
		case <-proceed:
		case <-abort:
			_ = tx.Rollback(ctx)
			donec <- errors.New("aborted")
			return
		}
		if err != nil {
			_ = tx.Rollback(ctx)
			donec <- err
			return
		}
		donec <- tx.Commit(ctx)
	}()
	t.Cleanup(func() {
		select {
		case <-proceed:
		default:
			close(abort)
		}
		// fn may still be blocked on a lock held by the test's own
		// transaction; that transaction is gone by now (deferred
		// rollbacks run before cleanups).
		<-finished
	})
	return pid, ranc, donec, release
}

// deliver runs the real job worker for format identification until this
// object has no pending or running job left.
func (r *fiRig) deliver(t *testing.T, h *FormatIdentifyHandler, hash string) {
	t.Helper()
	reg := jobs.NewRegistry()
	reg.Register(h)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	w := &jobs.Worker{Service: jobs.NewService(r.pool, logger, reg), Logger: logger, ID: "fi-test-worker",
		Types: []jobs.JobType{jobs.TypeFormatIdentify}, PollInterval: 10 * time.Millisecond}
	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan struct{})
	go func() { defer close(stopped); w.Run(ctx) }()
	defer func() { cancel(); <-stopped }()
	deadline := time.Now().Add(30 * time.Second)
	for {
		open := 0
		for _, j := range r.jobs(t, hash) {
			if j.Status == "pending" || j.Status == "running" {
				open++
			}
		}
		if open == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("jobs still open: %+v", r.jobs(t, hash))
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// A version and the original's verification committing concurrently:
// each trigger reads the other side, and neither change is visible to
// the other before commit. Whichever comes second waits for the first
// (the per-object lock) and then sees it, so exactly one job is asked
// for, in both orders, and it identifies the object.
func TestFormatIdentifyJob_ConcurrentVersionAndVerificationAskOnce(t *testing.T) {
	for _, versionFirst := range []bool{true, false} {
		name := "verification first"
		if versionFirst {
			name = "version first"
		}
		t.Run(name, func(t *testing.T) {
			r := newFIRig(t)
			ctx := context.Background()
			body := uniqueBytes(t, "concurrent transition")
			hash := r.uploadAs(t, body, "image/png")
			gen := r.makeLegacy(t, hash)
			var asset uuid.UUID
			version := func(ctx context.Context, tx pgx.Tx) error {
				var err error
				asset, err = r.insertAsset(t, ctx, tx, hash)
				return err
			}
			verify := func(ctx context.Context, tx pgx.Tx) error { return recheckIn(ctx, tx, hash, int64(len(body)), gen) }
			first, second := verify, version
			if versionFirst {
				first, second = version, verify
			}
			tx, err := r.pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = tx.Rollback(ctx) }()
			if err := first(ctx, tx); err != nil {
				t.Fatal(err)
			}
			pid, ran, done, release := r.background(t, second)
			release()
			wentAhead, err := r.waitBlockedOrRan(t, pid, ran)
			if err != nil {
				t.Fatal(err)
			}
			if !wentAhead {
				if j := r.jobs(t, hash); len(j) != 0 {
					t.Fatalf("asked before either side committed: %+v", j)
				}
			}
			if err := tx.Commit(ctx); err != nil {
				t.Fatal(err)
			}
			if err := <-done; err != nil {
				t.Fatal(err)
			}
			if j := r.jobs(t, hash); len(j) != 1 || j[0].Status != "pending" {
				t.Fatalf("jobs %+v, want one pending", j)
			}
			r.deliver(t, r.handler(&fakeIdentifier{readN: -1, result: identifiedResult()}, 1<<20), hash)
			if ev := r.events(t, asset); len(ev) != 1 {
				t.Fatalf("%d events", len(ev))
			}
		})
	}
}

// A claim never starts a job before a request that it would absorb has
// committed: the later asset gets its own verified event through job
// delivery, whether the request found the job pending (and holds it
// until commit) or a claim was taking the job at that moment (the
// request waits for the claim, then asks for a successor that the
// claimed run cannot absorb).
func TestFormatIdentifyJob_AClaimNeverStartsBeforeARequestCommits(t *testing.T) {
	// The object is identified already (its result is reused, which
	// reads no bytes and takes no object lock), and a second asset's
	// request is pending when a third asset's request is made.
	setup := func(t *testing.T) (r *fiRig, hash string, assets []uuid.UUID, fake *fakeIdentifier, h *FormatIdentifyHandler, pending fiJob) {
		r = newFIRig(t)
		hash = r.uploadAs(t, uniqueBytes(t, "claim versus request"), "image/png")
		fake = &fakeIdentifier{readN: -1, result: identifiedResult()}
		h = r.handler(fake, 1<<20)
		assets = append(assets, r.asset(t, hash, false))
		r.deliver(t, h, hash)
		assets = append(assets, r.asset(t, hash, false))
		var open []fiJob
		for _, j := range r.jobs(t, hash) {
			if j.Status == "pending" {
				open = append(open, j)
			}
		}
		if len(open) != 1 {
			t.Fatalf("jobs %+v", r.jobs(t, hash))
		}
		return r, hash, assets, fake, h, open[0]
	}
	// run delivers one claimed job as a worker does, on a goroutine so a
	// run that waited for the open request could not hang the test.
	run := func(t *testing.T, r *fiRig, h *FormatIdentifyHandler, c *jobs.Claim, worker string) {
		t.Helper()
		type outcome struct {
			out json.RawMessage
			err error
		}
		runc := make(chan outcome, 1)
		go func() {
			out, err := h.Handle(context.Background(), c)
			runc <- outcome{out, err}
		}()
		var o outcome
		select {
		case o = <-runc:
		case <-time.After(15 * time.Second):
			t.Fatal("the claimed run did not finish while the request was open")
		}
		jsvc := jobs.NewService(r.pool, nil, jobs.NewRegistry())
		if o.err != nil {
			_ = jsvc.Fail(context.Background(), c.ID, worker, o.err.Error(), jobs.IsTerminal(o.err))
			t.Fatalf("claimed run: %v", o.err)
		}
		if err := jsvc.Complete(context.Background(), c.ID, worker, o.out); err != nil {
			t.Fatal(err)
		}
	}
	check := func(t *testing.T, r *fiRig, hash string, fake *fakeIdentifier, assets ...uuid.UUID) {
		t.Helper()
		for _, a := range assets {
			if ev := r.events(t, a); len(ev) != 1 || ev[0].Puid == nil || *ev[0].Puid != "fmt/11" || ev[0].ObjectHash != hash {
				t.Fatalf("asset %s: events %+v, want one event for the identified object", a, ev)
			}
		}
		if hist := r.history(t, hash); len(hist) != 1 {
			t.Fatalf("history %d rows", len(hist))
		}
		if n := fake.calls.Load(); n != 1 {
			t.Fatalf("the identifier ran %d times", n)
		}
	}

	t.Run("the request holds the pending job", func(t *testing.T) {
		r, hash, assets, fake, h, _ := setup(t)
		ctx := context.Background()
		jsvc := jobs.NewService(r.pool, nil, jobs.NewRegistry())
		tx, err := r.pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback(ctx) }()
		later, err := r.insertAsset(t, ctx, tx, hash)
		if err != nil {
			t.Fatal(err)
		}
		// A worker polls while the request is uncommitted. Whatever it
		// gets, it runs to the end, as a worker would.
		c, err := jsvc.ClaimNext(ctx, "fi-test-early", []jobs.JobType{jobs.TypeFormatIdentify})
		if err != nil {
			t.Fatal(err)
		}
		if c != nil {
			t.Errorf("a claim started job %s before the request committed", c.ID)
			run(t, r, h, c, "fi-test-early")
		}
		if err := tx.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		r.deliver(t, h, hash)
		check(t, r, hash, fake, append(assets, later)...)
	})

	t.Run("a claim is in flight when the request is made", func(t *testing.T) {
		r, hash, assets, fake, h, pending := setup(t)
		ctx := context.Background()
		// The claim, in its own transaction: the real query, held open.
		claimTx, err := r.pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = claimTx.Rollback(ctx) }()
		row, err := jobs.New(claimTx).ClaimNextJob(ctx, jobs.ClaimNextJobParams{ClaimedBy: "fi-test-claim", LeaseSeconds: 300,
			ScopeTypes: []string{string(jobs.TypeFormatIdentify)}})
		if err != nil || uuid.UUID(row.ID.Bytes) != pending.ID {
			t.Fatalf("claim %v %v, want %s", row.ID, err, pending.ID)
		}
		// The request for a new asset meets the claim's row lock.
		var later uuid.UUID
		pid, ran, done, release := r.background(t, func(ctx context.Context, tx pgx.Tx) error {
			var err error
			later, err = r.insertAsset(t, ctx, tx, hash)
			return err
		})
		r.waitForLockWait(t, pid, "")
		if err := claimTx.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		if err := <-ran; err != nil {
			t.Fatal(err)
		}
		// The claimed job runs to the end while the request is still
		// uncommitted: it cannot see the new asset.
		run(t, r, h, &jobs.Claim{ID: pending.ID, Type: jobs.TypeFormatIdentify, Payload: row.Payload}, "fi-test-claim")
		if ev := r.events(t, assets[1]); len(ev) != 1 {
			t.Fatalf("the claimed run added %d events for its own asset", len(ev))
		}
		release()
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		var successor bool
		for _, j := range r.jobs(t, hash) {
			successor = successor || (j.Status == "pending" && j.Key == "format-identify:"+hash+":after:"+pending.ID.String())
		}
		if !successor {
			t.Fatalf("jobs %+v, want a successor of the claimed job", r.jobs(t, hash))
		}
		r.deliver(t, h, hash)
		check(t, r, hash, fake, append(assets, later)...)
	})
}

// A pending job no claim will start (its attempts used up, as the lease
// watchdog can leave one) does not absorb a request.
func TestFormatIdentifyJob_ARequestIsNotAbsorbedByAJobThatWillNotRun(t *testing.T) {
	r := newFIRig(t)
	hash := r.uploadAs(t, uniqueBytes(t, "exhausted"), "image/png")
	r.asset(t, hash, false)
	j := r.jobs(t, hash)
	r.exec(t, `UPDATE jobs SET attempts = max_attempts WHERE id = $1`, j[0].ID)
	later := r.asset(t, hash, false)
	j = r.jobs(t, hash)
	if len(j) != 2 || j[1].Status != "pending" || j[1].Key != "format-identify:"+hash+":after:"+j[0].ID.String() {
		t.Fatalf("jobs %+v", j)
	}
	r.exec(t, `DELETE FROM jobs WHERE id = $1`, j[0].ID)
	r.deliver(t, r.handler(&fakeIdentifier{readN: -1, result: identifiedResult()}, 1<<20), hash)
	if ev := r.events(t, later); len(ev) != 1 {
		t.Fatalf("%d events", len(ev))
	}
}

// Under REPEATABLE READ a trigger's snapshot predates the per-object
// lock, so it asks whenever its own side changed and the job decides:
// here neither object is eligible when the job runs, and nothing is
// recorded.
func TestFormatIdentifyJob_RepeatableReadAsksAndTheJobDecides(t *testing.T) {
	r := newFIRig(t)
	ctx := context.Background()
	h := r.handler(&fakeIdentifier{readN: -1, result: identifiedResult()}, 1<<20)
	unverified := r.uploadAs(t, uniqueBytes(t, "repeatable read version"), "image/png")
	r.makeLegacy(t, unverified)
	noAssetBody := uniqueBytes(t, "repeatable read recheck")
	noAsset := r.uploadAs(t, noAssetBody, "image/png")
	gen := r.makeLegacy(t, noAsset)
	for name, fn := range map[string]func(tx pgx.Tx) error{
		"a version on an unverified original": func(tx pgx.Tx) error { _, err := r.insertAsset(t, ctx, tx, unverified); return err },
		"a verification with no local asset":  func(tx pgx.Tx) error { return recheckIn(ctx, tx, noAsset, int64(len(noAssetBody)), gen) },
	} {
		tx, err := r.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead})
		if err != nil {
			t.Fatal(err)
		}
		if err := fn(tx); err != nil {
			_ = tx.Rollback(ctx)
			t.Fatalf("%s: %v", name, err)
		}
		if err := tx.Commit(ctx); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
	}
	for _, hash := range []string{unverified, noAsset} {
		if j := r.jobs(t, hash); len(j) != 1 {
			t.Fatalf("%s: jobs %+v", short(hash), j)
		}
		res, err := r.handle(t, h, hash)
		if err != nil || res.Action != "skipped" {
			t.Fatalf("%s: %+v %v", short(hash), res, err)
		}
		if hist := r.history(t, hash); len(hist) != 0 {
			t.Fatalf("%s: recorded", short(hash))
		}
	}
}

// The canonical stream disproves the catalog: with a verified size
// within the cap, the real runner reads cap+1 bytes of an overlong
// stream and says too_large before EOF. That is not the object's result:
// nothing is recorded and the job retries. A too_large from the
// identifier is likewise refused while the verified size is within the
// cap. A verified size over the cap is still recorded as too_large,
// without a read and without an observation.
func TestFormatIdentifyJob_AStreamLongerThanTheVerifiedSizeIsNotTooLarge(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("the bounded runner runs on Linux only")
	}
	r := newFIRig(t)
	ctx := context.Background()
	body := uniqueBytes(t, "overlong")
	hash := r.uploadAs(t, body, "image/png")
	a := r.asset(t, hash, false)
	runner := formatid.NewRunner(t.TempDir() + "/no-helper") // the cap stops it before any helper
	runner.TempDir = t.TempDir()
	runner.MaxBytes = int64(len(body)) + 3
	overlong := append(append([]byte{}, body...), bytes.Repeat([]byte("x"), 64)...)
	if res := runner.Identify(ctx, io.NopCloser(bytes.NewReader(overlong))); res.Outcome != formatid.Failed || res.Reason != formatid.ReasonTooLarge {
		t.Fatalf("the runner on the overlong stream: %+v", res)
	}
	if _, err := r.svc.Backend.Put(ctx, hash, VariantOriginal, bytes.NewReader(overlong)); err != nil {
		t.Fatal(err)
	}
	id := &countingIdentifier{FormatIdentifier: runner}
	if _, err := r.handle(t, r.handler(id, runner.MaxBytes), hash); !errors.Is(err, errRetry) || jobs.IsTerminal(err) {
		t.Fatalf("overlong stream: %v, want a retry", err)
	}
	if id.calls.Load() != 1 {
		t.Fatalf("the runner ran %d times", id.calls.Load())
	}
	// The stored bytes are the object again; an identifier that says
	// too_large about bytes within the cap is still not believed.
	if _, err := r.svc.Backend.Put(ctx, hash, VariantOriginal, bytes.NewReader(body)); err != nil {
		t.Fatal(err)
	}
	for _, readN := range []int64{-1, 5} {
		if _, err := r.handle(t, r.handler(&fakeIdentifier{readN: readN, result: failedResult(formatid.ReasonTooLarge)}, runner.MaxBytes), hash); !errors.Is(err, errRetry) {
			t.Fatalf("too_large after reading %d: %v, want a retry", readN, err)
		}
	}
	if hist := r.history(t, hash); len(hist) != 0 {
		t.Fatalf("recorded %+v", hist)
	}
	if ev := r.events(t, a); len(ev) != 0 {
		t.Fatalf("%d events", len(ev))
	}

	big := r.uploadAs(t, append(uniqueBytes(t, "over the cap"), bytes.Repeat([]byte("y"), 64)...), "image/png")
	b := r.asset(t, big, false)
	id = &countingIdentifier{FormatIdentifier: runner}
	res, err := r.handle(t, r.handler(id, runner.MaxBytes), big)
	if err != nil || res.Action != "recorded" || res.Outcome != formatid.Failed || res.Reason != formatid.ReasonTooLarge {
		t.Fatalf("over the cap: %+v %v", res, err)
	}
	if id.calls.Load() != 0 {
		t.Fatal("the runner read an object over the cap")
	}
	hist := r.history(t, big)
	if len(hist) != 1 || hist[0].ObservedSha256 != nil || hist[0].ObservedSizeBytes != nil {
		t.Fatalf("over the cap history %+v", hist)
	}
	if ev := r.events(t, b); len(ev) != 0 {
		t.Fatalf("%d events for too_large", len(ev))
	}
}
