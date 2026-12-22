// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

package receivedassets_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"sort"
	"sync"
	"testing"

	"github.com/google/uuid"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/receivedassets"
)

// sealedRoute wires the two transport facts a revision needs (this instance
// can seal, the record's peer advertises end-to-end encryption) to ready.
func (f *annFx) sealedRoute(ready bool) {
	f.lh.SealedTransport = func() bool { return ready }
	f.lh.PeerSealable = func(context.Context, uuid.UUID) bool { return ready }
}

// change is the aa:annotationChange a recorded change activity holds.
func (f *annFx) change(uri string) (c struct {
	Create    string `json:"create"`
	Revision  int64  `json:"revision"`
	Operation string `json:"operation"`
}) {
	f.t.Helper()
	if err := json.Unmarshal(f.activity(uri).Payload[federation.CanvasAnnotationChangeKey], &c); err != nil {
		f.t.Fatalf("%s: %v", uri, err)
	}
	return c
}

// queueCreate records create's delivery row to peerID and its recipient,
// in status, as the dispatcher and worker leave one.
func (f *annFx) queueCreate(create string, peerID uuid.UUID, status string) {
	f.t.Helper()
	a := f.activity(create)
	if _, err := f.pool.Exec(context.Background(), `INSERT INTO federation_outbox (activity_id, peer_id, target_user_url, sensitivity, status)
		 SELECT id, $2, $3, 'unresolved', $4 FROM activities WHERE activity_uri = $1`, create, peerID, a.To[0], status); err != nil {
		f.t.Fatal(err)
	}
	f.t.Cleanup(func() {
		_, _ = f.pool.Exec(context.Background(), `DELETE FROM federation_outbox o USING activities a WHERE a.id = o.activity_id AND a.activity_uri = $1`, create)
	})
}

func (f *annFx) revise(ctx context.Context, r record, in receivedassets.AnnotationRevision) (receivedassets.AnnotationChangeRecorded, error) {
	return f.lh.ReviseReceivedAssetAnnotation(ctx, r.id, in)
}

