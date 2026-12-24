// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// Capability vocabulary for Phase 1.22.I-d peer-handshake
// capability negotiation. The bilateral intersection of both
// peers' advertised sets is stored in federation_peers.capabilities
// (migration 00001). This file defines the typed constants the
// reference implementation recognises + the helpers callers use
// to check membership, intersect, gate dispatch.
//
// # Open vocabulary on the wire, closed dispatch in code
//
// Per ADR 0042 distributed catalogues: peers MAY advertise any
// string they like in their handshake envelope. We round-trip
// unknown values through the JSONB column so the peer-side truth
// is preserved (and so re-saving a row doesn't drop metadata),
// but we never DISPATCH on unknown values. SupportsE2E + future
// gate helpers only consult [KnownCapabilities].
//
// # MUST NOT advertise unimplemented capabilities
//
// A peer advertising `e2e-encrypted` MUST be able to decrypt; a
// peer advertising `nacl-box` MUST be able to encrypt with it.
// TestKnownCapabilities_AllHaveDispatchCases is the code-side
// enforcement — every entry in KnownCapabilities must map to a
// non-empty purpose via [purposeOf] (which the dispatch sites
// also consult).

package peer

import (
	"bytes"
	"encoding/json"
	"slices"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation"
)

// Capability is the typed wrapper for the strings carried in
// federation_peers.capabilities. Open type — peer-advertised
// values that aren't in [KnownCapabilities] still round-trip
// through this type cleanly.
type PeerCapability string

const (
	// CapE2EEncrypted — peer supports end-to-end encrypted
	// activity envelopes at all. Required for any encrypted
	// emission. Distinct from the algorithm capabilities below
	// so future versions can add CapPostQuantum or similar
	// without touching this gate.
	CapE2EEncrypted PeerCapability = "e2e-encrypted"

	// CapNaClBox — NaCl-box envelope construction (X25519 +
	// XSalsa20 + Poly1305 per https://nacl.cr.yp.to/box.html).
	// Decoupled from CapE2EEncrypted so future versions can add
	// CapAESGCM, CapChaCha20Poly1305 as alternatives without
	// breaking the gate's e2e meaning.
	CapNaClBox PeerCapability = "nacl-box"

	// CapX25519 — X25519 key agreement (RFC 7748). Decoupled
	// from CapNaClBox so future versions can add CapP256, CapX448.
	CapX25519 PeerCapability = "x25519"

	// CapEd25519EnvelopeSig: per-actor Ed25519 envelope
	// signatures (spec §5, erratum E1). Since #1526 the token is
	// true of this implementation: the outbox signs every envelope
	// with its actor's key and the inbox (single and batch) verifies
	// every envelope against the sending actor's pinned key, with
	// no unverified path. Builds before #1526 advertised the same
	// token while sending a placeholder signature; such a peer stays
	// paired (no re-pair is needed, the key id format is unchanged)
	// but its envelopes are refused with sig_malformed until it
	// upgrades. Nothing dispatches on the token itself: verification
	// applies to every peer.
	CapEd25519EnvelopeSig PeerCapability = "ed25519-envelope-sig"

	// CapHTTP2BatchedInbox — peer's /federation/inbox/batch
	// endpoint accepts multi-envelope POSTs (shipped 1.22.D-b-5).
	// Advertised so the delivery worker can pick the right
	// endpoint (currently the delivery worker always tries the
	// batched endpoint for ≥2 envelopes; future versions can
	// gate this on the capability).
	CapHTTP2BatchedInbox PeerCapability = "http2-batched-inbox"
)

// CapArchival1 is the archival-1 profile token (docs/spec/federation/
// v1.md §16-§17; #1513), with the peer-wide asset-state announcements of
// erratum E8 (§17.9, ADR 0109). Advertised in this private review
// candidate (#1574), together with CapOriginalTransfer1: the sender emits
// archival-1 members only on peer-wide, unsealed deliveries, and the
// receiver validates them (#1580), refuses a sealed or otherwise addressed
// asset-state announcement and imports a received asset under a peer-wide
// grant. Its asset types are applied only when original-transfer-1 is in
// the stored intersection as well. Published builds before this change do
// not advertise it, and a pairing with one never holds it; a pairing made
// before both sides advertised it gains it only by negotiating again
// (§16.2). asset-metadata-1 is advertised beside it (CapAssetMetadata1);
// derived-transfer-1 stays unadvertised.
const CapArchival1 PeerCapability = "archival-1"

