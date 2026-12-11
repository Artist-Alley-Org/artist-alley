// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// #1608 (spec v1 §16.8): the sender of the retraction of a post. Real
// Postgres, the production Dispatcher, Resolver and delivery Worker
// (fixture in post_snapshot_delivery_test.go). Skips without
// AA_DB_PASSWORD.

package outbox_test

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation"
)

// retractions is every Delete of post p received, in order.
func retractions(p *fakePeer, post uuid.UUID) []map[string]json.RawMessage {
	var out []map[string]json.RawMessage
	for _, env := range p.received() {
		var typ, object string
		_ = json.Unmarshal(env["type"], &typ)
		_ = json.Unmarshal(env["object"], &object)
		if typ == "Delete" && object == postURI(post) {
			out = append(out, env)
		}
	}
	return out
}

// retractionActivities is the recorded retraction activity of the post to
// each peer, by peer.
func (f *retrFx) retractionActivities(post uuid.UUID) map[uuid.UUID][]uuid.UUID {
	f.t.Helper()
	rows, err := f.pool.Query(context.Background(), `SELECT id, (payload->'`+federation.PostRetractionKey+`'->>'peer_id')::uuid FROM activities
		 WHERE activity_type = 'Delete' AND object_kind = 'post' AND object_local_id = $1 ORDER BY created_at, id`, post.String())
	if err != nil {
		f.t.Fatal(err)
	}
	defer rows.Close()
	out := map[uuid.UUID][]uuid.UUID{}
	for rows.Next() {
		var id, peer uuid.UUID
		if err := rows.Scan(&id, &peer); err != nil {
			f.t.Fatal(err)
		}
		out[peer] = append(out[peer], id)
	}
	return out
}

// wantWireRetraction checks one received Delete is exactly the
// retraction §16.8 defines and the receiver accepts: the author, the
// post, aa:audience the grant's aa:Share id, and nothing else.
func (f *retrFx) wantWireRetraction(env map[string]json.RawMessage, author string, post uuid.UUID, audience string, caps []string) {
	f.t.Helper()
	for _, k := range []string{federation.MemberObjectType, federation.MemberContent, federation.MemberPost, federation.MemberInReplyTo, "title", federation.PostRetractionKey} {
		if _, ok := env[k]; ok {
			f.t.Fatalf("the retraction carries %s: %v", k, env)
		}
	}
	raw, _ := json.Marshal(env)
	e, err := federation.Unmarshal(raw)
	if err != nil {
		f.t.Fatalf("the retraction does not parse: %v", err)
	}
	if e.Type != federation.ActivityDelete || e.Actor != author || e.Object != postURI(post) ||
		federation.ConversationAudience(e) != audience || !federation.IsConversationPostRetraction(e) {
		f.t.Fatalf("retraction %s by %s of %s under %q; want Delete by %s of %s under %s",
			e.Type, e.Actor, e.Object, federation.ConversationAudience(e), author, postURI(post), audience)
	}
	for k := range e.Extra {
		if k != federation.MemberAudience && k != federation.PropEncryptionPublicKey {
			f.t.Fatalf("the retraction carries %s", k)
		}
	}
	if err := federation.ValidateMembers(e, federation.MemberContext{
		Negotiated: func(t string) bool { return slices.Contains(caps, t) },
		Applied:    func(t federation.ActivityType) bool { return t == federation.ActivityDelete },
	}); err != nil {
		f.t.Fatalf("the retraction fails the receiver's member checks: %v", err)
	}
}

