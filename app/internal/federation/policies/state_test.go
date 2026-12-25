// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// Suspended and held policies, posts, the team level, refusals and
// permissions (#1791, ADR 0111 sections 2, 7, 12, 16).

package policies_test

import (
	"context"
	"encoding/json"
	"slices"
	"testing"

	"github.com/google/uuid"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/auth"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/shares"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/openapi"
)

func (f *fixture) policyState(id uuid.UUID) openapi.FederationSharePolicy {
	f.t.Helper()
	resp, err := f.admin.GetFederationSharePolicy(f.identity(f.owner, "federation.read"), openapi.GetFederationSharePolicyRequestObject{Id: id})
	if err != nil {
		f.t.Fatal(err)
	}
	v, ok := resp.(openapi.GetFederationSharePolicy200JSONResponse)
	if !ok {
		f.t.Fatalf("get policy: %T", resp)
	}
	return openapi.FederationSharePolicy(v)
}

// Clearing auto-sync suspends the peer's policies: their shares are
// withdrawn, their exclusions kept. Setting it again runs a full pass.
func TestPolicy_ClearingAutoSyncSuspends(t *testing.T) {
	f := newFixture(t)
	a := f.newAsset("public", nil)
	b := f.newAsset("public", nil)
	p := f.library(f.creator, nil)
	f.drain()
	resp, err := f.admin.AddFederationSharePolicyExclusion(f.as(f.creator), openapi.AddFederationSharePolicyExclusionRequestObject{
		Id: p, Body: &openapi.FederationSharePolicyExclusionCreate{ObjectKind: "asset", ObjectId: b}})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := resp.(openapi.AddFederationSharePolicyExclusion201JSONResponse); !ok {
		t.Fatalf("exclusion: %T", resp)
	}
	f.drain()
	if f.liveShare(asset, a, f.creator) == nil || f.liveShare(asset, b, f.creator) != nil {
		t.Fatal("setup")
	}
	f.exec(`UPDATE federation_peers SET trust_tier = 'connected' WHERE id = $1`, f.peer)
	f.drain()
	if f.liveShare(asset, a, f.creator) != nil {
		t.Fatal("a suspended policy's share is live")
	}
	if f.exclusions(b) != 1 {
		t.Fatal("suspension dropped the exclusion")
	}
	st := f.policyState(p)
	if st.State != openapi.FederationSharePolicyStateSuspended || st.SuspendedReason == nil ||
		*st.SuspendedReason != openapi.FederationSharePolicySuspendedReasonPeerNotAutoSync {
		t.Fatalf("state %+v", st)
	}
	if n := f.count(`SELECT count(*) FROM audit_events WHERE event_type = 'federation.policy.suspended' AND metadata->>'policy_id' = $1
		AND metadata->>'condition' = 'peer_not_auto_sync'`, p.String()); n != 1 {
		t.Fatalf("%d suspended audit rows", n)
	}
	f.exec(`UPDATE federation_peers SET trust_tier = 'auto-sync' WHERE id = $1`, f.peer)
	f.drain()
	if f.liveShare(asset, a, f.creator) == nil || f.liveShare(asset, b, f.creator) != nil {
		t.Fatal("setting auto-sync again did not run a full pass with the exclusion applied")
	}
	if n := f.count(`SELECT count(*) FROM audit_events WHERE event_type = 'federation.policy.resumed' AND metadata->>'policy_id' = $1`, p.String()); n != 1 {
		t.Fatalf("%d resumed audit rows", n)
	}
}

