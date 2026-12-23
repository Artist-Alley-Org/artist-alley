// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// #1608: two users of B comment on an asset A shared with B at comment
// scope, through B's own API, and A applies each comment, on two production
// servers.
//
// A real PNG is uploaded through A's upload API and created as an asset;
// A's processing seals its version, A's admin grants it to B peer-wide at
// comment scope with the original, A announces it, and B's production inbox
// and worker import and verify it (the archive gate, as the asset Like gate
// does). Two signed-in users of B then POST
// /federation/received-assets/{id}/comments. B records each as that user's
// federation v1 comment Create of the asset's URI on A, addressed to the
// record's verified announcing actor (A's owner of the asset), bound to A and
// naming the asset kind; B's outbox sends it to A alone, to that actor; A's
// inbox authorises it against A's own share and stores it as that user's
// top-level comment on its asset. Refusals (no capability, anonymous, a
// parent, a blank body, an unknown id, and any comment after A revokes the
// share) record no activity and queue nothing on B, and A gains no comment.
//
// Test-only, labelled where installed: archival-1 and original-transfer-1
// advertised for the gate (archivalGate); the TEST-ONLY key bootstrap of the
// comment gate (a comment on a remote object has no local tier, so it is
// sent sealed to its recipient, and key exchange is not #1608).
package twostack_test

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/google/uuid"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/receivedassets"
)

