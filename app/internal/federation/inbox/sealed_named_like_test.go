// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// #1608, spec v1 §16.8 (migration 00131): a conversation Like of the post
// and its Undo delivered sealed to the account of a named grant, end to end
// on the real test database: signed receipt through the production
// PostInbox and PostInboxBatch with the receipt opener wired, the receipt
// rows (the activity's own logical identity of its own kind, its evidence,
// its receipt under each grant with the account it was opened for, another
// named grant's claim kept sealed as received), the production dispatcher
// and claim step with the production conversation receiver, and the count
// through the received-post API. Skips without AA_DB_PASSWORD, like every
// handler test.

package inbox_test

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/inbox"
)

// sealedLike is a conversation Like of fx.post under audience, published at
// fx.at, sealed to to.
func (fx *namedFx) sealedLike(id, audience string, to sealedRecipient) []byte {
	return fx.seal(federation.ActivityLike, id, fx.alice(), fx.post, fx.at, map[string]any{federation.MemberAudience: audience}, to)
}

// sealedLikeUndo is an Undo of the Like like under audience, sealed to to.
func (fx *namedFx) sealedLikeUndo(id, like, audience string, to sealedRecipient) []byte {
	return fx.seal(federation.ActivityUndo, id, fx.alice(), like, fx.at.Add(time.Minute),
		map[string]any{"object_type": "Like", federation.MemberAudience: audience}, to)
}

// wantLikes wants ref to read record id with a visible conversation and
// the conversation Like count want.
func (fx *namedFx) wantLikes(what string, ref int64, id uuid.UUID, want int) {
	fx.t.Helper()
	r := fx.readAs(ref, id)
	if r.code != http.StatusOK || !r.visible || r.likes == nil || *r.likes != want {
		fx.t.Fatalf("%s: %d visible=%v likes=%v; want 200, visible, %d", what, r.code, r.visible, r.likes, want)
	}
}

// likeAssociation is the Like like's association under grant: whether it
// is undone; ok false when there is none.
func (fx *namedFx) likeAssociation(like, grant string) (undone, ok bool) {
	fx.t.Helper()
	err := fx.pool.QueryRow(context.Background(), `SELECT a.undone_at IS NOT NULL
		 FROM federation_received_conversation_like_associations a
		 JOIN federation_received_conversation_likes l ON l.id = a.like_id
		 WHERE l.peer_id = $1 AND l.activity_uri = $2 AND a.grant_activity_uri = $3`, fx.peerID, like, grant).Scan(&undone)
	return undone, err == nil
}

// likeTombstones is the number of Undo tombstones of like.
func (fx *namedFx) likeTombstones(like string) int {
	fx.t.Helper()
	var n int
	if err := fx.pool.QueryRow(context.Background(), `SELECT count(*) FROM federation_received_conversation_like_tombstones
		 WHERE peer_id = $1 AND original_activity_uri = $2`, fx.peerID, like).Scan(&n); err != nil {
		fx.t.Fatal(err)
	}
	return n
}

// clearAudience reports whether any stored row of activity (the inbox row
// or a claim) carries aa:audience in clear.
func (fx *namedFx) clearAudience(activity string) bool {
	fx.t.Helper()
	var n int
	if err := fx.pool.QueryRow(context.Background(), `SELECT
		  (SELECT count(*) FROM federation_inbox i WHERE i.activity_uri = $1 AND i.envelope_json ? 'aa:audience')
		+ (SELECT count(*) FROM federation_inbox_conversation_claims c JOIN federation_inbox i ON i.id = c.inbox_id
		    WHERE i.activity_uri = $1 AND c.envelope_json ? 'aa:audience')`, activity).Scan(&n); err != nil {
		fx.t.Fatal(err)
	}
	return n != 0
}

