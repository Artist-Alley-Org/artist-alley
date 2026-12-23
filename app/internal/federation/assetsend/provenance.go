// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// aa:Provenance of a completed original transfer (#1577, spec v1 §17.4,
// ADR 0101): the origin tells the peer it sent an asset's original to that
// it wrote the whole body, as the PREMIS `transfer` event it recorded when
// the CAS route finished (cas.OriginTransferEvents, migration 00135).
//
// # What it says
//
// One event, eventType `transfer`, outcome `success`: the origin wrote
// every byte of the stored original to that peer in one signed GET. Its
// dateTime is the recorded completion, its object the canonical local asset
// (also the envelope object) and contentUri the recorded hash. It is not
// the peer's receipt or fixity result, which the peer records itself. No
// version is named: the original route serves by hash, and the same bytes
// can stand in several versions, so a version cannot be proven. The one
// agent is this instance's actor as the executing program. Nothing about
// the request (the requesting actor or key), the share, the audit, storage,
// retention, software versions or any text of the asset is projected.
//
// # When it is recorded (RecordProvenance)
//
// The obligation (federation_origin_provenance_work, migration 00136) was
// written with the event. ProvenanceWork (provenance_work.go) calls
// RecordProvenance in its transaction, which holds the asset row FOR SHARE;
// an aa:Provenance is recorded only when all of these hold now, for the
// event's own asset, peer and share (their recorded ids, never a peer or
// share recreated since):
//
//   - the asset is local and live, public or team, owned by the event's
//     owner, who has a username, and its stored original still has the
//     event's hash (the current authoritative hash: with no version, the
//     bytes must still be the asset's);
//   - the peer is enabled and connected, with archival-1 and
//     original-transfer-1 in its stored intersection;
//   - the share is a live, unexpired, peer-wide original-file share of the
//     asset to the peer with its aa:Share recorded (a grant named to one
//     user, or of another object, has no provable bound recipient);
//   - the highest aa:AssetVersion of the asset delivered to this peer
//     (its outbox row sent) lists those bytes as its original
//     (federation_asset_announcement_claims, written at its delivery), and
//     was announced by the owner. Its actor URI is the activity's actor,
//     exactly: the receiver keeps a claim only from the actor its record
//     was announced by.
//
// An announcement to this peer that is recorded but not delivered yet,
// with none delivered, leaves the obligation pending (retried, bounded);
// anything else declines it for good, and the event stays local evidence.
//
// # What is sent (Source.ProvenanceMember, per delivery)
//
// Every check is made again at each attempt against the live rows, with
// the recorded ids: the activity is this local aa:Provenance of this asset
// by its owner; the delivery is to the recorded peer only; the share's
// aa:Share was delivered (until then the delivery waits); the recorded
// announcement is still delivered and lists the bytes, and so does the
// highest one delivered to the peer, under the same actor. The aa:event is
// built from the immutable transfer event read by its id, asset, peer and
// share together, so the same bytes are sent on every attempt. Any failure
// is a final refusal (federation.ErrNotFederated) of that delivery.
package assetsend

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/activities"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/activities/emit"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation"
)

// The reasons a provenance obligation is declined (ProvenanceDecision).
const (
	ProvenanceAssetUnavailable  = "asset_unavailable"
	ProvenanceOwnerChanged      = "owner_changed"
	ProvenanceTierRefused       = "sensitivity_refused"
	ProvenanceBytesChanged      = "bytes_changed"
	ProvenancePeerUnavailable   = "peer_unavailable"
	ProvenanceProfile           = "profile_not_negotiated"
	ProvenanceShareEnded        = "share_ended"
	ProvenanceNotAnnounced      = "not_announced"
	ProvenanceActorChanged      = "actor_changed"
	ProvenanceRetriesExhausted  = "retries_exhausted"
	ProvenanceAwaitingAnnounced = "awaiting_announcement" // pending only
)

// provenanceDetail is the aa:event detail: what success means here.
const provenanceDetail = "The origin wrote the whole original file to this peer in one signed request. This is not the peer's receipt or fixity result."