// CapOriginalTransfer1 is the original-transfer-1 profile token
// (docs/spec/federation/v1.md §7.5.7 and §16; #1573). Holding it in the
// stored negotiated intersection is a precondition of every
// original-byte fetch decision (shares.CanPeerFetchOriginal). Advertised
// in this private review candidate (#1574), together with CapArchival1:
// the origin decides each signed fetch (#72, federation/cas), the receiver
// records the grant (#1571) and imports the original under a peer-wide
// grant (#1574). Published builds before this change do not advertise it,
// so every original-byte decision with such a peer still answers
// profile_not_negotiated.
const CapOriginalTransfer1 PeerCapability = "original-transfer-1"

// CapDerivedTransfer1 is the derived-transfer-1 profile token
// (docs/spec/federation/v1.md §7.5.7, §8.5.1 and §16.7; #1597, proposed
// ADR 0103). It is in effect only together with archival-1,
// original-transfer-1 and share-lifecycle-1, and holding all four in the
// stored negotiated intersection is a precondition of every access-copy
// decision (shares.CanPeerFetchAccessCopy). It grants nothing by itself.
// It is RESERVED, NOT ADVERTISED: the origin's signed access-copy route
// exists (federation/cas, §8.5.1), but no sender emits aa:accessTransfer
// and no receiver fetches one yet, so it stays out of KnownCapabilities
// and has no dispatch purpose (TestCapDerivedTransfer1_NotAdvertised).
const CapDerivedTransfer1 PeerCapability = "derived-transfer-1"

// CapAssetMetadata1 is the asset-metadata-1 profile token, exactly
// federation.ProfileAssetMetadata1 (docs/spec/federation/v1.md §18; #1577):
// the four-claim descriptive snapshot (title, description, rights,
// requiredStatement) on an asset Update. It is in effect with a peer only
// when the stored intersection holds it, archival-1 and
// original-transfer-1, and the sender and receiver recheck all three
// (§18.1) as before; it grants nothing by itself. Advertised in this
// private candidate (#1577); published builds before this change do not
// advertise it, and a pairing with one never holds it. A pairing made
// before both sides advertised it gains it only by negotiating again
// (§16.2).
const CapAssetMetadata1 = PeerCapability(federation.ProfileAssetMetadata1)

// CapAssetFields1 is the asset-fields-1 profile token, exactly
// federation.ProfileAssetFields1 (docs/spec/federation/v1.md §19; #1776,
// ADR 0110): the complete custom-value snapshot (aa:fields) on an asset
// Update. It is in effect with a peer only when the stored intersection
// holds it, asset-metadata-1, archival-1 and original-transfer-1
// (federation.AssetFieldsProfiles, §19.1), and the sender's producers,
// recorder and delivery re-check and the receiver's member checks all
// check the four. It grants nothing by itself: a received value is shown
// only under an operator's mapping approval and the record's own rule
// (ADR 0110 §5), and a value is offered only for a field the sending
// operator opted in. Advertised in this private candidate (#1776);
// published builds before it do not advertise it, and a pairing with one
// never holds it. A pairing made before both sides advertised it gains it
// only by negotiating again (§16.2); the stored set gaining all four
// queues the asset's current snapshot for that peer (migration 00145).
const CapAssetFields1 = PeerCapability(federation.ProfileAssetFields1)

// CapShareLifecycle1 is the share-lifecycle-1 profile token
// (docs/spec/federation/v1.md §16.6; #1571): aa:Share, aa:Unshare and
// aa:RevokeShare are sent and applied only between peers that both
// negotiated it, ordered by the signed aa:supersedes / aa:revokes
// references, never by a clock. Advertised since #1571, when the sender
// (reference members, per-recipient routing, the profile skip) and the
// receiver (the inbound grant record and its state machine) both shipped.
// A pairing made before either side advertised it lacks it until the
// peers negotiate again (§16.2), and until then no grant flows between
// them in either direction.
const CapShareLifecycle1 PeerCapability = "share-lifecycle-1"

