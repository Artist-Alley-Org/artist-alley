// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

package outbox_test

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/outbox"
)

// #1578: a canvas annotation's delivery row must name, as its recipient,
// exactly the envelope's one recipient (the record's announcing actor, its
// signed `to`). A row with another recipient, or none, is refused for good
// at the worker boundary before the send check, the recipient's key, the
// peer's encryption capability or the transport is consulted, on the
// singleton and the batch path alike; the row whose recipient is the
// envelope's is checked and sent sealed to it.
func TestWorker_CanvasAnnotationRecipientIsTheEnvelopes(t *testing.T) {
	pool := openTestPool(t)
	ctx := context.Background()
	var (
		posts  atomic.Int32
		mu     sync.Mutex
		bodies [][]byte
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		posts.Add(1)
		mu.Lock()
		bodies = append(bodies, body)
		mu.Unlock()
		w.WriteHeader(http.StatusAccepted)
	}))
	t.Cleanup(srv.Close)

	var author int64
	if err := pool.QueryRow(ctx, `INSERT INTO "user" (username, fullname, approved) VALUES ($1, 'Annotator', 1) RETURNING ref`,
		"annotator-"+randHex(4)).Scan(&author); err != nil {
		t.Fatal(err)
	}
	var peerID uuid.UUID
	if err := pool.QueryRow(ctx, `INSERT INTO federation_peers (instance_url, display_name, instance_public_key,
		    trust_tier, encryption_policy, enabled, status, handshake_by_user_ref, capabilities)
		 VALUES ($1, 'Origin', '', 'connected', 'plaintext', TRUE, 'connected', $2, '["archival-1"]'::jsonb) RETURNING id`,
		srv.URL, author).Scan(&peerID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		c := context.Background()
		_, _ = pool.Exec(c, `DELETE FROM federation_outbox WHERE peer_id = $1`, peerID)
		_, _ = pool.Exec(c, `DELETE FROM activities WHERE actor_user_ref = $1`, author)
		_, _ = pool.Exec(c, `DELETE FROM federation_peers WHERE id = $1`, peerID)
		_, _ = pool.Exec(c, `DELETE FROM federation_user_keys WHERE user_ref = $1`, author)
		_, _ = pool.Exec(c, `DELETE FROM "user" WHERE ref = $1`, author)
	})
	seedSenderKeypair(t, ctx, pool, author)
	recipientPub, _ := freshRecipientKeypair(t)

	origin := "https://origin-" + randHex(4) + ".example"
	owner := origin + "/users/alice"
	// annotation records one canvas annotation activity of a fresh asset,
	// to the owner, as the emitter writes one.
	annotation := func() uuid.UUID {
		t.Helper()
		asset := uuid.NewString()
		object := origin + "/assets/" + asset
		payload, _ := json.Marshal(map[string]any{
			"target_uri": object, "target_peer_id": peerID.String(), "target_received_asset_id": uuid.NewString(), "target_mature": false,
			"canvas_annotation": json.RawMessage(`{"type":"Annotation","motivation":"commenting","body":{"type":"TextualBody","value":"sealed-text-1578",` +
				`"format":"text/plain"},"target":{"source":"` + origin + `/iiif/3/asset/` + asset + `/manifest.json/canvas/1"}}`),
			"canvas_annotation_media": json.RawMessage(`{"version":"` + object + `/versions/1","contentUri":"cas://` + strings.Repeat("ab", 32) + `"}`),
		})
		var id uuid.UUID
		if err := pool.QueryRow(ctx, `INSERT INTO activities (activity_uri, activity_type, actor_uri, actor_user_ref, object_uri, object_kind, to_uris, payload)
			 VALUES ($1, 'aa:Annotation', $2, $3, $4, 'asset', $5::jsonb, $6::jsonb) RETURNING id`,
			"https://local.example/activities/"+randHex(8), "https://local.example/users/annotator", author, object,
			`["`+owner+`"]`, payload).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	// queue adds one delivery row of activity to the peer for recipient
	// (nil: none), at the unresolved tier the dispatcher stamps.
	queue := func(activity uuid.UUID, recipient *string) uuid.UUID {
		t.Helper()
		var id uuid.UUID
		if err := pool.QueryRow(ctx, `INSERT INTO federation_outbox (activity_id, peer_id, target_user_url, sensitivity)
			 VALUES ($1, $2, $3, 'unresolved') RETURNING id`, activity, peerID, recipient).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	var checks, keys, e2e atomic.Int32
	_, priv, _ := ed25519.GenerateKey(rand.Reader)
	w := outbox.NewWorker(outbox.DeliveryConfig{Interval: time.Hour, BatchSize: 100, RequestTimeout: 5 * time.Second}, pool,
		&outbox.IdentitySigner{PrivateKey: priv, KeyURL: "https://local.example/instance#main-key"},
		func(_ context.Context, id uuid.UUID) (outbox.PeerInfo, error) {
			return outbox.PeerInfo{ID: id, InstanceURL: srv.URL, Enabled: true, Connected: true}, nil
		}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	wireTestActorSigner(t, w)
	w.SetCanvasAnnotationCheck(func(context.Context, uuid.UUID, *int64, string, string, []string, []byte) error {
		checks.Add(1)
		return nil
	})
	w.SetPeerSupportsE2E(func(context.Context, uuid.UUID) bool { e2e.Add(1); return true })
	w.SetRecipientEncKey(func(_ context.Context, actor string) ([]byte, int32, error) {
		keys.Add(1)
		if actor != owner {
			t.Errorf("a sealing key was looked up for %s", actor)
		}
		return recipientPub, 1, nil
	})
	state := func(row uuid.UUID) (string, string) {
		t.Helper()
		var status string
		var last *string
		if err := pool.QueryRow(ctx, `SELECT status, last_error FROM federation_outbox WHERE id = $1`, row).Scan(&status, &last); err != nil {
			t.Fatal(err)
		}
		if last == nil {
			return status, ""
		}
		return status, *last
	}
	untouched := func(what string) {
		t.Helper()
		if n := checks.Load() + keys.Load() + e2e.Load() + posts.Load(); n != 0 {
			t.Fatalf("%s: send check %d, key %d, e2e %d, transport %d calls, want none", what, checks.Load(), keys.Load(), e2e.Load(), posts.Load())
		}
	}
	refusedForGood := func(what string, row uuid.UUID) {
		t.Helper()
		if status, last := state(row); status != "failed" || !strings.Contains(last, "canvas annotation: the delivery recipient") {
			t.Fatalf("%s: %s %q, want failed for good", what, status, last)
		}
	}
	other := origin + "/users/mallory"

	t.Run("singleton: another recipient, then none", func(t *testing.T) {
		row := queue(annotation(), &other)
		w.RunOnce(ctx)
		refusedForGood("another recipient", row)
		untouched("another recipient")
		row = queue(annotation(), nil)
		w.RunOnce(ctx)
		refusedForGood("no recipient", row)
		untouched("no recipient")
	})

	t.Run("batch: another recipient and none, in one round", func(t *testing.T) {
		a, b := queue(annotation(), &other), queue(annotation(), nil)
		w.RunOnce(ctx)
		refusedForGood("batched, another recipient", a)
		refusedForGood("batched, no recipient", b)
		untouched("batched")
	})

	t.Run("the envelope's own recipient is checked and sent sealed", func(t *testing.T) {
		row := queue(annotation(), &owner)
		w.RunOnce(ctx)
		if status, last := state(row); status != "sent" {
			t.Fatalf("the envelope's own recipient: %s %q", status, last)
		}
		if checks.Load() != 1 || keys.Load() != 1 || posts.Load() != 1 {
			t.Fatalf("send check %d, key %d, transport %d calls, want one each", checks.Load(), keys.Load(), posts.Load())
		}
		mu.Lock()
		defer mu.Unlock()
		var env map[string]json.RawMessage
		if err := json.Unmarshal(bodies[0], &env); err != nil {
			t.Fatal(err)
		}
		if _, ok := env["encryption"]; !ok || strings.Contains(string(bodies[0]), "sealed-text-1578") {
			t.Fatalf("sent unsealed: %s", bodies[0])
		}
	})
}
