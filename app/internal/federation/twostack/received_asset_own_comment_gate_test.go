// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// #1608: a user of B lists and retracts their own comment on an asset A
// shared with B, after the share has ended, through B's own API, and A
// soft-deletes exactly that comment, on two production servers.
//
// As the asset comment gate: a real PNG is uploaded, sealed, granted to B at
// comment scope, announced and verified on B, and two users of B comment on
// it, each applied on A. A then revokes the share. Each user still lists
// their own comment (GET /federation/received-asset-contributions/comments,
// only their own, only an id and a time). One user retracts hers with three
// concurrent DELETE requests: B records exactly one v1 Delete naming her
// Create, with its actor and comment identity, and its outbox sends it to
// exactly where the Create went (A, to A's owner of the asset); A
// soft-deletes her comment while the other user's comment stays. A repeat,
// another user's request and anonymous record nothing.
//
// Test-only, labelled where installed: archival-1 and original-transfer-1
// advertised for the gate (archivalGate); the TEST-ONLY key bootstrap of the
// comment gate.
package twostack_test

import (
	"context"
	"encoding/json"
	"net/http"
	"sync"
	"testing"

	"github.com/google/uuid"
)

func TestTwoStack_ReceivedAssetOwnCommentRetraction(t *testing.T) {
	g := archivalGate(t)
	c := g.cluster
	ctx := context.Background()
	var ownerName string
	if err := c.a.pool.QueryRow(ctx, `SELECT username FROM "user" WHERE ref = $1`, c.a.admin).Scan(&ownerName); err != nil {
		t.Fatal(err)
	}
	ownerOnA := c.a.url + "/users/" + ownerName
	annRef, annURI, annTok := userOnB(t, c, "ann", true)
	beaRef, beaURI, beaTok := userOnB(t, c, "bea", true)
	cacheRemoteKey(t, c.b, g.peerAonB, ownerOnA, encKey(t, c.a, c.a.admin))
	cacheRemoteKey(t, c.a, g.peerBonA, annURI, encKey(t, c.b, annRef))
	cacheRemoteKey(t, c.a, g.peerBonA, beaURI, encKey(t, c.b, beaRef))
	g.runWorkers(g.a)
	g.runWorkers(g.b)

	o := g.uploadAsset(pngBytes(t))
	g.sealedOnA(o)
	share := g.grantWith(o, map[string]any{"allow_original": true, "scope": "comment"})
	anns := g.announcementsOnA(o)
	if len(anns) != 1 {
		t.Fatalf("A recorded %d announcements, want 1", len(anns))
	}
	g.recordStateOnB(anns[0], "complete")
	id := g.receivedOnB(anns[0])
	assetURI := c.a.url + "/assets/" + o.asset.String()
	listPath := "/federation/received-asset-contributions/comments"

	// Each user comments; A applies each.
	creates := map[string]string{}
	for _, u := range []struct{ name, tok string }{{"ann", annTok}, {"bea", beaTok}} {
		st, raw, _ := onBAs(t, c, u.tok, http.MethodPost, "/federation/received-assets/"+id+"/comments", map[string]any{"body": "A note from " + u.name + "."})
		var created struct {
			ActivityURI string `json:"activity_uri"`
		}
		if st != http.StatusCreated || json.Unmarshal(raw, &created) != nil {
			t.Fatalf("%s's comment: %d %s", u.name, st, raw)
		}
		creates[u.name] = created.ActivityURI
		if got := settledOnA(t, c, created.ActivityURI); got != "processed" {
			t.Fatalf("A: %s", got)
		}
	}
	liveOnA := func(actor string) int {
		return c.countRows(c.a, `SELECT count(*) FROM comments WHERE target_kind = 'asset' AND target_id = $1 AND peer_id = $2 AND actor_uri = $3 AND deleted_at IS NULL`,
			o.asset, g.peerBonA, actor)
	}
	if liveOnA(annURI) != 1 || liveOnA(beaURI) != 1 {
		t.Fatalf("A holds %d and %d live comments by ann and bea, want 1 each", liveOnA(annURI), liveOnA(beaURI))
	}
	createID := func(uri string) string {
		var x uuid.UUID
		if err := c.b.pool.QueryRow(ctx, `SELECT id FROM activities WHERE activity_uri = $1`, uri).Scan(&x); err != nil {
			t.Fatal(err)
		}
		return x.String()
	}
	annID, beaID := createID(creates["ann"]), createID(creates["bea"])

	// A revokes the share; B ends the grant.
	g.revoke(share)
	eventually(t, "B ends the grant", func() bool {
		return c.countRows(c.b, `SELECT count(*) FROM federation_inbound_grants WHERE peer_id = $1 AND object_uri = $2 AND state = 'live'`,
			g.peerAonB, assetURI) == 0
	})

	list := func(t *testing.T, who, tok string) []string {
		t.Helper()
		st, raw, cc := onBAs(t, c, tok, http.MethodGet, listPath, nil)
		var page struct {
			Items []struct {
				ID string `json:"id"`
			} `json:"items"`
		}
		if st != http.StatusOK || cc != "no-store" || json.Unmarshal(raw, &page) != nil {
			t.Fatalf("%s's list: %d (Cache-Control %q) %s", who, st, cc, raw)
		}
		var ids []string
		for _, it := range page.Items {
			ids = append(ids, it.ID)
		}
		return ids
	}
	recordedOnB := func() (int, int) {
		return c.countRows(c.b, `SELECT count(*) FROM activities WHERE actor_user_ref IN ($1, $2)`, annRef, beaRef),
			c.countRows(c.b, `SELECT count(*) FROM federation_outbox o JOIN activities a ON a.id = o.activity_id WHERE a.actor_user_ref IN ($1, $2)`, annRef, beaRef)
	}

	t.Run("after the revoke each user still lists only their own comment", func(t *testing.T) {
		if got := list(t, "ann", annTok); len(got) != 1 || got[0] != annID {
			t.Fatalf("ann's list %v, want [%s]", got, annID)
		}
		if got := list(t, "bea", beaTok); len(got) != 1 || got[0] != beaID {
			t.Fatalf("bea's list %v, want [%s]", got, beaID)
		}
	})

	t.Run("another user's request and anonymous record nothing", func(t *testing.T) {
		acts, rows := recordedOnB()
		st, raw, cc := onBAs(t, c, beaTok, http.MethodDelete, listPath+"/"+annID, nil)
		if st != http.StatusNoContent || cc != "no-store" || len(raw) != 0 {
			t.Fatalf("bea on ann's record: %d (Cache-Control %q) %s", st, cc, raw)
		}
		if st, _, cc := onBAs(t, c, "", http.MethodDelete, listPath+"/"+annID, nil); st != http.StatusUnauthorized || cc != "no-store" {
			t.Fatalf("anonymous: %d (Cache-Control %q)", st, cc)
		}
		if a, r := recordedOnB(); a != acts || r != rows {
			t.Fatalf("the refusals recorded something on B: activities %d -> %d, outbox rows %d -> %d", acts, a, rows, r)
		}
	})

	t.Run("ann retracts with three concurrent requests: one Delete to A's owner; A soft-deletes hers only", func(t *testing.T) {
		var wg sync.WaitGroup
		statuses := make([]int, 3)
		for i := range statuses {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				statuses[i], _, _ = onBAs(t, c, annTok, http.MethodDelete, listPath+"/"+annID, nil)
			}(i)
		}
		wg.Wait()
		for i, st := range statuses {
			if st != http.StatusNoContent {
				t.Fatalf("concurrent retraction %d: %d", i, st)
			}
		}
		var n int
		var del, actor, object, create, local, cActor, cObject, cLocal string
		if err := c.b.pool.QueryRow(ctx, `SELECT count(*), max(activity_uri), max(actor_uri), max(object_uri), max(payload->>'create_activity_uri'), max(object_local_id)
			  FROM activities WHERE actor_user_ref = $1 AND activity_type = 'Delete' AND object_kind = 'comment'`, annRef).
			Scan(&n, &del, &actor, &object, &create, &local); err != nil {
			t.Fatal(err)
		}
		if err := c.b.pool.QueryRow(ctx, `SELECT actor_uri, object_uri, object_local_id FROM activities WHERE activity_uri = $1`, creates["ann"]).
			Scan(&cActor, &cObject, &cLocal); err != nil {
			t.Fatal(err)
		}
		if n != 1 || actor != cActor || object != cObject || local != cLocal || create != creates["ann"] {
			t.Fatalf("B recorded %d Deletes (actor %s object %s local %s create %s), want one naming %s", n, actor, object, local, create, creates["ann"])
		}
		eventually(t, "B sends ann's Delete to A", func() bool {
			return c.countRows(c.b, `SELECT count(*) FROM federation_outbox o JOIN activities a ON a.id = o.activity_id
				 WHERE a.activity_uri = $1 AND o.peer_id = $2 AND o.target_user_url = $3 AND o.status = 'sent'`, del, g.peerAonB, ownerOnA) == 1
		})
		if n := c.countRows(c.b, `SELECT count(*) FROM federation_outbox o JOIN activities a ON a.id = o.activity_id WHERE a.activity_uri = $1`, del); n != 1 {
			t.Fatalf("%d outbox rows for ann's Delete, want 1 (A, to the owner)", n)
		}
		if got := settledOnA(t, c, del); got != "processed" {
			t.Fatalf("A: %s", got)
		}
		eventually(t, "A soft-deletes ann's comment", func() bool { return liveOnA(annURI) == 0 })
		if n := c.countRows(c.a, `SELECT count(*) FROM comments WHERE activity_uri = $1 AND deleted_at IS NOT NULL`, creates["ann"]); n != 1 {
			t.Fatalf("A soft-deleted %d rows of ann's comment, want exactly 1", n)
		}
		if liveOnA(beaURI) != 1 {
			t.Fatal("bea's comment did not stay on A")
		}
		if got := list(t, "ann", annTok); len(got) != 0 {
			t.Fatalf("ann's list after the retraction: %v", got)
		}
		if got := list(t, "bea", beaTok); len(got) != 1 || got[0] != beaID {
			t.Fatalf("bea's list after ann's retraction: %v", got)
		}
		acts, rows := recordedOnB()
		if st, _, _ := onBAs(t, c, annTok, http.MethodDelete, listPath+"/"+annID, nil); st != http.StatusNoContent {
			t.Fatalf("the repeat: %d", st)
		}
		if a, r := recordedOnB(); a != acts || r != rows {
			t.Fatalf("the repeat recorded something on B")
		}
	})
}
