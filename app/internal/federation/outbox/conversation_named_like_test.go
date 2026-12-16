// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// #1608, spec v1 §16.8 (migration 00131): the sender of a conversation Like
// of a post of this instance and its Undo under named (user-bound) shares,
// through the production dispatcher, resolver, member source and delivery
// worker against fake peers (namedFx, as boot wires the worker's
// per-recipient encryption hooks), and the exact association of a
// peer-wide Undo. Skips without AA_DB_PASSWORD.

package outbox_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/outbox"
)

// liker is a local user with an encryption key of their own, as a Like's
// author needs to seal it: its ref, name and public key.
func (f *namedFx) liker(prefix string) (int64, string, []byte) {
	f.t.Helper()
	ref, name := f.retrFx.user(prefix)
	return ref, name, seedSenderKeypair(f.t, context.Background(), f.pool, ref)
}

// sealedLikes is every envelope with id uri (a Like or its Undo by the
// author whose public key is senderPub) p received sealed, by the recipient
// its encryption block names, opened with that recipient's key; and the
// plaintext ones. (sealedTo opens a comment's verbs, by fx.ref, only.)
func (f *namedFx) sealedLikes(p *fakePeer, uri string, senderPub []byte) (map[string]map[string]json.RawMessage, []map[string]json.RawMessage) {
	f.t.Helper()
	sealed := map[string]map[string]json.RawMessage{}
	var plain []map[string]json.RawMessage
	for _, raw := range envelopes(p, uri) {
		if _, ok := raw["encryption"]; !ok {
			plain = append(plain, raw)
			continue
		}
		for _, k := range []string{federation.MemberAudience, federation.MemberObjectType} {
			if _, ok := raw[k]; ok {
				f.t.Fatalf("a sealed delivery of %s carries %s in clear", uri, k)
			}
		}
		b, _ := json.Marshal(raw)
		env, err := federation.Unmarshal(b)
		if err != nil || env.Encryption == nil {
			f.t.Fatalf("a sealed envelope does not parse: %v", err)
		}
		actor := strings.TrimSuffix(env.Encryption.RecipientKeyID, "#encryption-key")
		f.mu.Lock()
		priv := f.priv[actor]
		f.mu.Unlock()
		pt, err := federation.DecryptActivityPayload(env.Encryption.Ciphertext, env.Encryption.Nonce, priv, senderPub)
		if err != nil {
			f.t.Fatalf("the envelope sealed to %s does not open with its key: %v", actor, err)
		}
		m := map[string]json.RawMessage{}
		if err := json.Unmarshal(pt, &m); err != nil {
			f.t.Fatal(err)
		}
		if _, dup := sealed[actor]; dup {
			f.t.Fatalf("%s received %s twice", actor, uri)
		}
		sealed[actor] = m
	}
	return sealed, plain
}

// One Like and its Undo of a post with a peer-wide comment share and named
// shares for alice (comment) and bob (remix) of one peer, and a named view
// share for carol: one row per route, the peer-wide one in clear under the
// peer-wide share, each named one to exactly its own user under its own
// share, sealed to that user with its own share's aa:Share id and nothing
// of it in clear; carol gets nothing. The rows' tier stays public.
func TestNamedLike_EachNamedShareItsOwnSealedLikeAndUndo(t *testing.T) {
	f := newNamedFx(t)
	p := f.e2ePeer(bothProfiles)
	post := f.post(f.ref, true)
	wide := f.grant(f.ref, f.name, post, p, "comment")
	alice, bob, carol := f.user(p, "alice"), f.user(p, "bob"), f.user(p, "carol")
	ga := f.namedGrant(post, p, alice, "comment")
	gb := f.namedGrant(post, p, bob, "remix")
	f.namedGrant(post, p, carol, "view")
	f.deliverAll(2)
	liker, likerName, likerPub := f.liker("retr-liker")

	l := f.like(liker, likerName, post)
	u := f.activityID(f.unlike(liker, likerName, post, l.uri))
	for _, k := range []struct {
		what string
		id   uuid.UUID
		uri  string
	}{{"the Like", l.id, l.uri}, {"the Undo", u, f.uriOf(u)}} {
		rows := f.wantRecipients(k.what, k.id, p, "", alice, bob)
		if *rows[""].share != wide.id || *rows[alice].share != ga.id || *rows[bob].share != gb.id {
			t.Fatalf("%s: the rows' shares: %+v", k.what, rows)
		}
		f.deliverAll(3)
		for to, r := range f.rows(k.id, p) {
			if r.status != "sent" || r.sensitivity != "public" || r.encrypted != (to != "") {
				t.Fatalf("%s: the row to %q: %+v", k.what, to, r)
			}
		}
		sealed, plain := f.sealedLikes(p, k.uri, likerPub)
		if len(plain) != 1 || str(plain[0], federation.MemberAudience) != wide.activityURI {
			t.Fatalf("%s: the peer-wide delivery: %v", k.what, plain)
		}
		if len(sealed) != 2 {
			t.Fatalf("%s: %d sealed deliveries", k.what, len(sealed))
		}
		for actor, aud := range map[string]string{alice: ga.activityURI, bob: gb.activityURI} {
			if str(sealed[actor], federation.MemberAudience) != aud {
				t.Fatalf("%s sealed to %s: %v", k.what, actor, sealed[actor])
			}
		}
	}
}

