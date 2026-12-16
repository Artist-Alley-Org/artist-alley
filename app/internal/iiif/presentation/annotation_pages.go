// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// The federated annotations of a local asset's canvas, as IIIF
// Presentation 3.0 commentary (#1578, spec v1 §17.5;
// https://iiif.io/api/presentation/3.0/#annotations).
//
// # What is shown
//
// The annotations a peer grantee made on the canonical canvas of this
// instance's own asset and that the receiver kept
// (federation_asset_annotations, migration 00137), as one AnnotationPage
// under Canvas.annotations, beside (never inside) the painting page:
// a stable local annotation id, the closed motivation, a text/plain
// TextualBody with its language when one was sent, and the canvas (or a
// SpecificResource with its §17.5 FragmentSelector) as target. Nothing
// about the peer, the actor, the share or the stored row is projected, the
// text is never interpreted as HTML, and nothing remote is linked or
// fetched.
//
// # To whom, and when (Loader.LoadCanvasAnnotations)
//
// Only on an authenticated asset manifest (never an anonymous one, a stub
// or a federated asset's), and bound to the EntityRef the manifest was
// built from (LoadAsset, its row and field gates): that row's backing
// media (file hash and current version, read in the same statement as the
// row) and canvas size. Annotations are attached only when:
//
//  1. the caller may read the asset's CONTENT (visibility.CanReadContent,
//     the Image API's gate: tier, ownership, team, mature);
//  2. the manifest's canvas is the asset's canonical canvas on this
//     instance's configured origin (AssetCanvasURI), the canvas the rows
//     were checked against;
//  3. in one REPEATABLE READ read-only snapshot, the asset is still live and
//     local and its current media is exactly the manifest's; when the
//     canvas size was admitted to the caller by the computed-field read
//     gate (LoadAsset), the measured size is still that size. Only rows of
//     that media on that canvas, from a peer enabled and connected now, are
//     read, in a deterministic order (received_at, id): a whole-canvas
//     annotation always, a region only inside the admitted size (never
//     against a size the caller may not read, nor the placeholder), filtered
//     in the query before the page is bounded;
//  4. after the snapshot, the asset's current media is read again and must
//     still be the manifest's.
//
// A page holds AnnotationPageSize annotations. When more follow, `next`
// names the same page route (http.go) with an opaque cursor, the last
// annotation's own local id: the route reruns every gate above, requires
// the cursor to be one of the annotations this reader receives on the same
// canvas of the same current media (an earlier media's link, a hidden or a
// filtered row, or another asset's is not_found), and reads the eligible
// rows after it (keyset). Every eligible annotation is reachable, no
// discarded row is counted, and no fixed page cap exists.
//
// An annotation of earlier media stays stored and is never painted on the
// replacement's pixels. Any refusal or database uncertainty attaches
// nothing, and the manifest is served as before.
package presentation

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/visibility"
)

// AnnotationPageSize bounds one page of federated annotations.
const AnnotationPageSize = 100

// CommentaryPage is an AnnotationPage of commentary on a canvas.
type CommentaryPage struct {
	Context string                 `json:"@context,omitempty"`
	ID      string                 `json:"id"`
	Type    string                 `json:"type"`
	Items   []CommentaryAnnotation `json:"items"`
	Next    *PageRef               `json:"next,omitempty"`
}

// PageRef names another AnnotationPage.
type PageRef struct {
	ID   string `json:"id"`
	Type string `json:"type"`
}

// CommentaryAnnotation is one W3C Web Annotation on the canvas.
type CommentaryAnnotation struct {
	ID         string      `json:"id"`
	Type       string      `json:"type"`
	Motivation string      `json:"motivation"`
	Body       TextualBody `json:"body"`
	// Target is the canvas id, or a SpecificResource narrowing it.
	Target any `json:"target"`
}

// TextualBody is a plain text body.
type TextualBody struct {
	Type     string `json:"type"`
	Value    string `json:"value"`
	Format   string `json:"format"`
	Language string `json:"language,omitempty"`
}

// SpecificResource is a canvas narrowed by a selector.
type SpecificResource struct {
	Type     string           `json:"type"`
	Source   string           `json:"source"`
	Selector FragmentSelector `json:"selector"`
}

