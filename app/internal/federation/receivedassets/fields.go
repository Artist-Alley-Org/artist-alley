// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// The read-time projection of a received asset's custom-value claims
// (#1776, spec v1 §19.6, ADR 0110 §2, §3, §5): the one decision the detail
// (current_fields), its IIIF manifest (metadata) and the operators' review
// (GetReceivedAssetFieldClaims) all take, so no surface can show what
// another would hide.
//
// # What is decided, on every request
//
// In one REPEATABLE READ, READ ONLY transaction, so every input below is
// read from the same database snapshot and the projection cannot write
// (it runs SELECT statements only inside that framing):
//
//  1. the asset's current fields snapshot (assetingest.CurrentFieldsIn,
//     the descriptive selection over the kept fields snapshots);
//  2. for the same record and caller: the record is still viewable
//     (ViewableSQL), is of the snapshot's peer and asset, no tombstone is
//     kept, and the snapshot's bound version is held here as public and
//     verified (boundPublicSQL). A record no longer viewable answers as
//     the caller's surface answers a refusal (404); a bound version that
//     is not public shows nothing, never an older snapshot;
//  3. the active mapping approvals of that peer for the declared codes
//     (the approval store, migration 00143) and the local definitions with
//     those codes.
//
// Then each claim is classified by metadata.ClassifyFieldValueSource, the
// pure check that fails closed, against those approvals and that
// definition. A claim is shown only when the verdict is compatible, every
// option code it names is a term of the approved source
// (UnmappedOptionCodes is empty), and the local definition's own read
// capability admits the caller (auth.FieldValueReadable, as every local
// value read path uses). Everything else is kept unmapped: omitted from
// the detail and the manifest, unnamed and uncounted, and listed with its
// bounded verdict only in the review.
//
// Nothing here writes anything. An approval or a field decides only what
// is shown of a claim; it never changes who may see the record, its
// files, a local value or a permission.
package receivedassets

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	openapi_types "github.com/oapi-codegen/runtime/types"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/auth"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/assetingest"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/metadata"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/openapi"
)

// VerdictOptionUnmapped is the review verdict of a compatible claim that
// names an option code the approved source does not hold.
const VerdictOptionUnmapped = "option_unmapped"

// fieldValue is one claim that may be shown, with what its surfaces need.
type fieldValue struct {
	api     openapi.ReceivedAssetFieldValue
	display []string // the value as text, a vocabulary value as its local labels
}

// fieldsView is the projection of one record's current fields snapshot.
type fieldsView struct {
	rev    *assetingest.FieldsRevision
	shown  []fieldValue
	claims []openapi.ReceivedAssetFieldClaim
}

// fieldsProjection decides record id's current fields snapshot for the
// caller (the file header). view is nil when no snapshot may be shown at
// all (none is current, or its bound version is not public here); visible
// is false when the record is no longer viewable by the caller.
func (h *Handler) fieldsProjection(ctx context.Context, caller *auth.Identity, id, peerID uuid.UUID, assetURI string) (view *fieldsView, visible bool, err error) {
	ref := int64(0)
	if caller != nil {
		ref = caller.UserRef
	}
	// One snapshot (the file header): READ ONLY, so nothing here can write.
	err = pgx.BeginTxFunc(ctx, h.Pool, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}, func(tx pgx.Tx) error {
		rev, err := assetingest.CurrentFieldsIn(ctx, tx, peerID, assetURI)
		if err != nil {
			return fmt.Errorf("receivedassets: current fields: %w", err)
		}
		if rev == nil {
			// The record must still be viewable for an empty answer too.
			var ok bool
			err := tx.QueryRow(ctx, `SELECT TRUE FROM federation_received_assets r
				WHERE r.id = $2 AND `+ViewableSQL("r", "$1")+` AND `+noTombstoneSQL, ref, id).Scan(&ok)
			if errors.Is(err, pgx.ErrNoRows) {
				return nil
			}
			if err != nil {
				return fmt.Errorf("receivedassets: current fields recheck: %w", err)
			}
			visible = true
			return nil
		}
		var bound bool
		err = tx.QueryRow(ctx, `SELECT `+boundPublicSQL("$5", "$6")+`
			  FROM federation_received_assets r
			 WHERE r.id = $2 AND r.peer_id = $3 AND r.origin_asset_uri = $4 AND `+ViewableSQL("r", "$1")+`
			   AND `+noTombstoneSQL,
			ref, id, rev.PeerID, rev.AssetURI, rev.VersionURI, rev.FileSetSHA256).Scan(&bound)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("receivedassets: current fields recheck: %w", err)
		}
		visible = true
		if !bound {
			return nil
		}
		view, err = classifyFields(ctx, tx, caller, rev)
		return err
	})
	if err != nil || !visible {
		return nil, false, err
	}
	return view, true, nil
}

