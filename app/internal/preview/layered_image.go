// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

package preview

// Layered work files with a saved composite (#1835): Krita .kra and
// OpenRaster .ora.
//
// Both are ZIP containers that store the artwork's flattened, saved
// composite at the exact root entry `mergedimage.png`:
//
//   - Krita:      https://docs.krita.org/en/general_concepts/file_formats/file_kra.html
//   - OpenRaster: https://wiki.freedesktop.org/Specifications/OpenRaster/Draft/FileLayout/
//
// preview.raster renders its ordinary variant ladder from that one PNG.
// Nothing else in the container is read: not the layers, not
// `preview.png`, not `Thumbnails/thumbnail.png`. A file without exactly one
// readable composite fails through the existing failed processing path
// with a short reason; there is no fallback image. The original is never
// changed and stays the downloadable work file it was.
//
// Everything happens in memory with archive/zip and image/png: no
// extraction to disk and no external converter. Three bounds keep the
// worker's memory in check:
//
//  1. the source itself, at the raster handler's MaxSourceBytes, enforced
//     on the bytes actually read (storage size metadata may be absent);
//  2. the composite entry's ACTUAL decompressed byte count, at
//     maxLayeredCompositeBytes, counted while reading rather than trusted
//     from the ZIP header (which a crafted file can understate);
//  3. the composite's pixel count, at maxLayeredCompositePixels, checked
//     from the PNG header before the full decode allocates anything.

import (
	"archive/zip"
	"bytes"
	"errors"
	"fmt"
	"image"
	"image/png"
	"io"
)

// layeredCompositeEntry is the saved composite's exact root entry name in
// both formats. A same-named file anywhere else in the tree is not it.
const layeredCompositeEntry = "mergedimage.png"

// The two composite bounds. Variables, not constants, only so the tests
// can exercise them without building hundred-megabyte fixtures.
var (
	// maxLayeredCompositeBytes caps the composite entry's decompressed
	// size. A PNG this large already describes a very large picture; the
	// pixel bound below is the one that usually decides.
	maxLayeredCompositeBytes int64 = 128 << 20

	// maxLayeredCompositePixels caps width × height before decoding:
	// 2^26 pixels (for example 8192 × 8192) is a 256 MiB 8-bit RGBA
	// buffer.
	maxLayeredCompositePixels int64 = 1 << 26
)

// The short, safe failure reasons. They become the asset's
// processing_error, so they name what is wrong and nothing about the
// file's contents or the server.
var (
	errLayeredSourceTooLarge    = errors.New("layered image: source is larger than the preview limit")
	errLayeredNotArchive        = errors.New("layered image: not a readable archive")
	errLayeredNoComposite       = errors.New("layered image: no saved composite (mergedimage.png)")
	errLayeredAmbiguous         = errors.New("layered image: more than one saved composite")
	errLayeredCompositeTooLarge = errors.New("layered image: saved composite is too large to preview")
	errLayeredCompositeInvalid  = errors.New("layered image: saved composite is not a readable PNG")
)

// decodeLayeredComposite reads a .kra / .ora original from r and returns
// its saved composite, decoded. maxSource is the raster handler's source
// cap; it is enforced on the bytes read here, whatever the storage
// metadata said.
func decodeLayeredComposite(r io.Reader, maxSource int64) (image.Image, error) {
	raw, err := io.ReadAll(io.LimitReader(r, maxSource+1))
	if err != nil {
		return nil, fmt.Errorf("layered image: read source: %w", err)
	}
	if int64(len(raw)) > maxSource {
		return nil, errLayeredSourceTooLarge
	}
	zr, err := zip.NewReader(bytes.NewReader(raw), int64(len(raw)))
	if err != nil {
		return nil, errLayeredNotArchive
	}

	var entry *zip.File
	for _, f := range zr.File {
		if f.Name != layeredCompositeEntry {
			continue
		}
		if entry != nil {
			// Two root entries with the one name: which is "the" saved
			// composite is not ours to guess.
			return nil, errLayeredAmbiguous
		}
		entry = f
	}
	if entry == nil || entry.FileInfo().IsDir() {
		return nil, errLayeredNoComposite
	}
	// The header's claim is a cheap early refusal only; the real bound is
	// the count while reading, below.
	if entry.UncompressedSize64 > uint64(maxLayeredCompositeBytes) {
		return nil, errLayeredCompositeTooLarge
	}

	rc, err := entry.Open()
	if err != nil {
		return nil, errLayeredCompositeInvalid
	}
	defer rc.Close()
	data, err := io.ReadAll(io.LimitReader(rc, maxLayeredCompositeBytes+1))
	if err != nil {
		// A checksum mismatch, a truncated or malformed deflate stream.
		return nil, errLayeredCompositeInvalid
	}
	if int64(len(data)) > maxLayeredCompositeBytes {
		return nil, errLayeredCompositeTooLarge
	}

	cfg, err := png.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return nil, errLayeredCompositeInvalid
	}
	if cfg.Width <= 0 || cfg.Height <= 0 {
		return nil, errLayeredCompositeInvalid
	}
	if int64(cfg.Width)*int64(cfg.Height) > maxLayeredCompositePixels {
		return nil, errLayeredCompositeTooLarge
	}
	img, err := png.Decode(bytes.NewReader(data))
	if err != nil {
		return nil, errLayeredCompositeInvalid
	}
	return img, nil
}
