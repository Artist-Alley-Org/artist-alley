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
// with original-transfer-1 or share-lifecycle-1 alone. With archival-1 the
// other checks are unchanged: a sealed aa:AssetVersion still needs its
// aa:asset (archival_invalid), and aa:AssetVersion without
// original-transfer-1 stays unsupported. A genuinely unsupported type, and a
// share type without share-lifecycle-1, stay unsupported_activity.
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
	// With archival-1: the required member and the secondary gate as before.
	if err := federation.ValidateMembers(env(federation.ActivityAAAssetVersion, true, nil), ctx(true, federation.ProfileArchival1, federation.ProfileOriginalTransfer1)); !errors.Is(err, federation.ErrArchivalInvalid) {
		t.Errorf("a sealed aa:AssetVersion with archival-1: %v, want archival_invalid (the member is required in clear)", err)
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
