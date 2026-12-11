// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

package receivedposts_test

import (
	"context"
	"encoding/json"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/inboundgrants"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/inbox"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/receivedposts"
)

// retraction is a Delete of post (§16.8, a retraction of the post) signed
// by actor under audience: aa:audience and nothing else.
func (f *convFx) retraction(audience, post, actor string) *federation.Envelope {
	aud, _ := json.Marshal(audience)
	return &federation.Envelope{Context: federation.ContextV1, Type: federation.ActivityDelete,
		ID: f.origin + "/activities/" + uuid.NewString(), Actor: actor, Published: time.Now().UTC(), Object: post,
		Extra: map[string]json.RawMessage{federation.MemberAudience: aud}}
}

func (f *convFx) bob() string { return f.origin + "/users/bob" }

// retract applies env and returns the decision; a retraction never waits.
func (f *convFx) retract(env *federation.Envelope) (applied bool, refusedWith federation.InboxStatus, written bool) {
	f.t.Helper()
	dec, err := f.svc.ApplyPostRetraction(context.Background(), f.peerID, env)
	if err != nil {
		f.t.Fatalf("retraction %s: %v", env.ID, err)
	}
	if dec.Wait != "" {
		f.t.Fatalf("a retraction waits (%s for %s)", dec.Wait, dec.WaitingFor)
	}
	return dec.Applied, dec.Refused, dec.SnapshotWritten
}

// postRecord is grant's received post as stored, ok false when there is
// none: its id, title, description, author and the Delete that retracted
// it ("" when it is not retracted).
type postRecord struct {
	id                         uuid.UUID
	title, description, author string
	retractedBy                string
	ok                         bool
}

func (f *convFx) record(grant string) postRecord {
	f.t.Helper()
	var r postRecord
	var by *string
	err := f.pool.QueryRow(context.Background(), `SELECT id, title, description, author_actor_uri, retracted_activity_uri
		 FROM federation_received_posts WHERE peer_id = $1 AND grant_activity_uri = $2`, f.peerID, grant).
		Scan(&r.id, &r.title, &r.description, &r.author, &by)
	if err != nil {
		return postRecord{}
	}
	r.ok = true
	if by != nil {
		r.retractedBy = *by
	}
	return r
}

// tombstones is the number of retractions recorded for grant before it
// had a received post.
func (f *convFx) tombstones(grant string) int {
	f.t.Helper()
	var n int
	if err := f.pool.QueryRow(context.Background(), `SELECT count(*) FROM federation_received_post_retractions
		 WHERE peer_id = $1 AND grant_activity_uri = $2`, f.peerID, grant).Scan(&n); err != nil {
		f.t.Fatal(err)
	}
	return n
}

// storeBootstrap stores grant's bootstrap aa:Share snapshot of post by
// author, published at, with title (bootstrap).
func (f *convFx) storeBootstrap(grant, post, author string, at time.Time, title string) {
	f.t.Helper()
	if err := f.svc.StoreSnapshot(context.Background(), f.peerID, f.bootstrap(grant, post, author, at, title)); err != nil {
		f.t.Fatalf("bootstrap %s: %v", grant, err)
	}
}

// endGrant ends grant as a revoke does.
func (f *convFx) endGrant(grant string) {
	f.t.Helper()
	f.exec(`UPDATE federation_inbound_grants SET state = 'ended', end_reason = 'revoked', ended_at = now()
		 WHERE peer_id = $1 AND grant_activity_uri = $2`, f.peerID, grant)
}

// commentsState is every received comment of the fixture's peer, as one
// comparable text.
func (f *convFx) commentsState() string {
	f.t.Helper()
	var s string
	if err := f.pool.QueryRow(context.Background(), `SELECT COALESCE(jsonb_agg(to_jsonb(c) ORDER BY c.activity_uri), '[]')::text
		 FROM federation_received_post_comments c WHERE c.peer_id = $1`, f.peerID).Scan(&s); err != nil {
		f.t.Fatal(err)
	}
	return s
}

