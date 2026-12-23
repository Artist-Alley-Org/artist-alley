// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// #1608, spec v1 §16.8: the sender of a conversation Like (a Like by a user
// of this instance of a post of this instance) and of its Undo, through the
// production dispatcher, resolver and delivery worker against fake peers
// (retrFx). Skips without AA_DB_PASSWORD.

package outbox_test

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/google/uuid"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/activities/emit"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/outbox"
)

// conversationMembersFor is the production member source over the
// fixture's database.
func conversationMembersFor(f *retrFx) outbox.ConversationMembersFunc {
	return outbox.ConversationSource{Pool: f.pool, Sensitivity: f.tier}.Members
}

type localLike struct {
	id     uuid.UUID
	uri    string
	likeID uuid.UUID
}

// recordLike records liker's Like of post as social LikePost does: the
// likes row, then the Like bound to it (federation.LocalLikeIDKey), in one
// transaction. It does not dispatch.
func (f *retrFx) recordLike(liker int64, likerName string, post uuid.UUID) localLike {
	f.t.Helper()
	ctx := context.Background()
	tx, err := f.pool.Begin(ctx)
	if err != nil {
		f.t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var l localLike
	if err := tx.QueryRow(ctx, `INSERT INTO likes (target_kind, target_id, user_ref) VALUES ('post', $1, $2) RETURNING id`,
		post, liker).Scan(&l.likeID); err != nil {
		f.t.Fatal(err)
	}
	em := emit.Like(emit.ActorContext{UserRef: liker, Username: likerName, BaseURL: dispatcherTestBase},
		emit.PostRef{ID: post.String(), Title: "Harbour", AuthorUserRef: f.ref})
	em.Activity.Payload[federation.LocalLikeIDKey] = l.likeID.String()
	rec, err := f.w.RecordActivity(ctx, tx, em.Activity)
	if err != nil {
		f.t.Fatal(err)
	}
	l.id, l.uri = rec.ID, em.Activity.ActivityURI
	if err := tx.Commit(ctx); err != nil {
		f.t.Fatal(err)
	}
	f.t.Cleanup(func() { _, _ = f.pool.Exec(context.Background(), `DELETE FROM likes WHERE id = $1`, l.likeID) })
	return l
}

// like records liker's Like of post and dispatches it.
func (f *retrFx) like(liker int64, likerName string, post uuid.UUID) localLike {
	f.t.Helper()
	l := f.recordLike(liker, likerName, post)
	f.drain()
	return l
}

// unlike records liker's Undo of the Like named likeURI (recordUnlike)
// and dispatches it.
func (f *retrFx) unlike(liker int64, likerName string, post uuid.UUID, likeURI string) string {
	f.t.Helper()
	undo := f.recordUnlike(liker, likerName, post, likeURI)
	f.drain()
	return undo
}

// recordUnlike records liker's Undo of the Like named likeURI as social
// UnlikePost does: the likes row removed and the Undo in one transaction.
// It does not dispatch.
func (f *retrFx) recordUnlike(liker int64, likerName string, post uuid.UUID, likeURI string) string {
	f.t.Helper()
	ctx := context.Background()
	tx, err := f.pool.Begin(ctx)
	if err != nil {
		f.t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `DELETE FROM likes WHERE target_kind = 'post' AND target_id = $1 AND user_ref = $2`, post, liker); err != nil {
		f.t.Fatal(err)
	}
	em := emit.UndoLike(emit.ActorContext{UserRef: liker, Username: likerName, BaseURL: dispatcherTestBase}, likeURI, emit.PostRef{ID: post.String()})
	if _, err := f.w.RecordActivity(ctx, tx, em.Activity); err != nil {
		f.t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		f.t.Fatal(err)
	}
	return em.Activity.ActivityURI
}

// envelopes is every envelope p received with id activityURI, in order.
func envelopes(p *fakePeer, activityURI string) []map[string]json.RawMessage {
	var out []map[string]json.RawMessage
	for _, env := range p.received() {
		if envID(env) == activityURI {
			out = append(out, env)
		}
	}
	return out
}

func str(env map[string]json.RawMessage, k string) string {
	var s string
	_ = json.Unmarshal(env[k], &s)
	return s
}

// wantWire checks a conversation Like or Undo as received: its type,
// actor, object and aa:audience, object_type "Like" on an Undo, and no
// local record member on the wire.
func (f *retrFx) wantWire(env map[string]json.RawMessage, typ, actor, object, audience string) {
	f.t.Helper()
	if str(env, "type") != typ || str(env, "actor") != actor || str(env, "object") != object || str(env, federation.MemberAudience) != audience {
		f.t.Fatalf("%s on the wire: type %q actor %q object %q audience %q; want %s %s %s", typ, str(env, "type"), str(env, "actor"),
			str(env, "object"), str(env, federation.MemberAudience), actor, object, audience)
	}
	if typ == "Undo" && str(env, federation.MemberObjectType) != federation.UndoObjectTypeLike {
		f.t.Fatalf("an Undo without object_type Like: %v", env)
	}
	for _, k := range []string{federation.LocalLikeIDKey, "post_title", "target_post_id", "target_type", federation.MemberContent} {
		if _, ok := env[k]; ok {
			f.t.Fatalf("%s carries the local member %s", typ, k)
		}
	}
}

func (f *retrFx) outboxRows(activity uuid.UUID) int {
	f.t.Helper()
	var n int
	if err := f.pool.QueryRow(context.Background(), `SELECT count(*) FROM federation_outbox WHERE activity_id = $1`, activity).Scan(&n); err != nil {
		f.t.Fatal(err)
	}
	return n
}

func (f *retrFx) activityID(uri string) uuid.UUID {
	f.t.Helper()
	var id uuid.UUID
	if err := f.pool.QueryRow(context.Background(), `SELECT id FROM activities WHERE activity_uri = $1`, uri).Scan(&id); err != nil {
		f.t.Fatal(err)
	}
	return id
}

// A Like of a post of this instance goes, under the earliest live
// peer-wide comment-or-higher share whose snapshot the peer acknowledged,
// to each peer with both profiles, as a Like of the post itself carrying
// that share's aa:Share id; a peer without the profile gets nothing. Its Undo
// names the Like, with object_type Like and the same aa:audience, to
// exactly the peer that got the Like. No local record member reaches the
// wire.
func TestConversationLike_LikeAndUndoUnderTheShare(t *testing.T) {
	f := newRetrFx(t)
	p := f.peer(bothProfiles)
	q := f.peer([]string{federation.ProfileShareLifecycle1})
	post := f.post(f.ref, true)
	g := f.grant(f.ref, f.name, post, p, "comment")
	f.grant(f.ref, f.name, post, q, "comment")
	f.deliver()
	liker, likerName := f.user("retr-liker")
	actor := dispatcherTestBase + "/users/" + likerName
	l := f.like(liker, likerName, post)
	f.deliver()
	got := envelopes(p, l.uri)
	if len(got) != 1 {
		t.Fatalf("the peer received the Like %d times", len(got))
	}
	f.wantWire(got[0], "Like", actor, postURI(post), g.activityURI)
	if f.status(l.id, p) != "sent" || len(envelopes(q, l.uri)) != 0 || f.outboxRows(l.id) != 1 {
		t.Fatalf("the Like: row %s to p, %d to q, %d rows", f.status(l.id, p), len(envelopes(q, l.uri)), f.outboxRows(l.id))
	}
	undo := f.unlike(liker, likerName, post, l.uri)
	f.deliver()
	got = envelopes(p, undo)
	if len(got) != 1 {
		t.Fatalf("the peer received the Undo %d times", len(got))
	}
	f.wantWire(got[0], "Undo", actor, l.uri, g.activityURI)
	if u := f.activityID(undo); f.status(u, p) != "sent" || f.outboxRows(u) != 1 || len(envelopes(q, undo)) != 0 {
		t.Fatalf("the Undo: row %s, %d rows", f.status(u, p), f.outboxRows(u))
	}
}

// A Like is not addressed under a view share, a share bound to one user,
// or for a post that is not public; nor when its like was withdrawn before
// it was dispatched, and then its Undo goes nowhere either. An Undo naming
// another actor's Like goes nowhere.
func TestConversationLike_NotAddressed(t *testing.T) {
	f := newRetrFx(t)
	p := f.peer(bothProfiles)
	liker, likerName := f.user("retr-liker")
	viewPost := f.post(f.ref, true)
	f.grant(f.ref, f.name, viewPost, p, "view")
	privatePost := f.post(f.ref, true)
	f.grant(f.ref, f.name, privatePost, p, "comment")
	f.exec(`UPDATE posts SET visibility = 'private' WHERE id = $1`, privatePost)
	boundPost := f.post(f.ref, true)
	bg := f.grant(f.ref, f.name, boundPost, p, "comment")
	f.exec(`UPDATE federation_shares SET target_user_url = 'https://retr-peer.example/users/one' WHERE id = $1`, bg.id)
	f.deliver()
	for what, post := range map[string]uuid.UUID{"a view share": viewPost, "a post that is not public": privatePost, "a share bound to one user": boundPost} {
		l := f.like(liker, likerName, post)
		if n := f.outboxRows(l.id); n != 0 {
			t.Fatalf("%s: the Like was queued to %d peers", what, n)
		}
	}
	// Withdrawn before dispatch.
	post := f.post(f.ref, true)
	f.grant(f.ref, f.name, post, p, "comment")
	f.deliver()
	l := f.recordLike(liker, likerName, post)
	undo := f.unlike(liker, likerName, post, l.uri)
	if f.outboxRows(l.id) != 0 || f.outboxRows(f.activityID(undo)) != 0 {
		t.Fatal("a Like withdrawn before dispatch, or its Undo, was queued")
	}
	// Another actor's Undo of a Like that was sent.
	sent := f.like(liker, likerName, post)
	f.deliver()
	if f.status(sent.id, p) != "sent" {
		t.Fatalf("the Like is %s", f.status(sent.id, p))
	}
	other, otherName := f.user("retr-other")
	forged := f.unlike(other, otherName, post, sent.uri)
	if n := f.outboxRows(f.activityID(forged)); n != 0 {
		t.Fatalf("another actor's Undo of the Like was queued to %d peers", n)
	}
}

// The Undo follows its Like only: it waits, without counting an attempt,
// while the Like is still being delivered and goes once the Like is
// acknowledged; it goes under the Like's own grant after that grant was
// downgraded, or revoked and replaced by a successor, never under the
// successor and never to a peer the Like did not reach; and the Undo of a
// Like the peer refused is refused. The Like's id, actor, object and
// audience are the same on every attempt.
func TestConversationLike_UndoFollowsItsLikeOnly(t *testing.T) {
	f := newRetrFx(t)
	p := f.peer(bothProfiles)
	post := f.post(f.ref, true)
	g := f.grant(f.ref, f.name, post, p, "comment")
	f.deliver()
	liker, likerName := f.user("retr-liker")
	actor := dispatcherTestBase + "/users/" + likerName
	likeAnswer := http.StatusServiceUnavailable
	p.answerAll(func(env map[string]json.RawMessage) int {
		if str(env, "type") == "Like" {
			return likeAnswer
		}
		return http.StatusAccepted
	})
	l := f.like(liker, likerName, post)
	f.deliver()
	undo := f.unlike(liker, likerName, post, l.uri)
	f.deliver()
	u := f.activityID(undo)
	if f.status(u, p) != "queued" || len(envelopes(p, undo)) != 0 {
		t.Fatalf("the Undo while its Like is in flight: %s, sent %d", f.status(u, p), len(envelopes(p, undo)))
	}
	var attempts int
	if err := f.pool.QueryRow(context.Background(), `SELECT attempts FROM federation_outbox WHERE activity_id = $1`, u).Scan(&attempts); err != nil || attempts != 0 {
		t.Fatalf("the waiting Undo counted %d attempts (%v)", attempts, err)
	}
	likeAnswer = http.StatusAccepted
	f.due()
	f.deliver()
	f.due()
	f.deliver()
	tries := envelopes(p, l.uri)
	if len(tries) != 2 || f.status(l.id, p) != "sent" || f.status(u, p) != "sent" {
		t.Fatalf("after the Like was acknowledged: %d Like attempts, Like %s, Undo %s", len(tries), f.status(l.id, p), f.status(u, p))
	}
	for _, env := range tries {
		f.wantWire(env, "Like", actor, postURI(post), g.activityURI)
	}

	// A downgraded grant, then a revoked one with a successor and a peer
	// that got its share after the Like: the Undo goes under the original
	// grant to the original peer only.
	l2 := f.like(liker, likerName, post)
	f.deliver()
	f.exec(`UPDATE federation_shares SET scope = 'view' WHERE id = $1`, g.id)
	undo2 := f.unlike(liker, likerName, post, l2.uri)
	f.deliver()
	if got := envelopes(p, undo2); len(got) != 1 {
		t.Fatalf("the Undo under the downgraded grant was sent %d times", len(got))
	} else {
		f.wantWire(got[0], "Undo", actor, l2.uri, g.activityURI)
	}
	f.exec(`UPDATE federation_shares SET scope = 'comment' WHERE id = $1`, g.id)
	l3 := f.like(liker, likerName, post)
	f.deliver()
	f.exec(`UPDATE federation_shares SET revoked_at = now() WHERE id = $1`, g.id)
	successor := f.grant(f.ref, f.name, post, p, "comment")
	late := f.peer(bothProfiles)
	f.grant(f.ref, f.name, post, late, "comment")
	f.deliver()
	undo3 := f.unlike(liker, likerName, post, l3.uri)
	f.deliver()
	got := envelopes(p, undo3)
	if len(got) != 1 || len(envelopes(late, undo3)) != 0 {
		t.Fatalf("the Undo after the revoke: %d to the peer, %d to the late peer", len(got), len(envelopes(late, undo3)))
	}
	f.wantWire(got[0], "Undo", actor, l3.uri, g.activityURI)
	if str(got[0], federation.MemberAudience) == successor.activityURI {
		t.Fatal("the Undo went under the successor grant")
	}

	// A Like the peer refused: its Undo is refused, never sent.
	post2 := f.post(f.ref, true)
	f.grant(f.ref, f.name, post2, p, "comment")
	f.deliver()
	likeAnswer = http.StatusUnprocessableEntity
	l4 := f.like(liker, likerName, post2)
	f.deliver()
	undo4 := f.unlike(liker, likerName, post2, l4.uri)
	f.deliver()
	if u4 := f.activityID(undo4); f.status(l4.id, p) != "failed" || f.status(u4, p) != "failed" || len(envelopes(p, undo4)) != 0 {
		t.Fatalf("a refused Like %s, its Undo %s, sent %d", f.status(l4.id, p), f.status(u4, p), len(envelopes(p, undo4)))
	}
}

// The owner-directed Like (a Like of a received post, with target_uri)
// keeps its v1 shape: the conversation member source leaves it unchanged.
func TestConversationLike_OwnerDirectedLikeUnchanged(t *testing.T) {
	f := newRetrFx(t)
	payload := []byte(`{"post_title":"x","target_uri":"https://other.example/posts/` + uuid.NewString() + `","target_peer_id":"` + uuid.NewString() + `"}`)
	got, err := conversationMembersFor(f)(context.Background(), uuid.New(), uuid.New(), uuid.UUID{}, "", federation.ActivityLike, "post", "https://other.example/posts/x", payload)
	if err != nil || string(got) != string(payload) {
		t.Fatalf("the owner-directed Like changed: %s %v", got, err)
	}
	local := []byte(`{"post_title":"x","like_id":"` + uuid.NewString() + `"}`)
	if _, err := conversationMembersFor(f)(context.Background(), uuid.New(), uuid.New(), uuid.UUID{}, "", federation.ActivityLike, "post", postURI(uuid.New()), local); err == nil {
		t.Fatal("a Like of a post of this instance with no route was built")
	}
}

// §16.8 Sender prerequisite: a Like routed under a share whose aa:Share
// has not been recorded sent to the peer waits, without counting an
// attempt, and goes once that aa:Share is acknowledged.
func TestConversationLike_WaitsForTheGrantsShare(t *testing.T) {
	f := newRetrFx(t)
	p := f.peer(bothProfiles)
	shareAnswer := http.StatusServiceUnavailable
	p.answerAll(func(env map[string]json.RawMessage) int {
		if str(env, "type") == string(federation.ActivityAAShare) {
			return shareAnswer
		}
		return http.StatusAccepted
	})
	post := f.post(f.ref, true)
	g := f.grant(f.ref, f.name, post, p, "comment")
	f.deliver()
	liker, likerName := f.user("retr-liker")
	l := f.like(liker, likerName, post)
	f.deliver()
	if f.status(l.id, p) != "queued" || len(envelopes(p, l.uri)) != 0 {
		t.Fatalf("the Like before its grant's aa:Share was delivered: %s, sent %d", f.status(l.id, p), len(envelopes(p, l.uri)))
	}
	shareAnswer = http.StatusAccepted
	f.due()
	f.deliver()
	f.due()
	f.deliver()
	if f.status(g.activity, p) != "sent" || f.status(l.id, p) != "sent" || len(envelopes(p, l.uri)) != 1 {
		t.Fatalf("after the aa:Share was acknowledged: share %s, Like %s, sent %d", f.status(g.activity, p), f.status(l.id, p), len(envelopes(p, l.uri)))
	}
}

// attempts is the attempt count of activity's outbox row to p.
func (f *retrFx) attempts(activity uuid.UUID, p *fakePeer) int {
	f.t.Helper()
	var n int
	if err := f.pool.QueryRow(context.Background(), `SELECT attempts FROM federation_outbox WHERE activity_id = $1 AND peer_id = $2`,
		activity, p.id).Scan(&n); err != nil {
		f.t.Fatal(err)
	}
	return n
}

// §16.8: a peer applies a Like only against a snapshot of the post it
// accepted under exactly that association. A grant whose aa:Share was
// acknowledged share-only (comments off when it was shared) carries no
// snapshot: a Like under it is not addressed, and nothing is sent however
// often the user likes the post. Once a revision carries the snapshot
// under that grant (comments still off), a Like is addressed while that
// revision is being retried and waits, without counting an attempt, until
// the revision is acknowledged, then goes under that grant; to a peer that
// refused the revision, or whose revision is unconfirmed (answered 503)
// and no longer retried (the test ends its row as exhausted retries do),
// it is refused, never sent.
func TestConversationLike_ShareOnlyGrantNeedsASnapshot(t *testing.T) {
	f := newRetrFx(t)
	answer := map[*fakePeer]int{}
	p, q, w := f.peer(bothProfiles), f.peer(bothProfiles), f.peer(bothProfiles)
	for _, x := range []*fakePeer{p, q, w} {
		x := x
		answer[x] = http.StatusServiceUnavailable
		x.answerAll(func(env map[string]json.RawMessage) int {
			if str(env, "type") == string(federation.ActivityUpdate) {
				return answer[x]
			}
			return http.StatusAccepted
		})
	}
	post := f.post(f.ref, false)
	gp, gq, gw := f.grant(f.ref, f.name, post, p, "comment"), f.grant(f.ref, f.name, post, q, "comment"), f.grant(f.ref, f.name, post, w, "comment")
	f.deliver()
	for _, x := range []struct {
		g share
		p *fakePeer
	}{{gp, p}, {gq, q}, {gw, w}} {
		if f.status(x.g.activity, x.p) != "sent" || f.shape(x.g.activity, x.p) != "share-only" {
			t.Fatalf("the grant's aa:Share: %s, %q; want sent share-only", f.status(x.g.activity, x.p), f.shape(x.g.activity, x.p))
		}
	}
	liker, likerName := f.user("retr-liker")
	actor := dispatcherTestBase + "/users/" + likerName
	for i := 0; i < 2; i++ {
		l := f.like(liker, likerName, post)
		f.deliver()
		if n := f.outboxRows(l.id); n != 0 || len(envelopes(p, l.uri))+len(envelopes(q, l.uri))+len(envelopes(w, l.uri)) != 0 {
			t.Fatalf("like %d under a share-only grant: queued to %d peers", i, n)
		}
		if u := f.activityID(f.unlike(liker, likerName, post, l.uri)); f.outboxRows(u) != 0 {
			t.Fatalf("the Undo of a Like that was never addressed was queued to %d peers", f.outboxRows(u))
		}
	}

	// A revision carries the snapshot under every grant; every peer first
	// answers 503, so it is being retried.
	rev := f.revise(post, "Harbour at night")
	f.deliver()
	for _, x := range []*fakePeer{p, q, w} {
		if rec, delivered, n := f.evidence(rev, x); !rec || delivered || n != 1 || f.status(rev, x) != "queued" {
			t.Fatalf("the revision: evidence %v %v %d, row %s; want in flight", rec, delivered, n, f.status(rev, x))
		}
	}
	l := f.like(liker, likerName, post)
	f.deliver()
	for _, x := range []*fakePeer{p, q, w} {
		if f.status(l.id, x) != "queued" || f.attempts(l.id, x) != 0 || len(envelopes(x, l.uri)) != 0 {
			t.Fatalf("the Like while the snapshot is in flight: %s, %d attempts, sent %d", f.status(l.id, x), f.attempts(l.id, x), len(envelopes(x, l.uri)))
		}
	}
	answer[p], answer[q] = http.StatusAccepted, http.StatusBadRequest
	f.exec(`UPDATE federation_outbox SET status = 'failed' WHERE activity_id = $1 AND peer_id = $2`, rev, w.id)
	f.due()
	f.deliver()
	f.due()
	f.deliver()
	if _, delivered, _ := f.evidence(rev, p); !delivered || f.status(rev, p) != "sent" {
		t.Fatalf("the revision to p: delivered %v, row %s", delivered, f.status(rev, p))
	}
	got := envelopes(p, l.uri)
	if len(got) != 1 || f.status(l.id, p) != "sent" {
		t.Fatalf("the Like after the snapshot was acknowledged: %s, sent %d", f.status(l.id, p), len(got))
	}
	f.wantWire(got[0], "Like", actor, postURI(post), gp.activityURI)
	if f.status(rev, q) != "failed" || f.status(l.id, q) != "failed" || len(envelopes(q, l.uri)) != 0 {
		t.Fatalf("to the peer that refused the snapshot: revision %s, Like %s, sent %d", f.status(rev, q), f.status(l.id, q), len(envelopes(q, l.uri)))
	}
	if rec, delivered, n := f.evidence(rev, w); !rec || delivered || n != 1 || f.status(rev, w) != "failed" ||
		f.status(l.id, w) != "failed" || len(envelopes(w, l.uri)) != 0 {
		t.Fatalf("to the peer that left the snapshot unconfirmed: evidence %v %v %d, revision %s, Like %s, sent %d",
			rec, delivered, n, f.status(rev, w), f.status(l.id, w), len(envelopes(w, l.uri)))
	}
}

// A grant whose bootstrap snapshot was acknowledged keeps carrying Likes
// after comments are turned off on the post (the target decision for a
// Like does not need them).
func TestConversationLike_ConfirmedSnapshotThenCommentsOff(t *testing.T) {
	f := newRetrFx(t)
	p := f.peer(bothProfiles)
	post := f.post(f.ref, true)
	g := f.grant(f.ref, f.name, post, p, "comment")
	f.deliver()
	if rec, delivered, _ := f.evidence(g.activity, p); !rec || !delivered {
		t.Fatalf("the bootstrap snapshot: recorded %v, delivered %v", rec, delivered)
	}
	f.exec(`UPDATE posts SET comments_enabled = FALSE WHERE id = $1`, post)
	liker, likerName := f.user("retr-liker")
	l := f.like(liker, likerName, post)
	f.deliver()
	got := envelopes(p, l.uri)
	if len(got) != 1 || f.status(l.id, p) != "sent" {
		t.Fatalf("the Like after comments were turned off: %s, sent %d", f.status(l.id, p), len(got))
	}
	f.wantWire(got[0], "Like", dispatcherTestBase+"/users/"+likerName, postURI(post), g.activityURI)
}

// A Like is addressed only while the exact like row it is bound to is
// still its actor's like of the post: like, unlike and like again before
// dispatch gives a first Like whose row is gone (and a later row of the
// same actor and post does not qualify it), so it and its Undo go
// nowhere, and the replacement Like goes, bound to the new row.
func TestConversationLike_StaleLikeNotQualifiedByItsReplacement(t *testing.T) {
	f := newRetrFx(t)
	p := f.peer(bothProfiles)
	post := f.post(f.ref, true)
	g := f.grant(f.ref, f.name, post, p, "comment")
	f.deliver()
	liker, likerName := f.user("retr-liker")
	stale := f.recordLike(liker, likerName, post)
	undo := f.recordUnlike(liker, likerName, post, stale.uri)
	fresh := f.recordLike(liker, likerName, post)
	if fresh.likeID == stale.likeID {
		t.Fatal("the replacement like reused the row")
	}
	f.drain()
	f.deliver()
	if f.outboxRows(stale.id) != 0 || f.outboxRows(f.activityID(undo)) != 0 || len(envelopes(p, stale.uri)) != 0 {
		t.Fatalf("the stale Like (%d rows) or its Undo (%d rows) was addressed", f.outboxRows(stale.id), f.outboxRows(f.activityID(undo)))
	}
	got := envelopes(p, fresh.uri)
	if f.outboxRows(fresh.id) != 1 || len(got) != 1 || f.status(fresh.id, p) != "sent" {
		t.Fatalf("the replacement Like: %d rows, %s, sent %d", f.outboxRows(fresh.id), f.status(fresh.id, p), len(got))
	}
	f.wantWire(got[0], "Like", dispatcherTestBase+"/users/"+likerName, postURI(post), g.activityURI)
}

// The wire projection of a routed Like of a post of this instance fails
// closed on the real delivery route: when the built aa:audience does not
// reach it (here a member source that drops it), the Like is refused and
// nothing is sent.
func TestConversationLike_MissingAudienceIsNeverSent(t *testing.T) {
	f := newRetrFx(t)
	p := f.peer(bothProfiles)
	post := f.post(f.ref, true)
	f.grant(f.ref, f.name, post, p, "comment")
	f.deliver()
	src := conversationMembersFor(f)
	f.worker.SetConversationMembers(func(ctx context.Context, activityID, peerID, outboxID uuid.UUID, recipient string, typ federation.ActivityType, kind, object string, payload []byte) ([]byte, error) {
		out, err := src(ctx, activityID, peerID, outboxID, recipient, typ, kind, object, payload)
		if err != nil || typ != federation.ActivityLike {
			return out, err
		}
		local := map[string]json.RawMessage{}
		if err := json.Unmarshal(out, &local); err != nil {
			return nil, err
		}
		delete(local, federation.MemberAudience)
		return json.Marshal(local)
	})
	liker, likerName := f.user("retr-liker")
	l := f.like(liker, likerName, post)
	f.deliver()
	if f.outboxRows(l.id) != 1 || f.status(l.id, p) != "failed" || len(envelopes(p, l.uri)) != 0 {
		t.Fatalf("a routed Like without its aa:audience: %d rows, %s, sent %d", f.outboxRows(l.id), f.status(l.id, p), len(envelopes(p, l.uri)))
	}
}

// A Like recorded before its grant's aa:Share was first attempted is
// addressed (that first attempt decides whether the aa:Share carries the
// snapshot) and waits for it: it goes once the aa:Share carried the
// snapshot and was acknowledged, and is refused, never sent, when the
// aa:Share went share-only (comments off).
func TestConversationLike_BeforeTheGrantsFirstAttempt(t *testing.T) {
	f := newRetrFx(t)
	p := f.peer(bothProfiles)
	liker, likerName := f.user("retr-liker")
	withSnapshot, shareOnly := f.post(f.ref, true), f.post(f.ref, false)
	gs, gso := f.grant(f.ref, f.name, withSnapshot, p, "comment"), f.grant(f.ref, f.name, shareOnly, p, "comment")
	ls, lo := f.like(liker, likerName, withSnapshot), f.like(liker, likerName, shareOnly)
	if f.status(gs.activity, p) != "queued" || f.outboxRows(ls.id) != 1 || f.outboxRows(lo.id) != 1 {
		t.Fatalf("before the aa:Shares were attempted: share %s, Likes queued to %d and %d peers", f.status(gs.activity, p), f.outboxRows(ls.id), f.outboxRows(lo.id))
	}
	for i := 0; i < 2; i++ {
		f.deliver()
		f.due()
	}
	if f.shape(gs.activity, p) != "snapshot" || f.shape(gso.activity, p) != "share-only" {
		t.Fatalf("the aa:Shares: %q and %q", f.shape(gs.activity, p), f.shape(gso.activity, p))
	}
	got := envelopes(p, ls.uri)
	if len(got) != 1 || f.status(ls.id, p) != "sent" {
		t.Fatalf("the Like under the aa:Share that carried the snapshot: %s, sent %d", f.status(ls.id, p), len(got))
	}
	f.wantWire(got[0], "Like", dispatcherTestBase+"/users/"+likerName, postURI(withSnapshot), gs.activityURI)
	if f.status(lo.id, p) != "failed" || len(envelopes(p, lo.uri)) != 0 {
		t.Fatalf("the Like under the share-only aa:Share: %s, sent %d; want refused", f.status(lo.id, p), len(envelopes(p, lo.uri)))
	}
}

// Per peer, the Like goes under the earliest share row whose association
// qualifies: an earlier share that the peer acknowledged share-only is
// passed over for a later share whose snapshot was delivered.
func TestConversationLike_FirstQualifyingShareOfThePeer(t *testing.T) {
	f := newRetrFx(t)
	p := f.peer(bothProfiles)
	post := f.post(f.ref, false)
	early := f.grant(f.ref, f.name, post, p, "comment")
	f.deliver()
	f.exec(`UPDATE posts SET comments_enabled = TRUE WHERE id = $1`, post)
	other, otherName := f.user("retr-grantor")
	later := f.grant(other, otherName, post, p, "comment")
	f.deliver()
	if f.shape(early.activity, p) != "share-only" || f.shape(later.activity, p) != "snapshot" || f.status(later.activity, p) != "sent" {
		t.Fatalf("the shares: %q, %q (%s)", f.shape(early.activity, p), f.shape(later.activity, p), f.status(later.activity, p))
	}
	liker, likerName := f.user("retr-liker")
	l := f.like(liker, likerName, post)
	f.deliver()
	got := envelopes(p, l.uri)
	if f.outboxRows(l.id) != 1 || len(got) != 1 || f.status(l.id, p) != "sent" {
		t.Fatalf("the Like: %d rows, %s, sent %d", f.outboxRows(l.id), f.status(l.id, p), len(got))
	}
	f.wantWire(got[0], "Like", dispatcherTestBase+"/users/"+likerName, postURI(post), later.activityURI)
}
