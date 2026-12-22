// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// #1608, the state of a stored secondary conversation claim (spec v1
// §16.8; migration 00128): which pending claims the dispatcher may take
// now, a claim's own dependency wait bounded from its own receipt, its
// settled outcome, and the wake of exactly one peer's and grant's waits,
// each on the claim's own row and conditional on the state read. The
// claims are stored through the verified write path (StoreSecondaryClaim)
// from deliveries received through PostInbox. Skips without
// AA_DB_PASSWORD, like every handler test.

package inbox_test

import (
	"context"
	"net/http"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/inbox"
)

// twoClaims stores two secondary claims under bob's grant, of two comments
// received under alice's grant: the fixture's comment (claim a, received
// first) and a second one (claim b). It returns their activity ids.
func (fx *claimFx) twoClaims() (a, b string) {
	fx.t.Helper()
	got, err := fx.store(fx.claim(fx.under(fx.grant2)))
	wantClaim(fx.t, "claim a", got, err, inbox.SecondaryClaimStored)
	b = fx.newID()
	second := fx.comment(b, fx.grant1, fx.post)
	fx.receive(second, http.StatusAccepted)
	got, err = fx.store(fx.claim(fx.resigned(second, map[string]any{federation.MemberAudience: fx.grant2})))
	wantClaim(fx.t, "claim b", got, err, inbox.SecondaryClaimStored)
	return fx.id, b
}

// due is the activity ids of the claims the dispatcher may take now, in
// its order, and the listed claims by activity id.
func (fx *claimFx) due(limit int) ([]string, map[string]inbox.PendingConversationClaim) {
	fx.t.Helper()
	cs, err := fx.d.ListDueConversationClaims(context.Background(), limit)
	if err != nil {
		fx.t.Fatal(err)
	}
	ids := []string{}
	byID := map[string]inbox.PendingConversationClaim{}
	for _, c := range cs {
		if c.PeerID != fx.peerID {
			continue // another test's peer
		}
		ids = append(ids, c.ActivityURI)
		byID[c.ActivityURI] = c
	}
	return ids, byID
}

// claimNow is the stored claim of activity under bob's grant, as the
// dispatcher would read it (also when not due).
func (fx *claimFx) claimNow(activity string) inbox.PendingConversationClaim {
	fx.t.Helper()
	var c inbox.PendingConversationClaim
	if err := fx.pool.QueryRow(context.Background(), `SELECT c.inbox_id, c.grant_activity_uri, i.peer_id, i.activity_uri, c.envelope_json,
		        c.received_at, c.dispatch_attempts, c.wait_reason, c.waiting_for, c.updated_at
		 FROM federation_inbox_conversation_claims c JOIN federation_inbox i ON i.id = c.inbox_id
		 WHERE i.activity_uri = $1 AND c.grant_activity_uri = $2`, activity, fx.grant2).
		Scan(&c.InboxID, &c.Grant, &c.PeerID, &c.ActivityURI, &c.Envelope, &c.ReceivedAt, &c.Attempts, &c.WaitReason, &c.WaitingFor, &c.Version); err != nil {
		fx.t.Fatal(err)
	}
	return c
}

type claimState struct {
	status, lastError         string
	reason, waitReason        *string
	attempts                  int32
	processed, lastAttempt    bool
	notBefore, expires, recvd *time.Time
}

func (fx *claimFx) stateOf(activity string) claimState {
	fx.t.Helper()
	var s claimState
	if err := fx.pool.QueryRow(context.Background(), `SELECT c.status, c.last_error, c.reject_reason, c.wait_reason, c.dispatch_attempts,
		        c.processed_at IS NOT NULL, c.last_attempt_at IS NOT NULL, c.wait_not_before, c.wait_expires_at, c.received_at
		 FROM federation_inbox_conversation_claims c JOIN federation_inbox i ON i.id = c.inbox_id
		 WHERE i.activity_uri = $1 AND c.grant_activity_uri = $2`, activity, fx.grant2).
		Scan(&s.status, &s.lastError, &s.reason, &s.waitReason, &s.attempts, &s.processed, &s.lastAttempt, &s.notBefore, &s.expires, &s.recvd); err != nil {
		fx.t.Fatal(err)
	}
	return s
}

