// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// #1608, the next slice of the proposed profile conversation-1 (spec v1
// §16.8, ADR 0108): the edit and the retraction of a comment, on two
// production servers.
//
// TestTwoStack_ConversationCommentLifecycle: A's author comments on a
// public, published post A shared with B peer-wide at comment scope; the
// comments reach B under that grant. Through A's real PATCH and DELETE
// /comments/{id}:
//
//   - an edit reaches B as an Update naming the comment's exact Create,
//     under the exact aa:Share it was delivered under, and B's read API
//     shows the new text;
//   - an older edit that B receives after a newer one, and a repeated
//     edit, change nothing;
//   - a retraction whose aa:audience is not the grant the comment was
//     delivered under is refused at B's inbox (audience_refused) and
//     changes nothing;
//   - a retraction removes the comment from B's read API, finally;
//   - an edit still queued on A when its author deletes the comment sends
//     no new text when it is retried; the retraction reaches B;
//   - after the share is revoked, an edit sends B nothing, and the exact
//     retraction of a comment B accepted under the revoked grant still
//     removes it.
//
// Test-only, labelled where installed: TEST-ONLY ADVERTISEMENT of
// conversation-1, before the real handshake. Production does not
// advertise it. The v1 comment edit and delete paths keep their own gates
// (TestTwoStack_UpdateComment, TestTwoStack_DeleteComment).
package twostack_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/peer"
)

// matchFront answers 503 to a delivery whose envelope match selects, so
// the sender keeps it queued; every other request is forwarded with its
// exact bytes.
type matchFront struct {
	mu    sync.Mutex
	match func(map[string]json.RawMessage) bool
	held  int
}

func (f *matchFront) serve(w http.ResponseWriter, r *http.Request, h http.Handler) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, "unreadable", http.StatusBadRequest)
		return
	}
	var env map[string]json.RawMessage
	if json.Unmarshal(body, &env) == nil && r.URL.Path == "/federation/inbox" && f.match(env) {
		f.mu.Lock()
		f.held++
		f.mu.Unlock()
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	forward(w, r, h, body)
}

func jsonField(env map[string]json.RawMessage, k string) string {
	var s string
	_ = json.Unmarshal(env[k], &s)
	return s
}

// followUpOnA is the newest local activity of type typ about comment on A.
func followUpOnA(t *testing.T, c *cluster, typ string, comment uuid.UUID) string {
	t.Helper()
	var uri string
	if err := c.a.pool.QueryRow(context.Background(), `SELECT activity_uri FROM activities
		 WHERE source = 'local' AND activity_type = $1 AND object_kind = 'comment' AND object_local_id = $2
		 ORDER BY published_at DESC, id DESC LIMIT 1`, typ, comment.String()).Scan(&uri); err != nil {
		t.Fatalf("A's %s of comment %s: %v", typ, comment, err)
	}
	return uri
}

// receivedOnB is B's stored row of the comment a Create delivered.
func receivedOnB(t *testing.T, c *cluster, create string) (content string, deleted bool, revision string) {
	t.Helper()
	var rev *string
	if err := c.b.pool.QueryRow(context.Background(), `SELECT content, deleted_at IS NOT NULL, revision_activity_uri
		 FROM federation_received_post_comments WHERE activity_uri = $1`, create).Scan(&content, &deleted, &rev); err != nil {
		t.Fatalf("B's received comment %s: %v", create, err)
	}
	if rev != nil {
		revision = *rev
	}
	return content, deleted, revision
}

// inboxEnvelopeOnB is what B stored for activity: its type, object and
// aa:audience.
func inboxEnvelopeOnB(t *testing.T, c *cluster, activity string) (typ, object, audience, status string) {
	t.Helper()
	if err := c.b.pool.QueryRow(context.Background(), `SELECT activity_type, COALESCE(envelope_json->>'object', ''),
		       COALESCE(envelope_json->>'aa:audience', ''), status FROM federation_inbox WHERE activity_uri = $1`, activity).
		Scan(&typ, &object, &audience, &status); err != nil {
		t.Fatalf("B's inbox row of %s: %v", activity, err)
	}
	return typ, object, audience, status
}

