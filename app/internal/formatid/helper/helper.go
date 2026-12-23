// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// Package helper is the aa-format-identify child process (#1594): the
// only code that links siegfried. It takes no configuration but its
// arguments, reads nothing but descriptor 3, writes one response to
// stdout, and starts nothing of the application: no config, no database,
// no network, no files written.
//
// Before it loads the signature it bounds itself (limits_linux.go):
// RLIMIT_CPU, RLIMIT_AS, RLIMIT_FSIZE 0 (it writes no files),
// RLIMIT_NOFILE and RLIMIT_CORE 0, and a Go memory limit. The signature
// is embedded (package signature), checked against its expected
// checksum, and loaded from memory, so there is no signature path to
// substitute and nothing is downloaded.
package helper

import (
	"bytes"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"runtime/debug"

	"github.com/richardlehane/siegfried"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/formatid"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/formatid/signature"
)

// applyLimits bounds the helper itself; tests may replace it.
var applyLimits = setLimits

// Main runs one identification and returns the exit code.
func Main(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("aa-format-identify", flag.ContinueOnError)
	fs.SetOutput(stderr)
	protocol := fs.Int("protocol", 0, "protocol version")
	maxBytes := fs.Int64("max-bytes", 0, "largest input identified")
	cpuSeconds := fs.Int("cpu-seconds", 0, "RLIMIT_CPU")
	memoryBytes := fs.Int64("memory-bytes", 0, "RLIMIT_AS")
	var want formatid.InputIdentity
	fs.Uint64Var(&want.Dev, "input-dev", 0, "input device")
	fs.Uint64Var(&want.Ino, "input-ino", 0, "input inode")
	fs.Int64Var(&want.Size, "input-size", -1, "input size")
	if err := fs.Parse(args); err != nil || fs.NArg() != 0 ||
		*protocol != formatid.ProtocolVersion || *maxBytes <= 0 || *cpuSeconds <= 0 || *memoryBytes <= 0 ||
		want.Ino == 0 || want.Size < 0 {
		return fail(stdout, formatid.ReasonToolError, 0)
	}
	if err := applyLimits(*cpuSeconds, *memoryBytes); err != nil {
		fmt.Fprintln(stderr, "limits:", err)
		return fail(stdout, formatid.ReasonResourceLimit, 0)
	}
	// The Go heap's soft limit, well inside the address-space limit.
	debug.SetMemoryLimit(*memoryBytes / 4)

	in := os.NewFile(formatid.InputFD, "input")
	if in == nil {
		return fail(stdout, formatid.ReasonInputError, 0)
	}
	if err := CheckInput(in, want); err != nil {
		// Not the parent's file: never identify it, and never close a
		// descriptor this process did not receive.
		fmt.Fprintln(stderr, "input:", err)
		return fail(stdout, formatid.ReasonInputError, 0)
	}
	defer in.Close()
	size := want.Size
	resp := formatid.Response{
		Protocol: formatid.ProtocolVersion, Tool: formatid.Tool, ToolVersion: formatid.ToolVersion,
		Fingerprint: signature.Fingerprint(), Size: size, Matches: []formatid.Match{},
	}
	if size > *maxBytes {
		resp.Outcome, resp.Reason = formatid.Failed, formatid.ReasonTooLarge
		// The parent checks the size before starting the helper, so a
		// helper that still finds the input too large is inconsistent
		// and the parent records it as tool_error.
		return failWith(stdout, resp)
	}

	sf, err := load()
	if err != nil {
		fmt.Fprintln(stderr, "signature:", err)
		return fail(stdout, formatid.ReasonToolError, size)
	}
	matches, detErr, err := identify(sf, in)
	if err != nil {
		fmt.Fprintln(stderr, "identify:", err)
		return fail(stdout, formatid.ReasonToolError, size)
	}
	d := formatid.Classify(matches, size, detErr)
	resp.Outcome, resp.Reason, resp.DetectorError, resp.Matches = d.Outcome, d.Reason, detErr, matches
	if err := formatid.Encode(stdout, resp); err != nil {
		return formatid.HelperFailureExit
	}
	return 0
}

// load verifies and loads the embedded signature.
func load() (*siegfried.Siegfried, error) {
	if signature.ArtifactSHA256() != formatid.ArtifactSHA256 {
		return nil, errors.New("embedded signature checksum differs from formatid.ArtifactSHA256")
	}
	if signature.Fingerprint() != formatid.ExpectedFingerprint {
		return nil, errors.New("embedded manifest differs from formatid.ExpectedFingerprint")
	}
	m, err := signature.Load()
	if err != nil {
		return nil, err
	}
	sf, err := siegfried.LoadReader(bytes.NewReader(signature.Artifact()))
	if err != nil {
		return nil, err
	}
	ids := sf.Identifiers()
	if len(ids) != 1 || ids[0][0] != "pronom" || ids[0][1] != m.IdentifierDetails {
		return nil, fmt.Errorf("signature identifiers %q differ from the manifest", ids)
	}
	return sf, nil
}

// identify runs siegfried on the input. A panic inside siegfried is a
// tool error (err), never a result.
func identify(sf *siegfried.Siegfried, in *os.File) (matches []formatid.Match, detectorErr bool, err error) {
	defer func() {
		if p := recover(); p != nil {
			matches, detectorErr, err = nil, false, fmt.Errorf("siegfried panicked: %v", p)
		}
	}()
	ids, idErr := sf.Identify(in, "", "")
	matches = []formatid.Match{}
	for _, id := range ids {
		m := formatid.Match{}
		for _, kv := range sf.Label(id) {
			switch kv[0] {
			case "id":
				m.PUID = kv[1]
			case "format":
				m.Format = kv[1]
			case "version":
				m.Version = kv[1]
			case "mime":
				m.MIME = kv[1]
			case "basis":
				m.Basis = kv[1]
			case "warning":
				m.Warning = kv[1]
			}
		}
		matches = append(matches, m)
	}
	return matches, idErr != nil && !errors.Is(idErr, siegfried.ErrEmpty), nil
}

func fail(stdout io.Writer, reason string, size int64) int {
	return failWith(stdout, formatid.Response{
		Protocol: formatid.ProtocolVersion, Tool: formatid.Tool, ToolVersion: formatid.ToolVersion,
		Fingerprint: signature.Fingerprint(), Size: size, Outcome: formatid.Failed, Reason: reason,
		Matches: []formatid.Match{},
	})
}

func failWith(stdout io.Writer, r formatid.Response) int {
	_ = formatid.Encode(stdout, r)
	return formatid.HelperFailureExit
}
