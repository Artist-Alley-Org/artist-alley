// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

package preview

// Source frame cadence evidence (#729, ADR 0076).
//
// # What this answers
//
// Whether the ORIGINAL upload presents its frames on one constant grid,
// and if so at exactly which rational rate. ADR 0076 makes frame
// addressing conditional on that: an asset whose rate is unknown or
// variable degrades to a single-frame model, because a guessed rate
// silently misplaces every frame-scoped mark. This file produces the
// evidence; nothing here decides what the viewer does with it.
//
// # Why not Probe.FPS
//
// Probe.FPS is avg_frame_rate, else r_frame_rate: container header
// values, used to size the encode ladder, the GIF and the poster. They
// cannot certify a constant cadence. A source presenting frames at PTS
// 0, 40, 120, 140, 160, 200, 240, 280 ms reports BOTH rates as 50/1, and
// a 25 fps source missing one frame keeps r_frame_rate at 25/1. So the
// only acceptable evidence is the presentation timestamp of every frame,
// read from the decoder, checked against a grid over the WHOLE stream.
// Probe.FPS is left exactly as it was for its existing consumers.
//
// # Scope
//
// Only the full preview.video job runs this, once, on the source it has
// already staged and probed. Not the shared probeMedia, not the cheap
// poster job, not a request path, not a backfill. The evidence is about
// the original source only: an HLS rendition is re-encoded and is NOT
// thereby constant because its source was. The result rides the job's
// own typed result as an advisory, separately named field.
//
// # How the grid check works
//
// Timestamps are integer ticks of the stream's time_base. For a
// candidate rate R the frame period is P = 1/(R*time_base) ticks, an
// exact rational. Frame i of a constant stream sits at o + i*P for one
// offset o, up to the muxer rounding each timestamp to a whole tick. So
// the residuals ts_i - i*P = o + e_i, with every rounding error e_i in
// one half-open tick, must span STRICTLY less than one tick (exactly
// zero when P is a whole number of ticks, since the residuals are then
// integers). That is a GLOBAL test: every presented frame, in order,
// against one grid, with no tolerance beyond timestamp quantization. A
// missing frame shifts every later residual by P >= 1 tick, a slow drift
// grows without bound, and both leave the window. P below one tick would
// put two frames on one tick, which the reader already rejects.
//
// Candidates are r_frame_rate, avg_frame_rate, and the observed interval
// when every interval is the same whole number of ticks. A header rate is
// only ever a hypothesis to test; it never certifies anything on its own.
// Every candidate is tested, and a rate is certified only when exactly
// one distinct candidate fits. Short coarse data can fit two: PTS
// 0,33,67,100 at 1/1000 fit both 30000/1001 (spread 19/30 tick) and 30/1
// (spread 2/3). Picking one would be choosing a rate by list order, so
// that is unknown, ambiguous_rate.
//
// # What never proves constant
//
// Not every non-fit is a proven variation. Rounded to whole ticks, one
// grid yields intervals of floor(P) and ceil(P) only, so two intervals
// two or more ticks apart prove variation whatever the rate. Intervals
// one tick apart that miss every candidate grid are unknown, not
// variable: PTS 0,1,3,4,5 at time_base 1/25 miss the declared 25/1, yet
// a 20 fps grid rounded to 1/25 ticks produces exactly those values.
//
// A missing or non-increasing timestamp, fewer than three frames, a
// frame count that disagrees with the container's, a decoder error, a
// non-zero exit, a timeout, a cancellation, or any budget being hit.
// No prefix proves an entire stream. A prefix CAN prove variation: two
// intervals two or more ticks apart cannot both come from one rounded
// grid, so the scan stops there and reports variable.

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"math/big"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/storage"
)

// Source cadence statuses.
const (
	CadenceConstant = "constant"
	CadenceVariable = "variable"
	CadenceUnknown  = "unknown"
)

// CadenceProvenance names how the evidence was produced: ffprobe's
// best_effort_timestamp for every decoded frame of the staged original,
// checked against one grid.
const CadenceProvenance = "source_frame_pts"

