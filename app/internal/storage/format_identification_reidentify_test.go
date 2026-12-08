// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

package storage

// #1594 `aa reidentify-formats`: the candidate walk and its requests,
// against a real migrated database. Each test uses its own random
// fingerprint, so its candidate set is independent of every other test's
// results; the shared test database may hold other tests' eligible
// objects, so exact counts are taken against the set present before the
// test's fixtures (that set is static while the test runs).

import (
	"bytes"
	"context"
	"slices"
	"testing"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/formatid"
)

func randomFingerprint(t *testing.T) string {
	t.Helper()
	return "formatid-v1:" + randomHex(t)
}

// allCandidates walks every candidate under fingerprint, batch at a time.
func (r *fiRig) allCandidates(t *testing.T, fingerprint string, batch int32) []string {
	t.Helper()
	var out []string
	after := ""
	for {
		page, err := formatIdentificationCandidates(context.Background(), r.pool, after, fingerprint, batch)
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, page...)
		if int32(len(page)) < batch {
			return out
		}
		after = page[len(page)-1]
	}
}

// recordUnder records a result for hash under fingerprint.
func (r *fiRig) recordUnder(t *testing.T, hash string, size int64, outcome, reason, fingerprint string) {
	t.Helper()
	in := result(hash, size, outcome, reason)
	in.Fingerprint = fingerprint
	if reason == formatid.ReasonTooLarge {
		in.Observed = nil
	}
	r.record(t, in)
}

type reidFixtures struct {
	eligible   []string          // sorted
	ineligible map[string]string // hash: why it is not a candidate
}

// reidFixtures builds, under fingerprint current and an earlier one:
// three candidates (one shared by two local assets, one with an earlier
// identified result, one with an earlier failed result) and one object
// for every reason not to be one.
func (r *fiRig) reidFixtures(t *testing.T, current string) reidFixtures {
	t.Helper()
	ctx := context.Background()
	earlier := randomFingerprint(t)
	f := reidFixtures{ineligible: map[string]string{}}

	shared, _ := r.original(t)
	r.asset(t, shared, false) // two local assets share this original
	r.asset(t, shared, false)
	priorIdentified, piSize := r.original(t)
	r.asset(t, priorIdentified, false)
	r.recordUnder(t, priorIdentified, piSize, formatid.Identified, formatid.ReasonUniqueByteMatch, earlier)
	priorFailed, pfSize := r.original(t)
	r.asset(t, priorFailed, false)
	r.recordUnder(t, priorFailed, pfSize, formatid.Failed, formatid.ReasonTooLarge, earlier)
	f.eligible = []string{shared, priorIdentified, priorFailed}
	slices.Sort(f.eligible)

	add := func(why string, hash string) { f.ineligible[hash] = why }
	h, size := r.original(t)
	r.asset(t, h, false)
	r.recordUnder(t, h, size, formatid.Identified, formatid.ReasonUniqueByteMatch, current)
	add("identified under the current fingerprint", h)
	h, size = r.original(t)
	r.asset(t, h, false)
	r.recordUnder(t, h, size, formatid.Failed, formatid.ReasonTooLarge, current)
	add("failed under the current fingerprint", h)
	h, _ = r.original(t)
	r.asset(t, h, true)
	add("remote asset only", h)
	h, _ = r.original(t)
	add("no asset", h)
	h, _ = r.original(t)
	r.asset(t, h, false)
	r.makeLegacy(t, h)
	add("unverified original", h)
	h, _ = r.original(t)
	r.asset(t, h, false)
	r.exec(t, `UPDATE storage_variants SET fixity_status = 'missing' WHERE object_hash = $1 AND variant_key = 'original'`, h)
	add("missing original", h)
	h, _ = r.original(t)
	r.asset(t, h, false)
	r.exec(t, `UPDATE storage_variants SET fixity_status = 'mismatch' WHERE object_hash = $1 AND variant_key = 'original'`, h)
	add("mismatched original", h)
	h, _ = r.original(t)
	r.asset(t, h, false)
	if _, err := r.svc.PutVariant(ctx, h, "preview", bytes.NewReader([]byte("derived preview of "+h)), "image/webp"); err != nil {
		t.Fatal(err)
	}
	r.exec(t, `DELETE FROM storage_variants WHERE object_hash = $1 AND variant_key = 'original'`, h)
	add("derived variant only", h)
	return f
}

