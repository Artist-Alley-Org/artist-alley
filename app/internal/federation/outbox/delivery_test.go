// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// Delivery worker integration tests per the gold-standard
// "integration: real Postgres + httptest" layer of the test-
// layering requirement. Phase 1.22.D-b-4.
//
// Three paths exercised:
//
//   1. Happy: outbox row → POST → 202 → row.status='sent';
//      delivered_with_key_id captured.
//   2. Transient 5xx: outbox row → POST → 500 → row stays
//      queued + attempts bumped + next_attempt_at scheduled
//      per the §3.4 backoff.
//   3. Terminal 4xx (not 429): outbox row → POST → 401 →
//      row.status='failed'; last_error captured.
//
// Skips without AA_DB_PASSWORD.

package outbox_test

import (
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
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/outbox"
)

// respBody, when given, is the fake inbox's answer body (#73: a refusal's
// JSON); with none the answer has no body.
func newDeliveryFixture(t *testing.T, inboxStatus int, captureBody *[]byte, respBody ...string) (worker *outbox.Worker, peerID uuid.UUID, postID uuid.UUID, grantorRef int64, activityID uuid.UUID, srv *httptest.Server) {
	t.Helper()
	pool := openTestPool(t)
	ctx := context.Background()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	// Fake inbox server: replies with the configured status; the
	// test asserts the worker's state-transition per status code.
	var (
		mu      sync.Mutex
		sigSeen string
	)
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		sigSeen = r.Header.Get("Signature")
		if captureBody != nil {
			*captureBody = body
		}
		mu.Unlock()
		if len(respBody) > 0 {
			w.Header().Set("Content-Type", "application/json")
		}
		w.WriteHeader(inboxStatus)
		for _, b := range respBody {
			_, _ = io.WriteString(w, b)
		}
	}))
	t.Cleanup(srv.Close)

	// Seed user / peer / post / share / activity (+ outbox row).
	username := "delivery-" + randHex(4)
	if err := pool.QueryRow(ctx,
		`INSERT INTO "user" (username, fullname, approved) VALUES ($1, 'Delivery Test', 1) RETURNING ref`,
		username,
	).Scan(&grantorRef); err != nil {
		t.Fatalf("seed user: %v", err)
	}
	if err := pool.QueryRow(ctx,
		`INSERT INTO federation_peers (instance_url, display_name, instance_public_key,
		    trust_tier, encryption_policy, enabled, status, handshake_by_user_ref)
		 VALUES ($1, 'Delivery Peer', '', 'connected', 'plaintext', TRUE, 'connected', $2)
		 RETURNING id`,
		srv.URL, grantorRef,
	).Scan(&peerID); err != nil {
		t.Fatalf("seed peer: %v", err)
	}
	postID = uuid.New()
	if _, err := pool.Exec(ctx,
		`INSERT INTO posts (id, author_user_ref, title, visibility) VALUES ($1, $2, 'Delivery', 'explicit-share')`,
		postID, grantorRef,
	); err != nil {
		t.Fatalf("seed post: %v", err)
	}
	postIDStr := postID.String()
	if err := pool.QueryRow(ctx,
		`INSERT INTO activities (activity_uri, activity_type, actor_uri, actor_user_ref,
		    object_uri, object_kind, object_local_id, to_uris, payload)
		 VALUES ($1, 'Like', $2, $3, $4, 'post', $5, '[]'::jsonb, jsonb_build_object('target_uri', $4::text))
		 RETURNING id`,
		"https://local.example/activities/"+randHex(8),
		"https://local.example/users/alice", grantorRef,
		"https://local.example/posts/"+postIDStr, postIDStr,
	).Scan(&activityID); err != nil {
		t.Fatalf("seed activity: %v", err)
	}
	// One queued outbox row pointing at the activity → peer. Stamped
	// public, as the dispatcher would for a post with no assets; a
	// NULL tier now means unresolved and is refused without
	// encryption (#1525). Policy tests flip it via setSensitivityOnRow.
	if _, err := pool.Exec(ctx,
		`INSERT INTO federation_outbox (activity_id, peer_id, target_user_url, sensitivity)
		 VALUES ($1, $2, $3, 'public')`,
		activityID, peerID,
		"https://"+srv.URL[7:]+"/users/bob",
	); err != nil {
		t.Fatalf("seed outbox: %v", err)
	}

	t.Cleanup(func() {
		c := context.Background()
		_, _ = pool.Exec(c, `DELETE FROM federation_outbox WHERE peer_id = $1`, peerID)
		_, _ = pool.Exec(c, `DELETE FROM activities WHERE id = $1`, activityID)
		_, _ = pool.Exec(c, `DELETE FROM posts WHERE id = $1`, postID)
		_, _ = pool.Exec(c, `DELETE FROM federation_peers WHERE id = $1`, peerID)
		_, _ = pool.Exec(c, `DELETE FROM "user" WHERE ref = $1`, grantorRef)
	})

	// Construct a real signer with a fresh keypair so the
	// HTTP-Sig is well-formed (the fake inbox doesn't verify;
	// we just check the header is set).
	_, priv, _ := ed25519.GenerateKey(rand.Reader)
	signer := &outbox.IdentitySigner{
		PrivateKey: priv,
		KeyURL:     "https://local.example/instance#main-key",
	}

	worker = outbox.NewWorker(
		outbox.DeliveryConfig{
			Interval:       time.Hour, // ticker never fires
			BatchSize:      100,
			RequestTimeout: 5 * time.Second,
		},
		pool,
		signer,
		func(ctx context.Context, id uuid.UUID) (outbox.PeerInfo, error) {
			return outbox.PeerInfo{
				ID: id, InstanceURL: srv.URL,
				Enabled: true, Connected: true,
			}, nil
		},
		logger,
	)
	wireTestActorSigner(t, worker)
	_ = sigSeen // captured by closure; assertion happens via post-RunOnce DB check + body capture
	return worker, peerID, postID, grantorRef, activityID, srv
}

