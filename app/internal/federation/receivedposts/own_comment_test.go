// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

package receivedposts_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/activities"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/activities/emit"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/auth"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/receivedposts"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/openapi"
)

// ownCommentFx is a received-post handler on the conversation fixture,
// wired as the API wires it (the activities writer, a BaseURL source),
// with the fixture's users signed in.
type ownCommentFx struct {
	*convFx
	h    *receivedposts.Handler
	base string
}

const receiverBase = "https://receiver.example"

func newOwnCommentFx(t *testing.T) *ownCommentFx {
	f := &ownCommentFx{convFx: newConvFx(t, "NULL"), base: receiverBase}
	f.h = &receivedposts.Handler{Service: f.svc,
		Activities: activities.NewWriter(f.pool, slog.New(slog.NewTextHandler(io.Discard, nil)), nil),
		BaseURL:    func(context.Context) string { return f.base }}
	return f
}

// as is user signed in, with caps.
func (f *ownCommentFx) as(user int64, caps ...string) context.Context {
	f.t.Helper()
	var name string
	if err := f.pool.QueryRow(context.Background(), `SELECT username FROM "user" WHERE ref = $1`, user).Scan(&name); err != nil {
		f.t.Fatal(err)
	}
	return auth.WithIdentity(context.Background(), &auth.Identity{UserRef: user, Username: name, AuthMethod: "session", Capabilities: caps})
}

// comment posts a comment on received post id through the handler and
// returns its Create's activity URI and record id.
func (f *ownCommentFx) comment(user int64, id uuid.UUID, body string) (string, uuid.UUID) {
	f.t.Helper()
	resp, err := f.h.CreateReceivedPostComment(f.as(user, "posts.comment"), openapi.CreateReceivedPostCommentRequestObject{
		Id: id, Body: &openapi.ReceivedPostCommentCreate{Body: body}})
	if err != nil {
		f.t.Fatal(err)
	}
	a := written(f.t, resp.VisitCreateReceivedPostCommentResponse)
	if a.status != http.StatusCreated {
		f.t.Fatalf("comment: %+v", a)
	}
	var uri string
	var rec uuid.UUID
	if err := f.pool.QueryRow(context.Background(), `SELECT activity_uri, id FROM activities
		 WHERE actor_user_ref = $1 AND activity_type = 'Create' AND object_kind = 'comment' ORDER BY published_at DESC, id DESC LIMIT 1`,
		user).Scan(&uri, &rec); err != nil {
		f.t.Fatal(err)
	}
	return uri, rec
}

// record records em's activity alone through the writer, as a handler
// does, and returns its record id.
func (f *ownCommentFx) record(em emit.Emission) uuid.UUID {
	f.t.Helper()
	if err := f.h.Activities.WithEmissionFn(context.Background(), func(pgx.Tx) (activities.EmissionInput, error) {
		return activities.EmissionInput{Activity: em.Activity}, nil
	}); err != nil {
		f.t.Fatal(err)
	}
	var rec uuid.UUID
	if err := f.pool.QueryRow(context.Background(), `SELECT id FROM activities WHERE activity_uri = $1`, em.Activity.ActivityURI).Scan(&rec); err != nil {
		f.t.Fatal(err)
	}
	return rec
}

func (f *ownCommentFx) actor(user int64, base string) emit.ActorContext {
	f.t.Helper()
	var name string
	if err := f.pool.QueryRow(context.Background(), `SELECT username FROM "user" WHERE ref = $1`, user).Scan(&name); err != nil {
		f.t.Fatal(err)
	}
	return emit.ActorContext{UserRef: user, Username: name, BaseURL: base}
}

// localComment records user's comment on a post of this instance, as the
// local comment handler's emitter builds it: no received binding.
func (f *ownCommentFx) localComment(user int64) uuid.UUID {
	f.t.Helper()
	return f.record(emit.CreateComment(f.actor(user, receiverBase), emit.CommentRef{
		ID: uuid.NewString(), PostID: uuid.NewString(), PostTitle: "Local", PostAuthorURI: receiverBase + "/users/someone", Body: "local"}))
}

func (f *ownCommentFx) ownComments(user int64, after *receivedposts.OwnCommentsAfter, limit int) []receivedposts.OwnComment {
	f.t.Helper()
	var out []receivedposts.OwnComment
	err := pgx.BeginTxFunc(context.Background(), f.pool, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}, func(tx pgx.Tx) error {
		var err error
		out, err = f.svc.OwnComments(context.Background(), tx, user, after, limit)
		return err
	})
	if err != nil {
		f.t.Fatal(err)
	}
	return out
}

func (f *ownCommentFx) retract(ctx context.Context, rec uuid.UUID) (answer, error) {
	f.t.Helper()
	resp, err := f.h.RetractOwnReceivedPostComment(ctx, openapi.RetractOwnReceivedPostCommentRequestObject{Id: rec})
	if err != nil {
		return answer{}, err
	}
	return written(f.t, resp.VisitRetractOwnReceivedPostCommentResponse), nil
}

// activityCount is every activity of the given users.
func (f *ownCommentFx) activityCount(users ...int64) int {
	f.t.Helper()
	var n int
	if err := f.pool.QueryRow(context.Background(), `SELECT count(*) FROM activities WHERE actor_user_ref = ANY($1)`, users).Scan(&n); err != nil {
		f.t.Fatal(err)
	}
	return n
}

