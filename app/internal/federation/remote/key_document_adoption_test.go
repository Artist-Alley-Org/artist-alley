// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// First-contact key adoption (ADR 0105 O4, v0.12.0) against a live
// database: the first-contact list the resolver captures, with the history
// switch off as by default, gives an actor with no current encryption key
// the document's current key, and nothing else ever does through this
// path. Skips without AA_DB_PASSWORD.

package remote_test

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"testing"

	"github.com/google/uuid"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/inbox"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/remote"
)

// firstContact pins actor's key from a document listing versions and
// returns the adoption-only list it captured.
func firstContact(t *testing.T, fp *fakePeer, r *remote.SigningKeyResolver, key ed25519.PublicKey, actor string, versions ...int) *inbox.PendingKeyList {
	t.Helper()
	fp.setServe(docWithList(key, listMember(versions...)))
	got, p, err := r.SigningKeyWithList(context.Background(), fp.peer, actor)
	if err != nil || !got.PublicKey.Equal(key) {
		t.Fatalf("first contact %s: %v", actor, err)
	}
	vs := make([]int32, len(versions))
	for i, v := range versions {
		vs[i] = int32(v)
	}
	wantAdoptionOnly(t, p, actor, key, got.Lifetime, vs...)
	return p
}

func currentKey(t *testing.T, h *remote.Handler, actor string) (remote.RemoteEncryptionKey, error) {
	t.Helper()
	return h.GetEncryptionKey(context.Background(), actor)
}

func wantCurrent(t *testing.T, h *remote.Handler, actor string, version int) {
	t.Helper()
	k, err := currentKey(t, h, actor)
	if err != nil || k.Version != int32(version) || !bytes.Equal(k.Key[:], listKey(version)) {
		t.Fatalf("%s current key: version %d err %v, want version %d with its bytes", actor, k.Version, err, version)
	}
}

func TestAdoptDocumentKey_BootstrapsOnlyAMissingKey(t *testing.T) {
	ctx := context.Background()
	key, _, _ := ed25519.GenerateKey(rand.Reader)
	fp, r, pool := newSigningFixture(t)
	h := remote.NewHandler(pool, nil, nil)

	alice := fp.srv.URL + "/users/alice"
	p := firstContact(t, fp, r, key, alice, 4, 2)
	if _, err := currentKey(t, h, alice); !errors.Is(err, remote.ErrNoEncryptionKey) {
		t.Fatalf("before adoption: %v, want no key", err)
	}
	adopted, err := h.AdoptDocumentKey(ctx, alice, p.Capture, p.Entries[0])
	if err != nil || !adopted {
		t.Fatalf("adopt: %v %v", adopted, err)
	}
	wantCurrent(t, h, alice, 4)
	noLedger(t, pool, alice)

	// Bootstrap only: a repeat, an older listed version and a newer one
	// change nothing once the actor has a key.
	for name, e := range map[string]federation.EncryptionPublicKeyEntry{
		"the same entry again": p.Entries[0],
		"an older version":     p.Entries[1],
		"a newer version":      {PublicKey: listKey(9), Version: 9},
	} {
		if adopted, err := h.AdoptDocumentKey(ctx, alice, p.Capture, e); err != nil || adopted {
			t.Fatalf("%s: adopted %v err %v", name, adopted, err)
		}
		wantCurrent(t, h, alice, 4)
	}
}

