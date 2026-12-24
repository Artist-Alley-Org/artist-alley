// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// Per-actor envelope signature verification (#1526; spec §5.3, §5.6
// erratum E1, §6.4). Runs in both PostInbox and PostInboxBatch after
// the structural signature check and the algorithm allowlist, and
// before anything about the envelope is recorded: the stored-id
// answer (#1569) still comes first, and a rejected envelope is never
// stored.
//
// The instance HTTP Signature (stages 2-5) authenticates the PEER.
// This stage authenticates the ACTOR inside the envelope:
//
//  1. Binding. env.Actor must be "<peer instance URL>/users/<one
//     segment>": the same scheme and host as the peer whose instance
//     key signed the request. Otherwise unknown_actor, decided
//     before any key lookup, so no fetch is ever made for a foreign
//     URI and a paired peer cannot speak for another instance's
//     users.
//  2. Key id. signature.publicKey must equal env.Actor + "#main-key"
//     (§5.3); otherwise unknown_key.
//  3. Encoding. The value must be base64url (no padding) of exactly
//     64 bytes; otherwise sig_malformed. The pre-#1526 placeholder
//     ("AAAAAAAAAAAA", 9 bytes) lands here: an un-upgraded peer is
//     refused until it signs.
//  4. Key. The ActorKeyResolver returns the actor's pinned key, or
//     fetches and pins it from the peer's actor document. A missing
//     or invalid document is unknown_actor; a fetch that may succeed
//     later is a retryable 503 and nothing is stored.
//  5. Verify. Ed25519 over the RFC 8785 canonical form of the
//     envelope without its signature; failure is sig_invalid.
//
// The key that verified, with the lifetime of the actor row it was
// read from, is returned to the caller and stored on the inbox row by
// the ordinary insert (#1581, capture only; nothing reads it yet).
//
// There is no fallback: no resolver wired, a cache miss or a fetch
// failure never lets an envelope through unverified.
//
// First-contact key lists (#1581, ADR 0105 milestone 4, S4). Only when a
// list applier is set (SetKeyListApplier) and the resolver implements
// CapturingActorKeyResolver does stage 10b resolve through
// SigningKeyWithList; otherwise it calls SigningKey exactly as before.
// A pending list is returned only with a verified signature, so a
// refused or retryable envelope drops it. The caller applies it once,
// synchronously, right after stage 10b and before stage 10a or any
// storage, under the request context (bounded by keyListApplyTimeout,
// one budget shared with its conflict audit) and only when its actor,
// peer, lifetime and pin equal the binding the
// envelope verified under. The application is its own transaction: a
// later refusal or storage failure leaves a committed application in
// place, and no outcome of it ever changes the envelope's answer or what
// is stored. Outcomes are logged with fixed values only; a conflict is
// audited once with the actor, peer and conflicting version.

package inbox

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation"
)

// VerifiedActorKey is an actor's pinned Ed25519 public key together
// with the lifetime (federation_remote_actors.key_lifetime, 00111) of
// the actor row it was read from (#1581, ADR 0105, proposed). Both
// come from one row read, so they always describe the same pin; a
// lifetime is never looked up on its own or later. Lifetime is at
// least 1 and PublicKey is ed25519.PublicKeySize bytes.
type VerifiedActorKey struct {
	PublicKey ed25519.PublicKey
	Lifetime  int64
}

// valid reports whether k has the shape every resolver promises.
func (k VerifiedActorKey) valid() bool {
	return len(k.PublicKey) == ed25519.PublicKeySize && k.Lifetime >= 1
}

// ActorKeyResolver returns the Ed25519 public key an actor's
// envelopes must verify against, with the lifetime of the actor row
// it is pinned on. actorURI has already passed ActorBoundToPeer for
// peer. Implementations return an error wrapping ErrActorUnknown when
// the actor has no valid actor document on that peer (or is pinned to
// a different peer), and any other error for a failure that may clear
// on retry.
type ActorKeyResolver interface {
	SigningKey(ctx context.Context, peer PeerInfo, actorURI string) (VerifiedActorKey, error)
}

// PendingKeyList is an optional first-contact aa:encryptionPublicKeys list
// (#1581, ADR 0105 milestone 4, O6a): the list from the actor document the
// resolver fetched to pin the key, held only by the request whose call ran
// that fetch, and only when the document's signing key equals the
// effective pin. It is request-local data, applied later and at most once
// after that request's stage 10b verification succeeds; nothing in it is
// shared with another caller.
type PendingKeyList struct {
	// ActorURI is the actor whose document carried the list.
	ActorURI string
	// Capture is the pin the document matched: SigningKey is the effective
	// pin, Lifetime the lifetime read with it, PeerID the peer that served
	// the document, and ReceivedAt the local receipt time of its body.
	Capture VerifiedKeySnapshot
	// Token is the list token allocated for this list, or 0 when the
	// history switch is off (or the token could not be allocated): such a
	// list is never applied to the ledger and serves only key adoption
	// (KeyAdopter).
	Token int64
	// Entries is the parsed list, current first, versions strictly
	// decreasing (federation.ParseEncryptionPublicKeys).
	Entries []federation.EncryptionPublicKeyEntry
}

