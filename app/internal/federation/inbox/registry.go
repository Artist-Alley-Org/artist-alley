// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// The set of activity types this release applies, and the per-verb
// handler registry built from it (#1569).
//
// # Fail honestly
//
// An inbound activity is either applied by a real domain handler or
// rejected with InboxStatusUnsupportedActivity. There is no third
// outcome: no verb is recorded as processed without a domain write.
// Before #1569, every §7 type other than Like and Create was wired to
// a no-op stub that returned OutcomeProcessed, and the dispatcher
// treated a missing handler the same way, so a peer's Undo, Delete,
// aa:Share or aa:AssetVersion was acknowledged and silently dropped.
//
// appliedHandlers is the single source of truth. Applies (the
// receive-time gate in PostInbox and PostInboxBatch) and BuildRegistry
// (the dispatcher's verb map) both read it, so the two cannot drift.
// Landing a real handler means adding ONE entry here; nothing else
// flips a type from unsupported to applied.
//
// A profile-gated type (profileGated) is applied only for a peer whose
// stored intersection holds every profile it needs; for any other peer
// it is unsupported exactly like a type without a handler. aa:Share and
// aa:Unshare (and its alias aa:RevokeShare) are applied only under
// share-lifecycle-1 (#1571): without it there is no ordering the
// receiver can trust, so no grant is created, ended or reordered.
// aa:AssetVersion is applied only under archival-1 AND
// original-transfer-1 (#1574): the record it announces is received by
// fetching its original files, which only original-transfer-1 permits.
// aa:Provenance (#1577) has the same gate: the claim it carries is kept
// only with a record received that way.
//
// When aa:Add lands (#882), it MUST apply the same asset gate the HTTP
// path applies (collections.Handler.mayCollectAsset): the ROW plane
// (visibility.CanSee, EntityAsset) AND the CONTENT plane
// (visibility.CanReadContent, ADR 0064), with "unreadable" and
// "nonexistent" producing the SAME outcome. A remote actor must not be
// able to collect what a local one cannot, and the inbox is the easier
// surface to forget.

package inbox

import (
	"log/slog"
	"slices"
	"sort"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation"
)

// appliedHandlers maps each activity type this release applies to the
// constructor of its real domain handler. Every other type, including
// a type added to federation.KnownActivityTypes later, is unsupported
// by default.
//
// Create is applied as a comment, and (#1574) as an origin's Create of
// its own asset: a plaintext Create carrying aa:asset, which
// federation.ValidateMembers admits only where aa:AssetVersion is applied
// (that type's profileGated entry below: archival-1 and
// original-transfer-1) and CommentHandler hands to the asset receiver
// (handler_asset.go) with its type kept. Any other Create is refused
// before a handler runs.
//
// Undo is applied only as an Undo of a Like (#1572): the verb is keyed
// here, and federation.ValidateMembers answers any other Undo (of a
// Follow, a Block, a Create, ...) unsupported_activity at receipt and
// again after decryption, before a handler runs. An Undo without
// object_type is invalid_member. Nothing about an Undo of another type
// is ever processed.
//
// Delete and Update are applied only as a Delete or an edit of a comment
// (#1572), the same way: object_type "Note" is required, and a Delete or
// an Update of a post, a profile or anything else is
// unsupported_activity. The one other Delete is an origin's withdrawal of
// an asset (#1575): it carries aa:tombstone (archival-1, checked by
// ValidateMembers) and no object_type, and DeleteHandler hands it to the
// asset receiver, which also requires original-transfer-1. The one other
// Update, likewise, is an origin's Update of its asset's flags (#1575): it
// carries aa:asset, and UpdateHandler hands it to the asset receiver.
var appliedHandlers = map[federation.ActivityType]func(*Dispatcher) HandlerFn{
	federation.ActivityLike:      LikeHandler,
	federation.ActivityUndo:      UndoHandler,
	federation.ActivityDelete:    DeleteHandler,
	federation.ActivityUpdate:    UpdateHandler,
	federation.ActivityCreate:    CommentHandler,
	federation.ActivityAAShare:   ShareHandler,
	federation.ActivityAAUnshare: UnshareHandler,
	// #1574: scheduled for the asset receiver (handler_asset.go); the
	// dispatcher never fetches a file itself.
	federation.ActivityAAAssetVersion: AssetVersionHandler,
	// #1577: an origin's preservation event about an asset received from
	// it, kept as that peer's claim (handler_provenance.go).
	federation.ActivityAAProvenance: ProvenanceHandler,
	// #1578: a peer grantee's W3C Web Annotation on a local asset's canvas
	// (handler_annotation.go): a create, on an image's whole canvas or an
	// xywh= region (no time selector), and its author's revision or
	// withdrawal of it (aa:annotationChange, annotations lifecycle.go).
	federation.ActivityAAAnnotation: AnnotationHandler,
}

