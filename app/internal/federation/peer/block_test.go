// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// #73: the persistent administrator block of an existing peer, on the
// registry and the handshake engine, against the test database.
//
//   - A block pauses the peer in the same write; a blocked peer cannot be
//     resumed, removed, or blocked and resumed in one request; unblocking
//     leaves it paused. Each real change calls the control audit hook once
//     with the state before and after; a repeat calls nothing.
//   - The database refuses a blocked, enabled row whatever writes it.
//   - While blocked, an inbound offer or confirm from the peer's own
//     normalized identity is refused before anything is sent or changed,
//     and Pair by URL, accept and renegotiate send nothing. Another
//     instance on a neighbouring name is not affected: a block is of one
//     peer, never of a domain.
//
// Skips without AA_DB_PASSWORD per project convention.

package peer_test

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/peer"
)

// controlLog records every ControlChange the registry reports.
type controlLog struct {
	mu      sync.Mutex
	changes []peer.ControlChange
}

func (l *controlLog) take() []peer.ControlChange {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := l.changes
	l.changes = nil
	return out
}

func installControlLog(fx *hsFixture) *controlLog {
	l := &controlLog{}
	fx.registry.SetControlChangeAudit(func(_ context.Context, _ pgx.Tx, c peer.ControlChange) {
		l.mu.Lock()
		l.changes = append(l.changes, c)
		l.mu.Unlock()
	})
	return l
}

func boolPtr(v bool) *bool    { return &v }
func strPtr(v string) *string { return &v }

func wantState(e, b bool) peer.ControlState { return peer.ControlState{Enabled: e, Blocked: b} }

func wantOneChange(t *testing.T, got []peer.ControlChange, actor int64, p *peer.Peer, prev, cur peer.ControlState, note string) {
	t.Helper()
	if len(got) != 1 {
		t.Fatalf("control changes = %d %+v, want 1", len(got), got)
	}
	c := got[0]
	gotNote := ""
	if c.Note != nil {
		gotNote = *c.Note
	}
	if c.ActorUserRef != actor || c.PeerID != p.ID || c.InstanceURL != p.InstanceURL ||
		c.Previous != prev || c.Current != cur || gotNote != note {
		t.Errorf("change %+v (note %q), want actor %d peer %s %s %+v -> %+v note %q",
			c, gotNote, actor, p.ID, p.InstanceURL, prev, cur, note)
	}
}

