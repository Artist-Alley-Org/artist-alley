// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// #73 gate: an operator pauses a peer while work for it is queued, and
// recovers it deliberately. Two production instances, production
// workers, product APIs only, except for the fixture content below.
//
// Fixture: each case inserts one ordinary explicit-share post row on A
// directly (test content, as other twostack gates do). Everything after
// that is production: A's admin shares the post with B through A's
// admin API, and A's own outbox dispatcher and delivery worker send the
// signed aa:Share to B's real inbox. Pausing is the existing per-peer
// `enabled` flag, set through PATCH /admin/federation/peers/{id} with a
// reason in the peer's notes. Recovery is the existing explicit
// operator retry, POST /admin/federation/outbox/{id}/requeue, after the
// peer is enabled again. One transient 503 from B, through the
// harness's existing inbox front, keeps a row queued for its next
// attempt.
//
// What the product does, and what this asserts:
//   - Sender side paused: the queued row for the share is marked failed
//     at its next attempt with "peer disabled or not connected at
//     delivery time". Nothing more reaches B and nothing is applied
//     there. After the peer is enabled again a fresh share to it is
//     delivered (the worker is running), while the failed row stays
//     failed and its grant is absent until an operator requeues it. The
//     requeue is audited (federation.outbox.requeued, with the prior
//     error) and the grant then reaches B.
//   - Receiver side paused: B answers A's delivery 403 peer_disabled,
//     audits the refusal (federation.activity.rejected, reason
//     peer_disabled) and records nothing; A marks the row failed as a
//     non-retryable 4xx. After B enables A again a fresh share is
//     applied, the refused one is not, until A's operator requeues it.
//   - Every real pause or resume is a durable
//     federation.peer.enabled_changed audit row on the instance that
//     made it: actor, peer, previous and current enabled, and the note
//     the PATCH supplied. A PATCH that leaves the flag as it was writes
//     none, a later notes-only edit leaves the recorded reasons as they
//     were, and two concurrent PATCHes making the same change write one.
//
// #73: the sender's failed row, read through A's admin outbox list, carries
// the status code and the receiver's stable reason (peer_disabled), and not
// the receiver's own message.

package twostack_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

type modGate struct {
	*cluster
	peerBonA, peerAonB uuid.UUID
}

func newModGate(t *testing.T) *modGate {
	t.Helper()
	c := newCluster(t)
	g := &modGate{cluster: c, peerBonA: c.peerID(c.a, c.b), peerAonB: c.peerID(c.b, c.a)}
	c.runWorkers(c.a)
	c.runWorkers(c.b)
	return g
}

// postOnA inserts the fixture: an ordinary explicit-share post by A's
// admin.
func (g *modGate) postOnA() (uuid.UUID, string) {
	g.t.Helper()
	id := uuid.New()
	if _, err := g.a.pool.Exec(context.Background(),
		`INSERT INTO posts (id, author_user_ref, title, visibility) VALUES ($1, $2, 'Moderation gate post', 'explicit-share')`,
		id, g.a.admin); err != nil {
		g.t.Fatal(err)
	}
	return id, g.a.url + "/posts/" + id.String()
}

// shareOnA grants post to B through A's admin API and returns A's
// outbox row for B carrying that share's aa:Share activity, once the
// dispatcher has created it.
func (g *modGate) shareOnA(post uuid.UUID, postURI string) string {
	g.t.Helper()
	var out struct {
		ID string `json:"id"`
	}
	body := map[string]any{"object_kind": "post", "object_id": post, "peer_id": g.peerBonA, "scope": "view"}
	if st := g.api(g.a, http.MethodPost, "/admin/federation/shares", body, &out); st != 201 {
		g.t.Fatalf("share: %d", st)
	}
	deadline := time.Now().Add(60 * time.Second)
	for time.Now().Before(deadline) {
		var id string
		err := g.a.pool.QueryRow(context.Background(),
			`SELECT o.id::text FROM federation_outbox o JOIN activities a ON a.id = o.activity_id
			  WHERE o.peer_id = $1 AND a.activity_type = 'aa:Share' AND a.object_uri = $2`,
			g.peerBonA, postURI).Scan(&id)
		switch {
		case err == nil:
			return id
		case !errors.Is(err, pgx.ErrNoRows):
			g.t.Fatalf("outbox row for the share of %s: %v", postURI, err)
		}
		time.Sleep(100 * time.Millisecond)
	}
	g.t.Fatal("A's dispatcher created no outbox row for the share")
	return ""
}