// One logical Like sealed to a under a's named grant (PostInbox) and to b
// under b's (PostInboxBatch, b's claim): one inbox row kept exactly as first
// received, its logical identity of kind like, a receipt under each grant
// naming its own account with one digest, b's delivery kept sealed as its
// claim, nothing of the audience in clear. Each record counts it once (zero
// before), and an exact repeat changes nothing. a's Undo (sealed to a)
// undoes a's association only: a's count drops to zero, b's stays; b's Undo
// (b's claim, PostInboxBatch) then undoes b's. Another local user reads
// neither record, nor does a read b's; a named view record shows no count.
func TestSealedNamedLike_TwoRecipientsBothIngresses(t *testing.T) {
	fx := newNamedFx(t)
	recA, recB := fx.recordOf(fx.ga), fx.recordOf(fx.gb)
	fx.wantLikes("a before any Like", fx.a.ref, recA, 0)
	fx.wantLikes("b before any Like", fx.b.ref, recB, 0)

	l := fx.newID()
	envA := fx.sealedLike(l, fx.ga, fx.a)
	fx.receive(envA, http.StatusAccepted)
	if res := fx.postBatch(fx.sealedLike(l, fx.gb, fx.b)); res[0].Status != "replayed" {
		t.Fatalf("b's delivery of the Like in a batch: %+v", res[0])
	}
	fx.storedAsSent(l, envA)
	fx.mustDispatch(l, inbox.OutcomeProcessed)
	fx.runClaims()
	if st, _, ok := fx.claim(l, fx.gb); !ok || st != "processed" {
		t.Fatalf("b's claim of the Like: %q (%v)", st, ok)
	}
	if k := fx.identityKind(l); k != "like" {
		t.Fatalf("the Like's identity kind: %q", k)
	}
	if ev, ok := fx.evidence(l); !ok || ev.kind != "like" || ev.recipient != fx.a.ref {
		t.Fatalf("the Like's evidence: %+v (%v)", ev, ok)
	}
	rs := fx.receipts(l)
	if len(rs) != 2 || rs[fx.ga].recipient == nil || *rs[fx.ga].recipient != fx.a.ref || rs[fx.gb].recipient == nil ||
		*rs[fx.gb].recipient != fx.b.ref || rs[fx.ga].digest != rs[fx.gb].digest {
		t.Fatalf("the Like's receipts: %+v", rs)
	}
	if fx.clearAudience(l) {
		t.Fatal("a stored delivery of the Like carries aa:audience in clear")
	}
	fx.wantLikes("a after the Like", fx.a.ref, recA, 1)
	fx.wantLikes("b after the Like", fx.b.ref, recB, 1)
	before := fx.stored(l)
	fx.receive(envA, http.StatusOK)
	fx.runClaims()
	if fx.stored(l) != before {
		t.Fatal("an exact repeat changed what is stored")
	}
	fx.wantLikes("a after the repeat", fx.a.ref, recA, 1)

	viewer := fx.recipient()
	for _, id := range []uuid.UUID{recA, recB} {
		if r := fx.readAs(viewer.ref, id); r.code != http.StatusNotFound {
			t.Fatalf("another local user reads a named record: %d", r.code)
		}
	}
	if r := fx.readAs(fx.a.ref, recB); r.code != http.StatusNotFound {
		t.Fatalf("a reads b's record: %d", r.code)
	}

	ua := fx.newID()
	fx.receive(fx.sealedLikeUndo(ua, l, fx.ga, fx.a), http.StatusAccepted)
	fx.mustDispatch(ua, inbox.OutcomeProcessed)
	if k := fx.identityKind(ua); k != "like_undo" {
		t.Fatalf("the Undo's identity kind: %q", k)
	}
	fx.wantLikes("a after a's Undo", fx.a.ref, recA, 0)
	fx.wantLikes("b after a's Undo", fx.b.ref, recB, 1)
	if res := fx.postBatch(fx.sealedLikeUndo(ua, l, fx.gb, fx.b)); res[0].Status != "replayed" {
		t.Fatalf("b's Undo in a batch: %+v", res[0])
	}
	fx.runClaims()
	if st, _, ok := fx.claim(ua, fx.gb); !ok || st != "processed" {
		t.Fatalf("b's claim of the Undo: %q (%v)", st, ok)
	}
	fx.wantLikes("b after b's Undo", fx.b.ref, recB, 0)
	fx.wantLikes("a after b's Undo", fx.a.ref, recA, 0)

	c := fx.recipient()
	gv := fx.namedGrant(fx.post, c, "view", true, true)
	if r := fx.readAs(c.ref, fx.recordOf(gv)); r.code != http.StatusOK || r.visible || r.likes != nil {
		t.Fatalf("a named view record: %+v", r)
	}
}

