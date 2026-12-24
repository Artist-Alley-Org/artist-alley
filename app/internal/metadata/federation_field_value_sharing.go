// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

package metadata

// ---------------------------------------------------------------------------
// Federated field value sharing (#1776, ADR 0110 §5)
// ---------------------------------------------------------------------------
//
// Which local field definitions may offer their values to peers. Two parts:
//
//  1. The operator's opt-in, federation_field_value_sharing (migration
//     00144): one row per opted-in definition, no row being the default (not
//     shared) for every definition, existing or created later. It is this
//     server's own policy, kept outside field_definition, so the portable
//     aa-field-schema/1 projection (portableField), an export, an import and
//     PortableFieldDigest can never see it. The operator API over it:
//
//     GET /fields/federation-sharing                 list the opted-in fields
//     GET /fields/federation-sharing/{field_id}      read one field's opt-in
//     PUT /fields/federation-sharing/{field_id}      {"shared": true|false}
//
//     Raw routes in front of the generated ones, like the mapping approvals:
//     fields.admin or system.admin is checked before the query, the path or
//     the body is read; the body is capped and decoded strictly. Opting in a
//     definition whose values can never travel (sharingUnsupported) is
//     refused and changes nothing; opting out is always accepted.
//
//  2. The definition half of the sender's source policy,
//     DeclarePeerSharedField: whether an opted-in definition may carry a value
//     to a peer now, for an asset of a given type, and if so how the value
//     names its field on the wire (code, type and the digest of its portable
//     projection, spec §19.2). The sender's capture and re-check
//     (federation/assetsend, asset_fields.go) call it for every opted-in
//     definition; an opt-in is never sufficient by itself.
//
// The sender (federation/assetsend) captures, records and sends values only
// toward a peer whose stored intersection holds asset-fields-1 and its
// three prerequisites.

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	openapi_types "github.com/oapi-codegen/runtime/types"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/auth"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/openapi"
)

const (
	// FieldValueSharingMaxBodyBytes bounds a PUT body, which is
	// {"shared":true} or {"shared":false}.
	FieldValueSharingMaxBodyBytes = 1024

	// The audit event types a change writes, after commit and never for a
	// request that changed nothing. The changeset holds the definition's id,
	// code and the new state, never a value.
	EventFieldSharingEnabled  = "metadata.field_sharing.enabled"
	EventFieldSharingDisabled = "metadata.field_sharing.disabled"

	// SharedFieldMaxCodeBytes is the longest field code a peer accepts
	// (spec §19.4, federation.AssetFieldsMaxCodeBytes; a test in
	// federation/assetsend pins the two equal).
	SharedFieldMaxCodeBytes = 128

	sharingPageDefault   = 25
	sharingPageMax       = 100
	sharingCursorPrefix  = "v1."
	sharingCursorMaxSize = 512
)

// Why a definition's values can never travel to a peer, whatever its
// lifecycle, gate or the asset: an opt-in is refused for these. Closed set.
const (
	SharingUnsupportedType       = "type_not_carried"      // reference or rich_text (ADR 0110 §2)
	SharingUnsupportedSubject    = "not_asset_field"       // a collection field
	SharingUnsupportedMirrored   = "mirrored"              // a view onto an assets column
	SharingUnsupportedCodeLength = "code_too_long"         // over SharedFieldMaxCodeBytes
	SharingUnsupportedUnreadable = "definition_unreadable" // its stored data does not decode
)

// Why an opted-in definition's value is withheld from a peer now (closed
// set). These are local reasons: none is ever sent.
const (
	SharingWithheldUnsupported   = "unsupported"    // a sharingUnsupported reason holds now
	SharingWithheldRetired       = "retired"        // deprecated or archived
	SharingWithheldGated         = "gated"          // a read_capability applies
	SharingWithheldNotApplicable = "not_applicable" // applies_to excludes the asset's type
)

// sharingUnsupported is why def's values can never travel, or "". The
// structural checks come first; then the portable projection itself, so a
// definition whose stored data does not decode is never opted in.
func sharingUnsupported(def FieldDefinition) string {
	switch {
	case !interoperableValueType(def.Type):
		return SharingUnsupportedType
	case def.SubjectKind != string(SubjectAsset):
		return SharingUnsupportedSubject
	case def.MirrorsColumn != nil:
		return SharingUnsupportedMirrored
	case len(def.Code) > SharedFieldMaxCodeBytes:
		return SharingUnsupportedCodeLength
	}
	if _, err := portableField(def); err != nil {
		return SharingUnsupportedUnreadable
	}
	return ""
}

