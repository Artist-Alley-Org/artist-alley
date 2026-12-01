// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// #1575: migration 00109 adds the receiver's display validation to a
// received original's file row. Pinned here against a real, fresh
// database:
//
//   - rows written before it read as not validated, and nothing is
//     backfilled;
//   - a value is written only by the update that verifies a pending
//     original, only on an original this instance identified as a JPEG
//     and measured, with a bounded attribution; never on another role,
//     never added to or rewritten on an already verified row; an original
//     with no identification at all is refused by the display check at
//     the verifying update itself (NULL is not passed as UNKNOWN);
//   - a withdrawal keeps it, and a withdrawal that would change it is
//     refused;
//   - Down drops the column and restores the 00108 update check, which
//     still keeps the geometry on a withdrawal and still refuses a
//     rewrite; Up again restores the column empty.
//
// Skips without AA_DB_PASSWORD, like the other migration tests.

package db

import (
	"database/sql"
	"strconv"
	"strings"
	"testing"

	"github.com/google/uuid"
)

const displayAtVersion = 109 // 00109_federation_received_asset_display_validation

func TestMigration00109_ReceivedAssetDisplayValidation_UpDownUp(t *testing.T) {
	cfg := freshDatabase(t)
	sqlDB := openCfg(t, cfg)
	ctx := t.Context()
	p := afvhProvider(t, sqlDB)
	if _, err := p.UpTo(ctx, geometryAtVersion); err != nil {
		t.Fatalf("up to %d: %v", geometryAtVersion, err)
	}

	var ref int64
	if err := sqlDB.QueryRowContext(ctx, `INSERT INTO "user" (username, fullname, approved) VALUES ($1, 'm109', 1) RETURNING ref`,
		"m109-"+uuid.NewString()[:8]).Scan(&ref); err != nil {
		t.Fatal(err)
	}
	var peer string
	if err := sqlDB.QueryRowContext(ctx, `INSERT INTO federation_peers (instance_url, display_name, instance_public_key, enabled, status, handshake_by_user_ref)
		VALUES ($1, 'm109', 'k', TRUE, 'connected', $2) RETURNING id`, "https://m109-"+uuid.NewString()[:8]+".example", ref).Scan(&peer); err != nil {
		t.Fatal(err)
	}
	hash := func(c string) string { return strings.Repeat(c, 64) }
	for _, h := range []string{hash("a"), hash("b"), hash("c")} {
		if _, err := sqlDB.ExecContext(ctx, `INSERT INTO storage_objects (hash, size_bytes, backend) VALUES ($1, 10, 'fs')`, h); err != nil {
			t.Fatal(err)
		}
	}
	type stmt struct {
		q    string
		args []any
	}
	exec := func(q string, args ...any) stmt { return stmt{q, args} }
	inTx := func(stmts ...stmt) error {
		tx, err := sqlDB.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback() //nolint:errcheck
		for _, s := range stmts {
			if _, err := tx.ExecContext(ctx, s.q, s.args...); err != nil {
				return err
			}
		}
		return tx.Commit()
	}
	wantRefused := func(what string, err error) {
		t.Helper()
		if err == nil {
			t.Fatalf("%s: accepted", what)
		}
	}
	asset := "https://m109.example/assets/" + uuid.NewString()
	// newRecord inserts version n of the asset as a pending record with
	// an original (h) and a preservation claim (hash "c").
	newRecord := func(n int, pred any, h string) string {
		t.Helper()
		tx, err := sqlDB.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback() //nolint:errcheck
		var id string
		if err := tx.QueryRowContext(ctx, `INSERT INTO federation_received_assets
			(peer_id, activity_uri, actor_uri, origin_asset_uri, origin_asset_id, version_uri, version_number,
			 file_set_sha256, record, sensitivity, signer_key_id, predecessor_version_uri)
			VALUES ($1, $2, 'https://m109.example/users/a', $3, gen_random_uuid(), $4, $5, $6, '{}'::jsonb, 'public', 'k', $7) RETURNING id`,
			peer, "https://m109.example/activities/"+uuid.NewString(), asset, asset+"/versions/"+strconv.Itoa(n), n,
			strings.Repeat("0", 64), pred).Scan(&id); err != nil {
			t.Fatal(err)
		}
		for pos, f := range []struct{ role, hash, state string }{{"original", h, "pending"}, {"preservation", hash("c"), "not_transferred"}} {
			if _, err := tx.ExecContext(ctx, `INSERT INTO federation_received_asset_files
				(received_asset_id, position, role, object_hash, size_bytes, checksums, declared_media_type, state)
				VALUES ($1, $2, $3, $4, 10, jsonb_build_array(jsonb_build_object('algorithm', 'sha256', 'value', $4::text)), 'image/jpeg', $5)`,
				id, pos, f.role, f.hash, f.state); err != nil {
				t.Fatal(err)
			}
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		return id
	}
	// complete verifies, identifies as detected and pins id's original
	// (setting extra columns too, when given) and completes it,
	// superseding pred.
	complete := func(id, h, detected string, pred any, extra string, args ...any) error {
		set := `state = 'verified', verified_at = now(), detected_media_type = '` + detected + `', detected_by = 'm109'`
		if extra != "" {
			set += ", " + extra
		}
		stmts := []stmt{
			exec(`INSERT INTO storage_pins (object_hash, pin_subject_type, pin_subject_id) VALUES ($1, 'federation_received_asset', $2)`, h, id),
			exec(`UPDATE federation_received_asset_files SET `+set+` WHERE received_asset_id = $1 AND role = 'original'`, append([]any{id}, args...)...),
		}
		if pred != nil {
			stmts = append(stmts, exec(`UPDATE federation_received_assets SET state = 'superseded', superseded_at = now() WHERE id = $1`, pred))
		}
		stmts = append(stmts, exec(`UPDATE federation_received_assets SET state = 'complete', completed_at = now(),
			authorizing_grant_id = gen_random_uuid(), predecessor_id = $2 WHERE id = $1`, id, pred))
		return inTx(stmts...)
	}

	// Before 00109: version 1 complete and measured (a JPEG), version 2
	// pending.
	v1 := newRecord(1, nil, hash("a"))
	if err := complete(v1, hash("a"), "image/jpeg", nil, "pixel_width = 40, pixel_height = 30, geometry_by = 'm109'"); err != nil {
		t.Fatalf("version 1: %v", err)
	}
	v2 := newRecord(2, asset+"/versions/1", hash("b"))

	if _, err := p.UpTo(ctx, displayAtVersion); err != nil {
		t.Fatalf("up to %d: %v", displayAtVersion, err)
	}
	shown := func(id string) string {
		t.Helper()
		var by sql.NullString
		var w sql.NullInt64
		var state string
		if err := sqlDB.QueryRowContext(ctx, `SELECT display_validated_by, pixel_width, state FROM federation_received_asset_files
			WHERE received_asset_id = $1 AND role = 'original'`, id).Scan(&by, &w, &state); err != nil {
			t.Fatal(err)
		}
		g := "unmeasured"
		if w.Valid {
			g = "measured"
		}
		if !by.Valid {
			return state + " " + g + " unvalidated"
		}
		return state + " " + g + " " + by.String
	}
	if s1, s2 := shown(v1), shown(v2); s1 != "verified measured unvalidated" || s2 != "pending unmeasured unvalidated" {
		t.Fatalf("existing rows after Up: %s / %s", s1, s2)
	}

	// The display check refuses a validation on an original with no
	// identification at the verifying UPDATE itself, before any completion
	// of the record is attempted (the completion-time consistency check
	// would refuse it later anyway, and must not be what is tested here).
	// The same update without the validation is accepted by the statement.
	verifying := func(display any) error {
		t.Helper()
		tx, err := sqlDB.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback() //nolint:errcheck
		_, err = tx.ExecContext(ctx, `UPDATE federation_received_asset_files
			SET state = 'verified', verified_at = now(), detected_media_type = NULL, detected_by = NULL,
			    pixel_width = 40, pixel_height = 30, geometry_by = 'm109', display_validated_by = $2
			WHERE received_asset_id = $1 AND role = 'original'`, v2, display)
		return err
	}
	if err := verifying("m109"); err == nil || !strings.Contains(err.Error(), "federation_received_asset_files_display_check") {
		t.Fatalf("a validation on an unidentified original: %v, want the display check", err)
	}
	if err := verifying(nil); err != nil {
		t.Fatalf("the same verifying update without a validation: %v", err)
	}
	var def string
	if err := sqlDB.QueryRowContext(ctx, `SELECT pg_get_constraintdef(oid) FROM pg_constraint
		WHERE conname = 'federation_received_asset_files_display_check'`).Scan(&def); err != nil ||
		!strings.Contains(def, "NOT (detected_media_type IS DISTINCT FROM 'image/jpeg'::text)") {
		t.Fatalf("the display check is %q (%v), want a null-rejecting type test", def, err)
	}

	// Only the verifying update writes it, only on a measured JPEG
	// original, with a bounded attribution.
	geom := "pixel_width = 40, pixel_height = 30, geometry_by = 'm109'"
	for name, c := range map[string]struct {
		detected, extra string
		args            []any
	}{
		"on a PNG":                {"image/png", geom + ", display_validated_by = $2", []any{"m109"}},
		"without geometry":        {"image/jpeg", "display_validated_by = $2", []any{"m109"}},
		"an empty attribution":    {"image/jpeg", geom + ", display_validated_by = $2", []any{""}},
		"an attribution over 128": {"image/jpeg", geom + ", display_validated_by = $2", []any{strings.Repeat("x", 129)}},
	} {
		wantRefused(name, complete(v2, hash("b"), c.detected, v1, c.extra, c.args...))
	}
	if s := shown(v2); s != "pending unmeasured unvalidated" {
		t.Fatalf("a refused completion left %s", s)
	}
	if err := complete(v2, hash("b"), "image/jpeg", v1, geom+", display_validated_by = $2", "m109"); err != nil {
		t.Fatalf("version 2 validated: %v", err)
	}
	if s := shown(v2); s != "verified measured m109" {
		t.Fatalf("version 2: %s", s)
	}
	for name, q := range map[string]string{
		"a validation rewritten":        `UPDATE federation_received_asset_files SET display_validated_by = 'other' WHERE received_asset_id = $1 AND role = 'original'`,
		"a validation removed":          `UPDATE federation_received_asset_files SET display_validated_by = NULL WHERE received_asset_id = $1 AND role = 'original'`,
		"a claim-only entry validated":  `UPDATE federation_received_asset_files SET display_validated_by = 'x' WHERE received_asset_id = $1 AND role <> 'original'`,
		"geometry rewritten under 0109": `UPDATE federation_received_asset_files SET pixel_width = 64 WHERE received_asset_id = $1 AND role = 'original'`,
	} {
		wantRefused(name, inTx(exec(q, v2)))
	}
	wantRefused("a validation added to an already verified original", inTx(exec(
		`UPDATE federation_received_asset_files SET display_validated_by = 'x' WHERE received_asset_id = $1 AND role = 'original'`, v1)))

	// A withdrawal keeps the validation, and may not change it.
	withdraw := func(change string) error {
		set := "state = 'withdrawn'"
		if change != "" {
			set += ", " + change
		}
		return inTx(
			exec(`SELECT federation_received_asset_release_pins(ARRAY[$1::text, $2::text])`, v1, v2),
			exec(`UPDATE federation_received_assets SET state = 'withdrawn', reason = 'withdrawn', withdrawn_at = now() WHERE id IN ($1, $2)`, v1, v2),
			exec(`UPDATE federation_received_asset_files SET `+set+` WHERE received_asset_id IN ($1, $2) AND role = 'original'`, v1, v2),
		)
	}
	wantRefused("a withdrawal that removes the validation", withdraw("display_validated_by = NULL"))
	wantRefused("a withdrawal that adds a validation", withdraw("display_validated_by = 'm109'"))
	if err := withdraw(""); err != nil {
		t.Fatalf("withdraw: %v", err)
	}
	if s1, s2 := shown(v1), shown(v2); s1 != "withdrawn measured unvalidated" || s2 != "withdrawn measured m109" {
		t.Fatalf("after the withdrawal: %s / %s", s1, s2)
	}

	present := func() int {
		t.Helper()
		var n int
		if err := sqlDB.QueryRowContext(ctx, `SELECT
			(SELECT count(*) FROM information_schema.columns WHERE table_name = 'federation_received_asset_files'
			   AND column_name = 'display_validated_by' AND is_nullable = 'YES')
			+ (SELECT count(*) FROM pg_constraint WHERE conname = 'federation_received_asset_files_display_check')`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if n := present(); n != 2 {
		t.Fatalf("after Up: %d of the column and its check", n)
	}

	// Down: the column and check go; the 00108 update check is back: it
	// still refuses a rewrite of the file set and of the geometry.
	if _, err := p.DownTo(ctx, geometryAtVersion); err != nil {
		t.Fatalf("down to %d: %v", geometryAtVersion, err)
	}
	if n := present(); n != 0 {
		t.Fatalf("after Down: %d display objects remain", n)
	}
	wantRefused("a file set rewritten under the restored check", inTx(exec(
		`UPDATE federation_received_asset_files SET declared_media_type = 'image/gif' WHERE received_asset_id = $1 AND role = 'original'`, v2)))
	wantRefused("a geometry rewritten under the restored check", inTx(exec(
		`UPDATE federation_received_asset_files SET pixel_width = 64 WHERE received_asset_id = $1 AND role = 'original'`, v2)))
	var src string
	if err := sqlDB.QueryRowContext(ctx, `SELECT prosrc FROM pg_proc WHERE proname = 'federation_received_asset_files_update_check'`).Scan(&src); err != nil ||
		strings.Contains(src, "display_validated_by") || !strings.Contains(src, "NEW.geometry_by IS NOT DISTINCT FROM OLD.geometry_by") {
		t.Fatalf("the restored update check is not 00108's (%v)", err)
	}

	// Up again: the column is back, empty; nothing is backfilled.
	if _, err := p.UpTo(ctx, displayAtVersion); err != nil {
		t.Fatalf("up again: %v", err)
	}
	if n := present(); n != 2 {
		t.Fatalf("after Up again: %d", n)
	}
	if s1, s2 := shown(v1), shown(v2); s1 != "withdrawn measured unvalidated" || s2 != "withdrawn measured unvalidated" {
		t.Fatalf("after Up again: %s / %s", s1, s2)
	}
}
