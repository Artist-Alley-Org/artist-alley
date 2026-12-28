// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// Package preview implements the artist-alley preview-generation
// handlers — the per-format workers that produce sized variants for
// each uploaded asset.
//
// Phase 1.18.A only ships preview.raster (PNG/JPG/GIF/BMP/TIFF).
// Vector / video / audio / PDF / font / 3D land in 1.18.B–D and plug
// in as additional Handlers.
//
// The handlers register against jobs.Registry. Workers (in-process,
// external farm, federated peer) all funnel through the same
// jobs.Service → Handler.Handle path so the variant generation logic
// is owned in exactly one place.
//
// Caching & efficiency:
//
//   - Idempotent on (hash, variant_key). If a variant already exists
//     on the storage backend we skip the re-encode entirely — re-runs
//     are nearly free.
//   - One source decode per job, reused across every variant size.
//   - SkipUpscale (default true): if the original is smaller than a
//     variant's MaxDim we don't upscale; we just re-encode at the
//     native size to land bytes at the URL the FE expects.
//   - Variant URLs are content-addressed, so the variant responder
//     can ship long-lived Cache-Control headers (the variant won't
//     change for a given hash).
package preview

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/draw"
	"image/jpeg"
	"image/png"
	"io"
	"log/slog"
	"strings"
	"time"

	"github.com/chai2010/webp"
	"github.com/jackc/pgx/v5/pgxpool"

	// Decoder registrations for image.Decode.
	_ "golang.org/x/image/bmp"
	_ "golang.org/x/image/tiff"
	_ "golang.org/x/image/webp"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"

	metadata "github.com/Artist-Alley-Org/artist-alley/app/internal/asset/metadata"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/asset/metadata/exif"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/asset/metadata/orientation"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/asset/metadata/raw"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/jobs"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/preview/dispatch"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/storage"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/sysconfig"
)

// exifExtractor is the single Phase 1.18.A-2 EXIF extractor used
// for variant-time orientation lookup. Stateless + concurrency-
// safe; one instance per process is enough.
var exifExtractor = exif.New()

// RasterResult is what the handler writes back to jobs.result on
// success. The admin UI surfaces this for diagnosis.
type RasterResult struct {
	Generated []string `json:"generated"`
	Skipped   []string `json:"skipped"` // already existed
	OriginalW int      `json:"original_w"`
	OriginalH int      `json:"original_h"`
	DurationS float64  `json:"duration_s"`
}

// RasterHandler decodes a single raster source, then writes every
// variant configured in sysconfig.PreviewConfig. Implements
// jobs.Handler.
type RasterHandler struct {
	Pool      *pgxpool.Pool
	Storage   *storage.Service
	SysConfig *sysconfig.Store
	Logger    *slog.Logger

	// MaxSourceBytes guards against memory explosions when someone
	// uploads a 2 GB TIFF. Defaults to 200 MB.
	MaxSourceBytes int64
}

// NewRasterHandler is the recommended constructor.
func NewRasterHandler(pool *pgxpool.Pool, st *storage.Service, sc *sysconfig.Store, logger *slog.Logger) *RasterHandler {
	return &RasterHandler{
		Pool: pool, Storage: st, SysConfig: sc, Logger: logger,
		MaxSourceBytes: 200 * 1024 * 1024,
	}
}

// Type implements jobs.Handler.
func (h *RasterHandler) Type() jobs.JobType { return jobs.TypePreviewRaster }

