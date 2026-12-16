// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// #1578: a holder on B annotates an asset A shared with B, through B's
// production service, and A keeps it, on two production servers.
//
// A real PNG is uploaded through A's upload API and created as an asset;
// A's processing seals its version, A's admin grants it to B with the
// original, A announces it, and B's production inbox and worker import and
// verify it (the archive gate). A signed-in user of B then annotates the
// received record with receivedassets.Handler.AnnotateReceivedAsset (the
// production operation; its HTTP route is separate): B records one
// aa:Annotation of the asset's URI on A, bound to A and to the record's
// announcing actor (A's owner of the asset), carrying the origin's canonical
// canvas, the record's exact signed version and original. B's dispatcher
// queues it for A alone, and B's delivery worker checks it again and sends
// it sealed to that actor; A's inbox and receiver keep it on A's media, and
// A's private manifest shows it.
//
// Refusals record nothing on B and reach nothing on A: a region past the
// original B measured, a time selector, a lower scope, another user's
// direct grant, B's peer row for A without archival-1 or disabled. An
// annotation queued and then made stale (A's first attempt held, then the
// record superseded on B, or A's share revoked) is refused for good at the
// next attempt and never reaches A. A whiteboard annotation of a local post
// on B stays local.
//
// Test-only, labelled where installed: archival-1 and original-transfer-1
// advertised for the gate (archivalGate); the TEST-ONLY key bootstrap of the
// comment gate (the annotation has no local tier, so it is sealed to its
// recipient, and key exchange is not #1578); the TEST-HELD writes on B's
// database (the peer row's profile and enabled flag, restored at once; a
// record superseded as a successor would leave it; a queued retry pulled
// forward instead of waiting out the 30 s backoff); A's inbox held with 503
// while a first attempt is made.
package twostack_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/activities"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/activities/emit"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/auth"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/receivedassets"
)