// wireTestActorSigner gives the worker a per-actor signing key
// (#1526): a fresh Ed25519 key returned for every actor, so the
// worker signs exactly as in production. Returns the public key for
// tests that verify the signature.
func wireTestActorSigner(t *testing.T, w *outbox.Worker) ed25519.PublicKey {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	privPEM, err := federation.PrivateKeyToPEM(priv)
	if err != nil {
		t.Fatal(err)
	}
	w.SetActorSigningKey(func(context.Context, int64, string) ([]byte, error) {
		// A copy: the worker zeroes what it is given.
		return append([]byte(nil), privPEM...), nil
	})
	return pub
}

func TestDelivery_HappyPath_2xx_TransitionsToSent(t *testing.T) {
	pool := openTestPool(t)
	worker, _, _, _, activityID, _ := newDeliveryFixture(t, http.StatusAccepted, nil)

	sent, failed, deferred := worker.RunOnce(context.Background())
	if sent != 1 || failed != 0 || deferred != 0 {
		// Print last_error to diagnose.
		var lastErr string
		_ = pool.QueryRow(context.Background(),
			`SELECT last_error FROM federation_outbox WHERE activity_id = $1`,
			activityID,
		).Scan(&lastErr)
		t.Errorf("outcome: sent=%d failed=%d deferred=%d want 1/0/0; last_error=%q", sent, failed, deferred, lastErr)
	}

	var status string
	var sentAt *time.Time
	var keyID *string
	_ = pool.QueryRow(context.Background(),
		`SELECT status, sent_at, delivered_with_key_id
		 FROM federation_outbox WHERE activity_id = $1`,
		activityID,
	).Scan(&status, &sentAt, &keyID)
	if status != "sent" {
		t.Errorf("status: got %q want sent", status)
	}
	if sentAt == nil {
		t.Error("sent_at should be set after delivery")
	}
	if keyID == nil || *keyID == "" {
		t.Error("delivered_with_key_id should be captured")
	}
}