// Handle implements jobs.Handler.
func (h *RasterHandler) Handle(ctx context.Context, job *jobs.Claim) (json.RawMessage, error) {
	started := time.Now()

	var p RasterPayload
	if err := json.Unmarshal(job.Payload, &p); err != nil {
		return nil, &jobs.TerminalError{Err: fmt.Errorf("preview.raster: bad payload: %w", err)}
	}
	if p.FileHash == "" {
		return nil, &jobs.TerminalError{Err: errors.New("preview.raster: file_hash is required")}
	}
	if !isRasterExt(p.FileExtension) {
		return nil, &jobs.TerminalError{Err: fmt.Errorf("preview.raster: extension %q is not a raster format", p.FileExtension)}
	}

	cfg, err := h.SysConfig.GetPreviews(ctx)
	if err != nil {
		return nil, fmt.Errorf("preview.raster: load config: %w", err)
	}

	h.markProcessing(ctx, job, p)

	src, sourceBytes, err := h.loadSourceWithMeta(ctx, p.FileHash, p.FileExtension)
	if err != nil {
		h.markFailed(ctx, job, p, err.Error())
		return nil, &jobs.TerminalError{Err: err}
	}

	// Phase 1.18.A-2: apply EXIF orientation before any resize /
	// encode. Source bytes are NEVER modified — we rotate the
	// decoded pixels, and stdlib jpeg/png/webp encoders don't
	// write EXIF tags, so the variants are implicitly
	// orientation=1. Failure to extract orientation (no EXIF /
	// unsupported format) leaves the image as-is — best-effort
	// only.
	if len(sourceBytes) > 0 {
		if result, err := exifExtractor.Extract(ctx, bytes.NewReader(sourceBytes), mimeForExt(p.FileExtension)); err == nil {
			if result.Orientation > 1 && result.Orientation <= 8 {
				src = orientation.RotateFromEXIF(src, result.Orientation)
			}
		}
	}

	srcBounds := src.Bounds()
	result := RasterResult{
		OriginalW: srcBounds.Dx(),
		OriginalH: srcBounds.Dy(),
	}

	// Layered work files (#1835) decide alpha EXACTLY on each rung: their
	// saved composite is the artwork, and a transparent detail the sampled
	// hasAlpha heuristic misses (off its 16-pixel grid, or in an indexed
	// PNG's palette) must not be flattened into an opaque JPEG or lossy
	// WebP. Every other source keeps the existing heuristic.
	exactAlpha := dispatch.Has(dispatch.LayeredImageExts, p.FileExtension)
	for _, v := range cfg.Variants {
		if v.Key == storage.VariantOriginal {
			continue
		}
		if variantDone(ctx, h.Storage, p.FileHash, v.Key, p.Force) {
			result.Skipped = append(result.Skipped, v.Key)
			continue
		}
		if err := h.writeVariant(ctx, p.FileHash, src, v, exactAlpha); err != nil {
			h.markFailed(ctx, job, p, fmt.Sprintf("variant %s: %v", v.Key, err))
			return nil, fmt.Errorf("preview.raster: variant %s: %w", v.Key, err)
		}
		result.Generated = append(result.Generated, v.Key)
	}

	// Stamp the source's shape — thumbhash + pixel dimensions. We
	// already paid for the decode; both are sub-ms on top, so this is
	// free for any pipeline that ran the variants. Best-effort:
	// failure here doesn't fail the job.
	//
	// Shared with every non-raster handler since #645/#757 — see
	// ladder.go. This handler keeps its own variant loop (it reports
	// generated/skipped rungs and hard-fails the job on any rung
	// error, which the best-effort helper deliberately doesn't), but
	// the stamps are one implementation for all eleven.
	//
	// `src` here is POST-EXIF-ROTATION (see above), so the recorded
	// dimensions describe the picture the card shows rather than the
	// byte order on disk — an orientation=6 phone photo records
	// portrait, which is what the tile has to reserve.
	stampSourceShape(ctx, h.Pool, h.Logger, "raster", p.AssetID, p.FileHash, src, p.Force)

	h.markReady(ctx, job, p)
	result.DurationS = time.Since(started).Seconds()
	return json.Marshal(result)
}

// ---------------------------------------------------------------------------
// pipeline steps
// ---------------------------------------------------------------------------

func (h *RasterHandler) loadSource(ctx context.Context, hash string) (image.Image, error) {
	return h.loadSourceWithExt(ctx, hash, "")
}

