// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// #1608: recipient-authored actions on a post A shared with one user of B
// (a named grant), through B's own API and A's production inbox, on two
// production servers.
//
// A's author creates a public post through A's real API and shares it with
// B twice, each share bound to one user of B: alice at comment scope and
// bob at view scope. B holds each share's received post, sealed to its user
// (conversation-1, named). Through POST /federation/received-posts/{id}/
// comments and POST and DELETE .../like:
//
//   - alice reads her record, comments on it and likes it. Her comment is
//     B's ordinary owner-directed v1 comment Create, bound to the post's
//     peer, and reaches A, which applies it as alice's comment from B under
//     her named share; her repeated Like records one Like.
//   - bob reads his record without its conversation, likes it (A applies
//     it under his named share) and gets the ordinary comment refusal (403).
//   - carol, another user of B, and each named user on the other's record,
//     get the ordinary not-found answer for the read, the Like and the
//     comment, and nothing is recorded.
//   - a pause of A on B hides alice's record and its actions until resumed;
//     an expiry of bob's grant ends his Like; a revoke of alice's share ends
//     her read, comment and Like, while her owner-directed Undo of her Like
//     still reaches A and withdraws it.
//
// The owner-directed deliveries carry no aa:audience member (they are v1
// activities, not conversation-1 ones) and name no peer on the wire.
//
// Test-only, labelled where installed: TEST-ONLY ADVERTISEMENT of
// conversation-1 (received posts exist only under it, and production does
// not advertise it); the TEST-ONLY key bootstrap of the named gates (named
// deliveries are sealed to their user, and a comment is sent encrypted to
// the post's author; key exchange is not #1608); a TEST-ONLY short expiry
// and a TEST-ONLY peer pause written to B's rows.
package twostack_test

