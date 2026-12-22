// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

package receivedassets

// The HTTP side of a holder's canvas annotation of a received asset (#1578):
// POST /federation/received-assets/{id}/annotations, over the reviewed
// service (AnnotateReceivedAsset), and the detail's can_annotate affordance.

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/auth"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/openapi"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/visibility"
)

// maxAnnotationBytes is the protocol's bound on an annotation's text in
// UTF-8 bytes (spec v1 §17.5).
const maxAnnotationBytes = 4096

// annotationLanguage is the request's language rule, the protocol's BCP 47
// tag shape without its "none" (federation's languageTagPattern).
var annotationLanguage = regexp.MustCompile(`^[a-zA-Z]{2,8}(-[a-zA-Z0-9]{1,8})*$`)

func annotationBadRequest(msg string) openapi.CreateReceivedAssetAnnotation400JSONResponse {
	return openapi.CreateReceivedAssetAnnotation400JSONResponse{BadRequestJSONResponse: openapi.BadRequestJSONResponse{Error: msg}}
}

// CreateReceivedAssetAnnotation records the caller's new canvas annotation
// of the asset received record id is a version of, for the outbox to send to
// the record's own peer (#1578).
//
// The gate order is CreateReceivedAssetComment's: 401 anonymous, 403
// without posts.comment (system.admin also passes), 400 for the request's
// own faults (no body, a text blank once trimmed or over 4096 UTF-8 bytes,
// an unknown motivation, a language that is not a BCP 47 tag, a rectangle
// with a negative offset or an empty size), then the two known transport
// checks, before anything is recorded (sealedRouteReady: this instance can
// seal, and the record's peer is enabled, connected and advertises
// end-to-end encryption; an annotation is sealed or not sent, so one that
// could not be dispatched on that route is not recorded), then
// AnnotateReceivedAsset in its recording transaction. Every refusal of the
// transport, the record, the grant (annotate scope or above), the peer or
// the media is the same opaque 404 as getReceivedAsset, which never says
// which prerequisite failed; a rectangle outside the original's measured
// size or on an unmeasured original is 400. Nothing about the target comes
// from the request. 202 answers the recorded activity's id and "recorded":
// recorded on this instance for asynchronous dispatch, nothing about
// sending, delivery or acceptance (a missing recipient key, or a change
// after this answer, is still refused at send). Every answer is no-store
// (the route group's NoStore, and the 202's own header).
func (h *Handler) CreateReceivedAssetAnnotation(ctx context.Context, req openapi.CreateReceivedAssetAnnotationRequestObject) (openapi.CreateReceivedAssetAnnotationResponseObject, error) {
	caller := auth.IdentityFromContext(ctx)
	if caller == nil || caller.UserRef <= 0 {
		return openapi.CreateReceivedAssetAnnotation401JSONResponse{UnauthorizedJSONResponse: unauthorized()}, nil
	}
	if !caller.Can(capPostsComment) && !caller.Can(capSystemAdmin) {
		return openapi.CreateReceivedAssetAnnotation403JSONResponse{ForbiddenJSONResponse: openapi.ForbiddenJSONResponse{Error: "posts.comment capability required"}}, nil
	}
	if req.Body == nil {
		return annotationBadRequest("missing body"), nil
	}
	in, msg := annotationInputFrom(*req.Body)
	if msg != "" {
		return annotationBadRequest(msg), nil
	}
	id := uuid.UUID(req.Id)
	ready, err := h.sealedRouteReady(ctx, id)
	if err != nil {
		return nil, err
	}
	if !ready {
		return openapi.CreateReceivedAssetAnnotation404JSONResponse{NotFoundJSONResponse: notFound()}, nil
	}
	uri, err := h.AnnotateReceivedAsset(ctx, id, in)
	switch {
	case errors.Is(err, ErrAnnotationUnauthenticated):
		return openapi.CreateReceivedAssetAnnotation401JSONResponse{UnauthorizedJSONResponse: unauthorized()}, nil
	case errors.Is(err, ErrAnnotationForbidden):
		return openapi.CreateReceivedAssetAnnotation403JSONResponse{ForbiddenJSONResponse: openapi.ForbiddenJSONResponse{Error: "posts.comment capability required"}}, nil
	case errors.Is(err, ErrAnnotationNotFound):
		return openapi.CreateReceivedAssetAnnotation404JSONResponse{NotFoundJSONResponse: notFound()}, nil
	case errors.Is(err, ErrAnnotationInvalid):
		return annotationBadRequest(annotationInvalidMessage(err)), nil
	case err != nil:
		return nil, err
	}
	return openapi.CreateReceivedAssetAnnotation202JSONResponse{
		Body:    openapi.ReceivedAssetAnnotationRecorded{ReceivedAssetId: id, ActivityUri: uri, Status: openapi.Recorded},
		Headers: openapi.CreateReceivedAssetAnnotation202ResponseHeaders{CacheControl: noStore()},
	}, nil
}