// ProvenanceTransfer is one origin transfer event to decide: its id and the
// ids it was recorded with.
type ProvenanceTransfer struct {
	EventID uuid.UUID
	AssetID uuid.UUID
	PeerID  uuid.UUID
	ShareID uuid.UUID
	BaseURL string
}

// ProvenanceDecision is what RecordProvenance decided: an activity, a
// pending retry (Retry) or a final decline, with its reason.
type ProvenanceDecision struct {
	ActivityID uuid.UUID
	Retry      bool
	Reason     string
}

// provenanceFacts are the live rows one transfer event is checked against.
type provenanceFacts struct {
	hash, eventOwnerName                 string
	completed                            time.Time
	eventOwner                           int64
	assetFound, assetLive                bool
	assetOwner                           *int64
	sensitivity, fileHash                string
	peerFound, peerUsable, peerProfiles  bool
	peerURL                              string
	shareFound, shareLive                bool
	shareActivityID                      *uuid.UUID
	announcement                         uuid.UUID
	announcedActor                       string
	announcedOwner                       *int64
	announcedCovers, announced, inFlight bool
}

type queryRower interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// readProvenanceFacts reads the event (by its id, asset, peer and share
// together: nothing of another peer's event) and the live rows it names.
// found is false when no such event exists.
func readProvenanceFacts(ctx context.Context, q queryRower, t ProvenanceTransfer) (f provenanceFacts, found bool, err error) {
	var name *string
	err = q.QueryRow(ctx, `
		SELECT e.object_hash, e.completed_at, e.owner_user_ref,
		       a.id IS NOT NULL, COALESCE(a.origin_server_id IS NULL AND a.deleted_at IS NULL, FALSE), a.owner_user_ref,
		       COALESCE(a.sensitivity, ''), COALESCE(a.file_hash, ''), u.username,
		       p.id IS NOT NULL, COALESCE(p.enabled AND p.status = 'connected', FALSE),
		       COALESCE(p.capabilities ? $5 AND p.capabilities ? $6, FALSE), COALESCE(p.instance_url, ''),
		       s.id IS NOT NULL,
		       COALESCE(s.object_kind = 'asset' AND s.object_id = e.asset_id AND s.peer_id = e.peer_id AND s.allow_original
		                AND s.target_user_url IS NULL AND s.revoked_at IS NULL AND (s.expires_at IS NULL OR s.expires_at > now())
		                AND s.granted_activity_id IS NOT NULL, FALSE),
		       s.granted_activity_id
		  FROM federation_origin_transfer_events e
		  LEFT JOIN assets a ON a.id = e.asset_id
		  LEFT JOIN "user" u ON u.ref = a.owner_user_ref
		  LEFT JOIN federation_peers p ON p.id = e.peer_id
		  LEFT JOIN federation_shares s ON s.id = e.share_id
		 WHERE e.id = $1 AND e.asset_id = $2 AND e.peer_id = $3 AND e.share_id = $4`,
		t.EventID, t.AssetID, t.PeerID, t.ShareID, federation.ProfileArchival1, federation.ProfileOriginalTransfer1).
		Scan(&f.hash, &f.completed, &f.eventOwner, &f.assetFound, &f.assetLive, &f.assetOwner, &f.sensitivity, &f.fileHash, &name,
			&f.peerFound, &f.peerUsable, &f.peerProfiles, &f.peerURL, &f.shareFound, &f.shareLive, &f.shareActivityID)
	if errors.Is(err, pgx.ErrNoRows) {
		return f, false, nil
	}
	if err != nil {
		return f, false, fmt.Errorf("assetsend: read the transfer event: %w", err)
	}
	if name != nil {
		f.eventOwnerName = *name
	}
	f.completed = f.completed.UTC()
	// The highest announcement of the asset delivered to this peer, and
	// whether one is on its way when none was delivered.
	var status *string
	err = q.QueryRow(ctx, `
		SELECT act.id, COALESCE(act.actor_uri, ''), act.actor_user_ref,
		       c.files @> jsonb_build_array(jsonb_build_object('role', 'original', 'sha256', $3::text))
		  FROM federation_asset_announcement_claims c
		  JOIN activities act ON act.id = c.activity_id AND act.activity_type = $4 AND act.source = 'local'
		                     AND act.object_kind = 'asset' AND act.object_local_id = c.asset_id::text
		  JOIN federation_outbox o ON o.activity_id = c.activity_id AND o.peer_id = c.peer_id
		                          AND o.target_user_url IS NULL AND o.status = 'sent'
		 WHERE c.peer_id = $1 AND c.asset_id = $2
		 ORDER BY c.version_number DESC, c.recorded_at DESC, act.id
		 LIMIT 1`, t.PeerID, t.AssetID, f.hash, string(federation.ActivityAAAssetVersion)).
		Scan(&f.announcement, &f.announcedActor, &f.announcedOwner, &f.announcedCovers)
	switch {
	case err == nil:
		f.announced = true
	case errors.Is(err, pgx.ErrNoRows):
		err = q.QueryRow(ctx, `
			SELECT o.status FROM activities act
			  JOIN federation_outbox o ON o.activity_id = act.id AND o.peer_id = $1 AND o.target_user_url IS NULL
			 WHERE act.activity_type = $3 AND act.source = 'local' AND act.object_kind = 'asset' AND act.object_local_id = $2
			   AND o.status = 'queued'
			 LIMIT 1`, t.PeerID, t.AssetID.String(), string(federation.ActivityAAAssetVersion)).Scan(&status)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return f, true, fmt.Errorf("assetsend: read the announcements in flight: %w", err)
		}
		f.inFlight = err == nil
	default:
		return f, true, fmt.Errorf("assetsend: read the delivered announcement: %w", err)
	}
	return f, true, nil
}