// FragmentSelector is a §17.5 Media Fragments selector.
type FragmentSelector struct {
	Type       string `json:"type"`
	ConformsTo string `json:"conformsTo"`
	Value      string `json:"value"`
}

// CanvasAnnotation is one stored annotation of the manifest's media.
type CanvasAnnotation struct {
	ID         uuid.UUID
	Motivation string
	Body       string
	Language   string
	Selector   string // "" for the whole canvas
}

// CanvasAnnotationQuery names the manifest whose canvas annotations are
// read.
type CanvasAnnotationQuery struct {
	// Entity is the EntityRef the manifest was built from (LoadAsset); its
	// media and admitted size bind the read.
	Entity EntityRef
	Caller visibility.Caller
	Caps   visibility.CapabilityChecker
	Mature visibility.MatureViewer
	// CanonicalCanvas is AssetCanvasURI on the configured origin;
	// ManifestCanvas is the manifest's canvas id.
	CanonicalCanvas string
	ManifestCanvas  string
	// After is the cursor (the last annotation's id on the previous page);
	// uuid.Nil for the first page.
	After uuid.UUID
}

// eligibleAnnotationsSQL selects the annotations a reader receives on one
// media of one canvas ($1 asset, $2 canonical canvas, $3 hash, $4 version,
// $5 regions admitted, $6 width, $7 height): from a peer enabled and
// connected now, a whole canvas always, a region only inside the admitted
// size. Its placeholders are $1 to $7; a caller adds $8 and up.
const eligibleAnnotationsSQL = `SELECT a.id, a.received_at, a.motivation, a.body_value, COALESCE(a.body_language, '') AS body_language,
	       COALESCE(a.selector_value, '') AS selector_value
	  FROM federation_asset_annotations a
	  JOIN federation_peers p ON p.id = a.peer_id AND p.enabled AND p.status = 'connected'
	 WHERE a.asset_id = $1 AND a.canvas_uri = $2 AND a.asset_file_hash = $3 AND a.asset_version_id = $4
	   AND (a.selector_value IS NULL OR ($5 AND a.region_x + a.region_w <= $6 AND a.region_y + a.region_h <= $7))`

// errNoAnnotations is an answer of "attach nothing", not a failure.
var errNoAnnotations = errors.New("presentation: no annotations may be attached")

