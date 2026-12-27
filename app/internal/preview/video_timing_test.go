// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

package preview

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/jobs"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/preview/dispatch"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/storage"
)

// #729: source frame cadence evidence. See video_timing.go.

func cadenceStream(rRate, avgRate, tb, nbFrames string) map[string]string {
	return map[string]string{"r_frame_rate": rRate, "avg_frame_rate": avgRate, "time_base": tb, "nb_frames": nbFrames}
}

func gridPTS(n int, period float64) []int64 {
	pts := make([]int64, n)
	for i := range pts {
		pts[i] = int64(math.Round(float64(i) * period))
	}
	return pts
}

func TestClassifyCadence(t *testing.T) {
	cases := []struct {
		name       string
		stream     map[string]string
		pts        []int64
		wantStatus string
		wantReason string
		wantRate   string
	}{
		{
			name:   "integer constant: 25 fps on an exact 1/12800 grid",
			stream: cadenceStream("25/1", "25/1", "1/12800", "10"), pts: gridPTS(10, 512),
			wantStatus: CadenceConstant, wantRate: "25/1",
		},
		{
			name:   "fractional constant: 30000/1001 on an exact 1/30000 grid",
			stream: cadenceStream("30000/1001", "30000/1001", "1/30000", "10"), pts: gridPTS(10, 1001),
			wantStatus: CadenceConstant, wantRate: "30000/1001",
		},
		{
			name:   "fractional constant, quantized: 30000/1001 rounded to whole ms",
			stream: cadenceStream("30000/1001", "30000/1001", "1/1000", "N/A"), pts: gridPTS(300, 1001.0/30),
			wantStatus: CadenceConstant, wantRate: "30000/1001",
		},
		{
			// 300 frames at 30 vs 29.97 drift 10 ms apart: the 29.97 header
			// hypothesis fails globally and the 30/1 one fits.
			name:   "30 is not 29.97: a 30 fps ms grid fails 30000/1001 and fits 30/1",
			stream: cadenceStream("30000/1001", "30/1", "1/1000", "N/A"), pts: gridPTS(300, 1000.0/30),
			wantStatus: CadenceConstant, wantRate: "30/1",
		},
		{
			// Short coarse data fits BOTH distinct header rates (spreads 19/30
			// and 2/3 tick): choosing one would be choosing by list order.
			name:   "two distinct rates both fit short ms data: ambiguous, no rate",
			stream: cadenceStream("30000/1001", "30/1", "1/1000", "N/A"), pts: []int64{0, 33, 67, 100},
			wantStatus: CadenceUnknown, wantReason: cadenceReasonAmbiguousRate,
		},
		{
			// The interval is uniform but not the header's: the header is only
			// a hypothesis, and the exact observed rate is certified instead.
			name:   "uniform intervals that disagree with the header certify the observed rate",
			stream: cadenceStream("24/1", "24/1", "1/90000", "1000"), pts: gridPTS(1000, 3751),
			wantStatus: CadenceConstant, wantRate: "90000/3751",
		},
		{
			name:   "mixed intervals while both advertised rates agree (50/1)",
			stream: cadenceStream("50/1", "50/1", "1/1000", "N/A"), pts: []int64{0, 40, 120, 140, 160, 200, 240, 280},
			wantStatus: CadenceVariable, wantReason: cadenceReasonVariation,
		},
		{
			name:   "25 fps with one frame missing (r_frame_rate still 25/1)",
			stream: cadenceStream("25/1", "75/4", "1/12800", "6"), pts: []int64{0, 512, 1536, 2048, 2560, 3072},
			wantStatus: CadenceVariable, wantReason: cadenceReasonVariation,
		},
		{
			// Off the declared 25/1 grid, but a 20 fps grid rounded to 1/25
			// ticks gives exactly these values, so variation is not proven.
			name:   "PTS 0,1,3,4,5 at 1/25 with both rates 25/1: not constant, not provably variable",
			stream: cadenceStream("25/1", "25/1", "1/25", "5"), pts: []int64{0, 1, 3, 4, 5},
			wantStatus: CadenceUnknown, wantReason: cadenceReasonNoGridFit,
		},
		{
			name:   "slow drift of one tick per frame pair never fits and is not proven variable",
			stream: cadenceStream("24/1", "24/1", "1/90000", "8"), pts: []int64{0, 3750, 7501, 11251, 15002, 18752, 22503, 26253},
			wantStatus: CadenceUnknown, wantReason: cadenceReasonNoGridFit,
		},
		{
			name:   "two frames are too few to prove anything",
			stream: cadenceStream("25/1", "25/1", "1/12800", "2"), pts: []int64{0, 512},
			wantStatus: CadenceUnknown, wantReason: cadenceReasonTooFewFrames,
		},
		{
			name:   "fewer frames presented than the container holds",
			stream: cadenceStream("25/1", "25/1", "1/12800", "12"), pts: gridPTS(10, 512),
			wantStatus: CadenceUnknown, wantReason: cadenceReasonCountMismatch,
		},
		{
			name:   "a duplicated timestamp",
			stream: cadenceStream("25/1", "25/1", "1/12800", "4"), pts: []int64{0, 512, 512, 1024},
			wantStatus: CadenceUnknown, wantReason: cadenceReasonNonIncreasing,
		},
		{
			name:   "no usable time base",
			stream: cadenceStream("25/1", "25/1", "0/1", "10"), pts: gridPTS(10, 512),
			wantStatus: CadenceUnknown, wantReason: cadenceReasonNoTimeBase,
		},
		{
			name:   "only implausible header rates and no uniform interval",
			stream: cadenceStream("90000/1", "0/0", "1/12800", "4"), pts: []int64{0, 512, 1025, 1537},
			wantStatus: CadenceUnknown, wantReason: cadenceReasonNoNominalRate,
		},
		{
			name:   "no stream and no frames: no playable video stream",
			stream: nil, pts: nil,
			wantStatus: CadenceUnknown, wantReason: cadenceReasonNoVideoStream,
		},
		{
			name:   "frames without a stream record",
			stream: nil, pts: gridPTS(10, 512),
			wantStatus: CadenceUnknown, wantReason: cadenceReasonMalformed,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := classifyCadence(tc.stream, tc.pts)
			if got.Status != tc.wantStatus || got.Reason != tc.wantReason || got.FrameRate != tc.wantRate {
				t.Fatalf("got %+v, want status=%s reason=%q rate=%q", got, tc.wantStatus, tc.wantReason, tc.wantRate)
			}
			if got.Provenance != CadenceProvenance {
				t.Errorf("provenance = %q", got.Provenance)
			}
			if got.Status == CadenceConstant && got.Frames != len(tc.pts) {
				t.Errorf("constant must report every observed frame: frames=%d, pts=%d", got.Frames, len(tc.pts))
			}
		})
	}
}

