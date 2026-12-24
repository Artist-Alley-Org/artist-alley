// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// #1776 against a live database: the fields work ledger (fields_work.go),
// its producers (migration 00145) and the fields Update they record
// (fields_update.go). Every obligation here is queued by a real trigger on
// a real change; the peers hold the four stored tokens because the test
// writes them into their stored intersection (asset-fields-1 is not
// advertised). Skips without AA_DB_PASSWORD.
//
// Other packages' tests may write the ledger concurrently (go test -p runs
// packages in parallel on one database), so every assertion reads only
// the rows and Updates naming this test's own assets, fields and peers.

package assetsend_test

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/assetsend"
)

type fwx struct {
	*afx
	names map[uuid.UUID]string
}

func newFwx(t *testing.T) *fwx {
	t.Helper()
	w := &fwx{afx: newAfx(t), names: map[uuid.UUID]string{}}
	w.name(w.fpeer, "P")
	w.name(w.peer, "Q") // fx's own peer: three tokens, never carryable
	w.dropWork()
	t.Cleanup(func() { _, _ = w.pool.Exec(context.Background(), `DELETE FROM federation_field_work`) })
	return w
}

func (w *fwx) name(id uuid.UUID, label string) uuid.UUID {
	w.names[id] = label
	return id
}

// dropWork deletes the work the fixtures' own changes queued (a peer's
// pairing, a grant, a seed value), so the test sees only what it asserts.
func (w *fwx) dropWork() {
	w.t.Helper()
	w.exec(`DELETE FROM federation_field_work`)
}

type querier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

