// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

package metadata

// ---------------------------------------------------------------------------
// Federated field mapping approvals (#1776, ADR 0110 §1 to §3)
// ---------------------------------------------------------------------------
//
// An operator's explicit, durable decision that one peer's custom values
// for a field code map onto the local definition with that code. The
// table is federation_field_mapping_approvals (migration 00143); this file
// is the operator API over it:
//
//	GET  /fields/federation-mappings?peer_id=...        list (bounded)
//	POST /fields/federation-mappings                    approve or replace
//	GET  /fields/federation-mappings/{approval_id}      read one, any state
//	POST /fields/federation-mappings/{approval_id}/revoke
//
// All four are raw routes in front of the generated ones, like the schema
// import: fields.admin or system.admin is checked before the query, the
// path or the body is read; bodies are read under a cap and decoded
// strictly. Refusals carry fixed text and JSON paths, never database data.
//
// Approve checks, in one READ COMMITTED transaction under a per-(peer,
// code) advisory lock, that the peer is stored, that the receipt has
// exactly one item for the code whose outcome is created or matched and
// whose recorded digest is the digest of the supplied source definition
// (ApprovalFromReceiptItem), and that the local definition is still the
// one the receipt names and gives a value the same meaning
// (ClassifyFieldValueSource). Only then is the decision recorded. A
// receipt's source label or URI is never taken as the peer: the peer is
// the operator's explicit choice in the request. Nothing reads approvals
// to accept or show a value yet: asset-fields-1 stays disabled.
//
// The decisions of one (peer, code) scope form a chain through
// predecessor_id, and the scope's current decision is the one nothing
// follows. An approve request names, in `expected`, the decision it saw as
// current (none, an active approval, or a revoked one), and acts only on
// exactly that state, so a delayed or repeated request can never act on a
// newer or ended decision. State is never ordered by time or by id.

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	openapi_types "github.com/oapi-codegen/runtime/types"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/auth"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/openapi"
)

const (
	// FieldMappingApproveMaxBodyBytes bounds an approve request: one
	// portable field may be as large as a document, plus the envelope.
	FieldMappingApproveMaxBodyBytes = FieldSchemaImportPreviewMaxBodyBytes
	// FieldMappingRevokeMaxBodyBytes bounds a revoke request, whose body
	// is empty or {}.
	FieldMappingRevokeMaxBodyBytes = 1024

	// The audit event types this API writes, after commit and never for a
	// replay. The changeset holds the approval's identity, never values.
	EventFieldMappingApproved = "metadata.field_mapping.approved"
	EventFieldMappingRevoked  = "metadata.field_mapping.revoked"

	mappingStateActive   = "active"
	mappingStateRevoked  = "revoked"
	mappingStateReplaced = "replaced"

	mappingPageDefault   = 25
	mappingPageMax       = 100
	mappingCursorPrefix  = "v1."
	mappingCursorMaxSize = 512
)

func mappingRefusal(reason, msg string, problems []ImportProblem, classification *string) openapi.FieldMappingRefusal {
	r := openapi.FieldMappingRefusal{Reason: reason, Error: msg, Problems: []openapi.FieldSchemaImportProblem{}, Classification: classification}
	for _, p := range problems {
		r.Problems = append(r.Problems, openapi.FieldSchemaImportProblem{Path: p.Path, Problem: p.Problem})
	}
	return r
}

// readCappedBody reads at most max bytes, answering 413 above it.
func readCappedBody(w http.ResponseWriter, r *http.Request, max int64) ([]byte, bool) {
	tooLarge := func() {
		writeImportJSON(w, http.StatusRequestEntityTooLarge, openapi.Error{Error: fmt.Sprintf("request body exceeds %d bytes", max)})
	}
	if r.ContentLength > max {
		tooLarge()
		return nil, false
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, max+1))
	if err != nil {
		writeImportJSON(w, http.StatusBadRequest, mappingRefusal("request_invalid", "could not read the request body", nil, nil))
		return nil, false
	}
	if int64(len(body)) > max {
		tooLarge()
		return nil, false
	}
	return body, true
}

