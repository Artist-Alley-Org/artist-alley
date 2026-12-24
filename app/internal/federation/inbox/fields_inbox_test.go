// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

package inbox_test

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/inbox"
)

// #1776 (spec v1 §19.1, §19.5): an asset Update carrying aa:fields through
// the real inbox (singleton and batch, real actor and HTTP signatures) and
// dispatcher. The receiver applies asset-fields-1 only where its storage is
// wired (SetAssetFieldsApplied) and only under all four stored tokens; the
// updater here is a fake, so these prove admission, reasons and routing,
// not storage (assetingest fields_test.go stores it).

var fieldsProfiles = []string{federation.ProfileArchival1, federation.ProfileOriginalTransfer1, federation.ProfileAssetMetadata1,
	federation.ProfileAssetFields1}

const ffSchema = "sha256:2222222222222222222222222222222222222222222222222222222222222222"

func ffValid() map[string]any {
	return map[string]any{"fields": []any{map[string]any{"code": "shot", "type": "text", "schema": ffSchema, "value": "SQ010"}}}
}

func (fx *fixture) fieldsUpdate(fields any, extra map[string]any) []byte {
	fx.t.Helper()
	o := fx.peerURL + "/assets/" + uuid.NewString()
	m := assetMember(o)
	m[federation.MemberAssetFields] = fields
	for k, v := range extra {
		if a, ok := v.(func(map[string]any)); ok {
			a(m[federation.MemberArchivalAsset].(map[string]any))
			continue
		}
		m[k] = v
	}
	return fx.shareEnvelope(federation.ActivityUpdate, "", o, m)
}

func (fx *fixture) refusedBoth(t *testing.T, env func() []byte, status int, reason federation.InboxStatus) {
	t.Helper()
	fx.refused(env(), status, reason)
	b := env()
	if res := fx.postBatch(b); res[0].Status != "rejected" || res[0].Reason != string(reason) {
		t.Fatalf("batch: %+v, want %s", res[0], reason)
	}
	if fx.countRows(activityIDOf(t, b)) != 0 {
		t.Fatal("a refused batch envelope was stored")
	}
}

func TestInbox_FieldsUpdate_AdmittedOnlyWhereAppliedAndUnderAllFourTokens(t *testing.T) {
	fx := newFixture(t)
	fx.withProfiles(fieldsProfiles...)
	t.Run("the receiver does not apply the profile: refused", func(t *testing.T) {
		fx.refusedBoth(t, func() []byte { return fx.fieldsUpdate(ffValid(), nil) }, http.StatusUnprocessableEntity,
			federation.InboxStatusProfileNotNegotiated)
	})
	fx.handler.SetAssetFieldsApplied(true)
	t.Run("applied, all four: accepted, singleton and batch, a clear included", func(t *testing.T) {
		env := fx.fieldsUpdate(ffValid(), nil)
		if rr := fx.postSingle(env); rr.Code != http.StatusAccepted {
			t.Fatalf("status %d (%s)", rr.Code, rr.Body.String())
		}
		if row, ok := fx.storedRow(activityIDOf(t, env)); !ok || row.Status != "pending" {
			t.Fatalf("stored %+v ok=%v", row.Status, ok)
		}
		if res := fx.postBatch(fx.fieldsUpdate(map[string]any{"fields": []any{}}, nil)); res[0].Status != "accepted" {
			t.Fatalf("batch clear: %+v", res[0])
		}
	})
	for _, missing := range fieldsProfiles {
		t.Run("without "+missing, func(t *testing.T) {
			var caps []string
			for _, c := range fieldsProfiles {
				if c != missing {
					caps = append(caps, c)
				}
			}
			fx.withProfiles(caps...)
			defer fx.withProfiles(fieldsProfiles...)
			fx.refusedBoth(t, func() []byte { return fx.fieldsUpdate(ffValid(), nil) }, http.StatusUnprocessableEntity,
				federation.InboxStatusProfileNotNegotiated)
		})
	}
}

func TestInbox_FieldsUpdate_MemberStageRefusals(t *testing.T) {
	fx := newFixture(t)
	fx.withProfiles(fieldsProfiles...)
	fx.handler.SetAssetFieldsApplied(true)
	entry := func(v any) map[string]any {
		return map[string]any{"fields": []any{map[string]any{"code": "shot", "type": "text", "schema": ffSchema, "value": v}}}
	}
	cases := []struct {
		name   string
		env    func() []byte
		status int
		reason federation.InboxStatus
	}{
		{"a null value", func() []byte { return fx.fieldsUpdate(entry(nil), nil) }, http.StatusBadRequest, federation.InboxStatusFieldsInvalid},
		{"a whole-member null", func() []byte { return fx.fieldsUpdate(nil, nil) }, http.StatusBadRequest, federation.InboxStatusFieldsInvalid},
		{"a nested value", func() []byte { return fx.fieldsUpdate(entry(map[string]any{"x": 1}), nil) }, http.StatusBadRequest,
			federation.InboxStatusFieldsInvalid},
		{"a bad digest", func() []byte {
			return fx.fieldsUpdate(map[string]any{"fields": []any{map[string]any{"code": "shot", "type": "text", "schema": "md5:x", "value": "v"}}}, nil)
		}, http.StatusBadRequest, federation.InboxStatusFieldsInvalid},
		{"a descriptive companion member", func() []byte {
			return fx.fieldsUpdate(ffValid(), map[string]any{"_": func(a map[string]any) { a["rights"] = nil }})
		}, http.StatusBadRequest, federation.InboxStatusFieldsInvalid},
		{"beside aa:metadata", func() []byte {
			return fx.fieldsUpdate(ffValid(), map[string]any{federation.MemberAssetMetadata: mdValidMember()})
		}, http.StatusBadRequest, federation.InboxStatusUnknownField},
		{"on an aa:AssetVersion", func() []byte {
			o := fx.peerURL + "/assets/" + uuid.NewString()
			m := assetMember(o)
			m[federation.MemberAssetFields] = ffValid()
			return fx.shareEnvelope(federation.ActivityAAAssetVersion, "", o, m)
		}, http.StatusBadRequest, federation.InboxStatusFieldsInvalid},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) { fx.refusedBoth(t, c.env, c.status, c.reason) })
	}
}

