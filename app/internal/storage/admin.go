// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

package storage

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/jobs"
)

// CapStorageRead gates the read-only admin view of storage usage
// (#402), so an auditor role can answer "what is using the disk"
// without the system.admin wildcard. Mirrors jobs.CapJobsRead: reads on
// the read cap, and every MUTATING storage tool (orphan sweep, checksum
// re-verify, reimport) stays system.admin in later sprints.
const CapStorageRead = "system.storage.read"

// AdminHandler owns the read-only aggregate queries for the storage
// admin surface. It never mutates an object, a variant, or a pin.
type AdminHandler struct {
	q *Queries
	// jobsSvc enqueues sweep jobs (#403). Nil in contexts that only
	// read (the S2 usage/variants surface), so TriggerSweep reports
	// unavailable rather than panicking.
	jobsSvc *jobs.Service
}

// WithJobs returns the handler wired to enqueue sweep jobs.
func (h *AdminHandler) WithJobs(s *jobs.Service) *AdminHandler {
	h.jobsSvc = s
	return h
}

// NewAdminHandler wires the storage admin handler off the pool,
// matching jobs.NewAdminHandler.
func NewAdminHandler(pool *pgxpool.Pool) *AdminHandler {
	return &AdminHandler{q: New(pool)}
}

// Usage is the whole-install rollup behind the `usage` tile.
//
// TotalBytes is deduplicated on-disk bytes: storage is content-
// addressed, so rows key on object_hash and a byte counted once is a
// byte stored once. It comes from storage_variants ALONE — that table
// already carries one row per object under variant_key='original'
// mirroring storage_objects.size_bytes, so adding storage_objects would
// double-count every original.
type Usage struct {
	ObjectCount     int64
	VariantCount    int64
	TotalBytes      int64
	OriginalBytes   int64
	DerivativeBytes int64
	ByContentType   []ContentTypeRow
	ByBackend       []BackendRow
}

// ContentTypeRow is one content-type bucket.
type ContentTypeRow struct {
	ContentType  string
	VariantCount int64
	TotalBytes   int64
}

// BackendRow is the object count held by one storage backend.
type BackendRow struct {
	Backend     string
	ObjectCount int64
}

// FamilyRow is one variant family — the segment of variant_key before
// the first '/' ('turntable/0028.png' -> 'turntable'), or the whole key
// when it has no '/' ('original', 'hires'). Grouping this way is what
// makes the tile readable: variant_key itself is high-cardinality
// (2090 distinct on dev, one per HLS segment and turntable frame),
// while the family grain is ~12 rows.
type FamilyRow struct {
	Family       string
	VariantCount int64
	DistinctKeys int64
	ObjectCount  int64
	TotalBytes   int64
	NewestAt     *time.Time
}

// GetUsage returns the install-wide storage rollup plus the
// content-type and backend breakdowns. All three are small aggregates
// (22 content types, a handful of backends on dev), so there is no
// paging.
func (h *AdminHandler) GetUsage(ctx context.Context) (Usage, error) {
	totals, err := h.q.AdminStorageTotals(ctx)
	if err != nil {
		return Usage{}, fmt.Errorf("storage.AdminHandler.GetUsage: totals: %w", err)
	}
	out := Usage{
		ObjectCount:     totals.ObjectCount,
		VariantCount:    totals.VariantCount,
		TotalBytes:      totals.TotalBytes,
		OriginalBytes:   totals.OriginalBytes,
		DerivativeBytes: totals.DerivativeBytes,
	}

	cts, err := h.q.AdminStorageByContentType(ctx)
	if err != nil {
		return Usage{}, fmt.Errorf("storage.AdminHandler.GetUsage: content types: %w", err)
	}
	out.ByContentType = make([]ContentTypeRow, 0, len(cts))
	for _, r := range cts {
		out.ByContentType = append(out.ByContentType, ContentTypeRow{
			ContentType:  r.ContentType,
			VariantCount: r.VariantCount,
			TotalBytes:   r.TotalBytes,
		})
	}

	backends, err := h.q.AdminStorageByBackend(ctx)
	if err != nil {
		return Usage{}, fmt.Errorf("storage.AdminHandler.GetUsage: backends: %w", err)
	}
	out.ByBackend = make([]BackendRow, 0, len(backends))
	for _, r := range backends {
		out.ByBackend = append(out.ByBackend, BackendRow{
			Backend:     r.Backend,
			ObjectCount: r.ObjectCount,
		})
	}
	return out, nil
}