// The author's retraction under the live grant retracts that grant's
// record in place (same id, grant, post and author, no title or
// description), the comments rows untouched; the record and its
// conversation are no longer read, listed, commented on or liked; no
// comment, edit, revision or bootstrap applies to it afterwards, while a
// comment's retraction still does; a repeat, or another Delete, changes
// nothing. Another grant's record is untouched.
func TestApplyPostRetraction_RetractsTheGrantsRecordInPlace(t *testing.T) {
	f := newConvFx(t, "NULL")
	caller, id := f.commenter(), f.receivedID()
	comment, _ := f.created()
	otherPost := f.newPost()
	otherGrant := f.grantOf(otherPost, "view")
	if applied, refusedWith, _ := f.revise(f.revision("", otherGrant, otherPost, f.alice(), revisionBase, "Other")); !applied {
		t.Fatalf("the other grant's revision: %s", refusedWith)
	}
	other := f.record(otherGrant)
	if code, _ := f.detail(caller, id); code != 200 {
		t.Fatalf("before: detail %d", code)
	}
	comments := f.commentsState()

	del := f.retraction(f.grant, f.post, f.alice())
	if applied, refusedWith, written := f.retract(del); !applied || !written || refusedWith != "" {
		t.Fatalf("the author's retraction: applied %v written %v refused %s", applied, written, refusedWith)
	}
	r := f.record(f.grant)
	if !r.ok || r.id != id || r.title != "" || r.description != "" || r.author != f.alice() || r.retractedBy != del.ID {
		t.Fatalf("retracted record %+v; want id %s, no text, author kept, retracted by %s", r, id, del.ID)
	}
	if got := f.commentsState(); got != comments {
		t.Fatalf("the retraction changed the comments rows\nbefore %s\nafter  %s", comments, got)
	}
	if code, _ := f.detail(caller, id); code != 404 {
		t.Fatalf("a retracted record reads %d; want 404", code)
	}
	if code, _ := f.readable(caller, id); code != 404 {
		t.Fatalf("a retracted record's conversation reads %d; want 404", code)
	}
	if ids := f.listedIDs(caller); slices.Contains(ids, id) || !slices.Contains(ids, other.id) {
		t.Fatalf("list %v; want the other grant's %s and not %s", ids, other.id, id)
	}
	if _, dec, err := f.authorizeComment(caller, id); err != nil || dec == receivedposts.CommentAllowed {
		t.Fatalf("a comment on a retracted record: %v %v", dec, err)
	}
	if _, ok, err := f.authorizeLike(caller, id); err != nil || ok {
		t.Fatalf("a Like of a retracted record: %v %v", ok, err)
	}

	// Final: a comment, an edit, a revision, a newer bootstrap.
	if dec, err := f.svc.ApplyComment(context.Background(), f.peerID, f.comment()); err != nil || dec.Refused != federation.InboxStatusConversationInvalid {
		t.Fatalf("a comment after the retraction: %+v %v", dec, err)
	}
	if applied, refusedWith, _ := f.apply(f.followUp(comment.ID, f.alice(), f.grant, "Edited.", time.Now().UTC())); applied || refusedWith != federation.InboxStatusConversationInvalid {
		t.Fatalf("an edit after the retraction: applied %v refused %s", applied, refusedWith)
	}
	if applied, refusedWith, _ := f.revise(f.revision("", f.grant, f.post, f.alice(), time.Now().UTC().Add(time.Hour), "Back")); applied || refusedWith != federation.InboxStatusConversationInvalid {
		t.Fatalf("a revision after the retraction: applied %v refused %s", applied, refusedWith)
	}
	f.storeBootstrap(f.grant, f.post, f.alice(), time.Now().UTC().Add(2*time.Hour), "Back again")
	if got := f.record(f.grant); got != r {
		t.Fatalf("the record changed after the retraction: %+v", got)
	}
	// A repeat, and another Delete of the same post: nothing changes.
	for _, again := range []*federation.Envelope{del, f.retraction(f.grant, f.post, f.alice())} {
		if applied, refusedWith, written := f.retract(again); !applied || written || refusedWith != "" {
			t.Fatalf("a repeated retraction: applied %v written %v refused %s", applied, written, refusedWith)
		}
	}
	if got := f.record(f.grant); got != r || f.tombstones(f.grant) != 0 {
		t.Fatalf("a repeated retraction changed the record or recorded a tombstone: %+v", got)
	}
	// A comment's retraction still removes it.
	if applied, refusedWith, _ := f.apply(f.followUp(comment.ID, f.alice(), f.grant, "", time.Now().UTC())); !applied {
		t.Fatalf("a comment's retraction after the post's: %s", refusedWith)
	}
	if _, deleted, _ := f.row(comment.ID); !deleted {
		t.Fatal("the comment's retraction did not apply")
	}
	if got := f.record(otherGrant); got != other {
		t.Fatalf("another grant's record changed: %+v; was %+v", got, other)
	}
	if code, title := f.detail(caller, other.id); code != 200 || title != "Other" {
		t.Fatalf("another grant's record reads %d %q", code, title)
	}
}

