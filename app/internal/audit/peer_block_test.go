// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// #73: federation.peer.blocked_changed, written by the production
// Recorder in the caller's transaction: the acting admin, the peer's id
// and normalized URL, its control state before and after, the number of
// queued deliveries a block retired, and the bounded note. It commits and
// rolls back with that transaction.
//
// Skips without AA_DB_PASSWORD.

package audit_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/audit"
)

func TestPeerBlockedChangedInTx(t *testing.T) {
	f := newActivityFixture(t)
	ctx := context.Background()
	var admin int64
	if err := f.pool.QueryRow(ctx, `INSERT INTO "user" (username, fullname, approved) VALUES ($1, 'Block audit', 1) RETURNING ref`,
		"block-audit-"+uuid.NewString()[:8]).Scan(&admin); err != nil {
		t.Fatal(err)
	}
	peerID := uuid.NewString()
	t.Cleanup(func() {
		c := context.Background()
		_, _ = f.pool.Exec(c, `DELETE FROM audit_events WHERE metadata->>'peer_id' = $1`, peerID)
		_, _ = f.pool.Exec(c, `DELETE FROM "user" WHERE ref = $1`, admin)
	})
	const url = "https://blocked-peer.example"

	write := func(prev, cur audit.PeerControlState, retired int64, note *string, commit bool) {
		t.Helper()
		tx, err := f.pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback(ctx) }()
		f.rec.PeerBlockedChangedInTx(ctx, audit.New(tx), admin, peerID, url, prev, cur, retired, note)
		if commit {
			if err := tx.Commit(ctx); err != nil {
				t.Fatal(err)
			}
		}
	}
	type row struct {
		actor int64
		meta  map[string]any
	}
	read := func() []row {
		t.Helper()
		rs, err := f.pool.Query(ctx, `SELECT COALESCE(actor_user_ref, 0), metadata FROM audit_events
			  WHERE event_type = 'federation.peer.blocked_changed' AND metadata->>'peer_id' = $1 ORDER BY occurred_at, id`, peerID)
		if err != nil {
			t.Fatal(err)
		}
		defer rs.Close()
		var out []row
		for rs.Next() {
			var r row
			var raw []byte
			if err := rs.Scan(&r.actor, &raw); err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal(raw, &r.meta); err != nil {
				t.Fatal(err)
			}
			out = append(out, r)
		}
		return out
	}

	// Rolled back with its transaction.
	write(audit.PeerControlState{Enabled: true}, audit.PeerControlState{Blocked: true}, 2, nil, false)
	if got := read(); len(got) != 0 {
		t.Fatalf("a rolled-back block left %d record(s)", len(got))
	}

	long := strings.Repeat("é", 600)
	write(audit.PeerControlState{Enabled: true}, audit.PeerControlState{Blocked: true}, 2, &long, true)
	write(audit.PeerControlState{Blocked: true}, audit.PeerControlState{}, 0, nil, true)
	got := read()
	if len(got) != 2 {
		t.Fatalf("records: %d, want 2", len(got))
	}
	block, unblock := got[0], got[1]
	want := map[string]any{
		"peer_id": peerID, "instance_url": url,
		"previous_blocked": false, "current_blocked": true, "previous_enabled": true, "current_enabled": false,
		"retired_outbox": float64(2), "note_truncated": true,
	}
	for k, v := range want {
		if block.meta[k] != v {
			t.Errorf("block %s = %v, want %v", k, block.meta[k], v)
		}
	}
	if n, _ := block.meta["note"].(string); len([]rune(n)) != 500 {
		t.Errorf("block note has %d characters, want 500", len([]rune(n)))
	}
	if block.actor != admin || unblock.actor != admin {
		t.Errorf("actors %d and %d, want %d", block.actor, unblock.actor, admin)
	}
	if len(block.meta) != len(want)+1 {
		t.Errorf("block metadata has unexpected keys: %v", block.meta)
	}
	wantUnblock := map[string]any{
		"peer_id": peerID, "instance_url": url,
		"previous_blocked": true, "current_blocked": false, "previous_enabled": false, "current_enabled": false,
	}
	for k, v := range wantUnblock {
		if unblock.meta[k] != v {
			t.Errorf("unblock %s = %v, want %v", k, unblock.meta[k], v)
		}
	}
	if len(unblock.meta) != len(wantUnblock) {
		t.Errorf("unblock metadata %v, want exactly %v (no retired count, no note)", unblock.meta, wantUnblock)
	}
}