// deletesOf is the number of comment Deletes recorded naming create.
func (f *ownCommentFx) deletesOf(create string) int {
	f.t.Helper()
	var n int
	if err := f.pool.QueryRow(context.Background(), `SELECT count(*) FROM activities
		 WHERE activity_type = 'Delete' AND object_kind = 'comment' AND payload->>'create_activity_uri' = $1`, create).Scan(&n); err != nil {
		f.t.Fatal(err)
	}
	return n
}

// rowText is an activity record as stored, for "unchanged" checks.
func (f *ownCommentFx) rowText(rec uuid.UUID) string {
	f.t.Helper()
	var s string
	if err := f.pool.QueryRow(context.Background(), `SELECT row_to_json(a)::text FROM activities a WHERE id = $1`, rec).Scan(&s); err != nil {
		f.t.Fatal(err)
	}
	return s
}

// The caller's own list of comments (ADR 0108's retraction surface) is the
// caller's comments on received posts that are not retracted, and nothing
// else: newest first by recorded time and then id (the order computed here,
// not by the database), the same when walked a page at a time, without a
// retracted comment, a comment on a local post or another user's comment,
// and still the same after the share ended, the peer is disabled and every
// snapshot of the post is gone.
func TestOwnComments_OwnReceivedCommentsNewestFirstPaged(t *testing.T) {
	f := newOwnCommentFx(t)
	caller, other, id := f.commenter(), f.commenter(), f.receivedID()
	if got := f.ownComments(caller, nil, 50); len(got) != 0 {
		t.Fatalf("before any comment: %v", got)
	}
	_, first := f.comment(caller, id, "First.")
	_, second := f.comment(caller, id, "Second.")
	_, third := f.comment(caller, id, "Third.")
	_, theirs := f.comment(other, id, "Theirs.")
	local := f.localComment(caller)
	if a, err := f.retract(f.as(caller), second); err != nil || a.status != http.StatusNoContent {
		t.Fatalf("retract the second: %+v (%v)", a, err)
	}
	want := []uuid.UUID{first, third}
	at := map[uuid.UUID]time.Time{}
	for _, rec := range []uuid.UUID{first, third} {
		var ts time.Time
		if err := f.pool.QueryRow(context.Background(), `SELECT published_at FROM activities WHERE id = $1`, rec).Scan(&ts); err != nil {
			t.Fatal(err)
		}
		at[rec] = ts
	}
	sort.Slice(want, func(i, j int) bool {
		a, b := at[want[i]], at[want[j]]
		if !a.Equal(b) {
			return a.After(b)
		}
		return bytes.Compare(want[i][:], want[j][:]) > 0
	})
	ids := func(cs []receivedposts.OwnComment) []uuid.UUID {
		out := []uuid.UUID{}
		for _, c := range cs {
			out = append(out, c.ID)
		}
		return out
	}
	same := func(what string, got []uuid.UUID) {
		t.Helper()
		if len(got) != len(want) {
			t.Fatalf("%s: %v, want %v", what, got, want)
		}
		for i := range want {
			if got[i] != want[i] {
				t.Fatalf("%s: %v, want %v", what, got, want)
			}
		}
	}
	all := f.ownComments(caller, nil, 200)
	same("the whole list", ids(all))
	for _, c := range all {
		if !c.RecordedAt.Equal(at[c.ID]) {
			t.Fatalf("recorded time %s, want the Create's %s", c.RecordedAt, at[c.ID])
		}
	}
	for _, x := range []uuid.UUID{second, theirs, local} {
		for _, c := range all {
			if c.ID == x {
				t.Fatalf("the list holds %s (a retracted comment, another user's or a local one)", x)
			}
		}
	}
	var walked []uuid.UUID
	var after *receivedposts.OwnCommentsAfter
	for pages := 0; ; pages++ {
		if pages > 3 {
			t.Fatal("no end to the pages")
		}
		page := f.ownComments(caller, after, 1)
		walked = append(walked, ids(page)...)
		if len(page) < 1 {
			break
		}
		after = &receivedposts.OwnCommentsAfter{RecordedAt: page[0].RecordedAt, ID: page[0].ID}
	}
	same("pages of 1", walked)
	if got := ids(f.ownComments(other, nil, 200)); len(got) != 1 || got[0] != theirs {
		t.Fatalf("the other account's list: %v, want only %s", got, theirs)
	}
	if got := f.ownComments(0, nil, 200); len(got) != 0 {
		t.Fatalf("no caller: %v", got)
	}
	f.endShareAndDropSnapshots()
	if _, readable := f.likeState(caller, id); readable {
		t.Fatal("fixture not established: the post is still readable")
	}
	same("after the share ended and the snapshots are gone", ids(f.ownComments(caller, nil, 200)))
}

