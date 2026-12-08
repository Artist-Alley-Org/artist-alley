// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

package visualembed

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strconv"
	"strings"

	"github.com/google/uuid"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/jobs"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/search/vector/visualprovider"
)

// Dispatcher is the assets/handler.go-side surface. Constructed at
// boot alongside the Job handler; the CreateAsset fanout calls
// Dispatch after the ai.embed dispatch so both embed subsystems fan
// out from the same insertion point.
type Dispatcher struct {
	Jobs    *jobs.Service
	Logger  *slog.Logger
	Counter *Counter

	// Provider is the same provider handle the boot-time bootstrap
	// registered. When nil the sidecar isn't wired; Dispatch skips
	// silently (mirrors the by-image handler's stub-when-unregistered
	// semantics).
	Provider visualprovider.Provider

	// EnabledGetter reads the sysconfig auto_embed_on_upload knob
	// per-dispatch so a runtime toggle takes effect on the next
	// upload without a restart. Returns false + non-nil error → skip
	// (fail-safe: don't dispatch when we can't confirm the operator
	// wants it).
	EnabledGetter func(ctx context.Context) (bool, error)

	// MaxAttempts is the total attempts the jobs framework runs
	// before marking the job as failed. Seeded from sysconfig
	// search.visual.auto_embed_retry_count via
	// (1 + retryCount). Zero falls back to the framework default (3).
	MaxAttempts int
}

// DispatchInput carries the minimal asset facts Dispatch needs. The
// caller (assets/handler.go) already has these in scope from the
// upload commit path — passing them in avoids a re-query for the same
// row we just wrote.
type DispatchInput struct {
	AssetID       uuid.UUID
	FileExtension string

	// The three below are set by an original replacement (#1596),
	// which must queue the new bytes' embedding in its own transaction.
	//
	// FileHash goes into the payload so a job for replaced bytes
	// finishes as a no-op. Version scopes the idempotency key to the
	// asset version: the per-asset key would coalesce the new
	// version's job behind an old one still running, which then writes
	// nothing (its bytes are gone) and leaves the new picture
	// unembedded. DB, when set, is the transaction the job is inserted
	// on; an insert error is returned so the caller's commit fails with
	// it instead of committing a version without its work.
	FileHash string
	Version  int64
	DB       jobs.DBTX
}

// Dispatch enqueues a visualembed job when all guards pass. Silent
// skip on any guard failure — non-image uploads are the common case
// for mixed corpora and shouldn't produce warn logs. Enqueue failure
// (rare — Postgres write hiccup) warn-logs but does not surface an
// error: like ai.embed dispatch, upload succeeds regardless.
//
// Guard order (cheapest first per pre-audit + design decision #2):
//  1. Provider registered
//  2. Sysconfig auto_embed enabled
//  3. Asset is an image (extension sniff)
//
// The returned error is non-nil only for a failed transactional insert
// (in.DB set); every skip, and a best-effort pool enqueue failure,
// returns nil.
func (d *Dispatcher) Dispatch(ctx context.Context, in DispatchInput) error {
	// Nil receiver → silent no-op (defence in depth; callers shouldn't
	// need to nil-check the seam).
	if d == nil {
		return nil
	}
	if d.Provider == nil {
		d.Counter.RecordSkipped()
		return nil
	}
	if d.EnabledGetter != nil {
		enabled, err := d.EnabledGetter(ctx)
		if err != nil || !enabled {
			d.Counter.RecordSkipped()
			return nil
		}
	}
	if !IsImageExtension(in.FileExtension) {
		d.Counter.RecordSkipped()
		return nil
	}
	if in.DB != nil {
		return d.enqueueOn(ctx, in)
	}
	// Nil Jobs is a boot-wire error (dispatcher constructed without
	// its jobs.Service). Skip counter fires so operators see it on
	// /admin/search/health; warn-log so it's investigatable.
	if d.Jobs == nil {
		if d.Logger != nil {
			d.Logger.LogAttrs(ctx, slog.LevelWarn, "visualembed.dispatch.jobs_nil",
				slog.String("asset_id", in.AssetID.String()))
		}
		d.Counter.RecordSkipped()
		return nil
	}

	payload := Payload{AssetID: in.AssetID, FileHash: in.FileHash}
	opts := jobs.EnqueueOpts{
		IdempotencyKey: idempotencyKey(in.AssetID),
	}
	if d.MaxAttempts > 0 {
		opts.MaxAttempts = &d.MaxAttempts
	}
	if _, err := d.Jobs.Enqueue(ctx, JobTypeVisualEmbed, payload, opts); err != nil {
		if d.Logger != nil {
			d.Logger.LogAttrs(ctx, slog.LevelWarn, "visualembed.dispatch.enqueue_failed",
				slog.String("asset_id", in.AssetID.String()),
				slog.String("err", err.Error()))
		}
		// Skip counter: the guards passed but the framework couldn't
		// accept the job. Distinct from provider/sysconfig skip, but
		// reusing the counter keeps the /admin/search/health surface
		// simple + the operator can spot enqueue-failure spikes via
		// jobs-framework observability separately.
		d.Counter.RecordSkipped()
	}
	return nil
}

