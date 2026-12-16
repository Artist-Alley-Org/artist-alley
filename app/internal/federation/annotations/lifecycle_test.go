// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

package annotations_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/annotations"
)

// change is an aa:Annotation of actor changing create (the create's
// object and media), at revision rev with operation op, carrying m as the
// whole new aa:annotation (nil for none).
func (f *fx) change(create *federation.Envelope, actor, op string, rev int64, m map[string]any) *federation.Envelope {
	f.t.Helper()
	ch, err := json.Marshal(map[string]any{"create": create.ID, "revision": rev, "operation": op})
	if err != nil {
		f.t.Fatal(err)
	}
	e := &federation.Envelope{Context: federation.ContextV1, Type: federation.ActivityAAAnnotation,
		ID: f.peerAt + "/activities/" + uuid.NewString(), Actor: actor, Object: create.Object,
		Published: create.Published.Add(time.Duration(rev) * time.Minute),
		Extra: map[string]json.RawMessage{federation.MemberArchivalAnnotationMedia: create.Extra[federation.MemberArchivalAnnotationMedia],
			federation.MemberArchivalAnnotationChange: ch}}
	if m != nil {
		e.Extra[federation.MemberArchivalAnnotation], _ = json.Marshal(m)
	}
	return e
}

// ledger is the lifecycle rows kept for asset, in order: operation and
// revision, and whether a body is kept.
func (f *fx) ledger(asset uuid.UUID) []string {
	f.t.Helper()
	rs, err := f.pool.Query(context.Background(), `SELECT operation || ' ' || revision || ' ' || (body_value IS NOT NULL)::text
		FROM federation_asset_annotation_changes WHERE asset_id = $1 ORDER BY received_at, revision`, asset)
	if err != nil {
		f.t.Fatal(err)
	}
	defer rs.Close()
	var out []string
	for rs.Next() {
		var s string
		if err := rs.Scan(&s); err != nil {
			f.t.Fatal(err)
		}
		out = append(out, s)
	}
	return out
}

func is(t *testing.T, what string, err, want error) {
	t.Helper()
	if want == nil {
		if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		return
	}
	if !errors.Is(err, want) {
		t.Fatalf("%s: %v, want %v", what, err, want)
	}
}

func equal(t *testing.T, what string, got, want []string) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("%s: %v, want %v", what, got, want)
	}
	for i := range got {
		if got[i] != want[i] {
			t.Fatalf("%s: %v, want %v", what, got, want)
		}
	}
}

