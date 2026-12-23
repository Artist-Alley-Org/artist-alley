// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// #1577: what the origin sent (transfer.go). A signed GET of the original
// route that wrote the whole body is kept as one transfer event with the
// facts of its decision; HEAD, a refusal, an unavailable object, a short or
// failed copy, and a failure to keep the event never claim one, and none of
// them changes the response. The write outlives the request but not its
// bound, and the event outlives the peer, the share and the owner, not the
// asset.

package cas_test

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/audit"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/cas"
)

// recordingTransfers keeps every call and writes it through the production
// store unless fail is set.
type recordingTransfers struct {
	mu    sync.Mutex
	store cas.OriginTransferEvents
	calls []cas.OriginTransfer
	fail  error
}

func (r *recordingTransfers) RecordOriginTransfer(ctx context.Context, t cas.OriginTransfer) (uuid.UUID, error) {
	r.mu.Lock()
	r.calls = append(r.calls, t)
	fail := r.fail
	r.mu.Unlock()
	if fail != nil {
		return uuid.Nil, fail
	}
	return r.store.RecordOriginTransfer(ctx, t)
}

func (r *recordingTransfers) count() int { r.mu.Lock(); defer r.mu.Unlock(); return len(r.calls) }

// event is one stored transfer event.
type event struct {
	id                             uuid.UUID
	eventType, signer, class, hash string
	actor                          *string
	asset, peer, share             uuid.UUID
	owner, size, sent              int64
	started, completed             time.Time
}

func (fx *fixture) events(t *testing.T) []event {
	t.Helper()
	rows, err := fx.pool.Query(context.Background(), `SELECT id, event_type, signer_key_id, byte_class, object_hash, requester_actor_uri,
	        asset_id, peer_id, share_id, owner_user_ref, size_bytes, bytes_sent, started_at, completed_at
	   FROM federation_origin_transfer_events WHERE asset_id = $1 ORDER BY completed_at`, fx.asset)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []event
	for rows.Next() {
		var e event
		if err := rows.Scan(&e.id, &e.eventType, &e.signer, &e.class, &e.hash, &e.actor, &e.asset, &e.peer, &e.share,
			&e.owner, &e.size, &e.sent, &e.started, &e.completed); err != nil {
			t.Fatal(err)
		}
		out = append(out, e)
	}
	return out
}

// lastServed is the newest federation.cas.served audit row of the asset.
func (fx *fixture) lastServed(t *testing.T) map[string]any {
	t.Helper()
	var raw []byte
	if err := fx.pool.QueryRow(context.Background(), `SELECT metadata FROM audit_events WHERE event_type = 'federation.cas.served'
	   AND metadata->>'asset_id' = $1 ORDER BY occurred_at DESC LIMIT 1`, fx.asset.String()).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	m := map[string]any{}
	_ = json.Unmarshal(raw, &m)
	return m
}

func TestCASTransfer_CompletedGETIsRecorded(t *testing.T) {
	fx := newFixture(t)
	share := fx.share(fx.asset, fx.peer, true, nil, nil)
	m := fx.remount(t, fx.transfers, 0, nil)
	before := time.Now().Add(-time.Second)
	status, body, h := m.do(fx.asPeer(call{}))
	if status != 200 || !bytes.Equal(body, fx.body) || h.Get("Cache-Control") != "no-store" {
		t.Fatalf("GET %d, %d bytes, %v", status, len(body), h)
	}
	ev := fx.events(t)
	if len(ev) != 1 || fx.transfers.count() != 1 {
		t.Fatalf("%d events, %d calls; want 1", len(ev), fx.transfers.count())
	}
	e := ev[0]
	if e.eventType != "transfer" || e.asset != fx.asset || e.owner != fx.grantor || e.peer != fx.peer.id || e.share != share.ID ||
		e.signer != fx.peer.keyID() || e.actor != nil || e.class != cas.ClassOriginal || e.hash != fx.hash ||
		e.size != int64(len(fx.body)) || e.sent != int64(len(fx.body)) || e.started.Before(before) || e.completed.Before(e.started) {
		t.Fatalf("event %+v", e)
	}
	if m := fx.lastServed(t); m["transfer_event_id"] != e.id.String() || m["transfer_record_error"] != nil || m["copy_error"] != nil {
		t.Fatalf("served audit %v", m)
	}
	// The obligation to tell the peer was written with the event, pending
	// (migration 00136; deciding it is assetsend's).
	var state string
	if err := fx.pool.QueryRow(context.Background(), `SELECT state FROM federation_origin_provenance_work WHERE transfer_event_id = $1`, e.id).
		Scan(&state); err != nil || state != "pending" {
		t.Fatalf("the obligation: %q (%v)", state, err)
	}
	// Immutable.
	if _, err := fx.pool.Exec(context.Background(), `UPDATE federation_origin_transfer_events SET bytes_sent = bytes_sent WHERE id = $1`, e.id); err == nil ||
		!strings.Contains(err.Error(), "immutable") {
		t.Fatalf("an UPDATE: %v", err)
	}
}