type modOutboxRow struct {
	ID        string `json:"id"`
	Status    string `json:"status"`
	Attempts  int    `json:"attempts"`
	LastError string `json:"last_error"`
}

// outboxRow reads the row through A's admin outbox list, as an operator
// does.
func (g *modGate) outboxRow(id string) modOutboxRow {
	g.t.Helper()
	var out struct {
		Items []modOutboxRow `json:"items"`
	}
	if st := g.api(g.a, http.MethodGet, "/admin/federation/outbox?peer_id="+g.peerBonA.String()+"&limit=50", nil, &out); st != 200 {
		g.t.Fatalf("outbox list: %d", st)
	}
	for _, r := range out.Items {
		if r.ID == id {
			return r
		}
	}
	g.t.Fatalf("outbox row %s is not in A's admin outbox list", id)
	return modOutboxRow{}
}

func (g *modGate) waitOutbox(id, what string, ok func(modOutboxRow) bool) modOutboxRow {
	g.t.Helper()
	deadline := time.Now().Add(120 * time.Second)
	var r modOutboxRow
	for time.Now().Before(deadline) {
		if r = g.outboxRow(id); ok(r) {
			return r
		}
		time.Sleep(250 * time.Millisecond)
	}
	g.t.Fatalf("outbox row %s never became %s: %+v", id, what, r)
	return r
}

// grantOnB is B's newest grant state for objectURI from A, "" when B
// has none. Any other database error fails the test.
func (g *modGate) grantOnB(objectURI string) string {
	g.t.Helper()
	var state string
	err := g.b.pool.QueryRow(context.Background(),
		`SELECT state FROM federation_inbound_grants WHERE peer_id = $1 AND object_uri = $2 ORDER BY received_at DESC, id DESC LIMIT 1`,
		g.peerAonB, objectURI).Scan(&state)
	if errors.Is(err, pgx.ErrNoRows) {
		return ""
	}
	if err != nil {
		g.t.Fatalf("B's grant for %s: %v", objectURI, err)
	}
	return state
}

