// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// aa:Provenance of a completed original transfer (#1577, spec v1 §17.4,
// ADR 0101): the origin tells the one peer it sent an asset's original to
// that it did, as the PREMIS `transfer` event it recorded
// (federation_origin_transfer_events, migration 00135).

package emit

import (
	"github.com/google/uuid"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/activities"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation"
)

// AssetProvenanceRef names what one aa:Provenance tells one peer. All of it
// is fixed when the activity is recorded (assetsend.RecordProvenance); the
// aa:event member itself is not in the local record: the delivery worker
// builds it from the immutable transfer event when it sends.
type AssetProvenanceRef struct {
	// TransferEventID is the origin transfer event the activity is about.
	TransferEventID uuid.UUID
	AssetID         uuid.UUID
	// PeerID and PeerURL are the one peer the bytes went to, and the only
	// one the activity goes to.
	PeerID  uuid.UUID
	PeerURL string
	// ShareID is the live peer-wide original-file share the transfer was
	// allowed under; ShareActivityID its aa:Share.
	ShareID         uuid.UUID
	ShareActivityID uuid.UUID
	// AnnouncementID is the aa:AssetVersion delivered to the peer whose
	// files list the transferred bytes; ActorURI is that announcement's
	// actor, the activity's actor exactly.
	AnnouncementID uuid.UUID
	ActorURI       string
	// Sensitivity is the asset's tier when the activity is recorded.
	Sensitivity string
	// ObjectHash is the transferred original's sha256 (lowercase hex).
	ObjectHash string
	// EventURI is the aa:event id: stable, minted once here.
	EventURI string
}

// Payload keys of an aa:Provenance's local record. They are local only:
// federation.WireMembers projects none of them.
const (
	ProvenanceTransferEventKey = "transfer_event_id"
	ProvenanceAnnouncementKey  = "announcement_activity_id"
	ProvenanceObjectHashKey    = "object_hash"
	ProvenanceEventURIKey      = "event_uri"
)

// AssetProvenance emits an aa:Provenance about ref's asset to ref's one peer.
// The actor is the asset's owner (actor's UserRef), whose key signs it
// (#1526), under the exact actor URI of the announcement the peer holds. No
// notification.
func AssetProvenance(actor ActorContext, ref AssetProvenanceRef) Emission {
	actorRef := actor.UserRef
	return Emission{
		Activity: activities.Input{
			Type:         federation.ActivityAAProvenance,
			ActivityURI:  actor.MintActivityURI(),
			ActorUserRef: &actorRef,
			ActorURI:     ref.ActorURI,
			Object: &activities.ObjectRef{
				URI:     actor.ObjectURI(activities.ObjectKindAsset, ref.AssetID.String()),
				Kind:    activities.ObjectKindAsset,
				LocalID: ref.AssetID.String(),
			},
			To: []string{ref.PeerURL},
			Payload: map[string]any{
				ProvenanceTransferEventKey: ref.TransferEventID.String(),
				"asset_id":                 ref.AssetID.String(),
				"target_peer_id":           ref.PeerID.String(),
				"share_id":                 ref.ShareID.String(),
				"share_activity_id":        ref.ShareActivityID.String(),
				ProvenanceAnnouncementKey:  ref.AnnouncementID.String(),
				"sensitivity":              ref.Sensitivity,
				ProvenanceObjectHashKey:    ref.ObjectHash,
				ProvenanceEventURIKey:      ref.EventURI,
			},
		},
	}
}
