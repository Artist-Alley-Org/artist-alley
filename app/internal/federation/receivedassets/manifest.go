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
// A canvas carries identity and bounds only, for later rendering and
// annotation work: no painting annotation, image service or byte link,
// and none of the sender's claims (title, file name, media type, hash).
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

	"github.com/mscrnt/artist-alley/app/internal/iiif/presentation"
	"github.com/mscrnt/artist-alley/app/internal/openapi"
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

// manifestCanvas is one measured verified original of the record.
type manifestCanvas struct{ position, width, height int }

// GetReceivedAssetManifest returns the record's manifest for the caller,
// under the viewing rule.
func (h *Handler) GetReceivedAssetManifest(ctx context.Context, req openapi.GetReceivedAssetManifestRequestObject) (openapi.GetReceivedAssetManifestResponseObject, error) {
	caller := callerRef(ctx)
	if caller <= 0 {
		return openapi.GetReceivedAssetManifest404JSONResponse{NotFoundJSONResponse: notFound()}, nil
	}
	id := uuid.UUID(req.Id)
	rows, err := h.Pool.Query(ctx, `SELECT f.position, f.pixel_width, f.pixel_height
		  FROM federation_received_assets r
		  JOIN federation_received_asset_files f ON f.received_asset_id = r.id
		   AND f.role = 'original' AND f.state = 'verified'
		   AND f.pixel_width IS NOT NULL AND f.pixel_height IS NOT NULL
		 WHERE r.id = $2 AND `+ViewableSQL("r", "$1")+`
		   AND NOT EXISTS (SELECT 1 FROM federation_received_tombstones t
		                    WHERE t.peer_id = r.peer_id AND t.origin_asset_uri = r.origin_asset_uri)
		 ORDER BY f.position`, caller, id)
	if err != nil {
		return nil, fmt.Errorf("receivedassets: manifest: %w", err)
	}
	defer rows.Close()
	var canvases []manifestCanvas
	for rows.Next() {
		var c manifestCanvas
		if err := rows.Scan(&c.position, &c.width, &c.height); err != nil {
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
		Context: presentation.PresentationContext,
		Id:      record + "/manifest",
		Type:    openapi.Manifest,
		Label:   openapi.ReceivedAssetMetadataLanguageMap{"en": {"Received asset"}},
		Items:   make([]openapi.ReceivedAssetCanvas, 0, len(canvases)),
	}
	for _, c := range canvases {
		m.Items = append(m.Items, openapi.ReceivedAssetCanvas{
			Id:     record + "/canvas/" + strconv.Itoa(c.position),
			Type:   openapi.Canvas,
			Label:  openapi.ReceivedAssetMetadataLanguageMap{"en": {"Original " + strconv.Itoa(c.position+1)}},
			Width:  c.width,
			Height: c.height,
		})
	}
	return openapi.GetReceivedAssetManifest200JSONResponse{Body: m,
		Headers: openapi.GetReceivedAssetManifest200ResponseHeaders{CacheControl: noStore()}}, nil
}
