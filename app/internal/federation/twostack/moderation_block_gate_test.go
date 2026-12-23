// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// #73 gate: an administrator blocks an existing peer while work for it is
// queued, and recovers it deliberately. Two production instances,
// production workers, product APIs only, except for the fixture content
// and the two fixture writes named below. It reuses the pause gate's
// helpers (moderation_gate_test.go).
//
// The block is `blocked` on PATCH /admin/federation/peers/{id}, with a
// reason in the peer's notes. It also pauses the peer; unblocking leaves
// it paused, and resuming is the existing `enabled` flag. Recovery is the
// existing operator retry, POST /admin/federation/outbox/{id}/requeue,
// after unblock and resume.
//
// What the product does, and what this asserts:
//   - Sender side: the block retires the queued row at once, also a row
//     whose next attempt is a scheduled retry: failed, "peer blocked by an
//     administrator". While blocked, requeue, resume, block-and-resume,
//     delete, renegotiate and Pair by URL are refused, and a repeated block
//     changes nothing. Unblock and resume replay nothing: a fresh share is
//     delivered while the retired row stays failed, until the operator
//     requeues it. Each real block, unblock and resume is one audit record
//     with the acting admin, the peer and the state before and after.
//   - Receiver side, single deliveries: an aa:Share that B admitted before
//     the block committed, held undispatched (B's workers start only after
//     the block), is not applied: B's dispatcher rejects it as
//     peer_disabled with a local blocked reason. A later delivery is
//     refused at B's inbox (403 peer_disabled, audited), and A's capability
//     renegotiation is refused by B's handshake endpoint without changing
//     B's record. After B unblocks and resumes, A's operator requeues the
//     refused row and it is applied.
//   - Receiver side, a batched delivery: two queued rows sent together to
//     B's batch endpoint are refused (403) while B blocks A; nothing is
//     stored there.
//   - Receiver side, the durable cutoff (C1): with B's dispatch held, B
//     blocks, unblocks and resumes A before dispatch resumes. The activity
//     admitted before the block was retired by it and is never applied; a
//     new one after recovery is; a replay of the retired one is answered
//     from B's stored row and applies nothing.
//   - Receiver side, a warm cache (C1): B has A cached when another writer
//     (the production registry with no cache, so no invalidation reaches
//     B) blocks A. B still refuses A's single and batched deliveries and
//     its handshake, and applies, stores and confirms nothing.
//   - Original-file transfer: an authorized fetch is refused by the origin
//     while it blocks the fetcher, and refused locally, before any request,
//     while the fetcher blocks the origin; both resume after recovery.
//
// Fixture writes: the posts and assets the shares name (as the pause and
// CAS gates insert them), and, for the batched case, the queued rows'
// next attempt moved to now, with the delivery worker woken, as the
// metadata sender fixtures do, so both rows are due in one round.

package twostack_test

import (
	"context"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/casfetch"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/peer"
)

const (
	blkRetiredReason = "peer blocked by an administrator"
	blkNote          = "blocked by operator: #73 block gate"
	blkUnblockNote   = "unblocked by operator: #73 block gate"
)

type blkPeer struct {
	ID      string `json:"id"`
	Enabled bool   `json:"enabled"`
	Blocked bool   `json:"blocked"`
	Notes   string `json:"notes"`
	Status  string `json:"status"`
}

// blkStatus sends one admin request on in and returns its status and the
// error text of a refusal.
func (g *modGate) blkStatus(in *instance, method, path string, body any) (int, string) {
	g.t.Helper()
	var out struct {
		Error string `json:"error"`
	}
	return g.api(in, method, path, body, &out), out.Error
}

// blkPatch PATCHes in's row for other and requires a 200.
func (g *modGate) blkPatch(in *instance, other uuid.UUID, body map[string]any) blkPeer {
	g.t.Helper()
	var p blkPeer
	if st := g.api(in, http.MethodPatch, "/admin/federation/peers/"+other.String(), body, &p); st != 200 {
		g.t.Fatalf("%s: PATCH peer %v: %d", in.name, body, st)
	}
	return p
}

