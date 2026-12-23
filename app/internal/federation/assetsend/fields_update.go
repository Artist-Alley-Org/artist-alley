// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// A fields Update of an asset to one peer (#1776, spec v1 §19, ADR 0110
// §4, §5, §7): an Update carrying aa:asset and aa:fields, and nothing else
// (never aa:metadata: §19.1).
//
// # Scope
//
// One explicitly named peer per call, like a metadata Update
// (metadata_update.go), whose eligibility, version and ordering rules it
// follows. The durable fields work processor (fields_work.go) calls it once
// per peer of a page; migration 00145's triggers enqueue that work and
// FieldsWorkRunner runs it under the server. asset-fields-1 is advertised
// (peer.CapAssetFields1); only a peer whose stored intersection holds all
// four tokens is ever recorded for.
//
// # When (RecordFieldsUpdate)
//
// In the caller's REPEATABLE READ or SERIALIZABLE transaction, which holds
// the asset row, only when all of these hold now:
//
//   - the asset is local, live, public or team, with an owner who has a
//     username;
//   - the peer is enabled, connected and not blocked, with all four tokens
//     of federation.AssetFieldsProfiles in its stored intersection;
//   - a peer-wide, live, unexpired original-file share of the asset to the
//     peer, with a recorded granting activity, exists (the oldest such one
//     is used, as for a metadata Update and as the capture binds);
//   - a sealed version of the asset is bound for the peer (versionToNameSQL,
//     the metadata Update's rule).
//
// Otherwise nothing is recorded: work for a peer that cannot carry the
// profile, or that was told no sealed version yet, is discarded, and a
// later grant, seal (which also covers a grant's announcement of a version
// that was still a draft) or renegotiation queues work again (migration
// 00145). The snapshot is
// captured in the same transaction (CaptureAssetFields, the reviewed source
// policy) and kept in the local record as one JSON string, so its bytes
// come back exactly as captured. Its published is ordered after every
// earlier announcement and Update of the asset (nextAssetPublished), so a
// newer snapshot always orders after an older one (§19.6). A rollback
// leaves nothing. Once recorded, an Update never changes: a retry resends
// the same activity id and bytes.
//
// # What is sent (Source.FieldsUpdateMembers, per delivery)
//
// The aa:asset of the named sealed version, from its sealed rows and the
// recorded tier and flags, and the recorded aa:fields
// (Source.AssetFieldsMember, the reviewed re-check). Every check is made
// again first, an empty snapshot included: the activity is this local
// Update of this asset by its owner; the asset is still local, live,
// public or team, on the recorded tier, owned by the activity's actor; the
// peer is still enabled, connected and holds all four tokens; the share is
// still the recorded grant, and the capture names that same share and
// granting activity; that aa:Share was delivered (until then the delivery
// waits, ErrNotReady); the named version is still that sealed version; and
// AssetFieldsMember returns the recorded member, or refuses it whole. A
// failure is a final refusal of the whole activity
// (federation.ErrNotFederated), never a downgrade to a flags-only Update or
// a member with an entry stripped; a read error is returned as it is, and
// the delivery is retried by the outbox's existing policy.
//
// The Update is an asset-state announcement, peer-scoped and never sealed
// (§17.9, §19.1): it has no recipient user, so the delivery worker sends it
// in clear, and the worker checks the built envelope with the receiver's
// own placement rules (federation.ValidateAssetFieldsMembers) before it is
// signed.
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

// FieldsChange names the asset and the one peer a fields Update goes to.
type FieldsChange struct {
	AssetID uuid.UUID
	PeerID  uuid.UUID
	BaseURL string
	// Username resolves the owner's username ("" when it has none).
	Username func(ctx context.Context, userRef int64) string
}