// Only the author the record names retracts it: another actor of the same
// peer is refused (conversation_invalid) under a live or an ended grant
// and changes nothing. Under a grant that has ended, the author retracts
// the snapshot this receiver accepted under it; with no snapshot accepted
// under an ended grant there is nothing to retract (audience_refused) and
// no tombstone is recorded.
func TestApplyPostRetraction_OnlyTheRecordedAuthor(t *testing.T) {
	f := newConvFx(t, "NULL")
	caller, id := f.commenter(), f.receivedID()
	live := f.peerState()
	if applied, refusedWith, _ := f.retract(f.retraction(f.grant, f.post, f.bob())); applied || refusedWith != federation.InboxStatusConversationInvalid {
		t.Fatalf("another actor under the live grant: applied %v refused %s", applied, refusedWith)
	}
	if after := f.peerState(); after != live || f.tombstones(f.grant) != 0 {
		t.Fatalf("another actor's retraction under the live grant changed stored state\nbefore %s\nafter  %s", live, after)
	}
	if code, _ := f.detail(caller, id); code != 200 {
		t.Fatalf("the author's record after another actor's retraction reads %d", code)
	}
	f.endGrant(f.grant)
	ended := f.peerState()
	if applied, refusedWith, _ := f.retract(f.retraction(f.grant, f.post, f.bob())); applied || refusedWith != federation.InboxStatusConversationInvalid {
		t.Fatalf("another actor under the ended grant: applied %v refused %s", applied, refusedWith)
	}
	if after := f.peerState(); after != ended || f.tombstones(f.grant) != 0 {
		t.Fatalf("another actor's retraction changed stored state\nbefore %s\nafter  %s", ended, after)
	}
	del := f.retraction(f.grant, f.post, f.alice())
	if applied, refusedWith, written := f.retract(del); !applied || !written {
		t.Fatalf("the author under the ended grant: applied %v refused %s", applied, refusedWith)
	}
	if r := f.record(f.grant); r.id != id || r.retractedBy != del.ID || r.title != "" {
		t.Fatalf("the accepted snapshot was not retracted: %+v", r)
	}
	if code, _ := f.detail(caller, id); code != 404 {
		t.Fatalf("detail %d", code)
	}
	// Ended with nothing accepted under it.
	post := f.newPost()
	g := f.grantOf(post, "view")
	f.endGrant(g)
	if applied, refusedWith, _ := f.retract(f.retraction(g, post, f.alice())); applied || refusedWith != federation.InboxStatusAudienceRefused {
		t.Fatalf("an ended grant with no snapshot: applied %v refused %s", applied, refusedWith)
	}
	if f.tombstones(g) != 0 || f.record(g).ok {
		t.Fatal("an ended grant with no snapshot recorded something")
	}
}

// Every other refusal at dispatch changes nothing and records no
// tombstone: no applied grant and no pending aa:Share, a grant of another
// post, a grant bound to one user, a peer disabled or without the profile.
func TestApplyPostRetraction_RefusalsChangeNothing(t *testing.T) {
	f := newConvFx(t, "NULL")
	otherPost := f.newPost()
	f.grantOf(otherPost, "view")
	boundPost := f.newPost()
	bound := f.grantOf(boundPost, "view")
	f.exec(`UPDATE federation_inbound_grants SET target_user_uri = 'https://receiver.example/users/bob' WHERE peer_id = $1 AND grant_activity_uri = $2`,
		f.peerID, bound)
	before := f.peerState()
	cases := []struct {
		what string
		env  *federation.Envelope
		set  string
		want federation.InboxStatus
	}{
		{"no applied grant and no pending aa:Share", f.retraction(f.origin+"/activities/"+uuid.NewString(), f.post, f.alice()), "", federation.InboxStatusAudienceRefused},
		{"a grant of another post", f.retraction(f.grant, otherPost, f.alice()), "", federation.InboxStatusAudienceRefused},
		{"a grant bound to one user", f.retraction(bound, boundPost, f.alice()), "", federation.InboxStatusAudienceRefused},
		{"the peer disabled", f.retraction(f.grant, f.post, f.alice()), `UPDATE federation_peers SET enabled = FALSE WHERE id = $1`, federation.InboxStatusPeerDisabled},
		{"the profile lost", f.retraction(f.grant, f.post, f.alice()),
			`UPDATE federation_peers SET enabled = TRUE, capabilities = '["` + federation.ProfileShareLifecycle1 + `"]'::jsonb WHERE id = $1`, federation.InboxStatusProfileNotNegotiated},
	}
	for _, c := range cases {
		if c.set != "" {
			f.exec(c.set, f.peerID)
			before = f.peerState()
		}
		if applied, refusedWith, _ := f.retract(c.env); applied || refusedWith != c.want {
			t.Errorf("%s: applied %v refused %s; want %s", c.what, applied, refusedWith, c.want)
		}
		if after := f.peerState(); after != before {
			t.Errorf("%s changed stored state", c.what)
		}
		var n int
		if err := f.pool.QueryRow(context.Background(), `SELECT count(*) FROM federation_received_post_retractions WHERE peer_id = $1`, f.peerID).Scan(&n); err != nil || n != 0 {
			t.Errorf("%s: %d tombstones (%v)", c.what, n, err)
		}
	}
}

