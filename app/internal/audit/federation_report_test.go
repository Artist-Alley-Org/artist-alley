// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// #73: federation.report.submitted and federation.report.decided, written
// by the production Recorder in the caller's transaction: the actor and
// exactly the stable references (report, peer, kind and category, or the
// states). They commit and roll back with that transaction.
//
// Skips without AA_DB_PASSWORD.

package audit_test

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/google/uuid"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/audit"
)

func TestFederationReportEventsInTx(t *testing.T) {
	f := newActivityFixture(t)
	ctx := context.Background()
	var user int64
	if err := f.pool.QueryRow(ctx, `INSERT INTO "user" (username, fullname, approved) VALUES ($1, 'Report audit', 1) RETURNING ref`,
		"report-audit-"+uuid.NewString()[:8]).Scan(&user); err != nil {
		t.Fatal(err)
	}
	reportID, peerID := uuid.NewString(), uuid.NewString()
	t.Cleanup(func() {
		c := context.Background()
		_, _ = f.pool.Exec(c, `DELETE FROM audit_events WHERE metadata->>'report_id' = $1`, reportID)
		_, _ = f.pool.Exec(c, `DELETE FROM "user" WHERE ref = $1`, user)
	})
	inTx := func(commit bool, write func(q *audit.Queries)) {
		t.Helper()
		tx, err := f.pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback(ctx) }()
		write(audit.New(tx))
		if commit {
			if err := tx.Commit(ctx); err != nil {
				t.Fatal(err)
			}
		}
	}
	read := func(eventType string) []map[string]any {
		t.Helper()
		rows, err := f.pool.Query(ctx, `SELECT COALESCE(actor_user_ref, 0), metadata FROM audit_events
			WHERE event_type = $1 AND metadata->>'report_id' = $2`, eventType, reportID)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var out []map[string]any
		for rows.Next() {
			var actor int64
			var raw []byte
			if err := rows.Scan(&actor, &raw); err != nil {
				t.Fatal(err)
			}
			m := map[string]any{}
			if err := json.Unmarshal(raw, &m); err != nil {
				t.Fatal(err)
			}
			if actor != user {
				t.Errorf("actor %d, want %d", actor, user)
			}
			out = append(out, m)
		}
		return out
	}

	inTx(false, func(q *audit.Queries) {
		f.rec.FederationReportSubmittedInTx(ctx, q, user, reportID, peerID, "received_post", "spam")
	})
	if got := read(audit.EventFederationReportSubmitted); len(got) != 0 {
		t.Fatalf("a rolled-back report left %d record(s)", len(got))
	}
	inTx(true, func(q *audit.Queries) {
		f.rec.FederationReportSubmittedInTx(ctx, q, user, reportID, peerID, "received_asset", "rights_violation")
	})
	inTx(true, func(q *audit.Queries) {
		f.rec.FederationReportDecidedInTx(ctx, q, user, reportID, peerID, "open", "dismissed")
	})
	want := map[string]map[string]any{
		audit.EventFederationReportSubmitted: {"report_id": reportID, "peer_id": peerID, "target_kind": "received_asset", "category": "rights_violation"},
		audit.EventFederationReportDecided:   {"report_id": reportID, "peer_id": peerID, "previous_state": "open", "current_state": "dismissed"},
	}
	for ev, w := range want {
		got := read(ev)
		if len(got) != 1 || len(got[0]) != len(w) {
			t.Fatalf("%s: %v, want exactly %v", ev, got, w)
		}
		for k, v := range w {
			if got[0][k] != v {
				t.Errorf("%s %s = %v, want %v", ev, k, got[0][k], v)
			}
		}
	}
}
