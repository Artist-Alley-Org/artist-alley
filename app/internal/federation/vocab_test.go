// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// Catalogue membership tests. Per ADR 0042 every typed catalogue
// has a closed set + a .Valid() method; this file asserts both
// the membership map and the validity predicate stay in lockstep.
// A new value added to the const block without an entry in the
// matching KnownXxx map (or vice-versa) fails here.

package federation_test

import (
	"testing"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation"
)

func TestActivityTypeValid(t *testing.T) {
	known := []federation.ActivityType{
		federation.ActivityCreate, federation.ActivityUpdate, federation.ActivityDelete,
		federation.ActivityFollow, federation.ActivityAccept, federation.ActivityReject,
		federation.ActivityUndo, federation.ActivityLike, federation.ActivityAnnounce,
		federation.ActivityBlock,
		federation.ActivityAdd, federation.ActivityRemove,
		federation.ActivityAAShare, federation.ActivityAAUnshare,
		federation.ActivityAARevokeShare,
		federation.ActivityAAApprove, federation.ActivityAARequestChanges,
		federation.ActivityAAMarkReviewed, federation.ActivityAAAnnotation,
		federation.ActivityAAWorkflowTransition, federation.ActivityAAAssetVersion,
		federation.ActivityAASubscribe, federation.ActivityAAMention,
		federation.ActivityAAProvenance,
	}
	for _, t_ := range known {
		if !t_.Valid() {
			t.Errorf("declared activity type %q not in KnownActivityTypes", t_)
		}
	}
	if federation.ActivityType("aa:NotAType").Valid() {
		t.Error("unknown type should be invalid")
	}
	if federation.ActivityType("").Valid() {
		t.Error("empty type should be invalid")
	}
}

func TestActivityTypeMembershipParity(t *testing.T) {
	// Every declared const above MUST be in KnownActivityTypes
	// (the consts are the authoritative declaration; the map is
	// the O(1) lookup mirror). If they drift, this test catches.
	const expectedCount = 24
	if len(federation.KnownActivityTypes) != expectedCount {
		t.Errorf("KnownActivityTypes count drifted: got %d want %d (update both this test and the consts)",
			len(federation.KnownActivityTypes), expectedCount)
	}
}

func TestObjectTypeValid(t *testing.T) {
	known := []federation.ObjectType{
		federation.ObjectNote, federation.ObjectImage, federation.ObjectVideo,
		federation.ObjectDocument, federation.ObjectCollection, federation.ObjectOrderedCollection,
		federation.ObjectAAAsset, federation.ObjectAAPost, federation.ObjectAAWorkspace,
		federation.ObjectAABrandKit, federation.ObjectAACollection,
	}
	for _, k := range known {
		if !k.Valid() {
			t.Errorf("declared object type %q not in KnownObjectTypes", k)
		}
	}
	if federation.ObjectType("aa:Unknown").Valid() {
		t.Error("unknown object type should be invalid")
	}
}

func TestSignatureAlgorithmValid(t *testing.T) {
	if !federation.SignatureAlgEd25519.Valid() {
		t.Error("Ed25519 must be valid")
	}
	// v1 allowlist is exactly Ed25519 — no RSA, no HMAC, nothing else.
	for _, alg := range []federation.SignatureAlgorithm{
		"RSA", "rsa-sha256", "HMAC-SHA256", "hs2019", "", "ed25519", // case-sensitive: lowercase must NOT pass
	} {
		if alg.Valid() {
			t.Errorf("v1 allowlist breach: %q should not validate", alg)
		}
	}
}

func TestEncryptionAlgorithmValid(t *testing.T) {
	if !federation.EncryptionAlgNaClBox.Valid() {
		t.Error("nacl-box must be valid")
	}
	for _, alg := range []federation.EncryptionAlgorithm{"aes-gcm", "chacha20-poly1305", ""} {
		if alg.Valid() {
			t.Errorf("v1 allowlist breach: %q should not validate", alg)
		}
	}
}

func TestObjectKindValid(t *testing.T) {
	known := []federation.ObjectKind{
		federation.ObjectKindPost, federation.ObjectKindCollection,
		federation.ObjectKindWorkspace, federation.ObjectKindBrandKit,
		federation.ObjectKindAsset, federation.ObjectKindUser,
	}
	for _, k := range known {
		if !k.Valid() {
			t.Errorf("declared object kind %q not in KnownObjectKinds", k)
		}
	}
	if federation.ObjectKind("comment").Valid() {
		t.Error("'comment' should not be a valid object kind at v1 (comments aren't first-class shareable)")
	}
}

func TestTrustTierValid(t *testing.T) {
	for _, k := range []federation.TrustTier{
		federation.TrustConnected, federation.TrustDirectoryListed, federation.TrustAutoSync,
	} {
		if !k.Valid() {
			t.Errorf("declared trust tier %q not in KnownTrustTiers", k)
		}
	}
	if federation.TrustTier("trusted").Valid() {
		t.Error("'trusted' is not a defined tier; reject")
	}
}