// Before its grant has a received post, the retraction is a tombstone for
// that peer, grant, post and actor under a live grant at view scope or
// above: the author's later revision or bootstrap is stored already
// retracted, and nothing brings it back. A tombstone from another actor
// never suppresses the author's snapshot, and that actor cannot retract
// it afterwards. A comment waiting for the grant's snapshot keeps waiting
// while only a tombstone exists, and is refused once the record is stored
// retracted.
func TestApplyPostRetraction_BeforeTheSnapshot(t *testing.T) {
	f := newConvFx(t, "NULL")
	caller := f.commenter()
	at := time.Now().UTC().Add(time.Hour)

	// A revision after the tombstone.
	postA := f.newPost()
	grantA := f.grantOf(postA, "view")
	first := f.retraction(grantA, postA, f.alice())
	if applied, refusedWith, written := f.retract(first); !applied || written || refusedWith != "" {
		t.Fatalf("a retraction before the snapshot: applied %v written %v refused %s", applied, written, refusedWith)
	}
	if f.tombstones(grantA) != 1 || f.record(grantA).ok {
		t.Fatal("the retraction before the snapshot recorded no tombstone, or a record")
	}
	if applied, _, _ := f.retract(f.retraction(grantA, postA, f.alice())); !applied || f.tombstones(grantA) != 1 {
		t.Fatal("a second retraction before the snapshot added a tombstone")
	}
	dec, err := f.svc.ApplyPostRevision(context.Background(), f.peerID, f.revision("", grantA, postA, f.alice(), at, "Too late"))
	if err != nil || !dec.Applied || !dec.SnapshotWritten {
		t.Fatalf("the revision after the tombstone: %+v %v", dec, err)
	}
	r := f.record(grantA)
	if !r.ok || r.retractedBy != first.ID || r.title != "" || r.description != "" || r.author != f.alice() {
		t.Fatalf("the record stored after the tombstone: %+v; want retracted by %s", r, first.ID)
	}
	if code, _ := f.detail(caller, r.id); code != 404 {
		t.Fatalf("a record stored retracted reads %d", code)
	}
	if applied, refusedWith, _ := f.revise(f.revision("", grantA, postA, f.alice(), at.Add(time.Hour), "Later")); applied || refusedWith != federation.InboxStatusConversationInvalid {
		t.Fatalf("a later revision: applied %v refused %s", applied, refusedWith)
	}
	if got := f.record(grantA); got != r {
		t.Fatalf("a later revision resurrected the record: %+v", got)
	}

	// A bootstrap after the tombstone.
	postB := f.newPost()
	grantB := f.grantOf(postB, "comment")
	waiter := f.comment()
	waiter.Object = postB
	waiter.Extra[federation.MemberAudience], _ = json.Marshal(grantB)
	if dec, err := f.svc.ApplyComment(context.Background(), f.peerID, waiter); err != nil || dec.Wait != "awaiting_post" {
		t.Fatalf("a comment before any snapshot: %+v %v", dec, err)
	}
	byB := f.retraction(grantB, postB, f.alice())
	if applied, _, _ := f.retract(byB); !applied {
		t.Fatal("the retraction before the bootstrap")
	}
	if dec, err := f.svc.ApplyComment(context.Background(), f.peerID, waiter); err != nil || dec.Wait != "awaiting_post" {
		t.Fatalf("a comment under a tombstone alone: %+v %v; want it still waiting", dec, err)
	}
	f.storeBootstrap(grantB, postB, f.alice(), at, "Bootstrap")
	if r := f.record(grantB); !r.ok || r.retractedBy != byB.ID || r.title != "" {
		t.Fatalf("the bootstrap after the tombstone: %+v", r)
	}
	if dec, err := f.svc.ApplyComment(context.Background(), f.peerID, waiter); err != nil || dec.Refused != federation.InboxStatusConversationInvalid {
		t.Fatalf("the waiting comment after the record was stored retracted: %+v %v", dec, err)
	}

	// Another actor's tombstone never touches the author's snapshot.
	postC := f.newPost()
	grantC := f.grantOf(postC, "view")
	if applied, _, _ := f.retract(f.retraction(grantC, postC, f.bob())); !applied || f.tombstones(grantC) != 1 {
		t.Fatal("bob's retraction before the snapshot")
	}
	if applied, _, _ := f.revise(f.revision("", grantC, postC, f.alice(), at, "Alice's")); !applied {
		t.Fatal("alice's revision")
	}
	rc := f.record(grantC)
	if rc.retractedBy != "" || rc.title != "Alice's" {
		t.Fatalf("bob's tombstone suppressed alice's snapshot: %+v", rc)
	}
	if code, title := f.detail(caller, rc.id); code != 200 || title != "Alice's" {
		t.Fatalf("alice's snapshot reads %d %q", code, title)
	}
	if applied, refusedWith, _ := f.retract(f.retraction(grantC, postC, f.bob())); applied || refusedWith != federation.InboxStatusConversationInvalid {
		t.Fatalf("bob's retraction of alice's record: applied %v refused %s", applied, refusedWith)
	}
	if got := f.record(grantC); got != rc {
		t.Fatalf("bob's retraction changed alice's record: %+v", got)
	}
}

