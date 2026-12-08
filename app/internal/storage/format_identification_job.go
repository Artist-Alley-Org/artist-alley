// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

package storage

// The format identification job (#1594, migration 00107).
//
// The database asks for one 'storage.format_identify' job per stored
// original when it becomes eligible (a verified original that a local
// asset version has). The job:
//
//  1. Reuses a stored terminal result for the pinned fingerprint
//     (formatid.ExpectedFingerprint) if one exists: nothing is read or
//     observed, and only missing events for newly attached local assets
//     are added (EnsureFormatIdentificationEvents). A restart, a replay
//     or a later asset never runs the identifier again.
//  2. Otherwise re-reads the original's state and does nothing for an
//     ineligible object (not a verified original addressed by its own
//     digest, or no local asset): derived variants, legacy unverified or
//     missing originals and bytes only received from a peer.
//  3. Records too_large without reading when the verified size is over
//     the identifier's byte cap.
//  4. Otherwise streams the original from the canonical storage backend
//     ONCE, through a reader that hashes and counts exactly the bytes
//     the identifier consumes and notes whether it reached EOF; the
//     identifier (formatid.Runner) makes its private copy from that
//     stream. Complete evidence is only that: every byte read through
//     EOF. It must equal the object's digest and verified size, or
//     nothing is recorded (the stored bytes are not the object: the
//     fixity sweep's finding, not an identification). More bytes read
//     than the verified size disprove the object even without EOF (the
//     runner stops at its cap plus one): nothing is recorded either.
//  5. Classifies the result. identified, ambiguous and unknown need
//     complete matching evidence. A failure is TERMINAL (recorded, and
//     the fingerprint's result from then on) only when it is about these
//     bytes: too_large from step 3 (the verified size is over the cap);
//     resource_limit, detector_error or output_overflow after a complete
//     read; a helper timeout after a complete read. A too_large from the
//     identifier is the stream's, not the object's, when the verified
//     size is within the cap (it can only come from reading past that
//     size), so it is retried. Everything else is retried and never
//     recorded: a backend or
//     database error, the job's own cancellation or lease, a read that
//     timed out or stopped early, a missing or mismatched helper
//     deployment (helper_unavailable, unsupported_platform,
//     protocol_error, tool_error, input_error). The attempt budget bounds
//     the retries; a fingerprint is never poisoned by infrastructure.
//  6. Records the result under the generation it read (the persistence
//     transaction refuses a moved row), with the pinned identifier
//     identity, the declared media type untouched.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/formatid"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/jobs"
)

// FormatIdentifier is the bounded identifier: formatid.Runner.
type FormatIdentifier interface {
	Identify(ctx context.Context, r io.ReadCloser) formatid.Result
}

// FormatIdentifyHandler runs 'storage.format_identify' jobs.
type FormatIdentifyHandler struct {
	svc        *Service
	identifier FormatIdentifier
	// maxBytes is the identifier's byte cap (formatid.Runner.MaxBytes);
	// a verified original over it is too_large without a read. 0: no
	// pre-check (the identifier still enforces its own).
	maxBytes int64
	logger   *slog.Logger
}

// NewFormatIdentifyHandler wires the handler.
func NewFormatIdentifyHandler(svc *Service, identifier FormatIdentifier, maxBytes int64, logger *slog.Logger) *FormatIdentifyHandler {
	if logger == nil {
		logger = slog.Default()
	}
	return &FormatIdentifyHandler{svc: svc, identifier: identifier, maxBytes: maxBytes, logger: logger}
}

// Type is the job type.
func (h *FormatIdentifyHandler) Type() jobs.JobType { return jobs.TypeFormatIdentify }

type formatIdentifyPayload struct {
	ObjectHash string `json:"object_hash"`
}

