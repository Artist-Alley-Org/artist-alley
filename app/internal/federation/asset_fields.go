// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// Profile asset-fields-1 (docs/spec/federation/v1.md §19; #1776, ADR 0110).
//
// Pure, side-effect-free validators for the profile's one member,
// aa:fields, and for its placement on an asset Update: the executable form
// of §19.1 to §19.5, tested by testdata/asset_fields_vectors.json.
//
// The member is a complete snapshot of an asset's shareable custom field
// values. Each entry names its field by code, type and the digest of the
// sender's portable field definition, and carries one value in the exact
// representation §19.3 gives its type. Parsing is data only: it adopts no
// schema, decides no mapping or permission, and reads and writes nothing.
// Whether a value means anything on this receiver is decided later, against
// an operator's approved mapping (metadata.ClassifyFieldValueSource), and
// whether anyone may see it is decided on every read.
//
// ValidateMembers refuses aa:fields unless the receiver's MemberContext
// sets AssetFields, which only a receiver whose storage is wired does
// (inbox.Handler and inbox.Dispatcher SetAssetFieldsApplied), and then only
// under all four stored tokens. The token is advertised
// (peer.CapAssetFields1), so a pairing whose real handshake stored all four
// on both sides sends and admits the member; any other peer, a pairing
// made before both sides advertised it included, is refused.
//
// A nil error from these functions is a statement about the bytes and the
// stored profile intersection only. It is not a signature check, a peer or
// grant authorization, an admission, or a write.

package federation

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// ProfileAssetFields1 is the profile token of §19. It is in effect only
// together with every token in AssetFieldsProfiles.
const ProfileAssetFields1 = "asset-fields-1"

// MemberAssetFields is the profile's one member (§19.1), on an Update of
// an origin-owned asset only.
const MemberAssetFields = "aa:fields"

// AssetFieldsProfiles is every profile that must be in the stored
// intersection for asset-fields-1 to be in effect (§19.1).
var AssetFieldsProfiles = []string{ProfileAssetFields1, ProfileAssetMetadata1, ProfileArchival1, ProfileOriginalTransfer1}

// Bounds of §19.4, in UTF-8 bytes unless they count entries.
const (
	// AssetFieldsMaxMemberBytes bounds the raw member value from its
	// opening { through its closing }, whitespace inside it included.
	AssetFieldsMaxMemberBytes = 65536
	// AssetFieldsMaxEntries bounds the entries of one snapshot.
	AssetFieldsMaxEntries = 64
	// AssetFieldsMaxCodeBytes bounds a field code.
	AssetFieldsMaxCodeBytes = 128
	// AssetFieldsMaxTextBytes bounds a text value.
	AssetFieldsMaxTextBytes = 4096
	// AssetFieldsMaxLongtextBytes bounds a longtext value.
	AssetFieldsMaxLongtextBytes = 16384
	// AssetFieldsMaxOptionCodeBytes bounds one option code.
	AssetFieldsMaxOptionCodeBytes = 256
	// AssetFieldsMaxOptions bounds the option codes of one multi_select
	// value.
	AssetFieldsMaxOptions = 64
)

// The field types §19.3 carries, and the shape each value takes.
const (
	AssetFieldTypeText        = "text"
	AssetFieldTypeLongtext    = "longtext"
	AssetFieldTypeNumber      = "number"
	AssetFieldTypeBoolean     = "boolean"
	AssetFieldTypeDate        = "date"
	AssetFieldTypeDatetime    = "datetime"
	AssetFieldTypeSelect      = "select"
	AssetFieldTypeMultiSelect = "multi_select"
	AssetFieldTypeTree        = "tree"
)

// ErrFieldsInvalid: an aa:fields member, or its placement, does not match
// §19 (the profile's own reason, fields_invalid). No running receiver emits
// it: the profile is disabled (ValidateMembers). Its messages name a fixed
// member path, an entry position and a rule, never a received value or key.
var ErrFieldsInvalid = errors.New("federation: asset-fields-1 member invalid")

// AssetFieldsSnapshot is a validated aa:fields member: every shared custom
// value of one asset, sorted by Code. An empty Fields is a snapshot with no
// shared value, which clears every earlier one.
type AssetFieldsSnapshot struct {
	Fields []AssetFieldEntry
}

// AssetFieldEntry is one field's value, as the sender declared it.
type AssetFieldEntry struct {
	// Code is the field's stable code on the sender.
	Code string
	// Type is one of the AssetFieldType constants.
	Type string
	// Schema is the sha256: digest of the sender's portable field
	// definition (§19.2).
	Schema string
	// Value holds exactly the member Type selects.
	Value AssetFieldValue
}

