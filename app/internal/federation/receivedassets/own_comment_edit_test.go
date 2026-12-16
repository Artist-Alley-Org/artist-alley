// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// #1608: a signed-in user's read and edit of their own comment on a received
// asset, against a live database and the production activities writer and
// inbound grant record. Skips without AA_DB_PASSWORD.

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
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/receivedassets"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/openapi"
)

// ownText is GET .../received-asset-contributions/comments/{id} as written,
// with the body when the answer is 200.
func (f *likeFx) ownText(ctx context.Context, id uuid.UUID) (answer, string) {
	f.t.Helper()
	resp, err := f.lh.GetOwnReceivedAssetComment(ctx, openapi.GetOwnReceivedAssetCommentRequestObject{Id: id})
	if err != nil {
		f.t.Fatal(err)
	}
	a := writtenAt(f.t, receivedassets.ContributionsPathPrefix+"/comments/"+id.String(), resp.VisitGetOwnReceivedAssetCommentResponse)
	var b struct {
		Body string `json:"body"`
	}
	if a.status == http.StatusOK {
		if err := json.Unmarshal([]byte(a.body), &b); err != nil {
			f.t.Fatalf("read body %q: %v", a.body, err)
		}
	}
	return a, b.Body
}

// editOwn is PATCH .../received-asset-contributions/comments/{id} as written.
func (f *likeFx) editOwn(h *receivedassets.Handler, ctx context.Context, id uuid.UUID, body *string) (answer, error) {
	f.t.Helper()
	req := openapi.EditOwnReceivedAssetCommentRequestObject{Id: id}
	if body != nil {
		req.Body = &openapi.EditOwnReceivedAssetCommentJSONRequestBody{Body: *body}
	}
	resp, err := h.EditOwnReceivedAssetComment(ctx, req)
	if err != nil {
		return answer{}, err
	}
	return writtenAt(f.t, receivedassets.ContributionsPathPrefix+"/comments/"+id.String(), resp.VisitEditOwnReceivedAssetCommentResponse), nil
}

func (f *likeFx) mustEdit(what string, ctx context.Context, id uuid.UUID, body string, status int) {
	f.t.Helper()
	a, err := f.editOwn(f.lh, ctx, id, &body)
	if err != nil {
		f.t.Fatalf("%s: %v", what, err)
	}
	is(f.t, what, a, status)
}

// updates counts user's local comment Updates.
func (f *likeFx) updates(user int64) int {
	f.t.Helper()
	var n int
	if err := f.pool.QueryRow(context.Background(), `SELECT count(*) FROM activities WHERE actor_user_ref = $1 AND activity_type = 'Update'`, user).Scan(&n); err != nil {
		f.t.Fatal(err)
	}
	return n
}

// refusedRead fails unless a read and an edit of id by ctx's user are both
// the 404 "comment not found", no-store, recording nothing.
func (f *likeFx) refusedRead(what string, ctx context.Context, id uuid.UUID, user int64) {
	f.t.Helper()
	acts, _ := f.recorded(user)
	a, _ := f.ownText(ctx, id)
	is(f.t, what+" (read)", a, http.StatusNotFound)
	if strings.TrimSpace(a.body) != `{"error":"comment not found"}` {
		f.t.Fatalf("%s: read body %q", what, a.body)
	}
	f.mustEdit(what+" (edit)", ctx, id, "An edit.", http.StatusNotFound)
	if a2, _ := f.recorded(user); a2 != acts {
		f.t.Fatalf("%s recorded %d activities", what, a2-acts)
	}
}

