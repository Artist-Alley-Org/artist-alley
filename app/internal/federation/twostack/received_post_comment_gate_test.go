// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// #1608: a user of B comments on a post A shared with B, through B's own
// API, and A applies it, on two production servers.
//
// A's author creates a public post through A's real API and grants it to
// B peer-wide at comment scope; B holds the received post (conversation-1
// first slice). B's signed-in user posts a comment to
// POST /federation/received-posts/{id}/comments. B records it as that
// user's federation v1 comment Create with the received record's target
// and author (whatever else the request names), its outbox sends it to A
// alone, and A's inbox applies it to its post as a comment by that user,
// through the path the comment gate (#1604) proves.
//
// Each refusal records nothing on B and sends nothing: anonymous (401), no
// posts.comment capability (403), an empty body (400), an unknown id
// (404), a grant that has expired (404), a revoked grant (404, the bytes of
// an unknown id) and a view-scope regrant (403: the post is readable, its
// conversation is not). A snapshot that takes no comments (409) cannot be
// produced here: A sends aa:post only for a post that takes comments
// (outbox conversation.go), so that refusal is covered by the receivedposts
// service test.
//
// Test-only, labelled where installed: TEST-ONLY ADVERTISEMENT of
// conversation-1 (received posts exist only under it, and production does
// not advertise it); the TEST-ONLY key bootstrap of the comment gate (a
// comment is sent encrypted to the post's author, and key exchange is not
// #1608); a TEST-ONLY short expiry written to B's grant row.
package twostack_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/auth"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/peer"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/users"
)

// userOnB adds an approved user of B with actor key material and an API
// token of its own, holding the seeded Base role (which carries
// posts.comment) when base is set; it returns the user's ref, actor URI
// and token.
func userOnB(t *testing.T, c *cluster, name string, base bool) (int64, string, string) {
	t.Helper()
	ctx := context.Background()
	username := name + uuid.NewString()[:6]
	var ref int64
	if err := c.b.pool.QueryRow(ctx, `INSERT INTO "user" (username, fullname, approved) VALUES ($1, $2, 1) RETURNING ref`,
		username, name).Scan(&ref); err != nil {
		t.Fatal(err)
	}
	if _, err := users.NewHandler(c.b.pool, c.logger, nil).EnsureActorKeyMaterial(ctx, ref, c.b.url, username); err != nil {
		t.Fatal(err)
	}
	if base {
		if tag, err := c.b.pool.Exec(ctx, `INSERT INTO user_roles (user_ref, role_id) SELECT $1, id FROM roles WHERE name = 'Base'`, ref); err != nil || tag.RowsAffected() != 1 {
			t.Fatalf("grant the Base role: %v (%d rows)", err, tag.RowsAffected())
		}
	}
	tok, err := auth.NewAPIToken()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.b.pool.Exec(ctx, `INSERT INTO api_tokens (user_ref, name, token_hash) VALUES ($1, 'twostack commenter', $2)`,
		ref, auth.HashAPIToken(tok)); err != nil {
		t.Fatal(err)
	}
	return ref, c.b.url + "/users/" + username, tok
}

// onBAs is one request to B's API with token (anonymous when empty):
// status, exact body and Cache-Control.
func onBAs(t *testing.T, c *cluster, token, method, path string, body any) (int, []byte, string) {
	t.Helper()
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req, _ := http.NewRequest(method, c.b.url+"/api/v1"+path, rd)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := (&http.Client{Transport: c.tr, Timeout: 30 * time.Second}).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, raw, resp.Header.Get("Cache-Control")
}

// receivedPostOnB waits for B's received post of postURI and returns its id.
func receivedPostOnB(t *testing.T, c *cluster, peerAonB uuid.UUID, postURI string) uuid.UUID {
	t.Helper()
	var id uuid.UUID
	eventually(t, "B holds the received post "+postURI, func() bool {
		return c.b.pool.QueryRow(context.Background(), `SELECT id FROM federation_received_posts WHERE peer_id = $1 AND object_uri = $2`,
			peerAonB, postURI).Scan(&id) == nil
	})
	return id
}

