// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// #1583: the observed grant delivery on GET /admin/federation/shares.
// Synthetic rows only: grants go through the real admin handler, and the
// dispatcher's and worker's results are written as the outbox rows they
// would leave, so no peer or queue is involved.
//
// Skips without AA_DB_PASSWORD.

package shares_test

import (
	"context"
	"testing"

	"github.com/google/uuid"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/auth"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/shares"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/openapi"
)

// grantAs grants a view share of a new post to peer, optionally naming a
// recipient, as caller, and returns the 201 body.
func (fx *adminFixture) grantAs(t *testing.T, caller *auth.Identity, objectID, peer uuid.UUID, target string) openapi.FederationShare {
	t.Helper()
	body := &openapi.FederationShareCreate{
		ObjectKind: openapi.FederationShareCreateObjectKind(federation.ShareObjectKindPost),
		ObjectId:   objectID,
		PeerId:     peer,
		Scope:      openapi.FederationShareCreateScope(federation.ShareScopeView),
	}
	if target != "" {
		body.TargetUserUrl = &target
	}
	resp, err := fx.handler.GrantFederationShare(auth.WithIdentity(context.Background(), caller),
		openapi.GrantFederationShareRequestObject{Body: body})
	if err != nil {
		t.Fatalf("grant: %v", err)
	}
	created, ok := resp.(openapi.GrantFederationShare201JSONResponse)
	if !ok {
		t.Fatalf("grant: expected 201, got %T", resp)
	}
	return openapi.FederationShare(created)
}

// listObject lists the active shares of one post as caller, by share id.
func (fx *adminFixture) listObject(t *testing.T, caller *auth.Identity, objectID uuid.UUID) map[uuid.UUID]openapi.FederationShare {
	t.Helper()
	kind := openapi.ListFederationSharesParamsObjectKind(federation.ShareObjectKindPost)
	resp, err := fx.handler.ListFederationShares(auth.WithIdentity(context.Background(), caller),
		openapi.ListFederationSharesRequestObject{Params: openapi.ListFederationSharesParams{ObjectKind: &kind, ObjectId: &objectID}})
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	ok, isOK := resp.(openapi.ListFederationShares200JSONResponse)
	if !isOK {
		t.Fatalf("list: expected 200, got %T", resp)
	}
	out := map[uuid.UUID]openapi.FederationShare{}
	for _, s := range ok.Items {
		out[s.Id] = s
	}
	return out
}

// outboxRow writes the row the dispatcher and worker would leave for an
// activity, peer and recipient ("" = none).
func (fx *adminFixture) outboxRow(t *testing.T, activityID, peer uuid.UUID, target, status string, encrypted bool) {
	t.Helper()
	var tgt *string
	if target != "" {
		tgt = &target
	}
	var reason *string
	if status == "refused" {
		r := "encryption_required_but_unavailable"
		reason = &r
	}
	if _, err := fx.pool.Exec(context.Background(), `
		INSERT INTO federation_outbox (activity_id, peer_id, target_user_url, status, was_encrypted,
		    sensitivity, refused_reason, last_error, sent_at)
		VALUES ($1, $2, $3, $4, $5, 'public', $6, 'raw peer diagnostic text',
		        CASE WHEN $4 = 'sent' THEN now() END)`,
		activityID, peer, tgt, status, encrypted, reason); err != nil {
		t.Fatalf("insert outbox row: %v", err)
	}
}

// routed removes the activity's dispatch work, as the dispatcher does once
// it has routed (or skipped) the activity.
func (fx *adminFixture) routed(t *testing.T, activityID uuid.UUID) {
	t.Helper()
	if _, err := fx.pool.Exec(context.Background(), `DELETE FROM federation_dispatch_work WHERE activity_id = $1`, activityID); err != nil {
		t.Fatalf("delete dispatch work: %v", err)
	}
}

