// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// Matching, overlap, manual shares, exclusions, editing and expiry
// (#1791, ADR 0111 sections 4 to 7, 9 to 11). Every assertion reads the
// persisted rows: shares, links, exclusions, activities, audit.

package policies_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/shares"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/openapi"
)

const (
	asset = federation.ShareObjectKindAsset
	post  = federation.ShareObjectKindPost
)

func ptr[T any](v T) *T { return &v }

// An eligible asset is granted as an ordinary share made by the policy's
// creator: policy-made, to the peer as a whole, no notes, linked to the
// policy, with its own aa:Share from the creator and its
// federation.share.granted audit row carrying the link set and the cause.
func TestPolicy_EligibleAssetIsGranted(t *testing.T) {
	f := newFixture(t)
	a := f.newAsset("public", nil)
	p := f.library(f.creator, nil)
	f.drain()

	s := f.liveShare(asset, a, f.creator)
	if s == nil {
		t.Fatal("the eligible asset was not granted")
	}
	if !s.PolicyMade || s.TargetUserURL != nil || s.Notes != "" || s.Scope != federation.ShareScopeView ||
		s.AllowOriginal || s.AllowAccessCopies || s.ExpiresAt.Valid {
		t.Fatalf("share %+v", s)
	}
	if n := f.count(`SELECT count(*) FROM federation_share_policy_links WHERE share_id = $1 AND policy_id = $2 AND unlinked_at IS NULL`, s.ID, p); n != 1 {
		t.Fatalf("%d links", n)
	}
	if n := f.count(`SELECT count(*) FROM activities WHERE id = $1 AND activity_type = 'aa:Share' AND actor_user_ref = $2`, s.GrantedActivityID, f.creator); n != 1 {
		t.Fatalf("%d aa:Share activities from the creator", n)
	}
	if n := f.count(`SELECT count(*) FROM audit_events WHERE event_type = 'federation.share.granted' AND actor_user_ref = $1
		AND metadata->>'share_id' = $2 AND metadata->>'cause' = 'backfill' AND metadata->'policy_ids' ? $3`,
		f.creator, s.ID.String(), p.String()); n != 1 {
		t.Fatalf("%d granted audit rows with the link set and the cause", n)
	}
	// The policy itself is audited by its creator.
	if n := f.count(`SELECT count(*) FROM audit_events WHERE event_type = 'federation.policy.created' AND metadata->>'policy_id' = $1 AND actor_user_ref = $2`,
		p.String(), f.creator); n != 1 {
		t.Fatalf("%d created audit rows", n)
	}
	// A repeated pass finds the share it made and does nothing.
	f.exec(`INSERT INTO federation_policy_work (kind, policy_id, peer_id, stage, cause) VALUES ('policy', $1, $2, 'linked', 'policy_changed')`, p, f.peer)
	f.drain()
	if n := f.count(`SELECT count(*) FROM federation_shares WHERE object_id = $1`, a); n != 1 {
		t.Fatalf("%d share rows after a repeated pass", n)
	}
}

// An asset that stops matching is withdrawn, reason policy_withdrawn, with
// an aa:Unshare and no exclusion; restored, it is granted again.
func TestPolicy_AssetThatStopsMatchingIsWithdrawn(t *testing.T) {
	f := newFixture(t)
	a := f.newAsset("public", nil)
	f.library(f.creator, nil)
	f.drain()
	first := f.liveShare(asset, a, f.creator)
	if first == nil {
		t.Fatal("not granted")
	}
	f.exec(`UPDATE assets SET deleted_at = now() WHERE id = $1`, a)
	f.drain()
	if f.liveShare(asset, a, f.creator) != nil {
		t.Fatal("a deleted asset is still shared")
	}
	if r := f.revokedReason(first.ID); r != "policy_withdrawn" {
		t.Fatalf("reason %q", r)
	}
	if f.activities(federation.ActivityAAUnshare, a) != 1 || f.exclusions(a) != 0 {
		t.Fatalf("%d aa:Unshare, %d exclusions", f.activities(federation.ActivityAAUnshare, a), f.exclusions(a))
	}
	f.exec(`UPDATE assets SET deleted_at = NULL WHERE id = $1`, a)
	f.drain()
	if f.liveShare(asset, a, f.creator) == nil {
		t.Fatal("a restored asset was not granted again")
	}
}