func TestCASTransfer_ActorSignedGETNamesTheActor(t *testing.T) {
	fx := newFixture(t)
	share := fx.share(fx.asset, fx.peer, true, &fx.aliceURI, nil)
	m := fx.remount(t, fx.transfers, 0, nil)
	if s, b, _ := m.do(call{keyID: fx.aliceURI + "#main-key", priv: fx.alicePriv}); s != 200 || !bytes.Equal(b, fx.body) {
		t.Fatalf("alice: %d", s)
	}
	ev := fx.events(t)
	if len(ev) != 1 || ev[0].actor == nil || *ev[0].actor != fx.aliceURI || ev[0].signer != fx.aliceURI+"#main-key" || ev[0].share != share.ID {
		t.Fatalf("events %+v", ev)
	}
}

func TestCASTransfer_NothingButACompletedGET(t *testing.T) {
	fx := newFixture(t)
	fx.share(fx.asset, fx.peer, true, nil, nil)
	m := fx.remount(t, fx.transfers, 0, nil)
	none := func(name string) {
		t.Helper()
		if n := len(fx.events(t)); n != 0 || fx.transfers.count() != 0 {
			t.Fatalf("%s: %d events, %d calls", name, n, fx.transfers.count())
		}
	}
	// HEAD: headers only.
	if s, b, h := m.do(fx.asPeer(call{method: http.MethodHead})); s != 200 || len(b) != 0 || h.Get("Content-Length") == "" {
		t.Fatalf("HEAD %d", s)
	}
	none("HEAD")
	// Refused: another peer with no share, a wrong hash, another class.
	if s, _, _ := m.do(call{keyID: fx.other.keyID(), priv: fx.other.priv}); s != 403 {
		t.Fatalf("another peer: %d", s)
	}
	if s, _, _ := m.do(fx.asPeer(call{hash: strings.Repeat("ab", 32)})); s != 403 {
		t.Fatalf("wrong hash: %d", s)
	}
	if s, _, _ := m.do(fx.asPeer(call{class: cas.ClassAccess})); s != 403 {
		t.Fatalf("access class on the original route: %d", s)
	}
	none("refusals")
	// Unavailable object: 503, nothing sent.
	fx.bytes.set(func(b *hookBytes) { b.failStat = true })
	if s, _, _ := m.do(fx.asPeer(call{})); s != http.StatusServiceUnavailable {
		t.Fatalf("unavailable: %d", s)
	}
	none("unavailable")
	// A short copy after the 200: the peer sees a truncated body.
	half := len(fx.body) / 2
	fx.bytes.set(func(b *hookBytes) {
		b.failStat = false
		b.open = func() io.ReadCloser { return io.NopCloser(bytes.NewReader(fx.body[:half])) }
	})
	if s, b, _ := m.do(fx.asPeer(call{})); s != 200 || len(b) != half {
		t.Fatalf("short copy: %d, %d bytes", s, len(b))
	}
	if m := fx.lastServed(t); m["copy_error"] == nil || m["transfer_event_id"] != nil {
		t.Fatalf("short copy audit %v", m)
	}
	none("short copy")
	// A stream that fails after the 200.
	fx.bytes.set(func(b *hookBytes) { b.open = func() io.ReadCloser { return failingReader{} } })
	if s, _, _ := m.do(fx.asPeer(call{})); s != 200 {
		t.Fatalf("failed stream: %d", s)
	}
	if m := fx.lastServed(t); m["copy_error"] == nil || m["transfer_event_id"] != nil {
		t.Fatalf("failed stream audit %v", m)
	}
	none("failed stream")
}

