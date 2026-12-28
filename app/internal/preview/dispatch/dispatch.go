// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// Package dispatch is the single home for "which preview job handles
// this file extension?" (#355).
//
// It exists because the answer was previously duplicated: the assets
// package carried its own `*ExtsHandler` copies of the preview
// package's sets, with comments admitting they only existed to dodge
// the assets→preview import cycle (preview imports assets for the
// metadata queries, so assets can never import preview back). Two
// copies of eleven extension sets is a drift bomb — and when `aa seed`
// needed the same mapping it would have been a third.
//
// This package is a leaf: it imports `jobs` (for the JobType constants)
// and nothing else in the tree, so assets, preview, and seed can all
// depend on it without a cycle.
//
// The sets and JobTypeForExt's precedence order are lifted verbatim
// from the upload path (assets.jobTypeForExt) — that map is proven in
// production and this is a relocation, not a redesign.
package dispatch

import (
	"sort"
	"strings"

	"github.com/google/uuid"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/archive"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/jobs"
)

// Normalize lowercases an extension and strips a leading dot, so
// ".PNG", "PNG", and "png" all agree.
func Normalize(ext string) string {
	return strings.ToLower(strings.TrimPrefix(ext, "."))
}

// Canonical extension sets. Every consumer (upload dispatch, preview
// handler Accepts checks, the seeder) reads these — do not re-declare
// them anywhere else.
var (
	// ImageExts gets a raster preview. Includes SVG (rasterized) and
	// HDR/EXR + camera RAW.
	ImageExts = map[string]struct{}{
		"jpg": {}, "jpeg": {}, "png": {}, "gif": {}, "webp": {},
		"bmp": {}, "tiff": {}, "tif": {}, "avif": {}, "heic": {}, "heif": {},
		"svg": {},
		"hdr": {}, "exr": {}, "pic": {},
		"cr2": {}, "nef": {}, "dng": {}, "arw": {}, "rw2": {},
	}

	// GifExts routes to preview.gif (#832). Deliberately a SUBSET of
	// ImageExts rather than a move out of it: a GIF is an image to every
	// consumer that is not the preview router — `assetTypeFor` puts it in
	// the Image category, `isImageExt` licenses the image-only editor
	// surfaces, `needsProcessing` marks it for a derivative — and pulling
	// it out of ImageExts to express "does not use preview.raster" would
	// have silently reclassified every GIF in the library as type-0.
	//
	// Only JobTypeForExt reads this, and it reads it FIRST, so the one
	// thing that changes is which handler the bytes land in.
	GifExts = map[string]struct{}{"gif": {}}

	// VideoExts — anything we'd want a poster frame + hover sprite for.
	VideoExts = map[string]struct{}{
		"mp4": {}, "mov": {}, "mkv": {}, "webm": {}, "avi": {},
		"wmv": {}, "mpg": {}, "mpeg": {}, "3gp": {}, "flv": {},
		"m4v": {}, "ts": {}, "lrv": {}, "insv": {}, "mts": {},
		"m2ts": {}, "vob": {}, "f4v": {}, "mxf": {},
	}

	// ModelExts — formats the preview.3d handler can ingest.
	ModelExts = map[string]struct{}{
		"glb": {}, "gltf": {}, "fbx": {}, "obj": {}, "blend": {}, "mview": {},
		"dae": {}, "ply": {}, "stl": {}, "3ds": {}, "x3d": {}, "wrl": {},
		"usd": {}, "usda": {}, "usdc": {}, "usdz": {}, "abc": {},
		"md2": {}, "md3": {}, "mdl": {}, "ms3d": {},
	}

	// AudioExts — includes the audiobook containers, which route
	// through the same handler for cover extraction, duration probing,
	// and chapter atoms.
	AudioExts = map[string]struct{}{
		"mp3": {}, "wav": {}, "flac": {}, "ogg": {}, "oga": {},
		"m4a": {}, "aac": {}, "opus": {},
		"m4b": {}, "aax": {},
	}

	PDFExts = map[string]struct{}{"pdf": {}}

	FontExts = map[string]struct{}{
		"ttf": {}, "otf": {}, "ttc": {}, "otc": {}, "woff": {}, "woff2": {},
	}

	EbookExts = map[string]struct{}{"epub": {}}

	EPSExts = map[string]struct{}{"eps": {}, "ps": {}}

	PSDExts = map[string]struct{}{"psd": {}, "psb": {}}

	// LayeredImageExts are layered work files that store their own saved,
	// flattened composite (#1835): Krita .kra and OpenRaster .ora, both
	// ZIP containers with that composite at the exact root entry
	// `mergedimage.png`. preview.raster renders the ordinary variant
	// ladder from that one PNG, never from the layers, `preview.png` or
	// `Thumbnails/thumbnail.png`.
	//
	// Deliberately NOT a part of ImageExts: `isImageExt` licenses a
	// synchronous decode of the original as an ordinary image on upload
	// and replace (and the image-only surfaces), and a layered work file
	// is not one. The router routes these to the raster job explicitly,
	// and CanPreview, PreviewableExts/SQL, the raster handler's accept
	// check and `needsProcessing` each read this set.
	LayeredImageExts = map[string]struct{}{"kra": {}, "ora": {}}

	ComicExts = map[string]struct{}{"cbz": {}, "cbr": {}, "cb7": {}}

	TextExts = map[string]struct{}{"txt": {}}

	// ArchiveExts route through the archive preview so the manifest is
	// extracted + cached on metadata.archive. Derived from the archive
	// package's own list rather than hand-copied, so adding a container
	// format there routes it here automatically.
	ArchiveExts = func() map[string]struct{} {
		m := make(map[string]struct{}, len(archive.SupportedExtensions()))
		for _, e := range archive.SupportedExtensions() {
			m[Normalize(e)] = struct{}{}
		}
		return m
	}()
)

