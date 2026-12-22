// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// #73: the inbox side of a peer's inbound mute and content filters,
// against the test database.
//
//   - At receipt, both endpoints refuse covered material with a terminal
//     403 (single) or a rejected result (batch), the stable reason and a
//     fixed message, and store nothing; uncovered lifecycle work from the
//     same peer is admitted as usual.
//   - The mature filter reads the verified aa:asset member; the mute never
//     covers asset versions.
//   - The block wins over both, at receipt and at dispatch.
//   - A row admitted before the policy changed is decided again at
//     dispatch and is not applied; once the policy is cleared, new work is.

package inbox_test

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/inbox"
)

const (
	mutedMessage    = "this instance does not accept this kind of incoming activity from the sending peer"
	filteredMessage = "this instance does not accept this kind of incoming content from the sending peer"
)

// policyHandler rebuilds fx's handler for a peer with the given inbound
// policy and negotiated profiles. A receiver with profiles has the local
// origin shareLocal (as withProfiles); one without has none, as the base
// fixture, whose Like names an object the receiver does not index.
func (fx *fixture) policyHandler(blocked, muted bool, filters []string, caps ...string) {
	var local func(context.Context) string
	if len(caps) > 0 {
		local = func(context.Context) string { return shareLocal }
	}
	fx.handler = inbox.NewHandler(inbox.HandlerDeps{
		Pool: fx.q,
		Lookup: &staticPeerLookup{peerID: fx.peerID, peerURL: fx.peerURL, keyID: fx.peerKeyID, pubKey: fx.peerPub,
			enabled: !blocked, connected: true, blocked: blocked, capabilities: caps,
			inboundMuted: muted, inboundFilters: filters},
		Logger:       slog.New(slog.NewTextHandler(io.Discard, nil)),
		RejectAudit:  fx.rejects.audit,
		LocalBaseURL: local,
	})
	fx.handler.SetActorKeyResolver(fx.actorKeys)
}

// undoOfLike is a base Undo of a Like the peer sent earlier.
func (fx *fixture) undoOfLike() []byte {
	return fx.shareEnvelope(federation.ActivityUndo, "", fx.peerURL+"/activities/"+uuid.NewString(), map[string]any{"object_type": "Like"})
}

func (fx *fixture) wantPolicyRefusal(t *testing.T, env []byte, reason federation.InboxStatus, msg string) {
	t.Helper()
	rr := fx.postSingle(env)
	wantWire(t, rr, http.StatusForbidden, "application/json", `{"error":"`+msg+`","reason":"`+string(reason)+`"}`)
	id := activityIDOf(t, env)
	if n := fx.countRows(id); n != 0 {
		t.Fatalf("a refused delivery stored %d row(s)", n)
	}
	last := fx.rejects.last()
	if last == nil || last.reason != reason || last.msg != msg || last.peerID != fx.peerID {
		t.Errorf("audit: %+v, want %s with the fixed message", last, reason)
	}
}

func TestInboundPolicy_ReceiptRefusesOnBothEndpoints(t *testing.T) {
	fx := newFixture(t)

	fx.policyHandler(false, true, nil)
	fx.wantPolicyRefusal(t, fx.newPlaintextEnvelope(), federation.InboxStatusPeerMuted, mutedMessage)
	// An Undo from the muted peer is lifecycle work: admitted.
	undo := fx.undoOfLike()
	if rr := fx.postSingle(undo); rr.Code != http.StatusAccepted {
		t.Fatalf("an Undo from a muted peer: %d %s", rr.Code, rr.Body.String())
	}
	// The batch endpoint takes the same decision per envelope.
	like := fx.newPlaintextEnvelope()
	undo2 := fx.undoOfLike()
	res := fx.postBatch(like, undo2)
	if res[0].Status != "rejected" || res[0].Reason != string(federation.InboxStatusPeerMuted) || res[1].Status != "accepted" {
		t.Fatalf("batch results %+v, want the Like rejected peer_muted and the Undo accepted", res)
	}
	if n := fx.countRows(activityIDOf(t, like)); n != 0 {
		t.Fatalf("a refused batch envelope stored %d row(s)", n)
	}
	if r, ok := fx.storedRow(activityIDOf(t, undo2)); !ok || r.Status != "pending" {
		t.Fatalf("the batched Undo: %+v %v, want pending", r, ok)
	}
	// A pure grant from the muted peer, under its profile: admitted.
	fx.policyHandler(false, true, nil, federation.ProfileShareLifecycle1)
	if rr := fx.postSingle(fx.shareEnvelope(federation.ActivityAAShare, "", "", grantMembers(nil))); rr.Code != http.StatusAccepted {
		t.Fatalf("a pure grant from a muted peer: %d %s", rr.Code, rr.Body.String())
	}

	// A filter, without the mute: content_filtered, on both endpoints.
	fx.policyHandler(false, false, []string{"reactions"})
	fx.wantPolicyRefusal(t, fx.newPlaintextEnvelope(), federation.InboxStatusContentFiltered, filteredMessage)
	if res := fx.postBatch(fx.newPlaintextEnvelope()); res[0].Status != "rejected" || res[0].Reason != string(federation.InboxStatusContentFiltered) {
		t.Fatalf("batch under the reactions filter: %+v", res)
	}
	// Another kind's filter leaves a Like alone.
	fx.policyHandler(false, false, []string{"comments", "annotations"})
	if rr := fx.postSingle(fx.newPlaintextEnvelope()); rr.Code != http.StatusAccepted {
		t.Fatalf("a Like under other kinds' filters: %d %s", rr.Code, rr.Body.String())
	}
}