// rowsIn renders the ledger rows naming this test's ids, oldest first, as
// "kind target[@peer]" with the test's labels; cursors are marked "+".
func (w *fwx) rowsIn(q querier) []string {
	w.t.Helper()
	ids := make([]uuid.UUID, 0, len(w.names))
	for id := range w.names {
		ids = append(ids, id)
	}
	rows, err := q.Query(context.Background(), `SELECT kind, asset_id, field_id, peer_id, asset_cursor IS NOT NULL OR peer_cursor IS NOT NULL
		FROM federation_field_work WHERE asset_id = ANY($1) OR field_id = ANY($1) OR peer_id = ANY($1) ORDER BY created_at, id`, ids)
	if err != nil {
		w.t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	label := func(id *uuid.UUID) string {
		if id == nil {
			return ""
		}
		if n, ok := w.names[*id]; ok {
			return n
		}
		return "?" + id.String()[:8]
	}
	for rows.Next() {
		var kind string
		var asset, field, peer *uuid.UUID
		var started bool
		if err := rows.Scan(&kind, &asset, &field, &peer, &started); err != nil {
			w.t.Fatal(err)
		}
		s := kind + " " + label(asset) + label(field)
		if peer != nil {
			s += "@" + label(peer)
		}
		if started {
			s += "+"
		}
		out = append(out, strings.TrimSpace(s))
	}
	if err := rows.Err(); err != nil {
		w.t.Fatal(err)
	}
	return out
}

func (w *fwx) rows() []string { return w.rowsIn(w.pool) }

func (w *fwx) processor(pool *pgxpool.Pool) assetsend.FieldsWork {
	return assetsend.FieldsWork{Pool: pool, Writer: w.writer, BaseURL: base,
		Username: func(context.Context, int64) string { return "owner" }}
}

// drain runs fresh pages until no row is left, and returns how many.
func (w *fwx) drain() int {
	w.t.Helper()
	for n := 0; n < 2000; n++ {
		worked, err := w.processor(w.pool).RunOnce(context.Background(), 0)
		if err != nil {
			w.t.Fatalf("page %d: %v", n, err)
		}
		if !worked {
			return n
		}
	}
	w.t.Fatal("the ledger never drained")
	return 0
}

// eligible is a public sealed asset granted to peer with its announcement
// recorded and its aa:Share sent.
func (w *fwx) eligible(label string, peers ...uuid.UUID) asset {
	w.t.Helper()
	a := w.newAsset("public", true)
	w.name(a.id, label)
	for _, p := range peers {
		if g := w.grantPeer(a, p, true); g.announcement == uuid.Nil {
			w.t.Fatal("nothing announced")
		}
	}
	return a
}

type fieldsSent struct {
	id        uuid.UUID
	objectURI string
	raw       []byte
	published time.Time
	member    string
	capture   assetsend.AssetFieldsCapture
}

// fieldsUpdates are a's fields Updates to peer, oldest first.
func (w *fwx) fieldsUpdates(a asset, peer uuid.UUID) []fieldsSent {
	w.t.Helper()
	rows, err := w.pool.Query(context.Background(), `SELECT act.id, act.object_uri, act.payload, act.published_at, act.payload->>'fields_capture'
		  FROM activities act JOIN federation_shares s ON s.id::text = act.payload->>'share_id'
		 WHERE act.source = 'local' AND act.activity_type = 'Update' AND act.object_local_id = $1 AND s.peer_id = $2
		   AND act.payload ? 'fields_capture'
		 ORDER BY act.published_at, act.id`, a.id.String(), peer)
	if err != nil {
		w.t.Fatal(err)
	}
	defer rows.Close()
	var out []fieldsSent
	for rows.Next() {
		var u fieldsSent
		var capture string
		if err := rows.Scan(&u.id, &u.objectURI, &u.raw, &u.published, &capture); err != nil {
			w.t.Fatal(err)
		}
		if err := json.Unmarshal([]byte(capture), &u.capture); err != nil {
			w.t.Fatal(err)
		}
		u.member = u.capture.Member
		out = append(out, u)
	}
	return out
}

func (w *fwx) members(u fieldsSent, peer uuid.UUID) (json.RawMessage, json.RawMessage, error) {
	return w.src.FieldsUpdateMembers(context.Background(), u.id, peer, u.objectURI, u.raw)
}

// texts are a member's entries as code -> text (other types as their
// type).
func texts(t *testing.T, member string) map[string]string {
	t.Helper()
	s, err := federation.ParseAssetFields(json.RawMessage(member))
	if err != nil {
		t.Fatalf("member %s: %v", member, err)
	}
	out := map[string]string{}
	for _, e := range s.Fields {
		if e.Value.Text != nil {
			out[e.Code] = *e.Value.Text
		} else {
			out[e.Code] = e.Type
		}
	}
	return out
}

// One obligation sends every carryable peer holding a live peer-wide
// original grant one Update with the current snapshot, a page at a time;
// a peer without the four tokens gets nothing; the members built at
// delivery are the version's aa:asset and the recorded aa:fields.
func TestFieldsWork_SendsEachCarryablePeerOneUpdate(t *testing.T) {
	w := newFwx(t)
	field, code := w.shared("caption", "text", nil)
	w.name(field, "F")
	p2 := w.name(w.fieldsPeer(allFieldsTokens), "P2")
	a := w.eligible("A", w.fpeer, p2, w.peer)
	w.dropWork()

	w.text(a.id, field, "Harbour at dawn")
	if got := w.rows(); !slices.Equal(got, []string{"asset A"}) {
		t.Fatalf("queued %v", got)
	}
	if pages := w.drain(); pages != 1 {
		t.Fatalf("%d pages for two peers", pages)
	}
	for _, p := range []uuid.UUID{w.fpeer, p2} {
		ups := w.fieldsUpdates(a, p)
		if len(ups) != 1 || !mapsEqual(texts(t, ups[0].member), map[string]string{code: "Harbour at dawn"}) {
			t.Fatalf("%s: %d Updates", w.names[p], len(ups))
		}
		asset, fields, err := w.members(ups[0], p)
		if err != nil {
			t.Fatalf("%s: members: %v", w.names[p], err)
		}
		if string(fields) != ups[0].member {
			t.Fatalf("%s: aa:fields %s, recorded %s", w.names[p], fields, ups[0].member)
		}
		m, err := federation.ParseArchivalAsset(asset)
		if err != nil || m.Version.Number != 1 || m.Description != nil || m.ID != a.uri {
			t.Fatalf("%s: aa:asset %+v %v", w.names[p], m, err)
		}
		if strings.Contains(string(asset), "description") {
			t.Fatalf("%s: a descriptive member in aa:asset", w.names[p])
		}
	}
	if n := len(w.fieldsUpdates(a, w.peer)); n != 0 {
		t.Fatalf("a peer without the four tokens got %d Updates", n)
	}
	if got := w.rows(); len(got) != 0 {
		t.Fatalf("left %v", got)
	}
	// Nothing changed, nothing is sent again.
	w.drain()
	if n := len(w.fieldsUpdates(a, w.fpeer)); n != 1 {
		t.Fatalf("%d Updates after an empty run", n)
	}
}

func mapsEqual(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if b[k] != v {
			return false
		}
	}
	return true
}