// ListFamilies returns the per-family variant inventory, largest first.
func (h *AdminHandler) ListFamilies(ctx context.Context) ([]FamilyRow, error) {
	rows, err := h.q.AdminStorageByFamily(ctx)
	if err != nil {
		return nil, fmt.Errorf("storage.AdminHandler.ListFamilies: %w", err)
	}
	out := make([]FamilyRow, 0, len(rows))
	for _, r := range rows {
		out = append(out, FamilyRow{
			Family:       r.Family,
			VariantCount: r.VariantCount,
			DistinctKeys: r.DistinctKeys,
			ObjectCount:  r.ObjectCount,
			TotalBytes:   r.TotalBytes,
			NewestAt:     tsPtr(r.NewestAt),
		})
	}
	return out, nil
}

// tsPtr converts a nullable pgtype.Timestamptz to *time.Time (nil when
// the DB value is NULL) so the HTTP layer emits an omitted field rather
// than a zero time.
func tsPtr(ts pgtype.Timestamptz) *time.Time {
	if !ts.Valid {
		return nil
	}
	t := ts.Time
	return &t
}

// --- integrity sweeps (#403) -------------------------------------------------

// SweepRun is one sweep execution as the admin surface sees it.
type SweepRun struct {
	ID             uuid.UUID
	Kind           string
	Status         string
	ObjectsScanned int64
	FindingsCount  int64
	StartedAt      *time.Time
	FinishedAt     *time.Time
	Error          *string
}

// SweepFinding is one problem a sweep recorded.
type SweepFinding struct {
	ID         uuid.UUID
	Finding    string
	ObjectHash string
	VariantKey string
	Detail     string
	DetectedAt *time.Time
	ResolvedAt *time.Time
}

// TriggerSweep opens a run row and enqueues the first batch. The job
// re-enqueues itself with an advancing cursor until the scan completes,
// so this returns as soon as the work is queued rather than blocking on
// a full scan.
func (h *AdminHandler) TriggerSweep(ctx context.Context, kind string, byUser *int64) (uuid.UUID, error) {
	var jobType jobs.JobType
	switch kind {
	case "orphan_scan":
		jobType = JobOrphanScan
	case "checksum_verify":
		jobType = JobChecksumVerify
	default:
		return uuid.Nil, fmt.Errorf("storage: unknown sweep kind %q", kind)
	}
	if h.jobsSvc == nil {
		return uuid.Nil, errors.New("storage: sweeps unavailable (no job service)")
	}

	runID := uuid.New()
	if _, err := h.q.CreateSweepRun(ctx, CreateSweepRunParams{
		ID:                 pgtype.UUID{Bytes: runID, Valid: true},
		Kind:               kind,
		TriggeredByUserRef: byUser,
	}); err != nil {
		return uuid.Nil, fmt.Errorf("storage.TriggerSweep: create run: %w", err)
	}
	payload, err := json.Marshal(sweepPayload{RunID: runID})
	if err != nil {
		return uuid.Nil, fmt.Errorf("storage.TriggerSweep: payload: %w", err)
	}
	if _, err := h.jobsSvc.Enqueue(ctx, jobType, json.RawMessage(payload), jobs.EnqueueOpts{}); err != nil {
		return uuid.Nil, fmt.Errorf("storage.TriggerSweep: enqueue: %w", err)
	}
	return runID, nil
}

// ListSweepRuns returns recent runs, newest first, optionally filtered
// by kind.
func (h *AdminHandler) ListSweepRuns(ctx context.Context, kind *string, limit, offset int32) ([]SweepRun, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	rows, err := h.q.ListSweepRuns(ctx, ListSweepRunsParams{Kind: kind, Limit: limit, Offset: offset})
	if err != nil {
		return nil, fmt.Errorf("storage.ListSweepRuns: %w", err)
	}
	out := make([]SweepRun, 0, len(rows))
	for _, r := range rows {
		run := SweepRun{
			Kind:           r.Kind,
			Status:         r.Status,
			ObjectsScanned: r.ObjectsScanned,
			FindingsCount:  r.FindingsCount,
			Error:          r.Error,
			StartedAt:      tsPtr(r.StartedAt),
			FinishedAt:     tsPtr(r.FinishedAt),
		}
		if r.ID.Valid {
			run.ID = uuid.UUID(r.ID.Bytes)
		}
		out = append(out, run)
	}
	return out, nil
}

