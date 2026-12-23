// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// #1526 stage 10b: per-actor envelope signature verification in
// PostInbox and PostInboxBatch. The fixture's actor
// (<peerURL>/users/alice) has a key the stub resolver returns; every
// test below breaks one link and checks the typed refusal, that
// nothing is stored, and (for the binding check) that no key lookup
// happened at all. #1581: an accepted envelope is stored with the key
// it verified under and that key's actor-row lifetime, and (S4) a
// first-contact key list captured for it is applied by the real remote
// list writer right after stage 10b, without changing the envelope's
// answer or storage.

package inbox_test

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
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
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/inbox"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/remote"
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

// --- #1581 S4: first-contact key list application ----------------------

// capturingKeys is a CapturingActorKeyResolver over the fixture's stub:
// SigningKeyWithList returns the stub's answer and, on success, the next
// queued pending list (nil when none), after running hook. It counts the
// calls of each method.
type capturingKeys struct {
	*stubActorKeys
	mu        sync.Mutex
	queue     []*inbox.PendingKeyList
	hook      func(ctx context.Context)
	signing   int
	capturing int
}

func (c *capturingKeys) SigningKey(ctx context.Context, peer inbox.PeerInfo, actorURI string) (inbox.VerifiedActorKey, error) {
	c.mu.Lock()
	c.signing++
	c.mu.Unlock()
	return c.stubActorKeys.SigningKey(ctx, peer, actorURI)
}

func (c *capturingKeys) SigningKeyWithList(ctx context.Context, peer inbox.PeerInfo, actorURI string) (inbox.VerifiedActorKey, *inbox.PendingKeyList, error) {
	c.mu.Lock()
	c.capturing++
	hook := c.hook
	c.mu.Unlock()
	key, err := c.stubActorKeys.SigningKey(ctx, peer, actorURI)
	if err != nil {
		return key, nil, err
	}
	c.mu.Lock()
	var p *inbox.PendingKeyList
	if len(c.queue) > 0 {
		p, c.queue = c.queue[0], c.queue[1:]
	}
	c.mu.Unlock()
	if hook != nil {
		hook(ctx)
	}
	return key, p, nil
}

func (c *capturingKeys) push(p ...*inbox.PendingKeyList) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.queue = append(c.queue, p...)
}

func (c *capturingKeys) counts() (signing, capturing, queued int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.signing, c.capturing, len(c.queue)
}

var _ inbox.CapturingActorKeyResolver = (*capturingKeys)(nil)

// lockedBuffer is a log sink safe for the handler's writes.
type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

type listConflict struct {
	actorURI, peerID string
	version          int32
}

// requestValueKey tags a request context, so a test can see which values
// the applier and the conflict audit inherit.
type requestValueKey struct{}

// seenContext is what a callback's context carried.
type seenContext struct {
	deadline    time.Time
	hasDeadline bool
	value       any
}

func seen(ctx context.Context) seenContext {
	dl, ok := ctx.Deadline()
	return seenContext{deadline: dl, hasDeadline: ok, value: ctx.Value(requestValueKey{})}
}

// keyListFixture is the fixture with its actor pinned on a real
// federation_remote_actors row (the binding the writer locks), a
// capturing resolver, and the real remote list writer behind the inbox
// applier, adapted exactly as the composition root adapts it
// (http.inboxKeyListApplierFor).
type keyListFixture struct {
	*fixture
	actor    string
	lifetime int64
	keys     *capturingKeys
	writer   *remote.Handler
	logs     *lockedBuffer
	applies  atomic.Int32
	// fail, when set, replaces the writer with an isolated failure.
	fail atomic.Bool
	// beforeApply runs inside the applier, before the writer.
	beforeApply func(ctx context.Context)
	mu          sync.Mutex
	conflicts   []listConflict
	// applyCtx and auditCtx record each applier and audit call's context.
	applyCtx []seenContext
	auditCtx []seenContext
}