// Restricted and embargoed assets, remote copies and terminal states are
// never granted by a policy (ADR 0111 section 6). A NULL state is eligible
// (the amendment of 2026-12-25): TestPolicy_NullStateIsEligible.
func TestPolicy_IneligibleAssetsAreNeverGranted(t *testing.T) {
	f := newFixture(t)
	restricted := f.newAsset("restricted", nil)
	embargo := f.newAsset("embargo", nil)
	remote := f.newAsset("public", nil)
	f.exec(`UPDATE assets SET origin_server_id = gen_random_uuid() WHERE id = $1`, remote)
	terminal := f.newAsset("public", nil)
	f.exec(`UPDATE assets SET state_id = $2 WHERE id = $1`, terminal, f.terminal)
	team := f.newAsset("team", nil)
	f.library(f.creator, func(b *openapi.FederationSharePolicyCreate) {
		b.Scope = ptr(openapi.FederationSharePolicyCreateScope("remix"))
	})
	f.drain()
	for name, id := range map[string]uuid.UUID{"restricted": restricted, "embargo": embargo, "remote": remote, "terminal": terminal} {
		if n := f.count(`SELECT count(*) FROM federation_shares WHERE object_id = $1`, id); n != 0 {
			t.Errorf("%s asset: %d shares", name, n)
		}
	}
	if f.liveShare(asset, team, f.creator) == nil {
		t.Fatal("a team-tier asset was not granted")
	}
}

// A local asset with no workflow state (NULL, as every upload is born) is
// eligible at the library and team levels; a terminal state still never
// is; an asset moved from NULL into the terminal state is withdrawn with no
// exclusion; one policy over a NULL, a draft and a terminal asset grants
// exactly the first two (ADR 0111, amendment of 2026-12-25).
func TestPolicy_NullStateIsEligible(t *testing.T) {
	f := newFixture(t)
	team := f.newTeam()
	uploaded := f.newUploadedAsset(nil)
	teamUploaded := f.newUploadedAsset(&team)
	draft := f.newAsset("public", nil)
	terminal := f.newAsset("public", nil)
	f.exec(`UPDATE assets SET state_id = $2 WHERE id = $1`, terminal, f.terminal)
	for _, id := range []uuid.UUID{uploaded, teamUploaded} {
		var null bool
		if err := f.pool.QueryRow(context.Background(), `SELECT state_id IS NULL FROM assets WHERE id = $1`, id).Scan(&null); err != nil || !null {
			t.Fatalf("fixture: asset %s has a state (%v)", id, err)
		}
	}
	p := f.library(f.creator, nil)
	other := f.newUser("team-creator")
	f.grant(other, shares.CapPoliciesAdmin, nil)
	f.create(other, openapi.FederationSharePolicyCreate{Level: openapi.FederationSharePolicyCreateLevelTeam, TeamId: &team})
	f.drain()

	// The library policy: the NULL-state assets and the draft one, never
	// the terminal one.
	got := f.count(`SELECT count(*) FROM federation_shares s JOIN federation_share_policy_links l ON l.share_id = s.id
		WHERE l.policy_id = $1 AND s.revoked_at IS NULL AND s.object_id = ANY($2::uuid[])`, p, []uuid.UUID{uploaded, draft, terminal})
	if got != 2 || f.liveShare(asset, uploaded, f.creator) == nil || f.liveShare(asset, draft, f.creator) == nil {
		t.Fatalf("the library policy over a NULL, a draft and a terminal asset granted %d, want the NULL and the draft", got)
	}
	if n := f.count(`SELECT count(*) FROM federation_shares WHERE object_id = $1`, terminal); n != 0 {
		t.Fatalf("a terminal-state asset: %d shares", n)
	}
	// The team policy grants its team's NULL-state asset.
	if f.liveShare(asset, teamUploaded, other) == nil {
		t.Fatal("the team policy did not grant its team's NULL-state asset")
	}
	// NULL to terminal: withdrawn, no exclusion.
	first := f.liveShare(asset, uploaded, f.creator)
	f.exec(`UPDATE assets SET state_id = $2 WHERE id = $1`, uploaded, f.terminal)
	f.drain()
	if f.liveShare(asset, uploaded, f.creator) != nil {
		t.Fatal("an asset moved into the terminal state is still shared")
	}
	if r := f.revokedReason(first.ID); r != "policy_withdrawn" || f.exclusions(uploaded) != 0 {
		t.Fatalf("reason %q, %d exclusions", r, f.exclusions(uploaded))
	}
}

