// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// #1581 (ADR 0105, proposed), capture only: migrations 00112 and 00113 add
// the verified actor key pair to federation_inbox and validate its shape
// check in a separate step. Pinned against real, fresh databases, using
// the two historical inbox inserts these migrations were written for:
// the one #1581's capture commit introduced (9ab3d7f7,
// federation/inbox/queries.sql InsertInbox) and, for an older binary,
// the one it replaced (its parent c0ab8576). Both are fixed text, so a
// later change to the live statement cannot change these fixtures:
//
//   - 00112 on a populated table: both columns nullable with no default,
//     every existing row kept byte for byte with a NULL pair, and the
//     named check present but NOT VALID;
//   - the check already holds for new and updated rows at 00112: both NULL
//     (an older binary's insert) or a lifetime >= 1 with a 32-octet key
//     pass, every half-populated or out-of-range pair fails;
//   - a duplicate insert never replaces the stored capture;
//   - 00113 validates the check with an unchanged predicate; its down
//     returns it to NOT VALID with the identical predicate and no row
//     change; 00112's down drops only the pair and the check, keeping
//     every row; up again works;
//   - the remote actor and key observation tables are never touched;
//   - each step waits at most five seconds for its lock, then rolls back
//     with nothing applied and can be run again; an ordinary inbox write
//     in flight does not block 00113.
//
// Skips without AA_DB_PASSWORD, like the other migration tests.

package db

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/pressly/goose/v3"
)

const (
	inboxCaptureBeforeVersion   = 111 // 00111_federation_remote_actor_key_lifetime
	inboxCaptureAddVersion      = 112 // 00112_federation_inbox_verified_actor_key
	inboxCaptureValidateVersion = 113 // 00113_validate_federation_inbox_verified_actor_key
	inboxCaptureCheck           = "federation_inbox_verified_actor_key_check"
)

// insertInboxBefore00112 is the older binary's inbox insert: InsertInbox
// as federation/inbox/queries.sql held it at c0ab8576, the parent of the
// capture commit, without its comment lines.
const insertInboxBefore00112 = `INSERT INTO federation_inbox (
    activity_uri,
    peer_id,
    actor_uri,
    activity_type,
    object_kind,
    object_id,
    envelope_json,
    http_sig_key
)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
RETURNING id, activity_uri, peer_id, actor_uri, activity_type,
          object_kind, object_id, envelope_json, http_sig_key,
          received_at, status, reject_reason, dispatch_attempts,
          last_attempt_at, last_error, processed_at,
          correlation_activity_id, created_at, updated_at, was_encrypted, decrypted_with_key_version;`

// insertInboxCapture is the capture binary's inbox insert: InsertInbox as
// the capture commit 9ab3d7f7 wrote it, without its comment lines, with
// the verified actor key pair as $9 and $10.
const insertInboxCapture = `INSERT INTO federation_inbox (
    activity_uri,
    peer_id,
    actor_uri,
    activity_type,
    object_kind,
    object_id,
    envelope_json,
    http_sig_key,
    verified_key_lifetime,
    verified_signing_key
)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)
RETURNING id, activity_uri, peer_id, actor_uri, activity_type,
          object_kind, object_id, envelope_json, http_sig_key,
          received_at, status, reject_reason, dispatch_attempts,
          last_attempt_at, last_error, processed_at,
          correlation_activity_id, created_at, updated_at, was_encrypted, decrypted_with_key_version,
          verified_key_lifetime, verified_signing_key;`

type inboxCaptureFixture struct {
	*keyLifetimeFixture
	peer string
}

func newInboxCaptureFixture(t *testing.T, sqlDB *sql.DB) *inboxCaptureFixture {
	f := newKeyLifetimeFixture(t, sqlDB)
	return &inboxCaptureFixture{keyLifetimeFixture: f, peer: f.peer()}
}

// oldArgs are the eight parameters both inserts share.
func (f *inboxCaptureFixture) oldArgs(uri string) []any {
	return []any{uri, f.peer, "https://m112.example/users/a", "Like", nil, nil, `{"m112":true}`, "https://m112.example/federation/instance#main-key"}
}

