// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// Package metadata implements the admin-extensible metadata layer
// described in ADR 0012:
//
//   - GET / POST / PATCH / DELETE on /fields          — schema admin
//   - GET on /assets/{id}/fields                       — read all values
//   - PUT / DELETE on /assets/{id}/fields/{field_id}   — write values
//   - GET on /assets/{id}/fields/{field_id}/history    — audit trail
//
// Storage rides on three tables: field_definition (the schema),
// asset_field_value (typed values, one column per primitive),
// asset_field_value_history (append-only audit). The search_text
// TSVECTOR on assets is maintained by Postgres triggers so search
// stays consistent even when PHP writes during the transition.
package metadata

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	openapi_types "github.com/oapi-codegen/runtime/types"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/audit"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/auth"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/cache"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/openapi"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/richtext"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/visibility"
)

// Cache domain names. Stable strings used as NOTIFY targets — peer
// instances key off these when dispatching invalidations.
const (
	cacheDomainFieldByID = "field_definition.id"
)

// codePattern matches the admin-supplied field code (federation slug).
var codePattern = regexp.MustCompile(`^[a-z][a-z0-9_]*$`)

// Capability gates for the field-management surface. Field-VALUE
// operations require asset write access, which today reduces to
// "authenticated"; per-asset ACL lands in a later phase.
const (
	CapFieldsAdmin = "fields.admin"
	CapSystemAdmin = "system.admin"

	// CapVocabularyExtend lets a value CREATE a term an open field does
	// not have yet (ADR 0092 §2, migration 00057). Deliberately not
	// CapFieldsAdmin: adding a keyword while cataloguing is an artist's
	// gesture, and requiring schema authority for it is the operator
	// round-trip #789 exists to remove. Seeded onto Base — every
	// signed-in user — so the dial's default matches the behaviour that
	// shipped in #830; an operator restricting extension revokes it.
	CapVocabularyExtend = "fields.vocabulary.extend"

	// CapVocabularyMerge lets one term be folded into another,
	// rewriting stored values across assets and collections and leaving
	// a tombstone. Admin-only: it is the single vocabulary operation
	// that edits records their owners did not touch.
	CapVocabularyMerge = "fields.vocabulary.merge"
)

// canExtendVocabulary reports whether this caller may create terms.
// system.admin wildcards, as everywhere; fields.admin does NOT imply
// it, and does not need to — the Admin role holds both.
func canExtendVocabulary(id *auth.Identity) bool {
	return id != nil && id.Can(CapVocabularyExtend)
}

// Handler implements the metadata slice of openapi.StrictServerInterface.
type Handler struct {
	Pool   *pgxpool.Pool
	Logger *slog.Logger

	// fieldsByID caches field_definition rows by UUID string. Reads
	// on the hot path (SetAssetFieldValue, GetField) go through it;
	// writes (Create/Update/Archive) call Invalidate which drops the
	// local copy AND broadcasts to peer instances via the cache
	// Registry's NOTIFY channel. Nil-safe: a Handler built without
	// a registry skips the cache and reads always go to the DB.
	fieldsByID *cache.Cache[FieldDefinition]

	// registry is held for cross-domain NOTIFYs — specifically the
	// metadata.extraction_config domain that the asset/metadata
	// extraction package owns. SetFieldExtraction emits on that
	// domain after a successful write so the asset/metadata cache
	// picks up the new wiring on the next extract job. Nil-safe.
	registry *cache.Registry

	// Audit records the one metadata operation that edits records
	// their owners did not touch: a vocabulary merge (#789). Wired in
	// production (internal/http/api.go); nil-tolerant because tests
	// construct the handler without it, and a missing audit recorder
	// must not fail a merge that otherwise succeeded.
	Audit *audit.Recorder

	// collectionValues caches the full collection_field_value list
	// per collection (Phase 1.9.B). Per-collection eviction on
	// upsert/delete; cross-instance NOTIFY via the same Registry.
	// Capability filtering runs on the way out so a single cache
	// entry serves every caller.
	collectionValues *cache.Cache[collectionValueCacheEntry]
}

// NewHandler binds the metadata handler to the DB pool and the
// shared cache registry. Passing a nil registry is legal — the
// handler falls back to direct DB reads (useful in tests that
// don't want to spin up the LISTEN goroutine).
func NewHandler(pool *pgxpool.Pool, logger *slog.Logger, registry *cache.Registry) *Handler {
	h := &Handler{Pool: pool, Logger: logger, registry: registry}
	if registry != nil {
		// 5000 entries comfortably covers thousand-field installs
		// while staying ~1MB of resident memory. The LRU evicts
		// cold field defs without losing them — next read repopulates.
		h.fieldsByID = cache.Register[FieldDefinition](registry, cacheDomainFieldByID, 5000)
	}
	h.setCollectionValueCache(registry)
	return h
}

// getFieldByIDCached resolves a field_definition row, hitting the
// LRU on a warm cache and falling back to a DB read + populate on
// miss. Returns the same shape sqlc emits so callers don't care
// whether they got a cached copy.
func (h *Handler) getFieldByIDCached(ctx context.Context, id pgtype.UUID) (FieldDefinition, error) {
	idStr := uuidString(id)
	if h.fieldsByID != nil {
		if v, ok := h.fieldsByID.Get(idStr); ok {
			return v, nil
		}
	}
	row, err := New(h.Pool).GetFieldDefinitionByID(ctx, id)
	if err != nil {
		return row, err
	}
	if h.fieldsByID != nil {
		h.fieldsByID.Add(idStr, row)
	}
	return row, nil
}

// invalidateField drops the local LRU entry and broadcasts to
// peers. Best-effort — a NOTIFY failure logs but doesn't propagate
// so writers don't fail because of cache plumbing.
func (h *Handler) invalidateField(ctx context.Context, id pgtype.UUID) {
	if h.fieldsByID == nil {
		return
	}
	if err := h.fieldsByID.Invalidate(ctx, uuidString(id)); err != nil {
		h.Logger.LogAttrs(ctx, slog.LevelWarn, "metadata.cache.invalidate.error",
			slog.String("domain", cacheDomainFieldByID),
			slog.String("key", uuidString(id)),
			slog.String("err", err.Error()),
		)
	}
}

// InvalidateFieldVocabulary drops EVERY cached copy of one field
// definition's options document, and is what an accept-and-create write
// must call after it commits (#830).
//
// Two caches hold that document and they are invalidated by different
// mechanisms, which is exactly why this is one function rather than two
// calls at each site:
//
//   - the field-by-id LRU in this package, read by SetAssetFieldValue /
//     SetCollectionFieldValue. A stale entry here makes the NEXT value
//     write re-resolve against a vocabulary missing the term just
//     created — which the row lock in EnsureOpenVocabularyTerms already
//     protects against, but only because it re-reads. Everything else
//     reading a field definition would show the old term list.
//
//   - the extraction-config list on the metadata.extraction_config
//     domain, whose FieldExtractionConfig.Options is a verbatim copy of
//     the same document. A stale entry there makes the next extract job
//     match an incoming keyword against a vocabulary that does not have
//     it yet — which is survivable (the row lock re-resolves against
//     the live document before minting anything) but wasteful, since
//     every job would re-propose terms that already exist.
//
//     Today that emit reaches nobody: asset/metadata's Cache type is
//     never constructed in the boot wire, so ListExtractionConfig reads
//     the database on every job. The emit is here because the domain is
//     what a wired cache WOULD listen on, and a cache added later must
//     not have to remember that this write path exists.
//
// Exported because the extraction path creates terms too, from
// app/internal/http's writer adapter, which sits above this package and
// cannot reach the unexported invalidator. Best-effort throughout: a
// NOTIFY failure logs and does not propagate, matching invalidateField.
func (h *Handler) InvalidateFieldVocabulary(ctx context.Context, fieldID pgtype.UUID) {
	h.invalidateField(ctx, fieldID)
	if h.registry == nil {
		return
	}
	if err := h.registry.Emit(ctx, "metadata.extraction_config", "all"); err != nil && h.Logger != nil {
		h.Logger.LogAttrs(ctx, slog.LevelWarn,
			"metadata.cache.extraction_config.emit_error",
			slog.String("err", err.Error()),
		)
	}
}

// ---------------------------------------------------------------------------
// ListFields
// ---------------------------------------------------------------------------

func (h *Handler) ListFields(
	ctx context.Context,
	req openapi.ListFieldsRequestObject,
) (openapi.ListFieldsResponseObject, error) {
	if auth.IdentityFromContext(ctx) == nil {
		return openapi.ListFields401JSONResponse{
			UnauthorizedJSONResponse: openapi.UnauthorizedJSONResponse{Error: "authentication required"},
		}, nil
	}
	q := New(h.Pool)

	// `status` composes with `asset_type` (#1389). It did not before:
	// this branch pinned status='active' and discarded whatever the
	// caller sent, so "which fields are live" had two answers depending
	// on whether an unrelated filter was present, and the asset edit
	// surface could not ask for the definitions a record may still
	// legitimately hold values on.
	//
	// The active-only narrowing is not gone, it MOVED to the caller that
	// owns it. Offering fields for a NEW value is a COMPOSER's question
	// and the composer asks it explicitly — upload.svelte.ts's
	// fieldsForAssetType already sent `status=active` alongside
	// `asset_type`, where it was previously a no-op.
	if req.Params.AssetType != nil {
		var assetTypeStatus *string
		if req.Params.Status != nil {
			v := string(*req.Params.Status)
			assetTypeStatus = &v
		}
		rows, err := q.ListFieldDefinitionsForAssetType(ctx, ListFieldDefinitionsForAssetTypeParams{
			Status: assetTypeStatus,
			Rt:     *req.Params.AssetType,
		})
		if err != nil {
			return nil, fmt.Errorf("metadata: list by rt: %w", err)
		}
		out := make([]openapi.FieldDefinition, 0, len(rows))
		for _, r := range rows {
			out = append(out, fieldDefToAPI(r))
		}
		return openapi.ListFields200JSONResponse(out), nil
	}

	var statusFilter *string
	if req.Params.Status != nil {
		s := string(*req.Params.Status)
		statusFilter = &s
	}
	var subjectFilter *string
	if req.Params.SubjectKind != nil {
		s := string(*req.Params.SubjectKind)
		subjectFilter = &s
	}
	rows, err := q.ListFieldDefinitions(ctx, ListFieldDefinitionsParams{
		Status:      statusFilter,
		SubjectKind: subjectFilter,
	})
	if err != nil {
		return nil, fmt.Errorf("metadata: list: %w", err)
	}
	out := make([]openapi.FieldDefinition, 0, len(rows))
	for _, r := range rows {
		out = append(out, fieldDefToAPI(r))
	}
	return openapi.ListFields200JSONResponse(out), nil
}

// ---------------------------------------------------------------------------
// CreateField
// ---------------------------------------------------------------------------

