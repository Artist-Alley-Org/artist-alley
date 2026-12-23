// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

//go:build !linux

package formatid

import (
	"context"
	"io"
	"os"
	"time"
)

// Runner is Linux-only: the helper's bounds (process group, parent-death
// signal, RLIMIT_CPU and RLIMIT_AS) are Linux facilities. Elsewhere every
// identification is failed/unsupported_platform, so nothing is ever
// verified without them.
type Runner struct {
	HelperPath     string
	TempDir        string
	Timeout        time.Duration
	MaxBytes       int64
	CPUSeconds     int
	MemoryBytes    int64
	MaxOutputBytes int
}

// Result mirrors the Linux type.
type Result struct {
	Outcome, Reason                              string
	PUID, FormatName, FormatVersion, MIME, Basis string
	Candidates                                   []Match
	Tool, ToolVersion, Fingerprint               string
	Size                                         int64
	Elapsed                                      time.Duration
}

// Verified reports whether r is a verified identification.
func (r Result) Verified() bool { return r.Outcome == Identified && r.PUID != "" }

// NewRunner returns a Runner.
func NewRunner(helperPath string) *Runner { return &Runner{HelperPath: helperPath} }

// Identify is unsupported here. It closes r, which it owns, as on Linux.
func (rn *Runner) Identify(_ context.Context, r io.ReadCloser) Result {
	_ = r.Close()
	return Result{Outcome: Failed, Reason: ReasonUnsupported}
}

// IdentifyFile is unsupported here.
func (rn *Runner) IdentifyFile(context.Context, *os.File) Result {
	return Result{Outcome: Failed, Reason: ReasonUnsupported}
}
