// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// #1608: a signed-in user's top-level comment on a received asset, against
// a live database, the production inbound grant record and the production
// activities writer. Skips without AA_DB_PASSWORD.

package receivedassets_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/inboundgrants"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/receivedassets"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/receivedposts"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/openapi"
)

// scoped applies an aa:Share of r's asset at scope, peer-wide or (target
// set) to that local actor, and returns its activity id.
func (f *likeFx) scoped(r record, scope federation.ShareScope, target string) string {
	f.t.Helper()
	act := r.peer.url + "/activities/share-" + uuid.NewString()
	if _, err := f.grants.ApplyShare(context.Background(), inboundgrants.Share{
		PeerID: r.peer.id, ActivityURI: act, GrantorActorURI: r.peer.url + "/users/alice",
		ObjectKind: federation.ShareObjectKindAsset, ObjectURI: r.object, Scope: scope, TargetUserURI: target,
	}); err != nil {
		f.t.Fatal(err)
	}
	return act
}

// comment is POST .../comments as written, with body and an optional parent.
func (f *likeFx) comment(ctx context.Context, id uuid.UUID, body string, parent *string) answer {
	f.t.Helper()
	resp, err := f.lh.CreateReceivedAssetComment(ctx, openapi.CreateReceivedAssetCommentRequestObject{Id: id,
		Body: &openapi.CreateReceivedAssetCommentJSONRequestBody{Body: body, InReplyTo: parent}})
	if err != nil {
		f.t.Fatal(err)
	}
	return written(f.t, resp.VisitCreateReceivedAssetCommentResponse)
}

// commented counts the given users' activities and comments rows.
func (f *likeFx) commented(users ...int64) (acts, comments int) {
	f.t.Helper()
	acts, _ = f.recorded(users...)
	if err := f.pool.QueryRow(context.Background(), `SELECT count(*) FROM comments WHERE author_user_ref = ANY($1)`, users).Scan(&comments); err != nil {
		f.t.Fatal(err)
	}
	return acts, comments
}

// commentRefused fails unless a comment on id by ctx's user answers status
// with no-store and the wanted body, and records nothing.
func (f *likeFx) commentRefused(what string, ctx context.Context, id uuid.UUID, status int, wantBody string, users ...int64) {
	f.t.Helper()
	acts, rows := f.commented(users...)
	a := f.comment(ctx, id, "A note.", nil)
	is(f.t, what, a, status)
	if wantBody != "" && strings.TrimSpace(a.body) != wantBody {
		f.t.Fatalf("%s: body %q, want %s", what, a.body, wantBody)
	}
	if a2, r2 := f.commented(users...); a2 != acts || r2 != rows {
		f.t.Fatalf("%s recorded something: activities %d -> %d, comments rows %d -> %d", what, acts, a2, rows, r2)
	}
}

// commentActivity is a comment Create as recorded.
type commentActivity struct {
	uri, kind, to, target, peer, objectKind, record, content string
	postKeys, parentKeys                                     bool
	toCount                                                  int
}

func (f *likeFx) commentOf(user int64) commentActivity {
	f.t.Helper()
	var c commentActivity
	var to []byte
	err := f.pool.QueryRow(context.Background(), `SELECT activity_uri, object_kind, to_uris, payload->>'target_uri', payload->>'target_peer_id',
		       payload->>'target_object_kind', payload->>'target_received_asset_id', payload->>'content',
		       payload ?| array['target_post_id', 'target_post_title'], payload ?| array['inReplyTo', 'in_reply_to_uri']
		  FROM activities WHERE actor_user_ref = $1 AND activity_type = 'Create' ORDER BY published_at DESC, id DESC LIMIT 1`, user).
		Scan(&c.uri, &c.kind, &to, &c.target, &c.peer, &c.objectKind, &c.record, &c.content, &c.postKeys, &c.parentKeys)
	if err != nil {
		f.t.Fatalf("comment of %d: %v", user, err)
	}
	var list []string
	if err := json.Unmarshal(to, &list); err != nil {
		f.t.Fatalf("comment of %d: to %s", user, to)
	}
	c.toCount = len(list)
	if len(list) > 0 {
		c.to = list[0]
	}
	return c
}

