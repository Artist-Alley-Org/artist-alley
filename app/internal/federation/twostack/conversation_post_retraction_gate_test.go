// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// #1608, conversation-1 (spec v1 §16.8, ADR 0108): a post retraction from
// the author's deletion on A to B's received-post read, on two production
// servers.
//
// TestTwoStack_ConversationPostRetraction: A's author creates two public,
// published posts through A's real API and grants each to B peer-wide at
// view scope through A's admin share API; B holds both bootstrap
// snapshots, whose delivery A records. The author then deletes the first
// post through A's real DELETE /posts/{id}: A records the v1 Delete as
// before (it stays local) and one retraction under that post's grant; A's
// outbox sends it to B under the grant's aa:Share (aa:audience only, no
// object_type and nothing of A's local record), B's dispatcher retracts
// the received post, and B's signed-in user can no longer read it, by id
// or in the list. The second post stays readable on B.
//
// Test-only, labelled where installed: TEST-ONLY ADVERTISEMENT of
// conversation-1, before the real handshake. Production does not
// advertise it.
package twostack_test

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"testing"

	"github.com/google/uuid"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/peer"
)

func TestTwoStack_ConversationPostRetraction(t *testing.T) {
	// TEST-ONLY ADVERTISEMENT of conversation-1, before the handshake.
	prev := append(peer.CapabilitySet(nil), peer.KnownCapabilities...)
	peer.KnownCapabilities = append(peer.KnownCapabilities, peer.PeerCapability(federation.ProfileConversation1))
	t.Cleanup(func() { peer.KnownCapabilities = prev })
	c := newCluster(t)
	ctx := context.Background()
	for _, side := range []struct{ in, other *instance }{{c.a, c.b}, {c.b, c.a}} {
		caps := c.capabilities(side.in, side.other)
		if !slices.Contains(caps, federation.ProfileConversation1) || !slices.Contains(caps, federation.ProfileShareLifecycle1) {
			t.Fatalf("%s did not negotiate conversation-1 and share-lifecycle-1 with %s: %v", side.in.name, side.other.name, caps)
		}
	}
	peerBonA := c.peerID(c.a, c.b)
	c.runWorkers(c.a)
	c.runWorkers(c.b)

	shared := func() (post uuid.UUID, grant string) {
		t.Helper()
		post = publicPostOnA(t, c)
		share := shareOnA(t, c, post, peerBonA, "view")
		if err := c.a.pool.QueryRow(ctx, `SELECT a.activity_uri FROM federation_shares s JOIN activities a ON a.id = s.granted_activity_id
			 WHERE s.id = $1`, share).Scan(&grant); err != nil {
			t.Fatal(err)
		}
		outboxOnA(t, c, grant, "sent")
		return post, grant
	}
	post, grant := shared()
	kept, keptGrant := shared()
	var received, keptOnB uuid.UUID
	eventually(t, "B holds both bootstrap snapshots", func() bool {
		if len(listOnB(t, c)) != 2 {
			return false
		}
		for _, q := range []struct {
			grant string
			id    *uuid.UUID
		}{{grant, &received}, {keptGrant, &keptOnB}} {
			if err := c.b.pool.QueryRow(ctx, `SELECT id FROM federation_received_posts WHERE grant_activity_uri = $1`, q.grant).Scan(q.id); err != nil {
				return false
			}
		}
		return true
	})
	for _, g := range []string{grant, keptGrant} {
		var delivered bool
		if err := c.a.pool.QueryRow(ctx, `SELECT delivered_at IS NOT NULL FROM federation_conversation_snapshot_deliveries
			 WHERE audience_activity_uri = $1`, g).Scan(&delivered); err != nil || !delivered {
			t.Fatalf("A recorded no delivered snapshot under %s (%v)", g, err)
		}
	}

	if st := c.api(c.a, http.MethodDelete, "/posts/"+post.String(), nil, nil); st != http.StatusNoContent {
		t.Fatalf("DELETE post on A: %d", st)
	}
	var retraction, v1 string
	if err := c.a.pool.QueryRow(ctx, `SELECT activity_uri FROM activities WHERE activity_type = 'Delete' AND object_kind = 'post'
		 AND object_local_id = $1 AND payload ? '`+federation.PostRetractionKey+`'`, post.String()).Scan(&retraction); err != nil {
		t.Fatalf("no retraction recorded on A: %v", err)
	}
	if err := c.a.pool.QueryRow(ctx, `SELECT activity_uri FROM activities WHERE activity_type = 'Delete' AND object_kind = 'post'
		 AND object_local_id = $1 AND payload ->> 'object_type' = 'aa:Post'`, post.String()).Scan(&v1); err != nil {
		t.Fatalf("the v1 Delete was not recorded: %v", err)
	}
	outboxOnA(t, c, retraction, "sent")
	eventually(t, "B retracts the received post", func() bool {
		st, _ := detailOnB(t, c, received)
		return st == http.StatusNotFound
	})
	ids := []uuid.UUID{}
	for _, it := range listOnB(t, c) {
		ids = append(ids, it.ID)
	}
	if !slices.Equal(ids, []uuid.UUID{keptOnB}) {
		t.Fatalf("B lists %v; want only the kept post %s", ids, keptOnB)
	}
	if st, d := detailOnB(t, c, keptOnB); st != http.StatusOK || d.Post.Title != "Harbour at dusk" {
		t.Fatalf("the kept post on B: %d %+v", st, d.Post)
	}
	var by string
	if err := c.b.pool.QueryRow(ctx, `SELECT COALESCE(retracted_activity_uri, '') FROM federation_received_posts WHERE id = $1`,
		received).Scan(&by); err != nil || by != retraction {
		t.Fatalf("B's record retracted by %q (%v), want %s", by, err, retraction)
	}
	// What B received: the author's Delete of the post under exactly the
	// grant's aa:Share, aa:audience only.
	var env []byte
	if err := c.b.pool.QueryRow(ctx, `SELECT envelope_json FROM federation_inbox WHERE activity_uri = $1`, retraction).Scan(&env); err != nil {
		t.Fatal(err)
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(env, &m); err != nil {
		t.Fatal(err)
	}
	var audience, object, actor, author string
	_ = json.Unmarshal(m[federation.MemberAudience], &audience)
	_ = json.Unmarshal(m["object"], &object)
	_ = json.Unmarshal(m["actor"], &actor)
	if err := c.a.pool.QueryRow(ctx, `SELECT username FROM "user" WHERE ref = $1`, c.a.admin).Scan(&author); err != nil {
		t.Fatal(err)
	}
	if audience != grant || object != c.a.url+"/posts/"+post.String() || actor != c.a.url+"/users/"+author {
		t.Fatalf("retraction under %q of %q by %q", audience, object, actor)
	}
	for _, k := range []string{federation.MemberObjectType, federation.MemberContent, federation.MemberPost, federation.PostRetractionKey, "title"} {
		if _, ok := m[k]; ok {
			t.Fatalf("the retraction carries %s: %s", k, env)
		}
	}
	// The v1 Delete stays local, and the kept post was never retracted.
	if n := c.countRows(c.a, `SELECT count(*) FROM federation_outbox o JOIN activities a ON a.id = o.activity_id WHERE a.activity_uri = $1`, v1); n != 0 {
		t.Fatalf("the v1 Delete of the post has %d outbox rows", n)
	}
	if n := c.countRows(c.a, `SELECT count(*) FROM activities WHERE activity_type = 'Delete' AND object_local_id = $1`, kept.String()); n != 0 {
		t.Fatalf("the kept post has %d Deletes", n)
	}
}