// #1578: revisions are kept in sequence, an exact retry is a duplicate, a
// changed meaning under the same id or revision conflicts, an older
// revision is stale, a withdrawal is terminal, and the create row never
// changes.
func TestLifecycle_ReviseReplayStaleAndWithdraw(t *testing.T) {
	f := newFx(t)
	ctx := context.Background()
	a := f.asset(800, 600, true)
	f.share(a, "annotate", "", nil)
	create := f.envelope(f.actor(), a, member(canvas(a), "", "first text"))
	created, err := f.svc.Apply(ctx, f.peer, create)
	is(t, "create", err, nil)
	before := f.rows(a)

	r3 := f.change(create, f.actor(), federation.AnnotationChangeRevise, 3, member(canvas(a), "xywh=0,0,800,600", "third text"))
	got, err := f.svc.Apply(ctx, f.peer, r3)
	is(t, "revision 3", err, nil)
	if got.ID != created.ID || got.Duplicate {
		t.Fatalf("revision 3 answered %+v, want the create's id %s", got, created.ID)
	}
	got, err = f.svc.Apply(ctx, f.peer, r3)
	is(t, "the exact retry", err, nil)
	if !got.Duplicate {
		t.Fatal("the exact retry was not a duplicate")
	}
	changed := *r3
	changed.Extra = map[string]json.RawMessage{}
	for k, v := range r3.Extra {
		changed.Extra[k] = v
	}
	changed.Extra[federation.MemberArchivalAnnotation], _ = json.Marshal(member(canvas(a), "", "another meaning"))
	_, err = f.svc.Apply(ctx, f.peer, &changed)
	is(t, "the same id with another meaning", err, annotations.ErrConflict)
	_, err = f.svc.Apply(ctx, f.peer, f.change(create, f.actor(), federation.AnnotationChangeRevise, 3, member(canvas(a), "", "x")))
	is(t, "revision 3 again under another id", err, annotations.ErrConflict)
	_, err = f.svc.Apply(ctx, f.peer, f.change(create, f.actor(), federation.AnnotationChangeRevise, 2, member(canvas(a), "", "older")))
	is(t, "revision 2 after 3 (stale)", err, annotations.ErrStale)
	if st, _ := f.svc.ApplyAnnotation(ctx, f.peer, f.change(create, f.actor(), federation.AnnotationChangeRevise, 2, member(canvas(a), "", "older"))); st != federation.InboxStatusReplay {
		t.Fatalf("a stale revision is recorded as %q, want replay", st)
	}
	_, err = f.svc.Apply(ctx, f.peer, f.change(create, f.actor(), federation.AnnotationChangeRevise, 4, member(canvas(a), "xywh=0,0,801,1", "too wide")))
	is(t, "a revision past the canvas", err, annotations.ErrInvalid)

	w := f.change(create, f.actor(), federation.AnnotationChangeWithdraw, 5, nil)
	_, err = f.svc.Apply(ctx, f.peer, w)
	is(t, "the withdrawal", err, nil)
	got, err = f.svc.Apply(ctx, f.peer, w)
	is(t, "the exact withdrawal again", err, nil)
	if !got.Duplicate {
		t.Fatal("the exact withdrawal retry was not a duplicate")
	}
	_, err = f.svc.Apply(ctx, f.peer, f.change(create, f.actor(), federation.AnnotationChangeRevise, 6, member(canvas(a), "", "revived?")))
	is(t, "a revision after the withdrawal", err, annotations.ErrWithdrawn)
	if st, _ := f.svc.ApplyAnnotation(ctx, f.peer, f.change(create, f.actor(), federation.AnnotationChangeRevise, 7, member(canvas(a), "", "x"))); st != federation.InboxStatusUnknownObject {
		t.Fatalf("a revision of a withdrawn annotation is recorded as %q, want unknown_object", st)
	}
	_, err = f.svc.Apply(ctx, f.peer, f.change(create, f.actor(), federation.AnnotationChangeWithdraw, 8, nil))
	is(t, "a second withdrawal", err, annotations.ErrWithdrawn)
	got, err = f.svc.Apply(ctx, f.peer, create)
	is(t, "the create again", err, nil)
	if !got.Duplicate {
		t.Fatal("the create replayed after its withdrawal was not a duplicate")
	}
	equal(t, "the ledger", f.ledger(a), []string{"revise 3 true", "withdraw 5 false"})
	after := f.rows(a)
	if len(after) != 1 || after[0].body != before[0].body || string(after[0].annotation) != string(before[0].annotation) {
		t.Fatalf("the create row changed: %+v", after)
	}
	if _, err := f.pool.Exec(ctx, `UPDATE federation_asset_annotation_changes SET revision = revision WHERE asset_id = $1`, a); err == nil {
		t.Fatal("the ledger accepted an UPDATE")
	}
}

