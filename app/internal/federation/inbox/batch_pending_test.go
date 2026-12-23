// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// #1608, the pending bound at PostInboxBatch (batch_pending.go): for a
// peer with conversation-1 in effect a batch is stored as a whole under
// the peer's admission lock, and answered 429 with nothing of it stored
// when any new dependent delivery in it is over the bound. Skips without
// AA_DB_PASSWORD, like every handler test.

package inbox_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/inbox"
)

// batchResults is a 200 batch answer's results.
func batchResults(t *testing.T, rr *httptest.ResponseRecorder) []batchResultT {
	t.Helper()
	if rr.Code != http.StatusOK {
		t.Fatalf("batch: %d %s; want 200", rr.Code, rr.Body.String())
	}
	var resp struct {
		Results []batchResultT `json:"results"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	return resp.Results
}

// wantBatchBound wants rr to be the whole-batch pending bound answer.
func wantBatchBound(t *testing.T, what string, rr *httptest.ResponseRecorder) {
	t.Helper()
	if rr.Code != http.StatusTooManyRequests || rr.Header().Get("Retry-After") != "60" || strings.Contains(rr.Body.String(), `"results"`) {
		t.Fatalf("%s: %d (Retry-After %q) %s; want a whole-batch 429 with Retry-After 60 and no results",
			what, rr.Code, rr.Header().Get("Retry-After"), rr.Body.String())
	}
}

// localLike is an ordinary v1 Like of a local post (no aa:audience).
func (fx *claimFx) localLike() []byte {
	return fx.signed(map[string]any{
		"@context": federation.ContextV1, "type": "Like", "id": fx.newID(), "actor": fx.alice(),
		"published": time.Now().UTC().Format(time.RFC3339Nano), "object": shareLocal + "/posts/" + uuid.NewString(),
		"signature": map[string]string{"type": "Ed25519", "publicKey": fx.alice() + "#main-key", "value": "AAAAAAAAAAAA"},
	})
}

// bootstrap is a bootstrap aa:Share of a new post and that post.
func (fx *claimFx) bootstrap() (env []byte, grant, post string) {
	post, grant = fx.newPost(), fx.newID()
	return fx.share(grant, post, "comment", fx.snap(post, fx.alice(), time.Now().UTC().Add(time.Hour).Truncate(time.Second), "Quay")), grant, post
}

// pendingDependents is the peer's pending dependent deliveries, as the
// bound counts them (conversation_pending.go).
func (fx *claimFx) pendingDependents() int {
	fx.t.Helper()
	var n int
	if err := fx.pool.QueryRow(context.Background(), `SELECT
		    (SELECT count(*) FROM federation_inbox i WHERE i.peer_id = $1 AND i.status = 'pending'
		       AND ((i.activity_type IN ('Create', 'Update', 'Delete', 'Like', 'Undo') AND i.envelope_json ? 'aa:audience')
		            OR EXISTS (SELECT 1 FROM federation_inbox_sealed_post_evidence e WHERE e.inbox_id = i.id AND e.kind <> 'share')))
		  + (SELECT count(*) FROM federation_inbox_conversation_claims c JOIN federation_inbox i ON i.id = c.inbox_id
		       WHERE c.status = 'pending' AND i.peer_id = $1)`, fx.peerID).Scan(&n); err != nil {
		fx.t.Fatal(err)
	}
	return n
}

// A mixed batch below the bound, in one transaction: a bootstrap aa:Share,
// a comment under it (its admission sees the aa:Share stored earlier in
// the same batch), an ordinary v1 Like, an unsupported activity and an
// invalid envelope keep their results and their order; the comment's row
// keeps the actor key it verified under (#1581).
func TestBoundedBatch_BelowTheBoundMixed(t *testing.T) {
	fx := newClaimFx(t)
	share, grant, post := fx.bootstrap()
	comment := fx.comment(fx.newID(), grant, post)
	like := fx.localLike()
	announce := fx.envelopeOf(federation.ActivityAnnounce, "")
	res := batchResults(t, fx.postBatchTo(fx.handler, share, comment, like, announce, []byte(`{"type":"Create"}`)))
	want := []struct{ id, status, reason string }{
		{grant, "accepted", ""},
		{activityIDOf(t, comment), "accepted", ""},
		{activityIDOf(t, like), "accepted", ""},
		{activityIDOf(t, announce), "rejected", string(federation.InboxStatusUnsupportedActivity)},
		{"", "rejected", string(federation.InboxStatusInvalidContext)},
	}
	if len(res) != len(want) {
		t.Fatalf("results %+v", res)
	}
	for i, w := range want {
		if res[i].ActivityURI != w.id || res[i].Status != w.status || res[i].Reason != w.reason {
			t.Fatalf("result %d: %+v; want %+v", i, res[i], w)
		}
	}
	if row, ok := fx.storedRow(activityIDOf(t, comment)); !ok || row.Status != "pending" || len(row.VerifiedSigningKey) != 32 ||
		row.VerifiedKeyLifetime == nil {
		t.Fatalf("the comment's row: %v %+v", ok, row)
	}
	fx.assertStoredUnsupported(activityIDOf(t, announce), announce)
}

// Over the bound, the whole batch is answered 429 with Retry-After and none
// of it remains: not the ordinary Like or the bootstrap aa:Share stored
// before the dependent delivery over the bound, not a second grant's claim,
// and no worker wake. An exact replay at the bound takes no slot. Once
// RunOnce settles the peer's work, the same batch is stored, the claim
// answered as a replay.
func TestBoundedBatch_OverTheBoundStoresNothing(t *testing.T) {
	fx := newClaimFx(t)
	fx.handler.SetConversationPendingBound(2) // the stored comment holds one slot
	like := fx.localLike()
	share, grant, _ := fx.bootstrap()
	claim := fx.under(fx.grant2)
	over := fx.comment(fx.newID(), fx.grant1, fx.post)
	conn := fx.listen()
	wantBatchBound(t, "over the bound", fx.postBatchTo(fx.handler, like, share, claim, over))
	for _, id := range []string{activityIDOf(t, like), grant, activityIDOf(t, over)} {
		if n := fx.countRows(id); n != 0 {
			t.Fatalf("%s: %d rows after the refused batch", id, n)
		}
	}
	if r, c := fx.countsOf(fx.id); r != 1 || c != 0 {
		t.Fatalf("the claim: %d receipts, %d claims", r, c)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	if n, err := conn.Conn().WaitForNotification(ctx); err == nil {
		t.Fatalf("the refused batch woke the dispatcher: %q", n.Payload)
	}

	fx.handler.SetConversationPendingBound(1) // at the bound
	res := batchResults(t, fx.postBatchTo(fx.handler, fx.first, fx.localLike()))
	if res[0].Status != "replayed" || res[1].Status != "accepted" {
		t.Fatalf("an exact replay and ordinary work at the bound: %+v", res)
	}

	fx.handler.SetConversationPendingBound(2)
	fx.runOnce()
	res = batchResults(t, fx.postBatchTo(fx.handler, like, share, claim, over))
	if res[0].Status != "accepted" || res[1].Status != "accepted" || res[2].Status != "replayed" || res[3].Status != "accepted" {
		t.Fatalf("the batch after settlement: %+v", res)
	}
	if r, c := fx.countsOf(fx.id); r != 2 || c != 1 {
		t.Fatalf("the claim after settlement: %d receipts, %d claims", r, c)
	}
}

// Concurrent singleton deliveries and batches of one peer, all new
// dependent comments, against a bound with three slots left: the bound is
// never passed, each batch is stored whole or not at all, every answer is
// a receipt or the bound, and all of it finishes promptly (one lock order,
// no deadlock).
func TestBoundedBatch_ConcurrentWithSingleton(t *testing.T) {
	fx := newClaimFx(t)
	fx.handler.SetConversationPendingBound(4)
	type call struct {
		ids   []string
		req   *http.Request
		batch bool
	}
	var calls []call
	for i := 0; i < 4; i++ {
		env := fx.comment(fx.newID(), fx.grant1, fx.post)
		calls = append(calls, call{ids: []string{activityIDOf(t, env)}, req: fx.newSignedRequest(env)})
	}
	for i := 0; i < 2; i++ {
		a, b := fx.comment(fx.newID(), fx.grant1, fx.post), fx.comment(fx.newID(), fx.grant1, fx.post)
		calls = append(calls, call{ids: []string{activityIDOf(t, a), activityIDOf(t, b)}, req: fx.newSignedBatchRequest(a, b), batch: true})
	}
	codes := make([]int, len(calls))
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := range calls {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			rr := httptest.NewRecorder()
			if calls[i].batch {
				fx.handler.PostInboxBatch(rr, calls[i].req)
			} else {
				fx.handler.PostInbox(rr, calls[i].req)
			}
			codes[i] = rr.Code
		}(i)
	}
	began := time.Now()
	close(start)
	finished := make(chan struct{})
	go func() { wg.Wait(); close(finished) }()
	select {
	case <-finished:
	case <-time.After(30 * time.Second):
		t.Fatal("concurrent singleton and batch deliveries did not finish: a lock-order wait")
	}
	if took := time.Since(began); took > 10*time.Second {
		t.Fatalf("concurrent deliveries took %s", took)
	}
	stored := 0
	for i, c := range calls {
		n := 0
		for _, id := range c.ids {
			n += fx.countRows(id)
		}
		switch {
		case c.batch && codes[i] == http.StatusOK && n == len(c.ids):
		case !c.batch && codes[i] == http.StatusAccepted && n == 1:
		case codes[i] == http.StatusTooManyRequests && n == 0:
		default:
			t.Fatalf("call %d (batch %v): %d with %d of %d stored", i, c.batch, codes[i], n, len(c.ids))
		}
		stored += n
	}
	if stored != 3 || fx.pendingDependents() != 4 {
		t.Fatalf("%d new deliveries stored, %d pending; want 3 stored, the bound of 4 pending", stored, fx.pendingDependents())
	}
}

// flakyActorKeys resolves every actor through inner, except fail, whose
// key cannot be had right now (a transient error, as a timed-out actor
// document fetch is).
type flakyActorKeys struct {
	inner inbox.ActorKeyResolver
	fail  string
}

func (f flakyActorKeys) SigningKey(ctx context.Context, peer inbox.PeerInfo, actor string) (inbox.VerifiedActorKey, error) {
	if actor == f.fail {
		return inbox.VerifiedActorKey{}, errors.New("synthetic: the actor document timed out")
	}
	return f.inner.SigningKey(ctx, peer, actor)
}

// A later envelope's actor key that cannot be had right now (#1569) stops
// preparing there: the batch is answered 503, the legitimate comment before
// it is stored (committed, pending), the later one is not, and the
// sender's retry, the key available again, answers the first as a replay
// and stores the second. When the envelopes before it are over the bound,
// it is the whole-batch 429 instead, with nothing stored.
func TestBoundedBatch_TransientPrepareFailureKeepsThePrefix(t *testing.T) {
	fx := newClaimFx(t)
	flaky := fx.peerURL + "/users/flaky"
	fx.actorKeys.mu.Lock()
	fx.actorKeys.keys[flaky] = fx.actorKeys.keys[fx.alice()]
	fx.actorKeys.mu.Unlock()
	fx.handler.SetActorKeyResolver(flakyActorKeys{inner: fx.actorKeys, fail: flaky})

	over := fx.comment(fx.newID(), fx.grant1, fx.post)
	laterOver := fx.resigned(fx.comment(fx.newID(), fx.grant1, fx.post), map[string]any{"actor": flaky})
	fx.handler.SetConversationPendingBound(1) // the stored comment holds the one slot
	wantBatchBound(t, "a prefix over the bound before a transient failure", fx.postBatchTo(fx.handler, over, laterOver))
	if n := fx.countRows(activityIDOf(t, over)) + fx.countRows(activityIDOf(t, laterOver)); n != 0 {
		t.Fatalf("%d rows after the refused prefix", n)
	}
	fx.handler.SetConversationPendingBound(0) // the default bound

	first := fx.comment(fx.newID(), fx.grant1, fx.post)
	later := fx.resigned(fx.comment(fx.newID(), fx.grant1, fx.post), map[string]any{"actor": flaky})
	rr := fx.postBatchTo(fx.handler, first, later)
	if rr.Code != http.StatusServiceUnavailable || strings.Contains(rr.Body.String(), `"results"`) {
		t.Fatalf("a later transient key failure: %d %s; want a whole-batch 503 with no results", rr.Code, rr.Body.String())
	}
	if row, ok := fx.storedRow(activityIDOf(t, first)); !ok || row.Status != "pending" {
		t.Fatalf("the envelope before the failure: stored %v %q; want committed and pending", ok, row.Status)
	}
	if n := fx.countRows(activityIDOf(t, later)); n != 0 {
		t.Fatalf("the envelope that failed: %d rows", n)
	}

	fx.handler.SetActorKeyResolver(fx.actorKeys)
	res := batchResults(t, fx.postBatchTo(fx.handler, first, later))
	if res[0].ActivityURI != activityIDOf(t, first) || res[0].Status != "replayed" ||
		res[1].ActivityURI != activityIDOf(t, later) || res[1].Status != "accepted" {
		t.Fatalf("the retry: %+v; want the first replayed and the later accepted", res)
	}
}

// noTxDB is the fixture pool behind an inbox.DBTX that cannot begin a
// transaction.
type noTxDB struct{ inbox.DBTX }

// A batch from a peer with conversation-1 in effect is never stored on the
// unbounded per-envelope path: a store that cannot open the bounded
// transaction answers it 503 (retried), storing nothing. A peer without
// the profile keeps that path, and its ordinary work is stored.
func TestBoundedBatch_NeedsATransaction(t *testing.T) {
	fx := newClaimFx(t)
	handler := func(caps []string) *inbox.Handler {
		h := inbox.NewHandler(inbox.HandlerDeps{
			Pool: inbox.New(noTxDB{fx.pool}),
			Lookup: &staticPeerLookup{peerID: fx.peerID, peerURL: fx.peerURL, keyID: fx.peerKeyID, pubKey: fx.peerPub,
				enabled: true, connected: true, capabilities: caps},
			Logger:       slog.New(slog.NewTextHandler(io.Discard, nil)),
			RejectAudit:  fx.rejects.audit,
			LocalBaseURL: func(context.Context) string { return shareLocal },
		})
		h.SetActorKeyResolver(fx.actorKeys)
		return h
	}
	comment := fx.comment(fx.newID(), fx.grant1, fx.post)
	if rr := fx.postBatchTo(handler(bothProfiles), comment); rr.Code != http.StatusServiceUnavailable {
		t.Fatalf("a conversation peer's batch without a transaction: %d %s; want 503", rr.Code, rr.Body.String())
	}
	if n := fx.countRows(activityIDOf(t, comment)); n != 0 {
		t.Fatalf("%d rows stored on an unbounded path", n)
	}
	like := fx.localLike()
	res := batchResults(t, fx.postBatchTo(handler(nil), like))
	if res[0].Status != "accepted" || fx.countRows(activityIDOf(t, like)) != 1 {
		t.Fatalf("an ordinary v1 peer's batch: %+v", res)
	}
}
