// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// #1577 (spec v1 §17.4, ADR 0101): a peer's aa:Provenance kept as that
// peer's claim about the exact received record (provenance.go).

package assetingest_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/assetingest"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/casfetch"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/peer"
)

// event is an aa:event about a's version 1 and its first original.
func (f *fx) event(a *asset) map[string]any {
	return map[string]any{
		"id": f.origin.srv.URL + "/events/" + uuid.NewString(), "eventType": "fixity-check",
		"dateTime": "2026-12-16T10:05:00.123456789Z", "outcome": "success",
		"object": map[string]any{"asset": a.uri, "version": f.version(a), "contentUri": "cas://" + a.hash[0]},
		"agents": []map[string]any{{"role": "executing-program", "software": map[string]string{"name": "artist-alley", "version": "0.12.0"}}},
	}
}

// provenanceOf is the origin's aa:Provenance carrying ev about a.
func (f *fx) provenanceOf(a *asset, ev map[string]any) *federation.Envelope {
	f.t.Helper()
	raw, err := json.Marshal(ev)
	if err != nil {
		f.t.Fatal(err)
	}
	return &federation.Envelope{
		Context: federation.ContextV1, Type: federation.ActivityAAProvenance,
		ID: f.origin.srv.URL + "/activities/" + uuid.NewString(), Actor: f.origin.srv.URL + "/users/alice",
		Published: time.Now().UTC().Truncate(time.Microsecond), Object: a.uri,
		Extra: map[string]json.RawMessage{federation.MemberArchivalEvent: raw},
	}
}

func (f *fx) applyProvenance(e *federation.Envelope) (assetingest.ProvenanceClaim, error) {
	return f.ingest.ApplyProvenance(context.Background(), assetingest.Announcement{PeerID: f.peerID, Envelope: e, Signer: f.signer})
}

// claims is the number of claims kept about assetURI.
func (f *fx) claims(assetURI string) int {
	return f.count(`SELECT count(*) FROM federation_received_asset_provenance WHERE origin_asset_uri = $1`, assetURI)
}

// imported receives a's version 1 under a live grant, complete.
func (f *fx) imported(a *asset) uuid.UUID {
	f.t.Helper()
	f.grant(f.peerID, a.uri, nil)
	in, err := f.receive(f.envelope(a, a.member(f.version(a), 1, "public")))
	if err != nil || in.State != assetingest.StateComplete {
		f.t.Fatalf("import: %+v %v", in, err)
	}
	return in.RecordID
}

// observed is everything this instance observed itself about a record:
// its state, its files and its ledger, the pins of its originals and the
// grants of its peer.
func (f *fx) observed(id uuid.UUID, a *asset) string {
	f.t.Helper()
	var s string
	if err := f.pool.QueryRow(context.Background(), `SELECT concat_ws(' | ',
	    (SELECT state || coalesce(reason, '') || authorizing_grant_id::text FROM federation_received_assets WHERE id = $1),
	    (SELECT string_agg(position::text || role || state || coalesce(verified_at::text, ''), ',' ORDER BY position)
	       FROM federation_received_asset_files WHERE received_asset_id = $1),
	    (SELECT count(*)::text || coalesce(max(occurred_at)::text, '') FROM federation_transfer_events WHERE received_asset_id = $1),
	    (SELECT count(*)::text FROM storage_pins WHERE object_hash = ANY($2)),
	    (SELECT string_agg(id::text || state, ',' ORDER BY id) FROM federation_inbound_grants WHERE peer_id = $3))`,
		id, a.hash, f.peerID).Scan(&s); err != nil {
		f.t.Fatal(err)
	}
	return s
}

