// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

package content_search

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/auth"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/search"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/visibility"
)

// Counter is the health-hook interface. Nil-safe. Latency is the
// per-request wall time (loader + engine dispatch); the health
// snapshot rolls into p50/p95/p99.
type Counter interface {
	RecordContentSearch(scope string, hitCount int, latency time.Duration)
}

// AssetPairSource loads a target asset's metadata pairs so the
// asset-scope handler can substring-scan them. Concrete impl is
// presentation.Loader; declared as an interface so tests inject
// fixtures.
type AssetPairSource interface {
	// LoadMetadataPairs returns the pairs of assetID the caller may see,
	// or ErrAssetNotFound when the caller may not see the asset at all.
	LoadMetadataPairs(ctx context.Context, assetID uuid.UUID, caller visibility.Caller) ([]Pair, error)
}

// ErrAssetNotFound: the asset does not exist or the caller may not see
// it (the two collapse, so a 404 confirms no hidden id).
var ErrAssetNotFound = errors.New("content_search: asset not found")

// Pair is the {label, value} shape returned by AssetPairSource.
// Duplicated here (rather than reusing presentation.MetadataPair)
// so the package compiles standalone.
type Pair struct {
	Label string
	Value string
}

// EngineRunner is the narrow slice of *search.Engine the collection
// scope consumes, declared as an interface for the reason
// AssetPairSource above is: so a test can see what this handler ASKS
// FOR without standing up the whole search stack.
//
// That is not a testing convenience here, it is the only way to pin
// #1147. The bug was a FIELD LEFT UNSET on the Query — the handler built
// `search.Query` with no `Mature`, so every IIIF content search on the
// install ran as the disqualified viewer, permanently and with nothing
// logged. An end-to-end assertion sees the same "no hit" either way; the
// only thing that distinguishes a working gate from an absent one is the
// value handed to the Engine. `search.saved.EngineRunner` exists for the
// identical reason, one leak over.
type EngineRunner interface {
	Run(ctx context.Context, q search.Query) (search.QueryResult, error)
}

// Handler serves both asset-scope + collection-scope Content Search
// endpoints. SiteBaseURL is a boot-time default; the per-request
// origin is derived from publicBaseURL(r) so the emitted IDs match
// the request's actual scheme + host (behind a proxy, from
// X-Forwarded-{Proto,Host}).
type Handler struct {
	Pool        *pgxpool.Pool
	Engine      EngineRunner
	Pairs       AssetPairSource
	SiteBaseURL string
	Counter     Counter
	Logger      *slog.Logger
}

// Mount attaches routes to r. The Presentation Handler's SeeAlso
// links point at these URLs.
func (h *Handler) Mount(r chi.Router) {
	r.Get("/iiif/3/asset/{id}/search", h.serveAsset)
	r.Get("/iiif/3/collection/{id}/search", h.serveCollection)
}

// serveAsset handles GET /iiif/3/asset/{id}/search.
//
// Every metadata pair on the asset whose label or value contains
// the query string (case-insensitive) emits one Annotation targeting
// canvas/1. For an asset the caller may see, an empty result page still
// returns HTTP 200 with an empty items list: per spec, search-not-found
// is expressed as zero items, not a 404. An asset the caller may NOT see
// (hidden by the row predicate, or missing) is 404 before anything is
// read, as its manifest is (#1577).
func (h *Handler) serveAsset(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "not_found"})
		return
	}
	q, ignored := parseQuery(r)
	// #1577: the asset first, whatever the query (an empty one included):
	// a hidden or missing asset, or one whose fields the caller may not
	// read (visibility.FieldsReadable), is 404 exactly as its manifest
	// is, before any value is read or matched. Each pair then passes its
	// field's read gate for the caller (presentation).
	caller := visibility.NewCaller(nil)
	if ident := auth.IdentityFromContext(r.Context()); ident != nil {
		caller = visibility.NewCaller(&ident.UserRef)
	}
	if h.Pairs == nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "not_found"})
		return
	}
	pairs, err := h.Pairs.LoadMetadataPairs(r.Context(), id, caller)
	if errors.Is(err, ErrAssetNotFound) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "not_found"})
		return
	}
	if err != nil {
		if h.Logger != nil {
			h.Logger.LogAttrs(r.Context(), slog.LevelError, "iiif.content_search.pairs.error", slog.String("err", err.Error()))
		}
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal_error"})
		return
	}

	baseURL := publicBaseURL(r)
	items := []Annotation{}
	if q != "" {
		needle := strings.ToLower(q)
		canvasID := assetCanvasID(baseURL, id) + "/canvas/1"
		for i, p := range pairs {
			if strings.Contains(strings.ToLower(p.Label), needle) ||
				strings.Contains(strings.ToLower(p.Value), needle) {
				items = append(items, Annotation{
					ID:         assetSearchID(baseURL, id) + "/annotation/" + itoa(i+1),
					Type:       "Annotation",
					Motivation: "supplementing",
					Body: TextualBody{
						Type:        "TextualBody",
						Value:       p.Label + ": " + p.Value,
						Format:      "text/plain",
						Language:    "en",
						Granularity: "line",
					},
					Target: canvasID,
				})
			}
		}
	}

	h.record("asset", len(items), time.Since(start))
	page := AnnotationPage{
		Context: Context,
		ID:      assetSearchID(baseURL, id) + "?q=" + q,
		Type:    "AnnotationPage",
		Items:   items,
		Ignored: ignored,
	}
	if len(items) > 0 {
		page.PartOf = []PartOfRef{{
			ID:    assetSearchID(baseURL, id),
			Type:  "SearchService2",
			Label: en("Search within this asset"),
		}}
	}
	writeSearchJSON(w, page)
}