// What a named grant refuses, at both ingresses with nothing stored: a
// Like or an Undo in clear under a named grant (applied or still pending),
// a Like sealed to another account than the grant's, sealed under a
// peer-wide grant, or under a named view grant, and an Undo sealed to a
// user whose grant is not applied.
func TestSealedNamedLike_Refusals(t *testing.T) {
	fx := newNamedFx(t)
	refused := func(what string, env []byte) {
		t.Helper()
		id := activityIDOf(t, env)
		fx.refusedBoth(what, id, env, http.StatusUnprocessableEntity, federation.InboxStatusAudienceRefused)
	}
	l := fx.newID()
	refused("a Like in clear under a named grant", fx.convLike(l, fx.ga, fx.post, fx.alice(), fx.at))
	refused("a Like sealed to another account", fx.sealedLike(fx.newID(), fx.ga, fx.b))
	gp := fx.peerWideGrant(fx.post, "comment")
	refused("a Like sealed under a peer-wide grant", fx.sealedLike(fx.newID(), gp, fx.a))
	c := fx.recipient()
	gv := fx.namedGrant(fx.post, c, "view", true, true)
	refused("a Like sealed under a named view grant", fx.sealedLike(fx.newID(), gv, c))

	fx.receive(fx.sealedLike(l, fx.ga, fx.a), http.StatusAccepted)
	fx.mustDispatch(l, inbox.OutcomeProcessed)
	refused("an Undo in clear under a named grant", fx.convUndo(fx.newID(), l, fx.ga, fx.alice()))

	d := fx.recipient()
	gd := fx.namedGrant(fx.post, d, "comment", true, false)
	refused("a Like in clear under a pending named grant", fx.convLike(fx.newID(), gd, fx.post, fx.alice(), fx.at))
	refused("an Undo sealed to a user whose grant is not applied", fx.sealedLikeUndo(fx.newID(), l, gd, d))
	if undone, ok := fx.likeAssociation(l, fx.ga); !ok || undone {
		t.Fatalf("a's association after the refusals: undone=%v (%v)", undone, ok)
	}
}

// An early Undo sealed to a under a's live named grant is a's tombstone
// only: the Like arriving later from that actor under that grant is stored
// undone, and counts nothing. After a's grant ended, a's Undo of a Like a's
// grant accepted still undoes exactly that association, and an early Undo
// under the ended grant is refused with no tombstone.
func TestSealedNamedLike_EarlyAndEndedUndo(t *testing.T) {
	fx := newNamedFx(t)
	recA := fx.recordOf(fx.ga)
	l, u := fx.newID(), fx.newID()
	fx.receive(fx.sealedLikeUndo(u, l, fx.ga, fx.a), http.StatusAccepted)
	fx.mustDispatch(u, inbox.OutcomeProcessed)
	if n := fx.likeTombstones(l); n != 1 {
		t.Fatalf("the early Undo's tombstones: %d", n)
	}
	fx.receive(fx.sealedLike(l, fx.ga, fx.a), http.StatusAccepted)
	fx.mustDispatch(l, inbox.OutcomeProcessed)
	if undone, ok := fx.likeAssociation(l, fx.ga); !ok || !undone {
		t.Fatalf("the Like after its early Undo: undone=%v (%v)", undone, ok)
	}
	fx.wantLikes("a after the early Undo and the Like", fx.a.ref, recA, 0)

	l2 := fx.newID()
	fx.receive(fx.sealedLike(l2, fx.ga, fx.a), http.StatusAccepted)
	fx.mustDispatch(l2, inbox.OutcomeProcessed)
	fx.wantLikes("a after a second Like", fx.a.ref, recA, 1)
	if _, err := fx.pool.Exec(context.Background(), `UPDATE federation_inbound_grants SET state = 'ended', end_reason = 'revoked', ended_at = now()
		 WHERE peer_id = $1 AND grant_activity_uri = $2`, fx.peerID, fx.ga); err != nil {
		t.Fatal(err)
	}
	u2 := fx.newID()
	fx.receive(fx.sealedLikeUndo(u2, l2, fx.ga, fx.a), http.StatusAccepted)
	fx.mustDispatch(u2, inbox.OutcomeProcessed)
	if undone, ok := fx.likeAssociation(l2, fx.ga); !ok || !undone {
		t.Fatalf("a's Undo under the ended grant: undone=%v (%v)", undone, ok)
	}
	unknown, u3 := fx.newID(), fx.newID()
	fx.refusedBoth("an early Undo under an ended grant", u3, fx.sealedLikeUndo(u3, unknown, fx.ga, fx.a),
		http.StatusUnprocessableEntity, federation.InboxStatusAudienceRefused)
	if n := fx.likeTombstones(unknown); n != 0 {
		t.Fatalf("an ended grant recorded %d tombstones", n)
	}
}