func frameLines(pts ...int64) string {
	var b strings.Builder
	for _, p := range pts {
		fmt.Fprintf(&b, "frame|best_effort_timestamp=%d\n", p)
	}
	return b.String()
}

func TestReadCadence_StopsAndBounds(t *testing.T) {
	lim := defaultCadenceLimits
	small := lim
	small.MaxFrames = 5
	tiny := lim
	tiny.MaxOutputBytes = 60
	short := lim
	short.MaxLineBytes = 64

	cases := []struct {
		name      string
		input     string
		lim       cadenceLimits
		wantStop  string
		wantFrame int
	}{
		{"complete", frameLines(0, 512, 1024) + "stream|r_frame_rate=25/1|time_base=1/12800\n", lim, "", 3},
		{"N/A timestamp", "frame|best_effort_timestamp=0\nframe|best_effort_timestamp=N/A\n", lim, cadenceReasonMissingPTS, 1},
		{"no timestamp field", "frame|\n", lim, cadenceReasonMissingPTS, 0},
		{"garbage timestamp", "frame|best_effort_timestamp=x\n", lim, cadenceReasonMalformed, 0},
		{"duplicate", frameLines(0, 512, 512), lim, cadenceReasonNonIncreasing, 2},
		// Proven at the third frame; the rest is never read.
		{"early variation", frameLines(0, 40, 120, 140, 160, 200), lim, cadenceReasonVariation, 3},
		{"frame budget", frameLines(0, 1, 2, 3, 4, 5, 6), small, cadenceReasonFrameBudget, 5},
		{"output budget", frameLines(0, 512, 1024, 1536, 2048), tiny, cadenceReasonOutputBudget, 1},
		{"over-long record", "stream|" + strings.Repeat("x", 100) + "\n", short, cadenceReasonMalformed, 0},
		{"two stream records", "stream|time_base=1/25\nstream|time_base=1/25\n", lim, cadenceReasonMalformed, 0},
		// A fragment with no newline was cut mid-record and is never a value.
		{"unterminated final record", frameLines(0, 512) + "frame|best_effort_timestamp=51", lim, cadenceReasonMalformed, 2},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := readCadence(strings.NewReader(tc.input), tc.lim)
			if got.stopped != tc.wantStop || len(got.pts) != tc.wantFrame {
				t.Fatalf("stopped=%q frames=%d, want %q/%d", got.stopped, len(got.pts), tc.wantStop, tc.wantFrame)
			}
		})
	}
}

// cadenceShim writes an ffprobe stand-in that records its argv and runs body.
func cadenceShim(t *testing.T, body string) (bin, argsLog string) {
	t.Helper()
	dir := t.TempDir()
	argsLog = filepath.Join(dir, "args")
	bin = writeShim(t, dir, "ffprobe", `printf '%s\n' "$@" > `+argsLog+"\n"+body)
	return bin, argsLog
}

