// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

package search

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/collections"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/search/dsl"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/search/vector"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/sysconfig"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/visibility"
)

// DefaultLimit is the /search page size when the caller doesn't
// specify one. Matches the browse-page default.
const DefaultLimit = 25

// MaxLimit caps caller-supplied limit — the handler rejects any
// value above this. Keeps a single request from monopolising the
// per-user rate-limit budget.
const MaxLimit = 100

// TotalCountCap is the number of exact matches we're willing to
// count. Beyond this the endpoint returns "10,000+" — matches the
// Google/GitHub/Linear pattern. Under the cap the count is exact.
const TotalCountCap = 10000

// Engine executes the unified search. Stateless + concurrency-
// safe; one per process. Constructed by boot; callers hand it a
// prepared Query and get back a QueryResult.
type Engine struct {
	Pool *pgxpool.Pool

	// previewLadder reports the operator's CONFIGURED preview variant
	// keys (#591), read per query from the cached sysconfig reader.
	// Installed by boot via SetPreviewLadder; nil in tests and in any
	// boot wire that predates the #850 card payload.
	//
	// Nil means "unknown", which LadderSatisfiedSQL resolves to false,
	// so a card falls back to the single `col` rung — the direction
	// that costs a responsive srcset rather than a wall of 404s.
	previewLadder sysconfig.PreviewLadderReader
}

// NewEngine constructs an Engine bound to the shared pool.
func NewEngine(pool *pgxpool.Pool) *Engine {
	return &Engine{Pool: pool}
}

// SetPreviewLadder installs the cached configured-ladder reader (#591).
// Same post-construction setter the assets / posts / collections /
// featured handlers take, wired from the ONE reader built at boot so all
// five agree on what the ladder is.
func (e *Engine) SetPreviewLadder(r sysconfig.PreviewLadderReader) { e.previewLadder = r }

// ladder returns the configured preview variant keys, or nil.
func (e *Engine) ladder(ctx context.Context) []string {
	if e.previewLadder == nil {
		return nil
	}
	return e.previewLadder(ctx)
}

// Run executes the query. Emits per-entity queries in parallel,
// normalises scores, merges, orders, cuts to the page, computes
// the next cursor, and stamps total counts.
func (e *Engine) Run(ctx context.Context, q Query) (QueryResult, error) {
	// WHAT COUNTS AS A SEARCH TO RUN.
	//
	// Empty text is allowed when the caller supplied a SimilarityHint —
	// the hybrid path can rank purely on vector similarity — and, since
	// #1157, when the caller supplied a FACET SELECTION.
	//
	// The selection arm is the fix for a dead arm that predates the
	// advanced page and is not specific to its `field:` dimension:
	// `/search?filter=extension:png` with no `q` returned 400
	// `query_required`, and so did every other dimension. "Everything at
	// pipeline stage Final" is the primary thing an advanced search page
	// exists to ask, and a filter is a complete question on its own — the
	// mature incumbent's browse IS a search with the query unspecified
	// (#1067), which is exactly this shape.
	//
	// Only a request carrying NONE of the three is empty.
	if q.Text == "" && q.SimilarityHint == "" && q.Filters.Empty() {
		return QueryResult{}, ErrEmptyQuery
	}
	// #1173 sprint 25b: THE RECENT ORDER'S TWO FAIL-CLOSED GATES, at the
	// single door every execution goes through, so a programmatic caller
	// (the saved executor, save-as, a test) gets the same refusal the
	// HTTP edge gives.
	//
	// A cursor is meaningful only in the order that minted it: a recent
	// cursor positions on a timestamp the relevance order never reads,
	// and a relevance cursor positions on a score the recent order never
	// reads. Either mismatch would silently serve page one again or an
	// arbitrary cut, so it is refused as a bad cursor.
	if err := checkCursorOrder(q); err != nil {
		return QueryResult{}, err
	}
	// And a window cannot be ranked by similarity: `last:` and
	// `similar_to:` are two orders for one query. The compiler refuses
	// the pair inside one DSL string; this is the seam that sees them
	// when they arrived split across `dsl=` and `filter=`. The SAME
	// value, so the wire contract is one. SimilarityHintID is checked
	// beside SimilarityHint because a caller could set the identifier
	// (the cache-key half) without the embedding, and either alone
	// means "this query ranks by proximity".
	_, recent := q.Filters.RecentWindow()
	if recent && (q.SimilarityHint != "" || q.SimilarityHintID != "") {
		return QueryResult{}, dsl.ErrLastWithSimilarity
	}
	limit := q.Limit
	if limit <= 0 {
		limit = DefaultLimit
	}
	if limit > MaxLimit {
		limit = MaxLimit
	}
	types := q.Types
	if len(types) == 0 {
		types = AllHitTypes()
	}

	// #910 — the PARENT gate for a container-scoped search.
	//
	// `collection:<id>` names an entity with its own read rule, unlike
	// the five dimensions that describe the row. Checked here rather than
	// at the handler edge because this is the single door every execution
	// goes through — /search, save-as-collection and the saved-search
	// notifier all land on Run — and a grant that lapsed between saving a
	// search and running it must stop the scoped query the same way it
	// stops a direct read. See [facet.Selection.Authorize] for why the
	// answer is an empty page rather than a 403, and why an unscoped
	// search pays nothing for this.
	// #1157 — the checker passed here is the RAW one when the handler
	// supplied it, falling back to the resolved content caps.
	// ContentCaps.Checker answers only `system.admin` and
	// `content.read.all`, which is everything the collection arm needs
	// (CanReadCollection checks system.admin alone) and nowhere near
	// enough for the field arm, whose capability code is data.
	allowed, err := q.Filters.Authorize(ctx, e.Pool,
		visibility.NewCaller(q.CallerUserRef), authorizeChecker(q))
	if err != nil {
		return QueryResult{}, fmt.Errorf("search: authorize filters: %w", err)
	}
	if !allowed {
		return QueryResult{Hits: []Hit{}, TypesMatched: types}, nil
	}

	// The per-entity queries each pull `limit * some multiplier`
	// so the cross-entity merge has enough headroom to sort. A 3x
	// multiplier keeps a single entity from monopolising the page
	// while still bounding the work.
	//
	// #1356 — THE MULTIPLIER IS HEADROOM FOR THE MERGE, AND IT USED TO BE
	// THE CEILING ON PAGE DEPTH AS WELL.
	//
	// The window was anchored at the top of the ranking on every request
	// and the cursor was applied to the fetched slice in Go, so a walk
	// could never reach past `Σ min(perEntityLimit, matches_of_that_type)`
	// — 75 of a truthfully-reported 523 at the default page size. The
	// window now MOVES with the cursor (see [keysetFragment]), so this
	// number is once again only what it says it is: how much each arm
	// over-fetches so the cross-entity merge has something to sort.
	perEntityLimit := limit * 3
	if perEntityLimit > MaxLimit*3 {
		perEntityLimit = MaxLimit * 3
	}

	// #1356 — the cursor reaches SQL on the TEXT path only.
	//
	// A hybrid query's ordering key is not the one the arms produce:
	// applyHybrid overwrites NormalisedScore with the weighted sum
	// (`hybrid = (1-w)*bm25 + w*cosine`) after the arms have returned,
	// and appends vector-only rows the arms never saw. A keyset built
	// from the BM25 half would therefore be positioned on a quantity the
	// page is not ordered by. That path keeps exactly the fetch-from-top
	// behaviour it has always had, including its own count contract
	// (#1364), until the embedding/CLIP arc can exercise it.
	//
	// ⚠️ The condition is the HINT, not the condition applyHybrid itself
	// runs under (`hint AND assets requested`). A similarity query that
	// excludes assets never reaches the merge and could be positioned
	// safely, but both embedding tables are empty on every stack this
	// runs on, so that arm cannot be exercised and the narrower gate
	// would be an untested distinction. Widening it is a one-line change
	// once #1364's arc can measure it.
	armCursor := q.Cursor
	if q.SimilarityHint != "" {
		armCursor = nil
	}

	// #1173 sprint 25b: the recent window, formed over the REQUESTED
	// types (all three when none were named), handed to every arm so
	// each renders the same union. nil in the relevance order, which
	// leaves every relevance statement byte-for-byte what it was.
	var win *recentWindow
	if recent {
		win = &recentWindow{types: types}
	}

	rawHits := make([]Hit, 0, perEntityLimit*len(types))
	perTypeCount := make(map[HitType]int, len(types))
	maxScoreByType := make(map[HitType]float64, len(types))

	for _, t := range types {
		hits, total, maxScore, err := e.runOne(ctx, t, q, perEntityLimit, armCursor, win)
		if err != nil {
			return QueryResult{}, fmt.Errorf("search: run %s: %w", t, err)
		}
		perTypeCount[t] = total
		maxScoreByType[t] = maxScore
		rawHits = append(rawHits, hits...)
	}

	// Normalise scores by per-entity max so cross-entity ordering
	// is on the same [0,1] scale. If an entity had zero hits we
	// leave the max at 0 and skip normalisation for that (empty)
	// group — no divide-by-zero.
	//
	// #1356 — THE DENOMINATOR IS THE ARM'S ANSWER NOW, NOT THE WINDOW'S.
	//
	// It used to be `max(RawScore)` over the rows this loop was handed,
	// which was the true per-query per-type maximum only because every
	// arm started at the top of `score DESC`. Once the window follows the
	// cursor that stops being true — page two's window does not contain
	// the maximum — so the arm reports the maximum over the whole
	// eligible set instead. ADR 0056 §1's "per-query per-entity max
	// score" is unchanged; what changed is that preserving it no longer
	// requires re-fetching the top of the ranking on every request.
	for i := range rawHits {
		mx := maxScoreByType[rawHits[i].Type]
		if mx > 0 {
			rawHits[i].NormalisedScore = rawHits[i].RawScore / mx
		}
		// Baseline: HybridScore mirrors NormalisedScore for
		// non-hybrid queries; the hybrid merge below overrides it
		// with the weighted sum when a SimilarityHint is present.
		rawHits[i].HybridScore = rawHits[i].NormalisedScore
	}

	// Phase 1.16.B-3 — hybrid ranking. When a SimilarityHint is
	// present AND assets are in the requested types, run a kNN
	// pass against asset_embedding_d768 and merge results into
	// the BM25 hit set.
	if q.SimilarityHint != "" && containsHitType(types, HitTypeAsset) {
		if err := e.applyHybrid(ctx, q, &rawHits); err != nil {
			return QueryResult{}, fmt.Errorf("search: hybrid merge: %w", err)
		}
	}

	// Order by (normalised_score DESC, id DESC, type DESC) so
	// the cursor's tie-breaker is a total order.
	//
	// #1173 sprint 25b: or, under `last:N`, by (recency DESC, id DESC,
	// type ASC), the one comparator recent.go spells; score never
	// orders a window, text-less or not.
	if recent {
		sort.SliceStable(rawHits, func(i, j int) bool {
			return recentKeyOf(rawHits[i]).before(recentKeyOf(rawHits[j]))
		})
	} else {
		sort.SliceStable(rawHits, func(i, j int) bool {
			if rawHits[i].NormalisedScore != rawHits[j].NormalisedScore {
				return rawHits[i].NormalisedScore > rawHits[j].NormalisedScore
			}
			if rawHits[i].ID != rawHits[j].ID {
				return rawHits[i].ID.String() > rawHits[j].ID.String()
			}
			return rawHits[i].Type > rawHits[j].Type
		})
	}

	// Apply the cursor cut — drop everything at-or-above the
	// last-page position. The cursor was emitted from the prior
	// call so the comparison is strict-less-than on the tuple.
	//
	// #1356 — this stays, and it is DELIBERATELY REDUNDANT on the text
	// path. [keysetFragment] renders the same predicate in SQL from the
	// same two float64 values, so for a text query every row that arrives
	// here already satisfies it and this loop copies the slice unchanged.
	// It is kept for two reasons: the hybrid path is still cut here and
	// only here, and a Go-side cut that agrees with the SQL one is what
	// makes a disagreement show up as a missing row in the walk guard
	// rather than as a duplicate in a reader's page.
	if q.Cursor != nil {
		cut := *q.Cursor
		filtered := rawHits[:0]
		for _, h := range rawHits {
			after := cursorLess(h, cut)
			if recent {
				// The recent cut: keep the hit when the cursor's key
				// sorts before it, the same comparator the merge used.
				after = recentKeyOfCursor(cut).before(recentKeyOf(h))
			}
			if after {
				filtered = append(filtered, h)
			}
		}
		rawHits = filtered
	}

	// Cut to the page + compute next cursor from the tail.
	var next *Cursor
	if len(rawHits) > limit {
		tail := rawHits[limit-1]
		next = &Cursor{
			LastScore: tail.NormalisedScore,
			LastID:    tail.ID,
			LastType:  tail.Type,
		}
		if recent {
			// A recent cursor carries the recency key and no score;
			// EncodeCursor writes the shape from Order.
			next = &Cursor{
				Order:       OrderRecent,
				LastRecency: tail.recency,
				LastID:      tail.ID,
				LastType:    tail.Type,
			}
		}
		rawHits = rawHits[:limit]
	}

	// Total count: sum per-entity totals; cap flag if any entity
	// reported a cap or the sum exceeded the cap. Exact and uncapped
	// inside a recent window; see assembleTotal.
	totalCount, capped := assembleTotal(perTypeCount, recent)

	return QueryResult{
		Hits:             rawHits,
		NextCursor:       next,
		TotalCount:       totalCount,
		TotalCountCapped: capped,
		TypesMatched:     types,
		Facets:           nil, // B-2 placeholder
	}, nil
}