// CapturingActorKeyResolver is the opt-in extension of ActorKeyResolver
// for the stage 10b caller that will apply document lists (#1581).
// SigningKeyWithList returns exactly what SigningKey returns; in addition,
// only to the caller whose call executed the first-contact document fetch,
// it returns a pending list when one was captured, and nil otherwise. A
// pending list never changes the key, the lifetime or the error.
type CapturingActorKeyResolver interface {
	ActorKeyResolver
	SigningKeyWithList(ctx context.Context, peer PeerInfo, actorURI string) (VerifiedActorKey, *PendingKeyList, error)
}

// KeyListApplyResult is the fixed-value report of one pending list
// application (#1581): the writer's outcome and commit state and the
// classes of a failed statement or commit. It never carries key bytes,
// actor document contents or raw error text. ConflictVersion is the
// listed version held with other bytes when Outcome is "conflict", and 0
// otherwise.
type KeyListApplyResult struct {
	Outcome          string
	Commit           string
	ErrorClass       string
	CommitErrorClass string
	ConflictVersion  int32
}

// KeyListApplier applies one pending list in its own transaction under
// ctx and reports what it did. Production wires the remote list writer
// (remote.Handler.ApplyKeyList) at the composition root, so inbox does
// not import remote. A returned error is classified in the result; the
// inbox never logs its text.
type KeyListApplier func(ctx context.Context, p PendingKeyList) (KeyListApplyResult, error)

// KeyAdopter adopts the current key of one pending list (its first entry)
// as the actor's current encryption key, in its own transaction under ctx,
// only when the actor has no current key and its row still holds the pin,
// lifetime and peer the list was captured under (ADR 0105 O4 for v0.12.0:
// bootstrap only). It never replaces, advances or rolls back a current key;
// inline advertisements keep doing that. adopted reports whether the key
// was written. Production wires remote.Handler.AdoptDocumentKey at the
// composition root, so inbox does not import remote. The inbox never logs
// a returned error's text.
type KeyAdopter func(ctx context.Context, p PendingKeyList) (adopted bool, err error)

// KeyListConflictAudit records a list conflict: actorURI's list named a
// version the ledger holds with other bytes, so nothing was applied. It is
// called once, synchronously, with the application's bounded context, so
// it gets whatever is left of the same budget. Production wires
// audit.Recorder.FederationRemoteActorKeyObservationConflict.
type KeyListConflictAudit func(ctx context.Context, actorURI, peerID string, version int32)

// keyListApplyTimeout bounds one optional list application together with
// its conflict audit: both run on one child of the request context, never
// a detached one, so a request that ends first ends the application
// (through its commit) and the audit, and a request without a deadline
// still gets this one.
const keyListApplyTimeout = 5 * time.Second

// Fixed outcomes the inbox reports itself, beside the writer's.
const (
	// keyListSkippedCanceled: the request context had ended before the
	// application, so no statement ran.
	keyListSkippedCanceled = "skipped_canceled"
	// keyListDroppedBinding: the pending list's actor, peer, lifetime or
	// pin differs from the binding the envelope verified under.
	keyListDroppedBinding = "dropped_binding"
	// The writer's values this file acts on (remote.KeyListOutcome and
	// remote.LedgerCommit), named here because inbox does not import remote.
	keyListConflictOutcome = "conflict"
	keyListApplied         = "applied"
	keyListFailed          = "failed"
	keyListInvalid         = "invalid"
	keyListCommitted       = "committed"
)

// SetKeyListApplier enables the #1581 application of first-contact key
// lists: apply runs each captured list and conflict audits a conflicting
// one (nil skips the audit). With apply nil, or a resolver that is not a
// CapturingActorKeyResolver, stage 10b calls SigningKey only and no list
// is captured or applied.
func (h *Handler) SetKeyListApplier(apply KeyListApplier, conflict KeyListConflictAudit) {
	h.keyLists = apply
	h.keyListConflict = conflict
}

// SetKeyAdopter enables first-contact key adoption (ADR 0105 O4, v0.12.0):
// a list captured at first contact, once the envelope that caused the
// fetch passed stage 10b, gives an actor with no current encryption key
// the list's current key. With adopt nil nothing is adopted. Adoption does
// not depend on the history switch: a list captured with the switch off
// (Token 0) is adopted but never recorded.
func (h *Handler) SetKeyAdopter(adopt KeyAdopter) {
	h.keyAdopt = adopt
}