// Every producer queues its row in the transaction of the change (a
// rollback leaves nothing), and only for a change the policy can see.
func TestFieldsWork_ProducersQueueWithTheChange(t *testing.T) {
	w := newFwx(t)
	ctx := context.Background()
	field, _ := w.shared("caption", "text", nil)
	w.name(field, "F")
	plain, _ := w.def("plain", "text", nil)
	w.name(plain, "N")
	a := w.eligible("A", w.fpeer)
	w.text(a.id, field, "Seed")
	draft := w.newAsset("public", false)
	w.name(draft.id, "D")
	g := w.grantPeer(a, w.peer, false)
	w.dropWork()

	run := func(q string, args ...any) func(tx pgx.Tx) {
		return func(tx pgx.Tx) {
			if _, err := tx.Exec(ctx, q, args...); err != nil {
				t.Fatalf("%s: %v", q, err)
			}
		}
	}
	steps := []struct {
		name   string
		change func(tx pgx.Tx)
		want   []string
	}{
		{"a value inserted", run(`DELETE FROM asset_field_value WHERE asset_id = $1 AND field_id = $2;`, a.id, field), []string{"asset A"}},
		{"a value changed", run(`UPDATE asset_field_value SET value_text = 'Other' WHERE asset_id = $1 AND field_id = $2`, a.id, field),
			[]string{"asset A"}},
		{"a value rewritten unchanged", run(`UPDATE asset_field_value SET value_text = 'Seed' WHERE asset_id = $1 AND field_id = $2`, a.id, field),
			nil},
		{"a value of a field not opted in", run(`INSERT INTO asset_field_value (asset_id, field_id, value_text) VALUES ($1, $2, 'x')`, a.id, plain),
			nil},
		{"an opted-in definition changed", run(`UPDATE field_definition SET label = 'Renamed' WHERE id = $1`, field), []string{"field F"}},
		{"an opted-in definition's stamps only", run(`UPDATE field_definition SET updated_at = now() + interval '1 minute' WHERE id = $1`, field),
			nil},
		{"a definition not opted in changed", run(`UPDATE field_definition SET label = 'Renamed' WHERE id = $1`, plain), nil},
		{"a field opted in", run(`INSERT INTO federation_field_value_sharing (field_id, shared_by_user_ref) VALUES ($1, $2)`, plain, w.owner),
			[]string{"field N"}},
		{"a field opted out", run(`DELETE FROM federation_field_value_sharing WHERE field_id = $1`, field), []string{"field F"}},
		{"the asset's tier changed", run(`UPDATE assets SET sensitivity = 'team' WHERE id = $1`, a.id), []string{"asset A"}},
		{"the asset's title changed", run(`UPDATE assets SET title = 'Retitled' WHERE id = $1`, a.id), nil},
		{"the asset's owner changed", run(`UPDATE assets SET owner_user_ref = NULL WHERE id = $1`, a.id), []string{"asset A"}},
		{"a share revoked", run(`UPDATE federation_shares SET revoked_at = now() WHERE id = $1`, g.share), []string{"asset A@Q"}},
		{"a share's notes changed", run(`UPDATE federation_shares SET notes = 'n' WHERE id = $1`, g.share), nil},
		{"a share granted", func(tx pgx.Tx) {
			var act uuid.UUID
			if err := tx.QueryRow(ctx, `INSERT INTO activities (activity_uri, activity_type, actor_uri, actor_user_ref, payload)
				VALUES ($1, 'aa:Share', $2, $3, '{}'::jsonb) RETURNING id`, base+"/activities/"+uuid.NewString(), base+"/users/owner", w.owner).Scan(&act); err != nil {
				t.Fatal(err)
			}
			run(`INSERT INTO federation_shares (grantor_user_ref, object_kind, object_id, peer_id, scope, granted_activity_id, allow_original)
				VALUES ($1, 'asset', $2, $3, 'view', $4, TRUE)`, w.owner, draft.id, w.fpeer, act)(tx)
		}, []string{"asset D@P"}},
		{"a version sealed", run(`SELECT asset_version_seal($1, '[]'::jsonb)`, draft.version), []string{"asset D"}},
		{"a peer paired with the four tokens", func(tx pgx.Tx) {
			var id uuid.UUID
			if err := tx.QueryRow(ctx, `INSERT INTO federation_peers (instance_url, display_name, instance_public_key, enabled, status,
				    handshake_by_user_ref, capabilities) VALUES ($1, 'new', 'k', TRUE, 'connected', $2, $3::jsonb) RETURNING id`,
				"https://fields-"+uuid.NewString()[:8]+".example", w.owner, allFieldsTokens).Scan(&id); err != nil {
				t.Fatal(err)
			}
			w.name(id, "NEW")
		}, []string{"all @NEW"}},
		{"a peer renegotiated to the four tokens", run(`UPDATE federation_peers SET capabilities = $2::jsonb WHERE id = $1`, w.peer, allFieldsTokens),
			[]string{"all @Q"}},
		{"a carryable peer renamed", run(`UPDATE federation_peers SET display_name = 'Renamed' WHERE id = $1`, w.fpeer), nil},
		{"a peer blocked, unblocked and resumed", func(tx pgx.Tx) {
			// A blocked peer is always disabled, and unblocking leaves it
			// disabled: only the resume makes it carryable again.
			run(`UPDATE federation_peers SET blocked = TRUE, enabled = FALSE WHERE id = $1`, w.fpeer)(tx)
			run(`UPDATE federation_peers SET blocked = FALSE WHERE id = $1`, w.fpeer)(tx)
			if got := w.rowsIn(tx); len(got) != 0 {
				t.Fatalf("a block or an unblock queued %v", got)
			}
			run(`UPDATE federation_peers SET enabled = TRUE WHERE id = $1`, w.fpeer)(tx)
		}, []string{"all @P"}},
	}
	// The first step's DELETE is a clear; insert the value back inside the
	// same transaction for the "inserted" case.
	steps[0].change = func(tx pgx.Tx) {
		run(`DELETE FROM asset_field_value WHERE asset_id = $1 AND field_id = $2`, a.id, field)(tx)
		if got := w.rowsIn(tx); !slices.Equal(got, []string{"asset A"}) {
			t.Fatalf("a value cleared queued %v", got)
		}
		run(`DELETE FROM federation_field_work`)(tx)
		run(`INSERT INTO asset_field_value (asset_id, field_id, value_text) VALUES ($1, $2, 'Again')`, a.id, field)(tx)
	}
	for _, s := range steps {
		// The rollback is deferred, so a failed step releases its connection.
		got := func() []string {
			tx, err := w.pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = tx.Rollback(ctx) }()
			s.change(tx)
			return w.rowsIn(tx)
		}()
		if !slices.Equal(got, s.want) {
			t.Errorf("%s: queued %v, want %v", s.name, got, s.want)
		}
		if after := w.rows(); len(after) != 0 {
			t.Fatalf("%s: a rolled-back change left %v", s.name, after)
		}
	}
	// A committed change keeps its row.
	w.text(a.id, field, "Committed")
	if got := w.rows(); !slices.Equal(got, []string{"asset A"}) {
		t.Fatalf("committed: %v", got)
	}
}

