// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// Integration tests for the #1581 document list writer (ADR 0105, accepted,
// milestone 4 S2), against the disposable test database, on synthetic
// fixtures only: invalid input, an unknown actor, the history switch off or
// unreadable, binding mismatches, first, repeated, omitted and re-listed
// versions with backward receipt times, same-version conflicts with a full
// rollback, stale and equal tokens, out-of-order and concurrent
// application, the cap with its protection and order, cleanup only on
// success with the current key and cache untouched, and failed statements,
// cancellation and failed or unacknowledged commits without partial state.
//
// It reuses the sweep and inline writer tests' fixture, trigger injection
// and wrapTx seam. Skips when AA_DB_PASSWORD is unset.

package remote

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/inbox"
)

var (
	listT1 = time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)
	listT2 = listT1.Add(time.Hour)
	listT3 = listT2.Add(time.Hour)
)

// lkey is a deterministic synthetic 32-byte key for (tag, version).
func lkey(tag string, v int32) []byte {
	h := sha256.Sum256([]byte(fmt.Sprintf("r1073/%s/%d", tag, v)))
	return h[:]
}

// entries builds a list of versions (given highest first) keyed by tag.
func entries(tag string, versions ...int32) []federation.EncryptionPublicKeyEntry {
	out := make([]federation.EncryptionPublicKeyEntry, len(versions))
	for i, v := range versions {
		out[i] = federation.EncryptionPublicKeyEntry{PublicKey: lkey(tag, v), Version: v}
	}
	return out
}

// listApp is an application of es for the actor the capture names.
func listApp(uri string, obs *inbox.VerifiedKeySnapshot, token int64, at time.Time, es []federation.EncryptionPublicKeyEntry) KeyListApplication {
	c := *obs
	c.ReceivedAt = at
	return KeyListApplication{ActorURI: uri, Capture: c, Token: token, Entries: es}
}

// token allocates a real list token.
func (f *sweepFixture) token() int64 {
	f.t.Helper()
	k, err := New(f.pool).AllocateKeyListToken(f.t.Context())
	if err != nil {
		f.t.Fatal(err)
	}
	return k
}

// listedRow is one observation row with its list fields.
type listedRow struct {
	key                []byte
	source             string
	first, last        time.Time
	listedAt, delisted *time.Time
}

func (r listedRow) active() bool { return r.listedAt != nil && r.delisted == nil }

func (f *sweepFixture) listedRows(uri string, lifetime int64) map[int32]listedRow {
	f.t.Helper()
	rs, err := f.pool.Query(f.t.Context(), `SELECT version, public_key, first_source, first_observed_at, last_observed_at, last_listed_at, delisted_at
		FROM federation_remote_encryption_key_observations WHERE actor_uri = $1 AND key_lifetime = $2`, uri, lifetime)
	if err != nil {
		f.t.Fatal(err)
	}
	defer rs.Close()
	out := map[int32]listedRow{}
	for rs.Next() {
		var v int32
		var r listedRow
		if err := rs.Scan(&v, &r.key, &r.source, &r.first, &r.last, &r.listedAt, &r.delisted); err != nil {
			f.t.Fatal(err)
		}
		out[v] = r
	}
	if err := rs.Err(); err != nil {
		f.t.Fatal(err)
	}
	return out
}

// craft inserts one observation row with the given list fields.
func (f *sweepFixture) craft(uri string, lifetime int64, v int32, key []byte, source string, at time.Time, listed, delisted *time.Time) {
	f.t.Helper()
	if _, err := f.pool.Exec(f.t.Context(), `INSERT INTO federation_remote_encryption_key_observations
		(actor_uri, key_lifetime, peer_id, version, public_key, first_source, first_observed_at, last_observed_at, last_listed_at, delisted_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $7, $8, $9)`, uri, lifetime, f.peer, v, key, source, at, listed, delisted); err != nil {
		f.t.Fatal(err)
	}
}

func versionsOf(rows map[int32]listedRow, pred func(listedRow) bool) []int32 {
	var out []int32
	for v, r := range rows {
		if pred == nil || pred(r) {
			out = append(out, v)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i] > out[j] })
	return out
}

func eqVersions(a, b []int32) bool { return fmt.Sprint(a) == fmt.Sprint(b) }

