// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

package assets

// Operator preview retry for one draft whose processing never ended
// (#1639, second slice; `aa reconcile-asset-versions -asset ... -preview-retry`).
//
// A local asset's current draft is sealed (and announced) only after its
// preview processing ends: processing_status ready or failed requests the
// reconcile (migration 00085). When that processing never ends (its
// terminal preview job is missing, failed, cancelled, exhausted, or done
// while the asset still says pending or processing) nothing will ever end
// it. PreviewRetryRequest lets an operator inspect that state for one
// asset and, on request, queue the asset's preview plan again for the
// current version. The preview jobs it queues carry the version id, so
// under the processing-state fence (preview.setProcessingState) only they,
// and only while they hold a live claim, can move the draft's state.
//
// It never sets processing_status, never seals or announces, never moves
// the asset's current version or files, and never touches stored bytes or
// the outbox. The ordinary preview worker renders, the ordinary reconcile
// worker verifies, seals and announces.
//
// One transaction:
//
//  1. the asset row, then its current version row, FOR UPDATE: the order
//     VersionReconciler, asset_version_seal and TerminalDraftReconcileRequest
//     use;
//  2. the draft must be the asset's current, latest, unsealed version of a
//     local, live asset whose processing has not ended (pending or
//     processing), with the version's original equal to the asset's bytes,
//     of positive recorded size, pinned to the version and stored with a
//     verified digest of exactly that hash and size;
//  3. a transaction advisory lock on the version: it serialises operator
//     requests for the same draft;
//  4. the preview plan for the asset's extension (dispatch.PlanForExt: one
//     job, or video's poster and full ladder) and, per step, every local
//     row of that type for this asset and these bytes that belongs to this
//     version: its payload names the version, or names none while exactly
//     one of the asset's versions holds these bytes (a row queued before
//     version ids existed). Rows for an earlier version, ambiguous legacy
//     rows (two versions holding the same bytes) and rows from another
//     origin never stand in for this version's work. The same statement
//     (one snapshot) reads the row holding the version's retry key for the
//     type, if any. The rows are only read, never locked: a preview worker
//     holds its job row before it locks the asset (the processing-state
//     fence), so locking a job row here, under the asset lock, could
//     deadlock against it. Every row is classified by the database's wall
//     clock (clock_timestamp()): a running row is a live claim only while
//     its lease is in the future;
//  5. the terminal driver is the step dispatch.JobTypeForExt names (for
//     video, the full ladder, not the poster). A live claim, a running
//     row whose lease has expired (the lease watchdog's), a claimable
//     pending row or a scheduled one means the work will still happen, and
//     the request is refused as not needed. A live claim older than the
//     overdue bound is reported overdue and still protected. Missing work,
//     and only failed, cancelled, exhausted or done rows, make the draft
//     eligible: a done row while the draft is still nonterminal proves
//     nothing about its files;
//  6. on apply only, every step without active work of its own is queued
//     with the plan's priority, this version in the payload and the key
//     "preview-retry:<version>" (unique per type while in flight), so
//     concurrent callers, restarts and repeated applies queue one job per
//     version and type. A key held by a row that is not this version's
//     local work is refused (retry_key_conflict) and never reused or
//     changed; this version's own exhausted retry row is retired (failed)
//     and replaced. An insert that meets a row that took the key after it
//     was read reuses it only when it is this version's runnable work
//     (queued, scheduled or a live claim); a running row whose lease is
//     absent or expired is the watchdog's (lease_expired), and any other
//     holder refuses the request (retry_key_holder_changed). Steps with
//     active work keep it. The queue writes run in a savepoint; the
//     request is recorded in audit_events in the same transaction, and an
//     audit failure rolls everything back.
//
// A refused apply keeps no queue write: the savepoint is rolled back and
// the result names no requested, absorbed or retired row. A stable refusal
// (the original is unverified, unpinned, not the version's bytes, or has
// no positive size; the retry key is held by another's row or changed
// under the request) is then recorded once per version and reason, in the
// same transaction and under the same locks, so concurrent attempts record
// it once and a repeated attempt adds nothing. Any other refusal writes
// nothing.
//
// A dry run takes the same locks and rolls back.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/audit"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/jobs"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/preview/dispatch"
)