// classifyFields classifies every claim of rev, reading in the
// projection's snapshot tx (the file header).
func classifyFields(ctx context.Context, q pgx.Tx, caller *auth.Identity, rev *assetingest.FieldsRevision) (*fieldsView, error) {
	view := &fieldsView{rev: rev, claims: []openapi.ReceivedAssetFieldClaim{}}
	if len(rev.Snapshot.Fields) == 0 {
		return view, nil
	}
	codes := make([]string, 0, len(rev.Snapshot.Fields))
	for _, e := range rev.Snapshot.Fields {
		codes = append(codes, e.Code)
	}
	approvals := map[string][]metadata.FieldMappingApproval{}
	rows, err := q.Query(ctx, `SELECT field_code, local_field_id, source_definition, source_digest
		  FROM federation_field_mapping_approvals
		 WHERE peer_id = $1 AND state = 'active' AND field_code = ANY($2::text[])`, rev.PeerID, codes)
	if err != nil {
		return nil, fmt.Errorf("receivedassets: mapping approvals: %w", err)
	}
	for rows.Next() {
		var a metadata.FieldMappingApproval
		var local pgtype.UUID
		var source string
		if err := rows.Scan(&a.Code, &local, &source, &a.SourceDigest); err != nil {
			rows.Close()
			return nil, fmt.Errorf("receivedassets: mapping approvals: %w", err)
		}
		a.LocalFieldID = local
		// A stored definition that does not decode is left empty: the
		// classifier then finds the approval invalid (approval_invalid).
		_ = json.Unmarshal([]byte(source), &a.SourceField)
		approvals[a.Code] = append(approvals[a.Code], a)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("receivedassets: mapping approvals: %w", err)
	}
	defs, err := metadata.New(q).ListFieldDefinitionsByCodes(ctx, codes)
	if err != nil {
		return nil, fmt.Errorf("receivedassets: local definitions: %w", err)
	}
	locals := map[string]*metadata.FieldDefinition{}
	for i := range defs {
		locals[defs[i].Code] = &defs[i]
	}
	for _, e := range rev.Snapshot.Fields {
		local := locals[e.Code]
		verdict := metadata.ClassifyFieldValueSource(metadata.FieldValueSource{Code: e.Code, Type: e.Type, SchemaDigest: e.Schema},
			approvals[e.Code], local)
		reason := verdict.Reason
		optionCodes := entryOptionCodes(e)
		if verdict.Compatible() && len(verdict.UnmappedOptionCodes(optionCodes)) > 0 {
			reason = VerdictOptionUnmapped
		}
		claim := openapi.ReceivedAssetFieldClaim{Code: e.Code, Type: e.Type, Schema: e.Schema, Value: wireValue(e), Verdict: reason}
		if reason == metadata.FieldValueCompatible {
			fid := openapi_types.UUID(verdict.LocalFieldID.Bytes)
			claim.FieldId = &fid
		}
		view.claims = append(view.claims, claim)
		if reason != metadata.FieldValueCompatible || local == nil || !auth.FieldValueReadable(caller, local.ReadCapability, nil) {
			continue
		}
		v := fieldValue{api: openapi.ReceivedAssetFieldValue{
			FieldId: openapi_types.UUID(local.ID.Bytes),
			Code:    e.Code,
			Type:    e.Type,
			Label:   local.Label,
			Value:   wireValue(e),
		}}
		if len(optionCodes) > 0 {
			labels := localTermLabels(local.Options, optionCodes)
			v.api.OptionLabels = &labels
			v.display = labels
		} else {
			v.display = []string{displayText(e)}
		}
		view.shown = append(view.shown, v)
	}
	return view, nil
}