// primaries is both stored activities' inbox rows and any primary wait,
// as comparable text.
func (fx *claimFx) primaries(a, b string) string {
	fx.t.Helper()
	var s string
	if err := fx.pool.QueryRow(context.Background(), `SELECT string_agg(i::text, ',' ORDER BY i.activity_uri) || '|' ||
		        COALESCE((SELECT string_agg(w::text, ',') FROM federation_conversation_waits w JOIN federation_inbox j ON j.id = w.inbox_id
		                   WHERE j.activity_uri IN ($1, $2)), '')
		 FROM federation_inbox i WHERE i.activity_uri IN ($1, $2)`, a, b).Scan(&s); err != nil {
		fx.t.Fatal(err)
	}
	return s
}

func wantWrite(t *testing.T, what string, got inbox.ClaimWriteOutcome, err error, want inbox.ClaimWriteOutcome) {
	t.Helper()
	if err != nil || got != want {
		t.Fatalf("%s: outcome %d, err %v; want %d", what, got, err, want)
	}
}

func sameIDs(got []string, want ...string) bool {
	if len(got) != len(want) {
		return false
	}
	for i := range got {
		if got[i] != want[i] {
			return false
		}
	}
	return true
}

// Readiness: a claim with no wait is due, oldest receipt first, a limit
// takes the oldest; a claim waiting for a dependency is not due until its
// not-before time, a wait whose time has come is due, and a wait past its
// bound is due. Each claim's wait is its own, bounded at 24 hours from its
// own receipt. The primaries' rows and waits never change.
func TestConversationClaimState_ReadinessOfTwoIndependentClaims(t *testing.T) {
	fx := newClaimFx(t)
	a, b := fx.twoClaims()
	before := fx.primaries(a, b)

	if ids, _ := fx.due(100); !sameIDs(ids, a, b) {
		t.Fatalf("due %v; want both, oldest receipt first", ids)
	}
	if ids, _ := fx.due(1); !sameIDs(ids, a) {
		t.Fatalf("due with a limit of 1: %v; want the oldest", ids)
	}

	ctx := context.Background()
	parent := fx.newID()
	got, err := fx.d.RecordConversationClaimWait(ctx, fx.claimNow(a), "awaiting_parent", parent, time.Now().Add(time.Hour))
	wantWrite(t, "a waits an hour for its parent", got, err, inbox.ClaimWritten)
	sa := fx.stateOf(a)
	if sa.waitReason == nil || *sa.waitReason != "awaiting_parent" || !sa.expires.Equal(sa.recvd.Add(24*time.Hour)) ||
		sa.notBefore.After(*sa.expires) || sa.status != "pending" || sa.attempts != 0 {
		t.Fatalf("a's wait: %+v (received %v, not before %v, expires %v)", sa, sa.recvd, sa.notBefore, sa.expires)
	}
	if ids, _ := fx.due(100); !sameIDs(ids, b) {
		t.Fatalf("due %v; want b only while a waits", ids)
	}
	got, err = fx.d.RecordConversationClaimWait(ctx, fx.claimNow(b), "awaiting_post", fx.grant2, time.Now().Add(-time.Second))
	wantWrite(t, "b waits, its time already come", got, err, inbox.ClaimWritten)
	if ids, _ := fx.due(100); !sameIDs(ids, b) {
		t.Fatalf("due %v; want b, whose wait is due", ids)
	}
	got, err = fx.d.RecordConversationClaimWait(ctx, fx.claimNow(b), "awaiting_post", fx.grant2, time.Now().Add(48*time.Hour))
	wantWrite(t, "b waits beyond its bound", got, err, inbox.ClaimWritten)
	if sb := fx.stateOf(b); !sb.notBefore.Equal(*sb.expires) || !sb.expires.Equal(sb.recvd.Add(24*time.Hour)) {
		t.Fatalf("b's wait is not clamped to its own bound: not before %v, expires %v, received %v", sb.notBefore, sb.expires, sb.recvd)
	}
	if ids, _ := fx.due(100); len(ids) != 0 {
		t.Fatalf("due %v; want none while both wait", ids)
	}

	// a's wait past its bound (its receipt 25 hours ago): due.
	fx.exec(`UPDATE federation_inbox_conversation_claims c SET received_at = now() - interval '25 hours',
		  wait_not_before = now() - interval '2 hours', wait_expires_at = now() - interval '1 hour'
		 FROM federation_inbox i WHERE i.id = c.inbox_id AND i.activity_uri = $1 AND c.grant_activity_uri = $2`, a, fx.grant2)
	if ids, _ := fx.due(100); !sameIDs(ids, a) {
		t.Fatalf("due %v; want a, past its bound", ids)
	}
	if after := fx.primaries(a, b); after != before {
		t.Fatalf("a primary changed:\nbefore %s\nafter  %s", before, after)
	}
}

