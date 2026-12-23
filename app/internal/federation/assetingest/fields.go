// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// The receiver's storage of asset-fields-1 snapshots (#1776, spec v1
// §19.6, ADR 0110 §3, §5, §7), kept with the Update that carried them.
//
// # What this is, and is not
//
// The domain half of a fields Update, beside the descriptive one
// (metadata.go): ApplyFlagUpdate (update.go) admits an Update carrying
// aa:fields and keeps its flags revision and its snapshot together, in one
// transaction; CurrentFields derives the asset's current snapshot from what
// is kept. The inbox admits aa:fields only where this receiver is wired
// (inbox.Handler.SetAssetFieldsApplied) and only under all four stored
// tokens, which a peer holds only after a real handshake stored them on
// both sides. Its caller must already have verified the envelope's
// signature by its actor (the inbox does that before any handler).
//
// A kept snapshot is the peer's claims, never local data: nothing here
// writes a field definition, a value, its history, a default or a
// permission, and nothing that decides access reads it. Whether a claim
// may be shown is decided on every read, from the current approvals and
// local definitions (receivedassets, fields.go).
//
// # Admission (in addition to an Update's own rules)
//
//   - federation.ValidateAssetFieldsMembers with the peer's stored
//     profiles, then federation.ParseAssetFields, before anything is
//     written: a malformed member is fields_invalid, a missing profile
//     profile_not_negotiated, and nothing is kept (no flags either);
//   - the member is kept in its RFC 8785 form (MarshalCanonical), the one
//     form a sender writes (§19.4), so two deliveries of one snapshot
//     compare byte for byte whatever their member order or whitespace;
//   - the envelope's declared signature and published, as for aa:metadata
//     (withProvenance), and this instance's recipient identity apart;
//   - under the activity's, the asset's and the peer's grant locks, the
//     peer row is read again FOR SHARE: still enabled, connected, on the
//     same origin, with all four tokens;
//   - the duplicate check also compares the member and the published time
//     to the nanosecond; a snapshot added to, missing from, or different
//     on an id already kept is activity_conflict.
//
// # The current snapshot
//
// Exactly the descriptive rule (CurrentSnapshotFrom): among the snapshots
// kept for (peer, asset), the greatest by published (seconds, then
// nanoseconds), then activity URI compared byte by byte, whose revision
// names a version held here with the same file set in a verified state
// (complete or superseded), with no tombstone kept for the asset. A
// snapshot naming a version not held yet is kept and pending, and becomes
// current once that version completes; nothing is stored about which one
// is current, so that is idempotent. An empty snapshot is a current
// snapshot that clears every claim, distinct from none.
package assetingest

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/casfetch"
)

// validateFields checks an Update's aa:fields member and its provenance,
// writing nothing. It returns nil, nil when the Update carries no
// aa:fields. The returned snapshot is the member's RFC 8785 form.
func (s *Service) validateFields(an *announced) (*metadataUpdate, error) {
	raw, ok := an.env.Extra[federation.MemberAssetFields]
	if !ok {
		return nil, nil
	}
	// This is the receiver that applies the profile; the tokens are the
	// peer's stored intersection.
	mc := federation.MemberContext{
		Negotiated:  func(token string) bool { return slices.Contains(an.peer.Capabilities, token) },
		AssetFields: true,
	}
	if err := federation.ValidateAssetFieldsMembers(an.env, mc); err != nil {
		return nil, &Error{Reason: fieldsReason(err), Err: err}
	}
	snap, err := federation.ParseAssetFields(raw)
	if err != nil {
		return nil, &Error{Reason: fieldsReason(err), Err: err}
	}
	member, err := snap.MarshalCanonical()
	if err != nil {
		return nil, &Error{Reason: ReasonFieldsInvalid, Err: errors.New("the snapshot cannot be kept")}
	}
	return withProvenance(an, member, "a fields Update")
}

// fieldsReason maps a pure-validator error to this package's reason, in
// the order metadataReason uses: the member's own failures are
// fields_invalid; a missing profile, or an invalid companion aa:asset,
// keep their existing reasons; anything else is invalid_request.
func fieldsReason(err error) string {
	switch {
	case errors.Is(err, federation.ErrFieldsInvalid):
		return ReasonFieldsInvalid
	case errors.Is(err, federation.ErrProfileNotNegotiated):
		return casfetch.ReasonProfile
	case errors.Is(err, federation.ErrArchivalInvalid):
		return ReasonArchivalInvalid
	default:
		return casfetch.ReasonInvalidRequest
	}
}

// recheckFieldsPeer reads the peer row again, FOR SHARE, inside the
// admitting transaction: a fields Update is kept only while the peer is
// enabled, connected, on the same origin and still holds all four tokens.
func recheckFieldsPeer(ctx context.Context, tx pgx.Tx, an *announced) error {
	var instanceURL, status string
	var enabled bool
	var caps []string
	if err := tx.QueryRow(ctx, `SELECT instance_url, enabled, status,
		    ARRAY(SELECT jsonb_array_elements_text(capabilities))
		  FROM federation_peers WHERE id = $1 FOR SHARE`, an.peer.ID).Scan(&instanceURL, &enabled, &status, &caps); err != nil {
		return &Error{Reason: casfetch.ReasonPeerUnavailable, Err: fmt.Errorf("peer: %w", err)}
	}
	if !enabled || status != "connected" || federation.OriginOf(instanceURL) != federation.OriginOf(an.peer.InstanceURL) {
		return &Error{Reason: casfetch.ReasonPeerUnavailable, Err: errors.New("the peer was disabled, disconnected or moved")}
	}
	for _, token := range federation.AssetFieldsProfiles {
		if !slices.Contains(caps, token) {
			return &Error{Reason: casfetch.ReasonProfile, Err: fmt.Errorf("%w: %s is no longer negotiated", federation.ErrProfileNotNegotiated, token)}
		}
	}
	return nil
}