// The author reads the comment's text and edits it, twice: each edit is one
// Update of exactly that comment (the Create's actor, object and identity,
// naming the Create, to its recipient, bound to its peer, asset and record
// with the asset kind, no post key), each later than the last, and the read
// shows the newest text. The Create itself is unchanged. Another author's
// comment is untouched. Another user, an unknown id, a received-post comment
// and an incomplete record are the uniform 404; no capability is 403,
// anonymous 401, bad bodies 400, every answer no-store.
func TestOwnReceivedAssetComment_ReadAndEdit(t *testing.T) {
	f := newLikeFx(t)
	f.cleanActivities(f.u1, f.u2)
	ctx := context.Background()
	r := f.complete(f.peerA, "public")
	f.scoped(r, federation.ShareScopeComment, "")
	u1, u2 := f.signedIn(f.u1, "posts.comment"), f.signedIn(f.u2, "posts.comment")
	is(t, "u1 comments", f.comment(u1, r.id, "The first text.", nil), http.StatusCreated)
	created := f.commentOf(f.u1)
	id := f.createID(created.uri)
	is(t, "u2 comments", f.comment(u2, r.id, "Bea's text.", nil), http.StatusCreated)
	theirs := f.createID(f.commentOf(f.u2).uri)
	var createdBefore string
	if err := f.pool.QueryRow(ctx, `SELECT payload::text || to_uris::text || object_uri || published_at::text FROM activities WHERE id = $1`, id).Scan(&createdBefore); err != nil {
		t.Fatal(err)
	}

	if a, body := f.ownText(u1, id); a.status != http.StatusOK || a.cache != "no-store" || body != "The first text." || strings.Contains(a.body, r.object) {
		t.Fatalf("u1's read: %+v %q", a, body)
	}
	f.mustEdit("u1 edits", u1, id, "  The second text.  ", http.StatusNoContent)
	time.Sleep(2 * time.Millisecond)
	f.mustEdit("u1 edits again", u1, id, "The third text.", http.StatusNoContent)
	if a, body := f.ownText(u1, id); a.status != http.StatusOK || body != "The third text." {
		t.Fatalf("u1's read after the edits: %+v %q", a, body)
	}
	rows, err := f.pool.Query(ctx, `SELECT actor_uri, object_uri, object_local_id, to_uris->>0, jsonb_array_length(to_uris), payload->>'content',
	       payload->>'create_activity_uri', payload->>'target_peer_id', payload->>'target_uri', payload->>'target_object_kind',
	       payload->>'target_received_asset_id', payload ? 'target_post_id', published_at
	  FROM activities WHERE actor_user_ref = $1 AND activity_type = 'Update' ORDER BY published_at, id`, f.u1)
	if err != nil {
		t.Fatal(err)
	}
	var cActor, cObject, cLocal string
	if err := f.pool.QueryRow(ctx, `SELECT actor_uri, object_uri, object_local_id FROM activities WHERE id = $1`, id).Scan(&cActor, &cObject, &cLocal); err != nil {
		t.Fatal(err)
	}
	var texts []string
	var last time.Time
	for rows.Next() {
		var actor, object, local, to, content, create, peer, target, kind, record string
		var toN int
		var post bool
		var published time.Time
		if err := rows.Scan(&actor, &object, &local, &to, &toN, &content, &create, &peer, &target, &kind, &record, &post, &published); err != nil {
			t.Fatal(err)
		}
		if actor != cActor || object != cObject || local != cLocal || to != created.to || toN != 1 || create != created.uri ||
			peer != r.peer.id.String() || target != r.object || kind != "asset" || record != r.id.String() || post || !published.After(last) {
			t.Fatalf("an Update: actor %s object %s local %s to %s(%d) create %s peer %s target %s kind %s record %s post %v published %v (after %v)",
				actor, object, local, to, toN, create, peer, target, kind, record, post, published, last)
		}
		last = published
		texts = append(texts, content)
	}
	rows.Close()
	if strings.Join(texts, "|") != "The second text.|The third text." {
		t.Fatalf("u1's Updates carry %v", texts)
	}
	var createdAfter string
	if err := f.pool.QueryRow(ctx, `SELECT payload::text || to_uris::text || object_uri || published_at::text FROM activities WHERE id = $1`, id).Scan(&createdAfter); err != nil || createdAfter != createdBefore {
		t.Fatalf("the Create changed: %v", err)
	}
	if a, body := f.ownText(u2, theirs); a.status != http.StatusOK || body != "Bea's text." || f.updates(f.u2) != 0 {
		t.Fatalf("u2's comment: %+v %q", a, body)
	}

	owner := f.peerA.url + "/users/alice"
	postDecoy := f.decoy(f.u1, "local", []string{owner}, map[string]any{"object_type": "Note", "content": "On a post.",
		"target_post_id": uuid.NewString(), "target_uri": f.peerA.url + "/posts/1", "target_peer_id": f.peerA.id.String()})
	incomplete := f.decoy(f.u1, "local", []string{owner}, map[string]any{"object_type": "Note", "content": "x", "target_uri": r.object,
		"target_object_kind": "asset", "target_received_asset_id": r.id.String()})
	f.refusedRead("u2 on u1's record", u2, id, f.u2)
	f.refusedRead("an unknown id", u1, uuid.New(), f.u1)
	f.refusedRead("a received-post comment", u1, postDecoy, f.u1)
	f.refusedRead("an incomplete record", u1, incomplete, f.u1)
	if a, _ := f.ownText(f.signedIn(f.u1, "posts.like"), id); a.status != http.StatusForbidden || a.cache != "no-store" {
		t.Fatalf("no posts.comment read: %+v", a)
	}
	f.mustEdit("no posts.comment edit", f.signedIn(f.u1, "posts.like"), id, "x", http.StatusForbidden)
	if a, _ := f.ownText(context.Background(), id); a.status != http.StatusUnauthorized || a.cache != "no-store" {
		t.Fatalf("anonymous read: %+v", a)
	}
	f.mustEdit("anonymous edit", context.Background(), id, "x", http.StatusUnauthorized)
	if a, body := f.ownText(f.signedIn(f.u1, "system.admin"), id); a.status != http.StatusOK || body != "The third text." {
		t.Fatalf("system.admin passes the capability check: %+v", a)
	}
	n := f.updates(f.u1)
	for _, c := range []struct{ what, body string }{{"an empty body", ""}, {"a blank body", "  "}, {"10,001 runes", strings.Repeat("é", 10001)}} {
		f.mustEdit(c.what, u1, id, c.body, http.StatusBadRequest)
	}
	if a, err := f.editOwn(f.lh, u1, id, nil); err != nil || a.status != http.StatusBadRequest {
		t.Fatalf("a missing body: %+v %v", a, err)
	}
	if f.updates(f.u1) != n {
		t.Fatal("a refused edit recorded an Update")
	}
}