// A wake brings forward only a pending wait of exactly that peer and that
// grant that waits for that dependency and is not past its bound.
func TestConversationClaimState_WakeIsExactlyScoped(t *testing.T) {
	fx := newClaimFx(t)
	a, b := fx.twoClaims()
	before := fx.primaries(a, b)
	ctx := context.Background()
	parent := fx.newID()
	for _, id := range []string{a, b} {
		got, err := fx.d.RecordConversationClaimWait(ctx, fx.claimNow(id), "awaiting_parent", parent, time.Now().Add(time.Hour))
		wantWrite(t, "wait "+id, got, err, inbox.ClaimWritten)
	}
	// b's wait is past its bound: never woken.
	fx.exec(`UPDATE federation_inbox_conversation_claims c SET received_at = now() - interval '25 hours',
		  wait_not_before = now() - interval '2 hours', wait_expires_at = now() - interval '1 hour'
		 FROM federation_inbox i WHERE i.id = c.inbox_id AND i.activity_uri = $1 AND c.grant_activity_uri = $2`, b, fx.grant2)
	for _, tc := range []struct {
		what         string
		otherPeer    bool
		grant, dep   string
		wantAffected int64
	}{
		{"another grant", false, fx.grant1, parent, 0},
		{"another dependency", false, fx.grant2, fx.newID(), 0},
		{"another peer", true, fx.grant2, parent, 0},
		{"exactly the peer, grant and dependency", false, fx.grant2, parent, 1},
		{"again, now due", false, fx.grant2, parent, 0},
	} {
		peer := fx.peerID
		if tc.otherPeer {
			peer = fx.otherPeer()
		}
		n, err := fx.d.WakeConversationClaims(ctx, peer, tc.grant, tc.dep)
		if err != nil || n != tc.wantAffected {
			t.Fatalf("wake %s: %d woken, err %v; want %d", tc.what, n, err, tc.wantAffected)
		}
	}
	if ids, _ := fx.due(100); !sameIDs(ids, b, a) {
		t.Fatalf("due %v; want b (past its bound, oldest receipt) and a (woken)", ids)
	}
	if s := fx.stateOf(a); s.waitReason == nil || s.status != "pending" {
		t.Fatalf("a woken lost its wait: %+v", s)
	}
	if after := fx.primaries(a, b); after != before {
		t.Fatal("a wake changed a primary")
	}
}