// Two signed-in users under one peer-wide comment grant each comment once:
// each a v1 comment Create of the asset's URI, addressed to the record's
// verified announcing actor, bound to the record's peer and naming the
// asset kind and the record, with the trimmed body, no parent and no post
// keys; 201 answers its id and content. A second comment is a second
// Create. No comments row is written, and the post-only list of a user's
// own comments does not show it. Anonymous, no capability, and an unknown
// id are refused; system.admin passes the capability check.
func TestCreateReceivedAssetComment_TwoUsers(t *testing.T) {
	f := newLikeFx(t)
	f.cleanActivities(f.u1, f.u2, f.admin)
	r := f.complete(f.peerA, "public")
	f.scoped(r, federation.ShareScopeComment, "")
	u1, u2 := f.signedIn(f.u1, "posts.comment"), f.signedIn(f.u2, "posts.comment")

	for _, c := range []struct {
		what string
		ctx  context.Context
		user int64
	}{{"u1", u1, f.u1}, {"u2", u2, f.u2}} {
		_, rows := f.commented(c.user)
		a := f.comment(c.ctx, r.id, "  A note from "+c.what+".  ", nil)
		is(t, c.what+" comments", a, http.StatusCreated)
		var created struct {
			ReceivedAssetID string `json:"received_asset_id"`
			ActivityURI     string `json:"activity_uri"`
			Content         string `json:"content"`
		}
		if err := json.Unmarshal([]byte(a.body), &created); err != nil {
			t.Fatalf("%s: body %q: %v", c.what, a.body, err)
		}
		got := f.commentOf(c.user)
		want := commentActivity{uri: created.ActivityURI, kind: "comment", to: r.peer.url + "/users/alice", target: r.object,
			peer: r.peer.id.String(), objectKind: "asset", record: r.id.String(), content: "A note from " + c.what + ".", toCount: 1}
		if got != want {
			t.Fatalf("%s's comment: %+v, want %+v", c.what, got, want)
		}
		if created.ReceivedAssetID != r.id.String() || created.Content != want.content || !strings.HasPrefix(created.ActivityURI, localBase+"/") {
			t.Fatalf("%s's 201: %+v", c.what, created)
		}
		if _, n := f.commented(c.user); n != rows {
			t.Fatalf("%s's comment wrote %d comments rows", c.what, n-rows)
		}
		if err := pgx.BeginFunc(context.Background(), f.pool, func(tx pgx.Tx) error {
			own, err := receivedposts.Service{}.OwnComments(context.Background(), tx, c.user, nil, 10)
			if err == nil && len(own) != 0 {
				err = errors.New("listed")
			}
			return err
		}); err != nil {
			t.Fatalf("%s's asset comment in the post-only own list: %v", c.what, err)
		}
	}
	acts, _ := f.recorded(f.u1)
	is(t, "u1 comments again", f.comment(u1, r.id, "Another.", nil), http.StatusCreated)
	if a, _ := f.recorded(f.u1); a != acts+1 {
		t.Fatalf("a second comment recorded %d activities, want 1", a-acts)
	}
	f.commentRefused("anonymous", context.Background(), r.id, http.StatusUnauthorized, "", f.u1, f.u2)
	f.commentRefused("no posts.comment", f.signedIn(f.u1, "posts.like"), r.id, http.StatusForbidden, `{"error":"posts.comment capability required"}`, f.u1)
	f.commentRefused("an unknown record", u1, uuid.New(), http.StatusNotFound, notFoundBody, f.u1)
	is(t, "system.admin passes the capability check", f.comment(f.signedIn(f.admin, "system.admin"), r.id, "Admin.", nil), http.StatusCreated)
}

