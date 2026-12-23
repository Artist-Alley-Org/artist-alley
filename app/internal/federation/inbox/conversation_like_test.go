// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// #1608, spec v1 §16.8: a conversation Like (a Like of the post a peer
// shared, carrying aa:audience) and its Undo, end to end on the real test
// database: signed receipt through the production PostInbox and
// PostInboxBatch, the production dispatcher with the production
// conversation receiver (receivedposts.Service), and the received-post
// read API. Skips without AA_DB_PASSWORD, like every handler test.

package inbox_test

import (
	"context"
	"encoding/json"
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

	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/inboundgrants"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/inbox"
)

// convLike is a signed conversation Like of post under audience by actor,
// published at.
func (fx *revisionFx) convLike(id, audience, post, actor string, at time.Time) []byte {
	fx.t.Helper()
	return fx.signed(map[string]any{
		"@context": federation.ContextV1, "type": "Like", "id": id, "actor": actor,
		"published": at.UTC().Format(time.RFC3339Nano), "object": post, federation.MemberAudience: audience,
		"signature": map[string]string{"type": "Ed25519", "publicKey": actor + "#main-key", "value": "AAAAAAAAAAAA"},
	})
}

// convUndo is a signed Undo of the Like likeID under audience by actor.
func (fx *revisionFx) convUndo(id, likeID, audience, actor string) []byte {
	fx.t.Helper()
	return fx.signed(map[string]any{
		"@context": federation.ContextV1, "type": "Undo", "id": id, "actor": actor,
		"published": time.Now().UTC().Format(time.RFC3339Nano), "object": likeID,
		"object_type": "Like", federation.MemberAudience: audience,
		"signature": map[string]string{"type": "Ed25519", "publicKey": actor + "#main-key", "value": "AAAAAAAAAAAA"},
	})
}

func (fx *revisionFx) signed(env map[string]any) []byte {
	fx.t.Helper()
	b, err := json.Marshal(env)
	if err != nil {
		fx.t.Fatal(err)
	}
	return fx.signEnvelope(b)
}

// liked is the stored conversation Like likeID: the received post and grant
// it is associated with, whether it is undone; ok false when none.
func (fx *revisionFx) liked(likeID string) (post uuid.UUID, grant string, undone, ok bool) {
	fx.t.Helper()
	err := fx.pool.QueryRow(context.Background(), `SELECT received_post_id, grant_activity_uri, undone_at IS NOT NULL
		 FROM federation_received_conversation_likes WHERE peer_id = $1 AND activity_uri = $2`, fx.peerID, likeID).Scan(&post, &grant, &undone)
	return post, grant, undone, err == nil
}

// convLikes is the number of conversation Likes and Undo tombstones of the
// peer.
func (fx *revisionFx) convLikes() (likes, tombstones int) {
	fx.t.Helper()
	if err := fx.pool.QueryRow(context.Background(), `SELECT
		  (SELECT count(*) FROM federation_received_conversation_likes WHERE peer_id = $1),
		  (SELECT count(*) FROM federation_received_conversation_like_tombstones WHERE peer_id = $1)`, fx.peerID).Scan(&likes, &tombstones); err != nil {
		fx.t.Fatal(err)
	}
	return likes, tombstones
}

// bootstrapped receives and applies a bootstrap of a new post at scope.
func (fx *revisionFx) bootstrapped(scope string, at time.Time) (post, grant string) {
	fx.t.Helper()
	post, grant = fx.newPost(), fx.newID()
	fx.receive(fx.share(grant, post, scope, fx.snap(post, fx.alice(), at, "Harbour")), http.StatusAccepted)
	fx.mustDispatch(grant, inbox.OutcomeProcessed)
	return post, grant
}

