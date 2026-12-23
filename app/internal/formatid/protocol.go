// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

package formatid

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
)

// The helper protocol, version 1.
//
// The parent runs the helper with exactly these arguments and an empty
// environment:
//
//	aa-format-identify -protocol 1 -max-bytes N -cpu-seconds N -memory-bytes N
//	    -input-dev N -input-ino N -input-size N
//
// and gives it the input as file descriptor 3 (a read-only regular
// file), stdin /dev/null. The helper identifies descriptor 3 only if it
// is that exact file (device, inode and size): a descriptor number alone
// proves nothing (the Go runtime itself keeps a cgroup file open on the
// lowest free descriptor). The helper writes one Response as JSON on
// stdout and exits 0, or exits HelperFailureExit with a failed Response
// when it cannot run at all. Nothing else is read from it.
const (
	ProtocolVersion   = 1
	InputFD           = 3
	HelperFailureExit = 3
	// Response bounds, enforced by Decode.
	maxMatches     = 32
	maxFieldLength = 512
)

// Response is the helper's one answer.
type Response struct {
	Protocol      int     `json:"protocol"`
	Tool          string  `json:"tool"`
	ToolVersion   string  `json:"tool_version"`
	Fingerprint   string  `json:"fingerprint"`
	Size          int64   `json:"size"`
	Outcome       string  `json:"outcome"`
	Reason        string  `json:"reason"`
	DetectorError bool    `json:"detector_error"`
	Matches       []Match `json:"matches"`
}

// InputIdentity names the one file the helper may identify.
type InputIdentity struct {
	Dev, Ino uint64
	Size     int64
}

// HelperArgs builds the helper's argument list.
func HelperArgs(maxBytes int64, cpuSeconds int, memoryBytes int64, in InputIdentity) []string {
	return []string{
		"-protocol", strconv.Itoa(ProtocolVersion),
		"-max-bytes", strconv.FormatInt(maxBytes, 10),
		"-cpu-seconds", strconv.Itoa(cpuSeconds),
		"-memory-bytes", strconv.FormatInt(memoryBytes, 10),
		"-input-dev", strconv.FormatUint(in.Dev, 10),
		"-input-ino", strconv.FormatUint(in.Ino, 10),
		"-input-size", strconv.FormatInt(in.Size, 10),
	}
}

var errProtocol = errors.New("formatid: protocol")

// Decode parses exactly one Response: unknown fields, trailing data,
// too many matches and over-long fields are all refused.
func Decode(b []byte) (Response, error) {
	var r Response
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&r); err != nil {
		return Response{}, fmt.Errorf("%w: %v", errProtocol, err)
	}
	if _, err := dec.Token(); err != io.EOF {
		return Response{}, fmt.Errorf("%w: trailing data", errProtocol)
	}
	if len(r.Matches) > maxMatches {
		return Response{}, fmt.Errorf("%w: %d matches", errProtocol, len(r.Matches))
	}
	for _, s := range []string{r.Tool, r.ToolVersion, r.Fingerprint, r.Outcome, r.Reason} {
		if len(s) > maxFieldLength {
			return Response{}, fmt.Errorf("%w: field too long", errProtocol)
		}
	}
	for _, m := range r.Matches {
		for _, s := range []string{m.PUID, m.Format, m.Version, m.MIME, m.Basis, m.Warning} {
			if len(s) > maxFieldLength {
				return Response{}, fmt.Errorf("%w: match field too long", errProtocol)
			}
		}
	}
	return r, nil
}

// Encode writes one Response.
func Encode(w io.Writer, r Response) error {
	return json.NewEncoder(w).Encode(r)
}
