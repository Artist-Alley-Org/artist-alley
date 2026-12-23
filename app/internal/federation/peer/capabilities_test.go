// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// Unit tests for the Phase 1.22.I-d capability vocabulary.
// Pure data + JSON tests; no DB dependency, no skip on
// AA_DB_PASSWORD.

package peer

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation"
)

func TestCapabilitySet_Has_True(t *testing.T) {
	s := CapabilitySet{CapE2EEncrypted, CapNaClBox, CapX25519}
	for _, want := range []PeerCapability{CapE2EEncrypted, CapNaClBox, CapX25519} {
		if !s.Has(want) {
			t.Errorf("Has(%q) = false, want true", want)
		}
	}
}

func TestCapabilitySet_Has_False(t *testing.T) {
	s := CapabilitySet{CapE2EEncrypted}
	for _, want := range []PeerCapability{CapNaClBox, CapX25519, CapEd25519EnvelopeSig, "unknown-cap"} {
		if s.Has(want) {
			t.Errorf("Has(%q) = true, want false", want)
		}
	}
}

func TestIntersect_OverlapOnly(t *testing.T) {
	a := CapabilitySet{CapE2EEncrypted, CapNaClBox, CapX25519, CapHTTP2BatchedInbox}
	b := CapabilitySet{CapNaClBox, CapX25519, CapEd25519EnvelopeSig}
	got := Intersect(a, b)
	want := CapabilitySet{CapNaClBox, CapX25519}
	if !slices.Equal(got, want) {
		t.Errorf("Intersect = %v, want %v", got, want)
	}
}

func TestIntersect_PreservesOrderFromFirstArg(t *testing.T) {
	a := CapabilitySet{CapX25519, CapE2EEncrypted, CapNaClBox}
	b := CapabilitySet{CapNaClBox, CapE2EEncrypted, CapX25519}
	got := Intersect(a, b)
	want := CapabilitySet{CapX25519, CapE2EEncrypted, CapNaClBox} // a's order
	if !slices.Equal(got, want) {
		t.Errorf("Intersect = %v, want %v (a's order)", got, want)
	}
}

func TestIntersect_EmptyOneSide_ReturnsEmpty(t *testing.T) {
	got := Intersect(CapabilitySet{CapE2EEncrypted, CapNaClBox}, CapabilitySet{})
	if len(got) != 0 {
		t.Errorf("Intersect(non-empty, []) = %v, want []", got)
	}
	got = Intersect(CapabilitySet{}, CapabilitySet{CapE2EEncrypted, CapNaClBox})
	if len(got) != 0 {
		t.Errorf("Intersect([], non-empty) = %v, want []", got)
	}
	// Intersect must never return nil — JSON marshal of a nil
	// CapabilitySet emits "[]" per the override, so this is
	// belt-and-braces: callers can use the result as-is in the
	// SetPeerCapabilities sqlc arg without a nil check.
	if got == nil {
		t.Errorf("Intersect returned nil; want empty non-nil slice")
	}
}

func TestIntersect_NoOverlap_ReturnsEmpty(t *testing.T) {
	a := CapabilitySet{CapE2EEncrypted, CapNaClBox}
	b := CapabilitySet{CapEd25519EnvelopeSig, CapHTTP2BatchedInbox}
	got := Intersect(a, b)
	if len(got) != 0 {
		t.Errorf("Intersect (no overlap) = %v, want []", got)
	}
}

func TestSupportsE2E_AllThree_True(t *testing.T) {
	s := CapabilitySet{CapE2EEncrypted, CapNaClBox, CapX25519}
	if !s.SupportsE2E() {
		t.Errorf("SupportsE2E = false, want true with all three caps present")
	}
	// Order doesn't matter.
	s = CapabilitySet{CapX25519, CapE2EEncrypted, CapNaClBox}
	if !s.SupportsE2E() {
		t.Errorf("SupportsE2E = false on reordered set; want true")
	}
	// Extra caps in the set don't change the answer.
	s = CapabilitySet{CapE2EEncrypted, CapNaClBox, CapX25519, CapHTTP2BatchedInbox, "future-cap"}
	if !s.SupportsE2E() {
		t.Errorf("SupportsE2E = false with extra caps present; want true")
	}
}

func TestSupportsE2E_MissingE2E_False(t *testing.T) {
	s := CapabilitySet{CapNaClBox, CapX25519}
	if s.SupportsE2E() {
		t.Errorf("SupportsE2E = true without CapE2EEncrypted; want false")
	}
}

func TestSupportsE2E_MissingNaClBox_False(t *testing.T) {
	s := CapabilitySet{CapE2EEncrypted, CapX25519}
	if s.SupportsE2E() {
		t.Errorf("SupportsE2E = true without CapNaClBox; want false")
	}
}

