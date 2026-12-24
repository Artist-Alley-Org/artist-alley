// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// The IIIF Presentation 3.0 manifest of a received version (#1575,
// ADR 0104): GET /federation/received-assets/{id}/manifest.
//
// # Who sees it
//
// Exactly who sees the detail: the viewing rule (ViewableSQL) is
// evaluated, for the signed-in caller, in the one statement that reads
// the canvases, so a refusal and an answer are decided on the same read.
// That statement also refuses a record whose asset has a tombstone kept,
// as the detail's current-metadata recheck does. Nothing is cached, and
// every answer is no-store ([NoStore]). A received record is never
// served on the anonymous /iiif mount.
//
// # What it holds
//
// One embedded Canvas per verified original that this instance measured
// (pixel_width and pixel_height, migration 00108), in file-position
// order. An unmeasured original has no canvas; a record with none answers
// the same 404 as a refusal, because a Manifest needs at least one canvas
// (IIIF Presentation 3.0 §3.6, §5.3). Width and height are the committed
// measurement of the current version, so a pending successor shows
// nothing here and a superseded version answers 404, like its detail.
//
// A canvas carries identity and bounds, and none of the sender's claims
// (title, file name, media type, hash).
//
// # Painting
//
// A canvas also carries one painting annotation when, in the same read,
// the caller may receive the original (OriginalReadableSQL, the same live
// grant with the original-file permission) AND the original is paintable
// (paintableSQL: this instance identified it as a JPEG and validated its
// display, assetingest jpeg_display.go). The annotation's body is that
// original at GetReceivedAssetOriginalAtPosition, which decides the same
// two conditions again on every request: a manifest is not a pass. A
// view-only grant and every other original keep the canvas without one.
// No image service is offered.
// Labels are generic. Ids are absolute under this instance's configured
// site base URL (sysconfig site.base_url), never a value taken from the
// request; with none configured, the manifest is not served. A canvas id
// is scoped to the version's record id and the file's position in it,
// both immutable, so an omitted file or a later version never renumbers
// one; it is embedded and not dereferenced separately.
package receivedassets

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/auth"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/assetingest"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/iiif/presentation"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/openapi"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/storage"
)

// errNoSiteBase is returned when no valid site base URL is configured:
// a manifest's ids would otherwise have to be guessed.
var errNoSiteBase = errors.New("receivedassets: manifest: no valid site base URL is configured")

// siteBase is the configured base URL serialized from its parsed form by
// net/url (URL.String), without a trailing slash. It is accepted only as
// an absolute http(s) URL with a host name and nothing else attached: no
// credentials, no query (not even an empty "?") and no fragment (not even
// an empty "#"). The standard serialization escapes the authority and the
// path as net/url does (an IPv6 zone as %25, a host byte that needs it),
// keeps the path's valid escapes and escapes any character that needs
// one, so an id is never the raw configured text.
func siteBase(raw string) (string, bool) {
	raw = strings.TrimSpace(raw)
	if strings.Contains(raw, "#") {
		return "", false
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Hostname() == "" ||
		u.User != nil || u.Opaque != "" || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return "", false
	}
	return strings.TrimRight(u.String(), "/"), true
}

// noTombstoneSQL refuses a record r whose asset has a tombstone kept, as
// the detail's current-metadata recheck does.
const noTombstoneSQL = `NOT EXISTS (SELECT 1 FROM federation_received_tombstones t
	                    WHERE t.peer_id = r.peer_id AND t.origin_asset_uri = r.origin_asset_uri)`

// paintableSQL is true for a file row f (a verified, measured original,
// which the caller's own conditions select) that this instance identified
// as a JPEG and whose display it validated (migration 00109): the one
// eligibility both the manifest's painting and its byte route use.
func paintableSQL(f string) string {
	return f + `.detected_media_type IS NOT DISTINCT FROM 'image/jpeg' AND ` +
		f + `.display_validated_by IS NOT DISTINCT FROM '` + assetingest.DisplayValidatedBy + `'`
}

// originalCSP is the response policy of a served original: opened
// directly, it can fetch, script, frame or navigate nothing (the same
// policy as the instance logo, sysconfig handler_logo.go).
const originalCSP = "default-src 'none'; sandbox; base-uri 'none'; form-action 'none'"