func TestBlock_ControlLifecycle(t *testing.T) {
	doer := &fakeDoer{respond: func(string) *http.Response { return answer(200, "application/json", ack("accepted_pending")) }}
	fx, eng := contractEngine(t, doer)
	ctx := context.Background()
	url := peerURL(t, fx)
	p := connectedPeer(t, fx, eng, url, newKey(t), peer.KnownCapabilities)
	log := installControlLog(fx)
	admin := fixtureAdmin(t, ctx, fx.pool)

	// Block, with a reason: blocked and paused in one write, one change.
	got, err := fx.registry.Update(ctx, p.ID, peer.UpdateInput{Blocked: boolPtr(true), Notes: strPtr("blocked: abuse report"), ActorUserRef: admin})
	if err != nil {
		t.Fatalf("block: %v", err)
	}
	if !got.Blocked || got.Enabled || got.Notes != "blocked: abuse report" {
		t.Fatalf("after block: blocked=%v enabled=%v notes=%q", got.Blocked, got.Enabled, got.Notes)
	}
	c := log.take()
	wantOneChange(t, c, admin, p, wantState(true, false), wantState(false, true), "blocked: abuse report")
	if !c[0].BlockChanged() || c[0].RetiredOutbox != 0 {
		t.Errorf("block change %+v: want BlockChanged and 0 retired rows", c[0])
	}

	// A repeat changes nothing and records nothing; so does a pause.
	if got, err = fx.registry.Update(ctx, p.ID, peer.UpdateInput{Blocked: boolPtr(true), ActorUserRef: admin}); err != nil || !got.Blocked || got.Enabled {
		t.Fatalf("repeat block: %v %+v", err, got)
	}
	if _, err = fx.registry.Update(ctx, p.ID, peer.UpdateInput{Enabled: boolPtr(false), ActorUserRef: admin}); err != nil {
		t.Fatalf("pause while blocked: %v", err)
	}
	if c := log.take(); len(c) != 0 {
		t.Errorf("a repeat block and a pause of a blocked peer recorded %+v", c)
	}

	// Resuming a blocked peer is refused against its committed state.
	if _, err = fx.registry.Update(ctx, p.ID, peer.UpdateInput{Enabled: boolPtr(true), ActorUserRef: admin}); !errors.Is(err, peer.ErrPeerBlocked) {
		t.Fatalf("resume while blocked: err = %v, want ErrPeerBlocked", err)
	}
	// Blocking and resuming in one request is refused before any write.
	if _, err = fx.registry.Update(ctx, p.ID, peer.UpdateInput{Blocked: boolPtr(true), Enabled: boolPtr(true), ActorUserRef: admin}); !errors.Is(err, peer.ErrPeerBlockConflict) {
		t.Fatalf("block and resume: err = %v, want ErrPeerBlockConflict", err)
	}
	// So is removing it: the block and the row stay.
	if err = fx.registry.Delete(ctx, p.ID); !errors.Is(err, peer.ErrPeerBlocked) {
		t.Fatalf("delete while blocked: err = %v, want ErrPeerBlocked", err)
	}
	if cur := mustPeer(t, fx, url); !cur.Blocked || cur.Enabled || cur.ID != p.ID || cur.InstancePublicKey != p.InstancePublicKey {
		t.Fatalf("refused requests changed the row: %+v", cur)
	}
	if c := log.take(); len(c) != 0 {
		t.Errorf("refused requests recorded %+v", c)
	}

	// The database itself refuses a blocked, enabled row.
	_, err = fx.pool.Exec(ctx, `UPDATE federation_peers SET enabled = TRUE WHERE id = $1`, p.ID)
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "23514" || pgErr.ConstraintName != "federation_peers_blocked_disabled_check" {
		t.Fatalf("direct resume of a blocked row: %v, want the blocked_disabled check violation", err)
	}

	// Unblock: the block clears, the peer stays paused.
	if got, err = fx.registry.Update(ctx, p.ID, peer.UpdateInput{Blocked: boolPtr(false), ActorUserRef: admin}); err != nil || got.Blocked || got.Enabled {
		t.Fatalf("unblock: %v blocked=%v enabled=%v", err, got.Blocked, got.Enabled)
	}
	c = log.take()
	wantOneChange(t, c, admin, p, wantState(false, true), wantState(false, false), "")
	if !c[0].BlockChanged() {
		t.Errorf("unblock change %+v is not a block change", c[0])
	}
	if _, err = fx.registry.Update(ctx, p.ID, peer.UpdateInput{Blocked: boolPtr(false), ActorUserRef: admin}); err != nil {
		t.Fatalf("repeat unblock: %v", err)
	}
	if c := log.take(); len(c) != 0 {
		t.Errorf("a repeat unblock recorded %+v", c)
	}

	// The explicit resume is an ordinary pause control change.
	if got, err = fx.registry.Update(ctx, p.ID, peer.UpdateInput{Enabled: boolPtr(true), ActorUserRef: admin}); err != nil || !got.Enabled {
		t.Fatalf("resume after unblock: %v %+v", err, got)
	}
	c = log.take()
	wantOneChange(t, c, admin, p, wantState(false, false), wantState(true, false), "")
	if c[0].BlockChanged() {
		t.Errorf("resume change %+v is a block change", c[0])
	}

	// Blocking a paused peer is one block change, the pause kept.
	if _, err = fx.registry.Update(ctx, p.ID, peer.UpdateInput{Enabled: boolPtr(false), ActorUserRef: admin}); err != nil {
		t.Fatal(err)
	}
	log.take()
	if _, err = fx.registry.Update(ctx, p.ID, peer.UpdateInput{Blocked: boolPtr(true), ActorUserRef: admin}); err != nil {
		t.Fatal(err)
	}
	wantOneChange(t, log.take(), admin, p, wantState(false, false), wantState(false, true), "")

	// Once unblocked, the peer can be removed again.
	if _, err = fx.registry.Update(ctx, p.ID, peer.UpdateInput{Blocked: boolPtr(false), ActorUserRef: admin}); err != nil {
		t.Fatal(err)
	}
	if err = fx.registry.Delete(ctx, p.ID); err != nil {
		t.Fatalf("delete after unblock: %v", err)
	}
	if _, err = fx.registry.ByID(ctx, p.ID); !errors.Is(err, peer.ErrPeerNotFound) {
		t.Fatalf("after delete: %v, want ErrPeerNotFound", err)
	}
}

