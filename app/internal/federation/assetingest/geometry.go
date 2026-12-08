// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// The receiver's measurement of a received original's pixel geometry
// (#1575, ADR 0104, migration 00108).
//
// Nothing on the wire carries dimensions (spec v1 §17.2.2), and a
// received version is never run through the local preview pipeline, so
// a received original has a size only if this instance measures the
// bytes it verified. The measurement is taken once, from the held
// original, before the transaction that completes the record, and is
// written in that transaction with the original's verification: a
// pending version has none, and a successor's replaces its predecessor's
// in the same commit.
//
// # The probe
//
// identify reads the first 512 bytes of the original for its media type
// identification (#1574), exactly as before. Any content that does not
// begin with the signature of PNG, JPEG, GIF or WebP (geometryFormat) is
// never read past those bytes and never reaches a decoder. For those four
// the 512 bytes are measured first; only when they do not settle the
// geometry (the header or the orientation lies further on) does the same
// open read on, to at most GeometryProbeBytes. A file shorter than 512
// bytes is measured from what was read.
//
// # What is measured, and what is not claimed
//
// The size the format's own header declares, through that format's
// DecodeConfig, chosen by the signature and never by the declared media
// type. For an EXIF orientation of 5 to 8 the width and height are
// swapped, the after-rotation definition the local preview pipeline uses
// (asset/pixeldims). A header is a measurement, not a proof that the
// image decodes: fixity is established separately (§17.6), and nothing
// here claims more than the header says. For a GIF the header's size is
// the logical screen, which can differ from the first frame's bounds the
// preview pipeline renders; the two definitions are not promised to agree
// for every file.
//
// # The metadata read
//
// The orientation is taken only from the container's own EXIF payload,
// found by walking the container's structure inside the probe, and
// consumed only when that structure checks out:
//
//   - JPEG: segments up to the start of scan; every APPn segment precedes
//     it, so reaching it settles the orientation.
//   - PNG: chunks; an eXIf chunk is used only when its CRC matches, and
//     its absence is established only by an IEND chunk that is empty with
//     a matching CRC.
//   - WebP: RIFF chunks, kept inside the extent the RIFF header declares,
//     padding included; a simple (VP8 or VP8L) file has no EXIF, and an
//     extended (VP8X) one declares whether it has.
//
// When the probe ends before the structure settles the orientation, or
// the metadata is damaged or ambiguous, NOTHING is recorded: a clipped
// container is never read as having no orientation. Equally, a size
// outside 1..MaxGeometryDimension, a malformed header, or an orientation
// tag outside 1..8 records nothing. No default size is ever stored.

package assetingest

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"hash/crc32"
	"image"
	"image/gif"
	"image/jpeg"
	"image/png"
	"io"
	"net/http"

	"golang.org/x/image/webp"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/asset/metadata"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/asset/metadata/exif"
)

// GeometryBy names the measurement recorded as geometry_by.
const GeometryBy = "image.DecodeConfig+exif-orientation"

// identifyBytes is how much of every original the media type
// identification reads (#1574).
const identifyBytes = 512

// GeometryProbeBytes bounds how much of a PNG, JPEG, GIF or WebP original
// is read to measure it: the header and, where the container keeps it
// there, its EXIF.
const GeometryProbeBytes = 1 << 20

// MaxGeometryDimension is the largest width or height recorded, this
// receiver's own bound (migration 00108 enforces the same range).
const MaxGeometryDimension = 65535

// geometry is a measured size; ok is false when nothing was measured.
// orientation is the EXIF orientation the measurement established (1 to
// 8; 1 when the container carries none), set only when ok. The display
// validation (jpeg_display.go) needs it: only an untransformed (1) JPEG
// is decoded to the same size as its canvas.
type geometry struct {
	width, height int
	orientation   int
	ok            bool
}

// geometryFormat names the format whose signature head begins with, of
// the four this receiver measures, or "" for any other content.
func geometryFormat(head []byte) string {
	switch {
	case bytes.HasPrefix(head, []byte("\x89PNG\r\n\x1a\n")):
		return "png"
	case len(head) >= 3 && head[0] == 0xff && head[1] == 0xd8 && head[2] == 0xff:
		return "jpeg"
	case bytes.HasPrefix(head, []byte("GIF87a")), bytes.HasPrefix(head, []byte("GIF89a")):
		return "gif"
	case len(head) >= 12 && string(head[:4]) == "RIFF" && string(head[8:12]) == "WEBP":
		return "webp"
	}
	return ""
}

