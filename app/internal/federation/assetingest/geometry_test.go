// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// #1575: the receiver's geometry measurement (geometry.go), pinned on
// benign fixtures built here: images encoded by the standard library,
// minimal EXIF payloads naming one orientation, and WebP headers. No
// fixture is read from disk and none is crafted to defeat a check.

package assetingest

import (
	"bytes"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"hash/crc32"
	"image"
	"image/color"
	"image/gif"
	"image/jpeg"
	"image/png"
	"io"
	"net/http"
	"testing"
)

func rgba(w, h int) *image.RGBA {
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for i := range img.Pix {
		img.Pix[i] = byte(i * 7)
	}
	return img
}

func pngOf(t *testing.T, w, h int) []byte {
	t.Helper()
	var b bytes.Buffer
	if err := png.Encode(&b, rgba(w, h)); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func jpegOf(t *testing.T, w, h int) []byte {
	t.Helper()
	var b bytes.Buffer
	if err := jpeg.Encode(&b, rgba(w, h), nil); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func gifOf(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewPaletted(image.Rect(0, 0, w, h), color.Palette{color.Black, color.White})
	var b bytes.Buffer
	if err := gif.Encode(&b, img, nil); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

// tiffOrientation is a minimal little-endian TIFF (EXIF) payload whose
// IFD0 holds one entry: Orientation (0x0112, SHORT) = o.
func tiffOrientation(o uint16) []byte {
	b := []byte{'I', 'I', 0x2a, 0x00, 8, 0, 0, 0}
	b = binary.LittleEndian.AppendUint16(b, 1)      // one entry
	b = binary.LittleEndian.AppendUint16(b, 0x0112) // Orientation
	b = binary.LittleEndian.AppendUint16(b, 3)      // SHORT
	b = binary.LittleEndian.AppendUint32(b, 1)      // count
	b = binary.LittleEndian.AppendUint16(b, o)
	b = append(b, 0, 0)                           // value padding
	return binary.LittleEndian.AppendUint32(b, 0) // no next IFD
}

// jpegWithSegments inserts segments right after a JPEG's SOI.
func jpegWithSegments(j []byte, segs ...[]byte) []byte {
	out := append([]byte{}, j[:2]...)
	for _, s := range segs {
		out = append(out, s...)
	}
	return append(out, j[2:]...)
}

func segment(marker byte, payload []byte) []byte {
	s := []byte{0xff, marker}
	s = binary.BigEndian.AppendUint16(s, uint16(len(payload)+2))
	return append(s, payload...)
}

func exifAPP1(o uint16) []byte {
	return segment(0xe1, append([]byte("Exif\x00\x00"), tiffOrientation(o)...))
}

// pngWithChunk inserts a chunk right after a PNG's IHDR.
func pngWithChunk(p []byte, typ string, data []byte) []byte {
	ihdrEnd := 8 + 8 + 13 + 4
	c := binary.BigEndian.AppendUint32(nil, uint32(len(data)))
	c = append(c, typ...)
	c = append(c, data...)
	c = binary.BigEndian.AppendUint32(c, crc32.ChecksumIEEE(append([]byte(typ), data...)))
	out := append([]byte{}, p[:ihdrEnd]...)
	out = append(out, c...)
	return append(out, p[ihdrEnd:]...)
}

func riffChunk(typ string, data []byte) []byte {
	c := append([]byte(typ), binary.LittleEndian.AppendUint32(nil, uint32(len(data)))...)
	c = append(c, data...)
	if len(data)%2 == 1 {
		c = append(c, 0)
	}
	return c
}

func riff(chunks ...[]byte) []byte {
	var body []byte
	for _, c := range chunks {
		body = append(body, c...)
	}
	out := append([]byte("RIFF"), binary.LittleEndian.AppendUint32(nil, uint32(4+len(body)))...)
	out = append(out, "WEBP"...)
	return append(out, body...)
}

// vp8l is a lossless WebP bitstream header for a w x h image: enough for
// a header measurement, not a decodable image.
func vp8l(w, h int) []byte {
	v := uint32(w-1) | uint32(h-1)<<14
	return riffChunk("VP8L", append([]byte{0x2f}, binary.LittleEndian.AppendUint32(nil, v)...))
}

func vp8x(w, h int, flags byte) []byte {
	d := []byte{flags, 0, 0, 0}
	d = append(d, byte(w-1), byte((w-1)>>8), byte((w-1)>>16))
	d = append(d, byte(h-1), byte((h-1)>>8), byte((h-1)>>16))
	return riffChunk("VP8X", d)
}

const vp8xExif = 0x08

func TestMeasureGeometry_HeaderSizesByContent(t *testing.T) {
	for _, tc := range []struct {
		name string
		b    []byte
		w, h int
	}{
		{"png", pngOf(t, 40, 30), 40, 30},
		{"gif", gifOf(t, 20, 10), 20, 10},
		{"jpeg without exif", jpegOf(t, 60, 30), 60, 30},
		{"webp lossless", riff(vp8l(50, 40)), 50, 40},
		{"webp extended without exif", riff(vp8x(70, 20, 0), vp8l(70, 20)), 70, 20},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if g := measureGeometry(tc.b); !g.ok || g.width != tc.w || g.height != tc.h {
				t.Fatalf("%+v, want %dx%d", g, tc.w, tc.h)
			}
		})
	}
}

func TestMeasureGeometry_OrientationSwapsFiveToEight(t *testing.T) {
	j := jpegOf(t, 60, 30)
	for o := uint16(1); o <= 8; o++ {
		w, h := 60, 30
		if o >= 5 {
			w, h = 30, 60
		}
		if g := measureGeometry(jpegWithSegments(j, exifAPP1(o))); !g.ok || g.width != w || g.height != h {
			t.Errorf("jpeg orientation %d: %+v, want %dx%d", o, g, w, h)
		}
	}
	// PNG and WebP carry EXIF too; the local preview applies it to both.
	if g := measureGeometry(pngWithChunk(pngOf(t, 40, 30), "eXIf", tiffOrientation(6))); !g.ok || g.width != 30 || g.height != 40 {
		t.Errorf("png eXIf orientation 6: %+v", g)
	}
	if g := measureGeometry(pngWithChunk(pngOf(t, 40, 30), "eXIf", tiffOrientation(3))); !g.ok || g.width != 40 || g.height != 30 {
		t.Errorf("png eXIf orientation 3: %+v", g)
	}
	webp := riff(vp8x(70, 20, vp8xExif), vp8l(70, 20), riffChunk("EXIF", tiffOrientation(8)))
	if g := measureGeometry(webp); !g.ok || g.width != 20 || g.height != 70 {
		t.Errorf("webp EXIF orientation 8: %+v", g)
	}
	// An APP1 that is not Exif, and an EXIF payload without an
	// orientation, both mean orientation 1.
	other := segment(0xe1, []byte("http://ns.adobe.com/xap/1.0/\x00<x/>"))
	if g := measureGeometry(jpegWithSegments(j, other)); !g.ok || g.width != 60 {
		t.Errorf("xmp app1: %+v", g)
	}
}

func TestMeasureGeometry_NothingWhenNotEstablished(t *testing.T) {
	j := jpegOf(t, 60, 30)
	p := pngOf(t, 40, 30)
	big := segment(0xe2, make([]byte, 60000))
	var padded [][]byte
	for i := 0; i < GeometryProbeBytes/60000+2; i++ {
		padded = append(padded, big)
	}
	clipJPEG := jpegWithSegments(j, padded...)
	for _, tc := range []struct {
		name string
		b    []byte
	}{
		{"empty", nil},
		{"not an image", []byte("plain text, declared as image/png")},
		{"jpeg marker then garbage", append([]byte{0xff, 0xd8, 0xff, 0xe0}, make([]byte, 2048)...)},
		{"png header only", p[:8]},
		{"orientation out of range", jpegWithSegments(j, exifAPP1(9))},
		{"malformed exif", jpegWithSegments(j, segment(0xe1, append([]byte("Exif\x00\x00"), 'I', 'I', 0x2a, 0, 0xff, 0xff, 0xff, 0x7f)))},
		// Clipped before the start of scan: an Exif segment could follow.
		{"jpeg clipped before its scan", clipJPEG[:GeometryProbeBytes]},
		// Clipped before IEND, with no eXIf seen: eXIf may follow.
		{"png clipped before IEND", p[:len(p)-12]},
		// Extended WebP declares EXIF, but it is not inside the prefix.
		{"webp exif beyond the prefix", riff(vp8x(70, 20, vp8xExif), vp8l(70, 20))},
		{"webp exif clipped", riff(vp8x(70, 20, vp8xExif), vp8l(70, 20), riffChunk("EXIF", tiffOrientation(6)))[:50]},
		{"png wider than the bound", pngOf(t, MaxGeometryDimension+1, 1)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if g := measureGeometry(tc.b); g.ok {
				t.Fatalf("measured %+v, want nothing", g)
			}
		})
	}
	// The whole JPEG (its scan inside the prefix) is measured.
	if len(clipJPEG) <= GeometryProbeBytes {
		t.Fatalf("fixture is %d bytes, not over the probe", len(clipJPEG))
	}
	if g := measureGeometry(clipJPEG); !g.ok || g.width != 60 {
		t.Fatalf("the unclipped padded jpeg: %+v", g)
	}
}

