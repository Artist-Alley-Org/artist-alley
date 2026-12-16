// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// #1608, spec v1 §16.8 (migration 00129): a comment Create of a post of the
// sender's origin, under a grant bound to one local account, sealed to that
// account, end to end on the real test database: signed receipt through the
// production PostInbox and PostInboxBatch with the receipt opener wired,
// the receipt rows (the comment's logical identity, its evidence, its
// receipt under each grant with the account it was opened for, a further
// named grant's claim kept sealed as received), the production dispatcher
// and claim step with the production conversation receiver, and the read
// through the received-post API. A peer-wide grant keeps its plaintext
// path. Skips without AA_DB_PASSWORD, like every handler test.

package inbox_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/auth"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/inbox"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/receivedposts"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/openapi"
)

// namedFx is the sealed fixture with one post of the peer's origin and two
// local accounts, a and b, each holding a named grant of that post at
// comment scope with its sealed snapshot applied.
type namedFx struct {
	*sealedFx
	a, b   sealedRecipient
	post   string
	at     time.Time
	ga, gb string
}

func newNamedFx(t *testing.T) *namedFx {
	t.Helper()
	fx := &namedFx{sealedFx: newSealedFx(t)}
	fx.a, fx.b = fx.to, fx.recipient()
	fx.post = fx.newPost()
	fx.at = time.Now().UTC().Add(time.Hour).Truncate(time.Second)
	fx.ga = fx.namedGrant(fx.post, fx.a, "comment", true, true)
	fx.gb = fx.namedGrant(fx.post, fx.b, "comment", true, true)
	return fx
}

// namedGrant is a sealed aa:Share of post at scope bound to u, with its
// snapshot when snap, applied when apply. It returns the grant.
func (fx *namedFx) namedGrant(post string, u sealedRecipient, scope string, snap, apply bool) string {
	fx.t.Helper()
	g := fx.newID()
	var s map[string]any
	if snap {
		s = fx.snap(post, fx.alice(), fx.at, "Harbour")
	}
	fx.receive(fx.sealedShare(g, post, scope, s, u.uri, u), http.StatusAccepted)
	if apply {
		fx.mustDispatch(g, inbox.OutcomeProcessed)
	}
	return g
}

// peerWideGrant is an applied plaintext aa:Share of post at scope, with its
// snapshot.
func (fx *namedFx) peerWideGrant(post, scope string) string {
	fx.t.Helper()
	g := fx.newID()
	fx.receive(fx.share(g, post, scope, fx.snap(post, fx.alice(), fx.at, "Harbour")), http.StatusAccepted)
	fx.mustDispatch(g, inbox.OutcomeProcessed)
	return g
}

// sealedComment is a comment Create of fx.post under audience, published at
// fx.at, with content and any extra members, sealed to to.
func (fx *namedFx) sealedComment(id, audience, content string, to sealedRecipient, extra map[string]any) []byte {
	m := map[string]any{"object_type": "Note", "content": content, federation.MemberAudience: audience}
	for k, v := range extra {
		m[k] = v
	}
	return fx.seal(federation.ActivityCreate, id, fx.alice(), fx.post, fx.at, m, to)
}

// identity is activity's logical identity (00129).
func (fx *namedFx) identity(activity string) (digest, grant string, ok bool) {
	fx.t.Helper()
	err := fx.pool.QueryRow(context.Background(), `SELECT d.logical_digest, d.first_grant_activity_uri
		 FROM federation_inbox_conversation_identities d JOIN federation_inbox i ON i.id = d.inbox_id
		 WHERE i.activity_uri = $1`, activity).Scan(&digest, &grant)
	return digest, grant, err == nil
}

// namedReceipt is one receipt of an activity: its digest and account.
type namedReceipt struct {
	digest    string
	recipient *int64
}

// receipts are activity's receipts by grant.
func (fx *namedFx) receipts(activity string) map[string]namedReceipt {
	fx.t.Helper()
	rows, err := fx.pool.Query(context.Background(), `SELECT r.grant_activity_uri, r.logical_digest, r.recipient_user_ref
		 FROM federation_inbox_conversation_receipts r JOIN federation_inbox i ON i.id = r.inbox_id
		 WHERE i.activity_uri = $1`, activity)
	if err != nil {
		fx.t.Fatal(err)
	}
	defer rows.Close()
	out := map[string]namedReceipt{}
	for rows.Next() {
		var g string
		var r namedReceipt
		if err := rows.Scan(&g, &r.digest, &r.recipient); err != nil {
			fx.t.Fatal(err)
		}
		out[g] = r
	}
	return out
}

// claim is activity's stored claim under grant: its status and envelope.
func (fx *namedFx) claim(activity, grant string) (status string, envelope []byte, ok bool) {
	fx.t.Helper()
	err := fx.pool.QueryRow(context.Background(), `SELECT c.status, c.envelope_json
		 FROM federation_inbox_conversation_claims c JOIN federation_inbox i ON i.id = c.inbox_id
		 WHERE i.activity_uri = $1 AND c.grant_activity_uri = $2`, activity, grant).Scan(&status, &envelope)
	return status, envelope, err == nil
}

