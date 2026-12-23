// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// #1594: migration 00106 adds format identification history and widens
// asset_preservation_events to format-identification events. Pinned
// against a real, fresh database:
//
//   - a fixity-check event written before 00106 is unchanged by Up, by
//     Down and by Up again, and the fixity-only constraints still bind
//     fixity-check rows;
//   - after Up an identification row and its event can be written, a
//     failure without a complete read is stored with no evidence, a second
//     result for one fingerprint is refused, and the event type, the new
//     columns, the history table, its guard and its result key exist;
//   - Down removes every format-identification event and every
//     identification row (development rollback only), restores the
//     fixity-only event type, and Up again restores everything empty.

package db

import (
	"database/sql"
	"strings"
	"testing"

	"github.com/google/uuid"
)

const (
	formatIDBeforeVersion = 105 // 00105_federation_received_access_work
	formatIDAtVersion     = 106 // 00106_storage_format_identification
)

func TestMigration00106_StorageFormatIdentification_UpDownUpKeepsFixityEvents(t *testing.T) {
	cfg := freshDatabase(t)
	sqlDB := openCfg(t, cfg)
	ctx := t.Context()
	p := afvhProvider(t, sqlDB)
	if _, err := p.UpTo(ctx, formatIDBeforeVersion); err != nil {
		t.Fatalf("migrate up to %d: %v", formatIDBeforeVersion, err)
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

	// A verified local original, its asset, and one fixity-check event.
	hash := strings.Repeat("b", 64)
	exec(`INSERT INTO storage_objects (hash, size_bytes, content_type, backend) VALUES ($1, 10, 'image/png', 'fs')`, hash)
	exec(`INSERT INTO storage_variants (object_hash, variant_key, size_bytes, content_type, content_sha256, content_size_bytes,
		digest_source, generation, fixity_status) VALUES ($1, 'original', 10, 'image/png', $1, 10, 'write', 1, 'verified')`, hash)
	asset := uuid.New()
	exec(`INSERT INTO assets (id, title, asset_type, file_hash) VALUES ($1, 'migration 00106', (SELECT MIN(ref) FROM asset_types), $2)`, asset, hash)
	run := uuid.New()
	exec(`INSERT INTO storage_sweep_runs (id, kind) VALUES ($1, 'checksum_verify')`, run)
	exec(`INSERT INTO asset_preservation_events (asset_id, event_type, outcome, outcome_reason, algorithm, object_hash, variant_key,
		observed_generation, observed_sha256, observed_size_bytes, recorded_sha256, fixity_status, sweep_run_id, sweep_run_ref, agent_name, agent_version)
		VALUES ($1, 'fixity-check', 'success', 'digest_match', 'sha256', $2, 'original', 1, $2, 10, $2, 'verified', $3, $3, 'artist-alley', '0.12.0')`,
		asset, hash, run)
	fixityRow := func() string {
		t.Helper()
		var s string
		if err := sqlDB.QueryRowContext(ctx, `SELECT concat_ws('|', id, asset_id, source, event_type, occurred_at, outcome, outcome_reason, algorithm,
			object_hash, variant_key, observed_generation, observed_sha256, observed_size_bytes, recorded_sha256, fixity_status,
			sweep_run_id, sweep_run_ref, agent_name, agent_version) FROM asset_preservation_events WHERE asset_id = $1 AND event_type = 'fixity-check'`,
			asset).Scan(&s); err != nil {
			t.Fatalf("read fixity event: %v", err)
		}
		return s
	}
	before := fixityRow()

	present := func(stage string, want bool) {
		t.Helper()
		objs := map[string]string{
			"table":         `SELECT count(*) FROM pg_class WHERE relname = 'storage_format_identifications' AND relkind = 'r'`,
			"guard":         `SELECT count(*) FROM pg_trigger WHERE tgname = 'storage_format_identifications_guard_trg'`,
			"key":           `SELECT count(*) FROM pg_indexes WHERE indexname = 'storage_format_identifications_result_key'`,
			"event column":  `SELECT count(*) FROM information_schema.columns WHERE table_name = 'asset_preservation_events' AND column_name = 'format_identification_id'`,
			"event key":     `SELECT count(*) FROM pg_indexes WHERE indexname = 'asset_preservation_events_format_identification_key'`,
			"event binding": `SELECT count(*) FROM pg_trigger WHERE tgname = 'asset_preservation_events_format_identification_trg'`,
		}
		for name, q := range objs {
			if got := count(q) == 1; got != want {
				t.Errorf("%s: %s present = %v, want %v", stage, name, got, want)
			}
		}
	}

	up := func(stage string) {
		t.Helper()
		if _, err := p.UpTo(ctx, formatIDAtVersion); err != nil {
			t.Fatalf("%s: migrate up to %d: %v", stage, formatIDAtVersion, err)
		}
		present(stage, true)
		if got := fixityRow(); got != before {
			t.Fatalf("%s: fixity event changed:\n%s\n%s", stage, before, got)
		}
		// The fixity-only reason binding still applies to fixity rows.
		if _, err := sqlDB.ExecContext(ctx, `INSERT INTO asset_preservation_events (asset_id, event_type, outcome, outcome_reason, object_hash,
			variant_key, observed_generation, fixity_status, agent_name) VALUES ($1, 'fixity-check', 'success', 'missing_object', $2, 'original', 1, 'missing', 'artist-alley')`,
			asset, hash); err == nil {
			t.Fatalf("%s: a fixity event with a mismatched outcome was accepted", stage)
		}
		// A verified identification and its event.
		var fi uuid.UUID
		if err := sqlDB.QueryRowContext(ctx, `INSERT INTO storage_format_identifications (object_hash, observed_sha256, observed_size_bytes,
			observed_generation, tool, tool_version, fingerprint, signature_sha256, outcome, reason, puid, format_name, basis)
			VALUES ($1, $1, 10, 1, 'siegfried', '1.11.9', $2, $3, 'identified', 'unique_byte_match', 'fmt/11', 'Portable Network Graphics', 'byte match at 0, 8')
			RETURNING id`, hash, "formatid-v1:"+strings.Repeat("a", 64), strings.Repeat("c", 64)).Scan(&fi); err != nil {
			t.Fatalf("%s: insert identification: %v", stage, err)
		}
		exec(`INSERT INTO asset_preservation_events (asset_id, event_type, occurred_at, outcome, outcome_reason, algorithm, object_hash,
			variant_key, observed_generation, observed_sha256, observed_size_bytes, fixity_status, agent_name, agent_version, format_identification_id, puid)
			SELECT $1, 'format-identification', observed_at, 'success', 'unique_byte_match', 'sha256', object_hash, 'original',
			       observed_generation, object_hash, observed_size_bytes, 'verified', tool, tool_version, id, puid
			FROM storage_format_identifications WHERE id = $2`, asset, fi)
		if n := count(`SELECT count(*) FROM asset_preservation_events WHERE asset_id = $1 AND event_type = 'format-identification'`, asset); n != 1 {
			t.Fatalf("%s: %d format events", stage, n)
		}
		// A failure without a complete read carries no evidence; a second
		// result for the same fingerprint is refused by the result key.
		exec(`INSERT INTO storage_format_identifications (object_hash, observed_generation, tool, tool_version, fingerprint,
			signature_sha256, outcome, reason) VALUES ($1, 1, 'siegfried', '1.11.9', $2, $3, 'failed', 'too_large')`,
			hash, "formatid-v1:"+strings.Repeat("d", 64), strings.Repeat("c", 64))
		refused(t, sqlDB, `INSERT INTO storage_format_identifications (object_hash, observed_generation, tool, tool_version, fingerprint,
			signature_sha256, outcome, reason) VALUES ($1, 1, 'siegfried', '1.11.9', $2, $3, 'failed', 'timeout')`,
			hash, "formatid-v1:"+strings.Repeat("d", 64), strings.Repeat("c", 64))
	}
	up("after Up")

	if _, err := p.DownTo(ctx, formatIDBeforeVersion); err != nil {
		t.Fatalf("migrate down to %d: %v", formatIDBeforeVersion, err)
	}
	present("after Down", false)
	if got := fixityRow(); got != before {
		t.Fatalf("after Down: fixity event changed:\n%s\n%s", before, got)
	}
	if n := count(`SELECT count(*) FROM asset_preservation_events WHERE asset_id = $1`, asset); n != 1 {
		t.Fatalf("after Down: %d events, want only the fixity event", n)
	}
	refused(t, sqlDB, `INSERT INTO asset_preservation_events (asset_id, event_type, outcome, outcome_reason, object_hash, variant_key,
		observed_generation, fixity_status, agent_name) VALUES ($1, 'format-identification', 'success', 'digest_match', $2, 'original', 1, 'verified', 'artist-alley')`,
		asset, hash)
	// The append-only trigger is back on after Down.
	refused(t, sqlDB, `DELETE FROM asset_preservation_events WHERE asset_id = $1`, asset)

	up("after Up again")
	if n := count(`SELECT count(*) FROM storage_format_identifications`); n != 2 {
		t.Fatalf("after Up again: %d identifications, want only the two just written", n)
	}
}

func refused(t *testing.T, sqlDB *sql.DB, q string, args ...any) {
	t.Helper()
	if _, err := sqlDB.ExecContext(t.Context(), q, args...); err == nil {
		t.Fatalf("accepted: %s", q)
	}
}