// #1578: an annotation is named by its peer, author and create id. Another
// actor of the same peer can neither revise nor withdraw it, nor reserve its
// id; a change naming another asset or other media is invalid; a revision of
// an unseen create creates nothing (it waits for the create:
// TestLifecycle_ARevisionBeforeItsCreateIsRetried).
func TestLifecycle_IdentityIsPeerAuthorAndCreate(t *testing.T) {
	f := newFx(t)
	ctx := context.Background()
	a := f.asset(800, 600, true)
	b := f.asset(800, 600, true)
	f.share(a, "annotate", "", nil)
	f.share(b, "annotate", "", nil)
	create := f.envelope(f.actor(), a, member(canvas(a), "", "mine"))
	_, err := f.svc.Apply(ctx, f.peer, create)
	is(t, "create", err, nil)
	other := f.peerAt + "/users/other"

	_, err = f.svc.Apply(ctx, f.peer, f.change(create, other, federation.AnnotationChangeRevise, 2, member(canvas(a), "", "not yours")))
	is(t, "another actor's revision", err, annotations.ErrUnknownTarget)
	_, err = f.svc.Apply(ctx, f.peer, f.change(create, other, federation.AnnotationChangeWithdraw, 2, nil))
	is(t, "another actor's withdrawal", err, annotations.ErrUnshared)

	onB := f.change(create, f.actor(), federation.AnnotationChangeRevise, 2, member(canvas(b), "", "moved"))
	onB.Object = origin + "/assets/" + b.String()
	setMedia(onB, f.media(b))
	_, err = f.svc.Apply(ctx, f.peer, onB)
	is(t, "a revision naming another asset", err, annotations.ErrInvalid)
	wrongMedia := f.change(create, f.actor(), federation.AnnotationChangeWithdraw, 2, nil)
	setMedia(wrongMedia, map[string]any{"version": create.Object + "/versions/1", "contentUri": "cas://" + strings.Repeat("cd", 32)})
	_, err = f.svc.Apply(ctx, f.peer, wrongMedia)
	is(t, "a withdrawal naming other media", err, annotations.ErrInvalid)

	unseen := f.envelope(f.actor(), a, member(canvas(a), "", "never sent"))
	_, err = f.svc.Apply(ctx, f.peer, f.change(unseen, f.actor(), federation.AnnotationChangeRevise, 2, member(canvas(a), "", "x")))
	is(t, "a revision of an unseen create", err, annotations.ErrCreatePending)
	equal(t, "nothing kept", f.ledger(a), nil)
	if n := len(f.rows(a)); n != 1 {
		t.Fatalf("%d creates kept, want 1", n)
	}
}

// #1578: a revision needs what a create needs now (a live share at
// annotate scope, the asset's current media); a withdrawal of a known own
// annotation does not: it is applied after the share ended or the media
// moved, but not from a disabled peer or one without archival-1.
func TestLifecycle_RevisionNeedsAuthorityWithdrawalDoesNot(t *testing.T) {
	f := newFx(t)
	ctx := context.Background()

	// The share revoked.
	a := f.asset(800, 600, true)
	share := f.share(a, "annotate", "", nil)
	create := f.envelope(f.actor(), a, member(canvas(a), "", "x"))
	_, err := f.svc.Apply(ctx, f.peer, create)
	is(t, "create", err, nil)
	f.exec(`UPDATE federation_shares SET revoked_at = now() WHERE id = $1`, share)
	_, err = f.svc.Apply(ctx, f.peer, f.change(create, f.actor(), federation.AnnotationChangeRevise, 2, member(canvas(a), "", "y")))
	is(t, "a revision after the share ended", err, annotations.ErrUnshared)
	_, err = f.svc.Apply(ctx, f.peer, f.change(create, f.actor(), federation.AnnotationChangeWithdraw, 3, nil))
	is(t, "a withdrawal after the share ended", err, nil)

	// An expired share.
	e := f.asset(800, 600, true)
	past := time.Now().Add(-time.Minute)
	future := time.Now().Add(time.Hour)
	f.share(e, "annotate", "", &future)
	ec := f.envelope(f.actor(), e, member(canvas(e), "", "x"))
	_, err = f.svc.Apply(ctx, f.peer, ec)
	is(t, "create under an expiring share", err, nil)
	f.exec(`UPDATE federation_shares SET expires_at = $2 WHERE object_id = $1`, e, past)
	_, err = f.svc.Apply(ctx, f.peer, f.change(ec, f.actor(), federation.AnnotationChangeRevise, 2, member(canvas(e), "", "y")))
	is(t, "a revision after the share expired", err, annotations.ErrUnshared)
	_, err = f.svc.Apply(ctx, f.peer, f.change(ec, f.actor(), federation.AnnotationChangeWithdraw, 3, nil))
	is(t, "a withdrawal after the share expired", err, nil)

	// The media moved to a new version of the same bytes.
	m := f.asset(800, 600, true)
	f.share(m, "annotate", "", nil)
	mc := f.envelope(f.actor(), m, member(canvas(m), "", "x"))
	_, err = f.svc.Apply(ctx, f.peer, mc)
	is(t, "create", err, nil)
	var hash string
	if err := f.pool.QueryRow(ctx, `SELECT file_hash FROM assets WHERE id = $1`, m).Scan(&hash); err != nil {
		t.Fatal(err)
	}
	f.replaceWith(m, hash)
	_, err = f.svc.Apply(ctx, f.peer, f.change(mc, f.actor(), federation.AnnotationChangeRevise, 2, member(canvas(m), "", "y")))
	is(t, "a revision of earlier media", err, annotations.ErrInvalid)
	_, err = f.svc.Apply(ctx, f.peer, f.change(mc, f.actor(), federation.AnnotationChangeWithdraw, 3, nil))
	is(t, "a withdrawal after the media moved", err, nil)

	// The peer: disabled, then without archival-1.
	p := f.asset(800, 600, true)
	f.share(p, "annotate", "", nil)
	pc := f.envelope(f.actor(), p, member(canvas(p), "", "x"))
	_, err = f.svc.Apply(ctx, f.peer, pc)
	is(t, "create", err, nil)
	f.exec(`UPDATE federation_peers SET enabled = FALSE WHERE id = $1`, f.peer)
	_, err = f.svc.Apply(ctx, f.peer, f.change(pc, f.actor(), federation.AnnotationChangeWithdraw, 2, nil))
	is(t, "a withdrawal from a disabled peer", err, annotations.ErrUnshared)
	f.exec(`UPDATE federation_peers SET enabled = TRUE, capabilities = '[]'::jsonb WHERE id = $1`, f.peer)
	_, err = f.svc.Apply(ctx, f.peer, f.change(pc, f.actor(), federation.AnnotationChangeWithdraw, 2, nil))
	is(t, "a withdrawal from a peer without archival-1", err, annotations.ErrProfile)
	f.exec(`UPDATE federation_peers SET capabilities = '["archival-1"]'::jsonb WHERE id = $1`, f.peer)
	equal(t, "kept", f.ledger(p), nil)
}