// A failure to keep the event after the body was written changes nothing
// the peer sees, claims no event, and is kept in the served audit row.
func TestCASTransfer_RecordFailureAfterTheBody(t *testing.T) {
	fx := newFixture(t)
	fx.share(fx.asset, fx.peer, true, nil, nil)
	fx.transfers.mu.Lock()
	fx.transfers.fail = errors.New("database unavailable")
	fx.transfers.mu.Unlock()
	m := fx.remount(t, fx.transfers, 0, nil)
	status, body, _ := m.do(fx.asPeer(call{}))
	if status != 200 || !bytes.Equal(body, fx.body) {
		t.Fatalf("GET %d, %d bytes", status, len(body))
	}
	if fx.transfers.count() != 1 || len(fx.events(t)) != 0 {
		t.Fatalf("%d calls, %d events", fx.transfers.count(), len(fx.events(t)))
	}
	if m := fx.lastServed(t); m["transfer_record_error"] != "database unavailable" || m["transfer_event_id"] != nil || m["copy_error"] != nil {
		t.Fatalf("served audit %v", m)
	}
}

// The table keeps only a complete copy of an original.
func TestCASTransfer_TheTableKeepsOnlyACompleteOriginalCopy(t *testing.T) {
	fx := newFixture(t)
	share := fx.share(fx.asset, fx.peer, true, nil, nil)
	store := cas.OriginTransferEvents{DB: fx.pool}
	now := time.Now()
	ok := cas.OriginTransfer{AssetID: fx.asset, OwnerUserRef: fx.grantor, PeerID: fx.peer.id, ShareID: share.ID,
		SignerKeyID: fx.peer.keyID(), ByteClass: cas.ClassOriginal, SHA256: fx.hash, Size: 10, BytesSent: 10, StartedAt: now, CompletedAt: now}
	for name, mutate := range map[string]func(*cas.OriginTransfer){
		"short":        func(t *cas.OriginTransfer) { t.BytesSent = 9 },
		"access class": func(t *cas.OriginTransfer) { t.ByteClass = cas.ClassAccess },
		"bad hash":     func(t *cas.OriginTransfer) { t.SHA256 = "XYZ" },
		"no signer":    func(t *cas.OriginTransfer) { t.SignerKeyID = "" },
		"before start": func(t *cas.OriginTransfer) { t.CompletedAt = now.Add(-time.Second) },
	} {
		bad := ok
		mutate(&bad)
		if _, err := store.RecordOriginTransfer(context.Background(), bad); err == nil {
			t.Errorf("%s: kept", name)
		}
	}
	if len(fx.events(t)) != 0 {
		t.Fatal("an invalid event was kept")
	}
	var orphans int
	if err := fx.pool.QueryRow(context.Background(), `SELECT count(*) FROM federation_origin_provenance_work w
		JOIN federation_origin_transfer_events e ON e.id = w.transfer_event_id WHERE e.asset_id = $1`, fx.asset).Scan(&orphans); err != nil || orphans != 0 {
		t.Fatalf("obligations without an event: %d (%v)", orphans, err)
	}
	if _, err := store.RecordOriginTransfer(context.Background(), ok); err != nil {
		t.Fatalf("a complete copy: %v", err)
	}
}

// ctxRecorder keeps the context each RecordOriginTransfer call received, as
// it was at the call, and the request's own context state then (parent).
// block stands for a stalled pool: it waits for the context to end.
type ctxRecorder struct {
	inner  cas.TransferRecorder
	block  bool
	parent func() error

	mu          sync.Mutex
	calls       int
	ctx         context.Context
	errAtCall   error
	parentErr   error
	deadline    time.Time
	hasDeadline bool
}

