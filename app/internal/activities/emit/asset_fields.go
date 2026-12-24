// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// An Update of an asset carrying its asset-fields-1 snapshot (#1776, spec
// v1 §19): the same Update as one of its flags (AssetFlagUpdate), with the
// captured custom-value snapshot and the sealed version it names added to
// the local record. It never carries a metadata capture: a descriptive
// snapshot and a custom-value snapshot travel in separate Updates (§19.1).

package emit

import (
	"github.com/google/uuid"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation"
)

// AssetFieldsUpdateRef names what a fields Update tells one peer.
// Everything in it is fixed when the Update is recorded: the flags
// Update's fields (the share it rides on, the version, the tier then, the
// flags then and the published time), the id of the sealed version whose
// files the aa:asset names, and the captured snapshot.
type AssetFieldsUpdateRef struct {
	AssetFlagUpdateRef
	// VersionID is the sealed version VersionNumber names; the delivery
	// worker builds the aa:asset from its sealed rows only.
	VersionID uuid.UUID
	// Capture is the JSON of the captured snapshot
	// (assetsend.AssetFieldsCapture), kept as one string so that its bytes
	// come back exactly as recorded. It is local only: the delivery worker
	// sends the member it records, after re-checking it.
	Capture string
}

// AssetFieldsUpdate emits an Update of ref's asset to one peer carrying
// its custom-value snapshot. The actor is the asset's owner, whose key
// signs it (#1526). No notification.
func AssetFieldsUpdate(actor ActorContext, ref AssetFieldsUpdateRef) Emission {
	em := AssetFlagUpdate(actor, ref.AssetFlagUpdateRef)
	em.Activity.Payload["version_id"] = ref.VersionID.String()
	em.Activity.Payload[federation.FieldsCaptureKey] = ref.Capture
	return em
}