// A retraction needs this instance's origin only to mint the Delete of a
// comment it found, and needs no capability, grant or snapshot. With a
// normally wired recorder but no base URL yet, a signed-in retraction with
// nothing to retract (an unknown id, another user's record, a comment on a
// local post) is the same empty 204 no-store and records nothing; the
// caller's own comment fails with nothing recorded. Once the origin is
// configured, after the share ended and every snapshot is gone, the
// caller (without posts.comment) retracts it with exactly one v1 Delete
// that names the original Create and carries its recorded actor, comment
// identity, received record and `to`, leaving the Create as it was; a
// repeat is the same 204 and records nothing.
func TestRetractOwnReceivedPostComment_NoOpsAndRetraction(t *testing.T) {
	f := newOwnCommentFx(t)
	caller, other, id := f.commenter(), f.commenter(), f.receivedID()
	create, mine := f.comment(caller, id, "Lovely harbour.")
	_, theirs := f.comment(other, id, "Mine.")
	local := f.localComment(caller)
	createBefore := f.rowText(mine)
	empty := answer{http.StatusNoContent, "no-store", ""}
	ctx := f.as(caller) // no capability at all
	f.base = ""
	before := f.activityCount(caller, other)

	if a, err := f.retract(context.Background(), mine); err != nil || a.status != http.StatusUnauthorized || a.cache != "no-store" {
		t.Fatalf("signed out: %+v (%v), want 401 no-store", a, err)
	}
	for _, tc := range []struct {
		what string
		rec  uuid.UUID
	}{{"an unknown record id", uuid.New()}, {"another user's record", theirs}, {"a comment on a local post", local}} {
		a, err := f.retract(ctx, tc.rec)
		if err != nil || a != empty {
			t.Fatalf("%s with no base URL: %+v (%v), want an empty 204 no-store", tc.what, a, err)
		}
		if n := f.activityCount(caller, other); n != before {
			t.Fatalf("%s recorded %d activities", tc.what, n-before)
		}
	}
	if _, err := f.retract(ctx, mine); err == nil || !strings.Contains(err.Error(), "no public base URL") {
		t.Fatalf("own comment with no base URL: %v, want the missing base URL error", err)
	}
	if n := f.activityCount(caller, other); n != before || f.deletesOf(create) != 0 {
		t.Fatalf("a refused retraction recorded something (%d activities, %d Deletes)", n-before, f.deletesOf(create))
	}

	f.endShareAndDropSnapshots()
	f.base = receiverBase
	a, err := f.retract(ctx, mine)
	if err != nil || a != empty {
		t.Fatalf("own comment: %+v (%v), want an empty 204 no-store", a, err)
	}
	if n := f.activityCount(caller, other); n != before+1 || f.deletesOf(create) != 1 {
		t.Fatalf("the retraction recorded %d activities and %d Deletes, want 1 and 1", n-before, f.deletesOf(create))
	}
	var cActor, cObject, cLocal, cPost, cTo string
	if err := f.pool.QueryRow(context.Background(), `SELECT actor_uri, object_uri, object_local_id, payload->>'target_post_id', to_uris::text
		 FROM activities WHERE id = $1`, mine).Scan(&cActor, &cObject, &cLocal, &cPost, &cTo); err != nil {
		t.Fatal(err)
	}
	var dActor, dObject, dLocal, dPost, dTo, dSource string
	var dRef int64
	if err := f.pool.QueryRow(context.Background(), `SELECT actor_uri, actor_user_ref, object_uri, object_local_id, payload->>'target_post_id', to_uris::text, source
		 FROM activities WHERE activity_type = 'Delete' AND payload->>'create_activity_uri' = $1`, create).
		Scan(&dActor, &dRef, &dObject, &dLocal, &dPost, &dTo, &dSource); err != nil {
		t.Fatal(err)
	}
	if dActor != cActor || dRef != caller || dObject != cObject || dLocal != cLocal || dPost != cPost || dPost != id.String() || dTo != cTo || dSource != "local" {
		t.Fatalf("the Delete: actor %s (%d) object %s/%s post %s to %s source %s; want the Create's %s %s/%s %s %s",
			dActor, dRef, dObject, dLocal, dPost, dTo, dSource, cActor, cObject, cLocal, cPost, cTo)
	}
	if got := f.rowText(mine); got != createBefore {
		t.Fatalf("the Create changed:\n%s\nwant\n%s", got, createBefore)
	}
	if a, err := f.retract(ctx, mine); err != nil || a != empty {
		t.Fatalf("a repeat: %+v (%v)", a, err)
	}
	if n := f.activityCount(caller, other); n != before+1 {
		t.Fatalf("a repeat recorded %d more activities", n-before-1)
	}
	if got := f.ownComments(caller, nil, 200); len(got) != 0 {
		t.Fatalf("the retracted comment is still listed: %v", got)
	}
	if got := f.ownComments(other, nil, 200); len(got) != 1 || got[0].ID != theirs {
		t.Fatalf("the other account's comment: %v, want it kept", got)
	}

	unwired := &receivedposts.Handler{Service: f.svc}
	if _, err := unwired.RetractOwnReceivedPostComment(ctx, openapi.RetractOwnReceivedPostCommentRequestObject{Id: uuid.New()}); err == nil {
		t.Fatal("a handler with no recorder answered")
	}
}