func TestAdoptDocumentKey_NeedsTheCapturedBinding(t *testing.T) {
	ctx := context.Background()
	key, _, _ := ed25519.GenerateKey(rand.Reader)
	fp, r, pool := newSigningFixture(t)
	h := remote.NewHandler(pool, nil, nil)
	bob := fp.srv.URL + "/users/bob"
	p := firstContact(t, fp, r, key, bob, 3)

	otherPin := bytes.Clone(p.Capture.SigningKey)
	otherPin[0] ^= 0xff
	for name, c := range map[string]inbox.VerifiedKeySnapshot{
		"another signing pin": {SigningKey: otherPin, Lifetime: p.Capture.Lifetime, PeerID: p.Capture.PeerID, ReceivedAt: p.Capture.ReceivedAt},
		"another lifetime":    {SigningKey: p.Capture.SigningKey, Lifetime: p.Capture.Lifetime + 1, PeerID: p.Capture.PeerID, ReceivedAt: p.Capture.ReceivedAt},
		"another peer":        {SigningKey: p.Capture.SigningKey, Lifetime: p.Capture.Lifetime, PeerID: uuid.New(), ReceivedAt: p.Capture.ReceivedAt},
	} {
		if adopted, err := h.AdoptDocumentKey(ctx, bob, c, p.Entries[0]); err != nil || adopted {
			t.Fatalf("%s: adopted %v err %v", name, adopted, err)
		}
		if _, err := currentKey(t, h, bob); !errors.Is(err, remote.ErrNoEncryptionKey) {
			t.Fatalf("%s wrote a key: %v", name, err)
		}
	}
	if adopted, err := h.AdoptDocumentKey(ctx, fp.srv.URL+"/users/nobody", p.Capture, p.Entries[0]); err != nil || adopted {
		t.Fatalf("an actor with no row: adopted %v err %v", adopted, err)
	}
	// The binding it was captured under still adopts.
	if adopted, err := h.AdoptDocumentKey(ctx, bob, p.Capture, p.Entries[0]); err != nil || !adopted {
		t.Fatalf("the captured binding: adopted %v err %v", adopted, err)
	}
	wantCurrent(t, h, bob, 3)
}

// An inline advertisement keeps its role: a current key it set is never
// replaced or rolled back by a document key.
func TestAdoptDocumentKey_NeverOverridesAnInlineKey(t *testing.T) {
	ctx := context.Background()
	key, _, _ := ed25519.GenerateKey(rand.Reader)
	fp, r, pool := newSigningFixture(t)
	h := remote.NewHandler(pool, nil, nil)
	carol := fp.srv.URL + "/users/carol"
	p := firstContact(t, fp, r, key, carol, 6)
	if _, _, _, err := h.SetEncryptionKey(ctx, carol, listKey(5), 5, nil); err != nil {
		t.Fatal(err)
	}
	if adopted, err := h.AdoptDocumentKey(ctx, carol, p.Capture, p.Entries[0]); err != nil || adopted {
		t.Fatalf("adopted %v err %v over an inline key", adopted, err)
	}
	wantCurrent(t, h, carol, 5)
}

func TestAdoptDocumentKey_RefusesMalformedInput(t *testing.T) {
	key, _, _ := ed25519.GenerateKey(rand.Reader)
	fp, r, pool := newSigningFixture(t)
	h := remote.NewHandler(pool, nil, nil)
	dave := fp.srv.URL + "/users/dave"
	p := firstContact(t, fp, r, key, dave, 2)
	for name, c := range map[string]struct {
		actor string
		cap   inbox.VerifiedKeySnapshot
		entry federation.EncryptionPublicKeyEntry
	}{
		"no actor":   {"", p.Capture, p.Entries[0]},
		"short key":  {dave, p.Capture, federation.EncryptionPublicKeyEntry{PublicKey: listKey(2)[:31], Version: 2}},
		"version 0":  {dave, p.Capture, federation.EncryptionPublicKeyEntry{PublicKey: listKey(2), Version: 0}},
		"short pin":  {dave, inbox.VerifiedKeySnapshot{SigningKey: p.Capture.SigningKey[:16], Lifetime: p.Capture.Lifetime, PeerID: p.Capture.PeerID}, p.Entries[0]},
		"lifetime 0": {dave, inbox.VerifiedKeySnapshot{SigningKey: p.Capture.SigningKey, Lifetime: 0, PeerID: p.Capture.PeerID}, p.Entries[0]},
	} {
		if adopted, err := h.AdoptDocumentKey(context.Background(), c.actor, c.cap, c.entry); adopted || !errors.Is(err, remote.ErrEncryptionKeyMalformed) {
			t.Fatalf("%s: adopted %v err %v", name, adopted, err)
		}
	}
	if _, err := currentKey(t, h, dave); !errors.Is(err, remote.ErrNoEncryptionKey) {
		t.Fatalf("a malformed input wrote a key: %v", err)
	}
}
