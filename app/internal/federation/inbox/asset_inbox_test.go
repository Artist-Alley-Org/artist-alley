// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

package inbox_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/inbox"
)

// #1574: aa:AssetVersion through the real inbox and dispatcher. It is
// applied only for a peer with archival-1 AND original-transfer-1, its
// object must be the sender's own asset, and the dispatcher hands it to
// the asset receiver (an AssetScheduler) and transfers nothing itself.
// The receiver and its worker against a real origin are tested in
// assetingest (worker_test.go) and twostack.

var assetProfiles = []string{federation.ProfileArchival1, federation.ProfileOriginalTransfer1}

// assetMember is a valid archival-1 aa:asset member naming object.
func assetMember(object string) map[string]any {
	hash := strings.Repeat("ab", 32)
	return map[string]any{federation.MemberArchivalAsset: map[string]any{
		"id":      object,
		"version": map[string]any{"id": object + "/versions/1", "number": 1, "created": "2026-11-20T10:00:00Z", "predecessor": nil},
		"files": []map[string]any{{"role": "original", "contentUri": "cas://" + hash,
			"checksums": []map[string]string{{"algorithm": "sha256", "value": hash}}, "size": 3, "mediaType": "image/png"}},
		"sensitivity": "public", "mature": false,
	}}
}

func (fx *fixture) assetEnvelope(object string, members map[string]any) []byte {
	fx.t.Helper()
	if object == "" {
		object = fx.peerURL + "/assets/" + uuid.NewString()
	}
	if members == nil {
		members = assetMember(object)
	}
	return fx.shareEnvelope(federation.ActivityAAAssetVersion, "", object, members)
}

// fakeScheduler records every call and answers with res / err.
type fakeScheduler struct {
	mu    sync.Mutex
	calls []string // activity ids
	peers []uuid.UUID
	types []federation.ActivityType // the type each announcement was handed over as
	res   inbox.AssetScheduled
	err   error
}

func (s *fakeScheduler) ScheduleAsset(_ context.Context, peerID uuid.UUID, env *federation.Envelope) (inbox.AssetScheduled, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls = append(s.calls, env.ID)
	s.peers = append(s.peers, peerID)
	s.types = append(s.types, env.Type)
	return s.res, s.err
}

func (s *fakeScheduler) count() int { s.mu.Lock(); defer s.mu.Unlock(); return len(s.calls) }

func TestInbox_AssetVersion_AppliedOnlyUnderBothProfiles(t *testing.T) {
	fx := newFixture(t)
	cases := []struct {
		name   string
		caps   []string
		status int
		stored bool
	}{
		// aa:asset without archival-1: a profile member, refused unstored.
		{"no profile", nil, http.StatusUnprocessableEntity, false},
		{"original-transfer-1 only", []string{federation.ProfileOriginalTransfer1}, http.StatusUnprocessableEntity, false},
		// archival-1 alone: the member is valid but the type is not
		// applied, so it is recorded unsupported (§7.6).
		{"archival-1 only", []string{federation.ProfileArchival1, federation.ProfileShareLifecycle1}, http.StatusUnprocessableEntity, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			fx.withProfiles(c.caps...)
			env := fx.assetEnvelope("", nil)
			if rr := fx.postSingle(env); rr.Code != c.status {
				t.Fatalf("status %d (%s), want %d", rr.Code, rr.Body.String(), c.status)
			}
			if c.stored {
				fx.assertStoredUnsupported(activityIDOf(t, env), env)
			} else if n := fx.countRows(activityIDOf(t, env)); n != 0 {
				t.Fatalf("%d rows stored", n)
			}
		})
	}
	t.Run("both profiles", func(t *testing.T) {
		fx.withProfiles(assetProfiles...)
		env := fx.assetEnvelope("", nil)
		if rr := fx.postSingle(env); rr.Code != http.StatusAccepted {
			t.Fatalf("status %d (%s)", rr.Code, rr.Body.String())
		}
		row, ok := fx.storedRow(activityIDOf(t, env))
		if !ok || row.Status != "pending" || row.ObjectKind != nil {
			t.Fatalf("stored %+v ok=%v; want pending with no local object reference", row, ok)
		}
		if res := fx.postBatch(fx.assetEnvelope("", nil)); res[0].Status != "accepted" {
			t.Fatalf("batch: %+v", res[0])
		}
	})
}

func TestInbox_AssetVersion_RefusesForeignObjectAndBadMembers(t *testing.T) {
	fx := newFixture(t)
	fx.withProfiles(assetProfiles...)
	other := "https://third.example/assets/" + uuid.NewString()
	own := fx.peerURL + "/assets/" + uuid.NewString()
	noAsset := map[string]any{}
	extra := assetMember(own)
	extra["content"] = "not an asset member"
	cases := []struct {
		name   string
		env    []byte
		status int
		reason federation.InboxStatus
	}{
		{"another instance's asset", fx.assetEnvelope(other, nil), http.StatusBadRequest, federation.InboxStatusInvalidMember},
		{"this receiver's own asset", fx.assetEnvelope(shareLocal+"/assets/"+uuid.NewString(), nil), http.StatusBadRequest, federation.InboxStatusInvalidMember},
		{"aa:asset names another object", fx.assetEnvelope(own, assetMember(fx.peerURL+"/assets/"+uuid.NewString())),
			http.StatusBadRequest, federation.InboxStatusArchivalInvalid},
		{"no aa:asset", fx.assetEnvelope(own, noAsset), http.StatusBadRequest, federation.InboxStatusArchivalInvalid},
		{"an undefined member", fx.assetEnvelope(own, extra), http.StatusBadRequest, federation.InboxStatusUnknownField},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if rr := fx.postSingle(c.env); rr.Code != c.status {
				t.Fatalf("status %d (%s), want %d", rr.Code, rr.Body.String(), c.status)
			}
			if n := fx.countRows(activityIDOf(t, c.env)); n != 0 {
				t.Fatalf("%d rows stored for a refused envelope", n)
			}
			if last := fx.rejects.last(); last == nil || last.reason != c.reason {
				t.Errorf("last reject audited %+v, want %s", last, c.reason)
			}
		})
	}
}

