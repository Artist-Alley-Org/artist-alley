// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

package metadata

// ---------------------------------------------------------------------------
// Compatibility of a peer's custom field values (#1776, ADR 0110)
// ---------------------------------------------------------------------------
//
// A peer that sends a custom value names the field the value belongs to by
// its stable code, its type and the digest of the field's portable
// aa-field-schema/1 projection (ADR 0083). ClassifyFieldValueSource decides
// whether that declaration matches a mapping an operator approved here, and
// whether this server's current definition still gives a value of that
// field the meaning it had when the mapping was approved.
//
// It answers that one question and nothing else:
//
//   - It confers no permission. A compatible verdict does not make a value
//     visible or storable. The received record's read rule, the live grant,
//     the local field's read capability and the sender's sharing rules are
//     decided elsewhere, on every delivery and every read.
//   - It imports nothing. It never creates, edits or retires a definition or
//     a vocabulary term, whatever the source declares. An open vocabulary
//     does not change that: a value naming a term the approved source did
//     not have is refused, never added.
//   - It fails closed. A missing, malformed, conflicting or stale input is
//     incompatible, with exactly one reason from a closed set, checked in a
//     fixed order.
//
// It is pure: no database, clock or network. The caller loads the
// approvals for one (peer, code) and the local definition with that code,
// and passes them in. Nothing calls it yet (ADR 0110, "Integration scope").

import (
	"encoding/json"
	"regexp"
	"sort"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/openapi"
)

// The reasons a declaration is classified the way it is. Closed set,
// listed in the order ClassifyFieldValueSource checks them (a local row
// that is not the approved one is also approval_stale, found at step 4).
const (
	// FieldValueCompatible: the declaration matches exactly one valid
	// approval, and the local definition still holds every source term
	// with the same type, subject, pattern and tree position.
	FieldValueCompatible = "compatible"

	// FieldValueSourceInvalid: the declaration itself is malformed: a code
	// that is not a field code, an unknown type or a digest that is not
	// "sha256:" and 64 lower-case hex digits.
	FieldValueSourceInvalid = "source_invalid"
	// FieldValueTypeNotInteroperable: the declared type is a valid field
	// type that the first profile does not carry (ADR 0110 §2): reference
	// values name local records, and rich text needs its own sanitisation
	// contract.
	FieldValueTypeNotInteroperable = "type_not_interoperable"
	// FieldValueNotApproved: no approval for this code was supplied.
	FieldValueNotApproved = "not_approved"
	// FieldValueApprovalInvalid: an approval does not hold together: its
	// code is not the declared code, its local field id is unset, its
	// recorded digest is not the digest of the source definition it
	// carries, or that definition is not one a value can map onto (not an
	// asset field, a type the profile does not carry, or a vocabulary
	// with a blank or repeated term).
	FieldValueApprovalInvalid = "approval_invalid"
	// FieldValueApprovalConflict: two or more different approvals were
	// supplied for the same code. Which one the operator meant is not
	// guessed.
	FieldValueApprovalConflict = "approval_conflict"
	// FieldValueApprovalStale: the approval was given for another version
	// of the source field (the declared digest differs), or the supplied
	// local row is not the reviewed one: its id or its code is not the
	// approval's (the field was deleted and created again, or the caller
	// passed a row looked up some other way).
	FieldValueApprovalStale = "approval_stale"
	// FieldValueSourceContradiction: the declared type is not the type of
	// the definition the declared digest names.
	FieldValueSourceContradiction = "source_contradiction"
	// FieldValueLocalMissing: this server has no definition with the code.
	FieldValueLocalMissing = "local_missing"
	// FieldValueLocalRetired: the local definition is deprecated or
	// archived.
	FieldValueLocalRetired = "local_retired"
	// FieldValueLocalMirrored: the local definition is a view onto an
	// assets column, which a peer's value must never reach.
	FieldValueLocalMirrored = "local_mirrored"
	// FieldValueLocalUnreadable: the local definition's stored data does
	// not decode, so its meaning cannot be compared.
	FieldValueLocalUnreadable = "local_unreadable"
	// FieldValueTypeMismatch: the local type differs from the approved
	// source type.
	FieldValueTypeMismatch = "type_mismatch"
	// FieldValueSubjectMismatch: the local subject kind differs from the
	// approved source's.
	FieldValueSubjectMismatch = "subject_mismatch"
	// FieldValueOptionMismatch: a term of the approved source vocabulary
	// is missing locally (renamed, retired or removed) or sits under
	// another parent.
	FieldValueOptionMismatch = "option_mismatch"
	// FieldValuePatternMismatch: the local value pattern (regexp_filter)
	// differs from the approved source's.
	FieldValuePatternMismatch = "pattern_mismatch"
)

// The receipt outcomes (schema_import_apply.go) that mean this server
// holds the incoming shape: ADR 0083, "Only created and matched say this
// server holds the incoming shape".
const (
	receiptOutcomeCreated = "created"
	receiptOutcomeMatched = "matched"
)

