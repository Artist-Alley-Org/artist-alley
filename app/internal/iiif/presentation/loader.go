// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

package presentation

import (
	"context"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/asset/pixeldims"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/auth"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/visibility"
)

// Loader fetches the EntityRef + metadata pairs the builder
// consumes. Kept separate from the builder so tests can inject
// fixtures without a live DB.
type Loader struct {
	Pool *pgxpool.Pool
}

// NewLoader constructs a Loader.
func NewLoader(pool *pgxpool.Pool) *Loader { return &Loader{Pool: pool} }

// ---------------------------------------------------------------------------
// The row plane is OBTAINED here, not expressed (#661, epic #665)
// ---------------------------------------------------------------------------
//
// Every query in this file splices visibility.Predicate.ToSQL (ADR
// 0063) rather than carrying a hand-written WHERE clause. Before #661
// they read by id with `deleted_at IS NULL` and nothing else — and
// LoadCollection did not even have that — so the manifest route's ONLY
// gate was the in-builder sensitivity check (ADR 0064). That check is a
// CONTENT-plane rule: it knows about `restricted` / `team` / embargo and
// nothing about `status` or `processing_status`. The row-plane conjuncts
// the anonymous EntityAsset predicate carries — `status = 'active' AND
// processing_status = 'ready'` — had no expression here at all, so a
// DRAFT asset with public sensitivity served a full anonymous manifest
// (title, description, custom-field metadata, GPS, a canvas) while
// `GET /assets/{id}` for the same id returned 404.
//
// The two planes are still separate and both still run; what changed is
// that the row plane is now present, and it is the same one every other
// read path uses. See sensitivity_test.go, whose header documented the
// absence this fixes.

// LoadAsset returns the asset's EntityRef. Two planes decide what it
// carries, for the caller in ctx (#1577):
//
//   - the asset's COLUMNS (title, description, canvas size, GPS, the
//     metadata pairs) need visibility.FieldsReadable, the rule
//     GET /assets/{id} applies. A row the caller reaches but may not
//     open (a restricted asset of someone else's, say) is ErrNotFound:
//     a manifest without a label or a canvas is not a manifest, and IIIF
//     has no placeholder a viewer could use (see BuildCollectionManifest,
//     which omits such a member for the same reason);
//   - each value read from a field then passes that field's own read
//     gate (auth.FieldValueReadable, the rule GET /assets/{id}/fields
//     applies), so a gated field's value never reaches a caller who does
//     not hold its capability, an anonymous caller included.
//
// Returns ErrNotFound when the row does not exist, the caller may not
// see it, or may not read its columns. The cases collapse deliberately,
// so the 404 the HTTP layer emits does not confirm a hidden id.
func (l *Loader) LoadAsset(ctx context.Context, id uuid.UUID, caller visibility.Caller) (EntityRef, error) {
	var (
		ref         EntityRef
		sensitivity string
		owner       *int64
		origin      *uuid.UUID
		pageCount   *int32
		fileExt     *string
		fileHash    *string
		versionID   *uuid.UUID
	)
	pred, err := visibility.Filter(ctx, visibility.EntityAsset, caller)
	if err != nil {
		return EntityRef{}, fmt.Errorf("presentation.LoadAsset: %w", err)
	}
	// One placeholder bound so far ($1 = id); the fragment owns
	// everything above it and its args append LAST.
	frag, predArgs := pred.ToSQL("", 1)
	err = l.Pool.QueryRow(ctx, `
		SELECT id, title, description, sensitivity, owner_user_ref,
		       origin_server_id, page_count, file_extension,
		       created_at, updated_at, file_hash, current_version_id
		  FROM assets
		 WHERE id = $1`+frag,
		append([]any{id}, predArgs...)...).Scan(&ref.ID, &ref.Title, &ref.Description, &sensitivity, &owner,
		&origin, &pageCount, &fileExt, &ref.CreatedAt, &ref.UpdatedAt, &fileHash, &versionID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return EntityRef{}, ErrNotFound
		}
		return EntityRef{}, fmt.Errorf("presentation.LoadAsset: %w", err)
	}
	ref.Kind = EntityAsset
	ref.Sensitivity = Sensitivity(sensitivity)
	// #1578: the backing media read with this row, for the annotation
	// projection only (never serialized).
	if fileHash != nil && versionID != nil {
		ref.media = assetMedia{hash: *fileHash, version: *versionID}
	}
	ref.OwnerUserRef = owner
	ref.OriginServerID = origin
	if pageCount != nil {
		v := int(*pageCount)
		ref.PageCount = &v
	}
	if fileExt != nil {
		ref.FileExtension = *fileExt
	}
	// The field plane, before any column leaves this function. The
	// columns scanned above are dropped with the EntityRef on refusal.
	team, err := l.fieldsPlane(ctx, id, caller)
	if err != nil {
		return EntityRef{}, err
	}
	gate := fieldGate(ctx, team)

	// Real canvas dimensions (#196), read only now that both planes have
	// admitted the row, so they can never reveal a hidden asset.
	// Fail-soft like GPS: a missing, half-present, malformed or
	// unreadable pair leaves Width/Height zero and the builder keeps its
	// placeholder canvas rather than failing the manifest.
	if w, h, ok, derr := l.loadPixelDims(ctx, id, gate); derr == nil && ok {
		ref.Width, ref.Height = w, h
		ref.media.dimsAdmitted = true
	}

	// GPS from the canonical field-value system (per pre-audit
	// Q7). Stored as two numeric field values under the
	// gps_latitude + gps_longitude canonical extraction sources.
	lat, lon, gerr := l.loadGPS(ctx, id, gate)
	if gerr == nil && lat != nil && lon != nil {
		ref.Latitude = lat
		ref.Longitude = lon
	}

	// Custom-field metadata pairs, each through its field's read gate.
	// A failed read leaves no metadata rather than failing the manifest.
	pairs, mErr := l.loadMetadataPairs(ctx, id, gate)
	if mErr == nil {
		ref.Metadata = pairs
	}
	return ref, nil
}

