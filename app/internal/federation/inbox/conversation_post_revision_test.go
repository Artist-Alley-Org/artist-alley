// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// #1608, spec v1 §16.8: a revision of a received post (an Update carrying
// aa:post and aa:audience, no object_type), end to end on the real test
// database: signed receipt through the production PostInbox and
// PostInboxBatch, the production dispatcher with the production
// conversation receiver (receivedposts.Service), and the received-post
// read API. Skips without AA_DB_PASSWORD, like every handler test.

package inbox_test

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/auth"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/inboundgrants"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/inbox"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/receivedposts"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/openapi"
)

// revisionFx is the inbox fixture with conversation-1 and
// share-lifecycle-1 negotiated at receipt and at dispatch, the production
// dispatcher wired with the production conversation receiver, and a local
// reader of received posts.
type revisionFx struct {
	*fixture
	d      *inbox.Dispatcher
	svc    receivedposts.Service
	reader int64
	mu     sync.Mutex
	caps   []string // the stored intersection the dispatcher reads
}

var bothProfiles = []string{federation.ProfileShareLifecycle1, federation.ProfileConversation1}

func newRevisionFx(t *testing.T) *revisionFx {
	t.Helper()
	fx := &revisionFx{fixture: newFixture(t), caps: bothProfiles}
	fx.withProfiles(bothProfiles...)
	fx.svc = receivedposts.Service{Pool: fx.pool}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	fx.d = inbox.NewDispatcher(inbox.DispatcherConfig{Interval: time.Hour, BatchSize: 100, MaxAttempts: 5}, fx.q,
		func(_ context.Context, id uuid.UUID) (inbox.PeerInfo, error) {
			fx.mu.Lock()
			defer fx.mu.Unlock()
			return inbox.PeerInfo{ID: id, InstanceURL: fx.peerURL, Enabled: true, Connected: true, Capabilities: fx.caps}, nil
		}, nil, logger)
	fx.d.SetRegistry(inbox.BuildRegistry(fx.d, logger))
	fx.d.SetInboundGrants(inboundgrants.New(fx.pool, func(context.Context) string { return shareLocal }, nil, nil))
	fx.d.SetLocalBaseURL(func(context.Context) string { return shareLocal })
	fx.d.SetConversationReceiver(fx.svc)
	fx.setCaps(bothProfiles)
	if err := fx.pool.QueryRow(context.Background(), `INSERT INTO "user" (username, fullname, approved) VALUES ($1, 'reader', 1) RETURNING ref`,
		"rev-reader-"+randHex(4)).Scan(&fx.reader); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = fx.pool.Exec(context.Background(), `DELETE FROM "user" WHERE ref = $1`, fx.reader) })
	return fx
}

// setCaps sets the peer's stored intersection: the row the receiver locks
// and the peer the dispatcher reads.
func (fx *revisionFx) setCaps(caps []string) {
	fx.t.Helper()
	b, _ := json.Marshal(caps)
	if _, err := fx.pool.Exec(context.Background(), `UPDATE federation_peers SET capabilities = $2::jsonb WHERE id = $1`, fx.peerID, b); err != nil {
		fx.t.Fatal(err)
	}
	fx.mu.Lock()
	fx.caps = caps
	fx.mu.Unlock()
}

func (fx *revisionFx) alice() string   { return fx.peerURL + "/users/alice" }
func (fx *revisionFx) newPost() string { return fx.peerURL + "/posts/" + uuid.NewString() }
func (fx *revisionFx) newID() string   { return fx.peerURL + "/activities/" + uuid.NewString() }

// snap is the aa:post of post, by author, updated at, with title.
func (fx *revisionFx) snap(post, author string, at time.Time, title string) map[string]any {
	return map[string]any{"id": post, "attributedTo": author, "published": "2026-12-08T09:00:00Z",
		"updated": at.UTC().Format(time.RFC3339Nano), "title": title, "description": "Lighting pass.",
		"sensitivity": "public", "commentsEnabled": true}
}

// share is a signed aa:Share of post, peer-wide at scope, carrying snap
// (the bootstrap) when it is not nil.
func (fx *revisionFx) share(id, post, scope string, snap map[string]any) []byte {
	m := map[string]any{"object_kind": "post", "target_peer": shareLocal, "scope": scope}
	if snap != nil {
		m[federation.MemberPost] = snap
	}
	return fx.shareEnvelope(federation.ActivityAAShare, id, post, m)
}

