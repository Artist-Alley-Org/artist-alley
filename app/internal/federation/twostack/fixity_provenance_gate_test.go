// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

package twostack_test

// #1776 (ADR 0110 §6, spec v1 §17.4): an origin's own fixity checks of an
// announced original, end to end on two real instances paired by the real
// handshake under the normal capability set (archival-1 and
// original-transfer-1; no new token). The source records each check
// through the sweep's own statement (storage InsertFixityEvent), whose
// trigger writes the obligation; its fixity runner, dispatcher and
// delivery worker send the aa:Provenance; the destination's inbox and
// receiver keep it as the peer's claim; a member reads the record's
// preservation history, with the claims and the destination's own checks
// kept apart.

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/storage"
)

// checkOnSrc records one fixity check of o's original on the source, at.
func (g *flowGate) checkOnSrc(o original, reason string, at time.Time) uuid.UUID {
	g.t.Helper()
	ctx := context.Background()
	run := uuid.New()
	if _, err := g.src.pool.Exec(ctx, `INSERT INTO storage_sweep_runs (id, kind) VALUES ($1, 'checksum_verify')`, run); err != nil {
		g.t.Fatal(err)
	}
	sha, size, other := "sha256", int64(len(o.body)), strings.Repeat("e", 64)
	p := storage.InsertFixityEventParams{OccurredAt: pgtype.Timestamptz{Time: at, Valid: true}, OutcomeReason: reason,
		ObjectHash: o.hash, VariantKey: "original", ObservedGeneration: 1, SweepRunID: pgtype.UUID{Bytes: run, Valid: true},
		AgentName: "artist-alley-fixity-sweep", AssetID: pgtype.UUID{Bytes: o.asset, Valid: true}}
	switch reason {
	case "digest_match":
		p.Outcome, p.Algorithm, p.ObservedSha256, p.ObservedSizeBytes, p.RecordedSha256, p.FixityStatus = "success", &sha, &o.hash, &size, &o.hash, "verified"
	case "checksum_mismatch":
		p.Outcome, p.Algorithm, p.ObservedSha256, p.ObservedSizeBytes, p.RecordedSha256, p.FixityStatus = "failure", &sha, &other, &size, &o.hash, "mismatch"
	}
	if n, err := storage.New(g.src.pool).InsertFixityEvent(ctx, p); err != nil || n != 1 {
		g.t.Fatalf("record the check: %d %v", n, err)
	}
	var id uuid.UUID
	if err := g.src.pool.QueryRow(ctx, `SELECT id FROM asset_preservation_events WHERE sweep_run_id = $1`, run).Scan(&id); err != nil {
		g.t.Fatal(err)
	}
	return id
}

type preservationDoc struct {
	Reported []struct {
		EventType    string  `json:"event_type"`
		Outcome      string  `json:"outcome"`
		Sha256       *string `json:"sha256"`
		FilePosition *int    `json:"file_position"`
	} `json:"reported_by_origin"`
	CheckedHere struct {
		Files []struct {
			Sha256 string `json:"sha256"`
			State  string `json:"state"`
		} `json:"files"`
		Events []struct {
			EventType string `json:"event_type"`
			Outcome   string `json:"outcome"`
		} `json:"events"`
	} `json:"checked_here"`
}

