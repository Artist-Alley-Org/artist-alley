// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// #1608, the dispatch of stored secondary conversation claims through the
// ordinary RunOnce (spec v1 §16.8 Repeated id; migration 00128): claims
// stored by the verified write path from deliveries received through
// PostInbox, applied by the production receiver (receivedposts) under
// their own exact grant, with their own wait, outcome and attempts.
// Skips without AA_DB_PASSWORD, like every handler test.

package inbox_test

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/inbox"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/receivedposts"
)

// associations is the grants the received comment activity is associated
// under (each with its own received post), sorted.
func (fx *claimFx) associations(activity string) []string {
	fx.t.Helper()
	rows, err := fx.pool.Query(context.Background(), `SELECT a.grant_activity_uri FROM federation_received_comment_associations a
		 JOIN federation_received_post_comments c ON c.id = a.comment_id
		 JOIN federation_received_posts rp ON rp.id = a.received_post_id AND rp.grant_activity_uri = a.grant_activity_uri
		 WHERE c.peer_id = $1 AND c.activity_uri = $2 ORDER BY a.grant_activity_uri`, fx.peerID, activity)
	if err != nil {
		fx.t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var g string
		if err := rows.Scan(&g); err != nil {
			fx.t.Fatal(err)
		}
		out = append(out, g)
	}
	return out
}

func (fx *claimFx) runOnce() (processed, rejected, failed int) {
	return fx.d.RunOnce(context.Background())
}

// parked marks activity's stored row rejected, so no primary row of it is
// dispatched: what the claim does is its own.
func (fx *claimFx) parked(activity string) {
	fx.t.Helper()
	fx.exec(`UPDATE federation_inbox SET status = 'rejected', reject_reason = 'conversation_invalid' WHERE peer_id = $1 AND activity_uri = $2`, fx.peerID, activity)
}

func (fx *claimFx) statusOf(activity string) string {
	fx.t.Helper()
	var s string
	if err := fx.pool.QueryRow(context.Background(), `SELECT status FROM federation_inbox WHERE peer_id = $1 AND activity_uri = $2`, fx.peerID, activity).Scan(&s); err != nil {
		fx.t.Fatal(err)
	}
	return s
}

// reply is a comment of the fixture's post under grant replying to parent.
func (fx *claimFx) reply(id, grant, parent string) []byte {
	return fx.resigned(fx.comment(id, grant, fx.post), map[string]any{federation.MemberInReplyTo: parent})
}

// storeUnder stores env's activity again under grant as a claim.
func (fx *claimFx) storeUnder(env []byte, grant string) {
	fx.t.Helper()
	got, err := fx.store(fx.claim(fx.resigned(env, map[string]any{federation.MemberAudience: grant})))
	wantClaim(fx.t, "claim", got, err, inbox.SecondaryClaimStored)
}

func wantRejected(t *testing.T, what string, s claimState, reason federation.InboxStatus) {
	t.Helper()
	if s.status != "rejected" || s.reason == nil || *s.reason != string(reason) || s.waitReason != nil || s.attempts != 1 {
		t.Fatalf("%s: %+v; want rejected %s after one attempt", what, s, reason)
	}
}

// A due claim is dispatched by RunOnce with no primary work at all: its
// stored activity's row is not dispatchable, yet the claim is applied under
// exactly its own grant (one association, bob's), processed after one
// attempt, and that row is untouched. A second pass does nothing.
func TestClaimRuntime_AppliesUnderItsOwnGrantWithoutItsPrimary(t *testing.T) {
	fx := newClaimFx(t)
	got, err := fx.store(fx.claim(fx.under(fx.grant2)))
	wantClaim(t, "claim", got, err, inbox.SecondaryClaimStored)
	fx.parked(fx.id)
	row, receipt := fx.primary()
	if p, r, f := fx.runOnce(); p != 1 || r != 0 || f != 0 {
		t.Fatalf("RunOnce: %d processed, %d rejected, %d failed; want the claim processed", p, r, f)
	}
	if s := fx.stateOf(fx.id); s.status != "processed" || !s.processed || s.attempts != 1 || s.waitReason != nil {
		t.Fatalf("the claim: %+v", s)
	}
	if g := fx.associations(fx.id); len(g) != 1 || g[0] != fx.grant2 {
		t.Fatalf("associations %v; want bob's grant only", g)
	}
	if r, rc := fx.primary(); r != row || rc != receipt {
		t.Fatal("dispatching the claim changed its stored activity")
	}
	if p, r, f := fx.runOnce(); p+r+f != 0 {
		t.Fatalf("a second pass: %d %d %d", p, r, f)
	}
}

