// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// #1608: a signed-in user's own list of comments on received assets and the
// retraction of one, against a live database and the production activities
// writer. Skips without AA_DB_PASSWORD.

package receivedassets_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/activities"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/receivedassets"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/receivedposts"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/openapi"
)

// ownList is GET .../received-asset-contributions/comments as written, with
// its items' ids and the next cursor when the answer is 200.
func (f *likeFx) ownList(ctx context.Context, limit *int, cursor *string) (answer, []string, string) {
	f.t.Helper()
	resp, err := f.lh.ListOwnReceivedAssetComments(ctx, openapi.ListOwnReceivedAssetCommentsRequestObject{
		Params: openapi.ListOwnReceivedAssetCommentsParams{Limit: limit, Cursor: cursor}})
	if err != nil {
		f.t.Fatal(err)
	}
	a := writtenAt(f.t, receivedassets.ContributionsPathPrefix+"/comments", resp.VisitListOwnReceivedAssetCommentsResponse)
	if a.status != http.StatusOK {
		return a, nil, ""
	}
	var page struct {
		Items []map[string]any `json:"items"`
		Next  string           `json:"next_cursor"`
	}
	if err := json.Unmarshal([]byte(a.body), &page); err != nil {
		f.t.Fatalf("list body %q: %v", a.body, err)
	}
	var ids []string
	for _, it := range page.Items {
		keys := make([]string, 0, len(it))
		for k := range it {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		if strings.Join(keys, ",") != "id,recorded_at" {
			f.t.Fatalf("a list item carries %v, want only id and recorded_at", keys)
		}
		ids = append(ids, it["id"].(string))
	}
	return a, ids, page.Next
}

// retract is DELETE .../received-asset-contributions/comments/{id} as written.
func (f *likeFx) retract(h *receivedassets.Handler, ctx context.Context, id uuid.UUID) (answer, error) {
	f.t.Helper()
	resp, err := h.RetractOwnReceivedAssetComment(ctx, openapi.RetractOwnReceivedAssetCommentRequestObject{Id: id})
	if err != nil {
		return answer{}, err
	}
	return writtenAt(f.t, receivedassets.ContributionsPathPrefix+"/comments/"+id.String(), resp.VisitRetractOwnReceivedAssetCommentResponse), nil
}

// writtenAt is written for a request to path (served under NoStore).
func writtenAt(t *testing.T, path string, visit func(http.ResponseWriter) error) answer {
	t.Helper()
	rec := httptest.NewRecorder()
	var verr error
	receivedassets.NoStore(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { verr = visit(w) })).
		ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
	if verr != nil {
		t.Fatal(verr)
	}
	return answer{rec.Code, rec.Header().Get("Cache-Control"), rec.Body.String()}
}

// createID is the activities id of the comment Create recorded as uri.
func (f *likeFx) createID(uri string) uuid.UUID {
	f.t.Helper()
	var id uuid.UUID
	if err := f.pool.QueryRow(context.Background(), `SELECT id FROM activities WHERE activity_uri = $1`, uri).Scan(&id); err != nil {
		f.t.Fatal(err)
	}
	return id
}

// deletes counts the local comment Deletes user recorded.
func (f *likeFx) deletes(user int64) int {
	f.t.Helper()
	var n int
	if err := f.pool.QueryRow(context.Background(), `SELECT count(*) FROM activities WHERE actor_user_ref = $1 AND activity_type = 'Delete'`, user).Scan(&n); err != nil {
		f.t.Fatal(err)
	}
	return n
}

// decoy records, for user, a comment Create that is not a comment on a
// received asset as CreateReceivedAssetComment records one: payload is its
// payload, to its recipients and source its source. It returns its id.
func (f *likeFx) decoy(user int64, source string, to []string, payload map[string]any) uuid.UUID {
	f.t.Helper()
	t, _ := json.Marshal(to)
	return f.decoyRaw(user, source, string(t), payload)
}

