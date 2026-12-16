// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// #1608, the pending bound on dependent conversation work at PostInbox
// (conversation_pending.go; spec v1 §16.8 Answers at receipt): a new
// dependent delivery of a peer at its bound is answered 429 with
// Retry-After and stores nothing, while replays, conflicts, refusals,
// bootstrap aa:Shares and ordinary v1 work keep their answers, and
// capacity returns as the dispatcher settles the peer's work. Skips without
// AA_DB_PASSWORD, like every handler test.

package inbox_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/inbox"
)

// wantPendingBound wants rr to be the pending bound's answer.
func wantPendingBound(t *testing.T, what string, rr *httptest.ResponseRecorder) {
	t.Helper()
	if rr.Code != http.StatusTooManyRequests || rr.Header().Get("Retry-After") != "60" {
		t.Fatalf("%s: %d (Retry-After %q) %s; want 429 with Retry-After 60", what, rr.Code, rr.Header().Get("Retry-After"), rr.Body.String())
	}
}

func wantCode(t *testing.T, what string, rr *httptest.ResponseRecorder, code int) {
	t.Helper()
	if rr.Code != code {
		t.Fatalf("%s: %d %s; want %d", what, rr.Code, rr.Body.String(), code)
	}
}

// A peer's dependent conversation deliveries pending at PostInbox: its
// stored comment (applied grant), a comment under an eligible pending
// aa:Share, and one more fill a bound of three. Then:
//   - a new comment is 429 with Retry-After 60 and stores nothing, as is a
//     second grant's claim of the stored comment (no receipt, no claim);
//   - the stored comment's exact replay is 200, other content under its id
//     is 400 conversation_invalid, and a comment under a grant that names
//     no admitted aa:Share is 422: the bound replaces no other answer;
//   - a bootstrap aa:Share of another post and an ordinary v1 Like of a
//     local post are 202;
//   - once RunOnce settles the peer's work, the refused comment and the
//     claim are stored on the sender's retry.
func TestPendingBound_PostInboxAtTheBound(t *testing.T) {
	fx := newClaimFx(t)
	fx.handler.SetConversationPendingBound(3)
	pending := fx.extraGrant("pending")
	wantCode(t, "a comment under a pending share", fx.postSingle(fx.comment(fx.newID(), pending, fx.post)), http.StatusAccepted)
	wantCode(t, "a second comment", fx.postSingle(fx.comment(fx.newID(), fx.grant1, fx.post)), http.StatusAccepted)

	over := fx.comment(fx.newID(), fx.grant1, fx.post)
	overID := activityIDOf(t, over)
	wantPendingBound(t, "a new comment at the bound", fx.postSingle(over))
	if n := fx.countRows(overID); n != 0 {
		t.Fatalf("the refused comment stored %d rows", n)
	}
	second := fx.under(fx.grant2)
	wantPendingBound(t, "a second grant's claim at the bound", fx.postSingle(second))
	if r, c := fx.countsOf(fx.id); r != 1 || c != 0 {
		t.Fatalf("the refused claim: %d receipts, %d claims", r, c)
	}

	wantCode(t, "the exact replay", fx.postSingle(fx.first), http.StatusOK)
	wantCode(t, "other content under the stored id", fx.postSingle(fx.resigned(fx.first, map[string]any{"content": "Other words."})), http.StatusBadRequest)
	wantCode(t, "a comment under an unknown grant", fx.postSingle(fx.comment(fx.newID(), fx.newID(), fx.post)), http.StatusUnprocessableEntity)
	otherPost := fx.newPost()
	wantCode(t, "a bootstrap aa:Share", fx.postSingle(fx.share(fx.newID(), otherPost, "comment",
		fx.snap(otherPost, fx.alice(), time.Now().UTC().Add(time.Hour).Truncate(time.Second), "Quay"))), http.StatusAccepted)
	wantCode(t, "an ordinary Like of a local post", fx.postSingle(fx.signed(map[string]any{
		"@context": federation.ContextV1, "type": "Like", "id": fx.newID(), "actor": fx.alice(),
		"published": time.Now().UTC().Format(time.RFC3339Nano), "object": shareLocal + "/posts/" + uuid.NewString(),
		"signature": map[string]string{"type": "Ed25519", "publicKey": fx.alice() + "#main-key", "value": "AAAAAAAAAAAA"},
	})), http.StatusAccepted)

	fx.runOnce() // settles the peer's pending work
	wantCode(t, "the refused comment, retried", fx.postSingle(over), http.StatusAccepted)
	wantCode(t, "the claim, retried", fx.postSingle(second), http.StatusOK)
	if r, c := fx.countsOf(fx.id); r != 2 || c != 1 {
		t.Fatalf("the claim after capacity returned: %d receipts, %d claims", r, c)
	}
}

