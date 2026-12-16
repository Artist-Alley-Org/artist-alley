// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

package receivedposts_test

import (
	"bytes"
	"context"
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
