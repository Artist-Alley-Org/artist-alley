// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

package moderationreports

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"

	"github.com/google/uuid"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/auth"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/openapi"
)

const capSystemAdmin = "system.admin"

var (
	unauthorized  = openapi.UnauthorizedJSONResponse{Error: "authentication required"}
	adminRequired = openapi.ForbiddenJSONResponse{Error: "system.admin capability required"}
	// The 404s are the read endpoints' own answers (getReceivedPost and
	// getReceivedAsset), so a report says nothing more about a record the
	// caller cannot read.
	postNotFound   = openapi.NotFoundJSONResponse{Error: "received post not found"}
	assetNotFound  = openapi.NotFoundJSONResponse{Error: "received asset not found"}
	reportNotFound = openapi.NotFoundJSONResponse{Error: "report not found"}
	decidedOther   = openapi.ConflictJSONResponse{Error: "report already has the other decision"}
)

// Handler serves the report endpoints (#73): the reporter's
// reportReceivedPost and reportReceivedAsset, and the administrators'
// listFederationReports and decideFederationReport.
type Handler struct {
	Service *Service
}

// response is every answer of these endpoints: always no-store.
type response struct {
	status int
	body   any
}

func (r response) write(w http.ResponseWriter) error {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(r.status)
	return json.NewEncoder(w).Encode(r.body)
}

func (r response) VisitReportReceivedPostResponse(w http.ResponseWriter) error  { return r.write(w) }
func (r response) VisitReportReceivedAssetResponse(w http.ResponseWriter) error { return r.write(w) }
func (r response) VisitListFederationReportsResponse(w http.ResponseWriter) error {
	return r.write(w)
}
func (r response) VisitDecideFederationReportResponse(w http.ResponseWriter) error {
	return r.write(w)
}

// ReportReceivedPost records the caller's report of received post req.Id.
func (h *Handler) ReportReceivedPost(ctx context.Context, req openapi.ReportReceivedPostRequestObject) (openapi.ReportReceivedPostResponseObject, error) {
	return h.submit(ctx, TargetReceivedPost, uuid.UUID(req.Id), req.Body, postNotFound)
}

// ReportReceivedAsset records the caller's report of received asset req.Id.
func (h *Handler) ReportReceivedAsset(ctx context.Context, req openapi.ReportReceivedAssetRequestObject) (openapi.ReportReceivedAssetResponseObject, error) {
	return h.submit(ctx, TargetReceivedAsset, uuid.UUID(req.Id), req.Body, assetNotFound)
}

func (h *Handler) submit(ctx context.Context, kind TargetKind, id uuid.UUID, body *openapi.FederationReportRequest, notFound openapi.NotFoundJSONResponse) (response, error) {
	caller := auth.IdentityFromContext(ctx)
	if caller == nil || caller.UserRef <= 0 {
		return response{http.StatusUnauthorized, unauthorized}, nil
	}
	if body == nil {
		return response{http.StatusBadRequest, openapi.Error{Error: "a report needs a category"}}, nil
	}
	reportID, ok, err := h.Service.Submit(ctx, caller.UserRef, kind, id, Category(body.Category), body.Note)
	switch {
	case errors.Is(err, ErrInvalidCategory):
		return response{http.StatusBadRequest, openapi.Error{Error: "category must be one of spam, harassment, unsafe_content, rights_violation, other"}}, nil
	case errors.Is(err, ErrInvalidNote):
		return response{http.StatusBadRequest, openapi.Error{Error: "note must be plain text of at most 1000 characters"}}, nil
	case err != nil:
		return response{}, err
	case !ok:
		return response{http.StatusNotFound, notFound}, nil
	}
	return response{http.StatusOK, openapi.FederationReportReceipt{Id: reportID, State: openapi.FederationReportReceiptState(StateOpen)}}, nil
}

// admin is the caller when it holds system.admin itself; no other
// capability opens the queue.
func admin(ctx context.Context) (*auth.Identity, *response) {
	caller := auth.IdentityFromContext(ctx)
	if caller == nil || caller.UserRef <= 0 {
		return nil, &response{http.StatusUnauthorized, unauthorized}
	}
	if !caller.Can(capSystemAdmin) {
		return nil, &response{http.StatusForbidden, adminRequired}
	}
	return caller, nil
}

// ListFederationReports answers one page of the administrators' queue.
func (h *Handler) ListFederationReports(ctx context.Context, req openapi.ListFederationReportsRequestObject) (openapi.ListFederationReportsResponseObject, error) {
	if _, refused := admin(ctx); refused != nil {
		return *refused, nil
	}
	states := []State{StateOpen}
	if req.Params.State != nil {
		switch *req.Params.State {
		case openapi.ListFederationReportsParamsStateOpen:
		case openapi.ListFederationReportsParamsStateProcessed:
			states = []State{StateResolved, StateDismissed}
		case openapi.ListFederationReportsParamsStateResolved:
			states = []State{StateResolved}
		case openapi.ListFederationReportsParamsStateDismissed:
			states = []State{StateDismissed}
		default:
			return response{http.StatusBadRequest, openapi.Error{Error: "unknown state"}}, nil
		}
	}
	limit := 50
	if req.Params.Limit != nil {
		limit = *req.Params.Limit
	}
	cursor := ""
	if req.Params.Cursor != nil {
		cursor = *req.Params.Cursor
	}
	items, next, err := h.Service.List(ctx, states, limit, cursor)
	if errors.Is(err, ErrInvalidCursor) {
		return response{http.StatusBadRequest, openapi.Error{Error: "invalid cursor"}}, nil
	}
	if err != nil {
		return nil, err
	}
	out := openapi.FederationReportList{Items: make([]openapi.FederationReport, 0, len(items))}
	for _, r := range items {
		out.Items = append(out.Items, toAPI(r))
	}
	if next != "" {
		out.NextCursor = &next
	}
	return response{http.StatusOK, out}, nil
}

// DecideFederationReport resolves or dismisses an open report, once.
func (h *Handler) DecideFederationReport(ctx context.Context, req openapi.DecideFederationReportRequestObject) (openapi.DecideFederationReportResponseObject, error) {
	caller, refused := admin(ctx)
	if refused != nil {
		return *refused, nil
	}
	if req.Body == nil {
		return response{http.StatusBadRequest, openapi.Error{Error: "decision must be resolved or dismissed"}}, nil
	}
	rep, outcome, err := h.Service.Decide(ctx, caller.UserRef, uuid.UUID(req.Id), State(req.Body.Decision))
	if errors.Is(err, ErrInvalidDecision) {
		return response{http.StatusBadRequest, openapi.Error{Error: "decision must be resolved or dismissed"}}, nil
	}
	if err != nil {
		return nil, err
	}
	switch outcome {
	case NotFound:
		return response{http.StatusNotFound, reportNotFound}, nil
	case Conflict:
		return response{http.StatusConflict, decidedOther}, nil
	}
	return response{http.StatusOK, toAPI(rep)}, nil
}

func toAPI(r Report) openapi.FederationReport {
	return openapi.FederationReport{
		Id:                r.ID,
		TargetKind:        openapi.FederationReportTargetKind(r.TargetKind),
		TargetId:          r.TargetID,
		PeerId:            r.PeerID,
		PeerDisplayName:   r.PeerDisplayName,
		Category:          openapi.FederationReportCategory(r.Category),
		Note:              r.Note,
		State:             openapi.FederationReportState(r.State),
		CreatedAt:         r.CreatedAt,
		ReporterUsername:  r.ReporterUsername,
		DecidedAt:         r.DecidedAt,
		DecidedByUsername: r.DecidedByUsername,
	}
}