// Has reports whether ext (in any case, with or without a leading dot)
// is in set.
func Has(set map[string]struct{}, ext string) bool {
	_, ok := set[Normalize(ext)]
	return ok
}

// JobTypeForExt maps a file extension to the preview job that should
// render it. A nil or unrecognized extension falls back to the raster
// handler — the historical behaviour of the upload path.
//
// Precedence is significant and matches the original dispatcher: the
// first matching set wins.
func JobTypeForExt(ext *string) jobs.JobType {
	if ext == nil {
		return jobs.TypePreviewRaster
	}
	e := Normalize(*ext)
	switch {
	// GIF before ImageExts' raster fallback — it is in both sets and the
	// first match wins (#832).
	case Has(GifExts, e):
		return jobs.TypePreviewGif
	case Has(VideoExts, e):
		return jobs.TypePreviewVideo
	case Has(ModelExts, e):
		return jobs.TypePreview3D
	case Has(AudioExts, e):
		return jobs.TypePreviewAudio
	case Has(PDFExts, e):
		return jobs.TypePreviewPDF
	case Has(FontExts, e):
		return jobs.TypePreviewFont
	case Has(EbookExts, e):
		return jobs.TypePreviewEbook
	case Has(EPSExts, e):
		return jobs.TypePreviewEPS
	case Has(PSDExts, e):
		return jobs.TypePreviewPSD
	// Layered work files with a saved composite (#1835): the raster job,
	// which reads only their mergedimage.png.
	case Has(LayeredImageExts, e):
		return jobs.TypePreviewRaster
	case Has(ComicExts, e):
		return jobs.TypePreviewComic
	case Has(TextExts, e):
		return jobs.TypePreviewText
	case Has(ArchiveExts, e):
		return jobs.TypePreviewArchive
	}
	return jobs.TypePreviewRaster
}

// Step is one job an enqueue site should insert for an asset, with the
// priority the router thinks it deserves.
type Step struct {
	Type     jobs.JobType
	Priority int
}

