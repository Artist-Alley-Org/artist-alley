// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// #1608, spec v1 §16.8: a retraction of a received post (a Delete carrying
// aa:audience, no object_type, no content), end to end on the real test
// database: signed receipt through the production PostInbox and
// PostInboxBatch, the production dispatcher with the production
// conversation receiver (receivedposts.Service), and the received-post
// read API. Skips without AA_DB_PASSWORD, like every handler test.

package inbox_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/auth"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/inbox"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/receivedposts"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/openapi"
)

func (fx *revisionFx) bob() string { return fx.peerURL + "/users/bob" }

// trustBob gives the peer's actor bob the fixture actor's key, so a
// delivery signed as bob verifies like one signed as alice.
func (fx *revisionFx) trustBob() {
	fx.actorKeys.mu.Lock()
	fx.actorKeys.keys[fx.bob()] = fx.actorKeys.keys[fx.alice()]
	fx.actorKeys.mu.Unlock()
}

// retraction is a signed Delete of post by actor under audience, published
// at, with any extra members.
func (fx *revisionFx) retraction(id, audience, post, actor string, at time.Time, extra map[string]any) []byte {
	fx.t.Helper()
	env := map[string]any{
		"@context": federation.ContextV1, "type": "Delete", "id": id, "actor": actor,
		"published": at.UTC().Format(time.RFC3339Nano), "object": post, federation.MemberAudience: audience,
		"signature": map[string]string{"type": "Ed25519", "publicKey": actor + "#main-key", "value": "AAAAAAAAAAAA"},
	}
	for k, v := range extra {
		env[k] = v
	}
	b, err := json.Marshal(env)
	if err != nil {
		fx.t.Fatal(err)
	}
	return fx.signEnvelope(b)
}

// retractedBy is the Delete that retracted grant's received post, "" when
// it is not retracted; ok false when grant has no received post.
func (fx *revisionFx) retractedBy(grant string) (by string, ok bool) {
	fx.t.Helper()
	var p *string
	if err := fx.pool.QueryRow(context.Background(), `SELECT retracted_activity_uri FROM federation_received_posts
		 WHERE peer_id = $1 AND grant_activity_uri = $2`, fx.peerID, grant).Scan(&p); err != nil {
		return "", false
	}
	if p != nil {
		by = *p
	}
	return by, true
}

// postTombstones is the number of retractions recorded for grant before it
// had a received post.
func (fx *revisionFx) postTombstones(grant string) int {
	fx.t.Helper()
	var n int
	if err := fx.pool.QueryRow(context.Background(), `SELECT count(*) FROM federation_received_post_retractions
		 WHERE peer_id = $1 AND grant_activity_uri = $2`, fx.peerID, grant).Scan(&n); err != nil {
		fx.t.Fatal(err)
	}
	return n
}

