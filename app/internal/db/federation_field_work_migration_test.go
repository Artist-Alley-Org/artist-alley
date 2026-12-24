// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

package db

import (
	"strings"
	"testing"

	"github.com/google/uuid"
)

// TestMigration00145_FederationFieldWork_UpDownUp (#1776): at 144 nothing
// queues fields work; Up adds the ledger, the send state, the seven
// producers (invoker functions) and one 'all' row for a peer that can
// already carry the profile, and a value edit of an opted-in field then
// queues its asset in its own transaction (a rollback leaves nothing).
// Down refuses while work is pending and changes nothing; with no work it
// removes everything; Up again restores it and the peer's row.
func TestMigration00145_FederationFieldWork_UpDownUp(t *testing.T) {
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
	const producers = `SELECT count(*) FROM pg_trigger WHERE NOT tgisinternal AND tgname LIKE 'federation_fields_%'`
	const functions = `SELECT count(*) FROM pg_proc WHERE proname LIKE 'federation_fields_%'`
	const work = `SELECT count(*) FROM federation_field_work`

	if _, err := p.UpTo(ctx, 144); err != nil {
		t.Fatalf("up to 144: %v", err)
	}
	var owner int64
	if err := sqlDB.QueryRowContext(ctx, `INSERT INTO "user" (username, fullname, approved) VALUES ('ffw-owner', 'Owner', 1) RETURNING ref`).
		Scan(&owner); err != nil {
		t.Fatal(err)
	}
	asset := uuid.NewString()
	exec(`INSERT INTO assets (id, title, asset_type, owner_user_ref, sensitivity) VALUES ($1, 'One', 1, $2, 'public')`, asset, owner)
	var field string
	if err := sqlDB.QueryRowContext(ctx, `INSERT INTO field_definition (code, label, type) VALUES ('ffw_caption', 'Caption', 'text') RETURNING id`).
		Scan(&field); err != nil {
		t.Fatal(err)
	}
	exec(`INSERT INTO federation_field_value_sharing (field_id, shared_by_user_ref) VALUES ($1, $2)`, field, owner)
	var peer string
	if err := sqlDB.QueryRowContext(ctx, `INSERT INTO federation_peers (instance_url, display_name, instance_public_key, enabled, status,
		    handshake_by_user_ref, capabilities)
		VALUES ('https://ffw-peer.example', 'peer', 'k', TRUE, 'connected', $1,
		        '["archival-1","original-transfer-1","asset-metadata-1","asset-fields-1"]'::jsonb) RETURNING id`, owner).Scan(&peer); err != nil {
		t.Fatal(err)
	}
	exec(`INSERT INTO asset_field_value (asset_id, field_id, value_text) VALUES ($1, $2, 'At 144')`, asset, field)
	if tableExists(t, sqlDB, "federation_field_work") || count(producers) != 0 {
		t.Fatal("fields work exists at 144")
	}

	if _, err := p.UpTo(ctx, 145); err != nil {
		t.Fatalf("up to 145: %v", err)
	}
	if n := count(producers); n != 7 {
		t.Fatalf("%d producers, want 7", n)
	}
	if n := count(`SELECT count(*) FROM pg_proc WHERE proname LIKE 'federation_fields_%' AND NOT prosecdef`); n != 9 || count(functions) != 9 {
		t.Fatalf("%d invoker functions of %d, want 9", n, count(functions))
	}
	if !tableExists(t, sqlDB, "federation_field_send_state") {
		t.Fatal("no send state")
	}
	if n := count(`SELECT count(*) FROM federation_field_work WHERE kind = 'all' AND peer_id = $1`, peer); n != 1 || count(work) != 1 {
		t.Fatalf("after Up: %d rows for the carryable peer of %d", n, count(work))
	}

	edit := func(v string, commit bool) {
		t.Helper()
		tx, err := sqlDB.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := tx.ExecContext(ctx, `UPDATE asset_field_value SET value_text = $3 WHERE asset_id = $1 AND field_id = $2`, asset, field, v); err != nil {
			_ = tx.Rollback()
			t.Fatal(err)
		}
		if commit {
			err = tx.Commit()
		} else {
			err = tx.Rollback()
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	edit("Rolled back", false)
	if n := count(`SELECT count(*) FROM federation_field_work WHERE asset_id = $1`, asset); n != 0 {
		t.Fatalf("a rolled-back edit queued %d rows", n)
	}
	edit("Two", true)
	if n := count(`SELECT count(*) FROM federation_field_work WHERE kind = 'asset' AND asset_id = $1 AND peer_id IS NULL`, asset); n != 1 {
		t.Fatalf("a committed edit queued %d rows", n)
	}

	// Down refuses to discard the pending work, and changes nothing.
	if _, err := p.DownTo(ctx, 144); err == nil || !strings.Contains(err.Error(), "fields work is pending") {
		t.Fatalf("down to 144 with work: %v", err)
	}
	if count(work) != 2 || count(producers) != 7 {
		t.Fatalf("the refused Down changed %d rows, %d producers", count(work), count(producers))
	}
	if v, err := p.GetDBVersion(ctx); err != nil || v != 145 {
		t.Fatalf("version %d, %v after the refused Down", v, err)
	}

	// With no work Down removes everything, and edits still work.
	exec(`DELETE FROM federation_field_work`)
	if _, err := p.DownTo(ctx, 144); err != nil {
		t.Fatalf("down to 144: %v", err)
	}
	if count(producers) != 0 || count(functions) != 0 || tableExists(t, sqlDB, "federation_field_work") ||
		tableExists(t, sqlDB, "federation_field_send_state") {
		t.Fatal("Down left fields work behind")
	}
	edit("Three", true)

	// Up again: the producers and the carryable peer's row.
	if _, err := p.UpTo(ctx, 145); err != nil {
		t.Fatalf("up again: %v", err)
	}
	if count(producers) != 7 || count(`SELECT count(*) FROM federation_field_work WHERE kind = 'all' AND peer_id = $1`, peer) != 1 || count(work) != 1 {
		t.Fatalf("after Up again: %d producers, %d rows", count(producers), count(work))
	}
}