func (fx *fixture) fieldsDispatcher(u inbox.AssetFlagUpdater, caps []string, applied bool) *inbox.Dispatcher {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	d := inbox.NewDispatcher(inbox.DispatcherConfig{Interval: time.Hour, BatchSize: 100, MaxAttempts: 5}, fx.q,
		func(_ context.Context, id uuid.UUID) (inbox.PeerInfo, error) {
			return inbox.PeerInfo{ID: id, InstanceURL: fx.peerURL, Enabled: true, Connected: true, Capabilities: caps}, nil
		}, nil, logger)
	d.SetRegistry(inbox.BuildRegistry(d, logger))
	d.SetLocalBaseURL(func(context.Context) string { return shareLocal })
	d.SetAssetFlagUpdater(u)
	d.SetAssetFieldsApplied(applied)
	return d
}

// Dispatch checks the members again under the peer's stored tokens and its
// own switch, and maps the receiver's fields_invalid refusal to its status.
func TestDispatch_FieldsUpdate(t *testing.T) {
	fx := newFixture(t)
	fx.withProfiles(fieldsProfiles...)
	fx.handler.SetAssetFieldsApplied(true)
	stored := func(t *testing.T) (inbox.FederationInbox, string) {
		t.Helper()
		env := fx.fieldsUpdate(ffValid(), nil)
		if rr := fx.postSingle(env); rr.Code != http.StatusAccepted {
			t.Fatalf("post: %d %s", rr.Code, rr.Body.String())
		}
		row, _ := fx.storedRow(activityIDOf(t, env))
		return row, activityIDOf(t, env)
	}
	reason := func(t *testing.T, id string) string {
		t.Helper()
		row, ok := fx.storedRow(id)
		if !ok || row.RejectReason == nil {
			return ""
		}
		return *row.RejectReason
	}
	t.Run("applied, all four: to the asset receiver, processed", func(t *testing.T) {
		u := &fakeFlagUpdater{}
		row, id := stored(t)
		if out := fx.fieldsDispatcher(u, fieldsProfiles, true).DispatchRow(context.Background(), row); out != inbox.OutcomeProcessed {
			t.Fatalf("dispatch: %v", out)
		}
		if u.count() != 1 || u.calls[0] != id {
			t.Fatalf("calls %v", u.calls)
		}
	})
	t.Run("a token dropped after queueing: rejected, never a flags-only success", func(t *testing.T) {
		u := &fakeFlagUpdater{}
		row, id := stored(t)
		if out := fx.fieldsDispatcher(u, metadataProfiles, true).DispatchRow(context.Background(), row); out != inbox.OutcomeRejected {
			t.Fatalf("dispatch: %v", out)
		}
		if u.count() != 0 || reason(t, id) != string(federation.InboxStatusProfileNotNegotiated) {
			t.Fatalf("calls %d, reason %q", u.count(), reason(t, id))
		}
	})
	t.Run("a dispatcher that does not apply the profile: rejected", func(t *testing.T) {
		u := &fakeFlagUpdater{}
		row, id := stored(t)
		if out := fx.fieldsDispatcher(u, fieldsProfiles, false).DispatchRow(context.Background(), row); out != inbox.OutcomeRejected {
			t.Fatalf("dispatch: %v", out)
		}
		if u.count() != 0 || reason(t, id) != string(federation.InboxStatusProfileNotNegotiated) {
			t.Fatalf("calls %d, reason %q", u.count(), reason(t, id))
		}
	})
	t.Run("the receiver's fields_invalid keeps its reason", func(t *testing.T) {
		u := &fakeFlagUpdater{res: inbox.AssetScheduled{Reason: "fields_invalid"}, err: errors.New("refused")}
		row, id := stored(t)
		if out := fx.fieldsDispatcher(u, fieldsProfiles, true).DispatchRow(context.Background(), row); out != inbox.OutcomeRejected {
			t.Fatalf("dispatch: %v", out)
		}
		if reason(t, id) != string(federation.InboxStatusFieldsInvalid) {
			t.Fatalf("reason %q", reason(t, id))
		}
	})
	if got := inbox.AssetRejectStatus("fields_invalid"); got != federation.InboxStatusFieldsInvalid {
		t.Fatalf("AssetRejectStatus(fields_invalid) = %s", got)
	}
	if s, code := inbox.MemberReason(federation.ErrFieldsInvalid); s != federation.InboxStatusFieldsInvalid || code != http.StatusBadRequest {
		t.Fatalf("MemberReason(ErrFieldsInvalid) = %s %d", s, code)
	}
}