// Reasons. A constant result carries none.
const (
	cadenceReasonVariation      = "interval_variation"
	cadenceReasonNoVideoStream  = "no_video_stream"
	cadenceReasonTooFewFrames   = "too_few_frames"
	cadenceReasonMissingPTS     = "missing_timestamp"
	cadenceReasonNonIncreasing  = "non_increasing_timestamp"
	cadenceReasonCountMismatch  = "frame_count_mismatch"
	cadenceReasonNoTimeBase     = "no_time_base"
	cadenceReasonNoNominalRate  = "no_plausible_rate"
	cadenceReasonCoarseTimeBase = "time_base_too_coarse"
	cadenceReasonNoGridFit      = "no_grid_fit"
	cadenceReasonAmbiguousRate  = "ambiguous_rate"
	cadenceReasonMalformed      = "malformed_output"
	cadenceReasonFrameBudget    = "frame_budget"
	cadenceReasonOutputBudget   = "output_budget"
	cadenceReasonTimeout        = "timeout"
	cadenceReasonCancelled      = "cancelled"
	cadenceReasonProbeFailed    = "probe_failed"
	cadenceReasonDecodeErrors   = "decode_errors"
)

// SourceCadence is the advisory frame-cadence evidence for a video's
// original source. Compact and additive: it rides VideoResult as an
// optional field, so older results simply lack it.
type SourceCadence struct {
	Status     string `json:"status"`
	Reason     string `json:"reason,omitempty"`
	Provenance string `json:"provenance"`
	// FrameRate is the exact reduced rational ("30000/1001"). Set only
	// when Status is constant.
	FrameRate string `json:"frame_rate,omitempty"`
	// Frames is how many presented frames the scan observed: the whole
	// stream for constant, the frames read before the verdict otherwise.
	Frames   int    `json:"frames,omitempty"`
	TimeBase string `json:"time_base,omitempty"`

	// firstPTS is the first presented frame's timestamp, in TimeBase
	// ticks, as the decoder reported it. Set only on a constant result
	// from a complete scan; nil otherwise. Not part of the job result:
	// it exists for the review-timing sidecar (reviewTimingFor).
	firstPTS *int64
}

// cadenceLimits bounds one scan. Every bound ends the scan as unknown,
// except a proven variation, which ends it early as variable.
type cadenceLimits struct {
	// Timeout caps the whole ffprobe run. Decoding is the cost: a short
	// clip finishes in well under a second, a 10-minute 1080p30 source
	// (18,000 frames) in tens of seconds on one worker. Two minutes keeps
	// the scan small next to the HLS encode in the same job (capped at
	// MaxJobDuration, 2 h), and a longer or heavier source simply stays
	// unknown rather than holding the worker.
	Timeout time.Duration
	// MaxFrames caps the timestamps held in memory: 8 bytes each, so the
	// default is under 2 MiB. 216,000 is two hours at 30 fps.
	MaxFrames int
	// MaxOutputBytes caps everything read from ffprobe's stdout.
	MaxOutputBytes int64
	// MaxLineBytes caps one record. A frame record is ~35 bytes and the
	// stream record ~110.
	MaxLineBytes int
	// MaxStderrBytes caps the captured diagnostics (only presence is used).
	MaxStderrBytes int
}

var defaultCadenceLimits = cadenceLimits{
	Timeout:        2 * time.Minute,
	MaxFrames:      216_000,
	MaxOutputBytes: 16 << 20,
	MaxLineBytes:   4 << 10,
	MaxStderrBytes: 4 << 10,
}

// cadenceArgs is the one ffprobe invocation. `V:0` is the first video
// stream that is NOT an attached picture (cover art, thumbnail), which is
// the stream that plays. Only the named entries are printed, so side
// data and tags never reach the parser.
func cadenceArgs(path string) []string {
	return []string{
		"-v", "error",
		"-select_streams", "V:0",
		"-show_entries", "frame=best_effort_timestamp:stream=avg_frame_rate,r_frame_rate,time_base,nb_frames",
		"-of", "compact=p=1:nk=0",
		path,
	}
}

