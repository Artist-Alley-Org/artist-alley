// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// #1578 (spec v1 §17.5): the annotation receiver between two real servers.
// A uploads an image and grants it to B at `annotate`; B's grantee annotates
// A's canonical canvas, and A's production inbox and dispatcher keep the
// annotation (federation_asset_annotations) after A's share, peer and asset
// checks, apart from A's comments, and A's private IIIF manifest of the
// asset shows them to its owner as canvas commentary.
//
// Test-only, labelled where installed: the TEST-ONLY ADVERTISEMENT of
// archival-1 and original-transfer-1 (archivalGate, newCASGate) before the
// real handshake; and MANUAL WIRE ENVELOPES: every aa:Annotation here is
// built and signed by the test with B's real actor key and B's instance key,
// held only in test memory (never printed, persisted or exported). No
// production code sends aa:Annotation yet.

package twostack_test

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/httpsig"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/identity"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/users"
)

// annGate is an archival gate with B's signing keys, in memory only.
type annGate struct {
	*casGate
	actor     string
	actorPEM  []byte
	instKey   ed25519.PrivateKey
	instKeyID string
}

func newAnnGate(t *testing.T) *annGate {
	t.Helper()
	ctx := context.Background()
	g := &annGate{casGate: archivalGate(t)}
	g.runWorkers(g.a)
	g.runWorkers(g.b)
	var username string
	if err := g.b.pool.QueryRow(ctx, `SELECT username FROM "user" WHERE ref = $1`, g.b.admin).Scan(&username); err != nil {
		t.Fatalf("B's admin: %v", err)
	}
	g.actor = g.b.url + "/users/" + username
	km, err := users.NewHandler(g.b.pool, g.logger, nil).EnsureActorKeyMaterial(ctx, g.b.admin, g.b.url, username)
	if err != nil {
		t.Fatalf("B's actor key material: %v", err)
	}
	if g.actorPEM, err = km.DecryptSigningPrivateKey(); err != nil {
		t.Fatalf("B's actor key: %v", err)
	}
	id, err := identity.NewManager(g.b.pool, g.logger).Load(ctx)
	if err != nil {
		t.Fatalf("B's identity: %v", err)
	}
	g.instKey, g.instKeyID = id.PrivateKey(), g.b.url+"/federation/instance#main-key"
	return g
}

func (g *annGate) canvas(o original) string {
	return g.a.url + "/iiif/3/asset/" + o.asset.String() + "/manifest.json/canvas/1"
}

func annotationOf(source, selector, text string) map[string]any {
	target := map[string]any{"source": source}
	if selector != "" {
		target["selector"] = map[string]any{"type": "FragmentSelector", "conformsTo": "http://www.w3.org/TR/media-frags/", "value": selector}
	}
	return map[string]any{"type": "Annotation", "motivation": "commenting",
		"body": map[string]any{"type": "TextualBody", "value": text, "format": "text/plain"}, "target": target}
}

// sign builds and signs an envelope of t about object as actor with B's
// actor key, carrying extra.
func (g *annGate) sign(t federation.ActivityType, actor, object string, extra map[string]any) (*federation.Envelope, []byte) {
	g.t.Helper()
	env := &federation.Envelope{Context: federation.ContextV1, Type: t, ID: g.b.url + "/activities/" + uuid.NewString(), Actor: actor,
		Object: object, Published: time.Now().UTC(), Extra: map[string]json.RawMessage{}}
	for k, v := range extra {
		raw, err := json.Marshal(v)
		if err != nil {
			g.t.Fatal(err)
		}
		env.Extra[k] = raw
	}
	if err := env.Sign(g.actorPEM, actor+"#main-key"); err != nil {
		g.t.Fatalf("setup: sign: %v", err)
	}
	body, err := env.Marshal()
	if err != nil {
		g.t.Fatalf("setup: marshal: %v", err)
	}
	return env, body
}

// mediaOnA is the aa:annotationMedia (#1578) of o's current version on A:
// the exact version reference and its original.
func (g *annGate) mediaOnA(o original) map[string]any {
	g.t.Helper()
	var number int64
	var hash string
	if err := g.a.pool.QueryRow(context.Background(), `SELECT v.number, v.original_hash FROM assets a JOIN asset_versions v ON v.id = a.current_version_id
		WHERE a.id = $1`, o.asset).Scan(&number, &hash); err != nil {
		g.t.Fatal(err)
	}
	return map[string]any{"version": g.a.url + "/assets/" + o.asset.String() + "/versions/" + strconv.FormatInt(number, 10), "contentUri": "cas://" + hash}
}

