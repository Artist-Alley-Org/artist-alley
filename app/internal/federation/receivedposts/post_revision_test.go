// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

package receivedposts_test

import (
	"context"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/auth"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/receivedposts"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/openapi"
)

// revisionBase is the signed time every revision in these tests is
// published relative to.
var revisionBase = time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)

// activityURI is an activity id of the fixture's peer whose uuid ends in
// suffix (twelve hex digits), so two ids compare byte by byte as chosen.
func (f *convFx) activityURI(suffix string) string {
	return f.origin + "/activities/00000000-0000-4000-8000-" + suffix
}

// revision is an Update of post carrying aa:post (§16.8), signed by
// author and naming it, under audience, published at, with title.
func (f *convFx) revision(id, audience, post, author string, at time.Time, title string) *federation.Envelope {
	f.t.Helper()
	snap, err := json.Marshal(map[string]any{"id": post, "attributedTo": author, "published": "2026-12-08T09:00:00Z",
		"updated": at.UTC().Format(time.RFC3339Nano), "title": title, "description": "Lighting pass.",
		"sensitivity": "public", "commentsEnabled": true})
	if err != nil {
		f.t.Fatal(err)
	}
	aud, _ := json.Marshal(audience)
	if id == "" {
		id = f.origin + "/activities/" + uuid.NewString()
	}
	return &federation.Envelope{Context: federation.ContextV1, Type: federation.ActivityUpdate, ID: id,
		Actor: author, Published: at, Object: post,
		Extra: map[string]json.RawMessage{federation.MemberPost: snap, federation.MemberAudience: aud}}
}

func (f *convFx) alice() string { return f.origin + "/users/alice" }

// revise applies env and returns the decision.
func (f *convFx) revise(env *federation.Envelope) (applied bool, refusedWith federation.InboxStatus, wait string) {
	f.t.Helper()
	dec, err := f.svc.ApplyPostRevision(context.Background(), f.peerID, env)
	if err != nil {
		f.t.Fatalf("revision %s: %v", env.ID, err)
	}
	return dec.Applied, dec.Refused, dec.Wait
}

// shown is grant's received post as stored: its id, title, author and the
// version it shows ("" before 00119's columns are set).
func (f *convFx) shown(grant string) (id uuid.UUID, title, author, version string) {
	f.t.Helper()
	var v *string
	if err := f.pool.QueryRow(context.Background(), `SELECT id, title, author_actor_uri, version_activity_uri
		 FROM federation_received_posts WHERE peer_id = $1 AND grant_activity_uri = $2`, f.peerID, grant).Scan(&id, &title, &author, &v); err != nil {
		f.t.Fatalf("received post of %s: %v", grant, err)
	}
	if v != nil {
		version = *v
	}
	return id, title, author, version
}

// peerState is everything stored for the fixture's peer that a revision
// must not touch beyond its own record, and the local posts and comments,
// as one comparable text.
func (f *convFx) peerState() string {
	f.t.Helper()
	var s string
	if err := f.pool.QueryRow(context.Background(), `SELECT jsonb_build_object(
		  'posts', (SELECT COALESCE(jsonb_agg(to_jsonb(p) ORDER BY p.grant_activity_uri), '[]') FROM federation_received_posts p WHERE p.peer_id = $1),
		  'comments', (SELECT COALESCE(jsonb_agg(to_jsonb(c) ORDER BY c.activity_uri), '[]') FROM federation_received_post_comments c WHERE c.peer_id = $1),
		  'grants', (SELECT COALESCE(jsonb_agg(to_jsonb(g) ORDER BY g.grant_activity_uri), '[]') FROM federation_inbound_grants g WHERE g.peer_id = $1),
		  'local_posts', (SELECT COUNT(*) FROM posts),
		  'local_comments', (SELECT COUNT(*) FROM comments))::text`, f.peerID).Scan(&s); err != nil {
		f.t.Fatalf("peer state: %v", err)
	}
	return s
}

func (f *convFx) newPost() string { return f.origin + "/posts/" + uuid.NewString() }