// Preview retry outcomes. PreviewRetryEligible means a retry can be (or, on
// apply, was) requested; every other value is a refusal.
const (
	PreviewRetryEligible             = "eligible"
	PreviewRetryAssetNotFound        = TerminalDraftAssetNotFound
	PreviewRetryAssetRemote          = TerminalDraftAssetRemote
	PreviewRetryAssetDeleted         = TerminalDraftAssetDeleted
	PreviewRetryNoCurrentVersion     = TerminalDraftNoCurrentVersion
	PreviewRetryVersionMismatch      = TerminalDraftVersionMismatch
	PreviewRetryAlreadySealed        = TerminalDraftAlreadySealed
	PreviewRetryNotLatest            = TerminalDraftNotLatest
	PreviewRetryOriginalHashMismatch = TerminalDraftOriginalHashMismatch
	PreviewRetryOriginalNotPinned    = TerminalDraftOriginalNotPinned
	PreviewRetryOriginalUnverified   = TerminalDraftOriginalUnverified
	PreviewRetryOriginalSizeInvalid  = "original_size_invalid"
	PreviewRetryProcessingEnded      = "processing_ended"
	PreviewRetryNoPreview            = "no_preview"
	PreviewRetryLiveClaim            = "live_claim"
	PreviewRetryLeaseExpired         = "lease_expired"
	PreviewRetryQueued               = "queued"
	PreviewRetryScheduled            = "scheduled"
	// The version's retry key for a step is held by a row that is not this
	// asset version's local work (another origin, asset, version or bytes):
	// refused, recorded once, and the row is left as it is.
	PreviewRetryKeyConflict = "retry_key_conflict"
	// The exhausted row holding the key could not be retired, or the key was
	// taken while the request ran: nothing was queued, recorded once.
	PreviewRetryKeyHolderChanged = "retry_key_holder_changed"
	// Every step to queue already had this version's runnable retry row:
	// nothing new, nothing recorded.
	PreviewRetryAlreadyRequested = "already_requested"
)

// Per-step states, from the most active row of the step's type.
const (
	PreviewStepLive      = "live_claim"
	PreviewStepExpired   = "lease_expired"
	PreviewStepQueued    = "queued"
	PreviewStepScheduled = "scheduled"
	PreviewStepExhausted = "exhausted"
	PreviewStepFailed    = "failed"
	PreviewStepCancelled = "cancelled"
	PreviewStepDone      = "done"
	PreviewStepMissing   = "missing"
)

// DefaultPreviewOverdue is the overdue bound when the operator gives none:
// the longest preview handler's own job limit (preview.video's two hours).
// It only labels a live claim; it never makes one eligible.
const DefaultPreviewOverdue = 2 * time.Hour

// previewRetryKey is the idempotency key of a retry job for a version; the
// jobs table's partial unique index makes it unique per type while in flight.
func previewRetryKey(version uuid.UUID) string { return "preview-retry:" + version.String() }

// PreviewRetryStep is one step of the preview plan as found and, on apply,
// what was done with it.
type PreviewRetryStep struct {
	Type     jobs.JobType `json:"type"`
	Driver   bool         `json:"driver"`
	State    string       `json:"state"`
	Overdue  bool         `json:"overdue,omitempty"`
	JobIDs   []uuid.UUID  `json:"job_ids,omitempty"` // this version's rows of the type, newest first
	Action   string       `json:"action,omitempty"`  // "queue" or "keep" (eligible drafts only)
	Priority int          `json:"priority"`
	// RequestedJobID is set on apply: the queued row, or (Absorbed) this
	// version's runnable retry row already holding the key.
	RequestedJobID *uuid.UUID `json:"requested_job_id,omitempty"`
	Absorbed       bool       `json:"absorbed,omitempty"`
	// RetiredJobID is this version's exhausted retry row that held the key
	// and was marked failed so a runnable row could take it.
	RetiredJobID *uuid.UUID `json:"retired_job_id,omitempty"`

	// keyHolder is the in-flight row holding the version's retry key for
	// the type, read with the step's rows.
	keyHolder *retryKeyHolder
}