func TestInboundPolicy_MatureAssetFilterReadsTheVerifiedMember(t *testing.T) {
	fx := newFixture(t)
	asset := func(mature bool) []byte {
		object := fx.peerURL + "/assets/" + uuid.NewString()
		m := assetMember(object)
		m[federation.MemberArchivalAsset].(map[string]any)["mature"] = mature
		return fx.assetEnvelope(object, m)
	}
	fx.policyHandler(false, false, []string{"mature_asset_versions"}, assetProfiles...)
	fx.wantPolicyRefusal(t, asset(true), federation.InboxStatusContentFiltered, filteredMessage)
	if rr := fx.postSingle(asset(false)); rr.Code != http.StatusAccepted {
		t.Fatalf("a non-mature asset version under the mature filter: %d %s", rr.Code, rr.Body.String())
	}
	fx.policyHandler(false, false, []string{"asset_versions"}, assetProfiles...)
	fx.wantPolicyRefusal(t, asset(false), federation.InboxStatusContentFiltered, filteredMessage)
	// The mute is social only: an archival transfer is not covered.
	fx.policyHandler(false, true, nil, assetProfiles...)
	if rr := fx.postSingle(asset(true)); rr.Code != http.StatusAccepted {
		t.Fatalf("an asset version from a muted peer: %d %s", rr.Code, rr.Body.String())
	}
}

func TestInboundPolicy_BlockWinsAtReceipt(t *testing.T) {
	fx := newFixture(t)
	fx.policyHandler(true, true, []string{"reactions"})
	rr := fx.postSingle(fx.newPlaintextEnvelope())
	wantWire(t, rr, http.StatusForbidden, "application/json", `{"error":"peer disabled","reason":"peer_disabled"}`)
	if n := fx.inboxRows(t); n != 0 {
		t.Fatalf("inbox rows: %d", n)
	}
}

func TestDispatch_RowAdmittedBeforeAMuteIsNotApplied(t *testing.T) {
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
			map[federation.ActivityType]inbox.HandlerFn{federation.ActivityLike: like}, logger)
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
	wantRejected := func(t *testing.T, id string, reason federation.InboxStatus, lastError string) {
		t.Helper()
		got, _ := fx.storedRow(id)
		if got.Status != "rejected" || got.RejectReason == nil || *got.RejectReason != string(reason) || got.LastError != lastError {
			t.Fatalf("row after dispatch: %s %v %q, want rejected %s %q", got.Status, got.RejectReason, got.LastError, reason, lastError)
		}
	}

	t.Run("muted after admission: rejected, never applied", func(t *testing.T) {
		row, id := admit(t)
		out := dispatcher(inbox.PeerInfo{Enabled: true, Connected: true, InboundMuted: true}).DispatchRow(context.Background(), row)
		if out != inbox.OutcomeRejected || applied.Load() != 0 {
			t.Fatalf("dispatch: %v with %d application(s), want rejected and none", out, applied.Load())
		}
		wantRejected(t, id, federation.InboxStatusPeerMuted, mutedMessage)
	})
	t.Run("filtered after admission: rejected, never applied", func(t *testing.T) {
		row, id := admit(t)
		out := dispatcher(inbox.PeerInfo{Enabled: true, Connected: true, InboundFilters: []string{"reactions"}}).DispatchRow(context.Background(), row)
		if out != inbox.OutcomeRejected || applied.Load() != 0 {
			t.Fatalf("dispatch: %v with %d application(s), want rejected and none", out, applied.Load())
		}
		wantRejected(t, id, federation.InboxStatusContentFiltered, filteredMessage)
	})
	t.Run("blocked and muted: the block wins", func(t *testing.T) {
		row, id := admit(t)
		out := dispatcher(inbox.PeerInfo{Connected: true, Blocked: true, InboundMuted: true}).DispatchRow(context.Background(), row)
		if out != inbox.OutcomeRejected || applied.Load() != 0 {
			t.Fatalf("dispatch: %v, want rejected", out)
		}
		wantRejected(t, id, federation.InboxStatusPeerDisabled, "peer blocked: an activity admitted before the block was not applied")
	})
	t.Run("cleared: new work is applied", func(t *testing.T) {
		row, id := admit(t)
		if out := dispatcher(inbox.PeerInfo{Enabled: true, Connected: true}).DispatchRow(context.Background(), row); out != inbox.OutcomeProcessed || applied.Load() != 1 {
			t.Fatalf("dispatch after clearing: %v, %d application(s)", out, applied.Load())
		}
		if got, _ := fx.storedRow(id); got.Status != "processed" {
			t.Fatalf("row: %s, want processed", got.Status)
		}
	})
}