func TestProvenance_ClaimKeptApartFromLocalResults(t *testing.T) {
	f := newFx(t)
	ctx := context.Background()
	a := f.newAsset(2)
	rec := f.imported(a)
	before := f.observed(rec, a)

	// A peer's fixity failure about a file this instance verified itself:
	// kept as the peer's claim, the local verification untouched.
	ev := f.event(a)
	ev["outcome"], ev["outcomeDetail"] = "failure", "checksum differs on the origin's replica"
	ev["object"].(map[string]any)["contentUri"] = "cas://" + a.hash[1]
	ev["agents"] = append(ev["agents"].([]map[string]any), map[string]any{"role": "implementer", "actor": "https://elsewhere.example/users/eve"})
	e := f.provenanceOf(a, ev)
	c, err := f.applyProvenance(e)
	if err != nil || c.Duplicate || c.RecordID != rec || c.ClaimID == uuid.Nil {
		t.Fatalf("apply: %+v %v", c, err)
	}
	var (
		recordID, grantID                    uuid.UUID
		version, hash                        *string
		pos                                  *int32
		evType, outcome, evID, actor, stored string
		at                                   time.Time
	)
	if err := f.pool.QueryRow(ctx, `SELECT received_asset_id, grant_id, version_uri, content_hash, file_position, event_type, outcome,
	        event_id, actor_uri, event_date_time, event::text
	   FROM federation_received_asset_provenance WHERE id = $1`, c.ClaimID).Scan(&recordID, &grantID, &version, &hash, &pos,
		&evType, &outcome, &evID, &actor, &at, &stored); err != nil {
		t.Fatal(err)
	}
	if recordID != rec || version == nil || *version != f.version(a) || hash == nil || *hash != a.hash[1] || pos == nil || *pos != 1 ||
		evType != "fixity-check" || outcome != "failure" || evID != ev["id"] || actor != e.Actor || grantID == uuid.Nil {
		t.Fatalf("kept claim: record %s grant %s version %v hash %v pos %v %s %s %s %s", recordID, grantID, version, hash, pos, evType, outcome, evID, actor)
	}
	if want, _ := time.Parse(time.RFC3339Nano, "2026-12-16T10:05:00.123456789Z"); !at.Equal(want.Truncate(time.Microsecond)) {
		t.Errorf("event time %s", at)
	}
	if !strings.Contains(stored, "elsewhere.example") || !strings.Contains(stored, "outcomeDetail") {
		t.Errorf("the event is not kept as received: %s", stored)
	}
	if after := f.observed(rec, a); after != before {
		t.Fatalf("the claim changed what this instance observed:\nbefore %s\nafter  %s", before, after)
	}
	// Immutable.
	if _, err := f.pool.Exec(ctx, `UPDATE federation_received_asset_provenance SET outcome = 'success' WHERE id = $1`, c.ClaimID); err == nil ||
		!strings.Contains(err.Error(), "immutable") {
		t.Fatalf("an UPDATE of a claim: %v", err)
	}

	// Optional fields absent: no version and no content URI associate the
	// claim with the asset's current complete record and no file.
	bare := f.event(a)
	delete(bare, "detail")
	bare["object"] = map[string]any{"asset": a.uri}
	bare["eventType"], bare["outcome"] = "transfer", "warning"
	c2, err := f.applyProvenance(f.provenanceOf(a, bare))
	if err != nil || c2.RecordID != rec {
		t.Fatalf("bare claim: %+v %v", c2, err)
	}
	var v2, h2 *string
	var p2 *int32
	if err := f.pool.QueryRow(ctx, `SELECT version_uri, content_hash, file_position FROM federation_received_asset_provenance WHERE id = $1`,
		c2.ClaimID).Scan(&v2, &h2, &p2); err != nil || v2 != nil || h2 != nil || p2 != nil {
		t.Fatalf("bare claim columns: %v %v %v %v", v2, h2, p2, err)
	}
	if n := f.claims(a.uri); n != 2 {
		t.Fatalf("%d claims, want 2", n)
	}
	if after := f.observed(rec, a); after != before {
		t.Fatalf("the second claim changed what this instance observed: %s", after)
	}
}