func (g *modGate) blkGet(in *instance, other uuid.UUID) blkPeer {
	g.t.Helper()
	var p blkPeer
	if st := g.api(in, http.MethodGet, "/admin/federation/peers/"+other.String(), nil, &p); st != 200 {
		g.t.Fatalf("%s: GET peer: %d", in.name, st)
	}
	return p
}

type blkEvent struct {
	Actor                   int64
	Peer, URL, Note         string
	PrevBlocked, CurBlocked bool
	PrevEnabled, CurEnabled bool
	Retired                 *int64
}

// blockedEvents lists in's federation.peer.blocked_changed rows for peer
// since start, oldest first.
func (g *modGate) blockedEvents(in *instance, peerID uuid.UUID, since time.Time) []blkEvent {
	g.t.Helper()
	rows, err := in.pool.Query(context.Background(),
		`SELECT COALESCE(actor_user_ref, 0), metadata->>'peer_id', metadata->>'instance_url', COALESCE(metadata->>'note', ''),
		        (metadata->>'previous_blocked')::boolean, (metadata->>'current_blocked')::boolean,
		        (metadata->>'previous_enabled')::boolean, (metadata->>'current_enabled')::boolean,
		        (metadata->>'retired_outbox')::bigint
		   FROM audit_events
		  WHERE event_type = 'federation.peer.blocked_changed' AND occurred_at >= $1 AND metadata->>'peer_id' = $2
		  ORDER BY occurred_at, id`, since, peerID.String())
	if err != nil {
		g.t.Fatal(err)
	}
	defer rows.Close()
	var out []blkEvent
	for rows.Next() {
		var e blkEvent
		if err := rows.Scan(&e.Actor, &e.Peer, &e.URL, &e.Note, &e.PrevBlocked, &e.CurBlocked, &e.PrevEnabled, &e.CurEnabled, &e.Retired); err != nil {
			g.t.Fatal(err)
		}
		out = append(out, e)
	}
	if err := rows.Err(); err != nil {
		g.t.Fatal(err)
	}
	return out
}

