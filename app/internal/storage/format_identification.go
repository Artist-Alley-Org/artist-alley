// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

package storage

// Format identification history (#1594, migration 00106).
//
// RecordFormatIdentification writes one identification attempt of one
// stored ORIGINAL and, for a verified result, its preservation events,
// in one transaction. It is the persistence half only: the attempt
// itself is formatid.Runner's, and scheduling it is a later slice.
//
// What may be recorded, checked in Go first and again by the database:
//   - Only a local verified original. The object's 'original' variant row
//     is verified with exactly its own address as digest (migration
//     00082), and it is read FOR SHARE in the transaction for every
//     attempt, failed ones included; its generation is the attempt's
//     catalog identity. A local asset
//     (origin_server_id IS NULL) must have the object as its file or as
//     a version's original. A derived variant, a legacy unverified
//     original and bytes only received from a peer are refused
//     (ErrNotLocalVerifiedOriginal). A peer's identification claim is
//     never an input.
//   - Input evidence is separate from that identity: Observed is the
//     digest and size of the COMPLETE bytes the identifier was given, or
//     nil when no complete read happened (an attempt that failed before
//     or during the read). It is never filled from the catalog or from
//     partial bytes. Present, it must be the original's own digest and
//     verified size; every conclusive outcome (identified, ambiguous,
//     unknown, empty input included) requires it.
//   - Only a well-formed result (ErrInvalidFormatIdentification): a
//     closed outcome and reason vocabulary (formatid), a PUID and format
//     fields exactly for identified, candidates only for ambiguous or a
//     weak match, the semantic fingerprint and the signature artifact
//     digest as separate, well-formed values.
//
// History: rows are never changed. The first terminal result for an
// (object, fingerprint), whatever its outcome, failed included, stays: a
// retry, a duplicate delivery or a competing attempt records nothing and
// reports the stored one (Recorded false). A worker retries transient
// infrastructure failures before it records a terminal result; a helper
// timeout is terminal. A new fingerprint appends a new row.
//
// Events: only an identified result has them: one format-identification
// event per local asset that has the object as an original (several
// versions of one asset sharing the bytes give one event), written with
// the result, or, when the result already exists, added for any such
// asset that lacks one. No event for anything else. The operator event
// list stays fixity-only until its own slice (queries.sql).

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/formatid"
)

var (
	// ErrInvalidFormatIdentification: the result is malformed or
	// inconsistent; nothing is written.
	ErrInvalidFormatIdentification = errors.New("storage: invalid format identification")
	// ErrNotLocalVerifiedOriginal: the object is not a verified original
	// of a local asset, or the observed bytes are not exactly it.
	ErrNotLocalVerifiedOriginal = errors.New("storage: not a verified original of a local asset")
)

// ObservedBytes is the evidence of a complete read: the digest and size
// of every byte the identifier was given.
type ObservedBytes struct {
	SHA256 string
	Size   int64
}

// FormatIdentification is one identification attempt to record.
type FormatIdentification struct {
	// ObjectHash is the stored original identified.
	ObjectHash string
	// Observed is the complete input's evidence, or nil without a
	// complete read. Required for every outcome but failed.
	Observed *ObservedBytes
	// ExpectedGeneration, when not zero, is the original row's generation
	// the attempt read: the record is refused (ErrNotLocalVerifiedOriginal)
	// if the row has moved on since.
	ExpectedGeneration int64

	Tool            string
	ToolVersion     string
	Fingerprint     string // the semantic key (formatid.ExpectedFingerprint)
	SignatureSHA256 string // the packaged signature file (formatid.ArtifactSHA256)

	Outcome string
	Reason  string
	// Only for identified.
	PUID, FormatName, FormatVersion, MIME, Basis string
	// Only for ambiguous (two or more) or a weak match (one or more).
	Candidates []string

	ObservedAt time.Time
}

// FormatIdentificationRecord is what RecordFormatIdentification did.
type FormatIdentificationRecord struct {
	// The stored row this attempt resolves to: the new one, or the
	// terminal one that was already there.
	ID       uuid.UUID
	Outcome  string
	Reason   string
	PUID     string
	Recorded bool  // a new row was written
	Events   int64 // format-identification events written now
}

var (
	fingerprintPattern = regexp.MustCompile(`^formatid-v1:[0-9a-f]{64}$`)
	sha256Pattern      = regexp.MustCompile(`^[0-9a-f]{64}$`)
	puidPattern        = regexp.MustCompile(`^(x-)?fmt/[0-9]{1,6}$`)
)

// formatReasons is the closed vocabulary: each outcome's reasons.
var formatReasons = map[string][]string{
	formatid.Identified: {formatid.ReasonUniqueByteMatch},
	formatid.Ambiguous:  {formatid.ReasonMultipleMatches},
	formatid.Unknown:    {formatid.ReasonNoMatch, formatid.ReasonEmptyInput, formatid.ReasonWeakMatch},
	formatid.Failed: {formatid.ReasonTooLarge, formatid.ReasonTimeout, formatid.ReasonCanceled, formatid.ReasonResourceLimit,
		formatid.ReasonDetectorError, formatid.ReasonToolError, formatid.ReasonProtocolError, formatid.ReasonOutputOverflow,
		formatid.ReasonInputError, formatid.ReasonHelperUnavailable, formatid.ReasonUnsupported},
}