// listed is the received-post list the API answers the reader.
func (fx *revisionFx) listed() []uuid.UUID {
	fx.t.Helper()
	h := &receivedposts.Handler{Service: fx.svc}
	ctx := auth.WithIdentity(context.Background(), &auth.Identity{UserRef: fx.reader})
	resp, err := h.ListReceivedPosts(ctx, openapi.ListReceivedPostsRequestObject{})
	if err != nil {
		fx.t.Fatal(err)
	}
	w := httptest.NewRecorder()
	if err := resp.VisitListReceivedPostsResponse(w); err != nil || w.Code != http.StatusOK {
		fx.t.Fatalf("list: %d %v", w.Code, err)
	}
	var out struct {
		Items []struct {
			ID uuid.UUID `json:"id"`
		} `json:"items"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		fx.t.Fatal(err)
	}
	var ids []uuid.UUID
	for _, it := range out.Items {
		ids = append(ids, it.ID)
	}
	return ids
}

// rejectedWith wants activity's stored row rejected at dispatch with reason.
func (fx *revisionFx) rejectedWith(activity string, reason federation.InboxStatus) {
	fx.t.Helper()
	fx.mustDispatch(activity, inbox.OutcomeRejected)
	if row, _ := fx.storedRow(activity); row.RejectReason == nil || *row.RejectReason != string(reason) {
		fx.t.Fatalf("%s refused with %v; want %s", activity, row.RejectReason, reason)
	}
}

// The author's retraction is received by both ingresses and applied by the
// dispatcher to exactly the grant it names: that record is retracted in
// place and no longer read or listed, nor its conversation; a replay
// answers 200 / replayed and changes nothing; a repeat with other content
// or another audience is refused. A second live grant of the same post
// (another grantor), another post's grant, the comments rows and the local
// posts and comments are untouched.
func TestConversationPostRetraction_SignedReceiptDispatchAndRead(t *testing.T) {
	fx := newRevisionFx(t)
	fx.trustBob()
	base := time.Now().UTC().Add(time.Hour).Truncate(time.Second)
	post, grant := fx.newPost(), fx.newID()
	fx.receive(fx.share(grant, post, "comment", fx.snap(post, fx.alice(), base, "Harbour")), http.StatusAccepted)
	fx.mustDispatch(grant, inbox.OutcomeProcessed)
	id, _, _ := fx.record(grant)
	comment := fx.newID()
	fx.receive(fx.comment(comment, grant, post), http.StatusAccepted)
	fx.mustDispatch(comment, inbox.OutcomeProcessed)
	if visible, ids := fx.conversation(id); !visible || !slices.Equal(ids, []string{comment}) {
		t.Fatalf("before: conversation %v %v", visible, ids)
	}
	// The same post granted by another grantor, with its own record.
	second := fx.newID()
	fx.receive(fx.shareEnvelope(federation.ActivityAAShare, second, post, map[string]any{"actor": fx.bob(),
		"object_kind": "post", "target_peer": shareLocal, "scope": "view",
		federation.MemberPost: fx.snap(post, fx.alice(), base, "Harbour")}), http.StatusAccepted)
	fx.mustDispatch(second, inbox.OutcomeProcessed)
	secondID, _, ok := fx.record(second)
	if !ok {
		t.Fatal("the second grantor's bootstrap stored no record")
	}
	otherPost, otherGrant := fx.newPost(), fx.newID()
	fx.receive(fx.share(otherGrant, otherPost, "view", fx.snap(otherPost, fx.alice(), base, "Other")), http.StatusAccepted)
	fx.mustDispatch(otherGrant, inbox.OutcomeProcessed)
	otherID, _, _ := fx.record(otherGrant)
	before := fx.otherState(grant)

	del := fx.newID()
	at := base.Add(time.Minute)
	signed := fx.retraction(del, grant, post, fx.alice(), at, nil)
	fx.receive(signed, http.StatusAccepted)
	fx.mustDispatch(del, inbox.OutcomeProcessed)
	if by, ok := fx.retractedBy(grant); !ok || by != del {
		t.Fatalf("the record is retracted by %q (%v); want %s", by, ok, del)
	}
	if code, _ := fx.read(id); code != http.StatusNotFound {
		t.Fatalf("the retracted record reads %d", code)
	}
	if ids := fx.listed(); slices.Contains(ids, id) || !slices.Contains(ids, secondID) || !slices.Contains(ids, otherID) {
		t.Fatalf("list %v; want %s and %s, not %s", ids, secondID, otherID, id)
	}
	if after := fx.otherState(grant); after != before {
		t.Fatalf("the retraction changed another record, the comments or local content\nbefore %s\nafter  %s", before, after)
	}
	fx.shows("the second grantor's record", second, secondID, "Harbour")

	// A replay by either ingress: answered, stored once, nothing changes.
	fx.receive(signed, http.StatusOK)
	if res := fx.postBatch(signed); res[0].Status != "replayed" {
		t.Fatalf("batch replay: %+v", res[0])
	}
	if n := fx.countRows(del); n != 1 {
		t.Fatalf("%d inbox rows for one retraction", n)
	}
	// The same id with another published time, or under another grant.
	for _, c := range []struct {
		what   string
		env    []byte
		code   int
		reason federation.InboxStatus
	}{
		{"other content", fx.retraction(del, grant, post, fx.alice(), at.Add(time.Second), nil), http.StatusBadRequest, federation.InboxStatusConversationInvalid},
		{"another audience", fx.retraction(del, second, post, fx.alice(), at, nil), http.StatusUnprocessableEntity, federation.InboxStatusAudienceRefused},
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
	fx.shows("the second grantor's record after the repeats", second, secondID, "Harbour")

	// By the batch ingress, the other post's grant.
	otherDel := fx.newID()
	if res := fx.postBatch(fx.retraction(otherDel, otherGrant, otherPost, fx.alice(), at, nil)); res[0].ActivityURI != otherDel || res[0].Status != "accepted" {
		t.Fatalf("batch retraction: %+v", res[0])
	}
	fx.mustDispatch(otherDel, inbox.OutcomeProcessed)
	if by, _ := fx.retractedBy(otherGrant); by != otherDel {
		t.Fatalf("the batch retraction retracted %q", by)
	}
	if code, _ := fx.read(otherID); code != http.StatusNotFound {
		t.Fatalf("the other record reads %d", code)
	}
	fx.shows("the second grantor's record at the end", second, secondID, "Harbour")
	if by, _ := fx.retractedBy(second); by != "" {
		t.Fatalf("the second grantor's record was retracted by %s", by)
	}
}

// Refused at receipt by both ingresses, with the reason §16.8 gives, and
// nothing stored: a peer without the profile, an aa:audience naming no
// admitted aa:Share or one of another post, an ended grant with no
// snapshot accepted under it, a grant bound to one user, a signer other
// than the author the received post records, content, an object_type of a
// comment, an object that is not a post.
func TestConversationPostRetraction_ReceiptRefusals(t *testing.T) {
	fx := newRevisionFx(t)
	fx.trustBob()
	base := time.Now().UTC().Add(time.Hour).Truncate(time.Second)
	post, grant := fx.newPost(), fx.newID()
	fx.receive(fx.share(grant, post, "view", fx.snap(post, fx.alice(), base, "Harbour")), http.StatusAccepted)
	fx.mustDispatch(grant, inbox.OutcomeProcessed)
	id, _, _ := fx.record(grant)
	otherPost, otherGrant := fx.newPost(), fx.newID()
	fx.receive(fx.share(otherGrant, otherPost, "view", nil), http.StatusAccepted)
	fx.mustDispatch(otherGrant, inbox.OutcomeProcessed)
	endedPost, endedGrant := fx.newPost(), fx.newID()
	fx.receive(fx.share(endedGrant, endedPost, "view", nil), http.StatusAccepted)
	fx.mustDispatch(endedGrant, inbox.OutcomeProcessed)
	if _, err := fx.pool.Exec(context.Background(), `UPDATE federation_inbound_grants SET state = 'ended', end_reason = 'revoked', ended_at = now()
		 WHERE peer_id = $1 AND grant_activity_uri = $2`, fx.peerID, endedGrant); err != nil {
		t.Fatal(err)
	}
	boundPost, boundGrant := fx.newPost(), fx.newID()
	fx.receive(fx.share(boundGrant, boundPost, "view", nil), http.StatusAccepted)
	fx.mustDispatch(boundGrant, inbox.OutcomeProcessed)
	if _, err := fx.pool.Exec(context.Background(), `UPDATE federation_inbound_grants SET target_user_uri = $3
		 WHERE peer_id = $1 AND grant_activity_uri = $2`, fx.peerID, boundGrant, shareLocal+"/users/bob"); err != nil {
		t.Fatal(err)
	}
	before := fx.otherState("")
	at := base.Add(time.Second)
	cases := []struct {
		what   string
		build  func() []byte
		code   int
		reason federation.InboxStatus
		caps   []string
	}{
		{"profile not negotiated", func() []byte { return fx.retraction(fx.newID(), grant, post, fx.alice(), at, nil) }, 422,
			federation.InboxStatusProfileNotNegotiated, []string{federation.ProfileShareLifecycle1}},
		{"no admitted aa:Share", func() []byte { return fx.retraction(fx.newID(), fx.newID(), post, fx.alice(), at, nil) }, 422, federation.InboxStatusAudienceRefused, nil},
		{"aa:Share of another post", func() []byte { return fx.retraction(fx.newID(), otherGrant, post, fx.alice(), at, nil) }, 422, federation.InboxStatusAudienceRefused, nil},
		{"ended grant with no snapshot", func() []byte { return fx.retraction(fx.newID(), endedGrant, endedPost, fx.alice(), at, nil) }, 422, federation.InboxStatusAudienceRefused, nil},
		{"grant bound to one user", func() []byte { return fx.retraction(fx.newID(), boundGrant, boundPost, fx.alice(), at, nil) }, 422, federation.InboxStatusAudienceRefused, nil},
		{"another actor than the recorded author", func() []byte { return fx.retraction(fx.newID(), grant, post, fx.bob(), at, nil) }, 400, federation.InboxStatusConversationInvalid, nil},
		{"content", func() []byte {
			return fx.retraction(fx.newID(), grant, post, fx.alice(), at, map[string]any{"content": "Gone."})
		}, 400, federation.InboxStatusConversationInvalid, nil},
		{"a comment's object_type", func() []byte {
			return fx.retraction(fx.newID(), grant, post, fx.alice(), at, map[string]any{"object_type": "Note"})
		}, 400, federation.InboxStatusConversationInvalid, nil},
		{"an object that is not a post", func() []byte {
			return fx.retraction(fx.newID(), grant, fx.peerURL+"/assets/"+uuid.NewString(), fx.alice(), at, nil)
		}, 400, federation.InboxStatusConversationInvalid, nil},
	}
	for _, c := range cases {
		caps := bothProfiles
		if c.caps != nil {
			caps = c.caps
		}
		fx.withProfiles(caps...)
		single, batch := c.build(), c.build()
		audits := len(fx.rejects.entries)
		rr := fx.postSingle(single)
		if rr.Code != c.code {
			t.Errorf("%s: singleton %d %s; want %d", c.what, rr.Code, rr.Body.String(), c.code)
			continue
		}
		assertReasonInBody(t, rr.Body.Bytes(), c.reason)
		if res := fx.postBatch(batch); res[0].Status != "rejected" || res[0].Reason != string(c.reason) {
			t.Errorf("%s: batch %+v; want rejected %s", c.what, res[0], c.reason)
		}
		if n := len(fx.rejects.entries) - audits; n != 2 || fx.rejects.last().reason != c.reason {
			t.Errorf("%s: %d audit entries, last %+v", c.what, n, fx.rejects.last())
		}
		for _, env := range [][]byte{single, batch} {
			if n := fx.countRows(activityIDOf(t, env)); n != 0 {
				t.Errorf("%s: %d inbox rows stored", c.what, n)
			}
		}
	}
	fx.withProfiles(bothProfiles...)
	fx.shows("after the refusals", grant, id, "Harbour")
	if after := fx.otherState(""); after != before {
		t.Fatalf("a refused retraction changed stored state\nbefore %s\nafter  %s", before, after)
	}
	if n := fx.postTombstones(endedGrant) + fx.postTombstones(boundGrant) + fx.postTombstones(otherGrant); n != 0 {
		t.Fatalf("%d tombstones recorded by refused retractions", n)
	}
}

// Under a grant that has ended, the author retracts the snapshot this
// receiver accepted under it, at receipt and at dispatch; another actor is
// refused. A retraction admitted under a live grant that then ends is
// applied when a snapshot was accepted under it, and refused (no
// tombstone) when none was. A peer that loses the profile before dispatch
// is refused there and nothing changes.
func TestConversationPostRetraction_EndedGrantsAndTheProfile(t *testing.T) {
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
	bootstrapped := func(scope string) (post, grant string) {
		t.Helper()
		post, grant = fx.newPost(), fx.newID()
		fx.receive(fx.share(grant, post, scope, fx.snap(post, fx.alice(), base, "Harbour")), http.StatusAccepted)
		fx.mustDispatch(grant, inbox.OutcomeProcessed)
		return post, grant
	}

	post, grant := bootstrapped("view")
	end(grant)
	rr := fx.postSingle(fx.retraction(fx.newID(), grant, post, fx.bob(), base, nil))
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("another actor under the ended grant: %d %s", rr.Code, rr.Body.String())
	}
	del := fx.newID()
	fx.receive(fx.retraction(del, grant, post, fx.alice(), base, nil), http.StatusAccepted)
	fx.mustDispatch(del, inbox.OutcomeProcessed)
	if by, _ := fx.retractedBy(grant); by != del {
		t.Fatalf("the ended grant's snapshot is retracted by %q", by)
	}

	// Admitted while live; the grant ends before dispatch.
	livePost, liveGrant := bootstrapped("comment")
	late := fx.newID()
	fx.receive(fx.retraction(late, liveGrant, livePost, fx.alice(), base, nil), http.StatusAccepted)
	end(liveGrant)
	fx.mustDispatch(late, inbox.OutcomeProcessed)
	if by, _ := fx.retractedBy(liveGrant); by != late {
		t.Fatalf("a retraction admitted while live retracted %q", by)
	}

	// Admitted under a live grant with no snapshot; it ends before dispatch.
	emptyPost, emptyGrant := fx.newPost(), fx.newID()
	fx.receive(fx.share(emptyGrant, emptyPost, "view", nil), http.StatusAccepted)
	fx.mustDispatch(emptyGrant, inbox.OutcomeProcessed)
	early := fx.newID()
	fx.receive(fx.retraction(early, emptyGrant, emptyPost, fx.alice(), base, nil), http.StatusAccepted)
	end(emptyGrant)
	fx.rejectedWith(early, federation.InboxStatusAudienceRefused)
	if n := fx.postTombstones(emptyGrant); n != 0 {
		t.Fatalf("%d tombstones under the ended grant", n)
	}

	// The profile lost before dispatch.
	keptPost, kept := bootstrapped("view")
	keptID, _, _ := fx.record(kept)
	lost := fx.newID()
	fx.receive(fx.retraction(lost, kept, keptPost, fx.alice(), base, nil), http.StatusAccepted)
	fx.setCaps([]string{federation.ProfileShareLifecycle1})
	fx.rejectedWith(lost, federation.InboxStatusProfileNotNegotiated)
	fx.setCaps(bothProfiles)
	fx.shows("after a refused dispatch", kept, keptID, "Harbour")
}

// A retraction whose exact aa:Share is admitted and still pending does not
// wait: it is processed at once as a tombstone for that peer, grant, post
// and actor. The bootstrap then stores the record already retracted, and
// the comment and the revision that were waiting for that grant are
// refused when woken, not kept queued. Nothing brings the record back: a
// replay of the bootstrap, a later revision. Under a pending aa:Share whose
// snapshot names its author, another actor's retraction or revision is
// refused at receipt by both ingresses and stores nothing, and the
// author's bootstrap is then read as usual.
func TestConversationPostRetraction_PendingShareDoesNotWait(t *testing.T) {
	fx := newRevisionFx(t)
	fx.trustBob()
	base := time.Now().UTC().Add(time.Hour).Truncate(time.Second)
	post, grant := fx.newPost(), fx.newID()
	share := fx.share(grant, post, "comment", fx.snap(post, fx.alice(), base, "Harbour"))
	fx.receive(share, http.StatusAccepted)
	comment, revision := fx.newID(), fx.newID()
	fx.receive(fx.comment(comment, grant, post), http.StatusAccepted)
	fx.mustDispatch(comment, inbox.OutcomeDeferred)
	fx.receive(fx.revision(revision, grant, post, base.Add(time.Minute), fx.snap(post, fx.alice(), base.Add(time.Minute), "Revised"), nil), http.StatusAccepted)
	fx.mustDispatch(revision, inbox.OutcomeDeferred)

	del := fx.newID()
	fx.receive(fx.retraction(del, grant, post, fx.alice(), base.Add(2*time.Minute), nil), http.StatusAccepted)
	fx.mustDispatch(del, inbox.OutcomeProcessed)
	if _, _, _, ok := fx.wait(del); ok {
		t.Fatal("the retraction waits")
	}
	if n := fx.postTombstones(grant); n != 1 {
		t.Fatalf("%d tombstones; want 1", n)
	}
	if _, ok := fx.retractedBy(grant); ok {
		t.Fatal("a record exists before the bootstrap")
	}

	fx.mustDispatch(grant, inbox.OutcomeProcessed)
	if by, ok := fx.retractedBy(grant); !ok || by != del {
		t.Fatalf("the bootstrap after the retraction: retracted by %q (%v)", by, ok)
	}
	id, title, _ := fx.record(grant)
	if title != "" {
		t.Fatalf("the record stored retracted keeps the title %q", title)
	}
	if code, _ := fx.read(id); code != http.StatusNotFound {
		t.Fatalf("the record stored retracted reads %d", code)
	}
	for _, a := range []string{comment, revision} {
		if _, _, due, ok := fx.wait(a); !ok || !due {
			t.Fatalf("%s was not woken by the bootstrap (due %v, %v)", a, due, ok)
		}
		fx.rejectedWith(a, federation.InboxStatusConversationInvalid)
	}
	var waits int
	if err := fx.pool.QueryRow(context.Background(), `SELECT count(*) FROM federation_conversation_waits WHERE peer_id = $1`, fx.peerID).Scan(&waits); err != nil || waits != 0 {
		t.Fatalf("%d waits left (%v)", waits, err)
	}
	// No resurrection: the bootstrap again, a later revision.
	fx.receive(share, http.StatusOK)
	later := fx.newID()
	fx.receive(fx.revision(later, grant, post, base.Add(time.Hour), fx.snap(post, fx.alice(), base.Add(time.Hour), "Back"), nil), http.StatusAccepted)
	fx.rejectedWith(later, federation.InboxStatusConversationInvalid)
	if _, title, _ := fx.record(grant); title != "" {
		t.Fatalf("the retracted record came back as %q", title)
	}
	if code, _ := fx.read(id); code != http.StatusNotFound {
		t.Fatalf("the retracted record reads %d", code)
	}

	// Bob under a pending aa:Share of alice's post.
	alicePost, aliceGrant := fx.newPost(), fx.newID()
	fx.receive(fx.share(aliceGrant, alicePost, "view", fx.snap(alicePost, fx.alice(), base, "Alice's")), http.StatusAccepted)
	byBob := []func() []byte{
		func() []byte { return fx.retraction(fx.newID(), aliceGrant, alicePost, fx.bob(), base, nil) },
		func() []byte {
			return fx.revision(fx.newID(), aliceGrant, alicePost, base, fx.snap(alicePost, fx.bob(), base, "Bob's"), map[string]any{"actor": fx.bob()})
		},
	}
	for i, build := range byBob {
		single, batch := build(), build()
		rr := fx.postSingle(single)
		if rr.Code != http.StatusBadRequest {
			t.Fatalf("bob's delivery %d under alice's pending bootstrap: %d %s", i, rr.Code, rr.Body.String())
		}
		assertReasonInBody(t, rr.Body.Bytes(), federation.InboxStatusConversationInvalid)
		if res := fx.postBatch(batch); res[0].Status != "rejected" || res[0].Reason != string(federation.InboxStatusConversationInvalid) {
			t.Fatalf("bob's delivery %d, batch: %+v", i, res[0])
		}
		for _, env := range [][]byte{single, batch} {
			if n := fx.countRows(activityIDOf(t, env)); n != 0 {
				t.Fatalf("bob's delivery %d stored %d rows", i, n)
			}
		}
	}
	if n := fx.postTombstones(aliceGrant); n != 0 {
		t.Fatalf("%d tombstones under alice's pending bootstrap", n)
	}
	fx.mustDispatch(aliceGrant, inbox.OutcomeProcessed)
	aliceID, _, _ := fx.record(aliceGrant)
	fx.shows("alice's bootstrap after bob's tombstone", aliceGrant, aliceID, "Alice's")
	if rr := fx.postSingle(fx.retraction(fx.newID(), aliceGrant, alicePost, fx.bob(), base, nil)); rr.Code != http.StatusBadRequest {
		t.Fatalf("bob's retraction of alice's record: %d %s", rr.Code, rr.Body.String())
	}
}

// Under a grant applied before the profile (no snapshot), a comment waits
// for the grant's first snapshot. The author's retraction records a
// tombstone and leaves that wait alone, since only a snapshot from that
// author is suppressed by it. The author's first revision then stores the
// record already retracted and wakes the comment, which is refused. Such a
// grant has no known author, so another actor's early retraction is a
// tombstone of its own that never touches the author's first revision.
func TestConversationPostRetraction_TombstoneSettlesWaitsOnItsSnapshot(t *testing.T) {
	fx := newRevisionFx(t)
	fx.trustBob()
	at := time.Now().UTC().Add(time.Hour).Truncate(time.Second)
	post, grant := fx.newPost(), fx.newID()
	fx.receive(fx.share(grant, post, "comment", nil), http.StatusAccepted)
	fx.mustDispatch(grant, inbox.OutcomeProcessed)
	comment := fx.newID()
	fx.receive(fx.comment(comment, grant, post), http.StatusAccepted)
	fx.mustDispatch(comment, inbox.OutcomeDeferred)

	del := fx.newID()
	fx.receive(fx.retraction(del, grant, post, fx.alice(), at, nil), http.StatusAccepted)
	fx.mustDispatch(del, inbox.OutcomeProcessed)
	if n := fx.postTombstones(grant); n != 1 {
		t.Fatalf("%d tombstones", n)
	}
	if reason, on, due, ok := fx.wait(comment); !ok || reason != "awaiting_post" || on != grant || due {
		t.Fatalf("the comment's wait after a tombstone: %q %q due %v (%v)", reason, on, due, ok)
	}
	first := fx.newID()
	fx.receive(fx.revision(first, grant, post, at, fx.snap(post, fx.alice(), at, "First"), nil), http.StatusAccepted)
	fx.mustDispatch(first, inbox.OutcomeProcessed)
	if by, _ := fx.retractedBy(grant); by != del {
		t.Fatalf("the first revision after the tombstone: retracted by %q", by)
	}
	if _, _, due, ok := fx.wait(comment); !ok || !due {
		t.Fatalf("the comment was not woken (due %v, %v)", due, ok)
	}
	fx.rejectedWith(comment, federation.InboxStatusConversationInvalid)
	if ids := fx.listed(); len(ids) != 0 {
		t.Fatalf("list %v", ids)
	}

	legacyPost, legacy := fx.newPost(), fx.newID()
	fx.receive(fx.share(legacy, legacyPost, "view", nil), http.StatusAccepted)
	fx.mustDispatch(legacy, inbox.OutcomeProcessed)
	byBob := fx.newID()
	fx.receive(fx.retraction(byBob, legacy, legacyPost, fx.bob(), at, nil), http.StatusAccepted)
	fx.mustDispatch(byBob, inbox.OutcomeProcessed)
	if n := fx.postTombstones(legacy); n != 1 {
		t.Fatalf("bob's early retraction: %d tombstones", n)
	}
	aliceFirst := fx.newID()
	fx.receive(fx.revision(aliceFirst, legacy, legacyPost, at, fx.snap(legacyPost, fx.alice(), at, "Alice's first"), nil), http.StatusAccepted)
	fx.mustDispatch(aliceFirst, inbox.OutcomeProcessed)
	id, _, _ := fx.record(legacy)
	fx.shows("alice's first revision after bob's tombstone", legacy, id, "Alice's first")
	if ids := fx.listed(); !slices.Equal(ids, []uuid.UUID{id}) {
		t.Fatalf("list %v; want %s", ids, id)
	}
}