// A non-terminal state of any asset domain makes an asset eligible,
// whatever the asset's type; a terminal state, or a state of a non-asset
// domain, never does (ADR 0111 section 6, amendment of 2026-12-25 for
// #1813). One library policy over a 3D Object (type 5) in the asset:1
// draft state, an Image in draft, a type 5 asset in the terminal asset:1
// state and an asset holding a post state grants exactly the first two;
// an Image in a non-terminal asset:5 state is granted too, so the rule is
// any asset domain and not asset:1 only. A team policy grants its team's
// type 5 asset:1 asset, and a granted type 5 asset moved into the
// terminal state is withdrawn with no exclusion.
func TestPolicy_AnyAssetDomainStateIsEligible(t *testing.T) {
	f := newFixture(t)
	team := f.newTeam()
	model := f.newAsset("public", nil)
	f.setType(model, 5)
	image := f.newAsset("public", nil)
	modelDeleted := f.newAsset("public", nil)
	f.setType(modelDeleted, 5)
	f.exec(`UPDATE assets SET state_id = $2 WHERE id = $1`, modelDeleted, f.terminal)
	postState := f.newAsset("public", nil)
	f.exec(`UPDATE assets SET state_id = (SELECT id FROM workflow_states WHERE domain = 'post' AND code = 'wip') WHERE id = $1`, postState)
	otherDomain := f.newAsset("public", nil)
	f.exec(`UPDATE assets SET state_id = $2 WHERE id = $1`, otherDomain, f.newState("asset:5", false))
	teamModel := f.newAsset("team", &team)
	f.setType(teamModel, 5)
	var mismatched int
	if err := f.pool.QueryRow(context.Background(), `SELECT count(*) FROM assets a JOIN workflow_states ws ON ws.id = a.state_id
		WHERE a.id = ANY($1::uuid[]) AND ws.domain <> 'asset:' || a.asset_type::text`,
		[]uuid.UUID{model, modelDeleted, postState, otherDomain, teamModel}).Scan(&mismatched); err != nil || mismatched != 5 {
		t.Fatalf("fixture: %d of 5 assets hold a state outside their type's own domain (%v)", mismatched, err)
	}
	p := f.library(f.creator, nil)
	other := f.newUser("team-creator")
	f.grant(other, shares.CapPoliciesAdmin, nil)
	f.create(other, openapi.FederationSharePolicyCreate{Level: openapi.FederationSharePolicyCreateLevelTeam, TeamId: &team})
	f.drain()

	// The library policy over the mixed four grants exactly the type 5
	// draft and the Image draft.
	mixed := []uuid.UUID{model, image, modelDeleted, postState}
	got := f.count(`SELECT count(*) FROM federation_shares s JOIN federation_share_policy_links l ON l.share_id = s.id
		WHERE l.policy_id = $1 AND l.unlinked_at IS NULL AND s.revoked_at IS NULL AND s.object_id = ANY($2::uuid[])`, p, mixed)
	if got != 2 || f.liveShare(asset, model, f.creator) == nil || f.liveShare(asset, image, f.creator) == nil {
		t.Fatalf("the library policy over a type 5 draft, an Image draft, a type 5 terminal and a post-state asset granted %d, want the two drafts", got)
	}
	for name, id := range map[string]uuid.UUID{"terminal": modelDeleted, "post-state": postState} {
		if n := f.count(`SELECT count(*) FROM federation_shares WHERE object_id = $1`, id); n != 0 {
			t.Fatalf("the %s asset: %d shares", name, n)
		}
	}
	// A second asset domain: an Image in a non-terminal asset:5 state.
	if f.liveShare(asset, otherDomain, f.creator) == nil {
		t.Fatal("an asset in a non-terminal asset:5 state was not granted")
	}
	// The team policy grants its team's type 5 asset:1 asset.
	if f.liveShare(asset, teamModel, other) == nil {
		t.Fatal("the team policy did not grant its team's type 5 asset in an asset:1 state")
	}
	// Into the terminal state: withdrawn, no exclusion.
	first := f.liveShare(asset, model, f.creator)
	f.exec(`UPDATE assets SET state_id = $2 WHERE id = $1`, model, f.terminal)
	f.drain()
	if f.liveShare(asset, model, f.creator) != nil {
		t.Fatal("a type 5 asset moved into the terminal state is still shared")
	}
	if r := f.revokedReason(first.ID); r != "policy_withdrawn" || f.exclusions(model) != 0 {
		t.Fatalf("reason %q, %d exclusions", r, f.exclusions(model))
	}
}

