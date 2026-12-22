// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// #1577 (spec v1 §17.4, ADR 0101): the origin's aa:Provenance of a completed
// transfer, between two real servers, end to end through production code
// only. A uploads, seals, grants and announces an asset; B's worker fetches
// the original through A's signed CAS route; A records the transfer event and
// its obligation together, A's provenance runner records one aa:Provenance,
// A's dispatcher and delivery worker send it signed to B alone, and B keeps it
// as A's claim about its exact record, beside (never changing) what B
// observed itself.
//
// Test-only, labelled where installed: the TEST-ONLY ADVERTISEMENT of
// archival-1 and original-transfer-1 (archivalGate, newCASGate) before the
// real handshake. Test-held scheduling, below: one obligation is written
// through the production store with its retry time held back in the same
// transaction, so a grant can be revoked before it is decided; and one
// delivered outbox row is queued again, as a transport retry is.

package twostack_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/cas"
)

// eventually waits, up to within, for cond to hold.
func (g *casGate) eventually(what string, within time.Duration, cond func() bool) {
	g.t.Helper()
	deadline := time.Now().Add(within)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	g.t.Fatalf("never: %s", what)
}

// observedOnB is B's record's files and its ledger, as text, for comparison.
func (g *casGate) observedOnB(recordID string) (files string, ledger []string) {
	g.t.Helper()
	if err := g.b.pool.QueryRow(context.Background(), `SELECT COALESCE(string_agg(role || ':' || object_hash || ':' || state, ',' ORDER BY "position"), '')
		FROM federation_received_asset_files WHERE received_asset_id = $1::uuid`, recordID).Scan(&files); err != nil {
		g.t.Fatal(err)
	}
	return files, g.ledgerOnB(recordID)
}