// A retraction racing the bootstrap or a revision of the same grant, both
// before the grant has a received post, always ends retracted, whichever
// commits first: the snapshot identity lock orders them.
func TestApplyPostRetraction_RacesWithTheSnapshot(t *testing.T) {
	f := newConvFx(t, "NULL")
	at := time.Now().UTC().Add(time.Hour)
	for i := 0; i < 16; i++ {
		post := f.newPost()
		grant := f.grantOf(post, "view")
		del := f.retraction(grant, post, f.alice())
		start := make(chan struct{})
		var wg sync.WaitGroup
		var delErr, snapErr error
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			_, delErr = f.svc.ApplyPostRetraction(context.Background(), f.peerID, del)
		}()
		go func() {
			defer wg.Done()
			<-start
			if i%2 == 0 {
				_, snapErr = f.svc.ApplyPostRevision(context.Background(), f.peerID, f.revision("", grant, post, f.alice(), at, "Racing"))
				return
			}
			snapErr = f.svc.StoreSnapshot(context.Background(), f.peerID, f.bootstrap(grant, post, f.alice(), at, "Racing"))
		}()
		close(start)
		wg.Wait()
		if delErr != nil || snapErr != nil {
			t.Fatalf("round %d: %v %v", i, delErr, snapErr)
		}
		if r := f.record(grant); !r.ok || r.retractedBy != del.ID || r.title != "" {
			t.Fatalf("round %d: the record %+v; want it stored and retracted by %s", i, r, del.ID)
		}
	}
}

// Under a successor grant, the author's retraction of the post under that
// successor (its own record retracted, or a tombstone before it had one),
// or under any grant of the chain up to the current one, hides the earlier
// record read through it, by id and in the list: the earlier snapshot
// never stands in for one its author retracted. Another actor's tombstone
// hides nothing.
func TestListReceivedPosts_RetractionUnderASuccessor(t *testing.T) {
	t.Run("the successor's own record retracted", func(t *testing.T) {
		f := newConvFx(t, "NULL")
		caller, original := f.commenter(), f.receivedID()
		next, nextID := f.successor(f.grant, "comment", true)
		if ids := f.listedIDs(caller); !slices.Equal(ids, []uuid.UUID{nextID}) {
			t.Fatalf("before: list %v; want the successor's %s", ids, nextID)
		}
		if code, _ := f.detail(caller, original); code != 200 {
			t.Fatalf("before: the earlier record reads %d", code)
		}
		if applied, refusedWith, _ := f.retract(f.retraction(next, f.post, f.alice())); !applied {
			t.Fatalf("retraction under the successor: %s", refusedWith)
		}
		if ids := f.listedIDs(caller); len(ids) != 0 {
			t.Fatalf("after: list %v; want nothing", ids)
		}
		for _, id := range []uuid.UUID{original, nextID} {
			if code, _ := f.detail(caller, id); code != 404 {
				t.Fatalf("after: %s reads %d; want 404", id, code)
			}
		}
	})
	t.Run("a tombstone under the successor", func(t *testing.T) {
		f := newConvFx(t, "NULL")
		caller, original := f.commenter(), f.receivedID()
		next, _ := f.successor(f.grant, "comment", false)
		if applied, _, _ := f.retract(f.retraction(next, f.post, f.bob())); !applied {
			t.Fatal("bob's retraction under the successor")
		}
		if ids := f.listedIDs(caller); !slices.Equal(ids, []uuid.UUID{original}) {
			t.Fatalf("bob's tombstone: list %v; want %s", ids, original)
		}
		if applied, _, _ := f.retract(f.retraction(next, f.post, f.alice())); !applied {
			t.Fatal("alice's retraction under the successor")
		}
		if ids := f.listedIDs(caller); len(ids) != 0 {
			t.Fatalf("alice's tombstone: list %v; want nothing", ids)
		}
		if code, _ := f.detail(caller, original); code != 404 {
			t.Fatalf("alice's tombstone: the earlier record reads %d", code)
		}
	})
	t.Run("a tombstone under an intermediate grant", func(t *testing.T) {
		f := newConvFx(t, "NULL")
		caller, original := f.commenter(), f.receivedID()
		middle, _ := f.successor(f.grant, "comment", false)
		if applied, _, _ := f.retract(f.retraction(middle, f.post, f.alice())); !applied {
			t.Fatal("alice's retraction under the intermediate grant")
		}
		f.successor(middle, "comment", false)
		if ids := f.listedIDs(caller); len(ids) != 0 {
			t.Fatalf("list %v; want nothing", ids)
		}
		if code, _ := f.detail(caller, original); code != 404 {
			t.Fatalf("the earlier record reads %d", code)
		}
	})
}