func editOnA(t *testing.T, c *cluster, comment uuid.UUID, body string) string {
	t.Helper()
	if st := c.api(c.a, http.MethodPatch, "/comments/"+comment.String(), map[string]string{"body": body}, nil); st != http.StatusOK {
		t.Fatalf("PATCH /comments/%s on A: %d", comment, st)
	}
	return followUpOnA(t, c, "Update", comment)
}

func deleteOnA(t *testing.T, c *cluster, comment uuid.UUID) string {
	t.Helper()
	if st := c.api(c.a, http.MethodDelete, "/comments/"+comment.String(), nil, nil); st != http.StatusNoContent {
		t.Fatalf("DELETE /comments/%s on A: %d", comment, st)
	}
	return followUpOnA(t, c, "Delete", comment)
}

func commentOnB(t *testing.T, c *cluster, received uuid.UUID, create string) (string, bool) {
	t.Helper()
	_, d := detailOnB(t, c, received)
	for _, cm := range d.Comments {
		if cm.ActivityURI == create {
			return cm.Content, true
		}
	}
	return "", false
}

func TestTwoStack_ConversationCommentLifecycle(t *testing.T) {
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
	peerBonA, peerAonB := c.peerID(c.a, c.b), c.peerID(c.b, c.a)
	front := &parentFront{held: map[string]heldDelivery{}}
	c.b.setInboxFront(front.serve)
	t.Cleanup(func() { c.b.setInboxFront(nil) })
	c.runWorkers(c.a)
	c.runWorkers(c.b)

	post := publicPostOnA(t, c)
	shareID := shareOnA(t, c, post, peerBonA, "comment")
	var shareActivity string
	if err := c.a.pool.QueryRow(ctx, `SELECT a.activity_uri FROM federation_shares s JOIN activities a ON a.id = s.granted_activity_id
		 WHERE s.id = $1`, shareID).Scan(&shareActivity); err != nil {
		t.Fatal(err)
	}
	outboxOnA(t, c, shareActivity, "sent")
	eventually(t, "B applies the grant and its snapshot", func() bool { return len(listOnB(t, c)) == 1 })
	received := listOnB(t, c)[0].ID

	c1, create1 := commentOnA(t, c, post, nil, "First comment.")
	c2, create2 := commentOnA(t, c, post, nil, "Second comment.")
	c3, create3 := commentOnA(t, c, post, nil, "Third comment.")
	c4, create4 := commentOnA(t, c, post, nil, "Fourth comment.")
	for _, cr := range []string{create1, create2, create3, create4} {
		outboxOnA(t, c, cr, "sent")
	}
	eventually(t, "B shows the four comments", func() bool {
		_, d := detailOnB(t, c, received)
		return len(d.Comments) == 4
	})

	t.Run("an edit reaches B under the exact grant and is shown", func(t *testing.T) {
		update := editOnA(t, c, c1, "First comment, edited.")
		outboxOnA(t, c, update, "sent")
		eventually(t, "B shows the edit", func() bool {
			content, ok := commentOnB(t, c, received, create1)
			return ok && content == "First comment, edited."
		})
		typ, object, audience, status := inboxEnvelopeOnB(t, c, update)
		if typ != "Update" || object != create1 || audience != shareActivity || status != "processed" {
			t.Fatalf("B's Update: %s object %s audience %s status %s; want an Update of %s under %s, processed",
				typ, object, audience, status, create1, shareActivity)
		}
		if _, _, rev := receivedOnB(t, c, create1); rev != update {
			t.Fatalf("B shows revision %s, want %s", rev, update)
		}
	})

	t.Run("an older edit arriving late and a repeated edit change nothing", func(t *testing.T) {
		// The older edit is answered and held by B's front, so A records
		// it sent and the newer one reaches B first.
		older := "Held edit " + uuid.NewString()
		front.hold(older)
		olderUpdate := editOnA(t, c, c1, older)
		outboxOnA(t, c, olderUpdate, "sent")
		newer := editOnA(t, c, c1, "First comment, final text.")
		outboxOnA(t, c, newer, "sent")
		eventually(t, "B shows the newer edit", func() bool {
			content, _ := commentOnB(t, c, received, create1)
			return content == "First comment, final text."
		})
		if code := front.release(t, c.b, older); code != http.StatusAccepted {
			t.Fatalf("the older edit's late delivery: %d", code)
		}
		eventually(t, "B processes the late older edit", func() bool {
			_, _, _, st := inboxEnvelopeOnB(t, c, olderUpdate)
			return st == "processed"
		})
		if content, _ := commentOnB(t, c, received, create1); content != "First comment, final text." {
			t.Fatalf("the late older edit replaced the newer text: %q", content)
		}
		if _, _, rev := receivedOnB(t, c, create1); rev != newer {
			t.Fatalf("B shows revision %s, want the newer %s", rev, newer)
		}
		// A repeat of the newer edit: answered as a replay, nothing changes.
		rows := c.countRows(c.b, `SELECT count(*) FROM federation_inbox WHERE peer_id = $1`, peerAonB)
		if _, err := c.a.pool.Exec(ctx, `UPDATE federation_outbox o SET status = 'queued', next_attempt_at = NOW(), attempts = 0
			 FROM activities a WHERE a.id = o.activity_id AND a.activity_uri = $1`, newer); err != nil {
			t.Fatal(err)
		}
		kickOutboxA(c)
		outboxOnA(t, c, newer, "sent")
		if n := c.countRows(c.b, `SELECT count(*) FROM federation_inbox WHERE peer_id = $1`, peerAonB); n != rows {
			t.Fatalf("a repeated edit added inbox rows: %d -> %d", rows, n)
		}
		if content, _ := commentOnB(t, c, received, create1); content != "First comment, final text." {
			t.Fatalf("a repeated edit changed the text: %q", content)
		}
	})

	t.Run("a retraction under another aa:audience is refused at receipt", func(t *testing.T) {
		// B's front keeps the Delete queued on A while its recorded route
		// is pointed at another aa:Share id of A's origin (TEST-ONLY
		// tamper of A's route row), then A's real worker sends it.
		hold := &matchFront{match: func(env map[string]json.RawMessage) bool {
			return jsonField(env, "type") == "Delete" && jsonField(env, "object") == create3
		}}
		c.b.setInboxFront(hold.serve)
		del := deleteOnA(t, c, c3)
		eventually(t, "B's front holds the Delete", func() bool {
			hold.mu.Lock()
			defer hold.mu.Unlock()
			return hold.held > 0
		})
		bogus := c.a.url + "/activities/" + uuid.NewString()
		if _, err := c.a.pool.Exec(ctx, `UPDATE federation_conversation_deliveries d SET audience_activity_uri = $2
			 FROM activities a WHERE a.id = d.activity_id AND a.activity_uri = $1`, del, bogus); err != nil {
			t.Fatal(err)
		}
		c.b.setInboxFront(front.serve)
		if _, err := c.a.pool.Exec(ctx, `UPDATE federation_outbox o SET next_attempt_at = NOW()
			 FROM activities a WHERE a.id = o.activity_id AND a.activity_uri = $1 AND o.status = 'queued'`, del); err != nil {
			t.Fatal(err)
		}
		kickOutboxA(c)
		lastErr := outboxOnA(t, c, del, "failed")
		if !strings.Contains(lastErr, "422") {
			t.Fatalf("the retraction under another aa:audience was not refused with 422: %q", lastErr)
		}
		if n := c.countRows(c.b, `SELECT count(*) FROM federation_inbox WHERE activity_uri = $1`, del); n != 0 {
			t.Fatal("B stored a retraction under another aa:audience")
		}
		if content, ok := commentOnB(t, c, received, create3); !ok || content != "Third comment." {
			t.Fatalf("a refused retraction changed the comment: %q shown=%v", content, ok)
		}
	})

	t.Run("a retraction removes the comment, finally", func(t *testing.T) {
		del := deleteOnA(t, c, c1)
		outboxOnA(t, c, del, "sent")
		eventually(t, "B no longer shows the comment", func() bool {
			_, ok := commentOnB(t, c, received, create1)
			return !ok
		})
		typ, object, audience, status := inboxEnvelopeOnB(t, c, del)
		if typ != "Delete" || object != create1 || audience != shareActivity || status != "processed" {
			t.Fatalf("B's Delete: %s object %s audience %s status %s", typ, object, audience, status)
		}
		if content, deleted, _ := receivedOnB(t, c, create1); !deleted || content != "" {
			t.Fatalf("B's comment after the retraction: %q deleted=%v", content, deleted)
		}
		if n := c.countRows(c.b, `SELECT count(*) FROM comments`); n != 0 {
			t.Fatalf("B wrote %d local comments", n)
		}
	})

	t.Run("an edit queued when its comment is deleted sends no new text", func(t *testing.T) {
		// B's front answers 503 to the edit, so it stays queued on A.
		marker := "Queued edit " + uuid.NewString()
		hold := &matchFront{match: func(env map[string]json.RawMessage) bool {
			return jsonField(env, "type") == "Update" && strings.Contains(jsonField(env, "content"), marker)
		}}
		c.b.setInboxFront(hold.serve)
		update := editOnA(t, c, c4, marker)
		eventually(t, "B's front holds the edit", func() bool {
			hold.mu.Lock()
			defer hold.mu.Unlock()
			return hold.held > 0
		})
		c.b.setInboxFront(front.serve)
		// The author deletes the comment; its retraction reaches B.
		del := deleteOnA(t, c, c4)
		outboxOnA(t, c, del, "sent")
		eventually(t, "B applies the retraction", func() bool {
			_, deleted, _ := receivedOnB(t, c, create4)
			return deleted
		})
		// The queued edit is retried now: the send-time binding finds no
		// live comment and refuses it.
		if _, err := c.a.pool.Exec(ctx, `UPDATE federation_outbox o SET next_attempt_at = NOW()
			 FROM activities a WHERE a.id = o.activity_id AND a.activity_uri = $1 AND o.status = 'queued'`, update); err != nil {
			t.Fatal(err)
		}
		kickOutboxA(c)
		lastErr := outboxOnA(t, c, update, "failed")
		if !strings.Contains(lastErr, "no longer a live comment") {
			t.Fatalf("the queued edit failed for another reason: %q", lastErr)
		}
		if n := c.countRows(c.b, `SELECT count(*) FROM federation_inbox WHERE activity_uri = $1`, update); n != 0 {
			t.Fatal("B received the queued edit of a deleted comment")
		}
		if content, deleted, rev := receivedOnB(t, c, create4); !deleted || content != "" || rev != "" {
			t.Fatalf("B's comment after the retraction: %q deleted=%v revision=%q", content, deleted, rev)
		}
	})

	t.Run("after a revoke an edit sends nothing and the exact retraction still applies", func(t *testing.T) {
		if st := c.api(c.a, http.MethodDelete, "/admin/federation/shares/"+shareID.String(), nil, nil); st != http.StatusNoContent {
			t.Fatalf("revoke: %d", st)
		}
		eventually(t, "B ends the grant", func() bool {
			return c.countRows(c.b, `SELECT count(*) FROM federation_inbound_grants WHERE peer_id = $1 AND grant_activity_uri = $2 AND state <> 'live'`,
				peerAonB, shareActivity) == 1
		})
		update := editOnA(t, c, c2, "Edited after the revoke.")
		eventually(t, "A's dispatcher settles the edit", func() bool {
			return c.countRows(c.a, `SELECT count(*) FROM activities a JOIN federation_dispatch_work w ON w.activity_id = a.id
				 WHERE a.activity_uri = $1`, update) == 0
		})
		if n := c.countRows(c.a, `SELECT count(*) FROM federation_outbox o JOIN activities a ON a.id = o.activity_id
			 WHERE a.activity_uri = $1`, update); n != 0 {
			t.Fatalf("an edit under a revoked share was queued (%d rows)", n)
		}
		if content, deleted, _ := receivedOnB(t, c, create2); content != "Second comment." || deleted {
			t.Fatalf("new content reached B under a revoked grant: %q deleted=%v", content, deleted)
		}
		del := deleteOnA(t, c, c2)
		outboxOnA(t, c, del, "sent")
		eventually(t, "B applies the exact retraction under the revoked grant", func() bool {
			_, deleted, _ := receivedOnB(t, c, create2)
			return deleted
		})
		if _, _, audience, status := inboxEnvelopeOnB(t, c, del); audience != shareActivity || status != "processed" {
			t.Fatalf("B's retraction under the revoked grant: audience %s status %s", audience, status)
		}
		var waits int
		if err := c.b.pool.QueryRow(ctx, `SELECT count(*) FROM federation_conversation_waits WHERE peer_id = $1`, peerAonB).Scan(&waits); err != nil || waits != 0 {
			t.Fatalf("%d conversation waits left (%v)", waits, err)
		}
	})
	front.mu.Lock()
	defer front.mu.Unlock()
	if len(front.errs) != 0 {
		t.Fatalf("front: %v", front.errs)
	}
}