// A settled claim keeps its outcome: a later settlement or wait read at
// the earlier version changes nothing. A writer holding a read older than a
// change (here a wake) changes nothing either, and a fresh read settles
// it. Two writers settling the same read settle it once. Each outcome is
// recorded as asked, its wait cleared, its attempt counted.
func TestConversationClaimState_SettledOnceAndStaleWritersChangeNothing(t *testing.T) {
	fx := newClaimFx(t)
	a, b := fx.twoClaims()
	before := fx.primaries(a, b)
	ctx := context.Background()

	ra := fx.claimNow(a)
	got, err := fx.d.RecordConversationClaimWait(ctx, ra, "awaiting_parent", fx.newID(), time.Now().Add(time.Hour))
	wantWrite(t, "a waits", got, err, inbox.ClaimWritten)
	got, err = fx.d.SettleConversationClaim(ctx, ra, inbox.ClaimProcessed, "", "")
	wantWrite(t, "a settled from the read before its wait", got, err, inbox.ClaimChanged)
	ra = fx.claimNow(a)
	got, err = fx.d.SettleConversationClaim(ctx, ra, inbox.ClaimProcessed, "", "")
	wantWrite(t, "a settled processed", got, err, inbox.ClaimWritten)
	sa := fx.stateOf(a)
	if sa.status != "processed" || !sa.processed || sa.attempts != 1 || !sa.lastAttempt || sa.waitReason != nil || sa.notBefore != nil || sa.reason != nil {
		t.Fatalf("a processed: %+v", sa)
	}
	for _, w := range []struct {
		what string
		do   func() (inbox.ClaimWriteOutcome, error)
	}{
		{"processed again", func() (inbox.ClaimWriteOutcome, error) {
			return fx.d.SettleConversationClaim(ctx, ra, inbox.ClaimProcessed, "", "")
		}},
		{"rejected", func() (inbox.ClaimWriteOutcome, error) {
			return fx.d.SettleConversationClaim(ctx, ra, inbox.ClaimRejected, federation.InboxStatusConversationInvalid, "late")
		}},
		{"a wait", func() (inbox.ClaimWriteOutcome, error) {
			return fx.d.RecordConversationClaimWait(ctx, ra, "awaiting_parent", fx.newID(), time.Now())
		}},
		{"settled from a fresh read", func() (inbox.ClaimWriteOutcome, error) {
			return fx.d.SettleConversationClaim(ctx, fx.claimNow(a), inbox.ClaimFailed, "", "late")
		}},
	} {
		got, err := w.do()
		wantWrite(t, "a settled, then "+w.what, got, err, inbox.ClaimAlreadySettled)
	}
	if s := fx.stateOf(a); s.status != "processed" || s.attempts != 1 || s.lastError != "" {
		t.Fatalf("a settled outcome changed: %+v", s)
	}

	// b: two writers settle the same read, at once: one settles it.
	rb := fx.claimNow(b)
	var wg sync.WaitGroup
	outcomes := make([]inbox.ClaimWriteOutcome, 2)
	errs := make([]error, 2)
	start := make(chan struct{})
	for i, st := range []inbox.ClaimStatus{inbox.ClaimRejected, inbox.ClaimFailed} {
		wg.Add(1)
		go func(i int, st inbox.ClaimStatus) {
			defer wg.Done()
			<-start
			reason := federation.InboxStatus("")
			if st == inbox.ClaimRejected {
				reason = federation.InboxStatusConversationInvalid
			}
			outcomes[i], errs[i] = fx.d.SettleConversationClaim(ctx, rb, st, reason, string(st))
		}(i, st)
	}
	close(start)
	wg.Wait()
	written := 0
	for i := range outcomes {
		if errs[i] != nil {
			t.Fatalf("writer %d: %v", i, errs[i])
		}
		switch outcomes[i] {
		case inbox.ClaimWritten:
			written++
		case inbox.ClaimAlreadySettled:
		default:
			t.Fatalf("writer %d: outcome %d", i, outcomes[i])
		}
	}
	sb := fx.stateOf(b)
	if written != 1 || sb.attempts != 1 || (sb.status != "rejected" && sb.status != "failed") || sb.lastError != sb.status ||
		(sb.status == "rejected") != (sb.reason != nil && *sb.reason == string(federation.InboxStatusConversationInvalid)) || sb.processed {
		t.Fatalf("b settled by %d writers: %+v", written, sb)
	}
	if after := fx.primaries(a, b); after != before {
		t.Fatal("settling a claim changed a primary")
	}
}

