// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// The receiver's inbound policy for one peer (#73): an administrator's
// social mute and content filters (federation_peers.inbound_muted,
// inbound_filters; migration 00141). It is local policy only: no
// capability, wire activity, key, contract or default access rule changes.
//
// One decision, inboundPolicyRefusal, is taken at every point where the
// validated material is known and before it is applied:
//
//   - at receipt, on both inbox endpoints (PostInbox, storeBatchEnvelope),
//     after the identity, membership and conversation-1 admission checks,
//     for a plaintext envelope or a sealed post record opened at receipt;
//   - at dispatch, after the ordinary authenticated decryption and the
//     member check, before any handler applies it (dispatchOne), which
//     also covers a stored row admitted before the policy changed;
//   - for a stored secondary conversation claim, before its receiver
//     applies it (decideClaim).
//
// A still-sealed envelope that was not opened at receipt is decided at
// dispatch only: its kind is not known before decryption, and nothing is
// guessed from unsigned or unauthenticated content.
//
// What counts as material (classifyInbound), on the validated envelope:
//
//   - a post snapshot: an aa:Share or an Update carrying aa:post (a
//     bootstrap share of a post, or its revision);
//   - a comment: a Create that is not an asset Create, or an Update whose
//     object_type is Note (an edit);
//   - a reaction: a Like;
//   - an annotation: an aa:Annotation, except a withdrawal
//     (aa:annotationChange with operation "withdraw");
//   - an asset version: an aa:AssetVersion or an origin's Create of its own
//     asset (aa:asset), mature when that verified member declares
//     mature true.
//
// Everything else is lifecycle work and is never refused here: Undo,
// Delete (a comment's, a post's retraction, an asset's withdrawal), a pure
// aa:Share grant without a snapshot, aa:Unshare and aa:RevokeShare, an
// Update of an asset's access or safety flags, aa:Provenance and an
// annotation's withdrawal. Material already held is never touched, and a
// refusal is terminal for that delivery: clearing the policy replays
// nothing.
//
// The mute covers the social kinds (post snapshots, comments, reactions,
// annotations), never asset versions; each filter covers its kind. A
// muted peer's refusal is peer_muted, a filtered kind's content_filtered.
// The persistent block (disabled, refused earlier as peer_disabled) wins
// over both. Neither reason names the rule, the material or any value.

package inbox

import (
	"encoding/json"
	"net/http"
	"slices"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation"
)

// inboundKind is the kind of incoming material an envelope carries.
type inboundKind int

const (
	kindLifecycle inboundKind = iota // not material: never refused here
	kindPostSnapshot
	kindComment
	kindReaction
	kindAnnotation
	kindAssetVersion
)

// policyMessages are the fixed texts of the two refusals: they name no
// rule, material or value.
const (
	policyMutedMessage    = "this instance does not accept this kind of incoming activity from the sending peer"
	policyFilteredMessage = "this instance does not accept this kind of incoming content from the sending peer"
)

// classifyInbound is the kind of validated envelope env (plaintext, or
// after decryption) and, for an asset version, whether its verified
// aa:asset member declares mature.
func classifyInbound(env *federation.Envelope) (kind inboundKind, mature bool) {
	if env == nil || env.Encryption != nil {
		return kindLifecycle, false
	}
	_, post := env.Extra[federation.MemberPost]
	switch env.Type {
	case federation.ActivityAAShare:
		if post {
			return kindPostSnapshot, false
		}
	case federation.ActivityUpdate:
		if post {
			return kindPostSnapshot, false
		}
		if _, asset := env.Extra[federation.MemberArchivalAsset]; asset {
			return kindLifecycle, false // an asset's access or safety flags
		}
		if objectTypeOf(env) == federation.CommentObjectType {
			return kindComment, false
		}
	case federation.ActivityCreate:
		if federation.IsAssetCreate(env) {
			return kindAssetVersion, assetMature(env)
		}
		return kindComment, false
	case federation.ActivityLike:
		return kindReaction, false
	case federation.ActivityAAAnnotation:
		if raw, ok := env.Extra[federation.MemberArchivalAnnotationChange]; ok {
			if ch, err := federation.ParseArchivalAnnotationChange(raw, env.Actor, env.ID); err == nil && ch.Operation == "withdraw" {
				return kindLifecycle, false
			}
		}
		return kindAnnotation, false
	case federation.ActivityAAAssetVersion:
		return kindAssetVersion, assetMature(env)
	}
	return kindLifecycle, false
}

// objectTypeOf is env's object_type member, "" when absent or not a string.
func objectTypeOf(env *federation.Envelope) string {
	raw, ok := env.Extra[federation.MemberObjectType]
	if !ok {
		return ""
	}
	var s string
	if json.Unmarshal(raw, &s) != nil {
		return ""
	}
	return s
}

// assetMature reports whether env's aa:asset member, verified by the
// profile's own parser, explicitly declares mature true. A member that does
// not verify is never read as mature (the member check refuses it anyway).
func assetMature(env *federation.Envelope) bool {
	raw, ok := env.Extra[federation.MemberArchivalAsset]
	if !ok {
		return false
	}
	a, err := federation.ParseArchivalAsset(raw)
	return err == nil && a.Mature != nil && *a.Mature
}

// inboundPolicyRefusal is the one decision (#73): the refusal reason for
// validated envelope env from peer, or "" when the peer's policy admits it.
func inboundPolicyRefusal(peer PeerInfo, env *federation.Envelope) federation.InboxStatus {
	if !peer.InboundMuted && len(peer.InboundFilters) == 0 {
		return ""
	}
	kind, mature := classifyInbound(env)
	if kind == kindLifecycle {
		return ""
	}
	if peer.InboundMuted && kind != kindAssetVersion {
		return federation.InboxStatusPeerMuted
	}
	has := func(f federation.InboundFilter) bool { return slices.Contains(peer.InboundFilters, string(f)) }
	switch kind {
	case kindPostSnapshot:
		if has(federation.InboundFilterPostSnapshots) {
			return federation.InboxStatusContentFiltered
		}
	case kindComment:
		if has(federation.InboundFilterComments) {
			return federation.InboxStatusContentFiltered
		}
	case kindReaction:
		if has(federation.InboundFilterReactions) {
			return federation.InboxStatusContentFiltered
		}
	case kindAnnotation:
		if has(federation.InboundFilterAnnotations) {
			return federation.InboxStatusContentFiltered
		}
	case kindAssetVersion:
		if has(federation.InboundFilterAssetVersions) || (mature && has(federation.InboundFilterMatureAssetVersions)) {
			return federation.InboxStatusContentFiltered
		}
	}
	return ""
}

// policyMessage is the fixed text of a policy refusal.
func policyMessage(status federation.InboxStatus) string {
	if status == federation.InboxStatusPeerMuted {
		return policyMutedMessage
	}
	return policyFilteredMessage
}

// receiptPolicyRejection is the decision at receipt: env as validated, or
// the sealed post record's logical envelope when it was opened at receipt.
// A still-sealed envelope is left to dispatch (nil). The answer is 403, a
// terminal refusal for the sender.
func receiptPolicyRejection(peer PeerInfo, env *federation.Envelope, sealed *sealedPostReceipt) *rejection {
	logical := env
	if sealed != nil && sealed.logical != nil {
		logical = sealed.logical
	}
	if logical.Encryption != nil {
		return nil
	}
	status := inboundPolicyRefusal(peer, logical)
	if status == "" {
		return nil
	}
	rej := rejection{status: status, httpStatus: http.StatusForbidden, message: policyMessage(status)}
	return &rej
}