func tp(t time.Time) *time.Time { return &t }

func sameTime(p *time.Time, t time.Time) bool { return p != nil && p.Equal(t) }

// listFaultTx wraps ApplyKeyList's real transaction (Handler.wrapTx).
type listFaultTx struct {
	pgx.Tx
	failSwitch bool  // the switch read runs a statement that fails on the server
	commitErr  error // returned after the real commit succeeded (a lost acknowledgement)
	commits    int
}

func (f *listFaultTx) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	if f.failSwitch && strings.Contains(sql, "FROM system_config") {
		return f.Tx.QueryRow(ctx, `SELECT ('`+faultMarker+` ' || $1::text)::int::text::jsonb`, args...)
	}
	return f.Tx.QueryRow(ctx, sql, args...)
}

func (f *listFaultTx) Commit(ctx context.Context) error {
	f.commits++
	if err := f.Tx.Commit(ctx); err != nil {
		return err
	}
	return f.commitErr
}

func withListFaults(h *Handler, ft *listFaultTx) {
	h.wrapTx = func(tx pgx.Tx) pgx.Tx {
		ft.Tx = tx
		return ft
	}
}

// noListState fails when the lifetime holds list state.
func noListState(f *sweepFixture, uri string, lifetime int64, when string) {
	f.t.Helper()
	if s, ok := f.listState(uri, lifetime); ok {
		f.t.Fatalf("%s: list state written: token %d", when, s.token)
	}
}

func TestKeyListWriter_InvalidInputUnknownActorAndSwitch(t *testing.T) {
	pool := sweepPool(t)
	f := newSweepFixture(t, pool)
	h := newWriterHandler(pool)
	ctx := t.Context()
	uri, obs := f.pinned("switch")
	good := listApp(uri, obs, 7, listT1, entries("s", 2, 1))

	bad := map[string]func(*KeyListApplication){
		"no actor uri":      func(a *KeyListApplication) { a.ActorURI = "" },
		"zero token":        func(a *KeyListApplication) { a.Token = 0 },
		"no entries":        func(a *KeyListApplication) { a.Entries = nil },
		"33 entries":        func(a *KeyListApplication) { a.Entries = make([]federation.EncryptionPublicKeyEntry, 33) },
		"ascending":         func(a *KeyListApplication) { a.Entries = entries("s", 1, 2) },
		"repeated":          func(a *KeyListApplication) { a.Entries = entries("s", 2, 2) },
		"short key":         func(a *KeyListApplication) { a.Entries[0].PublicKey = a.Entries[0].PublicKey[:31] },
		"version zero":      func(a *KeyListApplication) { a.Entries = entries("s", 1, 0) },
		"short pin":         func(a *KeyListApplication) { a.Capture.SigningKey = a.Capture.SigningKey[:16] },
		"zero lifetime":     func(a *KeyListApplication) { a.Capture.Lifetime = 0 },
		"zero receipt time": func(a *KeyListApplication) { a.Capture.ReceivedAt = time.Time{} },
	}
	for name, mutate := range bad {
		a := good
		a.Entries = entries("s", 2, 1)
		a.Capture.SigningKey = append([]byte(nil), obs.SigningKey...)
		mutate(&a)
		res, err := h.ApplyKeyList(ctx, a)
		if !errors.Is(err, ErrKeyListInvalid) || res.Outcome != KeyListInvalid || res.Commit != CommitNotAttempted {
			t.Errorf("%s: %+v, %v", name, res, err)
		}
	}

	if res, err := h.ApplyKeyList(ctx, listApp(f.prefix+"nobody", obs, 7, listT1, entries("s", 1))); err != nil || res.Outcome != KeyListNoActor {
		t.Fatalf("unknown actor: %+v, %v", res, err)
	}

	// The switch: absent, or any value but JSON true, is off.
	for _, raw := range []string{"", `false`, `"true"`, `1`, `null`, `{"on":true}`} {
		if raw == "" {
			f.clearSwitch()
		} else {
			f.setSwitch(raw)
		}
		if res, err := h.ApplyKeyList(ctx, good); err != nil || res.Outcome != KeyListDisabled || res.Commit != CommitNotAttempted {
			t.Fatalf("switch %q: %+v, %v", raw, res, err)
		}
	}
	noListState(f, uri, obs.Lifetime, "switch off")
	if rows := f.listedRows(uri, obs.Lifetime); len(rows) != 0 {
		t.Fatalf("rows with the switch off: %d", len(rows))
	}

	// An unreadable switch fails the application with a fixed class.
	f.setSwitch(`true`)
	ft := &listFaultTx{failSwitch: true}
	withListFaults(h, ft)
	res, err := h.ApplyKeyList(ctx, good)
	if err == nil || res.Outcome != KeyListFailed || res.ErrorClass != "22P02" || res.Commit != CommitNotAttempted || ft.commits != 0 {
		t.Fatalf("unreadable switch: %+v, %v, commits %d", res, err, ft.commits)
	}
	if strings.Contains(fmt.Sprintf("%+v", res), faultMarker) {
		t.Fatal("result carries error text")
	}
	noListState(f, uri, obs.Lifetime, "unreadable switch")
	h.wrapTx = nil

	// Switched on, the same application applies.
	if res, err := h.ApplyKeyList(ctx, good); err != nil || res.Outcome != KeyListApplied || res.Commit != CommitConfirmed || res.Inserted != 2 {
		t.Fatalf("switch on: %+v, %v", res, err)
	}
}