// stored is every row this receiver keeps of activity (the inbox row, its
// evidence, identity, receipts and claims) as one comparable text.
func (fx *namedFx) stored(activity string) string {
	fx.t.Helper()
	var s string
	if err := fx.pool.QueryRow(context.Background(), `SELECT jsonb_build_object(
		  'row', (SELECT to_jsonb(i) - 'updated_at' - 'last_attempt_at' - 'dispatch_attempts' - 'last_error' FROM federation_inbox i WHERE i.activity_uri = $1),
		  'evidence', (SELECT to_jsonb(e) FROM federation_inbox_sealed_post_evidence e JOIN federation_inbox i ON i.id = e.inbox_id WHERE i.activity_uri = $1),
		  'identity', (SELECT to_jsonb(d) FROM federation_inbox_conversation_identities d JOIN federation_inbox i ON i.id = d.inbox_id WHERE i.activity_uri = $1),
		  'receipts', (SELECT COALESCE(jsonb_agg(to_jsonb(r) ORDER BY r.grant_activity_uri), '[]') FROM federation_inbox_conversation_receipts r JOIN federation_inbox i ON i.id = r.inbox_id WHERE i.activity_uri = $1),
		  'claims', (SELECT COALESCE(jsonb_agg(to_jsonb(c) - 'updated_at' ORDER BY c.grant_activity_uri), '[]') FROM federation_inbox_conversation_claims c JOIN federation_inbox i ON i.id = c.inbox_id WHERE i.activity_uri = $1))::text`,
		activity).Scan(&s); err != nil {
		fx.t.Fatal(err)
	}
	return s
}

// noClearContent wants no receipt row of activity (evidence, identity,
// receipts, claims, the inbox row) to carry content in clear.
func (fx *namedFx) noClearContent(activity, content string) {
	fx.t.Helper()
	if s := fx.stored(activity); strings.Contains(s, content) {
		fx.t.Fatalf("%s: a receipt row carries the comment's content in clear", activity)
	}
}

// recordOf is the received post of grant.
func (fx *namedFx) recordOf(grant string) uuid.UUID {
	fx.t.Helper()
	id, _, ok := fx.record(grant)
	if !ok {
		fx.t.Fatalf("no received post for %s", grant)
	}
	return id
}

// namedRead is the received-post API's answer to one account for one post.
type namedRead struct {
	code     int
	visible  bool
	comments []string
	contents []string
	likes    *int
}