func TestScanSourceCadence_ExecShims(t *testing.T) {
	cfr := frameLines(gridPTS(10, 512)...) + "stream|r_frame_rate=25/1|avg_frame_rate=25/1|time_base=1/12800|nb_frames=10\n"
	fast := defaultCadenceLimits
	fast.Timeout = 300 * time.Millisecond

	t.Run("constant, with the playable-stream selection on the command line", func(t *testing.T) {
		bin, argsLog := cadenceShim(t, "cat <<'EOF'\n"+cfr+"EOF\n")
		got := scanSourceCadence(t.Context(), bin, "/staged/src.bin", defaultCadenceLimits)
		if got.Status != CadenceConstant || got.FrameRate != "25/1" || got.Frames != 10 || got.TimeBase != "1/12800" {
			t.Fatalf("got %+v", got)
		}
		raw, err := os.ReadFile(argsLog)
		if err != nil {
			t.Fatal(err)
		}
		args := string(raw)
		for _, want := range []string{"-select_streams\nV:0\n", "frame=best_effort_timestamp:", "\n/staged/src.bin\n"} {
			if !strings.Contains(args, want) {
				t.Errorf("argv lacks %q:\n%s", want, args)
			}
		}
	})
	t.Run("a non-zero exit after complete-looking output is unknown", func(t *testing.T) {
		bin, _ := cadenceShim(t, "cat <<'EOF'\n"+cfr+"EOF\nexit 1\n")
		if got := scanSourceCadence(t.Context(), bin, "x", defaultCadenceLimits); got.Status != CadenceUnknown || got.Reason != cadenceReasonProbeFailed {
			t.Fatalf("got %+v", got)
		}
	})
	t.Run("decoder diagnostics make a clean-looking scan unknown", func(t *testing.T) {
		bin, _ := cadenceShim(t, "echo 'error while decoding' >&2\ncat <<'EOF'\n"+cfr+"EOF\n")
		if got := scanSourceCadence(t.Context(), bin, "x", defaultCadenceLimits); got.Status != CadenceUnknown || got.Reason != cadenceReasonDecodeErrors {
			t.Fatalf("got %+v", got)
		}
	})
	t.Run("decoder diagnostics also void an early variation", func(t *testing.T) {
		bin, _ := cadenceShim(t, "echo 'error while decoding' >&2\nsleep 0.1\n"+"printf '"+strings.ReplaceAll(frameLines(0, 40, 120), "\n", `\n`)+"'\nexec sleep 30\n")
		if got := scanSourceCadence(t.Context(), bin, "x", defaultCadenceLimits); got.Status != CadenceUnknown || got.Reason != cadenceReasonDecodeErrors {
			t.Fatalf("got %+v", got)
		}
	})
	t.Run("early variation stops and reaps a still-running probe", func(t *testing.T) {
		bin, _ := cadenceShim(t, "printf '"+strings.ReplaceAll(frameLines(0, 40, 120), "\n", `\n`)+"'\nexec sleep 30\n")
		start := time.Now()
		got := scanSourceCadence(t.Context(), bin, "x", defaultCadenceLimits)
		if got.Status != CadenceVariable || got.Frames != 3 {
			t.Fatalf("got %+v", got)
		}
		if d := time.Since(start); d > 10*time.Second {
			t.Errorf("took %s: the probe was not killed", d)
		}
	})
	t.Run("a probe that outlives its budget is a timeout, reaped", func(t *testing.T) {
		bin, _ := cadenceShim(t, "printf 'frame|best_effort_timestamp=0\\n'\nexec sleep 30\n")
		start := time.Now()
		got := scanSourceCadence(t.Context(), bin, "x", fast)
		if got.Status != CadenceUnknown || got.Reason != cadenceReasonTimeout {
			t.Fatalf("got %+v", got)
		}
		if d := time.Since(start); d > 10*time.Second {
			t.Errorf("took %s: the probe was not killed at the deadline", d)
		}
	})
	t.Run("a cancelled job is cancelled, not timed out", func(t *testing.T) {
		bin, _ := cadenceShim(t, "exec sleep 30\n")
		ctx, cancel := context.WithCancel(t.Context())
		time.AfterFunc(100*time.Millisecond, cancel)
		if got := scanSourceCadence(ctx, bin, "x", defaultCadenceLimits); got.Status != CadenceUnknown || got.Reason != cadenceReasonCancelled {
			t.Fatalf("got %+v", got)
		}
	})
	t.Run("a caller deadline sooner than the scan's own bound wins", func(t *testing.T) {
		bin, _ := cadenceShim(t, "exec sleep 30\n")
		ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
		defer cancel()
		start := time.Now()
		got := scanSourceCadence(ctx, bin, "x", defaultCadenceLimits) // own bound: 2 min
		if got.Status != CadenceUnknown || got.Reason != cadenceReasonTimeout {
			t.Fatalf("got %+v", got)
		}
		if d := time.Since(start); d > 5*time.Second {
			t.Errorf("took %s: the scan outlived the time its caller had left", d)
		}
	})
	t.Run("a caller with no time left never starts the probe", func(t *testing.T) {
		bin, argsLog := cadenceShim(t, "exit 0\n")
		ctx, cancel := context.WithTimeout(t.Context(), time.Nanosecond)
		defer cancel()
		<-ctx.Done()
		if got := scanSourceCadence(ctx, bin, "x", defaultCadenceLimits); got.Status != CadenceUnknown || got.Reason != cadenceReasonTimeout {
			t.Fatalf("got %+v", got)
		}
		if _, err := os.Stat(argsLog); !os.IsNotExist(err) {
			t.Errorf("the probe ran anyway (args log: %v)", err)
		}
	})
	t.Run("a descendant holding stdout open cannot hold the reader past the deadline", func(t *testing.T) {
		// The shell closes its stderr, leaves a 3 s child holding stdout,
		// and becomes a long sleep. At the 300 ms deadline the main process
		// is killed and the stderr copier is long done, but the child keeps
		// stdout's write end open, so only closing our read end frees the
		// reader before the child exits.
		pidFile := filepath.Join(t.TempDir(), "child.pid")
		bin, _ := cadenceShim(t, "exec 2>&-\nsleep 3 &\necho $! > "+pidFile+"\nexec sleep 30\n")
		t.Cleanup(func() { killAndAwait(t, pidFile) })
		start := time.Now()
		got := scanSourceCadence(t.Context(), bin, "x", fast)
		elapsed := time.Since(start)
		if got.Status != CadenceUnknown || got.Reason != cadenceReasonTimeout {
			t.Fatalf("got %+v", got)
		}
		if elapsed > 1500*time.Millisecond {
			t.Errorf("returned after %s: the reader waited for the 3 s child", elapsed)
		}
		t.Logf("returned after %s (deadline 300ms, child lifetime 3s)", elapsed)
	})
	t.Run("a missing binary is unknown", func(t *testing.T) {
		got := scanSourceCadence(t.Context(), filepath.Join(t.TempDir(), "absent"), "x", defaultCadenceLimits)
		if got.Status != CadenceUnknown || got.Reason != cadenceReasonProbeFailed {
			t.Fatalf("got %+v", got)
		}
	})
	t.Run("JSON from a probe-only stand-in is no video stream", func(t *testing.T) {
		bin, _ := cadenceShim(t, `echo '{"streams":[{"codec_type":"video","avg_frame_rate":"24/1"}]}'`+"\n")
		if got := scanSourceCadence(t.Context(), bin, "x", defaultCadenceLimits); got.Status != CadenceUnknown || got.Reason != cadenceReasonNoVideoStream {
			t.Fatalf("got %+v", got)
		}
	})
}