// loadSourceWithExt is the extension-aware variant. SVG sources are
// rasterised via oksvg + rasterx (pure Go, no cgo, no subprocess) at
// a 2048² square so the downstream variant chain has a high-DPI
// source to resize from. Other formats fall through to image.Decode.
func (h *RasterHandler) loadSourceWithExt(ctx context.Context, hash, ext string) (image.Image, error) {
	img, _, err := h.loadSourceWithMeta(ctx, hash, ext)
	return img, err
}

// loadSourceWithMeta is the EXIF-aware variant of loadSourceWithExt.
// Returns both the decoded image AND the raw source bytes so the
// caller can extract metadata (orientation, ICC) without a
// second download round-trip. The bytes are nil for formats that
// take a separate decode path (SVG, HDR/EXR) — those don't carry
// EXIF orientation anyway.
//
// For typical preview-pipeline sources (under MaxSourceBytes,
// usually 32 MB), buffering the bytes in memory adds a few MB of
// transient overhead per variant job. Variant generation is
// CPU-bound after this point, so the memory cost is dwarfed by
// the resize/encode passes.
func (h *RasterHandler) loadSourceWithMeta(ctx context.Context, hash, ext string) (image.Image, []byte, error) {
	e := strings.ToLower(strings.TrimPrefix(ext, "."))

	// Raw camera files (CR2 / NEF / DNG / ARW / RW2) carry an
	// embedded JPEG preview baked by the camera ISP. The metadata
	// pipeline extracts that preview to the `embedded-preview`
	// storage variant; the raster pipeline uses it directly instead
	// of trying to demosaic the raw (which would need libraw / CGo).
	//
	// We fall through to ExtractPreviews on the original bytes if
	// the variant isn't yet on storage — happens during backfill
	// before the metadata.extract job has had a chance to run, or
	// when metadata.extract failed for an unrelated reason. The
	// extra cost is one IFD walk, which is microseconds.
	if isRawExt(e) {
		img, err := h.loadRawPreview(ctx, hash, e)
		return img, nil, err
	}

	rc, info, err := h.Storage.Download(ctx, hash, storage.VariantOriginal)
	if err != nil {
		return nil, nil, fmt.Errorf("download original: %w", err)
	}
	defer rc.Close()
	if info != nil && info.Size > h.MaxSourceBytes {
		return nil, nil, fmt.Errorf("source too large: %d bytes > cap %d", info.Size, h.MaxSourceBytes)
	}
	// Layered work files (#1835): only the saved composite is read. No
	// source bytes are returned, so no EXIF orientation is applied; the
	// composite is already the picture as saved.
	if dispatch.Has(dispatch.LayeredImageExts, e) {
		img, err := decodeLayeredComposite(rc, h.MaxSourceBytes)
		return img, nil, err
	}
	switch e {
	case "svg":
		img, err := decodeSVG(io.LimitReader(rc, h.MaxSourceBytes+1))
		return img, nil, err
	case "hdr", "exr", "pic":
		// HDR / EXR / Radiance .pic carry float-per-channel pixel
		// data — image.Decode doesn't have a stdlib decoder, and
		// even with one we'd need a tone-map to downscale to the
		// 8-bit-per-channel range every other variant expects.
		// ffmpeg handles both in one call: see decodeHDR.
		img, err := decodeHDR(io.LimitReader(rc, h.MaxSourceBytes+1), e)
		return img, nil, err
	case "avif", "heic", "heif":
		// HEIF family — no stdlib decoder, and ffmpeg 5.1 can't demux
		// HEIC at all. ImageMagick carries libheif: see decodeHEIF.
		img, err := decodeHEIF(io.LimitReader(rc, h.MaxSourceBytes+1), e)
		return img, nil, err
	}
	// Buffer the bytes so we can both decode + return them for
	// EXIF extraction without re-downloading.
	raw, err := io.ReadAll(io.LimitReader(rc, h.MaxSourceBytes+1))
	if err != nil {
		return nil, nil, fmt.Errorf("read source: %w", err)
	}
	img, _, err := image.Decode(bytes.NewReader(raw))
	if err != nil {
		return nil, nil, fmt.Errorf("decode: %w", err)
	}
	return img, raw, nil
}