// #1578: the author revises their own annotation as a new activity bound
// entirely to the create (record, object, peer, recipient, exact media), with
// the next revision, a whole new body checked as a create's, and the
// aa:annotationChange; it projects to exactly the three members. A stale
// expected revision, someone else's create, another record, a change named
// as the create, the request's own faults, a missing capability or sealed
// route, a grant that ended and a superseded record all refuse and record
// nothing. Two concurrent revisions take distinct numbers.
func TestReviseReceivedAssetAnnotation(t *testing.T) {
	f := newAnnFx(t)
	f.sealedRoute(true)
	ctx1 := f.signedIn(f.u1, "posts.comment")
	r := f.record(f.peerA, 800, 600)
	share := f.share(r, federation.ShareScopeAnnotate, "")
	create, err := f.annotate(ctx1, r, plainText)
	if err != nil {
		t.Fatal(err)
	}
	c := f.activity(create)

	got, err := f.revise(ctx1, r, receivedassets.AnnotationRevision{Create: create, ExpectedRevision: 1,
		Annotation: receivedassets.AnnotationInput{Text: " second ", Region: &receivedassets.AnnotationRegion{X: 0, Y: 0, W: 800, H: 600}}})
	if err != nil || got.Revision != 2 || got.Operation != federation.AnnotationChangeRevise || got.Existing || got.ActivityURI == create {
		t.Fatalf("a revision: %+v %v", got, err)
	}
	a := f.activity(got.ActivityURI)
	if a.Kind != "asset" || a.Object != c.Object || a.Actor != c.Actor || a.ActorRef != f.u1 || len(a.To) != 1 || a.To[0] != c.To[0] ||
		!bytes.Equal(a.Payload[federation.CanvasAnnotationMediaKey], c.Payload[federation.CanvasAnnotationMediaKey]) ||
		!bytes.Equal(a.Payload["target_peer_id"], c.Payload["target_peer_id"]) || !bytes.Equal(a.Payload["target_received_asset_id"], c.Payload["target_received_asset_id"]) {
		t.Fatalf("the revision is not bound to its create: %+v\ncreate %+v", a, c)
	}
	if ch := f.change(got.ActivityURI); ch.Create != create || ch.Revision != 2 || ch.Operation != "revise" {
		t.Fatalf("change %+v", ch)
	}
	ann, err := federation.ParseArchivalAnnotation(a.Payload[federation.CanvasAnnotationMemberKey])
	if err != nil || ann.Body.Value != "second" || ann.Target.Source != f.canvasOf(r) || ann.Target.Selector == nil || ann.Target.Selector.Value != "xywh=0,0,800,600" {
		t.Fatalf("the new annotation %+v %v", ann, err)
	}
	if !federation.Federated(federation.ActivityAAAnnotation, "asset", a.RawPayload) {
		t.Fatal("the revision is not federated")
	}
	wire, err := federation.WireMembers(federation.ActivityAAAnnotation, "asset", a.RawPayload, func(tok string) bool { return tok == federation.ProfileArchival1 })
	if err != nil || len(wire) != 3 || wire[federation.MemberArchivalAnnotationChange] == nil {
		t.Fatalf("projected %v %v", wire, err)
	}

	before := f.annotations(f.u1, f.u2, f.admin)
	refused := func(what string, ctx context.Context, rr record, in receivedassets.AnnotationRevision, want error) {
		t.Helper()
		if _, err := f.revise(ctx, rr, in); !errors.Is(err, want) {
			t.Fatalf("%s: %v, want %v", what, err, want)
		}
		if n := f.annotations(f.u1, f.u2, f.admin); n != before {
			t.Fatalf("%s recorded: %d -> %d", what, before, n)
		}
	}
	text := receivedassets.AnnotationInput{Text: "x"}
	refused("a stale expected revision", ctx1, r, receivedassets.AnnotationRevision{Create: create, ExpectedRevision: 1, Annotation: text},
		receivedassets.ErrAnnotationRevisionConflict)
	refused("a region outside the original", ctx1, r, receivedassets.AnnotationRevision{Create: create,
		Annotation: receivedassets.AnnotationInput{Text: "x", Region: &receivedassets.AnnotationRegion{X: 1, Y: 0, W: 800, H: 1}}}, receivedassets.ErrAnnotationInvalid)
	refused("a time selector", ctx1, r, receivedassets.AnnotationRevision{Create: create, Annotation: receivedassets.AnnotationInput{Text: "x", Time: "t=1"}},
		receivedassets.ErrAnnotationInvalid)
	refused("no create named", ctx1, r, receivedassets.AnnotationRevision{Annotation: text}, receivedassets.ErrAnnotationInvalid)
	refused("another user's annotation", f.signedIn(f.u2, "posts.comment"), r, receivedassets.AnnotationRevision{Create: create, Annotation: text},
		receivedassets.ErrAnnotationNotFound)
	other := f.record(f.peerA, 800, 600)
	f.share(other, federation.ShareScopeAnnotate, "")
	refused("another record", ctx1, other, receivedassets.AnnotationRevision{Create: create, Annotation: text}, receivedassets.ErrAnnotationNotFound)
	refused("a change named as the create", ctx1, r, receivedassets.AnnotationRevision{Create: got.ActivityURI, Annotation: text}, receivedassets.ErrAnnotationNotFound)
	refused("without posts.comment", f.signedIn(f.u1), r, receivedassets.AnnotationRevision{Create: create, Annotation: text}, receivedassets.ErrAnnotationForbidden)
	refused("anonymous", context.Background(), r, receivedassets.AnnotationRevision{Create: create, Annotation: text}, receivedassets.ErrAnnotationUnauthenticated)
	f.sealedRoute(false)
	refused("no sealed route", ctx1, r, receivedassets.AnnotationRevision{Create: create, Annotation: text}, receivedassets.ErrAnnotationNotFound)
	f.sealedRoute(true)

	// Two at once: one at a time on the create's row, distinct numbers.
	var wg sync.WaitGroup
	var mu sync.Mutex
	var revisions []int64
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			got, err := f.revise(ctx1, r, receivedassets.AnnotationRevision{Create: create, Annotation: text})
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				t.Errorf("a concurrent revision: %v", err)
				return
			}
			revisions = append(revisions, got.Revision)
		}()
	}
	wg.Wait()
	sort.Slice(revisions, func(i, j int) bool { return revisions[i] < revisions[j] })
	if len(revisions) != 2 || revisions[0] != 3 || revisions[1] != 4 {
		t.Fatalf("concurrent revisions took %v, want [3 4]", revisions)
	}
	if got, err := f.revise(ctx1, r, receivedassets.AnnotationRevision{Create: create, ExpectedRevision: 4, Annotation: text}); err != nil || got.Revision != 5 {
		t.Fatalf("the expected revision 4: %+v %v", got, err)
	}
	before = f.annotations(f.u1, f.u2, f.admin)

	f.revoke(r, share)
	refused("the grant ended", ctx1, r, receivedassets.AnnotationRevision{Create: create, Annotation: text}, receivedassets.ErrAnnotationNotFound)
	f.share(r, federation.ShareScopeAnnotate, "")
	f.supersede(r)
	refused("the record superseded", ctx1, r, receivedassets.AnnotationRevision{Create: create, Annotation: text}, receivedassets.ErrAnnotationNotFound)
}