// killAndAwait kills the fixture's background child and waits, bounded,
// until it is gone or only a zombie (an orphan under a PID 1 that does
// not reap), so nothing it holds outlives the test.
func killAndAwait(t *testing.T, pidFile string) {
	t.Helper()
	raw, err := os.ReadFile(pidFile)
	if err != nil {
		return
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil || pid <= 1 {
		return
	}
	_ = syscall.Kill(pid, syscall.SIGKILL)
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if syscall.Kill(pid, 0) != nil {
			return
		}
		if stat, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid)); err == nil {
			if f := strings.Fields(string(stat)); len(f) > 2 && f[2] == "Z" {
				return
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Errorf("fixture child %d still running after kill", pid)
}

// Real ffprobe against tiny generated fixtures. Skipped where the image
// carries no ffmpeg (the plain golang test image); run with ffmpeg on
// PATH to exercise it.
func TestScanSourceCadence_RealFFprobe(t *testing.T) {
	ffmpeg, err1 := exec.LookPath("ffmpeg")
	ffprobe, err2 := exec.LookPath("ffprobe")
	if err1 != nil || err2 != nil {
		t.Skip("ffmpeg/ffprobe not on PATH")
	}
	dir := t.TempDir()
	gen := func(name string, args ...string) string {
		t.Helper()
		out := filepath.Join(dir, name)
		full := append([]string{"-nostdin", "-v", "error", "-y"}, args...)
		full = append(full, out)
		ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
		defer cancel()
		if b, err := exec.CommandContext(ctx, ffmpeg, full...).CombinedOutput(); err != nil {
			t.Fatalf("generating %s: %v\n%s", name, err, b)
		}
		return out
	}
	x264 := []string{"-c:v", "libx264", "-pix_fmt", "yuv420p"}
	src := func(rate, dur string) []string {
		return []string{"-f", "lavfi", "-i", "testsrc=size=64x48:rate=" + rate + ":duration=" + dur}
	}
	with := func(parts ...[]string) []string {
		var out []string
		for _, p := range parts {
			out = append(out, p...)
		}
		return out
	}
	cfr25 := gen("cfr25.mp4", with(src("25", "0.39"), x264)...)
	cover := gen("cover.png", "-f", "lavfi", "-i", "color=c=red:size=32x32", "-frames:v", "1")
	fixtures := []struct {
		name       string
		path       string
		wantStatus string
		wantRate   string
		wantFrames int
	}{
		{"integer CFR, mp4", cfr25, CadenceConstant, "25/1", 10},
		{"fractional CFR, mp4", gen("cfr2997.mp4", with(src("30000/1001", "0.4"), x264)...), CadenceConstant, "30000/1001", 12},
		{"fractional CFR, mkv ms ticks", gen("cfr2997.mkv", with(src("30000/1001", "4"), x264)...), CadenceConstant, "30000/1001", 120},
		{"30 fps CFR, mkv ms ticks", gen("cfr30.mkv", with(src("30", "3.99"), x264)...), CadenceConstant, "30/1", 120},
		{"VFR, both rates read 50/1", gen("mixed.mkv", with(src("50", "0.32"),
			[]string{"-vf", `select='eq(n\,0)+eq(n\,2)+eq(n\,6)+eq(n\,7)+eq(n\,8)+eq(n\,10)+eq(n\,12)+eq(n\,14)'`, "-fps_mode", "passthrough"}, x264)...),
			CadenceVariable, "", 3},
		{"25 fps with a missing frame, mp4", gen("gap.mp4", with(src("25", "0.23"),
			[]string{"-vf", `setpts='if(gte(N\,2)\,N+1\,N)/(25*TB)'`, "-fps_mode", "passthrough"}, x264)...),
			CadenceVariable, "", 3},
		{"CFR video with attached cover art", gen("withcover.mp4", "-i", cfr25, "-i", cover,
			"-map", "1", "-map", "0", "-c", "copy", "-disposition:v:0", "attached_pic", "-disposition:v:1", "default"),
			CadenceConstant, "25/1", 10},
		{"audio with only cover art", gen("audiocover.m4a", "-f", "lavfi", "-i", "sine=duration=0.5", "-i", cover,
			"-map", "0", "-map", "1", "-c:a", "aac", "-c:v", "png", "-disposition:v:0", "attached_pic"),
			CadenceUnknown, "", 0},
	}
	for _, f := range fixtures {
		t.Run(f.name, func(t *testing.T) {
			raw, _ := exec.CommandContext(t.Context(), ffprobe, cadenceArgs(f.path)...).Output()
			t.Logf("ffprobe records:\n%s", raw)
			got := scanSourceCadence(t.Context(), ffprobe, f.path, defaultCadenceLimits)
			t.Logf("classified: %+v", got)
			if got.Status != f.wantStatus || got.FrameRate != f.wantRate || got.Frames != f.wantFrames {
				t.Fatalf("got %+v, want %s %q frames=%d", got, f.wantStatus, f.wantRate, f.wantFrames)
			}
			if f.wantStatus == CadenceUnknown && got.Reason != cadenceReasonNoVideoStream {
				t.Errorf("reason = %q", got.Reason)
			}
			// Sidecar eligibility on real decoder output: only a proved
			// constant qualifies, and its first_pts is the first PTS read.
			doc, ok := reviewTimingFor(testFileHash, got)
			if ok != (f.wantStatus == CadenceConstant) {
				t.Fatalf("sidecar eligibility = %v for %+v", ok, got)
			}
			if ok {
				first := strings.SplitN(strings.TrimPrefix(string(raw), "frame|best_effort_timestamp="), "|", 2)[0]
				first = strings.TrimSpace(strings.SplitN(first, "\n", 2)[0])
				if strconv.FormatInt(doc.FirstPTS, 10) != first {
					t.Fatalf("first_pts = %d, first record says %q", doc.FirstPTS, first)
				}
				body, _ := json.Marshal(doc)
				t.Logf("sidecar: %s", body)
			}
		})
	}
}

// The full job carries the evidence separately and leaves Probe alone; a
// stand-in that cannot answer the scan still completes the job.
func TestVideoJob_RecordsSourceCadenceWithoutTouchingProbe(t *testing.T) {
	rig := newPreviewTestRig(t)
	run := func(t *testing.T, ffprobeBody string) VideoResult {
		t.Helper()
		assetID, hash := rig.seedPreviewAsset(t, "mp4", []byte("stand-in "+uuid.NewString()))
		shimDir, ffmpeg, _ := videoShims(t, 600)
		ffprobe := writeShim(t, shimDir, "ffprobe-cadence", ffprobeBody)
		h := NewVideoHandler(rig.pool, rig.storage, rig.sysCfg, rig.logger)
		h.FFmpegPath, h.FFprobePath, h.TempDir = ffmpeg, ffprobe, t.TempDir()
		payload, err := json.Marshal(dispatch.NewPayload(assetID, uuid.NullUUID{}, hash, ptr("mp4"), false))
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		raw, err := h.Handle(t.Context(), &jobs.Claim{ID: uuid.New(), Type: h.Type(), Payload: payload, MaxAttempts: 1})
		if err != nil {
			t.Fatalf("video job: %v", err)
		}
		var res VideoResult
		if err := json.Unmarshal(raw, &res); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if res.Probe.FPS != 24 || res.Probe.Width != 640 {
			t.Errorf("probe changed: %+v", res.Probe)
		}
		if !contains(res.Variants, "hls") || !contains(res.Variants, "sprites") {
			t.Errorf("the preview outputs did not all run: variants=%v skipped=%v", res.Variants, res.Skipped)
		}
		return res
	}
	probeJSON := `echo '{"format":{"duration":"600.0"},"streams":[{"codec_type":"video","width":640,"height":360,"avg_frame_rate":"24/1"}]}'`

	t.Run("a constant source", func(t *testing.T) {
		res := run(t, `case "$*" in
  *best_effort_timestamp*) printf '`+strings.ReplaceAll(frameLines(gridPTS(5, 1001)...), "\n", `\n`)+`stream|r_frame_rate=24000/1001|avg_frame_rate=24000/1001|time_base=1/24000|nb_frames=5\n'; exit 0 ;;
esac
`+probeJSON+"\n")
		c := res.SourceCadence
		if c == nil || c.Status != CadenceConstant || c.FrameRate != "24000/1001" || c.Frames != 5 {
			t.Fatalf("source_cadence = %+v", c)
		}
	})
	t.Run("a stand-in that only answers the probe", func(t *testing.T) {
		res := run(t, probeJSON+"\n")
		if c := res.SourceCadence; c == nil || c.Status != CadenceUnknown {
			t.Fatalf("source_cadence = %+v", c)
		}
	})
}

// ---------------------------------------------------------------------------
// Review-timing sidecar
// ---------------------------------------------------------------------------

const testFileHash = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

func TestReviewTimingFor(t *testing.T) {
	t.Run("a proved constant becomes the exact v1 document, first_pts 0 written", func(t *testing.T) {
		c := classifyCadence(cadenceStream("30000/1001", "30000/1001", "1/30000", "12"), gridPTS(12, 1001))
		doc, ok := reviewTimingFor(testFileHash, c)
		if !ok {
			t.Fatalf("not eligible: %+v", c)
		}
		raw, _ := json.Marshal(doc)
		want := `{"version":1,"source_file_hash":"` + testFileHash + `","basis":"original","provenance":"source_frame_pts",` +
			`"frame_rate":{"num":30000,"den":1001},"frame_count":12,"time_base":{"num":1,"den":30000},"first_pts":0}`
		if string(raw) != want {
			t.Fatalf("got  %s\nwant %s", raw, want)
		}
	})
	t.Run("a negative first PTS is kept as reported", func(t *testing.T) {
		pts := gridPTS(10, 512)
		for i := range pts {
			pts[i] -= 1024
		}
		c := classifyCadence(cadenceStream("25/1", "25/1", "1/12800", "10"), pts)
		doc, ok := reviewTimingFor(testFileHash, c)
		if !ok || doc.FirstPTS != -1024 || doc.FrameRate != (Rational{25, 1}) || doc.TimeBase != (Rational{1, 12800}) {
			t.Fatalf("ok=%v doc=%+v", ok, doc)
		}
	})
	t.Run("the job result does not carry the first PTS", func(t *testing.T) {
		c := classifyCadence(cadenceStream("25/1", "25/1", "1/12800", "10"), gridPTS(10, 512))
		raw, _ := json.Marshal(c)
		var keys map[string]any
		_ = json.Unmarshal(raw, &keys)
		for k := range keys {
			switch k {
			case "status", "reason", "provenance", "frame_rate", "frames", "time_base":
			default:
				t.Fatalf("job result gained %q: %s", k, raw)
			}
		}
	})
	constant := classifyCadence(cadenceStream("25/1", "25/1", "1/12800", "10"), gridPTS(10, 512))
	noFirst := constant
	noFirst.firstPTS = nil
	badRate := constant
	badRate.FrameRate = "0/1"
	for name, c := range map[string]SourceCadence{
		"variable":              classifyCadence(cadenceStream("50/1", "50/1", "1/1000", "N/A"), []int64{0, 40, 120, 140, 160, 200}),
		"ambiguous":             classifyCadence(cadenceStream("30000/1001", "30/1", "1/1000", "N/A"), []int64{0, 33, 67, 100}),
		"no grid fit":           classifyCadence(cadenceStream("25/1", "25/1", "1/25", "5"), []int64{0, 1, 3, 4, 5}),
		"timeout":               cadenceUnknown(cadenceReasonTimeout, 40, "1/12800"),
		"constant, no firstPTS": noFirst,
		"constant, bad rate":    badRate,
	} {
		t.Run("not eligible: "+name, func(t *testing.T) {
			if doc, ok := reviewTimingFor(testFileHash, c); ok {
				t.Fatalf("published %+v for %+v", doc, c)
			}
		})
	}
	t.Run("not eligible: a malformed file hash", func(t *testing.T) {
		if _, ok := reviewTimingFor("not-a-hash", constant); ok {
			t.Fatal("published under a malformed hash")
		}
	})
}

// reviewTimingFaultBackend injects a storage fault for the sidecar key
// only: "error" fails the Put; "short" stores the bytes and then reports
// a wrong size, which PutVariant turns into ErrVariantNotRecorded.
type reviewTimingFaultBackend struct {
	storage.Backend
	mode string
}

func (b *reviewTimingFaultBackend) Put(ctx context.Context, hash, variant string, r io.Reader) (*storage.ObjectInfo, error) {
	if variant != ReviewTimingVariant {
		return b.Backend.Put(ctx, hash, variant, r)
	}
	if b.mode == "error" {
		_, _ = io.Copy(io.Discard, r)
		return nil, errors.New("injected put failure")
	}
	info, err := b.Backend.Put(ctx, hash, variant, r)
	if err != nil {
		return nil, err
	}
	short := *info
	short.Size++
	return &short, nil
}

const fullJobProbeJSON = `echo '{"format":{"duration":"600.0"},"streams":[{"codec_type":"video","width":640,"height":360,"avg_frame_rate":"24/1"}]}'`

// constantScan answers the cadence probe with five 30000/1001 frames whose
// first presentation timestamp is 3003 ticks of 1/30000, not zero.
var constantScan = "printf '" + strings.ReplaceAll(frameLines(3003, 4004, 5005, 6006, 7007), "\n", `\n`) +
	`stream|r_frame_rate=30000/1001|avg_frame_rate=30000/1001|time_base=1/30000|nb_frames=5\n'; exit 0`

type fullJobRun struct {
	id            uuid.UUID
	hash          string
	res           VideoResult
	atScan        psfState
	missingAtScan []string
}

// runFullJob runs one full preview.video job under a real claim (so the
// ready transition is applied), with the cadence probe answered by scan,
// and records what was stored and ready when the scan started.
func runFullJob(t *testing.T, rig *previewTestRig, st *storage.Service, scan string) fullJobRun {
	t.Helper()
	q := newPSFQueue(t, rig.pool)
	id, p := psfAsset(t, rig, "mp4", []byte("stand-in "+uuid.NewString()))
	shimDir, ffmpeg, _ := videoShims(t, 600)
	ffprobe := writeShim(t, shimDir, "ffprobe-c1", "case \"$*\" in\n  *best_effort_timestamp*) "+scan+" ;;\nesac\n"+fullJobProbeJSON+"\n")
	if st == nil {
		st = rig.storage
	}
	full := NewVideoHandler(rig.pool, st, rig.sysCfg, rig.logger)
	full.FFmpegPath, full.FFprobePath, full.TempDir = ffmpeg, ffprobe, t.TempDir()
	full.cadenceLimits = defaultCadenceLimits
	full.cadenceLimits.Timeout = 300 * time.Millisecond

	run := fullJobRun{id: id, hash: p.FileHash}
	called := false
	full.beforeCadence = func() {
		called = true
		run.atScan = psfStateOf(t, rig.pool, id)
		for _, key := range []string{"poster", "hls/master.m3u8", "sprites.jpg", "sprites.vtt"} {
			rc, _, err := rig.storage.Backend.Get(t.Context(), p.FileHash, key)
			if err != nil {
				run.missingAtScan = append(run.missingAtScan, key)
				continue
			}
			_ = rc.Close()
		}
	}
	raw, err := full.Handle(t.Context(), q.claim(t, "w1", q.enqueue(t, p)))
	if err != nil {
		t.Fatalf("an advisory step failed the job: %v", err)
	}
	if !called {
		t.Fatal("the scan hook never ran")
	}
	if err := json.Unmarshal(raw, &run.res); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	// Required preview work is complete and ready, whatever the scan or
	// the sidecar did.
	if run.atScan.status != "ready" || run.atScan.finished == nil {
		t.Errorf("the asset was not ready when the scan started: %+v", run.atScan)
	}
	if len(run.missingAtScan) > 0 {
		t.Errorf("required derivatives missing when the scan started: %v", run.missingAtScan)
	}
	for _, v := range []string{"poster", "hls", "sprites"} {
		if !contains(run.res.Variants, v) {
			t.Errorf("variant %s not produced: variants=%v skipped=%v", v, run.res.Variants, run.res.Skipped)
		}
	}
	if s := psfStateOf(t, rig.pool, id); s.status != "ready" {
		t.Errorf("after the job: %+v", s)
	}
	return run
}

// readSidecar returns the stored sidecar bytes for hash, or nil if none.
func readSidecar(t *testing.T, rig *previewTestRig, hash string) []byte {
	t.Helper()
	rc, _, err := rig.storage.Backend.Get(t.Context(), hash, ReviewTimingVariant)
	if errors.Is(err, storage.ErrNotFound) {
		return nil
	}
	if err != nil {
		t.Fatalf("get sidecar: %v", err)
	}
	defer rc.Close()
	b, err := io.ReadAll(rc)
	if err != nil {
		t.Fatalf("read sidecar: %v", err)
	}
	return b
}

func wantSidecar(hash string) string {
	return `{"version":1,"source_file_hash":"` + hash + `","basis":"original","provenance":"source_frame_pts",` +
		`"frame_rate":{"num":30000,"den":1001},"frame_count":5,"time_base":{"num":1,"den":30000},"first_pts":3003}`
}

// The scan is advisory and runs last: under a real claim, every required
// derivative is stored and the asset is ready BEFORE the scan starts. A
// proved rate publishes the sidecar under the staged hash; any other
// outcome publishes nothing and still leaves a successful job.
func TestVideoJob_CadenceRunsAfterRequiredOutputsAndReady(t *testing.T) {
	rig := newPreviewTestRig(t)
	cases := []struct {
		name, scan, wantStatus, wantReason string
	}{
		{"the scan times out", "exec sleep 30", CadenceUnknown, cadenceReasonTimeout},
		{"the scan fails", "exit 1", CadenceUnknown, cadenceReasonProbeFailed},
		{"the source is variable", "printf '" + strings.ReplaceAll(frameLines(0, 40, 120, 140), "\n", `\n`) +
			`stream|r_frame_rate=50/1|avg_frame_rate=50/1|time_base=1/1000|nb_frames=N/A\n'; exit 0`, CadenceVariable, cadenceReasonVariation},
		{"the source is constant", constantScan, CadenceConstant, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			run := runFullJob(t, rig, nil, tc.scan)
			if c := run.res.SourceCadence; c == nil || c.Status != tc.wantStatus || c.Reason != tc.wantReason {
				t.Fatalf("source_cadence = %+v, want %s/%s", c, tc.wantStatus, tc.wantReason)
			}
			got := readSidecar(t, rig, run.hash)
			if tc.wantStatus != CadenceConstant {
				if got != nil || run.res.ReviewTiming != "" {
					t.Fatalf("published for a %s scan: review_timing=%q sidecar=%s", tc.wantStatus, run.res.ReviewTiming, got)
				}
				return
			}
			if run.res.ReviewTiming != reviewTimingPublished {
				t.Fatalf("review_timing = %q", run.res.ReviewTiming)
			}
			if string(got) != wantSidecar(run.hash) {
				t.Fatalf("sidecar\n got  %s\n want %s", got, wantSidecar(run.hash))
			}
			// Recorded under the staged file hash, with the digest of those bytes.
			fx, err := rig.storage.ReadVariantFixity(t.Context(), run.hash, ReviewTimingVariant)
			if err != nil {
				t.Fatalf("fixity row: %v", err)
			}
			sum := sha256.Sum256(got)
			if fx.Status != storage.FixityVerified || fx.SHA256 != hex.EncodeToString(sum[:]) || fx.Size != int64(len(got)) {
				t.Fatalf("fixity row = %+v", fx)
			}
		})
	}
}

