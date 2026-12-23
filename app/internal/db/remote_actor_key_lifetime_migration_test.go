// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// #1581 (ADR 0105, proposed): migration 00111 gives every remote actor row
// a key lifetime. Pinned against real, fresh databases, using the exact
// text of today's remote-actor statements from federation/remote/queries.sql
// (display upsert, encryption key write and its lock, pin read, pin write;
// before 00111 the pin write without the key_lifetime it has returned
// since #1581's capture, and the encryption key lock without the
// key_lifetime, signing_public_key and peer_id it has returned since
// #1581's writer plumbing):
//
//   - a fresh and a populated upgrade: every existing row gets its own
//     positive lifetime and nothing else changes; the column has no default,
//     is NOT NULL with a check, the sequence is owned by it and does not
//     cycle, and both trigger functions are SECURITY INVOKER;
//   - the pin read and the pin write's RETURNING give the row's stored
//     lifetime with the key (#1581 capture);
//   - a new lifetime on insert, on a peer change and on a pin change
//     (including a clear and a re-pin with the same bytes), never on a
//     same-peer upsert, an encryption-key write or another column; an
//     explicit value is overwritten on insert and ignored on update;
//   - sequence accounting: every attempted upsert allocates one value even
//     when the stored lifetime stays, and a rolled-back change leaves a gap;
//   - recreation after a peer deletion gets a new lifetime;
//   - a runtime role with only table privileges cannot insert until it may
//     use the sequence (disposable role);
//   - down then up with empty ledger tables keeps every actor row; down
//     refuses, keeping every row, while either ledger table holds a row or
//     while an insert into one is still in flight.
//
// Skips without AA_DB_PASSWORD, like the other migration tests.

package db

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

const (
	keyLifetimeBeforeVersion = 110 // 00110_federation_remote_encryption_key_observations
	keyLifetimeAtVersion     = 111 // 00111_federation_remote_actor_key_lifetime
	keyLifetimeSeq           = "public.federation_remote_actor_key_lifetime_seq"
)

// remoteActorQueries returns today's statements on federation_remote_actors,
// verbatim from the remote package's sqlc source, keyed by query name.
func remoteActorQueries(t *testing.T) map[string]string {
	t.Helper()
	out := sqlcQueries(t, "../federation/remote/queries.sql", "UpsertRemoteActor", "SetRemoteActorEncryptionKey",
		"LockRemoteActorEncryptionKey", "GetRemoteActorSigningKey", "PinRemoteActorSigningKey")
	// The pin write as a binary before #1581's capture issued it: today's
	// text verbatim except the key_lifetime RETURNING column, which does
	// not exist before 00111. Only for populating a pre-00111 database.
	const withLifetime = "RETURNING peer_id, signing_public_key, key_lifetime;"
	if strings.Count(out["PinRemoteActorSigningKey"], withLifetime) != 1 {
		t.Fatalf("PinRemoteActorSigningKey no longer ends %q", withLifetime)
	}
	out[pinBefore00111] = strings.Replace(out["PinRemoteActorSigningKey"], withLifetime, "RETURNING peer_id, signing_public_key;", 1)
	// The encryption key lock as a binary before #1581's writer plumbing
	// issued it: today's text verbatim except the three binding columns,
	// of which key_lifetime does not exist before 00111. Only for the
	// encryption key write on a pre-00111 database.
	const withBinding = "encryption_public_key_version,\n       key_lifetime,\n       signing_public_key,\n       peer_id\n"
	if strings.Count(out["LockRemoteActorEncryptionKey"], withBinding) != 1 {
		t.Fatalf("LockRemoteActorEncryptionKey no longer selects %q", withBinding)
	}
	out[lockBefore00111] = strings.Replace(out["LockRemoteActorEncryptionKey"], withBinding, "encryption_public_key_version\n", 1)
	return out
}