func (g *modGate) waitGrantOnB(objectURI, want string) {
	g.t.Helper()
	deadline := time.Now().Add(60 * time.Second)
	for time.Now().Before(deadline) {
		if g.grantOnB(objectURI) == want {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	g.t.Fatalf("B's grant for %s: %q, want %q", objectURI, g.grantOnB(objectURI), want)
}

type modPeer struct {
	ID      string `json:"id"`
	Enabled bool   `json:"enabled"`
	Notes   string `json:"notes"`
	Status  string `json:"status"`
}

// patchPeer sends PATCH /admin/federation/peers/{other} on in.
func (g *modGate) patchPeer(in *instance, other uuid.UUID, body map[string]any) modPeer {
	g.t.Helper()
	var p modPeer
	if st := g.api(in, http.MethodPatch, "/admin/federation/peers/"+other.String(), body, &p); st != 200 {
		g.t.Fatalf("%s: PATCH peer %v: %d", in.name, body, st)
	}
	return p
}

// setEnabled pauses or resumes other on in through the admin API, with
// the reason in the peer's notes.
func (g *modGate) setEnabled(in *instance, other uuid.UUID, enabled bool, reason string) modPeer {
	g.t.Helper()
	p := g.patchPeer(in, other, map[string]any{"enabled": enabled, "notes": reason})
	if p.Enabled != enabled || p.Notes != reason {
		g.t.Fatalf("%s: peer after PATCH: %+v, want enabled=%v notes=%q", in.name, p, enabled, reason)
	}
	return p
}

type modEnabledEvent struct {
	Actor   int64
	Peer    string
	Prev    bool
	Cur     bool
	Note    *string
	HasNote bool
}

// enabledEvents lists in's federation.peer.enabled_changed audit rows
// for peer since start, oldest first.
func (g *modGate) enabledEvents(in *instance, peerID uuid.UUID, since time.Time) []modEnabledEvent {
	g.t.Helper()
	rows, err := in.pool.Query(context.Background(),
		`SELECT COALESCE(actor_user_ref, 0), metadata FROM audit_events
		  WHERE event_type = 'federation.peer.enabled_changed' AND occurred_at >= $1 AND metadata->>'peer_id' = $2
		  ORDER BY occurred_at, id`, since, peerID.String())
	if err != nil {
		g.t.Fatal(err)
	}
	defer rows.Close()
	var out []modEnabledEvent
	for rows.Next() {
		var (
			e   modEnabledEvent
			raw []byte
		)
		if err := rows.Scan(&e.Actor, &raw); err != nil {
			g.t.Fatal(err)
		}
		var m struct {
			Peer string  `json:"peer_id"`
			Prev bool    `json:"previous_enabled"`
			Cur  bool    `json:"current_enabled"`
			Note *string `json:"note"`
		}
		if err := json.Unmarshal(raw, &m); err != nil {
			g.t.Fatal(err)
		}
		e.Peer, e.Prev, e.Cur, e.Note, e.HasNote = m.Peer, m.Prev, m.Cur, m.Note, m.Note != nil
		out = append(out, e)
	}
	if err := rows.Err(); err != nil {
		g.t.Fatal(err)
	}
	return out
}

func (g *modGate) wantEnabledEvent(e modEnabledEvent, actor int64, peerID uuid.UUID, prev, cur bool, note string) {
	g.t.Helper()
	got := ""
	if e.Note != nil {
		got = *e.Note
	}
	if e.Actor != actor || e.Peer != peerID.String() || e.Prev != prev || e.Cur != cur || got != note || e.HasNote != (note != "") {
		g.t.Errorf("enabled_changed %+v (note %q), want actor %d peer %s %v->%v note %q", e, got, actor, peerID, prev, cur, note)
	}
}

func (g *modGate) requeue(id string) modOutboxRow {
	g.t.Helper()
	var r modOutboxRow
	if st := g.api(g.a, http.MethodPost, "/admin/federation/outbox/"+id+"/requeue", nil, &r); st != 200 {
		g.t.Fatalf("requeue %s: %d", id, st)
	}
	return r
}

// audits counts in's audit events of eventType since, whose metadata
// key equals val.
func (g *modGate) audits(in *instance, eventType string, since time.Time, key, val string) int {
	return g.countRows(in, `SELECT count(*) FROM audit_events WHERE event_type = $1 AND occurred_at >= $2 AND metadata->>$3 = $4`,
		eventType, since, key, val)
}

// inboxCounter answers B's inbox with 503 while hold is set, and counts
// every POST that reaches it.
type inboxCounter struct {
	hold  atomic.Bool
	posts atomic.Int32
}

func (c *inboxCounter) front(w http.ResponseWriter, r *http.Request, next http.Handler) {
	if r.Method == http.MethodPost {
		c.posts.Add(1)
	}
	if c.hold.Load() {
		http.Error(w, "temporarily unavailable", http.StatusServiceUnavailable)
		return
	}
	next.ServeHTTP(w, r)
}

func TestTwoStack_ModerationPauseWithQueuedWorkAndRecovery(t *testing.T) {
	const disabledReason = "peer disabled or not connected at delivery time"

	t.Run("sender pause fails queued work, nothing replays until an operator requeues", func(t *testing.T) {
		g := newModGate(t)
		t.Cleanup(func() { g.b.setInboxFront(nil) })
		start := time.Now()
		ctr := &inboxCounter{}
		ctr.hold.Store(true)
		g.b.setInboxFront(ctr.front)

		post, uri := g.postOnA()
		id := g.shareOnA(post, uri)
		// One transient answer from B: the row stays queued with its
		// next attempt scheduled (30 s backoff).
		queued := g.waitOutbox(id, "queued after one transient failure", func(r modOutboxRow) bool {
			return r.Status == "queued" && r.Attempts >= 1
		})
		t.Logf("queued: %+v", queued)

		const pauseNote, resumeNote = "paused by operator: #73 moderation gate", "resumed by operator: #73 moderation gate"
		paused := g.setEnabled(g.a, g.peerBonA, false, pauseNote)
		postsAtPause := ctr.posts.Load()
		t.Logf("paused peer on A: %+v", paused)

		failed := g.waitOutbox(id, "failed by the pause", func(r modOutboxRow) bool { return r.Status == "failed" })
		if failed.LastError != disabledReason {
			t.Fatalf("failed row last_error %q, want %q", failed.LastError, disabledReason)
		}
		if n := ctr.posts.Load() - postsAtPause; n != 0 {
			t.Errorf("%d POST(s) reached B after the pause", n)
		}
		if s := g.grantOnB(uri); s != "" {
			t.Errorf("B applied a grant while A paused it: %q", s)
		}

		// Resume. A fresh share to the same peer is delivered and
		// applied, so the worker is running; the failed row is still
		// failed and its grant still absent: enabling does not replay.
		g.setEnabled(g.a, g.peerBonA, true, resumeNote)
		g.b.setInboxFront(nil)
		freshPost, freshURI := g.postOnA()
		fresh := g.shareOnA(freshPost, freshURI)
		g.waitGrantOnB(freshURI, "live")
		g.waitOutbox(fresh, "sent", func(r modOutboxRow) bool { return r.Status == "sent" })
		if r := g.outboxRow(id); r.Status != "failed" || r.LastError != disabledReason {
			t.Fatalf("enabling the peer changed the failed row: %+v", r)
		}
		if s := g.grantOnB(uri); s != "" {
			t.Fatalf("B received the paused grant without a requeue: %q", s)
		}

		// Deliberate recovery: the operator's requeue.
		requeued := g.requeue(id)
		if requeued.Status != "queued" || requeued.Attempts != 0 {
			t.Fatalf("requeue answered %+v, want queued with attempts 0", requeued)
		}
		g.waitGrantOnB(uri, "live")
		g.waitOutbox(id, "sent", func(r modOutboxRow) bool { return r.Status == "sent" })
		if n := g.audits(g.a, "federation.outbox.requeued", start, "outbox_id", id); n != 1 {
			t.Errorf("federation.outbox.requeued audits for %s: %d, want 1", id, n)
		}
		if n := g.audits(g.a, "federation.outbox.requeued", start, "prior_last_error", disabledReason); n != 1 {
			t.Errorf("requeue audit does not carry the prior error %q", disabledReason)
		}

		// Durable pause and resume records on A, by A's admin.
		ev := g.enabledEvents(g.a, g.peerBonA, start)
		if len(ev) != 2 {
			t.Fatalf("enabled_changed events on A: %d %+v, want 2", len(ev), ev)
		}
		g.wantEnabledEvent(ev[0], g.a.admin, g.peerBonA, true, false, pauseNote)
		g.wantEnabledEvent(ev[1], g.a.admin, g.peerBonA, false, true, resumeNote)

		// No record for a PATCH that leaves the flag as it was, and a
		// later notes-only edit leaves the recorded reasons as they were.
		if p := g.patchPeer(g.a, g.peerBonA, map[string]any{"enabled": true}); !p.Enabled {
			t.Fatalf("idempotent PATCH: %+v", p)
		}
		if p := g.patchPeer(g.a, g.peerBonA, map[string]any{"notes": "later note"}); p.Notes != "later note" || !p.Enabled {
			t.Fatalf("notes-only PATCH: %+v", p)
		}
		after := g.enabledEvents(g.a, g.peerBonA, start)
		if len(after) != 2 {
			t.Fatalf("enabled_changed events after an idempotent and a notes-only PATCH: %d, want 2", len(after))
		}
		g.wantEnabledEvent(after[0], g.a.admin, g.peerBonA, true, false, pauseNote)
		g.wantEnabledEvent(after[1], g.a.admin, g.peerBonA, false, true, resumeNote)

		// Two concurrent PATCHes making the same change, without a note:
		// the row lock serialises them and only the real change is
		// recorded.
		for _, want := range []bool{false, true} {
			var wg sync.WaitGroup
			for range 2 {
				wg.Add(1)
				go func() {
					defer wg.Done()
					if st := g.api(g.a, http.MethodPatch, "/admin/federation/peers/"+g.peerBonA.String(), map[string]any{"enabled": want}, nil); st != 200 {
						t.Errorf("concurrent PATCH enabled=%v: %d", want, st)
					}
				}()
			}
			wg.Wait()
		}
		final := g.enabledEvents(g.a, g.peerBonA, start)
		if len(final) != 4 {
			t.Fatalf("enabled_changed events after two concurrent pairs: %d %+v, want 4", len(final), final)
		}
		g.wantEnabledEvent(final[2], g.a.admin, g.peerBonA, true, false, "")
		g.wantEnabledEvent(final[3], g.a.admin, g.peerBonA, false, true, "")
	})

	t.Run("receiver pause refuses inbound with an audited reason, then requeue applies", func(t *testing.T) {
		g := newModGate(t)
		start := time.Now()
		g.setEnabled(g.b, g.peerAonB, false, "paused by operator: #73 moderation gate")

		post, uri := g.postOnA()
		id := g.shareOnA(post, uri)
		failed := g.waitOutbox(id, "failed by B's refusal", func(r modOutboxRow) bool { return r.Status == "failed" })
		if !strings.Contains(failed.LastError, "HTTP 403") || !strings.Contains(failed.LastError, "non-retryable") {
			t.Fatalf("failed row last_error %q, want a non-retryable HTTP 403", failed.LastError)
		}
		// #73: B's stable reason reaches A's admin-visible row; B's message
		// ("peer disabled") does not.
		if !strings.HasSuffix(failed.LastError, " (reason peer_disabled)") || strings.Contains(failed.LastError, "peer disabled") {
			t.Fatalf("failed row last_error %q, want B's reason peer_disabled and none of its message", failed.LastError)
		}
		if n := g.audits(g.b, "federation.activity.rejected", start, "reason", "peer_disabled"); n < 1 {
			t.Errorf("B wrote no federation.activity.rejected audit with reason peer_disabled")
		}
		if n := g.countRows(g.b, `SELECT count(*) FROM federation_inbox WHERE peer_id = $1 AND received_at >= $2`, g.peerAonB, start); n != 0 {
			t.Errorf("B stored %d inbox row(s) from a paused peer", n)
		}
		if s := g.grantOnB(uri); s != "" {
			t.Errorf("B applied a grant from a paused peer: %q", s)
		}

		g.setEnabled(g.b, g.peerAonB, true, "resumed by operator: #73 moderation gate")
		freshPost, freshURI := g.postOnA()
		fresh := g.shareOnA(freshPost, freshURI)
		g.waitGrantOnB(freshURI, "live")
		g.waitOutbox(fresh, "sent", func(r modOutboxRow) bool { return r.Status == "sent" })
		if r := g.outboxRow(id); r.Status != "failed" {
			t.Fatalf("B's resume changed A's refused row: %+v", r)
		}
		if s := g.grantOnB(uri); s != "" {
			t.Fatalf("B received the refused grant without a requeue: %q", s)
		}
		g.requeue(id)
		g.waitGrantOnB(uri, "live")
		g.waitOutbox(id, "sent", func(r modOutboxRow) bool { return r.Status == "sent" })

		ev := g.enabledEvents(g.b, g.peerAonB, start)
		if len(ev) != 2 {
			t.Fatalf("enabled_changed events on B: %d %+v, want 2", len(ev), ev)
		}
		g.wantEnabledEvent(ev[0], g.b.admin, g.peerAonB, true, false, "paused by operator: #73 moderation gate")
		g.wantEnabledEvent(ev[1], g.b.admin, g.peerAonB, false, true, "resumed by operator: #73 moderation gate")
	})
}