func (g *annGate) annotate(o original, selector, text string) (*federation.Envelope, []byte) {
	return g.annotateOn(o, g.mediaOnA(o), selector, text)
}

// annotateOn is annotate bound to media.
func (g *annGate) annotateOn(o original, media map[string]any, selector, text string) (*federation.Envelope, []byte) {
	return g.sign(federation.ActivityAAAnnotation, g.actor, g.a.url+"/assets/"+o.asset.String(),
		map[string]any{federation.MemberArchivalAnnotation: annotationOf(g.canvas(o), selector, text), federation.MemberArchivalAnnotationMedia: media})
}

// postBatch delivers bodies to A's batch inbox, HTTP-signed with B's
// instance key, and returns the status and the per-envelope results.
func (g *annGate) postBatch(bodies ...[]byte) (int, []map[string]string) {
	g.t.Helper()
	envs := make([]json.RawMessage, 0, len(bodies))
	for _, b := range bodies {
		envs = append(envs, b)
	}
	body, _ := json.Marshal(map[string]any{"envelopes": envs})
	req, err := http.NewRequest(http.MethodPost, g.a.url+"/federation/inbox/batch", bytes.NewReader(body))
	if err != nil {
		g.t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/activity+json")
	req.Header.Set("Host", req.URL.Host)
	if err := httpsig.SignAndAttach(req, body, g.instKeyID, g.instKey); err != nil {
		g.t.Fatal(err)
	}
	resp, err := (&http.Client{Transport: g.tr, Timeout: 30 * time.Second}).Do(req)
	if err != nil {
		g.t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	var out struct {
		Results []map[string]string `json:"results"`
	}
	_ = json.Unmarshal(raw, &out)
	return resp.StatusCode, out.Results
}

// moveToSameBytesOnA makes a new sealed version of o, with the SAME
// original, current on A: TEST-HELD (written to A's database directly, as
// the version machinery would), the deliberate same-hash version change.
func (g *annGate) moveToSameBytesOnA(o original) {
	g.t.Helper()
	ctx := context.Background()
	var v1 uuid.UUID
	var number int64
	var hash string
	if err := g.a.pool.QueryRow(ctx, `SELECT v.id, v.number, v.original_hash FROM assets a JOIN asset_versions v ON v.id = a.current_version_id
		WHERE a.id = $1`, o.asset).Scan(&v1, &number, &hash); err != nil {
		g.t.Fatal(err)
	}
	v2 := uuid.New()
	if err := pgx.BeginFunc(ctx, g.a.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT asset_version_create($1, $2, $3, $4, 'replacement', $5, 'png', NULL, 'unknown', NULL)`,
			o.asset, v2, number+1, v1, hash); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE assets SET current_version_id = $2 WHERE id = $1`, o.asset, v2); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `SELECT asset_version_seal($1, '[]'::jsonb)`, v2)
		return err
	}); err != nil {
		g.t.Fatalf("the same-bytes version: %v", err)
	}
}

// post delivers body to A's inbox, HTTP-signed with B's instance key.
func (g *annGate) post(body []byte) int {
	g.t.Helper()
	req, err := http.NewRequest(http.MethodPost, g.a.url+"/federation/inbox", bytes.NewReader(body))
	if err != nil {
		g.t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/activity+json")
	req.Header.Set("Host", req.URL.Host)
	if err := httpsig.SignAndAttach(req, body, g.instKeyID, g.instKey); err != nil {
		g.t.Fatal(err)
	}
	resp, err := (&http.Client{Transport: g.tr, Timeout: 30 * time.Second}).Do(req)
	if err != nil {
		g.t.Fatal(err)
	}
	defer resp.Body.Close()
	_, _ = io.ReadAll(resp.Body)
	return resp.StatusCode
}

// settledOnA waits for A's inbox row of id to leave pending.
func (g *annGate) settledOnA(id string) (status, reason string) {
	g.t.Helper()
	deadline := time.Now().Add(60 * time.Second)
	for time.Now().Before(deadline) {
		var r *string
		err := g.a.pool.QueryRow(context.Background(), `SELECT status, reject_reason FROM federation_inbox WHERE peer_id = $1 AND activity_uri = $2`,
			g.peerBonA, id).Scan(&status, &r)
		if err == nil && status != "pending" {
			if r != nil {
				reason = *r
			}
			return status, reason
		}
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			g.t.Fatal(err)
		}
		time.Sleep(100 * time.Millisecond)
	}
	g.t.Fatalf("A's inbox row %s never settled", id)
	return "", ""
}

