// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// The preview (#1792, ADR 0111 section 17): it covers what the processor
// grants, at the same snapshot, and writes nothing.

package policies_test

import (
	"context"
	"testing"

	"github.com/google/uuid"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/openapi"
)

func (f *fixture) preview(user int64, body openapi.FederationSharePolicyCreate, limit int) openapi.FederationSharePolicyPreview {
	f.t.Helper()
	if body.PeerId == uuid.Nil {
		body.PeerId = f.peer
	}
	resp, err := f.admin.PreviewFederationSharePolicy(f.as(user), openapi.PreviewFederationSharePolicyRequestObject{
		Params: openapi.PreviewFederationSharePolicyParams{Limit: &limit}, Body: &body})
	if err != nil {
		f.t.Fatal(err)
	}
	ok, isOK := resp.(openapi.PreviewFederationSharePolicy200JSONResponse)
	if !isOK {
		f.t.Fatalf("preview: %T %+v", resp, resp)
	}
	return openapi.FederationSharePolicyPreview(ok)
}

// grantedBy is the object ids of kind the policy's live shares hold, in id
// order (the processor's covered set), as the database orders uuids.
func (f *fixture) grantedBy(policy uuid.UUID, kind federation.ShareObjectKind) []uuid.UUID {
	f.t.Helper()
	rows, err := f.pool.Query(context.Background(), `SELECT s.object_id FROM federation_share_policy_links l
		JOIN federation_shares s ON s.id = l.share_id
		WHERE l.policy_id = $1 AND l.unlinked_at IS NULL AND s.revoked_at IS NULL AND s.object_kind = $2 ORDER BY s.object_id`,
		policy, string(kind))
	if err != nil {
		f.t.Fatal(err)
	}
	defer rows.Close()
	var out []uuid.UUID
	for rows.Next() {
		var id uuid.UUID
		if err := rows.Scan(&id); err != nil {
			f.t.Fatal(err)
		}
		out = append(out, id)
	}
	return out
}

// sameSet compares the preview of one kind with the processor's covered
// set: the count, and every item of the page in order.
func sameSet(t *testing.T, what string, got openapi.FederationSharePolicyPreviewKind, granted []uuid.UUID) {
	t.Helper()
	if got.Count != int64(len(granted)) {
		t.Fatalf("%s: the preview counts %d, the processor granted %d", what, got.Count, len(granted))
	}
	if len(got.Items) != min(len(granted), previewLimit) {
		t.Fatalf("%s: %d items in the page, want %d", what, len(got.Items), min(len(granted), previewLimit))
	}
	for i, it := range got.Items {
		if it.Id != granted[i] {
			t.Fatalf("%s: item %d is %s, the processor's is %s", what, i, it.Id, granted[i])
		}
	}
}

const previewLimit = 500

// The preview's covered set equals the processor's covered set at the same
// snapshot, for a library policy with an exclude criterion and for a rule
// policy with two includes; before the policy exists the draft's preview
// already says the same. The set holds assets of another type in an
// asset:1 state (ADR 0111, amendment of 2026-12-25 for #1813), so the two
// agree on them too.
func TestPreview_MatchesWhatTheProcessorGrants(t *testing.T) {
	f := newFixture(t)
	stage := f.newField("text", nil)
	var mine []uuid.UUID
	for i := 0; i < 6; i++ {
		a := f.newAsset("public", nil)
		mine = append(mine, a)
		if i%2 == 0 {
			f.setValue(a, stage, "value_text", "Final")
		}
		if i < 4 {
			f.setState(a, "published")
		}
		if i == 1 || i == 2 {
			f.setType(a, 5) // 3D Objects holding an asset:1 state
		}
	}
	f.newPost("public", nil, false)

	// A library policy excluding the draft state.
	lib := openapi.FederationSharePolicyCreate{Level: openapi.FederationSharePolicyCreateLevelLibrary, Excludes: crit(stateIn(f.draft))}
	draft := f.preview(f.creator, lib, previewLimit)
	if draft.State != openapi.FederationSharePolicyPreviewStateActive || draft.PeerHeld {
		t.Fatalf("draft preview state %+v", draft)
	}
	p := f.create(f.creator, lib)
	f.drain()
	if got := f.shared(asset, f.creator, mine[1], mine[2]); !got[mine[1]] || !got[mine[2]] {
		t.Fatalf("the library policy did not grant the type 5 published assets: %v", got)
	}
	after := f.preview(f.creator, lib, previewLimit)
	sameSet(t, "library assets", after.Assets, f.grantedBy(p, asset))
	sameSet(t, "library posts", after.Posts, f.grantedBy(p, post))
	sameSet(t, "library assets, previewed before", draft.Assets, f.grantedBy(p, asset))
	f.revokePolicy(f.creator, p)
	f.drain()

	// A rule with two includes.
	rule := openapi.FederationSharePolicyCreate{Level: openapi.FederationSharePolicyCreateLevelRule,
		Includes: crit(textIs(stage, "Final"), stateIn(f.state("published")))}
	draft = f.preview(f.creator, rule, previewLimit)
	r := f.create(f.creator, rule)
	f.drain()
	granted := f.grantedBy(r, asset)
	if len(granted) != 2 { // assets 0 and 2: Final and published; 2 is a type 5
		t.Fatalf("the rule granted %d, want 2", len(granted))
	}
	sameSet(t, "rule assets", f.preview(f.creator, rule, previewLimit).Assets, granted)
	sameSet(t, "rule assets, previewed before", draft.Assets, granted)
	if draft.Posts.Count != 0 {
		t.Fatalf("a rule previewed %d posts; a rule covers assets only", draft.Posts.Count)
	}
}

