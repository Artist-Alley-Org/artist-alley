// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

package presentation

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

	"github.com/Artist-Alley-Org/artist-alley/app/internal/auth"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/visibility"
)

// FederationResolver is the narrow surface the http.Handler
// consumes; production wires in iiif/federation.Resolver. Kept as
// an interface so tests inject a stub without a live DB.
type FederationResolver interface {
	CanvasBaseFor(ctx context.Context, peerID uuid.UUID, assetID uuid.UUID) string
	ImageBaseFor(ctx context.Context, peerID uuid.UUID, assetID uuid.UUID) string
}

// Counter is the health-hook interface. Nil-safe: the handler
// checks for nil before every call. Latency is per-request wall
// time; the health snapshot rolls up p50/p95/p99.
type Counter interface {
	RecordManifestRequest(entityType EntityType, statusCode int, latency time.Duration)
	RecordManifestCacheHit()
	RecordManifestCacheMiss()
	RecordFederatedCanvas()
}

// Handler serves the Presentation API 3.0 endpoints. Mounted
// alongside 1.54.A's Image API routes under the same /iiif/3/
// prefix by the boot wire.
type Handler struct {
	Loader     *Loader
	Builder    *Builder
	Federation FederationResolver
	Cache      *Cache
	Counter    Counter
	Logger     *slog.Logger
	// CanonicalBase returns this instance's configured origin, the base the
	// federated annotation receiver names canvases on (#1578). Nil, or an
	// empty answer, attaches no annotations.
	CanonicalBase func(ctx context.Context) string
}

// Mount attaches the routes to r. Chi routes stay raw (per
// B-1..B-5 pattern; no strict-server shim).
func (h *Handler) Mount(r chi.Router) {
	r.Get("/iiif/3/asset/{id}/manifest.json", h.serveAssetManifest)
	r.Get("/iiif/3/asset/{id}/annotations/federated/page.json", h.serveAnnotationPage)
	r.Get("/iiif/3/collection/{id}/manifest.json", h.serveCollectionManifest)
}

func (h *Handler) serveAssetManifest(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		h.record(EntityAsset, http.StatusNotFound, time.Since(start))
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "not_found"})
		return
	}
	caller := callerFrom(r)
	isAnon := caller.IsAnonymous
	rb := h.Builder.ForRequest(PublicBaseURL(r))
	// #1577: an asset manifest is built per request and never cached,
	// for an anonymous caller as well. It carries field values, and each
	// value passes its field's read gate at build time. A cached copy
	// would outlive a change to that gate: tightening a field's
	// read_capability writes field_definition, not asset_field_value, so
	// none of the cache's invalidation paths (asset writes, the
	// asset_field_value NOTIFY of migration 00073) fires, and the old
	// value would keep being served. Until a definition change can
	// invalidate across processes, the fail-closed answer is not to
	// cache, here or downstream (writeManifest with shared=false sends
	// no-store, anonymous included: a proxy holding the manifest would
	// serve the old value just the same). Collection manifests
	// (loadWithCache) carry no field values.
	e, err := h.Loader.LoadAsset(r.Context(), id, caller)
	var m *Manifest
	if err == nil {
		e = h.applyFederation(r.Context(), e)
		m, err = rb.BuildAssetManifest(e, isAnon)
	}
	if err != nil {
		h.mapError(w, err, EntityAsset, start)
		return
	}
	// #1578: the first page of the canvas's federated annotations, for an
	// authenticated reader of its content, bound to the media this
	// manifest was built from (annotation_pages.go). Nothing is attached on
	// any refusal or failure; the manifest is served as is.
	if !isAnon && len(m.Items) == 1 {
		if page, ok := h.annotationPage(r, e, m.Items[0], uuid.Nil); ok && len(page.Items) > 0 {
			m.Items[0].Annotations = []CommentaryPage{page}
		}
	}
	h.record(EntityAsset, http.StatusOK, time.Since(start))
	writeManifest(w, m, false)
}

// annotationPage reads the page after cursor of the federated annotations
// of canvas, the one canvas of the manifest built from e for this request
// (LoadCanvasAnnotations, bound to e's media). ok is false when nothing may
// be attached; a database failure is logged as a constant event and also
// attaches nothing.
func (h *Handler) annotationPage(r *http.Request, e EntityRef, canvas Canvas, after uuid.UUID) (CommentaryPage, bool) {
	if h.CanonicalBase == nil || h.Loader == nil {
		return CommentaryPage{}, false
	}
	base := strings.TrimRight(h.CanonicalBase(r.Context()), "/")
	if base == "" {
		return CommentaryPage{}, false
	}
	rows, more, attach, err := h.Loader.LoadCanvasAnnotations(r.Context(), CanvasAnnotationQuery{
		Entity: e, Caller: callerFrom(r), Caps: capsFrom(r.Context()), Mature: visibility.MatureFromContext(r.Context()),
		CanonicalCanvas: AssetCanvasURI(base, e.ID), ManifestCanvas: canvas.ID, After: after,
	})
	if err != nil {
		if h.Logger != nil {
			h.Logger.LogAttrs(r.Context(), slog.LevelWarn, "iiif.presentation.annotations_unavailable")
		}
		return CommentaryPage{}, false
	}
	if !attach {
		return CommentaryPage{}, false
	}
	return BuildCommentaryPage(PublicBaseURL(r), e.ID, canvas.ID, after, rows, more), true
}