// mimeForExt maps the file extension to the MIME type the
// metadata extractor recognises. Returns "application/octet-stream"
// for unknown extensions so the extractor returns
// ErrUnsupportedFormat cleanly (orientation extraction is then
// a no-op, source passes through un-rotated).
func mimeForExt(ext string) string {
	switch strings.ToLower(strings.TrimPrefix(ext, ".")) {
	case "jpg", "jpeg":
		return "image/jpeg"
	case "png":
		return "image/png"
	case "tif", "tiff":
		return "image/tiff"
	case "webp":
		return "image/webp"
	}
	return "application/octet-stream"
}

// writeVariant renders and stores one rung. exactAlpha asks for an exact
// transparency decision on the rung actually being encoded (see
// hasAnyAlpha) instead of encodeImage's sampled default.
func (h *RasterHandler) writeVariant(ctx context.Context, hash string, src image.Image, v sysconfig.PreviewVariant, exactAlpha bool) error {
	dst := resizeFor(ctx, src, v)
	var buf bytes.Buffer
	var contentType string
	var err error
	if exactAlpha {
		contentType, err = encodeImage(&buf, dst, v, hasAnyAlpha(dst))
	} else {
		contentType, err = encodeImage(&buf, dst, v)
	}
	if err != nil {
		return fmt.Errorf("encode: %w", err)
	}
	// #1597: bytes and their digest in one call (storage.Service.PutVariant).
	if _, err := h.Storage.PutVariant(ctx, hash, v.Key, bytes.NewReader(buf.Bytes()), contentType); err != nil {
		return fmt.Errorf("put variant: %w", err)
	}
	return nil
}

// ---------------------------------------------------------------------------
// resize + encode
// ---------------------------------------------------------------------------

func resizeFor(ctx context.Context, src image.Image, v sysconfig.PreviewVariant) image.Image {
	b := src.Bounds()
	w, hh := b.Dx(), b.Dy()
	if w <= 0 || hh <= 0 {
		return src
	}

	switch v.Fit {
	case sysconfig.PreviewFitCover:
		side := v.MaxDim
		if v.SkipUpscale && (w < side || hh < side) {
			side = minInt(w, hh)
		}
		if side <= 0 {
			return src
		}
		return resizeCover(ctx, src, side)
	default:
		longest := maxInt(w, hh)
		if v.SkipUpscale && longest <= v.MaxDim {
			return src
		}
		var dw, dh int
		if w >= hh {
			dw = v.MaxDim
			dh = (hh * v.MaxDim) / w
		} else {
			dh = v.MaxDim
			dw = (w * v.MaxDim) / hh
		}
		if dw < 1 {
			dw = 1
		}
		if dh < 1 {
			dh = 1
		}
		return resizeContain(ctx, src, dw, dh)
	}
}

func resizeContain(ctx context.Context, src image.Image, dw, dh int) image.Image {
	dst := image.NewRGBA(image.Rect(0, 0, dw, dh))
	scaleHQ(ctx, dst, dst.Bounds(), src, src.Bounds(), draw.Over)
	return dst
}

func resizeCover(ctx context.Context, src image.Image, side int) image.Image {
	b := src.Bounds()
	w, hh := b.Dx(), b.Dy()
	if w <= 0 || hh <= 0 || side <= 0 {
		return src
	}
	var sw, sh int
	if w < hh {
		sw = side
		sh = (hh * side) / w
	} else {
		sh = side
		sw = (w * side) / hh
	}
	scaled := image.NewRGBA(image.Rect(0, 0, sw, sh))
	scaleHQ(ctx, scaled, scaled.Bounds(), src, b, draw.Over)
	x0 := (sw - side) / 2
	y0 := (sh - side) / 2
	if x0 < 0 {
		x0 = 0
	}
	if y0 < 0 {
		y0 = 0
	}
	cropped := image.NewRGBA(image.Rect(0, 0, side, side))
	draw.Draw(cropped, cropped.Bounds(),
		scaled, image.Pt(x0, y0), draw.Src)
	return cropped
}