// decline returns the reason the facts refuse sending now ("" when they
// allow it) and whether that refusal may change by itself (an announcement
// still on its way).
func (f provenanceFacts) decline() (reason string, retry bool) {
	switch {
	case !f.assetFound || !f.assetLive:
		return ProvenanceAssetUnavailable, false
	case f.assetOwner == nil || *f.assetOwner != f.eventOwner:
		return ProvenanceOwnerChanged, false
	case f.eventOwnerName == "":
		return ProvenanceOwnerChanged, false
	case f.sensitivity != "public" && f.sensitivity != "team":
		return ProvenanceTierRefused, false
	case f.fileHash != f.hash:
		return ProvenanceBytesChanged, false
	case !f.peerFound || !f.peerUsable:
		return ProvenancePeerUnavailable, false
	case !f.peerProfiles:
		return ProvenanceProfile, false
	case !f.shareFound || !f.shareLive || f.shareActivityID == nil:
		return ProvenanceShareEnded, false
	case !f.announced && f.inFlight:
		return ProvenanceAwaitingAnnounced, true
	case !f.announced || !f.announcedCovers:
		return ProvenanceNotAnnounced, false
	case f.announcedOwner == nil || *f.announcedOwner != f.eventOwner || f.announcedActor == "":
		return ProvenanceActorChanged, false
	}
	return "", false
}