// insertFields keeps m (a fields snapshot) with the revision it belongs to,
// inside the admitting transaction. The caller established, under the
// activity's lock, that none is kept for it.
func insertFields(ctx context.Context, tx pgx.Tx, revisionID uuid.UUID, m *metadataUpdate) error {
	_, err := tx.Exec(ctx, `INSERT INTO federation_received_asset_fields
		(revision_id, profile_token, member, snapshot, published_seconds, published_nanos, published_text,
		 origin_signer_key_id, origin_signature_algorithm, origin_signature_value, recipient_signer_key_id)
		VALUES ($1, $2, $3::text, $3::text::jsonb, $4, $5, $6, $7, $8, $9, $10)`,
		revisionID, federation.ProfileAssetFields1, string(m.snapshot), m.seconds, m.nanos, m.published,
		m.originKeyID, m.originAlgorithm, m.originValue, m.recipientKeyID)
	return err
}

// FieldsRevision is a kept fields snapshot and its provenance.
type FieldsRevision struct {
	RevisionID  uuid.UUID
	PeerID      uuid.UUID
	AssetURI    string
	ActivityURI string
	ActorURI    string
	// Member is the snapshot in its RFC 8785 form, as kept.
	Member   string
	Snapshot federation.AssetFieldsSnapshot
	// Published is the activity's signed published, to the nanosecond.
	Published        time.Time
	PublishedSeconds int64
	PublishedNanos   int32
	VersionURI       string
	FileSetSHA256    string
	// The first accepted origin signature, as declared on the envelope.
	OriginSignerKeyID        string
	OriginSignatureAlgorithm string
	OriginSignatureValue     string
	// This instance's identity the grant named when the snapshot was kept.
	RecipientSignerKeyID string
	ReceivedAt           time.Time
}

// CurrentFieldsFrom is the one selection of an asset's current fields
// snapshot, the descriptive selection (CurrentSnapshotFrom) over the kept
// fields snapshots: a " FROM ... LIMIT 1" tail over the aliases m (the kept
// snapshot) and r (its revision).
func CurrentFieldsFrom(peerExpr, assetExpr string) string {
	return `
		  FROM federation_received_asset_fields m
		  JOIN federation_received_asset_revisions r ON r.id = m.revision_id
		 WHERE r.peer_id = ` + peerExpr + ` AND r.origin_asset_uri = ` + assetExpr + `
		   AND EXISTS (SELECT 1 FROM federation_received_assets a
		                WHERE a.peer_id = r.peer_id AND a.origin_asset_uri = r.origin_asset_uri
		                  AND a.version_uri = r.version_uri AND a.file_set_sha256 = r.file_set_sha256
		                  AND a.state IN ('` + StateComplete + `', '` + StateSuperseded + `'))
		   AND NOT EXISTS (SELECT 1 FROM federation_received_tombstones t
		                    WHERE t.peer_id = r.peer_id AND t.origin_asset_uri = r.origin_asset_uri)
		 ORDER BY m.published_seconds DESC, m.published_nanos DESC, r.activity_uri COLLATE "C" DESC
		 LIMIT 1`
}

// CurrentFields returns the asset's current fields snapshot from peerID
// (the file header), or nil when none is current. It is a storage
// primitive, not a permission: a caller that shows any claim applies the
// record's, the peer's, the grant's and each field's rules first
// (receivedassets).
func (s *Service) CurrentFields(ctx context.Context, peerID uuid.UUID, assetURI string) (*FieldsRevision, error) {
	return CurrentFieldsIn(ctx, s.d.Pool, peerID, assetURI)
}

// RowQuerier is the one read CurrentFieldsIn makes: a pool, or a
// transaction whose snapshot the caller also reads other rows in.
type RowQuerier interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// CurrentFieldsIn is CurrentFields read through q, so a caller can choose
// the snapshot in the same transaction as the checks it applies to it
// (receivedassets).
func CurrentFieldsIn(ctx context.Context, q RowQuerier, peerID uuid.UUID, assetURI string) (*FieldsRevision, error) {
	var m FieldsRevision
	err := q.QueryRow(ctx, `SELECT r.id, r.peer_id, r.origin_asset_uri, r.activity_uri, r.actor_uri,
		    m.member, m.published_seconds, m.published_nanos, r.version_uri, r.file_set_sha256,
		    m.origin_signer_key_id, m.origin_signature_algorithm, m.origin_signature_value,
		    m.recipient_signer_key_id, m.received_at`+
		CurrentFieldsFrom("$1", "$2"), peerID, assetURI).Scan(&m.RevisionID, &m.PeerID, &m.AssetURI, &m.ActivityURI, &m.ActorURI,
		&m.Member, &m.PublishedSeconds, &m.PublishedNanos, &m.VersionURI, &m.FileSetSHA256,
		&m.OriginSignerKeyID, &m.OriginSignatureAlgorithm, &m.OriginSignatureValue, &m.RecipientSignerKeyID, &m.ReceivedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	snap, err := federation.ParseAssetFields([]byte(m.Member))
	if err != nil {
		return nil, fmt.Errorf("assetingest: a kept fields snapshot: %w", err)
	}
	m.Snapshot = *snap
	m.Published = time.Unix(m.PublishedSeconds, int64(m.PublishedNanos)).UTC()
	return &m, nil
}