// A team asset raised to restricted is withdrawn (no exclusion), and
// granted again when lowered.
func TestPolicy_TierRaisedWithdrawsAndLoweredGrants(t *testing.T) {
	f := newFixture(t)
	a := f.newAsset("team", nil)
	f.library(f.creator, nil)
	f.drain()
	if f.liveShare(asset, a, f.creator) == nil {
		t.Fatal("not granted")
	}
	f.exec(`UPDATE assets SET sensitivity = 'restricted' WHERE id = $1`, a)
	f.drain()
	if f.liveShare(asset, a, f.creator) != nil || f.exclusions(a) != 0 {
		t.Fatal("a restricted asset is still shared, or an exclusion was made")
	}
	f.exec(`UPDATE assets SET sensitivity = 'team' WHERE id = $1`, a)
	f.drain()
	if f.liveShare(asset, a, f.creator) == nil {
		t.Fatal("not granted again when lowered")
	}
}

// Two policies of one grantor and peer covering one asset give one row
// with the merge: the highest scope, the later expiry (none if either has
// none), the byte grants OR'd. Revoking one re-issues the row with the
// other's attributes, a superseding aa:Share and no aa:Unshare; revoking
// both withdraws it.
func TestPolicy_OverlapSameGrantorMergesIntoOneRow(t *testing.T) {
	f := newFixture(t)
	a := f.newAsset("public", nil)
	soon := time.Now().Add(48 * time.Hour).UTC().Truncate(time.Second)
	later := soon.Add(24 * time.Hour)
	p1 := f.library(f.creator, func(b *openapi.FederationSharePolicyCreate) {
		b.Scope = ptr(openapi.FederationSharePolicyCreateScope("view"))
		b.ExpiresAt = &soon
		b.AllowOriginal = ptr(true)
	})
	p2 := f.library(f.creator, func(b *openapi.FederationSharePolicyCreate) {
		b.Scope = ptr(openapi.FederationSharePolicyCreateScope("annotate"))
		b.ExpiresAt = &later
		b.AllowAccessCopies = ptr(true)
	})
	f.drain()
	if n := f.liveCount(asset, a); n != 1 {
		t.Fatalf("%d live rows, want one", n)
	}
	s := f.liveShare(asset, a, f.creator)
	if s.Scope != federation.ShareScopeAnnotate {
		t.Errorf("scope %s, want the highest (annotate)", s.Scope)
	}
	if !s.ExpiresAt.Valid || !s.ExpiresAt.Time.Equal(later) {
		t.Errorf("expiry %v, want the later %v", s.ExpiresAt, later)
	}
	if !s.AllowOriginal || !s.AllowAccessCopies {
		t.Errorf("byte grants %v %v, want both", s.AllowOriginal, s.AllowAccessCopies)
	}
	if n := f.count(`SELECT count(*) FROM federation_share_policy_links WHERE share_id = $1 AND unlinked_at IS NULL AND policy_id IN ($2, $3)`, s.ID, p1, p2); n != 2 {
		t.Fatalf("link set of %d, want both policies", n)
	}

	// A third policy with no expiry: the merge has none.
	p3 := f.library(f.creator, nil)
	f.drain()
	s3 := f.liveShare(asset, a, f.creator)
	if s3.ExpiresAt.Valid || s3.Scope != federation.ShareScopeAnnotate || !s3.AllowOriginal || !s3.AllowAccessCopies {
		t.Fatalf("with a policy without expiry: %+v", s3)
	}
	f.revokePolicy(f.creator, p3)
	f.drain()

	// Revoke p2: re-issued with p1's attributes by a superseding aa:Share.
	before := f.liveShare(asset, a, f.creator)
	unshares := f.activities(federation.ActivityAAUnshare, a)
	f.revokePolicy(f.creator, p2)
	f.drain()
	next := f.liveShare(asset, a, f.creator)
	if next == nil || next.ID == before.ID {
		t.Fatal("not re-issued")
	}
	if next.Scope != federation.ShareScopeView || !next.ExpiresAt.Time.Equal(soon) || !next.AllowOriginal || next.AllowAccessCopies {
		t.Fatalf("re-issued with %+v, want p1's attributes", next)
	}
	if f.activities(federation.ActivityAAUnshare, a) != unshares {
		t.Fatal("a re-issue recorded an aa:Unshare")
	}
	var revokedBy uuid.UUID
	if err := f.pool.QueryRow(context.Background(), `SELECT revoked_activity_id FROM federation_shares WHERE id = $1`, before.ID).Scan(&revokedBy); err != nil {
		t.Fatal(err)
	}
	if revokedBy != next.GrantedActivityID {
		t.Fatalf("the old row names %s, want the successor's aa:Share %s", revokedBy, next.GrantedActivityID)
	}
	if n := f.count(`SELECT count(*) FROM activities n JOIN activities o ON o.id = $2
		WHERE n.id = $1 AND n.payload->>'supersedes_activity_uri' = o.activity_uri`, next.GrantedActivityID, before.GrantedActivityID); n != 1 {
		t.Fatal("the successor's aa:Share does not name the old grant as aa:supersedes")
	}
	if r := f.revokedReason(before.ID); r != "superseded" {
		t.Fatalf("old row reason %q", r)
	}

	// Revoke p1 too: withdrawn.
	f.revokePolicy(f.creator, p1)
	f.drain()
	if f.liveCount(asset, a) != 0 || f.activities(federation.ActivityAAUnshare, a) != unshares+1 {
		t.Fatal("revoking both did not withdraw the share with one aa:Unshare")
	}
	if r := f.revokedReason(next.ID); r != "policy_withdrawn" {
		t.Fatalf("reason %q", r)
	}
	if f.exclusions(a) != 0 {
		t.Fatal("revoking a policy made an exclusion")
	}
}