// approveRequest is an approve request that passed every check.
type approveRequest struct {
	peerID    uuid.UUID
	receiptID uuid.UUID
	code      string
	source    openapi.FieldSchemaExportField
	// expected is the decision the operator saw as current: state none
	// (expectedID nil), or an active or revoked approval by id.
	expectedState string
	expectedID    *uuid.UUID
}

// decodeApproveRequest checks the envelope strictly (400 request_invalid)
// and the source definition against aa-field-schema/1 (422
// source_invalid). It returns the status and refusal, or status 0.
func decodeApproveRequest(body []byte) (approveRequest, int, *openapi.FieldMappingRefusal) {
	var req approveRequest
	bad := func(status int, reason, msg string, problems []ImportProblem) (approveRequest, int, *openapi.FieldMappingRefusal) {
		r := mappingRefusal(reason, msg, problems, nil)
		return req, status, &r
	}
	root, err := parseStrictJSON(body)
	if err != nil {
		var pe *strictParseError
		path, msg := "$", err.Error()
		if errors.As(err, &pe) {
			path, msg = pe.path, pe.msg
		}
		return bad(http.StatusBadRequest, "request_invalid", "the request is not valid", []ImportProblem{{path, msg}})
	}
	if root.kind != jsonObject {
		return bad(http.StatusBadRequest, "request_invalid", "the request is not valid", []ImportProblem{{"$", "must be an object"}})
	}
	o := newObjectReader(root, "$")
	pid, rid, code, src, exp := o.required("peer_id"), o.required("receipt_id"), o.required("code"), o.required("source"), o.required("expected")
	o.noOthers()
	uuidOf := func(n *jsonNode, path string) (uuid.UUID, bool) {
		if n.kind != jsonString || !canonicalUUID.MatchString(n.str) {
			o.add(path, "must be a lower-case UUID")
			return uuid.UUID{}, false
		}
		return uuid.MustParse(n.str), true
	}
	if pid != nil {
		req.peerID, _ = uuidOf(pid, "$.peer_id")
	}
	if rid != nil {
		req.receiptID, _ = uuidOf(rid, "$.receipt_id")
	}
	if code != nil {
		if code.kind != jsonString || !codePattern.MatchString(code.str) {
			o.add("$.code", "must be a field code matching ^[a-z][a-z0-9_]*$")
		} else {
			req.code = code.str
		}
	}
	if exp != nil {
		if exp.kind != jsonObject {
			o.add("$.expected", "must be an object")
		} else {
			e := newObjectReader(exp, "$.expected")
			st, aid := e.required("state"), e.required("approval_id")
			e.noOthers()
			o.problems = mergeProblems(o.problems, e.problems)
			if st != nil {
				if st.kind != jsonString || (st.str != "none" && st.str != mappingStateActive && st.str != mappingStateRevoked) {
					o.add("$.expected.state", "must be none, active or revoked")
				} else {
					req.expectedState = st.str
				}
			}
			if aid != nil && req.expectedState != "" {
				switch {
				case req.expectedState == "none" && aid.kind != jsonNull:
					o.add("$.expected.approval_id", "must be null when state is none")
				case req.expectedState != "none":
					if id, ok := uuidOf(aid, "$.expected.approval_id"); ok {
						req.expectedID = &id
					}
				}
			}
		}
	}
	if src != nil && src.kind != jsonObject {
		o.add("$.source", "must be an object")
	}
	if len(o.problems) > 0 {
		return bad(http.StatusBadRequest, "request_invalid", "the request envelope is not valid", o.problems)
	}
	w := &docWalker{}
	f, _ := w.field(src, "$.source")
	if w.nodes > FieldSchemaMaxOptionNodes {
		w.add("$.source.options", fmt.Sprintf("holds more than %d option terms, the limit", FieldSchemaMaxOptionNodes))
	}
	if len(w.problems) > 0 {
		return bad(http.StatusUnprocessableEntity, "source_invalid", "the source definition breaks the aa-field-schema/1 contract", w.problems)
	}
	if f.Code != req.code {
		return bad(http.StatusBadRequest, "request_invalid", "the request envelope is not valid",
			[]ImportProblem{{"$.source.code", "must equal $.code"}})
	}
	req.source = f
	return req, 0, nil
}