// sqlcQueries returns the statements of an sqlc query file, verbatim and
// without comment lines, keyed by query name. Every name in required must
// be present.
func sqlcQueries(t *testing.T, file string, required ...string) map[string]string {
	t.Helper()
	b, err := os.ReadFile(file)
	if err != nil {
		t.Fatalf("read %s: %v", file, err)
	}
	out := map[string]string{}
	var name string
	var body []string
	flush := func() {
		if name != "" {
			out[name] = strings.TrimSpace(strings.Join(body, "\n"))
		}
	}
	for _, line := range strings.Split(string(b), "\n") {
		if rest, ok := strings.CutPrefix(line, "-- name: "); ok {
			flush()
			name, body = strings.Fields(rest)[0], nil
			continue
		}
		if !strings.HasPrefix(strings.TrimSpace(line), "--") {
			body = append(body, line)
		}
	}
	flush()
	for _, n := range required {
		if out[n] == "" {
			t.Fatalf("query %s not found in %s", n, file)
		}
	}
	return out
}

// pinBefore00111 names the pre-#1581 form of the pin write in the
// remoteActorQueries map.
const pinBefore00111 = "PinRemoteActorSigningKey before 00111"

// lockBefore00111 names the pre-#1581-plumbing form of the encryption key
// lock in the remoteActorQueries map.
const lockBefore00111 = "LockRemoteActorEncryptionKey before 00111"

type keyLifetimeFixture struct {
	t     *testing.T
	ctx   context.Context
	db    *sql.DB
	q     map[string]string
	ref   int64
	peers []string
	// pinQuery is the pin write's name in q: today's statement, or
	// pinBefore00111 while the database is before 00111.
	pinQuery string
	// lockQuery is the encryption key lock's name in q: today's
	// statement, or lockBefore00111 while the database is before 00111.
	lockQuery string
}

func newKeyLifetimeFixture(t *testing.T, sqlDB *sql.DB) *keyLifetimeFixture {
	f := &keyLifetimeFixture{t: t, ctx: t.Context(), db: sqlDB, q: remoteActorQueries(t), pinQuery: "PinRemoteActorSigningKey", lockQuery: "LockRemoteActorEncryptionKey"}
	if err := sqlDB.QueryRowContext(f.ctx, `INSERT INTO "user" (username, fullname, approved) VALUES ($1, 'm111', 1) RETURNING ref`,
		"m111-"+uuid.NewString()[:8]).Scan(&f.ref); err != nil {
		t.Fatal(err)
	}
	return f
}

func (f *keyLifetimeFixture) peer() string {
	f.t.Helper()
	var id string
	if err := f.db.QueryRowContext(f.ctx, `INSERT INTO federation_peers (instance_url, display_name, instance_public_key, enabled, status, handshake_by_user_ref)
		VALUES ($1, 'm111', 'k', TRUE, 'connected', $2) RETURNING id`, "https://m111-"+uuid.NewString()[:8]+".example", f.ref).Scan(&id); err != nil {
		f.t.Fatal(err)
	}
	f.peers = append(f.peers, id)
	return id
}

func (f *keyLifetimeFixture) exec(q string, args ...any) {
	f.t.Helper()
	if _, err := f.db.ExecContext(f.ctx, q, args...); err != nil {
		f.t.Fatalf("%s: %v", q, err)
	}
}

// upsert runs today's display upsert (W1).
func (f *keyLifetimeFixture) upsert(actor, peer string) {
	f.exec(f.q["UpsertRemoteActor"], actor, peer, "", "")
}