// fieldsPlane admits assetID's COLUMNS and field values for the caller
// in ctx (#1577) through visibility.AdmitAssetFields, the admission the
// metadata API's GET /assets/{id}/fields uses too: the EntityAsset row
// predicate, then visibility.FieldsReadable with the caller's resolved
// capabilities, the team-scoped assets.admin set included (capsFrom,
// mutCapsFrom). It returns the asset's team for the per-field gate.
// Refusal is ErrNotFound, whatever the reason; a failed read is an error
// (the HTTP layer answers 500), and no column is handed out on either.
func (l *Loader) fieldsPlane(ctx context.Context, assetID uuid.UUID, caller visibility.Caller) (*uuid.UUID, error) {
	row, ok, err := visibility.AdmitAssetFields(ctx, l.Pool, caller, capsFrom(ctx), mutCapsFrom(ctx), assetID)
	if err != nil {
		return nil, fmt.Errorf("presentation.fieldsPlane: %w", err)
	}
	if !ok {
		return nil, ErrNotFound
	}
	return row.TeamID, nil
}

// fieldGate is the per-field read gate for the caller in ctx on an asset
// of team (#1577): auth.FieldValueReadable with that team as the scope.
func fieldGate(ctx context.Context, team *uuid.UUID) func(readCapability *string) bool {
	id := auth.IdentityFromContext(ctx)
	return func(readCapability *string) bool { return auth.FieldValueReadable(id, readCapability, team) }
}