// PeerFieldDeclaration is how this server names one of its fields to a peer
// (spec §19.2): the code, the type and the digest of the field's portable
// projection, the very projection an export writes and the digest a schema
// import receipt records for it (PortableFieldDigest).
type PeerFieldDeclaration struct {
	FieldID uuid.UUID
	Code    string
	Type    string
	Schema  string
	// OptionCodes, for select, multi_select and tree, is every option code
	// of the projection: the active terms, at any depth, by their stored
	// value. A stored value naming any other term has no portable meaning.
	// Nil for the other types.
	OptionCodes map[string]struct{}
}

// DeclarePeerSharedField is the definition half of ADR 0110 §5 for one
// definition and an asset of type assetType. It returns the declaration and
// "" when the definition may carry a value to a peer now; a
// SharingWithheld reason when it may not; or an error when the definition's
// stored data does not decode, which a caller must treat as a failed read
// (fail closed), never as an empty value.
//
// It does not read the opt-in, the asset, the peer or a grant: the caller
// does, and must require every one of them. The peer is never a local
// identity, so the read gate is auth.FieldValueReadable with no identity,
// the rule every value read path shares: only a field without a
// read_capability is readable.
func DeclarePeerSharedField(def FieldDefinition, assetType int64) (PeerFieldDeclaration, string, error) {
	if !interoperableValueType(def.Type) || def.SubjectKind != string(SubjectAsset) || def.MirrorsColumn != nil ||
		len(def.Code) > SharedFieldMaxCodeBytes {
		return PeerFieldDeclaration{}, SharingWithheldUnsupported, nil
	}
	if def.Status != "active" {
		return PeerFieldDeclaration{}, SharingWithheldRetired, nil
	}
	if !auth.FieldValueReadable(nil, def.ReadCapability, nil) {
		return PeerFieldDeclaration{}, SharingWithheldGated, nil
	}
	if len(def.AppliesTo) > 0 && !slices.Contains(def.AppliesTo, assetType) {
		return PeerFieldDeclaration{}, SharingWithheldNotApplicable, nil
	}
	proj, err := portableField(def)
	if err != nil {
		return PeerFieldDeclaration{}, "", err
	}
	digest, err := PortableFieldDigest(proj)
	if err != nil {
		return PeerFieldDeclaration{}, "", fmt.Errorf("metadata: digest of %s: %w", def.Code, err)
	}
	d := PeerFieldDeclaration{FieldID: uuid.UUID(def.ID.Bytes), Code: proj.Code, Type: proj.Type, Schema: digest}
	if proj.Options != nil {
		d.OptionCodes = map[string]struct{}{}
		var walk func([]openapi.FieldSchemaExportOption)
		walk = func(opts []openapi.FieldSchemaExportOption) {
			for _, o := range opts {
				d.OptionCodes[o.Value] = struct{}{}
				walk(o.Children)
			}
		}
		walk(*proj.Options)
	}
	return d, "", nil
}

// sharingToAPI projects a definition and its opt-in (sharedAt unset: none).
func sharingToAPI(def FieldDefinition, sharedAt pgtype.Timestamptz, by *int64) openapi.FieldValueSharing {
	out := openapi.FieldValueSharing{FieldId: openapi_types.UUID(uuid.UUID(def.ID.Bytes)), Code: def.Code,
		Shared: sharedAt.Valid, Supported: true}
	if sharedAt.Valid {
		t := sharedAt.Time.UTC()
		out.SharedAt = &t
		out.SharedBy = by
	}
	if reason := sharingUnsupported(def); reason != "" {
		out.Supported = false
		out.UnsupportedReason = &reason
	}
	return out
}

func sharingRefusal(reason, msg string, unsupported *string) openapi.FieldValueSharingRefusal {
	return openapi.FieldValueSharingRefusal{Reason: reason, Error: msg, UnsupportedReason: unsupported}
}

