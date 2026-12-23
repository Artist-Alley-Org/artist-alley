// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

//go:build linux

package formatid

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"syscall"
	"time"
)

// Runner bounds and runs the helper. The zero value is not usable; use
// NewRunner.
type Runner struct {
	// HelperPath is the helper executable's absolute path. In the
	// images: DefaultHelperPath.
	HelperPath string
	// TempDir is where Identify writes its private copy of a stream
	// ("" is os.TempDir()). Each call uses its own 0700 directory and
	// removes it.
	TempDir string
	// Timeout is the one wall-clock budget of a call: reading a stream
	// into the private copy and running the helper both spend it.
	Timeout time.Duration
	// MaxBytes is the largest input identified; larger is too_large and
	// the helper is not started.
	MaxBytes int64
	// CPUSeconds and MemoryBytes are the helper's own RLIMIT_CPU and
	// RLIMIT_AS (it sets them on itself before loading anything).
	// RLIMIT_AS bounds virtual address space, not resident memory: the
	// Go runtime alone reserves about 1.5 GiB of it (measured, rev866),
	// so MemoryBytes below that fails every run closed.
	CPUSeconds  int
	MemoryBytes int64
	// MaxOutputBytes bounds what is read from the helper's stdout.
	MaxOutputBytes int

	// env is the helper's whole environment: empty in production; tests
	// set it to re-execute the test binary as a helper.
	env []string
}

// Defaults. The next slice may tune them against real originals.
const (
	DefaultHelperPath     = "/usr/local/libexec/artist-alley/aa-format-identify"
	DefaultTimeout        = 2 * time.Minute
	DefaultMaxBytes       = int64(4) << 30
	DefaultCPUSeconds     = 60
	DefaultMemoryBytes    = int64(3) << 30
	DefaultMaxOutputBytes = 64 << 10
	maxStderrBytes        = 4 << 10
	waitDelay             = 2 * time.Second
)

// NewRunner returns a Runner with the defaults.
func NewRunner(helperPath string) *Runner {
	return &Runner{
		HelperPath: helperPath, Timeout: DefaultTimeout, MaxBytes: DefaultMaxBytes,
		CPUSeconds: DefaultCPUSeconds, MemoryBytes: DefaultMemoryBytes, MaxOutputBytes: DefaultMaxOutputBytes,
	}
}

// Result is one identification attempt. Every attempt has one, whatever
// happened; only Verified ones carry a PUID.
type Result struct {
	Outcome string
	Reason  string
	// Set only when Outcome is Identified.
	PUID          string
	FormatName    string
	FormatVersion string
	MIME          string
	Basis         string
	// Candidates of an ambiguous or weak result: never a claim.
	Candidates []Match
	// The identifier, when a helper response named it. Fingerprint is
	// the semantic key (ExpectedFingerprint) for re-identification.
	Tool        string
	ToolVersion string
	Fingerprint string
	Size        int64
	Elapsed     time.Duration
}

// Verified reports whether r is a verified identification.
func (r Result) Verified() bool { return r.Outcome == Identified && r.PUID != "" }

func failed(reason string, size int64) Result {
	return Result{Outcome: Failed, Reason: reason, Size: size}
}

// ended reports whether the call's budget is spent, and how: the
// caller's own cancellation is canceled, any deadline (the caller's or
// Timeout) is timeout.
func ended(parent, budget context.Context) (string, bool) {
	switch {
	case errors.Is(parent.Err(), context.Canceled):
		return ReasonCanceled, true
	case parent.Err() != nil, budget.Err() != nil:
		return ReasonTimeout, true
	}
	return "", false
}