// CapConversation1 is the conversation-1 profile token, exactly
// federation.ProfileConversation1 (docs/spec/federation/v1.md §16.8; #1608,
// ADR 0108). It is in effect with a peer only when the stored intersection
// holds both it and share-lifecycle-1 (federation.ConversationInEffect),
// and every sender and receiver decision checks that pair, together with
// the peer's state and the grant's owner and scope rules. Advertised in
// this private review candidate, so the normal handshake negotiates it
// with a peer that advertises it too. Published builds before this change
// do not advertise it, and a pairing with one never holds it. The draft
// wire contract is not frozen by this (Implementation status, S5), and it
// enables no asset profile by itself.
const CapConversation1 = PeerCapability(federation.ProfileConversation1)

// KnownCapabilities is the closed set this reference implementation
// recognises + dispatches on. Order is the order the handshake
// envelope emits them; receivers see the same order, the
// intersection helper preserves it.
//
// Implementation MUST NOT advertise a capability that isn't in
// this list. The TestKnownCapabilities_AllHaveDispatchCases test
// enforces it — any const here that doesn't map to a non-empty
// [purposeOf] result fails the test.
//
// # CapNaClBox rollout coordination (historical: removed at I-e,
// # restored at I-f)
//
// Per ADR 0049 §Track B rollout coordination: advertising a
// capability MUST imply both sides can honor it. I-e shipped the
// sender-side encrypt path; I-f ships the receiver-side decrypt
// path. The capability was REMOVED between I-e + I-f because if
// CapNaClBox were advertised across that gap, the I-d handshake
// would land it in the intersection, the I-e dispatcher would
// encrypt, and every encrypted envelope would fail inbound at
// the receiver until I-f shipped — a transient production
// breakage the removed-cap / re-add-at-I-f pattern prevents.
//
// Phase 1.22.I-f RESTORES CapNaClBox here as the final commit
// of the encryption arc. The on-disk capability set persisted
// for already-paired peers does NOT auto-refresh; an operator
// must trigger a re-pair (or wait for the next handshake
// round-trip) for the intersection to land CapNaClBox. The
// outbox resolver's per-peer gate (I-d) still works without the
// restore — it just emission-skips with reason
// capability_missing_naclbox until both sides advertise it.
var KnownCapabilities = CapabilitySet{
	CapE2EEncrypted,
	// CapNaClBox — restored in 1.22.I-f. See § rollout
	// coordination above for the I-e ↔ I-f gap rationale +
	// re-pair note.
	CapNaClBox,
	CapX25519,
	CapEd25519EnvelopeSig,
	CapHTTP2BatchedInbox,
	CapShareLifecycle1,
	CapConversation1,
	// #1574: the peer-wide archive profiles, advertised together (§17.9,
	// ADR 0109). derived-transfer-1 stays out.
	CapArchival1,
	CapOriginalTransfer1,
	// #1577: the four-claim descriptive snapshot, in effect only with
	// archival-1 and original-transfer-1 (§18.1).
	CapAssetMetadata1,
	// #1776: the custom-value snapshot, in effect only with the three
	// above (§19.1).
	CapAssetFields1,
}

// purposeOf maps a known Capability to a short human-readable
// purpose string. The map IS the dispatch catalogue —
// TestKnownCapabilities_AllHaveDispatchCases iterates
// KnownCapabilities + asserts each one returns a non-empty
// purpose, so it's impossible to add a const here without
// touching this switch.
//
// Returns "" for unknown / peer-advertised capabilities we don't
// understand. Callers use the empty-string check to decide
// whether to log + skip.
func purposeOf(c PeerCapability) string {
	switch c {
	case CapE2EEncrypted:
		return "envelope encryption supported (gates SupportsE2E)"
	case CapNaClBox:
		return "NaCl-box envelope construction (X25519 + XSalsa20 + Poly1305)"
	case CapX25519:
		return "X25519 key agreement for NaCl-box recipient encryption"
	case CapEd25519EnvelopeSig:
		return "per-actor Ed25519 envelope signatures, signed and verified (#1526)"
	case CapHTTP2BatchedInbox:
		return "/federation/inbox/batch endpoint accepts multi-envelope POSTs"
	case CapShareLifecycle1:
		return "aa:Share / aa:Unshare applied as inbound grants, ordered by signed aa:supersedes / aa:revokes (#1571)"
	case CapConversation1:
		return "conversation of a shared post (aa:post, aa:audience) sent and applied only with share-lifecycle-1 also negotiated (#1608)"
	case CapArchival1:
		return "archival-1 members on peer-wide, unsealed asset-state announcements, validated and applied with original-transfer-1 also negotiated (§17.9, #1574)"
	case CapOriginalTransfer1:
		return "signed original-file fetch under a grant carrying aa:originalTransfer, decided per request by the origin (§7.5.7, §8.5, #1573)"
	case CapAssetMetadata1:
		return "the four-claim aa:metadata snapshot on an asset Update, sent and applied only with archival-1 and original-transfer-1 also negotiated (§18, #1577)"
	case CapAssetFields1:
		return "the complete aa:fields custom-value snapshot on an asset Update, sent and applied only with asset-metadata-1, archival-1 and original-transfer-1 also negotiated (§19, #1776)"
	default:
		return ""
	}
}