// PreviewRetry is what PreviewRetryRequest found and did.
type PreviewRetry struct {
	VersionID        *uuid.UUID
	VersionNumber    int64
	OriginalHash     string
	Extension        string
	ProcessingStatus string
	Outcome          string
	Detail           string
	Steps            []PreviewRetryStep
	// Requested is true only when the request was made and committed.
	Requested bool
	// AuditEventID is the audit row written in the same transaction: the
	// request, or a stable refusal recorded for the first time.
	AuditEventID *uuid.UUID
}

// PreviewRetryRequest inspects, and with apply requests a preview retry
// for, the current draft of one local asset whose processing has not
// ended. A dry run needs only assetID; apply requires expectedVersion. A
// non-positive overdue uses DefaultPreviewOverdue. actor is the operator's
// user ref for the audit row, nil when the CLI runs without one.
func PreviewRetryRequest(ctx context.Context, pool *pgxpool.Pool, assetID uuid.UUID, expectedVersion *uuid.UUID, apply bool, overdue time.Duration, actor *int64) (*PreviewRetry, error) {
	if apply && expectedVersion == nil {
		return nil, errors.New("preview retry: applying needs the expected version id")
	}
	if overdue <= 0 {
		overdue = DefaultPreviewOverdue
	}
	res := &PreviewRetry{}
	tx, err := pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()

	if err := previewRetryCheck(ctx, tx, assetID, expectedVersion, overdue, res); err != nil {
		return nil, err
	}
	if !apply {
		return res, nil // a dry run: the deferred rollback releases the locks
	}
	if res.Outcome != PreviewRetryEligible {
		return refusePreviewRetry(ctx, tx, nil, assetID, res, actor, res.Outcome, res.Detail)
	}

	version := *res.VersionID
	payload, err := json.Marshal(dispatch.NewPayload(assetID, uuid.NullUUID{UUID: version, Valid: true}, res.OriginalHash, &res.Extension, false))
	if err != nil {
		return nil, err
	}
	key := previewRetryKey(version)
	bind := retryBinding{asset: assetID, hash: res.OriginalHash, version: version}

	// Every queue write runs in this savepoint. A refusal part way through
	// rolls them all back while tx keeps the asset, version and advisory
	// locks, so the refusal is decided and recorded under the request's own
	// serialisation.
	sp, err := tx.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("preview retry: savepoint for the queue writes: %w", err)
	}

	// The key's holder for each step to queue, read in the statement that
	// classified the step. A holder of exactly this version's work is one
	// of the step's own rows, so for a step to queue it is exhausted; any
	// other holder is not this version's local work and is never reused or
	// changed. The live and expired cases are decided as the fallback below
	// decides them.
	retire := map[int]uuid.UUID{}
	for i := range res.Steps {
		st := &res.Steps[i]
		h := st.keyHolder
		if st.Action != "queue" || h == nil {
			continue
		}
		switch {
		case h.mismatch != "":
			return refusePreviewRetry(ctx, tx, sp, assetID, res, actor, PreviewRetryKeyConflict,
				fmt.Sprintf("job %s holds this version's retry key for %s but %s; it is left as it is and nothing was queued", h.id, st.Type, h.mismatch))
		case h.state == PreviewStepExhausted:
			retire[i] = h.id
		case h.state == PreviewStepExpired:
			return refusePreviewRetry(ctx, tx, sp, assetID, res, actor, PreviewRetryLeaseExpired, retryKeyExpiredDetail(h, st.Type))
		default:
			// This version's own runnable retry work for the step: reuse it.
			id := h.id
			st.RequestedJobID, st.Absorbed = &id, true
		}
	}

	inserted := 0
	for i := range res.Steps {
		st := &res.Steps[i]
		if st.Action != "queue" || st.Absorbed {
			continue
		}
		if old, ok := retire[i]; ok {
			// Only this version's own exhausted retry row can match: pending
			// with no attempts left (no claim can take it), local, with this
			// key, type and binding. A running or claimable row never matches.
			tag, err := sp.Exec(ctx, `UPDATE jobs
				   SET status = 'failed', finished_at = now(),
				       last_error = left(COALESCE(last_error, ''), $7) || $8
				 WHERE id = $1 AND type = $2 AND idempotency_key = $3 AND origin_server_id IS NULL
				   AND status = 'pending' AND attempts >= max_attempts
				   AND payload->>'asset_id' = $4 AND payload->>'file_hash' = $5 AND payload->>'version_id' = $6`,
				old, string(st.Type), key, bind.asset.String(), bind.hash, bind.version.String(), terminalDraftKeepError, previewRetryRetireNote)
			if err != nil {
				return nil, fmt.Errorf("preview retry: retire %s's exhausted retry row: %w", st.Type, err)
			}
			if tag.RowsAffected() != 1 {
				return refusePreviewRetry(ctx, tx, sp, assetID, res, actor, PreviewRetryKeyHolderChanged,
					fmt.Sprintf("this version's exhausted retry row %s for %s changed before it could be retired; nothing was queued", old, st.Type))
			}
			id := old
			st.RetiredJobID = &id
		}
		var id uuid.UUID
		err := sp.QueryRow(ctx, `INSERT INTO jobs (type, payload, priority, idempotency_key)
			VALUES ($1, $2, $3, $4)
			ON CONFLICT (type, idempotency_key)
			   WHERE ((idempotency_key IS NOT NULL) AND (status = ANY (ARRAY['pending'::text, 'running'::text])))
			DO NOTHING
			RETURNING id`, string(st.Type), payload, st.Priority, key).Scan(&id)
		if errors.Is(err, pgx.ErrNoRows) {
			// The key was taken after it was read (not by another retry for
			// this version: those wait on the version's advisory lock).
			h, herr := readRetryKeyHolder(ctx, sp, st.Type, key, bind)
			if herr != nil {
				return nil, herr
			}
			switch {
			case h == nil || h.mismatch != "" || h.state == PreviewStepExhausted || st.RetiredJobID != nil:
				return refusePreviewRetry(ctx, tx, sp, assetID, res, actor, PreviewRetryKeyHolderChanged,
					fmt.Sprintf("the retry key for %s was taken while the request ran; nothing was queued", st.Type))
			case h.state == PreviewStepExpired:
				return refusePreviewRetry(ctx, tx, sp, assetID, res, actor, PreviewRetryLeaseExpired, retryKeyExpiredDetail(h, st.Type))
			}
			// Queued, scheduled or a live claim: this version's runnable work.
			hid := h.id
			st.RequestedJobID, st.Absorbed = &hid, true
			continue
		} else if err != nil {
			return nil, fmt.Errorf("preview retry: queue %s: %w", st.Type, err)
		}
		st.RequestedJobID = &id
		inserted++
	}
	if inserted == 0 {
		// Everything to queue is already queued for this version: a no-op,
		// with no new request record.
		res.Outcome = PreviewRetryAlreadyRequested
		res.Detail = "this version's retry work for every step to queue is already in flight; nothing new was queued or recorded"
		return res, nil
	}
	if err := sp.Commit(ctx); err != nil {
		return nil, fmt.Errorf("preview retry: release the queue savepoint: %w", err)
	}
	id, err := insertPreviewRetryAudit(ctx, tx, audit.EventAssetVersionPreviewRetryRequested, assetID, res, actor)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("preview retry: commit: %w", err)
	}
	res.Requested, res.AuditEventID = true, id
	return res, nil
}