// FieldValueSource is what a peer declares about the field one of its
// values belongs to. Every member is an untrusted claim.
type FieldValueSource struct {
	// Code is the field code on the peer.
	Code string
	// Type is the field type on the peer.
	Type string
	// SchemaDigest is PortableFieldDigest of the peer's field definition.
	SchemaDigest string
}

// FieldMappingApproval is one explicit operator decision that values of a
// peer's field map onto a local definition. It is bound to the exact source
// definition that was reviewed, by its digest, and to the local row it was
// reviewed against, by id.
type FieldMappingApproval struct {
	Code string
	// SourceField is the reviewed source definition, as aa-field-schema/1
	// carries it.
	SourceField openapi.FieldSchemaExportField
	// SourceDigest is PortableFieldDigest(SourceField), as recorded when
	// the approval was given.
	SourceDigest string
	// LocalFieldID is the local definition the approval was given for.
	LocalFieldID pgtype.UUID
}

// FieldValueCompatibility is the verdict for one declaration.
type FieldValueCompatibility struct {
	Code string
	// Reason is FieldValueCompatible or one incompatibility reason.
	Reason string
	// LocalFieldID is the local definition the values map onto. Set only
	// when compatible.
	LocalFieldID pgtype.UUID
	// Differences are the portable differences between the local
	// definition and the approved source, for an operator to read. Present
	// whenever both could be projected, whatever the verdict; a compatible
	// verdict can carry presentation differences (a local label, order or
	// extra term), which the local definition owns.
	Differences []openapi.FieldSchemaImportDifference

	// sourceTerms is the approved source vocabulary (term value to parent
	// value, "" at the root), kept only when compatible.
	sourceTerms map[string]string
}

// Compatible reports whether the declaration was classified compatible.
// It is the verdict: a caller must require it before using ANY value of
// the field, whatever its type and whether or not the value names option
// codes.
func (c FieldValueCompatibility) Compatible() bool { return c.Reason == FieldValueCompatible }

// UnmappedOptionCodes is a diagnostic for vocabulary values. It returns,
// sorted and unique, the option codes of one value that the approved source
// vocabulary does not hold. It is not a verdict and never replaces
// Compatible: the caller requires Compatible first for every value, and
// then a vocabulary value is usable only when this is also empty.
//
// When the verdict is not compatible every code given is reported, but a
// value that names no option code (a text, number or date value, or an
// empty selection) gets an empty list under ANY verdict. An empty result
// therefore says nothing about whether the value may be used.
func (c FieldValueCompatibility) UnmappedOptionCodes(codes []string) []string {
	seen := map[string]bool{}
	out := []string{}
	for _, code := range codes {
		if seen[code] {
			continue
		}
		seen[code] = true
		if !c.Compatible() || c.sourceTerms == nil {
			out = append(out, code)
			continue
		}
		if _, ok := c.sourceTerms[code]; !ok {
			out = append(out, code)
		}
	}
	sort.Strings(out)
	return out
}

// PortableFieldDigest is the digest a schema import receipt records for an
// incoming field (FieldSchemaImportReceiptItem.IncomingFieldDigest):
// "sha256:" and the lower-case hex SHA-256 of the field's encoding/json
// encoding, with no trailing newline.
func PortableFieldDigest(f openapi.FieldSchemaExportField) (string, error) {
	b, err := json.Marshal(f)
	if err != nil {
		return "", err
	}
	return sha256Hex(b), nil
}

// ApprovalFromReceiptItem turns one schema import receipt item (#1576)
// into an approval, given the source field the operator now presents as
// the one that receipt reviewed. It returns false unless the item says this
// server holds the incoming shape (created or matched), names a local
// definition, and recorded the digest of exactly that field.
//
// A receipt is evidence of review, not of who the source was: its source
// label and URI are untrusted notes (ADR 0083). Binding an approval to a
// peer is the caller's explicit act (ADR 0110 §1).
func ApprovalFromReceiptItem(item FieldSchemaImportReceiptItem, source openapi.FieldSchemaExportField) (FieldMappingApproval, bool) {
	if item.Outcome != receiptOutcomeCreated && item.Outcome != receiptOutcomeMatched {
		return FieldMappingApproval{}, false
	}
	if !item.FieldID.Valid || item.Code != source.Code {
		return FieldMappingApproval{}, false
	}
	d, err := PortableFieldDigest(source)
	if err != nil || d != item.IncomingFieldDigest {
		return FieldMappingApproval{}, false
	}
	return FieldMappingApproval{Code: item.Code, SourceField: source, SourceDigest: d, LocalFieldID: item.FieldID}, true
}

var portableDigestPattern = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

// interoperableValueType reports whether values of a field type can be
// carried by the first custom-value profile (ADR 0110 §2).
func interoperableValueType(t string) bool {
	switch t {
	case "text", "longtext", "number", "boolean", "date", "datetime", "select", "multi_select", "tree":
		return true
	}
	return false
}