// FormatIdentifyResult is the job's result summary.
type FormatIdentifyResult struct {
	ObjectHash string `json:"object_hash"`
	Action     string `json:"action"` // reused, skipped, recorded, existing
	Outcome    string `json:"outcome,omitempty"`
	Reason     string `json:"reason,omitempty"`
	PUID       string `json:"puid,omitempty"`
	Events     int64  `json:"events"`
	Skipped    string `json:"skipped,omitempty"`
}

// errRetry marks a non-terminal attempt: the job fails this attempt and
// the queue retries it within its budget. Nothing was recorded.
var errRetry = errors.New("storage: format identification not recorded; retry")

func retry(format string, args ...any) error {
	return fmt.Errorf("%w: %s", errRetry, fmt.Sprintf(format, args...))
}

// Handle runs one job (see the file header).
func (h *FormatIdentifyHandler) Handle(ctx context.Context, job *jobs.Claim) (json.RawMessage, error) {
	var p formatIdentifyPayload
	if err := json.Unmarshal(job.Payload, &p); err != nil || !sha256Pattern.MatchString(p.ObjectHash) {
		return nil, &jobs.TerminalError{Err: fmt.Errorf("storage: format identify payload: %v", err)}
	}
	res, err := h.run(ctx, p.ObjectHash)
	if err != nil {
		if errors.Is(err, ErrInvalidFormatIdentification) {
			return nil, &jobs.TerminalError{Err: err}
		}
		return nil, err
	}
	out, err := json.Marshal(res)
	if err != nil {
		return nil, err
	}
	return out, nil
}

func (h *FormatIdentifyHandler) run(ctx context.Context, hash string) (FormatIdentifyResult, error) {
	res := FormatIdentifyResult{ObjectHash: hash}

	// 1. A stored terminal result is reused, never re-observed.
	rec, found, err := h.svc.EnsureFormatIdentificationEvents(ctx, hash, formatid.ExpectedFingerprint)
	if err != nil {
		return res, err
	}
	if found {
		res.Action, res.Outcome, res.Reason, res.PUID, res.Events = "reused", rec.Outcome, rec.Reason, rec.PUID, rec.Events
		return res, nil
	}

	// 2. Eligibility, read again now.
	fx, err := h.svc.ReadVariantFixity(ctx, hash, VariantOriginal)
	if errors.Is(err, pgx.ErrNoRows) {
		res.Action, res.Skipped = "skipped", "no original row"
		return res, nil
	}
	if err != nil {
		return res, err
	}
	if fx.Status != FixityVerified || fx.SHA256 != hash {
		res.Action, res.Skipped = "skipped", "not a verified original"
		return res, nil
	}
	assets, err := New(h.svc.Pool).ListLocalAssetsWithOriginal(ctx, hash)
	if err != nil {
		return res, err
	}
	if len(assets) == 0 {
		res.Action, res.Skipped = "skipped", "no local asset"
		return res, nil
	}

	in := FormatIdentification{
		ObjectHash: hash, Tool: formatid.Tool, ToolVersion: formatid.ToolVersion,
		Fingerprint: formatid.ExpectedFingerprint, SignatureSHA256: formatid.ArtifactSHA256,
		ExpectedGeneration: fx.Generation,
	}

	// 3. Over the byte cap: too_large, nothing read.
	if h.maxBytes > 0 && fx.Size > h.maxBytes {
		in.Outcome, in.Reason, in.ObservedAt = formatid.Failed, formatid.ReasonTooLarge, time.Now().UTC()
		return h.record(ctx, res, in)
	}

	// 4. One read of the canonical bytes, observed as consumed.
	rc, _, err := h.svc.Backend.Get(ctx, hash, VariantOriginal)
	if err != nil {
		return res, retry("open %s: %v", short(hash), err)
	}
	obs := &observingReader{r: rc, sum: sha256.New()}
	result := h.identifier.Identify(ctx, obs)
	in.ObservedAt = time.Now().UTC()
	if ctx.Err() != nil {
		return res, retry("job stopped: %v", ctx.Err())
	}
	if obs.n > fx.Size {
		return res, retry("the stored bytes of %s run past its verified size (read %d of %d bytes)", short(hash), obs.n, fx.Size)
	}
	complete := obs.eof && obs.err == nil
	if complete {
		got := hex.EncodeToString(obs.sum.Sum(nil))
		if got != hash || obs.n != fx.Size {
			return res, retry("the stored bytes of %s are not the object (read %d bytes hashing to %s)", short(hash), obs.n, short(got))
		}
		in.Observed = &ObservedBytes{SHA256: got, Size: obs.n}
	}

	// 5. Classify.
	in.Outcome, in.Reason = result.Outcome, result.Reason
	switch result.Outcome {
	case formatid.Identified, formatid.Ambiguous, formatid.Unknown:
		if in.Observed == nil {
			return res, retry("a %s result without a complete read of %s", result.Outcome, short(hash))
		}
		in.PUID, in.FormatName, in.FormatVersion, in.MIME, in.Basis =
			result.PUID, result.FormatName, result.FormatVersion, result.MIME, result.Basis
		for _, c := range result.Candidates {
			in.Candidates = append(in.Candidates, c.PUID)
		}
	case formatid.Failed:
		if !h.terminalFailure(result.Reason, complete) {
			return res, retry("%s/%s", result.Outcome, result.Reason)
		}
	default:
		return res, retry("unknown outcome %q", result.Outcome)
	}
	return h.record(ctx, res, in)
}