// previewRetryRetireNote is appended to a retired exhausted retry row.
const previewRetryRetireNote = " [retired by aa reconcile-asset-versions -preview-retry: pending with no attempts left, so no claim could run it]"

// previewRowStateSQL classifies a jobs row by the database's wall clock
// (clock_timestamp(), not the transaction's start time): a running row is a
// live claim only while its lease is in the future; a running row with no
// lease or an expired one is the lease watchdog's.
const previewRowStateSQL = `CASE
	         WHEN status = 'running' AND lease_expires_at > clock_timestamp() THEN 'live_claim'
	         WHEN status = 'running' THEN 'lease_expired'
	         WHEN status = 'pending' AND attempts < max_attempts AND (scheduled_for IS NULL OR scheduled_for <= clock_timestamp()) THEN 'queued'
	         WHEN status = 'pending' AND attempts < max_attempts THEN 'scheduled'
	         WHEN status = 'pending' THEN 'exhausted'
	         ELSE status
	       END`

// retryBinding is the exact local work a retry row must be for.
type retryBinding struct {
	asset   uuid.UUID
	hash    string
	version uuid.UUID
}

// mismatch says why a row with this origin and payload is not exactly the
// binding's local work; "" when it is.
func (b retryBinding) mismatch(remote bool, asset, hash, version *string) string {
	switch {
	case remote:
		return "it is another origin's work"
	case asset == nil || *asset != b.asset.String():
		return "it is for another asset"
	case version == nil || *version != b.version.String():
		return "it is not bound to this version"
	case hash == nil || *hash != b.hash:
		return "it is for other bytes"
	}
	return ""
}