// admitShare stores, as receipt does, this peer's pending bootstrap
// aa:Share grant of post signed by its grantor alice, carrying author's
// snapshot (none when author is "": a share made before the profile).
func (f *convFx) admitShare(grant, post, author string) {
	f.t.Helper()
	snapAuthor := author
	if snapAuthor == "" {
		snapAuthor = f.alice()
	}
	env := f.bootstrap(grant, post, snapAuthor, time.Now().UTC().Truncate(time.Second), "Harbour")
	env.Actor = f.alice()
	if author == "" {
		delete(env.Extra, federation.MemberPost)
	}
	raw, err := env.Marshal()
	if err != nil {
		f.t.Fatal(err)
	}
	f.exec(`INSERT INTO federation_inbox (activity_uri, peer_id, actor_uri, activity_type, envelope_json, http_sig_key)
		 VALUES ($1, $2, $3, 'aa:Share', $4::jsonb, 'fixture')`, grant, f.peerID, env.Actor, string(raw))
	f.t.Cleanup(func() {
		_, _ = f.pool.Exec(context.Background(), `DELETE FROM federation_inbox WHERE activity_uri = $1`, grant)
	})
}

// grantFor applies a live, peer-wide grant with the exact id grant of
// post at scope, as ApplyShare records it, with no received post.
func (f *convFx) grantFor(grant, post, scope string) {
	f.t.Helper()
	f.exec(`INSERT INTO federation_inbound_grants (peer_id, grant_activity_uri, grantor_actor_uri, object_kind, object_uri, scope, state)
		 VALUES ($1, $2, $3, 'post', $4, $5, 'live')`, f.peerID, grant, f.alice(), post, scope)
}

// The admitted bootstrap aa:Share names its snapshot's author before that
// snapshot is stored: while its grant is pending, or applied with no
// received post yet, only that author retracts or revises it. Another
// actor's retraction is refused without a tombstone and its revision never
// establishes the record, so the authentic bootstrap is then stored and
// read as usual. The author's own retraction in that interval is a
// tombstone that stores the snapshot retracted. A share made before the
// profile (no aa:post) keeps the actor-keyed early retraction.
func TestApplyPostRetraction_KnownBootstrapAuthorBeforeItsSnapshot(t *testing.T) {
	f := newConvFx(t, "NULL")
	caller := f.commenter()
	at := time.Now().UTC().Add(time.Hour)

	// Applied, with no received post yet.
	post, grant := f.newPost(), f.origin+"/activities/"+uuid.NewString()
	f.admitShare(grant, post, f.alice())
	f.grantFor(grant, post, "view")
	if applied, refusedWith, _ := f.revise(f.revision("", grant, post, f.bob(), at, "Bob's")); applied || refusedWith != federation.InboxStatusConversationInvalid {
		t.Fatalf("bob's revision before alice's bootstrap is stored: applied %v refused %s", applied, refusedWith)
	}
	if applied, refusedWith, _ := f.retract(f.retraction(grant, post, f.bob())); applied || refusedWith != federation.InboxStatusConversationInvalid {
		t.Fatalf("bob's retraction before alice's bootstrap is stored: applied %v refused %s", applied, refusedWith)
	}
	if f.record(grant).ok || f.tombstones(grant) != 0 {
		t.Fatal("another actor established or retracted the record ahead of the bootstrap")
	}
	f.storeBootstrap(grant, post, f.alice(), at, "Alice's")
	r := f.record(grant)
	if r.author != f.alice() || r.title != "Alice's" || r.retractedBy != "" {
		t.Fatalf("alice's bootstrap: %+v", r)
	}
	if code, title := f.detail(caller, r.id); code != 200 || title != "Alice's" {
		t.Fatalf("alice's bootstrap reads %d %q", code, title)
	}

	// The author's retraction in the same interval.
	post2, grant2 := f.newPost(), f.origin+"/activities/"+uuid.NewString()
	f.admitShare(grant2, post2, f.alice())
	f.grantFor(grant2, post2, "view")
	del := f.retraction(grant2, post2, f.alice())
	if applied, refusedWith, _ := f.retract(del); !applied || f.tombstones(grant2) != 1 {
		t.Fatalf("alice's retraction before her bootstrap is stored: applied %v refused %s", applied, refusedWith)
	}
	f.storeBootstrap(grant2, post2, f.alice(), at, "Alice's")
	if r := f.record(grant2); r.retractedBy != del.ID || r.title != "" {
		t.Fatalf("alice's bootstrap after her retraction: %+v", r)
	}

	// Pending (no grant yet): the same author binding.
	post3, grant3 := f.newPost(), f.origin+"/activities/"+uuid.NewString()
	f.admitShare(grant3, post3, f.alice())
	if applied, refusedWith, _ := f.retract(f.retraction(grant3, post3, f.bob())); applied || refusedWith != federation.InboxStatusConversationInvalid {
		t.Fatalf("bob's retraction under alice's pending bootstrap: applied %v refused %s", applied, refusedWith)
	}
	if applied, _, _ := f.retract(f.retraction(grant3, post3, f.alice())); !applied || f.tombstones(grant3) != 1 {
		t.Fatal("alice's retraction under her pending bootstrap recorded no tombstone")
	}

	// A share made before the profile: no known author, actor-keyed.
	post4, grant4 := f.newPost(), f.origin+"/activities/"+uuid.NewString()
	f.admitShare(grant4, post4, "")
	f.grantFor(grant4, post4, "view")
	if applied, _, _ := f.retract(f.retraction(grant4, post4, f.bob())); !applied || f.tombstones(grant4) != 1 {
		t.Fatal("bob's early retraction under a share made before the profile")
	}
	if applied, _, _ := f.revise(f.revision("", grant4, post4, f.alice(), at, "Alice's first")); !applied {
		t.Fatal("alice's first revision")
	}
	if r := f.record(grant4); r.retractedBy != "" || r.title != "Alice's first" {
		t.Fatalf("bob's tombstone touched alice's first snapshot: %+v", r)
	}
}

