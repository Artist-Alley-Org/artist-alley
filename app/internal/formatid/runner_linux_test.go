// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

//go:build linux

package formatid

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The test binary doubles as a stub helper: the Runner re-executes it
// with AA_FORMATID_STUB set, and TestMain answers as the mode says,
// without siegfried. The real helper is tested in package helper.
func TestMain(m *testing.M) {
	if mode := os.Getenv("AA_FORMATID_STUB"); mode != "" {
		os.Exit(stub(mode))
	}
	os.Exit(m.Run())
}

func stub(mode string) int {
	if mark := os.Getenv("AA_FORMATID_STUB_MARK"); mark != "" {
		// Proof the helper was started: a later assertion that this
		// file is absent proves it was not.
		_ = os.WriteFile(mark, []byte("started"), 0o600)
	}
	in := os.NewFile(InputFD, "input")
	fi, err := in.Stat()
	if err != nil {
		return 9
	}
	r := Response{Protocol: ProtocolVersion, Tool: Tool, ToolVersion: ToolVersion, Fingerprint: ExpectedFingerprint,
		Size: fi.Size(), Outcome: Identified, Reason: ReasonUniqueByteMatch, Matches: []Match{byteMatch("fmt/11")}}
	out := func() { _ = json.NewEncoder(os.Stdout).Encode(r) }
	switch mode {
	case "ok":
		out()
	case "ambiguous":
		r.Outcome, r.Reason, r.Matches = Ambiguous, ReasonMultipleMatches, []Match{byteMatch("fmt/43"), byteMatch("fmt/41")}
		out()
	case "identified-exit1":
		out()
		return 1
	case "identified-exit3":
		out()
		return HelperFailureExit
	case "wrong-fingerprint":
		r.Fingerprint = "formatid-v1:" + strings.Repeat("0", 64)
		out()
	case "wrong-version":
		r.ToolVersion = "1.11.8"
		out()
	case "wrong-size":
		r.Size++
		out()
	case "overclaim": // claims identified for two formats
		r.Matches = []Match{byteMatch("fmt/43"), byteMatch("fmt/41")}
		out()
	case "weak-claimed-identified":
		r.Matches = []Match{{PUID: "fmt/11", Basis: "extension match png"}}
		out()
	case "clean-exit-failure":
		r.Outcome, r.Reason, r.Matches = Failed, ReasonTimeout, nil
		out()
	case "garbage":
		os.Stdout.WriteString("identified fmt/11\n")
	case "two-responses":
		out()
		out()
	case "flood":
		os.Stdout.Write(bytes.Repeat([]byte("x"), 1<<20))
	case "panic":
		panic("stub helper panic")
	case "sleep":
		time.Sleep(time.Hour)
	case "env":
		if len(os.Environ()) != 1 { // only AA_FORMATID_STUB itself
			return 7
		}
		out()
	default:
		return 8
	}
	return 0
}

func stubRunner(t *testing.T, mode string) *Runner {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	rn := NewRunner(exe)
	rn.TempDir = t.TempDir()
	rn.Timeout = 20 * time.Second
	rn.SetTestEnv([]string{"AA_FORMATID_STUB=" + mode})
	return rn
}

var input = []byte("\x89PNG\r\n\x1a\nstub input bytes")

func run(t *testing.T, mode string) Result {
	t.Helper()
	return stubRunner(t, mode).Identify(context.Background(), stream(input))
}

func TestRunner_ConsistentHelperAnswersAreAccepted(t *testing.T) {
	r := run(t, "ok")
	if !r.Verified() || r.PUID != "fmt/11" || r.Fingerprint != ExpectedFingerprint || r.Size != int64(len(input)) {
		t.Fatalf("got %+v", r)
	}
	r = run(t, "ambiguous")
	if r.Outcome != Ambiguous || r.PUID != "" || r.Verified() || len(r.Candidates) != 2 ||
		r.Candidates[0].PUID != "fmt/41" || r.Candidates[1].PUID != "fmt/43" {
		t.Fatalf("got %+v", r)
	}
}