// ListSweepFindings returns a page of findings for one run, plus the
// total under the same filter.
func (h *AdminHandler) ListSweepFindings(ctx context.Context, runID uuid.UUID, finding *string, limit, offset int32) ([]SweepFinding, int64, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	pgRun := pgtype.UUID{Bytes: runID, Valid: true}
	rows, err := h.q.ListSweepFindings(ctx, ListSweepFindingsParams{
		RunID: pgRun, Finding: finding, Limit: limit, Offset: offset,
	})
	if err != nil {
		return nil, 0, fmt.Errorf("storage.ListSweepFindings: %w", err)
	}
	out := make([]SweepFinding, 0, len(rows))
	for _, r := range rows {
		f := SweepFinding{
			Finding:    r.Finding,
			ObjectHash: r.ObjectHash,
			VariantKey: r.VariantKey,
			Detail:     r.Detail,
			DetectedAt: tsPtr(r.DetectedAt),
			ResolvedAt: tsPtr(r.ResolvedAt),
		}
		if r.ID.Valid {
			f.ID = uuid.UUID(r.ID.Bytes)
		}
		out = append(out, f)
	}
	total, err := h.q.CountSweepFindings(ctx, CountSweepFindingsParams{RunID: pgRun, Finding: finding})
	if err != nil {
		return nil, 0, fmt.Errorf("storage.ListSweepFindings: count: %w", err)
	}
	return out, total, nil
}

// --- preservation history (#1598) --------------------------------------------

// PreservationEvent is one entry of an asset's preservation history
// (ADR 0101, spec v1 §17.4) as the operator surface reads it. It says
// what was observed and nothing more: the file is named only by its
// content address and variant, and no storage path, backend error text
// or peer data is carried.
type PreservationEvent struct {
	ID            uuid.UUID
	Source        string // "local" (the only source recorded today)
	EventType     string // a §17.4 token: "fixity-check", or "format-identification" when asked for (#1594)
	OccurredAt    time.Time
	Outcome       string // success | warning | failure
	OutcomeReason string // closed vocabulary (migration 00083)
	ObjectHash    string
	VariantKey    string
	// Generation is the variant row's generation when it was observed
	// (#1597).
	Generation     int64
	Algorithm      *string // "sha256" when bytes were read
	ObservedSHA256 *string
	ObservedSize   *int64
	RecordedSHA256 *string
	FixityStatus   string // the row's status after the check
	// SweepRunID is the run that made the observation: a snapshot kept
	// after the run row is gone. SweepRunPresent says whether the run
	// row still exists.
	SweepRunID      *uuid.UUID
	SweepRunPresent bool
	AgentName       string
	AgentVersion    *string
	// FormatIdentification is set on a format-identification event
	// only: the identified result it records (#1594).
	FormatIdentification *PreservationFormatIdentification
}

// PreservationFormatIdentification is what a format-identification
// event records: one identified result of this instance's stored
// original (never an ambiguous, unknown or failed attempt; those are
// results without an event).
type PreservationFormatIdentification struct {
	ID            uuid.UUID
	PUID          string
	FormatName    string
	FormatVersion *string
	MIME          *string
}

// PreservationHistoryOptions widens a history read beyond the default.
type PreservationHistoryOptions struct {
	// IncludeFormatIdentification lists format-identification events
	// with the fixity checks (#1594). Off: fixity checks only, as every
	// caller before it reads them. A cursor is valid only in the mode
	// that issued it.
	IncludeFormatIdentification bool
}

// PreservationHistory is one page of an asset's history, newest first.
// NextCursor is "" on the last page; Total counts the whole history.
type PreservationHistory struct {
	Items      []PreservationEvent
	Total      int64
	NextCursor string
}

// ErrHistoryAssetNotFound: no asset row has that id.
var ErrHistoryAssetNotFound = errors.New("storage: asset not found")

// ErrHistoryCursor: the cursor is malformed or was issued for another
// asset. Refused rather than treated as "start again", so a reader
// building an export can never receive the same events twice.
var ErrHistoryCursor = errors.New("storage: invalid preservation history cursor")

const (
	historyCursorVersion = "h1"
	// historyCursorWithFormatIdentification marks a cursor of the
	// history that includes format-identification events (#1594): a
	// position in one listing says nothing about what the other has
	// before it, so neither mode accepts the other's cursors.
	historyCursorWithFormatIdentification = "h2"
	// formatIdentificationCursorVersion marks a cursor of an asset's
	// format identification results (#1594).
	formatIdentificationCursorVersion = "f1"
)

