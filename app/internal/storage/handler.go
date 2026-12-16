// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

package storage

import (
	"context"
	"errors"
	"log/slog"
	"strconv"
	"strings"

	"github.com/google/uuid"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/auth"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/openapi"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/provenance"
)

// PinSubjectTypeUser is the canonical pin subject for "this upload
// belongs to the uploading user". The asset entity handler swaps this
// out for `asset:<uuid>` once an asset is created on top of the bytes.
const PinSubjectTypeUser = "user"

// Handler implements the storage byte-plane slice of
// openapi.StrictServerInterface:
//
//	POST /storage/objects
//	GET  /storage/objects/{hash}
//	GET  /storage/objects/{hash}/variants/{variant}
//
// Asset-entity endpoints (`/assets`) live in the assets package and
// reach the storage layer through Service, not through this handler.
//
// GET /storage/objects/{hash} reads an object's original bytes by its
// content hash. Which caller may do that is a resource question (ADR 0008:
// permission checks happen at the resource layer), so it is decided by
// ReadGate, which the HTTP wiring supplies; this package holds no resource
// rule. Every full and range read asks it first.
//
// GET /storage/objects/{hash}/variants/{variant} is unavailable: it has
// never served a variant (#1575), and a signed-in caller always gets its
// 404, before any gate or backend read. Variants are read through the
// asset-addressed routes, which decide per asset.
type Handler struct {
	Service  *Service
	Logger   *slog.Logger
	ReadGate ReadGate
}

// ReadGate reports whether the signed-in caller in ctx may read the
// original bytes of object hash by its hash. It is asked before any byte is
// read, for full and range reads alike. false, an error, or no gate at all
// is the same 404 as an object this server does not have.
type ReadGate func(ctx context.Context, hash string) (bool, error)

// NewHandler binds the HTTP handler to a storage Service and the gate
// that decides by-hash reads. A nil gate refuses every by-hash read.
func NewHandler(svc *Service, logger *slog.Logger, gate ReadGate) *Handler {
	return &Handler{Service: svc, Logger: logger, ReadGate: gate}
}

// UploadStorageObject implements POST /storage/objects.
func (h *Handler) UploadStorageObject(
	ctx context.Context,
	req openapi.UploadStorageObjectRequestObject,
) (openapi.UploadStorageObjectResponseObject, error) {
	id := auth.IdentityFromContext(ctx)
	if id == nil {
		return openapi.UploadStorageObject401JSONResponse{
			UnauthorizedJSONResponse: openapi.UnauthorizedJSONResponse{Error: "authentication required"},
		}, nil
	}
	if req.Body == nil {
		return openapi.UploadStorageObject500JSONResponse{
			InternalErrorJSONResponse: openapi.InternalErrorJSONResponse{Error: "missing request body"},
		}, nil
	}

	// #1595: the file name this request carried, reduced to a safe base
	// name BEFORE any byte is read, so a malformed claim stores nothing.
	// Absent means unknown. The supplied value is never logged or echoed:
	// it may be a path.
	var basename *string
	if req.Params.XOriginalFilename != nil {
		name, err := provenance.FromUploadHeader(*req.Params.XOriginalFilename)
		if err != nil {
			return openapi.UploadStorageObject400JSONResponse{
				BadRequestJSONResponse: openapi.BadRequestJSONResponse{Error: "X-Original-Filename is not a safe file name"},
			}, nil
		}
		basename = &name
	}

	contentType := "application/octet-stream"
	if req.Params.XContentType != nil && *req.Params.XContentType != "" {
		contentType = *req.Params.XContentType
	}

	pin := PinRef{
		SubjectType: PinSubjectTypeUser,
		SubjectID:   strconv.FormatInt(id.UserRef, 10),
	}

	result, err := h.Service.UploadOriginal(ctx, req.Body, contentType, pin)
	if err != nil {
		h.Logger.LogAttrs(ctx, slog.LevelError, "storage.upload.error",
			slog.Int64("user_ref", id.UserRef),
			slog.String("err", err.Error()),
		)
		return openapi.UploadStorageObject500JSONResponse{
			InternalErrorJSONResponse: openapi.InternalErrorJSONResponse{Error: "could not store upload"},
		}, nil
	}

	// The receipt is this upload's own (#1595): the stored object and its
	// pins are shared by every upload of these bytes, the name is not.
	receipt, err := h.Service.IssueUploadReceipt(ctx, id.UserRef, result.Hash, basename)
	if err != nil {
		h.Logger.LogAttrs(ctx, slog.LevelError, "storage.upload.receipt_error",
			slog.Int64("user_ref", id.UserRef),
			slog.String("err", err.Error()),
		)
		return openapi.UploadStorageObject500JSONResponse{
			InternalErrorJSONResponse: openapi.InternalErrorJSONResponse{Error: "could not store upload"},
		}, nil
	}
	// Conversions, not the generated constants: oapi-codegen names those
	// constants by collision, so they can be renamed by an unrelated enum.
	source := openapi.UploadResultOriginalBasenameSource(provenance.SourceUnknown)
	if basename != nil {
		source = openapi.UploadResultOriginalBasenameSource(provenance.SourceUploadRequest)
	}

	return openapi.UploadStorageObject201JSONResponse(openapi.UploadResult{
		Hash:                   result.Hash,
		Size:                   result.Size,
		ContentType:            result.ContentType,
		Deduped:                result.Deduped,
		PinSubjectType:         result.Pin.SubjectType,
		PinSubjectId:           result.Pin.SubjectID,
		UploadReceipt:          uuid.UUID(receipt.Bytes).String(),
		OriginalBasename:       basename,
		OriginalBasenameSource: source,
	}), nil
}