// AssetFieldValue is one value in the representation of its type
// (§19.3). Exactly one member is set: Text for text and longtext, Number,
// Bool, Date (a calendar date, YYYY-MM-DD), DateTime (UTC, whole
// microseconds), Option for select and tree, Options for multi_select
// (sorted, unique, never empty).
type AssetFieldValue struct {
	Text     *string
	Number   *float64
	Bool     *bool
	Date     *string
	DateTime *time.Time
	Option   *string
	Options  []string
}

// The keys of the member and of an entry (§19.2).
var (
	assetFieldsKeys     = []string{"fields"}
	assetFieldEntryKeys = []string{"code", "type", "schema", "value"}
)

var (
	assetFieldCodePattern   = regexp.MustCompile(`^[a-z][a-z0-9_]*$`)
	assetFieldSchemaPattern = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
	assetFieldDatePattern   = regexp.MustCompile(`^[0-9]{4}-[0-9]{2}-[0-9]{2}$`)
)

// fieldsInvalid builds an ErrFieldsInvalid with a fixed path and rule.
// Callers pass only constant text and positions.
func fieldsInvalid(path, rule string) error {
	return fmt.Errorf("%w: %s: %s", ErrFieldsInvalid, path, rule)
}

// ParseAssetFields strictly decodes and validates a raw aa:fields member
// (§19.2 to §19.4):
//
//  1. valid UTF-8, a JSON object, and at most AssetFieldsMaxMemberBytes
//     from { through }, measured on the raw bytes;
//  2. strict JSON: no trailing value, no invalid escape or unpaired
//     surrogate, and no repeated name at any depth (the RFC 8785
//     canonicalizer is the guard; its output is discarded);
//  3. exactly the key fields, an array of at most AssetFieldsMaxEntries
//     entries, sorted strictly by code (so no code repeats);
//  4. each entry exactly code, type, schema and value: a field code, a
//     type §19.3 carries, a sha256: digest, and a value in that type's
//     exact representation. A null value, an object, a nested array or a
//     value of another type is refused, never coerced.
//
// Values are kept exactly as decoded: nothing is trimmed, truncated,
// normalized or reordered.
func ParseAssetFields(raw json.RawMessage) (*AssetFieldsSnapshot, error) {
	if !utf8.Valid(raw) {
		return nil, fieldsInvalid(MemberAssetFields, "is not valid UTF-8")
	}
	span := bytes.Trim(raw, " \t\r\n")
	if len(span) == 0 || span[0] != '{' {
		return nil, fieldsInvalid(MemberAssetFields, "must be a JSON object")
	}
	if len(span) > AssetFieldsMaxMemberBytes {
		return nil, fieldsInvalid(MemberAssetFields, "is longer than 65536 bytes")
	}
	if _, err := Canonicalize(raw); err != nil {
		return nil, fieldsInvalid(MemberAssetFields, "is not strict JSON (syntax, Unicode escape or a repeated name)")
	}
	top, err := fieldsExactObject(raw, MemberAssetFields, assetFieldsKeys)
	if err != nil {
		return nil, err
	}
	const listPath = MemberAssetFields + ".fields"
	if !isJSONKind(top["fields"], '[') {
		return nil, fieldsInvalid(listPath, "must be an array (empty when no value is shared)")
	}
	var entries []json.RawMessage
	if err := json.Unmarshal(top["fields"], &entries); err != nil {
		return nil, fieldsInvalid(listPath, "must be an array (empty when no value is shared)")
	}
	if len(entries) > AssetFieldsMaxEntries {
		return nil, fieldsInvalid(listPath, "has more than 64 entries")
	}
	s := &AssetFieldsSnapshot{Fields: make([]AssetFieldEntry, 0, len(entries))}
	for i, e := range entries {
		entry, err := parseAssetFieldEntry(e, fmt.Sprintf("%s[%d]", listPath, i))
		if err != nil {
			return nil, err
		}
		if i > 0 && entry.Code <= s.Fields[i-1].Code {
			return nil, fieldsInvalid(fmt.Sprintf("%s[%d].code", listPath, i), "must sort strictly after the previous entry's code (byte order, no repeats)")
		}
		s.Fields = append(s.Fields, entry)
	}
	return s, nil
}