// maxOriginalPosition is the largest file position a record has
// (federation_received_asset_files_position_check: 0 to 255).
const maxOriginalPosition = 255

// manifestCanvas is one measured verified original of the record; painted
// when the caller may receive it and it is paintable.
type manifestCanvas struct {
	position, width, height int
	painted                 bool
}

// GetReceivedAssetManifest returns the record's manifest for the caller,
// under the viewing rule.
func (h *Handler) GetReceivedAssetManifest(ctx context.Context, req openapi.GetReceivedAssetManifestRequestObject) (openapi.GetReceivedAssetManifestResponseObject, error) {
	caller := callerRef(ctx)
	if caller <= 0 {
		return openapi.GetReceivedAssetManifest404JSONResponse{NotFoundJSONResponse: notFound()}, nil
	}
	id := uuid.UUID(req.Id)
	rows, err := h.Pool.Query(ctx, `SELECT f.position, f.pixel_width, f.pixel_height,
		       (`+OriginalReadableSQL("r", "$1")+` AND `+paintableSQL("f")+`)
		  FROM federation_received_assets r
		  JOIN federation_received_asset_files f ON f.received_asset_id = r.id
		   AND f.role = 'original' AND f.state = 'verified'
		   AND f.pixel_width IS NOT NULL AND f.pixel_height IS NOT NULL
		 WHERE r.id = $2 AND `+ViewableSQL("r", "$1")+`
		   AND `+noTombstoneSQL+`
		 ORDER BY f.position`, caller, id)
	if err != nil {
		return nil, fmt.Errorf("receivedassets: manifest: %w", err)
	}
	defer rows.Close()
	var canvases []manifestCanvas
	for rows.Next() {
		var c manifestCanvas
		if err := rows.Scan(&c.position, &c.width, &c.height, &c.painted); err != nil {
			return nil, fmt.Errorf("receivedassets: manifest: %w", err)
		}
		canvases = append(canvases, c)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("receivedassets: manifest: %w", err)
	}
	if len(canvases) == 0 {
		w, ok, err := h.withdrawal(ctx, caller, id)
		if err != nil {
			return nil, err
		}
		if ok {
			return openapi.GetReceivedAssetManifest410JSONResponse(w), nil
		}
		return openapi.GetReceivedAssetManifest404JSONResponse{NotFoundJSONResponse: notFound()}, nil
	}
	// The custom values this caller may read (#1776, fields.go), as the
	// detail's current_fields: a record no longer viewable is the same 404.
	var peerID uuid.UUID
	var assetURI string
	if err := h.Pool.QueryRow(ctx, `SELECT peer_id, origin_asset_uri FROM federation_received_assets WHERE id = $1`, id).
		Scan(&peerID, &assetURI); err != nil {
		return nil, fmt.Errorf("receivedassets: manifest record: %w", err)
	}
	fv, visible, err := h.fieldsProjection(ctx, auth.IdentityFromContext(ctx), id, peerID, assetURI)
	if err != nil {
		return nil, err
	}
	if !visible {
		return openapi.GetReceivedAssetManifest404JSONResponse{NotFoundJSONResponse: notFound()}, nil
	}
	var configured string
	if h.SiteBaseURL != nil {
		configured = h.SiteBaseURL(ctx)
	}
	base, ok := siteBase(configured)
	if !ok {
		return nil, errNoSiteBase
	}
	record := base + PathPrefix + "/" + id.String()
	m := openapi.ReceivedAssetManifest{
		Context:  presentation.PresentationContext,
		Id:       record + "/manifest",
		Type:     openapi.Manifest,
		Label:    openapi.ReceivedAssetMetadataLanguageMap{"en": {"Received asset"}},
		Metadata: fv.manifestMetadata(),
		Items:    make([]openapi.ReceivedAssetCanvas, 0, len(canvases)),
	}
	for _, c := range canvases {
		canvas := openapi.ReceivedAssetCanvas{
			Id:     record + "/canvas/" + strconv.Itoa(c.position),
			Type:   openapi.Canvas,
			Label:  openapi.ReceivedAssetMetadataLanguageMap{"en": {"Original " + strconv.Itoa(c.position+1)}},
			Width:  c.width,
			Height: c.height,
		}
		if c.painted {
			canvas.Items = &[]openapi.ReceivedAssetAnnotationPage{{
				Id:   canvas.Id + "/page",
				Type: openapi.AnnotationPage,
				Items: []openapi.ReceivedAssetPaintingAnnotation{{
					Id:         canvas.Id + "/painting",
					Type:       openapi.Annotation,
					Motivation: openapi.Painting,
					Target:     canvas.Id,
					Body: openapi.ReceivedAssetImageBody{
						Id:     record + "/originals/" + strconv.Itoa(c.position),
						Type:   "Image",
						Format: openapi.Imagejpeg,
						Width:  c.width,
						Height: c.height,
					},
				}},
			}}
		}
		m.Items = append(m.Items, canvas)
	}
	return openapi.GetReceivedAssetManifest200JSONResponse{Body: m,
		Headers: openapi.GetReceivedAssetManifest200ResponseHeaders{CacheControl: noStore()}}, nil
}