func TestTwoStack_AssetProvenanceIsSentByTheOrigin(t *testing.T) {
	g := archivalGate(t)
	g.runWorkers(g.a)
	g.runWorkers(g.b)
	ctx := context.Background()
	o, share, ann, recordID := g.importedOnB()
	files, ledger := g.observedOnB(recordID)
	if !strings.Contains(","+files+",", ",original:"+o.hash+":verified,") {
		t.Fatalf("B's record files %q: no verified original", files)
	}

	// A: the transfer event, decided once into one aa:Provenance.
	var event uuid.UUID
	if err := g.a.pool.QueryRow(ctx, `SELECT id FROM federation_origin_transfer_events WHERE asset_id = $1`, o.asset).Scan(&event); err != nil {
		t.Fatalf("A's transfer event: %v", err)
	}
	var activity uuid.UUID
	g.eventually("A records the aa:Provenance", 60*time.Second, func() bool {
		var state string
		var id *uuid.UUID
		err := g.a.pool.QueryRow(ctx, `SELECT state, activity_id FROM federation_origin_provenance_work WHERE transfer_event_id = $1`, event).Scan(&state, &id)
		if err == nil && state == "recorded" && id != nil {
			activity = *id
			return true
		}
		if err == nil && state == "declined" {
			t.Fatalf("A declined the obligation")
		}
		return false
	})
	var actorURI, announcedActor, username string
	if err := g.a.pool.QueryRow(ctx, `SELECT username FROM "user" WHERE ref = $1`, g.a.admin).Scan(&username); err != nil {
		t.Fatal(err)
	}
	if err := g.a.pool.QueryRow(ctx, `SELECT p.actor_uri, n.actor_uri FROM activities p, activities n
		WHERE p.id = $1 AND p.activity_type = 'aa:Provenance' AND n.activity_uri = $2`, activity, ann).Scan(&actorURI, &announcedActor); err != nil {
		t.Fatal(err)
	}
	if actorURI != announcedActor || actorURI != g.a.url+"/users/"+username {
		t.Fatalf("aa:Provenance by %s, announcement by %s", actorURI, announcedActor)
	}

	// A sends it to B alone.
	var rowID string
	g.eventually("A delivers it to B", 60*time.Second, func() bool {
		var n int
		var status string
		err := g.a.pool.QueryRow(ctx, `SELECT count(*) OVER (), id::text, status FROM federation_outbox WHERE activity_id = $1`, activity).Scan(&n, &rowID, &status)
		if err == nil && n != 1 {
			t.Fatalf("%d outbox rows for one aa:Provenance", n)
		}
		return err == nil && status == "sent"
	})
	var to uuid.UUID
	if err := g.a.pool.QueryRow(ctx, `SELECT peer_id FROM federation_outbox WHERE id = $1::uuid`, rowID).Scan(&to); err != nil || to != g.peerBonA {
		t.Fatalf("sent to %s (%v), want B", to, err)
	}

	// B keeps it as A's claim about its exact record.
	claim := func() (n int, rec, eventType, outcome, hash, actor, eventID string, version *string) {
		g.t.Helper()
		err := g.b.pool.QueryRow(ctx, `SELECT count(*) OVER (), received_asset_id::text, event_type, outcome, content_hash, actor_uri,
		        event->>'id', version_uri
		   FROM federation_received_asset_provenance WHERE origin_asset_uri = $1`, g.a.url+"/assets/"+o.asset.String()).
			Scan(&n, &rec, &eventType, &outcome, &hash, &actor, &eventID, &version)
		if errors.Is(err, pgx.ErrNoRows) {
			return 0, "", "", "", "", "", "", nil
		}
		if err != nil {
			g.t.Fatal(err)
		}
		return
	}
	g.eventually("B keeps the claim", 60*time.Second, func() bool { n, _, _, _, _, _, _, _ := claim(); return n == 1 })
	n, rec, eventType, outcome, hash, actor, eventID, version := claim()
	if n != 1 || rec != recordID || eventType != "transfer" || outcome != "success" || hash != o.hash || actor != actorURI ||
		eventID != g.a.url+"/assets/"+o.asset.String()+"/events/"+event.String() || version != nil {
		t.Fatalf("B's claim: %d %s %s %s %s %s %s %v", n, rec, eventType, outcome, hash, actor, eventID, version)
	}
	// What B observed itself is unchanged by the claim.
	if f2, l2 := g.observedOnB(recordID); f2 != files || len(l2) != len(ledger) {
		t.Fatalf("B's own record changed: %q %v, was %q %v", f2, l2, files, ledger)
	} else {
		for i := range ledger {
			if l2[i] != ledger[i] {
				t.Fatalf("B's ledger changed: %v, was %v", l2, ledger)
			}
		}
	}

	// A transport retry of the same activity: B keeps one claim, A one event.
	if _, err := g.a.pool.Exec(ctx, `UPDATE federation_outbox SET status = 'queued', sent_at = NULL, next_attempt_at = now() WHERE id = $1::uuid`, rowID); err != nil {
		t.Fatal(err)
	}
	g.outboxStatusOnA(rowID, "sent")
	if n, _, _, _, _, _, _, _ := claim(); n != 1 {
		t.Fatalf("after the retry B holds %d claims", n)
	}
	var acts int
	if err := g.a.pool.QueryRow(ctx, `SELECT count(*) FROM activities WHERE activity_type = 'aa:Provenance' AND payload->>'transfer_event_id' = $1`,
		event.String()).Scan(&acts); err != nil || acts != 1 {
		t.Fatalf("A recorded %d aa:Provenance for one event (%v)", acts, err)
	}

	// A grant lost before an obligation is decided: no aa:Provenance, the
	// event stays local evidence, and B gets nothing more.
	var held uuid.UUID
	err := pgx.BeginFunc(ctx, g.a.pool, func(tx pgx.Tx) error {
		now := time.Now()
		id, err := cas.OriginTransferEvents{DB: tx}.RecordOriginTransfer(ctx, cas.OriginTransfer{AssetID: o.asset, OwnerUserRef: g.a.admin,
			PeerID: g.peerBonA, ShareID: uuid.MustParse(share), SignerKeyID: g.b.url + "/federation/instance#main-key",
			ByteClass: cas.ClassOriginal, SHA256: o.hash, Size: int64(len(o.body)), BytesSent: int64(len(o.body)), StartedAt: now, CompletedAt: now})
		if err != nil {
			return err
		}
		held = id
		_, err = tx.Exec(ctx, `UPDATE federation_origin_provenance_work SET next_attempt_at = now() + interval '1 hour' WHERE transfer_event_id = $1`, id)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	g.revoke(share)
	if _, err := g.a.pool.Exec(ctx, `UPDATE federation_origin_provenance_work SET next_attempt_at = now() WHERE transfer_event_id = $1`, held); err != nil {
		t.Fatal(err)
	}
	var reason string
	g.eventually("A declines the held obligation", 60*time.Second, func() bool {
		var state string
		var r *string
		if err := g.a.pool.QueryRow(ctx, `SELECT state, reason FROM federation_origin_provenance_work WHERE transfer_event_id = $1`, held).Scan(&state, &r); err != nil {
			t.Fatal(err)
		}
		if r != nil {
			reason = *r
		}
		return state == "declined"
	})
	if reason != "share_ended" {
		t.Fatalf("declined %q, want share_ended", reason)
	}
	if err := g.a.pool.QueryRow(ctx, `SELECT count(*) FROM activities WHERE activity_type = 'aa:Provenance' AND payload->>'transfer_event_id' = $1`,
		held.String()).Scan(&acts); err != nil || acts != 0 {
		t.Fatalf("A recorded %d aa:Provenance after the revocation (%v)", acts, err)
	}
	time.Sleep(2 * time.Second)
	if n, _, _, _, _, _, _, _ := claim(); n != 1 {
		t.Fatalf("B holds %d claims after the revocation", n)
	}
}

// provenanceSettled waits until A's sender is done with o: every transfer
// event's obligation decided, and each aa:Provenance recorded for one sent
// and kept by B as a claim. A test counting B's claims about o starts after.
func (g *casGate) provenanceSettled(o original) {
	g.t.Helper()
	ctx := context.Background()
	g.eventually("A's provenance sender settles", 60*time.Second, func() bool {
		var pending, unsent int
		if err := g.a.pool.QueryRow(ctx, `SELECT
		    count(*) FILTER (WHERE w.state = 'pending'),
		    count(*) FILTER (WHERE w.state = 'recorded' AND NOT EXISTS (
		        SELECT 1 FROM federation_outbox ob WHERE ob.activity_id = w.activity_id AND ob.status = 'sent'))
		  FROM federation_origin_provenance_work w
		  JOIN federation_origin_transfer_events e ON e.id = w.transfer_event_id WHERE e.asset_id = $1`, o.asset).Scan(&pending, &unsent); err != nil {
			g.t.Fatal(err)
		}
		if pending > 0 || unsent > 0 {
			return false
		}
		var missing int
		rows, err := g.a.pool.Query(ctx, `SELECT a.activity_uri FROM federation_origin_provenance_work w
		  JOIN federation_origin_transfer_events e ON e.id = w.transfer_event_id
		  JOIN activities a ON a.id = w.activity_id WHERE e.asset_id = $1`, o.asset)
		if err != nil {
			g.t.Fatal(err)
		}
		var uris []string
		for rows.Next() {
			var u string
			if err := rows.Scan(&u); err != nil {
				g.t.Fatal(err)
			}
			uris = append(uris, u)
		}
		rows.Close()
		for _, u := range uris {
			if g.countOnB(`SELECT count(*) FROM federation_received_asset_provenance WHERE peer_id = $1 AND activity_uri = $2`, g.peerAonB, u) != 1 {
				missing++
			}
		}
		return missing == 0
	})
}
