// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// #1575: migration 00108 adds the receiver's measured geometry to a
// received original's file row. Pinned here against a real, fresh
// database:
//
//   - rows written before it read as not measured, and nothing is
//     backfilled;
//   - geometry is written only by the update that verifies a pending
//     original, all three columns together, within 1..65535 and with a
//     bounded attribution; never on another role, never added to or
//     rewritten on an already verified row;
//   - a withdrawal keeps it, and a withdrawal that would change it is
//     refused;
//   - Down drops the columns and restores the 00104 update check, which
//     still refuses a rewrite and still admits a withdrawal; Up again
//     restores the columns empty.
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

const (
	geometryBeforeVersion = 107 // 00107_storage_format_identification_jobs
	geometryAtVersion     = 108 // 00108_federation_received_asset_geometry
)

func TestMigration00108_ReceivedAssetGeometry_UpDownUp(t *testing.T) {
	cfg := freshDatabase(t)
	sqlDB := openCfg(t, cfg)
	ctx := t.Context()
	p := afvhProvider(t, sqlDB)
	if _, err := p.UpTo(ctx, geometryBeforeVersion); err != nil {
		t.Fatalf("up to %d: %v", geometryBeforeVersion, err)
	}

	var ref int64
	if err := sqlDB.QueryRowContext(ctx, `INSERT INTO "user" (username, fullname, approved) VALUES ($1, 'm108', 1) RETURNING ref`,
		"m108-"+uuid.NewString()[:8]).Scan(&ref); err != nil {
		t.Fatal(err)
	}
	var peer string
	if err := sqlDB.QueryRowContext(ctx, `INSERT INTO federation_peers (instance_url, display_name, instance_public_key, enabled, status, handshake_by_user_ref)
		VALUES ($1, 'm108', 'k', TRUE, 'connected', $2) RETURNING id`, "https://m108-"+uuid.NewString()[:8]+".example", ref).Scan(&peer); err != nil {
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
	asset := "https://m108.example/assets/" + uuid.NewString()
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
			VALUES ($1, $2, 'https://m108.example/users/a', $3, gen_random_uuid(), $4, $5, $6, '{}'::jsonb, 'public', 'k', $7) RETURNING id`,
			peer, "https://m108.example/activities/"+uuid.NewString(), asset, asset+"/versions/"+strconv.Itoa(n), n,
			strings.Repeat("0", 64), pred).Scan(&id); err != nil {
			t.Fatal(err)
		}
		for pos, f := range []struct{ role, hash, state string }{{"original", h, "pending"}, {"preservation", hash("c"), "not_transferred"}} {
			if _, err := tx.ExecContext(ctx, `INSERT INTO federation_received_asset_files
				(received_asset_id, position, role, object_hash, size_bytes, checksums, declared_media_type, state)
				VALUES ($1, $2, $3, $4, 10, jsonb_build_array(jsonb_build_object('algorithm', 'sha256', 'value', $4::text)), 'image/png', $5)`,
				id, pos, f.role, f.hash, f.state); err != nil {
				t.Fatal(err)
			}
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		return id
	}
	// complete verifies, identifies and pins id's original (setting extra
	// columns too, when given) and completes it, superseding pred.
	complete := func(id string, h string, pred any, extra string, args ...any) error {
		set := `state = 'verified', verified_at = now(), detected_media_type = 'image/png', detected_by = 'm108'`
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

	// Before 00108: version 1 complete, version 2 pending.
	v1 := newRecord(1, nil, hash("a"))
	if err := complete(v1, hash("a"), nil, ""); err != nil {
		t.Fatalf("version 1: %v", err)
	}
	v2 := newRecord(2, asset+"/versions/1", hash("b"))

	if _, err := p.UpTo(ctx, geometryAtVersion); err != nil {
		t.Fatalf("up to %d: %v", geometryAtVersion, err)
	}
	geometry := func(id string) string {
		t.Helper()
		var w, h sql.NullInt64
		var by sql.NullString
		var state string
		if err := sqlDB.QueryRowContext(ctx, `SELECT pixel_width, pixel_height, geometry_by, state FROM federation_received_asset_files
			WHERE received_asset_id = $1 AND role = 'original'`, id).Scan(&w, &h, &by, &state); err != nil {
			t.Fatal(err)
		}
		if !w.Valid && !h.Valid && !by.Valid {
			return state + " none"
		}
		return state + " " + strconv.FormatInt(w.Int64, 10) + "x" + strconv.FormatInt(h.Int64, 10) + " " + by.String
	}
	if g1, g2 := geometry(v1), geometry(v2); g1 != "verified none" || g2 != "pending none" {
		t.Fatalf("existing rows after Up: %s / %s", g1, g2)
	}

	// Only the verifying update writes geometry, and only a whole, bounded one.
	for name, args := range map[string][]any{
		"width without height":    {40, nil, "m108"},
		"geometry without its by": {40, 30, nil},
		"a zero width":            {0, 30, "m108"},
		"a width over the bound":  {65536, 30, "m108"},
		"a height over the bound": {40, 65536, "m108"},
		"an empty by":             {40, 30, ""},
		"a by over 128 bytes":     {40, 30, strings.Repeat("x", 129)},
	} {
		wantRefused(name, complete(v2, hash("b"), v1, "pixel_width = $2, pixel_height = $3, geometry_by = $4", args...))
	}
	if g := geometry(v2); g != "pending none" {
		t.Fatalf("a refused completion left %s", g)
	}
	if err := complete(v2, hash("b"), v1, "pixel_width = $2, pixel_height = $3, geometry_by = $4", 65535, 30, "m108"); err != nil {
		t.Fatalf("version 2 measured at the bound: %v", err)
	}
	if g := geometry(v2); g != "verified 65535x30 m108" {
		t.Fatalf("version 2: %s", g)
	}
	for name, q := range map[string]string{
		"a measurement rewritten":     `UPDATE federation_received_asset_files SET pixel_width = 64 WHERE received_asset_id = $1 AND role = 'original'`,
		"a measurement removed":       `UPDATE federation_received_asset_files SET pixel_width = NULL, pixel_height = NULL, geometry_by = NULL WHERE received_asset_id = $1 AND role = 'original'`,
		"a claim-only entry measured": `UPDATE federation_received_asset_files SET pixel_width = 1, pixel_height = 1, geometry_by = 'x' WHERE received_asset_id = $1 AND role <> 'original'`,
	} {
		wantRefused(name, inTx(exec(q, v2)))
	}
	wantRefused("a measurement added to an already verified original", inTx(exec(
		`UPDATE federation_received_asset_files SET pixel_width = 1, pixel_height = 1, geometry_by = 'x' WHERE received_asset_id = $1 AND role = 'original'`, v1)))

	// A withdrawal keeps the measurement, and may not change it.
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
	wantRefused("a withdrawal that changes the measurement", withdraw("pixel_width = 1"))
	if err := withdraw(""); err != nil {
		t.Fatalf("withdraw: %v", err)
	}
	if g1, g2 := geometry(v1), geometry(v2); g1 != "withdrawn none" || g2 != "withdrawn 65535x30 m108" {
		t.Fatalf("after the withdrawal: %s / %s", g1, g2)
	}

	present := func() int {
		t.Helper()
		var n int
		if err := sqlDB.QueryRowContext(ctx, `SELECT
			(SELECT count(*) FROM information_schema.columns WHERE table_name = 'federation_received_asset_files'
			   AND column_name IN ('pixel_width', 'pixel_height', 'geometry_by'))
			+ (SELECT count(*) FROM pg_constraint WHERE conname = 'federation_received_asset_files_geometry_check')`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if n := present(); n != 4 {
		t.Fatalf("after Up: %d of the 3 columns and 1 check", n)
	}

	// Down: the columns and check go; the 00104 update check is back and
	// still refuses a rewrite of the file set.
	if _, err := p.DownTo(ctx, geometryBeforeVersion); err != nil {
		t.Fatalf("down to %d: %v", geometryBeforeVersion, err)
	}
	if n := present(); n != 0 {
		t.Fatalf("after Down: %d geometry objects remain", n)
	}
	wantRefused("a file set rewritten under the restored check", inTx(exec(
		`UPDATE federation_received_asset_files SET declared_media_type = 'image/gif' WHERE received_asset_id = $1 AND role = 'original'`, v2)))

	// Up again: the columns are back, empty; nothing is backfilled.
	if _, err := p.UpTo(ctx, geometryAtVersion); err != nil {
		t.Fatalf("up again: %v", err)
	}
	if n := present(); n != 4 {
		t.Fatalf("after Up again: %d", n)
	}
	if g1, g2 := geometry(v1), geometry(v2); g1 != "withdrawn none" || g2 != "withdrawn none" {
		t.Fatalf("after Up again: %s / %s", g1, g2)
	}
}

// A database created at 00108 has the columns and check from the start.
func TestMigration00108_FreshDatabaseHasTheGeometryColumns(t *testing.T) {
	cfg := freshDatabase(t)
	sqlDB := openCfg(t, cfg)
	ctx := t.Context()
	p := afvhProvider(t, sqlDB)
	if _, err := p.UpTo(ctx, geometryAtVersion); err != nil {
		t.Fatalf("up to %d: %v", geometryAtVersion, err)
	}
	var n int
	if err := sqlDB.QueryRowContext(ctx, `SELECT count(*) FROM information_schema.columns WHERE table_name = 'federation_received_asset_files'
		AND column_name IN ('pixel_width', 'pixel_height', 'geometry_by') AND is_nullable = 'YES'`).Scan(&n); err != nil || n != 3 {
		t.Fatalf("%d nullable geometry columns (%v)", n, err)
	}
}
