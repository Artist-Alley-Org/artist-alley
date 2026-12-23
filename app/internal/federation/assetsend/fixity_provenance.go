// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// aa:Provenance of this instance's own fixity checks of asset originals
// (#1776, ADR 0110 §6, spec v1 §17.4, ADR 0101): the origin tells a peer
// that was told about an original what a later local check of those bytes
// found, as one PREMIS `fixity-check` event. The transfer event
// (provenance.go) and its obligations are unchanged and separate.
//
// # Which checks, and to whom (migration 00147)
//
// The obligation (federation_origin_fixity_work) is written by a trigger
// in the transaction that records the check, for exactly the peers then
// eligible: a local fixity-check of the `original` variant after the
// migration's cutoff, of a local, live, public or team, owned asset, for a
// peer enabled, connected, not blocked, with archival-1 and
// original-transfer-1, holding a live peer-wide original-file share with
// its aa:Share recorded, and delivered an aa:AssetVersion listing those
// bytes as an original strictly before the check (sent_at < occurred_at).
// The row keeps that eligible authority (owner, share, grant activity,
// announcement). Nothing adds a peer later: a later announcement, regrant
// or upgrade makes no earlier check eligible, and derived variants, older
// history, other assets' checks and format identifications never travel.
//
// # Recording (FixityWork, RecordFixityProvenance)
//
// One call decides one due pending row in one transaction, claimed as the
// transfer work claims its rows (the asset FOR SHARE SKIP LOCKED, then the
// row FOR UPDATE SKIP LOCKED). The row's ids are checked against the live
// rows: the check is still that asset's original fixity check, strictly
// after the cutoff; the asset is local, live, public or team and still owned
// by the recorded owner, who has a username, and its current original is
// still the checked bytes (the event names no version, so the peer binds it
// to its current record, as for a transfer event); the peer is still
// enabled, connected, unblocked and holds both profiles; the recorded share
// is still the live peer-wide original share with the recorded grant
// activity; the recorded announcement is still delivered to that peer,
// lists the bytes, at exactly the recorded sent_at, strictly before the
// check; the highest announcement of the asset delivered to the peer also
// lists the bytes (the transfer event's rule: a newer, incompatible one
// refuses the stale event, a newer one with the same bytes keeps it); and
// both are by the owner under the actor URI this instance mints for them
// now. A later announcement or grant never stands in for the pinned one. Then one aa:Provenance is
// recorded and the row is decided 'recorded' with it in the same
// transaction, or declined with its reason for good; a decided row never
// changes (the table's trigger), so no check is ever claimed twice for one
// peer. A recording that fails for its row is rolled back to a savepoint
// and counted, with the transfer work's bounded backoff.
//
// # What is sent (Source.ProvenanceMember, per delivery)
//
// The same checks again against the live rows, for the recorded peer only,
// plus: the activity is this local aa:Provenance of the asset by its owner
// and the obligation recorded it; the tier is the recorded one; the share's
// aa:Share was delivered. The aa:event is built from the immutable check
// read by its id: `id` the asset's object URI, /events/, the check's id
// (one identity however many versions hold the bytes, and the same on
// every attempt); `eventType` fixity-check; `dateTime` the check's
// occurred_at; `outcome` the check's; `outcomeDetail` the one fixed
// sentence of its outcome reason; `object` the asset and `contentUri` the
// checked bytes, with no version; and one agent, this instance's actor as
// the executing program. The sweep run, generation, digests, sizes, status,
// algorithm and software name and version stay local.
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
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/activities"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/activities/emit"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation"
)

// FixityOutcomeUnknown declines a check whose outcome reason has no fixed
// sentence (a reason added locally later): nothing but the allowlist
// travels.
const FixityOutcomeUnknown = "outcome_unknown"