func TestDelivery_Transient5xx_StaysQueuedWithBackoff(t *testing.T) {
	pool := openTestPool(t)
	worker, _, _, _, activityID, _ := newDeliveryFixture(t, http.StatusInternalServerError, nil)

	sent, failed, deferred := worker.RunOnce(context.Background())
	if sent != 0 || failed != 0 || deferred != 1 {
		t.Errorf("outcome: sent=%d failed=%d deferred=%d want 0/0/1", sent, failed, deferred)
	}

	var status string
	var attempts int16
	var nextAt time.Time
	var lastErr string
	_ = pool.QueryRow(context.Background(),
		`SELECT status, attempts, next_attempt_at, last_error
		 FROM federation_outbox WHERE activity_id = $1`,
		activityID,
	).Scan(&status, &attempts, &nextAt, &lastErr)
	if status != "queued" {
		t.Errorf("status: got %q want queued (transient retry)", status)
	}
	if attempts != 1 {
		t.Errorf("attempts: got %d want 1", attempts)
	}
	if nextAt.Before(time.Now()) {
		t.Error("next_attempt_at should be in the future (backoff)")
	}
	if lastErr == "" {
		t.Error("last_error should describe the 500")
	}
}

// A terminal 4xx fails the row at once. #73: its last_error keeps the HTTP
// status and, when the receiver's JSON body names a recognized §12.1 reason
// (or one of conversation-1's two), that exact code; never the receiver's
// message. Any other body falls back to the status alone.
func TestDelivery_Terminal4xx_TransitionsToFailed(t *testing.T) {
	const private = "private detail from the peer"
	for _, c := range []struct {
		name   string
		status int
		body   []string
		reason string // the code kept; "" for the status alone
	}{
		{"no body", http.StatusUnauthorized, nil, ""},
		{"a recognized reason", http.StatusForbidden, []string{`{"error":"` + private + `","reason":"peer_disabled"}`}, "peer_disabled"},
		{"a recognized member reason", http.StatusBadRequest, []string{`{"error":"` + private + `","reason":"unknown_field"}`}, "unknown_field"},
		{"a conversation-1 reason", http.StatusUnprocessableEntity, []string{`{"error":"` + private + `","reason":"audience_refused"}`}, "audience_refused"},
		{"an unknown reason", http.StatusBadRequest, []string{`{"error":"` + private + `","reason":"` + private + `"}`}, ""},
		{"a status that is not a refusal", http.StatusBadRequest, []string{`{"reason":"processed"}`}, ""},
		{"a reason of the wrong shape", http.StatusBadRequest, []string{`{"reason":["sig_invalid"]}`}, ""},
		{"another spelling", http.StatusBadRequest, []string{`{"reason":"SIG_INVALID"}`}, ""},
		{"not JSON", http.StatusBadRequest, []string{"reason: sig_invalid " + private}, ""},
		{"an oversized body", http.StatusBadRequest, []string{`{"reason":"sig_invalid","error":"` + strings.Repeat("x", 5<<10) + `"}`}, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			pool := openTestPool(t)
			worker, _, _, _, activityID, _ := newDeliveryFixture(t, c.status, nil, c.body...)

			sent, failed, deferred := worker.RunOnce(context.Background())
			if sent != 0 || failed != 1 || deferred != 0 {
				t.Errorf("outcome: sent=%d failed=%d deferred=%d want 0/1/0", sent, failed, deferred)
			}

			var status, lastErr string
			var attempts int16
			_ = pool.QueryRow(context.Background(),
				`SELECT status, last_error, attempts FROM federation_outbox WHERE activity_id = $1`,
				activityID,
			).Scan(&status, &lastErr, &attempts)
			if status != "failed" {
				t.Errorf("status: got %q want failed (terminal 4xx)", status)
			}
			if !strings.HasPrefix(lastErr, fmt.Sprintf("HTTP %d from ", c.status)) || !strings.Contains(lastErr, "non-retryable") {
				t.Errorf("last_error %q does not keep the status", lastErr)
			}
			if want := " (reason " + c.reason + ")"; c.reason != "" && !strings.HasSuffix(lastErr, want) {
				t.Errorf("last_error %q, want it to end %q", lastErr, want)
			}
			if c.reason == "" && strings.Contains(lastErr, "reason") {
				t.Errorf("last_error %q names a reason for an unrecognized body", lastErr)
			}
			if strings.Contains(lastErr, private) || strings.Contains(lastErr, "sig_invalid") {
				t.Errorf("last_error %q keeps the peer's own text", lastErr)
			}
		})
	}
}

