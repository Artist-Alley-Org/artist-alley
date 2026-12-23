// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

package preview

// The one way a preview job moves its asset's processing state (#1639).
//
// processing_status is what requests a version's seal and announcement
// (migration 00085: ready or failed asks for asset.version_reconcile), so
// a write from the wrong job is not cosmetic. Before #1639 the three
// transitions were guarded by the asset id and the bytes alone. Two gaps
// followed:
//
//   - a job queued for version 1 could finish version 3 when version 3
//     holds the same bytes again (A to B to A);
//   - a job whose lease had expired, or whose row had moved to another
//     claim, could still write before its worker noticed: the worker only
//     cancels the handler at its next heartbeat.
//
// setProcessingState closes both in one transaction:
//
//  1. LockPreviewJobClaim holds the job row's claim (FOR SHARE). The claim
//     must be the queue's own (jobs.Claim.Fence), still running under the
//     same worker id, attempt and claim time, with a lease the wall clock
//     (clock_timestamp(), not the transaction's fixed now()) has not passed.
//     The watchdog, a requeue, a completion and a new claim all UPDATE
//     that row, so each waits for this transaction rather than
//     interleaving with it.
//  2. LockAssetForPreviewState locks the asset row. A replacement locks it
//     first too, so after this no version can be added or made current
//     until the transition commits.
//  3. The Mark* statement writes only for the payload's version while it
//     is the asset's current one (a payload without a version: only when
//     the bytes are unambiguous), and repeats the live-claim check, lease
//     included, against the wall clock in the same statement. A transition
//     that waited on the asset row past its lease therefore writes
//     nothing (claim_not_live), even though the claim row is still locked
//     and unchanged.
//
// Lock order: job row, then asset row. Nothing locks an asset row and
// then a preview job row (replacement inserts new job rows; the
// reconciler and the terminal-draft request touch only reconcile rows),
// so the order cannot deadlock against them.
//
// A refusal writes nothing: the status, timestamps, attempts, pins and
// versions are unchanged and no reconcile is requested. The job itself
// still finishes the way its handler decides.

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/assets"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/jobs"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/preview/dispatch"
)

// processingState is a transition a preview job may make.
type processingState int

const (
	stateProcessing processingState = iota
	stateReady
	stateFailed
)

func (s processingState) String() string {
	switch s {
	case stateProcessing:
		return "processing"
	case stateReady:
		return "ready"
	case stateFailed:
		return "failed"
	}
	return "unknown"
}

// Refusal reasons. Each one means nothing was written.
const (
	// The Claim was not made by the queue, so there is no claim to
	// check. Production claims always carry one; refused, never bypassed.
	refusedNoClaimFence = "no_claim_fence"
	// The claim is not the job row's live one (expired lease, requeued,
	// completed, failed, or claimed again).
	refusedClaimNotLive  = "claim_not_live"
	refusedAssetNotFound = "asset_not_found"
	// The asset no longer holds the job's bytes.
	refusedBytesReplaced = "bytes_replaced"
	// The job names a version that is not the asset's current one.
	refusedVersionNotCurrent = "version_not_current"
	// A job without a version, for bytes more than one version of the
	// asset holds (A to B to A): which draft it was for is unknown.
	refusedLegacyAmbiguous = "legacy_ambiguous"
	// A job without a version, for an asset whose versions do not bind
	// these bytes to its current one.
	refusedLegacyUnbound = "legacy_unbound"
	// MarkAssetProcessing on an asset that is already ready: the same
	// no-op it always was (a re-render of a ready asset).
	refusedAlreadyReady = "already_ready"
)

// stateRefusal is a known refusal: the transition was not applied and
// nothing was written. Any other error from setProcessingState is a
// database or context failure.
type stateRefusal struct {
	reason string
}

func (r *stateRefusal) Error() string {
	return "preview: processing-state transition refused: " + r.reason
}

