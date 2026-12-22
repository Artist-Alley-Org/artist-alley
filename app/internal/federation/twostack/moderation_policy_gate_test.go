// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// #73 gate: a per-peer inbound mute and content filters, set through the
// admin API, on two production instances with their production workers.
// It reuses the comment gate's cluster (comment_interop_gate_test.go: its
// TEST-ONLY encryption key bootstrap) and the conversation gate's public
// post helper. Both instances negotiate conversation-1 from the reference
// capability set, so A's share of a public, published post carries its
// snapshot (aa:post) in plaintext.
//
// The policy is `inbound_muted` and `inbound_filters` on PATCH
// /admin/federation/peers/{id}. What the product does, and what this
// asserts:
//   - B filters post snapshots from A. A's single delivery of a snapshot
//     share is refused at B's inbox (403 content_filtered), and two such
//     shares sent together to B's batch endpoint are each rejected
//     content_filtered; A marks every row failed, with the stable reason
//     only. B stores no inbox row and no received post, and audits the
//     refusal. Each real policy change is one
//     federation.peer.inbound_policy_changed audit record on B with the
//     acting admin.
//   - Lifecycle work from the same peer is not covered: a pure grant (a
//     share of an explicit-share post, no snapshot) is applied, and, with
//     B now muting A and filtering everything, A's revoke of it is applied
//     too.
//   - A mutes B. B's comment on A's post is sealed to the post's author,
//     so A's inbox admits it (B's row is sent) and the decision waits for
//     the ordinary authenticated decryption at dispatch: A rejects it
//     peer_muted and writes no comment. After A clears the policy a new
//     comment is applied; the refused one stays refused (nothing replays).
//
// Fixture writes: the explicit-share post row on A (as the other gates
// insert it), the shared keys of the comment gate, and, for the batch, the
// queued rows' next attempt moved to now with the delivery worker woken.

package twostack_test

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
)

type policyPeer struct {
	ID             string   `json:"id"`
	InboundMuted   bool     `json:"inbound_muted"`
	InboundFilters []string `json:"inbound_filters"`
}

// setPolicy sends PATCH /admin/federation/peers/{other} on in with body.
func (g *commentGate) setPolicy(in *instance, other uuid.UUID, body map[string]any) policyPeer {
	g.t.Helper()
	var p policyPeer
	if st := g.api(in, http.MethodPatch, "/admin/federation/peers/"+other.String(), body, &p); st != http.StatusOK {
		g.t.Fatalf("%s: PATCH peer %v: %d", in.name, body, st)
	}
	return p
}

func (g *commentGate) policyEvents(in *instance, peerID uuid.UUID, since time.Time) int {
	return g.countRows(in, `SELECT count(*) FROM audit_events WHERE event_type = 'federation.peer.inbound_policy_changed'
		AND occurred_at >= $1 AND metadata->>'peer_id' = $2 AND actor_user_ref = $3`, since, peerID.String(), in.admin)
}

// shareActivityOnA is the aa:Share activity A recorded for its share of
// postURI with B, once A's dispatcher has created it.
func (g *commentGate) shareActivityOnA(postURI string) string {
	g.t.Helper()
	var act string
	eventually(g.t, "A records the share of "+postURI, func() bool {
		return g.a.pool.QueryRow(context.Background(), `SELECT a.activity_uri FROM federation_outbox o JOIN activities a ON a.id = o.activity_id
			WHERE o.peer_id = $1 AND a.activity_type = 'aa:Share' AND a.object_uri = $2`, g.peerBonA, postURI).Scan(&act) == nil
	})
	return act
}