// otherPeer inserts a second enabled, connected peer.
func (fx *adminFixture) otherPeer(t *testing.T) uuid.UUID {
	t.Helper()
	pub, _, err := federation.GenerateActorKeyPair()
	if err != nil {
		t.Fatal(err)
	}
	pubPEM, _ := federation.PublicKeyToPEM(pub)
	var id uuid.UUID
	if err := fx.pool.QueryRow(context.Background(),
		`INSERT INTO federation_peers (instance_url, display_name, instance_public_key,
		    trust_tier, encryption_policy, enabled, status, handshake_by_user_ref)
		 VALUES ($1, 'Other Peer', $2, 'connected', 'plaintext', TRUE, 'connected', $3)
		 RETURNING id`,
		"https://share-other-"+randHex(t, 4)+".example", string(pubPEM), fx.grantorRef).Scan(&id); err != nil {
		t.Fatalf("insert other peer: %v", err)
	}
	t.Cleanup(func() {
		_, _ = fx.pool.Exec(context.Background(), `DELETE FROM federation_peers WHERE id = $1`, id)
	})
	return id
}

func wantDelivery(t *testing.T, name string, s openapi.FederationShare, state openapi.FederationShareDeliveryState, encrypted *bool) {
	t.Helper()
	if s.Delivery == nil {
		t.Fatalf("%s: delivery missing, want %s", name, state)
	}
	if s.Delivery.State != state {
		t.Fatalf("%s: state %s, want %s", name, s.Delivery.State, state)
	}
	switch {
	case encrypted == nil && s.Delivery.Encrypted != nil:
		t.Fatalf("%s: encrypted set (%v) on state %s", name, *s.Delivery.Encrypted, state)
	case encrypted != nil && (s.Delivery.Encrypted == nil || *s.Delivery.Encrypted != *encrypted):
		t.Fatalf("%s: encrypted %v, want %v", name, s.Delivery.Encrypted, *encrypted)
	}
}

func ptrBool(b bool) *bool { return &b }

// A grant whose activity still waits for routing is pending; once routed
// with no row of its own it is unknown; a row of its own wins over
// pending work.
func TestShareDelivery_PendingUnknownAndRowPrecedence(t *testing.T) {
	fx := newAdminFixture(t)
	obj := uuid.New()
	s := fx.grantAs(t, fx.caller, obj, fx.peerID, "")
	if s.Delivery != nil {
		t.Fatalf("the grant 201 carries delivery %+v; the browser reloads the list for status", *s.Delivery)
	}
	wantDelivery(t, "fresh grant", fx.listObject(t, fx.caller, obj)[s.Id], openapi.FederationShareDeliveryStatePending, nil)

	fx.outboxRow(t, s.GrantedActivityId, fx.peerID, "", "queued", false)
	wantDelivery(t, "row with work still pending", fx.listObject(t, fx.caller, obj)[s.Id], openapi.FederationShareDeliveryStateQueued, nil)

	obj2 := uuid.New()
	s2 := fx.grantAs(t, fx.caller, obj2, fx.peerID, "")
	fx.routed(t, s2.GrantedActivityId)
	wantDelivery(t, "routed, no row", fx.listObject(t, fx.caller, obj2)[s2.Id], openapi.FederationShareDeliveryStateUnknown, nil)
}