// No failed or inconsistent helper can yield a verified result.
func TestRunner_FailedOrInconsistentHelperIsNeverVerified(t *testing.T) {
	for mode, reason := range map[string]string{
		"identified-exit1":        ReasonToolError,
		"identified-exit3":        ReasonToolError,
		"wrong-fingerprint":       ReasonProtocolError,
		"wrong-version":           ReasonProtocolError,
		"wrong-size":              ReasonProtocolError,
		"overclaim":               ReasonProtocolError,
		"weak-claimed-identified": ReasonProtocolError,
		"clean-exit-failure":      ReasonProtocolError,
		"garbage":                 ReasonProtocolError,
		"two-responses":           ReasonProtocolError,
		"flood":                   ReasonOutputOverflow,
		"panic":                   ReasonToolError,
	} {
		t.Run(mode, func(t *testing.T) {
			r := run(t, mode)
			if r.Outcome != Failed || r.Reason != reason || r.PUID != "" || r.Verified() {
				t.Fatalf("got %s/%s puid=%q, want failed/%s", r.Outcome, r.Reason, r.PUID, reason)
			}
		})
	}
}

func TestRunner_HelperGetsAnEmptyEnvironment(t *testing.T) {
	if r := run(t, "env"); !r.Verified() {
		t.Fatalf("got %+v", r)
	}
}

func TestRunner_TimeoutKillsTheHelper(t *testing.T) {
	rn := stubRunner(t, "sleep")
	rn.Timeout = 300 * time.Millisecond
	start := time.Now()
	r := rn.Identify(context.Background(), stream(input))
	if r.Outcome != Failed || r.Reason != ReasonTimeout || r.Verified() {
		t.Fatalf("got %+v", r)
	}
	if el := time.Since(start); el > 10*time.Second {
		t.Fatalf("took %s", el)
	}
}

func TestRunner_CancellationStopsTheHelper(t *testing.T) {
	rn := stubRunner(t, "sleep")
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(200*time.Millisecond, cancel)
	r := rn.Identify(ctx, stream(input))
	if r.Outcome != Failed || r.Reason != ReasonCanceled || r.Verified() {
		t.Fatalf("got %+v", r)
	}
}

func TestRunner_SizeCapRefusesBeforeStartingTheHelper(t *testing.T) {
	rn := stubRunner(t, "sleep") // would time out if it were started
	rn.MaxBytes = int64(len(input)) - 1
	rn.Timeout = time.Hour
	r := rn.Identify(context.Background(), stream(input))
	if r.Outcome != Failed || r.Reason != ReasonTooLarge || r.Size != rn.MaxBytes+1 {
		t.Fatalf("got %+v", r)
	}
	f, err := os.Open(writeFile(t, input))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	r = rn.IdentifyFile(context.Background(), f)
	if r.Outcome != Failed || r.Reason != ReasonTooLarge || r.Size != int64(len(input)) {
		t.Fatalf("file: got %+v", r)
	}
}

func TestRunner_MissingOrRelativeHelperIsUnavailable(t *testing.T) {
	for _, p := range []string{"aa-format-identify", filepath.Join(t.TempDir(), "absent")} {
		rn := NewRunner(p)
		rn.TempDir = t.TempDir()
		r := rn.Identify(context.Background(), stream(input))
		if r.Outcome != Failed || r.Reason != ReasonHelperUnavailable {
			t.Fatalf("%s: got %+v", p, r)
		}
	}
}

func TestRunner_PrivateCopyIsRemoved(t *testing.T) {
	rn := stubRunner(t, "ok")
	if r := rn.Identify(context.Background(), stream(input)); !r.Verified() {
		t.Fatalf("got %+v", r)
	}
	left, err := os.ReadDir(rn.TempDir)
	if err != nil || len(left) != 0 {
		t.Fatalf("temp dir holds %v (%v)", left, err)
	}
}