// The body is trimmed and must then hold 1 to 10,000 runes; a request that
// names a parent is refused (this operation is top-level only), never
// recorded as a top-level comment; a missing body is refused. Each is 400
// no-store and records nothing, checked before the record is read (an
// unknown id answers the same 400).
func TestCreateReceivedAssetComment_BodyAndParentRules(t *testing.T) {
	f := newLikeFx(t)
	f.cleanActivities(f.u1)
	r := f.complete(f.peerA, "public")
	f.scoped(r, federation.ShareScopeComment, "")
	u1 := f.signedIn(f.u1, "posts.comment")
	parent := r.peer.url + "/activities/" + uuid.NewString()
	empty := ""
	for _, c := range []struct {
		what, body string
		parent     *string
		id         uuid.UUID
		want       string
	}{
		{"an empty body", "", nil, r.id, "body is required"},
		{"a blank body", " \n\t ", nil, r.id, "body is required"},
		{"10,001 runes", strings.Repeat("é", 10001), nil, r.id, "body is too long"},
		{"a parent", "A reply.", &parent, r.id, "in_reply_to is not accepted: a comment on a received asset is top-level only"},
		{"an empty parent", "A reply.", &empty, r.id, "in_reply_to is not accepted: a comment on a received asset is top-level only"},
		{"a parent on an unknown id", "A reply.", &parent, uuid.New(), "in_reply_to is not accepted: a comment on a received asset is top-level only"},
	} {
		acts, rows := f.commented(f.u1)
		a := f.comment(u1, c.id, c.body, c.parent)
		is(t, c.what, a, http.StatusBadRequest)
		var e struct {
			Error string `json:"error"`
		}
		if err := json.Unmarshal([]byte(a.body), &e); err != nil || e.Error != c.want {
			t.Fatalf("%s: body %q, want error %q", c.what, a.body, c.want)
		}
		if a2, r2 := f.commented(f.u1); a2 != acts || r2 != rows {
			t.Fatalf("%s recorded something", c.what)
		}
	}
	resp, err := f.lh.CreateReceivedAssetComment(u1, openapi.CreateReceivedAssetCommentRequestObject{Id: r.id})
	if err != nil {
		t.Fatal(err)
	}
	is(t, "a missing body", written(t, resp.VisitCreateReceivedAssetCommentResponse), http.StatusBadRequest)
	is(t, "10,000 runes", f.comment(u1, r.id, " "+strings.Repeat("é", 10000)+" ", nil), http.StatusCreated)
	if c := f.commentOf(f.u1); c.content != strings.Repeat("é", 10000) || c.parentKeys {
		t.Fatalf("the 10,000-rune comment: %d runes, parent keys %v", len([]rune(c.content)), c.parentKeys)
	}
}

