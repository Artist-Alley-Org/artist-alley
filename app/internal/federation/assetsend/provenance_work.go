// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// Durable provenance work (#1577, spec v1 §17.4): deciding each origin
// transfer event's obligation to tell its peer (federation_origin_provenance_work,
// migration 00136), one row at a time.
//
// # Producer
//
// cas.OriginTransferEvents writes the obligation in the statement that
// records the event, so a completed transfer and its obligation commit
// together. Nothing else writes one: events recorded before 00136, and the
// access-copy route, have none.
//
// # Processing (ProvenanceWork.RunOnce)
//
// One call decides ONE due pending row, in one transaction:
//
//  1. Candidates: a bounded page of the oldest due pending rows and their
//     assets, read without a lock.
//  2. Claim, in the order a physical deletion of the asset takes its rows
//     (the asset, then through the event's cascade the obligation): the
//     candidate's asset row FOR SHARE SKIP LOCKED, then its obligation FOR
//     UPDATE SKIP LOCKED, rechecked still pending and due. A candidate whose
//     asset a deletion (or another writer) holds, or whose obligation another
//     processor holds, is skipped, never waited for: a deletion's cascade can
//     always finish, and no two processors decide one row.
//  3. RecordProvenance checks the live rows and records one aa:Provenance,
//     or says why not (provenance.go), inside a savepoint.
//  4. The row is decided in the same transaction: 'recorded' with the
//     activity's id, or 'declined' with the reason; or, when only an
//     announcement on its way stands between it and sending, its attempts
//     grow and it is due again after a backoff, until MaxAttempts, when it
//     is declined (retries_exhausted).
//
// A recording that fails for this one row (the database answers, but the
// recording errs) is rolled back to the savepoint, so nothing it wrote
// stays, and counted on the row like a wait (last_reason record_failed,
// the same backoff and bound): a persistently failing row is passed over
// while it waits, and declined retries_exhausted at the bound, so it never
// starves younger rows. A cancellation, or a savepoint that cannot be
// rolled back, or a database that fails while the attempt is counted,
// returns the error instead: the whole transaction rolls back and the row
// is untouched for an ordinary retry, never declined for it.
//
// The activity and the decision commit together, and a decided row never
// changes (the table's trigger): a repeated worker, a second claim, a
// restart or a failed page can never record a second aa:Provenance for one
// event. Nothing here waits on the network. The dispatcher routes the
// activity to its one peer and the delivery worker sends it under its own
// checks. The row's state, attempts, last_reason and reason are what an
// operator reads; the event itself stays local evidence whatever happens.
package assetsend

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/activities"
)

// The bounds of ProvenanceWork.
const (
	DefaultProvenanceMaxAttempts = 12
	DefaultProvenanceRetryBase   = 5 * time.Second
	maxProvenanceRetry           = 10 * time.Minute
	// provenanceCandidates bounds the unlocked candidate page of one call.
	provenanceCandidates = 32
)

// ProvenanceRecordFailed is the last_reason of an attempt whose recording
// failed for its row (file header).
const ProvenanceRecordFailed = "record_failed"

// ProvenanceRecorder decides one claimed obligation inside tx (a
// savepoint of the claim's transaction); RecordProvenance in production.
type ProvenanceRecorder func(ctx context.Context, tx pgx.Tx, w *activities.Writer, t ProvenanceTransfer) (ProvenanceDecision, error)

// ProvenanceWork decides provenance obligations (file header).
type ProvenanceWork struct {
	Pool    *pgxpool.Pool
	Writer  *activities.Writer
	BaseURL string
	// MaxAttempts bounds a pending row's attempts; 0 means
	// DefaultProvenanceMaxAttempts.
	MaxAttempts int
	// RetryBase is the first retry's delay, doubled per attempt up to ten
	// minutes; 0 means DefaultProvenanceRetryBase.
	RetryBase time.Duration
	// Recorder decides a claimed row; nil means RecordProvenance.
	Recorder ProvenanceRecorder
}

// ProvenanceOutcome is what one RunOnce decided, for the runner's logs and
// for tests: the row and its new state.
type ProvenanceOutcome struct {
	EventID    uuid.UUID
	State      string // "recorded", "declined" or "pending"
	ActivityID uuid.UUID
	// Reason is the closed reason of a decline or of a pending attempt.
	Reason string
}

// RunOnce decides the oldest claimable due pending row. worked is false
// when none was due or claimable. On an error nothing is kept.
func (m ProvenanceWork) RunOnce(ctx context.Context) (out ProvenanceOutcome, worked bool, err error) {
	if m.Pool == nil || m.Writer == nil {
		return out, false, errors.New("assetsend: provenance work needs a pool and a writer")
	}
	if m.BaseURL == "" {
		return out, false, errors.New("assetsend: provenance work needs this instance's origin")
	}
	record := m.Recorder
	if record == nil {
		record = RecordProvenance
	}
	err = pgx.BeginFunc(ctx, m.Pool, func(tx pgx.Tx) error {
		t, attempts, claimed, err := claimProvenance(ctx, tx)
		if err != nil || !claimed {
			return err
		}
		worked = true
		t.BaseURL = m.BaseURL
		out, err = m.decide(ctx, tx, record, t, attempts)
		return err
	})
	if err != nil {
		return ProvenanceOutcome{}, false, err
	}
	return out, worked, nil
}

