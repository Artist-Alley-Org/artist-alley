// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// #1608, conversation-1 (spec v1 §16.8, ADR 0108): a Like and its Undo
// from A's user on A's own post to B's received conversation Likes, on two
// production servers.
//
// TestTwoStack_ConversationLikeAndUndo: A's user creates a public,
// published post through A's real API and grants it to B peer-wide at
// comment scope through A's admin share API; B holds its bootstrap
// snapshot. The user likes the post through A's real POST /posts/{id}/like
// (a repeated request records nothing more): A records one Like bound to
// that like, routes it under the grant and sends it as a Like of the post
// with that grant's aa:Share as aa:audience; B stores it against exactly
// that grant's received post, from that actor. The user then unlikes it
// through A's real DELETE /posts/{id}/like: A sends the Undo naming that
// Like under the same aa:audience, and B marks it undone. B's own
// authenticated read (GET /federation/received-posts/{id}, no-store) shows
// conversation_like_count 0 before the Like, 1 once it is stored and 0
// again after the Undo; a second post A shares with B peer-wide at view
// scope reads without its conversation and without the count.
//
// TestTwoStack_ConversationLikeNeedsTheSnapshot: the post has comments
// off (A's real PATCH) when it is granted to B at comment scope, so B
// acknowledges a share-only aa:Share and holds no snapshot. A like through
// A's real API is then addressed to no one, and B stores nothing. The
// author's edit (A's real PATCH, comments still off) sends the snapshot
// under that grant as a revision; B holds it, and a new like is sent and
// stored under that grant.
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
	"strconv"
	"testing"

	"github.com/google/uuid"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/peer"
)