// RecordFieldsUpdate writes, inside tx, one fields Update of c's asset to
// c's peer when it is eligible (file header), returning its activity id,
// or uuid.Nil when nothing is recorded. tx must be REPEATABLE READ or
// SERIALIZABLE and hold the asset row; the caller decides that the asset's
// custom values are to be sent.
func RecordFieldsUpdate(ctx context.Context, tx pgx.Tx, w *activities.Writer, c FieldsChange) (uuid.UUID, error) {
	if err := requireSnapshot(ctx, tx); err != nil {
		return uuid.Nil, err
	}
	var (
		owner       *int64
		sensitivity string
		flags       emit.AssetFlags
		local       bool
	)
	err := tx.QueryRow(ctx, `SELECT owner_user_ref, sensitivity, mature, COALESCE(ai_provenance, ''),
		       (origin_server_id IS NULL AND deleted_at IS NULL)
		  FROM assets WHERE id = $1`, c.AssetID).Scan(&owner, &sensitivity, &flags.Mature, &flags.AIProvenance, &local)
	if errors.Is(err, pgx.ErrNoRows) {
		return uuid.Nil, nil
	}
	if err != nil {
		return uuid.Nil, fmt.Errorf("assetsend: read the asset: %w", err)
	}
	if !local || owner == nil || (sensitivity != "public" && sensitivity != "team") || c.Username == nil {
		return uuid.Nil, nil
	}
	username := c.Username(ctx, *owner)
	if username == "" {
		return uuid.Nil, nil
	}
	p := federation.AssetFieldsProfiles
	var (
		shareID, shareActivityID uuid.UUID
		peerURL                  string
	)
	err = tx.QueryRow(ctx, `
		SELECT s.id, s.granted_activity_id, pe.instance_url
		  FROM federation_shares s
		  JOIN federation_peers pe ON pe.id = s.peer_id AND pe.enabled AND pe.status = 'connected' AND NOT pe.blocked
		                          AND jsonb_typeof(pe.capabilities) = 'array'
		                          AND pe.capabilities ? $3 AND pe.capabilities ? $4 AND pe.capabilities ? $5 AND pe.capabilities ? $6
		 WHERE s.peer_id = $2 AND s.object_kind = 'asset' AND s.object_id = $1
		   AND s.allow_original AND s.target_user_url IS NULL AND s.revoked_at IS NULL
		   AND (s.expires_at IS NULL OR s.expires_at > now()) AND s.granted_activity_id IS NOT NULL
		 ORDER BY s.created_at, s.id
		 LIMIT 1`, c.AssetID, c.PeerID, p[0], p[1], p[2], p[3]).
		Scan(&shareID, &shareActivityID, &peerURL)
	if errors.Is(err, pgx.ErrNoRows) {
		return uuid.Nil, nil
	}
	if err != nil {
		return uuid.Nil, fmt.Errorf("assetsend: read the peer's share: %w", err)
	}
	var (
		versionID uuid.UUID
		number    int64
	)
	err = tx.QueryRow(ctx, versionToNameSQL, c.AssetID, c.PeerID).Scan(&versionID, &number)
	if errors.Is(err, pgx.ErrNoRows) {
		return uuid.Nil, nil
	}
	if err != nil {
		return uuid.Nil, fmt.Errorf("assetsend: read the version to name: %w", err)
	}
	capture, err := CaptureAssetFields(ctx, tx, c.AssetID, c.PeerID)
	if err != nil {
		var refusal *AssetFieldsRefusal
		if errors.As(err, &refusal) {
			// The same snapshot saw the asset, peer and grant qualify above,
			// so a refusal here is only a binding the capture checks more
			// strictly; nothing is recorded, as for any ineligible change.
			return uuid.Nil, nil
		}
		return uuid.Nil, err
	}
	if capture.ShareID != shareID || capture.ShareActivityID != shareActivityID {
		return uuid.Nil, fmt.Errorf("assetsend: the fields capture names another grant than the Update")
	}
	record, err := json.Marshal(capture)
	if err != nil {
		return uuid.Nil, fmt.Errorf("assetsend: encode the fields capture: %w", err)
	}
	published, err := nextAssetPublished(ctx, tx, c.AssetID)
	if err != nil {
		return uuid.Nil, err
	}
	actor := emit.ActorContext{UserRef: *owner, Username: username, BaseURL: strings.TrimRight(c.BaseURL, "/")}
	em := emit.AssetFieldsUpdate(actor, emit.AssetFieldsUpdateRef{
		AssetFlagUpdateRef: emit.AssetFlagUpdateRef{AssetID: c.AssetID, ShareID: shareID, ShareActivityID: shareActivityID,
			PeerURL: peerURL, VersionNumber: number, Sensitivity: sensitivity, Flags: flags, Published: published},
		VersionID: versionID,
		Capture:   string(record),
	})
	row, err := w.RecordActivity(ctx, tx, em.Activity)
	if err != nil {
		return uuid.Nil, fmt.Errorf("assetsend: record the fields Update: %w", err)
	}
	return row.ID, nil
}

