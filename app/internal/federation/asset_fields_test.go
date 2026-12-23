// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// Tests for profile asset-fields-1 (docs/spec/federation/v1.md §19, #1776):
// the conformance vectors in testdata/asset_fields_vectors.json, the typed
// values, the bounds, the placement on an asset Update, and that a message
// without aa:fields is validated exactly as before.

package federation_test

import (
	"encoding/json"
	"errors"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation"
)

type afVectors struct {
	Valid []struct {
		Name      string `json:"name"`
		Member    string `json:"member"`
		Canonical string `json:"canonical"`
	} `json:"valid"`
	Invalid []struct {
		Name   string `json:"name"`
		Member string `json:"member"`
		Path   string `json:"path"`
	} `json:"invalid"`
}

func afLoadVectors(t *testing.T) afVectors {
	t.Helper()
	b, err := os.ReadFile("testdata/asset_fields_vectors.json")
	if err != nil {
		t.Fatal(err)
	}
	var v afVectors
	if err := json.Unmarshal(b, &v); err != nil {
		t.Fatal(err)
	}
	if len(v.Valid) == 0 || len(v.Invalid) == 0 {
		t.Fatal("the vector file holds no cases")
	}
	return v
}

// Every valid vector parses, writes exactly its canonical bytes, and the
// canonical bytes round-trip to themselves.
func TestAssetFieldsVectors_Valid(t *testing.T) {
	for _, c := range afLoadVectors(t).Valid {
		t.Run(c.Name, func(t *testing.T) {
			s, err := federation.ParseAssetFields(json.RawMessage(c.Member))
			if err != nil {
				t.Fatalf("parse: %v", err)
			}
			out, err := s.MarshalCanonical()
			if err != nil {
				t.Fatalf("marshal: %v", err)
			}
			if string(out) != c.Canonical {
				t.Fatalf("canonical\n got %s\nwant %s", out, c.Canonical)
			}
			again, err := federation.ParseAssetFields(out)
			if err != nil {
				t.Fatalf("parse canonical: %v", err)
			}
			if !reflect.DeepEqual(again, s) {
				t.Fatalf("the canonical form decodes to another snapshot")
			}
		})
	}
}

// Every invalid vector is refused as fields_invalid, naming its path, and
// the refusal never repeats the member's bytes.
func TestAssetFieldsVectors_Invalid(t *testing.T) {
	for _, c := range afLoadVectors(t).Invalid {
		t.Run(c.Name, func(t *testing.T) {
			s, err := federation.ParseAssetFields(json.RawMessage(c.Member))
			if !errors.Is(err, federation.ErrFieldsInvalid) {
				t.Fatalf("got %v (%v), want fields_invalid", err, s)
			}
			if !strings.Contains(err.Error(), ": "+c.Path+": ") {
				t.Fatalf("error %q does not name path %s", err, c.Path)
			}
			for _, leak := range []string{"SQ010", "layout", "anim_block", "Caf"} {
				if strings.Contains(c.Member, leak) && strings.Contains(err.Error(), leak) {
					t.Fatalf("error carries a received value: %v", err)
				}
			}
		})
	}
}

const afSchema = "sha256:1111111111111111111111111111111111111111111111111111111111111111"

func afEntry(code, typ, value string) string {
	return `{"code":"` + code + `","schema":"` + afSchema + `","type":"` + typ + `","value":` + value + `}`
}

func afMember(entries ...string) json.RawMessage {
	return json.RawMessage(`{"fields":[` + strings.Join(entries, ",") + `]}`)
}

