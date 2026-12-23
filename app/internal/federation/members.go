// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// Envelope members: what a v1 envelope of each activity may carry, on
// both sides of the wire (#1580, spec v1 §3.2, §7.5, §16).
//
// Receiving: Unmarshal is structural (it refuses duplicate member
// names and keeps every member outside the §3 base set in Extra);
// ValidateMembers then decides, for the activity's type and the
// sender's negotiated profiles, whether each of those members is
// allowed and well formed. Nothing is accepted that this file does not
// define.
//
// Sending: WireMembers projects the local activity payload (the audit
// record, which may hold operator-only data and local ids) onto the
// members the activity's v1 schema defines. Activity types v1 does not
// federate, and projections that do not satisfy §7.5, are refused with
// ErrNotFederated, never sent.

package federation

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// Member names.
const (
	MemberObjectType    = "object_type"
	MemberContent       = "content"
	MemberInReplyTo     = "inReplyTo"
	MemberDirectMessage = "directMessage"
	MemberObjectKind    = "object_kind"
	MemberTargetPeer    = "target_peer"
	MemberTargetUser    = "target_user"
	MemberScope         = "scope"
	MemberExpiresAt     = "expires_at"

	// share-lifecycle-1 members (§16.6, #1571). aa:supersedes names the
	// aa:Share this grant replaces for the same grant tuple (absent on a
	// tuple's first grant); aa:revokes names the aa:Share an aa:Unshare
	// ends (required). Both are activity URIs on the sender's origin.
	MemberSupersedes = "aa:supersedes"
	MemberRevokes    = "aa:revokes"
	// MemberOriginalTransfer is the original-transfer-1 member of an
	// aa:Share (§7.5.7, #1571): true when the origin's share carries the
	// original-file grant. Only sent and accepted with that profile.
	MemberOriginalTransfer = "aa:originalTransfer"
	// MemberAccessTransfer is the derived-transfer-1 member of an aa:Share
	// (§16.7, #1597): exactly true when the origin's share carries the
	// access-copy grant. Only sent and accepted when DerivedTransferInEffect.
	MemberAccessTransfer = "aa:accessTransfer"

	// ProfileShareLifecycle1 is the share-lifecycle-1 profile token
	// (§16.6, #1571). aa:Share, aa:Unshare and aa:RevokeShare are sent
	// and applied only between peers that both negotiated it.
	ProfileShareLifecycle1 = "share-lifecycle-1"
	// ProfileOriginalTransfer1 is the original-transfer-1 profile token
	// (§7.5.7, §16.5). Reserved and not advertised; it gates the
	// aa:originalTransfer member.
	ProfileOriginalTransfer1 = "original-transfer-1"
	// ProfileDerivedTransfer1 is the derived-transfer-1 profile token
	// (§16.5, §16.7, #1597). Reserved and not advertised; it gates the
	// aa:accessTransfer member, and only together with archival-1,
	// original-transfer-1 and share-lifecycle-1.
	ProfileDerivedTransfer1 = "derived-transfer-1"

	// CommentObjectType is the object_type of a comment Create.
	CommentObjectType = "Note"

	// UndoObjectTypeLike is the object_type of the only Undo v1 applies,
	// an Undo of a Like (#1572, §7.5.4).
	UndoObjectTypeLike = "Like"

	// CommentContentMaxRunes bounds a comment's content, the same
	// bound as a local comment (openapi.yaml CommentCreate.body).
	CommentContentMaxRunes = 10000
)

var (
	// ErrInvalidMember: a member the schema defines is missing,
	// repeated, or has the wrong shape or value (inbox reason
	// invalid_member).
	ErrInvalidMember = errors.New("federation: invalid envelope member")

	// ErrUnsupportedActivity: an activity this receiver does not apply
	// (inbox reason unsupported_activity), including a Create that is
	// not a comment.
	ErrUnsupportedActivity = errors.New("federation: activity is not applied by this receiver")

	// ErrNotFederated: the sender does not federate this activity in
	// v1, or its local payload lacks a member the wire schema needs.
	ErrNotFederated = errors.New("federation: activity_not_federated")

	// ErrWaitingForDelivery: an activity's member cannot be built until
	// another activity to the same peer is delivered or given up, and
	// that one is bounded by its own retries (#1575: an asset's
	// withdrawal behind a queued announcement). The delivery worker
	// tries again later without counting an attempt.
	ErrWaitingForDelivery = errors.New("federation: waiting for another delivery to the peer")
)

// DerivedTransferProfiles is every profile that must be in the stored
// intersection for derived-transfer-1 to be in effect (§16.7).
var DerivedTransferProfiles = []string{
	ProfileArchival1, ProfileOriginalTransfer1, ProfileShareLifecycle1, ProfileDerivedTransfer1,
}

// DerivedTransferInEffect reports whether derived-transfer-1 is in effect:
// every DerivedTransferProfiles token is in the stored intersection that
// negotiated reports (§16.7). The one rule for the outbound projection and
// the inbound member check; nil reports none.
func DerivedTransferInEffect(negotiated func(token string) bool) bool {
	if negotiated == nil {
		return false
	}
	for _, p := range DerivedTransferProfiles {
		if !negotiated(p) {
			return false
		}
	}
	return true
}

// MemberContext is what ValidateMembers needs to know about the sender
// and the receiver.
type MemberContext struct {
	// Negotiated reports whether a profile token is in the stored,
	// negotiated capability intersection with the sending peer. Nil
	// means none is.
	Negotiated func(token string) bool
	// Applied reports whether this receiver applies an activity type
	// for this sender (a share-lifecycle-1 type only with the profile
	// negotiated). Nil means none is.
	Applied func(ActivityType) bool
	// LocalOrigin is the receiver's own origin (scheme://host[:port]).
	// When set, an aa:Share / aa:Unshare must name it as target_peer
	// and any target_user must be a /users/<name> actor on it. Empty
	// skips that check here; the share handler re-checks it against the
	// real base URL before applying anything.
	LocalOrigin string
	// AssetFields reports whether this receiver applies asset-fields-1
	// (§19, #1776). False, the default, refuses every aa:fields member
	// with ErrProfileNotNegotiated whatever the peer negotiated. The inbox
	// sets it only where the receiver's storage is wired
	// (SetAssetFieldsApplied), and even then a member is admitted only
	// under all four stored tokens.
	AssetFields bool
}