// #1578: the author withdraws their own annotation after the grant ended
// and the record was superseded: a new activity with the next revision, the
// create's media and no body. Asking again records nothing and answers the
// recorded withdrawal; no revision follows it; nobody else can withdraw it.
func TestWithdrawReceivedAssetAnnotation(t *testing.T) {
	f := newAnnFx(t)
	f.sealedRoute(true)
	ctx1 := f.signedIn(f.u1, "posts.comment")
	r := f.record(f.peerA, 800, 600)
	share := f.share(r, federation.ShareScopeAnnotate, "")
	create, err := f.annotate(ctx1, r, plainText)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.revise(ctx1, r, receivedassets.AnnotationRevision{Create: create, Annotation: receivedassets.AnnotationInput{Text: "two"}}); err != nil {
		t.Fatal(err)
	}
	f.revoke(r, share)
	f.supersede(r)

	if _, err := f.lh.WithdrawReceivedAssetAnnotation(f.signedIn(f.u2), r.id, create); !errors.Is(err, receivedassets.ErrAnnotationNotFound) {
		t.Fatalf("another user's withdrawal: %v", err)
	}
	if _, err := f.lh.WithdrawReceivedAssetAnnotation(context.Background(), r.id, create); !errors.Is(err, receivedassets.ErrAnnotationUnauthenticated) {
		t.Fatalf("anonymous: %v", err)
	}
	if _, err := f.lh.WithdrawReceivedAssetAnnotation(ctx1, uuid.New(), create); !errors.Is(err, receivedassets.ErrAnnotationNotFound) {
		t.Fatalf("another record: %v", err)
	}
	before := f.annotations(f.u1, f.u2, f.admin)
	// The author needs no capability beyond being the author.
	w, err := f.lh.WithdrawReceivedAssetAnnotation(f.signedIn(f.u1), r.id, create)
	if err != nil || w.Revision != 3 || w.Operation != federation.AnnotationChangeWithdraw || w.Existing {
		t.Fatalf("the withdrawal: %+v %v", w, err)
	}
	a, c := f.activity(w.ActivityURI), f.activity(create)
	if _, body := a.Payload[federation.CanvasAnnotationMemberKey]; body || a.Object != c.Object || a.To[0] != c.To[0] ||
		!bytes.Equal(a.Payload[federation.CanvasAnnotationMediaKey], c.Payload[federation.CanvasAnnotationMediaKey]) {
		t.Fatalf("the withdrawal is not bound to its create, or carries a body: %+v", a.Payload)
	}
	if ch := f.change(w.ActivityURI); ch.Create != create || ch.Revision != 3 || ch.Operation != "withdraw" {
		t.Fatalf("change %+v", ch)
	}
	wire, err := federation.WireMembers(federation.ActivityAAAnnotation, "asset", a.RawPayload, func(tok string) bool { return tok == federation.ProfileArchival1 })
	if err != nil || len(wire) != 2 || wire[federation.MemberArchivalAnnotation] != nil {
		t.Fatalf("projected %v %v", wire, err)
	}
	again, err := f.lh.WithdrawReceivedAssetAnnotation(ctx1, r.id, create)
	if err != nil || !again.Existing || again.ActivityURI != w.ActivityURI || again.Revision != 3 {
		t.Fatalf("asking again: %+v %v", again, err)
	}
	if n := f.annotations(f.u1, f.u2, f.admin); n != before+1 {
		t.Fatalf("%d activities recorded, want one withdrawal", n-before)
	}
	f.share(r, federation.ShareScopeAnnotate, "")
	if _, err := f.revise(ctx1, r, receivedassets.AnnotationRevision{Create: create, Annotation: receivedassets.AnnotationInput{Text: "back"}}); !errors.Is(err, receivedassets.ErrAnnotationWithdrawn) {
		t.Fatalf("a revision after the withdrawal: %v", err)
	}
}