// The parsed values are the typed Go values §19.3 describes.
func TestParseAssetFields_TypedValues(t *testing.T) {
	s, err := federation.ParseAssetFields(afMember(
		afEntry("a_bool", "boolean", "false"),
		afEntry("b_num", "number", "-12.75"),
		afEntry("c_date", "date", `"2027-01-15"`),
		afEntry("d_at", "datetime", `"2026-12-22T18:30:05.000123Z"`),
		afEntry("e_sel", "select", `"approved"`),
		afEntry("f_multi", "multi_select", `["emea","na"]`),
		afEntry("g_text", "longtext", `"two\nlines"`),
	))
	if err != nil {
		t.Fatal(err)
	}
	f := s.Fields
	if len(f) != 7 || f[0].Code != "a_bool" || f[0].Type != "boolean" || f[0].Schema != afSchema {
		t.Fatalf("entries = %+v", f)
	}
	at := time.Date(2026, 12, 22, 18, 30, 5, 123000, time.UTC)
	switch {
	case f[0].Value.Bool == nil || *f[0].Value.Bool:
		t.Fatal("boolean")
	case f[1].Value.Number == nil || *f[1].Value.Number != -12.75:
		t.Fatal("number")
	case f[2].Value.Date == nil || *f[2].Value.Date != "2027-01-15":
		t.Fatal("date")
	case f[3].Value.DateTime == nil || !f[3].Value.DateTime.Equal(at) || f[3].Value.DateTime.Location() != time.UTC:
		t.Fatal("datetime")
	case f[4].Value.Option == nil || *f[4].Value.Option != "approved":
		t.Fatal("select")
	case !slices.Equal(f[5].Value.Options, []string{"emea", "na"}):
		t.Fatal("multi_select")
	case f[6].Value.Text == nil || *f[6].Value.Text != "two\nlines":
		t.Fatal("longtext")
	}
	// Exactly one member of a value is set.
	for _, e := range f {
		v := reflect.ValueOf(e.Value)
		set := 0
		for i := 0; i < v.NumField(); i++ {
			if !v.Field(i).IsNil() {
				set++
			}
		}
		if set != 1 {
			t.Fatalf("%s: %d value members set", e.Code, set)
		}
	}
}

// The member bound counts the raw object from { through }, whitespace
// inside it included and whitespace around it excluded.
func TestParseAssetFields_MemberBound(t *testing.T) {
	padded := func(n int) json.RawMessage {
		base := `{"fields":[]` // closing brace added below
		return json.RawMessage(base + strings.Repeat(" ", n-len(base)-1) + `}`)
	}
	if _, err := federation.ParseAssetFields(padded(federation.AssetFieldsMaxMemberBytes)); err != nil {
		t.Fatalf("exactly 65536 bytes: %v", err)
	}
	if _, err := federation.ParseAssetFields(json.RawMessage("\n  " + string(padded(federation.AssetFieldsMaxMemberBytes)) + " \t")); err != nil {
		t.Fatalf("whitespace outside the object: %v", err)
	}
	if _, err := federation.ParseAssetFields(padded(federation.AssetFieldsMaxMemberBytes + 1)); !errors.Is(err, federation.ErrFieldsInvalid) {
		t.Fatalf("65537 bytes: %v", err)
	}
	// Exactly 64 entries and 64 option codes are allowed.
	entries := make([]string, 64)
	for i := range entries {
		entries[i] = afEntry("f"+string(rune('a'+i/26))+string(rune('a'+i%26)), "text", `"x"`)
	}
	if _, err := federation.ParseAssetFields(afMember(entries...)); err != nil {
		t.Fatalf("64 entries: %v", err)
	}
	codes := make([]string, 64)
	for i := range codes {
		codes[i] = `"c` + string(rune('a'+i/26)) + string(rune('a'+i%26)) + `"`
	}
	if _, err := federation.ParseAssetFields(afMember(afEntry("m", "multi_select", "["+strings.Join(codes, ",")+"]"))); err != nil {
		t.Fatalf("64 option codes: %v", err)
	}
	for _, tc := range []struct{ typ, value string }{
		{"text", `"` + strings.Repeat("a", federation.AssetFieldsMaxTextBytes) + `"`},
		{"longtext", `"` + strings.Repeat("a", federation.AssetFieldsMaxLongtextBytes) + `"`},
		{"select", `"` + strings.Repeat("a", federation.AssetFieldsMaxOptionCodeBytes) + `"`},
	} {
		if _, err := federation.ParseAssetFields(afMember(afEntry("f", tc.typ, tc.value))); err != nil {
			t.Fatalf("%s at its bound: %v", tc.typ, err)
		}
	}
	if _, err := federation.ParseAssetFields(afMember(afEntry(strings.Repeat("f", federation.AssetFieldsMaxCodeBytes), "text", `"x"`))); err != nil {
		t.Fatalf("a 128-byte code: %v", err)
	}
}