// Disabling the peer holds it: nothing withdrawn, nothing granted;
// re-enabling runs a full pass that grants and withdraws what changed.
func TestPolicy_DisabledPeerIsHeld(t *testing.T) {
	f := newFixture(t)
	a := f.newAsset("public", nil)
	f.library(f.creator, nil)
	f.drain()
	if f.liveShare(asset, a, f.creator) == nil {
		t.Fatal("not granted")
	}
	f.exec(`UPDATE federation_peers SET enabled = FALSE WHERE id = $1`, f.peer)
	f.exec(`UPDATE assets SET deleted_at = now() WHERE id = $1`, a)
	b := f.newAsset("public", nil)
	f.drain()
	if f.liveShare(asset, a, f.creator) == nil {
		t.Fatal("a held peer's share was withdrawn")
	}
	if f.liveShare(asset, b, f.creator) != nil {
		t.Fatal("a held peer was granted something")
	}
	f.exec(`UPDATE federation_peers SET enabled = TRUE WHERE id = $1`, f.peer)
	f.drain()
	if f.liveShare(asset, a, f.creator) != nil || f.liveShare(asset, b, f.creator) == nil {
		t.Fatal("re-enabling did not run a full pass")
	}
}

// newStoredAsset makes a public asset with a stored original.
func (f *fixture) newStoredAsset() (uuid.UUID, string, int64) {
	f.t.Helper()
	hash := randHex(f.t, 32)
	f.exec(`INSERT INTO storage_objects (hash, size_bytes, backend) VALUES ($1, 42, 'fs')`, hash)
	id := uuid.New()
	f.assets = append(f.assets, id)
	f.exec(`INSERT INTO assets (id, title, asset_type, owner_user_ref, sensitivity, state_id, file_hash, file_size_bytes)
		VALUES ($1, 'Stored', 1, $2, 'public', $3, $4, 42)`, id, f.owner, f.draft, hash)
	return id, hash, 42
}

// A creator who loses federation.policies.admin is suspended at the sweep;
// their policy-made shares' byte fetches are refused at once, before it.
// A creator who is not the asset's owner and not system.admin can have
// the bytes fetched while they hold the capability (the owner.go
// extension).
func TestPolicy_CreatorLosingTheCapability(t *testing.T) {
	f := newFixture(t)
	a, hash, size := f.newStoredAsset()
	p := f.library(f.creator, func(b *openapi.FederationSharePolicyCreate) { b.AllowOriginal = ptr(true) })
	f.drain()
	if s := f.liveShare(asset, a, f.creator); s == nil || !s.AllowOriginal {
		t.Fatal("not granted with the original")
	}
	fetch := func() shares.OriginalFetchDecision {
		t.Helper()
		d, err := f.reg.CanPeerFetchOriginal(context.Background(), shares.OriginalFetchRequest{PeerID: f.peer, AssetID: a, SHA256: hash, Size: size})
		if err != nil {
			t.Fatal(err)
		}
		return d
	}
	if d := fetch(); !d.Allowed {
		t.Fatalf("a policy-made share of a creator holding the capability refused: %s", d.Reason)
	}
	f.exec(`DELETE FROM user_capability_grants WHERE user_ref = $1 AND capability_code = $2`, f.creator, shares.CapPoliciesAdmin)
	if d := fetch(); d.Allowed || d.Reason != shares.RejectReasonGrantorNotOwner {
		t.Fatalf("after the capability was removed: %+v", d)
	}
	if f.liveShare(asset, a, f.creator) == nil {
		t.Fatal("withdrawn before the sweep")
	}
	n, err := f.proc.Sweep(context.Background())
	if err != nil || n != 1 {
		t.Fatalf("sweep: %d %v", n, err)
	}
	f.drain()
	if f.liveShare(asset, a, f.creator) != nil {
		t.Fatal("the sweep did not suspend the policy")
	}
	st := f.policyState(p)
	if st.SuspendedReason == nil || *st.SuspendedReason != openapi.FederationSharePolicySuspendedReasonCreatorLacksAuthority {
		t.Fatalf("state %+v", st)
	}
	// Regaining it: the sweep resumes the policy and a full pass grants.
	f.grant(f.creator, shares.CapPoliciesAdmin, nil)
	if n, err := f.proc.Sweep(context.Background()); err != nil || n != 1 {
		t.Fatalf("sweep: %d %v", n, err)
	}
	f.drain()
	if f.liveShare(asset, a, f.creator) == nil {
		t.Fatal("not granted again after the creator regained the capability")
	}
}

