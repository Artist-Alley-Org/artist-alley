// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

package outbox_test

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"fmt"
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

	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation"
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
	// change records a withdrawal of create (an activity id on this
	// instance) of a fresh asset, as the lifecycle emitter writes one: the
	// media and the change, no body.
	change := func(create string) (uuid.UUID, string) {
		t.Helper()
		asset := uuid.NewString()
		object := origin + "/assets/" + asset
		payload, _ := json.Marshal(map[string]any{
			"target_uri": object, "target_peer_id": peerID.String(), "target_received_asset_id": uuid.NewString(), "target_mature": false,
			"canvas_annotation_media":  json.RawMessage(`{"version":"` + object + `/versions/1","contentUri":"cas://` + strings.Repeat("ab", 32) + `"}`),
			"canvas_annotation_change": json.RawMessage(`{"create":"` + create + `","revision":2,"operation":"withdraw"}`),
		})
		uri := "https://local.example/activities/" + randHex(8)
		var id uuid.UUID
		if err := pool.QueryRow(ctx, `INSERT INTO activities (activity_uri, activity_type, actor_uri, actor_user_ref, object_uri, object_kind, to_uris, payload)
			 VALUES ($1, 'aa:Annotation', $2, $3, $4, 'asset', $5::jsonb, $6::jsonb) RETURNING id`,
			uri, "https://local.example/users/annotator", author, object, `["`+owner+`"]`, payload).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id, uri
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
	// checkAnswer is what the send check answers (nil: the activity still
	// holds); checked the activity ids it was asked about.
	var checkedMu sync.Mutex
	var checked []string
	var checkAnswer error
	answer := func(err error) {
		checkedMu.Lock()
		checkAnswer = err
		checkedMu.Unlock()
	}
	_, priv, _ := ed25519.GenerateKey(rand.Reader)
	w := outbox.NewWorker(outbox.DeliveryConfig{Interval: time.Hour, BatchSize: 100, RequestTimeout: 5 * time.Second}, pool,
		&outbox.IdentitySigner{PrivateKey: priv, KeyURL: "https://local.example/instance#main-key"},
		func(_ context.Context, id uuid.UUID) (outbox.PeerInfo, error) {
			return outbox.PeerInfo{ID: id, InstanceURL: srv.URL, Enabled: true, Connected: true}, nil
		}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	wireTestActorSigner(t, w)
	w.SetCanvasAnnotationCheck(func(_ context.Context, _ uuid.UUID, activityURI string, _ *int64, _, _ string, _ []string, _ []byte) error {
		checks.Add(1)
		checkedMu.Lock()
		defer checkedMu.Unlock()
		checked = append(checked, activityURI)
		return checkAnswer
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

	t.Run("a change waiting for its create is deferred, uncounted, then sent sealed", func(t *testing.T) {
		before := posts.Load()
		activity, uri := change("https://local.example/activities/create-" + randHex(6))
		row := queue(activity, &owner)
		answer(fmt.Errorf("%w: canvas annotation: the create is not yet delivered", federation.ErrWaitingForDelivery))
		w.RunOnce(ctx)
		var attempts int
		if err := pool.QueryRow(ctx, `SELECT attempts FROM federation_outbox WHERE id = $1`, row).Scan(&attempts); err != nil {
			t.Fatal(err)
		}
		if status, last := state(row); status != "queued" || attempts != 0 || !strings.Contains(last, "not yet delivered") || posts.Load() != before {
			t.Fatalf("waiting: %s %q after %d attempts, %d posts", status, last, attempts, posts.Load()-before)
		}
		checkedMu.Lock()
		asked := checked[len(checked)-1]
		checkedMu.Unlock()
		if asked != uri {
			t.Fatalf("the send check was asked about %s, want the change %s", asked, uri)
		}
		answer(nil)
		if _, err := pool.Exec(ctx, `UPDATE federation_outbox SET next_attempt_at = now() WHERE id = $1`, row); err != nil {
			t.Fatal(err)
		}
		w.RunOnce(ctx)
		if status, last := state(row); status != "sent" || posts.Load() != before+1 {
			t.Fatalf("once its create was delivered: %s %q", status, last)
		}
		mu.Lock()
		defer mu.Unlock()
		last := bodies[len(bodies)-1]
		if !bytes.Contains(last, []byte(`"encryption"`)) || bytes.Contains(last, []byte(`"withdraw"`)) || !bytes.Contains(last, []byte(uri)) {
			t.Fatalf("the withdrawal was not sent sealed: %s", last)
		}
	})
}

// #1578: a revision or a withdrawal of a canvas annotation goes only where
// its create went: the create must be the same author's own local
// aa:Annotation of the same object, bound to the same peer and addressed to
// the same one recipient, with a delivery row to exactly that peer and
// recipient (read through the dispatcher's batch transaction when there is
// one). A revision also needs the live direct grant at annotate scope; a
// withdrawal does not, but still needs the peer enabled, connected and
// holding archival-1. A change naming no create, another author's, one
// bound elsewhere or one never queued has no recipient.
func TestResolver_CanvasAnnotationChangeRecipient(t *testing.T) {
	for _, enc := range []bool{false, true} {
		r, pool, _, _, ref := newResolverFixture(t, enc)
		withReceivedGrants(r, pool)
		ctx := context.Background()
		host := "https://canvas-changes-" + randHex(4) + ".example"
		var peerA uuid.UUID
		if err := pool.QueryRow(ctx, `INSERT INTO federation_peers (instance_url, display_name, instance_public_key,
			    trust_tier, encryption_policy, enabled, status, handshake_by_user_ref, capabilities)
			 VALUES ($1, 'Asset Peer', '', 'connected', 'plaintext', TRUE, 'connected', $2, '["archival-1"]'::jsonb) RETURNING id`,
			host, ref).Scan(&peerA); err != nil {
			t.Fatal(err)
		}
		owner := host + "/users/alice"
		author := localActorURI(t, pool, ref)
		asset := host + "/assets/" + uuid.NewString()
		var grant uuid.UUID
		if err := pool.QueryRow(ctx, `INSERT INTO federation_inbound_grants (peer_id, grant_activity_uri, grantor_actor_uri, object_kind, object_uri, scope, state)
			 VALUES ($1, $2, $3, 'asset', $4, 'annotate', 'live') RETURNING id`, peerA, asset+"#grant-"+randHex(6), owner, asset).Scan(&grant); err != nil {
			t.Fatal(err)
		}
		var activities []uuid.UUID
		t.Cleanup(func() {
			c := context.Background()
			_, _ = pool.Exec(c, `DELETE FROM federation_outbox WHERE activity_id = ANY($1)`, activities)
			_, _ = pool.Exec(c, `DELETE FROM activities WHERE id = ANY($1)`, activities)
			_, _ = pool.Exec(c, `DELETE FROM federation_inbound_grants WHERE id = $1`, grant)
			_, _ = pool.Exec(c, `DELETE FROM federation_peers WHERE id = $1`, peerA)
		})
		// create records a local aa:Annotation of asset by actorRef (as
		// actorURI) bound to peer and addressed to recipient, its payload
		// extended by extra; queued adds its delivery row to peer.
		create := func(actorRef int64, actorURI string, peer uuid.UUID, recipient string, extra map[string]any) (uuid.UUID, string) {
			t.Helper()
			payload := map[string]any{"target_uri": asset, "target_peer_id": peer.String(),
				"canvas_annotation": map[string]any{"type": "Annotation"}, "canvas_annotation_media": map[string]any{"version": asset + "/versions/1"}}
			for k, v := range extra {
				payload[k] = v
			}
			raw, _ := json.Marshal(payload)
			uri := author[:strings.Index(author, "/users/")] + "/activities/" + uuid.NewString()
			var id uuid.UUID
			if err := pool.QueryRow(ctx, `INSERT INTO activities (activity_uri, activity_type, actor_uri, actor_user_ref, object_uri, object_kind, to_uris, payload)
				 VALUES ($1, 'aa:Annotation', $2, $3, $4, 'asset', jsonb_build_array($5::text), $6::jsonb) RETURNING id`,
				uri, actorURI, actorRef, asset, recipient, raw).Scan(&id); err != nil {
				t.Fatal(err)
			}
			activities = append(activities, id)
			return id, uri
		}
		queued := func(activity uuid.UUID, recipient string) {
			t.Helper()
			if _, err := pool.Exec(ctx, `INSERT INTO federation_outbox (activity_id, peer_id, target_user_url, sensitivity)
				 VALUES ($1, $2, $3, 'unresolved')`, activity, peerA, recipient); err != nil {
				t.Fatal(err)
			}
		}
		resolve := func(createURI, op string) outbox.Result {
			t.Helper()
			got, err := r.Resolve(ctx, outbox.Input{
				Verb: string(federation.ActivityAAAnnotation), TargetKind: "asset",
				TargetURI: asset, TargetPeerID: peerA, RecipientActor: owner,
				AnnotationChange: &federation.ArchivalAnnotationChange{Create: createURI, Revision: 2, Operation: op},
				AuthorRef:        ref, AuthorURI: author, Visibility: outbox.VisibilityPrivate, Sensitivity: outbox.SensitivityUnresolved,
			})
			if err != nil {
				t.Fatal(err)
			}
			return got
		}
		skipped := func(label string, got outbox.Result, want outbox.SkippedReason) {
			t.Helper()
			if !enc {
				want = outbox.SkippedEncryptionRequiredButNotSupported
			}
			if got.Skipped != want || len(got.Recipients) != 0 {
				t.Fatalf("enc=%v %s: skipped=%q recipients=%+v, want %q with none", enc, label, got.Skipped, got.Recipients, want)
			}
		}
		only := func(label string, got outbox.Result) {
			t.Helper()
			if !enc {
				skipped(label, got, "")
				return
			}
			if got.Skipped != "" || len(got.Recipients) != 1 || got.Recipients[0].PeerID != peerA || got.Recipients[0].TargetUserURL != owner {
				t.Fatalf("%s: skipped=%q recipients=%+v, want only peer A to the owner", label, got.Skipped, got.Recipients)
			}
		}
		const revise, withdraw = federation.AnnotationChangeRevise, federation.AnnotationChangeWithdraw

		mine, mineURI := create(ref, author, peerA, owner, nil)
		skipped("a create never queued", resolve(mineURI, revise), outbox.SkippedRecipientSetEmpty)
		skipped("a withdrawal of a create never queued", resolve(mineURI, withdraw), outbox.SkippedRecipientSetEmpty)
		queued(mine, host+"/users/mallory")
		skipped("a create queued to another recipient", resolve(mineURI, revise), outbox.SkippedRecipientSetEmpty)
		queued(mine, owner)
		only("a revision of the author's own queued create", resolve(mineURI, revise))
		only("a withdrawal of it", resolve(mineURI, withdraw))
		skipped("no create named", resolve("", withdraw), outbox.SkippedRecipientSetEmpty)

		var other int64
		if err := pool.QueryRow(ctx, `INSERT INTO "user" (username, fullname, approved) VALUES ($1, 'Other', 1) RETURNING ref`,
			"other-"+randHex(4)).Scan(&other); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM "user" WHERE ref = $1`, other) })
		theirs, theirsURI := create(other, author, peerA, owner, nil)
		queued(theirs, owner)
		skipped("another author's create", resolve(theirsURI, withdraw), outbox.SkippedRecipientSetEmpty)
		elsewhere, elsewhereURI := create(ref, author, uuid.New(), owner, nil)
		queued(elsewhere, owner)
		skipped("a create bound to another peer", resolve(elsewhereURI, withdraw), outbox.SkippedRecipientSetEmpty)
		aChange, aChangeURI := create(ref, author, peerA, owner, map[string]any{federation.CanvasAnnotationChangeKey: map[string]any{"create": mineURI}})
		queued(aChange, owner)
		skipped("a change naming a change", resolve(aChangeURI, withdraw), outbox.SkippedRecipientSetEmpty)

		// The grant ends: a revision has no recipient, a withdrawal still
		// goes where the create went.
		if _, err := pool.Exec(ctx, `UPDATE federation_inbound_grants SET state = 'ended', end_reason = 'revoked', ended_at = now() WHERE id = $1`, grant); err != nil {
			t.Fatal(err)
		}
		skipped("a revision after the grant ended", resolve(mineURI, revise), outbox.SkippedNoReceivedGrant)
		only("a withdrawal after the grant ended", resolve(mineURI, withdraw))
		if _, err := pool.Exec(ctx, `UPDATE federation_peers SET capabilities = '[]'::jsonb WHERE id = $1`, peerA); err != nil {
			t.Fatal(err)
		}
		skipped("a withdrawal without archival-1", resolve(mineURI, withdraw), outbox.SkippedProfileNotNegotiated)
		if _, err := pool.Exec(ctx, `UPDATE federation_peers SET capabilities = '["archival-1"]'::jsonb, enabled = FALSE WHERE id = $1`, peerA); err != nil {
			t.Fatal(err)
		}
		skipped("a withdrawal to a disabled peer", resolve(mineURI, withdraw), outbox.SkippedNoReceivedGrant)
	}
}
