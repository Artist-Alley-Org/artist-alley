// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// #1639: a version whose preview processing never ended, on two
// production servers. A uploads, seals, grants and announces version 1;
// B imports it. A's owner uploads version 2 through A's real API, but its
// preview work is cancelled before any worker runs it, so version 2's
// processing never ends: A never seals it and never announces it, and B
// keeps version 1. A's operator then retries the preview through the
// operator path (assets.PreviewRetryRequest, as `aa
// reconcile-asset-versions -asset -preview-retry -apply` does). A's own
// workers render version 2, the reconcile seals it with its verified
// files, and A announces it exactly once; B receives version 2 with
// version 2's bytes (not version 1's) and supersedes version 1. Version
// 2's identity, original and pin on A are what they were.
//
// Test-only: the cancellation is a database trigger installed for this
// asset's preview rows on A and dropped before the retry, standing in for
// preview work that was cancelled or lost. archival-1 and
// original-transfer-1 are negotiated from the normal set in
// peer.KnownCapabilities, with no test-only advertisement, as in
// TestTwoStack_UploadToView.

package twostack_test

import (
	"bytes"
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/assets"
)

func TestTwoStack_APreviewRetryReleasesAVersionWhoseProcessingNeverEnded(t *testing.T) {
	g := archivalGate(t)
	g.runWorkers(g.a)
	g.runWorkers(g.b)
	member := g.memberOnB()
	ctx := context.Background()

	o, share, ann1, id1 := g.importedOnB()

	// Version 2's preview rows are inserted cancelled: no worker can run them.
	fn := "test_cancel_preview_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	if _, err := g.a.pool.Exec(ctx, `CREATE FUNCTION `+fn+`() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN
			IF NEW.type LIKE 'preview.%' AND NEW.payload->>'asset_id' = '`+o.asset.String()+`' THEN
				NEW.status := 'cancelled';
				NEW.finished_at := now();
			END IF;
			RETURN NEW;
		END $$`); err != nil {
		t.Fatal(err)
	}
	if _, err := g.a.pool.Exec(ctx, `CREATE TRIGGER `+fn+` BEFORE INSERT ON jobs FOR EACH ROW EXECUTE FUNCTION `+fn+`()`); err != nil {
		t.Fatal(err)
	}
	dropped := false
	drop := func() {
		if dropped {
			return
		}
		dropped = true
		if _, err := g.a.pool.Exec(ctx, `DROP TRIGGER IF EXISTS `+fn+` ON jobs`); err != nil {
			t.Error(err)
		}
		if _, err := g.a.pool.Exec(ctx, `DROP FUNCTION IF EXISTS `+fn+`()`); err != nil {
			t.Error(err)
		}
	}
	t.Cleanup(drop)

	body2 := pngBytes(t)
	hash2, receipt := g.uploadOnANamed(body2, "harbour-v2.png")
	if st := g.api(g.a, http.MethodPost, "/assets/"+o.asset.String()+"/versions", map[string]any{
		"file_hash": hash2, "upload_receipt": receipt, "expected_version": 1, "file_extension": "png"}, nil); st != http.StatusCreated {
		t.Fatalf("version 2 on A: %d", st)
	}
	drop()
	var v2 uuid.UUID
	var status string
	if err := g.a.pool.QueryRow(ctx, `SELECT current_version_id, processing_status FROM assets WHERE id = $1`, o.asset).Scan(&v2, &status); err != nil {
		t.Fatal(err)
	}
	var cancelled, active int
	if err := g.a.pool.QueryRow(ctx, `SELECT count(*) FILTER (WHERE status = 'cancelled'), count(*) FILTER (WHERE status IN ('pending', 'running'))
		FROM jobs WHERE type LIKE 'preview.%' AND payload->>'asset_id' = $1`, o.asset.String()).Scan(&cancelled, &active); err != nil {
		t.Fatal(err)
	}
	if status != "pending" || cancelled < 1 || active != 0 {
		t.Fatalf("version 2 on A: processing %s, %d cancelled and %d active preview rows", status, cancelled, active)
	}

	// Nothing ends version 2's processing: once A's queue holds nothing for
	// its bytes, it is still an unsealed draft, unannounced; B keeps
	// version 1.
	deadline := time.Now().Add(60 * time.Second)
	for {
		var busy int
		if err := g.a.pool.QueryRow(ctx, `SELECT count(*) FROM jobs WHERE status IN ('pending', 'running')
			AND ((type LIKE 'preview.%' AND payload->>'asset_id' = $2)
			  OR (type = 'asset.version_reconcile' AND payload->>'object_hash' = $1))`, hash2, o.asset.String()).Scan(&busy); err != nil {
			t.Fatal(err)
		}
		if busy == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("A's queue never settled for version 2 (%d rows)", busy)
		}
		time.Sleep(200 * time.Millisecond)
	}
	var sealed bool
	if err := g.a.pool.QueryRow(ctx, `SELECT sealed_at IS NOT NULL FROM asset_versions WHERE id = $1`, v2).Scan(&sealed); err != nil || sealed {
		t.Fatalf("version 2 sealed %v (%v) while its processing never ended", sealed, err)
	}
	if n := len(g.announcementsOnA(o)); n != 1 {
		t.Fatalf("A announced %d versions before the retry, want only version 1", n)
	}
	if st, got := g.getOnB(member, "/federation/received-assets/"+id1+"/original"); st != http.StatusOK || bytes.Equal(got, body2) {
		t.Fatalf("B's version 1 before the retry: %d", st)
	}

	// The operator retry: dry run, then apply for the version it printed.
	dry, err := assets.PreviewRetryRequest(ctx, g.a.pool, o.asset, nil, false, 0, nil)
	if err != nil || dry.Outcome != assets.PreviewRetryEligible || dry.VersionID == nil || *dry.VersionID != v2 {
		t.Fatalf("dry run: %+v %v", dry, err)
	}
	res, err := assets.PreviewRetryRequest(ctx, g.a.pool, o.asset, dry.VersionID, true, 0, nil)
	if err != nil || !res.Requested {
		t.Fatalf("apply: %+v %v", res, err)
	}

	var ann2 string
	deadline = time.Now().Add(90 * time.Second)
	for time.Now().Before(deadline) {
		if ann := g.announcementsOnA(o); len(ann) == 2 {
			ann2 = ann[1]
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if ann2 == "" {
		t.Fatalf("A announced %d versions after the retry, want version 2", len(g.announcementsOnA(o)))
	}
	var shareID, versionID string
	if err := g.a.pool.QueryRow(ctx, `SELECT payload->>'share_id', payload->>'version_id' FROM activities WHERE activity_uri = $1`, ann2).
		Scan(&shareID, &versionID); err != nil || shareID != share || versionID != v2.String() {
		t.Fatalf("A's second announcement names version %s under share %s (%v), want %s under %s", versionID, shareID, err, v2, share)
	}

	// On A: version 2 is the same version, with the same original and pin,
	// sealed with verified files.
	var cur uuid.UUID
	var orig string
	var pinned bool
	var files int
	if err := g.a.pool.QueryRow(ctx, `SELECT a.current_version_id, v.original_hash, v.sealed_at IS NOT NULL,
		EXISTS (SELECT 1 FROM storage_pins WHERE object_hash = v.original_hash AND pin_subject_type = 'asset_version' AND pin_subject_id = v.id::text),
		(SELECT count(*) FROM asset_version_files f WHERE f.version_id = v.id)
		FROM assets a JOIN asset_versions v ON v.id = a.current_version_id WHERE a.id = $1`, o.asset).Scan(&cur, &orig, &sealed, &pinned, &files); err != nil {
		t.Fatal(err)
	}
	if cur != v2 || orig != hash2 || !sealed || !pinned || files < 2 {
		t.Fatalf("A's version 2 after the retry: current %s original %s sealed %v pinned %v files %d", cur, orig, sealed, pinned, files)
	}

	// On B: version 2, with version 2's bytes, supersedes version 1.
	g.recordStateOnB(ann2, "complete")
	g.recordStateOnB(ann1, "superseded")
	id2 := g.receivedOnB(ann2)
	if st, got := g.getOnB(member, "/federation/received-assets/"+id2+"/original"); st != http.StatusOK || !bytes.Equal(got, body2) {
		t.Fatalf("version 2's original on B: %d", st)
	}
	// Exactly one update: nothing more is announced.
	time.Sleep(2 * time.Second)
	if n := len(g.announcementsOnA(o)); n != 2 {
		t.Fatalf("A announced %d times, want 2", n)
	}
}