// Each route waits for its own prerequisite and no other route's: bob's
// Like waits while bob's named aa:Share is queued although alice's and the
// peer-wide rows were sent, and goes once it is sent; bob's Undo waits
// while bob's Like row is queued although the other Undo rows go, and goes
// once bob's Like is sent.
func TestNamedLike_RoutesProceedIndependently(t *testing.T) {
	f := newNamedFx(t)
	p := f.e2ePeer(bothProfiles)
	post := f.post(f.ref, true)
	f.grant(f.ref, f.name, post, p, "comment")
	alice, bob := f.user(p, "alice"), f.user(p, "bob")
	f.namedGrant(post, p, alice, "comment")
	f.deliverAll(2)
	gb := f.namedGrant(post, p, bob, "comment")
	f.exec(`UPDATE federation_outbox SET next_attempt_at = now() + interval '1 hour' WHERE activity_id = $1`, gb.activity)
	liker, likerName, _ := f.liker("retr-liker")
	l := f.like(liker, likerName, post)
	f.wantRecipients("the Like", l.id, p, "", alice, bob)
	f.deliver()
	got := f.rows(l.id, p)
	if got[bob].status != "queued" || !strings.Contains(got[bob].lastErr, "the named grant's aa:Share is not yet delivered") ||
		got[alice].status != "sent" || got[""].status != "sent" {
		t.Fatalf("the Like while bob's aa:Share is queued: %+v", got)
	}
	f.deliverAll(3)
	if got := f.rows(l.id, p); got[bob].status != "sent" {
		t.Fatalf("bob's Like after bob's aa:Share: %+v", got[bob])
	}

	l2 := f.like(f.ref, f.name, post)
	f.exec(`UPDATE federation_outbox SET next_attempt_at = now() + interval '1 hour' WHERE id = $1`, f.rows(l2.id, p)[bob].id)
	f.deliver()
	u := f.activityID(f.unlike(f.ref, f.name, post, l2.uri))
	f.deliver()
	got = f.rows(u, p)
	if got[bob].status != "queued" || !strings.Contains(got[bob].lastErr, "the Like under this named grant is not yet delivered") ||
		got[alice].status != "sent" || got[""].status != "sent" {
		t.Fatalf("the Undo while bob's Like is queued: %+v", got)
	}
	f.deliverAll(3)
	if got := f.rows(u, p); got[bob].status != "sent" {
		t.Fatalf("bob's Undo after bob's Like: %+v", got[bob])
	}
}