// fieldsExactObject decodes a JSON object whose keys must be exactly want,
// compared case-sensitively, none missing, none extra.
func fieldsExactObject(raw json.RawMessage, path string, want []string) (map[string]json.RawMessage, error) {
	if !isJSONKind(raw, '{') {
		return nil, fieldsInvalid(path, "must be a JSON object")
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, fieldsInvalid(path, "must be a JSON object")
	}
	for k := range m {
		found := false
		for _, w := range want {
			if k == w {
				found = true
				break
			}
		}
		if !found {
			return nil, fieldsInvalid(path, "has a member this profile does not define")
		}
	}
	for _, k := range want {
		if _, ok := m[k]; !ok {
			return nil, fieldsInvalid(path+"."+k, "is required")
		}
	}
	return m, nil
}

func parseAssetFieldEntry(raw json.RawMessage, path string) (AssetFieldEntry, error) {
	m, err := fieldsExactObject(raw, path, assetFieldEntryKeys)
	if err != nil {
		return AssetFieldEntry{}, err
	}
	var e AssetFieldEntry
	if e.Code, err = fieldsString(m["code"], path+".code", "must be a field code: a lower-case letter, then lower-case letters, digits or _, at most 128 bytes"); err != nil {
		return e, err
	}
	if len(e.Code) > AssetFieldsMaxCodeBytes || !assetFieldCodePattern.MatchString(e.Code) {
		return e, fieldsInvalid(path+".code", "must be a field code: a lower-case letter, then lower-case letters, digits or _, at most 128 bytes")
	}
	const typeRule = "must be text, longtext, number, boolean, date, datetime, select, multi_select or tree"
	if e.Type, err = fieldsString(m["type"], path+".type", typeRule); err != nil {
		return e, err
	}
	if e.Schema, err = fieldsString(m["schema"], path+".schema", "must be sha256: and 64 lower-case hex digits"); err != nil {
		return e, err
	}
	if !assetFieldSchemaPattern.MatchString(e.Schema) {
		return e, fieldsInvalid(path+".schema", "must be sha256: and 64 lower-case hex digits")
	}
	vpath := path + ".value"
	v := m["value"]
	if isJSONNull(v) {
		return e, fieldsInvalid(vpath, "must not be null: a field with no shared value is left out of the snapshot")
	}
	switch e.Type {
	case AssetFieldTypeText, AssetFieldTypeLongtext:
		max, rule := AssetFieldsMaxTextBytes, "must be nonempty text of at most 4096 bytes with no control character other than tab or line feed"
		if e.Type == AssetFieldTypeLongtext {
			max, rule = AssetFieldsMaxLongtextBytes, "must be nonempty text of at most 16384 bytes with no control character other than tab or line feed"
		}
		t, err := fieldsString(v, vpath, rule)
		if err != nil {
			return e, err
		}
		if err := checkText(vpath, t, max, true); err != nil {
			return e, fieldsInvalid(vpath, rule)
		}
		e.Value.Text = &t
	case AssetFieldTypeNumber:
		n, err := fieldsNumber(v, vpath)
		if err != nil {
			return e, err
		}
		e.Value.Number = &n
	case AssetFieldTypeBoolean:
		t := bytes.TrimSpace(v)
		switch {
		case bytes.Equal(t, []byte("true")):
			b := true
			e.Value.Bool = &b
		case bytes.Equal(t, []byte("false")):
			b := false
			e.Value.Bool = &b
		default:
			return e, fieldsInvalid(vpath, "must be true or false")
		}
	case AssetFieldTypeDate:
		const rule = "must be a calendar date, YYYY-MM-DD"
		d, err := fieldsString(v, vpath, rule)
		if err != nil {
			return e, err
		}
		if !assetFieldDatePattern.MatchString(d) {
			return e, fieldsInvalid(vpath, rule)
		}
		if _, err := time.Parse("2006-01-02", d); err != nil {
			return e, fieldsInvalid(vpath, rule)
		}
		e.Value.Date = &d
	case AssetFieldTypeDatetime:
		const rule = "must be an RFC 3339 UTC time ending in Z, with 0 to 6 fraction digits and no trailing zero"
		d, err := fieldsString(v, vpath, rule)
		if err != nil {
			return e, err
		}
		t, err := time.Parse(time.RFC3339Nano, d)
		if err != nil || t.Nanosecond()%1000 != 0 || t.UTC().Format(time.RFC3339Nano) != d {
			return e, fieldsInvalid(vpath, rule)
		}
		t = t.UTC()
		e.Value.DateTime = &t
	case AssetFieldTypeSelect, AssetFieldTypeTree:
		code, err := fieldsOptionCode(v, vpath)
		if err != nil {
			return e, err
		}
		e.Value.Option = &code
	case AssetFieldTypeMultiSelect:
		const rule = "must be an array of 1 to 64 option codes, sorted strictly in byte order (no repeats)"
		if !isJSONKind(v, '[') {
			return e, fieldsInvalid(vpath, rule)
		}
		var items []json.RawMessage
		if err := json.Unmarshal(v, &items); err != nil || len(items) == 0 || len(items) > AssetFieldsMaxOptions {
			return e, fieldsInvalid(vpath, rule)
		}
		codes := make([]string, 0, len(items))
		for j, it := range items {
			code, err := fieldsOptionCode(it, fmt.Sprintf("%s[%d]", vpath, j))
			if err != nil {
				return e, err
			}
			if j > 0 && code <= codes[j-1] {
				return e, fieldsInvalid(vpath, rule)
			}
			codes = append(codes, code)
		}
		e.Value.Options = codes
	default:
		return e, fieldsInvalid(path+".type", typeRule)
	}
	return e, nil
}