// scanSourceCadence runs the bounded scan against a staged source. It
// never returns an error: every failure is an unknown result with its
// reason, so the preview job it rides on is unaffected.
//
// The scan's deadline is lim.Timeout or the caller's own deadline,
// whichever is sooner, so it can only spend the time the job has left.
func scanSourceCadence(ctx context.Context, ffprobeBin, path string, lim cadenceLimits) SourceCadence {
	if err := ctx.Err(); err != nil {
		// Nothing left to spend: never start the probe.
		return cadenceUnknown(ctxReason(err), 0, "")
	}
	scanCtx, cancel := context.WithTimeout(ctx, lim.Timeout)
	defer cancel()

	cmd := exec.CommandContext(scanCtx, ffprobeBin, cadenceArgs(path)...)
	stderr := &cappedBuffer{max: lim.MaxStderrBytes}
	cmd.Stderr = stderr
	// If something keeps the pipe open after the kill, Wait still returns.
	cmd.WaitDelay = 2 * time.Second
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return cadenceUnknown(cadenceReasonProbeFailed, 0, "")
	}
	if err := cmd.Start(); err != nil {
		return cadenceUnknown(cadenceReasonProbeFailed, 0, "")
	}
	// The deadline must also free the reader, which runs before Wait:
	// killing ffprobe does not end the read while anything it spawned
	// still holds the write end of stdout, and Wait's WaitDelay cannot
	// help a reader Wait has not been reached for. Closing our end on
	// cancellation makes the blocked Read return at once. Stopped (and
	// so never fired) once the scan is done; Wait closes it otherwise.
	stopClose := context.AfterFunc(scanCtx, func() { _ = stdout.Close() })
	defer stopClose()

	scan := readCadence(stdout, lim)
	if scan.stopped != "" {
		// Stopped before EOF (variation proven, budget, bad record): the
		// process may still be decoding. Kill it before reaping.
		cancel()
	}
	waitErr := cmd.Wait()

	// Checked first: a killed process ends its output early, and what was
	// read before the kill proves nothing about the rest.
	if err := ctx.Err(); err != nil {
		return cadenceUnknown(ctxReason(err), len(scan.pts), scan.stream["time_base"])
	}
	if errors.Is(scanCtx.Err(), context.DeadlineExceeded) {
		return cadenceUnknown(cadenceReasonTimeout, len(scan.pts), scan.stream["time_base"])
	}
	if scan.stopped != "" {
		// A decoder that complained may have dropped frames, and a dropped
		// frame looks exactly like a variation.
		if scan.stopped == cadenceReasonVariation && stderr.Len() > 0 {
			return cadenceUnknown(cadenceReasonDecodeErrors, len(scan.pts), scan.stream["time_base"])
		}
		if scan.stopped == cadenceReasonVariation {
			return SourceCadence{
				Status: CadenceVariable, Reason: cadenceReasonVariation, Provenance: CadenceProvenance,
				Frames: len(scan.pts), TimeBase: scan.stream["time_base"],
			}
		}
		return cadenceUnknown(scan.stopped, len(scan.pts), scan.stream["time_base"])
	}
	if waitErr != nil {
		return cadenceUnknown(cadenceReasonProbeFailed, len(scan.pts), scan.stream["time_base"])
	}
	if stderr.Len() > 0 {
		return cadenceUnknown(cadenceReasonDecodeErrors, len(scan.pts), scan.stream["time_base"])
	}
	return classifyCadence(scan.stream, scan.pts)
}

// ctxReason names why the caller's context ended: its deadline (the job
// running out of time) is a timeout, anything else a cancellation.
func ctxReason(err error) string {
	if errors.Is(err, context.DeadlineExceeded) {
		return cadenceReasonTimeout
	}
	return cadenceReasonCancelled
}

func cadenceUnknown(reason string, frames int, timeBase string) SourceCadence {
	return SourceCadence{
		Status: CadenceUnknown, Reason: reason, Provenance: CadenceProvenance,
		Frames: frames, TimeBase: timeBase,
	}
}

// cadenceScan is what one pass over ffprobe's output produced.
type cadenceScan struct {
	pts    []int64
	stream map[string]string // nil when no stream record was seen
	// stopped is set when reading ended before EOF, with the reason.
	stopped string
}