func TestDelivery_429_TreatedAsTransient(t *testing.T) {
	pool := openTestPool(t)
	worker, _, _, _, activityID, _ := newDeliveryFixture(t, http.StatusTooManyRequests, nil)

	_, _, deferred := worker.RunOnce(context.Background())
	if deferred != 1 {
		t.Errorf("429 should be transient; deferred=%d want 1", deferred)
	}

	var status string
	var attempts int16
	_ = pool.QueryRow(context.Background(),
		`SELECT status, attempts FROM federation_outbox WHERE activity_id = $1`,
		activityID,
	).Scan(&status, &attempts)
	if status != "queued" || attempts != 1 {
		t.Errorf("429 should bump attempts + stay queued; status=%q attempts=%d", status, attempts)
	}
}

func TestDelivery_EnvelopeIsSignedAndWellFormed(t *testing.T) {
	pool := openTestPool(t)
	var capturedBody []byte
	worker, _, _, _, _, srv := newDeliveryFixture(t, http.StatusAccepted, &capturedBody)
	_ = srv

	worker.RunOnce(context.Background())

	if len(capturedBody) == 0 {
		t.Fatal("envelope body not captured")
	}
	// Must parse as JSON with the v1 @context.
	bodyStr := string(capturedBody)
	if !contains(bodyStr, `"@context":"https://artist-alley.org/protocol/v1"`) {
		t.Errorf("envelope @context wrong; body=%s", bodyStr)
	}
	if !contains(bodyStr, `"type":"Like"`) {
		t.Errorf("envelope type wrong; body=%s", bodyStr)
	}
	// Signature block must be present (structural-only per
	// spec §5.6; real crypto verify lands in 1.22.I).
	if !contains(bodyStr, `"signature":{`) {
		t.Errorf("envelope missing signature block; body=%s", bodyStr)
	}
	_ = pool // imported for the QueryRow helper; assertion above is on capture
	_ = pgtype.UUID{}
}