// With no peer able to carry the profile, no producer queues anything:
// the ordinary write path pays one indexed peer check per row and writes
// nothing. The check holds the shared peer lock, so no peer can become
// carryable while the transaction runs; a moment when another package's
// test holds such a peer is waited out.
func TestFieldsWork_NothingIsQueuedWithoutACarryablePeer(t *testing.T) {
	f := newFx(t)
	ctx := context.Background()
	w := &fwx{afx: &afx{fx: f, prefix: "af" + strings.ReplaceAll(uuid.NewString()[:8], "-", "")}, names: map[uuid.UUID]string{}}
	t.Cleanup(func() {
		_, _ = f.pool.Exec(context.Background(), `DELETE FROM field_definition WHERE code LIKE $1`, w.prefix+"%")
	})
	field, _ := w.def("caption", "text", nil)
	w.name(field, "F")
	a := w.newAsset("public", false)
	w.name(a.id, "A")
	w.name(f.peer, "Q")
	deadline := time.Now().Add(2 * time.Minute)
	for {
		tx, err := f.pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		// The rollback is deferred too, so a failed check releases its
		// connection (the loop returns after its one checked attempt).
		defer func() { _ = tx.Rollback(ctx) }()
		var carryable bool
		if err := tx.QueryRow(ctx, `SELECT federation_fields_carryable()`).Scan(&carryable); err != nil {
			t.Fatal(err)
		}
		if carryable {
			_ = tx.Rollback(ctx)
			if time.Now().After(deadline) {
				t.Fatal("a carryable peer stayed in the database for two minutes")
			}
			time.Sleep(20 * time.Millisecond)
			continue
		}
		for _, q := range []struct {
			sql  string
			args []any
		}{
			{`INSERT INTO federation_field_value_sharing (field_id, shared_by_user_ref) VALUES ($1, $2)`, []any{field, f.owner}},
			{`INSERT INTO asset_field_value (asset_id, field_id, value_text) VALUES ($1, $2, 'x')`, []any{a.id, field}},
			{`UPDATE field_definition SET label = 'Renamed' WHERE id = $1`, []any{field}},
			{`UPDATE assets SET sensitivity = 'team' WHERE id = $1`, []any{a.id}},
			{`SELECT asset_version_seal($1, '[]'::jsonb)`, []any{a.version}},
			{`UPDATE federation_peers SET display_name = 'Renamed' WHERE id = $1`, []any{f.peer}},
		} {
			if _, err := tx.Exec(ctx, q.sql, q.args...); err != nil {
				t.Fatalf("%s: %v", q.sql, err)
			}
		}
		got := w.rowsIn(tx)
		_ = tx.Rollback(ctx)
		if len(got) != 0 {
			t.Fatalf("queued %v with no carryable peer", got)
		}
		return
	}
}

