// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// Unit cases for the custom-value compatibility classifier (#1776,
// ADR 0110). The classifier is pure, so every case is built here by hand:
// the source definition as aa-field-schema/1 carries it, the local row as
// the database would hold it, and the approval binding the two. Every
// expected value is written out, never computed by the code under test.

package metadata

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/openapi"
)

var (
	fvLocalID   = pgtype.UUID{Bytes: [16]byte{0x11, 0x76, 1, 1, 1, 1, 0x40, 1, 0x80, 1, 1, 1, 1, 1, 1, 1}, Valid: true}
	fvOtherID   = pgtype.UUID{Bytes: [16]byte{0x11, 0x76, 2, 2, 2, 2, 0x40, 2, 0x80, 2, 2, 2, 2, 2, 2, 2}, Valid: true}
	fvOriginRef = pgtype.UUID{Bytes: [16]byte{0x11, 0x76, 3, 3, 3, 3, 0x40, 3, 0x80, 3, 3, 3, 3, 3, 3, 3}, Valid: true}
)

func fvLabel(s string) *string { return &s }

// fvSource is the peer's shot_stage definition, as its export writes it.
func fvSource() openapi.FieldSchemaExportField {
	opts := []openapi.FieldSchemaExportOption{
		{Value: "layout", Label: fvLabel("Layout"), Children: []openapi.FieldSchemaExportOption{}},
		{Value: "anim", Label: fvLabel("Animation"), Children: []openapi.FieldSchemaExportOption{
			{Value: "anim_block", Label: fvLabel("Blocking"), Children: []openapi.FieldSchemaExportOption{}},
			{Value: "anim_polish", Label: fvLabel("Polish"), Children: []openapi.FieldSchemaExportOption{}},
		}},
		{Value: "lighting", Children: []openapi.FieldSchemaExportOption{}},
	}
	return openapi.FieldSchemaExportField{
		Code: "shot_stage", Label: "Shot stage", Description: "", Type: "tree",
		SubjectKind: openapi.FieldSchemaExportFieldSubjectKindAsset, Searchable: true,
		DisplayGroup: "production", DisplayOrder: 3, ShowInAdvancedSearch: true, ShowOnUpload: true,
		Options: &opts,
	}
}

const fvLocalOptions = `{"values":[` +
	`{"value":"layout","label":"Layout"},` +
	`{"value":"anim","label":"Animation","children":[{"value":"anim_block","label":"Blocking"},{"value":"anim_polish","label":"Polish"}]},` +
	`{"value":"lighting"}]}`

// fvLocal is this server's row for the same field, created by the import.
func fvLocal() *FieldDefinition {
	return &FieldDefinition{
		ID: fvLocalID, Code: "shot_stage", Label: "Shot stage", Description: "", Type: "tree",
		SubjectKind: "asset", Searchable: true, DisplayGroup: "production", DisplayOrder: 3,
		ShowInAdvancedSearch: true, ShowOnUpload: true, Status: "active", Options: []byte(fvLocalOptions),
	}
}