// Not addressed under a named share: a share whose aa:Share went
// share-only (the post was not yet published when it was shared) never
// stands for an accepted snapshot, a named view share takes no Like, and a
// share naming a user of another origin is never addressed.
func TestNamedLike_ShareOnlyViewAndOtherOriginNotAddressed(t *testing.T) {
	f := newNamedFx(t)
	p := f.e2ePeer(bothProfiles)
	// Not yet published when it was shared: alice's aa:Share went
	// share-only; the post is published afterwards.
	shareOnly := f.post(f.ref, true)
	f.exec(`UPDATE posts SET state_id = (SELECT id FROM workflow_states WHERE domain = 'post' AND code <> 'published' ORDER BY code LIMIT 1)
		 WHERE id = $1`, shareOnly)
	alice := f.user(p, "alice")
	ga := f.namedGrant(shareOnly, p, alice, "comment")
	f.deliverAll(2)
	if f.shape(ga.activity, p) != "share-only" {
		t.Fatalf("alice's aa:Share: %q; want share-only", f.shape(ga.activity, p))
	}
	f.exec(`UPDATE posts SET state_id = (SELECT id FROM workflow_states WHERE domain = 'post' AND code = 'published') WHERE id = $1`, shareOnly)
	liker, likerName, _ := f.liker("retr-liker")
	if l := f.like(liker, likerName, shareOnly); f.outboxRows(l.id) != 0 {
		t.Fatalf("a Like under a share-only named grant: %d rows", f.outboxRows(l.id))
	}

	post := f.post(f.ref, true)
	f.namedGrant(post, p, f.user(p, "view"), "view")
	f.namedGrant(post, p, "https://elsewhere.example/users/zed", "comment")
	f.deliverAll(2)
	if l := f.like(liker, likerName, post); f.outboxRows(l.id) != 0 {
		t.Fatalf("a Like under a named view share or another origin's user: %d rows", f.outboxRows(l.id))
	}
}

// After alice's grant ends (revoked, expired) or is downgraded to view, a
// new Like is not routed to alice, a Like queued before is refused at send
// with nothing POSTed, and the Undo of the Like alice's grant was sent
// still goes under alice's original share, sealed to her. After her grant
// is revoked and replaced by a new grant of the same post, that Undo goes
// under the original grant only.
func TestNamedLike_UndoAfterTheGrantEnds(t *testing.T) {
	f := newNamedFx(t)
	for _, k := range []struct{ what, sql string }{
		{"revoked", `UPDATE federation_shares SET revoked_at = now() WHERE id = $1`},
		{"expired", `UPDATE federation_shares SET expires_at = now() - interval '1 second' WHERE id = $1`},
		{"downgraded to view", `UPDATE federation_shares SET scope = 'view' WHERE id = $1`},
	} {
		p := f.e2ePeer(bothProfiles)
		post := f.post(f.ref, true)
		alice := f.user(p, "alice")
		ga := f.namedGrant(post, p, alice, "comment")
		f.deliverAll(2)
		liker, likerName, likerPub := f.liker("retr-liker")
		l := f.like(liker, likerName, post)
		f.deliverAll(2)
		other, otherName, _ := f.liker("retr-other")
		queued := f.recordLike(other, otherName, post)
		f.drain()
		f.wantRecipients(k.what+": the Like before", queued.id, p, alice)
		f.exec(k.sql, ga.id)
		f.deliverAll(2)
		if r := f.rows(queued.id, p)[alice]; r.status == "sent" || r.status == "queued" || len(envelopes(p, queued.uri)) != 0 {
			t.Fatalf("%s: the Like queued before: %+v", k.what, r)
		}
		third, thirdName, _ := f.liker("retr-third")
		if after := f.like(third, thirdName, post); f.outboxRows(after.id) != 0 {
			t.Fatalf("%s: a Like after the grant ended: %d rows", k.what, f.outboxRows(after.id))
		}
		u := f.activityID(f.unlike(liker, likerName, post, l.uri))
		rows := f.wantRecipients(k.what+": the Undo", u, p, alice)
		if *rows[alice].share != ga.id {
			t.Fatalf("%s: the Undo under %v, want %v", k.what, *rows[alice].share, ga.id)
		}
		f.deliverAll(2)
		sealed, _ := f.sealedLikes(p, f.uriOf(u), likerPub)
		if f.rows(u, p)[alice].status != "sent" || str(sealed[alice], federation.MemberAudience) != ga.activityURI {
			t.Fatalf("%s: the Undo to alice: %+v %v", k.what, f.rows(u, p)[alice], sealed[alice])
		}
	}

	p := f.e2ePeer(bothProfiles)
	post := f.post(f.ref, true)
	alice := f.user(p, "alice")
	ga := f.namedGrant(post, p, alice, "comment")
	f.deliverAll(2)
	liker, likerName, _ := f.liker("retr-liker")
	l := f.like(liker, likerName, post)
	f.deliverAll(2)
	f.exec(`UPDATE federation_shares SET revoked_at = now() WHERE id = $1`, ga.id)
	ga2 := f.namedGrant(post, p, alice, "comment")
	f.deliverAll(2)
	u := f.activityID(f.unlike(liker, likerName, post, l.uri))
	if f.outboxRows(u) != 1 || f.rowsUnder(u, p, alice, ga.id) != 1 || f.rowsUnder(u, p, alice, ga2.id) != 0 {
		t.Fatalf("the Undo after alice's grant was replaced: %d rows", f.outboxRows(u))
	}
}