// ErrActorUnknown is the resolver's "this actor has no usable key on
// that peer" answer. Maps to unknown_actor.
var ErrActorUnknown = errors.New("inbox: actor has no valid actor document on the sending peer")

// actorKeyTransientError is stage 10b's retryable outcome: the key
// could not be obtained right now. PostInbox answers 503 with
// Retry-After; the batch handler turns it into its whole-batch 503.
type actorKeyTransientError struct{ err error }

func (e actorKeyTransientError) Error() string {
	return "actor signing key temporarily unavailable: " + e.err.Error()
}
func (e actorKeyTransientError) Unwrap() error { return e.err }

// SetActorKeyResolver wires the actor key source. Required: without
// it every envelope is answered with a retryable 503.
func (h *Handler) SetActorKeyResolver(r ActorKeyResolver) { h.actorKeys = r }

// maxActorSegmentLen caps the username segment of an actor URI.
const maxActorSegmentLen = 128

// reservedActorSegments are /users/<x> paths the web app owns; they
// are never actor URIs (see the actor document route).
var reservedActorSegments = map[string]struct{}{
	"by-ref":      {},
	"by-username": {},
}

// ValidActorSegment reports whether s can be the username segment of
// an actor URI: 1 to maxActorSegmentLen characters from
// [A-Za-z0-9._@+-], and not a reserved web-app path.
func ValidActorSegment(s string) bool {
	if s == "" || len(s) > maxActorSegmentLen {
		return false
	}
	if _, reserved := reservedActorSegments[s]; reserved {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9':
		case c == '.' || c == '_' || c == '@' || c == '+' || c == '-':
		default:
			return false
		}
	}
	return s != "." && s != ".."
}

// ActorBoundToPeer reports whether actorURI is exactly
// "<instanceURL>/users/<segment>" for the peer registered at
// instanceURL: same scheme, same host and port, no user info, query,
// fragment or escaped path, and a valid segment.
func ActorBoundToPeer(instanceURL, actorURI string) bool {
	pu, err := url.Parse(strings.TrimRight(instanceURL, "/"))
	if err != nil || pu.Scheme == "" || pu.Host == "" {
		return false
	}
	au, err := url.Parse(actorURI)
	if err != nil || au.Opaque != "" || au.User != nil || au.RawQuery != "" ||
		au.Fragment != "" || au.RawPath != "" || au.ForceQuery {
		return false
	}
	if !strings.EqualFold(au.Scheme, pu.Scheme) || !strings.EqualFold(au.Host, pu.Host) {
		return false
	}
	seg, ok := strings.CutPrefix(au.Path, strings.TrimRight(pu.Path, "/")+"/users/")
	return ok && ValidActorSegment(seg)
}

// verifyActorSignature runs stage 10b. When the envelope is signed by
// its actor it returns the exact key it verified under, with that
// key's actor-row lifetime, for the caller to store with the envelope
// (#1581), and the first-contact list captured by this call, if any.
// Otherwise it returns a rejection for a terminal failure, or an
// actorKeyTransientError, and never a pending list.
func (h *Handler) verifyActorSignature(ctx context.Context, peer PeerInfo, env *federation.Envelope) (VerifiedActorKey, *PendingKeyList, error) {
	if !ActorBoundToPeer(peer.InstanceURL, env.Actor) {
		return VerifiedActorKey{}, nil, reject(federation.InboxStatusUnknownActor, http.StatusForbidden,
			"actor is not a /users/ actor of the sending peer")
	}
	if env.Signature.PublicKey != env.Actor+"#main-key" {
		return VerifiedActorKey{}, nil, reject(federation.InboxStatusUnknownKey, http.StatusUnauthorized,
			"signature.publicKey is not the actor's #main-key")
	}
	sig, err := base64.RawURLEncoding.DecodeString(env.Signature.Value)
	if err != nil || len(sig) != ed25519.SignatureSize {
		return VerifiedActorKey{}, nil, reject(federation.InboxStatusSigMalformed, http.StatusBadRequest,
			"signature value is not 64 base64url-encoded bytes")
	}
	if h.actorKeys == nil {
		return VerifiedActorKey{}, nil, actorKeyTransientError{err: errors.New("no actor key resolver wired")}
	}
	key, pending, err := h.resolveActorKey(ctx, peer, env.Actor)
	if err != nil {
		if errors.Is(err, ErrActorUnknown) {
			return VerifiedActorKey{}, nil, reject(federation.InboxStatusUnknownActor, http.StatusUnprocessableEntity,
				"actor document unavailable or invalid: "+err.Error())
		}
		return VerifiedActorKey{}, nil, actorKeyTransientError{err: err}
	}
	if !key.valid() {
		// A resolver broke its contract. Never verify against, or
		// store, a key or lifetime of the wrong shape; nothing is
		// stored and the sender retries.
		return VerifiedActorKey{}, nil, actorKeyTransientError{err: errors.New("actor key resolver returned an invalid key or lifetime")}
	}
	msg, err := env.CanonicalSigningBytes()
	if err != nil {
		return VerifiedActorKey{}, nil, reject(federation.InboxStatusSigMalformed, http.StatusBadRequest,
			fmt.Sprintf("envelope cannot be canonicalised: %v", err))
	}
	if err := federation.Verify(key.PublicKey, msg, sig); err != nil {
		return VerifiedActorKey{}, nil, reject(federation.InboxStatusSigInvalid, http.StatusUnauthorized,
			"envelope signature does not verify under the actor's key")
	}
	return key, pending, nil
}

