// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// What the origin sent (#1577, spec v1 §17.4, ADR 0101): after a signed GET
// of the original file route has written the whole body, the handler hands
// the facts of that request to a TransferRecorder, which keeps them as this
// instance's own transfer event (federation_origin_transfer_events,
// migration 00135; production: OriginTransferEvents below). That row is the
// sender's own PREMIS `transfer` record. The same statement writes the
// obligation to tell that peer about it (federation_origin_provenance_work,
// migration 00136), which assetsend.ProvenanceWork decides later: the event
// and its obligation commit together, and an event recorded before 00136
// has none.
//
// Only checked facts of the actual request are recorded: the asset, its
// owner, the peer and the share the #1573 decision allowed, the key the
// request was signed with (and the peer actor, for an actor key), the hash
// and size the decision validated, the bytes the copy wrote and when. No
// version is recorded: the original route serves the asset's stored
// original by hash, not a version. A HEAD, a refusal, an unavailable object
// and a short or failed copy record nothing (serveObject). The record is
// written after the body, so it can never change the response: a failure to
// write it is logged and kept in the served audit row (transfer_record_error),
// never reported as a recorded event. The write survives the request's
// cancellation but is bounded by TransferRecordTimeout (Deps.TransferTimeout),
// since the response's final buffered bytes wait for the handler to return.
// A completed copy says nothing about receipt or fixity on the peer.
//
// The peer, share and owner are kept as snapshots of the decision, with no
// foreign key (as the receiver's ledger, migration 00089): removing the
// peer or the share, or changing or removing the owner, leaves the asset's
// history in place, and never prevents recording a copy already allowed.
// They are history, never a live permission. The row goes with its asset.

package cas

import (
	"context"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// TransferRecordTimeout bounds one RecordOriginTransfer call from the
// handler: a single-row INSERT, given the same bound as the inbox's one
// bounded list application (keyListApplyTimeout). Well above a healthy
// write, short enough that a stalled pool cannot hold a finished response
// for long.
const TransferRecordTimeout = 5 * time.Second

// OriginTransfer is one completed copy of an original file to a peer.
type OriginTransfer struct {
	AssetID           uuid.UUID
	OwnerUserRef      int64
	PeerID            uuid.UUID
	ShareID           uuid.UUID
	SignerKeyID       string
	RequesterActorURI string // "" for the peer's instance key
	ByteClass         string // ClassOriginal
	SHA256            string
	Size              int64
	BytesSent         int64
	StartedAt         time.Time
	CompletedAt       time.Time
}

// TransferRecorder keeps an OriginTransfer and returns its event id.
type TransferRecorder interface {
	RecordOriginTransfer(ctx context.Context, t OriginTransfer) (uuid.UUID, error)
}

// TransferDB is the database OriginTransferEvents writes to (a pool or a
// transaction).
type TransferDB interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// OriginTransferEvents keeps OriginTransfer rows in
// federation_origin_transfer_events, one immutable row per completed copy.
type OriginTransferEvents struct{ DB TransferDB }

var _ TransferRecorder = OriginTransferEvents{}

// RecordOriginTransfer writes one event and, in the same statement, its
// pending provenance obligation, and returns the event's id. An empty
// RequesterActorURI (the peer's instance key) is stored as NULL. The
// database refuses an incomplete copy (bytes_sent must equal size_bytes), a
// class other than original and a malformed hash, and then writes neither.
func (e OriginTransferEvents) RecordOriginTransfer(ctx context.Context, t OriginTransfer) (uuid.UUID, error) {
	var actor *string
	if t.RequesterActorURI != "" {
		actor = &t.RequesterActorURI
	}
	var id uuid.UUID
	err := e.DB.QueryRow(ctx, `WITH ev AS (
		INSERT INTO federation_origin_transfer_events
		(asset_id, owner_user_ref, peer_id, share_id, signer_key_id, requester_actor_uri, byte_class,
		 object_hash, size_bytes, bytes_sent, started_at, completed_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12) RETURNING id),
		work AS (INSERT INTO federation_origin_provenance_work (transfer_event_id) SELECT id FROM ev)
		SELECT id FROM ev`,
		t.AssetID, t.OwnerUserRef, t.PeerID, t.ShareID, t.SignerKeyID, actor, t.ByteClass,
		t.SHA256, t.Size, t.BytesSent, t.StartedAt, t.CompletedAt).Scan(&id)
	return id, err
}