// DownloadStorageObject implements GET /storage/objects/{hash}.
func (h *Handler) DownloadStorageObject(
	ctx context.Context,
	req openapi.DownloadStorageObjectRequestObject,
) (openapi.DownloadStorageObjectResponseObject, error) {
	id := auth.IdentityFromContext(ctx)
	if id == nil {
		return openapi.DownloadStorageObject401JSONResponse{
			UnauthorizedJSONResponse: openapi.UnauthorizedJSONResponse{Error: "authentication required"},
		}, nil
	}
	if !h.mayRead(ctx, req.Hash) {
		return objectNotFound(), nil
	}
	return h.downloadOriginal(ctx, req.Hash, headerVal(req.Params.Range))
}

// DownloadStorageObjectVariant implements
// GET /storage/objects/{hash}/variants/{variant}, which is unavailable: an
// anonymous caller gets 401 and every signed-in caller the 404, for any
// hash, variant and Range, with no gate, provenance or backend read.
func (h *Handler) DownloadStorageObjectVariant(
	ctx context.Context,
	_ openapi.DownloadStorageObjectVariantRequestObject,
) (openapi.DownloadStorageObjectVariantResponseObject, error) {
	if auth.IdentityFromContext(ctx) == nil {
		return openapi.DownloadStorageObjectVariant401JSONResponse{
			UnauthorizedJSONResponse: openapi.UnauthorizedJSONResponse{Error: "authentication required"},
		}, nil
	}
	return openapi.DownloadStorageObjectVariant404JSONResponse{
		NotFoundJSONResponse: openapi.NotFoundJSONResponse{Error: "object not found"},
	}, nil
}

// --- original download ----------------------------------------------------

// objectNotFound is the original route's 404: an unknown hash, a refused
// read and a missing variant answer exactly this.
func objectNotFound() openapi.DownloadStorageObjectResponseObject {
	return openapi.DownloadStorageObject404JSONResponse{
		NotFoundJSONResponse: openapi.NotFoundJSONResponse{Error: "object not found"},
	}
}

// downloadOriginal streams the original variant of hash: the whole object,
// or one byte range when rangeHeader is a single range it understands.
func (h *Handler) downloadOriginal(
	ctx context.Context,
	hash, rangeHeader string,
) (openapi.DownloadStorageObjectResponseObject, error) {
	offset, length, ok := parseSingleRange(rangeHeader)
	if rangeHeader == "" || !ok {
		body, info, err := h.Service.Download(ctx, hash, VariantOriginal)
		if err != nil {
			if errors.Is(err, ErrNotFound) {
				return objectNotFound(), nil
			}
			return nil, err
		}
		return openapi.DownloadStorageObject200ApplicationoctetStreamResponse{Body: body, ContentLength: info.Size}, nil
	}
	body, err := h.Service.DownloadRange(ctx, hash, VariantOriginal, offset, length)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return objectNotFound(), nil
		}
		return nil, err
	}
	return openapi.DownloadStorageObject206ApplicationoctetStreamResponse{Body: body, ContentLength: length}, nil
}

// mayRead asks the ReadGate, failing closed: no gate, a refusal and a
// gate error are all "not found". An error is logged without the hash or
// the caller.
func (h *Handler) mayRead(ctx context.Context, hash string) bool {
	if h.ReadGate == nil {
		return false
	}
	ok, err := h.ReadGate(ctx, hash)
	if err != nil {
		if h.Logger != nil {
			h.Logger.LogAttrs(ctx, slog.LevelError, "storage.download.read_gate_error",
				slog.String("err", err.Error()),
			)
		}
		return false
	}
	return ok
}

// --- helpers ---------------------------------------------------------------

func headerVal(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

// parseSingleRange parses "bytes=<off>-<end>" or "bytes=<off>-" into
// (offset, length, ok). Returns ok=false for any form we don't
// understand (multi-range, suffix-range), letting the caller fall
// back to a 200 full-body response.
func parseSingleRange(h string) (offset, length int64, ok bool) {
	const prefix = "bytes="
	if !strings.HasPrefix(h, prefix) {
		return 0, 0, false
	}
	spec := strings.TrimSpace(strings.TrimPrefix(h, prefix))
	if strings.Contains(spec, ",") {
		return 0, 0, false
	}
	dash := strings.IndexByte(spec, '-')
	if dash <= 0 {
		return 0, 0, false
	}
	startStr, endStr := spec[:dash], spec[dash+1:]
	start, err := strconv.ParseInt(startStr, 10, 64)
	if err != nil || start < 0 {
		return 0, 0, false
	}
	if endStr == "" {
		return start, 0, true
	}
	end, err := strconv.ParseInt(endStr, 10, 64)
	if err != nil || end < start {
		return 0, 0, false
	}
	return start, end - start + 1, true
}

// Compile-time assertion: catches openapi-codegen signature drift.
var _ interface {
	UploadStorageObject(context.Context, openapi.UploadStorageObjectRequestObject) (openapi.UploadStorageObjectResponseObject, error)
	DownloadStorageObject(context.Context, openapi.DownloadStorageObjectRequestObject) (openapi.DownloadStorageObjectResponseObject, error)
	DownloadStorageObjectVariant(context.Context, openapi.DownloadStorageObjectVariantRequestObject) (openapi.DownloadStorageObjectVariantResponseObject, error)
} = (*Handler)(nil)