// fieldMappingToAPI projects a stored approval and its successor (unset
// while it is the current decision). The source is decoded from its stored
// bytes; a row whose bytes do not decode is an internal error.
func fieldMappingToAPI(a FederationFieldMappingApproval, successor pgtype.UUID) (openapi.FieldMappingApproval, error) {
	out := openapi.FieldMappingApproval{
		ApprovalId:     openapi_types.UUID(uuid.UUID(a.ID.Bytes)),
		PeerId:         openapi_types.UUID(uuid.UUID(a.PeerID.Bytes)),
		Code:           a.FieldCode,
		State:          openapi.FieldMappingApprovalState(a.State),
		LocalFieldId:   openapi_types.UUID(uuid.UUID(a.LocalFieldID.Bytes)),
		SourceDigest:   a.SourceDigest,
		ReceiptId:      openapi_types.UUID(uuid.UUID(a.ReceiptID.Bytes)),
		ReceiptOrdinal: int(a.ReceiptOrdinal),
		ApprovedAt:     a.ApprovedAt.Time.UTC(),
		ApprovedBy:     a.ApprovedByUserRef,
		EndedBy:        a.EndedByUserRef,
	}
	if err := json.Unmarshal([]byte(a.SourceDefinition), &out.Source); err != nil {
		return out, fmt.Errorf("metadata: stored field mapping source does not decode: %w", err)
	}
	if a.EndedAt.Valid {
		t := a.EndedAt.Time.UTC()
		out.EndedAt = &t
	}
	if a.PredecessorID.Valid {
		id := openapi_types.UUID(uuid.UUID(a.PredecessorID.Bytes))
		out.PredecessorId = &id
	}
	if successor.Valid {
		id := openapi_types.UUID(uuid.UUID(successor.Bytes))
		out.SuccessorId = &id
	}
	return out, nil
}

func approvalOfRow(r GetFieldMappingApprovalRow) FederationFieldMappingApproval {
	return FederationFieldMappingApproval{ID: r.ID, PeerID: r.PeerID, FieldCode: r.FieldCode, LocalFieldID: r.LocalFieldID,
		SourceDefinition: r.SourceDefinition, SourceDigest: r.SourceDigest, ReceiptID: r.ReceiptID, ReceiptOrdinal: r.ReceiptOrdinal,
		State: r.State, ApprovedAt: r.ApprovedAt, ApprovedByUserRef: r.ApprovedByUserRef, EndedAt: r.EndedAt,
		EndedByUserRef: r.EndedByUserRef, PredecessorID: r.PredecessorID}
}

// fieldMappingAuditView is what an audit changeset records of an
// approval: its identity and binding, never a value or a definition.
type fieldMappingAuditView struct {
	ApprovalID   string
	PeerID       string
	Code         string
	State        string
	LocalFieldID string
	SourceDigest string
	ReceiptID    string
	Ordinal      int
	Predecessor  string
}

func auditViewOf(a FederationFieldMappingApproval) *fieldMappingAuditView {
	return &fieldMappingAuditView{
		ApprovalID: uuid.UUID(a.ID.Bytes).String(), PeerID: uuid.UUID(a.PeerID.Bytes).String(), Code: a.FieldCode,
		State: a.State, LocalFieldID: uuid.UUID(a.LocalFieldID.Bytes).String(), SourceDigest: a.SourceDigest,
		ReceiptID: uuid.UUID(a.ReceiptID.Bytes).String(), Ordinal: int(a.ReceiptOrdinal),
		Predecessor: optionalUUIDString(a.PredecessorID),
	}
}

func optionalUUIDString(u pgtype.UUID) string {
	if !u.Valid {
		return ""
	}
	return uuid.UUID(u.Bytes).String()
}

