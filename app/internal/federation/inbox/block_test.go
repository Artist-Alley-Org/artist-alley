// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// #73: the inbox side of a persistent peer block.
//
//   - A blocked peer's single and batch deliveries get exactly the wire
//     answer a paused peer gets (403 peer_disabled); only the local
//     refusal log line (local_reason) and audit message say the peer is
//     blocked. Nothing is stored.
//   - A row admitted before the block committed is not applied: the
//     dispatcher reads the peer's current state, and a blocked peer's row
//     ends rejected as peer_disabled with a local blocked reason, before
//     any handler runs. A paused peer's admitted row is applied as before.

package inbox_test

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/inbox"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/peer"
)

// blockedHandler rebuilds fx's handler with a blocked (and so disabled)
// peer, logging to the returned sink.
func (fx *fixture) blockedHandler() *logSink {
	sink := &logSink{}
	fx.handler = inbox.NewHandler(inbox.HandlerDeps{
		Pool: fx.q,
		Lookup: &staticPeerLookup{
			peerID: fx.peerID, peerURL: fx.peerURL, keyID: fx.peerKeyID,
			pubKey: fx.peerPub, enabled: false, connected: true, blocked: true,
		},
		Logger:      slog.New(slog.NewJSONHandler(sink, &slog.HandlerOptions{Level: slog.LevelDebug})),
		RejectAudit: fx.rejects.audit,
	})
	fx.handler.SetActorKeyResolver(fx.actorKeys)
	return sink
}

func TestPostInbox_BlockedPeerGetsThePausedAnswer(t *testing.T) {
	fx := newFixture(t)
	sink := fx.blockedHandler()
	rr := httptest.NewRecorder()
	fx.handler.PostInbox(rr, fx.newSignedRequest(fx.newPlaintextEnvelope()))
	wantWire(t, rr, http.StatusForbidden, "application/json", `{"error":"peer disabled","reason":"peer_disabled"}`)
	wantRefusal(t, sink.only(t), map[string]any{
		"endpoint": "inbox", "ops_reason": "peer_disabled", "reason": "peer_disabled", "status": 403, "local_reason": "peer blocked",
	})
	last := fx.rejects.last()
	if last == nil || last.reason != federation.InboxStatusPeerDisabled || last.msg != "peer blocked" || last.peerID != fx.peerID {
		t.Errorf("audit: got %+v, want peer_disabled with the local message %q", last, "peer blocked")
	}
	if n := fx.inboxRows(t); n != 0 {
		t.Errorf("inbox rows: got %d want 0", n)
	}
}

func TestPostInboxBatch_BlockedPeerGetsThePausedAnswer(t *testing.T) {
	fx := newFixture(t)
	sink := fx.blockedHandler()
	rr := httptest.NewRecorder()
	fx.handler.PostInboxBatch(rr, fx.newSignedBatchRequest(fx.newPlaintextEnvelope(), fx.newPlaintextEnvelope()))
	wantWire(t, rr, http.StatusForbidden, "application/json", `{"error":"peer disabled or not connected"}`+"\n")
	wantRefusal(t, sink.only(t), map[string]any{
		"endpoint": "inbox_batch", "ops_reason": "peer_disabled", "status": 403, "local_reason": "peer blocked",
	})
	notLogged(t, sink, fx.peerID.String())
	if n := fx.inboxRows(t); n != 0 {
		t.Errorf("inbox rows: got %d want 0", n)
	}
}

