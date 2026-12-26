// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// The work ledger (#1791, ADR 0111 section 14): no policy, no rows;
// paged and paced backfill; restart safety; the per-policy share history.

package policies_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/policies"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/openapi"
)

func (f *fixture) dbNow() time.Time {
	f.t.Helper()
	var now time.Time
	if err := f.pool.QueryRow(context.Background(), `SELECT now()`).Scan(&now); err != nil {
		f.t.Fatal(err)
	}
	return now
}

// With no live policy, an asset insert, a post insert, a team change and a
// peer change write zero ledger rows; the same writes with a live policy
// write rows, so the count is not vacuous.
func TestLedger_NoLivePolicyWritesNothing(t *testing.T) {
	f := newFixture(t)
	if n := f.count(`SELECT count(*) FROM federation_share_policies WHERE revoked_at IS NULL AND (expires_at IS NULL OR expires_at > now())`); n != 0 {
		t.Fatalf("precondition: %d live policies in the test database", n)
	}
	before := f.count(`SELECT count(*) FROM federation_policy_work`)
	writes := func() {
		team := f.newTeam()
		a := f.newAsset("public", &team)
		f.exec(`UPDATE assets SET sensitivity = 'team', team_id = NULL WHERE id = $1`, a)
		f.newPost("public", &team, false, a)
		f.exec(`UPDATE teams SET deleted_at = now() WHERE id = $1`, team)
		f.exec(`UPDATE federation_peers SET trust_tier = 'connected' WHERE id = $1`, f.peer)
		f.exec(`UPDATE federation_peers SET trust_tier = 'auto-sync', enabled = FALSE WHERE id = $1`, f.peer)
		f.exec(`UPDATE federation_peers SET enabled = TRUE WHERE id = $1`, f.peer)
	}
	writes()
	if after := f.count(`SELECT count(*) FROM federation_policy_work`); after != before {
		t.Fatalf("with no live policy the writes added %d ledger rows", after-before)
	}
	// A revoked policy is not live either.
	p := f.library(f.creator, nil)
	f.revokePolicy(f.creator, p)
	f.exec(`DELETE FROM federation_policy_work WHERE policy_id = $1`, p)
	before = f.count(`SELECT count(*) FROM federation_policy_work`)
	writes()
	if after := f.count(`SELECT count(*) FROM federation_policy_work`); after != before {
		t.Fatalf("with only a revoked policy the writes added %d ledger rows", after-before)
	}
	// With a live one the same writes queue work.
	f.library(f.creator, nil)
	before = f.count(`SELECT count(*) FROM federation_policy_work`)
	writes()
	if after := f.count(`SELECT count(*) FROM federation_policy_work`); after-before < 5 {
		t.Fatalf("with a live policy the writes added only %d rows", after-before)
	}
}