func (h *Handler) CreateField(
	ctx context.Context,
	req openapi.CreateFieldRequestObject,
) (openapi.CreateFieldResponseObject, error) {
	id := auth.IdentityFromContext(ctx)
	if id == nil {
		return openapi.CreateField401JSONResponse{
			UnauthorizedJSONResponse: openapi.UnauthorizedJSONResponse{Error: "authentication required"},
		}, nil
	}
	if !canAdminFields(id) {
		return openapi.CreateField403JSONResponse{
			ForbiddenJSONResponse: openapi.ForbiddenJSONResponse{Error: "field admin capability required"},
		}, nil
	}
	if req.Body == nil {
		return openapi.CreateField400JSONResponse{
			BadRequestJSONResponse: openapi.BadRequestJSONResponse{Error: "missing body"},
		}, nil
	}
	in := req.Body
	code := strings.TrimSpace(in.Code)
	if !codePattern.MatchString(code) {
		return openapi.CreateField400JSONResponse{
			BadRequestJSONResponse: openapi.BadRequestJSONResponse{Error: "code must match ^[a-z][a-z0-9_]*$"},
		}, nil
	}
	label := strings.TrimSpace(in.Label)
	if label == "" {
		return openapi.CreateField400JSONResponse{
			BadRequestJSONResponse: openapi.BadRequestJSONResponse{Error: "label is required"},
		}, nil
	}
	if !validFieldType(string(in.Type)) {
		return openapi.CreateField400JSONResponse{
			BadRequestJSONResponse: openapi.BadRequestJSONResponse{Error: "unknown field type"},
		}, nil
	}

	optsJSON, err := encodeJSON(in.Options, "{}")
	if err != nil {
		return nil, err
	}
	// Validate the controlled vocabulary at the door so a bad
	// replaced_by or an unknown status can never reach storage.
	optsJSON, err = NormalizeOptionsDoc(optsJSON)
	if err != nil {
		return openapi.CreateField400JSONResponse{
			BadRequestJSONResponse: openapi.BadRequestJSONResponse{Error: err.Error()},
		}, nil
	}
	// subject_kind discriminator (Phase 1.9.B). Defaults to asset for
	// callers that don't supply one — preserves the pre-1.9.B
	// "everything is an asset field" semantics.
	subject := SubjectAsset
	if in.SubjectKind != nil {
		parsed, err := ParseSubjectKind(string(*in.SubjectKind))
		if err != nil {
			return openapi.CreateField400JSONResponse{
				BadRequestJSONResponse: openapi.BadRequestJSONResponse{Error: err.Error()},
			}, nil
		}
		subject = parsed
	}

	// The default is validated against the options document the SAME
	// request is storing, not against whatever the row held a moment
	// ago — otherwise a field created with its vocabulary and its
	// default in one call could only ever be rejected.
	var defaultJSON []byte
	if in.DefaultValue != nil {
		if subject != SubjectAsset {
			return openapi.CreateField400JSONResponse{
				BadRequestJSONResponse: openapi.BadRequestJSONResponse{
					Error: "upload defaults apply to asset fields only; this field describes a collection",
				},
			}, nil
		}
		defaultJSON, err = encodeFieldDefault(string(in.Type), optsJSON, in.DefaultValue)
		if err != nil {
			return openapi.CreateField400JSONResponse{
				BadRequestJSONResponse: openapi.BadRequestJSONResponse{Error: err.Error()},
			}, nil
		}
	}

	// One transaction under both display-condition graph locks: stored
	// imported conditions that name this code are validated against the
	// field being created before it is inserted (#1576, ADR 0099 §10).
	row, conflict, err := h.createFieldSerialized(ctx, CreateFieldDefinitionParams{
		Code:             code,
		Label:            label,
		Description:      strOr(in.Description, ""),
		Type:             string(in.Type),
		Options:          optsJSON,
		Required:         boolOr(in.Required, false),
		Searchable:       boolOr(in.Searchable, true),
		AppliesTo:        int64SliceOr(in.AppliesTo, []int64{}),
		ReadCapability:   in.ReadCapability,
		WriteCapability:  in.WriteCapability,
		DisplayOrder:     int32Or(in.DisplayOrder, 100),
		DisplayGroup:     strOr(in.DisplayGroup, "general"),
		Status:           "active",
		CreatedByUserRef: &id.UserRef,
		SubjectKind:      string(subject),
		DefaultValue:     defaultJSON,
		OpenVocabulary:   boolOr(in.OpenVocabulary, false),
	})
	if conflict != nil {
		return openapi.CreateField409JSONResponse(*conflict), nil
	}
	if err != nil {
		// Most likely a duplicate code violating the UNIQUE
		// constraint. Surface that as a friendly 400.
		if strings.Contains(err.Error(), "field_definition_code_key") {
			return openapi.CreateField400JSONResponse{
				BadRequestJSONResponse: openapi.BadRequestJSONResponse{Error: "field code already exists"},
			}, nil
		}
		return nil, fmt.Errorf("metadata: create: %w", err)
	}
	h.invalidateField(ctx, row.ID)
	return openapi.CreateField201JSONResponse(fieldDefToAPI(row)), nil
}

// ---------------------------------------------------------------------------
// GetField
// ---------------------------------------------------------------------------

func (h *Handler) GetField(
	ctx context.Context,
	req openapi.GetFieldRequestObject,
) (openapi.GetFieldResponseObject, error) {
	if auth.IdentityFromContext(ctx) == nil {
		return openapi.GetField401JSONResponse{
			UnauthorizedJSONResponse: openapi.UnauthorizedJSONResponse{Error: "authentication required"},
		}, nil
	}
	row, err := h.getFieldByIDCached(ctx, pgtype.UUID{Bytes: uuid.UUID(req.Id), Valid: true})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return openapi.GetField404JSONResponse{
				NotFoundJSONResponse: openapi.NotFoundJSONResponse{Error: "field not found"},
			}, nil
		}
		return nil, err
	}
	return openapi.GetField200JSONResponse(fieldDefToAPI(row)), nil
}

// ---------------------------------------------------------------------------
// UpdateField
// ---------------------------------------------------------------------------

func (h *Handler) UpdateField(
	ctx context.Context,
	req openapi.UpdateFieldRequestObject,
) (openapi.UpdateFieldResponseObject, error) {
	id := auth.IdentityFromContext(ctx)
	if id == nil {
		return openapi.UpdateField401JSONResponse{
			UnauthorizedJSONResponse: openapi.UnauthorizedJSONResponse{Error: "authentication required"},
		}, nil
	}
	if !canAdminFields(id) {
		return openapi.UpdateField403JSONResponse{
			ForbiddenJSONResponse: openapi.ForbiddenJSONResponse{Error: "field admin capability required"},
		}, nil
	}
	if req.Body == nil {
		return openapi.UpdateField400JSONResponse{
			BadRequestJSONResponse: openapi.BadRequestJSONResponse{Error: "missing body"},
		}, nil
	}

	in := req.Body
	pgID := pgtype.UUID{Bytes: uuid.UUID(req.Id), Valid: true}
	q := New(h.Pool)

	// Load the current row straight from the DB — NOT the by-id cache.
	// A cached updated_at could be stale, which would turn the
	// concurrency guard below into theatre.
	cur, err := q.GetFieldDefinitionByID(ctx, pgID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return openapi.UpdateField404JSONResponse{
				NotFoundJSONResponse: openapi.NotFoundJSONResponse{Error: "field not found"},
			}, nil
		}
		return nil, fmt.Errorf("metadata: update load: %w", err)
	}

	// Optimistic-concurrency check (ADR 0012 amendment). Editing one
	// option rewrites the whole options document, so an unguarded
	// write silently discards a concurrent editor's curation. Truncate
	// both sides to µs — Postgres stores at µs, Go marshals at ns.
	// Caller opts in by sending the field; absent = last-write-wins.
	if in.IfUnchangedSince != nil && cur.UpdatedAt.Valid {
		stored := cur.UpdatedAt.Time.Truncate(time.Microsecond)
		sent := in.IfUnchangedSince.Truncate(time.Microsecond)
		if !stored.Equal(sent) {
			return openapi.UpdateField409JSONResponse{
				Error:     "field was edited by someone else after your last load; reload and try again",
				UpdatedAt: cur.UpdatedAt.Time,
			}, nil
		}
	}

	params := UpdateFieldDefinitionParams{
		ID:                      pgID,
		Label:                   in.Label,
		Description:             in.Description,
		Required:                in.Required,
		Searchable:              in.Searchable,
		AppliesTo:               appliesToOrNil(in.AppliesTo),
		ReadCapability:          in.ReadCapability,
		WriteCapability:         in.WriteCapability,
		DisplayOrder:            int32PtrOpt(in.DisplayOrder),
		DisplayGroup:            in.DisplayGroup,
		DeprecatedReplacementID: uuidFromOpenAPIPtr(in.DeprecatedReplacementId),
		OpenVocabulary:          in.OpenVocabulary,
		ShowOnCard:              in.ShowOnCard,
		ShowInAdvancedSearch:    in.ShowInAdvancedSearch,
		ShowOnUpload:            in.ShowOnUpload,
		UpdatedByUserRef:        &id.UserRef,
	}
	// A carded field may not be a GATED field (#552). The card renders on
	// browse, for a page of assets, where no per-field capability has been
	// evaluated — so the combination is refused rather than silently
	// stripped at render time, which would be a setting that does nothing
	// with no error anywhere.
	//
	// Checked against the state this request LANDS ON, not the state it
	// starts from, which is the same reading the default-vs-options check
	// below makes: an operator who removes the capability and cards the
	// field in one PATCH must succeed, and one who cards a field while
	// giving it a capability must fail. The CHECK constraint enforces the
	// invariant either way; this is what turns it into a 400 with a
	// sentence instead of a 500.
	carded := cur.ShowOnCard
	if in.ShowOnCard != nil {
		carded = *in.ShowOnCard
	}
	gate := ""
	if cur.ReadCapability != nil {
		gate = *cur.ReadCapability
	}
	if in.ReadCapability != nil {
		gate = *in.ReadCapability
	}
	if carded && gate != "" {
		return openapi.UpdateField400JSONResponse{
			BadRequestJSONResponse: openapi.BadRequestJSONResponse{
				Error: "a field with a read capability cannot be shown on cards: the card renders on browse, where no per-field capability has been checked",
			},
		}, nil
	}
	// A mirrored field may not be gated at all (#1577): its column leaves
	// through the asset's own surfaces, which consult no per-field gate.
	// Only a gate this request SETS is refused; clearing one, or an
	// unrelated edit, stays legal (a gate that predates the rule is the
	// boot check's case, CheckMirroredFieldGates).
	if in.ReadCapability != nil {
		if msg := validateReadCapabilityConfig(cur, *in.ReadCapability); msg != "" {
			return openapi.UpdateField400JSONResponse{
				BadRequestJSONResponse: openapi.BadRequestJSONResponse{Error: msg},
			}, nil
		}
	}
	if in.Status != nil {
		s := string(*in.Status)
		params.Status = &s
	}
	if in.Options != nil {
		b, err := json.Marshal(*in.Options)
		if err != nil {
			return nil, err
		}
		b, err = NormalizeOptionsDoc(b)
		if err != nil {
			return openapi.UpdateField400JSONResponse{
				BadRequestJSONResponse: openapi.BadRequestJSONResponse{Error: err.Error()},
			}, nil
		}
		params.Options = b
	}
	// A default is validated against the options document this request
	// LANDS ON, not the one already stored: an operator retiring a term
	// and moving the default off it in one PATCH must succeed, and one
	// retiring the term the default still names must fail. Reading
	// params.Options first (falling back to the stored document when the
	// request does not touch options) is what makes both true.
	// The edit tab is the one participation flag whose "unset" is not a
	// value COALESCE can carry, so it gets the same explicit clear the
	// upload default has (#1173, ADR 0092 §3). The blank check is here
	// rather than only in the CHECK constraint so an operator who
	// submits a form with the tab box emptied gets a sentence instead
	// of a 500 — and because "" is precisely the state that would make
	// "no tab" ambiguous if it were stored.
	if in.ClearEditTab != nil && *in.ClearEditTab {
		if in.EditTab != nil {
			return openapi.UpdateField400JSONResponse{
				BadRequestJSONResponse: openapi.BadRequestJSONResponse{
					Error: "send either edit_tab or clear_edit_tab, not both",
				},
			}, nil
		}
		params.ClearEditTab = true
	} else if in.EditTab != nil {
		tab := strings.TrimSpace(*in.EditTab)
		if tab == "" {
			return openapi.UpdateField400JSONResponse{
				BadRequestJSONResponse: openapi.BadRequestJSONResponse{
					Error: "edit_tab cannot be blank; send clear_edit_tab to unassign it",
				},
			}, nil
		}
		params.EditTab = &tab
	}

	// `read_only` and `regexp_filter` (#1173, migration 00064). Both are
	// checked against `cur` rather than against the request, and that is
	// exact rather than approximate: `mirrors_column` and `type` are the
	// only two properties either rule consults, and neither is writable
	// through this schema — which columns are mirrorable is a CHECK
	// constraint, and a field's type is fixed at creation. So the state
	// this request LANDS ON is the stored state, and there is no
	// same-PATCH escape of the kind the card/capability check above has
	// to reason about.
	if in.ReadOnly != nil {
		if msg := validateReadOnlyConfig(cur, *in.ReadOnly); msg != "" {
			return openapi.UpdateField400JSONResponse{
				BadRequestJSONResponse: openapi.BadRequestJSONResponse{Error: msg},
			}, nil
		}
		params.ReadOnly = in.ReadOnly
	}

	// The clear companion, third of its kind after `clear_default` and
	// `clear_edit_tab`, and for the same reason: NULL is "no constraint"
	// AND "leave it alone", so removal has to be said out loud.
	//
	// ⚠️ ONE DELIBERATE DIVERGENCE from the `edit_tab` arm above, which
	// TRIMS before its blank check. A pattern is not a label: leading and
	// trailing whitespace is meaningful inside one, and under the
	// whole-value semantics compileFieldPattern applies, `\A(?:   )\z`
	// legitimately matches exactly three spaces. Only the GENUINELY EMPTY
	// string is refused; a whitespace-only pattern is a valid
	// configuration and is stored verbatim.
	if in.ClearRegexpFilter != nil && *in.ClearRegexpFilter {
		if in.RegexpFilter != nil {
			return openapi.UpdateField400JSONResponse{
				BadRequestJSONResponse: openapi.BadRequestJSONResponse{
					Error: "send either regexp_filter or clear_regexp_filter, not both",
				},
			}, nil
		}
		// Deliberately unguarded by the mirrored and unsupported-type
		// rules below. Those restrict a CONFIGURED pattern; clearing one
		// is legal on every field, so a setting can always be taken back
		// off even where it could never have been put on.
		params.ClearRegexpFilter = true
	} else if in.RegexpFilter != nil {
		if *in.RegexpFilter == "" {
			return openapi.UpdateField400JSONResponse{
				BadRequestJSONResponse: openapi.BadRequestJSONResponse{
					Error: "regexp_filter cannot be blank; send clear_regexp_filter to remove it",
				},
			}, nil
		}
		if msg := validateRegexpFilterConfig(cur, *in.RegexpFilter); msg != "" {
			return openapi.UpdateField400JSONResponse{
				BadRequestJSONResponse: openapi.BadRequestJSONResponse{Error: msg},
			}, nil
		}
		params.RegexpFilter = in.RegexpFilter
	}

	// `display_condition` (#1173, #1119, migration 00065, ADR 0099). The
	// FOURTH column needing an explicit clear, after `default_value`,
	// `edit_tab` and `regexp_filter`, and for the identical reason: NULL
	// is "always offered" AND "leave it alone", so removal has to be said
	// out loud. Unlike `regexp_filter` there is not even an empty-value
	// spelling to fall back on, because 00065's CHECK refuses `[]`.
	//
	// Only the SHAPE is decided here. The graph rules — cycles, N-way
	// applicability, controller status — need a consistent read of the
	// whole subject-kind graph, so they run below, inside the transaction
	// that holds the advisory lock. Validating them here would be
	// validating against a graph that can move before the write lands,
	// which is the exact defect ADR 0099 §8 exists to close.
	var proposedCondition []string
	if in.ClearDisplayCondition != nil && *in.ClearDisplayCondition {
		if in.DisplayCondition != nil {
			return openapi.UpdateField400JSONResponse{
				BadRequestJSONResponse: openapi.BadRequestJSONResponse{
					Error: "send either display_condition or clear_display_condition, not both",
				},
			}, nil
		}
		// Deliberately unguarded by the refusal list, the way
		// `clear_regexp_filter` is: those rules restrict a CONFIGURED
		// condition, and taking one back off is legal on every field, so a
		// setting can always be removed even where it could no longer be
		// applied.
		params.ClearDisplayCondition = true
	} else if in.DisplayCondition != nil {
		cond := *in.DisplayCondition
		// The empty array is refused HERE with a sentence rather than
		// left to the CHECK's 500, and it is refused rather than treated
		// as a clear: "[]" and "remove the condition" being the same
		// request is exactly the second spelling of unset that 00065 was
		// written to prevent.
		if len(cond) == 0 {
			return openapi.UpdateField400JSONResponse{
				BadRequestJSONResponse: openapi.BadRequestJSONResponse{
					Error: "display_condition cannot be empty; send clear_display_condition to remove it",
				},
			}, nil
		}
		for _, entry := range cond {
			if strings.TrimSpace(entry) == "" {
				return openapi.UpdateField400JSONResponse{
					BadRequestJSONResponse: openapi.BadRequestJSONResponse{
						Error: "display_condition cannot contain a blank term",
					},
				}, nil
			}
		}
		b, err := json.Marshal(cond)
		if err != nil {
			return nil, err
		}
		params.DisplayCondition = b
		proposedCondition = cond
	}

	if in.ClearDefault != nil && *in.ClearDefault {
		if in.DefaultValue != nil {
			return openapi.UpdateField400JSONResponse{
				BadRequestJSONResponse: openapi.BadRequestJSONResponse{
					Error: "send either default_value or clear_default, not both",
				},
			}, nil
		}
		params.ClearDefault = true
	} else if in.DefaultValue != nil {
		if cur.SubjectKind != string(SubjectAsset) {
			return openapi.UpdateField400JSONResponse{
				BadRequestJSONResponse: openapi.BadRequestJSONResponse{
					Error: "upload defaults apply to asset fields only; this field describes a collection",
				},
			}, nil
		}
		opts := cur.Options
		if params.Options != nil {
			opts = params.Options
		}
		b, err := encodeFieldDefault(cur.Type, opts, in.DefaultValue)
		if err != nil {
			return openapi.UpdateField400JSONResponse{
				BadRequestJSONResponse: openapi.BadRequestJSONResponse{Error: err.Error()},
			}, nil
		}
		params.DefaultValue = b
	}

	// ⛔ THE WRITE IS TRANSACTIONAL, AND WHEN display_condition IS IN PLAY
	// THE GRAPH INVARIANT IS CHECKED INSIDE THE SAME TRANSACTION UNDER AN
	// ADVISORY LOCK (ADR 0099 §8).
	//
	// A condition names OTHER definitions, so the conditions of one
	// subject kind form a directed graph, and "that graph is acyclic" is
	// not a property of any single row: `A -> B` and `B -> A` are each
	// individually a valid row, which is why no CHECK, no UNIQUE index and
	// no per-row trigger can express it.
	//
	// So without the lock the cycle check is theatre in exactly the case
	// it exists for. Two operators, one writing `A -> B` and one writing
	// `B -> A`, each read a graph in which the other's edge is not yet
	// visible. Both validate. Both commit. The graph now holds a 2-cycle
	// that neither write could have created on its own.
	//
	// The lock is taken ONLY when this request touches display_condition,
	// so ordinary field edits never queue behind a graph walk.
	row, resp, err := h.writeFieldUpdate(ctx, cur, params, proposedCondition,
		in.DisplayCondition != nil || (in.ClearDisplayCondition != nil && *in.ClearDisplayCondition))
	if err != nil {
		return nil, err
	}
	if resp != nil {
		return resp, nil
	}
	h.invalidateField(ctx, row.ID)

	// #1016 — `searchable` decides whether a field's values are folded
	// into `assets.search_text`, and `status` is the other half of the
	// same condition inside rebuild_asset_search_text(). Both are read
	// only when that function RUNS, and it runs from a trigger on
	// asset_field_value — never from a write to field_definition.
	//
	// So before this, unticking `searchable` changed the rule and left
	// every already-indexed value answering text queries until something
	// happened to touch each asset. The flag was implemented and the
	// operator's action still did not do what it says. Re-deriving the
	// affected documents here is what closes the gap between the two.
	//
	// Synchronous and after the commit. On a field with a great many
	// values this is the slowest thing an admin edit can do — but a
	// background job would return 200 to an operator whose search still
	// includes the field, which is the same lie in a new place. If it
	// ever needs to move, it moves with a progress surface, not
	// silently.
	if searchParticipationChanged(cur, row) {
		if err := q.RebuildAssetSearchTextForField(ctx, row.ID); err != nil {
			// Logged, not fatal: the definition change is committed and
			// correct, and failing the request would tell the operator
			// their edit did not land when it did. The stale documents
			// self-heal on the next write to each value.
			if h.Logger != nil {
				h.Logger.LogAttrs(ctx, slog.LevelError, "metadata.search_text.rebuild.error",
					slog.String("field", row.Code),
					slog.String("err", err.Error()),
				)
			}
		}
	}
	return openapi.UpdateField200JSONResponse(fieldDefToAPI(row)), nil
}