func TestDispatch_RowAdmittedBeforeABlockIsNotApplied(t *testing.T) {
	fx := newFixture(t)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	var applied atomic.Int32
	like := func(context.Context, *federation.Envelope, uuid.UUID, string, inbox.FederationInbox) (inbox.DispatchOutcome, federation.InboxStatus, uuid.UUID, error) {
		applied.Add(1)
		return inbox.OutcomeProcessed, "", uuid.Nil, nil
	}
	dispatcher := func(state inbox.PeerInfo) *inbox.Dispatcher {
		return inbox.NewDispatcher(inbox.DispatcherConfig{Interval: time.Hour, BatchSize: 100, MaxAttempts: 5}, fx.q,
			func(_ context.Context, id uuid.UUID) (inbox.PeerInfo, error) {
				state.ID, state.InstanceURL = id, fx.peerURL
				return state, nil
			},
			map[federation.ActivityType]inbox.HandlerFn{federation.ActivityType("Like"): like}, logger)
	}
	admit := func(t *testing.T) (inbox.FederationInbox, string) {
		t.Helper()
		env := fx.newPlaintextEnvelope()
		if rr := fx.postSingle(env); rr.Code != http.StatusAccepted {
			t.Fatalf("admit: %d %s", rr.Code, rr.Body.String())
		}
		id := activityIDOf(t, env)
		row, ok := fx.storedRow(id)
		if !ok || row.Status != "pending" {
			t.Fatalf("admitted row %+v (%v), want pending", row, ok)
		}
		return row, id
	}

	t.Run("blocked after admission: rejected, never applied", func(t *testing.T) {
		row, id := admit(t)
		// The block commits after admission and before dispatch.
		out := dispatcher(inbox.PeerInfo{Enabled: false, Connected: true, Blocked: true}).DispatchRow(context.Background(), row)
		if out != inbox.OutcomeRejected || applied.Load() != 0 {
			t.Fatalf("dispatch: %v with %d application(s), want rejected and none", out, applied.Load())
		}
		got, _ := fx.storedRow(id)
		if got.Status != "rejected" || got.RejectReason == nil || *got.RejectReason != string(federation.InboxStatusPeerDisabled) ||
			got.LastError != "peer blocked: an activity admitted before the block was not applied" {
			t.Fatalf("row after dispatch: %s %v %q, want rejected peer_disabled with the local blocked reason", got.Status, got.RejectReason, got.LastError)
		}
	})

	t.Run("paused after admission: applied as before", func(t *testing.T) {
		before := applied.Load()
		row, id := admit(t)
		out := dispatcher(inbox.PeerInfo{Enabled: false, Connected: true}).DispatchRow(context.Background(), row)
		if out != inbox.OutcomeProcessed || applied.Load() != before+1 {
			t.Fatalf("dispatch for a paused peer: %v, applications %d, want processed once", out, applied.Load()-before)
		}
		if got, _ := fx.storedRow(id); got.Status != "processed" {
			t.Fatalf("row after dispatch: %s, want processed", got.Status)
		}
	})
}

