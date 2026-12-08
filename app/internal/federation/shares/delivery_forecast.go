// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// Pre-grant delivery forecast (#1583): what would happen to a grant's
// aa:Share if it were sent now, for the grant form.
//
// A forecast is a snapshot of readiness, never a promise: the dispatcher
// and the delivery worker decide again when the activity is routed and
// sent, and the share list reports what they actually did
// (delivery_status.go). It never says the peer will apply the grant.
//
// DecideForecast is the one policy. It follows the real pipeline in its
// order and reads each input through a ForecastProbe only when that step
// needs it, so a failed read of an input the outcome does not depend on
// never hides a result that is already known:
//
//  1. The resolver skips an activity whose tier requires encryption
//     (restricted, embargo, unresolved) when this instance cannot encrypt
//     at all (outbox.Resolver.Resolve). The tier is read here only when
//     local encryption is unavailable.
//  2. It skips a share whose peer is not enabled and connected, then one
//     whose peer has no share-lifecycle-1 in its stored negotiation
//     (shareRecipient).
//  3. Without local encryption nothing can be sealed, and a tier that
//     requires encryption already stopped at step 1, so the worker would
//     send the rest in plaintext (tryEncryptFor's soft fallback). The
//     forecast says plaintext there, with no key read.
//  4. With local encryption, the worker chooses encrypted, plaintext or
//     refused with outbox.ChoosePathFor over the tier, the peer's stored
//     end-to-end negotiation and, for a named recipient on such a peer
//     only, whether this instance already holds the recipient's key
//     (tryEncryptFor).
//  5. Only when that choice is encrypted is the grantor's key record read:
//     an encrypted send needs a current wrapped key for the sender. The
//     forecast checks that such a record exists; it does not unwrap it, so
//     it cannot tell that sealing or sending will succeed. Without the
//     record a tier that requires encryption is not sent and any other
//     falls back to plaintext, as in the worker.
//
// A read failure of an input the current step needs makes the forecast
// unknown.
package shares

import (
	"context"

	"github.com/google/uuid"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/outbox"
)

// ForecastOutcome is what would happen to the grant's aa:Share now.
type ForecastOutcome string

const (
	// ForecastEncrypted: every input the forecast checks allows sending it
	// encrypted.
	ForecastEncrypted ForecastOutcome = "encrypted"
	// ForecastPlaintext: it would be sent unencrypted; its tier allows it.
	ForecastPlaintext ForecastOutcome = "plaintext"
	// ForecastNotSent: it would not be sent; Reason says why.
	ForecastNotSent ForecastOutcome = "not_sent"
	// ForecastUnknown: an input the decision needed could not be read.
	ForecastUnknown ForecastOutcome = "unknown"
)

// ForecastReason says why a grant would not be sent. Empty otherwise.
type ForecastReason string

const (
	ForecastReasonNone ForecastReason = ""
	// The peer is not enabled and connected.
	ForecastReasonPeerUnavailable ForecastReason = "peer_unavailable"
	// The peer has no share-lifecycle-1 in its stored negotiation, so it
	// is not addressed with shares at all.
	ForecastReasonShareProfileNotNegotiated ForecastReason = "share_profile_not_negotiated"
	// The tier requires encryption and this instance cannot encrypt it
	// now: no at-rest key loaded, or no current key record for the
	// grantor.
	ForecastReasonEncryptionUnavailable ForecastReason = "encryption_unavailable"
	// The tier requires encryption and the peer did not negotiate it.
	ForecastReasonPeerWithoutEncryption ForecastReason = "peer_without_encryption"
	// The tier requires encryption, which needs a named recipient.
	ForecastReasonNoNamedRecipient ForecastReason = "no_named_recipient"
	// The tier requires encryption and this instance does not hold the
	// named recipient's key.
	ForecastReasonRecipientKeyMissing ForecastReason = "recipient_key_missing"
)

// Forecast is one grant's pre-grant delivery forecast.
type Forecast struct {
	Outcome ForecastOutcome
	Reason  ForecastReason
}

// ForecastQuery names the grant being considered.
type ForecastQuery struct {
	ObjectKind federation.ShareObjectKind
	ObjectID   uuid.UUID
	PeerID     uuid.UUID
	// Recipient is target_user_url as the grant would store it; "" = none.
	Recipient string
	// GrantorRef is the user the aa:Share would be sent as (the caller).
	GrantorRef int64
}