// RecordProvenance decides, inside tx, one transfer event's obligation
// (file header): it records one aa:Provenance and returns its id, or
// returns why it is not recorded now. ProvenanceWork calls it in a savepoint
// after locking the asset row FOR SHARE and then the obligation row (in the
// order a deletion takes them); RecordProvenance takes the asset row FOR
// SHARE itself too, so a caller without that lock gets it here.
func RecordProvenance(ctx context.Context, tx pgx.Tx, w *activities.Writer, t ProvenanceTransfer) (ProvenanceDecision, error) {
	if w == nil {
		return ProvenanceDecision{}, errors.New("assetsend: provenance needs a writer")
	}
	base := strings.TrimRight(t.BaseURL, "/")
	if !validOrigin(base) {
		return ProvenanceDecision{}, errors.New("assetsend: provenance needs this instance's origin")
	}
	if _, err := tx.Exec(ctx, `SELECT 1 FROM assets WHERE id = $1 FOR SHARE`, t.AssetID); err != nil {
		return ProvenanceDecision{}, fmt.Errorf("assetsend: lock the asset: %w", err)
	}
	f, found, err := readProvenanceFacts(ctx, tx, t)
	if err != nil {
		return ProvenanceDecision{}, err
	}
	if !found {
		return ProvenanceDecision{Reason: ProvenanceAssetUnavailable}, nil
	}
	if reason, retry := f.decline(); reason != "" {
		return ProvenanceDecision{Retry: retry, Reason: reason}, nil
	}
	actor := emit.ActorContext{UserRef: f.eventOwner, Username: f.eventOwnerName, BaseURL: base}
	if actor.URI() != f.announcedActor {
		// The owner's actor URI moved since the peer was told: the peer
		// keeps a claim only from the actor of its record.
		return ProvenanceDecision{Reason: ProvenanceActorChanged}, nil
	}
	em := emit.AssetProvenance(actor, emit.AssetProvenanceRef{
		TransferEventID: t.EventID, AssetID: t.AssetID, PeerID: t.PeerID, PeerURL: f.peerURL,
		ShareID: t.ShareID, ShareActivityID: *f.shareActivityID, AnnouncementID: f.announcement,
		ActorURI: f.announcedActor, Sensitivity: f.sensitivity, ObjectHash: f.hash,
		EventURI: actor.ObjectURI(activities.ObjectKindAsset, t.AssetID.String()) + "/events/" + t.EventID.String(),
	})
	row, err := w.RecordActivity(ctx, tx, em.Activity)
	if err != nil {
		return ProvenanceDecision{}, fmt.Errorf("assetsend: record the aa:Provenance: %w", err)
	}
	return ProvenanceDecision{ActivityID: row.ID}, nil
}

// provenancePayload is an aa:Provenance's local record
// (emit.AssetProvenance).
type provenancePayload struct {
	TransferEventID uuid.UUID `json:"transfer_event_id"`
	AssetID         uuid.UUID `json:"asset_id"`
	PeerID          uuid.UUID `json:"target_peer_id"`
	ShareID         uuid.UUID `json:"share_id"`
	ShareActivityID uuid.UUID `json:"share_activity_id"`
	AnnouncementID  uuid.UUID `json:"announcement_activity_id"`
	Sensitivity     string    `json:"sensitivity"`
	ObjectHash      string    `json:"object_hash"`
	EventURI        string    `json:"event_uri"`
}

// refusedProvenance is a final refusal of an aa:Provenance delivery.
func refusedProvenance(format string, args ...any) error {
	return fmt.Errorf("%w: aa:Provenance: %s", federation.ErrNotFederated, fmt.Sprintf(format, args...))
}

