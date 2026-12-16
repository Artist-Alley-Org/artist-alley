// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// #1577 (spec v1 §17.4, ADR 0101): the origin's own transfer record between
// two real servers. A uploads, seals, grants and announces an asset; B's
// worker fetches the original through A's signed CAS route and verifies it.
// A keeps exactly one transfer event for that completed GET, with the facts
// of A's decision, and the obligation to tell B about it; B's own ingestion
// and fixity record is B's, unchanged by it. (HEAD, refusals and short copies
// record nothing: cas/transfer_test.go. Sending the event:
// asset_provenance_sender_gate_test.go.)
//
// Test-only, labelled where installed: the TEST-ONLY ADVERTISEMENT of
// archival-1 and original-transfer-1 (archivalGate, newCASGate) before the
// real handshake.

package twostack_test

import (
	"context"
	"testing"
	"time"
)

func TestTwoStack_AssetTransferIsRecordedByTheOrigin(t *testing.T) {
	g := archivalGate(t)
	g.runWorkers(g.a)
	g.runWorkers(g.b)
	ctx := context.Background()
	before := time.Now().Add(-time.Second)
	o, share, _, id := g.importedOnB()

	// A: one event for the completed original GET, with its decision's facts.
	var (
		n                       int
		peerID, shareID, signer string
		owner, size, sent       int64
		hash, class, kind       string
		actor                   *string
		started, completed      time.Time
	)
	if err := g.a.pool.QueryRow(ctx, `SELECT count(*) OVER (), peer_id::text, share_id::text, signer_key_id, requester_actor_uri, owner_user_ref,
	        object_hash, byte_class, event_type, size_bytes, bytes_sent, started_at, completed_at
	   FROM federation_origin_transfer_events WHERE asset_id = $1`, o.asset).Scan(&n, &peerID, &shareID, &signer, &actor, &owner,
		&hash, &class, &kind, &size, &sent, &started, &completed); err != nil {
		t.Fatalf("A's transfer event: %v", err)
	}
	if n != 1 || peerID != g.peerBonA.String() || shareID != share || owner != g.a.admin || hash != o.hash || class != "original" ||
		kind != "transfer" || size != int64(len(o.body)) || sent != size || started.Before(before) || completed.Before(started) {
		t.Fatalf("A's event: n %d peer %s share %s owner %d hash %s class %s %s size %d sent %d", n, peerID, shareID, owner, hash, class, kind, size, sent)
	}
	if signer != g.b.url+"/federation/instance#main-key" || actor != nil {
		t.Fatalf("A's event signer %s actor %v, want B's instance key", signer, actor)
	}

	// B: its own record of the same bytes, apart from A's, unchanged by it.
	ledger := g.ledgerOnB(id)
	var fixity bool
	for _, e := range ledger {
		if e == "fixity-check/success/" {
			fixity = true
		}
	}
	if !fixity {
		t.Fatalf("B's own ledger %v has no successful fixity check", ledger)
	}
	if n := g.countOnB(`SELECT count(*) FROM federation_received_asset_files WHERE received_asset_id = $1::uuid AND role = 'original' AND state = 'verified'`, id); n != 1 {
		t.Fatalf("B's verified original: %d", n)
	}
	if n := g.countOnB(`SELECT count(*) FROM federation_origin_transfer_events WHERE asset_id = $1`, o.asset); n != 0 {
		t.Fatalf("B, the receiver, kept %d origin events about A's asset", n)
	}
	// A wrote the obligation to tell B with the event; sending it is
	// asset_provenance_sender_gate_test.go's.
	var obligations int
	if err := g.a.pool.QueryRow(ctx, `SELECT count(*) FROM federation_origin_provenance_work w
		JOIN federation_origin_transfer_events e ON e.id = w.transfer_event_id WHERE e.asset_id = $1`, o.asset).Scan(&obligations); err != nil || obligations != 1 {
		t.Fatalf("A's obligations for the event: %d (%v)", obligations, err)
	}
}