// Deleting a post retracts it under exactly the associations its snapshot
// was delivered under: two peers, and two grants of one peer (two
// grantors), each its own Delete with its own id; a share-only grant and a
// peer without the profile get nothing. Each Delete is the author's, of
// the post, under its own aa:Share id, with nothing else; the rows are
// sent; deleting again records none.
func TestPostRetraction_SentToEveryDeliveredAssociation(t *testing.T) {
	f := newRetrFx(t)
	p1, p2, legacy := f.peer(bothProfiles), f.peer(bothProfiles), f.peer([]string{federation.ProfileShareLifecycle1})
	post := f.post(f.ref, true)
	otherRef, otherName := f.user("retr")
	g1 := f.grant(f.ref, f.name, post, p1, "view")
	g1b := f.grant(otherRef, otherName, post, p1, "comment")
	g2 := f.grant(f.ref, f.name, post, p2, "view")
	f.grant(f.ref, f.name, post, legacy, "view")
	f.deliver()
	f.due()
	f.deliver()
	// A share-only association of p2: a grant made while comments were off.
	f.exec(`UPDATE posts SET comments_enabled = FALSE WHERE id = $1`, post)
	shareOnly := f.grant(otherRef, otherName, post, p2, "view")
	f.deliver()
	if _, snap := sentWith(p2, shareOnly.activityURI); snap {
		t.Fatal("the share-only grant carried a snapshot")
	}

	routes := f.remove(post)
	if len(routes) != 3 {
		t.Fatalf("%d routes, want 3: %+v", len(routes), routes)
	}
	acts := f.retractionActivities(post)
	if len(acts[p1.id]) != 2 || len(acts[p2.id]) != 1 || len(acts[legacy.id]) != 0 || acts[p1.id][0] == acts[p1.id][1] {
		t.Fatalf("retractions by peer %v", acts)
	}
	f.deliver()
	f.due()
	f.deliver()
	got1, got2 := retractions(p1, post), retractions(p2, post)
	if len(got1) != 2 || len(got2) != 1 || len(retractions(legacy, post)) != 0 {
		t.Fatalf("received retractions: p1 %d, p2 %d, legacy %d", len(got1), len(got2), len(retractions(legacy, post)))
	}
	aud := []string{}
	for _, env := range got1 {
		var a string
		_ = json.Unmarshal(env[federation.MemberAudience], &a)
		aud = append(aud, a)
		f.wantWireRetraction(env, f.actor, post, a, p1.caps)
	}
	want := []string{g1.activityURI, g1b.activityURI}
	sort.Strings(aud)
	sort.Strings(want)
	if !slices.Equal(aud, want) || envID(got1[0]) == envID(got1[1]) {
		t.Fatalf("p1 audiences %v ids %s %s; want %v, two ids", aud, envID(got1[0]), envID(got1[1]), want)
	}
	f.wantWireRetraction(got2[0], f.actor, post, g2.activityURI, p2.caps)
	for peer, ids := range acts {
		for _, id := range ids {
			if s := f.status(id, f.peers[peer]); s != "sent" {
				t.Fatalf("retraction row to %s is %s", peer, s)
			}
		}
	}
	if again := f.remove(post); len(again) != 0 {
		t.Fatalf("a second removal routed %+v again", again)
	}
}

// A snapshot established by a revision (the bootstrap carried none) is
// retracted under that revision's grant.
func TestPostRetraction_RevisionEstablishedSnapshot(t *testing.T) {
	f := newRetrFx(t)
	p := f.peer(bothProfiles)
	post := f.post(f.ref, false)
	g := f.grant(f.ref, f.name, post, p, "view")
	f.deliver()
	if _, snap := sentWith(p, g.activityURI); snap {
		t.Fatal("the bootstrap carried a snapshot with comments off")
	}
	rev := f.revise(post, "Harbour at night")
	f.deliver()
	if rec, delivered, _ := f.evidence(rev, p); !rec || !delivered {
		t.Fatalf("the revision's snapshot delivery: %v %v", rec, delivered)
	}
	if routes := f.remove(post); len(routes) != 1 || routes[0].Audience != g.activityURI || routes[0].ShareID != g.id.String() {
		t.Fatalf("routes %+v; want the revision's grant", routes)
	}
	f.deliver()
	got := retractions(p, post)
	if len(got) != 1 {
		t.Fatalf("%d retractions", len(got))
	}
	f.wantWireRetraction(got[0], f.actor, post, g.activityURI, p.caps)
}

// No confirmed or possible delivery, no retraction: a snapshot every
// attempt of which was refused unstored is not retracted.
func TestPostRetraction_NotForARefusedSnapshot(t *testing.T) {
	f := newRetrFx(t)
	p := f.peer(bothProfiles)
	p.single = func(map[string]json.RawMessage) int { return http.StatusBadRequest }
	post := f.post(f.ref, true)
	g := f.grant(f.ref, f.name, post, p, "view")
	f.deliver()
	if rec, delivered, n := f.evidence(g.activity, p); !rec || delivered || n != 0 {
		t.Fatalf("evidence %v %v %d", rec, delivered, n)
	}
	if routes := f.remove(post); len(routes) != 0 {
		t.Fatalf("routes %+v for a refused snapshot", routes)
	}
}