func writeFile(t *testing.T, b []byte) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "in")
	if err := os.WriteFile(p, b, 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// stream wraps bytes as the owned stream Identify takes.
func stream(b []byte) *trackedStream { return &trackedStream{Reader: bytes.NewReader(b)} }

type trackedStream struct {
	*bytes.Reader
	closed bool
}

func (s *trackedStream) Close() error { s.closed = true; return nil }

// markedRunner is a stub runner whose helper leaves a marker file when
// it starts.
func markedRunner(t *testing.T, mode string) (*Runner, string) {
	t.Helper()
	rn := stubRunner(t, mode)
	mark := filepath.Join(t.TempDir(), "started")
	rn.SetTestEnv([]string{"AA_FORMATID_STUB=" + mode, "AA_FORMATID_STUB_MARK=" + mark})
	return rn, mark
}

func wantNotStarted(t *testing.T, mark string) {
	t.Helper()
	if _, err := os.Stat(mark); !os.IsNotExist(err) {
		t.Fatalf("the helper was started (%v)", err)
	}
}

func wantNoTemp(t *testing.T, rn *Runner) {
	t.Helper()
	if left, err := os.ReadDir(rn.TempDir); err != nil || len(left) != 0 {
		t.Fatalf("temp dir holds %v (%v)", left, err)
	}
}

func TestIdentify_ClosesTheStreamItOwns(t *testing.T) {
	s := stream(input)
	if r := stubRunner(t, "ok").Identify(context.Background(), s); !r.Verified() {
		t.Fatalf("got %+v", r)
	}
	if !s.closed {
		t.Fatal("stream left open")
	}
}

func TestIdentify_PreCanceledStreamStartsNothing(t *testing.T) {
	rn, mark := markedRunner(t, "ok")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	s := stream(input)
	r := rn.Identify(ctx, s)
	if r.Outcome != Failed || r.Reason != ReasonCanceled || r.Verified() || !s.closed {
		t.Fatalf("got %+v closed=%v", r, s.closed)
	}
	wantNotStarted(t, mark)
	wantNoTemp(t, rn)
}

// A Read blocked on a pipe that never ends is interrupted when the
// budget ends: by the caller's cancellation, or by Timeout.
func TestIdentify_BlockedStreamIsInterrupted(t *testing.T) {
	for _, c := range []struct {
		name   string
		reason string
	}{{"canceled", ReasonCanceled}, {"timeout", ReasonTimeout}} {
		t.Run(c.name, func(t *testing.T) {
			rn, mark := markedRunner(t, "ok")
			pr, pw, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			defer pw.Close()
			if _, err := pw.Write(input[:8]); err != nil { // some bytes, then nothing
				t.Fatal(err)
			}
			ctx := context.Background()
			if c.reason == ReasonCanceled {
				var cancel context.CancelFunc
				ctx, cancel = context.WithCancel(ctx)
				time.AfterFunc(200*time.Millisecond, cancel)
				defer cancel()
			} else {
				rn.Timeout = 200 * time.Millisecond
			}
			start := time.Now()
			r := rn.Identify(ctx, pr)
			if el := time.Since(start); el > 5*time.Second {
				t.Fatalf("took %s", el)
			}
			if r.Outcome != Failed || r.Reason != c.reason || r.Verified() {
				t.Fatalf("got %+v", r)
			}
			if _, err := pr.Read(make([]byte, 1)); !errors.Is(err, os.ErrClosed) {
				t.Fatalf("stream not closed: %v", err)
			}
			wantNotStarted(t, mark)
			wantNoTemp(t, rn)
		})
	}
}

// One budget covers the read and the helper: time spent reading is not
// given back to the helper.
func TestIdentify_OneBudgetForReadAndHelper(t *testing.T) {
	rn := stubRunner(t, "sleep")
	rn.Timeout = 600 * time.Millisecond
	pr, pw, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		time.Sleep(400 * time.Millisecond) // a slow stream, then EOF
		pw.Write(input)
		pw.Close()
	}()
	start := time.Now()
	r := rn.Identify(context.Background(), pr)
	if r.Outcome != Failed || r.Reason != ReasonTimeout || r.Verified() {
		t.Fatalf("got %+v", r)
	}
	if el := time.Since(start); el > rn.Timeout+waitDelay+2*time.Second {
		t.Fatalf("took %s", el)
	}
}

// A direct file must be read-only; a writable descriptor is refused
// before the helper starts, and the caller's file stays open.
func TestIdentifyFile_RequiresAReadOnlyDescriptor(t *testing.T) {
	p := writeFile(t, input)
	for name, flag := range map[string]int{"read-write": os.O_RDWR, "write-only": os.O_WRONLY} {
		t.Run(name, func(t *testing.T) {
			rn, mark := markedRunner(t, "ok")
			f, err := os.OpenFile(p, flag, 0)
			if err != nil {
				t.Fatal(err)
			}
			defer f.Close()
			r := rn.IdentifyFile(context.Background(), f)
			if r.Outcome != Failed || r.Reason != ReasonInputError || r.Verified() {
				t.Fatalf("got %+v", r)
			}
			wantNotStarted(t, mark)
			if _, err := f.Stat(); err != nil {
				t.Fatalf("caller's file closed: %v", err)
			}
		})
	}
	rn := stubRunner(t, "ok")
	f, err := os.Open(p)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if r := rn.IdentifyFile(context.Background(), f); !r.Verified() {
		t.Fatalf("read-only file: got %+v", r)
	}
	if _, err := f.Stat(); err != nil {
		t.Fatalf("caller's file closed: %v", err)
	}
}