// An edit needs current access to the comment's own record at comment scope:
// a share downgraded to view, an ended share, a withdrawn record and a
// version replaced by a newer one (no replacement version is inferred) are
// each the uniform 404 for read and edit, recording nothing, while the list
// and the retraction still work. A retracted comment can no longer be read
// or edited, and an edit waiting for the Create's lock while a retraction
// commits is refused.
func TestOwnReceivedAssetComment_EditNeedsCurrentAccessAndOrdersWithRetraction(t *testing.T) {
	f := newLikeFx(t)
	f.cleanActivities(f.u1)
	ctx := context.Background()
	u1 := f.signedIn(f.u1, "posts.comment")
	commentOn := func(r record) uuid.UUID {
		t.Helper()
		is(t, "u1 comments", f.comment(u1, r.id, "Text.", nil), http.StatusCreated)
		return f.createID(f.commentOf(f.u1).uri)
	}

	downgraded := f.complete(f.peerA, "public")
	share := f.scoped(downgraded, federation.ShareScopeComment, "")
	dID := commentOn(downgraded)
	f.revoke(downgraded, share)
	f.scoped(downgraded, federation.ShareScopeView, "")
	f.refusedRead("a share downgraded to view", u1, dID, f.u1)

	ended := f.complete(f.peerA, "public")
	share = f.scoped(ended, federation.ShareScopeComment, "")
	eID := commentOn(ended)
	f.revoke(ended, share)
	f.refusedRead("an ended share", u1, eID, f.u1)

	withdrawn := f.complete(f.peerA, "public")
	f.scoped(withdrawn, federation.ShareScopeComment, "")
	wID := commentOn(withdrawn)
	f.withdraw(withdrawn, nil)
	f.refusedRead("a withdrawn record", u1, wID, f.u1)

	v1 := f.complete(f.peerA, "public")
	f.scoped(v1, federation.ShareScopeComment, "")
	vID := commentOn(v1)
	v2 := f.supersede(v1, "public")
	if st, _ := f.state(u1, v2.id); st.status != http.StatusOK {
		t.Fatalf("version 2 is not viewable: %+v", st)
	}
	f.refusedRead("a version replaced by a newer one", u1, vID, f.u1)

	// The list and the retraction still work for every one of them.
	if a, ids, _ := f.ownList(u1, nil, nil); a.status != http.StatusOK || len(ids) != 4 {
		t.Fatalf("the list after access loss: %+v %v", a, ids)
	}
	for _, id := range []uuid.UUID{dID, eID, wID, vID} {
		if a, err := f.retract(f.lh, u1, id); err != nil || a.status != http.StatusNoContent {
			t.Fatalf("a retraction after access loss: %+v %v", a, err)
		}
	}
	if f.deletes(f.u1) != 4 {
		t.Fatalf("%d retractions recorded, want 4", f.deletes(f.u1))
	}

	// Order with the retraction: an edit, then the retraction, then neither
	// read nor edit.
	live := f.complete(f.peerA, "public")
	f.scoped(live, federation.ShareScopeComment, "")
	lID := commentOn(live)
	f.mustEdit("an edit before the retraction", u1, lID, "Edited.", http.StatusNoContent)
	if a, err := f.retract(f.lh, u1, lID); err != nil || a.status != http.StatusNoContent {
		t.Fatalf("the retraction: %+v %v", a, err)
	}
	f.refusedRead("a retracted comment", u1, lID, f.u1)

	// An edit waiting on the Create's lock while a retraction of it commits.
	raced := f.complete(f.peerA, "public")
	f.scoped(raced, federation.ShareScopeComment, "")
	rID := commentOn(raced)
	var createURI, name string
	if err := f.pool.QueryRow(ctx, `SELECT a.activity_uri, u.username FROM activities a JOIN "user" u ON u.ref = a.actor_user_ref WHERE a.id = $1`, rID).Scan(&createURI, &name); err != nil {
		t.Fatal(err)
	}
	holder, err := f.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer holder.Rollback(ctx)
	if _, err := holder.Exec(ctx, `SELECT 1 FROM activities WHERE id = $1 FOR NO KEY UPDATE`, rID); err != nil {
		t.Fatal(err)
	}
	updates := f.updates(f.u1)
	done := make(chan answer, 1)
	go func() {
		body := "Too late."
		a, err := f.editOwn(f.lh, u1, rID, &body)
		if err != nil {
			a = answer{status: -1, body: err.Error()}
		}
		done <- a
	}()
	deadline := time.Now().Add(10 * time.Second)
	for {
		var waiting int
		if err := f.pool.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity
			 WHERE datname = current_database() AND wait_event_type = 'Lock'
			   AND query LIKE 'SELECT a.activity_uri, a.actor_uri, a.object_uri, a.object_local_id, a.to_uris,%'`).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the edit never waited on the Create's lock")
		}
		time.Sleep(10 * time.Millisecond)
	}
	// The retraction, as RetractOwnReceivedAssetComment records it.
	if _, err := holder.Exec(ctx, `INSERT INTO activities (activity_uri, activity_type, actor_uri, actor_user_ref, object_kind, payload)
		 VALUES ($1, 'Delete', $2, $3, 'comment', jsonb_build_object('object_type', 'Note', 'create_activity_uri', $4::text))`,
		localBase+"/activities/"+uuid.NewString(), localBase+"/users/"+name, f.u1, createURI); err != nil {
		t.Fatal(err)
	}
	if err := holder.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if a := <-done; a.status != http.StatusNotFound {
		t.Fatalf("the edit after a concurrent retraction: %+v", a)
	}
	if f.updates(f.u1) != updates {
		t.Fatal("the refused edit recorded an Update")
	}
	if err := pgx.BeginFunc(ctx, f.pool, func(tx pgx.Tx) error {
		_, ok, err := receivedassets.ReadOwnAssetComment(ctx, tx, f.u1, rID)
		if err == nil && ok {
			err = errors.New("the retracted comment is still readable")
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

// A retained own Create whose stored metadata has the complete shape but is
// malformed (a recipient that is not a canonical actor, an invalid record
// id, an invalid peer id) is the same opaque 404 "comment not found",
// no-store, for the read and the edit, with nothing recorded; so is the
// read of an otherwise valid Create whose recorded text is unavailable, and
// an edit whose minted actor and comment URI differ from the Create's (a
// handler minting under another base URL), which records no Update.
func TestOwnReceivedAssetComment_MalformedRetainedRecordIsTheUniform404(t *testing.T) {
	f := newLikeFx(t)
	f.cleanActivities(f.u1)
	r := f.complete(f.peerA, "public")
	f.scoped(r, federation.ShareScopeComment, "")
	u1 := f.signedIn(f.u1, "posts.comment")
	owner := f.peerA.url + "/users/alice"
	complete := func(to, record, peer string, content bool) map[string]any {
		p := map[string]any{"object_type": "Note", "target_uri": r.object, "target_object_kind": "asset",
			"target_received_asset_id": record, "target_peer_id": peer}
		if content {
			p["content"] = "Stored text."
		}
		return p
	}
	for _, c := range []struct {
		what string
		to   string
		p    map[string]any
	}{
		{"a recipient that is not a canonical actor", f.peerA.url + "/actors/alice", complete(f.peerA.url+"/actors/alice", r.id.String(), f.peerA.id.String(), true)},
		{"an invalid record id", owner, complete(owner, "not-a-uuid", f.peerA.id.String(), true)},
		{"an invalid peer id", owner, complete(owner, r.id.String(), "not-a-uuid", true)},
	} {
		id := f.decoy(f.u1, "local", []string{c.to}, c.p)
		f.refusedRead(c.what, u1, id, f.u1)
	}
	// The recorded text unavailable: the read only (the edit does not read it).
	noText := f.decoy(f.u1, "local", []string{owner}, complete(owner, r.id.String(), f.peerA.id.String(), false))
	acts, _ := f.recorded(f.u1)
	if a, _ := f.ownText(u1, noText); a.status != http.StatusNotFound || a.cache != "no-store" || strings.TrimSpace(a.body) != `{"error":"comment not found"}` {
		t.Fatalf("a Create with no recorded text: %+v", a)
	}
	// A minted actor and comment URI that are not the Create's.
	is(t, "u1 comments", f.comment(u1, r.id, "A real comment.", nil), http.StatusCreated)
	id := f.createID(f.commentOf(f.u1).uri)
	acts, _ = f.recorded(f.u1)
	elsewhere := &receivedassets.Handler{Pool: f.pool, Storage: f.svc, SiteBaseURL: func(context.Context) string { return "https://elsewhere.example" },
		Activities: f.lh.Activities}
	body := "An edit minted elsewhere."
	a, err := f.editOwn(elsewhere, u1, id, &body)
	if err != nil {
		t.Fatalf("an edit minted under another base URL: %v", err)
	}
	is(t, "an edit minted under another base URL", a, http.StatusNotFound)
	if strings.TrimSpace(a.body) != `{"error":"comment not found"}` {
		t.Fatalf("an edit minted under another base URL: body %q", a.body)
	}
	if a2, _ := f.recorded(f.u1); a2 != acts || f.updates(f.u1) != 0 {
		t.Fatalf("the refused edits recorded something: activities %d -> %d, updates %d", acts, a2, f.updates(f.u1))
	}
	// The real comment still edits under this instance's base URL.
	f.mustEdit("the real comment's edit", u1, id, "Edited here.", http.StatusNoContent)
}