// entryOptionCodes are the option codes a vocabulary value names (none for
// any other type).
func entryOptionCodes(e federation.AssetFieldEntry) []string {
	switch {
	case e.Value.Option != nil:
		return []string{*e.Value.Option}
	case e.Value.Options != nil:
		return append([]string(nil), e.Value.Options...)
	}
	return nil
}

// wireValue is the entry's value in its §19.3 representation.
func wireValue(e federation.AssetFieldEntry) any {
	v := e.Value
	switch {
	case v.Text != nil:
		return *v.Text
	case v.Number != nil:
		return *v.Number
	case v.Bool != nil:
		return *v.Bool
	case v.Date != nil:
		return *v.Date
	case v.DateTime != nil:
		return v.DateTime.UTC().Format(time.RFC3339Nano)
	case v.Option != nil:
		return *v.Option
	case v.Options != nil:
		return append([]string(nil), v.Options...)
	}
	return nil
}

// displayText is a non-vocabulary value as text, for the manifest.
func displayText(e federation.AssetFieldEntry) string {
	v := e.Value
	switch {
	case v.Text != nil:
		return *v.Text
	case v.Number != nil:
		return strconv.FormatFloat(*v.Number, 'g', -1, 64)
	case v.Bool != nil:
		return strconv.FormatBool(*v.Bool)
	case v.Date != nil:
		return *v.Date
	case v.DateTime != nil:
		return v.DateTime.UTC().Format(time.RFC3339Nano)
	}
	return ""
}

// localTermLabels are the local labels of codes in the local vocabulary
// raw, in order; a term with no label (or not found, which a compatible
// verdict excludes) shows its code.
func localTermLabels(raw []byte, codes []string) []string {
	var doc struct {
		Values []metadata.FieldOption `json:"values"`
	}
	_ = json.Unmarshal(raw, &doc)
	labels := map[string]string{}
	var walk func([]metadata.FieldOption)
	walk = func(opts []metadata.FieldOption) {
		for _, o := range opts {
			if o.Label != "" {
				labels[o.Value] = o.Label
			}
			walk(o.Children)
		}
	}
	walk(doc.Values)
	out := make([]string, 0, len(codes))
	for _, c := range codes {
		if l, ok := labels[c]; ok {
			out = append(out, l)
		} else {
			out = append(out, c)
		}
	}
	return out
}

// currentFields is the detail's current_fields, or nil when nothing is
// shown (the object is omitted, so it never says whether unmapped claims
// exist).
func (v *fieldsView) currentFields() *openapi.ReceivedAssetCurrentFields {
	if v == nil || len(v.shown) == 0 {
		return nil
	}
	out := &openapi.ReceivedAssetCurrentFields{
		Profile:          openapi.AssetFields1,
		RevisionId:       openapi_types.UUID(v.rev.RevisionID),
		ActivityUri:      v.rev.ActivityURI,
		ActorUri:         v.rev.ActorURI,
		VersionUri:       v.rev.VersionURI,
		FileSetSha256:    v.rev.FileSetSHA256,
		Published:        v.rev.Published,
		PublishedSeconds: v.rev.PublishedSeconds,
		PublishedNanos:   v.rev.PublishedNanos,
		Fields:           make([]openapi.ReceivedAssetFieldValue, 0, len(v.shown)),
	}
	for _, f := range v.shown {
		out.Fields = append(out.Fields, f.api)
	}
	return out
}