func TestTwoStack_FixityProvenance_ReportedAndCheckedHereStayApart(t *testing.T) {
	g := newFlowGate(t, "A_to_B")
	ctx := context.Background()
	g.srcRun, g.dstRun = g.start(g.src), g.start(g.dst)
	g.localFixture()
	o, ann, id := g.importOne("Fixity harbour", "", "", "")
	var sent time.Time
	if err := g.src.pool.QueryRow(ctx, `SELECT o.sent_at FROM federation_outbox o JOIN activities a ON a.id = o.activity_id
		WHERE a.activity_uri = $1 AND o.peer_id = $2 AND o.status = 'sent'`, ann, g.peerBonA).Scan(&sent); err != nil {
		t.Fatalf("the delivered announcement: %v", err)
	}
	// A check before the delivery never travels.
	early := g.checkOnSrc(o, "digest_match", sent.Add(-time.Second))
	if n := g.countOnSrc(`SELECT count(*) FROM federation_origin_fixity_work WHERE preservation_event_id = $1`, early); n != 0 {
		t.Fatalf("%d obligations for a check before the delivery", n)
	}
	ok := g.checkOnSrc(o, "digest_match", time.Now())
	bad := g.checkOnSrc(o, "checksum_mismatch", time.Now().Add(time.Second))
	claims := func(eventType string) int {
		return g.countOnB(`SELECT count(*) FROM federation_received_asset_provenance WHERE received_asset_id = $1 AND event_type = $2`, id, eventType)
	}
	g.waitFor("both fixity claims kept on the destination", 90*time.Second, func() bool { return claims("fixity-check") == 2 })
	for _, ev := range []uuid.UUID{ok, bad} {
		if n := g.countOnSrc(`SELECT count(*) FROM federation_origin_fixity_work WHERE preservation_event_id = $1 AND state = 'recorded'`, ev); n != 1 {
			t.Fatalf("check %s: %d recorded obligations", ev, n)
		}
	}
	// The claim is the source's, by the announcing actor, with the fixed
	// sentence and the checked bytes; nothing local of the check.
	var actor, annActor string
	var event []byte
	if err := g.dst.pool.QueryRow(ctx, `SELECT actor_uri, event FROM federation_received_asset_provenance
		WHERE received_asset_id = $1 AND event_type = 'fixity-check' AND outcome = 'failure'`, id).Scan(&actor, &event); err != nil {
		t.Fatal(err)
	}
	if err := g.src.pool.QueryRow(ctx, `SELECT actor_uri FROM activities WHERE activity_uri = $1`, ann).Scan(&annActor); err != nil {
		t.Fatal(err)
	}
	if actor != annActor || !strings.Contains(string(event), "did not match the recorded digest") ||
		!strings.Contains(string(event), "cas://"+o.hash) || strings.Contains(string(event), "fixity-sweep") ||
		strings.Contains(string(event), `"version"`) {
		t.Fatalf("claim by %s (announced by %s): %s", actor, annActor, event)
	}

	// The member's view: the two sources, apart; the failure claim changes
	// nothing checked here, and the original is still served.
	st, raw := g.getOnB(g.member, "/federation/received-assets/"+id+"/preservation")
	if st != http.StatusOK {
		t.Fatalf("preservation %d %s", st, raw)
	}
	var doc preservationDoc
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	var fixity, failures int
	for _, r := range doc.Reported {
		if r.EventType == "fixity-check" {
			fixity++
			if r.Sha256 == nil || *r.Sha256 != o.hash || r.FilePosition == nil {
				t.Fatalf("a fixity claim not bound to the file: %+v", r)
			}
			if r.Outcome == "failure" {
				failures++
			}
		}
	}
	if fixity != 2 || failures != 1 {
		t.Fatalf("reported %+v", doc.Reported)
	}
	// The original's own state here (the record also lists declared
	// derived files it did not transfer).
	originalState := ""
	for _, f := range doc.CheckedHere.Files {
		if f.Sha256 == o.hash {
			originalState = f.State
		}
	}
	if originalState != "verified" || len(doc.CheckedHere.Events) == 0 {
		t.Fatalf("checked here %+v", doc.CheckedHere)
	}
	if st, body := g.getOnB(g.member, "/federation/received-assets/"+id+"/original"); st != http.StatusOK || string(body) != string(o.body) {
		t.Fatalf("the original after a failure claim: %d", st)
	}
	if st, _ := g.getOnB("", "/federation/received-assets/"+id+"/preservation"); st != http.StatusNotFound {
		t.Fatalf("anonymous: %d", st)
	}

	// A repeated delivery of the same activity is a duplicate: one claim.
	if _, err := g.src.pool.Exec(ctx, `UPDATE federation_outbox o SET status = 'queued', next_attempt_at = now()
		FROM federation_origin_fixity_work w WHERE w.preservation_event_id = $1 AND o.activity_id = w.activity_id AND o.peer_id = w.peer_id`, ok); err != nil {
		t.Fatal(err)
	}
	g.waitFor("the redelivery", 90*time.Second, func() bool {
		return g.countOnSrc(`SELECT count(*) FROM federation_outbox o JOIN federation_origin_fixity_work w ON o.activity_id = w.activity_id
			WHERE w.preservation_event_id = $1 AND o.status = 'sent'`, ok) == 1
	})
	if n := claims("fixity-check"); n != 2 {
		t.Fatalf("%d fixity claims after a redelivery, want 2", n)
	}
}