// hookAt runs fn once, synchronously, when the traced pool first starts a
// query containing marker (armed only while on).
type hookAt struct {
	mu     sync.Mutex
	on     bool
	marker string
	fn     func()
	ran    bool
}

func (h *hookAt) TraceQueryStart(ctx context.Context, _ *pgx.Conn, d pgx.TraceQueryStartData) context.Context {
	h.mu.Lock()
	fire := h.on && !h.ran && strings.Contains(d.SQL, h.marker)
	if fire {
		h.ran = true
	}
	h.mu.Unlock()
	if fire {
		h.fn()
	}
	return ctx
}

func (h *hookAt) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

// A not-started row absorbs the rows its snapshot saw: three committed
// edits are one page and one Update with the last value. A change
// committed after the page's snapshot keeps its own row (here a grant
// change of P, which does not touch the asset row) and its own later
// Update.
func TestFieldsWork_CoalescesOnlyWhatTheSnapshotSaw(t *testing.T) {
	w := newFwx(t)
	field, code := w.shared("caption", "text", nil)
	w.name(field, "F")
	a := w.eligible("A", w.fpeer)
	var share uuid.UUID
	if err := w.pool.QueryRow(context.Background(), `SELECT id FROM federation_shares WHERE object_id = $1 AND peer_id = $2`, a.id, w.fpeer).
		Scan(&share); err != nil {
		t.Fatal(err)
	}
	w.dropWork()
	for _, v := range []string{"one", "two", "three"} {
		w.text(a.id, field, v)
	}
	if got := w.rows(); !slices.Equal(got, []string{"asset A", "asset A", "asset A"}) {
		t.Fatalf("queued %v", got)
	}
	h := &hookAt{marker: "DELETE FROM federation_field_work WHERE id IN", fn: func() {
		w.exec(`UPDATE federation_shares SET expires_at = now() + interval '1 year' WHERE id = $1`, share)
	}}
	traced := w.poolTracedBy(h)
	h.on = true
	worked, err := w.processor(traced).RunOnce(context.Background(), 0)
	if err != nil || !worked || !h.ran {
		t.Fatalf("page: %v %v (hook %v)", worked, err, h.ran)
	}
	ups := w.fieldsUpdates(a, w.fpeer)
	if len(ups) != 1 || texts(t, ups[0].member)[code] != "three" {
		t.Fatalf("%d Updates after one page", len(ups))
	}
	if got := w.rows(); !slices.Equal(got, []string{"asset A@P"}) {
		t.Fatalf("after the page: %v, want the later change's own row", got)
	}
	w.drain()
	if ups = w.fieldsUpdates(a, w.fpeer); len(ups) != 2 || !ups[1].published.After(ups[0].published) {
		t.Fatalf("%d Updates after the later change", len(ups))
	}
}

// A value edit committed after a page's snapshot also writes the asset
// row (its search text), so the page cannot lock that row: it fails
// (SQLSTATE 40001) and keeps nothing, coalescing included, and the next
// page captures the edit.
func TestFieldsWork_AnEditAfterTheSnapshotFailsThePage(t *testing.T) {
	w := newFwx(t)
	field, code := w.shared("caption", "text", nil)
	w.name(field, "F")
	a := w.eligible("A", w.fpeer)
	w.dropWork()
	w.text(a.id, field, "one")
	w.text(a.id, field, "two")
	h := &hookAt{marker: "DELETE FROM federation_field_work WHERE id IN", fn: func() { w.text(a.id, field, "three") }}
	traced := w.poolTracedBy(h)
	h.on = true
	_, err := w.processor(traced).RunOnce(context.Background(), 0)
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "40001" {
		t.Fatalf("page: %v, want a serialization failure", err)
	}
	if got := w.rows(); !slices.Equal(got, []string{"asset A", "asset A", "asset A"}) || len(w.fieldsUpdates(a, w.fpeer)) != 0 {
		t.Fatalf("the failed page kept %v", got)
	}
	if pages := w.drain(); pages != 1 {
		t.Fatalf("%d pages", pages)
	}
	ups := w.fieldsUpdates(a, w.fpeer)
	if len(ups) != 1 || texts(t, ups[0].member)[code] != "three" {
		t.Fatalf("%d Updates", len(ups))
	}
}