// manifestMetadata is the manifest's metadata pairs, or nil when nothing
// is shown: the local label and the value as text, neither language-tagged.
func (v *fieldsView) manifestMetadata() *[]openapi.ReceivedAssetMetadataLabelValue {
	if v == nil || len(v.shown) == 0 {
		return nil
	}
	out := make([]openapi.ReceivedAssetMetadataLabelValue, 0, len(v.shown))
	for _, f := range v.shown {
		out = append(out, openapi.ReceivedAssetMetadataLabelValue{
			Label: openapi.ReceivedAssetMetadataLanguageMap{"none": {f.api.Label}},
			Value: openapi.ReceivedAssetMetadataLanguageMap{"none": iiifPlainText(f.display)},
		})
	}
	return &out
}

// iiifPlainText keeps every value in IIIF's plain-text mode. IIIF
// Presentation 3.0 §4.5 reads a value whose first character is "<" and
// last character is ">" as HTML, and recommends a trailing space when the
// intended value is plain text
// (https://iiif.io/api/presentation/3.0/#45-html-hypertext-markup-language-markup-in-property-values).
// A received claim is never markup here, so such a value gets that one
// space; every other value is unchanged. Only the manifest uses it: the
// kept snapshot and the detail API keep the exact string.
func iiifPlainText(values []string) []string {
	out := make([]string, len(values))
	for i, v := range values {
		if len(v) > 0 && v[0] == '<' && v[len(v)-1] == '>' {
			v += " "
		}
		out[i] = v
	}
	return out
}

// GetReceivedAssetFieldClaims is the operators' review of a record's
// current fields snapshot (the file header): fields.admin or system.admin,
// and the record viewable by the caller. Every refusal is the same 404.
func (h *Handler) GetReceivedAssetFieldClaims(ctx context.Context, req openapi.GetReceivedAssetFieldClaimsRequestObject) (openapi.GetReceivedAssetFieldClaimsResponseObject, error) {
	caller := auth.IdentityFromContext(ctx)
	if caller == nil || caller.UserRef <= 0 || !(caller.Can("fields.admin") || caller.Can("system.admin")) {
		return openapi.GetReceivedAssetFieldClaims404JSONResponse{NotFoundJSONResponse: notFound()}, nil
	}
	id := uuid.UUID(req.Id)
	var peerID uuid.UUID
	var assetURI string
	err := h.Pool.QueryRow(ctx, `SELECT r.peer_id, r.origin_asset_uri FROM federation_received_assets r
		WHERE r.id = $2 AND `+ViewableSQL("r", "$1")+` AND `+noTombstoneSQL, caller.UserRef, id).Scan(&peerID, &assetURI)
	if errors.Is(err, pgx.ErrNoRows) {
		return openapi.GetReceivedAssetFieldClaims404JSONResponse{NotFoundJSONResponse: notFound()}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("receivedassets: field claims: %w", err)
	}
	view, visible, err := h.fieldsProjection(ctx, caller, id, peerID, assetURI)
	if err != nil {
		return nil, err
	}
	if !visible {
		return openapi.GetReceivedAssetFieldClaims404JSONResponse{NotFoundJSONResponse: notFound()}, nil
	}
	body := openapi.ReceivedAssetFieldClaims{Claims: []openapi.ReceivedAssetFieldClaim{}}
	if view != nil {
		rid := openapi_types.UUID(view.rev.RevisionID)
		au, pub := view.rev.ActivityURI, view.rev.Published
		body.RevisionId, body.ActivityUri, body.Published = &rid, &au, &pub
		body.Claims = view.claims
	}
	return openapi.GetReceivedAssetFieldClaims200JSONResponse{Body: body,
		Headers: openapi.GetReceivedAssetFieldClaims200ResponseHeaders{CacheControl: noStore()}}, nil
}
