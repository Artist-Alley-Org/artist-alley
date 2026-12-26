// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

package db

import (
	"strings"
	"testing"

	"github.com/google/uuid"
)

// TestMigration00148_FederationSharingPolicies_UpDownUp (#1791, ADR 0111):
// at 147 there are no policies; Up adds the policy store, the link set,
// the policy-made marker, the ledger, its producers (invoker functions)
// and the catalogue-only capability, and queues nothing on an instance
// with no policy. A created policy queues its own pass, and a local asset
// written then queues the asset. The marker is fixed at insert and only
// admits a peer-wide asset or post share with no notes. Down refuses while
// a policy exists and changes nothing; with none it removes everything;
// Up again restores it.
func TestMigration00148_FederationSharingPolicies_UpDownUp(t *testing.T) {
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
	const producers = `SELECT count(*) FROM pg_trigger WHERE NOT tgisinternal AND (tgname LIKE 'federation_policy_%' OR tgname = 'federation_shares_policy_made_fixed')`
	const functions = `SELECT count(*) FROM pg_proc WHERE proname LIKE 'federation_policy_%' OR proname = 'federation_shares_policy_made_fixed'`
	const work = `SELECT count(*) FROM federation_policy_work`
	const capability = `SELECT count(*) FROM capabilities WHERE code = 'federation.policies.admin'`
	tables := []string{"federation_share_policies", "federation_share_policy_exclusions", "federation_share_policy_links", "federation_policy_work"}

	if _, err := p.UpTo(ctx, 147); err != nil {
		t.Fatalf("up to 147: %v", err)
	}
	var owner int64
	if err := sqlDB.QueryRowContext(ctx, `INSERT INTO "user" (username, fullname, approved) VALUES ('fsp-owner', 'Owner', 1) RETURNING ref`).
		Scan(&owner); err != nil {
		t.Fatal(err)
	}
	var peer string
	if err := sqlDB.QueryRowContext(ctx, `INSERT INTO federation_peers (instance_url, display_name, instance_public_key, trust_tier,
		    enabled, status, handshake_by_user_ref, capabilities)
		VALUES ('https://fsp-peer.example', 'peer', 'k', 'auto-sync', TRUE, 'connected', $1, '["share-lifecycle-1"]'::jsonb) RETURNING id`, owner).
		Scan(&peer); err != nil {
		t.Fatal(err)
	}
	for _, tbl := range tables {
		if tableExists(t, sqlDB, tbl) {
			t.Fatalf("%s exists at 147", tbl)
		}
	}
	if columnExists(t, sqlDB, "federation_shares", "policy_made") || count(capability) != 0 || count(producers) != 0 {
		t.Fatal("policy objects exist at 147")
	}

	if _, err := p.UpTo(ctx, 148); err != nil {
		t.Fatalf("up to 148: %v", err)
	}
	for _, tbl := range tables {
		if !tableExists(t, sqlDB, tbl) {
			t.Fatalf("no %s after Up", tbl)
		}
	}
	if n := count(producers); n != 12 {
		t.Fatalf("%d triggers, want 12", n)
	}
	if n := count(`SELECT count(*) FROM pg_proc WHERE (proname LIKE 'federation_policy_%' OR proname = 'federation_shares_policy_made_fixed') AND NOT prosecdef`); n != 12 || count(functions) != 12 {
		t.Fatalf("%d invoker functions of %d, want 12", n, count(functions))
	}
	if count(capability) != 1 || count(`SELECT count(*) FROM role_capabilities WHERE capability_code = 'federation.policies.admin'`) != 0 {
		t.Fatal("the capability is not catalogue-only")
	}
	if count(work) != 0 {
		t.Fatal("Up queued work on an instance with no policy")
	}
	asset := uuid.NewString()
	exec(`INSERT INTO assets (id, title, asset_type, owner_user_ref, sensitivity) VALUES ($1, 'One', 1, $2, 'public')`, asset, owner)
	exec(`UPDATE federation_peers SET enabled = FALSE WHERE id = $1`, peer)
	exec(`UPDATE federation_peers SET enabled = TRUE WHERE id = $1`, peer)
	if count(work) != 0 {
		t.Fatal("an asset and a peer change with no policy queued work")
	}

	var policy string
	if err := sqlDB.QueryRowContext(ctx, `INSERT INTO federation_share_policies (peer_id, level, created_by_user_ref) VALUES ($1, 'library', $2) RETURNING id`,
		peer, owner).Scan(&policy); err != nil {
		t.Fatal(err)
	}
	if n := count(`SELECT count(*) FROM federation_policy_work WHERE kind = 'policy' AND policy_id = $1 AND cause = 'backfill' AND stage = 'linked'`, policy); n != 1 {
		t.Fatalf("a new policy queued %d passes", n)
	}
	exec(`INSERT INTO assets (id, title, asset_type, owner_user_ref, sensitivity) VALUES ($1, 'Two', 1, $2, 'public')`, uuid.NewString(), owner)
	if n := count(`SELECT count(*) FROM federation_policy_work WHERE kind = 'asset'`); n != 1 {
		t.Fatalf("an asset written with a live policy queued %d rows", n)
	}
	if _, err := sqlDB.ExecContext(ctx, `INSERT INTO federation_share_policies (peer_id, level, created_by_user_ref) VALUES ($1, 'rule', $2)`, peer, owner); err == nil {
		t.Fatal("the rule level was admitted before #1792")
	}

	// The marker: only a peer-wide asset or post share with no notes, and
	// never changed after insert.
	var activity string
	if err := sqlDB.QueryRowContext(ctx, `INSERT INTO activities (activity_uri, activity_type, actor_uri, actor_user_ref, payload, source)
		VALUES ('https://fsp.example/activities/1', 'aa:Share', 'https://fsp.example/users/o', $1, '{}'::jsonb, 'local') RETURNING id`, owner).
		Scan(&activity); err != nil {
		t.Fatal(err)
	}
	insertShare := func(kind, target, notes string) error {
		var tgt any
		if target != "" {
			tgt = target
		}
		_, err := sqlDB.ExecContext(ctx, `INSERT INTO federation_shares (grantor_user_ref, object_kind, object_id, peer_id, target_user_url, notes,
			granted_activity_id, policy_made) VALUES ($1, $2, $3, $4, $5, $6, $7, TRUE)`, owner, kind, asset, peer, tgt, notes, activity)
		return err
	}
	for name, err := range map[string]error{
		"a collection": insertShare("collection", "", ""),
		"a recipient":  insertShare("asset", "https://fsp-peer.example/users/x", ""),
		"notes":        insertShare("asset", "", "n"),
	} {
		if err == nil {
			t.Fatalf("a policy-made share with %s was admitted", name)
		}
	}
	if err := insertShare("asset", "", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := sqlDB.ExecContext(ctx, `UPDATE federation_shares SET policy_made = FALSE WHERE object_id = $1`, asset); err == nil {
		t.Fatal("policy_made was changed")
	}

	// Down refuses while a policy, a policy-made share or work exists.
	if _, err := p.DownTo(ctx, 147); err == nil || !strings.Contains(err.Error(), "sharing policies") {
		t.Fatalf("down with a policy: %v", err)
	}
	if v, err := p.GetDBVersion(ctx); err != nil || v != 148 || count(producers) != 12 {
		t.Fatalf("version %d, %v, %d triggers after the refused Down", v, err, count(producers))
	}

	exec(`DELETE FROM federation_shares WHERE object_id = $1`, asset)
	exec(`DELETE FROM federation_share_policies`)
	exec(`DELETE FROM federation_policy_work`)
	if _, err := p.DownTo(ctx, 147); err != nil {
		t.Fatalf("down to 147: %v", err)
	}
	for _, tbl := range tables {
		if tableExists(t, sqlDB, tbl) {
			t.Fatalf("Down left %s", tbl)
		}
	}
	if columnExists(t, sqlDB, "federation_shares", "policy_made") || count(capability) != 0 || count(producers) != 0 || count(functions) != 0 ||
		count(`SELECT count(*) FROM pg_indexes WHERE indexname = 'federation_outbox_queued_peer_idx'`) != 0 {
		t.Fatal("Down left policy objects behind")
	}
	exec(`INSERT INTO assets (id, title, asset_type, owner_user_ref, sensitivity) VALUES ($1, 'Three', 1, $2, 'public')`, uuid.NewString(), owner)

	if _, err := p.UpTo(ctx, 148); err != nil {
		t.Fatalf("up again: %v", err)
	}
	if count(producers) != 12 || count(capability) != 1 || count(work) != 0 || !columnExists(t, sqlDB, "federation_shares", "policy_made") {
		t.Fatal("Up again did not restore the policy objects")
	}
}