var (
	errCadenceOutputBudget = errors.New("cadence: output budget exceeded")
	errCadencePartial      = errors.New("cadence: unterminated final record")
)

// splitWholeLines is bufio.ScanLines without its final-token rule: a
// record counts only once its newline arrives. ffprobe ends a clean run
// with one, so a trailing fragment means the output was cut (a kill or
// the byte budget), and a cut timestamp ("51" of "512") must never be
// read as a value.
func splitWholeLines(data []byte, atEOF bool) (int, []byte, error) {
	if i := bytes.IndexByte(data, '\n'); i >= 0 {
		return i + 1, data[:i], nil
	}
	if atEOF && len(data) > 0 {
		return 0, nil, errCadencePartial
	}
	return 0, nil, nil
}

// budgetReader fails once more than max bytes have been read.
type budgetReader struct {
	r    io.Reader
	left int64
}

func (b *budgetReader) Read(p []byte) (int, error) {
	if b.left < 0 {
		return 0, errCadenceOutputBudget
	}
	if int64(len(p)) > b.left+1 {
		p = p[:b.left+1]
	}
	n, err := b.r.Read(p)
	b.left -= int64(n)
	if b.left < 0 {
		return n, errCadenceOutputBudget
	}
	return n, err
}

// readCadence consumes ffprobe's compact output record by record. It
// keeps only the timestamps and the one stream record, and stops early
// on anything that settles the verdict or breaks a bound.
func readCadence(r io.Reader, lim cadenceLimits) cadenceScan {
	var s cadenceScan
	sc := bufio.NewScanner(&budgetReader{r: r, left: lim.MaxOutputBytes})
	// The token cap is the larger of the max and the initial capacity, so
	// the initial buffer must not exceed the line bound.
	sc.Buffer(make([]byte, 0, min(512, lim.MaxLineBytes)), lim.MaxLineBytes)
	sc.Split(splitWholeLines)
	var minIv, maxIv int64 = -1, -1
	for sc.Scan() {
		line := sc.Bytes()
		switch {
		case bytes.HasPrefix(line, []byte("frame|")):
			v, ok := recordField(line, "best_effort_timestamp")
			if !ok || v == "N/A" {
				s.stopped = cadenceReasonMissingPTS
				return s
			}
			ts, err := strconv.ParseInt(v, 10, 64)
			if err != nil {
				s.stopped = cadenceReasonMalformed
				return s
			}
			if n := len(s.pts); n > 0 {
				iv := ts - s.pts[n-1]
				if iv <= 0 {
					s.stopped = cadenceReasonNonIncreasing
					return s
				}
				if minIv < 0 || iv < minIv {
					minIv = iv
				}
				if iv > maxIv {
					maxIv = iv
				}
			}
			if len(s.pts) >= lim.MaxFrames {
				s.stopped = cadenceReasonFrameBudget
				return s
			}
			s.pts = append(s.pts, ts)
			// Two whole-tick intervals two or more ticks apart cannot come
			// from one grid rounded to the tick, whatever its rate.
			if maxIv-minIv >= 2 && minIv > 0 {
				s.stopped = cadenceReasonVariation
				return s
			}
		case bytes.HasPrefix(line, []byte("stream|")):
			if s.stream != nil {
				// `V:0` selects one stream; a second record is not ours to guess at.
				s.stopped = cadenceReasonMalformed
				return s
			}
			s.stream = map[string]string{}
			for _, kv := range strings.Split(string(line[len("stream|"):]), "|") {
				if k, v, ok := strings.Cut(kv, "="); ok {
					s.stream[k] = v
				}
			}
		}
	}
	switch err := sc.Err(); {
	case err == nil:
	case errors.Is(err, errCadenceOutputBudget):
		s.stopped = cadenceReasonOutputBudget
	case errors.Is(err, bufio.ErrTooLong), errors.Is(err, errCadencePartial):
		s.stopped = cadenceReasonMalformed
	default:
		s.stopped = cadenceReasonProbeFailed
	}
	return s
}