// A named Like or Undo is sealed to its user or not sent: on a peer that
// no longer supports e2e (a single row) and for a user whose key the
// worker cannot read (in a batch with the peer-wide row and another user's
// row), the row is refused for good with nothing POSTed for it, its tier
// still public; the other routes are unchanged.
func TestNamedLike_NeverInPlaintext(t *testing.T) {
	f := newNamedFx(t)
	post := f.post(f.ref, true)

	solo := f.e2ePeer(bothProfiles)
	fred := f.user(solo, "fred")
	f.namedGrant(post, solo, fred, "comment")
	f.deliverAll(2)
	liker, likerName, _ := f.liker("retr-liker")
	l := f.like(liker, likerName, post)
	f.deliverAll(2)
	if r := f.rows(l.id, solo)[fred]; r.status != "sent" || !r.encrypted {
		t.Fatalf("fred's Like: %+v", r)
	}
	f.mu.Lock()
	f.e2e[solo.id] = false
	f.mu.Unlock()
	u := f.activityID(f.unlike(liker, likerName, post, l.uri))
	f.deliverAll(2)
	if r := f.rows(u, solo)[fred]; r.status != "refused" || r.refused != string(outbox.RefuseReasonEncryptionRequiredButUnavailable) || r.sensitivity != "public" {
		t.Fatalf("a named Undo to a peer without e2e: %+v", r)
	}
	if n := len(envelopes(solo, f.uriOf(u))); n != 0 {
		t.Fatalf("the peer without e2e received the named Undo %d times", n)
	}

	p := f.e2ePeer(bothProfiles)
	f.grant(f.ref, f.name, post, p, "comment")
	alice, bob := f.user(p, "alice"), f.user(p, "bob")
	f.namedGrant(post, p, alice, "comment")
	f.namedGrant(post, p, bob, "comment")
	f.deliverAll(2)
	f.dropKey(bob)
	other, otherName, otherPub := f.liker("retr-other")
	l2 := f.like(other, otherName, post)
	f.deliverAll(2)
	rows := f.rows(l2.id, p)
	if rows[bob].status != "refused" || rows[bob].refused != string(outbox.RefuseReasonEncryptionRequiredButUnavailable) ||
		rows[alice].status != "sent" || rows[""].status != "sent" || rows[""].encrypted {
		t.Fatalf("a named Like with bob's key unreadable: %+v", rows)
	}
	sealed, plain := f.sealedLikes(p, l2.uri, otherPub)
	if len(sealed) != 1 || sealed[alice] == nil || len(plain) != 1 {
		t.Fatalf("a named Like with bob's key unreadable: %d sealed, %d clear", len(sealed), len(plain))
	}
}