// insertOld runs the older binary's insert.
func (f *inboxCaptureFixture) insertOld(q queryer, uri string) error {
	_, err := q.ExecContext(f.ctx, insertInboxBefore00112, f.oldArgs(uri)...)
	return err
}

// insert runs the capture binary's insert with the given capture pair.
func (f *inboxCaptureFixture) insert(q queryer, uri string, lifetime, key any) error {
	_, err := q.ExecContext(f.ctx, insertInboxCapture, append(f.oldArgs(uri), lifetime, key)...)
	return err
}

// queryer is a *sql.DB or a *sql.Tx.
type queryer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

// baseRows is every inbox row without the capture columns.
func (f *inboxCaptureFixture) baseRows() string {
	f.t.Helper()
	var s sql.NullString
	if err := f.db.QueryRowContext(f.ctx, `SELECT string_agg(concat_ws('|', id, activity_uri, peer_id, actor_uri, activity_type,
		object_kind, object_id, envelope_json::text, http_sig_key, received_at, status, reject_reason, dispatch_attempts,
		last_attempt_at, last_error, processed_at, correlation_activity_id, created_at, updated_at, was_encrypted,
		decrypted_with_key_version), E'\n' ORDER BY activity_uri COLLATE "C") FROM federation_inbox`).Scan(&s); err != nil {
		f.t.Fatal(err)
	}
	return s.String
}

// captureRows is every inbox row's capture pair.
func (f *inboxCaptureFixture) captureRows() string {
	f.t.Helper()
	var s sql.NullString
	if err := f.db.QueryRowContext(f.ctx, `SELECT string_agg(concat_ws('|', activity_uri, coalesce(verified_key_lifetime::text, 'NULL'),
		coalesce(encode(verified_signing_key, 'hex'), 'NULL')), E'\n' ORDER BY activity_uri COLLATE "C") FROM federation_inbox`).Scan(&s); err != nil {
		f.t.Fatal(err)
	}
	return s.String
}

// ledgers is every remote actor and key observation row.
func (f *inboxCaptureFixture) ledgers() string {
	f.t.Helper()
	var s sql.NullString
	if err := f.db.QueryRowContext(f.ctx, `SELECT string_agg(concat_ws('|', actor_uri, key_lifetime, peer_id, version,
		encode(public_key, 'hex'), first_source, first_observed_at, last_observed_at), E'\n' ORDER BY actor_uri COLLATE "C", version)
		FROM federation_remote_encryption_key_observations`).Scan(&s); err != nil {
		f.t.Fatal(err)
	}
	return f.actorRows() + "\n--\n" + s.String
}

// check returns the capture check's definition and whether it is
// validated; ok=false when it does not exist.
func (f *inboxCaptureFixture) check() (def string, validated, ok bool) {
	f.t.Helper()
	err := f.db.QueryRowContext(f.ctx, `SELECT pg_get_constraintdef(oid), convalidated FROM pg_constraint
		WHERE conrelid = 'public.federation_inbox'::regclass AND conname = $1`, inboxCaptureCheck).Scan(&def, &validated)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, false
	}
	if err != nil {
		f.t.Fatal(err)
	}
	return def, validated, true
}

// columns returns "name type nullable default" for each capture column.
func (f *inboxCaptureFixture) columns() string {
	f.t.Helper()
	var s sql.NullString
	if err := f.db.QueryRowContext(f.ctx, `SELECT string_agg(concat_ws(' ', column_name, data_type, is_nullable,
		coalesce(column_default, 'nodefault')), ',' ORDER BY column_name) FROM information_schema.columns
		WHERE table_schema = 'public' AND table_name = 'federation_inbox'
		AND column_name IN ('verified_key_lifetime', 'verified_signing_key')`).Scan(&s); err != nil {
		f.t.Fatal(err)
	}
	return s.String
}