func TestProvenance_ReplayAndIDConflicts(t *testing.T) {
	f := newFx(t)
	ctx := context.Background()
	a := f.newAsset(1)
	f.imported(a)
	e := f.provenanceOf(a, f.event(a))
	first, err := f.applyProvenance(e)
	if err != nil {
		t.Fatal(err)
	}
	var kept string
	if err := f.pool.QueryRow(ctx, `SELECT event::text FROM federation_received_asset_provenance WHERE id = $1`, first.ClaimID).Scan(&kept); err != nil {
		t.Fatal(err)
	}
	// The exact redelivery: a duplicate, nothing more kept.
	again, err := f.applyProvenance(e)
	if err != nil || !again.Duplicate || again.ClaimID != first.ClaimID || again.RecordID != first.RecordID {
		t.Fatalf("redelivery: %+v %v", again, err)
	}
	// The same activity id with another event: refused, the first kept.
	other := f.event(a)
	other["outcome"] = "failure"
	changed := f.provenanceOf(a, other)
	changed.ID = e.ID
	_, err = f.applyProvenance(changed)
	wantReason(t, err, assetingest.ReasonActivityConflict)
	// Another activity reusing the kept event id: refused.
	var ev map[string]any
	_ = json.Unmarshal(e.Extra[federation.MemberArchivalEvent], &ev)
	ev["outcome"] = "warning"
	reused := f.provenanceOf(a, ev)
	_, err = f.applyProvenance(reused)
	wantReason(t, err, assetingest.ReasonActivityConflict)
	// An activity id already kept as an announcement: refused.
	var ann string
	if err := f.pool.QueryRow(ctx, `SELECT activity_uri FROM federation_received_assets WHERE origin_asset_uri = $1`, a.uri).Scan(&ann); err != nil {
		t.Fatal(err)
	}
	asAnn := f.provenanceOf(a, f.event(a))
	asAnn.ID = ann
	_, err = f.applyProvenance(asAnn)
	wantReason(t, err, assetingest.ReasonActivityConflict)

	if n := f.claims(a.uri); n != 1 {
		t.Fatalf("%d claims, want 1", n)
	}
	var now string
	if err := f.pool.QueryRow(ctx, `SELECT event::text FROM federation_received_asset_provenance WHERE id = $1`, first.ClaimID).Scan(&now); err != nil || now != kept {
		t.Fatalf("the accepted claim changed: %s (%v)", now, err)
	}
}

// refusedOpaquely: err is the one policy refusal, with nothing about which
// check failed.
func refusedOpaquely(t *testing.T, name string, err error) {
	t.Helper()
	if assetingest.ReasonOf(err) != assetingest.ReasonProvenanceRefused || assetingest.Retryable(err) {
		t.Errorf("%s: %v, want a terminal %s", name, err, assetingest.ReasonProvenanceRefused)
		return
	}
	var e *assetingest.Error
	if errors.As(err, &e) && e.Err != nil && e.Err.Error() != "the claim matches no received record held under a live grant" {
		t.Errorf("%s: the refusal says why: %v", name, e.Err)
	}
}

func TestProvenance_MismatchesAreRefusedOpaquely(t *testing.T) {
	f := newFx(t)
	a, b := f.newAsset(1), f.newAsset(1)
	f.imported(a)
	f.imported(b)

	// Another asset's version, same peer.
	ev := f.event(a)
	ev["object"].(map[string]any)["version"] = f.version(b)
	delete(ev["object"].(map[string]any), "contentUri")
	_, err := f.applyProvenance(f.provenanceOf(a, ev))
	refusedOpaquely(t, "another asset's version", err)
	// A version on another origin (another peer's), never announced here.
	ev = f.event(a)
	ev["object"].(map[string]any)["version"] = "https://elsewhere.example/assets/" + a.id.String() + "/versions/1"
	_, err = f.applyProvenance(f.provenanceOf(a, ev))
	refusedOpaquely(t, "a version on another origin", err)
	// Bytes that are not in the version's file set (they are b's).
	ev = f.event(a)
	ev["object"].(map[string]any)["contentUri"] = "cas://" + b.hash[0]
	_, err = f.applyProvenance(f.provenanceOf(a, ev))
	refusedOpaquely(t, "bytes of another version", err)

	// The actor and asset of another origin than the sending peer's.
	foreign := f.provenanceOf(a, f.event(a))
	foreign.Actor = "https://elsewhere.example/users/mallory"
	_, err = f.applyProvenance(foreign)
	wantReason(t, err, casfetch.ReasonForeignOrigin)

	// No live grant: revoked.
	c := f.newAsset(1)
	share := f.grant(f.peerID, c.uri, nil)
	if in, err := f.receive(f.envelope(c, c.member(f.version(c), 1, "public"))); err != nil || in.State != assetingest.StateComplete {
		t.Fatalf("import c: %+v %v", in, err)
	}
	f.revoke(f.peerID, c.uri, share)
	_, err = f.applyProvenance(f.provenanceOf(c, f.event(c)))
	refusedOpaquely(t, "after the grant was revoked", err)

	// Withdrawn by its origin: refused, nothing resurrected.
	if _, err := f.withdraw(f.deleteOf(b, f.tombstone(b, ""))); err != nil {
		t.Fatal(err)
	}
	_, err = f.applyProvenance(f.provenanceOf(b, f.event(b)))
	refusedOpaquely(t, "after the withdrawal", err)
	if n := f.count(`SELECT count(*) FROM federation_received_assets WHERE origin_asset_uri = $1 AND state = 'withdrawn'`, b.uri); n != 1 {
		t.Errorf("the withdrawn record: %d", n)
	}

	for _, x := range []*asset{a, b, c} {
		if n := f.claims(x.uri); n != 0 {
			t.Errorf("%d claims kept about %s", n, x.uri)
		}
	}
}