// LoadCollection returns the collection's EntityRef.
//
// #661 — this query had NO WHERE clause beyond the id: not the
// visibility disjunction, not even `deleted_at IS NULL`. Anonymous
// callers were saved by the default-deny sensitivity switch below,
// which is safety that lives somewhere else and would vanish with one
// edit there; AUTHENTICATED callers had no gate at all, on either
// plane, so any signed-in user could read the manifest — name,
// description, and via LoadCollectionMembers the full member list — of
// anyone else's PRIVATE collection. That is the #660 shape exactly, on
// a different route. The EntityCollection predicate (public OR owner OR
// a live ACL grant, minus soft-deleted) now decides, and it is the same
// one GET /collections/{id} uses.
//
// One deliberate divergence from that handler: it keeps a superadmin
// fall-through so the admin UI can render a Restore button on a
// soft-deleted row. This does not, because admitting capabilities here
// would mean threading a visibility.CapabilityChecker through the
// loader to answer a question no IIIF client asks — the same widening
// visibility.Filter's EntityCollection branch declines. A system.admin
// therefore gets 404 on the manifest of a collection they neither own
// nor hold a grant on. That is stricter than the item read for exactly
// one caller class, and no UI surface consumes it: the SPA never reads
// manifests, third-party viewers do.
func (l *Loader) LoadCollection(ctx context.Context, id uuid.UUID, caller visibility.Caller) (EntityRef, error) {
	var (
		ref    EntityRef
		origin *uuid.UUID
		vis    string
	)
	pred, err := visibility.Filter(ctx, visibility.EntityCollection, caller)
	if err != nil {
		return EntityRef{}, fmt.Errorf("presentation.LoadCollection: %w", err)
	}
	frag, predArgs := pred.ToSQL("", 1)
	err = l.Pool.QueryRow(ctx, `
		SELECT id, name, description, visibility, origin_server_id,
		       created_at, updated_at
		  FROM collections
		 WHERE id = $1`+frag,
		append([]any{id}, predArgs...)...).Scan(&ref.ID, &ref.Title, &ref.Description, &vis, &origin,
		&ref.CreatedAt, &ref.UpdatedAt)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return EntityRef{}, ErrNotFound
		}
		return EntityRef{}, fmt.Errorf("presentation.LoadCollection: %w", err)
	}
	ref.Kind = EntityCollection
	ref.OriginServerID = origin
	// Collections carry a visibility enum rather than sensitivity.
	// Map to the presentation Sensitivity so the content-plane gate in
	// the builder reads a uniform tier.
	//
	// `public` was MISSING from this switch and fell through to the
	// fail-closed default, which was correct when the comment here was
	// written — the CHECK constraint had no such value — and stopped
	// being correct when migration 00008 added the tier (#414). A truly
	// public collection therefore 404'd for anonymous IIIF callers: the
	// stale half of the same drift this issue is about, pointing the
	// other way. Unknown values still default to
	// SensitivityRestricted.
	switch vis {
	case "public":
		ref.Sensitivity = SensitivityPublic
	case "org-only", "followers":
		ref.Sensitivity = SensitivityTeam
	case "private", "explicit-share":
		ref.Sensitivity = SensitivityRestricted
	default:
		ref.Sensitivity = SensitivityRestricted
	}
	return ref, nil
}