// fixityOutcomeDetail is the one sentence each local outcome reason
// (asset_preservation_events.outcome_reason) is sent as, and the outcome it
// must have. Nothing else of the check is described.
var fixityOutcomeDetail = map[string]struct{ outcome, sentence string }{
	"digest_match":       {"success", "The origin read the whole stored original and its SHA-256 digest matched the recorded digest."},
	"no_recorded_digest": {"warning", "The origin read the whole stored original but held no recorded digest to compare it with."},
	"checksum_mismatch":  {"failure", "The origin read the stored original and its SHA-256 digest did not match the recorded digest."},
	"size_mismatch":      {"failure", "The origin read the stored original and its size did not match the recorded size."},
	"missing_object":     {"failure", "The origin did not find the stored original."},
	"read_error":         {"failure", "The origin could not read the stored original."},
}

// FixityObligation is one fixity obligation to decide: its ids and the
// eligible authority it was written with.
type FixityObligation struct {
	EventID         uuid.UUID
	PeerID          uuid.UUID
	AssetID         uuid.UUID
	OwnerUserRef    int64
	ShareID         uuid.UUID
	ShareActivityID uuid.UUID
	AnnouncementID  uuid.UUID
	// AnnouncedAt is when that announcement's delivery to the peer was
	// recorded sent (its outbox sent_at), as the obligation kept it.
	AnnouncedAt time.Time
	BaseURL     string
}

// FixityBeforeCutoff declines a check whose time is not strictly after the
// migration's cutoff (federation_origin_fixity_cutoff).
const FixityBeforeCutoff = "before_cutoff"

// fixityFacts are the live rows one obligation is checked against.
type fixityFacts struct {
	eventFound                          bool
	hash, outcome, reason               string
	occurred                            time.Time
	assetFound, assetLive               bool
	assetOwner                          *int64
	ownerName, sensitivity              string
	peerFound, peerUsable, peerProfiles bool
	peerURL                             string
	shareLive                           bool
	announcedOK                         bool
	announcedActor                      string
	announcedOwner                      *int64
	// announcedSent is the pinned announcement's sent_at now; cutoff the
	// migration's.
	announcedSent, cutoff time.Time
	// fileHash is the asset's current original; highest* the highest
	// announcement of the asset delivered to the peer, as the transfer
	// event's eligibility reads it (readProvenanceFacts).
	fileHash                    string
	highestFound, highestCovers bool
	highestActor                string
	highestOwner                *int64
}

