// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// #1776: GET /federation/received-assets/{id}/preservation
// (preservation.go). The claims and this instance's ledger rows are written
// as the receiver and the import leave them (the receiver's own storage is
// tested in assetingest, and end to end in twostack). Skips without
// AA_DB_PASSWORD.

package receivedassets_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/openapi"
)

// claim keeps one reported event about r, as assetingest.ApplyProvenance
// does; position < 0 keeps no file binding, hash "" no bytes.
func (f *fx) claim(r record, eventType, outcome, hash string, position int, at time.Time) {
	f.t.Helper()
	var h, pos any
	if hash != "" {
		h = hash
	}
	if position >= 0 {
		pos = position
	}
	event := `{"id":"` + r.object + `/events/SECRET-EVENT-ID","eventType":"` + eventType + `","detail":"SECRET-DETAIL",` +
		`"agents":[{"role":"executing-program","software":{"name":"SECRET-TOOL","version":"9.9"}}]}`
	f.exec(`INSERT INTO federation_received_asset_provenance
		(peer_id, activity_uri, actor_uri, published, published_seconds, published_nanos, origin_asset_uri, received_asset_id,
		 content_hash, file_position, event_id, event_type, event_date_time, outcome, event, grant_id)
		VALUES ($1, $2, $3, now(), 0, 0, $4, $5, $6, $7, $8, $9, $10, $11, $12::jsonb, gen_random_uuid())`,
		r.peer.id, r.peer.url+"/activities/"+uuid.NewString(), r.peer.url+"/users/alice", r.object, r.id, h, pos,
		r.object+"/events/"+uuid.NewString(), eventType, at, outcome, event)
}

// arrivalCheck records one of this instance's arrival checks of r's file 0
// as the import does (a fixity failure, with its ledger detail).
func (f *fx) arrivalCheck(r record, at time.Time) {
	f.t.Helper()
	f.exec(`INSERT INTO federation_transfer_events
		(occurred_at, peer_id, peer_instance_url, received_asset_id, activity_uri, origin_asset_uri, version_uri,
		 version_number, sensitivity, file_position, file_role, object_hash, declared_media_type, event_type, outcome,
		 reason, expected_sha256, expected_size_bytes, observed_basis, observed_size_bytes, attempt, agent_name, record_state_after, detail)
		VALUES ($1, $2, $3, $4, 'a', $5, 'v', 1, 'public', 0, 'original', $6, 'image/png', 'fixity-check', 'failure', 'fixity_mismatch',
		        $6, 10, 'received_bytes', 9, 1, 'SECRET-AGENT', 'rejected', 'SECRET-LEDGER-DETAIL')`,
		at, r.peer.id, r.peer.url, r.id, r.object, r.hash)
}

func (f *fx) preservation(ctx context.Context, r record) (openapi.GetReceivedAssetPreservationResponseObject, string) {
	f.t.Helper()
	resp, err := f.h.GetReceivedAssetPreservation(ctx, openapi.GetReceivedAssetPreservationRequestObject{Id: r.id})
	if err != nil {
		f.t.Fatal(err)
	}
	raw, _ := json.Marshal(resp)
	return resp, string(raw)
}