func TestBlock_HandshakeRefusedForTheBlockedIdentityOnly(t *testing.T) {
	doer := &fakeDoer{respond: func(string) *http.Response { return answer(200, "application/json", ack("accepted_pending")) }}
	fx, eng := contractEngine(t, doer)
	ctx := context.Background()
	key := newKey(t)
	url := peerURL(t, fx)
	p := connectedPeer(t, fx, eng, url, key, peer.KnownCapabilities)
	if _, err := fx.registry.Update(ctx, p.ID, peer.UpdateInput{Blocked: boolPtr(true)}); err != nil {
		t.Fatal(err)
	}
	blocked := mustPeer(t, fx, url)
	sent := len(doer.paths)

	// Inbound offer and confirm, from the URL as recorded and in another
	// spelling of the same normalized identity: refused, with the fixed
	// text only, and nothing sent or changed.
	for _, from := range []string{url, url + "/"} {
		for _, typ := range []string{peer.HandshakeTypeOffer, peer.HandshakeTypeConfirm} {
			_, err := eng.HandleInbound(ctx, signedFrom(t, key, typ, from, fx.baseURL, peer.KnownCapabilities))
			if !errors.Is(err, peer.ErrHandshakeRefused) {
				t.Fatalf("%s from %q: err = %v, want ErrHandshakeRefused", typ, from, err)
			}
			if err.Error() != peer.ErrHandshakeRefused.Error() || strings.Contains(err.Error(), "example") {
				t.Errorf("%s refusal text %q names more than the fixed reason", typ, err)
			}
		}
	}
	// A different key from the same identity is refused the same way,
	// before the key comparison.
	if _, err := eng.HandleInbound(ctx, signedFrom(t, newKey(t), peer.HandshakeTypeOffer, url, fx.baseURL, peer.KnownCapabilities)); !errors.Is(err, peer.ErrHandshakeRefused) {
		t.Fatalf("offer with another key: err = %v, want ErrHandshakeRefused", err)
	}
	if len(doer.paths) != sent {
		t.Errorf("refused inbound handshakes sent %d POSTs", len(doer.paths)-sent)
	}
	assertUnchanged(t, fx, url, blocked)

	// Pair by URL, renegotiate: refused, nothing sent.
	if _, err := eng.InitiateOffer(ctx, url, "", fixtureAdmin(t, ctx, fx.pool)); !errors.Is(err, peer.ErrPeerBlocked) {
		t.Fatalf("Pair by URL of a blocked peer: err = %v, want ErrPeerBlocked", err)
	}
	if _, err := eng.Renegotiate(ctx, p.ID); !errors.Is(err, peer.ErrRenegotiateState) || !strings.Contains(err.Error(), "blocked") {
		t.Fatalf("renegotiate a blocked peer: err = %v, want ErrRenegotiateState naming the block", err)
	}
	if len(doer.paths) != sent {
		t.Errorf("refused admin actions sent %d POSTs", len(doer.paths)-sent)
	}
	assertUnchanged(t, fx, url, blocked)

	// Accept of a blocked pending request: refused, nothing sent, still
	// pending.
	pendingURL := peerURL(t, fx)
	res, err := eng.HandleInbound(ctx, signedFrom(t, newKey(t), peer.HandshakeTypeOffer, pendingURL, fx.baseURL, peer.KnownCapabilities))
	if err != nil || res.Status != "accepted_pending" {
		t.Fatalf("pending fixture: %v %+v", err, res)
	}
	if _, err := fx.registry.Update(ctx, res.Peer.ID, peer.UpdateInput{Blocked: boolPtr(true)}); err != nil {
		t.Fatal(err)
	}
	pending := mustPeer(t, fx, pendingURL)
	if err := eng.AcceptInbound(ctx, *pending); !errors.Is(err, peer.ErrPeerBlocked) {
		t.Fatalf("accept a blocked request: err = %v, want ErrPeerBlocked", err)
	}
	if len(doer.paths) != sent {
		t.Errorf("a refused accept sent %d POSTs", len(doer.paths)-sent)
	}
	if cur := mustPeer(t, fx, pendingURL); cur.Status != federation.PeerStatusPendingInbound || !cur.Blocked {
		t.Fatalf("refused accept changed the request: %s blocked=%v", cur.Status, cur.Blocked)
	}

	// Not a domain ban: an instance on a neighbouring name pairs as usual.
	neighbour := "https://sub." + strings.TrimPrefix(url, "https://")
	t.Cleanup(func() {
		_, _ = fx.pool.Exec(context.Background(), `DELETE FROM federation_peers WHERE instance_url = $1`, neighbour)
	})
	res, err = eng.HandleInbound(ctx, signedFrom(t, newKey(t), peer.HandshakeTypeOffer, neighbour, fx.baseURL, peer.KnownCapabilities))
	if err != nil || res.Status != "accepted_pending" || res.Peer.Blocked {
		t.Fatalf("offer from %s: %v %+v, want an ordinary pending request", neighbour, err, res)
	}

	// After unblocking, the same identity is answered again.
	if _, err := fx.registry.Update(ctx, p.ID, peer.UpdateInput{Blocked: boolPtr(false)}); err != nil {
		t.Fatal(err)
	}
	if _, err := eng.HandleInbound(ctx, signedFrom(t, key, peer.HandshakeTypeConfirm, url, fx.baseURL, peer.KnownCapabilities)); err != nil {
		t.Fatalf("confirm after unblock: %v", err)
	}
}