// A backfill across several pages completes, and a peer's next grant page
// starts only while its queued deliveries are below one page.
func TestLedger_BackfillIsPagedAndPaced(t *testing.T) {
	f := newFixture(t)
	// The page is 4; eleven assets and three posts are four grant pages.
	var assets []uuid.UUID
	for i := 0; i < 11; i++ {
		assets = append(assets, f.newAsset("public", nil))
	}
	for i := 0; i < 3; i++ {
		f.newPost("public", nil, false)
	}
	f.proc.PaceDelay = time.Hour
	p := f.library(f.creator, nil)
	run := func() {
		t.Helper()
		if _, err := f.proc.RunOnce(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	live := func() int {
		return f.count(`SELECT count(*) FROM federation_shares WHERE peer_id = $1 AND revoked_at IS NULL`, f.peer)
	}
	run() // linked stage: nothing linked yet; moves to the asset stage
	run() // the first asset page: 4 grants
	if n := live(); n != 4 {
		t.Fatalf("%d grants after the first page, want 4", n)
	}
	// Four grants are queued for delivery: the next page waits.
	run()
	if n := live(); n != 4 {
		t.Fatalf("a page started with a page of deliveries queued: %d grants", n)
	}
	if n := f.count(`SELECT count(*) FROM federation_policy_work WHERE policy_id = $1 AND not_before > now()`, p); n != 1 {
		t.Fatalf("the paced row is not waiting: %d", n)
	}
	// Three delivered: one still queued is below a page; the next starts.
	f.exec(`DELETE FROM federation_dispatch_work WHERE activity_id IN (
		SELECT granted_activity_id FROM federation_shares WHERE peer_id = $1 ORDER BY id LIMIT 3)`, f.peer)
	f.exec(`UPDATE federation_policy_work SET not_before = NULL WHERE policy_id = $1 AND not_before > now()`, p)
	run()
	if n := live(); n != 8 {
		t.Fatalf("%d grants after the second page, want 8", n)
	}
	f.proc.PaceDelay = time.Millisecond
	pages := f.drain()
	if n := live(); n != 14 {
		t.Fatalf("%d grants after the backfill, want 14", n)
	}
	if pages < 2 {
		t.Fatalf("the rest took %d pages", pages)
	}
	if n := f.count(`SELECT count(*) FROM federation_policy_work WHERE policy_id = $1 AND not_before IS NULL`, p); n != 0 {
		t.Fatal("the backfill row was not completed")
	}
}

// A pass interrupted after a page repeats at most that page, and the
// repeated page creates no duplicate share. Here the second page's
// transaction fails (its cause is unknown to the database) and rolls back
// everything it wrote, the cursor included; the next run repeats it.
func TestLedger_InterruptedPassRepeatsOnePageWithoutDuplicates(t *testing.T) {
	f := newFixture(t)
	for i := 0; i < 10; i++ {
		f.newAsset("public", nil)
	}
	p := f.library(f.creator, nil)
	run := func() error {
		f.clearDeliveries()
		_, err := f.proc.RunOnce(context.Background())
		return err
	}
	for i := 0; i < 2; i++ { // linked, then the first asset page
		if err := run(); err != nil {
			t.Fatal(err)
		}
	}
	var cursor uuid.UUID
	if err := f.pool.QueryRow(context.Background(), `SELECT cursor_id FROM federation_policy_work WHERE policy_id = $1 AND stage = 'asset'`, p).Scan(&cursor); err != nil {
		t.Fatal(err)
	}
	grants := f.count(`SELECT count(*) FROM federation_shares WHERE peer_id = $1`, f.peer)
	// Interrupt the next page: a trigger that fails the page's last share
	// insert after its first grants were written.
	fn := "policy_test_interrupt_" + randHex(t, 4)
	f.exec(fmt.Sprintf(`CREATE FUNCTION %s() RETURNS trigger LANGUAGE plpgsql AS $fn$
		BEGIN
			IF (SELECT count(*) FROM federation_shares WHERE peer_id = NEW.peer_id) >= %d THEN
				RAISE EXCEPTION 'interrupted';
			END IF;
			RETURN NEW;
		END $fn$`, fn, grants+3))
	f.exec(fmt.Sprintf(`CREATE TRIGGER %s BEFORE INSERT ON federation_shares FOR EACH ROW
		WHEN (NEW.peer_id = '%s') EXECUTE FUNCTION %s()`, fn, f.peer, fn))
	t.Cleanup(func() {
		_, _ = f.pool.Exec(context.Background(), `DROP TRIGGER IF EXISTS `+fn+` ON federation_shares`)
		_, _ = f.pool.Exec(context.Background(), `DROP FUNCTION IF EXISTS `+fn+`()`)
	})
	if err := run(); err == nil {
		t.Fatal("the interrupted page did not fail")
	}
	if n := f.count(`SELECT count(*) FROM federation_shares WHERE peer_id = $1`, f.peer); n != grants {
		t.Fatalf("the interrupted page kept %d shares", n-grants)
	}
	var after uuid.UUID
	if err := f.pool.QueryRow(context.Background(), `SELECT cursor_id FROM federation_policy_work WHERE policy_id = $1 AND stage = 'asset'`, p).Scan(&after); err != nil {
		t.Fatal(err)
	}
	if after != cursor {
		t.Fatal("the interrupted page moved the cursor")
	}
	f.exec(`DROP TRIGGER ` + fn + ` ON federation_shares`)
	// Also repeat the page that did commit, as a crash before its cursor
	// would: it finds its shares and makes nothing new.
	f.exec(`UPDATE federation_policy_work SET cursor_id = NULL WHERE policy_id = $1 AND stage = 'asset'`, p)
	f.drain()
	if n := f.count(`SELECT count(*) FROM federation_shares WHERE peer_id = $1`, f.peer); n != 10 {
		t.Fatalf("%d share rows for 10 assets", n)
	}
	if n := f.count(`SELECT count(*) FROM (SELECT object_id FROM federation_shares WHERE peer_id = $1 AND revoked_at IS NULL
		GROUP BY object_id HAVING count(*) > 1) d`, f.peer); n != 0 {
		t.Fatalf("%d objects with duplicate shares", n)
	}
}

// The per-policy share history lists live and ended shares with their
// end reason, a superseded one's successor, and, for a
// federation.policies.admin caller, the delivery of the aa:Share and of
// the aa:Unshare that ended a row; the share list marks policy-made rows
// with their link set.
func TestPolicy_ShareHistory(t *testing.T) {
	f := newFixture(t)
	a := f.newAsset("public", nil)
	b := f.newAsset("public", nil)
	p := f.library(f.creator, nil)
	f.drain()
	first := f.liveShare(asset, a, f.creator)
	resp, err := f.admin.UpdateFederationSharePolicy(f.as(f.creator), openapi.UpdateFederationSharePolicyRequestObject{Id: p,
		Body: &openapi.FederationSharePolicyUpdate{Scope: "comment"}})
	if err != nil || !is[openapi.UpdateFederationSharePolicy200JSONResponse](resp) {
		t.Fatalf("edit: %T %v", resp, err)
	}
	f.drain()
	second := f.liveShare(asset, a, f.creator)
	f.exec(`UPDATE assets SET deleted_at = now() WHERE id = $1`, b)
	f.drain()

	list, err := f.admin.ListFederationSharePolicyShares(f.as(f.creator), openapi.ListFederationSharePolicySharesRequestObject{Id: p})
	if err != nil {
		t.Fatal(err)
	}
	items := list.(openapi.ListFederationSharePolicyShares200JSONResponse).Items
	byID := map[uuid.UUID]openapi.FederationSharePolicyShare{}
	for _, it := range items {
		byID[uuid.UUID(it.Share.Id)] = it
	}
	if len(items) != 4 {
		t.Fatalf("%d history rows, want 4 (two of a, two of b)", len(items))
	}
	old := byID[first.ID]
	if old.EndReason == nil || *old.EndReason != openapi.FederationSharePolicyShareEndReasonSuperseded ||
		old.SuccessorShareId == nil || uuid.UUID(*old.SuccessorShareId) != second.ID || old.UnshareDelivery != nil {
		t.Fatalf("the superseded row: %+v", old)
	}
	cur := byID[second.ID]
	if cur.EndReason != nil || !cur.Linked || cur.Share.Delivery == nil || !cur.Share.PolicyMade {
		t.Fatalf("the live row: %+v", cur)
	}
	var withdrawn *openapi.FederationSharePolicyShare
	for _, it := range items {
		if uuid.UUID(it.Share.ObjectId) == b && it.Share.RevokedAt != nil && it.EndReason != nil &&
			*it.EndReason == openapi.FederationSharePolicyShareEndReasonPolicyWithdrawn {
			v := it
			withdrawn = &v
		}
	}
	if withdrawn == nil || withdrawn.UnshareDelivery == nil || withdrawn.UnshareDelivery.State != openapi.FederationShareDeliveryStatePending {
		t.Fatalf("the withdrawn row: %+v", withdrawn)
	}
	// A federation.read caller gets the history without delivery records.
	list, err = f.admin.ListFederationSharePolicyShares(f.identity(f.owner, "federation.read"), openapi.ListFederationSharePolicySharesRequestObject{Id: p})
	if err != nil {
		t.Fatal(err)
	}
	for _, it := range list.(openapi.ListFederationSharePolicyShares200JSONResponse).Items {
		if it.Share.Delivery != nil || it.UnshareDelivery != nil {
			t.Fatal("a federation.read caller got delivery records")
		}
	}
	// The ordinary share list marks the policy-made share and its policy.
	sl, err := f.shareAPI.ListFederationShares(f.identity(f.owner, "federation.read"), openapi.ListFederationSharesRequestObject{
		Params: openapi.ListFederationSharesParams{ObjectKind: ptr(openapi.ListFederationSharesParamsObjectKind(federation.ShareObjectKindAsset)), ObjectId: &a}})
	if err != nil {
		t.Fatal(err)
	}
	got := sl.(openapi.ListFederationShares200JSONResponse).Items
	if len(got) != 1 || !got[0].PolicyMade || got[0].PolicyIds == nil || len(*got[0].PolicyIds) != 1 || uuid.UUID((*got[0].PolicyIds)[0]) != p {
		t.Fatalf("share list: %+v", got)
	}
}

// The runner pages the ledger under its context: a policy write wakes it
// at once, without waiting for the idle poll, and a paced page resumes at
// its due time.
func TestRunner_WakesOnAPolicyWrite(t *testing.T) {
	f := newFixture(t)
	a := f.newAsset("public", nil)
	r := policies.NewRunner(f.proc, func(context.Context) string { return baseURL }, nil)
	r.Idle = time.Hour
	f.admin.Wake = r.Wake
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { r.Run(ctx); close(done) }()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(30 * time.Second):
			t.Error("the runner did not stop")
		}
	})
	time.Sleep(200 * time.Millisecond) // the runner's first look finds nothing and idles
	f.library(f.creator, nil)
	deadline := time.Now().Add(20 * time.Second)
	for f.liveShare(asset, a, f.creator) == nil {
		if time.Now().After(deadline) {
			t.Fatal("the runner was not woken by the policy write")
		}
		time.Sleep(20 * time.Millisecond)
	}
}