// Policies of two grantors covering one asset give two rows.
func TestPolicy_DifferentGrantorsTwoRows(t *testing.T) {
	f := newFixture(t)
	other := f.newUser("creator2")
	f.grant(other, shares.CapPoliciesAdmin, nil)
	a := f.newAsset("public", nil)
	f.library(f.creator, nil)
	f.library(other, nil)
	f.drain()
	if f.liveCount(asset, a) != 2 || f.liveShare(asset, a, f.creator) == nil || f.liveShare(asset, a, other) == nil {
		t.Fatalf("%d rows", f.liveCount(asset, a))
	}
}

func (f *fixture) manualGrant(grantor int64, kind federation.ShareObjectKind, id uuid.UUID, caps ...string) openapi.GrantFederationShareResponseObject {
	f.t.Helper()
	resp, err := f.shareAPI.GrantFederationShare(f.identity(grantor, caps...), openapi.GrantFederationShareRequestObject{
		Body: &openapi.FederationShareCreate{
			ObjectKind: openapi.FederationShareCreateObjectKind(kind), ObjectId: id, PeerId: f.peer,
			Scope: openapi.FederationShareCreateScope("view"),
		}})
	if err != nil {
		f.t.Fatal(err)
	}
	return resp
}

func (f *fixture) revokeShare(user int64, id uuid.UUID, caps ...string) openapi.RevokeFederationShareResponseObject {
	f.t.Helper()
	resp, err := f.shareAPI.RevokeFederationShare(f.identity(user, caps...), openapi.RevokeFederationShareRequestObject{Id: id})
	if err != nil {
		f.t.Fatal(err)
	}
	return resp
}

// A manual share by the policy's grantor holds the slot and the policy
// makes nothing; when it is revoked the policy grants, its aa:Share
// superseding the manual one; a manual grant meeting a policy-made row
// still answers 409 with that row.
func TestPolicy_ManualShareHoldsTheSlot(t *testing.T) {
	f := newFixture(t)
	a := f.newAsset("public", nil)
	manual, ok := f.manualGrant(f.creator, asset, a, "system.admin").(openapi.GrantFederationShare201JSONResponse)
	if !ok {
		t.Fatal("manual grant")
	}
	f.library(f.creator, nil)
	f.drain()
	s := f.liveShare(asset, a, f.creator)
	if s == nil || s.ID != uuid.UUID(manual.Id) || s.PolicyMade || f.liveCount(asset, a) != 1 {
		t.Fatalf("the manual share does not hold the slot alone: %+v", s)
	}
	if _, ok := f.revokeShare(f.creator, uuid.UUID(manual.Id)).(openapi.RevokeFederationShare204Response); !ok {
		t.Fatal("revoke the manual share")
	}
	if f.exclusions(a) != 0 {
		t.Fatal("revoking a manual share made an exclusion")
	}
	f.drain()
	made := f.liveShare(asset, a, f.creator)
	if made == nil || !made.PolicyMade {
		t.Fatal("the policy did not grant once the slot was free")
	}
	if n := f.count(`SELECT count(*) FROM activities n JOIN activities o ON o.id = $2
		WHERE n.id = $1 AND n.payload->>'supersedes_activity_uri' = o.activity_uri`, made.GrantedActivityID, uuid.UUID(manual.GrantedActivityId)); n != 1 {
		t.Fatal("the policy-made aa:Share does not supersede the manual one")
	}
	if n := f.count(`SELECT count(*) FROM audit_events WHERE event_type = 'federation.share.granted' AND metadata->>'share_id' = $1
		AND metadata->>'cause' = 'manual_share_ended'`, made.ID.String()); n != 1 {
		t.Fatal("the grant's cause is not manual_share_ended")
	}
	conflict, ok := f.manualGrant(f.creator, asset, a, "system.admin").(openapi.GrantFederationShare409JSONResponse)
	if !ok || uuid.UUID(conflict.Id) != made.ID || !conflict.PolicyMade {
		t.Fatalf("a manual grant meeting a policy-made row: %+v", conflict)
	}
}