// recordField returns key's value from one compact record.
func recordField(line []byte, key string) (string, bool) {
	for _, kv := range strings.Split(string(line), "|") {
		if k, v, ok := strings.Cut(kv, "="); ok && k == key {
			return v, true
		}
	}
	return "", false
}

// Plausible presentation rates for a candidate. Anything outside is a
// header artifact (90000/1, 0/0, 1/0), never a cadence to certify.
var (
	minPlausibleRate = big.NewRat(1, 3600)
	maxPlausibleRate = big.NewRat(1000, 1)
)

// classifyCadence judges a COMPLETE scan: every presented frame of the
// stream, read to EOF with a clean exit.
func classifyCadence(stream map[string]string, pts []int64) SourceCadence {
	if stream == nil {
		if len(pts) == 0 {
			return cadenceUnknown(cadenceReasonNoVideoStream, 0, "")
		}
		return cadenceUnknown(cadenceReasonMalformed, len(pts), "")
	}
	tbStr := stream["time_base"]
	out := func(status, reason string) SourceCadence {
		return SourceCadence{Status: status, Reason: reason, Provenance: CadenceProvenance, Frames: len(pts), TimeBase: tbStr}
	}
	if len(pts) < 3 {
		return out(CadenceUnknown, cadenceReasonTooFewFrames)
	}
	if n, err := strconv.Atoi(stream["nb_frames"]); err == nil && n != len(pts) {
		return out(CadenceUnknown, cadenceReasonCountMismatch)
	}
	tb, ok := parseRat(tbStr)
	if !ok {
		return out(CadenceUnknown, cadenceReasonNoTimeBase)
	}

	// Interval spread, and the uniform interval when there is one.
	minIv, maxIv := pts[1]-pts[0], pts[1]-pts[0]
	for i := 1; i < len(pts); i++ {
		iv := pts[i] - pts[i-1]
		if iv <= 0 {
			return out(CadenceUnknown, cadenceReasonNonIncreasing)
		}
		if iv < minIv {
			minIv = iv
		}
		if iv > maxIv {
			maxIv = iv
		}
	}

	var candidates []*big.Rat
	seen := map[string]bool{}
	add := func(r *big.Rat) {
		if r == nil || r.Cmp(minPlausibleRate) < 0 || r.Cmp(maxPlausibleRate) > 0 || seen[r.RatString()] {
			return
		}
		seen[r.RatString()] = true
		candidates = append(candidates, r)
	}
	if r, ok := parseRat(stream["r_frame_rate"]); ok {
		add(r)
	}
	if r, ok := parseRat(stream["avg_frame_rate"]); ok {
		add(r)
	}
	if minIv == maxIv {
		// Every interval is the same k ticks: the rate is 1/(k*tb), exactly.
		period := new(big.Rat).Mul(big.NewRat(minIv, 1), tb)
		add(new(big.Rat).Inv(period))
	}

	coarse := false
	var fits []*big.Rat
	for _, rate := range candidates {
		// P = 1 / (rate * tb), in ticks.
		period := new(big.Rat).Inv(new(big.Rat).Mul(rate, tb))
		if period.Cmp(big.NewRat(1, 1)) < 0 {
			coarse = true
			continue
		}
		if fitsGrid(pts, period) {
			fits = append(fits, rate)
		}
	}
	switch len(fits) {
	case 1:
		c := out(CadenceConstant, "")
		c.FrameRate = fits[0].RatString()
		if !strings.Contains(c.FrameRate, "/") {
			c.FrameRate += "/1"
		}
		first := pts[0]
		c.firstPTS = &first
		return c
	case 0:
	default:
		// Candidates are distinct, so two fits are two different rates the
		// data cannot tell apart.
		return out(CadenceUnknown, cadenceReasonAmbiguousRate)
	}
	switch {
	case maxIv-minIv >= 2:
		return out(CadenceVariable, cadenceReasonVariation)
	case len(candidates) == 0:
		return out(CadenceUnknown, cadenceReasonNoNominalRate)
	case coarse:
		return out(CadenceUnknown, cadenceReasonCoarseTimeBase)
	default:
		return out(CadenceUnknown, cadenceReasonNoGridFit)
	}
}

