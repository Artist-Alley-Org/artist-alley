// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

package assets

// Operator reconcile request for one terminal draft (#1639, first slice).
//
// A local asset whose processing ended (processing_status ready or failed)
// asks for a version reconcile in the same statement (migration 00085), and
// the asset.version_reconcile job seals its current draft. If that job is
// gone, failed, or was left pending with its attempts used up (the lease
// watchdog before #1639's fix could leave such a row, and while it holds
// the in-flight key every later request coalesces into it), nothing seals
// the draft. TerminalDraftReconcileRequest lets an operator inspect that
// state for one asset and, on request, ask for the reconcile again.
//
// It changes nothing else: it never sets processing_status, never seals,
// never touches a version, its files or its pins, and sends nothing to a
// peer. The ordinary reconcile worker verifies the bytes, seals and
// announces (VersionReconciler). A draft whose processing never ended
// (pending, processing) is refused here; it needs a fence on the preview
// job, which is a later slice.
//
// One transaction:
//
//  1. the asset row, then its current version row, FOR UPDATE: the order
//     VersionReconciler and asset_version_seal use;
//  2. the draft must be the asset's current, latest, unsealed version of a
//     local, live asset in a terminal processing state, with the version's
//     original equal to the asset's bytes, pinned to the version and
//     stored with a verified digest of exactly that hash and size (what
//     asset_version_seal itself requires);
//  3. a transaction advisory lock on the object hash. It serialises
//     operator requests for the same bytes (two operators, or two assets
//     sharing them) and nothing else: the database triggers that request
//     reconciles and the job workers do not take it. Against those, the
//     safety net is the jobs table's in-flight key coalescing and the
//     guarded updates below;
//  4. one aggregate over the hash's current local asset.version_reconcile
//     rows (pending or running, this instance's origin, this object_hash in
//     the payload), however many there are; no row is collected. The
//     registered handler runs such a row whatever its idempotency key, so
//     ANY running row, and any pending row a claim can still take (now or
//     once scheduled_for passes), means a reconcile will happen and the
//     request is refused as not needed. A running row whose lease expired
//     is the lease watchdog's to resolve. The same aggregate counts the
//     retirable rows: pending, attempts used up (no claim can take them),
//     and a key of exactly the shape asset_version_reconcile_enqueue writes
//     ("version-reconcile:<hash>", then zero to eight ":after:<uuid>").
//     Exhausted rows with no key or any other key cannot run and do not
//     hold the function's key: they neither block nor are touched;
//  5. on apply only: one UPDATE that repeats every step 4 predicate marks
//     the retirable rows failed with finished_at and a bounded reason, and
//     the number it changed is what is reported. The request is then made
//     with asset_version_reconcile_enqueue, the function the triggers use,
//     and the row it leaves must be a local, claimable pending row for
//     these bytes; if another row (another origin's, say) holds the key
//     and absorbed the request, everything is rolled back and the request
//     is refused as request_blocked.
//
// A dry run takes the same locks and rolls back. Any error rolls back the
// whole transaction, so a retire is never kept without its request.

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Terminal draft reconcile outcomes. TerminalDraftEligible means a request
// can be (or, on apply, was) made; every other value is a refusal and
// nothing was written.
const (
	TerminalDraftEligible              = "eligible"
	TerminalDraftAssetNotFound         = "asset_not_found"
	TerminalDraftAssetRemote           = "asset_remote"
	TerminalDraftAssetDeleted          = "asset_deleted"
	TerminalDraftNoCurrentVersion      = "no_current_version"
	TerminalDraftVersionMismatch       = "version_mismatch"
	TerminalDraftAlreadySealed         = "already_sealed"
	TerminalDraftNotLatest             = "not_latest_version"
	TerminalDraftProcessingNotTerminal = "processing_not_terminal"
	TerminalDraftOriginalHashMismatch  = "original_hash_mismatch"
	TerminalDraftOriginalNotPinned     = "original_not_pinned"
	TerminalDraftOriginalUnverified    = "original_unverified"
	TerminalDraftReconcileRunning      = "reconcile_running"
	TerminalDraftReconcilePending      = "reconcile_pending"
	TerminalDraftReconcileScheduled    = "reconcile_scheduled"
	TerminalDraftRequestBlocked        = "request_blocked"
)