// GetReceivedAssetOriginalAtPosition streams the original a painting
// annotation names: the original at position of record id, when the
// caller may receive it (OriginalReadableSQL, with the manifest's
// tombstone exclusion) and it is a verified, measured, paintable JPEG,
// all in one statement on this request. Anything else is 404, a withdrawn
// record's notice is 410 to a caller who could view it, and a position
// outside the file set's range is 400.
func (h *Handler) GetReceivedAssetOriginalAtPosition(ctx context.Context, req openapi.GetReceivedAssetOriginalAtPositionRequestObject) (openapi.GetReceivedAssetOriginalAtPositionResponseObject, error) {
	if req.Position < 0 || req.Position > maxOriginalPosition {
		return openapi.GetReceivedAssetOriginalAtPosition400JSONResponse{
			BadRequestJSONResponse: openapi.BadRequestJSONResponse{Error: "position must be 0 to 255"},
		}, nil
	}
	caller := callerRef(ctx)
	if caller <= 0 {
		return openapi.GetReceivedAssetOriginalAtPosition404JSONResponse{NotFoundJSONResponse: notFound()}, nil
	}
	id := uuid.UUID(req.Id)
	var hash string
	err := h.Pool.QueryRow(ctx, `SELECT f.object_hash
		  FROM federation_received_assets r
		  JOIN federation_received_asset_files f ON f.received_asset_id = r.id AND f.position = $3
		   AND f.role = 'original' AND f.state = 'verified'
		   AND f.pixel_width IS NOT NULL AND f.pixel_height IS NOT NULL
		   AND `+paintableSQL("f")+`
		 WHERE r.id = $2 AND `+OriginalReadableSQL("r", "$1")+`
		   AND `+noTombstoneSQL, caller, id, req.Position).Scan(&hash)
	if errors.Is(err, pgx.ErrNoRows) {
		w, ok, werr := h.withdrawal(ctx, caller, id)
		if werr != nil {
			return nil, werr
		}
		if ok {
			return openapi.GetReceivedAssetOriginalAtPosition410JSONResponse(w), nil
		}
		return openapi.GetReceivedAssetOriginalAtPosition404JSONResponse{NotFoundJSONResponse: notFound()}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("receivedassets: original at position: %w", err)
	}
	body, info, err := h.Storage.Download(ctx, hash, storage.VariantOriginal)
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			return openapi.GetReceivedAssetOriginalAtPosition404JSONResponse{NotFoundJSONResponse: notFound()}, nil
		}
		return nil, fmt.Errorf("receivedassets: original at position: %w", err)
	}
	nosniff, csp := "nosniff", originalCSP
	return openapi.GetReceivedAssetOriginalAtPosition200ImagejpegResponse{Body: body, ContentLength: info.Size,
		Headers: openapi.GetReceivedAssetOriginalAtPosition200ResponseHeaders{
			CacheControl: noStore(), XContentTypeOptions: &nosniff, ContentSecurityPolicy: &csp,
		}}, nil
}