// #1578: a withdrawal before its create is kept as a marker only when the
// author could annotate now with that exact media and the id is not another
// actor's; a later matching create is kept (history) but stays withdrawn,
// and no revision revives it.
func TestLifecycle_EarlyWithdrawal(t *testing.T) {
	f := newFx(t)
	ctx := context.Background()
	a := f.asset(800, 600, true)
	f.share(a, "annotate", "", nil)
	create := f.envelope(f.actor(), a, member(canvas(a), "", "arrives late"))
	_, err := f.svc.Apply(ctx, f.peer, f.change(create, f.actor(), federation.AnnotationChangeWithdraw, 2, nil))
	is(t, "an early withdrawal", err, nil)
	equal(t, "the marker", f.ledger(a), []string{"withdraw 2 false"})
	got, err := f.svc.Apply(ctx, f.peer, create)
	is(t, "the late create", err, nil)
	if got.Duplicate || got.ID == uuid.Nil {
		t.Fatalf("the late create answered %+v", got)
	}
	_, err = f.svc.Apply(ctx, f.peer, f.change(create, f.actor(), federation.AnnotationChangeRevise, 3, member(canvas(a), "", "revived?")))
	is(t, "a revision after the early withdrawal", err, annotations.ErrWithdrawn)

	// No share now: no marker.
	n := f.asset(800, 600, true)
	nc := f.envelope(f.actor(), n, member(canvas(n), "", "x"))
	_, err = f.svc.Apply(ctx, f.peer, f.change(nc, f.actor(), federation.AnnotationChangeWithdraw, 2, nil))
	is(t, "an early withdrawal with no share", err, annotations.ErrUnshared)
	// Media that is not the asset's current media: no marker.
	s := f.asset(800, 600, true)
	f.share(s, "annotate", "", nil)
	sc := f.envelope(f.actor(), s, member(canvas(s), "", "x"))
	setMedia(sc, map[string]any{"version": sc.Object + "/versions/9", "contentUri": "cas://" + strings.Repeat("ab", 32)})
	_, err = f.svc.Apply(ctx, f.peer, f.change(sc, f.actor(), federation.AnnotationChangeWithdraw, 2, nil))
	is(t, "an early withdrawal of other media", err, annotations.ErrInvalid)
	// Another actor's id is not reserved.
	o := f.asset(800, 600, true)
	f.share(o, "annotate", "", nil)
	oc := f.envelope(f.actor(), o, member(canvas(o), "", "x"))
	_, err = f.svc.Apply(ctx, f.peer, oc)
	is(t, "create", err, nil)
	_, err = f.svc.Apply(ctx, f.peer, f.change(oc, f.peerAt+"/users/other", federation.AnnotationChangeWithdraw, 2, nil))
	is(t, "another actor's early withdrawal of a kept id", err, annotations.ErrUnshared)
	equal(t, "nothing kept for them", f.ledger(n), nil)
	equal(t, "nothing kept for other media", f.ledger(s), nil)
	equal(t, "nothing kept for another actor", f.ledger(o), nil)
}

