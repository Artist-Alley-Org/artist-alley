// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// #1608, spec v1 §16.8 (ADR 0108), a named comment's edit and retraction
// from origin to two named recipients, on two real instances wired as in
// production, with conversation-1 advertised in this test only. A's admin
// shares a public post through A's real share API with users of B: alice
// and bob at comment scope, carol (a third, unrelated subscriber) at view
// scope. The admin's comment, a reply, then the comment's edit and its
// deletion through A's real comment API go, by A's dispatcher and delivery
// worker, as one delivery per named grant the comment's Create was sent
// under, each sealed to its own user under its own grant, after that
// Create's own delivery to that user; B's receipt, dispatcher and claim step
// apply each to its own grant's association, read by each user only
// through their own record. Nothing reaches carol. Bob's edit waits on A
// while bob's delivery of the Create is held, although alice's went. After
// bob's grant ends on A, an edit goes to alice only and the deletion still
// goes to both. With sealing unavailable for B, a named edit is refused on
// A and nothing is sent.

package twostack_test

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/peer"
)

func TestTwoStack_ConversationNamedCommentFollowUp(t *testing.T) {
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
	_, _, outsiderTok := userOnB(t, c, "outsider", true)
	// TEST-ONLY key bootstrap, as the named comment gate's.
	cacheRemoteKey(t, c.b, peerAonB, adminURIOnA, encKey(t, c.a, c.a.admin))
	for ref, uri := range map[int64]string{alice: aliceURI, bob: bobURI, carol: carolURI} {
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
	rowOnA := func(activity, recipient string) (status, lastErr, refused string, encrypted, ok bool) {
		err := c.a.pool.QueryRow(ctx, `SELECT o.status, COALESCE(o.last_error, ''), COALESCE(o.refused_reason, ''), o.was_encrypted
			 FROM federation_outbox o JOIN activities a ON a.id = o.activity_id WHERE a.activity_uri = $1 AND o.target_user_url = $2`,
			activity, recipient).Scan(&status, &lastErr, &refused, &encrypted)
		return status, lastErr, refused, encrypted, err == nil
	}
	rowsOnA := func(activity string) int {
		var n int
		if err := c.a.pool.QueryRow(ctx, `SELECT count(*) FROM federation_outbox o JOIN activities a ON a.id = o.activity_id
			 WHERE a.activity_uri = $1`, activity).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	bringForward := func(activity string) {
		_, _ = c.a.pool.Exec(ctx, `UPDATE federation_outbox o SET next_attempt_at = NOW() FROM activities a
			 WHERE a.id = o.activity_id AND a.activity_uri = $1 AND o.status = 'queued'`, activity)
		kickOutboxA(c)
	}
	rowReaches := func(t *testing.T, activity, recipient, want string) {
		t.Helper()
		eventually(t, "A's row of "+activity+" to "+recipient+" is "+want, func() bool {
			st, lastErr, _, _, ok := rowOnA(activity, recipient)
			if ok && st == "queued" && lastErr != "" {
				bringForward(activity)
			}
			return ok && st == want
		})
	}
	type comment struct {
		ActivityURI string  `json:"activity_uri"`
		Content     string  `json:"content"`
		InReplyTo   *string `json:"in_reply_to"`
	}
	type detail struct {
		Visible  bool      `json:"conversation_visible"`
		Comments []comment `json:"comments"`
	}
	read := func(t *testing.T, token string, id uuid.UUID) (int, detail) {
		t.Helper()
		st, raw, _ := onBAs(t, c, token, http.MethodGet, "/federation/received-posts/"+id.String(), nil)
		var d detail
		_ = json.Unmarshal(raw, &d)
		return st, d
	}
	// reads waits until token's record lists exactly want (activity id and
	// content, in order).
	reads := func(t *testing.T, what, token string, id uuid.UUID, want ...comment) {
		t.Helper()
		eventually(t, what, func() bool {
			st, d := read(t, token, id)
			if st != http.StatusOK || !d.Visible || len(d.Comments) != len(want) {
				return false
			}
			for i, w := range want {
				if d.Comments[i].ActivityURI != w.ActivityURI || d.Comments[i].Content != w.Content {
					return false
				}
			}
			return true
		})
	}
	// receiptsOnB is B's receipts of activity: account by grant.
	receiptsOnB := func(t *testing.T, activity string) map[string]int64 {
		t.Helper()
		rows, err := c.b.pool.Query(ctx, `SELECT r.grant_activity_uri, COALESCE(r.recipient_user_ref, 0)
			 FROM federation_inbox_conversation_receipts r JOIN federation_inbox i ON i.id = r.inbox_id WHERE i.activity_uri = $1`, activity)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		acct := map[string]int64{}
		for rows.Next() {
			var g string
			var ref int64
			if err := rows.Scan(&g, &ref); err != nil {
				t.Fatal(err)
			}
			acct[g] = ref
		}
		return acct
	}
	// sealedOnB wants B's stored delivery of activity, and its claim, sealed
	// as received, with nothing of the content or the audience in clear.
	sealedOnB := func(t *testing.T, activity string) {
		t.Helper()
		rows, err := c.b.pool.Query(ctx, `SELECT i.envelope_json FROM federation_inbox i WHERE i.activity_uri = $1
			 UNION ALL SELECT cl.envelope_json FROM federation_inbox_conversation_claims cl JOIN federation_inbox i ON i.id = cl.inbox_id
			 WHERE i.activity_uri = $1`, activity)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		n := 0
		for rows.Next() {
			var env map[string]json.RawMessage
			if err := rows.Scan(&env); err != nil {
				t.Fatal(err)
			}
			n++
			if _, ok := env["encryption"]; !ok {
				t.Fatalf("B stored a delivery of %s in clear", activity)
			}
			for _, k := range []string{federation.MemberContent, federation.MemberAudience, federation.MemberObjectType} {
				if _, ok := env[k]; ok {
					t.Fatalf("B's stored delivery of %s carries %s in clear", activity, k)
				}
			}
		}
		if n != 2 {
			t.Fatalf("B stored %d deliveries of %s; want alice's row and bob's claim", n, activity)
		}
	}

	_, aliceGrant := share(t, aliceURI, "comment")
	bobShare, bobGrant := share(t, bobURI, "comment")
	_, carolGrant := share(t, carolURI, "view")
	aliceRecord, bobRecord, carolRecord := record(t, aliceGrant), record(t, bobGrant), record(t, carolGrant)

	var firstID uuid.UUID
	var first, reply string
	t.Run("each named grant gets its own sealed edit, read by its own user", func(t *testing.T) {
		firstID, first = commentOnA(t, c, post, nil, "Before the edit.")
		_, reply = commentOnA(t, c, post, &firstID, "A reply that stays.")
		for _, a := range []string{first, reply} {
			rowReaches(t, a, aliceURI, "sent")
			rowReaches(t, a, bobURI, "sent")
		}
		edit := editOnA(t, c, firstID, "After the edit.")
		// A's resolver queues all of an activity's rows in one transaction.
		rowReaches(t, edit, aliceURI, "sent")
		if n := rowsOnA(edit); n != 2 {
			t.Fatalf("A's rows of the edit: %d; want alice's and bob's", n)
		}
		rowReaches(t, edit, bobURI, "sent")
		for _, u := range []string{aliceURI, bobURI} {
			if _, _, _, enc, _ := rowOnA(edit, u); !enc {
				t.Fatalf("A's edit row to %s was not sealed", u)
			}
		}
		if _, _, _, _, ok := rowOnA(edit, carolURI); ok {
			t.Fatal("A queued the edit to carol")
		}
		want := []comment{{ActivityURI: first, Content: "After the edit."}, {ActivityURI: reply, Content: "A reply that stays."}}
		reads(t, "alice reads the edit and the reply", aliceTok, aliceRecord, want...)
		reads(t, "bob reads the edit and the reply", bobTok, bobRecord, want...)
		if _, d := read(t, bobTok, bobRecord); d.Comments[1].InReplyTo == nil || *d.Comments[1].InReplyTo != first {
			t.Fatalf("bob's reply's parent after the edit: %v", d.Comments[1].InReplyTo)
		}
		if acct := receiptsOnB(t, edit); len(acct) != 2 || acct[aliceGrant] != alice || acct[bobGrant] != bob {
			t.Fatalf("B's receipts of the edit: %v", acct)
		}
		sealedOnB(t, edit)
		var kind string
		if err := c.b.pool.QueryRow(ctx, `SELECT d.kind FROM federation_inbox_conversation_identities d JOIN federation_inbox i ON i.id = d.inbox_id
			 WHERE i.activity_uri = $1`, edit).Scan(&kind); err != nil || kind != "comment_edit" {
			t.Fatalf("B's identity of the edit: %q (%v)", kind, err)
		}
	})

	t.Run("unrelated and outside users see nothing", func(t *testing.T) {
		if st, d := read(t, carolTok, carolRecord); st != http.StatusOK || d.Visible || len(d.Comments) != 0 {
			t.Fatalf("carol's view record: %d %+v", st, d)
		}
		for _, id := range []uuid.UUID{aliceRecord, bobRecord} {
			if st, _ := read(t, outsiderTok, id); st != http.StatusNotFound {
				t.Fatalf("an outside user reads %s: %d", id, st)
			}
		}
		if st, _ := read(t, aliceTok, bobRecord); st != http.StatusNotFound {
			t.Fatalf("alice reads bob's record: %d", st)
		}
		var n int
		if err := c.b.pool.QueryRow(ctx, `SELECT count(*) FROM federation_inbox_conversation_receipts WHERE grant_activity_uri = $1`,
			carolGrant).Scan(&n); err != nil || n != 0 {
			t.Fatalf("B received under carol's grant: %d (%v)", n, err)
		}
	})

	var heldID uuid.UUID
	var held string
	t.Run("bob's edit waits for bob's own delivery of the Create", func(t *testing.T) {
		heldID, held = commentOnA(t, c, post, nil, "Bob gets this late.")
		front.hold(held, bobURI)
		rowReaches(t, held, aliceURI, "sent")
		eventually(t, "B refuses bob's delivery of the Create for now", func() bool {
			front.mu.Lock()
			defer front.mu.Unlock()
			return front.held > 0
		})
		edit := editOnA(t, c, heldID, "Edited while bob waits.")
		rowReaches(t, edit, aliceURI, "sent")
		eventually(t, "A holds bob's edit back for bob's Create", func() bool {
			st, lastErr, _, _, ok := rowOnA(edit, bobURI)
			return ok && st == "queued" && strings.Contains(lastErr, "the comment's Create under this named grant is not yet delivered")
		})
		if acct := receiptsOnB(t, edit); len(acct) != 1 || acct[aliceGrant] != alice {
			t.Fatalf("B's receipts of the edit while bob's Create is held: %v", acct)
		}
		front.release()
		bringForward(held)
		rowReaches(t, held, bobURI, "sent")
		bringForward(edit)
		rowReaches(t, edit, bobURI, "sent")
		reads(t, "bob reads the edited late comment", bobTok, bobRecord,
			comment{ActivityURI: first, Content: "After the edit."}, comment{ActivityURI: reply, Content: "A reply that stays."},
			comment{ActivityURI: held, Content: "Edited while bob waits."})
	})

	t.Run("with sealing unavailable for B, a named edit is refused and nothing is sent", func(t *testing.T) {
		if _, err := c.a.pool.Exec(ctx, `UPDATE federation_peers SET capabilities = capabilities - $2 WHERE id = $1`,
			peerBonA, string(peer.CapE2EEncrypted)); err != nil {
			t.Fatal(err)
		}
		edit := editOnA(t, c, firstID, "Never in clear.")
		for _, u := range []string{aliceURI, bobURI} {
			rowReaches(t, edit, u, "refused")
			if _, _, refused, enc, _ := rowOnA(edit, u); refused != "encryption_required_but_unavailable" || enc {
				t.Fatalf("A's refused edit row to %s: %q encrypted %v", u, refused, enc)
			}
		}
		var n int
		if err := c.b.pool.QueryRow(ctx, `SELECT count(*) FROM federation_inbox WHERE activity_uri = $1`, edit).Scan(&n); err != nil || n != 0 {
			t.Fatalf("B received the refused edit: %d (%v)", n, err)
		}
		if _, err := c.a.pool.Exec(ctx, `UPDATE federation_peers SET capabilities = capabilities || to_jsonb($2::text) WHERE id = $1`,
			peerBonA, string(peer.CapE2EEncrypted)); err != nil {
			t.Fatal(err)
		}
		reads(t, "alice's record keeps the last edit", aliceTok, aliceRecord,
			comment{ActivityURI: first, Content: "After the edit."}, comment{ActivityURI: reply, Content: "A reply that stays."},
			comment{ActivityURI: held, Content: "Edited while bob waits."})
	})

	t.Run("after bob's grant ends, an edit goes to alice only and the deletion to both", func(t *testing.T) {
		if _, err := c.a.pool.Exec(ctx, `UPDATE federation_shares SET expires_at = now() - interval '1 second' WHERE id = $1`, bobShare); err != nil {
			t.Fatal(err)
		}
		edit := editOnA(t, c, heldID, "Alice only.")
		rowReaches(t, edit, aliceURI, "sent")
		if n := rowsOnA(edit); n != 1 {
			t.Fatalf("A's rows of the edit after bob's grant ended: %d; want alice's", n)
		}
		del := deleteOnA(t, c, heldID)
		rowReaches(t, del, aliceURI, "sent")
		if n := rowsOnA(del); n != 2 {
			t.Fatalf("A's rows of the deletion: %d; want alice's and bob's", n)
		}
		var bobRoute uuid.UUID
		if err := c.a.pool.QueryRow(ctx, `SELECT o.conversation_share_id FROM federation_outbox o JOIN activities a ON a.id = o.activity_id
			 WHERE a.activity_uri = $1 AND o.target_user_url = $2`, del, bobURI).Scan(&bobRoute); err != nil || bobRoute != bobShare {
			t.Fatalf("the deletion to bob is under %v, want bob's grant %v (%v)", bobRoute, bobShare, err)
		}
		rowReaches(t, del, aliceURI, "sent")
		rowReaches(t, del, bobURI, "sent")
		for _, u := range []string{aliceURI, bobURI} {
			if _, _, _, enc, _ := rowOnA(del, u); !enc {
				t.Fatalf("A's deletion row to %s was not sealed", u)
			}
		}
		reads(t, "alice reads the remaining comments", aliceTok, aliceRecord,
			comment{ActivityURI: first, Content: "After the edit."}, comment{ActivityURI: reply, Content: "A reply that stays."})
		var bobStatus, bobReason string
		var bobAssocDeleted bool
		eventually(t, "B settles bob's deletion", func() bool {
			err := c.b.pool.QueryRow(ctx, `SELECT COALESCE(cl.status, i.status), COALESCE(cl.reject_reason, i.reject_reason, '')
				  FROM federation_inbox i
				  LEFT JOIN federation_inbox_conversation_claims cl ON cl.inbox_id = i.id AND cl.grant_activity_uri = $2
				 WHERE i.activity_uri = $1`, del, bobGrant).Scan(&bobStatus, &bobReason)
			return err == nil && bobStatus != "pending"
		})
		if err := c.b.pool.QueryRow(ctx, `SELECT COALESCE(bool_and(a.deleted_at IS NOT NULL), true) FROM federation_received_comment_associations a
			 JOIN federation_received_post_comments rc ON rc.id = a.comment_id
			 WHERE rc.activity_uri = $1 AND a.grant_activity_uri = $2`, held, bobGrant).Scan(&bobAssocDeleted); err != nil {
			t.Fatal(err)
		}
		t.Logf("B's outcome of bob's deletion after bob's grant ended on A: %s %s; bob's association removed: %v", bobStatus, bobReason, bobAssocDeleted)
		if !bobAssocDeleted {
			t.Fatal("bob's association of the deleted comment remains")
		}
		if st, d := read(t, bobTok, bobRecord); st == http.StatusOK {
			for _, cm := range d.Comments {
				if cm.ActivityURI == held {
					t.Fatalf("bob still reads the deleted comment: %+v", d.Comments)
				}
			}
		}
	})
}

// #1608 C3, the mixed route on two real instances: A's admin shares a public
// post with B peer-wide at comment scope and with alice (a user of B) by a
// named grant at comment scope. The admin's comment reaches B first in clear
// under the peer-wide grant (alice's sealed delivery of it is held at B's
// front), then sealed to alice as her grant's claim. Its edit and its
// deletion through A's real comment API then reach both: alice reads the
// edit and then no comment through her own record, and a viewer of the
// peer-wide record reads the same through that record, each through its own
// grant's receipts (alice's naming her account).
func TestTwoStack_ConversationNamedCommentMixedRoute(t *testing.T) {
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
	_, _, viewerTok := userOnB(t, c, "viewer", true)
	// TEST-ONLY key bootstrap, as the named comment gate's.
	cacheRemoteKey(t, c.b, peerAonB, c.a.url+"/users/"+adminName, encKey(t, c.a, c.a.admin))
	cacheRemoteKey(t, c.a, peerBonA, aliceURI, encKey(t, c.b, alice))
	front := &namedHoldFront{}
	c.b.setInboxFront(front.serve)
	c.runWorkers(c.a)
	c.runWorkers(c.b)

	post := publicPostOnA(t, c)
	share := func(target any) string {
		t.Helper()
		var out struct {
			ID uuid.UUID `json:"id"`
		}
		if st := c.api(c.a, http.MethodPost, "/admin/federation/shares",
			map[string]any{"object_kind": "post", "object_id": post, "peer_id": peerBonA, "scope": "comment", "target_user_url": target}, &out); st != http.StatusCreated {
			t.Fatalf("share: %d", st)
		}
		var activity string
		if err := c.a.pool.QueryRow(ctx, `SELECT a.activity_uri FROM federation_shares s JOIN activities a ON a.id = s.granted_activity_id
			 WHERE s.id = $1`, out.ID).Scan(&activity); err != nil {
			t.Fatal(err)
		}
		outboxOnA(t, c, activity, "sent")
		return activity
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
	rowOnA := func(activity, recipient string) (status, lastErr string, encrypted, ok bool) {
		err := c.a.pool.QueryRow(ctx, `SELECT o.status, COALESCE(o.last_error, ''), o.was_encrypted FROM federation_outbox o
			 JOIN activities a ON a.id = o.activity_id WHERE a.activity_uri = $1 AND o.target_user_url IS NOT DISTINCT FROM NULLIF($2, '')`,
			activity, recipient).Scan(&status, &lastErr, &encrypted)
		return status, lastErr, encrypted, err == nil
	}
	bringForward := func(activity string) {
		_, _ = c.a.pool.Exec(ctx, `UPDATE federation_outbox o SET next_attempt_at = NOW() FROM activities a
			 WHERE a.id = o.activity_id AND a.activity_uri = $1 AND o.status = 'queued'`, activity)
		kickOutboxA(c)
	}
	rowReaches := func(activity, recipient, want string) {
		t.Helper()
		eventually(t, "A's row of "+activity+" to "+recipient+" is "+want, func() bool {
			st, lastErr, _, ok := rowOnA(activity, recipient)
			if ok && st == "queued" && lastErr != "" {
				bringForward(activity)
			}
			return ok && st == want
		})
	}
	reads := func(what, token string, id uuid.UUID, want ...string) {
		t.Helper()
		eventually(t, what, func() bool {
			st, raw, _ := onBAs(t, c, token, http.MethodGet, "/federation/received-posts/"+id.String(), nil)
			var d struct {
				Comments []struct {
					Content string `json:"content"`
				} `json:"comments"`
			}
			if st != http.StatusOK || json.Unmarshal(raw, &d) != nil || len(d.Comments) != len(want) {
				return false
			}
			for i, w := range want {
				if d.Comments[i].Content != w {
					return false
				}
			}
			return true
		})
	}
	receiptsOnB := func(activity string) map[string]int64 {
		t.Helper()
		rows, err := c.b.pool.Query(ctx, `SELECT r.grant_activity_uri, COALESCE(r.recipient_user_ref, 0)
			 FROM federation_inbox_conversation_receipts r JOIN federation_inbox i ON i.id = r.inbox_id WHERE i.activity_uri = $1`, activity)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		out := map[string]int64{}
		for rows.Next() {
			var g string
			var ref int64
			if err := rows.Scan(&g, &ref); err != nil {
				t.Fatal(err)
			}
			out[g] = ref
		}
		return out
	}

	wideGrant := share(nil)
	aliceGrant := share(aliceURI)
	wideRecord, aliceRecord := record(wideGrant), record(aliceGrant)

	commentID, create := commentOnA(t, c, post, nil, "Said in clear first.")
	front.hold(create, aliceURI)
	rowReaches(create, "", "sent")
	reads("the viewer reads the comment through the peer-wide record", viewerTok, wideRecord, "Said in clear first.")
	eventually(t, "B refuses alice's sealed delivery of the comment for now", func() bool {
		front.mu.Lock()
		defer front.mu.Unlock()
		return front.held > 0
	})
	front.release()
	bringForward(create)
	rowReaches(create, aliceURI, "sent")
	reads("alice reads the comment through her record", aliceTok, aliceRecord, "Said in clear first.")
	if r := receiptsOnB(create); len(r) != 2 || r[wideGrant] != 0 || r[aliceGrant] != alice {
		t.Fatalf("B's receipts of the comment: %v", r)
	}
	var identities int
	if err := c.b.pool.QueryRow(ctx, `SELECT count(*) FROM federation_inbox_conversation_identities d JOIN federation_inbox i ON i.id = d.inbox_id
		 WHERE i.activity_uri = $1`, create).Scan(&identities); err != nil || identities != 0 {
		t.Fatalf("the comment received in clear first has %d sealed identities (%v)", identities, err)
	}

	edit := editOnA(t, c, commentID, "Edited in the mixed route.")
	rowReaches(edit, "", "sent")
	rowReaches(edit, aliceURI, "sent")
	if _, _, enc, _ := rowOnA(edit, aliceURI); !enc {
		t.Fatal("A's edit row to alice was not sealed")
	}
	reads("alice reads the edit", aliceTok, aliceRecord, "Edited in the mixed route.")
	reads("the viewer reads the edit", viewerTok, wideRecord, "Edited in the mixed route.")
	if r := receiptsOnB(edit); len(r) != 2 || r[wideGrant] != 0 || r[aliceGrant] != alice {
		t.Fatalf("B's receipts of the edit: %v", r)
	}

	del := deleteOnA(t, c, commentID)
	rowReaches(del, "", "sent")
	rowReaches(del, aliceURI, "sent")
	reads("alice reads no comment after the deletion", aliceTok, aliceRecord)
	reads("the viewer reads no comment after the deletion", viewerTok, wideRecord)
	if r := receiptsOnB(del); len(r) != 2 || r[wideGrant] != 0 || r[aliceGrant] != alice {
		t.Fatalf("B's receipts of the deletion: %v", r)
	}
}
