// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// Unit tests for the inbound-envelope encryption-key parser
// (Phase 1.22.I-c). Exercises every path through extractEncryptionKey
// + the matching upsertActorBestEffort wiring.

package inbox

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation"
)

func newSilentLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func makeEnvelopeWithEncKey(t *testing.T, raw json.RawMessage) *federation.Envelope {
	t.Helper()
	env := &federation.Envelope{
		Actor: "https://test-peer.local/users/alice",
		Extra: map[string]json.RawMessage{
			federation.PropEncryptionPublicKey: raw,
		},
	}
	return env
}

func randomKeyBytes(t *testing.T) []byte {
	t.Helper()
	k := make([]byte, 32)
	if _, err := rand.Read(k); err != nil {
		t.Fatalf("rand: %v", err)
	}
	return k
}

// --- happy path ---------------------------------------------------

func TestExtractEncryptionKey_ParsesWellFormedBlock(t *testing.T) {
	key := randomKeyBytes(t)
	raw, _ := json.Marshal(map[string]any{
		"type":            federation.TypeX25519PublicKey,
		"publicKeyBase64": base64.StdEncoding.EncodeToString(key),
		"version":         3,
	})
	env := makeEnvelopeWithEncKey(t, raw)

	got := extractEncryptionKey(env, newSilentLogger())
	if got == nil {
		t.Fatalf("got nil, want EncryptionKeyInline")
	}
	if got.Version != 3 {
		t.Errorf("version = %d, want 3", got.Version)
	}
	if !bytes.Equal(got.PublicKey, key) {
		t.Errorf("PublicKey mismatch")
	}
}

func TestExtractEncryptionKey_AcceptsBlockWithoutTypeDiscriminator(t *testing.T) {
	// The discriminator is the forward-compat hook for future
	// algorithms; today omitting it is acceptable and the parser
	// treats it as "the only algorithm we know about, X25519".
	key := randomKeyBytes(t)
	raw, _ := json.Marshal(map[string]any{
		"publicKeyBase64": base64.StdEncoding.EncodeToString(key),
		"version":         1,
	})
	env := makeEnvelopeWithEncKey(t, raw)

	got := extractEncryptionKey(env, newSilentLogger())
	if got == nil {
		t.Fatalf("got nil, want EncryptionKeyInline")
	}
}

// --- absent / malformed paths ------------------------------------

func TestExtractEncryptionKey_NilWhenFieldMissing(t *testing.T) {
	env := &federation.Envelope{Actor: "x", Extra: map[string]json.RawMessage{}}
	if got := extractEncryptionKey(env, newSilentLogger()); got != nil {
		t.Errorf("got %v, want nil for envelope without aa:encryptionPublicKey", got)
	}
}

func TestExtractEncryptionKey_NilOnMalformedJSON(t *testing.T) {
	env := makeEnvelopeWithEncKey(t, json.RawMessage(`{not valid json`))
	if got := extractEncryptionKey(env, newSilentLogger()); got != nil {
		t.Errorf("got %v, want nil for malformed JSON", got)
	}
}

func TestExtractEncryptionKey_NilOnUnknownTypeDiscriminator(t *testing.T) {
	raw, _ := json.Marshal(map[string]any{
		"type":            "aa:UnobtainiumPublicKey",
		"publicKeyBase64": base64.StdEncoding.EncodeToString(randomKeyBytes(t)),
		"version":         1,
	})
	env := makeEnvelopeWithEncKey(t, raw)
	if got := extractEncryptionKey(env, newSilentLogger()); got != nil {
		t.Errorf("got %v, want nil for unknown type", got)
	}
}

func TestExtractEncryptionKey_NilOnVersionZero(t *testing.T) {
	raw, _ := json.Marshal(map[string]any{
		"type":            federation.TypeX25519PublicKey,
		"publicKeyBase64": base64.StdEncoding.EncodeToString(randomKeyBytes(t)),
		"version":         0,
	})
	env := makeEnvelopeWithEncKey(t, raw)
	if got := extractEncryptionKey(env, newSilentLogger()); got != nil {
		t.Errorf("got %v, want nil for version=0", got)
	}
}