func TestSupportsE2E_MissingX25519_False(t *testing.T) {
	s := CapabilitySet{CapE2EEncrypted, CapNaClBox}
	if s.SupportsE2E() {
		t.Errorf("SupportsE2E = true without CapX25519; want false")
	}
}

func TestSupportsE2E_EmptySet_False(t *testing.T) {
	if (CapabilitySet{}).SupportsE2E() {
		t.Errorf("SupportsE2E = true on empty set; want false")
	}
	if CapabilitySet(nil).SupportsE2E() {
		t.Errorf("SupportsE2E = true on nil set; want false")
	}
}

// TestKnownCapabilities_AllHaveDispatchCases is the code-side
// enforcement of "MUST NOT advertise unimplemented capabilities."
// Every entry in KnownCapabilities must map to a non-empty
// purposeOf result — purposeOf IS the dispatch catalogue, so a
// const added to KnownCapabilities without a switch case here
// fails the test.
func TestKnownCapabilities_AllHaveDispatchCases(t *testing.T) {
	for _, c := range KnownCapabilities {
		if got := purposeOf(c); got == "" {
			t.Errorf("KnownCapabilities entry %q has no dispatch case in purposeOf; "+
				"either add a case or remove the const from KnownCapabilities",
				c)
		}
	}
}

func TestPurposeOf_ReturnsEmptyForUnknown(t *testing.T) {
	// Symmetric coverage: a value NOT in KnownCapabilities MUST
	// produce empty purposeOf. Guards against the default case
	// silently mapping unknowns to a non-empty string.
	for _, c := range []PeerCapability{"unknown-cap", "future-pq-kem", ""} {
		if got := purposeOf(c); got != "" {
			t.Errorf("purposeOf(%q) = %q, want empty (unknown cap)", c, got)
		}
	}
}

func TestCapabilitySet_JSON_RoundtripKnownValues(t *testing.T) {
	in := CapabilitySet{CapE2EEncrypted, CapNaClBox, CapX25519}
	raw, err := json.Marshal(in)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	// Sanity: known caps serialise as their string values.
	want := `["e2e-encrypted","nacl-box","x25519"]`
	if string(raw) != want {
		t.Errorf("Marshal = %s, want %s", raw, want)
	}
	var out CapabilitySet
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}
	if !slices.Equal(in, out) {
		t.Errorf("Roundtrip: got %v want %v", out, in)
	}
}

func TestCapabilitySet_JSON_NilMarshalsAsEmptyArray(t *testing.T) {
	// Without the override, Go's reflection-based json.Marshal
	// of a nil []PeerCapability emits the literal `null`, which
	// fails the federation_peers.capabilities NOT NULL constraint
	// at INSERT/UPDATE time. The override prevents that.
	raw, err := json.Marshal(CapabilitySet(nil))
	if err != nil {
		t.Fatalf("Marshal nil: %v", err)
	}
	if string(raw) != "[]" {
		t.Errorf("nil Marshal = %s, want []", raw)
	}
}

func TestCapabilitySet_JSON_UnmarshalNullProducesEmpty(t *testing.T) {
	// Symmetric: a stored row that somehow ended up with the JSON
	// literal `null` (legacy data, manual DB edit, peer with a
	// buggy implementation) must unmarshal to an empty set, not
	// error. The DB constraint should prevent this state but the
	// in-process parser stays defensive.
	var s CapabilitySet
	if err := json.Unmarshal([]byte("null"), &s); err != nil {
		t.Fatalf("Unmarshal null: %v", err)
	}
	if len(s) != 0 {
		t.Errorf("null unmarshalled to %v, want empty", s)
	}
}

func TestCapabilitySet_UnmarshalUnknownCapability_Preserves(t *testing.T) {
	// Per ADR 0042 distributed catalogues: peers MAY advertise
	// capabilities we don't recognise. Loading a row that contains
	// them MUST round-trip — re-saving the row doesn't drop the
	// peer-side metadata. Helps the operator surface "peer advertises
	// X but we don't know what that means" diagnostics rather than
	// silently dropping the field.
	in := []byte(`["e2e-encrypted","future-pq-kem","compression-brotli"]`)
	var s CapabilitySet
	if err := json.Unmarshal(in, &s); err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}
	if len(s) != 3 {
		t.Fatalf("len = %d, want 3", len(s))
	}
	if s[0] != CapE2EEncrypted ||
		s[1] != "future-pq-kem" ||
		s[2] != "compression-brotli" {
		t.Errorf("preserved values = %v", s)
	}
	// Has on unknown values works without special-casing.
	if !s.Has("future-pq-kem") {
		t.Errorf("Has(unknown) should return true when the value is present")
	}
	// SupportsE2E still answers correctly even with unknowns in
	// the set (the gate only consults known caps).
	if s.SupportsE2E() {
		t.Errorf("SupportsE2E should be false — only CapE2EEncrypted present, not the triple")
	}
	// Round-trip — unknown values survive a Marshal-Unmarshal pass.
	raw, err := json.Marshal(s)
	if err != nil {
		t.Fatalf("Re-Marshal: %v", err)
	}
	if !strings.Contains(string(raw), "future-pq-kem") {
		t.Errorf("re-marshalled output dropped unknown cap: %s", raw)
	}
}