// The stored activity and its claim, dispatched in one pass, each apply
// under their own grant: one logical comment, two associations, the
// primary row processed by its own path and the claim by its own.
func TestClaimRuntime_PrimaryAndClaimEachTheirOwnGrant(t *testing.T) {
	fx := newClaimFx(t)
	got, err := fx.store(fx.claim(fx.under(fx.grant2)))
	wantClaim(t, "claim", got, err, inbox.SecondaryClaimStored)
	if p, _, _ := fx.runOnce(); p != 2 {
		t.Fatalf("RunOnce processed %d; want the stored activity and its claim", p)
	}
	if st := fx.statusOf(fx.id); st != "processed" {
		t.Fatalf("the stored activity: %s", st)
	}
	if s := fx.stateOf(fx.id); s.status != "processed" || s.attempts != 1 {
		t.Fatalf("the claim: %+v", s)
	}
	if g := fx.associations(fx.id); len(g) != 2 {
		t.Fatalf("associations %v; want both grants", g)
	}
	var roots int
	if err := fx.pool.QueryRow(context.Background(), `SELECT count(*) FROM federation_received_post_comments WHERE peer_id = $1 AND activity_uri = $2`,
		fx.peerID, fx.id).Scan(&roots); err != nil || roots != 1 {
		t.Fatalf("%d logical comments (%v)", roots, err)
	}
}

// A claim the receiver refuses (its grant ended), one under a peer whose
// stored negotiation lost the profile, and one whose stored evidence
// disagrees with its receipt are each rejected after one attempt with
// their reason, apply nothing, and leave their stored activity as it was.
func TestClaimRuntime_RefusalsApplyNothing(t *testing.T) {
	t.Run("the claim's grant ended", func(t *testing.T) {
		fx := newClaimFx(t)
		got, err := fx.store(fx.claim(fx.under(fx.grant2)))
		wantClaim(t, "claim", got, err, inbox.SecondaryClaimStored)
		fx.parked(fx.id)
		fx.exec(`UPDATE federation_inbound_grants SET state = 'ended', end_reason = 'revoked', ended_at = now() WHERE peer_id = $1 AND grant_activity_uri = $2`, fx.peerID, fx.grant2)
		fx.runOnce()
		wantRejected(t, "under an ended grant", fx.stateOf(fx.id), federation.InboxStatusAudienceRefused)
		if g := fx.associations(fx.id); len(g) != 0 {
			t.Fatalf("associations %v", g)
		}
	})
	t.Run("the peer's negotiation lost the profile", func(t *testing.T) {
		fx := newClaimFx(t)
		got, err := fx.store(fx.claim(fx.under(fx.grant2)))
		wantClaim(t, "claim", got, err, inbox.SecondaryClaimStored)
		fx.parked(fx.id)
		fx.setCaps([]string{federation.ProfileShareLifecycle1})
		fx.runOnce()
		wantRejected(t, "without conversation-1", fx.stateOf(fx.id), federation.InboxStatusProfileNotNegotiated)
		if g := fx.associations(fx.id); len(g) != 0 {
			t.Fatalf("associations %v", g)
		}
	})
	t.Run("the receipt disagrees with the stored claim", func(t *testing.T) {
		fx := newClaimFx(t)
		got, err := fx.store(fx.claim(fx.under(fx.grant2)))
		wantClaim(t, "claim", got, err, inbox.SecondaryClaimStored)
		fx.parked(fx.id)
		fx.exec(`UPDATE federation_inbox_conversation_receipts r SET logical_digest = repeat('0', 64) FROM federation_inbox i
			 WHERE r.inbox_id = i.id AND i.activity_uri = $1 AND r.grant_activity_uri = $2`, fx.id, fx.grant2)
		row, _ := fx.primary()
		fx.runOnce()
		wantRejected(t, "inconsistent evidence", fx.stateOf(fx.id), federation.InboxStatusConversationInvalid)
		if g := fx.associations(fx.id); len(g) != 0 {
			t.Fatalf("associations %v", g)
		}
		if r, _ := fx.primary(); r != row {
			t.Fatal("the stored activity changed")
		}
	})
}