func TestKeyListWriter_BindingMismatchWritesNothing(t *testing.T) {
	pool := sweepPool(t)
	f := newSweepFixture(t, pool)
	h := newWriterHandler(pool)
	f.setSwitch(`true`)
	ctx := t.Context()
	uri, obs := f.pinned("binding")
	stale := staleLifetime(obs.Lifetime, 1)
	f.observe(uri, stale, 1)
	f.list(uri, stale)
	for name, mutate := range map[string]func(*inbox.VerifiedKeySnapshot){
		"lifetime": func(c *inbox.VerifiedKeySnapshot) { c.Lifetime++ },
		"peer":     func(c *inbox.VerifiedKeySnapshot) { c.PeerID = uuid.New() },
		"pin":      func(c *inbox.VerifiedKeySnapshot) { c.SigningKey = lkey("otherpin", 1) },
	} {
		c := *obs
		c.SigningKey = append([]byte(nil), obs.SigningKey...)
		mutate(&c)
		res, err := h.ApplyKeyList(ctx, listApp(uri, &c, f.token(), listT1, entries("b", 3, 2)))
		if err != nil || res.Outcome != KeyListBindingMismatch || res.Commit != CommitNotAttempted {
			t.Fatalf("%s mismatch: %+v, %v", name, res, err)
		}
	}
	noListState(f, uri, obs.Lifetime, "binding mismatch")
	if rows := f.listedRows(uri, obs.Lifetime); len(rows) != 0 {
		t.Fatalf("rows after a mismatch: %d", len(rows))
	}
	if got := f.rows(uri); !got[[2]int64{stale, 1}] {
		t.Fatal("earlier-lifetime observation removed without an application")
	}
	if got := f.listLifetimes(uri); !got[stale] {
		t.Fatal("earlier-lifetime list state removed without an application")
	}
}

