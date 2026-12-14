// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// #1608, spec v1 §16.8: the receiver of a conversation Like (a Like of the
// post a peer shared, carrying aa:audience) and of its Undo, on the real
// test database. Skips without AA_DB_PASSWORD.

package receivedposts_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/auth"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/inbox"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/receivedposts"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/openapi"
)

// likeOf is a conversation Like of post under grant, signed by actor, with
// its own id.
func (f *convFx) likeOf(grant, post, actor string) *federation.Envelope {
	b, _ := json.Marshal(grant)
	return &federation.Envelope{Context: federation.ContextV1, Type: federation.ActivityLike,
		ID: f.origin + "/activities/" + uuid.NewString(), Actor: actor,
		Published: time.Now().UTC().Truncate(time.Second), Object: post,
		Extra: map[string]json.RawMessage{federation.MemberAudience: b}}
}

// undoOf is an Undo of the Like likeID under grant, signed by actor.
func (f *convFx) undoOf(likeID, grant, actor string) *federation.Envelope {
	a, _ := json.Marshal(grant)
	ot, _ := json.Marshal(federation.UndoObjectTypeLike)
	return &federation.Envelope{Context: federation.ContextV1, Type: federation.ActivityUndo,
		ID: f.origin + "/activities/" + uuid.NewString(), Actor: actor,
		Published: time.Now().UTC().Truncate(time.Second), Object: likeID,
		Extra: map[string]json.RawMessage{federation.MemberObjectType: ot, federation.MemberAudience: a}}
}

// pendingScope sets the scope of the stored, pending aa:Share grant.
func (f *convFx) pendingScope(grant, scope string) {
	f.t.Helper()
	b, _ := json.Marshal(scope)
	f.exec(`UPDATE federation_inbox SET envelope_json = jsonb_set(envelope_json, '{scope}', $3::jsonb)
		 WHERE peer_id = $1 AND activity_uri = $2`, f.peerID, grant, string(b))
}

// decide runs one dispatch decision and fails on an error.
func (f *convFx) decide(apply func(context.Context, uuid.UUID, *federation.Envelope) (inbox.ConversationDecision, error), env *federation.Envelope) inbox.ConversationDecision {
	f.t.Helper()
	dec, err := apply(context.Background(), f.peerID, env)
	if err != nil {
		f.t.Fatalf("%s %s: %v", env.Type, env.ID, err)
	}
	return dec
}

func (f *convFx) applyLike(env *federation.Envelope) inbox.ConversationDecision {
	return f.decide(f.svc.ApplyLike, env)
}
func (f *convFx) applyUndo(env *federation.Envelope) inbox.ConversationDecision {
	return f.decide(f.svc.ApplyLikeUndo, env)
}

// likeRow is the stored conversation Like likeID of the fixture's peer.
type likeRow struct {
	found          bool
	post           uuid.UUID
	grant, actor   string
	undoneBy       string
	undone         bool
	digestRecorded bool
}

func (f *convFx) likeRow(likeID string) likeRow {
	f.t.Helper()
	var r likeRow
	var by *string
	err := f.pool.QueryRow(context.Background(), `SELECT received_post_id, grant_activity_uri, actor_uri, undo_activity_uri,
	        undone_at IS NOT NULL, logical_digest <> ''
	   FROM federation_received_conversation_likes WHERE peer_id = $1 AND activity_uri = $2`, f.peerID, likeID).
		Scan(&r.post, &r.grant, &r.actor, &by, &r.undone, &r.digestRecorded)
	if err != nil {
		return likeRow{}
	}
	r.found = true
	if by != nil {
		r.undoneBy = *by
	}
	return r
}

// likeCount is the number of conversation Likes of the fixture's peer,
// with the number not undone.
func (f *convFx) likeCount() (all, live int) {
	f.t.Helper()
	if err := f.pool.QueryRow(context.Background(), `SELECT count(*), count(*) FILTER (WHERE undone_at IS NULL)
		 FROM federation_received_conversation_likes WHERE peer_id = $1`, f.peerID).Scan(&all, &live); err != nil {
		f.t.Fatal(err)
	}
	return all, live
}

