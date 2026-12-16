// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

package inbox_test

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/inbox"
)

// #1577: aa:Provenance through the real inbox and dispatcher. It is
// applied only for a peer with archival-1 AND original-transfer-1, its
// object must be the sender's own asset with aa:event about it, and the
// dispatcher hands it to the asset receiver (an AssetProvenanceReceiver),
// which keeps it as the peer's claim. The receiver is tested in assetingest
// (provenance_test.go) and twostack (asset_provenance_gate_test.go).

// provenanceMember is a valid aa:event about object.
func provenanceMember(object string) map[string]any {
	return map[string]any{federation.MemberArchivalEvent: map[string]any{
		"id": object + "/events/" + uuid.NewString(), "eventType": "transfer", "dateTime": "2026-12-16T10:00:00Z", "outcome": "success",
		"object": map[string]any{"asset": object, "version": object + "/versions/1", "contentUri": "cas://" + strings.Repeat("ab", 32)},
		"agents": []map[string]any{{"role": "executing-program", "software": map[string]string{"name": "artist-alley", "version": "0.12.0"}}},
	}}
}

type fakeProvenance struct {
	mu    sync.Mutex
	calls []string
	peers []uuid.UUID
	res   inbox.AssetScheduled
	err   error
}

func (p *fakeProvenance) ApplyAssetProvenance(_ context.Context, peerID uuid.UUID, env *federation.Envelope) (inbox.AssetScheduled, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.calls = append(p.calls, env.ID)
	p.peers = append(p.peers, peerID)
	return p.res, p.err
}

func (p *fakeProvenance) count() int { p.mu.Lock(); defer p.mu.Unlock(); return len(p.calls) }

func TestInbox_Provenance_AdmittedOnlyUnderBothProfiles(t *testing.T) {
	fx := newFixture(t)
	own := func() string { return fx.peerURL + "/assets/" + uuid.NewString() }
	cases := []struct {
		name   string
		caps   []string
		stored bool
	}{
		// Without archival-1 the type itself is an archival-1 activity:
		// refused before storage.
		{"no profile", nil, false},
		{"original-transfer-1 only", []string{federation.ProfileOriginalTransfer1}, false},
		// archival-1 alone: the member is valid, the type not applied:
		// recorded unsupported (§7.6).
		{"archival-1 only", []string{federation.ProfileArchival1, federation.ProfileShareLifecycle1}, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			fx.withProfiles(c.caps...)
			o := own()
			env := fx.shareEnvelope(federation.ActivityAAProvenance, "", o, provenanceMember(o))
			if rr := fx.postSingle(env); rr.Code != http.StatusUnprocessableEntity {
				t.Fatalf("status %d (%s), want 422", rr.Code, rr.Body.String())
			}
			if c.stored {
				fx.assertStoredUnsupported(activityIDOf(t, env), env)
			} else if n := fx.countRows(activityIDOf(t, env)); n != 0 {
				t.Fatalf("%d rows stored", n)
			}
		})
	}

	fx.withProfiles(assetProfiles...)
	o := own()
	for name, c := range map[string]struct {
		object  string
		members map[string]any
		reason  federation.InboxStatus
	}{
		"another instance's asset":      {"https://third.example/assets/x", provenanceMember("https://third.example/assets/x"), federation.InboxStatusInvalidMember},
		"an event about another object": {o, provenanceMember(own()), federation.InboxStatusArchivalInvalid},
		"another member beside aa:event": {o, func() map[string]any {
			m := provenanceMember(o)
			m["object_type"] = "Note"
			return m
		}(), federation.InboxStatusUnknownField},
		"no aa:event": {o, map[string]any{}, federation.InboxStatusArchivalInvalid},
	} {
		t.Run(name, func(t *testing.T) {
			env := fx.shareEnvelope(federation.ActivityAAProvenance, "", c.object, c.members)
			if rr := fx.postSingle(env); rr.Code != http.StatusBadRequest {
				t.Fatalf("status %d (%s)", rr.Code, rr.Body.String())
			}
			if n := fx.countRows(activityIDOf(t, env)); n != 0 {
				t.Fatalf("%d rows stored", n)
			}
			if last := fx.rejects.last(); last == nil || last.reason != c.reason {
				t.Errorf("last reject %+v, want %s", last, c.reason)
			}
		})
	}
	t.Run("batch: an eligible claim stored, a foreign one and a missing profile refused, unstored", func(t *testing.T) {
		o1, o2 := own(), own()
		good := fx.shareEnvelope(federation.ActivityAAProvenance, "", o1, provenanceMember(o1))
		foreign := fx.shareEnvelope(federation.ActivityAAProvenance, "", "https://third.example/assets/y", provenanceMember("https://third.example/assets/y"))
		res := fx.postBatch(good, foreign)
		if res[0].Status != "accepted" || res[1].Status != "rejected" || res[1].Reason != string(federation.InboxStatusInvalidMember) {
			t.Fatalf("batch: %+v", res)
		}
		if row, ok := fx.storedRow(activityIDOf(t, good)); !ok || row.Status != "pending" || row.ObjectKind != nil {
			t.Fatalf("stored %+v ok=%v", row, ok)
		}
		if n := fx.countRows(activityIDOf(t, foreign)); n != 0 {
			t.Fatalf("foreign claim stored: %d", n)
		}
		fx.withProfiles(federation.ProfileOriginalTransfer1)
		t.Cleanup(func() { fx.withProfiles(assetProfiles...) })
		missing := fx.shareEnvelope(federation.ActivityAAProvenance, "", o2, provenanceMember(o2))
		if res := fx.postBatch(missing); res[0].Status != "rejected" || res[0].Reason != string(federation.InboxStatusProfileNotNegotiated) {
			t.Fatalf("batch without archival-1: %+v", res)
		}
		if n := fx.countRows(activityIDOf(t, missing)); n != 0 {
			t.Fatalf("claim without the profile stored: %d", n)
		}
		fx.withProfiles(assetProfiles...)
	})
	t.Run("a valid claim is stored pending, singleton and batch", func(t *testing.T) {
		env := fx.shareEnvelope(federation.ActivityAAProvenance, "", o, provenanceMember(o))
		if rr := fx.postSingle(env); rr.Code != http.StatusAccepted {
			t.Fatalf("status %d (%s)", rr.Code, rr.Body.String())
		}
		if row, ok := fx.storedRow(activityIDOf(t, env)); !ok || row.Status != "pending" || row.ObjectKind != nil {
			t.Fatalf("stored %+v ok=%v; want pending with no local object reference", row, ok)
		}
		o2 := own()
		if res := fx.postBatch(fx.shareEnvelope(federation.ActivityAAProvenance, "", o2, provenanceMember(o2))); res[0].Status != "accepted" {
			t.Fatalf("batch: %+v", res[0])
		}
	})
}