// A matching own comment Create whose recorded metadata cannot produce its
// withdrawal fails closed: a malformed received binding, or a Create
// recorded under another origin than the one configured now (a Delete
// minted now would carry another actor and comment URI). Nothing is marked
// or recorded, and no identity is invented for it.
func TestRetractOwnReceivedPostComment_FailsClosedOnUnmatchableRecords(t *testing.T) {
	f := newOwnCommentFx(t)
	caller, id := f.commenter(), f.receivedID()
	ctx := f.as(caller)
	bad := emit.CreateComment(f.actor(caller, receiverBase), emit.CommentRef{ID: uuid.NewString(), PostID: id.String(),
		PostTitle: "Harbour", PostAuthorURI: f.origin + "/users/alice", Body: "x", TargetURI: f.post})
	bad.Activity.Payload["target_peer_id"] = "not-a-peer-id"
	malformed := f.record(bad)
	moved := emit.CreateComment(f.actor(caller, "https://old-origin.example"), emit.CommentRef{ID: uuid.NewString(), PostID: id.String(),
		PostTitle: "Harbour", PostAuthorURI: f.origin + "/users/alice", Body: "y", TargetURI: f.post})
	moved.Activity.Payload["target_peer_id"] = f.peerID.String()
	elsewhere := f.record(moved)
	before := f.activityCount(caller)
	for _, tc := range []struct {
		what string
		rec  uuid.UUID
	}{{"a malformed received binding", malformed}, {"a Create recorded under another origin", elsewhere}} {
		if _, err := f.retract(ctx, tc.rec); err == nil || !strings.Contains(err.Error(), "cannot be withdrawn") {
			t.Fatalf("%s: %v, want the fail-closed error", tc.what, err)
		}
		if n := f.activityCount(caller); n != before {
			t.Fatalf("%s recorded %d activities", tc.what, n-before)
		}
	}
}

// Concurrent retractions of the same comment record one Delete. One
// holding the Create's lock makes another wait on it, and the waiting one
// then reads (after the lock, in a statement of its own) the Delete the
// first committed and records nothing; several racing through the handler
// still record exactly one.
func TestRetractOwnReceivedPostComment_ConcurrentRetractionsRecordOneDelete(t *testing.T) {
	f := newOwnCommentFx(t)
	caller, id := f.commenter(), f.receivedID()
	ctx := f.as(caller)
	create, mine := f.comment(caller, id, "Held.")
	bg := context.Background()
	first, err := f.pool.Begin(bg)
	if err != nil {
		t.Fatal(err)
	}
	defer first.Rollback(bg)
	c, ok, err := f.svc.LockOwnComment(bg, first, caller, mine)
	if err != nil || !ok || c.ActivityURI != create {
		t.Fatalf("the first lock: %+v %v (%v)", c, ok, err)
	}
	got := make(chan answer, 1)
	done := make(chan error, 1)
	go func() {
		a, err := f.retract(ctx, mine)
		got <- a
		done <- err
	}()
	f.waitBlocked("the second retraction", "%FROM activities a%FOR NO KEY UPDATE%", done)
	em := emit.DeleteComment(f.actor(caller, receiverBase), c.CommentID, c.PostID, c.ActivityURI, c.To)
	if _, err := f.h.Activities.RecordActivity(bg, first, em.Activity); err != nil {
		t.Fatal(err)
	}
	if err := first.Commit(bg); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if a := <-got; a != (answer{http.StatusNoContent, "no-store", ""}) {
		t.Fatalf("the waiting retraction: %+v", a)
	}
	if n := f.deletesOf(create); n != 1 {
		t.Fatalf("%d Deletes recorded, want 1", n)
	}

	// Four racing retractions (within the CI runner's default pool of four
	// connections): every one answers the empty 204, one Delete is recorded.
	create2, mine2 := f.comment(caller, id, "Raced.")
	var wg sync.WaitGroup
	results := make(chan error, 4)
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			a, err := f.retract(ctx, mine2)
			if err == nil && a != (answer{http.StatusNoContent, "no-store", ""}) {
				err = errors.New("unexpected answer " + a.body)
			}
			results <- err
		}()
	}
	wg.Wait()
	close(results)
	for err := range results {
		if err != nil {
			t.Fatal(err)
		}
	}
	if n := f.deletesOf(create2); n != 1 {
		t.Fatalf("%d Deletes recorded by 4 racing retractions, want 1", n)
	}
}

// edit asks the handler to edit record rec to body as ctx's caller.
func (f *ownCommentFx) edit(ctx context.Context, rec uuid.UUID, body string) (answer, error) {
	f.t.Helper()
	resp, err := f.h.EditOwnReceivedPostComment(ctx, openapi.EditOwnReceivedPostCommentRequestObject{
		Id: rec, Body: &openapi.EditOwnReceivedPostCommentJSONRequestBody{Body: body}})
	if err != nil {
		return answer{}, err
	}
	return written(f.t, resp.VisitEditOwnReceivedPostCommentResponse), nil
}

// editRow is one recorded Update of a comment, as stored.
type editRow struct {
	actor, object, local, to, create, content, post, peer, target string
	published                                                     time.Time
}

// edits is every local Update recorded naming create, oldest first.
func (f *ownCommentFx) edits(create string) []editRow {
	f.t.Helper()
	rows, err := f.pool.Query(context.Background(), `SELECT actor_uri, object_uri, object_local_id, to_uris::text,
		       payload->>'create_activity_uri', payload->>'content', payload->>'target_post_id',
		       COALESCE(payload->>'target_peer_id', ''), COALESCE(payload->>'target_uri', ''), published_at
		  FROM activities WHERE source = 'local' AND activity_type = 'Update' AND object_kind = 'comment'
		   AND payload->>'create_activity_uri' = $1 ORDER BY published_at, id`, create)
	if err != nil {
		f.t.Fatal(err)
	}
	defer rows.Close()
	var out []editRow
	for rows.Next() {
		var e editRow
		if err := rows.Scan(&e.actor, &e.object, &e.local, &e.to, &e.create, &e.content, &e.post, &e.peer, &e.target, &e.published); err != nil {
			f.t.Fatal(err)
		}
		out = append(out, e)
	}
	return out
}