// readFixityFacts reads the check by its id and asset (only an original
// fixity check of that asset), and the live rows the obligation names, in
// one statement.
func readFixityFacts(ctx context.Context, q queryRower, o FixityObligation) (f fixityFacts, err error) {
	var name *string
	err = q.QueryRow(ctx, `
		SELECT e.id IS NOT NULL, COALESCE(e.object_hash, ''), COALESCE(e.outcome, ''), COALESCE(e.outcome_reason, ''),
		       COALESCE(e.occurred_at, 'epoch'::timestamptz),
		       a.id IS NOT NULL, COALESCE(a.origin_server_id IS NULL AND a.deleted_at IS NULL, FALSE), a.owner_user_ref,
		       u.username, COALESCE(a.sensitivity, ''),
		       p.id IS NOT NULL, COALESCE(p.enabled AND p.status = 'connected' AND NOT p.blocked, FALSE),
		       COALESCE(jsonb_typeof(p.capabilities) = 'array' AND p.capabilities ? $7 AND p.capabilities ? $8, FALSE),
		       COALESCE(p.instance_url, ''),
		       EXISTS (SELECT 1 FROM federation_shares s
		                WHERE s.id = $4 AND s.object_kind = 'asset' AND s.object_id = $2 AND s.peer_id = $3 AND s.allow_original
		                  AND s.target_user_url IS NULL AND s.revoked_at IS NULL AND (s.expires_at IS NULL OR s.expires_at > now())
		                  AND s.granted_activity_id = $5),
		       COALESCE(ann.ok, FALSE), COALESCE(ann.actor_uri, ''), ann.actor_user_ref,
		       COALESCE(ann.sent_at, 'epoch'::timestamptz), (SELECT c.cutoff FROM federation_origin_fixity_cutoff c),
		       COALESCE(a.file_hash, ''),
		       hi.activity_id IS NOT NULL, COALESCE(hi.covers, FALSE), COALESCE(hi.actor_uri, ''), hi.actor_user_ref
		  FROM (SELECT 1) one
		  LEFT JOIN asset_preservation_events e ON e.id = $1 AND e.asset_id = $2 AND e.source = 'local'
		                                       AND e.event_type = 'fixity-check' AND e.variant_key = 'original'
		  LEFT JOIN assets a ON a.id = $2
		  LEFT JOIN "user" u ON u.ref = a.owner_user_ref
		  LEFT JOIN federation_peers p ON p.id = $3
		  LEFT JOIN LATERAL (
		        SELECT TRUE AS ok, act.actor_uri, act.actor_user_ref, o.sent_at
		          FROM federation_asset_announcement_claims c
		          JOIN activities act ON act.id = c.activity_id AND act.activity_type = $9 AND act.source = 'local'
		                             AND act.object_kind = 'asset' AND act.object_local_id = $2::text
		          JOIN federation_outbox o ON o.activity_id = c.activity_id AND o.peer_id = c.peer_id
		                                  AND o.target_user_url IS NULL AND o.status = 'sent'
		         WHERE c.activity_id = $6 AND c.peer_id = $3 AND c.asset_id = $2
		           AND c.files @> jsonb_build_array(jsonb_build_object('role', 'original', 'sha256', e.object_hash))) ann ON TRUE
		  LEFT JOIN LATERAL (
		        SELECT c.activity_id, act.actor_uri, act.actor_user_ref,
		               c.files @> jsonb_build_array(jsonb_build_object('role', 'original', 'sha256', e.object_hash)) AS covers
		          FROM federation_asset_announcement_claims c
		          JOIN activities act ON act.id = c.activity_id AND act.activity_type = $9 AND act.source = 'local'
		                             AND act.object_kind = 'asset' AND act.object_local_id = c.asset_id::text
		          JOIN federation_outbox o ON o.activity_id = c.activity_id AND o.peer_id = c.peer_id
		                                  AND o.target_user_url IS NULL AND o.status = 'sent'
		         WHERE c.peer_id = $3 AND c.asset_id = $2
		         ORDER BY c.version_number DESC, c.recorded_at DESC, act.id
		         LIMIT 1) hi ON TRUE`,
		o.EventID, o.AssetID, o.PeerID, o.ShareID, o.ShareActivityID, o.AnnouncementID,
		federation.ProfileArchival1, federation.ProfileOriginalTransfer1, string(federation.ActivityAAAssetVersion)).
		Scan(&f.eventFound, &f.hash, &f.outcome, &f.reason, &f.occurred, &f.assetFound, &f.assetLive, &f.assetOwner, &name,
			&f.sensitivity, &f.peerFound, &f.peerUsable, &f.peerProfiles, &f.peerURL, &f.shareLive,
			&f.announcedOK, &f.announcedActor, &f.announcedOwner, &f.announcedSent, &f.cutoff,
			&f.fileHash, &f.highestFound, &f.highestCovers, &f.highestActor, &f.highestOwner)
	if err != nil {
		return f, fmt.Errorf("assetsend: read the fixity obligation: %w", err)
	}
	if name != nil {
		f.ownerName = *name
	}
	f.occurred, f.announcedSent, f.cutoff = f.occurred.UTC(), f.announcedSent.UTC(), f.cutoff.UTC()
	return f, nil
}

