// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// #1608: users of B like a post A shared with B, and withdraw the Like,
// through B's own API, and A applies both, on two production servers.
//
// A's author creates a public post through A's real API and grants it to
// B peer-wide at comment scope (a snapshot is sent only then); B holds the
// received post. B's signed-in users call
// POST and DELETE /federation/received-posts/{id}/like. B records each
// Like as that user's federation v1 Like (#1611) with the received
// record's target, peer and author, and each withdrawal as the v1 Undo of
// that Like (#1572); B's own outbox sends them to A alone, and A's own
// inbox applies them: one like row per user, the post's like_count, one
// notification per Like created. B keeps no local like or count.
//
// GET /federation/received-posts/{id}/like reads the caller's own state
// only once the post is readable, through the same production server.
//
// Covered: refusals that record nothing (anonymous 401, no posts.like
// 403, an unknown id 404); a repeated Like and a repeated withdrawal that
// change nothing; a second account's own Like; a re-Like after a
// withdrawal, with a new id; after the share is revoked, a Like refused
// with the bytes of an unknown id while a withdrawal still reaches A;
// then a view-scope regrant under which a Like is authorised and applied.
//
// Test-only, labelled where installed: TEST-ONLY ADVERTISEMENT of
// conversation-1 (received posts exist only under it, and production does
// not advertise it); the TEST-ONLY key bootstrap of the comment gate (a
// Like is sent encrypted to the post's author or not at all, and key
// exchange is not #1608).
package twostack_test

import (
	"bytes"
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/peer"
)