func TestTwoStack_ConversationLikeAndUndo(t *testing.T) {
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

	post := publicPostOnA(t, c)
	share := shareOnA(t, c, post, peerBonA, "comment")
	var grant string
	if err := c.a.pool.QueryRow(ctx, `SELECT a.activity_uri FROM federation_shares s JOIN activities a ON a.id = s.granted_activity_id
		 WHERE s.id = $1`, share).Scan(&grant); err != nil {
		t.Fatal(err)
	}
	outboxOnA(t, c, grant, "sent")
	eventually(t, "B holds the bootstrap snapshot", func() bool {
		var n int
		_ = c.b.pool.QueryRow(ctx, `SELECT count(*) FROM federation_received_posts WHERE grant_activity_uri = $1`, grant).Scan(&n)
		return n == 1
	})
	var actor string
	if err := c.a.pool.QueryRow(ctx, `SELECT $1::text || '/users/' || username FROM "user" WHERE ref = $2`, c.a.url, c.a.admin).Scan(&actor); err != nil {
		t.Fatal(err)
	}
	peerAonB := c.peerID(c.b, c.a)
	receivedID := receivedPostOnB(t, c, peerAonB, c.a.url+"/posts/"+post.String())
	if visible, count := likeCountOnB(t, c, receivedID); !visible || count == nil || *count != 0 {
		t.Fatalf("B's read before the Like: visible %v, count %s; want a visible 0", visible, countText(count))
	}

	for i := 0; i < 2; i++ { // a repeated like records nothing more
		if st := c.api(c.a, http.MethodPost, "/posts/"+post.String()+"/like", nil, nil); st != http.StatusNoContent {
			t.Fatalf("POST like on A: %d", st)
		}
	}
	var like string
	var likes int
	if err := c.a.pool.QueryRow(ctx, `SELECT max(activity_uri), count(*) FROM activities
		 WHERE activity_type = 'Like' AND object_local_id = $1 AND payload ? '`+federation.LocalLikeIDKey+`'`, post.String()).Scan(&like, &likes); err != nil || likes != 1 {
		t.Fatalf("A recorded %d Likes (%v); want one", likes, err)
	}
	outboxOnA(t, c, like, "sent")
	type received struct {
		grant, actor string
		undone       bool
	}
	read := func() (received, bool) {
		var r received
		err := c.b.pool.QueryRow(ctx, `SELECT grant_activity_uri, actor_uri, undone_at IS NOT NULL
			 FROM federation_received_conversation_likes WHERE activity_uri = $1`, like).Scan(&r.grant, &r.actor, &r.undone)
		return r, err == nil
	}
	eventually(t, "B stores the Like", func() bool { r, ok := read(); return ok && !r.undone })
	if r, _ := read(); r.grant != grant || r.actor != actor {
		t.Fatalf("B stored the Like under %q from %q; want %s from %s", r.grant, r.actor, grant, actor)
	}
	if visible, count := likeCountOnB(t, c, receivedID); !visible || count == nil || *count != 1 {
		t.Fatalf("B's read after the Like: visible %v, count %s; want 1", visible, countText(count))
	}

	if st := c.api(c.a, http.MethodDelete, "/posts/"+post.String()+"/like", nil, nil); st != http.StatusNoContent {
		t.Fatalf("DELETE like on A: %d", st)
	}
	var undo string
	if err := c.a.pool.QueryRow(ctx, `SELECT activity_uri FROM activities WHERE activity_type = 'Undo' AND object_uri = $1`, like).Scan(&undo); err != nil {
		t.Fatalf("A recorded no Undo naming the Like: %v", err)
	}
	outboxOnA(t, c, undo, "sent")
	eventually(t, "B marks the Like undone", func() bool { r, ok := read(); return ok && r.undone })
	var by string
	if err := c.b.pool.QueryRow(ctx, `SELECT COALESCE(undo_activity_uri, '') FROM federation_received_conversation_likes WHERE activity_uri = $1`,
		like).Scan(&by); err != nil || by != undo {
		t.Fatalf("B's Like undone by %q (%v); want %s", by, err, undo)
	}
	if visible, count := likeCountOnB(t, c, receivedID); !visible || count == nil || *count != 0 {
		t.Fatalf("B's read after the Undo: visible %v, count %s; want 0", visible, countText(count))
	}
	// What B received under the grant: the Like of the post and the Undo of
	// the Like, aa:audience the grant, nothing of A's local record.
	for _, id := range []string{like, undo} {
		var audience, object string
		var local bool
		if err := c.b.pool.QueryRow(ctx, `SELECT envelope_json ->> 'aa:audience', envelope_json ->> 'object',
		        envelope_json ? 'like_id' OR envelope_json ? 'post_title' OR envelope_json ? 'target_post_id'
		   FROM federation_inbox WHERE activity_uri = $1`, id).Scan(&audience, &object, &local); err != nil {
			t.Fatal(err)
		}
		want := c.a.url + "/posts/" + post.String()
		if id == undo {
			want = like
		}
		if audience != grant || object != want || local {
			t.Fatalf("%s received under %q of %q (local members %v)", id, audience, object, local)
		}
	}

	// A live peer-wide view grant: B reads the post without its
	// conversation, and the count is omitted, not zero.
	viewPost := publicPostOnA(t, c)
	shareOnA(t, c, viewPost, peerBonA, "view")
	viewReceived := receivedPostOnB(t, c, peerAonB, c.a.url+"/posts/"+viewPost.String())
	if n := c.countRows(c.b, `SELECT count(*) FROM federation_received_posts rp JOIN federation_inbound_grants g
		 ON g.peer_id = rp.peer_id AND g.grant_activity_uri = rp.grant_activity_uri
		 WHERE rp.id = $1 AND g.state = 'live' AND g.scope = 'view' AND g.target_user_uri IS NULL`, viewReceived); n != 1 {
		t.Fatalf("B's view-only snapshot is under %d live peer-wide view grants, want 1", n)
	}
	if visible, count := likeCountOnB(t, c, viewReceived); visible || count != nil {
		t.Fatalf("B's read under the view grant: visible %v, count %s; want no conversation and no count", visible, countText(count))
	}
}

// countText is conversation_like_count as a failure message shows it.
func countText(n *int) string {
	if n == nil {
		return "omitted"
	}
	return strconv.Itoa(*n)
}

