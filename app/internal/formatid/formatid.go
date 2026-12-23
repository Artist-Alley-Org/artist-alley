// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// Package formatid identifies the format of stored bytes with a PRONOM
// identifier (#1594), through a separate helper process.
//
// The parser (siegfried) never runs in the calling process. Runner
// starts the aa-format-identify helper for each identification, hands it
// the bytes as one read-only file descriptor, bounds it in time, memory,
// CPU and output, and reads back one JSON response (protocol.go). The
// helper reports what siegfried found; this package decides what that
// means (Classify), and the caller trusts only its own decision: a
// helper that exits badly, overruns, times out or answers anything this
// package would not have answered itself yields failed, never a PUID.
//
// Outcomes. identified is the only outcome that carries a PUID, and it
// means exactly one distinct PRONOM format matched by byte signature,
// with no warning and no detector error. It is format evidence about the
// bytes; it does not prove the file is valid. ambiguous (more than one
// format), unknown (no format, a weak match, or empty input) and failed
// (too large, timeout, cancellation, resource limit, helper or protocol
// failure) never carry one. The declared media type, the filename and
// any remote claim are not inputs at all.
//
// This slice is the bounded adapter only. Storing results, preservation
// events, jobs, operator views and archival claims are later slices.
package formatid

import (
	"regexp"
	"sort"
	"strings"
)

// Outcomes.
const (
	Identified = "identified"
	Ambiguous  = "ambiguous"
	Unknown    = "unknown"
	Failed     = "failed"
)

// Reasons, a closed vocabulary.
const (
	ReasonUniqueByteMatch   = "unique_byte_match"
	ReasonNoMatch           = "no_match"
	ReasonEmptyInput        = "empty_input"
	ReasonWeakMatch         = "weak_match"
	ReasonMultipleMatches   = "multiple_matches"
	ReasonTooLarge          = "too_large"
	ReasonTimeout           = "timeout"
	ReasonCanceled          = "canceled"
	ReasonResourceLimit     = "resource_limit"
	ReasonDetectorError     = "detector_error"
	ReasonToolError         = "tool_error"
	ReasonProtocolError     = "protocol_error"
	ReasonOutputOverflow    = "output_overflow"
	ReasonInputError        = "input_error"
	ReasonHelperUnavailable = "helper_unavailable"
	ReasonUnsupported       = "unsupported_platform"
)

// The identifier this package was built for. A helper response that
// names anything else is a protocol error.
const (
	Tool        = "siegfried"
	ToolVersion = "1.11.9"
	// ExpectedFingerprint is signature.Fingerprint(): the SHA-256 of
	// signature/manifest.json (the semantic inputs). TestPins checks it.
	ExpectedFingerprint = "formatid-v1:658fbe86b7ec28c5e5cc423af717bd1839d911d0a7438ebba1bf33d7d9d39964"
	// ArtifactSHA256 and ArtifactSize describe the packaged
	// signature/formats.sig (packaging evidence, not the fingerprint).
	ArtifactSHA256 = "6f534d1c22e89b8f2ce4e8872126aceb3cd50aa0765aa595670541c4b77d7a21"
	ArtifactSize   = 205435
)

// unknownID is siegfried's identifier for no match.
const unknownID = "UNKNOWN"

var puidPattern = regexp.MustCompile(`^(x-)?fmt/[0-9]{1,6}$`)

// Match is one entry siegfried reported.
type Match struct {
	PUID    string `json:"puid"`
	Format  string `json:"format"`
	Version string `json:"version"`
	MIME    string `json:"mime"`
	Basis   string `json:"basis"`
	Warning string `json:"warning"`
}

// Decision is what Classify concluded from a set of matches.
type Decision struct {
	Outcome string
	Reason  string
	// Match is set only for identified.
	Match *Match
	// Candidates lists the distinct known matches of an ambiguous or
	// weak result, sorted by PUID. They are never a claim.
	Candidates []Match
}

// Classify is the one policy that turns siegfried's matches into an
// outcome. size is the input's size; detectorErr reports that siegfried
// returned an error other than empty input.
func Classify(matches []Match, size int64, detectorErr bool) Decision {
	if size == 0 {
		return Decision{Outcome: Unknown, Reason: ReasonEmptyInput}
	}
	if detectorErr {
		return Decision{Outcome: Failed, Reason: ReasonDetectorError}
	}
	seen := map[string]bool{}
	var known []Match
	for _, m := range matches {
		if m.PUID == unknownID || m.PUID == "" {
			continue
		}
		if !puidPattern.MatchString(m.PUID) {
			return Decision{Outcome: Failed, Reason: ReasonProtocolError}
		}
		if seen[m.PUID] {
			continue // the same format reported twice is still one format
		}
		seen[m.PUID] = true
		known = append(known, m)
	}
	sort.Slice(known, func(i, j int) bool { return known[i].PUID < known[j].PUID })
	switch {
	case len(known) == 0:
		return Decision{Outcome: Unknown, Reason: ReasonNoMatch}
	case len(known) > 1:
		return Decision{Outcome: Ambiguous, Reason: ReasonMultipleMatches, Candidates: known}
	}
	m := known[0]
	if !strings.HasPrefix(m.Basis, "byte match") || m.Warning != "" {
		return Decision{Outcome: Unknown, Reason: ReasonWeakMatch, Candidates: known}
	}
	return Decision{Outcome: Identified, Reason: ReasonUniqueByteMatch, Match: &m}
}