func TestDelivery_TwoQueuedForSamePeer_UseBatchEndpoint(t *testing.T) {
	// Two outbox rows for the same peer → delivery worker
	// fires ONE POST to /federation/inbox/batch with both
	// envelopes. Receiver returns per-envelope status array.
	pool := openTestPool(t)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	var (
		mu          sync.Mutex
		batchHits   int
		singleHits  int
		batchBodies [][]byte
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		switch r.URL.Path {
		case "/federation/inbox/batch":
			batchHits++
			batchBodies = append(batchBodies, body)
			// Parse envelopes and reply with accepted status for each.
			var batch struct {
				Envelopes []struct {
					ID string `json:"id"`
				} `json:"envelopes"`
			}
			_ = json.Unmarshal(body, &batch)
			type result struct {
				ActivityURI string `json:"activity_uri"`
				Status      string `json:"status"`
				Reason      string `json:"reason"`
			}
			out := struct {
				Results []result `json:"results"`
			}{}
			for _, env := range batch.Envelopes {
				out.Results = append(out.Results, result{
					ActivityURI: env.ID, Status: "accepted",
				})
			}
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(out)
		case "/federation/inbox":
			singleHits++
			mu.Unlock()
			w.WriteHeader(http.StatusAccepted)
		default:
			mu.Unlock()
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)

	peerID := seedTwoQueuedForPeer(t, pool, srv.URL)
	worker := newTestBatchWorker(t, pool, srv.URL, logger)

	sent, _, _ := worker.RunOnce(context.Background())
	if sent != 2 {
		t.Errorf("sent count: got %d want 2", sent)
	}

	mu.Lock()
	defer mu.Unlock()
	if batchHits != 1 {
		t.Errorf("batch endpoint hits: got %d want 1 (both envelopes in one POST)", batchHits)
	}
	if singleHits != 0 {
		t.Errorf("singleton endpoint hits: got %d want 0 (everything should've batched)", singleHits)
	}
	if len(batchBodies) == 1 {
		// Confirm both envelopes made it into the batched body.
		var got struct {
			Envelopes []struct{ ID string } `json:"envelopes"`
		}
		_ = json.Unmarshal(batchBodies[0], &got)
		if len(got.Envelopes) != 2 {
			t.Errorf("batch body envelope count: got %d want 2", len(got.Envelopes))
		}
	}

	// Both outbox rows transitioned to 'sent'.
	var n int
	_ = pool.QueryRow(context.Background(),
		`SELECT COUNT(*) FROM federation_outbox WHERE peer_id = $1 AND status = 'sent'`,
		peerID,
	).Scan(&n)
	if n != 2 {
		t.Errorf("federation_outbox sent count: got %d want 2", n)
	}
}

// seedTwoQueuedForPeer seeds a user, a peer at srvURL, a post and two
// Like activities with one queued outbox row each, all for that peer,
// and registers cleanup. Returns the peer id.
func seedTwoQueuedForPeer(t *testing.T, pool *pgxpool.Pool, srvURL string) uuid.UUID {
	t.Helper()
	ctx := context.Background()
	// Seed user / peer / post + 2 activities + 2 outbox rows.
	username := "delivery-batch-" + randHex(4)
	var grantorRef int64
	if err := pool.QueryRow(ctx,
		`INSERT INTO "user" (username, fullname, approved) VALUES ($1, 'Delivery Batch Test', 1) RETURNING ref`,
		username,
	).Scan(&grantorRef); err != nil {
		t.Fatalf("seed user: %v", err)
	}
	var peerID uuid.UUID
	if err := pool.QueryRow(ctx,
		`INSERT INTO federation_peers (instance_url, display_name, instance_public_key,
		    trust_tier, encryption_policy, enabled, status, handshake_by_user_ref)
		 VALUES ($1, 'Delivery Batch Peer', '', 'connected', 'plaintext', TRUE, 'connected', $2)
		 RETURNING id`,
		srvURL, grantorRef,
	).Scan(&peerID); err != nil {
		t.Fatalf("seed peer: %v", err)
	}
	postID := uuid.New()
	if _, err := pool.Exec(ctx,
		`INSERT INTO posts (id, author_user_ref, title, visibility) VALUES ($1, $2, 'Batch', 'explicit-share')`,
		postID, grantorRef,
	); err != nil {
		t.Fatalf("seed post: %v", err)
	}
	postIDStr := postID.String()
	// Two activities + two outbox rows targeting the same peer.
	for i := 0; i < 2; i++ {
		var activityID uuid.UUID
		if err := pool.QueryRow(ctx,
			`INSERT INTO activities (activity_uri, activity_type, actor_uri, actor_user_ref,
			    object_uri, object_kind, object_local_id, to_uris, payload)
			 VALUES ($1, 'Like', $2, $3, $4, 'post', $5, '[]'::jsonb, jsonb_build_object('target_uri', $4::text))
			 RETURNING id`,
			"https://local.example/activities/"+randHex(8),
			"https://local.example/users/alice", grantorRef,
			"https://local.example/posts/"+postIDStr, postIDStr,
		).Scan(&activityID); err != nil {
			t.Fatalf("seed activity: %v", err)
		}
		if _, err := pool.Exec(ctx,
			`INSERT INTO federation_outbox (activity_id, peer_id, target_user_url, sensitivity)
			 VALUES ($1, $2, $3, 'public')`,
			activityID, peerID,
			"https://"+srvURL[7:]+"/users/bob",
		); err != nil {
			t.Fatalf("seed outbox: %v", err)
		}
	}

	t.Cleanup(func() {
		c := context.Background()
		_, _ = pool.Exec(c, `DELETE FROM federation_outbox WHERE peer_id = $1`, peerID)
		_, _ = pool.Exec(c, `DELETE FROM activities WHERE actor_user_ref = $1`, grantorRef)
		_, _ = pool.Exec(c, `DELETE FROM posts WHERE id = $1`, postID)
		_, _ = pool.Exec(c, `DELETE FROM federation_peers WHERE id = $1`, peerID)
		_, _ = pool.Exec(c, `DELETE FROM "user" WHERE ref = $1`, grantorRef)
	})

	return peerID
}

// newTestBatchWorker builds a delivery worker whose only peer is srvURL.
func newTestBatchWorker(t *testing.T, pool *pgxpool.Pool, srvURL string, logger *slog.Logger) *outbox.Worker {
	t.Helper()
	_, priv, _ := ed25519.GenerateKey(rand.Reader)
	signer := &outbox.IdentitySigner{
		PrivateKey: priv,
		KeyURL:     "https://local.example/instance#main-key",
	}
	worker := outbox.NewWorker(
		outbox.DeliveryConfig{Interval: time.Hour, BatchSize: 100, RequestTimeout: 5 * time.Second},
		pool, signer,
		func(_ context.Context, id uuid.UUID) (outbox.PeerInfo, error) {
			return outbox.PeerInfo{ID: id, InstanceURL: srvURL, Enabled: true, Connected: true}, nil
		},
		logger,
	)
	wireTestActorSigner(t, worker)

	return worker
}

// TestDelivery_Batch_503Retried_UnsupportedFinal pins the sender half of
// #1569: a whole-batch 503 (the receiver could not store an envelope)
// leaves every row queued for retry, and a per-envelope
// rejected/unsupported_activity result is final.
func TestDelivery_Batch_503Retried_UnsupportedFinal(t *testing.T) {
	pool := openTestPool(t)
	ctx := context.Background()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	var mu sync.Mutex
	unavailable := true
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		defer mu.Unlock()
		if r.URL.Path != "/federation/inbox/batch" {
			http.NotFound(w, r)
			return
		}
		if unavailable {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"error":"temporarily unable to store an envelope; retry the batch"}`))
			return
		}
		var batch struct {
			Envelopes []struct {
				ID string `json:"id"`
			} `json:"envelopes"`
		}
		_ = json.Unmarshal(body, &batch)
		type result struct {
			ActivityURI string `json:"activity_uri"`
			Status      string `json:"status"`
			Reason      string `json:"reason"`
		}
		var out struct {
			Results []result `json:"results"`
		}
		for i, env := range batch.Envelopes {
			res := result{ActivityURI: env.ID, Status: "accepted"}
			if i == 0 {
				res = result{ActivityURI: env.ID, Status: "rejected", Reason: "unsupported_activity"}
			}
			out.Results = append(out.Results, res)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(out)
	}))
	t.Cleanup(srv.Close)

	peerID := seedTwoQueuedForPeer(t, pool, srv.URL)
	worker := newTestBatchWorker(t, pool, srv.URL, logger)

	// 1. 503: both rows deferred, still queued, one attempt recorded.
	sent, failed, deferred := worker.RunOnce(ctx)
	if sent != 0 || failed != 0 || deferred != 2 {
		t.Fatalf("503 tick: sent=%d failed=%d deferred=%d want 0/0/2", sent, failed, deferred)
	}
	var queued, attempts int
	if err := pool.QueryRow(ctx,
		`SELECT COUNT(*) FILTER (WHERE status = 'queued'), COALESCE(SUM(attempts), 0)
		   FROM federation_outbox WHERE peer_id = $1`, peerID,
	).Scan(&queued, &attempts); err != nil {
		t.Fatal(err)
	}
	if queued != 2 || attempts != 2 {
		t.Fatalf("after 503: queued=%d attempts=%d want 2/2 (retryable, not failed)", queued, attempts)
	}

	// 2. Retry (made due now): the unsupported one is final, the
	// other is sent.
	if _, err := pool.Exec(ctx,
		`UPDATE federation_outbox SET next_attempt_at = NOW() WHERE peer_id = $1`, peerID); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	unavailable = false
	mu.Unlock()
	sent, failed, deferred = worker.RunOnce(ctx)
	if sent != 1 || failed != 1 || deferred != 0 {
		t.Fatalf("retry tick: sent=%d failed=%d deferred=%d want 1/1/0", sent, failed, deferred)
	}
	var failedErr string
	if err := pool.QueryRow(ctx,
		`SELECT last_error FROM federation_outbox WHERE peer_id = $1 AND status = 'failed'`, peerID,
	).Scan(&failedErr); err != nil {
		t.Fatalf("failed row: %v", err)
	}
	if !contains(failedErr, "unsupported_activity") {
		t.Errorf("failed row last_error %q should name unsupported_activity", failedErr)
	}
}

// #73: a batch entry rejected with a recognized reason keeps that code (a
// conversation-1 one included, which federation.KnownInboxStatuses does not
// list); one rejected with anything else keeps a fixed fallback, never the
// peer's text. Both rows are final, as before.
func TestDelivery_Batch_RejectedReasonKeptOnlyWhenRecognized(t *testing.T) {
	pool := openTestPool(t)
	ctx := context.Background()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	const private = "private detail from the peer"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var batch struct {
			Envelopes []struct {
				ID string `json:"id"`
			} `json:"envelopes"`
		}
		_ = json.Unmarshal(body, &batch)
		type result struct {
			ActivityURI string `json:"activity_uri"`
			Status      string `json:"status"`
			Reason      string `json:"reason"`
		}
		var out struct {
			Results []result `json:"results"`
		}
		for i, env := range batch.Envelopes {
			reason := "audience_refused"
			if i > 0 {
				reason = private
			}
			out.Results = append(out.Results, result{ActivityURI: env.ID, Status: "rejected", Reason: reason})
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(out)
	}))
	t.Cleanup(srv.Close)
	peerID := seedTwoQueuedForPeer(t, pool, srv.URL)
	worker := newTestBatchWorker(t, pool, srv.URL, logger)

	if sent, failed, deferred := worker.RunOnce(ctx); sent != 0 || failed != 2 || deferred != 0 {
		t.Fatalf("outcome: sent=%d failed=%d deferred=%d want 0/2/0", sent, failed, deferred)
	}
	rows, err := pool.Query(ctx, `SELECT last_error FROM federation_outbox WHERE peer_id = $1 AND status = 'failed' ORDER BY last_error`, peerID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var got []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			t.Fatal(err)
		}
		got = append(got, s)
	}
	if want := []string{"receiver rejected: audience_refused", "receiver rejected: unrecognized reason"}; fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("failed rows' last_error %q, want %q", got, want)
	}
}

func contains(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}

// One activity queued to one peer under two shares (#1608, 00124: two
// grantors' peer-wide shares of the post), beside another activity to the
// same peer: the worker batches them in queue order, at most 50 per
// request, never two rows of one activity in one request (the receiver
// answers per activity id), and each row is acknowledged by its own
// result and marked sent.
func TestDelivery_Batch_OneActivityTwoAssociations_SeparateRequests(t *testing.T) {
	pool := openTestPool(t)
	ctx := context.Background()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	var (
		mu     sync.Mutex
		bodies [][]string
		single int
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		defer mu.Unlock()
		if r.URL.Path != "/federation/inbox/batch" {
			single++
			w.WriteHeader(http.StatusAccepted)
			return
		}
		var batch struct {
			Envelopes []struct {
				ID string `json:"id"`
			} `json:"envelopes"`
		}
		_ = json.Unmarshal(body, &batch)
		type result struct {
			ActivityURI string `json:"activity_uri"`
			Status      string `json:"status"`
		}
		var ids []string
		out := struct {
			Results []result `json:"results"`
		}{}
		for _, env := range batch.Envelopes {
			ids = append(ids, env.ID)
			out.Results = append(out.Results, result{ActivityURI: env.ID, Status: "accepted"})
		}
		bodies = append(bodies, ids)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(out)
	}))
	t.Cleanup(srv.Close)

	var g1, g2 int64
	for _, ref := range []*int64{&g1, &g2} {
		if err := pool.QueryRow(ctx, `INSERT INTO "user" (username, fullname, approved) VALUES ($1, 'Assoc Batch', 1) RETURNING ref`,
			"assoc-batch-"+randHex(4)).Scan(ref); err != nil {
			t.Fatal(err)
		}
	}
	var peerID uuid.UUID
	if err := pool.QueryRow(ctx, `INSERT INTO federation_peers (instance_url, display_name, instance_public_key,
		    trust_tier, encryption_policy, enabled, status, handshake_by_user_ref)
		 VALUES ($1, 'Assoc Batch Peer', '', 'connected', 'plaintext', TRUE, 'connected', $2) RETURNING id`, srv.URL, g1).Scan(&peerID); err != nil {
		t.Fatal(err)
	}
	postID := uuid.New()
	if _, err := pool.Exec(ctx, `INSERT INTO posts (id, author_user_ref, title, visibility) VALUES ($1, $2, 'Assoc Batch', 'public')`, postID, g1); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		c := context.Background()
		_, _ = pool.Exec(c, `DELETE FROM federation_conversation_deliveries WHERE peer_id = $1`, peerID)
		_, _ = pool.Exec(c, `DELETE FROM federation_outbox WHERE peer_id = $1`, peerID)
		_, _ = pool.Exec(c, `DELETE FROM federation_shares WHERE peer_id = $1`, peerID)
		_, _ = pool.Exec(c, `DELETE FROM activities WHERE actor_user_ref IN ($1, $2)`, g1, g2)
		_, _ = pool.Exec(c, `DELETE FROM posts WHERE id = $1`, postID)
		_, _ = pool.Exec(c, `DELETE FROM federation_peers WHERE id = $1`, peerID)
		_, _ = pool.Exec(c, `DELETE FROM "user" WHERE ref IN ($1, $2)`, g1, g2)
	})
	postURI := "https://local.example/posts/" + postID.String()
	activity := func(actor int64, typ string) (uuid.UUID, string) {
		t.Helper()
		uri := "https://local.example/activities/" + uuid.NewString()
		var id uuid.UUID
		if err := pool.QueryRow(ctx, `INSERT INTO activities (activity_uri, activity_type, actor_uri, actor_user_ref,
			    object_uri, object_kind, object_local_id, to_uris, payload)
			 VALUES ($1, $2, 'https://local.example/users/alice', $3, $4, 'post', $5, '[]'::jsonb, jsonb_build_object('target_uri', $4::text))
			 RETURNING id`, uri, typ, actor, postURI, postID.String()).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id, uri
	}
	share := func(grantor int64) (uuid.UUID, string) {
		t.Helper()
		act, uri := activity(grantor, "aa:Share")
		var id uuid.UUID
		if err := pool.QueryRow(ctx, `INSERT INTO federation_shares (grantor_user_ref, object_kind, object_id, peer_id, scope, granted_activity_id)
			 VALUES ($1, 'post', $2, $3, 'comment', $4) RETURNING id`, grantor, postID, peerID, act).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id, uri
	}
	s1, a1 := share(g1)
	s2, a2 := share(g2)
	// The share activities themselves are not queued here.
	liked, likedURI := activity(g1, "Like")
	other, otherURI := activity(g1, "Like")
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	sen := "public"
	for _, e := range []struct {
		act uuid.UUID
		rec outbox.Recipient
	}{
		{liked, outbox.Recipient{PeerID: peerID, Scope: "comment", Conversation: &outbox.ConversationRoute{ShareID: s1, AudienceURI: a1}}},
		{liked, outbox.Recipient{PeerID: peerID, Scope: "comment", Conversation: &outbox.ConversationRoute{ShareID: s2, AudienceURI: a2}}},
		{other, outbox.Recipient{PeerID: peerID}},
	} {
		if err := outbox.EnqueueRecipient(ctx, outbox.New(tx), tx, pgtype.UUID{Bytes: e.act, Valid: true}, e.rec, &sen); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	var queued int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM federation_outbox WHERE peer_id = $1 AND status = 'queued'`, peerID).Scan(&queued); err != nil || queued != 3 {
		t.Fatalf("%d queued rows (%v); want 3", queued, err)
	}

	worker := newTestBatchWorker(t, pool, srv.URL, logger)
	sent, _, _ := worker.RunOnce(ctx)
	if sent != 3 {
		t.Fatalf("sent %d rows; want 3", sent)
	}
	mu.Lock()
	defer mu.Unlock()
	if single != 0 {
		t.Fatalf("%d singleton requests; want every row batched", single)
	}
	counts := map[string]int{}
	for _, ids := range bodies {
		if len(ids) == 0 || len(ids) > 50 {
			t.Fatalf("a batch of %d envelopes", len(ids))
		}
		seen := map[string]bool{}
		for _, id := range ids {
			if seen[id] {
				t.Fatalf("one request carries %s twice: %v", id, bodies)
			}
			seen[id] = true
			counts[id]++
		}
	}
	if len(bodies) < 2 || counts[likedURI] != 2 || counts[otherURI] != 1 || len(counts) != 2 {
		t.Fatalf("requests %v; want the activity's two rows in two requests and the other once", bodies)
	}
	var sentRows int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM federation_outbox WHERE peer_id = $1 AND status = 'sent' AND sent_at IS NOT NULL`, peerID).Scan(&sentRows); err != nil || sentRows != 3 {
		t.Fatalf("%d rows marked sent (%v); want each of the 3 acknowledged by its own result", sentRows, err)
	}
}