// An edit of one's own comment on a received post (#1608) is gated like
// the local comment edit: 401 signed out, 403 without posts.comment, 400 a
// missing, blank or too long body. Any record that is not the caller's own
// comment on a received post that is not retracted (an unknown id, another
// user's record, a comment on a local post) is the same 404, recording
// nothing. The caller's own edit is one v1 Update bound to the recorded
// Create (its id, `to`, actor, comment identity and received record) with
// the new text and the internal peer and post it was bound to, leaving the
// Create as it was; edits are strictly ordered by published time, also
// after a recorded edit with a later time (a clock step back). The own list
// is unchanged by edits; after a retraction an edit is the same 404.
func TestEditOwnReceivedPostComment_OwnEditsInSignedOrder(t *testing.T) {
	f := newOwnCommentFx(t)
	caller, other, id := f.commenter(), f.commenter(), f.receivedID()
	create, mine := f.comment(caller, id, "First text.")
	_, theirs := f.comment(other, id, "Theirs.")
	local := f.localComment(caller)
	createBefore := f.rowText(mine)
	ctx := f.as(caller, "posts.comment")
	before := f.activityCount(caller, other)
	unchanged := func(what string) {
		t.Helper()
		if n := f.activityCount(caller, other); n != before {
			t.Fatalf("%s recorded %d activities", what, n-before)
		}
	}

	if a, err := f.edit(context.Background(), mine, "x"); err != nil || a.status != http.StatusUnauthorized || a.cache != "no-store" {
		t.Fatalf("signed out: %+v (%v), want 401 no-store", a, err)
	}
	if a, err := f.edit(f.as(caller), mine, "x"); err != nil || a.status != http.StatusForbidden || a.cache != "no-store" {
		t.Fatalf("no posts.comment: %+v (%v), want 403 no-store", a, err)
	}
	for _, tc := range []struct{ what, body string }{{"a blank body", "   "}, {"a body that is too long", strings.Repeat("x", 10001)}} {
		if a, err := f.edit(ctx, mine, tc.body); err != nil || a.status != http.StatusBadRequest || a.cache != "no-store" {
			t.Fatalf("%s: %+v (%v), want 400 no-store", tc.what, a, err)
		}
	}
	unchanged("the refusals")
	var refusal answer
	for i, tc := range []struct {
		what string
		rec  uuid.UUID
	}{{"an unknown record id", uuid.New()}, {"another user's record", theirs}, {"a comment on a local post", local}} {
		a, err := f.edit(ctx, tc.rec, "Edited.")
		if err != nil || a.status != http.StatusNotFound || a.cache != "no-store" {
			t.Fatalf("%s: %+v (%v), want 404 no-store", tc.what, a, err)
		}
		if i > 0 && a != refusal {
			t.Fatalf("%s: %+v differs from %+v", tc.what, a, refusal)
		}
		refusal = a
		unchanged(tc.what)
	}
	if strings.Contains(refusal.body, f.origin) || strings.Contains(refusal.body, f.post) {
		t.Fatalf("the refusal discloses the post or its peer: %s", refusal.body)
	}

	if a, err := f.edit(ctx, mine, "  Second text.  "); err != nil || a != (answer{http.StatusNoContent, "no-store", ""}) {
		t.Fatalf("own edit: %+v (%v), want an empty 204 no-store", a, err)
	}
	var cActor, cObject, cLocal, cTo string
	if err := f.pool.QueryRow(context.Background(), `SELECT actor_uri, object_uri, object_local_id, to_uris::text FROM activities WHERE id = $1`, mine).
		Scan(&cActor, &cObject, &cLocal, &cTo); err != nil {
		t.Fatal(err)
	}
	got := f.edits(create)
	if len(got) != 1 {
		t.Fatalf("%d edits recorded, want 1", len(got))
	}
	e := got[0]
	if e.actor != cActor || e.object != cObject || e.local != cLocal || e.to != cTo || e.create != create || e.content != "Second text." ||
		e.post != id.String() || e.peer != f.peerID.String() || e.target != f.post {
		t.Fatalf("the Update %+v; want the Create's actor %s object %s/%s to %s, post %s, peer %s, target %s", e, cActor, cObject, cLocal, cTo, id, f.peerID, f.post)
	}
	if !e.published.Equal(e.published.Truncate(time.Microsecond)) {
		t.Fatalf("published %s is not at microsecond precision", e.published)
	}
	if f.rowText(mine) != createBefore {
		t.Fatal("the Create changed")
	}

	if a, err := f.edit(ctx, mine, "Third text."); err != nil || a.status != http.StatusNoContent {
		t.Fatalf("second edit: %+v (%v)", a, err)
	}
	// A recorded edit with a later published time (a clock step back): the
	// next edit is one microsecond after it.
	ahead := time.Now().UTC().Add(time.Hour).Truncate(time.Microsecond)
	f.record(emit.UpdateComment(f.actor(caller, receiverBase), cLocal, id.String(), create, []string{f.origin + "/users/alice"}, "Ahead.", ahead))
	if a, err := f.edit(ctx, mine, "Fourth text."); err != nil || a.status != http.StatusNoContent {
		t.Fatalf("edit after a later recorded one: %+v (%v)", a, err)
	}
	got = f.edits(create)
	if len(got) != 4 {
		t.Fatalf("%d edits, want 4", len(got))
	}
	for i := 1; i < len(got); i++ {
		if !got[i].published.After(got[i-1].published) {
			t.Fatalf("edit %d published %s is not after %s", i, got[i].published, got[i-1].published)
		}
	}
	if last := got[3]; last.content != "Fourth text." || !last.published.Equal(ahead.Add(time.Microsecond)) {
		t.Fatalf("the edit after a later one: %q at %s, want 1µs after %s", last.content, last.published, ahead)
	}

	if list := f.ownComments(caller, nil, 200); len(list) != 1 || list[0].ID != mine {
		t.Fatalf("the own list after edits: %v, want only %s", list, mine)
	}
	if a, err := f.retract(ctx, mine); err != nil || a.status != http.StatusNoContent {
		t.Fatalf("retraction after edits: %+v (%v)", a, err)
	}
	n := f.activityCount(caller, other)
	if a, err := f.edit(ctx, mine, "After the retraction."); err != nil || a != refusal {
		t.Fatalf("edit after the retraction: %+v (%v), want %+v", a, err, refusal)
	}
	if f.activityCount(caller, other) != n {
		t.Fatal("an edit after the retraction recorded something")
	}
}