// setKey runs today's encryption-key write (W2) under its own row lock.
// Today's lock returns all five columns in their declared order;
// lockBefore00111 returns the first two.
func (f *keyLifetimeFixture) setKey(actor string, key []byte, version int32) {
	f.t.Helper()
	tx, err := f.db.BeginTx(f.ctx, nil)
	if err != nil {
		f.t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	var k []byte
	var v sql.NullInt32
	if f.lockQuery == lockBefore00111 {
		if err := tx.QueryRowContext(f.ctx, f.q[lockBefore00111], actor).Scan(&k, &v); err != nil {
			f.t.Fatal(err)
		}
	} else {
		var lifetime int64
		var pin []byte
		var peer sql.NullString
		if err := tx.QueryRowContext(f.ctx, f.q[f.lockQuery], actor).Scan(&k, &v, &lifetime, &pin, &peer); err != nil {
			f.t.Fatal(err)
		}
		if lifetime < 1 || !peer.Valid {
			f.t.Fatalf("lock returned lifetime %d peer %v for an existing row", lifetime, peer)
		}
	}
	if _, err := tx.ExecContext(f.ctx, f.q["SetRemoteActorEncryptionKey"], actor, key, version); err != nil {
		f.t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		f.t.Fatal(err)
	}
}

// lockRead runs today's encryption key lock in its own transaction and
// returns the binding columns it reads with the key: the row's lifetime,
// pinned signing key and peer.
func (f *keyLifetimeFixture) lockRead(actor string) (int64, []byte, string) {
	f.t.Helper()
	tx, err := f.db.BeginTx(f.ctx, nil)
	if err != nil {
		f.t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	var k []byte
	var v sql.NullInt32
	var lifetime int64
	var pin []byte
	var peer string
	if err := tx.QueryRowContext(f.ctx, f.q["LockRemoteActorEncryptionKey"], actor).Scan(&k, &v, &lifetime, &pin, &peer); err != nil {
		f.t.Fatal(err)
	}
	return lifetime, pin, peer
}

// pin runs today's pin write (W3) and returns how many rows it returned.
// A returned row must carry the key just written and, once the
// statement returns it (#1581), the lifetime the 00111 triggers stored
// on that row: what RETURNING hands the resolver is authoritative.
func (f *keyLifetimeFixture) pin(actor, peer string, key []byte) int {
	f.t.Helper()
	rows, err := f.db.QueryContext(f.ctx, f.q[f.pinQuery], actor, peer, key, actor+"#main-key")
	if err != nil {
		f.t.Fatal(err)
	}
	defer rows.Close()
	cols, err := rows.Columns()
	if err != nil {
		f.t.Fatal(err)
	}
	n := 0
	var gotPeer string
	var gotKey []byte
	var gotLifetime int64
	for rows.Next() {
		n++
		dest := []any{&gotPeer, &gotKey, &gotLifetime}[:len(cols)]
		if err := rows.Scan(dest...); err != nil {
			f.t.Fatal(err)
		}
	}
	if err := rows.Err(); err != nil {
		f.t.Fatal(err)
	}
	rows.Close()
	if n == 1 && (gotPeer != peer || !bytes.Equal(gotKey, key)) {
		f.t.Fatalf("pin returned peer %s key %x, want %s %x", gotPeer, gotKey, peer, key)
	}
	if n == 1 && len(cols) == 3 {
		if want := f.lifetime(actor); gotLifetime != want {
			f.t.Fatalf("pin returned lifetime %d, the row has %d", gotLifetime, want)
		}
	}
	return n
}

func (f *keyLifetimeFixture) lifetime(actor string) int64 {
	f.t.Helper()
	var lt int64
	if err := f.db.QueryRowContext(f.ctx, `SELECT key_lifetime FROM federation_remote_actors WHERE actor_uri = $1`, actor).Scan(&lt); err != nil {
		f.t.Fatalf("lifetime of %s: %v", actor, err)
	}
	return lt
}

// issued is how many values the lifetime sequence has handed out.
func (f *keyLifetimeFixture) issued() int64 {
	f.t.Helper()
	var last int64
	var called bool
	if err := f.db.QueryRowContext(f.ctx, `SELECT last_value, is_called FROM `+keyLifetimeSeq).Scan(&last, &called); err != nil {
		f.t.Fatal(err)
	}
	if !called {
		return last - 1
	}
	return last
}

// actorRows snapshots every actor row without key_lifetime.
func (f *keyLifetimeFixture) actorRows() string {
	f.t.Helper()
	var s sql.NullString
	if err := f.db.QueryRowContext(f.ctx, `SELECT string_agg(concat_ws('|', actor_uri, peer_id, display_name, avatar_url, first_seen_at, last_seen_at,
		updated_at, encode(encryption_public_key, 'hex'), encryption_public_key_version, encryption_public_key_updated_at,
		encode(signing_public_key, 'hex'), signing_key_id, signing_key_pinned_at), E'\n' ORDER BY actor_uri COLLATE "C")
		FROM federation_remote_actors`).Scan(&s); err != nil {
		f.t.Fatal(err)
	}
	return s.String
}

func (f *keyLifetimeFixture) count(q string, args ...any) int {
	f.t.Helper()
	var n int
	if err := f.db.QueryRowContext(f.ctx, q, args...).Scan(&n); err != nil {
		f.t.Fatalf("%s: %v", q, err)
	}
	return n
}

func TestMigration00111_KeyLifetime_FreshAndPopulatedUpgrade(t *testing.T) {
	// Fresh: no remote actors at all.
	{
		sqlDB := openCfg(t, freshDatabase(t))
		p := afvhProvider(t, sqlDB)
		if _, err := p.UpTo(t.Context(), keyLifetimeAtVersion); err != nil {
			t.Fatalf("fresh up to %d: %v", keyLifetimeAtVersion, err)
		}
		f := newKeyLifetimeFixture(t, sqlDB)
		if n := f.issued(); n != 0 {
			t.Fatalf("fresh upgrade issued %d lifetimes, want 0", n)
		}
		actor := "https://m111-fresh.example/users/a"
		f.upsert(actor, f.peer())
		if lt := f.lifetime(actor); lt != 1 {
			t.Fatalf("first lifetime on a fresh install = %d, want 1", lt)
		}
	}

	// Populated: rows written by today's statements before 00111.
	sqlDB := openCfg(t, freshDatabase(t))
	p := afvhProvider(t, sqlDB)
	ctx := t.Context()
	if _, err := p.UpTo(ctx, keyLifetimeBeforeVersion); err != nil {
		t.Fatalf("up to %d: %v", keyLifetimeBeforeVersion, err)
	}
	f := newKeyLifetimeFixture(t, sqlDB)
	peerA, peerB := f.peer(), f.peer()
	actors := []string{"https://m111-a.example/users/one", "https://m111-a.example/users/two", "https://m111-b.example/users/three"}
	f.upsert(actors[0], peerA)
	f.upsert(actors[1], peerA)
	f.upsert(actors[2], peerB)
	f.lockQuery, f.pinQuery = lockBefore00111, pinBefore00111
	f.setKey(actors[0], bytes.Repeat([]byte{1}, 32), 1)
	if n := f.pin(actors[1], peerA, bytes.Repeat([]byte{2}, 32)); n != 1 {
		t.Fatalf("pin before 00111: %d rows", n)
	}
	f.lockQuery, f.pinQuery = "LockRemoteActorEncryptionKey", "PinRemoteActorSigningKey"
	before := f.actorRows()
	if _, err := p.UpTo(ctx, keyLifetimeAtVersion); err != nil {
		t.Fatalf("populated up to %d: %v", keyLifetimeAtVersion, err)
	}
	if got := f.actorRows(); got != before {
		t.Fatalf("upgrade changed actor rows:\n got %s\nwant %s", got, before)
	}
	if n := f.count(`SELECT count(DISTINCT key_lifetime) FROM federation_remote_actors WHERE key_lifetime >= 1`); n != len(actors) {
		t.Fatalf("%d distinct positive lifetimes after backfill, want %d", n, len(actors))
	}
	if n := f.issued(); n != int64(len(actors)) {
		t.Fatalf("backfill issued %d values, want %d", n, len(actors))
	}

	// Shape: no default, NOT NULL, the check, an owned non-cycling sequence,
	// two triggers with SECURITY INVOKER functions, nothing else new.
	if n := f.count(`SELECT count(*) FROM information_schema.columns WHERE table_schema = 'public' AND table_name = 'federation_remote_actors'
		AND column_name = 'key_lifetime' AND data_type = 'bigint' AND is_nullable = 'NO' AND column_default IS NULL`); n != 1 {
		t.Fatal("key_lifetime is not a NOT NULL bigint without a default")
	}
	if n := f.count(`SELECT count(*) FROM pg_constraint WHERE conname = 'federation_remote_actors_key_lifetime_check'
		AND pg_get_constraintdef(oid) = 'CHECK ((key_lifetime >= 1))'`); n != 1 {
		t.Fatal("key_lifetime check missing")
	}
	if n := f.count(`SELECT count(*) FROM pg_sequences WHERE schemaname = 'public' AND sequencename = 'federation_remote_actor_key_lifetime_seq'
		AND data_type = 'bigint'::regtype AND NOT cycle AND increment_by = 1 AND start_value = 1`); n != 1 {
		t.Fatal("lifetime sequence is not a non-cycling bigint starting at 1")
	}
	if n := f.count(`SELECT count(*) FROM pg_depend d JOIN pg_attribute a ON a.attrelid = d.refobjid AND a.attnum = d.refobjsubid
		WHERE d.objid = $1::regclass AND d.refobjid = 'public.federation_remote_actors'::regclass AND a.attname = 'key_lifetime' AND d.deptype = 'a'`,
		keyLifetimeSeq); n != 1 {
		t.Fatal("lifetime sequence is not owned by key_lifetime")
	}
	if n := f.count(`SELECT count(*) FROM pg_trigger WHERE tgrelid = 'public.federation_remote_actors'::regclass AND NOT tgisinternal
		AND tgname IN ('federation_remote_actors_key_lifetime_insert_trg', 'federation_remote_actors_key_lifetime_update_trg')`); n != 2 {
		t.Fatalf("%d lifetime triggers, want 2", n)
	}
	if n := f.count(`SELECT count(*) FROM pg_trigger WHERE tgrelid = 'public.federation_remote_actors'::regclass AND NOT tgisinternal`); n != 2 {
		t.Fatalf("%d triggers on federation_remote_actors, want exactly the 2 lifetime triggers", n)
	}
	if n := f.count(`SELECT count(*) FROM pg_proc WHERE proname IN ('federation_remote_actors_key_lifetime_on_insert',
		'federation_remote_actors_key_lifetime_on_update') AND NOT prosecdef AND pronamespace = 'public'::regnamespace`); n != 2 {
		t.Fatal("lifetime trigger functions are not two SECURITY INVOKER functions in public")
	}
}

func TestMigration00111_KeyLifetime_AssignmentAndAccounting(t *testing.T) {
	sqlDB := openCfg(t, freshDatabase(t))
	p := afvhProvider(t, sqlDB)
	ctx := t.Context()
	if _, err := p.UpTo(ctx, keyLifetimeAtVersion); err != nil {
		t.Fatalf("up to %d: %v", keyLifetimeAtVersion, err)
	}
	f := newKeyLifetimeFixture(t, sqlDB)
	peerA, peerB, peerC := f.peer(), f.peer(), f.peer()
	actor := "https://m111-a.example/users/x"
	seen := map[int64]string{}
	fresh := func(stage string, lt int64) {
		t.Helper()
		if prev, dup := seen[lt]; dup {
			t.Fatalf("%s: lifetime %d already used at %s", stage, lt, prev)
		}
		seen[lt] = stage
	}

	f.upsert(actor, peerA)
	lt := f.lifetime(actor)
	fresh("insert", lt)

	// Same-peer upserts keep the lifetime but each allocates one value.
	n0 := f.issued()
	for range 5 {
		f.upsert(actor, peerA)
	}
	if got := f.lifetime(actor); got != lt {
		t.Fatalf("same-peer upsert changed the lifetime: %d -> %d", lt, got)
	}
	if got := f.issued() - n0; got != 5 {
		t.Fatalf("5 same-peer upserts allocated %d values, want 5 (one per attempted insert)", got)
	}

	// Encryption key write and a display-only update keep it, allocating nothing.
	n0 = f.issued()
	f.setKey(actor, bytes.Repeat([]byte{3}, 32), 1)
	f.exec(`UPDATE federation_remote_actors SET display_name = 'renamed' WHERE actor_uri = $1`, actor)
	if got := f.lifetime(actor); got != lt {
		t.Fatalf("unrelated writes changed the lifetime: %d -> %d", lt, got)
	}
	if got := f.issued() - n0; got != 0 {
		t.Fatalf("unrelated writes allocated %d values", got)
	}

	// Peer change A -> B -> A: two new lifetimes.
	f.upsert(actor, peerB)
	ltB := f.lifetime(actor)
	fresh("peer B", ltB)
	f.upsert(actor, peerA)
	ltA2 := f.lifetime(actor)
	fresh("back to peer A", ltA2)

	// Pin on the unpinned row: new. A refused pin: unchanged.
	key := bytes.Repeat([]byte{9}, 32)
	if n := f.pin(actor, peerA, key); n != 1 {
		t.Fatalf("pin returned %d rows, want 1", n)
	}
	ltPin := f.lifetime(actor)
	fresh("pin", ltPin)
	if n := f.pin(actor, peerA, bytes.Repeat([]byte{8}, 32)); n != 0 {
		t.Fatalf("pin over a pin returned %d rows, want 0", n)
	}
	if got := f.lifetime(actor); got != ltPin {
		t.Fatalf("refused pin changed the lifetime: %d -> %d", ltPin, got)
	}
	var gotPeer string
	var gotKey []byte
	var gotKeyID sql.NullString
	var gotLifetime int64
	if err := sqlDB.QueryRowContext(ctx, f.q["GetRemoteActorSigningKey"], actor).Scan(&gotPeer, &gotKey, &gotKeyID, &gotLifetime); err != nil || gotPeer != peerA || !bytes.Equal(gotKey, key) {
		t.Fatalf("pin read: peer %s key %x err %v", gotPeer, gotKey, err)
	}
	// #1581: the pin read returns the pinned row's lifetime with the key.
	if gotLifetime != ltPin {
		t.Fatalf("pin read lifetime %d, want the pinned row's %d", gotLifetime, ltPin)
	}

	// The documented manual clear, then a re-pin with the same bytes.
	f.exec(`UPDATE federation_remote_actors SET signing_public_key = NULL, signing_key_id = NULL, signing_key_pinned_at = NULL WHERE actor_uri = $1`, actor)
	ltClear := f.lifetime(actor)
	fresh("manual clear", ltClear)
	if n := f.pin(actor, peerA, key); n != 1 {
		t.Fatalf("re-pin returned %d rows, want 1", n)
	}
	ltRepin := f.lifetime(actor)
	fresh("re-pin with the same bytes", ltRepin)

	// An explicit lifetime is ignored on update and overwritten on insert.
	f.exec(`UPDATE federation_remote_actors SET key_lifetime = $2 WHERE actor_uri = $1`, actor, lt)
	if got := f.lifetime(actor); got != ltRepin {
		t.Fatalf("explicit update set the lifetime to %d, want it kept at %d", got, ltRepin)
	}
	other := "https://m111-a.example/users/y"
	f.exec(`INSERT INTO federation_remote_actors (actor_uri, peer_id, key_lifetime) VALUES ($1, $2, $3)`, other, peerA, lt)
	ltOther := f.lifetime(other)
	fresh("explicit insert", ltOther)

	// A rolled-back peer change keeps the row's lifetime and leaves a gap.
	n0 = f.issued()
	tx, err := sqlDB.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE federation_remote_actors SET peer_id = $2 WHERE actor_uri = $1`, actor, peerB); err != nil {
		t.Fatal(err)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	if got := f.lifetime(actor); got != ltRepin {
		t.Fatalf("rolled-back change left lifetime %d, want %d", got, ltRepin)
	}
	if got := f.issued() - n0; got != 1 {
		t.Fatalf("rolled-back change consumed %d values, want 1 (a gap)", got)
	}

	// Recreation after the peer is deleted: a new lifetime above all earlier ones.
	f.exec(`DELETE FROM federation_peers WHERE id = $1`, peerA)
	if n := f.count(`SELECT count(*) FROM federation_remote_actors WHERE actor_uri = ANY ($1)`, []string{actor, other}); n != 0 {
		t.Fatalf("%d actor rows survived the peer deletion", n)
	}
	f.upsert(actor, peerC)
	ltNew := f.lifetime(actor)
	fresh("recreated", ltNew)
	for v := range seen {
		if v > ltNew {
			t.Fatalf("recreated lifetime %d is below an earlier %d", ltNew, v)
		}
	}
}

func TestMigration00111_KeyLifetime_RuntimeRolePermissions(t *testing.T) {
	sqlDB := openCfg(t, freshDatabase(t))
	p := afvhProvider(t, sqlDB)
	ctx := t.Context()
	if _, err := p.UpTo(ctx, keyLifetimeAtVersion); err != nil {
		t.Fatalf("up to %d: %v", keyLifetimeAtVersion, err)
	}
	f := newKeyLifetimeFixture(t, sqlDB)
	peer := f.peer()

	// The migrating role (the documented single role) runs today's statements.
	f.upsert("https://m111-r.example/users/owner", peer)
	if n := f.pin("https://m111-r.example/users/owner", peer, bytes.Repeat([]byte{4}, 32)); n != 1 {
		t.Fatalf("owner pin returned %d rows", n)
	}

	// A disposable runtime role holding only table privileges.
	role := "aa_r_" + strings.ReplaceAll(uuid.NewString()[:8], "-", "")
	f.exec(`CREATE ROLE ` + role + ` NOLOGIN`)
	t.Cleanup(func() {
		cctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_, _ = sqlDB.ExecContext(cctx, `DROP OWNED BY `+role)
		_, _ = sqlDB.ExecContext(cctx, `DROP ROLE IF EXISTS `+role)
	})
	f.exec(`GRANT USAGE ON SCHEMA public TO ` + role)
	f.exec(`GRANT SELECT, INSERT, UPDATE ON public.federation_remote_actors TO ` + role)
	asRole := func(actor string) error {
		tx, err := sqlDB.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer func() { _ = tx.Rollback() }()
		if _, err := tx.ExecContext(ctx, `SET LOCAL ROLE `+role); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, f.q["UpsertRemoteActor"], actor, peer, "", ""); err != nil {
			return err
		}
		return tx.Commit()
	}
	err := asRole("https://m111-r.example/users/denied")
	if err == nil || !strings.Contains(err.Error(), "permission denied for sequence") {
		t.Fatalf("table-only role: err = %v, want permission denied for sequence", err)
	}
	f.exec(`GRANT USAGE ON SEQUENCE ` + keyLifetimeSeq + ` TO ` + role)
	if err := asRole("https://m111-r.example/users/allowed"); err != nil {
		t.Fatalf("role with sequence USAGE: %v", err)
	}
	if lt := f.lifetime("https://m111-r.example/users/allowed"); lt < 1 {
		t.Fatalf("lifetime %d", lt)
	}
}

func TestMigration00111_KeyLifetime_DownUpAndGuard(t *testing.T) {
	sqlDB := openCfg(t, freshDatabase(t))
	p := afvhProvider(t, sqlDB)
	ctx := t.Context()
	if _, err := p.UpTo(ctx, keyLifetimeAtVersion); err != nil {
		t.Fatalf("up to %d: %v", keyLifetimeAtVersion, err)
	}
	f := newKeyLifetimeFixture(t, sqlDB)
	peer := f.peer()
	actor := "https://m111-d.example/users/d"
	f.upsert(actor, peer)
	f.setKey(actor, bytes.Repeat([]byte{5}, 32), 1)
	if n := f.pin(actor, peer, bytes.Repeat([]byte{6}, 32)); n != 1 {
		t.Fatalf("pin returned %d rows", n)
	}
	// Today's lock reads the binding with the key: this row's lifetime,
	// the pin just written and its peer.
	if lt, pin, p := f.lockRead(actor); lt != f.lifetime(actor) || lt < 1 || !bytes.Equal(pin, bytes.Repeat([]byte{6}, 32)) || p != peer {
		t.Fatalf("lock read lifetime %d pin %x peer %s, want %d %x %s", lt, pin, p, f.lifetime(actor), bytes.Repeat([]byte{6}, 32), peer)
	}
	rows := f.actorRows()
	version := func() int64 {
		t.Helper()
		v, err := p.GetDBVersion(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	present := func(stage string, want bool) {
		t.Helper()
		got := f.count(`SELECT count(*) FROM information_schema.columns WHERE table_name = 'federation_remote_actors' AND column_name = 'key_lifetime'`) +
			f.count(`SELECT count(*) FROM pg_trigger WHERE tgname LIKE 'federation_remote_actors_key_lifetime_%'`) +
			f.count(`SELECT count(*) FROM pg_proc WHERE proname LIKE 'federation_remote_actors_key_lifetime_on_%'`) +
			f.count(`SELECT count(*) FROM pg_class WHERE relname = 'federation_remote_actor_key_lifetime_seq'`)
		if want && got != 6 || !want && got != 0 {
			t.Fatalf("%s: %d lifetime objects present, want %v", stage, got, want)
		}
	}
	refused := func(stage string) {
		t.Helper()
		if _, err := p.DownTo(ctx, keyLifetimeBeforeVersion); err == nil || !strings.Contains(err.Error(), "holds rows that name key lifetimes") {
			t.Fatalf("%s: down err = %v, want a refusal", stage, err)
		}
		if v := version(); v != keyLifetimeAtVersion {
			t.Fatalf("%s: version %d after a refused down", stage, v)
		}
		present(stage, true)
		if got := f.actorRows(); got != rows {
			t.Fatalf("%s: actor rows changed", stage)
		}
	}
	lt := f.lifetime(actor)

	// A row in either ledger table: down refuses and keeps it.
	f.exec(`INSERT INTO federation_remote_encryption_key_observations (actor_uri, key_lifetime, peer_id, version, public_key, first_source,
		first_observed_at, last_observed_at) VALUES ($1, $2, $3, 1, $4, 'inline', NOW(), NOW())`, actor, lt, peer, bytes.Repeat([]byte{7}, 32))
	refused("observation row")
	if n := f.count(`SELECT count(*) FROM federation_remote_encryption_key_observations`); n != 1 {
		t.Fatalf("observation rows after refusal = %d, want 1", n)
	}
	f.exec(`DELETE FROM federation_remote_encryption_key_observations`) // fixture cleanup, not the migration
	f.exec(`INSERT INTO federation_remote_encryption_key_lists (actor_uri, key_lifetime, peer_id, last_list_token, last_list_received_at)
		VALUES ($1, $2, $3, 1, NOW())`, actor, lt, peer)
	refused("list row")
	if n := f.count(`SELECT count(*) FROM federation_remote_encryption_key_lists`); n != 1 {
		t.Fatalf("list rows after refusal = %d, want 1", n)
	}
	f.exec(`DELETE FROM federation_remote_encryption_key_lists`) // fixture cleanup, not the migration

	// An insert into a ledger table still in flight: down waits on its locks
	// and does not get past the check while that insert can still commit.
	tx, err := sqlDB.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO federation_remote_encryption_key_observations (actor_uri, key_lifetime, peer_id, version, public_key,
		first_source, first_observed_at, last_observed_at) VALUES ($1, $2, $3, 2, $4, 'inline', NOW(), NOW())`, actor, lt, peer, bytes.Repeat([]byte{7}, 32)); err != nil {
		t.Fatal(err)
	}
	dctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	_, derr := p.DownTo(dctx, keyLifetimeBeforeVersion)
	cancel()
	if derr == nil {
		t.Fatal("down completed while a ledger insert was in flight")
	}
	if !errors.Is(derr, context.DeadlineExceeded) && !strings.Contains(derr.Error(), "cancel") {
		t.Logf("down while blocked: %v", derr)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	refused("committed in-flight row")
	f.exec(`DELETE FROM federation_remote_encryption_key_observations`) // fixture cleanup, not the migration

	// Empty ledgers: down keeps every actor row; up again starts a new epoch.
	if _, err := p.DownTo(ctx, keyLifetimeBeforeVersion); err != nil {
		t.Fatalf("down with empty ledgers: %v", err)
	}
	present("after down", false)
	if got := f.actorRows(); got != rows {
		t.Fatalf("down changed actor rows:\n got %s\nwant %s", got, rows)
	}
	if _, err := p.UpTo(ctx, keyLifetimeAtVersion); err != nil {
		t.Fatalf("up again: %v", err)
	}
	present("after up again", true)
	if got := f.actorRows(); got != rows {
		t.Fatal("up again changed actor rows")
	}
	if got := f.lifetime(actor); got != 1 {
		t.Fatalf("lifetime after up again = %d, want 1 (a new epoch restarts the sequence)", got)
	}
}