// profileGated maps an applied type to the profiles its sender must
// have negotiated with this receiver, all of them. The verb is the
// normalized one. The types that need archival-1 are exactly
// federation.ArchivalGated: without archival-1 they are refused with
// profile_not_negotiated (§16.3, at receipt and at dispatch); with
// archival-1 but without another profile listed here, unsupported.
var profileGated = map[federation.ActivityType][]string{
	federation.ActivityAAShare:        {federation.ProfileShareLifecycle1},
	federation.ActivityAAUnshare:      {federation.ProfileShareLifecycle1},
	federation.ActivityAAAssetVersion: {federation.ProfileArchival1, federation.ProfileOriginalTransfer1},
	// #1577: a claim is kept only with a record received under both.
	federation.ActivityAAProvenance: {federation.ProfileArchival1, federation.ProfileOriginalTransfer1},
	// #1578: §17.5 annotations are archival-1.
	federation.ActivityAAAnnotation: {federation.ProfileArchival1},
}

// profileAllows reports whether a peer with these negotiated
// capabilities meets t's profile requirement (true for an ungated type).
func profileAllows(t federation.ActivityType, capabilities []string) bool {
	for _, p := range profileGated[normalizeVerb(t)] {
		if !slices.Contains(capabilities, p) {
			return false
		}
	}
	return true
}

// normalizeVerb applies the §12.5 #3 alias before any lookup:
// aa:RevokeShare is handled as aa:Unshare.
func normalizeVerb(t federation.ActivityType) federation.ActivityType {
	if t == federation.ActivityAARevokeShare {
		return federation.ActivityAAUnshare
	}
	return t
}

// Applies reports whether this release applies the activity type for a
// peer with these negotiated capabilities: it has a real domain handler
// and, for a profile-gated type, the peer negotiated the profile. A
// false answer means the envelope is rejected with
// InboxStatusUnsupportedActivity and never recorded as processed.
func Applies(t federation.ActivityType, capabilities []string) bool {
	_, ok := appliedHandlers[normalizeVerb(t)]
	return ok && profileAllows(t, capabilities)
}

// AppliedActivityTypes returns every type this release can apply,
// sorted, profile-gated ones included (see ProfileGatedActivityTypes).
// For tests and for keeping docs/spec/federation/v1.md (Implementation
// status D3) honest.
func AppliedActivityTypes() []federation.ActivityType {
	out := make([]federation.ActivityType, 0, len(appliedHandlers))
	for t := range appliedHandlers {
		out = append(out, t)
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

// ProfileGatedActivityTypes maps each profile-gated applied type to the
// profiles it needs, all of them.
func ProfileGatedActivityTypes() map[federation.ActivityType][]string {
	out := make(map[federation.ActivityType][]string, len(profileGated))
	for t, p := range profileGated {
		out[t] = slices.Clone(p)
	}
	return out
}

// BuildRegistry returns the per-verb handler map: exactly one real
// handler per applied type and nothing else. Boot passes the result to
// Dispatcher.SetRegistry; tests can call it and override entries.
//
// The dispatcher applies the aa:RevokeShare → aa:Unshare normalization
// before registry lookup, so no alias entries are needed.
func BuildRegistry(d *Dispatcher, _ *slog.Logger) map[federation.ActivityType]HandlerFn {
	reg := make(map[federation.ActivityType]HandlerFn, len(appliedHandlers))
	for t, ctor := range appliedHandlers {
		reg[t] = ctor(d)
	}
	return reg
}