func (r *ctxRecorder) RecordOriginTransfer(ctx context.Context, t cas.OriginTransfer) (uuid.UUID, error) {
	dl, ok := ctx.Deadline()
	r.mu.Lock()
	r.calls++
	r.ctx, r.errAtCall, r.deadline, r.hasDeadline = ctx, ctx.Err(), dl, ok
	if r.parent != nil {
		r.parentErr = r.parent()
	}
	r.mu.Unlock()
	if r.block {
		<-ctx.Done()
		return uuid.Nil, ctx.Err()
	}
	return r.inner.RecordOriginTransfer(ctx, t)
}

func (r *ctxRecorder) seen() ctxRecorder {
	r.mu.Lock()
	defer r.mu.Unlock()
	return ctxRecorder{calls: r.calls, ctx: r.ctx, errAtCall: r.errAtCall, parentErr: r.parentErr, deadline: r.deadline, hasDeadline: r.hasDeadline}
}

// mount is the fixture served by remount. Its do returns only once the
// handler has returned: the peer can hold the whole body before the
// handler records and audits it (net/http sends a body copied through
// ReadFrom straight to the connection), so a test reads the table and the
// audit only after the handler is done.
type mount struct {
	t    *testing.T
	fx   *fixture
	done chan time.Duration
}

func (m *mount) do(c call) (int, []byte, http.Header) {
	m.t.Helper()
	status, body, h := m.fx.do(c)
	m.wait()
	return status, body, h
}

// wait returns how long the next request's handler ran.
func (m *mount) wait() time.Duration {
	m.t.Helper()
	select {
	case d := <-m.done:
		return d
	case <-time.After(30 * time.Second):
		m.t.Fatal("the handler did not return")
		return 0
	}
}

// remount serves the fixture's routes from a handler with the recorder and
// timeout given (0: the production default), each request wrapped in wrap
// and timed to the handler's return.
func (fx *fixture) remount(t *testing.T, transfers cas.TransferRecorder, timeout time.Duration, wrap func(http.Handler) http.Handler) *mount {
	t.Helper()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	h := cas.NewHandler(cas.Deps{
		Lookup:          dbPeerLookup{pool: fx.pool},
		ActorKeys:       actorKeys{fx.aliceURI: fx.alicePriv.Public().(ed25519.PublicKey)},
		Policy:          fx.reg,
		Bytes:           fx.bytes,
		Limiter:         fx.limiter,
		Audit:           audit.NewRecorder(fx.pool, logger),
		Transfers:       transfers,
		TransferTimeout: timeout,
	})
	m := &mount{t: t, fx: fx, done: make(chan time.Duration, 16)}
	r := chi.NewRouter()
	r.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			start := time.Now()
			next.ServeHTTP(w, r)
			m.done <- time.Since(start)
		})
	})
	if wrap != nil {
		r.Use(wrap)
	}
	h.Mount(r)
	srv := httptest.NewServer(r)
	t.Cleanup(srv.Close)
	fx.srv = srv
	return m
}

// The recorder gets a context detached from the request, bounded by
// TransferRecordTimeout from the call, and canceled as soon as the attempt
// returns.
func TestCASTransfer_RecordIsBoundedAndReleased(t *testing.T) {
	fx := newFixture(t)
	fx.share(fx.asset, fx.peer, true, nil, nil)
	rec := &ctxRecorder{inner: cas.OriginTransferEvents{DB: fx.pool}}
	m := fx.remount(t, rec, 0, nil)
	before := time.Now()
	status, body, _ := m.do(fx.asPeer(call{}))
	after := time.Now()
	if status != 200 || !bytes.Equal(body, fx.body) {
		t.Fatalf("GET %d, %d bytes", status, len(body))
	}
	ev := fx.events(t)
	served := fx.lastServed(t) // written after the attempt returned
	if len(ev) != 1 || served["transfer_event_id"] != ev[0].id.String() || served["transfer_record_error"] != nil {
		t.Fatalf("%d events, audit %v", len(ev), served)
	}
	got := rec.seen()
	if got.calls != 1 || got.errAtCall != nil || !got.hasDeadline ||
		got.deadline.Before(before.Add(cas.TransferRecordTimeout)) || got.deadline.After(after.Add(cas.TransferRecordTimeout)) {
		t.Fatalf("recorder context: calls %d err %v deadline %v (%v), want %v after the call", got.calls, got.errAtCall, got.deadline, got.hasDeadline, cas.TransferRecordTimeout)
	}
	if err := got.ctx.Err(); !errors.Is(err, context.Canceled) {
		t.Fatalf("the recorder context after the attempt: %v, want canceled (released, not left to its deadline)", err)
	}
}

