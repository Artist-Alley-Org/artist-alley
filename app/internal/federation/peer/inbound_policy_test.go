// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// #73: the per-peer inbound policy (mute and content filters) on the
// registry, against the test database.
//
//   - A new peer has neither. A change persists in catalogue order without
//     duplicates and calls the policy audit hook once with the policy
//     before and after; a repeat, in any order, calls nothing; an absent
//     field is left as it is; an empty list clears.
//   - A value outside the catalogue is refused before any write, and the
//     database refuses one whatever writes it.
//   - The policy is independent of the block: one request can block and
//     set it (one control change, one policy change), and the block and
//     the unblock leave it as it was.
//
// Skips without AA_DB_PASSWORD per project convention.

package peer_test

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/peer"
)

// policyLog records every PolicyChange the registry reports.
type policyLog struct {
	mu      sync.Mutex
	changes []peer.PolicyChange
}

func (l *policyLog) take() []peer.PolicyChange {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := l.changes
	l.changes = nil
	return out
}

func installPolicyLog(fx *hsFixture) *policyLog {
	l := &policyLog{}
	fx.registry.SetPolicyChangeAudit(func(_ context.Context, _ pgx.Tx, c peer.PolicyChange) {
		l.mu.Lock()
		l.changes = append(l.changes, c)
		l.mu.Unlock()
	})
	return l
}

func filtersPtr(v ...string) *[]string { return &v }

func wantPolicy(t *testing.T, what string, p *peer.Peer, muted bool, filters ...string) {
	t.Helper()
	if filters == nil {
		filters = []string{}
	}
	if p.InboundMuted != muted || p.InboundFilters == nil || !slices.Equal(p.InboundFilters, filters) {
		t.Fatalf("%s: muted=%v filters=%#v, want muted=%v filters=%#v", what, p.InboundMuted, p.InboundFilters, muted, filters)
	}
}