// Only local, live, public, published posts are granted; an org-only
// post never is; attaching a restricted asset to a granted post withdraws
// it, and detaching it grants it again.
func TestPolicy_Posts(t *testing.T) {
	f := newFixture(t)
	pub := f.newAsset("public", nil)
	good := f.newPost("public", nil, false, pub)
	orgOnly := f.newPost("org-only", nil, false)
	draft := f.newPost("public", nil, true)
	deleted := f.newPost("public", nil, false)
	f.exec(`UPDATE posts SET deleted_at = now() WHERE id = $1`, deleted)
	remote := f.newPost("public", nil, false)
	f.exec(`UPDATE posts SET origin_server_id = gen_random_uuid() WHERE id = $1`, remote)
	f.library(f.creator, func(b *openapi.FederationSharePolicyCreate) { b.AllowOriginal = ptr(true) })
	f.drain()
	s := f.liveShare(post, good, f.creator)
	if s == nil || s.AllowOriginal || s.AllowAccessCopies {
		t.Fatalf("the public published post: %+v (a post share carries no byte grant)", s)
	}
	for name, id := range map[string]uuid.UUID{"org-only": orgOnly, "wip": draft, "deleted": deleted, "remote": remote} {
		if n := f.count(`SELECT count(*) FROM federation_shares WHERE object_id = $1`, id); n != 0 {
			t.Errorf("%s post: %d shares", name, n)
		}
	}
	restricted := f.newAsset("restricted", nil)
	f.exec(`INSERT INTO post_assets (post_id, asset_id, sort_order) VALUES ($1, $2, 9)`, good, restricted)
	f.drain()
	if f.liveShare(post, good, f.creator) != nil {
		t.Fatal("a post carrying a restricted asset is shared")
	}
	f.exec(`DELETE FROM post_assets WHERE post_id = $1 AND asset_id = $2`, good, restricted)
	f.drain()
	if f.liveShare(post, good, f.creator) == nil {
		t.Fatal("not granted again once the restricted asset was detached")
	}
	// An attached asset's own tier rising withdraws every post carrying it.
	f.exec(`UPDATE assets SET sensitivity = 'embargo' WHERE id = $1`, pub)
	f.drain()
	if f.liveShare(post, good, f.creator) != nil {
		t.Fatal("a post whose attached asset rose to embargo is shared")
	}
	f.exec(`UPDATE assets SET sensitivity = 'public' WHERE id = $1`, pub)
	f.exec(`UPDATE posts SET visibility = 'org-only' WHERE id = $1`, good)
	f.drain()
	if f.liveShare(post, good, f.creator) != nil {
		t.Fatal("a post that left public is shared")
	}
}