// The durable cutoff (#73 C1) on the production registry and dispatcher:
//
//   - A block retires the peer's stored pending rows (a dependency wait's
//     row included, its wait dropped) as rejected peer_disabled with the
//     local reason, counting no dispatch attempt; a row whose dispatch lock
//     is held (its dispatch began) is skipped.
//   - The dispatcher honours the committed state of a row it listed before
//     the block: nothing is applied and nothing is written again.
//   - A skipped row claimed after the block is rejected once.
//   - Unblocking retires what is still pending, so nothing admitted before
//     the block is applied after unblock and resume; a replay of a retired
//     activity is answered from the stored row and applies nothing.
//   - A new activity admitted after recovery is dispatched normally.
func TestBlock_PendingInboundIsRetiredAndNeverAppliedAfterRecovery(t *testing.T) {
	fx := newFixture(t)
	ctx := context.Background()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	var applied []string
	like := func(_ context.Context, env *federation.Envelope, _ uuid.UUID, _ string, _ inbox.FederationInbox) (inbox.DispatchOutcome, federation.InboxStatus, uuid.UUID, error) {
		applied = append(applied, env.ID)
		return inbox.OutcomeProcessed, "", uuid.Nil, nil
	}
	// The dispatcher's own lookup answers the peer as enabled: the stale
	// view a dispatcher can hold. Only the committed state decides.
	d := inbox.NewDispatcher(inbox.DispatcherConfig{Interval: time.Hour, BatchSize: 100, MaxAttempts: 5}, fx.q,
		func(_ context.Context, id uuid.UUID) (inbox.PeerInfo, error) {
			return inbox.PeerInfo{ID: id, InstanceURL: fx.peerURL, Enabled: true, Connected: true}, nil
		},
		map[federation.ActivityType]inbox.HandlerFn{federation.ActivityType("Like"): like}, logger)
	reg := peer.NewRegistry(fx.pool, logger, nil)
	var retired []int64
	reg.SetControlChangeAudit(func(_ context.Context, _ pgx.Tx, c peer.ControlChange) { retired = append(retired, c.RetiredInbound) })
	set := func(in peer.UpdateInput) {
		t.Helper()
		if _, err := reg.Update(ctx, fx.peerID, in); err != nil {
			t.Fatalf("peer update %+v: %v", in, err)
		}
	}
	yes, no := true, false

	type admitted struct {
		row inbox.FederationInbox
		env []byte
		id  string
	}
	admit := func() admitted {
		t.Helper()
		env := fx.newPlaintextEnvelope()
		if rr := fx.postSingle(env); rr.Code != http.StatusAccepted {
			t.Fatalf("admit: %d %s", rr.Code, rr.Body.String())
		}
		id := activityIDOf(t, env)
		row, ok := fx.storedRow(id)
		if !ok || row.Status != "pending" {
			t.Fatalf("admitted row %+v, want pending", row)
		}
		return admitted{row, env, id}
	}
	// hold takes a row's dispatch lock in an open transaction, as a
	// dispatcher whose dispatch of it began does.
	hold := func(a admitted) pgx.Tx {
		t.Helper()
		tx, err := fx.pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		held, err := fx.q.WithTx(tx).LockInboxDispatch(ctx, a.row.ID)
		if err != nil || !held {
			t.Fatalf("hold %s: %v %v", a.id, held, err)
		}
		return tx
	}
	state := func(a admitted) inbox.FederationInbox {
		t.Helper()
		r, ok := fx.storedRow(a.id)
		if !ok {
			t.Fatalf("row %s gone", a.id)
		}
		return r
	}
	wantRetired := func(a admitted, what string) {
		t.Helper()
		r := state(a)
		if r.Status != "rejected" || r.RejectReason == nil || *r.RejectReason != "peer_disabled" ||
			r.LastError != "peer blocked: an activity admitted before the block was not applied" || r.DispatchAttempts != 0 {
			t.Fatalf("%s: %s %v %q attempts %d, want retired as peer_disabled", what, r.Status, r.RejectReason, r.LastError, r.DispatchAttempts)
		}
	}

	plain, waiting, claimedLater, heldToUnblock := admit(), admit(), admit(), admit()
	if _, err := fx.pool.Exec(ctx, `INSERT INTO federation_conversation_waits
		 (inbox_id, peer_id, reason, waiting_for, grant_activity_uri, not_before, expires_at)
		 VALUES ($1, $2, 'awaiting_post', 'https://example.invalid/posts/1', 'https://example.invalid/grants/1', now() + interval '1 hour', now() + interval '2 hours')`,
		waiting.row.ID, fx.peerID); err != nil {
		t.Fatal(err)
	}
	txA, txB := hold(claimedLater), hold(heldToUnblock)

	set(peer.UpdateInput{Blocked: &yes})
	wantRetired(plain, "plain row after the block")
	wantRetired(waiting, "waiting row after the block")
	var waits int
	if err := fx.pool.QueryRow(ctx, `SELECT count(*) FROM federation_conversation_waits WHERE inbox_id = $1`, waiting.row.ID).Scan(&waits); err != nil || waits != 0 {
		t.Fatalf("the retired row's wait: %d (%v), want dropped", waits, err)
	}
	for _, a := range []admitted{claimedLater, heldToUnblock} {
		if r := state(a); r.Status != "pending" {
			t.Fatalf("a row whose dispatch began was retired: %s", r.Status)
		}
	}
	if len(retired) != 1 || retired[0] != 2 {
		t.Fatalf("retired inbound counts %v, want one block retiring 2", retired)
	}

	// A row listed before the block (the stale selection): not applied and
	// not written again.
	before := state(plain)
	if out := d.DispatchRow(ctx, plain.row); out != inbox.OutcomeDeferred {
		t.Fatalf("stale selection of a retired row: %v, want deferred", out)
	}
	if after := state(plain); after.UpdatedAt != before.UpdatedAt || after.DispatchAttempts != 0 {
		t.Fatalf("the retired row was written again: %+v", after)
	}

	// The claimed row, claimed again after the block: rejected once.
	if err := txA.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if out := d.DispatchRow(ctx, claimedLater.row); out != inbox.OutcomeRejected {
		t.Fatalf("a row claimed after the block: %v, want rejected", out)
	}
	if r := state(claimedLater); r.Status != "rejected" || r.DispatchAttempts != 1 {
		t.Fatalf("claimed-after-block row: %s attempts %d", r.Status, r.DispatchAttempts)
	}
	if out := d.DispatchRow(ctx, claimedLater.row); out != inbox.OutcomeDeferred {
		t.Fatalf("a second dispatch of a rejected row: %v, want deferred (no duplicate rejection)", out)
	}

	// Unblock retires what is still pending; resume; nothing old applies.
	if err := txB.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	set(peer.UpdateInput{Blocked: &no})
	wantRetired(heldToUnblock, "row still pending at unblock")
	set(peer.UpdateInput{Enabled: &yes})
	if len(retired) != 3 || retired[1] != 1 {
		t.Fatalf("retired inbound counts %v, want the unblock retiring 1", retired)
	}
	for _, a := range []admitted{plain, waiting, claimedLater, heldToUnblock} {
		if out := d.DispatchRow(ctx, a.row); out != inbox.OutcomeDeferred {
			t.Fatalf("dispatch of %s after recovery: %v, want deferred", a.id, out)
		}
	}
	// A replay of a retired activity: answered from the stored row, which
	// stays as it was.
	if rr := fx.postSingle(plain.env); rr.Code != http.StatusOK {
		t.Fatalf("replay of a retired activity: %d, want the stored row's 200", rr.Code)
	}
	if r := state(plain); r.Status != "rejected" || r.UpdatedAt != before.UpdatedAt {
		t.Fatalf("the replay changed the retired row: %+v", r)
	}
	if len(applied) != 0 {
		t.Fatalf("activities admitted before the block were applied: %v", applied)
	}

	// New work after recovery is dispatched as usual.
	fresh := admit()
	if out := d.DispatchRow(ctx, fresh.row); out != inbox.OutcomeProcessed {
		t.Fatalf("a new activity after recovery: %v, want processed", out)
	}
	if len(applied) != 1 || applied[0] != fresh.id || state(fresh).Status != "processed" {
		t.Fatalf("applied %v, want exactly the new activity %s", applied, fresh.id)
	}
}