// Malformed requests write nothing, and a claim that is gone (its receipt
// removed) says so.
func TestConversationClaimState_InvalidRequestsAndGoneClaim(t *testing.T) {
	fx := newClaimFx(t)
	a, _ := fx.twoClaims()
	ctx := context.Background()
	r := fx.claimNow(a)
	if _, err := fx.d.SettleConversationClaim(ctx, r, inbox.ClaimRejected, "", "x"); err == nil {
		t.Fatal("a rejection without its reason was accepted")
	}
	if _, err := fx.d.SettleConversationClaim(ctx, r, inbox.ClaimProcessed, federation.InboxStatusConversationInvalid, ""); err == nil {
		t.Fatal("a processed claim with a reject reason was accepted")
	}
	if _, err := fx.d.SettleConversationClaim(ctx, r, "pending", "", ""); err == nil {
		t.Fatal("pending is not a settled outcome")
	}
	if _, err := fx.d.RecordConversationClaimWait(ctx, r, "awaiting_other", fx.newID(), time.Now()); err == nil {
		t.Fatal("an unknown wait reason was accepted")
	}
	if s := fx.stateOf(a); s.status != "pending" || s.attempts != 0 || s.waitReason != nil || s.notBefore != nil {
		t.Fatalf("a refused request changed the claim: %+v", s)
	}
	fx.exec(`DELETE FROM federation_inbox_conversation_receipts r USING federation_inbox i
		 WHERE r.inbox_id = i.id AND i.activity_uri = $1 AND r.grant_activity_uri = $2`, a, fx.grant2)
	got, err := fx.d.SettleConversationClaim(ctx, r, inbox.ClaimProcessed, "", "")
	wantWrite(t, "a claim whose receipt is gone", got, err, inbox.ClaimGone)
}

// #1608 (00129): a stored sealed claim is opened again at dispatch for the
// account its own envelope names and applied only when that is the account
// its receipt names and its digest is the stored comment's logical
// identity; otherwise it is refused and applies nothing.
func TestConversationClaimState_SealedClaimCheckedAgainstItsReceipt(t *testing.T) {
	fx := newNamedFx(t)
	ctx := context.Background()
	for _, k := range []struct {
		name, sql string
	}{
		{"a receipt naming another account", `UPDATE federation_inbox_conversation_receipts r SET recipient_user_ref = $3
			 FROM federation_inbox i WHERE i.id = r.inbox_id AND i.activity_uri = $1 AND r.grant_activity_uri = $2`},
		{"a receipt with another digest", `UPDATE federation_inbox_conversation_receipts r SET logical_digest = repeat('0', 64)
			 FROM federation_inbox i WHERE i.id = r.inbox_id AND i.activity_uri = $1 AND r.grant_activity_uri = $2 AND $3::bigint IS NOT NULL`},
	} {
		c := fx.newID()
		fx.receive(fx.sealedComment(c, fx.ga, "Checked.", fx.a, nil), http.StatusAccepted)
		fx.mustDispatch(c, inbox.OutcomeProcessed)
		fx.receive(fx.sealedComment(c, fx.gb, "Checked.", fx.b, nil), http.StatusOK)
		if _, err := fx.pool.Exec(ctx, k.sql, c, fx.gb, fx.a.ref); err != nil {
			t.Fatalf("%s: %v", k.name, err)
		}
		fx.runClaims()
		if status, _, _ := fx.claim(c, fx.gb); status != "rejected" {
			t.Fatalf("%s: the claim is %q", k.name, status)
		}
		if r := fx.readAs(fx.b.ref, fx.recordOf(fx.gb)); slices.Contains(r.comments, c) {
			t.Fatalf("%s: b reads the comment", k.name)
		}
	}
}
