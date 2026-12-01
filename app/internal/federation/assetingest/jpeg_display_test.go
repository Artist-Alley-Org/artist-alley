// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// #1575: the receiver's JPEG display validation (jpeg_display.go), pinned
// on benign fixtures built here (images encoded by the standard library,
// minimal EXIF payloads naming one orientation). None is crafted to
// defeat a check.

package assetingest

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/jpeg"
	"strconv"
	"testing"
	"time"
)

// jpegNoise is a JPEG of random-looking pixels, so it is far larger than
// the identification read and its scan runs well past the probe.
func jpegNoise(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for i := range img.Pix {
		img.Pix[i] = byte(i*131 + i/7)
	}
	var b bytes.Buffer
	if err := jpeg.Encode(&b, img, &jpeg.Options{Quality: 95}); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

// displayOf runs what identify runs on b, from one reader: the probe,
// then, when eligible and within budget, the validation on from the
// bytes the probe read.
func displayOf(t *testing.T, ctx context.Context, b []byte, budget *displayBudget) (detected string, g geometry, validated bool, err error) {
	t.Helper()
	body := bytes.NewReader(b)
	detected, g, prefix, err := probe(body)
	if err != nil {
		return "", geometry{}, false, err
	}
	if prefix != nil && displayEligible(detected, g, int64(len(b))) && budget.take(int64(len(b)), int64(g.width)*int64(g.height)) {
		validated, err = validateJPEGDisplay(ctx, prefix, body, int64(len(b)), g)
	}
	return detected, g, validated, err
}

// An untransformed JPEG that decodes, from the same reader the probe used,
// to exactly its measured size is validated; with or without an EXIF
// orientation of 1.
func TestJPEGDisplay_AMatchingJPEGIsValidated(t *testing.T) {
	ctx := context.Background()
	plain := jpegNoise(t, 640, 360)
	if len(plain) <= GeometryProbeBytes/8 {
		t.Fatalf("fixture is %d bytes; want its scan well past the identification read", len(plain))
	}
	for name, b := range map[string][]byte{
		"no exif":       plain,
		"orientation 1": jpegWithSegments(jpegOf(t, 64, 48), exifAPP1(1)),
		"small":         jpegOf(t, 3, 2),
	} {
		d, g, ok, err := displayOf(t, ctx, b, newDisplayBudget())
		if err != nil || d != "image/jpeg" || !g.ok || g.orientation != 1 || !ok {
			t.Errorf("%s: %q %+v validated %v %v", name, d, g, ok, err)
		}
	}
}

// What is not an untransformed, measured JPEG within the budgets is never
// decoded: a skip is not a failure and changes no other result.
func TestJPEGDisplay_OnlyAnUntransformedMeasuredJPEGIsDecoded(t *testing.T) {
	ctx := context.Background()
	for name, c := range map[string]struct {
		b        []byte
		geometry string
	}{
		"orientation 6 (swapped)": {jpegWithSegments(jpegOf(t, 64, 48), exifAPP1(6)), "48x64"},
		"orientation 3 (rotated)": {jpegWithSegments(jpegOf(t, 64, 48), exifAPP1(3)), "64x48"},
		"a png":                   {pngOf(t, 40, 30), "40x30"},
		"a gif":                   {gifOf(t, 20, 10), "20x10"},
		"plain text":              {bytes.Repeat([]byte("not an image "), 100), "none"},
	} {
		_, g, ok, err := displayOf(t, ctx, c.b, newDisplayBudget())
		got := "none"
		if g.ok {
			got = strconv.Itoa(g.width) + "x" + strconv.Itoa(g.height)
		}
		if err != nil || ok || got != c.geometry {
			t.Errorf("%s: geometry %s validated %v %v; want geometry %s, not validated", name, got, ok, err, c.geometry)
		}
	}
}

// An ordinary file cut short keeps its header, so it is measured, but it
// does not decode: not validated, and no error.
func TestJPEGDisplay_AnIncompleteFileIsMeasuredButNotValidated(t *testing.T) {
	ctx := context.Background()
	full := jpegNoise(t, 320, 200)
	cut := full[:len(full)*3/5]
	d, g, ok, err := displayOf(t, ctx, cut, newDisplayBudget())
	if err != nil || d != "image/jpeg" || !g.ok || g.width != 320 || g.height != 200 || ok {
		t.Fatalf("a cut jpeg: %q %+v validated %v %v; want measured 320x200, not validated", d, g, ok, err)
	}
	// A decode that disagrees with the measured size is not validated.
	if ok, err := validateJPEGDisplay(ctx, nil, bytes.NewReader(full), int64(len(full)), geometry{width: 321, height: 200, orientation: 1, ok: true}); err != nil || ok {
		t.Fatalf("a size mismatch: validated %v %v", ok, err)
	}
}

// The budgets are checked from what is already known, before anything is
// read or decoded: an original over the byte or pixel bound is never
// eligible, and a record's originals share a bounded budget.
func TestJPEGDisplay_BudgetsAreCheckedBeforeDecoding(t *testing.T) {
	g := func(w, h int) geometry { return geometry{width: w, height: h, orientation: 1, ok: true} }
	for name, c := range map[string]struct {
		g    geometry
		size int64
		want bool
	}{
		"within both":                 {g(4096, 4096), DisplayMaxBytes, true},
		"one byte over":               {g(64, 48), DisplayMaxBytes + 1, false},
		"one pixel row over":          {g(4096, 4097), 1 << 20, false},
		"a long thin image within":    {g(65535, 256), 1 << 20, true},
		"a long thin image over":      {g(65535, 257), 1 << 20, false},
		"empty":                       {g(64, 48), 0, false},
		"unmeasured":                  {geometry{}, 1 << 20, false},
		"swapped by orientation":      {geometry{width: 48, height: 64, orientation: 6, ok: true}, 1 << 20, false},
		"orientation not established": {geometry{width: 48, height: 64, orientation: 0, ok: true}, 1 << 20, false},
	} {
		if got := displayEligible("image/jpeg", c.g, c.size); got != c.want {
			t.Errorf("%s: eligible %v, want %v", name, got, c.want)
		}
	}
	if displayEligible("image/png", g(64, 48), 1<<20) {
		t.Error("a png is eligible")
	}
	b := newDisplayBudget()
	for i := 0; i < 4; i++ {
		if !b.take(DisplayMaxBytes, DisplayMaxPixels) {
			t.Fatalf("maximal original %d refused within the record budget", i+1)
		}
	}
	if b.take(1, 1) {
		t.Fatal("a fifth original fits a spent record budget")
	}
	b = newDisplayBudget()
	if !b.take(DisplayRecordMaxBytes-10, 100) || b.take(11, 1) || !b.take(10, 1) {
		t.Fatal("the byte budget is not charged exactly")
	}
	var none *displayBudget
	if none.take(1, 1) {
		t.Fatal("no budget admits a validation")
	}
	// A record of five matching JPEGs validates while its budget lasts;
	// once spent, the rest are skipped, not failed.
	small := newDisplayBudget()
	small.bytes, small.pixels = 1<<30, 2*64*48
	results := ""
	for i := 0; i < 3; i++ {
		_, _, ok, err := displayOf(t, context.Background(), jpegOf(t, 64, 48), small)
		if err != nil {
			t.Fatal(err)
		}
		if ok {
			results += "v"
		} else {
			results += "-"
		}
	}
	if results != "vv-" {
		t.Fatalf("with budget for two: %s", results)
	}
}

// A cancelled attempt ends the validation with its error, including while
// it waits for the process's one decode slot.
func TestJPEGDisplay_CancellationEndsTheValidation(t *testing.T) {
	b := jpegNoise(t, 320, 200)
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	if _, _, ok, err := displayOf(t, cancelled, b, newDisplayBudget()); ok || !errors.Is(err, context.Canceled) {
		t.Fatalf("a cancelled attempt: validated %v %v", ok, err)
	}
	displayGate <- struct{}{} // another decode holds the slot
	defer func() { <-displayGate }()
	waiting, stop := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer stop()
	if _, _, ok, err := displayOf(t, waiting, b, newDisplayBudget()); ok || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("waiting for the slot: validated %v %v", ok, err)
	}
}