func TestProvenance_AwaitsItsRecord(t *testing.T) {
	f := newFx(t)
	a := f.newAsset(1)
	e := f.provenanceOf(a, f.event(a))
	// Before the announcement: retryable, nothing kept.
	_, err := f.applyProvenance(e)
	if assetingest.ReasonOf(err) != assetingest.ReasonAwaitingRecord || !assetingest.Retryable(err) {
		t.Fatalf("before the announcement: %v", err)
	}
	// Without a version, the same.
	bare := f.event(a)
	bare["object"] = map[string]any{"asset": a.uri}
	eb := f.provenanceOf(a, bare)
	if _, err := f.applyProvenance(eb); assetingest.ReasonOf(err) != assetingest.ReasonAwaitingRecord || !assetingest.Retryable(err) {
		t.Fatalf("bare before the announcement: %v", err)
	}
	// A pending record (announced by alice): a claim by its own author
	// waits, with an explicit and an omitted version; a claim by another
	// authenticated actor of the same peer is refused now, opaquely, not
	// queued until the record completes. Nothing is kept either way.
	p := f.newAsset(1)
	f.addPending(p)
	pbare := func() map[string]any {
		ev := f.event(p)
		ev["object"] = map[string]any{"asset": p.uri}
		return ev
	}
	for name, ev := range map[string]map[string]any{"explicit version": f.event(p), "omitted version": pbare()} {
		e := f.provenanceOf(p, ev)
		if _, err := f.applyProvenance(e); assetingest.ReasonOf(err) != assetingest.ReasonAwaitingRecord || !assetingest.Retryable(err) {
			t.Fatalf("pending record, %s, its author: %v", name, err)
		}
		other := f.provenanceOf(p, ev)
		other.Actor = f.origin.srv.URL + "/users/bob"
		_, err := f.applyProvenance(other)
		refusedOpaquely(t, "pending record, "+name+", another actor", err)
	}
	if n := f.claims(a.uri) + f.claims(p.uri); n != 0 {
		t.Fatalf("%d claims kept while waiting", n)
	}
	// Once held, the same deliveries are kept.
	rec := f.imported(a)
	for _, x := range []*federation.Envelope{e, eb} {
		if c, err := f.applyProvenance(x); err != nil || c.RecordID != rec {
			t.Fatalf("after the import: %+v %v", c, err)
		}
	}
}

func TestProvenance_PeerAndProfile(t *testing.T) {
	f := newFx(t)
	ctx := context.Background()
	a := f.newAsset(1)
	f.imported(a)
	e := f.provenanceOf(a, f.event(a))
	if _, err := f.pool.Exec(ctx, `UPDATE federation_peers SET capabilities = '["share-lifecycle-1", "archival-1"]'::jsonb WHERE id = $1`, f.peerID); err != nil {
		t.Fatal(err)
	}
	_, err := f.applyProvenance(e)
	wantReason(t, err, casfetch.ReasonProfile)
	if _, err := f.pool.Exec(ctx, `UPDATE federation_peers SET capabilities = $2::jsonb, enabled = FALSE WHERE id = $1`, f.peerID, bothProfiles); err != nil {
		t.Fatal(err)
	}
	_, err = f.applyProvenance(e)
	wantReason(t, err, casfetch.ReasonPeerUnavailable)
	if _, err := f.pool.Exec(ctx, `UPDATE federation_peers SET enabled = TRUE WHERE id = $1`, f.peerID); err != nil {
		t.Fatal(err)
	}
	if n := f.claims(a.uri); n != 0 {
		t.Fatalf("%d claims kept", n)
	}
	if _, err := f.applyProvenance(e); err != nil {
		t.Fatalf("restored peer: %v", err)
	}
}