// A bootstrap whose snapshot attempt's storage is unknown (503) when the
// post is deleted is never sent again: not with the snapshot (the post no
// longer qualifies), and not without it (a share-only form of an id that
// may have carried one could be stored first and make the snapshot's
// repeat look like a replay). The aa:Share ends, with that reason; while
// it was still queued the retraction waited, uncounted; once it ended,
// the §16.8 sender prerequisite fails and the retraction is refused for
// good, with that reason: the lost-response limit S5 states.
func TestPostRetraction_WaitsForAnInFlightSnapshot(t *testing.T) {
	f := newRetrFx(t)
	p := f.peer(bothProfiles)
	p.answerAll(func(env map[string]json.RawMessage) int {
		var typ string
		_ = json.Unmarshal(env["type"], &typ)
		if typ == string(federation.ActivityAAShare) {
			return http.StatusServiceUnavailable
		}
		return http.StatusAccepted
	})
	post := f.post(f.ref, true)
	g := f.grant(f.ref, f.name, post, p, "view")
	f.deliver()
	if _, delivered, n := f.evidence(g.activity, p); delivered || n != 1 || f.status(g.activity, p) != "queued" {
		t.Fatalf("in flight: delivered %v, %d unconfirmed, row %s", delivered, n, f.status(g.activity, p))
	}
	f.remove(post)
	del := f.retractionActivities(post)[p.id]
	if len(del) != 1 {
		t.Fatalf("retractions %v", del)
	}
	f.exec(`UPDATE federation_outbox SET next_attempt_at = now() WHERE activity_id = $1`, del[0])
	f.deliver()
	var attempts int
	if err := f.pool.QueryRow(context.Background(), `SELECT attempts FROM federation_outbox WHERE activity_id = $1`, del[0]).Scan(&attempts); err != nil {
		t.Fatal(err)
	}
	if len(retractions(p, post)) != 0 || f.status(del[0], p) != "queued" || attempts != 0 {
		t.Fatalf("the Delete was sent (or counted) while its aa:Share was queued: %d sent, row %s, %d attempts",
			len(retractions(p, post)), f.status(del[0], p), attempts)
	}
	f.due()
	f.deliver()
	if shapes := envelopesOf(p, g.activityURI); !slices.Equal(shapes, []bool{true}) || f.status(g.activity, p) != "failed" {
		t.Fatalf("the aa:Share after the deletion: attempts carrying aa:post %v, row %s; want never sent again, ended", shapes, f.status(g.activity, p))
	}
	var shareErr string
	if err := f.pool.QueryRow(context.Background(), `SELECT last_error FROM federation_outbox WHERE activity_id = $1`, g.activity).Scan(&shareErr); err != nil ||
		!strings.Contains(shareErr, "never sent without one") {
		t.Fatalf("the ended aa:Share's reason %q (%v)", shareErr, err)
	}
	f.due()
	f.deliver()
	var last string
	if err := f.pool.QueryRow(context.Background(), `SELECT last_error FROM federation_outbox WHERE activity_id = $1`, del[0]).Scan(&last); err != nil {
		t.Fatal(err)
	}
	if len(retractions(p, post)) != 0 || f.status(del[0], p) != "failed" || !strings.Contains(last, "sender prerequisite") {
		t.Fatalf("after the aa:Share ended: %d retractions sent, row %s (%s); want refused for the prerequisite",
			len(retractions(p, post)), f.status(del[0], p), last)
	}
}

