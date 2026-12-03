// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// #1526 stage 10b: per-actor envelope signature verification in
// PostInbox and PostInboxBatch. The fixture's actor
// (<peerURL>/users/alice) has a key the stub resolver returns; every
// test below breaks one link and checks the typed refusal, that
// nothing is stored, and (for the binding check) that no key lookup
// happened at all. #1581: an accepted envelope is stored with the key
// it verified under and that key's actor-row lifetime.

package inbox_test

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/mscrnt/artist-alley/app/internal/federation"
	"github.com/mscrnt/artist-alley/app/internal/federation/inbox"
)

// unsignedLike is a Like exactly as a pre-#1526 sender emits it: the
// structural signature block with the placeholder value.
func (fx *fixture) unsignedLike() []byte {
	env := map[string]any{
		"@context":  federation.ContextV1,
		"type":      "Like",
		"id":        fx.peerURL + "/activities/" + uuid.NewString(),
		"actor":     fx.peerURL + "/users/alice",
		"published": "2026-11-17T08:00:00Z",
		"object":    fx.peerURL + "/posts/" + uuid.NewString(),
		"signature": map[string]string{
			"type":      "Ed25519",
			"publicKey": fx.peerURL + "/users/alice#main-key",
			"value":     "AAAAAAAAAAAA",
		},
	}
	b, err := json.Marshal(env)
	if err != nil {
		fx.t.Fatal(err)
	}
	return b
}