// decline returns the closed reason the facts refuse sending ("" when they
// allow it), and the actor this instance mints for the owner now.
func (f fixityFacts) decline(o FixityObligation, base string) (reason string, actor emit.ActorContext) {
	actor = emit.ActorContext{UserRef: o.OwnerUserRef, Username: f.ownerName, BaseURL: base}
	d, known := fixityOutcomeDetail[f.reason]
	switch {
	case !f.eventFound || !f.assetFound || !f.assetLive:
		return ProvenanceAssetUnavailable, actor
	case !f.occurred.After(f.cutoff):
		return FixityBeforeCutoff, actor
	case !known || d.outcome != f.outcome:
		return FixityOutcomeUnknown, actor
	case f.assetOwner == nil || *f.assetOwner != o.OwnerUserRef || f.ownerName == "":
		return ProvenanceOwnerChanged, actor
	case f.sensitivity != "public" && f.sensitivity != "team":
		return ProvenanceTierRefused, actor
	case f.fileHash != f.hash:
		// The event names no version, so the peer binds it to its current
		// record: the checked bytes must still be the asset's original.
		return ProvenanceBytesChanged, actor
	case !f.peerFound || !f.peerUsable:
		return ProvenancePeerUnavailable, actor
	case !f.peerProfiles:
		return ProvenanceProfile, actor
	case !f.shareLive:
		return ProvenanceShareEnded, actor
	case !f.announcedOK || !f.announcedSent.Equal(o.AnnouncedAt.UTC()) || !f.announcedSent.Before(f.occurred):
		// The pinned announcement: still delivered with these bytes, at
		// exactly the recorded instant, strictly before the check. A later
		// announcement never stands in for it.
		return ProvenanceNotAnnounced, actor
	case !f.highestFound || !f.highestCovers:
		// The transfer event's rule too: the highest announcement delivered
		// to the peer lists these bytes, so its current record holds them.
		return ProvenanceNotAnnounced, actor
	case f.announcedOwner == nil || *f.announcedOwner != o.OwnerUserRef || f.announcedActor == "" || f.announcedActor != actor.URI(),
		f.highestOwner == nil || *f.highestOwner != o.OwnerUserRef || f.highestActor != f.announcedActor:
		return ProvenanceActorChanged, actor
	}
	return "", actor
}

// RecordFixityProvenance decides, inside tx, one claimed fixity obligation
// (file header): it records one aa:Provenance and returns its id, or the
// closed reason it is declined. It takes the asset row FOR SHARE.
func RecordFixityProvenance(ctx context.Context, tx pgx.Tx, w *activities.Writer, o FixityObligation) (ProvenanceDecision, error) {
	if w == nil {
		return ProvenanceDecision{}, errors.New("assetsend: fixity provenance needs a writer")
	}
	base := strings.TrimRight(o.BaseURL, "/")
	if !validOrigin(base) {
		return ProvenanceDecision{}, errors.New("assetsend: fixity provenance needs this instance's origin")
	}
	if _, err := tx.Exec(ctx, `SELECT 1 FROM assets WHERE id = $1 FOR SHARE`, o.AssetID); err != nil {
		return ProvenanceDecision{}, fmt.Errorf("assetsend: lock the asset: %w", err)
	}
	f, err := readFixityFacts(ctx, tx, o)
	if err != nil {
		return ProvenanceDecision{}, err
	}
	reason, actor := f.decline(o, base)
	if reason != "" {
		return ProvenanceDecision{Reason: reason}, nil
	}
	em := emit.AssetFixityProvenance(actor, emit.AssetFixityProvenanceRef{
		FixityEventID: o.EventID, AssetID: o.AssetID, PeerID: o.PeerID, PeerURL: f.peerURL,
		ShareID: o.ShareID, ShareActivityID: o.ShareActivityID, AnnouncementID: o.AnnouncementID,
		ActorURI: f.announcedActor, Sensitivity: f.sensitivity, ObjectHash: f.hash,
		EventURI: actor.ObjectURI(activities.ObjectKindAsset, o.AssetID.String()) + "/events/" + o.EventID.String(),
	})
	row, err := w.RecordActivity(ctx, tx, em.Activity)
	if err != nil {
		return ProvenanceDecision{}, fmt.Errorf("assetsend: record the fixity aa:Provenance: %w", err)
	}
	return ProvenanceDecision{ActivityID: row.ID}, nil
}

// FixityRecorder decides one claimed fixity obligation inside tx;
// RecordFixityProvenance in production.
type FixityRecorder func(ctx context.Context, tx pgx.Tx, w *activities.Writer, o FixityObligation) (ProvenanceDecision, error)

// FixityWork decides fixity obligations (file header), with the transfer
// work's bounds.
type FixityWork struct {
	Pool        *pgxpool.Pool
	Writer      *activities.Writer
	BaseURL     string
	MaxAttempts int
	RetryBase   time.Duration
	// Recorder decides a claimed row; nil means RecordFixityProvenance.
	Recorder FixityRecorder
}