// Clearing the last value sends an empty snapshot, which is itself a
// valid, complete aa:fields; it orders after the one it replaces.
func TestFieldsWork_AClearSendsAnEmptySnapshot(t *testing.T) {
	w := newFwx(t)
	field, code := w.shared("caption", "text", nil)
	w.name(field, "F")
	a := w.eligible("A", w.fpeer)
	w.text(a.id, field, "Kept until cleared")
	w.dropWork()
	w.text(a.id, field, "Set")
	w.drain()
	w.exec(`DELETE FROM asset_field_value WHERE asset_id = $1 AND field_id = $2`, a.id, field)
	if got := w.rows(); !slices.Equal(got, []string{"asset A"}) {
		t.Fatalf("a clear queued %v", got)
	}
	w.drain()
	ups := w.fieldsUpdates(a, w.fpeer)
	if len(ups) != 2 || texts(t, ups[0].member)[code] != "Set" || len(texts(t, ups[1].member)) != 0 {
		t.Fatalf("%d Updates", len(ups))
	}
	if !ups[1].published.After(ups[0].published) {
		t.Fatal("the clear does not order after the value")
	}
	_, fields, err := w.members(ups[1], w.fpeer)
	if err != nil || string(fields) != `{"fields":[]}` {
		t.Fatalf("the empty snapshot at delivery: %s %v", fields, err)
	}
}

// A change concerning one peer sends to that peer only, and an Update
// recorded for one peer is never built for another.
func TestFieldsWork_PeersAreIsolated(t *testing.T) {
	w := newFwx(t)
	field, _ := w.shared("caption", "text", nil)
	w.name(field, "F")
	p2 := w.name(w.fieldsPeer(allFieldsTokens), "P2")
	a := w.eligible("A", w.fpeer)
	w.text(a.id, field, "Value")
	w.drain()
	if len(w.fieldsUpdates(a, w.fpeer)) != 1 {
		t.Fatal("not sent to P")
	}

	// Granting P2 sends to P2 alone.
	g2 := w.grantPeer(a, p2, true)
	if got := w.rows(); !slices.Equal(got, []string{"asset A@P2"}) {
		t.Fatalf("a grant to P2 queued %v", got)
	}
	w.drain()
	if n, n2 := len(w.fieldsUpdates(a, w.fpeer)), len(w.fieldsUpdates(a, p2)); n != 1 || n2 != 1 {
		t.Fatalf("after the grant to P2: P %d, P2 %d", n, n2)
	}
	// P2's Update is not P's.
	up2 := w.fieldsUpdates(a, p2)[0]
	if _, _, err := w.members(up2, w.fpeer); !errors.Is(err, federation.ErrNotFederated) {
		t.Fatalf("P2's Update built for P: %v", err)
	}
	// Revoking P2 queues work for P2 alone, which records nothing.
	w.revokeShare(g2)
	w.drain()
	if n, n2 := len(w.fieldsUpdates(a, w.fpeer)), len(w.fieldsUpdates(a, p2)); n != 1 || n2 != 1 {
		t.Fatalf("after the revoke: P %d, P2 %d", n, n2)
	}
	// A third peer pairing with the four tokens gets every asset it holds a
	// grant of, and nobody else gets anything.
	p3 := w.name(w.fieldsPeer(`["archival-1","original-transfer-1"]`), "P3")
	w.grantPeer(a, p3, true)
	w.dropWork()
	w.exec(`UPDATE federation_peers SET capabilities = $2::jsonb WHERE id = $1`, p3, allFieldsTokens)
	if got := w.rows(); !slices.Equal(got, []string{"all @P3"}) {
		t.Fatalf("P3's pairing queued %v", got)
	}
	w.drain()
	if n, n3 := len(w.fieldsUpdates(a, w.fpeer)), len(w.fieldsUpdates(a, p3)); n != 1 || n3 != 1 {
		t.Fatalf("after P3's pairing: P %d, P3 %d", n, n3)
	}
}