func TestDispatch_AssetVersion_SchedulesWithoutTransferring(t *testing.T) {
	fx := newFixture(t)
	fx.withProfiles(assetProfiles...)
	caps := assetProfiles
	dispatcher := func(s inbox.AssetScheduler) *inbox.Dispatcher {
		logger := slog.New(slog.NewTextHandler(io.Discard, nil))
		d := inbox.NewDispatcher(inbox.DispatcherConfig{Interval: time.Hour, BatchSize: 100, MaxAttempts: 5}, fx.q,
			func(_ context.Context, id uuid.UUID) (inbox.PeerInfo, error) {
				return inbox.PeerInfo{ID: id, InstanceURL: fx.peerURL, Enabled: true, Connected: true, Capabilities: caps}, nil
			}, nil, logger)
		d.SetRegistry(inbox.BuildRegistry(d, logger))
		d.SetLocalBaseURL(func(context.Context) string { return shareLocal })
		if s != nil {
			d.SetAssetScheduler(s)
		}
		return d
	}
	stored := func(t *testing.T) (inbox.FederationInbox, string) {
		t.Helper()
		env := fx.assetEnvelope("", nil)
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

	t.Run("a scheduled import marks the row processed once", func(t *testing.T) {
		s := &fakeScheduler{res: inbox.AssetScheduled{RecordID: uuid.New(), State: "pending"}}
		row, id := stored(t)
		if out := dispatcher(s).DispatchRow(context.Background(), row); out != inbox.OutcomeProcessed {
			t.Fatalf("dispatch: %v (%s)", out, reload(t, id).LastError)
		}
		if s.count() != 1 || s.calls[0] != id || s.peers[0] != fx.peerID || s.types[0] != federation.ActivityAAAssetVersion {
			t.Fatalf("scheduler calls %v peers %v types %v", s.calls, s.peers, s.types)
		}
		if r := reload(t, id); r.Status != "processed" {
			t.Fatalf("row %s", r.Status)
		}
	})

	t.Run("a redelivery is answered from the stored row and schedules nothing", func(t *testing.T) {
		s := &fakeScheduler{res: inbox.AssetScheduled{RecordID: uuid.New(), State: "pending"}}
		env := fx.assetEnvelope("", nil)
		if rr := fx.postSingle(env); rr.Code != http.StatusAccepted {
			t.Fatalf("post: %d", rr.Code)
		}
		id := activityIDOf(t, env)
		d := dispatcher(s)
		if out := d.DispatchRow(context.Background(), reload(t, id)); out != inbox.OutcomeProcessed {
			t.Fatalf("dispatch: %v", out)
		}
		for i := 0; i < 3; i++ {
			if rr := fx.postSingle(env); rr.Code != http.StatusOK {
				t.Fatalf("redelivery %d: %d", i, rr.Code)
			}
		}
		if r := reload(t, id); fx.countRows(id) != 1 || r.Status != "processed" || s.count() != 1 {
			t.Fatalf("rows %d (%s), scheduler calls %d", fx.countRows(id), r.Status, s.count())
		}
	})

	t.Run("a refusal the receiver recorded on a record is processed", func(t *testing.T) {
		s := &fakeScheduler{res: inbox.AssetScheduled{RecordID: uuid.New(), State: "rejected", Reason: "no_inbound_grant"},
			err: errors.New("no grant")}
		row, id := stored(t)
		if out := dispatcher(s).DispatchRow(context.Background(), row); out != inbox.OutcomeProcessed {
			t.Fatalf("dispatch: %v", out)
		}
		if r := reload(t, id); r.Status != "processed" {
			t.Fatalf("row %s", r.Status)
		}
	})

	t.Run("a refusal without a record is rejected with its reason", func(t *testing.T) {
		s := &fakeScheduler{res: inbox.AssetScheduled{State: "rejected", Reason: "foreign_origin"}, err: errors.New("not the peer's asset")}
		row, id := stored(t)
		if out := dispatcher(s).DispatchRow(context.Background(), row); out != inbox.OutcomeRejected {
			t.Fatalf("dispatch: %v", out)
		}
		r := reload(t, id)
		if r.Status != "rejected" || r.RejectReason == nil || *r.RejectReason != string(federation.InboxStatusInvalidObject) ||
			!strings.Contains(r.LastError, "foreign_origin") {
			t.Fatalf("row %s %v %q", r.Status, r.RejectReason, r.LastError)
		}
	})

	t.Run("a transient failure stays pending for the dispatcher's retry", func(t *testing.T) {
		s := &fakeScheduler{res: inbox.AssetScheduled{Retryable: true, Reason: "storage_error"}, err: errors.New("db blip")}
		row, id := stored(t)
		if out := dispatcher(s).DispatchRow(context.Background(), row); out != inbox.OutcomeFailed {
			t.Fatalf("dispatch: %v", out)
		}
		if r := reload(t, id); r.Status != "pending" || r.DispatchAttempts != 1 {
			t.Fatalf("row %s attempts %d", r.Status, r.DispatchAttempts)
		}
	})

	t.Run("an unwired receiver fails, never processed", func(t *testing.T) {
		row, id := stored(t)
		if out := dispatcher(nil).DispatchRow(context.Background(), row); out != inbox.OutcomeFailed {
			t.Fatalf("dispatch: %v", out)
		}
		if r := reload(t, id); r.Status == "processed" {
			t.Fatal("processed without a receiver")
		}
	})

	t.Run("a profile gone by dispatch time schedules nothing", func(t *testing.T) {
		s := &fakeScheduler{res: inbox.AssetScheduled{RecordID: uuid.New(), State: "pending"}}
		row, id := stored(t)
		caps = []string{federation.ProfileArchival1}
		defer func() { caps = assetProfiles }()
		if out := dispatcher(s).DispatchRow(context.Background(), row); out != inbox.OutcomeRejected {
			t.Fatalf("dispatch: %v", out)
		}
		r := reload(t, id)
		if r.RejectReason == nil || *r.RejectReason != string(federation.InboxStatusUnsupportedActivity) || s.count() != 0 {
			t.Fatalf("reason %v, scheduler calls %d", r.RejectReason, s.count())
		}
	})
	// §16.3 (#1574): a row stored while the peer had archival-1, dispatched
	// after the profile is gone from its stored intersection, ends
	// profile_not_negotiated before anything is scheduled; with archival-1
	// but without original-transfer-1 the secondary gate stays unsupported.
	t.Run("archival-1 gone since receipt: profile_not_negotiated, nothing scheduled", func(t *testing.T) {
		for name, c := range map[string]struct {
			caps   []string
			reason federation.InboxStatus
		}{
			"no profile":               {nil, federation.InboxStatusProfileNotNegotiated},
			"original-transfer-1 only": {[]string{federation.ProfileOriginalTransfer1}, federation.InboxStatusProfileNotNegotiated},
			"archival-1 only":          {[]string{federation.ProfileArchival1}, federation.InboxStatusUnsupportedActivity},
		} {
			caps = assetProfiles
			s := &fakeScheduler{res: inbox.AssetScheduled{RecordID: uuid.New(), State: "pending"}}
			row, id := stored(t)
			caps = c.caps
			if out := dispatcher(s).DispatchRow(context.Background(), row); out != inbox.OutcomeRejected {
				t.Fatalf("%s: dispatch %v", name, out)
			}
			if r := reload(t, id); r.Status != "rejected" || r.RejectReason == nil || *r.RejectReason != string(c.reason) || s.count() != 0 {
				t.Fatalf("%s: row %s %v, scheduler calls %d", name, r.Status, r.RejectReason, s.count())
			}
		}
		caps = assetProfiles
	})
	// §17.9.2 (#1574): a stored row is validated again at dispatch, so one
	// whose stored envelope is addressed to an actor (a row kept before the
	// rule; here its stored envelope rewritten) is rejected
	// unsupported_activity before the receiver is asked.
	t.Run("a stored row addressed to an actor is rejected before the receiver", func(t *testing.T) {
		s := &fakeScheduler{res: inbox.AssetScheduled{RecordID: uuid.New(), State: "pending"}}
		row, id := stored(t)
		if _, err := fx.pool.Exec(context.Background(),
			`UPDATE federation_inbox SET envelope_json = jsonb_set(envelope_json, '{to}', $2::jsonb) WHERE activity_uri = $1`,
			id, `["`+shareLocal+`/users/bob"]`); err != nil {
			t.Fatal(err)
		}
		row = reload(t, id)
		if out := dispatcher(s).DispatchRow(context.Background(), row); out != inbox.OutcomeRejected {
			t.Fatalf("dispatch: %v", out)
		}
		if r := reload(t, id); r.Status != "rejected" || r.RejectReason == nil ||
			*r.RejectReason != string(federation.InboxStatusUnsupportedActivity) || s.count() != 0 {
			t.Fatalf("row %s %v, scheduler calls %d", r.Status, r.RejectReason, s.count())
		}
	})
	// A row the dispatcher opened as sealed (one stored before the receipt
	// rule, or otherwise resumed) is refused by the handler, as an asset
	// Update and a withdrawal are: the receiver is never asked. The same
	// envelope in plaintext is scheduled.
	t.Run("one opened as sealed is refused, the receiver never asked", func(t *testing.T) {
		env, err := federation.Unmarshal(fx.assetEnvelope("", nil))
		if err != nil {
			t.Fatal(err)
		}
		s := &fakeScheduler{res: inbox.AssetScheduled{RecordID: uuid.New(), State: "pending"}}
		version := inbox.AssetVersionHandler(dispatcher(s))
		out, reason, _, err := version(context.Background(), env, fx.peerID, fx.peerURL, inbox.FederationInbox{WasEncrypted: true})
		if out != inbox.OutcomeRejected || reason != federation.InboxStatusUnsupportedActivity || err == nil || s.count() != 0 {
			t.Fatalf("sealed: %v %s %v, scheduler calls %d", out, reason, err, s.count())
		}
		if out, _, _, err := version(context.Background(), env, fx.peerID, fx.peerURL, inbox.FederationInbox{}); out != inbox.OutcomeProcessed || err != nil || s.count() != 1 {
			t.Fatalf("the same aa:AssetVersion in plaintext: %v %v, scheduler calls %d", out, err, s.count())
		}
	})
}

// #1574 (§17.1, §17.8): a plaintext Create of an asset, a Create carrying
// aa:asset, through the real inbox and dispatcher. It is admitted exactly
// where aa:AssetVersion is applied, stored with no local object reference
// (a comment Create's object must be a local row), and handed to the asset
// receiver as a Create, never to the comment path. A sealed one is not
// applied: unknown_object at receipt (its clear object is not a local
// row) and, were its plaintext to carry aa:asset, unsupported_activity at
// dispatch with nothing scheduled.
func (fx *fixture) assetCreateEnvelope(object string, members map[string]any) []byte {
	fx.t.Helper()
	if object == "" {
		object = fx.peerURL + "/assets/" + uuid.NewString()
	}
	if members == nil {
		members = assetMember(object)
	}
	return fx.shareEnvelope(federation.ActivityCreate, "", object, members)
}

func TestInbox_AssetCreate_ReceivedAsAnAssetAnnouncement(t *testing.T) {
	fx := newFixture(t)
	t.Run("admitted only where aa:AssetVersion is applied, with no local object", func(t *testing.T) {
		for _, c := range []struct {
			name   string
			caps   []string
			stored bool
			reason federation.InboxStatus
		}{
			{"no profile", nil, false, federation.InboxStatusProfileNotNegotiated},
			{"archival-1 only", []string{federation.ProfileArchival1, federation.ProfileShareLifecycle1}, true, federation.InboxStatusUnsupportedActivity},
		} {
			fx.withProfiles(c.caps...)
			env := fx.assetCreateEnvelope("", nil)
			rr := fx.postSingle(env)
			if rr.Code != http.StatusUnprocessableEntity {
				t.Fatalf("%s: status %d (%s), want 422", c.name, rr.Code, rr.Body.String())
			}
			assertReasonInBody(t, rr.Body.Bytes(), c.reason)
			if c.stored {
				fx.assertStoredUnsupported(activityIDOf(t, env), env)
			} else if n := fx.countRows(activityIDOf(t, env)); n != 0 {
				t.Fatalf("%s: %d rows stored", c.name, n)
			}
		}
		fx.withProfiles(assetProfiles...)
		env := fx.assetCreateEnvelope("", nil)
		if rr := fx.postSingle(env); rr.Code != http.StatusAccepted {
			t.Fatalf("status %d (%s)", rr.Code, rr.Body.String())
		}
		row, ok := fx.storedRow(activityIDOf(t, env))
		if !ok || row.Status != "pending" || row.ObjectKind != nil || row.ActivityType != string(federation.ActivityCreate) {
			t.Fatalf("stored %+v ok=%v; want a pending Create with no local object reference", row, ok)
		}
		if res := fx.postBatch(fx.assetCreateEnvelope("", nil)); res[0].Status != "accepted" {
			t.Fatalf("batch: %+v", res[0])
		}
	})
	t.Run("refused: a comment member beside aa:asset, another instance's asset, sealed", func(t *testing.T) {
		fx.withProfiles(assetProfiles...)
		own := fx.peerURL + "/assets/" + uuid.NewString()
		withNote := assetMember(own)
		withNote[federation.MemberObjectType] = federation.CommentObjectType
		for _, c := range []struct {
			name   string
			env    []byte
			status int
			reason federation.InboxStatus
		}{
			{"object_type beside aa:asset", fx.assetCreateEnvelope(own, withNote), http.StatusBadRequest, federation.InboxStatusUnknownField},
			{"another instance's asset", fx.assetCreateEnvelope("https://third.example/assets/"+uuid.NewString(), nil), http.StatusBadRequest, federation.InboxStatusInvalidMember},
			{"sealed, its clear object not a local row", fx.sealedArchivalEnvelope(federation.ActivityCreate), http.StatusNotFound, federation.InboxStatusUnknownObject},
		} {
			if rr := fx.postSingle(c.env); rr.Code != c.status {
				t.Fatalf("%s: status %d (%s), want %d", c.name, rr.Code, rr.Body.String(), c.status)
			}
			if n := fx.countRows(activityIDOf(t, c.env)); n != 0 {
				t.Fatalf("%s: %d rows stored", c.name, n)
			}
			if last := fx.rejects.last(); last == nil || last.reason != c.reason {
				t.Errorf("%s: last reject audited %+v, want %s", c.name, last, c.reason)
			}
		}
	})

	caps := assetProfiles
	dispatcher := func(s inbox.AssetScheduler) *inbox.Dispatcher {
		logger := slog.New(slog.NewTextHandler(io.Discard, nil))
		d := inbox.NewDispatcher(inbox.DispatcherConfig{Interval: time.Hour, BatchSize: 100, MaxAttempts: 5}, fx.q,
			func(_ context.Context, id uuid.UUID) (inbox.PeerInfo, error) {
				return inbox.PeerInfo{ID: id, InstanceURL: fx.peerURL, Enabled: true, Connected: true, Capabilities: caps}, nil
			}, nil, logger)
		d.SetRegistry(inbox.BuildRegistry(d, logger))
		d.SetLocalBaseURL(func(context.Context) string { return shareLocal })
		d.SetAssetScheduler(s)
		return d
	}
	stored := func(t *testing.T) (inbox.FederationInbox, string) {
		t.Helper()
		fx.withProfiles(assetProfiles...)
		env := fx.assetCreateEnvelope("", nil)
		if rr := fx.postSingle(env); rr.Code != http.StatusAccepted {
			t.Fatalf("post: %d %s", rr.Code, rr.Body.String())
		}
		row, _ := fx.storedRow(activityIDOf(t, env))
		return row, activityIDOf(t, env)
	}
	t.Run("dispatched to the asset receiver as a Create", func(t *testing.T) {
		s := &fakeScheduler{res: inbox.AssetScheduled{RecordID: uuid.New(), State: "pending"}}
		row, id := stored(t)
		if out := dispatcher(s).DispatchRow(context.Background(), row); out != inbox.OutcomeProcessed {
			t.Fatalf("dispatch: %v", out)
		}
		if s.count() != 1 || s.calls[0] != id || s.peers[0] != fx.peerID || s.types[0] != federation.ActivityCreate {
			t.Fatalf("scheduler calls %v peers %v types %v", s.calls, s.peers, s.types)
		}
		if r, _ := fx.storedRow(id); r.Status != "processed" {
			t.Fatalf("row %s", r.Status)
		}
	})
	t.Run("original-transfer-1 gone since receipt: unsupported, nothing scheduled", func(t *testing.T) {
		s := &fakeScheduler{res: inbox.AssetScheduled{RecordID: uuid.New(), State: "pending"}}
		row, id := stored(t)
		caps = []string{federation.ProfileArchival1}
		defer func() { caps = assetProfiles }()
		if out := dispatcher(s).DispatchRow(context.Background(), row); out != inbox.OutcomeRejected {
			t.Fatalf("dispatch: %v", out)
		}
		if r, _ := fx.storedRow(id); r.RejectReason == nil || *r.RejectReason != string(federation.InboxStatusUnsupportedActivity) || s.count() != 0 {
			t.Fatalf("reason %v, scheduler calls %d", r.RejectReason, s.count())
		}
	})
	t.Run("a plaintext asset member from a sealed delivery is not applied", func(t *testing.T) {
		env, err := federation.Unmarshal(fx.assetCreateEnvelope("", nil))
		if err != nil {
			t.Fatal(err)
		}
		s := &fakeScheduler{res: inbox.AssetScheduled{RecordID: uuid.New(), State: "pending"}}
		create := inbox.CommentHandler(dispatcher(s))
		out, reason, _, err := create(context.Background(), env, fx.peerID, fx.peerURL, inbox.FederationInbox{WasEncrypted: true})
		if out != inbox.OutcomeRejected || reason != federation.InboxStatusUnsupportedActivity || err == nil || s.count() != 0 {
			t.Fatalf("sealed: %v %s %v, scheduler calls %d", out, reason, err, s.count())
		}
		if out, _, _, err := create(context.Background(), env, fx.peerID, fx.peerURL, inbox.FederationInbox{}); out != inbox.OutcomeProcessed || err != nil ||
			s.count() != 1 || s.types[0] != federation.ActivityCreate {
			t.Fatalf("the same Create in plaintext: %v %v, scheduler types %v", out, err, s.types)
		}
	})
}

// #1575: an origin's Delete of its asset carrying aa:tombstone is
// admitted under archival-1 and handed to the asset receiver (an
// AssetWithdrawer), never to the comment path.

func tombstoneMember(object string) map[string]any {
	hash := strings.Repeat("ab", 32)
	return map[string]any{federation.MemberArchivalTombstone: map[string]any{
		"id": object, "formerType": "aa:Asset", "deleted": "2026-11-21T09:00:00Z", "lastVersion": object + "/versions/1",
		"files": []map[string]any{{"role": "original", "contentUri": "cas://" + hash,
			"checksums": []map[string]string{{"algorithm": "sha256", "value": hash}}}},
	}}
}

type fakeWithdrawer struct {
	mu    sync.Mutex
	calls []string
	peers []uuid.UUID
	res   inbox.AssetScheduled
	err   error
}

func (w *fakeWithdrawer) WithdrawAsset(_ context.Context, peerID uuid.UUID, env *federation.Envelope) (inbox.AssetScheduled, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.calls = append(w.calls, env.ID)
	w.peers = append(w.peers, peerID)
	return w.res, w.err
}

func (w *fakeWithdrawer) count() int { w.mu.Lock(); defer w.mu.Unlock(); return len(w.calls) }

func TestInbox_AssetWithdrawal_AdmittedOnlyUnderArchival(t *testing.T) {
	fx := newFixture(t)
	own := func() string { return fx.peerURL + "/assets/" + uuid.NewString() }
	fx.withProfiles()
	o := own()
	env := fx.shareEnvelope(federation.ActivityDelete, "", o, tombstoneMember(o))
	if rr := fx.postSingle(env); rr.Code != http.StatusUnprocessableEntity {
		t.Fatalf("without archival-1: %d (%s)", rr.Code, rr.Body.String())
	}
	if n := fx.countRows(activityIDOf(t, env)); n != 0 {
		t.Fatalf("%d rows stored without archival-1", n)
	}

	fx.withProfiles(assetProfiles...)
	for name, c := range map[string]struct {
		object  string
		members map[string]any
		reason  federation.InboxStatus
	}{
		"another instance's asset":      {"https://third.example/assets/x", tombstoneMember("https://third.example/assets/x"), federation.InboxStatusInvalidMember},
		"a tombstone of another object": {o, tombstoneMember(own()), federation.InboxStatusArchivalInvalid},
		"object_type beside it": {o, func() map[string]any {
			m := tombstoneMember(o)
			m["object_type"] = "Note"
			return m
		}(), federation.InboxStatusUnknownField},
	} {
		t.Run(name, func(t *testing.T) {
			env := fx.shareEnvelope(federation.ActivityDelete, "", c.object, c.members)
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
	env = fx.shareEnvelope(federation.ActivityDelete, "", o, tombstoneMember(o))
	if rr := fx.postSingle(env); rr.Code != http.StatusAccepted {
		t.Fatalf("a valid withdrawal: %d (%s)", rr.Code, rr.Body.String())
	}
	if row, ok := fx.storedRow(activityIDOf(t, env)); !ok || row.Status != "pending" {
		t.Fatalf("stored %+v ok=%v", row, ok)
	}
}

func TestDispatch_AssetWithdrawal_GoesToTheAssetReceiver(t *testing.T) {
	fx := newFixture(t)
	fx.withProfiles(assetProfiles...)
	dispatcher := func(w inbox.AssetWithdrawer) *inbox.Dispatcher {
		logger := slog.New(slog.NewTextHandler(io.Discard, nil))
		d := inbox.NewDispatcher(inbox.DispatcherConfig{Interval: time.Hour, BatchSize: 100, MaxAttempts: 5}, fx.q,
			func(_ context.Context, id uuid.UUID) (inbox.PeerInfo, error) {
				return inbox.PeerInfo{ID: id, InstanceURL: fx.peerURL, Enabled: true, Connected: true, Capabilities: assetProfiles}, nil
			}, nil, logger)
		d.SetRegistry(inbox.BuildRegistry(d, logger))
		d.SetLocalBaseURL(func(context.Context) string { return shareLocal })
		// No SocialPoster: a withdrawal never reaches the comment path.
		if w != nil {
			d.SetAssetWithdrawer(w)
		}
		return d
	}
	stored := func(t *testing.T) (inbox.FederationInbox, string) {
		t.Helper()
		o := fx.peerURL + "/assets/" + uuid.NewString()
		env := fx.shareEnvelope(federation.ActivityDelete, "", o, tombstoneMember(o))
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

	t.Run("applied: processed once", func(t *testing.T) {
		w := &fakeWithdrawer{res: inbox.AssetScheduled{RecordID: uuid.New(), State: "withdrawn"}}
		row, id := stored(t)
		if out := dispatcher(w).DispatchRow(context.Background(), row); out != inbox.OutcomeProcessed {
			t.Fatalf("dispatch: %v (%s)", out, reload(t, id).LastError)
		}
		if w.count() != 1 || w.calls[0] != id || w.peers[0] != fx.peerID || reload(t, id).Status != "processed" {
			t.Fatalf("calls %v peers %v status %s", w.calls, w.peers, reload(t, id).Status)
		}
	})
	t.Run("a refusal is rejected with its reason", func(t *testing.T) {
		w := &fakeWithdrawer{res: inbox.AssetScheduled{Reason: "foreign_origin"}, err: errors.New("not the peer's asset")}
		row, id := stored(t)
		if out := dispatcher(w).DispatchRow(context.Background(), row); out != inbox.OutcomeRejected {
			t.Fatalf("dispatch: %v", out)
		}
		r := reload(t, id)
		if r.RejectReason == nil || *r.RejectReason != string(federation.InboxStatusInvalidObject) {
			t.Fatalf("row %s %v", r.Status, r.RejectReason)
		}
	})
	t.Run("a profile refusal is rejected as such", func(t *testing.T) {
		w := &fakeWithdrawer{res: inbox.AssetScheduled{Reason: "profile_not_negotiated"}, err: errors.New("no original-transfer-1")}
		row, id := stored(t)
		if out := dispatcher(w).DispatchRow(context.Background(), row); out != inbox.OutcomeRejected {
			t.Fatalf("dispatch: %v", out)
		}
		if r := reload(t, id); r.RejectReason == nil || *r.RejectReason != string(federation.InboxStatusProfileNotNegotiated) {
			t.Fatalf("reason %v", r.RejectReason)
		}
	})
	t.Run("a transient failure stays pending", func(t *testing.T) {
		w := &fakeWithdrawer{res: inbox.AssetScheduled{Retryable: true, Reason: "storage_error"}, err: errors.New("db blip")}
		row, id := stored(t)
		if out := dispatcher(w).DispatchRow(context.Background(), row); out != inbox.OutcomeFailed {
			t.Fatalf("dispatch: %v", out)
		}
		if r := reload(t, id); r.Status != "pending" || r.DispatchAttempts != 1 {
			t.Fatalf("row %s attempts %d", r.Status, r.DispatchAttempts)
		}
	})
	// As for an asset Update: a withdrawal the dispatcher opened as sealed
	// is refused and never reaches the peer-wide receiver; in plaintext it
	// is still applied.
	t.Run("one opened as sealed is refused, the receiver never asked", func(t *testing.T) {
		o := fx.peerURL + "/assets/" + uuid.NewString()
		env, err := federation.Unmarshal(fx.shareEnvelope(federation.ActivityDelete, "", o, tombstoneMember(o)))
		if err != nil {
			t.Fatal(err)
		}
		w := &fakeWithdrawer{res: inbox.AssetScheduled{RecordID: uuid.New(), State: "withdrawn"}}
		del := inbox.DeleteHandler(dispatcher(w))
		out, reason, _, err := del(context.Background(), env, fx.peerID, fx.peerURL, inbox.FederationInbox{WasEncrypted: true})
		if out != inbox.OutcomeRejected || reason != federation.InboxStatusUnsupportedActivity || w.count() != 0 || err == nil ||
			err.Error() != "a withdrawal of an asset is applied only in plaintext: a sealed one has one recipient, a received asset the peer's grant audience" {
			t.Fatalf("sealed: %v %s %v, receiver calls %d", out, reason, err, w.count())
		}
		if out, _, _, err := del(context.Background(), env, fx.peerID, fx.peerURL, inbox.FederationInbox{}); out != inbox.OutcomeProcessed || err != nil || w.count() != 1 {
			t.Fatalf("the same withdrawal in plaintext: %v %v, receiver calls %d", out, err, w.count())
		}
	})
	t.Run("an unwired receiver fails, never processed", func(t *testing.T) {
		row, id := stored(t)
		if out := dispatcher(nil).DispatchRow(context.Background(), row); out != inbox.OutcomeFailed {
			t.Fatalf("dispatch: %v", out)
		}
		if r := reload(t, id); r.Status == "processed" {
			t.Fatal("processed without a receiver")
		}
	})
}

// #1575: an origin's Update of its asset carrying aa:asset (its mature and
// aiProvenance flags) is admitted under archival-1 and handed to the asset
// receiver (an AssetFlagUpdater), never to the comment path; an edit of a
// comment is unchanged (social_test.go).

type fakeFlagUpdater struct {
	mu    sync.Mutex
	calls []string
	peers []uuid.UUID
	res   inbox.AssetScheduled
	err   error
}

func (u *fakeFlagUpdater) UpdateAssetFlags(_ context.Context, peerID uuid.UUID, env *federation.Envelope) (inbox.AssetScheduled, error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.calls = append(u.calls, env.ID)
	u.peers = append(u.peers, peerID)
	return u.res, u.err
}

func (u *fakeFlagUpdater) count() int { u.mu.Lock(); defer u.mu.Unlock(); return len(u.calls) }

func TestInbox_AssetFlagUpdate_AdmittedOnlyUnderArchival(t *testing.T) {
	fx := newFixture(t)
	own := func() string { return fx.peerURL + "/assets/" + uuid.NewString() }
	fx.withProfiles()
	o := own()
	env := fx.shareEnvelope(federation.ActivityUpdate, "", o, assetMember(o))
	if rr := fx.postSingle(env); rr.Code != http.StatusUnprocessableEntity {
		t.Fatalf("without archival-1: %d (%s)", rr.Code, rr.Body.String())
	}
	if n := fx.countRows(activityIDOf(t, env)); n != 0 {
		t.Fatalf("%d rows stored without archival-1", n)
	}
	fx.withProfiles(assetProfiles...)
	for name, c := range map[string]struct {
		object  string
		members map[string]any
		reason  federation.InboxStatus
	}{
		"another instance's asset":  {"https://third.example/assets/x", assetMember("https://third.example/assets/x"), federation.InboxStatusInvalidMember},
		"a member of another asset": {o, assetMember(own()), federation.InboxStatusArchivalInvalid},
		"content beside it": {o, func() map[string]any {
			m := assetMember(o)
			m["content"] = "edited"
			return m
		}(), federation.InboxStatusUnknownField},
	} {
		t.Run(name, func(t *testing.T) {
			env := fx.shareEnvelope(federation.ActivityUpdate, "", c.object, c.members)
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
	env = fx.shareEnvelope(federation.ActivityUpdate, "", o, assetMember(o))
	if rr := fx.postSingle(env); rr.Code != http.StatusAccepted {
		t.Fatalf("a valid asset Update: %d (%s)", rr.Code, rr.Body.String())
	}
	if row, ok := fx.storedRow(activityIDOf(t, env)); !ok || row.Status != "pending" {
		t.Fatalf("stored %+v ok=%v", row, ok)
	}
}

func TestDispatch_AssetFlagUpdate_GoesToTheAssetReceiver(t *testing.T) {
	fx := newFixture(t)
	fx.withProfiles(assetProfiles...)
	dispatcher := func(u inbox.AssetFlagUpdater) *inbox.Dispatcher {
		logger := slog.New(slog.NewTextHandler(io.Discard, nil))
		d := inbox.NewDispatcher(inbox.DispatcherConfig{Interval: time.Hour, BatchSize: 100, MaxAttempts: 5}, fx.q,
			func(_ context.Context, id uuid.UUID) (inbox.PeerInfo, error) {
				return inbox.PeerInfo{ID: id, InstanceURL: fx.peerURL, Enabled: true, Connected: true, Capabilities: assetProfiles}, nil
			}, nil, logger)
		d.SetRegistry(inbox.BuildRegistry(d, logger))
		d.SetLocalBaseURL(func(context.Context) string { return shareLocal })
		// No SocialPoster: an asset Update never reaches the comment path.
		if u != nil {
			d.SetAssetFlagUpdater(u)
		}
		return d
	}
	stored := func(t *testing.T) (inbox.FederationInbox, string) {
		t.Helper()
		o := fx.peerURL + "/assets/" + uuid.NewString()
		env := fx.shareEnvelope(federation.ActivityUpdate, "", o, assetMember(o))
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
	t.Run("applied: processed once", func(t *testing.T) {
		u := &fakeFlagUpdater{}
		row, id := stored(t)
		if out := dispatcher(u).DispatchRow(context.Background(), row); out != inbox.OutcomeProcessed {
			t.Fatalf("dispatch: %v (%s)", out, reload(t, id).LastError)
		}
		if u.count() != 1 || u.calls[0] != id || u.peers[0] != fx.peerID || reload(t, id).Status != "processed" {
			t.Fatalf("calls %v peers %v status %s", u.calls, u.peers, reload(t, id).Status)
		}
	})
	t.Run("a refusal is rejected with its reason", func(t *testing.T) {
		u := &fakeFlagUpdater{res: inbox.AssetScheduled{Reason: "activity_conflict"}, err: errors.New("another payload")}
		row, id := stored(t)
		if out := dispatcher(u).DispatchRow(context.Background(), row); out != inbox.OutcomeRejected {
			t.Fatalf("dispatch: %v", out)
		}
		if r := reload(t, id); r.RejectReason == nil || *r.RejectReason != string(federation.InboxStatusReplay) {
			t.Fatalf("row %s %v", r.Status, r.RejectReason)
		}
	})
	t.Run("a transient failure stays pending", func(t *testing.T) {
		u := &fakeFlagUpdater{res: inbox.AssetScheduled{Retryable: true, Reason: "storage_error"}, err: errors.New("db blip")}
		row, id := stored(t)
		if out := dispatcher(u).DispatchRow(context.Background(), row); out != inbox.OutcomeFailed {
			t.Fatalf("dispatch: %v", out)
		}
		if r := reload(t, id); r.Status != "pending" || r.DispatchAttempts != 1 {
			t.Fatalf("row %s attempts %d", r.Status, r.DispatchAttempts)
		}
	})
	// A delivery the dispatcher opened as sealed (its verified marker,
	// row.WasEncrypted) has one recipient, while the received asset is
	// peer-wide: the Update is refused and never reaches the receiver. The
	// same envelope in plaintext is still applied.
	t.Run("one opened as sealed is refused, the receiver never asked", func(t *testing.T) {
		o := fx.peerURL + "/assets/" + uuid.NewString()
		env, err := federation.Unmarshal(fx.shareEnvelope(federation.ActivityUpdate, "", o, assetMember(o)))
		if err != nil {
			t.Fatal(err)
		}
		u := &fakeFlagUpdater{}
		update := inbox.UpdateHandler(dispatcher(u))
		out, reason, _, err := update(context.Background(), env, fx.peerID, fx.peerURL, inbox.FederationInbox{WasEncrypted: true})
		if out != inbox.OutcomeRejected || reason != federation.InboxStatusUnsupportedActivity || u.count() != 0 || err == nil ||
			err.Error() != "an Update of an asset is applied only in plaintext: a sealed one has one recipient, a received asset the peer's grant audience" {
			t.Fatalf("sealed: %v %s %v, receiver calls %d", out, reason, err, u.count())
		}
		if out, _, _, err := update(context.Background(), env, fx.peerID, fx.peerURL, inbox.FederationInbox{}); out != inbox.OutcomeProcessed || err != nil || u.count() != 1 {
			t.Fatalf("the same Update in plaintext: %v %v, receiver calls %d", out, err, u.count())
		}
	})
	t.Run("an unwired receiver fails, never processed", func(t *testing.T) {
		row, id := stored(t)
		if out := dispatcher(nil).DispatchRow(context.Background(), row); out != inbox.OutcomeFailed {
			t.Fatalf("dispatch: %v", out)
		}
		if r := reload(t, id); r.Status == "processed" {
			t.Fatal("processed without a receiver")
		}
	})
}

// sealedArchivalEnvelope is an envelope of typ from the fixture peer about
// one of its assets whose members are sealed whole: an encryption block and
// nothing else in clear. Its ciphertext is never opened at receipt.
func (fx *fixture) sealedArchivalEnvelope(typ federation.ActivityType) []byte {
	fx.t.Helper()
	return fx.shareEnvelope(typ, "", "", map[string]any{"encryption": map[string]any{
		"algorithm": federation.EncryptionAlgNaClBoxV1, "sender_key_id": fx.peerURL + "/users/alice#encryption-key", "sender_key_version": 1,
		"recipient_key_id": shareLocal + "/users/bob#encryption-key", "recipient_key_version": 1,
		"nonce": "bm9ubm9ubm9ubm9ubm9ubm9ubm9ubm9u", "ciphertext": "Y2lwaGVydGV4dA==",
	}})
}

// §16.3 (#1574): from a peer without archival-1, aa:AssetVersion,
// aa:Provenance and aa:Annotation are refused profile_not_negotiated on the
// single and the batch path, plain with no member in clear and sealed
// whole: 422, the reject audit, and no row stored (no pending and no
// unsupported record). A genuinely unsupported type still gets its
// recorded unsupported_activity answer. The registry's archival-1 gate is
// exactly federation.ArchivalGated.
func TestInbox_ArchivalOnlyTypes_RefusedWithoutArchival1(t *testing.T) {
	for typ, profiles := range inbox.ProfileGatedActivityTypes() {
		if slices.Contains(profiles, federation.ProfileArchival1) != federation.ArchivalGated(typ) {
			t.Errorf("%s gated under %v but ArchivalGated %v", typ, profiles, federation.ArchivalGated(typ))
		}
	}
	for _, typ := range []federation.ActivityType{federation.ActivityAAAssetVersion, federation.ActivityAAProvenance, federation.ActivityAAAnnotation} {
		if _, gated := inbox.ProfileGatedActivityTypes()[typ]; !gated {
			t.Errorf("%s is not profile-gated", typ)
		}
	}
	fx := newFixture(t)
	for _, caps := range [][]string{nil, {federation.ProfileOriginalTransfer1}, {federation.ProfileShareLifecycle1}} {
		fx.withProfiles(caps...)
		for _, typ := range []federation.ActivityType{federation.ActivityAAAssetVersion, federation.ActivityAAProvenance, federation.ActivityAAAnnotation} {
			for name, env := range map[string]func() []byte{
				"plain, no member": func() []byte { return fx.shareEnvelope(typ, "", "", nil) },
				"sealed whole":     func() []byte { return fx.sealedArchivalEnvelope(typ) },
			} {
				what := fmt.Sprintf("%v %s %s", caps, typ, name)
				single := env()
				rr := fx.postSingle(single)
				if rr.Code != http.StatusUnprocessableEntity {
					t.Fatalf("%s: status %d (%s), want 422", what, rr.Code, rr.Body.String())
				}
				assertReasonInBody(t, rr.Body.Bytes(), federation.InboxStatusProfileNotNegotiated)
				if e := fx.rejects.last(); e == nil || e.reason != federation.InboxStatusProfileNotNegotiated || e.activityURI != activityIDOf(t, single) {
					t.Fatalf("%s: audit %+v", what, e)
				}
				if n := fx.countRows(activityIDOf(t, single)); n != 0 {
					t.Fatalf("%s: %d rows stored", what, n)
				}
				batched := env()
				if res := fx.postBatch(batched); len(res) != 1 || res[0].Status != "rejected" || res[0].Reason != string(federation.InboxStatusProfileNotNegotiated) {
					t.Fatalf("%s: batch %+v", what, res)
				}
				if n := fx.countRows(activityIDOf(t, batched)); n != 0 {
					t.Fatalf("%s: batch stored %d rows", what, n)
				}
			}
		}
	}
	fx.withProfiles()
	follow := fx.shareEnvelope(federation.ActivityFollow, "", "", nil)
	if rr := fx.postSingle(follow); rr.Code != http.StatusUnprocessableEntity {
		t.Fatalf("Follow: %d (%s)", rr.Code, rr.Body.String())
	}
	fx.assertStoredUnsupported(activityIDOf(t, follow), follow)
}

// #1574 (§17.9, erratum E8) through the real inbox, on the single and the
// batch path, for a representative asset-state announcement (the address
// forms and the other classified shapes are covered by the federation
// package's TestValidateMembers_AssetStateAddressing). Addressed to this
// instance alone it is accepted; addressed to an actor it is refused at
// receipt, 422 unsupported_activity, the envelope kept as a rejected row
// that is never dispatched. A kept record is still answered as a replay, and
// a sealed aa:AssetVersion is refused on its type without being opened.
func TestInbox_AssetStateAnnouncements_PeerScopedAddressing(t *testing.T) {
	fx := newFixture(t)
	fx.withProfiles(assetProfiles...)
	version := func(addressing map[string]any) []byte {
		o := fx.peerURL + "/assets/" + uuid.NewString()
		return fx.shareEnvelope(federation.ActivityAAAssetVersion, "", o, withAddressing(assetMember(o), addressing))
	}
	toInstance := map[string]any{"to": []string{shareLocal}}
	toActor := map[string]any{"to": []string{shareLocal + "/users/bob"}}

	t.Run("addressed to this instance: accepted, single and batch", func(t *testing.T) {
		env := version(toInstance)
		if rr := fx.postSingle(env); rr.Code != http.StatusAccepted {
			t.Fatalf("status %d (%s), want 202", rr.Code, rr.Body.String())
		}
		if row, ok := fx.storedRow(activityIDOf(t, env)); !ok || row.Status != "pending" {
			t.Fatalf("stored %+v ok=%v, want pending", row, ok)
		}
		if res := fx.postBatch(version(toInstance)); res[0].Status != "accepted" {
			t.Fatalf("batch: %+v", res[0])
		}
	})
	t.Run("addressed to an actor: refused, single and batch, the row kept rejected", func(t *testing.T) {
		single := version(toActor)
		rr := fx.postSingle(single)
		if rr.Code != http.StatusUnprocessableEntity {
			t.Fatalf("status %d (%s), want 422", rr.Code, rr.Body.String())
		}
		assertReasonInBody(t, rr.Body.Bytes(), federation.InboxStatusUnsupportedActivity)
		fx.assertStoredUnsupported(activityIDOf(t, single), single)
		batched := version(toActor)
		if res := fx.postBatch(batched); res[0].Status != "rejected" || res[0].Reason != string(federation.InboxStatusUnsupportedActivity) {
			t.Fatalf("batch: %+v, want rejected unsupported_activity", res[0])
		}
		fx.assertStoredUnsupported(activityIDOf(t, batched), batched)
	})
	t.Run("a kept record is answered as a replay", func(t *testing.T) {
		env := version(toInstance)
		if rr := fx.postSingle(env); rr.Code != http.StatusAccepted {
			t.Fatalf("first: %d", rr.Code)
		}
		if rr := fx.postSingle(env); rr.Code != http.StatusOK || fx.countRows(activityIDOf(t, env)) != 1 {
			t.Fatalf("redelivery: %d, rows %d", rr.Code, fx.countRows(activityIDOf(t, env)))
		}
	})
	t.Run("a sealed aa:AssetVersion is refused on its type, not opened", func(t *testing.T) {
		single := fx.sealedArchivalEnvelope(federation.ActivityAAAssetVersion)
		rr := fx.postSingle(single)
		if rr.Code != http.StatusUnprocessableEntity {
			t.Fatalf("status %d (%s), want 422", rr.Code, rr.Body.String())
		}
		assertReasonInBody(t, rr.Body.Bytes(), federation.InboxStatusUnsupportedActivity)
		fx.assertStoredUnsupported(activityIDOf(t, single), single)
		batched := fx.sealedArchivalEnvelope(federation.ActivityAAAssetVersion)
		if res := fx.postBatch(batched); res[0].Status != "rejected" || res[0].Reason != string(federation.InboxStatusUnsupportedActivity) {
			t.Fatalf("batch: %+v", res[0])
		}
		fx.assertStoredUnsupported(activityIDOf(t, batched), batched)
	})
}

// withAddressing merges addressing (to, cc) into an envelope's members.
func withAddressing(members, addressing map[string]any) map[string]any {
	for k, v := range addressing {
		members[k] = v
	}
	return members
}
