// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

package search

import (
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strconv"

	"github.com/google/uuid"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/auth"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/search/dsl"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/search/facet"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/search/vector"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/visibility"
)

// Handler is the raw http.Handler for the unified GET /search
// endpoint. Mounted inside /api/v1 so the auth-resolver middleware
// has already populated auth.Identity on the request context.
type Handler struct {
	Service *Service
	Logger  *slog.Logger
}

// ServeHTTP implements http.Handler.
//
// Wire shape:
//
//	GET /search?q=cat&types=asset,collection,post&limit=25&cursor=eyJ...
//	         &filter=tag:sketch&filter=extension:png
//
// Response:
//
//	{
//	  "hits": [ { "type", "id", "title", "summary", "score", ... } ],
//	  "next_cursor": "eyJ...",
//	  "total_count": 42,
//	  "total_count_capped": false,
//	  "types_matched": ["asset","collection","post"]
//	}
//
// Errors are JSON: { "error": "<code>" } with HTTP 400 / 401 / 500.
// Anonymous callers are allowed (per plan decision 11); visibility
// gating reduces the anonymous view to public entities only.
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method_not_allowed"})
		return
	}
	q := r.URL.Query().Get("q")
	dslInput := r.URL.Query().Get("dsl")
	// #1157 — "IS THIS REQUEST EMPTY" IS DECIDED IN ONE PLACE, AND IT IS
	// NOT HERE.
	//
	// This used to reject `q == "" && dslInput == ""` outright, before
	// `filter=` had even been parsed — so a filter-only search never
	// reached the Engine, for EVERY dimension, not just #1157's `field:`.
	// `/search?filter=extension:png` has answered 400 `query_required`
	// since #907 shipped the rail.
	//
	// The rule now lives only on [Engine.Run], which is the single door
	// every execution goes through (the same argument #910 makes for
	// putting the parent gate there) and the only place that can see all
	// three of text, similarity hint and selection. A genuinely empty
	// request still gets 400 `query_required` — Run returns ErrEmptyQuery
	// and the mapping below turns it into exactly the response this
	// branch used to write — so the wire contract is unchanged for
	// callers who were getting a correct answer before.
	//
	// Deleting it rather than widening it is the point: two copies of
	// "what counts as a search" is the shape ADR 0070 / #1023 records as
	// a rule that will disagree with itself, and this pair already had.
	types, err := ParseTypes(r.URL.Query().Get("types"))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_types"})
		return
	}
	limit := 0
	if s := r.URL.Query().Get("limit"); s != "" {
		if n, err := strconv.Atoi(s); err == nil {
			limit = n
		}
	}
	cursor, err := DecodeCursor(r.URL.Query().Get("cursor"))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_cursor"})
		return
	}
	// #907 — the facet selection. Repeated `filter=<dimension>:<value>`;
	// see facet.ParseSelection for why that shape and not another. A
	// malformed or unknown dimension is a 400 rather than a silent drop:
	// serving an unfiltered page that LOOKS filtered is the defect this
	// endpoint is being fixed for.
	selection, err := facet.ParseSelection(r.URL.Query()["filter"])
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_filter"})
		return
	}

	query := Query{
		Text:    q,
		Types:   types,
		Limit:   limit,
		Cursor:  cursor,
		Filters: selection,
		// #1117 — the mature axis, read off the context the mature
		// middleware resolved it onto. OUTSIDE the identity branch below,
		// unlike the three capability sets: those are meaningless for an
		// anonymous caller, whereas this one has a definite answer for
		// them (the disqualified viewer) and the middleware has already
		// computed it. Reading it here rather than inside the branch is
		// what makes an anonymous /search narrow rather than accidentally
		// wide — MatureFromContext's absent value disqualifies, so even a
		// route that skipped the middleware lands on the safe side.
		Mature: visibility.MatureFromContext(r.Context()),
	}
	if id := auth.IdentityFromContext(r.Context()); id != nil {
		ref := id.UserRef
		query.CallerUserRef = &ref
		// #899 — the capabilities used to stop here. Only the ref was
		// copied across, so the engine had no way to tell a
		// content.read.all holder from a stranger and the sensitivity
		// rule could not be expressed at all (search/doc.go called it
		// "deliberately deferred").
		query.Caps = visibility.ResolveContentCaps(func(code string) bool { return id.Can(code) })
		// #939 — the asset-mutation scope, resolved at the SAME edge as
		// the other two so it reaches the cache key with them.
		query.MutationCaps = visibility.ResolveAssetMutationCaps(
			func(code string) bool { return id.Can(code) },
			id.ScopedTeams(visibility.AssetsAdmin),
		)
		// #873 — the post plane needs its own answer: posts.admin opens
		// the `private` tier in the post read rule, which search now
		// composes in full instead of a narrower copy of it.
		query.PostCaps = visibility.ResolvePostCaps(func(code string) bool { return id.Can(code) })
		// #1157 — the raw checker, for `field_definition.read_capability`.
		// Unlike its three neighbours there is nothing to resolve it into:
		// the capability code is data an operator typed into a field
		// definition. Same shape and same reason as
		// suggest.Request.CollectionCaps (#1078).
		query.CapChecker = func(code string) bool { return id.Can(code) }
	}

	// Phase 1.16.B-3 — if the caller supplied a `dsl=` param
	// (advanced-mode query), parse + compile + resolve any
	// similar_to:<uuid> to an embedding hint. The Engine's hybrid
	// path picks it up via Query.SimilarityHint.
	if dslInput != "" {
		if err := h.applyDSL(r, &query, dslInput); err != nil {
			if de, ok := err.(dsl.DSLError); ok {
				status := http.StatusBadRequest
				payload := map[string]any{"error": "dsl_error", "kind": int(de.Kind), "message": de.Message}
				if len(de.ValidFields) > 0 {
					payload["valid_fields"] = de.ValidFields
				}
				writeJSON(w, status, payload)
				return
			}
			if errors.Is(err, vector.ErrNotEmbedded) {
				writeJSON(w, http.StatusNotFound, map[string]string{"error": "similar_to_asset_not_embedded"})
				return
			}
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "dsl_parse_error"})
			return
		}
	}

	// #1173 sprint 25b: the cursor's order against the FINAL query's
	// order, now that `dsl=` and `filter=` have both folded into the
	// selection. DecodeCursor above validated structure only, because a
	// recent cursor is fine on a recent query and wrong on a relevance
	// one, and which of those this request is could not be known before
	// this line. Engine.Run asks again, fail-closed, for callers that do
	// not come through here.
	if err := checkCursorOrder(query); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_cursor"})
		return
	}

	res, err := h.Service.Execute(r.Context(), query)
	if err != nil {
		if errors.Is(err, ErrEmptyQuery) {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "query_required"})
			return
		}
		// #1173 sprint 25b: the engine's own refusals of a composed
		// query: an order mismatch it caught fail-closed, and `last:`
		// beside a similarity hint that arrived split across `dsl=` and
		// `filter=`. The second renders as the SAME dsl_error the
		// compiler produces for the all-DSL spelling, so the wire
		// contract is one whichever seam caught it.
		if errors.Is(err, ErrBadCursor) {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_cursor"})
			return
		}
		if de := (dsl.DSLError{}); errors.As(err, &de) {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "dsl_error", "kind": int(de.Kind), "message": de.Message})
			return
		}
		if h.Logger != nil {
			h.Logger.LogAttrs(r.Context(), slog.LevelWarn, "search.error",
				slog.String("err", err.Error()),
				slog.String("q", q),
			)
		}
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal_error"})
		return
	}

	// Render hits with the compact JSON projection.
	hits := make([]json.RawMessage, 0, len(res.Hits))
	for _, hit := range res.Hits {
		hits = append(hits, MarshalHitJSON(hit))
	}
	types_matched := make([]string, 0, len(res.TypesMatched))
	for _, t := range res.TypesMatched {
		types_matched = append(types_matched, string(t))
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"hits":               hits,
		"next_cursor":        EncodeCursor(res.NextCursor),
		"total_count":        res.TotalCount,
		"total_count_capped": res.TotalCountCapped,
		"types_matched":      types_matched,
	})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// applyDSL parses + compiles the caller's DSL string and mutates