func TestKeyListWriter_ListedOmittedRelistedAndReceiptTime(t *testing.T) {
	pool := sweepPool(t)
	f := newSweepFixture(t, pool)
	h := newWriterHandler(pool)
	f.setSwitch(`true`)
	ctx := t.Context()
	uri, obs := f.pinned("transitions")
	lt := obs.Lifetime
	inlineAt := listT1.Add(-time.Hour)
	f.craft(uri, lt, 7, lkey("t", 7), "inline", inlineAt, nil, nil)

	// First list: new rows, every time is the receipt time.
	k1 := f.token()
	res, err := h.ApplyKeyList(ctx, listApp(uri, obs, k1, listT1, entries("t", 3, 2, 1)))
	if err != nil || res.Outcome != KeyListApplied || res.Commit != CommitConfirmed || res.Inserted != 3 || res.Relisted != 0 || res.Delisted != 0 {
		t.Fatalf("first list: %+v, %v", res, err)
	}
	rows := f.listedRows(uri, lt)
	for _, v := range []int32{3, 2, 1} {
		r := rows[v]
		if r.source != "actor_document" || !r.first.Equal(listT1) || !r.last.Equal(listT1) || !sameTime(r.listedAt, listT1) || r.delisted != nil || string(r.key) != string(lkey("t", v)) {
			t.Fatalf("first list row %d: %+v", v, r)
		}
	}
	if s, ok := f.listState(uri, lt); !ok || s.token != k1 || !s.received.Equal(listT1) || s.peer != f.peer {
		t.Fatalf("list state after the first list: %+v %v", s, ok)
	}

	// Second list: 3 and 1 listed again, 4 new, 2 omitted (delisted); the
	// inline-only 7 is never touched.
	k2 := f.token()
	res, err = h.ApplyKeyList(ctx, listApp(uri, obs, k2, listT2, entries("t", 4, 3, 1)))
	if err != nil || res.Outcome != KeyListApplied || res.Inserted != 1 || res.Relisted != 2 || res.Delisted != 1 {
		t.Fatalf("second list: %+v, %v", res, err)
	}
	rows = f.listedRows(uri, lt)
	for _, v := range []int32{3, 1} {
		if r := rows[v]; !r.first.Equal(listT1) || !r.last.Equal(listT2) || !sameTime(r.listedAt, listT2) || r.delisted != nil || r.source != "actor_document" {
			t.Fatalf("re-listed %d: %+v", v, r)
		}
	}
	if r := rows[2]; !sameTime(r.listedAt, listT1) || !sameTime(r.delisted, listT2) || !r.last.Equal(listT1) {
		t.Fatalf("omitted 2: %+v", r)
	}
	if r := rows[7]; r.source != "inline" || r.listedAt != nil || r.delisted != nil || !r.last.Equal(inlineAt) {
		t.Fatalf("inline-only row touched: %+v", r)
	}

	// Third list: 2 listed again clears its delisting; 1 is omitted.
	k3 := f.token()
	if res, err = h.ApplyKeyList(ctx, listApp(uri, obs, k3, listT3, entries("t", 4, 3, 2))); err != nil || res.Outcome != KeyListApplied || res.Delisted != 1 {
		t.Fatalf("third list: %+v, %v", res, err)
	}
	rows = f.listedRows(uri, lt)
	if r := rows[2]; !sameTime(r.listedAt, listT3) || r.delisted != nil || !r.first.Equal(listT1) || !r.last.Equal(listT3) {
		t.Fatalf("re-listed 2: %+v", r)
	}
	if r := rows[1]; !sameTime(r.delisted, listT3) {
		t.Fatalf("omitted 1: %+v", r)
	}

	// Fourth list, a later token received earlier: the receipt time is
	// metadata and is written as given; last_observed_at never moves back;
	// a delisting is kept from its first omission.
	back := listT2.Add(-30 * time.Minute)
	k4 := f.token()
	if res, err = h.ApplyKeyList(ctx, listApp(uri, obs, k4, back, entries("t", 4))); err != nil || res.Outcome != KeyListApplied || res.Relisted != 1 || res.Delisted != 2 {
		t.Fatalf("backward list: %+v, %v", res, err)
	}
	rows = f.listedRows(uri, lt)
	if r := rows[4]; !sameTime(r.listedAt, back) || !r.last.Equal(listT3) || !r.first.Equal(listT2) {
		t.Fatalf("backward re-list of 4: %+v", r)
	}
	for _, v := range []int32{3, 2} {
		if r := rows[v]; !sameTime(r.delisted, back) {
			t.Fatalf("backward omission of %d: %+v", v, r)
		}
	}
	if r := rows[1]; !sameTime(r.delisted, listT3) {
		t.Fatalf("first omission of 1 moved: %+v", r)
	}
	if s, _ := f.listState(uri, lt); s.token != k4 || !s.received.Equal(back) {
		t.Fatalf("list state after the backward list: %+v", s)
	}
	if got := versionsOf(rows, nil); !eqVersions(got, []int32{7, 4, 3, 2, 1}) {
		t.Fatalf("versions %v", got)
	}
}