// Bytes the vector file cannot hold: invalid UTF-8, raw and inside a value.
func TestParseAssetFields_InvalidUTF8(t *testing.T) {
	for _, raw := range [][]byte{
		append([]byte(`{"fields":[`+afEntry("f", "text", `"a`)), 0xff, '"', '}', ']', '}'),
		{0xef, 0xbb, 0xbf, '{', '"', 'f', 'i', 'e', 'l', 'd', 's', '"', ':', '[', ']', '}'}, // a byte order mark
	} {
		if _, err := federation.ParseAssetFields(raw); !errors.Is(err, federation.ErrFieldsInvalid) {
			t.Fatalf("%q: %v", raw, err)
		}
	}
}

// A sender cannot emit what a receiver must refuse.
func TestAssetFieldsSnapshot_MarshalCanonicalRefuses(t *testing.T) {
	x := "x"
	n := 1.5
	for name, s := range map[string]federation.AssetFieldsSnapshot{
		"no value of its type": {Fields: []federation.AssetFieldEntry{{Code: "f", Type: "text", Schema: afSchema, Value: federation.AssetFieldValue{Number: &n}}}},
		"unsorted codes": {Fields: []federation.AssetFieldEntry{
			{Code: "b", Type: "text", Schema: afSchema, Value: federation.AssetFieldValue{Text: &x}},
			{Code: "a", Type: "text", Schema: afSchema, Value: federation.AssetFieldValue{Text: &x}}}},
		"a reference type": {Fields: []federation.AssetFieldEntry{{Code: "f", Type: "reference", Schema: afSchema, Value: federation.AssetFieldValue{Text: &x}}}},
		"a bad schema":     {Fields: []federation.AssetFieldEntry{{Code: "f", Type: "text", Schema: "sha256:x", Value: federation.AssetFieldValue{Text: &x}}}},
		"unsorted options": {Fields: []federation.AssetFieldEntry{{Code: "f", Type: "multi_select", Schema: afSchema, Value: federation.AssetFieldValue{Options: []string{"b", "a"}}}}},
	} {
		if out, err := s.MarshalCanonical(); !errors.Is(err, federation.ErrFieldsInvalid) {
			t.Errorf("%s: got %s, %v", name, out, err)
		}
	}
	// A datetime in another zone is written in UTC.
	at := time.Date(2026, 12, 22, 19, 30, 5, 250000000, time.FixedZone("CET", 3600))
	out, err := federation.AssetFieldsSnapshot{Fields: []federation.AssetFieldEntry{{Code: "f", Type: "datetime", Schema: afSchema, Value: federation.AssetFieldValue{DateTime: &at}}}}.MarshalCanonical()
	if err != nil || string(out) != `{"fields":[`+afEntry("f", "datetime", `"2026-12-22T18:30:05.25Z"`)+`]}` {
		t.Fatalf("got %s, %v", out, err)
	}
}

// --- placement on an envelope (§19.1, §19.5) ------------------------------

func afAllProfiles(enabled bool) federation.MemberContext {
	return federation.MemberContext{
		Negotiated:  func(tok string) bool { return slices.Contains(federation.AssetFieldsProfiles, tok) },
		Applied:     func(federation.ActivityType) bool { return true },
		AssetFields: enabled,
	}
}

func afValid() json.RawMessage {
	return afMember(afEntry("shot_code", "text", `"SQ010_SH0040"`))
}

// afUpdate is an asset Update carrying aa:asset and aa:fields.
func afUpdate(t *testing.T, member json.RawMessage) *federation.Envelope {
	t.Helper()
	env := amUpdate(t, nil)
	env.Extra[federation.MemberAssetFields] = member
	return env
}

func TestValidateAssetFieldsMembers_AcceptsTheProfile(t *testing.T) {
	for name, member := range map[string]json.RawMessage{"one value": afValid(), "an empty snapshot": afMember()} {
		if err := federation.ValidateAssetFieldsMembers(afUpdate(t, member), afAllProfiles(true)); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if err := federation.ValidateMembers(afUpdate(t, member), afAllProfiles(true)); err != nil {
			t.Fatalf("%s through ValidateMembers: %v", name, err)
		}
	}
}