// The named aa:Share is recorded sent only on 202 or 200 (§16.8). Answered
// with another success (204), it stays queued and is retried, and the
// retraction that depends on it waits; acknowledged (200), it is sent and
// the retraction follows. A snapshot it carried stays unconfirmed until
// then.
func TestPostRetraction_NamedShareNeedsAPositiveAnswer(t *testing.T) {
	f := newRetrFx(t)
	p := f.peer(bothProfiles)
	code := http.StatusNoContent
	p.answerAll(func(env map[string]json.RawMessage) int {
		var typ string
		_ = json.Unmarshal(env["type"], &typ)
		if typ == string(federation.ActivityAAShare) {
			return code
		}
		return http.StatusAccepted
	})
	post := f.post(f.ref, true)
	g := f.grant(f.ref, f.name, post, p, "view")
	f.deliver()
	if _, delivered, n := f.evidence(g.activity, p); delivered || n != 1 || f.status(g.activity, p) != "queued" {
		t.Fatalf("204: delivered %v, %d unconfirmed, row %s; want queued, unconfirmed", delivered, n, f.status(g.activity, p))
	}
	f.remove(post)
	del := f.retractionActivities(post)[p.id]
	if len(del) != 1 {
		t.Fatalf("retractions %v", del)
	}
	f.exec(`UPDATE federation_outbox SET next_attempt_at = now() WHERE activity_id = $1`, del[0])
	f.deliver()
	if len(retractions(p, post)) != 0 || f.status(del[0], p) != "queued" {
		t.Fatalf("the Delete was sent before its aa:Share was acknowledged: %d sent, row %s", len(retractions(p, post)), f.status(del[0], p))
	}
	// The aa:Share's retry, built after the deletion, is ended (it may
	// have carried a snapshot); to acknowledge it, a receiver that stored
	// the first attempt answers its next send. Here the post is restored
	// so the retry carries the same snapshot and is answered 200.
	f.exec(`UPDATE posts SET deleted_at = NULL WHERE id = $1`, post)
	code = http.StatusOK
	f.due()
	f.deliver()
	if _, delivered, _ := f.evidence(g.activity, p); !delivered || f.status(g.activity, p) != "sent" {
		t.Fatalf("200: delivered %v, row %s", delivered, f.status(g.activity, p))
	}
	f.due()
	f.deliver()
	got := retractions(p, post)
	if len(got) != 1 || f.status(del[0], p) != "sent" {
		t.Fatalf("after the aa:Share was acknowledged: %d retractions, row %s", len(got), f.status(del[0], p))
	}
	f.wantWireRetraction(got[0], f.actor, post, g.activityURI, p.caps)
}

// A retraction is sent under its grant even after that grant ended, with
// no check of the post; it is not routed to a peer that lost the profile
// or was disabled before the deletion, and is refused for good at send
// when the profile is lost after it was queued. A retried Delete is the
// same delivery: its id and aa:audience do not change.
func TestPostRetraction_EndedGrantProfileAndRetry(t *testing.T) {
	f := newRetrFx(t)
	ended, lost, late, disabled := f.peer(bothProfiles), f.peer(bothProfiles), f.peer(bothProfiles), f.peer(bothProfiles)
	post := f.post(f.ref, true)
	ge := f.grant(f.ref, f.name, post, ended, "view")
	f.grant(f.ref, f.name, post, lost, "view")
	gl := f.grant(f.ref, f.name, post, late, "view")
	f.grant(f.ref, f.name, post, disabled, "view")
	f.deliver()
	f.exec(`UPDATE federation_shares SET revoked_at = now() WHERE id = $1`, ge.id)
	f.exec(`UPDATE federation_peers SET capabilities = $2::jsonb WHERE id = $1`, lost.id, `["`+federation.ProfileShareLifecycle1+`"]`)
	f.exec(`UPDATE federation_peers SET enabled = FALSE WHERE id = $1`, disabled.id)
	attempts := 0
	ended.single = func(map[string]json.RawMessage) int {
		attempts++
		if attempts == 1 {
			return http.StatusServiceUnavailable
		}
		return http.StatusOK
	}
	f.remove(post)
	acts := f.retractionActivities(post)
	for _, p := range []*fakePeer{lost, disabled} {
		if len(acts[p.id]) != 1 || f.status(acts[p.id][0], p) != "" {
			t.Fatalf("a peer that lost the profile or was disabled: activities %v, row %q", acts[p.id], f.status(acts[p.id][0], p))
		}
	}
	f.exec(`UPDATE federation_peers SET capabilities = $2::jsonb WHERE id = $1`, late.id, `["`+federation.ProfileShareLifecycle1+`"]`)
	f.deliver()
	if s := f.status(acts[late.id][0], late); s != "failed" || len(retractions(late, post)) != 0 {
		t.Fatalf("profile lost after queueing: row %s, %d sent", s, len(retractions(late, post)))
	}
	f.due()
	f.deliver()
	got := retractions(ended, post)
	if len(got) != 2 || envID(got[0]) != envID(got[1]) || string(got[0][federation.MemberAudience]) != string(got[1][federation.MemberAudience]) ||
		f.status(acts[ended.id][0], ended) != "sent" {
		t.Fatalf("the retraction under the ended grant: %d attempts, ids %v, row %s", len(got), got, f.status(acts[ended.id][0], ended))
	}
	f.wantWireRetraction(got[1], f.actor, post, ge.activityURI, ended.caps)
	_ = gl
}

