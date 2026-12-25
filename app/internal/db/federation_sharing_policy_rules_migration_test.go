// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

package db

import (
	"strings"
	"testing"

	"github.com/google/uuid"
)

// TestMigration00149_FederationSharingPolicyRules_UpDownUp (#1792, ADR 0111
// sections 8, 12 and 14): at 148 the rule level and criteria do not exist;
// Up adds the rule level, the criteria table, the new suspension reason and
// four producers (invoker functions). With no criterion naming a field a
// value write on it queues nothing, even with a live policy; a criterion
// queues its policy's pass, and a value write on its field then queues the
// asset; deleting the named field queues the policy's pass. Down refuses
// while a criterion or a rule policy exists and changes nothing; with none
// it removes everything; Up again restores it.
func TestMigration00149_FederationSharingPolicyRules_UpDownUp(t *testing.T) {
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
	const producers = `SELECT count(*) FROM pg_trigger WHERE NOT tgisinternal AND tgname IN
		('federation_policy_value_changed', 'federation_policy_criterion_changed', 'federation_policy_field_deleted', 'federation_policy_state_deleted')`
	const functions = `SELECT count(*) FROM pg_proc WHERE proname IN
		('federation_policy_field_named', 'federation_policy_value_changed', 'federation_policy_criterion_changed', 'federation_policy_reference_deleted')
		AND NOT prosecdef`
	assetWork := func(asset string) int {
		return count(`SELECT count(*) FROM federation_policy_work WHERE kind = 'asset' AND asset_id = $1`, asset)
	}

	if _, err := p.UpTo(ctx, 148); err != nil {
		t.Fatalf("up to 148: %v", err)
	}
	var owner int64
	if err := sqlDB.QueryRowContext(ctx, `INSERT INTO "user" (username, fullname, approved) VALUES ('fspr-owner', 'Owner', 1) RETURNING ref`).
		Scan(&owner); err != nil {
		t.Fatal(err)
	}
	var peer, field, other string
	if err := sqlDB.QueryRowContext(ctx, `INSERT INTO federation_peers (instance_url, display_name, instance_public_key, trust_tier,
		    enabled, status, handshake_by_user_ref, capabilities)
		VALUES ('https://fspr-peer.example', 'peer', 'k', 'auto-sync', TRUE, 'connected', $1, '["share-lifecycle-1"]'::jsonb) RETURNING id`, owner).
		Scan(&peer); err != nil {
		t.Fatal(err)
	}
	for code, dst := range map[string]*string{"fspr_stage": &field, "fspr_other": &other} {
		if err := sqlDB.QueryRowContext(ctx, `INSERT INTO field_definition (code, label, type) VALUES ($1, $1, 'text') RETURNING id`, code).
			Scan(dst); err != nil {
			t.Fatal(err)
		}
	}
	if tableExists(t, sqlDB, "federation_share_policy_criteria") || count(producers) != 0 || count(functions) != 0 {
		t.Fatal("rule objects exist at 148")
	}

	if _, err := p.UpTo(ctx, 149); err != nil {
		t.Fatalf("up to 149: %v", err)
	}
	if !tableExists(t, sqlDB, "federation_share_policy_criteria") || count(producers) != 4 || count(functions) != 4 {
		t.Fatalf("after Up: criteria table %v, %d producers, %d invoker functions; want 4 and 4",
			tableExists(t, sqlDB, "federation_share_policy_criteria"), count(producers), count(functions))
	}
	// The policy producers on asset_field_value fire after the 00145 and
	// 00100 producers of the same event (name order, ADR 0111 section 14).
	var order []string
	rows, err := sqlDB.QueryContext(ctx, `SELECT tgname FROM pg_trigger WHERE tgrelid = 'asset_field_value'::regclass AND NOT tgisinternal
		AND tgname IN ('federation_fields_value_changed', 'federation_metadata_value_changed', 'federation_policy_value_changed') ORDER BY tgname`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var n string
		_ = rows.Scan(&n)
		order = append(order, n)
	}
	rows.Close()
	if strings.Join(order, ",") != "federation_fields_value_changed,federation_metadata_value_changed,federation_policy_value_changed" {
		t.Fatalf("asset_field_value producers fire in the order %v", order)
	}

	asset := uuid.NewString()
	exec(`INSERT INTO assets (id, title, asset_type, owner_user_ref, sensitivity) VALUES ($1, 'One', 1, $2, 'public')`, asset, owner)
	var library string
	if err := sqlDB.QueryRowContext(ctx, `INSERT INTO federation_share_policies (peer_id, level, created_by_user_ref) VALUES ($1, 'library', $2) RETURNING id`,
		peer, owner).Scan(&library); err != nil {
		t.Fatal(err)
	}
	exec(`DELETE FROM federation_policy_work`)
	// A live policy, but no criterion names the field: nothing queued.
	exec(`INSERT INTO asset_field_value (asset_id, field_id, value_text) VALUES ($1, $2, 'Final')`, asset, field)
	if n := assetWork(asset); n != 0 {
		t.Fatalf("a value write on a field no criterion names queued %d rows", n)
	}

	var rule string
	if err := sqlDB.QueryRowContext(ctx, `INSERT INTO federation_share_policies (peer_id, level, created_by_user_ref) VALUES ($1, 'rule', $2) RETURNING id`,
		peer, owner).Scan(&rule); err != nil {
		t.Fatalf("the rule level: %v", err)
	}
	exec(`DELETE FROM federation_policy_work`)
	exec(`INSERT INTO federation_share_policy_criteria (policy_id, mode, kind, position, field_id, value_column, value_texts)
		VALUES ($1, 'include', 'field_value', 0, $2, 'value_text', ARRAY['Final'])`, rule, field)
	if n := count(`SELECT count(*) FROM federation_policy_work WHERE kind = 'policy' AND policy_id = $1 AND stage = 'linked'`, rule); n != 1 {
		t.Fatalf("a criterion queued %d passes of its policy", n)
	}
	exec(`UPDATE asset_field_value SET value_text = 'Locked' WHERE asset_id = $1 AND field_id = $2`, asset, field)
	if n := assetWork(asset); n != 1 {
		t.Fatalf("a value write on a named field queued %d rows, want 1", n)
	}
	exec(`INSERT INTO asset_field_value (asset_id, field_id, value_text) VALUES ($1, $2, 'x')`, asset, other)
	if n := assetWork(asset); n != 1 {
		t.Fatalf("a value write on another field queued work: %d rows", n)
	}

	// The shape CHECK: one typed array, matching value_column, never empty.
	for name, q := range map[string]string{
		"an empty value set":        `INSERT INTO federation_share_policy_criteria (policy_id, mode, kind, position, field_id, value_column, value_texts) VALUES ($1, 'exclude', 'field_value', 9, $2, 'value_text', '{}')`,
		"a value in the wrong type": `INSERT INTO federation_share_policy_criteria (policy_id, mode, kind, position, field_id, value_column, value_nums) VALUES ($1, 'exclude', 'field_value', 9, $2, 'value_text', ARRAY[1.0])`,
		"no value column":           `INSERT INTO federation_share_policy_criteria (policy_id, mode, kind, position, field_id, value_texts) VALUES ($1, 'exclude', 'field_value', 9, $2, ARRAY['a'])`,
		"a state with a field":      `INSERT INTO federation_share_policy_criteria (policy_id, mode, kind, position, field_id, state_ids) VALUES ($1, 'exclude', 'workflow_state', 9, $2, ARRAY[gen_random_uuid()])`,
	} {
		if _, err := sqlDB.ExecContext(ctx, q, rule, field); err == nil {
			t.Fatalf("the criteria table admitted %s", name)
		}
	}

	// Deleting the named field queues the rule's pass (it is suspended).
	exec(`DELETE FROM federation_policy_work`)
	exec(`DELETE FROM field_definition WHERE id = $1`, field)
	if n := count(`SELECT count(*) FROM federation_policy_work WHERE kind = 'policy' AND policy_id = $1`, rule); n != 1 {
		t.Fatalf("deleting the named field queued %d passes", n)
	}
	if n := count(`SELECT count(*) FROM federation_policy_work WHERE kind = 'policy' AND policy_id = $1`, library); n != 0 {
		t.Fatalf("deleting a field queued %d passes of a policy that does not name it", n)
	}
	if n := count(`SELECT count(*) FROM federation_share_policy_criteria WHERE policy_id = $1`, rule); n != 1 {
		t.Fatalf("the criterion of a deleted field went with it: %d left", n)
	}

	// Down refuses while a criterion or a rule policy exists.
	if _, err := p.DownTo(ctx, 148); err == nil || !strings.Contains(err.Error(), "criteria exist") {
		t.Fatalf("down with a rule: %v", err)
	}
	if v, err := p.GetDBVersion(ctx); err != nil || v != 149 || count(producers) != 4 {
		t.Fatalf("version %d, %v, %d producers after the refused Down", v, err, count(producers))
	}
	exec(`DELETE FROM federation_share_policies`)
	exec(`DELETE FROM federation_policy_work`)
	if _, err := p.DownTo(ctx, 148); err != nil {
		t.Fatalf("down to 148: %v", err)
	}
	if tableExists(t, sqlDB, "federation_share_policy_criteria") || count(producers) != 0 || count(functions) != 0 {
		t.Fatal("Down left rule objects behind")
	}
	if _, err := sqlDB.ExecContext(ctx, `INSERT INTO federation_share_policies (peer_id, level, created_by_user_ref) VALUES ($1, 'rule', $2)`, peer, owner); err == nil {
		t.Fatal("the rule level is admitted after Down")
	}

	if _, err := p.UpTo(ctx, 149); err != nil {
		t.Fatalf("up again: %v", err)
	}
	if !tableExists(t, sqlDB, "federation_share_policy_criteria") || count(producers) != 4 || count(functions) != 4 {
		t.Fatal("Up again did not restore the rule objects")
	}
}
