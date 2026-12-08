// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

package storage

// #1594 operator view: an asset's format identification results and the
// opt-in format-identification events in its preservation history,
// against a real migrated database.

import (
	"context"
	"encoding/base64"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/formatid"
)

// addVersion appends version number n (origin, predecessor) with hash as
// its original, declaring mediaType, and returns its id.
func (r *fiRig) addVersion(t *testing.T, asset uuid.UUID, n int64, origin, hash, mediaType string) uuid.UUID {
	t.Helper()
	ctx := context.Background()
	var pred uuid.UUID
	if err := r.pool.QueryRow(ctx, `SELECT id FROM asset_versions WHERE asset_id = $1 AND number = $2`, asset, n-1).Scan(&pred); err != nil {
		t.Fatal(err)
	}
	var id uuid.UUID
	if err := r.pool.QueryRow(ctx, `INSERT INTO asset_versions (asset_id, number, predecessor_id, origin, original_hash, original_size_bytes, original_media_type)
		SELECT $1, $2, $3, $4, so.hash, so.size_bytes, $6 FROM storage_objects so WHERE so.hash = $5 RETURNING id`,
		asset, n, pred, origin, hash, mediaType).Scan(&id); err != nil {
		t.Fatalf("version %d: %v", n, err)
	}
	return id
}

func (r *fiRig) recordAt(t *testing.T, in FormatIdentification, at time.Time) FormatIdentificationRecord {
	t.Helper()
	in.ObservedAt = at
	return r.record(t, in)
}

func failedWithout(hash, reason, fingerprint string) FormatIdentification {
	in := result(hash, 0, formatid.Failed, reason)
	in.Observed, in.Fingerprint = nil, fingerprint
	return in
}