// A pending secondary claim counts once against its peer's bound, like a
// stored row: with the stored comment and its claim under bob's grant
// pending, a bound of two refuses a new comment; the claim's and the
// comment's exact replays are still 200.
func TestPendingBound_AClaimCountsAndReplaysAtTheBound(t *testing.T) {
	fx := newClaimFx(t)
	fx.handler.SetConversationPendingBound(2)
	second := fx.under(fx.grant2)
	wantCode(t, "the claim", fx.postSingle(second), http.StatusOK)
	wantPendingBound(t, "a new comment", fx.postSingle(fx.comment(fx.newID(), fx.grant1, fx.post)))
	wantCode(t, "the claim's exact replay", fx.postSingle(second), http.StatusOK)
	wantCode(t, "the comment's exact replay", fx.postSingle(fx.first), http.StatusOK)
	if r, c := fx.countsOf(fx.id); r != 2 || c != 1 {
		t.Fatalf("%d receipts, %d claims; want one claim", r, c)
	}
}

// Another peer's pending dependent work never counts against this peer: with
// three such rows of another paired peer, this peer still has its own
// bound of two.
func TestPendingBound_IsPerPeer(t *testing.T) {
	fx := newClaimFx(t)
	fx.handler.SetConversationPendingBound(2)
	other := fx.otherPeer()
	for i := 0; i < 3; i++ {
		id := fx.newID()
		env, _ := json.Marshal(map[string]any{"type": "Create", "id": id, federation.MemberAudience: fx.newID()})
		fx.exec(`INSERT INTO federation_inbox (activity_uri, peer_id, actor_uri, activity_type, envelope_json, http_sig_key)
			 VALUES ($1, $2, $3, 'Create', $4, 'k')`, id, other, fx.alice(), env)
	}
	t.Cleanup(func() {
		_, _ = fx.pool.Exec(context.Background(), `DELETE FROM federation_inbox WHERE peer_id = $1`, other)
	})
	wantCode(t, "this peer's second comment", fx.postSingle(fx.comment(fx.newID(), fx.grant1, fx.post)), http.StatusAccepted)
	wantPendingBound(t, "this peer's third", fx.postSingle(fx.comment(fx.newID(), fx.grant1, fx.post)))
}

// Concurrent new dependent deliveries of one peer at PostInbox never pass
// its bound together: with one slot left, of eight concurrent comments
// exactly one is stored and the other seven are 429.
func TestPendingBound_ConcurrentAdmissions(t *testing.T) {
	fx := newClaimFx(t)
	fx.handler.SetConversationPendingBound(2)
	const n = 8
	reqs := make([]*http.Request, n)
	ids := make([]string, n)
	for i := range reqs {
		env := fx.comment(fx.newID(), fx.grant1, fx.post)
		ids[i] = activityIDOf(t, env)
		reqs[i] = fx.newSignedRequest(env)
	}
	codes := make([]int, n)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := range reqs {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			rr := httptest.NewRecorder()
			fx.handler.PostInbox(rr, reqs[i])
			codes[i] = rr.Code
		}(i)
	}
	close(start)
	wg.Wait()
	accepted, bounded, stored := 0, 0, 0
	for i, c := range codes {
		switch c {
		case http.StatusAccepted:
			accepted++
		case http.StatusTooManyRequests:
			bounded++
		default:
			t.Fatalf("delivery %d: %d", i, c)
		}
		stored += fx.countRows(ids[i])
	}
	if accepted != 1 || bounded != n-1 || stored != 1 {
		t.Fatalf("%d accepted, %d at the bound, %d stored; want 1, %d, 1", accepted, bounded, stored, n-1)
	}
}

// A delivery refused by the bound leaves no worker wake: no notification
// on the dispatcher's channel for a new comment or for a second grant's
// claim of the stored comment.
func TestPendingBound_NoWakeWhenRefused(t *testing.T) {
	fx := newClaimFx(t)
	fx.handler.SetConversationPendingBound(1)
	conn := fx.listen()
	wantPendingBound(t, "a new comment", fx.postSingle(fx.comment(fx.newID(), fx.grant1, fx.post)))
	wantPendingBound(t, "a second grant's claim", fx.postSingle(fx.under(fx.grant2)))
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	if n, err := conn.Conn().WaitForNotification(ctx); err == nil {
		t.Fatalf("a refused delivery woke the dispatcher: %q", n.Payload)
	}
	if r, c := fx.countsOf(fx.id); r != 1 || c != 0 {
		t.Fatalf("%d receipts, %d claims", r, c)
	}
	_ = inbox.DefaultConversationPendingBound
}