func dbVersion(t *testing.T, p *goose.Provider) int64 {
	t.Helper()
	v, err := p.GetDBVersion(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	return v
}

// pgCode returns err's SQLSTATE and constraint name.
func pgCode(err error) (code, constraint string) {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		return pgErr.Code, pgErr.ConstraintName
	}
	return "", ""
}

func TestMigration00112_InboxVerifiedActorKey_PhasedUpgradeAndRollback(t *testing.T) {
	sqlDB := openCfg(t, freshDatabase(t))
	p := afvhProvider(t, sqlDB)
	ctx := t.Context()
	if _, err := p.UpTo(ctx, inboxCaptureBeforeVersion); err != nil {
		t.Fatalf("up to %d: %v", inboxCaptureBeforeVersion, err)
	}
	f := newInboxCaptureFixture(t, sqlDB)

	// Populated before 00112: inbox rows from an older binary, an actor
	// row with a pin and a key observation.
	for _, uri := range []string{"https://m112.example/a/1", "https://m112.example/a/2", "https://m112.example/a/3"} {
		if err := f.insertOld(sqlDB, uri); err != nil {
			t.Fatal(err)
		}
	}
	f.exec(`UPDATE federation_inbox SET status = 'processed', processed_at = NOW() WHERE activity_uri = 'https://m112.example/a/2'`)
	actor := "https://m112.example/users/a"
	f.upsert(actor, f.peer)
	if n := f.pin(actor, f.peer, bytes.Repeat([]byte{3}, 32)); n != 1 {
		t.Fatalf("pin returned %d rows", n)
	}
	f.exec(`INSERT INTO federation_remote_encryption_key_observations (actor_uri, key_lifetime, peer_id, version, public_key, first_source,
		first_observed_at, last_observed_at) VALUES ($1, $2, $3, 1, $4, 'inline', NOW(), NOW())`, actor, f.lifetime(actor), f.peer, bytes.Repeat([]byte{7}, 32))
	base, ledgers := f.baseRows(), f.ledgers()

	// 00112: the pair, nullable with no default, and the check NOT VALID.
	if _, err := p.UpTo(ctx, inboxCaptureAddVersion); err != nil {
		t.Fatalf("up to %d: %v", inboxCaptureAddVersion, err)
	}
	if got, want := f.columns(), "verified_key_lifetime bigint YES nodefault,verified_signing_key bytea YES nodefault"; got != want {
		t.Fatalf("columns %q, want %q", got, want)
	}
	def112, validated, ok := f.check()
	if !ok || validated || !strings.HasSuffix(def112, " NOT VALID") {
		t.Fatalf("after 00112: check %q validated=%v present=%v, want present and NOT VALID", def112, validated, ok)
	}
	if got := f.baseRows(); got != base {
		t.Fatalf("00112 changed existing rows:\n%s\nwant\n%s", got, base)
	}
	if n := f.count(`SELECT count(*) FROM federation_inbox WHERE verified_key_lifetime IS NOT NULL OR verified_signing_key IS NOT NULL`); n != 0 {
		t.Fatalf("00112 backfilled %d rows", n)
	}

	// The check holds for new rows already.
	key := bytes.Repeat([]byte{9}, 32)
	if err := f.insertOld(sqlDB, "https://m112.example/old"); err != nil {
		t.Fatalf("older binary's insert: %v", err)
	}
	if err := f.insert(sqlDB, "https://m112.example/none", nil, nil); err != nil {
		t.Fatalf("capture insert, no capture: %v", err)
	}
	if err := f.insert(sqlDB, "https://m112.example/full", int64(41), key); err != nil {
		t.Fatalf("capture insert, complete pair: %v", err)
	}
	for _, c := range []struct {
		name     string
		lifetime any
		key      any
	}{
		{"lifetime only", int64(41), nil},
		{"key only", nil, key},
		{"zero lifetime", int64(0), key},
		{"negative lifetime", int64(-1), key},
		{"empty key", int64(41), []byte{}},
		{"31-octet key", int64(41), key[:31]},
		{"33-octet key", int64(41), append(bytes.Clone(key), 1)},
	} {
		err := f.insert(sqlDB, "https://m112.example/bad/"+strings.ReplaceAll(c.name, " ", "-"), c.lifetime, c.key)
		if code, con := pgCode(err); code != "23514" || con != inboxCaptureCheck {
			t.Errorf("%s: err %v, want a %s violation", c.name, err, inboxCaptureCheck)
		}
	}
	// An update cannot half-populate a row either.
	if _, err := sqlDB.ExecContext(ctx, `UPDATE federation_inbox SET verified_key_lifetime = 5 WHERE activity_uri = 'https://m112.example/a/1'`); err == nil {
		t.Error("an update set a lifetime without a key")
	}
	// A duplicate never replaces the stored capture.
	if err := f.insert(sqlDB, "https://m112.example/full", int64(42), bytes.Repeat([]byte{8}, 32)); err == nil {
		t.Fatal("duplicate insert succeeded")
	} else if code, _ := pgCode(err); code != "23505" {
		t.Fatalf("duplicate insert: %v, want a unique violation", err)
	}
	want := "https://m112.example/a/1|NULL|NULL\nhttps://m112.example/a/2|NULL|NULL\nhttps://m112.example/a/3|NULL|NULL\n" +
		"https://m112.example/full|41|" + strings.Repeat("09", 32) + "\nhttps://m112.example/none|NULL|NULL\nhttps://m112.example/old|NULL|NULL"
	if got := f.captureRows(); got != want {
		t.Fatalf("captures:\n%s\nwant\n%s", got, want)
	}

	// 00113 validates the same predicate.
	if _, err := p.UpTo(ctx, inboxCaptureValidateVersion); err != nil {
		t.Fatalf("up to %d: %v", inboxCaptureValidateVersion, err)
	}
	def113, validated, ok := f.check()
	if !ok || !validated || def113 != strings.TrimSuffix(def112, " NOT VALID") {
		t.Fatalf("after 00113: check %q validated=%v, want %q validated", def113, validated, strings.TrimSuffix(def112, " NOT VALID"))
	}
	base, captures := f.baseRows(), f.captureRows()

	// 00113 down: NOT VALID again, identical predicate, no row change.
	if _, err := p.DownTo(ctx, inboxCaptureAddVersion); err != nil {
		t.Fatalf("down to %d: %v", inboxCaptureAddVersion, err)
	}
	if def, validated, ok := f.check(); !ok || validated || def != def112 {
		t.Fatalf("after 00113 down: check %q validated=%v, want %q NOT VALID", def, validated, def112)
	}
	if f.baseRows() != base || f.captureRows() != captures {
		t.Fatal("00113 down changed rows")
	}

	// 00112 down: only the pair and the check go; every row stays.
	if _, err := p.DownTo(ctx, inboxCaptureBeforeVersion); err != nil {
		t.Fatalf("down to %d: %v", inboxCaptureBeforeVersion, err)
	}
	if got := f.columns(); got != "" {
		t.Fatalf("after 00112 down: columns %q remain", got)
	}
	if _, _, ok := f.check(); ok {
		t.Fatal("after 00112 down: the check remains")
	}
	if got := f.baseRows(); got != base {
		t.Fatalf("00112 down changed rows:\n%s\nwant\n%s", got, base)
	}

	// Up again.
	if _, err := p.UpTo(ctx, inboxCaptureValidateVersion); err != nil {
		t.Fatalf("up again: %v", err)
	}
	if def, validated, ok := f.check(); !ok || !validated || def != def113 {
		t.Fatalf("after up again: check %q validated=%v", def, validated)
	}
	if f.baseRows() != base {
		t.Fatal("up again changed rows")
	}
	if got := f.ledgers(); got != ledgers {
		t.Fatalf("the remote actor or observation tables changed:\n%s\nwant\n%s", got, ledgers)
	}
}