func TestTwoStack_ModerationBlockWithQueuedWorkAndRecovery(t *testing.T) {
	t.Run("sender block retires queued work, a scheduled retry included, until an operator requeues after unblock and resume", func(t *testing.T) {
		g := newModGate(t)
		t.Cleanup(func() { g.b.setInboxFront(nil) })
		start := time.Now()
		ctr := &inboxCounter{}
		ctr.hold.Store(true)
		g.b.setInboxFront(ctr.front)

		post, uri := g.postOnA()
		id := g.shareOnA(post, uri)
		queued := g.waitOutbox(id, "queued after one transient failure", func(r modOutboxRow) bool {
			return r.Status == "queued" && r.Attempts >= 1
		})
		var future bool
		if err := g.a.pool.QueryRow(context.Background(), `SELECT next_attempt_at > now() FROM federation_outbox WHERE id = $1`, id).Scan(&future); err != nil || !future {
			t.Fatalf("the queued row's next attempt is not a scheduled retry (future=%v, %v): %+v", future, err, queued)
		}

		blocked := g.blkPatch(g.a, g.peerBonA, map[string]any{"blocked": true, "notes": blkNote})
		postsAtBlock := ctr.posts.Load()
		if !blocked.Blocked || blocked.Enabled || blocked.Notes != blkNote {
			t.Fatalf("peer after the block: %+v", blocked)
		}
		// Retired in the block's own transaction: no attempt needed.
		if r := g.outboxRow(id); r.Status != "failed" || r.LastError != blkRetiredReason {
			t.Fatalf("queued row after the block: %+v, want failed %q", r, blkRetiredReason)
		}
		if got := g.blkGet(g.a, g.peerBonA); !got.Blocked || got.Enabled || got.Status != "connected" {
			t.Fatalf("A's admin read of the blocked peer: %+v", got)
		}
		// B would now accept; nothing may reach it.
		ctr.hold.Store(false)

		// Refused while blocked, each with a bounded reason, nothing changed.
		for _, c := range []struct {
			name, method, path string
			body               any
			want               int
		}{
			{"requeue", http.MethodPost, "/admin/federation/outbox/" + id + "/requeue", nil, 409},
			{"resume", http.MethodPatch, "/admin/federation/peers/" + g.peerBonA.String(), map[string]any{"enabled": true}, 409},
			{"block and resume", http.MethodPatch, "/admin/federation/peers/" + g.peerBonA.String(), map[string]any{"blocked": true, "enabled": true}, 400},
			{"delete", http.MethodDelete, "/admin/federation/peers/" + g.peerBonA.String(), nil, 409},
			{"renegotiate", http.MethodPost, "/admin/federation/peers/" + g.peerBonA.String() + "/renegotiate", nil, 409},
			{"pair by URL", http.MethodPost, "/admin/federation/peers/initiate", map[string]string{"instance_url": g.b.url}, 409},
		} {
			st, msg := g.blkStatus(g.a, c.method, c.path, c.body)
			if st != c.want || msg == "" || len(msg) > 200 || strings.Contains(msg, g.b.url) {
				t.Errorf("%s while blocked: %d %q, want %d with a short reason naming no URL", c.name, st, msg, c.want)
			}
		}
		if r := g.outboxRow(id); r.Status != "failed" || r.Attempts != queued.Attempts {
			t.Fatalf("a refused requeue changed the row: %+v", r)
		}
		// A repeated block changes nothing and records nothing.
		if p := g.blkPatch(g.a, g.peerBonA, map[string]any{"blocked": true}); !p.Blocked || p.Enabled {
			t.Fatalf("repeated block: %+v", p)
		}
		if got := g.blkGet(g.a, g.peerBonA); !got.Blocked || got.Enabled {
			t.Fatalf("after the refusals: %+v", got)
		}

		// Unblock: still paused. Resume: an explicit second step.
		if p := g.blkPatch(g.a, g.peerBonA, map[string]any{"blocked": false, "notes": blkUnblockNote}); p.Blocked || p.Enabled {
			t.Fatalf("after unblock: %+v, want unblocked and still paused", p)
		}
		if p := g.blkPatch(g.a, g.peerBonA, map[string]any{"enabled": true}); p.Blocked || !p.Enabled {
			t.Fatalf("after resume: %+v", p)
		}
		// A fresh share is delivered, so the worker is running and B
		// reachable; the retired row and its grant stay as they were.
		freshPost, freshURI := g.postOnA()
		fresh := g.shareOnA(freshPost, freshURI)
		g.waitGrantOnB(freshURI, "live")
		g.waitOutbox(fresh, "sent", func(r modOutboxRow) bool { return r.Status == "sent" })
		if r := g.outboxRow(id); r.Status != "failed" || r.LastError != blkRetiredReason {
			t.Fatalf("unblock and resume changed the retired row: %+v", r)
		}
		if s := g.grantOnB(uri); s != "" {
			t.Fatalf("B received the retired grant without a requeue: %q", s)
		}
		if n := ctr.posts.Load() - postsAtBlock; n < 1 {
			t.Fatalf("the fresh share reached B with %d POSTs", n)
		}

		// One deliberate recovery.
		requeued := g.requeue(id)
		if requeued.Status != "queued" || requeued.Attempts != 0 {
			t.Fatalf("requeue answered %+v", requeued)
		}
		g.waitGrantOnB(uri, "live")
		g.waitOutbox(id, "sent", func(r modOutboxRow) bool { return r.Status == "sent" })
		if n := g.audits(g.a, "federation.outbox.requeued", start, "prior_last_error", blkRetiredReason); n != 1 {
			t.Errorf("requeue audits carrying %q: %d, want 1", blkRetiredReason, n)
		}

		// Audit: one record per real control change, attributed.
		ev := g.blockedEvents(g.a, g.peerBonA, start)
		if len(ev) != 2 {
			t.Fatalf("blocked_changed events on A: %d %+v, want 2", len(ev), ev)
		}
		b, u := ev[0], ev[1]
		if b.Actor != g.a.admin || b.Peer != g.peerBonA.String() || b.URL != g.b.url || b.Note != blkNote ||
			b.PrevBlocked || !b.CurBlocked || !b.PrevEnabled || b.CurEnabled || b.Retired == nil || *b.Retired != 1 {
			t.Errorf("block record %+v", b)
		}
		if u.Actor != g.a.admin || u.URL != g.b.url || u.Note != blkUnblockNote ||
			!u.PrevBlocked || u.CurBlocked || u.PrevEnabled || u.CurEnabled || u.Retired != nil {
			t.Errorf("unblock record %+v", u)
		}
		en := g.enabledEvents(g.a, g.peerBonA, start)
		if len(en) != 1 {
			t.Fatalf("enabled_changed events on A: %d %+v, want only the resume", len(en), en)
		}
		g.wantEnabledEvent(en[0], g.a.admin, g.peerBonA, false, true, "")
	})

	t.Run("receiver block: an admitted row is not applied, later deliveries and the handshake are refused", func(t *testing.T) {
		c := newCluster(t)
		g := &modGate{cluster: c, peerBonA: c.peerID(c.a, c.b), peerAonB: c.peerID(c.b, c.a)}
		c.runWorkers(c.a) // B's workers start only after the block
		start := time.Now()

		heldPost, heldURI := g.postOnA()
		held := g.shareOnA(heldPost, heldURI)
		g.waitOutbox(held, "sent (admitted by B)", func(r modOutboxRow) bool { return r.Status == "sent" })
		var heldInbox string
		if err := g.b.pool.QueryRow(context.Background(),
			`SELECT i.id::text FROM federation_inbox i WHERE i.peer_id = $1 AND i.activity_type = 'aa:Share' AND i.status = 'pending' AND i.received_at >= $2`,
			g.peerAonB, start).Scan(&heldInbox); err != nil {
			t.Fatalf("B's admitted, undispatched row: %v", err)
		}

		before := g.blkGet(g.b, g.peerAonB)
		var negotiatedBefore time.Time
		if err := g.b.pool.QueryRow(context.Background(), `SELECT capabilities_negotiated_at FROM federation_peers WHERE id = $1`, g.peerAonB).Scan(&negotiatedBefore); err != nil {
			t.Fatal(err)
		}
		if p := g.blkPatch(g.b, g.peerAonB, map[string]any{"blocked": true, "notes": blkNote}); !p.Blocked || p.Enabled {
			t.Fatalf("B's block: %+v", p)
		}
		c.runWorkers(c.b)

		// The admitted row: rejected by the dispatcher, never applied.
		deadline := time.Now().Add(60 * time.Second)
		var status, reason, lastErr string
		for time.Now().Before(deadline) {
			if err := g.b.pool.QueryRow(context.Background(),
				`SELECT status, COALESCE(reject_reason, ''), COALESCE(last_error, '') FROM federation_inbox WHERE id = $1`, heldInbox).Scan(&status, &reason, &lastErr); err != nil {
				t.Fatal(err)
			}
			if status != "pending" {
				break
			}
			time.Sleep(100 * time.Millisecond)
		}
		if status != "rejected" || reason != "peer_disabled" || lastErr != "peer blocked: an activity admitted before the block was not applied" {
			t.Fatalf("B's admitted row after the block: %s %s %q", status, reason, lastErr)
		}
		if s := g.grantOnB(heldURI); s != "" {
			t.Fatalf("B applied an activity admitted before the block: %q", s)
		}

		// A later delivery: refused at B's inbox, as for a pause.
		post, uri := g.postOnA()
		id := g.shareOnA(post, uri)
		failed := g.waitOutbox(id, "failed by B's refusal", func(r modOutboxRow) bool { return r.Status == "failed" })
		if !strings.Contains(failed.LastError, "HTTP 403") || !strings.HasSuffix(failed.LastError, " (reason peer_disabled)") || strings.Contains(failed.LastError, "blocked") {
			t.Fatalf("A's refused row %q, want a non-retryable 403 with B's reason peer_disabled and nothing about the block", failed.LastError)
		}
		if n := g.audits(g.b, "federation.activity.rejected", start, "reason", "peer_disabled"); n < 1 {
			t.Errorf("B wrote no federation.activity.rejected audit with reason peer_disabled")
		}
		if n := g.countRows(g.b, `SELECT count(*) FROM federation_inbox WHERE peer_id = $1 AND received_at >= $2 AND id::text <> $3`, g.peerAonB, start, heldInbox); n != 0 {
			t.Errorf("B stored %d inbox row(s) from a blocked peer", n)
		}

		// A's capability refresh: B's handshake endpoint refuses it, and
		// B's record is unchanged.
		if st, _ := g.blkStatus(g.a, http.MethodPost, "/admin/federation/peers/"+g.peerBonA.String()+"/renegotiate", nil); st != http.StatusBadGateway {
			t.Errorf("A's renegotiation with a peer that blocks it: %d, want 502", st)
		}
		var negotiatedAfter time.Time
		if err := g.b.pool.QueryRow(context.Background(), `SELECT capabilities_negotiated_at FROM federation_peers WHERE id = $1`, g.peerAonB).Scan(&negotiatedAfter); err != nil {
			t.Fatal(err)
		}
		after := g.blkGet(g.b, g.peerAonB)
		if !after.Blocked || after.Enabled || after.Status != before.Status || !negotiatedAfter.Equal(negotiatedBefore) {
			t.Fatalf("B's record after A's refused renegotiation: %+v negotiated %v (was %v)", after, negotiatedAfter, negotiatedBefore)
		}

		// Recovery on B, then A's deliberate requeue.
		g.blkPatch(g.b, g.peerAonB, map[string]any{"blocked": false})
		g.blkPatch(g.b, g.peerAonB, map[string]any{"enabled": true})
		if s := g.grantOnB(uri); s != "" {
			t.Fatalf("B's unblock and resume applied a refused grant: %q", s)
		}
		g.requeue(id)
		g.waitGrantOnB(uri, "live")
		if s := g.grantOnB(heldURI); s != "" {
			t.Fatalf("the rejected admitted row was applied after recovery: %q", s)
		}
	})

	t.Run("receiver block, unblock and resume while dispatch is held: the admitted activity is never applied, new work is", func(t *testing.T) {
		c := newCluster(t)
		g := &modGate{cluster: c, peerBonA: c.peerID(c.a, c.b), peerAonB: c.peerID(c.b, c.a)}
		c.runWorkers(c.a) // B's dispatch is held: its workers start only after recovery
		start := time.Now()

		heldPost, heldURI := g.postOnA()
		held := g.shareOnA(heldPost, heldURI)
		g.waitOutbox(held, "sent (admitted by B)", func(r modOutboxRow) bool { return r.Status == "sent" })
		var heldInbox string
		if err := g.b.pool.QueryRow(context.Background(),
			`SELECT id::text FROM federation_inbox WHERE peer_id = $1 AND activity_type = 'aa:Share' AND status = 'pending' AND received_at >= $2`,
			g.peerAonB, start).Scan(&heldInbox); err != nil {
			t.Fatalf("B's admitted, undispatched row: %v", err)
		}

		// The whole control sequence happens before the gate opens.
		g.blkPatch(g.b, g.peerAonB, map[string]any{"blocked": true, "notes": blkNote})
		g.blkPatch(g.b, g.peerAonB, map[string]any{"blocked": false})
		if p := g.blkPatch(g.b, g.peerAonB, map[string]any{"enabled": true}); p.Blocked || !p.Enabled {
			t.Fatalf("B after unblock and resume: %+v", p)
		}
		row := func() (status, reason, lastErr string, attempts int) {
			t.Helper()
			if err := g.b.pool.QueryRow(context.Background(),
				`SELECT status, COALESCE(reject_reason, ''), COALESCE(last_error, ''), dispatch_attempts FROM federation_inbox WHERE id = $1`, heldInbox).
				Scan(&status, &reason, &lastErr, &attempts); err != nil {
				t.Fatal(err)
			}
			return
		}
		if st, rs, le, n := row(); st != "rejected" || rs != "peer_disabled" || le != "peer blocked: an activity admitted before the block was not applied" || n != 0 {
			t.Fatalf("B's admitted row after block, unblock and resume: %s %s %q attempts %d, want retired by the block", st, rs, le, n)
		}

		// Release the gate. A genuinely new activity is applied, so B's
		// dispatcher ran; the held one never is.
		c.runWorkers(c.b)
		freshPost, freshURI := g.postOnA()
		fresh := g.shareOnA(freshPost, freshURI)
		g.waitGrantOnB(freshURI, "live")
		g.waitOutbox(fresh, "sent", func(r modOutboxRow) bool { return r.Status == "sent" })
		if s := g.grantOnB(heldURI); s != "" {
			t.Fatalf("B applied the activity admitted before the block: %q", s)
		}
		if st, _, _, n := row(); st != "rejected" || n != 0 {
			t.Fatalf("B's retired row after dispatch resumed: %s attempts %d", st, n)
		}

		// Terminal replay: the same activity sent again (fixture: A's sent row
		// put back in its queue) is answered from B's stored row and applies
		// nothing.
		if _, err := g.a.pool.Exec(context.Background(), `UPDATE federation_outbox SET status = 'queued', next_attempt_at = now(), sent_at = NULL WHERE id = $1`, held); err != nil {
			t.Fatal(err)
		}
		g.a.wakeOutbox(t)
		g.waitOutbox(held, "sent again (B answered from its stored row)", func(r modOutboxRow) bool { return r.Status == "sent" })
		if n := g.countRows(g.b, `SELECT count(*) FROM federation_inbox WHERE peer_id = $1 AND received_at >= $2 AND activity_type = 'aa:Share' AND id::text <> $3 AND status <> 'processed'`, g.peerAonB, start, heldInbox); n != 0 {
			t.Fatalf("the replay stored %d new row(s)", n)
		}
		if st, _, _, n := row(); st != "rejected" || n != 0 {
			t.Fatalf("the replay changed B's retired row: %s attempts %d", st, n)
		}
		if s := g.grantOnB(heldURI); s != "" {
			t.Fatalf("the replay applied the retired activity: %q", s)
		}
	})

	t.Run("a receiver still caching the peer honours a block another writer committed: single, batch and pairing", func(t *testing.T) {
		g := newModGate(t)
		t.Cleanup(func() { g.b.setInboxFront(nil) })
		// Warm B's cache of A: a delivery B resolves through it, and applies.
		warmPost, warmURI := g.postOnA()
		g.shareOnA(warmPost, warmURI)
		g.waitGrantOnB(warmURI, "live")

		var mu sync.Mutex
		var paths []string
		ctr := &inboxCounter{}
		ctr.hold.Store(true)
		g.b.setInboxFront(func(w http.ResponseWriter, r *http.Request, next http.Handler) {
			if r.Method == http.MethodPost && !ctr.hold.Load() {
				mu.Lock()
				paths = append(paths, r.URL.Path)
				mu.Unlock()
			}
			ctr.front(w, r, next)
		})
		p1, u1 := g.postOnA()
		p2, u2 := g.postOnA()
		batch := []string{g.shareOnA(p1, u1), g.shareOnA(p2, u2)}
		for _, id := range batch {
			g.waitOutbox(id, "queued after a transient failure", func(r modOutboxRow) bool { return r.Status == "queued" && r.Attempts >= 1 })
		}

		// Another writer, the production registry without a cache of its
		// own, blocks A on B's database: no invalidation reaches B's cache.
		var negotiatedBefore time.Time
		if err := g.b.pool.QueryRow(context.Background(), `SELECT capabilities_negotiated_at FROM federation_peers WHERE id = $1`, g.peerAonB).Scan(&negotiatedBefore); err != nil {
			t.Fatal(err)
		}
		blocked := true
		if _, err := peer.NewRegistry(g.b.pool, g.logger, nil).Update(context.Background(), g.peerAonB, peer.UpdateInput{Blocked: &blocked}); err != nil {
			t.Fatal(err)
		}
		start := time.Now()
		ctr.hold.Store(false)

		// Single entry point.
		sp, su := g.postOnA()
		single := g.shareOnA(sp, su)
		r := g.waitOutbox(single, "failed by B's refusal", func(r modOutboxRow) bool { return r.Status == "failed" })
		if !strings.HasSuffix(r.LastError, " (reason peer_disabled)") {
			t.Fatalf("single delivery to a blocking receiver with a warm cache: %q, want B's 403 peer_disabled", r.LastError)
		}
		// Batch entry point (fixture: both queued rows due in one round).
		if _, err := g.a.pool.Exec(context.Background(), `UPDATE federation_outbox SET next_attempt_at = now() WHERE id::text = ANY($1)`, batch); err != nil {
			t.Fatal(err)
		}
		g.a.wakeOutbox(t)
		for _, id := range batch {
			if r := g.waitOutbox(id, "failed by B's batch refusal", func(r modOutboxRow) bool { return r.Status == "failed" }); !strings.Contains(r.LastError, "403") {
				t.Errorf("batched row %s: %q, want B's 403", id, r.LastError)
			}
		}
		mu.Lock()
		got := append([]string(nil), paths...)
		mu.Unlock()
		if len(got) != 2 || got[0] != "/federation/inbox" || got[1] != "/federation/inbox/batch" {
			t.Fatalf("POSTs to B after the block: %v, want one single and one batch", got)
		}
		// Pairing entry point: A's capability refresh, an offer to B's
		// handshake endpoint, is refused and B confirms nothing back.
		var aBefore time.Time
		if err := g.a.pool.QueryRow(context.Background(), `SELECT capabilities_negotiated_at FROM federation_peers WHERE id = $1`, g.peerBonA).Scan(&aBefore); err != nil {
			t.Fatal(err)
		}
		if st, _ := g.blkStatus(g.a, http.MethodPost, "/admin/federation/peers/"+g.peerBonA.String()+"/renegotiate", nil); st != http.StatusBadGateway {
			t.Errorf("A's renegotiation with a blocking receiver whose cache is warm: %d, want 502", st)
		}
		var aAfter, bAfter time.Time
		_ = g.a.pool.QueryRow(context.Background(), `SELECT capabilities_negotiated_at FROM federation_peers WHERE id = $1`, g.peerBonA).Scan(&aAfter)
		_ = g.b.pool.QueryRow(context.Background(), `SELECT capabilities_negotiated_at FROM federation_peers WHERE id = $1`, g.peerAonB).Scan(&bAfter)
		if !aAfter.Equal(aBefore) || !bAfter.Equal(negotiatedBefore) {
			t.Fatalf("a refused handshake changed a stored intersection: A %v (was %v), B %v (was %v)", aAfter, aBefore, bAfter, negotiatedBefore)
		}
		if n := g.countRows(g.b, `SELECT count(*) FROM federation_inbox WHERE peer_id = $1 AND received_at >= $2`, g.peerAonB, start); n != 0 {
			t.Errorf("B stored %d inbox row(s) from a blocked peer", n)
		}
		for _, u := range []string{su, u1, u2} {
			if s := g.grantOnB(u); s != "" {
				t.Errorf("B applied %s from a blocked peer: %q", u, s)
			}
		}
	})

	t.Run("receiver block refuses a batched delivery", func(t *testing.T) {
		g := newModGate(t)
		t.Cleanup(func() { g.b.setInboxFront(nil) })
		start := time.Now()
		var mu sync.Mutex
		var paths []string
		ctr := &inboxCounter{}
		ctr.hold.Store(true)
		g.b.setInboxFront(func(w http.ResponseWriter, r *http.Request, next http.Handler) {
			if r.Method == http.MethodPost {
				mu.Lock()
				paths = append(paths, r.URL.Path)
				mu.Unlock()
			}
			ctr.front(w, r, next)
		})

		p1, u1 := g.postOnA()
		p2, u2 := g.postOnA()
		ids := []string{g.shareOnA(p1, u1), g.shareOnA(p2, u2)}
		for _, id := range ids {
			g.waitOutbox(id, "queued after a transient failure", func(r modOutboxRow) bool { return r.Status == "queued" && r.Attempts >= 1 })
		}
		g.blkPatch(g.b, g.peerAonB, map[string]any{"blocked": true})
		ctr.hold.Store(false)
		mu.Lock()
		paths = nil
		mu.Unlock()
		// Fixture: both rows due now, in one round.
		if _, err := g.a.pool.Exec(context.Background(), `UPDATE federation_outbox SET next_attempt_at = now() WHERE id::text = ANY($1)`, ids); err != nil {
			t.Fatal(err)
		}
		g.a.wakeOutbox(t)
		for _, id := range ids {
			r := g.waitOutbox(id, "failed by B's batch refusal", func(r modOutboxRow) bool { return r.Status == "failed" })
			if !strings.Contains(r.LastError, "403") {
				t.Errorf("row %s: %q, want B's 403", id, r.LastError)
			}
		}
		mu.Lock()
		got := append([]string(nil), paths...)
		mu.Unlock()
		if len(got) != 1 || got[0] != "/federation/inbox/batch" {
			t.Fatalf("POSTs to B after the block: %v, want one batch", got)
		}
		if n := g.countRows(g.b, `SELECT count(*) FROM federation_inbox WHERE peer_id = $1 AND received_at >= $2`, g.peerAonB, start); n != 0 {
			t.Errorf("B stored %d inbox row(s) from a blocked peer's batch", n)
		}
		for _, u := range []string{u1, u2} {
			if s := g.grantOnB(u); s != "" {
				t.Errorf("B applied %s from a blocked peer: %q", u, s)
			}
		}
	})
}