func (fx *namedFx) readAs(ref int64, id uuid.UUID) namedRead {
	fx.t.Helper()
	h := &receivedposts.Handler{Service: fx.svc}
	ctx := auth.WithIdentity(context.Background(), &auth.Identity{UserRef: ref})
	resp, err := h.GetReceivedPost(ctx, openapi.GetReceivedPostRequestObject{Id: id})
	if err != nil {
		fx.t.Fatal(err)
	}
	w := httptest.NewRecorder()
	if err := resp.VisitGetReceivedPostResponse(w); err != nil {
		fx.t.Fatal(err)
	}
	out := namedRead{code: w.Code}
	if w.Code != http.StatusOK {
		return out
	}
	var body struct {
		Visible  bool `json:"conversation_visible"`
		Likes    *int `json:"conversation_like_count"`
		Comments []struct {
			ActivityURI string `json:"activity_uri"`
			Content     string `json:"content"`
		} `json:"comments"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		fx.t.Fatal(err)
	}
	out.visible, out.likes = body.Visible, body.Likes
	for _, c := range body.Comments {
		out.comments = append(out.comments, c.ActivityURI)
		out.contents = append(out.contents, c.Content)
	}
	return out
}

// shows wants ref to read exactly comments on id, with the record's own
// conversation Like count present and zero: these fixtures deliver no Like
// (#1608, 00131: a named record whose conversation is shown counts the
// Likes delivered under its own grant).
func (fx *namedFx) shows(what string, ref int64, id uuid.UUID, comments ...string) {
	fx.t.Helper()
	r := fx.readAs(ref, id)
	if r.code != http.StatusOK || !r.visible || !slices.Equal(r.comments, comments) {
		fx.t.Fatalf("%s: %d visible=%v comments %v; want 200, visible, %v", what, r.code, r.visible, r.comments, comments)
	}
	if r.likes == nil || *r.likes != 0 {
		fx.t.Fatalf("%s: a named record's conversation Like count is %v; want present and 0", what, r.likes)
	}
}

// commentDecision wants AuthorizeComment's decision for ref's comment
// action on id (#1608: a named record at comment scope takes its own
// user's comment; another user is answered as for a read, not found).
func (fx *namedFx) commentDecision(what string, ref int64, id uuid.UUID, want receivedposts.CommentDecision) {
	fx.t.Helper()
	ctx := context.Background()
	tx, err := fx.pool.Begin(ctx)
	if err != nil {
		fx.t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	_, dec, err := fx.svc.AuthorizeComment(ctx, tx, ref, id)
	if err != nil || dec != want {
		fx.t.Fatalf("%s: comment decision %v (%v); want %v", what, dec, err, want)
	}
}

// runClaims runs the dispatcher's whole pass, its claim step included.
func (fx *namedFx) runClaims() {
	fx.t.Helper()
	fx.d.RunOnce(context.Background())
}

// refusedBoth wants env refused with reason by both ingresses, and nothing
// stored for activity.
func (fx *namedFx) refusedBoth(what, activity string, env []byte, code int, reason federation.InboxStatus) {
	fx.t.Helper()
	before := fx.stored(activity)
	rr := fx.postSingle(env)
	if rr.Code != code {
		fx.t.Fatalf("%s: PostInbox %d %s; want %d", what, rr.Code, rr.Body.String(), code)
	}
	assertReasonInBody(fx.t, rr.Body.Bytes(), reason)
	if res := fx.postBatch(env); res[0].Status != "rejected" || res[0].Reason != string(reason) {
		fx.t.Fatalf("%s: batch %+v; want rejected %s", what, res[0], reason)
	}
	if after := fx.stored(activity); after != before {
		fx.t.Fatalf("%s: a refused delivery changed what is stored", what)
	}
}

// The same logical comment, sealed to a under a's named grant (PostInbox)
// and to b under b's (PostInboxBatch): one inbox row kept exactly as first
// received, its logical identity, a receipt under each grant naming its own
// account with one digest, b's delivery kept sealed as its claim, and no
// content in clear in any of them. Both apply, each only to its own grant's
// record, read by its own user with a zero Like count, whose comment action
// is that user's alone; another local user reads neither, nor the peer-wide
// grant's record of the same post. Exact repeats on both ingresses change nothing.
func TestSealedNamedComment_TwoRecipientsBothIngresses(t *testing.T) {
	fx := newNamedFx(t)
	c, text := fx.newID(), "Quiet harbour at dawn."
	envA := fx.sealedComment(c, fx.ga, text, fx.a, nil)
	envB := fx.sealedComment(c, fx.gb, text, fx.b, nil)

	fx.receive(envA, http.StatusAccepted)
	fx.storedAsSent(c, envA)
	ev, ok := fx.evidence(c)
	if !ok || ev.kind != "comment" || ev.audience == nil || *ev.audience != fx.ga || ev.recipient != fx.a.ref || !hex64.MatchString(ev.digest) {
		t.Fatalf("the first delivery's evidence: %+v (%v)", ev, ok)
	}
	digest, first, ok := fx.identity(c)
	if !ok || digest != ev.digest || first != fx.ga {
		t.Fatalf("the logical identity: %q %q (%v)", digest, first, ok)
	}
	if res := fx.postBatch(envB); res[0].Status != "replayed" {
		t.Fatalf("the second named grant's delivery: %+v", res[0])
	}
	rs := fx.receipts(c)
	if len(rs) != 2 || rs[fx.ga].digest != digest || rs[fx.gb].digest != digest ||
		rs[fx.ga].recipient == nil || *rs[fx.ga].recipient != fx.a.ref || rs[fx.gb].recipient == nil || *rs[fx.gb].recipient != fx.b.ref {
		t.Fatalf("the receipts: %+v", rs)
	}
	status, claimed, ok := fx.claim(c, fx.gb)
	if !ok || status != "pending" {
		t.Fatalf("b's claim: %q (%v)", status, ok)
	}
	var got, want map[string]any
	_ = json.Unmarshal(claimed, &got)
	_ = json.Unmarshal(envB, &want)
	if !reflect.DeepEqual(got, want) {
		t.Fatal("b's claim does not keep b's delivery exactly as received")
	}
	if _, _, ok := fx.claim(c, fx.ga); ok {
		t.Fatal("a's first delivery is stored as a claim too")
	}
	fx.noClearContent(c, text)

	// Exact repeats on both ingresses: nothing new.
	before := fx.stored(c)
	fx.receive(envA, http.StatusOK)
	fx.receive(envB, http.StatusOK)
	if res := fx.postBatch(envA, envB); res[0].Status != "replayed" || res[1].Status != "replayed" {
		t.Fatalf("exact repeats in a batch: %+v", res)
	}
	if after := fx.stored(c); after != before {
		t.Fatal("an exact repeat changed what is stored")
	}

	fx.mustDispatch(c, inbox.OutcomeProcessed)
	fx.runClaims()
	if status, _, _ := fx.claim(c, fx.gb); status != "processed" {
		t.Fatalf("b's claim after the claim step: %q", status)
	}
	recA, recB := fx.recordOf(fx.ga), fx.recordOf(fx.gb)
	fx.shows("a reads a's record", fx.a.ref, recA, c)
	fx.shows("b reads b's record", fx.b.ref, recB, c)
	if r := fx.readAs(fx.a.ref, recA); r.contents[0] != text {
		t.Fatalf("a reads %q", r.contents)
	}
	if r := fx.readAs(fx.a.ref, recB); r.code != http.StatusNotFound {
		t.Fatalf("a reads b's record: %d", r.code)
	}
	if r := fx.readAs(fx.b.ref, recA); r.code != http.StatusNotFound {
		t.Fatalf("b reads a's record: %d", r.code)
	}
	fx.commentDecision("a comments on a's record", fx.a.ref, recA, receivedposts.CommentAllowed)
	fx.commentDecision("b comments on b's record", fx.b.ref, recB, receivedposts.CommentAllowed)
	fx.commentDecision("a comments on b's record", fx.a.ref, recB, receivedposts.CommentNotFound)
	fx.commentDecision("b comments on a's record", fx.b.ref, recA, receivedposts.CommentNotFound)

	// c, another local user, holds nothing named; the peer-wide grant of the
	// same post shows none of the named conversation.
	viewer := fx.recipient()
	gp := fx.peerWideGrant(fx.post, "comment")
	recP := fx.recordOf(gp)
	for _, id := range []uuid.UUID{recA, recB} {
		if r := fx.readAs(viewer.ref, id); r.code != http.StatusNotFound {
			t.Fatalf("another local user reads a named record: %d", r.code)
		}
	}
	if r := fx.readAs(viewer.ref, recP); r.code != http.StatusOK || !r.visible || len(r.comments) != 0 || r.likes == nil {
		t.Fatalf("the peer-wide record: %+v", r)
	}
	// Still nothing new after dispatch: the repeats are replays.
	fx.receive(envB, http.StatusOK)
	if n := len(fx.receipts(c)); n != 2 {
		t.Fatalf("receipts after a repeat: %d", n)
	}
}

// What a named grant refuses: a repeat with other logical content (another
// grant or the same), the same grant's id sealed to another account, a new
// comment sealed to the wrong account, sealed under a peer-wide grant, in
// clear under a named grant, or under a named view grant; each by both
// ingresses, storing nothing. The peer-wide grant keeps its plaintext path.
func TestSealedNamedComment_RefusalsAndRepresentation(t *testing.T) {
	fx := newNamedFx(t)
	c := fx.newID()
	fx.receive(fx.sealedComment(c, fx.ga, "First.", fx.a, nil), http.StatusAccepted)
	gp := fx.peerWideGrant(fx.post, "comment")
	viewPost := fx.newPost()
	gv := fx.namedGrant(viewPost, fx.a, "view", true, true)

	fx.refusedBoth("other content under another grant", c, fx.sealedComment(c, fx.gb, "Changed.", fx.b, nil),
		http.StatusBadRequest, federation.InboxStatusConversationInvalid)
	fx.refusedBoth("other content under the same grant", c, fx.sealedComment(c, fx.ga, "Changed.", fx.a, nil),
		http.StatusBadRequest, federation.InboxStatusConversationInvalid)
	fx.refusedBoth("the same grant's id sealed to another account", c, fx.sealedComment(c, fx.ga, "First.", fx.b, nil),
		http.StatusBadRequest, federation.InboxStatusConversationInvalid)

	for _, k := range []struct {
		name string
		env  func(id string) []byte
	}{
		{"sealed to another account than the grant's", func(id string) []byte { return fx.sealedComment(id, fx.ga, "x", fx.b, nil) }},
		{"sealed under a peer-wide grant", func(id string) []byte { return fx.sealedComment(id, gp, "x", fx.a, nil) }},
		{"in clear under a named grant", func(id string) []byte { return fx.comment(id, fx.ga, fx.post) }},
		{"under a named view grant", func(id string) []byte {
			return fx.seal(federation.ActivityCreate, id, fx.alice(), viewPost, fx.at,
				map[string]any{"object_type": "Note", "content": "x", federation.MemberAudience: gv}, fx.a)
		}},
	} {
		id := fx.newID()
		fx.refusedBoth(k.name, id, k.env(id), http.StatusUnprocessableEntity, federation.InboxStatusAudienceRefused)
		if fx.countRows(id) != 0 {
			t.Fatalf("%s: stored", k.name)
		}
	}

	// The peer-wide plaintext path is unchanged.
	p := fx.newID()
	fx.receive(fx.comment(p, gp, fx.post), http.StatusAccepted)
	fx.mustDispatch(p, inbox.OutcomeProcessed)
	if rs := fx.receipts(p); rs[gp].recipient != nil {
		t.Fatalf("a plaintext receipt names an account: %+v", rs)
	}
	if r := fx.readAs(fx.reader, fx.recordOf(gp)); r.code != http.StatusOK || !slices.Equal(r.comments, []string{p}) || r.likes == nil {
		t.Fatalf("the peer-wide conversation: %+v", r)
	}
}

// A named comment before its grant is applied waits (awaiting_grant) and
// applies once it is; one before its grant's snapshot waits (awaiting_post)
// until a sealed revision establishes it; a reply under b's grant waits for
// its parent's delivery under exactly b's grant (b's claim), not a's. A
// comment in clear under a pending named aa:Share, or sealed under a
// pending peer-wide one, is refused at receipt.
func TestSealedNamedComment_PendingGrantSnapshotAndParent(t *testing.T) {
	fx := newNamedFx(t)

	// awaiting_grant: a third account's pending named grant.
	u := fx.recipient()
	gu := fx.namedGrant(fx.post, u, "comment", true, false)
	w := fx.newID()
	fx.receive(fx.sealedComment(w, gu, "Waits for its grant.", u, nil), http.StatusAccepted)
	fx.mustDispatch(w, inbox.OutcomeDeferred)
	if reason, on, _, ok := fx.wait(w); !ok || reason != "awaiting_grant" || on != gu {
		t.Fatalf("the wait: %q %q (%v)", reason, on, ok)
	}
	clearID := fx.newID()
	fx.refusedBoth("in clear under a pending named grant", clearID, fx.comment(clearID, gu, fx.post),
		http.StatusUnprocessableEntity, federation.InboxStatusAudienceRefused)
	pending := fx.newID()
	fx.receive(fx.share(pending, fx.post, "comment", nil), http.StatusAccepted)
	sealedPending := fx.newID()
	fx.refusedBoth("sealed under a pending peer-wide grant", sealedPending,
		fx.seal(federation.ActivityCreate, sealedPending, fx.alice(), fx.post, fx.at,
			map[string]any{"object_type": "Note", "content": "x", federation.MemberAudience: pending}, u),
		http.StatusUnprocessableEntity, federation.InboxStatusAudienceRefused)
	fx.mustDispatch(gu, inbox.OutcomeProcessed)
	fx.mustDispatch(w, inbox.OutcomeProcessed)
	fx.shows("u reads its own record", u.ref, fx.recordOf(gu), w)

	// awaiting_post: a named grant applied without a snapshot.
	v := fx.recipient()
	gv := fx.namedGrant(fx.post, v, "comment", false, true)
	np := fx.newID()
	fx.receive(fx.sealedComment(np, gv, "Waits for the snapshot.", v, nil), http.StatusAccepted)
	fx.mustDispatch(np, inbox.OutcomeDeferred)
	if reason, _, _, _ := fx.wait(np); reason != "awaiting_post" {
		t.Fatalf("the wait: %q", reason)
	}
	rev := fx.newID()
	fx.receive(fx.sealedRevision(rev, gv, fx.post, fx.at.Add(time.Second), fx.snap(fx.post, fx.alice(), fx.at.Add(time.Second), "Harbour"), v), http.StatusAccepted)
	fx.mustDispatch(rev, inbox.OutcomeProcessed)
	fx.mustDispatch(np, inbox.OutcomeProcessed)
	fx.shows("v reads its own record", v.ref, fx.recordOf(gv), np)

	// awaiting_parent: b's reply to a comment whose delivery under b's grant
	// is b's still pending claim.
	c := fx.newID()
	fx.receive(fx.sealedComment(c, fx.ga, "Parent.", fx.a, nil), http.StatusAccepted)
	fx.mustDispatch(c, inbox.OutcomeProcessed)
	fx.receive(fx.sealedComment(c, fx.gb, "Parent.", fx.b, nil), http.StatusOK)
	reply := fx.newID()
	fx.receive(fx.seal(federation.ActivityCreate, reply, fx.alice(), fx.post, fx.at.Add(time.Second),
		map[string]any{"object_type": "Note", "content": "Reply.", federation.MemberAudience: fx.gb, federation.MemberInReplyTo: c}, fx.b), http.StatusAccepted)
	fx.mustDispatch(reply, inbox.OutcomeDeferred)
	if reason, on, _, _ := fx.wait(reply); reason != "awaiting_parent" || on != c {
		t.Fatalf("the reply's wait: %q %q", reason, on)
	}
	// What it waits on is exactly b's own claim, still pending, of the
	// comment whose identity names a's grant first.
	if _, first, ok := fx.identity(c); !ok || first != fx.ga {
		t.Fatalf("the parent's identity: %q (%v)", first, ok)
	}
	if st, _, ok := fx.claim(c, fx.gb); !ok || st != "pending" {
		t.Fatalf("b's claim of the parent: %q (%v)", st, ok)
	}
	// Applying that claim wakes the reply: its wait, set later, is due again.
	fx.postpone(reply)
	fx.runClaims()
	if st, _, _ := fx.claim(c, fx.gb); st != "processed" {
		t.Fatalf("b's claim after the claim step: %q", st)
	}
	if reason, _, due, ok := fx.wait(reply); !ok || reason != "awaiting_parent" || !due {
		t.Fatalf("the reply after its parent's claim applied: %q due=%v (%v)", reason, due, ok)
	}
	fx.mustDispatch(reply, inbox.OutcomeProcessed)
	fx.shows("b reads the comment and the reply", fx.b.ref, fx.recordOf(fx.gb), c, reply)
	fx.shows("a reads the comment only", fx.a.ref, fx.recordOf(fx.ga), c)
}

// postpone moves activity's conversation wait an hour ahead, so only a wake
// makes it due again.
func (fx *namedFx) postpone(activity string) {
	fx.t.Helper()
	tag, err := fx.pool.Exec(context.Background(), `UPDATE federation_conversation_waits w SET not_before = now() + interval '1 hour'
		 FROM federation_inbox i WHERE i.id = w.inbox_id AND i.activity_uri = $1`, activity)
	if err != nil || tag.RowsAffected() != 1 {
		fx.t.Fatalf("postpone %s: %v (%d)", activity, err, tag.RowsAffected())
	}
}

// sealedReply is a reply to parent on post under audience, sealed to to.
func (fx *namedFx) sealedReply(id, audience, post, parent string, to sealedRecipient) []byte {
	return fx.seal(federation.ActivityCreate, id, fx.alice(), post, fx.at.Add(time.Second),
		map[string]any{"object_type": "Note", "content": "Reply.", federation.MemberAudience: audience, federation.MemberInReplyTo: parent}, to)
}

// refusedAtDispatch wants activity's dispatch rejected conversation_invalid
// with a message containing msg, and no wait left.
func (fx *namedFx) refusedAtDispatch(what, activity, msg string) {
	fx.t.Helper()
	fx.mustDispatch(activity, inbox.OutcomeRejected)
	row, _ := fx.storedRow(activity)
	if row.RejectReason == nil || *row.RejectReason != string(federation.InboxStatusConversationInvalid) || !strings.Contains(row.LastError, msg) {
		fx.t.Fatalf("%s: %v %q; want conversation_invalid %q", what, row.RejectReason, row.LastError, msg)
	}
	if _, _, _, ok := fx.wait(activity); ok {
		fx.t.Fatalf("%s: a wait is left", what)
	}
}

// A sealed reply's parent is decided by its delivery under exactly the
// reply's grant, read in one statement through the parent's identity and
// the receipt under that grant naming that grant's account, never by
// another grant's record:
//   - the parent's first delivery under that grant, pending, is waited for
//     and its apply wakes the reply;
//   - applied under another grant only, it is refused, also while a third
//     grant's claim of it is pending;
//   - this grant's claim whose receipt names another account, or a claim
//     refused, is refused;
//   - a sealed comment of another post is refused;
//   - a sealed parent with no identity (stored before 00129) keeps the
//     earlier rule: waited for while pending, refused once rejected, never
//     applied.
func TestSealedNamedComment_ParentDecidedUnderTheExactGrant(t *testing.T) {
	fx := newNamedFx(t)
	ctx := context.Background()

	// The first delivery, under b's own grant, pending: the reply waits for
	// it, and that delivery's apply wakes and admits the reply.
	first := fx.newID()
	fx.receive(fx.sealedComment(first, fx.gb, "First under b.", fx.b, nil), http.StatusAccepted)
	r1 := fx.newID()
	fx.receive(fx.sealedReply(r1, fx.gb, fx.post, first, fx.b), http.StatusAccepted)
	fx.mustDispatch(r1, inbox.OutcomeDeferred)
	if reason, on, _, _ := fx.wait(r1); reason != "awaiting_parent" || on != first {
		t.Fatalf("a reply to a pending first delivery: %q %q", reason, on)
	}
	fx.postpone(r1)
	fx.mustDispatch(first, inbox.OutcomeProcessed)
	if _, _, due, ok := fx.wait(r1); !ok || !due {
		t.Fatalf("the reply after its parent applied: due=%v (%v)", due, ok)
	}
	fx.mustDispatch(r1, inbox.OutcomeProcessed)
	fx.shows("b reads the parent and the reply", fx.b.ref, fx.recordOf(fx.gb), first, r1)

	// Applied under a's grant only; a third account's claim of it pending.
	u := fx.recipient()
	gu := fx.namedGrant(fx.post, u, "comment", true, true)
	onlyA := fx.newID()
	fx.receive(fx.sealedComment(onlyA, fx.ga, "Only a.", fx.a, nil), http.StatusAccepted)
	fx.mustDispatch(onlyA, inbox.OutcomeProcessed)
	fx.receive(fx.sealedComment(onlyA, gu, "Only a.", u, nil), http.StatusOK)
	if st, _, ok := fx.claim(onlyA, gu); !ok || st != "pending" {
		t.Fatalf("u's claim: %q (%v)", st, ok)
	}
	r2 := fx.newID()
	fx.receive(fx.sealedReply(r2, fx.gb, fx.post, onlyA, fx.b), http.StatusAccepted)
	fx.refusedAtDispatch("a reply under b to a parent of a's and u's grants only", r2, "under another post or grant")

	// b's claim pending, but its receipt made to name a's account.
	moved := fx.newID()
	fx.receive(fx.sealedComment(moved, fx.ga, "Moved.", fx.a, nil), http.StatusAccepted)
	fx.mustDispatch(moved, inbox.OutcomeProcessed)
	fx.receive(fx.sealedComment(moved, fx.gb, "Moved.", fx.b, nil), http.StatusOK)
	if _, err := fx.pool.Exec(ctx, `UPDATE federation_inbox_conversation_receipts r SET recipient_user_ref = $3
		 FROM federation_inbox i WHERE i.id = r.inbox_id AND i.activity_uri = $1 AND r.grant_activity_uri = $2`, moved, fx.gb, fx.a.ref); err != nil {
		t.Fatal(err)
	}
	r3 := fx.newID()
	fx.receive(fx.sealedReply(r3, fx.gb, fx.post, moved, fx.b), http.StatusAccepted)
	fx.refusedAtDispatch("a reply whose parent's claim names another account", r3, "under another post or grant")

	// b's claim refused.
	gone := fx.newID()
	fx.receive(fx.sealedComment(gone, fx.ga, "Refused for b.", fx.a, nil), http.StatusAccepted)
	fx.mustDispatch(gone, inbox.OutcomeProcessed)
	fx.receive(fx.sealedComment(gone, fx.gb, "Refused for b.", fx.b, nil), http.StatusOK)
	if _, err := fx.pool.Exec(ctx, `UPDATE federation_inbox_conversation_claims c SET status = 'rejected', reject_reason = 'conversation_invalid'
		 FROM federation_inbox i WHERE i.id = c.inbox_id AND i.activity_uri = $1 AND c.grant_activity_uri = $2`, gone, fx.gb); err != nil {
		t.Fatal(err)
	}
	r4 := fx.newID()
	fx.receive(fx.sealedReply(r4, fx.gb, fx.post, gone, fx.b), http.StatusAccepted)
	fx.refusedAtDispatch("a reply whose parent's claim was refused", r4, "the reply's parent was refused")

	// A sealed comment of another post, under b's grant of that post.
	other := fx.newPost()
	gbo := fx.namedGrant(other, fx.b, "comment", true, true)
	elsewhere := fx.newID()
	fx.receive(fx.seal(federation.ActivityCreate, elsewhere, fx.alice(), other, fx.at,
		map[string]any{"object_type": "Note", "content": "Elsewhere.", federation.MemberAudience: gbo}, fx.b), http.StatusAccepted)
	fx.mustDispatch(elsewhere, inbox.OutcomeProcessed)
	r5 := fx.newID()
	fx.receive(fx.sealedReply(r5, fx.gb, fx.post, elsewhere, fx.b), http.StatusAccepted)
	fx.refusedAtDispatch("a reply to a comment of another post", r5, "is not a comment on this post")

	// A sealed parent stored with no identity keeps the earlier rule.
	old := fx.newID()
	fx.insertStored(old, federation.ActivityCreate, fx.sealedComment(old, fx.gb, "Old.", fx.b, nil))
	r6 := fx.newID()
	fx.receive(fx.sealedReply(r6, fx.gb, fx.post, old, fx.b), http.StatusAccepted)
	fx.mustDispatch(r6, inbox.OutcomeDeferred)
	if reason, on, _, _ := fx.wait(r6); reason != "awaiting_parent" || on != old {
		t.Fatalf("a reply to an old sealed parent: %q %q", reason, on)
	}
	fx.mustDispatch(old, inbox.OutcomeRejected)
	fx.refusedAtDispatch("a reply to a refused old sealed parent", r6, "the reply's parent was refused")

	// No refused reply and no old parent was applied; b's record holds only
	// the first parent and its reply (no claim step ran).
	var n int
	if err := fx.pool.QueryRow(ctx, `SELECT count(*) FROM federation_received_post_comments WHERE activity_uri = ANY($1)`,
		[]string{r2, r3, r4, r5, r6, old}).Scan(&n); err != nil || n != 0 {
		t.Fatalf("applied replies or an old parent: %d (%v)", n, err)
	}
	fx.shows("b's record after the refusals", fx.b.ref, fx.recordOf(fx.gb), first, r1)
}

// The pending bound counts a pending sealed comment and a pending sealed
// claim like any dependent delivery, by both ingresses; an exact repeat
// never meets it.
func TestSealedNamedComment_PendingBound(t *testing.T) {
	fx := newNamedFx(t)
	c := fx.newID()
	envA := fx.sealedComment(c, fx.ga, "Held.", fx.a, nil)
	fx.receive(envA, http.StatusAccepted)
	fx.handler.SetConversationPendingBound(1)
	over := fx.newID()
	if rr := fx.postSingle(fx.sealedComment(over, fx.ga, "Over.", fx.a, nil)); rr.Code != http.StatusTooManyRequests {
		t.Fatalf("a second pending sealed comment at the bound: %d", rr.Code)
	}
	if rr := fx.postBatchTo(fx.handler, fx.sealedComment(over, fx.ga, "Over.", fx.a, nil)); rr.Code != http.StatusTooManyRequests {
		t.Fatalf("a batch at the bound: %d", rr.Code)
	}
	before := fx.stored(c)
	if rr := fx.postSingle(fx.sealedComment(c, fx.gb, "Held.", fx.b, nil)); rr.Code != http.StatusTooManyRequests {
		t.Fatalf("a new sealed claim at the bound: %d %s", rr.Code, rr.Body.String())
	}
	if fx.stored(c) != before || fx.countRows(over) != 0 {
		t.Fatal("a delivery over the bound stored something")
	}
	fx.receive(envA, http.StatusOK)
	fx.handler.SetConversationPendingBound(3)
	fx.receive(fx.sealedComment(c, fx.gb, "Held.", fx.b, nil), http.StatusOK)
	if _, _, ok := fx.claim(c, fx.gb); !ok {
		t.Fatal("the claim under the bound is not stored")
	}
}

// Removing a's account removes a's grant, its receipt and the first
// delivery's evidence, never the comment's logical identity: b's pending
// claim then applies through b's own receipt, b's repeat stays a replay,
// and a later named grant's delivery of the same comment is compared with
// that identity and applies. Nothing reaches a's grant again.
func TestSealedNamedComment_FirstAccountRemoved(t *testing.T) {
	fx := newNamedFx(t)
	d := fx.recipient()
	gd := fx.namedGrant(fx.post, d, "comment", true, true)
	c, text := fx.newID(), "Outlives its first account."
	fx.receive(fx.sealedComment(c, fx.ga, text, fx.a, nil), http.StatusAccepted)
	envB := fx.sealedComment(c, fx.gb, text, fx.b, nil)
	fx.receive(envB, http.StatusOK)
	digest, _, _ := fx.identity(c)

	if _, err := fx.pool.Exec(context.Background(), `DELETE FROM "user" WHERE ref = $1`, fx.a.ref); err != nil {
		t.Fatal(err)
	}
	if got, first, ok := fx.identity(c); !ok || got != digest || first != fx.ga {
		t.Fatalf("the logical identity after the first account is removed: %q %q (%v)", got, first, ok)
	}
	if _, ok := fx.evidence(c); ok {
		t.Fatal("the first delivery's evidence outlives its account")
	}
	rs := fx.receipts(c)
	if _, ok := rs[fx.ga]; ok || len(rs) != 1 || rs[fx.gb].recipient == nil || *rs[fx.gb].recipient != fx.b.ref {
		t.Fatalf("the receipts after the first account is removed: %+v", rs)
	}

	fx.runClaims()
	if status, _, _ := fx.claim(c, fx.gb); status != "processed" {
		t.Fatalf("b's claim after the first account is removed: %q", status)
	}
	fx.shows("b reads the comment", fx.b.ref, fx.recordOf(fx.gb), c)
	before := fx.stored(c)
	if res := fx.postBatch(envB); res[0].Status != "replayed" {
		t.Fatalf("b's repeat: %+v", res[0])
	}
	if fx.stored(c) != before {
		t.Fatal("b's repeat changed what is stored")
	}

	fx.receive(fx.sealedComment(c, gd, text, d, nil), http.StatusOK)
	fx.runClaims()
	if status, _, _ := fx.claim(c, gd); status != "processed" {
		t.Fatalf("the later named grant's claim: %q", status)
	}
	fx.shows("d reads the comment", d.ref, fx.recordOf(gd), c)
	// The first delivery itself can no longer be opened (its account is
	// gone): the dispatcher refused it, and that changed no claim.
	if row, _ := fx.storedRow(c); row.Status != "rejected" || row.RejectReason == nil || *row.RejectReason != string(federation.InboxStatusDecryptFailed) {
		t.Fatalf("the first delivery after its account is removed: %s %v", row.Status, row.RejectReason)
	}
	if status, _, _ := fx.claim(c, fx.gb); status != "processed" {
		t.Fatalf("b's claim after the first delivery is refused: %q", status)
	}
	if n := len(fx.receipts(c)); n != 2 {
		t.Fatalf("receipts: %d", n)
	}
}

// A sealed comment row stored without the authenticated receipt rows (a
// row stored before 00129, or by a receiver without the opener) is never
// read as a named comment: it is refused at dispatch, and a later sealed
// delivery of the same id under a named grant is answered from that stored
// row as before (§12.1, outside the profile), never accepted, and claims
// nothing.
func TestSealedNamedComment_OldSealedRowNotUpgraded(t *testing.T) {
	fx := newNamedFx(t)
	c := fx.newID()
	fx.insertStored(c, federation.ActivityCreate, fx.sealedComment(c, fx.ga, "Old.", fx.a, nil))
	fx.mustDispatch(c, inbox.OutcomeRejected)
	if row, _ := fx.storedRow(c); row.RejectReason == nil || *row.RejectReason != string(federation.InboxStatusConversationInvalid) {
		t.Fatalf("the old row: %v", row.RejectReason)
	}
	before := fx.stored(c)
	named := fx.sealedComment(c, fx.gb, "Old.", fx.b, nil)
	if rr := fx.postSingle(named); rr.Code == http.StatusAccepted {
		t.Fatalf("a named delivery of an old sealed row: %d", rr.Code)
	}
	if res := fx.postBatch(named); res[0].Status == "accepted" {
		t.Fatalf("a batch named delivery of an old sealed row: %+v", res[0])
	}
	if fx.stored(c) != before {
		t.Fatal("a named delivery of an old sealed row changed what is stored")
	}
	if _, _, ok := fx.identity(c); ok {
		t.Fatal("an old sealed row was given a logical identity")
	}
	if n := len(fx.receipts(c)); n != 0 {
		t.Fatalf("an old sealed row has %d receipts", n)
	}
}

// Without conversation-1 negotiated, a sealed comment is not a receipt
// candidate: nothing of it is recorded as a named comment and nothing is
// applied.
func TestSealedNamedComment_NoProfile(t *testing.T) {
	fx := newNamedFx(t)
	fx.withProfiles(federation.ProfileShareLifecycle1)
	fx.wire(sealedUserRef(fx.pool), fx.senderKey, nil, fx.pool)
	fx.setCaps([]string{federation.ProfileShareLifecycle1})
	c := fx.newID()
	rr := fx.postSingle(fx.sealedComment(c, fx.ga, "No profile.", fx.a, nil))
	if rr.Code == http.StatusAccepted {
		fx.mustDispatch(c, inbox.OutcomeRejected)
	} else if rr.Code < 400 || rr.Code >= 500 {
		t.Fatalf("without the profile: %d %s", rr.Code, rr.Body.String())
	}
	if _, ok := fx.evidence(c); ok {
		t.Fatal("evidence without the profile")
	}
	if _, _, ok := fx.identity(c); ok {
		t.Fatal("an identity without the profile")
	}
	var n int
	if err := fx.pool.QueryRow(context.Background(), `SELECT count(*) FROM federation_received_post_comments WHERE activity_uri = $1`, c).Scan(&n); err != nil || n != 0 {
		t.Fatalf("applied without the profile: %d (%v)", n, err)
	}
}

// The receiver decides under the grant's lock from the delivery's own
// receipt under exactly that grant: a named grant applies only a delivery
// whose receipt names its account, a peer-wide grant only one in clear,
// and a delivery with no receipt under the named grant applies nothing.
func TestSealedNamedComment_ApplyBindsTheExactReceipt(t *testing.T) {
	fx := newNamedFx(t)
	gp := fx.peerWideGrant(fx.post, "comment")
	ctx := context.Background()
	apply := func(env []byte) inbox.ConversationDecision {
		t.Helper()
		logical, err := federation.Unmarshal(env)
		if err != nil {
			t.Fatal(err)
		}
		dec, err := fx.svc.ApplyComment(ctx, fx.peerID, logical)
		if err != nil {
			t.Fatal(err)
		}
		return dec
	}
	// A plaintext delivery under the peer-wide grant whose receipt is made
	// to name an account: refused, nothing applied.
	p := fx.newID()
	plain := fx.comment(p, gp, fx.post)
	fx.receive(plain, http.StatusAccepted)
	if _, err := fx.pool.Exec(ctx, `UPDATE federation_inbox_conversation_receipts r SET recipient_user_ref = $2
		 FROM federation_inbox i WHERE i.id = r.inbox_id AND i.activity_uri = $1`, p, fx.a.ref); err != nil {
		t.Fatal(err)
	}
	if dec := apply(plain); dec.Refused != federation.InboxStatusAudienceRefused {
		t.Fatalf("a peer-wide grant with a receipt naming an account: %+v", dec)
	}
	// The same plaintext delivery named under a's grant: no receipt under
	// that grant, refused.
	var named map[string]any
	_ = json.Unmarshal(plain, &named)
	named[federation.MemberAudience] = fx.ga
	b, _ := json.Marshal(named)
	if dec := apply(b); dec.Refused != federation.InboxStatusAudienceRefused {
		t.Fatalf("a named grant with no receipt under it: %+v", dec)
	}
	// A sealed comment whose receipt under a's grant is made to name b:
	// refused at dispatch (opened for a) and by the receiver.
	c := fx.newID()
	fx.receive(fx.sealedComment(c, fx.ga, "Bound.", fx.a, nil), http.StatusAccepted)
	if _, err := fx.pool.Exec(ctx, `UPDATE federation_inbox_conversation_receipts r SET recipient_user_ref = $2
		 FROM federation_inbox i WHERE i.id = r.inbox_id AND i.activity_uri = $1`, c, fx.b.ref); err != nil {
		t.Fatal(err)
	}
	fx.mustDispatch(c, inbox.OutcomeRejected)
	var n int
	if err := fx.pool.QueryRow(ctx, `SELECT count(*) FROM federation_received_post_comments WHERE activity_uri IN ($1, $2)`, p, c).Scan(&n); err != nil || n != 0 {
		t.Fatalf("applied against another receipt: %d (%v)", n, err)
	}
}
