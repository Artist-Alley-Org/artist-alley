// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// A peer's preservation event about an asset received from it (#1577,
// spec v1 §17.4, ADR 0101), kept as that peer's claim.
//
// An aa:Provenance carrying aa:event, from a peer whose stored intersection
// holds archival-1 and original-transfer-1 (the profiles a record can exist
// under), reaches ApplyProvenance after federation.ValidateMembers on the
// verified plaintext: aa:event matches §17.4, its object.asset is the
// envelope object, and the object is on the actor's origin. The actor's
// envelope signature was verified against that peer's actor at receipt.
//
// ADR 0101: receiver-stored events are sender claims. A kept claim is one
// immutable row (federation_received_asset_provenance, migration 00134)
// associated with the exact received record and, when the event names its
// bytes, the file of that record with them. It never changes a record, a
// file, a grant, this instance's own transfer and fixity ledger
// (federation_transfer_events), its local preservation history
// (asset_preservation_events) or any read rule; nothing is fetched. The
// event's agents and roles are kept as part of the claim and trusted for
// nothing.
//
// In one transaction, under the same per-asset lock binding, withdrawal and
// flag Updates take, and the activity's own lock:
//
//  1. The same activity already kept with the same actor, object, signed
//     published time (to the nanosecond: its seconds and nanoseconds, since
//     a timestamptz keeps only microseconds) and event is a duplicate:
//     nothing more is kept. The same id with
//     anything else, an id already kept as an announcement or a flag Update,
//     or an event id already kept under another activity, is refused
//     (activity_conflict): an accepted claim is never overwritten.
//  2. The record, held FOR SHARE until commit (as an activation locks the
//     record before the peer and the grant): the one this peer delivered for
//     aa:event.object.version (complete or superseded), or, without a
//     version, the asset's current complete record. A version on another
//     origin, or one whose record from this peer was refused or withdrawn,
//     matches nothing. The claim's actor must be the actor that record was
//     announced by: another authenticated actor of the same peer matches
//     nothing either, also while the record is still pending (it is refused
//     then, not left to wait).
//  3. The peer is checked again under a share lock: enabled, connected, on
//     the same origin, with both profiles.
//  4. A live inbound grant covers the asset for this instance (the grant
//     binding and flag Updates use), held FOR SHARE until commit.
//  5. aa:event.object.contentUri, when sent, names bytes of that record's
//     file set. The claim keeps the record and the hash; it keeps a file
//     position only when exactly one file of the record has those bytes (the
//     same bytes can stand in several roles), and the database checks any
//     kept hash and position against the record's files.
//
// A withdrawn asset (its tombstone kept), no live grant, or no matching
// record, actor or file is one opaque refusal (provenance_refused); its
// cause is written only to this instance's audit. A claim whose record is
// pending, or not announced yet, is retryable (awaiting_record): the
// dispatcher's bounded retry decides it later or fails it terminally. So is
// a database failure while the peer is read: only a peer that is missing,
// disabled, disconnected, moved or without the profiles is refused.
package assetingest

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/audit"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/casfetch"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/inboundgrants"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/peer"
)

const (
	// ReasonProvenanceRefused is every refusal of a claim on authorization
	// or association grounds (file header, 2, 4 and 5, and a withdrawn
	// asset). One reason, so a peer learns nothing about which check
	// failed.
	ReasonProvenanceRefused = "provenance_refused"
	// ReasonAwaitingRecord: the record the claim is about is pending or not
	// announced yet. Retryable.
	ReasonAwaitingRecord = "awaiting_record"
)

// errProvenanceRefused is the error a refused claim carries out of
// ApplyProvenance; the cause stays in the audit.
var errProvenanceRefused = errors.New("the claim matches no received record held under a live grant")

// ProvenanceClaim is what ApplyProvenance decided for one aa:Provenance.
type ProvenanceClaim struct {
	// ClaimID is the kept claim.
	ClaimID uuid.UUID
	// RecordID is the received record it is associated with.
	RecordID uuid.UUID
	// Duplicate: the same claim was already kept.
	Duplicate bool
}