// The mixed route: one Like first received in clear under a peer-wide
// grant of the post, then sealed to a under a's named grant (a's own
// authenticated claim, with its own receipt and association). a's Undo
// sealed to a, for the Like stored with conversation evidence, takes the
// named receipt path: it is admitted, stored with its own identity, and
// undoes a's association only; the peer-wide record's count stays. An
// owner-directed v1 Like (no conversation evidence) keeps its Undo's base
// path: under a failing opener its sealed Undo is stored as received with
// no open and no receipt rows.
func TestSealedNamedLike_MixedPeerWideFirst(t *testing.T) {
	fx := newNamedFx(t)
	gp := fx.peerWideGrant(fx.post, "comment")
	recP, recA := fx.recordOf(gp), fx.recordOf(fx.ga)
	viewer := fx.recipient()
	l := fx.newID()
	fx.receive(fx.convLike(l, gp, fx.post, fx.alice(), fx.at), http.StatusAccepted)
	fx.mustDispatch(l, inbox.OutcomeProcessed)
	fx.receive(fx.sealedLike(l, fx.ga, fx.a), http.StatusOK)
	fx.runClaims()
	if st, _, ok := fx.claim(l, fx.ga); !ok || st != "processed" {
		t.Fatalf("a's claim of the Like: %q (%v)", st, ok)
	}
	rs := fx.receipts(l)
	if len(rs) != 2 || rs[gp].recipient != nil || rs[fx.ga].recipient == nil || *rs[fx.ga].recipient != fx.a.ref {
		t.Fatalf("the Like's receipts: %+v", rs)
	}
	fx.wantLikes("the peer-wide record after the Like", viewer.ref, recP, 1)
	fx.wantLikes("a after the Like", fx.a.ref, recA, 1)

	u := fx.newID()
	fx.receive(fx.sealedLikeUndo(u, l, fx.ga, fx.a), http.StatusAccepted)
	fx.mustDispatch(u, inbox.OutcomeProcessed)
	if k := fx.identityKind(u); k != "like_undo" {
		t.Fatalf("a's Undo's identity kind: %q", k)
	}
	if rs := fx.receipts(u); len(rs) != 1 || rs[fx.ga].recipient == nil || *rs[fx.ga].recipient != fx.a.ref {
		t.Fatalf("a's Undo's receipts: %+v", rs)
	}
	fx.wantLikes("a after a's Undo", fx.a.ref, recA, 0)
	fx.wantLikes("the peer-wide record after a's Undo", viewer.ref, recP, 1)
	if undone, ok := fx.likeAssociation(l, gp); !ok || undone {
		t.Fatalf("the peer-wide association after a's Undo: undone=%v (%v)", undone, ok)
	}

	// An owner-directed v1 Like of a local post (no aa:audience, no
	// conversation evidence): its sealed Undo is not a candidate, so no open
	// runs even under a failing opener.
	v1 := fx.newID()
	fx.insertStored(v1, federation.ActivityLike, fx.envelopeOf(federation.ActivityLike, v1))
	errLookup := errors.New("synthetic: lookup unavailable")
	fx.wire(func(context.Context, string) (int64, error) { return 0, errLookup }, fx.senderKey, nil, fx.pool)
	v1Undo := fx.newID()
	sent := fx.seal(federation.ActivityUndo, v1Undo, fx.alice(), v1, fx.at, map[string]any{"object_type": "Like"}, fx.a)
	if rr := fx.postSingle(sent); rr.Code != http.StatusAccepted {
		t.Fatalf("a sealed Undo of an owner-directed Like under a failing opener: %d %s", rr.Code, rr.Body.String())
	}
	fx.storedAsSent(v1Undo, sent)
	if _, ok := fx.evidence(v1Undo); ok || fx.identityKind(v1Undo) != "" || len(fx.receipts(v1Undo)) != 0 {
		t.Fatal("a sealed Undo of an owner-directed Like was given receipt rows")
	}
}

// After a's account is removed, b's delivery of a Like a already received
// is still b's own claim, compared with the Like's identity (which outlives
// a's account), and applies to b's record.
func TestSealedNamedLike_FirstAccountRemoved(t *testing.T) {
	fx := newNamedFx(t)
	recB := fx.recordOf(fx.gb)
	l := fx.newID()
	fx.receive(fx.sealedLike(l, fx.ga, fx.a), http.StatusAccepted)
	fx.mustDispatch(l, inbox.OutcomeProcessed)
	if _, err := fx.pool.Exec(context.Background(), `DELETE FROM "user" WHERE ref = $1`, fx.a.ref); err != nil {
		t.Fatal(err)
	}
	fx.receive(fx.sealedLike(l, fx.gb, fx.b), http.StatusOK)
	fx.runClaims()
	if st, _, ok := fx.claim(l, fx.gb); !ok || st != "processed" {
		t.Fatalf("b's claim after a's account was removed: %q (%v)", st, ok)
	}
	if fx.identityKind(l) != "like" {
		t.Fatal("the Like's identity did not outlive a's account")
	}
	fx.wantLikes("b after a's account was removed", fx.b.ref, recB, 1)
}
