// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// #1583: the grant context's pre-grant delivery forecast. DecideForecast
// over its whole input space (no database), and the handler's rules with
// a synthetic observer: only system.admin with a peer gets a forecast,
// an owner without system.admin causes no lookup, an unobservable input
// is unknown, the recipient is passed as the grant would store it, and
// the forecast changes neither the context nor the grant.
//
// The handler tests skip without AA_DB_PASSWORD.

package shares_test

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/auth"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/outbox"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/shares"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/openapi"
)

// inputs is a whole input set; probe serves it through counting readers
// that can each be made to fail.
type inputs struct {
	local                             bool
	usable, lifecycle, e2e            bool
	tier                              outbox.Sensitivity
	recipient                         string
	recipientKey, senderKey           bool
	peerErr, tierErr, keyErr, sendErr error
}

type readCounts struct{ peer, tier, key, sender int }

func probe(in inputs, n *readCounts) shares.ForecastProbe {
	return shares.ForecastProbe{
		LocalEncryption: in.local,
		Recipient:       in.recipient,
		Peer: func(context.Context) (shares.ForecastPeer, error) {
			n.peer++
			return shares.ForecastPeer{Usable: in.usable, ShareLifecycle: in.lifecycle, E2E: in.e2e}, in.peerErr
		},
		Tier: func(context.Context) (outbox.Sensitivity, error) {
			n.tier++
			return in.tier, in.tierErr
		},
		RecipientKey: func(context.Context) (bool, error) {
			n.key++
			return in.recipientKey, in.keyErr
		},
		SenderKey: func(context.Context) (bool, error) {
			n.sender++
			return in.senderKey, in.sendErr
		},
	}
}

var errRead = errors.New("simulated read failure")

func TestDecideForecast_Matrix(t *testing.T) {
	ready := inputs{local: true, usable: true, lifecycle: true, e2e: true,
		recipient: "https://p.example/users/a", recipientKey: true, senderKey: true}
	with := func(f func(*inputs), tier outbox.Sensitivity) inputs {
		in := ready
		in.tier = tier
		if f != nil {
			f(&in)
		}
		return in
	}
	enc := shares.Forecast{Outcome: shares.ForecastEncrypted}
	plain := shares.Forecast{Outcome: shares.ForecastPlaintext}
	no := func(r shares.ForecastReason) shares.Forecast {
		return shares.Forecast{Outcome: shares.ForecastNotSent, Reason: r}
	}
	cases := []struct {
		name string
		in   inputs
		want shares.Forecast
	}{
		{"restricted ready", with(nil, outbox.SensitivityRestricted), enc},
		{"embargo ready", with(nil, outbox.SensitivityEmbargo), enc},
		{"unresolved ready", with(nil, outbox.SensitivityUnresolved), enc},
		{"public ready", with(nil, outbox.SensitivityPublic), enc},
		{"public without e2e", with(func(i *inputs) { i.e2e = false }, outbox.SensitivityPublic), plain},
		{"team without recipient", with(func(i *inputs) { i.recipient = ""; i.recipientKey = false }, outbox.SensitivityTeam), plain},
		{"public without sender key record", with(func(i *inputs) { i.senderKey = false }, outbox.SensitivityPublic), plain},
		{"public without local encryption", with(func(i *inputs) { i.local = false }, outbox.SensitivityPublic), plain},
		{"restricted without local encryption", with(func(i *inputs) { i.local = false }, outbox.SensitivityRestricted), no(shares.ForecastReasonEncryptionUnavailable)},
		{"unresolved without local encryption", with(func(i *inputs) { i.local = false }, outbox.SensitivityUnresolved), no(shares.ForecastReasonEncryptionUnavailable)},
		{"restricted without sender key record", with(func(i *inputs) { i.senderKey = false }, outbox.SensitivityRestricted), no(shares.ForecastReasonEncryptionUnavailable)},
		{"restricted peer without e2e", with(func(i *inputs) { i.e2e = false }, outbox.SensitivityRestricted), no(shares.ForecastReasonPeerWithoutEncryption)},
		{"restricted no recipient", with(func(i *inputs) { i.recipient = ""; i.recipientKey = false }, outbox.SensitivityRestricted), no(shares.ForecastReasonNoNamedRecipient)},
		{"restricted key missing", with(func(i *inputs) { i.recipientKey = false }, outbox.SensitivityRestricted), no(shares.ForecastReasonRecipientKeyMissing)},
		// A key "held" for no recipient never counts: nobody is named.
		{"restricted key flag without recipient", with(func(i *inputs) { i.recipient = "" }, outbox.SensitivityRestricted), no(shares.ForecastReasonNoNamedRecipient)},
		{"public no lifecycle", with(func(i *inputs) { i.lifecycle = false }, outbox.SensitivityPublic), no(shares.ForecastReasonShareProfileNotNegotiated)},
		{"public peer unusable", with(func(i *inputs) { i.usable = false }, outbox.SensitivityPublic), no(shares.ForecastReasonPeerUnavailable)},
		// Dispatch order: the encryption skip comes before the peer checks.
		{"restricted, unusable peer, no local encryption", with(func(i *inputs) { i.usable = false; i.local = false }, outbox.SensitivityRestricted), no(shares.ForecastReasonEncryptionUnavailable)},
		{"unusable peer before lifecycle", with(func(i *inputs) { i.usable = false; i.lifecycle = false }, outbox.SensitivityPublic), no(shares.ForecastReasonPeerUnavailable)},
	}
	for _, c := range cases {
		var n readCounts
		if got := shares.DecideForecast(context.Background(), probe(c.in, &n)); got != c.want {
			t.Errorf("%s: %+v, want %+v", c.name, got, c.want)
		}
	}
}