// historyCursor is the last row of a page: base64url of
// "h1:<asset>:<occurred_at unix microseconds>:<event id>". The asset is
// part of it so a cursor cannot be replayed against another history.
// PostgreSQL keeps microseconds, so the timestamp round-trips exactly.
func historyCursor(asset uuid.UUID, at time.Time, id uuid.UUID) string {
	return keysetCursor(historyCursorVersion, asset, at, id)
}

func parseHistoryCursor(asset uuid.UUID, s string) (time.Time, uuid.UUID, error) {
	return parseKeysetCursor(historyCursorVersion, asset, s)
}

// keysetCursor and parseKeysetCursor are the cursor format of an
// asset-scoped (time, id) keyset listing, tagged with the listing's
// version. A cursor for another asset or another listing is refused.
func keysetCursor(version string, asset uuid.UUID, at time.Time, id uuid.UUID) string {
	raw := strings.Join([]string{version, asset.String(), strconv.FormatInt(at.UnixMicro(), 10), id.String()}, ":")
	return base64.RawURLEncoding.EncodeToString([]byte(raw))
}

func parseKeysetCursor(version string, asset uuid.UUID, s string) (time.Time, uuid.UUID, error) {
	raw, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		return time.Time{}, uuid.Nil, ErrHistoryCursor
	}
	parts := strings.Split(string(raw), ":")
	if len(parts) != 4 || parts[0] != version {
		return time.Time{}, uuid.Nil, ErrHistoryCursor
	}
	a, err := uuid.Parse(parts[1])
	if err != nil || a != asset {
		return time.Time{}, uuid.Nil, ErrHistoryCursor
	}
	micros, err := strconv.ParseInt(parts[2], 10, 64)
	if err != nil {
		return time.Time{}, uuid.Nil, ErrHistoryCursor
	}
	id, err := uuid.Parse(parts[3])
	if err != nil {
		return time.Time{}, uuid.Nil, ErrHistoryCursor
	}
	return time.UnixMicro(micros).UTC(), id, nil
}

// ListPreservationEvents returns one page of an asset's preservation
// history (fixity checks), newest first, ordered by (occurred_at, id) so
// equal timestamps page deterministically. limit is clamped to 1..200
// (default 50). An asset that exists with no events is an empty page,
// not an error; one that does not exist is ErrHistoryAssetNotFound.
func (h *AdminHandler) ListPreservationEvents(ctx context.Context, assetID uuid.UUID, cursor string, limit int32) (PreservationHistory, error) {
	return h.ListPreservationEventsWith(ctx, assetID, cursor, limit, PreservationHistoryOptions{})
}

