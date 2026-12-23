// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// #1581 (ADR 0105, proposed): migration 00110 creates the two inert
// remote encryption key ledger tables. Pinned against a real, fresh
// database:
//
//   - Up creates both tables empty, even when a remote actor already holds
//     an encryption key (nothing is backfilled), with exactly the columns,
//     types, nullability, primary keys, checks and foreign keys of the
//     milestone, and nothing else: no trigger, sequence, default or index
//     beyond the primary keys;
//   - federation_remote_actors keeps the same columns, constraints and
//     (zero) triggers, and its ordinary display upsert, signing pin and
//     encryption key writes still behave as before; a row's peer or pin
//     changing does not touch ledger rows, because milestone 1 has no
//     lifetime mechanism;
//   - the checks refuse a version below 1, a key that is not 32 bytes, an
//     unknown source and a negative token, and the foreign keys refuse an
//     unknown peer or actor;
//   - deleting an actor row removes only its rows, and deleting a peer
//     removes only rows naming that peer, each cascade checked on its own;
//   - Down drops both tables and leaves federation_remote_actors as it
//     was; Up again recreates them empty.
//
// Skips without AA_DB_PASSWORD, like the other migration tests.

package db

import (
	"bytes"
	"sort"
	"strings"
	"testing"

	"github.com/google/uuid"
)

const (
	remoteKeyLedgerBeforeVersion = 109 // 00109_federation_received_asset_display_validation
	remoteKeyLedgerAtVersion     = 110 // 00110_federation_remote_encryption_key_observations
)