func TestExtractEncryptionKey_NilOnNegativeVersion(t *testing.T) {
	raw, _ := json.Marshal(map[string]any{
		"type":            federation.TypeX25519PublicKey,
		"publicKeyBase64": base64.StdEncoding.EncodeToString(randomKeyBytes(t)),
		"version":         -1,
	})
	env := makeEnvelopeWithEncKey(t, raw)
	if got := extractEncryptionKey(env, newSilentLogger()); got != nil {
		t.Errorf("got %v, want nil for negative version", got)
	}
}

func TestExtractEncryptionKey_NilOnBadBase64(t *testing.T) {
	raw, _ := json.Marshal(map[string]any{
		"type":            federation.TypeX25519PublicKey,
		"publicKeyBase64": "!!! not base64 !!!",
		"version":         1,
	})
	env := makeEnvelopeWithEncKey(t, raw)
	if got := extractEncryptionKey(env, newSilentLogger()); got != nil {
		t.Errorf("got %v, want nil for bad base64", got)
	}
}

func TestExtractEncryptionKey_NilOnWrongLength(t *testing.T) {
	for _, badLen := range []int{0, 1, 31, 33, 64} {
		short := make([]byte, badLen)
		raw, _ := json.Marshal(map[string]any{
			"type":            federation.TypeX25519PublicKey,
			"publicKeyBase64": base64.StdEncoding.EncodeToString(short),
			"version":         1,
		})
		env := makeEnvelopeWithEncKey(t, raw)
		if got := extractEncryptionKey(env, newSilentLogger()); got != nil {
			t.Errorf("len=%d: got %v, want nil", badLen, got)
		}
	}
}

// --- upsertActorBestEffort wiring --------------------------------

// fakeUpserter captures the args of every Upsert call.
type fakeUpserter struct {
	calls []fakeUpsertCall
}

type fakeUpsertCall struct {
	ActorURI    string
	PeerID      uuid.UUID
	DisplayName string
	AvatarURL   string
	EncKey      *EncryptionKeyInline
}

func (f *fakeUpserter) Upsert(_ context.Context, actorURI string, peerID uuid.UUID, displayName, avatarURL string, encKey *EncryptionKeyInline) error {
	f.calls = append(f.calls, fakeUpsertCall{
		ActorURI: actorURI, PeerID: peerID, DisplayName: displayName, AvatarURL: avatarURL, EncKey: encKey,
	})
	return nil
}

func TestUpsertActorBestEffort_PassesParsedEncryptionKeyDownstream(t *testing.T) {
	key := randomKeyBytes(t)
	raw, _ := json.Marshal(map[string]any{
		"type":            federation.TypeX25519PublicKey,
		"publicKeyBase64": base64.StdEncoding.EncodeToString(key),
		"version":         2,
	})
	env := &federation.Envelope{
		Actor: "https://test-peer.local/users/alice",
		Extra: map[string]json.RawMessage{
			federation.PropEncryptionPublicKey: raw,
		},
	}
	d := &Dispatcher{logger: newSilentLogger()}
	cache := &fakeUpserter{}
	d.actorCache = cache

	d.upsertActorBestEffort(context.Background(), env, uuid.New(), FederationInbox{})
	if len(cache.calls) != 1 {
		t.Fatalf("got %d calls, want 1", len(cache.calls))
	}
	got := cache.calls[0]
	if got.EncKey == nil {
		t.Fatalf("upserter called with nil EncKey; want parsed key")
	}
	if got.EncKey.Version != 2 {
		t.Errorf("version = %d, want 2", got.EncKey.Version)
	}
	if !bytes.Equal(got.EncKey.PublicKey, key) {
		t.Errorf("PublicKey mismatch")
	}
}