// ListPreservationEventsWith is ListPreservationEvents with options: with
// IncludeFormatIdentification, format-identification events are listed
// and counted with the fixity checks, in the same order (#1594).
func (h *AdminHandler) ListPreservationEventsWith(ctx context.Context, assetID uuid.UUID, cursor string, limit int32, opts PreservationHistoryOptions) (PreservationHistory, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	version := historyCursorVersion
	if opts.IncludeFormatIdentification {
		version = historyCursorWithFormatIdentification
	}
	asset := pgtype.UUID{Bytes: assetID, Valid: true}
	var beforeAt pgtype.Timestamptz
	var beforeID pgtype.UUID
	if cursor != "" {
		at, id, err := parseKeysetCursor(version, assetID, cursor)
		if err != nil {
			return PreservationHistory{}, err
		}
		beforeAt = pgtype.Timestamptz{Time: at, Valid: true}
		beforeID = pgtype.UUID{Bytes: id, Valid: true}
	}
	exists, err := h.q.AssetRowExists(ctx, asset)
	if err != nil {
		return PreservationHistory{}, fmt.Errorf("storage.ListPreservationEvents: asset: %w", err)
	}
	if !exists {
		return PreservationHistory{}, ErrHistoryAssetNotFound
	}
	pageLimit := limit + 1 // one extra row says whether a next page exists
	var events []PreservationEvent
	var total int64
	if opts.IncludeFormatIdentification {
		rows, err := h.q.ListAssetPreservationEventsWithFormatIdentification(ctx, ListAssetPreservationEventsWithFormatIdentificationParams{
			AssetID: asset, BeforeAt: beforeAt, BeforeID: beforeID, PageLimit: pageLimit,
		})
		if err != nil {
			return PreservationHistory{}, fmt.Errorf("storage.ListPreservationEvents: %w", err)
		}
		for _, r := range rows {
			events = append(events, preservationEventWithFormatIdentificationFromRow(r))
		}
		total, err = h.q.CountAssetPreservationEventsWithFormatIdentification(ctx, asset)
		if err != nil {
			return PreservationHistory{}, fmt.Errorf("storage.ListPreservationEvents: count: %w", err)
		}
	} else {
		rows, err := h.q.ListAssetPreservationEvents(ctx, ListAssetPreservationEventsParams{
			AssetID: asset, BeforeAt: beforeAt, BeforeID: beforeID, PageLimit: pageLimit,
		})
		if err != nil {
			return PreservationHistory{}, fmt.Errorf("storage.ListPreservationEvents: %w", err)
		}
		for _, r := range rows {
			events = append(events, preservationEventFromRow(r))
		}
		total, err = h.q.CountAssetPreservationEvents(ctx, asset)
		if err != nil {
			return PreservationHistory{}, fmt.Errorf("storage.ListPreservationEvents: count: %w", err)
		}
	}
	out := PreservationHistory{Total: total, Items: make([]PreservationEvent, 0, min(len(events), int(limit)))}
	for i, e := range events {
		if i == int(limit) {
			last := out.Items[len(out.Items)-1]
			out.NextCursor = keysetCursor(version, assetID, last.OccurredAt, last.ID)
			break
		}
		out.Items = append(out.Items, e)
	}
	return out, nil
}

func preservationEventFromRow(r AssetPreservationEvent) PreservationEvent {
	e := PreservationEvent{
		ID:              uuid.UUID(r.ID.Bytes),
		Source:          r.Source,
		EventType:       r.EventType,
		OccurredAt:      r.OccurredAt.Time.UTC(),
		Outcome:         r.Outcome,
		OutcomeReason:   r.OutcomeReason,
		ObjectHash:      r.ObjectHash,
		VariantKey:      r.VariantKey,
		Generation:      r.ObservedGeneration,
		Algorithm:       r.Algorithm,
		ObservedSHA256:  r.ObservedSha256,
		ObservedSize:    r.ObservedSizeBytes,
		RecordedSHA256:  r.RecordedSha256,
		FixityStatus:    r.FixityStatus,
		SweepRunPresent: r.SweepRunRef.Valid,
		AgentName:       r.AgentName,
		AgentVersion:    r.AgentVersion,
	}
	if r.SweepRunID.Valid {
		run := uuid.UUID(r.SweepRunID.Bytes)
		e.SweepRunID = &run
	}
	return e
}

// preservationEventWithFormatIdentificationFromRow converts a row of the
// listing that includes format-identification events. The common fields
// are the event row's own; a format-identification event (and only one)
// carries its identified result.
func preservationEventWithFormatIdentificationFromRow(r ListAssetPreservationEventsWithFormatIdentificationRow) PreservationEvent {
	e := preservationEventFromRow(AssetPreservationEvent{
		ID: r.ID, AssetID: r.AssetID, Source: r.Source, EventType: r.EventType, OccurredAt: r.OccurredAt,
		Outcome: r.Outcome, OutcomeReason: r.OutcomeReason, Algorithm: r.Algorithm, ObjectHash: r.ObjectHash,
		VariantKey: r.VariantKey, ObservedGeneration: r.ObservedGeneration, ObservedSha256: r.ObservedSha256,
		ObservedSizeBytes: r.ObservedSizeBytes, RecordedSha256: r.RecordedSha256, FixityStatus: r.FixityStatus,
		SweepRunID: r.SweepRunID, SweepRunRef: r.SweepRunRef, AgentName: r.AgentName, AgentVersion: r.AgentVersion,
		FormatIdentificationID: r.FormatIdentificationID, Puid: r.Puid,
	})
	if r.EventType == "format-identification" && r.FormatIdentificationID.Valid && r.Puid != nil && r.FiFormatName != nil {
		e.FormatIdentification = &PreservationFormatIdentification{
			ID: uuid.UUID(r.FormatIdentificationID.Bytes), PUID: *r.Puid, FormatName: *r.FiFormatName,
			FormatVersion: r.FiFormatVersion, MIME: r.FiMime,
		}
	}
	return e
}