// manifestOnA fetches A's IIIF manifest of o over TLS, as A's admin when
// authenticated, and returns the status, Cache-Control and body.
func (g *annGate) manifestOnA(o original, authenticated bool) (int, string, []byte) {
	g.t.Helper()
	req, err := http.NewRequest(http.MethodGet, g.a.url+"/iiif/3/asset/"+o.asset.String()+"/manifest.json", nil)
	if err != nil {
		g.t.Fatal(err)
	}
	if authenticated {
		req.Header.Set("Authorization", "Bearer "+g.a.token)
	}
	resp, err := (&http.Client{Transport: g.tr, Timeout: 30 * time.Second}).Do(req)
	if err != nil {
		g.t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, resp.Header.Get("Cache-Control"), raw
}

func (g *annGate) annotationsOnA(o original) int {
	g.t.Helper()
	var n int
	if err := g.a.pool.QueryRow(context.Background(), `SELECT count(*) FROM federation_asset_annotations WHERE asset_id = $1`, o.asset).Scan(&n); err != nil {
		g.t.Fatal(err)
	}
	return n
}

// measuredOnA waits for A's preview pipeline to record o's canvas.
func (g *annGate) measuredOnA(o original) (w, h int) {
	g.t.Helper()
	deadline := time.Now().Add(90 * time.Second)
	for time.Now().Before(deadline) {
		err := g.a.pool.QueryRow(context.Background(), `SELECT
		    (SELECT value_num::int FROM asset_field_value WHERE asset_id = $1 AND field_id = (SELECT id FROM field_definition WHERE code = 'pixel_width')),
		    (SELECT value_num::int FROM asset_field_value WHERE asset_id = $1 AND field_id = (SELECT id FROM field_definition WHERE code = 'pixel_height'))`,
			o.asset).Scan(&w, &h)
		if err == nil && w > 0 && h > 0 {
			return w, h
		}
		time.Sleep(200 * time.Millisecond)
	}
	g.t.Fatal("A never measured the canvas")
	return 0, 0
}

func TestTwoStack_AssetAnnotationIsKeptByTheOrigin(t *testing.T) {
	g := newAnnGate(t)
	ctx := context.Background()
	o := g.uploadAsset(pngBytes(t))
	w, h := g.measuredOnA(o)
	g.sealedOnA(o)
	share := g.grantWith(o, map[string]any{"scope": "annotate"})

	// The whole canvas, and a region inside it.
	whole, body := g.annotate(o, "", "the horizon is tilted")
	if st := g.post(body); st != http.StatusAccepted {
		t.Fatalf("receipt: %d", st)
	}
	if st, reason := g.settledOnA(whole.ID); st != "processed" {
		t.Fatalf("whole canvas: %s %s", st, reason)
	}
	region, body2 := g.annotate(o, "xywh=0,0,"+itoa(int64(w))+","+itoa(int64(h/2)), "the sky")
	if st := g.post(body2); st != http.StatusAccepted {
		t.Fatalf("receipt: %d", st)
	}
	if st, reason := g.settledOnA(region.ID); st != "processed" {
		t.Fatalf("region: %s %s", st, reason)
	}
	var actor, canvas, text, mediaHash string
	var x, rw *int32
	var mediaVersion *uuid.UUID
	if err := g.a.pool.QueryRow(ctx, `SELECT actor_uri, canvas_uri, body_value, region_x, region_w, asset_file_hash, asset_version_id
		FROM federation_asset_annotations WHERE peer_id = $1 AND activity_uri = $2`, g.peerBonA, region.ID).
		Scan(&actor, &canvas, &text, &x, &rw, &mediaHash, &mediaVersion); err != nil {
		t.Fatalf("A's row: %v", err)
	}
	var currentVersion uuid.UUID
	if err := g.a.pool.QueryRow(ctx, `SELECT current_version_id FROM assets WHERE id = $1`, o.asset).Scan(&currentVersion); err != nil {
		t.Fatal(err)
	}
	if actor != g.actor || canvas != g.canvas(o) || text != "the sky" || x == nil || *x != 0 || rw == nil || int(*rw) != w ||
		mediaHash != o.hash || mediaVersion == nil || *mediaVersion != currentVersion {
		t.Fatalf("A's row: %s %s %q %v %v %s %v", actor, canvas, text, x, rw, mediaHash, mediaVersion)
	}
	if n := g.annotationsOnA(o); n != 2 {
		t.Fatalf("A kept %d annotations", n)
	}

	// #1578: A's own private manifest shows both to A's owner, as IIIF
	// commentary under the canvas, and nothing to an anonymous reader.
	var m struct {
		Items []struct {
			ID          string `json:"id"`
			Annotations []struct {
				Items []struct {
					Body   map[string]any  `json:"body"`
					Target json.RawMessage `json:"target"`
				} `json:"items"`
			} `json:"annotations"`
		} `json:"items"`
	}
	status, cache, raw := g.manifestOnA(o, true)
	if status != http.StatusOK || cache != "private, no-store" || json.Unmarshal(raw, &m) != nil || len(m.Items) != 1 ||
		m.Items[0].ID != g.canvas(o) || len(m.Items[0].Annotations) != 1 || len(m.Items[0].Annotations[0].Items) != 2 ||
		m.Items[0].Annotations[0].Items[0].Body["value"] != "the horizon is tilted" || m.Items[0].Annotations[0].Items[1].Body["value"] != "the sky" {
		t.Fatalf("A's manifest for its owner: %d %s %s", status, cache, raw)
	}
	if bytes.Contains(raw, []byte(g.b.url)) || bytes.Contains(raw, []byte(g.actor)) {
		t.Fatal("A's manifest names B or its actor")
	}
	// A private install refuses an anonymous reader outright (401); a
	// public one would serve the manifest without annotations.
	if status, _, raw := g.manifestOnA(o, false); (status != http.StatusUnauthorized && status != http.StatusOK) ||
		bytes.Contains(raw, []byte(`"annotations"`)) || bytes.Contains(raw, []byte("the horizon is tilted")) {
		t.Fatalf("A's anonymous manifest: %d %s", status, raw)
	}

	// A region past the measured canvas: refused, nothing kept.
	out, body3 := g.annotate(o, "xywh=0,0,"+itoa(int64(w+1))+",1", "too wide")
	if st := g.post(body3); st != http.StatusAccepted {
		t.Fatalf("receipt: %d", st)
	}
	if st, reason := g.settledOnA(out.ID); st != "rejected" || reason != string(federation.InboxStatusArchivalInvalid) {
		t.Fatalf("out of bounds: %s %s", st, reason)
	}
	// The exact redelivery is a replay at receipt.
	if st := g.post(body); st == http.StatusAccepted {
		t.Fatalf("redelivery accepted again: %d", st)
	}
	// Another actor's name over B's admin key fails authentication.
	_, forged := g.sign(federation.ActivityAAAnnotation, g.b.url+"/users/nobody-"+uuid.NewString()[:6], g.a.url+"/assets/"+o.asset.String(),
		map[string]any{federation.MemberArchivalAnnotation: annotationOf(g.canvas(o), "", "forged"), federation.MemberArchivalAnnotationMedia: g.mediaOnA(o)})
	if st := g.post(forged); st == http.StatusAccepted {
		t.Fatalf("a forged actor accepted: %d", st)
	}
	if n := g.annotationsOnA(o); n != 2 {
		t.Fatalf("A kept %d annotations after the refusals", n)
	}

	// A comment Delete naming the annotation's id reaches comments only.
	del, body4 := g.sign(federation.ActivityDelete, g.actor, whole.ID, map[string]any{"object_type": "Note"})
	if st := g.post(body4); st != http.StatusAccepted {
		t.Fatalf("comment Delete receipt: %d", st)
	}
	g.settledOnA(del.ID)
	var still int
	if err := g.a.pool.QueryRow(ctx, `SELECT count(*) FROM federation_asset_annotations WHERE peer_id = $1 AND activity_uri = $2 AND body_value = $3`,
		g.peerBonA, whole.ID, "the horizon is tilted").Scan(&still); err != nil || still != 1 {
		t.Fatalf("the annotation after a comment Delete naming it: %d (%v)", still, err)
	}

	// #1578: the annotation's media. Other bytes, or another version of
	// the asset, are refused with the opaque archival reason; nothing kept.
	current := g.mediaOnA(o)
	for name, media := range map[string]map[string]any{
		"other bytes":     {"version": current["version"], "contentUri": "cas://" + strings.Repeat("cd", 32)},
		"another version": {"version": g.a.url + "/assets/" + o.asset.String() + "/versions/99", "contentUri": current["contentUri"]},
	} {
		bad, badBody := g.annotateOn(o, media, "", name)
		if st := g.post(badBody); st != http.StatusAccepted {
			t.Fatalf("%s receipt: %d", name, st)
		}
		if st, reason := g.settledOnA(bad.ID); st != "rejected" || reason != string(federation.InboxStatusArchivalInvalid) {
			t.Fatalf("%s: %s %s", name, st, reason)
		}
	}
	// A batch delivery of a current annotation is kept.
	batched, batchBody := g.annotate(o, "", "by batch")
	if st, results := g.postBatch(batchBody); st != http.StatusOK || len(results) != 1 || results[0]["status"] != "accepted" {
		t.Fatalf("batch receipt: %d %v", st, results)
	}
	if st, reason := g.settledOnA(batched.ID); st != "processed" {
		t.Fatalf("batch: %s %s", st, reason)
	}
	// Made on version N, delivered after A moved to version N+1 of the
	// same bytes: refused, nothing relabelled; a fresh one on N+1 is kept.
	stale, staleBody := g.annotate(o, "", "made before the move")
	g.moveToSameBytesOnA(o)
	if st := g.post(staleBody); st != http.StatusAccepted {
		t.Fatalf("stale receipt: %d", st)
	}
	if st, reason := g.settledOnA(stale.ID); st != "rejected" || reason != string(federation.InboxStatusArchivalInvalid) {
		t.Fatalf("a stale binding: %s %s", st, reason)
	}
	fresh, freshBody := g.annotate(o, "", "on the new version")
	if st := g.post(freshBody); st != http.StatusAccepted {
		t.Fatalf("fresh receipt: %d", st)
	}
	if st, reason := g.settledOnA(fresh.ID); st != "processed" {
		t.Fatalf("a current binding after the move: %s %s", st, reason)
	}
	var keptVersions []int64
	rows, err := g.a.pool.Query(ctx, `SELECT v.number FROM federation_asset_annotations x JOIN asset_versions v ON v.id = x.asset_version_id
		WHERE x.asset_id = $1 ORDER BY x.received_at`, o.asset)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var n int64
		_ = rows.Scan(&n)
		keptVersions = append(keptVersions, n)
	}
	rows.Close()
	if len(keptVersions) != 4 || keptVersions[3] != keptVersions[0]+1 || keptVersions[2] != keptVersions[0] {
		t.Fatalf("A's kept versions: %v", keptVersions)
	}

	// A lower scope, and an ended grant, refuse.
	lower := g.uploadAsset(pngBytes(t))
	g.sealedOnA(lower)
	g.grantWith(lower, map[string]any{"scope": "comment"})
	low, body5 := g.annotate(lower, "", "only commenting")
	if st := g.post(body5); st != http.StatusAccepted {
		t.Fatalf("receipt: %d", st)
	}
	if st, reason := g.settledOnA(low.ID); st != "rejected" || reason != string(federation.InboxStatusUnsharedObject) {
		t.Fatalf("comment scope: %s %s", st, reason)
	}
	g.revoke(share)
	ended, body6 := g.annotate(o, "", "after the revocation")
	if st := g.post(body6); st != http.StatusAccepted {
		t.Fatalf("receipt: %d", st)
	}
	if st, reason := g.settledOnA(ended.ID); st != "rejected" || reason != string(federation.InboxStatusUnsharedObject) {
		t.Fatalf("ended grant: %s %s", st, reason)
	}
	if n := g.annotationsOnA(o); n != 4 || g.annotationsOnA(lower) != 0 {
		t.Fatalf("A kept %d and %d annotations", n, g.annotationsOnA(lower))
	}
}