// Every outbox status maps to its state; only delivered says whether it
// went encrypted, and nothing else from the row is reported.
func TestShareDelivery_StatesFromOutbox(t *testing.T) {
	fx := newAdminFixture(t)
	cases := []struct {
		status    string
		encrypted bool
		want      openapi.FederationShareDeliveryState
		wantEnc   *bool
	}{
		{"queued", false, openapi.FederationShareDeliveryStateQueued, nil},
		{"sent", true, openapi.FederationShareDeliveryStateDelivered, ptrBool(true)},
		{"sent", false, openapi.FederationShareDeliveryStateDelivered, ptrBool(false)},
		{"refused", false, openapi.FederationShareDeliveryStateRefused, nil},
		{"failed", false, openapi.FederationShareDeliveryStateFailed, nil},
		{"cancelled", false, openapi.FederationShareDeliveryStateCancelled, nil},
		// was_encrypted on a row that did not deliver is not reported.
		{"failed", true, openapi.FederationShareDeliveryStateFailed, nil},
	}
	for _, c := range cases {
		obj := uuid.New()
		s := fx.grantAs(t, fx.caller, obj, fx.peerID, "")
		fx.routed(t, s.GrantedActivityId)
		fx.outboxRow(t, s.GrantedActivityId, fx.peerID, "", c.status, c.encrypted)
		wantDelivery(t, c.status, fx.listObject(t, fx.caller, obj)[s.Id], c.want, c.wantEnc)
	}
}

// A grant's row is the one with its own activity, its own peer and,
// null-safe, its own recipient. Rows for the same activity on another
// peer, for another recipient, for a named recipient when the grant names
// none (and the reverse), and for another grant's activity never count.
func TestShareDelivery_RowCorrelation(t *testing.T) {
	fx := newAdminFixture(t)
	other := fx.otherPeer(t)
	alice := "https://test-peer.example/users/alice"
	bob := "https://test-peer.example/users/bob"

	// Broadcast grant: rows for another peer, a named recipient and another
	// activity are all ignored.
	obj := uuid.New()
	bcast := fx.grantAs(t, fx.caller, obj, fx.peerID, "")
	named := fx.grantAs(t, fx.caller, uuid.New(), fx.peerID, alice)
	fx.routed(t, bcast.GrantedActivityId)
	fx.outboxRow(t, bcast.GrantedActivityId, other, "", "sent", true)
	fx.outboxRow(t, bcast.GrantedActivityId, fx.peerID, alice, "sent", true)
	fx.outboxRow(t, named.GrantedActivityId, fx.peerID, "", "sent", true)
	wantDelivery(t, "broadcast, only foreign rows", fx.listObject(t, fx.caller, obj)[bcast.Id], openapi.FederationShareDeliveryStateUnknown, nil)
	fx.outboxRow(t, bcast.GrantedActivityId, fx.peerID, "", "refused", false)
	wantDelivery(t, "broadcast, own row", fx.listObject(t, fx.caller, obj)[bcast.Id], openapi.FederationShareDeliveryStateRefused, nil)

	// Named grant: the broadcast row of its activity and another
	// recipient's row are ignored; its own recipient's row counts.
	obj2 := uuid.New()
	g := fx.grantAs(t, fx.caller, obj2, fx.peerID, alice)
	fx.routed(t, g.GrantedActivityId)
	fx.outboxRow(t, g.GrantedActivityId, fx.peerID, "", "sent", true)
	fx.outboxRow(t, g.GrantedActivityId, fx.peerID, bob, "sent", true)
	fx.outboxRow(t, g.GrantedActivityId, other, alice, "sent", true)
	wantDelivery(t, "named, only foreign rows", fx.listObject(t, fx.caller, obj2)[g.Id], openapi.FederationShareDeliveryStateUnknown, nil)
	fx.outboxRow(t, g.GrantedActivityId, fx.peerID, alice, "queued", false)
	wantDelivery(t, "named, own row", fx.listObject(t, fx.caller, obj2)[g.Id], openapi.FederationShareDeliveryStateQueued, nil)
}

