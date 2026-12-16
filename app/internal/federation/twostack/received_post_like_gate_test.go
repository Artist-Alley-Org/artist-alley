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
// then a view-scope regrant under which a Like is authorised and applied;
// and a new post whose first and only share is peer-wide at view scope,
// whose bootstrap carries its own snapshot bound to that grant: B shows
// it without its conversation and refuses a comment, A sends its own
// comment to nobody under that grant, and B's Like is applied on A once;
// and a view regrant of a grant that was sent with no snapshot (the post
// took no comments then), which carries the snapshot the chain never had
// and is listed once. Last, ADR 0108's retraction surface: after every
// share of the post ended and its snapshot is gone on B, each user lists
// only their own Likes not withdrawn (GET
// /federation/received-post-contributions/likes, newest first, paged)
// and withdraws one by its record id (DELETE .../likes/{id}): another
// account's id, an unknown id and a repeat are the same empty 204 and
// record nothing; the owner's withdrawal is one Undo of the original Like
// that B sends to A alone, as the Like was; and the snapshot route still
// withdraws a Like of a post that is still shared.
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
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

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
			c.countRows(c.a, `SELECT count(*) FROM notifications WHERE verb = 'like_on_my_post' AND target_id = $1`, post.String())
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

	// A new post whose first and only share is peer-wide at view scope: no
	// earlier comment-scope share, snapshot or regrant. The bootstrap
	// aa:Share carries its own aa:post, bound to that grant; B shows the
	// post without its conversation, refuses a comment, applies a Like on A,
	// and A sends its own comment on the post to nobody under that grant.
	t.Run("a fresh view-only share carries its own snapshot: shown, liked once, no conversation", func(t *testing.T) {
		fresh := publicPostOnA(t, c)
		freshURI := c.a.url + "/posts/" + fresh.String()
		if n := c.countRows(c.a, `SELECT count(*) FROM federation_shares WHERE object_kind = 'post' AND object_id = $1`, fresh); n != 0 {
			t.Fatalf("%d shares of the new post before its view share", n)
		}
		share := shareOnA(t, c, fresh, peerBonA, "view")
		var grantURI string
		if err := c.a.pool.QueryRow(ctx, `SELECT a.activity_uri FROM federation_shares s JOIN activities a ON a.id = s.granted_activity_id
			 WHERE s.id = $1 AND s.scope = 'view' AND s.target_user_url IS NULL AND s.revoked_at IS NULL`, share).Scan(&grantURI); err != nil {
			t.Fatalf("A's peer-wide view share: %v", err)
		}
		if n := c.countRows(c.a, `SELECT count(*) FROM federation_shares WHERE object_kind = 'post' AND object_id = $1`, fresh); n != 1 {
			t.Fatalf("%d shares of the new post, want only its view share", n)
		}

		// The snapshot is B's received post of exactly that grant, a live
		// peer-wide view grant.
		id := receivedPostOnB(t, c, peerAonB, freshURI)
		var bound, scope, state string
		var target *string
		if err := c.b.pool.QueryRow(ctx, `SELECT rp.grant_activity_uri, g.scope, g.state, g.target_user_uri
			 FROM federation_received_posts rp
			 JOIN federation_inbound_grants g ON g.peer_id = rp.peer_id AND g.grant_activity_uri = rp.grant_activity_uri
			 WHERE rp.id = $1`, id).Scan(&bound, &scope, &state, &target); err != nil {
			t.Fatal(err)
		}
		if bound != grantURI || scope != "view" || state != "live" || target != nil {
			t.Fatalf("B's snapshot bound to %s (%s, %s, target %v), want A's view grant %s, live, peer-wide", bound, scope, state, target, grantURI)
		}
		if n := c.countRows(c.b, `SELECT count(*) FROM federation_received_posts WHERE peer_id = $1 AND object_uri = $2`, peerAonB, freshURI); n != 1 {
			t.Fatalf("B holds %d snapshots of the new post, want 1", n)
		}

		// The holder reads the post, without its conversation.
		st, raw, cc := onBAs(t, c, bobTok, http.MethodGet, "/federation/received-posts/"+id.String(), nil)
		var detail struct {
			Post struct {
				ObjectURI string `json:"object_uri"`
			} `json:"post"`
			ConversationVisible bool              `json:"conversation_visible"`
			Comments            []json.RawMessage `json:"comments"`
		}
		if st != http.StatusOK || cc != "no-store" || json.Unmarshal(raw, &detail) != nil {
			t.Fatalf("read: %d (Cache-Control %q) %s", st, cc, raw)
		}
		if detail.Post.ObjectURI != freshURI || detail.ConversationVisible || len(detail.Comments) != 0 {
			t.Fatalf("B shows %+v", detail)
		}

		// Commenting through the endpoint is refused: view scope.
		creates := c.countRows(c.b, `SELECT count(*) FROM activities WHERE actor_user_ref = $1 AND activity_type = 'Create'`, bob)
		if st, raw, _ := onBAs(t, c, bobTok, http.MethodPost, "/federation/received-posts/"+id.String()+"/comments", map[string]any{"body": "under view"}); st != http.StatusForbidden {
			t.Fatalf("comment under view: %d %s, want 403", st, raw)
		}
		if n := c.countRows(c.b, `SELECT count(*) FROM activities WHERE actor_user_ref = $1 AND activity_type = 'Create'`, bob); n != creates {
			t.Fatalf("a refused comment recorded %d Creates", n-creates)
		}

		// A's own comment on the post is not sent under the view grant.
		_, create := commentOnA(t, c, fresh, nil, "Origin comment under a view share")
		var reason string
		eventually(t, "A resolves its comment", func() bool {
			return c.a.pool.QueryRow(ctx, `SELECT e.metadata->>'reason' FROM audit_events e
				JOIN activities a ON a.id::text = e.metadata->>'activity_id'
				WHERE e.event_type = 'federation.emission.skipped' AND a.activity_uri = $1`, create).Scan(&reason) == nil
		})
		if reason != "recipient_set_empty" {
			t.Fatalf("A's comment: skipped %q, want recipient_set_empty", reason)
		}
		if n := c.countRows(c.a, `SELECT count(*) FROM federation_outbox o JOIN activities a ON a.id = o.activity_id WHERE a.activity_uri = $1`, create); n != 0 {
			t.Fatalf("A queued %d deliveries of its comment", n)
		}
		if n := c.countRows(c.b, `SELECT count(*) FROM federation_inbox WHERE activity_uri = $1`, create); n != 0 {
			t.Fatalf("B received A's comment (%d)", n)
		}

		// The holder's Like reaches A once, from B, by bob.
		freshLike := "/federation/received-posts/" + id.String() + "/like"
		call(t, "bob's Like of the new post", bobTok, http.MethodPost, freshLike, http.StatusNoContent)
		like := newest(t, bob, "Like")
		var object, boundPeer string
		if err := c.b.pool.QueryRow(ctx, `SELECT object_uri, payload->>'target_peer_id' FROM activities WHERE activity_uri = $1`, like).Scan(&object, &boundPeer); err != nil {
			t.Fatal(err)
		}
		if object != freshURI || boundPeer != peerAonB.String() {
			t.Fatalf("bob's Like: object %s peer %s, want %s and %s", object, boundPeer, freshURI, peerAonB)
		}
		sentToAOnly(t, like)
		if got := settledOnA(t, c, like); got != "processed" {
			t.Fatalf("A: %s", got)
		}
		var fromPeer uuid.UUID
		if err := c.a.pool.QueryRow(ctx, `SELECT peer_id FROM federation_inbox WHERE activity_uri = $1`, like).Scan(&fromPeer); err != nil || fromPeer != peerBonA {
			t.Fatalf("A received the Like from %s (%v), want B %s", fromPeer, err, peerBonA)
		}
		rows := c.countRows(c.a, `SELECT count(*) FROM likes WHERE target_kind = 'post' AND target_id = $1 AND peer_id = $2 AND actor_uri = $3`, fresh, peerBonA, bobURI)
		count := c.countRows(c.a, `SELECT like_count FROM posts WHERE id = $1`, fresh)
		notes := c.countRows(c.a, `SELECT count(*) FROM notifications WHERE verb = 'like_on_my_post' AND target_id = $1`, fresh.String())
		if rows != 1 || count != 1 || notes != 1 {
			t.Fatalf("A holds %d like rows, like_count %d, %d notifications for the new post; want 1, 1, 1", rows, count, notes)
		}
		if st, raw, _ := onBAs(t, c, bobTok, http.MethodGet, freshLike, nil); st != http.StatusOK || strings.TrimSpace(string(raw)) != `{"liked":true}` {
			t.Fatalf("bob's state of the new post: %d %s", st, raw)
		}
	})

	// A grant sent without a snapshot (the post took no comments then, so
	// it was not eligible) is followed by a view regrant of the eligible
	// post: the regrant supersedes it and carries the snapshot the chain
	// never had, and B lists the post once, as that snapshot.
	t.Run("a view regrant of a grant that had no snapshot carries one, listed once", func(t *testing.T) {
		later := publicPostOnA(t, c)
		laterURI := c.a.url + "/posts/" + later.String()
		if st := c.api(c.a, http.MethodPatch, "/posts/"+later.String(), map[string]any{"comments_enabled": false}, nil); st != http.StatusOK {
			t.Fatalf("turn comments off: %d", st)
		}
		first := shareOnA(t, c, later, peerBonA, "comment")
		var firstActivity string
		if err := c.a.pool.QueryRow(ctx, `SELECT a.activity_uri FROM federation_shares s JOIN activities a ON a.id = s.granted_activity_id WHERE s.id = $1`,
			first).Scan(&firstActivity); err != nil {
			t.Fatal(err)
		}
		eventually(t, "B applies the first grant", func() bool {
			return c.countRows(c.b, `SELECT count(*) FROM federation_inbound_grants WHERE peer_id = $1 AND grant_activity_uri = $2 AND state = 'live'`,
				peerAonB, firstActivity) == 1
		})
		if n := c.countRows(c.b, `SELECT count(*) FROM federation_received_posts WHERE peer_id = $1 AND object_uri = $2`, peerAonB, laterURI); n != 0 {
			t.Fatalf("B holds %d snapshots of a post shared while it took no comments", n)
		}
		// A allows one live share per tuple: the first is revoked, then the
		// post takes comments again and is regranted at view scope.
		if st := c.api(c.a, http.MethodDelete, "/admin/federation/shares/"+first.String(), nil, nil); st != http.StatusNoContent {
			t.Fatalf("revoke the first share: %d", st)
		}
		eventually(t, "B ends the first grant", func() bool {
			return c.countRows(c.b, `SELECT count(*) FROM federation_inbound_grants WHERE peer_id = $1 AND grant_activity_uri = $2 AND state = 'ended'`,
				peerAonB, firstActivity) == 1
		})
		if st := c.api(c.a, http.MethodPatch, "/posts/"+later.String(), map[string]any{"comments_enabled": true}, nil); st != http.StatusOK {
			t.Fatalf("turn comments on: %d", st)
		}
		regrant := shareOnA(t, c, later, peerBonA, "view")
		var regrantActivity string
		if err := c.a.pool.QueryRow(ctx, `SELECT a.activity_uri FROM federation_shares s JOIN activities a ON a.id = s.granted_activity_id WHERE s.id = $1`,
			regrant).Scan(&regrantActivity); err != nil {
			t.Fatal(err)
		}
		var id uuid.UUID
		eventually(t, "B stores the view regrant's own snapshot", func() bool {
			return c.b.pool.QueryRow(ctx, `SELECT rp.id FROM federation_received_posts rp
				 JOIN federation_inbound_grants g ON g.peer_id = rp.peer_id AND g.grant_activity_uri = rp.grant_activity_uri
				 WHERE rp.peer_id = $1 AND rp.grant_activity_uri = $2 AND g.state = 'live' AND g.scope = 'view'
				   AND g.supersedes_activity_uri = $3`, peerAonB, regrantActivity, firstActivity).Scan(&id) == nil
		})
		st, raw, _ := onBAs(t, c, bobTok, http.MethodGet, "/federation/received-posts", nil)
		var list struct {
			Items []struct {
				ID        uuid.UUID `json:"id"`
				ObjectURI string    `json:"object_uri"`
			} `json:"items"`
		}
		if st != http.StatusOK || json.Unmarshal(raw, &list) != nil {
			t.Fatalf("list: %d %s", st, raw)
		}
		var listed []uuid.UUID
		for _, it := range list.Items {
			if it.ObjectURI == laterURI {
				listed = append(listed, it.ID)
			}
		}
		if len(listed) != 1 || listed[0] != id {
			t.Fatalf("B lists %v for the post, want only %s", listed, id)
		}
		st, raw, _ = onBAs(t, c, bobTok, http.MethodGet, "/federation/received-posts/"+id.String(), nil)
		var detail struct {
			ConversationVisible bool `json:"conversation_visible"`
		}
		if st != http.StatusOK || json.Unmarshal(raw, &detail) != nil || detail.ConversationVisible {
			t.Fatalf("detail: %d %s", st, raw)
		}
	})

	// ADR 0108's retraction surface, on the first post: every share of it
	// ends on A, and B's received snapshot of it is gone. bob still has his
	// Like of it from before the first revoke (and his Like of the fresh
	// post), carol her Like under the view regrant.
	t.Run("own Likes: listed and withdrawn by record id after the share ended and the snapshot is gone", func(t *testing.T) {
		const own = "/federation/received-post-contributions/likes"
		// ledger is user's Like records on B not withdrawn, newest first.
		ledger := func(t *testing.T, user int64) []uuid.UUID {
			t.Helper()
			rows, err := c.b.pool.Query(ctx, `SELECT id FROM federation_received_post_likes WHERE actor_user_ref = $1 AND withdrawn_at IS NULL
				 ORDER BY liked_at DESC, id DESC`, user)
			if err != nil {
				t.Fatal(err)
			}
			defer rows.Close()
			out := []uuid.UUID{}
			for rows.Next() {
				var id uuid.UUID
				if err := rows.Scan(&id); err != nil {
					t.Fatal(err)
				}
				out = append(out, id)
			}
			return out
		}
		// page is one GET of the list: 200, no-store, nothing recorded,
		// each item exactly its id and liked_at, newest first.
		type item struct {
			ID      uuid.UUID `json:"id"`
			LikedAt time.Time `json:"liked_at"`
		}
		page := func(t *testing.T, what, token, query string) ([]uuid.UUID, string) {
			t.Helper()
			raw := unchanged(t, what, token, http.MethodGet, own+query, http.StatusOK)
			var body map[string]json.RawMessage
			if err := json.Unmarshal(raw, &body); err != nil {
				t.Fatalf("%s: %s (%v)", what, raw, err)
			}
			for k := range body {
				if k != "items" && k != "next_cursor" {
					t.Fatalf("%s: unexpected member %q in %s", what, k, raw)
				}
			}
			var members []map[string]json.RawMessage
			var items []item
			if json.Unmarshal(body["items"], &members) != nil || json.Unmarshal(body["items"], &items) != nil {
				t.Fatalf("%s: items %s", what, body["items"])
			}
			ids := []uuid.UUID{}
			for i, m := range members {
				if _, ok := m["id"]; !ok || len(m) != 2 {
					t.Fatalf("%s: item %d is %v, want exactly id and liked_at", what, i, m)
				}
				if _, ok := m["liked_at"]; !ok {
					t.Fatalf("%s: item %d has no liked_at", what, i)
				}
				if i > 0 && items[i].LikedAt.After(items[i-1].LikedAt) {
					t.Fatalf("%s: item %d is newer than item %d", what, i, i-1)
				}
				ids = append(ids, items[i].ID)
			}
			var next string
			if nc, ok := body["next_cursor"]; ok && json.Unmarshal(nc, &next) != nil {
				t.Fatalf("%s: next_cursor %s", what, nc)
			}
			return ids, next
		}
		same := func(t *testing.T, what string, got, want []uuid.UUID) {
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
		var bobOnPost uuid.UUID
		var bobOnPostLike string
		if err := c.b.pool.QueryRow(ctx, `SELECT id, like_activity_uri FROM federation_received_post_likes
			 WHERE actor_user_ref = $1 AND peer_id = $2 AND object_uri = $3 AND withdrawn_at IS NULL`, bob, peerAonB, postURI).Scan(&bobOnPost, &bobOnPostLike); err != nil {
			t.Fatalf("fixture not established: bob's Like of the post: %v", err)
		}

		// Every share of the post ends on A, through A's real API.
		shares, err := c.a.pool.Query(ctx, `SELECT id FROM federation_shares WHERE object_kind = 'post' AND object_id = $1 AND peer_id = $2 AND revoked_at IS NULL`, post, peerBonA)
		if err != nil {
			t.Fatal(err)
		}
		var live []uuid.UUID
		for shares.Next() {
			var id uuid.UUID
			if err := shares.Scan(&id); err != nil {
				t.Fatal(err)
			}
			live = append(live, id)
		}
		shares.Close()
		if len(live) == 0 {
			t.Fatal("fixture not established: no live share of the post on A")
		}
		for _, id := range live {
			if st := c.api(c.a, http.MethodDelete, "/admin/federation/shares/"+id.String(), nil, nil); st != http.StatusNoContent {
				t.Fatalf("revoke %s: %d", id, st)
			}
		}
		eventually(t, "B ends every grant of the post", func() bool {
			return c.countRows(c.b, `SELECT count(*) FROM federation_inbound_grants WHERE peer_id = $1 AND object_uri = $2 AND state = 'live'`,
				peerAonB, postURI) == 0
		})
		// TEST-ONLY: B's received snapshot of the post is removed, standing
		// for a snapshot that is gone. The Like records name the post by its
		// peer and URI, never by a snapshot, and stay.
		if _, err := c.b.pool.Exec(ctx, `DELETE FROM federation_received_posts WHERE peer_id = $1 AND object_uri = $2`, peerAonB, postURI); err != nil {
			t.Fatal(err)
		}
		if raw := unchanged(t, "the post after its snapshot is gone", bobTok, http.MethodGet, "/federation/received-posts/"+received.String(), http.StatusNotFound); !bytes.Equal(raw, unknownBody) {
			t.Fatalf("the gone post: %s, want %s", raw, unknownBody)
		}
		unchanged(t, "the snapshot route's withdrawal with the snapshot gone", bobTok, http.MethodDelete, likePath, http.StatusNoContent)

		// Signed out: 401, nothing recorded.
		unchanged(t, "anonymous list", "", http.MethodGet, own, http.StatusUnauthorized)
		unchanged(t, "anonymous withdrawal", "", http.MethodDelete, own+"/"+bobOnPost.String(), http.StatusUnauthorized)
		unchanged(t, "limit 0", bobTok, http.MethodGet, own+"?limit=0", http.StatusBadRequest)
		unchanged(t, "limit 201", bobTok, http.MethodGet, own+"?limit=201", http.StatusBadRequest)
		unchanged(t, "a cursor that is not one", bobTok, http.MethodGet, own+"?cursor=not-a-cursor", http.StatusBadRequest)

		// Each user's own Likes, newest first, and nothing else.
		bobs := ledger(t, bob)
		if len(bobs) != 2 || (bobs[0] != bobOnPost && bobs[1] != bobOnPost) {
			t.Fatalf("fixture not established: bob's Likes on B %v, want 2 with %s", bobs, bobOnPost)
		}
		got, next := page(t, "bob's list", bobTok, "")
		same(t, "bob's list", got, bobs)
		if next != "" {
			t.Fatalf("bob's whole list has a next_cursor %q", next)
		}
		first, next := page(t, "bob's first page of 1", bobTok, "?limit=1")
		if len(first) != 1 || next == "" {
			t.Fatalf("bob's first page of 1: %v next %q", first, next)
		}
		second, last := page(t, "bob's second page of 1", bobTok, "?limit=1&cursor="+next)
		if last != "" {
			t.Fatalf("bob's last page has a next_cursor %q", last)
		}
		same(t, "bob's list a page at a time", append(first, second...), bobs)
		carols, _ := page(t, "carol's list", carolTok, "")
		same(t, "carol's list", carols, ledger(t, carol))
		for _, id := range carols {
			if id == bobs[0] || id == bobs[1] {
				t.Fatalf("carol's list holds bob's Like %s", id)
			}
		}
		if raw := unchanged(t, "plain's list", plainTok, http.MethodGet, own, http.StatusOK); strings.TrimSpace(string(raw)) != `{"items":[]}` {
			t.Fatalf("plain's list: %s", raw)
		}

		// Another account's id, an unknown id: the same empty 204, nothing
		// recorded, bob's Like still active.
		for _, tc := range []struct{ what, token, id string }{
			{"carol withdrawing bob's Like", carolTok, bobOnPost.String()},
			{"plain withdrawing bob's Like", plainTok, bobOnPost.String()},
			{"an unknown id", bobTok, uuid.NewString()},
		} {
			if raw := unchanged(t, tc.what, tc.token, http.MethodDelete, own+"/"+tc.id, http.StatusNoContent); len(raw) != 0 {
				t.Fatalf("%s: body %q, want none", tc.what, raw)
			}
		}
		if a, _ := likesOnB(bob); a != 2 {
			t.Fatalf("bob's Likes after the refusals: %d active, want 2", a)
		}

		// bob withdraws his Like of the post by its record id: one Undo of
		// that Like, to its author, sent to A alone, as the Like was.
		likes, undos, _ := recorded()
		if raw := call(t, "bob's withdrawal by record id", bobTok, http.MethodDelete, own+"/"+bobOnPost.String(), http.StatusNoContent); len(raw) != 0 {
			t.Fatalf("bob's withdrawal: body %q, want none", raw)
		}
		if l2, u2, _ := recorded(); l2 != likes || u2 != undos+1 {
			t.Fatalf("bob's withdrawal recorded Likes %d -> %d, Undos %d -> %d; want one Undo", likes, l2, undos, u2)
		}
		undo := newest(t, bob, "Undo")
		var object, to, kind string
		var toCount int
		var hasPostID bool
		if err := c.b.pool.QueryRow(ctx, `SELECT object_uri, to_uris->>0, jsonb_array_length(to_uris), payload->>'target_type', payload ? 'target_post_id'
			 FROM activities WHERE activity_uri = $1`, undo).Scan(&object, &to, &toCount, &kind, &hasPostID); err != nil {
			t.Fatal(err)
		}
		if object != bobOnPostLike || to != adminURIOnA || toCount != 1 || kind != "Like" || hasPostID {
			t.Fatalf("B's Undo: object %s to %s (%d) type %s target_post_id %v; want %s to %s", object, to, toCount, kind, hasPostID, bobOnPostLike, adminURIOnA)
		}
		var recordedUndo string
		if err := c.b.pool.QueryRow(ctx, `SELECT undo_activity_uri FROM federation_received_post_likes WHERE id = $1`, bobOnPost).Scan(&recordedUndo); err != nil || recordedUndo != undo {
			t.Fatalf("B's withdrawn state: %q (%v), want %s", recordedUndo, err, undo)
		}
		// No wider delivery than the Like's: the Like went to A alone.
		if n := c.countRows(c.b, `SELECT count(*) FROM federation_outbox o JOIN activities a ON a.id = o.activity_id WHERE a.activity_uri = $1 AND o.peer_id = $2`,
			bobOnPostLike, peerAonB); n != 1 {
			t.Fatalf("fixture not established: the Like had %d outbox rows to A, want 1", n)
		}
		sentToAOnly(t, undo)
		if got := settledOnA(t, c, undo); got != "processed" {
			t.Fatalf("A: %s", got)
		}
		wantOnA(t, bobURI, 0, 1, 4)
		wantOnA(t, carolURI, 1, 1, 4)
		if raw := unchanged(t, "a repeated withdrawal by record id", bobTok, http.MethodDelete, own+"/"+bobOnPost.String(), http.StatusNoContent); len(raw) != 0 {
			t.Fatalf("a repeated withdrawal: body %q, want none", raw)
		}
		left, _ := page(t, "bob's list after his withdrawal", bobTok, "")
		same(t, "bob's list after his withdrawal", left, ledger(t, bob))
		if len(left) != 1 || left[0] == bobOnPost {
			t.Fatalf("bob's list after his withdrawal: %v, want only his Like of the fresh post", left)
		}
		carolsAfter, _ := page(t, "carol's list after bob's withdrawal", carolTok, "")
		same(t, "carol's list after bob's withdrawal", carolsAfter, carols)

		// The snapshot route still works where the post is still shared:
		// bob withdraws his Like of the fresh post through it, and his own
		// list is then empty.
		var freshReceived uuid.UUID
		if err := c.b.pool.QueryRow(ctx, `SELECT rp.id FROM federation_received_post_likes l
			 JOIN federation_received_posts rp ON rp.peer_id = l.peer_id AND rp.object_uri = l.object_uri
			 WHERE l.id = $1 ORDER BY rp.id LIMIT 1`, left[0]).Scan(&freshReceived); err != nil {
			t.Fatal(err)
		}
		freshLike := "/federation/received-posts/" + freshReceived.String() + "/like"
		if raw := unchanged(t, "bob's state of the fresh post", bobTok, http.MethodGet, freshLike, http.StatusOK); strings.TrimSpace(string(raw)) != `{"liked":true}` {
			t.Fatalf("bob's state of the fresh post: %s", raw)
		}
		call(t, "bob's withdrawal through the snapshot route", bobTok, http.MethodDelete, freshLike, http.StatusNoContent)
		sentToAOnly(t, newest(t, bob, "Undo"))
		if raw := unchanged(t, "bob's list once both are withdrawn", bobTok, http.MethodGet, own, http.StatusOK); strings.TrimSpace(string(raw)) != `{"items":[]}` {
			t.Fatalf("bob's list once both are withdrawn: %s", raw)
		}
	})
}