// A team policy covers only its team's assets and posts; moving an asset
// between teams moves its share; a soft-deleted team suspends the policy.
func TestPolicy_TeamLevel(t *testing.T) {
	f := newFixture(t)
	t1, t2 := f.newTeam(), f.newTeam()
	in := f.newAsset("public", &t1)
	out := f.newAsset("public", &t2)
	none := f.newAsset("public", nil)
	inPost := f.newPost("public", &t1, false)
	outPost := f.newPost("public", nil, false)
	team := func(id uuid.UUID) uuid.UUID {
		return f.create(f.creator, openapi.FederationSharePolicyCreate{Level: openapi.FederationSharePolicyCreateLevelTeam, TeamId: &id})
	}
	p1 := team(t1)
	f.drain()
	if f.liveShare(asset, in, f.creator) == nil || f.liveShare(post, inPost, f.creator) == nil {
		t.Fatal("the team's asset or post was not granted")
	}
	for name, id := range map[string]uuid.UUID{"other team": out, "no team": none, "post outside": outPost} {
		if n := f.count(`SELECT count(*) FROM federation_shares WHERE object_id = $1`, id); n != 0 {
			t.Errorf("%s: %d shares", name, n)
		}
	}
	// Moving the asset out withdraws it.
	f.exec(`UPDATE assets SET team_id = $2 WHERE id = $1`, in, t2)
	f.drain()
	if f.liveShare(asset, in, f.creator) != nil {
		t.Fatal("an asset moved out of the team is still shared")
	}
	// With a policy of the other team, moving it back and forth moves the
	// share between them.
	p2 := team(t2)
	f.drain()
	s := f.liveShare(asset, in, f.creator)
	if s == nil || f.liveShare(asset, out, f.creator) == nil {
		t.Fatal("the second team's policy did not grant its assets")
	}
	f.exec(`UPDATE assets SET team_id = $2 WHERE id = $1`, in, t1)
	f.drain()
	moved := f.liveShare(asset, in, f.creator)
	if moved == nil || f.liveCount(asset, in) != 1 {
		t.Fatal("the moved asset is not shared once")
	}
	if n := f.count(`SELECT count(*) FROM federation_share_policy_links WHERE share_id = $1 AND unlinked_at IS NULL AND policy_id = $2`, moved.ID, p1); n != 1 {
		t.Fatal("the moved share is not kept for its new team's policy")
	}
	if n := f.count(`SELECT count(*) FROM federation_share_policy_links WHERE share_id = $1 AND unlinked_at IS NULL AND policy_id = $2`, moved.ID, p2); n != 0 {
		t.Fatal("the moved share is still kept for its old team's policy")
	}
	// Soft-deleting the team suspends its policy.
	f.exec(`UPDATE teams SET deleted_at = now() WHERE id = $1`, t1)
	f.drain()
	if f.liveShare(asset, in, f.creator) != nil || f.liveShare(post, inPost, f.creator) != nil {
		t.Fatal("a deleted team's policy still shares")
	}
	st := f.policyState(p1)
	if st.SuspendedReason == nil || *st.SuspendedReason != openapi.FederationSharePolicySuspendedReasonTeamUnavailable {
		t.Fatalf("state %+v", st)
	}
}