const (
	maxFormatField = 512
	maxCandidates  = 32
	maxToolField   = 64
)

func invalid(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrInvalidFormatIdentification, fmt.Sprintf(format, args...))
}

// validate checks a result's form, before anything is read or written.
func (in FormatIdentification) validate() error {
	if !sha256Pattern.MatchString(in.ObjectHash) {
		return invalid("object hash")
	}
	if in.Observed == nil && in.Outcome != formatid.Failed {
		return invalid("a %s result without complete input evidence", in.Outcome)
	}
	if in.Observed != nil {
		if !sha256Pattern.MatchString(in.Observed.SHA256) || in.Observed.Size < 0 {
			return invalid("observed evidence")
		}
		if in.Observed.SHA256 != in.ObjectHash {
			return fmt.Errorf("%w: observed bytes hash to %s, not the object %s", ErrNotLocalVerifiedOriginal, short(in.Observed.SHA256), short(in.ObjectHash))
		}
	}
	if in.Tool == "" || len(in.Tool) > maxToolField || in.ToolVersion == "" || len(in.ToolVersion) > maxToolField {
		return invalid("tool")
	}
	if !fingerprintPattern.MatchString(in.Fingerprint) {
		return invalid("fingerprint")
	}
	if !sha256Pattern.MatchString(in.SignatureSHA256) {
		return invalid("signature digest")
	}
	if in.ObservedAt.IsZero() {
		return invalid("observed time")
	}
	reasons, ok := formatReasons[in.Outcome]
	if !ok || !slices.Contains(reasons, in.Reason) {
		return invalid("outcome %q with reason %q", in.Outcome, in.Reason)
	}
	identified := in.Outcome == formatid.Identified
	for _, f := range []string{in.FormatName, in.FormatVersion, in.MIME, in.Basis} {
		if len(f) > maxFormatField {
			return invalid("format field too long")
		}
		if !identified && f != "" {
			return invalid("format fields on a %s result", in.Outcome)
		}
	}
	if identified != (in.PUID != "") {
		return invalid("a PUID exactly for identified")
	}
	if identified && (!puidPattern.MatchString(in.PUID) || in.FormatName == "" || len(in.Basis) < len("byte match") || in.Basis[:len("byte match")] != "byte match") {
		return invalid("identified needs a PUID, a format name and a byte match basis")
	}
	if len(in.Candidates) > maxCandidates {
		return invalid("%d candidates", len(in.Candidates))
	}
	seen := map[string]bool{}
	for _, c := range in.Candidates {
		if !puidPattern.MatchString(c) || seen[c] {
			return invalid("candidate %q", c)
		}
		seen[c] = true
	}
	switch {
	case in.Outcome == formatid.Ambiguous && len(in.Candidates) < 2,
		in.Reason == formatid.ReasonWeakMatch && len(in.Candidates) < 1,
		in.Outcome != formatid.Ambiguous && in.Reason != formatid.ReasonWeakMatch && len(in.Candidates) != 0:
		return invalid("candidates do not fit a %s/%s result", in.Outcome, in.Reason)
	case in.Reason == formatid.ReasonEmptyInput && in.Observed.Size != 0:
		return invalid("empty input with %d bytes", in.Observed.Size)
	}
	return nil
}

// formatIDHook runs inside the transaction after the identification
// row is resolved; tests use it to fail the transaction.
var formatIDHook func(ctx context.Context) error