func TestMigration00112_00113_LockWaitBoundedAndRetryable(t *testing.T) {
	sqlDB := openCfg(t, freshDatabase(t))
	p := afvhProvider(t, sqlDB)
	ctx := t.Context()
	if _, err := p.UpTo(ctx, inboxCaptureBeforeVersion); err != nil {
		t.Fatalf("up to %d: %v", inboxCaptureBeforeVersion, err)
	}
	f := newInboxCaptureFixture(t, sqlDB)
	if err := f.insertOld(sqlDB, "https://m112.example/l/1"); err != nil {
		t.Fatal(err)
	}
	timedOut := func(stage string, err error, start time.Time) {
		t.Helper()
		took := time.Since(start)
		if code, _ := pgCode(err); code != "55P03" {
			t.Fatalf("%s: err %v, want lock_not_available (55P03)", stage, err)
		}
		if took < 4500*time.Millisecond || took > 30*time.Second {
			t.Fatalf("%s: gave up after %v, want about 5s", stage, took)
		}
	}

	// 00112 behind an ordinary inbox write still in flight: gives up after
	// the lock timeout with nothing applied.
	blocker, err := sqlDB.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.insertOld(blocker, "https://m112.example/l/in-flight"); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	_, err = p.UpTo(ctx, inboxCaptureAddVersion)
	timedOut("00112", err, start)
	if v := dbVersion(t, p); v != inboxCaptureBeforeVersion {
		t.Fatalf("version %d after a timed-out 00112", v)
	}
	if got := f.columns(); got != "" {
		t.Fatalf("a timed-out 00112 left columns %q", got)
	}
	if _, _, ok := f.check(); ok {
		t.Fatal("a timed-out 00112 left the check")
	}
	if err := blocker.Commit(); err != nil {
		t.Fatal(err)
	}
	if _, err := p.UpTo(ctx, inboxCaptureAddVersion); err != nil {
		t.Fatalf("00112 retry: %v", err)
	}

	// 00113 alongside an ordinary inbox write still in flight: neither
	// waits for the other.
	writer, err := sqlDB.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.insert(writer, "https://m112.example/l/during-validate", int64(3), bytes.Repeat([]byte{4}, 32)); err != nil {
		t.Fatal(err)
	}
	start = time.Now()
	if _, err := p.UpTo(ctx, inboxCaptureValidateVersion); err != nil {
		t.Fatalf("00113 with a write in flight: %v", err)
	}
	if took := time.Since(start); took > 4*time.Second {
		t.Fatalf("00113 waited %v for an ordinary write", took)
	}
	if err := writer.Commit(); err != nil {
		t.Fatal(err)
	}
	if _, validated, _ := f.check(); !validated {
		t.Fatal("00113 did not validate")
	}

	// 00113 behind a lock that conflicts with its SHARE UPDATE EXCLUSIVE
	// (SHARE, as a plain CREATE INDEX takes): gives up after the lock
	// timeout, leaving the check NOT VALID, and can run again.
	if _, err := p.DownTo(ctx, inboxCaptureAddVersion); err != nil {
		t.Fatal(err)
	}
	holder, err := sqlDB.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := holder.ExecContext(ctx, `LOCK TABLE public.federation_inbox IN SHARE MODE`); err != nil {
		t.Fatal(err)
	}
	start = time.Now()
	_, err = p.UpTo(ctx, inboxCaptureValidateVersion)
	timedOut("00113", err, start)
	if v := dbVersion(t, p); v != inboxCaptureAddVersion {
		t.Fatalf("version %d after a timed-out 00113", v)
	}
	if _, validated, ok := f.check(); !ok || validated {
		t.Fatalf("a timed-out 00113 left the check validated=%v present=%v", validated, ok)
	}
	if err := holder.Rollback(); err != nil {
		t.Fatal(err)
	}
	if _, err := p.UpTo(ctx, inboxCaptureValidateVersion); err != nil {
		t.Fatalf("00113 retry: %v", err)
	}
	if _, validated, _ := f.check(); !validated {
		t.Fatal("00113 retry did not validate")
	}
	if n := f.count(`SELECT count(*) FROM federation_inbox`); n != 3 {
		t.Fatalf("%d inbox rows, want 3", n)
	}
}
