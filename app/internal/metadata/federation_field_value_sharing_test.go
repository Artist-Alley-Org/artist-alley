// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// Unit cases for field value sharing (#1776, ADR 0110 §5) that need no
// database: which definitions can be opted in, the definition half of the
// sender's source policy (DeclarePeerSharedField), the digest a declaration
// carries being the digest an import receipt records for the same exported
// definition, the strict PUT body and the list cursor. The opt-in API, its
// authorization and its storage are tested through the production router in
// app/internal/http; the capture and re-check in federation/assetsend.

package metadata

import (
	"bytes"
	"encoding/json"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/openapi"
)

func sharedRow(code, typ string) FieldDefinition {
	r := validRow(code)
	r.ID = pgtype.UUID{Bytes: uuid.New(), Valid: true}
	r.Type = typ
	return r
}

const sharingTreeOptions = `{"values":[
	{"value":"europe","label":"Europe","children":[
		{"value":"fr","label":"France"},
		{"value":"old_gaul","label":"Gaul","status":"archived","children":[{"value":"lutetia","label":"Lutetia"}]}]},
	{"value":"asia","label":"Asia","status":"deprecated"},
	{"value":"africa","label":"Africa"}]}`

func TestSharingUnsupported_StructuralReasons(t *testing.T) {
	long := "a" + strings.Repeat("b", SharedFieldMaxCodeBytes)
	mirrored := "title"
	for name, c := range map[string]struct {
		mutate func(*FieldDefinition)
		want   string
	}{
		"plain text":           {func(r *FieldDefinition) {}, ""},
		"a retired field":      {func(r *FieldDefinition) { r.Status = "archived" }, ""},
		"a gated field":        {func(r *FieldDefinition) { s := "secret.read"; r.ReadCapability = &s }, ""},
		"reference":            {func(r *FieldDefinition) { r.Type = "reference" }, SharingUnsupportedType},
		"rich_text":            {func(r *FieldDefinition) { r.Type = "rich_text" }, SharingUnsupportedType},
		"a collection field":   {func(r *FieldDefinition) { r.SubjectKind = "collection" }, SharingUnsupportedSubject},
		"a mirrored field":     {func(r *FieldDefinition) { r.MirrorsColumn = &mirrored }, SharingUnsupportedMirrored},
		"a code over 128":      {func(r *FieldDefinition) { r.Code = long }, SharingUnsupportedCodeLength},
		"a code of 128":        {func(r *FieldDefinition) { r.Code = long[:SharedFieldMaxCodeBytes] }, ""},
		"options do not parse": {func(r *FieldDefinition) { r.Type = "select"; r.Options = []byte(`"x"`) }, SharingUnsupportedUnreadable},
		"a blank condition term": {func(r *FieldDefinition) { r.DisplayCondition = []byte(`["a=b"," "]`) },
			SharingUnsupportedUnreadable},
	} {
		r := sharedRow("shared_x", "text")
		c.mutate(&r)
		if got := sharingUnsupported(r); got != c.want {
			t.Errorf("%s: %q, want %q", name, got, c.want)
		}
	}
}

// An opt-in is never sufficient: every lifecycle, gate and applicability
// rule withholds the value, each with its own local reason.
func TestDeclarePeerSharedField_Withheld(t *testing.T) {
	gate, empty, mirrored := "secret.read", "", "description"
	for name, c := range map[string]struct {
		mutate func(*FieldDefinition)
		want   string
	}{
		"deprecated":              {func(r *FieldDefinition) { r.Status = "deprecated" }, SharingWithheldRetired},
		"archived":                {func(r *FieldDefinition) { r.Status = "archived" }, SharingWithheldRetired},
		"a read capability":       {func(r *FieldDefinition) { r.ReadCapability = &gate }, SharingWithheldGated},
		"another asset type":      {func(r *FieldDefinition) { r.AppliesTo = []int64{2, 3} }, SharingWithheldNotApplicable},
		"a reference":             {func(r *FieldDefinition) { r.Type = "reference" }, SharingWithheldUnsupported},
		"a collection field":      {func(r *FieldDefinition) { r.SubjectKind = "collection" }, SharingWithheldUnsupported},
		"mirrored":                {func(r *FieldDefinition) { r.MirrorsColumn = &mirrored }, SharingWithheldUnsupported},
		"an empty read gate":      {func(r *FieldDefinition) { r.ReadCapability = &empty }, ""},
		"no applies_to":           {func(r *FieldDefinition) { r.AppliesTo = nil }, ""},
		"applies to its own type": {func(r *FieldDefinition) { r.AppliesTo = []int64{4, 1} }, ""},
	} {
		r := sharedRow("shared_w", "text")
		c.mutate(&r)
		d, got, err := DeclarePeerSharedField(r, 1)
		if err != nil || got != c.want {
			t.Errorf("%s: %q %v, want %q", name, got, err, c.want)
			continue
		}
		if got != "" && (d.Code != "" || d.Schema != "") {
			t.Errorf("%s: a withheld field declares %+v", name, d)
		}
	}
	// Undecodable stored data of an otherwise eligible field is an error:
	// fail closed, never an empty value.
	r := sharedRow("shared_bad", "select")
	r.Options = []byte(`{"values":[{"value":"a","status":"hidden"}]}`)
	if _, reason, err := DeclarePeerSharedField(r, 1); err == nil || reason != "" {
		t.Fatalf("undecodable options: %q %v", reason, err)
	}
}

