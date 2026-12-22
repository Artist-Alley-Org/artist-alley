// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// #1608: two users of B like an asset A shared with B, through B's own
// API, and A applies each Like and an Undo, on two production servers.
//
// A real PNG is uploaded through A's upload API and created as an asset;
// A's processing seals its version, A's admin grants the original to B
// peer-wide, A announces it, and B's production inbox and worker import and
// verify it (the archive gate, TestTwoStack_UploadToView). Two signed-in
// users of B then POST /federation/received-assets/{id}/like. B records
// each as that user's federation v1 Like of the asset's URI on A, with the
// asset kind, addressed to the record's verified announcing actor (A's
// owner of the asset) and bound to A; B's outbox sends it to A alone, to
// that actor; A's inbox authorises it against A's own share and records it
// as that user's Like of its asset. A repeat records nothing; an account
// without posts.like and an anonymous caller are refused. One user
// withdraws (DELETE): B records one v1 Undo naming the Like, sent to
// exactly where the Like went, and A withdraws that Like only. After A
// revokes the share, a Like is the opaque 404 and records nothing, while
// the other user's withdrawal still reaches A.
//
// Test-only, labelled where installed: archival-1 and original-transfer-1
// advertised for the gate (archivalGate); the TEST-ONLY key bootstrap of
// the comment gate (a Like of a remote object has no local tier, so it is
// sent sealed to its recipient, and key exchange is not #1608).
package twostack_test

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/receivedassets"
)

