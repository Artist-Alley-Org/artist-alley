// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

package federation_test

import (
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation"
)

// #1574 sender: an aa:AssetVersion of an asset federates; its only wire
// member is the aa:asset the delivery worker built, sent only to a peer
// with archival-1 and original-transfer-1 and only when it matches §17.2.

const avAsset = "https://a.example/assets/6f1c2b8e-2d4a-4c1e-9b7a-0c3d5e7f9a11"

func avMember(t *testing.T) json.RawMessage {
	t.Helper()
	h := strings.Repeat("ab", 32)
	raw, err := json.Marshal(map[string]any{
		"id":      avAsset,
		"version": map[string]any{"id": avAsset + "/versions/1", "number": 1, "created": "2026-11-20T10:00:00Z", "predecessor": nil},
		"files": []map[string]any{{"role": "original", "contentUri": "cas://" + h,
			"checksums": []map[string]string{{"algorithm": "sha256", "value": h}}, "size": 3, "mediaType": "image/png"}},
		"sensitivity": "public", "mature": false,
	})
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// avPayload is a local record plus the built member, as the delivery
// worker hands it to WireMembers.
func avPayload(t *testing.T, member json.RawMessage) []byte {
	t.Helper()
	local := map[string]json.RawMessage{
		"share_id":          json.RawMessage(`"0b2b4f5e-6a3b-4c1d-9e8f-1a2b3c4d5e6f"`),
		"share_activity_id": json.RawMessage(`"1b2b4f5e-6a3b-4c1d-9e8f-1a2b3c4d5e6f"`),
		"asset_id":          json.RawMessage(`"6f1c2b8e-2d4a-4c1e-9b7a-0c3d5e7f9a11"`),
		"version_id":        json.RawMessage(`"2b2b4f5e-6a3b-4c1d-9e8f-1a2b3c4d5e6f"`),
	}
	if member != nil {
		local[federation.AssetVersionMemberKey] = member
	}
	b, err := json.Marshal(local)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestFederated_AssetVersionOfAnAssetOnly(t *testing.T) {
	if !federation.Federated(federation.ActivityAAAssetVersion, "asset", nil) {
		t.Fatal("an aa:AssetVersion of an asset does not federate")
	}
	for _, kind := range []string{"", "post", "collection", "comment"} {
		if federation.Federated(federation.ActivityAAAssetVersion, kind, nil) {
			t.Errorf("an aa:AssetVersion of %q federates", kind)
		}
	}
}

func TestWireMembers_AssetVersion(t *testing.T) {
	both := func(tok string) bool {
		return tok == federation.ProfileArchival1 || tok == federation.ProfileOriginalTransfer1
	}
	for name, negotiated := range map[string]func(string) bool{
		"no profile":               nil,
		"archival-1 only":          func(tok string) bool { return tok == federation.ProfileArchival1 },
		"original-transfer-1 only": func(tok string) bool { return tok == federation.ProfileOriginalTransfer1 },
	} {
		_, err := federation.WireMembers(federation.ActivityAAAssetVersion, "asset", avPayload(t, avMember(t)), negotiated)
		if !errors.Is(err, federation.ErrNotFederated) || !errors.Is(err, federation.ErrProfileNotNegotiated) {
			t.Errorf("%s: %v, want not federated: profile not negotiated", name, err)
		}
	}

	wire, err := federation.WireMembers(federation.ActivityAAAssetVersion, "asset", avPayload(t, avMember(t)), both)
	if err != nil {
		t.Fatal(err)
	}
	if len(wire) != 1 || string(wire[federation.MemberArchivalAsset]) != string(avMember(t)) {
		t.Fatalf("wire members %v, want exactly the built aa:asset", wire)
	}

	// No member built, or one §17.2 refuses: never sent.
	if _, err := federation.WireMembers(federation.ActivityAAAssetVersion, "asset", avPayload(t, nil), both); !errors.Is(err, federation.ErrNotFederated) {
		t.Errorf("without a member: %v", err)
	}
	var bad map[string]any
	_ = json.Unmarshal(avMember(t), &bad)
	bad["files"] = []any{}
	raw, _ := json.Marshal(bad)
	if _, err := federation.WireMembers(federation.ActivityAAAssetVersion, "asset", avPayload(t, raw), both); !errors.Is(err, federation.ErrNotFederated) ||
		!errors.Is(err, federation.ErrArchivalInvalid) {
		t.Errorf("an empty file set: %v, want not federated: archival invalid", err)
	}
	if _, err := federation.WireMembers(federation.ActivityAAAssetVersion, "post", avPayload(t, avMember(t)), both); !errors.Is(err, federation.ErrNotFederated) {
		t.Errorf("of a post: %v", err)
	}
}

// #1575: an asset's Delete is its withdrawal. Its only wire member is
// the aa:tombstone the delivery worker built from the last sealed version,
// sent only with both profiles and only when it matches §17.3; inbound,
// a Delete carrying aa:tombstone is admitted only under archival-1, for
// an asset on the actor's own origin.

func avTombstone(t *testing.T, id string) json.RawMessage {
	t.Helper()
	h := strings.Repeat("ab", 32)
	raw, err := json.Marshal(map[string]any{
		"id": id, "formerType": "aa:Asset", "deleted": "2026-11-21T09:00:00Z", "lastVersion": avAsset + "/versions/1",
		"files": []map[string]any{{"role": "original", "contentUri": "cas://" + h,
			"checksums": []map[string]string{{"algorithm": "sha256", "value": h}}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func avWithdrawalPayload(t *testing.T, member json.RawMessage) []byte {
	t.Helper()
	local := map[string]json.RawMessage{
		"asset_id":       json.RawMessage(`"6f1c2b8e-2d4a-4c1e-9b7a-0c3d5e7f9a11"`),
		"target_peer_id": json.RawMessage(`"4b2b4f5e-6a3b-4c1d-9e8f-1a2b3c4d5e6f"`),
		"deleted":        json.RawMessage(`"2026-11-21T09:00:00Z"`),
	}
	if member != nil {
		local[federation.AssetTombstoneMemberKey] = member
	}
	b, err := json.Marshal(local)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestFederated_DeleteOfAnAsset(t *testing.T) {
	if !federation.Federated(federation.ActivityDelete, "asset", nil) {
		t.Fatal("an asset's Delete does not federate")
	}
	for _, kind := range []string{"", "post", "collection"} {
		if federation.Federated(federation.ActivityDelete, kind, nil) {
			t.Errorf("a Delete of %q federates", kind)
		}
	}
	// #1575: an asset's Update (its mature and aiProvenance flags)
	// federates; an Update of a post or a collection still does not.
	if !federation.Federated(federation.ActivityUpdate, "asset", nil) {
		t.Error("an asset's Update does not federate")
	}
	for _, kind := range []string{"", "post", "collection"} {
		if federation.Federated(federation.ActivityUpdate, kind, nil) {
			t.Errorf("an Update of %q federates", kind)
		}
	}
}

func TestWireMembers_AssetWithdrawal(t *testing.T) {
	both := func(tok string) bool {
		return tok == federation.ProfileArchival1 || tok == federation.ProfileOriginalTransfer1
	}
	for name, negotiated := range map[string]func(string) bool{
		"no profile":               nil,
		"archival-1 only":          func(tok string) bool { return tok == federation.ProfileArchival1 },
		"original-transfer-1 only": func(tok string) bool { return tok == federation.ProfileOriginalTransfer1 },
	} {
		_, err := federation.WireMembers(federation.ActivityDelete, "asset", avWithdrawalPayload(t, avTombstone(t, avAsset)), negotiated)
		if !errors.Is(err, federation.ErrNotFederated) || !errors.Is(err, federation.ErrProfileNotNegotiated) {
			t.Errorf("%s: %v, want not federated: profile not negotiated", name, err)
		}
	}
	wire, err := federation.WireMembers(federation.ActivityDelete, "asset", avWithdrawalPayload(t, avTombstone(t, avAsset)), both)
	if err != nil {
		t.Fatal(err)
	}
	if len(wire) != 1 || string(wire[federation.MemberArchivalTombstone]) != string(avTombstone(t, avAsset)) {
		t.Fatalf("wire members %v, want exactly the built aa:tombstone (no local record field)", wire)
	}
	if _, err := federation.WireMembers(federation.ActivityDelete, "asset", avWithdrawalPayload(t, nil), both); !errors.Is(err, federation.ErrNotFederated) {
		t.Errorf("without a member: %v", err)
	}
	var bad map[string]any
	_ = json.Unmarshal(avTombstone(t, avAsset), &bad)
	bad["formerType"] = "Note"
	raw, _ := json.Marshal(bad)
	if _, err := federation.WireMembers(federation.ActivityDelete, "asset", avWithdrawalPayload(t, raw), both); !errors.Is(err, federation.ErrNotFederated) ||
		!errors.Is(err, federation.ErrArchivalInvalid) {
		t.Errorf("a tombstone §17.3 refuses: %v, want not federated: archival invalid", err)
	}
}

func TestValidateMembers_AssetWithdrawal(t *testing.T) {
	archival := federation.MemberContext{
		Negotiated: func(tok string) bool { return tok == federation.ProfileArchival1 },
		Applied:    func(federation.ActivityType) bool { return true },
	}
	del := func(object string, member json.RawMessage) *federation.Envelope {
		return &federation.Envelope{Context: federation.ContextV1, Type: federation.ActivityDelete,
			ID: "https://a.example/activities/d1", Actor: "https://a.example/users/alice", Object: object,
			Extra: map[string]json.RawMessage{federation.MemberArchivalTombstone: member}}
	}
	if err := federation.ValidateMembers(del(avAsset, avTombstone(t, avAsset)), archival); err != nil {
		t.Fatalf("a valid withdrawal: %v", err)
	}
	none := archival
	none.Negotiated = nil
	if err := federation.ValidateMembers(del(avAsset, avTombstone(t, avAsset)), none); !errors.Is(err, federation.ErrProfileNotNegotiated) {
		t.Errorf("without archival-1: %v", err)
	}
	foreign := "https://b.example/assets/6f1c2b8e-2d4a-4c1e-9b7a-0c3d5e7f9a11"
	if err := federation.ValidateMembers(del(foreign, avTombstone(t, foreign)), archival); !errors.Is(err, federation.ErrInvalidMember) {
		t.Errorf("an asset on another origin: %v", err)
	}
	if err := federation.ValidateMembers(del(avAsset, avTombstone(t, avAsset+"x")), archival); !errors.Is(err, federation.ErrArchivalInvalid) {
		t.Errorf("a tombstone of another object: %v", err)
	}
	// A withdrawal carries nothing a comment retraction does.
	e := del(avAsset, avTombstone(t, avAsset))
	e.Extra[federation.MemberObjectType] = json.RawMessage(`"Note"`)
	if err := federation.ValidateMembers(e, archival); !errors.Is(err, federation.ErrUnknownField) {
		t.Errorf("object_type beside aa:tombstone: %v", err)
	}
}

// #1575: an asset's Update carries its mature and aiProvenance flags. Its
// only wire member is the aa:asset the delivery worker built from what was
// recorded, sent only with both profiles; inbound, an Update carrying
// aa:asset is admitted only under archival-1, for an asset on the actor's
// own origin, and an edit of a comment is unchanged.
func TestWireMembers_AssetFlagUpdate(t *testing.T) {
	both := func(tok string) bool {
		return tok == federation.ProfileArchival1 || tok == federation.ProfileOriginalTransfer1
	}
	for name, negotiated := range map[string]func(string) bool{
		"no profile":               nil,
		"archival-1 only":          func(tok string) bool { return tok == federation.ProfileArchival1 },
		"original-transfer-1 only": func(tok string) bool { return tok == federation.ProfileOriginalTransfer1 },
	} {
		_, err := federation.WireMembers(federation.ActivityUpdate, "asset", avPayload(t, avMember(t)), negotiated)
		if !errors.Is(err, federation.ErrNotFederated) || !errors.Is(err, federation.ErrProfileNotNegotiated) {
			t.Errorf("%s: %v, want not federated: profile not negotiated", name, err)
		}
	}
	wire, err := federation.WireMembers(federation.ActivityUpdate, "asset", avPayload(t, avMember(t)), both)
	if err != nil {
		t.Fatal(err)
	}
	if len(wire) != 1 || string(wire[federation.MemberArchivalAsset]) != string(avMember(t)) {
		t.Fatalf("wire members %v, want exactly the built aa:asset (no object_type, no content)", wire)
	}
	if _, err := federation.WireMembers(federation.ActivityUpdate, "asset", avPayload(t, nil), both); !errors.Is(err, federation.ErrNotFederated) {
		t.Errorf("without a member: %v", err)
	}
	var bad map[string]any
	_ = json.Unmarshal(avMember(t), &bad)
	delete(bad, "mature")
	raw, _ := json.Marshal(bad)
	if _, err := federation.WireMembers(federation.ActivityUpdate, "asset", avPayload(t, raw), both); !errors.Is(err, federation.ErrNotFederated) ||
		!errors.Is(err, federation.ErrArchivalInvalid) {
		t.Errorf("a member §17.2 refuses: %v, want not federated: archival invalid", err)
	}
}

func TestValidateMembers_AssetFlagUpdate(t *testing.T) {
	archival := federation.MemberContext{
		Negotiated: func(tok string) bool { return tok == federation.ProfileArchival1 },
		Applied:    func(federation.ActivityType) bool { return true },
	}
	upd := func(object string, member json.RawMessage) *federation.Envelope {
		return &federation.Envelope{Context: federation.ContextV1, Type: federation.ActivityUpdate,
			ID: "https://a.example/activities/u1", Actor: "https://a.example/users/alice", Object: object,
			Extra: map[string]json.RawMessage{federation.MemberArchivalAsset: member}}
	}
	if err := federation.ValidateMembers(upd(avAsset, avMember(t)), archival); err != nil {
		t.Fatalf("a valid asset Update: %v", err)
	}
	none := archival
	none.Negotiated = nil
	if err := federation.ValidateMembers(upd(avAsset, avMember(t)), none); !errors.Is(err, federation.ErrProfileNotNegotiated) {
		t.Errorf("without archival-1: %v", err)
	}
	foreign := "https://b.example/assets/6f1c2b8e-2d4a-4c1e-9b7a-0c3d5e7f9a11"
	var m map[string]any
	_ = json.Unmarshal(avMember(t), &m)
	m["id"] = foreign
	foreignMember, _ := json.Marshal(m)
	if err := federation.ValidateMembers(upd(foreign, foreignMember), archival); !errors.Is(err, federation.ErrInvalidMember) {
		t.Errorf("an asset on another origin: %v", err)
	}
	if err := federation.ValidateMembers(upd(avAsset+"x", avMember(t)), archival); !errors.Is(err, federation.ErrArchivalInvalid) {
		t.Errorf("a member of another object: %v", err)
	}
	// An asset Update carries nothing a comment edit does.
	for _, extra := range []string{federation.MemberObjectType, federation.MemberContent} {
		e := upd(avAsset, avMember(t))
		e.Extra[extra] = json.RawMessage(`"Note"`)
		if err := federation.ValidateMembers(e, archival); !errors.Is(err, federation.ErrUnknownField) {
			t.Errorf("%s beside aa:asset: %v", extra, err)
		}
	}
}

// #1574 (§17.1, §17.8): a Create carrying aa:asset is an origin's Create of
// its own asset, admitted exactly where aa:AssetVersion is applied (the
// registry's archival-1 and original-transfer-1 gate, read through Applied),
// never as a comment. A Create without aa:asset is still a comment in the
// same context.
func TestValidateMembers_AssetCreate(t *testing.T) {
	ctx := func(assetVersionApplied bool, profiles ...string) federation.MemberContext {
		return federation.MemberContext{
			Negotiated: func(tok string) bool { return slices.Contains(profiles, tok) },
			Applied: func(typ federation.ActivityType) bool {
				return typ != federation.ActivityAAAssetVersion || assetVersionApplied
			},
		}
	}
	both := ctx(true, federation.ProfileArchival1, federation.ProfileOriginalTransfer1)
	create := func(object string, member json.RawMessage) *federation.Envelope {
		return &federation.Envelope{Context: federation.ContextV1, Type: federation.ActivityCreate,
			ID: "https://a.example/activities/c1", Actor: "https://a.example/users/alice", Object: object,
			Extra: map[string]json.RawMessage{federation.MemberArchivalAsset: member}}
	}
	if e := create(avAsset, avMember(t)); !federation.IsAssetCreate(e) || federation.IsAssetCreate(&federation.Envelope{Type: federation.ActivityUpdate, Extra: e.Extra}) {
		t.Fatal("IsAssetCreate: a Create carrying aa:asset, and only that")
	}
	if err := federation.ValidateMembers(create(avAsset, avMember(t)), both); err != nil {
		t.Fatalf("a valid asset Create: %v", err)
	}
	if err := federation.ValidateMembers(create(avAsset, avMember(t)), ctx(false, federation.ProfileArchival1)); !errors.Is(err, federation.ErrUnsupportedActivity) {
		t.Errorf("where aa:AssetVersion is not applied (no original-transfer-1): %v, want unsupported_activity", err)
	}
	if err := federation.ValidateMembers(create(avAsset, avMember(t)), ctx(true, federation.ProfileOriginalTransfer1)); !errors.Is(err, federation.ErrProfileNotNegotiated) {
		t.Errorf("without archival-1: %v, want profile_not_negotiated", err)
	}
	foreign := "https://b.example/assets/6f1c2b8e-2d4a-4c1e-9b7a-0c3d5e7f9a11"
	var m map[string]any
	_ = json.Unmarshal(avMember(t), &m)
	m["id"] = foreign
	foreignMember, _ := json.Marshal(m)
	if err := federation.ValidateMembers(create(foreign, foreignMember), both); !errors.Is(err, federation.ErrInvalidMember) {
		t.Errorf("an asset on another origin: %v, want invalid_member", err)
	}
	if err := federation.ValidateMembers(create(avAsset+"x", avMember(t)), both); !errors.Is(err, federation.ErrArchivalInvalid) {
		t.Errorf("a member of another object: %v, want archival_invalid", err)
	}
	// An asset Create carries none of a comment's members.
	for _, extra := range []string{federation.MemberObjectType, federation.MemberContent, federation.MemberInReplyTo} {
		e := create(avAsset, avMember(t))
		e.Extra[extra] = json.RawMessage(`"Note"`)
		if err := federation.ValidateMembers(e, both); !errors.Is(err, federation.ErrUnknownField) {
			t.Errorf("%s beside aa:asset: %v, want unknown_field", extra, err)
		}
	}
	// A comment Create is unchanged, whatever the asset gate says.
	comment := &federation.Envelope{Context: federation.ContextV1, Type: federation.ActivityCreate,
		ID: "https://a.example/activities/c2", Actor: "https://a.example/users/alice", Object: "https://b.example/posts/6f1c2b8e-2d4a-4c1e-9b7a-0c3d5e7f9a11",
		Extra: map[string]json.RawMessage{federation.MemberObjectType: json.RawMessage(`"Note"`), federation.MemberContent: json.RawMessage(`"hello"`)}}
	for _, c := range []federation.MemberContext{both, ctx(false), ctx(false, federation.ProfileArchival1)} {
		if federation.IsAssetCreate(comment) {
			t.Fatal("a comment is not an asset Create")
		}
		if err := federation.ValidateMembers(comment, c); err != nil {
			t.Errorf("a comment Create: %v", err)
		}
	}
}

// §16.3 (#1574): an archival-only type (aa:AssetVersion, aa:Provenance,
// aa:Annotation) from a peer without archival-1 is profile_not_negotiated
// on its type alone: with or without a member in clear, sealed or not, and
// with original-transfer-1 or share-lifecycle-1 alone. With archival-1 a
// sealed aa:AssetVersion is refused unsupported_activity on what is in clear
// (§17.9.3, erratum E8), after its outer object is checked and without its
// aa:asset being required; aa:AssetVersion without original-transfer-1 stays
// unsupported. A genuinely unsupported type, and a share type without
// share-lifecycle-1, stay unsupported_activity.
func TestValidateMembers_ArchivalOnlyTypesNeedArchival1(t *testing.T) {
	if got := []bool{federation.ArchivalGated(federation.ActivityAAAssetVersion), federation.ArchivalGated(federation.ActivityAAProvenance),
		federation.ArchivalGated(federation.ActivityAAAnnotation), federation.ArchivalGated(federation.ActivityUpdate),
		federation.ArchivalGated(federation.ActivityDelete), federation.ArchivalGated(federation.ActivityAAShare)}; !reflect.DeepEqual(got, []bool{true, true, true, false, false, false}) {
		t.Fatalf("ArchivalGated: %v", got)
	}
	env := func(typ federation.ActivityType, sealed bool, extra map[string]json.RawMessage) *federation.Envelope {
		e := &federation.Envelope{Context: federation.ContextV1, Type: typ, ID: "https://a.example/activities/" + string(typ),
			Actor: "https://a.example/users/alice", Object: avAsset, Extra: extra}
		if sealed {
			e.Encryption = &federation.EncryptionBlock{Algorithm: federation.EncryptionAlgNaClBoxV1,
				SenderKeyID: "https://a.example/users/alice#encryption-key", SenderKeyVersion: 1,
				RecipientKeyID: "https://b.example/users/bob#encryption-key", RecipientKeyVersion: 1,
				Nonce: federation.Base64Bytes("nnnnnnnnnnnnnnnnnnnnnnnn"), Ciphertext: federation.Base64Bytes("ciphertext")}
		}
		return e
	}
	ctx := func(applied bool, profiles ...string) federation.MemberContext {
		return federation.MemberContext{
			Negotiated: func(tok string) bool { return slices.Contains(profiles, tok) },
			Applied:    func(federation.ActivityType) bool { return applied },
		}
	}
	for _, profiles := range [][]string{nil, {federation.ProfileOriginalTransfer1}, {federation.ProfileShareLifecycle1}} {
		for _, typ := range []federation.ActivityType{federation.ActivityAAAssetVersion, federation.ActivityAAProvenance, federation.ActivityAAAnnotation} {
			for name, e := range map[string]*federation.Envelope{
				"no member in clear": env(typ, false, nil),
				"sealed whole":       env(typ, true, nil),
			} {
				if err := federation.ValidateMembers(e, ctx(false, profiles...)); !errors.Is(err, federation.ErrProfileNotNegotiated) {
					t.Errorf("%v %s %s: %v, want profile_not_negotiated", profiles, typ, name, err)
				}
			}
		}
		withMember := env(federation.ActivityAAAssetVersion, false, map[string]json.RawMessage{federation.MemberArchivalAsset: avMember(t)})
		if err := federation.ValidateMembers(withMember, ctx(false, profiles...)); !errors.Is(err, federation.ErrProfileNotNegotiated) {
			t.Errorf("%v aa:AssetVersion with aa:asset: %v", profiles, err)
		}
	}
	// With archival-1 and original-transfer-1, a sealed aa:AssetVersion is an
	// asset-state announcement by its type: refused unsupported_activity at
	// receipt, never opened, its aa:asset not required (§17.9.3). What is
	// decided in clear first keeps its reason: a member beside the encryption
	// block, and an outer object that is not the actor's own asset.
	both := ctx(true, federation.ProfileArchival1, federation.ProfileOriginalTransfer1)
	if err := federation.ValidateMembers(env(federation.ActivityAAAssetVersion, true, nil), both); !errors.Is(err, federation.ErrUnsupportedActivity) ||
		!strings.Contains(err.Error(), "never sealed") {
		t.Errorf("a sealed aa:AssetVersion with both profiles: %v, want unsupported_activity (§17.9.3)", err)
	}
	if err := federation.ValidateMembers(env(federation.ActivityAAAssetVersion, true, map[string]json.RawMessage{federation.MemberArchivalAsset: avMember(t)}), both); !errors.Is(err, federation.ErrInvalidMember) {
		t.Errorf("a sealed aa:AssetVersion with aa:asset in clear: %v, want invalid_member", err)
	}
	foreign := env(federation.ActivityAAAssetVersion, true, nil)
	foreign.Object = "https://b.example/assets/6f1c2b8e-2d4a-4c1e-9b7a-0c3d5e7f9a11"
	if err := federation.ValidateMembers(foreign, both); !errors.Is(err, federation.ErrInvalidMember) {
		t.Errorf("a sealed aa:AssetVersion of another origin's asset: %v, want invalid_member", err)
	}
	// The clear object of a sealed aa:AssetVersion must be a canonical §8.2
	// asset URI on the actor's origin before the type is refused: a
	// same-origin object of another kind, or a malformed asset id, is
	// invalid_member, not unsupported_activity.
	for name, object := range map[string]string{
		"a post of the actor's origin": "https://a.example/posts/6f1c2b8e-2d4a-4c1e-9b7a-0c3d5e7f9a11",
		"an asset path without a UUID": "https://a.example/assets/x",
		"an upper-case UUID":           "https://a.example/assets/6F1C2B8E-2D4A-4C1E-9B7A-0C3D5E7F9A11",
		"an asset URI with a query":    avAsset + "?v=1",
		"an asset URI with a sub-path": avAsset + "/versions/1",
	} {
		e := env(federation.ActivityAAAssetVersion, true, nil)
		e.Object = object
		if err := federation.ValidateMembers(e, both); !errors.Is(err, federation.ErrInvalidMember) {
			t.Errorf("a sealed aa:AssetVersion whose object is %s: %v, want invalid_member", name, err)
		}
	}
	// The plaintext object rule is unchanged: an object on the actor's origin
	// that its aa:asset names is accepted as before.
	var lax map[string]any
	_ = json.Unmarshal(avMember(t), &lax)
	lax["id"] = "https://a.example/assets/x"
	laxMember, _ := json.Marshal(lax)
	plain := env(federation.ActivityAAAssetVersion, false, map[string]json.RawMessage{federation.MemberArchivalAsset: laxMember})
	plain.Object = "https://a.example/assets/x"
	if err := federation.ValidateMembers(plain, both); err != nil {
		t.Errorf("a plaintext aa:AssetVersion of a non-UUID asset path: %v, want accepted as before", err)
	}
	if err := federation.ValidateMembers(env(federation.ActivityAAAssetVersion, true, nil), ctx(false, federation.ProfileArchival1)); !errors.Is(err, federation.ErrUnsupportedActivity) ||
		strings.Contains(err.Error(), "never sealed") {
		t.Errorf("a sealed aa:AssetVersion where it is not applied: %v, want the ordinary unsupported_activity", err)
	}
	if err := federation.ValidateMembers(env(federation.ActivityAAAssetVersion, false, map[string]json.RawMessage{federation.MemberArchivalAsset: avMember(t)}),
		ctx(false, federation.ProfileArchival1)); !errors.Is(err, federation.ErrUnsupportedActivity) {
		t.Errorf("aa:AssetVersion with archival-1 but not applied (no original-transfer-1): %v, want unsupported_activity", err)
	}
	// Other types are unchanged.
	if err := federation.ValidateMembers(env(federation.ActivityFollow, false, nil), ctx(false)); !errors.Is(err, federation.ErrUnsupportedActivity) {
		t.Errorf("Follow: %v, want unsupported_activity", err)
	}
	if err := federation.ValidateMembers(env(federation.ActivityAAShare, false, nil), ctx(false)); !errors.Is(err, federation.ErrUnsupportedActivity) {
		t.Errorf("aa:Share without share-lifecycle-1: %v, want unsupported_activity", err)
	}
}

// §17.9.2 (#1574, erratum E8): an asset-state announcement is addressed to
// the receiving peer as a whole, in exactly two forms: no to and no cc, or
// this receiver's origin alone in to with no cc. Anything else is
// unsupported_activity, decided last, so a refusal decided earlier keeps its
// reason. The address matrix runs on one representative shape
// (aa:AssetVersion); each other classified shape (a Create and an Update
// carrying aa:asset, an Update also carrying aa:metadata, a Delete carrying
// aa:tombstone) gets one accepted and one refused case. Activities outside
// the class keep §3's to and cc.
func TestValidateMembers_AssetStateAddressing(t *testing.T) {
	const local = "https://b.example"
	mc := amAllProfiles
	mc.LocalOrigin = local
	base := func(typ federation.ActivityType, extra map[string]json.RawMessage) *federation.Envelope {
		return &federation.Envelope{Context: federation.ContextV1, Type: typ, ID: "https://a.example/activities/" + string(typ),
			Actor: "https://a.example/users/alice", Object: avAsset, Extra: extra}
	}
	version := func() *federation.Envelope {
		return base(federation.ActivityAAAssetVersion, map[string]json.RawMessage{federation.MemberArchivalAsset: avMember(t)})
	}
	actor := []string{local + "/users/bob"}

	// The matrix, on aa:AssetVersion. The origin entry is compared as
	// received: a path, a trailing slash, another case or a default port is
	// not this origin.
	type addressing struct{ to, cc []string }
	for name, a := range map[string]addressing{
		"no to and no cc":                  {nil, nil},
		"empty to and empty cc":            {[]string{}, []string{}},
		"this instance alone in to":        {[]string{local}, nil},
		"this instance alone, cc is empty": {[]string{local}, []string{}},
	} {
		e := version()
		e.To, e.CC = a.to, a.cc
		if err := federation.ValidateMembers(e, mc); err != nil {
			t.Errorf("%s: %v, want accepted", name, err)
		}
	}
	for name, a := range map[string]addressing{
		"an actor of this instance in to":     {actor, nil},
		"this instance with a trailing slash": {[]string{local + "/"}, nil},
		"this instance with a path":           {[]string{local + "/inbox"}, nil},
		"this instance in another case":       {[]string{"https://B.example"}, nil},
		"this instance with a default port":   {[]string{local + ":443"}, nil},
		"another instance in to":              {[]string{"https://c.example"}, nil},
		"the sender's instance in to":         {[]string{"https://a.example"}, nil},
		"this instance twice":                 {[]string{local, local}, nil},
		"this instance beside an actor":       {[]string{local, actor[0]}, nil},
		"this instance in cc":                 {nil, []string{local}},
		"this instance in to, an actor in cc": {[]string{local}, actor},
		"an empty string in to":               {[]string{""}, nil},
		"a string that is not a URI in to":    {[]string{"peer"}, nil},
	} {
		e := version()
		e.To, e.CC = a.to, a.cc
		if err := federation.ValidateMembers(e, mc); !errors.Is(err, federation.ErrUnsupportedActivity) || !strings.Contains(err.Error(), "§17.9.2") {
			t.Errorf("%s: %v, want unsupported_activity (§17.9.2)", name, err)
		}
	}
	// With this receiver's origin unknown, only no to and no cc is accepted.
	unknown := mc
	unknown.LocalOrigin = ""
	if err := federation.ValidateMembers(version(), unknown); err != nil {
		t.Errorf("no addressing, origin unknown: %v", err)
	}
	e := version()
	e.To = []string{local}
	if err := federation.ValidateMembers(e, unknown); !errors.Is(err, federation.ErrUnsupportedActivity) {
		t.Errorf("an instance in to, origin unknown: %v, want unsupported_activity", err)
	}

	// Every other classified shape: this instance alone accepted, an actor
	// refused.
	for shape, mk := range map[string]func() *federation.Envelope{
		"Create of an asset": func() *federation.Envelope {
			return base(federation.ActivityCreate, map[string]json.RawMessage{federation.MemberArchivalAsset: avMember(t)})
		},
		"Update of an asset": func() *federation.Envelope {
			return base(federation.ActivityUpdate, map[string]json.RawMessage{federation.MemberArchivalAsset: avMember(t)})
		},
		"Update with aa:metadata": func() *federation.Envelope { return amUpdate(t, amValid()) },
		"Delete of an asset": func() *federation.Envelope {
			return base(federation.ActivityDelete, map[string]json.RawMessage{federation.MemberArchivalTombstone: avTombstone(t, avAsset)})
		},
	} {
		ok := mk()
		ok.To = []string{local}
		if err := federation.ValidateMembers(ok, mc); err != nil {
			t.Errorf("%s, this instance alone in to: %v, want accepted", shape, err)
		}
		named := mk()
		named.To = actor
		if err := federation.ValidateMembers(named, mc); !errors.Is(err, federation.ErrUnsupportedActivity) || !strings.Contains(err.Error(), "§17.9.2") {
			t.Errorf("%s, an actor in to: %v, want unsupported_activity (§17.9.2)", shape, err)
		}
	}

	// Refusals decided before the addressing keep their own reasons.
	withActor := func(e *federation.Envelope) *federation.Envelope { e.To = actor; return e }
	noProfile := mc
	noProfile.Negotiated = nil
	if err := federation.ValidateMembers(withActor(version()), noProfile); !errors.Is(err, federation.ErrProfileNotNegotiated) {
		t.Errorf("no profile, named: %v, want profile_not_negotiated", err)
	}
	notApplied := mc
	notApplied.Applied = func(typ federation.ActivityType) bool { return typ != federation.ActivityAAAssetVersion }
	if err := federation.ValidateMembers(withActor(base(federation.ActivityCreate, map[string]json.RawMessage{federation.MemberArchivalAsset: avMember(t)})), notApplied); !errors.Is(err, federation.ErrUnsupportedActivity) ||
		strings.Contains(err.Error(), "§17.9.2") {
		t.Errorf("not applied, named: %v, want the ordinary unsupported_activity", err)
	}
	otherObject := withActor(base(federation.ActivityUpdate, map[string]json.RawMessage{federation.MemberArchivalAsset: avMember(t)}))
	otherObject.Object = avAsset + "x"
	if err := federation.ValidateMembers(otherObject, mc); !errors.Is(err, federation.ErrArchivalInvalid) {
		t.Errorf("a member of another object, named: %v, want archival_invalid", err)
	}
	foreign := withActor(version())
	foreign.Object = "https://c.example/assets/6f1c2b8e-2d4a-4c1e-9b7a-0c3d5e7f9a11"
	var m map[string]any
	_ = json.Unmarshal(avMember(t), &m)
	m["id"] = foreign.Object
	foreign.Extra[federation.MemberArchivalAsset], _ = json.Marshal(m)
	if err := federation.ValidateMembers(foreign, mc); !errors.Is(err, federation.ErrInvalidMember) {
		t.Errorf("another origin's asset, named: %v, want invalid_member", err)
	}
	extra := withActor(base(federation.ActivityCreate, map[string]json.RawMessage{federation.MemberArchivalAsset: avMember(t)}))
	extra.Extra[federation.MemberObjectType] = json.RawMessage(`"Note"`)
	if err := federation.ValidateMembers(extra, mc); !errors.Is(err, federation.ErrUnknownField) {
		t.Errorf("an undefined member, named: %v, want unknown_field", err)
	}
	if err := federation.ValidateMembers(withActor(amUpdate(t, json.RawMessage(`{}`))), mc); !errors.Is(err, federation.ErrMetadataInvalid) {
		t.Errorf("an invalid aa:metadata, named: %v, want metadata_invalid", err)
	}

	// Outside the class, to and cc keep their §3 meaning: a comment Create
	// and an aa:Provenance naming actors are accepted.
	comment := &federation.Envelope{Context: federation.ContextV1, Type: federation.ActivityCreate,
		ID: "https://a.example/activities/c9", Actor: "https://a.example/users/alice", Object: local + "/posts/6f1c2b8e-2d4a-4c1e-9b7a-0c3d5e7f9a11",
		To: actor, CC: []string{local + "/users/carol"},
		Extra: map[string]json.RawMessage{federation.MemberObjectType: json.RawMessage(`"Note"`), federation.MemberContent: json.RawMessage(`"hello"`)}}
	if err := federation.ValidateMembers(comment, mc); err != nil {
		t.Errorf("a comment Create naming actors: %v", err)
	}
	provenance := provenanceEnvelope(t, func(e *federation.Envelope) { e.To, e.CC = actor, []string{local + "/users/carol"} })
	if err := federation.ValidateMembers(provenance, memberCtx([]string{federation.ProfileArchival1, federation.ProfileOriginalTransfer1},
		[]string{string(federation.ActivityAAProvenance)})); err != nil {
		t.Errorf("an aa:Provenance naming actors: %v", err)
	}
}