func TestPreservation_TwoSourcesForTheAuthorizedRecordOnly(t *testing.T) {
	f := newFx(t)
	r := f.complete(f.peerA, "public")
	f.grant(r, false, "", "")
	other := f.complete(f.peerA, "public")
	f.grant(other, false, "", "")
	t1 := time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC)
	f.claim(r, "transfer", "success", "", -1, t1)
	f.claim(r, "fixity-check", "failure", r.hash, 0, t1.Add(time.Hour))
	f.claim(other, "fixity-check", "success", other.hash, 0, t1)
	f.arrivalCheck(r, t1.Add(-time.Hour))

	resp, raw := f.preservation(as(f.u1), r)
	ok, is := resp.(openapi.GetReceivedAssetPreservation200JSONResponse)
	if !is {
		t.Fatalf("%T %s", resp, raw)
	}
	if ok.Headers.CacheControl == nil || *ok.Headers.CacheControl != "no-store" {
		t.Fatalf("Cache-Control %v", ok.Headers.CacheControl)
	}
	b := ok.Body
	if len(b.ReportedByOrigin) != 2 {
		t.Fatalf("reported %+v", b.ReportedByOrigin)
	}
	// Newest received first: the fixity claim was kept after the transfer.
	fx, tr := b.ReportedByOrigin[0], b.ReportedByOrigin[1]
	if b.ReportedByOriginTruncated || b.CheckedHere.EventsTruncated {
		t.Fatal("a short history reported as truncated")
	}
	if tr.EventType != "transfer" || tr.Outcome != "success" || tr.Sha256 != nil || tr.FilePosition != nil || !tr.DateTime.Equal(t1) {
		t.Fatalf("the transfer claim %+v", tr)
	}
	if fx.EventType != "fixity-check" || fx.Outcome != "failure" || fx.Sha256 == nil || *fx.Sha256 != r.hash ||
		fx.FilePosition == nil || *fx.FilePosition != 0 {
		t.Fatalf("the fixity claim %+v", fx)
	}
	// Checked here: the file's own state is untouched by the failure claim.
	if len(b.CheckedHere.Files) != 1 || b.CheckedHere.Files[0].State != "verified" || b.CheckedHere.Files[0].Sha256 != r.hash ||
		b.CheckedHere.Files[0].VerifiedAt == nil {
		t.Fatalf("files %+v", b.CheckedHere.Files)
	}
	if len(b.CheckedHere.Events) != 1 {
		t.Fatalf("events %+v", b.CheckedHere.Events)
	}
	e := b.CheckedHere.Events[0]
	if e.EventType != "fixity-check" || e.Outcome != "failure" || e.Reason == nil || *e.Reason != "fixity_mismatch" ||
		e.FilePosition == nil || *e.FilePosition != 0 || e.Sha256 == nil || *e.Sha256 != r.hash {
		t.Fatalf("the arrival check %+v", e)
	}
	for _, leak := range []string{"SECRET", other.hash, "agents", "software", r.peer.url} {
		if strings.Contains(raw, leak) {
			t.Fatalf("%q in the answer: %s", leak, raw)
		}
	}
	// Reading changed nothing checked here.
	var state string
	if err := f.pool.QueryRow(context.Background(), `SELECT state FROM federation_received_asset_files WHERE received_asset_id = $1`, r.id).
		Scan(&state); err != nil || state != "verified" {
		t.Fatalf("file state %q %v", state, err)
	}
}

func TestPreservation_EveryRefusalIsTheDetailsAnswer(t *testing.T) {
	f := newFx(t)
	notFound := func(name string, ctx context.Context, r record) {
		t.Helper()
		if resp, raw := f.preservation(ctx, r); func() bool {
			_, is := resp.(openapi.GetReceivedAssetPreservation404JSONResponse)
			return !is
		}() {
			t.Fatalf("%s: %T %s", name, resp, raw)
		}
	}
	pub := f.complete(f.peerA, "public")
	share := f.grant(pub, false, "", "")
	f.claim(pub, "fixity-check", "success", pub.hash, 0, time.Now())
	notFound("anonymous", context.Background(), pub)
	notFound("no such record", as(f.u1), record{id: uuid.New(), peer: f.peerA})
	team := f.complete(f.peerA, "team")
	f.grant(team, false, "", "")
	notFound("a team record", as(f.u1), team)
	ungranted := f.complete(f.peerA, "public")
	notFound("no grant", as(f.u1), ungranted)
	// A grant from another peer for the same object does not count.
	f.grantFrom(f.peerX, ungranted)
	notFound("a grant from another peer", as(f.u1), ungranted)
	f.exec(`UPDATE federation_peers SET enabled = FALSE WHERE id = $1`, f.peerA.id)
	notFound("a disabled peer", as(f.u1), pub)
	f.exec(`UPDATE federation_peers SET enabled = TRUE WHERE id = $1`, f.peerA.id)
	f.revoke(pub, share)
	notFound("a revoked grant", as(f.u1), pub)
	// A withdrawn record: the detail's notice to who could view it.
	gone := f.complete(f.peerA, "public")
	f.grant(gone, false, "", "")
	f.withdraw(gone, nil)
	if resp, raw := f.preservation(as(f.u1), gone); func() bool {
		_, is := resp.(openapi.GetReceivedAssetPreservation410JSONResponse)
		return !is
	}() {
		t.Fatalf("withdrawn: %T %s", resp, raw)
	}
	notFound("withdrawn, anonymous", context.Background(), gone)
}

func (f *fx) exec(q string, args ...any) {
	f.t.Helper()
	if _, err := f.pool.Exec(context.Background(), q, args...); err != nil {
		f.t.Fatalf("%s: %v", q, err)
	}
}