// FixityOutcome is what one FixityWork.RunOnce decided.
type FixityOutcome struct {
	EventID    uuid.UUID
	PeerID     uuid.UUID
	State      string // "recorded", "declined" or "pending"
	ActivityID uuid.UUID
	Reason     string
}

// RunOnce decides the oldest claimable due pending row. worked is false
// when none was due or claimable. On an error nothing is kept.
func (m FixityWork) RunOnce(ctx context.Context) (out FixityOutcome, worked bool, err error) {
	if m.Pool == nil || m.Writer == nil {
		return out, false, errors.New("assetsend: fixity work needs a pool and a writer")
	}
	if m.BaseURL == "" {
		return out, false, errors.New("assetsend: fixity work needs this instance's origin")
	}
	record := m.Recorder
	if record == nil {
		record = RecordFixityProvenance
	}
	err = pgx.BeginFunc(ctx, m.Pool, func(tx pgx.Tx) error {
		o, attempts, claimed, err := claimFixity(ctx, tx)
		if err != nil || !claimed {
			return err
		}
		worked = true
		o.BaseURL = m.BaseURL
		out, err = m.decide(ctx, tx, record, o, attempts)
		return err
	})
	if err != nil {
		return FixityOutcome{}, false, err
	}
	return out, worked, nil
}

// claimFixity claims one due pending row: the asset FOR SHARE SKIP LOCKED,
// then the row FOR UPDATE SKIP LOCKED, rechecked still pending and due.
func claimFixity(ctx context.Context, tx pgx.Tx) (o FixityObligation, attempts int, claimed bool, err error) {
	type candidate struct{ event, peer, asset uuid.UUID }
	rows, err := tx.Query(ctx, `SELECT preservation_event_id, peer_id, asset_id FROM federation_origin_fixity_work
		 WHERE state = 'pending' AND next_attempt_at <= now()
		 ORDER BY next_attempt_at, preservation_event_id, peer_id
		 LIMIT $1`, provenanceCandidates)
	if err != nil {
		return o, 0, false, fmt.Errorf("assetsend: read fixity work: %w", err)
	}
	var page []candidate
	for rows.Next() {
		var c candidate
		if err := rows.Scan(&c.event, &c.peer, &c.asset); err != nil {
			rows.Close()
			return o, 0, false, fmt.Errorf("assetsend: read fixity work: %w", err)
		}
		page = append(page, c)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return o, 0, false, fmt.Errorf("assetsend: read fixity work: %w", err)
	}
	for _, c := range page {
		var held bool
		err := tx.QueryRow(ctx, `SELECT TRUE FROM assets WHERE id = $1 FOR SHARE SKIP LOCKED`, c.asset).Scan(&held)
		if errors.Is(err, pgx.ErrNoRows) {
			continue
		}
		if err != nil {
			return o, 0, false, fmt.Errorf("assetsend: lock the asset for fixity work: %w", err)
		}
		err = tx.QueryRow(ctx, `SELECT preservation_event_id, peer_id, asset_id, owner_user_ref, share_id, share_activity_id,
		        announcement_activity_id, announced_at, attempts
		  FROM federation_origin_fixity_work
		 WHERE preservation_event_id = $1 AND peer_id = $2 AND asset_id = $3 AND state = 'pending' AND next_attempt_at <= now()
		 FOR UPDATE SKIP LOCKED`, c.event, c.peer, c.asset).Scan(&o.EventID, &o.PeerID, &o.AssetID, &o.OwnerUserRef,
			&o.ShareID, &o.ShareActivityID, &o.AnnouncementID, &o.AnnouncedAt, &attempts)
		if errors.Is(err, pgx.ErrNoRows) {
			continue
		}
		if err != nil {
			return o, 0, false, fmt.Errorf("assetsend: claim fixity work: %w", err)
		}
		return o, attempts, true, nil
	}
	return o, 0, false, nil
}