func TestUpsertActorBestEffort_PassesNilEncryptionKeyOnAbsent(t *testing.T) {
	// Envelope without the aa:encryptionPublicKey field — the
	// pre-I-c peer case. Display upsert still fires; EncKey is nil.
	env := &federation.Envelope{
		Actor: "https://test-peer.local/users/alice",
		Extra: map[string]json.RawMessage{},
	}
	d := &Dispatcher{logger: newSilentLogger()}
	cache := &fakeUpserter{}
	d.actorCache = cache

	d.upsertActorBestEffort(context.Background(), env, uuid.New(), FederationInbox{})
	if len(cache.calls) != 1 {
		t.Fatalf("got %d calls, want 1", len(cache.calls))
	}
	if cache.calls[0].EncKey != nil {
		t.Errorf("got %v, want nil EncKey", cache.calls[0].EncKey)
	}
}

// --- stored stage 10b capture beside the parsed key (#1581) -------

// inlineKeyEnvelope is an envelope carrying a well-formed inline key.
func inlineKeyEnvelope(t *testing.T, key []byte, version int32) *federation.Envelope {
	t.Helper()
	raw, err := json.Marshal(map[string]any{
		"type":            federation.TypeX25519PublicKey,
		"publicKeyBase64": base64.StdEncoding.EncodeToString(key),
		"version":         version,
	})
	if err != nil {
		t.Fatal(err)
	}
	return makeEnvelopeWithEncKey(t, raw)
}

// capturedRow is a dispatched inbox row with a complete stored pair.
func capturedRow(t *testing.T, peerID uuid.UUID, lifetime int64, signing []byte, received time.Time) FederationInbox {
	t.Helper()
	return FederationInbox{
		PeerID:              pgtype.UUID{Bytes: peerID, Valid: true},
		ReceivedAt:          pgtype.Timestamptz{Time: received, Valid: true},
		VerifiedKeyLifetime: &lifetime,
		VerifiedSigningKey:  signing,
	}
}

func TestUpsertActorBestEffort_CarriesStoredCaptureWithParsedKey(t *testing.T) {
	key := randomKeyBytes(t)
	signing := randomKeyBytes(t)
	peerID := uuid.New()
	received := time.Date(2026, 12, 3, 10, 40, 28, 123456000, time.UTC)
	row := capturedRow(t, peerID, 42, signing, received)
	want := bytes.Clone(signing)

	d := &Dispatcher{logger: newSilentLogger()}
	cache := &fakeUpserter{}
	d.actorCache = cache
	d.upsertActorBestEffort(context.Background(), inlineKeyEnvelope(t, key, 3), peerID, row)

	if len(cache.calls) != 1 {
		t.Fatalf("got %d calls, want 1", len(cache.calls))
	}
	got := cache.calls[0]
	// The upsert itself is unchanged: same actor, peer, display fields and key.
	if got.ActorURI != "https://test-peer.local/users/alice" || got.PeerID != peerID || got.DisplayName != "" || got.AvatarURL != "" {
		t.Fatalf("upsert args changed: %+v", got)
	}
	if got.EncKey == nil || got.EncKey.Version != 3 || !bytes.Equal(got.EncKey.PublicKey, key) {
		t.Fatalf("parsed key changed: %+v", got.EncKey)
	}
	v := got.EncKey.Verified
	if v == nil {
		t.Fatal("stored capture not carried beside the parsed key")
	}
	if !bytes.Equal(v.SigningKey, want) || v.Lifetime != 42 || v.PeerID != peerID || !v.ReceivedAt.Equal(received) {
		t.Fatalf("snapshot = %+v, want the stored pair, the row's peer and receipt time", v)
	}
	// A copy, not an alias of the row's bytes.
	row.VerifiedSigningKey[0] ^= 0xff
	if !bytes.Equal(v.SigningKey, want) {
		t.Fatal("snapshot aliases the inbox row's signing key bytes")
	}
}