// An edit adds content, so it needs current access to the comment's own
// received post, as a new comment does: after a downgrade to view, an
// expiry, a revoke, with comments turned off, the peer disabled, or the
// snapshot gone, the edit is the same 404 and records nothing; a Create
// whose recorded binding (its peer or post URI) does not match its received
// record is refused too. With access restored the edit is recorded; with no
// public base URL it fails with nothing recorded.
func TestEditOwnReceivedPostComment_NeedsCurrentAccess(t *testing.T) {
	f := newOwnCommentFx(t)
	caller, id := f.commenter(), f.receivedID()
	create, mine := f.comment(caller, id, "Text.")
	ctx := f.as(caller, "posts.comment")
	refused := func(what string) {
		t.Helper()
		n := f.activityCount(caller)
		a, err := f.edit(ctx, mine, "Edited.")
		if err != nil || a.status != http.StatusNotFound || a.cache != "no-store" {
			t.Fatalf("%s: %+v (%v), want 404 no-store", what, a, err)
		}
		if f.activityCount(caller) != n {
			t.Fatalf("%s recorded something", what)
		}
	}
	grant := func(set string) {
		t.Helper()
		f.exec(`UPDATE federation_inbound_grants SET `+set+` WHERE peer_id = $1 AND grant_activity_uri = $2`, f.peerID, f.grant)
	}
	grant(`scope = 'view'`)
	refused("a grant downgraded to view")
	grant(`scope = 'comment'`)
	f.exec(`UPDATE federation_received_posts SET comments_enabled = FALSE WHERE id = $1`, id)
	refused("comments turned off")
	f.exec(`UPDATE federation_received_posts SET comments_enabled = TRUE WHERE id = $1`, id)
	f.exec(`UPDATE federation_peers SET enabled = FALSE WHERE id = $1`, f.peerID)
	refused("the peer disabled")
	f.exec(`UPDATE federation_peers SET enabled = TRUE WHERE id = $1`, f.peerID)
	grant(`expires_at = clock_timestamp() - interval '1 second'`)
	refused("an expired grant")
	grant(`expires_at = NULL`)

	// A Create bound to another peer, or to another post URI, than its
	// received record names.
	for _, tc := range []struct{ what, peer, target string }{
		{"a Create bound to another peer", uuid.NewString(), f.post},
		{"a Create bound to another post URI", f.peerID.String(), f.origin + "/posts/" + uuid.NewString()},
	} {
		em := emit.CreateComment(f.actor(caller, receiverBase), emit.CommentRef{ID: uuid.NewString(), PostID: id.String(),
			PostTitle: "Harbour", PostAuthorURI: f.origin + "/users/alice", Body: "x", TargetURI: tc.target})
		em.Activity.Payload["target_peer_id"] = tc.peer
		rec := f.record(em)
		n := f.activityCount(caller)
		if a, err := f.edit(ctx, rec, "Edited."); err != nil || a.status != http.StatusNotFound {
			t.Fatalf("%s: %+v (%v), want 404", tc.what, a, err)
		}
		if f.activityCount(caller) != n {
			t.Fatalf("%s recorded something", tc.what)
		}
	}

	f.base = ""
	if _, err := f.edit(ctx, mine, "Edited."); err == nil || !strings.Contains(err.Error(), "no public base URL") {
		t.Fatalf("no base URL: %v, want the missing base URL error", err)
	}
	if len(f.edits(create)) != 0 {
		t.Fatal("an edit was recorded with no base URL")
	}
	f.base = receiverBase
	if a, err := f.edit(ctx, mine, "Edited."); err != nil || a.status != http.StatusNoContent || len(f.edits(create)) != 1 {
		t.Fatalf("with access restored: %+v (%v), %d edits", a, err, len(f.edits(create)))
	}

	grant(`state = 'ended', end_reason = 'revoked', ended_at = now()`)
	refused("a revoked grant")
	grant(`state = 'live', end_reason = NULL, ended_at = NULL`)
	f.exec(`DELETE FROM federation_received_posts WHERE id = $1`, id)
	refused("the snapshot gone")
	if len(f.edits(create)) != 1 {
		t.Fatalf("%d edits, want the one made with access", len(f.edits(create)))
	}
}