// decide records or declines the claimed row o, as the transfer work does.
func (m FixityWork) decide(ctx context.Context, tx pgx.Tx, record FixityRecorder, o FixityObligation, attempts int) (FixityOutcome, error) {
	maxAttempts := orInt(m.MaxAttempts, DefaultProvenanceMaxAttempts)
	retryBase := orDuration(m.RetryBase, DefaultProvenanceRetryBase)
	out := FixityOutcome{EventID: o.EventID, PeerID: o.PeerID}
	sp, err := tx.Begin(ctx)
	if err != nil {
		return out, fmt.Errorf("assetsend: fixity savepoint: %w", err)
	}
	d, recErr := record(ctx, sp, m.Writer, o)
	if recErr == nil {
		if err := sp.Commit(ctx); err != nil {
			return out, fmt.Errorf("assetsend: release the fixity savepoint: %w", err)
		}
	} else {
		if ctx.Err() != nil {
			return out, recErr
		}
		if err := sp.Rollback(ctx); err != nil {
			return out, errors.Join(recErr, fmt.Errorf("assetsend: roll back the fixity savepoint: %w", err))
		}
		d = ProvenanceDecision{Retry: true, Reason: ProvenanceRecordFailed}
	}
	out.ActivityID, out.Reason = d.ActivityID, d.Reason
	switch {
	case d.ActivityID != uuid.Nil:
		out.State = "recorded"
		_, err = tx.Exec(ctx, `UPDATE federation_origin_fixity_work
			SET state = 'recorded', activity_id = $3, attempts = attempts + 1, last_reason = NULL, decided_at = now()
			WHERE preservation_event_id = $1 AND peer_id = $2`, o.EventID, o.PeerID, d.ActivityID)
	case d.Retry && attempts+1 < maxAttempts:
		out.State = "pending"
		delay := min(retryBase<<min(attempts, 20), maxProvenanceRetry)
		_, err = tx.Exec(ctx, `UPDATE federation_origin_fixity_work
			SET attempts = attempts + 1, last_reason = $3, next_attempt_at = now() + make_interval(secs => $4)
			WHERE preservation_event_id = $1 AND peer_id = $2`, o.EventID, o.PeerID, d.Reason, delay.Seconds())
	default:
		reason := d.Reason
		if d.Retry {
			reason = ProvenanceRetriesExhausted
		}
		out.State, out.Reason = "declined", reason
		_, err = tx.Exec(ctx, `UPDATE federation_origin_fixity_work
			SET state = 'declined', reason = $3, last_reason = $4, attempts = attempts + 1, decided_at = now()
			WHERE preservation_event_id = $1 AND peer_id = $2`, o.EventID, o.PeerID, reason, d.Reason)
	}
	if err != nil {
		return out, fmt.Errorf("assetsend: decide fixity work: %w", err)
	}
	return out, nil
}

// fixityPayload is a fixity aa:Provenance's local record
// (emit.AssetFixityProvenance).
type fixityPayload struct {
	FixityEventID   uuid.UUID `json:"fixity_event_id"`
	AssetID         uuid.UUID `json:"asset_id"`
	PeerID          uuid.UUID `json:"target_peer_id"`
	ShareID         uuid.UUID `json:"share_id"`
	ShareActivityID uuid.UUID `json:"share_activity_id"`
	AnnouncementID  uuid.UUID `json:"announcement_activity_id"`
	Sensitivity     string    `json:"sensitivity"`
	ObjectHash      string    `json:"object_hash"`
	EventURI        string    `json:"event_uri"`
}