// The declaration is the export's own projection and digest, and its option
// codes are exactly the active terms (a retired term's subtree included in
// the exclusion), by stored code.
func TestDeclarePeerSharedField_TheExportProjection(t *testing.T) {
	r := sharedRow("shared_tree", "tree")
	r.Options = []byte(sharingTreeOptions)
	d, reason, err := DeclarePeerSharedField(r, 1)
	if err != nil || reason != "" {
		t.Fatalf("declare: %q %v", reason, err)
	}
	proj, err := portableField(r)
	if err != nil {
		t.Fatal(err)
	}
	want, _ := PortableFieldDigest(proj)
	if d.FieldID != uuid.UUID(r.ID.Bytes) || d.Code != "shared_tree" || d.Type != "tree" || d.Schema != want {
		t.Fatalf("declaration %+v, want digest %s", d, want)
	}
	codes := slices.Sorted(maps.Keys(d.OptionCodes))
	if !slices.Equal(codes, []string{"africa", "europe", "fr"}) {
		t.Fatalf("option codes %v", codes)
	}
	plain, _, _ := DeclarePeerSharedField(sharedRow("shared_plain", "number"), 1)
	if plain.OptionCodes != nil {
		t.Fatalf("a number declares option codes %v", plain.OptionCodes)
	}
}

// The schema digest a sender declares is the digest a receiver's import
// receipt records for the same definition: the exported document, decoded
// by the import's own strict decoder, digests to it. A portable display
// difference changes it; a local-only column, the opt-in included (it is not
// a column at all), does not.
func TestDeclarePeerSharedField_DigestIsTheReceiptDigest(t *testing.T) {
	r := sharedRow("shared_sel", "multi_select")
	r.Options = []byte(`{"values":[{"value":"b","label":"Bee"},{"value":"a","label":"Ay"},{"value":"z","status":"archived"}]}`)
	cond := []byte(`["other_field=x"]`)
	r.DisplayCondition = cond
	d, _, err := DeclarePeerSharedField(r, 1)
	if err != nil {
		t.Fatal(err)
	}
	doc, refusal, err := buildFieldSchemaExport([]string{r.Code}, []FieldDefinition{r})
	if err != nil || refusal != nil {
		t.Fatalf("export: %v %+v", err, refusal)
	}
	var wire bytes.Buffer
	if err := json.NewEncoder(&wire).Encode(doc); err != nil {
		t.Fatal(err)
	}
	root, err := parseStrictJSON(bytes.TrimSuffix(wire.Bytes(), []byte("\n")))
	if err != nil {
		t.Fatal(err)
	}
	var fieldsNode *jsonNode
	for _, m := range root.members {
		if m.key == "fields" {
			fieldsNode = m.val
		}
	}
	if fieldsNode == nil || len(fieldsNode.items) != 1 {
		t.Fatalf("export shape %s", wire.Bytes())
	}
	w := &docWalker{}
	incoming, _ := w.field(fieldsNode.items[0], "$.fields[0]")
	if len(w.problems) > 0 {
		t.Fatalf("the import refuses the export: %+v", w.problems)
	}
	receipt, err := PortableFieldDigest(incoming)
	if err != nil || receipt != d.Schema {
		t.Fatalf("receipt digest %s, declared %s (%v)", receipt, d.Schema, err)
	}

	for name, c := range map[string]struct {
		mutate  func(*FieldDefinition)
		changes bool
	}{
		"label":           {func(x *FieldDefinition) { x.Label = "Another label" }, true},
		"description":     {func(x *FieldDefinition) { x.Description = "Now described" }, true},
		"display order":   {func(x *FieldDefinition) { x.DisplayOrder = 7 }, true},
		"show on card":    {func(x *FieldDefinition) { x.ShowOnCard = true }, true},
		"an option label": {func(x *FieldDefinition) { x.Options = bytes.Replace(x.Options, []byte("Bee"), []byte("Bea"), 1) }, true},
		"a new term": {func(x *FieldDefinition) {
			x.Options = bytes.Replace(x.Options, []byte(`{"value":"a"`), []byte(`{"value":"c"},{"value":"a"`), 1)
		}, true},
		"applies_to":       {func(x *FieldDefinition) { x.AppliesTo = []int64{1, 9} }, false},
		"read_only":        {func(x *FieldDefinition) { x.ReadOnly = true }, false},
		"write capability": {func(x *FieldDefinition) { s := "w.cap"; x.WriteCapability = &s }, false},
		"extraction":       {func(x *FieldDefinition) { x.ExtractionSource = "exif:Model" }, false},
		"a retired term":   {func(x *FieldDefinition) { x.Options = bytes.Replace(x.Options, []byte(`"z"`), []byte(`"y"`), 1) }, false},
	} {
		x := r
		x.Options = bytes.Clone(r.Options)
		c.mutate(&x)
		got, reason, err := DeclarePeerSharedField(x, 1)
		if err != nil || reason != "" {
			t.Errorf("%s: %q %v", name, reason, err)
			continue
		}
		if (got.Schema != d.Schema) != c.changes {
			t.Errorf("%s: digest changed %v, want %v", name, got.Schema != d.Schema, c.changes)
		}
	}
}