// serveCollection dispatches through search.Engine restricted to
// asset hits, then filters the result set to only those hits whose
// asset ID is a member of the target collection.
//
// The per-hit Annotation targets the member's manifest URL so
// viewers open the matched asset when the user clicks the search
// result. Motivation is "supplementing" per spec.
func (h *Handler) serveCollection(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "not_found"})
		return
	}
	q, ignored := parseQuery(r)
	baseURL := publicBaseURL(r)

	items := []Annotation{}
	if q != "" && h.Engine != nil {
		memberSet, mErr := h.loadCollectionMemberIDs(r.Context(), id)
		if mErr == nil && len(memberSet) > 0 {
			identity := auth.IdentityFromContext(r.Context())
			var callerRef *int64
			if identity != nil {
				ref := identity.UserRef
				callerRef = &ref
			}
			result, sErr := h.Engine.Run(r.Context(), search.Query{
				Text:          q,
				Types:         []search.HitType{search.HitTypeAsset},
				Limit:         50,
				CallerUserRef: callerRef,
				// #1147 — the mature axis, resolved once at the HTTP edge
				// and carried. Without it this Query ran with the ZERO
				// MatureViewer, which is the DISQUALIFIED viewer: an
				// opted-in reader searching inside a collection they can
				// see got no hit for a mature member, permanently and
				// with nothing logged. Fail-closed, so not a leak — but a
				// gate whose inputs are missing is a gate nobody is
				// maintaining, and the next widening of the default would
				// have made it one.
				//
				// Both mounts of this handler run
				// matureViewerMiddleware (the /api/v1 group and the IIIF
				// root group in http/server.go), so the context always
				// carries a resolved viewer here; MatureFromContext's
				// absent-means-disqualified is the belt, not the plan.
				Mature: visibility.MatureFromContext(r.Context()),
			})
			if sErr == nil {
				for i, hit := range result.Hits {
					if _, ok := memberSet[hit.ID]; !ok {
						continue
					}
					items = append(items, Annotation{
						ID:         collectionSearchID(baseURL, id) + "/annotation/" + itoa(i+1),
						Type:       "Annotation",
						Motivation: "supplementing",
						Body: TextualBody{
							Type:        "TextualBody",
							Value:       hit.Title,
							Format:      "text/plain",
							Language:    "en",
							Granularity: "manifest",
						},
						Target: assetManifestID(baseURL, hit.ID),
					})
				}
			}
		}
	}

	h.record("collection", len(items), time.Since(start))
	page := AnnotationPage{
		Context: Context,
		ID:      collectionSearchID(baseURL, id) + "?q=" + q,
		Type:    "AnnotationPage",
		Items:   items,
		Ignored: ignored,
	}
	if len(items) > 0 {
		page.PartOf = []PartOfRef{{
			ID:    collectionSearchID(baseURL, id),
			Type:  "SearchService2",
			Label: en("Search within this collection"),
		}}
	}
	writeSearchJSON(w, page)
}