// TestProvenance_BoundToTheRecordsActor: a claim is bound to the actor the
// exact received record was announced by. Another authenticated actor of
// the same peer gets the same opaque refusal as any other mismatch, with an
// explicit version and without one.
func TestProvenance_BoundToTheRecordsActor(t *testing.T) {
	f := newFx(t)
	a := f.newAsset(1)
	rec := f.imported(a)
	before := f.observed(rec, a)
	for name, ev := range map[string]map[string]any{
		"explicit version": f.event(a),
		"omitted version":  {"id": f.origin.srv.URL + "/events/" + uuid.NewString(), "eventType": "transfer", "dateTime": "2026-12-16T10:00:00Z", "outcome": "success", "object": map[string]any{"asset": a.uri}, "agents": []map[string]any{{"role": "executing-program", "software": map[string]string{"name": "artist-alley", "version": "0.12.0"}}}},
	} {
		e := f.provenanceOf(a, ev)
		e.Actor = f.origin.srv.URL + "/users/bob" // the same peer's origin, another actor
		_, err := f.applyProvenance(e)
		refusedOpaquely(t, name+" by another actor", err)
		e.Actor = f.origin.srv.URL + "/users/alice"
		if c, err := f.applyProvenance(e); err != nil || c.RecordID != rec {
			t.Fatalf("%s by the record's actor: %+v %v", name, c, err)
		}
	}
	if after := f.observed(rec, a); after != before {
		t.Fatalf("observations changed: %s", after)
	}
}

// TestProvenance_PublishedIsComparedExactly: the signed published time is
// kept and compared to the nanosecond. A delivery of the same id whose
// published differs only below the microsecond is another payload, refused;
// the exact replay stays a no-op.
func TestProvenance_PublishedIsComparedExactly(t *testing.T) {
	f := newFx(t)
	ctx := context.Background()
	a := f.newAsset(1)
	f.imported(a)
	e := f.provenanceOf(a, f.event(a))
	e.Published = time.Date(2026, 12, 16, 10, 0, 0, 123456789, time.UTC)
	first, err := f.applyProvenance(e)
	if err != nil {
		t.Fatal(err)
	}
	var secs int64
	var nanos int32
	var micro time.Time
	if err := f.pool.QueryRow(ctx, `SELECT published_seconds, published_nanos, published FROM federation_received_asset_provenance WHERE id = $1`,
		first.ClaimID).Scan(&secs, &nanos, &micro); err != nil || secs != e.Published.Unix() || nanos != 123456789 ||
		!micro.Equal(e.Published.Truncate(time.Microsecond)) {
		t.Fatalf("kept published %d.%09d (%s), %v", secs, nanos, micro, err)
	}
	if again, err := f.applyProvenance(e); err != nil || !again.Duplicate || again.ClaimID != first.ClaimID {
		t.Fatalf("exact replay: %+v %v", again, err)
	}
	near := *e
	near.Published = time.Date(2026, 12, 16, 10, 0, 0, 123456790, time.UTC) // the same microsecond
	_, err = f.applyProvenance(&near)
	wantReason(t, err, assetingest.ReasonActivityConflict)
	if n := f.claims(a.uri); n != 1 {
		t.Fatalf("%d claims", n)
	}
}