// CapabilitySet is the typed array carried in
// federation_peers.capabilities + exchanged on the wire as the
// supported_capabilities field of the handshake envelope.
//
// nil + empty slice are semantically equivalent everywhere
// (CapabilitySet(nil).Has(x) == false, Intersect(nil, anything)
// is empty, etc.) — MarshalJSON normalises nil to "[]" so the
// JSONB column never stores `null`.
type CapabilitySet []PeerCapability

// Has reports whether the set contains c. O(n) scan; sets are
// small (single-digit entries in practice), so a linear scan
// avoids the overhead of building a map for one-shot checks.
func (s CapabilitySet) Has(c PeerCapability) bool {
	return slices.Contains(s, c)
}

// Intersect returns the capabilities present in both a and b,
// preserving the order from a. Used at handshake completion on
// both sides to record what BOTH peers support.
//
// Returns an empty CapabilitySet (not nil) so JSON marshal
// produces "[]" consistently regardless of intersection size.
func Intersect(a, b CapabilitySet) CapabilitySet {
	out := make(CapabilitySet, 0, len(a))
	for _, c := range a {
		if b.Has(c) {
			out = append(out, c)
		}
	}
	return out
}

// SupportsE2E is the gate I-e + I-g consume: returns true iff
// the set includes ALL of (CapE2EEncrypted, CapNaClBox,
// CapX25519). Triple-AND because the three can shift
// independently — a future peer might advertise e2e + aes-gcm
// + x25519 but not nacl-box; this gate stays specific to the
// nacl-box path. Future algorithm gates (SupportsE2E_AESGCM,
// SupportsPQ_KEM, etc.) sit alongside this one without changing it.
func (s CapabilitySet) SupportsE2E() bool {
	return s.Has(CapE2EEncrypted) && s.Has(CapNaClBox) && s.Has(CapX25519)
}

// MarshalJSON normalises the nil case to "[]" so the JSONB
// column never stores `null`. Without this override, json.Marshal
// of a nil []Capability emits the JSON literal `null` which
// fails the federation_peers.capabilities NOT NULL constraint.
func (s CapabilitySet) MarshalJSON() ([]byte, error) {
	if s == nil {
		return []byte("[]"), nil
	}
	// Round-trip via []string so we don't recurse into our
	// own MarshalJSON.
	out := make([]string, len(s))
	for i, c := range s {
		out[i] = string(c)
	}
	return json.Marshal(out)
}

// UnmarshalJSON parses a JSON array of strings into the typed
// CapabilitySet. Unknown values are PRESERVED — re-saving a row
// loaded from the DB doesn't drop peer-side metadata we don't
// understand.
func (s *CapabilitySet) UnmarshalJSON(b []byte) error {
	// Tolerate JSON null + empty input as empty set rather than
	// erroring; sqlc's RawMessage path can produce either form.
	if len(b) == 0 || bytes.Equal(b, []byte("null")) {
		*s = CapabilitySet{}
		return nil
	}
	var raw []string
	if err := json.Unmarshal(b, &raw); err != nil {
		return err
	}
	out := make(CapabilitySet, len(raw))
	for i, c := range raw {
		out[i] = PeerCapability(c)
	}
	*s = out
	return nil
}