// ForecastPeer is what the forecast reads about the destination peer.
type ForecastPeer struct {
	// Usable: the peer exists, is enabled and connected.
	Usable bool
	// ShareLifecycle: share-lifecycle-1 is in its stored negotiation.
	ShareLifecycle bool
	// E2E: its stored negotiation supports end-to-end encryption
	// (peer.CapabilitySet.SupportsE2E).
	E2E bool
}

// ForecastProbe reads the forecast's inputs for one query. Each read is
// called only when DecideForecast reaches the step that needs it, at most
// once, and must not write, queue, contact a peer or refresh a key.
type ForecastProbe struct {
	// LocalEncryption: the at-rest key that unwraps per-user keys is
	// loaded. An in-memory fact, known without a read.
	LocalEncryption bool
	// Recipient is the named recipient, "" for none.
	Recipient string
	// Peer reads the destination peer.
	Peer func(ctx context.Context) (ForecastPeer, error)
	// Tier reads the object's tier as the dispatcher resolves it,
	// including outbox.SensitivityUnresolved for a kind or object it
	// cannot resolve.
	Tier func(ctx context.Context) (outbox.Sensitivity, error)
	// RecipientKey reads whether this instance already holds the named
	// recipient's key. Called only for a named recipient on an E2E peer,
	// and only with local encryption available.
	RecipientKey func(ctx context.Context) (bool, error)
	// SenderKey reads whether the grantor has a current wrapped key
	// record. Called only when, with local encryption available, the send
	// would otherwise be encrypted.
	SenderKey func(ctx context.Context) (bool, error)
}

// ForecastObserver builds the probe for q. Building it reads nothing.
type ForecastObserver func(ctx context.Context, q ForecastQuery) ForecastProbe

// SetDeliveryForecast installs the observer behind the grant context's
// delivery forecast. Nil (the default) leaves the forecast out.
func (h *AdminHandler) SetDeliveryForecast(o ForecastObserver) { h.forecast = o }

// DecideForecast decides over p, reading each input only when needed
// (see the file comment for the order).
func DecideForecast(ctx context.Context, p ForecastProbe) Forecast {
	unknown := Forecast{Outcome: ForecastUnknown}
	notSent := func(r ForecastReason) Forecast { return Forecast{Outcome: ForecastNotSent, Reason: r} }

	var (
		tier     outbox.Sensitivity
		haveTier bool
	)
	readTier := func() bool {
		if haveTier {
			return true
		}
		t, err := p.Tier(ctx)
		if err != nil {
			return false
		}
		tier, haveTier = t, true
		return true
	}

	if !p.LocalEncryption {
		if !readTier() {
			return unknown
		}
		if outbox.RequiresEncryption(tier) {
			return notSent(ForecastReasonEncryptionUnavailable)
		}
	}
	peer, err := p.Peer(ctx)
	if err != nil {
		return unknown
	}
	if !peer.Usable {
		return notSent(ForecastReasonPeerUnavailable)
	}
	if !peer.ShareLifecycle {
		return notSent(ForecastReasonShareProfileNotNegotiated)
	}
	if !readTier() {
		return unknown
	}
	if !p.LocalEncryption {
		// Step 3: only a tier that allows plaintext gets here.
		return Forecast{Outcome: ForecastPlaintext}
	}
	required := outbox.RequiresEncryption(tier)

	keyAvailable := false
	if peer.E2E && p.Recipient != "" {
		k, err := p.RecipientKey(ctx)
		if err != nil {
			return unknown
		}
		keyAvailable = k
	}
	switch outbox.ChoosePathFor(tier, peer.E2E, keyAvailable) {
	case outbox.EmissionEncrypted:
		has, err := p.SenderKey(ctx)
		if err != nil {
			return unknown
		}
		switch {
		case has:
			return Forecast{Outcome: ForecastEncrypted}
		case required:
			return notSent(ForecastReasonEncryptionUnavailable)
		}
		return Forecast{Outcome: ForecastPlaintext}
	case outbox.EmissionPlaintext:
		return Forecast{Outcome: ForecastPlaintext}
	default:
		switch {
		case !peer.E2E:
			return notSent(ForecastReasonPeerWithoutEncryption)
		case p.Recipient == "":
			return notSent(ForecastReasonNoNamedRecipient)
		default:
			return notSent(ForecastReasonRecipientKeyMissing)
		}
	}
}

// forecastFor builds the probe for q and decides.
func (h *AdminHandler) forecastFor(ctx context.Context, q ForecastQuery) Forecast {
	return DecideForecast(ctx, h.forecast(ctx, q))
}