// retryKeyHolder is the in-flight row holding a step's retry key.
type retryKeyHolder struct {
	id       uuid.UUID
	state    string // PreviewStepLive, Expired, Queued, Scheduled or Exhausted (previewRowStateSQL)
	mismatch string // why it is not this version's local work; "" when it is
}

// retryKeyExpiredDetail: this version's retry row holds the key under a
// running claim whose lease is absent or expired.
func retryKeyExpiredDetail(h *retryKeyHolder, typ jobs.JobType) string {
	return fmt.Sprintf("this version's retry job %s for %s is running with no live lease; the lease watchdog resolves it, and nothing was queued", h.id, typ)
}

// readRetryKeyHolder reads (without locking) the pending or running row
// holding key for typ, if any: its state by the database's wall clock, and
// whether it is exactly this version's local retry work.
func readRetryKeyHolder(ctx context.Context, tx pgx.Tx, typ jobs.JobType, key string, b retryBinding) (*retryKeyHolder, error) {
	var (
		h                    retryKeyHolder
		remote               bool
		asset, hash, version *string
	)
	err := tx.QueryRow(ctx, `SELECT id, `+previewRowStateSQL+`,
		       origin_server_id IS NOT NULL, payload->>'asset_id', payload->>'file_hash', payload->>'version_id'
		  FROM jobs WHERE type = $1 AND idempotency_key = $2 AND status IN ('pending', 'running') LIMIT 1`, string(typ), key).
		Scan(&h.id, &h.state, &remote, &asset, &hash, &version)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("preview retry: read the row holding %s's key: %w", typ, err)
	}
	h.mismatch = b.mismatch(remote, asset, hash, version)
	return &h, nil
}

// refusePreviewRetry ends a refused apply with outcome and detail. The
// queue writes made in sp (nil before any) are rolled back and every
// request effect is cleared from res, so neither the result nor the record
// names a row that was not kept. A stable refusal is then recorded once
// per version and reason in tx, which still holds the asset and version
// row locks (and, past the original checks, the version's advisory lock):
// concurrent applies for the version decide and record one at a time, and
// each sees the record the one before it committed.
func refusePreviewRetry(ctx context.Context, tx, sp pgx.Tx, assetID uuid.UUID, res *PreviewRetry, actor *int64, outcome, detail string) (*PreviewRetry, error) {
	if sp != nil {
		if err := sp.Rollback(ctx); err != nil {
			return nil, fmt.Errorf("preview retry: roll back the refused request's queue writes: %w", err)
		}
	}
	for i := range res.Steps {
		res.Steps[i].RequestedJobID, res.Steps[i].Absorbed, res.Steps[i].RetiredJobID = nil, false, nil
	}
	res.Outcome, res.Detail = outcome, detail
	if !previewRetryStableRefusal(outcome) {
		return res, nil
	}
	id, err := recordPreviewRetryRefusal(ctx, tx, assetID, res, actor)
	if err != nil {
		return nil, err
	}
	if id == nil {
		return res, nil // already recorded for this version and reason
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("preview retry: commit the refusal record: %w", err)
	}
	res.AuditEventID = id
	return res, nil
}

// previewRetryStableRefusal: refusals a retry cannot outlive, recorded once.
func previewRetryStableRefusal(outcome string) bool {
	switch outcome {
	case PreviewRetryOriginalUnverified, PreviewRetryOriginalNotPinned, PreviewRetryOriginalHashMismatch, PreviewRetryOriginalSizeInvalid,
		PreviewRetryKeyConflict, PreviewRetryKeyHolderChanged:
		return true
	}
	return false
}