// otherWriter blocks or unblocks a peer as another process does: the
// production registry on the same database with no cache of its own, so it
// broadcasts no invalidation and this test's registry keeps its warm copy.
func otherWriter(t *testing.T, fx *hsFixture, id uuid.UUID, blocked bool) {
	t.Helper()
	w := peer.NewRegistry(fx.pool, slog.New(slog.NewTextHandler(io.Discard, nil)), nil)
	if _, err := w.Update(context.Background(), id, peer.UpdateInput{Blocked: &blocked}); err != nil {
		t.Fatalf("other writer, blocked=%v: %v", blocked, err)
	}
}

// A block committed by another process while this one holds the peer in
// its by-URL cache: the cached copy is still unblocked (asserted), and every
// handshake decision reads the committed row instead. Nothing is sent or
// changed.
func TestBlock_HandshakeHonoursABlockBehindAStaleCache(t *testing.T) {
	doer := &fakeDoer{respond: func(string) *http.Response { return answer(200, "application/json", ack("accepted_pending")) }}
	fx, eng := contractEngine(t, doer)
	ctx := context.Background()
	key := newKey(t)
	url := peerURL(t, fx)
	p := connectedPeer(t, fx, eng, url, key, peer.CapabilitySet{peer.CapE2EEncrypted})
	if c := mustPeer(t, fx, url); c.Blocked { // warms the cache
		t.Fatal("fixture: blocked before the block")
	}
	otherWriter(t, fx, p.ID, true)
	if c := mustPeer(t, fx, url); c.Blocked || !c.Enabled {
		t.Fatalf("fixture: the cache was refreshed (%+v); the test needs a stale copy", c)
	}
	if c, err := fx.registry.CommittedByInstanceURL(ctx, url); err != nil || !c.Blocked {
		t.Fatalf("committed row: %v %+v, want blocked", err, c)
	}
	sent := len(doer.paths)
	for _, typ := range []string{peer.HandshakeTypeOffer, peer.HandshakeTypeConfirm} {
		if _, err := eng.HandleInbound(ctx, signedFrom(t, key, typ, url, fx.baseURL, peer.KnownCapabilities)); !errors.Is(err, peer.ErrHandshakeRefused) {
			t.Fatalf("%s behind a stale cache: err = %v, want ErrHandshakeRefused", typ, err)
		}
	}
	if _, err := eng.InitiateOffer(ctx, url, "", fixtureAdmin(t, ctx, fx.pool)); !errors.Is(err, peer.ErrPeerBlocked) {
		t.Fatalf("Pair by URL behind a stale cache: err = %v, want ErrPeerBlocked", err)
	}
	if len(doer.paths) != sent {
		t.Errorf("refused handshakes sent %d POSTs", len(doer.paths)-sent)
	}
	var caps string
	var at time.Time
	if err := fx.pool.QueryRow(ctx, `SELECT capabilities::text, capabilities_negotiated_at FROM federation_peers WHERE id = $1`, p.ID).Scan(&caps, &at); err != nil {
		t.Fatal(err)
	}
	if !at.Equal(p.CapabilitiesNegotiatedAt.Time) || strings.Count(caps, ",") != 0 {
		t.Fatalf("a blocked row's intersection was refreshed: %s at %v", caps, at)
	}
}