// loadCollectionMemberIDs returns the set of asset IDs a collection
// contains. Matches the presentation.Loader query so both use the same
// canonical member set (pinned, unexpired).
//
// THROUGH THE POSTS (#1161, ADR 0091), for the reason the loader
// documents at length: a collection contains posts, a post contains
// assets, and the endpoints that pinned bare assets into
// `collection_resources` are retired — so the old source is empty on
// every collection made from now on.
//
// NO READ RULE HERE, and that is not an omission. This set is a
// NARROWING filter applied on top of a search whose own visibility
// gating has already run: it answers "is this hit inside the
// collection the caller asked about", and every hit it filters was
// already one the caller may read. Splicing a second rule would change
// no answer and would put a copy of it on a path that does not decide
// access. The loader's query is the one that lists members, and that
// is where the post rule belongs.
func (h *Handler) loadCollectionMemberIDs(ctx context.Context, collectionID uuid.UUID) (map[uuid.UUID]struct{}, error) {
	rows, err := h.Pool.Query(ctx, `
		SELECT DISTINCT pa.asset_id
		  FROM collection_posts cp
		  JOIN post_assets pa ON pa.post_id = cp.post_id
		  JOIN posts p ON p.id = cp.post_id AND p.deleted_at IS NULL
		 WHERE cp.collection_id = $1
		   AND cp.pinned = TRUE
		   AND (cp.expires_at IS NULL OR cp.expires_at > NOW())
	`, collectionID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[uuid.UUID]struct{}, 32)
	for rows.Next() {
		var a uuid.UUID
		if err := rows.Scan(&a); err != nil {
			return nil, err
		}
		out[a] = struct{}{}
	}
	return out, rows.Err()
}

// parseQuery pulls q + returns the list of ignored spec-defined
// parameters so the response can surface them.
func parseQuery(r *http.Request) (query string, ignored []string) {
	query = strings.TrimSpace(r.URL.Query().Get("q"))
	// motivation / user / date / box are the other spec-defined
	// params. We don't implement filtering by them yet; report as
	// ignored per spec.
	for _, k := range []string{"motivation", "user", "date", "box"} {
		if r.URL.Query().Get(k) != "" {
			ignored = append(ignored, k)
		}
	}
	return query, ignored
}

func (h *Handler) record(scope string, hits int, latency time.Duration) {
	if h.Counter != nil {
		h.Counter.RecordContentSearch(scope, hits, latency)
	}
}

// URL builders. baseURL is the per-request public origin
// (publicBaseURL(r)); NOT stored on the Handler so tests + prod
// requests both get URLs consistent with the request that came in.
func assetSearchID(baseURL string, id uuid.UUID) string {
	return strings.TrimRight(baseURL, "/") + "/iiif/3/asset/" + id.String() + "/search"
}
func collectionSearchID(baseURL string, id uuid.UUID) string {
	return strings.TrimRight(baseURL, "/") + "/iiif/3/collection/" + id.String() + "/search"
}
func assetCanvasID(baseURL string, id uuid.UUID) string {
	return strings.TrimRight(baseURL, "/") + "/iiif/3/asset/" + id.String() + "/manifest.json"
}
func assetManifestID(baseURL string, id uuid.UUID) string {
	return strings.TrimRight(baseURL, "/") + "/iiif/3/asset/" + id.String() + "/manifest.json"
}

// publicBaseURL — mirror of iiif/http.go:239 + iiif/presentation.
// PublicBaseURL. Local unexported copy so the two sub-packages
// share no compile-time surface but derive URLs identically.
func publicBaseURL(r *http.Request) string {
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	if v := r.Header.Get("X-Forwarded-Proto"); v != "" {
		scheme = strings.SplitN(v, ",", 2)[0]
	}
	host := r.Host
	if v := r.Header.Get("X-Forwarded-Host"); v != "" {
		host = strings.SplitN(v, ",", 2)[0]
	}
	return scheme + "://" + host
}

func writeSearchJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json;profile=\"http://iiif.io/api/search/2/context.json\"")
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(v)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// itoa avoids strconv for a single call site.
func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	neg := n < 0
	if neg {
		n = -n
	}
	digits := ""
	for n > 0 {
		digits = string(rune('0'+(n%10))) + digits
		n /= 10
	}
	if neg {
		return "-" + digits
	}
	return digits
}