// Each input is read only when its step needs it, so a failure in a read
// the outcome does not depend on never hides a known result; a failure in
// a needed read is unknown.
func TestDecideForecast_ReadsOnlyWhatItNeeds(t *testing.T) {
	ctx := context.Background()
	unknown := shares.Forecast{Outcome: shares.ForecastUnknown}
	cases := []struct {
		name  string
		in    inputs
		want  shares.Forecast
		reads readCounts
	}{
		{"e2e peer without the profile, every other read failing",
			inputs{local: true, usable: true, lifecycle: false, e2e: true, recipient: "https://p.example/users/a",
				tierErr: errRead, keyErr: errRead, sendErr: errRead},
			shares.Forecast{Outcome: shares.ForecastNotSent, Reason: shares.ForecastReasonShareProfileNotNegotiated},
			readCounts{peer: 1}},
		{"disabled e2e peer, every other read failing",
			inputs{local: true, usable: false, lifecycle: true, e2e: true, recipient: "https://p.example/users/a",
				tierErr: errRead, keyErr: errRead, sendErr: errRead},
			shares.Forecast{Outcome: shares.ForecastNotSent, Reason: shares.ForecastReasonPeerUnavailable},
			readCounts{peer: 1}},
		{"no local encryption, restricted: no peer or key read",
			inputs{local: false, tier: outbox.SensitivityRestricted, peerErr: errRead, keyErr: errRead, sendErr: errRead},
			shares.Forecast{Outcome: shares.ForecastNotSent, Reason: shares.ForecastReasonEncryptionUnavailable},
			readCounts{tier: 1}},
		{"no local encryption, public, e2e peer, named recipient: plaintext with no key read",
			inputs{local: false, usable: true, lifecycle: true, e2e: true, tier: outbox.SensitivityPublic,
				recipient: "https://p.example/users/a", recipientKey: true, keyErr: errRead, sendErr: errRead},
			shares.Forecast{Outcome: shares.ForecastPlaintext},
			readCounts{peer: 1, tier: 1}},
		{"no local encryption, team, e2e peer, named recipient: plaintext with no key read",
			inputs{local: false, usable: true, lifecycle: true, e2e: true, tier: outbox.SensitivityTeam,
				recipient: "https://p.example/users/a", keyErr: errRead, sendErr: errRead},
			shares.Forecast{Outcome: shares.ForecastPlaintext},
			readCounts{peer: 1, tier: 1}},
		{"no local encryption, public: the peer reasons still come first",
			inputs{local: false, usable: true, lifecycle: false, e2e: true, tier: outbox.SensitivityPublic,
				recipient: "https://p.example/users/a", keyErr: errRead, sendErr: errRead},
			shares.Forecast{Outcome: shares.ForecastNotSent, Reason: shares.ForecastReasonShareProfileNotNegotiated},
			readCounts{tier: 1, peer: 1}},
		{"no local encryption: the tier read decides, and its failure is unknown",
			inputs{local: false, tierErr: errRead, peerErr: errRead},
			unknown, readCounts{tier: 1}},
		{"peer read failure is unknown",
			inputs{local: true, peerErr: errRead}, unknown, readCounts{peer: 1}},
		{"tier read failure after a usable peer is unknown",
			inputs{local: true, usable: true, lifecycle: true, tierErr: errRead}, unknown, readCounts{peer: 1, tier: 1}},
		{"public, peer without e2e: no key reads",
			inputs{local: true, usable: true, lifecycle: true, e2e: false, tier: outbox.SensitivityPublic,
				recipient: "https://p.example/users/a", keyErr: errRead, sendErr: errRead},
			shares.Forecast{Outcome: shares.ForecastPlaintext}, readCounts{peer: 1, tier: 1}},
		{"restricted, peer without e2e: refused with no key reads",
			inputs{local: true, usable: true, lifecycle: true, e2e: false, tier: outbox.SensitivityRestricted,
				recipient: "https://p.example/users/a", keyErr: errRead, sendErr: errRead},
			shares.Forecast{Outcome: shares.ForecastNotSent, Reason: shares.ForecastReasonPeerWithoutEncryption},
			readCounts{peer: 1, tier: 1}},
		{"restricted, no recipient: no key reads",
			inputs{local: true, usable: true, lifecycle: true, e2e: true, tier: outbox.SensitivityRestricted,
				keyErr: errRead, sendErr: errRead},
			shares.Forecast{Outcome: shares.ForecastNotSent, Reason: shares.ForecastReasonNoNamedRecipient},
			readCounts{peer: 1, tier: 1}},
		{"public, e2e, recipient key read fails: unknown (it decides encrypted or plaintext)",
			inputs{local: true, usable: true, lifecycle: true, e2e: true, tier: outbox.SensitivityPublic,
				recipient: "https://p.example/users/a", keyErr: errRead},
			unknown, readCounts{peer: 1, tier: 1, key: 1}},
		{"restricted, recipient key not held: refused, no sender read",
			inputs{local: true, usable: true, lifecycle: true, e2e: true, tier: outbox.SensitivityRestricted,
				recipient: "https://p.example/users/a", recipientKey: false, sendErr: errRead},
			shares.Forecast{Outcome: shares.ForecastNotSent, Reason: shares.ForecastReasonRecipientKeyMissing},
			readCounts{peer: 1, tier: 1, key: 1}},
		{"public, recipient key not held: plaintext, no sender read",
			inputs{local: true, usable: true, lifecycle: true, e2e: true, tier: outbox.SensitivityPublic,
				recipient: "https://p.example/users/a", recipientKey: false, sendErr: errRead},
			shares.Forecast{Outcome: shares.ForecastPlaintext}, readCounts{peer: 1, tier: 1, key: 1}},
		{"restricted, key held, sender record read fails: unknown",
			inputs{local: true, usable: true, lifecycle: true, e2e: true, tier: outbox.SensitivityRestricted,
				recipient: "https://p.example/users/a", recipientKey: true, sendErr: errRead},
			unknown, readCounts{peer: 1, tier: 1, key: 1, sender: 1}},
		{"restricted, key held, sender record present: encrypted",
			inputs{local: true, usable: true, lifecycle: true, e2e: true, tier: outbox.SensitivityRestricted,
				recipient: "https://p.example/users/a", recipientKey: true, senderKey: true},
			shares.Forecast{Outcome: shares.ForecastEncrypted}, readCounts{peer: 1, tier: 1, key: 1, sender: 1}},
	}
	for _, c := range cases {
		var n readCounts
		got := shares.DecideForecast(ctx, probe(c.in, &n))
		if got != c.want {
			t.Errorf("%s: %+v, want %+v", c.name, got, c.want)
		}
		if n != c.reads {
			t.Errorf("%s: reads %+v, want %+v", c.name, n, c.reads)
		}
	}
}