func TestDispatch_Provenance_GoesToTheAssetReceiver(t *testing.T) {
	fx := newFixture(t)
	fx.withProfiles(assetProfiles...)
	dispatcher := func(p inbox.AssetProvenanceReceiver, caps []string) *inbox.Dispatcher {
		logger := slog.New(slog.NewTextHandler(io.Discard, nil))
		d := inbox.NewDispatcher(inbox.DispatcherConfig{Interval: time.Hour, BatchSize: 100, MaxAttempts: 5}, fx.q,
			func(_ context.Context, id uuid.UUID) (inbox.PeerInfo, error) {
				return inbox.PeerInfo{ID: id, InstanceURL: fx.peerURL, Enabled: true, Connected: true, Capabilities: caps}, nil
			}, nil, logger)
		d.SetRegistry(inbox.BuildRegistry(d, logger))
		d.SetLocalBaseURL(func(context.Context) string { return shareLocal })
		if p != nil {
			d.SetAssetProvenanceReceiver(p)
		}
		return d
	}
	stored := func(t *testing.T) (inbox.FederationInbox, string) {
		t.Helper()
		o := fx.peerURL + "/assets/" + uuid.NewString()
		env := fx.shareEnvelope(federation.ActivityAAProvenance, "", o, provenanceMember(o))
		if rr := fx.postSingle(env); rr.Code != http.StatusAccepted {
			t.Fatalf("post: %d %s", rr.Code, rr.Body.String())
		}
		row, _ := fx.storedRow(activityIDOf(t, env))
		return row, activityIDOf(t, env)
	}
	reload := func(t *testing.T, id string) inbox.FederationInbox {
		t.Helper()
		row, ok := fx.storedRow(id)
		if !ok {
			t.Fatal("row gone")
		}
		return row
	}
	reasonOf := func(r inbox.FederationInbox) string {
		if r.RejectReason == nil {
			return ""
		}
		return *r.RejectReason
	}

	t.Run("kept (or already kept): processed once", func(t *testing.T) {
		p := &fakeProvenance{res: inbox.AssetScheduled{RecordID: uuid.New()}}
		row, id := stored(t)
		if out := dispatcher(p, assetProfiles).DispatchRow(context.Background(), row); out != inbox.OutcomeProcessed {
			t.Fatalf("dispatch: %v (%s)", out, reload(t, id).LastError)
		}
		if p.count() != 1 || p.calls[0] != id || p.peers[0] != fx.peerID || reload(t, id).Status != "processed" {
			t.Fatalf("calls %v peers %v status %s", p.calls, p.peers, reload(t, id).Status)
		}
	})
	t.Run("a policy refusal is one opaque reason", func(t *testing.T) {
		p := &fakeProvenance{res: inbox.AssetScheduled{Reason: "provenance_refused"}, err: errors.New("the claim matches no received record held under a live grant")}
		row, id := stored(t)
		if out := dispatcher(p, assetProfiles).DispatchRow(context.Background(), row); out != inbox.OutcomeRejected {
			t.Fatalf("dispatch: %v", out)
		}
		if r := reload(t, id); reasonOf(r) != string(federation.InboxStatusUnsharedObject) {
			t.Fatalf("row %s %q", r.Status, reasonOf(r))
		}
	})
	t.Run("an id conflict is rejected as a replay", func(t *testing.T) {
		p := &fakeProvenance{res: inbox.AssetScheduled{Reason: "activity_conflict"}, err: errors.New("kept with another payload")}
		row, id := stored(t)
		if out := dispatcher(p, assetProfiles).DispatchRow(context.Background(), row); out != inbox.OutcomeRejected {
			t.Fatalf("dispatch: %v", out)
		}
		if r := reload(t, id); reasonOf(r) != string(federation.InboxStatusReplay) {
			t.Fatalf("reason %q", reasonOf(r))
		}
	})
	t.Run("a claim awaiting its record stays pending", func(t *testing.T) {
		p := &fakeProvenance{res: inbox.AssetScheduled{Retryable: true, Reason: "awaiting_record"}, err: errors.New("not held yet")}
		row, id := stored(t)
		if out := dispatcher(p, assetProfiles).DispatchRow(context.Background(), row); out != inbox.OutcomeFailed {
			t.Fatalf("dispatch: %v", out)
		}
		if r := reload(t, id); r.Status != "pending" || r.DispatchAttempts != 1 {
			t.Fatalf("row %s attempts %d", r.Status, r.DispatchAttempts)
		}
	})
	t.Run("no claim and no error is never processed", func(t *testing.T) {
		p := &fakeProvenance{}
		row, id := stored(t)
		if out := dispatcher(p, assetProfiles).DispatchRow(context.Background(), row); out != inbox.OutcomeRejected {
			t.Fatalf("dispatch: %v", out)
		}
		if r := reload(t, id); r.Status == "processed" {
			t.Fatal("processed without a claim")
		}
	})
	t.Run("an unwired receiver fails, never processed", func(t *testing.T) {
		row, id := stored(t)
		if out := dispatcher(nil, assetProfiles).DispatchRow(context.Background(), row); out != inbox.OutcomeFailed {
			t.Fatalf("dispatch: %v", out)
		}
		if r := reload(t, id); r.Status == "processed" {
			t.Fatal("processed without a receiver")
		}
	})
	t.Run("archival-1 dropped since receipt: profile_not_negotiated, the receiver never called", func(t *testing.T) {
		p := &fakeProvenance{res: inbox.AssetScheduled{RecordID: uuid.New()}}
		row, id := stored(t)
		if out := dispatcher(p, []string{federation.ProfileOriginalTransfer1}).DispatchRow(context.Background(), row); out != inbox.OutcomeRejected {
			t.Fatalf("dispatch: %v", out)
		}
		if r := reload(t, id); reasonOf(r) != string(federation.InboxStatusProfileNotNegotiated) || p.count() != 0 {
			t.Fatalf("reason %q calls %d", reasonOf(r), p.count())
		}
	})
	t.Run("a profile dropped since receipt: unsupported, the receiver never called", func(t *testing.T) {
		p := &fakeProvenance{res: inbox.AssetScheduled{RecordID: uuid.New()}}
		row, id := stored(t)
		if out := dispatcher(p, []string{federation.ProfileArchival1}).DispatchRow(context.Background(), row); out != inbox.OutcomeRejected {
			t.Fatalf("dispatch: %v", out)
		}
		if r := reload(t, id); reasonOf(r) != string(federation.InboxStatusUnsupportedActivity) || p.count() != 0 {
			t.Fatalf("reason %q calls %d", reasonOf(r), p.count())
		}
	})
}