// revision is a signed Update of post carrying snap and aa:audience,
// published at, with any extra members.
func (fx *revisionFx) revision(id, audience, post string, at time.Time, snap map[string]any, extra map[string]any) []byte {
	fx.t.Helper()
	env := map[string]any{
		"@context": federation.ContextV1, "type": "Update", "id": id, "actor": fx.alice(),
		"published": at.UTC().Format(time.RFC3339Nano), "object": post,
		federation.MemberPost: snap, federation.MemberAudience: audience,
		"signature": map[string]string{"type": "Ed25519", "publicKey": fx.alice() + "#main-key", "value": "AAAAAAAAAAAA"},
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

// receive posts env through PostInbox and wants code.
func (fx *revisionFx) receive(env []byte, code int) {
	fx.t.Helper()
	if rr := fx.postSingle(env); rr.Code != code {
		fx.t.Fatalf("PostInbox: %d %s; want %d", rr.Code, rr.Body.String(), code)
	}
}

// dispatch runs the stored row of activity through the dispatcher.
func (fx *revisionFx) dispatch(activity string) inbox.DispatchOutcome {
	fx.t.Helper()
	row, ok := fx.storedRow(activity)
	if !ok {
		fx.t.Fatalf("no inbox row for %s", activity)
	}
	return fx.d.DispatchRow(context.Background(), row)
}

func (fx *revisionFx) mustDispatch(activity string, want inbox.DispatchOutcome) {
	fx.t.Helper()
	if got := fx.dispatch(activity); got != want {
		row, _ := fx.storedRow(activity)
		fx.t.Fatalf("dispatch %s: %v (%s %v); want %v", activity, got, row.Status, row.LastError, want)
	}
}

// record is the received post of grant: its id and title, ok false when
// there is none.
func (fx *revisionFx) record(grant string) (uuid.UUID, string, bool) {
	fx.t.Helper()
	var id uuid.UUID
	var title string
	err := fx.pool.QueryRow(context.Background(), `SELECT id, title FROM federation_received_posts WHERE peer_id = $1 AND grant_activity_uri = $2`,
		fx.peerID, grant).Scan(&id, &title)
	if err != nil {
		return uuid.Nil, "", false
	}
	return id, title, true
}

// read is the received-post API's answer to the reader for id: the status
// and the title shown.
func (fx *revisionFx) read(id uuid.UUID) (int, string) {
	fx.t.Helper()
	h := &receivedposts.Handler{Service: fx.svc}
	ctx := auth.WithIdentity(context.Background(), &auth.Identity{UserRef: fx.reader})
	resp, err := h.GetReceivedPost(ctx, openapi.GetReceivedPostRequestObject{Id: id})
	if err != nil {
		fx.t.Fatal(err)
	}
	w := httptest.NewRecorder()
	if err := resp.VisitGetReceivedPostResponse(w); err != nil {
		fx.t.Fatal(err)
	}
	var out struct {
		Post struct {
			Title string `json:"title"`
		} `json:"post"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &out)
	return w.Code, out.Post.Title
}

// shows wants grant's record to be id, showing title, also through the read
// API.
func (fx *revisionFx) shows(what, grant string, id uuid.UUID, title string) {
	fx.t.Helper()
	got, stored, ok := fx.record(grant)
	if !ok || got != id || stored != title {
		fx.t.Fatalf("%s: record %s %q (%v); want %s %q", what, got, stored, ok, id, title)
	}
	if code, read := fx.read(id); code != http.StatusOK || read != title {
		fx.t.Fatalf("%s: read %d %q; want 200 %q", what, code, read, title)
	}
}

// otherState is every stored row of this peer outside grant's received
// post, and the local posts and comments, as one comparable text.
func (fx *revisionFx) otherState(grant string) string {
	fx.t.Helper()
	var s string
	if err := fx.pool.QueryRow(context.Background(), `SELECT jsonb_build_object(
		  'posts', (SELECT COALESCE(jsonb_agg(to_jsonb(p) ORDER BY p.grant_activity_uri), '[]') FROM federation_received_posts p
		             WHERE p.peer_id = $1 AND p.grant_activity_uri <> $2),
		  'comments', (SELECT COUNT(*) FROM federation_received_post_comments WHERE peer_id = $1),
		  'grants', (SELECT COALESCE(jsonb_agg(to_jsonb(g) ORDER BY g.grant_activity_uri), '[]') FROM federation_inbound_grants g WHERE g.peer_id = $1),
		  'local_posts', (SELECT COUNT(*) FROM posts),
		  'local_comments', (SELECT COUNT(*) FROM comments))::text`, fx.peerID, grant).Scan(&s); err != nil {
		fx.t.Fatalf("other state: %v", err)
	}
	return s
}

// A revision under a view grant is received by both ingresses, applied by
// the dispatcher to that grant's record in place in the signed
// (published, id) order, and read through the API; a replay answers
// 200 / replayed and changes nothing, a conflicting repeat is refused, and
// another grant's record, the local posts and comments never change.
func TestConversationPostRevision_SignedReceiptDispatchAndRead(t *testing.T) {
	fx := newRevisionFx(t)
	// After every bootstrap here, which is signed at the current time.
	base := time.Now().UTC().Add(time.Hour).Truncate(time.Second)
	post, grant := fx.newPost(), fx.newID()
	fx.receive(fx.share(grant, post, "view", fx.snap(post, fx.alice(), base, "Harbour")), http.StatusAccepted)
	fx.mustDispatch(grant, inbox.OutcomeProcessed)
	id, _, ok := fx.record(grant)
	if !ok {
		t.Fatal("the bootstrap stored no record")
	}
	fx.shows("bootstrap", grant, id, "Harbour")
	// Another grant, of another post, with its own record.
	otherPost, otherGrant := fx.newPost(), fx.newID()
	fx.receive(fx.share(otherGrant, otherPost, "comment", fx.snap(otherPost, fx.alice(), base, "Other")), http.StatusAccepted)
	fx.mustDispatch(otherGrant, inbox.OutcomeProcessed)
	before := fx.otherState(grant)

	// Published before its grant's bootstrap: processed, and the
	// bootstrap stays.
	r0ID := fx.newID()
	early := time.Now().UTC().Add(-time.Hour)
	fx.receive(fx.revision(r0ID, grant, post, early, fx.snap(post, fx.alice(), early, "r0"), nil), http.StatusAccepted)
	fx.mustDispatch(r0ID, inbox.OutcomeProcessed)
	fx.shows("a revision older than the bootstrap", grant, id, "Harbour")

	r2ID := fx.newID()
	r2 := fx.revision(r2ID, grant, post, base.Add(2*time.Second), fx.snap(post, fx.alice(), base.Add(2*time.Second), "r2"), nil)
	fx.receive(r2, http.StatusAccepted)
	fx.mustDispatch(r2ID, inbox.OutcomeProcessed)
	fx.shows("singleton revision", grant, id, "r2")

	r1ID := fx.newID()
	if res := fx.postBatch(fx.revision(r1ID, grant, post, base.Add(time.Second), fx.snap(post, fx.alice(), base.Add(time.Second), "r1"), nil)); res[0].ActivityURI != r1ID || res[0].Status != "accepted" {
		t.Fatalf("batch revision: %+v", res[0])
	}
	fx.mustDispatch(r1ID, inbox.OutcomeProcessed)
	fx.shows("an older revision after a newer one", grant, id, "r2")

	// The same delivery again, by either ingress: a replay, stored once.
	fx.receive(fx.revision(r2ID, grant, post, base.Add(2*time.Second), fx.snap(post, fx.alice(), base.Add(2*time.Second), "r2"), nil), http.StatusOK)
	if res := fx.postBatch(r2); res[0].Status != "replayed" {
		t.Fatalf("batch replay: %+v", res[0])
	}
	if n := fx.countRows(r2ID); n != 1 {
		t.Fatalf("%d inbox rows for one revision", n)
	}
	// The same id with other content: conversation_invalid, nothing stored.
	conflict := fx.revision(r2ID, grant, post, base.Add(2*time.Second), fx.snap(post, fx.alice(), base.Add(2*time.Second), "altered"), nil)
	rr := fx.postSingle(conflict)
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("conflicting repeat: %d %s", rr.Code, rr.Body.String())
	}
	assertReasonInBody(t, rr.Body.Bytes(), federation.InboxStatusConversationInvalid)
	if res := fx.postBatch(conflict); res[0].Status != "rejected" || res[0].Reason != string(federation.InboxStatusConversationInvalid) {
		t.Fatalf("batch conflicting repeat: %+v", res[0])
	}
	fx.shows("after a conflicting repeat", grant, id, "r2")

	// Equal published time: the greater id byte by byte, whatever the
	// dispatch order.
	at := base.Add(3 * time.Second)
	small, large := fx.peerURL+"/activities/00000000-0000-4000-8000-00000000000a", fx.peerURL+"/activities/00000000-0000-4000-8000-00000000000b"
	fx.receive(fx.revision(large, grant, post, at, fx.snap(post, fx.alice(), at, "tie-b"), nil), http.StatusAccepted)
	fx.receive(fx.revision(small, grant, post, at, fx.snap(post, fx.alice(), at, "tie-a"), nil), http.StatusAccepted)
	fx.mustDispatch(large, inbox.OutcomeProcessed)
	fx.mustDispatch(small, inbox.OutcomeProcessed)
	fx.shows("tie-break", grant, id, "tie-b")

	if after := fx.otherState(grant); after != before {
		t.Fatalf("a revision changed another grant's record or local content\nbefore %s\nafter  %s", before, after)
	}
	if code, read := fx.read(func() uuid.UUID { i, _, _ := fx.record(otherGrant); return i }()); code != http.StatusOK || read != "Other" {
		t.Fatalf("the other grant's record reads %d %q", code, read)
	}
}

// Refused at receipt by both ingresses, with the reason §16.8 gives, and
// nothing stored: a peer without the profile, an aa:audience naming no
// admitted aa:Share or one of another post, an applied grant that has
// ended or is bound to one user, an object_type, a snapshot of another
// post or author.
func TestConversationPostRevision_ReceiptRefusals(t *testing.T) {
	fx := newRevisionFx(t)
	// After every bootstrap here, which is signed at the current time.
	base := time.Now().UTC().Add(time.Hour).Truncate(time.Second)
	post, grant := fx.newPost(), fx.newID()
	fx.receive(fx.share(grant, post, "view", fx.snap(post, fx.alice(), base, "Harbour")), http.StatusAccepted)
	fx.mustDispatch(grant, inbox.OutcomeProcessed)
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
	// A grant whose bootstrap stored a snapshot that is not public.
	teamPost, teamGrant := fx.newPost(), fx.newID()
	fx.receive(fx.share(teamGrant, teamPost, "view", team(fx.snap(teamPost, fx.alice(), base, "team"))), http.StatusAccepted)
	fx.mustDispatch(teamGrant, inbox.OutcomeProcessed)
	if _, _, ok := fx.record(teamGrant); !ok {
		t.Fatal("the team bootstrap stored no record")
	}
	before := fx.otherState("")
	at := base.Add(time.Second)
	ok := fx.snap(post, fx.alice(), at, "x")
	cases := []struct {
		what   string
		build  func() []byte
		code   int
		reason federation.InboxStatus
		caps   []string
	}{
		{"profile not negotiated", func() []byte { return fx.revision(fx.newID(), grant, post, at, ok, nil) }, 422, federation.InboxStatusProfileNotNegotiated,
			[]string{federation.ProfileShareLifecycle1}},
		{"no admitted aa:Share", func() []byte { return fx.revision(fx.newID(), fx.newID(), post, at, ok, nil) }, 422, federation.InboxStatusAudienceRefused, nil},
		{"aa:Share of another post", func() []byte { return fx.revision(fx.newID(), otherGrant, post, at, ok, nil) }, 422, federation.InboxStatusAudienceRefused, nil},
		{"ended grant", func() []byte {
			return fx.revision(fx.newID(), endedGrant, endedPost, at, fx.snap(endedPost, fx.alice(), at, "x"), nil)
		}, 422, federation.InboxStatusAudienceRefused, nil},
		{"grant bound to one user", func() []byte {
			return fx.revision(fx.newID(), boundGrant, boundPost, at, fx.snap(boundPost, fx.alice(), at, "x"), nil)
		}, 422, federation.InboxStatusAudienceRefused, nil},
		{"object_type", func() []byte {
			return fx.revision(fx.newID(), grant, post, at, ok, map[string]any{"object_type": "Note"})
		}, 400, federation.InboxStatusConversationInvalid, nil},
		{"snapshot of another post", func() []byte {
			return fx.revision(fx.newID(), grant, post, at, fx.snap(otherPost, fx.alice(), at, "x"), nil)
		}, 400, federation.InboxStatusConversationInvalid, nil},
		{"snapshot of another author", func() []byte {
			return fx.revision(fx.newID(), grant, post, at, fx.snap(post, fx.peerURL+"/users/bob", at, "x"), nil)
		}, 400, federation.InboxStatusConversationInvalid, nil},
		{"snapshot not public", func() []byte {
			return fx.revision(fx.newID(), grant, post, at, team(fx.snap(post, fx.alice(), at, "x")), nil)
		}, 422, federation.InboxStatusAudienceRefused, nil},
		{"public revision of a record that is not public", func() []byte {
			return fx.revision(fx.newID(), teamGrant, teamPost, at, fx.snap(teamPost, fx.alice(), at, "x"), nil)
		}, 422, federation.InboxStatusAudienceRefused, nil},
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
	if _, title, _ := fx.record(grant); title != "Harbour" {
		t.Fatalf("a refused revision changed the record: %q", title)
	}
	if after := fx.otherState(""); after != before {
		t.Fatalf("a refused revision changed stored state\nbefore %s\nafter  %s", before, after)
	}
}

// At dispatch: a revision establishes the first snapshot of an older live
// grant that has none; one whose admitted aa:Share is not applied yet
// waits in awaiting_grant and applies once the aa:Share does; and one whose
// grant ended, or whose peer lost the profile, after receipt is refused at
// dispatch with the stage's reason and changes nothing.
func TestConversationPostRevision_DispatchGrantWaitAndRefusal(t *testing.T) {
	fx := newRevisionFx(t)
	// After every bootstrap here, which is signed at the current time.
	base := time.Now().UTC().Add(time.Hour).Truncate(time.Second)

	// An older grant, shared before the profile carried a snapshot.
	olderPost, older := fx.newPost(), fx.newID()
	fx.receive(fx.share(older, olderPost, "view", nil), http.StatusAccepted)
	fx.mustDispatch(older, inbox.OutcomeProcessed)
	if _, _, ok := fx.record(older); ok {
		t.Fatal("a share without aa:post stored a record")
	}
	first := fx.newID()
	fx.receive(fx.revision(first, older, olderPost, base, fx.snap(olderPost, fx.alice(), base, "first"), nil), http.StatusAccepted)
	fx.mustDispatch(first, inbox.OutcomeProcessed)
	id, _, ok := fx.record(older)
	if !ok {
		t.Fatal("the revision established no record for the older grant")
	}
	fx.shows("first snapshot of an older grant", older, id, "first")

	// Received before its aa:Share is applied: waits, then applies.
	post, grant := fx.newPost(), fx.newID()
	fx.receive(fx.share(grant, post, "view", fx.snap(post, fx.alice(), base, "bootstrap")), http.StatusAccepted)
	waiting := fx.newID()
	at := base.Add(time.Minute)
	fx.receive(fx.revision(waiting, grant, post, at, fx.snap(post, fx.alice(), at, "after the wait"), nil), http.StatusAccepted)
	fx.mustDispatch(waiting, inbox.OutcomeDeferred)
	var reason, waitingFor string
	var due bool
	if err := fx.pool.QueryRow(context.Background(), `SELECT w.reason, w.waiting_for, w.not_before <= now() FROM federation_conversation_waits w
		 JOIN federation_inbox i ON i.id = w.inbox_id WHERE i.activity_uri = $1`, waiting).Scan(&reason, &waitingFor, &due); err != nil {
		t.Fatalf("wait row: %v", err)
	}
	if reason != "awaiting_grant" || waitingFor != grant || due {
		t.Fatalf("wait %s for %s (due %v); want awaiting_grant for %s, not yet due", reason, waitingFor, due, grant)
	}
	fx.mustDispatch(grant, inbox.OutcomeProcessed)
	if err := fx.pool.QueryRow(context.Background(), `SELECT w.not_before <= now() FROM federation_conversation_waits w
		 JOIN federation_inbox i ON i.id = w.inbox_id WHERE i.activity_uri = $1`, waiting).Scan(&due); err != nil || !due {
		t.Fatalf("the applied aa:Share did not wake the waiting revision: due %v (%v)", due, err)
	}
	fx.mustDispatch(waiting, inbox.OutcomeProcessed)
	gid, _, _ := fx.record(grant)
	fx.shows("woken revision", grant, gid, "after the wait")
	var waits int
	if err := fx.pool.QueryRow(context.Background(), `SELECT count(*) FROM federation_conversation_waits WHERE peer_id = $1`, fx.peerID).Scan(&waits); err != nil || waits != 0 {
		t.Fatalf("%d waits left (%v)", waits, err)
	}

	// Admitted while live; the grant ends before dispatch.
	late := fx.newID()
	fx.receive(fx.revision(late, grant, post, at.Add(time.Second), fx.snap(post, fx.alice(), at, "after the revoke"), nil), http.StatusAccepted)
	if _, err := fx.pool.Exec(context.Background(), `UPDATE federation_inbound_grants SET state = 'ended', end_reason = 'revoked', ended_at = now()
		 WHERE peer_id = $1 AND grant_activity_uri = $2`, fx.peerID, grant); err != nil {
		t.Fatal(err)
	}
	fx.mustDispatch(late, inbox.OutcomeRejected)
	if row, _ := fx.storedRow(late); row.RejectReason == nil || *row.RejectReason != string(federation.InboxStatusAudienceRefused) {
		t.Fatalf("revoked before dispatch: %v", row.RejectReason)
	}
	if _, title, _ := fx.record(grant); title != "after the wait" {
		t.Fatalf("a revision under an ended grant changed the record: %q", title)
	}

	// Admitted while its grant's aa:Share is pending; that bootstrap then
	// stores a snapshot that is not public: refused at dispatch, and the
	// record is kept as stored.
	teamPost, teamGrant := fx.newPost(), fx.newID()
	fx.receive(fx.share(teamGrant, teamPost, "view", team(fx.snap(teamPost, fx.alice(), base, "team"))), http.StatusAccepted)
	public := fx.newID()
	fx.receive(fx.revision(public, teamGrant, teamPost, at, fx.snap(teamPost, fx.alice(), at, "public"), nil), http.StatusAccepted)
	fx.mustDispatch(teamGrant, inbox.OutcomeProcessed)
	fx.mustDispatch(public, inbox.OutcomeRejected)
	if row, _ := fx.storedRow(public); row.RejectReason == nil || *row.RejectReason != string(federation.InboxStatusAudienceRefused) {
		t.Fatalf("a public revision of a team record at dispatch: %v", row.RejectReason)
	}
	if tid, title, _ := fx.record(teamGrant); title != "team" {
		t.Fatalf("the team record changed: %q", title)
	} else if code, _ := fx.read(tid); code != http.StatusNotFound {
		t.Fatalf("the team record reads %d; want 404", code)
	}

	// Admitted under the profile; the peer's intersection loses it.
	lost := fx.newID()
	fx.receive(fx.revision(lost, older, olderPost, base.Add(time.Second), fx.snap(olderPost, fx.alice(), base, "lost"), nil), http.StatusAccepted)
	fx.setCaps([]string{federation.ProfileShareLifecycle1})
	fx.mustDispatch(lost, inbox.OutcomeRejected)
	if row, _ := fx.storedRow(lost); row.RejectReason == nil || *row.RejectReason != string(federation.InboxStatusProfileNotNegotiated) {
		t.Fatalf("profile lost before dispatch: %v", row.RejectReason)
	}
	fx.shows("after a refused dispatch", older, id, "first")
}

// team is snap with sensitivity team.
func team(snap map[string]any) map[string]any {
	snap["sensitivity"] = "team"
	return snap
}

// comment is a signed conversation Create of post under audience.
func (fx *revisionFx) comment(id, audience, post string) []byte {
	fx.t.Helper()
	b, err := json.Marshal(map[string]any{
		"@context": federation.ContextV1, "type": "Create", "id": id, "actor": fx.alice(),
		"published": time.Now().UTC().Format(time.RFC3339Nano), "object": post,
		"object_type": "Note", "content": "Nice lighting.", federation.MemberAudience: audience,
		"signature": map[string]string{"type": "Ed25519", "publicKey": fx.alice() + "#main-key", "value": "AAAAAAAAAAAA"},
	})
	if err != nil {
		fx.t.Fatal(err)
	}
	return fx.signEnvelope(b)
}

// wait is activity's conversation wait: its reason, what it waits for and
// whether it is due now; ok false when there is none.
func (fx *revisionFx) wait(activity string) (reason, waitingFor string, due, ok bool) {
	fx.t.Helper()
	err := fx.pool.QueryRow(context.Background(), `SELECT w.reason, w.waiting_for, w.not_before <= now() FROM federation_conversation_waits w
		 JOIN federation_inbox i ON i.id = w.inbox_id WHERE i.activity_uri = $1`, activity).Scan(&reason, &waitingFor, &due)
	return reason, waitingFor, due, err == nil
}

// conversation is the received-post API's conversation of id for the
// reader: whether it is visible and the comments' activity ids.
func (fx *revisionFx) conversation(id uuid.UUID) (bool, []string) {
	fx.t.Helper()
	h := &receivedposts.Handler{Service: fx.svc}
	ctx := auth.WithIdentity(context.Background(), &auth.Identity{UserRef: fx.reader})
	resp, err := h.GetReceivedPost(ctx, openapi.GetReceivedPostRequestObject{Id: id})
	if err != nil {
		fx.t.Fatal(err)
	}
	w := httptest.NewRecorder()
	if err := resp.VisitGetReceivedPostResponse(w); err != nil || w.Code != http.StatusOK {
		fx.t.Fatalf("read %s: %d %v", id, w.Code, err)
	}
	var out struct {
		Visible  bool `json:"conversation_visible"`
		Comments []struct {
			ActivityURI string `json:"activity_uri"`
		} `json:"comments"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		fx.t.Fatal(err)
	}
	var ids []string
	for _, c := range out.Comments {
		ids = append(ids, c.ActivityURI)
	}
	return out.Visible, ids
}

// A comment received under a grant that is already applied and live at
// comment scope but has no snapshot (shared before the profile: its
// aa:Share carried no aa:post and is processed) waits at dispatch for
// that grant's snapshot. The first revision under that grant stores the
// snapshot and wakes exactly that peer's waits for that grant; the
// comment then applies and is read through the API. Waits under other
// grants stay as they were, and still end by revocation or by the bound.
func TestConversationPostRevision_CommentWaitsForTheFirstSnapshot(t *testing.T) {
	fx := newRevisionFx(t)
	at := time.Now().UTC().Add(time.Hour).Truncate(time.Second)
	legacy := func() (post, grant string) {
		post, grant = fx.newPost(), fx.newID()
		fx.receive(fx.share(grant, post, "comment", nil), http.StatusAccepted)
		fx.mustDispatch(grant, inbox.OutcomeProcessed)
		if row, _ := fx.storedRow(grant); row.Status != "processed" {
			t.Fatalf("legacy aa:Share %s is %s", grant, row.Status)
		}
		if _, _, ok := fx.record(grant); ok {
			t.Fatal("a share without aa:post stored a record")
		}
		return post, grant
	}
	post, grant := legacy()
	revokedPost, revoked := legacy()
	boundPost, bounded := legacy()

	waitFor := func(id, audience, post string) {
		t.Helper()
		fx.receive(fx.comment(id, audience, post), http.StatusAccepted)
		fx.mustDispatch(id, inbox.OutcomeDeferred)
		if reason, on, due, ok := fx.wait(id); !ok || reason != "awaiting_post" || on != audience || due {
			t.Fatalf("comment %s waits %q for %q (due %v, %v); want awaiting_post for %s, not due", id, reason, on, due, ok, audience)
		}
	}
	comment, other, aged := fx.newID(), fx.newID(), fx.newID()
	waitFor(comment, grant, post)
	waitFor(other, revoked, revokedPost)
	waitFor(aged, bounded, boundPost)

	// The first revision under the legacy grant: its snapshot, and only its
	// waits are woken.
	first := fx.newID()
	fx.receive(fx.revision(first, grant, post, at, fx.snap(post, fx.alice(), at, "first"), nil), http.StatusAccepted)
	fx.mustDispatch(first, inbox.OutcomeProcessed)
	if _, _, due, ok := fx.wait(comment); !ok || !due {
		t.Fatalf("the revision did not wake the comment waiting for its grant (due %v, %v)", due, ok)
	}
	for _, id := range []string{other, aged} {
		if _, _, due, ok := fx.wait(id); !ok || due {
			t.Fatalf("a wait under another grant was woken or dropped: %s (due %v, %v)", id, due, ok)
		}
	}
	fx.mustDispatch(comment, inbox.OutcomeProcessed)
	if _, _, _, ok := fx.wait(comment); ok {
		t.Fatal("the applied comment kept its wait")
	}
	id, _, _ := fx.record(grant)
	fx.shows("the first snapshot", grant, id, "first")
	if visible, ids := fx.conversation(id); !visible || len(ids) != 1 || ids[0] != comment {
		t.Fatalf("conversation visible %v with %v; want the woken comment %s", visible, ids, comment)
	}

	// Revocation and the bound still end a wait.
	if _, err := fx.pool.Exec(context.Background(), `UPDATE federation_inbound_grants SET state = 'ended', end_reason = 'revoked', ended_at = now()
		 WHERE peer_id = $1 AND grant_activity_uri = $2`, fx.peerID, revoked); err != nil {
		t.Fatal(err)
	}
	fx.mustDispatch(other, inbox.OutcomeRejected)
	if row, _ := fx.storedRow(other); row.RejectReason == nil || *row.RejectReason != string(federation.InboxStatusAudienceRefused) {
		t.Fatalf("a wait under a revoked grant: %v", row.RejectReason)
	}
	if _, err := fx.pool.Exec(context.Background(), `UPDATE federation_inbox SET received_at = now() - interval '25 hours' WHERE activity_uri = $1`, aged); err != nil {
		t.Fatal(err)
	}
	fx.mustDispatch(aged, inbox.OutcomeRejected)
	if row, _ := fx.storedRow(aged); row.RejectReason == nil || *row.RejectReason != string(federation.InboxStatusConversationInvalid) {
		t.Fatalf("a wait past its bound: %v", row.RejectReason)
	}
	for _, id := range []string{other, aged} {
		if _, _, _, ok := fx.wait(id); ok {
			t.Fatalf("the refused comment %s kept its wait", id)
		}
	}
}

// A revision whose snapshot is not public is refused at receipt by both
// ingresses while the exact admitted aa:Share it names is still pending
// (no applied grant yet), with an audit entry and no stored row, so it
// never enters the wait. A public revision under the same pending share
// is still stored, waits in awaiting_grant and applies once the share
// does.
func TestConversationPostRevision_PendingGrantReceiptIsPublicOnly(t *testing.T) {
	fx := newRevisionFx(t)
	at := time.Now().UTC().Add(time.Hour).Truncate(time.Second)
	post, grant := fx.newPost(), fx.newID()
	fx.receive(fx.share(grant, post, "view", fx.snap(post, fx.alice(), at.Add(-2*time.Hour), "bootstrap")), http.StatusAccepted)
	if row, ok := fx.storedRow(grant); !ok || row.Status != "pending" {
		t.Fatalf("the admitted aa:Share is %q (%v); want pending", row.Status, ok)
	}
	var grants int
	if err := fx.pool.QueryRow(context.Background(), `SELECT count(*) FROM federation_inbound_grants WHERE peer_id = $1 AND grant_activity_uri = $2`,
		fx.peerID, grant).Scan(&grants); err != nil || grants != 0 {
		t.Fatalf("%d grant rows before the aa:Share is applied (%v)", grants, err)
	}
	before := fx.otherState("")

	single, batch := fx.newID(), fx.newID()
	audits := len(fx.rejects.entries)
	rr := fx.postSingle(fx.revision(single, grant, post, at, team(fx.snap(post, fx.alice(), at, "team")), nil))
	if rr.Code != http.StatusUnprocessableEntity {
		t.Fatalf("singleton team revision under a pending grant: %d %s; want 422", rr.Code, rr.Body.String())
	}
	assertReasonInBody(t, rr.Body.Bytes(), federation.InboxStatusAudienceRefused)
	if res := fx.postBatch(fx.revision(batch, grant, post, at, team(fx.snap(post, fx.alice(), at, "team")), nil)); res[0].ActivityURI != batch ||
		res[0].Status != "rejected" || res[0].Reason != string(federation.InboxStatusAudienceRefused) {
		t.Fatalf("batch team revision under a pending grant: %+v", res[0])
	}
	if n := len(fx.rejects.entries) - audits; n != 2 || fx.rejects.last().reason != federation.InboxStatusAudienceRefused ||
		fx.rejects.last().activityURI != batch {
		t.Fatalf("%d audit entries, last %+v", n, fx.rejects.last())
	}
	for _, id := range []string{single, batch} {
		if n := fx.countRows(id); n != 0 {
			t.Fatalf("%d inbox rows stored for the refused revision %s", n, id)
		}
		if _, _, _, ok := fx.wait(id); ok {
			t.Fatalf("the refused revision %s waits", id)
		}
	}
	if after := fx.otherState(""); after != before {
		t.Fatalf("a refused revision changed stored state\nbefore %s\nafter  %s", before, after)
	}

	// A public revision under the same pending share: stored, waits, applies.
	public := fx.newID()
	fx.receive(fx.revision(public, grant, post, at, fx.snap(post, fx.alice(), at, "public"), nil), http.StatusAccepted)
	fx.mustDispatch(public, inbox.OutcomeDeferred)
	if reason, on, _, ok := fx.wait(public); !ok || reason != "awaiting_grant" || on != grant {
		t.Fatalf("the public revision waits %q for %q (%v); want awaiting_grant for %s", reason, on, ok, grant)
	}
	fx.mustDispatch(grant, inbox.OutcomeProcessed)
	fx.mustDispatch(public, inbox.OutcomeProcessed)
	id, _, _ := fx.record(grant)
	fx.shows("the public revision after its share applied", grant, id, "public")
}