// settledOnA waits for A's inbox to settle activity and returns its
// status, with the refusal reason when there is one.
func settledOnA(t *testing.T, c *cluster, activity string) string {
	t.Helper()
	var out string
	eventually(t, "A settles "+activity, func() bool {
		var status string
		var reason *string
		if err := c.a.pool.QueryRow(context.Background(), `SELECT status, reject_reason FROM federation_inbox WHERE activity_uri = $1`,
			activity).Scan(&status, &reason); err != nil || status == "pending" {
			return false
		}
		out = status
		if reason != nil {
			out += "/" + *reason
		}
		return true
	})
	return out
}

func TestTwoStack_ReceivedPostComment(t *testing.T) {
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
	plain, _, plainTok := userOnB(t, c, "plain", false)
	// TEST-ONLY key bootstrap, as the comment gate's: each user's own
	// encryption key and each side's cache of the other's public key.
	adminPub := encKey(t, c.a, c.a.admin)
	bobPub := encKey(t, c.b, bob)
	cacheRemoteKey(t, c.b, peerAonB, adminURIOnA, adminPub)
	cacheRemoteKey(t, c.a, peerBonA, bobURI, bobPub)
	c.runWorkers(c.a)
	c.runWorkers(c.b)

	// B's comments and posts before A creates or shares this test's post.
	// Every cluster of the package uses the same B database, so earlier
	// tests leave their own rows there; "B keeps no local post or comment"
	// is checked as no change from these counts, plus no row of this
	// test's own identities.
	bCommentsBefore := c.countRows(c.b, `SELECT count(*) FROM comments`)
	bPostsBefore := c.countRows(c.b, `SELECT count(*) FROM posts`)

	post := publicPostOnA(t, c)
	postURI := c.a.url + "/posts/" + post.String()
	shareID := shareOnA(t, c, post, peerBonA, "comment")
	received := receivedPostOnB(t, c, peerAonB, postURI)
	commentsPath := "/federation/received-posts/" + received.String() + "/comments"

	// recorded counts B's comment Creates (bob's and plain's) and their
	// outbox rows; a refusal changes neither.
	recorded := func() (int, int) {
		return c.countRows(c.b, `SELECT count(*) FROM activities WHERE actor_user_ref IN ($1, $2) AND activity_type = 'Create'`, bob, plain),
			c.countRows(c.b, `SELECT count(*) FROM federation_outbox o JOIN activities a ON a.id = o.activity_id
				 WHERE a.actor_user_ref IN ($1, $2)`, bob, plain)
	}
	refused := func(t *testing.T, what, token, path string, body any, wantStatus int, wantBody string) []byte {
		t.Helper()
		acts, rows := recorded()
		st, raw, cc := onBAs(t, c, token, http.MethodPost, path, body)
		if st != wantStatus || cc != "no-store" {
			t.Fatalf("%s: %d (Cache-Control %q) %s, want %d no-store", what, st, cc, raw, wantStatus)
		}
		if wantBody != "" && strings.TrimSpace(string(raw)) != wantBody {
			t.Fatalf("%s: body %s, want %s", what, raw, wantBody)
		}
		if a, r := recorded(); a != acts || r != rows {
			t.Fatalf("%s recorded something on B: activities %d -> %d, outbox rows %d -> %d", what, acts, a, rows, r)
		}
		return raw
	}

	var create string
	t.Run("B's user comments through B's API and A applies it as that user's comment on its post", func(t *testing.T) {
		// Everything but the body names something else; none of it is used.
		st, raw, cc := onBAs(t, c, bobTok, http.MethodPost, commentsPath, map[string]any{
			"body": "  Lovely harbour.  ", "actor_uri": "https://elsewhere.invalid/users/mallory",
			"target_uri": c.a.url + "/posts/" + uuid.NewString(), "peer_id": uuid.New(), "parent_id": uuid.New(),
		})
		var created struct {
			ReceivedPostID uuid.UUID `json:"received_post_id"`
			ActivityURI    string    `json:"activity_uri"`
			Content        string    `json:"content"`
		}
		if st != http.StatusCreated || cc != "no-store" || json.Unmarshal(raw, &created) != nil {
			t.Fatalf("comment: %d (Cache-Control %q) %s", st, cc, raw)
		}
		if created.ReceivedPostID != received || created.Content != "Lovely harbour." || !strings.HasPrefix(created.ActivityURI, c.b.url+"/") {
			t.Fatalf("created %+v", created)
		}
		create = created.ActivityURI
		// B: bob's Create, with the received record's target and author.
		var actorRef int64
		var actorURI, target, to, boundPeer string
		var toCount int
		if err := c.b.pool.QueryRow(ctx, `SELECT actor_user_ref, actor_uri, payload->>'target_uri', to_uris->>0, jsonb_array_length(to_uris),
			   payload->>'target_peer_id'
			 FROM activities WHERE activity_uri = $1 AND activity_type = 'Create' AND object_kind = 'comment'`, create).
			Scan(&actorRef, &actorURI, &target, &to, &toCount, &boundPeer); err != nil {
			t.Fatal(err)
		}
		if actorRef != bob || actorURI != bobURI || target != postURI || to != adminURIOnA || toCount != 1 {
			t.Fatalf("B recorded actor %d %s, target %s, to %s (%d), want %d %s, %s, %s", actorRef, actorURI, target, to, toCount, bob, bobURI, postURI, adminURIOnA)
		}
		// Bound to the peer the post came from (the received record's),
		// not to the forged peer_id the request carried.
		if boundPeer != peerAonB.String() {
			t.Fatalf("B bound the comment to peer %q, want the received post's peer %s", boundPeer, peerAonB)
		}
		// Sent to A alone.
		eventually(t, "B sends the comment to A", func() bool {
			return c.countRows(c.b, `SELECT count(*) FROM federation_outbox o JOIN activities a ON a.id = o.activity_id
				 WHERE a.activity_uri = $1 AND o.peer_id = $2 AND o.status = 'sent'`, create, peerAonB) == 1
		})
		if n := c.countRows(c.b, `SELECT count(*) FROM federation_outbox o JOIN activities a ON a.id = o.activity_id WHERE a.activity_uri = $1`, create); n != 1 {
			t.Fatalf("%d outbox rows for the comment, want 1 (A)", n)
		}
		// A: applied as bob's top-level comment on its post, received from B.
		if got := settledOnA(t, c, create); got != "processed" {
			t.Fatalf("A: %s", got)
		}
		var fromPeer uuid.UUID
		if err := c.a.pool.QueryRow(ctx, `SELECT peer_id FROM federation_inbox WHERE activity_uri = $1`, create).Scan(&fromPeer); err != nil || fromPeer != peerBonA {
			t.Fatalf("A received the comment from peer %s (%v), want B %s", fromPeer, err, peerBonA)
		}
		// The bound peer is not a wire member: the production projection of
		// B's recorded payload (federation.WireMembers, what the delivery
		// worker sends) leaves it out.
		var payload []byte
		if err := c.b.pool.QueryRow(ctx, `SELECT payload FROM activities WHERE activity_uri = $1`, create).Scan(&payload); err != nil {
			t.Fatal(err)
		}
		wire, err := federation.WireMembers(federation.ActivityCreate, "comment", payload, func(string) bool { return true })
		if err != nil {
			t.Fatal(err)
		}
		for name := range wire {
			if strings.Contains(name, "peer") {
				t.Fatalf("the wire members carry %q: %v", name, wire)
			}
		}
		var kind, actor, body string
		var targetID uuid.UUID
		var parent *uuid.UUID
		if err := c.a.pool.QueryRow(ctx, `SELECT target_kind, target_id, parent_id, actor_uri, body FROM comments WHERE activity_uri = $1`, create).
			Scan(&kind, &targetID, &parent, &actor, &body); err != nil {
			t.Fatalf("comment row on A: %v", err)
		}
		if kind != "post" || targetID != post || parent != nil || actor != bobURI || body != "Lovely harbour." {
			t.Fatalf("A's row: %s %s parent %v actor %s body %q", kind, targetID, parent, actor, body)
		}
		if n := c.countRows(c.a, `SELECT count(*) FROM comments WHERE target_kind = 'post' AND target_id = $1`, post); n != 1 {
			t.Fatalf("%d comments on A's post, want 1", n)
		}
		// B keeps no local post or comment: its tables are as they were
		// before A created the post, and no row of B's names this comment,
		// bob, this post or its received record.
		if n := c.countRows(c.b, `SELECT count(*) FROM comments`); n != bCommentsBefore {
			t.Fatalf("B wrote %d local comments", n-bCommentsBefore)
		}
		if n := c.countRows(c.b, `SELECT count(*) FROM comments WHERE activity_uri = $1 OR author_user_ref = $2 OR actor_uri = $3 OR target_id IN ($4, $5)`,
			create, bob, bobURI, post, received); n != 0 {
			t.Fatalf("B holds %d local comments of this comment, bob, this post or its received record", n)
		}
		if n := c.countRows(c.b, `SELECT count(*) FROM posts`); n != bPostsBefore {
			t.Fatalf("B wrote %d local posts; the received post belongs in federation_received_posts only", n-bPostsBefore)
		}
		if n := c.countRows(c.b, `SELECT count(*) FROM posts WHERE id IN ($1, $2)`, post, received); n != 0 {
			t.Fatalf("B wrote the received post into its posts table (%d)", n)
		}
	})

	notFound := `{"error":"received post not found"}`
	var unknownBody []byte
	t.Run("anonymous, no capability, an empty body and an unknown id record nothing", func(t *testing.T) {
		refused(t, "anonymous", "", commentsPath, map[string]any{"body": "hi"}, http.StatusUnauthorized, "")
		refused(t, "no posts.comment", plainTok, commentsPath, map[string]any{"body": "hi"}, http.StatusForbidden, "")
		refused(t, "empty body", bobTok, commentsPath, map[string]any{"body": "   "}, http.StatusBadRequest, "")
		unknownBody = refused(t, "unknown id", bobTok, "/federation/received-posts/"+uuid.NewString()+"/comments",
			map[string]any{"body": "hi"}, http.StatusNotFound, notFound)
	})

	t.Run("an expired grant authorises nothing: 404", func(t *testing.T) {
		later := publicPostOnA(t, c)
		laterURI := c.a.url + "/posts/" + later.String()
		shareOnA(t, c, later, peerBonA, "comment")
		id := receivedPostOnB(t, c, peerAonB, laterURI)
		// TEST-ONLY: B's grant row expires a second from now.
		if tag, err := c.b.pool.Exec(ctx, `UPDATE federation_inbound_grants SET expires_at = clock_timestamp() + INTERVAL '1 second'
			 WHERE peer_id = $1 AND object_uri = $2 AND state = 'live'`, peerAonB, laterURI); err != nil || tag.RowsAffected() != 1 {
			t.Fatalf("expire: %v (%d rows)", err, tag.RowsAffected())
		}
		time.Sleep(1500 * time.Millisecond)
		raw := refused(t, "expired", bobTok, "/federation/received-posts/"+id.String()+"/comments",
			map[string]any{"body": "hi"}, http.StatusNotFound, notFound)
		if !bytes.Equal(raw, unknownBody) {
			t.Fatalf("expired answer %s differs from an unknown id's %s", raw, unknownBody)
		}
	})

	t.Run("a revoke: 404 as for an unknown id; a view regrant: 403, the conversation is not readable", func(t *testing.T) {
		if st := c.api(c.a, http.MethodDelete, "/admin/federation/shares/"+shareID.String(), nil, nil); st != http.StatusNoContent {
			t.Fatalf("revoke: %d", st)
		}
		eventually(t, "B ends the grant", func() bool {
			return c.countRows(c.b, `SELECT count(*) FROM federation_inbound_grants WHERE peer_id = $1 AND object_uri = $2 AND state = 'live'`,
				peerAonB, postURI) == 0
		})
		raw := refused(t, "revoked", bobTok, commentsPath, map[string]any{"body": "after the revoke"}, http.StatusNotFound, notFound)
		if !bytes.Equal(raw, unknownBody) {
			t.Fatalf("revoked answer %s differs from an unknown id's %s", raw, unknownBody)
		}
		shareOnA(t, c, post, peerBonA, "view")
		eventually(t, "B shows the post again under the view regrant", func() bool {
			st, _, _ := onBAs(t, c, bobTok, http.MethodGet, "/federation/received-posts/"+received.String(), nil)
			return st == http.StatusOK
		})
		refused(t, "view regrant", bobTok, commentsPath, map[string]any{"body": "under view"}, http.StatusForbidden, "")
		if n := c.countRows(c.a, `SELECT count(*) FROM comments WHERE target_kind = 'post' AND target_id = $1`, post); n != 1 {
			t.Fatalf("%d comments on A's post after the refusals, want 1", n)
		}
		if a, r := recorded(); a != 1 || r != 1 {
			t.Fatalf("B recorded %d comment Creates with %d outbox rows in all, want 1 and 1", a, r)
		}
	})
}