// displayConditionLockSpace is the first key of the transaction-scoped
// advisory lock that guards the display-condition graph.
//
// A constant rather than a hash, and the issue number rather than an
// arbitrary integer, so `pg_locks.classid` is legible to a person
// debugging a wait: 1173 is #1173, the issue this arc belongs to. The
// second key names the subject kind (see [displayConditionSubjectKey]),
// so the asset graph and the collection graph do not serialise against
// each other.
const displayConditionLockSpace int32 = 1173

// displayConditionSubjectKey maps a subject kind to the advisory lock's
// second key.
//
// Explicit small integers rather than a hash of the string. `hashtext`
// is not a documented-stable function, and a hash collision between two
// subject kinds would silently serialise two independent graphs against
// each other, which is a performance bug nobody would ever trace back to
// here. An unknown kind falls into its own key rather than sharing one,
// so adding a third subject kind cannot accidentally reuse the asset
// graph's lock.
func displayConditionSubjectKey(subjectKind string) int32 {
	switch SubjectKind(subjectKind) {
	case SubjectAsset:
		return 1
	case SubjectCollection:
		return 2
	}
	return 0
}

// writeFieldUpdate performs the UPDATE, and, when the request touches
// `display_condition`, performs it inside a transaction that holds the
// subject-kind advisory lock and has validated the graph under it.
//
// Returns (row, nil, nil) on success, (zero, response, nil) for an
// operator-facing refusal, and (zero, nil, err) for a real failure.
//
// ⛔ ONE PATH, ALWAYS TRANSACTIONAL. The lock is conditional; the
// transaction is not. A second, non-transactional branch for the ordinary
// case would be a second place the update statement is called from, and
// the two would drift the first time a column was added to one of them.
//
// ⚠️ THE GRAPH IS RE-READ INSIDE THE LOCK, and the dependent's own node
// is taken from that read rather than from the `cur` loaded earlier.
// Validating against a snapshot taken before the lock is exactly the gap
// the lock exists to close, and reusing `cur` would quietly reintroduce
// it while looking like an optimisation.
//
// The non-graph rules (read_only, regexp_filter, the card/capability
// gate) deliberately stay on the outer `cur`. ADR 0099 §8 scopes this
// invariant to the GRAPH and nothing more: `applies_to`, `status` and
// `type` drifting under a stored condition is later drift, handled at
// runtime by failing open.
func (h *Handler) writeFieldUpdate(
	ctx context.Context,
	cur FieldDefinition,
	params UpdateFieldDefinitionParams,
	proposedCondition []string,
	touchesCondition bool,
) (FieldDefinition, openapi.UpdateFieldResponseObject, error) {
	tx, err := h.Pool.Begin(ctx)
	if err != nil {
		return FieldDefinition{}, nil, fmt.Errorf("metadata: update begin: %w", err)
	}
	// Rollback is the safe default and the early returns below rely on
	// it. A commit later makes this a no-op.
	defer func() { _ = tx.Rollback(ctx) }()
	qtx := New(tx)

	if touchesCondition {
		if err := qtx.LockFieldDisplayConditionGraph(ctx, LockFieldDisplayConditionGraphParams{
			LockSpace:  displayConditionLockSpace,
			SubjectKey: displayConditionSubjectKey(cur.SubjectKind),
		}); err != nil {
			return FieldDefinition{}, nil, fmt.Errorf("metadata: display condition lock: %w", err)
		}
		// Only a SET needs the graph. A CLEAR removes edges and can never
		// create a cycle or empty an intersection, so it is accepted
		// unconditionally — but it still takes the lock above, because a
		// clear racing a set is what would otherwise let the set validate
		// against edges the clear is about to remove.
		if len(proposedCondition) > 0 {
			graph, err := h.conditionGraph(ctx, qtx)
			if err != nil {
				return FieldDefinition{}, nil, err
			}
			dependent, ok := graph[cur.Code]
			if !ok {
				// The row vanished between the outer load and the lock.
				return FieldDefinition{}, openapi.UpdateField404JSONResponse{
					NotFoundJSONResponse: openapi.NotFoundJSONResponse{Error: "field not found"},
				}, nil
			}
			if msg := validateDisplayConditionConfig(dependent, proposedCondition, graph); msg != "" {
				return FieldDefinition{}, openapi.UpdateField400JSONResponse{
					BadRequestJSONResponse: openapi.BadRequestJSONResponse{Error: msg},
				}, nil
			}
		}
	}

	row, err := qtx.UpdateFieldDefinition(ctx, params)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return FieldDefinition{}, openapi.UpdateField404JSONResponse{
				NotFoundJSONResponse: openapi.NotFoundJSONResponse{Error: "field not found"},
			}, nil
		}
		return FieldDefinition{}, nil, fmt.Errorf("metadata: update: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return FieldDefinition{}, nil, fmt.Errorf("metadata: update commit: %w", err)
	}
	return row, nil, nil
}