func TestDecodeSharingUpdate_Strict(t *testing.T) {
	for body, want := range map[string]int{
		`{"shared":true}`: 1, `{"shared":false}`: 0, ` { "shared" : true } `: 1,
	} {
		v, ok := decodeSharingUpdate([]byte(body))
		if !ok || (v && want != 1) || (!v && want != 0) {
			t.Errorf("%s: %v %v", body, v, ok)
		}
	}
	for _, body := range []string{
		``, `{`, `[]`, `null`, `true`, `{}`, `{"shared":"true"}`, `{"shared":1}`, `{"shared":null}`,
		`{"Shared":true}`, `{"shared":true,"x":1}`, `{"shared":true,"shared":false}`, `{"shared":true} {}`,
		`{"shared":true}x`,
	} {
		if _, ok := decodeSharingUpdate([]byte(body)); ok {
			t.Errorf("accepted %q", body)
		}
	}
}

func TestSharingCursor_ExactSpelling(t *testing.T) {
	c := encodeSharingCursor("field_b2")
	if got, err := decodeSharingCursor(c); err != nil || got != "field_b2" {
		t.Fatalf("round trip %q %v", got, err)
	}
	for _, bad := range []string{
		"", "v1.", "v2." + c[3:], c + "=", c + "\n", strings.ToUpper(c), "v1." + "Zm9vIGJhcg", // "foo bar": not a code
		"v1." + strings.Repeat("A", sharingCursorMaxSize),
	} {
		if _, err := decodeSharingCursor(bad); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
}

// The API projection: shared only with an opt-in, and supported reported
// with the structural reason.
func TestSharingToAPI(t *testing.T) {
	r := sharedRow("shared_api", "rich_text")
	out := sharingToAPI(r, pgtype.Timestamptz{}, nil)
	if out.Shared || out.SharedAt != nil || out.Supported || out.UnsupportedReason == nil || *out.UnsupportedReason != SharingUnsupportedType {
		t.Fatalf("unsupported, not shared: %+v", out)
	}
	by := int64(7)
	r.Type = "text"
	out = sharingToAPI(r, pgtype.Timestamptz{Valid: true}, &by)
	if !out.Shared || out.SharedAt == nil || out.SharedBy == nil || *out.SharedBy != 7 || !out.Supported || out.UnsupportedReason != nil {
		t.Fatalf("shared: %+v", out)
	}
	var _ openapi.FieldValueSharing = out
}