// #1578: the sequence orders withdrawals too. After revision 5 is applied,
// a late withdrawal at the unused revision 3 is stale (replay) and the
// revised body stays current; a withdrawal at 6 is terminal, and no delayed
// revision, lower or higher, revives it. An exact retry is still a
// duplicate before any ordering check.
func TestLifecycle_TheSequenceOrdersWithdrawals(t *testing.T) {
	f := newFx(t)
	ctx := context.Background()
	a := f.asset(800, 600, true)
	f.share(a, "annotate", "", nil)
	create := f.envelope(f.actor(), a, member(canvas(a), "", "first"))
	_, err := f.svc.Apply(ctx, f.peer, create)
	is(t, "create", err, nil)
	r5 := f.change(create, f.actor(), federation.AnnotationChangeRevise, 5, member(canvas(a), "", "five"))
	_, err = f.svc.Apply(ctx, f.peer, r5)
	is(t, "revision 5", err, nil)

	late := f.change(create, f.actor(), federation.AnnotationChangeWithdraw, 3, nil)
	_, err = f.svc.Apply(ctx, f.peer, late)
	is(t, "a late withdrawal at revision 3", err, annotations.ErrStale)
	if st, _ := f.svc.ApplyAnnotation(ctx, f.peer, late); st != federation.InboxStatusReplay {
		t.Fatalf("a stale withdrawal is recorded as %q, want replay", st)
	}
	var current string
	if err := f.pool.QueryRow(ctx, `SELECT body_value FROM federation_asset_annotation_changes
		WHERE asset_id = $1 AND operation = 'revise' ORDER BY revision DESC LIMIT 1`, a).Scan(&current); err != nil || current != "five" {
		t.Fatalf("the current body after the stale withdrawal: %q (%v)", current, err)
	}
	equal(t, "after the stale withdrawal", f.ledger(a), []string{"revise 5 true"})
	got, err := f.svc.Apply(ctx, f.peer, r5)
	is(t, "revision 5 again", err, nil)
	if !got.Duplicate {
		t.Fatal("the exact retry of revision 5 was not a duplicate")
	}

	_, err = f.svc.Apply(ctx, f.peer, f.change(create, f.actor(), federation.AnnotationChangeWithdraw, 6, nil))
	is(t, "a withdrawal at revision 6", err, nil)
	for _, rev := range []int64{4, 7} {
		_, err = f.svc.Apply(ctx, f.peer, f.change(create, f.actor(), federation.AnnotationChangeRevise, rev, member(canvas(a), "", "revived?")))
		is(t, "a delayed revision after the withdrawal", err, annotations.ErrWithdrawn)
	}
	equal(t, "the ledger", f.ledger(a), []string{"revise 5 true", "withdraw 6 false"})
}