// serveAnnotationPage serves a page of an asset's federated annotations
// (#1578): the first, or the one after the `after` cursor (an annotation's
// local id). It builds the manifest exactly as serveAssetManifest does
// (LoadAsset, BuildAssetManifest) and reads under the same gate, bound to
// that manifest's media: an anonymous caller, a hidden asset, a stub, a
// refused content plane, another canvas, changed media or a cursor that
// names no eligible annotation is not_found. Never cached.
func (h *Handler) serveAnnotationPage(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	after := uuid.Nil
	var aerr error
	if v := r.URL.Query().Get("after"); v != "" || r.URL.Query().Has("after") {
		after, aerr = uuid.Parse(v)
		if aerr == nil && after == uuid.Nil {
			aerr = errors.New("nil cursor")
		}
	}
	caller := callerFrom(r)
	if err != nil || aerr != nil || caller.IsAnonymous {
		h.record(EntityAsset, http.StatusNotFound, time.Since(start))
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "not_found"})
		return
	}
	e, err := h.Loader.LoadAsset(r.Context(), id, caller)
	var m *Manifest
	if err == nil {
		e = h.applyFederation(r.Context(), e)
		m, err = h.Builder.ForRequest(PublicBaseURL(r)).BuildAssetManifest(e, false)
	}
	if err != nil {
		h.mapError(w, err, EntityAsset, start)
		return
	}
	var page CommentaryPage
	ok := len(m.Items) == 1
	if ok {
		page, ok = h.annotationPage(r, e, m.Items[0], after)
	}
	if !ok || (after != uuid.Nil && len(page.Items) == 0) {
		h.record(EntityAsset, http.StatusNotFound, time.Since(start))
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "not_found"})
		return
	}
	page.Context = PresentationContext
	h.record(EntityAsset, http.StatusOK, time.Since(start))
	writeManifest(w, page, false)
}

func (h *Handler) serveCollectionManifest(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		h.record(EntityCollection, http.StatusNotFound, time.Since(start))
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "not_found"})
		return
	}
	caller := callerFrom(r)
	isAnon := caller.IsAnonymous
	rb := h.Builder.ForRequest(PublicBaseURL(r))
	ref, err := h.loadWithCache(r.Context(), EntityCollection, id, caller, func() (any, error) {
		c, err := h.Loader.LoadCollection(r.Context(), id, caller)
		if err != nil {
			return nil, err
		}
		// The anonymous sensitivity refusal that used to sit here is
		// gone (#661): LoadCollection now applies the EntityCollection
		// predicate, whose anonymous branch is `visibility = 'public'`
		// — strictly narrower than "not restricted and not team" over
		// the mapping above. BuildCollectionManifest still runs the
		// content-plane check on the parent, so this is one expression
		// removed, not one gate removed.
		members, err := h.Loader.LoadCollectionMembers(r.Context(), id, caller, capsFrom(r.Context()), mutCapsFrom(r.Context()), 200)
		if err != nil {
			return nil, err
		}
		for i := range members {
			members[i] = h.applyFederation(r.Context(), members[i])
		}
		return rb.BuildCollectionManifest(c, members, isAnon)
	})
	if err != nil {
		h.mapError(w, err, EntityCollection, start)
		return
	}
	h.record(EntityCollection, http.StatusOK, time.Since(start))
	writeManifest(w, ref, isAnon)
}

// callerFrom builds the visibility caller for the request. No identity
// in context means anonymous — the resolver leaves nothing behind for
// an unauthenticated request, and on a private install the public-mode
// gate in auth.ResolveIdentity has already 401'd before we get here.
func callerFrom(r *http.Request) visibility.Caller {
	if id := auth.IdentityFromContext(r.Context()); id != nil {
		return visibility.NewCaller(&id.UserRef)
	}
	return visibility.NewCaller(nil)
}

// capsFrom is callerFrom's capability half, for the field plane of a
// collection member (#883) and of an asset manifest or Content Search
// (#1577). Nil for anonymous: it holds no capabilities, which
// FieldsReadable handles. Mirrors iiif.contentCaller /
// assets.contentCaller.
func capsFrom(ctx context.Context) visibility.CapabilityChecker {
	if id := auth.IdentityFromContext(ctx); id != nil {
		return func(code string) bool { return id.Can(code) }
	}
	return nil
}

// mutCapsFrom resolves the caller's `assets.admin` scope (#939) for the
// FIELD plane of a collection's member list, an asset manifest and
// Content Search (#1577). Separate from capsFrom because that checker
// answers GLOBAL codes only and this capability is team-scoped, so the
// team set has to travel as data.
//
// Safe against the manifest cache: an AUTHENTICATED collection manifest
// is never cached (see loadWithCache), an asset manifest is never cached
// at all, and this can only widen for an authenticated caller.
func mutCapsFrom(ctx context.Context) visibility.AssetMutationCaps {
	id := auth.IdentityFromContext(ctx)
	if id == nil {
		return visibility.AssetMutationCaps{}
	}
	return visibility.ResolveAssetMutationCaps(
		func(code string) bool { return id.Can(code) },
		id.ScopedTeams(visibility.AssetsAdmin),
	)
}

