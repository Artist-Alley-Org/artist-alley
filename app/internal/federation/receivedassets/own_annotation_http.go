// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

package receivedassets

// The author's own annotation routes (#1578), under
// /federation/received-asset-contributions/annotations: the list, one
// annotation, its revision (PATCH) and its withdrawal (DELETE), each named by
// the create's local activity id (own_annotation.go). Revising and
// withdrawing go through the lifecycle recorder (annotation_lifecycle.go),
// which locks and checks the same create again and binds everything to it.
// Every answer, refusals included, is no-store (the route group's NoStore,
// and the 200, 202 and 204 headers).

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/activities/emit"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/auth"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/peer"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/openapi"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/visibility"
)

// ownActor answers the signed-in caller (nil for none) and the actor URI
// this instance gives that user now, the actor an own annotation's create
// must carry; errNoBaseURL, with the caller, when no public base URL is
// configured.
func (h *Handler) ownActor(ctx context.Context) (*auth.Identity, string, error) {
	caller := auth.IdentityFromContext(ctx)
	if caller == nil || caller.UserRef <= 0 {
		return nil, "", nil
	}
	if h.SiteBaseURL == nil {
		return caller, "", errNoBaseURL
	}
	base := h.SiteBaseURL(ctx)
	if base == "" {
		return caller, "", errNoBaseURL
	}
	return caller, emit.ActorContext{UserRef: caller.UserRef, Username: caller.Username, BaseURL: base}.URI(), nil
}

// peerSealableIn reads, inside tx, whether peer peerID is enabled, connected
// and advertises end-to-end encryption in its stored capabilities, with the
// same rule the route's PeerSealable applies (peer.CapabilitySet.SupportsE2E
// over the stored set). It uses tx's own connection and snapshot, never a
// second one, and fetches nothing.
func peerSealableIn(ctx context.Context, tx pgx.Tx, peerID uuid.UUID) (bool, error) {
	var enabled bool
	var status string
	var caps peer.CapabilitySet
	err := tx.QueryRow(ctx, `SELECT enabled, status, capabilities FROM federation_peers WHERE id = $1`, peerID).Scan(&enabled, &status, &caps)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("receivedassets: own annotation peer: %w", err)
	}
	return enabled && status == string(federation.PeerStatusConnected) && caps.SupportsE2E(), nil
}