// fieldsUpdatePayload is a fields Update's local record
// (emit.AssetFieldsUpdate).
type fieldsUpdatePayload struct {
	flagPayload
	VersionID uuid.UUID `json:"version_id"`
	Capture   *string   `json:"fields_capture"`
}

// refusedFieldsUpdate is a final refusal of a fields Update's delivery.
func refusedFieldsUpdate(format string, args ...any) error {
	return fmt.Errorf("%w: fields Update: %s", federation.ErrNotFederated, fmt.Sprintf(format, args...))
}

// FieldsUpdateMembers are the aa:asset and aa:fields members of one fields
// Update delivery of activityID to peerID (file header), or the reason
// they are not sent now (ErrNotReady) or ever (ErrNotFederated).
func (s Source) FieldsUpdateMembers(ctx context.Context, activityID, peerID uuid.UUID, objectURI string, rawPayload []byte) (asset, fields json.RawMessage, err error) {
	var p fieldsUpdatePayload
	if err := json.Unmarshal(rawPayload, &p); err != nil || p.ShareID == uuid.Nil || p.ShareActivityID == uuid.Nil ||
		p.AssetID == uuid.Nil || p.VersionID == uuid.Nil || p.VersionNumber == nil || p.Mature == nil || p.Sensitivity == "" ||
		p.Capture == nil || *p.Capture == "" {
		return nil, nil, refusedFieldsUpdate("the local record does not name its share, asset, version, tier, flags and capture")
	}
	if !strings.HasSuffix(objectURI, "/assets/"+p.AssetID.String()) || federation.OriginOf(objectURI) == "" {
		return nil, nil, refusedFieldsUpdate("the object is not the updated asset")
	}
	rec, ok := recordedFields(json.RawMessage(*p.Capture))
	if !ok || rec.AssetID != p.AssetID || rec.PeerID != peerID || rec.ShareID != p.ShareID || rec.ShareActivityID != p.ShareActivityID ||
		rec.Sensitivity != p.Sensitivity {
		return nil, nil, refusedFieldsUpdate("the capture is not this Update's capture for this peer")
	}
	pr := federation.AssetFieldsProfiles
	var (
		isThis, assetOK, ownedByActor, peerOK, shareOK bool
		sensitivity                                    string
		holds                                          [4]bool
	)
	// The activity's actor, object kind and object id may be NULL in the
	// table; a NULL is not this Update (IS TRUE), never a scan error.
	err = s.Pool.QueryRow(ctx, `
		SELECT (act.activity_type = $5 AND act.source = 'local' AND act.object_kind = 'asset' AND act.object_local_id = a.id::text) IS TRUE,
		       (a.origin_server_id IS NULL AND a.deleted_at IS NULL),
		       (a.owner_user_ref = act.actor_user_ref) IS TRUE,
		       a.sensitivity,
		       EXISTS (SELECT 1 FROM federation_peers p WHERE p.id = $3 AND p.enabled AND p.status = 'connected' AND NOT p.blocked),
		       EXISTS (SELECT 1 FROM federation_peers p WHERE p.id = $3 AND jsonb_typeof(p.capabilities) = 'array' AND p.capabilities ? $7),
		       EXISTS (SELECT 1 FROM federation_peers p WHERE p.id = $3 AND jsonb_typeof(p.capabilities) = 'array' AND p.capabilities ? $8),
		       EXISTS (SELECT 1 FROM federation_peers p WHERE p.id = $3 AND jsonb_typeof(p.capabilities) = 'array' AND p.capabilities ? $9),
		       EXISTS (SELECT 1 FROM federation_peers p WHERE p.id = $3 AND jsonb_typeof(p.capabilities) = 'array' AND p.capabilities ? $10),
		       EXISTS (SELECT 1 FROM federation_shares sh WHERE sh.id = $4 AND sh.granted_activity_id = $6
		                 AND sh.peer_id = $3 AND sh.object_kind = 'asset' AND sh.object_id = $2)
		  FROM activities act, assets a
		 WHERE act.id = $1 AND a.id = $2`, activityID, p.AssetID, peerID, p.ShareID,
		string(federation.ActivityUpdate), p.ShareActivityID, pr[0], pr[1], pr[2], pr[3]).
		Scan(&isThis, &assetOK, &ownedByActor, &sensitivity, &peerOK, &holds[0], &holds[1], &holds[2], &holds[3], &shareOK)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil, refusedFieldsUpdate("the activity or the asset no longer exists")
	}
	if err != nil {
		return nil, nil, fmt.Errorf("assetsend: read the fields Update: %w", err)
	}
	switch {
	case !isThis:
		return nil, nil, refusedFieldsUpdate("the activity is not a local Update of the asset")
	case !assetOK:
		return nil, nil, refusedFieldsUpdate("the asset is deleted or not local")
	case !ownedByActor:
		return nil, nil, refusedFieldsUpdate("the asset is no longer owned by the Update's actor")
	case sensitivity != p.Sensitivity:
		return nil, nil, refusedFieldsUpdate("the asset's tier changed")
	case sensitivity != "public" && sensitivity != "team":
		return nil, nil, refusedFieldsUpdate("sensitivity_refused: the asset is not public or team")
	case !peerOK:
		return nil, nil, refusedFieldsUpdate("the peer is not enabled, connected and unblocked")
	}
	for i, token := range pr {
		if !holds[i] {
			return nil, nil, fmt.Errorf("%w: %w: fields Update: the peer does not hold %s", federation.ErrNotFederated,
				federation.ErrProfileNotNegotiated, token)
		}
	}
	if !shareOK {
		return nil, nil, refusedFieldsUpdate("the share is not the recorded grant of the asset to the peer")
	}
	if err := s.shareDelivered(ctx, p.ShareID, p.AssetID, peerID, p.ShareActivityID); err != nil {
		return nil, nil, err
	}
	var (
		basename       *string
		basenameSource string
		created        time.Time
		predecessor    *int64
	)
	err = s.Pool.QueryRow(ctx, `
		SELECT v.created_at, v.original_basename, v.original_basename_source,
		       COALESCE((SELECT max(s.number) FROM asset_versions s
		                  WHERE s.asset_id = v.asset_id AND s.number < v.number AND s.sealed_at IS NOT NULL), pv.number)
		  FROM asset_versions v
		  LEFT JOIN asset_versions pv ON pv.id = v.predecessor_id
		 WHERE v.id = $1 AND v.asset_id = $2 AND v.number = $3 AND v.sealed_at IS NOT NULL`,
		p.VersionID, p.AssetID, *p.VersionNumber).Scan(&created, &basename, &basenameSource, &predecessor)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil, refusedFieldsUpdate("version %d is not the recorded sealed version of the asset", *p.VersionNumber)
	}
	if err != nil {
		return nil, nil, fmt.Errorf("assetsend: read the version: %w", err)
	}
	sealedFiles, err := versionFiles(ctx, s.Pool, p.VersionID)
	if err != nil {
		return nil, nil, err
	}
	aiProvenance := ""
	if p.AIProvenance != nil {
		aiProvenance = *p.AIProvenance
	}
	// No descriptive member in the aa:asset (§19.1).
	asset, err = versionMember(objectURI, *p.VersionNumber, created, predecessor, basename, basenameSource, sealedFiles, p.Sensitivity, *p.Mature, aiProvenance, nil)
	if err != nil {
		return nil, nil, err
	}
	// The last boundary before the request: the reviewed re-check returns
	// the recorded bytes, or refuses them whole.
	fields, err = s.AssetFieldsMember(ctx, p.AssetID, peerID, json.RawMessage(*p.Capture))
	if err != nil {
		return nil, nil, err
	}
	return asset, fields, nil
}