// decoyRaw is decoy with its stored to_uris given as raw JSON (any shape:
// the column has no constraint on it).
func (f *likeFx) decoyRaw(user int64, source, to string, payload map[string]any) uuid.UUID {
	f.t.Helper()
	var name string
	if err := f.pool.QueryRow(context.Background(), `SELECT username FROM "user" WHERE ref = $1`, user).Scan(&name); err != nil {
		f.t.Fatal(err)
	}
	local := uuid.NewString()
	p, _ := json.Marshal(payload)
	var id uuid.UUID
	if err := f.pool.QueryRow(context.Background(), `INSERT INTO activities
		 (activity_uri, activity_type, actor_uri, actor_user_ref, object_uri, object_kind, object_local_id, to_uris, payload, source)
		 VALUES ($1, 'Create', $2, $3, $4, 'comment', $5, $6, $7, $8) RETURNING id`,
		localBase+"/activities/"+uuid.NewString(), localBase+"/users/"+name, user, localBase+"/comments/"+local, local, to, p, source).Scan(&id); err != nil {
		f.t.Fatal(err)
	}
	return id
}

// Each author lists only their own comments on received assets that are
// not retracted, newest first, each item only an id and a time: never
// another user's, a comment on a received post or a local post, an external
// activity or a record with incomplete metadata; and the post-only own list
// does not show the asset comments. Paging follows the cursor; a bad limit
// or cursor is 400 and anonymous 401, every answer no-store.
func TestListOwnReceivedAssetComments_AuthorOnlyAndPaging(t *testing.T) {
	f := newLikeFx(t)
	f.cleanActivities(f.u1, f.u2)
	r := f.complete(f.peerA, "public")
	f.scoped(r, federation.ShareScopeComment, "")
	u1, u2 := f.signedIn(f.u1, "posts.comment"), f.signedIn(f.u2, "posts.comment")
	var mine []string
	for i := 0; i < 3; i++ {
		is(t, "u1 comments", f.comment(u1, r.id, "Note "+string(rune('a'+i))+".", nil), http.StatusCreated)
		mine = append([]string{f.createID(f.commentOf(f.u1).uri).String()}, mine...)
		time.Sleep(5 * time.Millisecond)
	}
	is(t, "u2 comments", f.comment(u2, r.id, "Theirs.", nil), http.StatusCreated)
	theirs := f.createID(f.commentOf(f.u2).uri).String()

	owner := f.peerA.url + "/users/alice"
	// A comment on a received post, as CreateReceivedPostComment records it.
	postDecoy := f.decoy(f.u1, "local", []string{owner}, map[string]any{"object_type": "Note", "content": "On a post.",
		"target_post_id": uuid.NewString(), "target_uri": f.peerA.url + "/posts/1", "target_peer_id": f.peerA.id.String()})
	// A comment on a local post.
	f.decoy(f.u1, "local", []string{localBase + "/users/someone"}, map[string]any{"object_type": "Note", "content": "Local.",
		"target_post_id": uuid.NewString(), "target_post_title": "t"})
	// An asset comment with incomplete metadata (no peer), and one with two recipients.
	f.decoy(f.u1, "local", []string{owner}, map[string]any{"object_type": "Note", "content": "x", "target_uri": r.object,
		"target_object_kind": "asset", "target_received_asset_id": r.id.String()})
	f.decoy(f.u1, "local", []string{owner, owner}, map[string]any{"object_type": "Note", "content": "x", "target_uri": r.object,
		"target_object_kind": "asset", "target_received_asset_id": r.id.String(), "target_peer_id": f.peerA.id.String()})
	// An external activity naming u1.
	f.decoy(f.u1, f.peerA.url, []string{owner}, map[string]any{"object_type": "Note", "content": "x", "target_uri": r.object,
		"target_object_kind": "asset", "target_received_asset_id": r.id.String(), "target_peer_id": f.peerA.id.String()})

	a, ids, next := f.ownList(u1, nil, nil)
	is(t, "u1's list", a, http.StatusOK)
	if strings.Join(ids, ",") != strings.Join(mine, ",") || next != "" {
		t.Fatalf("u1's list %v next %q, want exactly %v newest first", ids, next, mine)
	}
	a, ids, _ = f.ownList(u2, nil, nil)
	if a.status != http.StatusOK || len(ids) != 1 || ids[0] != theirs {
		t.Fatalf("u2's list %v (%d), want only %s", ids, a.status, theirs)
	}
	// Paging: two, then the rest.
	two := 2
	a, ids, next = f.ownList(u1, &two, nil)
	if a.status != http.StatusOK || strings.Join(ids, ",") != strings.Join(mine[:2], ",") || next == "" {
		t.Fatalf("u1's first page %v next %q", ids, next)
	}
	a, ids, next2 := f.ownList(u1, &two, &next)
	if a.status != http.StatusOK || strings.Join(ids, ",") != mine[2] || next2 != "" {
		t.Fatalf("u1's second page %v next %q", ids, next2)
	}
	// The post-only own list shows the post comment and none of the asset comments.
	if err := pgx.BeginFunc(context.Background(), f.pool, func(tx pgx.Tx) error {
		own, err := receivedposts.Service{}.OwnComments(context.Background(), tx, f.u1, nil, 10)
		if err == nil && (len(own) != 1 || own[0].ID != postDecoy) {
			err = errors.New("the post-only own list is not exactly the received-post comment")
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	zero, big, bad := 0, 201, "not-a-cursor"
	for _, c := range []struct {
		what   string
		limit  *int
		cursor *string
	}{{"limit 0", &zero, nil}, {"limit 201", &big, nil}, {"a malformed cursor", nil, &bad}} {
		if a, _, _ := f.ownList(u1, c.limit, c.cursor); a.status != http.StatusBadRequest || a.cache != "no-store" {
			t.Fatalf("%s: %+v, want 400 no-store", c.what, a)
		}
	}
	if a, _, _ := f.ownList(context.Background(), nil, nil); a.status != http.StatusUnauthorized || a.cache != "no-store" {
		t.Fatalf("anonymous list: %+v", a)
	}
}

// The author retracts their own comment after the share has ended and the
// record was withdrawn, signed in without posts.comment: one Delete with the
// Create's own actor and comment identity, naming exactly that Create, to
// its recorded recipient, with the received record and no post id; the
// comment leaves the list. Every other request is the uniform 204 (or 401)
// with nothing recorded: a repeat, another user's record, an unknown id, a
// received-post comment, a local post comment, an incomplete or external
// record. A handler with no recorder answers a no-op and fails only on a
// comment to retract.
func TestRetractOwnReceivedAssetComment_OnceAfterShareLossAndUniformNoOps(t *testing.T) {
	f := newLikeFx(t)
	f.cleanActivities(f.u1, f.u2)
	r := f.complete(f.peerA, "public")
	share := f.scoped(r, federation.ShareScopeComment, "")
	u1 := f.signedIn(f.u1, "posts.comment")
	is(t, "u1 comments", f.comment(u1, r.id, "To be retracted.", nil), http.StatusCreated)
	created := f.commentOf(f.u1)
	id := f.createID(created.uri)
	owner := f.peerA.url + "/users/alice"
	postDecoy := f.decoy(f.u1, "local", []string{owner}, map[string]any{"object_type": "Note", "content": "On a post.",
		"target_post_id": uuid.NewString(), "target_uri": f.peerA.url + "/posts/1", "target_peer_id": f.peerA.id.String()})
	localDecoy := f.decoy(f.u1, "local", []string{localBase + "/users/someone"}, map[string]any{"object_type": "Note", "content": "Local.",
		"target_post_id": uuid.NewString()})
	incomplete := f.decoy(f.u1, "local", []string{owner}, map[string]any{"object_type": "Note", "content": "x", "target_uri": r.object,
		"target_object_kind": "asset", "target_received_asset_id": r.id.String()})
	external := f.decoy(f.u1, f.peerA.url, []string{owner}, map[string]any{"object_type": "Note", "content": "x", "target_uri": r.object,
		"target_object_kind": "asset", "target_received_asset_id": r.id.String(), "target_peer_id": f.peerA.id.String()})
	f.revoke(r, share)
	f.withdraw(r, nil)

	// Without a recorder: a no-op is 204; u1's comment is a wiring fault.
	bare := &receivedassets.Handler{Pool: f.pool, Storage: f.svc}
	for _, c := range []struct {
		what string
		ctx  context.Context
		id   uuid.UUID
	}{{"u2 on u1's record", f.signedIn(f.u2), id}, {"an unknown id", u1, uuid.New()}, {"a received-post comment", u1, postDecoy}} {
		a, err := f.retract(bare, c.ctx, c.id)
		if err != nil {
			t.Fatalf("%s with no recorder: %v", c.what, err)
		}
		is(t, c.what+" with no recorder", a, http.StatusNoContent)
	}
	if _, err := f.retract(bare, u1, id); err == nil {
		t.Fatal("u1's retraction with no recorder succeeded")
	}

	acts, _ := f.recorded(f.u1, f.u2)
	for _, c := range []struct {
		what string
		ctx  context.Context
		id   uuid.UUID
	}{
		{"u2 on u1's record", f.signedIn(f.u2), id}, {"an unknown id", u1, uuid.New()},
		{"a received-post comment", u1, postDecoy}, {"a local post comment", u1, localDecoy},
		{"an incomplete record", u1, incomplete}, {"an external record", u1, external},
	} {
		a, err := f.retract(f.lh, c.ctx, c.id)
		if err != nil {
			t.Fatalf("%s: %v", c.what, err)
		}
		is(t, c.what, a, http.StatusNoContent)
		if a.body != "" {
			t.Fatalf("%s: body %q", c.what, a.body)
		}
	}
	if a, err := f.retract(f.lh, context.Background(), id); err != nil || a.status != http.StatusUnauthorized || a.cache != "no-store" {
		t.Fatalf("anonymous: %+v %v", a, err)
	}
	if a, _ := f.recorded(f.u1, f.u2); a != acts {
		t.Fatalf("no-op retractions recorded %d activities", a-acts)
	}

	// u1, without posts.comment, after the share ended and the record was withdrawn.
	a, err := f.retract(f.lh, f.signedIn(f.u1), id)
	if err != nil {
		t.Fatal(err)
	}
	is(t, "u1 retracts", a, http.StatusNoContent)
	var n int
	var actor, object, local, create, record, to string
	var post bool
	if err := f.pool.QueryRow(context.Background(), `SELECT count(*), max(actor_uri), max(object_uri), max(object_local_id), max(payload->>'create_activity_uri'),
		       max(payload->>'target_received_asset_id'), max(to_uris->>0), bool_or(payload ? 'target_post_id')
		  FROM activities WHERE actor_user_ref = $1 AND activity_type = 'Delete' AND object_kind = 'comment'`, f.u1).
		Scan(&n, &actor, &object, &local, &create, &record, &to, &post); err != nil {
		t.Fatal(err)
	}
	var cActor, cObject, cLocal string
	if err := f.pool.QueryRow(context.Background(), `SELECT actor_uri, object_uri, object_local_id FROM activities WHERE id = $1`, id).Scan(&cActor, &cObject, &cLocal); err != nil {
		t.Fatal(err)
	}
	if n != 1 || actor != cActor || object != cObject || local != cLocal || create != created.uri || record != r.id.String() || to != owner || post {
		t.Fatalf("the Delete: %d, actor %s object %s local %s create %s record %s to %s post key %v", n, actor, object, local, create, record, to, post)
	}
	if a, ids, _ := f.ownList(u1, nil, nil); a.status != http.StatusOK || len(ids) != 0 {
		t.Fatalf("u1's list after the retraction: %v", ids)
	}
	if a, err := f.retract(f.lh, u1, id); err != nil || a.status != http.StatusNoContent {
		t.Fatalf("the repeat: %+v %v", a, err)
	}
	if f.deletes(f.u1) != 1 {
		t.Fatalf("the repeat recorded another Delete")
	}
}

// Concurrent retractions of one comment record one Delete: two requests are
// observed waiting on the Create's row lock, held by another transaction;
// once it ends, the first records the Delete and the second, reading the
// retraction after the lock, records nothing. A Delete minted under another
// base URL (so another actor and comment URI) and an unset base URL roll back
// with nothing recorded, as does a selected record whose recipient is not a
// canonical actor of its target's origin.
func TestRetractOwnReceivedAssetComment_ConcurrentAndInconsistent(t *testing.T) {
	f := newLikeFx(t)
	f.cleanActivities(f.u1)
	ctx := context.Background()
	r := f.complete(f.peerA, "public")
	f.scoped(r, federation.ShareScopeComment, "")
	u1 := f.signedIn(f.u1, "posts.comment")
	is(t, "u1 comments", f.comment(u1, r.id, "Retracted twice at once.", nil), http.StatusCreated)
	id := f.createID(f.commentOf(f.u1).uri)

	writer := activities.NewWriter(f.pool, slog.New(slog.NewTextHandler(io.Discard, nil)), nil)
	for _, c := range []struct {
		what string
		base func(context.Context) string
	}{{"another base URL", func(context.Context) string { return "https://elsewhere.example" }}, {"no base URL", func(context.Context) string { return "" }}} {
		h := &receivedassets.Handler{Pool: f.pool, Storage: f.svc, SiteBaseURL: c.base, Activities: writer}
		if _, err := f.retract(h, u1, id); err == nil {
			t.Fatalf("%s: the retraction succeeded", c.what)
		}
		if f.deletes(f.u1) != 0 {
			t.Fatalf("%s recorded a Delete", c.what)
		}
	}
	bad := f.decoy(f.u1, "local", []string{f.peerA.url + "/actors/alice"}, map[string]any{"object_type": "Note", "content": "x", "target_uri": r.object,
		"target_object_kind": "asset", "target_received_asset_id": r.id.String(), "target_peer_id": f.peerA.id.String()})
	if _, err := f.retract(f.lh, u1, bad); err == nil {
		t.Fatal("a record with a non-canonical recipient was retracted")
	}
	if f.deletes(f.u1) != 0 {
		t.Fatal("the inconsistent record recorded a Delete")
	}

	holder, err := f.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer holder.Rollback(ctx)
	if _, err := holder.Exec(ctx, `SELECT 1 FROM activities WHERE id = $1 FOR NO KEY UPDATE`, id); err != nil {
		t.Fatal(err)
	}
	type result struct {
		a   answer
		err error
	}
	done := make(chan result, 2)
	for i := 0; i < 2; i++ {
		go func() {
			a, err := f.retract(f.lh, u1, id)
			done <- result{a, err}
		}()
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		var waiting int
		// pg_stat_activity keeps only the start of a statement (1024 bytes by
		// default), so the lock statement is matched by its own opening,
		// which no other statement shares, not by its FOR NO KEY UPDATE.
		if err := f.pool.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity
			 WHERE datname = current_database() AND wait_event_type = 'Lock'
			   AND query LIKE 'SELECT a.activity_uri, a.actor_uri, a.object_uri, a.object_local_id, a.to_uris,%'`).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting == 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d retractions waiting on the Create's lock, want 2", waiting)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := holder.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		res := <-done
		if res.err != nil || res.a.status != http.StatusNoContent {
			t.Fatalf("a concurrent retraction: %+v %v", res.a, res.err)
		}
	}
	if n := f.deletes(f.u1); n != 1 {
		t.Fatalf("concurrent retractions recorded %d Deletes, want 1", n)
	}
}

// NoStore covers the received-asset routes and the caller's own
// contributions under their separate prefix, and nothing that merely starts
// with either name.
func TestNoStore_ContributionsPrefix(t *testing.T) {
	for path, want := range map[string]string{
		receivedassets.PathPrefix + "/" + uuid.NewString():                       "no-store",
		receivedassets.ContributionsPathPrefix:                                   "no-store",
		receivedassets.ContributionsPathPrefix + "/comments":                     "no-store",
		receivedassets.ContributionsPathPrefix + "/comments/" + uuid.NewString(): "no-store",
		receivedassets.ContributionsPathPrefix + "-other/comments":               "",
		"/api/v1/federation/received-post-contributions/comments":                "",
	} {
		a := writtenAt(t, path, func(w http.ResponseWriter) error { w.WriteHeader(http.StatusTeapot); return nil })
		if a.cache != want {
			t.Fatalf("%s: Cache-Control %q, want %q", path, a.cache, want)
		}
	}
}

// The stored recipients (to_uris, no shape constraint) of an otherwise
// complete authored asset comment must be an array of exactly one non-empty
// JSON string. Records whose to_uris is an object, a string, a number or a
// JSON null, or a one-member array of an empty string, a null or a number,
// sit beside an eligible authored comment: the list answers 200 with only
// the eligible comment (no database error), each of them is the uniform 204
// with no Delete, and the eligible comment is then retracted once.
func TestOwnReceivedAssetComments_IncompleteStoredRecipients(t *testing.T) {
	f := newLikeFx(t)
	f.cleanActivities(f.u1)
	r := f.complete(f.peerA, "public")
	f.scoped(r, federation.ShareScopeComment, "")
	u1 := f.signedIn(f.u1, "posts.comment")
	is(t, "u1 comments", f.comment(u1, r.id, "The eligible one.", nil), http.StatusCreated)
	valid := f.createID(f.commentOf(f.u1).uri)
	complete := map[string]any{"object_type": "Note", "content": "x", "target_uri": r.object,
		"target_object_kind": "asset", "target_received_asset_id": r.id.String(), "target_peer_id": f.peerA.id.String()}
	var incomplete []uuid.UUID
	for _, to := range []string{`{"to": "` + f.peerA.url + `/users/alice"}`, `"` + f.peerA.url + `/users/alice"`, `7`, `null`, `[""]`, `[null]`, `[7]`} {
		incomplete = append(incomplete, f.decoyRaw(f.u1, "local", to, complete))
	}
	a, ids, next := f.ownList(u1, nil, nil)
	if a.status != http.StatusOK || a.cache != "no-store" || len(ids) != 1 || ids[0] != valid.String() || next != "" {
		t.Fatalf("the list beside incomplete recipients: %+v ids %v next %q, want only %s", a, ids, next, valid)
	}
	for i, id := range incomplete {
		a, err := f.retract(f.lh, u1, id)
		if err != nil {
			t.Fatalf("incomplete recipients %d: %v", i, err)
		}
		is(t, "a withdrawal of a record with incomplete recipients", a, http.StatusNoContent)
	}
	if n := f.deletes(f.u1); n != 0 {
		t.Fatalf("records with incomplete recipients produced %d Deletes", n)
	}
	if a, err := f.retract(f.lh, u1, valid); err != nil || a.status != http.StatusNoContent {
		t.Fatalf("the eligible comment's withdrawal: %+v %v", a, err)
	}
	if n := f.deletes(f.u1); n != 1 {
		t.Fatalf("the eligible comment's withdrawal recorded %d Deletes, want 1", n)
	}
	if a, ids, _ := f.ownList(u1, nil, nil); a.status != http.StatusOK || len(ids) != 0 {
		t.Fatalf("the list after the withdrawal: %+v %v", a, ids)
	}
}