// An edit and a retraction of one comment are serialized on its Create: an
// edit that waits behind a retraction holding the lock finds, once the
// retraction commits, that the comment is retracted, answers 404 and
// records no Update.
func TestEditOwnReceivedPostComment_SerializedWithRetraction(t *testing.T) {
	f := newOwnCommentFx(t)
	caller, id := f.commenter(), f.receivedID()
	create, mine := f.comment(caller, id, "Held.")
	ctx := f.as(caller, "posts.comment")
	bg := context.Background()
	first, err := f.pool.Begin(bg)
	if err != nil {
		t.Fatal(err)
	}
	defer first.Rollback(bg)
	c, ok, err := f.svc.LockOwnComment(bg, first, caller, mine)
	if err != nil || !ok {
		t.Fatalf("the retraction's lock: %v (%v)", ok, err)
	}
	got := make(chan answer, 1)
	done := make(chan error, 1)
	go func() {
		a, err := f.edit(ctx, mine, "Racing edit.")
		got <- a
		done <- err
	}()
	f.waitBlocked("the edit", "%FROM activities a%FOR NO KEY UPDATE%", done)
	em := emit.DeleteComment(f.actor(caller, receiverBase), c.CommentID, c.PostID, c.ActivityURI, c.To)
	if _, err := f.h.Activities.RecordActivity(bg, first, em.Activity); err != nil {
		t.Fatal(err)
	}
	if err := first.Commit(bg); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if a := <-got; a.status != http.StatusNotFound || a.cache != "no-store" {
		t.Fatalf("the waiting edit: %+v, want 404 no-store", a)
	}
	if n := len(f.edits(create)); n != 0 {
		t.Fatalf("%d edits recorded after the retraction, want 0", n)
	}
	if n := f.deletesOf(create); n != 1 {
		t.Fatalf("%d Deletes, want 1", n)
	}
}

// read asks the handler for the current text of record rec as ctx's caller.
func (f *ownCommentFx) read(ctx context.Context, rec uuid.UUID) (answer, error) {
	f.t.Helper()
	resp, err := f.h.GetOwnReceivedPostComment(ctx, openapi.GetOwnReceivedPostCommentRequestObject{Id: rec})
	if err != nil {
		return answer{}, err
	}
	return written(f.t, resp.VisitGetOwnReceivedPostCommentResponse), nil
}