// encodeImage encodes img as variant v. Whether img carries transparency
// decides PNG-for-JPEG promotion and lossless WebP; by default that is the
// sampled hasAlpha heuristic. A caller that has already determined it
// exactly (#1835: layered composites, hasAnyAlpha) passes that answer as
// the optional alpha argument, and it replaces the heuristic.
func encodeImage(w io.Writer, img image.Image, v sysconfig.PreviewVariant, alpha ...bool) (string, error) {
	transparent := false
	if len(alpha) > 0 {
		transparent = alpha[0]
	} else {
		transparent = hasAlpha(img)
	}
	switch v.Format {
	case sysconfig.PreviewFormatPNG:
		if err := png.Encode(w, img); err != nil {
			return "", err
		}
		return "image/png", nil
	case sysconfig.PreviewFormatWebP:
		// Lossless mode automatically when the source has actual
		// transparency — VP8 lossy bands the alpha channel on hard
		// edges (SVG strokes, transparent PNG icons). Lossy is the
		// size win for opaque photos / waveforms.
		opts := &webp.Options{
			Lossless: transparent,
			Quality:  float32(v.Quality),
		}
		if err := webp.Encode(w, img, opts); err != nil {
			return "", err
		}
		return "image/webp", nil
	default:
		// JPEG. Can't carry alpha. If the source actually uses
		// transparency we promote the variant to PNG so it renders
		// correctly against any backdrop instead of getting silently
		// flattened over white. Opaque sources stay on JPEG for the
		// size win.
		if transparent {
			if err := png.Encode(w, img); err != nil {
				return "", err
			}
			return "image/png", nil
		}
		if err := jpeg.Encode(w, img, &jpeg.Options{Quality: v.Quality}); err != nil {
			return "", err
		}
		return "image/jpeg", nil
	}
}

// hasAnyAlpha reports EXACTLY whether any pixel of img is not fully
// opaque (#1835). The stdlib image types answer through their own Opaque
// methods: the RGBA/NRGBA families scan every pixel, and *image.Paletted
// checks the palette entries its pixels actually use, so a transparent
// indexed PNG counts. Any other image.Image is scanned pixel by pixel.
func hasAnyAlpha(img image.Image) bool {
	if o, ok := img.(interface{ Opaque() bool }); ok {
		return !o.Opaque()
	}
	b := img.Bounds()
	for y := b.Min.Y; y < b.Max.Y; y++ {
		for x := b.Min.X; x < b.Max.X; x++ {
			if _, _, _, a := img.At(x, y).RGBA(); a < 0xffff {
				return true
			}
		}
	}
	return false
}

func hasAlpha(img image.Image) bool {
	switch img.(type) {
	case *image.RGBA, *image.NRGBA, *image.RGBA64, *image.NRGBA64:
		// These types CAN carry alpha; check whether any sub-rect
		// pixel is actually non-opaque. For perf we sample every
		// 16th pixel — close enough for the white-flatten decision.
		b := img.Bounds()
		step := 16
		for y := b.Min.Y; y < b.Max.Y; y += step {
			for x := b.Min.X; x < b.Max.X; x += step {
				_, _, _, a := img.At(x, y).RGBA()
				if a < 0xffff {
					return true
				}
			}
		}
	}
	return false
}

// ---------------------------------------------------------------------------
// asset-row updates
// ---------------------------------------------------------------------------

func (h *RasterHandler) markProcessing(ctx context.Context, job *jobs.Claim, p RasterPayload) {
	markProcessingState(ctx, h.Pool, h.Logger, "raster", job, p, stateProcessing, "")
}

func (h *RasterHandler) markReady(ctx context.Context, job *jobs.Claim, p RasterPayload) {
	markProcessingState(ctx, h.Pool, h.Logger, "raster", job, p, stateReady, "")
}

func (h *RasterHandler) markFailed(ctx context.Context, job *jobs.Claim, p RasterPayload, msg string) {
	markProcessingState(ctx, h.Pool, h.Logger, "raster", job, p, stateFailed, msg)
}

// ---------------------------------------------------------------------------
// helpers
// ---------------------------------------------------------------------------

