// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

package db

import (
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

// TestMigration00147_FederationOriginFixityWork_UpDownUp (#1776): Up adds
// the fixed cutoff, the obligations and the trigger; a check recorded
// before Up, or with an occurred_at not after the cutoff, gets no
// obligation; a decided row never changes; Down refuses while an
// obligation was recorded, drops everything otherwise, and Up again
// restores it with a new cutoff.
func TestMigration00147_FederationOriginFixityWork_UpDownUp(t *testing.T) {
	cfg := freshDatabase(t)
	sqlDB := openCfg(t, cfg)
	ctx := t.Context()
	p := afvhProvider(t, sqlDB)
	count := func(q string, args ...any) int {
		t.Helper()
		var n int
		if err := sqlDB.QueryRowContext(ctx, q, args...).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := sqlDB.ExecContext(ctx, q, args...); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := p.UpTo(ctx, 146); err != nil {
		t.Fatalf("up to 146: %v", err)
	}
	var owner int64
	if err := sqlDB.QueryRowContext(ctx, `INSERT INTO "user" (username, fullname, approved) VALUES ('fx-owner', 'Owner', 1) RETURNING ref`).Scan(&owner); err != nil {
		t.Fatal(err)
	}
	asset := uuid.NewString()
	exec(`INSERT INTO assets (id, title, asset_type, owner_user_ref, sensitivity) VALUES ($1, 'One', 1, $2, 'public')`, asset, owner)
	hash := strings.Repeat("ab", 32)
	check := func(at string) {
		t.Helper()
		exec(`INSERT INTO asset_preservation_events (asset_id, occurred_at, outcome, outcome_reason, algorithm, object_hash, variant_key,
			observed_generation, observed_sha256, observed_size_bytes, recorded_sha256, fixity_status, agent_name)
			VALUES ($1, `+at+`, 'success', 'digest_match', 'sha256', $2, 'original', 1, $2, 3, $2, 'verified', 'sweep')`, asset, hash)
	}
	check("now()")
	if _, err := p.UpTo(ctx, 147); err != nil {
		t.Fatalf("up to 147: %v", err)
	}
	if count(`SELECT count(*) FROM federation_origin_fixity_cutoff`) != 1 || count(`SELECT count(*) FROM federation_origin_fixity_work`) != 0 {
		t.Fatal("Up did not start empty with one cutoff")
	}
	if _, err := sqlDB.ExecContext(ctx, `UPDATE federation_origin_fixity_cutoff SET cutoff = now() - interval '1 day'`); err == nil {
		t.Fatal("the cutoff changed")
	}
	if _, err := sqlDB.ExecContext(ctx, `DELETE FROM federation_origin_fixity_cutoff`); err == nil {
		t.Fatal("the cutoff was deleted")
	}
	// A check dated before the cutoff, recorded now, never travels; a new
	// check with no eligible peer has no obligation either.
	check("now() - interval '1 day'")
	check("clock_timestamp()")
	if n := count(`SELECT count(*) FROM federation_origin_fixity_work`); n != 0 {
		t.Fatalf("%d obligations without an eligible peer", n)
	}
	// A recorded obligation (written by hand here: the trigger is tested
	// end to end in assetsend) blocks Down, and never changes.
	var peer, ev string
	if err := sqlDB.QueryRowContext(ctx, `INSERT INTO federation_peers (instance_url, display_name, instance_public_key, enabled, status, handshake_by_user_ref)
		VALUES ('https://fx-peer.example', 'peer', 'k', TRUE, 'connected', $1) RETURNING id`, owner).Scan(&peer); err != nil {
		t.Fatal(err)
	}
	if err := sqlDB.QueryRowContext(ctx, `SELECT id FROM asset_preservation_events ORDER BY occurred_at DESC LIMIT 1`).Scan(&ev); err != nil {
		t.Fatal(err)
	}
	exec(`INSERT INTO federation_origin_fixity_work (preservation_event_id, peer_id, asset_id, owner_user_ref, share_id, share_activity_id,
		announcement_activity_id, announced_at)
		VALUES ($1, $2, $3, $4, gen_random_uuid(), gen_random_uuid(), gen_random_uuid(), now())`, ev, peer, asset, owner)
	// A processor holds the pending obligation (as FixityWork claims it)
	// while Down starts: Down waits on its lock, the processor records it
	// and commits, and Down then refuses with nothing dropped. Without the
	// lock Down could check first and drop a row recorded meanwhile.
	worker, err := sqlDB.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := worker.ExecContext(ctx, `SELECT 1 FROM federation_origin_fixity_work WHERE preservation_event_id = $1 FOR UPDATE`, ev); err != nil {
		_ = worker.Rollback()
		t.Fatal(err)
	}
	down := make(chan error, 1)
	go func() {
		_, err := p.DownTo(ctx, 146)
		down <- err
	}()
	waiting := false
	for i := 0; i < 600 && !waiting; i++ {
		waiting = count(`SELECT count(*) FROM pg_stat_activity WHERE wait_event_type = 'Lock'
			AND query LIKE '%LOCK TABLE public.federation_origin_fixity_work%'`) > 0
		if !waiting {
			select {
			case err := <-down:
				_ = worker.Rollback()
				t.Fatalf("Down finished while a processor held the obligation: %v", err)
			case <-time.After(50 * time.Millisecond):
			}
		}
	}
	if !waiting {
		_ = worker.Rollback()
		t.Fatal("Down never waited on the obligations' lock")
	}
	if _, err := worker.ExecContext(ctx, `UPDATE federation_origin_fixity_work SET state = 'recorded', activity_id = gen_random_uuid(),
		decided_at = now() WHERE preservation_event_id = $1`, ev); err != nil {
		_ = worker.Rollback()
		t.Fatal(err)
	}
	if err := worker.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := <-down; err == nil || !strings.Contains(err.Error(), "fixity provenance was recorded") {
		t.Fatalf("down after a concurrent recording: %v", err)
	}
	if count(`SELECT count(*) FROM federation_origin_fixity_work WHERE state = 'recorded'`) != 1 ||
		count(`SELECT count(*) FROM pg_trigger WHERE tgname = 'federation_origin_fixity_enqueue_trg'`) != 1 {
		t.Fatal("the refused Down dropped something")
	}
	if _, err := sqlDB.ExecContext(ctx, `UPDATE federation_origin_fixity_work SET attempts = 5`); err == nil {
		t.Fatal("a decided obligation changed")
	}
	if _, err := p.DownTo(ctx, 146); err == nil || !strings.Contains(err.Error(), "fixity provenance was recorded") {
		t.Fatalf("down with a recorded obligation: %v", err)
	}
	if v, err := p.GetDBVersion(ctx); err != nil || v != 147 {
		t.Fatalf("version %d, %v", v, err)
	}
	exec(`DELETE FROM federation_origin_fixity_work`)
	if _, err := p.DownTo(ctx, 146); err != nil {
		t.Fatalf("down to 146: %v", err)
	}
	if tableExists(t, sqlDB, "federation_origin_fixity_work") || tableExists(t, sqlDB, "federation_origin_fixity_cutoff") ||
		count(`SELECT count(*) FROM pg_trigger WHERE tgname = 'federation_origin_fixity_enqueue_trg'`) != 0 {
		t.Fatal("Down left fixity work behind")
	}
	check("now()") // the sweep still records checks
	if _, err := p.UpTo(ctx, 147); err != nil {
		t.Fatalf("up again: %v", err)
	}
	if count(`SELECT count(*) FROM federation_origin_fixity_cutoff`) != 1 || count(`SELECT count(*) FROM federation_origin_fixity_work`) != 0 {
		t.Fatal("Up again did not restore one cutoff and no work")
	}
}
