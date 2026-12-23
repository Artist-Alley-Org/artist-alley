// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// aa:Provenance handed to the asset receiver (#1577, spec v1 §17.4,
// ADR 0101).
//
// Reached only for a peer whose stored intersection holds archival-1 and
// original-transfer-1 (registry.go profileGated, checked at receipt and
// again at dispatch), after federation.ValidateMembers on the verified
// plaintext: aa:event matches §17.4, its object.asset is the envelope
// object, and the object is on the actor's origin. The actor's envelope
// signature was verified against that peer's actor at receipt.
//
// The receiver keeps the event as that peer's claim about the exact
// received record (and file) it names, in one transaction with every
// check (assetingest.Service.ApplyProvenance). Nothing is fetched,
// observed, advanced or granted. A claim kept, or the same claim already
// kept, marks the row processed; a refusal marks it rejected with its
// §12.1 reason (an authorization or association mismatch is one opaque
// reason); a claim whose record is not held yet is left pending for the
// dispatcher's bounded retry, then fails terminally.

package inbox

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation"
)

// AssetProvenanceReceiver keeps one aa:Provenance as a peer claim.
// Production wires assetingest.Worker.
type AssetProvenanceReceiver interface {
	ApplyAssetProvenance(ctx context.Context, peerID uuid.UUID, env *federation.Envelope) (AssetScheduled, error)
}

// SetAssetProvenanceReceiver wires the provenance receiver. Unwired, every
// aa:Provenance fails (retried, then terminal): nothing is recorded as
// processed without its claim.
func (d *Dispatcher) SetAssetProvenanceReceiver(r AssetProvenanceReceiver) { d.assetProvenance = r }

// ProvenanceHandler keeps one aa:Provenance; see the file header.
func ProvenanceHandler(d *Dispatcher) HandlerFn {
	return func(ctx context.Context, env *federation.Envelope, peerID uuid.UUID, _ string, _ FederationInbox) (DispatchOutcome, federation.InboxStatus, uuid.UUID, error) {
		if d.assetProvenance == nil {
			return OutcomeFailed, "", uuid.Nil, errors.New("inbox: no asset receiver wired for aa:Provenance")
		}
		res, err := d.assetProvenance.ApplyAssetProvenance(ctx, peerID, env)
		switch {
		case res.Retryable:
			if err == nil {
				err = errors.New("asset receiver: retry")
			}
			return OutcomeFailed, "", uuid.Nil, err
		case err == nil && res.RecordID != uuid.Nil:
			return OutcomeProcessed, "", uuid.Nil, nil
		case err == nil:
			err = errors.New("asset receiver: no claim kept")
		}
		return OutcomeRejected, AssetRejectStatus(res.Reason), uuid.Nil, fmt.Errorf("asset receiver %s: %w", res.Reason, err)
	}
}