// Scope and the viewing rule: a view-only share lets the caller see the
// asset but not comment (403, nothing recorded); a comment grant bound to
// one user covers only that user (another gets the opaque 404); a team
// record, an expired or revoked grant, a withdrawn record and a disabled
// peer are each the opaque 404. A revoked direct grant is not replaced by a
// live collection grant at comment scope whose membership lists the asset:
// the received-asset rule reads direct asset grants only.
func TestCreateReceivedAssetComment_ScopeAndViewRule(t *testing.T) {
	f := newLikeFx(t)
	f.cleanActivities(f.u1, f.u2)
	ctx := context.Background()
	u1, u2 := f.signedIn(f.u1, "posts.comment"), f.signedIn(f.u2, "posts.comment")

	viewOnly := f.complete(f.peerA, "public")
	f.scoped(viewOnly, federation.ShareScopeView, "")
	f.commentRefused("a view-only share", u1, viewOnly.id, http.StatusForbidden, `{"error":"commenting on this received asset is not allowed"}`, f.u1)
	if st, _ := f.state(u1, viewOnly.id); st.status != http.StatusOK {
		t.Fatalf("the view-only record is not viewable: %+v", st)
	}

	named := f.complete(f.peerA, "public")
	f.scoped(named, federation.ShareScopeComment, localBase+"/users/"+f.u1Name)
	f.commentRefused("another user under a comment grant bound to u1", u2, named.id, http.StatusNotFound, notFoundBody, f.u2)
	is(t, "u1 under the comment grant bound to u1", f.comment(u1, named.id, "Mine.", nil), http.StatusCreated)

	team := f.complete(f.peerA, "team")
	f.scoped(team, federation.ShareScopeComment, "")
	f.commentRefused("a team record", u1, team.id, http.StatusNotFound, notFoundBody, f.u1)

	expired := f.complete(f.peerA, "public")
	f.scoped(expired, federation.ShareScopeComment, "")
	if _, err := f.pool.Exec(ctx, `UPDATE federation_inbound_grants SET expires_at = now() - interval '1 second' WHERE object_uri = $1`, expired.object); err != nil {
		t.Fatal(err)
	}
	f.commentRefused("an expired grant", u1, expired.id, http.StatusNotFound, notFoundBody, f.u1)

	withdrawn := f.complete(f.peerA, "public")
	f.scoped(withdrawn, federation.ShareScopeComment, "")
	f.withdraw(withdrawn, nil)
	f.commentRefused("a withdrawn record", u1, withdrawn.id, http.StatusNotFound, notFoundBody, f.u1)

	// A revoked direct grant, with only a live collection grant at comment
	// scope whose membership lists the asset left.
	revoked := f.complete(f.peerA, "public")
	share := f.scoped(revoked, federation.ShareScopeComment, "")
	is(t, "u1 under the direct comment grant", f.comment(u1, revoked.id, "Before.", nil), http.StatusCreated)
	collection := revoked.peer.url + "/collections/" + uuid.NewString()
	if _, err := f.grants.ApplyShare(ctx, inboundgrants.Share{
		PeerID: revoked.peer.id, ActivityURI: revoked.peer.url + "/activities/share-" + uuid.NewString(), GrantorActorURI: revoked.peer.url + "/users/alice",
		ObjectKind: federation.ShareObjectKindCollection, ObjectURI: collection, Scope: federation.ShareScopeComment,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.pool.Exec(ctx, `INSERT INTO federation_inbound_memberships (peer_id, container_uri, member_uri) VALUES ($1, $2, $3)`,
		revoked.peer.id, collection, revoked.object); err != nil {
		t.Fatal(err)
	}
	f.revoke(revoked, share)
	f.commentRefused("a revoked direct grant with only a collection alternative", u1, revoked.id, http.StatusNotFound, notFoundBody, f.u1)

	disabled := f.complete(f.peerA, "public")
	f.scoped(disabled, federation.ShareScopeComment, "")
	if _, err := f.pool.Exec(ctx, `UPDATE federation_peers SET enabled = FALSE WHERE id = $1`, f.peerA.id); err != nil {
		t.Fatal(err)
	}
	f.commentRefused("a disabled peer", u1, disabled.id, http.StatusNotFound, notFoundBody, f.u1)
}

// The recipient comes only from the record: a record announced by a
// same-origin actor URI that is not a canonical actor (RecipientOK) is the
// opaque 404 with nothing recorded, never a peer-wide comment; a record
// whose peer is another origin's (its asset is not on that peer's origin)
// is the same 404. The canonical actor is accepted.
func TestCreateReceivedAssetComment_RecipientAndOwnership(t *testing.T) {
	f := newLikeFx(t)
	f.cleanActivities(f.u1)
	u1 := f.signedIn(f.u1, "posts.comment")
	for _, actor := range []string{f.peerA.url + "/users/alice/", f.peerA.url + "/actors/alice", f.peerA.url + "/users"} {
		r := f.completeAs(f.peerA, actor)
		f.scoped(r, federation.ShareScopeComment, "")
		f.commentRefused("a record announced by "+actor, u1, r.id, http.StatusNotFound, notFoundBody, f.u1)
	}
	// The record names an asset on another origin, and the peer's grant
	// names that same URI, so the viewing rule passes and only the origin
	// binding refuses it.
	foreign := f.completeAs(f.peerA, f.peerA.url+"/users/alice", "https://elsewhere.example/assets/"+uuid.NewString())
	f.scoped(foreign, federation.ShareScopeComment, "")
	if st, _ := f.state(u1, foreign.id); st.status != http.StatusOK {
		t.Fatalf("the cross-origin record is not viewable: %+v", st)
	}
	f.commentRefused("a record whose asset is not on its peer's origin", u1, foreign.id, http.StatusNotFound, notFoundBody, f.u1)
	canonical := f.completeAs(f.peerA, f.peerA.url+"/users/alice")
	f.scoped(canonical, federation.ShareScopeComment, "")
	is(t, "a record announced by the canonical actor", f.comment(u1, canonical.id, "Hello.", nil), http.StatusCreated)
	if c := f.commentOf(f.u1); c.to != f.peerA.url+"/users/alice" || c.peer != f.peerA.id.String() || c.target != canonical.object {
		t.Fatalf("the comment is bound to %+v", c)
	}
	if !receivedassets.RecipientOK(f.peerA.url+"/users/alice", f.peerA.url) {
		t.Fatal("RecipientOK refuses the canonical actor")
	}
}

// A revoke committed while the comment waits for the asset's grant rows is
// seen by its second read: 404, nothing recorded. The comment is observed
// blocked on exactly the shared FOR SHARE of the grants (the Like's lock
// order) before the revoke commits, so the order is deterministic.
func TestCreateReceivedAssetComment_RevokeDuringGrantLockWait(t *testing.T) {
	f := newLikeFx(t)
	f.cleanActivities(f.u1)
	ctx := context.Background()
	r := f.complete(f.peerA, "public")
	share := f.scoped(r, federation.ShareScopeComment, "")
	holder, err := f.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer holder.Rollback(ctx)
	if _, err := holder.Exec(ctx, `SELECT 1 FROM federation_inbound_grants WHERE peer_id = $1 AND grant_activity_uri = $2 FOR UPDATE`,
		r.peer.id, share); err != nil {
		t.Fatal(err)
	}
	done := make(chan answer, 1)
	go func() { done <- f.comment(f.signedIn(f.u1, "posts.comment"), r.id, "Waiting.", nil) }()
	deadline := time.Now().Add(10 * time.Second)
	for {
		var pid int
		err := f.pool.QueryRow(ctx, `SELECT pid FROM pg_stat_activity
			 WHERE datname = current_database() AND wait_event_type = 'Lock'
			   AND query LIKE '%FROM federation_inbound_grants%object_kind = ''asset''%ORDER BY grant_activity_uri FOR SHARE%'`).Scan(&pid)
		if err == nil {
			break
		}
		if !errors.Is(err, pgx.ErrNoRows) || time.Now().After(deadline) {
			t.Fatalf("the comment never blocked on the grant rows: %v", err)
		}
		select {
		case a := <-done:
			t.Fatalf("the comment returned without waiting for the grant rows: %+v", a)
		case <-time.After(10 * time.Millisecond):
		}
	}
	if _, err := holder.Exec(ctx, `UPDATE federation_inbound_grants SET state = 'ended', end_reason = 'revoked', ended_at = now()
		 WHERE peer_id = $1 AND grant_activity_uri = $2`, r.peer.id, share); err != nil {
		t.Fatal(err)
	}
	if err := holder.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	a := <-done
	is(t, "a comment waiting while the grant is revoked", a, http.StatusNotFound)
	if acts, rows := f.commented(f.u1); acts != 0 || rows != 0 {
		t.Fatalf("the refused comment recorded %d activities and %d comments rows", acts, rows)
	}
}

// detail is GET /federation/received-assets/{id} as written, with whether
// the 200 body carries can_comment and its value.
func (f *likeFx) detail(ctx context.Context, id uuid.UUID) (a answer, present, can bool) {
	f.t.Helper()
	resp, err := f.lh.GetReceivedAsset(ctx, openapi.GetReceivedAssetRequestObject{Id: id})
	if err != nil {
		f.t.Fatal(err)
	}
	a = written(f.t, resp.VisitGetReceivedAssetResponse)
	if a.status == http.StatusOK {
		var body map[string]json.RawMessage
		if err := json.Unmarshal([]byte(a.body), &body); err != nil {
			f.t.Fatalf("detail body %q: %v", a.body, err)
		}
		raw, ok := body["can_comment"]
		present = ok
		if ok && json.Unmarshal(raw, &can) != nil {
			f.t.Fatalf("can_comment %s", raw)
		}
	}
	return a, present, can
}

// mustCan fails unless the detail is 200 no-store carrying can_comment=want.
func (f *likeFx) mustCan(what string, ctx context.Context, id uuid.UUID, want bool) {
	f.t.Helper()
	a, present, can := f.detail(ctx, id)
	if a.status != http.StatusOK || a.cache != "no-store" || !present || can != want {
		f.t.Fatalf("%s: %d (Cache-Control %q) can_comment present=%v value=%v, want 200 no-store with %v", what, a.status, a.cache, present, can, want)
	}
}

// The detail view's comment affordance (#1608) is true only for a caller
// holding posts.comment (or system.admin) whom a live, unexpired direct
// asset grant at comment scope covers on a viewable record; it is sent, true
// or false, on every 200, and records nothing. Two accounts under a
// peer-wide comment grant both see true. A view-only share, a comment grant
// that ended or expired beside a live view grant, another account than the
// one a comment grant is bound to, and a missing capability see false. A
// disabled peer's record stays the opaque 404 with no affordance.
func TestGetReceivedAsset_CanComment(t *testing.T) {
	f := newLikeFx(t)
	f.cleanActivities(f.u1, f.u2, f.admin)
	ctx := context.Background()
	u1, u2 := f.signedIn(f.u1, "posts.comment"), f.signedIn(f.u2, "posts.comment")

	shared := f.complete(f.peerA, "public")
	f.scoped(shared, federation.ShareScopeComment, "")
	acts, _ := f.recorded(f.u1, f.u2, f.admin)
	f.mustCan("u1 under a peer-wide comment grant", u1, shared.id, true)
	f.mustCan("u2 under a peer-wide comment grant", u2, shared.id, true)
	f.mustCan("u1 without posts.comment", f.signedIn(f.u1, "posts.like"), shared.id, false)
	f.mustCan("u1 with no capability", f.signedIn(f.u1), shared.id, false)
	f.mustCan("system.admin passes the capability check", f.signedIn(f.admin, "system.admin"), shared.id, true)

	viewOnly := f.complete(f.peerA, "public")
	f.scoped(viewOnly, federation.ShareScopeView, "")
	f.mustCan("a view-only share", u1, viewOnly.id, false)

	// A comment grant bound to u1 beside a peer-wide view grant (two
	// tuples: one live peer-wide grant per tuple).
	ended := f.complete(f.peerA, "public")
	share := f.scoped(ended, federation.ShareScopeComment, localBase+"/users/"+f.u1Name)
	f.scoped(ended, federation.ShareScopeView, "")
	f.mustCan("before the comment grant ends", u1, ended.id, true)
	if _, err := f.pool.Exec(ctx, `UPDATE federation_inbound_grants SET state = 'ended', end_reason = 'revoked', ended_at = now()
		 WHERE peer_id = $1 AND grant_activity_uri = $2`, ended.peer.id, share); err != nil {
		t.Fatal(err)
	}
	f.mustCan("a comment grant that ended, beside a live view grant", u1, ended.id, false)

	expired := f.complete(f.peerA, "public")
	share = f.scoped(expired, federation.ShareScopeComment, localBase+"/users/"+f.u1Name)
	f.scoped(expired, federation.ShareScopeView, "")
	f.mustCan("before the comment grant expires", u1, expired.id, true)
	if _, err := f.pool.Exec(ctx, `UPDATE federation_inbound_grants SET expires_at = now() - interval '1 second'
		 WHERE peer_id = $1 AND grant_activity_uri = $2`, expired.peer.id, share); err != nil {
		t.Fatal(err)
	}
	f.mustCan("a comment grant that expired, beside a live view grant", u1, expired.id, false)

	named := f.complete(f.peerA, "public")
	f.scoped(named, federation.ShareScopeComment, localBase+"/users/"+f.u1Name)
	f.scoped(named, federation.ShareScopeView, "")
	f.mustCan("u1 under the comment grant bound to u1", u1, named.id, true)
	f.mustCan("u2, another account, under a peer-wide view grant only", u2, named.id, false)

	if a2, _ := f.recorded(f.u1, f.u2, f.admin); a2 != acts {
		t.Fatalf("the detail view recorded %d activities", a2-acts)
	}

	disabled := f.complete(f.peerA, "public")
	f.scoped(disabled, federation.ShareScopeComment, "")
	f.mustCan("before the peer is disabled", u1, disabled.id, true)
	if _, err := f.pool.Exec(ctx, `UPDATE federation_peers SET enabled = FALSE WHERE id = $1`, f.peerA.id); err != nil {
		t.Fatal(err)
	}
	if a, present, _ := f.detail(u1, disabled.id); a.status != http.StatusNotFound || a.cache != "no-store" || present {
		t.Fatalf("a disabled peer's record: %+v present=%v, want the opaque 404 without the affordance", a, present)
	}
}