// originalReadableIn reads, inside tx, whether caller may receive the
// original of received record id now (OriginalReadableSQL, the rule the
// original route and the manifest apply).
func originalReadableIn(ctx context.Context, tx pgx.Tx, caller int64, id uuid.UUID) (bool, error) {
	var readable bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM federation_received_assets r
		 WHERE r.id = $2 AND `+OriginalReadableSQL("r", "$1")+`)`, caller, id).Scan(&readable); err != nil {
		return false, fmt.Errorf("receivedassets: own annotation original: %w", err)
	}
	return readable, nil
}

// ownAnnotationItem shapes o for its author (openapi.OwnReceivedAssetAnnotation),
// inside the read-only transaction tx and on its connection alone: the
// annotation as last recorded unless withdrawn, the received record only
// while the caller can view it, and whether a revision would be recorded now
// (the revision's own checks, read without a lock: the capability, this
// instance's sealing, the peer's stored end-to-end capability
// (peerSealableIn), ReadableAnnotationTarget on the create's record with the
// create's peer, asset, recipient and media). The original's measured size
// is given only then, and only when the caller may also receive that
// original (originalReadableIn): a caller who may revise the text but not
// see the original is offered no rectangle.
func (h *Handler) ownAnnotationItem(ctx context.Context, tx pgx.Tx, caller *auth.Identity, o OwnAnnotation) (openapi.OwnReceivedAssetAnnotation, error) {
	item := openapi.OwnReceivedAssetAnnotation{Id: o.ID, RecordedAt: o.RecordedAt, Revision: o.Revision, Withdrawn: o.Withdrawn}
	if o.Withdrawn || o.Annotation == nil {
		return item, nil
	}
	a := o.Annotation
	body, motivation := a.Body.Value, a.Motivation
	item.Body, item.Motivation = &body, &motivation
	if a.Body.Language != "" {
		language := a.Body.Language
		item.Language = &language
	}
	if sel := a.Target.Selector; sel != nil {
		if x, y, w, hh, ok := federation.ArchivalXYWH(sel.Value); ok {
			item.Region = &openapi.ReceivedAssetAnnotationRegion{X: int64(x), Y: int64(y), W: int64(w), H: int64(hh)}
		}
	}
	if _, viewable, err := readViewable(ctx, tx, caller.UserRef, o.RecordID); err != nil {
		return item, err
	} else if viewable {
		id := o.RecordID
		item.ReceivedAssetId = &id
	}
	admin := caller.Can(capSystemAdmin)
	if !caller.Can(capPostsComment) && !admin {
		return item, nil
	}
	if h.SealedTransport == nil || !h.SealedTransport() {
		return item, nil
	}
	t, ok, err := ReadableAnnotationTarget(ctx, tx, caller.UserRef, o.RecordID, visibility.MatureFromContext(ctx), admin)
	if err != nil {
		return item, err
	}
	if !ok || t.PeerID != o.PeerID || t.OriginAssetURI != o.Object || t.RecipientURI != o.Recipient ||
		t.versionNumber != o.MediaNumber || t.originalHash != o.MediaHash {
		return item, nil
	}
	sealable, err := peerSealableIn(ctx, tx, o.PeerID)
	if err != nil || !sealable {
		return item, err
	}
	item.CanRevise = true
	if t.width == nil || t.height == nil || *t.width <= 0 || *t.height <= 0 {
		return item, nil
	}
	readable, err := originalReadableIn(ctx, tx, caller.UserRef, o.RecordID)
	if err != nil || !readable {
		return item, err
	}
	item.OriginalSize = &openapi.OwnReceivedAssetAnnotationOriginalSize{Width: *t.width, Height: *t.height}
	return item, nil
}

// ListOwnReceivedAssetAnnotations answers the caller's own annotations of
// received assets that are not withdrawn (#1578): 401 anonymous, 400 for a
// limit outside 1 to 200 or a malformed cursor, else a page newest first
// (default 50) with the received-asset list's cursor. Read from one
// read-only repeatable-read transaction; needs no capability.
func (h *Handler) ListOwnReceivedAssetAnnotations(ctx context.Context, req openapi.ListOwnReceivedAssetAnnotationsRequestObject) (openapi.ListOwnReceivedAssetAnnotationsResponseObject, error) {
	caller, actor, err := h.ownActor(ctx)
	if caller == nil {
		return openapi.ListOwnReceivedAssetAnnotations401JSONResponse{UnauthorizedJSONResponse: unauthorized()}, nil
	}
	limit := 50
	if req.Params.Limit != nil {
		limit = *req.Params.Limit
	}
	if limit < 1 || limit > 200 {
		return openapi.ListOwnReceivedAssetAnnotations400JSONResponse{BadRequestJSONResponse: openapi.BadRequestJSONResponse{Error: "limit must be 1 to 200"}}, nil
	}
	if err != nil {
		return nil, err
	}
	afterID := uuid.Nil
	var afterAt *time.Time
	if req.Params.Cursor != nil && *req.Params.Cursor != "" {
		at, id, err := decodeCursor(*req.Params.Cursor)
		if err != nil {
			return openapi.ListOwnReceivedAssetAnnotations400JSONResponse{BadRequestJSONResponse: openapi.BadRequestJSONResponse{Error: "invalid cursor"}}, nil
		}
		afterAt, afterID = &at, id
	}
	out := openapi.OwnReceivedAssetAnnotationList{Items: []openapi.OwnReceivedAssetAnnotation{}}
	err = pgx.BeginTxFunc(ctx, h.Pool, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}, func(tx pgx.Tx) error {
		found, err := OwnAnnotations(ctx, tx, caller.UserRef, actor, afterAt, afterID, limit+1)
		if err != nil {
			return err
		}
		for i, o := range found {
			if i == limit {
				next := encodeCursor(found[i-1].RecordedAt, found[i-1].ID)
				out.NextCursor = &next
				break
			}
			item, err := h.ownAnnotationItem(ctx, tx, caller, o)
			if err != nil {
				return err
			}
			out.Items = append(out.Items, item)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return openapi.ListOwnReceivedAssetAnnotations200JSONResponse{Body: out,
		Headers: openapi.ListOwnReceivedAssetAnnotations200ResponseHeaders{CacheControl: noStore()}}, nil
}

// GetOwnReceivedAssetAnnotation answers the caller's own annotation record
// id as an item of the list, a withdrawn one with its status only: 401
// anonymous, the same 404 for anything that is not the caller's own
// annotation record. Read-only; needs no capability.
func (h *Handler) GetOwnReceivedAssetAnnotation(ctx context.Context, req openapi.GetOwnReceivedAssetAnnotationRequestObject) (openapi.GetOwnReceivedAssetAnnotationResponseObject, error) {
	caller, actor, err := h.ownActor(ctx)
	if caller == nil {
		return openapi.GetOwnReceivedAssetAnnotation401JSONResponse{UnauthorizedJSONResponse: unauthorized()}, nil
	}
	if err != nil {
		return nil, err
	}
	var item openapi.OwnReceivedAssetAnnotation
	found := false
	err = pgx.BeginTxFunc(ctx, h.Pool, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}, func(tx pgx.Tx) error {
		o, ok, err := ReadOwnAnnotation(ctx, tx, caller.UserRef, actor, uuid.UUID(req.Id))
		if err != nil || !ok {
			return err
		}
		found = true
		item, err = h.ownAnnotationItem(ctx, tx, caller, o)
		return err
	})
	if err != nil {
		return nil, err
	}
	if !found {
		return openapi.GetOwnReceivedAssetAnnotation404JSONResponse{NotFoundJSONResponse: notFound()}, nil
	}
	return openapi.GetOwnReceivedAssetAnnotation200JSONResponse{Body: item,
		Headers: openapi.GetOwnReceivedAssetAnnotation200ResponseHeaders{CacheControl: noStore()}}, nil
}

// ownAnnotationTarget finds, in its own read-only transaction, the create
// and received record the caller's own annotation record id names. ok false
// for anything that is not the caller's own annotation record.
// regionLocked is true when, in that snapshot, the caller could revise the
// annotation (ReadableAnnotationTarget on the create's record, with its
// peer, asset, recipient and media) but may not receive the record's
// original (originalReadableIn): the rectangle must then stay as recorded.
// Anything else that refuses a revision is left to the recorder.
func (h *Handler) ownAnnotationTarget(ctx context.Context, caller *auth.Identity, actor string, id uuid.UUID) (o OwnAnnotation, ok, regionLocked bool, err error) {
	err = pgx.BeginTxFunc(ctx, h.Pool, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}, func(tx pgx.Tx) error {
		var err error
		if o, ok, err = ReadOwnAnnotation(ctx, tx, caller.UserRef, actor, id); err != nil || !ok || o.Withdrawn {
			return err
		}
		t, revisable, err := ReadableAnnotationTarget(ctx, tx, caller.UserRef, o.RecordID, visibility.MatureFromContext(ctx), caller.Can(capSystemAdmin))
		if err != nil || !revisable || t.PeerID != o.PeerID || t.OriginAssetURI != o.Object || t.RecipientURI != o.Recipient ||
			t.versionNumber != o.MediaNumber || t.originalHash != o.MediaHash {
			return err
		}
		readable, err := originalReadableIn(ctx, tx, caller.UserRef, o.RecordID)
		regionLocked = !readable
		return err
	})
	return o, ok, regionLocked, err
}

// sameRegion reports whether a requested rectangle is the one a recorded
// annotation has (both none, or the same xywh= values).
func sameRegion(a *federation.ArchivalAnnotation, r *AnnotationRegion) bool {
	var sel *federation.ArchivalAnnotationSelector
	if a != nil {
		sel = a.Target.Selector
	}
	if sel == nil || r == nil {
		return sel == nil && r == nil
	}
	x, y, w, hh, ok := federation.ArchivalXYWH(sel.Value)
	return ok && int64(x) == r.X && int64(y) == r.Y && int64(w) == r.W && int64(hh) == r.H
}

// ReviseOwnReceivedAssetAnnotation records the caller's revision of their own
// annotation record id (ReviseReceivedAssetAnnotation, with the create the
// record names and the request's expected revision): 401 anonymous, 403
// without posts.comment (or system.admin), 400 for the request's own faults,
// 409 when the expected revision is not the newest recorded one, the same
// 404 for anything else that refuses (not the caller's own record, withdrawn,
// or not revisable now), else 202 with the recorded revision.
func (h *Handler) ReviseOwnReceivedAssetAnnotation(ctx context.Context, req openapi.ReviseOwnReceivedAssetAnnotationRequestObject) (openapi.ReviseOwnReceivedAssetAnnotationResponseObject, error) {
	caller, actor, err := h.ownActor(ctx)
	if caller == nil {
		return openapi.ReviseOwnReceivedAssetAnnotation401JSONResponse{UnauthorizedJSONResponse: unauthorized()}, nil
	}
	if !caller.Can(capPostsComment) && !caller.Can(capSystemAdmin) {
		return openapi.ReviseOwnReceivedAssetAnnotation403JSONResponse{ForbiddenJSONResponse: openapi.ForbiddenJSONResponse{Error: "posts.comment capability required"}}, nil
	}
	badRequest := func(msg string) openapi.ReviseOwnReceivedAssetAnnotationResponseObject {
		return openapi.ReviseOwnReceivedAssetAnnotation400JSONResponse{BadRequestJSONResponse: openapi.BadRequestJSONResponse{Error: msg}}
	}
	if req.Body == nil {
		return badRequest("missing body"), nil
	}
	if req.Body.ExpectedRevision < 1 {
		return badRequest("expected_revision must be 1 or more"), nil
	}
	in, msg := annotationInputFrom(req.Body.Annotation)
	if msg != "" {
		return badRequest(msg), nil
	}
	if err != nil {
		return nil, err
	}
	notFoundAnswer := openapi.ReviseOwnReceivedAssetAnnotation404JSONResponse{NotFoundJSONResponse: notFound()}
	o, found, regionLocked, err := h.ownAnnotationTarget(ctx, caller, actor, uuid.UUID(req.Id))
	if err != nil {
		return nil, err
	}
	if !found {
		return notFoundAnswer, nil
	}
	// The rectangle belongs to the original: a caller who could revise but
	// may not receive the original now keeps the one already recorded (or
	// the whole image) and cannot set, move or drop it, so a revision never
	// widens or re-aims the target on media the caller cannot see. Every
	// other refusal (not revisable now, withdrawn) is the recorder's.
	if regionLocked && !sameRegion(o.Annotation, in.Region) {
		return badRequest("the region can be changed only while the original is readable here"), nil
	}
	got, err := h.ReviseReceivedAssetAnnotation(ctx, o.RecordID, AnnotationRevision{Create: o.URI, ExpectedRevision: req.Body.ExpectedRevision, Annotation: in})
	switch {
	case errors.Is(err, ErrAnnotationUnauthenticated):
		return openapi.ReviseOwnReceivedAssetAnnotation401JSONResponse{UnauthorizedJSONResponse: unauthorized()}, nil
	case errors.Is(err, ErrAnnotationForbidden):
		return openapi.ReviseOwnReceivedAssetAnnotation403JSONResponse{ForbiddenJSONResponse: openapi.ForbiddenJSONResponse{Error: "posts.comment capability required"}}, nil
	case errors.Is(err, ErrAnnotationRevisionConflict):
		return openapi.ReviseOwnReceivedAssetAnnotation409JSONResponse{ConflictJSONResponse: openapi.ConflictJSONResponse{
			Error: "the annotation changed since that revision; read it again"}}, nil
	case errors.Is(err, ErrAnnotationNotFound), errors.Is(err, ErrAnnotationWithdrawn):
		return notFoundAnswer, nil
	case errors.Is(err, ErrAnnotationInvalid):
		return badRequest(annotationInvalidMessage(err)), nil
	case err != nil:
		return nil, err
	}
	return openapi.ReviseOwnReceivedAssetAnnotation202JSONResponse{
		Body:    openapi.OwnReceivedAssetAnnotationRevised{Id: o.ID, Revision: got.Revision, ActivityUri: got.ActivityURI},
		Headers: openapi.ReviseOwnReceivedAssetAnnotation202ResponseHeaders{CacheControl: noStore()},
	}, nil
}

// WithdrawOwnReceivedAssetAnnotation records the withdrawal of the caller's
// own annotation record id (WithdrawReceivedAssetAnnotation, with the create
// the record names): 401 anonymous, else the same 204 whether it was
// recorded now, before, or the id is not the caller's own annotation record.
// Recording one needs the activities writer and the public base URL; when a
// matching record cannot be withdrawn, nothing is recorded and the request
// fails.
func (h *Handler) WithdrawOwnReceivedAssetAnnotation(ctx context.Context, req openapi.WithdrawOwnReceivedAssetAnnotationRequestObject) (openapi.WithdrawOwnReceivedAssetAnnotationResponseObject, error) {
	caller, actor, err := h.ownActor(ctx)
	if caller == nil {
		return openapi.WithdrawOwnReceivedAssetAnnotation401JSONResponse{UnauthorizedJSONResponse: unauthorized()}, nil
	}
	if err != nil {
		return nil, err
	}
	done := openapi.WithdrawOwnReceivedAssetAnnotation204Response{Headers: openapi.WithdrawOwnReceivedAssetAnnotation204ResponseHeaders{CacheControl: noStore()}}
	o, found, _, err := h.ownAnnotationTarget(ctx, caller, actor, uuid.UUID(req.Id))
	if err != nil {
		return nil, err
	}
	if !found || o.Withdrawn {
		return done, nil
	}
	if _, err := h.WithdrawReceivedAssetAnnotation(ctx, o.RecordID, o.URI); err != nil && !errors.Is(err, ErrAnnotationNotFound) {
		return nil, err
	}
	return done, nil
}