// fitsGrid reports whether every pts[i] is o + i*period for a single
// offset o, up to rounding to whole ticks: max(r) - min(r) < 1 over the
// residuals r_i = pts[i] - i*period.
func fitsGrid(pts []int64, period *big.Rat) bool {
	var lo, hi *big.Rat
	r := new(big.Rat)
	step := new(big.Rat)
	for i, ts := range pts {
		step.Mul(period, big.NewRat(int64(i), 1))
		r.Sub(big.NewRat(ts, 1), step)
		if lo == nil {
			lo, hi = new(big.Rat).Set(r), new(big.Rat).Set(r)
			continue
		}
		if r.Cmp(lo) < 0 {
			lo.Set(r)
		}
		if r.Cmp(hi) > 0 {
			hi.Set(r)
		}
		if new(big.Rat).Sub(hi, lo).Cmp(big.NewRat(1, 1)) >= 0 {
			return false
		}
	}
	return true
}

// parseRat reads "num/den" with both parts positive integers.
func parseRat(s string) (*big.Rat, bool) {
	num, den, ok := strings.Cut(s, "/")
	if !ok {
		return nil, false
	}
	n, err1 := strconv.ParseInt(num, 10, 64)
	d, err2 := strconv.ParseInt(den, 10, 64)
	if err1 != nil || err2 != nil || n <= 0 || d <= 0 {
		return nil, false
	}
	return big.NewRat(n, d), true
}

// cappedBuffer keeps at most max bytes and reports whether anything was
// written at all. Writes never fail, so ffprobe never blocks on stderr.
type cappedBuffer struct {
	max     int
	buf     []byte
	written int
}

func (c *cappedBuffer) Write(p []byte) (int, error) {
	c.written += len(p)
	if room := c.max - len(c.buf); room > 0 {
		if len(p) < room {
			room = len(p)
		}
		c.buf = append(c.buf, p[:room]...)
	}
	return len(p), nil
}

// Len is the total written, capped or not.
func (c *cappedBuffer) Len() int { return c.written }

// ---------------------------------------------------------------------------
// Review-timing sidecar (#729, ADR 0076)
// ---------------------------------------------------------------------------
//
// A positively proved constant cadence is published as a small derived
// variant of the ORIGINAL bytes, so playback can later read it through
// the existing authorized content route,
// GET /api/v1/assets/{id}/variants/review-timing-v1.json, which gates
// content access and resolves the asset's current file hash.
//
// Binding. The document is stored under the job's staged file hash, the
// hash of the exact bytes the scan read, and names that hash inside it.
// A replaced file has a new hash, so it can never inherit a document
// written for other bytes; the route serves only the current hash's.
//
// Absence is the fallback. No document is written for a variable,
// unknown, ambiguous, timed-out or failed scan, and none exists for old
// videos. A consumer that finds none falls back to time. A document that
// exists is never removed by a later inconclusive scan of the same
// bytes: the bytes are immutable, and the proof it records still holds.
//
// Scope. It describes the original source on its own timeline ("basis":
// "original"). It says nothing about an HLS rendition's rate, and it is
// derived only from decoder timestamps, never from author metadata.
//
// Failure. Publication is advisory and never fails the job. Storage
// errors are logged and reported in VideoResult.ReviewTiming:
//   - "published": bytes written and their digest recorded.
//   - "failed": not written (PutVariant failed before or during the
//     backend Put, or no time was left). Backends are atomic, so no
//     partial document exists.
//   - "not_recorded": storage.ErrVariantNotRecorded. The backend holds
//     the complete, correct document for this hash, so the route serves
//     it, but no verified digest is recorded: on a first write there is
//     no variant row at all, and on a rewrite the existing row is left
//     unverifiable, until a later write or a fixity recheck. This is
//     PutVariant's existing contract, kept deliberately: the bytes are
//     deterministic for the hash and safe to serve.

// ReviewTimingVariant is the derived variant key the document is stored
// under, and the {variant} the content route serves it as.
const ReviewTimingVariant = "review-timing-v1.json"

