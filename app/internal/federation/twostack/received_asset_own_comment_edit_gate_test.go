// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// #1608: a user of B reads and edits their own comment on an asset A shared
// with B at comment scope, through B's own API, and A applies the edit, on
// two production servers; once A ends the share the edit is refused while
// the list and the retraction still work.
//
// As the asset comment gate: a real PNG is uploaded, sealed, granted to B at
// comment scope, announced and verified on B, and two users of B comment on
// it, each applied on A. One user reads her comment's text and edits it
// (GET and PATCH /federation/received-asset-contributions/comments/{id}): B
// records exactly one v1 Update naming her Create, with its actor and
// comment identity, bound to the peer, asset and asset kind; B's outbox
// sends it to exactly where the Create went (A, to A's owner of the asset);
// A applies the new text to her comment only, while the other user's comment
// keeps its text. After A revokes the share, her read and edit are the
// uniform 404 recording nothing, and she can still list and retract the
// comment, which A soft-deletes.
//
// Test-only, labelled where installed: archival-1 and original-transfer-1
// advertised for the gate (archivalGate); the TEST-ONLY key bootstrap of the
// comment gate.
package twostack_test

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"
)

func TestTwoStack_ReceivedAssetOwnCommentEdit(t *testing.T) {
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
	base := "/federation/received-asset-contributions/comments"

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
	createID := func(uri string) string {
		var x uuid.UUID
		if err := c.b.pool.QueryRow(ctx, `SELECT id FROM activities WHERE activity_uri = $1`, uri).Scan(&x); err != nil {
			t.Fatal(err)
		}
		return x.String()
	}
	annID := createID(creates["ann"])
	bodyOnA := func(create string) (string, bool) {
		var body string
		var deleted bool
		if err := c.a.pool.QueryRow(ctx, `SELECT body, deleted_at IS NOT NULL FROM comments WHERE activity_uri = $1 AND target_kind = 'asset' AND target_id = $2`,
			create, o.asset).Scan(&body, &deleted); err != nil {
			t.Fatalf("A's comment row of %s: %v", create, err)
		}
		return body, deleted
	}
	recordedOnB := func() (int, int) {
		return c.countRows(c.b, `SELECT count(*) FROM activities WHERE actor_user_ref IN ($1, $2)`, annRef, beaRef),
			c.countRows(c.b, `SELECT count(*) FROM federation_outbox o JOIN activities a ON a.id = o.activity_id WHERE a.actor_user_ref IN ($1, $2)`, annRef, beaRef)
	}
	read := func(t *testing.T, tok string) (int, string, string) {
		t.Helper()
		st, raw, cc := onBAs(t, c, tok, http.MethodGet, base+"/"+annID, nil)
		var b struct {
			Body string `json:"body"`
		}
		_ = json.Unmarshal(raw, &b)
		return st, b.Body, cc
	}
	sentToOwnerOnly := func(t *testing.T, activity string) {
		t.Helper()
		eventually(t, "B sends "+activity+" to A", func() bool {
			return c.countRows(c.b, `SELECT count(*) FROM federation_outbox o JOIN activities a ON a.id = o.activity_id
				 WHERE a.activity_uri = $1 AND o.peer_id = $2 AND o.target_user_url = $3 AND o.status = 'sent'`, activity, g.peerAonB, ownerOnA) == 1
		})
		if n := c.countRows(c.b, `SELECT count(*) FROM federation_outbox o JOIN activities a ON a.id = o.activity_id WHERE a.activity_uri = $1`, activity); n != 1 {
			t.Fatalf("%d outbox rows for %s, want 1 (A, to the owner)", n, activity)
		}
	}

	t.Run("ann reads and edits through B's API; one Update to A's owner; A applies her text only", func(t *testing.T) {
		if st, body, cc := read(t, annTok); st != http.StatusOK || cc != "no-store" || body != "A note from ann." {
			t.Fatalf("ann's read: %d %q (Cache-Control %q)", st, body, cc)
		}
		if st, _, _ := onBAs(t, c, beaTok, http.MethodGet, base+"/"+annID, nil); st != http.StatusNotFound {
			t.Fatalf("bea reading ann's comment: %d", st)
		}
		st, raw, cc := onBAs(t, c, annTok, http.MethodPatch, base+"/"+annID, map[string]any{"body": "  Ann's edited note.  "})
		if st != http.StatusNoContent || cc != "no-store" || len(raw) != 0 {
			t.Fatalf("ann's edit: %d (Cache-Control %q) %s", st, cc, raw)
		}
		var n int
		var upd, actor, object, local, create, peer, target, kind, cActor, cObject, cLocal string
		if err := c.b.pool.QueryRow(ctx, `SELECT count(*), max(activity_uri), max(actor_uri), max(object_uri), max(object_local_id),
			       max(payload->>'create_activity_uri'), max(payload->>'target_peer_id'), max(payload->>'target_uri'), max(payload->>'target_object_kind')
			  FROM activities WHERE actor_user_ref = $1 AND activity_type = 'Update' AND object_kind = 'comment'`, annRef).
			Scan(&n, &upd, &actor, &object, &local, &create, &peer, &target, &kind); err != nil {
			t.Fatal(err)
		}
		if err := c.b.pool.QueryRow(ctx, `SELECT actor_uri, object_uri, object_local_id FROM activities WHERE activity_uri = $1`, creates["ann"]).
			Scan(&cActor, &cObject, &cLocal); err != nil {
			t.Fatal(err)
		}
		if n != 1 || actor != cActor || object != cObject || local != cLocal || create != creates["ann"] ||
			peer != g.peerAonB.String() || target != assetURI || kind != "asset" {
			t.Fatalf("B recorded %d Updates (actor %s object %s local %s create %s peer %s target %s kind %s)", n, actor, object, local, create, peer, target, kind)
		}
		sentToOwnerOnly(t, upd)
		if got := settledOnA(t, c, upd); got != "processed" {
			t.Fatalf("A: %s", got)
		}
		eventually(t, "A applies ann's edit", func() bool { b, _ := bodyOnA(creates["ann"]); return b == "Ann's edited note." })
		if b, deleted := bodyOnA(creates["bea"]); b != "A note from bea." || deleted {
			t.Fatalf("bea's comment on A: %q deleted=%v", b, deleted)
		}
		if st, body, _ := read(t, annTok); st != http.StatusOK || body != "Ann's edited note." {
			t.Fatalf("ann's read after the edit: %d %q", st, body)
		}
	})

	t.Run("after A revokes: read and edit are the 404 and record nothing; list and retraction still work", func(t *testing.T) {
		g.revoke(share)
		eventually(t, "B ends the grant", func() bool {
			return c.countRows(c.b, `SELECT count(*) FROM federation_inbound_grants WHERE peer_id = $1 AND object_uri = $2 AND state = 'live'`,
				g.peerAonB, assetURI) == 0
		})
		acts, rows := recordedOnB()
		if st, _, cc := read(t, annTok); st != http.StatusNotFound || cc != "no-store" {
			t.Fatalf("ann's read after the revoke: %d (Cache-Control %q)", st, cc)
		}
		st, raw, cc := onBAs(t, c, annTok, http.MethodPatch, base+"/"+annID, map[string]any{"body": "Too late."})
		if st != http.StatusNotFound || cc != "no-store" || strings.TrimSpace(string(raw)) != `{"error":"comment not found"}` {
			t.Fatalf("ann's edit after the revoke: %d (Cache-Control %q) %s", st, cc, raw)
		}
		if a, r := recordedOnB(); a != acts || r != rows {
			t.Fatalf("the refused read and edit recorded something on B: activities %d -> %d, outbox rows %d -> %d", acts, a, rows, r)
		}
		st, raw, _ = onBAs(t, c, annTok, http.MethodGet, base, nil)
		if st != http.StatusOK || !strings.Contains(string(raw), annID) {
			t.Fatalf("ann's list after the revoke: %d %s", st, raw)
		}
		if st, _, _ := onBAs(t, c, annTok, http.MethodDelete, base+"/"+annID, nil); st != http.StatusNoContent {
			t.Fatalf("ann's retraction after the revoke: %d", st)
		}
		var del string
		if err := c.b.pool.QueryRow(ctx, `SELECT activity_uri FROM activities WHERE actor_user_ref = $1 AND activity_type = 'Delete'`, annRef).Scan(&del); err != nil {
			t.Fatal(err)
		}
		sentToOwnerOnly(t, del)
		if got := settledOnA(t, c, del); got != "processed" {
			t.Fatalf("A: %s", got)
		}
		eventually(t, "A soft-deletes ann's comment", func() bool { _, deleted := bodyOnA(creates["ann"]); return deleted })
		if b, deleted := bodyOnA(creates["bea"]); b != "A note from bea." || deleted {
			t.Fatalf("bea's comment on A after ann's retraction: %q deleted=%v", b, deleted)
		}
	})
}