// fixityMember is the aa:event member of one fixity aa:Provenance delivery
// (file header), or the reason it is not sent now (ErrNotReady) or ever
// (federation.ErrNotFederated).
func (s Source) fixityMember(ctx context.Context, activityID, peerID uuid.UUID, objectURI string, rawPayload []byte) (json.RawMessage, error) {
	var p fixityPayload
	if err := json.Unmarshal(rawPayload, &p); err != nil || p.FixityEventID == uuid.Nil || p.AssetID == uuid.Nil ||
		p.PeerID == uuid.Nil || p.ShareID == uuid.Nil || p.ShareActivityID == uuid.Nil || p.AnnouncementID == uuid.Nil ||
		p.Sensitivity == "" || p.ObjectHash == "" || p.EventURI == "" {
		return nil, refusedProvenance("the local record does not name its check, asset, peer, share, announcement, tier and bytes")
	}
	if peerID != p.PeerID {
		return nil, refusedProvenance("the delivery is not to the peer the check was recorded for")
	}
	origin := federation.OriginOf(objectURI)
	if origin == "" || objectURI != origin+"/assets/"+p.AssetID.String() || p.EventURI != objectURI+"/events/"+p.FixityEventID.String() {
		return nil, refusedProvenance("the object is not the checked asset")
	}
	// The activity, and the obligation that recorded it with these ids.
	var (
		isThis    bool
		owner     int64
		actorUser *int64
		actorURI  string
		announced time.Time
	)
	err := s.Pool.QueryRow(ctx, `SELECT (act.activity_type = $2 AND act.source = 'local' AND act.object_kind = 'asset'
		        AND act.object_local_id = $3 AND act.object_uri = $4) IS TRUE, w.owner_user_ref, act.actor_user_ref,
		        COALESCE(act.actor_uri, ''), w.announced_at
		  FROM activities act
		  JOIN federation_origin_fixity_work w ON w.activity_id = act.id AND w.state = 'recorded'
		   AND w.preservation_event_id = $5 AND w.peer_id = $6 AND w.asset_id = $7 AND w.share_id = $8
		   AND w.share_activity_id = $9 AND w.announcement_activity_id = $10
		 WHERE act.id = $1`, activityID, string(federation.ActivityAAProvenance), p.AssetID.String(), objectURI,
		p.FixityEventID, p.PeerID, p.AssetID, p.ShareID, p.ShareActivityID, p.AnnouncementID).Scan(&isThis, &owner, &actorUser, &actorURI, &announced)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, refusedProvenance("no obligation recorded this activity for this check and peer")
	}
	if err != nil {
		return nil, fmt.Errorf("assetsend: read the fixity aa:Provenance: %w", err)
	}
	if !isThis || actorUser == nil || *actorUser != owner {
		return nil, refusedProvenance("the activity is not a local aa:Provenance of the asset by its owner")
	}
	o := FixityObligation{EventID: p.FixityEventID, PeerID: p.PeerID, AssetID: p.AssetID, OwnerUserRef: owner,
		ShareID: p.ShareID, ShareActivityID: p.ShareActivityID, AnnouncementID: p.AnnouncementID, AnnouncedAt: announced}
	f, err := readFixityFacts(ctx, s.Pool, o)
	if err != nil {
		return nil, err
	}
	if reason, _ := f.decline(o, origin); reason != "" {
		if reason == ProvenanceProfile {
			return nil, fmt.Errorf("%w: %w: aa:Provenance: the peer does not hold archival-1 and original-transfer-1",
				federation.ErrNotFederated, federation.ErrProfileNotNegotiated)
		}
		return nil, refusedProvenance("%s", reason)
	}
	switch {
	case actorURI != f.announcedActor:
		return nil, refusedProvenance("the peer's announcement is not by the activity's actor")
	case f.sensitivity != p.Sensitivity:
		return nil, refusedProvenance("the asset's tier changed (%s, recorded %s)", f.sensitivity, p.Sensitivity)
	case f.hash != p.ObjectHash:
		return nil, refusedProvenance("the check's bytes are not the recorded ones")
	}
	if err := s.shareDelivered(ctx, p.ShareID, p.AssetID, p.PeerID, p.ShareActivityID); err != nil {
		return nil, err
	}
	d := fixityOutcomeDetail[f.reason]
	ev := federation.ArchivalEvent{
		ID:            p.EventURI,
		EventType:     "fixity-check",
		DateTime:      f.occurred.Format(time.RFC3339Nano),
		Outcome:       d.outcome,
		OutcomeDetail: d.sentence,
		Object:        federation.ArchivalEventObject{Asset: objectURI, ContentURI: "cas://" + f.hash},
		Agents:        []federation.ArchivalEventAgent{{Role: "executing-program", Actor: origin + "/federation/instance"}},
	}
	if err := ev.Validate(); err != nil {
		return nil, fmt.Errorf("%w: aa:Provenance: %w", federation.ErrNotFederated, err)
	}
	return json.Marshal(ev)
}