func TestFormatIdentificationHistory_ScopedToTheAssetsLocalOriginals(t *testing.T) {
	r := newFIRig(t)
	ctx := context.Background()
	admin := NewAdminHandler(r.pool)
	base := time.Date(2026, 11, 20, 9, 0, 0, 0, time.UTC)

	// Asset a: v1 has original A (declared image/png at upload); v2
	// replaces it with C declared image/jpeg; v3 is a rendition keeping
	// C; v4 replaces it with D declared application/octet-stream.
	hashA, sizeA := r.original(t)
	a := r.asset(t, hashA, false)
	hashC, sizeC := r.original(t)
	hashD, sizeD := r.original(t)
	r.addVersion(t, a, 2, "replacement", hashC, "image/jpeg")
	r.addVersion(t, a, 3, "rendition", hashC, "image/jpeg")
	r.addVersion(t, a, 4, "replacement", hashD, "application/octet-stream")

	idA := r.recordAt(t, result(hashA, sizeA, formatid.Identified, formatid.ReasonUniqueByteMatch), base.Add(5*time.Minute)).ID
	r.recordAt(t, failedWithout(hashA, formatid.ReasonTooLarge, fiFingerprint2), base.Add(1*time.Minute))
	r.recordAt(t, result(hashC, sizeC, formatid.Ambiguous, formatid.ReasonMultipleMatches), base.Add(4*time.Minute))
	failedC := result(hashC, sizeC, formatid.Failed, formatid.ReasonDetectorError)
	failedC.Fingerprint = fiFingerprint2
	r.recordAt(t, failedC, base.Add(2*time.Minute))
	r.recordAt(t, result(hashD, sizeD, formatid.Unknown, formatid.ReasonNoMatch), base.Add(3*time.Minute))

	// Another asset's object, and bytes shared with a remote asset.
	hashB, sizeB := r.original(t)
	r.asset(t, hashB, false)
	r.recordAt(t, result(hashB, sizeB, formatid.Identified, formatid.ReasonUniqueByteMatch), base.Add(6*time.Minute))
	hashE, sizeE := r.original(t)
	e := r.asset(t, hashE, false)
	remote := r.asset(t, hashE, true)
	r.recordAt(t, result(hashE, sizeE, formatid.Identified, formatid.ReasonUniqueByteMatch), base.Add(7*time.Minute))

	page, err := admin.ListFormatIdentifications(ctx, a, "", 50)
	if err != nil || !page.AssetIsLocal || page.Total != 5 || len(page.Items) != 5 || page.NextCursor != "" || page.CurrentFingerprint != formatid.ExpectedFingerprint {
		t.Fatalf("asset a: %+v %v", page, err)
	}
	type want struct {
		hash, outcome, reason string
		current, observed     bool
		versions              []int64
		declared              string
		count                 int64
	}
	wants := []want{
		{hashA, formatid.Identified, formatid.ReasonUniqueByteMatch, true, true, []int64{1}, "image/png", 1},
		{hashC, formatid.Ambiguous, formatid.ReasonMultipleMatches, true, true, []int64{3, 2}, "image/jpeg", 2},
		{hashD, formatid.Unknown, formatid.ReasonNoMatch, true, true, []int64{4}, "application/octet-stream", 1},
		{hashC, formatid.Failed, formatid.ReasonDetectorError, false, true, []int64{3, 2}, "image/jpeg", 2},
		{hashA, formatid.Failed, formatid.ReasonTooLarge, false, false, []int64{1}, "image/png", 1},
	}
	for i, w := range wants {
		got := page.Items[i]
		var numbers []int64
		for _, v := range got.Versions {
			numbers = append(numbers, v.Number)
			if v.DeclaredMediaType != w.declared {
				t.Fatalf("item %d version %d declared %q, want %q", i, v.Number, v.DeclaredMediaType, w.declared)
			}
		}
		if got.ObjectHash != w.hash || got.Outcome != w.outcome || got.Reason != w.reason || got.IsCurrentFingerprint != w.current ||
			(got.ObservedSHA256 != nil) != w.observed || (got.ObservedSize != nil) != w.observed || !slices.Equal(numbers, w.versions) || got.VersionCount != w.count {
			t.Fatalf("item %d: %+v, want %+v", i, got, w)
		}
		identified := w.outcome == formatid.Identified
		if (got.PUID != nil) != identified || (got.FormatName != nil) != identified || (!identified && (got.MIME != nil || got.FormatVersion != nil)) {
			t.Fatalf("item %d (%s): format fields %v %v %v %v", i, w.outcome, got.PUID, got.FormatName, got.FormatVersion, got.MIME)
		}
		if got.Tool != formatid.Tool || got.ToolVersion != formatid.ToolVersion || got.SignatureSHA256 != formatid.ArtifactSHA256 {
			t.Fatalf("item %d identity %+v", i, got)
		}
	}
	if page.Items[0].ID != idA || *page.Items[0].PUID != "fmt/11" || *page.Items[0].MIME != "image/png" {
		t.Fatalf("identified item %+v", page.Items[0])
	}

	// Stable keyset paging: every result once, in the same order.
	var seen []uuid.UUID
	cursor := ""
	for pages := 0; ; pages++ {
		p, err := admin.ListFormatIdentifications(ctx, a, cursor, 2)
		if err != nil || p.Total != 5 {
			t.Fatalf("page %d: %+v %v", pages, p, err)
		}
		for _, it := range p.Items {
			seen = append(seen, it.ID)
		}
		if p.NextCursor == "" {
			break
		}
		if pages > 5 {
			t.Fatal("paging does not end")
		}
		// The cursor belongs to this asset and this listing.
		if _, err := admin.ListFormatIdentifications(ctx, e, p.NextCursor, 2); !errors.Is(err, ErrHistoryCursor) {
			t.Fatalf("another asset's cursor: %v", err)
		}
		if _, err := admin.ListPreservationEventsWith(ctx, a, p.NextCursor, 2, PreservationHistoryOptions{IncludeFormatIdentification: true}); !errors.Is(err, ErrHistoryCursor) {
			t.Fatalf("a results cursor on the event history: %v", err)
		}
		cursor = p.NextCursor
	}
	var all []uuid.UUID
	for _, it := range page.Items {
		all = append(all, it.ID)
	}
	if !slices.Equal(seen, all) {
		t.Fatalf("paged %v, want %v", seen, all)
	}
	for _, bad := range []string{"bm90LWEtY3Vyc29y", "!!", base64.RawURLEncoding.EncodeToString([]byte("h1:" + a.String() + ":1:" + uuid.NewString()))} {
		if _, err := admin.ListFormatIdentifications(ctx, a, bad, 2); !errors.Is(err, ErrHistoryCursor) {
			t.Fatalf("cursor %q: %v", bad, err)
		}
	}

	// The remote asset shares E's bytes, but it is not this instance's
	// original: nothing is listed for it, and the page says so. The local
	// asset on the same bytes lists the result.
	rp, err := admin.ListFormatIdentifications(ctx, remote, "", 50)
	if err != nil || rp.AssetIsLocal || rp.Total != 0 || len(rp.Items) != 0 {
		t.Fatalf("remote asset: %+v %v", rp, err)
	}
	if lp, err := admin.ListFormatIdentifications(ctx, e, "", 50); err != nil || lp.Total != 1 || lp.Items[0].ObjectHash != hashE {
		t.Fatalf("local asset on the shared bytes: %+v %v", lp, err)
	}
	if _, err := admin.ListFormatIdentifications(ctx, uuid.New(), "", 50); !errors.Is(err, ErrHistoryAssetNotFound) {
		t.Fatalf("missing asset: %v", err)
	}
}