type observerSpy struct {
	calls []shares.ForecastQuery
	in    inputs
	reads readCounts
}

func (s *observerSpy) observe(_ context.Context, q shares.ForecastQuery) shares.ForecastProbe {
	s.calls = append(s.calls, q)
	return probe(s.in, &s.reads)
}

func (fx *adminFixture) contextAs(t *testing.T, caller *auth.Identity, kind federation.ShareObjectKind, obj uuid.UUID, peer *uuid.UUID, target *string) openapi.FederationShareGrantContext {
	t.Helper()
	resp, err := fx.handler.GetFederationShareGrantContext(auth.WithIdentity(context.Background(), caller),
		openapi.GetFederationShareGrantContextRequestObject{Params: openapi.GetFederationShareGrantContextParams{
			ObjectKind:    openapi.GetFederationShareGrantContextParamsObjectKind(kind),
			ObjectId:      obj,
			PeerId:        peer,
			TargetUserUrl: target,
		}})
	if err != nil {
		t.Fatalf("grant context: %v", err)
	}
	ok, isOK := resp.(openapi.GetFederationShareGrantContext200JSONResponse)
	if !isOK {
		t.Fatalf("grant context: expected 200, got %T", resp)
	}
	return openapi.FederationShareGrantContext(ok)
}