// A peer-wide Undo waits for its Like's row under exactly its own grant:
// with one Like routed to one peer under two peer-wide grants (the second
// route as 00124 allows), the first grant's Like sent and the second's
// held, the first Undo goes and the second waits, although both are
// addressed to the peer as a whole, then goes once that Like is sent. A
// route queued before 00124 and never linked waits for the Like's one
// unlinked row; with a second unlinked route of the same Like to the peer,
// both Undo rows are refused and nothing is sent.
func TestPeerWideLikeUndo_ExactAssociation(t *testing.T) {
	f := newNamedFx(t)
	p := f.e2ePeer(bothProfiles)
	post := f.post(f.ref, true)
	w1 := f.grant(f.ref, f.name, post, p, "comment")
	other, otherName := f.retrFx.user("retr-wide2")
	w2 := f.grant(other, otherName, post, p, "comment")
	f.deliverAll(2)
	liker, likerName, _ := f.liker("retr-liker")
	l := f.like(liker, likerName, post)
	f.wideRow(l.id, p, w1.id)
	second := f.addWideRoute(l.id, p, w2)
	f.deliver()
	if a, b := f.wideRow(l.id, p, w1.id), f.wideRow(l.id, p, w2.id); a.status != "sent" || b.status != "queued" {
		t.Fatalf("the two Like rows: %+v %+v", a, b)
	}
	u := f.activityID(f.unlike(liker, likerName, post, l.uri))
	if n := f.outboxRows(u); n != 2 {
		t.Fatalf("the Undo: %d rows; want one per grant", n)
	}
	f.deliver()
	r1, r2 := f.wideRow(u, p, w1.id), f.wideRow(u, p, w2.id)
	if r1.status != "sent" || r2.status != "queued" || !strings.Contains(r2.lastErr, "the Like under this grant is not yet delivered") {
		t.Fatalf("the Undo while the second grant's Like is queued: %+v %+v", r1, r2)
	}
	f.exec(`UPDATE federation_outbox SET next_attempt_at = now() WHERE id = $1`, second)
	f.deliverAll(3)
	if r := f.wideRow(u, p, w2.id); r.status != "sent" {
		t.Fatalf("the second grant's Undo after its Like: %+v", r)
	}

	// The legacy shape: the Like's route and row unlinked.
	l2 := f.recordLike(f.ref, f.name, post)
	f.drain()
	f.exec(`UPDATE federation_conversation_deliveries SET outbox_id = NULL WHERE activity_id = $1`, l2.id)
	f.exec(`UPDATE federation_outbox SET conversation_share_id = NULL, next_attempt_at = now() + interval '1 hour'
		 WHERE activity_id = $1 AND peer_id = $2`, l2.id, p.id)
	u2 := f.activityID(f.unlike(f.ref, f.name, post, l2.uri))
	f.deliver()
	if r := f.wideRow(u2, p, w1.id); r.status != "queued" || !strings.Contains(r.lastErr, "the Like under this grant is not yet delivered") {
		t.Fatalf("the Undo while the unlinked Like is queued: %+v", r)
	}
	f.deliverAll(3)
	if r := f.wideRow(u2, p, w1.id); r.status != "sent" {
		t.Fatalf("the Undo after the unlinked Like: %+v", r)
	}

	third, thirdName, _ := f.liker("retr-third")
	l3 := f.like(third, thirdName, post)
	f.deliverAll(2)
	f.exec(`UPDATE federation_conversation_deliveries SET outbox_id = NULL WHERE activity_id = $1`, l3.id)
	f.exec(`UPDATE federation_outbox SET conversation_share_id = NULL WHERE activity_id = $1 AND peer_id = $2`, l3.id, p.id)
	f.exec(`INSERT INTO federation_conversation_deliveries (activity_id, peer_id, share_id, audience_activity_uri)
		 VALUES ($1, $2, $3, $4)`, l3.id, p.id, w2.id, w2.activityURI)
	u3 := f.activityID(f.unlike(third, thirdName, post, l3.uri))
	if n := f.outboxRows(u3); n != 2 {
		t.Fatalf("the Undo with two unlinked routes: %d rows", n)
	}
	f.deliverAll(3)
	for _, g := range []share{w1, w2} {
		if r := f.wideRow(u3, p, g.id); r.status == "sent" || r.status == "queued" || !strings.Contains(r.lastErr, "several unlinked routes") {
			t.Fatalf("the Undo under %s with two unlinked routes: %+v", g.id, r)
		}
	}
	if n := len(envelopes(p, f.uriOf(u3))); n != 0 {
		t.Fatalf("the peer received the ambiguous Undo %d times", n)
	}
}