// conditionGraph reads every definition and reduces it to what the
// validator needs.
//
// BOTH SUBJECT KINDS, so a term naming a field of the other kind earns
// the refusal an operator can act on ("that field describes a
// collection") rather than a false one ("this server does not have it").
// The two kinds' graphs are still disjoint, because a cross-kind edge is
// refused, which is why the advisory lock stays per subject kind.
//
// ARCHIVED ROWS ARE INCLUDED. They never appear on a composition surface,
// but an archived DEPENDENT keeps its stored configuration (ADR 0099 §7),
// so its edges still exist and a cycle through it is still a cycle. The
// archived rule is about the CONTROLLER side and is applied per term
// inside the validator.
func (h *Handler) conditionGraph(ctx context.Context, q *Queries) (map[string]conditionGraphNode, error) {
	rows, err := q.ListFieldDefinitionsForConditionGraph(ctx)
	if err != nil {
		return nil, fmt.Errorf("metadata: condition graph: %w", err)
	}
	out := make(map[string]conditionGraphNode, len(rows))
	for _, r := range rows {
		// A row whose stored condition cannot be decoded contributes NO
		// edges rather than failing the request. 00065's CHECK means that
		// is a corrupted row, and refusing every later configuration
		// change on the subject kind because one row is bad would make an
		// unrelated operator unable to work.
		cond, _ := DecodeDisplayCondition(r.DisplayCondition)
		out[r.Code] = conditionGraphNode{
			Code:          r.Code,
			Type:          r.Type,
			Status:        r.Status,
			subject:       r.SubjectKind,
			AppliesTo:     r.AppliesTo,
			MirrorsColumn: r.MirrorsColumn,
			Condition:     cond,
		}
	}
	return out, nil
}

// searchParticipationChanged reports whether this update changed
// something rebuild_asset_search_text() consults.
//
// The two conjuncts of its WHERE clause, and nothing else. Deliberately
// not "did anything change" — a relabel or a display_order bump would
// then rewrite a tsvector for every asset holding the field, which is
// an expensive no-op.
func searchParticipationChanged(before, after FieldDefinition) bool {
	return before.Searchable != after.Searchable ||
		(before.Status == "active") != (after.Status == "active")
}

// ---------------------------------------------------------------------------
// SetFieldExtraction
// ---------------------------------------------------------------------------

// SetFieldExtraction wires (or unwires) the metadata-extraction
// pipeline against one field definition. Phase 1.18.A-2 follow-up B.
//
// source == "" clears extraction; mode is normalised to
// "skip_if_set" when empty so the DB constraint + the Applier's
// fall-through default stay aligned.
//
// On success: invalidates the field-by-id cache (so the next
// GetField reflects the new wiring) AND emits on the
// metadata.extraction_config domain so the asset/metadata
// extraction package's cache rebuilds on the next job.
func (h *Handler) SetFieldExtraction(
	ctx context.Context,
	req openapi.SetFieldExtractionRequestObject,
) (openapi.SetFieldExtractionResponseObject, error) {
	id := auth.IdentityFromContext(ctx)
	if id == nil {
		return openapi.SetFieldExtraction401JSONResponse{
			UnauthorizedJSONResponse: openapi.UnauthorizedJSONResponse{Error: "authentication required"},
		}, nil
	}
	if !canAdminFields(id) {
		return openapi.SetFieldExtraction403JSONResponse{
			ForbiddenJSONResponse: openapi.ForbiddenJSONResponse{Error: "field admin capability required"},
		}, nil
	}
	if req.Body == nil {
		return openapi.SetFieldExtraction400JSONResponse{
			BadRequestJSONResponse: openapi.BadRequestJSONResponse{Error: "missing body"},
		}, nil
	}
	source := strings.TrimSpace(req.Body.Source)
	mode := ""
	if req.Body.Mode != nil {
		mode = strings.TrimSpace(string(*req.Body.Mode))
	}
	// DB CHECK requires extraction_mode IN the four-value enum even
	// when source is empty (unwired). Normalise empty to skip_if_set
	// so the row's default stays valid through clear/re-wire cycles.
	if mode == "" {
		mode = "skip_if_set"
	}
	if !validExtractionMode(mode) {
		return openapi.SetFieldExtraction400JSONResponse{
			BadRequestJSONResponse: openapi.BadRequestJSONResponse{Error: "mode must be one of skip_if_set, replace, append, prepend"},
		}, nil
	}
	pgID := pgtype.UUID{Bytes: uuid.UUID(req.Id), Valid: true}
	q := New(h.Pool)
	if _, err := q.GetFieldDefinitionByID(ctx, pgID); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return openapi.SetFieldExtraction404JSONResponse{
				NotFoundJSONResponse: openapi.NotFoundJSONResponse{Error: "field not found"},
			}, nil
		}
		return nil, err
	}
	row, err := q.SetFieldExtractionConfig(ctx, SetFieldExtractionConfigParams{
		ID:               pgID,
		ExtractionSource: source,
		ExtractionMode:   mode,
		UpdatedByUserRef: &id.UserRef,
	})
	if err != nil {
		return nil, fmt.Errorf("metadata: set extraction: %w", err)
	}
	h.invalidateField(ctx, row.ID)
	if h.registry != nil {
		// Best-effort: peers (and our own LISTEN goroutine) drop
		// the cached extraction-config list so the next extract
		// job rebuilds.
		if err := h.registry.Emit(ctx, "metadata.extraction_config", "all"); err != nil && h.Logger != nil {
			h.Logger.LogAttrs(ctx, slog.LevelWarn,
				"metadata.cache.extraction_config.emit_error",
				slog.String("err", err.Error()),
			)
		}
	}
	return openapi.SetFieldExtraction200JSONResponse(fieldDefToAPI(row)), nil
}

func validExtractionMode(m string) bool {
	switch m {
	case "skip_if_set", "replace", "append", "prepend":
		return true
	}
	return false
}

// apiExtractionMode converts the DB string into the typed openapi
// pointer-enum. Empty string maps to a non-nil pointer with the
// empty value so the JSON shape is stable across "explicitly off"
// and "default unset".
func apiExtractionMode(s string) *openapi.FieldDefinitionExtractionMode {
	v := openapi.FieldDefinitionExtractionMode(s)
	return &v
}

// ---------------------------------------------------------------------------
// ArchiveField
// ---------------------------------------------------------------------------

func (h *Handler) ArchiveField(
	ctx context.Context,
	req openapi.ArchiveFieldRequestObject,
) (openapi.ArchiveFieldResponseObject, error) {
	id := auth.IdentityFromContext(ctx)
	if id == nil {
		return openapi.ArchiveField401JSONResponse{
			UnauthorizedJSONResponse: openapi.UnauthorizedJSONResponse{Error: "authentication required"},
		}, nil
	}
	if !canAdminFields(id) {
		return openapi.ArchiveField403JSONResponse{
			ForbiddenJSONResponse: openapi.ForbiddenJSONResponse{Error: "field admin capability required"},
		}, nil
	}
	q := New(h.Pool)
	pgID := pgtype.UUID{Bytes: uuid.UUID(req.Id), Valid: true}
	prev, err := q.GetFieldDefinitionByID(ctx, pgID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return openapi.ArchiveField404JSONResponse{
				NotFoundJSONResponse: openapi.NotFoundJSONResponse{Error: "field not found"},
			}, nil
		}
		return nil, err
	}
	if err := q.ArchiveFieldDefinition(ctx, ArchiveFieldDefinitionParams{
		ID:               pgID,
		UpdatedByUserRef: &id.UserRef,
	}); err != nil {
		return nil, fmt.Errorf("metadata: archive: %w", err)
	}
	h.invalidateField(ctx, pgID)
	// Archiving takes the field out of rebuild_asset_search_text()'s
	// `status = 'active'` conjunct, so its values must stop answering
	// text queries — the same gap PATCH closes for `searchable`, on the
	// other half of the same WHERE. See searchParticipationChanged.
	if prev.Status == "active" {
		if err := q.RebuildAssetSearchTextForField(ctx, pgID); err != nil && h.Logger != nil {
			h.Logger.LogAttrs(ctx, slog.LevelError, "metadata.search_text.rebuild.error",
				slog.String("field", prev.Code),
				slog.String("err", err.Error()),
			)
		}
	}
	return openapi.ArchiveField204Response{}, nil
}

// ---------------------------------------------------------------------------
// GetAssetFields
// ---------------------------------------------------------------------------

func (h *Handler) GetAssetFields(
	ctx context.Context,
	req openapi.GetAssetFieldsRequestObject,
) (openapi.GetAssetFieldsResponseObject, error) {
	id := auth.IdentityFromContext(ctx)
	if id == nil {
		return openapi.GetAssetFields401JSONResponse{
			UnauthorizedJSONResponse: openapi.UnauthorizedJSONResponse{Error: "authentication required"},
		}, nil
	}
	// THE ASSET FIRST (#1577). Before any value is listed, the caller
	// must be able to open this asset: visibility.AdmitAssetFields runs
	// the EntityAsset row predicate and visibility.FieldsReadable, the
	// rule GET /assets/{id} withholds by, with the caller's global
	// capabilities and resolved team-scoped assets.admin set. Without it,
	// a signed-in stranger read a restricted asset's mirrored title and
	// description and every ungated value here, while GET /assets/{id}
	// withheld them. Missing, soft-deleted and unopenable assets answer
	// one uniform 404, so the answer does not confirm which.
	caller := visibility.NewCaller(&id.UserRef)
	can := func(code string) bool { return id.Can(code) }
	_, admitted, err := visibility.AdmitAssetFields(ctx, h.Pool, caller, can,
		visibility.ResolveAssetMutationCaps(can, id.ScopedTeams(visibility.AssetsAdmin)), uuid.UUID(req.Id))
	if err != nil {
		return nil, fmt.Errorf("metadata: asset admission: %w", err)
	}
	if !admitted {
		return openapi.GetAssetFields404JSONResponse{
			NotFoundJSONResponse: openapi.NotFoundJSONResponse{Error: "asset not found"},
		}, nil
	}
	q := New(h.Pool)
	pgAsset := pgtype.UUID{Bytes: uuid.UUID(req.Id), Valid: true}
	// The asset's team scope, for the per-field read gate below. Loaded
	// once for the whole response rather than per row: it is a property of
	// the SUBJECT, and one row per field of a lookup that cannot change
	// mid-response would be a query per field for one answer.
	team, err := h.assetTeamForFields(ctx, pgAsset)
	if err != nil {
		return nil, err
	}
	rows, err := q.ListAssetFieldValues(ctx, pgAsset)
	if err != nil {
		return nil, fmt.Errorf("metadata: list values: %w", err)
	}
	// A MIRRORED field (#822) has no row in asset_field_value and never
	// will — migration 00044's guard trigger refuses it one — so its value
	// is projected from the column it declares and merged into the same
	// order. Without this half, a client that wrote `title` through the
	// field API would read nothing back, which is worse than the
	// divergence this arc removed.
	mirrored, err := q.ListAssetMirroredValues(ctx, pgAsset)
	if err != nil {
		return nil, fmt.Errorf("metadata: list mirrored values: %w", err)
	}
	merged := mergeFieldValues(rows, mirrored)
	out := make([]openapi.AssetFieldValue, 0, len(merged))
	for _, e := range merged {
		var api openapi.AssetFieldValue
		if e.stored != nil {
			api = listAssetValueRowToAPI(*e.stored)
		} else {
			api = mirroredValueToAPI(*e.mirrored)
		}
		// THE PER-FIELD READ GATE (#1173, ADR 0099 §5).
		//
		// This endpoint had NONE until now. Its only check was the 401
		// above, so any authenticated caller received the values of every
		// field on the asset including ones carrying a `read_capability`
		// they did not hold — and #1119's conditional visibility would
		// have turned that into an ORACLE, since a dependent's visibility
		// is observable and the condition is stored.
		//
		// A narrowing, and a deliberate one. Two of the three frontend
		// consumers wanted it already: the asset edit page was drawing
		// controls for values the caller could not read, and the post
		// detail host was displaying them.
		//
		// The row is DROPPED rather than blanked, which matches the
		// collection twin's shape, and it means "withheld" and "never
		// set" look the same here. That is correct for a VALUE read and
		// is why the field-composition endpoint exists beside it: a
		// caller that needs to tell those apart asks something that
		// carries no values at all.
		//
		// Applied to the mirrored branch too. `title` and `description`
		// carry no read capability today, so the gate is a no-op on them
		// in practice, but exempting a branch from a security filter
		// because of what the data happens to look like is how the
		// exemption outlives the reason for it.
		if !canReadField(ctx, h, api.FieldId, id, team) {
			continue
		}
		out = append(out, api)
	}
	return openapi.GetAssetFields200JSONResponse(out), nil
}

// ---------------------------------------------------------------------------
// SetAssetFieldValue
// ---------------------------------------------------------------------------

