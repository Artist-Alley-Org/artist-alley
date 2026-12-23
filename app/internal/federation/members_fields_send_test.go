// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// #1776: the sender's projection of a fields Update (WireMembers). A local
// record carrying a fields capture is projected to exactly aa:asset and
// aa:fields, only under all four stored tokens, and refused whole for
// anything else: it is never stripped to a flags-only Update and never
// sent beside aa:metadata.

package federation_test

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation"
)

// fieldsPayload is a fields Update's local record after the worker built
// its members: local fields, the capture, the built aa:asset and the built
// aa:fields (nil leaves a key out).
func fieldsPayload(t *testing.T, asset, fields json.RawMessage, capture bool) []byte {
	t.Helper()
	m := map[string]any{
		"share_id": "8d2e6c1a-1111-4222-8333-444455556666", "asset_id": "6f1c2b8e-2d4a-4c1e-9b7a-0c3d5e7f9a11",
		"version_number": 1, "version_id": "7a1c2b8e-2d4a-4c1e-9b7a-0c3d5e7f9a11", "sensitivity": "public", "mature": false,
		"notes": "LOCAL-ONLY",
	}
	if capture {
		m[federation.FieldsCaptureKey] = `{"v":1,"member":"{}","sources":[],"withheld":{"read_gated":1}}`
	}
	if asset != nil {
		m["asset"] = asset
	}
	if fields != nil {
		m[federation.AssetFieldsMemberKey] = fields
	}
	b, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func fieldsAll(tok string) bool { return slices.Contains(federation.AssetFieldsProfiles, tok) }

func TestWireMembers_FieldsUpdateCarriesExactlyBothMembers(t *testing.T) {
	for name, member := range map[string]json.RawMessage{"one entry": afValid(), "an empty snapshot (a clear)": afMember()} {
		out, err := federation.WireMembers(federation.ActivityUpdate, "asset", fieldsPayload(t, avMember(t), member, true), fieldsAll)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if got := sendKeys(out); !slices.Equal(got, []string{federation.MemberArchivalAsset, federation.MemberAssetFields}) {
			t.Fatalf("%s: members %v", name, got)
		}
		if string(out[federation.MemberAssetFields]) != string(member) {
			t.Fatalf("%s: aa:fields %s", name, out[federation.MemberAssetFields])
		}
		raw, _ := json.Marshal(out)
		for _, local := range []string{"LOCAL-ONLY", "share_id", "version_id", federation.FieldsCaptureKey, federation.AssetFieldsMemberKey,
			"read_gated", `"sources"`} {
			if strings.Contains(string(raw), local) {
				t.Errorf("%s: %q is on the wire", name, local)
			}
		}
	}
}

// Each of the four stored tokens is required; a missing one is
// profile_not_negotiated, and nothing is projected.
func TestWireMembers_FieldsUpdateNeedsAllFourProfiles(t *testing.T) {
	payload := fieldsPayload(t, avMember(t), afValid(), true)
	for _, missing := range federation.AssetFieldsProfiles {
		out, err := federation.WireMembers(federation.ActivityUpdate, "asset", payload, func(tok string) bool {
			return tok != missing && fieldsAll(tok)
		})
		if !errors.Is(err, federation.ErrNotFederated) || !errors.Is(err, federation.ErrProfileNotNegotiated) || out != nil {
			t.Errorf("without %s: %v %v", missing, sendKeys(out), err)
		}
	}
}

// A fields Update is refused whole, never sent as flags only: a missing,
// null or invalid built member, only one of capture and built member, a
// descriptive companion, a wire aa:fields in the local record, a metadata
// capture beside it, and a capture on any other activity.
func TestWireMembers_AFieldsRecordIsNeverStripped(t *testing.T) {
	type tc struct {
		typ     federation.ActivityType
		kind    string
		payload []byte
	}
	with := func(base []byte, extra map[string]any) []byte {
		var m map[string]any
		if err := json.Unmarshal(base, &m); err != nil {
			t.Fatal(err)
		}
		for k, v := range extra {
			m[k] = v
		}
		b, _ := json.Marshal(m)
		return b
	}
	full := fieldsPayload(t, avMember(t), afValid(), true)
	cases := map[string]tc{
		"a capture without its built member":   {federation.ActivityUpdate, "asset", fieldsPayload(t, avMember(t), nil, true)},
		"a built member without a capture":     {federation.ActivityUpdate, "asset", fieldsPayload(t, avMember(t), afValid(), false)},
		"a null built member":                  {federation.ActivityUpdate, "asset", fieldsPayload(t, avMember(t), json.RawMessage(`null`), true)},
		"a built member that is not an object": {federation.ActivityUpdate, "asset", fieldsPayload(t, avMember(t), json.RawMessage(`"x"`), true)},
		"a built member without fields":        {federation.ActivityUpdate, "asset", fieldsPayload(t, avMember(t), json.RawMessage(`{}`), true)},
		"a built member with a null value": {federation.ActivityUpdate, "asset",
			fieldsPayload(t, avMember(t), afMember(afEntry("shot_code", "text", `null`)), true)},
		"no aa:asset":                     {federation.ActivityUpdate, "asset", fieldsPayload(t, nil, afValid(), true)},
		"a description beside aa:fields":  {federation.ActivityUpdate, "asset", fieldsPayload(t, amCompanion(t, "description", `null`), afValid(), true)},
		"a cased rights beside aa:fields": {federation.ActivityUpdate, "asset", fieldsPayload(t, amCompanion(t, "RIGHTS", `null`), afValid(), true)},
		"a wire aa:fields in a flags-only record": {federation.ActivityUpdate, "asset",
			with(fieldsPayload(t, avMember(t), nil, false), map[string]any{federation.MemberAssetFields: json.RawMessage(afValid())})},
		"a wire aa:fields beside a capture": {federation.ActivityUpdate, "asset",
			with(full, map[string]any{federation.MemberAssetFields: json.RawMessage(afValid())})},
		"a metadata capture beside it": {federation.ActivityUpdate, "asset",
			with(full, map[string]any{federation.MetadataCaptureKey: "x", federation.AssetMetadataMemberKey: json.RawMessage(sendFourNull)})},
		"a capture on an aa:AssetVersion": {federation.ActivityAAAssetVersion, "asset", full},
		"a capture on an asset Delete":    {federation.ActivityDelete, "asset", full},
		"a capture on a comment Update": {federation.ActivityUpdate, "comment", func() []byte {
			b, _ := json.Marshal(map[string]any{"content": "An edited comment", federation.FieldsCaptureKey: "x"})
			return b
		}()},
		"a built member on a comment Update": {federation.ActivityUpdate, "comment", func() []byte {
			b, _ := json.Marshal(map[string]any{"content": "An edited comment", federation.AssetFieldsMemberKey: afValid()})
			return b
		}()},
	}
	for name, c := range cases {
		out, err := federation.WireMembers(c.typ, c.kind, c.payload, fieldsAll)
		if !errors.Is(err, federation.ErrNotFederated) || out != nil {
			t.Errorf("%s: %v %v", name, sendKeys(out), err)
		}
	}
}

// A metadata Update and a flags-only Update are projected exactly as
// before when every fields token is also held.
func TestWireMembers_OtherAssetUpdatesUnchangedUnderTheFieldsProfile(t *testing.T) {
	out, err := federation.WireMembers(federation.ActivityUpdate, "asset", sendPayload(t, avMember(t), amValid(), true), fieldsAll)
	if err != nil || !slices.Equal(sendKeys(out), []string{federation.MemberArchivalAsset, federation.MemberAssetMetadata}) {
		t.Fatalf("metadata Update: %v %v", sendKeys(out), err)
	}
	out, err = federation.WireMembers(federation.ActivityUpdate, "asset", sendPayload(t, avMember(t), nil, false), fieldsAll)
	if err != nil || !slices.Equal(sendKeys(out), []string{federation.MemberArchivalAsset}) {
		t.Fatalf("flags-only Update: %v %v", sendKeys(out), err)
	}
}