// fieldsString decodes a JSON string, refusing any other kind.
func fieldsString(raw json.RawMessage, path, rule string) (string, error) {
	if !isJSONKind(raw, '"') {
		return "", fieldsInvalid(path, rule)
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return "", fieldsInvalid(path, rule)
	}
	return s, nil
}

// fieldsNumber decodes a JSON number that is a finite IEEE 754 double.
// The canonicalizer has already proved raw is a JSON value, so a value
// starting with - or a digit is a JSON number.
func fieldsNumber(raw json.RawMessage, path string) (float64, error) {
	const rule = "must be a JSON number within the range of an IEEE 754 double"
	t := bytes.TrimSpace(raw)
	if len(t) == 0 || !(t[0] == '-' || (t[0] >= '0' && t[0] <= '9')) {
		return 0, fieldsInvalid(path, rule)
	}
	n, err := strconv.ParseFloat(string(t), 64)
	if err != nil || math.IsInf(n, 0) || math.IsNaN(n) {
		return 0, fieldsInvalid(path, rule)
	}
	return n, nil
}

// fieldsOptionCode decodes one option code: nonempty text of at most
// AssetFieldsMaxOptionCodeBytes, no control character, and no white space
// at either end (an exported code never has any).
func fieldsOptionCode(raw json.RawMessage, path string) (string, error) {
	const rule = "must be an option code: nonempty text of at most 256 bytes with no control character and no space at either end"
	s, err := fieldsString(raw, path, rule)
	if err != nil {
		return "", err
	}
	if s == "" || len(s) > AssetFieldsMaxOptionCodeBytes {
		return "", fieldsInvalid(path, rule)
	}
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			return "", fieldsInvalid(path, rule)
		}
	}
	first, _ := utf8.DecodeRuneInString(s)
	last, _ := utf8.DecodeLastRuneInString(s)
	if unicode.IsSpace(first) || unicode.IsSpace(last) {
		return "", fieldsInvalid(path, rule)
	}
	return s, nil
}

// MarshalCanonical encodes the snapshot as §19.2 writes it, in the RFC 8785
// canonical form: the member a sender puts on the wire, byte for byte. It
// refuses a snapshot ParseAssetFields would refuse, so a sender cannot
// emit what a receiver must reject.
//
// The text and option strings the type selects are checked for valid
// UTF-8 before they are encoded: encoding/json would replace an invalid
// byte with U+FFFD, and the reparse would then accept a value that is not
// the one held (§19.4: values are kept exactly).
func (s AssetFieldsSnapshot) MarshalCanonical() ([]byte, error) {
	type wireEntry struct {
		Code   string `json:"code"`
		Type   string `json:"type"`
		Schema string `json:"schema"`
		Value  any    `json:"value"`
	}
	entries := make([]wireEntry, 0, len(s.Fields))
	for i, f := range s.Fields {
		vpath := fmt.Sprintf("%s.fields[%d].value", MemberAssetFields, i)
		var v any
		switch f.Type {
		case AssetFieldTypeText, AssetFieldTypeLongtext:
			if f.Value.Text != nil {
				if !utf8.ValidString(*f.Value.Text) {
					return nil, fieldsInvalid(vpath, "is not valid UTF-8")
				}
				v = *f.Value.Text
			}
		case AssetFieldTypeNumber:
			if f.Value.Number != nil {
				v = *f.Value.Number
			}
		case AssetFieldTypeBoolean:
			if f.Value.Bool != nil {
				v = *f.Value.Bool
			}
		case AssetFieldTypeDate:
			if f.Value.Date != nil {
				v = *f.Value.Date
			}
		case AssetFieldTypeDatetime:
			if f.Value.DateTime != nil {
				v = f.Value.DateTime.UTC().Format(time.RFC3339Nano)
			}
		case AssetFieldTypeSelect, AssetFieldTypeTree:
			if f.Value.Option != nil {
				if !utf8.ValidString(*f.Value.Option) {
					return nil, fieldsInvalid(vpath, "is not valid UTF-8")
				}
				v = *f.Value.Option
			}
		case AssetFieldTypeMultiSelect:
			if f.Value.Options != nil {
				for j, o := range f.Value.Options {
					if !utf8.ValidString(o) {
						return nil, fieldsInvalid(fmt.Sprintf("%s[%d]", vpath, j), "is not valid UTF-8")
					}
				}
				v = f.Value.Options
			}
		}
		if v == nil {
			return nil, fieldsInvalid(vpath, "has no value of its type")
		}
		entries = append(entries, wireEntry{Code: f.Code, Type: f.Type, Schema: f.Schema, Value: v})
	}
	out, err := CanonicalizeValue(map[string]any{"fields": entries})
	if err != nil {
		return nil, err
	}
	if _, err := ParseAssetFields(out); err != nil {
		return nil, err
	}
	return out, nil
}

