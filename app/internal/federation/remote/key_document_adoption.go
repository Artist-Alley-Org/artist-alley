// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// First-contact key adoption (ADR 0105 decision O4, decided narrowly for
// v0.12.0): the bootstrap of a peer actor's current encryption key.
//
// # Why
//
// A Like, comment, Undo or edit of a received post or asset has no local
// sensitivity tier, so the outbox seals it to the recipient's current
// encryption key or refuses it (encryption_required_but_unavailable, #1525).
// Before this, the current key was learned only from an inline
// aa:encryptionPublicKey on such an inbound activity, which itself needed
// the other side's key first: two freshly paired instances could never
// exchange the first one, and every recipient action on a received post
// was refused. (The twostack gates seed both caches with a TEST-ONLY
// bootstrap for that reason.)
//
// # What
//
// The actor document an instance fetches at an actor's first contact, to
// pin its signing key (spec §5.3, §8.3), already carries the actor's
// current encryption key (aa:encryptionPublicKeys, its first entry). The
// inbox captures that list (SigningKeyResolver.SigningKeyWithList) and,
// once the envelope that caused the fetch has passed its actor signature
// check, calls AdoptDocumentKey. It writes the document's current key as
// the actor's current key only when:
//
//   - the actor row has NO current key (bootstrap only: an existing key is
//     never replaced, advanced or rolled back; inline advertisements keep
//     that role, under SetEncryptionKey's monotonic rule); and
//   - the row still holds exactly the pin, lifetime and peer the list was
//     captured under (the document's signing key equals that pin, which the
//     capture already required).
//
// The key is as authentic as the pin itself: both come from the same
// document, fetched with this instance's signed request from the
// authenticated peer's own origin, for an actor of that origin, and the
// envelope verified under that pin. It does not depend on the key history
// switch, records no ledger observation, and uses only the first entry,
// as spec §8.3 allows for sealing.
package remote

import (
	"context"
	"crypto/ed25519"
	"fmt"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/inbox"
)

// AdoptDocumentKey adopts entry, the current key of the document captured
// under capture, as actorURI's current encryption key when the actor has
// none (file header). adopted is false when the actor already has a key
// or the row's binding moved; an error is a malformed input or a failed
// statement, and nothing was written. On a write, the cache entry is
// invalidated after the statement committed, as SetEncryptionKey does.
func (h *Handler) AdoptDocumentKey(ctx context.Context, actorURI string, capture inbox.VerifiedKeySnapshot, entry federation.EncryptionPublicKeyEntry) (adopted bool, err error) {
	if actorURI == "" || len(entry.PublicKey) != federation.NaClBoxKeyLen || entry.Version < 1 ||
		len(capture.SigningKey) != ed25519.PublicKeySize || capture.Lifetime < 1 {
		return false, ErrEncryptionKeyMalformed
	}
	version := entry.Version
	n, err := h.q.AdoptRemoteActorEncryptionKey(ctx, AdoptRemoteActorEncryptionKeyParams{
		EncryptionPublicKey:        entry.PublicKey,
		EncryptionPublicKeyVersion: &version,
		ActorUri:                   actorURI,
		PeerID:                     pgtype.UUID{Bytes: capture.PeerID, Valid: true},
		KeyLifetime:                capture.Lifetime,
		SigningPublicKey:           capture.SigningKey,
	})
	if err != nil {
		return false, fmt.Errorf("remote: adopt the document key: %w", err)
	}
	if n == 0 {
		return false, nil
	}
	if h.encryptionKeys != nil {
		_ = h.encryptionKeys.Invalidate(ctx, actorURI)
	}
	return true, nil
}