func TestReidentify_CandidatesAreTheEligibleObjectsOnce(t *testing.T) {
	r := newFIRig(t)
	ctx := context.Background()
	current := randomFingerprint(t)
	before := r.allCandidates(t, current, 1000)
	f := r.reidFixtures(t, current)

	want := slices.Concat(before, f.eligible)
	slices.Sort(want)
	for _, batch := range []int32{1, 2, 3, 1000} {
		got := r.allCandidates(t, current, batch)
		if !slices.Equal(got, want) {
			t.Fatalf("batch %d: %d candidates, want %d (the %d present before plus %d fixtures), in order and once each",
				batch, len(got), len(want), len(before), len(f.eligible))
		}
	}
	q := New(r.pool)
	for _, h := range f.eligible {
		if ok, err := q.IsFormatIdentificationCandidate(ctx, IsFormatIdentificationCandidateParams{ObjectHash: h, Fingerprint: current}); err != nil || !ok {
			t.Fatalf("%s: recheck says %v %v, want a candidate", short(h), ok, err)
		}
	}
	for h, why := range f.ineligible {
		if slices.Contains(want, h) {
			t.Fatalf("%s (%s) listed", short(h), why)
		}
		if ok, err := q.IsFormatIdentificationCandidate(ctx, IsFormatIdentificationCandidateParams{ObjectHash: h, Fingerprint: current}); err != nil || ok {
			t.Fatalf("%s (%s): recheck says %v %v, want not a candidate", short(h), why, ok, err)
		}
	}

	// The dry-run walk counts exactly, whatever the page size, and stops
	// exactly at a limit.
	total := len(want)
	for _, c := range []struct {
		batch, limit, want int
		complete           bool
	}{
		{1, 0, total, true}, {2, 0, total, true}, {1000, 0, total, true},
		{1, 2, 2, false}, {2, 3, 3, false}, {1000, 1, 1, false},
		{1, total, total, false}, {3, total + 5, total, true},
	} {
		rep, err := reidentifyFormats(ctx, r.pool, ReidentifyOptions{Batch: c.batch, Limit: c.limit}, current)
		if err != nil || rep.Candidates != c.want || rep.Complete != c.complete || rep.Requested != 0 || rep.Apply {
			t.Fatalf("batch %d limit %d: %+v %v, want %d candidates complete=%v", c.batch, c.limit, rep, err, c.want, c.complete)
		}
	}
}

// The dry run is read-only: it writes no job, result, event or
// verification state (and the walk has no storage backend to read bytes
// with).
func TestReidentify_DryRunWritesNothing(t *testing.T) {
	r := newFIRig(t)
	ctx := context.Background()
	current := randomFingerprint(t)
	f := r.reidFixtures(t, current)
	snapshot := func() string {
		var s string
		if err := r.pool.QueryRow(ctx, `SELECT concat_ws('|',
			(SELECT string_agg(id::text || status || attempts, ',' ORDER BY id) FROM jobs),
			(SELECT count(*) FROM storage_format_identifications),
			(SELECT count(*) FROM asset_preservation_events),
			(SELECT string_agg(object_hash || variant_key || fixity_status || generation || coalesce(fixity_checked_at::text, ''), ',' ORDER BY object_hash, variant_key) FROM storage_variants))`).Scan(&s); err != nil {
			t.Fatal(err)
		}
		return s
	}
	was := snapshot()
	rep, err := reidentifyFormats(ctx, r.pool, ReidentifyOptions{Batch: 2}, current)
	if err != nil || rep.Candidates < len(f.eligible) || rep.Requested != 0 {
		t.Fatalf("%+v %v", rep, err)
	}
	if now := snapshot(); now != was {
		t.Fatal("the dry run changed the database")
	}
}