// TestObjectVisibility_Contract pins the five-tier catalogue and what
// each tier means at the federation boundary (#1233). Which peers a
// federating tier actually reaches is the outbox resolver's job and
// is tested there on real Postgres; this pins the catalogue.
func TestObjectVisibility_Contract(t *testing.T) {
	want := map[federation.ObjectVisibility]bool{ // tier -> IsFederated
		federation.ObjectVisibilityPrivate:       false,
		federation.ObjectVisibilityOrgOnly:       false,
		federation.ObjectVisibilityFollowers:     true,
		federation.ObjectVisibilityExplicitShare: true,
		// public may federate, but only through a live explicit share.
		federation.ObjectVisibilityPublic: true,
	}
	if len(federation.KnownObjectVisibilities) != len(want) {
		t.Fatalf("KnownObjectVisibilities has %d tiers, want %d", len(federation.KnownObjectVisibilities), len(want))
	}
	for v, federates := range want {
		if !v.Valid() {
			t.Errorf("%q: Valid() = false; it is a legal tier in the schema CHECK", v)
		}
		if _, ok := federation.KnownObjectVisibilities[v]; !ok {
			t.Errorf("%q missing from KnownObjectVisibilities", v)
		}
		if got := v.IsFederated(); got != federates {
			t.Errorf("%q: IsFederated() = %v, want %v", v, got, federates)
		}
	}
	if federation.ObjectVisibilityPublic != "public" {
		t.Errorf("public tier string = %q; the schema stores \"public\"", federation.ObjectVisibilityPublic)
	}
	for _, v := range []federation.ObjectVisibility{"", "everyone", "PUBLIC", "public ", "fediverse"} {
		if v.Valid() {
			t.Errorf("%q: Valid() = true; not a tier", v)
		}
		if v.IsFederated() {
			t.Errorf("%q: IsFederated() = true; an unknown tier must never federate", v)
		}
	}
}

func TestEncryptionPolicyValid(t *testing.T) {
	for _, k := range []federation.EncryptionPolicy{
		federation.EncryptionPlaintext, federation.EncryptionE2E,
	} {
		if !k.Valid() {
			t.Errorf("declared encryption policy %q not in KnownEncryptionPolicies", k)
		}
	}
}

func TestShareScopeValid(t *testing.T) {
	for _, k := range federation.ShareScopeOrdered {
		if !k.Valid() {
			t.Errorf("ordered scope %q not in KnownShareScopes", k)
		}
	}
	if federation.ShareScope("admin").Valid() {
		t.Error("'admin' is an ACL grant, not a share scope; reject")
	}
}

// TestShareScope_LadderContract pins the v1 ladder of spec §7.5.1
// (erratum E7, #1524) and every coverage pair, positive and negative,
// plus the reserved `edit`, which must never be valid, never rank, never
// be covered by any grant and never be treated as remix.
func TestShareScope_LadderContract(t *testing.T) {
	want := []federation.ShareScope{"view", "comment", "annotate", "remix"}
	if len(federation.ShareScopeOrdered) != len(want) {
		t.Fatalf("ladder %v, want %v", federation.ShareScopeOrdered, want)
	}
	for i, s := range want {
		if federation.ShareScopeOrdered[i] != s {
			t.Fatalf("ladder %v, want %v", federation.ShareScopeOrdered, want)
		}
		if got := s.Rank(); got != i+1 {
			t.Errorf("%s rank %d, want %d", s, got, i+1)
		}
	}
	for gi, grant := range want {
		for ri, required := range want {
			if got := grant.Covers(required); got != (gi >= ri) {
				t.Errorf("%s covers %s = %v, want %v", grant, required, got, gi >= ri)
			}
		}
	}
	edit := federation.ShareScopeEditReserved
	if edit != "edit" || edit.Valid() || edit.Rank() != 0 {
		t.Fatalf(`reserved edit: value=%q valid=%v rank=%d; want "edit", false, 0`, edit, edit.Valid(), edit.Rank())
	}
	if _, ok := federation.KnownShareScopes[edit]; ok {
		t.Fatal("edit must not be in KnownShareScopes")
	}
	for _, grant := range want {
		if grant.Covers(edit) {
			t.Errorf("%s covers the reserved edit: editing the original must not be grantable", grant)
		}
		if edit.Covers(grant) {
			t.Errorf("reserved edit covers %s: it must not act as a grant (or as remix)", grant)
		}
	}
}

func TestShareScopeOrderedMatchesKnown(t *testing.T) {
	// Ordered must enumerate exactly the known set, no
	// drift in either direction.
	if len(federation.ShareScopeOrdered) != len(federation.KnownShareScopes) {
		t.Fatalf("Ordered and Known share-scope sets diverge in size: %d vs %d",
			len(federation.ShareScopeOrdered), len(federation.KnownShareScopes))
	}
	for _, s := range federation.ShareScopeOrdered {
		if _, ok := federation.KnownShareScopes[s]; !ok {
			t.Errorf("Ordered scope %q missing from KnownShareScopes", s)
		}
	}
}