// containsHitType is a tiny lookup helper used by the hybrid gate.
// authorizeChecker returns the capability lookup [facet.Selection.Authorize]
// should use for this query.
//
// The raw checker is a SUPERSET of the resolved one — it is the same
// identity the resolved values were computed from — so ORing them costs
// nothing and cannot narrow. The fallback matters for the internal
// callers that build a Query without going through the HTTP edge (the
// saved-search notifier, save-as-collection, tests): they keep exactly
// the collection-arm behaviour they had before #1157, rather than
// silently losing the admin disjunct to a nil checker.
func authorizeChecker(q Query) visibility.CapabilityChecker {
	resolved := q.Caps.Checker()
	if q.CapChecker == nil {
		return resolved
	}
	raw := q.CapChecker
	return func(code string) bool { return raw(code) || resolved(code) }
}

func containsHitType(types []HitType, want HitType) bool {
	for _, t := range types {
		if t == want {
			return true
		}
	}
	return false
}

// applyHybrid runs a kNN pass against asset_embedding_d768 and
// merges the results into rawHits per the hybrid ranking formula:
//
//	hybrid = (1 - w) * bm25_normalised + w * cosine_similarity
//
// Assets already in the BM25 hit set gain a VectorScore + updated
// HybridScore; assets found ONLY by the vector pass are appended
// with zero BM25 score.
//
// Hits scoring below q.SimilarityThreshold are dropped (only in
// hybrid + pure-vector modes; a pure-BM25 query bypasses).
//
// This function mutates the slice via the pointer so the caller
// can re-sort against the updated HybridScore field afterwards.
func (e *Engine) applyHybrid(ctx context.Context, q Query, hits *[]Hit) error {
	// Weight defaults: pure-vector when text is empty, mid when
	// both text + hint present, honour caller override otherwise.
	w := q.HybridWeight
	if w <= 0 {
		if q.Text == "" {
			w = 1.0
		} else {
			w = DefaultHybridWeight
		}
	}
	if w > 1 {
		w = 1
	}
	threshold := q.SimilarityThreshold

	limit := q.Limit
	if limit <= 0 {
		limit = DefaultLimit
	}
	anchor := vector.Anchor{
		Raw:      q.SimilarityHint,
		Provider: q.SimilarityHintProvider,
		Model:    q.SimilarityHintModel,
		Modality: q.SimilarityHintModality,
	}
	// #1066 — q.Caps, not just the ref. The kNN is gated at the CONTENT
	// plane as well as the row plane, so a content.read.all holder still
	// gets a ranked catalogue and a stranger stops ranking assets whose
	// picture they may not read. Caps travel on the Query for the same
	// reason the other two capability sets do: the result cache keys on
	// the Query value alone, and a capability the key cannot see is a
	// stale unredacted page after a revoke (cache.go).
	// #1117 — and q.Mature, for the identical reason one rung up: the
	// embedding is a derived copy of the picture, so a disqualified
	// viewer must not rank against it. It rides the Query and therefore
	// the cache key, which is what keeps an opted-in reader's warm
	// ranking from being served to an opted-out one.
	vecHits, err := vector.Query(ctx, e.Pool, anchor,
		visibility.NewCaller(q.CallerUserRef), q.Caps, q.Mature, threshold, limit*VectorOverfetchMultiplier)
	if err != nil {
		return err
	}

	// Merge into the existing hit set. Assets in both sets get
	// updated in-place; vector-only assets require a fresh row
	// lookup for the Hit projection (title, description, etc.).
	idx := make(map[[16]byte]int, len(*hits))
	for i, h := range *hits {
		if h.Type != HitTypeAsset {
			continue
		}
		idx[h.ID] = i
	}
	newRows := make([]Hit, 0, 8)
	for _, vh := range vecHits {
		if pos, ok := idx[vh.AssetID]; ok {
			(*hits)[pos].VectorScore = vh.Similarity
			(*hits)[pos].HybridScore = (1-w)*(*hits)[pos].NormalisedScore + w*vh.Similarity
			continue
		}
		newRows = append(newRows, Hit{
			Type:            HitTypeAsset,
			ID:              vh.AssetID,
			VectorScore:     vh.Similarity,
			HybridScore:     w * vh.Similarity,
			NormalisedScore: w * vh.Similarity, // cursor sort uses this
		})
	}

	// Enrich vector-only hits with their asset row projection so
	// the response body carries titles + timestamps.
	//
	// #907 — this is also where the facet selection reaches the vector
	// path. A kNN pass is ranked by embedding proximity and knows
	// nothing about tags or extensions, so without the filter on the
	// enrich query a `similar_to:` search would quietly re-admit every
	// row the caller had just filtered out. The BM25 half needs no such
	// care: those rows came back from runAssets, already filtered.
	if len(newRows) > 0 {
		kept, err := e.enrichAssetHits(ctx, q, newRows)
		if err != nil {
			return err
		}
		*hits = append(*hits, kept...)
	}

	// For BM25-hits WITHOUT vector match (VectorScore=0), rescale
	// HybridScore = (1-w) * NormalisedScore so BM25-only hits
	// don't dominate a pure-vector query. NormalisedScore mirrors
	// this so the sort + cursor comparison happen on one field.
	for i := range *hits {
		if (*hits)[i].Type != HitTypeAsset {
			continue
		}
		if (*hits)[i].VectorScore == 0 {
			(*hits)[i].HybridScore = (1 - w) * (*hits)[i].NormalisedScore
		}
		// Threshold filter fires only in hybrid + pure-vector
		// modes (skip when weight = 0 — that's pure-BM25).
		(*hits)[i].NormalisedScore = (*hits)[i].HybridScore
	}
	if threshold > 0 && w > 0 {
		filtered := (*hits)[:0]
		for _, h := range *hits {
			if h.Type == HitTypeAsset && h.HybridScore < threshold {
				continue
			}
			filtered = append(filtered, h)
		}
		*hits = filtered
	}
	return nil
}