// A reply's claim waits for its parent under exactly its own grant, bounded
// from its own receipt. The parent applied under alice's grant wakes the
// stored reply waiting under alice's grant, not the claim under bob's; the
// parent's own claim under bob's grant wakes it, and it applies. A claim
// whose wait passes its bound unresolved is refused, while its stored
// activity, received later, still waits within its own bound.
func TestClaimRuntime_WaitsWakesAndTimesOutUnderItsOwnGrant(t *testing.T) {
	fx := newClaimFx(t)
	fx.parked(fx.id)
	parent, reply := fx.newID(), fx.newID()
	r1 := fx.reply(reply, fx.grant1, parent)
	fx.receive(r1, http.StatusAccepted)
	fx.storeUnder(r1, fx.grant2)
	fx.runOnce()
	s := fx.stateOf(reply)
	if s.status != "pending" || s.waitReason == nil || *s.waitReason != "awaiting_parent" || s.attempts != 0 ||
		!s.expires.Equal(s.recvd.Add(inbox.ConversationWaitBound)) || s.notBefore.After(*s.expires) {
		t.Fatalf("the reply's claim: %+v", s)
	}
	if ids, _ := fx.due(100); len(ids) != 0 {
		t.Fatalf("due %v while the reply's claim waits", ids)
	}

	p1 := fx.comment(parent, fx.grant1, fx.post)
	fx.receive(p1, http.StatusAccepted)
	fx.runOnce() // the parent applies under alice's grant
	if st := fx.statusOf(parent); st != "processed" {
		t.Fatalf("the parent: %s", st)
	}
	if ids, _ := fx.due(100); len(ids) != 0 {
		t.Fatalf("due %v: the parent under alice's grant woke a claim under bob's", ids)
	}

	fx.storeUnder(p1, fx.grant2)
	fx.runOnce() // the parent's claim applies under bob's grant and wakes the reply's
	if s := fx.stateOf(parent); s.status != "processed" {
		t.Fatalf("the parent's claim: %+v", s)
	}
	if ids, _ := fx.due(100); len(ids) != 1 || ids[0] != reply {
		t.Fatalf("due %v; want the reply's claim, woken", ids)
	}
	fx.runOnce()
	if s := fx.stateOf(reply); s.status != "processed" || s.attempts != 1 {
		t.Fatalf("the reply's claim: %+v", s)
	}
	if g := fx.associations(reply); len(g) != 2 {
		t.Fatalf("the reply's associations %v; want both grants", g)
	}

	// Past its own bound, unresolved: refused; its stored activity waits on.
	orphanParent, orphan := fx.newID(), fx.newID()
	o1 := fx.reply(orphan, fx.grant1, orphanParent)
	fx.receive(o1, http.StatusAccepted)
	fx.storeUnder(o1, fx.grant2)
	fx.runOnce()
	fx.exec(`UPDATE federation_inbox_conversation_claims c SET received_at = now() - interval '25 hours',
		  wait_not_before = now() - interval '2 hours', wait_expires_at = now() - interval '1 hour'
		 FROM federation_inbox i WHERE i.id = c.inbox_id AND i.activity_uri = $1 AND c.grant_activity_uri = $2`, orphan, fx.grant2)
	fx.runOnce()
	s = fx.stateOf(orphan)
	if s.status != "rejected" || s.reason == nil || *s.reason != string(federation.InboxStatusConversationInvalid) || s.waitReason != nil {
		t.Fatalf("the orphan's claim past its bound: %+v", s)
	}
	if st := fx.statusOf(orphan); st != "pending" {
		t.Fatalf("the orphan's stored activity: %s; want it still waiting within its own bound", st)
	}
}

// failingReceiver is the production receiver whose comment apply fails
// transiently: the normal RunOnce, claim read and checks still run.
type failingReceiver struct{ receivedposts.Service }

func (failingReceiver) ApplyComment(context.Context, uuid.UUID, *federation.Envelope) (inbox.ConversationDecision, error) {
	return inbox.ConversationDecision{}, errors.New("database unavailable")
}