// A document belongs to the bytes it was proved from. A second source
// (different bytes, so a different hash, as a replaced file has) whose
// scan proves nothing gets no document, and the first one still names
// only its own hash.
func TestVideoJob_ReviewTimingNeverLeaksToAnotherSource(t *testing.T) {
	rig := newPreviewTestRig(t)
	first := runFullJob(t, rig, nil, constantScan)
	second := runFullJob(t, rig, nil, "exit 1")
	if first.hash == second.hash {
		t.Fatal("fixture: the two sources share a hash")
	}
	if got := readSidecar(t, rig, second.hash); got != nil {
		t.Fatalf("the second source has a document: %s", got)
	}
	got := readSidecar(t, rig, first.hash)
	if string(got) != wantSidecar(first.hash) || bytes.Contains(got, []byte(second.hash)) {
		t.Fatalf("first source's document: %s", got)
	}
}

// A storage fault while publishing never fails good preview work; it is
// reported in the result and logged.
func TestVideoJob_ReviewTimingStorageFaultKeepsThePreview(t *testing.T) {
	rig := newPreviewTestRig(t)
	faulty := func(mode string) *storage.Service {
		svc := storage.NewService(&reviewTimingFaultBackend{Backend: rig.storage.Backend, mode: mode}, rig.pool)
		svc.TempDir = t.TempDir()
		return svc
	}
	t.Run("the write fails: nothing published", func(t *testing.T) {
		run := runFullJob(t, rig, faulty("error"), constantScan)
		if run.res.ReviewTiming != reviewTimingFailed || run.res.SourceCadence.Status != CadenceConstant {
			t.Fatalf("review_timing=%q cadence=%+v", run.res.ReviewTiming, run.res.SourceCadence)
		}
		if got := readSidecar(t, rig, run.hash); got != nil {
			t.Fatalf("a failed write left a document: %s", got)
		}
	})
	t.Run("bytes stored but the digest not recorded: reported, nothing verified", func(t *testing.T) {
		run := runFullJob(t, rig, faulty("short"), constantScan)
		if run.res.ReviewTiming != reviewTimingNotRecorded {
			t.Fatalf("review_timing = %q", run.res.ReviewTiming)
		}
		if got := readSidecar(t, rig, run.hash); string(got) != wantSidecar(run.hash) {
			t.Fatalf("stored bytes = %s", got)
		}
		// A first write that fails to record leaves no row (PutVariant's
		// contract: a row that existed would be left unverifiable). Either
		// way, no verified digest may claim these bytes.
		fx, err := rig.storage.ReadVariantFixity(t.Context(), run.hash, ReviewTimingVariant)
		switch {
		case errors.Is(err, pgx.ErrNoRows):
		case err != nil:
			t.Fatalf("fixity row: %v", err)
		case fx.Status != storage.FixityUnverifiable:
			t.Fatalf("fixity row = %+v, want none or unverifiable", fx)
		}
	})
}