// likeCountOnB is B's admin's read of received post id through B's real
// API: whether its conversation is visible and conversation_like_count, nil
// when the answer omits it. The answer must be a no-store 200.
func likeCountOnB(t *testing.T, c *cluster, id uuid.UUID) (bool, *int) {
	t.Helper()
	st, raw, cc := getOnBAs(t, c, c.b.token, "/federation/received-posts/"+id.String())
	if st != http.StatusOK || cc != "no-store" {
		t.Fatalf("B's read of %s: %d, Cache-Control %q: %s", id, st, cc, raw)
	}
	var out struct {
		Visible bool `json:"conversation_visible"`
		Count   *int `json:"conversation_like_count"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("B's read of %s: %v: %s", id, err, raw)
	}
	return out.Visible, out.Count
}

// likeOnA likes post through A's real API and returns the Like A recorded
// for it once A's dispatcher has handled it, with the number of outbox
// rows A queued for it.
func likeOnA(t *testing.T, c *cluster, post uuid.UUID) (string, int) {
	t.Helper()
	ctx := context.Background()
	if st := c.api(c.a, http.MethodPost, "/posts/"+post.String()+"/like", nil, nil); st != http.StatusNoContent {
		t.Fatalf("POST like on A: %d", st)
	}
	var like string
	var id uuid.UUID
	if err := c.a.pool.QueryRow(ctx, `SELECT activity_uri, id FROM activities
		 WHERE activity_type = 'Like' AND object_local_id = $1 AND payload ? '`+federation.LocalLikeIDKey+`'
		 ORDER BY created_at DESC, id DESC LIMIT 1`, post.String()).Scan(&like, &id); err != nil {
		t.Fatal(err)
	}
	eventually(t, "A dispatched the Like", func() bool {
		var pending bool
		_ = c.a.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM federation_dispatch_work WHERE activity_id = $1)`, id).Scan(&pending)
		return !pending
	})
	var rows int
	if err := c.a.pool.QueryRow(ctx, `SELECT count(*) FROM federation_outbox WHERE activity_id = $1`, id).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	return like, rows
}

func TestTwoStack_ConversationLikeNeedsTheSnapshot(t *testing.T) {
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

	post := publicPostOnA(t, c)
	revisePostOnA(t, c, post, map[string]any{"comments_enabled": false})
	share := shareOnA(t, c, post, peerBonA, "comment")
	var grant string
	if err := c.a.pool.QueryRow(ctx, `SELECT a.activity_uri FROM federation_shares s JOIN activities a ON a.id = s.granted_activity_id
		 WHERE s.id = $1`, share).Scan(&grant); err != nil {
		t.Fatal(err)
	}
	outboxOnA(t, c, grant, "sent")
	var carried bool
	if err := c.a.pool.QueryRow(ctx, `SELECT d.carried_snapshot FROM federation_conversation_snapshot_deliveries d
		 JOIN activities a ON a.id = d.activity_id WHERE a.activity_uri = $1`, grant).Scan(&carried); err != nil || carried {
		t.Fatalf("the grant's aa:Share carried a snapshot: %v (%v); want share-only", carried, err)
	}
	receivedUnder := func() int {
		var n int
		_ = c.b.pool.QueryRow(ctx, `SELECT count(*) FROM federation_received_posts WHERE grant_activity_uri = $1`, grant).Scan(&n)
		return n
	}
	if n := receivedUnder(); n != 0 {
		t.Fatalf("B holds %d snapshots under a share-only grant", n)
	}

	stale, rows := likeOnA(t, c, post)
	if rows != 0 {
		t.Fatalf("A queued the Like under a share-only grant to %d peers", rows)
	}
	var stored int
	if err := c.b.pool.QueryRow(ctx, `SELECT count(*) FROM federation_received_conversation_likes WHERE grant_activity_uri = $1`, grant).Scan(&stored); err != nil || stored != 0 {
		t.Fatalf("B stored %d Likes (%v) under a share-only grant", stored, err)
	}

	rev := revisePostOnA(t, c, post, map[string]any{"title": "Harbour at night"})
	outboxOnA(t, c, rev, "sent")
	eventually(t, "B holds the revision's snapshot under the grant", func() bool { return receivedUnder() == 1 })

	if st := c.api(c.a, http.MethodDelete, "/posts/"+post.String()+"/like", nil, nil); st != http.StatusNoContent {
		t.Fatalf("DELETE like on A: %d", st)
	}
	like, rows := likeOnA(t, c, post)
	if like == stale || rows != 1 {
		t.Fatalf("the new Like %s was queued to %d peers; want one, not %s", like, rows, stale)
	}
	outboxOnA(t, c, like, "sent")
	eventually(t, "B stores the Like under the grant", func() bool {
		var n int
		_ = c.b.pool.QueryRow(ctx, `SELECT count(*) FROM federation_received_conversation_likes
			 WHERE activity_uri = $1 AND grant_activity_uri = $2 AND undone_at IS NULL`, like, grant).Scan(&n)
		return n == 1
	})
}