// Creating or editing a policy is refused (400) unless the peer is
// enabled, connected, not blocked, auto-sync and holds share-lifecycle-1;
// the shape of the request is checked too.
func TestPolicy_Refusals(t *testing.T) {
	f := newFixture(t)
	p := f.library(f.creator, nil)
	create := func(body openapi.FederationSharePolicyCreate) openapi.CreateFederationSharePolicyResponseObject {
		t.Helper()
		resp, err := f.admin.CreateFederationSharePolicy(f.as(f.creator), openapi.CreateFederationSharePolicyRequestObject{Body: &body})
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}
	edit := func() openapi.UpdateFederationSharePolicyResponseObject {
		t.Helper()
		resp, err := f.admin.UpdateFederationSharePolicy(f.as(f.creator), openapi.UpdateFederationSharePolicyRequestObject{Id: p,
			Body: &openapi.FederationSharePolicyUpdate{Scope: "comment"}})
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}
	lib := openapi.FederationSharePolicyCreate{PeerId: f.peer, Level: openapi.FederationSharePolicyCreateLevelLibrary}
	for name, set := range map[string]string{
		"disabled":              `enabled = FALSE`,
		"blocked":               `enabled = FALSE, blocked = TRUE`,
		"not connected":         `status = 'pending_outbound'`,
		"connected tier":        `trust_tier = 'connected'`,
		"directory-listed tier": `trust_tier = 'directory-listed'`,
		"no share-lifecycle-1":  `capabilities = '["original-transfer-1"]'::jsonb`,
	} {
		f.exec(`UPDATE federation_peers SET `+set+` WHERE id = $1`, f.peer)
		if _, ok := create(lib).(openapi.CreateFederationSharePolicy400JSONResponse); !ok {
			t.Errorf("%s: create was not refused", name)
		}
		if _, ok := edit().(openapi.UpdateFederationSharePolicy400JSONResponse); !ok {
			t.Errorf("%s: edit was not refused", name)
		}
		f.exec(`UPDATE federation_peers SET enabled = TRUE, blocked = FALSE, status = 'connected', trust_tier = 'auto-sync',
			capabilities = '["share-lifecycle-1","original-transfer-1"]'::jsonb WHERE id = $1`, f.peer)
	}
	team := f.newTeam()
	deleted := f.newTeam()
	f.exec(`UPDATE teams SET deleted_at = now() WHERE id = $1`, deleted)
	for name, body := range map[string]openapi.FederationSharePolicyCreate{
		"team without team_id":   {PeerId: f.peer, Level: openapi.FederationSharePolicyCreateLevelTeam},
		"library with team_id":   {PeerId: f.peer, Level: openapi.FederationSharePolicyCreateLevelLibrary, TeamId: &team},
		"a deleted team":         {PeerId: f.peer, Level: openapi.FederationSharePolicyCreateLevelTeam, TeamId: &deleted},
		"an unknown team":        {PeerId: f.peer, Level: openapi.FederationSharePolicyCreateLevelTeam, TeamId: ptr(uuid.New())},
		"a rule with no include": {PeerId: f.peer, Level: "rule"},
		"scope edit":             {PeerId: f.peer, Level: openapi.FederationSharePolicyCreateLevelLibrary, Scope: ptr(openapi.FederationSharePolicyCreateScope("edit"))},
		"an expiry in the past":  {PeerId: f.peer, Level: openapi.FederationSharePolicyCreateLevelLibrary, ExpiresAt: ptr(f.dbNow().Add(-1))},
	} {
		if _, ok := create(body).(openapi.CreateFederationSharePolicy400JSONResponse); !ok {
			t.Errorf("%s was not refused", name)
		}
	}
	if _, ok := create(openapi.FederationSharePolicyCreate{PeerId: uuid.New(), Level: "library"}).(openapi.CreateFederationSharePolicy404JSONResponse); !ok {
		t.Error("an unknown peer did not answer 404")
	}
	if n := f.count(`SELECT count(*) FROM federation_share_policies WHERE peer_id = $1`, f.peer); n != 1 {
		t.Fatalf("%d policies; refusals wrote some", n)
	}
}