func TestTwoStack_ModerationInboundPolicy(t *testing.T) {
	g := newCommentGate(t)
	conversationNegotiated(t, g.cluster)
	ctx := context.Background()
	start := time.Now()

	var mu sync.Mutex
	var paths []string
	ctr := &inboxCounter{}
	g.b.setInboxFront(func(w http.ResponseWriter, r *http.Request, next http.Handler) {
		if r.Method == http.MethodPost && !ctr.hold.Load() {
			mu.Lock()
			paths = append(paths, r.URL.Path)
			mu.Unlock()
		}
		ctr.front(w, r, next)
	})
	t.Cleanup(func() { g.b.setInboxFront(nil) })
	notOnB := func(t *testing.T, activity, postURI string) {
		t.Helper()
		if n := g.countRows(g.b, `SELECT count(*) FROM federation_inbox WHERE activity_uri = $1`, activity); n != 0 {
			t.Errorf("B stored %d inbox row(s) for the refused %s", n, activity)
		}
		if n := g.countRows(g.b, `SELECT count(*) FROM federation_received_posts WHERE object_uri = $1`, postURI); n != 0 {
			t.Errorf("B holds %d received post(s) for %s", n, postURI)
		}
	}

	t.Run("B filters post snapshots from A: single and batch refused at receipt", func(t *testing.T) {
		p := g.setPolicy(g.b, g.peerAonB, map[string]any{"inbound_filters": []string{"post_snapshots"}, "notes": "filtered: #73 policy gate"})
		if p.InboundMuted || !slices.Equal(p.InboundFilters, []string{"post_snapshots"}) {
			t.Fatalf("B's peer after the PATCH: %+v", p)
		}
		if n := g.policyEvents(g.b, g.peerAonB, start); n != 1 {
			t.Fatalf("B's policy audit records: %d, want 1", n)
		}
		// A repeat changes nothing and records nothing.
		g.setPolicy(g.b, g.peerAonB, map[string]any{"inbound_filters": []string{"post_snapshots"}})
		if n := g.policyEvents(g.b, g.peerAonB, start); n != 1 {
			t.Fatalf("a repeated PATCH recorded a change: %d records", n)
		}

		// Single entry point.
		post := publicPostOnA(t, g.cluster)
		postURI := g.a.url + "/posts/" + post.String()
		shareOnA(t, g.cluster, post, g.peerBonA, "view")
		act := g.shareActivityOnA(postURI)
		lastErr := outboxOnA(t, g.cluster, act, "failed")
		if !strings.Contains(lastErr, "403") || !strings.HasSuffix(lastErr, " (reason content_filtered)") || strings.Contains(lastErr, "does not accept") {
			t.Fatalf("A's row for the refused snapshot share: %q, want B's 403 with the stable reason only", lastErr)
		}
		notOnB(t, act, postURI)
		if n := g.countRows(g.b, `SELECT count(*) FROM audit_events WHERE event_type = 'federation.activity.rejected' AND occurred_at >= $1
			AND metadata->>'reason' = 'content_filtered'`, start); n < 1 {
			t.Errorf("B wrote no federation.activity.rejected audit with reason content_filtered")
		}

		// Batch entry point: two snapshot shares held by a transient 503,
		// then due in one round.
		ctr.hold.Store(true)
		var acts, uris []string
		for i := 0; i < 2; i++ {
			p := publicPostOnA(t, g.cluster)
			u := g.a.url + "/posts/" + p.String()
			shareOnA(t, g.cluster, p, g.peerBonA, "view")
			acts, uris = append(acts, g.shareActivityOnA(u)), append(uris, u)
		}
		for _, a := range acts {
			eventually(t, "A's row queued after a transient failure", func() bool {
				return g.countRows(g.a, `SELECT count(*) FROM federation_outbox o JOIN activities a ON a.id = o.activity_id
					WHERE a.activity_uri = $1 AND o.status = 'queued' AND o.attempts >= 1`, a) == 1
			})
		}
		mu.Lock()
		paths = nil
		mu.Unlock()
		ctr.hold.Store(false)
		if _, err := g.a.pool.Exec(ctx, `UPDATE federation_outbox o SET next_attempt_at = now() FROM activities a
			WHERE a.id = o.activity_id AND a.activity_uri = ANY($1)`, acts); err != nil {
			t.Fatal(err)
		}
		g.a.wakeOutbox(t)
		for i, a := range acts {
			if lastErr := outboxOnA(t, g.cluster, a, "failed"); lastErr != "receiver rejected: content_filtered" {
				t.Errorf("A's batched row %s: %q, want the batch entry's stable reason", a, lastErr)
			}
			notOnB(t, a, uris[i])
		}
		mu.Lock()
		got := append([]string(nil), paths...)
		mu.Unlock()
		if len(got) != 1 || got[0] != "/federation/inbox/batch" {
			t.Fatalf("POSTs to B for the batch: %v, want one batch", got)
		}
	})

	t.Run("a pure grant and its revoke are applied while B mutes and filters A", func(t *testing.T) {
		post, postURI := g.postOnA() // explicit-share: its share carries no snapshot
		shareID := g.shareOnA(post, "view")
		grant := func(state string) int {
			return g.countRows(g.b, `SELECT count(*) FROM federation_inbound_grants WHERE peer_id = $1 AND object_uri = $2 AND state = $3`,
				g.peerAonB, postURI, state)
		}
		eventually(t, "B applies the pure grant under the post_snapshots filter", func() bool { return grant("live") == 1 })

		since := time.Now()
		all := []string{"post_snapshots", "comments", "reactions", "annotations", "asset_versions", "mature_asset_versions"}
		p := g.setPolicy(g.b, g.peerAonB, map[string]any{"inbound_muted": true, "inbound_filters": all})
		if !p.InboundMuted || !slices.Equal(p.InboundFilters, all) {
			t.Fatalf("B's peer after muting: %+v", p)
		}
		if n := g.policyEvents(g.b, g.peerAonB, since); n != 1 {
			t.Fatalf("B's policy audit records for the mute: %d, want 1", n)
		}
		if st := g.api(g.a, http.MethodDelete, "/admin/federation/shares/"+shareID, nil, nil); st != http.StatusNoContent {
			t.Fatalf("revoke: %d", st)
		}
		eventually(t, "B applies the revoke from a muted, fully filtered peer", func() bool { return grant("live") == 0 && grant("ended") == 1 })
	})

	t.Run("A mutes B: a sealed comment is refused after decryption", func(t *testing.T) {
		since := time.Now()
		p := g.setPolicy(g.a, g.peerBonA, map[string]any{"inbound_muted": true})
		if !p.InboundMuted || len(p.InboundFilters) != 0 {
			t.Fatalf("A's peer after muting: %+v", p)
		}
		post, postURI := g.postOnA()
		g.shareOnA(post, "comment")

		muted := g.comment(post, postURI, "", "Sent while muted.")
		if got := g.onA(muted); got != "rejected/peer_muted" {
			t.Fatalf("B's comment on A while A mutes B: %s, want rejected/peer_muted", got)
		}
		// The row holds the delivery as received: sealed (was_encrypted is
		// only written when a row is applied).
		var sealed bool
		if err := g.a.pool.QueryRow(ctx, `SELECT envelope_json ? 'encryption' FROM federation_inbox WHERE activity_uri = $1`, muted).Scan(&sealed); err != nil || !sealed {
			t.Fatalf("the refused comment was not sealed (%v, %v): the decision did not depend on decryption", sealed, err)
		}
		if st := g.outboxStatus(muted); st != "sent" {
			t.Fatalf("B's row: %q, want sent (A admitted the sealed delivery)", st)
		}
		comments := func(activity string) int {
			return g.countRows(g.a, `SELECT count(*) FROM comments WHERE activity_uri = $1`, activity)
		}
		if n := comments(muted); n != 0 {
			t.Fatalf("A wrote %d comment(s) from a muted peer", n)
		}

		p = g.setPolicy(g.a, g.peerBonA, map[string]any{"inbound_muted": false, "inbound_filters": []string{}})
		if p.InboundMuted || len(p.InboundFilters) != 0 {
			t.Fatalf("A's peer after clearing: %+v", p)
		}
		if n := g.policyEvents(g.a, g.peerBonA, since); n != 2 {
			t.Fatalf("A's policy audit records: %d, want 2 (mute, clear)", n)
		}
		after := g.comment(post, postURI, "", "Sent after the mute was cleared.")
		if got := g.onA(after); got != "processed" || comments(after) != 1 {
			t.Fatalf("a comment after clearing: %s with %d row(s), want processed and one", got, comments(after))
		}
		if got := g.onA(muted); got != "rejected/peer_muted" || comments(muted) != 0 {
			t.Fatalf("clearing replayed the refused comment: %s, %d row(s)", got, comments(muted))
		}
	})
}