// writeOnly hides the ResponseWriter's ReadFrom and Flush, as a wrapping
// middleware does: the copy then goes through the server's buffers, and
// the body's final bytes reach the peer only when the handler returns.
type writeOnly struct{ http.ResponseWriter }

// A recorder that never finishes (a stalled pool) is cut off at the bound:
// the handler returns, so a peer whose final bytes were still buffered gets
// them; the peer gets the whole body, nothing is claimed, and the timeout
// is kept in the served audit like any other record failure.
func TestCASTransfer_RecordDeadline(t *testing.T) {
	fx := newFixture(t)
	fx.share(fx.asset, fx.peer, true, nil, nil)
	const bound = 100 * time.Millisecond
	rec := &ctxRecorder{block: true}
	m := fx.remount(t, rec, bound, func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { next.ServeHTTP(writeOnly{w}, r) })
	})
	start := time.Now()
	status, body, _ := fx.do(fx.asPeer(call{}))
	peer := time.Since(start)
	handler := m.wait()
	if status != 200 || !bytes.Equal(body, fx.body) {
		t.Fatalf("GET %d, %d bytes", status, len(body))
	}
	if handler < bound || handler >= cas.TransferRecordTimeout || peer < bound || peer >= cas.TransferRecordTimeout {
		t.Fatalf("the handler ran %v and the peer waited %v for the whole body; want both at least the %v bound and under the production %v",
			handler, peer, bound, cas.TransferRecordTimeout)
	}
	got := rec.seen()
	if got.calls != 1 || got.errAtCall != nil || !errors.Is(got.ctx.Err(), context.DeadlineExceeded) {
		t.Fatalf("recorder: calls %d err at call %v, after %v", got.calls, got.errAtCall, got.ctx.Err())
	}
	if n := len(fx.events(t)); n != 0 {
		t.Fatalf("%d events", n)
	}
	if m := fx.lastServed(t); m["transfer_record_error"] != context.DeadlineExceeded.Error() || m["transfer_event_id"] != nil || m["copy_error"] != nil {
		t.Fatalf("served audit %v", m)
	}
}

// cancelAtEnd cancels the request as the last byte is read, so the copy
// completes on a request that has already ended.
type cancelAtEnd struct {
	r      *bytes.Reader
	cancel func()
}

func (c cancelAtEnd) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	if c.r.Len() == 0 {
		c.cancel()
	}
	return n, err
}

func (cancelAtEnd) Close() error { return nil }

// The writer accepted the whole body, then the request ended: the event is
// still recorded, under a context of its own.
func TestCASTransfer_CanceledRequestAfterTheBodyIsRecorded(t *testing.T) {
	fx := newFixture(t)
	share := fx.share(fx.asset, fx.peer, true, nil, nil)
	var (
		mu     sync.Mutex
		cancel context.CancelFunc
		reqCtx context.Context
	)
	wrap := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ctx, c := context.WithCancel(r.Context())
			defer c()
			mu.Lock()
			cancel, reqCtx = c, ctx
			mu.Unlock()
			next.ServeHTTP(w, r.WithContext(ctx))
		})
	}
	fx.bytes.set(func(b *hookBytes) {
		b.open = func() io.ReadCloser {
			mu.Lock()
			defer mu.Unlock()
			return cancelAtEnd{r: bytes.NewReader(fx.body), cancel: cancel}
		}
	})
	rec := &ctxRecorder{inner: cas.OriginTransferEvents{DB: fx.pool}, parent: func() error {
		mu.Lock()
		defer mu.Unlock()
		return reqCtx.Err()
	}}
	m := fx.remount(t, rec, 0, wrap)
	status, body, _ := m.do(fx.asPeer(call{}))
	if status != 200 || !bytes.Equal(body, fx.body) {
		t.Fatalf("GET %d, %d bytes", status, len(body))
	}
	got := rec.seen()
	if got.calls != 1 || !errors.Is(got.parentErr, context.Canceled) || got.errAtCall != nil {
		t.Fatalf("recorder: calls %d, request %v, own context %v at the call", got.calls, got.parentErr, got.errAtCall)
	}
	ev := fx.events(t)
	if len(ev) != 1 || ev[0].share != share.ID || ev[0].sent != int64(len(fx.body)) {
		t.Fatalf("events %+v", ev)
	}
	if m := fx.lastServed(t); m["transfer_event_id"] != ev[0].id.String() || m["transfer_record_error"] != nil {
		t.Fatalf("served audit %v", m)
	}
}