// Revoking a policy-made share linked to two policies adds an exclusion
// to both, in the revoke's transaction, and the object is not granted
// again; the revoke needs federation.policies.admin, and the owner who is
// not the grantor is refused.
func TestPolicy_RevokingAPolicyMadeShareExcludesFromEveryLinkedPolicy(t *testing.T) {
	f := newFixture(t)
	a := f.newAsset("public", nil)
	p1 := f.library(f.creator, nil)
	p2 := f.library(f.creator, nil)
	f.drain()
	s := f.liveShare(asset, a, f.creator)
	if s == nil {
		t.Fatal("not granted")
	}
	if _, ok := f.revokeShare(f.owner, s.ID).(openapi.RevokeFederationShare403JSONResponse); !ok {
		t.Fatal("the owner, not the grantor, revoked a policy-made share")
	}
	if _, ok := f.revokeShare(f.creator, s.ID, "federation.read").(openapi.RevokeFederationShare403JSONResponse); !ok {
		t.Fatal("the grantor without federation.policies.admin revoked a policy-made share")
	}
	admin := f.newUser("policy-admin")
	if _, ok := f.revokeShare(admin, s.ID, shares.CapPoliciesAdmin).(openapi.RevokeFederationShare204Response); !ok {
		t.Fatal("a federation.policies.admin holder could not revoke")
	}
	for _, p := range []uuid.UUID{p1, p2} {
		if n := f.count(`SELECT count(*) FROM federation_share_policy_exclusions WHERE policy_id = $1 AND object_kind = 'asset'
			AND object_id = $2 AND from_share_id = $3 AND created_by_user_ref = $4`, p, a, s.ID, admin); n != 1 {
			t.Fatalf("policy %s: %d exclusions", p, n)
		}
	}
	if r := f.revokedReason(s.ID); r != "user_revoked" {
		t.Fatalf("reason %q", r)
	}
	// The aa:Unshare is the grantor's.
	if n := f.count(`SELECT count(*) FROM activities a JOIN federation_shares s ON s.revoked_activity_id = a.id
		WHERE s.id = $1 AND a.activity_type = 'aa:Unshare' AND a.actor_user_ref = $2`, s.ID, f.creator); n != 1 {
		t.Fatal("the aa:Unshare is not the grantor's")
	}
	f.drain()
	f.exec(`INSERT INTO federation_policy_work (kind, policy_id, peer_id, stage, cause) VALUES ('policy', $1, $2, 'linked', 'policy_changed')`, p1, f.peer)
	f.drain()
	if f.liveCount(asset, a) != 0 {
		t.Fatal("an excluded object was granted again")
	}
	// Removing one exclusion is a decision: that policy covers it again.
	resp, err := f.admin.RemoveFederationSharePolicyExclusion(f.as(admin), openapi.RemoveFederationSharePolicyExclusionRequestObject{Id: p1, ObjectKind: "asset", ObjectId: a})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := resp.(openapi.RemoveFederationSharePolicyExclusion204Response); !ok {
		t.Fatalf("remove exclusion: %T", resp)
	}
	f.drain()
	again := f.liveShare(asset, a, f.creator)
	if again == nil {
		t.Fatal("not granted after the exclusion was removed")
	}
	if n := f.count(`SELECT count(*) FROM federation_share_policy_links WHERE share_id = $1 AND unlinked_at IS NULL`, again.ID); n != 1 {
		t.Fatalf("link set of %d, want only the policy without the exclusion", n)
	}
}