func TestMigration00110_RemoteEncryptionKeyLedger_InertUpDownUp(t *testing.T) {
	cfg := freshDatabase(t)
	sqlDB := openCfg(t, cfg)
	ctx := t.Context()
	p := afvhProvider(t, sqlDB)
	if _, err := p.UpTo(ctx, remoteKeyLedgerBeforeVersion); err != nil {
		t.Fatalf("up to %d: %v", remoteKeyLedgerBeforeVersion, err)
	}

	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := sqlDB.ExecContext(ctx, q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	refused := func(what, q string, args ...any) {
		t.Helper()
		if _, err := sqlDB.ExecContext(ctx, q, args...); err == nil {
			t.Fatalf("%s: accepted, want refused", what)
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
	text := func(q string, args ...any) string {
		t.Helper()
		var s string
		if err := sqlDB.QueryRowContext(ctx, q, args...).Scan(&s); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		return s
	}

	// federation_remote_actors as migrations before 00110 left it.
	actorShape := func() string {
		t.Helper()
		return text(`SELECT
			(SELECT string_agg(column_name || ' ' || data_type || ' ' || is_nullable || ' ' || coalesce(column_default, '-'), ', ' ORDER BY ordinal_position)
			   FROM information_schema.columns WHERE table_schema = 'public' AND table_name = 'federation_remote_actors')
			|| ' | ' ||
			(SELECT string_agg(conname || ' ' || pg_get_constraintdef(oid), ', ' ORDER BY conname)
			   FROM pg_constraint WHERE conrelid = 'public.federation_remote_actors'::regclass)
			|| ' | triggers=' ||
			(SELECT count(*) FROM pg_trigger WHERE tgrelid = 'public.federation_remote_actors'::regclass AND NOT tgisinternal)::text`)
	}
	actorBefore := actorShape()
	if !strings.HasSuffix(actorBefore, " | triggers=0") {
		t.Fatalf("federation_remote_actors already has triggers before 00110: %s", actorBefore)
	}

	var ref int64
	if err := sqlDB.QueryRowContext(ctx, `INSERT INTO "user" (username, fullname, approved) VALUES ($1, 'm110', 1) RETURNING ref`,
		"m110-"+uuid.NewString()[:8]).Scan(&ref); err != nil {
		t.Fatal(err)
	}
	newPeer := func() (id, url string) {
		t.Helper()
		url = "https://m110-" + uuid.NewString()[:8] + ".example"
		if err := sqlDB.QueryRowContext(ctx, `INSERT INTO federation_peers (instance_url, display_name, instance_public_key, enabled, status, handshake_by_user_ref)
			VALUES ($1, 'm110', 'k', TRUE, 'connected', $2) RETURNING id`, url, ref).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id, url
	}
	peerA, urlA := newPeer()
	peerB, urlB := newPeer()
	peerC, _ := newPeer()
	actorA := urlA + "/users/alice"
	actorB := urlB + "/users/bob"
	key := func(c byte) []byte { return bytes.Repeat([]byte{c}, 32) }

	// The existing writes, as the remote package issues them today: the
	// display upsert, then an encryption key and a signing pin. Actor A
	// holds a key before 00110, so a backfill would show up below.
	upsert := func(actor, peer string) {
		t.Helper()
		exec(`INSERT INTO federation_remote_actors (actor_uri, peer_id, display_name, avatar_url) VALUES ($1, $2, 'm110', '')
			ON CONFLICT (actor_uri) DO UPDATE SET display_name = EXCLUDED.display_name, avatar_url = EXCLUDED.avatar_url,
			peer_id = EXCLUDED.peer_id, last_seen_at = NOW(), updated_at = NOW()`, actor, peer)
	}
	setKey := func(actor string, k []byte, v int32) {
		t.Helper()
		exec(`UPDATE federation_remote_actors SET encryption_public_key = $2, encryption_public_key_version = $3,
			encryption_public_key_updated_at = NOW() WHERE actor_uri = $1`, actor, k, v)
	}
	pin := func(actor, peer string, k []byte) int {
		t.Helper()
		return count(`WITH p AS (INSERT INTO federation_remote_actors (actor_uri, peer_id, signing_public_key, signing_key_id, signing_key_pinned_at)
			VALUES ($1, $2, $3, $1 || '#main-key', NOW())
			ON CONFLICT (actor_uri) DO UPDATE SET peer_id = EXCLUDED.peer_id, signing_public_key = EXCLUDED.signing_public_key,
			signing_key_id = EXCLUDED.signing_key_id, signing_key_pinned_at = EXCLUDED.signing_key_pinned_at, updated_at = NOW()
			WHERE federation_remote_actors.signing_public_key IS NULL
			RETURNING 1) SELECT count(*) FROM p`, actor, peer, k)
	}
	upsert(actorA, peerA)
	setKey(actorA, key(1), 1)
	if n := pin(actorA, peerA, key(9)); n != 1 {
		t.Fatalf("pin before 00110: %d rows, want 1", n)
	}

	const ledger = "federation_remote_encryption_key_observations"
	const lists = "federation_remote_encryption_key_lists"
	tableCount := func() int {
		t.Helper()
		return count(`SELECT count(*) FROM pg_class WHERE relnamespace = 'public'::regnamespace AND relname = ANY ($1)`,
			[]string{ledger, lists})
	}
	if n := tableCount(); n != 0 {
		t.Fatalf("before 00110: %d ledger tables exist", n)
	}

	up := func(stage string) {
		t.Helper()
		if _, err := p.UpTo(ctx, remoteKeyLedgerAtVersion); err != nil {
			t.Fatalf("%s: up to %d: %v", stage, remoteKeyLedgerAtVersion, err)
		}
		if n := tableCount(); n != 2 {
			t.Fatalf("%s: %d ledger tables, want 2", stage, n)
		}
		for _, tbl := range []string{ledger, lists} {
			if n := count(`SELECT count(*) FROM public.` + tbl); n != 0 {
				t.Fatalf("%s: %s has %d rows, want empty (no backfill)", stage, tbl, n)
			}
		}
		if got := actorShape(); got != actorBefore {
			t.Fatalf("%s: federation_remote_actors changed:\n got %s\nwant %s", stage, got, actorBefore)
		}
	}
	up("after Up")

	// Exact shape: columns, primary keys, checks and foreign keys, and
	// no trigger, default, sequence or extra index on either table.
	columns := func(tbl string) string {
		return text(`SELECT string_agg(column_name || ' ' || data_type || ' ' || is_nullable || ' ' || coalesce(column_default, '-'), ', ' ORDER BY ordinal_position)
			FROM information_schema.columns WHERE table_schema = 'public' AND table_name = $1`, tbl)
	}
	if got, want := columns(ledger), "actor_uri text NO -, key_lifetime bigint NO -, peer_id uuid NO -, version integer NO -, "+
		"public_key bytea NO -, first_source text NO -, first_observed_at timestamp with time zone NO -, "+
		"last_observed_at timestamp with time zone NO -, last_listed_at timestamp with time zone YES -, "+
		"delisted_at timestamp with time zone YES -"; got != want {
		t.Fatalf("%s columns:\n got %s\nwant %s", ledger, got, want)
	}
	if got, want := columns(lists), "actor_uri text NO -, key_lifetime bigint NO -, peer_id uuid NO -, "+
		"last_list_token bigint NO -, last_list_received_at timestamp with time zone NO -"; got != want {
		t.Fatalf("%s columns:\n got %s\nwant %s", lists, got, want)
	}
	constraints := func(tbl string) string {
		return text(`SELECT string_agg(conname || ' ' || pg_get_constraintdef(oid), '; ' ORDER BY conname)
			FROM pg_constraint WHERE conrelid = ('public.' || $1)::regclass`, tbl)
	}
	if got, want := constraints(ledger), strings.Join([]string{
		ledger + "_actor_uri_fkey FOREIGN KEY (actor_uri) REFERENCES federation_remote_actors(actor_uri) ON DELETE CASCADE",
		ledger + "_peer_id_fkey FOREIGN KEY (peer_id) REFERENCES federation_peers(id) ON DELETE CASCADE",
		ledger + "_pkey PRIMARY KEY (actor_uri, key_lifetime, version)",
		ledger + "_public_key_check CHECK ((octet_length(public_key) = 32))",
		ledger + "_source_check CHECK ((first_source = ANY (ARRAY['inline'::text, 'actor_document'::text])))",
		ledger + "_version_check CHECK ((version >= 1))",
	}, "; "); got != want {
		t.Fatalf("%s constraints:\n got %s\nwant %s", ledger, got, want)
	}
	if got, want := constraints(lists), strings.Join([]string{
		lists + "_actor_uri_fkey FOREIGN KEY (actor_uri) REFERENCES federation_remote_actors(actor_uri) ON DELETE CASCADE",
		lists + "_last_list_token_check CHECK ((last_list_token >= 0))",
		lists + "_peer_id_fkey FOREIGN KEY (peer_id) REFERENCES federation_peers(id) ON DELETE CASCADE",
		lists + "_pkey PRIMARY KEY (actor_uri, key_lifetime)",
	}, "; "); got != want {
		t.Fatalf("%s constraints:\n got %s\nwant %s", lists, got, want)
	}
	if n := count(`SELECT count(*) FROM pg_trigger WHERE tgrelid = ANY (ARRAY[('public.' || $1)::regclass, ('public.' || $2)::regclass]) AND NOT tgisinternal`,
		ledger, lists); n != 0 {
		t.Fatalf("%d triggers on the ledger tables, want 0", n)
	}
	if n := count(`SELECT count(*) FROM pg_index WHERE indrelid = ANY (ARRAY[('public.' || $1)::regclass, ('public.' || $2)::regclass]) AND NOT indisprimary`,
		ledger, lists); n != 0 {
		t.Fatalf("%d non-primary indexes on the ledger tables, want 0", n)
	}
	if n := count(`SELECT count(*) FROM pg_class WHERE relkind = 'S' AND relname LIKE 'federation_remote_encryption_key%'`); n != 0 {
		t.Fatalf("%d ledger sequences, want 0", n)
	}

	// Checks and foreign keys.
	observe := func(actor, peer string, lifetime int64, version int32, k []byte, source string) error {
		_, err := sqlDB.ExecContext(ctx, `INSERT INTO public.`+ledger+` (actor_uri, key_lifetime, peer_id, version, public_key, first_source,
			first_observed_at, last_observed_at) VALUES ($1, $2, $3, $4, $5, $6, NOW(), NOW())`, actor, lifetime, peer, version, k, source)
		return err
	}
	listState := func(actor, peer string, lifetime, token int64) error {
		_, err := sqlDB.ExecContext(ctx, `INSERT INTO public.`+lists+` (actor_uri, key_lifetime, peer_id, last_list_token, last_list_received_at)
			VALUES ($1, $2, $3, $4, NOW())`, actor, lifetime, peer, token)
		return err
	}
	for _, c := range []struct {
		what string
		err  error
	}{
		{"version 0", observe(actorA, peerA, 1, 0, key(2), "inline")},
		{"31-byte key", observe(actorA, peerA, 1, 2, key(2)[:31], "inline")},
		{"33-byte key", observe(actorA, peerA, 1, 2, append(key(2), 0), "inline")},
		{"unknown source", observe(actorA, peerA, 1, 2, key(2), "backfill")},
		{"unknown actor", observe(urlA+"/users/nobody", peerA, 1, 2, key(2), "inline")},
		{"unknown peer", observe(actorA, uuid.NewString(), 1, 2, key(2), "inline")},
		{"negative token", listState(actorA, peerA, 1, -1)},
		{"list for unknown actor", listState(urlA+"/users/nobody", peerA, 1, 0)},
		{"list for unknown peer", listState(actorA, uuid.NewString(), 1, 0)},
	} {
		if c.err == nil {
			t.Fatalf("%s: accepted, want refused", c.what)
		}
	}
	if err := observe(actorA, peerA, 1, 1, key(1), "inline"); err != nil {
		t.Fatalf("valid inline observation: %v", err)
	}
	if err := observe(actorA, peerA, 1, 2, key(2), "actor_document"); err != nil {
		t.Fatalf("valid document observation: %v", err)
	}
	refused("duplicate (actor, lifetime, version)", `INSERT INTO public.`+ledger+` (actor_uri, key_lifetime, peer_id, version, public_key,
		first_source, first_observed_at, last_observed_at) VALUES ($1, 1, $2, 1, $3, 'inline', NOW(), NOW())`, actorA, peerA, key(3))
	if err := listState(actorA, peerA, 1, 0); err != nil {
		t.Fatalf("valid list state: %v", err)
	}
	refused("duplicate list state", `INSERT INTO public.`+lists+` (actor_uri, key_lifetime, peer_id, last_list_token, last_list_received_at)
		VALUES ($1, 1, $2, 5, NOW())`, actorA, peerA)

	// Ordinary existing operations keep working with ledger rows present.
	// Milestone 1 has no lifetime mechanism, so a changed peer or pin on
	// the actor row leaves the ledger rows exactly as they were.
	upsert(actorB, peerB)
	setKey(actorB, key(4), 1)
	if n := pin(actorB, peerB, key(8)); n != 1 {
		t.Fatalf("pin after 00110: %d rows, want 1", n)
	}
	if n := pin(actorA, peerA, key(7)); n != 0 {
		t.Fatalf("pin over an existing pin after 00110: %d rows, want 0 (never replaced)", n)
	}
	setKey(actorA, key(5), 2)
	upsert(actorA, peerA)
	if err := observe(actorB, peerB, 1, 1, key(4), "inline"); err != nil {
		t.Fatalf("observation for B: %v", err)
	}
	if err := listState(actorB, peerB, 1, 3); err != nil {
		t.Fatalf("list state for B: %v", err)
	}
	// A row naming peer C for actor A: milestone 1 does not tie a row to
	// the actor's current peer, so this is only used to show that the
	// peer cascade works on its own.
	if err := observe(actorA, peerC, 2, 1, key(6), "inline"); err != nil {
		t.Fatalf("observation naming peer C: %v", err)
	}
	if err := listState(actorA, peerC, 2, 7); err != nil {
		t.Fatalf("list state naming peer C: %v", err)
	}
	rows := func() string {
		return text(`SELECT coalesce(string_agg(actor_uri || '/' || key_lifetime || '/' || version || '/' || peer_id, ' ' ORDER BY actor_uri COLLATE "C", key_lifetime, version), '')
			FROM public.` + ledger)
	}
	listRows := func() string {
		return text(`SELECT coalesce(string_agg(actor_uri || '/' || key_lifetime || '/' || peer_id, ' ' ORDER BY actor_uri COLLATE "C", key_lifetime), '') FROM public.` + lists)
	}
	// sorted joins expected rows in the byte order of COLLATE "C" above.
	sorted := func(s ...string) string { sort.Strings(s); return strings.Join(s, " ") }
	before := rows()
	exec(`UPDATE federation_remote_actors SET peer_id = $2 WHERE actor_uri = $1`, actorB, peerC)
	exec(`UPDATE federation_remote_actors SET signing_public_key = NULL, signing_key_id = NULL, signing_key_pinned_at = NULL WHERE actor_uri = $1`, actorB)
	if got := rows(); got != before {
		t.Fatalf("an actor row's peer or pin change touched ledger rows:\n got %s\nwant %s", got, before)
	}
	exec(`UPDATE federation_remote_actors SET peer_id = $2 WHERE actor_uri = $1`, actorB, peerB)
	if n := pin(actorB, peerB, key(8)); n != 1 {
		t.Fatalf("re-pin after clearing: %d rows, want 1", n)
	}

	// Peer cascade on its own: deleting peer C removes only the observation
	// and the list state naming C. Actor A, whose row belongs to peer A,
	// stays with its other rows, and the other list states stay.
	if got, want := listRows(), sorted(actorA+"/1/"+peerA, actorA+"/2/"+peerC, actorB+"/1/"+peerB); got != want {
		t.Fatalf("list state before deleting peer C:\n got %s\nwant %s", got, want)
	}
	exec(`DELETE FROM federation_peers WHERE id = $1`, peerC)
	if got, want := rows(), sorted(actorA+"/1/1/"+peerA, actorA+"/1/2/"+peerA, actorB+"/1/1/"+peerB); got != want {
		t.Fatalf("after deleting peer C:\n got %s\nwant %s", got, want)
	}
	if got, want := listRows(), sorted(actorA+"/1/"+peerA, actorB+"/1/"+peerB); got != want {
		t.Fatalf("list state after deleting peer C:\n got %s\nwant %s", got, want)
	}
	if n := count(`SELECT count(*) FROM federation_remote_actors WHERE actor_uri = $1`, actorA); n != 1 {
		t.Fatalf("deleting peer C removed actor A")
	}
	// Actor cascade on its own: deleting actor A's row removes its ledger
	// and list rows; peer A and actor B's rows stay.
	exec(`DELETE FROM federation_remote_actors WHERE actor_uri = $1`, actorA)
	if got, want := rows(), actorB+"/1/1/"+peerB; got != want {
		t.Fatalf("after deleting actor A:\n got %s\nwant %s", got, want)
	}
	if got, want := listRows(), actorB+"/1/"+peerB; got != want {
		t.Fatalf("list state after deleting actor A:\n got %s\nwant %s", got, want)
	}
	if n := count(`SELECT count(*) FROM federation_peers WHERE id = $1`, peerA); n != 1 {
		t.Fatalf("deleting actor A removed peer A")
	}

	if _, err := p.DownTo(ctx, remoteKeyLedgerBeforeVersion); err != nil {
		t.Fatalf("down to %d: %v", remoteKeyLedgerBeforeVersion, err)
	}
	if n := tableCount(); n != 0 {
		t.Fatalf("after Down: %d ledger tables remain", n)
	}
	if got := actorShape(); got != actorBefore {
		t.Fatalf("after Down: federation_remote_actors changed:\n got %s\nwant %s", got, actorBefore)
	}
	upsert(actorB, peerB)
	up("after Up again")
}