// The owner, peer and share are snapshots of the decision: removing the
// share and the peer, and moving the asset to another owner and removing
// the first, keep the asset's history; recording a copy whose share or
// peer is already gone is not refused. The asset's own deletion is
// unchanged and takes its history with it.
func TestCASTransfer_HistoryOutlivesThePeerShareAndOwner(t *testing.T) {
	fx := newFixture(t)
	ctx := context.Background()
	share := fx.share(fx.asset, fx.peer, true, nil, nil)
	m := fx.remount(t, fx.transfers, 0, nil)
	if s, _, _ := m.do(fx.asPeer(call{})); s != 200 {
		t.Fatalf("GET %d", s)
	}
	ev := fx.events(t)
	if len(ev) != 1 {
		t.Fatalf("%d events", len(ev))
	}
	want := ev[0]
	kept := func(step string) {
		t.Helper()
		got := fx.events(t)
		if len(got) != 1 || !sameEvent(got[0], want) {
			t.Fatalf("after %s: %+v, want %+v", step, got, want)
		}
	}
	exec := func(sql string, args ...any) {
		t.Helper()
		if tag, err := fx.pool.Exec(ctx, sql, args...); err != nil || tag.RowsAffected() != 1 {
			t.Fatalf("%s: %v (%d rows)", sql, err, tag.RowsAffected())
		}
	}
	exec(`DELETE FROM federation_shares WHERE id = $1`, share.ID)
	kept("removing the share")
	exec(`DELETE FROM federation_peers WHERE id = $1`, fx.peer.id)
	kept("removing the peer")
	var next int64
	if err := fx.pool.QueryRow(ctx, `INSERT INTO "user" (username, fullname, approved) VALUES ($1, 'CAS 2', 1) RETURNING ref`,
		"cas-"+uuid.NewString()[:8]).Scan(&next); err != nil {
		t.Fatal(err)
	}
	exec(`UPDATE assets SET owner_user_ref = $1 WHERE id = $2`, next, fx.asset)
	kept("changing the owner")
	exec(`DELETE FROM "user" WHERE ref = $1`, fx.grantor)
	kept("removing the recorded owner")

	// A copy allowed before its share and peer went is still recorded.
	now := time.Now()
	late, err := cas.OriginTransferEvents{DB: fx.pool}.RecordOriginTransfer(ctx, cas.OriginTransfer{AssetID: fx.asset, OwnerUserRef: fx.grantor,
		PeerID: fx.peer.id, ShareID: share.ID, SignerKeyID: fx.peer.keyID(), ByteClass: cas.ClassOriginal, SHA256: fx.hash,
		Size: int64(len(fx.body)), BytesSent: int64(len(fx.body)), StartedAt: now, CompletedAt: now})
	if err != nil || late == uuid.Nil {
		t.Fatalf("recording a copy after its share and peer were removed: %v", err)
	}

	// The asset's own deletion is unchanged: it goes, with its history.
	exec(`DELETE FROM assets WHERE id = $1`, fx.asset)
	if n := len(fx.events(t)); n != 0 {
		t.Fatalf("%d events kept after the asset was deleted", n)
	}
}

func sameEvent(a, b event) bool {
	return a.id == b.id && a.eventType == b.eventType && a.signer == b.signer && a.class == b.class && a.hash == b.hash &&
		(a.actor == nil) == (b.actor == nil) && (a.actor == nil || *a.actor == *b.actor) &&
		a.asset == b.asset && a.peer == b.peer && a.share == b.share && a.owner == b.owner && a.size == b.size && a.sent == b.sent &&
		a.started.Equal(b.started) && a.completed.Equal(b.completed)
}