func optional(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// RecordFormatIdentification records one identification attempt (see
// the file header).
func (s *Service) RecordFormatIdentification(ctx context.Context, in FormatIdentification) (FormatIdentificationRecord, error) {
	if err := in.validate(); err != nil {
		return FormatIdentificationRecord{}, err
	}
	var out FormatIdentificationRecord
	err := pgx.BeginFunc(ctx, s.Pool, func(tx pgx.Tx) error {
		out = FormatIdentificationRecord{}
		q := New(tx)
		orig, err := q.LockVerifiedOriginalForIdentification(ctx, in.ObjectHash)
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("%w: %s has no verified original row", ErrNotLocalVerifiedOriginal, short(in.ObjectHash))
		}
		if err != nil {
			return fmt.Errorf("storage: read original %s: %w", short(in.ObjectHash), err)
		}
		if in.ExpectedGeneration != 0 && orig.Generation != in.ExpectedGeneration {
			return fmt.Errorf("%w: %s is at generation %d, the attempt read %d", ErrNotLocalVerifiedOriginal, short(in.ObjectHash), orig.Generation, in.ExpectedGeneration)
		}
		var obsSHA *string
		var obsSize *int64
		if in.Observed != nil {
			if orig.ContentSizeBytes == nil || *orig.ContentSizeBytes != in.Observed.Size || orig.ObjectSizeBytes != in.Observed.Size {
				return fmt.Errorf("%w: %s observed %d bytes, stored %d", ErrNotLocalVerifiedOriginal, short(in.ObjectHash), in.Observed.Size, orig.ObjectSizeBytes)
			}
			obsSHA, obsSize = &in.Observed.SHA256, &in.Observed.Size
		}
		assets, err := q.ListLocalAssetsWithOriginal(ctx, in.ObjectHash)
		if err != nil {
			return fmt.Errorf("storage: local assets of %s: %w", short(in.ObjectHash), err)
		}
		if len(assets) == 0 {
			return fmt.Errorf("%w: %s is not the original of a local asset", ErrNotLocalVerifiedOriginal, short(in.ObjectHash))
		}
		candidates := in.Candidates
		if candidates == nil {
			candidates = []string{}
		}
		row, err := q.InsertFormatIdentification(ctx, InsertFormatIdentificationParams{
			ObjectHash: in.ObjectHash, ObservedSha256: obsSHA, ObservedSizeBytes: obsSize,
			ObservedGeneration: orig.Generation, Tool: in.Tool, ToolVersion: in.ToolVersion,
			Fingerprint: in.Fingerprint, SignatureSha256: in.SignatureSHA256, Outcome: in.Outcome, Reason: in.Reason,
			Puid: optional(in.PUID), FormatName: optional(in.FormatName), FormatVersion: optional(in.FormatVersion),
			Mime: optional(in.MIME), Basis: optional(in.Basis), CandidatePuids: candidates,
			ObservedAt: pgtype.Timestamptz{Time: in.ObservedAt.UTC(), Valid: true},
		})
		switch {
		case err == nil:
			out.Recorded = true
		case errors.Is(err, pgx.ErrNoRows):
			// A terminal result for this fingerprint is already there:
			// it stays, whatever this attempt says.
			row, err = q.GetFormatIdentificationResult(ctx, GetFormatIdentificationResultParams{
				ObjectHash: in.ObjectHash, Fingerprint: in.Fingerprint})
			if err != nil {
				return fmt.Errorf("storage: read existing identification of %s: %w", short(in.ObjectHash), err)
			}
		default:
			return fmt.Errorf("storage: record identification of %s: %w", short(in.ObjectHash), err)
		}
		out.ID, out.Outcome, out.Reason = uuid.UUID(row.ID.Bytes), row.Outcome, row.Reason
		if row.Puid != nil {
			out.PUID = *row.Puid
		}
		if row.Outcome == formatid.Identified {
			for _, a := range assets {
				n, err := q.InsertFormatIdentificationEvent(ctx, InsertFormatIdentificationEventParams{
					AssetID: a, IdentificationID: row.ID})
				if err != nil {
					return fmt.Errorf("storage: format-identification event: %w", err)
				}
				out.Events += n
			}
		}
		if formatIDHook != nil {
			return formatIDHook(ctx)
		}
		return nil
	})
	if err != nil {
		return FormatIdentificationRecord{}, err
	}
	return out, nil
}

// FormatIdentificationHistory returns an object's identification
// attempts, oldest first.
func (s *Service) FormatIdentificationHistory(ctx context.Context, objectHash string) ([]StorageFormatIdentification, error) {
	return New(s.Pool).ListFormatIdentifications(ctx, objectHash)
}

// EnsureFormatIdentificationEvents reuses the stored terminal result for
// (objectHash, fingerprint) without observing anything: if it is
// identified, every local asset that now has the object as an original
// and lacks its event gets one. found reports whether a stored result
// exists; nothing is written for any other outcome.
func (s *Service) EnsureFormatIdentificationEvents(ctx context.Context, objectHash, fingerprint string) (rec FormatIdentificationRecord, found bool, err error) {
	err = pgx.BeginFunc(ctx, s.Pool, func(tx pgx.Tx) error {
		rec, found = FormatIdentificationRecord{}, false
		q := New(tx)
		row, err := q.GetFormatIdentificationResult(ctx, GetFormatIdentificationResultParams{ObjectHash: objectHash, Fingerprint: fingerprint})
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("storage: read identification of %s: %w", short(objectHash), err)
		}
		found = true
		rec.ID, rec.Outcome, rec.Reason = uuid.UUID(row.ID.Bytes), row.Outcome, row.Reason
		if row.Puid != nil {
			rec.PUID = *row.Puid
		}
		if row.Outcome != formatid.Identified {
			return nil
		}
		assets, err := q.ListLocalAssetsWithOriginal(ctx, objectHash)
		if err != nil {
			return fmt.Errorf("storage: local assets of %s: %w", short(objectHash), err)
		}
		for _, a := range assets {
			n, err := q.InsertFormatIdentificationEvent(ctx, InsertFormatIdentificationEventParams{AssetID: a, IdentificationID: row.ID})
			if err != nil {
				return fmt.Errorf("storage: format-identification event: %w", err)
			}
			rec.Events += n
		}
		return nil
	})
	if err != nil {
		return FormatIdentificationRecord{}, false, err
	}
	return rec, found, nil
}