// ValidateMembers checks env's non-base members against the v1
// schema of its activity type. In order:
//
//  1. With an encryption block, no activity member may be in clear;
//     the sealed payload is checked again after decryption (with
//     Encryption cleared and Extra restored).
//  2. archival-1 members and gated types need the negotiated profile
//     (ErrProfileNotNegotiated) and must match it (ErrArchivalInvalid).
//  3. A type the receiver does not apply is ErrUnsupportedActivity;
//     so is a Create that is not a comment or (with its archival-1
//     member, wherever aa:AssetVersion is applied) of an asset, an Undo that is not of a
//     Like, and a Delete or an Update that is not of a comment or (with
//     its archival-1 member) of an asset, or (conversation-1: an Update
//     with aa:post, or a Delete with aa:audience and no object_type) of a
//     post.
//  4. An aa:metadata member (asset-metadata-1, #1577), on a plaintext
//     envelope of an applied type, must pass ValidateAssetMetadataMembers
//     before step 2 parses any companion: all three profiles negotiated
//     (ErrProfileNotNegotiated), only on an asset Update with its
//     aa:asset and no descriptive member in it, and a complete valid
//     snapshot (ErrMetadataInvalid). Steps 2, 3 and 5 still apply after.
//     An aa:fields member (asset-fields-1, #1776) is checked the same
//     way, right after, by ValidateAssetFieldsMembers: the receiver
//     applies the profile (mc.AssetFields) and all four profiles are
//     negotiated (ErrProfileNotNegotiated), only on an asset Update with
//     its aa:asset, no descriptive member in it and no aa:metadata beside
//     it, and a complete valid snapshot (ErrFieldsInvalid). Without the
//     member nothing here changes.
//  5. Every member must be defined for the type (ErrUnknownField) and
//     well formed (ErrInvalidMember).
//  6. An asset-state announcement (isAssetStateAnnouncement, §17.9) is
//     never sealed and is addressed peer-scoped: a sealed aa:AssetVersion is
//     ErrUnsupportedActivity on what is in clear (its object a canonical
//     §8.2 asset URI on the actor's origin), and a plaintext one in any
//     addressing form checkPeerScopedAddressing refuses is
//     ErrUnsupportedActivity after every check above.
func ValidateMembers(env *Envelope, mc MemberContext) error {
	negotiated := mc.Negotiated != nil && mc.Negotiated(ProfileArchival1)
	applied := func(t ActivityType) bool { return mc.Applied != nil && mc.Applied(t) }

	if env.Encryption != nil {
		if names := sortedNames(env.Extra); len(names) > 0 {
			return fmt.Errorf("%w: %s in clear beside an encryption block", ErrInvalidMember, quoteMember(names[0]))
		}
	}

	// §16.3: an archival-only type from a peer without archival-1
	// (ArchivalGated) is refused on its type alone, sealed whole or plain,
	// with or without a member in clear, after the structural check above
	// and before any applied check.
	if ArchivalGated(env.Type) && !negotiated {
		return fmt.Errorf("%w: %s is an archival-1 activity", ErrProfileNotNegotiated, env.Type)
	}

	if env.Encryption != nil {
		// #1577, §17.4: an aa:Provenance sealed whole carries its required
		// aa:event inside the ciphertext, so no clear member can satisfy
		// ValidateArchivalMembers. Here only what is in clear is decided:
		// the profile (above), the applied type and the outer identity (the
		// asset is on the actor's origin). The dispatcher validates aa:event,
		// like every member, on the verified plaintext before any handler
		// writes.
		if env.Type == ActivityAAProvenance && len(env.Extra) == 0 {
			if !applied(env.Type) {
				return fmt.Errorf("%w: %s", ErrUnsupportedActivity, env.Type)
			}
			return checkProvenanceObject(env)
		}
		// #1578, §17.5: an aa:Annotation sealed whole, likewise: its
		// required aa:annotation is inside the ciphertext, and only the
		// profile, the applied type and the outer identity are decided
		// here; the member is validated on the verified plaintext.
		if env.Type == ActivityAAAnnotation && len(env.Extra) == 0 {
			if !applied(env.Type) {
				return fmt.Errorf("%w: %s", ErrUnsupportedActivity, env.Type)
			}
			return checkAnnotationObject(env, mc.LocalOrigin)
		}
		// §17.9.3 (#1574, erratum E8): an aa:AssetVersion is an asset-state
		// announcement by its type alone, and an asset-state announcement is
		// peer-scoped and never sealed. One sealed whole is decided on what is
		// in clear (the structure and the profile above, the applied type and
		// the outer identity: a canonical §8.2 asset URI on the actor's
		// origin, or invalid_member) and then refused unsupported_activity at
		// receipt. It is not opened, and its aa:asset is required neither in
		// clear nor inside the ciphertext. The plaintext check of an asset
		// object (checkOwnAssetObject) is unchanged.
		if env.Type == ActivityAAAssetVersion && len(env.Extra) == 0 {
			if !applied(env.Type) {
				return fmt.Errorf("%w: %s", ErrUnsupportedActivity, env.Type)
			}
			if err := checkOwnAssetObject(env); err != nil {
				return err
			}
			if !conversationURI(env.Object, originOf(env.Actor), assetPathRE) {
				return fmt.Errorf("%w: a sealed aa:AssetVersion's object is not an asset URI (§8.2) on the actor's origin", ErrInvalidMember)
			}
			return fmt.Errorf("%w: a sealed aa:AssetVersion is not applied: an asset-state announcement is peer-scoped and never sealed (§17.9)", ErrUnsupportedActivity)
		}
		if err := ValidateArchivalMembers(env, negotiated); err != nil {
			return err
		}
		if !applied(env.Type) {
			return fmt.Errorf("%w: %s", ErrUnsupportedActivity, env.Type)
		}
		// A retraction's object is in clear: an Undo or a Delete must
		// name an activity of the actor's own origin before the envelope
		// is stored (#1572). Its sealed object_type is checked after
		// decryption.
		if env.Type == ActivityUndo || env.Type == ActivityDelete || env.Type == ActivityUpdate {
			return checkPriorActivityObject(env)
		}
		return nil
	}

	// #1577 (§18.1, §18.5): with aa:metadata, the applied type and then the
	// profile's own checks come first, so its profiles are decided before
	// any companion is parsed; the checks below still apply after them.
	_, hasMetadata := env.Extra[MemberAssetMetadata]
	if hasMetadata {
		if !applied(env.Type) {
			return fmt.Errorf("%w: %s", ErrUnsupportedActivity, env.Type)
		}
		if err := ValidateAssetMetadataMembers(env, mc); err != nil {
			return err
		}
	}
	// #1776 (§19.1, §19.5): aa:fields likewise, after aa:metadata.
	_, hasFields := env.Extra[MemberAssetFields]
	if hasFields {
		if !applied(env.Type) {
			return fmt.Errorf("%w: %s", ErrUnsupportedActivity, env.Type)
		}
		if err := ValidateAssetFieldsMembers(env, mc); err != nil {
			return err
		}
	}
	if err := ValidateArchivalMembers(env, negotiated); err != nil {
		return err
	}
	if !applied(env.Type) {
		return fmt.Errorf("%w: %s", ErrUnsupportedActivity, env.Type)
	}

	allowed := map[string]bool{PropEncryptionPublicKey: true}
	if hasMetadata {
		allowed[MemberAssetMetadata] = true
	}
	if hasFields {
		allowed[MemberAssetFields] = true
	}
	switch env.Type {
	case ActivityLike:
		if env.Object == "" {
			return fmt.Errorf("%w: Like requires object", ErrInvalidMember)
		}
		// #1608, §16.8: a Like of the post the sender shared, under
		// conversation-1 only, naming the grant it is sent under.
		if _, ok := env.Extra[MemberAudience]; ok {
			if err := validateConversationLike(env, mc); err != nil {
				return err
			}
			allowed[MemberAudience] = true
		}
	case ActivityCreate:
		if IsAssetCreate(env) {
			// #1574, §17.1: an origin's Create of its own asset carries
			// aa:asset, which ValidateArchivalMembers above has required
			// archival-1 for and checked names the envelope object. It
			// announces a version exactly as an aa:AssetVersion does, so it
			// is applied exactly where that type is (archival-1 and
			// original-transfer-1, the receiver's registry gate) and
			// unsupported elsewhere. It carries none of a comment's members.
			if !applied(ActivityAAAssetVersion) {
				return fmt.Errorf("%w: a Create of an asset is applied only where aa:AssetVersion is", ErrUnsupportedActivity)
			}
			if err := checkOwnAssetObject(env); err != nil {
				return err
			}
			allowed[MemberArchivalAsset] = true
			break
		}
		if err := validateCommentCreate(env); err != nil {
			return err
		}
		allowed[MemberObjectType], allowed[MemberContent], allowed[MemberInReplyTo] = true, true, true
		// #1608, §16.8: a comment on a post of the sender's origin, under
		// conversation-1 only.
		if _, ok := env.Extra[MemberAudience]; ok {
			if err := validateConversationCreate(env, mc); err != nil {
				return err
			}
			allowed[MemberAudience] = true
		}
	case ActivityUndo:
		if err := validateRetraction(env, UndoObjectTypeLike); err != nil {
			return err
		}
		allowed[MemberObjectType] = true
		// #1608, §16.8: the Undo of a conversation Like, naming the grant
		// that Like was sent under.
		if _, ok := env.Extra[MemberAudience]; ok {
			if err := validateConversationFollowUp(env, mc); err != nil {
				return err
			}
			allowed[MemberAudience] = true
		}
	case ActivityDelete:
		if _, ok := env.Extra[MemberArchivalTombstone]; ok {
			// #1575, §17.1 / §17.3: an origin's withdrawal of its own
			// asset. ValidateArchivalMembers above required archival-1
			// and checked the tombstone names the envelope object; the
			// object is an asset URI on the actor's own origin.
			if err := checkPriorActivityObject(env); err != nil {
				return err
			}
			allowed[MemberArchivalTombstone] = true
			break
		}
		// #1608, §16.8: a retraction of a post sent under conversation-1,
		// naming the grant its snapshot was sent under. No object_type and
		// no content: aa:audience is its only member.
		if IsConversationPostRetraction(env) {
			if err := validateConversationPostRetraction(env, mc); err != nil {
				return err
			}
			allowed[MemberAudience] = true
			break
		}
		if err := validateRetraction(env, CommentObjectType); err != nil {
			return err
		}
		allowed[MemberObjectType] = true
		// #1608, §16.8: the retraction of a comment sent under
		// conversation-1, naming the grant that comment was sent under.
		if _, ok := env.Extra[MemberAudience]; ok {
			if err := validateConversationFollowUp(env, mc); err != nil {
				return err
			}
			allowed[MemberAudience] = true
		}
	case ActivityUpdate:
		if _, ok := env.Extra[MemberArchivalAsset]; ok {
			// #1575, §17.2.8: an origin's Update of its own asset's
			// flags (and, under asset-metadata-1, its aa:metadata,
			// checked above). ValidateArchivalMembers above required
			// archival-1 and checked aa:asset names the envelope object;
			// the object is an asset URI on the actor's own origin.
			if err := checkPriorActivityObject(env); err != nil {
				return err
			}
			allowed[MemberArchivalAsset] = true
			break
		}
		// #1608, §16.8: a revision of a post sent under conversation-1,
		// naming the grant it is sent under. No object_type.
		if _, ok := env.Extra[MemberPost]; ok {
			if err := validateConversationPostRevision(env, mc); err != nil {
				return err
			}
			allowed[MemberPost], allowed[MemberAudience] = true, true
			break
		}
		// An edit of a comment (#1572, §7.5.5): object_type "Note" and
		// the comment's Create id, like a Delete, plus the new content.
		// No inReplyTo: an edit never moves a comment.
		if err := validateRetraction(env, CommentObjectType); err != nil {
			return err
		}
		if err := checkCommentContent(env.Extra); err != nil {
			return err
		}
		allowed[MemberObjectType], allowed[MemberContent] = true, true
		// #1608, §16.8: the edit of a comment sent under conversation-1,
		// naming the grant that comment was sent under.
		if _, ok := env.Extra[MemberAudience]; ok {
			if err := validateConversationFollowUp(env, mc); err != nil {
				return err
			}
			allowed[MemberAudience] = true
		}
	case ActivityAAShare, ActivityAAUnshare, ActivityAARevokeShare:
		share := env.Type == ActivityAAShare
		if err := validateShareEnvelope(env, mc, share); err != nil {
			return err
		}
		allowed[MemberObjectKind], allowed[MemberTargetPeer], allowed[MemberTargetUser] = true, true, true
		if share {
			allowed[MemberScope], allowed[MemberExpiresAt] = true, true
			allowed[MemberSupersedes], allowed[MemberOriginalTransfer] = true, true
			allowed[MemberAccessTransfer] = true
			// #1608, §16.8: the bootstrap snapshot, under conversation-1.
			if _, ok := env.Extra[MemberPost]; ok {
				if err := validateConversationShare(env, mc); err != nil {
					return err
				}
				allowed[MemberPost] = true
			}
		} else {
			allowed[MemberRevokes] = true
		}
	case ActivityAAAssetVersion:
		// #1574, §17.1: applied only under archival-1 with
		// original-transfer-1 (the receiver's registry gate), so
		// ValidateArchivalMembers above has required aa:asset and checked
		// that it names the envelope object. A peer announces only its
		// own assets: the object is on the actor's origin.
		if err := checkOwnAssetObject(env); err != nil {
			return err
		}
		allowed[MemberArchivalAsset] = true
	case ActivityAAAnnotation:
		// #1578, §17.5: applied only under archival-1 (the receiver's
		// registry gate), so ValidateArchivalMembers above has required
		// aa:annotation and checked that its canvas is on the object's
		// origin. A peer annotates the receiver's asset: the object is
		// not on the actor's origin (and is on this instance's, when known).
		if err := checkAnnotationObject(env, mc.LocalOrigin); err != nil {
			return err
		}
		// #1578: with its required media sibling, which
		// ValidateArchivalMembers above has checked against the object.
		allowed[MemberArchivalAnnotation] = true
		allowed[MemberArchivalAnnotationMedia] = true
		// #1578: the lifecycle extension (a revision or a withdrawal),
		// checked by ValidateArchivalMembers above.
		allowed[MemberArchivalAnnotationChange] = true
	case ActivityAAProvenance:
		// #1577, §17.4: applied only under archival-1 with
		// original-transfer-1 (the receiver's registry gate), so
		// ValidateArchivalMembers above has required aa:event and checked
		// that its object.asset names the envelope object. A peer speaks
		// only about its own assets: the object is on the actor's origin.
		if err := checkProvenanceObject(env); err != nil {
			return err
		}
		allowed[MemberArchivalEvent] = true
	default:
		// An applied type with no activity members defined carries
		// none: only the base set is allowed. A handler that needs
		// members lands with their schema here.
	}
	for _, name := range sortedNames(env.Extra) {
		if !allowed[name] {
			return fmt.Errorf("%w: %s is not a %s member", ErrUnknownField, quoteMember(name), env.Type)
		}
	}
	if raw, ok := env.Extra[PropEncryptionPublicKey]; ok {
		if err := validateEncryptionPublicKey(raw); err != nil {
			return err
		}
	}
	// §17.9.2 (#1574, erratum E8): an asset-state announcement is addressed
	// to this receiving peer as a whole. Checked last, after every member is
	// validated, so a malformed or unnegotiated one keeps its own reason.
	if isAssetStateAnnouncement(env) {
		if err := checkPeerScopedAddressing(env, mc.LocalOrigin); err != nil {
			return err
		}
	}
	return nil
}