// isRasterExt reports whether preview.raster can decode ext.
//
// It reads dispatch.ImageExts — the very set that ROUTES work here —
// rather than a local copy (#362). There used to be a private
// `rasterExts` that claimed to mirror assets.imageExts "by convention";
// it had drifted to 3 fewer entries, so avif/heic/heif routed here and
// were then terminal-rejected, and the asset never got a preview.
// Convention is not a mechanism. One set, read by both the router and
// the handler, cannot drift — and preview_dispatch_test.go asserts it.
//
// Sub-paths inside the raster handler still branch by extension
// (rawExts → embedded preview, svg → rsvg, hdr/exr → ffmpeg,
// avif/heic/heif → libheif, kra/ora → their saved composite PNG);
// those are decode strategies, not membership.
func isRasterExt(ext string) bool {
	return dispatch.Has(dispatch.ImageExts, ext) || dispatch.Has(dispatch.LayeredImageExts, ext)
}

// rawExts is the raw-camera subset of rasterExts. Used by the
// loadSourceWithMeta dispatch to route raws through
// loadRawPreview instead of the standard image.Decode path.
var rawExts = map[string]struct{}{
	"cr2": {}, "nef": {}, "dng": {}, "arw": {}, "rw2": {},
}

func isRawExt(ext string) bool {
	_, ok := rawExts[strings.ToLower(strings.TrimPrefix(ext, "."))]
	return ok
}

// rawExtractor is the shared pure-Go raw preview extractor.
// Stateless + concurrency-safe; one per process is enough.
var rawExtractor = raw.New()

// loadRawPreview returns a decoded image source for raw-camera
// uploads. Tries the persisted `embedded-preview` variant first
// (cheap, ~1 ms storage read); falls back to extracting the
// preview inline from the original raw bytes if the variant
// isn't present yet (the metadata.extract job stamps it, but the
// raster pipeline shouldn't fail just because that job hasn't
// run yet — e.g., during backfill).
func (h *RasterHandler) loadRawPreview(ctx context.Context, hash, ext string) (image.Image, error) {
	if rc, _, err := h.Storage.Download(ctx, hash, metadata.EmbeddedPreviewVariantKey); err == nil {
		defer rc.Close()
		blob, err := io.ReadAll(io.LimitReader(rc, h.MaxSourceBytes+1))
		if err != nil {
			return nil, fmt.Errorf("read embedded-preview: %w", err)
		}
		img, _, err := image.Decode(bytes.NewReader(blob))
		if err != nil {
			return nil, fmt.Errorf("decode embedded-preview: %w", err)
		}
		return img, nil
	}

	// Fallback: extract inline from the original. Slower path but
	// keeps the pipeline working when the metadata job hasn't
	// stamped the variant yet. We don't persist here — the
	// metadata.extract job is the right place to do that so the
	// embedded preview shows up in every consumer including
	// federation peers.
	rc, info, err := h.Storage.Download(ctx, hash, storage.VariantOriginal)
	if err != nil {
		return nil, fmt.Errorf("download raw original: %w", err)
	}
	defer rc.Close()
	if info != nil && info.Size > h.MaxSourceBytes {
		return nil, fmt.Errorf("raw source too large: %d bytes > cap %d", info.Size, h.MaxSourceBytes)
	}
	srcBytes, err := io.ReadAll(io.LimitReader(rc, h.MaxSourceBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read raw original: %w", err)
	}
	mime := raw.MimeTypeForExt(ext)
	if mime == "" {
		return nil, fmt.Errorf("raw: no MIME mapping for extension %q", ext)
	}
	res, err := rawExtractor.Extract(ctx, bytes.NewReader(srcBytes), mime)
	if err != nil {
		return nil, fmt.Errorf("raw extract: %w", err)
	}
	if len(res.PreviewImageBytes) == 0 {
		return nil, fmt.Errorf("raw extract produced no preview bytes")
	}
	img, _, err := image.Decode(bytes.NewReader(res.PreviewImageBytes))
	if err != nil {
		return nil, fmt.Errorf("decode raw preview: %w", err)
	}
	return img, nil
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}
func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}