// ProvenanceMember is the aa:event member of one aa:Provenance delivery of
// activityID to peerID (file header), or the reason it is not sent now
// (ErrNotReady) or ever (federation.ErrNotFederated).
func (s Source) ProvenanceMember(ctx context.Context, activityID, peerID uuid.UUID, objectURI string, rawPayload []byte) (json.RawMessage, error) {
	// #1776: a record naming a fixity check is a fixity event
	// (fixity_provenance.go), with its own checks; a record naming both
	// events, or neither, is refused below.
	var kind map[string]json.RawMessage
	if json.Unmarshal(rawPayload, &kind) == nil {
		_, fixity := kind[emit.ProvenanceFixityEventKey]
		_, transfer := kind[emit.ProvenanceTransferEventKey]
		if fixity && transfer {
			return nil, refusedProvenance("the local record names both a transfer and a fixity check")
		}
		if fixity {
			return s.fixityMember(ctx, activityID, peerID, objectURI, rawPayload)
		}
	}
	var p provenancePayload
	if err := json.Unmarshal(rawPayload, &p); err != nil || p.TransferEventID == uuid.Nil || p.AssetID == uuid.Nil ||
		p.PeerID == uuid.Nil || p.ShareID == uuid.Nil || p.ShareActivityID == uuid.Nil || p.AnnouncementID == uuid.Nil ||
		p.Sensitivity == "" || p.ObjectHash == "" || p.EventURI == "" {
		return nil, refusedProvenance("the local record does not name its event, asset, peer, share, announcement, tier and bytes")
	}
	if peerID != p.PeerID {
		return nil, refusedProvenance("the delivery is not to the peer the bytes went to")
	}
	origin := federation.OriginOf(objectURI)
	if origin == "" || objectURI != origin+"/assets/"+p.AssetID.String() {
		return nil, refusedProvenance("the object is not the transferred asset")
	}
	var (
		isThis    bool
		actorURI  string
		actorUser *int64
	)
	err := s.Pool.QueryRow(ctx, `SELECT (activity_type = $2 AND source = 'local' AND object_kind = 'asset'
		        AND object_local_id = $3 AND object_uri = $4) IS TRUE, COALESCE(actor_uri, ''), actor_user_ref
		  FROM activities WHERE id = $1`, activityID, string(federation.ActivityAAProvenance), p.AssetID.String(), objectURI).
		Scan(&isThis, &actorURI, &actorUser)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, refusedProvenance("the activity no longer exists")
	}
	if err != nil {
		return nil, fmt.Errorf("assetsend: read the aa:Provenance: %w", err)
	}
	if !isThis {
		return nil, refusedProvenance("the activity is not a local aa:Provenance of the asset")
	}
	f, found, err := readProvenanceFacts(ctx, s.Pool, ProvenanceTransfer{EventID: p.TransferEventID, AssetID: p.AssetID,
		PeerID: p.PeerID, ShareID: p.ShareID})
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, refusedProvenance("the transfer event is not this asset's, peer's and share's")
	}
	if reason, _ := f.decline(); reason != "" {
		if reason == ProvenanceProfile {
			return nil, fmt.Errorf("%w: %w: aa:Provenance: the peer does not hold archival-1 and original-transfer-1",
				federation.ErrNotFederated, federation.ErrProfileNotNegotiated)
		}
		return nil, refusedProvenance("%s", reason)
	}
	switch {
	case actorUser == nil || *actorUser != f.eventOwner:
		return nil, refusedProvenance("the asset is no longer owned by the activity's actor")
	case actorURI != f.announcedActor:
		return nil, refusedProvenance("the peer's announcement is not by the activity's actor")
	case f.sensitivity != p.Sensitivity:
		return nil, refusedProvenance("the asset's tier changed (%s, recorded %s)", f.sensitivity, p.Sensitivity)
	case f.hash != p.ObjectHash:
		return nil, refusedProvenance("the event's bytes are not the recorded ones")
	case *f.shareActivityID != p.ShareActivityID:
		return nil, refusedProvenance("the share is not the recorded grant")
	}
	// The recorded announcement is still delivered and lists the bytes.
	var recorded bool
	if err := s.Pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM federation_asset_announcement_claims c
		  JOIN activities act ON act.id = c.activity_id AND act.actor_uri = $4
		  JOIN federation_outbox o ON o.activity_id = c.activity_id AND o.peer_id = c.peer_id
		                          AND o.target_user_url IS NULL AND o.status = 'sent'
		 WHERE c.activity_id = $1 AND c.peer_id = $2 AND c.asset_id = $3
		   AND c.files @> jsonb_build_array(jsonb_build_object('role', 'original', 'sha256', $5::text)))`,
		p.AnnouncementID, p.PeerID, p.AssetID, actorURI, p.ObjectHash).Scan(&recorded); err != nil {
		return nil, fmt.Errorf("assetsend: read the recorded announcement: %w", err)
	}
	if !recorded {
		return nil, refusedProvenance("the recorded announcement is not delivered with these bytes")
	}
	if err := s.shareDelivered(ctx, p.ShareID, p.AssetID, p.PeerID, p.ShareActivityID); err != nil {
		return nil, err
	}
	ev := federation.ArchivalEvent{
		ID:        p.EventURI,
		EventType: "transfer",
		DateTime:  f.completed.Format(time.RFC3339Nano),
		Detail:    provenanceDetail,
		Outcome:   "success",
		Object:    federation.ArchivalEventObject{Asset: objectURI, ContentURI: "cas://" + f.hash},
		Agents:    []federation.ArchivalEventAgent{{Role: "executing-program", Actor: origin + "/federation/instance"}},
	}
	if err := ev.Validate(); err != nil {
		return nil, fmt.Errorf("%w: aa:Provenance: %w", federation.ErrNotFederated, err)
	}
	raw, err := json.Marshal(ev)
	if err != nil {
		return nil, err
	}
	return raw, nil
}