func TestUpsertActorBestEffort_NoStoredCaptureKeepsTodaysKey(t *testing.T) {
	key := randomKeyBytes(t)
	peerID := uuid.New()
	// Both columns NULL: a row stored before 00112, by an older binary,
	// or recorded as unsupported.
	row := FederationInbox{
		PeerID:     pgtype.UUID{Bytes: peerID, Valid: true},
		ReceivedAt: pgtype.Timestamptz{Time: time.Now(), Valid: true},
	}
	d := &Dispatcher{logger: newSilentLogger()}
	cache := &fakeUpserter{}
	d.actorCache = cache
	d.upsertActorBestEffort(context.Background(), inlineKeyEnvelope(t, key, 5), peerID, row)

	if len(cache.calls) != 1 {
		t.Fatalf("got %d calls, want 1", len(cache.calls))
	}
	got := cache.calls[0].EncKey
	if got == nil || got.Version != 5 || !bytes.Equal(got.PublicKey, key) {
		t.Fatalf("parsed key changed: %+v", got)
	}
	if got.Verified != nil {
		t.Fatalf("Verified = %+v, want nil without a stored pair", got.Verified)
	}
}

func TestUpsertActorBestEffort_IncompleteOrInvalidCaptureIsNil(t *testing.T) {
	peerID := uuid.New()
	received := time.Now()
	signing := randomKeyBytes(t)
	zero, neg := int64(0), int64(-1)
	cases := map[string]func(r *FederationInbox){
		"lifetime without key":   func(r *FederationInbox) { r.VerifiedSigningKey = nil },
		"key without lifetime":   func(r *FederationInbox) { r.VerifiedKeyLifetime = nil },
		"zero lifetime":          func(r *FederationInbox) { r.VerifiedKeyLifetime = &zero },
		"negative lifetime":      func(r *FederationInbox) { r.VerifiedKeyLifetime = &neg },
		"short key":              func(r *FederationInbox) { r.VerifiedSigningKey = signing[:31] },
		"long key":               func(r *FederationInbox) { r.VerifiedSigningKey = append(bytes.Clone(signing), 0) },
		"no row peer":            func(r *FederationInbox) { r.PeerID = pgtype.UUID{} },
		"another peer on row":    func(r *FederationInbox) { r.PeerID = pgtype.UUID{Bytes: uuid.New(), Valid: true} },
		"no receipt time on row": func(r *FederationInbox) { r.ReceivedAt = pgtype.Timestamptz{} },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			row := capturedRow(t, peerID, 9, bytes.Clone(signing), received)
			mutate(&row)
			key := randomKeyBytes(t)
			d := &Dispatcher{logger: newSilentLogger()}
			cache := &fakeUpserter{}
			d.actorCache = cache
			d.upsertActorBestEffort(context.Background(), inlineKeyEnvelope(t, key, 2), peerID, row)
			if len(cache.calls) != 1 {
				t.Fatalf("got %d calls, want 1", len(cache.calls))
			}
			got := cache.calls[0].EncKey
			if got == nil || got.Version != 2 || !bytes.Equal(got.PublicKey, key) {
				t.Fatalf("parsed key changed: %+v", got)
			}
			if got.Verified != nil {
				t.Fatalf("Verified = %+v, want nil", got.Verified)
			}
		})
	}
}

func TestUpsertActorBestEffort_CaptureWithoutInlineKeyStaysNil(t *testing.T) {
	// A stored pair alone never produces a key: the upserter gets
	// exactly today's nil when the envelope has no inline key.
	peerID := uuid.New()
	row := capturedRow(t, peerID, 7, randomKeyBytes(t), time.Now())
	env := &federation.Envelope{
		Actor: "https://test-peer.local/users/alice",
		Extra: map[string]json.RawMessage{},
	}
	d := &Dispatcher{logger: newSilentLogger()}
	cache := &fakeUpserter{}
	d.actorCache = cache
	d.upsertActorBestEffort(context.Background(), env, peerID, row)
	if len(cache.calls) != 1 || cache.calls[0].EncKey != nil {
		t.Fatalf("calls = %+v, want one call with nil EncKey", cache.calls)
	}
}