// Writes need federation.policies.admin held globally (system.admin
// counts); reads need federation.read or the capability; a team-scoped
// grant of the capability authorises nothing.
func TestPolicy_Permissions(t *testing.T) {
	f := newFixture(t)
	p := f.library(f.creator, nil)
	team := f.newTeam()
	scoped := f.newUser("scoped")
	f.grant(scoped, shares.CapPoliciesAdmin, &team)
	scopedID := f.resolver.LoadIdentity(context.Background(), scoped)
	if scopedID.Can(shares.CapPoliciesAdmin) || !scopedID.Can(shares.CapPoliciesAdmin, auth.InTeam(team)) {
		t.Fatal("fixture: the scoped grant did not load as scoped")
	}
	body := &openapi.FederationSharePolicyCreate{PeerId: f.peer, Level: openapi.FederationSharePolicyCreateLevelLibrary}
	ctxs := map[string]context.Context{
		"no capability":   f.identity(f.owner),
		"federation.read": f.identity(f.owner, "federation.read"),
		"team-scoped":     auth.WithIdentity(context.Background(), scopedID),
	}
	for name, ctx := range ctxs {
		if r, _ := f.admin.CreateFederationSharePolicy(ctx, openapi.CreateFederationSharePolicyRequestObject{Body: body}); !is[openapi.CreateFederationSharePolicy403JSONResponse](r) {
			t.Errorf("%s created a policy: %T", name, r)
		}
		if r, _ := f.admin.RevokeFederationSharePolicy(ctx, openapi.RevokeFederationSharePolicyRequestObject{Id: p}); !is[openapi.RevokeFederationSharePolicy403JSONResponse](r) {
			t.Errorf("%s revoked a policy: %T", name, r)
		}
		if r, _ := f.admin.UpdateFederationSharePolicy(ctx, openapi.UpdateFederationSharePolicyRequestObject{Id: p, Body: &openapi.FederationSharePolicyUpdate{Scope: "view"}}); !is[openapi.UpdateFederationSharePolicy403JSONResponse](r) {
			t.Errorf("%s edited a policy: %T", name, r)
		}
		if r, _ := f.admin.AddFederationSharePolicyExclusion(ctx, openapi.AddFederationSharePolicyExclusionRequestObject{Id: p,
			Body: &openapi.FederationSharePolicyExclusionCreate{ObjectKind: "asset", ObjectId: uuid.New()}}); !is[openapi.AddFederationSharePolicyExclusion403JSONResponse](r) {
			t.Errorf("%s added an exclusion: %T", name, r)
		}
		if r, _ := f.admin.RemoveFederationSharePolicyExclusion(ctx, openapi.RemoveFederationSharePolicyExclusionRequestObject{Id: p, ObjectKind: "asset", ObjectId: uuid.New()}); !is[openapi.RemoveFederationSharePolicyExclusion403JSONResponse](r) {
			t.Errorf("%s removed an exclusion: %T", name, r)
		}
	}
	for name, ctx := range map[string]context.Context{"no capability": ctxs["no capability"], "team-scoped": ctxs["team-scoped"]} {
		if r, _ := f.admin.ListFederationSharePolicies(ctx, openapi.ListFederationSharePoliciesRequestObject{}); !is[openapi.ListFederationSharePolicies403JSONResponse](r) {
			t.Errorf("%s listed policies: %T", name, r)
		}
		if r, _ := f.admin.GetFederationSharePolicy(ctx, openapi.GetFederationSharePolicyRequestObject{Id: p}); !is[openapi.GetFederationSharePolicy403JSONResponse](r) {
			t.Errorf("%s read a policy: %T", name, r)
		}
		if r, _ := f.admin.ListFederationSharePolicyShares(ctx, openapi.ListFederationSharePolicySharesRequestObject{Id: p}); !is[openapi.ListFederationSharePolicyShares403JSONResponse](r) {
			t.Errorf("%s read a policy's shares: %T", name, r)
		}
		if r, _ := f.admin.ListFederationSharePolicyExclusions(ctx, openapi.ListFederationSharePolicyExclusionsRequestObject{Id: p}); !is[openapi.ListFederationSharePolicyExclusions403JSONResponse](r) {
			t.Errorf("%s read a policy's exclusions: %T", name, r)
		}
	}
	for name, ctx := range map[string]context.Context{
		"federation.read":           ctxs["federation.read"],
		"federation.policies.admin": f.as(f.owner),
		"system.admin":              f.identity(f.owner, "system.admin"),
	} {
		if r, _ := f.admin.ListFederationSharePolicies(ctx, openapi.ListFederationSharePoliciesRequestObject{Params: openapi.ListFederationSharePoliciesParams{PeerId: &f.peer}}); !is[openapi.ListFederationSharePolicies200JSONResponse](r) {
			t.Errorf("%s could not list policies: %T", name, r)
		}
	}
	if r, _ := f.admin.ListFederationSharePolicies(context.Background(), openapi.ListFederationSharePoliciesRequestObject{}); !is[openapi.ListFederationSharePolicies401JSONResponse](r) {
		t.Errorf("no identity: %T", r)
	}
	// system.admin counts as the capability for writes.
	if r, _ := f.admin.UpdateFederationSharePolicy(f.identity(f.owner, "system.admin"), openapi.UpdateFederationSharePolicyRequestObject{Id: p,
		Body: &openapi.FederationSharePolicyUpdate{Scope: "comment"}}); !is[openapi.UpdateFederationSharePolicy200JSONResponse](r) {
		t.Errorf("system.admin could not edit: %T", r)
	}
	// The creator stays the grantor; the audit names the editor.
	if n := f.count(`SELECT count(*) FROM federation_share_policies WHERE id = $1 AND created_by_user_ref = $2 AND updated_by_user_ref = $3`,
		p, f.creator, f.owner); n != 1 {
		t.Fatal("an edit changed the creator or did not record the editor")
	}
}