func TestMeasureGeometry_ProvenanceAndBounds(t *testing.T) {
	if GeometryBy == "" || len(GeometryBy) > 128 {
		t.Fatalf("geometry_by %q is outside the 1..128 bytes migration 00108 allows", GeometryBy)
	}
	if MaxGeometryDimension != 65535 {
		t.Fatalf("the bound %d differs from migration 00108's 65535", MaxGeometryDimension)
	}
	if g := measureGeometry(pngOf(t, MaxGeometryDimension, 1)); !g.ok || g.width != MaxGeometryDimension {
		t.Fatalf("a width at the bound: %+v", g)
	}
}

// countingReader counts the bytes read through it and, when failAt is set,
// fails once that many have been read.
type countingReader struct {
	r      io.Reader
	n      int
	failAt int
}

func (c *countingReader) Read(p []byte) (int, error) {
	if c.failAt > 0 {
		if c.n >= c.failAt {
			return 0, errors.New("storage read failed")
		}
		if c.n+len(p) > c.failAt {
			p = p[:c.failAt-c.n]
		}
	}
	k, err := c.r.Read(p)
	c.n += k
	return k, err
}

// pngNoise is a PNG of incompressible pixels, larger than the probe for
// a large enough size.
func pngNoise(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	_, _ = rand.Read(img.Pix)
	var b bytes.Buffer
	if err := png.Encode(&b, img); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

// gifNoise is a two-colour GIF of random pixels, far larger than the
// identification read.
func gifNoise(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewPaletted(image.Rect(0, 0, w, h), color.Palette{color.Black, color.White})
	_, _ = rand.Read(img.Pix)
	for i := range img.Pix {
		img.Pix[i] &= 1
	}
	var b bytes.Buffer
	if err := gif.Encode(&b, img, nil); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

// The reader identify hands the probe: content of no measured format
// stops at the identification's 512 bytes and never reaches a decoder; a
// measured format whose first 512 bytes settle its geometry is not read
// further; one they leave unsettled is read on within the bound; a short
// file is measured from the identification read alone; failures keep
// their meaning.
func TestProbeOriginal_OnlyMeasuredFormatsAreReadPastTheIdentification(t *testing.T) {
	big := func(head string) []byte {
		b := bytes.Repeat([]byte("a"), 2<<20)
		copy(b, head)
		return b
	}
	for name, body := range map[string][]byte{
		"plain text": big("plain text, declared as image/png"),
		"pdf":        big("%PDF-1.7\n"),
		"zip":        big("PK\x03\x04"),
		"tiff":       big("II*\x00"),
		"bmp":        big("BM"),
	} {
		c := &countingReader{r: bytes.NewReader(body)}
		detected, g, err := probeOriginal(c)
		if err != nil || g.ok || c.n != identifyBytes || detected != http.DetectContentType(body[:identifyBytes]) {
			t.Errorf("%s: read %d bytes, detected %q, geometry %+v, err %v; want %d bytes, no geometry", name, c.n, detected, g, err, identifyBytes)
		}
	}

	large := pngNoise(t, 900, 700)
	if len(large) <= GeometryProbeBytes {
		t.Fatalf("fixture is %d bytes, not over the probe", len(large))
	}
	c := &countingReader{r: bytes.NewReader(large)}
	detected, g, err := probeOriginal(c)
	// Clipped before IEND with no eXIf seen: the orientation is unknown.
	if err != nil || detected != "image/png" || c.n != GeometryProbeBytes || g.ok {
		t.Fatalf("large png: read %d, %q, %+v, %v", c.n, detected, g, err)
	}
	// The header and the eXIf both lie in the first 512 bytes.
	c = &countingReader{r: bytes.NewReader(pngWithChunk(large, "eXIf", tiffOrientation(6)))}
	if _, g, err := probeOriginal(c); err != nil || c.n != identifyBytes || !g.ok || g.width != 700 || g.height != 900 {
		t.Fatalf("large png with eXIf before its data: read %d, %+v, %v", c.n, g, err)
	}
	gifLarge := gifNoise(t, 160, 120)
	if len(gifLarge) <= 4*identifyBytes {
		t.Fatalf("fixture is %d bytes, not well over the identification read", len(gifLarge))
	}
	c = &countingReader{r: bytes.NewReader(gifLarge)}
	if detected, g, err := probeOriginal(c); err != nil || detected != "image/gif" || c.n != identifyBytes || !g.ok || g.width != 160 || g.height != 120 {
		t.Fatalf("large gif: read %d, %q, %+v, %v", c.n, detected, g, err)
	}

	small := pngOf(t, 3, 2)
	if len(small) >= identifyBytes {
		t.Fatalf("fixture is %d bytes, not under the identification read", len(small))
	}
	c = &countingReader{r: bytes.NewReader(small)}
	if _, g, err := probeOriginal(c); err != nil || c.n != len(small) || !g.ok || g.width != 3 || g.height != 2 {
		t.Fatalf("small png: read %d, %+v, %v", c.n, g, err)
	}

	// A read failure past the identification only omits the geometry; one
	// within it is the error, as before.
	c = &countingReader{r: bytes.NewReader(large), failAt: 4096}
	if detected, g, err := probeOriginal(c); err != nil || detected != "image/png" || g.ok {
		t.Fatalf("a failure past 512 bytes: %q, %+v, %v", detected, g, err)
	}
	c = &countingReader{r: bytes.NewReader(large), failAt: 100}
	if _, _, err := probeOriginal(c); err == nil {
		t.Fatal("a failure within the first 512 bytes was not the error")
	}
}

// Metadata is consumed only when its own structure checks out: a PNG
// eXIf with a wrong CRC, an IEND that is not empty or has a wrong CRC,
// and a WebP EXIF chunk (or its padding) outside the extent the RIFF
// header declares or past the end of the prefix all leave the
// orientation, and so the geometry, unknown.
func TestMeasureGeometry_DamagedMetadataIsNotUsed(t *testing.T) {
	p := pngOf(t, 40, 30)
	tiff := tiffOrientation(6)
	withExif := pngWithChunk(p, "eXIf", tiff)
	if g := measureGeometry(withExif); !g.ok || g.width != 30 {
		t.Fatalf("the intact eXIf: %+v", g)
	}
	badExif := append([]byte{}, withExif...)
	badExif[8+25+8+len(tiff)] ^= 0xff // the eXIf chunk's CRC
	badEnd := append([]byte{}, p...)
	badEnd[len(badEnd)-1] ^= 0xff // IEND's CRC
	longEnd := append([]byte{}, p[:len(p)-12]...)
	longEnd = binary.BigEndian.AppendUint32(longEnd, 4)
	longEnd = append(longEnd, "IENDxxxx"...)
	longEnd = binary.BigEndian.AppendUint32(longEnd, crc32.ChecksumIEEE([]byte("IENDxxxx")))

	simple := riff(vp8x(70, 20, vp8xExif), vp8l(70, 20))
	outside := append(append([]byte{}, simple...), riffChunk("EXIF", tiff)...) // RIFF size not counting it
	odd := append(append([]byte{}, tiff...), 0)                                // an odd-sized payload
	padded := riff(vp8x(70, 20, vp8xExif), vp8l(70, 20), riffChunk("EXIF", odd))
	if g := measureGeometry(padded); !g.ok || g.width != 20 || g.height != 70 {
		t.Fatalf("an odd EXIF padded inside the extent: %+v", g)
	}
	padClipped := padded[:len(padded)-1] // the pad byte is past the prefix
	padOutside := append([]byte{}, padded...)
	binary.LittleEndian.PutUint32(padOutside[4:], binary.LittleEndian.Uint32(padded[4:])-1) // the pad byte falls outside

	for name, b := range map[string][]byte{
		"png eXIf with a wrong CRC":                     badExif,
		"png IEND with a wrong CRC":                     badEnd,
		"png IEND that is not empty":                    longEnd,
		"webp EXIF outside the declared extent":         outside,
		"webp EXIF padding outside the declared extent": padOutside,
		"webp EXIF padding past the prefix":             padClipped,
	} {
		if g := measureGeometry(b); g.ok {
			t.Errorf("%s: measured %+v, want nothing", name, g)
		}
	}
	// Bytes after a well-formed RIFF extent are not read as chunks.
	trailing := append(riff(vp8x(70, 20, vp8xExif), vp8l(70, 20), riffChunk("EXIF", tiff)), "trailing bytes"...)
	if g := measureGeometry(trailing); !g.ok || g.width != 20 || g.height != 70 {
		t.Fatalf("a webp with bytes after its extent: %+v", g)
	}
}