// grantOf adds an applied grant of post to the fixture's peer: live,
// peer-wide, at scope, with no received post.
func (f *convFx) grantOf(post, scope string) string {
	f.t.Helper()
	g := f.origin + "/activities/" + uuid.NewString()
	f.exec(`INSERT INTO federation_inbound_grants (peer_id, grant_activity_uri, grantor_actor_uri, object_kind, object_uri, scope, state)
		 VALUES ($1, $2, $3, 'post', $4, $5, 'live')`, f.peerID, g, f.alice(), post, scope)
	return g
}

// detail is the received-post read of id by caller: the status and the
// title it shows.
func (f *convFx) detail(caller int64, id uuid.UUID) (int, string) {
	f.t.Helper()
	h := &receivedposts.Handler{Service: f.svc}
	ctx := auth.WithIdentity(context.Background(), &auth.Identity{UserRef: caller})
	resp, err := h.GetReceivedPost(ctx, openapi.GetReceivedPostRequestObject{Id: id})
	if err != nil {
		f.t.Fatal(err)
	}
	w := httptest.NewRecorder()
	if err := resp.VisitGetReceivedPostResponse(w); err != nil {
		f.t.Fatal(err)
	}
	var out struct {
		Post struct {
			Title string `json:"title"`
		} `json:"post"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &out)
	return w.Code, out.Post.Title
}

// Revisions apply to the grant's own record in place, in the signed
// (published, id) order to the nanosecond, whatever order they arrive in.
// An older, equal or repeated one changes nothing; the record keeps its id;
// the conversation, a retracted comment included, is untouched; and the
// read shows the latest revision.
func TestApplyPostRevision_SignedOrderInPlace(t *testing.T) {
	f := newConvFx(t, "NULL")
	caller := f.commenter()
	id, _, _, version := f.shown(f.grant)
	if version != "" {
		t.Fatalf("a fixture record stored without a version shows %q", version)
	}
	kept, _ := f.created()
	gone, actor := f.created()
	if ok, _, _ := f.apply(f.followUp(gone.ID, actor, f.grant, "", time.Now().UTC())); !ok {
		t.Fatal("retraction did not apply")
	}
	comments := func() string {
		var s string
		if err := f.pool.QueryRow(context.Background(), `SELECT jsonb_agg(to_jsonb(c) ORDER BY c.activity_uri)::text
			 FROM federation_received_post_comments c WHERE c.peer_id = $1`, f.peerID).Scan(&s); err != nil {
			t.Fatal(err)
		}
		return s
	}
	before := comments()

	step := func(what string, env *federation.Envelope, wantTitle string) {
		t.Helper()
		if ok, refused, wait := f.revise(env); !ok {
			t.Fatalf("%s: not applied (%s %s)", what, refused, wait)
		}
		gotID, title, author, _ := f.shown(f.grant)
		if gotID != id || title != wantTitle || author != f.alice() {
			t.Fatalf("%s: record %s %q by %s; want %s %q by %s", what, gotID, title, author, id, wantTitle, f.alice())
		}
		if code, read := f.detail(caller, id); code != http.StatusOK || read != wantTitle {
			t.Fatalf("%s: read %d %q; want 200 %q", what, code, read, wantTitle)
		}
	}
	// A record stored before 00119 with no readable bootstrap delivery
	// sorts before every signed version.
	step("first revision", f.revision("", f.grant, f.post, f.alice(), revisionBase.Add(time.Second), "r1"), "r1")
	r3 := f.revision("", f.grant, f.post, f.alice(), revisionBase.Add(3*time.Second), "r3")
	step("newer revision", r3, "r3")
	step("older revision after a newer one", f.revision("", f.grant, f.post, f.alice(), revisionBase.Add(2*time.Second), "r2"), "r3")
	step("replay", r3, "r3")
	// Equal time: the greater id byte by byte, in either arrival order.
	at := revisionBase.Add(4 * time.Second)
	step("tie, greater id first", f.revision(f.activityURI("00000000000b"), f.grant, f.post, f.alice(), at, "tie-b"), "tie-b")
	step("tie, smaller id after", f.revision(f.activityURI("00000000000a"), f.grant, f.post, f.alice(), at, "tie-a"), "tie-b")
	// Nanoseconds decide before the id.
	ns := revisionBase.Add(5 * time.Second)
	step("nanosecond 2", f.revision(f.activityURI("000000000001"), f.grant, f.post, f.alice(), ns.Add(2), "ns-2"), "ns-2")
	step("nanosecond 1, greater id", f.revision(f.activityURI("ffffffffffff"), f.grant, f.post, f.alice(), ns.Add(1), "ns-1"), "ns-2")
	step("nanosecond 3", f.revision(f.activityURI("000000000000"), f.grant, f.post, f.alice(), ns.Add(3), "ns-3"), "ns-3")
	_, _, _, version = f.shown(f.grant)
	if version != f.activityURI("000000000000") {
		t.Fatalf("the record shows version %q", version)
	}
	if after := comments(); after != before {
		t.Fatalf("a revision changed the conversation\nbefore %s\nafter  %s", before, after)
	}
	if c, deleted, _ := f.row(gone.ID); c != "" || !deleted {
		t.Fatal("a revision brought a retracted comment back")
	}
	if _, deleted, _ := f.row(kept.ID); deleted {
		t.Fatal("a revision retracted a comment")
	}
}

// A record stored before 00119 is ordered by its bootstrap aa:Share's
// signed (published, id), read from that aa:Share's stored delivery and
// never written back.
func TestApplyPostRevision_OlderRecordOrderedByItsBootstrap(t *testing.T) {
	f := newConvFx(t, "NULL")
	at := revisionBase.Add(10*time.Second + 500)
	share, err := json.Marshal(map[string]any{"@context": federation.ContextV1, "type": "aa:Share", "id": f.grant,
		"actor": f.alice(), "published": at.Format(time.RFC3339Nano), "object": f.post})
	if err != nil {
		t.Fatal(err)
	}
	f.exec(`INSERT INTO federation_inbox (activity_uri, peer_id, actor_uri, activity_type, envelope_json, http_sig_key, status)
		 VALUES ($1, $2, $3, 'aa:Share', $4, 'k', 'processed')`, f.grant, f.peerID, f.alice(), share)
	for _, c := range []struct {
		what string
		env  *federation.Envelope
		want string
	}{
		{"a nanosecond before the bootstrap", f.revision("", f.grant, f.post, f.alice(), at.Add(-1), "early"), "Harbour"},
		// Same time: the bootstrap's id is the grant's, a random uuid; an
		// id of all zeros sorts before it.
		{"its time, a smaller id", f.revision(f.activityURI("000000000000"), f.grant, f.post, f.alice(), at, "tie"), "Harbour"},
		{"a nanosecond after the bootstrap", f.revision("", f.grant, f.post, f.alice(), at.Add(1), "late"), "late"},
	} {
		if ok, refused, _ := f.revise(c.env); !ok {
			t.Fatalf("%s: refused %s", c.what, refused)
		}
		if _, title, _, _ := f.shown(f.grant); title != c.want {
			t.Fatalf("%s: shows %q; want %q", c.what, title, c.want)
		}
	}
}

// A revision establishes the first snapshot of an older live grant that
// has none, at view scope, under that grant only: no other grant's record,
// local post or comment changes, and a later revision revises it in
// place.
func TestApplyPostRevision_FirstSnapshotOfAnOlderGrant(t *testing.T) {
	f := newConvFx(t, "NULL")
	caller := f.commenter()
	other := f.origin + "/posts/" + uuid.NewString()
	older := f.grantOf(other, "view")
	before := f.peerState()
	if ok, refused, wait := f.revise(f.revision("", older, other, f.alice(), revisionBase, "first")); !ok {
		t.Fatalf("first snapshot: %s %s", refused, wait)
	}
	id, title, author, version := f.shown(older)
	if title != "first" || author != f.alice() || version == "" {
		t.Fatalf("established %q by %s at %q", title, author, version)
	}
	if code, read := f.detail(caller, id); code != http.StatusOK || read != "first" {
		t.Fatalf("read of the established snapshot: %d %q", code, read)
	}
	if code, read := f.detail(caller, f.receivedID()); code != http.StatusOK || read != "Harbour" {
		t.Fatalf("the fixture grant's record changed: %d %q", code, read)
	}
	if ok, _, _ := f.revise(f.revision("", older, other, f.alice(), revisionBase.Add(time.Second), "second")); !ok {
		t.Fatal("second revision refused")
	}
	if again, title, _, _ := f.shown(older); again != id || title != "second" {
		t.Fatalf("second revision: %s %q; want %s second", again, title, id)
	}
	// Apart from the new record, the peer's state is as before.
	f.exec(`DELETE FROM federation_received_posts WHERE peer_id = $1 AND grant_activity_uri = $2`, f.peerID, older)
	if after := f.peerState(); after != before {
		t.Fatalf("a revision changed more than its own grant's record\nbefore %s\nafter  %s", before, after)
	}
}

// Everything a revision must not apply under is refused, and changes
// nothing: no applied grant, an ended, expired, superseded, targeted or
// other-post grant, another author, and a peer no longer enabled or
// without the profile. A grant whose admitted aa:Share is still pending is
// waited for.
func TestApplyPostRevision_RefusalsChangeNothing(t *testing.T) {
	f := newConvFx(t, "NULL")
	other, endedPost, expiredPost, targetedPost := f.newPost(), f.newPost(), f.newPost(), f.newPost()
	ended := f.grantOf(endedPost, "comment")
	f.exec(`UPDATE federation_inbound_grants SET state = 'ended', end_reason = 'revoked', ended_at = now() WHERE peer_id = $1 AND grant_activity_uri = $2`, f.peerID, ended)
	expired := f.grantOf(expiredPost, "view")
	f.exec(`UPDATE federation_inbound_grants SET expires_at = now() - interval '1 second' WHERE peer_id = $1 AND grant_activity_uri = $2`, f.peerID, expired)
	targeted := f.grantOf(targetedPost, "view")
	f.exec(`UPDATE federation_inbound_grants SET target_user_uri = $3 WHERE peer_id = $1 AND grant_activity_uri = $2`, f.peerID, targeted, "https://local.example/users/bob")
	pending := f.origin + "/activities/" + uuid.NewString()
	f.exec(`INSERT INTO federation_inbox (activity_uri, peer_id, actor_uri, activity_type, envelope_json, http_sig_key, status)
		 VALUES ($1, $2, $3, 'aa:Share', '{}'::jsonb, 'k', 'pending')`, pending, f.peerID, f.alice())
	bob := f.origin + "/users/bob"
	before := f.peerState()
	for _, c := range []struct {
		what   string
		env    *federation.Envelope
		reason federation.InboxStatus
	}{
		{"no grant", f.revision("", f.origin+"/activities/"+uuid.NewString(), f.post, f.alice(), revisionBase, "x"), federation.InboxStatusAudienceRefused},
		{"ended grant", f.revision("", ended, endedPost, f.alice(), revisionBase, "x"), federation.InboxStatusAudienceRefused},
		{"expired grant", f.revision("", expired, expiredPost, f.alice(), revisionBase, "x"), federation.InboxStatusAudienceRefused},
		{"targeted grant", f.revision("", targeted, targetedPost, f.alice(), revisionBase, "x"), federation.InboxStatusAudienceRefused},
		{"another post", f.revision("", f.grant, other, f.alice(), revisionBase, "x"), federation.InboxStatusAudienceRefused},
		{"another author", f.revision("", f.grant, f.post, bob, revisionBase, "x"), federation.InboxStatusConversationInvalid},
	} {
		if ok, refused, wait := f.revise(c.env); ok || refused != c.reason || wait != "" {
			t.Errorf("%s: applied=%v refused=%q wait=%q; want %s", c.what, ok, refused, wait, c.reason)
		}
	}
	signer := f.revision("", f.grant, f.post, f.alice(), revisionBase, "x")
	signer.Actor = bob // signed by someone other than the author its snapshot names
	if _, refused, _ := f.revise(signer); refused != federation.InboxStatusConversationInvalid {
		t.Errorf("a revision signed by another actor: %q", refused)
	}
	if ok, refused, wait := f.revise(f.revision("", pending, f.post, f.alice(), revisionBase, "x")); ok || refused != "" || wait != "awaiting_grant" {
		t.Errorf("a pending admitted aa:Share: applied=%v refused=%q wait=%q; want awaiting_grant", ok, refused, wait)
	}
	// A superseded grant is ended; its successor has no record yet.
	next, _ := f.successor(f.grant, "comment", false)
	if _, refused, _ := f.revise(f.revision("", f.grant, f.post, f.alice(), revisionBase, "x")); refused != federation.InboxStatusAudienceRefused {
		t.Errorf("a superseded grant: %q", refused)
	}
	f.exec(`DELETE FROM federation_inbound_grants WHERE peer_id = $1 AND grant_activity_uri = $2`, f.peerID, next)
	f.exec(`UPDATE federation_inbound_grants SET state = 'live', end_reason = NULL, ended_at = NULL WHERE peer_id = $1 AND grant_activity_uri = $2`, f.peerID, f.grant)
	f.exec(`UPDATE federation_peers SET enabled = FALSE WHERE id = $1`, f.peerID)
	if _, refused, _ := f.revise(f.revision("", f.grant, f.post, f.alice(), revisionBase, "x")); refused != federation.InboxStatusPeerDisabled {
		t.Errorf("a disabled peer: %q", refused)
	}
	f.exec(`UPDATE federation_peers SET enabled = TRUE, capabilities = $2::jsonb WHERE id = $1`, f.peerID, `["`+federation.ProfileShareLifecycle1+`"]`)
	if _, refused, _ := f.revise(f.revision("", f.grant, f.post, f.alice(), revisionBase, "x")); refused != federation.InboxStatusProfileNotNegotiated {
		t.Errorf("a peer without conversation-1: %q", refused)
	}
	f.exec(`UPDATE federation_peers SET capabilities = $2::jsonb WHERE id = $1`, f.peerID,
		`["`+federation.ProfileShareLifecycle1+`","`+federation.ProfileConversation1+`"]`)
	if after := f.peerState(); after != before {
		t.Fatalf("a refused revision changed stored state\nbefore %s\nafter  %s", before, after)
	}
}

// bootstrap is the bootstrap aa:Share of grant (its id) for post, carrying
// author's snapshot with title, published at.
func (f *convFx) bootstrap(grant, post, author string, at time.Time, title string) *federation.Envelope {
	f.t.Helper()
	env := f.revision(grant, "", post, author, at, title)
	raw := func(v string) json.RawMessage { b, _ := json.Marshal(v); return b }
	env.Type = federation.ActivityAAShare
	env.Extra = map[string]json.RawMessage{federation.MemberPost: env.Extra[federation.MemberPost],
		federation.MemberObjectKind: raw("post"), federation.MemberScope: raw("view")}
	return env
}

// The bootstrap is the first version in the same order: arriving after a
// newer revision it changes nothing; after an older one, with the same
// author, it is shown; with another author it never replaces the one the
// record established. A record with no revision is stored once.
func TestStoreSnapshot_OrderedWithRevisions(t *testing.T) {
	f := newConvFx(t, "NULL")
	store := func(env *federation.Envelope) {
		t.Helper()
		if err := f.svc.StoreSnapshot(context.Background(), f.peerID, env); err != nil {
			t.Fatal(err)
		}
	}
	other := f.newPost()
	newer := f.grantOf(other, "view")
	if ok, _, _ := f.revise(f.revision("", newer, other, f.alice(), revisionBase.Add(time.Second), "revision")); !ok {
		t.Fatal("revision refused")
	}
	id, _, _, _ := f.shown(newer)
	store(f.bootstrap(newer, other, f.alice(), revisionBase, "bootstrap"))
	if got, title, _, version := f.shown(newer); got != id || title != "revision" || version == newer {
		t.Fatalf("an older bootstrap replaced a newer revision: %q at %q", title, version)
	}

	other = f.newPost()
	older := f.grantOf(other, "view")
	if ok, _, _ := f.revise(f.revision("", older, other, f.alice(), revisionBase, "revision")); !ok {
		t.Fatal("revision refused")
	}
	id, _, _, _ = f.shown(older)
	store(f.bootstrap(older, other, f.origin+"/users/bob", revisionBase.Add(time.Second), "another author"))
	if _, title, author, _ := f.shown(older); title != "revision" || author != f.alice() {
		t.Fatalf("a bootstrap replaced the established author: %q by %s", title, author)
	}
	store(f.bootstrap(older, other, f.alice(), revisionBase.Add(time.Second), "bootstrap"))
	if got, title, _, version := f.shown(older); got != id || title != "bootstrap" || version != older {
		t.Fatalf("a newer bootstrap after an older revision: %s %q at %q", got, title, version)
	}

	other = f.newPost()
	fresh := f.grantOf(other, "view")
	boot := f.bootstrap(fresh, other, f.alice(), revisionBase, "bootstrap")
	store(boot)
	store(boot)
	var n int
	if err := f.pool.QueryRow(context.Background(), `SELECT count(*) FROM federation_received_posts WHERE peer_id = $1 AND grant_activity_uri = $2`,
		f.peerID, fresh).Scan(&n); err != nil || n != 1 {
		t.Fatalf("a repeated bootstrap: %d records (%v)", n, err)
	}
	if _, title, _, version := f.shown(fresh); title != "bootstrap" || version != fresh {
		t.Fatalf("bootstrap record: %q at %q", title, version)
	}
}

// Concurrent deliveries of one grant's revisions, with and without a
// record, end on the greatest (published, id) and one record.
func TestApplyPostRevision_ConcurrentDeliveries(t *testing.T) {
	f := newConvFx(t, "NULL")
	other := f.origin + "/posts/" + uuid.NewString()
	for _, grant := range []struct{ uri, post string }{{f.grant, f.post}, {f.grantOf(other, "view"), other}} {
		envs := make([]*federation.Envelope, 8)
		for i := range envs {
			// Two share each time; the greater id wins the last pair.
			at := revisionBase.Add(time.Duration(i/2) * time.Millisecond)
			envs[i] = f.revision(f.activityURI(fmt.Sprintf("%012x", i)), grant.uri, grant.post, f.alice(), at, fmt.Sprintf("r%d", i))
		}
		rand.Shuffle(len(envs), func(i, j int) { envs[i], envs[j] = envs[j], envs[i] })
		var wg sync.WaitGroup
		errs := make(chan error, len(envs))
		for _, env := range envs {
			wg.Add(1)
			go func() {
				defer wg.Done()
				dec, err := f.svc.ApplyPostRevision(context.Background(), f.peerID, env)
				if err == nil && !dec.Applied {
					err = fmt.Errorf("%s: %+v", env.ID, dec)
				}
				errs <- err
			}()
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			if err != nil {
				t.Fatal(err)
			}
		}
		var n int
		if err := f.pool.QueryRow(context.Background(), `SELECT count(*) FROM federation_received_posts WHERE peer_id = $1 AND grant_activity_uri = $2`,
			f.peerID, grant.uri).Scan(&n); err != nil || n != 1 {
			t.Fatalf("%d records for %s (%v)", n, grant.uri, err)
		}
		if _, title, _, version := f.shown(grant.uri); title != "r7" || version != f.activityURI(fmt.Sprintf("%012x", 7)) {
			t.Fatalf("concurrent revisions of %s ended on %q at %q; want r7", grant.uri, title, version)
		}
	}
}

// withSensitivity rewrites env's aa:post sensitivity.
func (f *convFx) withSensitivity(env *federation.Envelope, sensitivity string) *federation.Envelope {
	f.t.Helper()
	var snap map[string]any
	if err := json.Unmarshal(env.Extra[federation.MemberPost], &snap); err != nil {
		f.t.Fatal(err)
	}
	snap["sensitivity"] = sensitivity
	b, err := json.Marshal(snap)
	if err != nil {
		f.t.Fatal(err)
	}
	env.Extra[federation.MemberPost] = b
	return env
}

// commentOn is a conversation Create of post under audience.
func (f *convFx) commentOn(post, audience string) *federation.Envelope {
	env := f.comment()
	aud, _ := json.Marshal(audience)
	env.Object, env.Extra[federation.MemberAudience] = post, aud
	return env
}

// A comment under an applied, live, peer-wide comment grant that has no
// snapshot yet waits for that grant's snapshot (awaiting_post), whatever
// its aa:Share's inbox state (here none at all, a grant from before the
// profile), and applies once a revision stores the first snapshot. A
// grant that is missing, ended or expired is refused with no wait.
func TestApplyComment_WaitsForTheFirstSnapshotOfAnAppliedGrant(t *testing.T) {
	f := newConvFx(t, "NULL")
	post := f.newPost()
	grant := f.grantOf(post, "comment")
	comment := f.commentOn(post, grant)
	dec, err := f.svc.ApplyComment(context.Background(), f.peerID, comment)
	if err != nil || dec.Applied || dec.Refused != "" || dec.Wait != "awaiting_post" || dec.WaitingFor != grant {
		t.Fatalf("a comment before its applied grant's first snapshot: %+v %v; want awaiting_post for %s", dec, err, grant)
	}
	if f.stored(comment.ID) != 0 {
		t.Fatal("a waiting comment was stored")
	}
	if ok, refused, _ := f.revise(f.revision("", grant, post, f.alice(), revisionBase, "first")); !ok {
		t.Fatalf("first revision refused: %s", refused)
	}
	if dec, err := f.svc.ApplyComment(context.Background(), f.peerID, comment); err != nil || !dec.Applied {
		t.Fatalf("the comment after the first snapshot: %+v %v", dec, err)
	}
	if f.stored(comment.ID) != 1 {
		t.Fatal("the comment was not stored under its grant")
	}

	endedPost, expiredPost := f.newPost(), f.newPost()
	ended, expired := f.grantOf(endedPost, "comment"), f.grantOf(expiredPost, "comment")
	f.exec(`UPDATE federation_inbound_grants SET state = 'ended', end_reason = 'revoked', ended_at = now() WHERE peer_id = $1 AND grant_activity_uri = $2`, f.peerID, ended)
	f.exec(`UPDATE federation_inbound_grants SET expires_at = now() - interval '1 second' WHERE peer_id = $1 AND grant_activity_uri = $2`, f.peerID, expired)
	for what, env := range map[string]*federation.Envelope{
		"no grant":      f.commentOn(f.newPost(), f.origin+"/activities/"+uuid.NewString()),
		"ended grant":   f.commentOn(endedPost, ended),
		"expired grant": f.commentOn(expiredPost, expired),
	} {
		dec, err := f.svc.ApplyComment(context.Background(), f.peerID, env)
		if err != nil || dec.Wait != "" || dec.Refused != federation.InboxStatusAudienceRefused {
			t.Errorf("%s: %+v %v; want audience_refused and no wait", what, dec, err)
		}
	}
}

// Public only: a revision whose snapshot is not public is refused and
// stores nothing; a record stored from a bootstrap that is not public is
// kept exactly as it is, never revised by a public revision, and stays
// unreadable.
func TestApplyPostRevision_PublicOnly(t *testing.T) {
	f := newConvFx(t, "NULL")
	caller := f.commenter()
	post := f.newPost()
	grant := f.grantOf(post, "view")
	before := f.peerState()
	if ok, refused, _ := f.revise(f.withSensitivity(f.revision("", grant, post, f.alice(), revisionBase, "team"), "team")); ok || refused != federation.InboxStatusAudienceRefused {
		t.Fatalf("a team revision: applied=%v refused=%q; want audience_refused", ok, refused)
	}
	if after := f.peerState(); after != before {
		t.Fatalf("a refused team revision changed stored state\nbefore %s\nafter  %s", before, after)
	}

	teamPost := f.newPost()
	team := f.grantOf(teamPost, "view")
	if err := f.svc.StoreSnapshot(context.Background(), f.peerID,
		f.withSensitivity(f.bootstrap(team, teamPost, f.alice(), revisionBase, "team bootstrap"), "team")); err != nil {
		t.Fatal(err)
	}
	id, title, _, version := f.shown(team)
	if title != "team bootstrap" || version != team {
		t.Fatalf("the team bootstrap stored %q at %q", title, version)
	}
	before = f.peerState()
	if ok, refused, _ := f.revise(f.revision("", team, teamPost, f.alice(), revisionBase.Add(time.Second), "public")); ok || refused != federation.InboxStatusAudienceRefused {
		t.Fatalf("a public revision of a team record: applied=%v refused=%q; want audience_refused", ok, refused)
	}
	if after := f.peerState(); after != before {
		t.Fatalf("a public revision changed a team record\nbefore %s\nafter  %s", before, after)
	}
	if code, _ := f.detail(caller, id); code != http.StatusNotFound {
		t.Fatalf("the team record reads %d; want 404", code)
	}
}