func (h *Handler) sharingFailure(w http.ResponseWriter, r *http.Request, op string, err error) {
	if h.Logger != nil {
		h.Logger.LogAttrs(r.Context(), slog.LevelError, "metadata.field_sharing."+op+".error", slog.String("err", err.Error()))
	}
	writeImportJSON(w, http.StatusInternalServerError, openapi.Error{Error: "internal error"})
}

// fieldSharingAuditView is what an audit changeset records of a change.
type fieldSharingAuditView struct {
	FieldID string
	Code    string
	Shared  bool
}

// decodeSharingUpdate accepts exactly {"shared": <boolean>}, strictly.
func decodeSharingUpdate(body []byte) (bool, bool) {
	root, err := parseStrictJSON(body)
	if err != nil || root.kind != jsonObject {
		return false, false
	}
	o := newObjectReader(root, "$")
	v := o.required("shared")
	o.noOthers()
	if len(o.problems) > 0 || v == nil || v.kind != jsonBool {
		return false, false
	}
	return v.boolean, true
}

// ServeFieldValueSharingSet is PUT /fields/federation-sharing/{field_id}.
func (h *Handler) ServeFieldValueSharingSet(w http.ResponseWriter, r *http.Request, rawID string) {
	if !historyGate(w, r) {
		return
	}
	actor := auth.IdentityFromContext(r.Context()).UserRef
	if len(r.URL.RawQuery) > 0 {
		writeImportJSON(w, http.StatusBadRequest, sharingRefusal("request_invalid", "this operation takes no query parameters", nil))
		return
	}
	if !canonicalUUID.MatchString(rawID) {
		writeImportJSON(w, http.StatusBadRequest, sharingRefusal("request_invalid", "field_id must be a lower-case UUID", nil))
		return
	}
	body, ok := readCappedBody(w, r, FieldValueSharingMaxBodyBytes)
	if !ok {
		return
	}
	shared, ok := decodeSharingUpdate(body)
	if !ok {
		writeImportJSON(w, http.StatusBadRequest, sharingRefusal("request_invalid", `the body must be exactly {"shared": true} or {"shared": false}`, nil))
		return
	}
	status, res, changed, err := h.setFieldValueSharing(r.Context(), actor, pgUUID(uuid.MustParse(rawID)), shared)
	if err != nil {
		h.sharingFailure(w, r, "set", err)
		return
	}
	if changed && h.Audit != nil {
		event, before := EventFieldSharingEnabled, false
		if !shared {
			event, before = EventFieldSharingDisabled, true
		}
		fr := res.(openapi.FieldValueSharingResult)
		id := uuid.UUID(fr.Sharing.FieldId).String()
		h.Audit.RecordChange(r.Context(), auth.RequestFromContext(r.Context()), event, nil, &actor,
			&fieldSharingAuditView{FieldID: id, Code: fr.Sharing.Code, Shared: before},
			&fieldSharingAuditView{FieldID: id, Code: fr.Sharing.Code, Shared: shared},
			map[string]any{"field_id": id, "code": fr.Sharing.Code})
	}
	writeImportJSON(w, status, res)
}

// setFieldValueSharing applies one change in one transaction. The definition
// is locked FOR NO KEY UPDATE first (LockFieldDefinitionForSharing): it
// cannot change between the structural check and the write, and the writes
// of one definition's opt-in are serialized, so a request decides on, and
// reports, the state every earlier request committed. Without that, an
// opt-out could see no row while an opt-in's insert was still in flight,
// delete nothing, and then report the opt-in once it committed. An opt-in
// that already exists is kept as it is, and an opt-out of a definition that
// is not opted in deletes nothing.
func (h *Handler) setFieldValueSharing(ctx context.Context, actor int64, id pgtype.UUID, shared bool) (int, any, bool, error) {
	tx, err := h.Pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return 0, nil, false, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	q := New(tx)
	def, err := q.LockFieldDefinitionForSharing(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return http.StatusNotFound, sharingRefusal("field_not_found", "no field definition has this id", nil), false, nil
	} else if err != nil {
		return 0, nil, false, err
	}
	changed := false
	if shared {
		if reason := sharingUnsupported(def); reason != "" {
			return http.StatusUnprocessableEntity, sharingRefusal("unsupported", "this field's values can never be offered to peers", &reason), false, nil
		}
		_, err = q.InsertFieldValueSharing(ctx, InsertFieldValueSharingParams{FieldID: id, SharedByUserRef: &actor})
	} else {
		_, err = q.DeleteFieldValueSharing(ctx, id)
	}
	switch {
	case err == nil:
		changed = true
	case !errors.Is(err, pgx.ErrNoRows):
		return 0, nil, false, err
	}
	now, err := q.GetFieldValueSharing(ctx, id)
	if err != nil {
		return 0, nil, false, err
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, nil, false, err
	}
	return http.StatusOK, openapi.FieldValueSharingResult{Sharing: sharingToAPI(now.FieldDefinition, now.SharedAt, now.SharedByUserRef),
		Changed: changed}, changed, nil
}