// PlanForExt is what an enqueue site asks instead of JobTypeForExt when
// it is about to actually insert rows: the ordered set of preview jobs
// for ext, given the baseline priority that site uses for "a person is
// waiting on this".
//
// For every format but video the plan is one step at the caller's own
// priority, exactly as before.
//
// Video splits (#818). The cheap poster job takes the caller's priority
// because it is the one that makes the card appear, and the full ladder
// drops to PriorityBackfil because nothing on screen is waiting for it:
// a video with a poster and a thumbhash looks finished, and the HLS
// rungs matter at the moment someone presses play, not at the moment
// the grid paints. Enqueued in this order so that at equal priority —
// which is what a bulk rebuild produces, since it already runs
// everything at PriorityBackfil — ClaimJob's `ORDER BY priority,
// enqueued_at` still drains the posters first.
//
// The plan lives HERE, next to the extension sets, for the reason the
// package exists: four sites enqueue preview work (upload, recreate,
// `aa seed`, bulk rebuild) and a routing rule that any one of them
// spells out for itself is a routing rule that drifts.
func PlanForExt(ext *string, base int) []Step {
	full := JobTypeForExt(ext)
	if full != jobs.TypePreviewVideo {
		return []Step{{Type: full, Priority: base}}
	}
	return []Step{
		{Type: jobs.TypePreviewVideoPoster, Priority: base},
		{Type: full, Priority: jobs.PriorityBackfil},
	}
}

// CanPreview reports whether SOME handler will actually produce a
// preview for ext. It is the guard the enqueue path needs (#366).
//
// JobTypeForExt always returns a concrete type — preview.raster is the
// catch-all — so on its own it can't distinguish "raster handles this"
// from "nothing does": both come back as preview.raster. Enqueue a job
// for the second case and its ONLY possible outcome is a TerminalError
// (raster rejects any ext outside ImageExts), i.e. a guaranteed dead
// job. Enqueueing none is strictly better.
//
// Derived from JobTypeForExt rather than re-listing the sets, so it
// cannot drift from the router: every non-fallback route is a set-
// membership match whose handler accepts the ext, and the sole route
// that can still reject is the raster job, which accepts exactly
// ImageExts plus LayeredImageExts (#1835: the explicit layered route
// lands on the same job). A nil/empty ext lands on that fallback and is
// rejected, so
// it is not previewable either — which matches today's outcome (a job
// that terminal-fails), minus the dead job.
func CanPreview(ext *string) bool {
	if ext == nil {
		return false
	}
	if JobTypeForExt(ext) != jobs.TypePreviewRaster {
		return true
	}
	e := Normalize(*ext)
	return Has(ImageExts, e) || Has(LayeredImageExts, e)
}

// PreviewableExts returns every extension some handler can render, as
// lowercase strings without a leading dot, sorted.
//
// Derived from CanPreview over the declared sets rather than a fresh
// list, so it cannot drift from what the router will actually accept.
// The caller is the bulk rebuild path, whose "no --ext given means all
// of them" needs a concrete allowlist to hand to SQL.
func PreviewableExts() []string {
	seen := map[string]struct{}{}
	for _, set := range []map[string]struct{}{
		ImageExts, VideoExts, ModelExts, AudioExts, PDFExts, FontExts,
		EbookExts, EPSExts, PSDExts, LayeredImageExts, ComicExts, TextExts, ArchiveExts,
	} {
		for e := range set {
			ext := e
			if CanPreview(&ext) {
				seen[ext] = struct{}{}
			}
		}
	}
	out := make([]string, 0, len(seen))
	for e := range seen {
		out = append(out, e)
	}
	sort.Strings(out)
	return out
}