// probeOriginal reads one original from its start: the media type from
// the first identifyBytes, exactly as identify always has (a failure to
// read them is the error). For a measured format those bytes are measured
// first, and only when they leave the geometry unsettled does the read go
// on, to at most GeometryProbeBytes. A failure past the first
// identifyBytes only leaves the geometry unmeasured.
func probeOriginal(body io.Reader) (string, geometry, error) {
	detected, g, _, err := probe(body)
	return detected, g, err
}

// probe is probeOriginal, also returning the bytes it read from body, in
// order: the stream continues exactly after them, so a later reader of
// the same open (the display validation) starts from the original's
// first byte by reading prefix and then body. prefix is nil only with an
// error, or after an extension read failed (then nothing further is
// read from body).
func probe(body io.Reader) (detected string, g geometry, prefix []byte, err error) {
	head := make([]byte, identifyBytes)
	n, err := io.ReadFull(body, head)
	if err != nil && !errors.Is(err, io.ErrUnexpectedEOF) && !errors.Is(err, io.EOF) {
		return "", geometry{}, nil, err
	}
	detected = http.DetectContentType(head[:n])
	if geometryFormat(head[:n]) == "" {
		return detected, geometry{}, head[:n], nil
	}
	if g := measureGeometry(head[:n]); g.ok || n < identifyBytes {
		return detected, g, head[:n], nil // settled, or the whole original was read
	}
	buf := make([]byte, GeometryProbeBytes)
	copy(buf, head)
	m, err := io.ReadFull(body, buf[identifyBytes:])
	if err != nil && !errors.Is(err, io.ErrUnexpectedEOF) && !errors.Is(err, io.EOF) {
		return detected, geometry{}, nil, nil
	}
	return detected, measureGeometry(buf[:identifyBytes+m]), buf[:identifyBytes+m], nil
}

// measureGeometry measures the original whose first bytes are prefix (at
// most GeometryProbeBytes, or the whole original if shorter).
func measureGeometry(prefix []byte) geometry {
	var cfg image.Config
	var err error
	var orientation int
	var known bool
	r := bytes.NewReader(prefix)
	switch geometryFormat(prefix) {
	case "png":
		if cfg, err = png.DecodeConfig(r); err == nil {
			orientation, known = pngOrientation(prefix)
		}
	case "jpeg":
		if cfg, err = jpeg.DecodeConfig(r); err == nil {
			orientation, known = jpegOrientation(prefix)
		}
	case "gif":
		if cfg, err = gif.DecodeConfig(r); err == nil {
			orientation, known = 1, true // GIF carries no EXIF
		}
	case "webp":
		if cfg, err = webp.DecodeConfig(r); err == nil {
			orientation, known = webpOrientation(prefix)
		}
	default:
		return geometry{}
	}
	if err != nil || !known || cfg.Width < 1 || cfg.Height < 1 || cfg.Width > MaxGeometryDimension || cfg.Height > MaxGeometryDimension {
		return geometry{}
	}
	w, h := cfg.Width, cfg.Height
	if orientation >= 5 {
		w, h = h, w
	}
	return geometry{width: w, height: h, orientation: orientation, ok: true}
}

// orientationOf reads the orientation from an EXIF (TIFF) payload with
// the local metadata extractor: 1 when the payload carries none, known
// false when it is malformed or names a value outside 1..8.
func orientationOf(payload []byte) (int, bool) {
	res, err := exif.New().Extract(context.Background(), bytes.NewReader(payload), "image/jpeg")
	switch {
	case errors.Is(err, metadata.ErrNoMetadata):
		return 1, true
	case err != nil:
		return 0, false
	case res.Orientation == 0:
		return 1, true
	case res.Orientation >= 1 && res.Orientation <= 8:
		return res.Orientation, true
	}
	return 0, false
}