// A conversation Like is received by both ingresses, stored without any
// local object reference, and applied by the dispatcher to the received
// post of exactly its grant, which the API reads with its conversation; a
// replay answers 200 / replayed and stores nothing more, a repeat with other
// content or another audience is refused. Its Undo, by the batch ingress,
// undoes exactly it. None of this reaches the SocialPoster (the local likes
// and their notifications), while a base Like of a local post and a base
// Undo still do. Another grant's record and the local posts and comments
// are untouched.
func TestConversationLike_SignedReceiptDispatchAndUndo(t *testing.T) {
	fx := newRevisionFx(t)
	fx.trustBob()
	poster := &countingUndoPoster{}
	fx.d.SetSocialPoster(poster)
	base := time.Now().UTC().Add(time.Hour).Truncate(time.Second)
	post, grant := fx.bootstrapped("comment", base)
	id, _, _ := fx.record(grant)
	// The same post granted by another grantor, with its own record.
	second := fx.newID()
	fx.receive(fx.shareEnvelope(federation.ActivityAAShare, second, post, map[string]any{"actor": fx.bob(),
		"object_kind": "post", "target_peer": shareLocal, "scope": "comment",
		federation.MemberPost: fx.snap(post, fx.alice(), base, "Harbour")}), http.StatusAccepted)
	fx.mustDispatch(second, inbox.OutcomeProcessed)
	before := fx.otherState(grant)

	like := fx.newID()
	signed := fx.convLike(like, grant, post, fx.alice(), base)
	fx.receive(signed, http.StatusAccepted)
	if row, _ := fx.storedRow(like); row.ObjectKind != nil || row.ObjectID.Valid {
		t.Fatalf("the conversation Like was stored with a local object reference: %v %v", row.ObjectKind, row.ObjectID)
	}
	fx.mustDispatch(like, inbox.OutcomeProcessed)
	if p, g, undone, ok := fx.liked(like); !ok || p != id || g != grant || undone {
		t.Fatalf("the stored Like: %s %s undone %v (%v); want the record %s under %s", p, g, undone, ok, id, grant)
	}
	if visible, _ := fx.conversation(id); !visible {
		t.Fatal("the Like's record has no visible conversation")
	}

	// A replay by either ingress: answered, stored once.
	fx.receive(signed, http.StatusOK)
	if res := fx.postBatch(signed); res[0].Status != "replayed" {
		t.Fatalf("batch replay: %+v", res[0])
	}
	if n := fx.countRows(like); n != 1 {
		t.Fatalf("%d inbox rows for one Like", n)
	}
	for _, c := range []struct {
		what   string
		env    []byte
		code   int
		reason federation.InboxStatus
	}{
		{"other content", fx.convLike(like, grant, post, fx.alice(), base.Add(time.Second)), http.StatusBadRequest, federation.InboxStatusConversationInvalid},
	} {
		rr := fx.postSingle(c.env)
		if rr.Code != c.code {
			t.Fatalf("%s: %d %s", c.what, rr.Code, rr.Body.String())
		}
		assertReasonInBody(t, rr.Body.Bytes(), c.reason)
		if res := fx.postBatch(c.env); res[0].Status != "rejected" || res[0].Reason != string(c.reason) {
			t.Fatalf("%s, batch: %+v", c.what, res[0])
		}
	}
	if likes, _ := fx.convLikes(); likes != 1 {
		t.Fatalf("%d Likes stored", likes)
	}

	// #1608: the same Like under another live peer-wide comment grant of the
	// same post is that grant's claim: answered as a replay by either
	// ingress, stored once as one exact secondary record beside the one
	// stored primary, never as another primary.
	underSecond := fx.convLike(like, second, post, fx.alice(), base)
	if rr := fx.postSingle(underSecond); rr.Code != http.StatusOK {
		t.Fatalf("another grant of the same post: %d %s; want 200", rr.Code, rr.Body.String())
	}
	if res := fx.postBatch(underSecond); res[0].ActivityURI != like || res[0].Status != "replayed" || res[0].Reason != "" {
		t.Fatalf("another grant of the same post, batch: %+v; want replayed", res[0])
	}
	if n := fx.countRows(like); n != 1 {
		t.Fatalf("%d inbox rows for one Like; want the one primary", n)
	}
	var receipts, claims int
	var claimGrant string
	if err := fx.pool.QueryRow(context.Background(), `SELECT
		  (SELECT count(*) FROM federation_inbox_conversation_receipts r JOIN federation_inbox i ON i.id = r.inbox_id WHERE i.activity_uri = $1),
		  (SELECT count(*) FROM federation_inbox_conversation_claims c JOIN federation_inbox i ON i.id = c.inbox_id WHERE i.activity_uri = $1),
		  COALESCE((SELECT max(c.grant_activity_uri) FROM federation_inbox_conversation_claims c JOIN federation_inbox i ON i.id = c.inbox_id WHERE i.activity_uri = $1), '')`,
		like).Scan(&receipts, &claims, &claimGrant); err != nil {
		t.Fatal(err)
	}
	if receipts != 2 || claims != 1 || claimGrant != second {
		t.Fatalf("%d receipts, %d claims under %q; want the primary's and the second grant's receipt and one claim under it", receipts, claims, claimGrant)
	}
	if likes, _ := fx.convLikes(); likes != 1 {
		t.Fatalf("%d Likes stored after the second grant's delivery", likes)
	}

	// The Undo, by the batch ingress, and its replay.
	undo := fx.newID()
	undoEnv := fx.convUndo(undo, like, grant, fx.alice())
	if res := fx.postBatch(undoEnv); res[0].ActivityURI != undo || res[0].Status != "accepted" {
		t.Fatalf("batch Undo: %+v", res[0])
	}
	fx.mustDispatch(undo, inbox.OutcomeProcessed)
	if _, _, undone, _ := fx.liked(like); !undone {
		t.Fatal("the Undo did not undo the Like")
	}
	fx.receive(undoEnv, http.StatusOK)
	if after := fx.otherState(grant); after != before {
		t.Fatalf("the Like changed another record, the comments or local content\nbefore %s\nafter  %s", before, after)
	}
	if poster.likes.Load() != 0 || poster.undos.Load() != 0 {
		t.Fatalf("the conversation Like reached the SocialPoster: %d likes, %d undos", poster.likes.Load(), poster.undos.Load())
	}

	// The base routes are unchanged: a Like of a local post and an Undo
	// with no aa:audience go to the SocialPoster.
	baseLike := fx.newID()
	fx.receive(fx.signed(map[string]any{
		"@context": federation.ContextV1, "type": "Like", "id": baseLike, "actor": fx.alice(),
		"published": base.Format(time.RFC3339Nano), "object": shareLocal + "/posts/" + uuid.NewString(),
		"signature": map[string]string{"type": "Ed25519", "publicKey": fx.alice() + "#main-key", "value": "AAAAAAAAAAAA"},
	}), http.StatusAccepted)
	fx.mustDispatch(baseLike, inbox.OutcomeProcessed)
	baseUndo := fx.newID()
	fx.receive(fx.signed(map[string]any{
		"@context": federation.ContextV1, "type": "Undo", "id": baseUndo, "actor": fx.alice(),
		"published": base.Format(time.RFC3339Nano), "object": baseLike, "object_type": "Like",
		"signature": map[string]string{"type": "Ed25519", "publicKey": fx.alice() + "#main-key", "value": "AAAAAAAAAAAA"},
	}), http.StatusAccepted)
	fx.mustDispatch(baseUndo, inbox.OutcomeProcessed)
	if poster.likes.Load() != 1 || poster.undos.Load() != 1 {
		t.Fatalf("the base Like and Undo reached the SocialPoster %d and %d times; want 1 and 1", poster.likes.Load(), poster.undos.Load())
	}
	if likes, tombs := fx.convLikes(); likes != 1 || tombs != 0 {
		t.Fatalf("the base Like and Undo touched the conversation Likes: %d %d", likes, tombs)
	}
}

