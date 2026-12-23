// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// Remote actor signing keys for per-actor envelope verification
// (#1526; spec §5.3, erratum E1). Implements inbox.ActorKeyResolver.
//
// Discovery: the key comes from the actor document the SENDING peer
// serves at the actor URI (GET <instance>/users/<username>), fetched
// with this instance's signed HTTP request (the same instance key
// pairing established). Only an actor URI that inbox.ActorBoundToPeer
// accepts for the authenticated peer is ever fetched, so the request
// always goes to that peer's own paired origin: no redirects are
// followed, the timeout is short and the body is capped. Nothing here
// fetches an arbitrary URL.
//
// Pinning: the first valid key is pinned on federation_remote_actors
// (trust on first use) together with the peer it came from, and is
// never replaced automatically. A later actor document with another
// key does not change the pin; envelopes signed with that key fail
// sig_invalid. Key rotation is not implemented (#1581): an operator
// clears the three signing_* columns of the actor row to re-pin.
//
// Concurrency: lookups for the same peer + actor share one fetch
// (singleflight), and the pin insert never overwrites a pinned key,
// so concurrent first deliveries all end up verifying against the one
// key that was pinned.
//
// Lifetime (#1581): every key is returned with the key_lifetime of the
// actor row it was read from, in the same statement, so the inbox can
// store which pin an envelope verified under. No separate lifetime
// lookup and no cache.

package remote

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	"golang.org/x/sync/singleflight"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/inbox"
)

const (
	// ActorDocumentTimeout bounds one actor document fetch.
	ActorDocumentTimeout = 3 * time.Second
	// ActorDocumentMaxBytes caps the actor document body.
	ActorDocumentMaxBytes = 64 << 10
)

// RequestSigner signs an outbound request with this instance's key.
// Boot passes the same signer the outbox delivery worker uses.
type RequestSigner interface {
	Sign(req *http.Request, body []byte) error
}

// ActorDocument is the minimal actor document of spec §8.3 / §5.2:
// the actor id and its Ed25519 public key at <id>#main-key.
type ActorDocument struct {
	ID                string              `json:"id"`
	Type              string              `json:"type"`
	PreferredUsername string              `json:"preferredUsername"`
	PublicKey         ActorDocumentPubKey `json:"publicKey"`
}

// ActorDocumentPubKey is the publicKey block of an actor document.
type ActorDocumentPubKey struct {
	ID           string `json:"id"`
	Owner        string `json:"owner"`
	PublicKeyPEM string `json:"publicKeyPem"`
}

// SigningKeyResolver resolves and pins remote actor signing keys.
type SigningKeyResolver struct {
	q      *Queries
	signer RequestSigner
	client *http.Client
	logger *slog.Logger
	flight singleflight.Group
}

