// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

package receivedassets_test

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/activities"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/activities/emit"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/receivedassets"
)

// actorOf is the actor URI the fixture's instance gives user.
func (f *annFx) actorOf(user int64) string {
	f.t.Helper()
	var name string
	if err := f.pool.QueryRow(context.Background(), `SELECT username FROM "user" WHERE ref = $1`, user).Scan(&name); err != nil {
		f.t.Fatal(err)
	}
	return localBase + "/users/" + name
}

// own reads, in a read-only transaction, the caller's list (limit, after the
// cursor position when set) or one annotation.
func (f *annFx) ownList(user int64, actor string, after *receivedassets.OwnAnnotation, limit int) []receivedassets.OwnAnnotation {
	f.t.Helper()
	var out []receivedassets.OwnAnnotation
	if err := pgx.BeginTxFunc(context.Background(), f.pool, pgx.TxOptions{AccessMode: pgx.ReadOnly}, func(tx pgx.Tx) error {
		var err error
		if after != nil {
			out, err = receivedassets.OwnAnnotations(context.Background(), tx, user, actor, &after.RecordedAt, after.ID, limit)
		} else {
			out, err = receivedassets.OwnAnnotations(context.Background(), tx, user, actor, nil, uuid.Nil, limit)
		}
		return err
	}); err != nil {
		f.t.Fatal(err)
	}
	return out
}

func (f *annFx) ownOne(user int64, actor string, id uuid.UUID) (receivedassets.OwnAnnotation, bool) {
	f.t.Helper()
	var o receivedassets.OwnAnnotation
	var ok bool
	if err := pgx.BeginTxFunc(context.Background(), f.pool, pgx.TxOptions{AccessMode: pgx.ReadOnly}, func(tx pgx.Tx) error {
		var err error
		o, ok, err = receivedassets.ReadOwnAnnotation(context.Background(), tx, user, actor, id)
		return err
	}); err != nil {
		f.t.Fatal(err)
	}
	return o, ok
}

// #1578: the author's own annotations, read from the caller's own recorded
// activities only: newest first with a stable cursor, each with its newest
// recorded revision and text; a withdrawn one leaves the list and reads back
// with its status only; another user's create, a revision's own id, a
// whiteboard annotation and a create under another actor are never the
// caller's.
func TestOwnAnnotations(t *testing.T) {
	f := newAnnFx(t)
	f.sealedRoute(true)
	ctx1 := f.signedIn(f.u1, "posts.comment")
	me := f.actorOf(f.u1)
	r1, r2 := f.record(f.peerA, 800, 600), f.record(f.peerA, 800, 600)
	f.share(r1, federation.ShareScopeAnnotate, "")
	f.share(r2, federation.ShareScopeAnnotate, "")
	a1, err := f.annotate(ctx1, r1, plainText)
	if err != nil {
		t.Fatal(err)
	}
	a2, err := f.annotate(ctx1, r2, receivedassets.AnnotationInput{Text: "second", Region: &receivedassets.AnnotationRegion{X: 1, Y: 2, W: 3, H: 4}})
	if err != nil {
		t.Fatal(err)
	}
	theirs, err := f.annotate(f.signedIn(f.u2, "posts.comment"), r1, plainText)
	if err != nil {
		t.Fatal(err)
	}
	// A whiteboard annotation of a local post by the same user.
	wb := emit.CreateAnnotation(emit.ActorContext{UserRef: f.u1, Username: me[len(localBase+"/users/"):], BaseURL: localBase},
		emit.AnnotationRef{CommentID: uuid.NewString(), PostID: uuid.NewString(), AnnotationKind: "whiteboard", PostAuthorURI: me})
	if err := f.lh.Activities.WithEmissionFn(context.Background(), func(pgx.Tx) (activities.EmissionInput, error) {
		return activities.EmissionInput{Activity: wb.Activity}, nil
	}); err != nil {
		t.Fatal(err)
	}
	id1, id2 := f.createID(a1), f.createID(a2)

	list := f.ownList(f.u1, me, nil, 10)
	if len(list) != 2 || list[0].ID != id2 || list[1].ID != id1 {
		t.Fatalf("the list: %+v", list)
	}
	if o := list[0]; o.Revision != 1 || o.Withdrawn || o.Annotation == nil || o.Annotation.Body.Value != "second" ||
		o.Annotation.Target.Selector == nil || o.Annotation.Target.Selector.Value != "xywh=1,2,3,4" || o.RecordID != r2.id || o.URI != a2 {
		t.Fatalf("the newest item: %+v", o)
	}
	if page := f.ownList(f.u1, me, nil, 1); len(page) != 1 || page[0].ID != id2 {
		t.Fatalf("the first page: %+v", page)
	}
	if page := f.ownList(f.u1, me, &list[0], 1); len(page) != 1 || page[0].ID != id1 {
		t.Fatalf("the page after the cursor: %+v", page)
	}

	rv, err := f.revise(ctx1, r1, receivedassets.AnnotationRevision{Create: a1, ExpectedRevision: 1, Annotation: receivedassets.AnnotationInput{Text: "revised"}})
	if err != nil {
		t.Fatal(err)
	}
	if o, ok := f.ownOne(f.u1, me, id1); !ok || o.Revision != 2 || o.Annotation == nil || o.Annotation.Body.Value != "revised" {
		t.Fatalf("after the revision: %+v %v", o, ok)
	}
	if _, err := f.lh.WithdrawReceivedAssetAnnotation(ctx1, r2.id, a2); err != nil {
		t.Fatal(err)
	}
	if list := f.ownList(f.u1, me, nil, 10); len(list) != 1 || list[0].ID != id1 {
		t.Fatalf("after the withdrawal: %+v", list)
	}
	if o, ok := f.ownOne(f.u1, me, id2); !ok || !o.Withdrawn || o.Annotation != nil || o.Revision != 2 {
		t.Fatalf("the withdrawn annotation reads back as %+v %v", o, ok)
	}

	for what, c := range map[string]struct {
		user  int64
		actor string
		id    uuid.UUID
	}{
		"another user's create":        {f.u1, me, f.createID(theirs)},
		"the other user reading mine":  {f.u2, f.actorOf(f.u2), id1},
		"a revision's own id":          {f.u1, me, f.createID(rv.ActivityURI)},
		"the whiteboard annotation":    {f.u1, me, f.createID(wb.Activity.ActivityURI)},
		"mine under another actor URI": {f.u1, "https://elsewhere.example/users/" + me[len(localBase+"/users/"):], id1},
		"an unknown id":                {f.u1, me, uuid.New()},
	} {
		if _, ok := f.ownOne(c.user, c.actor, c.id); ok {
			t.Fatalf("%s was read as the caller's own annotation", what)
		}
	}
	if list := f.ownList(f.u2, f.actorOf(f.u2), nil, 10); len(list) != 1 || list[0].ID != f.createID(theirs) {
		t.Fatalf("the other user's list: %+v", list)
	}
}
