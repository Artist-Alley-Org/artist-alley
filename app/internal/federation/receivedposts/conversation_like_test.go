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
	"strconv"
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

// countText is conversation_like_count as a failure message shows it.
func countText(n *int) string {
	if n == nil {
		return "omitted"
	}
	return strconv.Itoa(*n)
}

// likeCountRead is the received-post API's answer to caller for id: the
// status, Cache-Control, whether the conversation is visible and
// conversation_like_count (nil when the answer omits it).
func (f *convFx) likeCountRead(caller int64, id uuid.UUID) (code int, cacheControl string, visible bool, count *int) {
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
		Count   *int `json:"conversation_like_count"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &out)
	return w.Code, w.Header().Get("Cache-Control"), out.Visible, out.Count
}

// wantLikeCount fails unless caller's read of id is a no-store 200 with a
// visible conversation and conversation_like_count n.
func (f *convFx) wantLikeCount(what string, caller int64, id uuid.UUID, n int) {
	f.t.Helper()
	code, cc, visible, count := f.likeCountRead(caller, id)
	if code != http.StatusOK || cc != "no-store" || !visible || count == nil || *count != n {
		f.t.Fatalf("%s: %d %q visible %v count %s; want a visible count of %d", what, code, cc, visible, countText(count), n)
	}
}

// The read shows conversation_like_count with the conversation, from the
// same snapshot: the number of distinct origin actors with an active Like of
// exactly this record under its own grant. Zero is shown; several active
// Likes of one actor count once; an undone Like is not counted; a Like
// under another grant of the same post (with its own record), a row naming
// another grant, and a local user's own Like of the post are never counted.
// A view-only answer omits the count, and an expired, revoked or retracted
// grant reads as the same 404 with no count.
func TestGetReceivedPost_ConversationLikeCount(t *testing.T) {
	f := newConvFx(t, "NULL")
	caller := f.commenter()
	id := f.receivedID()
	f.wantLikeCount("before any Like", caller, id, 0)

	a1 := f.likeOf(f.grant, f.post, f.alice())
	a2 := f.likeOf(f.grant, f.post, f.alice())
	b1 := f.likeOf(f.grant, f.post, f.bob())
	for _, l := range []*federation.Envelope{a1, a2, b1} {
		wantApplied(t, "a Like", f.applyLike(l))
	}
	f.wantLikeCount("two Likes by alice and one by bob", caller, id, 2)

	// Another live, peer-wide comment grant of the same post, from another
	// of the peer's users, with its own record: its Like is its own.
	other := f.origin + "/activities/" + uuid.NewString()
	f.exec(`INSERT INTO federation_inbound_grants
		 (peer_id, grant_activity_uri, grantor_actor_uri, object_kind, object_uri, scope, state)
		 VALUES ($1, $2, $3, 'post', $4, 'comment', 'live')`, f.peerID, other, f.origin+"/users/second-sharer", f.post)
	var otherID uuid.UUID
	if err := f.pool.QueryRow(context.Background(), `INSERT INTO federation_received_posts
		 (peer_id, grant_activity_uri, object_uri, author_actor_uri, title, description, sensitivity,
		  comments_enabled, published_at, updated_at, logical_digest)
		 VALUES ($1, $2, $3, $4, 'Harbour', 'Lighting pass.', 'public', TRUE, now(), now(), 'fixture') RETURNING id`,
		f.peerID, other, f.post, f.alice()).Scan(&otherID); err != nil {
		t.Fatal(err)
	}
	carol := f.origin + "/users/carol"
	wantApplied(t, "carol's Like under the other grant", f.applyLike(f.likeOf(other, f.post, carol)))
	f.wantLikeCount("the other grant's record", caller, otherID, 1)
	f.wantLikeCount("after a Like under another grant", caller, id, 2)
	// A row of this record that names another grant is not this grant's.
	f.exec(`INSERT INTO federation_received_conversation_likes
		 (received_post_id, peer_id, activity_uri, grant_activity_uri, actor_uri, logical_digest)
		 VALUES ($1, $2, $3, $4, $5, 'fixture')`, id, f.peerID, f.origin+"/activities/"+uuid.NewString(), other, carol)
	f.wantLikeCount("with a row naming another grant", caller, id, 2)
	// The caller's own Like of the received post is not an origin Like.
	if authorized, recorded, _ := f.like(caller, id); !authorized || !recorded {
		t.Fatalf("the caller's own Like: authorized %v recorded %v", authorized, recorded)
	}
	f.wantLikeCount("after the caller's own Like", caller, id, 2)

	wantApplied(t, "bob's Undo", f.applyUndo(f.undoOf(b1.ID, f.grant, f.bob())))
	f.wantLikeCount("after bob's Undo", caller, id, 1)
	wantApplied(t, "alice's first Undo", f.applyUndo(f.undoOf(a1.ID, f.grant, f.alice())))
	f.wantLikeCount("alice with one Like still active", caller, id, 1)
	wantApplied(t, "alice's second Undo", f.applyUndo(f.undoOf(a2.ID, f.grant, f.alice())))
	f.wantLikeCount("after every Undo", caller, id, 0)
	wantApplied(t, "bob likes again", f.applyLike(f.likeOf(f.grant, f.post, f.bob())))
	f.wantLikeCount("bob's new Like", caller, id, 1)

	// View scope: the post reads, without its conversation or a count.
	f.exec(`UPDATE federation_inbound_grants SET scope = 'view' WHERE peer_id = $1 AND grant_activity_uri = $2`, f.peerID, f.grant)
	if code, cc, visible, count := f.likeCountRead(caller, id); code != http.StatusOK || cc != "no-store" || visible || count != nil {
		t.Fatalf("after a downgrade to view: %d %q visible %v count %s; want no conversation and no count", code, cc, visible, countText(count))
	}
	f.exec(`UPDATE federation_inbound_grants SET scope = 'comment' WHERE peer_id = $1 AND grant_activity_uri = $2`, f.peerID, f.grant)
	f.wantLikeCount("back at comment scope", caller, id, 1)

	refused := func(what string, rid uuid.UUID) {
		t.Helper()
		if code, cc, _, count := f.likeCountRead(caller, rid); code != http.StatusNotFound || cc != "no-store" || count != nil {
			t.Fatalf("%s: %d %q count %s; want the no-store 404 with no count", what, code, cc, countText(count))
		}
	}
	f.exec(`UPDATE federation_inbound_grants SET expires_at = now() - interval '1 minute' WHERE peer_id = $1 AND grant_activity_uri = $2`, f.peerID, f.grant)
	refused("after the grant expired", id)
	f.exec(`UPDATE federation_inbound_grants SET expires_at = NULL WHERE peer_id = $1 AND grant_activity_uri = $2`, f.peerID, f.grant)
	f.wantLikeCount("the grant live again", caller, id, 1)
	if dec := f.decide(f.svc.ApplyPostRetraction, f.retraction(other, f.post, f.alice())); !dec.Applied {
		t.Fatalf("the retraction under the other grant: %+v", dec)
	}
	refused("the other grant's retracted record", otherID)
	f.wantLikeCount("this record after the other grant's retraction", caller, id, 1)
	f.endGrant(f.grant)
	refused("after the grant was revoked", id)
}

// likeAssocAt is the association of this peer's Like likeID with the
// received post post of grant: how many (0 or 1), whether it is undone and
// by which Undo.
func (f *convFx) likeAssocAt(likeID string, post uuid.UUID, grant string) (n int, undone bool, undoneBy string) {
	f.t.Helper()
	if err := f.pool.QueryRow(context.Background(), `SELECT count(*), COALESCE(bool_or(a.undone_at IS NOT NULL), FALSE), COALESCE(max(a.undo_activity_uri), '')
		  FROM federation_received_conversation_like_associations a JOIN federation_received_conversation_likes l ON l.id = a.like_id
		 WHERE l.peer_id = $1 AND l.activity_uri = $2 AND a.received_post_id = $3 AND a.grant_activity_uri = $4`,
		f.peerID, likeID, post, grant).Scan(&n, &undone, &undoneBy); err != nil {
		f.t.Fatal(err)
	}
	return n, undone, undoneBy
}

// likeAssociations is how many associations this peer's Like likeID has.
func (f *convFx) likeAssociations(likeID string) int {
	f.t.Helper()
	var n int
	if err := f.pool.QueryRow(context.Background(), `SELECT count(*) FROM federation_received_conversation_like_associations a
		  JOIN federation_received_conversation_likes l ON l.id = a.like_id WHERE l.peer_id = $1 AND l.activity_uri = $2`,
		f.peerID, likeID).Scan(&n); err != nil {
		f.t.Fatal(err)
	}
	return n
}

// likeRootUndo is whether the Like's own row (its compatibility columns)
// is undone, and by which Undo.
func (f *convFx) likeRootUndo(likeID string) (undone bool, undoneBy string) {
	f.t.Helper()
	var by *string
	if err := f.pool.QueryRow(context.Background(), `SELECT undone_at IS NOT NULL, undo_activity_uri FROM federation_received_conversation_likes
		 WHERE peer_id = $1 AND activity_uri = $2`, f.peerID, likeID).Scan(&undone, &by); err != nil {
		f.t.Fatal(err)
	}
	if by != nil {
		undoneBy = *by
	}
	return undone, undoneBy
}

// One logical Like, two exact grants (#1608, ADR 0108 "One activity,
// several audiences"): the fixture's peer-wide comment grant of the post
// and the successor that supersedes it in the same tuple, applied one after
// the other. The same Like applied under each is one root with two
// associations; each grant's reader counts it through its own. The Undo of
// the original after its grant ended undoes the original's association
// only (and the root's mirror of it); the successor still counts it. A
// repeated Like never resets an Undo or a live association, another
// activity under the id is refused, another actor's or another object's
// Undo is refused, and the successor's association survives the removal of
// the first received post.
func TestApplyLike_OriginalAndSuccessorGrants(t *testing.T) {
	f := newConvFx(t, "NULL")
	reader, actor, original, originalPost := f.commenter(), f.alice(), f.grant, f.receivedID()
	like := f.likeOf(original, f.post, actor)
	wantApplied(t, "Like under the original", f.applyLike(like))
	wantApplied(t, "repeated Like under the original", f.applyLike(like))
	f.wantLikeCount("the original", reader, originalPost, 1)

	next, _ := f.successor(original, "comment", false)
	f.storeBootstrap(next, f.post, actor, time.Now().UTC().Truncate(time.Second), "Harbour")
	nextPost := f.receivedPostOf(next)
	wantRefused(t, "Like under the ended original", f.applyLike(like), federation.InboxStatusAudienceRefused)
	wantApplied(t, "the same Like under the successor", f.applyLike(under(like, next)))
	if all, _ := f.likeCount(); all != 1 {
		t.Fatalf("%d Like roots; want one logical Like", all)
	}
	if n := f.likeAssociations(like.ID); n != 2 {
		t.Fatalf("%d associations; want one per grant", n)
	}
	if n, undone, _ := f.likeAssocAt(like.ID, nextPost, next); n != 1 || undone {
		t.Fatalf("the successor's association: %d undone %v", n, undone)
	}
	f.wantLikeCount("the successor", reader, nextPost, 1)
	other := under(like, next)
	other.Published = like.Published.Add(time.Second)
	wantRefused(t, "another activity under the Like's id", f.applyLike(other), federation.InboxStatusConversationInvalid)

	// The original's Undo after its grant ended: that association only.
	undo1 := f.undoOf(like.ID, original, actor)
	wantApplied(t, "Undo under the ended original", f.applyUndo(undo1))
	wantApplied(t, "the same Undo again", f.applyUndo(undo1))
	if n, undone, by := f.likeAssocAt(like.ID, originalPost, original); n != 1 || !undone || by != undo1.ID {
		t.Fatalf("the original's association after its Undo: %d undone %v by %q", n, undone, by)
	}
	if undone, by := f.likeRootUndo(like.ID); !undone || by != undo1.ID {
		t.Fatalf("the Like's own row does not mirror its first association: undone %v by %q", undone, by)
	}
	if _, undone, _ := f.likeAssocAt(like.ID, nextPost, next); undone {
		t.Fatal("the original's Undo undid the successor's association")
	}
	f.wantLikeCount("the successor after the original's Undo", reader, nextPost, 1)
	wantApplied(t, "repeated Like under the successor", f.applyLike(under(like, next)))
	f.wantLikeCount("the successor after a repeated Like", reader, nextPost, 1)

	// Refused, and nothing changes: another actor's Undo, an Undo under a
	// grant of another post.
	wantRefused(t, "bob's Undo under the successor", f.applyUndo(f.undoOf(like.ID, next, f.bob())), federation.InboxStatusConversationInvalid)
	elsewhere := f.grantOf(f.newPost(), "comment")
	wantRefused(t, "an Undo under a grant of another post", f.applyUndo(f.undoOf(like.ID, elsewhere, actor)), federation.InboxStatusConversationInvalid)
	if f.likeTombstones(like.ID) != 0 {
		t.Fatal("a refused Undo recorded a tombstone")
	}
	f.wantLikeCount("the successor after the refusals", reader, nextPost, 1)

	// The first received post goes: the successor's association survives
	// and its Undo applies to it, finally.
	f.exec(`DELETE FROM federation_received_posts WHERE id = $1`, originalPost)
	if n := f.likeAssociations(like.ID); n != 1 {
		t.Fatalf("%d associations after the first post went; want the successor's", n)
	}
	f.wantLikeCount("the successor after the first post went", reader, nextPost, 1)
	undo2 := f.undoOf(like.ID, next, actor)
	wantApplied(t, "Undo under the successor", f.applyUndo(undo2))
	if n, undone, by := f.likeAssocAt(like.ID, nextPost, next); n != 1 || !undone || by != undo2.ID {
		t.Fatalf("the successor's association after its Undo: %d undone %v by %q", n, undone, by)
	}
	if _, by := f.likeRootUndo(like.ID); by != undo1.ID {
		t.Fatalf("the successor's Undo changed the Like's own row: by %q", by)
	}
	f.wantLikeCount("the successor after its Undo", reader, nextPost, 0)
	wantApplied(t, "repeated Like under the successor after its Undo", f.applyLike(under(like, next)))
	if _, undone, _ := f.likeAssocAt(like.ID, nextPost, next); !undone {
		t.Fatal("a repeated Like reset the successor's Undo")
	}
	f.wantLikeCount("the successor after a repeated Like", reader, nextPost, 0)
}

// The Like is already stored under the original grant when its actor's
// Undo under the successor (applied, live, peer-wide, comment scope, of the
// same post) arrives before the successor's Like: it is the successor's
// early Undo, recorded for that grant only. The original's association and
// the Like's own row are untouched; the Like then applied under the
// successor is associated already undone, and that grant counts nothing.
// Refused and recorded nowhere: another actor's Undo, and an Undo under an
// eligible pending aa:Share (the known Like is under another grant).
func TestApplyLikeUndo_EarlyUnderAFurtherGrant(t *testing.T) {
	f := newConvFx(t, "NULL")
	reader, actor, original, originalPost := f.commenter(), f.alice(), f.grant, f.receivedID()
	like := f.likeOf(original, f.post, actor)
	wantApplied(t, "Like under the original", f.applyLike(like))
	next, _ := f.successor(original, "comment", false)
	untouched := func(what string) {
		t.Helper()
		if n, undone, _ := f.likeAssocAt(like.ID, originalPost, original); n != 1 || undone {
			t.Fatalf("%s: the original's association %d undone %v", what, n, undone)
		}
		if undone, _ := f.likeRootUndo(like.ID); undone {
			t.Fatalf("%s: the Like's own row is undone", what)
		}
	}

	wantRefused(t, "bob's Undo under the successor", f.applyUndo(f.undoOf(like.ID, next, f.bob())), federation.InboxStatusConversationInvalid)
	pending := f.origin + "/activities/" + uuid.NewString()
	f.admitShare(pending, f.newPost(), actor)
	f.pendingScope(pending, "comment")
	wantRefused(t, "an Undo under an eligible pending aa:Share", f.applyUndo(f.undoOf(like.ID, pending, actor)), federation.InboxStatusConversationInvalid)
	if f.likeTombstones(like.ID) != 0 {
		t.Fatal("a refused Undo recorded a tombstone")
	}
	untouched("after the refusals")

	undo := f.undoOf(like.ID, next, actor)
	wantApplied(t, "early Undo under the successor", f.applyUndo(undo))
	wantApplied(t, "the same early Undo again", f.applyUndo(undo))
	if n := f.likeTombstones(like.ID); n != 1 {
		t.Fatalf("%d tombstones; want the successor's", n)
	}
	untouched("after the early Undo")

	f.storeBootstrap(next, f.post, actor, time.Now().UTC().Truncate(time.Second), "Harbour")
	nextPost := f.receivedPostOf(next)
	wantApplied(t, "the Like under the successor", f.applyLike(under(like, next)))
	if n, undone, by := f.likeAssocAt(like.ID, nextPost, next); n != 1 || !undone || by != undo.ID {
		t.Fatalf("the successor's association: %d undone %v by %q; want it undone by its early Undo", n, undone, by)
	}
	if n := f.likeAssociations(like.ID); n != 2 {
		t.Fatalf("%d associations; want 2", n)
	}
	untouched("after the successor's Like")
	f.wantLikeCount("the successor", reader, nextPost, 0)
}

// An association with a received post under another grant than that
// post's own is never taken for that grant's: a Like and an Undo under that
// grant are refused, nothing is stored, and the stored row is unchanged
// (fail closed). The mismatched row is installed by the fixture; the
// receiver never writes one.
func TestApplyLike_MismatchedAssociationFailsClosed(t *testing.T) {
	f := newConvFx(t, "NULL")
	actor, original := f.alice(), f.grant
	like := f.likeOf(original, f.post, actor)
	wantApplied(t, "Like under the original", f.applyLike(like))
	next, _ := f.successor(original, "comment", false)
	f.storeBootstrap(next, f.post, actor, time.Now().UTC().Truncate(time.Second), "Harbour")
	nextPost := f.receivedPostOf(next)
	f.exec(`INSERT INTO federation_received_conversation_like_associations (like_id, received_post_id, grant_activity_uri)
		 SELECT id, $3, $4 FROM federation_received_conversation_likes WHERE peer_id = $1 AND activity_uri = $2`,
		f.peerID, like.ID, nextPost, original)
	wantRefused(t, "Like under the successor", f.applyLike(under(like, next)), federation.InboxStatusConversationInvalid)
	wantRefused(t, "Undo under the successor", f.applyUndo(f.undoOf(like.ID, next, actor)), federation.InboxStatusConversationInvalid)
	if n, undone, _ := f.likeAssocAt(like.ID, nextPost, original); n != 1 || undone {
		t.Fatalf("the mismatched row changed: %d undone %v", n, undone)
	}
	if n, _, _ := f.likeAssocAt(like.ID, nextPost, next); n != 0 {
		t.Fatal("a successor association was written")
	}
	if f.likeTombstones(like.ID) != 0 {
		t.Fatal("a refused Undo recorded a tombstone")
	}
}