// A recorded Update whose authority or privacy changed before delivery is
// refused whole (never with an entry stripped); the change queues work
// that records the new snapshot, or nothing when the asset no longer
// qualifies.
func TestFieldsWork_AStaleSnapshotIsRefusedWhole(t *testing.T) {
	w := newFwx(t)
	field, code := w.shared("caption", "text", nil)
	other, otherCode := w.shared("credit", "text", nil)
	w.name(field, "F")
	w.name(other, "G")
	a := w.eligible("A", w.fpeer)
	w.text(a.id, field, "Secret caption")
	w.text(a.id, other, "Studio")
	w.dropWork()
	w.exec(`UPDATE assets SET title = title WHERE id = $1`, a.id) // no work
	w.text(a.id, other, "Studio B")
	w.drain()
	first := w.fieldsUpdates(a, w.fpeer)
	if len(first) != 1 || !mapsEqual(texts(t, first[0].member), map[string]string{code: "Secret caption", otherCode: "Studio B"}) {
		t.Fatalf("first: %d", len(first))
	}

	// Opting the caption out refuses the recorded snapshot whole.
	w.exec(`DELETE FROM federation_field_value_sharing WHERE field_id = $1`, field)
	if _, _, err := w.members(first[0], w.fpeer); !errors.Is(err, federation.ErrNotFederated) {
		t.Fatalf("after the opt-out: %v", err)
	} else {
		wantFieldsRefused(t, err, assetsend.FieldsRefusedFieldWithheld, 0)
	}
	if got := w.rows(); !slices.Equal(got, []string{"field F"}) {
		t.Fatalf("the opt-out queued %v", got)
	}
	w.drain()
	ups := w.fieldsUpdates(a, w.fpeer)
	if len(ups) != 2 || !mapsEqual(texts(t, ups[1].member), map[string]string{otherCode: "Studio B"}) {
		t.Fatalf("after the opt-out: %d Updates", len(ups))
	}
	if _, _, err := w.members(ups[1], w.fpeer); err != nil {
		t.Fatalf("the new snapshot: %v", err)
	}

	// A new privacy restriction (the tier) refuses it, and records nothing.
	w.exec(`UPDATE assets SET sensitivity = 'restricted' WHERE id = $1`, a.id)
	if _, _, err := w.members(ups[1], w.fpeer); !errors.Is(err, federation.ErrNotFederated) {
		t.Fatalf("after the tier change: %v", err)
	}
	w.drain()
	if n := len(w.fieldsUpdates(a, w.fpeer)); n != 2 {
		t.Fatalf("%d Updates for a restricted asset", n)
	}
}

// Work for a peer told no sealed version yet records nothing; the seal
// that follows (a grant may announce a draft) queues the asset again, and
// its Update names the sealed version.
func TestFieldsWork_WaitsForASealedAnnouncedVersion(t *testing.T) {
	w := newFwx(t)
	field, code := w.shared("caption", "text", nil)
	w.name(field, "F")
	a := w.newAsset("public", false)
	w.name(a.id, "A")
	w.text(a.id, field, "Before the seal")
	g := w.grantPeer(a, w.fpeer, true)
	if g.announcement == uuid.Nil {
		t.Fatal("the draft was not announced")
	}
	// An asset granted with no announcement at all.
	b := w.newAsset("public", true)
	w.name(b.id, "B")
	w.text(b.id, field, "Never announced")
	w.grantPeer(b, w.fpeer, false)
	if got := w.rows(); !slices.Contains(got, "asset A@P") || !slices.Contains(got, "asset B@P") {
		t.Fatalf("the grants queued %v", got)
	}
	w.drain()
	if n, nb := len(w.fieldsUpdates(a, w.fpeer)), len(w.fieldsUpdates(b, w.fpeer)); n != 0 || nb != 0 {
		t.Fatalf("before a sealed announced version: A %d, B %d", n, nb)
	}
	w.seal(a)
	if got := w.rows(); !slices.Equal(got, []string{"asset A"}) {
		t.Fatalf("the seal queued %v", got)
	}
	w.drain()
	ups := w.fieldsUpdates(a, w.fpeer)
	if len(ups) != 1 || texts(t, ups[0].member)[code] != "Before the seal" {
		t.Fatalf("after the seal: %d", len(ups))
	}
	var named string
	_ = w.pool.QueryRow(context.Background(), `SELECT payload->>'version_id' FROM activities WHERE id = $1`, ups[0].id).Scan(&named)
	if named != a.version.String() {
		t.Fatalf("names version %s, sealed %s", named, a.version)
	}
}