// Refused at receipt by both ingresses with the reason §16.8 gives, and
// nothing stored: a peer without the profile, an aa:audience naming no
// admitted aa:Share or one of another post, a view grant (it lets a local
// user like the post, never receive the peer's Likes), an ended grant, an
// Undo under an ended grant naming no Like this receiver accepted
// (audience_refused), and one of another actor naming the accepted Like
// (conversation_invalid, as its dispatch would decide).
func TestConversationLike_ReceiptRefusals(t *testing.T) {
	fx := newRevisionFx(t)
	fx.trustBob()
	base := time.Now().UTC().Add(time.Hour).Truncate(time.Second)
	post, grant := fx.bootstrapped("comment", base)
	viewPost, view := fx.bootstrapped("view", base)
	otherPost, _ := fx.bootstrapped("comment", base)
	endedPost, ended := fx.bootstrapped("comment", base)
	accepted := fx.newID()
	fx.receive(fx.convLike(accepted, ended, endedPost, fx.alice(), base), http.StatusAccepted)
	fx.mustDispatch(accepted, inbox.OutcomeProcessed)
	if _, err := fx.pool.Exec(context.Background(), `UPDATE federation_inbound_grants SET state = 'ended', end_reason = 'revoked', ended_at = now()
		 WHERE peer_id = $1 AND grant_activity_uri = $2`, fx.peerID, ended); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		what   string
		build  func() []byte
		code   int
		reason federation.InboxStatus
	}{
		{"naming no admitted aa:Share", func() []byte { return fx.convLike(fx.newID(), fx.newID(), post, fx.alice(), base) },
			http.StatusUnprocessableEntity, federation.InboxStatusAudienceRefused},
		{"of another post", func() []byte { return fx.convLike(fx.newID(), grant, otherPost, fx.alice(), base) },
			http.StatusUnprocessableEntity, federation.InboxStatusAudienceRefused},
		{"under a view grant", func() []byte { return fx.convLike(fx.newID(), view, viewPost, fx.alice(), base) },
			http.StatusUnprocessableEntity, federation.InboxStatusAudienceRefused},
		{"under an ended grant", func() []byte { return fx.convLike(fx.newID(), ended, endedPost, fx.alice(), base) },
			http.StatusUnprocessableEntity, federation.InboxStatusAudienceRefused},
		{"an Undo under an ended grant naming no accepted Like", func() []byte { return fx.convUndo(fx.newID(), fx.newID(), ended, fx.alice()) },
			http.StatusUnprocessableEntity, federation.InboxStatusAudienceRefused},
		{"an Undo under an ended grant by another actor", func() []byte { return fx.convUndo(fx.newID(), accepted, ended, fx.bob()) },
			http.StatusBadRequest, federation.InboxStatusConversationInvalid},
		{"of a post on another origin", func() []byte {
			return fx.convLike(fx.newID(), grant, shareLocal+"/posts/"+uuid.NewString(), fx.alice(), base)
		},
			http.StatusBadRequest, federation.InboxStatusConversationInvalid},
	}
	run := func(c struct {
		what   string
		build  func() []byte
		code   int
		reason federation.InboxStatus
	}) {
		t.Helper()
		single, batch := c.build(), c.build()
		rr := fx.postSingle(single)
		if rr.Code != c.code {
			t.Fatalf("%s: %d %s", c.what, rr.Code, rr.Body.String())
		}
		assertReasonInBody(t, rr.Body.Bytes(), c.reason)
		if res := fx.postBatch(batch); res[0].Status != "rejected" || res[0].Reason != string(c.reason) {
			t.Fatalf("%s, batch: %+v", c.what, res[0])
		}
		for _, env := range [][]byte{single, batch} {
			if n := fx.countRows(activityIDOf(t, env)); n != 0 {
				t.Fatalf("%s stored %d rows", c.what, n)
			}
		}
	}
	for _, c := range cases {
		run(c)
	}
	// The actor's own Undo of the Like accepted under the ended grant is
	// admitted and applied (§16.8 Retraction).
	undo := fx.newID()
	fx.receive(fx.convUndo(undo, accepted, ended, fx.alice()), http.StatusAccepted)
	fx.mustDispatch(undo, inbox.OutcomeProcessed)
	if _, _, undone, _ := fx.liked(accepted); !undone {
		t.Fatal("the Undo under the ended grant did not undo the accepted Like")
	}
	// Without the profile.
	fx.withProfiles(federation.ProfileShareLifecycle1)
	run(struct {
		what   string
		build  func() []byte
		code   int
		reason federation.InboxStatus
	}{"without the profile", func() []byte { return fx.convLike(fx.newID(), grant, post, fx.alice(), base) },
		http.StatusUnprocessableEntity, federation.InboxStatusProfileNotNegotiated})
	fx.withProfiles(bothProfiles...)
	if likes, tombs := fx.convLikes(); likes != 1 || tombs != 0 {
		t.Fatalf("refusals stored %d Likes and %d tombstones", likes, tombs)
	}
}