const (
	// terminalDraftRetireNote is appended to the last_error of a retired
	// row, after the existing error cut to terminalDraftKeepError characters.
	terminalDraftRetireNote = " [retired by aa reconcile-asset-versions: pending with no attempts left, so no claim could run it]"
	terminalDraftKeepError  = 1000
	// terminalDraftKeyPattern is asset_version_reconcile_enqueue's key
	// shape for one hash (format with the hash; hashes are lowercase hex):
	// the root key, then zero to eight ":after:<job uuid>".
	terminalDraftKeyPattern = `^version-reconcile:%s(:after:[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}){0,8}$`
)

// TerminalDraftReconcile is what TerminalDraftReconcileRequest found and did.
type TerminalDraftReconcile struct {
	// VersionID is the asset's current version as found (nil when it has none).
	VersionID        *uuid.UUID
	VersionNumber    int64
	OriginalHash     string
	ProcessingStatus string
	Outcome          string // TerminalDraftEligible or a refusal
	Detail           string
	// Retired is how many exhausted rows an apply marked failed; on an
	// eligible dry run, how many it would mark. Zero on a refusal.
	Retired int64
	// RequestedJobID is set only when the request was made and committed.
	RequestedJobID *uuid.UUID
}

// TerminalDraftReconcileRequest inspects, and with apply requests a
// reconcile for, the current draft of one local asset whose processing
// ended. A dry run (apply false) needs only assetID; apply requires
// expectedVersion, which must be the asset's current version when the
// transaction locks it. See the file header for every rule.
func TerminalDraftReconcileRequest(ctx context.Context, pool *pgxpool.Pool, assetID uuid.UUID, expectedVersion *uuid.UUID, apply bool) (*TerminalDraftReconcile, error) {
	if apply && expectedVersion == nil {
		return nil, errors.New("terminal draft reconcile: applying needs the expected version id")
	}
	res := &TerminalDraftReconcile{}
	tx, err := pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()

	if err := terminalDraftCheck(ctx, tx, assetID, expectedVersion, res); err != nil {
		return nil, err
	}
	if res.Outcome != TerminalDraftEligible || !apply {
		return res, nil // refused, or a dry run: the deferred rollback releases the locks
	}
	keyPattern := fmt.Sprintf(terminalDraftKeyPattern, res.OriginalHash)

	tag, err := tx.Exec(ctx, `UPDATE jobs
		   SET status = 'failed', finished_at = now(),
		       last_error = left(COALESCE(last_error, ''), $3) || $4
		 WHERE type = 'asset.version_reconcile' AND origin_server_id IS NULL
		   AND payload->>'object_hash' = $1 AND idempotency_key ~ $2
		   AND status = 'pending' AND attempts >= max_attempts`,
		res.OriginalHash, keyPattern, terminalDraftKeepError, terminalDraftRetireNote)
	if err != nil {
		return nil, fmt.Errorf("terminal draft reconcile: retire exhausted rows: %w", err)
	}
	res.Retired = tag.RowsAffected()
	if _, err := tx.Exec(ctx, `SELECT asset_version_reconcile_enqueue($1)`, res.OriginalHash); err != nil {
		return nil, fmt.Errorf("terminal draft reconcile: request: %w", err)
	}
	// The request must have left a row the reconcile worker can claim.
	var job uuid.UUID
	err = tx.QueryRow(ctx, `SELECT id FROM jobs
		 WHERE type = 'asset.version_reconcile' AND origin_server_id IS NULL AND status = 'pending'
		   AND payload->>'object_hash' = $1 AND idempotency_key ~ $2
		   AND attempts < max_attempts AND (scheduled_for IS NULL OR scheduled_for <= now())
		 ORDER BY enqueued_at DESC, id LIMIT 1`,
		res.OriginalHash, keyPattern).Scan(&job)
	if errors.Is(err, pgx.ErrNoRows) {
		// Another row holds the in-flight key (not local work for these
		// bytes, so step 4 did not see it) and absorbed the request.
		var holder uuid.UUID
		var origin *uuid.UUID
		var status string
		if herr := tx.QueryRow(ctx, `SELECT id, origin_server_id, status FROM jobs
			 WHERE type = 'asset.version_reconcile' AND idempotency_key = 'version-reconcile:' || $1::text
			   AND status IN ('pending', 'running') LIMIT 1`, res.OriginalHash).Scan(&holder, &origin, &status); herr == nil {
			who := "local"
			if origin != nil {
				who = "origin " + origin.String()
			}
			res.Detail = fmt.Sprintf("job %s (%s, %s) holds this request's key, so nothing new was queued; nothing was changed", holder, who, status)
		} else {
			res.Detail = "the request left no claimable job for these bytes; nothing was changed"
		}
		res.Outcome, res.Retired = TerminalDraftRequestBlocked, 0
		return res, nil
	}
	if err != nil {
		return nil, fmt.Errorf("terminal draft reconcile: read the requested job: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("terminal draft reconcile: commit: %w", err)
	}
	res.RequestedJobID = &job
	return res, nil
}

// terminalDraftCheck takes the locks and fills res.Outcome (and, when
// eligible, res.Retired with how many rows an apply would retire).
func terminalDraftCheck(ctx context.Context, tx pgx.Tx, assetID uuid.UUID, expectedVersion *uuid.UUID, res *TerminalDraftReconcile) error {
	var (
		remote, deleted bool
		current         *uuid.UUID
		fileHash        *string
	)
	err := tx.QueryRow(ctx, `SELECT origin_server_id IS NOT NULL, deleted_at IS NOT NULL, current_version_id, file_hash, processing_status
		FROM assets WHERE id = $1 FOR UPDATE`, assetID).Scan(&remote, &deleted, &current, &fileHash, &res.ProcessingStatus)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		res.Outcome, res.Detail = TerminalDraftAssetNotFound, "no asset with this id"
		return nil
	case err != nil:
		return fmt.Errorf("terminal draft reconcile: lock the asset: %w", err)
	}
	res.VersionID = current
	switch {
	case remote:
		res.Outcome, res.Detail = TerminalDraftAssetRemote, "a remote asset is versioned by its origin"
		return nil
	case deleted:
		res.Outcome, res.Detail = TerminalDraftAssetDeleted, "the asset is deleted; restore it first"
		return nil
	case current == nil || fileHash == nil:
		res.Outcome, res.Detail = TerminalDraftNoCurrentVersion, "the asset has no bytes and no version"
		return nil
	case expectedVersion != nil && *expectedVersion != *current:
		res.Outcome, res.Detail = TerminalDraftVersionMismatch, "the named version is not the asset's current version"
		return nil
	}

	var (
		sealed, later bool
		size          int64
	)
	if err := tx.QueryRow(ctx, `SELECT number, original_hash, original_size_bytes, sealed_at IS NOT NULL,
		       EXISTS (SELECT 1 FROM asset_versions l WHERE l.asset_id = v.asset_id AND l.number > v.number)
		  FROM asset_versions v WHERE v.id = $1 AND v.asset_id = $2 FOR UPDATE`, *current, assetID).
		Scan(&res.VersionNumber, &res.OriginalHash, &size, &sealed, &later); err != nil {
		return fmt.Errorf("terminal draft reconcile: lock the version: %w", err)
	}
	switch {
	case sealed:
		res.Outcome, res.Detail = TerminalDraftAlreadySealed, "the current version is already sealed"
		return nil
	case later:
		res.Outcome, res.Detail = TerminalDraftNotLatest, "a later version exists; only the latest version is ever sealed"
		return nil
	case res.ProcessingStatus != "ready" && res.ProcessingStatus != "failed":
		res.Outcome = TerminalDraftProcessingNotTerminal
		res.Detail = "processing is " + res.ProcessingStatus + "; only a draft whose processing ended (ready or failed) is handled here"
		return nil
	case res.OriginalHash != *fileHash:
		res.Outcome, res.Detail = TerminalDraftOriginalHashMismatch, "the version's original is not the asset's current bytes"
		return nil
	}

	var pinned, verified bool
	if err := tx.QueryRow(ctx, `SELECT
		EXISTS (SELECT 1 FROM storage_pins WHERE object_hash = $1 AND pin_subject_type = 'asset_version' AND pin_subject_id = $2),
		EXISTS (SELECT 1 FROM storage_variants WHERE object_hash = $1 AND variant_key = 'original'
		         AND fixity_status = 'verified' AND content_sha256 = $1 AND content_size_bytes = $3)`,
		res.OriginalHash, current.String(), size).Scan(&pinned, &verified); err != nil {
		return fmt.Errorf("terminal draft reconcile: original: %w", err)
	}
	switch {
	case !pinned:
		res.Outcome, res.Detail = TerminalDraftOriginalNotPinned, "the original is not pinned to this version"
		return nil
	case !verified:
		res.Outcome, res.Detail = TerminalDraftOriginalUnverified,
			"the original has no verified digest of exactly this hash and size; run aa backfill-variant-digests first"
		return nil
	}

	// Serialise operator requests for these bytes (see the file header for
	// what this lock does not cover).
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('asset.version_reconcile:' || $1::text, 0))`, res.OriginalHash); err != nil {
		return fmt.Errorf("terminal draft reconcile: lock the hash: %w", err)
	}
	// One aggregate over every current local reconcile row for the bytes.
	// A NULL key fails the ~ test, so such a row is never counted retirable.
	var running, claimable, scheduled int64
	if err := tx.QueryRow(ctx, `SELECT
		       count(*) FILTER (WHERE status = 'running'),
		       count(*) FILTER (WHERE status = 'pending' AND attempts < max_attempts
		                          AND (scheduled_for IS NULL OR scheduled_for <= now())),
		       count(*) FILTER (WHERE status = 'pending' AND attempts < max_attempts
		                          AND scheduled_for > now()),
		       count(*) FILTER (WHERE status = 'pending' AND attempts >= max_attempts
		                          AND idempotency_key ~ $2)
		  FROM jobs
		 WHERE type = 'asset.version_reconcile' AND origin_server_id IS NULL
		   AND payload->>'object_hash' = $1 AND status IN ('pending', 'running')`,
		res.OriginalHash, fmt.Sprintf(terminalDraftKeyPattern, res.OriginalHash)).
		Scan(&running, &claimable, &scheduled, &res.Retired); err != nil {
		return fmt.Errorf("terminal draft reconcile: read the queue: %w", err)
	}
	switch {
	case running > 0:
		res.Outcome, res.Detail = TerminalDraftReconcileRunning,
			"a reconcile job for these bytes is running (a lapsed lease is the lease watchdog's to resolve)"
	case claimable > 0:
		res.Outcome, res.Detail = TerminalDraftReconcilePending, "a reconcile job for these bytes is already queued"
	case scheduled > 0:
		res.Outcome, res.Detail = TerminalDraftReconcileScheduled, "a reconcile job for these bytes is scheduled to run later"
	default:
		res.Outcome, res.Detail = TerminalDraftEligible, "no reconcile job for these bytes can run"
		return nil
	}
	res.Retired = 0
	return nil
}