// setProcessingState applies one transition for job's claim and
// payload p. nil: applied. *stateRefusal: refused, nothing written. Any
// other error: the transition could not be attempted or finished
// (rolled back).
func setProcessingState(ctx context.Context, pool *pgxpool.Pool, job *jobs.Claim, p dispatch.Payload, to processingState, msg string) error {
	fence, ok := job.Fence()
	if !ok {
		return &stateRefusal{reason: refusedNoClaimFence}
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("preview: begin processing-state transition: %w", err)
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	q := assets.New(tx)

	claim := assets.LockPreviewJobClaimParams{
		JobID:     pgtype.UUID{Bytes: fence.JobID, Valid: true},
		ClaimedBy: fence.ClaimedBy,
		Attempt:   fence.Attempt,
		ClaimedAt: pgtype.Timestamptz{Time: fence.ClaimedAt, Valid: true},
	}
	if _, err := q.LockPreviewJobClaim(ctx, claim); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return &stateRefusal{reason: refusedClaimNotLive}
		}
		return fmt.Errorf("preview: lock job claim: %w", err)
	}
	assetID := pgtype.UUID{Bytes: p.AssetID, Valid: true}
	if _, err := q.LockAssetForPreviewState(ctx, assetID); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return &stateRefusal{reason: refusedAssetNotFound}
		}
		return fmt.Errorf("preview: lock asset: %w", err)
	}

	version := pgtype.UUID{}
	if p.VersionID != nil {
		version = pgtype.UUID{Bytes: *p.VersionID, Valid: true}
	}
	var n int64
	switch to {
	case stateProcessing:
		n, err = q.MarkAssetProcessing(ctx, assets.MarkAssetProcessingParams{
			ID: assetID, FileHash: p.FileHash, VersionID: version,
			JobID: claim.JobID, ClaimedBy: claim.ClaimedBy, Attempt: claim.Attempt, ClaimedAt: claim.ClaimedAt,
		})
	case stateReady:
		n, err = q.MarkAssetReady(ctx, assets.MarkAssetReadyParams{
			ID: assetID, FileHash: p.FileHash, VersionID: version,
			JobID: claim.JobID, ClaimedBy: claim.ClaimedBy, Attempt: claim.Attempt, ClaimedAt: claim.ClaimedAt,
		})
	case stateFailed:
		n, err = q.MarkAssetFailed(ctx, assets.MarkAssetFailedParams{
			ID: assetID, FileHash: p.FileHash, VersionID: version, ProcessingError: msg,
			JobID: claim.JobID, ClaimedBy: claim.ClaimedBy, Attempt: claim.Attempt, ClaimedAt: claim.ClaimedAt,
		})
	default:
		return fmt.Errorf("preview: unknown processing state %d", to)
	}
	if err != nil {
		return fmt.Errorf("preview: mark %s: %w", to, err)
	}
	if n == 1 {
		if err := tx.Commit(ctx); err != nil {
			return fmt.Errorf("preview: commit processing-state transition: %w", err)
		}
		return nil
	}

	// Matched nothing: say why, under the same locks, and write nothing.
	why, err := q.ExplainPreviewStateRefusal(ctx, assets.ExplainPreviewStateRefusalParams{ID: assetID, FileHash: p.FileHash})
	if err != nil {
		return fmt.Errorf("preview: explain refused transition: %w", err)
	}
	return &stateRefusal{reason: refusalReason(why, p, to)}
}

// refusalReason names why a transition the locks admitted matched no row.
func refusalReason(why assets.ExplainPreviewStateRefusalRow, p dispatch.Payload, to processingState) string {
	switch {
	case why.FileHash == nil || *why.FileHash != p.FileHash:
		return refusedBytesReplaced
	case p.VersionID != nil && (!why.CurrentVersionID.Valid || uuid.UUID(why.CurrentVersionID.Bytes) != *p.VersionID):
		return refusedVersionNotCurrent
	case p.VersionID == nil && why.VersionsWithHash > 1:
		return refusedLegacyAmbiguous
	case p.VersionID == nil && why.Versions > 0 && why.VersionsWithHash != 1:
		return refusedLegacyUnbound
	case to == stateProcessing && why.ProcessingStatus == "ready":
		return refusedAlreadyReady
	}
	// The bindings hold and the locks are still held, so what matched
	// nothing is the claim check repeated in the write: in practice the
	// lease ran out while the transition waited for the asset row.
	return refusedClaimNotLive
}

// markProcessingState is the handlers' entry point: it applies the
// transition and logs what happened under the handler's own event names
// (preview.<kind>.mark_<state>_failed for a failure to write, as
// before; preview.<kind>.mark_<state>_refused for a refusal). The
// already-ready no-op stays silent, as it always was.
func markProcessingState(ctx context.Context, pool *pgxpool.Pool, logger *slog.Logger, kind string, job *jobs.Claim, p dispatch.Payload, to processingState, msg string) {
	err := setProcessingState(ctx, pool, job, p, to, msg)
	if err == nil {
		return
	}
	var refusal *stateRefusal
	if errors.As(err, &refusal) {
		if refusal.reason == refusedAlreadyReady {
			return
		}
		attrs := []slog.Attr{
			slog.String("asset_id", p.AssetID.String()),
			slog.String("reason", refusal.reason),
		}
		if job != nil {
			attrs = append(attrs, slog.String("job_id", job.ID.String()))
		}
		if p.VersionID != nil {
			attrs = append(attrs, slog.String("version_id", p.VersionID.String()))
		}
		logAttrs(logger, ctx, slog.LevelWarn, "preview."+kind+".mark_"+to.String()+"_refused", attrs...)
		return
	}
	logAttrs(logger, ctx, slog.LevelWarn, "preview."+kind+".mark_"+to.String()+"_failed",
		slog.String("asset_id", p.AssetID.String()),
		slog.String("err", err.Error()))
}