// LoadCanvasAnnotations reads one page of the federated annotations of the
// manifest's canvas (file header). attach is false when nothing may be
// attached; err is a database failure (also attach false).
func (l *Loader) LoadCanvasAnnotations(ctx context.Context, q CanvasAnnotationQuery) (rows []CanvasAnnotation, more, attach bool, err error) {
	e := q.Entity
	if q.Caller.IsAnonymous || e.Kind != EntityAsset || e.OriginServerID != nil || e.media.hash == "" || e.media.version == uuid.Nil ||
		q.CanonicalCanvas == "" || q.ManifestCanvas != q.CanonicalCanvas {
		return nil, false, false, nil
	}
	// 1. The content plane.
	readable, err := visibility.CanReadContent(ctx, l.Pool, q.Caller, q.Caps, e.ID, q.Mature)
	if err != nil || !readable {
		return nil, false, false, err
	}
	// Regions only within a size the caller was admitted to read.
	regions, width, height := e.media.dimsAdmitted && e.Width > 0 && e.Height > 0, e.Width, e.Height
	var after *uuid.UUID
	if q.After != uuid.Nil {
		after = &q.After
	}
	// 3. One snapshot, of the manifest's media.
	err = pgx.BeginTxFunc(ctx, l.Pool, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}, func(tx pgx.Tx) error {
		var same bool
		if err := tx.QueryRow(ctx, `SELECT deleted_at IS NULL AND origin_server_id IS NULL AND file_hash = $2 AND current_version_id = $3
			FROM assets WHERE id = $1`, e.ID, e.media.hash, e.media.version).Scan(&same); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return errNoAnnotations
			}
			return err
		}
		if !same {
			return errNoAnnotations
		}
		if regions {
			w, h, measured, err := CanvasDimensionsTx(ctx, tx, e.ID)
			if err != nil {
				return err
			}
			if !measured || w != width || h != height {
				return errNoAnnotations
			}
		}
		// One eligibility rule for the rows and for the cursor, in one
		// query: the cursor must be an annotation this reader receives on
		// THIS media and canvas. An earlier media's, another asset's, a
		// hidden or a filtered row is no eligible anchor, the comparison
		// with it matches nothing, and the page route answers not_found
		// (http.go). NOT MATERIALIZED: the rule is inlined into both
		// references, so the anchor is looked up by its key and the page is
		// read in order up to its LIMIT, never the whole eligible set with
		// its bodies first.
		page, err := tx.Query(ctx, `WITH eligible AS NOT MATERIALIZED (`+eligibleAnnotationsSQL+`)
			SELECT id, motivation, body_value, body_language, selector_value FROM eligible
			 WHERE $8::uuid IS NULL OR (received_at, id) > (SELECT c.received_at, c.id FROM eligible c WHERE c.id = $8)
			 ORDER BY received_at, id
			 LIMIT $9`, e.ID, q.CanonicalCanvas, e.media.hash, e.media.version, regions, width, height, after, AnnotationPageSize+1)
		if err != nil {
			return err
		}
		defer page.Close()
		for page.Next() {
			var a CanvasAnnotation
			if err := page.Scan(&a.ID, &a.Motivation, &a.Body, &a.Language, &a.Selector); err != nil {
				return err
			}
			rows = append(rows, a)
		}
		if err := page.Err(); err != nil {
			return err
		}
		if len(rows) > AnnotationPageSize {
			rows, more = rows[:AnnotationPageSize], true
		}
		return nil
	})
	if errors.Is(err, errNoAnnotations) {
		return nil, false, false, nil
	}
	if err != nil {
		return nil, false, false, fmt.Errorf("presentation: canvas annotations: %w", err)
	}
	// 4. The manifest's media, still, now.
	var same bool
	if err := l.Pool.QueryRow(ctx, `SELECT deleted_at IS NULL AND file_hash = $2 AND current_version_id = $3 FROM assets WHERE id = $1`,
		e.ID, e.media.hash, e.media.version).Scan(&same); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, false, false, nil
		}
		return nil, false, false, fmt.Errorf("presentation: canvas annotations recheck: %w", err)
	}
	if !same {
		return nil, false, false, nil
	}
	return rows, more, true, nil
}

// AnnotationPageURL is the id of the page of asset id's federated
// annotations on base that follows annotation after (uuid.Nil: the first
// page). The cursor is that annotation's own local id.
func AnnotationPageURL(base string, id, after uuid.UUID) string {
	u := strings.TrimRight(base, "/") + "/iiif/3/asset/" + id.String() + "/annotations/federated/page.json"
	if after != uuid.Nil {
		u += "?after=" + after.String()
	}
	return u
}

// BuildCommentaryPage renders the page of rows that follows after on
// canvas (file header).
func BuildCommentaryPage(base string, id uuid.UUID, canvas string, after uuid.UUID, rows []CanvasAnnotation, more bool) CommentaryPage {
	page := CommentaryPage{ID: AnnotationPageURL(base, id, after), Type: "AnnotationPage", Items: make([]CommentaryAnnotation, 0, len(rows))}
	for _, a := range rows {
		var target any = canvas
		if a.Selector != "" {
			target = SpecificResource{Type: "SpecificResource", Source: canvas, Selector: FragmentSelector{Type: "FragmentSelector",
				ConformsTo: "http://www.w3.org/TR/media-frags/", Value: a.Selector}}
		}
		page.Items = append(page.Items, CommentaryAnnotation{
			ID:   strings.TrimRight(base, "/") + "/iiif/3/asset/" + id.String() + "/annotations/federated/item/" + a.ID.String(),
			Type: "Annotation", Motivation: a.Motivation,
			Body:   TextualBody{Type: "TextualBody", Value: a.Body, Format: "text/plain", Language: a.Language},
			Target: target,
		})
	}
	if more && len(rows) > 0 {
		page.Next = &PageRef{ID: AnnotationPageURL(base, id, rows[len(rows)-1].ID), Type: "AnnotationPage"}
	}
	return page
}