func TestTwoStack_ReceivedAssetAnnotationSender(t *testing.T) {
	g := archivalGate(t)
	c := g.cluster
	ctx := context.Background()
	var ownerName string
	if err := c.a.pool.QueryRow(ctx, `SELECT username FROM "user" WHERE ref = $1`, c.a.admin).Scan(&ownerName); err != nil {
		t.Fatal(err)
	}
	ownerOnA := c.a.url + "/users/" + ownerName
	annRef, annURI, annTok := userOnB(t, c, "ann", true)
	beaRef, beaURI, _ := userOnB(t, c, "bea", true)
	// TEST-ONLY key bootstrap, as the comment gate's.
	cacheRemoteKey(t, c.b, g.peerAonB, ownerOnA, encKey(t, c.a, c.a.admin))
	cacheRemoteKey(t, c.a, g.peerBonA, annURI, encKey(t, c.b, annRef))
	cacheRemoteKey(t, c.a, g.peerBonA, beaURI, encKey(t, c.b, beaRef))

	// What B posts to A's inbox, and a hold (503) while it is set.
	var (
		mu     sync.Mutex
		posted [][]byte
		hold   atomic.Bool
	)
	c.a.setInboxFront(func(w http.ResponseWriter, r *http.Request, next http.Handler) {
		raw, _ := io.ReadAll(r.Body)
		r.Body = io.NopCloser(bytes.NewReader(raw))
		if hold.Load() {
			http.Error(w, "held", http.StatusServiceUnavailable)
			return
		}
		mu.Lock()
		posted = append(posted, raw)
		mu.Unlock()
		next.ServeHTTP(w, r)
	})
	t.Cleanup(func() { c.a.setInboxFront(nil) })
	g.runWorkers(g.a)
	g.runWorkers(g.b)
	svc := c.b.srv.ReceivedAssets()
	if svc == nil {
		t.Fatal("B has no received-asset service")
	}
	as := func(ref int64, uri string) context.Context {
		return auth.WithIdentity(ctx, &auth.Identity{UserRef: ref, Username: uri[strings.LastIndex(uri, "/")+1:], AuthMethod: "session",
			Capabilities: []string{"posts.comment"}})
	}
	ann, bea := as(annRef, annURI), as(beaRef, beaURI)

	// receive uploads an asset on A, grants it to B with the original under
	// body, and waits until B holds it complete: A's asset and B's record.
	receive := func(body map[string]any) (original, string, string) {
		t.Helper()
		o := g.uploadAsset(pngBytes(t))
		g.sealedOnA(o)
		body["allow_original"] = true
		share := g.grantWith(o, body)
		anns := g.announcementsOnA(o)
		if len(anns) != 1 {
			t.Fatalf("A recorded %d announcements, want 1", len(anns))
		}
		g.recordStateOnB(anns[0], "complete")
		return o, g.receivedOnB(anns[0]), share
	}
	annotationsOnB := func() int {
		return c.countRows(c.b, `SELECT count(*) FROM activities WHERE activity_type = 'aa:Annotation' AND actor_user_ref IN ($1, $2)`, annRef, beaRef)
	}
	annotationsOnA := func(o original) int {
		return c.countRows(c.a, `SELECT count(*) FROM federation_asset_annotations WHERE asset_id = $1`, o.asset)
	}
	refused := func(what string, who context.Context, id string, o original, in receivedassets.AnnotationInput, want error) {
		t.Helper()
		before, onA := annotationsOnB(), annotationsOnA(o)
		if _, err := svc.AnnotateReceivedAsset(who, uuid.MustParse(id), in); !errors.Is(err, want) {
			t.Fatalf("%s: %v, want %v", what, err, want)
		}
		if n := annotationsOnB(); n != before {
			t.Fatalf("%s recorded on B: %d -> %d", what, before, n)
		}
		if n := annotationsOnA(o); n != onA {
			t.Fatalf("%s reached A: %d -> %d", what, onA, n)
		}
	}
	// kept waits for A to apply uri and answers A's row.
	type keptRow struct {
		actor, canvas, hash, body string
		version                   uuid.UUID
		w                         *int32
	}
	kept := func(uri string, o original) keptRow {
		t.Helper()
		eventually(t, "B sends "+uri+" to A, to the owner, once", func() bool {
			return c.countRows(c.b, `SELECT count(*) FROM federation_outbox x JOIN activities a ON a.id = x.activity_id
				 WHERE a.activity_uri = $1 AND x.peer_id = $2 AND x.target_user_url = $3 AND x.status = 'sent'`, uri, g.peerAonB, ownerOnA) == 1
		})
		if n := c.countRows(c.b, `SELECT count(*) FROM federation_outbox x JOIN activities a ON a.id = x.activity_id WHERE a.activity_uri = $1`, uri); n != 1 {
			t.Fatalf("%d outbox rows for %s, want exactly one (A, the owner)", n, uri)
		}
		if got := settledOnA(t, c, uri); got != "processed" {
			t.Fatalf("A: %s", got)
		}
		var k keptRow
		if err := c.a.pool.QueryRow(ctx, `SELECT actor_uri, canvas_uri, asset_file_hash, asset_version_id, body_value, region_w
			  FROM federation_asset_annotations WHERE activity_uri = $1 AND asset_id = $2 AND peer_id = $3`, uri, o.asset, g.peerBonA).
			Scan(&k.actor, &k.canvas, &k.hash, &k.version, &k.body, &k.w); err != nil {
			t.Fatalf("A's row for %s: %v", uri, err)
		}
		return k
	}
	sealed := func(uri, marker string) {
		t.Helper()
		mu.Lock()
		defer mu.Unlock()
		seen := 0
		for _, raw := range posted {
			if !bytes.Contains(raw, []byte(uri)) {
				continue
			}
			seen++
			if !bytes.Contains(raw, []byte(`"encryption"`)) || bytes.Contains(raw, []byte(marker)) {
				t.Fatalf("B sent %s to A without sealing it", uri)
			}
		}
		if seen == 0 {
			t.Fatalf("no delivery of %s reached A", uri)
		}
	}

	o, id, _ := receive(map[string]any{"scope": "annotate"})
	canvas := c.a.url + "/iiif/3/asset/" + o.asset.String() + "/manifest.json/canvas/1"
	var current uuid.UUID
	if err := c.a.pool.QueryRow(ctx, `SELECT current_version_id FROM assets WHERE id = $1`, o.asset).Scan(&current); err != nil {
		t.Fatal(err)
	}
	var w, h *int32
	if err := c.b.pool.QueryRow(ctx, `SELECT pixel_width, pixel_height FROM federation_received_asset_files
		 WHERE received_asset_id = $1 AND role = 'original'`, id).Scan(&w, &h); err != nil || w == nil || h == nil {
		t.Fatalf("B never measured the received original: %v", err)
	}

	t.Run("a whole-canvas annotation and a region on the measured original reach A's receiver and manifest, sealed", func(t *testing.T) {
		// Through B's normal HTTP API, as the browser calls it: the detail
		// offers the composer, and the POST answers 202 "recorded".
		st, raw, cc := onBAs(t, c, annTok, http.MethodGet, "/federation/received-assets/"+id, nil)
		var detail struct {
			CanAnnotate *bool `json:"can_annotate"`
		}
		if st != http.StatusOK || cc != "no-store" || json.Unmarshal(raw, &detail) != nil || detail.CanAnnotate == nil || !*detail.CanAnnotate {
			t.Fatalf("B's detail for ann: %d (Cache-Control %q) %s", st, cc, raw)
		}
		st, raw, cc = onBAs(t, c, annTok, http.MethodPost, "/federation/received-assets/"+id+"/annotations", map[string]any{"body": "whole-canvas-note-1578"})
		var recorded struct {
			ReceivedAssetID string `json:"received_asset_id"`
			ActivityURI     string `json:"activity_uri"`
			Status          string `json:"status"`
		}
		if st != http.StatusAccepted || cc != "no-store" || json.Unmarshal(raw, &recorded) != nil || recorded.ReceivedAssetID != id || recorded.Status != "recorded" {
			t.Fatalf("B's POST: %d (Cache-Control %q) %s", st, cc, raw)
		}
		uri := recorded.ActivityURI
		var kind, object, to string
		var local bool
		if err := c.b.pool.QueryRow(ctx, `SELECT object_kind, object_uri, to_uris->>0, object_local_id IS NULL FROM activities WHERE activity_uri = $1`, uri).
			Scan(&kind, &object, &to, &local); err != nil {
			t.Fatal(err)
		}
		if kind != "asset" || object != c.a.url+"/assets/"+o.asset.String() || to != ownerOnA || !local {
			t.Fatalf("B recorded %s %s to %s (no local id %v)", kind, object, to, local)
		}
		k := kept(uri, o)
		if k.actor != annURI || k.canvas != canvas || k.hash != o.hash || k.version != current || k.body != "whole-canvas-note-1578" || k.w != nil {
			t.Fatalf("A kept %+v", k)
		}
		sealed(uri, "whole-canvas-note-1578")

		uri, err := svc.AnnotateReceivedAsset(ann, uuid.MustParse(id), receivedassets.AnnotationInput{Text: "region-note-1578",
			Region: &receivedassets.AnnotationRegion{X: 0, Y: 0, W: int64(*w), H: int64(*h)}})
		if err != nil {
			t.Fatal(err)
		}
		k = kept(uri, o)
		if k.w == nil || *k.w != *w || k.canvas != canvas {
			t.Fatalf("A kept the region as %+v, want width %d", k, *w)
		}
		sealed(uri, "region-note-1578")

		// A's own private manifest shows both to A's owner.
		req, _ := http.NewRequest(http.MethodGet, c.a.url+"/iiif/3/asset/"+o.asset.String()+"/manifest.json", nil)
		req.Header.Set("Authorization", "Bearer "+c.a.token)
		resp, err := (&http.Client{Transport: c.tr, Timeout: 30 * time.Second}).Do(req)
		if err != nil {
			t.Fatal(err)
		}
		raw, _ = io.ReadAll(resp.Body)
		resp.Body.Close()
		var m struct {
			Items []struct {
				Annotations []struct {
					Items []struct {
						Body map[string]any `json:"body"`
					} `json:"items"`
				} `json:"annotations"`
			} `json:"items"`
		}
		if resp.StatusCode != http.StatusOK || json.Unmarshal(raw, &m) != nil || len(m.Items) != 1 || len(m.Items[0].Annotations) != 1 ||
			len(m.Items[0].Annotations[0].Items) != 2 || m.Items[0].Annotations[0].Items[0].Body["value"] != "whole-canvas-note-1578" ||
			m.Items[0].Annotations[0].Items[1].Body["value"] != "region-note-1578" {
			t.Fatalf("A's manifest: %d %s", resp.StatusCode, raw)
		}
		if bytes.Contains(raw, []byte(g.b.url)) {
			t.Fatal("A's manifest names B")
		}
	})

	t.Run("the request's own refusals record nothing", func(t *testing.T) {
		refused("a region past the measured original", ann, id, o, receivedassets.AnnotationInput{Text: "x",
			Region: &receivedassets.AnnotationRegion{X: 1, Y: 0, W: int64(*w), H: 1}}, receivedassets.ErrAnnotationInvalid)
		refused("a time selector", ann, id, o, receivedassets.AnnotationInput{Text: "x", Time: "t=1,2"}, receivedassets.ErrAnnotationInvalid)
	})

	t.Run("a lower scope, and another user's direct grant, refuse", func(t *testing.T) {
		lo, lid, _ := receive(map[string]any{"scope": "comment"})
		refused("a comment grant", ann, lid, lo, receivedassets.AnnotationInput{Text: "x"}, receivedassets.ErrAnnotationNotFound)
		// A peer-wide view grant carries the asset; ann alone holds a direct
		// annotate grant.
		bo, bid, _ := receive(map[string]any{"scope": "view"})
		g.grantWith(bo, map[string]any{"scope": "annotate", "target_user_url": annURI})
		eventually(t, "B binds ann's direct grant", func() bool {
			return c.countRows(c.b, `SELECT count(*) FROM federation_inbound_grants WHERE peer_id = $1 AND object_uri = $2 AND state = 'live'
				 AND scope = 'annotate' AND recipient_user_ref = $3`, g.peerAonB, c.a.url+"/assets/"+bo.asset.String(), annRef) == 1
		})
		refused("another user's direct grant", bea, bid, bo, receivedassets.AnnotationInput{Text: "x"}, receivedassets.ErrAnnotationNotFound)
		uri, err := svc.AnnotateReceivedAsset(ann, uuid.MustParse(bid), receivedassets.AnnotationInput{Text: "direct-grant-note-1578"})
		if err != nil {
			t.Fatal(err)
		}
		if k := kept(uri, bo); k.actor != annURI {
			t.Fatalf("A kept %+v", k)
		}
	})

	t.Run("B's peer row for A without archival-1, or disabled, refuses", func(t *testing.T) {
		exec := func(sql string) {
			t.Helper()
			if _, err := c.b.pool.Exec(ctx, sql, g.peerAonB); err != nil {
				t.Fatal(err)
			}
		}
		// TEST-HELD on B, restored at once.
		exec(`UPDATE federation_peers SET capabilities = capabilities - 'archival-1' WHERE id = $1`)
		refused("no archival-1", ann, id, o, receivedassets.AnnotationInput{Text: "x"}, receivedassets.ErrAnnotationNotFound)
		exec(`UPDATE federation_peers SET capabilities = capabilities || '["archival-1"]'::jsonb, enabled = FALSE WHERE id = $1`)
		refused("a disabled peer", ann, id, o, receivedassets.AnnotationInput{Text: "x"}, receivedassets.ErrAnnotationNotFound)
		exec(`UPDATE federation_peers SET enabled = TRUE WHERE id = $1`)
	})

	// stale queues an annotation of record rid while A's inbox is held, lets
	// the first attempt fail, makes it stale with tighten, then releases A and
	// pulls the retry forward (TEST-HELD): the attempt is refused for good.
	stale := func(what, rid string, tighten func()) {
		t.Helper()
		hold.Store(true)
		uri, err := svc.AnnotateReceivedAsset(ann, uuid.MustParse(rid), receivedassets.AnnotationInput{Text: "stale-note-1578"})
		if err != nil {
			hold.Store(false)
			t.Fatal(err)
		}
		eventually(t, what+": a first attempt to A fails", func() bool {
			return c.countRows(c.b, `SELECT count(*) FROM federation_outbox x JOIN activities a ON a.id = x.activity_id
				 WHERE a.activity_uri = $1 AND x.status = 'queued' AND x.attempts >= 1`, uri) == 1
		})
		tighten()
		hold.Store(false)
		if _, err := c.b.pool.Exec(ctx, `UPDATE federation_outbox x SET next_attempt_at = now() FROM activities a
			 WHERE a.id = x.activity_id AND a.activity_uri = $1 AND x.status = 'queued'`, uri); err != nil {
			t.Fatal(err)
		}
		eventually(t, what+": B refuses the next attempt for good", func() bool {
			return c.countRows(c.b, `SELECT count(*) FROM federation_outbox x JOIN activities a ON a.id = x.activity_id
				 WHERE a.activity_uri = $1 AND x.status = 'failed' AND x.last_error LIKE '%canvas annotation%'`, uri) == 1
		})
		if n := c.countRows(c.a, `SELECT count(*) FROM federation_asset_annotations WHERE activity_uri = $1`, uri); n != 0 {
			t.Fatalf("%s reached A's receiver", what)
		}
		if n := c.countRows(c.b, `SELECT count(*) FROM federation_outbox x JOIN activities a ON a.id = x.activity_id WHERE a.activity_uri = $1`, uri); n != 1 {
			t.Fatalf("%s: %d outbox rows", what, n)
		}
	}

	t.Run("an annotation made stale after it was queued is refused at send", func(t *testing.T) {
		ro, rid, share := receive(map[string]any{"scope": "annotate"})
		stale("the share revoked", rid, func() {
			g.revoke(share)
			eventually(t, "B ends the grant", func() bool {
				return c.countRows(c.b, `SELECT count(*) FROM federation_inbound_grants WHERE peer_id = $1 AND object_uri = $2 AND state = 'live'`,
					g.peerAonB, c.a.url+"/assets/"+ro.asset.String()) == 0
			})
		})
		stale("the version superseded", id, func() {
			// TEST-HELD on B: a complete successor of the same asset and
			// bytes written as the receiver core writes one, and the record
			// superseded, in one transaction.
			next := uuid.New()
			if err := pgx.BeginFunc(ctx, c.b.pool, func(tx pgx.Tx) error {
				for _, q := range []string{
					`INSERT INTO federation_received_assets (id, peer_id, activity_uri, actor_uri, origin_asset_uri, origin_asset_id, version_uri, version_number,
				    file_set_sha256, record, sensitivity, signer_key_id, signer_actor_uri, predecessor_version_uri)
				 SELECT $2, peer_id, activity_uri || '#successor', actor_uri, origin_asset_uri, origin_asset_id,
				        origin_asset_uri || '/versions/' || (version_number + 1), version_number + 1,
				        file_set_sha256, record, sensitivity, signer_key_id, signer_actor_uri, version_uri
				   FROM federation_received_assets WHERE id = $1`,
					`INSERT INTO federation_received_asset_files (received_asset_id, position, role, object_hash, size_bytes, checksums, declared_media_type,
				    declared_original_filename)
				 SELECT $2, position, role, object_hash, size_bytes, checksums, declared_media_type, declared_original_filename
				   FROM federation_received_asset_files WHERE received_asset_id = $1 AND role = 'original'`,
					`INSERT INTO storage_pins (object_hash, pin_subject_type, pin_subject_id)
				 SELECT DISTINCT object_hash, 'federation_received_asset', received_asset_id::text FROM federation_received_asset_files
			  WHERE received_asset_id = $2 AND $1::uuid IS NOT NULL`,
					`UPDATE federation_received_asset_files s SET state = 'verified', verified_at = now(), detected_media_type = o.detected_media_type,
				    detected_by = o.detected_by
				   FROM federation_received_asset_files o
				  WHERE s.received_asset_id = $2 AND o.received_asset_id = $1 AND o.position = s.position`,
					`UPDATE federation_received_assets SET state = 'superseded', superseded_at = now() WHERE id = $1 AND $2::uuid IS NOT NULL`,
					`UPDATE federation_received_assets SET state = 'complete', completed_at = now(),
				    authorizing_grant_id = (SELECT authorizing_grant_id FROM federation_received_assets WHERE id = $1), predecessor_id = $1
				  WHERE id = $2`,
				} {
					if _, err := tx.Exec(ctx, q, uuid.MustParse(id), next); err != nil {
						return err
					}
				}
				return nil
			}); err != nil {
				t.Fatalf("supersede on B: %v", err)
			}
		})
	})

	t.Run("a whiteboard annotation of a local post stays local", func(t *testing.T) {
		em := emit.CreateAnnotation(emit.ActorContext{UserRef: annRef, Username: annURI[strings.LastIndex(annURI, "/")+1:], BaseURL: c.b.url},
			emit.AnnotationRef{CommentID: uuid.NewString(), PostID: uuid.NewString(), AnnotationKind: "whiteboard", PostAuthorURI: annURI})
		if err := activities.NewWriter(c.b.pool, c.logger, nil).WithEmissionFn(ctx, func(pgx.Tx) (activities.EmissionInput, error) {
			return activities.EmissionInput{Activity: em.Activity}, nil
		}); err != nil {
			t.Fatal(err)
		}
		eventually(t, "B's dispatcher handles the whiteboard", func() bool {
			return c.countRows(c.b, `SELECT count(*) FROM federation_dispatch_work d JOIN activities a ON a.id = d.activity_id WHERE a.activity_uri = $1`,
				em.Activity.ActivityURI) == 0
		})
		if n := c.countRows(c.b, `SELECT count(*) FROM federation_outbox x JOIN activities a ON a.id = x.activity_id WHERE a.activity_uri = $1`,
			em.Activity.ActivityURI); n != 0 {
			t.Fatalf("the whiteboard was queued for %d deliveries", n)
		}
	})
}