func TestKeyListWriter_ConflictRollsBackEverything(t *testing.T) {
	pool := sweepPool(t)
	f := newSweepFixture(t, pool)
	h := newWriterHandler(pool)
	f.setSwitch(`true`)
	ctx := t.Context()
	uri, obs := f.pinned("conflict")
	lt := obs.Lifetime
	k1 := f.token()
	if res, err := h.ApplyKeyList(ctx, listApp(uri, obs, k1, listT1, entries("c", 2, 1))); err != nil || res.Outcome != KeyListApplied {
		t.Fatalf("first list: %+v, %v", res, err)
	}
	before, _ := f.listState(uri, lt)
	stale := staleLifetime(lt, 1)
	f.observe(uri, stale, 9)
	f.list(uri, stale)

	// Version 2 listed again with other bytes, beside a new 3 and an
	// omission of 1: nothing at all may change.
	es := entries("c", 3, 2)
	es[1].PublicKey = lkey("other", 2)
	res, err := h.ApplyKeyList(ctx, listApp(uri, obs, f.token(), listT2, es))
	if err != nil || res.Outcome != KeyListConflict || res.Commit != CommitNotAttempted || res.Inserted != 0 || res.Cleaned != 0 {
		t.Fatalf("conflict: %+v, %v", res, err)
	}
	if res.ConflictVersion != 2 {
		t.Fatalf("conflict version %d, want 2 (the listed version held with other bytes)", res.ConflictVersion)
	}
	if s, _ := f.listState(uri, lt); !s.same(before) {
		t.Fatalf("list state advanced by a conflicting list: %+v -> %+v", before, s)
	}
	rows := f.listedRows(uri, lt)
	if got := versionsOf(rows, nil); !eqVersions(got, []int32{2, 1}) {
		t.Fatalf("versions after a conflict %v", got)
	}
	if string(rows[2].key) != string(lkey("c", 2)) || !rows[1].active() || !sameTime(rows[2].listedAt, listT1) {
		t.Fatalf("rows changed by a conflicting list: %+v", rows)
	}
	if !f.rows(uri)[[2]int64{stale, 9}] || !f.listLifetimes(uri)[stale] {
		t.Fatal("earlier-lifetime rows removed by a conflicting list")
	}
}

func TestKeyListWriter_StaleAndEqualTokensChangeNothing(t *testing.T) {
	pool := sweepPool(t)
	f := newSweepFixture(t, pool)
	h := newWriterHandler(pool)
	f.setSwitch(`true`)
	ctx := t.Context()
	uri, obs := f.pinned("stale")
	lt := obs.Lifetime
	low, k := f.token(), f.token()
	if res, err := h.ApplyKeyList(ctx, listApp(uri, obs, k, listT2, entries("st", 2, 1))); err != nil || res.Outcome != KeyListApplied {
		t.Fatalf("list: %+v, %v", res, err)
	}
	before, _ := f.listState(uri, lt)
	stale := staleLifetime(lt, 1)
	f.observe(uri, stale, 9)
	f.list(uri, stale)
	for name, tok := range map[string]int64{"equal": k, "earlier": low} {
		res, err := h.ApplyKeyList(ctx, listApp(uri, obs, tok, listT3, entries("st", 5)))
		if err != nil || res.Outcome != KeyListStale || res.Commit != CommitNotAttempted || res.Cleaned != 0 || res.CleanedLists != 0 {
			t.Fatalf("%s token: %+v, %v", name, res, err)
		}
	}
	if s, _ := f.listState(uri, lt); !s.same(before) {
		t.Fatalf("list state changed by a stale list: %+v -> %+v", before, s)
	}
	rows := f.listedRows(uri, lt)
	if got := versionsOf(rows, nil); !eqVersions(got, []int32{2, 1}) || !rows[1].active() || !rows[2].active() {
		t.Fatalf("rows changed by a stale list: %v", got)
	}
	if !f.rows(uri)[[2]int64{stale, 9}] || !f.listLifetimes(uri)[stale] {
		t.Fatal("earlier-lifetime rows removed by a stale list")
	}
	// A later token applies and only then cleans up.
	res, err := h.ApplyKeyList(ctx, listApp(uri, obs, f.token(), listT3, entries("st", 5)))
	if err != nil || res.Outcome != KeyListApplied || res.Cleaned != 1 || res.CleanedLists != 1 {
		t.Fatalf("later token: %+v, %v", res, err)
	}
	if f.rows(uri)[[2]int64{stale, 9}] || f.listLifetimes(uri)[stale] {
		t.Fatal("earlier-lifetime rows kept after an application")
	}
}