// duringGrantApply applies this peer's admitted, pending aa:Share grant of
// post at scope through the real grant store (inboundgrants.Store
// .ApplyShare), held open inside its transaction by its arrival hook after
// the grant row is written, and runs dispatch meanwhile; it returns
// dispatch's decision once both have committed. To make the window as wide
// as possible, the hook also marks the share's inbox row processed in the
// same commit (the dispatcher does it right after) and holds every reader
// of federation_inbox until then. dispatch must wait on a lock: a decision
// taken before that commit would see the grant missing and, in a later
// statement, its aa:Share processed.
func (f *convFx) duringGrantApply(grant, post, scope string, dispatch func() (inbox.ConversationDecision, error)) inbox.ConversationDecision {
	f.t.Helper()
	ctx := context.Background()
	store := inboundgrants.New(f.pool, func(context.Context) string { return "https://receiver.example" }, nil, nil)
	held, release := make(chan struct{}), make(chan struct{})
	store.SetArrivalHook(inboundgrants.ArrivalHook{InTx: func(ctx context.Context, tx pgx.Tx, _ inboundgrants.Arrival) error {
		if _, err := tx.Exec(ctx, `UPDATE federation_inbox SET status = 'processed' WHERE peer_id = $1 AND activity_uri = $2`, f.peerID, grant); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `LOCK TABLE federation_inbox IN ACCESS EXCLUSIVE MODE`); err != nil {
			return err
		}
		close(held)
		<-release
		return nil
	}})
	applied := make(chan error, 1)
	go func() {
		_, err := store.ApplyShare(ctx, inboundgrants.Share{PeerID: f.peerID, ActivityURI: grant, GrantorActorURI: f.alice(),
			ObjectKind: federation.ShareObjectKindPost, ObjectURI: post, Scope: federation.ShareScope(scope)})
		applied <- err
	}()
	<-held
	var dec inbox.ConversationDecision
	dispatched := make(chan error, 1)
	go func() {
		var err error
		dec, err = dispatch()
		dispatched <- err
	}()
	f.waitBlocked("the dispatch", "%", dispatched)
	close(release)
	if err := <-applied; err != nil {
		f.t.Fatalf("ApplyShare: %v", err)
	}
	if err := <-dispatched; err != nil {
		f.t.Fatalf("the dispatch during the grant apply: %v", err)
	}
	return dec
}

// A retraction dispatched while its pending aa:Share is being applied
// (duringGrantApply) decides only once that apply has committed, so it
// never takes the grant for missing and the share for finished. It is
// applied as a tombstone under the applied grant, the bootstrap then
// stores the record retracted, and it is never read.
func TestApplyPostRetraction_GrantAppliedDuringDispatch(t *testing.T) {
	f := newConvFx(t, "NULL")
	caller := f.commenter()
	post, grant := f.newPost(), f.origin+"/activities/"+uuid.NewString()
	f.admitShare(grant, post, f.alice())
	del := f.retraction(grant, post, f.alice())
	dec := f.duringGrantApply(grant, post, "view", func() (inbox.ConversationDecision, error) {
		return f.svc.ApplyPostRetraction(context.Background(), f.peerID, del)
	})
	if !dec.Applied || dec.Refused != "" {
		t.Fatalf("the retraction dispatched during the grant apply: %+v", dec)
	}
	if f.tombstones(grant) != 1 {
		t.Fatal("no tombstone under the grant applied meanwhile")
	}
	f.storeBootstrap(grant, post, f.alice(), time.Now().UTC(), "Harbour")
	r := f.record(grant)
	if !r.ok || r.retractedBy != del.ID || r.title != "" {
		t.Fatalf("the bootstrap after the retraction: %+v", r)
	}
	if code, _ := f.detail(caller, r.id); code != 404 {
		t.Fatalf("the retracted record reads %d", code)
	}
	if ids := f.listedIDs(caller); slices.Contains(ids, r.id) {
		t.Fatalf("the retracted record is listed: %v", ids)
	}
}