// The receiver's own switch and all four tokens come first, before any
// companion or member is parsed.
func TestValidateAssetFieldsMembers_NeedsTheSwitchAndAllFourProfiles(t *testing.T) {
	malformed := func() *federation.Envelope {
		e := afUpdate(t, json.RawMessage(`{"fields":"broken"}`))
		e.Extra[federation.MemberArchivalAsset] = json.RawMessage(`{"id":"` + avAsset + `"}`)
		return e
	}
	for _, env := range []*federation.Envelope{afUpdate(t, afValid()), malformed()} {
		before := amDeepCopy(env)
		if err := federation.ValidateMembers(env, afAllProfiles(false)); !errors.Is(err, federation.ErrProfileNotNegotiated) {
			t.Errorf("switch off: %v", err)
		}
		if err := federation.ValidateMembers(env, federation.MemberContext{Applied: func(federation.ActivityType) bool { return true }}); !errors.Is(err, federation.ErrProfileNotNegotiated) {
			t.Errorf("a zero context: %v", err)
		}
		for _, missing := range federation.AssetFieldsProfiles {
			mc := afAllProfiles(true)
			mc.Negotiated = func(tok string) bool { return tok != missing && slices.Contains(federation.AssetFieldsProfiles, tok) }
			if err := federation.ValidateMembers(env, mc); !errors.Is(err, federation.ErrProfileNotNegotiated) {
				t.Errorf("without %s: %v", missing, err)
			}
		}
		if !reflect.DeepEqual(before, *env) {
			t.Error("the envelope was changed")
		}
	}
	if err := federation.ValidateMembers(malformed(), afAllProfiles(true)); !errors.Is(err, federation.ErrArchivalInvalid) {
		t.Errorf("all four profiles and the switch, a malformed companion: %v", err)
	}
	// An activity the receiver does not apply is refused before the profile.
	mc := afAllProfiles(true)
	mc.Applied = func(federation.ActivityType) bool { return false }
	if err := federation.ValidateMembers(afUpdate(t, afValid()), mc); !errors.Is(err, federation.ErrUnsupportedActivity) {
		t.Errorf("an Update not applied: %v", err)
	}
}

func TestValidateAssetFieldsMembers_Placement(t *testing.T) {
	is := func(name string, env *federation.Envelope, want error) {
		t.Helper()
		err := federation.ValidateAssetFieldsMembers(env, afAllProfiles(true))
		if !errors.Is(err, want) {
			t.Errorf("%s: got %v, want %v", name, err, want)
		}
		if want != federation.ErrFieldsInvalid && errors.Is(err, federation.ErrFieldsInvalid) {
			t.Errorf("%s: reported as fields_invalid: %v", name, err)
		}
		if err != nil && strings.Contains(err.Error(), "SQ010") {
			t.Errorf("%s: the error carries a received value: %v", name, err)
		}
	}
	for _, typ := range []federation.ActivityType{federation.ActivityCreate, federation.ActivityAAAssetVersion, federation.ActivityDelete, federation.ActivityLike} {
		env := afUpdate(t, afValid())
		env.Type = typ
		is(string(typ), env, federation.ErrFieldsInvalid)
	}
	comment := &federation.Envelope{Context: federation.ContextV1, Type: federation.ActivityUpdate,
		ID: "https://a.example/activities/m2", Actor: "https://a.example/users/alice", Object: "https://a.example/activities/c1",
		Extra: map[string]json.RawMessage{federation.MemberObjectType: json.RawMessage(`"Note"`),
			federation.MemberContent: json.RawMessage(`"edited"`), federation.MemberAssetFields: afValid()}}
	is("a comment Update", comment, federation.ErrFieldsInvalid)

	noAsset := afUpdate(t, afValid())
	delete(noAsset.Extra, federation.MemberArchivalAsset)
	is("no aa:asset", noAsset, federation.ErrFieldsInvalid)

	withMetadata := afUpdate(t, afValid())
	withMetadata.Extra[federation.MemberAssetMetadata] = amValid()
	is("aa:metadata beside", withMetadata, federation.ErrUnknownField)
	for _, extra := range []string{federation.MemberObjectType, federation.MemberContent, "aa:other"} {
		env := afUpdate(t, afValid())
		env.Extra[extra] = json.RawMessage(`"Note"`)
		is(extra+" beside the members", env, federation.ErrUnknownField)
	}

	sealed := afUpdate(t, afValid())
	sealed.Encryption = &federation.EncryptionBlock{}
	is("in clear beside an encryption block", sealed, federation.ErrInvalidMember)

	for _, key := range []string{"description", "rights", "requiredStatement", "identifiers", "accessionNumber", "iiifManifest"} {
		env := afUpdate(t, afValid())
		env.Extra[federation.MemberArchivalAsset] = amCompanion(t, key, `null`)
		is("a companion with "+key, env, federation.ErrFieldsInvalid)
		folded := afUpdate(t, afValid())
		folded.Extra[federation.MemberArchivalAsset] = amCompanion(t, strings.ToUpper(key), `null`)
		is("a companion with a case-folded "+key, folded, federation.ErrArchivalInvalid)
	}

	other := afUpdate(t, afValid())
	other.Object = avAsset + "x"
	is("aa:asset naming another object", other, federation.ErrArchivalInvalid)

	foreign := "https://b.example/assets/6f1c2b8e-2d4a-4c1e-9b7a-0c3d5e7f9a11"
	wrongOrigin := afUpdate(t, afValid())
	wrongOrigin.Object = foreign
	wrongOrigin.Extra[federation.MemberArchivalAsset] = amCompanion(t, "id", amQuote(foreign))
	is("an asset on another origin than the actor's", wrongOrigin, federation.ErrInvalidMember)

	is("a malformed member, correctly placed", afUpdate(t, afMember(afEntry("f", "text", `""`))), federation.ErrFieldsInvalid)
	is("no member", amUpdate(t, nil), nil)
}

