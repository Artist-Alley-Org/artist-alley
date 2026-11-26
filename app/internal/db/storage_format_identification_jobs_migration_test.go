// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// #1594: migration 00107 requests format identification jobs. Pinned
// against a real, fresh database:
//
//   - an object already eligible before 00107 is not queued by it (no
//     backfill);
//   - after Up a new local asset version on a verified original queues
//     one job (object_hash only), and the triggers, functions (rev871:
//     the claim-coordinated request and the per-object lock) and type
//     concurrency exist;
//   - Down removes them and this type's unfinished jobs; a new asset then
//     queues nothing; Up again restores them.

package db

import (
	"strings"
	"testing"

	"github.com/google/uuid"
)

const (
	formatIDJobsBeforeVersion = 106 // 00106_storage_format_identification
	formatIDJobsAtVersion     = 107 // 00107_storage_format_identification_jobs
)

func TestMigration00107_StorageFormatIdentificationJobs_NoBackfillAndUpDownUp(t *testing.T) {
	cfg := freshDatabase(t)
	sqlDB := openCfg(t, cfg)
	ctx := t.Context()
	p := afvhProvider(t, sqlDB)
	if _, err := p.UpTo(ctx, formatIDJobsBeforeVersion); err != nil {
		t.Fatalf("migrate up to %d: %v", formatIDJobsBeforeVersion, err)
	}
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := sqlDB.ExecContext(ctx, q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	count := func(q string, args ...any) int {
		t.Helper()
		var n int
		if err := sqlDB.QueryRowContext(ctx, q, args...).Scan(&n); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		return n
	}
	hash := strings.Repeat("f", 64)
	exec(`INSERT INTO storage_objects (hash, size_bytes, content_type, backend) VALUES ($1, 10, 'image/png', 'fs')`, hash)
	exec(`INSERT INTO storage_variants (object_hash, variant_key, size_bytes, content_type, content_sha256, content_size_bytes,
		digest_source, generation, fixity_status) VALUES ($1, 'original', 10, 'image/png', $1, 10, 'write', 1, 'verified')`, hash)
	newAsset := func() {
		t.Helper()
		exec(`INSERT INTO assets (id, title, asset_type, file_hash) VALUES ($1, 'migration 00107', (SELECT MIN(ref) FROM asset_types), $2)`, uuid.New(), hash)
	}
	newAsset() // eligible before 00107
	jobsFor := func() int {
		t.Helper()
		return count(`SELECT count(*) FROM jobs WHERE type = 'storage.format_identify' AND payload->>'object_hash' = $1`, hash)
	}
	present := func(stage string, want bool) {
		t.Helper()
		for name, q := range map[string]string{
			"enqueue":          `SELECT count(*) FROM pg_proc WHERE proname = 'storage_format_identify_enqueue'`,
			"original trigger": `SELECT count(*) FROM pg_trigger WHERE tgname = 'storage_format_identify_on_original_trg'`,
			"version trigger":  `SELECT count(*) FROM pg_trigger WHERE tgname = 'storage_format_identify_on_version_trg'`,
			"concurrency":      `SELECT count(*) FROM system_config WHERE key = 'jobs.type_concurrency.storage.format_identify'`,
			// rev871: the request holds a pending job against a claim
			// (FOR KEY SHARE) and never stops at a loop bound without
			// raising; both triggers take the per-object lock first.
			"coordinated enqueue": `SELECT count(*) FROM pg_proc WHERE proname = 'storage_format_identify_enqueue'
				AND prosrc LIKE '%FOR KEY SHARE%' AND prosrc LIKE '%RAISE EXCEPTION%' AND prosrc NOT LIKE '%i >= 8%'`,
			"locking triggers": `SELECT CASE WHEN count(*) = 2 THEN 1 ELSE 0 END FROM pg_proc
				WHERE proname IN ('storage_format_identify_on_original', 'storage_format_identify_on_version')
				AND prosrc LIKE '%pg_advisory_xact_lock(hashtextextended(''storage-format-identify:''%'`,
		} {
			if got := count(q) == 1; got != want {
				t.Errorf("%s: %s present = %v, want %v", stage, name, got, want)
			}
		}
	}

	up := func(stage string) {
		t.Helper()
		if _, err := p.UpTo(ctx, formatIDJobsAtVersion); err != nil {
			t.Fatalf("%s: migrate up to %d: %v", stage, formatIDJobsAtVersion, err)
		}
		present(stage, true)
		if n := jobsFor(); n != 0 {
			t.Fatalf("%s: %d jobs before any new asset (no backfill)", stage, n)
		}
		newAsset()
		if n := count(`SELECT count(*) FROM jobs WHERE type = 'storage.format_identify' AND payload = jsonb_build_object('object_hash', $1::text)
			AND idempotency_key = 'format-identify:' || $1 AND status = 'pending' AND max_attempts = 3`, hash); n != 1 {
			t.Fatalf("%s: %d matching jobs after a new asset, want 1", stage, n)
		}
	}
	up("after Up")

	if _, err := p.DownTo(ctx, formatIDJobsBeforeVersion); err != nil {
		t.Fatalf("migrate down to %d: %v", formatIDJobsBeforeVersion, err)
	}
	present("after Down", false)
	if n := jobsFor(); n != 0 {
		t.Fatalf("after Down: %d unfinished jobs kept", n)
	}
	newAsset()
	if n := jobsFor(); n != 0 {
		t.Fatalf("after Down: a new asset queued %d jobs", n)
	}
	up("after Up again")
}