// A preview writes nothing: no ledger row, no audit row, no share, no
// policy; and its page and counts honour the limit and manual shares.
func TestPreview_WritesNothing(t *testing.T) {
	f := newFixture(t)
	stage := f.newField("text", nil)
	a, b := f.newAsset("public", nil), f.newAsset("public", nil)
	f.setValue(a, stage, "value_text", "Final")
	f.setValue(b, stage, "value_text", "Final")
	if _, ok := f.manualGrant(f.creator, asset, a, "system.admin").(openapi.GrantFederationShare201JSONResponse); !ok {
		t.Fatal("manual grant")
	}
	f.library(f.creator, nil) // a live policy, so producers are armed
	f.drain()
	snapshot := func() [4]int {
		return [4]int{
			f.count(`SELECT count(*) FROM federation_policy_work`),
			f.count(`SELECT count(*) FROM audit_events`),
			f.count(`SELECT count(*) FROM federation_shares`),
			f.count(`SELECT count(*) FROM federation_share_policies`),
		}
	}
	before := snapshot()
	got := f.preview(f.creator, openapi.FederationSharePolicyCreate{Level: openapi.FederationSharePolicyCreateLevelRule,
		Includes: crit(textIs(stage, "Final"))}, 1)
	if after := snapshot(); after != before {
		t.Fatalf("the preview wrote: work, audit, shares, policies %v -> %v", before, after)
	}
	if got.Assets.Count != 2 || got.Assets.ManualShareCount != 1 || len(got.Assets.Items) != 1 {
		t.Fatalf("preview %+v", got.Assets)
	}
	first := a
	if b.String() < a.String() {
		first = b
	}
	if got.Assets.Items[0].Id != first || got.Assets.Items[0].ManualShare != (first == a) || got.Assets.Items[0].Title != "Policy asset" {
		t.Fatalf("first item %+v", got.Assets.Items[0])
	}
}

// The preview reports the peer's state rather than refusing it: a peer
// that is not auto-sync makes the draft suspended, a disabled one held;
// the counts are still what the policy would cover.
func TestPreview_ReportsSuspendedAndHeld(t *testing.T) {
	f := newFixture(t)
	stage := f.newField("text", nil)
	a := f.newAsset("public", nil)
	f.setValue(a, stage, "value_text", "Final")
	body := openapi.FederationSharePolicyCreate{Level: openapi.FederationSharePolicyCreateLevelRule, Includes: crit(textIs(stage, "Final"))}
	f.exec(`UPDATE federation_peers SET trust_tier = 'connected' WHERE id = $1`, f.peer)
	got := f.preview(f.creator, body, 10)
	if got.State != openapi.FederationSharePolicyPreviewStateSuspended || got.SuspendedReason == nil ||
		*got.SuspendedReason != openapi.FederationSharePolicyPreviewSuspendedReasonPeerNotAutoSync || got.Assets.Count != 1 {
		t.Fatalf("not auto-sync: %+v", got)
	}
	f.exec(`UPDATE federation_peers SET trust_tier = 'auto-sync', enabled = FALSE WHERE id = $1`, f.peer)
	got = f.preview(f.creator, body, 10)
	if got.State != openapi.FederationSharePolicyPreviewStateActive || !got.PeerHeld || got.PeerHeldReason == nil ||
		*got.PeerHeldReason != openapi.FederationSharePolicyPreviewPeerHeldReasonPeerDisabled {
		t.Fatalf("disabled: %+v", got)
	}
	resp, err := f.admin.PreviewFederationSharePolicy(f.as(f.creator), openapi.PreviewFederationSharePolicyRequestObject{
		Body: &openapi.FederationSharePolicyCreate{PeerId: uuid.New(), Level: openapi.FederationSharePolicyCreateLevelLibrary}})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := resp.(openapi.PreviewFederationSharePolicy404JSONResponse); !ok {
		t.Fatalf("an unknown peer: %T", resp)
	}
	resp, err = f.admin.PreviewFederationSharePolicy(f.identity(f.creator, "federation.read"), openapi.PreviewFederationSharePolicyRequestObject{Body: &body})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := resp.(openapi.PreviewFederationSharePolicy403JSONResponse); !ok {
		t.Fatalf("a reader without federation.policies.admin: %T", resp)
	}
}