// ClassifyFieldValueSource classifies one declaration against the
// approvals supplied for its code and the local definition with that code
// (nil when there is none). The caller looks the local row up by the
// declared code; the classifier checks it anyway, and a row whose id or
// code is not the approval's is approval_stale. The checks run in the order
// of the reason constants, and the first failure decides.
func ClassifyFieldValueSource(src FieldValueSource, approvals []FieldMappingApproval, local *FieldDefinition) FieldValueCompatibility {
	out := FieldValueCompatibility{Code: src.Code, Differences: []openapi.FieldSchemaImportDifference{}}
	fail := func(reason string) FieldValueCompatibility {
		out.Reason = reason
		out.LocalFieldID = pgtype.UUID{}
		out.sourceTerms = nil
		return out
	}

	// 1. The declaration on its own.
	if !codePattern.MatchString(src.Code) || !validFieldType(src.Type) || !portableDigestPattern.MatchString(src.SchemaDigest) {
		return fail(FieldValueSourceInvalid)
	}
	if !interoperableValueType(src.Type) {
		return fail(FieldValueTypeNotInteroperable)
	}

	// 2. Exactly one valid approval. Exact duplicates fold into one.
	if len(approvals) == 0 {
		return fail(FieldValueNotApproved)
	}
	var approval FieldMappingApproval
	var approvalTerms map[string]string
	for i, a := range approvals {
		terms, ok := validApproval(a, src.Code)
		if !ok {
			return fail(FieldValueApprovalInvalid)
		}
		if i == 0 {
			approval, approvalTerms = a, terms
			continue
		}
		if a.SourceDigest != approval.SourceDigest || a.LocalFieldID != approval.LocalFieldID {
			return fail(FieldValueApprovalConflict)
		}
	}

	// 3. The approval is for the source definition the peer declares now.
	if src.SchemaDigest != approval.SourceDigest {
		return fail(FieldValueApprovalStale)
	}
	if src.Type != approval.SourceField.Type {
		return fail(FieldValueSourceContradiction)
	}

	// 4. The local definition is the one approved, and can hold values.
	if local == nil {
		return fail(FieldValueLocalMissing)
	}
	if local.ID != approval.LocalFieldID || local.Code != approval.Code {
		return fail(FieldValueApprovalStale)
	}
	if local.Status != "active" {
		return fail(FieldValueLocalRetired)
	}
	if local.MirrorsColumn != nil && *local.MirrorsColumn != "" {
		return fail(FieldValueLocalMirrored)
	}
	proj, err := portableField(*local)
	if err != nil {
		return fail(FieldValueLocalUnreadable)
	}
	localTerms, ok := termParents(proj.Options)
	if !ok {
		return fail(FieldValueLocalUnreadable)
	}
	if diffs, err := portableDifferences(proj, approval.SourceField); err == nil {
		out.Differences = diffs
	}

	// 5. The same meaning: type, subject, pattern and every source term,
	// under the same parent. Terms only the local vocabulary has are the
	// local server's own and change nothing about a source value.
	if proj.Type != approval.SourceField.Type {
		return fail(FieldValueTypeMismatch)
	}
	if proj.SubjectKind != approval.SourceField.SubjectKind {
		return fail(FieldValueSubjectMismatch)
	}
	for term, parent := range approvalTerms {
		lp, ok := localTerms[term]
		if !ok || lp != parent {
			return fail(FieldValueOptionMismatch)
		}
	}
	if !equalOptionalString(proj.RegexpFilter, approval.SourceField.RegexpFilter) {
		return fail(FieldValuePatternMismatch)
	}

	out.Reason = FieldValueCompatible
	out.LocalFieldID = local.ID
	out.sourceTerms = approvalTerms
	return out
}

// validApproval checks one approval on its own and returns its source
// vocabulary as term to parent.
func validApproval(a FieldMappingApproval, code string) (map[string]string, bool) {
	if a.Code != code || a.SourceField.Code != code || !a.LocalFieldID.Valid {
		return nil, false
	}
	d, err := PortableFieldDigest(a.SourceField)
	if err != nil || d != a.SourceDigest {
		return nil, false
	}
	if a.SourceField.SubjectKind != openapi.FieldSchemaExportFieldSubjectKindAsset || !interoperableValueType(a.SourceField.Type) {
		return nil, false
	}
	if hasVocabulary(a.SourceField.Type) != (a.SourceField.Options != nil) {
		return nil, false
	}
	return termParents(a.SourceField.Options)
}

// termParents flattens a portable vocabulary into term value to parent
// value ("" at the root). A blank or repeated value makes it unusable: a
// value naming that term would not say which one it means.
func termParents(opts *[]openapi.FieldSchemaExportOption) (map[string]string, bool) {
	out := map[string]string{}
	if opts == nil {
		return out, true
	}
	ok := true
	var walk func(list []openapi.FieldSchemaExportOption, parent string)
	walk = func(list []openapi.FieldSchemaExportOption, parent string) {
		for _, o := range list {
			if _, dup := out[o.Value]; dup || o.Value == "" {
				ok = false
				return
			}
			out[o.Value] = parent
			walk(o.Children, o.Value)
		}
	}
	walk(*opts, "")
	if !ok {
		return nil, false
	}
	return out, true
}

func equalOptionalString(a, b *string) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}