// Format-identification events are listed only when asked for; the
// default history is the fixity checks, unchanged; cursors of the two
// modes do not cross; ambiguous, unknown and failed results have no
// event.
func TestPreservationHistory_FormatIdentificationEventsAreOptIn(t *testing.T) {
	r := newFIRig(t)
	ctx := context.Background()
	admin := NewAdminHandler(r.pool)
	hash, size := r.original(t)
	asset := r.asset(t, hash, false)
	other, otherSize := r.original(t)
	otherAsset := r.asset(t, other, false)

	run := uuid.New()
	r.exec(t, `INSERT INTO storage_sweep_runs (id, kind, status) VALUES ($1, 'checksum_verify', 'completed')`, run)
	t.Cleanup(func() { _, _ = r.pool.Exec(context.Background(), `DELETE FROM storage_sweep_runs WHERE id = $1`, run) })
	base := time.Date(2026, 11, 21, 8, 0, 0, 0, time.UTC)
	alg := "sha256"
	for i := range 2 {
		if _, err := r.q.InsertFixityEvent(ctx, InsertFixityEventParams{
			AssetID: pgtype.UUID{Bytes: asset, Valid: true}, OccurredAt: pgtype.Timestamptz{Time: base.Add(time.Duration(i) * time.Hour), Valid: true},
			Outcome: "success", OutcomeReason: ReasonDigestMatch, Algorithm: &alg, ObjectHash: hash, VariantKey: []string{VariantOriginal, "preview"}[i],
			ObservedGeneration: 1, ObservedSha256: &hash, ObservedSizeBytes: &size, RecordedSha256: &hash, FixityStatus: FixityVerified,
			SweepRunID: pgtype.UUID{Bytes: run, Valid: true}, AgentName: FixityAgentName,
		}); err != nil {
			t.Fatal(err)
		}
	}
	rec := r.recordAt(t, result(hash, size, formatid.Identified, formatid.ReasonUniqueByteMatch), base.Add(30*time.Minute))
	r.recordAt(t, result(other, otherSize, formatid.Unknown, formatid.ReasonNoMatch), base)
	failed := failedWithout(hash, formatid.ReasonTimeout, fiFingerprint2)
	r.recordAt(t, failed, base.Add(10*time.Minute))

	def, err := admin.ListPreservationEvents(ctx, asset, "", 50)
	if err != nil || def.Total != 2 || len(def.Items) != 2 {
		t.Fatalf("default history: %+v %v", def, err)
	}
	for _, e := range def.Items {
		if e.EventType != "fixity-check" || e.FormatIdentification != nil {
			t.Fatalf("default history lists %+v", e)
		}
	}
	all, err := admin.ListPreservationEventsWith(ctx, asset, "", 50, PreservationHistoryOptions{IncludeFormatIdentification: true})
	if err != nil || all.Total != 3 || len(all.Items) != 3 {
		t.Fatalf("with format identification: %+v %v", all, err)
	}
	var types []string
	for _, e := range all.Items {
		types = append(types, e.EventType)
	}
	if !slices.Equal(types, []string{"fixity-check", "format-identification", "fixity-check"}) {
		t.Fatalf("order %v", types)
	}
	fe := all.Items[1]
	if fe.FormatIdentification == nil || fe.FormatIdentification.ID != rec.ID || fe.FormatIdentification.PUID != "fmt/11" ||
		fe.FormatIdentification.FormatName != "Portable Network Graphics" || fe.Outcome != "success" || fe.OutcomeReason != formatid.ReasonUniqueByteMatch ||
		fe.RecordedSHA256 != nil || fe.SweepRunID != nil || fe.SweepRunPresent || fe.ObservedSHA256 == nil || *fe.ObservedSHA256 != hash ||
		fe.AgentName != formatid.Tool || fe.AgentVersion == nil || *fe.AgentVersion != formatid.ToolVersion {
		t.Fatalf("format-identification event %+v", fe)
	}
	for _, i := range []int{0, 2} {
		if all.Items[i].FormatIdentification != nil {
			t.Fatalf("a fixity check carries a format: %+v", all.Items[i])
		}
	}
	if oe, err := admin.ListPreservationEventsWith(ctx, otherAsset, "", 50, PreservationHistoryOptions{IncludeFormatIdentification: true}); err != nil || oe.Total != 0 {
		t.Fatalf("an unknown result made events: %+v %v", oe, err)
	}

	// Cursors do not cross modes.
	d1, err := admin.ListPreservationEvents(ctx, asset, "", 1)
	if err != nil || d1.NextCursor == "" {
		t.Fatal(err)
	}
	w1, err := admin.ListPreservationEventsWith(ctx, asset, "", 1, PreservationHistoryOptions{IncludeFormatIdentification: true})
	if err != nil || w1.NextCursor == "" {
		t.Fatal(err)
	}
	if _, err := admin.ListPreservationEventsWith(ctx, asset, d1.NextCursor, 1, PreservationHistoryOptions{IncludeFormatIdentification: true}); !errors.Is(err, ErrHistoryCursor) {
		t.Fatalf("default cursor in the opt-in mode: %v", err)
	}
	if _, err := admin.ListPreservationEvents(ctx, asset, w1.NextCursor, 1); !errors.Is(err, ErrHistoryCursor) {
		t.Fatalf("opt-in cursor in the default mode: %v", err)
	}
	if _, err := admin.ListFormatIdentifications(ctx, asset, w1.NextCursor, 1); !errors.Is(err, ErrHistoryCursor) {
		t.Fatalf("history cursor on the results: %v", err)
	}
	// Opt-in paging is stable and complete.
	var ids []uuid.UUID
	for c := ""; ; {
		p, err := admin.ListPreservationEventsWith(ctx, asset, c, 1, PreservationHistoryOptions{IncludeFormatIdentification: true})
		if err != nil || p.Total != 3 {
			t.Fatalf("%+v %v", p, err)
		}
		for _, e := range p.Items {
			ids = append(ids, e.ID)
		}
		if p.NextCursor == "" {
			break
		}
		c = p.NextCursor
	}
	if len(ids) != 3 || ids[1] != fe.ID {
		t.Fatalf("paged %v", ids)
	}
}