// ValidateMembers decides aa:metadata before aa:fields, so an Update with
// both keeps the descriptive profile's refusal.
func TestValidateMembers_MetadataAndFieldsTogether(t *testing.T) {
	env := afUpdate(t, afValid())
	env.Extra[federation.MemberAssetMetadata] = amValid()
	if err := federation.ValidateMembers(env, afAllProfiles(true)); !errors.Is(err, federation.ErrUnknownField) {
		t.Fatalf("both members: %v", err)
	}
}

// Without aa:fields, the switch and the new token change nothing: every
// message gets exactly the answer it got before.
func TestValidateMembers_UnchangedWithoutAssetFields(t *testing.T) {
	comment := &federation.Envelope{Context: federation.ContextV1, Type: federation.ActivityUpdate,
		ID: "https://a.example/activities/m2", Actor: "https://a.example/users/alice", Object: "https://a.example/activities/c1",
		Extra: map[string]json.RawMessage{federation.MemberObjectType: json.RawMessage(`"Note"`), federation.MemberContent: json.RawMessage(`"edited"`)}}
	badMeta := amUpdate(t, amMember(`""`, `null`, `null`, `null`))
	unknown := amUpdate(t, nil)
	unknown.Extra["aa:unknown"] = json.RawMessage(`1`)
	envs := map[string]*federation.Envelope{
		"a flags-only Update":         amUpdate(t, nil),
		"a metadata Update":           amUpdate(t, amValid()),
		"a malformed metadata Update": badMeta,
		"a comment edit":              comment,
		"an unknown member":           unknown,
	}
	base := amAllProfiles
	withToken := base
	withToken.Negotiated = func(tok string) bool { return base.Negotiated(tok) || tok == federation.ProfileAssetFields1 }
	switchOn := withToken
	switchOn.AssetFields = true
	for name, env := range envs {
		want := federation.ValidateMembers(env, base)
		for label, mc := range map[string]federation.MemberContext{"the token negotiated": withToken, "the switch on": switchOn} {
			got := federation.ValidateMembers(env, mc)
			if (got == nil) != (want == nil) || (got != nil && got.Error() != want.Error()) {
				t.Errorf("%s with %s: got %v, want %v", name, label, got, want)
			}
		}
		if got := federation.ValidateAssetFieldsMembers(env, switchOn); got != nil {
			t.Errorf("%s: ValidateAssetFieldsMembers without the member: %v", name, got)
		}
	}
}