// `query` with the extracted vector hint (via the search
// Service's embedding fetcher). Returns dsl.DSLError for parse
// failures, vector.ErrNotEmbedded when similar_to references an
// asset without a stored embedding.
//
// See canonical.go for the two conversions it drives: the compiled
// filter set folds into the same [facet.Selection] the `filter=`
// parameter produced, and the compiled FREE TEXT — not the raw DSL
// string — becomes the query's text.
func (h *Handler) applyDSL(r *http.Request, query *Query, input string) error {
	// #907 — the compiled field:value constraints, folded into the SAME
	// selection the `filter=` parameter produced. The two compose: a
	// caller can type `dsl=cat AND tag:sketch` and tick `extension: png`
	// on the rail, and both narrow the page.
	//
	// This is what the comment that used to sit here said did not exist —
	// "we don't have a Filters plumbing at Engine layer today, so the
	// compiled TSQuery is currently informational". It was accurate; the
	// plumbing is below.
	//
	// #1173 sprint 25a: through [CompileDSL], the one reading every
	// execution AND persistence path shares.
	compiled, sel, err := CompileDSL(input, query.Filters)
	if err != nil {
		return err
	}
	query.Filters = sel

	// Fold DSL free-text back into query.Text if the caller only
	// supplied `dsl=` — the Engine's BM25 path still consumes Text. A
	// pure-filter DSL (`tag:foo` alone) compiles to NO free text, so Text
	// stays empty and the request is a filter-only search, which
	// Engine.Run answers normally.
	//
	// ⛔ IT IS THE COMPILED FREE TEXT, NOT THE RAW DSL STRING (#1368).
	// This used to assign `input`, which meant the query's own structure
	// became part of what Postgres searched for: `(cat) AND extension:png`
	// reaches plainto_tsquery as `'cat' & 'extens' & 'png'`, so a filter
	// term doubles as a text requirement and a canonical saved query
	// returns near-nothing. See [dsl.CompiledQuery.FreeText] for why the
	// two spellings are equivalent for a text-only DSL and why they stop
	// being equivalent the moment filters are in the string.
	if query.Text == "" && compiled.FreeText != "" {
		query.Text = compiled.FreeText
	}
	if compiled.SimilarToAssetID == "" {
		return nil
	}
	// Resolve the anchor asset's embedding.
	assetID, perr := uuid.Parse(compiled.SimilarToAssetID)
	if perr != nil {
		return dsl.DSLError{Kind: dsl.SyntaxError, Message: "similar_to: value must be a UUID"}
	}
	if h.Service == nil || h.Service.Vector() == nil {
		return errors.New("search: vector fetcher not wired")
	}
	// Visibility gate: the target asset itself must be READABLE to the
	// caller. Otherwise a restricted asset's ID would leak its
	// neighbourhood to callers who can't see the source.
	//
	// #1066 — that was the stated intent from the start, and until now
	// the check could not deliver it: it composed the ROW predicate,
	// which for an ANY authenticated caller is soft-delete and nothing
	// more, so a signed-in stranger could anchor on a restricted asset
	// and get precisely the neighbourhood this comment says it prevents.
	// visibility.ContentReadableSQL is the missing conjunct, and it is
	// the right plane because the anchor's embedding IS the anchor's
	// picture, in derived form — using it as a query is reading it.
	//
	// The failure is deliberately vector.ErrNotEmbedded, i.e. the same
	// 404 an asset with no embedding produces: refusing distinguishably
	// would turn this into an oracle for "that id exists and is
	// restricted".
	caller := visibility.NewCaller(query.CallerUserRef)
	pred, err := visibility.Filter(r.Context(), visibility.EntityAsset, caller)
	if err != nil {
		return err
	}
	// $1 is the asset id; $2 is the caller ref and is bound only when
	// the readability fragment names it (pgx rejects an unreferenced
	// bound arg, and the fragment folds to empty for a system.admin /
	// content.read.all caller).
	args := []any{assetID}
	readFrag := visibility.ContentReadableSQL("", "$2", query.Caps)
	// #1117 — the mature axis on the ANCHOR. `similar_to:<uuid>` names an
	// asset, so this is the deep-link case ADR 0090 §3 puts on the
	// content plane: a disqualified viewer may not use a mature asset as
	// a ranking anchor any more than they may open it. Refusing here
	// keeps that refusal indistinguishable from "not embedded", which is
	// the whole point of the shape above — a distinguishable refusal
	// would confirm the id exists and is mature.
	//
	// Same $2, appended when EITHER fragment names it, for the reason
	// vector.Query records: two independently-folding fragments sharing
	// one placeholder is one boolean of offset arithmetic, not two.
	matureFrag := visibility.MatureFilterSQL(
		"", visibility.MatureOwnerColAsset, "$2",
		query.Mature, query.Caps.SystemAdmin)
	if readFrag != "" || matureFrag != "" {
		args = append(args, caller.UserRef)
	}
	frag, predArgs := pred.ToSQL("", len(args))
	args = append(args, predArgs...)
	var visible bool
	if err := h.Service.Pool().QueryRow(r.Context(), `
		SELECT EXISTS (SELECT 1 FROM assets WHERE id = $1`+readFrag+matureFrag+frag+`)
	`, args...).Scan(&visible); err != nil {
		return err
	}
	if !visible {
		return vector.ErrNotEmbedded
	}
	anchor, verr := h.Service.Vector().FetchAssetEmbedding(r.Context(), assetID)
	if verr != nil {
		return verr
	}
	query.SimilarityHint = anchor.Raw
	query.SimilarityHintProvider = anchor.Provider
	query.SimilarityHintModel = anchor.Model
	query.SimilarityHintModality = anchor.Modality
	query.SimilarityHintID = "asset:" + compiled.SimilarToAssetID
	if query.HybridWeight <= 0 {
		query.HybridWeight = compiled.HybridWeightSuggestion
	}
	return nil
}