// withField returns envelope b with one top-level field replaced.
func withField(t *testing.T, b []byte, key string, value any) []byte {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	m[key] = value
	out, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

type sigCase struct {
	name       string
	envelope   func(fx *fixture) []byte
	wantStatus int
	wantReason federation.InboxStatus
	// noLookup: refused before the key resolver is consulted.
	noLookup bool
}

func actorSignatureCases() []sigCase {
	return []sigCase{
		{
			name:       "pre-#1526 placeholder signature",
			envelope:   func(fx *fixture) []byte { return fx.unsignedLike() },
			wantStatus: http.StatusBadRequest, wantReason: federation.InboxStatusSigMalformed, noLookup: true,
		},
		{
			name: "payload changed after signing",
			envelope: func(fx *fixture) []byte {
				return withField(fx.t, fx.newPlaintextEnvelope(), "object", fx.peerURL+"/posts/"+uuid.NewString())
			},
			wantStatus: http.StatusUnauthorized, wantReason: federation.InboxStatusSigInvalid,
		},
		{
			name: "signed with another key",
			envelope: func(fx *fixture) []byte {
				_, other, _ := ed25519.GenerateKey(rand.Reader)
				return signEnvelopeWith(fx.t, fx.unsignedLike(), other)
			},
			wantStatus: http.StatusUnauthorized, wantReason: federation.InboxStatusSigInvalid,
		},
		{
			name: "actor on another instance (spoof)",
			envelope: func(fx *fixture) []byte {
				spoof := withField(fx.t, fx.unsignedLike(), "actor", "https://other-instance.example/users/alice")
				spoof = withField(fx.t, spoof, "signature", map[string]string{
					"type": "Ed25519", "publicKey": "https://other-instance.example/users/alice#main-key", "value": "AAAAAAAAAAAA",
				})
				return fx.signEnvelope(spoof)
			},
			wantStatus: http.StatusForbidden, wantReason: federation.InboxStatusUnknownActor, noLookup: true,
		},
		{
			name: "actor path is not /users/<name>",
			envelope: func(fx *fixture) []byte {
				e := withField(fx.t, fx.unsignedLike(), "actor", fx.peerURL+"/users/alice/extra")
				e = withField(fx.t, e, "signature", map[string]string{
					"type": "Ed25519", "publicKey": fx.peerURL + "/users/alice/extra#main-key", "value": "AAAAAAAAAAAA",
				})
				return fx.signEnvelope(e)
			},
			wantStatus: http.StatusForbidden, wantReason: federation.InboxStatusUnknownActor, noLookup: true,
		},
		{
			name: "key id is not the actor's #main-key",
			envelope: func(fx *fixture) []byte {
				signed := fx.newPlaintextEnvelope()
				var m map[string]any
				_ = json.Unmarshal(signed, &m)
				sig := m["signature"].(map[string]any)
				sig["publicKey"] = fx.peerURL + "/users/alice#other-key"
				out, _ := json.Marshal(m)
				return out
			},
			wantStatus: http.StatusUnauthorized, wantReason: federation.InboxStatusUnknownKey, noLookup: true,
		},
		{
			name: "actor without a key on the peer",
			envelope: func(fx *fixture) []byte {
				e := withField(fx.t, fx.unsignedLike(), "actor", fx.peerURL+"/users/ghost")
				e = withField(fx.t, e, "signature", map[string]string{
					"type": "Ed25519", "publicKey": fx.peerURL + "/users/ghost#main-key", "value": "AAAAAAAAAAAA",
				})
				return fx.signEnvelope(e)
			},
			wantStatus: http.StatusUnprocessableEntity, wantReason: federation.InboxStatusUnknownActor,
		},
	}
}

func TestPostInbox_ActorSignature_Refusals(t *testing.T) {
	for _, tc := range actorSignatureCases() {
		t.Run(tc.name, func(t *testing.T) {
			fx := newFixture(t)
			env := tc.envelope(fx)
			id := activityIDOf(t, env)
			before := fx.actorKeys.callCount()

			rr := httptest.NewRecorder()
			fx.handler.PostInbox(rr, fx.newSignedRequest(env))

			if rr.Code != tc.wantStatus {
				t.Errorf("status: got %d want %d; body=%s", rr.Code, tc.wantStatus, rr.Body.String())
			}
			assertReasonInBody(t, rr.Body.Bytes(), tc.wantReason)
			if n := fx.countRows(id); n != 0 {
				t.Errorf("refused envelope stored: %d rows", n)
			}
			if tc.noLookup && fx.actorKeys.callCount() != before {
				t.Errorf("key resolver consulted %d times; the refusal must come first", fx.actorKeys.callCount()-before)
			}
		})
	}
}

func TestPostInboxBatch_ActorSignature_Refusals(t *testing.T) {
	for _, tc := range actorSignatureCases() {
		t.Run(tc.name, func(t *testing.T) {
			fx := newFixture(t)
			good := fx.newPlaintextEnvelope()
			bad := tc.envelope(fx)
			goodID, badID := activityIDOf(t, good), activityIDOf(t, bad)
			before := fx.actorKeys.callCount()

			res := fx.postBatch(good, bad)

			if len(res) != 2 || res[0].Status != "accepted" {
				t.Fatalf("results: %+v (the valid sibling must be accepted)", res)
			}
			if res[1].Status != "rejected" || res[1].Reason != string(tc.wantReason) {
				t.Errorf("bad envelope: %+v, want rejected/%s", res[1], tc.wantReason)
			}
			if fx.countRows(goodID) != 1 || fx.countRows(badID) != 0 {
				t.Errorf("rows: good=%d bad=%d, want 1/0", fx.countRows(goodID), fx.countRows(badID))
			}
			if tc.noLookup && fx.actorKeys.callCount()-before != 1 {
				t.Errorf("key resolver calls: %d, want 1 (the valid sibling only)", fx.actorKeys.callCount()-before)
			}
		})
	}
}

func TestPostInbox_ActorSignature_Valid_Accepted(t *testing.T) {
	fx := newFixture(t)
	env := fx.newPlaintextEnvelope()
	rr := httptest.NewRecorder()
	fx.handler.PostInbox(rr, fx.newSignedRequest(env))
	if rr.Code != http.StatusAccepted {
		t.Fatalf("status: got %d want 202; body=%s", rr.Code, rr.Body.String())
	}
	if fx.countRows(activityIDOf(t, env)) != 1 {
		t.Error("valid envelope not stored")
	}
}

// A key that cannot be obtained right now is retryable and never
// downgrades to accepting the envelope unverified.
func TestPostInbox_ActorKeyTransient_503_NothingStored(t *testing.T) {
	fx := newFixture(t)
	fx.actorKeys.err = errors.New("peer actor document timed out")
	env := fx.newPlaintextEnvelope()
	rr := httptest.NewRecorder()
	fx.handler.PostInbox(rr, fx.newSignedRequest(env))
	if rr.Code != http.StatusServiceUnavailable || rr.Header().Get("Retry-After") == "" {
		t.Errorf("status %d Retry-After %q; want 503 with Retry-After", rr.Code, rr.Header().Get("Retry-After"))
	}
	if fx.countRows(activityIDOf(t, env)) != 0 {
		t.Error("envelope stored without a verified signature")
	}
}

func TestPostInboxBatch_ActorKeyTransient_Whole503(t *testing.T) {
	fx := newFixture(t)
	fx.actorKeys.err = errors.New("peer actor document timed out")
	env := fx.newPlaintextEnvelope()
	rr := fx.postBatchTo(fx.handler, env)
	if rr.Code != http.StatusServiceUnavailable {
		t.Errorf("batch status: got %d want 503; body=%s", rr.Code, rr.Body.String())
	}
	if fx.countRows(activityIDOf(t, env)) != 0 {
		t.Error("envelope stored without a verified signature")
	}
}

// No resolver wired fails closed (retryable), never open.
func TestPostInbox_NoActorKeyResolver_FailsClosed(t *testing.T) {
	fx := newFixture(t)
	h := inbox.NewHandler(inbox.HandlerDeps{
		Pool: fx.q,
		Lookup: &staticPeerLookup{peerID: fx.peerID, peerURL: fx.peerURL, keyID: fx.peerKeyID,
			pubKey: fx.peerPub, enabled: true, connected: true},
	})
	env := fx.newPlaintextEnvelope()
	rr := httptest.NewRecorder()
	h.PostInbox(rr, fx.newSignedRequest(env))
	if rr.Code != http.StatusServiceUnavailable {
		t.Errorf("status: got %d want 503", rr.Code)
	}
	if fx.countRows(activityIDOf(t, env)) != 0 {
		t.Error("stored without verification")
	}
}

// The stored-id answer (#1569) still comes first: a retry of an
// accepted activity is answered from its row even though the retry's
// signature is never re-checked.
func TestPostInbox_StoredIDAnsweredBeforeSignatureCheck(t *testing.T) {
	fx := newFixture(t)
	env := fx.newPlaintextEnvelope()
	rr := httptest.NewRecorder()
	fx.handler.PostInbox(rr, fx.newSignedRequest(env))
	if rr.Code != http.StatusAccepted {
		t.Fatalf("first: %d", rr.Code)
	}
	calls := fx.actorKeys.callCount()
	rr = httptest.NewRecorder()
	fx.handler.PostInbox(rr, fx.newSignedRequest(env))
	if rr.Code != http.StatusOK {
		t.Errorf("replay: got %d want 200", rr.Code)
	}
	if fx.actorKeys.callCount() != calls {
		t.Error("replay consulted the key resolver; the stored-id answer must come first")
	}
}

func TestActorBoundToPeer(t *testing.T) {
	const peer = "https://studio-b.example"
	for _, c := range []struct {
		actor string
		want  bool
	}{
		{"https://studio-b.example/users/alice", true},
		{"https://STUDIO-B.example/users/alice", true},
		{"https://studio-b.example/users/a.b_c-d+e@f", true},
		{"http://studio-b.example/users/alice", false},
		{"https://studio-b.example:8443/users/alice", false},
		{"https://evil.example/users/alice", false},
		{"https://studio-b.example.evil.example/users/alice", false},
		{"https://user@studio-b.example/users/alice", false},
		{"https://studio-b.example/users/alice?x=1", false},
		{"https://studio-b.example/users/alice#main-key", false},
		{"https://studio-b.example/users/al%2Fice", false},
		{"https://studio-b.example/users/", false},
		{"https://studio-b.example/users/alice/outbox", false},
		{"https://studio-b.example/users/by-ref", false},
		{"https://studio-b.example/users/by-username", false},
		{"https://studio-b.example/users/..", false},
		{"https://studio-b.example/posts/alice", false},
		{"https://studio-b.example/users/" + strings.Repeat("a", 129), false},
		{"https://studio-b.example/users/" + strings.Repeat("a", 128), true},
	} {
		if got := inbox.ActorBoundToPeer(peer, c.actor); got != c.want {
			t.Errorf("ActorBoundToPeer(%q) = %v, want %v", c.actor, got, c.want)
		}
	}
	if !inbox.ActorBoundToPeer("http://127.0.0.1:4321/", "http://127.0.0.1:4321/users/bob") {
		t.Error("port-bearing peer URL with trailing slash should bind")
	}
}

// --- #1581: the verified actor key is stored with the envelope ---------

func (fx *fixture) actorPub() ed25519.PublicKey {
	return fx.actorKeys.keys[fx.peerURL+"/users/alice"]
}

// assertCapture checks the stored pair of an activity's row.
func (fx *fixture) assertCapture(activityURI string, lifetime int64) {
	fx.t.Helper()
	row, ok := fx.storedRow(activityURI)
	if !ok {
		fx.t.Fatalf("no row for %s", activityURI)
	}
	if row.VerifiedKeyLifetime == nil || *row.VerifiedKeyLifetime != lifetime || !bytes.Equal(row.VerifiedSigningKey, fx.actorPub()) {
		fx.t.Errorf("%s: stored lifetime %v key match %v, want %d and the verifying key",
			activityURI, row.VerifiedKeyLifetime, bytes.Equal(row.VerifiedSigningKey, fx.actorPub()), lifetime)
	}
}

// assertNoCapture checks that an activity's row has no pair.
func (fx *fixture) assertNoCapture(activityURI string) {
	fx.t.Helper()
	row, ok := fx.storedRow(activityURI)
	if !ok {
		fx.t.Fatalf("no row for %s", activityURI)
	}
	if row.VerifiedKeyLifetime != nil || row.VerifiedSigningKey != nil {
		fx.t.Errorf("%s: stored a capture (%v, %x), want none", activityURI, row.VerifiedKeyLifetime, row.VerifiedSigningKey)
	}
}

func TestPostInbox_StoresVerifiedActorKey_ReplayKeepsIt(t *testing.T) {
	fx := newFixture(t)
	fx.actorKeys.setLifetime(41)
	env := fx.newPlaintextEnvelope()
	id := activityIDOf(t, env)
	if rr := fx.postSingle(env); rr.Code != http.StatusAccepted {
		t.Fatalf("status %d; body=%s", rr.Code, rr.Body.String())
	}
	fx.assertCapture(id, 41)
	// A replay is answered from the stored row; the pin's lifetime has
	// moved on, the stored capture has not.
	fx.actorKeys.setLifetime(42)
	if rr := fx.postSingle(env); rr.Code != http.StatusOK {
		t.Fatalf("replay status %d", rr.Code)
	}
	fx.assertCapture(id, 41)
}

func TestPostInboxBatch_StoresVerifiedActorKey_ReplayKeepsIt(t *testing.T) {
	fx := newFixture(t)
	fx.actorKeys.setLifetime(7)
	a, b := fx.newPlaintextEnvelope(), fx.newPlaintextEnvelope()
	res := fx.postBatch(a, b)
	if len(res) != 2 || res[0].Status != "accepted" || res[1].Status != "accepted" {
		t.Fatalf("results: %+v", res)
	}
	fx.assertCapture(activityIDOf(t, a), 7)
	fx.assertCapture(activityIDOf(t, b), 7)
	fx.actorKeys.setLifetime(8)
	if res := fx.postBatch(a); len(res) != 1 || res[0].Status != "replayed" {
		t.Fatalf("replay: %+v", res)
	}
	fx.assertCapture(activityIDOf(t, a), 7)
}

// hideStoredOnceDB hides the first stored-row lookup of each activity
// id, so a delivery passes stage 7 as if a concurrent first delivery had
// not committed yet, and meets the insert's unique violation instead.
type hideStoredOnceDB struct {
	inner  inbox.DBTX
	mu     sync.Mutex
	hidden map[string]bool
}

func (d *hideStoredOnceDB) Exec(ctx context.Context, sql string, args ...interface{}) (pgconn.CommandTag, error) {
	return d.inner.Exec(ctx, sql, args...)
}

func (d *hideStoredOnceDB) Query(ctx context.Context, sql string, args ...interface{}) (pgx.Rows, error) {
	return d.inner.Query(ctx, sql, args...)
}

func (d *hideStoredOnceDB) QueryRow(ctx context.Context, sql string, args ...interface{}) pgx.Row {
	if strings.Contains(sql, "name: GetInboxByActivityURI ") && len(args) == 1 {
		uri, _ := args[0].(string)
		d.mu.Lock()
		first := !d.hidden[uri]
		d.hidden[uri] = true
		d.mu.Unlock()
		if first {
			return errRow{pgx.ErrNoRows}
		}
	}
	return d.inner.QueryRow(ctx, sql, args...)
}

func (fx *fixture) racingHandler() *inbox.Handler {
	h := inbox.NewHandler(inbox.HandlerDeps{
		Pool: inbox.New(&hideStoredOnceDB{inner: fx.pool, hidden: map[string]bool{}}),
		Lookup: &staticPeerLookup{peerID: fx.peerID, peerURL: fx.peerURL, keyID: fx.peerKeyID,
			pubKey: fx.peerPub, enabled: true, connected: true},
		Logger:      slog.New(slog.NewTextHandler(io.Discard, nil)),
		RejectAudit: fx.rejects.audit,
	})
	h.SetActorKeyResolver(fx.actorKeys)
	return h
}

// A duplicate that reaches the insert (a raced first delivery) is
// answered from the stored row and never replaces its capture, on both
// endpoints.
func TestInbox_RacedDuplicate_KeepsFirstCapture(t *testing.T) {
	fx := newFixture(t)
	fx.actorKeys.setLifetime(5)
	single, batched := fx.newPlaintextEnvelope(), fx.newPlaintextEnvelope()
	if rr := fx.postSingle(single); rr.Code != http.StatusAccepted {
		t.Fatalf("first single: %d", rr.Code)
	}
	if res := fx.postBatch(batched); res[0].Status != "accepted" {
		t.Fatalf("first batch: %+v", res)
	}
	fx.actorKeys.setLifetime(6)
	calls := fx.actorKeys.callCount()

	rr := httptest.NewRecorder()
	fx.racingHandler().PostInbox(rr, fx.newSignedRequest(single))
	if rr.Code != http.StatusOK {
		t.Errorf("raced single: status %d, want 200 from the stored row; body=%s", rr.Code, rr.Body.String())
	}
	brr := fx.postBatchTo(fx.racingHandler(), batched)
	if brr.Code != http.StatusOK || !strings.Contains(brr.Body.String(), `"replayed"`) {
		t.Errorf("raced batch: status %d body=%s, want replayed", brr.Code, brr.Body.String())
	}
	if fx.actorKeys.callCount()-calls != 2 {
		t.Errorf("resolver calls %d, want 2 (both raced deliveries reached stage 10b)", fx.actorKeys.callCount()-calls)
	}
	for _, env := range [][]byte{single, batched} {
		id := activityIDOf(t, env)
		if n := fx.countRows(id); n != 1 {
			t.Errorf("%s: %d rows", id, n)
		}
		fx.assertCapture(id, 5)
	}
}

// An activity recorded as unsupported stores no capture: nothing
// verified-and-accepted is claimed for it.
func TestPostInbox_Unsupported_StoresNoCapture(t *testing.T) {
	fx := newFixture(t)
	env := fx.envelopeOf(federation.ActivityAnnounce, "")
	if rr := fx.postSingle(env); rr.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status %d, want 422", rr.Code)
	}
	fx.assertNoCapture(activityIDOf(t, env))
}