func TestTwoStack_ModerationBlockStopsOriginalFileTransfer(t *testing.T) {
	g := newCASGate(t)
	mg := &modGate{cluster: g.cluster, peerBonA: g.peerBonA, peerAonB: g.peerAonB}
	ctx := context.Background()

	served, held := g.newOriginal("public"), g.newOriginal("public")
	g.grant(served, g.peerBonA, "")
	g.grant(held, g.peerBonA, "")
	if _, err := g.client().Fetch(ctx, g.req(served, g.signerB)); err != nil {
		t.Fatalf("authorized fetch before any block: %v", err)
	}

	// The origin blocks the fetcher: the request reaches A and is refused.
	mg.blkPatch(g.a, g.peerBonA, map[string]any{"blocked": true})
	gets := g.a.casGETs.Load() + g.a.casHEADs.Load()
	_, err := g.client().Fetch(ctx, g.req(held, g.signerB))
	wantReason(t, err, casfetch.ReasonOriginRefused)
	t.Logf("origin's refusal: requests +%d, audited reason %q", g.a.casGETs.Load()+g.a.casHEADs.Load()-gets, g.refusedOnA(held))
	g.nothingOnB(held)
	mg.blkPatch(g.a, g.peerBonA, map[string]any{"blocked": false})
	mg.blkPatch(g.a, g.peerBonA, map[string]any{"enabled": true})

	// The fetcher blocks the origin: refused locally, before any request.
	mg.blkPatch(g.b, g.peerAonB, map[string]any{"blocked": true})
	gets = g.a.casGETs.Load() + g.a.casHEADs.Load()
	_, err = g.client().Fetch(ctx, g.req(held, g.signerB))
	wantReason(t, err, casfetch.ReasonPeerUnavailable)
	if n := g.a.casGETs.Load() + g.a.casHEADs.Load() - gets; n != 0 {
		t.Errorf("a fetch from a blocked origin sent %d request(s)", n)
	}
	g.nothingOnB(held)

	// Recovery: unblock and resume, and the same authorized fetch succeeds.
	mg.blkPatch(g.b, g.peerAonB, map[string]any{"blocked": false})
	mg.blkPatch(g.b, g.peerAonB, map[string]any{"enabled": true})
	if _, err := g.client().Fetch(ctx, g.req(held, g.signerB)); err != nil {
		t.Fatalf("authorized fetch after recovery: %v", err)
	}
}