// A transient failure counts an attempt and leaves the claim pending, until
// MaxAttempts (5 here) fails it. An apply that happened but was never
// recorded (a restart in between) is applied again idempotently and then
// recorded once.
func TestClaimRuntime_TransientFailuresAndARestartBeforeTheRecord(t *testing.T) {
	fx := newClaimFx(t)
	got, err := fx.store(fx.claim(fx.under(fx.grant2)))
	wantClaim(t, "claim", got, err, inbox.SecondaryClaimStored)
	fx.parked(fx.id)
	fx.d.SetConversationReceiver(failingReceiver{fx.svc})
	t.Cleanup(func() { fx.d.SetConversationReceiver(fx.svc) })
	for i := 1; i <= 4; i++ {
		if _, _, f := fx.runOnce(); f != 1 {
			t.Fatalf("pass %d: %d failed", i, f)
		}
		if s := fx.stateOf(fx.id); s.status != "pending" || s.attempts != int32(i) || s.lastError == "" || !s.lastAttempt {
			t.Fatalf("pass %d: %+v", i, s)
		}
	}
	fx.runOnce()
	if s := fx.stateOf(fx.id); s.status != "failed" || s.attempts != 5 || s.processed {
		t.Fatalf("after MaxAttempts: %+v", s)
	}
	if g := fx.associations(fx.id); len(g) != 0 {
		t.Fatalf("associations %v", g)
	}

	// A restart between the apply and its record.
	fx.d.SetConversationReceiver(fx.svc)
	fx2 := newClaimFx(t)
	env := fx2.under(fx2.grant2)
	got, err = fx2.store(fx2.claim(env))
	wantClaim(t, "claim", got, err, inbox.SecondaryClaimStored)
	fx2.parked(fx2.id)
	parsed, err := federation.Unmarshal(env)
	if err != nil {
		t.Fatal(err)
	}
	if dec, err := fx2.svc.ApplyComment(context.Background(), fx2.peerID, parsed); err != nil || !dec.Applied {
		t.Fatalf("the apply before the restart: %+v %v", dec, err)
	}
	fx2.runOnce()
	if s := fx2.stateOf(fx2.id); s.status != "processed" || s.attempts != 1 {
		t.Fatalf("after the restart: %+v", s)
	}
	if g := fx2.associations(fx2.id); len(g) != 1 || g[0] != fx2.grant2 {
		t.Fatalf("associations %v; want bob's grant once", g)
	}
}

// Two dispatchers passing at once dispatch the claim once: one holds its
// lock and records processed, the other leaves it; the outcome is never
// overwritten, and a writer holding the read from before cannot change it.
func TestClaimRuntime_ParallelPassesDispatchOnce(t *testing.T) {
	fx := newClaimFx(t)
	got, err := fx.store(fx.claim(fx.under(fx.grant2)))
	wantClaim(t, "claim", got, err, inbox.SecondaryClaimStored)
	fx.parked(fx.id)
	stale := fx.claimNow(fx.id)
	var wg sync.WaitGroup
	processed := make([]int, 2)
	start := make(chan struct{})
	for i := range processed {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			processed[i], _, _ = fx.runOnce()
		}(i)
	}
	close(start)
	wg.Wait()
	if processed[0]+processed[1] != 1 {
		t.Fatalf("processed %v; want the claim once", processed)
	}
	if s := fx.stateOf(fx.id); s.status != "processed" || s.attempts != 1 {
		t.Fatalf("the claim: %+v", s)
	}
	if out, err := fx.d.SettleConversationClaim(context.Background(), stale, inbox.ClaimFailed, "", "stale"); err != nil || out != inbox.ClaimAlreadySettled {
		t.Fatalf("a stale writer: %d %v", out, err)
	}
	if s := fx.stateOf(fx.id); s.status != "processed" || s.attempts != 1 {
		t.Fatalf("after a stale writer: %+v", s)
	}
	if g := fx.associations(fx.id); len(g) != 1 {
		t.Fatalf("associations %v", g)
	}
}

// primaryWait is the stored activity's own wait: its grant, what it waits
// for and its not-before time; ok false when there is none.
func (fx *claimFx) primaryWait(activity string) (grant, waitingFor string, notBefore time.Time, ok bool) {
	fx.t.Helper()
	err := fx.pool.QueryRow(context.Background(), `SELECT w.grant_activity_uri, w.waiting_for, w.not_before
		 FROM federation_conversation_waits w JOIN federation_inbox i ON i.id = w.inbox_id WHERE i.peer_id = $1 AND i.activity_uri = $2`,
		fx.peerID, activity).Scan(&grant, &waitingFor, &notBefore)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", "", time.Time{}, false
	}
	if err != nil {
		fx.t.Fatal(err)
	}
	return grant, waitingFor, notBefore, true
}