func TestInboxStatusValid_AllSentinelsRegistered(t *testing.T) {
	// Every sentinel referenced in v1.md §12.1 must be in the
	// KnownInboxStatuses map. Iterate the values we expose +
	// confirm membership.
	sentinels := []federation.InboxStatus{
		federation.InboxStatusPending, federation.InboxStatusProcessed,
		federation.InboxStatusInvalidContext, federation.InboxStatusUnsigned,
		federation.InboxStatusUnsupportedAlgorithm, federation.InboxStatusSigMalformed,
		federation.InboxStatusSigInvalid, federation.InboxStatusUnknownKey,
		federation.InboxStatusUnknownField, federation.InboxStatusInvalidType,
		federation.InboxStatusInvalidActor, federation.InboxStatusInvalidObject,
		federation.InboxStatusInvalidPublished, federation.InboxStatusUnknownActor,
		federation.InboxStatusUnknownPeer, federation.InboxStatusPeerDisabled,
		federation.InboxStatusUnknownObject,
		federation.InboxStatusUnsharedObject,
		federation.InboxStatusEnvelopeSigMissing,
		federation.InboxStatusEncryptionRequired,
		federation.InboxStatusEncryptionNotSupported,
		federation.InboxStatusPlaintextTypeMismatch,
		federation.InboxStatusDecryptFailed,
		federation.InboxStatusUnsupportedActivity,
		federation.InboxStatusStaleRequest,
		federation.InboxStatusReplay, federation.InboxStatusError,
		federation.InboxStatusProfileNotNegotiated, federation.InboxStatusArchivalInvalid,
		federation.InboxStatusMetadataInvalid,
		federation.InboxStatusFieldsInvalid,
		federation.InboxStatusFixityMismatch,
		federation.InboxStatusInvalidMember,
		federation.InboxStatusPeerMuted, federation.InboxStatusContentFiltered,
	}
	for _, s := range sentinels {
		if _, ok := federation.KnownInboxStatuses[s]; !ok {
			t.Errorf("sentinel %q missing from KnownInboxStatuses", s)
		}
	}
	if len(federation.KnownInboxStatuses) != len(sentinels) {
		t.Errorf("count drift: KnownInboxStatuses=%d sentinels=%d",
			len(federation.KnownInboxStatuses), len(sentinels))
	}
}

// #73: the inbound filter catalogue is closed, ordered, and canonicalized
// without duplicates; a value outside it is refused.
func TestInboundFilter_Catalogue(t *testing.T) {
	want := []federation.InboundFilter{"post_snapshots", "comments", "reactions", "annotations", "asset_versions", "mature_asset_versions"}
	if len(federation.KnownInboundFilters) != len(want) {
		t.Fatalf("KnownInboundFilters = %v, want %v", federation.KnownInboundFilters, want)
	}
	for i, f := range want {
		if federation.KnownInboundFilters[i] != f || !f.Valid() {
			t.Errorf("filter %d: %q (valid %v), want %q", i, federation.KnownInboundFilters[i], f.Valid(), f)
		}
	}
	for _, bad := range []federation.InboundFilter{"", "Comments", "likes", "mature"} {
		if bad.Valid() {
			t.Errorf("%q is valid", bad)
		}
	}
	got, err := federation.CanonicalInboundFilters([]string{"mature_asset_versions", "comments", "post_snapshots", "comments"})
	if err != nil || len(got) != 3 || got[0] != "post_snapshots" || got[1] != "comments" || got[2] != "mature_asset_versions" {
		t.Errorf("canonical = %v, %v", got, err)
	}
	if got, err := federation.CanonicalInboundFilters(nil); err != nil || got == nil || len(got) != 0 {
		t.Errorf("canonical of none = %#v, %v; want an empty, non-nil list", got, err)
	}
	if _, err := federation.CanonicalInboundFilters([]string{"comments", "likes"}); err != federation.ErrInboundFilterInvalid {
		t.Errorf("invalid: err = %v", err)
	}
}

func TestOutboxStatusValid(t *testing.T) {
	for _, s := range []federation.OutboxStatus{
		federation.OutboxStatusQueued, federation.OutboxStatusSent,
		federation.OutboxStatusFailed, federation.OutboxStatusCancelled,
	} {
		if !s.Valid() {
			t.Errorf("outbox status %q must validate", s)
		}
	}
	if federation.OutboxStatus("retrying").Valid() {
		t.Error("'retrying' is not a defined status; reject")
	}
}

func TestContextV1Pinned(t *testing.T) {
	// The wire-format @context string is a contract surface;
	// changing it without a coordinated protocol-version bump
	// breaks every paired instance. Pin it.
	if federation.ContextV1 != "https://artist-alley.org/protocol/v1" {
		t.Errorf("ContextV1 drift — got %q, want artist-alley v1", federation.ContextV1)
	}
}