// assetPathRE is the path of a §8.2 asset object URI: /assets/ and a
// canonical lower-case UUID, the grammar postPathRE gives a post.
var assetPathRE = regexp.MustCompile(`^/assets/[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// isAssetStateAnnouncement reports whether env is one of the asset-state
// announcements of §17.9.1: an aa:AssetVersion, a Create or an Update
// carrying aa:asset (an Update possibly with aa:metadata as well), or a
// Delete carrying aa:tombstone.
func isAssetStateAnnouncement(env *Envelope) bool {
	switch env.Type {
	case ActivityAAAssetVersion:
		return true
	case ActivityCreate, ActivityUpdate:
		_, ok := env.Extra[MemberArchivalAsset]
		return ok
	case ActivityDelete:
		_, ok := env.Extra[MemberArchivalTombstone]
		return ok
	}
	return false
}

// checkPeerScopedAddressing accepts exactly the two peer-scoped addressing
// forms of §17.9.2: to and cc both omitted or empty, or to holding exactly
// one entry equal to localOrigin (this receiver's canonical origin) with cc
// omitted or empty. The entry is compared as received: nothing is
// normalised, so a path, a trailing slash or another case is not this
// origin. With localOrigin unknown ("") only the first form is accepted.
// Any other addressing (an actor, another instance, a second entry, an
// entry in cc) is ErrUnsupportedActivity.
func checkPeerScopedAddressing(env *Envelope, localOrigin string) error {
	if len(env.CC) == 0 && (len(env.To) == 0 || (len(env.To) == 1 && localOrigin != "" && env.To[0] == localOrigin)) {
		return nil
	}
	return fmt.Errorf("%w: an asset-state announcement is addressed to the receiving peer only: no to or cc, or this instance's URL alone in to (§17.9.2)", ErrUnsupportedActivity)
}

// validateCommentCreate: the only Create v1 applies is a comment,
// object_type "Note", without directMessage. Any other Create (a post,
// a collection, a direct message) is unsupported; a comment needs a
// non-blank content of at most CommentContentMaxRunes and an optional
// absolute https inReplyTo.
func validateCommentCreate(env *Envelope) error {
	if _, dm := env.Extra[MemberDirectMessage]; dm {
		return fmt.Errorf("%w: a direct-message Create is not federated in v1", ErrUnsupportedActivity)
	}
	raw, ok := env.Extra[MemberObjectType]
	if !ok {
		return fmt.Errorf("%w: Create requires %s", ErrInvalidMember, MemberObjectType)
	}
	ot, err := memberString(raw, MemberObjectType)
	if err != nil {
		return err
	}
	if ot != CommentObjectType {
		return fmt.Errorf("%w: Create of %s", ErrUnsupportedActivity, quoteMember(ot))
	}
	if env.Object == "" {
		return fmt.Errorf("%w: Create requires object", ErrInvalidMember)
	}
	return checkCommentMembers(env.Extra)
}

// validateRetraction: the retractions v1 applies (#1572) are an Undo of
// a Like (§7.5.4, object_type "Like") and a Delete of a comment (§7.5.5,
// object_type "Note"). object_type is required (missing is
// ErrInvalidMember); any other value, an Undo of a Follow, a Delete of a
// post, ..., is ErrUnsupportedActivity; and the object must be the id of
// the activity being retracted (checkPriorActivityObject).
func validateRetraction(env *Envelope, objectType string) error {
	raw, ok := env.Extra[MemberObjectType]
	if !ok {
		return fmt.Errorf("%w: %s requires %s", ErrInvalidMember, env.Type, MemberObjectType)
	}
	ot, err := memberString(raw, MemberObjectType)
	if err != nil {
		return err
	}
	if ot != objectType {
		return fmt.Errorf("%w: %s of %s", ErrUnsupportedActivity, env.Type, quoteMember(ot))
	}
	return checkPriorActivityObject(env)
}

// checkPriorActivityObject: a retraction's object is the id of the actor's
// own earlier activity (the Like an Undo undoes, the comment Create a
// Delete deletes), so an absolute https URI on the actor's origin,
// without a query or fragment, other than the retraction's own id. A
// retraction can only ever name what its own origin sent.
func checkPriorActivityObject(env *Envelope) error {
	sender := originOf(env.Actor)
	u, err := url.Parse(env.Object)
	if sender == "" || err != nil || env.Object == "" || originOf(env.Object) != sender ||
		u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || env.Object == env.ID {
		return fmt.Errorf("%w: the %s object must be another activity URI on the actor's origin", ErrInvalidMember, env.Type)
	}
	return nil
}

// IsAssetCreate reports whether env is a Create of an asset (#1574,
// §17.1): a Create carrying aa:asset. ValidateMembers admits it only
// where aa:AssetVersion is applied, and the receiver hands it to the asset
// receiver, never to the comment path. Any other Create is read as a
// comment.
func IsAssetCreate(env *Envelope) bool {
	if env == nil || env.Type != ActivityCreate {
		return false
	}
	_, ok := env.Extra[MemberArchivalAsset]
	return ok
}

// checkOwnAssetObject: an asset announcement (aa:AssetVersion, or a Create
// of an asset) names an asset of the actor's own origin as its object: a
// peer announces only its own assets.
func checkOwnAssetObject(env *Envelope) error {
	if env.Object == "" {
		return fmt.Errorf("%w: %s of an asset requires object", ErrInvalidMember, env.Type)
	}
	if origin := OriginOf(env.Actor); origin == "" || OriginOf(env.Object) != origin {
		return fmt.Errorf("%w: %s object is not on the actor's origin", ErrInvalidMember, env.Type)
	}
	return nil
}

// checkProvenanceObject: an aa:Provenance names an asset of the actor's own
// origin as its object (§17.4: the event's object.asset equals it).
func checkProvenanceObject(env *Envelope) error {
	if env.Object == "" {
		return fmt.Errorf("%w: aa:Provenance requires object", ErrInvalidMember)
	}
	if origin := OriginOf(env.Actor); origin == "" || OriginOf(env.Object) != origin {
		return fmt.Errorf("%w: aa:Provenance object is not on the actor's origin", ErrInvalidMember)
	}
	return nil
}

// checkAnnotationObject: an aa:Annotation names, as its object, an asset
// of another origin than the actor's (the annotated asset is the
// receiver's), at localOrigin when it is known (§17.5).
func checkAnnotationObject(env *Envelope, localOrigin string) error {
	origin := OriginOf(env.Object)
	if env.Object == "" || origin == "" {
		return fmt.Errorf("%w: aa:Annotation requires an https object", ErrInvalidMember)
	}
	if origin == OriginOf(env.Actor) {
		return fmt.Errorf("%w: aa:Annotation object is on the actor's own origin", ErrInvalidMember)
	}
	if local := OriginOf(localOrigin); local != "" && origin != local {
		return fmt.Errorf("%w: aa:Annotation object is not on this instance", ErrInvalidMember)
	}
	return nil
}

// checkCommentContent: a comment's content member, required, a non-blank
// string of at most CommentContentMaxRunes code points.
func checkCommentContent(m map[string]json.RawMessage) error {
	raw, ok := m[MemberContent]
	if !ok {
		return fmt.Errorf("%w: a comment requires %s", ErrInvalidMember, MemberContent)
	}
	content, err := memberString(raw, MemberContent)
	if err != nil {
		return err
	}
	if strings.TrimSpace(content) == "" {
		return fmt.Errorf("%w: %s is blank", ErrInvalidMember, MemberContent)
	}
	if n := utf8.RuneCountInString(content); n > CommentContentMaxRunes {
		return fmt.Errorf("%w: %s is %d characters, more than %d", ErrInvalidMember, MemberContent, n, CommentContentMaxRunes)
	}
	return nil
}

// checkCommentMembers checks a comment's content (required: a
// non-blank string of at most CommentContentMaxRunes code points) and
// inReplyTo (optional: an absolute https URI). The receiver and the
// sender (WireMembers) both use it, so one definition holds for both.
func checkCommentMembers(m map[string]json.RawMessage) error {
	if err := checkCommentContent(m); err != nil {
		return err
	}
	if raw, ok := m[MemberInReplyTo]; ok {
		if err := checkHTTPSURI(raw, MemberInReplyTo); err != nil {
			return err
		}
	}
	return nil
}

// checkHTTPSURI: a JSON string holding an absolute https URI without
// userinfo.
func checkHTTPSURI(raw json.RawMessage, name string) error {
	s, err := memberString(raw, name)
	if err != nil {
		return err
	}
	if !absoluteHTTPS(s) {
		return fmt.Errorf("%w: %s is not an absolute https URI", ErrInvalidMember, name)
	}
	return nil
}

// checkOptionalHTTPSURI: m[name], when present, is an absolute https URI.
func checkOptionalHTTPSURI(m map[string]json.RawMessage, name string) error {
	if raw, ok := m[name]; ok {
		return checkHTTPSURI(raw, name)
	}
	return nil
}

// checkHTTPSOrigin: a JSON string holding an https origin, the shape
// of an instance URL (no userinfo, path, query or fragment).
func checkHTTPSOrigin(raw json.RawMessage, name string) error {
	s, err := memberString(raw, name)
	if err != nil {
		return err
	}
	u, perr := url.Parse(s)
	if perr != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.RawQuery != "" ||
		u.ForceQuery || u.Fragment != "" || strings.ContainsAny(s, "?#") || strings.Trim(u.Path, "/") != "" {
		return fmt.Errorf("%w: %s is not an https instance URL", ErrInvalidMember, name)
	}
	return nil
}

// checkShareMembers checks the §7.5.1 / §7.5.2 members of an aa:Share
// (withScope) or aa:Unshare.
func checkShareMembers(m map[string]json.RawMessage, withScope bool) error {
	kind, err := memberString(m[MemberObjectKind], MemberObjectKind)
	if err != nil {
		return err
	}
	if !ShareObjectKind(kind).Valid() {
		return fmt.Errorf("%w: %s %s is not a shareable kind", ErrInvalidMember, MemberObjectKind, quoteMember(kind))
	}
	if err := checkHTTPSOrigin(m[MemberTargetPeer], MemberTargetPeer); err != nil {
		return err
	}
	if raw, ok := m[MemberTargetUser]; ok {
		if err := checkHTTPSURI(raw, MemberTargetUser); err != nil {
			return err
		}
	}
	if withScope {
		scope, err := memberString(m[MemberScope], MemberScope)
		if err != nil {
			return err
		}
		if !ShareScope(scope).Valid() {
			return fmt.Errorf("%w: %s %s is not view, comment, annotate or remix", ErrInvalidMember, MemberScope, quoteMember(scope))
		}
		if raw, ok := m[MemberExpiresAt]; ok {
			v, err := memberString(raw, MemberExpiresAt)
			if err != nil {
				return err
			}
			if _, err := time.Parse(time.RFC3339Nano, v); err != nil {
				return fmt.Errorf("%w: %s is not an RFC 3339 time", ErrInvalidMember, MemberExpiresAt)
			}
		}
	}
	return nil
}

// shareObjectSegment is the first path segment of a shared object's
// URI for each kind (§8.2).
var shareObjectSegment = map[ShareObjectKind]string{
	ShareObjectKindPost:       "posts",
	ShareObjectKindAsset:      "assets",
	ShareObjectKindCollection: "collections",
	ShareObjectKindWorkspace:  "workspaces",
	ShareObjectKindBrandKit:   "brand_kits",
	ShareObjectKindUser:       "users",
}

// validateShareEnvelope checks an applied aa:Share (share=true) or
// aa:Unshare / aa:RevokeShare under share-lifecycle-1 (§7.5.1, §7.5.2,
// §16.6):
//
//   - the §7.5 tuple members (checkShareMembers);
//   - the object is on the sender's own origin, the actor's origin, with
//     the kind's path: a peer can grant only what it is the origin of;
//   - with mc.LocalOrigin, target_peer is this receiver and target_user
//     a /users/<name> actor on it;
//   - aa:supersedes (Share, optional) and aa:revokes (Unshare, required)
//     are activity URIs on the sender's origin, never the envelope's own
//     id;
//   - aa:originalTransfer (Share, optional) is a boolean, needs
//     original-transfer-1 negotiated (ErrProfileNotNegotiated) and an
//     asset or collection share.
func validateShareEnvelope(env *Envelope, mc MemberContext, share bool) error {
	if err := checkShareMembers(env.Extra, share); err != nil {
		return err
	}
	sender := originOf(env.Actor)
	if sender == "" {
		return fmt.Errorf("%w: actor is not an https URI", ErrInvalidMember)
	}
	kind, _ := memberString(env.Extra[MemberObjectKind], MemberObjectKind)
	obj, err := url.Parse(env.Object)
	if err != nil || env.Object == "" || originOf(env.Object) != sender || obj.RawQuery != "" || obj.Fragment != "" {
		return fmt.Errorf("%w: a share's object must be an object on the sender's own origin", ErrInvalidMember)
	}
	segs := strings.Split(strings.Trim(obj.Path, "/"), "/")
	if len(segs) < 2 || segs[0] != shareObjectSegment[ShareObjectKind(kind)] || segs[len(segs)-1] == "" {
		return fmt.Errorf("%w: object is not a %s URI", ErrInvalidMember, kind)
	}
	if mc.LocalOrigin != "" {
		peerURL, _ := memberString(env.Extra[MemberTargetPeer], MemberTargetPeer)
		if originOf(peerURL) != mc.LocalOrigin {
			return fmt.Errorf("%w: %s is not this instance", ErrInvalidMember, MemberTargetPeer)
		}
		if raw, ok := env.Extra[MemberTargetUser]; ok {
			u, _ := memberString(raw, MemberTargetUser)
			if _, ok := LocalUsername(u, mc.LocalOrigin); !ok {
				return fmt.Errorf("%w: %s is not a /users/<name> actor on this instance", ErrInvalidMember, MemberTargetUser)
			}
		}
	}
	ref := func(name string, required bool) error {
		raw, ok := env.Extra[name]
		if !ok {
			if required {
				return fmt.Errorf("%w: %s requires %s", ErrInvalidMember, env.Type, name)
			}
			return nil
		}
		s, err := memberString(raw, name)
		if err != nil {
			return err
		}
		u, perr := url.Parse(s)
		if perr != nil || originOf(s) != sender || u.Fragment != "" || s == env.ID {
			return fmt.Errorf("%w: %s must be another activity URI on the sender's origin", ErrInvalidMember, name)
		}
		return nil
	}
	if share {
		if err := ref(MemberSupersedes, false); err != nil {
			return err
		}
		if raw, ok := env.Extra[MemberOriginalTransfer]; ok {
			if mc.Negotiated == nil || !mc.Negotiated(ProfileOriginalTransfer1) {
				return fmt.Errorf("%w: %s needs %s", ErrProfileNotNegotiated, MemberOriginalTransfer, ProfileOriginalTransfer1)
			}
			var b bool
			if string(raw) == "null" || json.Unmarshal(raw, &b) != nil {
				return fmt.Errorf("%w: %s must be a boolean", ErrInvalidMember, MemberOriginalTransfer)
			}
			if k := ShareObjectKind(kind); b && k != ShareObjectKindAsset && k != ShareObjectKindCollection {
				return fmt.Errorf("%w: %s is only for an asset or collection share", ErrInvalidMember, MemberOriginalTransfer)
			}
		}
		// §16.7: aa:accessTransfer needs all four profiles in the stored
		// intersection, is exactly the JSON boolean true (an absent member
		// is the only way to say no), and is only on an asset or
		// collection share.
		if raw, ok := env.Extra[MemberAccessTransfer]; ok {
			if !DerivedTransferInEffect(mc.Negotiated) {
				return fmt.Errorf("%w: %s needs %s with %s, %s and %s", ErrProfileNotNegotiated, MemberAccessTransfer,
					ProfileDerivedTransfer1, ProfileArchival1, ProfileOriginalTransfer1, ProfileShareLifecycle1)
			}
			var v any
			if json.Unmarshal(raw, &v) != nil || v != true {
				return fmt.Errorf("%w: %s must be true", ErrInvalidMember, MemberAccessTransfer)
			}
			if k := ShareObjectKind(kind); k != ShareObjectKindAsset && k != ShareObjectKindCollection {
				return fmt.Errorf("%w: %s is only for an asset or collection share", ErrInvalidMember, MemberAccessTransfer)
			}
		}
		return nil
	}
	return ref(MemberRevokes, true)
}

// LocalUsername returns the name of a /users/<name> actor URI on the
// given origin, and whether uri is one.
func LocalUsername(uri, origin string) (string, bool) {
	u, err := url.Parse(uri)
	if err != nil || origin == "" || originOf(uri) != origin || u.RawQuery != "" || u.Fragment != "" || u.User != nil {
		return "", false
	}
	segs := strings.Split(strings.TrimPrefix(u.Path, "/"), "/")
	if len(segs) != 2 || segs[0] != "users" || segs[1] == "" {
		return "", false
	}
	return segs[1], true
}

// OriginOf returns the https origin (scheme://host[:port], host in
// lower case) of an absolute https URI, or "" when it is not one.
func OriginOf(raw string) string { return originOf(raw) }

func originOf(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil {
		return ""
	}
	return "https://" + strings.ToLower(u.Host)
}

// validateEncryptionPublicKey: exactly {type, publicKeyBase64,
// version}, type aa:X25519PublicKey, a 32-byte key in standard base64
// and a version from 1. The check is decodeEncryptionPublicKey, shared
// with ParseEncryptionPublicKeys (#1581).
func validateEncryptionPublicKey(raw json.RawMessage) error {
	_, _, err := decodeEncryptionPublicKey(raw, PropEncryptionPublicKey)
	return err
}

// PropEncryptionPublicKeys is the optional actor-document member that
// lists an actor's public X25519 keys, current first (spec §8.3; #1581,
// ADR 0105).
const PropEncryptionPublicKeys = "aa:encryptionPublicKeys"

// MaxEncryptionPublicKeys is the most entries an aa:encryptionPublicKeys
// list holds (spec §8.3).
const MaxEncryptionPublicKeys = 32

// EncryptionPublicKeyEntry is one validated aa:X25519PublicKey entry:
// the NaClBoxKeyLen public bytes and a version from 1.
type EncryptionPublicKeyEntry struct {
	PublicKey []byte
	Version   int32
}

// ParseEncryptionPublicKeys decodes and validates the raw JSON of an
// actor document's aa:encryptionPublicKeys member (spec §8.3). The list
// holds 1 to MaxEncryptionPublicKeys entries; each entry is exactly the
// envelope member aa:encryptionPublicKey, checked by the same code; no
// object anywhere in it repeats a member name; and the versions are
// unique and strictly decreasing, so the first entry is the current key.
// The entries come back in the list's own order. It is pure: it reads
// nothing else and records nothing.
//
// Any failure returns no entries and an error wrapping ErrInvalidMember.
// The message is built only from fixed text, the member name, the entry
// index, the entry count and versions. It never repeats a name, value or
// parser message from the document, so it carries no key material and
// its length does not depend on the input.
func ParseEncryptionPublicKeys(raw json.RawMessage) ([]EncryptionPublicKeyEntry, error) {
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil, listError("is absent")
	}
	if !json.Valid(raw) {
		return nil, listError("is not valid JSON")
	}
	if CheckDuplicateMembers(raw) != nil {
		// The JSON is valid, so the refusal is a repeated name. Its
		// message quotes that name and is not passed on.
		return nil, listError("repeats a member name in an object")
	}
	var items []json.RawMessage
	if err := json.Unmarshal(raw, &items); err != nil || items == nil {
		return nil, listError("is not an array")
	}
	if len(items) == 0 {
		return nil, listError("is empty")
	}
	if len(items) > MaxEncryptionPublicKeys {
		return nil, listError(fmt.Sprintf("has %d entries, more than %d", len(items), MaxEncryptionPublicKeys))
	}
	out := make([]EncryptionPublicKeyEntry, 0, len(items))
	seen := make(map[int32]bool, len(items))
	for i, item := range items {
		e, fault, err := decodeEncryptionPublicKey(item, PropEncryptionPublicKeys)
		if err != nil {
			return nil, listError(fmt.Sprintf("[%d]%s", i, fault.listText()))
		}
		if seen[e.Version] {
			return nil, listError(fmt.Sprintf("[%d] repeats version %d", i, e.Version))
		}
		if i > 0 && e.Version > out[i-1].Version {
			return nil, listError(fmt.Sprintf("[%d] has version %d after version %d; versions must decrease, current first",
				i, e.Version, out[i-1].Version))
		}
		seen[e.Version] = true
		out = append(out, e)
	}
	return out, nil
}

// listError is an aa:encryptionPublicKeys refusal: what follows the
// member name, from fixed text and numbers only.
func listError(what string) error {
	sep := " "
	if strings.HasPrefix(what, "[") {
		sep = ""
	}
	return fmt.Errorf("%w: %s%s%s", ErrInvalidMember, PropEncryptionPublicKeys, sep, what)
}

// keyEntryFault names which check refused an aa:X25519PublicKey object,
// so a list can report it in fixed words (see listText).
type keyEntryFault int

const (
	keyEntryNotObject keyEntryFault = iota + 1
	keyEntryUnknownMember
	keyEntryTypeNotString
	keyEntryTypeUnsupported
	keyEntryKeyNotString
	keyEntryKeyInvalid
	keyEntryVersionInvalid
)

// listText is the fixed description of a fault, as it follows an entry
// index in a list error.
func (f keyEntryFault) listText() string {
	switch f {
	case keyEntryNotObject:
		return " is not an object"
	case keyEntryUnknownMember:
		return " has a member other than type, publicKeyBase64 and version"
	case keyEntryTypeNotString:
		return ".type is missing or not a string"
	case keyEntryTypeUnsupported:
		return ".type is not " + TypeX25519PublicKey
	case keyEntryKeyNotString:
		return ".publicKeyBase64 is missing or not a string"
	case keyEntryKeyInvalid:
		return ".publicKeyBase64 is not a 32-byte key in standard base64"
	case keyEntryVersionInvalid:
		return ".version is not an integer from 1 to 2147483647"
	}
	return " is invalid"
}

// decodeEncryptionPublicKey decodes one aa:X25519PublicKey object:
// exactly {type, publicKeyBase64, version}, type aa:X25519PublicKey, a
// NaClBoxKeyLen-byte key in standard base64 and an int32 version from 1,
// checked in that order. On a refusal it returns which check refused it
// and the envelope member's error (ErrInvalidMember), named after name;
// that error quotes an unknown member's name, so only the envelope path
// returns it as is.
func decodeEncryptionPublicKey(raw json.RawMessage, name string) (EncryptionPublicKeyEntry, keyEntryFault, error) {
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil || m == nil {
		return EncryptionPublicKeyEntry{}, keyEntryNotObject, fmt.Errorf("%w: %s is not an object", ErrInvalidMember, name)
	}
	for _, k := range sortedNames(m) {
		switch k {
		case "type", "publicKeyBase64", "version":
		default:
			return EncryptionPublicKeyEntry{}, keyEntryUnknownMember,
				fmt.Errorf("%w: %s has the unknown member %s", ErrInvalidMember, name, quoteMember(k))
		}
	}
	typ, err := memberString(m["type"], name+".type")
	if err != nil {
		return EncryptionPublicKeyEntry{}, keyEntryTypeNotString, err
	}
	if typ != TypeX25519PublicKey {
		return EncryptionPublicKeyEntry{}, keyEntryTypeUnsupported, fmt.Errorf("%w: %s.type is not %s", ErrInvalidMember, name, TypeX25519PublicKey)
	}
	key, err := memberString(m["publicKeyBase64"], name+".publicKeyBase64")
	if err != nil {
		return EncryptionPublicKeyEntry{}, keyEntryKeyNotString, err
	}
	pub, err := base64.StdEncoding.DecodeString(key)
	if err != nil || len(pub) != NaClBoxKeyLen {
		return EncryptionPublicKeyEntry{}, keyEntryKeyInvalid, fmt.Errorf("%w: %s.publicKeyBase64 is not a 32-byte key", ErrInvalidMember, name)
	}
	var version int32
	if raw, ok := m["version"]; !ok || string(raw) == "null" || json.Unmarshal(raw, &version) != nil || version < 1 {
		return EncryptionPublicKeyEntry{}, keyEntryVersionInvalid, fmt.Errorf("%w: %s.version must be an integer from 1", ErrInvalidMember, name)
	}
	return EncryptionPublicKeyEntry{PublicKey: pub, Version: version}, 0, nil
}

// memberString decodes a member that must be a JSON string (null is
// not a string).
func memberString(raw json.RawMessage, name string) (string, error) {
	var s string
	if len(raw) == 0 || string(raw) == "null" || json.Unmarshal(raw, &s) != nil {
		return "", fmt.Errorf("%w: %s must be a string", ErrInvalidMember, name)
	}
	return s, nil
}

func absoluteHTTPS(s string) bool {
	u, err := url.Parse(s)
	return err == nil && u.Scheme == "https" && u.Host != "" && u.User == nil
}

func sortedNames(m map[string]json.RawMessage) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// quoteMember quotes a peer-supplied name for an error, bounded.
func quoteMember(s string) string {
	if len(s) > 64 {
		s = s[:64]
	}
	return strconv.Quote(s)
}

// CheckDuplicateMembers refuses a JSON document in which any object,
// at any depth, repeats a member name (ErrInvalidMember). Go's decoder
// keeps the last value, a canonicaliser may refuse the document, and
// another implementation may keep the first, so a repeated name lets
// the signed bytes and the decoded fields disagree.
func CheckDuplicateMembers(data []byte) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	if err := walkJSONValue(dec); err != nil {
		return err
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return fmt.Errorf("%w: trailing data after the JSON value", ErrInvalidMember)
	}
	return nil
}

func walkJSONValue(dec *json.Decoder) error {
	tok, err := dec.Token()
	if err != nil {
		return fmt.Errorf("%w: %v", ErrInvalidMember, err)
	}
	delim, ok := tok.(json.Delim)
	if !ok {
		return nil
	}
	switch delim {
	case '{':
		seen := map[string]bool{}
		for dec.More() {
			nameTok, err := dec.Token()
			if err != nil {
				return fmt.Errorf("%w: %v", ErrInvalidMember, err)
			}
			name, _ := nameTok.(string)
			if seen[name] {
				return fmt.Errorf("%w: duplicate member %s", ErrInvalidMember, quoteMember(name))
			}
			seen[name] = true
			if err := walkJSONValue(dec); err != nil {
				return err
			}
		}
	case '[':
		for dec.More() {
			if err := walkJSONValue(dec); err != nil {
				return err
			}
		}
	}
	if _, err := dec.Token(); err != nil { // closing delimiter
		return fmt.Errorf("%w: %v", ErrInvalidMember, err)
	}
	return nil
}

// --- sending --------------------------------------------------------------

// Federated reports whether the sender federates an activity of this
// type about an object of this kind, with this local payload, in v1:
// Like, a comment Create, aa:Share / aa:Unshare, an Undo of a Like
// (#1572: its object is an activity and its payload's target_type is
// "Like"; an Undo of a Follow or a Block stays local), and a Delete or
// an Update (edit) of a comment by its own author (#1572: the payload
// names the comment's Create, create_activity_uri; a moderator's Delete,
// or a Delete or an Update of anything else, stays local), an
// aa:AssetVersion of an asset (#1574, federation/assetsend), and a Delete
// (its withdrawal) or an Update (its flags) of an asset (#1575), and an
// Update of a post whose local record holds a valid public revision
// capture (#1608, PostRevisionCapture; any other post Update stays local),
// and an aa:Provenance of an asset (#1577, federation/assetsend: the origin's
// transfer event about it). Everything else stays local until a receiver
// applies it (spec v1 §7.6, §12.3 activity_not_federated).
func Federated(t ActivityType, objectKind string, payload []byte) bool {
	switch t {
	case ActivityLike, ActivityAAShare, ActivityAAUnshare:
		return true
	case ActivityAAAssetVersion, ActivityAAProvenance:
		return objectKind == "asset"
	case ActivityAAAnnotation:
		// #1578: only a holder's canvas annotation of a received asset,
		// recorded with both of its members (CanvasAnnotationMemberKey,
		// CanvasAnnotationMediaKey), a revision of one (the same, with its
		// CanvasAnnotationChangeKey), or a withdrawal of one (its media and
		// change only, no body). A whiteboard annotation of a local post
		// (object kind comment, emit.CreateAnnotation) stays local.
		return objectKind == "asset" && carriesCanvasAnnotation(payload)
	case ActivityCreate:
		return objectKind == "comment"
	case ActivityUndo:
		return objectKind == "activity" && UndoneType(payload) == UndoObjectTypeLike
	case ActivityDelete:
		// #1575: an asset's Delete is its withdrawal (aa:tombstone).
		// #1608: a Delete of a post is federated only as a retraction
		// routed to one association its snapshot was delivered under.
		if objectKind == "post" {
			_, ok := ParsePostRetractionRoute(payload)
			return ok
		}
		return objectKind == "asset" || (objectKind == "comment" && absoluteHTTPS(CommentCreateURI(payload)))
	case ActivityUpdate:
		// #1575: an Update of an asset carries its mature and aiProvenance
		// flags (aa:asset, federation/assetsend). #1608: an Update of a post
		// is federated only as a captured revision.
		if objectKind == "post" {
			_, _, ok := PostRevisionCapture(payload)
			return ok
		}
		return objectKind == "asset" || (objectKind == "comment" && absoluteHTTPS(CommentCreateURI(payload)))
	}
	return false
}

// CommentCreateURI is the id of the comment Create a Delete's or an
// Update's local payload names (create_activity_uri), or "" when it does
// not name one. The emitters set it only for the comment's own author
// (#1572).
func CommentCreateURI(payload []byte) string {
	var p struct {
		CreateActivityURI string `json:"create_activity_uri"`
	}
	if len(bytes.TrimSpace(payload)) == 0 || json.Unmarshal(payload, &p) != nil {
		return ""
	}
	return p.CreateActivityURI
}

// UndoneType is the type of the activity an Undo's local payload says it
// undoes (its target_type), or "" when the payload does not say.
func UndoneType(payload []byte) string {
	var p struct {
		TargetType string `json:"target_type"`
	}
	if len(bytes.TrimSpace(payload)) == 0 || json.Unmarshal(payload, &p) != nil {
		return ""
	}
	return p.TargetType
}

// WireObject is the envelope `object` for an activity: for a comment
// Create (#1604) and a Like (#1611), the object on the instance that
// holds it (the local payload's target_uri, required, an absolute https
// URI); for every other activity, the activity's own object URI. A
// comment's own URI stays in the sender's local record: on the wire the
// Create's signed `id` identifies the comment, which is what a reply's
// inReplyTo and a future Delete or Undo of it (#1572) refer to. A Like
// without target_uri is of a local object and is never sent, except a Like
// of a post of this instance bound to its local like (LocalLikeIDKey),
// whose object is that post and which goes only under a conversation-1
// route (#1608).
func WireObject(t ActivityType, objectKind, objectURI string, payload []byte) (string, error) {
	if t == ActivityUndo {
		// An Undo names the activity it undoes by its id (#1572), which
		// is an activity of this instance.
		if !absoluteHTTPS(objectURI) {
			return "", fmt.Errorf("%w: an Undo names the activity it undoes by its https id", ErrNotFederated)
		}
		return objectURI, nil
	}
	if (t == ActivityDelete || t == ActivityUpdate) && objectKind == "comment" {
		// A Delete of a comment names the comment by the id of the Create
		// that delivered it (#1572, §7.5.5), never by its local URI.
		create := CommentCreateURI(payload)
		if !absoluteHTTPS(create) {
			return "", fmt.Errorf("%w: a comment Delete names the comment's Create by its https id (create_activity_uri)", ErrNotFederated)
		}
		return create, nil
	}
	if !(t == ActivityCreate && objectKind == "comment") && t != ActivityLike {
		return objectURI, nil
	}
	var local struct {
		TargetURI string `json:"target_uri"`
		LikeID    string `json:"like_id"`
	}
	if len(bytes.TrimSpace(payload)) > 0 {
		if err := json.Unmarshal(payload, &local); err != nil {
			return "", fmt.Errorf("%w: %s payload: %v", ErrNotFederated, t, err)
		}
	}
	if !absoluteHTTPS(local.TargetURI) {
		// #1608, §16.8: a Like by a user of this instance of a post of
		// this instance, bound to the like its emission inserted
		// (LocalLikeIDKey), names that post itself: it is sent only under
		// a conversation-1 route (the delivery worker builds aa:audience,
		// and nothing else addresses it).
		if t == ActivityLike && objectKind == "post" && uuidRE.MatchString(local.LikeID) && absoluteHTTPS(objectURI) {
			return objectURI, nil
		}
		if t == ActivityLike {
			return "", fmt.Errorf("%w: a Like is sent only for an object on another instance (target_uri)", ErrNotFederated)
		}
		return "", fmt.Errorf("%w: a comment Create needs its target's URI (target_uri)", ErrNotFederated)
	}
	return local.TargetURI, nil
}

// WireMembers projects a local activity payload onto the members the
// activity's v1 schema defines (§7.5): none for Like; object_type
// "Like" for an Undo of a Like; object_type "Note" for a Delete of a
// comment; object_type, content and inReplyTo for a comment; the §7.5.1 / §7.5.2 names for
// aa:Share / aa:Unshare; aa:asset for an aa:AssetVersion (#1574: the
// member the delivery worker built from the version's sealed rows,
// AssetVersionMemberKey, sent only to a peer with archival-1 and
// original-transfer-1); aa:post and aa:audience for a revision of a post
// (#1608: the aa:post the delivery worker copied from the record's
// capture, only under conversation-1, never the capture key itself);
// aa:event for an aa:Provenance (#1577: the member the delivery worker
// built from the origin's transfer event, ProvenanceEventMemberKey, sent
// only to a peer with archival-1 and original-transfer-1).
// Every other payload member (operator notes, local ids, titles kept for
// notifications) stays local. A type
// Federated refuses, a payload missing a required member, or a member
// whose shape §7.5 refuses (an empty target_peer, a boolean scope) is
// ErrNotFederated, wrapping ErrInvalidMember for the last.
func WireMembers(t ActivityType, objectKind string, payload []byte, negotiated func(token string) bool) (map[string]json.RawMessage, error) {
	if !Federated(t, objectKind, payload) {
		return nil, fmt.Errorf("%w: %s of %q", ErrNotFederated, t, objectKind)
	}
	has := func(token string) bool { return negotiated != nil && negotiated(token) }
	if (t == ActivityAAShare || t == ActivityAAUnshare) && !has(ProfileShareLifecycle1) {
		// §16.3: a profile-gated activity is never sent to a peer
		// without the profile, and its members are never stripped to
		// fit one. The resolver skips such a recipient before a row is
		// queued; a row queued earlier is closed here.
		return nil, fmt.Errorf("%w: %w: %s is sent only with %s", ErrNotFederated, ErrProfileNotNegotiated, t, ProfileShareLifecycle1)
	}
	if (t == ActivityAAAssetVersion || t == ActivityAAProvenance || ((t == ActivityDelete || t == ActivityUpdate) && objectKind == "asset")) &&
		(!has(ProfileArchival1) || !has(ProfileOriginalTransfer1)) {
		// §16.3, as for the share types: never sent to a peer without
		// both profiles, never stripped to fit one.
		return nil, fmt.Errorf("%w: %w: %s is sent only with %s and %s", ErrNotFederated, ErrProfileNotNegotiated, t,
			ProfileArchival1, ProfileOriginalTransfer1)
	}
	if t == ActivityAAAnnotation && !has(ProfileArchival1) {
		// #1578, §16.3: a canvas annotation is sent only to a peer with
		// archival-1, never stripped to fit one.
		return nil, fmt.Errorf("%w: %w: %s is sent only with %s", ErrNotFederated, ErrProfileNotNegotiated, t, ProfileArchival1)
	}
	local := map[string]json.RawMessage{}
	if len(bytes.TrimSpace(payload)) > 0 && string(bytes.TrimSpace(payload)) != "null" {
		if err := json.Unmarshal(payload, &local); err != nil {
			return nil, fmt.Errorf("%w: payload is not an object: %v", ErrNotFederated, err)
		}
	}
	// #1577: a local record never holds a wire aa:metadata, and only an
	// asset Update carries a metadata capture or its built member.
	if _, ok := local[MemberAssetMetadata]; ok {
		return nil, fmt.Errorf("%w: %s: a local record holds a wire %s", ErrNotFederated, t, MemberAssetMetadata)
	}
	if !(t == ActivityUpdate && objectKind == "asset") {
		for _, k := range []string{MetadataCaptureKey, AssetMetadataMemberKey} {
			if _, ok := local[k]; ok {
				return nil, fmt.Errorf("%w: %s of %q carries a metadata capture", ErrNotFederated, t, objectKind)
			}
		}
	}
	// #1776: likewise a local record never holds a wire aa:fields, and only
	// an asset Update carries a fields capture or its built member.
	if _, ok := local[MemberAssetFields]; ok {
		return nil, fmt.Errorf("%w: %s: a local record holds a wire %s", ErrNotFederated, t, MemberAssetFields)
	}
	if !(t == ActivityUpdate && objectKind == "asset") {
		for _, k := range []string{FieldsCaptureKey, AssetFieldsMemberKey} {
			if _, ok := local[k]; ok {
				return nil, fmt.Errorf("%w: %s of %q carries a fields capture", ErrNotFederated, t, objectKind)
			}
		}
	}
	// #1608: only a post Update carries a revision capture, and only a
	// post Delete a retraction route.
	if _, ok := local[PostRevisionCaptureKey]; ok && !(t == ActivityUpdate && objectKind == "post") {
		return nil, fmt.Errorf("%w: %s of %q carries a post revision capture", ErrNotFederated, t, objectKind)
	}
	if _, ok := local[PostRetractionKey]; ok && !(t == ActivityDelete && objectKind == "post") {
		return nil, fmt.Errorf("%w: %s of %q carries a post retraction route", ErrNotFederated, t, objectKind)
	}
	out := map[string]json.RawMessage{}
	copyAs := func(from, to string, required bool) error {
		raw, ok := local[from]
		if !ok || string(raw) == "null" {
			if required {
				return fmt.Errorf("%w: %s payload lacks %s", ErrNotFederated, t, from)
			}
			return nil
		}
		out[to] = raw
		return nil
	}
	// #1608, §16.8: aa:audience, built by the delivery worker for one
	// recipient of a comment Create, Update or Delete, of a Like of a post
	// of this instance or of its Undo, is sent only under conversation-1
	// and never stripped.
	copyConversationAudience := func() error {
		if _, ok := local[MemberAudience]; !ok {
			return nil
		}
		if !ConversationInEffect(has) {
			return fmt.Errorf("%w: %w: %s is sent only with %s and %s", ErrNotFederated, ErrProfileNotNegotiated,
				MemberAudience, ProfileConversation1, ProfileShareLifecycle1)
		}
		return copyAs(MemberAudience, MemberAudience, true)
	}
	switch t {
	case ActivityAAAssetVersion:
		if err := copyAs(AssetVersionMemberKey, MemberArchivalAsset, true); err != nil {
			return nil, err
		}
	case ActivityAAProvenance:
		// #1577: the aa:event the delivery worker built from the origin's
		// transfer event (ProvenanceEventMemberKey); the local record's own
		// keys (the event, share and announcement ids, the tier, the bytes)
		// are never projected.
		if err := copyAs(ProvenanceEventMemberKey, MemberArchivalEvent, true); err != nil {
			return nil, err
		}
	case ActivityAAAnnotation:
		// #1578, §17.5: exactly the annotation and its media binding as
		// recorded, the same bytes on every attempt of this id; the local
		// record's own keys (the received record, the peer, the target) are
		// never projected. A revision or a withdrawal also carries its
		// aa:annotationChange as recorded; a withdrawal carries no body, and
		// a local record of one that holds a body is not sent.
		withdrawal := canvasAnnotationOperation(local[CanvasAnnotationChangeKey]) == AnnotationChangeWithdraw
		if withdrawal {
			if _, ok := local[CanvasAnnotationMemberKey]; ok {
				return nil, fmt.Errorf("%w: %s: a withdrawal's local record holds a body", ErrNotFederated, t)
			}
		} else if err := copyAs(CanvasAnnotationMemberKey, MemberArchivalAnnotation, true); err != nil {
			return nil, err
		}
		if err := copyAs(CanvasAnnotationMediaKey, MemberArchivalAnnotationMedia, true); err != nil {
			return nil, err
		}
		if err := copyAs(CanvasAnnotationChangeKey, MemberArchivalAnnotationChange, false); err != nil {
			return nil, err
		}
	case ActivityLike:
		// No v1 activity members: the liked object is the envelope
		// object. #1608: a conversation-1 Like of a post of this instance
		// carries the aa:audience the delivery worker built for its route.
		// A Like bound to a local like (LocalLikeIDKey) with no target_uri
		// is such a Like (an owner-directed v1 Like always names its
		// target): it is never projected without a built absolute https
		// aa:audience under both profiles. A Like with neither has no
		// object and is refused by WireObject, before this projection.
		_, owner := local["target_uri"]
		if _, bound := local[LocalLikeIDKey]; bound && !owner {
			var audience string
			if raw, ok := local[MemberAudience]; !ok || json.Unmarshal(raw, &audience) != nil || !absoluteHTTPS(audience) {
				return nil, fmt.Errorf("%w: a Like of a post of this instance is sent only with a built %s", ErrNotFederated, MemberAudience)
			}
		}
		// The aa:audience is projected under both profiles only.
		if err := copyConversationAudience(); err != nil {
			return nil, err
		}
	case ActivityUndo:
		// Federated admitted only an Undo of a Like; the undone Like is
		// the envelope object (#1572). #1608: the Undo of a conversation-1
		// Like carries the aa:audience its Like was sent under.
		out[MemberObjectType] = json.RawMessage(strconv.Quote(UndoObjectTypeLike))
		if err := copyConversationAudience(); err != nil {
			return nil, err
		}
	case ActivityDelete:
		if objectKind == "asset" {
			// #1575: the withdrawal of an asset, its aa:tombstone built
			// by the delivery worker from the last sealed version
			// (AssetTombstoneMemberKey); the asset is the envelope object.
			if err := copyAs(AssetTombstoneMemberKey, MemberArchivalTombstone, true); err != nil {
				return nil, err
			}
			break
		}
		if objectKind == "post" {
			// #1608, §16.8: the retraction of a post, sent under exactly
			// the association its route names: aa:audience, built by the
			// delivery worker, and nothing else (no object_type, no
			// content). The post is the envelope object.
			if _, ok := ParsePostRetractionRoute(payload); !ok {
				return nil, fmt.Errorf("%w: a Delete of a post is sent only as a routed retraction", ErrNotFederated)
			}
			if _, ok := local[MemberAudience]; !ok {
				return nil, fmt.Errorf("%w: a retraction of a post needs its built %s", ErrNotFederated, MemberAudience)
			}
			if err := copyConversationAudience(); err != nil {
				return nil, err
			}
			break
		}
		// Otherwise an author's Delete of a comment; the comment's Create
		// is the envelope object (#1572).
		out[MemberObjectType] = json.RawMessage(strconv.Quote(CommentObjectType))
		if err := copyConversationAudience(); err != nil {
			return nil, err
		}
	case ActivityUpdate:
		if objectKind == "asset" {
			// #1575: an Update of an asset's flags, its aa:asset built by
			// the delivery worker from what was recorded
			// (AssetVersionMemberKey); the asset is the envelope object.
			if err := copyAs(AssetVersionMemberKey, MemberArchivalAsset, true); err != nil {
				return nil, err
			}
			// #1577: a metadata Update also carries its aa:metadata, built
			// by the delivery worker (AssetMetadataMemberKey) from the
			// capture its local record holds (MetadataCaptureKey). The two
			// keys come together or the activity is refused: a record with
			// a capture is never sent as a flags-only Update.
			_, captured := local[MetadataCaptureKey]
			built, hasBuilt := local[AssetMetadataMemberKey]
			if captured != hasBuilt {
				return nil, fmt.Errorf("%w: %s: a metadata Update without both its capture and its built %s", ErrNotFederated, t, MemberAssetMetadata)
			}
			if captured {
				if !has(ProfileAssetMetadata1) {
					return nil, fmt.Errorf("%w: %w: %s is sent only with %s, %s and %s", ErrNotFederated, ErrProfileNotNegotiated,
						MemberAssetMetadata, ProfileAssetMetadata1, ProfileArchival1, ProfileOriginalTransfer1)
				}
				out[MemberAssetMetadata] = built
			}
			// #1776 (§19.1): a fields Update carries its aa:fields, built by
			// the delivery worker (AssetFieldsMemberKey) from the capture its
			// local record holds (FieldsCaptureKey), both or neither, under
			// all four stored tokens, and never beside aa:metadata.
			_, fieldsCaptured := local[FieldsCaptureKey]
			fieldsBuilt, hasFieldsBuilt := local[AssetFieldsMemberKey]
			if fieldsCaptured != hasFieldsBuilt {
				return nil, fmt.Errorf("%w: %s: a fields Update without both its capture and its built %s", ErrNotFederated, t, MemberAssetFields)
			}
			if fieldsCaptured {
				if captured {
					return nil, fmt.Errorf("%w: %s: %s is never sent beside %s", ErrNotFederated, t, MemberAssetFields, MemberAssetMetadata)
				}
				for _, token := range AssetFieldsProfiles {
					if !has(token) {
						return nil, fmt.Errorf("%w: %w: %s is sent only with %s", ErrNotFederated, ErrProfileNotNegotiated, MemberAssetFields, token)
					}
				}
				out[MemberAssetFields] = fieldsBuilt
			}
			break
		}
		if objectKind == "post" {
			// #1608, §16.8: a revision of a post, under conversation-1 only:
			// aa:post, which the delivery worker copied from the capture for
			// this recipient and which must be byte for byte that capture
			// (never rebuilt from the post), and the exact aa:audience of its
			// route. No object_type; the capture itself stays local.
			if !ConversationInEffect(has) {
				return nil, fmt.Errorf("%w: %w: a revision of a post is sent only with %s and %s", ErrNotFederated, ErrProfileNotNegotiated,
					ProfileConversation1, ProfileShareLifecycle1)
			}
			capture, _, _ := PostRevisionCapture(payload)
			built, ok := local[MemberPost]
			if !ok || !bytes.Equal(built, capture) {
				return nil, fmt.Errorf("%w: %s: %s is not the captured snapshot", ErrNotFederated, t, MemberPost)
			}
			out[MemberPost] = built
			if err := copyAs(MemberAudience, MemberAudience, true); err != nil {
				return nil, err
			}
			break
		}
		// An author's edit of a comment: object_type and the new content;
		// the comment's Create is the envelope object (#1572).
		out[MemberObjectType] = json.RawMessage(strconv.Quote(CommentObjectType))
		if err := copyAs(MemberContent, MemberContent, true); err != nil {
			return nil, err
		}
		if err := copyConversationAudience(); err != nil {
			return nil, err
		}
	case ActivityCreate:
		out[MemberObjectType] = json.RawMessage(strconv.Quote(CommentObjectType))
		if err := copyAs(MemberContent, MemberContent, true); err != nil {
			return nil, err
		}
		// #1604: inReplyTo is the parent COMMENT of a reply only (the
		// local record's own inReplyTo names the post for a top-level
		// comment and stays local).
		if err := copyAs("in_reply_to_uri", MemberInReplyTo, false); err != nil {
			return nil, err
		}
		if err := copyConversationAudience(); err != nil {
			return nil, err
		}
	case ActivityAAShare, ActivityAAUnshare:
		if err := copyAs("object_kind", MemberObjectKind, true); err != nil {
			return nil, err
		}
		if err := copyAs("peer_url", MemberTargetPeer, true); err != nil {
			return nil, err
		}
		if err := copyAs("target_user_url", MemberTargetUser, false); err != nil {
			return nil, err
		}
		if t == ActivityAAShare {
			if err := copyAs("scope", MemberScope, true); err != nil {
				return nil, err
			}
			if err := copyAs("expires_at", MemberExpiresAt, false); err != nil {
				return nil, err
			}
			if err := copyAs("supersedes_activity_uri", MemberSupersedes, false); err != nil {
				return nil, err
			}
			// The original-file grant travels only with
			// original-transfer-1 (reserved, not advertised). Without it
			// the member is absent, which means no original: the
			// origin refuses every original fetch from such a peer too.
			var allow bool
			if raw, ok := local["allow_original"]; ok && json.Unmarshal(raw, &allow) == nil && allow && has(ProfileOriginalTransfer1) {
				out[MemberOriginalTransfer] = json.RawMessage("true")
			}
			// The access-copy grant (#1597) travels only when
			// derived-transfer-1 is in effect, only as true, and only on
			// an asset or collection share. Independent of the original
			// grant: neither member is inferred from the other.
			var access bool
			var kind string
			if raw, ok := local["allow_access_copies"]; ok && json.Unmarshal(raw, &access) == nil && access &&
				DerivedTransferInEffect(has) &&
				json.Unmarshal(local["object_kind"], &kind) == nil &&
				(ShareObjectKind(kind) == ShareObjectKindAsset || ShareObjectKind(kind) == ShareObjectKindCollection) {
				out[MemberAccessTransfer] = json.RawMessage("true")
			}
			// #1608, §16.8: the bootstrap snapshot the delivery worker
			// built for one recipient, sent only under conversation-1 and
			// never stripped to fit a peer without it.
			if _, ok := local[MemberPost]; ok {
				if !ConversationInEffect(has) {
					return nil, fmt.Errorf("%w: %w: %s is sent only with %s and %s", ErrNotFederated, ErrProfileNotNegotiated,
						MemberPost, ProfileConversation1, ProfileShareLifecycle1)
				}
				if err := copyAs(MemberPost, MemberPost, true); err != nil {
					return nil, err
				}
			}
		} else {
			// aa:revokes is REQUIRED: an Unshare that cannot name the
			// grant it ends is refused, never sent without it.
			if raw, ok := local["previous_activity_uri"]; ok {
				var s string
				if json.Unmarshal(raw, &s) == nil && s == "" {
					delete(local, "previous_activity_uri")
				}
			}
			if err := copyAs("previous_activity_uri", MemberRevokes, true); err != nil {
				return nil, err
			}
		}
	}
	// The projection must satisfy §7.5 before anything is signed or
	// sealed: a malformed local payload is refused, never sent.
	var err error
	switch t {
	case ActivityCreate:
		err = checkCommentMembers(out)
	case ActivityUpdate:
		if objectKind == "asset" {
			_, err = ParseArchivalAsset(out[MemberArchivalAsset])
			if metadata, ok := out[MemberAssetMetadata]; ok && err == nil {
				err = checkMetadataUpdateMembers(out[MemberArchivalAsset], metadata)
			}
			if fields, ok := out[MemberAssetFields]; ok && err == nil {
				err = checkFieldsUpdateMembers(out[MemberArchivalAsset], fields)
			}
		} else if objectKind == "post" {
			err = checkHTTPSURI(out[MemberAudience], MemberAudience)
		} else {
			err = checkCommentContent(out)
		}
	case ActivityAAShare:
		err = checkShareMembers(out, true)
		if err == nil {
			err = checkOptionalHTTPSURI(out, MemberSupersedes)
		}
	case ActivityAAUnshare:
		err = checkShareMembers(out, false)
		if err == nil {
			err = checkHTTPSURI(out[MemberRevokes], MemberRevokes)
		}
	case ActivityAAAssetVersion:
		_, err = ParseArchivalAsset(out[MemberArchivalAsset])
	case ActivityAAProvenance:
		_, err = ParseArchivalEvent(out[MemberArchivalEvent])
	case ActivityDelete:
		if objectKind == "asset" {
			_, err = ParseArchivalTombstone(out[MemberArchivalTombstone])
		} else if objectKind == "post" {
			err = checkHTTPSURI(out[MemberAudience], MemberAudience)
		}
	}
	if err != nil {
		return nil, fmt.Errorf("%w: %s: %w", ErrNotFederated, t, err)
	}
	return out, nil
}

// AssetVersionMemberKey is the payload key the delivery worker puts an
// aa:AssetVersion's built aa:asset member under before WireMembers
// projects it (#1574). The stored local record never holds it.
const AssetVersionMemberKey = "asset"

// AssetTombstoneMemberKey is the payload key the delivery worker puts an
// asset Delete's built aa:tombstone member under before WireMembers
// projects it (#1575). The stored local record never holds it.
const AssetTombstoneMemberKey = "tombstone"

// ProvenanceEventMemberKey is the payload key the delivery worker puts an
// aa:Provenance's built aa:event member under before WireMembers projects
// it (#1577). The stored local record never holds it.
const ProvenanceEventMemberKey = "event"

// The local record keys of a holder's canvas annotation of a received asset
// (#1578, receivedassets annotation.go): the aa:annotation and the
// aa:annotationMedia exactly as authorised and recorded, and for a revision
// or a withdrawal of an earlier one its aa:annotationChange
// (receivedassets annotation_lifecycle.go), projected by WireMembers under
// their wire names, unchanged on every attempt.
const (
	CanvasAnnotationMemberKey = "canvas_annotation"
	CanvasAnnotationMediaKey  = "canvas_annotation_media"
	CanvasAnnotationChangeKey = "canvas_annotation_change"
)

// carriesCanvasAnnotation reports whether a local payload is an object
// holding the canvas annotation members as JSON objects: the annotation and
// its media (a create), the same with an aa:annotationChange of operation
// revise (a revision), or the media and an aa:annotationChange of operation
// withdraw and no annotation (a withdrawal). Nothing else is a canvas
// annotation: a change of any other operation, a withdrawal with a body, or
// a revision without one.
func carriesCanvasAnnotation(payload []byte) bool {
	var local map[string]json.RawMessage
	if len(bytes.TrimSpace(payload)) == 0 || json.Unmarshal(payload, &local) != nil {
		return false
	}
	object := func(k string) bool {
		raw := bytes.TrimSpace(local[k])
		return len(raw) > 0 && raw[0] == '{'
	}
	if !object(CanvasAnnotationMediaKey) {
		return false
	}
	if _, has := local[CanvasAnnotationChangeKey]; !has {
		return object(CanvasAnnotationMemberKey)
	}
	if !object(CanvasAnnotationChangeKey) {
		return false
	}
	switch canvasAnnotationOperation(local[CanvasAnnotationChangeKey]) {
	case AnnotationChangeRevise:
		return object(CanvasAnnotationMemberKey)
	case AnnotationChangeWithdraw:
		_, body := local[CanvasAnnotationMemberKey]
		return !body
	}
	return false
}

// canvasAnnotationOperation is the operation a recorded aa:annotationChange
// names, "" when raw is not an object with a string operation. The whole
// change is checked against §17.5 on the built envelope
// (ValidateArchivalMembers) before anything is sent.
func canvasAnnotationOperation(raw json.RawMessage) string {
	var c struct {
		Operation string `json:"operation"`
	}
	if len(bytes.TrimSpace(raw)) == 0 || json.Unmarshal(raw, &c) != nil {
		return ""
	}
	return c.Operation
}

// LocalAnnotationChange is the aa:annotationChange a local canvas
// annotation record holds (CanvasAnnotationChangeKey), checked as §17.5 has
// a receiver check it for the activity actorURI recorded with id
// activityID. present false (and no error) for a create, which has none.
func LocalAnnotationChange(payload []byte, actorURI, activityID string) (c ArchivalAnnotationChange, present bool, err error) {
	var local map[string]json.RawMessage
	if len(bytes.TrimSpace(payload)) == 0 || json.Unmarshal(payload, &local) != nil {
		return ArchivalAnnotationChange{}, false, fmt.Errorf("%w: the local record is not an object", ErrNotFederated)
	}
	raw, ok := local[CanvasAnnotationChangeKey]
	if !ok {
		return ArchivalAnnotationChange{}, false, nil
	}
	c, err = ParseArchivalAnnotationChange(raw, actorURI, activityID)
	if err != nil {
		return ArchivalAnnotationChange{}, true, fmt.Errorf("%w: %w", ErrNotFederated, err)
	}
	return c, true, nil
}

// MetadataCaptureKey is the local record key of a metadata Update's
// captured snapshot (#1577, assetsend.RecordMetadataUpdate): the capture's
// JSON as one string. It is local only and never projected; its presence
// marks the record as a metadata Update.
const MetadataCaptureKey = "metadata_capture"

// AssetMetadataMemberKey is the payload key the delivery worker puts a
// metadata Update's built aa:metadata member under before WireMembers
// projects it (#1577). The stored local record never holds it.
const AssetMetadataMemberKey = "asset_metadata"

// FieldsCaptureKey is the local record key of a fields Update's captured
// snapshot (#1776, assetsend.RecordFieldsUpdate): the capture's JSON as one
// string. It is local only and never projected; its presence marks the
// record as a fields Update.
const FieldsCaptureKey = "fields_capture"

// AssetFieldsMemberKey is the payload key the delivery worker puts a fields
// Update's built aa:fields member under before WireMembers projects it
// (#1776). The stored local record never holds it.
const AssetFieldsMemberKey = "asset_fields"

// checkFieldsUpdateMembers checks a fields Update's projected members as
// §19 has a receiver check them: a valid aa:fields, and an aa:asset
// companion with no descriptive member, not even null or in another case.
// ValidateAssetFieldsMembers, which also needs the envelope, runs again on
// the built envelope.
func checkFieldsUpdateMembers(asset, fields json.RawMessage) error {
	if _, err := ParseAssetFields(fields); err != nil {
		return err
	}
	var keys map[string]json.RawMessage
	if err := json.Unmarshal(asset, &keys); err != nil {
		return fmt.Errorf("%w: %s is not an object", ErrArchivalInvalid, MemberArchivalAsset)
	}
	for name := range keys {
		for _, forbidden := range metadataForbiddenCompanion {
			if strings.EqualFold(name, forbidden) {
				return fieldsInvalid(MemberArchivalAsset, "must not carry a descriptive member beside "+MemberAssetFields)
			}
		}
	}
	return nil
}

// checkMetadataUpdateMembers checks a metadata Update's projected members
// as §18.2 has a receiver check them: a complete, valid aa:metadata, and
// an aa:asset companion with no descriptive member, not even null or in
// another case. ValidateAssetMetadataMembers, which also needs the
// envelope's actor and object, runs again on the built envelope.
func checkMetadataUpdateMembers(asset, metadata json.RawMessage) error {
	if _, err := ParseAssetMetadata(metadata); err != nil {
		return err
	}
	var keys map[string]json.RawMessage
	if err := json.Unmarshal(asset, &keys); err != nil {
		return fmt.Errorf("%w: %s is not an object", ErrArchivalInvalid, MemberArchivalAsset)
	}
	for name := range keys {
		for _, forbidden := range metadataForbiddenCompanion {
			if strings.EqualFold(name, forbidden) {
				return metadataInvalid(MemberArchivalAsset, "must not carry a descriptive member beside "+MemberAssetMetadata)
			}
		}
	}
	return nil
}