// The expiry sweeper's retirement and the processor's withdrawal make no
// exclusion; an exclusion never revokes a manual share.
func TestPolicy_OnlyAnAdminRevokeMakesAnExclusion(t *testing.T) {
	f := newFixture(t)
	a := f.newAsset("public", nil)
	b := f.newAsset("public", nil)
	in := time.Now().Add(time.Hour).UTC()
	p := f.library(f.creator, func(c *openapi.FederationSharePolicyCreate) { c.ExpiresAt = &in })
	f.drain()
	sa := f.liveShare(asset, a, f.creator)
	if sa == nil || f.liveShare(asset, b, f.creator) == nil {
		t.Fatal("not granted")
	}
	// The sweeper retires an expired policy-made share as any share.
	f.exec(`UPDATE federation_shares SET expires_at = now() - interval '1 second' WHERE id = $1`, sa.ID)
	sw := shares.NewSweeper(shares.DefaultSweeperConfig(), f.reg, f.proc.Granter.Activities, f.auditRec,
		func(context.Context, uuid.UUID) (shares.PeerInfo, error) {
			return shares.PeerInfo{InstanceURL: f.peerURL}, nil
		},
		func(context.Context) string { return baseURL }, func(context.Context, int64) string { return "u" }, nil)
	if _, errs := sw.SweepOnce(context.Background()); len(errs) != 0 {
		t.Fatal(errs)
	}
	if f.revokedReason(sa.ID) != "expired" || f.exclusions(a) != 0 {
		t.Fatal("the sweeper's retirement made an exclusion")
	}
	// The processor's withdrawal makes none either.
	f.exec(`UPDATE assets SET sensitivity = 'restricted' WHERE id = $1`, b)
	f.drain()
	if f.liveShare(asset, b, f.creator) != nil || f.exclusions(b) != 0 {
		t.Fatal("the processor's withdrawal made an exclusion")
	}
	// A manual share by another user is untouched by an exclusion.
	c := f.newAsset("public", nil)
	manual, ok := f.manualGrant(f.owner, asset, c).(openapi.GrantFederationShare201JSONResponse)
	if !ok {
		t.Fatal("owner's manual grant")
	}
	f.drain()
	resp, err := f.admin.AddFederationSharePolicyExclusion(f.as(f.creator), openapi.AddFederationSharePolicyExclusionRequestObject{
		Id: p, Body: &openapi.FederationSharePolicyExclusionCreate{ObjectKind: "asset", ObjectId: c}})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := resp.(openapi.AddFederationSharePolicyExclusion201JSONResponse); !ok {
		t.Fatalf("add exclusion: %T", resp)
	}
	f.drain()
	if f.liveShare(asset, c, f.creator) != nil {
		t.Fatal("the policy-made share of an excluded object is live")
	}
	if s := f.liveShare(asset, c, f.owner); s == nil || s.ID != uuid.UUID(manual.Id) {
		t.Fatal("an exclusion revoked a manual share")
	}
}

// Editing the scope or a byte grant re-issues the covered shares; editing
// the peer, level or team is refused, as is any edit of a revoked policy.
func TestPolicy_EditReissues(t *testing.T) {
	f := newFixture(t)
	a := f.newAsset("public", nil)
	p := f.library(f.creator, nil)
	f.drain()
	first := f.liveShare(asset, a, f.creator)
	update := func(body openapi.FederationSharePolicyUpdate) openapi.UpdateFederationSharePolicyResponseObject {
		t.Helper()
		resp, err := f.admin.UpdateFederationSharePolicy(f.as(f.creator), openapi.UpdateFederationSharePolicyRequestObject{Id: p, Body: &body})
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}
	if _, ok := update(openapi.FederationSharePolicyUpdate{Scope: "comment"}).(openapi.UpdateFederationSharePolicy200JSONResponse); !ok {
		t.Fatal("scope edit")
	}
	f.drain()
	second := f.liveShare(asset, a, f.creator)
	if second == nil || second.ID == first.ID || second.Scope != federation.ShareScopeComment {
		t.Fatalf("a scope edit did not re-issue: %+v", second)
	}
	if _, ok := update(openapi.FederationSharePolicyUpdate{Scope: "comment", AllowOriginal: true}).(openapi.UpdateFederationSharePolicy200JSONResponse); !ok {
		t.Fatal("byte grant edit")
	}
	f.drain()
	third := f.liveShare(asset, a, f.creator)
	if third == nil || third.ID == second.ID || !third.AllowOriginal {
		t.Fatalf("a byte grant edit did not re-issue: %+v", third)
	}
	if n := f.count(`SELECT count(*) FROM audit_events WHERE event_type = 'federation.policy.updated' AND metadata->>'policy_id' = $1
		AND metadata->'changes'->'allow_original'->>'after' = 'true'`, p.String()); n != 1 {
		t.Fatal("the edit's audit does not carry before and after")
	}
	team := f.newTeam()
	level := "team"
	for name, body := range map[string]openapi.FederationSharePolicyUpdate{
		"peer":  {Scope: "view", PeerId: ptr(f.peer)},
		"level": {Scope: "view", Level: &level},
		"team":  {Scope: "view", TeamId: &team},
	} {
		if _, ok := update(body).(openapi.UpdateFederationSharePolicy400JSONResponse); !ok {
			t.Errorf("editing the %s was not refused", name)
		}
	}
	f.revokePolicy(f.creator, p)
	if _, ok := update(openapi.FederationSharePolicyUpdate{Scope: "view"}).(openapi.UpdateFederationSharePolicy409JSONResponse); !ok {
		t.Fatal("a revoked policy was edited")
	}
}