// Apply asks through 00107's enqueue: one job per candidate, coalesced
// on a second run; nothing for an ineligible object; a candidate that
// stopped being one before its request is counted and not asked.
func TestReidentify_ApplyRequestsThroughTheQueue(t *testing.T) {
	r := newFIRig(t)
	ctx := context.Background()
	current := randomFingerprint(t)
	f := r.reidFixtures(t, current)
	all := append(append([]string{}, f.eligible...), mapKeys(f.ineligible)...)
	for _, h := range all { // what the triggers asked for while the fixtures were built
		r.exec(t, `DELETE FROM jobs WHERE type = 'storage.format_identify' AND payload->>'object_hash' = $1`, h)
	}
	total := len(r.allCandidates(t, current, 1000))

	for run := 1; run <= 2; run++ {
		rep, err := reidentifyFormats(ctx, r.pool, ReidentifyOptions{Apply: true, Batch: 2}, current)
		if err != nil || rep.Candidates != total || rep.Requested != total || rep.NoLongerEligible != 0 || !rep.Complete {
			t.Fatalf("run %d: %+v %v, want %d requested", run, rep, err, total)
		}
		for _, h := range f.eligible {
			j := r.jobs(t, h)
			if len(j) != 1 || j[0].Status != "pending" || j[0].Key != "format-identify:"+h {
				t.Fatalf("run %d: %s jobs %+v, want one pending job", run, short(h), j)
			}
		}
		for h, why := range f.ineligible {
			if j := r.jobs(t, h); len(j) != 0 {
				t.Fatalf("run %d: %s (%s) asked: %+v", run, short(h), why, j)
			}
		}
	}

	// The recheck: an object that stopped being a candidate is not asked.
	gone := f.eligible[0]
	r.exec(t, `DELETE FROM jobs WHERE type = 'storage.format_identify' AND payload->>'object_hash' = $1`, gone)
	r.recordUnder(t, gone, 0, formatid.Failed, formatid.ReasonTooLarge, current)
	if asked, err := askForFormatIdentification(ctx, r.pool, gone, current); err != nil || asked {
		t.Fatalf("an object with a current result: asked=%v %v", asked, err)
	}
	for h := range f.ineligible {
		if asked, err := askForFormatIdentification(ctx, r.pool, h, current); err != nil || asked {
			t.Fatalf("%s (%s): asked=%v %v", short(h), f.ineligible[h], asked, err)
		}
	}
	if j := r.jobs(t, gone); len(j) != 0 {
		t.Fatalf("jobs %+v", j)
	}
}

// Histories under different fingerprints are independent: a result under
// one fingerprint removes the object from that fingerprint's candidates
// only, and leaves the earlier history alone.
func TestReidentify_FingerprintsAreIndependent(t *testing.T) {
	r := newFIRig(t)
	first, second := randomFingerprint(t), randomFingerprint(t)
	hash, size := r.original(t)
	r.asset(t, hash, false)
	in := func(fp string) bool { return slices.Contains(r.allCandidates(t, fp, 1000), hash) }
	if !in(first) || !in(second) {
		t.Fatal("a new eligible object is not a candidate under both fingerprints")
	}
	r.recordUnder(t, hash, size, formatid.Failed, formatid.ReasonTooLarge, first)
	if in(first) || !in(second) {
		t.Fatalf("after a failed result under the first: first=%v second=%v", in(first), in(second))
	}
	r.recordUnder(t, hash, size, formatid.Identified, formatid.ReasonUniqueByteMatch, second)
	if in(second) {
		t.Fatal("still a candidate under the second after its result")
	}
	if h := r.history(t, hash); len(h) != 2 {
		t.Fatalf("history %d rows, want both results kept", len(h))
	}
}

func TestReidentify_BoundsAreCheckedBeforeAnyRead(t *testing.T) {
	for _, o := range []ReidentifyOptions{
		{Batch: 0}, {Batch: -1}, {Batch: MaxReidentifyBatch + 1}, {Batch: 1, Limit: -1},
	} {
		if err := o.Validate(); err == nil {
			t.Fatalf("%+v accepted", o)
		}
		// A nil pool: any query would panic.
		if rep, err := reidentifyFormats(context.Background(), nil, o, randomFingerprint(t)); err == nil || rep.Candidates != 0 {
			t.Fatalf("%+v: %+v %v", o, rep, err)
		}
	}
	for _, o := range []ReidentifyOptions{{Batch: 1}, {Batch: MaxReidentifyBatch, Limit: 1}, {Batch: 200, Apply: true}} {
		if err := o.Validate(); err != nil {
			t.Fatalf("%+v refused: %v", o, err)
		}
	}
}

func mapKeys(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}