// Each bounded list is the newest window of its history, with its own
// truncation flag: past the limit the oldest entries are left out, never
// the newest.
func TestPreservation_RecentWindowsWithTheirOwnTruncation(t *testing.T) {
	f := newFx(t)
	r := f.complete(f.peerA, "public")
	f.grant(r, false, "", "")
	const over = 1001
	// over reports, received one second apart; the newest is "g = over".
	f.exec(`INSERT INTO federation_received_asset_provenance
		(peer_id, activity_uri, actor_uri, published, published_seconds, published_nanos, origin_asset_uri, received_asset_id,
		 event_id, event_type, event_date_time, outcome, event, grant_id, received_at)
		SELECT $1, $2 || '/activities/w-' || g, $2 || '/users/alice', now(), 0, 0, $3, $4,
		       $3 || '/events/w-' || g, 'fixity-check', now() - make_interval(secs => $5 - g),
		       CASE WHEN g = $5 THEN 'warning' WHEN g = 1 THEN 'failure' ELSE 'success' END, '{}'::jsonb, gen_random_uuid(),
		       now() - make_interval(secs => $5 - g)
		  FROM generate_series(1, $5) AS g`, r.peer.id, r.peer.url, r.object, r.id, over)
	// Only a few checks here: that list is not truncated.
	for i := 0; i < 3; i++ {
		f.arrivalCheck(r, time.Now().Add(-time.Duration(i)*time.Hour))
	}
	resp, raw := f.preservation(as(f.u1), r)
	ok, is := resp.(openapi.GetReceivedAssetPreservation200JSONResponse)
	if !is {
		t.Fatalf("%T %.300s", resp, raw)
	}
	b := ok.Body
	if len(b.ReportedByOrigin) != 1000 || !b.ReportedByOriginTruncated {
		t.Fatalf("%d reports, truncated %v", len(b.ReportedByOrigin), b.ReportedByOriginTruncated)
	}
	if b.ReportedByOrigin[0].Outcome != "warning" {
		t.Fatalf("the newest report is not first: %+v", b.ReportedByOrigin[0])
	}
	for i, e := range b.ReportedByOrigin {
		if e.Outcome == "failure" {
			t.Fatalf("the oldest report is in the window at %d", i)
		}
		if i > 0 && e.ReceivedAt.After(b.ReportedByOrigin[i-1].ReceivedAt) {
			t.Fatalf("report %d is newer than the one before it", i)
		}
	}
	if len(b.CheckedHere.Events) != 3 || b.CheckedHere.EventsTruncated {
		t.Fatalf("%d checks, truncated %v", len(b.CheckedHere.Events), b.CheckedHere.EventsTruncated)
	}

	// The checks' window on its own: over checks, the newest first.
	s := f.complete(f.peerA, "public")
	f.grant(s, false, "", "")
	f.exec(`INSERT INTO federation_transfer_events
		(occurred_at, peer_id, peer_instance_url, received_asset_id, activity_uri, origin_asset_uri, version_uri,
		 version_number, sensitivity, file_position, file_role, object_hash, declared_media_type, event_type, outcome,
		 reason, expected_sha256, expected_size_bytes, observed_basis, observed_size_bytes, attempt, agent_name, record_state_after)
		SELECT now() - make_interval(secs => $5 - g), $1, $2, $3, 'a', $4, 'v', 1, 'public', 0, 'original', $6, 'image/png',
		       'fixity-check', 'failure', CASE WHEN g = $5 THEN 'length_mismatch' ELSE 'fixity_mismatch' END,
		       $6, 10, 'received_bytes', 9, g, 'agent', 'rejected'
		  FROM generate_series(1, $5) AS g`, s.peer.id, s.peer.url, s.id, s.object, over, s.hash)
	resp, raw = f.preservation(as(f.u1), s)
	ok, is = resp.(openapi.GetReceivedAssetPreservation200JSONResponse)
	if !is {
		t.Fatalf("%T %.300s", resp, raw)
	}
	b = ok.Body
	if len(b.CheckedHere.Events) != 1000 || !b.CheckedHere.EventsTruncated || len(b.ReportedByOrigin) != 0 || b.ReportedByOriginTruncated {
		t.Fatalf("%d checks (truncated %v), %d reports (truncated %v)", len(b.CheckedHere.Events), b.CheckedHere.EventsTruncated,
			len(b.ReportedByOrigin), b.ReportedByOriginTruncated)
	}
	if e := b.CheckedHere.Events[0]; e.Reason == nil || *e.Reason != "length_mismatch" {
		t.Fatalf("the newest check is not first: %+v", e)
	}
	last := b.CheckedHere.Events[len(b.CheckedHere.Events)-1].OccurredAt
	if !last.After(b.CheckedHere.Events[0].OccurredAt.Add(-1000 * time.Second)) {
		t.Fatalf("the window reaches back to %s", last)
	}
}
