// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// The receiver's display validation of a received JPEG original (#1575,
// ADR 0104, migration 00109).
//
// Three facts about a received original are distinct, and none implies
// the next:
//
//   - fixity: the bytes are the ones the sender listed (spec v1 §17.6);
//   - identification and measurement: this instance's media type sniff
//     (detected_media_type) and the size its header declares
//     (pixel_width and pixel_height, geometry.go);
//   - display validation (this file): the whole image decodes, here, to
//     exactly the measured size.
//
// Only the third says a viewer can paint the original at its canvas size.
// It is recorded as display_validated_by, set in the transaction that
// verifies and measures the original, and only when the validation
// succeeded. Its absence means "not validated", never "invalid": a
// skipped or failed validation changes nothing else about the original,
// its record, its transfer or its acceptance.
//
// # Scope
//
// The first scope is JPEG only, and only an untransformed one: detected
// image/jpeg, measured, with EXIF orientation 1 (none, or 1). For it the
// decoded image and the canvas must have the same size, so equality is a
// real check. GIF, PNG, WebP and a JPEG with any other orientation are
// not validated.
//
// # Budgets
//
// Every limit is checked before anything is allocated or decoded, from
// what is already known: the verified size and the measured size.
//
//   - DisplayMaxBytes (64 MiB) per original: the same ceiling the
//     preview pipeline puts on reading back a rendered rung before it
//     decodes one (preview/ladder.go defaultMaxVariantBytes).
//   - DisplayMaxPixels (4096 x 4096) per original: the largest rendition
//     the preview pipeline makes by default is 4096 px on its long edge
//     (preview/ladder.go), and a decode allocates by the pixel count
//     (about 16 bytes a pixel at worst for a progressive JPEG with its
//     coefficients, so at most about 256 MiB). A larger original is not
//     validated.
//   - DisplayRecordMaxBytes and DisplayRecordMaxPixels: four originals'
//     worth per record, whatever the number of originals, so the extra
//     work an attempt adds is bounded.
//   - One decode at a time in the process (displayGate), so two ingest
//     workers never hold two decodes' memory at once; waiting for it
//     honours cancellation.
//
// # Where it runs
//
// In identify, from the open that already reads the held original's
// verified bytes for its type and size, continuing from the bytes the
// probe read: nothing is fetched from the origin again, and it runs in
// the import attempt, outside the completing transaction and outside any
// HTTP request. A cancelled context ends it with the attempt's error, as
// a read failure there always has.
package assetingest

import (
	"bytes"
	"context"
	"image/jpeg"
	"io"
)

// DisplayValidatedBy names the validation recorded as display_validated_by.
const DisplayValidatedBy = "image/jpeg.Decode"

// Display validation budgets (see the package comment above).
const (
	DisplayMaxBytes        int64 = 64 << 20
	DisplayMaxPixels       int64 = 4096 * 4096
	DisplayRecordMaxBytes        = 4 * DisplayMaxBytes
	DisplayRecordMaxPixels       = 4 * DisplayMaxPixels
)

// displayGate admits one display decode at a time in this process.
var displayGate = make(chan struct{}, 1)

// displayBudget is what is left of one record's display validation
// budget.
type displayBudget struct{ bytes, pixels int64 }

func newDisplayBudget() *displayBudget {
	return &displayBudget{bytes: DisplayRecordMaxBytes, pixels: DisplayRecordMaxPixels}
}

// take charges one original's size and pixels, or reports false (and
// charges nothing) when they no longer fit.
func (b *displayBudget) take(size, pixels int64) bool {
	if b == nil || size > b.bytes || pixels > b.pixels {
		return false
	}
	b.bytes -= size
	b.pixels -= pixels
	return true
}

// displayEligible reports whether an original may be validated at all:
// this instance identified it as a JPEG, measured it, its orientation is
// the untransformed 1, and it fits the per-original budgets. Nothing is
// read or allocated to decide this.
func displayEligible(detected string, g geometry, size int64) bool {
	if detected != "image/jpeg" || !g.ok || g.orientation != 1 || g.width < 1 || g.height < 1 {
		return false
	}
	return size >= 1 && size <= DisplayMaxBytes && int64(g.width)*int64(g.height) <= DisplayMaxPixels
}

// ctxReader ends a read once ctx is done, so a decode of a long stream
// stops with the attempt.
type ctxReader struct {
	ctx context.Context
	r   io.Reader
}

func (c ctxReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(p)
}

// validateJPEGDisplay decodes the whole original, whose first bytes are
// prefix and whose remaining bytes are rest (the same open), and reports
// whether it decoded to exactly the measured size. The caller has checked
// displayEligible and charged the record's budget. err is only ctx's: a
// decoding failure is a false result, never an error.
func validateJPEGDisplay(ctx context.Context, prefix []byte, rest io.Reader, size int64, g geometry) (bool, error) {
	select {
	case displayGate <- struct{}{}:
	case <-ctx.Done():
		return false, ctx.Err()
	}
	defer func() { <-displayGate }()
	r := io.LimitReader(io.MultiReader(bytes.NewReader(prefix), ctxReader{ctx, rest}), size)
	img, err := jpeg.Decode(r)
	if cerr := ctx.Err(); cerr != nil {
		return false, cerr
	}
	if err != nil {
		return false, nil
	}
	b := img.Bounds()
	return b.Dx() == g.width && b.Dy() == g.height, nil
}
