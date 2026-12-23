// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

//go:build linux

package helper_test

import (
	"bytes"
	"context"
	"image"
	"image/color"
	"image/png"
	"io"
	"math/rand"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/formatid"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/formatid/helper"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/formatid/signature"
)

// The test binary doubles as the real helper: the Runner re-executes it
// exactly as it runs aa-format-identify (protocol arguments, empty
// environment), and TestMain recognises the protocol arguments and runs
// helper.Main, the same code cmd/aa-format-identify runs, with real
// siegfried and real limits in a real child process.
func TestMain(m *testing.M) {
	if len(os.Args) > 1 && os.Args[1] == "-protocol" {
		if raceEnabled {
			// The race detector's shadow memory cannot live under any
			// RLIMIT_AS; every other limit still applies.
			helper.SetLimitsForTest(helper.LimitsWithoutAddressSpace)
		}
		os.Exit(helper.Main(os.Args[1:], os.Stdout, os.Stderr))
	}
	os.Exit(m.Run())
}

func runner(t *testing.T) *formatid.Runner {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	rn := formatid.NewRunner(exe)
	rn.TempDir = t.TempDir()
	return rn
}

// Benign fixtures, generated here.

func pngBytes(t *testing.T) []byte {
	t.Helper()
	m := image.NewRGBA(image.Rect(0, 0, 4, 4))
	for i := 0; i < 16; i++ {
		m.Set(i%4, i/4, color.RGBA{uint8(i * 16), 80, 160, 255})
	}
	var b bytes.Buffer
	if err := png.Encode(&b, m); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

var pdfBytes = []byte("%PDF-1.4\n1 0 obj\n<< /Type /Catalog /Pages 2 0 R >>\nendobj\n2 0 obj\n<< /Type /Pages /Kids [] /Count 0 >>\nendobj\n" +
	"xref\n0 3\n0000000000 65535 f \n0000000009 00000 n \n0000000058 00000 n \ntrailer\n<< /Size 3 /Root 1 0 R >>\nstartxref\n107\n%%EOF\n")

// jfifBytes is a minimal JFIF JPEG: both "JPEG File Interchange Format
// 1.01" (fmt/43) and "Raw JPEG Stream" (fmt/41) match it.
func jfifBytes() []byte {
	b := []byte{0xFF, 0xD8, 0xFF, 0xE0, 0x00, 0x10, 'J', 'F', 'I', 'F', 0x00, 0x01, 0x01, 0x00, 0x00, 0x01, 0x00, 0x01, 0x00, 0x00}
	b = append(b, bytes.Repeat([]byte{0x11}, 64)...)
	return append(b, 0xFF, 0xD9)
}

func unknownBytes() []byte {
	b := make([]byte, 4096)
	rand.New(rand.NewSource(1594)).Read(b)
	copy(b, []byte{0x00, 0x13, 0x37, 0x42})
	return b
}

func identify(t *testing.T, rn *formatid.Runner, b []byte) formatid.Result {
	t.Helper()
	return rn.Identify(context.Background(), io.NopCloser(bytes.NewReader(b)))
}

func wantIdentified(t *testing.T, r formatid.Result, puid string) {
	t.Helper()
	if !r.Verified() || r.Outcome != formatid.Identified || r.Reason != formatid.ReasonUniqueByteMatch || r.PUID != puid {
		t.Fatalf("got %s/%s puid=%q candidates=%v, want identified %s", r.Outcome, r.Reason, r.PUID, r.Candidates, puid)
	}
	if r.Tool != formatid.Tool || r.ToolVersion != formatid.ToolVersion || r.Fingerprint != formatid.ExpectedFingerprint {
		t.Fatalf("identifier %s %s %s", r.Tool, r.ToolVersion, r.Fingerprint)
	}
}

func wantNoPUID(t *testing.T, r formatid.Result, outcome, reason string) {
	t.Helper()
	if r.Outcome != outcome || r.Reason != reason || r.PUID != "" || r.Verified() {
		t.Fatalf("got %s/%s puid=%q, want %s/%s and no PUID", r.Outcome, r.Reason, r.PUID, outcome, reason)
	}
}

func TestHelper_KnownFormats(t *testing.T) {
	rn := runner(t)
	r := identify(t, rn, pngBytes(t))
	wantIdentified(t, r, "fmt/11")
	if r.FormatName != "Portable Network Graphics" || r.MIME != "image/png" || r.Basis == "" {
		t.Fatalf("png details %+v", r)
	}
	wantIdentified(t, identify(t, rn, pdfBytes), "fmt/18")
}

// The caller's metadata is not an input: the API takes none, and a PNG
// in a file named photo.jpg is still identified by its bytes.
func TestHelper_MisleadingNameIsNotEvidence(t *testing.T) {
	p := filepath.Join(t.TempDir(), "photo.jpg")
	if err := os.WriteFile(p, pngBytes(t), 0o600); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(p)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	wantIdentified(t, runner(t).IdentifyFile(context.Background(), f), "fmt/11")
}

func TestHelper_UnknownTruncatedAndEmpty(t *testing.T) {
	rn := runner(t)
	wantNoPUID(t, identify(t, rn, unknownBytes()), formatid.Unknown, formatid.ReasonNoMatch)
	// The first 20 bytes of a real PNG: the signature needs more.
	wantNoPUID(t, identify(t, rn, pngBytes(t)[:20]), formatid.Unknown, formatid.ReasonNoMatch)
	wantNoPUID(t, identify(t, rn, nil), formatid.Unknown, formatid.ReasonEmptyInput)
}

func TestHelper_MultipleCandidatesAreAmbiguous(t *testing.T) {
	r := identify(t, runner(t), jfifBytes())
	wantNoPUID(t, r, formatid.Ambiguous, formatid.ReasonMultipleMatches)
	if len(r.Candidates) != 2 || r.Candidates[0].PUID != "fmt/41" || r.Candidates[1].PUID != "fmt/43" {
		t.Fatalf("candidates %+v", r.Candidates)
	}
}

func TestHelper_RepeatIdentificationIsStable(t *testing.T) {
	rn := runner(t)
	a, b := identify(t, rn, pngBytes(t)), identify(t, rn, pngBytes(t))
	wantIdentified(t, a, "fmt/11")
	wantIdentified(t, b, "fmt/11")
	if a.Fingerprint != b.Fingerprint || a.Basis != b.Basis || a.FormatName != b.FormatName {
		t.Fatalf("%+v != %+v", a, b)
	}
}

func TestHelper_SizeCap(t *testing.T) {
	rn := runner(t)
	rn.MaxBytes = 16
	wantNoPUID(t, identify(t, rn, pngBytes(t)), formatid.Failed, formatid.ReasonTooLarge)
}

func TestHelper_TimeBound(t *testing.T) {
	rn := runner(t)
	rn.Timeout = time.Nanosecond
	wantNoPUID(t, identify(t, rn, pngBytes(t)), formatid.Failed, formatid.ReasonTimeout)
}

// A helper that cannot run within its memory limit fails; it never
// yields a PUID.
func TestHelper_MemoryLimitFailsClosed(t *testing.T) {
	if raceEnabled {
		t.Skip("RLIMIT_AS is not applied under the race detector")
	}
	rn := runner(t)
	rn.MemoryBytes = 8 << 20
	r := identify(t, rn, pngBytes(t))
	if r.Outcome != formatid.Failed || r.PUID != "" || r.Verified() {
		t.Fatalf("got %+v", r)
	}
}

// The helper identifies descriptor 3 only if it is exactly the parent's
// file. (Without one, the Go runtime's own cgroup file can sit there.)
func TestCheckInput_OnlyTheParentsFile(t *testing.T) {
	dir := t.TempDir()
	write := func(name string, b []byte) *os.File {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, b, 0o600); err != nil {
			t.Fatal(err)
		}
		f, err := os.Open(p)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { f.Close() })
		return f
	}
	ident := func(f *os.File) formatid.InputIdentity {
		fi, err := f.Stat()
		if err != nil {
			t.Fatal(err)
		}
		st := fi.Sys().(*syscall.Stat_t)
		return formatid.InputIdentity{Dev: uint64(st.Dev), Ino: st.Ino, Size: fi.Size()}
	}
	a, b := write("a", []byte("aaaa")), write("b", []byte("bbbb"))
	if err := helper.CheckInput(a, ident(a)); err != nil {
		t.Fatalf("own file refused: %v", err)
	}
	if err := helper.CheckInput(a, ident(b)); err == nil {
		t.Fatal("another file with the same size accepted")
	}
	wrong := ident(a)
	wrong.Size++
	if err := helper.CheckInput(a, wrong); err == nil {
		t.Fatal("wrong size accepted")
	}
	d, err := os.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if err := helper.CheckInput(d, ident(a)); err == nil {
		t.Fatal("a directory accepted")
	}
	// The same file, opened writable, is not the read-only input.
	for name, flag := range map[string]int{"read-write": os.O_RDWR, "write-only": os.O_WRONLY} {
		w, err := os.OpenFile(filepath.Join(dir, "a"), flag, 0)
		if err != nil {
			t.Fatal(err)
		}
		if err := helper.CheckInput(w, ident(a)); err == nil {
			t.Errorf("%s descriptor accepted", name)
		}
		w.Close()
	}
}

// The embedded signature is the reviewed artifact and its identifier is
// the manifest's.
func TestEmbeddedSignature(t *testing.T) {
	sf, err := helper.Load()
	if err != nil {
		t.Fatal(err)
	}
	m, err := signature.Load()
	if err != nil {
		t.Fatal(err)
	}
	if ids := sf.Identifiers(); len(ids) != 1 || ids[0][1] != m.IdentifierDetails {
		t.Fatalf("identifiers %q", ids)
	}
}