func fvDigest(t *testing.T, f openapi.FieldSchemaExportField) string {
	t.Helper()
	d, err := PortableFieldDigest(f)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func fvApproval(t *testing.T, f openapi.FieldSchemaExportField) FieldMappingApproval {
	t.Helper()
	return FieldMappingApproval{Code: f.Code, SourceField: f, SourceDigest: fvDigest(t, f), LocalFieldID: fvLocalID}
}

func fvDecl(t *testing.T, f openapi.FieldSchemaExportField) FieldValueSource {
	t.Helper()
	return FieldValueSource{Code: f.Code, Type: f.Type, SchemaDigest: fvDigest(t, f)}
}

func fvWant(t *testing.T, got FieldValueCompatibility, reason string) {
	t.Helper()
	if got.Reason != reason {
		t.Fatalf("reason = %q, want %q (differences %+v)", got.Reason, reason, got.Differences)
	}
	if got.Compatible() != (reason == FieldValueCompatible) {
		t.Fatalf("Compatible() = %v for %q", got.Compatible(), reason)
	}
	if reason != FieldValueCompatible && got.LocalFieldID.Valid {
		t.Fatalf("an incompatible verdict names local field %v", got.LocalFieldID)
	}
}

// The digest is the one a #1576 receipt records for an incoming field:
// SHA-256 of the field's JSON, members in the generated order, nulls kept,
// no trailing newline. Pinned against a hand-written encoding.
func TestPortableFieldDigest_IsTheReceiptDigest(t *testing.T) {
	f := openapi.FieldSchemaExportField{
		Code: "shot_code", Label: "Shot code", Type: "text",
		SubjectKind: openapi.FieldSchemaExportFieldSubjectKindAsset, DisplayGroup: "production",
		DisplayOrder: 1, RegexpFilter: fvLabel(`[A-Z]{3}_[0-9]{4}`),
	}
	wire := `{"code":"shot_code","description":"","display_condition":null,"display_group":"production",` +
		`"display_order":1,"edit_tab":null,"label":"Shot code","open_vocabulary":false,"options":null,` +
		`"regexp_filter":"[A-Z]{3}_[0-9]{4}","required":false,"searchable":false,` +
		`"show_in_advanced_search":false,"show_on_card":false,"show_on_upload":false,` +
		`"subject_kind":"asset","type":"text"}`
	sum := sha256.Sum256([]byte(wire))
	if got, want := fvDigest(t, f), "sha256:"+hex.EncodeToString(sum[:]); got != want {
		t.Fatalf("digest = %s, want %s", got, want)
	}
}

// The local row projects to exactly the source definition, so the hand
// built pair is an exact match: compatible, with no differences.
func TestClassifyFieldValueSource_ExactMatch(t *testing.T) {
	src := fvSource()
	got := ClassifyFieldValueSource(fvDecl(t, src), []FieldMappingApproval{fvApproval(t, src)}, fvLocal())
	fvWant(t, got, FieldValueCompatible)
	if got.Code != "shot_stage" || got.LocalFieldID != fvLocalID {
		t.Fatalf("code %q, local %v", got.Code, got.LocalFieldID)
	}
	if len(got.Differences) != 0 {
		t.Fatalf("differences = %+v, want none", got.Differences)
	}
	if u := got.UnmappedOptionCodes([]string{"anim_polish", "layout", "nope", "layout", "Layout"}); !slices.Equal(u, []string{"Layout", "nope"}) {
		t.Fatalf("unmapped = %v, want [Layout nope]", u)
	}
	if u := got.UnmappedOptionCodes(nil); len(u) != 0 {
		t.Fatalf("unmapped of no codes = %v", u)
	}

	// A plain-text field with a pattern and no vocabulary.
	text := openapi.FieldSchemaExportField{Code: "shot_code", Label: "Shot code", Type: "text",
		SubjectKind: openapi.FieldSchemaExportFieldSubjectKindAsset, DisplayGroup: "general", RegexpFilter: fvLabel(`[A-Z]{3}`)}
	row := &FieldDefinition{ID: fvLocalID, Code: "shot_code", Label: "Shot code", Type: "text", SubjectKind: "asset",
		DisplayGroup: "general", Status: "active", Options: []byte(`{}`), RegexpFilter: fvLabel(`[A-Z]{3}`)}
	tc := ClassifyFieldValueSource(fvDecl(t, text), []FieldMappingApproval{fvApproval(t, text)}, row)
	fvWant(t, tc, FieldValueCompatible)
	if u := tc.UnmappedOptionCodes([]string{"x"}); !slices.Equal(u, []string{"x"}) {
		t.Fatalf("a field with no vocabulary maps no option code: %v", u)
	}
}

// Approvals come from #1576 receipts: only created and matched items, for
// exactly the field whose digest the receipt recorded.
func TestApprovalFromReceiptItem(t *testing.T) {
	src := fvSource()
	d := fvDigest(t, src)
	item := FieldSchemaImportReceiptItem{Code: "shot_stage", Decision: "use_existing", Outcome: "matched", FieldID: fvLocalID, IncomingFieldDigest: d}

	for _, outcome := range []string{"matched", "created"} {
		it := item
		it.Outcome = outcome
		a, ok := ApprovalFromReceiptItem(it, src)
		if !ok {
			t.Fatalf("%s: refused", outcome)
		}
		if a.Code != "shot_stage" || a.SourceDigest != d || a.LocalFieldID != fvLocalID || !reflect.DeepEqual(a.SourceField, src) {
			t.Fatalf("%s: approval = %+v", outcome, a)
		}
		fvWant(t, ClassifyFieldValueSource(fvDecl(t, src), []FieldMappingApproval{a}, fvLocal()), FieldValueCompatible)
	}

	changed := fvSource()
	changed.Label = "Stage"
	for name, mut := range map[string]func(*FieldSchemaImportReceiptItem, *openapi.FieldSchemaExportField){
		"kept_local":     func(i *FieldSchemaImportReceiptItem, _ *openapi.FieldSchemaExportField) { i.Outcome = "kept_local" },
		"skipped":        func(i *FieldSchemaImportReceiptItem, _ *openapi.FieldSchemaExportField) { i.Outcome = "skipped" },
		"no outcome":     func(i *FieldSchemaImportReceiptItem, _ *openapi.FieldSchemaExportField) { i.Outcome = "" },
		"no local field": func(i *FieldSchemaImportReceiptItem, _ *openapi.FieldSchemaExportField) { i.FieldID = pgtype.UUID{} },
		"another code":   func(i *FieldSchemaImportReceiptItem, _ *openapi.FieldSchemaExportField) { i.Code = "shot_code" },
		"another digest": func(i *FieldSchemaImportReceiptItem, _ *openapi.FieldSchemaExportField) {
			i.IncomingFieldDigest = "sha256:" + hex.EncodeToString(make([]byte, 32))
		},
		"another source field": func(_ *FieldSchemaImportReceiptItem, f *openapi.FieldSchemaExportField) { *f = changed },
	} {
		it, f := item, fvSource()
		mut(&it, &f)
		if a, ok := ApprovalFromReceiptItem(it, f); ok {
			t.Fatalf("%s: accepted as %+v", name, a)
		}
	}
}

// No approval, or a declaration that is missing or malformed, is never
// accepted, and the declaration is judged before any approval is read.
func TestClassifyFieldValueSource_MissingApprovalsAndTypes(t *testing.T) {
	src := fvSource()
	ok := []FieldMappingApproval{fvApproval(t, src)}

	none := ClassifyFieldValueSource(fvDecl(t, src), nil, fvLocal())
	fvWant(t, none, FieldValueNotApproved)
	if u := none.UnmappedOptionCodes([]string{"layout", "anim"}); !slices.Equal(u, []string{"anim", "layout"}) {
		t.Fatalf("an unapproved verdict must leave every code unmapped: %v", u)
	}
	fvWant(t, ClassifyFieldValueSource(fvDecl(t, src), []FieldMappingApproval{}, fvLocal()), FieldValueNotApproved)
	fvWant(t, ClassifyFieldValueSource(fvDecl(t, src), nil, nil), FieldValueNotApproved)

	for name, tc := range map[string]struct {
		mut  func(*FieldValueSource)
		want string
	}{
		"no type":           {func(s *FieldValueSource) { s.Type = "" }, FieldValueSourceInvalid},
		"unknown type":      {func(s *FieldValueSource) { s.Type = "colour" }, FieldValueSourceInvalid},
		"type case":         {func(s *FieldValueSource) { s.Type = "Tree" }, FieldValueSourceInvalid},
		"no code":           {func(s *FieldValueSource) { s.Code = "" }, FieldValueSourceInvalid},
		"code case":         {func(s *FieldValueSource) { s.Code = "Shot_stage" }, FieldValueSourceInvalid},
		"no digest":         {func(s *FieldValueSource) { s.SchemaDigest = "" }, FieldValueSourceInvalid},
		"bare hex digest":   {func(s *FieldValueSource) { s.SchemaDigest = s.SchemaDigest[len("sha256:"):] }, FieldValueSourceInvalid},
		"upper-case digest": {func(s *FieldValueSource) { s.SchemaDigest = "sha256:" + "AB" + s.SchemaDigest[len("sha256:")+2:] }, FieldValueSourceInvalid},
		"short digest":      {func(s *FieldValueSource) { s.SchemaDigest = s.SchemaDigest[:len(s.SchemaDigest)-1] }, FieldValueSourceInvalid},
		"reference values":  {func(s *FieldValueSource) { s.Type = "reference" }, FieldValueTypeNotInteroperable},
		"rich text values":  {func(s *FieldValueSource) { s.Type = "rich_text" }, FieldValueTypeNotInteroperable},
	} {
		t.Run(name, func(t *testing.T) {
			s := fvDecl(t, src)
			tc.mut(&s)
			fvWant(t, ClassifyFieldValueSource(s, ok, fvLocal()), tc.want)
			// Judged before approvals: no approval gives the same reason.
			fvWant(t, ClassifyFieldValueSource(s, nil, nil), tc.want)
		})
	}
}

// An approval that does not hold together, or two different ones for the
// same code, decide nothing.
func TestClassifyFieldValueSource_InvalidAndConflictingApprovals(t *testing.T) {
	src := fvSource()
	decl := fvDecl(t, src)

	for name, mut := range map[string]func(*FieldMappingApproval){
		"digest of another field": func(a *FieldMappingApproval) { a.SourceField.Label = "Changed after review" },
		"digest not recorded":     func(a *FieldMappingApproval) { a.SourceDigest = "" },
		"no local field":          func(a *FieldMappingApproval) { a.LocalFieldID = pgtype.UUID{} },
		"approval for another code": func(a *FieldMappingApproval) {
			a.Code = "shot_code"
		},
		"source field of another code": func(a *FieldMappingApproval) {
			a.SourceField.Code = "shot_code"
			a.SourceDigest = fvDigest(t, a.SourceField)
		},
		"collection field": func(a *FieldMappingApproval) {
			a.SourceField.SubjectKind = openapi.FieldSchemaExportFieldSubjectKindCollection
			a.SourceDigest = fvDigest(t, a.SourceField)
		},
		"vocabulary type without options": func(a *FieldMappingApproval) {
			a.SourceField.Options = nil
			a.SourceDigest = fvDigest(t, a.SourceField)
		},
		"repeated term": func(a *FieldMappingApproval) {
			o := *a.SourceField.Options
			o = append(slices.Clone(o), openapi.FieldSchemaExportOption{Value: "anim_block", Children: []openapi.FieldSchemaExportOption{}})
			a.SourceField.Options = &o
			a.SourceDigest = fvDigest(t, a.SourceField)
		},
		"blank term": func(a *FieldMappingApproval) {
			o := append(slices.Clone(*a.SourceField.Options), openapi.FieldSchemaExportOption{Value: "", Children: []openapi.FieldSchemaExportOption{}})
			a.SourceField.Options = &o
			a.SourceDigest = fvDigest(t, a.SourceField)
		},
	} {
		t.Run(name, func(t *testing.T) {
			a := fvApproval(t, fvSource())
			mut(&a)
			fvWant(t, ClassifyFieldValueSource(decl, []FieldMappingApproval{a}, fvLocal()), FieldValueApprovalInvalid)
			// A valid approval beside it does not rescue it.
			fvWant(t, ClassifyFieldValueSource(decl, []FieldMappingApproval{fvApproval(t, src), a}, fvLocal()), FieldValueApprovalInvalid)
		})
	}

	// A text field approved with options is malformed too.
	text := openapi.FieldSchemaExportField{Code: "shot_stage", Label: "x", Type: "text", SubjectKind: openapi.FieldSchemaExportFieldSubjectKindAsset,
		Options: &[]openapi.FieldSchemaExportOption{}}
	fvWant(t, ClassifyFieldValueSource(fvDecl(t, text), []FieldMappingApproval{fvApproval(t, text)}, fvLocal()), FieldValueApprovalInvalid)

	// Two reviews of different source versions, or for different local rows.
	relabelled := fvSource()
	relabelled.Label = "Stage"
	fvWant(t, ClassifyFieldValueSource(decl, []FieldMappingApproval{fvApproval(t, src), fvApproval(t, relabelled)}, fvLocal()), FieldValueApprovalConflict)
	other := fvApproval(t, src)
	other.LocalFieldID = fvOtherID
	fvWant(t, ClassifyFieldValueSource(decl, []FieldMappingApproval{fvApproval(t, src), other}, fvLocal()), FieldValueApprovalConflict)

	// The same approval twice is one approval.
	fvWant(t, ClassifyFieldValueSource(decl, []FieldMappingApproval{fvApproval(t, src), fvApproval(t, src)}, fvLocal()), FieldValueCompatible)
}

// A change on the source after review, a renamed option code included,
// makes the approval stale until an operator reviews the new definition.
func TestClassifyFieldValueSource_SourceChangesAfterApproval(t *testing.T) {
	approved := []FieldMappingApproval{fvApproval(t, fvSource())}

	renamed := fvSource()
	opts := slices.Clone(*renamed.Options)
	opts[1] = openapi.FieldSchemaExportOption{Value: "animation", Label: fvLabel("Animation"), Children: opts[1].Children}
	renamed.Options = &opts

	recoded := fvSource()
	child := slices.Clone((*recoded.Options)[1].Children)
	child[0].Value = "blocking"
	ropts := slices.Clone(*recoded.Options)
	ropts[1].Children = child
	recoded.Options = &ropts

	added := fvSource()
	aopts := append(slices.Clone(*added.Options), openapi.FieldSchemaExportOption{Value: "comp", Children: []openapi.FieldSchemaExportOption{}})
	added.Options = &aopts

	relabelled := fvSource()
	relabelled.Label = "Stage"

	retyped := fvSource()
	retyped.Type = "multi_select"

	for name, f := range map[string]openapi.FieldSchemaExportField{
		"renamed root term":  renamed,
		"renamed child term": recoded,
		"added term":         added,
		"relabelled":         relabelled,
		"new type":           retyped,
	} {
		t.Run(name, func(t *testing.T) {
			got := ClassifyFieldValueSource(fvDecl(t, f), approved, fvLocal())
			fvWant(t, got, FieldValueApprovalStale)
			if u := got.UnmappedOptionCodes([]string{"layout"}); !slices.Equal(u, []string{"layout"}) {
				t.Fatalf("a stale verdict maps %v", u)
			}
		})
	}

	// The approved digest with another declared type contradicts itself.
	d := fvDecl(t, fvSource())
	d.Type = "multi_select"
	fvWant(t, ClassifyFieldValueSource(d, approved, fvLocal()), FieldValueSourceContradiction)
}

// The local definition must still be the approved row and still give a
// source value the same meaning.
func TestClassifyFieldValueSource_LocalChanges(t *testing.T) {
	src := fvSource()
	decl := fvDecl(t, src)
	approved := []FieldMappingApproval{fvApproval(t, src)}

	recreated := fvLocal()
	recreated.ID = fvOtherID

	// The approved row's id, and everything else identical, but another code:
	// not the reviewed row, however it was looked up.
	recoded := fvLocal()
	recoded.Code = "shot_phase"
	recodedRetired := fvLocal()
	recodedRetired.Code, recodedRetired.Status = "shot_phase", "archived"

	deprecated, archived := fvLocal(), fvLocal()
	deprecated.Status, archived.Status = "deprecated", "archived"

	mirrored := fvLocal()
	mirrored.MirrorsColumn = fvLabel("title")

	badOptions, badType := fvLocal(), fvLocal()
	badOptions.Options = []byte(`{"values":"layout"}`)
	badType.Type = "colour"

	renamedTerm := fvLocal()
	renamedTerm.Options = []byte(`{"values":[{"value":"layout"},{"value":"animation","children":[{"value":"anim_block"},{"value":"anim_polish"}]},{"value":"lighting"}]}`)
	retiredTerm := fvLocal()
	retiredTerm.Options = []byte(`{"values":[{"value":"layout"},{"value":"anim","children":[{"value":"anim_block","status":"deprecated","replaced_by":"anim_polish"},{"value":"anim_polish"}]},{"value":"lighting"}]}`)
	movedTerm := fvLocal()
	movedTerm.Options = []byte(`{"values":[{"value":"layout","children":[{"value":"anim_block"}]},{"value":"anim","children":[{"value":"anim_polish"}]},{"value":"lighting"}]}`)
	removedTerm := fvLocal()
	removedTerm.Options = []byte(`{"values":[{"value":"layout"},{"value":"anim","children":[{"value":"anim_block"},{"value":"anim_polish"}]}]}`)

	retyped := fvLocal()
	retyped.Type = "multi_select"
	resubjected := fvLocal()
	resubjected.SubjectKind = "collection"
	patterned := fvLocal()
	patterned.RegexpFilter = fvLabel(`[a-z]+`)

	for name, tc := range map[string]struct {
		local *FieldDefinition
		want  string
	}{
		"no local definition":   {nil, FieldValueLocalMissing},
		"deleted and recreated": {recreated, FieldValueApprovalStale},
		"same id, another code": {recoded, FieldValueApprovalStale},
		"another code, retired": {recodedRetired, FieldValueApprovalStale},
		"deprecated":            {deprecated, FieldValueLocalRetired},
		"archived":              {archived, FieldValueLocalRetired},
		"mirrors a column":      {mirrored, FieldValueLocalMirrored},
		"options do not decode": {badOptions, FieldValueLocalUnreadable},
		"type does not decode":  {badType, FieldValueLocalUnreadable},
		"type changed":          {retyped, FieldValueTypeMismatch},
		"subject changed":       {resubjected, FieldValueSubjectMismatch},
		"term renamed":          {renamedTerm, FieldValueOptionMismatch},
		"term retired":          {retiredTerm, FieldValueOptionMismatch},
		"term moved":            {movedTerm, FieldValueOptionMismatch},
		"term removed":          {removedTerm, FieldValueOptionMismatch},
		"pattern added":         {patterned, FieldValuePatternMismatch},
	} {
		t.Run(name, func(t *testing.T) {
			got := ClassifyFieldValueSource(decl, approved, tc.local)
			fvWant(t, got, tc.want)
			if u := got.UnmappedOptionCodes([]string{"layout"}); !slices.Equal(u, []string{"layout"}) {
				t.Fatalf("an incompatible verdict maps %v", u)
			}
		})
	}

	// A pattern that differs on a text field, in either direction.
	text := openapi.FieldSchemaExportField{Code: "shot_code", Label: "Shot code", Type: "text",
		SubjectKind: openapi.FieldSchemaExportFieldSubjectKindAsset, RegexpFilter: fvLabel(`[A-Z]{3}`)}
	row := &FieldDefinition{ID: fvLocalID, Code: "shot_code", Label: "Shot code", Type: "text", SubjectKind: "asset",
		Status: "active", Options: []byte(`{}`), RegexpFilter: fvLabel(`[A-Z]{4}`)}
	fvWant(t, ClassifyFieldValueSource(fvDecl(t, text), []FieldMappingApproval{fvApproval(t, text)}, row), FieldValuePatternMismatch)
	row.RegexpFilter = nil
	fvWant(t, ClassifyFieldValueSource(fvDecl(t, text), []FieldMappingApproval{fvApproval(t, text)}, row), FieldValuePatternMismatch)
}

// Everything the portable projection leaves out is this server's own, so
// local ids, access rules, defaults, extraction, aliases and retired extra
// terms change nothing. Local presentation and extra local terms are
// reported as differences and leave the verdict compatible, and an extra
// local term is still not a source code.
func TestClassifyFieldValueSource_LocalIdsAndConfiguration(t *testing.T) {
	src := fvSource()
	local := fvLocal()
	local.ReadCapability = fvLabel("assets.restricted_read")
	local.WriteCapability = fvLabel("fields.admin")
	local.ReadOnly = true
	local.AppliesTo = []int64{4, 9}
	local.DefaultValue = []byte(`{"kind":"literal","value_text":"layout"}`)
	local.ExtractionSource = "exif:Software"
	local.ExtractionMode = "always"
	local.OriginServerID = fvOriginRef
	local.DeprecatedReplacementID = fvOtherID
	local.Options = []byte(`{"values":[` +
		`{"value":"layout","label":"Layout","aliases":["lay"]},` +
		`{"value":"anim","label":"Animation","children":[{"value":"anim_block","label":"Blocking"},{"value":"anim_polish","label":"Polish"},{"value":"anim_old","status":"archived"}]},` +
		`{"value":"lighting"}],"display":"tree"}`)
	got := ClassifyFieldValueSource(fvDecl(t, src), []FieldMappingApproval{fvApproval(t, src)}, local)
	fvWant(t, got, FieldValueCompatible)
	if len(got.Differences) != 0 {
		t.Fatalf("local-only configuration reported as differences: %+v", got.Differences)
	}

	presented := fvLocal()
	presented.Label = "Stage (studio)"
	presented.DisplayOrder = 9
	presented.Options = []byte(`{"values":[{"value":"lighting","label":"Lights"},{"value":"layout","label":"Layout"},` +
		`{"value":"anim","label":"Animation","children":[{"value":"anim_polish","label":"Polish"},{"value":"anim_block","label":"Blocking"}]},{"value":"comp","label":"Compositing"}]}`)
	got = ClassifyFieldValueSource(fvDecl(t, src), []FieldMappingApproval{fvApproval(t, src)}, presented)
	fvWant(t, got, FieldValueCompatible)
	var props []string
	for _, d := range got.Differences {
		props = append(props, d.Property)
	}
	if !slices.Equal(props, []string{"display_order", "label", "options"}) {
		t.Fatalf("differences = %v, want [display_order label options]", props)
	}
	opt := got.Differences[2]
	if !slices.Equal(*opt.TermsOnlyLocal, []string{"comp"}) || len(*opt.TermsOnlyIncoming) != 0 {
		t.Fatalf("term differences: only local %v, only incoming %v", *opt.TermsOnlyLocal, *opt.TermsOnlyIncoming)
	}
	if u := got.UnmappedOptionCodes([]string{"comp", "lighting"}); !slices.Equal(u, []string{"comp"}) {
		t.Fatalf("unmapped = %v, want [comp]", u)
	}

	// The verdict carries no access decision: its exported members are the
	// four below, so a field that could be read as a permission would have
	// to be added here on purpose.
	rt := reflect.TypeOf(FieldValueCompatibility{})
	var exported []string
	for i := 0; i < rt.NumField(); i++ {
		if rt.Field(i).IsExported() {
			exported = append(exported, rt.Field(i).Name)
		}
	}
	if !slices.Equal(exported, []string{"Code", "Reason", "LocalFieldID", "Differences"}) {
		t.Fatalf("exported members = %v", exported)
	}
}

// The checks run in a fixed order, so a declaration with several faults
// always reports the same one.
func TestClassifyFieldValueSource_CheckOrder(t *testing.T) {
	src := fvSource()
	stale := fvSource()
	stale.Label = "Stage"
	retired := fvLocal()
	retired.Status = "archived"
	retired.ID = fvOtherID
	bad := fvDecl(t, src)
	bad.Type = ""

	for name, tc := range map[string]struct {
		decl      FieldValueSource
		approvals []FieldMappingApproval
		local     *FieldDefinition
		want      string
	}{
		"invalid declaration before everything": {bad, nil, nil, FieldValueSourceInvalid},
		"no approval before the local row":      {fvDecl(t, src), nil, retired, FieldValueNotApproved},
		"stale source before the local row":     {fvDecl(t, stale), []FieldMappingApproval{fvApproval(t, src)}, nil, FieldValueApprovalStale},
		"missing local before its id":           {fvDecl(t, src), []FieldMappingApproval{fvApproval(t, src)}, nil, FieldValueLocalMissing},
		"another row before its status":         {fvDecl(t, src), []FieldMappingApproval{fvApproval(t, src)}, retired, FieldValueApprovalStale},
	} {
		t.Run(name, func(t *testing.T) {
			fvWant(t, ClassifyFieldValueSource(tc.decl, tc.approvals, tc.local), tc.want)
		})
	}
}

// Classifying reads its inputs and changes none of them.
func TestClassifyFieldValueSource_DoesNotChangeItsInputs(t *testing.T) {
	src := fvSource()
	decl := fvDecl(t, src)
	approvals := []FieldMappingApproval{fvApproval(t, src)}
	local := fvLocal()
	local.Options = []byte(`{"values":[{"value":" layout ","label":" Layout "},` +
		`{"value":"anim","label":"Animation","children":[{"value":"anim_block","label":"Blocking"},{"value":"anim_polish","label":"Polish"}]},{"value":"lighting"}]}`)

	wantDecl, wantApproval, wantLocal := decl, fvApproval(t, fvSource()), *fvLocal()
	wantLocal.Options = slices.Clone(local.Options)
	got := ClassifyFieldValueSource(decl, approvals, local)
	fvWant(t, got, FieldValueCompatible)
	if decl != wantDecl || !reflect.DeepEqual(approvals[0], wantApproval) || !reflect.DeepEqual(*local, wantLocal) {
		t.Fatal("an input changed")
	}
}

// UnmappedOptionCodes checks the verdict itself, not only whether terms
// were kept, so a verdict that is not compatible never maps a code.
func TestUnmappedOptionCodes_RequiresACompatibleVerdict(t *testing.T) {
	terms := map[string]string{"layout": ""}
	for _, reason := range []string{"", FieldValueApprovalStale, FieldValueOptionMismatch} {
		c := FieldValueCompatibility{Code: "shot_stage", Reason: reason, sourceTerms: terms}
		if u := c.UnmappedOptionCodes([]string{"layout"}); !slices.Equal(u, []string{"layout"}) {
			t.Fatalf("reason %q maps %v", reason, u)
		}
	}
	c := FieldValueCompatibility{Code: "shot_stage", Reason: FieldValueCompatible, sourceTerms: terms}
	if u := c.UnmappedOptionCodes([]string{"layout"}); len(u) != 0 {
		t.Fatalf("a compatible verdict leaves %v unmapped", u)
	}
}

// UnmappedOptionCodes is a diagnostic, not a verdict: a value that names no
// option code gets an empty list whatever the verdict, so only Compatible
// can say whether a value may be used.
func TestUnmappedOptionCodes_EmptyCodesSayNothingAboutTheVerdict(t *testing.T) {
	text := openapi.FieldSchemaExportField{Code: "shot_code", Label: "Shot code", Type: "text",
		SubjectKind: openapi.FieldSchemaExportFieldSubjectKindAsset}
	row := &FieldDefinition{ID: fvLocalID, Code: "shot_code", Label: "Shot code", Type: "text", SubjectKind: "asset",
		Status: "active", Options: []byte(`{}`)}
	src := fvSource()
	for name, got := range map[string]FieldValueCompatibility{
		"text, not approved":       ClassifyFieldValueSource(fvDecl(t, text), nil, row),
		"vocabulary, not approved": ClassifyFieldValueSource(fvDecl(t, src), nil, fvLocal()),
		"vocabulary, local missing": ClassifyFieldValueSource(fvDecl(t, src),
			[]FieldMappingApproval{fvApproval(t, src)}, nil),
	} {
		t.Run(name, func(t *testing.T) {
			if got.Compatible() {
				t.Fatalf("verdict %q is compatible", got.Reason)
			}
			for _, codes := range [][]string{nil, {}} {
				if u := got.UnmappedOptionCodes(codes); len(u) != 0 {
					t.Fatalf("no codes gave %v", u)
				}
			}
		})
	}
}

// The byte form spec §19.2 pins for the schema digest, on a field whose
// strings need every escape the encoding uses: the receipt writer's old
// inline formula, the shared helper and a hand-written encoding agree, and
// those bytes are exactly the field's element in the export document.
func TestPortableFieldDigest_PinnedByteForm(t *testing.T) {
	ctl := string(rune(1))
	f := openapi.FieldSchemaExportField{
		Code:        "credit_line",
		Label:       "A<b> & \"c\" \\ café \b\f  " + ctl + "\x7f",
		Description: "one\ntwo\r\tthree",
		Type:        "select", SubjectKind: openapi.FieldSchemaExportFieldSubjectKindAsset,
		Required: true, DisplayGroup: "rights", DisplayOrder: 12,
		DisplayCondition: &[]string{"work_type=commission"},
		Options: &[]openapi.FieldSchemaExportOption{
			{Value: "studio", Label: fvLabel("Studio"), Children: []openapi.FieldSchemaExportOption{
				{Value: "studio_a", Children: []openapi.FieldSchemaExportOption{}}}},
		},
	}
	bs := string(rune(92))
	wire := `{"code":"credit_line","description":"one` + bs + `ntwo` + bs + `r` + bs + `tthree",` +
		`"display_condition":["work_type=commission"],"display_group":"rights","display_order":12,"edit_tab":null,` +
		`"label":"A` + bs + `u003cb` + bs + `u003e ` + bs + `u0026 ` + bs + `"c` + bs + `" ` + bs + bs + " café " +
		bs + `b` + bs + `f` + bs + `u2028` + bs + `u2029` + bs + `u0001` + "\x7f" + `",` +
		`"open_vocabulary":false,"options":[{"children":[{"children":[],"label":null,"value":"studio_a"}],"label":"Studio","value":"studio"}],` +
		`"regexp_filter":null,"required":true,"searchable":false,"show_in_advanced_search":false,"show_on_card":false,` +
		`"show_on_upload":false,"subject_kind":"asset","type":"select"}`
	sum := sha256.Sum256([]byte(wire))
	want := "sha256:" + hex.EncodeToString(sum[:])

	marshalled, err := json.Marshal(f)
	if err != nil {
		t.Fatal(err)
	}
	if string(marshalled) != wire {
		t.Fatalf("encoding\n got %s\nwant %s", marshalled, wire)
	}
	if old := sha256Hex(marshalled); old != want {
		t.Fatalf("the receipt writer's former inline digest %s, want %s", old, want)
	}
	if got := fvDigest(t, f); got != want {
		t.Fatalf("PortableFieldDigest = %s, want %s", got, want)
	}
	doc, _, err := canonicalImportDocument(openapi.FieldSchemaExport{Format: FieldSchemaExportFormat, Fields: []openapi.FieldSchemaExportField{f}})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(doc), `"fields":[`+wire+`]`) {
		t.Fatalf("the export document does not hold the field's bytes as its element:\n%s", doc)
	}
}