// The text for the editor is the caller's own comment's current text and
// nothing else: the text it was posted with, then that of its newest edit
// (newest by published time, then by record id at a tie), never another
// comment's text. It is gated like the edit: 401 signed out, 403 without
// posts.comment, and the same 404 as the edit for an unknown id, another
// user's record, a comment on a local post, a Create bound to another peer,
// after a downgrade to view, an expiry, a revoke or a retraction. Reading
// records nothing and needs no activities writer.
func TestGetOwnReceivedPostComment_CurrentTextOnly(t *testing.T) {
	f := newOwnCommentFx(t)
	caller, other, id := f.commenter(), f.commenter(), f.receivedID()
	create, mine := f.comment(caller, id, "  Posted text.  ")
	_, theirs := f.comment(other, id, "Their text.")
	local := f.localComment(caller)
	ctx := f.as(caller, "posts.comment")
	text := func(what string, want string) {
		t.Helper()
		a, err := f.read(ctx, mine)
		if err != nil || a.status != http.StatusOK || a.cache != "no-store" {
			t.Fatalf("%s: %+v (%v), want 200 no-store", what, a, err)
		}
		var got map[string]any
		if err := json.Unmarshal([]byte(a.body), &got); err != nil || len(got) != 1 || got["body"] != want {
			t.Fatalf("%s: %s, want exactly {\"body\": %q}", what, a.body, want)
		}
	}
	createRow := f.rowText(mine)

	if a, err := f.read(context.Background(), mine); err != nil || a.status != http.StatusUnauthorized || a.cache != "no-store" {
		t.Fatalf("signed out: %+v (%v), want 401 no-store", a, err)
	}
	if a, err := f.read(f.as(caller), mine); err != nil || a.status != http.StatusForbidden || a.cache != "no-store" {
		t.Fatalf("no posts.comment: %+v (%v), want 403 no-store", a, err)
	}
	text("the posted text", "Posted text.")

	// The refusal is the edit's own, for every kind of record that is not
	// the caller's own editable comment.
	editRefusal, err := f.edit(ctx, uuid.New(), "x")
	if err != nil || editRefusal.status != http.StatusNotFound {
		t.Fatalf("the edit's refusal: %+v (%v)", editRefusal, err)
	}
	bad := emit.CreateComment(f.actor(caller, receiverBase), emit.CommentRef{ID: uuid.NewString(), PostID: id.String(),
		PostTitle: "Harbour", PostAuthorURI: f.origin + "/users/alice", Body: "Bound elsewhere.", TargetURI: f.post})
	bad.Activity.Payload["target_peer_id"] = uuid.NewString()
	elsewhere := f.record(bad)
	for _, tc := range []struct {
		what string
		rec  uuid.UUID
	}{{"an unknown record id", uuid.New()}, {"another user's record", theirs}, {"a comment on a local post", local}, {"a Create bound to another peer", elsewhere}} {
		a, err := f.read(ctx, tc.rec)
		if err != nil || a != editRefusal {
			t.Fatalf("%s: %+v (%v), want the edit's refusal %+v", tc.what, a, err, editRefusal)
		}
	}
	for _, leak := range []string{"Their text.", "Bound elsewhere.", f.origin, f.post} {
		if strings.Contains(editRefusal.body, leak) {
			t.Fatalf("the refusal discloses %q", leak)
		}
	}

	// The newest edit's text, each time.
	for _, body := range []string{"First edit.", "Second edit."} {
		if a, err := f.edit(ctx, mine, body); err != nil || a.status != http.StatusNoContent {
			t.Fatalf("edit %q: %+v (%v)", body, a, err)
		}
		text("after an edit", body)
	}
	// Two recorded edits at one published time: the one with the greater
	// record id is the newest.
	var cLocal string
	if err := f.pool.QueryRow(context.Background(), `SELECT object_local_id FROM activities WHERE id = $1`, mine).Scan(&cLocal); err != nil {
		t.Fatal(err)
	}
	at := time.Now().UTC().Add(time.Hour).Truncate(time.Microsecond)
	tieA := f.record(emit.UpdateComment(f.actor(caller, receiverBase), cLocal, id.String(), create, []string{f.origin + "/users/alice"}, "Tie A.", at))
	tieB := f.record(emit.UpdateComment(f.actor(caller, receiverBase), cLocal, id.String(), create, []string{f.origin + "/users/alice"}, "Tie B.", at))
	want := "Tie A."
	if bytes.Compare(tieB[:], tieA[:]) > 0 {
		want = "Tie B."
	}
	text("two edits at one published time", want)
	// Another comment's newer edit never stands in.
	if _, err := f.edit(f.as(other, "posts.comment"), theirs, "Their newer edit."); err != nil {
		t.Fatal(err)
	}
	text("after another user's edit", want)

	// Reading records nothing and changes nothing, and needs no writer.
	n := f.activityCount(caller, other)
	for i := 0; i < 3; i++ {
		f.read(ctx, mine)
	}
	if f.activityCount(caller, other) != n || f.rowText(mine) != createRow {
		t.Fatal("reading recorded or changed something")
	}
	reader := &receivedposts.Handler{Service: f.svc}
	if resp, err := reader.GetOwnReceivedPostComment(ctx, openapi.GetOwnReceivedPostCommentRequestObject{Id: mine}); err != nil {
		t.Fatalf("a handler with no writer: %v", err)
	} else if a := written(t, resp.VisitGetOwnReceivedPostCommentResponse); a.status != http.StatusOK || !strings.Contains(a.body, want) {
		t.Fatalf("a handler with no writer: %+v", a)
	}

	// Without current access to the post, and after a retraction: the edit's refusal.
	grant := func(set string) {
		t.Helper()
		f.exec(`UPDATE federation_inbound_grants SET `+set+` WHERE peer_id = $1 AND grant_activity_uri = $2`, f.peerID, f.grant)
	}
	refused := func(what string) {
		t.Helper()
		if a, err := f.read(ctx, mine); err != nil || a != editRefusal {
			t.Fatalf("%s: %+v (%v), want the edit's refusal", what, a, err)
		}
	}
	grant(`scope = 'view'`)
	refused("a grant downgraded to view")
	grant(`scope = 'comment'`)
	grant(`expires_at = clock_timestamp() - interval '1 second'`)
	refused("an expired grant")
	grant(`expires_at = NULL`)
	grant(`state = 'ended', end_reason = 'revoked', ended_at = now()`)
	refused("a revoked grant")
	grant(`state = 'live', end_reason = NULL, ended_at = NULL`)
	text("with access restored", want)
	if a, err := f.retract(ctx, mine); err != nil || a.status != http.StatusNoContent {
		t.Fatalf("retraction: %+v (%v)", a, err)
	}
	refused("after the retraction")
}

// The own-comment edit goes through the same write gate: a routine signed
// replacement of the grant committed while the edit waits for the post's
// grant rows is not held by the edit's transaction, so the edit is the
// uniform 404 and records nothing; the next edit holds the successor and
// records one Update.
func TestEditOwnReceivedPostComment_ReplacementAfterTheLockIsNotUsed(t *testing.T) {
	f := newOwnCommentFx(t)
	caller, id := f.commenter(), f.receivedID()
	create, mine := f.comment(caller, id, "Text.")
	ctx := f.as(caller, "posts.comment")
	var a answer
	f.blockedOnGrants("the edit", func() error {
		var err error
		a, err = f.edit(ctx, mine, "Edited during the replacement.")
		return err
	}, func() bool { return true }, replaceGrantSQL)
	if a.status != http.StatusNotFound || a.cache != "no-store" {
		t.Fatalf("an edit waiting while the grant is replaced: %+v, want 404 no-store", a)
	}
	if got := f.edits(create); len(got) != 0 {
		t.Fatalf("the refused edit recorded %d Updates", len(got))
	}
	a, err := f.edit(ctx, mine, "Edited under the successor.")
	if err != nil || a.status != http.StatusNoContent {
		t.Fatalf("the next edit: %+v (%v), want 204", a, err)
	}
	if got := f.edits(create); len(got) != 1 || got[0].content != "Edited under the successor." {
		t.Fatalf("Updates after the next edit: %+v", got)
	}
}