func is[T any](v any) bool {
	_, ok := v.(T)
	return ok
}

// A capability change that alters which byte grants an aa:Share can tell
// the peer re-issues the policy-made shares carrying one (ADR 0111 section
// 12, "any other capability change"); any other capability change, and a
// share with no byte grant, re-issue nothing.
func TestPolicy_CapabilityChangeRetellsByteGrants(t *testing.T) {
	f := newFixture(t)
	a := f.newAsset("public", nil)
	pst := f.newPost("public", nil, false)
	f.library(f.creator, func(b *openapi.FederationSharePolicyCreate) { b.AllowOriginal = ptr(true) })
	f.drain()
	s1, p1 := f.liveShare(asset, a, f.creator), f.liveShare(post, pst, f.creator)
	if s1 == nil || !s1.AllowOriginal || p1 == nil {
		t.Fatal("not granted")
	}
	f.exec(`UPDATE federation_peers SET capabilities = '["share-lifecycle-1","original-transfer-1","asset-metadata-1"]'::jsonb WHERE id = $1`, f.peer)
	f.drain()
	if s := f.liveShare(asset, a, f.creator); s == nil || s.ID != s1.ID {
		t.Fatal("an unrelated capability change re-issued the share")
	}
	f.exec(`UPDATE federation_peers SET capabilities = '["share-lifecycle-1"]'::jsonb WHERE id = $1`, f.peer)
	f.drain()
	s2 := f.liveShare(asset, a, f.creator)
	if s2 == nil || s2.ID == s1.ID || !s2.AllowOriginal || f.revokedReason(s1.ID) != "superseded" {
		t.Fatalf("losing original-transfer-1 did not re-issue the original-file share: %+v", s2)
	}
	if p := f.liveShare(post, pst, f.creator); p == nil || p.ID != p1.ID {
		t.Fatal("a share with no byte grant was re-issued")
	}
	f.exec(`UPDATE federation_peers SET capabilities = '["share-lifecycle-1","original-transfer-1"]'::jsonb WHERE id = $1`, f.peer)
	f.drain()
	if s3 := f.liveShare(asset, a, f.creator); s3 == nil || s3.ID == s2.ID || f.liveCount(asset, a) != 1 {
		t.Fatal("regaining original-transfer-1 did not re-issue the share once")
	}
}

// federation_policy_wire_bytes, which decides that re-issue in the
// database, names exactly the tokens the outbound projection reads:
// original-transfer-1 for aa:originalTransfer, and every
// federation.DerivedTransferProfiles token for aa:accessTransfer.
func TestPolicy_WireBytesMatchesTheProjection(t *testing.T) {
	f := newFixture(t)
	wire := func(caps []string) string {
		t.Helper()
		b, _ := json.Marshal(caps)
		var out string
		if err := f.pool.QueryRow(context.Background(), `SELECT federation_policy_wire_bytes($1::jsonb)`, string(b)).Scan(&out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	has := func(caps []string) func(string) bool {
		return func(tok string) bool { return slices.Contains(caps, tok) }
	}
	want := func(caps []string) string {
		out := ""
		if has(caps)(federation.ProfileOriginalTransfer1) {
			out += "o"
		}
		if federation.DerivedTransferInEffect(has(caps)) {
			out += "d"
		}
		return out
	}
	all := append([]string(nil), federation.DerivedTransferProfiles...)
	cases := [][]string{{}, all, {federation.ProfileOriginalTransfer1}, {federation.ProfileShareLifecycle1}}
	for i := range all {
		cases = append(cases, slices.Delete(slices.Clone(all), i, i+1))
	}
	for _, caps := range cases {
		if got, w := wire(caps), want(caps); got != w {
			t.Errorf("%v: database %q, projection %q", caps, got, w)
		}
	}
}