func TestKeyListWriter_OutOfOrderAndConcurrentApplication(t *testing.T) {
	pool := sweepPool(t)
	f := newSweepFixture(t, pool)
	h := newWriterHandler(pool)
	f.setSwitch(`true`)
	ctx := t.Context()

	// Out of order: the later-allocated token wins whatever order the
	// applications run in.
	uri, obs := f.pinned("order")
	k1, k2 := f.token(), f.token()
	if res, err := h.ApplyKeyList(ctx, listApp(uri, obs, k2, listT1, entries("o", 5, 4))); err != nil || res.Outcome != KeyListApplied {
		t.Fatalf("later token first: %+v, %v", res, err)
	}
	if res, err := h.ApplyKeyList(ctx, listApp(uri, obs, k1, listT2, entries("o", 9, 8))); err != nil || res.Outcome != KeyListStale {
		t.Fatalf("earlier token second: %+v, %v", res, err)
	}
	if got := versionsOf(f.listedRows(uri, obs.Lifetime), nil); !eqVersions(got, []int32{5, 4}) {
		t.Fatalf("versions %v", got)
	}

	// Concurrent: lists with tokens allocated in order, applied at once in
	// reverse. Whatever commits, the list with the largest token is the
	// listed one at the end, and every other version is delisted or absent.
	curi, cobs := f.pinned("concurrent")
	const n = 8
	toks := make([]int64, n)
	for i := range toks {
		toks[i] = f.token()
	}
	results := make([]KeyListResult, n)
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i := n - 1; i >= 0; i-- {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			results[i], errs[i] = h.ApplyKeyList(ctx, listApp(curi, cobs, toks[i], listT1.Add(time.Duration(i)*time.Minute), entries("cc", int32(100+i))))
		}(i)
	}
	wg.Wait()
	applied := 0
	for i := range results {
		if errs[i] != nil || (results[i].Outcome != KeyListApplied && results[i].Outcome != KeyListStale) {
			t.Fatalf("list %d: %+v, %v", i, results[i], errs[i])
		}
		if results[i].Outcome == KeyListApplied {
			applied++
		}
	}
	if s, _ := f.listState(curi, cobs.Lifetime); s.token != toks[n-1] || applied == 0 || results[n-1].Outcome != KeyListApplied {
		t.Fatalf("final token %d, want %d; applied %d", s.token, toks[n-1], applied)
	}
	rows := f.listedRows(curi, cobs.Lifetime)
	if got := versionsOf(rows, listedRow.active); !eqVersions(got, []int32{100 + n - 1}) {
		t.Fatalf("listed versions %v, want only %d", got, 100+n-1)
	}
	if len(rows) != applied {
		t.Fatalf("%d rows for %d applied lists", len(rows), applied)
	}
}