func pgUUID(u uuid.UUID) pgtype.UUID { return pgtype.UUID{Bytes: u, Valid: true} }

// mappingOutcome is what one approve or revoke transaction decided.
type mappingOutcome struct {
	status   int
	body     any
	before   *fieldMappingAuditView
	after    *fieldMappingAuditView
	recorded bool // a new decision was committed (audit it)
}

func (h *Handler) mappingFailure(w http.ResponseWriter, r *http.Request, op string, err error) {
	if h.Logger != nil {
		h.Logger.LogAttrs(r.Context(), slog.LevelError, "metadata.field_mapping."+op+".error", slog.String("err", err.Error()))
	}
	writeImportJSON(w, http.StatusInternalServerError, openapi.Error{Error: "internal error"})
}

// ServeFieldMappingApprove is POST /fields/federation-mappings.
func (h *Handler) ServeFieldMappingApprove(w http.ResponseWriter, r *http.Request) {
	if !historyGate(w, r) {
		return
	}
	actor := auth.IdentityFromContext(r.Context()).UserRef
	body, ok := readCappedBody(w, r, FieldMappingApproveMaxBodyBytes)
	if !ok {
		return
	}
	req, status, refusal := decodeApproveRequest(body)
	if refusal != nil {
		writeImportJSON(w, status, refusal)
		return
	}
	out, err := h.approveFieldMapping(r.Context(), actor, req)
	if err != nil {
		h.mappingFailure(w, r, "approve", err)
		return
	}
	if out.recorded && h.Audit != nil {
		h.Audit.RecordChange(r.Context(), auth.RequestFromContext(r.Context()), EventFieldMappingApproved, nil, &actor,
			out.before, out.after, map[string]any{"approval_id": out.after.ApprovalID, "peer_id": out.after.PeerID, "code": out.after.Code})
	}
	writeImportJSON(w, out.status, out.body)
}

func refused(status int, reason, msg string, classification *string) mappingOutcome {
	return mappingOutcome{status: status, body: mappingRefusal(reason, msg, nil, classification)}
}