// Two pages of one asset serialize: a page whose snapshot predates
// another page's commit for the same asset fails (SQLSTATE 40001) and
// keeps nothing, so no older snapshot is ever recorded after a newer one;
// a fresh page then records the current one, ordered last.
func TestFieldsWork_PagesOfOneAssetSerialize(t *testing.T) {
	w := newFwx(t)
	field, code := w.shared("caption", "text", nil)
	w.name(field, "F")
	p2 := w.name(w.fieldsPeer(allFieldsTokens), "P2")
	a := w.eligible("A", w.fpeer, p2)
	w.text(a.id, field, "Old")
	w.drain() // the send state row exists from here on
	before := len(w.fieldsUpdates(a, w.fpeer))
	w.dropWork()

	// Two one-peer rows of the same asset: page X claims P's and, as it
	// is about to order itself, page Y records P2's under a newer value.
	w.exec(`INSERT INTO federation_field_work (kind, asset_id, peer_id) VALUES ('asset', $1, $2)`, a.id, w.fpeer)
	w.exec(`INSERT INTO federation_field_work (kind, asset_id, peer_id) VALUES ('asset', $1, $2)`, a.id, p2)
	h := &hookAt{marker: "INSERT INTO federation_field_send_state", fn: func() {
		w.text(a.id, field, "New")
		if worked, err := w.processor(w.pool).RunOnce(context.Background(), 0); err != nil || !worked {
			t.Errorf("page Y: %v %v", worked, err)
		}
	}}
	traced := w.poolTracedBy(h)
	h.on = true
	_, err := w.processor(traced).RunOnce(context.Background(), 0)
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "40001" {
		t.Fatalf("page X: %v, want a serialization failure", err)
	}
	if n := len(w.fieldsUpdates(a, w.fpeer)); n != before {
		t.Fatalf("the failed page recorded (%d Updates, was %d)", n, before)
	}
	w.drain()
	ups := w.fieldsUpdates(a, w.fpeer)
	last := ups[len(ups)-1]
	if texts(t, last.member)[code] != "New" {
		t.Fatalf("the last Update to P carries %v", texts(t, last.member))
	}
	for _, u := range ups[:len(ups)-1] {
		if !last.published.After(u.published) {
			t.Fatal("the newest snapshot does not order last")
		}
	}
}

// The runner records queued work on start, records work queued later
// after its idle wait, logs only its constant events, and returns when its
// context ends.
func TestFieldsWorkRunner_RecordsQueuedWorkAndStops(t *testing.T) {
	w := newFwx(t)
	field, code := w.shared("caption", "text", nil)
	w.name(field, "F")
	a := w.eligible("A", w.fpeer)
	w.dropWork()
	w.text(a.id, field, "First")
	pool := w.poolWith(nil, nil)
	logs := &syncBuffer{}
	r := &assetsend.FieldsWorkRunner{
		Work:   assetsend.FieldsWork{Pool: pool, Writer: w.writer},
		Origin: func(context.Context) string { return base },
		Logger: slog.New(slog.NewTextHandler(logs, nil)),
		Idle:   20 * time.Millisecond, Yield: time.Millisecond, Backoff: 20 * time.Millisecond,
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		r.Run(ctx)
	}()
	defer func() {
		cancel()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Error("the runner did not return after its context ended")
		}
	}()
	waitFor(t, "the first Update", 30*time.Second, func() bool { return len(w.fieldsUpdates(a, w.fpeer)) == 1 })
	w.text(a.id, field, "Second")
	waitFor(t, "the second Update", 30*time.Second, func() bool { return len(w.fieldsUpdates(a, w.fpeer)) == 2 })
	ups := w.fieldsUpdates(a, w.fpeer)
	if texts(t, ups[0].member)[code] != "First" || texts(t, ups[1].member)[code] != "Second" {
		t.Fatal("the runner's Updates are not the two snapshots in order")
	}
	cancel()
	<-done
	for _, line := range strings.Split(strings.TrimSpace(logs.String()), "\n") {
		if line == "" {
			continue
		}
		if !strings.Contains(line, "msg=fields_work.") || strings.Contains(line, "First") || strings.Contains(line, "Second") {
			t.Fatalf("log line %q", line)
		}
	}
}