// #1578: the send check of a change. Either kind needs its create's exact
// delivery association (a row to the same peer and recipient); a change of
// a create never queued there is refused. A revision goes only once that
// delivery was admitted (waits while it is queued, refuses when it was given
// up). A withdrawal goes on the association alone, in any local state: a
// queued or failed row can hide a create the origin applied. A withdrawal is
// terminal to the sender (no create or revision of that annotation is sent
// after it), needs the peer usable but no grant or current media, and a
// change is bound to its own create.
func TestAnnotationSendCheck_Changes(t *testing.T) {
	f := newAnnFx(t)
	f.sealedRoute(true)
	ctx1 := f.signedIn(f.u1, "posts.comment")
	check := receivedassets.AnnotationSendCheck{Pool: f.pool}.Check
	run := func(uri string, peerID uuid.UUID) error {
		a := f.activity(uri)
		return check(context.Background(), peerID, uri, &a.ActorRef, a.Actor, a.Object, a.To, a.RawPayload)
	}
	is := func(what string, err, want error) {
		t.Helper()
		if (want == nil && err != nil) || (want != nil && !errors.Is(err, want)) {
			t.Fatalf("%s: %v, want %v", what, err, want)
		}
	}
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := f.pool.Exec(context.Background(), sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	r := f.record(f.peerA, 800, 600)
	share := f.share(r, federation.ShareScopeAnnotate, "")
	create, err := f.annotate(ctx1, r, plainText)
	if err != nil {
		t.Fatal(err)
	}
	rv, err := f.revise(ctx1, r, receivedassets.AnnotationRevision{Create: create, Annotation: receivedassets.AnnotationInput{Text: "two"}})
	if err != nil {
		t.Fatal(err)
	}
	is("a revision of a create never queued", run(rv.ActivityURI, f.peerA.id), federation.ErrNotFederated)
	f.queueCreate(create, f.peerA.id, "queued")
	is("a revision while its create is queued", run(rv.ActivityURI, f.peerA.id), federation.ErrWaitingForDelivery)
	exec(`UPDATE federation_outbox o SET status = 'sent', sent_at = now() FROM activities a WHERE a.id = o.activity_id AND a.activity_uri = $1`, create)
	is("a revision once its create was sent", run(rv.ActivityURI, f.peerA.id), nil)
	is("a revision to another peer", run(rv.ActivityURI, f.peerX.id), federation.ErrNotFederated)

	w, err := f.lh.WithdrawReceivedAssetAnnotation(ctx1, r.id, create)
	if err != nil {
		t.Fatal(err)
	}
	is("the withdrawal", run(w.ActivityURI, f.peerA.id), nil)
	is("the create after its withdrawal", run(create, f.peerA.id), federation.ErrNotFederated)
	is("a revision after the withdrawal", run(rv.ActivityURI, f.peerA.id), federation.ErrNotFederated)
	f.revoke(r, share)
	f.supersede(r)
	is("the withdrawal after the grant ended and the record was superseded", run(w.ActivityURI, f.peerA.id), nil)
	exec(`UPDATE federation_peers SET enabled = FALSE WHERE id = $1`, f.peerA.id)
	is("the withdrawal to a disabled peer", run(w.ActivityURI, f.peerA.id), federation.ErrNotFederated)
	exec(`UPDATE federation_peers SET enabled = TRUE, capabilities = capabilities - 'archival-1' WHERE id = $1`, f.peerA.id)
	is("the withdrawal without archival-1", run(w.ActivityURI, f.peerA.id), federation.ErrNotFederated)
	exec(`UPDATE federation_peers SET capabilities = capabilities || '["archival-1"]'::jsonb WHERE id = $1`, f.peerA.id)
	exec(`UPDATE federation_outbox o SET status = 'failed' FROM activities a WHERE a.id = o.activity_id AND a.activity_uri = $1`, create)
	is("the withdrawal of a create whose local row failed (the origin may have applied it)", run(w.ActivityURI, f.peerA.id), nil)
	exec(`UPDATE federation_outbox o SET status = 'queued' FROM activities a WHERE a.id = o.activity_id AND a.activity_uri = $1`, create)
	is("the withdrawal of a create still queued", run(w.ActivityURI, f.peerA.id), nil)
	is("the create still queued after its withdrawal", run(create, f.peerA.id), federation.ErrNotFederated)

	// A revision of a create whose delivery was given up is refused.
	r3 := f.record(f.peerA, 800, 600)
	f.share(r3, federation.ShareScopeAnnotate, "")
	given, err := f.annotate(ctx1, r3, plainText)
	if err != nil {
		t.Fatal(err)
	}
	f.queueCreate(given, f.peerA.id, "failed")
	rv3, err := f.revise(ctx1, r3, receivedassets.AnnotationRevision{Create: given, Annotation: receivedassets.AnnotationInput{Text: "three"}})
	if err != nil {
		t.Fatal(err)
	}
	is("a revision of a create given up", run(rv3.ActivityURI, f.peerA.id), federation.ErrNotFederated)

	// A withdrawal recorded with another author's create in its change.
	r2 := f.record(f.peerA, 800, 600)
	f.share(r2, federation.ShareScopeAnnotate, "")
	mine, err := f.annotate(ctx1, r2, plainText)
	if err != nil {
		t.Fatal(err)
	}
	theirs, err := f.annotate(f.signedIn(f.u2, "posts.comment"), r2, plainText)
	if err != nil {
		t.Fatal(err)
	}
	f.queueCreate(theirs, f.peerA.id, "sent")
	w2, err := f.lh.WithdrawReceivedAssetAnnotation(ctx1, r2.id, mine)
	if err != nil {
		t.Fatal(err)
	}
	is("the withdrawal of a create never queued to this recipient", run(w2.ActivityURI, f.peerA.id), federation.ErrNotFederated)
	f.queueCreate(mine, f.peerA.id, "failed")
	is("the same withdrawal once its create was queued there", run(w2.ActivityURI, f.peerA.id), nil)
	exec(`UPDATE activities SET payload = jsonb_set(payload, '{`+federation.CanvasAnnotationChangeKey+`,create}', to_jsonb($2::text))
		 WHERE activity_uri = $1`, w2.ActivityURI, theirs)
	is("a change naming another author's create", run(w2.ActivityURI, f.peerA.id), federation.ErrNotFederated)
}