func TestKeyListWriter_CapProtectionAndPruneOrder(t *testing.T) {
	pool := sweepPool(t)
	f := newSweepFixture(t, pool)
	h := newWriterHandler(pool)
	f.setSwitch(`true`)
	ctx := t.Context()
	uri, obs := f.pinned("cap")
	lt := obs.Lifetime
	cur := lkey("cur", 100)
	if _, _, _, err := h.SetEncryptionKey(ctx, uri, cur, 100, nil); err != nil {
		t.Fatal(err)
	}
	// 64 rows: the current version 100 (inline), a listed 90, a delisted 80
	// and inline-only 1..61.
	f.craft(uri, lt, 100, cur, "inline", listT1, nil, nil)
	f.craft(uri, lt, 90, lkey("p", 90), "actor_document", listT1, tp(listT1), nil)
	f.craft(uri, lt, 80, lkey("p", 80), "actor_document", listT1, tp(listT1), tp(listT1))
	for v := int32(1); v <= 61; v++ {
		f.craft(uri, lt, v, lkey("p", v), "inline", listT1, nil, nil)
	}
	if n := len(f.listedRows(uri, lt)); n != keyHistoryCap {
		t.Fatalf("fixture rows %d", n)
	}

	// New 95 beside a held 90: the delisted 80 goes first.
	res, err := h.ApplyKeyList(ctx, listApp(uri, obs, f.token(), listT2, entries("p", 95, 90)))
	if err != nil || res.Outcome != KeyListApplied || res.Inserted != 1 || res.Relisted != 1 || res.Pruned != 1 {
		t.Fatalf("first capped list: %+v, %v", res, err)
	}
	rows := f.listedRows(uri, lt)
	if _, ok := rows[80]; ok || len(rows) != keyHistoryCap || !rows[95].active() || !rows[90].active() {
		t.Fatalf("after the first capped list: %v", versionsOf(rows, nil))
	}

	// New 96 beside 95: 90 is omitted, so delisted, and goes first.
	if res, err = h.ApplyKeyList(ctx, listApp(uri, obs, f.token(), listT3, entries("p", 96, 95))); err != nil || res.Pruned != 1 || res.Delisted != 1 {
		t.Fatalf("second capped list: %+v, %v", res, err)
	}
	rows = f.listedRows(uri, lt)
	if _, ok := rows[90]; ok || len(rows) != keyHistoryCap {
		t.Fatalf("after the second capped list: %v", versionsOf(rows, nil))
	}

	// 32 new versions: 95 and 96 are omitted and go first (delisted, lowest
	// first), then the lowest inline-only rows 1..30. The current version
	// 100 stays, though it is inline-only.
	var big []int32
	for v := int32(231); v >= 200; v-- {
		big = append(big, v)
	}
	if res, err = h.ApplyKeyList(ctx, listApp(uri, obs, f.token(), listT3.Add(time.Hour), entries("p", big...))); err != nil || res.Inserted != 32 || res.Pruned != 32 || res.Delisted != 2 {
		t.Fatalf("full list: %+v, %v", res, err)
	}
	rows = f.listedRows(uri, lt)
	var want []int32
	want = append(want, big...)
	want = append(want, 100)
	for v := int32(61); v >= 31; v-- {
		want = append(want, v)
	}
	sort.Slice(want, func(i, j int) bool { return want[i] > want[j] })
	if got := versionsOf(rows, nil); !eqVersions(got, want) {
		t.Fatalf("after the full list:\n got %v\nwant %v", got, want)
	}
	if v, k := f.mirror(uri); v != 100 || string(k) != string(cur) {
		t.Fatal("the current key changed")
	}
}