// TestProvenance_SameBytesInTwoRoles: one version listing the same bytes as
// its original and as a preservation entry. A claim about those bytes is
// kept with the record and the hash and no file position; a claim about
// bytes the version holds once keeps its position; B's own observations are
// unchanged; the database refuses a kept position that does not hold the
// hash.
func TestProvenance_SameBytesInTwoRoles(t *testing.T) {
	f := newFx(t)
	ctx := context.Background()
	a := f.newAsset(2)
	a.files = append(a.files, fileEntry("preservation", a.hash[0], 32<<10, ""))
	rec := f.imported(a)
	if n := f.count(`SELECT count(*) FROM federation_received_asset_files WHERE received_asset_id = $1 AND object_hash = $2`, rec, a.hash[0]); n != 2 {
		t.Fatalf("the shared bytes are listed %d times, want 2", n)
	}
	before := f.observed(rec, a)
	c, err := f.applyProvenance(f.provenanceOf(a, f.event(a))) // contentUri: a.hash[0]
	if err != nil || c.RecordID != rec {
		t.Fatalf("apply: %+v %v", c, err)
	}
	var hash *string
	var pos *int32
	if err := f.pool.QueryRow(ctx, `SELECT content_hash, file_position FROM federation_received_asset_provenance WHERE id = $1`, c.ClaimID).Scan(&hash, &pos); err != nil ||
		hash == nil || *hash != a.hash[0] || pos != nil {
		t.Fatalf("shared bytes: hash %v position %v (%v), want the hash and no position", hash, pos, err)
	}
	ev := f.event(a)
	ev["object"].(map[string]any)["contentUri"] = "cas://" + a.hash[1]
	c1, err := f.applyProvenance(f.provenanceOf(a, ev))
	if err != nil {
		t.Fatal(err)
	}
	if err := f.pool.QueryRow(ctx, `SELECT file_position FROM federation_received_asset_provenance WHERE id = $1`, c1.ClaimID).Scan(&pos); err != nil || pos == nil || *pos != 1 {
		t.Fatalf("unique bytes: position %v (%v), want 1", pos, err)
	}
	if after := f.observed(rec, a); after != before {
		t.Fatalf("observations changed:\nbefore %s\nafter  %s", before, after)
	}
	// The database keeps a position only where those bytes are.
	_, err = f.pool.Exec(ctx, `INSERT INTO federation_received_asset_provenance
		(peer_id, activity_uri, actor_uri, published, published_seconds, published_nanos, origin_asset_uri, received_asset_id,
		 content_hash, file_position, event_id, event_type, event_date_time, outcome, event, grant_id)
		VALUES ($1, $2, 'https://x.example/users/a', now(), 0, 0, $3, $4, $5, 0, $6, 'transfer', now(), 'success', '{}'::jsonb, gen_random_uuid())`,
		f.peerID, "https://x.example/activities/"+uuid.NewString(), a.uri, rec, a.hash[1], "https://x.example/events/"+uuid.NewString())
	if err == nil || !strings.Contains(err.Error(), "not that file") {
		t.Fatalf("a position without those bytes: %v", err)
	}
}

// failingPeers answers every lookup with err.
type failingPeers struct{ err error }

func (p failingPeers) ByID(context.Context, uuid.UUID) (casfetch.Peer, error) {
	return casfetch.Peer{}, p.err
}

// TestProvenance_PeerReadFailures: a peer that does not exist is refused;
// a failure to read it is retried, never a permanent denial.
func TestProvenance_PeerReadFailures(t *testing.T) {
	f := newFx(t)
	a := f.newAsset(1)
	e := f.provenanceOf(a, f.event(a))
	for name, c := range map[string]struct {
		err       error
		retryable bool
	}{
		"missing peer":     {fmt.Errorf("registry: %w", peer.ErrPeerNotFound), false},
		"no row":           {pgx.ErrNoRows, false},
		"database failure": {errors.New("conn closed"), true},
	} {
		svc := assetingest.New(assetingest.Deps{Pool: f.pool, Storage: f.svc, Peers: failingPeers{err: c.err}, Grants: f.grants, Fetcher: f.client})
		_, err := svc.ApplyProvenance(context.Background(), assetingest.Announcement{PeerID: f.peerID, Envelope: e, Signer: f.signer})
		if assetingest.Retryable(err) != c.retryable {
			t.Errorf("%s: %v, retryable %v want %v", name, err, assetingest.Retryable(err), c.retryable)
		}
		if !c.retryable && assetingest.ReasonOf(err) != casfetch.ReasonPeerUnavailable {
			t.Errorf("%s: reason %q", name, assetingest.ReasonOf(err))
		}
	}
	if n := f.claims(a.uri); n != 0 {
		t.Fatalf("%d claims", n)
	}
}
