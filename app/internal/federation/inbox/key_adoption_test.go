// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// First-contact key adoption (ADR 0105 O4, v0.12.0) through the inbox
// endpoints and the real remote writer: a list captured at first contact
// gives an actor with no current encryption key the list's current key,
// only after the envelope passed stage 10b and only under the binding it
// was captured with; with the history switch off (token 0) the ledger
// stays untouched. Skips without a database.

package inbox_test

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/inbox"
)

// adoptionFixture wires the real AdoptDocumentKey as kf's adopter and
// counts its calls.
func adoptionFixture(t *testing.T) (*keyListFixture, *int) {
	t.Helper()
	kf := newKeyListFixture(t)
	calls := new(int)
	kf.handler.SetKeyAdopter(func(ctx context.Context, p inbox.PendingKeyList) (bool, error) {
		kf.mu.Lock()
		*calls++
		kf.mu.Unlock()
		return kf.writer.AdoptDocumentKey(ctx, p.ActorURI, p.Capture, p.Entries[0])
	})
	return kf, calls
}

// adoptionOnly is kf.pending without a token, as the resolver captures a
// list with the history switch off.
func adoptionOnly(kf *keyListFixture, tag string, versions ...int32) *inbox.PendingKeyList {
	p := kf.pending(tag, versions...)
	p.Token = 0
	return p
}

func adoptionLogged(kf *keyListFixture, outcome string) bool {
	for _, l := range strings.Split(kf.logs.String(), "\n") {
		if strings.Contains(l, "msg=inbox.remote_actor.key_adoption") && strings.Contains(l, "outcome="+outcome) {
			return true
		}
	}
	return false
}

func wantKey(t *testing.T, kf *keyListFixture, tag string, version int32) {
	t.Helper()
	c := kf.currentKey()
	if c.version != version || c.encKey != base64.StdEncoding.EncodeToString(listKey(tag, version)) {
		t.Fatalf("current key version %d, want %d with the list's bytes", c.version, version)
	}
}

func wantNoKey(t *testing.T, kf *keyListFixture) {
	t.Helper()
	if c := kf.currentKey(); c.version != 0 || c.encKey != "" {
		t.Fatalf("current key version %d, want none", c.version)
	}
}

// With the switch off (the default), the first contact's list is adopted
// after stage 10b, on the singleton endpoint, and never recorded; a later
// list on the batch endpoint changes nothing (bootstrap only).
func TestInboxKeyAdoption_AdoptsAfterStage10bWithoutTheLedger(t *testing.T) {
	kf, calls := adoptionFixture(t)
	kf.keys.push(adoptionOnly(kf, "a", 4, 2))
	env := kf.newPlaintextEnvelope()
	if rr := kf.postSingle(env); rr.Code != http.StatusAccepted {
		t.Fatalf("single: status %d", rr.Code)
	}
	kf.assertCapture(activityIDOf(t, env), kf.lifetime)
	wantKey(t, kf, "a", 4)
	if n := kf.applies.Load(); n != 0 || *calls != 1 || !adoptionLogged(kf, "adopted") {
		t.Fatalf("ledger applies %d (want 0), adoptions %d (want 1), adopted logged %v", n, *calls, adoptionLogged(kf, "adopted"))
	}
	kf.noLedger("after an adoption with the switch off")

	kf.keys.push(adoptionOnly(kf, "z", 7))
	if res := kf.postBatch(kf.newPlaintextEnvelope()); res[0].Status != "accepted" {
		t.Fatalf("batch: %+v", res)
	}
	wantKey(t, kf, "a", 4)
	if *calls != 2 || !adoptionLogged(kf, "kept") {
		t.Fatalf("adoptions %d (want 2), kept logged %v", *calls, adoptionLogged(kf, "kept"))
	}
}

// With the switch on, the same list is both recorded and adopted.
func TestInboxKeyAdoption_WithTheLedgerOn(t *testing.T) {
	kf, calls := adoptionFixture(t)
	kf.setSwitch(`true`)
	p := kf.pending("l", 3)
	kf.keys.push(p)
	if res := kf.postBatch(kf.newPlaintextEnvelope()); res[0].Status != "accepted" {
		t.Fatalf("batch: %+v", res)
	}
	if rows, token := kf.ledger(); token != p.Token || !rows[3].listed {
		t.Fatalf("ledger token %d (want %d) rows %+v", token, p.Token, rows)
	}
	wantKey(t, kf, "l", 3)
	if n := kf.applies.Load(); n != 1 || *calls != 1 {
		t.Fatalf("applies %d, adoptions %d; want 1, 1", n, *calls)
	}
}

// Nothing is adopted for an envelope refused at stage 10b, or for a list
// whose binding differs from the verified one; a failing writer changes
// neither the answer nor the stored row, and its text is never logged.
func TestInboxKeyAdoption_RefusalsMismatchesAndFailuresAdoptNothing(t *testing.T) {
	t.Run("sig_invalid", func(t *testing.T) {
		kf, calls := adoptionFixture(t)
		_, other, _ := ed25519.GenerateKey(rand.Reader)
		kf.keys.push(adoptionOnly(kf, "f", 2))
		if rr := kf.postSingle(signEnvelopeWith(t, kf.newPlaintextEnvelope(), other)); rr.Code != http.StatusUnauthorized {
			t.Fatalf("status %d, want 401", rr.Code)
		}
		if *calls != 0 {
			t.Fatalf("adoptions %d, want 0", *calls)
		}
		wantNoKey(t, kf)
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
			kf, calls := adoptionFixture(t)
			p := adoptionOnly(kf, "b", 2)
			c.spoil(kf, p)
			kf.keys.push(p)
			if rr := kf.postSingle(kf.newPlaintextEnvelope()); rr.Code != http.StatusAccepted {
				t.Fatalf("status %d, want 202", rr.Code)
			}
			if *calls != 0 || !kf.logged("dropped_binding") {
				t.Fatalf("adoptions %d, dropped_binding logged %v", *calls, kf.logged("dropped_binding"))
			}
			wantNoKey(t, kf)
		})
	}
	t.Run("writer failure", func(t *testing.T) {
		kf := newKeyListFixture(t)
		kf.handler.SetKeyAdopter(func(context.Context, inbox.PendingKeyList) (bool, error) {
			return false, errors.New("injected adoption failure")
		})
		kf.keys.push(adoptionOnly(kf, "w", 2))
		env := kf.newPlaintextEnvelope()
		if rr := kf.postSingle(env); rr.Code != http.StatusAccepted {
			t.Fatalf("status %d, want 202", rr.Code)
		}
		kf.assertCapture(activityIDOf(t, env), kf.lifetime)
		if !adoptionLogged(kf, "failed") || strings.Contains(kf.logs.String(), "injected adoption failure") {
			t.Fatalf("failed logged %v, raw text logged %v", adoptionLogged(kf, "failed"), strings.Contains(kf.logs.String(), "injected adoption failure"))
		}
		wantNoKey(t, kf)
	})
	t.Run("no list", func(t *testing.T) {
		kf, calls := adoptionFixture(t)
		if res := kf.postBatch(kf.newPlaintextEnvelope()); res[0].Status != "accepted" {
			t.Fatalf("batch: %+v", res)
		}
		if *calls != 0 {
			t.Fatalf("adoptions %d without a list", *calls)
		}
		wantNoKey(t, kf)
	})
}