// LoadCollectionMembers returns member EntityRefs in the canonical
// (sort_order ASC, added_at ASC) order per pre-audit Q2.
//
// #661 — the member rows carry the EntityAsset predicate, so this LIST
// agrees with the single-item read of the same asset. It did not before:
// `a.deleted_at IS NULL` plus a Go-side sensitivity filter let a DRAFT
// public-sensitivity member be listed in an anonymous manifest while
// `/iiif/3/asset/{that id}/manifest.json` refuses it — a list path wider
// than the item path, which is the invariant epic #665 names. The inline
// soft-delete conjunct is gone because the predicate asserts it
// (#429/#438 precedent).
//
// #883 — each row also carries MemberReadable, decided by the SAME
// visibility.FieldsReadable the post and collection APIs use, so the
// three surfaces cannot drift on what "the caller may not see this
// member" means. The predicate splice STAYS here (unlike the JSON API's
// contents query, which dropped it so it could emit placeholders):
// visibility.FieldsReadable is strictly tighter than the fragment, so keeping both
// changes no answer, and the fragment is what makes the anonymous
// row-plane conjuncts a SQL filter rather than a Go one on this path.
//
// caps may be nil (anonymous, or a caller with no capability checker) —
// visibility.FieldsReadable handles that.
//
// `mut` is the caller's resolved `assets.admin` scope (#939); the zero
// value denies, which is the pre-#939 behaviour.
func (l *Loader) LoadCollectionMembers(ctx context.Context, collectionID uuid.UUID, caller visibility.Caller, caps visibility.CapabilityChecker, mut visibility.AssetMutationCaps, limit int) ([]EntityRef, error) {
	if limit <= 0 {
		limit = 200
	}
	pred, err := visibility.Filter(ctx, visibility.EntityAsset, caller)
	if err != nil {
		return nil, err
	}
	// THE MEMBER SET COMES THROUGH THE COLLECTION'S POSTS (#1161, ADR
	// 0091). It used to come from `collection_resources` — assets pinned
	// into the collection directly — and ADR 0091 retired the endpoints
	// that put them there, so on any collection made from now on that
	// table is empty and this manifest would list nothing at all.
	//
	// A collection contains posts; a post contains assets. So a
	// collection's manifest is the assets of its posts, which is the
	// same sentence the old query meant, said in the model that holds.
	// Legacy `collection_resources` rows are NOT unioned back in: ADR
	// 0091 decision 4 drops those memberships rather than converting
	// them, and a manifest that quietly kept serving them would be the
	// one surface still asserting the old model.
	//
	// ⚠️ TWO read rules, and both are required. The ASSET predicate is
	// the one this function always spliced. The POST rule is new here
	// and is what stops the manifest widening: without it, a collection
	// visible to a caller would expose the member assets of posts inside
	// it that the caller may not read — a list path wider than the item
	// path, which is the invariant epic #665 names and the same defect
	// #873 was. It is the SHARED expression (visibility EntityPost), not
	// a restatement, so it moves when the rule moves.
	postPred, err := visibility.Filter(ctx, visibility.EntityPost, caller,
		visibility.WithPostCaps(visibility.ResolvePostCaps(caps)))
	if err != nil {
		return nil, err
	}
	// Three placeholders bound ($1 collection id, $2 limit, $3 caller
	// ref) before the fragments render. LIMIT binds first even though it
	// reads last — the invariant is an index bound, not textual order.
	// The post fragment binds above the asset one, and its args follow
	// in the same order (ADR 0063's discipline: whoever binds last
	// counts what is already there).
	frag, predArgs := pred.ToSQL("a", 3)
	postFrag, postArgs := postPred.ToSQL("p", 3+len(predArgs))
	rows, err := l.Pool.Query(ctx, `
		SELECT a.id, a.title, a.sensitivity, a.status, a.processing_status,
		       a.owner_user_ref, a.origin_server_id, a.file_extension,
		       a.created_at, a.updated_at,
		       (a.team_id IS NOT NULL AND EXISTS (
		            SELECT 1 FROM team_memberships tm
		             WHERE tm.team_id = a.team_id AND tm.user_ref = $3::BIGINT)) AS is_team_member,
		       a.team_id
		  FROM collection_posts cp
		  JOIN posts p ON p.id = cp.post_id
		  JOIN post_assets pa ON pa.post_id = p.id
		  JOIN assets a ON a.id = pa.asset_id
		 WHERE cp.collection_id = $1
		   AND cp.pinned = TRUE
		   AND (cp.expires_at IS NULL OR cp.expires_at > NOW())`+postFrag+frag+`
		 ORDER BY cp.sort_order ASC, cp.added_at ASC, pa.sort_order ASC
		 LIMIT $2`,
		append(append([]any{collectionID, limit, caller.UserRef}, predArgs...), postArgs...)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	// One asset can be a member of several posts in the same collection,
	// so the join can repeat it. Deduped HERE rather than with a
	// DISTINCT: the manifest's order is the curator's (collection sort,
	// then the post's own member order), and DISTINCT ON would have had
	// to lead with `a.id`, which is not an order anybody chose.
	seen := make(map[uuid.UUID]struct{}, limit)
	out := make([]EntityRef, 0, limit)
	for rows.Next() {
		var (
			ref       EntityRef
			sens      string
			status    string
			procState string
			owner     *int64
			origin    *uuid.UUID
			ext       *string
			isTeam    bool
			teamID    *uuid.UUID
		)
		if err := rows.Scan(&ref.ID, &ref.Title, &sens, &status, &procState, &owner,
			&origin, &ext, &ref.CreatedAt, &ref.UpdatedAt, &isTeam, &teamID); err != nil {
			return nil, err
		}
		if _, dup := seen[ref.ID]; dup {
			continue
		}
		seen[ref.ID] = struct{}{}
		ref.Kind = EntityAsset
		ref.Sensitivity = Sensitivity(sens)
		ref.OwnerUserRef = owner
		ref.OriginServerID = origin
		if ext != nil {
			ref.FileExtension = *ext
		}
		// #939 — the FIELD plane, which is all a IIIF collection member
		// carries: an id and a label. There is no picture here to split
		// off (the tiles live behind visibility.CanReadContent in
		// iiif/http.go, and a restricted asset's manifest is a stub), so
		// a scoped `assets.admin` holder sees the titles of the members
		// they administer and still gets no pixels.
		fr := visibility.FieldsRow{
			Sensitivity:      sens,
			Status:           status,
			ProcessingStatus: procState,
			OwnerUserRef:     owner,
			IsTeamMember:     isTeam,
			TeamID:           teamID,
		}
		fr.ApplyMutationCaps(mut)
		ref.MemberReadable = visibility.FieldsReadable(fr, caller, caps)
		out = append(out, ref)
	}
	return out, rows.Err()
}

// maxCanvasDimension caps a recorded pixel dimension before it becomes a
// canvas size. value_num is a generic DOUBLE PRECISION slot, so a
// malformed row could hold 1e300, NaN or Infinity; casting that to an
// INT in SQL errors (and would fail the whole manifest), and passing it
// through would hand viewers an absurd canvas. One million pixels on a
// side is far beyond any image the preview pipeline decodes and far
// below int32 overflow.
const maxCanvasDimension = 1_000_000

// loadPixelDims reads the asset's recorded pixel_width / pixel_height
// (#196). These are COMPUTED values, written only by the preview
// pipeline (asset/pixeldims.Record, set_by='computed'; migration 00020
// removed every extraction route): the shape of the image the preview
// ladder is built from, EXIF-rotated, which is the image the Image API
// serves and the same pair IIIF info.json reports. They are not the raw
// EXIF or stored-grid dimensions.
//
// The values are read as raw floats, not with pixeldims.SelectColumnsSQL's
// `::INT` cast, so that a malformed value is rejected here (fallback
// canvas) instead of erroring the query. ok is false unless BOTH are
// present and pass canvasDims.
//
// Each side passes its field's read gate: a side the caller may not read
// is treated as absent, so the placeholder canvas is kept.
func (l *Loader) loadPixelDims(ctx context.Context, assetID uuid.UUID, readable func(*string) bool) (w, h int, ok bool, err error) {
	const one = `(SELECT afv.value_num FROM asset_field_value afv
	                WHERE afv.asset_id = $1
	                  AND afv.field_id = (SELECT id FROM field_definition WHERE code = %s LIMIT 1)
	                LIMIT 1)`
	const gate = `(SELECT read_capability FROM field_definition WHERE code = %s LIMIT 1)`
	var rawW, rawH *float64
	var capW, capH *string
	err = l.Pool.QueryRow(ctx,
		`SELECT `+fmt.Sprintf(one, "$2")+`, `+fmt.Sprintf(one, "$3")+`, `+fmt.Sprintf(gate, "$2")+`, `+fmt.Sprintf(gate, "$3"),
		assetID, pixeldims.Width, pixeldims.Height,
	).Scan(&rawW, &rawH, &capW, &capH)
	if err != nil {
		return 0, 0, false, err
	}
	if !readable(capW) || !readable(capH) {
		return 0, 0, false, nil
	}
	w, h, ok = canvasDims(rawW, rawH)
	return w, h, ok, nil
}

// CanvasDimensionsTx reads assetID's measured canvas dimensions inside the
// caller's transaction (#1578): the same COMPUTED pixel_width /
// pixel_height values, under the same canvasDims rule, that size the
// manifest's canvas (loadPixelDims), and never the placeholder size. ok is
// false unless both are present and valid. No read gate applies: the
// caller is the instance checking a region against its own canvas, and the
// values are never handed out.
func CanvasDimensionsTx(ctx context.Context, tx pgx.Tx, assetID uuid.UUID) (w, h int, ok bool, err error) {
	const one = `(SELECT afv.value_num FROM asset_field_value afv
	                WHERE afv.asset_id = $1
	                  AND afv.field_id = (SELECT id FROM field_definition WHERE code = %s LIMIT 1)
	                LIMIT 1)`
	var rawW, rawH *float64
	if err := tx.QueryRow(ctx, `SELECT `+fmt.Sprintf(one, "$2")+`, `+fmt.Sprintf(one, "$3"),
		assetID, pixeldims.Width, pixeldims.Height).Scan(&rawW, &rawH); err != nil {
		return 0, 0, false, err
	}
	w, h, ok = canvasDims(rawW, rawH)
	return w, h, ok, nil
}

// canvasDims turns a recorded (width, height) pair into canvas
// dimensions, or ok=false. A pair or nothing, like pixeldims.Sane: each
// side must be present, finite, a whole number and within
// 1..maxCanvasDimension. A half-present or invalid pair is NOT
// half-applied; the caller keeps the placeholder canvas.
func canvasDims(w, h *float64) (int, int, bool) {
	valid := func(v *float64) bool {
		return v != nil && !math.IsNaN(*v) && !math.IsInf(*v, 0) &&
			*v == math.Trunc(*v) && *v >= 1 && *v <= maxCanvasDimension
	}
	if !valid(w) || !valid(h) {
		return 0, 0, false
	}
	return int(*w), int(*h), true
}

// loadGPS looks up the asset's gps_latitude + gps_longitude
// canonical field values. Returns (nil, nil) with no error when
// GPS isn't populated.
//
// A coordinate whose field the caller may not read is left out; GPS is
// emitted only as a pair.
func (l *Loader) loadGPS(ctx context.Context, assetID uuid.UUID, readable func(*string) bool) (*float64, *float64, error) {
	sql := `
		SELECT f.extraction_source, v.value_num, f.read_capability
		  FROM asset_field_value v
		  JOIN field_definition f ON f.id = v.field_id
		 WHERE v.asset_id = $1
		   AND f.extraction_source IN ('gps_latitude', 'gps_longitude')
		   AND v.value_num IS NOT NULL
	`
	rows, err := l.Pool.Query(ctx, sql, assetID)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	var lat, lon *float64
	for rows.Next() {
		var (
			source  string
			val     float64
			readCap *string
		)
		if err := rows.Scan(&source, &val, &readCap); err != nil {
			return nil, nil, err
		}
		if !readable(readCap) {
			continue
		}
		v := val
		switch source {
		case "gps_latitude":
			lat = &v
		case "gps_longitude":
			lon = &v
		}
	}
	return lat, lon, rows.Err()
}

// LoadMetadataPairs reads the custom-field values of assetID the caller
// may see, for IIIF Content Search (#1577). The asset is admitted first
// exactly as LoadAsset admits it (fieldsPlane: the EntityAsset predicate,
// then the field plane). A hidden, missing or unopenable asset is
// ErrNotFound before any value is read (the HTTP layer answers 404 and
// the cases collapse, as for the manifest), so its values can neither
// match a query nor be emitted. Each value then passes its field's read
// gate for the caller in ctx.
//
// Exported so the sibling content_search package can consume the
// same rows via a thin adapter shim (avoids an import cycle by
// keeping the LangString conversion at the caller side).
func (l *Loader) LoadMetadataPairs(ctx context.Context, assetID uuid.UUID, caller visibility.Caller) ([]MetadataPair, error) {
	team, err := l.fieldsPlane(ctx, assetID, caller)
	if err != nil {
		return nil, err
	}
	return l.loadMetadataPairs(ctx, assetID, fieldGate(ctx, team))
}

// loadMetadataPairs reads the asset's active custom-field values that
// pass readable (the field's read gate for this caller), label order, at
// most 50.
func (l *Loader) loadMetadataPairs(ctx context.Context, assetID uuid.UUID, readable func(*string) bool) ([]MetadataPair, error) {
	sql := `
		SELECT f.label, v.value_text, v.value_options, f.read_capability
		  FROM asset_field_value v
		  JOIN field_definition f ON f.id = v.field_id
		 WHERE v.asset_id = $1
		   AND f.status = 'active'
		   AND (v.value_text IS NOT NULL OR v.value_options IS NOT NULL)
		 ORDER BY f.label ASC
		 LIMIT 50
	`
	rows, err := l.Pool.Query(ctx, sql, assetID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]MetadataPair, 0)
	for rows.Next() {
		var (
			label   string
			text    *string
			opts    []string
			readCap *string
		)
		if err := rows.Scan(&label, &text, &opts, &readCap); err != nil {
			return nil, err
		}
		if !readable(readCap) {
			continue
		}
		value := ""
		switch {
		case text != nil:
			value = *text
		case len(opts) > 0:
			value = joinStrings(opts, ", ")
		}
		if value == "" {
			continue
		}
		out = append(out, MetadataPair{
			Label: EN(label),
			Value: EN(value),
		})
	}
	return out, rows.Err()
}

// joinStrings avoids strings.Join for a single call site.
func joinStrings(parts []string, sep string) string {
	if len(parts) == 0 {
		return ""
	}
	if len(parts) == 1 {
		return parts[0]
	}
	out := parts[0]
	for _, p := range parts[1:] {
		out += sep + p
	}
	return out
}

// stampUpdated is a helper for the cache key builder to floor the
// timestamp to microsecond precision (matches Postgres storage).
func stampUpdated(t time.Time) int64 { return t.UnixMicro() }