func TestKeyListWriter_CleanupOnSuccessKeepsCurrentKeyAndCache(t *testing.T) {
	pool := sweepPool(t)
	f := newSweepFixture(t, pool)
	h := newWriterHandler(pool)
	f.setSwitch(`true`)
	ctx := t.Context()
	uri, obs := f.pinned("cleanup")
	cur := lkey("cur", 1)
	if _, _, _, err := h.SetEncryptionKey(ctx, uri, cur, 1, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := h.GetEncryptionKey(ctx, uri); err != nil {
		t.Fatal(err)
	}
	stale := staleLifetime(obs.Lifetime, 1)
	f.observe(uri, stale, 3)
	f.list(uri, stale)
	res, err := h.ApplyKeyList(ctx, listApp(uri, obs, f.token(), listT1, entries("cl", 4, 1)))
	if err != nil || res.Outcome != KeyListApplied || res.Cleaned != 1 || res.CleanedLists != 1 || res.Inserted != 2 {
		t.Fatalf("application: %+v, %v", res, err)
	}
	if f.rows(uri)[[2]int64{stale, 3}] || f.listLifetimes(uri)[stale] {
		t.Fatal("earlier-lifetime rows kept")
	}
	if v, k := f.mirror(uri); v != 1 || string(k) != string(cur) {
		t.Fatalf("current key changed: %d", v)
	}
	if c, ok := h.encryptionKeys.Get(uri); !ok || c.Version != 1 {
		t.Fatal("cache invalidated by a list application")
	}
}

func TestKeyListWriter_FailuresLeaveNoPartialState(t *testing.T) {
	pool := sweepPool(t)
	f := newSweepFixture(t, pool)
	h := newWriterHandler(pool)
	f.setSwitch(`true`)
	ctx := t.Context()
	uri, obs := f.pinned("failures")
	lt := obs.Lifetime
	stale := staleLifetime(lt, 1)
	f.observe(uri, stale, 9)
	f.list(uri, stale)
	unchanged := func(when string) {
		t.Helper()
		noListState(f, uri, lt, when)
		if rows := f.listedRows(uri, lt); len(rows) != 0 {
			t.Fatalf("%s: rows %v", when, versionsOf(rows, nil))
		}
		if !f.rows(uri)[[2]int64{stale, 9}] || !f.listLifetimes(uri)[stale] {
			t.Fatalf("%s: earlier-lifetime rows removed", when)
		}
	}

	// A failed statement after earlier inserts: everything is rolled back.
	injectTrigger(t, pool, "r1073_list_fail", "BEFORE INSERT", "NEW.version = 77", `RAISE EXCEPTION '`+faultMarker+`';`, false)
	res, err := h.ApplyKeyList(ctx, listApp(uri, obs, f.token(), listT1, entries("f", 78, 77)))
	if err == nil || res.Outcome != KeyListFailed || res.ErrorClass != "P0001" || res.Commit != CommitNotAttempted || res.Inserted != 0 {
		t.Fatalf("failed statement: %+v, %v", res, err)
	}
	if strings.Contains(fmt.Sprintf("%+v", res), faultMarker) {
		t.Fatal("result carries error text")
	}
	unchanged("failed statement")

	// Cancellation mid-application: nothing is committed and the lock is
	// released.
	injectTrigger(t, pool, "r1073_list_sleep", "BEFORE INSERT", "NEW.version = 66", `PERFORM pg_sleep(2);`, false)
	cctx, cancel := context.WithTimeout(ctx, 300*time.Millisecond)
	res, err = h.ApplyKeyList(cctx, listApp(uri, obs, f.token(), listT1, entries("f", 67, 66)))
	cancel()
	if err == nil || res.Outcome != KeyListFailed || res.Commit != CommitNotAttempted {
		t.Fatalf("cancelled: %+v, %v", res, err)
	}
	waitReleased(t, pool, uri, 10*time.Second)
	unchanged("cancelled")

	// A commit the server rejects: a confirmed rollback.
	injectTrigger(t, pool, "r1073_list_commit", "AFTER INSERT", "NEW.version = 55", `RAISE EXCEPTION 'r1073 commit' USING ERRCODE = '23000';`, true)
	res, err = h.ApplyKeyList(ctx, listApp(uri, obs, f.token(), listT1, entries("f", 56, 55)))
	if err == nil || res.Outcome != KeyListApplied || res.Commit != CommitRolledBack || res.CommitErrorClass != "23000" {
		t.Fatalf("rejected commit: %+v, %v", res, err)
	}
	unchanged("rejected commit")

	// Any other commit error is not proof of a rollback: unknown.
	injectTrigger(t, pool, "r1073_list_commit_other", "AFTER INSERT", "NEW.version = 54", `RAISE EXCEPTION 'r1073 other';`, true)
	res, err = h.ApplyKeyList(ctx, listApp(uri, obs, f.token(), listT1, entries("f", 54)))
	if err == nil || res.Outcome != KeyListApplied || res.Commit != CommitUnknown || res.CommitErrorClass != "P0001" {
		t.Fatalf("other commit error: %+v, %v", res, err)
	}
	unchanged("other commit error")

	// A commit whose acknowledgement is lost is unknown although it took
	// effect: unknown never claims a rollback.
	ft := &listFaultTx{commitErr: io.ErrUnexpectedEOF}
	withListFaults(h, ft)
	k := f.token()
	res, err = h.ApplyKeyList(ctx, listApp(uri, obs, k, listT2, entries("f", 44)))
	h.wrapTx = nil
	if !errors.Is(err, io.ErrUnexpectedEOF) || res.Outcome != KeyListApplied || res.Commit != CommitUnknown || res.CommitErrorClass != "transport" || ft.commits != 1 {
		t.Fatalf("lost acknowledgement: %+v, %v", res, err)
	}
	if s, ok := f.listState(uri, lt); !ok || s.token != k {
		t.Fatal("the unacknowledged commit did not take effect")
	}
	if got := versionsOf(f.listedRows(uri, lt), nil); !eqVersions(got, []int32{44}) {
		t.Fatalf("versions after the unacknowledged commit %v", got)
	}
}