// PreviewableSQL renders the SQL twin of [CanPreview] over expr, a SQL
// expression yielding the extension column (#1173, sprint 25a).
//
// # Why a twin, and why it is derived rather than written
//
// `preview:missing` has to decide "is this a previewable asset" INSIDE a
// WHERE clause, over every row the search considers, so there is no
// per-row Go step to ask [CanPreview] in: the same exception under
// which visibility's `*SQL` twins exist. The allowlist is
// [PreviewableExts], which is itself derived from CanPreview over the
// declared sets, so this fragment cannot name an extension the router
// would refuse or omit one it would render. `needsProcessing` in the
// assets package re-enumerates the same sets by hand and is held to
// CanPreview by a guard; this is held to it by
// TestPreviewableSQL_MatchesCanPreview, which drives every declared
// extension, a set of non-members and the NULL/empty cases through
// both and requires one answer.
//
// # The normalisation is [Normalize]'s, transcribed in the same order
//
// `lower`, then strip ONE leading dot, and nothing else: no btrim,
// because CanPreview does not trim and a twin that trimmed would say
// yes to `" png"` where the router says no. (viewkind.KindSQL trims
// because ITS Go form trims; each twin mirrors its own authority.)
//
// The fragment is TOTAL: a NULL extension yields false, not NULL, so it
// composes under NOT and inside CASE without three-valued surprises.
// The literals are the sets' own bytes, which contain no quote; they
// are escaped anyway because a splice that assumes is a splice that
// will one day be wrong.
func PreviewableSQL(expr string) string {
	exts := PreviewableExts()
	quoted := make([]string, 0, len(exts))
	for _, e := range exts {
		quoted = append(quoted, "'"+strings.ReplaceAll(e, "'", "''")+"'")
	}
	return "(" + expr + " IS NOT NULL AND regexp_replace(lower(" + expr +
		`), '^\.', '') IN (` + strings.Join(quoted, ", ") + "))"
}

// Payload is the JSON body EVERY preview.* job carries, on the wire and
// in every handler. It lives here — next to the router that decides
// which handler reads it — because producer and consumer used to
// disagree in a way the compiler could not see: the three enqueue sites
// (upload, "recreate previews", `aa seed`) each hand-rolled a
// `map[string]string`, while the eleven handlers each declared their
// own struct. Adding a field meant editing fourteen places and hoping.
//
// That is not hypothetical. `map[string]string{"force": "true"}` is a
// JSON string, and a `Force bool` would reject it as a bad payload at
// unmarshal time — a TerminalError for a control that is supposed to
// FIX a preview. One shared type makes that a compile error instead.
//
// Handlers alias this type (`type ModelPayload = dispatch.Payload`)
// rather than redeclaring it, so a new field is available to all of
// them at once and the wire format has exactly one definition.
type Payload struct {
	AssetID       uuid.UUID `json:"asset_id"`
	FileHash      string    `json:"file_hash"`
	FileExtension string    `json:"file_extension"`

	// Force re-renders variants that already exist instead of leaving
	// them alone (#760).
	//
	// Every handler short-circuits on "the output is already in
	// storage", which is what makes the steady-state re-queue nearly
	// free — and what made "Recreate previews" a control that did
	// nothing. An operator whose renderer just got fixed clicked it,
	// got a 202 and a job that completed, and the thumbnail did not
	// change, because the skip check never asked whether the bytes
	// were STALE, only whether they were THERE.
	//
	// Force is the operator saying "the bytes are stale, ignore them".
	// It never deletes: each rung is overwritten in place by an
	// atomic backend Put, so a crash mid-render leaves the old
	// preview intact rather than an asset with none.
	//
	// omitempty keeps the ordinary payload byte-identical to what
	// shipped before, so nothing has to be re-enqueued to upgrade.
	Force bool `json:"force,omitempty"`

	// VersionID is the asset version the job was queued for: the
	// asset's current version, read with the bytes it names (#1639). A
	// preview job may move the asset's processing state only while that
	// version is still the asset's current one, so a job for an earlier
	// version holding the same bytes (A to B to A) cannot finish the
	// later draft. Absent on payloads queued before it existed and on
	// assets without versions (received ones); those bind only when the
	// asset's bytes are unambiguous (see preview.setProcessingState).
	VersionID *uuid.UUID `json:"version_id,omitempty"`
}

// NewPayload builds the job body for one asset. Prefer it over a
// struct literal at enqueue sites so a nil extension is normalised the
// same way everywhere. version is the asset's current version, read
// together with hash; an invalid one (an asset without versions) is
// left out of the payload.
func NewPayload(assetID uuid.UUID, version uuid.NullUUID, hash string, ext *string, force bool) Payload {
	e := ""
	if ext != nil {
		e = *ext
	}
	p := Payload{AssetID: assetID, FileHash: hash, FileExtension: e, Force: force}
	if version.Valid {
		v := version.UUID
		p.VersionID = &v
	}
	return p
}