// A revoked grant's delivered row never stands for the grant that
// replaces it in the same tuple.
func TestShareDelivery_RegrantIgnoresRevokedGrant(t *testing.T) {
	fx := newAdminFixture(t)
	obj := uuid.New()
	first := fx.grantAs(t, fx.caller, obj, fx.peerID, "")
	fx.routed(t, first.GrantedActivityId)
	fx.outboxRow(t, first.GrantedActivityId, fx.peerID, "", "sent", false)
	resp, err := fx.handler.RevokeFederationShare(fx.ctx(), openapi.RevokeFederationShareRequestObject{Id: first.Id})
	if err != nil {
		t.Fatalf("revoke: %v", err)
	}
	if _, ok := resp.(openapi.RevokeFederationShare204Response); !ok {
		t.Fatalf("revoke: expected 204, got %T", resp)
	}
	second := fx.grantAs(t, fx.caller, obj, fx.peerID, "")
	got := fx.listObject(t, fx.caller, obj)
	if _, listed := got[first.Id]; listed {
		t.Fatal("the revoked grant is still listed")
	}
	wantDelivery(t, "regrant", got[second.Id], openapi.FederationShareDeliveryStatePending, nil)
}

// A caller allowed to list with federation.read alone gets the shares as
// before, with no delivery; the object owner still grants without admin.
func TestShareDelivery_AdminOnlyAndOwnerGrantUnchanged(t *testing.T) {
	fx := newAdminFixture(t)
	owner := &auth.Identity{UserRef: fx.grantorRef, Username: "local-user", AuthMethod: "session"}
	obj := uuid.New()
	s := fx.grantAs(t, owner, obj, fx.peerID, "")
	if s.Delivery != nil {
		t.Fatal("the owner's 201 carries delivery")
	}
	fx.routed(t, s.GrantedActivityId)
	fx.outboxRow(t, s.GrantedActivityId, fx.peerID, "", "sent", true)

	reader := &auth.Identity{UserRef: fx.grantorRef + 1000000, Username: "reader", AuthMethod: "session",
		Capabilities: []string{"federation.read"}}
	got, ok := fx.listObject(t, reader, obj)[s.Id]
	if !ok {
		t.Fatal("federation.read caller does not see the share")
	}
	if got.Delivery != nil {
		t.Fatalf("federation.read caller sees delivery %+v", *got.Delivery)
	}
	if got.GrantedActivityId != s.GrantedActivityId || got.PeerId != fx.peerID || got.Scope != s.Scope {
		t.Fatalf("federation.read caller's fields changed: %+v", got)
	}
	wantDelivery(t, "admin", fx.listObject(t, fx.caller, obj)[s.Id], openapi.FederationShareDeliveryStateDelivered, ptrBool(true))

	// Neither the owner nor an anonymous-capability caller can list.
	kind := openapi.ListFederationSharesParamsObjectKind(federation.ShareObjectKindPost)
	resp, err := fx.handler.ListFederationShares(auth.WithIdentity(context.Background(), owner),
		openapi.ListFederationSharesRequestObject{Params: openapi.ListFederationSharesParams{ObjectKind: &kind, ObjectId: &obj}})
	if err != nil {
		t.Fatalf("owner list: %v", err)
	}
	if _, forbidden := resp.(openapi.ListFederationShares403JSONResponse); !forbidden {
		t.Fatalf("owner without federation.read: expected 403, got %T", resp)
	}
}

// DeliveryOf over no shares reads nothing and returns an empty map.
func TestShareDelivery_Empty(t *testing.T) {
	fx := newAdminFixture(t)
	got, err := fx.reg.DeliveryOf(context.Background(), nil)
	if err != nil || len(got) != 0 {
		t.Fatalf("DeliveryOf(nil) = %v, %v", got, err)
	}
	// A share whose activity no longer exists anywhere reads as unknown.
	got, err = fx.reg.DeliveryOf(context.Background(), []shares.Share{{ID: uuid.New(), GrantedActivityID: uuid.New(), PeerID: fx.peerID}})
	if err != nil || len(got) != 1 {
		t.Fatalf("DeliveryOf(orphan) = %v, %v", got, err)
	}
	for _, d := range got {
		if d.State != shares.DeliveryUnknown || d.Encrypted {
			t.Fatalf("orphan: %+v, want unknown", d)
		}
	}
}
