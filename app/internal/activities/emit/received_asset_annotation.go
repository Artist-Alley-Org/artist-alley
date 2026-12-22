// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

package emit

import (
	"encoding/json"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/activities"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation"
)

// ReceivedAssetAnnotationRef is a holder's new canvas annotation of a
// received asset (#1578, spec v1 §17.5), or a revision or withdrawal of the
// holder's own earlier one, every field bound from the received record, the
// caller's authorised request (receivedassets.AuthorizeAnnotation) and, for
// a change, the original create as recorded, never from a host or a title.
type ReceivedAssetAnnotationRef struct {
	// ReceivedAssetID is the local received record. A local key only: the
	// delivery worker reads it to check the record again at send, and
	// federation.WireMembers never projects it.
	ReceivedAssetID string
	// OriginAssetURI is the asset's URI on its origin, the activity's
	// object; OwnerPeerID the record's own peer (that origin) and
	// OwnerActorURI the record's verified announcing actor there, the one
	// recipient.
	OriginAssetURI string
	OwnerPeerID    string
	OwnerActorURI  string
	// Annotation and Media are the aa:annotation and aa:annotationMedia
	// members exactly as authorised. They are recorded with the activity
	// and sent unchanged on every attempt of its id. A withdrawal has no
	// Annotation (nil): it carries no body.
	Annotation json.RawMessage
	Media      json.RawMessage
	// Change is the aa:annotationChange of a revision or a withdrawal of
	// the caller's own earlier annotation (create, revision, operation),
	// recorded and sent unchanged; nil for a create.
	Change json.RawMessage
}

// ReceivedAssetAnnotation is the aa:Annotation of a received asset by the
// local actor: object the asset's URI on its origin (kind asset, no local
// id, so the dispatcher has no local tier for it and stamps it unresolved:
// it is sent sealed or not at all), `to` the record's announcing actor,
// and a local payload naming the bound peer and target for the outbox
// (target_peer_id, target_uri), the record, and the two members. No
// notification: the asset's owner is on another instance.
//
// A revision or a withdrawal (#1578, Change set) is a new activity of the
// same shape with its own id: the same object, recipient, peer, record and
// media as the create it changes, plus the change (CanvasAnnotationChangeKey),
// and for a withdrawal no annotation.
//
// A whiteboard annotation of a local post (CreateAnnotation) shares the
// activity type but is a comment-kind activity without these members, so
// it is never federated (federation.Federated).
func ReceivedAssetAnnotation(actor ActorContext, ref ReceivedAssetAnnotationRef) Emission {
	actorRef := actor.UserRef
	payload := map[string]any{
		"target_uri":                        ref.OriginAssetURI,
		"target_peer_id":                    ref.OwnerPeerID,
		ReceivedAssetIDKey:                  ref.ReceivedAssetID,
		federation.CanvasAnnotationMediaKey: ref.Media,
	}
	if ref.Annotation != nil {
		payload[federation.CanvasAnnotationMemberKey] = ref.Annotation
	}
	if ref.Change != nil {
		payload[federation.CanvasAnnotationChangeKey] = ref.Change
	}
	return Emission{
		Activity: activities.Input{
			Type:         federation.ActivityAAAnnotation,
			ActivityURI:  actor.MintActivityURI(),
			ActorUserRef: &actorRef,
			ActorURI:     actor.URI(),
			Object: &activities.ObjectRef{
				URI:  ref.OriginAssetURI,
				Kind: activities.ObjectKindAsset,
			},
			To:      []string{ref.OwnerActorURI},
			Payload: payload,
		},
	}
}