// A policy's expiry ends it at that instant through due work, without
// the sweeper: its only share expires with it and is retired, reason
// expired, by the processor.
func TestPolicy_ExpiryEndsThePolicyThroughDueWork(t *testing.T) {
	f := newFixture(t)
	a := f.newAsset("public", nil)
	var at time.Time
	if err := f.pool.QueryRow(context.Background(), `SELECT date_trunc('milliseconds', now() + interval '2 seconds')`).Scan(&at); err != nil {
		t.Fatal(err)
	}
	p := f.library(f.creator, func(b *openapi.FederationSharePolicyCreate) { b.ExpiresAt = &at })
	f.drain()
	s := f.liveShare(asset, a, f.creator)
	if s == nil || !s.ExpiresAt.Valid || !s.ExpiresAt.Time.Equal(at) {
		t.Fatalf("share %+v, want the policy's expiry", s)
	}
	if n := f.count(`SELECT count(*) FROM federation_policy_work WHERE policy_id = $1 AND not_before = $2`, p, at); n != 1 {
		t.Fatalf("%d due rows at the expiry", n)
	}
	time.Sleep(time.Until(at) + 200*time.Millisecond)
	f.drain()
	var revoked bool
	if err := f.pool.QueryRow(context.Background(), `SELECT revoked_at IS NOT NULL FROM federation_shares WHERE id = $1`, s.ID).Scan(&revoked); err != nil {
		t.Fatal(err)
	}
	if !revoked || f.revokedReason(s.ID) != "expired" {
		t.Fatal("the due work did not retire the share as expired")
	}
	if n := f.count(`SELECT count(*) FROM audit_events WHERE event_type = 'federation.share.revoked' AND metadata->>'share_id' = $1
		AND metadata->>'retired_by' = 'policy_processor'`, s.ID.String()); n != 1 {
		t.Fatal("not retired by the processor")
	}
	resp, err := f.admin.UpdateFederationSharePolicy(f.as(f.creator), openapi.UpdateFederationSharePolicyRequestObject{Id: p,
		Body: &openapi.FederationSharePolicyUpdate{Scope: "view"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := resp.(openapi.UpdateFederationSharePolicy409JSONResponse); !ok {
		t.Fatal("an expired policy was edited")
	}
}

// On the wire a policy-made share is an ordinary one (ADR 0111 section
// 18): its aa:Share carries exactly the members a manual grant's does,
// nothing about the policy, and a policy makes no collection share.
func TestPolicy_WireIsOrdinary(t *testing.T) {
	f := newFixture(t)
	manualAsset := f.newAsset("restricted", nil) // never covered by the policy
	policyAsset := f.newAsset("public", nil)
	manual, ok := f.manualGrant(f.owner, asset, manualAsset).(openapi.GrantFederationShare201JSONResponse)
	if !ok {
		t.Fatal("manual grant")
	}
	f.library(f.creator, nil)
	f.drain()
	made := f.liveShare(asset, policyAsset, f.creator)
	if made == nil {
		t.Fatal("not granted")
	}
	keys := func(activity uuid.UUID) string {
		t.Helper()
		var k string
		if err := f.pool.QueryRow(context.Background(), `SELECT string_agg(k, ',' ORDER BY k) FROM activities a, jsonb_object_keys(a.payload) k
			WHERE a.id = $1`, activity).Scan(&k); err != nil {
			t.Fatal(err)
		}
		return k
	}
	if m, p := keys(uuid.UUID(manual.GrantedActivityId)), keys(made.GrantedActivityID); m != p {
		t.Fatalf("payload members differ: manual %s, policy-made %s", m, p)
	}
	if n := f.count(`SELECT count(*) FROM federation_shares WHERE peer_id = $1 AND object_kind NOT IN ('asset', 'post')`, f.peer); n != 0 {
		t.Fatalf("%d shares of another kind", n)
	}
}