// Identify identifies the bytes of r, which it owns.
//
// Ownership and lifetime: Identify always closes r before it returns,
// and closes it early when the budget ends (Timeout, or ctx), which is
// what interrupts a Read blocked on it. r must therefore be a stream
// whose Close makes a pending Read return (an *os.File pipe, a network
// connection or an HTTP body do); a reader that ignores Close is not a
// valid input. The read runs on the caller's goroutine, never on one of
// its own. At most MaxBytes+1 bytes are read into a private 0700
// directory, which is removed on every return. A budget that ends
// before or during the read returns canceled or timeout and never
// starts the helper; the same budget then bounds the helper.
func (rn *Runner) Identify(ctx context.Context, r io.ReadCloser) Result {
	start := time.Now()
	budget, cancel := context.WithTimeout(ctx, rn.Timeout)
	defer cancel()
	var once sync.Once
	closeInput := func() { once.Do(func() { _ = r.Close() }) }
	defer closeInput()
	res := rn.identifyStream(ctx, budget, r, closeInput)
	res.Elapsed = time.Since(start)
	return res
}

func (rn *Runner) identifyStream(ctx, budget context.Context, r io.Reader, closeInput func()) Result {
	if reason, done := ended(ctx, budget); done {
		return failed(reason, 0)
	}
	stop := context.AfterFunc(budget, closeInput)
	defer stop()

	dir, err := os.MkdirTemp(rn.TempDir, "aa-formatid-*")
	if err != nil {
		return failed(ReasonInputError, 0)
	}
	defer os.RemoveAll(dir)
	path := filepath.Join(dir, "input")
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return failed(ReasonInputError, 0)
	}
	n, err := io.Copy(f, io.LimitReader(r, rn.MaxBytes+1))
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	closeInput() // the stream is done with, whatever happened
	if reason, done := ended(ctx, budget); done {
		return failed(reason, n)
	}
	if n > rn.MaxBytes {
		return failed(ReasonTooLarge, n)
	}
	if err != nil {
		return failed(ReasonInputError, n)
	}
	in, err := os.Open(path) // read-only
	if err != nil {
		return failed(ReasonInputError, n)
	}
	defer in.Close()
	return rn.run(ctx, budget, in)
}

// IdentifyFile identifies an open file the caller owns and keeps: it is
// neither read nor closed here, and it must stay open (and unread) until
// this returns. It must be a regular file opened read-only; anything
// else is input_error and the helper is not started. The helper gets its
// own copy of the descriptor. Timeout bounds the whole call.
func (rn *Runner) IdentifyFile(ctx context.Context, f *os.File) Result {
	start := time.Now()
	budget, cancel := context.WithTimeout(ctx, rn.Timeout)
	defer cancel()
	res := rn.run(ctx, budget, f)
	res.Elapsed = time.Since(start)
	return res
}

// readOnly reports whether f's open file description is read-only.
func readOnly(f *os.File) bool {
	rc, err := f.SyscallConn()
	if err != nil {
		return false
	}
	ok := false
	if err := rc.Control(func(fd uintptr) {
		fl, _, errno := syscall.Syscall(syscall.SYS_FCNTL, fd, syscall.F_GETFL, 0)
		ok = errno == 0 && fl&syscall.O_ACCMODE == syscall.O_RDONLY
	}); err != nil {
		return false
	}
	return ok
}