// terminalFailure reports whether a failure from the identifier is about
// the bytes (and so the fingerprint's terminal result) rather than about
// infrastructure or a stream that is not the object. It runs only after
// the read was found not to exceed the verified size.
func (h *FormatIdentifyHandler) terminalFailure(reason string, completeRead bool) bool {
	switch reason {
	case formatid.ReasonTooLarge:
		// With a known cap, a verified size over it was recorded in
		// step 3 without a read; one within it cannot be too large, so
		// this came from the stream. Without one (maxBytes 0), the read
		// did not pass the verified size, which agrees with the object
		// being over the identifier's cap.
		return h.maxBytes == 0
	case formatid.ReasonTimeout, formatid.ReasonResourceLimit, formatid.ReasonDetectorError, formatid.ReasonOutputOverflow:
		// The helper ran on all of the bytes and failed on them. A
		// timeout before the read finished is the stream's, not the
		// helper's.
		return completeRead
	}
	return false
}

func (h *FormatIdentifyHandler) record(ctx context.Context, res FormatIdentifyResult, in FormatIdentification) (FormatIdentifyResult, error) {
	rec, err := h.svc.RecordFormatIdentification(ctx, in)
	if errors.Is(err, ErrNotLocalVerifiedOriginal) {
		// Eligibility or the generation moved during the attempt: try
		// again from the top (the next run re-reads both).
		return res, retry("%v", err)
	}
	if err != nil {
		return res, err
	}
	res.Action = "recorded"
	if !rec.Recorded {
		res.Action = "existing"
	}
	res.Outcome, res.Reason, res.PUID, res.Events = rec.Outcome, rec.Reason, rec.PUID, rec.Events
	h.logger.Info("format identification", slog.String("object", short(in.ObjectHash)), slog.String("action", res.Action),
		slog.String("outcome", res.Outcome), slog.String("reason", res.Reason), slog.String("puid", res.PUID), slog.Int64("events", res.Events))
	return res, nil
}

// observingReader hashes and counts exactly the bytes read through it
// and notes whether the underlying stream reached EOF.
type observingReader struct {
	r   io.ReadCloser
	sum hash.Hash
	n   int64
	eof bool
	err error
}

func (o *observingReader) Read(p []byte) (int, error) {
	n, err := o.r.Read(p)
	if n > 0 {
		o.sum.Write(p[:n])
		o.n += int64(n)
	}
	switch {
	case errors.Is(err, io.EOF):
		o.eof = true
	case err != nil && o.err == nil:
		o.err = err
	}
	return n, err
}

func (o *observingReader) Close() error { return o.r.Close() }
