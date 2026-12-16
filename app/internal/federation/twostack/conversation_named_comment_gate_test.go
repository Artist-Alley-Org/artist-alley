// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// #1608, spec v1 §16.8 (ADR 0108), a named comment from origin to two
// named recipients, on two real instances wired as in production, with
// conversation-1 advertised in this test only. A's admin shares a public
// post through A's real share API with users of B: alice and bob at
// comment scope, carol (a third, unrelated subscriber) at view scope, dave
// at comment scope whose encryption key A can never obtain, and erin
// at comment scope, revoked before anything is said. The admin's comment
// and replies through A's real comment API go, by A's dispatcher and
// delivery worker, as one delivery per named grant, each sealed to its own
// user under its own grant; B's receipt, dispatcher and claim step apply
// them to one logical comment associated with each grant, read by each user
// only through their own record. Nothing reaches carol, dave or erin.
// A reply to bob waits on A while bob's own delivery of its parent is
// held, although alice's was delivered. After alice's account is removed
// on B, bob's late delivery of a comment alice already received still
// applies through bob's own receipt.

package twostack_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/peer"
)

// namedHoldFront answers 503 to every request to B's inbox that carries one of
// its holds (an activity id and the key id of the user it is sealed to),
// so A keeps that delivery queued and retries it; everything else is
// forwarded with its exact bytes.
type namedHoldFront struct {
	mu    sync.Mutex
	holds [][2]string
	held  int
}

func (f *namedHoldFront) hold(activity, recipient string) {
	if activity == "" || recipient == "" {
		panic("namedHoldFront: an empty hold would hold everything")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.holds = append(f.holds, [2]string{activity, recipient + "#encryption-key"})
}

func (f *namedHoldFront) release() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.holds = nil
}

func (f *namedHoldFront) serve(w http.ResponseWriter, r *http.Request, h http.Handler) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, "unreadable", http.StatusBadRequest)
		return
	}
	f.mu.Lock()
	for _, hd := range f.holds {
		if bytes.Contains(body, []byte(hd[0])) && bytes.Contains(body, []byte(hd[1])) {
			f.held++
			f.mu.Unlock()
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
	}
	f.mu.Unlock()
	forward(w, r, h, body)
}

