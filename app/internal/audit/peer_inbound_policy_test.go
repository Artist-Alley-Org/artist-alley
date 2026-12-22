// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// #73: federation.peer.inbound_policy_changed, written by the production
// Recorder in the caller's transaction: the acting admin, the peer's id and
// normalized URL, its mute and filters before and after, and the bounded
// note. It commits and rolls back with that transaction.
//
// Skips without AA_DB_PASSWORD.

package audit_test

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/audit"
)

func TestPeerInboundPolicyChangedInTx(t *testing.T) {
	f := newActivityFixture(t)
	ctx := context.Background()
	var admin int64
	if err := f.pool.QueryRow(ctx, `INSERT INTO "user" (username, fullname, approved) VALUES ($1, 'Policy audit', 1) RETURNING ref`,
		"policy-audit-"+uuid.NewString()[:8]).Scan(&admin); err != nil {
		t.Fatal(err)
	}
	peerID := uuid.NewString()
	t.Cleanup(func() {
		c := context.Background()
		_, _ = f.pool.Exec(c, `DELETE FROM audit_events WHERE metadata->>'peer_id' = $1`, peerID)
		_, _ = f.pool.Exec(c, `DELETE FROM "user" WHERE ref = $1`, admin)
	})
	const url = "https://muted-peer.example"

	write := func(prevMuted, curMuted bool, prev, cur []string, note *string, commit bool) {
		t.Helper()
		tx, err := f.pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback(ctx) }()
		f.rec.PeerInboundPolicyChangedInTx(ctx, audit.New(tx), admin, peerID, url, prevMuted, curMuted, prev, cur, note)
		if commit {
			if err := tx.Commit(ctx); err != nil {
				t.Fatal(err)
			}
		}
	}
	read := func() []map[string]any {
		t.Helper()
		rs, err := f.pool.Query(ctx, `SELECT COALESCE(actor_user_ref, 0), metadata FROM audit_events
			  WHERE event_type = 'federation.peer.inbound_policy_changed' AND metadata->>'peer_id' = $1 ORDER BY occurred_at, id`, peerID)
		if err != nil {
			t.Fatal(err)
		}
		defer rs.Close()
		var out []map[string]any
		for rs.Next() {
			var actor int64
			var raw []byte
			if err := rs.Scan(&actor, &raw); err != nil {
				t.Fatal(err)
			}
			if actor != admin {
				t.Errorf("actor %d, want %d", actor, admin)
			}
			var m map[string]any
			if err := json.Unmarshal(raw, &m); err != nil {
				t.Fatal(err)
			}
			out = append(out, m)
		}
		return out
	}

	write(false, true, nil, []string{"comments"}, nil, false)
	if got := read(); len(got) != 0 {
		t.Fatalf("a rolled-back change left %d record(s)", len(got))
	}

	long := strings.Repeat("é", 600)
	write(false, true, nil, []string{"comments", "reactions"}, &long, true)
	write(true, false, []string{"comments", "reactions"}, []string{}, nil, true)
	got := read()
	if len(got) != 2 {
		t.Fatalf("records: %d, want 2", len(got))
	}
	set, cleared := got[0], got[1]
	want := map[string]string{
		"peer_id": peerID, "instance_url": url, "previous_muted": "false", "current_muted": "true",
		"previous_filters": "[]", "current_filters": "[comments reactions]", "note_truncated": "true",
	}
	for k, v := range want {
		if s := fmt.Sprint(set[k]); s != v {
			t.Errorf("set %s = %s, want %s", k, s, v)
		}
	}
	if n, _ := set["note"].(string); len([]rune(n)) != 500 {
		t.Errorf("note has %d characters, want 500", len([]rune(n)))
	}
	if len(set) != len(want)+1 {
		t.Errorf("metadata has unexpected keys: %v", set)
	}
	wantCleared := map[string]string{
		"peer_id": peerID, "instance_url": url, "previous_muted": "true", "current_muted": "false",
		"previous_filters": "[comments reactions]", "current_filters": "[]",
	}
	for k, v := range wantCleared {
		if s := fmt.Sprint(cleared[k]); s != v {
			t.Errorf("cleared %s = %s, want %s", k, s, v)
		}
	}
	if len(cleared) != len(wantCleared) {
		t.Errorf("cleared metadata %v, want exactly %v", cleared, wantCleared)
	}
}