// ServeFieldValueSharing is GET /fields/federation-sharing/{field_id}.
func (h *Handler) ServeFieldValueSharing(w http.ResponseWriter, r *http.Request, rawID string) {
	if !historyGate(w, r) {
		return
	}
	if len(r.URL.RawQuery) > 0 {
		badHistoryRequest(w, "this operation takes no query parameters")
		return
	}
	if !canonicalUUID.MatchString(rawID) {
		badHistoryRequest(w, "field_id must be a lower-case UUID")
		return
	}
	row, err := New(h.Pool).GetFieldValueSharing(r.Context(), pgUUID(uuid.MustParse(rawID)))
	if errors.Is(err, pgx.ErrNoRows) {
		writeImportJSON(w, http.StatusNotFound, openapi.Error{Error: "no such field definition"})
		return
	}
	if err != nil {
		h.sharingFailure(w, r, "read", err)
		return
	}
	writeImportJSON(w, http.StatusOK, sharingToAPI(row.FieldDefinition, row.SharedAt, row.SharedByUserRef))
}

func encodeSharingCursor(code string) string {
	return sharingCursorPrefix + base64.RawURLEncoding.EncodeToString([]byte(code))
}

// decodeSharingCursor accepts only the exact spelling encodeSharingCursor
// writes for a field code.
func decodeSharingCursor(c string) (string, error) {
	bad := errors.New("cursor is not a well-formed sharing cursor")
	if len(c) > sharingCursorMaxSize || !strings.HasPrefix(c, sharingCursorPrefix) {
		return "", bad
	}
	raw, err := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(c, sharingCursorPrefix))
	if err != nil || !codePattern.MatchString(string(raw)) || encodeSharingCursor(string(raw)) != c {
		return "", bad
	}
	return string(raw), nil
}

// ServeFieldValueSharingList is GET /fields/federation-sharing.
func (h *Handler) ServeFieldValueSharingList(w http.ResponseWriter, r *http.Request) {
	if !historyGate(w, r) {
		return
	}
	query, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		badHistoryRequest(w, "the query string is malformed")
		return
	}
	limit := sharingPageDefault
	var after *string
	for key, vals := range query {
		if len(vals) != 1 {
			badHistoryRequest(w, fmt.Sprintf("query parameter %q is given more than once", key))
			return
		}
		v := vals[0]
		switch key {
		case "limit":
			n, err := strconv.Atoi(v)
			if !pageLimitToken.MatchString(v) || err != nil || n > sharingPageMax {
				badHistoryRequest(w, "limit must be an integer from 1 to 100")
				return
			}
			limit = n
		case "cursor":
			code, err := decodeSharingCursor(v)
			if err != nil {
				badHistoryRequest(w, err.Error())
				return
			}
			after = &code
		default:
			badHistoryRequest(w, fmt.Sprintf("unknown query parameter %q", key))
			return
		}
	}
	rows, err := New(h.Pool).ListSharedFieldDefinitions(r.Context(), ListSharedFieldDefinitionsParams{AfterCode: after, Lim: int32(limit + 1)})
	if err != nil {
		h.sharingFailure(w, r, "list", err)
		return
	}
	page := openapi.FieldValueSharingPage{Items: make([]openapi.FieldValueSharing, 0, limit)}
	for i, row := range rows {
		if i == limit {
			c := encodeSharingCursor(rows[limit-1].FieldDefinition.Code)
			page.NextCursor = &c
			break
		}
		page.Items = append(page.Items, sharingToAPI(row.FieldDefinition, row.SharedAt, row.SharedByUserRef))
	}
	writeImportJSON(w, http.StatusOK, page)
}