func TestTwoStack_ReceivedAssetComment(t *testing.T) {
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
	plainRef, _, plainTok := userOnB(t, c, "plain", false)
	// TEST-ONLY key bootstrap, as the comment gate's: the owner's key on B
	// and each commenter's key on A.
	cacheRemoteKey(t, c.b, g.peerAonB, ownerOnA, encKey(t, c.a, c.a.admin))
	cacheRemoteKey(t, c.a, g.peerBonA, annURI, encKey(t, c.b, annRef))
	cacheRemoteKey(t, c.a, g.peerBonA, beaURI, encKey(t, c.b, beaRef))
	g.runWorkers(g.a)
	g.runWorkers(g.b)

	// The asset: uploaded, sealed, granted at comment scope, announced and
	// verified on B.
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
	var recordActor string
	if err := c.b.pool.QueryRow(ctx, `SELECT actor_uri FROM federation_received_assets WHERE id = $1`, id).Scan(&recordActor); err != nil {
		t.Fatal(err)
	}
	if recordActor != ownerOnA || !receivedassets.RecipientOK(recordActor, c.a.url) {
		t.Fatalf("B's record names announcing actor %s, want A's owner %s as an addressable recipient", recordActor, ownerOnA)
	}
	commentPath := "/federation/received-assets/" + id + "/comments"

	// recordedOnB counts B's activities of the three users and their outbox
	// rows; commentsOnA counts A's comments on the asset.
	recordedOnB := func() (int, int) {
		return c.countRows(c.b, `SELECT count(*) FROM activities WHERE actor_user_ref IN ($1, $2, $3)`, annRef, beaRef, plainRef),
			c.countRows(c.b, `SELECT count(*) FROM federation_outbox o JOIN activities a ON a.id = o.activity_id WHERE a.actor_user_ref IN ($1, $2, $3)`,
				annRef, beaRef, plainRef)
	}
	commentsOnA := func() int {
		return c.countRows(c.a, `SELECT count(*) FROM comments WHERE target_kind = 'asset' AND target_id = $1`, o.asset)
	}
	refused := func(t *testing.T, what, tok, path string, body any, want int, wantError string) {
		t.Helper()
		acts, rows := recordedOnB()
		onA := commentsOnA()
		st, raw, cc := onBAs(t, c, tok, http.MethodPost, path, body)
		if st != want || cc != "no-store" {
			t.Fatalf("%s: %d (Cache-Control %q) %s, want %d no-store", what, st, cc, raw, want)
		}
		if wantError != "" {
			var e struct {
				Error string `json:"error"`
			}
			if err := json.Unmarshal(raw, &e); err != nil || e.Error != wantError {
				t.Fatalf("%s: body %s, want error %q", what, raw, wantError)
			}
		}
		if a, r := recordedOnB(); a != acts || r != rows {
			t.Fatalf("%s recorded something on B: activities %d -> %d, outbox rows %d -> %d", what, acts, a, rows, r)
		}
		if n := commentsOnA(); n != onA {
			t.Fatalf("%s: A's comments on the asset %d -> %d", what, onA, n)
		}
	}

	t.Run("each of two users comments through B's API; A stores each as that user's top-level comment on its asset", func(t *testing.T) {
		for _, u := range []struct {
			name, tok, uri string
			ref            int64
		}{{"ann", annTok, annURI, annRef}, {"bea", beaTok, beaURI, beaRef}} {
			text := "A note from " + u.name + " on the harbour print."
			st, raw, cc := onBAs(t, c, u.tok, http.MethodPost, commentPath, map[string]any{"body": "  " + text + "  "})
			if st != http.StatusCreated || cc != "no-store" {
				t.Fatalf("%s's comment: %d (Cache-Control %q) %s", u.name, st, cc, raw)
			}
			var created struct {
				ReceivedAssetID string `json:"received_asset_id"`
				ActivityURI     string `json:"activity_uri"`
				Content         string `json:"content"`
			}
			if err := json.Unmarshal(raw, &created); err != nil || created.ReceivedAssetID != id || created.Content != text {
				t.Fatalf("%s's 201: %s (%v)", u.name, raw, err)
			}
			var kind, to, target, boundPeer, objectKind string
			var postKeys, parentKeys bool
			if err := c.b.pool.QueryRow(ctx, `SELECT object_kind, to_uris->>0, payload->>'target_uri', payload->>'target_peer_id',
				       payload->>'target_object_kind', payload ?| array['target_post_id', 'target_post_title'], payload ?| array['inReplyTo', 'in_reply_to_uri']
				  FROM activities WHERE activity_uri = $1 AND actor_user_ref = $2 AND activity_type = 'Create'`, created.ActivityURI, u.ref).
				Scan(&kind, &to, &target, &boundPeer, &objectKind, &postKeys, &parentKeys); err != nil {
				t.Fatal(err)
			}
			if kind != "comment" || to != ownerOnA || target != assetURI || boundPeer != g.peerAonB.String() || objectKind != "asset" || postKeys || parentKeys {
				t.Fatalf("B recorded %s's comment as %s to %s (target %s, peer %s, kind %s, post keys %v, parent keys %v)",
					u.name, kind, to, target, boundPeer, objectKind, postKeys, parentKeys)
			}
			// One exact owner route: one outbox row, to A, to A's owner of the asset, sent.
			eventually(t, "B sends "+u.name+"'s comment to A", func() bool {
				return c.countRows(c.b, `SELECT count(*) FROM federation_outbox o JOIN activities a ON a.id = o.activity_id
					 WHERE a.activity_uri = $1 AND o.peer_id = $2 AND o.target_user_url = $3 AND o.status = 'sent'`, created.ActivityURI, g.peerAonB, ownerOnA) == 1
			})
			if n := c.countRows(c.b, `SELECT count(*) FROM federation_outbox o JOIN activities a ON a.id = o.activity_id WHERE a.activity_uri = $1`, created.ActivityURI); n != 1 {
				t.Fatalf("%d outbox rows for %s's comment, want 1 (A, to the owner)", n, u.name)
			}
			if got := settledOnA(t, c, created.ActivityURI); got != "processed" {
				t.Fatalf("A: %s", got)
			}
			var body string
			var parent *uuid.UUID
			var depth int
			if err := c.a.pool.QueryRow(ctx, `SELECT body, parent_id, depth FROM comments
				 WHERE target_kind = 'asset' AND target_id = $1 AND peer_id = $2 AND actor_uri = $3 AND activity_uri = $4 AND deleted_at IS NULL`,
				o.asset, g.peerBonA, u.uri, created.ActivityURI).Scan(&body, &parent, &depth); err != nil {
				t.Fatalf("A's comment row for %s: %v", u.name, err)
			}
			if body != text || parent != nil || depth != 0 {
				t.Fatalf("A stored %s's comment as %q parent %v depth %d", u.name, body, parent, depth)
			}
			// No local comment on B.
			if n := c.countRows(c.b, `SELECT count(*) FROM comments WHERE author_user_ref = $1`, u.ref); n != 0 {
				t.Fatalf("B holds %d local comments by %s", n, u.name)
			}
		}
		if n := commentsOnA(); n != 2 {
			t.Fatalf("A holds %d comments on its asset, want the two users'", n)
		}
	})

	t.Run("refusals record nothing on B and reach nothing on A", func(t *testing.T) {
		refused(t, "no posts.comment", plainTok, commentPath, map[string]any{"body": "Hello."}, http.StatusForbidden, "posts.comment capability required")
		refused(t, "anonymous", "", commentPath, map[string]any{"body": "Hello."}, http.StatusUnauthorized, "")
		refused(t, "a parent", annTok, commentPath, map[string]any{"body": "A reply.", "in_reply_to": c.a.url + "/activities/" + uuid.NewString()},
			http.StatusBadRequest, "in_reply_to is not accepted: a comment on a received asset is top-level only")
		refused(t, "a blank body", annTok, commentPath, map[string]any{"body": "   "}, http.StatusBadRequest, "")
		refused(t, "an unknown id", annTok, "/federation/received-assets/"+uuid.NewString()+"/comments", map[string]any{"body": "Hello."},
			http.StatusNotFound, "received asset not found")
	})

	t.Run("after A revokes: a comment is the opaque 404 and records nothing", func(t *testing.T) {
		g.revoke(share)
		eventually(t, "B ends the grant", func() bool {
			return c.countRows(c.b, `SELECT count(*) FROM federation_inbound_grants WHERE peer_id = $1 AND object_uri = $2 AND state = 'live'`,
				g.peerAonB, assetURI) == 0
		})
		refused(t, "a comment after the revoke", beaTok, commentPath, map[string]any{"body": "Too late."}, http.StatusNotFound, "received asset not found")
		if n := c.countRows(c.b, `SELECT count(*) FROM federation_outbox o JOIN activities a ON a.id = o.activity_id
			 WHERE a.actor_user_ref IN ($1, $2) AND o.peer_id <> $3`, annRef, beaRef, g.peerAonB); n != 0 {
			t.Fatalf("B queued %d comment rows to another peer", n)
		}
	})
}