// run checks the input and runs the helper within budget.
func (rn *Runner) run(ctx, budget context.Context, f *os.File) Result {
	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() || !readOnly(f) {
		return failed(ReasonInputError, 0)
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return failed(ReasonInputError, 0)
	}
	size := fi.Size()
	ident := InputIdentity{Dev: uint64(st.Dev), Ino: st.Ino, Size: size}
	if size > rn.MaxBytes {
		return failed(ReasonTooLarge, size)
	}
	if !filepath.IsAbs(rn.HelperPath) {
		return failed(ReasonHelperUnavailable, size)
	}
	if hi, err := os.Stat(rn.HelperPath); err != nil || !hi.Mode().IsRegular() {
		return failed(ReasonHelperUnavailable, size)
	}
	if reason, done := ended(ctx, budget); done {
		return failed(reason, size)
	}

	// The helper starts no processes of its own (it links no code that
	// does), so the one process to stop is the one started here. When
	// the budget ends, exec's default cancellation kills exactly that
	// started process (os.Process, not a pid number), Run waits for it
	// for at most WaitDelay, and Pdeathsig kills it if this process dies
	// first. Nothing is signalled after it has been reaped.
	cmd := exec.CommandContext(budget, rn.HelperPath, HelperArgs(rn.MaxBytes, rn.CPUSeconds, rn.MemoryBytes, ident)...)
	cmd.Env = append([]string{}, rn.env...)
	cmd.Dir = "/"
	cmd.Stdin = nil // /dev/null
	cmd.ExtraFiles = []*os.File{f}
	stdout := &capped{max: rn.MaxOutputBytes}
	cmd.Stdout = stdout
	cmd.Stderr = &capped{max: maxStderrBytes}
	cmd.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL}
	cmd.WaitDelay = waitDelay

	runErr := cmd.Run()

	if reason, done := ended(ctx, budget); done {
		return failed(reason, size)
	}
	if stdout.overflow {
		return failed(ReasonOutputOverflow, size)
	}
	if runErr != nil {
		var ee *exec.ExitError
		if !errors.As(runErr, &ee) {
			return failed(ReasonHelperUnavailable, size)
		}
		if ws, ok := ee.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
			switch ws.Signal() {
			case syscall.SIGXCPU, syscall.SIGKILL, syscall.SIGXFSZ:
				return failed(ReasonResourceLimit, size)
			}
			return failed(ReasonToolError, size)
		}
		if ee.ExitCode() == HelperFailureExit {
			// The helper says it could not run; it may say why, but a
			// failure is all it can ever be.
			if resp, err := Decode(stdout.buf); err == nil && resp.Outcome == Failed {
				switch resp.Reason {
				case ReasonResourceLimit, ReasonInputError, ReasonToolError:
					return failed(resp.Reason, size)
				}
			}
		}
		return failed(ReasonToolError, size)
	}
	return rn.decide(stdout.buf, size)
}

// decide accepts a clean exit's response only if this package would
// have answered exactly the same.
func (rn *Runner) decide(out []byte, size int64) Result {
	resp, err := Decode(out)
	if err != nil {
		return failed(ReasonProtocolError, size)
	}
	if resp.Protocol != ProtocolVersion || resp.Tool != Tool || resp.ToolVersion != ToolVersion ||
		resp.Fingerprint != ExpectedFingerprint || resp.Size != size {
		return failed(ReasonProtocolError, size)
	}
	res := Result{Tool: resp.Tool, ToolVersion: resp.ToolVersion, Fingerprint: resp.Fingerprint, Size: size}
	if resp.Outcome == Failed {
		// A clean exit may report a failure only as the detector's own.
		if resp.Reason == ReasonDetectorError && resp.DetectorError {
			res.Outcome, res.Reason = Failed, ReasonDetectorError
			return res
		}
		return failed(ReasonProtocolError, size)
	}
	d := Classify(resp.Matches, size, resp.DetectorError)
	if d.Outcome != resp.Outcome || d.Reason != resp.Reason {
		return failed(ReasonProtocolError, size)
	}
	res.Outcome, res.Reason, res.Candidates = d.Outcome, d.Reason, d.Candidates
	if d.Outcome == Identified {
		res.PUID, res.FormatName, res.FormatVersion, res.MIME, res.Basis =
			d.Match.PUID, d.Match.Format, d.Match.Version, d.Match.MIME, d.Match.Basis
	}
	return res
}

// capped keeps at most max bytes and notes an overflow.
type capped struct {
	max      int
	buf      []byte
	overflow bool
}

func (c *capped) Write(p []byte) (int, error) {
	if room := c.max - len(c.buf); len(p) > room {
		c.buf = append(c.buf, p[:max(room, 0)]...)
		c.overflow = true
		return len(p), nil
	}
	c.buf = append(c.buf, p...)
	return len(p), nil
}