// previewRetryCheck takes the locks and fills res (outcome, steps and, for
// an eligible draft, each step's action).
func previewRetryCheck(ctx context.Context, tx pgx.Tx, assetID uuid.UUID, expectedVersion *uuid.UUID, overdue time.Duration, res *PreviewRetry) error {
	var (
		remote, deleted bool
		current         *uuid.UUID
		fileHash, ext   *string
	)
	err := tx.QueryRow(ctx, `SELECT origin_server_id IS NOT NULL, deleted_at IS NOT NULL, current_version_id, file_hash, file_extension, processing_status
		FROM assets WHERE id = $1 FOR UPDATE`, assetID).Scan(&remote, &deleted, &current, &fileHash, &ext, &res.ProcessingStatus)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		res.Outcome, res.Detail = PreviewRetryAssetNotFound, "no asset with this id"
		return nil
	case err != nil:
		return fmt.Errorf("preview retry: lock the asset: %w", err)
	}
	res.VersionID = current
	if ext != nil {
		res.Extension = dispatch.Normalize(*ext)
	}
	switch {
	case remote:
		res.Outcome, res.Detail = PreviewRetryAssetRemote, "a remote asset is versioned by its origin"
		return nil
	case deleted:
		res.Outcome, res.Detail = PreviewRetryAssetDeleted, "the asset is deleted; restore it first"
		return nil
	case current == nil || fileHash == nil:
		res.Outcome, res.Detail = PreviewRetryNoCurrentVersion, "the asset has no bytes and no version"
		return nil
	case expectedVersion != nil && *expectedVersion != *current:
		res.Outcome, res.Detail = PreviewRetryVersionMismatch, "the named version is not the asset's current version"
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
		return fmt.Errorf("preview retry: lock the version: %w", err)
	}
	switch {
	case sealed:
		res.Outcome, res.Detail = PreviewRetryAlreadySealed, "the current version is already sealed"
		return nil
	case later:
		res.Outcome, res.Detail = PreviewRetryNotLatest, "a later version exists; only the latest version is ever sealed"
		return nil
	case res.ProcessingStatus != "pending" && res.ProcessingStatus != "processing":
		res.Outcome = PreviewRetryProcessingEnded
		res.Detail = "processing is " + res.ProcessingStatus + "; a draft whose processing ended is handled by the default (terminal) mode"
		return nil
	case res.OriginalHash != *fileHash:
		res.Outcome, res.Detail = PreviewRetryOriginalHashMismatch, "the version's original is not the asset's current bytes"
		return nil
	case size <= 0:
		res.Outcome, res.Detail = PreviewRetryOriginalSizeInvalid, "the version records no positive original size"
		return nil
	}

	var pinned, verified bool
	if err := tx.QueryRow(ctx, `SELECT
		EXISTS (SELECT 1 FROM storage_pins WHERE object_hash = $1 AND pin_subject_type = 'asset_version' AND pin_subject_id = $2),
		EXISTS (SELECT 1 FROM storage_variants WHERE object_hash = $1 AND variant_key = 'original'
		         AND fixity_status = 'verified' AND content_sha256 = $1 AND content_size_bytes = $3)`,
		res.OriginalHash, current.String(), size).Scan(&pinned, &verified); err != nil {
		return fmt.Errorf("preview retry: original: %w", err)
	}
	switch {
	case !pinned:
		res.Outcome, res.Detail = PreviewRetryOriginalNotPinned, "the original is not pinned to this version"
		return nil
	case !verified:
		res.Outcome, res.Detail = PreviewRetryOriginalUnverified,
			"the original has no verified digest of exactly this hash and size; run aa backfill-variant-digests first"
		return nil
	case !needsProcessing(&res.Extension) || !dispatch.CanPreview(&res.Extension):
		res.Outcome, res.Detail = PreviewRetryNoPreview, "no preview job renders this file type"
		return nil
	}

	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('preview.retry:' || $1::text, 0))`, current.String()); err != nil {
		return fmt.Errorf("preview retry: lock the version's requests: %w", err)
	}

	// The version's own rows: named by version id, or (legacy) naming none
	// while exactly one of the asset's versions holds these bytes.
	var holders int
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM asset_versions WHERE asset_id = $1 AND original_hash = $2`,
		assetID, res.OriginalHash).Scan(&holders); err != nil {
		return fmt.Errorf("preview retry: versions holding the bytes: %w", err)
	}
	driver := dispatch.JobTypeForExt(&res.Extension)
	key := previewRetryKey(*current)
	bind := retryBinding{asset: assetID, hash: res.OriginalHash, version: *current}
	for _, step := range dispatch.PlanForExt(&res.Extension, jobs.PriorityHigh) {
		st := PreviewRetryStep{Type: step.Type, Driver: step.Type == driver, Priority: step.Priority, State: PreviewStepMissing}
		// One statement, so one snapshot: the version's rows of the type and
		// the row holding the version's retry key for it.
		rows, err := tx.Query(ctx, `SELECT id, state, overdue, mine, holds_key, remote, p_asset, p_hash, p_version FROM (
			SELECT id, enqueued_at, `+previewRowStateSQL+` AS state,
			       COALESCE(status = 'running' AND claimed_at < clock_timestamp() - $5::float8 * interval '1 second', false) AS overdue,
			       COALESCE(origin_server_id IS NULL AND payload->>'asset_id' = $2::text AND payload->>'file_hash' = $3
			         AND (payload->>'version_id' = $4::text OR (payload->>'version_id' IS NULL AND $6::int = 1)), false) AS mine,
			       COALESCE(idempotency_key = $7 AND status IN ('pending', 'running'), false) AS holds_key,
			       origin_server_id IS NOT NULL AS remote,
			       payload->>'asset_id' AS p_asset, payload->>'file_hash' AS p_hash, payload->>'version_id' AS p_version
			  FROM jobs WHERE type = $1) j
			 WHERE mine OR holds_key
			 ORDER BY enqueued_at DESC, id`,
			string(step.Type), assetID.String(), res.OriginalHash, current.String(), overdue.Seconds(), holders, key)
		if err != nil {
			return fmt.Errorf("preview retry: read %s rows: %w", step.Type, err)
		}
		for rows.Next() {
			var (
				id                   uuid.UUID
				state                string
				isOverdu, mine, held bool
				remote               bool
				pAsset, pHash, pVer  *string
			)
			if err := rows.Scan(&id, &state, &isOverdu, &mine, &held, &remote, &pAsset, &pHash, &pVer); err != nil {
				rows.Close()
				return fmt.Errorf("preview retry: read %s rows: %w", step.Type, err)
			}
			if held {
				st.keyHolder = &retryKeyHolder{id: id, state: state, mismatch: bind.mismatch(remote, pAsset, pHash, pVer)}
			}
			if !mine {
				continue
			}
			st.JobIDs = append(st.JobIDs, id)
			if previewStepRank(state) < previewStepRank(st.State) {
				st.State = state
			}
			if state == PreviewStepLive && isOverdu {
				st.Overdue = true
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return fmt.Errorf("preview retry: read %s rows: %w", step.Type, err)
		}
		res.Steps = append(res.Steps, st)
	}

	var drv *PreviewRetryStep
	for i := range res.Steps {
		if res.Steps[i].Driver {
			drv = &res.Steps[i]
		}
	}
	if drv == nil {
		return fmt.Errorf("preview retry: the plan for %q has no terminal step %s", res.Extension, driver)
	}
	switch drv.State {
	case PreviewStepLive:
		res.Outcome, res.Detail = PreviewRetryLiveClaim, "the terminal preview job holds a live claim"
		if drv.Overdue {
			res.Detail += "; it is overdue (claimed more than " + overdue.String() + " ago) but still protected while its lease is live"
		}
		return nil
	case PreviewStepExpired:
		res.Outcome, res.Detail = PreviewRetryLeaseExpired, "the terminal preview job's lease has expired; the lease watchdog resolves it"
		return nil
	case PreviewStepQueued:
		res.Outcome, res.Detail = PreviewRetryQueued, "the terminal preview job is queued and will run"
		return nil
	case PreviewStepScheduled:
		res.Outcome, res.Detail = PreviewRetryScheduled, "the terminal preview job is scheduled to run later"
		return nil
	}
	res.Outcome = PreviewRetryEligible
	res.Detail = "the terminal preview job is " + drv.State + " and the draft's processing has not ended"
	for i := range res.Steps {
		if previewStepActive(res.Steps[i].State) {
			res.Steps[i].Action = "keep"
		} else {
			res.Steps[i].Action = "queue"
		}
	}
	return nil
}