// #1578: an early withdrawal is bound to the media it names. A valid marker
// for create X on version 1, at revision 5, does not touch the actual create
// X that arrives after the asset moved to version 2: it is kept and not
// hidden, its revisions 2 and 5 (the marker's own number) are neither stale
// nor taken, and its own withdrawal at 6 is applied and terminal.
func TestLifecycle_AnEarlyMarkerOnOtherMediaIsAnotherBinding(t *testing.T) {
	f := newFx(t)
	ctx := context.Background()
	a := f.asset(800, 600, true)
	f.share(a, "annotate", "", nil)
	x := f.envelope(f.actor(), a, member(canvas(a), "", "on version 2"))
	var v1 uuid.UUID
	if err := f.pool.QueryRow(ctx, `SELECT current_version_id FROM assets WHERE id = $1`, a).Scan(&v1); err != nil {
		t.Fatal(err)
	}
	_, err := f.svc.Apply(ctx, f.peer, f.change(x, f.actor(), federation.AnnotationChangeWithdraw, 5, nil))
	is(t, "the early withdrawal on version 1", err, nil)
	v2 := f.replaceWith(a, strings.Repeat("e1", 32))
	setMedia(x, f.media(a))
	got, err := f.svc.Apply(ctx, f.peer, x)
	is(t, "the actual create on version 2", err, nil)
	if got.Duplicate || got.ID == uuid.Nil {
		t.Fatalf("the actual create answered %+v", got)
	}
	// What the view applies to that create (annotation_pages.go: the
	// withdrawal and revision rows of its exact binding).
	view := func() (withdrawn bool, latest string) {
		t.Helper()
		if err := f.pool.QueryRow(ctx, `SELECT
		        EXISTS (SELECT 1 FROM federation_asset_annotation_changes w
		                 WHERE w.peer_id = a.peer_id AND w.actor_uri = a.actor_uri AND w.create_activity_uri = a.activity_uri
		                   AND w.asset_id = a.asset_id AND w.canvas_uri = a.canvas_uri AND w.asset_file_hash = a.asset_file_hash
		                   AND w.asset_version_id = a.asset_version_id AND w.operation = 'withdraw'),
		        COALESCE((SELECT c.body_value FROM federation_asset_annotation_changes c
		                   WHERE c.peer_id = a.peer_id AND c.actor_uri = a.actor_uri AND c.create_activity_uri = a.activity_uri
		                     AND c.asset_id = a.asset_id AND c.canvas_uri = a.canvas_uri AND c.asset_file_hash = a.asset_file_hash
		                     AND c.asset_version_id = a.asset_version_id AND c.operation = 'revise' ORDER BY c.revision DESC LIMIT 1), a.body_value)
		   FROM federation_asset_annotations a WHERE a.id = $1`, got.ID).Scan(&withdrawn, &latest); err != nil {
			t.Fatal(err)
		}
		return withdrawn, latest
	}
	if w, body := view(); w || body != "on version 2" {
		t.Fatalf("the marker on version 1 hides or changes the actual create: withdrawn %v, %q", w, body)
	}
	_, err = f.svc.Apply(ctx, f.peer, f.change(x, f.actor(), federation.AnnotationChangeRevise, 2, member(canvas(a), "", "revision two")))
	is(t, "revision 2 below the marker's 5", err, nil)
	_, err = f.svc.Apply(ctx, f.peer, f.change(x, f.actor(), federation.AnnotationChangeRevise, 5, member(canvas(a), "", "revision five")))
	is(t, "revision 5, the marker's number", err, nil)
	if w, body := view(); w || body != "revision five" {
		t.Fatalf("after revision 5: withdrawn %v, %q", w, body)
	}
	_, err = f.svc.Apply(ctx, f.peer, f.change(x, f.actor(), federation.AnnotationChangeRevise, 4, member(canvas(a), "", "older")))
	is(t, "revision 4 after 5 on the actual binding", err, annotations.ErrStale)
	_, err = f.svc.Apply(ctx, f.peer, f.change(x, f.actor(), federation.AnnotationChangeWithdraw, 6, nil))
	is(t, "the actual create's own withdrawal", err, nil)
	if w, _ := view(); !w {
		t.Fatal("the actual create's own withdrawal does not hide it")
	}
	_, err = f.svc.Apply(ctx, f.peer, f.change(x, f.actor(), federation.AnnotationChangeRevise, 7, member(canvas(a), "", "revived?")))
	is(t, "a revision after the withdrawal", err, annotations.ErrWithdrawn)
	var perVersion []string
	rs, err := f.pool.Query(ctx, `SELECT CASE asset_version_id WHEN $2 THEN 'v1' WHEN $3 THEN 'v2' ELSE 'other' END || ' ' || operation || ' ' || revision
		FROM federation_asset_annotation_changes WHERE asset_id = $1 ORDER BY received_at, revision`, a, v1, v2)
	if err != nil {
		t.Fatal(err)
	}
	for rs.Next() {
		var s string
		_ = rs.Scan(&s)
		perVersion = append(perVersion, s)
	}
	rs.Close()
	equal(t, "the ledger by binding", perVersion, []string{"v1 withdraw 5", "v2 revise 2", "v2 revise 5", "v2 withdraw 6"})
}