// The insert itself refuses a blocked peer (#73 C1): an admission check that
// still saw the peer unblocked (here, a lookup answering it enabled) stores
// nothing once the block has committed, and the request gets the transient
// error, not an acceptance.
func TestPostInbox_InsertRefusesACommittedBlock(t *testing.T) {
	fx := newFixture(t)
	ctx := context.Background()
	blocked := true
	if _, err := peer.NewRegistry(fx.pool, slog.New(slog.NewTextHandler(io.Discard, nil)), nil).Update(ctx, fx.peerID, peer.UpdateInput{Blocked: &blocked}); err != nil {
		t.Fatal(err)
	}
	env := fx.newPlaintextEnvelope()
	rr := fx.postSingle(env) // fx's lookup still answers the peer enabled
	if rr.Code != http.StatusInternalServerError {
		t.Fatalf("a request racing a committed block: %d, want 500 with nothing stored", rr.Code)
	}
	if _, ok := fx.storedRow(activityIDOf(t, env)); ok {
		t.Fatal("the row was stored for a blocked peer")
	}
	brr := httptest.NewRecorder()
	fx.handler.PostInboxBatch(brr, fx.newSignedBatchRequest(fx.newPlaintextEnvelope()))
	if brr.Code != http.StatusServiceUnavailable {
		t.Fatalf("a batch racing a committed block: %d, want 503", brr.Code)
	}
	if n := fx.inboxRows(t); n != 0 {
		t.Fatalf("inbox rows for a blocked peer: %d", n)
	}
}