// archivalNegotiation is the advertised-set check shared by the two
// archive profiles of #1574: c is in KnownCapabilities exactly once, has
// a dispatch purpose, lands exactly once in the intersection two
// instances of this build store, and is absent from it when either side
// does not advertise it (an older build).
func archivalNegotiation(t *testing.T, c PeerCapability) {
	t.Helper()
	once := func(set CapabilitySet) bool {
		n := 0
		for _, x := range set {
			if x == c {
				n++
			}
		}
		return n == 1
	}
	if !once(KnownCapabilities) {
		t.Fatalf("%s is not in KnownCapabilities exactly once: %v", c, KnownCapabilities)
	}
	if purposeOf(c) == "" {
		t.Errorf("%s has no dispatch purpose", c)
	}
	if got := Intersect(KnownCapabilities, KnownCapabilities); !once(got) {
		t.Errorf("two instances of this build store %v, want %s exactly once", got, c)
	}
	var older CapabilitySet
	for _, x := range KnownCapabilities {
		if x != c {
			older = append(older, x)
		}
	}
	if Intersect(KnownCapabilities, older).Has(c) || Intersect(older, KnownCapabilities).Has(c) {
		t.Errorf("%s was negotiated with a peer that does not advertise it", c)
	}
}

// #1574 (§16, §17.9, ADR 0109): archival-1 is advertised in the normal
// capability set of this private review candidate, together with
// original-transfer-1, and negotiated only with a peer that advertises it.
func TestCapArchival1_Advertised(t *testing.T) {
	if CapArchival1 != "archival-1" || string(CapArchival1) != federation.ProfileArchival1 {
		t.Fatalf("token drifted: %q", CapArchival1)
	}
	archivalNegotiation(t, CapArchival1)
}

// #1574 (§7.5.7, §16): original-transfer-1 is advertised in the normal
// capability set of this private review candidate, together with
// archival-1, as the exact federation.ProfileOriginalTransfer1, and
// negotiated only with a peer that advertises it.
func TestCapOriginalTransfer1_Advertised(t *testing.T) {
	if CapOriginalTransfer1 != "original-transfer-1" || string(CapOriginalTransfer1) != federation.ProfileOriginalTransfer1 {
		t.Fatalf("token drifted: %q", CapOriginalTransfer1)
	}
	archivalNegotiation(t, CapOriginalTransfer1)
}

// TestCapDerivedTransfer1_NotAdvertised pins #1597's rule: the
// derived-transfer-1 profile is reserved but not advertised until the
// access-copy route, the share member and the receiver all exist, so a
// handshake never offers it and a negotiated intersection never contains
// it, even when the other side claims it.
func TestCapDerivedTransfer1_NotAdvertised(t *testing.T) {
	if CapDerivedTransfer1 != "derived-transfer-1" {
		t.Fatalf("token drifted: %q", CapDerivedTransfer1)
	}
	if KnownCapabilities.Has(CapDerivedTransfer1) {
		t.Fatal("derived-transfer-1 is in KnownCapabilities before the access-copy route, member and receiver exist (#1597)")
	}
	theirs := append(CapabilitySet{CapDerivedTransfer1}, KnownCapabilities...)
	if Intersect(KnownCapabilities, theirs).Has(CapDerivedTransfer1) {
		t.Fatal("derived-transfer-1 reached a negotiated intersection")
	}
	if purposeOf(CapDerivedTransfer1) != "" {
		t.Error("derived-transfer-1 has a dispatch purpose; it must stay undispatched until implemented")
	}
}