// #1578: a revision received before its create (the sender waited for the
// create's admission, not its application) is checked as far as it can be
// and then left to the inbox's bounded retry: ErrCreatePending, no inbox
// status, nothing written. What its create would fail now, another actor's
// create id, other media and a withdrawal kept on its binding still refuse
// it for good. Once the create is kept, the same envelope applies.
func TestLifecycle_ARevisionBeforeItsCreateIsRetried(t *testing.T) {
	f := newFx(t)
	ctx := context.Background()
	a := f.asset(800, 600, true)
	f.share(a, "annotate", "", nil)
	create := f.envelope(f.actor(), a, member(canvas(a), "", "the create"))
	early := f.change(create, f.actor(), federation.AnnotationChangeRevise, 2, member(canvas(a), "xywh=0,0,800,600", "revision two"))

	_, err := f.svc.Apply(ctx, f.peer, early)
	is(t, "a revision before its create", err, annotations.ErrCreatePending)
	if status, err := f.svc.ApplyAnnotation(ctx, f.peer, early); status != "" || !errors.Is(err, annotations.ErrCreatePending) {
		t.Fatalf("the receiver answers %q %v, want no status (the inbox retries)", status, err)
	}
	equal(t, "nothing kept for it", f.ledger(a), nil)
	if n := len(f.rows(a)); n != 0 {
		t.Fatalf("%d creates kept, want none", n)
	}

	// What stays terminal before the create.
	outside := f.change(create, f.actor(), federation.AnnotationChangeRevise, 3, member(canvas(a), "xywh=1,0,800,600", "outside"))
	_, err = f.svc.Apply(ctx, f.peer, outside)
	is(t, "a region outside the canvas", err, annotations.ErrInvalid)
	wrongMedia := f.change(create, f.actor(), federation.AnnotationChangeRevise, 3, member(canvas(a), "", "other media"))
	setMedia(wrongMedia, map[string]any{"version": create.Object + "/versions/1", "contentUri": "cas://" + strings.Repeat("cd", 32)})
	_, err = f.svc.Apply(ctx, f.peer, wrongMedia)
	is(t, "other media", err, annotations.ErrInvalid)
	b := f.asset(800, 600, true)
	unshared := f.envelope(f.actor(), b, member(canvas(b), "", "no share"))
	_, err = f.svc.Apply(ctx, f.peer, f.change(unshared, f.actor(), federation.AnnotationChangeRevise, 2, member(canvas(b), "", "x")))
	is(t, "no live share", err, annotations.ErrUnshared)
	theirs := f.envelope(f.peerAt+"/users/other", a, member(canvas(a), "", "another actor's"))
	_, err = f.svc.Apply(ctx, f.peer, theirs)
	is(t, "another actor's create", err, nil)
	_, err = f.svc.Apply(ctx, f.peer, f.change(theirs, f.actor(), federation.AnnotationChangeRevise, 2, member(canvas(a), "", "not mine")))
	is(t, "a revision naming another actor's create id", err, annotations.ErrUnknownTarget)
	marked := f.envelope(f.actor(), a, member(canvas(a), "", "withdrawn early"))
	_, err = f.svc.Apply(ctx, f.peer, f.change(marked, f.actor(), federation.AnnotationChangeWithdraw, 2, nil))
	is(t, "an early withdrawal", err, nil)
	_, err = f.svc.Apply(ctx, f.peer, f.change(marked, f.actor(), federation.AnnotationChangeRevise, 3, member(canvas(a), "", "after the marker")))
	is(t, "a revision of a create withdrawn early", err, annotations.ErrWithdrawn)

	// The create arrives; the retried revision applies, once.
	got, err := f.svc.Apply(ctx, f.peer, create)
	is(t, "the create", err, nil)
	_, err = f.svc.Apply(ctx, f.peer, early)
	is(t, "the retried revision", err, nil)
	again, err := f.svc.Apply(ctx, f.peer, early)
	is(t, "the same revision again", err, nil)
	if !again.Duplicate {
		t.Fatalf("the same revision again answered %+v, want a duplicate", again)
	}
	var body string
	var w *int32
	if err := f.pool.QueryRow(ctx, `SELECT body_value, region_w FROM federation_asset_annotation_changes
		 WHERE create_activity_uri = $1 AND operation = 'revise' AND revision = 2`, create.ID).Scan(&body, &w); err != nil {
		t.Fatal(err)
	}
	if body != "revision two" || w == nil || *w != 800 || got.ID == uuid.Nil {
		t.Fatalf("kept %q width %v for create %v", body, w, got.ID)
	}
}