func (h *Handler) SetAssetFieldValue(
	ctx context.Context,
	req openapi.SetAssetFieldValueRequestObject,
) (openapi.SetAssetFieldValueResponseObject, error) {
	id := auth.IdentityFromContext(ctx)
	if id == nil {
		return openapi.SetAssetFieldValue401JSONResponse{
			UnauthorizedJSONResponse: openapi.UnauthorizedJSONResponse{Error: "authentication required"},
		}, nil
	}
	if req.Body == nil {
		return openapi.SetAssetFieldValue400JSONResponse{
			BadRequestJSONResponse: openapi.BadRequestJSONResponse{Error: "missing body"},
		}, nil
	}

	pgAsset := pgtype.UUID{Bytes: uuid.UUID(req.Id), Valid: true}
	pgField := pgtype.UUID{Bytes: uuid.UUID(req.FieldId), Valid: true}

	// Load the field definition so we can validate the incoming value
	// shape matches the declared type. The cached read avoids
	// hitting the DB for the same field on every asset edit.
	fieldRow, err := h.getFieldByIDCached(ctx, pgField)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return openapi.SetAssetFieldValue404JSONResponse{
				NotFoundJSONResponse: openapi.NotFoundJSONResponse{Error: "field not found"},
			}, nil
		}
		return nil, err
	}
	if fieldRow.Status == "archived" {
		return openapi.SetAssetFieldValue400JSONResponse{
			BadRequestJSONResponse: openapi.BadRequestJSONResponse{Error: "field is archived; values cannot be set"},
		}, nil
	}
	if fieldRow.WriteCapability != nil && *fieldRow.WriteCapability != "" {
		if !id.Can(*fieldRow.WriteCapability) {
			return openapi.SetAssetFieldValue403JSONResponse{
				ForbiddenJSONResponse: openapi.ForbiddenJSONResponse{Error: "missing capability for this field: " + *fieldRow.WriteCapability},
			}, nil
		}
	}

	// READ-ONLY (#1173). Reaching this line means an identity exists, so
	// this is a human write by construction: the system writers
	// (ApplyAssetDefaults, the extraction adapter, mirrorFill) are
	// separate functions that never enter this handler, which is why the
	// exemption needs no flag and cannot be claimed by a caller.
	//
	// It refuses even where the field holds no value yet, and that is the
	// asset side's whole story: `POST /assets` writes no field-value rows
	// at all (AssetCreate.metadata is a free-form document on the asset
	// row), so there is no human first-write seam here to leave open. The
	// collection side has one and treats it differently.
	//
	// 422 rather than 403: no capability grants this and no grant would
	// lift it, so answering with a permission code would send an operator
	// hunting for a role that does not exist.
	if msg := readOnlyRefusal(fieldRow, "set"); msg != "" {
		code := fieldRow.Code
		return openapi.SetAssetFieldValue422JSONResponse{
			FieldValueUnprocessableJSONResponse: openapi.FieldValueUnprocessableJSONResponse{
				Error:  msg,
				Reason: openapi.FieldReadOnly,
				Field:  &code,
			},
		}, nil
	}

	upsert, valErr := buildUpsertParams(pgAsset, pgField, fieldRow.Type, req.Body, &id.UserRef)
	if valErr != nil {
		return openapi.SetAssetFieldValue400JSONResponse{
			BadRequestJSONResponse: openapi.BadRequestJSONResponse{Error: valErr.Error()},
		}, nil
	}

	// INPUT PATTERN (#1173), against `upsert.ValueText` rather than
	// against `req.Body.ValueText`. For `text` and `longtext` those are
	// the same string — neither writer transforms them — and matching the
	// value that will be STORED is what stops the rule and the row
	// disagreeing if that ever stops being true. Types that do not honour
	// a pattern fall through inside patternRefusal.
	if msg := patternRefusal(fieldRow, upsert.ValueText); msg != "" {
		code := fieldRow.Code
		return openapi.SetAssetFieldValue422JSONResponse{
			FieldValueUnprocessableJSONResponse: openapi.FieldValueUnprocessableJSONResponse{
				Error:  msg,
				Reason: openapi.PatternMismatch,
				Field:  &code,
			},
		}, nil
	}

	// PER-FIELD CONCURRENCY (#1119). Resolved before the mirrored
	// branch so a guard aimed at a mirrored field is refused rather than
	// silently ignored.
	guard, guardErr := resolveWriteGuard(req.Body.IfUnchangedSince, req.Body.IfAbsent)
	if guardErr != nil {
		return openapi.SetAssetFieldValue400JSONResponse{
			BadRequestJSONResponse: openapi.BadRequestJSONResponse{Error: guardErr.Error()},
		}, nil
	}

	// MIRRORED fields (#822) branch here, after validation and after the
	// field's own write_capability, and before anything touches
	// asset_field_value. The two gates COMPOSE: a field that declares a
	// write_capability still demands it, and the column's own mutation
	// rule is checked on top. Reaching the upsert below with a mirrored
	// field is not a bug that writes a divergent copy — migration 00044's
	// trigger refuses the row — it is a 500. This branch is what turns
	// that impossibility into a working write.
	if col, ok := MirrorColumnOf(fieldRow); ok {
		if guard.engaged() {
			return openapi.SetAssetFieldValue400JSONResponse{
				BadRequestJSONResponse: openapi.BadRequestJSONResponse{Error: mirroredGuardRefusal(fieldRow.Code, col)},
			}, nil
		}
		return h.setMirroredFieldValue(ctx, id, pgAsset, fieldRow, col, upsert)
	}

	// REQUIRED (#1389), R1's Set half. Below the mirrored branch, so the
	// mirrored helper keeps its own `required` refusal byte-identical —
	// that one is the asset plane's rule (UpdateAsset refuses an empty
	// title) and is not this one.
	//
	// Checked against `upsert`, the shape that will be STORED, so the
	// rule and the row cannot disagree — the same reason patternRefusal
	// above reads upsert.ValueText rather than the request member. For
	// `rich_text` that matters twice over: the sanitiser has already run
	// by this point, and the sanitised form is what the emptiness
	// predicate is defined against.
	if msg := requiredSetRefusal(fieldRow, assetUpsertValue(upsert)); msg != "" {
		code := fieldRow.Code
		return openapi.SetAssetFieldValue422JSONResponse{
			FieldValueUnprocessableJSONResponse: openapi.FieldValueUnprocessableJSONResponse{
				Error:  msg,
				Reason: openapi.FieldRequired,
				Field:  &code,
			},
		}, nil
	}

	tx, err := h.Pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return nil, fmt.Errorf("metadata: begin tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	qTx := New(tx)

	// Snapshot the old value (if any) for the history entry.
	prev, err := qTx.GetAssetFieldValue(ctx, GetAssetFieldValueParams{
		AssetID: pgAsset,
		FieldID: pgField,
	})
	hadOld := err == nil
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return nil, fmt.Errorf("metadata: load previous: %w", err)
	}

	// Controlled-vocabulary gate (#824), plus the accept-and-create
	// branch an open vocabulary takes (#830). Deliberately AFTER the
	// snapshot rather than beside buildUpsertParams: the lifecycle half
	// of the rule needs to know what the asset already holds, and prev
	// is that, already loaded for the history entry. No extra query.
	//
	// openOrCheckVocabulary is shared with SetCollectionFieldValue —
	// see its doc for why the rule may not be written twice.
	var held []string
	if hadOld {
		held = vocabularySlugs(fieldRow.Type, prev.ValueText, prev.ValueOptions)
	}
	vocab, rej, err := openOrCheckVocabulary(ctx, qTx, fieldRow,
		vocabularySlugs(fieldRow.Type, upsert.ValueText, upsert.ValueOptions), held,
		canExtendVocabulary(id))
	if err != nil {
		return nil, err
	}
	if rej != nil {
		return openapi.SetAssetFieldValue422JSONResponse{
			FieldValueUnprocessableJSONResponse: rejectionBody(fieldRow.Code, rej),
		}, nil
	}
	// The row stores the CANONICAL slug, never the text a client sent.
	// buildUpsertParams ran before the gate — it has to, the gate reads
	// what it built — so the normalised slugs go back into it here.
	// Skipping this is how "Sunset" ends up in value_options next to
	// the `sunset` term it was supposed to become.
	switch fieldRow.Type {
	case "multi_select":
		upsert.ValueOptions = vocab.Slugs
	case "select", "tree":
		// The single-slug types store in value_text, and they can move
		// too now that an alias or a merge tombstone redirects on a
		// CLOSED vocabulary. Writing only the multi_select column was
		// correct while minting was the only thing that changed a slug
		// — minting is multi_select-only — and became a silent hole the
		// moment curation applied to `select` and `tree`: the gate
		// would approve `gb` and the row would still store `uk`.
		if len(vocab.Slugs) == 1 {
			upsert.ValueText = &vocab.Slugs[0]
		}
	}

	// Reference-existence gate (#842). A `reference` value is a bare
	// asset UUID, and until now buildUpsertParams accepted any UUID —
	// so a PUT could point a value at an asset that never existed and
	// get a 200. Verify the target resolves BEFORE the upsert, on the
	// tx handle so the check and the write see one snapshot; a miss is
	// 422 dangling_reference.
	//
	// THE #839 INTERLOCK: this is a WRITE gate and nothing else. The
	// read path (GetReferencedAsset at the response-build below, and
	// ListAssetFieldValues' LEFT JOIN) deliberately TOLERATES a target
	// that has since been deleted, degrading to the bare id with no
	// disclosure. A value that was valid when written must keep reading
	// fine after its target is deleted — so the gate lives here, on the
	// way in, and never on the way out. Same GetReferencedAsset query
	// both sides, so "resolvable" means one thing.
	if fieldRow.Type == "reference" && upsert.ValueRef.Valid {
		if _, refErr := qTx.GetReferencedAsset(ctx, upsert.ValueRef); refErr != nil {
			if errors.Is(refErr, pgx.ErrNoRows) {
				field := fieldRow.Code
				return openapi.SetAssetFieldValue422JSONResponse{
					FieldValueUnprocessableJSONResponse: openapi.FieldValueUnprocessableJSONResponse{
						Error:  fmt.Sprintf("%s: referenced asset %s does not exist", fieldRow.Code, uuid.UUID(upsert.ValueRef.Bytes)),
						Reason: openapi.DanglingReference,
						Field:  &field,
					},
				}, nil
			}
			return nil, fmt.Errorf("metadata: verify reference target: %w", refErr)
		}
	}

	// THE WRITE. The guarded arms evaluate their precondition and
	// mutate in ONE statement, so a competing writer cannot fit between
	// the two — see the header on the guarded queries in queries.sql for
	// why a handler-side compare in front of the unconditional upsert
	// would not be equivalent at READ COMMITTED.
	//
	// A zero-row result IS the conflict. It is reported by rolling the
	// transaction back first and then reading the committed state, so
	// the body describes the world rather than this caller's abandoned
	// attempt, and so nothing this transaction did — a vocabulary term
	// it may have minted a few lines up — survives a refused write.
	var row AssetFieldValue
	switch guard.kind {
	case guardUnchangedSince:
		row, err = qTx.UpdateAssetFieldValueIfUnchanged(ctx, UpdateAssetFieldValueIfUnchangedParams{
			ValueText:        upsert.ValueText,
			ValueNum:         upsert.ValueNum,
			ValueDate:        upsert.ValueDate,
			ValueOptions:     upsert.ValueOptions,
			ValueRef:         upsert.ValueRef,
			SetBy:            upsert.SetBy,
			SetByUserRef:     upsert.SetByUserRef,
			AssetID:          pgAsset,
			FieldID:          pgField,
			IfUnchangedSince: guard.since,
		})
	case guardAbsent:
		row, err = qTx.InsertAssetFieldValueWhenAbsent(ctx, InsertAssetFieldValueWhenAbsentParams{
			AssetID:      pgAsset,
			FieldID:      pgField,
			ValueText:    upsert.ValueText,
			ValueNum:     upsert.ValueNum,
			ValueDate:    upsert.ValueDate,
			ValueOptions: upsert.ValueOptions,
			ValueRef:     upsert.ValueRef,
			SetBy:        upsert.SetBy,
			SetByUserRef: upsert.SetByUserRef,
		})
	default:
		row, err = qTx.UpsertAssetFieldValue(ctx, upsert)
	}
	if guard.engaged() && errors.Is(err, pgx.ErrNoRows) {
		_ = tx.Rollback(ctx)
		body, cErr := h.assetConflictBody(ctx, pgAsset, pgField, fieldRow)
		if cErr != nil {
			return nil, cErr
		}
		return openapi.SetAssetFieldValue409JSONResponse{
			AssetFieldValueConflictJSONResponse: openapi.AssetFieldValueConflictJSONResponse(body),
		}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("metadata: upsert: %w", err)
	}

	// Audit history.
	var oldJSON, newJSON []byte
	if hadOld {
		oldJSON, _ = valueRowToJSON(prev.ValueText, prev.ValueNum, prev.ValueDate, prev.ValueOptions, prev.ValueRef, fieldRow.Type)
	}
	newJSON, _ = valueRowToJSON(row.ValueText, row.ValueNum, row.ValueDate, row.ValueOptions, row.ValueRef, fieldRow.Type)
	if err := qTx.AppendAssetFieldValueHistory(ctx, AppendAssetFieldValueHistoryParams{
		AssetID:          pgAsset,
		FieldID:          pgField,
		OldValue:         oldJSON,
		NewValue:         newJSON,
		SetBy:            upsert.SetBy,
		ChangedByUserRef: &id.UserRef,
	}); err != nil {
		return nil, fmt.Errorf("metadata: append history: %w", err)
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("metadata: commit: %w", err)
	}

	// The vocabulary grew, so every cached copy of it is now wrong —
	// including the one the extraction pipeline holds. After the commit,
	// because a cache dropped before the write lands is a cache that
	// repopulates with the pre-write document.
	if len(vocab.Created) > 0 {
		h.InvalidateFieldVocabulary(ctx, pgField)
		if h.Logger != nil {
			h.Logger.LogAttrs(ctx, slog.LevelInfo, "metadata.vocabulary.terms_created",
				slog.String("field", fieldRow.Code),
				slog.Int("count", len(vocab.Created)),
				slog.String("terms", strings.Join(vocab.Created, ",")),
			)
		}
	}

	// Resolve the reference target for the response body, so this
	// endpoint's AssetFieldValue matches the list path's (see
	// buildAssetValue). One extra read, only for a reference field
	// that actually points somewhere, after the write has committed —
	// a failure here degrades to the bare id rather than failing a
	// write that already succeeded.
	var ref resolvedRef
	if fieldRow.Type == "reference" && row.ValueRef.Valid {
		if target, refErr := New(h.Pool).GetReferencedAsset(ctx, row.ValueRef); refErr == nil {
			ref = resolvedRef{ID: target.ID, Title: target.Title}
		} else if !errors.Is(refErr, pgx.ErrNoRows) {
			return nil, fmt.Errorf("metadata: resolve reference: %w", refErr)
		}
	}

	return openapi.SetAssetFieldValue200JSONResponse(
		buildAssetValue(row.FieldID, fieldRow.Code, fieldRow.Label, fieldRow.Type,
			row.ValueText, row.ValueNum, row.ValueDate, row.ValueOptions, row.ValueRef,
			// vocab.Options, not fieldRow.Options: on a write that
			// created a term, the row the handler loaded predates it,
			// and the response would resolve every term except the new
			// one. See vocabularyWrite.Options.
			row.SetBy, row.SetAt, row.SetByUserRef, vocab.Options, ref),
	), nil
}