// previewStepRank orders states, most active first.
func previewStepRank(s string) int {
	switch s {
	case PreviewStepLive:
		return 0
	case PreviewStepExpired:
		return 1
	case PreviewStepQueued:
		return 2
	case PreviewStepScheduled:
		return 3
	case PreviewStepExhausted:
		return 4
	case PreviewStepFailed:
		return 5
	case PreviewStepCancelled:
		return 6
	case PreviewStepDone:
		return 7
	}
	return 8 // missing
}

func previewStepActive(s string) bool {
	return previewStepRank(s) <= previewStepRank(PreviewStepScheduled)
}

// insertPreviewRetryAudit writes the audit row in tx and returns its id.
// Its error rolls the request back: the record is part of the request.
func insertPreviewRetryAudit(ctx context.Context, tx pgx.Tx, eventType string, assetID uuid.UUID, res *PreviewRetry, actor *int64) (*uuid.UUID, error) {
	meta, err := json.Marshal(map[string]any{
		"asset_id":       assetID.String(),
		"version_id":     res.VersionID.String(),
		"version_number": res.VersionNumber,
		"original_hash":  res.OriginalHash,
		"outcome":        res.Outcome,
		"detail":         res.Detail,
		"steps":          auditSteps(res.Steps),
	})
	if err != nil {
		return nil, fmt.Errorf("preview retry: audit metadata: %w", err)
	}
	var id uuid.UUID
	if err := tx.QueryRow(ctx, `INSERT INTO audit_events (event_type, actor_user_ref, metadata) VALUES ($1, $2, $3) RETURNING id`,
		eventType, actor, meta).Scan(&id); err != nil {
		return nil, fmt.Errorf("preview retry: record %s: %w", eventType, err)
	}
	return &id, nil
}