// Another author's post and another association are never routed from
// this evidence: only the post, author, peer and aa:Share id recorded.
func TestPostRetraction_OnlyTheRecordedAssociation(t *testing.T) {
	f := newRetrFx(t)
	p := f.peer(bothProfiles)
	otherRef, otherName := f.user("retr")
	mine, theirs := f.post(f.ref, true), f.post(otherRef, true)
	g := f.grant(f.ref, f.name, mine, p, "view")
	f.grant(otherRef, otherName, theirs, p, "view")
	f.deliver()
	f.due()
	f.deliver()
	// A second grant of my post, by another grantor, never sent.
	late := f.grant(otherRef, otherName, mine, p, "comment")
	routes := f.remove(mine)
	if len(routes) != 1 || routes[0].Audience != g.activityURI {
		t.Fatalf("routes %+v; want only %s (not %s)", routes, g.activityURI, late.activityURI)
	}
	if got := f.retractionActivities(theirs); len(got) != 0 {
		t.Fatalf("another author's post was retracted: %v", got)
	}
	f.deliver()
	if got := retractions(p, theirs); len(got) != 0 {
		t.Fatalf("another author's post received a retraction")
	}
}

// A revision whose storage is unknown (503) and whose delivery is still
// retried when the post is deleted: its grant's aa:Share was sent, so the
// prerequisite holds, and the retraction still waits, uncounted, until
// that revision is settled. The revision, retried after the deletion, is
// refused at send (it no longer qualifies) and is never sent again; its
// first attempt stays unconfirmed, and the retraction is then sent.
func TestPostRetraction_WaitsForAnInFlightRevision(t *testing.T) {
	f := newRetrFx(t)
	p := f.peer(bothProfiles)
	post := f.post(f.ref, false)
	g := f.grant(f.ref, f.name, post, p, "view")
	f.deliver()
	rev := f.revise(post, "Harbour at night")
	var revURI string
	if err := f.pool.QueryRow(context.Background(), `SELECT activity_uri FROM activities WHERE id = $1`, rev).Scan(&revURI); err != nil {
		t.Fatal(err)
	}
	p.answerAll(func(env map[string]json.RawMessage) int {
		if envID(env) == revURI {
			return http.StatusServiceUnavailable
		}
		return http.StatusAccepted
	})
	f.deliver()
	if rec, delivered, n := f.evidence(rev, p); !rec || delivered || n != 1 || f.status(rev, p) != "queued" {
		t.Fatalf("the revision in flight: %v %v %d row %s", rec, delivered, n, f.status(rev, p))
	}
	f.remove(post)
	del := f.retractionActivities(post)[p.id]
	if len(del) != 1 {
		t.Fatalf("retractions %v", del)
	}
	f.exec(`UPDATE federation_outbox SET next_attempt_at = now() WHERE activity_id = $1`, del[0])
	f.deliver()
	var attempts int
	if err := f.pool.QueryRow(context.Background(), `SELECT attempts FROM federation_outbox WHERE activity_id = $1`, del[0]).Scan(&attempts); err != nil {
		t.Fatal(err)
	}
	if len(retractions(p, post)) != 0 || f.status(del[0], p) != "queued" || attempts != 0 {
		t.Fatalf("the Delete was sent (or counted) while the revision was in flight: %d sent, row %s, %d attempts",
			len(retractions(p, post)), f.status(del[0], p), attempts)
	}
	f.due()
	f.deliver()
	if n := len(envelopesOf(p, revURI)); n != 1 || f.status(rev, p) != "failed" {
		t.Fatalf("the revision after the deletion: sent %d times, row %s; want refused at send, never sent again", n, f.status(rev, p))
	}
	f.due()
	f.deliver()
	got := retractions(p, post)
	if len(got) != 1 || f.status(del[0], p) != "sent" {
		t.Fatalf("after the revision settled: %d retractions, row %s", len(got), f.status(del[0], p))
	}
	f.wantWireRetraction(got[0], f.actor, post, g.activityURI, p.caps)
}