// ---------------------------------------------------------------------------
// SetAssetFieldValue — the MIRRORED branch (#822)
// ---------------------------------------------------------------------------

// setMirroredFieldValue writes a mirrored field by writing the column it
// declares. There is no transaction here and nothing to make atomic: the
// whole write is ONE UPDATE of one row, which is exactly what "the field is
// a view onto the column" buys.
//
// No history row is appended, and that is a decision rather than an omission.
// A mirrored field can hold no asset_field_value_history row — the same guard
// trigger refuses those too — because a per-field audit trail that exists only
// when the value happened to be changed through THIS endpoint, and not when
// the same column was changed through `PATCH /assets/{id}`, is a trail that
// lies by omission. Auditing `assets` column changes is a real gap; it is the
// asset plane's gap, not something to half-build here.
func (h *Handler) setMirroredFieldValue(
	ctx context.Context,
	id *auth.Identity,
	pgAsset pgtype.UUID,
	fieldRow FieldDefinition,
	col string,
	upsert UpsertAssetFieldValueParams,
) (openapi.SetAssetFieldValueResponseObject, error) {
	// The mirrorable columns are text, and the CHECK constraint keeps them
	// that way, so a value that did not land in value_text names a type the
	// column cannot hold.
	if upsert.ValueText == nil {
		return openapi.SetAssetFieldValue400JSONResponse{
			BadRequestJSONResponse: openapi.BadRequestJSONResponse{
				Error: fmt.Sprintf("%s mirrors assets.%s and takes a text value", fieldRow.Code, col),
			},
		}, nil
	}
	value := *upsert.ValueText

	// `required` is the field definition's own rule, obtained rather than
	// restated. It is also what keeps the two planes agreeing: UpdateAsset
	// refuses an empty title, and a mirrored write that accepted one would
	// let the field plane put the row into a state the asset plane forbids.
	if fieldRow.Required && strings.TrimSpace(value) == "" {
		return openapi.SetAssetFieldValue400JSONResponse{
			BadRequestJSONResponse: openapi.BadRequestJSONResponse{
				Error: fieldRow.Code + " is required and cannot be empty",
			},
		}, nil
	}

	refusal, err := mirroredWriteRefusal(ctx, h.Pool, id, pgAsset)
	if errors.Is(err, ErrMirroredAssetGone) {
		return openapi.SetAssetFieldValue404JSONResponse{
			NotFoundJSONResponse: openapi.NotFoundJSONResponse{Error: "asset not found"},
		}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("metadata: mirrored write gate: %w", err)
	}
	if refusal != "" {
		return openapi.SetAssetFieldValue403JSONResponse{
			ForbiddenJSONResponse: openapi.ForbiddenJSONResponse{Error: refusal},
		}, nil
	}

	stored, at, err := mirrorWrite(ctx, h.Pool, pgAsset, col, value)
	if errors.Is(err, ErrMirroredAssetGone) {
		return openapi.SetAssetFieldValue404JSONResponse{
			NotFoundJSONResponse: openapi.NotFoundJSONResponse{Error: "asset not found"},
		}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("metadata: mirrored write: %w", err)
	}

	// `stored` is what the column now holds, read back out of the UPDATE's
	// RETURNING — not the string the caller sent. An echo would make this
	// response pass on a build where the write went nowhere.
	return openapi.SetAssetFieldValue200JSONResponse(
		buildAssetValue(fieldRow.ID, fieldRow.Code, fieldRow.Label, fieldRow.Type,
			&stored, nil, pgtype.Timestamptz{}, nil, pgtype.UUID{},
			SetByMirror, at, nil, fieldRow.Options, resolvedRef{}),
	), nil
}

// ---------------------------------------------------------------------------
// ClearAssetFieldValue
// ---------------------------------------------------------------------------