// A claim applied under bob's grant wakes what waits for it under exactly
// this peer and bob's grant, in both stores: a stored reply delivered under
// bob's grant and another reply's claim under bob's grant. The same peer's
// stored reply under alice's grant, waiting for the same parent, keeps its
// own not-before time and stays waiting.
func TestClaimRuntime_DependencyWakeIsExactlyScoped(t *testing.T) {
	fx := newClaimFx(t)
	fx.parked(fx.id)
	parent := fx.newID()
	underAlice, underBob := fx.newID(), fx.newID()
	r1 := fx.reply(underAlice, fx.grant1, parent) // stored under alice's grant; its claim under bob's
	fx.receive(r1, http.StatusAccepted)
	fx.storeUnder(r1, fx.grant2)
	fx.receive(fx.reply(underBob, fx.grant2, parent), http.StatusAccepted) // stored under bob's grant
	// The parent: stored under alice's grant but not applied there in this
	// test (its row pending behind a wait of its own an hour out, so it is
	// neither applied nor refused), its claim under bob's grant.
	p1 := fx.comment(parent, fx.grant1, fx.post)
	fx.receive(p1, http.StatusAccepted)
	fx.exec(`INSERT INTO federation_conversation_waits (inbox_id, peer_id, reason, waiting_for, grant_activity_uri, not_before, expires_at)
		 SELECT id, peer_id, 'awaiting_parent', $3, $4, now() + interval '1 hour', now() + interval '2 hours'
		 FROM federation_inbox WHERE peer_id = $1 AND activity_uri = $2`, fx.peerID, parent, fx.newID(), fx.grant1)

	fx.runOnce() // every reply waits for the parent
	gA, wA, nbA, okA := fx.primaryWait(underAlice)
	gB, wB, nbB, okB := fx.primaryWait(underBob)
	if !okA || gA != fx.grant1 || wA != parent || !nbA.After(time.Now()) ||
		!okB || gB != fx.grant2 || wB != parent || !nbB.After(time.Now()) {
		t.Fatalf("stored waits: alice's %v %s %s %v; bob's %v %s %s %v", okA, gA, wA, nbA, okB, gB, wB, nbB)
	}
	if s := fx.stateOf(underAlice); s.waitReason == nil || *s.waitReason != "awaiting_parent" || !s.notBefore.After(time.Now()) {
		t.Fatalf("the reply's claim: %+v", s)
	}

	fx.storeUnder(p1, fx.grant2)
	fx.runOnce() // the parent's claim applies under bob's grant
	if s := fx.stateOf(parent); s.status != "processed" {
		t.Fatalf("the parent's claim: %+v", s)
	}
	if _, _, nb, ok := fx.primaryWait(underBob); !ok || nb.After(time.Now()) {
		t.Fatalf("the stored reply under bob's grant was not woken: %v %v", ok, nb)
	}
	if ids, _ := fx.due(100); len(ids) != 1 || ids[0] != underAlice {
		t.Fatalf("due claims %v; want the reply's claim under bob's grant, woken", ids)
	}
	if g, w, nb, ok := fx.primaryWait(underAlice); !ok || g != fx.grant1 || w != parent || !nb.Equal(nbA) {
		t.Fatalf("the stored reply under alice's grant changed: %v %s %s %v (was %v)", ok, g, w, nb, nbA)
	}

	fx.runOnce() // both woken replies apply under bob's grant
	if st := fx.statusOf(underBob); st != "processed" {
		t.Fatalf("the stored reply under bob's grant: %s", st)
	}
	if s := fx.stateOf(underAlice); s.status != "processed" {
		t.Fatalf("the reply's claim: %+v", s)
	}
	if g, _, nb, ok := fx.primaryWait(underAlice); !ok || g != fx.grant1 || !nb.Equal(nbA) || fx.statusOf(underAlice) != "pending" {
		t.Fatalf("the stored reply under alice's grant: wait %v %v, status %s", ok, nb, fx.statusOf(underAlice))
	}
}