func TestTwoStack_ReceivedPostLike(t *testing.T) {
	// TEST-ONLY ADVERTISEMENT of conversation-1, before the handshake.
	prev := append(peer.CapabilitySet(nil), peer.KnownCapabilities...)
	peer.KnownCapabilities = append(peer.KnownCapabilities, peer.PeerCapability(federation.ProfileConversation1))
	t.Cleanup(func() { peer.KnownCapabilities = prev })
	c := newCluster(t)
	ctx := context.Background()
	peerBonA, peerAonB := c.peerID(c.a, c.b), c.peerID(c.b, c.a)
	var adminName string
	if err := c.a.pool.QueryRow(ctx, `SELECT username FROM "user" WHERE ref = $1`, c.a.admin).Scan(&adminName); err != nil {
		t.Fatal(err)
	}
	adminURIOnA := c.a.url + "/users/" + adminName
	bob, bobURI, bobTok := userOnB(t, c, "bob", true)
	carol, carolURI, carolTok := userOnB(t, c, "carol", true)
	plain, _, plainTok := userOnB(t, c, "plain", false)
	// TEST-ONLY key bootstrap, as the comment gate's: each user's own
	// encryption key and each side's cache of the other's public key.
	adminPub := encKey(t, c.a, c.a.admin)
	cacheRemoteKey(t, c.b, peerAonB, adminURIOnA, adminPub)
	cacheRemoteKey(t, c.a, peerBonA, bobURI, encKey(t, c.b, bob))
	cacheRemoteKey(t, c.a, peerBonA, carolURI, encKey(t, c.b, carol))
	c.runWorkers(c.a)
	c.runWorkers(c.b)

	post := publicPostOnA(t, c)
	postURI := c.a.url + "/posts/" + post.String()
	shareID := shareOnA(t, c, post, peerBonA, "comment")
	received := receivedPostOnB(t, c, peerAonB, postURI)
	likePath := "/federation/received-posts/" + received.String() + "/like"

	// onA is A's state of the post: actor's like rows (from B), its
	// like_count and its author's Like notifications.
	onA := func(actor string) (rows, count, notes int) {
		return c.countRows(c.a, `SELECT count(*) FROM likes WHERE target_kind = 'post' AND target_id = $1 AND peer_id = $2 AND actor_uri = $3`,
				post, peerBonA, actor),
			c.countRows(c.a, `SELECT like_count FROM posts WHERE id = $1`, post),
			c.countRows(c.a, `SELECT count(*) FROM notifications WHERE verb = 'post.like' AND target_id = $1`, post.String())
	}
	wantOnA := func(t *testing.T, actor string, rows, count, notes int) {
		t.Helper()
		if r, n, k := onA(actor); r != rows || n != count || k != notes {
			t.Fatalf("A holds %d like rows of %s, like_count %d, %d notifications; want %d, %d, %d", r, actor, n, k, rows, count, notes)
		}
	}
	// recorded counts the Likes and Undos B recorded for its three users,
	// and their outbox rows.
	recorded := func() (likes, undos, rows int) {
		return c.countRows(c.b, `SELECT count(*) FROM activities WHERE actor_user_ref IN ($1, $2, $3) AND activity_type = 'Like'`, bob, carol, plain),
			c.countRows(c.b, `SELECT count(*) FROM activities WHERE actor_user_ref IN ($1, $2, $3) AND activity_type = 'Undo'`, bob, carol, plain),
			c.countRows(c.b, `SELECT count(*) FROM federation_outbox o JOIN activities a ON a.id = o.activity_id
				 WHERE a.actor_user_ref IN ($1, $2, $3)`, bob, carol, plain)
	}
	call := func(t *testing.T, what, token, method, path string, wantStatus int) []byte {
		t.Helper()
		st, raw, cc := onBAs(t, c, token, method, path, nil)
		if st != wantStatus || cc != "no-store" {
			t.Fatalf("%s: %d (Cache-Control %q) %s, want %d no-store", what, st, cc, raw, wantStatus)
		}
		return raw
	}
	unchanged := func(t *testing.T, what, token, method, path string, wantStatus int) []byte {
		t.Helper()
		l, u, r := recorded()
		raw := call(t, what, token, method, path, wantStatus)
		if l2, u2, r2 := recorded(); l2 != l || u2 != u || r2 != r {
			t.Fatalf("%s recorded something on B: Likes %d -> %d, Undos %d -> %d, outbox rows %d -> %d", what, l, l2, u, u2, r, r2)
		}
		return raw
	}
	// newest is actor's newest activity of type on B.
	newest := func(t *testing.T, actor int64, typ string) string {
		t.Helper()
		var uri string
		if err := c.b.pool.QueryRow(ctx, `SELECT activity_uri FROM activities WHERE actor_user_ref = $1 AND activity_type = $2
			 ORDER BY created_at DESC, id DESC LIMIT 1`, actor, typ).Scan(&uri); err != nil {
			t.Fatal(err)
		}
		return uri
	}
	// sentToAOnly waits for B to send activity to A and checks it has no
	// other delivery row.
	sentToAOnly := func(t *testing.T, activity string) {
		t.Helper()
		eventually(t, "B sends "+activity+" to A", func() bool {
			return c.countRows(c.b, `SELECT count(*) FROM federation_outbox o JOIN activities a ON a.id = o.activity_id
				 WHERE a.activity_uri = $1 AND o.peer_id = $2 AND o.status = 'sent'`, activity, peerAonB) == 1
		})
		if n := c.countRows(c.b, `SELECT count(*) FROM federation_outbox o JOIN activities a ON a.id = o.activity_id WHERE a.activity_uri = $1`, activity); n != 1 {
			t.Fatalf("%d outbox rows for %s, want 1 (A)", n, activity)
		}
	}
	// likedState is GET .../like for token: 200, no-store, the caller's
	// own state; it records nothing.
	likedState := func(t *testing.T, what, token string, liked bool) {
		t.Helper()
		raw := unchanged(t, what, token, http.MethodGet, likePath, http.StatusOK)
		want := `{"liked":false}`
		if liked {
			want = `{"liked":true}`
		}
		if strings.TrimSpace(string(raw)) != want {
			t.Fatalf("%s: %s, want %s", what, raw, want)
		}
	}
	likesOnB := func(user int64) (active, all int) {
		return c.countRows(c.b, `SELECT count(*) FROM federation_received_post_likes WHERE actor_user_ref = $1 AND withdrawn_at IS NULL`, user),
			c.countRows(c.b, `SELECT count(*) FROM federation_received_post_likes WHERE actor_user_ref = $1`, user)
	}

	notFound := `{"error":"received post not found"}`
	var unknownBody []byte
	t.Run("anonymous, no capability and an unknown id record nothing", func(t *testing.T) {
		unchanged(t, "anonymous Like", "", http.MethodPost, likePath, http.StatusUnauthorized)
		unchanged(t, "anonymous withdrawal", "", http.MethodDelete, likePath, http.StatusUnauthorized)
		unchanged(t, "anonymous Like state", "", http.MethodGet, likePath, http.StatusUnauthorized)
		unchanged(t, "no posts.like", plainTok, http.MethodPost, likePath, http.StatusForbidden)
		unknownBody = unchanged(t, "unknown id", bobTok, http.MethodPost, "/federation/received-posts/"+uuid.NewString()+"/like", http.StatusNotFound)
		if strings.TrimSpace(string(unknownBody)) != notFound {
			t.Fatalf("unknown id: %s, want %s", unknownBody, notFound)
		}
		if raw := unchanged(t, "Like state of an unknown id", bobTok, http.MethodGet, "/federation/received-posts/"+uuid.NewString()+"/like", http.StatusNotFound); !bytes.Equal(raw, unknownBody) {
			t.Fatalf("Like state of an unknown id: %s, want %s", raw, unknownBody)
		}
		likedState(t, "bob's state before any Like", bobTok, false)
		// Reading the state needs no posts.like.
		likedState(t, "plain's state", plainTok, false)
		// A withdrawal with nothing to withdraw, through a real or an
		// unknown id, is the same 204.
		unchanged(t, "withdrawal with no Like", bobTok, http.MethodDelete, likePath, http.StatusNoContent)
		unchanged(t, "withdrawal through an unknown id", bobTok, http.MethodDelete, "/federation/received-posts/"+uuid.NewString()+"/like", http.StatusNoContent)
		wantOnA(t, bobURI, 0, 0, 0)
	})

	var firstLike string
	t.Run("B's user likes through B's API; A applies it once, with one notification; a repeat changes nothing", func(t *testing.T) {
		call(t, "Like", bobTok, http.MethodPost, likePath, http.StatusNoContent)
		firstLike = newest(t, bob, "Like")
		// B: bob's v1 Like of the post's URI on A, to its author there,
		// bound to the peer the post came from.
		var actorURI, object, to, boundPeer, target string
		var toCount int
		if err := c.b.pool.QueryRow(ctx, `SELECT actor_uri, object_uri, to_uris->>0, jsonb_array_length(to_uris), payload->>'target_peer_id', payload->>'target_uri'
			 FROM activities WHERE activity_uri = $1`, firstLike).Scan(&actorURI, &object, &to, &toCount, &boundPeer, &target); err != nil {
			t.Fatal(err)
		}
		if actorURI != bobURI || object != postURI || target != postURI || to != adminURIOnA || toCount != 1 || boundPeer != peerAonB.String() {
			t.Fatalf("B recorded actor %s object %s target %s to %s (%d) peer %s", actorURI, object, target, to, toCount, boundPeer)
		}
		var stored string
		if err := c.b.pool.QueryRow(ctx, `SELECT like_activity_uri FROM federation_received_post_likes
			 WHERE actor_user_ref = $1 AND peer_id = $2 AND object_uri = $3 AND author_uri = $4 AND withdrawn_at IS NULL`,
			bob, peerAonB, postURI, adminURIOnA).Scan(&stored); err != nil || stored != firstLike {
			t.Fatalf("B's Like state: %q (%v), want %s", stored, err, firstLike)
		}
		// The bound peer is not a wire member.
		var payload []byte
		if err := c.b.pool.QueryRow(ctx, `SELECT payload FROM activities WHERE activity_uri = $1`, firstLike).Scan(&payload); err != nil {
			t.Fatal(err)
		}
		if wire, err := federation.WireMembers(federation.ActivityLike, "post", payload, func(string) bool { return true }); err != nil || len(wire) != 0 {
			t.Fatalf("the Like's wire members: %v (%v), want none", wire, err)
		}
		sentToAOnly(t, firstLike)
		if got := settledOnA(t, c, firstLike); got != "processed" {
			t.Fatalf("A: %s", got)
		}
		wantOnA(t, bobURI, 1, 1, 1)
		likedState(t, "bob's state after his Like", bobTok, true)
		likedState(t, "carol's state: bob's Like is not hers", carolTok, false)

		unchanged(t, "repeated Like", bobTok, http.MethodPost, likePath, http.StatusNoContent)
		if a, all := likesOnB(bob); a != 1 || all != 1 {
			t.Fatalf("bob's Likes on B: %d active, %d in all", a, all)
		}
		wantOnA(t, bobURI, 1, 1, 1)
		// B keeps no local like of anything here and counts nothing.
		if n := c.countRows(c.b, `SELECT count(*) FROM likes WHERE user_ref IN ($1, $2) OR target_id IN ($3, $4)`, bob, carol, post, received); n != 0 {
			t.Fatalf("B holds %d local likes of these users, this post or its received record", n)
		}
		if n := c.countRows(c.b, `SELECT count(*) FROM posts WHERE id IN ($1, $2)`, post, received); n != 0 {
			t.Fatalf("B wrote the received post into its posts table (%d)", n)
		}
	})

	t.Run("a second account's Like is its own", func(t *testing.T) {
		call(t, "carol's Like", carolTok, http.MethodPost, likePath, http.StatusNoContent)
		like := newest(t, carol, "Like")
		sentToAOnly(t, like)
		if got := settledOnA(t, c, like); got != "processed" {
			t.Fatalf("A: %s", got)
		}
		wantOnA(t, carolURI, 1, 2, 2)
		wantOnA(t, bobURI, 1, 2, 2)
	})

	t.Run("bob withdraws: A retracts his Like only, the Undo naming his Like; a repeat changes nothing", func(t *testing.T) {
		call(t, "withdrawal", bobTok, http.MethodDelete, likePath, http.StatusNoContent)
		undo := newest(t, bob, "Undo")
		var object, to, kind string
		var toCount int
		var hasPostID bool
		if err := c.b.pool.QueryRow(ctx, `SELECT object_uri, to_uris->>0, jsonb_array_length(to_uris), payload->>'target_type', payload ? 'target_post_id'
			 FROM activities WHERE activity_uri = $1`, undo).Scan(&object, &to, &toCount, &kind, &hasPostID); err != nil {
			t.Fatal(err)
		}
		if object != firstLike || to != adminURIOnA || toCount != 1 || kind != "Like" || hasPostID {
			t.Fatalf("B's Undo: object %s to %s (%d) type %s target_post_id %v; want %s to %s", object, to, toCount, kind, hasPostID, firstLike, adminURIOnA)
		}
		var recordedUndo string
		if err := c.b.pool.QueryRow(ctx, `SELECT undo_activity_uri FROM federation_received_post_likes WHERE like_activity_uri = $1`,
			firstLike).Scan(&recordedUndo); err != nil || recordedUndo != undo {
			t.Fatalf("B's withdrawn state: %q (%v), want %s", recordedUndo, err, undo)
		}
		sentToAOnly(t, undo)
		if got := settledOnA(t, c, undo); got != "processed" {
			t.Fatalf("A: %s", got)
		}
		wantOnA(t, bobURI, 0, 1, 2)
		wantOnA(t, carolURI, 1, 1, 2)
		likedState(t, "bob's state after his withdrawal", bobTok, false)
		likedState(t, "carol's state after bob's withdrawal", carolTok, true)

		unchanged(t, "repeated withdrawal", bobTok, http.MethodDelete, likePath, http.StatusNoContent)
		if a, all := likesOnB(bob); a != 0 || all != 1 {
			t.Fatalf("bob's Likes on B: %d active, %d in all", a, all)
		}
		if a, _ := likesOnB(carol); a != 1 {
			t.Fatalf("carol's Like on B: %d active, want 1", a)
		}
	})

	t.Run("a Like after the withdrawal is a new Like with a new id", func(t *testing.T) {
		call(t, "re-Like", bobTok, http.MethodPost, likePath, http.StatusNoContent)
		again := newest(t, bob, "Like")
		if again == firstLike {
			t.Fatalf("the re-Like reused the first Like's id %s", again)
		}
		sentToAOnly(t, again)
		if got := settledOnA(t, c, again); got != "processed" {
			t.Fatalf("A: %s", got)
		}
		wantOnA(t, bobURI, 1, 2, 3)
		if a, all := likesOnB(bob); a != 1 || all != 2 {
			t.Fatalf("bob's Likes on B: %d active, %d in all", a, all)
		}
	})

	t.Run("after a revoke: a Like is 404 with the bytes of an unknown id; a withdrawal still reaches A", func(t *testing.T) {
		if st := c.api(c.a, http.MethodDelete, "/admin/federation/shares/"+shareID.String(), nil, nil); st != http.StatusNoContent {
			t.Fatalf("revoke: %d", st)
		}
		eventually(t, "B ends the grant", func() bool {
			return c.countRows(c.b, `SELECT count(*) FROM federation_inbound_grants WHERE peer_id = $1 AND object_uri = $2 AND state = 'live'`,
				peerAonB, postURI) == 0
		})
		// carol withdraws first, so a Like of hers would be a new one.
		call(t, "carol's withdrawal after the revoke", carolTok, http.MethodDelete, likePath, http.StatusNoContent)
		undo := newest(t, carol, "Undo")
		sentToAOnly(t, undo)
		if got := settledOnA(t, c, undo); got != "processed" {
			t.Fatalf("A: %s", got)
		}
		wantOnA(t, carolURI, 0, 1, 3)
		wantOnA(t, bobURI, 1, 1, 3)
		raw := unchanged(t, "carol's Like after the revoke", carolTok, http.MethodPost, likePath, http.StatusNotFound)
		if !bytes.Equal(raw, unknownBody) {
			t.Fatalf("revoked answer %s differs from an unknown id's %s", raw, unknownBody)
		}
		// bob still has a Like recorded, but the post is not readable: his
		// state is the same 404, and nothing of it is read.
		if raw := unchanged(t, "bob's Like state after the revoke", bobTok, http.MethodGet, likePath, http.StatusNotFound); !bytes.Equal(raw, unknownBody) {
			t.Fatalf("Like state after the revoke: %s, want %s", raw, unknownBody)
		}
	})

	t.Run("a view-scope regrant authorises a Like, and A applies it", func(t *testing.T) {
		shareOnA(t, c, post, peerBonA, "view")
		eventually(t, "B shows the post again under the view regrant", func() bool {
			st, _, _ := onBAs(t, c, carolTok, http.MethodGet, "/federation/received-posts/"+received.String(), nil)
			return st == http.StatusOK
		})
		if n := c.countRows(c.b, `SELECT count(*) FROM federation_inbound_grants WHERE peer_id = $1 AND object_uri = $2 AND state = 'live' AND scope = 'view'`,
			peerAonB, postURI); n != 1 {
			t.Fatalf("%d live view grants of the post on B, want 1", n)
		}
		if n := c.countRows(c.b, `SELECT count(*) FROM federation_inbound_grants WHERE peer_id = $1 AND object_uri = $2 AND state = 'live' AND scope <> 'view'`,
			peerAonB, postURI); n != 0 {
			t.Fatalf("%d live grants above view on B, want 0", n)
		}
		call(t, "carol's Like under view", carolTok, http.MethodPost, likePath, http.StatusNoContent)
		like := newest(t, carol, "Like")
		sentToAOnly(t, like)
		if got := settledOnA(t, c, like); got != "processed" {
			t.Fatalf("A: %s", got)
		}
		wantOnA(t, carolURI, 1, 2, 4)
		likedState(t, "carol's state under view", carolTok, true)
		likedState(t, "bob's state under view: his Like from before the revoke", bobTok, true)
		if l, u, _ := recorded(); l != 4 || u != 2 {
			t.Fatalf("B recorded %d Likes and %d Undos in all, want 4 and 2", l, u)
		}
	})
}
