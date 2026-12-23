// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// #1583 (migration 00115): the observed `unsupported` delivery on GET
// /admin/federation/shares. A grant reads as unsupported only from the
// dispatcher's record for its own activity, peer and recipient, below an
// outbox row and pending work; never from the peer's current state. The
// composed case runs real grants through the production dispatcher.
//
// Skips without AA_DB_PASSWORD.

package shares_test

import (
	"context"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/outbox"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/openapi"
)

// unsupportedRecord writes the row the dispatcher would leave for an
// activity it did not queue to peer and recipient ("" = none).
func (fx *adminFixture) unsupportedRecord(t *testing.T, activityID, peer uuid.UUID, target string) {
	t.Helper()
	var tgt *string
	if target != "" {
		tgt = &target
	}
	if _, err := fx.pool.Exec(context.Background(), `
		INSERT INTO federation_share_dispatch_unsupported (activity_id, peer_id, target_user_url, reason)
		VALUES ($1, $2, $3, 'profile_not_negotiated')`, activityID, peer, tgt); err != nil {
		t.Fatalf("insert unsupported record: %v", err)
	}
}

// A recorded outcome reads as unsupported once the work is routed; pending
// work and then an outbox row of the grant's own take precedence over it.
func TestShareDelivery_UnsupportedPrecedence(t *testing.T) {
	fx := newAdminFixture(t)

	obj := uuid.New()
	s := fx.grantAs(t, fx.caller, obj, fx.peerID, "")
	fx.unsupportedRecord(t, s.GrantedActivityId, fx.peerID, "")
	wantDelivery(t, "record with work still pending", fx.listObject(t, fx.caller, obj)[s.Id], openapi.FederationShareDeliveryStatePending, nil)
	fx.routed(t, s.GrantedActivityId)
	wantDelivery(t, "routed with a record", fx.listObject(t, fx.caller, obj)[s.Id], openapi.FederationShareDeliveryStateUnsupported, nil)
	fx.outboxRow(t, s.GrantedActivityId, fx.peerID, "", "sent", true)
	wantDelivery(t, "an outbox row wins", fx.listObject(t, fx.caller, obj)[s.Id], openapi.FederationShareDeliveryStateDelivered, ptrBool(true))

	// A grant routed with no record (routed before 00115, or skipped for
	// another reason) stays unknown.
	obj2 := uuid.New()
	old := fx.grantAs(t, fx.caller, obj2, fx.peerID, "")
	fx.routed(t, old.GrantedActivityId)
	wantDelivery(t, "no record", fx.listObject(t, fx.caller, obj2)[old.Id], openapi.FederationShareDeliveryStateUnknown, nil)
}

// A record counts only for its own activity, its own peer and, null-safe,
// its own recipient; one for another grant, peer or recipient leaves the
// grant unknown.
func TestShareDelivery_UnsupportedCorrelation(t *testing.T) {
	fx := newAdminFixture(t)
	other := fx.otherPeer(t)
	alice := "https://test-peer.example/users/alice"
	bob := "https://test-peer.example/users/bob"

	grant := func(target string) (uuid.UUID, openapi.FederationShare) {
		obj := uuid.New()
		s := fx.grantAs(t, fx.caller, obj, fx.peerID, target)
		fx.routed(t, s.GrantedActivityId)
		return obj, s
	}
	cases := []struct {
		name       string
		target     string // the grant's recipient
		recPeer    func() uuid.UUID
		recTarget  string
		wantStatus openapi.FederationShareDeliveryState
	}{
		{"peer-wide, own record", "", func() uuid.UUID { return fx.peerID }, "", openapi.FederationShareDeliveryStateUnsupported},
		{"named, own record", alice, func() uuid.UUID { return fx.peerID }, alice, openapi.FederationShareDeliveryStateUnsupported},
		{"peer-wide, another peer's record", "", func() uuid.UUID { return other }, "", openapi.FederationShareDeliveryStateUnknown},
		{"peer-wide, a named record", "", func() uuid.UUID { return fx.peerID }, alice, openapi.FederationShareDeliveryStateUnknown},
		{"named, a peer-wide record", alice, func() uuid.UUID { return fx.peerID }, "", openapi.FederationShareDeliveryStateUnknown},
		{"named, another recipient's record", alice, func() uuid.UUID { return fx.peerID }, bob, openapi.FederationShareDeliveryStateUnknown},
	}
	for _, c := range cases {
		obj, s := grant(c.target)
		fx.unsupportedRecord(t, s.GrantedActivityId, c.recPeer(), c.recTarget)
		wantDelivery(t, c.name, fx.listObject(t, fx.caller, obj)[s.Id], c.wantStatus, nil)
	}

	// Another grant's record never stands for this one, even in the same
	// tuple after a revoke and regrant.
	obj := uuid.New()
	first := fx.grantAs(t, fx.caller, obj, fx.peerID, "")
	fx.routed(t, first.GrantedActivityId)
	fx.unsupportedRecord(t, first.GrantedActivityId, fx.peerID, "")
	resp, err := fx.handler.RevokeFederationShare(fx.ctx(), openapi.RevokeFederationShareRequestObject{Id: first.Id})
	if err != nil {
		t.Fatalf("revoke: %v", err)
	}
	if _, ok := resp.(openapi.RevokeFederationShare204Response); !ok {
		t.Fatalf("revoke: expected 204, got %T", resp)
	}
	second := fx.grantAs(t, fx.caller, obj, fx.peerID, "")
	wantDelivery(t, "regrant, pending", fx.listObject(t, fx.caller, obj)[second.Id], openapi.FederationShareDeliveryStatePending, nil)
	fx.routed(t, second.GrantedActivityId)
	wantDelivery(t, "regrant, routed without its own record", fx.listObject(t, fx.caller, obj)[second.Id], openapi.FederationShareDeliveryStateUnknown, nil)
}

