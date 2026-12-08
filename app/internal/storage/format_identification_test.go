// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

package storage

// #1594: format identification history and its preservation events,
// against a real migrated database. Results are fixed values (no
// identifier runs here); the originals are uploaded through the real
// upload path, so their rows record their address as their digest.

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/formatid"
)

type fiRig struct {
	pool *pgxpool.Pool
	svc  *Service
	q    *Queries
}

func newFIRig(t *testing.T) *fiRig {
	t.Helper()
	pool := sweepTestPool(t)
	svc := NewService(newMemBackend(), pool)
	svc.TempDir = t.TempDir()
	// Assets on verified originals ask for identification jobs
	// (migration 00107); a rig leaves none behind.
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM jobs WHERE type = 'storage.format_identify'`)
	})
	return &fiRig{pool: pool, svc: svc, q: New(pool)}
}

func (r *fiRig) exec(t *testing.T, q string, args ...any) {
	t.Helper()
	if _, err := r.pool.Exec(context.Background(), q, args...); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
}

// original uploads unique bytes as an original and returns its hash.
func (r *fiRig) original(t *testing.T) (string, int64) {
	t.Helper()
	tail := make([]byte, 16)
	if _, err := rand.Read(tail); err != nil {
		t.Fatal(err)
	}
	body := append([]byte("format identification fixture: "), tail...)
	res, err := r.svc.UploadOriginal(context.Background(), bytes.NewReader(body), "image/png",
		PinRef{SubjectType: "user", SubjectID: "1594"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		c := context.Background()
		_, _ = r.pool.Exec(c, `DELETE FROM storage_pins WHERE object_hash = $1`, res.Hash)
		_, _ = r.pool.Exec(c, `DELETE FROM storage_objects WHERE hash = $1`, res.Hash)
	})
	return res.Hash, int64(len(body))
}

// asset creates an asset (local unless remote) whose file is hash.
// Registered after the object, so it is removed first.
func (r *fiRig) asset(t *testing.T, hash string, remote bool) uuid.UUID {
	t.Helper()
	id := uuid.New()
	var origin any
	if remote {
		origin = uuid.New()
	}
	r.exec(t, `INSERT INTO assets (id, title, asset_type, file_hash, origin_server_id) VALUES ($1, 'format identification', (SELECT MIN(ref) FROM asset_types), $2, $3)`,
		id, hash, origin)
	t.Cleanup(func() { _, _ = r.pool.Exec(context.Background(), `DELETE FROM assets WHERE id = $1`, id) })
	return id
}

const (
	fiFingerprint  = formatid.ExpectedFingerprint
	fiFingerprint2 = "formatid-v1:1111111111111111111111111111111111111111111111111111111111111111"
)

func result(hash string, size int64, outcome, reason string) FormatIdentification {
	in := FormatIdentification{
		ObjectHash: hash, Observed: &ObservedBytes{SHA256: hash, Size: size},
		Tool: formatid.Tool, ToolVersion: formatid.ToolVersion, Fingerprint: fiFingerprint, SignatureSHA256: formatid.ArtifactSHA256,
		Outcome: outcome, Reason: reason, ObservedAt: time.Now().UTC().Truncate(time.Microsecond),
	}
	switch {
	case outcome == formatid.Identified:
		in.PUID, in.FormatName, in.FormatVersion, in.MIME, in.Basis = "fmt/11", "Portable Network Graphics", "1.0", "image/png", "byte match at [[0 16] [71 12]]"
	case outcome == formatid.Ambiguous:
		in.Candidates = []string{"fmt/41", "fmt/43"}
	case reason == formatid.ReasonWeakMatch:
		in.Candidates = []string{"fmt/11"}
	}
	return in
}

func (r *fiRig) history(t *testing.T, hash string) []StorageFormatIdentification {
	t.Helper()
	h, err := r.svc.FormatIdentificationHistory(context.Background(), hash)
	if err != nil {
		t.Fatal(err)
	}
	return h
}

func (r *fiRig) events(t *testing.T, asset uuid.UUID) []ListFormatIdentificationEventsRow {
	t.Helper()
	ev, err := r.q.ListFormatIdentificationEvents(context.Background(), pgtype.UUID{Bytes: asset, Valid: true})
	if err != nil {
		t.Fatal(err)
	}
	return ev
}

func (r *fiRig) record(t *testing.T, in FormatIdentification) FormatIdentificationRecord {
	t.Helper()
	rec, err := r.svc.RecordFormatIdentification(context.Background(), in)
	if err != nil {
		t.Fatalf("record %s/%s: %v", in.Outcome, in.Reason, err)
	}
	return rec
}

func TestFormatIdentification_VerifiedResultIsRecordedWithOneEventPerLocalAsset(t *testing.T) {
	r := newFIRig(t)
	ctx := context.Background()
	hash, size := r.original(t)
	a := r.asset(t, hash, false)
	b := r.asset(t, hash, false) // deduplicated bytes: a second local asset
	// A second version of asset a with the same original: still one event for a.
	var v1 pgtype.UUID
	if err := r.pool.QueryRow(ctx, `SELECT current_version_id FROM assets WHERE id = $1`, a).Scan(&v1); err != nil {
		t.Fatal(err)
	}
	r.exec(t, `SELECT asset_version_create($1, $2, 2, $3, 'replacement', $4, NULL, NULL, 'unknown', NULL)`, a, uuid.New(), v1, hash)
	remote := r.asset(t, hash, true) // a remote asset gets no event

	in := result(hash, size, formatid.Identified, formatid.ReasonUniqueByteMatch)
	rec := r.record(t, in)
	if !rec.Recorded || rec.Outcome != formatid.Identified || rec.PUID != "fmt/11" || rec.Events != 2 {
		t.Fatalf("got %+v, want a new identified row with 2 events", rec)
	}
	h := r.history(t, hash)
	if len(h) != 1 {
		t.Fatalf("history %d rows", len(h))
	}
	row := h[0]
	if uuid.UUID(row.ID.Bytes) != rec.ID || row.ObservedSha256 == nil || *row.ObservedSha256 != hash || row.ObservedSizeBytes == nil ||
		*row.ObservedSizeBytes != size || row.ObservedGeneration < 1 ||
		row.Tool != formatid.Tool || row.ToolVersion != formatid.ToolVersion || row.Fingerprint != fiFingerprint ||
		row.SignatureSha256 != formatid.ArtifactSHA256 || *row.Puid != "fmt/11" || *row.FormatName != "Portable Network Graphics" ||
		*row.Mime != "image/png" || !strings.HasPrefix(*row.Basis, "byte match") || len(row.CandidatePuids) != 0 ||
		!row.ObservedAt.Time.Equal(in.ObservedAt) {
		t.Fatalf("stored row %+v", row)
	}
	for _, asset := range []uuid.UUID{a, b} {
		ev := r.events(t, asset)
		if len(ev) != 1 || uuid.UUID(ev[0].FormatIdentificationID.Bytes) != rec.ID || *ev[0].Puid != "fmt/11" ||
			ev[0].ObjectHash != hash || ev[0].ObservedGeneration != row.ObservedGeneration || *ev[0].ObservedSizeBytes != size ||
			ev[0].AgentName != formatid.Tool || *ev[0].AgentVersion != formatid.ToolVersion || !ev[0].OccurredAt.Time.Equal(in.ObservedAt) {
			t.Fatalf("asset %s events %+v", asset, ev)
		}
	}
	if ev := r.events(t, remote); len(ev) != 0 {
		t.Fatalf("remote asset has %d events", len(ev))
	}
	// The declared type is untouched.
	var declared string
	if err := r.pool.QueryRow(ctx, `SELECT content_type FROM storage_objects WHERE hash = $1`, hash).Scan(&declared); err != nil || declared != "image/png" {
		t.Fatalf("declared type %q (%v)", declared, err)
	}
	// The operator list and count stay fixity-only.
	n, err := r.q.CountAssetPreservationEvents(ctx, pgtype.UUID{Bytes: a, Valid: true})
	if err != nil || n != 0 {
		t.Fatalf("operator count %d (%v), want 0 fixity events", n, err)
	}
	page, err := r.q.ListAssetPreservationEvents(ctx, ListAssetPreservationEventsParams{AssetID: pgtype.UUID{Bytes: a, Valid: true}, PageLimit: 10})
	if err != nil || len(page) != 0 {
		t.Fatalf("operator list %d (%v), want 0", len(page), err)
	}
}

func TestFormatIdentification_NoEventWithoutAVerifiedResult(t *testing.T) {
	for _, c := range [][2]string{
		{formatid.Ambiguous, formatid.ReasonMultipleMatches},
		{formatid.Unknown, formatid.ReasonNoMatch},
		{formatid.Unknown, formatid.ReasonWeakMatch},
		{formatid.Failed, formatid.ReasonTimeout},
		{formatid.Failed, formatid.ReasonToolError},
	} {
		t.Run(c[0]+"/"+c[1], func(t *testing.T) {
			r := newFIRig(t)
			hash, size := r.original(t)
			a := r.asset(t, hash, false)
			rec := r.record(t, result(hash, size, c[0], c[1]))
			if !rec.Recorded || rec.Outcome != c[0] || rec.PUID != "" || rec.Events != 0 {
				t.Fatalf("got %+v", rec)
			}
			if h := r.history(t, hash); len(h) != 1 || h[0].Puid != nil || h[0].FormatName != nil {
				t.Fatalf("history %+v", h)
			}
			if ev := r.events(t, a); len(ev) != 0 {
				t.Fatalf("%d events", len(ev))
			}
		})
	}
}

func TestFormatIdentification_MalformedResultsAreRefused(t *testing.T) {
	r := newFIRig(t)
	hash, size := r.original(t)
	r.asset(t, hash, false)
	ok := result(hash, size, formatid.Identified, formatid.ReasonUniqueByteMatch)
	cases := map[string]func(*FormatIdentification){
		"identified without PUID":    func(f *FormatIdentification) { f.PUID = "" },
		"identified with bad PUID":   func(f *FormatIdentification) { f.PUID = "fmt/../1" },
		"identified by extension":    func(f *FormatIdentification) { f.Basis = "extension match png" },
		"identified with candidates": func(f *FormatIdentification) { f.Candidates = []string{"fmt/12"} },
		"unknown with PUID":          func(f *FormatIdentification) { f.Outcome, f.Reason = formatid.Unknown, formatid.ReasonNoMatch },
		"reason of another outcome":  func(f *FormatIdentification) { f.Reason = formatid.ReasonNoMatch },
		"outcome outside vocabulary": func(f *FormatIdentification) { f.Outcome = "verified" },
		"bad fingerprint":            func(f *FormatIdentification) { f.Fingerprint = formatid.ArtifactSHA256 },
		"bad signature digest":       func(f *FormatIdentification) { f.SignatureSHA256 = "x" },
		"no tool":                    func(f *FormatIdentification) { f.Tool = "" },
		"no time":                    func(f *FormatIdentification) { f.ObservedAt = time.Time{} },
		"format field too long":      func(f *FormatIdentification) { f.FormatName = strings.Repeat("a", 513) },
		"ambiguous with one candidate": func(f *FormatIdentification) {
			*f = result(hash, size, formatid.Ambiguous, formatid.ReasonMultipleMatches)
			f.Candidates = []string{"fmt/41"}
		},
		"duplicate candidates": func(f *FormatIdentification) {
			*f = result(hash, size, formatid.Ambiguous, formatid.ReasonMultipleMatches)
			f.Candidates = []string{"fmt/41", "fmt/41"}
		},
		"empty input with bytes": func(f *FormatIdentification) {
			*f = result(hash, size, formatid.Unknown, formatid.ReasonEmptyInput)
		},
	}
	for name, mutate := range cases {
		in := ok
		mutate(&in)
		if _, err := r.svc.RecordFormatIdentification(context.Background(), in); !errors.Is(err, ErrInvalidFormatIdentification) {
			t.Errorf("%s: %v, want ErrInvalidFormatIdentification", name, err)
		}
	}
	if h := r.history(t, hash); len(h) != 0 {
		t.Fatalf("a malformed result was stored: %+v", h)
	}
}

// The database refuses the same forms on its own (a writer that skips
// the Go checks).
func TestFormatIdentification_DatabaseRefusesInconsistentRows(t *testing.T) {
	r := newFIRig(t)
	ctx := context.Background()
	hash, size := r.original(t)
	r.asset(t, hash, false)
	var gen int64
	if err := r.pool.QueryRow(ctx, `SELECT generation FROM storage_variants WHERE object_hash = $1 AND variant_key = 'original'`, hash).Scan(&gen); err != nil {
		t.Fatal(err)
	}
	// Each case gets its own fingerprint, so a refusal is never the
	// one-result-per-fingerprint key.
	insert := func(outcome, reason string, puid, basis, observed, sz any, g int64) error {
		_, err := r.pool.Exec(ctx, `INSERT INTO storage_format_identifications
			(object_hash, observed_sha256, observed_size_bytes, observed_generation, tool, tool_version, fingerprint, signature_sha256,
			 outcome, reason, puid, format_name, basis)
			VALUES ($1, $2, $3, $4, 'siegfried', '1.11.9', $5, $6, $7, $8, $9, CASE WHEN $9::text IS NULL THEN NULL ELSE 'PNG' END, $10)`,
			hash, observed, sz, g, "formatid-v1:"+randomHex(t), formatid.ArtifactSHA256, outcome, reason, puid, basis)
		return err
	}
	for name, err := range map[string]error{
		"identified without PUID":           insert("identified", "unique_byte_match", nil, "byte match at 0", hash, size, gen),
		"identified without basis":          insert("identified", "unique_byte_match", "fmt/11", nil, hash, size, gen),
		"unknown with PUID":                 insert("unknown", "no_match", "fmt/11", "byte match at 0", hash, size, gen),
		"reason of another outcome":         insert("failed", "no_match", nil, nil, hash, size, gen),
		"observed other bytes":              insert("unknown", "no_match", nil, nil, strings.Repeat("e", 64), size, gen),
		"observed other size":               insert("unknown", "no_match", nil, nil, hash, size+1, gen),
		"observed other generation":         insert("failed", "timeout", nil, nil, nil, nil, gen+1),
		"digest without size":               insert("failed", "timeout", nil, nil, hash, nil, gen),
		"size without digest on a failure":  insert("failed", "timeout", nil, nil, nil, size, gen),
		"size without digest on a result":   insert("unknown", "no_match", nil, nil, nil, size, gen),
		"digest without size on a result":   insert("unknown", "no_match", nil, nil, hash, nil, gen),
		"unknown without evidence":          insert("unknown", "no_match", nil, nil, nil, nil, gen),
		"identified without evidence":       insert("identified", "unique_byte_match", "fmt/11", "byte match at 0", nil, nil, gen),
		"empty input without evidence":      insert("unknown", "empty_input", nil, nil, nil, nil, gen),
		"failure with wrong complete bytes": insert("failed", "timeout", nil, nil, strings.Repeat("e", 64), size, gen),
		"failure with wrong complete size":  insert("failed", "timeout", nil, nil, hash, size+1, gen),
	} {
		if err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if err := insert("unknown", "no_match", nil, nil, hash, size, gen); err != nil {
		t.Fatalf("a consistent conclusive row was refused: %v", err)
	}
	if err := insert("failed", "too_large", nil, nil, nil, nil, gen); err != nil {
		t.Fatalf("a failure without evidence was refused: %v", err)
	}
	if err := insert("failed", "tool_error", nil, nil, hash, size, gen); err != nil {
		t.Fatalf("a failure with complete evidence was refused: %v", err)
	}
	for _, q := range []string{
		`UPDATE storage_format_identifications SET reason = 'empty_input' WHERE object_hash = $1`,
		`DELETE FROM storage_format_identifications WHERE object_hash = $1`,
	} {
		if _, err := r.pool.Exec(ctx, q, hash); err == nil || !strings.Contains(err.Error(), "append-only") {
			t.Errorf("%s: %v, want the append-only refusal", q, err)
		}
	}
}

func TestFormatIdentification_OnlyLocalVerifiedOriginalsAreEligible(t *testing.T) {
	r := newFIRig(t)
	ctx := context.Background()

	// Bytes that are not the object.
	hash, size := r.original(t)
	r.asset(t, hash, false)
	in := result(hash, size, formatid.Identified, formatid.ReasonUniqueByteMatch)
	in.Observed.SHA256 = strings.Repeat("e", 64)
	if _, err := r.svc.RecordFormatIdentification(ctx, in); !errors.Is(err, ErrNotLocalVerifiedOriginal) {
		t.Errorf("other bytes: %v", err)
	}
	in = result(hash, size+1, formatid.Identified, formatid.ReasonUniqueByteMatch)
	if _, err := r.svc.RecordFormatIdentification(ctx, in); !errors.Is(err, ErrNotLocalVerifiedOriginal) {
		t.Errorf("other size: %v", err)
	}

	// A legacy original without a verified digest.
	legacy, lsize := r.original(t)
	r.asset(t, legacy, false)
	r.exec(t, `UPDATE storage_variants SET content_sha256 = NULL, content_size_bytes = NULL, digest_source = NULL, fixity_status = 'unverifiable'
		WHERE object_hash = $1 AND variant_key = 'original'`, legacy)
	if _, err := r.svc.RecordFormatIdentification(ctx, result(legacy, lsize, formatid.Identified, formatid.ReasonUniqueByteMatch)); !errors.Is(err, ErrNotLocalVerifiedOriginal) {
		t.Errorf("legacy original: %v", err)
	}

	// An object with only a derived variant row (no original row).
	derivedOnly := strings.Repeat("c", 63) + "1"
	seedVariantRow(t, r.pool, derivedOnly, "preview", 4)
	if _, err := r.svc.RecordFormatIdentification(ctx, result(derivedOnly, 4, formatid.Unknown, formatid.ReasonNoMatch)); !errors.Is(err, ErrNotLocalVerifiedOriginal) {
		t.Errorf("derived-only object: %v", err)
	}

	// A verified original no local asset has: no asset at all, or only a
	// remote one (bytes received from a peer).
	orphan, osize := r.original(t)
	if _, err := r.svc.RecordFormatIdentification(ctx, result(orphan, osize, formatid.Unknown, formatid.ReasonNoMatch)); !errors.Is(err, ErrNotLocalVerifiedOriginal) {
		t.Errorf("no asset: %v", err)
	}
	received, rsize := r.original(t)
	r.asset(t, received, true)
	if _, err := r.svc.RecordFormatIdentification(ctx, result(received, rsize, formatid.Identified, formatid.ReasonUniqueByteMatch)); !errors.Is(err, ErrNotLocalVerifiedOriginal) {
		t.Errorf("remote-only asset: %v", err)
	}
	for _, h := range []string{hash, legacy, orphan, received} {
		if got := r.history(t, h); len(got) != 0 {
			t.Fatalf("%s: an ineligible result was stored", h)
		}
	}
}

// The first terminal result per fingerprint stays, whatever its outcome;
// a new fingerprint appends.
func TestFormatIdentification_FirstTerminalResultStays_NewFingerprintAppends(t *testing.T) {
	type step struct{ outcome, reason string }
	for _, c := range []struct {
		name  string
		first step
		later []step
	}{
		{"repeated failures", step{formatid.Failed, formatid.ReasonTimeout},
			[]step{{formatid.Failed, formatid.ReasonTimeout}, {formatid.Failed, formatid.ReasonToolError}}},
		{"failed first, then identified", step{formatid.Failed, formatid.ReasonTimeout},
			[]step{{formatid.Identified, formatid.ReasonUniqueByteMatch}}},
		{"identified first, then failed and unknown", step{formatid.Identified, formatid.ReasonUniqueByteMatch},
			[]step{{formatid.Failed, formatid.ReasonTimeout}, {formatid.Unknown, formatid.ReasonNoMatch}, {formatid.Identified, formatid.ReasonUniqueByteMatch}}},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newFIRig(t)
			hash, size := r.original(t)
			a := r.asset(t, hash, false)
			first := r.record(t, result(hash, size, c.first.outcome, c.first.reason))
			wantEvents := int64(0)
			if c.first.outcome == formatid.Identified {
				wantEvents = 1
			}
			if !first.Recorded || first.Outcome != c.first.outcome || first.Events != wantEvents {
				t.Fatalf("first %+v", first)
			}
			for _, l := range c.later {
				x := r.record(t, result(hash, size, l.outcome, l.reason))
				if x.Recorded || x.ID != first.ID || x.Outcome != first.Outcome || x.Reason != first.Reason || x.Events != 0 {
					t.Fatalf("later %s/%s gave %+v, want the first result back and nothing written", l.outcome, l.reason, x)
				}
			}
			if h := r.history(t, hash); len(h) != 1 {
				t.Fatalf("history %d rows, want the one terminal result", len(h))
			}
			if ev := r.events(t, a); int64(len(ev)) != wantEvents {
				t.Fatalf("%d events, want %d", len(ev), wantEvents)
			}
			// A new fingerprint appends its own result.
			next := result(hash, size, formatid.Identified, formatid.ReasonUniqueByteMatch)
			next.Fingerprint = fiFingerprint2
			n := r.record(t, next)
			if !n.Recorded || n.ID == first.ID || n.Events != 1 {
				t.Fatalf("new fingerprint %+v", n)
			}
			if again := r.record(t, next); again.Recorded || again.ID != n.ID || again.Events != 0 {
				t.Fatalf("replay of the new fingerprint %+v", again)
			}
			if h := r.history(t, hash); len(h) != 2 {
				t.Fatalf("history %d rows, want 2", len(h))
			}
			if ev := r.events(t, a); int64(len(ev)) != wantEvents+1 {
				t.Fatalf("%d events, want %d", len(ev), wantEvents+1)
			}
		})
	}
}

// A failure before or during the read has no complete evidence: it is
// recorded with none, never with the catalog's or partial bytes', and
// still only for an eligible local verified original.
func TestFormatIdentification_FailureWithoutCompleteEvidence(t *testing.T) {
	r := newFIRig(t)
	hash, size := r.original(t)
	a := r.asset(t, hash, false)
	for _, reason := range []string{formatid.ReasonTooLarge, formatid.ReasonInputError, formatid.ReasonTimeout} {
		in := result(hash, size, formatid.Failed, reason)
		in.Observed = nil
		in.Fingerprint = "formatid-v1:" + randomHex(t)
		rec := r.record(t, in)
		if !rec.Recorded || rec.Outcome != formatid.Failed || rec.Reason != reason || rec.Events != 0 {
			t.Fatalf("%s: %+v", reason, rec)
		}
	}
	var stored int
	for _, row := range r.history(t, hash) {
		if row.ObservedSha256 != nil || row.ObservedSizeBytes != nil || row.ObservedGeneration < 1 {
			t.Fatalf("row %+v carries evidence it never had", row)
		}
		stored++
	}
	if stored != 3 {
		t.Fatalf("%d rows", stored)
	}
	if ev := r.events(t, a); len(ev) != 0 {
		t.Fatalf("%d events for failures", len(ev))
	}
	// Without evidence, still only for an eligible original.
	orphan, osize := r.original(t)
	in := result(orphan, osize, formatid.Failed, formatid.ReasonTooLarge)
	in.Observed = nil
	if _, err := r.svc.RecordFormatIdentification(context.Background(), in); !errors.Is(err, ErrNotLocalVerifiedOriginal) {
		t.Fatalf("ineligible failure: %v", err)
	}
	// A conclusive outcome needs complete evidence.
	for _, c := range [][2]string{
		{formatid.Identified, formatid.ReasonUniqueByteMatch},
		{formatid.Ambiguous, formatid.ReasonMultipleMatches},
		{formatid.Unknown, formatid.ReasonNoMatch},
		{formatid.Unknown, formatid.ReasonEmptyInput},
	} {
		in := result(hash, size, c[0], c[1])
		in.Observed = nil
		if _, err := r.svc.RecordFormatIdentification(context.Background(), in); !errors.Is(err, ErrInvalidFormatIdentification) {
			t.Errorf("%s/%s without evidence: %v", c[0], c[1], err)
		}
	}
	// Complete evidence on a failure must still be the object's bytes.
	in = result(hash, size, formatid.Failed, formatid.ReasonToolError)
	in.Observed.Size = size + 1
	in.Fingerprint = "formatid-v1:" + randomHex(t)
	if _, err := r.svc.RecordFormatIdentification(context.Background(), in); !errors.Is(err, ErrNotLocalVerifiedOriginal) {
		t.Errorf("failure with a wrong size: %v", err)
	}
}

// Empty input is a truthful conclusive result for an empty original,
// with complete evidence of zero bytes.
func TestFormatIdentification_EmptyInputNeedsAnEmptyOriginal(t *testing.T) {
	r := newFIRig(t)
	res, err := r.svc.UploadOriginal(context.Background(), bytes.NewReader(nil), "application/octet-stream",
		PinRef{SubjectType: "user", SubjectID: "1594"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		c := context.Background()
		_, _ = r.pool.Exec(c, `DELETE FROM storage_pins WHERE object_hash = $1`, res.Hash)
		_, _ = r.pool.Exec(c, `DELETE FROM storage_objects WHERE hash = $1`, res.Hash)
	})
	a := r.asset(t, res.Hash, false)
	rec := r.record(t, result(res.Hash, 0, formatid.Unknown, formatid.ReasonEmptyInput))
	if !rec.Recorded || rec.Reason != formatid.ReasonEmptyInput || rec.Events != 0 {
		t.Fatalf("got %+v", rec)
	}
	h := r.history(t, res.Hash)
	if len(h) != 1 || h[0].ObservedSizeBytes == nil || *h[0].ObservedSizeBytes != 0 || *h[0].ObservedSha256 != res.Hash {
		t.Fatalf("history %+v", h)
	}
	if ev := r.events(t, a); len(ev) != 0 {
		t.Fatalf("%d events", len(ev))
	}
}

func randomHex(t *testing.T) string {
	t.Helper()
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	const digits = "0123456789abcdef"
	out := make([]byte, 64)
	for i, c := range b {
		out[2*i], out[2*i+1] = digits[c>>4], digits[c&15]
	}
	return string(out)
}

func TestFormatIdentification_ConcurrentDuplicatesWriteOneResultAndNoDuplicateEvents(t *testing.T) {
	r := newFIRig(t)
	hash, size := r.original(t)
	a := r.asset(t, hash, false)
	b := r.asset(t, hash, false)
	in := result(hash, size, formatid.Identified, formatid.ReasonUniqueByteMatch)
	const n = 8
	var wg sync.WaitGroup
	recs := make([]FormatIdentificationRecord, n)
	errs := make([]error, n)
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			recs[i], errs[i] = r.svc.RecordFormatIdentification(context.Background(), in)
		}()
	}
	wg.Wait()
	recorded, events := 0, int64(0)
	for i := range n {
		if errs[i] != nil {
			t.Fatalf("writer %d: %v", i, errs[i])
		}
		if recs[i].Recorded {
			recorded++
		}
		if recs[i].ID != recs[0].ID {
			t.Fatalf("writers resolved to different rows")
		}
		events += recs[i].Events
	}
	if recorded != 1 || events != 2 {
		t.Fatalf("%d recorded, %d events, want 1 and 2", recorded, events)
	}
	if h := r.history(t, hash); len(h) != 1 {
		t.Fatalf("history %d rows", len(h))
	}
	for _, x := range []uuid.UUID{a, b} {
		if ev := r.events(t, x); len(ev) != 1 {
			t.Fatalf("asset %s: %d events", x, len(ev))
		}
	}
}

// Concurrent attempts with competing terminal outcomes: exactly one is
// stored, every writer reports it, and events exist only if it is
// identified.
func TestFormatIdentification_ConcurrentCompetingOutcomesKeepOne(t *testing.T) {
	for round := range 4 {
		r := newFIRig(t)
		hash, size := r.original(t)
		a := r.asset(t, hash, false)
		outcomes := []FormatIdentification{
			result(hash, size, formatid.Identified, formatid.ReasonUniqueByteMatch),
			result(hash, size, formatid.Failed, formatid.ReasonTimeout),
			result(hash, size, formatid.Unknown, formatid.ReasonNoMatch),
			result(hash, size, formatid.Ambiguous, formatid.ReasonMultipleMatches),
		}
		noEvidence := result(hash, size, formatid.Failed, formatid.ReasonTooLarge)
		noEvidence.Observed = nil
		outcomes = append(outcomes, noEvidence)
		var wg sync.WaitGroup
		recs := make([]FormatIdentificationRecord, len(outcomes))
		errs := make([]error, len(outcomes))
		for i := range outcomes {
			wg.Add(1)
			go func() {
				defer wg.Done()
				recs[i], errs[i] = r.svc.RecordFormatIdentification(context.Background(), outcomes[(i+round)%len(outcomes)])
			}()
		}
		wg.Wait()
		recorded := 0
		for i := range recs {
			if errs[i] != nil {
				t.Fatalf("round %d writer %d: %v", round, i, errs[i])
			}
			if recs[i].Recorded {
				recorded++
			}
			if recs[i].ID != recs[0].ID || recs[i].Outcome != recs[0].Outcome || recs[i].Reason != recs[0].Reason {
				t.Fatalf("round %d: writers saw different results: %+v vs %+v", round, recs[i], recs[0])
			}
		}
		h := r.history(t, hash)
		if recorded != 1 || len(h) != 1 {
			t.Fatalf("round %d: %d recorded, %d rows", round, recorded, len(h))
		}
		want := 0
		if h[0].Outcome == formatid.Identified {
			want = 1
		}
		if ev := r.events(t, a); len(ev) != want {
			t.Fatalf("round %d: stored %s, %d events, want %d", round, h[0].Outcome, len(ev), want)
		}
	}
}

func TestFormatIdentification_AFailedTransactionWritesNothing(t *testing.T) {
	r := newFIRig(t)
	hash, size := r.original(t)
	a := r.asset(t, hash, false)
	boom := errors.New("injected failure")
	formatIDHook = func(context.Context) error { return boom }
	t.Cleanup(func() { formatIDHook = nil })
	if _, err := r.svc.RecordFormatIdentification(context.Background(), result(hash, size, formatid.Identified, formatid.ReasonUniqueByteMatch)); !errors.Is(err, boom) {
		t.Fatalf("got %v, want the injected failure", err)
	}
	if h := r.history(t, hash); len(h) != 0 {
		t.Fatalf("history %d rows after a failed transaction", len(h))
	}
	if ev := r.events(t, a); len(ev) != 0 {
		t.Fatalf("%d events after a failed transaction", len(ev))
	}
	formatIDHook = nil
	if rec := r.record(t, result(hash, size, formatid.Identified, formatid.ReasonUniqueByteMatch)); !rec.Recorded || rec.Events != 1 {
		t.Fatalf("after the failure: %+v", rec)
	}
}

// An asset that takes the bytes later gets its event when the stored
// result is recorded again, and nobody gets a second one.
func TestFormatIdentification_EventsAreAddedIdempotently(t *testing.T) {
	r := newFIRig(t)
	hash, size := r.original(t)
	a := r.asset(t, hash, false)
	in := result(hash, size, formatid.Identified, formatid.ReasonUniqueByteMatch)
	first := r.record(t, in)
	if first.Events != 1 {
		t.Fatalf("first %+v", first)
	}
	c := r.asset(t, hash, false)
	again := r.record(t, in)
	if again.Recorded || again.Events != 1 {
		t.Fatalf("again %+v, want the existing result and one new event", again)
	}
	third := r.record(t, in)
	if third.Events != 0 {
		t.Fatalf("third %+v, want no new event", third)
	}
	for _, x := range []uuid.UUID{a, c} {
		if ev := r.events(t, x); len(ev) != 1 {
			t.Fatalf("asset %s: %d events", x, len(ev))
		}
	}
}

// The database binds a format-identification event to its identified
// row and to a local asset with that original, on its own.
func TestFormatIdentification_DatabaseBindsEvents(t *testing.T) {
	r := newFIRig(t)
	ctx := context.Background()
	hash, size := r.original(t)
	a := r.asset(t, hash, false)
	rec := r.record(t, result(hash, size, formatid.Identified, formatid.ReasonUniqueByteMatch))
	unknown := result(hash, size, formatid.Unknown, formatid.ReasonNoMatch)
	unknown.Fingerprint = fiFingerprint2
	urec := r.record(t, unknown)
	other, _ := r.original(t)
	b := r.asset(t, other, false)
	remote := r.asset(t, hash, true)
	var gen int64
	if err := r.pool.QueryRow(ctx, `SELECT observed_generation FROM storage_format_identifications WHERE id = $1`, rec.ID).Scan(&gen); err != nil {
		t.Fatal(err)
	}
	ins := func(asset, fi uuid.UUID, puid string) error {
		_, err := r.pool.Exec(ctx, `INSERT INTO asset_preservation_events (asset_id, event_type, occurred_at, outcome, outcome_reason, algorithm,
			object_hash, variant_key, observed_generation, observed_sha256, observed_size_bytes, fixity_status, agent_name, agent_version,
			format_identification_id, puid)
			SELECT $1, 'format-identification', fi.observed_at, 'success', 'unique_byte_match', 'sha256', fi.object_hash, 'original',
			       fi.observed_generation, fi.object_hash, fi.observed_size_bytes, 'verified', fi.tool, fi.tool_version, fi.id, $3
			FROM storage_format_identifications fi WHERE fi.id = $2`, asset, fi, puid)
		return err
	}
	for name, err := range map[string]error{
		"another PUID":                  ins(a, rec.ID, "fmt/12"),
		"an unknown result":             ins(a, urec.ID, "fmt/11"),
		"an asset without the original": ins(b, rec.ID, "fmt/11"),
		"a remote asset":                ins(remote, rec.ID, "fmt/11"),
		"a duplicate":                   ins(a, rec.ID, "fmt/11"),
	} {
		if err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	_, err := r.pool.Exec(ctx, `INSERT INTO asset_preservation_events (asset_id, event_type, outcome, outcome_reason, object_hash, variant_key,
		observed_generation, fixity_status, agent_name, format_identification_id, puid)
		VALUES ($1, 'fixity-check', 'failure', 'missing_object', $2, 'preview', $3, 'missing', 'artist-alley', $4, 'fmt/11')`, a, hash, gen, rec.ID)
	if err == nil {
		t.Error("a fixity-check event carrying format columns was accepted")
	}
	if ev := r.events(t, a); len(ev) != 1 {
		t.Fatalf("asset a: %d events", len(ev))
	}
}