import (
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

func TestTwoStack_ReceivedPostNamedActions(t *testing.T) {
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
	alice, aliceURI, aliceTok := userOnB(t, c, "alice", true)
	bob, bobURI, bobTok := userOnB(t, c, "bob", true)
	carol, _, carolTok := userOnB(t, c, "carol", true)
	// TEST-ONLY key bootstrap, as the named gates': the post author's key
	// on B, and each named user's key on A.
	cacheRemoteKey(t, c.b, peerAonB, adminURIOnA, encKey(t, c.a, c.a.admin))
	cacheRemoteKey(t, c.a, peerBonA, aliceURI, encKey(t, c.b, alice))
	cacheRemoteKey(t, c.a, peerBonA, bobURI, encKey(t, c.b, bob))
	c.runWorkers(c.a)
	c.runWorkers(c.b)

	post := publicPostOnA(t, c)
	share := func(target, scope string) (uuid.UUID, string) {
		t.Helper()
		var out struct {
			ID uuid.UUID `json:"id"`
		}
		if st := c.api(c.a, http.MethodPost, "/admin/federation/shares",
			map[string]any{"object_kind": "post", "object_id": post, "peer_id": peerBonA, "scope": scope, "target_user_url": target}, &out); st != http.StatusCreated {
			t.Fatalf("share to %s: %d", target, st)
		}
		var activity string
		if err := c.a.pool.QueryRow(ctx, `SELECT a.activity_uri FROM federation_shares s JOIN activities a ON a.id = s.granted_activity_id
			 WHERE s.id = $1`, out.ID).Scan(&activity); err != nil {
			t.Fatal(err)
		}
		outboxOnA(t, c, activity, "sent")
		return out.ID, activity
	}
	record := func(grant string) uuid.UUID {
		t.Helper()
		var id uuid.UUID
		eventually(t, "B holds the received post of "+grant, func() bool {
			return c.b.pool.QueryRow(ctx, `SELECT id FROM federation_received_posts WHERE peer_id = $1 AND grant_activity_uri = $2`,
				peerAonB, grant).Scan(&id) == nil
		})
		return id
	}
	aliceShare, aliceGrant := share(aliceURI, "comment")
	_, bobGrant := share(bobURI, "view")
	recA, recB := record(aliceGrant), record(bobGrant)
	path := func(id uuid.UUID, tail string) string { return "/federation/received-posts/" + id.String() + tail }

	// recorded counts what B recorded for its three users: comment
	// Creates, Likes, Undos and their outbox rows.
	recorded := func() [4]int {
		return [4]int{
			c.countRows(c.b, `SELECT count(*) FROM activities WHERE actor_user_ref IN ($1, $2, $3) AND activity_type = 'Create'`, alice, bob, carol),
			c.countRows(c.b, `SELECT count(*) FROM activities WHERE actor_user_ref IN ($1, $2, $3) AND activity_type = 'Like'`, alice, bob, carol),
			c.countRows(c.b, `SELECT count(*) FROM activities WHERE actor_user_ref IN ($1, $2, $3) AND activity_type = 'Undo'`, alice, bob, carol),
			c.countRows(c.b, `SELECT count(*) FROM federation_outbox o JOIN activities a ON a.id = o.activity_id
				 WHERE a.actor_user_ref IN ($1, $2, $3)`, alice, bob, carol),
		}
	}
	call := func(t *testing.T, what, token, method, p string, body any, wantStatus int) []byte {
		t.Helper()
		st, raw, cc := onBAs(t, c, token, method, p, body)
		if st != wantStatus || cc != "no-store" {
			t.Fatalf("%s: %d (Cache-Control %q) %s, want %d no-store", what, st, cc, raw, wantStatus)
		}
		return raw
	}
	notFound := `{"error":"received post not found"}`
	unchanged := func(t *testing.T, what, token, method, p string, body any, wantStatus int, wantBody string) {
		t.Helper()
		before := recorded()
		raw := call(t, what, token, method, p, body, wantStatus)
		if wantBody != "" && strings.TrimSpace(string(raw)) != wantBody {
			t.Fatalf("%s: body %s, want %s", what, raw, wantBody)
		}
		if after := recorded(); after != before {
			t.Fatalf("%s recorded something on B: %v -> %v", what, before, after)
		}
	}
	read := func(t *testing.T, what, token string, id uuid.UUID) (visible, commentsEnabled bool) {
		t.Helper()
		raw := call(t, what, token, http.MethodGet, path(id, ""), nil, http.StatusOK)
		var d struct {
			Visible bool `json:"conversation_visible"`
			Post    struct {
				CommentsEnabled bool `json:"comments_enabled"`
			} `json:"post"`
		}
		if err := json.Unmarshal(raw, &d); err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		return d.Visible, d.Post.CommentsEnabled
	}
	newest := func(t *testing.T, actor int64, typ string) string {
		t.Helper()
		var uri string
		if err := c.b.pool.QueryRow(ctx, `SELECT activity_uri FROM activities WHERE actor_user_ref = $1 AND activity_type = $2
			 ORDER BY created_at DESC, id DESC LIMIT 1`, actor, typ).Scan(&uri); err != nil {
			t.Fatal(err)
		}
		return uri
	}
	// sentToAOnly waits for activity's one outbox row on B, to A, sent.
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
	// ownerDirected checks activity carries no aa:audience and names no
	// peer, on the production wire projection of B's payload and in what A
	// stored, and that A received it from B.
	ownerDirected := func(t *testing.T, activity string, typ federation.ActivityType, kind string) {
		t.Helper()
		var payload []byte
		var boundPeer string
		if err := c.b.pool.QueryRow(ctx, `SELECT payload, COALESCE(payload->>'target_peer_id', '') FROM activities WHERE activity_uri = $1`, activity).
			Scan(&payload, &boundPeer); err != nil {
			t.Fatal(err)
		}
		if boundPeer != peerAonB.String() {
			t.Fatalf("%s bound to peer %q, want the received post's peer %s", activity, boundPeer, peerAonB)
		}
		wire, err := federation.WireMembers(typ, kind, payload, func(string) bool { return true })
		if err != nil {
			t.Fatal(err)
		}
		for name := range wire {
			if strings.Contains(name, "audience") || strings.Contains(name, "peer") {
				t.Fatalf("%s's wire members carry %q: %v", activity, name, wire)
			}
		}
		var fromPeer uuid.UUID
		var audience bool
		if err := c.a.pool.QueryRow(ctx, `SELECT peer_id, envelope_json ? 'aa:audience' FROM federation_inbox WHERE activity_uri = $1`, activity).
			Scan(&fromPeer, &audience); err != nil || fromPeer != peerBonA || audience {
			t.Fatalf("A's inbox row of %s: peer %s (%v), aa:audience %v; want B %s and none", activity, fromPeer, err, audience, peerBonA)
		}
	}
	likesOnA := func(actor string) (rows, count int) {
		return c.countRows(c.a, `SELECT count(*) FROM likes WHERE target_kind = 'post' AND target_id = $1 AND peer_id = $2 AND actor_uri = $3`,
				post, peerBonA, actor),
			c.countRows(c.a, `SELECT like_count FROM posts WHERE id = $1`, post)
	}

	t.Run("each named user reads only their own record; another user reads neither", func(t *testing.T) {
		if v, ce := read(t, "alice reads hers", aliceTok, recA); !v || !ce {
			t.Fatalf("alice's record: conversation_visible %v, comments_enabled %v; want both", v, ce)
		}
		if v, _ := read(t, "bob reads his", bobTok, recB); v {
			t.Fatal("bob's view record shows its conversation")
		}
		for _, x := range []struct {
			what, tok string
			id        uuid.UUID
		}{{"alice on bob's", aliceTok, recB}, {"bob on alice's", bobTok, recA}, {"carol on alice's", carolTok, recA}, {"carol on bob's", carolTok, recB}} {
			unchanged(t, x.what+" record", x.tok, http.MethodGet, path(x.id, ""), nil, http.StatusNotFound, notFound)
		}
	})

	t.Run("alice comments under her named comment grant and A applies it as hers from B", func(t *testing.T) {
		raw := call(t, "alice's comment", aliceTok, http.MethodPost, path(recA, "/comments"), map[string]any{"body": "A named hello."}, http.StatusCreated)
		var created struct {
			ActivityURI string `json:"activity_uri"`
		}
		if err := json.Unmarshal(raw, &created); err != nil || !strings.HasPrefix(created.ActivityURI, c.b.url+"/") {
			t.Fatalf("created %s (%v)", raw, err)
		}
		sentToAOnly(t, created.ActivityURI)
		if got := settledOnA(t, c, created.ActivityURI); got != "processed" {
			t.Fatalf("A: %s", got)
		}
		ownerDirected(t, created.ActivityURI, federation.ActivityCreate, "comment")
		var kind, actor, body string
		var target, fromPeer uuid.UUID
		var parent *uuid.UUID
		var author *int64
		if err := c.a.pool.QueryRow(ctx, `SELECT target_kind, target_id, parent_id, peer_id, actor_uri, author_user_ref, body
			 FROM comments WHERE activity_uri = $1`, created.ActivityURI).Scan(&kind, &target, &parent, &fromPeer, &actor, &author, &body); err != nil {
			t.Fatalf("comment row on A: %v", err)
		}
		if kind != "post" || target != post || parent != nil || fromPeer != peerBonA || actor != aliceURI || author != nil || body != "A named hello." {
			t.Fatalf("A's row: %s %s parent %v peer %s actor %s author %v body %q", kind, target, parent, fromPeer, actor, author, body)
		}
	})

	t.Run("alice likes it once, whatever the repeats, and A applies it under her named share", func(t *testing.T) {
		call(t, "alice's Like", aliceTok, http.MethodPost, path(recA, "/like"), nil, http.StatusNoContent)
		like := newest(t, alice, "Like")
		// The repeat after the first is sent, so the first's own outbox
		// row is settled: the repeat records no activity and no row.
		sentToAOnly(t, like)
		unchanged(t, "alice's repeated Like", aliceTok, http.MethodPost, path(recA, "/like"), nil, http.StatusNoContent, "")
		if got := settledOnA(t, c, like); got != "processed" {
			t.Fatalf("A: %s", got)
		}
		ownerDirected(t, like, federation.ActivityLike, "post")
		if r, n := likesOnA(aliceURI); r != 1 || n != 1 {
			t.Fatalf("A holds %d like rows of alice, like_count %d; want 1, 1", r, n)
		}
	})

	t.Run("bob likes under his named view grant; his comment gets the ordinary refusal", func(t *testing.T) {
		call(t, "bob's Like", bobTok, http.MethodPost, path(recB, "/like"), nil, http.StatusNoContent)
		like := newest(t, bob, "Like")
		sentToAOnly(t, like)
		if got := settledOnA(t, c, like); got != "processed" {
			t.Fatalf("A: %s", got)
		}
		if r, n := likesOnA(bobURI); r != 1 || n != 2 {
			t.Fatalf("A holds %d like rows of bob, like_count %d; want 1, 2", r, n)
		}
		unchanged(t, "bob's comment under view", bobTok, http.MethodPost, path(recB, "/comments"), map[string]any{"body": "hi"},
			http.StatusForbidden, `{"error":"commenting on this received post is not allowed"}`)
	})

	t.Run("another user and the other named user get the ordinary not-found for every action", func(t *testing.T) {
		for _, x := range []struct {
			what, tok string
			id        uuid.UUID
		}{{"carol on alice's", carolTok, recA}, {"carol on bob's", carolTok, recB}, {"alice on bob's", aliceTok, recB}, {"bob on alice's", bobTok, recA}} {
			unchanged(t, x.what+" comment", x.tok, http.MethodPost, path(x.id, "/comments"), map[string]any{"body": "hi"}, http.StatusNotFound, notFound)
			unchanged(t, x.what+" Like", x.tok, http.MethodPost, path(x.id, "/like"), nil, http.StatusNotFound, notFound)
		}
		if n := c.countRows(c.a, `SELECT count(*) FROM comments WHERE target_kind = 'post' AND target_id = $1`, post); n != 1 {
			t.Fatalf("%d comments on A's post, want alice's 1", n)
		}
	})

	t.Run("a pause of A on B hides alice's record and its actions until resumed", func(t *testing.T) {
		// TEST-ONLY peer pause, written to B's row of A.
		if _, err := c.b.pool.Exec(ctx, `UPDATE federation_peers SET enabled = FALSE WHERE id = $1`, peerAonB); err != nil {
			t.Fatal(err)
		}
		unchanged(t, "alice reads while paused", aliceTok, http.MethodGet, path(recA, ""), nil, http.StatusNotFound, notFound)
		unchanged(t, "alice comments while paused", aliceTok, http.MethodPost, path(recA, "/comments"), map[string]any{"body": "hi"}, http.StatusNotFound, notFound)
		if _, err := c.b.pool.Exec(ctx, `UPDATE federation_peers SET enabled = TRUE WHERE id = $1`, peerAonB); err != nil {
			t.Fatal(err)
		}
		if v, _ := read(t, "alice reads after the resume", aliceTok, recA); !v {
			t.Fatal("alice's conversation is hidden after the resume")
		}
	})

	t.Run("bob's grant expires: his Like ends", func(t *testing.T) {
		// TEST-ONLY: B's row of bob's grant expires a second from now.
		if tag, err := c.b.pool.Exec(ctx, `UPDATE federation_inbound_grants SET expires_at = clock_timestamp() + INTERVAL '1 second'
			 WHERE peer_id = $1 AND grant_activity_uri = $2 AND state = 'live'`, peerAonB, bobGrant); err != nil || tag.RowsAffected() != 1 {
			t.Fatalf("expire: %v (%d rows)", err, tag.RowsAffected())
		}
		time.Sleep(1500 * time.Millisecond)
		unchanged(t, "bob reads after expiry", bobTok, http.MethodGet, path(recB, ""), nil, http.StatusNotFound, notFound)
		unchanged(t, "bob likes after expiry", bobTok, http.MethodPost, path(recB, "/like"), nil, http.StatusNotFound, notFound)
	})

	t.Run("a revoke ends alice's read, comment and Like; her Undo still reaches A", func(t *testing.T) {
		if st := c.api(c.a, http.MethodDelete, "/admin/federation/shares/"+aliceShare.String(), nil, nil); st != http.StatusNoContent {
			t.Fatalf("revoke: %d", st)
		}
		eventually(t, "B ends alice's grant", func() bool {
			return c.countRows(c.b, `SELECT count(*) FROM federation_inbound_grants WHERE peer_id = $1 AND grant_activity_uri = $2 AND state = 'ended'`,
				peerAonB, aliceGrant) == 1
		})
		unchanged(t, "alice reads after the revoke", aliceTok, http.MethodGet, path(recA, ""), nil, http.StatusNotFound, notFound)
		unchanged(t, "alice comments after the revoke", aliceTok, http.MethodPost, path(recA, "/comments"), map[string]any{"body": "hi"}, http.StatusNotFound, notFound)
		unchanged(t, "alice likes after the revoke", aliceTok, http.MethodPost, path(recA, "/like"), nil, http.StatusNotFound, notFound)
		like := newest(t, alice, "Like")
		call(t, "alice withdraws her Like after the revoke", aliceTok, http.MethodDelete, path(recA, "/like"), nil, http.StatusNoContent)
		undo := newest(t, alice, "Undo")
		sentToAOnly(t, undo)
		if got := settledOnA(t, c, undo); got != "processed" {
			t.Fatalf("A: %s", got)
		}
		var undone bool
		if err := c.a.pool.QueryRow(ctx, `SELECT undone_at IS NOT NULL FROM federation_remote_likes WHERE peer_id = $1 AND actor_uri = $2 AND activity_uri = $3`,
			peerBonA, aliceURI, like).Scan(&undone); err != nil || !undone {
			t.Fatalf("A's record of alice's Like: undone %v (%v)", undone, err)
		}
		if r, n := likesOnA(aliceURI); r != 0 || n != 1 {
			t.Fatalf("A holds %d like rows of alice, like_count %d; want 0, 1 (bob's)", r, n)
		}
	})
}
