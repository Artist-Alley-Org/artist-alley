// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// #1791 gate (ADR 0111): a whole-library sharing policy between two
// production instances.
//
// A's administrator sets B's peer row to the auto-sync tier and creates a
// library policy through A's real admin API. A's own policy processor
// makes ordinary per-object shares; A's own outbox sends their aa:Share
// and aa:Unshare; B's own inbox applies them to its inbound grant record,
// and B shows what it received through its normal flows: the received
// posts list (conversation-1), and the received asset records its
// archival importer makes from the original-file grants (archival-1).
// Nothing is written into B's tables by the test, and nothing tells B
// that a policy exists: on the wire the shares are ordinary.
//
// Then a scope edit re-issues every share: B ends each old grant as
// superseded by its successor in the transaction that applies the
// successor, so at every sample B holds a live grant. Revoking the policy
// ends B's grants and the received post leaves B's list.
//
// #1792: then a rule policy, made through the same admin API against the
// same pairing, includes the assets whose custom field (made through A's
// fields API) is Final. A's preview, through the real API, counts exactly
// the one matching asset; B receives a grant for it and none for the
// other; a value change through A's field value API takes the asset out of
// the rule, and B's grant ends.
//
// The two assets carry no workflow state, as every upload is born (POST
// /assets names none unless asked): a NULL state is eligible (ADR 0111,
// amendment of 2026-12-25), so the backfill reaches them as it reaches
// uploads.
//
// Test-only, labelled where installed: the local objects other gates left
// in A's reused database are excluded from the policy before A's workers
// start, so the backfill shares exactly this gate's objects.

