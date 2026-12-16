// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// #1608: a user of B lists and withdraws their own Like of an asset A shared
// with B, after the share has ended, through B's own-list API, and A removes
// exactly that user's Like, on two production servers.
//
// As the asset Like gate: a real PNG is uploaded, sealed, granted to B,
// announced and verified on B, and two users of B like it, each applied on
// A. A then revokes the share. Each user still lists their own Like (GET
// /federation/received-asset-contributions/likes, only their own, only an id
// and a time; the id is the Like record's, not the received record's). One
// user withdraws hers by that id with three concurrent DELETE requests: B
// records exactly one v1 Undo naming her Like, and its outbox sends it to
// exactly where the Like went (A, to A's owner of the asset); A removes her
// Like while the other user's Like stays. A repeat, another user's request
// and anonymous record nothing.
//
// Test-only, labelled where installed: archival-1 and original-transfer-1
// advertised for the gate (archivalGate); the TEST-ONLY key bootstrap of the
// comment gate (a Like of a remote object has no local tier, so it is sent
// sealed to its recipient, and key exchange is not #1608).
package twostack_test

import (
	"context"
	"encoding/json"
	"net/http"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
)

func TestTwoStack_ReceivedAssetOwnLikeWithdrawal(t *testing.T) {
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
	share := g.grantWith(o, map[string]any{"allow_original": true})
	anns := g.announcementsOnA(o)
	if len(anns) != 1 {
		t.Fatalf("A recorded %d announcements, want 1", len(anns))
	}
	g.recordStateOnB(anns[0], "complete")
	id := g.receivedOnB(anns[0])
	assetURI := c.a.url + "/assets/" + o.asset.String()
	listPath := "/federation/received-asset-contributions/likes"

	likesOnA := func(actor string) int {
		return c.countRows(c.a, `SELECT count(*) FROM likes WHERE target_kind = 'asset' AND target_id = $1 AND peer_id = $2 AND actor_uri = $3`,
			o.asset, g.peerBonA, actor)
	}
	newest := func(t *testing.T, ref int64, typ string) string {
		t.Helper()
		var uri string
		if err := c.b.pool.QueryRow(ctx, `SELECT activity_uri FROM activities WHERE actor_user_ref = $1 AND activity_type = $2
			 ORDER BY created_at DESC, id DESC LIMIT 1`, ref, typ).Scan(&uri); err != nil {
			t.Fatal(err)
		}
		return uri
	}

	// Each user likes through the asset's page; A applies each.
	likes := map[string]string{}
	for _, u := range []struct {
		name, tok string
		ref       int64
	}{{"ann", annTok, annRef}, {"bea", beaTok, beaRef}} {
		if st, raw, _ := onBAs(t, c, u.tok, http.MethodPost, "/federation/received-assets/"+id+"/like", nil); st != http.StatusNoContent {
			t.Fatalf("%s's Like: %d %s", u.name, st, raw)
		}
		likes[u.name] = newest(t, u.ref, "Like")
		if got := settledOnA(t, c, likes[u.name]); got != "processed" {
			t.Fatalf("A: %s", got)
		}
	}
	if likesOnA(annURI) != 1 || likesOnA(beaURI) != 1 {
		t.Fatalf("A holds %d and %d Likes by ann and bea, want 1 each", likesOnA(annURI), likesOnA(beaURI))
	}
	likeID := func(uri string) string {
		var x uuid.UUID
		if err := c.b.pool.QueryRow(ctx, `SELECT id FROM federation_received_asset_likes WHERE like_activity_uri = $1`, uri).Scan(&x); err != nil {
			t.Fatal(err)
		}
		return x.String()
	}
	annID, beaID := likeID(likes["ann"]), likeID(likes["bea"])
	if annID == id || beaID == id {
		t.Fatal("a Like record id equals the received record id")
	}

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
			Items []map[string]any `json:"items"`
		}
		if st != http.StatusOK || cc != "no-store" || json.Unmarshal(raw, &page) != nil {
			t.Fatalf("%s's list: %d (Cache-Control %q) %s", who, st, cc, raw)
		}
		ids := []string{}
		for _, it := range page.Items {
			keys := make([]string, 0, len(it))
			for k := range it {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			if strings.Join(keys, ",") != "id,liked_at" {
				t.Fatalf("%s's list item carries %v, want only id and liked_at", who, keys)
			}
			ids = append(ids, it["id"].(string))
		}
		return ids
	}
	recordedOnB := func() (int, int) {
		return c.countRows(c.b, `SELECT count(*) FROM activities WHERE actor_user_ref IN ($1, $2)`, annRef, beaRef),
			c.countRows(c.b, `SELECT count(*) FROM federation_outbox o JOIN activities a ON a.id = o.activity_id WHERE a.actor_user_ref IN ($1, $2)`, annRef, beaRef)
	}

	t.Run("after the revoke the asset is gone from view and each user still lists only their own Like", func(t *testing.T) {
		if st, _, _ := onBAs(t, c, annTok, http.MethodGet, "/federation/received-assets/"+id, nil); st != http.StatusNotFound {
			t.Fatalf("the received asset after the revoke: %d, want 404", st)
		}
		if got := list(t, "ann", annTok); len(got) != 1 || got[0] != annID {
			t.Fatalf("ann's list %v, want [%s]", got, annID)
		}
		if got := list(t, "bea", beaTok); len(got) != 1 || got[0] != beaID {
			t.Fatalf("bea's list %v, want [%s]", got, beaID)
		}
	})

	t.Run("another user's request, the record id and anonymous record nothing", func(t *testing.T) {
		acts, rows := recordedOnB()
		for _, p := range []string{listPath + "/" + annID, listPath + "/" + id} {
			st, raw, cc := onBAs(t, c, beaTok, http.MethodDelete, p, nil)
			if st != http.StatusNoContent || cc != "no-store" || len(raw) != 0 {
				t.Fatalf("bea on %s: %d (Cache-Control %q) %s", p, st, cc, raw)
			}
		}
		if st, _, cc := onBAs(t, c, annTok, http.MethodDelete, listPath+"/"+id, nil); st != http.StatusNoContent || cc != "no-store" {
			t.Fatalf("ann naming the received record id: %d (Cache-Control %q)", st, cc)
		}
		if st, _, cc := onBAs(t, c, "", http.MethodDelete, listPath+"/"+annID, nil); st != http.StatusUnauthorized || cc != "no-store" {
			t.Fatalf("anonymous: %d (Cache-Control %q)", st, cc)
		}
		if a, r := recordedOnB(); a != acts || r != rows {
			t.Fatalf("the refusals recorded something on B: activities %d -> %d, outbox rows %d -> %d", acts, a, rows, r)
		}
	})

	t.Run("ann withdraws by her Like's id with three concurrent requests: one Undo to A's owner; A removes hers only", func(t *testing.T) {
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
				t.Fatalf("concurrent withdrawal %d: %d", i, st)
			}
		}
		var n int
		var undo, object, to string
		if err := c.b.pool.QueryRow(ctx, `SELECT count(*), max(activity_uri), max(object_uri), max(to_uris->>0)
			  FROM activities WHERE actor_user_ref = $1 AND activity_type = 'Undo'`, annRef).Scan(&n, &undo, &object, &to); err != nil {
			t.Fatal(err)
		}
		if n != 1 || object != likes["ann"] || to != ownerOnA {
			t.Fatalf("B recorded %d Undos (object %s, to %s), want one naming %s to %s", n, object, to, likes["ann"], ownerOnA)
		}
		var withdrawnBy string
		if err := c.b.pool.QueryRow(ctx, `SELECT undo_activity_uri FROM federation_received_asset_likes WHERE id = $1 AND withdrawn_at IS NOT NULL`,
			annID).Scan(&withdrawnBy); err != nil || withdrawnBy != undo {
			t.Fatalf("ann's Like is withdrawn by %q (%v), want %s", withdrawnBy, err, undo)
		}
		// Sent where the Like went: the same peer, recipient and recorded
		// tier (the row's sensitivity), sealed as the Like was.
		tier := func(activity string) (string, bool) {
			var s string
			var sealed bool
			if err := c.b.pool.QueryRow(ctx, `SELECT COALESCE(o.sensitivity, ''), o.was_encrypted FROM federation_outbox o
				 JOIN activities a ON a.id = o.activity_id WHERE a.activity_uri = $1`, activity).Scan(&s, &sealed); err != nil {
				t.Fatal(err)
			}
			return s, sealed
		}
		likeTier, likeSealed := tier(likes["ann"])
		eventually(t, "B sends ann's Undo to A", func() bool {
			return c.countRows(c.b, `SELECT count(*) FROM federation_outbox o JOIN activities a ON a.id = o.activity_id
				 WHERE a.activity_uri = $1 AND o.peer_id = $2 AND o.target_user_url = $3 AND o.status = 'sent'`, undo, g.peerAonB, ownerOnA) == 1
		})
		if undoTier, undoSealed := tier(undo); undoTier != likeTier || undoSealed != likeSealed {
			t.Fatalf("ann's Undo at tier %q sealed %v, her Like at %q sealed %v", undoTier, undoSealed, likeTier, likeSealed)
		}
		if n := c.countRows(c.b, `SELECT count(*) FROM federation_outbox o JOIN activities a ON a.id = o.activity_id WHERE a.activity_uri = $1`, undo); n != 1 {
			t.Fatalf("%d outbox rows for ann's Undo, want 1 (A, to the owner)", n)
		}
		if got := settledOnA(t, c, undo); got != "processed" {
			t.Fatalf("A: %s", got)
		}
		eventually(t, "A removes ann's Like", func() bool { return likesOnA(annURI) == 0 })
		if likesOnA(beaURI) != 1 {
			t.Fatal("bea's Like did not stay on A")
		}
		if n := c.countRows(c.a, `SELECT count(*) FROM likes WHERE target_kind = 'asset' AND target_id = $1`, o.asset); n != 1 {
			t.Fatalf("A holds %d Likes of its asset after ann's withdrawal, want bea's only", n)
		}
		if got := list(t, "ann", annTok); len(got) != 0 {
			t.Fatalf("ann's list after the withdrawal: %v", got)
		}
		if got := list(t, "bea", beaTok); len(got) != 1 || got[0] != beaID {
			t.Fatalf("bea's list after ann's withdrawal: %v", got)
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