// annotationInputFrom validates a request's annotation, as the create and
// the author's revision (own_annotation_http.go) both take it: the text
// trimmed, then 1 to 4096 bytes of UTF-8; a known motivation; a BCP 47
// language tag of at most 35 characters; a rectangle with non-negative
// offsets and a positive size. msg is the 400 text of the first fault, ""
// when there is none.
func annotationInputFrom(body openapi.ReceivedAssetAnnotationCreate) (in AnnotationInput, msg string) {
	text := strings.TrimSpace(body.Body)
	if text == "" {
		return AnnotationInput{}, "body is required"
	}
	if len(text) > maxAnnotationBytes {
		return AnnotationInput{}, "body is too long"
	}
	in = AnnotationInput{Text: text}
	if m := body.Motivation; m != nil {
		if !m.Valid() {
			return AnnotationInput{}, "unknown motivation"
		}
		in.Motivation = string(*m)
	}
	if l := body.Language; l != nil {
		if !annotationLanguage.MatchString(*l) || len(*l) > 35 {
			return AnnotationInput{}, "language must be a BCP 47 tag"
		}
		in.Language = *l
	}
	if r := body.Region; r != nil {
		if r.X < 0 || r.Y < 0 || r.W < 1 || r.H < 1 {
			return AnnotationInput{}, "region needs non-negative x and y and a positive w and h"
		}
		in.Region = &AnnotationRegion{X: r.X, Y: r.Y, W: r.W, H: r.H}
	}
	return in, ""
}

// annotationInvalidMessage is the 400 text for a refusal of the request
// itself: the service's reason, without its package prefix.
func annotationInvalidMessage(err error) string {
	msg := err.Error()
	if i := strings.LastIndex(msg, "invalid annotation: "); i >= 0 {
		return msg[i+len("invalid annotation: "):]
	}
	return "invalid annotation"
}

// sealedRouteReady reports the two transport facts this instance knows
// before an annotation of received record id is recorded (#1578): it can
// seal a delivery now (SealedTransport) and the record's own peer is
// enabled, connected and advertises end-to-end encryption (PeerSealable,
// from its stored capabilities). The peer is read from the record by a plain
// read, no lock and no rule: who may annotate is AuthorizeAnnotation's
// decision, in its own transaction, and a record that does not exist is
// simply not ready. Either hook unwired is not ready. No remote key is
// fetched; a recipient without a key, and any change after this check, are
// refused at send by the delivery worker.
func (h *Handler) sealedRouteReady(ctx context.Context, id uuid.UUID) (bool, error) {
	if h.SealedTransport == nil || h.PeerSealable == nil || !h.SealedTransport() {
		return false, nil
	}
	var peer uuid.UUID
	err := h.Pool.QueryRow(ctx, `SELECT peer_id FROM federation_received_assets WHERE id = $1`, id).Scan(&peer)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("receivedassets: annotation route: %w", err)
	}
	return h.PeerSealable(ctx, peer), nil
}

// canAnnotate is the detail view's annotation affordance (#1578): whether
// the signed-in caller may open the annotation composer for received record
// id now. It is never a permission of its own: CreateReceivedAssetAnnotation
// rechecks everything atomically. True only when the caller holds
// posts.comment (or system.admin), ReadableAnnotationTarget, run in its own
// read-only repeatable-read snapshot with the request's mature viewer,
// allows it, this instance can seal deliveries (SealedTransport) and the
// record's peer advertises end-to-end encryption (PeerSealable). Either
// transport answer unwired means false. No remote key is fetched.
func (h *Handler) canAnnotate(ctx context.Context, id uuid.UUID) (bool, error) {
	caller := auth.IdentityFromContext(ctx)
	if caller == nil || caller.UserRef <= 0 || (!caller.Can(capPostsComment) && !caller.Can(capSystemAdmin)) {
		return false, nil
	}
	if h.SealedTransport == nil || h.PeerSealable == nil || !h.SealedTransport() {
		return false, nil
	}
	var peer uuid.UUID
	allowed := false
	err := pgx.BeginTxFunc(ctx, h.Pool, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}, func(tx pgx.Tx) error {
		t, ok, err := ReadableAnnotationTarget(ctx, tx, caller.UserRef, id, visibility.MatureFromContext(ctx), caller.Can(capSystemAdmin))
		allowed, peer = ok, t.PeerID
		return err
	})
	if err != nil {
		return false, err
	}
	return allowed && h.PeerSealable(ctx, peer), nil
}