// enqueueOn inserts the job on the caller's transaction (#1596). No
// unique-violation recovery as in jobs.Service.Enqueue: a failed insert
// aborts the transaction, and the version-scoped key cannot collide
// with a job for any other version of the asset.
func (d *Dispatcher) enqueueOn(ctx context.Context, in DispatchInput) error {
	b, err := json.Marshal(Payload{AssetID: in.AssetID, FileHash: in.FileHash})
	if err != nil {
		return fmt.Errorf("visualembed: marshal payload: %w", err)
	}
	key := idempotencyKey(in.AssetID) + "|v" + strconv.FormatInt(in.Version, 10)
	params := jobs.EnqueueJobParams{
		Type:           string(JobTypeVisualEmbed),
		Payload:        b,
		IdempotencyKey: &key,
	}
	if d.MaxAttempts > 0 {
		m := int32(d.MaxAttempts)
		params.MaxAttempts = &m
	}
	if _, err := jobs.New(in.DB).EnqueueJob(ctx, params); err != nil {
		return fmt.Errorf("visualembed: enqueue: %w", err)
	}
	return nil
}

// idempotencyKey is deterministic per-asset so a retry of the upload
// path (e.g. federation replay) doesn't double-enqueue.
func idempotencyKey(assetID uuid.UUID) string {
	return "search.visual_embed|" + assetID.String()
}

// imageExtensions is what the CLIP visual sidecar can process.
//
// The set intentionally overlaps asset/imagefmt's EXIF-extractable set
// but stays INDEPENDENT — a future release may add HEIC / AVIF support
// to Pillow before the EXIF extractor picks them up, and collapsing the
// two would make one pipeline's capability silently govern the other.
// Note it already diverges today: gif and bmp are embeddable but not
// EXIF-extractable.
//
// The clause that used to sit here — "Extensions match the has_image
// classification on the assets table" — was the false premise (#579).
// has_image had no writer, so it classified nothing; this list is the
// classification, and the column is gone.
var imageExtensions = []string{"jpg", "jpeg", "png", "webp", "gif", "bmp", "tif", "tiff"}

// ImageExtensions returns the extensions CLIP can embed, for callers
// that need to push the predicate into SQL.
//
// Returns a copy: it travels into queries as a text[] parameter, and a
// caller mutating the shared backing array would change which assets
// every later backfill selects.
func ImageExtensions() []string {
	out := make([]string, len(imageExtensions))
	copy(out, imageExtensions)
	return out
}

// IsImageExtension reports whether the file extension is one the CLIP
// visual sidecar can process. Exported so tests can pin the set + so
// the dispatch guard is verifiable by grep.
func IsImageExtension(ext string) bool {
	trimmed := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(ext), "."))
	for _, e := range imageExtensions {
		if e == trimmed {
			return true
		}
	}
	return false
}
