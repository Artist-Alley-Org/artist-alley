// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

package db

import (
	"strings"
	"testing"

	"github.com/google/uuid"
)

// TestMigration00146_FederationReceivedAssetFields_UpDownUp (#1776): Up
// adds the kept fields snapshots with their checks and immutability; Down
// refuses while a snapshot is kept and changes nothing; with none kept it
// drops the table; Up again restores it.
func TestMigration00146_FederationReceivedAssetFields_UpDownUp(t *testing.T) {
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
	if _, err := p.UpTo(ctx, 146); err != nil {
		t.Fatalf("up to 146: %v", err)
	}
	var owner int64
	if err := sqlDB.QueryRowContext(ctx, `INSERT INTO "user" (username, fullname, approved) VALUES ('rf-owner', 'Owner', 1) RETURNING ref`).Scan(&owner); err != nil {
		t.Fatal(err)
	}
	var peer, rev string
	if err := sqlDB.QueryRowContext(ctx, `INSERT INTO federation_peers (instance_url, display_name, instance_public_key, enabled, status, handshake_by_user_ref)
		VALUES ('https://rf-peer.example', 'peer', 'k', TRUE, 'connected', $1) RETURNING id`, owner).Scan(&peer); err != nil {
		t.Fatal(err)
	}
	if err := sqlDB.QueryRowContext(ctx, `INSERT INTO federation_received_asset_revisions
		(peer_id, origin_asset_uri, activity_uri, activity_type, actor_uri, published, version_uri, file_set_sha256, mature, ai_provenance, record)
		VALUES ($1, 'https://rf-peer.example/assets/a', $2, 'Update', 'https://rf-peer.example/users/a', now(), 'https://rf-peer.example/assets/a/versions/1',
		        repeat('0', 64), FALSE, NULL, '{}'::jsonb) RETURNING id`, peer, "https://rf-peer.example/activities/"+uuid.NewString()).Scan(&rev); err != nil {
		t.Fatal(err)
	}
	insert := func(member string) error {
		_, err := sqlDB.ExecContext(ctx, `INSERT INTO federation_received_asset_fields
			(revision_id, profile_token, member, snapshot, published_seconds, published_nanos, published_text,
			 origin_signer_key_id, origin_signature_algorithm, origin_signature_value, recipient_signer_key_id)
			VALUES ($1, 'asset-fields-1', $2::text, $2::text::jsonb, 1, 0, '1970-01-01T00:00:01Z', 'o#main-key', 'Ed25519', 'v', 'r')`, rev, member)
		return err
	}
	// The stored form is checked: an object with one key, an array of at
	// most 64 entries.
	for _, bad := range []string{`{"fields":{}}`, `{"fields":[],"x":1}`, `[]`} {
		if err := insert(bad); err == nil {
			t.Fatalf("%s was kept", bad)
		}
	}
	if err := insert(`{"fields":[]}`); err != nil {
		t.Fatal(err)
	}
	if _, err := sqlDB.ExecContext(ctx, `UPDATE federation_received_asset_fields SET published_nanos = 1 WHERE revision_id = $1`, rev); err == nil {
		t.Fatal("a kept snapshot was changed")
	}
	if _, err := p.DownTo(ctx, 145); err == nil || !strings.Contains(err.Error(), "received asset fields are kept") {
		t.Fatalf("down with a snapshot kept: %v", err)
	}
	if count(`SELECT count(*) FROM federation_received_asset_fields`) != 1 {
		t.Fatal("the refused Down changed what is kept")
	}
	if v, err := p.GetDBVersion(ctx); err != nil || v != 146 {
		t.Fatalf("version %d, %v", v, err)
	}
	// The snapshot goes with its revision.
	if _, err := sqlDB.ExecContext(ctx, `DELETE FROM federation_received_asset_revisions WHERE id = $1`, rev); err != nil {
		t.Fatal(err)
	}
	if _, err := p.DownTo(ctx, 145); err != nil {
		t.Fatalf("down to 145: %v", err)
	}
	if tableExists(t, sqlDB, "federation_received_asset_fields") ||
		count(`SELECT count(*) FROM pg_proc WHERE proname = 'federation_received_asset_fields_immutable'`) != 0 {
		t.Fatal("Down left the table or its function")
	}
	if _, err := p.UpTo(ctx, 146); err != nil {
		t.Fatalf("up again: %v", err)
	}
	if !tableExists(t, sqlDB, "federation_received_asset_fields") {
		t.Fatal("Up again did not restore the table")
	}
}