// Publication outcomes in VideoResult.ReviewTiming. Empty: not eligible.
const (
	reviewTimingPublished   = "published"
	reviewTimingFailed      = "failed"
	reviewTimingNotRecorded = "not_recorded"
)

// reviewTimingWriteTimeout is the publication's own short bound. It is a
// child of the job's context, so it never outlives the job's budget.
const reviewTimingWriteTimeout = 15 * time.Second

// Rational is an exact positive fraction.
type Rational struct {
	Num int64 `json:"num"`
	Den int64 `json:"den"`
}

// ReviewTimingV1 is the published document. Every field is always
// present; first_pts is written even when it is 0.
type ReviewTimingV1 struct {
	Version        int      `json:"version"`
	SourceFileHash string   `json:"source_file_hash"`
	Basis          string   `json:"basis"`
	Provenance     string   `json:"provenance"`
	FrameRate      Rational `json:"frame_rate"`
	FrameCount     int      `json:"frame_count"`
	TimeBase       Rational `json:"time_base"`
	FirstPTS       int64    `json:"first_pts"`
}

var fileHashRE = regexp.MustCompile(`^[0-9a-f]{64}$`)

// reviewTimingFor builds the document for a scan result, or reports that
// the result is not eligible. Only a constant result from a complete
// scan qualifies (classifyCadence certifies a rate only when exactly one
// distinct candidate fits), and only with every field present and sane.
func reviewTimingFor(fileHash string, c SourceCadence) (ReviewTimingV1, bool) {
	if c.Status != CadenceConstant || c.Reason != "" || c.Provenance != CadenceProvenance ||
		c.firstPTS == nil || c.Frames < 3 || !fileHashRE.MatchString(fileHash) {
		return ReviewTimingV1{}, false
	}
	rate, ok1 := exactRational(c.FrameRate)
	tb, ok2 := exactRational(c.TimeBase)
	if !ok1 || !ok2 {
		return ReviewTimingV1{}, false
	}
	return ReviewTimingV1{
		Version:        1,
		SourceFileHash: fileHash,
		Basis:          "original",
		Provenance:     CadenceProvenance,
		FrameRate:      rate,
		FrameCount:     c.Frames,
		TimeBase:       tb,
		FirstPTS:       *c.firstPTS,
	}, true
}

// exactRational parses "num/den" (both positive) into lowest terms.
func exactRational(s string) (Rational, bool) {
	r, ok := parseRat(s)
	if !ok || !r.Num().IsInt64() || !r.Denom().IsInt64() {
		return Rational{}, false
	}
	return Rational{Num: r.Num().Int64(), Den: r.Denom().Int64()}, true
}

// publishReviewTiming writes the sidecar for an eligible result and
// returns the outcome for the job result ("" when not eligible).
func publishReviewTiming(ctx context.Context, st *storage.Service, logger *slog.Logger, fileHash string, c SourceCadence) string {
	doc, ok := reviewTimingFor(fileHash, c)
	if !ok {
		return ""
	}
	warn := func(msg string, err error) {
		if logger != nil {
			logger.Warn(msg, "variant", ReviewTimingVariant, "hash", fileHash, "err", err)
		}
	}
	body, err := json.Marshal(doc)
	if err != nil {
		warn("preview.video: review timing: encode", err)
		return reviewTimingFailed
	}
	wctx, cancel := context.WithTimeout(ctx, reviewTimingWriteTimeout)
	defer cancel()
	if err := wctx.Err(); err != nil {
		warn("preview.video: review timing: no time left to publish", err)
		return reviewTimingFailed
	}
	if _, err := st.PutVariant(wctx, fileHash, ReviewTimingVariant, bytes.NewReader(body), "application/json"); err != nil {
		if errors.Is(err, storage.ErrVariantNotRecorded) {
			warn("preview.video: review timing: bytes stored, digest not recorded (row unverifiable)", err)
			return reviewTimingNotRecorded
		}
		warn("preview.video: review timing: not published", err)
		return reviewTimingFailed
	}
	return reviewTimingPublished
}