// likeTombstones is the number of Undos recorded for likeID before it.
func (f *convFx) likeTombstones(likeID string) int {
	f.t.Helper()
	var n int
	if err := f.pool.QueryRow(context.Background(), `SELECT count(*) FROM federation_received_conversation_like_tombstones
		 WHERE peer_id = $1 AND original_activity_uri = $2`, f.peerID, likeID).Scan(&n); err != nil {
		f.t.Fatal(err)
	}
	return n
}

// localLikes is every local Like row (likes) and every local user's Like
// of a received post, as one comparable text.
func (f *convFx) localLikes() string {
	f.t.Helper()
	var s string
	if err := f.pool.QueryRow(context.Background(), `SELECT jsonb_build_object(
		  'likes', (SELECT count(*) FROM likes),
		  'received_post_likes', (SELECT count(*) FROM federation_received_post_likes))::text`).Scan(&s); err != nil {
		f.t.Fatal(err)
	}
	return s
}

// conversationVisible is the received-post API's answer to caller for id:
// the status and whether its conversation is visible.
func (f *convFx) conversationVisible(caller int64, id uuid.UUID) (int, bool) {
	f.t.Helper()
	h := &receivedposts.Handler{Service: f.svc}
	ctx := auth.WithIdentity(context.Background(), &auth.Identity{UserRef: caller})
	resp, err := h.GetReceivedPost(ctx, openapi.GetReceivedPostRequestObject{Id: id})
	if err != nil {
		f.t.Fatal(err)
	}
	w := httptest.NewRecorder()
	if err := resp.VisitGetReceivedPostResponse(w); err != nil {
		f.t.Fatal(err)
	}
	var out struct {
		Visible bool `json:"conversation_visible"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &out)
	return w.Code, out.Visible
}

func wantApplied(t *testing.T, what string, dec inbox.ConversationDecision) {
	t.Helper()
	if !dec.Applied || dec.Refused != "" || dec.Wait != "" {
		t.Fatalf("%s: %+v; want applied", what, dec)
	}
}

func wantRefused(t *testing.T, what string, dec inbox.ConversationDecision, reason federation.InboxStatus) {
	t.Helper()
	if dec.Applied || dec.Refused != reason || dec.Wait != "" {
		t.Fatalf("%s: %+v; want refused %s", what, dec, reason)
	}
}

func wantWait(t *testing.T, what string, dec inbox.ConversationDecision, reason, on string) {
	t.Helper()
	if dec.Applied || dec.Refused != "" || dec.Wait != reason || dec.WaitingFor != on {
		t.Fatalf("%s: %+v; want %s on %s", what, dec, reason, on)
	}
}

// A Like is stored once against the received post of exactly its grant,
// by its actor and id, and its Undo by the same actor under the same grant
// marks it undone, finally: a repeated Like or Undo changes nothing, and the
// same id never comes back. A second, distinct Like of the same post by the
// same actor is its own Like. The association is the record the API reads,
// with its conversation visible; the local likes are untouched.
func TestApplyLike_StoredUnderItsGrantAndUndoneFinally(t *testing.T) {
	f := newConvFx(t, "NULL")
	caller := f.commenter()
	id := f.receivedID()
	local := f.localLikes()

	like := f.likeOf(f.grant, f.post, f.alice())
	wantApplied(t, "the Like", f.applyLike(like))
	r := f.likeRow(like.ID)
	if !r.found || r.post != id || r.grant != f.grant || r.actor != f.alice() || r.undone || !r.digestRecorded {
		t.Fatalf("the stored Like: %+v; want the record %s under %s by alice", r, id, f.grant)
	}
	if code, visible := f.conversationVisible(caller, id); code != http.StatusOK || !visible {
		t.Fatalf("the Like's record reads %d, conversation visible %v", code, visible)
	}
	wantApplied(t, "the same Like again", f.applyLike(like))
	if all, live := f.likeCount(); all != 1 || live != 1 {
		t.Fatalf("after a repeated Like: %d Likes, %d live", all, live)
	}

	second := f.likeOf(f.grant, f.post, f.alice())
	wantApplied(t, "a second Like by the same actor", f.applyLike(second))

	undo := f.undoOf(like.ID, f.grant, f.alice())
	wantApplied(t, "the Undo", f.applyUndo(undo))
	if r := f.likeRow(like.ID); !r.undone || r.undoneBy != undo.ID {
		t.Fatalf("after the Undo: %+v", r)
	}
	wantApplied(t, "the Undo again", f.applyUndo(undo))
	wantApplied(t, "another Undo of the same Like", f.applyUndo(f.undoOf(like.ID, f.grant, f.alice())))
	if r := f.likeRow(like.ID); !r.undone || r.undoneBy != undo.ID {
		t.Fatalf("a repeated Undo changed the Like: %+v", r)
	}
	wantApplied(t, "the undone Like again", f.applyLike(like))
	if r := f.likeRow(like.ID); !r.undone {
		t.Fatal("the undone Like came back")
	}
	if all, live := f.likeCount(); all != 2 || live != 1 {
		t.Fatalf("%d Likes, %d live; want the second Like live", all, live)
	}
	if got := f.localLikes(); got != local {
		t.Fatalf("the local likes changed: %s, was %s", got, local)
	}
}

// Refused or waiting, with nothing stored: only an applied, live,
// peer-wide grant at comment scope or above of this very post, with a
// public snapshot that is not retracted, receives a Like. A view grant (the
// scope a local user's own Like needs) receives none. A pending aa:Share
// waits for its grant, an applied grant with no snapshot waits for it. The
// peer must be enabled, connected and keep both profiles.
func TestApplyLike_RefusalsAndWaits(t *testing.T) {
	f := newConvFx(t, "NULL")
	check := func(what string, env *federation.Envelope, want func(inbox.ConversationDecision)) {
		t.Helper()
		want(f.applyLike(env))
		if r := f.likeRow(env.ID); r.found {
			t.Fatalf("%s: a Like was stored", what)
		}
	}
	refusedWith := func(reason federation.InboxStatus) func(inbox.ConversationDecision) {
		return func(dec inbox.ConversationDecision) { wantRefused(t, "", dec, reason) }
	}

	pendingPost, pending := f.newPost(), f.origin+"/activities/"+uuid.NewString()
	f.admitShare(pending, pendingPost, f.alice())
	check("under a pending aa:Share", f.likeOf(pending, pendingPost, f.alice()), func(dec inbox.ConversationDecision) {
		wantWait(t, "pending aa:Share", dec, "awaiting_grant", pending)
	})
	noSnapPost, noSnap := f.newPost(), f.origin+"/activities/"+uuid.NewString()
	f.grantFor(noSnap, noSnapPost, "comment")
	check("under a grant with no snapshot", f.likeOf(noSnap, noSnapPost, f.alice()), func(dec inbox.ConversationDecision) {
		wantWait(t, "no snapshot", dec, "awaiting_post", noSnap)
	})
	check("naming no grant", f.likeOf(f.origin+"/activities/"+uuid.NewString(), f.post, f.alice()), refusedWith(federation.InboxStatusAudienceRefused))
	check("of another post", f.likeOf(f.grant, f.newPost(), f.alice()), refusedWith(federation.InboxStatusAudienceRefused))

	viewPost, view := f.newPost(), f.origin+"/activities/"+uuid.NewString()
	f.grantFor(view, viewPost, "view")
	f.storeBootstrap(view, viewPost, f.alice(), time.Now().UTC(), "Harbour")
	check("under a view grant", f.likeOf(view, viewPost, f.alice()), refusedWith(federation.InboxStatusAudienceRefused))

	boundPost, bound := f.newPost(), f.origin+"/activities/"+uuid.NewString()
	f.grantFor(bound, boundPost, "comment")
	f.exec(`UPDATE federation_inbound_grants SET target_user_uri = 'https://receiver.example/users/one'
		 WHERE peer_id = $1 AND grant_activity_uri = $2`, f.peerID, bound)
	check("under a grant bound to one user", f.likeOf(bound, boundPost, f.alice()), refusedWith(federation.InboxStatusAudienceRefused))

	teamPost, team := f.newPost(), f.origin+"/activities/"+uuid.NewString()
	f.grantFor(team, teamPost, "comment")
	f.storeBootstrap(team, teamPost, f.alice(), time.Now().UTC(), "Harbour")
	f.exec(`UPDATE federation_received_posts SET sensitivity = 'team' WHERE peer_id = $1 AND grant_activity_uri = $2`, f.peerID, team)
	check("of a snapshot that is not public", f.likeOf(team, teamPost, f.alice()), refusedWith(federation.InboxStatusAudienceRefused))

	retractedPost, retracted := f.newPost(), f.origin+"/activities/"+uuid.NewString()
	f.grantFor(retracted, retractedPost, "comment")
	f.storeBootstrap(retracted, retractedPost, f.alice(), time.Now().UTC(), "Harbour")
	if dec := f.decide(f.svc.ApplyPostRetraction, f.retraction(retracted, retractedPost, f.alice())); !dec.Applied {
		t.Fatalf("the retraction: %+v", dec)
	}
	check("of a retracted post", f.likeOf(retracted, retractedPost, f.alice()), refusedWith(federation.InboxStatusConversationInvalid))

	f.exec(`UPDATE federation_peers SET capabilities = $2::jsonb WHERE id = $1`, f.peerID, `["`+federation.ProfileShareLifecycle1+`"]`)
	check("without the profile", f.likeOf(f.grant, f.post, f.alice()), refusedWith(federation.InboxStatusProfileNotNegotiated))
	f.exec(`UPDATE federation_peers SET capabilities = $2::jsonb, enabled = FALSE WHERE id = $1`, f.peerID,
		`["`+federation.ProfileShareLifecycle1+`","`+federation.ProfileConversation1+`"]`)
	check("from a disabled peer", f.likeOf(f.grant, f.post, f.alice()), refusedWith(federation.InboxStatusPeerDisabled))
	f.exec(`UPDATE federation_peers SET enabled = TRUE WHERE id = $1`, f.peerID)

	f.endGrant(f.grant)
	check("under an ended grant", f.likeOf(f.grant, f.post, f.alice()), refusedWith(federation.InboxStatusAudienceRefused))
	if all, _ := f.likeCount(); all != 0 {
		t.Fatalf("%d Likes stored by refusals and waits", all)
	}
}

// An Undo that arrives before its Like, under a live comment grant or a
// pending peer-wide aa:Share of a post at comment scope, is a tombstone for
// exactly that peer, Like id, actor and grant: the Like, arriving later from that actor under that grant, is
// stored undone and never counted. A tombstone from another actor, or under
// another grant, never suppresses it. Under an ended grant, a grant below
// comment scope, or a pending aa:Share at view scope or bound to one user,
// there is no Like to undo and nothing is recorded.
func TestApplyLikeUndo_BeforeTheLike(t *testing.T) {
	f := newConvFx(t, "NULL")
	// The real Undo first.
	like := f.likeOf(f.grant, f.post, f.alice())
	undo := f.undoOf(like.ID, f.grant, f.alice())
	wantApplied(t, "the early Undo", f.applyUndo(undo))
	if f.likeTombstones(like.ID) != 1 {
		t.Fatal("no tombstone for the early Undo")
	}
	wantApplied(t, "the Like after its Undo", f.applyLike(like))
	if r := f.likeRow(like.ID); !r.found || !r.undone || r.undoneBy != undo.ID {
		t.Fatalf("the Like after its Undo: %+v", r)
	}

	// Another actor's early Undo of alice's Like, and an early Undo of it
	// under another grant, suppress nothing.
	other := f.likeOf(f.grant, f.post, f.alice())
	wantApplied(t, "bob's early Undo of alice's Like", f.applyUndo(f.undoOf(other.ID, f.grant, f.bob())))
	elsewherePost, elsewhere := f.newPost(), f.origin+"/activities/"+uuid.NewString()
	f.grantFor(elsewhere, elsewherePost, "comment")
	wantApplied(t, "an early Undo under another grant", f.applyUndo(f.undoOf(other.ID, elsewhere, f.alice())))
	wantApplied(t, "alice's Like", f.applyLike(other))
	if r := f.likeRow(other.ID); !r.found || r.undone {
		t.Fatalf("a tombstone of another actor or grant suppressed alice's Like: %+v", r)
	}

	// Under a pending aa:Share of a post, peer-wide, at comment scope:
	// recorded. A pending share at view scope, or bound to one user, is
	// one no Like can be accepted under: refused, nothing recorded.
	pendingPost, pending := f.newPost(), f.origin+"/activities/"+uuid.NewString()
	f.admitShare(pending, pendingPost, f.alice())
	f.pendingScope(pending, "comment")
	early := f.likeOf(pending, pendingPost, f.alice())
	wantApplied(t, "an early Undo under a pending aa:Share", f.applyUndo(f.undoOf(early.ID, pending, f.alice())))
	if f.likeTombstones(early.ID) != 1 {
		t.Fatal("no tombstone under the pending aa:Share")
	}
	viewPending := f.origin + "/activities/" + uuid.NewString()
	f.admitShare(viewPending, f.newPost(), f.alice())
	atView := f.likeOf(viewPending, f.post, f.alice())
	wantRefused(t, "an early Undo under a pending view aa:Share", f.applyUndo(f.undoOf(atView.ID, viewPending, f.alice())), federation.InboxStatusAudienceRefused)
	namedPending := f.origin + "/activities/" + uuid.NewString()
	f.admitShare(namedPending, f.newPost(), f.alice())
	f.pendingScope(namedPending, "comment")
	f.exec(`UPDATE federation_inbox SET envelope_json = jsonb_set(envelope_json, '{target_user}', '"https://receiver.example/users/one"')
		 WHERE peer_id = $1 AND activity_uri = $2`, f.peerID, namedPending)
	named := f.likeOf(namedPending, f.post, f.alice())
	wantRefused(t, "an early Undo under a pending named aa:Share", f.applyUndo(f.undoOf(named.ID, namedPending, f.alice())), federation.InboxStatusAudienceRefused)
	if f.likeTombstones(atView.ID)+f.likeTombstones(named.ID) != 0 {
		t.Fatal("a refused early Undo recorded a tombstone")
	}

	// Under a view grant, an ended grant, or naming no grant: refused.
	viewPost, view := f.newPost(), f.origin+"/activities/"+uuid.NewString()
	f.grantFor(view, viewPost, "view")
	never := f.likeOf(view, viewPost, f.alice())
	wantRefused(t, "an early Undo under a view grant", f.applyUndo(f.undoOf(never.ID, view, f.alice())), federation.InboxStatusAudienceRefused)
	endedPost, ended := f.newPost(), f.origin+"/activities/"+uuid.NewString()
	f.grantFor(ended, endedPost, "comment")
	f.endGrant(ended)
	gone := f.likeOf(ended, endedPost, f.alice())
	wantRefused(t, "an early Undo under an ended grant", f.applyUndo(f.undoOf(gone.ID, ended, f.alice())), federation.InboxStatusAudienceRefused)
	missing := f.likeOf(f.grant, f.post, f.alice())
	wantRefused(t, "an Undo naming no grant", f.applyUndo(f.undoOf(missing.ID, f.origin+"/activities/"+uuid.NewString(), f.alice())), federation.InboxStatusAudienceRefused)
	for _, id := range []string{never.ID, gone.ID, missing.ID} {
		if f.likeTombstones(id) != 0 {
			t.Fatalf("a refused Undo recorded a tombstone for %s", id)
		}
	}
}

// An Undo applies only to the Like of its own actor under its own grant:
// another actor's Undo, or one naming the Like under another grant, applied
// or an eligible pending aa:Share, is refused and the Like stays. Once the grant has ended, the actor's own Undo
// of the Like this receiver accepted under it still applies (§16.8
// Retraction); a new Like under that ended grant does not.
func TestApplyLikeUndo_ActorGrantAndEndedGrant(t *testing.T) {
	f := newConvFx(t, "NULL")
	like := f.likeOf(f.grant, f.post, f.alice())
	wantApplied(t, "the Like", f.applyLike(like))
	wantRefused(t, "bob's Undo of alice's Like", f.applyUndo(f.undoOf(like.ID, f.grant, f.bob())), federation.InboxStatusConversationInvalid)
	otherPost, other := f.newPost(), f.origin+"/activities/"+uuid.NewString()
	f.grantFor(other, otherPost, "comment")
	wantRefused(t, "an Undo under another grant", f.applyUndo(f.undoOf(like.ID, other, f.alice())), federation.InboxStatusConversationInvalid)
	pending := f.origin + "/activities/" + uuid.NewString()
	f.admitShare(pending, f.newPost(), f.alice())
	f.pendingScope(pending, "comment")
	wantRefused(t, "an Undo of the accepted Like under an eligible pending share", f.applyUndo(f.undoOf(like.ID, pending, f.alice())), federation.InboxStatusConversationInvalid)
	if f.likeTombstones(like.ID) != 0 {
		t.Fatal("a refused Undo recorded a tombstone")
	}
	if r := f.likeRow(like.ID); r.undone {
		t.Fatal("a wrong Undo undid the Like")
	}

	f.endGrant(f.grant)
	wantRefused(t, "a Like under the ended grant", f.applyLike(f.likeOf(f.grant, f.post, f.alice())), federation.InboxStatusAudienceRefused)
	undo := f.undoOf(like.ID, f.grant, f.alice())
	wantApplied(t, "the Undo under the ended grant", f.applyUndo(undo))
	if r := f.likeRow(like.ID); !r.undone || r.undoneBy != undo.ID {
		t.Fatalf("the Undo under the ended grant: %+v", r)
	}
}

// A Like and its Undo dispatched at the same moment always end with the
// Like stored once and undone, whichever commits first: the identity lock
// orders them, so the early Undo's tombstone is seen by the Like, or the
// Undo finds the Like. Two dispatches of one Like store it once.
func TestApplyLike_ConcurrentLikeUndoAndRepeat(t *testing.T) {
	f := newConvFx(t, "NULL")
	for i := 0; i < 12; i++ {
		like := f.likeOf(f.grant, f.post, f.alice())
		undo := f.undoOf(like.ID, f.grant, f.alice())
		start := make(chan struct{})
		var wg sync.WaitGroup
		decs := make([]inbox.ConversationDecision, 3)
		errs := make([]error, 3)
		for k, run := range []func() (inbox.ConversationDecision, error){
			func() (inbox.ConversationDecision, error) {
				return f.svc.ApplyLike(context.Background(), f.peerID, like)
			},
			func() (inbox.ConversationDecision, error) {
				return f.svc.ApplyLike(context.Background(), f.peerID, like)
			},
			func() (inbox.ConversationDecision, error) {
				return f.svc.ApplyLikeUndo(context.Background(), f.peerID, undo)
			},
		} {
			wg.Add(1)
			go func(k int, run func() (inbox.ConversationDecision, error)) {
				defer wg.Done()
				<-start
				decs[k], errs[k] = run()
			}(k, run)
		}
		close(start)
		wg.Wait()
		for k := range decs {
			if errs[k] != nil || !decs[k].Applied {
				t.Fatalf("round %d, dispatch %d: %+v %v", i, k, decs[k], errs[k])
			}
		}
		if r := f.likeRow(like.ID); !r.found || !r.undone || r.undoneBy != undo.ID {
			t.Fatalf("round %d: %+v; want the Like stored once, undone by its Undo", i, r)
		}
	}
	if all, live := f.likeCount(); all != 12 || live != 0 {
		t.Fatalf("%d Likes, %d live; want 12 stored, none live", all, live)
	}
}

// The association of a Like is the record the read rule shows: its
// conversation is visible only while the grant stays live at comment scope.
// After a downgrade to view the record still reads but its conversation
// does not, and no new Like is received; after the author's retraction of
// the post the record is not read at all, its stored Likes are untouched
// (still associated with that record only) and no new Like is received.
func TestApplyLike_AssociationFollowsTheReadRule(t *testing.T) {
	f := newConvFx(t, "NULL")
	caller := f.commenter()
	id := f.receivedID()
	like := f.likeOf(f.grant, f.post, f.alice())
	wantApplied(t, "the Like", f.applyLike(like))
	if code, visible := f.conversationVisible(caller, id); code != http.StatusOK || !visible {
		t.Fatalf("at comment scope: %d visible %v", code, visible)
	}
	f.exec(`UPDATE federation_inbound_grants SET scope = 'view' WHERE peer_id = $1 AND grant_activity_uri = $2`, f.peerID, f.grant)
	if code, visible := f.conversationVisible(caller, id); code != http.StatusOK || visible {
		t.Fatalf("after a downgrade to view: %d visible %v", code, visible)
	}
	wantRefused(t, "a Like after the downgrade", f.applyLike(f.likeOf(f.grant, f.post, f.alice())), federation.InboxStatusAudienceRefused)
	f.exec(`UPDATE federation_inbound_grants SET scope = 'comment' WHERE peer_id = $1 AND grant_activity_uri = $2`, f.peerID, f.grant)
	if dec := f.decide(f.svc.ApplyPostRetraction, f.retraction(f.grant, f.post, f.alice())); !dec.Applied {
		t.Fatalf("the retraction: %+v", dec)
	}
	if code, _ := f.conversationVisible(caller, id); code != http.StatusNotFound {
		t.Fatalf("the retracted record reads %d", code)
	}
	wantRefused(t, "a Like after the retraction", f.applyLike(f.likeOf(f.grant, f.post, f.alice())), federation.InboxStatusConversationInvalid)
	if r := f.likeRow(like.ID); !r.found || r.post != id || r.undone {
		t.Fatalf("the stored Like after the retraction: %+v", r)
	}
	if all, _ := f.likeCount(); all != 1 {
		t.Fatalf("%d Likes stored", all)
	}
}

// A Like and an early Undo dispatched while their pending aa:Share is being
// applied (duringGrantApply) decide only once that apply has committed: the
// Like waits for the grant's snapshot (awaiting_post), never refused for a
// missing grant, and the Undo is a tombstone under the grant applied
// meanwhile, so the Like, once the snapshot is stored, is stored undone.
func TestApplyLike_GrantAppliedDuringDispatch(t *testing.T) {
	f := newConvFx(t, "NULL")
	post, grant := f.newPost(), f.origin+"/activities/"+uuid.NewString()
	f.admitShare(grant, post, f.alice())
	like := f.likeOf(grant, post, f.alice())
	dec := f.duringGrantApply(grant, post, "comment", func() (inbox.ConversationDecision, error) {
		return f.svc.ApplyLike(context.Background(), f.peerID, like)
	})
	wantWait(t, "the Like during the grant apply", dec, "awaiting_post", grant)

	post2, grant2 := f.newPost(), f.origin+"/activities/"+uuid.NewString()
	f.admitShare(grant2, post2, f.alice())
	like2 := f.likeOf(grant2, post2, f.alice())
	undo := f.undoOf(like2.ID, grant2, f.alice())
	dec = f.duringGrantApply(grant2, post2, "comment", func() (inbox.ConversationDecision, error) {
		return f.svc.ApplyLikeUndo(context.Background(), f.peerID, undo)
	})
	wantApplied(t, "the Undo during the grant apply", dec)
	if f.likeTombstones(like2.ID) != 1 {
		t.Fatal("no tombstone under the grant applied meanwhile")
	}
	f.storeBootstrap(grant2, post2, f.alice(), time.Now().UTC(), "Harbour")
	wantApplied(t, "the Like after the snapshot", f.applyLike(like2))
	if r := f.likeRow(like2.ID); !r.found || !r.undone {
		t.Fatalf("the Like after its early Undo: %+v", r)
	}
}