// resolveActorKey is stage 10b's key lookup. It uses the capturing
// resolver only when a list applier is set; otherwise, and for a
// signing-only resolver, it is SigningKey with no pending list.
func (h *Handler) resolveActorKey(ctx context.Context, peer PeerInfo, actorURI string) (VerifiedActorKey, *PendingKeyList, error) {
	if h.keyLists != nil || h.keyAdopt != nil {
		if c, ok := h.actorKeys.(CapturingActorKeyResolver); ok {
			return c.SigningKeyWithList(ctx, peer, actorURI)
		}
	}
	key, err := h.actorKeys.SigningKey(ctx, peer, actorURI)
	return key, nil, err
}

// applyPendingKeyList applies the list stage 10b captured for this
// envelope (#1581), at most once: the caller passes this request's own
// pending list and calls it once, right after stage 10b succeeded and
// before stage 10a. A list with a token is recorded in the ledger first;
// then, for any list, the actor's current encryption key is adopted from
// it when the actor has none (KeyAdopter, ADR 0105 O4). It returns
// nothing because nothing about the envelope may depend on it: the
// envelope is answered, validated and stored exactly as without a list.
func (h *Handler) applyPendingKeyList(ctx context.Context, peer PeerInfo, actorURI string, verified VerifiedActorKey, p *PendingKeyList) {
	if p == nil || (h.keyLists == nil && h.keyAdopt == nil) {
		return
	}
	if ctx.Err() != nil {
		h.logKeyList(ctx, KeyListApplyResult{Outcome: keyListSkippedCanceled})
		return
	}
	if p.ActorURI != actorURI || p.Capture.PeerID != peer.ID || p.Capture.Lifetime != verified.Lifetime ||
		!bytes.Equal(p.Capture.SigningKey, verified.PublicKey) {
		h.logKeyList(ctx, KeyListApplyResult{Outcome: keyListDroppedBinding})
		return
	}
	// One budget for the write and its audit: the audit runs on the same
	// child context, with what the write left of it, in one attempt.
	actx, cancel := context.WithTimeout(ctx, keyListApplyTimeout)
	defer cancel()
	if h.keyLists != nil && p.Token > 0 {
		res, _ := h.keyLists(actx, *p)
		h.logKeyList(ctx, res)
		if res.Outcome == keyListConflictOutcome && h.keyListConflict != nil {
			h.keyListConflict(actx, actorURI, peer.ID.String(), res.ConflictVersion)
		}
	}
	if h.keyAdopt != nil && len(p.Entries) > 0 {
		adopted, err := h.keyAdopt(actx, *p)
		if h.logger != nil {
			outcome, level := "kept", slog.LevelDebug
			switch {
			case err != nil:
				outcome, level = keyListFailed, slog.LevelWarn
			case adopted:
				outcome, level = "adopted", slog.LevelInfo
			}
			h.logger.LogAttrs(ctx, level, "inbox.remote_actor.key_adoption", slog.String("outcome", outcome))
		}
	}
}

// logKeyList logs one list application with fixed values only: never the
// actor, key bytes, document contents or raw error text.
func (h *Handler) logKeyList(ctx context.Context, res KeyListApplyResult) {
	if h.logger == nil {
		return
	}
	level := slog.LevelDebug
	switch {
	case res.Outcome == keyListFailed, res.Outcome == keyListConflictOutcome, res.Outcome == keyListDroppedBinding,
		res.Outcome == keyListInvalid, res.Outcome == keyListApplied && res.Commit != keyListCommitted:
		level = slog.LevelWarn
	}
	h.logger.LogAttrs(ctx, level, "inbox.remote_actor.key_list",
		slog.String("outcome", res.Outcome),
		slog.String("commit", res.Commit),
		slog.String("error_class", res.ErrorClass),
		slog.String("commit_error_class", res.CommitErrorClass),
	)
}