// A resolver that breaks its contract (a lifetime below 1, or a key
// that is not 32 bytes) is a retryable failure: nothing is verified
// against it and nothing is stored.
func TestInbox_InvalidResolverKey_Retryable_NothingStored(t *testing.T) {
	for _, c := range []struct {
		name  string
		spoil func(fx *fixture)
	}{
		{"negative lifetime", func(fx *fixture) { fx.actorKeys.setLifetime(-1) }},
		{"short key", func(fx *fixture) {
			fx.actorKeys.keys[fx.peerURL+"/users/alice"] = fx.actorPub()[:31]
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			fx := newFixture(t)
			c.spoil(fx)
			env := fx.newPlaintextEnvelope()
			rr := fx.postSingle(env)
			if rr.Code != http.StatusServiceUnavailable || rr.Header().Get("Retry-After") == "" {
				t.Errorf("single: status %d Retry-After %q, want 503", rr.Code, rr.Header().Get("Retry-After"))
			}
			if brr := fx.postBatchTo(fx.handler, env); brr.Code != http.StatusServiceUnavailable {
				t.Errorf("batch: status %d, want 503", brr.Code)
			}
			if n := fx.countRows(activityIDOf(t, env)); n != 0 {
				t.Errorf("%d rows stored", n)
			}
		})
	}
}
