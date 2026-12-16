// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// #1608, spec v1 §16.8 (migration 00131), a conversation Like and its Undo
// from origin to a peer-wide grant and two named recipients, on two real
// instances wired as in production, with conversation-1 advertised in this
// test only. A's admin shares a public post through A's real share API with
// B peer-wide at comment scope, with alice and bob (users of B) by named
// grants at comment scope, and with carol at view scope. The admin's Like
// and Unlike through A's real POST and DELETE /posts/{id}/like go, by A's
// dispatcher and delivery worker, in clear under the peer-wide grant and
// sealed to each named user under that user's own grant; B's receipt,
// dispatcher and claim step apply each to its own grant's association, and
// B's received-post read API shows each record's own count. While every
// delivery sealed to bob is held, the others go and are counted; a replay
// changes nothing; after bob's grant expires on A, the Undo still reaches
// bob under his grant; with sealing unavailable for B, a named Like is
// refused on A while the peer-wide one goes.
package twostack_test

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/google/uuid"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/peer"
)

func TestTwoStack_ConversationNamedLike(t *testing.T) {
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
	alice, aliceURI, aliceTok := userOnB(t, c, "alice", true)
	bob, bobURI, bobTok := userOnB(t, c, "bob", true)
	carol, carolURI, carolTok := userOnB(t, c, "carol", true)
	_, _, viewerTok := userOnB(t, c, "viewer", true)
	_, _, outsiderTok := userOnB(t, c, "outsider", true)
	// TEST-ONLY key bootstrap, as the named comment gate's.
	cacheRemoteKey(t, c.b, peerAonB, c.a.url+"/users/"+adminName, encKey(t, c.a, c.a.admin))
	for ref, uri := range map[int64]string{alice: aliceURI, bob: bobURI, carol: carolURI} {
		cacheRemoteKey(t, c.a, peerBonA, uri, encKey(t, c.b, ref))
	}
	front := &namedHoldFront{}
	c.b.setInboxFront(front.serve)
	c.runWorkers(c.a)
	c.runWorkers(c.b)

	post := publicPostOnA(t, c)
	share := func(target any, scope string) (uuid.UUID, string) {
		t.Helper()
		var out struct {
			ID uuid.UUID `json:"id"`
		}
		if st := c.api(c.a, http.MethodPost, "/admin/federation/shares",
			map[string]any{"object_kind": "post", "object_id": post, "peer_id": peerBonA, "scope": scope, "target_user_url": target}, &out); st != http.StatusCreated {
			t.Fatalf("share: %d", st)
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
	// rowOnA is A's delivery row of activity to recipient ("" the peer as a
	// whole).
	rowOnA := func(activity, recipient string) (status, refused string, encrypted, ok bool) {
		err := c.a.pool.QueryRow(ctx, `SELECT o.status, COALESCE(o.refused_reason, ''), o.was_encrypted FROM federation_outbox o
			 JOIN activities a ON a.id = o.activity_id WHERE a.activity_uri = $1 AND o.target_user_url IS NOT DISTINCT FROM NULLIF($2, '')`,
			activity, recipient).Scan(&status, &refused, &encrypted)
		return status, refused, encrypted, err == nil
	}
	bringForward := func(activity string) {
		_, _ = c.a.pool.Exec(ctx, `UPDATE federation_outbox o SET next_attempt_at = NOW() FROM activities a
			 WHERE a.id = o.activity_id AND a.activity_uri = $1 AND o.status = 'queued'`, activity)
		kickOutboxA(c)
	}
	rowReaches := func(activity, recipient, want string) {
		t.Helper()
		eventually(t, "A's row of "+activity+" to "+recipient+" is "+want, func() bool {
			st, _, _, ok := rowOnA(activity, recipient)
			if ok && st == "queued" {
				bringForward(activity)
			}
			return ok && st == want
		})
	}
	// count is the received post's answer to token: its status and its
	// conversation Like count (nil when omitted).
	count := func(token string, id uuid.UUID) (int, *int) {
		t.Helper()
		st, raw, _ := onBAs(t, c, token, http.MethodGet, "/federation/received-posts/"+id.String(), nil)
		var d struct {
			Likes *int `json:"conversation_like_count"`
		}
		_ = json.Unmarshal(raw, &d)
		return st, d.Likes
	}
	counts := func(what, token string, id uuid.UUID, want int) {
		t.Helper()
		eventually(t, what, func() bool {
			st, n := count(token, id)
			return st == http.StatusOK && n != nil && *n == want
		})
	}
	latest := func(typ string) string {
		t.Helper()
		var uri string
		if err := c.a.pool.QueryRow(ctx, `SELECT activity_uri FROM activities WHERE activity_type = $1 AND source = 'local'
			 ORDER BY published_at DESC, id DESC LIMIT 1`, typ).Scan(&uri); err != nil {
			t.Fatal(err)
		}
		return uri
	}
	like := func() string {
		t.Helper()
		if st := c.api(c.a, http.MethodPost, "/posts/"+post.String()+"/like", nil, nil); st != http.StatusNoContent {
			t.Fatalf("POST like on A: %d", st)
		}
		return latest("Like")
	}
	unlike := func() string {
		t.Helper()
		if st := c.api(c.a, http.MethodDelete, "/posts/"+post.String()+"/like", nil, nil); st != http.StatusNoContent {
			t.Fatalf("DELETE like on A: %d", st)
		}
		return latest("Undo")
	}

	_, wideGrant := share(nil, "comment")
	_, aliceGrant := share(aliceURI, "comment")
	bobShare, bobGrant := share(bobURI, "comment")
	_, carolGrant := share(carolURI, "view")
	wideRec, aliceRec, bobRec, carolRec := record(wideGrant), record(aliceGrant), record(bobGrant), record(carolGrant)
	counts("the peer-wide record before any Like", viewerTok, wideRec, 0)
	counts("alice before any Like", aliceTok, aliceRec, 0)

	var l string
	t.Run("a Like goes to each route; bob's held delivery holds only bob", func(t *testing.T) {
		front.hold(bobURI, bobURI) // every delivery sealed to bob
		l = like()
		rowReaches(l, "", "sent")
		rowReaches(l, aliceURI, "sent")
		if _, _, enc, _ := rowOnA(l, aliceURI); !enc {
			t.Fatal("A's Like row to alice was not sealed")
		}
		if _, _, _, ok := rowOnA(l, carolURI); ok {
			t.Fatal("A queued the Like to carol's view grant")
		}
		counts("the peer-wide record after the Like", viewerTok, wideRec, 1)
		counts("alice after the Like", aliceTok, aliceRec, 1)
		eventually(t, "B refuses bob's delivery for now", func() bool {
			front.mu.Lock()
			defer front.mu.Unlock()
			return front.held > 0
		})
		if st, n := count(bobTok, bobRec); st != http.StatusOK || n == nil || *n != 0 {
			t.Fatalf("bob's record while his delivery is held: %d %v", st, n)
		}
		front.release()
		rowReaches(l, bobURI, "sent")
		counts("bob after his delivery", bobTok, bobRec, 1)
		if st, n := count(carolTok, carolRec); st != http.StatusOK || n != nil {
			t.Fatalf("carol's view record: %d count %v; want no count", st, n)
		}
		for _, id := range []uuid.UUID{aliceRec, bobRec} {
			if st, _ := count(outsiderTok, id); st != http.StatusNotFound {
				t.Fatalf("an outside user reads %s: %d", id, st)
			}
		}
		if st, _ := count(aliceTok, bobRec); st != http.StatusNotFound {
			t.Fatalf("alice reads bob's record: %d", st)
		}
	})

	t.Run("a replay changes nothing", func(t *testing.T) {
		if _, err := c.a.pool.Exec(ctx, `UPDATE federation_outbox o SET status = 'queued', next_attempt_at = NOW()
			 FROM activities a WHERE a.id = o.activity_id AND a.activity_uri = $1 AND o.target_user_url = $2`, l, aliceURI); err != nil {
			t.Fatal(err)
		}
		kickOutboxA(c)
		rowReaches(l, aliceURI, "sent")
		var rows, receipts int
		if err := c.b.pool.QueryRow(ctx, `SELECT count(DISTINCT i.id), count(r.*) FROM federation_inbox i
			 LEFT JOIN federation_inbox_conversation_receipts r ON r.inbox_id = i.id WHERE i.activity_uri = $1`, l).Scan(&rows, &receipts); err != nil || rows != 1 || receipts != 3 {
			t.Fatalf("B's rows of the Like after the replay: %d rows, %d receipts (%v)", rows, receipts, err)
		}
		counts("alice after the replay", aliceTok, aliceRec, 1)
	})

	t.Run("after bob's grant expires on A, the Undo still reaches him under his grant", func(t *testing.T) {
		if _, err := c.a.pool.Exec(ctx, `UPDATE federation_shares SET expires_at = now() - interval '1 second' WHERE id = $1`, bobShare); err != nil {
			t.Fatal(err)
		}
		u := unlike()
		rowReaches(u, "", "sent")
		rowReaches(u, aliceURI, "sent")
		rowReaches(u, bobURI, "sent")
		var route uuid.UUID
		if err := c.a.pool.QueryRow(ctx, `SELECT o.conversation_share_id FROM federation_outbox o JOIN activities a ON a.id = o.activity_id
			 WHERE a.activity_uri = $1 AND o.target_user_url = $2`, u, bobURI).Scan(&route); err != nil || route != bobShare {
			t.Fatalf("the Undo to bob is under %v, want %v (%v)", route, bobShare, err)
		}
		counts("the peer-wide record after the Undo", viewerTok, wideRec, 0)
		counts("alice after the Undo", aliceTok, aliceRec, 0)
		eventually(t, "B undoes bob's association", func() bool {
			var undone bool
			err := c.b.pool.QueryRow(ctx, `SELECT a.undone_at IS NOT NULL FROM federation_received_conversation_like_associations a
				 JOIN federation_received_conversation_likes cl ON cl.id = a.like_id
				 WHERE cl.activity_uri = $1 AND a.grant_activity_uri = $2`, l, bobGrant).Scan(&undone)
			return err == nil && undone
		})
	})

	t.Run("with sealing unavailable for B, a named Like is refused and the peer-wide one goes", func(t *testing.T) {
		if _, err := c.a.pool.Exec(ctx, `UPDATE federation_peers SET capabilities = capabilities - $2 WHERE id = $1`,
			peerBonA, string(peer.CapE2EEncrypted)); err != nil {
			t.Fatal(err)
		}
		l2 := like()
		rowReaches(l2, "", "sent")
		rowReaches(l2, aliceURI, "refused")
		if _, refused, enc, _ := rowOnA(l2, aliceURI); refused != "encryption_required_but_unavailable" || enc {
			t.Fatalf("A's refused Like row to alice: %q encrypted %v", refused, enc)
		}
		if _, _, _, ok := rowOnA(l2, bobURI); ok {
			t.Fatal("A queued a new Like under bob's expired grant")
		}
		counts("the peer-wide record after the second Like", viewerTok, wideRec, 1)
		if st, n := count(aliceTok, aliceRec); st != http.StatusOK || n == nil || *n != 0 {
			t.Fatalf("alice's record after the refused Like: %d %v", st, n)
		}
		if _, err := c.a.pool.Exec(ctx, `UPDATE federation_peers SET capabilities = capabilities || to_jsonb($2::text) WHERE id = $1`,
			peerBonA, string(peer.CapE2EEncrypted)); err != nil {
			t.Fatal(err)
		}
	})
}