func TestTwoStack_ReceivedAssetLike(t *testing.T) {
	g := archivalGate(t)
	c := g.cluster
	ctx := context.Background()
	var ownerName string
	if err := c.a.pool.QueryRow(ctx, `SELECT username FROM "user" WHERE ref = $1`, c.a.admin).Scan(&ownerName); err != nil {
		t.Fatal(err)
	}
	ownerOnA := c.a.url + "/users/" + ownerName
	ann, bnn := "ann", "bea"
	annRef, annURI, annTok := userOnB(t, c, ann, true)
	beaRef, beaURI, beaTok := userOnB(t, c, bnn, true)
	_, _, plainTok := userOnB(t, c, "plain", false)
	// TEST-ONLY key bootstrap, as the comment gate's: the owner's key on B
	// and each liker's key on A.
	cacheRemoteKey(t, c.b, g.peerAonB, ownerOnA, encKey(t, c.a, c.a.admin))
	cacheRemoteKey(t, c.a, g.peerBonA, annURI, encKey(t, c.b, annRef))
	cacheRemoteKey(t, c.a, g.peerBonA, beaURI, encKey(t, c.b, beaRef))
	g.runWorkers(g.a)
	g.runWorkers(g.b)

	// The asset: uploaded, sealed, granted, announced and verified on B.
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
	var recordActor string
	if err := c.b.pool.QueryRow(ctx, `SELECT actor_uri FROM federation_received_assets WHERE id = $1`, id).Scan(&recordActor); err != nil {
		t.Fatal(err)
	}
	if recordActor != ownerOnA {
		t.Fatalf("B's record names announcing actor %s, want A's owner %s", recordActor, ownerOnA)
	}
	// The reference announcement's actor is a recipient both the recording
	// and the asset queue accept (one rule, receivedassets.RecipientOK).
	if !receivedassets.RecipientOK(recordActor, c.a.url) {
		t.Fatalf("the reference announcing actor %s is not an addressable recipient", recordActor)
	}
	likePath := "/federation/received-assets/" + id + "/like"

	// recordedOnB counts B's activities of the two likers and their outbox rows.
	recordedOnB := func() (int, int) {
		return c.countRows(c.b, `SELECT count(*) FROM activities WHERE actor_user_ref IN ($1, $2)`, annRef, beaRef),
			c.countRows(c.b, `SELECT count(*) FROM federation_outbox o JOIN activities a ON a.id = o.activity_id WHERE a.actor_user_ref IN ($1, $2)`, annRef, beaRef)
	}
	call := func(t *testing.T, what, tok, method string, want int) {
		t.Helper()
		st, raw, cc := onBAs(t, c, tok, method, likePath, nil)
		if st != want || cc != "no-store" {
			t.Fatalf("%s: %d (Cache-Control %q) %s, want %d no-store", what, st, cc, raw, want)
		}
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
	// sentToOwnerOnly waits for activity's one outbox row on B: to A, to
	// A's owner of the asset, sent.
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
	likesOnA := func(actor string) int {
		return c.countRows(c.a, `SELECT count(*) FROM likes WHERE target_kind = 'asset' AND target_id = $1 AND peer_id = $2 AND actor_uri = $3`,
			o.asset, g.peerBonA, actor)
	}

	t.Run("each of two users likes once through B's API; A records each as that user's Like of its asset", func(t *testing.T) {
		for _, u := range []struct {
			name, tok, uri string
			ref            int64
		}{{ann, annTok, annURI, annRef}, {bnn, beaTok, beaURI, beaRef}} {
			call(t, u.name+"'s Like", u.tok, http.MethodPost, http.StatusNoContent)
			like := newest(t, u.ref, "Like")
			var kind, object, to, target, boundPeer string
			if err := c.b.pool.QueryRow(ctx, `SELECT object_kind, object_uri, to_uris->>0, payload->>'target_uri', payload->>'target_peer_id'
				 FROM activities WHERE activity_uri = $1`, like).Scan(&kind, &object, &to, &target, &boundPeer); err != nil {
				t.Fatal(err)
			}
			if kind != "asset" || object != assetURI || to != ownerOnA || target != assetURI || boundPeer != g.peerAonB.String() {
				t.Fatalf("B recorded %s's Like as %s %s to %s (target %s, peer %s)", u.name, kind, object, to, target, boundPeer)
			}
			sentToOwnerOnly(t, like)
			if got := settledOnA(t, c, like); got != "processed" {
				t.Fatalf("A: %s", got)
			}
			if n := likesOnA(u.uri); n != 1 {
				t.Fatalf("A holds %d Likes of its asset by %s, want 1", n, u.name)
			}
			if n := c.countRows(c.a, `SELECT count(*) FROM federation_remote_likes WHERE peer_id = $1 AND actor_uri = $2 AND activity_uri = $3
				 AND target_kind = 'asset' AND target_id = $4 AND binding = 'received'`, g.peerBonA, u.uri, like, o.asset); n != 1 {
				t.Fatalf("A's ledger holds %d records of %s's Like, want 1", n, u.name)
			}
			// A repeat records nothing on B.
			acts, rows := recordedOnB()
			call(t, u.name+"'s repeat", u.tok, http.MethodPost, http.StatusNoContent)
			if a, r := recordedOnB(); a != acts || r != rows {
				t.Fatalf("%s's repeat recorded something on B: activities %d -> %d, outbox rows %d -> %d", u.name, acts, a, rows, r)
			}
			st, raw, _ := onBAs(t, c, u.tok, http.MethodGet, likePath, nil)
			if st != http.StatusOK || strings.TrimSpace(string(raw)) != `{"liked":true}` {
				t.Fatalf("%s's state: %d %s", u.name, st, raw)
			}
		}
		if n := c.countRows(c.a, `SELECT count(*) FROM likes WHERE target_kind = 'asset' AND target_id = $1`, o.asset); n != 2 {
			t.Fatalf("A holds %d Likes of its asset, want the two users'", n)
		}
	})

	t.Run("no capability and anonymous are refused and record nothing", func(t *testing.T) {
		acts, rows := recordedOnB()
		call(t, "no posts.like", plainTok, http.MethodPost, http.StatusForbidden)
		call(t, "anonymous", "", http.MethodPost, http.StatusUnauthorized)
		call(t, "anonymous withdrawal", "", http.MethodDelete, http.StatusUnauthorized)
		if a, r := recordedOnB(); a != acts || r != rows {
			t.Fatalf("refusals recorded something on B: activities %d -> %d, outbox rows %d -> %d", acts, a, rows, r)
		}
		st, raw, _ := onBAs(t, c, plainTok, http.MethodGet, likePath, nil)
		if st != http.StatusOK || strings.TrimSpace(string(raw)) != `{"liked":false}` {
			t.Fatalf("plain's own state: %d %s", st, raw)
		}
	})

	t.Run("ann withdraws: one Undo, sent where her Like went; A withdraws hers only", func(t *testing.T) {
		like := newest(t, annRef, "Like")
		call(t, "ann's withdrawal", annTok, http.MethodDelete, http.StatusNoContent)
		undo := newest(t, annRef, "Undo")
		var object string
		if err := c.b.pool.QueryRow(ctx, `SELECT object_uri FROM activities WHERE activity_uri = $1`, undo).Scan(&object); err != nil || object != like {
			t.Fatalf("ann's Undo names %s (%v), want her Like %s", object, err, like)
		}
		sentToOwnerOnly(t, undo)
		if got := settledOnA(t, c, undo); got != "processed" {
			t.Fatalf("A: %s", got)
		}
		eventually(t, "A withdraws ann's Like", func() bool { return likesOnA(annURI) == 0 })
		if n := likesOnA(beaURI); n != 1 {
			t.Fatalf("A holds %d Likes by bea after ann's withdrawal, want 1", n)
		}
		acts, rows := recordedOnB()
		call(t, "ann's repeat withdrawal", annTok, http.MethodDelete, http.StatusNoContent)
		if a, r := recordedOnB(); a != acts || r != rows {
			t.Fatalf("a repeat withdrawal recorded something on B")
		}
	})

	t.Run("after A revokes: a Like is the opaque 404 and records nothing; bea's withdrawal still reaches A", func(t *testing.T) {
		g.revoke(share)
		eventually(t, "B ends the grant", func() bool {
			return c.countRows(c.b, `SELECT count(*) FROM federation_inbound_grants WHERE peer_id = $1 AND object_uri = $2 AND state = 'live'`,
				g.peerAonB, assetURI) == 0
		})
		acts, rows := recordedOnB()
		st, raw, cc := onBAs(t, c, annTok, http.MethodPost, likePath, nil)
		if st != http.StatusNotFound || cc != "no-store" || strings.TrimSpace(string(raw)) != `{"error":"received asset not found"}` {
			t.Fatalf("a Like after the revoke: %d (Cache-Control %q) %s", st, cc, raw)
		}
		unknown, _, _ := onBAs(t, c, annTok, http.MethodPost, "/federation/received-assets/"+uuid.NewString()+"/like", nil)
		if unknown != st {
			t.Fatalf("an unknown id answers %d, the revoked record %d", unknown, st)
		}
		if a, r := recordedOnB(); a != acts || r != rows {
			t.Fatalf("the refused Like recorded something on B")
		}
		like := newest(t, beaRef, "Like")
		call(t, "bea's withdrawal after the revoke", beaTok, http.MethodDelete, http.StatusNoContent)
		undo := newest(t, beaRef, "Undo")
		var object string
		if err := c.b.pool.QueryRow(ctx, `SELECT object_uri FROM activities WHERE activity_uri = $1`, undo).Scan(&object); err != nil || object != like {
			t.Fatalf("bea's Undo names %s (%v), want her Like %s", object, err, like)
		}
		sentToOwnerOnly(t, undo)
		if got := settledOnA(t, c, undo); got != "processed" {
			t.Fatalf("A: %s", got)
		}
		eventually(t, "A withdraws bea's Like", func() bool { return likesOnA(beaURI) == 0 })
	})
}