// ValidateAssetFieldsMembers checks the placement of aa:fields on an
// envelope (§19.1, §19.5). Without the member it does nothing, so every
// message without it is validated exactly as before. With it, in order:
//
//  1. the receiver applies the profile (mc.AssetFields) and every
//     AssetFieldsProfiles token is in the stored, negotiated intersection
//     (ErrProfileNotNegotiated), before any member is examined;
//  2. no member in clear beside an encryption block (ErrInvalidMember);
//  3. only on an Update, with an aa:asset companion (ErrFieldsInvalid);
//  4. no other member beside them, aa:metadata included (ErrUnknownField):
//     a descriptive snapshot travels in its own Update;
//  5. the companion carries no descriptive member, even null
//     (ErrFieldsInvalid); a case-folded alias of one is an invalid
//     archival member (ErrArchivalInvalid);
//  6. the companion is a valid aa:asset naming the envelope object
//     (ErrArchivalInvalid), and the object is on the actor's origin
//     (ErrInvalidMember);
//  7. the member itself (ParseAssetFields).
//
// It does not verify the signature, that the actor belongs to the sending
// peer, any grant or any mapping. It reads env and changes nothing.
func ValidateAssetFieldsMembers(env *Envelope, mc MemberContext) error {
	raw, ok := env.Extra[MemberAssetFields]
	if !ok {
		return nil
	}
	if !mc.AssetFields {
		return fmt.Errorf("%w: %s is not applied by this receiver", ErrProfileNotNegotiated, ProfileAssetFields1)
	}
	for _, token := range AssetFieldsProfiles {
		if mc.Negotiated == nil || !mc.Negotiated(token) {
			return fmt.Errorf("%w: %s needs %s", ErrProfileNotNegotiated, MemberAssetFields, token)
		}
	}
	if env.Encryption != nil {
		return fmt.Errorf("%w: %s in clear beside an encryption block", ErrInvalidMember, MemberAssetFields)
	}
	if env.Type != ActivityUpdate {
		return fieldsInvalid(MemberAssetFields, "is allowed only on an Update of an asset")
	}
	companion, ok := env.Extra[MemberArchivalAsset]
	if !ok {
		return fieldsInvalid(MemberAssetFields, "requires an aa:asset member on the same Update")
	}
	for name := range env.Extra {
		if name != MemberAssetFields && name != MemberArchivalAsset && name != PropEncryptionPublicKey {
			return fmt.Errorf("%w: an Update carrying %s has a member it does not define", ErrUnknownField, MemberAssetFields)
		}
	}
	var companionKeys map[string]json.RawMessage
	if err := json.Unmarshal(companion, &companionKeys); err == nil {
		for name := range companionKeys {
			for _, forbidden := range metadataForbiddenCompanion {
				switch {
				case name == forbidden:
					return fieldsInvalid(MemberArchivalAsset, "must not carry a descriptive member beside "+MemberAssetFields)
				case strings.EqualFold(name, forbidden):
					return invalid(MemberArchivalAsset, "has a member that is not an exact archival-1 name")
				}
			}
		}
	}
	if err := ValidateArchivalMembers(env, true); err != nil {
		return err
	}
	if err := checkPriorActivityObject(env); err != nil {
		return err
	}
	_, err := ParseAssetFields(raw)
	return err
}