// jpegOrientation walks the JPEG segments up to the start of scan: every
// APPn segment precedes it, so reaching it inside the prefix settles the
// orientation. The first APP1 Exif segment is the EXIF payload.
func jpegOrientation(b []byte) (int, bool) {
	if len(b) < 4 || b[0] != 0xff || b[1] != 0xd8 {
		return 0, false
	}
	var payload []byte
	i := 2
	for {
		if i+2 > len(b) || b[i] != 0xff {
			return 0, false // clipped, or not a marker
		}
		m := b[i+1]
		switch {
		case m == 0xff: // fill byte
			i++
			continue
		case m == 0xda: // start of scan: every metadata segment was seen
			if payload == nil {
				return 1, true
			}
			return orientationOf(payload)
		case m == 0xd9 || m == 0x01 || (m >= 0xd0 && m <= 0xd7): // no length
			i += 2
			continue
		}
		if i+4 > len(b) {
			return 0, false
		}
		n := int(binary.BigEndian.Uint16(b[i+2:]))
		if n < 2 || i+2+n > len(b) {
			return 0, false // malformed, or clipped inside a segment
		}
		seg := b[i+4 : i+2+n]
		if m == 0xe1 && payload == nil && len(seg) >= 6 && string(seg[:6]) == "Exif\x00\x00" {
			payload = seg[6:]
		}
		i += 2 + n
	}
}

// pngMaxChunk is the largest chunk length PNG allows (2^31 - 1).
const pngMaxChunk = 1<<31 - 1

// pngOrientation walks the PNG chunks. An eXIf chunk inside the prefix
// with a matching CRC settles the orientation; so does an IEND chunk,
// empty and with a matching CRC, reached without one. A prefix that ends
// first leaves it unknown (eXIf may follow the image data), and so does a
// damaged eXIf or IEND.
func pngOrientation(b []byte) (int, bool) {
	const sig = "\x89PNG\r\n\x1a\n"
	if len(b) < len(sig) || string(b[:len(sig)]) != sig {
		return 0, false
	}
	i := len(sig)
	for {
		if i+12 > len(b) {
			return 0, false
		}
		n := binary.BigEndian.Uint32(b[i:])
		if n > pngMaxChunk || uint64(i)+12+uint64(n) > uint64(len(b)) {
			return 0, false
		}
		dataEnd := i + 8 + int(n)
		typ := b[i+4 : i+8]
		crcOK := crc32.ChecksumIEEE(b[i+4:dataEnd]) == binary.BigEndian.Uint32(b[dataEnd:])
		switch string(typ) {
		case "eXIf":
			if !crcOK {
				return 0, false
			}
			return orientationOf(b[i+8 : dataEnd])
		case "IEND":
			if n != 0 || !crcOK {
				return 0, false
			}
			return 1, true
		}
		i = dataEnd + 4
	}
}

// webpOrientation reads the RIFF chunks. A simple (VP8 or VP8L) file has
// no EXIF; an extended (VP8X) one declares whether it has EXIF in its
// flags, and its EXIF chunk must then lie, padding included, inside both
// the extent the RIFF header declares and the prefix.
func webpOrientation(b []byte) (int, bool) {
	if len(b) < 21 || string(b[:4]) != "RIFF" || string(b[8:12]) != "WEBP" {
		return 0, false
	}
	switch string(b[12:16]) {
	case "VP8 ", "VP8L":
		return 1, true
	case "VP8X":
	default:
		return 0, false
	}
	const exifFlag = 0x08
	if b[20]&exifFlag == 0 {
		return 1, true
	}
	extent := 8 + uint64(binary.LittleEndian.Uint32(b[4:8])) // the RIFF chunk's end
	i := uint64(12)
	for {
		if i+8 > extent || i+8 > uint64(len(b)) {
			return 0, false
		}
		n := uint64(binary.LittleEndian.Uint32(b[i+4:]))
		dataEnd := i + 8 + n
		end := dataEnd + n%2 // chunks are padded to an even size
		if end > extent || end > uint64(len(b)) {
			return 0, false // outside the declared extent, or clipped (padding included)
		}
		if string(b[i:i+4]) == "EXIF" {
			return orientationOf(b[i+8 : dataEnd])
		}
		i = end
	}
}