func (h *Handler) ClearAssetFieldValue(
	ctx context.Context,
	req openapi.ClearAssetFieldValueRequestObject,
) (openapi.ClearAssetFieldValueResponseObject, error) {
	id := auth.IdentityFromContext(ctx)
	if id == nil {
		return openapi.ClearAssetFieldValue401JSONResponse{
			UnauthorizedJSONResponse: openapi.UnauthorizedJSONResponse{Error: "authentication required"},
		}, nil
	}
	pgAsset := pgtype.UUID{Bytes: uuid.UUID(req.Id), Valid: true}
	pgField := pgtype.UUID{Bytes: uuid.UUID(req.FieldId), Valid: true}

	// The removal's concurrency guard (#1119) rides in the QUERY STRING,
	// because a DELETE carries no body. There is no `if_absent`
	// companion: "remove it only if it is not there" has nothing to
	// remove. Omitting it keeps the unguarded 204-either-way behaviour
	// that non-edit-surface callers depend on.
	guard, guardErr := resolveWriteGuard(req.Params.IfUnchangedSince, nil)
	if guardErr != nil {
		return openapi.ClearAssetFieldValue400JSONResponse{
			BadRequestJSONResponse: openapi.BadRequestJSONResponse{Error: guardErr.Error()},
		}, nil
	}

	// The field definition, loaded once for every gate below. Held in a
	// variable rather than re-read per gate because the conflict body
	// needs its code, label, type and options too.
	var (
		fieldRow     FieldDefinition
		haveFieldRow bool
		mirroredCol  string
		isMirrored   bool
	)

	// MIRRORED fields (#822): clearing a view means emptying the column it
	// declares, under the column's own gate — the DELETE below would find
	// nothing to remove and answer 204 while the title stayed put, which is
	// a lie the caller has no way to detect. A `required` mirrored field
	// cannot be cleared at all, for the same reason SetAssetFieldValue
	// refuses to blank one.
	if loaded, err := h.getFieldByIDCached(ctx, pgField); err == nil {
		fieldRow, haveFieldRow = loaded, true
		mirroredCol, isMirrored = MirrorColumnOf(fieldRow)
		// READ-ONLY (#1173) refuses the clear as well as the set. A
		// setting that stopped edits and still allowed deletion would be
		// the weaker half of the promise, and deletion is the edit an
		// operator would least like to discover was permitted.
		//
		// Checked before the mirror branch only because it is cheaper;
		// the two cannot both apply, since migration 00064's CHECK
		// refuses `read_only` on a mirrored field outright.
		if msg := readOnlyRefusal(fieldRow, "cleared"); msg != "" {
			code := fieldRow.Code
			return openapi.ClearAssetFieldValue422JSONResponse{
				FieldValueUnprocessableJSONResponse: openapi.FieldValueUnprocessableJSONResponse{
					Error:  msg,
					Reason: openapi.FieldReadOnly,
					Field:  &code,
				},
			}, nil
		}
		if isMirrored {
			if guard.engaged() {
				return openapi.ClearAssetFieldValue400JSONResponse{
					BadRequestJSONResponse: openapi.BadRequestJSONResponse{Error: mirroredGuardRefusal(fieldRow.Code, mirroredCol)},
				}, nil
			}
			return h.clearMirroredFieldValue(ctx, id, pgAsset, fieldRow, mirroredCol)
		}

		// REQUIRED (#1389), R1's Clear half, and the direct semantic
		// counterweight to the optional Clear the edit surfaces now
		// perform: required refuses, optional succeeds. Without both
		// halves a human surface cannot show that `required` is what
		// caused the refusal rather than Clear being broken outright.
		if msg := requiredClearRefusal(fieldRow); msg != "" {
			code := fieldRow.Code
			return openapi.ClearAssetFieldValue422JSONResponse{
				FieldValueUnprocessableJSONResponse: openapi.FieldValueUnprocessableJSONResponse{
					Error:  msg,
					Reason: openapi.FieldRequired,
					Field:  &code,
				},
			}, nil
		}
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return nil, fmt.Errorf("metadata: load field: %w", err)
	} else if guard.engaged() {
		// A guard against a field definition that no longer exists
		// cannot be honoured, and the unguarded fall-through below
		// answers 204 for a delete that removes nothing. Say so rather
		// than reporting success for a precondition never evaluated.
		return openapi.ClearAssetFieldValue404JSONResponse{
			NotFoundJSONResponse: openapi.NotFoundJSONResponse{Error: "field not found"},
		}, nil
	}

	tx, err := h.Pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return nil, fmt.Errorf("metadata: begin tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	qTx := New(tx)

	var (
		removed    AssetFieldValue
		removedTyp string
		hadOld     bool
	)
	if guard.kind == guardUnchangedSince {
		// ONE statement: the precondition is the DELETE's own WHERE, so
		// a competing writer cannot land between a check and a removal.
		// RETURNING carries the row that was actually deleted, which is
		// what the history entry is written from — no separate snapshot,
		// so nothing can be recorded that was not removed.
		removed, err = qTx.DeleteAssetFieldValueIfUnchanged(ctx, DeleteAssetFieldValueIfUnchangedParams{
			AssetID:          pgAsset,
			FieldID:          pgField,
			IfUnchangedSince: guard.since,
		})
		if errors.Is(err, pgx.ErrNoRows) {
			_ = tx.Rollback(ctx)
			body, cErr := h.assetConflictBody(ctx, pgAsset, pgField, fieldRow)
			if cErr != nil {
				return nil, cErr
			}
			return openapi.ClearAssetFieldValue409JSONResponse{
				AssetFieldValueConflictJSONResponse: openapi.AssetFieldValueConflictJSONResponse(body),
			}, nil
		}
		if err != nil {
			return nil, fmt.Errorf("metadata: guarded delete: %w", err)
		}
		hadOld = true
		if haveFieldRow {
			removedTyp = fieldRow.Type
		}
	} else {
		prev, gErr := qTx.GetAssetFieldValue(ctx, GetAssetFieldValueParams{
			AssetID: pgAsset,
			FieldID: pgField,
		})
		if gErr != nil && !errors.Is(gErr, pgx.ErrNoRows) {
			return nil, gErr
		}
		hadOld = gErr == nil
		if hadOld {
			removed = AssetFieldValue{
				ValueText: prev.ValueText, ValueNum: prev.ValueNum, ValueDate: prev.ValueDate,
				ValueOptions: prev.ValueOptions, ValueRef: prev.ValueRef,
			}
			removedTyp = prev.Type
		}
		if err := qTx.DeleteAssetFieldValue(ctx, DeleteAssetFieldValueParams{
			AssetID: pgAsset,
			FieldID: pgField,
		}); err != nil {
			return nil, fmt.Errorf("metadata: delete: %w", err)
		}
	}

	if hadOld {
		oldJSON, _ := valueRowToJSON(removed.ValueText, removed.ValueNum, removed.ValueDate, removed.ValueOptions, removed.ValueRef, removedTyp)
		if err := qTx.AppendAssetFieldValueHistory(ctx, AppendAssetFieldValueHistoryParams{
			AssetID:          pgAsset,
			FieldID:          pgField,
			OldValue:         oldJSON,
			NewValue:         nil,
			SetBy:            "manual",
			ChangedByUserRef: &id.UserRef,
		}); err != nil {
			return nil, fmt.Errorf("metadata: append history: %w", err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("metadata: commit: %w", err)
	}
	return openapi.ClearAssetFieldValue204Response{}, nil
}

// clearMirroredFieldValue empties the column a mirrored field declares.
//
// A `required` mirrored field refuses: `title` is required, `PATCH
// /assets/{id}` refuses to blank it, and a DELETE that blanked it anyway
// would be the field plane reaching a state the asset plane forbids —
// through a verb an operator would not think of as an edit to the asset.
func (h *Handler) clearMirroredFieldValue(
	ctx context.Context,
	id *auth.Identity,
	pgAsset pgtype.UUID,
	fieldRow FieldDefinition,
	col string,
) (openapi.ClearAssetFieldValueResponseObject, error) {
	if fieldRow.Required {
		return openapi.ClearAssetFieldValue400JSONResponse{
			BadRequestJSONResponse: openapi.BadRequestJSONResponse{
				Error: fieldRow.Code + " is required and cannot be cleared",
			},
		}, nil
	}
	refusal, err := mirroredWriteRefusal(ctx, h.Pool, id, pgAsset)
	if errors.Is(err, ErrMirroredAssetGone) {
		return openapi.ClearAssetFieldValue404JSONResponse{
			NotFoundJSONResponse: openapi.NotFoundJSONResponse{Error: "asset not found"},
		}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("metadata: mirrored clear gate: %w", err)
	}
	if refusal != "" {
		return openapi.ClearAssetFieldValue403JSONResponse{
			ForbiddenJSONResponse: openapi.ForbiddenJSONResponse{Error: refusal},
		}, nil
	}
	if _, _, err := mirrorWrite(ctx, h.Pool, pgAsset, col, ""); err != nil {
		if errors.Is(err, ErrMirroredAssetGone) {
			return openapi.ClearAssetFieldValue404JSONResponse{
				NotFoundJSONResponse: openapi.NotFoundJSONResponse{Error: "asset not found"},
			}, nil
		}
		return nil, fmt.Errorf("metadata: mirrored clear: %w", err)
	}
	return openapi.ClearAssetFieldValue204Response{}, nil
}

// ---------------------------------------------------------------------------
// GetAssetFieldValueHistory
// ---------------------------------------------------------------------------

func (h *Handler) GetAssetFieldValueHistory(
	ctx context.Context,
	req openapi.GetAssetFieldValueHistoryRequestObject,
) (openapi.GetAssetFieldValueHistoryResponseObject, error) {
	if auth.IdentityFromContext(ctx) == nil {
		return openapi.GetAssetFieldValueHistory401JSONResponse{
			UnauthorizedJSONResponse: openapi.UnauthorizedJSONResponse{Error: "authentication required"},
		}, nil
	}
	limit := int32(50)
	if req.Params.Limit != nil {
		l := *req.Params.Limit
		if l < 1 {
			l = 1
		}
		if l > 500 {
			l = 500
		}
		limit = int32(l)
	}
	q := New(h.Pool)
	fieldID := pgtype.UUID{Bytes: uuid.UUID(req.FieldId), Valid: true}
	rows, err := q.ListAssetFieldValueHistory(ctx, ListAssetFieldValueHistoryParams{
		AssetID:  pgtype.UUID{Bytes: uuid.UUID(req.Id), Valid: true},
		FieldID:  fieldID,
		RowLimit: limit,
	})
	if err != nil {
		return nil, fmt.Errorf("metadata: history: %w", err)
	}
	out := make([]openapi.FieldValueHistoryEntry, 0, len(rows))
	for _, r := range rows {
		out = append(out, historyRowToAPI(r))
	}
	return openapi.GetAssetFieldValueHistory200JSONResponse(out), nil
}

// ---------------------------------------------------------------------------
// Compile-time assertion: catches openapi-codegen signature drift.
// ---------------------------------------------------------------------------

var _ interface {
	ListFields(context.Context, openapi.ListFieldsRequestObject) (openapi.ListFieldsResponseObject, error)
	ExportFieldSchema(context.Context, openapi.ExportFieldSchemaRequestObject) (openapi.ExportFieldSchemaResponseObject, error)
	CreateField(context.Context, openapi.CreateFieldRequestObject) (openapi.CreateFieldResponseObject, error)
	GetField(context.Context, openapi.GetFieldRequestObject) (openapi.GetFieldResponseObject, error)
	UpdateField(context.Context, openapi.UpdateFieldRequestObject) (openapi.UpdateFieldResponseObject, error)
	ArchiveField(context.Context, openapi.ArchiveFieldRequestObject) (openapi.ArchiveFieldResponseObject, error)
	GetAssetFields(context.Context, openapi.GetAssetFieldsRequestObject) (openapi.GetAssetFieldsResponseObject, error)
	GetAssetFieldComposition(context.Context, openapi.GetAssetFieldCompositionRequestObject) (openapi.GetAssetFieldCompositionResponseObject, error)
	GetCollectionFieldComposition(context.Context, openapi.GetCollectionFieldCompositionRequestObject) (openapi.GetCollectionFieldCompositionResponseObject, error)
	SetAssetFieldValue(context.Context, openapi.SetAssetFieldValueRequestObject) (openapi.SetAssetFieldValueResponseObject, error)
	ClearAssetFieldValue(context.Context, openapi.ClearAssetFieldValueRequestObject) (openapi.ClearAssetFieldValueResponseObject, error)
	GetAssetFieldValueHistory(context.Context, openapi.GetAssetFieldValueHistoryRequestObject) (openapi.GetAssetFieldValueHistoryResponseObject, error)
	ListFieldDefaultOverrides(context.Context, openapi.ListFieldDefaultOverridesRequestObject) (openapi.ListFieldDefaultOverridesResponseObject, error)
	SetFieldDefaultOverride(context.Context, openapi.SetFieldDefaultOverrideRequestObject) (openapi.SetFieldDefaultOverrideResponseObject, error)
	DeleteFieldDefaultOverride(context.Context, openapi.DeleteFieldDefaultOverrideRequestObject) (openapi.DeleteFieldDefaultOverrideResponseObject, error)
} = (*Handler)(nil)

// uuidString returns the canonical text form of a pgtype.UUID. Used
// for cache keys and NOTIFY payloads so writes and reads agree on
// the exact string representation.
func uuidString(u pgtype.UUID) string { return uuid.UUID(u.Bytes).String() }

// ---------------------------------------------------------------------------
// Helpers — input parsing, validation, type-specific marshalling.
// ---------------------------------------------------------------------------

func canAdminFields(id *auth.Identity) bool {
	return id.Can(CapFieldsAdmin) || id.Can(CapSystemAdmin)
}

func validFieldType(t string) bool {
	switch t {
	case "text", "longtext", "rich_text",
		"number", "boolean",
		"date", "datetime",
		"select", "multi_select", "tree",
		"reference":
		return true
	}
	return false
}

// buildUpsertParams validates the incoming AssetFieldValueWrite
// against the field's declared type and returns ready-to-go sqlc
// params. Each field type maps to exactly one value_* column;
// everything else is forced to NULL so old values from a prior type
// don't leak through.
func buildUpsertParams(asset, field pgtype.UUID, fieldType string, in *openapi.AssetFieldValueWrite, userRef *int64) (UpsertAssetFieldValueParams, error) {
	p := UpsertAssetFieldValueParams{
		AssetID:      asset,
		FieldID:      field,
		SetBy:        "manual",
		SetByUserRef: userRef,
	}
	if in.SetBy != nil {
		p.SetBy = string(*in.SetBy)
	}

	switch fieldType {
	case "text", "longtext", "rich_text", "select", "tree":
		// `tree` is here for the same reason `select` is: its value is
		// ONE vocabulary slug. It is NOT the "NA/US/CA" path string ADR
		// 0012 originally described — storing a path would denormalise
		// every ancestor's slug into the value and make renaming or
		// re-parenting an ancestor a rewrite of every descendant's
		// stored value, which is the cascade the slug indirection
		// exists to avoid. Slugs are unique across a field's entire
		// option tree (NormalizeOptionsDoc → collectSlugs enforces it
		// at full depth), so the leaf slug alone addresses the node and
		// the path is derived at read time. See the 2026-07-31
		// tree-storage amendment to ADR 0012.
		if in.ValueText == nil {
			return p, fmt.Errorf("field type %q requires value_text", fieldType)
		}
		// The write half of #816's boundary. `rich_text` is the one
		// value in the system a client renders as markup, so what
		// lands in the column is already policy-clean — see
		// internal/richtext for why it is sanitised here AND on read.
		//
		// It sits inside buildUpsertParams rather than at the handler
		// because this function is not only the API write path:
		// ApplyAssetDefaults funnels a field default through it too,
		// so a default carrying markup is covered by the same line.
		p.ValueText = richtext.SanitizeValueText(fieldType, in.ValueText)
	case "number":
		if in.ValueNum == nil {
			return p, fmt.Errorf("field type %q requires value_num", fieldType)
		}
		v := float64(*in.ValueNum)
		p.ValueNum = &v
	case "boolean":
		if in.ValueNum == nil {
			return p, fmt.Errorf("boolean field requires value_num (0 or 1)")
		}
		v := float64(*in.ValueNum)
		if v != 0 && v != 1 {
			return p, fmt.Errorf("boolean field accepts 0 or 1 only")
		}
		p.ValueNum = &v
	case "date", "datetime":
		if in.ValueDate == nil {
			return p, fmt.Errorf("field type %q requires value_date", fieldType)
		}
		p.ValueDate = pgtype.Timestamptz{Time: *in.ValueDate, Valid: true}
	case "multi_select":
		if in.ValueOptions == nil || len(*in.ValueOptions) == 0 {
			return p, fmt.Errorf("multi_select field requires non-empty value_options")
		}
		p.ValueOptions = *in.ValueOptions
	case "reference":
		if in.ValueRef == nil {
			return p, fmt.Errorf("reference field requires value_ref")
		}
		ref := uuid.UUID(*in.ValueRef)
		p.ValueRef = pgtype.UUID{Bytes: ref, Valid: true}
	default:
		return p, fmt.Errorf("unknown field type %q", fieldType)
	}
	return p, nil
}

// ValueRowJSON is valueRowToJSON for callers outside this package.
//
// The extraction writer (app/internal/http, metaValueWriterAdapter)
// appends its own audit rows since #830, and an audit trail whose rows
// have two shapes depending on who wrote them is an audit trail no
// reader can parse. So the encoder is shared rather than reimplemented.
func ValueRowJSON(
	text *string,
	num *float64,
	date pgtype.Timestamptz,
	options []string,
	ref pgtype.UUID,
	fieldType string,
) ([]byte, error) {
	return valueRowToJSON(text, num, date, options, ref, fieldType)
}

// valueRowToJSON encodes a typed value row into a JSONB blob suitable
// for the history table — the single shape both old and new values
// share regardless of underlying column.
func valueRowToJSON(
	text *string,
	num *float64,
	date pgtype.Timestamptz,
	options []string,
	ref pgtype.UUID,
	fieldType string,
) ([]byte, error) {
	v := map[string]any{"type": fieldType}
	switch {
	case text != nil:
		v["value"] = *text
	case num != nil:
		v["value"] = *num
	case date.Valid:
		v["value"] = date.Time.Format(time.RFC3339Nano)
	case options != nil:
		v["value"] = options
	case ref.Valid:
		v["value"] = uuid.UUID(ref.Bytes).String()
	default:
		v["value"] = nil
	}
	return json.Marshal(v)
}

// ---------------------------------------------------------------------------
// Row-to-API conversions
// ---------------------------------------------------------------------------

// fieldDefToAPI converts an sqlc-generated FieldDefinition model
// row into the OpenAPI response shape. The five field-def queries
// all return the same model, so one helper covers them.
func fieldDefToAPI(r FieldDefinition) openapi.FieldDefinition {
	def := openapi.FieldDefinition{
		Id:               openapi_types.UUID(r.ID.Bytes),
		Code:             r.Code,
		Label:            r.Label,
		Description:      &r.Description,
		Type:             openapi.FieldDefinitionType(r.Type),
		SubjectKind:      openapi.FieldDefinitionSubjectKind(r.SubjectKind),
		Required:         r.Required,
		Searchable:       r.Searchable,
		AppliesTo:        r.AppliesTo,
		ReadCapability:   r.ReadCapability,
		WriteCapability:  r.WriteCapability,
		DisplayOrder:     int(r.DisplayOrder),
		DisplayGroup:     r.DisplayGroup,
		Status:           openapi.FieldDefinitionStatus(r.Status),
		CreatedAt:        r.CreatedAt.Time,
		UpdatedAt:        r.UpdatedAt.Time,
		ExtractionSource: &r.ExtractionSource,
		ExtractionMode:   apiExtractionMode(r.ExtractionMode),
		OpenVocabulary:   &r.OpenVocabulary,
		ShowOnCard:       &r.ShowOnCard,
		// The participation flags (#1173, ADR 0092 §3). Always sent, so
		// a surface can read the operator's answer rather than infer one
		// from `type` or from `searchable` — which is the whole point of
		// the columns existing.
		ShowInAdvancedSearch: &r.ShowInAdvancedSearch,
		ShowOnUpload:         &r.ShowOnUpload,
		EditTab:              r.EditTab,
		// The input rules (#1173). Both always sent, for the reason the
		// participation flags are: a surface deciding whether to offer an
		// editable control has to read the operator's answer, and an
		// absent key would make it guess. `regexp_filter` is nil-as-null,
		// which is the one canonical "no constraint".
		ReadOnly:     &r.ReadOnly,
		RegexpFilter: r.RegexpFilter,
		// Read-only on the wire (#822). A client needs it to know that
		// writing this field writes the ASSET — different gate, and a
		// surface that already renders the column natively should skip the
		// field rather than offer a second editor for one value. Nothing
		// in the update schema accepts it: which columns are mirrorable is
		// a schema decision behind a CHECK constraint.
		MirrorsColumn: r.MirrorsColumn,
	}
	if r.DeprecatedReplacementID.Valid {
		v := openapi_types.UUID(r.DeprecatedReplacementID.Bytes)
		def.DeprecatedReplacementId = &v
	}
	if len(r.Options) > 0 {
		var m map[string]any
		if err := json.Unmarshal(r.Options, &m); err == nil {
			def.Options = &m
		}
	}
	if d := apiFieldDefault(r.DefaultValue); d != nil {
		def.DefaultValue = d
	}
	// `display_condition` (#1173, #1119, ADR 0099). nil-as-null: NULL is
	// the canonical "always offered" and migration 00065's CHECK makes it
	// the only representation, so an omitted key and an empty array must
	// never both reach a client.
	//
	// A DECODE FAILURE LEAVES THE MEMBER ABSENT rather than failing the
	// whole response. The CHECK means the only storable shapes are NULL
	// and an array of non-empty strings, so reaching the error branch
	// means a corrupted row; refusing to serve the definition at all
	// would take down every form that mentions the field, whereas an
	// absent condition degrades to "always offered", which is the same
	// direction the runtime fail-open takes.
	if cond, err := DecodeDisplayCondition(r.DisplayCondition); err == nil && len(cond) > 0 {
		def.DisplayCondition = &cond
	}
	return def
}

// listAssetValueRowToAPI builds the API shape from the JOIN row that
// list-values returns (carries the field code/label/type alongside
// the value columns).
func listAssetValueRowToAPI(r ListAssetFieldValuesRow) openapi.AssetFieldValue {
	return buildAssetValue(
		r.FieldID, r.Code, r.Label, r.Type,
		r.ValueText, r.ValueNum, r.ValueDate, r.ValueOptions, r.ValueRef,
		r.SetBy, r.SetAt, r.SetByUserRef, r.Options,
		resolvedRef{ID: r.RefAssetID, Title: r.RefAssetTitle},
	)
}

// mirroredValueToAPI builds the API shape for a MIRRORED field (#822) —
// a value projected from the `assets` column the definition declares,
// never from a stored row.
//
// It goes through buildAssetValue like every other value, deliberately:
// a client must not be able to tell a mirrored field from a stored one
// by the shape of the response. The only observable difference is
// `set_by: mirror`, which is a statement about where the value LIVES,
// not a different contract.
func mirroredValueToAPI(r ListAssetMirroredValuesRow) openapi.AssetFieldValue {
	text := r.ValueText
	return buildAssetValue(
		r.FieldID, r.Code, r.Label, r.Type,
		&text, nil, pgtype.Timestamptz{}, nil, pgtype.UUID{},
		SetByMirror, r.SetAt, nil, r.Options,
		resolvedRef{},
	)
}

// resolvedRef is the target of a `reference` value, as the query
// layer hands it over: the LEFT JOIN in ListAssetFieldValues, or the
// GetReferencedAsset lookup on the upsert path.
//
// An invalid ID means "did not resolve" and is the ONLY presence
// signal — Title cannot serve as one, because an asset with no title
// is a perfectly ordinary row (assets.title defaults to empty). Not
// resolving covers a soft-deleted target and a dangling ref alike;
// both degrade the same way, to the bare value_ref the client already
// holds.
type resolvedRef struct {
	ID    pgtype.UUID
	Title string
}

// buildAssetValue is the single helper for assembling an
// openapi.AssetFieldValue from sqlc-side columns. Used by both the
// list path (joined rows) and the upsert path (where we have the
// field metadata loaded separately).
//
// fieldOptions is the raw field_definition.options document. Both
// callers already hold it — the list path joins field_definition
// anyway, the upsert path loads the definition to validate against —
// so resolving here costs no extra query and means no consumer can
// forget to do it. That a consumer DID forget is why this exists
// (#775): the picker resolved, the detail surface printed the slug.
//
// ref is the same idea one type further on (#817): a `reference`
// value stores a bare UUID, and every read surface that printed it
// raw was printing an id at a human. Both callers supply it — the
// list path off its LEFT JOIN, the upsert path off GetReferencedAsset
// — so, as with fieldOptions, the two endpoints cannot disagree about
// what a reference value looks like on the wire.
func buildAssetValue(
	fieldID pgtype.UUID,
	code, label, fieldType string,
	valueText *string,
	valueNum *float64,
	valueDate pgtype.Timestamptz,
	valueOptions []string,
	valueRef pgtype.UUID,
	setBy string,
	setAt pgtype.Timestamptz,
	setByUserRef *int64,
	fieldOptions []byte,
	ref resolvedRef,
) openapi.AssetFieldValue {
	out := openapi.AssetFieldValue{
		FieldId:      openapi_types.UUID(fieldID.Bytes),
		FieldCode:    code,
		FieldLabel:   &label,
		Type:         openapi.AssetFieldValueType(fieldType),
		SetBy:        openapi.AssetFieldValueSetBy(setBy),
		SetAt:        setAt.Time,
		SetByUserRef: setByUserRef,
	}
	if valueText != nil {
		// The read half of #816's boundary. A stored value is never
		// trusted, because not every writer is a handler: the seed's
		// SeedInsertAssetFieldValue goes at the table directly, and so
		// will an import or a peer. Sanitising here is what lets the
		// API promise every client that rich_text HTML on the wire is
		// safe to render as markup. See internal/richtext.
		out.ValueText = richtext.SanitizeValueText(fieldType, valueText)
	}
	if valueNum != nil {
		v := float32(*valueNum)
		out.ValueNum = &v
	}
	if valueDate.Valid {
		t := valueDate.Time
		out.ValueDate = &t
	}
	if len(valueOptions) > 0 {
		opts := valueOptions
		out.ValueOptions = &opts
	}
	if valueRef.Valid {
		ref := openapi_types.UUID(valueRef.Bytes)
		out.ValueRef = &ref
	}
	if resolved := resolveValueOptions(fieldType, valueText, valueOptions, fieldOptions); len(resolved) > 0 {
		out.ResolvedOptions = &resolved
	}
	// Gate on fieldType as well as ref.ID so a stray value_ref left on
	// a non-reference field cannot start emitting a resolved target —
	// the same narrowness resolveValueOptions applies to its own types.
	if fieldType == "reference" && ref.ID.Valid {
		out.ResolvedReference = &openapi.ResolvedReference{
			Id:    openapi_types.UUID(ref.ID.Bytes),
			Title: ref.Title,
		}
	}
	return out
}

// resolveValueOptions turns the slugs a select / multi_select / tree
// value holds into the display map the API ships. Other field types
// hold no vocabulary slug and get nothing.
//
// `tree` resolves exactly like `select` — one slug out of value_text —
// because a tree value IS a single vocabulary term; the only thing
// that distinguishes it is that its term sits somewhere in a nested
// options document rather than at the top level. That difference is
// entirely resolveOptionSlugs' problem, and it shows up here only as
// the ancestor Path this function forwards.
func resolveValueOptions(
	fieldType string,
	valueText *string,
	valueOptions []string,
	fieldOptions []byte,
) map[string]openapi.ResolvedOption {
	// Same extraction the WRITE gate uses (#824). Sharing it is the
	// point: "which types carry vocabulary slugs, and in which column"
	// is one fact, and a reader that answered it differently from the
	// writer is how `tree` ended up written to one column and read from
	// another (#778).
	slugs := vocabularySlugs(fieldType, valueText, valueOptions)
	if len(slugs) == 0 {
		return nil
	}
	hits := resolveOptionSlugs(fieldOptions, slugs)
	if len(hits) == 0 {
		return nil
	}
	out := make(map[string]openapi.ResolvedOption, len(hits))
	for slug, o := range hits {
		r := openapi.ResolvedOption{
			Label:  o.Label,
			Status: openapi.ResolvedOptionStatus(o.Status),
		}
		// A single-element path says nothing the label does not, so
		// it is omitted — which keeps every flat vocabulary's response
		// byte-identical to what it was before tree fields resolved.
		if len(o.Path) > 1 {
			p := o.Path
			r.Path = &p
		}
		out[slug] = r
	}
	return out
}

func historyRowToAPI(r AssetFieldValueHistory) openapi.FieldValueHistoryEntry {
	e := openapi.FieldValueHistoryEntry{
		Id:               openapi_types.UUID(r.ID.Bytes),
		AssetId:          openapi_types.UUID(r.AssetID.Bytes),
		FieldId:          openapi_types.UUID(r.FieldID.Bytes),
		ChangedAt:        r.ChangedAt.Time,
		ChangedByUserRef: r.ChangedByUserRef,
		SetBy:            r.SetBy,
	}
	if len(r.OldValue) > 0 && string(r.OldValue) != "null" {
		var m map[string]any
		if err := json.Unmarshal(r.OldValue, &m); err == nil {
			e.OldValue = &m
		}
	}
	if len(r.NewValue) > 0 && string(r.NewValue) != "null" {
		var m map[string]any
		if err := json.Unmarshal(r.NewValue, &m); err == nil {
			e.NewValue = &m
		}
	}
	return e
}

// ---------------------------------------------------------------------------
// Small option-extraction helpers — keep the handler bodies tidy.
// ---------------------------------------------------------------------------

func encodeJSON(m *map[string]any, fallback string) ([]byte, error) {
	if m == nil || len(*m) == 0 {
		return []byte(fallback), nil
	}
	return json.Marshal(*m)
}

func uuidFromOpenAPIPtr(u *openapi_types.UUID) pgtype.UUID {
	if u == nil {
		return pgtype.UUID{}
	}
	return pgtype.UUID{Bytes: uuid.UUID(*u), Valid: true}
}

func strOr(p *string, def string) string {
	if p == nil {
		return def
	}
	return *p
}

func boolOr(p *bool, def bool) bool {
	if p == nil {
		return def
	}
	return *p
}

func int32Or(p *int, def int32) int32 {
	if p == nil {
		return def
	}
	return int32(*p)
}

func int32PtrOpt(p *int) *int32 {
	if p == nil {
		return nil
	}
	v := int32(*p)
	return &v
}

func int64SliceOr(p *[]int64, def []int64) []int64 {
	if p == nil {
		return def
	}
	return *p
}

// appliesToOrNil — for PATCH, returns nil when caller didn't send
// the array (= keep current), or the array itself when they did (=
// replace).
func appliesToOrNil(p *[]int64) []int64 {
	if p == nil {
		return nil
	}
	return *p
}

// urlSafe ensures we never accidentally interpolate user input into
// pg_notify payloads without escaping.
var _ = url.QueryEscape
