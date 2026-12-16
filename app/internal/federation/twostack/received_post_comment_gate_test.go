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
// conversation is not). Last, ADR 0108's retraction surface: after every
// share of the post ended and B's snapshot of it is gone, bob lists only
// his own comment (GET /federation/received-post-contributions/comments)
// and retracts it by its record id (DELETE .../comments/{id}): another
// account's request, an unknown id and a repeat are the same empty 204 and
// record nothing; two concurrent retractions record one v1 Delete naming
// the Create, which B sends to A alone, as the Create was, and A applies by
// soft-deleting bob's comment. Before that, while the comment grant is
// live, bob edits his comment by record id (PATCH .../comments/{id}): B
// records a v1 Update bound to the Create and sends it to A alone, where it
// is applied, twice in published order, and GET of the record answers its
// current text each time (403 without posts.comment); an edit or a read
// under the view regrant, and after the retraction, is refused and records
// nothing. A snapshot that takes no comments (409) cannot be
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
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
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
	// outbox rows; a refusal changes neither. (Edits and retractions are
	// counted by their own subtests.)
	recorded := func() (int, int) {
		return c.countRows(c.b, `SELECT count(*) FROM activities WHERE actor_user_ref IN ($1, $2) AND activity_type = 'Create'`, bob, plain),
			c.countRows(c.b, `SELECT count(*) FROM federation_outbox o JOIN activities a ON a.id = o.activity_id
				 WHERE a.actor_user_ref IN ($1, $2) AND a.activity_type = 'Create'`, bob, plain)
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

	// The author's edit of that comment (#1608): through B's own API, by the
	// comment's record id, under the live comment grant. B records one v1
	// Update bound to the Create, with the new text and the internal peer
	// and post (never wire members); B sends it to A alone, as the Create
	// went, and A applies it to bob's comment. A second edit is applied
	// after it, in published order. Refusals record nothing and say nothing
	// about the record.
	t.Run("bob edits his comment by record id; B sends the Update to A alone and A applies it", func(t *testing.T) {
		var createID uuid.UUID
		if err := c.b.pool.QueryRow(ctx, `SELECT id FROM activities WHERE activity_uri = $1`, create).Scan(&createID); err != nil {
			t.Fatal(err)
		}
		path := "/federation/received-post-contributions/comments/" + createID.String()
		updates := func() int {
			return c.countRows(c.b, `SELECT count(*) FROM activities WHERE actor_user_ref IN ($1, $2) AND activity_type = 'Update'`, bob, plain)
		}
		edit := func(t *testing.T, what, token, at, text string, want int) []byte {
			t.Helper()
			st, raw, cc := onBAs(t, c, token, http.MethodPatch, at, map[string]any{"body": text})
			if st != want || cc != "no-store" {
				t.Fatalf("%s: %d (Cache-Control %q) %s, want %d no-store", what, st, cc, raw, want)
			}
			return raw
		}
		before := updates()
		edit(t, "anonymous", "", path, "x", http.StatusUnauthorized)
		edit(t, "no posts.comment", plainTok, path, "x", http.StatusForbidden)
		edit(t, "a blank body", bobTok, path, "   ", http.StatusBadRequest)
		unknown := edit(t, "an unknown id", bobTok, "/federation/received-post-contributions/comments/"+uuid.NewString(), "x", http.StatusNotFound)
		if strings.Contains(string(unknown), c.a.url) {
			t.Fatalf("the refusal names the post's studio: %s", unknown)
		}
		if n := updates(); n != before {
			t.Fatalf("the refusals recorded %d Updates", n-before)
		}
		// readText is GET of the record: 200 no-store, exactly its current
		// text, nothing recorded.
		readText := func(t *testing.T, what, want string) {
			t.Helper()
			n := updates()
			st, raw, cc := onBAs(t, c, bobTok, http.MethodGet, path, nil)
			var got map[string]any
			if st != http.StatusOK || cc != "no-store" || json.Unmarshal(raw, &got) != nil || len(got) != 1 || got["body"] != want {
				t.Fatalf("%s: %d (%q) %s, want exactly {\"body\": %q}", what, st, cc, raw, want)
			}
			if updates() != n {
				t.Fatalf("%s recorded something", what)
			}
		}
		readText(t, "the posted text", "Lovely harbour.")
		if st, raw, _ := onBAs(t, c, plainTok, http.MethodGet, path, nil); st != http.StatusForbidden {
			t.Fatalf("plain's read: %d %s, want 403", st, raw)
		}

		var prev time.Time
		for i, text := range []string{"Lovely harbour, at dusk.", "Lovely harbour, at dawn."} {
			if raw := edit(t, "bob's edit", bobTok, path, "  "+text+"  ", http.StatusNoContent); len(raw) != 0 {
				t.Fatalf("bob's edit: body %q, want none", raw)
			}
			var upd, object, to, named, content string
			var published time.Time
			var payload []byte
			if err := c.b.pool.QueryRow(ctx, `SELECT activity_uri, object_uri, to_uris->>0, payload->>'create_activity_uri', payload->>'content', published_at, payload
				 FROM activities WHERE actor_user_ref = $1 AND activity_type = 'Update' ORDER BY published_at DESC, id DESC LIMIT 1`, bob).
				Scan(&upd, &object, &to, &named, &content, &published, &payload); err != nil {
				t.Fatal(err)
			}
			var createObject string
			if err := c.b.pool.QueryRow(ctx, `SELECT object_uri FROM activities WHERE activity_uri = $1`, create).Scan(&createObject); err != nil {
				t.Fatal(err)
			}
			if named != create || object != createObject || to != adminURIOnA || content != text {
				t.Fatalf("B's Update: names %s object %s to %s content %q; want %s, %s, %s, %q", named, object, to, content, create, createObject, adminURIOnA, text)
			}
			if i > 0 && !published.After(prev) {
				t.Fatalf("the second edit's published %s is not after the first's %s", published, prev)
			}
			prev = published
			// The internal peer and post are not wire members.
			wire, err := federation.WireMembers(federation.ActivityUpdate, "comment", payload, func(string) bool { return true })
			if err != nil {
				t.Fatal(err)
			}
			for name := range wire {
				if strings.Contains(name, "peer") || strings.Contains(name, "target") {
					t.Fatalf("the Update's wire members carry %q: %v", name, wire)
				}
			}
			eventually(t, "B sends the Update to A", func() bool {
				return c.countRows(c.b, `SELECT count(*) FROM federation_outbox o JOIN activities a ON a.id = o.activity_id
					 WHERE a.activity_uri = $1 AND o.peer_id = $2 AND o.status = 'sent'`, upd, peerAonB) == 1
			})
			if n := c.countRows(c.b, `SELECT count(*) FROM federation_outbox o JOIN activities a ON a.id = o.activity_id WHERE a.activity_uri = $1`, upd); n != 1 {
				t.Fatalf("%d outbox rows for the Update, want 1 (A)", n)
			}
			if got := settledOnA(t, c, upd); got != "processed" {
				t.Fatalf("A: %s", got)
			}
			var body string
			var edited bool
			if err := c.a.pool.QueryRow(ctx, `SELECT body, edited_at IS NOT NULL FROM comments WHERE activity_uri = $1`, create).Scan(&body, &edited); err != nil {
				t.Fatal(err)
			}
			if body != text || !edited {
				t.Fatalf("A's comment: %q edited %v, want %q edited", body, edited, text)
			}
			readText(t, "after the edit", text)
		}
		if n := c.countRows(c.b, `SELECT count(*) FROM comments`); n != bCommentsBefore {
			t.Fatalf("B wrote %d local comments", n-bCommentsBefore)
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

	// ADR 0108's retraction surface: every share of the post ends on A and
	// B's received snapshot of it is gone; bob's comment is still his to
	// retract.
	t.Run("own comments: listed and retracted by record id after the share ended and the snapshot is gone", func(t *testing.T) {
		const own = "/federation/received-post-contributions/comments"
		var createID uuid.UUID
		var createObject string
		if err := c.b.pool.QueryRow(ctx, `SELECT id, object_uri FROM activities WHERE activity_uri = $1`, create).Scan(&createID, &createObject); err != nil {
			t.Fatal(err)
		}
		// deletes counts B's comment Deletes by bob and plain, and their outbox rows.
		deletes := func() (int, int) {
			return c.countRows(c.b, `SELECT count(*) FROM activities WHERE actor_user_ref IN ($1, $2) AND activity_type = 'Delete'`, bob, plain),
				c.countRows(c.b, `SELECT count(*) FROM federation_outbox o JOIN activities a ON a.id = o.activity_id
					 WHERE a.actor_user_ref IN ($1, $2) AND a.activity_type = 'Delete'`, bob, plain)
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
			d, r := deletes()
			acts, rows := recorded()
			raw := call(t, what, token, method, path, wantStatus)
			if d2, r2 := deletes(); d2 != d || r2 != r {
				t.Fatalf("%s recorded a Delete on B: %d -> %d, outbox rows %d -> %d", what, d, d2, r, r2)
			}
			if a2, r2 := recorded(); a2 != acts || r2 != rows {
				t.Fatalf("%s recorded a Create on B", what)
			}
			return raw
		}

		// Under the view regrant the conversation is not readable: an edit
		// is refused and records nothing.
		updatesBefore := c.countRows(c.b, `SELECT count(*) FROM activities WHERE actor_user_ref = $1 AND activity_type = 'Update'`, bob)
		if st, _, cc := onBAs(t, c, bobTok, http.MethodPatch, own+"/"+createID.String(), map[string]any{"body": "under view"}); st != http.StatusNotFound || cc != "no-store" {
			t.Fatalf("an edit under the view regrant: %d (%q), want 404 no-store", st, cc)
		}
		if n := c.countRows(c.b, `SELECT count(*) FROM activities WHERE actor_user_ref = $1 AND activity_type = 'Update'`, bob); n != updatesBefore {
			t.Fatalf("an edit under the view regrant recorded %d Updates", n-updatesBefore)
		}
		if st, _, cc := onBAs(t, c, bobTok, http.MethodGet, own+"/"+createID.String(), nil); st != http.StatusNotFound || cc != "no-store" {
			t.Fatalf("a read under the view regrant: %d (%q), want 404 no-store", st, cc)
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
		// for a snapshot that is gone. The comment's record names it only in
		// its own payload.
		if _, err := c.b.pool.Exec(ctx, `DELETE FROM federation_received_posts WHERE peer_id = $1 AND object_uri = $2`, peerAonB, postURI); err != nil {
			t.Fatal(err)
		}
		if st, _, _ := onBAs(t, c, bobTok, http.MethodGet, "/federation/received-posts/"+received.String(), nil); st != http.StatusNotFound {
			t.Fatalf("the gone post: %d, want 404", st)
		}

		unchanged(t, "anonymous list", "", http.MethodGet, own, http.StatusUnauthorized)
		unchanged(t, "anonymous retraction", "", http.MethodDelete, own+"/"+createID.String(), http.StatusUnauthorized)
		unchanged(t, "limit 0", bobTok, http.MethodGet, own+"?limit=0", http.StatusBadRequest)
		unchanged(t, "a cursor that is not one", bobTok, http.MethodGet, own+"?cursor=not-a-cursor", http.StatusBadRequest)

		// bob's list is his one comment, as only its record id and time.
		raw := unchanged(t, "bob's list", bobTok, http.MethodGet, own, http.StatusOK)
		var body map[string]json.RawMessage
		var items []map[string]json.RawMessage
		if json.Unmarshal(raw, &body) != nil || json.Unmarshal(body["items"], &items) != nil || len(body) != 1 || len(items) != 1 || len(items[0]) != 2 {
			t.Fatalf("bob's list: %s, want one item of exactly id and recorded_at", raw)
		}
		var listed uuid.UUID
		var recordedAt time.Time
		if json.Unmarshal(items[0]["id"], &listed) != nil || json.Unmarshal(items[0]["recorded_at"], &recordedAt) != nil || listed != createID {
			t.Fatalf("bob's list: %s, want the Create's record %s", raw, createID)
		}
		if raw := unchanged(t, "plain's list", plainTok, http.MethodGet, own, http.StatusOK); strings.TrimSpace(string(raw)) != `{"items":[]}` {
			t.Fatalf("plain's list: %s", raw)
		}

		// Another account's request and an unknown id: the same empty 204, nothing recorded.
		for _, tc := range []struct{ what, token, id string }{
			{"plain retracting bob's comment", plainTok, createID.String()},
			{"an unknown id", bobTok, uuid.NewString()},
		} {
			if raw := unchanged(t, tc.what, tc.token, http.MethodDelete, own+"/"+tc.id, http.StatusNoContent); len(raw) != 0 {
				t.Fatalf("%s: body %q, want none", tc.what, raw)
			}
		}

		// Two concurrent retractions by bob: both the empty 204, one Delete.
		// (Plain requests: a goroutine must not stop the test.)
		var wg sync.WaitGroup
		answers := make([]string, 2)
		for i := range answers {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				req, _ := http.NewRequest(http.MethodDelete, c.b.url+"/api/v1"+own+"/"+createID.String(), nil)
				req.Header.Set("Authorization", "Bearer "+bobTok)
				resp, err := (&http.Client{Transport: c.tr, Timeout: 30 * time.Second}).Do(req)
				if err != nil {
					answers[i] = err.Error()
					return
				}
				defer resp.Body.Close()
				raw, _ := io.ReadAll(resp.Body)
				answers[i] = fmt.Sprintf("%d %s %q", resp.StatusCode, resp.Header.Get("Cache-Control"), raw)
			}(i)
		}
		wg.Wait()
		if want := `204 no-store ""`; answers[0] != want || answers[1] != want {
			t.Fatalf("concurrent retractions answered %q, want two %s", answers, want)
		}
		if d, _ := deletes(); d != 1 {
			t.Fatalf("B recorded %d Deletes for two concurrent retractions, want 1", d)
		}
		var del, object, to, named string
		var toCount int
		if err := c.b.pool.QueryRow(ctx, `SELECT activity_uri, object_uri, to_uris->>0, jsonb_array_length(to_uris), payload->>'create_activity_uri'
			 FROM activities WHERE actor_user_ref = $1 AND activity_type = 'Delete' AND object_kind = 'comment'`, bob).
			Scan(&del, &object, &to, &toCount, &named); err != nil {
			t.Fatal(err)
		}
		if named != create || object != createObject || to != adminURIOnA || toCount != 1 {
			t.Fatalf("B's Delete: names %s object %s to %s (%d); want %s, %s, %s", named, object, to, toCount, create, createObject, adminURIOnA)
		}
		// No wider delivery than the Create's: it went to A alone, and so does the Delete.
		if n := c.countRows(c.b, `SELECT count(*) FROM federation_outbox o JOIN activities a ON a.id = o.activity_id WHERE a.activity_uri = $1`, create); n != 1 {
			t.Fatalf("fixture not established: the Create had %d outbox rows, want 1 (A)", n)
		}
		eventually(t, "B sends the Delete to A", func() bool {
			return c.countRows(c.b, `SELECT count(*) FROM federation_outbox o JOIN activities a ON a.id = o.activity_id
				 WHERE a.activity_uri = $1 AND o.peer_id = $2 AND o.status = 'sent'`, del, peerAonB) == 1
		})
		if n := c.countRows(c.b, `SELECT count(*) FROM federation_outbox o JOIN activities a ON a.id = o.activity_id WHERE a.activity_uri = $1`, del); n != 1 {
			t.Fatalf("%d outbox rows for the Delete, want 1 (A)", n)
		}
		if got := settledOnA(t, c, del); got != "processed" {
			t.Fatalf("A: %s", got)
		}
		if n := c.countRows(c.a, `SELECT count(*) FROM comments WHERE activity_uri = $1 AND deleted_at IS NOT NULL`, create); n != 1 {
			t.Fatalf("A has not soft-deleted bob's comment (%d)", n)
		}

		if raw := unchanged(t, "a repeated retraction", bobTok, http.MethodDelete, own+"/"+createID.String(), http.StatusNoContent); len(raw) != 0 {
			t.Fatalf("a repeated retraction: body %q, want none", raw)
		}
		if raw := unchanged(t, "bob's list after the retraction", bobTok, http.MethodGet, own, http.StatusOK); strings.TrimSpace(string(raw)) != `{"items":[]}` {
			t.Fatalf("bob's list after the retraction: %s", raw)
		}
		if st, _, _ := onBAs(t, c, bobTok, http.MethodPatch, own+"/"+createID.String(), map[string]any{"body": "after the retraction"}); st != http.StatusNotFound {
			t.Fatalf("an edit after the retraction: %d, want 404", st)
		}
		if st, _, _ := onBAs(t, c, bobTok, http.MethodGet, own+"/"+createID.String(), nil); st != http.StatusNotFound {
			t.Fatalf("a read after the retraction: %d, want 404", st)
		}
		if n := c.countRows(c.b, `SELECT count(*) FROM activities WHERE actor_user_ref = $1 AND activity_type = 'Update'`, bob); n != updatesBefore {
			t.Fatalf("an edit after the retraction recorded %d Updates", n-updatesBefore)
		}
	})
}

// #1608: a user of B replies, through B's own API, to a comment A's author
// made on a post A shared with B, and A applies it as a reply to that
// comment, on two production servers.
//
// A's author comments on the post through A's real comment API; A's
// conversation-1 sender delivers it to B under the exact peer-wide share,
// and B's received post shows it with A's own Create id. carol (B) posts
// POST /federation/received-posts/{id}/comments with that id as
// in_reply_to. B records her ordinary v1 comment Create, bound to A, with
// that id as its inReplyTo and no conversation-1 member, and sends it to A
// alone (no third recipient). A's inbox resolves the parent by its own
// stored delivery of that Create to B and applies carol's comment as the
// child of its author's comment. A parent B does not show (an unknown id,
// the post itself) is the ordinary 404 and records nothing; after a revoke
// a reply is 404 and under a view regrant 403, recording nothing either.
//
// Test-only, labelled where installed: TEST-ONLY ADVERTISEMENT of
// conversation-1; the TEST-ONLY key bootstrap of the comment gate.
func TestTwoStack_ReceivedPostReply(t *testing.T) {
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
	carol, carolURI, carolTok := userOnB(t, c, "carol", true)
	// TEST-ONLY key bootstrap, as the comment gate's.
	cacheRemoteKey(t, c.b, peerAonB, adminURIOnA, encKey(t, c.a, c.a.admin))
	cacheRemoteKey(t, c.a, peerBonA, carolURI, encKey(t, c.b, carol))
	c.runWorkers(c.a)
	c.runWorkers(c.b)
	bCommentsBefore := c.countRows(c.b, `SELECT count(*) FROM comments`)

	post := publicPostOnA(t, c)
	postURI := c.a.url + "/posts/" + post.String()
	shareID := shareOnA(t, c, post, peerBonA, "comment")
	received := receivedPostOnB(t, c, peerAonB, postURI)
	commentsPath := "/federation/received-posts/" + received.String() + "/comments"
	notFound := `{"error":"received post not found"}`

	// A's author comments; A delivers it to B under exactly this share,
	// peer-wide, and B's conversation shows it by A's Create id.
	parentID, parentCreate := commentOnA(t, c, post, nil, "Thanks for looking; the dusk pass is next.")
	outboxOnA(t, c, parentCreate, "sent")
	if n := c.countRows(c.a, `SELECT count(*) FROM federation_conversation_deliveries d
		 JOIN federation_outbox o ON o.id = d.outbox_id JOIN activities a ON a.id = d.activity_id
		 WHERE a.activity_uri = $1 AND d.peer_id = $2 AND d.share_id = $3 AND o.conversation_share_id = $3
		   AND o.target_user_url IS NULL AND o.status = 'sent'`, parentCreate, peerBonA, shareID); n != 1 {
		t.Fatalf("A holds %d sent peer-wide deliveries of its comment to B under the share, want 1", n)
	}
	eventually(t, "B's conversation shows A's comment", func() bool {
		_, ok := commentOnB(t, c, received, parentCreate)
		return ok
	})

	recorded := func() (int, int) {
		return c.countRows(c.b, `SELECT count(*) FROM activities WHERE actor_user_ref = $1 AND activity_type = 'Create'`, carol),
			c.countRows(c.b, `SELECT count(*) FROM federation_outbox o JOIN activities a ON a.id = o.activity_id
				 WHERE a.actor_user_ref = $1`, carol)
	}
	refused := func(t *testing.T, what string, body map[string]any, wantStatus int, wantBody string) {
		t.Helper()
		acts, rows := recorded()
		st, raw, cc := onBAs(t, c, carolTok, http.MethodPost, commentsPath, body)
		if st != wantStatus || cc != "no-store" || (wantBody != "" && strings.TrimSpace(string(raw)) != wantBody) {
			t.Fatalf("%s: %d (Cache-Control %q) %s, want %d no-store %s", what, st, cc, raw, wantStatus, wantBody)
		}
		if a, r := recorded(); a != acts || r != rows {
			t.Fatalf("%s recorded something on B: activities %d -> %d, outbox rows %d -> %d", what, acts, a, rows, r)
		}
	}

	t.Run("carol replies to A's comment through B's API and A applies it as that comment's child", func(t *testing.T) {
		st, raw, cc := onBAs(t, c, carolTok, http.MethodPost, commentsPath, map[string]any{
			"body": "  Looking forward to it.  ", "in_reply_to": parentCreate})
		var created struct {
			ActivityURI string `json:"activity_uri"`
			Content     string `json:"content"`
		}
		if st != http.StatusCreated || cc != "no-store" || json.Unmarshal(raw, &created) != nil || created.Content != "Looking forward to it." {
			t.Fatalf("reply: %d (Cache-Control %q) %s", st, cc, raw)
		}
		reply := created.ActivityURI
		// B: carol's Create names exactly A's Create id, bound to A and
		// addressed to the post's author alone.
		var payload []byte
		var to, cc2, boundPeer, parentOnWire string
		if err := c.b.pool.QueryRow(ctx, `SELECT payload, to_uris::text, cc_uris::text, payload->>'target_peer_id', payload->>'in_reply_to_uri'
			 FROM activities WHERE activity_uri = $1 AND actor_user_ref = $2 AND activity_type = 'Create' AND object_kind = 'comment'`, reply, carol).
			Scan(&payload, &to, &cc2, &boundPeer, &parentOnWire); err != nil {
			t.Fatal(err)
		}
		if parentOnWire != parentCreate || boundPeer != peerAonB.String() || to != `["`+adminURIOnA+`"]` || cc2 != "[]" {
			t.Fatalf("B recorded in_reply_to_uri %s, peer %s, to %s, cc %s", parentOnWire, boundPeer, to, cc2)
		}
		wire, err := federation.WireMembers(federation.ActivityCreate, "comment", payload, func(string) bool { return true })
		if err != nil {
			t.Fatal(err)
		}
		var inReplyTo string
		if json.Unmarshal(wire[federation.MemberInReplyTo], &inReplyTo) != nil || inReplyTo != parentCreate {
			t.Fatalf("the wire inReplyTo: %v", wire)
		}
		for name := range wire {
			if strings.Contains(name, "audience") || strings.Contains(name, "peer") {
				t.Fatalf("the wire members carry %q: %v", name, wire)
			}
		}
		// Sent to A alone.
		eventually(t, "B sends the reply to A", func() bool {
			return c.countRows(c.b, `SELECT count(*) FROM federation_outbox o JOIN activities a ON a.id = o.activity_id
				 WHERE a.activity_uri = $1 AND o.peer_id = $2 AND o.status = 'sent'`, reply, peerAonB) == 1
		})
		if n := c.countRows(c.b, `SELECT count(*) FROM federation_outbox o JOIN activities a ON a.id = o.activity_id WHERE a.activity_uri = $1`, reply); n != 1 {
			t.Fatalf("%d outbox rows for the reply, want 1 (A)", n)
		}
		// A: applied as carol's reply to its author's comment, from B, with
		// no conversation-1 member on what it received (the stored envelope
		// is sealed to the post's author, so its inReplyTo is read from the
		// applied row below).
		if got := settledOnA(t, c, reply); got != "processed" {
			t.Fatalf("A: %s", got)
		}
		var fromPeer uuid.UUID
		var audience bool
		if err := c.a.pool.QueryRow(ctx, `SELECT peer_id, envelope_json ? 'aa:audience' FROM federation_inbox WHERE activity_uri = $1`, reply).
			Scan(&fromPeer, &audience); err != nil || fromPeer != peerBonA || audience {
			t.Fatalf("A's inbox row: peer %s (%v), aa:audience %v", fromPeer, err, audience)
		}
		var kind, actor, body string
		var targetID, fromPeerRow uuid.UUID
		var parent, root *uuid.UUID
		var depth int
		var author *int64
		if err := c.a.pool.QueryRow(ctx, `SELECT target_kind, target_id, parent_id, root_id, depth, peer_id, actor_uri, author_user_ref, body
			 FROM comments WHERE activity_uri = $1`, reply).Scan(&kind, &targetID, &parent, &root, &depth, &fromPeerRow, &actor, &author, &body); err != nil {
			t.Fatalf("reply row on A: %v", err)
		}
		if kind != "post" || targetID != post || parent == nil || *parent != parentID || root == nil || *root != parentID || depth != 1 ||
			fromPeerRow != peerBonA || actor != carolURI || author != nil || body != "Looking forward to it." {
			t.Fatalf("A's row: %s %s parent %v root %v depth %d peer %s actor %s author %v body %q", kind, targetID, parent, root, depth, fromPeerRow, actor, author, body)
		}
		if n := c.countRows(c.b, `SELECT count(*) FROM comments`); n != bCommentsBefore {
			t.Fatalf("B wrote %d local comments", n-bCommentsBefore)
		}
	})

	t.Run("a parent B does not show is the ordinary 404 and records nothing", func(t *testing.T) {
		refused(t, "an unknown Create id", map[string]any{"body": "x", "in_reply_to": c.a.url + "/activities/" + uuid.NewString()}, http.StatusNotFound, notFound)
		refused(t, "the post as the parent", map[string]any{"body": "x", "in_reply_to": postURI}, http.StatusNotFound, notFound)
		refused(t, "an empty in_reply_to", map[string]any{"body": "x", "in_reply_to": ""}, http.StatusBadRequest, "")
	})

	t.Run("after a revoke a reply is 404, under a view regrant 403; nothing is recorded", func(t *testing.T) {
		if st := c.api(c.a, http.MethodDelete, "/admin/federation/shares/"+shareID.String(), nil, nil); st != http.StatusNoContent {
			t.Fatalf("revoke: %d", st)
		}
		eventually(t, "B ends the grant", func() bool {
			return c.countRows(c.b, `SELECT count(*) FROM federation_inbound_grants WHERE peer_id = $1 AND object_uri = $2 AND state = 'live'`,
				peerAonB, postURI) == 0
		})
		refused(t, "revoked", map[string]any{"body": "after the revoke", "in_reply_to": parentCreate}, http.StatusNotFound, notFound)
		shareOnA(t, c, post, peerBonA, "view")
		eventually(t, "B shows the post again under the view regrant", func() bool {
			st, _, _ := onBAs(t, c, carolTok, http.MethodGet, "/federation/received-posts/"+received.String(), nil)
			return st == http.StatusOK
		})
		refused(t, "view regrant", map[string]any{"body": "under view", "in_reply_to": parentCreate}, http.StatusForbidden, "")
		if n := c.countRows(c.a, `SELECT count(*) FROM comments WHERE target_kind = 'post' AND target_id = $1`, post); n != 2 {
			t.Fatalf("%d comments on A's post, want its author's and carol's reply", n)
		}
		if a, r := recorded(); a != 1 || r != 1 {
			t.Fatalf("B recorded %d comment Creates with %d outbox rows for carol, want 1 and 1", a, r)
		}
	})
}

// #1608: a user of B replies, through B's own API, to a comment that dana, a
// member of A who is not the post's author, made on a post A shared with B.
// A applies the reply as the child of dana's comment and notifies as a local
// reply does: the post's author gets the existing comment_on_my_post once
// and dana exactly one reply_to_my_comment on her exact comment, with no
// local actor and only the remote actor's metadata. B sending the same
// Create again (a transport retry) changes nothing on A.
//
// Test-only, labelled where installed: TEST-ONLY ADVERTISEMENT of
// conversation-1; the TEST-ONLY key bootstrap of the comment gate.
func TestTwoStack_ReceivedPostReplyNotifiesTheParentAuthor(t *testing.T) {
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
	carol, carolURI, carolTok := userOnB(t, c, "carol", true)
	// TEST-ONLY key bootstrap, as the comment gate's.
	cacheRemoteKey(t, c.b, peerAonB, adminURIOnA, encKey(t, c.a, c.a.admin))
	cacheRemoteKey(t, c.a, peerBonA, carolURI, encKey(t, c.b, carol))
	c.runWorkers(c.a)
	c.runWorkers(c.b)

	// dana: an approved member of A with the Base role (posts.comment), her
	// actor keys and an API token of her own.
	danaName := "dana" + uuid.NewString()[:6]
	var dana int64
	if err := c.a.pool.QueryRow(ctx, `INSERT INTO "user" (username, fullname, approved) VALUES ($1, 'Dana', 1) RETURNING ref`, danaName).Scan(&dana); err != nil {
		t.Fatal(err)
	}
	if _, err := users.NewHandler(c.a.pool, c.logger, nil).EnsureActorKeyMaterial(ctx, dana, c.a.url, danaName); err != nil {
		t.Fatal(err)
	}
	if tag, err := c.a.pool.Exec(ctx, `INSERT INTO user_roles (user_ref, role_id) SELECT $1, id FROM roles WHERE name = 'Base'`, dana); err != nil || tag.RowsAffected() != 1 {
		t.Fatalf("grant dana the Base role: %v", err)
	}
	danaTok, err := auth.NewAPIToken()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.a.pool.Exec(ctx, `INSERT INTO api_tokens (user_ref, name, token_hash) VALUES ($1, 'twostack member', $2)`,
		dana, auth.HashAPIToken(danaTok)); err != nil {
		t.Fatal(err)
	}

	post := publicPostOnA(t, c)
	postURI := c.a.url + "/posts/" + post.String()
	shareOnA(t, c, post, peerBonA, "comment")
	received := receivedPostOnB(t, c, peerAonB, postURI)

	// dana comments on the admin's post through A's real comment API.
	b, _ := json.Marshal(map[string]any{"body": "Dana's note on the harbour series."})
	req, _ := http.NewRequest(http.MethodPost, c.a.url+"/api/v1/posts/"+post.String()+"/comments", bytes.NewReader(b))
	req.Header.Set("Authorization", "Bearer "+danaTok)
	req.Header.Set("Content-Type", "application/json")
	resp, err := (&http.Client{Transport: c.tr, Timeout: 30 * time.Second}).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	var made struct {
		ID uuid.UUID `json:"id"`
	}
	if resp.StatusCode != http.StatusCreated || json.Unmarshal(raw, &made) != nil {
		t.Fatalf("dana's comment: %d %s", resp.StatusCode, raw)
	}
	parentID := made.ID
	var parentCreate string
	if err := c.a.pool.QueryRow(ctx, `SELECT activity_uri FROM activities WHERE activity_type = 'Create' AND object_kind = 'comment'
		 AND object_local_id = $1 AND actor_user_ref = $2`, parentID.String(), dana).Scan(&parentCreate); err != nil {
		t.Fatal(err)
	}
	outboxOnA(t, c, parentCreate, "sent")
	eventually(t, "B's conversation shows dana's comment", func() bool {
		_, ok := commentOnB(t, c, received, parentCreate)
		return ok
	})

	notices := func(recipient int64, verb string) int {
		return c.countRows(c.a, `SELECT count(*) FROM notifications WHERE recipient_user_ref = $1 AND verb = $2`, recipient, verb)
	}
	ownerBefore := notices(c.a.admin, "comment_on_my_post")
	if n := notices(dana, "reply_to_my_comment"); n != 0 {
		t.Fatalf("dana holds %d reply notifications before any reply", n)
	}
	var reply string

	t.Run("carol replies to dana's comment: the owner's notice once, dana's reply notice once", func(t *testing.T) {
		st, raw, _ := onBAs(t, c, carolTok, http.MethodPost, "/federation/received-posts/"+received.String()+"/comments", map[string]any{
			"body": "Lovely note, Dana.", "in_reply_to": parentCreate})
		var created struct {
			ActivityURI string `json:"activity_uri"`
		}
		if st != http.StatusCreated || json.Unmarshal(raw, &created) != nil {
			t.Fatalf("reply: %d %s", st, raw)
		}
		reply = created.ActivityURI
		if got := settledOnA(t, c, reply); got != "processed" {
			t.Fatalf("A: %s", got)
		}
		var replyID uuid.UUID
		var parent *uuid.UUID
		if err := c.a.pool.QueryRow(ctx, `SELECT id, parent_id FROM comments WHERE activity_uri = $1`, reply).Scan(&replyID, &parent); err != nil ||
			parent == nil || *parent != parentID {
			t.Fatalf("A's reply row: parent %v (%v), want dana's %s", parent, err, parentID)
		}
		if n := notices(c.a.admin, "comment_on_my_post"); n != ownerBefore+1 {
			t.Fatalf("the post owner's comment_on_my_post: %d -> %d, want one more", ownerBefore, n)
		}
		if n := notices(c.a.admin, "reply_to_my_comment"); n != 0 {
			t.Fatalf("the post owner got %d reply notifications", n)
		}
		var actor *int64
		var kind, target, actorURI, commentID, remote string
		if err := c.a.pool.QueryRow(ctx, `SELECT actor_user_ref, target_kind, target_id, payload->>'actor_uri', payload->>'comment_id', payload->>'is_remote'
			 FROM notifications WHERE recipient_user_ref = $1 AND verb = 'reply_to_my_comment'`, dana).
			Scan(&actor, &kind, &target, &actorURI, &commentID, &remote); err != nil {
			t.Fatalf("dana's reply notification: %v", err)
		}
		if actor != nil || kind != "comment" || target != parentID.String() || actorURI != carolURI || commentID != replyID.String() || remote != "true" {
			t.Fatalf("dana's notification: actor %v target %s %s actor_uri %s comment %s remote %s", actor, kind, target, actorURI, commentID, remote)
		}
		if n := c.countRows(c.a, `SELECT count(*) FROM notifications WHERE recipient_user_ref = $1 AND verb = 'reply_to_my_comment'
			 AND payload ? 'content'`, dana); n != 0 {
			t.Fatal("dana's notification carries the reply's text")
		}
	})

	t.Run("B sends the same Create again: A changes nothing", func(t *testing.T) {
		var before time.Time
		if err := c.b.pool.QueryRow(ctx, `UPDATE federation_outbox SET status = 'queued', next_attempt_at = now()
			WHERE activity_id = (SELECT id FROM activities WHERE activity_uri = $1) RETURNING last_attempt_at`, reply).Scan(&before); err != nil {
			t.Fatal(err)
		}
		_, _ = c.b.pool.Exec(ctx, `SELECT pg_notify('federation_outbox_pending', '')`)
		eventually(t, "B delivers the reply again", func() bool {
			var st string
			var last time.Time
			_ = c.b.pool.QueryRow(ctx, `SELECT o.status, o.last_attempt_at FROM federation_outbox o
				JOIN activities a ON a.id = o.activity_id WHERE a.activity_uri = $1`, reply).Scan(&st, &last)
			return st == "sent" && last.After(before)
		})
		if n := c.countRows(c.a, `SELECT count(*) FROM comments WHERE activity_uri = $1`, reply); n != 1 {
			t.Fatalf("%d rows of the reply on A after the retry", n)
		}
		if n := notices(dana, "reply_to_my_comment"); n != 1 {
			t.Fatalf("dana's reply notifications after the retry: %d, want 1", n)
		}
		if n := notices(c.a.admin, "comment_on_my_post"); n != ownerBefore+1 {
			t.Fatalf("the post owner's notices after the retry: %d, want %d", n, ownerBefore+1)
		}
	})
}