// auditStep is a step as recorded: bounded to what was acted on.
type auditStep struct {
	Type           jobs.JobType `json:"type"`
	Driver         bool         `json:"driver,omitempty"`
	State          string       `json:"state"`
	Rows           int          `json:"rows"`
	Action         string       `json:"action,omitempty"`
	RequestedJobID *uuid.UUID   `json:"requested_job_id,omitempty"`
	Absorbed       bool         `json:"absorbed,omitempty"`
	RetiredJobID   *uuid.UUID   `json:"retired_job_id,omitempty"`
}

// auditSteps keeps the terminal step and every step an apply acted on, each
// summarised (a row count, not the rows).
func auditSteps(steps []PreviewRetryStep) []auditStep {
	var out []auditStep
	for _, st := range steps {
		if !st.Driver && st.Action != "queue" {
			continue
		}
		out = append(out, auditStep{Type: st.Type, Driver: st.Driver, State: st.State, Rows: len(st.JobIDs), Action: st.Action,
			RequestedJobID: st.RequestedJobID, Absorbed: st.Absorbed, RetiredJobID: st.RetiredJobID})
	}
	return out
}

// recordPreviewRetryRefusal records a stable refusal once per version and
// reason; nil when it is already recorded.
func recordPreviewRetryRefusal(ctx context.Context, tx pgx.Tx, assetID uuid.UUID, res *PreviewRetry, actor *int64) (*uuid.UUID, error) {
	var seen bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM audit_events
		 WHERE event_type = $1 AND metadata->>'version_id' = $2 AND metadata->>'outcome' = $3)`,
		audit.EventAssetVersionPreviewRetryRefused, res.VersionID.String(), res.Outcome).Scan(&seen); err != nil {
		return nil, fmt.Errorf("preview retry: read earlier refusals: %w", err)
	}
	if seen {
		return nil, nil
	}
	return insertPreviewRetryAudit(ctx, tx, audit.EventAssetVersionPreviewRetryRefused, assetID, res, actor)
}