// claimProvenance claims one due pending row (file header, 1 and 2),
// returning its transfer and attempts, or claimed false when none of the
// candidates could be claimed now.
func claimProvenance(ctx context.Context, tx pgx.Tx) (t ProvenanceTransfer, attempts int, claimed bool, err error) {
	type candidate struct{ event, asset uuid.UUID }
	rows, err := tx.Query(ctx, `SELECT w.transfer_event_id, e.asset_id
		  FROM federation_origin_provenance_work w
		  JOIN federation_origin_transfer_events e ON e.id = w.transfer_event_id
		 WHERE w.state = 'pending' AND w.next_attempt_at <= now()
		 ORDER BY w.next_attempt_at, w.transfer_event_id
		 LIMIT $1`, provenanceCandidates)
	if err != nil {
		return t, 0, false, fmt.Errorf("assetsend: read provenance work: %w", err)
	}
	var page []candidate
	for rows.Next() {
		var c candidate
		if err := rows.Scan(&c.event, &c.asset); err != nil {
			rows.Close()
			return t, 0, false, fmt.Errorf("assetsend: read provenance work: %w", err)
		}
		page = append(page, c)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return t, 0, false, fmt.Errorf("assetsend: read provenance work: %w", err)
	}
	for _, c := range page {
		// The asset first, as a deletion locks it before its cascade
		// reaches the obligation; one held elsewhere is skipped.
		var held bool
		err := tx.QueryRow(ctx, `SELECT TRUE FROM assets WHERE id = $1 FOR SHARE SKIP LOCKED`, c.asset).Scan(&held)
		if errors.Is(err, pgx.ErrNoRows) {
			continue
		}
		if err != nil {
			return t, 0, false, fmt.Errorf("assetsend: lock the asset for provenance work: %w", err)
		}
		// Then the obligation, rechecked: still pending, due, and still the
		// event of this asset.
		err = tx.QueryRow(ctx, `SELECT w.transfer_event_id, w.attempts, e.asset_id, e.peer_id, e.share_id
			  FROM federation_origin_provenance_work w
			  JOIN federation_origin_transfer_events e ON e.id = w.transfer_event_id
			 WHERE w.transfer_event_id = $1 AND e.asset_id = $2 AND w.state = 'pending' AND w.next_attempt_at <= now()
			 FOR UPDATE OF w SKIP LOCKED`, c.event, c.asset).Scan(&t.EventID, &attempts, &t.AssetID, &t.PeerID, &t.ShareID)
		if errors.Is(err, pgx.ErrNoRows) {
			continue
		}
		if err != nil {
			return t, 0, false, fmt.Errorf("assetsend: claim provenance work: %w", err)
		}
		return t, attempts, true, nil
	}
	return t, 0, false, nil
}

// decide records or declines the claimed row t (file header, 3 and 4).
func (m ProvenanceWork) decide(ctx context.Context, tx pgx.Tx, record ProvenanceRecorder, t ProvenanceTransfer, attempts int) (ProvenanceOutcome, error) {
	maxAttempts := orInt(m.MaxAttempts, DefaultProvenanceMaxAttempts)
	retryBase := orDuration(m.RetryBase, DefaultProvenanceRetryBase)
	out := ProvenanceOutcome{EventID: t.EventID}
	sp, err := tx.Begin(ctx)
	if err != nil {
		return out, fmt.Errorf("assetsend: provenance savepoint: %w", err)
	}
	d, recErr := record(ctx, sp, m.Writer, t)
	if recErr == nil {
		if err := sp.Commit(ctx); err != nil {
			return out, fmt.Errorf("assetsend: release the provenance savepoint: %w", err)
		}
	} else {
		if ctx.Err() != nil {
			return out, recErr
		}
		if err := sp.Rollback(ctx); err != nil {
			return out, errors.Join(recErr, fmt.Errorf("assetsend: roll back the provenance savepoint: %w", err))
		}
		// Nothing of the recording stays; the attempt is counted below
		// (an error there returns, and rolls the whole call back).
		d = ProvenanceDecision{Retry: true, Reason: ProvenanceRecordFailed}
	}
	out.ActivityID, out.Reason = d.ActivityID, d.Reason
	switch {
	case d.ActivityID != uuid.Nil:
		out.State = "recorded"
		_, err = tx.Exec(ctx, `UPDATE federation_origin_provenance_work
			SET state = 'recorded', activity_id = $2, attempts = attempts + 1, last_reason = NULL, decided_at = now()
			WHERE transfer_event_id = $1`, t.EventID, d.ActivityID)
	case d.Retry && attempts+1 < maxAttempts:
		out.State = "pending"
		delay := min(retryBase<<min(attempts, 20), maxProvenanceRetry)
		_, err = tx.Exec(ctx, `UPDATE federation_origin_provenance_work
			SET attempts = attempts + 1, last_reason = $2, next_attempt_at = now() + make_interval(secs => $3)
			WHERE transfer_event_id = $1`, t.EventID, d.Reason, delay.Seconds())
	default:
		reason := d.Reason
		if d.Retry {
			reason = ProvenanceRetriesExhausted
		}
		out.State, out.Reason = "declined", reason
		_, err = tx.Exec(ctx, `UPDATE federation_origin_provenance_work
			SET state = 'declined', reason = $2, last_reason = $3, attempts = attempts + 1, decided_at = now()
			WHERE transfer_event_id = $1`, t.EventID, reason, d.Reason)
	}
	if err != nil {
		return out, fmt.Errorf("assetsend: decide provenance work: %w", err)
	}
	return out, nil
}