// commentOf is a conversation Create of post under grant by alice.
func (f *convFx) commentOf(grant, post string) *federation.Envelope {
	env := f.comment()
	env.Object = post
	env.Extra[federation.MemberAudience], _ = json.Marshal(grant)
	return env
}

// Every other dispatch that names a grant not applied yet (a revision of
// the post, a comment Create, an edit and a retraction of a comment)
// decides the same transition the same way: dispatched while its pending
// aa:Share is being applied (duringGrantApply), it sees the grant applied
// and goes on with its own rules, never refused for a missing grant. The
// revision establishes the record (its author is the bootstrap's); the
// comment waits for the grant's snapshot (awaiting_post) and then applies;
// the edit waits for its comment (awaiting_original); the retraction of a
// comment not received is a tombstone. Each is then read as usual.
func TestConversationDispatch_GrantAppliedDuringDispatch(t *testing.T) {
	f := newConvFx(t, "NULL")
	caller := f.commenter()
	ctx := context.Background()
	at := time.Now().UTC().Add(time.Hour)
	pending := func() (post, grant string) {
		post, grant = f.newPost(), f.origin+"/activities/"+uuid.NewString()
		f.admitShare(grant, post, f.alice())
		return post, grant
	}

	t.Run("a revision of the post", func(t *testing.T) {
		post, grant := pending()
		dec := f.duringGrantApply(grant, post, "view", func() (inbox.ConversationDecision, error) {
			return f.svc.ApplyPostRevision(ctx, f.peerID, f.revision("", grant, post, f.alice(), at, "Revised"))
		})
		if !dec.Applied || !dec.SnapshotWritten || dec.Refused != "" || dec.Wait != "" {
			t.Fatalf("the revision: %+v", dec)
		}
		r := f.record(grant)
		if code, title := f.detail(caller, r.id); code != 200 || title != "Revised" {
			t.Fatalf("the revised record reads %d %q", code, title)
		}
	})
	t.Run("a comment Create", func(t *testing.T) {
		post, grant := pending()
		create := f.commentOf(grant, post)
		dec := f.duringGrantApply(grant, post, "comment", func() (inbox.ConversationDecision, error) {
			return f.svc.ApplyComment(ctx, f.peerID, create)
		})
		if dec.Wait != "awaiting_post" || dec.WaitingFor != grant || dec.Refused != "" {
			t.Fatalf("the comment Create: %+v; want awaiting_post for %s", dec, grant)
		}
		f.storeBootstrap(grant, post, f.alice(), at, "Harbour")
		if dec, err := f.svc.ApplyComment(ctx, f.peerID, create); err != nil || !dec.Applied {
			t.Fatalf("the comment once the snapshot is stored: %+v %v", dec, err)
		}
		if code, conversation := f.readable(caller, f.record(grant).id); code != 200 || !conversation || f.stored(create.ID) != 1 {
			t.Fatalf("the conversation reads %d %v, the comment stored %d", code, conversation, f.stored(create.ID))
		}
	})
	t.Run("an edit of a comment", func(t *testing.T) {
		post, grant := pending()
		create := f.commentOf(grant, post)
		dec := f.duringGrantApply(grant, post, "comment", func() (inbox.ConversationDecision, error) {
			return f.svc.ApplyCommentFollowUp(ctx, f.peerID, f.followUp(create.ID, f.alice(), grant, "Edited.", at))
		})
		if dec.Wait != "awaiting_original" || dec.WaitingFor != create.ID || dec.Refused != "" {
			t.Fatalf("the edit: %+v; want awaiting_original for %s", dec, create.ID)
		}
	})
	t.Run("a retraction of a comment", func(t *testing.T) {
		post, grant := pending()
		create := f.commentOf(grant, post)
		dec := f.duringGrantApply(grant, post, "comment", func() (inbox.ConversationDecision, error) {
			return f.svc.ApplyCommentFollowUp(ctx, f.peerID, f.followUp(create.ID, f.alice(), grant, "", at))
		})
		if !dec.Applied || dec.Refused != "" || dec.Wait != "" {
			t.Fatalf("the retraction of a comment: %+v", dec)
		}
		f.storeBootstrap(grant, post, f.alice(), at, "Harbour")
		if dec, err := f.svc.ApplyComment(ctx, f.peerID, create); err != nil || !dec.Applied {
			t.Fatalf("the retracted comment's Create: %+v %v", dec, err)
		}
		if _, deleted, _ := f.row(create.ID); !deleted {
			t.Fatal("the comment retracted first was not stored deleted")
		}
	})
}