package twostack_test

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestTwoStack_SharingPolicy(t *testing.T) {
	g := newCASGate(t)
	c := g.cluster
	ctx := context.Background()

	// The first opt-in: B's peer row on A is set to auto-sync by A's admin.
	if st := c.api(c.a, http.MethodPatch, "/admin/federation/peers/"+g.peerBonA.String(),
		map[string]any{"trust_tier": "auto-sync"}, nil); st != http.StatusOK {
		t.Fatalf("set auto-sync: %d", st)
	}
	o1, o2 := g.newOriginal("public"), g.newOriginal("team")
	var withState int
	if err := c.a.pool.QueryRow(ctx, `SELECT count(*) FROM assets WHERE id = ANY($1::uuid[]) AND state_id IS NOT NULL`,
		[]uuid.UUID{o1.asset, o2.asset}).Scan(&withState); err != nil || withState != 0 {
		t.Fatalf("%d of the gate's assets have a workflow state (%v), want none", withState, err)
	}
	post := publicPostOnA(t, c)

	// The second opt-in: the policy.
	var created struct {
		ID    uuid.UUID `json:"id"`
		State string    `json:"state"`
	}
	if st := c.api(c.a, http.MethodPost, "/admin/federation/policies", map[string]any{
		"peer_id": g.peerBonA, "level": "library", "scope": "view", "allow_original": true}, &created); st != http.StatusCreated || created.State != "active" {
		t.Fatalf("create policy: %d %+v", st, created)
	}
	// TEST-ONLY (file comment): exclude what other gates left on A.
	if _, err := c.a.pool.Exec(ctx, `INSERT INTO federation_share_policy_exclusions (policy_id, object_kind, object_id, created_by_user_ref)
		SELECT $1::uuid, 'asset', id, $4::bigint FROM assets WHERE origin_server_id IS NULL AND id <> ALL($2::uuid[])
		UNION ALL
		SELECT $1::uuid, 'post', id, $4::bigint FROM posts WHERE origin_server_id IS NULL AND id <> $3::uuid`,
		created.ID, []uuid.UUID{o1.asset, o2.asset}, post, c.a.admin); err != nil {
		t.Fatal(err)
	}
	// The exclusions' own work (each object, which nothing shares) is
	// dropped with them; the policy's backfill pass stays.
	if _, err := c.a.pool.Exec(ctx, `DELETE FROM federation_policy_work WHERE kind IN ('asset', 'post') AND peer_id = $1`, g.peerBonA); err != nil {
		t.Fatal(err)
	}
	g.runWorkers(g.a)
	g.runWorkers(g.b)

	assetURI := func(o original) string { return c.a.url + "/assets/" + o.asset.String() }
	postURI := c.a.url + "/posts/" + post.String()
	for _, uri := range []string{assetURI(o1), assetURI(o2), postURI} {
		g.waitOnB(uri, "live")
	}
	// Exactly this gate's three objects were shared, each once, by the
	// policy, from A's admin.
	var made int
	if err := c.a.pool.QueryRow(ctx, `SELECT count(*) FROM federation_shares
		WHERE peer_id = $1 AND policy_made AND revoked_at IS NULL AND grantor_user_ref = $2`, g.peerBonA, c.a.admin).Scan(&made); err != nil || made != 3 {
		t.Fatalf("%d live policy-made shares on A, want 3 (%v)", made, err)
	}

	// B shows them through its normal received flows.
	eventually(t, "B lists the received post", func() bool {
		for _, p := range listOnB(t, c) {
			if p.Title == "Harbour at dusk" {
				return true
			}
		}
		return false
	})
	for _, o := range []original{o1, o2} {
		g.sealedOnA(o)
		var ann []string
		eventually(t, "A announces the version under the policy-made share", func() bool {
			ann = g.announcementsOnA(o)
			return len(ann) > 0
		})
		g.recordStateOnB(ann[0], "complete")
	}

	// A scope edit re-issues every share with no gap on B.
	liveOnB := func(uri string) (live int, scope string) {
		t.Helper()
		_ = c.b.pool.QueryRow(ctx, `SELECT count(*), COALESCE(max(scope), '') FROM federation_inbound_grants
			WHERE peer_id = $1 AND object_uri = $2 AND state = 'live'`, g.peerAonB, uri).Scan(&live, &scope)
		return live, scope
	}
	if st := c.api(c.a, http.MethodPut, "/admin/federation/policies/"+created.ID.String(), map[string]any{
		"scope": "comment", "allow_original": true, "allow_access_copies": false}, nil); st != http.StatusOK {
		t.Fatalf("edit policy: %d", st)
	}
	deadline := time.Now().Add(90 * time.Second)
	for done := false; !done; {
		done = true
		for _, uri := range []string{assetURI(o1), assetURI(o2), postURI} {
			live, scope := liveOnB(uri)
			if live != 1 {
				t.Fatalf("B holds %d live grants for %s during the re-issue", live, uri)
			}
			if scope != "comment" {
				done = false
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("B never received the re-issued grants")
		}
		time.Sleep(20 * time.Millisecond)
	}
	for _, uri := range []string{assetURI(o1), assetURI(o2), postURI} {
		g.waitOnB(uri, "live", "ended/superseded")
	}

	// Revoking the policy ends B's access.
	if st := c.api(c.a, http.MethodDelete, "/admin/federation/policies/"+created.ID.String(), nil, nil); st != http.StatusNoContent {
		t.Fatalf("revoke policy: %d", st)
	}
	for _, uri := range []string{assetURI(o1), assetURI(o2), postURI} {
		g.waitOnB(uri, "ended/revoked", "ended/superseded")
	}
	eventually(t, "the received post leaves B's list", func() bool {
		for _, p := range listOnB(t, c) {
			if p.Title == "Harbour at dusk" {
				return false
			}
		}
		return true
	})
	var exclusions int
	if err := c.a.pool.QueryRow(ctx, `SELECT count(*) FROM federation_share_policy_exclusions
		WHERE policy_id = $1 AND object_id = ANY($2::uuid[])`, created.ID, []uuid.UUID{o1.asset, o2.asset, post}).Scan(&exclusions); err != nil || exclusions != 0 {
		t.Fatalf("revoking the policy made %d exclusions (%v)", exclusions, err)
	}

	// #1792: a rule policy shares only the matching asset.
	var field struct {
		ID uuid.UUID `json:"id"`
	}
	if st := c.api(c.a, http.MethodPost, "/fields", map[string]any{
		"code": "gate_stage_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:12], "label": "Gate stage", "type": "text"}, &field); st != http.StatusCreated {
		t.Fatalf("create the field: %d", st)
	}
	setStage := func(o original, v string) {
		t.Helper()
		if st := c.api(c.a, http.MethodPut, "/assets/"+o.asset.String()+"/fields/"+field.ID.String(),
			map[string]any{"value_text": v}, nil); st != http.StatusOK {
			t.Fatalf("set the stage of %s: %d", o.asset, st)
		}
	}
	setStage(o1, "Final")
	setStage(o2, "Draft")
	ruleBody := map[string]any{"peer_id": g.peerBonA, "level": "rule", "scope": "view",
		"includes": []map[string]any{{"kind": "field_value", "field_id": field.ID, "value_texts": []string{"Final"}}}}
	var preview struct {
		State  string `json:"state"`
		Assets struct {
			Count int `json:"count"`
			Items []struct {
				ID uuid.UUID `json:"id"`
			} `json:"items"`
		} `json:"assets"`
	}
	if st := c.api(c.a, http.MethodPost, "/admin/federation/policies/preview", ruleBody, &preview); st != http.StatusOK ||
		preview.State != "active" || preview.Assets.Count != 1 || len(preview.Assets.Items) != 1 || preview.Assets.Items[0].ID != o1.asset {
		t.Fatalf("preview the rule: %d %+v", st, preview)
	}
	var rule struct {
		ID    uuid.UUID `json:"id"`
		State string    `json:"state"`
	}
	if st := c.api(c.a, http.MethodPost, "/admin/federation/policies", ruleBody, &rule); st != http.StatusCreated || rule.State != "active" {
		t.Fatalf("create the rule: %d %+v", st, rule)
	}
	g.waitOnB(assetURI(o1), "live", "ended/revoked", "ended/superseded")
	g.waitOnB(assetURI(o2), "ended/revoked", "ended/superseded")
	var ruleShares int
	if err := c.a.pool.QueryRow(ctx, `SELECT count(*) FROM federation_share_policy_links l JOIN federation_shares s ON s.id = l.share_id
		WHERE l.policy_id = $1 AND s.revoked_at IS NULL`, rule.ID).Scan(&ruleShares); err != nil || ruleShares != 1 {
		t.Fatalf("the rule holds %d live shares on A, want 1 (%v)", ruleShares, err)
	}

	// A value change moves the asset out of the rule: B's grant ends.
	setStage(o1, "Draft")
	g.waitOnB(assetURI(o1), "ended/revoked", "ended/revoked", "ended/superseded")
	g.waitOnB(assetURI(o2), "ended/revoked", "ended/superseded")
	var reason string
	if err := c.a.pool.QueryRow(ctx, `SELECT e.metadata->>'reason' FROM federation_share_policy_links l
		JOIN federation_shares s ON s.id = l.share_id
		JOIN audit_events e ON e.event_type = 'federation.share.revoked' AND e.metadata->>'share_id' = s.id::text
		WHERE l.policy_id = $1`, rule.ID).Scan(&reason); err != nil || reason != "policy_withdrawn" {
		t.Fatalf("the rule's share ended with %q (%v), want policy_withdrawn", reason, err)
	}
	if st := c.api(c.a, http.MethodDelete, "/admin/federation/policies/"+rule.ID.String(), nil, nil); st != http.StatusNoContent {
		t.Fatalf("revoke the rule: %d", st)
	}
}