// enrichAssetHits fills in the Title / Summary / timestamps for
// asset hits that arrived via the vector path (no BM25 row scan).
// One IN-clause query keeps the round-trip bounded regardless of
// how many vector-only hits arrived.
//
// Returns the SURVIVING hits: a row the projection query did not hand
// back is dropped rather than emitted half-filled. Before #907 that
// could only happen when an asset was deleted between the two queries
// (and produced a blank card); now it is also how the facet selection
// removes a vector candidate, so the drop is load-bearing.
func (e *Engine) enrichAssetHits(ctx context.Context, q Query, hits []Hit) ([]Hit, error) {
	if len(hits) == 0 {
		return nil, nil
	}
	ids := make([][16]byte, 0, len(hits))
	for _, h := range hits {
		ids = append(ids, h.ID)
	}
	// $1=ids, $2=caller ref, $3=ladder; the selection continues at $4.
	// $2 is the caller ref this statement has already bound, so a
	// dimension whose predicate carries a per-row readability conjunct
	// (facet.FacetKind's post arm) reads it from there rather than
	// binding a second copy of the same value.
	selFrag, selArgs, satisfiable := q.Filters.SQL(
		visibility.EntityAsset, "assets", 3, renderContextOf(q, "$2"))
	if !satisfiable {
		return nil, nil
	}
	if !q.Filters.Empty() {
		// The same readability conjunct runAssets applies under a
		// filter, for the same reason — see the long comment there.
		//
		// #1056 — and on the same PLANE as it, which is why this moved in
		// the same change. The vector/hybrid path reaches the projection
		// with rows the BM25 path never text-matched, so a narrower
		// conjunct here would drop a filtered hit for the one caller the
		// facet rail had just counted: the team-scoped assets.admin
		// holder. Three clauses, one plane.
		selFrag += visibility.FieldsReadableSQL("assets", "$2",
			visibility.NewCaller(q.CallerUserRef), q.Caps, mutCapsOf(q))
	}
	// The readability columns ride along in the same pass (#899). This
	// query has no visibility predicate of its own — it trusts
	// vector.Query to have pre-filtered the ids — so before #899 there
	// was NOTHING here between the assets table and the caller's JSON.
	// That was sound only as long as no future caller handed it
	// unfiltered ids; the per-row decision below no longer depends on
	// that promise.
	caller, caps := callerOf(q)
	mut := mutCapsOf(q)
	rows, err := e.Pool.Query(ctx, `
		SELECT id, title, description, owner_user_ref, origin_server_id,
		       thumbhash, created_at, updated_at,
		       `+visibility.FieldsColumnsSQL("assets", "$2", caller)+`,
		       `+assetCardColumnsSQL("assets", "$3")+`
		  FROM assets
		 WHERE id = ANY($1::UUID[])
		   AND deleted_at IS NULL`+selFrag+`
	`, append([]any{ids, callerRefOf(q), e.ladder(ctx)}, selArgs...)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	byID := make(map[[16]byte]Hit, len(hits))
	for rows.Next() {
		var (
			id        uuid.UUID
			title     string
			descr     string
			owner     *int64
			origin    *uuid.UUID
			thumb     []byte
			created   time.Time
			updated   time.Time
			fr        visibility.FieldsRow
			ownerName string
			card      assetCardRow
		)
		dest := append([]any{
			&id, &title, &descr, &owner, &origin, &thumb, &created, &updated,
			&fr.Sensitivity, &fr.Status, &fr.ProcessingStatus, &fr.OwnerUserRef,
			&fr.TeamID, &fr.IsTeamMember, &ownerName,
		}, card.scanDest()...)
		if err := rows.Scan(dest...); err != nil {
			return nil, err
		}
		fr.ApplyMutationCaps(mut)
		if !visibility.FieldsReadable(fr, caller, caps) {
			// The projection carries nothing but the marker and the
			// owner's name — note the thumbhash in particular is a
			// blurred picture of the content, not a neutral hint. The
			// #850 card payload is on the other branch for the same
			// reason.
			byID[id] = Hit{Restricted: true, OwnerDisplayName: ownerName}
			continue
		}
		// PreviewReadable, not `true` (#939): a mutation holder reaches
		// this branch on the field plane and must still get no blur and
		// no availability flags.
		extra := assetCardExtra(card, thumb, visibility.PreviewReadable(fr, caller, caps))
		byID[id] = Hit{
			Title:          title,
			Summary:        truncate(descr, 240),
			OwnerUserRef:   owner,
			OriginServerID: origin,
			CreatedAt:      created,
			UpdatedAt:      updated,
			ExtraJSON:      extra,
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	kept := make([]Hit, 0, len(hits))
	for i, h := range hits {
		enriched, ok := byID[h.ID]
		if !ok {
			// Not in the projection: soft-deleted between the two
			// queries, or excluded by the facet selection above. Either
			// way this hit has no row behind it.
			continue
		}
		if enriched.Restricted {
			// Replace the WHOLE hit rather than copying the readable
			// fields across — the scores are carried over explicitly by
			// withheldHit and nothing else is.
			kept = append(kept, withheldHit(hits[i], enriched.OwnerDisplayName))
			continue
		}
		hits[i].Title = enriched.Title
		hits[i].Summary = enriched.Summary
		hits[i].OwnerUserRef = enriched.OwnerUserRef
		hits[i].OriginServerID = enriched.OriginServerID
		hits[i].CreatedAt = enriched.CreatedAt
		hits[i].UpdatedAt = enriched.UpdatedAt
		hits[i].ExtraJSON = enriched.ExtraJSON
		kept = append(kept, hits[i])
	}
	return kept, nil
}

// DefaultHybridWeight is the fallback when the caller doesn't
// specify one AND the query has both text + hint. 0.5 balances
// BM25 relevance against vector proximity.
const DefaultHybridWeight = 0.5

// VectorOverfetchMultiplier bounds how many vector candidates we
// pull relative to the requested page limit. Larger = more
// headroom for the BM25 merge; smaller = less DB work per query.
const VectorOverfetchMultiplier = 5

// cursorLess reports whether hit h ordering-comes-after the
// cursor's position (i.e. h should be on a later page than the
// one whose tail was `cut`). Ordering is (score DESC, id DESC,
// type DESC), so "after" is strictly-less-than on the tuple.
func cursorLess(h Hit, cut Cursor) bool {
	if h.NormalisedScore != cut.LastScore {
		return h.NormalisedScore < cut.LastScore
	}
	if h.ID.String() != cut.LastID.String() {
		return h.ID.String() < cut.LastID.String()
	}
	return h.Type < cut.LastType
}

// runOne executes the per-entity ranked query + a count-with-cap
// query, returning up to `limit` hits from the window that begins at
// `cur`, the (capped) total count of the whole eligible set, and the
// per-query maximum raw score for this entity type.
//
// `cur` is nil for the first page and for the hybrid path; see the
// [keysetFragment] contract for what a non-nil cursor does to the
// window, and Run for why hybrid does not use one.
//
// `win` is the recent window (#1173, sprint 25b), nil in the relevance
// order. Under a window the arm orders and keysets on its recency clock,
// renders the window's union from the arms `win` names, and measures no
// score maximum.
func (e *Engine) runOne(ctx context.Context, t HitType, q Query, limit int, cur *Cursor, win *recentWindow) ([]Hit, int, float64, error) {
	switch t {
	case HitTypeAsset:
		return e.runAssets(ctx, q, limit, cur, win)
	case HitTypeCollection:
		return e.runCollections(ctx, q, limit, cur, win)
	case HitTypePost:
		return e.runPosts(ctx, q, limit, cur, win)
	}
	return nil, 0, 0, fmt.Errorf("search: unknown hit type %q", t)
}

// keysetFragment renders the SQL that positions ONE entity arm after the
// page cursor, and returns the arguments it binds. Empty fragment and no
// arguments for the first page.
//
// # Why the arm has to be positioned in SQL at all (#1356)
//
// Every arm used to start at the top of its ranking and the cursor was
// applied to the merged slice in Go, so a walk could reach at most
// `perEntityLimit` rows of each type no matter how many matched. The
// count statement had no such truncation, which is how `/search` came to
// report 523 results and hand over 75 of them.
//
// # Why the ordering key survives the move, exactly
//
// The page is ordered on `NormalisedScore = RawScore / maxScoreByType`,
// which does not exist as a column: the arms rank on raw `score DESC`.
// The two are ordering-equivalent WITHIN a type — dividing by a positive
// per-type constant is monotonic — so an arm could be positioned on raw
// score alone if the cursor carried one. It does not: ADR 0056 §1 fixes
// the payload at `{last_score, last_id, last_type}` and `last_score` is
// the NORMALISED value, which is the only form that means the same thing
// to all three arms in a mixed-type merge.
//
// So this renders the normalisation into SQL rather than inverting it in
// Go. `(score::FLOAT8 / $max::FLOAT8)` is the same IEEE-754 division on
// the same two doubles that [Engine.Run] performs, so the two agree
// bit-for-bit and the boundary row cannot be delivered twice or skipped.
// ⛔ Do not "simplify" this to `score < last_score * max`: multiplying
// back is a DIFFERENT rounding and would put the boundary row on either
// side of the cut depending on the values.
//
// `maxScore` is the per-query per-type maximum over the whole eligible
// set, which the caller obtains from its own statement precisely because
// the window no longer starts at the maximum.
//
// # The tuple
//
// Ordering is `(NormalisedScore DESC, ID DESC, Type DESC)`, so "after
// the cursor" is strictly-less-than on that tuple, and a row comparison
// says that in one expression — which also means the score expression is
// mentioned ONCE rather than three times.
//
// The third component is constant within an arm: every row here has type
// `t`. When `t` sorts after the cursor's type, the arm's rows at the
// cursor's exact (score, id) are on the far side of the cut, and `<=` is
// how a row comparison spells that. This mirrors [cursorLess] term for
// term; the two must keep agreeing, and the walk guard is what notices
// if they stop.
func keysetFragment(t HitType, cur *Cursor, maxScore float64, scoreExpr, idCol string, base int) (string, []any) {
	if cur == nil {
		return "", nil
	}
	args := []any{cur.LastScore, cur.LastID}
	// A type whose whole eligible set scores zero — a filter-only search
	// ranks `plainto_tsquery('english', '')` at 0 for every row — is left
	// unnormalised by Run rather than divided by zero, and its rows order
	// on the id tie-break alone. Rendering the constant keeps this
	// fragment agreeing with that branch instead of inventing a
	// denominator for it.
	norm := `0::FLOAT8`
	if maxScore > 0 {
		norm = `((` + scoreExpr + `)::FLOAT8 / $` + strconv.Itoa(base+3) + `::FLOAT8)`
		args = append(args, maxScore)
	}
	op := `<`
	if string(t) < string(cur.LastType) {
		op = `<=`
	}
	frag := "\n\t\t   AND ROW(" + norm + ", " + idCol + ") " + op +
		" ROW($" + strconv.Itoa(base+1) + "::FLOAT8, $" + strconv.Itoa(base+2) + "::UUID)"
	return frag, args
}

// ErrEmptyQuery is returned by Run when q.Text is empty. HTTP
// handler maps to 400 {"error": "query_required"}.
var ErrEmptyQuery = errors.New("search: query text is required")

// ---------------------------------------------------------------------------
// Per-entity queries
//
// Each returns:
//   - the top `limit` hits, ranked by ts_rank_cd
//   - the total count of matches (capped at TotalCountCap+1 so the
//     engine can flag the cap)
//
// Visibility gates mirror the existing per-entity list handlers
// (see doc.go).
// ---------------------------------------------------------------------------

// runAssets queries the assets table. Visibility gate composed via
// visibility.Predicate — see the shared package (Phase 1.16.B-2).
// The base search_text @@ predicate stays inline; the visibility
// AND clause is appended by the shared helper.
func (e *Engine) runAssets(ctx context.Context, q Query, limit int, cur *Cursor, win *recentWindow) ([]Hit, int, float64, error) {
	caller, caps := callerOf(q)
	mut := mutCapsOf(q)
	pred, err := visibility.Filter(ctx, visibility.EntityAsset, caller)
	if err != nil {
		return nil, 0, 0, err
	}
	// $1=query, $2=limit, $3=caller ref, $4=configured ladder,
	// predicate args start at $5, then the recent window's arms (#1173
	// sprint 25b, none in the relevance order), and the facet
	// selection's args continue after those.
	visFrag, visArgs := pred.ToSQL("", 4)
	arms, armArgs, err := recentArms(ctx, q, win, 4+len(visArgs))
	if err != nil {
		return nil, 0, 0, err
	}
	selFrag, selArgs, satisfiable := q.Filters.SQL(
		visibility.EntityAsset, "assets", 4+len(visArgs)+len(armArgs), recentContextOf(q, "$3", arms))
	if !satisfiable {
		return nil, 0, 0, nil
	}
	// #907 — THE FILTER READABILITY CONJUNCT, and it applies ONLY under
	// an active filter.
	//
	// A FILTER asks a question about a COLUMN. `extension:png` asks
	// "which of these is a png", and answering it about a row whose
	// columns are withheld hands over the very field #899 removed from
	// that row's payload — with a narrow enough selection, the filter IS
	// the item. It is the same judgement the facet counts already make
	// one level up (see facet.buildAssetVisibilityAppendedSQL), and it
	// must be the same one, or the count on the rail would stop equalling
	// the result set that ticking it returns.
	//
	// The FIELD plane, matching the aggregators' clause exactly (#1056).
	//
	// It was ContentCaps only until then, and the note here recorded why:
	// a team-scoped `assets.admin` holder is owed the FIELDS of assets
	// they administer (#939, ADR 0064), so the conjunct was narrower than
	// the holder's actual rights — deliberately, because widening it
	// alone would have made this clause disagree with the facet counts,
	// and the rail's number must equal the size of the set that ticking
	// it returns. #1056 put MutationCaps on facet.Request and moved BOTH
	// clauses to FieldsReadableSQL in one change. They must keep moving
	// together: a filter that admits a row the count excluded shows
	// `png 7` and returns 8.
	//
	// The MATCH conjunct below has carried the mutation disjunct since
	// #902, so this brings the filter into line with it too — all three
	// asset clauses on one plane.
	if !q.Filters.Empty() {
		selFrag += visibility.FieldsReadableSQL("assets", "$3", caller, q.Caps, mut)
	}

	// #902 — THE MATCH CONJUNCT, and it applies ALWAYS.
	//
	// The text match is itself a disclosure channel: `@@` decides in SQL
	// whether the row comes back, so a caller who searches a phrase that
	// occurs only in a restricted asset's title watches total_count move
	// 0→1 and has recovered a word #899 withheld — then walks the rest of
	// the title one token at a time. Withholding the payload after the
	// fact cannot close that; only the match can. visibility's
	// AssetSearchMatchSQL is the single place the rule lives, and browse
	// (`/assets?q=`) composes its `?q=` from the SAME fragment, because a
	// fix confined to this package would leave the identical recovery
	// available one endpoint over.
	//
	// What does NOT change: ADR 0064 keeps the restricted row LISTED, and
	// an unfiltered browse still renders it as a placeholder with its
	// owner's name. total_count keeps its policy of counting every row
	// the query MATCHED, whether or not the caller can open it — it is
	// what "matched" means that narrowed, and it narrowed identically for
	// the hits and the count, so the number and the array still agree.
	// The absence is not a fresh oracle: a row the caller cannot read
	// matches no query, for EVERY query equally, which is the same
	// value-independence argument the filter conjunct above rests on.
	matchFrag := visibility.AssetSearchMatchSQL(
		"assets", `plainto_tsquery('english', $1)`, "$3",
		caller, q.Caps, mut)

	// #1157 — A FILTER-ONLY SEARCH DROPS THE `@@` HALF AND KEEPS THE
	// SECURITY HALF.
	//
	// `plainto_tsquery('english', '')` is the EMPTY tsquery and
	// `search_text @@ ''` is false for every row, so a text-less search
	// that kept this conjunct would return nothing no matter what the
	// caller filtered on. What has to go is the text predicate; what must
	// NOT go with it is `FieldsReadableSQL`, which is the other half of
	// AssetSearchMatchSQL and the whole of #902's gate.
	//
	// So this rebuilds the conjunct as the field plane ALONE rather than
	// skipping matchFrag. The #907 filter conjunct above already appends
	// the identical expression whenever a selection is active — and a
	// filter-only search always has one — so this is belt and braces.
	// That is deliberate: making the gate depend on the other branch
	// staying non-empty would be a security property held up by an `if`
	// somewhere else, which is how #1065's convention-only rule got
	// filed. Two identical conjuncts AND together to themselves.
	//
	// ⚠️ The condition is `Text == "" AND a selection exists`, never
	// `Text == ""` alone. A similarity-only query (empty text, a
	// SimilarityHint, no filters) reaches here too, and today its text
	// leg deliberately matches NOTHING — applyHybrid contributes the
	// vector hits separately. Widening on empty text alone would turn
	// that leg into "every asset", unranked and unfiltered.
	//
	// The `TRUE` seed is load-bearing, not filler: this fragment is
	// spliced straight after `WHERE`, so it has to be a standalone
	// boolean, and FieldsReadableSQL returns the EMPTY string for a
	// system.admin / content.read.all / global assets.admin caller. A
	// bare `(` + fragment + `)` would render `()` for exactly those
	// callers — a syntax error on the admin path, which is the path most
	// likely to be used to test this.
	//
	// `$1` is REFERENCED as a typed tautology rather than dropped. It is
	// still bound (the hits query ranks on it), but the COUNT statement's
	// only mention of it was the predicate now being removed, and pgx
	// rejects a statement bound with an argument it never names —
	// `could not determine data type of parameter $1`. Same tautology
	// trick, and same reason, as the `$3`/`$4` references below.
	//
	// ⚠️ THE INNER PARENTHESES AROUND THE TAUTOLOGY ARE LOAD-BEARING.
	// `AND` binds tighter than `OR`, so writing it unparenthesised would
	// parse as `($1 IS NOT NULL) OR (TRUE AND <field plane>)` — a
	// disjunction that is TRUE for every row and SHEDS THE SECURITY
	// CONJUNCT entirely. Grouped, it is `(<tautology>) AND (<field
	// plane>)`, which is what it has to be.
	if q.Text == "" && !q.Filters.Empty() {
		matchFrag = `(($1::TEXT IS NOT NULL OR TRUE)` +
			visibility.FieldsReadableSQL("assets", "$3", caller, q.Caps, mut) + `)`
	}

	// #1117 — THE MATURE CONJUNCT, and it is DELIBERATELY NOT INSIDE
	// matchFrag.
	//
	// Folding it into AssetSearchMatchSQL would have been the tidier
	// diff and it is the wrong shape twice over. First, that fragment is
	// shared with browse (`/assets?q=`), where it is wrapped in
	// `($4 IS NULL OR …)` — so a mature conjunct riding inside it would
	// apply only when the caller typed something, and a disqualified
	// viewer would stop FINDING mature work by name while still being
	// handed it on unfiltered browse. Second, ADR 0090 §1 is explicit
	// that the two axes are ANDed and never merged: `sensitivity` answers
	// who is ALLOWED and `mature` answers who has OPTED IN, and putting
	// the second inside the function named for the first is how a reader
	// six months from now concludes there is one combined rule.
	//
	// So it is a sibling term, appended beside visFrag in BOTH statements
	// below. Both, not one: the count and the hits must narrow together
	// or `total_count` becomes an oracle the array is not — a
	// disqualified viewer would see the number move 0→1 for a phrase that
	// occurs only in a mature asset's title, which is #902's recovery
	// attack with a different withheld value.
	//
	// `$3` is the caller ref, already bound and already referenced as a
	// tautology by the count statement, so this adds no placeholder and
	// no renumbering.
	matureFrag := visibility.MatureFilterSQL(
		"assets", visibility.MatureOwnerColAsset, "$3",
		q.Mature, q.Caps.SystemAdmin)

	const assetScoreExpr = `ts_rank_cd(search_text, plainto_tsquery('english', $1))`

	// #1356 — the per-query maximum, and why a paged request pays for its
	// own statement.
	//
	// On the first page the window starts at the top of `score DESC`, so
	// the maximum is the first row back and the caller reads it off the
	// hits for free. From the second page on the window has moved past
	// it, and the denominator ADR 0056 §1 mandates is no longer anywhere
	// in the result — so it is measured over the whole eligible set, from
	// the SAME fragments the hits and the count splice.
	//
	// ⚠️ `$2` is the row limit and this statement must not apply one: a
	// MAX under a LIMIT is the maximum of an arbitrary subset. It is
	// referenced as a tautology instead, for the reason the count's
	// tautologies below spell out — pgx rejects a statement bound with an
	// argument it never names, and renumbering the shared fragments per
	// statement is the off-by-one ADR 0063's placeholder discipline
	// exists to avoid.
	ladder := e.ladder(ctx)
	predArgs := append(append(append([]any{}, visArgs...), armArgs...), selArgs...)
	baseArgs := append([]any{q.Text, limit, callerRefOf(q), ladder}, predArgs...)
	var maxScore float64
	if cur != nil && win == nil {
		sqlMax := `
		SELECT COALESCE(MAX(` + assetScoreExpr + `), 0)::FLOAT8
		  FROM assets
		 WHERE ` + matchFrag + `
		   AND ($2::BIGINT IS NULL OR TRUE)
		   AND ($3::BIGINT IS NULL OR TRUE)
		   AND ($4::TEXT[] IS NULL OR TRUE)` + visFrag + matureFrag + selFrag
		var err error
		maxScore, err = e.scalarFloat(ctx, sqlMax, baseArgs...)
		if err != nil {
			return nil, 0, 0, err
		}
	}
	// #1173 sprint 25b: the order and the keyset follow the window:
	// recency (created_at) under `last:N`, score otherwise. The two
	// keysets are different functions on purpose; see recent.go.
	orderBy := `score DESC, id DESC`
	keysetFrag, keysetArgs := keysetFragment(HitTypeAsset, cur, maxScore,
		assetScoreExpr, "id", 4+len(predArgs))
	if win != nil {
		orderBy = `created_at DESC, id DESC`
		keysetFrag, keysetArgs = recentKeysetFragment(HitTypeAsset, cur, "created_at", "id", 4+len(predArgs))
	}

	sqlHits := `
		SELECT id, title, description, owner_user_ref, origin_server_id,
		       thumbhash, created_at, updated_at,
		       ` + assetScoreExpr + ` AS score,
		       ` + visibility.FieldsColumnsSQL("assets", "$3", caller) + `,
		       ` + assetCardColumnsSQL("assets", "$4") + `
		  FROM assets
		 WHERE ` + matchFrag + visFrag + matureFrag + selFrag + keysetFrag + `
		 ORDER BY ` + orderBy + `
		 LIMIT $2
	`
	sqlCount := `
		SELECT COUNT(*)::BIGINT FROM (
			SELECT 1 FROM assets
			 WHERE ` + matchFrag + `
			   -- $3 is the caller ref and $4 the configured preview
			   -- ladder. $4 is read only by the hits query's card
			   -- columns; $3 is read by the match fragment above — but
			   -- ONLY when that fragment renders a readability conjunct
			   -- at all, and it renders NOTHING for a system.admin /
			   -- content.read.all / global assets.admin caller (#902).
			   -- So both are REFERENCED here as tautologies rather than
			   -- dropped, because pgx rejects a statement bound with more
			   -- args than it names and the alternative — renumbering the
			   -- shared predicate fragment per statement — is exactly the
			   -- off-by-one ADR 0063's placeholder discipline exists to
			   -- avoid. Do not "clean these up": for the caps-holding
			   -- caller they are the only mention $3 gets.
			   AND ($3::BIGINT IS NULL OR TRUE)
			   AND ($4::TEXT[] IS NULL OR TRUE)` + visFrag + matureFrag + selFrag + `
			 LIMIT $2
		) x
	`
	// Compose args: $1=query text, $2=limit, $3=caller ref, then
	// visibility args. Both statements bind $3 whether or not they name
	// it, so the shared predicate fragment's placeholder indexes line up
	// in both (ADR 0063 placeholder discipline).
	//
	// total_count counts every row the query MATCHED, readable or not —
	// it does not second-guess the match. That is the same policy it has
	// always had; what #902 changed is the definition of "matched", and
	// it changed it in the SAME fragment for the hits and the count, so
	// the number and the array still agree and the count still cannot
	// become an oracle the array is not already.
	//
	// #907 — the selection's args ride on the END of both lists, after
	// the predicate's, because selFrag numbered its placeholders from
	// 4+len(visArgs). Both statements splice the SAME two fragments in
	// the SAME order, which is what keeps the indexes aligned across
	// them; the tautologies above are load-bearing for exactly that
	// reason and must not be "cleaned up".
	//
	// #1356 — the keyset's args ride on the very end of the HITS list and
	// on no other, because the cursor positions the window and must never
	// touch the count. That is what keeps `total_count` the size of the
	// whole eligible set while the array walks it a page at a time.
	hitsArgs := append(append([]any{}, baseArgs...), keysetArgs...)
	countArgs := append([]any{q.Text, TotalCountCap + 1, callerRefOf(q), ladder}, predArgs...)
	rows, err := e.Pool.Query(ctx, sqlHits, hitsArgs...)
	if err != nil {
		return nil, 0, 0, err
	}
	defer rows.Close()
	hits := make([]Hit, 0, limit)
	for rows.Next() {
		var (
			id        uuid.UUID
			title     string
			descr     string
			owner     *int64
			origin    *uuid.UUID
			thumb     []byte
			created   time.Time
			updated   time.Time
			score     float64
			fr        visibility.FieldsRow
			ownerName string
			card      assetCardRow
		)
		dest := append([]any{
			&id, &title, &descr, &owner, &origin, &thumb, &created, &updated, &score,
			&fr.Sensitivity, &fr.Status, &fr.ProcessingStatus, &fr.OwnerUserRef,
			&fr.TeamID, &fr.IsTeamMember, &ownerName,
		}, card.scanDest()...)
		if err := rows.Scan(dest...); err != nil {
			return nil, 0, 0, err
		}
		fr.ApplyMutationCaps(mut)
		// #899 — the row STAYS (ADR 0064 gates content, not rows), but
		// an asset the caller cannot open hands over none of its
		// columns. The predicate above decided whether the row is
		// listed; this decides what the listing says.
		//
		// #850 widened what a readable hit carries. It changed nothing
		// here on purpose: the card payload is built on the far side of
		// this branch, so a wider `extra` cannot reach a caller who
		// fails the gate.
		if !visibility.FieldsReadable(fr, caller, caps) {
			hits = append(hits, withheldHit(Hit{
				Type: HitTypeAsset, ID: id, RawScore: score, recency: created,
			}, ownerName))
			continue
		}
		// PreviewReadable, not `true` (#939) — see enrichAssetHits.
		extra := assetCardExtra(card, thumb, visibility.PreviewReadable(fr, caller, caps))
		hits = append(hits, Hit{
			Type:           HitTypeAsset,
			ID:             id,
			Title:          title,
			Summary:        truncate(descr, 240),
			OwnerUserRef:   owner,
			OriginServerID: origin,
			CreatedAt:      created,
			UpdatedAt:      updated,
			RawScore:       score,
			ExtraJSON:      extra,
			recency:        created,
		})
	}
	if err := rows.Err(); err != nil {
		return nil, 0, 0, err
	}
	total, err := e.scalarInt(ctx, sqlCount, countArgs...)
	if err != nil {
		return nil, 0, 0, err
	}
	// The first page's window BEGINS at the maximum — `ORDER BY score
	// DESC` — so the denominator is the top row's raw score and needs no
	// statement of its own. ⛔ That equality is a property of the ORDER
	// BY directly above; a change to it has to move this too. Under a
	// recent window the order is recency and no denominator is needed:
	// score never orders the page (#1173, sprint 25b).
	if cur == nil && win == nil {
		for i := range hits {
			if hits[i].RawScore > maxScore {
				maxScore = hits[i].RawScore
			}
		}
	}
	return hits, total, maxScore, nil
}

// runCollections queries collections. The visibility gate is
// [visibility.CollectionReadableSQL] — the whole collection read rule,
// the same authority the autocomplete source composes (#1078/#1164),
// which is the row-plane predicate for everyone plus an admin arm.
// Anonymous callers get the public floor (`deleted_at IS NULL AND
// visibility = 'public'`), not the always-false predicate this comment
// used to claim — that stopped being true when #445/#448 opened the
// anonymous read paths.
//
// #650 — this used to select `c.featured` and emit it as a hit extra.
// #456 (ADR 0065) dropped that column: featuring is a PLACEMENT row in
// featured_items carrying an audience scope (public | org | team), not
// a property of the collection. The select was never updated, so every
// authenticated search 500'd with 42703 from the moment #456 landed.
//
// The flag is not re-derived. A single boolean cannot say WHICH
// audience a placement is for, so reintroducing one here would rebuild
// exactly the column-shaped concept ADR 0065 removed — and no client
// reads it (the /search page types `extra` as an opaque bag and never
// touches `featured`). A per-row EXISTS against featured_items would
// therefore buy a lossy field, a join, and a second source of truth for
// zero consumers. If a card ever needs to badge featured-ness, the
// correct shape is a scoped placement lookup — the pattern
// ListCollectionsPage already uses for its ?featured= filter — added
// then, against a real consumer.
func (e *Engine) runCollections(ctx context.Context, q Query, limit int, cur *Cursor, win *recentWindow) ([]Hit, int, float64, error) {
	// #1164 — the WHOLE collection read rule, not the row plane alone.
	//
	// This used to compose `Filter(EntityCollection)`, which has no
	// admin disjunct by design: the row plane describes who a collection
	// is SHARED WITH, and an instance admin is on nobody's share list.
	// The autocomplete source beside it composes
	// [visibility.CollectionReadableSQL] (#1078), whose admin arm is the
	// empty fragment. Two rules for one question, so a system.admin was
	// COMPLETED the name of a private collection and then handed a
	// result page that did not contain it — #1155's class, on the gate
	// rather than the corpus.
	//
	// The direction is widen-the-run, ratified rather than inferred, and
	// the argument is that search grants no reach here: an admin can
	// already open any collection directly (#1078 / CanReadCollection),
	// so returning one they searched for adds no row they could not
	// already read. One readability authority for collections, not two.
	//
	// `q.Caps.Checker()` rather than `q.CapChecker`, and that choice is
	// load-bearing twice over. It answers `system.admin` — the only code
	// this rule asks for — and unlike the raw checker it is a RESOLVED
	// value that `keyForQuery` folds into the cache key
	// (ContentCaps.CacheKey). A widening keyed on something outside the
	// cache key would serve an admin's page to the next caller who asked
	// the same question, which is the leak this fix must not introduce.
	visFrag, visArgs, err := visibility.CollectionReadableSQL(
		ctx, "c", visibility.NewCaller(q.CallerUserRef), q.Caps.Checker(),
		2, // $1=query text, $2=limit
	)
	if err != nil {
		return nil, 0, 0, err
	}
	// #907 — a collection carries almost none of the facet dimensions:
	// no file extension, no asset type, no sensitivity tier, and its
	// tags live on the assets inside it rather than on the row. So a
	// selection naming one of those makes this entity unsatisfiable and
	// it drops out of the page entirely — zero hits AND zero count,
	// never "no constraint".
	//
	// This is the seam #910 (search inside a collection) opens: that
	// feature is a `collection` DIMENSION on the asset and post
	// branches, not a special case here. Immich models exactly that —
	// `albumIds` is an ordinary filter predicate beside the rest —
	// while ResourceSpace writes a `!collection<id>` parser special to
	// reach the same place. One FacetType const and one case in
	// facet.dimensionSQL, and nothing in this function moves.
	//
	// ⚠️ #1242 CHANGED THE SECOND HALF OF THAT, and the change is the
	// reason this reads the fragment instead of discarding it. The
	// rendered SQL used to go to `_, _` — safe only because EVERY
	// dimension was unsatisfiable here, so the fragment was known to be
	// empty whenever the branch continued. `ai:` is satisfiable for a
	// collection (facet.FacetAI's EntityCollection arm explains why an
	// EXCLUSION must not silently remove every collection from the
	// page), so from now on the fragment can be non-empty and dropping
	// it would return `ai:pure` collections to a caller who asked for
	// pure-AI work — a filter that looks applied and is not, which is
	// #907's whole defect. It is applied to the COUNT as well, because a
	// count that outlives its result set is an oracle the hits are not.
	//
	// $1=query text, $2=limit, predicate args from $3, selection args
	// after those. NO CALLER-REF PLACEHOLDER, and none is needed: no
	// dimension a COLLECTION can satisfy carries a per-row readability
	// conjunct. Passing "" says that rather than pointing at an arbitrary
	// placeholder, and it fails CLOSED if a future dimension changes it —
	// see facet.RenderContext.
	// #1173 sprint 25b: the recent window's arms bind after the
	// predicate's and before the selection's; none in the relevance
	// order.
	arms, armArgs, err := recentArms(ctx, q, win, 2+len(visArgs))
	if err != nil {
		return nil, 0, 0, err
	}
	selFrag, selArgs, satisfiable := q.Filters.SQL(
		visibility.EntityCollection, "c", 2+len(visArgs)+len(armArgs), recentContextOf(q, "", arms))
	if !satisfiable {
		return nil, 0, 0, nil
	}
	// ⚠️ THE SOFT-DELETE CONJUNCT IS LOAD-BEARING AND IS NOT A DUPLICATE
	// OF THE PREDICATE (#1164). CollectionReadableSQL's admin arm is the
	// EMPTY fragment — deliberately, because GetCollection's Restore
	// branch depends on an admin passing the read check on a deleted row
	// — so without this line the widening would start returning
	// TOMBSTONED collections to an admin's search. On the row-plane arm
	// the predicate states the same rule and the two agree; on the admin
	// arm this is its only expression. It is a CORPUS constraint ("what
	// may be searched"), which is exactly how the autocomplete source
	// beside it handles the same hole.
	const notDeleted = ` AND c.deleted_at IS NULL`

	const collectionScoreExpr = `ts_rank_cd(c.search_text, plainto_tsquery('english', $1))`

	// #1173 sprint 25a: the collection half of the FILTER-ONLY search,
	// which #1157 gave assets and posts and not this arm. The reasoning
	// is runPosts' verbatim: `plainto_tsquery('english', '')` is the
	// empty tsquery and matches no row, so a text-less search must drop
	// the text predicate rather than run it against nothing. A
	// collection has no field-withholding tier, CollectionReadableSQL
	// (visFrag) is its whole access story, so what is left when the
	// text goes is `TRUE`, and visFrag, notDeleted and selFrag continue
	// to carry the gate.
	//
	// Until now no caller could tell: the arm was unreachable text-less
	// for every dimension a collection can satisfy (`ai:`,
	// `visibility:`, and now `id:`), so a `!list<collection id>` with no
	// words beside it, the way the owner types it, returned nothing
	// from this table while the same list found the asset and the post.
	// Spelled as an OR-arm beside the inline `@@` literal in all three
	// statements, for the two reasons runPosts records (#1065's guard
	// classifies the literal by its FROM; `$1` stays named in the COUNT).
	collectionTextless := `FALSE`
	if q.Text == "" && !q.Filters.Empty() {
		collectionTextless = `TRUE`
	}

	// #1356 — the per-query maximum for this arm; see the long note in
	// runAssets for why a paged request measures it and a first page
	// reads it off the window. `$2` is the row limit and is referenced as
	// a tautology so this statement names every argument it is bound
	// with, without a LIMIT that would make the MAX a maximum over an
	// arbitrary subset.
	predArgs := append(append(append([]any{}, visArgs...), armArgs...), selArgs...)
	baseArgs := append([]any{q.Text, limit}, predArgs...)
	var maxScore float64
	if cur != nil && win == nil {
		sqlMax := `
		SELECT COALESCE(MAX(` + collectionScoreExpr + `), 0)::FLOAT8
		  FROM collections c
		 WHERE (c.search_text @@ plainto_tsquery('english', $1) OR ` + collectionTextless + `)
		   AND ($2::BIGINT IS NULL OR TRUE)` + notDeleted + visFrag + selFrag
		var err error
		maxScore, err = e.scalarFloat(ctx, sqlMax, baseArgs...)
		if err != nil {
			return nil, 0, 0, err
		}
	}
	// #1173 sprint 25b: recency (created_at) order and keyset under a
	// window; see runAssets.
	orderBy := `score DESC, id DESC`
	keysetFrag, keysetArgs := keysetFragment(HitTypeCollection, cur, maxScore,
		collectionScoreExpr, "c.id", 2+len(predArgs))
	if win != nil {
		orderBy = `c.created_at DESC, c.id DESC`
		keysetFrag, keysetArgs = recentKeysetFragment(HitTypeCollection, cur, "c.created_at", "c.id", 2+len(predArgs))
	}

	sqlHits := `
		SELECT c.id, c.name, c.description, c.owner_user_ref, c.origin_server_id,
		       c.created_at, c.updated_at, c.visibility,
		       ` + collectionScoreExpr + ` AS score
		  FROM collections c
		 WHERE (c.search_text @@ plainto_tsquery('english', $1) OR ` + collectionTextless + `)` + notDeleted + visFrag + selFrag + keysetFrag + `
		 ORDER BY ` + orderBy + `
		 LIMIT $2
	`
	sqlCount := `
		SELECT COUNT(*)::BIGINT FROM (
			SELECT 1 FROM collections c
			 WHERE (c.search_text @@ plainto_tsquery('english', $1) OR ` + collectionTextless + `)` + notDeleted + visFrag + selFrag + `
			 LIMIT $2
		) x
	`
	// The keyset's args ride on the end of the HITS list alone — the
	// count stays the size of the whole eligible set (#1356).
	hitsArgs := append(append([]any{}, baseArgs...), keysetArgs...)
	countArgs := append([]any{q.Text, TotalCountCap + 1}, predArgs...)
	rows, err := e.Pool.Query(ctx, sqlHits, hitsArgs...)
	if err != nil {
		return nil, 0, 0, err
	}
	defer rows.Close()
	hits := make([]Hit, 0, limit)
	visByID := make(map[uuid.UUID]string, limit)
	for rows.Next() {
		var (
			id      uuid.UUID
			name    string
			descr   string
			owner   int64
			origin  *uuid.UUID
			created time.Time
			updated time.Time
			vis     string
			score   float64
		)
		if err := rows.Scan(&id, &name, &descr, &owner, &origin, &created, &updated, &vis, &score); err != nil {
			return nil, 0, 0, err
		}
		hits = append(hits, Hit{
			Type:           HitTypeCollection,
			ID:             id,
			Title:          name,
			Summary:        truncate(descr, 240),
			OwnerUserRef:   &owner,
			OriginServerID: origin,
			CreatedAt:      created,
			UpdatedAt:      updated,
			RawScore:       score,
			// The `extra` bag is built AFTER this loop, once the whole
			// page's ids are known — its covers half is one query for
			// the page (#1026) and cannot be answered per row. The
			// visibility tier this hit contributes to it is parked in
			// visByID below.
			ExtraJSON: nil,
			recency:   created,
		})
		visByID[id] = vis
	}
	if err := rows.Err(); err != nil {
		return nil, 0, 0, err
	}
	// The mosaic covers for the whole page in ONE query (#1026), after
	// the row loop rather than inside it: composing per hit would be a
	// round trip per card on a surface that already runs five entity
	// queries in parallel. Same caller inputs the predicate above used,
	// and every part of it is already in the result cache key.
	//
	// #1147 — q.Mature is the FOURTH, and it has to come from the Query
	// rather than the context: this runs inside the Engine, which is
	// reached from the saved-search executor and the IIIF content-search
	// handler as well as the HTTP edge, and visibility.MatureFromContext
	// would answer "disqualified" for the ones that carry no request
	// context. Query.Mature is also already a component of the result
	// cache key (visibility.MatureViewer.CacheKey via keyForQuery), so a
	// mosaic composed under one viewer cannot be replayed to another.
	if len(hits) > 0 {
		ids := make([]uuid.UUID, 0, len(hits))
		for _, h := range hits {
			ids = append(ids, h.ID)
		}
		covers, err := collections.ComposeCovers(ctx, e.Pool,
			visibility.NewCaller(q.CallerUserRef), q.Caps, q.PostCaps, q.Mature, ids)
		if err != nil {
			return nil, 0, 0, err
		}
		for i := range hits {
			// #850's visibility tier is safe to ship unconditionally:
			// the predicate above already decided this caller may see
			// the collection, and its tier is the reason why.
			hits[i].ExtraJSON = collectionCardExtra(visByID[hits[i].ID], covers[hits[i].ID])
		}
	}
	total, err := e.scalarInt(ctx, sqlCount, countArgs...)
	if err != nil {
		return nil, 0, 0, err
	}
	// See runAssets: the first page's window starts at the maximum, so
	// the denominator is free there and measured on every page after it.
	if cur == nil && win == nil {
		for i := range hits {
			if hits[i].RawScore > maxScore {
				maxScore = hits[i].RawScore
			}
		}
	}
	return hits, total, maxScore, nil
}

// runPosts queries posts. Visibility gate composed via
// visibility.Predicate — see the shared package (Phase 1.16.B-2).
//
// #873 — WithPostCaps is what makes this the same rule the browse feed
// runs. Without it the predicate renders its `private` disjunct as
// FALSE, and a moderator searching for a private post they can open from
// the feed gets nothing back.
func (e *Engine) runPosts(ctx context.Context, q Query, limit int, cur *Cursor, win *recentWindow) ([]Hit, int, float64, error) {
	pred, err := visibility.Filter(ctx, visibility.EntityPost,
		visibility.NewCaller(q.CallerUserRef), visibility.WithPostCaps(q.PostCaps))
	if err != nil {
		return nil, 0, 0, err
	}
	// $1=query text, $2=limit, $3=caller ref (bound for the mature
	// conjunct below), predicate args from $4.
	visFrag, visArgs := pred.ToSQL("", 3)
	// #907 — a selection naming a dimension posts do not carry drops
	// them from the page. `tag` was the only one for three releases;
	// `collection`, `ai` and now `kind` (#1251) joined it.
	//
	// No content-plane conjunct here, unlike runAssets: the post read
	// rule the predicate above composes IS the post plane, and a post has
	// no separate field-withholding tier for its tags. ⚠️ `kind` is the
	// exception that proves the shape — it selects through the post's
	// MEMBERS, which do have such a tier, so its predicate carries the
	// member gate INSIDE its own EXISTS. That is why this call passes a
	// render context; see facet.RenderContext.
	// #1173 sprint 25b: the recent window's arms bind after the
	// predicate's and before the selection's; none in the relevance
	// order.
	arms, armArgs, err := recentArms(ctx, q, win, 3+len(visArgs))
	if err != nil {
		return nil, 0, 0, err
	}
	selFrag, selArgs, satisfiable := q.Filters.SQL(
		visibility.EntityPost, "posts", 3+len(visArgs)+len(armArgs), recentContextOf(q, "$3", arms))
	if !satisfiable {
		return nil, 0, 0, nil
	}
	// #1117 — the mature axis on the post row plane (ADR 0090 §3). The
	// column is `posts.mature`, DERIVED by trigger from the members (a
	// post is mature iff any member asset is), so this reads a maintained
	// value rather than correlating a subquery per row — ADR 0090 §4.
	//
	// The owner column is `author_user_ref` here and `owner_user_ref` on
	// assets, which is exactly why MatureFilterSQL takes it as a
	// parameter: hardcoding either would have produced a conjunct
	// referencing a column the other table does not have, and the surface
	// wired second would have found it at runtime.
	matureFrag := visibility.MatureFilterSQL(
		"posts", visibility.MatureOwnerColPost, "$3",
		q.Mature, q.Caps.SystemAdmin)

	// #1157 — the post half of the filter-only search. Same reasoning as
	// runAssets: `plainto_tsquery('english', '')` is the empty tsquery
	// and matches no row, so a text-less search has to drop the text
	// predicate rather than run it against nothing.
	//
	// Unlike assets there is no security half to preserve here. A post
	// has no field-withholding tier — the post READ rule the predicate
	// above composes is the whole access story (see the #907 note), so
	// what is left when the text goes is `TRUE`, and visFrag, matureFrag
	// and selFrag continue to carry the gate.
	// It is spelled as an OR-arm BESIDE the text predicate rather than as
	// a replacement for it, and the `@@` literal stays INLINE in both
	// statements below, for two reasons that turned out to be the same
	// reason.
	//
	// First, #1065's guard walks the tree for every `search_text @@` and
	// resolves which table each one matches by walking back to a
	// FROM/JOIN binding. Hoisting the predicate into a variable put the
	// literal out of reach of its own FROM, and the guard failed CLOSED —
	// "cannot resolve which table" — which is exactly the behaviour that
	// issue asked for. Keeping the literal where its FROM is visible
	// keeps the guard able to classify it (as `posts`, therefore out of
	// scope) instead of forcing an allow-list entry for a site that needs
	// no exemption.
	//
	// Second, `$1` keeps its reference in the COUNT statement for free.
	// Removing the predicate outright left `$1` bound but never named
	// there, and pgx rejects that — `could not determine data type of
	// parameter $1`.
	//
	// `(text OR FALSE)` is the text predicate unchanged; `(text OR TRUE)`
	// is every row the other conjuncts allow. visFrag, matureFrag and
	// selFrag are ANDed after it either way, and a post has no
	// field-withholding tier — the post read rule IS its whole access
	// story — so nothing security-bearing rides on this clause.
	postTextless := `FALSE`
	if q.Text == "" && !q.Filters.Empty() {
		postTextless = `TRUE`
	}

	// #850 — the card fields. `cover_asset_id` alone was never enough to
	// render a tile: a post with no explicit cover shows its FIRST member,
	// which is the same resolution order PostCard applies client-side and
	// posts.enrichPreview applies server-side. Resolved here so the
	// frontend never has to ask a second endpoint what a hit looks like.
	//
	// member_count is the true size of the set (what the multi-asset badge
	// counts), not the length of the one-member array the payload ships.
	// Soft-deleted members are excluded from both, matching
	// ListPostAssets.
	const coverAssetExpr = `COALESCE(posts.cover_asset_id, (
		    SELECT pa.asset_id FROM post_assets pa
		      JOIN assets pm ON pm.id = pa.asset_id AND pm.deleted_at IS NULL
		     WHERE pa.post_id = posts.id
		     ORDER BY pa.sort_order ASC, pa.added_at ASC
		     LIMIT 1))`
	const postScoreExpr = `ts_rank_cd(search_text, plainto_tsquery('english', $1))`

	predArgs := append(append(append([]any{}, visArgs...), armArgs...), selArgs...)
	// The caller ref, or 0 for anonymous. ZERO IS THE SENTINEL AND IT IS
	// LOAD-BEARING: MatureFilterSQL wraps it in NULLIF(…, 0) so an
	// anonymous caller cannot match a row whose author column happens to
	// hold 0 as its owner.
	var matureOwner int64
	if q.CallerUserRef != nil {
		matureOwner = *q.CallerUserRef
	}
	baseArgs := append([]any{q.Text, limit, matureOwner}, predArgs...)

	// #1356 — the per-query maximum for this arm; see the long note in
	// runAssets for why a paged request measures it and a first page
	// reads it off the window. `$2` is the row limit, and this statement
	// must not apply one — a MAX under a LIMIT is the maximum of an
	// arbitrary subset — so it is referenced as a tautology instead,
	// because pgx rejects a statement bound with an argument it never
	// names.
	var maxScore float64
	if cur != nil && win == nil {
		sqlMax := `
		SELECT COALESCE(MAX(` + postScoreExpr + `), 0)::FLOAT8
		  FROM posts
		 WHERE (search_text @@ plainto_tsquery('english', $1) OR ` + postTextless + `)
		   AND ($2::BIGINT IS NULL OR TRUE)
		   AND ($3::BIGINT IS NULL OR TRUE)` + visFrag + matureFrag + selFrag
		var err error
		maxScore, err = e.scalarFloat(ctx, sqlMax, baseArgs...)
		if err != nil {
			return nil, 0, 0, err
		}
	}
	// #1173 sprint 25b: a post's recency is `posted_at`, the column the
	// browse feed orders by, NOT `created_at`; the hit's public
	// created_at below is unchanged. Order and keyset follow the
	// window; see runAssets.
	orderBy := `score DESC, id DESC`
	keysetFrag, keysetArgs := keysetFragment(HitTypePost, cur, maxScore,
		postScoreExpr, "id", 3+len(predArgs))
	if win != nil {
		orderBy = `posted_at DESC, id DESC`
		keysetFrag, keysetArgs = recentKeysetFragment(HitTypePost, cur, "posted_at", "id", 3+len(predArgs))
	}

	sqlHits := `
		SELECT id, title, description, author_user_ref, origin_server_id,
		       ` + coverAssetExpr + ` AS cover_asset_id, created_at, updated_at, posted_at,
		       like_count, comment_count,
		       (SELECT COUNT(*) FROM post_assets pa
		          JOIN assets pm ON pm.id = pa.asset_id AND pm.deleted_at IS NULL
		         WHERE pa.post_id = posts.id) AS member_count,
		       ` + postScoreExpr + ` AS score
		  FROM posts
		 WHERE (search_text @@ plainto_tsquery('english', $1) OR ` + postTextless + `)
		   -- $3 is the caller ref, read ONLY by the mature conjunct, and
		   -- that conjunct renders NOTHING for a qualified viewer or a
		   -- system.admin. Referenced as a tautology so the statement
		   -- names every argument it is bound with — pgx rejects the
		   -- alternative, and renumbering the shared predicate fragment
		   -- per statement is the off-by-one ADR 0063's placeholder
		   -- discipline exists to avoid.
		   AND ($3::BIGINT IS NULL OR TRUE)` + visFrag + matureFrag + selFrag + keysetFrag + `
		 ORDER BY ` + orderBy + `
		 LIMIT $2
	`
	sqlCount := `
		SELECT COUNT(*)::BIGINT FROM (
			SELECT 1 FROM posts
			 WHERE (search_text @@ plainto_tsquery('english', $1) OR ` + postTextless + `)
			   AND ($3::BIGINT IS NULL OR TRUE)` + visFrag + matureFrag + selFrag + `
			 LIMIT $2
		) x
	`
	// The keyset's args ride on the end of the HITS list alone — the
	// count stays the size of the whole eligible set (#1356).
	hitsArgs := append(append([]any{}, baseArgs...), keysetArgs...)
	countArgs := append([]any{q.Text, TotalCountCap + 1, matureOwner}, predArgs...)
	rows, err := e.Pool.Query(ctx, sqlHits, hitsArgs...)
	if err != nil {
		return nil, 0, 0, err
	}
	defer rows.Close()
	hits := make([]Hit, 0, limit)
	// Collected across the page so the cover assets resolve in ONE round
	// trip, not one per hit.
	covers := make([]*uuid.UUID, 0, limit)
	counts := make([][3]int64, 0, limit)
	for rows.Next() {
		var (
			id       uuid.UUID
			title    string
			descr    string
			author   *int64
			origin   *uuid.UUID
			cover    *uuid.UUID
			created  time.Time
			updated  time.Time
			posted   time.Time
			likes    int64
			comments int64
			members  int64
			score    float64
		)
		if err := rows.Scan(&id, &title, &descr, &author, &origin, &cover, &created, &updated, &posted,
			&likes, &comments, &members, &score); err != nil {
			return nil, 0, 0, err
		}
		covers = append(covers, cover)
		counts = append(counts, [3]int64{likes, comments, members})
		hits = append(hits, Hit{
			Type:           HitTypePost,
			ID:             id,
			Title:          title,
			Summary:        truncate(descr, 240),
			OwnerUserRef:   author,
			OriginServerID: origin,
			CreatedAt:      created,
			UpdatedAt:      updated,
			RawScore:       score,
			recency:        posted,
		})
	}
	if err := rows.Err(); err != nil {
		return nil, 0, 0, err
	}
	// The cover assets, per caller (#850). A post the caller may read can
	// still bundle an asset they may not — the cover then arrives as the
	// #883 placeholder and PostCard states the restriction rather than
	// degrading to a generic no-preview plate.
	coverIDs := make([]uuid.UUID, 0, len(covers))
	seen := make(map[uuid.UUID]struct{}, len(covers))
	for _, c := range covers {
		if c == nil {
			continue
		}
		if _, dup := seen[*c]; dup {
			continue
		}
		seen[*c] = struct{}{}
		coverIDs = append(coverIDs, *c)
	}
	coverCards, err := e.loadPostCovers(ctx, q, coverIDs)
	if err != nil {
		return nil, 0, 0, err
	}
	for i := range hits {
		var member *postCardMember
		if covers[i] != nil {
			// Fail CLOSED on a cover whose asset row did not come back
			// (deleted between the two queries): a member with no
			// readability answer is a member the caller does not get.
			if m, ok := coverCards[*covers[i]]; ok {
				member = m
			} else {
				member = &postCardMember{AssetID: *covers[i], Readable: false}
			}
		}
		hits[i].ExtraJSON = postCardExtra(covers[i], member,
			counts[i][0], counts[i][1], counts[i][2])
	}
	total, err := e.scalarInt(ctx, sqlCount, countArgs...)
	if err != nil {
		return nil, 0, 0, err
	}
	// See runAssets: the first page's window starts at the maximum, so
	// the denominator is free there and measured on every page after it.
	if cur == nil && win == nil {
		for i := range hits {
			if hits[i].RawScore > maxScore {
				maxScore = hits[i].RawScore
			}
		}
	}
	return hits, total, maxScore, nil
}

// scalarInt runs a `SELECT COUNT(*)::BIGINT` and returns the value
// as an int. Uses a fresh QueryRow so the caller doesn't juggle
// row-cursor lifecycles.
func (e *Engine) scalarInt(ctx context.Context, sql string, args ...any) (int, error) {
	var v int64
	if err := e.Pool.QueryRow(ctx, sql, args...).Scan(&v); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return 0, nil
		}
		return 0, err
	}
	return int(v), nil
}

// scalarFloat runs a one-column aggregate and returns the value. Same
// shape as [Engine.scalarInt]; it exists for the #1356 per-query maximum,
// whose statement returns FLOAT8 and whose "no rows" answer is 0 for the
// same reason an empty count is.
func (e *Engine) scalarFloat(ctx context.Context, sql string, args ...any) (float64, error) {
	var v float64
	if err := e.Pool.QueryRow(ctx, sql, args...).Scan(&v); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return 0, nil
		}
		return 0, err
	}
	return v, nil
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	// Trim to n bytes at a rune boundary.
	trimmed := s[:n]
	for i := len(trimmed) - 1; i > 0 && trimmed[i]&0xC0 == 0x80; i-- {
		trimmed = trimmed[:i]
	}
	return trimmed + "…"
}
