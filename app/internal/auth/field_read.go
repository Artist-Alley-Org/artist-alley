// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

package auth

import "github.com/google/uuid"

// FieldValueReadable is THE per-field read gate: may id read a value of a
// field whose `field_definition.read_capability` is readCapability, on a
// subject (an asset) in team teamID (nil when the subject has no team)?
//
// Every read path that hands out field VALUES decides with this one
// function, so the rule cannot drift between them: the metadata API
// (metadata.fieldReadableOnSubject delegates here) and the IIIF
// Presentation manifest and Content Search (iiif/presentation).
//
//   - No gate (nil or empty readCapability): readable by anyone who
//     reached the endpoint, an anonymous caller included where the
//     route admits one.
//   - A gate: never for a missing or anonymous identity. Otherwise the
//     scoped arm when the subject has a team (a grant, direct or through
//     a role, that covers that team), then the global arm.
//
// A team-less subject skips the scoped arm: no scope is not "anyone
// passes" (the nullable trap metadata documents).
func FieldValueReadable(id *Identity, readCapability *string, teamID *uuid.UUID) bool {
	if readCapability == nil || *readCapability == "" {
		return true
	}
	if id == nil || id.IsAnonymous() {
		return false
	}
	if teamID != nil && id.Can(*readCapability, InTeam(*teamID)) {
		return true
	}
	return id.Can(*readCapability)
}