// provenanceRefusal is a refusal whose cause is audited, not returned.
type provenanceRefusal struct{ cause string }

func (r *provenanceRefusal) Error() string { return r.cause }

func refusedClaim(cause string) error {
	return &Error{Reason: ReasonProvenanceRefused, Err: &provenanceRefusal{cause: cause}}
}

// ApplyProvenance keeps one aa:Provenance as the sending peer's claim; see
// the file header.
func (s *Service) ApplyProvenance(ctx context.Context, a Announcement) (ProvenanceClaim, error) {
	env := a.Envelope
	if env == nil || a.PeerID == uuid.Nil {
		return ProvenanceClaim{}, &Error{Reason: casfetch.ReasonInvalidRequest, Err: errors.New("no envelope or peer")}
	}
	p, err := s.d.Peers.ByID(ctx, a.PeerID)
	if err != nil {
		// A peer that does not exist is refused; any other failure to read
		// it (the database) is retried, never a permanent denial.
		if errors.Is(err, peer.ErrPeerNotFound) || errors.Is(err, pgx.ErrNoRows) {
			return ProvenanceClaim{}, s.refuseProvenance(ctx, a, &Error{Reason: casfetch.ReasonPeerUnavailable, Err: err})
		}
		return ProvenanceClaim{}, &Error{Reason: casfetch.ReasonStorage, Retryable: true, Err: fmt.Errorf("peer: %w", err)}
	}
	if !p.Enabled || !p.Connected {
		return ProvenanceClaim{}, s.refuseProvenance(ctx, a, &Error{Reason: casfetch.ReasonPeerUnavailable})
	}
	if !profilesInEffect(p.Capabilities) {
		return ProvenanceClaim{}, s.refuseProvenance(ctx, a, &Error{Reason: casfetch.ReasonProfile,
			Err: fmt.Errorf("%w: archival-1 and original-transfer-1 are not both negotiated", federation.ErrProfileNotNegotiated)})
	}
	if env.Type != federation.ActivityAAProvenance {
		return ProvenanceClaim{}, s.refuseProvenance(ctx, a, &Error{Reason: ReasonUnsupportedActivity, Err: fmt.Errorf("%s is not aa:Provenance", env.Type)})
	}
	if env.Published.IsZero() {
		return ProvenanceClaim{}, s.refuseProvenance(ctx, a, &Error{Reason: ReasonArchivalInvalid, Err: errors.New("aa:Provenance needs its published time")})
	}
	if err := federation.ValidateArchivalMembers(env, true); err != nil {
		return ProvenanceClaim{}, s.refuseProvenance(ctx, a, &Error{Reason: ReasonArchivalInvalid, Err: err})
	}
	raw, ok := env.Extra[federation.MemberArchivalEvent]
	if !ok {
		return ProvenanceClaim{}, s.refuseProvenance(ctx, a, &Error{Reason: ReasonArchivalInvalid, Err: errors.New("no aa:event")})
	}
	ev, err := federation.ParseArchivalEvent(raw)
	if err != nil {
		return ProvenanceClaim{}, s.refuseProvenance(ctx, a, &Error{Reason: ReasonArchivalInvalid, Err: err})
	}
	at, err := time.Parse(time.RFC3339Nano, ev.DateTime)
	if err != nil {
		return ProvenanceClaim{}, s.refuseProvenance(ctx, a, &Error{Reason: ReasonArchivalInvalid, Err: err})
	}
	peerOrigin := federation.OriginOf(p.InstanceURL)
	if peerOrigin == "" || federation.OriginOf(env.Actor) != peerOrigin {
		return ProvenanceClaim{}, s.refuseProvenance(ctx, a, &Error{Reason: casfetch.ReasonForeignOrigin, Err: errors.New("the actor is not on the peer's origin")})
	}
	if _, err := originAssetID(env.Object, peerOrigin); err != nil {
		return ProvenanceClaim{}, s.refuseProvenance(ctx, a, &Error{Reason: casfetch.ReasonForeignOrigin, Err: err})
	}
	var contentHash *string
	if ev.Object.ContentURI != "" {
		h, err := federation.ArchivalContentHash(ev.Object.ContentURI)
		if err != nil {
			return ProvenanceClaim{}, s.refuseProvenance(ctx, a, &Error{Reason: ReasonArchivalInvalid, Err: err})
		}
		contentHash = &h
	}
	var versionURI *string
	if ev.Object.Version != "" {
		versionURI = &ev.Object.Version
	}

	// The signed published time, exactly (§3: nanosecond precision).
	pubSeconds, pubNanos := env.Published.Unix(), int32(env.Published.Nanosecond())

	var out ProvenanceClaim
	err = pgx.BeginFunc(ctx, s.d.Pool, func(tx pgx.Tx) error {
		for _, key := range []string{"activity " + p.ID.String() + " " + env.ID,
			"asset " + p.ID.String() + " " + env.Object} {
			if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 1574))`, key); err != nil {
				return err
			}
		}
		// 1. The same activity, or its id or event id kept as something else.
		var same bool
		err := tx.QueryRow(ctx, `SELECT id, received_asset_id,
		        (actor_uri = $3 AND origin_asset_uri = $4 AND published_seconds = $5 AND published_nanos = $6 AND event = $7::jsonb)
		  FROM federation_received_asset_provenance WHERE peer_id = $1 AND activity_uri = $2`,
			p.ID, env.ID, env.Actor, env.Object, pubSeconds, pubNanos, []byte(raw)).Scan(&out.ClaimID, &out.RecordID, &same)
		switch {
		case err == nil && same:
			out.Duplicate = true
			return nil
		case err == nil:
			return &Error{Reason: ReasonActivityConflict, Err: errors.New("the activity id was kept with another payload")}
		case !errors.Is(err, pgx.ErrNoRows):
			return err
		}
		out = ProvenanceClaim{}
		var elsewhere bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM federation_received_assets WHERE peer_id = $1 AND activity_uri = $2)
		        OR EXISTS (SELECT 1 FROM federation_received_asset_revisions WHERE peer_id = $1 AND activity_uri = $2)`,
			p.ID, env.ID).Scan(&elsewhere); err != nil {
			return err
		}
		if elsewhere {
			return &Error{Reason: ReasonActivityConflict, Err: errors.New("the activity id was kept as another activity")}
		}
		var eventKept bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM federation_received_asset_provenance WHERE peer_id = $1 AND event_id = $2)`,
			p.ID, ev.ID).Scan(&eventKept); err != nil {
			return err
		}
		if eventKept {
			return &Error{Reason: ReasonActivityConflict, Err: errors.New("the event id was kept under another activity")}
		}
		if tomb, err := tombstoneOf(ctx, tx, p.ID, env.Object); err != nil {
			return err
		} else if tomb != nil {
			return refusedClaim("the origin withdrew the asset")
		}
		// 2. The exact record, before the peer and the grant (as an
		// activation orders them).
		recordID, err := provenanceRecord(ctx, tx, p.ID, peerOrigin, env.Object, versionURI, env.Actor)
		if err != nil {
			return err
		}
		// 3. The peer, again, under the grant record's peer lock.
		if err := inboundgrants.LockPeerTx(ctx, tx, p.ID); err != nil {
			return err
		}
		if err := recheckProvenancePeer(ctx, tx, p); err != nil {
			return err
		}
		// 4. A live grant covers the asset, held until commit.
		grantID, err := s.d.Grants.AllowsTx(ctx, tx, inboundgrants.Query{PeerID: p.ID, ActorURI: a.Signer.ActorURI,
			ObjectURI: env.Object, Class: inboundgrants.ClassOriginal})
		if err != nil {
			if errors.Is(err, inboundgrants.ErrNoGrant) {
				return refusedClaim("no live inbound grant covers the asset")
			}
			return err
		}
		// 5. The file, when the event names its bytes.
		var position *int32
		if contentHash != nil {
			var n int
			var pos *int32
			if err := tx.QueryRow(ctx, `SELECT count(*), min("position") FROM federation_received_asset_files
				WHERE received_asset_id = $1 AND object_hash = $2`, recordID, *contentHash).Scan(&n, &pos); err != nil {
				return err
			}
			if n == 0 {
				return refusedClaim("the content URI names no file of the record")
			}
			// The same bytes in several roles: a claim about the bytes,
			// with no one file position.
			if n == 1 {
				position = pos
			}
		}
		err = tx.QueryRow(ctx, `INSERT INTO federation_received_asset_provenance
			(peer_id, activity_uri, actor_uri, published, published_seconds, published_nanos, origin_asset_uri,
			 received_asset_id, version_uri, content_hash, file_position, event_id, event_type, event_date_time, outcome,
			 event, grant_id)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16::jsonb, $17)
			ON CONFLICT DO NOTHING RETURNING id`,
			p.ID, env.ID, env.Actor, env.Published, pubSeconds, pubNanos, env.Object, recordID, versionURI,
			contentHash, position, ev.ID, ev.EventType, at, ev.Outcome, []byte(raw), grantID).Scan(&out.ClaimID)
		if errors.Is(err, pgx.ErrNoRows) {
			return &Error{Reason: ReasonActivityConflict, Err: errors.New("the claim's activity or event id was kept concurrently")}
		}
		if err != nil {
			return err
		}
		out.RecordID = recordID
		return nil
	})
	if err != nil {
		var e *Error
		if !errors.As(err, &e) {
			e = &Error{Reason: casfetch.ReasonStorage, Retryable: true, Err: err}
		}
		if e.Retryable {
			return ProvenanceClaim{}, e
		}
		return ProvenanceClaim{}, s.refuseProvenance(ctx, a, e)
	}
	return out, nil
}

// recheckProvenancePeer reads the peer again under a share lock: enabled,
// connected, on the origin it was resolved with, with both profiles.
func recheckProvenancePeer(ctx context.Context, tx pgx.Tx, p casfetch.Peer) error {
	var instanceURL, status string
	var enabled bool
	var caps []string
	if err := tx.QueryRow(ctx, `SELECT instance_url, enabled, status,
		    ARRAY(SELECT jsonb_array_elements_text(capabilities))
		  FROM federation_peers WHERE id = $1 FOR SHARE`, p.ID).Scan(&instanceURL, &enabled, &status, &caps); err != nil {
		// A peer removed since it was resolved is refused; a database
		// failure is returned as is, so the caller retries it.
		if errors.Is(err, pgx.ErrNoRows) {
			return &Error{Reason: casfetch.ReasonPeerUnavailable, Err: errors.New("the peer was removed")}
		}
		return err
	}
	if !enabled || status != "connected" || federation.OriginOf(instanceURL) != federation.OriginOf(p.InstanceURL) {
		return &Error{Reason: casfetch.ReasonPeerUnavailable, Err: errors.New("the peer was disabled, disconnected or moved")}
	}
	if !slices.Contains(caps, federation.ProfileArchival1) || !slices.Contains(caps, federation.ProfileOriginalTransfer1) {
		return &Error{Reason: casfetch.ReasonProfile, Err: fmt.Errorf("%w: archival-1 and original-transfer-1 are no longer both negotiated", federation.ErrProfileNotNegotiated)}
	}
	return nil
}

// provenanceRecord resolves the received record a claim is about (file
// header, 2), holding it FOR SHARE until commit. The claim's actor is
// compared with every record the receiver already knows before anything is
// left to wait: a complete or superseded record announced by another actor
// matches nothing, and so does a pending one (with a version, that version's
// record; without one, every pending record of the asset). Only a claim by
// the actor of a pending record, or about a record not announced yet, waits.
func provenanceRecord(ctx context.Context, tx pgx.Tx, peerID uuid.UUID, peerOrigin, assetURI string, versionURI *string, claimActor string) (uuid.UUID, error) {
	var (
		id           uuid.UUID
		state, actor string
		err          error
	)
	if versionURI != nil {
		if federation.OriginOf(*versionURI) != peerOrigin {
			return uuid.Nil, refusedClaim("the version is not on the peer's origin")
		}
		err = tx.QueryRow(ctx, `SELECT id, state, actor_uri FROM federation_received_assets
			WHERE peer_id = $1 AND origin_asset_uri = $2 AND version_uri = $3 AND state IN ('pending', 'complete', 'superseded')
			ORDER BY received_at LIMIT 1 FOR SHARE`, peerID, assetURI, *versionURI).Scan(&id, &state, &actor)
	} else {
		err = tx.QueryRow(ctx, `SELECT id, state, actor_uri FROM federation_received_assets
			WHERE peer_id = $1 AND origin_asset_uri = $2 AND state IN ('pending', 'complete')
			ORDER BY state = 'complete' DESC, received_at LIMIT 1 FOR SHARE`, peerID, assetURI).Scan(&id, &state, &actor)
	}
	switch {
	case err == nil && state == StatePending:
		// A pending record is known: the actor decides before any wait.
		same := actor == claimActor
		if versionURI == nil && !same {
			if err := tx.QueryRow(ctx, `SELECT COALESCE(bool_or(actor_uri = $3), FALSE) FROM federation_received_assets
				WHERE peer_id = $1 AND origin_asset_uri = $2 AND state = 'pending'`, peerID, assetURI, claimActor).Scan(&same); err != nil {
				return uuid.Nil, err
			}
		}
		if !same {
			return uuid.Nil, refusedClaim("the claim's actor is not the actor the pending record was announced by")
		}
		return uuid.Nil, &Error{Reason: ReasonAwaitingRecord, Retryable: true, Err: errors.New("the record is not held yet")}
	case err == nil && actor != claimActor:
		return uuid.Nil, refusedClaim("the claim's actor is not the actor the record was announced by")
	case err == nil:
		return id, nil
	case !errors.Is(err, pgx.ErrNoRows):
		return uuid.Nil, err
	}
	// Nothing live: a refused or withdrawn record of this version (or of
	// this asset, without a version), or this version under another asset,
	// matches nothing; otherwise the announcement has not arrived yet.
	var settled bool
	if versionURI != nil {
		err = tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM federation_received_assets WHERE peer_id = $1 AND version_uri = $2)`,
			peerID, *versionURI).Scan(&settled)
	} else {
		err = tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM federation_received_assets WHERE peer_id = $1 AND origin_asset_uri = $2)`,
			peerID, assetURI).Scan(&settled)
	}
	if err != nil {
		return uuid.Nil, err
	}
	if settled {
		return uuid.Nil, refusedClaim("no complete record of the asset matches the claim")
	}
	return uuid.Nil, &Error{Reason: ReasonAwaitingRecord, Retryable: true, Err: errors.New("the record is not announced yet")}
}

// refuseProvenance audits a refused claim, with its cause, and returns the
// error the inbox records: a policy refusal carries only errProvenanceRefused.
func (s *Service) refuseProvenance(ctx context.Context, a Announcement, err error) error {
	meta := map[string]any{"peer_id": a.PeerID.String(), "reason": ReasonOf(err), "error": err.Error(), "activity_type": string(federation.ActivityAAProvenance)}
	if a.Envelope != nil {
		meta["activity_uri"] = a.Envelope.ID
		meta["origin_asset_uri"] = a.Envelope.Object
	}
	s.audit(ctx, audit.EventFederationAssetIngestRejected, meta)
	var r *provenanceRefusal
	if errors.As(err, &r) {
		return &Error{Reason: ReasonProvenanceRefused, Err: errProvenanceRefused}
	}
	return err
}