func TestGrantContextForecast_HandlerRules(t *testing.T) {
	fx := newAdminFixture(t)
	spy := &observerSpy{in: inputs{local: true, usable: true, lifecycle: true, tier: outbox.SensitivityPublic}}
	fx.handler.SetDeliveryForecast(spy.observe)
	ws := uuid.New() // a workspace: no existence check, kind without bytes
	peer := fx.peerID
	target := "https://test-peer.example/users/alice"

	// No peer: no forecast and no lookup.
	c := fx.contextAs(t, fx.caller, federation.ShareObjectKindWorkspace, ws, nil, &target)
	if c.DeliveryForecast != nil || len(spy.calls) != 0 {
		t.Fatalf("no peer_id: forecast %+v, %d lookups", c.DeliveryForecast, len(spy.calls))
	}

	// system.admin with a peer: one lookup with the query as the grant
	// would store it, and the decided forecast.
	c = fx.contextAs(t, fx.caller, federation.ShareObjectKindWorkspace, ws, &peer, &target)
	if c.DeliveryForecast == nil || c.DeliveryForecast.Outcome != openapi.FederationShareDeliveryForecastOutcomePlaintext || c.DeliveryForecast.Reason != nil {
		t.Fatalf("admin forecast: %+v", c.DeliveryForecast)
	}
	if len(spy.calls) != 1 || spy.calls[0] != (shares.ForecastQuery{ObjectKind: federation.ShareObjectKindWorkspace, ObjectID: ws, PeerID: peer, Recipient: target, GrantorRef: fx.grantorRef}) {
		t.Fatalf("lookup query: %+v", spy.calls)
	}
	// The original-file fields are the same as without a forecast.
	if c.OriginalAllowed || c.OriginalRefusal == nil || string(*c.OriginalRefusal) != "kind_without_bytes" {
		t.Fatalf("original fields changed: %+v", c)
	}

	// A not_sent forecast carries its reason.
	spy.in = inputs{local: true, usable: true, lifecycle: true, tier: outbox.SensitivityRestricted}
	c = fx.contextAs(t, fx.caller, federation.ShareObjectKindWorkspace, ws, &peer, nil)
	if c.DeliveryForecast == nil || c.DeliveryForecast.Outcome != openapi.FederationShareDeliveryForecastOutcomeNotSent ||
		c.DeliveryForecast.Reason == nil || *c.DeliveryForecast.Reason != openapi.FederationShareDeliveryForecastReasonPeerWithoutEncryption {
		t.Fatalf("not_sent forecast: %+v", c.DeliveryForecast)
	}
	if spy.calls[len(spy.calls)-1].Recipient != "" {
		t.Fatalf("no target_user_url must be no recipient: %+v", spy.calls[len(spy.calls)-1])
	}

	// An input that cannot be observed: unknown, with no reason and no
	// error text.
	spy.in.peerErr = errors.New("simulated read failure: secret detail")
	c = fx.contextAs(t, fx.caller, federation.ShareObjectKindWorkspace, ws, &peer, &target)
	if c.DeliveryForecast == nil || c.DeliveryForecast.Outcome != openapi.FederationShareDeliveryForecastOutcomeUnknown || c.DeliveryForecast.Reason != nil {
		t.Fatalf("unobservable: %+v", c.DeliveryForecast)
	}
	spy.in.peerErr = nil

	// The object owner without system.admin: the same context, no lookup.
	before := len(spy.calls)
	owner := &auth.Identity{UserRef: fx.grantorRef, Username: "local-user", AuthMethod: "session"}
	c = fx.contextAs(t, owner, federation.ShareObjectKindWorkspace, ws, &peer, &target)
	if c.DeliveryForecast != nil || len(spy.calls) != before {
		t.Fatalf("owner: forecast %+v, lookups %d -> %d", c.DeliveryForecast, before, len(spy.calls))
	}
}

// The forecast never takes part in granting: with a "not sent" observer
// the grant is accepted and listed as pending, and the grant path does
// not consult the observer.
func TestGrantContextForecast_DoesNotGateGrant(t *testing.T) {
	fx := newAdminFixture(t)
	spy := &observerSpy{in: inputs{tier: outbox.SensitivityRestricted}}
	fx.handler.SetDeliveryForecast(spy.observe)
	obj := uuid.New()
	s := fx.grantAs(t, fx.caller, obj, fx.peerID, "")
	if len(spy.calls) != 0 {
		t.Fatalf("grant consulted the forecast observer %d times", len(spy.calls))
	}
	wantDelivery(t, "grant after a not_sent forecast", fx.listObject(t, fx.caller, obj)[s.Id], openapi.FederationShareDeliveryStatePending, nil)
}