func TestTwoStack_ConversationNamedComment(t *testing.T) {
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
	carol, carolURI, carolTok := userOnB(t, c, "carol", true)
	_, daveURI, _ := userOnB(t, c, "dave", true)
	erin, erinURI, _ := userOnB(t, c, "erin", true)
	_, _, outsiderTok := userOnB(t, c, "outsider", true)
	// TEST-ONLY key bootstrap, as the named view gate's: each user's own
	// encryption key and each side's cache of the other's public key. dave
	// has none: A can never seal to dave.
	cacheRemoteKey(t, c.b, peerAonB, adminURIOnA, encKey(t, c.a, c.a.admin))
	for ref, uri := range map[int64]string{alice: aliceURI, bob: bobURI, carol: carolURI, erin: erinURI} {
		cacheRemoteKey(t, c.a, peerBonA, uri, encKey(t, c.b, ref))
	}
	front := &namedHoldFront{}
	c.b.setInboxFront(front.serve)
	c.runWorkers(c.a)
	c.runWorkers(c.b)

	post := publicPostOnA(t, c)
	share := func(t *testing.T, target, scope string) (uuid.UUID, string) {
		t.Helper()
		var out struct {
			ID uuid.UUID `json:"id"`
		}
		if st := c.api(c.a, http.MethodPost, "/admin/federation/shares",
			map[string]any{"object_kind": "post", "object_id": post, "peer_id": peerBonA, "scope": scope, "target_user_url": target}, &out); st != http.StatusCreated {
			t.Fatalf("named share: %d", st)
		}
		var activity string
		if err := c.a.pool.QueryRow(ctx, `SELECT a.activity_uri FROM federation_shares s JOIN activities a ON a.id = s.granted_activity_id
			 WHERE s.id = $1`, out.ID).Scan(&activity); err != nil {
			t.Fatal(err)
		}
		outboxOnA(t, c, activity, "sent")
		return out.ID, activity
	}
	record := func(t *testing.T, grant string) uuid.UUID {
		t.Helper()
		var id uuid.UUID
		eventually(t, "B holds the received post of "+grant, func() bool {
			return c.b.pool.QueryRow(ctx, `SELECT id FROM federation_received_posts WHERE peer_id = $1 AND grant_activity_uri = $2`,
				peerAonB, grant).Scan(&id) == nil
		})
		return id
	}
	// rowOnA is A's delivery row of activity to exactly recipient.
	rowOnA := func(activity, recipient string) (status, lastErr string, encrypted bool, ok bool) {
		err := c.a.pool.QueryRow(ctx, `SELECT o.status, COALESCE(o.last_error, ''), o.was_encrypted FROM federation_outbox o
			 JOIN activities a ON a.id = o.activity_id WHERE a.activity_uri = $1 AND o.target_user_url = $2`, activity, recipient).
			Scan(&status, &lastErr, &encrypted)
		return status, lastErr, encrypted, err == nil
	}
	// bringForward makes A's queued rows of activity due now.
	bringForward := func(activity string) {
		_, _ = c.a.pool.Exec(ctx, `UPDATE federation_outbox o SET next_attempt_at = NOW() FROM activities a
			 WHERE a.id = o.activity_id AND a.activity_uri = $1 AND o.status = 'queued'`, activity)
		kickOutboxA(c)
	}
	rowReaches := func(t *testing.T, activity, recipient, want string) {
		t.Helper()
		eventually(t, "A's row of "+activity+" to "+recipient+" is "+want, func() bool {
			st, lastErr, _, ok := rowOnA(activity, recipient)
			if ok && st == "queued" && lastErr != "" {
				bringForward(activity)
			}
			return ok && st == want
		})
	}
	type detail struct {
		Visible  bool `json:"conversation_visible"`
		Comments []struct {
			ActivityURI string  `json:"activity_uri"`
			InReplyTo   *string `json:"in_reply_to"`
		} `json:"comments"`
	}
	read := func(t *testing.T, token string, id uuid.UUID) (int, detail) {
		t.Helper()
		st, raw, _ := onBAs(t, c, token, http.MethodGet, "/federation/received-posts/"+id.String(), nil)
		var d detail
		_ = json.Unmarshal(raw, &d)
		return st, d
	}
	reads := func(t *testing.T, what, token string, id uuid.UUID, want ...string) {
		t.Helper()
		eventually(t, what, func() bool {
			st, d := read(t, token, id)
			if st != http.StatusOK || !d.Visible || len(d.Comments) != len(want) {
				return false
			}
			for i, w := range want {
				if d.Comments[i].ActivityURI != w {
					return false
				}
			}
			return true
		})
	}
	// receiptsOnB is B's receipts of activity: account by grant.
	receiptsOnB := func(t *testing.T, activity string) (map[string]int64, map[string]string) {
		t.Helper()
		rows, err := c.b.pool.Query(ctx, `SELECT r.grant_activity_uri, COALESCE(r.recipient_user_ref, 0), r.logical_digest
			 FROM federation_inbox_conversation_receipts r JOIN federation_inbox i ON i.id = r.inbox_id WHERE i.activity_uri = $1`, activity)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		acct, digest := map[string]int64{}, map[string]string{}
		for rows.Next() {
			var g, d string
			var ref int64
			if err := rows.Scan(&g, &ref, &d); err != nil {
				t.Fatal(err)
			}
			acct[g], digest[g] = ref, d
		}
		return acct, digest
	}

	_, aliceGrant := share(t, aliceURI, "comment")
	_, bobGrant := share(t, bobURI, "comment")
	_, carolGrant := share(t, carolURI, "view")
	_, daveGrant := share(t, daveURI, "comment")
	erinShare, erinGrant := share(t, erinURI, "comment")
	aliceRecord, bobRecord, carolRecord := record(t, aliceGrant), record(t, bobGrant), record(t, carolGrant)
	record(t, erinGrant)
	// erin's grant is revoked before anything is said. dave's grant is live
	// on A; its aa:Share could not be sealed and went in clear (the
	// existing aa:Share behavior, outside this slice), B's outcome logged.
	var daveStatus, daveReason string
	eventually(t, "B settles dave's aa:Share", func() bool {
		return c.b.pool.QueryRow(ctx, `SELECT status, COALESCE(reject_reason, '') FROM federation_inbox WHERE activity_uri = $1`,
			daveGrant).Scan(&daveStatus, &daveReason) == nil && daveStatus != "pending"
	})
	t.Logf("B's inbox row of dave's aa:Share (sent in clear): %s %s", daveStatus, daveReason)
	if st := c.api(c.a, http.MethodDelete, "/admin/federation/shares/"+erinShare.String(), nil, nil); st != http.StatusNoContent {
		t.Fatalf("revoke erin's share: %d", st)
	}

	var first string
	t.Run("one comment, one sealed delivery per named grant, one logical contribution", func(t *testing.T) {
		_, first = commentOnA(t, c, post, nil, "Hello, named readers.")
		var n int
		eventually(t, "A queues the comment", func() bool {
			return c.a.pool.QueryRow(ctx, `SELECT count(*) FROM federation_outbox o JOIN activities a ON a.id = o.activity_id
				 WHERE a.activity_uri = $1`, first).Scan(&n) == nil && n > 0
		})
		if n != 3 {
			t.Fatalf("A's rows of the comment: %d; want alice, bob and dave only", n)
		}
		for _, u := range []string{carolURI, erinURI} {
			if _, _, _, ok := rowOnA(first, u); ok {
				t.Fatalf("A queued the comment to %s", u)
			}
		}
		rowReaches(t, first, aliceURI, "sent")
		rowReaches(t, first, bobURI, "sent")
		rowReaches(t, first, daveURI, "refused")
		for _, u := range []string{aliceURI, bobURI} {
			if _, _, enc, _ := rowOnA(first, u); !enc {
				t.Fatalf("A's row to %s was not sealed", u)
			}
		}
		var shares int
		if err := c.a.pool.QueryRow(ctx, `SELECT count(DISTINCT o.conversation_share_id) FROM federation_outbox o JOIN activities a ON a.id = o.activity_id
			 WHERE a.activity_uri = $1`, first).Scan(&shares); err != nil || shares != 3 {
			t.Fatalf("A's rows of the comment name %d shares (%v)", shares, err)
		}
		reads(t, "alice reads the comment", aliceTok, aliceRecord, first)
		reads(t, "bob reads the comment", bobTok, bobRecord, first)
		acct, digest := receiptsOnB(t, first)
		if len(acct) != 2 || acct[aliceGrant] != alice || acct[bobGrant] != bob || digest[aliceGrant] != digest[bobGrant] {
			t.Fatalf("B's receipts of the comment: %v %v", acct, digest)
		}
		var sealedRow, sealedClaim bool
		var rowCipher, claimCipher string
		if err := c.b.pool.QueryRow(ctx, `SELECT i.envelope_json ? 'encryption', i.envelope_json -> 'encryption' ->> 'ciphertext',
			       c.envelope_json ? 'encryption', c.envelope_json -> 'encryption' ->> 'ciphertext'
			  FROM federation_inbox i JOIN federation_inbox_conversation_claims c ON c.inbox_id = i.id WHERE i.activity_uri = $1`, first).
			Scan(&sealedRow, &rowCipher, &sealedClaim, &claimCipher); err != nil {
			t.Fatal(err)
		}
		if !sealedRow || !sealedClaim || rowCipher == "" || rowCipher == claimCipher {
			t.Fatalf("B's two deliveries: sealed %v/%v, distinct ciphertext %v", sealedRow, sealedClaim, rowCipher != claimCipher)
		}
		var logical, assoc int
		if err := c.b.pool.QueryRow(ctx, `SELECT count(DISTINCT rc.id), count(a.*) FROM federation_received_post_comments rc
			 LEFT JOIN federation_received_comment_associations a ON a.comment_id = rc.id
			 WHERE rc.peer_id = $1 AND rc.activity_uri = $2`, peerAonB, first).Scan(&logical, &assoc); err != nil || logical != 1 || assoc != 2 {
			t.Fatalf("B's logical comment: %d, associations %d (%v)", logical, assoc, err)
		}
	})

	t.Run("each user reads only their own record", func(t *testing.T) {
		if st, _ := read(t, aliceTok, bobRecord); st != http.StatusNotFound {
			t.Fatalf("alice reads bob's record: %d", st)
		}
		if st, _ := read(t, bobTok, aliceRecord); st != http.StatusNotFound {
			t.Fatalf("bob reads alice's record: %d", st)
		}
		if st, d := read(t, carolTok, carolRecord); st != http.StatusOK || d.Visible || len(d.Comments) != 0 {
			t.Fatalf("carol's view record: %d %+v", st, d)
		}
		for _, id := range []uuid.UUID{aliceRecord, bobRecord} {
			if st, _ := read(t, outsiderTok, id); st != http.StatusNotFound {
				t.Fatalf("an outside user reads %s: %d", id, st)
			}
		}
		var n int
		if err := c.b.pool.QueryRow(ctx, `SELECT count(*) FROM federation_inbox_conversation_receipts r JOIN federation_inbox i ON i.id = r.inbox_id
			 WHERE i.activity_uri = $1 AND r.grant_activity_uri IN ($2, $3, $4)`, first, carolGrant, daveGrant, erinGrant).Scan(&n); err != nil || n != 0 {
			t.Fatalf("B received the comment under carol's, dave's or erin's grant: %d (%v)", n, err)
		}
	})

	t.Run("bob's reply waits for bob's own delivery of its parent", func(t *testing.T) {
		parentID, parent := commentOnA(t, c, post, nil, "A parent bob gets late.")
		front.hold(parent, bobURI)
		rowReaches(t, parent, aliceURI, "sent")
		eventually(t, "B refuses bob's delivery of the parent for now", func() bool {
			front.mu.Lock()
			defer front.mu.Unlock()
			return front.held > 0
		})
		if st, _, _, _ := rowOnA(parent, bobURI); st != "queued" {
			t.Fatalf("bob's parent row: %s", st)
		}
		_, reply := commentOnA(t, c, post, &parentID, "A reply under each grant.")
		rowReaches(t, reply, aliceURI, "sent")
		reads(t, "alice reads the parent and the reply", aliceTok, aliceRecord, first, parent, reply)
		eventually(t, "A holds bob's reply back for bob's parent", func() bool {
			st, lastErr, _, ok := rowOnA(reply, bobURI)
			return ok && st == "queued" && strings.Contains(lastErr, "the reply's parent under this named grant is not yet delivered")
		})
		if acct, _ := receiptsOnB(t, reply); len(acct) != 1 || acct[aliceGrant] != alice {
			t.Fatalf("B's receipts of the reply while bob's parent is held: %v", acct)
		}
		front.release()
		bringForward(parent)
		rowReaches(t, parent, bobURI, "sent")
		bringForward(reply)
		rowReaches(t, reply, bobURI, "sent")
		reads(t, "bob reads the parent and the reply", bobTok, bobRecord, first, parent, reply)
		_, d := read(t, bobTok, bobRecord)
		if d.Comments[2].InReplyTo == nil || *d.Comments[2].InReplyTo != parent {
			t.Fatalf("bob's reply's parent: %v", d.Comments[2].InReplyTo)
		}
		for _, a := range []string{parent, reply} {
			if st, _, _, _ := rowOnA(a, daveURI); st == "sent" {
				t.Fatalf("A sent %s to dave", a)
			}
		}
	})

	t.Run("bob's late delivery applies after alice's account is removed", func(t *testing.T) {
		_, late := commentOnA(t, c, post, nil, "Bob's copy arrives after alice leaves.")
		front.hold(late, bobURI)
		rowReaches(t, late, aliceURI, "sent")
		eventually(t, "alice reads it", func() bool {
			st, d := read(t, aliceTok, aliceRecord)
			return st == http.StatusOK && len(d.Comments) == 4
		})
		if _, err := c.b.pool.Exec(ctx, `DELETE FROM "user" WHERE ref = $1`, alice); err != nil {
			t.Fatal(err)
		}
		front.release()
		bringForward(late)
		rowReaches(t, late, bobURI, "sent")
		eventually(t, "bob reads the late comment", func() bool {
			st, d := read(t, bobTok, bobRecord)
			return st == http.StatusOK && len(d.Comments) == 4 && d.Comments[3].ActivityURI == late
		})
		acct, _ := receiptsOnB(t, late)
		if len(acct) != 1 || acct[bobGrant] != bob {
			t.Fatalf("B's receipts of the late comment: %v", acct)
		}
		var identity int
		if err := c.b.pool.QueryRow(ctx, `SELECT count(*) FROM federation_inbox_conversation_identities d JOIN federation_inbox i ON i.id = d.inbox_id
			 WHERE i.activity_uri = $1 AND d.first_grant_activity_uri = $2`, late, aliceGrant).Scan(&identity); err != nil || identity != 1 {
			t.Fatalf("the late comment's identity: %d (%v)", identity, err)
		}
	})
}
