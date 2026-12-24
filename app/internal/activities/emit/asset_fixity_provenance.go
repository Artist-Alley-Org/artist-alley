// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// aa:Provenance of one of this instance's own fixity checks of an asset
// original (#1776, ADR 0110 §6, spec v1 §17.4): the origin tells one peer
// that was told about those bytes what its check found, as a PREMIS
// `fixity-check` event (asset_preservation_events, migration 00083, and
// its obligation federation_origin_fixity_work, migration 00147).

package emit

import (
	"github.com/google/uuid"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/activities"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation"
)

// ProvenanceFixityEventKey is the local record key naming the fixity check
// (asset_preservation_events.id). Its presence marks an aa:Provenance as a
// fixity event; a transfer event's record names ProvenanceTransferEventKey
// instead. Local only.
const ProvenanceFixityEventKey = "fixity_event_id"

// AssetFixityProvenanceRef names what one fixity aa:Provenance tells one
// peer. All of it is fixed when the activity is recorded
// (assetsend.RecordFixityProvenance) from the obligation's eligible
// authority; the aa:event member is built at send from the immutable check.
type AssetFixityProvenanceRef struct {
	// FixityEventID is the local check the activity is about.
	FixityEventID uuid.UUID
	AssetID       uuid.UUID
	// PeerID and PeerURL are the one peer the activity goes to.
	PeerID  uuid.UUID
	PeerURL string
	// ShareID and ShareActivityID are the live peer-wide original-file
	// share the obligation was written under.
	ShareID         uuid.UUID
	ShareActivityID uuid.UUID
	// AnnouncementID is the aa:AssetVersion delivered to the peer, before
	// the check, whose files list the checked bytes; ActorURI is its actor,
	// the activity's actor exactly.
	AnnouncementID uuid.UUID
	ActorURI       string
	// Sensitivity is the asset's tier when the activity is recorded.
	Sensitivity string
	// ObjectHash is the checked original's sha256 (lowercase hex).
	ObjectHash string
	// EventURI is the aa:event id: the asset's object URI, /events/, the
	// check's id. Stable, minted once here.
	EventURI string
}

// AssetFixityProvenance emits a fixity aa:Provenance about ref's asset to
// ref's one peer, by the asset's owner (whose key signs it, #1526) under
// the exact actor URI of the announcement the peer holds. No notification.
func AssetFixityProvenance(actor ActorContext, ref AssetFixityProvenanceRef) Emission {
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
				ProvenanceFixityEventKey:  ref.FixityEventID.String(),
				"asset_id":                ref.AssetID.String(),
				"target_peer_id":          ref.PeerID.String(),
				"share_id":                ref.ShareID.String(),
				"share_activity_id":       ref.ShareActivityID.String(),
				ProvenanceAnnouncementKey: ref.AnnouncementID.String(),
				"sensitivity":             ref.Sensitivity,
				ProvenanceObjectHashKey:   ref.ObjectHash,
				ProvenanceEventURIKey:     ref.EventURI,
			},
		},
	}
}