// A Like under a pending aa:Share waits for its grant (awaiting_grant)
// without counting an attempt, is woken when the bootstrap applies the
// grant and stores its snapshot, and then applies. An Undo dispatched
// before its Like (reordered) never waits: it is a tombstone for that peer,
// actor, Like id and grant, and the Like then applies already undone.
// Another actor's early Undo suppresses nothing. A Like waiting for a
// snapshot that its author's retraction arrived first for is refused when
// the bootstrap stores the record retracted: a retracted post acquires no
// Like.
func TestConversationLike_PendingWakeAndReorder(t *testing.T) {
	fx := newRevisionFx(t)
	fx.trustBob()
	base := time.Now().UTC().Add(time.Hour).Truncate(time.Second)
	post, grant := fx.newPost(), fx.newID()
	fx.receive(fx.share(grant, post, "comment", fx.snap(post, fx.alice(), base, "Harbour")), http.StatusAccepted)

	like := fx.newID()
	fx.receive(fx.convLike(like, grant, post, fx.alice(), base), http.StatusAccepted)
	fx.mustDispatch(like, inbox.OutcomeDeferred)
	if reason, on, _, ok := fx.wait(like); !ok || reason != "awaiting_grant" || on != grant {
		t.Fatalf("the Like under a pending aa:Share waits %q on %q (%v)", reason, on, ok)
	}
	if row, _ := fx.storedRow(like); row.DispatchAttempts != 0 {
		t.Fatalf("the waiting Like counted %d attempts", row.DispatchAttempts)
	}
	// The reordered pair: the Undo first, then its Like.
	early := fx.newID()
	earlyUndo := fx.newID()
	fx.receive(fx.convUndo(earlyUndo, early, grant, fx.alice()), http.StatusAccepted)
	fx.mustDispatch(earlyUndo, inbox.OutcomeProcessed)
	if _, _, _, ok := fx.wait(earlyUndo); ok {
		t.Fatal("the Undo waits")
	}
	// Bob's early Undo of a Like alice sends next.
	alices := fx.newID()
	bobUndo := fx.newID()
	fx.receive(fx.convUndo(bobUndo, alices, grant, fx.bob()), http.StatusAccepted)
	fx.mustDispatch(bobUndo, inbox.OutcomeProcessed)

	fx.mustDispatch(grant, inbox.OutcomeProcessed)
	id, _, _ := fx.record(grant)
	if _, _, due, ok := fx.wait(like); !ok || !due {
		t.Fatalf("the waiting Like was not woken by the bootstrap (due %v, %v)", due, ok)
	}
	fx.mustDispatch(like, inbox.OutcomeProcessed)
	if p, _, undone, ok := fx.liked(like); !ok || p != id || undone {
		t.Fatalf("the woken Like: %s undone %v (%v)", p, undone, ok)
	}
	fx.receive(fx.convLike(early, grant, post, fx.alice(), base), http.StatusAccepted)
	fx.mustDispatch(early, inbox.OutcomeProcessed)
	if _, _, undone, ok := fx.liked(early); !ok || !undone {
		t.Fatalf("the Like after its early Undo: undone %v (%v)", undone, ok)
	}
	fx.receive(fx.convLike(alices, grant, post, fx.alice(), base), http.StatusAccepted)
	fx.mustDispatch(alices, inbox.OutcomeProcessed)
	if _, _, undone, ok := fx.liked(alices); !ok || undone {
		t.Fatalf("bob's early Undo suppressed alice's Like: undone %v (%v)", undone, ok)
	}

	// The retraction first, under a pending aa:Share: the waiting Like is
	// refused once the bootstrap stores the record retracted.
	gonePost, gone := fx.newPost(), fx.newID()
	fx.receive(fx.share(gone, gonePost, "comment", fx.snap(gonePost, fx.alice(), base, "Gone")), http.StatusAccepted)
	waiting := fx.newID()
	fx.receive(fx.convLike(waiting, gone, gonePost, fx.alice(), base), http.StatusAccepted)
	fx.mustDispatch(waiting, inbox.OutcomeDeferred)
	del := fx.newID()
	fx.receive(fx.retraction(del, gone, gonePost, fx.alice(), base.Add(time.Minute), nil), http.StatusAccepted)
	fx.mustDispatch(del, inbox.OutcomeProcessed)
	fx.mustDispatch(gone, inbox.OutcomeProcessed)
	if by, ok := fx.retractedBy(gone); !ok || by != del {
		t.Fatalf("the bootstrap after the retraction: %q (%v)", by, ok)
	}
	fx.rejectedWith(waiting, federation.InboxStatusConversationInvalid)
	if _, _, _, ok := fx.liked(waiting); ok {
		t.Fatal("a Like was stored on a retracted post")
	}
}

