// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

package policies

import (
	"context"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/auth"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/openapi"
)

// The preview's page bounds (the OpenAPI limit parameter).
const (
	previewDefaultLimit = 50
	previewMaxLimit     = 500
)

// --- POST /admin/federation/policies/preview ---------------------------------

// PreviewFederationSharePolicy evaluates a draft policy, the body a create
// takes, and stores nothing (#1792, ADR 0111 section 17). It runs in one
// read-only REPEATABLE READ transaction, so every count and page comes from
// one snapshot and nothing can be written: no policy, no ledger row, no
// audit row, no share. Coverage is coverage.go's definition, the one the
// processor's passes and decisions read; whether the draft would be active
// is the evaluator's suspendedReason, the processor's too. The caller is
// the would-be creator, so the criteria are validated against what the
// caller may read and the manual shares counted are the caller's. It does
// not merge with the peer's other policies.
func (h *AdminHandler) PreviewFederationSharePolicy(ctx context.Context, req openapi.PreviewFederationSharePolicyRequestObject) (openapi.PreviewFederationSharePolicyResponseObject, error) {
	caller := auth.IdentityFromContext(ctx)
	if caller == nil {
		return openapi.PreviewFederationSharePolicy401JSONResponse{UnauthorizedJSONResponse: openapi.UnauthorizedJSONResponse{Error: msgAuth}}, nil
	}
	if !canWrite(caller) {
		return openapi.PreviewFederationSharePolicy403JSONResponse{ForbiddenJSONResponse: openapi.ForbiddenJSONResponse{Error: msgWrite}}, nil
	}
	bad := func(msg string) (openapi.PreviewFederationSharePolicyResponseObject, error) {
		return openapi.PreviewFederationSharePolicy400JSONResponse{BadRequestJSONResponse: openapi.BadRequestJSONResponse{Error: msg}}, nil
	}
	if req.Body == nil {
		return bad("request body required")
	}
	b := req.Body
	limit := previewDefaultLimit
	if req.Params.Limit != nil {
		if *req.Params.Limit < 1 || *req.Params.Limit > previewMaxLimit {
			return bad(fmt.Sprintf("limit must be between 1 and %d", previewMaxLimit))
		}
		limit = *req.Params.Limit
	}
	level, scope, msg := parseDraft(b)
	if msg != "" {
		return bad(msg)
	}

	var out openapi.FederationSharePolicyPreview
	var resp openapi.PreviewFederationSharePolicyResponseObject
	err := pgx.BeginTxFunc(ctx, h.Pool, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}, func(tx pgx.Tx) error {
		resp = nil
		peer, ok, err := loadPeer(ctx, tx, uuid.UUID(b.PeerId), "")
		if err != nil {
			return err
		}
		if !ok {
			resp = openapi.PreviewFederationSharePolicy404JSONResponse{Error: "peer not found"}
			return nil
		}
		ev := newEvaluator(tx)
		if level == LevelTeam {
			ok, err := ev.teamAvailable(ctx, uuid.UUID(*b.TeamId))
			if err != nil {
				return err
			}
			if !ok {
				resp, _ = bad("team not found, or deleted")
				return nil
			}
		}
		if ok, err := futureExpiry(ctx, tx, b.ExpiresAt); err != nil {
			return err
		} else if !ok {
			resp, _ = bad("expires_at must be in the future")
			return nil
		}
		inc, exc, err := draftCriteria(ctx, tx, caller.UserRef, level, b)
		if err != nil {
			if m, ok := invalidMessage(err); ok {
				resp, _ = bad(m)
				return nil
			}
			return err
		}
		draft := Policy{PeerID: peer.ID, Level: level, TeamID: b.TeamId, Scope: scope, ExpiresAt: b.ExpiresAt,
			CreatedBy: caller.UserRef, Includes: inc, Excludes: exc}

		out = openapi.FederationSharePolicyPreview{State: openapi.FederationSharePolicyPreviewStateActive}
		reason, err := ev.suspendedReason(ctx, draft, peer)
		if err != nil {
			return err
		}
		if reason != "" {
			out.State = openapi.FederationSharePolicyPreviewStateSuspended
			r := openapi.FederationSharePolicyPreviewSuspendedReason(reason)
			out.SuspendedReason = &r
		}
		if r := peer.HeldReason(); r != "" {
			out.PeerHeld = true
			v := openapi.FederationSharePolicyPreviewPeerHeldReason(r)
			out.PeerHeldReason = &v
		}
		cov := covered{Level: draft.Level, TeamID: draft.TeamID, Includes: inc, Excludes: exc}
		if out.Assets, err = previewKind(ctx, tx, federation.ShareObjectKindAsset, cov, peer.ID, caller.UserRef, limit); err != nil {
			return err
		}
		out.Posts, err = previewKind(ctx, tx, federation.ShareObjectKindPost, cov, peer.ID, caller.UserRef, limit)
		return err
	})
	if err != nil {
		return nil, err
	}
	if resp != nil {
		return resp, nil
	}
	return openapi.PreviewFederationSharePolicy200JSONResponse(out), nil
}

// previewKind counts the objects of kind the draft covers, how many of
// them hold a live manual share from grantor to the peer as a whole (the
// slot a policy-made share would need, ADR 0111 section 5), and lists the
// first limit of them by id.
func previewKind(ctx context.Context, tx pgx.Tx, kind federation.ShareObjectKind, pol covered, peer uuid.UUID, grantor int64, limit int) (openapi.FederationSharePolicyPreviewKind, error) {
	out := openapi.FederationSharePolicyPreviewKind{Items: []openapi.FederationSharePolicyPreviewItem{}}
	build := func(q *args) (from, alias, cov, manual string) {
		switch kind {
		case federation.ShareObjectKindAsset:
			from, alias, cov = assetFrom, "a", assetCoversSQL(q, pol)
		default:
			from, alias, cov = postFrom, "p", postCoversSQL(q, pol)
		}
		manual = `EXISTS (SELECT 1 FROM federation_shares s
		    WHERE s.object_kind = ` + q.add(string(kind)) + ` AND s.object_id = ` + alias + `.id AND s.peer_id = ` + q.add(peer) + `::uuid
		      AND s.grantor_user_ref = ` + q.add(grantor) + `::bigint AND s.target_user_url IS NULL AND NOT s.policy_made
		      AND s.revoked_at IS NULL AND (s.expires_at IS NULL OR s.expires_at > now()))`
		return from, alias, cov, manual
	}

	q := &args{}
	from, _, cov, manual := build(q)
	if err := tx.QueryRow(ctx, `SELECT count(*), count(*) FILTER (WHERE `+manual+`) FROM `+from+` WHERE `+cov, q.vals...).
		Scan(&out.Count, &out.ManualShareCount); err != nil {
		return out, fmt.Errorf("policies: preview count of %ss: %w", kind, err)
	}
	if out.Count == 0 {
		return out, nil
	}
	q = &args{}
	from, alias, cov, manual := build(q)
	rows, err := tx.Query(ctx, `SELECT `+alias+`.id, `+alias+`.title, `+manual+` FROM `+from+` WHERE `+cov+
		` ORDER BY `+alias+`.id LIMIT `+q.add(limit), q.vals...)
	if err != nil {
		return out, fmt.Errorf("policies: preview page of %ss: %w", kind, err)
	}
	defer rows.Close()
	for rows.Next() {
		var it openapi.FederationSharePolicyPreviewItem
		if err := rows.Scan(&it.Id, &it.Title, &it.ManualShare); err != nil {
			return out, err
		}
		out.Items = append(out.Items, it)
	}
	return out, rows.Err()
}