func newKeyListFixture(t *testing.T) *keyListFixture {
	t.Helper()
	fx := newFixture(t)
	kf := &keyListFixture{fixture: fx, actor: fx.peerURL + "/users/alice", logs: &lockedBuffer{}}
	kid := kf.actor + "#main-key"
	row, err := remote.New(fx.pool).PinRemoteActorSigningKey(t.Context(), remote.PinRemoteActorSigningKeyParams{
		ActorUri: kf.actor, PeerID: pgtype.UUID{Bytes: fx.peerID, Valid: true}, SigningPublicKey: fx.actorPub(), SigningKeyID: &kid,
	})
	if err != nil {
		t.Fatalf("pin: %v", err)
	}
	kf.lifetime = row.KeyLifetime
	fx.actorKeys.setLifetime(kf.lifetime)
	t.Cleanup(func() {
		_, _ = fx.pool.Exec(context.Background(), `DELETE FROM system_config WHERE key = $1`, remote.KeyHistorySwitchKey)
	})
	kf.writer = remote.NewHandler(fx.pool, slog.New(slog.NewTextHandler(io.Discard, nil)), nil)
	kf.keys = &capturingKeys{stubActorKeys: fx.actorKeys}
	fx.handler = kf.wire(inbox.NewHandler(inbox.HandlerDeps{
		Pool: fx.q,
		Lookup: &staticPeerLookup{peerID: fx.peerID, peerURL: fx.peerURL, keyID: fx.peerKeyID,
			pubKey: fx.peerPub, enabled: true, connected: true},
		Logger:      slog.New(slog.NewTextHandler(kf.logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
		RejectAudit: fx.rejects.audit,
	}))
	return kf
}

// wire gives h the capturing resolver and the applier.
func (kf *keyListFixture) wire(h *inbox.Handler) *inbox.Handler {
	h.SetActorKeyResolver(kf.keys)
	h.SetKeyListApplier(kf.apply, kf.audit)
	return h
}

func (kf *keyListFixture) apply(ctx context.Context, p inbox.PendingKeyList) (inbox.KeyListApplyResult, error) {
	kf.applies.Add(1)
	kf.mu.Lock()
	kf.applyCtx = append(kf.applyCtx, seen(ctx))
	kf.mu.Unlock()
	if kf.beforeApply != nil {
		kf.beforeApply(ctx)
	}
	if kf.fail.Load() {
		return inbox.KeyListApplyResult{Outcome: "failed", ErrorClass: "XX000"}, errors.New("injected writer failure")
	}
	res, err := kf.writer.ApplyKeyList(ctx, remote.KeyListApplication{
		ActorURI: p.ActorURI, Capture: p.Capture, Token: p.Token, Entries: p.Entries,
	})
	return inbox.KeyListApplyResult{
		Outcome: string(res.Outcome), Commit: string(res.Commit), ErrorClass: res.ErrorClass,
		CommitErrorClass: res.CommitErrorClass, ConflictVersion: res.ConflictVersion,
	}, err
}

func (kf *keyListFixture) audit(ctx context.Context, actorURI, peerID string, version int32) {
	kf.mu.Lock()
	defer kf.mu.Unlock()
	kf.conflicts = append(kf.conflicts, listConflict{actorURI, peerID, version})
	kf.auditCtx = append(kf.auditCtx, seen(ctx))
}

// lastContexts returns the last applier context and the last audit
// context.
func (kf *keyListFixture) lastContexts() (apply, audit seenContext) {
	kf.mu.Lock()
	defer kf.mu.Unlock()
	if len(kf.applyCtx) > 0 {
		apply = kf.applyCtx[len(kf.applyCtx)-1]
	}
	if len(kf.auditCtx) > 0 {
		audit = kf.auditCtx[len(kf.auditCtx)-1]
	}
	return apply, audit
}

// assertSharedBudget checks that the conflicting list's applier and its
// audit ran on one bounded child of the request context: the same
// deadline, set by the application's own timeout (between start and end,
// plus the budget, so no timeout is waited for), inheriting the request's
// value, and never later than the request's own deadline.
func (kf *keyListFixture) assertSharedBudget(start, end time.Time, value string, parentDeadline time.Time, parentHas bool) {
	kf.t.Helper()
	apply, audit := kf.lastContexts()
	const budget = 5 * time.Second // keyListApplyTimeout
	if !apply.hasDeadline || !audit.hasDeadline || !apply.deadline.Equal(audit.deadline) {
		kf.t.Fatalf("applier deadline %v (%v), audit deadline %v (%v); want one shared deadline",
			apply.deadline, apply.hasDeadline, audit.deadline, audit.hasDeadline)
	}
	if apply.deadline.Before(start.Add(budget)) || apply.deadline.After(end.Add(budget)) {
		kf.t.Fatalf("deadline %v outside [%v, %v]: not the application's own budget", apply.deadline, start.Add(budget), end.Add(budget))
	}
	if apply.value != value || audit.value != value {
		kf.t.Fatalf("request value: applier %v, audit %v; want %q inherited", apply.value, audit.value, value)
	}
	if parentHas && !apply.deadline.Before(parentDeadline) {
		kf.t.Fatalf("child deadline %v not before the request's %v", apply.deadline, parentDeadline)
	}
}

func (kf *keyListFixture) conflictAudits() []listConflict {
	kf.mu.Lock()
	defer kf.mu.Unlock()
	return append([]listConflict(nil), kf.conflicts...)
}

func (kf *keyListFixture) setSwitch(raw string) {
	kf.t.Helper()
	if _, err := kf.pool.Exec(context.Background(), `INSERT INTO system_config (key, value) VALUES ($1, $2::jsonb)
		ON CONFLICT (key) DO UPDATE SET value = EXCLUDED.value`, remote.KeyHistorySwitchKey, raw); err != nil {
		kf.t.Fatal(err)
	}
}

// listKey is a synthetic 32-byte X25519 public key for (tag, v).
func listKey(tag string, v int32) []byte {
	k := make([]byte, 32)
	copy(k, tag)
	k[31] = byte(v)
	return k
}

// pending builds a list as the resolver captures it for the fixture's
// actor: the effective pin, its lifetime, the fixture's peer, a token
// from the real sequence, and entries for versions (highest first).
func (kf *keyListFixture) pending(tag string, versions ...int32) *inbox.PendingKeyList {
	kf.t.Helper()
	var token int64
	if err := kf.pool.QueryRow(context.Background(), `SELECT nextval('federation_remote_encryption_key_list_token_seq')`).Scan(&token); err != nil {
		kf.t.Fatal(err)
	}
	es := make([]federation.EncryptionPublicKeyEntry, len(versions))
	for i, v := range versions {
		es[i] = federation.EncryptionPublicKeyEntry{PublicKey: listKey(tag, v), Version: v}
	}
	return &inbox.PendingKeyList{
		ActorURI: kf.actor,
		Capture: inbox.VerifiedKeySnapshot{SigningKey: bytes.Clone(kf.actorPub()), Lifetime: kf.lifetime,
			PeerID: kf.peerID, ReceivedAt: time.Now().UTC().Truncate(time.Microsecond)},
		Token:   token,
		Entries: es,
	}
}

type ledgerRow struct {
	key    []byte
	source string
	listed bool
	delist bool
}

// ledger reads the actor's observation rows of its lifetime, and its list
// token (0 when no list state).
func (kf *keyListFixture) ledger() (map[int32]ledgerRow, int64) {
	kf.t.Helper()
	ctx := context.Background()
	rs, err := kf.pool.Query(ctx, `SELECT version, public_key, first_source, last_listed_at IS NOT NULL, delisted_at IS NOT NULL
		FROM federation_remote_encryption_key_observations WHERE actor_uri = $1 AND key_lifetime = $2`, kf.actor, kf.lifetime)
	if err != nil {
		kf.t.Fatal(err)
	}
	rows := map[int32]ledgerRow{}
	for rs.Next() {
		var v int32
		var r ledgerRow
		if err := rs.Scan(&v, &r.key, &r.source, &r.listed, &r.delist); err != nil {
			kf.t.Fatal(err)
		}
		rows[v] = r
	}
	rs.Close()
	var token int64
	err = kf.pool.QueryRow(ctx, `SELECT last_list_token FROM federation_remote_encryption_key_lists WHERE actor_uri = $1 AND key_lifetime = $2`,
		kf.actor, kf.lifetime).Scan(&token)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		kf.t.Fatal(err)
	}
	return rows, token
}

// noLedger fails when the actor has any observation or list-state row.
func (kf *keyListFixture) noLedger(when string) {
	kf.t.Helper()
	if rows, token := kf.ledger(); len(rows) != 0 || token != 0 {
		kf.t.Fatalf("%s: ledger rows %d, list token %d; want none", when, len(rows), token)
	}
}

// actorKeyColumns is the actor row's current encryption key and pin,
// which no list application may change.
type actorKeyColumns struct {
	encKey   string
	version  int32
	pin      string
	lifetime int64
}

func (kf *keyListFixture) currentKey() actorKeyColumns {
	kf.t.Helper()
	var key, pin []byte
	var version *int32
	var c actorKeyColumns
	if err := kf.pool.QueryRow(context.Background(), `SELECT encryption_public_key, encryption_public_key_version, signing_public_key, key_lifetime
		FROM federation_remote_actors WHERE actor_uri = $1`, kf.actor).Scan(&key, &version, &pin, &c.lifetime); err != nil {
		kf.t.Fatal(err)
	}
	c.encKey, c.pin = base64.StdEncoding.EncodeToString(key), base64.StdEncoding.EncodeToString(pin)
	if version != nil {
		c.version = *version
	}
	return c
}

// logged reports whether a key_list log line carries outcome.
func (kf *keyListFixture) logged(outcome string) bool {
	for _, l := range strings.Split(kf.logs.String(), "\n") {
		if strings.Contains(l, "msg=inbox.remote_actor.key_list") && strings.Contains(l, "outcome="+outcome+" ") {
			return true
		}
	}
	return false
}

// A captured list is applied once, right after stage 10b, by the real
// writer, on both endpoints; the envelope is answered and stored exactly
// as without it, and only the request whose resolution captured the list
// carries it.
func TestInboxKeyList_SingletonAndBatchApplyAfterStage10b(t *testing.T) {
	kf := newKeyListFixture(t)
	kf.setSwitch(`true`)
	before := kf.currentKey()

	p1 := kf.pending("s", 3, 1)
	kf.keys.push(p1)
	single := kf.newPlaintextEnvelope()
	if rr := kf.postSingle(single); rr.Code != http.StatusAccepted {
		t.Fatalf("single: status %d body=%s", rr.Code, rr.Body.String())
	}
	kf.assertCapture(activityIDOf(t, single), kf.lifetime)
	rows, token := kf.ledger()
	if n := kf.applies.Load(); n != 1 || token != p1.Token || len(rows) != 2 ||
		rows[3].source != "actor_document" || !rows[3].listed || !bytes.Equal(rows[1].key, listKey("s", 1)) {
		t.Fatalf("single application: applies %d token %d (want %d) rows %+v", n, token, p1.Token, rows)
	}

	// Batch: the first envelope's resolution captured a newer list, the
	// second's captured none.
	p2 := kf.pending("s", 4, 3)
	kf.keys.push(p2)
	a, b := kf.newPlaintextEnvelope(), kf.newPlaintextEnvelope()
	if res := kf.postBatch(a, b); res[0].Status != "accepted" || res[1].Status != "accepted" {
		t.Fatalf("batch: %+v", res)
	}
	kf.assertCapture(activityIDOf(t, a), kf.lifetime)
	kf.assertCapture(activityIDOf(t, b), kf.lifetime)
	rows, token = kf.ledger()
	if n := kf.applies.Load(); n != 2 || token != p2.Token || len(rows) != 3 || !rows[4].listed || !rows[1].delist {
		t.Fatalf("batch application: applies %d token %d (want %d) rows %+v", n, token, p2.Token, rows)
	}
	if signing, capturing, queued := kf.keys.counts(); signing != 0 || capturing != 3 || queued != 0 {
		t.Fatalf("resolver calls signing %d capturing %d queued %d; want 0, 3, 0", signing, capturing, queued)
	}
	if after := kf.currentKey(); after != before {
		t.Fatalf("current key or pin changed by a list: %+v -> %+v", before, after)
	}
	logs := kf.logs.String()
	if !kf.logged("applied") || !strings.Contains(logs, "commit=committed") {
		t.Fatalf("no applied log line: %s", logs)
	}
	for _, leak := range []string{kf.actor, base64.StdEncoding.EncodeToString(listKey("s", 4)), base64.StdEncoding.EncodeToString(kf.actorPub())} {
		if strings.Contains(logs, leak) {
			t.Fatalf("log carries %q: %s", leak, logs)
		}
	}
}

// A refused or retryable envelope applies nothing; in a batch, the list a
// refused envelope captured is dropped and its siblings carry none. A
// pending list that does not match the verified binding is dropped at the
// boundary.
func TestInboxKeyList_RefusedRetryableOrMismatchedAppliesNothing(t *testing.T) {
	t.Run("sig_invalid", func(t *testing.T) {
		kf := newKeyListFixture(t)
		kf.setSwitch(`true`)
		_, other, _ := ed25519.GenerateKey(rand.Reader)
		forged := signEnvelopeWith(t, kf.newPlaintextEnvelope(), other)
		kf.keys.push(kf.pending("f", 2))
		if rr := kf.postSingle(forged); rr.Code != http.StatusUnauthorized {
			t.Fatalf("single: status %d, want 401", rr.Code)
		}
		kf.keys.push(kf.pending("f", 2))
		good := kf.newPlaintextEnvelope()
		res := kf.postBatch(forged, good)
		if res[0].Status != "rejected" || res[0].Reason != string(federation.InboxStatusSigInvalid) || res[1].Status != "accepted" {
			t.Fatalf("batch: %+v", res)
		}
		if n := kf.applies.Load(); n != 0 {
			t.Fatalf("applies %d, want 0", n)
		}
		kf.noLedger("after refusals")
	})
	t.Run("transient", func(t *testing.T) {
		kf := newKeyListFixture(t)
		kf.setSwitch(`true`)
		kf.actorKeys.mu.Lock()
		kf.actorKeys.err = errors.New("peer unreachable")
		kf.actorKeys.mu.Unlock()
		kf.keys.push(kf.pending("t", 2))
		env := kf.newPlaintextEnvelope()
		if rr := kf.postSingle(env); rr.Code != http.StatusServiceUnavailable {
			t.Fatalf("single: status %d, want 503", rr.Code)
		}
		if brr := kf.postBatchTo(kf.handler, env); brr.Code != http.StatusServiceUnavailable {
			t.Fatalf("batch: status %d, want 503", brr.Code)
		}
		if n := kf.applies.Load(); n != 0 || kf.countRows(activityIDOf(t, env)) != 0 {
			t.Fatalf("applies %d, rows %d; want none", n, kf.countRows(activityIDOf(t, env)))
		}
		kf.noLedger("after 503s")
	})
	for _, c := range []struct {
		name  string
		spoil func(kf *keyListFixture, p *inbox.PendingKeyList)
	}{
		{"actor", func(kf *keyListFixture, p *inbox.PendingKeyList) { p.ActorURI = kf.peerURL + "/users/bob" }},
		{"peer", func(_ *keyListFixture, p *inbox.PendingKeyList) { p.Capture.PeerID = uuid.New() }},
		{"lifetime", func(_ *keyListFixture, p *inbox.PendingKeyList) { p.Capture.Lifetime++ }},
		{"pin", func(_ *keyListFixture, p *inbox.PendingKeyList) { p.Capture.SigningKey = listKey("pin", 1) }},
	} {
		t.Run("binding "+c.name, func(t *testing.T) {
			kf := newKeyListFixture(t)
			kf.setSwitch(`true`)
			p := kf.pending("b", 2)
			c.spoil(kf, p)
			kf.keys.push(p)
			env := kf.newPlaintextEnvelope()
			if rr := kf.postSingle(env); rr.Code != http.StatusAccepted {
				t.Fatalf("status %d, want 202", rr.Code)
			}
			kf.assertCapture(activityIDOf(t, env), kf.lifetime)
			if n := kf.applies.Load(); n != 0 || !kf.logged("dropped_binding") {
				t.Fatalf("applies %d, dropped_binding logged %v", n, kf.logged("dropped_binding"))
			}
			kf.noLedger("after a mismatched binding")
		})
	}
}

// A request whose context has ended before the application runs none;
// one that ends during it commits nothing.
func TestInboxKeyList_CancellationAppliesNothing(t *testing.T) {
	t.Run("before", func(t *testing.T) {
		kf := newKeyListFixture(t)
		kf.setSwitch(`true`)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		kf.keys.hook = func(context.Context) { cancel() }
		kf.keys.push(kf.pending("c", 2))
		rr := httptest.NewRecorder()
		kf.handler.PostInbox(rr, kf.newSignedRequest(kf.newPlaintextEnvelope()).WithContext(ctx))
		if n := kf.applies.Load(); n != 0 || !kf.logged("skipped_canceled") {
			t.Fatalf("applies %d, skipped_canceled logged %v (status %d)", n, kf.logged("skipped_canceled"), rr.Code)
		}
		kf.noLedger("after a canceled request")
	})
	t.Run("during", func(t *testing.T) {
		kf := newKeyListFixture(t)
		kf.setSwitch(`true`)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		kf.beforeApply = func(context.Context) { cancel() }
		kf.keys.push(kf.pending("c", 2))
		rr := httptest.NewRecorder()
		kf.handler.PostInbox(rr, kf.newSignedRequest(kf.newPlaintextEnvelope()).WithContext(ctx))
		if n := kf.applies.Load(); n != 1 || !kf.logged("failed") {
			t.Fatalf("applies %d, failed logged %v (status %d)", n, kf.logged("failed"), rr.Code)
		}
		kf.noLedger("after a request canceled during the application")
	})
}

// No list, a signing-only resolver, or no applier: nothing is applied,
// and without an applier stage 10b calls SigningKey only.
func TestInboxKeyList_AbsentListAndSigningOnlyFallback(t *testing.T) {
	kf := newKeyListFixture(t)
	kf.setSwitch(`true`)
	if rr := kf.postSingle(kf.newPlaintextEnvelope()); rr.Code != http.StatusAccepted {
		t.Fatalf("no list: status %d", rr.Code)
	}
	if signing, capturing, _ := kf.keys.counts(); signing != 0 || capturing != 1 {
		t.Fatalf("no list: signing %d capturing %d", signing, capturing)
	}

	// A signing-only resolver with the applier set.
	kf.handler.SetActorKeyResolver(kf.actorKeys)
	if rr := kf.postSingle(kf.newPlaintextEnvelope()); rr.Code != http.StatusAccepted {
		t.Fatalf("signing-only resolver: status %d", rr.Code)
	}

	// The capturing resolver without an applier: SigningKey only, the
	// queued list is never taken.
	kf.handler.SetActorKeyResolver(kf.keys)
	kf.handler.SetKeyListApplier(nil, nil)
	kf.keys.push(kf.pending("n", 2))
	env := kf.newPlaintextEnvelope()
	if res := kf.postBatch(env); res[0].Status != "accepted" {
		t.Fatalf("no applier: %+v", res)
	}
	kf.assertCapture(activityIDOf(t, env), kf.lifetime)
	if signing, capturing, queued := kf.keys.counts(); signing != 1 || capturing != 1 || queued != 1 {
		t.Fatalf("no applier: signing %d capturing %d queued %d; want 1, 1, 1", signing, capturing, queued)
	}
	if n := kf.applies.Load(); n != 0 {
		t.Fatalf("applies %d, want 0", n)
	}
	kf.noLedger("without a list or an applier")
}

// A committed application stays through a later refusal or storage
// failure, on both endpoints; an isolated writer failure changes neither
// the answer nor the stored row.
func TestInboxKeyList_CommittedApplicationOutlivesLaterOutcomes(t *testing.T) {
	kf := newKeyListFixture(t)
	kf.setSwitch(`true`)

	p1 := kf.pending("l", 2)
	kf.keys.push(p1)
	announce := kf.envelopeOf(federation.ActivityAnnounce, "")
	if rr := kf.postSingle(announce); rr.Code != http.StatusUnprocessableEntity {
		t.Fatalf("unsupported: status %d, want 422", rr.Code)
	}
	if _, token := kf.ledger(); token != p1.Token {
		t.Fatalf("after a 422: token %d, want %d", token, p1.Token)
	}

	h, db := kf.flakyHandler()
	kf.wire(h)
	db.failRejectedInsert.Store(true)
	p2 := kf.pending("l", 3, 2)
	kf.keys.push(p2)
	rr := httptest.NewRecorder()
	h.PostInbox(rr, kf.newSignedRequest(kf.envelopeOf(federation.ActivityAnnounce, "")))
	if rr.Code < 500 {
		t.Fatalf("store failure: status %d, want 5xx", rr.Code)
	}
	if rows, token := kf.ledger(); token != p2.Token || !rows[3].listed {
		t.Fatalf("after a single 5xx: token %d (want %d) rows %+v", token, p2.Token, rows)
	}
	p3 := kf.pending("l", 4, 3, 2)
	kf.keys.push(p3)
	if brr := kf.postBatchTo(h, kf.envelopeOf(federation.ActivityAnnounce, "")); brr.Code != http.StatusServiceUnavailable {
		t.Fatalf("batch store failure: status %d, want 503", brr.Code)
	}
	if rows, token := kf.ledger(); token != p3.Token || !rows[4].listed {
		t.Fatalf("after a whole-batch 503: token %d (want %d) rows %+v", token, p3.Token, rows)
	}

	// An isolated writer failure: same answers, same stored rows.
	kf.fail.Store(true)
	kf.keys.push(kf.pending("l", 5), kf.pending("l", 5))
	single, batched := kf.newPlaintextEnvelope(), kf.newPlaintextEnvelope()
	if rr := kf.postSingle(single); rr.Code != http.StatusAccepted {
		t.Fatalf("writer failure, single: status %d", rr.Code)
	}
	if res := kf.postBatch(batched); res[0].Status != "accepted" {
		t.Fatalf("writer failure, batch: %+v", res)
	}
	kf.assertCapture(activityIDOf(t, single), kf.lifetime)
	kf.assertCapture(activityIDOf(t, batched), kf.lifetime)
	if rows, token := kf.ledger(); token != p3.Token || len(rows) != 3 || !kf.logged("failed") {
		t.Fatalf("after writer failures: token %d rows %d failed logged %v", token, len(rows), kf.logged("failed"))
	}
	if strings.Contains(kf.logs.String(), "injected writer failure") {
		t.Fatal("raw writer error text logged")
	}
}

// The writer's switch, binding and token checks decide at application
// time: a switch that is off, or turned off between capture and
// application, records nothing; a stale list changes nothing; a
// conflicting list changes nothing and is audited once with the actor,
// peer and conflicting version. None of them changes the answer.
func TestInboxKeyList_SwitchStaleAndConflictAtApplication(t *testing.T) {
	kf := newKeyListFixture(t)
	kf.keys.push(kf.pending("w", 2))
	if rr := kf.postSingle(kf.newPlaintextEnvelope()); rr.Code != http.StatusAccepted || !kf.logged("disabled") {
		t.Fatalf("switch absent: status %d, disabled logged %v", rr.Code, kf.logged("disabled"))
	}
	kf.noLedger("with the switch absent")

	kf.setSwitch(`true`)
	kf.keys.hook = func(context.Context) { kf.setSwitch(`false`) }
	kf.keys.push(kf.pending("w", 2))
	if res := kf.postBatch(kf.newPlaintextEnvelope()); res[0].Status != "accepted" {
		t.Fatalf("switch turned off: %+v", res)
	}
	kf.noLedger("with the switch turned off between capture and application")
	kf.keys.hook = nil

	kf.setSwitch(`true`)
	older := kf.pending("w", 2)
	newer := kf.pending("w", 3, 2)
	kf.keys.push(newer, older)
	if rr := kf.postSingle(kf.newPlaintextEnvelope()); rr.Code != http.StatusAccepted {
		t.Fatalf("newer list: status %d", rr.Code)
	}
	before, token := kf.ledger()
	if rr := kf.postSingle(kf.newPlaintextEnvelope()); rr.Code != http.StatusAccepted || !kf.logged("stale") {
		t.Fatalf("stale list: status %d, stale logged %v", rr.Code, kf.logged("stale"))
	}
	if after, t2 := kf.ledger(); t2 != token || token != newer.Token || len(after) != len(before) {
		t.Fatalf("stale list changed the ledger: token %d -> %d rows %d -> %d", token, t2, len(before), len(after))
	}

	// A conflicting list, in a batch whose request has no deadline: the
	// audit gets the application's own bounded child context.
	conflicting := kf.pending("w", 4, 3)
	conflicting.Entries[1].PublicKey = listKey("other", 3)
	kf.keys.push(conflicting)
	env := kf.newPlaintextEnvelope()
	ctx := context.WithValue(context.Background(), requestValueKey{}, "batch-request")
	start := time.Now()
	brr := httptest.NewRecorder()
	kf.handler.PostInboxBatch(brr, kf.newSignedBatchRequest(env).WithContext(ctx))
	end := time.Now()
	if brr.Code != http.StatusOK || !strings.Contains(brr.Body.String(), `"accepted"`) {
		t.Fatalf("conflict: status %d body=%s", brr.Code, brr.Body.String())
	}
	kf.assertCapture(activityIDOf(t, env), kf.lifetime)
	after, t3 := kf.ledger()
	if t3 != newer.Token || len(after) != 2 || !bytes.Equal(after[3].key, listKey("w", 3)) {
		t.Fatalf("conflict changed the ledger: token %d rows %+v", t3, after)
	}
	got := kf.conflictAudits()
	if len(got) != 1 || got[0] != (listConflict{kf.actor, kf.peerID.String(), 3}) {
		t.Fatalf("conflict audits %+v, want one for version 3", got)
	}
	kf.assertSharedBudget(start, end, "batch-request", time.Time{}, false)

	// Again on the singleton endpoint, under a request deadline later than
	// the budget: the child deadline is still the application's own.
	again := kf.pending("w", 5, 3)
	again.Entries[1].PublicKey = listKey("other", 3)
	kf.keys.push(again)
	single := kf.newPlaintextEnvelope()
	pctx, cancel := context.WithTimeout(context.WithValue(context.Background(), requestValueKey{}, "single-request"), time.Hour)
	defer cancel()
	parentDeadline, _ := pctx.Deadline()
	start = time.Now()
	rr := httptest.NewRecorder()
	kf.handler.PostInbox(rr, kf.newSignedRequest(single).WithContext(pctx))
	end = time.Now()
	if rr.Code != http.StatusAccepted {
		t.Fatalf("second conflict: status %d body=%s", rr.Code, rr.Body.String())
	}
	kf.assertCapture(activityIDOf(t, single), kf.lifetime)
	if after2, t4 := kf.ledger(); t4 != newer.Token || len(after2) != 2 || !bytes.Equal(after2[3].key, listKey("w", 3)) {
		t.Fatalf("second conflict changed the ledger: token %d rows %+v", t4, after2)
	}
	got = kf.conflictAudits()
	if len(got) != 2 || got[1] != (listConflict{kf.actor, kf.peerID.String(), 3}) {
		t.Fatalf("conflict audits %+v, want a second one for version 3", got)
	}
	kf.assertSharedBudget(start, end, "single-request", parentDeadline, true)
	if n := kf.applies.Load(); n != 6 {
		t.Fatalf("applies %d, want 6", n)
	}
}