func TestInboundPolicy_Lifecycle(t *testing.T) {
	doer := &fakeDoer{respond: func(string) *http.Response { return answer(200, "application/json", ack("accepted_pending")) }}
	fx, eng := contractEngine(t, doer)
	ctx := context.Background()
	url := peerURL(t, fx)
	p := connectedPeer(t, fx, eng, url, newKey(t), peer.KnownCapabilities)
	policies := installPolicyLog(fx)
	controls := installControlLog(fx)
	admin := fixtureAdmin(t, ctx, fx.pool)

	wantPolicy(t, "a new peer", mustPeer(t, fx, url), false)

	// Mute and two filters, given twice and out of order, with a note.
	got, err := fx.registry.Update(ctx, p.ID, peer.UpdateInput{InboundMuted: boolPtr(true),
		InboundFilters: filtersPtr("reactions", "comments", "reactions"), Notes: strPtr("muted: spam"), ActorUserRef: admin})
	if err != nil {
		t.Fatalf("set policy: %v", err)
	}
	wantPolicy(t, "the returned row", got, true, "comments", "reactions")
	wantPolicy(t, "the stored row", mustPeer(t, fx, url), true, "comments", "reactions")
	if !got.Enabled || got.Blocked {
		t.Fatalf("a policy change touched the control state: enabled=%v blocked=%v", got.Enabled, got.Blocked)
	}
	c := policies.take()
	if len(c) != 1 || c[0].ActorUserRef != admin || c[0].PeerID != p.ID || c[0].InstanceURL != p.InstanceURL ||
		c[0].Note == nil || *c[0].Note != "muted: spam" ||
		!c[0].Previous.Equal(peer.InboundPolicy{Filters: []string{}}) ||
		!c[0].Current.Equal(peer.InboundPolicy{Muted: true, Filters: []string{"comments", "reactions"}}) {
		t.Fatalf("policy changes %+v, want one change from none to muted + comments, reactions", c)
	}
	if c := controls.take(); len(c) != 0 {
		t.Errorf("a policy change recorded control changes %+v", c)
	}

	// The same policy again, in another order, records nothing.
	if _, err = fx.registry.Update(ctx, p.ID, peer.UpdateInput{InboundMuted: boolPtr(true),
		InboundFilters: filtersPtr("comments", "reactions"), ActorUserRef: admin}); err != nil {
		t.Fatal(err)
	}
	if c := policies.take(); len(c) != 0 {
		t.Errorf("a repeat recorded %+v", c)
	}

	// A value outside the catalogue is refused before any write.
	if _, err = fx.registry.Update(ctx, p.ID, peer.UpdateInput{InboundMuted: boolPtr(false),
		InboundFilters: filtersPtr("comments", "everything"), ActorUserRef: admin}); !errors.Is(err, federation.ErrInboundFilterInvalid) {
		t.Fatalf("invalid filter: err = %v, want ErrInboundFilterInvalid", err)
	}
	wantPolicy(t, "after the refused request", mustPeer(t, fx, url), true, "comments", "reactions")
	if c := policies.take(); len(c) != 0 {
		t.Errorf("a refused request recorded %+v", c)
	}

	// Unmuting alone leaves the filters as they are.
	if got, err = fx.registry.Update(ctx, p.ID, peer.UpdateInput{InboundMuted: boolPtr(false), ActorUserRef: admin}); err != nil {
		t.Fatal(err)
	}
	wantPolicy(t, "unmuted", got, false, "comments", "reactions")
	if c := policies.take(); len(c) != 1 || !c[0].Current.Equal(peer.InboundPolicy{Filters: []string{"comments", "reactions"}}) {
		t.Fatalf("unmute changes %+v", c)
	}

	// Block and set a filter in one request: one change of each kind; the
	// block keeps the policy, and so does the unblock.
	if got, err = fx.registry.Update(ctx, p.ID, peer.UpdateInput{Blocked: boolPtr(true),
		InboundFilters: filtersPtr("mature_asset_versions", "comments", "reactions"), ActorUserRef: admin}); err != nil {
		t.Fatal(err)
	}
	if !got.Blocked || got.Enabled {
		t.Fatalf("block with a policy: blocked=%v enabled=%v", got.Blocked, got.Enabled)
	}
	wantPolicy(t, "blocked", got, false, "comments", "reactions", "mature_asset_versions")
	if c := policies.take(); len(c) != 1 {
		t.Fatalf("block with a policy: policy changes %+v, want 1", c)
	}
	wantOneChange(t, controls.take(), admin, p, wantState(true, false), wantState(false, true), "")
	if got, err = fx.registry.Update(ctx, p.ID, peer.UpdateInput{Blocked: boolPtr(false), ActorUserRef: admin}); err != nil {
		t.Fatal(err)
	}
	wantPolicy(t, "unblocked", got, false, "comments", "reactions", "mature_asset_versions")
	if c := policies.take(); len(c) != 0 {
		t.Errorf("the unblock recorded policy changes %+v", c)
	}
	controls.take()

	// An empty list clears the filters.
	if got, err = fx.registry.Update(ctx, p.ID, peer.UpdateInput{InboundFilters: filtersPtr(), ActorUserRef: admin}); err != nil {
		t.Fatal(err)
	}
	wantPolicy(t, "cleared", got, false)
	wantPolicy(t, "cleared, stored", mustPeer(t, fx, url), false)
	if c := policies.take(); len(c) != 1 || !c[0].Current.Equal(peer.InboundPolicy{Filters: []string{}}) {
		t.Fatalf("clear changes %+v", c)
	}

	// The database refuses a value outside the catalogue whatever writes it.
	_, err = fx.pool.Exec(ctx, `UPDATE federation_peers SET inbound_filters = ARRAY['comments','everything'] WHERE id = $1`, p.ID)
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "23514" || pgErr.ConstraintName != "federation_peers_inbound_filters_check" {
		t.Fatalf("direct invalid filter: %v, want the inbound_filters check violation", err)
	}
}