// NewSigningKeyResolver wires the resolver. signer is required: a
// resolver without it cannot fetch and answers every miss as a
// transient failure.
func NewSigningKeyResolver(pool *pgxpool.Pool, signer RequestSigner, logger *slog.Logger) *SigningKeyResolver {
	return &SigningKeyResolver{
		q:      New(pool),
		signer: signer,
		logger: logger,
		client: &http.Client{
			Timeout: ActorDocumentTimeout,
			// Never follow a redirect: the document must be served
			// at the actor URI itself, on the paired origin.
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
	}
}

// SetFetchTimeout overrides the fetch timeout (tests).
func (r *SigningKeyResolver) SetFetchTimeout(d time.Duration) { r.client.Timeout = d }

// errTransient marks a failure that may clear on retry.
var errTransient = errors.New("remote: actor document temporarily unavailable")

// SigningKey implements inbox.ActorKeyResolver. The key and its
// lifetime always come from one actor row: the existing pin, the
// RETURNING row of a new pin, or the re-read of a concurrent winner
// (#1581). The singleflight carries that pair unchanged.
func (r *SigningKeyResolver) SigningKey(ctx context.Context, peer inbox.PeerInfo, actorURI string) (inbox.VerifiedActorKey, error) {
	return r.resolve(ctx, peer, actorURI, nil)
}

// fetchedDocument is what the first-contact fetch read: the signing key
// decoded exactly as before, the whole body and its local receipt time.
// It is handed only to the caller whose call ran the fetch.
type fetchedDocument struct {
	key        ed25519.PublicKey
	body       []byte
	receivedAt time.Time
}

// resolve is SigningKey. onFetch, when set, is called with the fetched
// document, but only if this call's own singleflight function ran the
// fetch: a caller that waits on another caller's flight, or that is
// answered from an existing pin, never sees a document. The shared
// flight result is the verified key and lifetime only.
func (r *SigningKeyResolver) resolve(ctx context.Context, peer inbox.PeerInfo, actorURI string, onFetch func(fetchedDocument)) (inbox.VerifiedActorKey, error) {
	if !inbox.ActorBoundToPeer(peer.InstanceURL, actorURI) {
		return inbox.VerifiedActorKey{}, fmt.Errorf("%w: %s is not an actor of peer %s", inbox.ErrActorUnknown, actorURI, peer.InstanceURL)
	}
	if key, ok, err := r.pinned(ctx, peer.ID, actorURI); err != nil || ok {
		return key, err
	}
	v, err, _ := r.flight.Do(peer.ID.String()+" "+actorURI, func() (any, error) {
		if key, ok, err := r.pinned(ctx, peer.ID, actorURI); err != nil || ok {
			return key, err
		}
		key, body, at, err := r.fetch(ctx, actorURI)
		if err != nil {
			return nil, err
		}
		if onFetch != nil {
			onFetch(fetchedDocument{key: key, body: body, receivedAt: at})
		}
		return r.pin(ctx, peer.ID, actorURI, key)
	})
	if err != nil {
		return inbox.VerifiedActorKey{}, err
	}
	return v.(inbox.VerifiedActorKey), nil
}

// SigningKeyWithList implements inbox.CapturingActorKeyResolver (#1581,
// ADR 0105 milestone 4, O6a). The key, lifetime and error are exactly
// SigningKey's. In addition, when this call itself ran the first-contact
// fetch, the document's optional aa:encryptionPublicKeys list is captured
// if all of these hold, and otherwise silently dropped:
//
//   - the fetched signing key equals the effective pin returned (our own
//     pin, or a concurrent winner with the same bytes, whose lifetime it
//     then carries); a winner with another key keeps the list out;
//   - the document repeats no member name anywhere, so no last-wins decode
//     can pick between two lists, and the member parses
//     (federation.ParseEncryptionPublicKeys); an absent member is no list;
//   - the caller's context is still live when the list is returned.
//
// The list carries a token, and may then be recorded in the ledger, only
// when the history switch reads the JSON value true and one token is
// allocated. Otherwise (the switch off, which is the default, or a failed
// switch read or allocation) it is returned with token 0: it is never
// recorded, and serves only first-contact key adoption (ADR 0105 O4,
// key_document_adoption.go). A cancelled context drops the list. The
// context is checked before the switch read (no optional database work
// starts for a cancelled request), after it (a cancellation already seen
// allocates no token) and once more before a validated list is returned,
// so a cancellation that lands while the token query completes still drops
// the list; that token stays an unused value of the sequence. Nothing here
// re-pins, refetches, rotates, adopts or writes the ledger; the list is
// applied later, by the caller, after stage 10b.
func (r *SigningKeyResolver) SigningKeyWithList(ctx context.Context, peer inbox.PeerInfo, actorURI string) (inbox.VerifiedActorKey, *inbox.PendingKeyList, error) {
	var doc *fetchedDocument
	key, err := r.resolve(ctx, peer, actorURI, func(d fetchedDocument) { doc = &d })
	if err != nil || doc == nil {
		return key, nil, err
	}
	return key, r.captureList(ctx, peer, actorURI, key, *doc), nil
}

// captureList builds the pending list for a fetched document, or returns
// nil (see SigningKeyWithList). Key bytes are copied, never shared with
// the flight result.
func (r *SigningKeyResolver) captureList(ctx context.Context, peer inbox.PeerInfo, actorURI string, pinned inbox.VerifiedActorKey, doc fetchedDocument) *inbox.PendingKeyList {
	if len(doc.key) != len(pinned.PublicKey) || subtle.ConstantTimeCompare(doc.key, pinned.PublicKey) != 1 {
		return nil
	}
	if federation.CheckDuplicateMembers(doc.body) != nil {
		return nil
	}
	var members map[string]json.RawMessage
	if json.Unmarshal(doc.body, &members) != nil {
		return nil
	}
	raw, ok := members[federation.PropEncryptionPublicKeys]
	if !ok {
		return nil
	}
	entries, err := federation.ParseEncryptionPublicKeys(raw)
	if err != nil {
		return nil
	}
	if ctx.Err() != nil {
		return nil
	}
	var token int64
	if sw, err := r.q.GetKeyHistorySwitch(ctx, KeyHistorySwitchKey); err == nil && historyEnabled(sw) {
		if ctx.Err() != nil {
			return nil
		}
		if t, err := r.q.AllocateKeyListToken(ctx); err == nil {
			token = t
		}
	}
	if ctx.Err() != nil {
		return nil
	}
	p := &inbox.PendingKeyList{
		ActorURI: actorURI,
		Capture: inbox.VerifiedKeySnapshot{
			SigningKey: bytes.Clone(pinned.PublicKey),
			Lifetime:   pinned.Lifetime,
			PeerID:     peer.ID,
			ReceivedAt: doc.receivedAt,
		},
		Token:   token,
		Entries: make([]federation.EncryptionPublicKeyEntry, len(entries)),
	}
	for i, e := range entries {
		p.Entries[i] = federation.EncryptionPublicKeyEntry{PublicKey: bytes.Clone(e.PublicKey), Version: e.Version}
	}
	if !validKeyListCapture(KeyListApplication{ActorURI: p.ActorURI, Capture: p.Capture, Token: p.Token, Entries: p.Entries}) {
		return nil
	}
	if ctx.Err() != nil {
		// Cancelled after the token query succeeded: the list is dropped
		// and the token is an unused sequence value.
		return nil
	}
	return p
}

// pinned returns the pinned key for actorURI with the lifetime of the
// row it was read from. ok=false with a nil error means nothing is
// pinned yet. A key pinned under a different peer is unknown_actor.
func (r *SigningKeyResolver) pinned(ctx context.Context, peerID uuid.UUID, actorURI string) (inbox.VerifiedActorKey, bool, error) {
	row, err := r.q.GetRemoteActorSigningKey(ctx, actorURI)
	if errors.Is(err, pgx.ErrNoRows) {
		return inbox.VerifiedActorKey{}, false, nil
	}
	if err != nil {
		return inbox.VerifiedActorKey{}, false, fmt.Errorf("%w: read pinned key: %v", errTransient, err)
	}
	if row.SigningPublicKey == nil {
		return inbox.VerifiedActorKey{}, false, nil
	}
	if uuid.UUID(row.PeerID.Bytes) != peerID {
		return inbox.VerifiedActorKey{}, false, fmt.Errorf("%w: %s is pinned to another peer", inbox.ErrActorUnknown, actorURI)
	}
	key, err := pinnedKey(actorURI, row.SigningPublicKey, row.KeyLifetime)
	if err != nil {
		return inbox.VerifiedActorKey{}, false, err
	}
	return key, true, nil
}

// pinnedKey checks a key and lifetime read together from one actor
// row. The schema guarantees both (00111 checks key_lifetime >= 1),
// so a failure here is a damaged row, answered like a damaged key.
func pinnedKey(actorURI string, pub []byte, lifetime int64) (inbox.VerifiedActorKey, error) {
	if len(pub) != ed25519.PublicKeySize {
		return inbox.VerifiedActorKey{}, fmt.Errorf("%w: pinned key for %s has the wrong length", inbox.ErrActorUnknown, actorURI)
	}
	if lifetime < 1 {
		return inbox.VerifiedActorKey{}, fmt.Errorf("%w: pinned key for %s has no key lifetime", inbox.ErrActorUnknown, actorURI)
	}
	return inbox.VerifiedActorKey{PublicKey: ed25519.PublicKey(pub), Lifetime: lifetime}, nil
}

// pin stores key unless a key is already pinned, and returns the key
// that is pinned afterwards (ours, or the one that won) with the
// lifetime of that same row.
func (r *SigningKeyResolver) pin(ctx context.Context, peerID uuid.UUID, actorURI string, key ed25519.PublicKey) (inbox.VerifiedActorKey, error) {
	keyID := actorURI + "#main-key"
	row, err := r.q.PinRemoteActorSigningKey(ctx, PinRemoteActorSigningKeyParams{
		ActorUri:         actorURI,
		PeerID:           pgtype.UUID{Bytes: peerID, Valid: true},
		SigningPublicKey: key,
		SigningKeyID:     &keyID,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		// A key was pinned first; it wins.
		won, ok, err := r.pinned(ctx, peerID, actorURI)
		if err != nil {
			return inbox.VerifiedActorKey{}, err
		}
		if !ok {
			return inbox.VerifiedActorKey{}, fmt.Errorf("%w: pin of %s refused and nothing pinned", errTransient, actorURI)
		}
		return won, nil
	}
	if err != nil {
		return inbox.VerifiedActorKey{}, fmt.Errorf("%w: pin key: %v", errTransient, err)
	}
	pinned, err := pinnedKey(actorURI, row.SigningPublicKey, row.KeyLifetime)
	if err != nil {
		return inbox.VerifiedActorKey{}, err
	}
	if r.logger != nil {
		r.logger.LogAttrs(ctx, slog.LevelInfo, "federation.remote_actor.signing_key_pinned",
			slog.String("actor", actorURI), slog.String("peer_id", peerID.String()),
			slog.String("fingerprint", federation.PublicKeyFingerprint(key)))
	}
	return pinned, nil
}

// fetch GETs and validates the actor document at actorURI. It also
// returns the body it read and the local time that read completed, for
// SigningKeyWithList; the signing decode, limits and errors are unchanged.
func (r *SigningKeyResolver) fetch(ctx context.Context, actorURI string) (ed25519.PublicKey, []byte, time.Time, error) {
	if r.signer == nil {
		return nil, nil, time.Time{}, fmt.Errorf("%w: no request signer wired", errTransient)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, actorURI, nil)
	if err != nil {
		return nil, nil, time.Time{}, fmt.Errorf("%w: build request: %v", inbox.ErrActorUnknown, err)
	}
	req.Header.Set("Accept", "application/json")
	if err := r.signer.Sign(req, []byte{}); err != nil {
		return nil, nil, time.Time{}, fmt.Errorf("%w: sign request: %v", errTransient, err)
	}
	resp, err := r.client.Do(req)
	if err != nil {
		return nil, nil, time.Time{}, fmt.Errorf("%w: %v", errTransient, err)
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusOK:
	case resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusGone:
		return nil, nil, time.Time{}, fmt.Errorf("%w: actor document %s: HTTP %d", inbox.ErrActorUnknown, actorURI, resp.StatusCode)
	case resp.StatusCode >= 300 && resp.StatusCode < 400:
		return nil, nil, time.Time{}, fmt.Errorf("%w: actor document %s redirects (HTTP %d); redirects are not followed",
			inbox.ErrActorUnknown, actorURI, resp.StatusCode)
	default:
		return nil, nil, time.Time{}, fmt.Errorf("%w: actor document %s: HTTP %d", errTransient, actorURI, resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, ActorDocumentMaxBytes+1))
	receivedAt := time.Now()
	if err != nil {
		return nil, nil, time.Time{}, fmt.Errorf("%w: read actor document: %v", errTransient, err)
	}
	if len(body) > ActorDocumentMaxBytes {
		return nil, nil, time.Time{}, fmt.Errorf("%w: actor document %s exceeds %d bytes", inbox.ErrActorUnknown, actorURI, ActorDocumentMaxBytes)
	}
	var doc ActorDocument
	if err := json.Unmarshal(body, &doc); err != nil {
		return nil, nil, time.Time{}, fmt.Errorf("%w: actor document %s is not JSON: %v", inbox.ErrActorUnknown, actorURI, err)
	}
	if doc.ID != actorURI || doc.PublicKey.ID != actorURI+"#main-key" || doc.PublicKey.Owner != actorURI {
		return nil, nil, time.Time{}, fmt.Errorf("%w: actor document %s names id %q, key %q, owner %q",
			inbox.ErrActorUnknown, actorURI, doc.ID, doc.PublicKey.ID, doc.PublicKey.Owner)
	}
	key, err := federation.PublicKeyFromPEM([]byte(doc.PublicKey.PublicKeyPEM))
	if err != nil {
		return nil, nil, time.Time{}, fmt.Errorf("%w: actor document %s key: %v", inbox.ErrActorUnknown, actorURI, err)
	}
	return key, body, receivedAt, nil
}

// Compile-time checks against the inbox contracts.
var (
	_ inbox.ActorKeyResolver          = (*SigningKeyResolver)(nil)
	_ inbox.CapturingActorKeyResolver = (*SigningKeyResolver)(nil)
)