// The examples of spec §19.7 are what the code does: the first block
// parses and writes exactly the second, the third clears, and each line of
// the fourth is refused.
func TestAssetFieldsSpecExamples(t *testing.T) {
	spec, err := os.ReadFile("../../../docs/spec/federation/v1.md")
	if err != nil {
		t.Fatal(err)
	}
	s := string(spec)
	start := strings.Index(s, "### §19.7 Examples")
	end := strings.Index(s, "### §19.8")
	if start < 0 || end < start {
		t.Fatal("spec §19.7 not found")
	}
	var blocks []string
	for _, part := range strings.Split(s[start:end], "```json\n")[1:] {
		blocks = append(blocks, part[:strings.Index(part, "```")])
	}
	if len(blocks) != 4 {
		t.Fatalf("§19.7 has %d json blocks, want 4", len(blocks))
	}
	snap, err := federation.ParseAssetFields(json.RawMessage(blocks[0]))
	if err != nil {
		t.Fatalf("the example member: %v", err)
	}
	out, err := snap.MarshalCanonical()
	if err != nil || string(out) != strings.TrimSpace(blocks[1]) {
		t.Fatalf("canonical\n got %s (%v)\nwant %s", out, err, strings.TrimSpace(blocks[1]))
	}
	if empty, err := federation.ParseAssetFields(json.RawMessage(blocks[2])); err != nil || len(empty.Fields) != 0 {
		t.Fatalf("the clearing example: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(blocks[3]), "\n")
	if len(lines) != 3 {
		t.Fatalf("%d refused examples, want 3", len(lines))
	}
	for _, l := range lines {
		if _, err := federation.ParseAssetFields(json.RawMessage(l)); !errors.Is(err, federation.ErrFieldsInvalid) {
			t.Fatalf("%s: %v", l, err)
		}
	}
}

// A null value is refused for every type with the rule that says how a
// value is cleared: by leaving its entry out (§19.2).
func TestParseAssetFields_NullSaysHowToClear(t *testing.T) {
	for _, typ := range []string{"text", "longtext", "number", "boolean", "date", "datetime", "select", "multi_select", "tree"} {
		_, err := federation.ParseAssetFields(afMember(afEntry("f", typ, "null")))
		if !errors.Is(err, federation.ErrFieldsInvalid) || !strings.Contains(err.Error(), "left out of the snapshot") {
			t.Errorf("%s: %v", typ, err)
		}
	}
}

// MarshalCanonical refuses a text or option string that is not valid UTF-8
// instead of letting the encoder replace the bad byte with U+FFFD, and keeps
// an ordinary string, and a U+FFFD that is really there, exactly.
func TestAssetFieldsSnapshot_MarshalCanonicalRefusesInvalidUTF8(t *testing.T) {
	bad := "ab" + string([]byte{0xff}) + "c"
	one := func(typ string, v federation.AssetFieldValue) federation.AssetFieldsSnapshot {
		return federation.AssetFieldsSnapshot{Fields: []federation.AssetFieldEntry{{Code: "f", Type: typ, Schema: afSchema, Value: v}}}
	}
	for name, tc := range map[string]struct {
		snap federation.AssetFieldsSnapshot
		path string
	}{
		"text":     {one("text", federation.AssetFieldValue{Text: &bad}), "aa:fields.fields[0].value"},
		"longtext": {one("longtext", federation.AssetFieldValue{Text: &bad}), "aa:fields.fields[0].value"},
		"select":   {one("select", federation.AssetFieldValue{Option: &bad}), "aa:fields.fields[0].value"},
		"tree":     {one("tree", federation.AssetFieldValue{Option: &bad}), "aa:fields.fields[0].value"},
		"multi_select option": {one("multi_select", federation.AssetFieldValue{Options: []string{"a", bad}}),
			"aa:fields.fields[0].value[1]"},
	} {
		t.Run(name, func(t *testing.T) {
			out, err := tc.snap.MarshalCanonical()
			if !errors.Is(err, federation.ErrFieldsInvalid) || !strings.Contains(err.Error(), ": "+tc.path+": is not valid UTF-8") {
				t.Fatalf("got %q, %v", out, err)
			}
			if strings.Contains(err.Error(), "ab") {
				t.Fatalf("the error carries the value: %v", err)
			}
		})
	}

	replacement := "keep " + string(rune(0xFFFD)) + " as sent"
	code := "z" + string(rune(0xFFFD))
	plain := "Caf" + string(rune(0xE9)) + " line\ttwo"
	for name, snap := range map[string]federation.AssetFieldsSnapshot{
		"ordinary text":              one("text", federation.AssetFieldValue{Text: &plain}),
		"a real U+FFFD in text":      one("longtext", federation.AssetFieldValue{Text: &replacement}),
		"a real U+FFFD in a code":    one("select", federation.AssetFieldValue{Option: &code}),
		"options with a real U+FFFD": one("multi_select", federation.AssetFieldValue{Options: []string{"a", code}}),
	} {
		t.Run(name, func(t *testing.T) {
			out, err := snap.MarshalCanonical()
			if err != nil {
				t.Fatal(err)
			}
			back, err := federation.ParseAssetFields(out)
			if err != nil || !reflect.DeepEqual(*back, snap) {
				t.Fatalf("round trip: %v, %+v", err, back)
			}
		})
	}
}