// TestConversation1_Advertised pins the private review candidate's exact
// normal capability set: conversation-1 (#1608), the exact
// federation.ProfileConversation1, once with a dispatch purpose, the two
// archive profiles of #1574 after it, asset-metadata-1 (#1577), the exact
// federation.ProfileAssetMetadata1, once after them with a dispatch
// purpose, and asset-fields-1 (#1776), the exact
// federation.ProfileAssetFields1, once last with a dispatch purpose.
// derived-transfer-1 stays unadvertised.
func TestConversation1_Advertised(t *testing.T) {
	if CapConversation1 != "conversation-1" || string(CapConversation1) != federation.ProfileConversation1 {
		t.Fatalf("token drifted: %q", CapConversation1)
	}
	if CapAssetMetadata1 != "asset-metadata-1" || string(CapAssetMetadata1) != federation.ProfileAssetMetadata1 {
		t.Fatalf("token drifted: %q", CapAssetMetadata1)
	}
	if CapAssetFields1 != "asset-fields-1" || string(CapAssetFields1) != federation.ProfileAssetFields1 {
		t.Fatalf("token drifted: %q", CapAssetFields1)
	}
	want := CapabilitySet{CapE2EEncrypted, CapNaClBox, CapX25519, CapEd25519EnvelopeSig, CapHTTP2BatchedInbox, CapShareLifecycle1, CapConversation1,
		CapArchival1, CapOriginalTransfer1, CapAssetMetadata1, CapAssetFields1}
	// Every dependency of asset-fields-1 is advertised with it (§19.1).
	for _, tok := range federation.AssetFieldsProfiles {
		if !KnownCapabilities.Has(PeerCapability(tok)) {
			t.Errorf("%s is not advertised beside %s", tok, CapAssetFields1)
		}
	}
	if !slices.Equal(KnownCapabilities, want) {
		t.Fatalf("KnownCapabilities = %v, want %v", KnownCapabilities, want)
	}
	for _, c := range []PeerCapability{CapConversation1, CapAssetMetadata1, CapAssetFields1} {
		if purposeOf(c) == "" {
			t.Errorf("%s has no dispatch purpose", c)
		}
	}
	if KnownCapabilities.Has(CapDerivedTransfer1) || purposeOf(CapDerivedTransfer1) != "" {
		t.Errorf("%s is advertised or dispatched; it stays out of the normal set", CapDerivedTransfer1)
	}
}

// TestConversation1_InEffectOnlyWithBothProfiles is the bilateral
// intersection the handshake stores on both sides (Intersect of our
// KnownCapabilities with the other side's advertisement, handshake.go),
// read through the production gate federation.ConversationInEffect. It
// separates the three cases: neither or only one side advertises
// conversation-1 (not negotiated), conversation-1 without
// share-lifecycle-1 (negotiated, not in effect), and both (in effect).
func TestConversation1_InEffectOnlyWithBothProfiles(t *testing.T) {
	without := func(drop PeerCapability) CapabilitySet {
		var out CapabilitySet
		for _, c := range KnownCapabilities {
			if c != drop {
				out = append(out, c)
			}
		}
		return out
	}
	inEffect := func(s CapabilitySet) bool {
		return federation.ConversationInEffect(func(tok string) bool { return s.Has(PeerCapability(tok)) })
	}
	cases := []struct {
		name         string
		ours, theirs CapabilitySet
		negotiated   bool
		effect       bool
	}{
		{"the other side advertises nothing", KnownCapabilities, CapabilitySet{}, false, false},
		{"the other side lacks conversation-1 (an older build)", KnownCapabilities, without(CapConversation1), false, false},
		{"only the other side advertises conversation-1", without(CapConversation1), KnownCapabilities, false, false},
		{"conversation-1 without share-lifecycle-1", KnownCapabilities, without(CapShareLifecycle1), true, false},
		{"conversation-1 alone", KnownCapabilities, CapabilitySet{CapConversation1}, true, false},
		{"both profiles", KnownCapabilities, CapabilitySet{CapShareLifecycle1, CapConversation1}, true, true},
		{"both profiles beside asset and unknown tokens", KnownCapabilities,
			append(CapabilitySet{"future-pq-kem", CapArchival1, CapOriginalTransfer1, CapDerivedTransfer1}, KnownCapabilities...), true, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			for _, side := range []struct {
				who    string
				stored CapabilitySet
			}{{"ours", Intersect(c.ours, c.theirs)}, {"theirs", Intersect(c.theirs, c.ours)}} {
				if got := side.stored.Has(CapConversation1); got != c.negotiated {
					t.Errorf("%s stored %v: conversation-1 negotiated %v, want %v", side.who, side.stored, got, c.negotiated)
				}
				if got := inEffect(side.stored); got != c.effect {
					t.Errorf("%s stored %v: in effect %v, want %v", side.who, side.stored, got, c.effect)
				}
				// derived-transfer-1 is never advertised, so never stored;
				// the archive profiles (#1574) are covered by
				// TestCapArchival1_Advertised and
				// TestCapOriginalTransfer1_Advertised.
				if side.stored.Has(CapDerivedTransfer1) {
					t.Errorf("%s stored %v: %s negotiated", side.who, side.stored, CapDerivedTransfer1)
				}
			}
		})
	}
}