// Composed: grants made through the admin handler and routed by the
// production dispatcher. With the peer lacking share-lifecycle-1 both a
// peer-wide and a named grant read as unsupported and nothing is queued;
// once the peer negotiates it, a new grant is queued and the earlier ones
// stay unsupported, because that is what happened to them. The revoke of
// an unsupported grant records nothing of its own.
func TestShareDelivery_ObservedUnsupportedFromDispatch(t *testing.T) {
	fx := newAdminFixture(t)
	ctx := context.Background()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	resolver := outbox.NewResolver(fx.pool, fx.regCache, func(context.Context) bool { return true })
	d := outbox.NewDispatcher(outbox.DispatcherConfig{TickInterval: time.Hour, BatchSize: 100}, fx.pool, resolver, logger)
	d.SetSensitivityLookup(func(context.Context, string, uuid.UUID) (outbox.Sensitivity, error) {
		return outbox.SensitivityPublic, nil
	})
	drain := func() {
		t.Helper()
		for i := 0; i < 200; i++ {
			if p, _, _ := d.RunOnce(ctx); p == 0 {
				return
			}
		}
		t.Fatal("drain: still handling work after 200 scans")
	}
	count := func(q string, args ...any) int {
		t.Helper()
		var n int
		if err := fx.pool.QueryRow(ctx, q, args...).Scan(&n); err != nil {
			t.Fatalf("count: %v", err)
		}
		return n
	}
	if _, err := fx.pool.Exec(ctx, `UPDATE federation_peers SET capabilities = '[]'::jsonb WHERE id = $1`, fx.peerID); err != nil {
		t.Fatal(err)
	}
	drain()

	alice := "https://test-peer.example/users/alice"
	objA, objB, objC := uuid.New(), uuid.New(), uuid.New()
	a := fx.grantAs(t, fx.caller, objA, fx.peerID, "")
	b := fx.grantAs(t, fx.caller, objB, fx.peerID, alice)
	drain()
	wantDelivery(t, "peer-wide, peer without the profile", fx.listObject(t, fx.caller, objA)[a.Id], openapi.FederationShareDeliveryStateUnsupported, nil)
	wantDelivery(t, "named, peer without the profile", fx.listObject(t, fx.caller, objB)[b.Id], openapi.FederationShareDeliveryStateUnsupported, nil)
	for _, s := range []openapi.FederationShare{a, b} {
		if n := count(`SELECT count(*) FROM federation_outbox WHERE activity_id = $1`, s.GrantedActivityId); n != 0 {
			t.Fatalf("grant %s queued %d rows to a peer without share-lifecycle-1", s.Id, n)
		}
	}

	if _, err := fx.pool.Exec(ctx, `UPDATE federation_peers SET capabilities = '["share-lifecycle-1"]'::jsonb WHERE id = $1`, fx.peerID); err != nil {
		t.Fatal(err)
	}
	c := fx.grantAs(t, fx.caller, objC, fx.peerID, "")
	drain()
	wantDelivery(t, "negotiated peer", fx.listObject(t, fx.caller, objC)[c.Id], openapi.FederationShareDeliveryStateQueued, nil)
	if n := count(`SELECT count(*) FROM federation_share_dispatch_unsupported WHERE activity_id = $1`, c.GrantedActivityId); n != 0 {
		t.Fatalf("a queued grant has %d unsupported records", n)
	}
	wantDelivery(t, "earlier grant after renegotiation", fx.listObject(t, fx.caller, objA)[a.Id], openapi.FederationShareDeliveryStateUnsupported, nil)

	if _, err := fx.pool.Exec(ctx, `UPDATE federation_peers SET capabilities = '[]'::jsonb WHERE id = $1`, fx.peerID); err != nil {
		t.Fatal(err)
	}
	resp, err := fx.handler.RevokeFederationShare(fx.ctx(), openapi.RevokeFederationShareRequestObject{Id: b.Id})
	if err != nil {
		t.Fatalf("revoke: %v", err)
	}
	if _, ok := resp.(openapi.RevokeFederationShare204Response); !ok {
		t.Fatalf("revoke: expected 204, got %T", resp)
	}
	drain()
	if n := count(`SELECT count(*) FROM federation_share_dispatch_unsupported u
		JOIN federation_shares s ON s.revoked_activity_id = u.activity_id WHERE s.id = $1`, b.Id); n != 0 {
		t.Fatalf("the aa:Unshare recorded %d unsupported rows", n)
	}
	if n := count(`SELECT count(*) FROM federation_share_dispatch_unsupported WHERE activity_id = $1`, b.GrantedActivityId); n != 1 {
		t.Fatalf("the revoked grant's own record: %d rows, want 1", n)
	}
}