// A block that commits during handshake I/O already under way (here, while
// the confirm back to the offerer is being sent): no database transaction
// is held across the call, and the state writes after it refuse the blocked
// row. The pending row is not completed, a connected row's intersection is
// not refreshed, and an accepted request is not connected.
func TestBlock_HandshakeStateWritesRefuseABlockCommittedDuringIO(t *testing.T) {
	var during func()
	doer := &fakeDoer{respond: func(typ string) *http.Response {
		if typ == peer.HandshakeTypeConfirm && during != nil {
			during()
		}
		return answer(200, "application/json", ack("completed"))
	}}
	fx, eng := contractEngine(t, doer)
	ctx := context.Background()
	// Fixtures pair through an engine whose peer answers accepted_pending.
	quiet := &fakeDoer{respond: func(string) *http.Response { return answer(200, "application/json", ack("accepted_pending")) }}
	pairing := peer.NewEngine(fx.registry, fx.idMgr, quiet)
	pairing.SetLocalBaseURL(fx.baseURL)

	t.Run("crossing offer on a pending outbound row", func(t *testing.T) {
		url := peerURL(t, fx)
		row, err := pairing.InitiateOffer(ctx, url, "", fixtureAdmin(t, ctx, fx.pool))
		if err != nil {
			t.Fatal(err)
		}
		during = func() { otherWriter(t, fx, row.ID, true) }
		defer func() { during = nil }()
		_, err = eng.HandleInbound(ctx, signedFrom(t, newKey(t), peer.HandshakeTypeOffer, url, fx.baseURL, peer.KnownCapabilities))
		if !errors.Is(err, peer.ErrPeerBlocked) {
			t.Fatalf("crossing offer racing a block: err = %v, want ErrPeerBlocked", err)
		}
		c, err := fx.registry.CommittedByInstanceURL(ctx, url)
		if err != nil || c.Status != federation.PeerStatusPendingOutbound || !strings.Contains(c.InstancePublicKey, "PENDING") || !c.Blocked {
			t.Fatalf("the blocked pending row was completed: %v %+v", err, c)
		}
	})

	t.Run("re-offer on a connected row", func(t *testing.T) {
		key := newKey(t)
		url := peerURL(t, fx)
		p := connectedPeer(t, fx, pairing, url, key, peer.CapabilitySet{peer.CapE2EEncrypted})
		during = func() { otherWriter(t, fx, p.ID, true) }
		defer func() { during = nil }()
		_, err := eng.HandleInbound(ctx, signedFrom(t, key, peer.HandshakeTypeOffer, url, fx.baseURL, peer.KnownCapabilities))
		if !errors.Is(err, peer.ErrPeerBlocked) {
			t.Fatalf("re-offer racing a block: err = %v, want ErrPeerBlocked", err)
		}
		c, err := fx.registry.CommittedByInstanceURL(ctx, url)
		if err != nil || !c.CapabilitiesNegotiatedAt.Time.Equal(p.CapabilitiesNegotiatedAt.Time) || len(c.Capabilities) != 1 {
			t.Fatalf("the blocked row's intersection was refreshed: %v %+v", err, c)
		}
	})

	t.Run("accept of a pending inbound request", func(t *testing.T) {
		url := peerURL(t, fx)
		res, err := eng.HandleInbound(ctx, signedFrom(t, newKey(t), peer.HandshakeTypeOffer, url, fx.baseURL, peer.KnownCapabilities))
		if err != nil || res.Status != "accepted_pending" {
			t.Fatalf("pending fixture: %v %+v", err, res)
		}
		during = func() { otherWriter(t, fx, res.Peer.ID, true) }
		defer func() { during = nil }()
		pending, err := fx.registry.CommittedByInstanceURL(ctx, url)
		if err != nil {
			t.Fatal(err)
		}
		if err := eng.AcceptInbound(ctx, *pending); !errors.Is(err, peer.ErrPeerBlocked) {
			t.Fatalf("accept racing a block: err = %v, want ErrPeerBlocked", err)
		}
		c, err := fx.registry.CommittedByInstanceURL(ctx, url)
		if err != nil || c.Status != federation.PeerStatusPendingInbound {
			t.Fatalf("the blocked request was connected: %v %+v", err, c)
		}
	})
}