// An Undo of a conversation Like is decided at receipt the way its
// dispatch decides it, by both ingresses, with nothing stored when it is
// refused: a grant outside the peer-wide post slice (an asset grant, a grant
// bound to one user), an early Undo under a view grant, and under a pending
// aa:Share whose stored envelope is of an asset, named, or at view scope are
// refused with audience_refused; an Undo of a Like this receiver accepted,
// by another actor or under an eligible pending share, with
// conversation_invalid. An early Undo under a live comment grant or a
// pending peer-wide comment share is admitted and dispatched as a
// tombstone, and so is the accepted Like's actor's Undo under the other
// live comment grant of the same post (that grant's early Undo, #1608). The original actor's Undo of
// the Like accepted under a grant later downgraded or ended is admitted and
// undoes it, and a stored Undo's replay is still answered as a replay after
// its grant ended.
func TestConversationLike_UndoAdmission(t *testing.T) {
	fx := newRevisionFx(t)
	fx.trustBob()
	base := time.Now().UTC().Add(time.Hour).Truncate(time.Second)
	end := func(grant string) {
		t.Helper()
		if _, err := fx.pool.Exec(context.Background(), `UPDATE federation_inbound_grants SET state = 'ended', end_reason = 'revoked', ended_at = now()
			 WHERE peer_id = $1 AND grant_activity_uri = $2`, fx.peerID, grant); err != nil {
			t.Fatal(err)
		}
	}
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := fx.pool.Exec(context.Background(), sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	accept := func(grant, post string) string {
		t.Helper()
		like := fx.newID()
		fx.receive(fx.convLike(like, grant, post, fx.alice(), base), http.StatusAccepted)
		fx.mustDispatch(like, inbox.OutcomeProcessed)
		return like
	}
	// Applied grants.
	post, grant := fx.bootstrapped("comment", base)
	like := accept(grant, post)
	second := fx.newID()
	fx.receive(fx.shareEnvelope(federation.ActivityAAShare, second, post, map[string]any{"actor": fx.bob(),
		"object_kind": "post", "target_peer": shareLocal, "scope": "comment",
		federation.MemberPost: fx.snap(post, fx.alice(), base, "Harbour")}), http.StatusAccepted)
	fx.mustDispatch(second, inbox.OutcomeProcessed)
	assetGrant := fx.newID()
	fx.receive(fx.shareEnvelope(federation.ActivityAAShare, assetGrant, fx.peerURL+"/assets/"+uuid.NewString(),
		grantMembers(map[string]any{"scope": "comment"})), http.StatusAccepted)
	fx.mustDispatch(assetGrant, inbox.OutcomeProcessed)
	_, view := fx.bootstrapped("view", base)
	_, bound := fx.bootstrapped("comment", base)
	exec(`UPDATE federation_inbound_grants SET target_user_uri = $3 WHERE peer_id = $1 AND grant_activity_uri = $2`,
		fx.peerID, bound, shareLocal+"/users/one")
	// Pending aa:Shares (stored, not dispatched).
	pendingAsset := fx.newID()
	fx.receive(fx.shareEnvelope(federation.ActivityAAShare, pendingAsset, fx.peerURL+"/assets/"+uuid.NewString(),
		grantMembers(map[string]any{"scope": "comment"})), http.StatusAccepted)
	pendingNamed, namedPost := fx.newID(), fx.newPost()
	fx.receive(fx.shareEnvelope(federation.ActivityAAShare, pendingNamed, namedPost, map[string]any{"object_kind": "post",
		"target_peer": shareLocal, "scope": "comment", "target_user": shareLocal + "/users/" + fx.localUser(t)}), http.StatusAccepted)
	pendingView, viewPost := fx.newID(), fx.newPost()
	fx.receive(fx.share(pendingView, viewPost, "view", fx.snap(viewPost, fx.alice(), base, "Harbour")), http.StatusAccepted)
	pendingOK, okPost := fx.newID(), fx.newPost()
	fx.receive(fx.share(pendingOK, okPost, "comment", fx.snap(okPost, fx.alice(), base, "Harbour")), http.StatusAccepted)

	type refusal struct {
		what   string
		build  func() []byte
		code   int
		reason federation.InboxStatus
	}
	early := func(audience string, actor func() string) func() []byte {
		return func() []byte { return fx.convUndo(fx.newID(), fx.newID(), audience, actor()) }
	}
	for _, c := range []refusal{
		{"an asset grant", early(assetGrant, fx.alice), http.StatusUnprocessableEntity, federation.InboxStatusAudienceRefused},
		{"a grant bound to one user", early(bound, fx.alice), http.StatusUnprocessableEntity, federation.InboxStatusAudienceRefused},
		{"a view grant with no accepted Like", early(view, fx.alice), http.StatusUnprocessableEntity, federation.InboxStatusAudienceRefused},
		{"a pending asset share", early(pendingAsset, fx.alice), http.StatusUnprocessableEntity, federation.InboxStatusAudienceRefused},
		{"a pending named share", early(pendingNamed, fx.alice), http.StatusUnprocessableEntity, federation.InboxStatusAudienceRefused},
		{"a pending view share", early(pendingView, fx.alice), http.StatusUnprocessableEntity, federation.InboxStatusAudienceRefused},
		{"another actor's Undo of the accepted Like", func() []byte { return fx.convUndo(fx.newID(), like, grant, fx.bob()) },
			http.StatusBadRequest, federation.InboxStatusConversationInvalid},
		{"the accepted Like named under an eligible pending share", func() []byte { return fx.convUndo(fx.newID(), like, pendingOK, fx.alice()) },
			http.StatusBadRequest, federation.InboxStatusConversationInvalid},
	} {
		single, batch := c.build(), c.build()
		rr := fx.postSingle(single)
		if rr.Code != c.code {
			t.Fatalf("%s: %d %s", c.what, rr.Code, rr.Body.String())
		}
		assertReasonInBody(t, rr.Body.Bytes(), c.reason)
		if res := fx.postBatch(batch); res[0].Status != "rejected" || res[0].Reason != string(c.reason) {
			t.Fatalf("%s, batch: %+v", c.what, res[0])
		}
		for _, env := range [][]byte{single, batch} {
			if n := fx.countRows(activityIDOf(t, env)); n != 0 {
				t.Fatalf("%s stored %d rows", c.what, n)
			}
		}
	}
	if _, _, undone, _ := fx.liked(like); undone {
		t.Fatal("a refused Undo undid the Like")
	}

	// Admitted by both ingresses and dispatched the same way: early Undos
	// under the live comment grant and the pending comment share.
	_, tombs := fx.convLikes()
	liveEarly := fx.newID()
	liveUndo := fx.convUndo(liveEarly, fx.newID(), grant, fx.alice())
	fx.receive(liveUndo, http.StatusAccepted)
	fx.mustDispatch(liveEarly, inbox.OutcomeProcessed)
	pendingEarly := fx.newID()
	if res := fx.postBatch(fx.convUndo(pendingEarly, fx.newID(), pendingOK, fx.alice())); res[0].Status != "accepted" {
		t.Fatalf("an early Undo under the pending comment share, batch: %+v", res[0])
	}
	fx.mustDispatch(pendingEarly, inbox.OutcomeProcessed)
	if _, n := fx.convLikes(); n != tombs+2 {
		t.Fatalf("%d tombstones; want %d", n, tombs+2)
	}

	// #1608: the accepted Like named by its actor under the other live
	// peer-wide comment grant of the same post, before that grant's Like, is
	// that grant's early Undo (the Like proven of the post by its first
	// grant): admitted by both ingresses and recorded for that grant only;
	// the Like under its own grant stays as it was.
	earlySingle, earlyBatch := fx.newID(), fx.newID()
	if rr := fx.postSingle(fx.convUndo(earlySingle, like, second, fx.alice())); rr.Code != http.StatusAccepted {
		t.Fatalf("the accepted Like named under the other live grant: %d %s", rr.Code, rr.Body.String())
	}
	if res := fx.postBatch(fx.convUndo(earlyBatch, like, second, fx.alice())); res[0].Status != "accepted" {
		t.Fatalf("the accepted Like named under the other live grant, batch: %+v", res[0])
	}
	fx.mustDispatch(earlySingle, inbox.OutcomeProcessed)
	fx.mustDispatch(earlyBatch, inbox.OutcomeProcessed)
	var secondTombs int
	if err := fx.pool.QueryRow(context.Background(), `SELECT count(*) FROM federation_received_conversation_like_tombstones
		 WHERE peer_id = $1 AND original_activity_uri = $2 AND actor_uri = $3 AND grant_activity_uri = $4`,
		fx.peerID, like, fx.alice(), second).Scan(&secondTombs); err != nil || secondTombs != 1 {
		t.Fatalf("%d early Undos recorded for the other grant (%v); want one", secondTombs, err)
	}
	if _, g, undone, _ := fx.liked(like); undone || g != grant {
		t.Fatalf("the early Undo under the other grant changed the Like: grant %s undone %v", g, undone)
	}

	// The original actor's Undo of the accepted Like after a downgrade.
	exec(`UPDATE federation_inbound_grants SET scope = 'view' WHERE peer_id = $1 AND grant_activity_uri = $2`, fx.peerID, grant)
	undo := fx.newID()
	fx.receive(fx.convUndo(undo, like, grant, fx.alice()), http.StatusAccepted)
	fx.mustDispatch(undo, inbox.OutcomeProcessed)
	if _, _, undone, _ := fx.liked(like); !undone {
		t.Fatal("the Undo after the downgrade did not undo the Like")
	}
	// And after the grant ended, by the batch ingress.
	endedPost, ended := fx.bootstrapped("comment", base)
	endedLike := accept(ended, endedPost)
	end(ended)
	endedUndo := fx.newID()
	if res := fx.postBatch(fx.convUndo(endedUndo, endedLike, ended, fx.alice())); res[0].Status != "accepted" {
		t.Fatalf("the Undo under the ended grant, batch: %+v", res[0])
	}
	fx.mustDispatch(endedUndo, inbox.OutcomeProcessed)
	if _, _, undone, _ := fx.liked(endedLike); !undone {
		t.Fatal("the Undo under the ended grant did not undo the Like")
	}
	// A stored early Undo's replay after its grant ended is a replay.
	end(grant)
	fx.receive(liveUndo, http.StatusOK)
	if res := fx.postBatch(liveUndo); res[0].Status != "replayed" {
		t.Fatalf("the early Undo's batch replay after its grant ended: %+v", res[0])
	}
}

// grantReadBarrier is a test-only inbox.DBTX over the real shared pool. It
// passes every call through, and the first time the handler scans the
// result of a QueryRow that reads federation_inbound_grants, on the pool or
// in a transaction or savepoint opened through it (at receipt of
// an Undo of a conversation Like, the grant admission read), it runs
// advance once, right after that read has captured its result and before
// the handler reads anything else. There is no sleep: the interleaving is
// fixed by the call order.
type grantReadBarrier struct {
	inbox.DBTX
	once    sync.Once
	fired   bool
	advance func()
}

// Begin opens a transaction on the wrapped pool: the receipt store writes
// an inbox row and its receipt in one (#1608, migration 00125), and a
// bounded batch stores the whole batch, admission reads included, in one
// with a savepoint per envelope (batch_pending.go). The transaction, and
// every savepoint opened in it, carries the same barrier: only the
// admission read of the grant (QueryRow) is intercepted, wherever it runs.
func (b *grantReadBarrier) Begin(ctx context.Context) (pgx.Tx, error) {
	beginner, ok := b.DBTX.(interface {
		Begin(context.Context) (pgx.Tx, error)
	})
	if !ok {
		return nil, errors.New("grantReadBarrier: the wrapped database cannot begin a transaction")
	}
	tx, err := beginner.Begin(ctx)
	if err != nil {
		return nil, err
	}
	return barrierTx{Tx: tx, b: b}, nil
}

// barrierTx is a real transaction (or savepoint) opened through the
// barrier, observed by the same once.
type barrierTx struct {
	pgx.Tx
	b *grantReadBarrier
}

func (t barrierTx) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	row := t.Tx.QueryRow(ctx, sql, args...)
	if !strings.Contains(sql, "federation_inbound_grants") {
		return row
	}
	return barrierRow{row: row, b: t.b}
}

