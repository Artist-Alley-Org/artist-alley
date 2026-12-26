// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

package shares

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/activities/emit"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/audit"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/auth"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/openapi"
)

// revokePolicyMade is DELETE /admin/federation/shares/{id} for a share a
// sharing policy made (#1791, ADR 0111 sections 9 and 16).
//
//   - Permission: federation.policies.admin, held globally (system.admin
//     counts). The grantor rule of manual shares does not apply: the
//     grantor is the policy's creator, and the owner who is not the
//     grantor is refused, as today.
//   - The revoke and the exclusions are one transaction, under the same
//     (peer, object) lock the processor takes, so a revoke and the
//     processor's decision about the object never interleave. The row is
//     re-read under that lock: one the processor re-issued or withdrew
//     meanwhile answers 409 with its current state.
//   - It adds an object exclusion to EVERY policy in the share's current
//     link set: excluding only one would let another covering policy of
//     the same grantor grant the object again at once, and the revoke would
//     not stick. Each is audited (federation.policy.exclusion_added, actor
//     = the caller, with the share it came from).
//   - The aa:Unshare is the grantor's, as every policy-made share's
//     activity is; federation.share.revoked names the grantor as actor,
//     reason user_revoked, with the caller and the exclusions it made.
func (h *AdminHandler) revokePolicyMade(ctx context.Context, caller *auth.Identity, share *Share) (openapi.RevokeFederationShareResponseObject, error) {
	if !caller.Can(CapPoliciesAdmin) {
		return openapi.RevokeFederationShare403JSONResponse{
			ForbiddenJSONResponse: openapi.ForbiddenJSONResponse{Error: CapPoliciesAdmin + " capability required to revoke a share a sharing policy made"},
		}, nil
	}
	if share.RevokedAt.Valid {
		return openapi.RevokeFederationShare409JSONResponse(toShareAPI(share)), nil
	}
	peer, err := h.lookupPeer(ctx, share.PeerID)
	if err != nil {
		return nil, fmt.Errorf("shares: revoke: peer lookup: %w", err)
	}

	tx, err := h.registry.Pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	if err := LockPolicyObject(ctx, tx, share.PeerID, share.ObjectKind, share.ObjectID); err != nil {
		return nil, err
	}
	row, err := New(tx).GetShareByID(ctx, pgtype.UUID{Bytes: share.ID, Valid: true})
	if err != nil {
		return nil, fmt.Errorf("shares: revoke: re-read: %w", err)
	}
	current := rowToShare(row)
	if current.RevokedAt.Valid {
		_ = tx.Rollback(ctx)
		return openapi.RevokeFederationShare409JSONResponse(toShareAPI(current)), nil
	}
	var linked []uuid.UUID
	rows, err := tx.Query(ctx, `SELECT policy_id FROM federation_share_policy_links
		WHERE share_id = $1 AND unlinked_at IS NULL ORDER BY policy_id`, share.ID)
	if err != nil {
		return nil, fmt.Errorf("shares: revoke: link set: %w", err)
	}
	for rows.Next() {
		var id uuid.UUID
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return nil, err
		}
		linked = append(linked, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	revokes, err := grantedActivityURI(ctx, tx, current)
	if err != nil {
		return nil, fmt.Errorf("shares: revoke: %w", err)
	}
	grantor := current.GrantorUserRef
	em := emit.Unshare(emit.ActorContext{
		UserRef:  grantor,
		Username: h.usernameFn(ctx, grantor),
		BaseURL:  h.instanceURLFn(ctx),
	}, emit.ShareRef{
		ShareID:    current.ID,
		ObjectKind: current.ObjectKind,
		ObjectID:   current.ObjectID,
		PeerURL:    peer.InstanceURL,
		Scope:      current.Scope,
	}, revokes)
	activityRow, err := h.activities.RecordActivity(ctx, tx, em.Activity)
	if err != nil {
		return nil, fmt.Errorf("shares: revoke: emit aa:Unshare: %w", err)
	}
	if _, err := New(tx).RevokeShare(ctx, RevokeShareParams{
		ID:                pgtype.UUID{Bytes: current.ID, Valid: true},
		RevokedActivityID: pgtype.UUID{Bytes: activityRow.ID, Valid: true},
	}); err != nil {
		return nil, fmt.Errorf("shares: revoke: mark revoked: %w", err)
	}

	callerRef := caller.UserRef
	excluded := make([]string, 0, len(linked))
	for _, policyID := range linked {
		var added bool
		err := tx.QueryRow(ctx, `INSERT INTO federation_share_policy_exclusions
			    (policy_id, object_kind, object_id, created_by_user_ref, from_share_id)
			VALUES ($1, $2, $3, $4, $5)
			ON CONFLICT (policy_id, object_kind, object_id) DO NOTHING
			RETURNING TRUE`, policyID, string(current.ObjectKind), current.ObjectID, callerRef, current.ID).Scan(&added)
		if errors.Is(err, pgx.ErrNoRows) {
			// Already excluded (added meanwhile): the exclusion stands.
			excluded = append(excluded, policyID.String())
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("shares: revoke: exclude from policy %s: %w", policyID, err)
		}
		excluded = append(excluded, policyID.String())
		h.auditRec.WriteInTx(ctx, audit.New(tx), audit.EventFederationPolicyExclusionAdded, nil, &callerRef, map[string]any{
			"policy_id":         policyID.String(),
			"object_kind":       string(current.ObjectKind),
			"object_id":         current.ObjectID.String(),
			"from_share_revoke": true,
			"share_id":          current.ID.String(),
		})
	}
	h.auditRec.WriteInTx(ctx, audit.New(tx), audit.EventFederationShareRevoked, nil, &grantor, map[string]any{
		"share_id":             current.ID.String(),
		"object_kind":          string(current.ObjectKind),
		"object_id":            current.ObjectID.String(),
		"peer_id":              current.PeerID.String(),
		"reason":               "user_revoked",
		"policy_made":          true,
		"revoked_by_user_ref":  callerRef,
		"exclusion_policy_ids": excluded,
		"correlation_id":       activityRow.ID.String(),
	})
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	h.registry.invalidateObject(ctx, current.ObjectKind, current.ObjectID)
	return openapi.RevokeFederationShare204Response{}, nil
}

// CurrentPolicyLinks returns, for each policy-made share among in, the
// policies in its current link set (ordered by id), in one query. Shares
// with none are absent.
func (r *Registry) CurrentPolicyLinks(ctx context.Context, in []Share) (map[uuid.UUID][]uuid.UUID, error) {
	out := map[uuid.UUID][]uuid.UUID{}
	var ids []uuid.UUID
	for _, s := range in {
		if s.PolicyMade {
			ids = append(ids, s.ID)
		}
	}
	if len(ids) == 0 {
		return out, nil
	}
	rows, err := r.Pool.Query(ctx, `SELECT share_id, policy_id FROM federation_share_policy_links
		WHERE share_id = ANY($1::uuid[]) AND unlinked_at IS NULL ORDER BY share_id, policy_id`, ids)
	if err != nil {
		return nil, fmt.Errorf("shares: policy links: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var share, policy uuid.UUID
		if err := rows.Scan(&share, &policy); err != nil {
			return nil, err
		}
		out[share] = append(out[share], policy)
	}
	return out, rows.Err()
}

// ActivityDelivery names one activity's send to one peer and recipient:
// the activity, the share's peer, its recipient ("" for the peer as a
// whole).
type ActivityDelivery struct {
	Key        uuid.UUID
	ActivityID uuid.UUID
	PeerID     uuid.UUID
	Target     string
}

// DeliveryOfActivities is DeliveryOf for any activity of a share, keyed by
// the caller's Key: an aa:Unshare that ended a policy-made share is
// observed exactly as DeliveryOf observes a grant (ADR 0111 section 15).
func (r *Registry) DeliveryOfActivities(ctx context.Context, in []ActivityDelivery) (map[uuid.UUID]Delivery, error) {
	shares := make([]Share, len(in))
	for i, a := range in {
		shares[i] = Share{ID: a.Key, GrantedActivityID: a.ActivityID, PeerID: a.PeerID}
		if a.Target != "" {
			t := a.Target
			shares[i].TargetUserURL = &t
		}
	}
	return r.DeliveryOf(ctx, shares)
}

// ShareAPI is the API form of one share row (FederationShare), as every
// share endpoint returns it, without its delivery.
func ShareAPI(s *Share) openapi.FederationShare { return toShareAPI(s) }

// DeliveryAPI is the API form of one observed delivery.
func DeliveryAPI(d Delivery) openapi.FederationShareDelivery {
	v := openapi.FederationShareDelivery{State: openapi.FederationShareDeliveryState(d.State)}
	if d.State == DeliveryDelivered {
		enc := d.Encrypted
		v.Encrypted = &enc
	}
	return v
}
