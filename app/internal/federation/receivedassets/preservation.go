// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// A received record's preservation history (#1776, ADR 0110 §6, ADR 0101):
// GET /federation/received-assets/{id}/preservation.
//
// # Two sources, never merged
//
//   - reported_by_origin: the claims the record's sending peer reported
//     about it (federation_received_asset_provenance, migration 00134,
//     kept by assetingest.ApplyProvenance), only those associated with
//     this record, and a claim's bytes and file position only when they
//     are this record's (the claims table binds them to the record's
//     files). Served: the event type, outcome, reported time, those bytes
//     and position, and when it was received. Not served: the event id,
//     agents, detail texts, the stored event document, the activity or
//     grant ids.
//   - checked_here: this instance's own state of each of the record's
//     files (federation_received_asset_files) and its own arrival checks
//     of them (federation_transfer_events): event type, outcome, the
//     closed reason code, when, and which file. Not served: the ledger's
//     detail text, observed sizes and digests, mismatch values, attempts,
//     agent or software version, peer URLs.
//
// A report never changes, overrides or improves anything checked here:
// nothing is written, and neither list reads the other.
//
// # Recent windows
//
// Each history is append-only and unbounded, so each of the two bounded
// lists is the newest window of it: reports newest received first (then
// by their id), checks newest occurred first (then by their id), at most
// preservationLimit each, with its own flag saying older entries exist.
// The files list is every file of the record (at most 256).
//
// # Who sees it
//
// The detail's rule (ViewableSQL, no tombstone), decided in the same
// REPEATABLE READ, READ ONLY transaction that reads both lists, so the
// answer is one snapshot. Every refusal is the detail's 404, and a
// withdrawn record the detail's 410 notice to a caller who could view it.
// Every answer is no-store.
package receivedassets

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	openapi_types "github.com/oapi-codegen/runtime/types"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/openapi"
)

// preservationLimit bounds each windowed list of one answer.
const preservationLimit = 1000

// GetReceivedAssetPreservation returns record id's two preservation
// sources for the caller (file header).
func (h *Handler) GetReceivedAssetPreservation(ctx context.Context, req openapi.GetReceivedAssetPreservationRequestObject) (openapi.GetReceivedAssetPreservationResponseObject, error) {
	caller := callerRef(ctx)
	if caller <= 0 {
		return openapi.GetReceivedAssetPreservation404JSONResponse{NotFoundJSONResponse: notFound()}, nil
	}
	id := uuid.UUID(req.Id)
	body := openapi.ReceivedAssetPreservation{RecordId: openapi_types.UUID(id),
		ReportedByOrigin: []openapi.ReceivedAssetReportedEvent{},
		CheckedHere:      openapi.ReceivedAssetCheckedHere{Files: []openapi.ReceivedAssetCheckedFile{}, Events: []openapi.ReceivedAssetCheckedEvent{}}}
	visible := false
	err := pgx.BeginTxFunc(ctx, h.Pool, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}, func(tx pgx.Tx) error {
		var peerID uuid.UUID
		err := tx.QueryRow(ctx, `SELECT r.peer_id FROM federation_received_assets r
			WHERE r.id = $2 AND `+ViewableSQL("r", "$1")+` AND `+noTombstoneSQL, caller, id).Scan(&peerID)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("receivedassets: preservation: %w", err)
		}
		visible = true
		// The origin's claims about this record, bound to its files.
		rows, err := tx.Query(ctx, `SELECT pv.event_type, pv.outcome, pv.event_date_time, pv.received_at,
		        CASE WHEN f.position IS NOT NULL OR EXISTS (SELECT 1 FROM federation_received_asset_files x
		                                                    WHERE x.received_asset_id = pv.received_asset_id AND x.object_hash = pv.content_hash)
		             THEN pv.content_hash END,
		        f.position
		  FROM federation_received_asset_provenance pv
		  LEFT JOIN federation_received_asset_files f ON f.received_asset_id = pv.received_asset_id
		   AND f.position = pv.file_position AND f.object_hash = pv.content_hash
		 WHERE pv.received_asset_id = $1 AND pv.peer_id = $2
		 ORDER BY pv.received_at DESC, pv.id DESC
		 LIMIT $3`, id, peerID, preservationLimit+1)
		if err != nil {
			return fmt.Errorf("receivedassets: reported events: %w", err)
		}
		for rows.Next() {
			var e openapi.ReceivedAssetReportedEvent
			var at, received time.Time
			if err := rows.Scan(&e.EventType, &e.Outcome, &at, &received, &e.Sha256, &e.FilePosition); err != nil {
				rows.Close()
				return fmt.Errorf("receivedassets: reported events: %w", err)
			}
			e.DateTime, e.ReceivedAt = at.UTC(), received.UTC()
			if len(body.ReportedByOrigin) == preservationLimit {
				body.ReportedByOriginTruncated = true
				continue
			}
			body.ReportedByOrigin = append(body.ReportedByOrigin, e)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return fmt.Errorf("receivedassets: reported events: %w", err)
		}
		// This instance's own files and arrival checks.
		rows, err = tx.Query(ctx, `SELECT position, role, object_hash, state, verified_at
		  FROM federation_received_asset_files WHERE received_asset_id = $1 ORDER BY position`, id)
		if err != nil {
			return fmt.Errorf("receivedassets: checked files: %w", err)
		}
		for rows.Next() {
			var f openapi.ReceivedAssetCheckedFile
			if err := rows.Scan(&f.Position, &f.Role, &f.Sha256, &f.State, &f.VerifiedAt); err != nil {
				rows.Close()
				return fmt.Errorf("receivedassets: checked files: %w", err)
			}
			body.CheckedHere.Files = append(body.CheckedHere.Files, f)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return fmt.Errorf("receivedassets: checked files: %w", err)
		}
		rows, err = tx.Query(ctx, `SELECT event_type, outcome, reason, occurred_at, file_position, object_hash
		  FROM federation_transfer_events WHERE received_asset_id = $1
		 ORDER BY occurred_at DESC, id DESC LIMIT $2`, id, preservationLimit+1)
		if err != nil {
			return fmt.Errorf("receivedassets: checked events: %w", err)
		}
		for rows.Next() {
			var e openapi.ReceivedAssetCheckedEvent
			var at time.Time
			if err := rows.Scan(&e.EventType, &e.Outcome, &e.Reason, &at, &e.FilePosition, &e.Sha256); err != nil {
				rows.Close()
				return fmt.Errorf("receivedassets: checked events: %w", err)
			}
			e.OccurredAt = at.UTC()
			if len(body.CheckedHere.Events) == preservationLimit {
				body.CheckedHere.EventsTruncated = true
				continue
			}
			body.CheckedHere.Events = append(body.CheckedHere.Events, e)
		}
		rows.Close()
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	if !visible {
		w, ok, werr := h.withdrawal(ctx, caller, id)
		if werr != nil {
			return nil, werr
		}
		if ok {
			return openapi.GetReceivedAssetPreservation410JSONResponse(w), nil
		}
		return openapi.GetReceivedAssetPreservation404JSONResponse{NotFoundJSONResponse: notFound()}, nil
	}
	return openapi.GetReceivedAssetPreservation200JSONResponse{Body: body,
		Headers: openapi.GetReceivedAssetPreservation200ResponseHeaders{CacheControl: noStore()}}, nil
}