// loadWithCache serves a COLLECTION manifest from the manifest cache when
// fresh. Asset manifests do not come through here (#1577, see
// serveAssetManifest).
//
// #661 — an AUTHENTICATED collection manifest is not cached, and that
// is load-bearing rather than an oversight. The EntityCollection
// predicate binds the caller's own ref (owner OR a live ACL grant), so
// two signed-in callers can legitimately get different answers for the
// same id; a cache keyed on "authenticated" alone would hand the first
// entitled caller's manifest to every later one.
//
// Only an ANONYMOUS collection answer is cached: the anonymous branch
// of both predicates binds no caller, so that answer really is
// caller-independent.
//
// Keying the entries on the user ref instead was the alternative; it was
// rejected because InvalidateCollection could then no longer enumerate
// the keys to drop on a write, and a manifest cache that cannot be
// invalidated is worse than one that misses.
func (h *Handler) loadWithCache(ctx context.Context, kind EntityType, id uuid.UUID, caller visibility.Caller, build func() (any, error)) (any, error) {
	if h.Cache == nil || !caller.IsAnonymous {
		return build()
	}
	key := h.Cache.Key(kind, id, caller.IsAnonymous)
	if v, ok := h.Cache.Get(key); ok {
		if h.Counter != nil {
			h.Counter.RecordManifestCacheHit()
		}
		return v, nil
	}
	if h.Counter != nil {
		h.Counter.RecordManifestCacheMiss()
	}
	v, err := build()
	if err != nil {
		return nil, err
	}
	h.Cache.Put(key, v)
	return v, nil
}

// applyFederation resolves federated peer URLs onto the entity's
// RemoteCanvasBase / RemoteImageBase fields. Local assets pass
// through unchanged.
//
// Empty resolver results (peer not found) are silently tolerated —
// the builder falls back to local URLs. This keeps a broken peer
// directory from blocking manifest rendering.
func (h *Handler) applyFederation(ctx context.Context, e EntityRef) EntityRef {
	if e.OriginServerID == nil || h.Federation == nil {
		return e
	}
	if h.Counter != nil {
		h.Counter.RecordFederatedCanvas()
	}
	e.RemoteCanvasBase = h.Federation.CanvasBaseFor(ctx, *e.OriginServerID, e.ID)
	e.RemoteImageBase = h.Federation.ImageBaseFor(ctx, *e.OriginServerID, e.ID)
	return e
}

func (h *Handler) mapError(w http.ResponseWriter, err error, kind EntityType, start time.Time) {
	switch {
	case errors.Is(err, ErrRestricted), errors.Is(err, ErrNotFound):
		h.record(kind, http.StatusNotFound, time.Since(start))
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "not_found"})
	default:
		h.record(kind, http.StatusInternalServerError, time.Since(start))
		if h.Logger != nil {
			h.Logger.LogAttrs(context.Background(), slog.LevelWarn,
				"iiif.presentation.error",
				slog.String("err", err.Error()))
		}
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal_error"})
	}
}

func (h *Handler) record(kind EntityType, status int, latency time.Duration) {
	if h.Counter != nil {
		h.Counter.RecordManifestRequest(kind, status, latency)
	}
}

// writeManifest emits the manifest with the standard IIIF
// content type + CORS-friendly headers Mirador expects. Since
// Presentation manifests are the entry point for embedded viewers
// on third-party sites, permissive CORS is by-design.
//
// shared says whether a shared cache (a proxy or CDN) may store the
// answer (#1577). Only an anonymous COLLECTION manifest may: a signed-in
// caller's manifest depends on who they are (the field plane, each
// field's read gate, a collection's ACL), so `public` would let a proxy
// hand it to the next caller of the same URL, and an ASSET manifest
// carries field values whose read gate can tighten with no write the
// proxy could see, so it is never stored, an anonymous one included.
func writeManifest(w http.ResponseWriter, v any, shared bool) {
	w.Header().Set("Content-Type", "application/json;profile=\"http://iiif.io/api/presentation/3/context.json\"")
	w.Header().Set("Access-Control-Allow-Origin", "*")
	if shared {
		w.Header().Set("Cache-Control", "public, max-age=300")
	} else {
		w.Header().Set("Cache-Control", "private, no-store")
	}
	_ = json.NewEncoder(w).Encode(v)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// PublicBaseURL reconstructs the externally-visible base URL the
// request came in on (scheme + host). Mirrors 1.54.A's own
// publicBaseURL at app/internal/iiif/http.go:239 verbatim so both
// APIs derive URLs the same way — a fix / follow-up on one applies
// cleanly to the other. Honours X-Forwarded-{Proto,Host} for
// reverse-proxied deployments.
func PublicBaseURL(r *http.Request) string {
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