func (h *Handler) approveFieldMapping(ctx context.Context, actor int64, req approveRequest) (mappingOutcome, error) {
	tx, err := h.Pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return mappingOutcome{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	q := New(tx)
	peer := pgUUID(req.peerID)

	if err := q.LockFieldMappingScope(ctx, LockFieldMappingScopeParams{PeerID: peer, FieldCode: req.code}); err != nil {
		return mappingOutcome{}, err
	}
	if _, err := q.LockFederationPeerForFieldMapping(ctx, peer); errors.Is(err, pgx.ErrNoRows) {
		return refused(http.StatusNotFound, "peer_not_found", "no stored peer has this id", nil), nil
	} else if err != nil {
		return mappingOutcome{}, err
	}
	if _, err := q.GetFieldSchemaImportReceipt(ctx, pgUUID(req.receiptID)); errors.Is(err, pgx.ErrNoRows) {
		return refused(http.StatusNotFound, "receipt_item_not_found", "no receipt has this id", nil), nil
	} else if err != nil {
		return mappingOutcome{}, err
	}
	items, err := q.ListFieldSchemaImportReceiptItemsForCode(ctx, ListFieldSchemaImportReceiptItemsForCodeParams{ReceiptID: pgUUID(req.receiptID), Code: req.code})
	if err != nil {
		return mappingOutcome{}, err
	}
	if len(items) != 1 {
		return refused(http.StatusNotFound, "receipt_item_not_found", "the receipt has no single item for this code", nil), nil
	}
	item := items[0]
	if item.Outcome != receiptOutcomeCreated && item.Outcome != receiptOutcomeMatched {
		return refused(http.StatusUnprocessableEntity, "receipt_not_adopted",
			"the receipt did not adopt this field (its outcome is not created or matched)", nil), nil
	}
	digest, err := PortableFieldDigest(req.source)
	if err != nil {
		return mappingOutcome{}, err
	}
	if digest != item.IncomingFieldDigest {
		return refused(http.StatusUnprocessableEntity, "digest_mismatch",
			"the source definition is not the one the receipt reviewed", nil), nil
	}
	approval, ok := ApprovalFromReceiptItem(item, req.source)
	if !ok {
		return refused(http.StatusUnprocessableEntity, "receipt_not_adopted", "the receipt item names no local definition", nil), nil
	}
	var local *FieldDefinition
	if row, err := q.LockFieldDefinitionForFieldMapping(ctx, req.code); err == nil {
		local = &row
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return mappingOutcome{}, err
	}
	verdict := ClassifyFieldValueSource(FieldValueSource{Code: req.code, Type: req.source.Type, SchemaDigest: digest},
		[]FieldMappingApproval{approval}, local)
	if !verdict.Compatible() {
		reason := verdict.Reason
		return refused(http.StatusUnprocessableEntity, "incompatible",
			"the local definition does not give a value of this field the reviewed meaning", &reason), nil
	}
	sourceBytes, err := json.Marshal(req.source)
	if err != nil {
		return mappingOutcome{}, err
	}

	heads, err := q.ListFieldMappingHeadsForUpdate(ctx, ListFieldMappingHeadsForUpdateParams{PeerID: peer, FieldCode: req.code})
	if err != nil {
		return mappingOutcome{}, err
	}
	if len(heads) > 1 {
		return mappingOutcome{}, fmt.Errorf("metadata: field mapping scope has %d current decisions", len(heads))
	}
	var head *FederationFieldMappingApproval
	if len(heads) == 1 {
		head = &heads[0]
	}
	var expected pgtype.UUID
	if req.expectedID != nil {
		expected = pgUUID(*req.expectedID)
	}
	// The scope is exactly as the operator saw it: then this request acts.
	acts := (head == nil && req.expectedState == "none") ||
		(head != nil && req.expectedState == head.State && expected == head.ID)
	if !acts {
		// Or this request already acted: the current decision is the approval
		// it would record, active, after the very decision it names, in the
		// very state it names. The predecessor's stored end tells which: a
		// replaced predecessor was followed while active, a revoked one after
		// its revocation, and a first decision has none.
		replay := head != nil && head.State == mappingStateActive && head.PredecessorID == expected &&
			head.ReceiptID == pgUUID(req.receiptID) && head.ReceiptOrdinal == item.Ordinal &&
			head.SourceDigest == digest && head.LocalFieldID == verdict.LocalFieldID
		if replay && head.PredecessorID.Valid {
			pred, err := q.GetFieldMappingApprovalForUpdate(ctx, head.PredecessorID)
			if err != nil {
				return mappingOutcome{}, err
			}
			replay = (req.expectedState == mappingStateActive && pred.State == mappingStateReplaced) ||
				(req.expectedState == mappingStateRevoked && pred.State == mappingStateRevoked)
		}
		if replay {
			apiA, err := fieldMappingToAPI(*head, pgtype.UUID{})
			if err != nil {
				return mappingOutcome{}, err
			}
			return mappingOutcome{status: http.StatusOK, body: openapi.FieldMappingApprovalResult{Approval: apiA, Replayed: true}}, tx.Commit(ctx)
		}
		return refused(http.StatusConflict, "approval_changed",
			"the current decision for this peer and code is not the one expected names", nil), nil
	}
	// Approving again exactly what is in force changes nothing.
	if head != nil && head.State == mappingStateActive && head.ReceiptID == pgUUID(req.receiptID) &&
		head.ReceiptOrdinal == item.Ordinal && head.SourceDigest == digest && head.LocalFieldID == verdict.LocalFieldID {
		apiA, err := fieldMappingToAPI(*head, pgtype.UUID{})
		if err != nil {
			return mappingOutcome{}, err
		}
		return mappingOutcome{status: http.StatusOK, body: openapi.FieldMappingApprovalResult{Approval: apiA, Replayed: true}}, tx.Commit(ctx)
	}

	newID := uuid.New()
	var before *fieldMappingAuditView
	var predecessor pgtype.UUID
	if head != nil {
		predecessor = head.ID
		before = auditViewOf(*head)
		if head.State == mappingStateActive {
			ended, err := q.EndFieldMappingApproval(ctx, EndFieldMappingApprovalParams{
				State: mappingStateReplaced, EndedByUserRef: &actor, ID: head.ID,
			})
			if err != nil {
				return mappingOutcome{}, err
			}
			before = auditViewOf(ended)
		}
	}
	created, err := q.InsertFieldMappingApproval(ctx, InsertFieldMappingApprovalParams{
		ID: pgUUID(newID), PeerID: peer, FieldCode: req.code, LocalFieldID: verdict.LocalFieldID,
		SourceDefinition: string(sourceBytes), SourceDigest: digest,
		ReceiptID: pgUUID(req.receiptID), ReceiptOrdinal: item.Ordinal, ApprovedByUserRef: &actor,
		PredecessorID: predecessor,
	})
	if err != nil {
		var pe *pgconn.PgError
		if errors.As(err, &pe) && pe.Code == "23505" {
			return refused(http.StatusConflict, "approval_changed", "another decision was recorded for this peer and code", nil), nil
		}
		return mappingOutcome{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		var pe *pgconn.PgError
		if errors.As(err, &pe) && pe.Code == "23503" {
			return refused(http.StatusNotFound, "receipt_item_not_found", "the receipt item was removed", nil), nil
		}
		return mappingOutcome{}, err
	}
	apiA, err := fieldMappingToAPI(created, pgtype.UUID{})
	if err != nil {
		return mappingOutcome{}, err
	}
	return mappingOutcome{status: http.StatusCreated, body: openapi.FieldMappingApprovalResult{Approval: apiA},
		before: before, after: auditViewOf(created), recorded: true}, nil
}

// ServeFieldMappingRevoke is POST /fields/federation-mappings/{approval_id}/revoke.
func (h *Handler) ServeFieldMappingRevoke(w http.ResponseWriter, r *http.Request, rawID string) {
	if !historyGate(w, r) {
		return
	}
	actor := auth.IdentityFromContext(r.Context()).UserRef
	if len(r.URL.RawQuery) > 0 {
		writeImportJSON(w, http.StatusBadRequest, mappingRefusal("request_invalid", "this operation takes no query parameters", nil, nil))
		return
	}
	if !canonicalUUID.MatchString(rawID) {
		writeImportJSON(w, http.StatusBadRequest, mappingRefusal("request_invalid", "approval_id must be a lower-case UUID", nil, nil))
		return
	}
	body, ok := readCappedBody(w, r, FieldMappingRevokeMaxBodyBytes)
	if !ok {
		return
	}
	if len(strings.TrimSpace(string(body))) > 0 {
		root, err := parseStrictJSON(body)
		if err != nil || root.kind != jsonObject || len(root.members) > 0 {
			writeImportJSON(w, http.StatusBadRequest, mappingRefusal("request_invalid", "the body must be empty or {}", nil, nil))
			return
		}
	}
	out, err := h.revokeFieldMapping(r.Context(), actor, pgUUID(uuid.MustParse(rawID)))
	if err != nil {
		h.mappingFailure(w, r, "revoke", err)
		return
	}
	if out.recorded && h.Audit != nil {
		h.Audit.RecordChange(r.Context(), auth.RequestFromContext(r.Context()), EventFieldMappingRevoked, nil, &actor,
			out.before, out.after, map[string]any{"approval_id": out.after.ApprovalID, "peer_id": out.after.PeerID, "code": out.after.Code})
	}
	writeImportJSON(w, out.status, out.body)
}

func (h *Handler) revokeFieldMapping(ctx context.Context, actor int64, id pgtype.UUID) (mappingOutcome, error) {
	tx, err := h.Pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return mappingOutcome{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	q := New(tx)
	notFound := refused(http.StatusNotFound, "approval_not_found", "no approval has this id", nil)
	// The scope lock comes first, as for approve: the row is read once to
	// learn its peer and code (both immutable), then locked.
	first, err := q.GetFieldMappingApproval(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return notFound, nil
	} else if err != nil {
		return mappingOutcome{}, err
	}
	if err := q.LockFieldMappingScope(ctx, LockFieldMappingScopeParams{PeerID: first.PeerID, FieldCode: first.FieldCode}); err != nil {
		return mappingOutcome{}, err
	}
	a, err := q.GetFieldMappingApprovalForUpdate(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return notFound, nil
	} else if err != nil {
		return mappingOutcome{}, err
	}
	switch a.State {
	case mappingStateRevoked:
		// A repeated revoke is answered only while this is still the latest
		// decision; once a new approval follows it, the scope has moved on.
		heads, err := q.ListFieldMappingHeadsForUpdate(ctx, ListFieldMappingHeadsForUpdateParams{PeerID: a.PeerID, FieldCode: a.FieldCode})
		if err != nil {
			return mappingOutcome{}, err
		}
		if len(heads) != 1 || heads[0].ID != a.ID {
			return refused(http.StatusConflict, "approval_changed", "a newer decision follows this revoked approval", nil), nil
		}
		apiA, err := fieldMappingToAPI(a, pgtype.UUID{})
		if err != nil {
			return mappingOutcome{}, err
		}
		return mappingOutcome{status: http.StatusOK, body: openapi.FieldMappingApprovalResult{Approval: apiA, Replayed: true}}, tx.Commit(ctx)
	case mappingStateReplaced:
		return refused(http.StatusConflict, "approval_changed", "this approval was replaced by a newer one, which stays in force", nil), nil
	}
	before := auditViewOf(a)
	ended, err := q.EndFieldMappingApproval(ctx, EndFieldMappingApprovalParams{State: mappingStateRevoked, EndedByUserRef: &actor, ID: a.ID})
	if err != nil {
		return mappingOutcome{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return mappingOutcome{}, err
	}
	apiA, err := fieldMappingToAPI(ended, pgtype.UUID{})
	if err != nil {
		return mappingOutcome{}, err
	}
	return mappingOutcome{status: http.StatusOK, body: openapi.FieldMappingApprovalResult{Approval: apiA},
		before: before, after: auditViewOf(ended), recorded: true}, nil
}

// ServeFieldMappingApproval is GET /fields/federation-mappings/{approval_id}.
func (h *Handler) ServeFieldMappingApproval(w http.ResponseWriter, r *http.Request, rawID string) {
	if !historyGate(w, r) {
		return
	}
	if len(r.URL.RawQuery) > 0 {
		badHistoryRequest(w, "this operation takes no query parameters")
		return
	}
	if !canonicalUUID.MatchString(rawID) {
		badHistoryRequest(w, "approval_id must be a lower-case UUID")
		return
	}
	a, err := New(h.Pool).GetFieldMappingApproval(r.Context(), pgUUID(uuid.MustParse(rawID)))
	if errors.Is(err, pgx.ErrNoRows) {
		writeImportJSON(w, http.StatusNotFound, openapi.Error{Error: "no such approval"})
		return
	}
	if err != nil {
		h.mappingFailure(w, r, "read", err)
		return
	}
	out, err := fieldMappingToAPI(approvalOfRow(a), a.SuccessorID)
	if err != nil {
		h.mappingFailure(w, r, "read", err)
		return
	}
	writeImportJSON(w, http.StatusOK, out)
}

func encodeMappingCursor(code string, at time.Time, id uuid.UUID) string {
	raw := code + "|" + at.UTC().Format(time.RFC3339Nano) + "|" + id.String()
	return mappingCursorPrefix + base64.RawURLEncoding.EncodeToString([]byte(raw))
}

// decodeMappingCursor accepts only the exact spelling encodeMappingCursor
// writes for a position, as the receipt history's cursor does.
func decodeMappingCursor(c string) (string, time.Time, uuid.UUID, error) {
	bad := errors.New("cursor is not a well-formed mapping cursor")
	if len(c) > mappingCursorMaxSize || !strings.HasPrefix(c, mappingCursorPrefix) {
		return "", time.Time{}, uuid.UUID{}, bad
	}
	raw, err := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(c, mappingCursorPrefix))
	if err != nil {
		return "", time.Time{}, uuid.UUID{}, bad
	}
	parts := strings.Split(string(raw), "|")
	if len(parts) != 3 || !codePattern.MatchString(parts[0]) || !canonicalUUID.MatchString(parts[2]) {
		return "", time.Time{}, uuid.UUID{}, bad
	}
	t, err := time.Parse(time.RFC3339Nano, parts[1])
	if err != nil || t.UTC().Format(time.RFC3339Nano) != parts[1] {
		return "", time.Time{}, uuid.UUID{}, bad
	}
	id := uuid.MustParse(parts[2])
	if encodeMappingCursor(parts[0], t, id) != c {
		return "", time.Time{}, uuid.UUID{}, bad
	}
	return parts[0], t, id, nil
}

// ServeFieldMappingApprovals is GET /fields/federation-mappings.
func (h *Handler) ServeFieldMappingApprovals(w http.ResponseWriter, r *http.Request) {
	if !historyGate(w, r) {
		return
	}
	query, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		badHistoryRequest(w, "the query string is malformed")
		return
	}
	params := ListFieldMappingApprovalsParams{Lim: mappingPageDefault + 1}
	limit := mappingPageDefault
	var peer *uuid.UUID
	for key, vals := range query {
		if len(vals) != 1 {
			badHistoryRequest(w, fmt.Sprintf("query parameter %q is given more than once", key))
			return
		}
		v := vals[0]
		switch key {
		case "peer_id":
			if !canonicalUUID.MatchString(v) {
				badHistoryRequest(w, "peer_id must be a lower-case UUID")
				return
			}
			id := uuid.MustParse(v)
			peer = &id
		case "state":
			switch v {
			case "active":
			case "all":
				params.AllStates = true
			default:
				badHistoryRequest(w, "state must be active or all")
				return
			}
		case "limit":
			n, err := strconv.Atoi(v)
			if !pageLimitToken.MatchString(v) || err != nil || n > mappingPageMax {
				badHistoryRequest(w, "limit must be an integer from 1 to 100")
				return
			}
			limit = n
		case "cursor":
			code, at, id, err := decodeMappingCursor(v)
			if err != nil {
				badHistoryRequest(w, err.Error())
				return
			}
			params.AfterCode = &code
			params.AfterAt = pgtype.Timestamptz{Time: at, Valid: true}
			params.AfterID = pgUUID(id)
		default:
			badHistoryRequest(w, fmt.Sprintf("unknown query parameter %q", key))
			return
		}
	}
	if peer == nil {
		badHistoryRequest(w, "peer_id is required")
		return
	}
	q := New(h.Pool)
	exists, err := q.FederationPeerExistsForFieldMapping(r.Context(), pgUUID(*peer))
	if err != nil {
		h.mappingFailure(w, r, "list", err)
		return
	}
	if !exists {
		writeImportJSON(w, http.StatusNotFound, openapi.Error{Error: "no such peer"})
		return
	}
	params.PeerID = pgUUID(*peer)
	params.Lim = int32(limit + 1)
	rows, err := q.ListFieldMappingApprovals(r.Context(), params)
	if err != nil {
		h.mappingFailure(w, r, "list", err)
		return
	}
	page := openapi.FieldMappingApprovalPage{Items: make([]openapi.FieldMappingApproval, 0, limit)}
	for i, row := range rows {
		if i == limit {
			last := rows[limit-1]
			c := encodeMappingCursor(last.FieldCode, last.ApprovedAt.Time, uuid.UUID(last.ID.Bytes))
			page.NextCursor = &c
			break
		}
		item, err := fieldMappingToAPI(approvalOfRow(GetFieldMappingApprovalRow(row)), row.SuccessorID)
		if err != nil {
			h.mappingFailure(w, r, "list", err)
			return
		}
		page.Items = append(page.Items, item)
	}
	writeImportJSON(w, http.StatusOK, page)
}