// Begin opens a savepoint, carrying the barrier.
func (t barrierTx) Begin(ctx context.Context) (pgx.Tx, error) {
	sp, err := t.Tx.Begin(ctx)
	if err != nil {
		return nil, err
	}
	return barrierTx{Tx: sp, b: t.b}, nil
}

func (b *grantReadBarrier) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	row := b.DBTX.QueryRow(ctx, sql, args...)
	if !strings.Contains(sql, "federation_inbound_grants") {
		return row
	}
	return barrierRow{row: row, b: b}
}

type barrierRow struct {
	row pgx.Row
	b   *grantReadBarrier
}

func (r barrierRow) Scan(dest ...any) error {
	err := r.row.Scan(dest...)
	r.b.once.Do(func() {
		r.b.fired = true
		r.b.advance()
	})
	return err
}

// An early Undo under an eligible aa:Share is admitted in every state the
// normal grant apply moves that aa:Share through, because the receipt
// decides from one snapshot of the aa:Share, its grant and the Like:
//
//   - steady states, through the store's ArrivalHook inside the real
//     ApplyShare: the apply's transaction open (the aa:Share pending, no
//     grant), the grant committed with the aa:Share still pending, and the
//     aa:Share processed;
//   - the transition itself, by both ingresses: a test-only wrapper at the
//     handler's inbox.DBTX boundary (grantReadBarrier) runs the real
//     dispatch of the pending aa:Share (the grant applied and the aa:Share
//     recorded processed) once, immediately after the receipt's grant
//     admission read captured its result. The coherent read has captured
//     the pending state and admits the Undo; a receipt that read the grant
//     and then the aa:Share's status separately would see no grant, then a
//     processed aa:Share, and refuse it with audience_refused.
//
// Every admitted Undo then dispatches as a tombstone under the applied
// grant.
func TestConversationLike_UndoAdmissionAcrossTheGrantApply(t *testing.T) {
	fx := newRevisionFx(t)
	base := time.Now().UTC().Add(time.Hour).Truncate(time.Second)
	ctx := context.Background()
	store := inboundgrants.New(fx.pool, func(context.Context) string { return shareLocal }, nil, nil)
	held, release := make(chan struct{}), make(chan struct{})
	store.SetArrivalHook(inboundgrants.ArrivalHook{InTx: func(ctx context.Context, tx pgx.Tx, a inboundgrants.Arrival) error {
		close(held)
		<-release
		return nil
	}})
	early := func(grant string) (string, []byte) {
		id := fx.newID()
		return id, fx.convUndo(id, fx.newID(), grant, fx.alice())
	}
	var admitted []string

	// The apply's transaction open: the aa:Share pending, no grant yet.
	post, grant := fx.newPost(), fx.newID()
	fx.receive(fx.share(grant, post, "comment", fx.snap(post, fx.alice(), base, "Harbour")), http.StatusAccepted)
	applied := make(chan error, 1)
	go func() {
		_, err := store.ApplyShare(ctx, inboundgrants.Share{PeerID: fx.peerID, ActivityURI: grant, GrantorActorURI: fx.alice(),
			ObjectKind: federation.ShareObjectKindPost, ObjectURI: post, Scope: federation.ShareScopeComment})
		applied <- err
	}()
	<-held
	id, env := early(grant)
	rr := fx.postSingle(env)
	close(release)
	if err := <-applied; err != nil {
		t.Fatalf("ApplyShare: %v", err)
	}
	if rr.Code != http.StatusAccepted {
		t.Fatalf("an early Undo with the apply's transaction open: %d %s", rr.Code, rr.Body.String())
	}
	admitted = append(admitted, id)
	// The grant committed, the aa:Share still pending.
	if row, _ := fx.storedRow(grant); row.Status != "pending" {
		t.Fatalf("the aa:Share is %s; want still pending", row.Status)
	}
	id, env = early(grant)
	if res := fx.postBatch(env); res[0].Status != "accepted" {
		t.Fatalf("an early Undo with the grant committed and the aa:Share pending, batch: %+v", res[0])
	}
	admitted = append(admitted, id)
	// The aa:Share processed.
	if _, err := fx.pool.Exec(ctx, `UPDATE federation_inbox SET status = 'processed' WHERE peer_id = $1 AND activity_uri = $2`, fx.peerID, grant); err != nil {
		t.Fatal(err)
	}
	id, env = early(grant)
	fx.receive(env, http.StatusAccepted)
	admitted = append(admitted, id)

	// The transition between the receipt's reads, by both ingresses.
	for _, batch := range []bool{false, true} {
		id := func() string {
			post, grant := fx.newPost(), fx.newID()
			fx.receive(fx.share(grant, post, "comment", fx.snap(post, fx.alice(), base, "Harbour")), http.StatusAccepted)
			shareRow, ok := fx.storedRow(grant)
			if !ok || shareRow.Status != "pending" {
				t.Fatalf("the aa:Share is not pending before the receipt: %v %s", ok, shareRow.Status)
			}
			var outcome inbox.DispatchOutcome
			barrier := &grantReadBarrier{DBTX: fx.pool, advance: func() { outcome = fx.d.DispatchRow(ctx, shareRow) }}
			h := inbox.NewHandler(inbox.HandlerDeps{
				Pool: inbox.New(barrier),
				Lookup: &staticPeerLookup{peerID: fx.peerID, peerURL: fx.peerURL, keyID: fx.peerKeyID, pubKey: fx.peerPub,
					enabled: true, connected: true, capabilities: bothProfiles},
				Logger:       slog.New(slog.NewTextHandler(io.Discard, nil)),
				RejectAudit:  fx.rejects.audit,
				LocalBaseURL: func(context.Context) string { return shareLocal },
			})
			h.SetActorKeyResolver(fx.actorKeys)
			prev := fx.handler
			fx.handler = h
			defer func() { fx.handler = prev }()
			id, env := early(grant)
			var code int
			var status, reason string
			if batch {
				res := fx.postBatch(env)
				status, reason = res[0].Status, res[0].Reason
			} else {
				rr := fx.postSingle(env)
				code, reason = rr.Code, rr.Body.String()
			}
			if !barrier.fired {
				t.Fatalf("batch %v: the receipt never read the grant", batch)
			}
			if outcome != inbox.OutcomeProcessed {
				row, _ := fx.storedRow(grant)
				t.Fatalf("batch %v: the aa:Share dispatched between the reads: %v (%s)", batch, outcome, row.LastError)
			}
			if row, _ := fx.storedRow(grant); row.Status != "processed" {
				t.Fatalf("batch %v: the aa:Share is %s after the transition", batch, row.Status)
			}
			if (batch && status != "accepted") || (!batch && code != http.StatusAccepted) {
				t.Errorf("batch %v: the early Undo received during the grant apply was answered %d %q %q; want admitted", batch, code, status, reason)
				return ""
			}
			return id
		}()
		if id != "" {
			admitted = append(admitted, id)
		}
	}
	if t.Failed() {
		t.FailNow()
	}

	for _, a := range admitted {
		fx.mustDispatch(a, inbox.OutcomeProcessed)
	}
	if _, tombs := fx.convLikes(); tombs != len(admitted) {
		t.Fatalf("%d tombstones; want %d", tombs, len(admitted))
	}
}
