// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

package policies

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/audit"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/auth"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/shares"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/openapi"
)

// capRead lets a caller read policies, their exclusions and their share
// history; federation.policies.admin does too (ADR 0111 section 16).
const capRead = "federation.read"

// AdminHandler is the openapi-strict adapter for /admin/federation/policies
// (#1791, ADR 0111). Every write is one transaction with its audit row
// (actor = the caller) and the work its triggers queue; Wake, when set,
// tells the runner to look at the ledger at once.
type AdminHandler struct {
	Pool     *pgxpool.Pool
	Registry *shares.Registry
	Audit    *audit.Recorder
	Wake     func()
}

func (h *AdminHandler) wake() {
	if h.Wake != nil {
		h.Wake()
	}
}

func canRead(id *auth.Identity) bool  { return id.Can(capRead) || id.Can(shares.CapPoliciesAdmin) }
func canWrite(id *auth.Identity) bool { return id.Can(shares.CapPoliciesAdmin) }

const (
	msgAuth  = "authentication required"
	msgRead  = capRead + " or " + shares.CapPoliciesAdmin + " capability required"
	msgWrite = shares.CapPoliciesAdmin + " capability required"
)

// peerRefusal is why a policy cannot be created or edited for the peer
// (ADR 0111 section 12), "" when it can.
func peerRefusal(p Peer) string {
	switch {
	case p.Blocked:
		return "peer is blocked; a sharing policy needs an enabled, connected, unblocked auto-sync peer"
	case !p.Enabled:
		return "peer is disabled; a sharing policy needs an enabled, connected, unblocked auto-sync peer"
	case !p.Connected:
		return "peer is not connected; a sharing policy needs an enabled, connected, unblocked auto-sync peer"
	case !p.AutoSync:
		return "peer is not set to the auto-sync tier; an administrator sets it on the peer before any policy can share with it"
	case !p.Lifecycle:
		return "peer has not negotiated share-lifecycle-1, so it could not process the shares a policy makes"
	}
	return ""
}

func parseScope(s *string) (federation.ShareScope, string) {
	if s == nil || *s == "" {
		return federation.ShareScopeView, ""
	}
	scope := federation.ShareScope(*s)
	if scope == federation.ShareScopeEditReserved {
		return "", shares.ErrScopeEditReserved.Error()
	}
	if !scope.Valid() {
		return "", shares.ErrScopeInvalid.Error()
	}
	return scope, ""
}

// parseDraft checks the level, team and scope of a create or preview body
// (msg is the 400 text, "" when they are well formed).
func parseDraft(b *openapi.FederationSharePolicyCreate) (Level, federation.ShareScope, string) {
	level := Level(b.Level)
	switch level {
	case LevelLibrary, LevelRule:
		if b.TeamId != nil {
			return "", "", "team_id is only for a team policy"
		}
	case LevelTeam:
		if b.TeamId == nil {
			return "", "", "a team policy needs team_id"
		}
	default:
		return "", "", "level must be library, team or rule"
	}
	var scopeIn *string
	if b.Scope != nil {
		s := string(*b.Scope)
		scopeIn = &s
	}
	scope, msg := parseScope(scopeIn)
	if msg != "" {
		return "", "", msg
	}
	return level, scope, ""
}

// criteriaCounts is the 400 text when a policy at level would hold the
// wrong number of criteria (ADR 0111 section 8), "" when it is right.
func criteriaCounts(level Level, includes, excludes int) string {
	switch {
	case includes > maxCriteria || excludes > maxCriteria:
		return fmt.Sprintf("a policy takes at most %d include and %d exclude criteria", maxCriteria, maxCriteria)
	case level == LevelRule && includes == 0:
		return "a rule policy needs at least one include criterion; a policy with no includes is the library level"
	case level != LevelRule && includes > 0:
		return fmt.Sprintf("include criteria are only for a rule policy; a %s policy takes exclude criteria only", level)
	}
	return ""
}

// draftCriteria validates the criteria of a create or preview body for
// creator (an errInvalid is a 400).
func draftCriteria(ctx context.Context, db DBTX, creator int64, level Level, b *openapi.FederationSharePolicyCreate) ([]Criterion, []Criterion, error) {
	var includes, excludes []openapi.FederationSharePolicyCriterion
	if b.Includes != nil {
		includes = *b.Includes
	}
	if b.Excludes != nil {
		excludes = *b.Excludes
	}
	if m := criteriaCounts(level, len(includes), len(excludes)); m != "" {
		return nil, nil, errInvalid{m}
	}
	v, err := newCriteriaValidator(ctx, db, creator)
	if err != nil {
		return nil, nil, err
	}
	inc, err := v.set(ctx, ModeInclude, includes)
	if err != nil {
		return nil, nil, err
	}
	exc, err := v.set(ctx, ModeExclude, excludes)
	if err != nil {
		return nil, nil, err
	}
	return inc, exc, nil
}

func futureExpiry(ctx context.Context, db DBTX, t *time.Time) (bool, error) {
	if t == nil {
		return true, nil
	}
	var ok bool
	err := db.QueryRow(ctx, `SELECT $1::timestamptz > now()`, *t).Scan(&ok)
	return ok, err
}

// apiPolicy is the API form of p, with its state computed now.
func (h *AdminHandler) apiPolicy(ctx context.Context, db DBTX, ev *evaluator, peers map[uuid.UUID]*Peer, p Policy) (openapi.FederationSharePolicy, error) {
	out := openapi.FederationSharePolicy{
		Id:                p.ID,
		PeerId:            p.PeerID,
		Level:             openapi.FederationSharePolicyLevel(p.Level),
		TeamId:            p.TeamID,
		Scope:             openapi.FederationSharePolicyScope(p.Scope),
		ExpiresAt:         p.ExpiresAt,
		AllowOriginal:     p.AllowOriginal,
		AllowAccessCopies: p.AllowAccessCopies,
		CreatedByUserRef:  p.CreatedBy,
		CreatedAt:         p.CreatedAt,
		UpdatedByUserRef:  p.UpdatedBy,
		UpdatedAt:         p.UpdatedAt,
		RevokedByUserRef:  p.RevokedBy,
		RevokedAt:         p.RevokedAt,
		Includes:          criteriaAPI(p.Includes),
		Excludes:          criteriaAPI(p.Excludes),
	}
	peer, ok := peers[p.PeerID]
	if !ok {
		got, found, err := loadPeer(ctx, db, p.PeerID, "")
		if err != nil {
			return out, err
		}
		if found {
			peer = &got
		}
		peers[p.PeerID] = peer
	}
	if peer != nil {
		if r := peer.HeldReason(); r != "" {
			out.PeerHeld = true
			v := openapi.FederationSharePolicyPeerHeldReason(r)
			out.PeerHeldReason = &v
		}
	}
	switch {
	case p.RevokedAt != nil:
		out.State = openapi.FederationSharePolicyStateRevoked
	case p.Expired:
		out.State = openapi.FederationSharePolicyStateExpired
	default:
		reason := SuspendedPeerNotAutoSync
		if peer != nil {
			r, err := ev.suspendedReason(ctx, p, *peer)
			if err != nil {
				return out, err
			}
			reason = r
		}
		if reason == "" {
			out.State = openapi.FederationSharePolicyStateActive
		} else {
			out.State = openapi.FederationSharePolicyStateSuspended
			v := openapi.FederationSharePolicySuspendedReason(reason)
			out.SuspendedReason = &v
		}
	}
	if err := db.QueryRow(ctx, `SELECT count(*) FROM federation_share_policy_exclusions WHERE policy_id = $1`, p.ID).
		Scan(&out.ExclusionCount); err != nil {
		return out, fmt.Errorf("policies: count exclusions: %w", err)
	}
	return out, nil
}

func (h *AdminHandler) one(ctx context.Context, db DBTX, p Policy) (openapi.FederationSharePolicy, error) {
	return h.apiPolicy(ctx, db, newEvaluator(db), map[uuid.UUID]*Peer{}, p)
}

// --- GET /admin/federation/policies ------------------------------------------

func (h *AdminHandler) ListFederationSharePolicies(ctx context.Context, req openapi.ListFederationSharePoliciesRequestObject) (openapi.ListFederationSharePoliciesResponseObject, error) {
	id := auth.IdentityFromContext(ctx)
	if id == nil {
		return openapi.ListFederationSharePolicies401JSONResponse{UnauthorizedJSONResponse: openapi.UnauthorizedJSONResponse{Error: msgAuth}}, nil
	}
	if !canRead(id) {
		return openapi.ListFederationSharePolicies403JSONResponse{ForbiddenJSONResponse: openapi.ForbiddenJSONResponse{Error: msgRead}}, nil
	}
	liveOnly := req.Params.LiveOnly != nil && *req.Params.LiveOnly
	pols, err := scanPolicies(h.Pool.Query(ctx, `SELECT `+policyColumns+` FROM federation_share_policies p
		WHERE ($1::uuid IS NULL OR p.peer_id = $1)
		  AND (NOT $2 OR (p.revoked_at IS NULL AND (p.expires_at IS NULL OR p.expires_at > now())))
		ORDER BY p.created_at DESC, p.id DESC`, req.Params.PeerId, liveOnly))
	if err != nil {
		return nil, fmt.Errorf("policies: list: %w", err)
	}
	if err := attachCriteria(ctx, h.Pool, pols); err != nil {
		return nil, err
	}
	out := openapi.FederationSharePolicyList{Items: make([]openapi.FederationSharePolicy, 0, len(pols))}
	ev, peers := newEvaluator(h.Pool), map[uuid.UUID]*Peer{}
	for _, p := range pols {
		v, err := h.apiPolicy(ctx, h.Pool, ev, peers, p)
		if err != nil {
			return nil, err
		}
		out.Items = append(out.Items, v)
	}
	return openapi.ListFederationSharePolicies200JSONResponse(out), nil
}

// --- GET /admin/federation/policies/{id} -------------------------------------

func (h *AdminHandler) GetFederationSharePolicy(ctx context.Context, req openapi.GetFederationSharePolicyRequestObject) (openapi.GetFederationSharePolicyResponseObject, error) {
	id := auth.IdentityFromContext(ctx)
	if id == nil {
		return openapi.GetFederationSharePolicy401JSONResponse{UnauthorizedJSONResponse: openapi.UnauthorizedJSONResponse{Error: msgAuth}}, nil
	}
	if !canRead(id) {
		return openapi.GetFederationSharePolicy403JSONResponse{ForbiddenJSONResponse: openapi.ForbiddenJSONResponse{Error: msgRead}}, nil
	}
	p, ok, err := loadPolicy(ctx, h.Pool, req.Id, "")
	if err != nil {
		return nil, err
	}
	if !ok {
		return openapi.GetFederationSharePolicy404JSONResponse{NotFoundJSONResponse: openapi.NotFoundJSONResponse{Error: "policy not found"}}, nil
	}
	v, err := h.one(ctx, h.Pool, p)
	if err != nil {
		return nil, err
	}
	return openapi.GetFederationSharePolicy200JSONResponse(v), nil
}

// --- POST /admin/federation/policies -----------------------------------------

func (h *AdminHandler) CreateFederationSharePolicy(ctx context.Context, req openapi.CreateFederationSharePolicyRequestObject) (openapi.CreateFederationSharePolicyResponseObject, error) {
	caller := auth.IdentityFromContext(ctx)
	if caller == nil {
		return openapi.CreateFederationSharePolicy401JSONResponse{UnauthorizedJSONResponse: openapi.UnauthorizedJSONResponse{Error: msgAuth}}, nil
	}
	if !canWrite(caller) {
		return openapi.CreateFederationSharePolicy403JSONResponse{ForbiddenJSONResponse: openapi.ForbiddenJSONResponse{Error: msgWrite}}, nil
	}
	bad := func(msg string) (openapi.CreateFederationSharePolicyResponseObject, error) {
		return openapi.CreateFederationSharePolicy400JSONResponse{BadRequestJSONResponse: openapi.BadRequestJSONResponse{Error: msg}}, nil
	}
	if req.Body == nil {
		return bad("request body required")
	}
	b := req.Body
	level, scope, msg := parseDraft(b)
	if msg != "" {
		return bad(msg)
	}
	allowOriginal := b.AllowOriginal != nil && *b.AllowOriginal
	allowAccessCopies := b.AllowAccessCopies != nil && *b.AllowAccessCopies

	var created Policy
	var resp openapi.CreateFederationSharePolicyResponseObject
	err := pgx.BeginFunc(ctx, h.Pool, func(tx pgx.Tx) error {
		resp = nil
		peer, ok, err := loadPeer(ctx, tx, uuid.UUID(b.PeerId), "FOR SHARE")
		if err != nil {
			return err
		}
		if !ok {
			resp = openapi.CreateFederationSharePolicy404JSONResponse{Error: "peer not found"}
			return nil
		}
		if r := peerRefusal(peer); r != "" {
			resp, _ = bad(r)
			return nil
		}
		if level == LevelTeam {
			ok, err := newEvaluator(tx).teamAvailable(ctx, uuid.UUID(*b.TeamId))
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
		// The caller is the creator: the criteria are checked against
		// what the caller may read (ADR 0111 section 8).
		inc, exc, err := draftCriteria(ctx, tx, caller.UserRef, level, b)
		if err != nil {
			if m, ok := invalidMessage(err); ok {
				resp, _ = bad(m)
				return nil
			}
			return err
		}
		created, err = scanPolicy(tx.QueryRow(ctx, `INSERT INTO federation_share_policies AS p
			    (peer_id, level, team_id, scope, expires_at, allow_original, allow_access_copies, created_by_user_ref)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
			RETURNING `+policyColumns, peer.ID, string(level), b.TeamId, string(scope), b.ExpiresAt,
			allowOriginal, allowAccessCopies, caller.UserRef))
		if err != nil {
			return fmt.Errorf("policies: create: %w", err)
		}
		// After the policy row, whose INSERT took the exclusive (17910, 0):
		// each criterion takes its field's and states' locks (00149).
		if err := writeCriteria(ctx, tx, created.ID, ModeInclude, inc); err != nil {
			return err
		}
		if err := writeCriteria(ctx, tx, created.ID, ModeExclude, exc); err != nil {
			return err
		}
		created.Includes, created.Excludes = inc, exc
		actor := caller.UserRef
		meta := map[string]any{
			"policy_id":           created.ID.String(),
			"peer_id":             created.PeerID.String(),
			"level":               string(created.Level),
			"scope":               string(created.Scope),
			"allow_original":      created.AllowOriginal,
			"allow_access_copies": created.AllowAccessCopies,
			"includes":            criteriaAudit(inc),
			"excludes":            criteriaAudit(exc),
		}
		if created.TeamID != nil {
			meta["team_id"] = created.TeamID.String()
		}
		if created.ExpiresAt != nil {
			meta["expires_at"] = created.ExpiresAt.UTC().Format(time.RFC3339Nano)
		}
		h.Audit.WriteInTx(ctx, audit.New(tx), audit.EventFederationPolicyCreated, nil, &actor, meta)
		return nil
	})
	if err != nil {
		return nil, err
	}
	if resp != nil {
		return resp, nil
	}
	h.wake()
	v, err := h.one(ctx, h.Pool, created)
	if err != nil {
		return nil, err
	}
	return openapi.CreateFederationSharePolicy201JSONResponse(v), nil
}

// --- PUT /admin/federation/policies/{id} -------------------------------------

func timeString(t *time.Time) any {
	if t == nil {
		return nil
	}
	return t.UTC().Format(time.RFC3339Nano)
}

func sameTime(a, b *time.Time) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return a.Equal(*b)
}

func (h *AdminHandler) UpdateFederationSharePolicy(ctx context.Context, req openapi.UpdateFederationSharePolicyRequestObject) (openapi.UpdateFederationSharePolicyResponseObject, error) {
	caller := auth.IdentityFromContext(ctx)
	if caller == nil {
		return openapi.UpdateFederationSharePolicy401JSONResponse{UnauthorizedJSONResponse: openapi.UnauthorizedJSONResponse{Error: msgAuth}}, nil
	}
	if !canWrite(caller) {
		return openapi.UpdateFederationSharePolicy403JSONResponse{ForbiddenJSONResponse: openapi.ForbiddenJSONResponse{Error: msgWrite}}, nil
	}
	bad := func(msg string) (openapi.UpdateFederationSharePolicyResponseObject, error) {
		return openapi.UpdateFederationSharePolicy400JSONResponse{BadRequestJSONResponse: openapi.BadRequestJSONResponse{Error: msg}}, nil
	}
	if req.Body == nil {
		return bad("request body required")
	}
	b := req.Body
	if b.PeerId != nil || b.Level != nil || b.TeamId != nil {
		return bad("a policy's peer, level and team cannot be edited; revoke it and create a new policy")
	}
	s := string(b.Scope)
	scope, msg := parseScope(&s)
	if msg != "" || s == "" {
		if msg == "" {
			msg = shares.ErrScopeInvalid.Error()
		}
		return bad(msg)
	}

	var updated Policy
	var resp openapi.UpdateFederationSharePolicyResponseObject
	err := pgx.BeginFunc(ctx, h.Pool, func(tx pgx.Tx) error {
		resp = nil
		cur, ok, err := loadPolicy(ctx, tx, req.Id, "FOR NO KEY UPDATE")
		if err != nil {
			return err
		}
		if !ok {
			resp = openapi.UpdateFederationSharePolicy404JSONResponse{NotFoundJSONResponse: openapi.NotFoundJSONResponse{Error: "policy not found"}}
			return nil
		}
		if !cur.Live() {
			resp = openapi.UpdateFederationSharePolicy409JSONResponse{Error: "the policy is revoked or expired; it is history and cannot be edited"}
			return nil
		}
		peer, ok, err := loadPeer(ctx, tx, cur.PeerID, "FOR SHARE")
		if err != nil {
			return err
		}
		if !ok {
			resp = openapi.UpdateFederationSharePolicy404JSONResponse{NotFoundJSONResponse: openapi.NotFoundJSONResponse{Error: "policy not found"}}
			return nil
		}
		if r := peerRefusal(peer); r != "" {
			resp, _ = bad(r)
			return nil
		}
		if ok, err := futureExpiry(ctx, tx, b.ExpiresAt); err != nil {
			return err
		} else if !ok {
			resp, _ = bad("expires_at must be in the future")
			return nil
		}
		changes := map[string]any{}
		if cur.Scope != scope {
			changes["scope"] = map[string]any{"before": string(cur.Scope), "after": string(scope)}
		}
		if !sameTime(cur.ExpiresAt, b.ExpiresAt) {
			changes["expires_at"] = map[string]any{"before": timeString(cur.ExpiresAt), "after": timeString(b.ExpiresAt)}
		}
		if cur.AllowOriginal != b.AllowOriginal {
			changes["allow_original"] = map[string]any{"before": cur.AllowOriginal, "after": b.AllowOriginal}
		}
		if cur.AllowAccessCopies != b.AllowAccessCopies {
			changes["allow_access_copies"] = map[string]any{"before": cur.AllowAccessCopies, "after": b.AllowAccessCopies}
		}
		// Criteria (#1792): a set given replaces that set, validated
		// against the policy's creator, not the editor (section 8).
		inc, exc := cur.Includes, cur.Excludes
		if b.Includes != nil || b.Excludes != nil {
			v, err := newCriteriaValidator(ctx, tx, cur.CreatedBy)
			if err != nil {
				return err
			}
			if b.Includes != nil {
				if inc, err = v.set(ctx, ModeInclude, *b.Includes); err != nil {
					if m, ok := invalidMessage(err); ok {
						resp, _ = bad(m)
						return nil
					}
					return err
				}
			}
			if b.Excludes != nil {
				if exc, err = v.set(ctx, ModeExclude, *b.Excludes); err != nil {
					if m, ok := invalidMessage(err); ok {
						resp, _ = bad(m)
						return nil
					}
					return err
				}
			}
			if m := criteriaCounts(cur.Level, len(inc), len(exc)); m != "" {
				resp, _ = bad(m)
				return nil
			}
		}
		incChanged, excChanged := !sameCriteria(cur.Includes, inc), !sameCriteria(cur.Excludes, exc)
		if incChanged {
			changes["includes"] = map[string]any{"before": criteriaAudit(cur.Includes), "after": criteriaAudit(inc)}
		}
		if excChanged {
			changes["excludes"] = map[string]any{"before": criteriaAudit(cur.Excludes), "after": criteriaAudit(exc)}
		}
		if len(changes) == 0 {
			updated = cur
			return nil
		}
		updated, err = scanPolicy(tx.QueryRow(ctx, `UPDATE federation_share_policies AS p
			   SET scope = $2, expires_at = $3, allow_original = $4, allow_access_copies = $5,
			       updated_by_user_ref = $6, updated_at = now()
			 WHERE p.id = $1
			RETURNING `+policyColumns, cur.ID, string(scope), b.ExpiresAt, b.AllowOriginal, b.AllowAccessCopies, caller.UserRef))
		if err != nil {
			return fmt.Errorf("policies: update: %w", err)
		}
		// Each criterion change queues a full pass (00149): objects that
		// leave the covered set are withdrawn, those that join it granted.
		if incChanged {
			if err := writeCriteria(ctx, tx, cur.ID, ModeInclude, inc); err != nil {
				return err
			}
		}
		if excChanged {
			if err := writeCriteria(ctx, tx, cur.ID, ModeExclude, exc); err != nil {
				return err
			}
		}
		updated.Includes, updated.Excludes = inc, exc
		actor := caller.UserRef
		h.Audit.WriteInTx(ctx, audit.New(tx), audit.EventFederationPolicyUpdated, nil, &actor, map[string]any{
			"policy_id": cur.ID.String(),
			"peer_id":   cur.PeerID.String(),
			"changes":   changes,
		})
		return nil
	})
	if err != nil {
		return nil, err
	}
	if resp != nil {
		return resp, nil
	}
	h.wake()
	v, err := h.one(ctx, h.Pool, updated)
	if err != nil {
		return nil, err
	}
	return openapi.UpdateFederationSharePolicy200JSONResponse(v), nil
}

// --- DELETE /admin/federation/policies/{id} ----------------------------------

func (h *AdminHandler) RevokeFederationSharePolicy(ctx context.Context, req openapi.RevokeFederationSharePolicyRequestObject) (openapi.RevokeFederationSharePolicyResponseObject, error) {
	caller := auth.IdentityFromContext(ctx)
	if caller == nil {
		return openapi.RevokeFederationSharePolicy401JSONResponse{UnauthorizedJSONResponse: openapi.UnauthorizedJSONResponse{Error: msgAuth}}, nil
	}
	if !canWrite(caller) {
		return openapi.RevokeFederationSharePolicy403JSONResponse{ForbiddenJSONResponse: openapi.ForbiddenJSONResponse{Error: msgWrite}}, nil
	}
	var resp openapi.RevokeFederationSharePolicyResponseObject
	err := pgx.BeginFunc(ctx, h.Pool, func(tx pgx.Tx) error {
		resp = nil
		cur, ok, err := loadPolicy(ctx, tx, req.Id, "FOR NO KEY UPDATE")
		if err != nil {
			return err
		}
		if !ok {
			resp = openapi.RevokeFederationSharePolicy404JSONResponse{NotFoundJSONResponse: openapi.NotFoundJSONResponse{Error: "policy not found"}}
			return nil
		}
		if cur.RevokedAt != nil {
			resp = openapi.RevokeFederationSharePolicy409JSONResponse{Error: "the policy is already revoked"}
			return nil
		}
		if _, err := tx.Exec(ctx, `UPDATE federation_share_policies SET revoked_at = now(), revoked_by_user_ref = $2 WHERE id = $1`,
			cur.ID, caller.UserRef); err != nil {
			return fmt.Errorf("policies: revoke: %w", err)
		}
		actor := caller.UserRef
		h.Audit.WriteInTx(ctx, audit.New(tx), audit.EventFederationPolicyRevoked, nil, &actor, map[string]any{
			"policy_id": cur.ID.String(),
			"peer_id":   cur.PeerID.String(),
		})
		return nil
	})
	if err != nil {
		return nil, err
	}
	if resp != nil {
		return resp, nil
	}
	h.wake()
	return openapi.RevokeFederationSharePolicy204Response{}, nil
}

// --- exclusions ----------------------------------------------------------------

func (h *AdminHandler) ListFederationSharePolicyExclusions(ctx context.Context, req openapi.ListFederationSharePolicyExclusionsRequestObject) (openapi.ListFederationSharePolicyExclusionsResponseObject, error) {
	id := auth.IdentityFromContext(ctx)
	if id == nil {
		return openapi.ListFederationSharePolicyExclusions401JSONResponse{UnauthorizedJSONResponse: openapi.UnauthorizedJSONResponse{Error: msgAuth}}, nil
	}
	if !canRead(id) {
		return openapi.ListFederationSharePolicyExclusions403JSONResponse{ForbiddenJSONResponse: openapi.ForbiddenJSONResponse{Error: msgRead}}, nil
	}
	if _, ok, err := loadPolicy(ctx, h.Pool, req.Id, ""); err != nil {
		return nil, err
	} else if !ok {
		return openapi.ListFederationSharePolicyExclusions404JSONResponse{NotFoundJSONResponse: openapi.NotFoundJSONResponse{Error: "policy not found"}}, nil
	}
	rows, err := h.Pool.Query(ctx, `SELECT policy_id, object_kind, object_id, created_by_user_ref, created_at, from_share_id
		FROM federation_share_policy_exclusions WHERE policy_id = $1 ORDER BY created_at DESC, object_kind, object_id`, req.Id)
	if err != nil {
		return nil, fmt.Errorf("policies: exclusions: %w", err)
	}
	defer rows.Close()
	out := openapi.FederationSharePolicyExclusionList{Items: []openapi.FederationSharePolicyExclusion{}}
	for rows.Next() {
		var e openapi.FederationSharePolicyExclusion
		var kind string
		if err := rows.Scan(&e.PolicyId, &kind, &e.ObjectId, &e.CreatedByUserRef, &e.CreatedAt, &e.FromShareId); err != nil {
			return nil, err
		}
		e.ObjectKind = openapi.FederationSharePolicyExclusionObjectKind(kind)
		out.Items = append(out.Items, e)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return openapi.ListFederationSharePolicyExclusions200JSONResponse(out), nil
}

func objectExists(ctx context.Context, db DBTX, kind federation.ShareObjectKind, id uuid.UUID) (bool, error) {
	table := "assets"
	if kind == federation.ShareObjectKindPost {
		table = "posts"
	}
	var ok bool
	err := db.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM `+table+` WHERE id = $1)`, id).Scan(&ok)
	return ok, err
}

func (h *AdminHandler) AddFederationSharePolicyExclusion(ctx context.Context, req openapi.AddFederationSharePolicyExclusionRequestObject) (openapi.AddFederationSharePolicyExclusionResponseObject, error) {
	caller := auth.IdentityFromContext(ctx)
	if caller == nil {
		return openapi.AddFederationSharePolicyExclusion401JSONResponse{UnauthorizedJSONResponse: openapi.UnauthorizedJSONResponse{Error: msgAuth}}, nil
	}
	if !canWrite(caller) {
		return openapi.AddFederationSharePolicyExclusion403JSONResponse{ForbiddenJSONResponse: openapi.ForbiddenJSONResponse{Error: msgWrite}}, nil
	}
	bad := func(msg string) (openapi.AddFederationSharePolicyExclusionResponseObject, error) {
		return openapi.AddFederationSharePolicyExclusion400JSONResponse{BadRequestJSONResponse: openapi.BadRequestJSONResponse{Error: msg}}, nil
	}
	if req.Body == nil {
		return bad("request body required")
	}
	kind := federation.ShareObjectKind(req.Body.ObjectKind)
	if kind != federation.ShareObjectKindAsset && kind != federation.ShareObjectKindPost {
		return bad("object_kind must be asset or post")
	}
	objectID := uuid.UUID(req.Body.ObjectId)
	var out openapi.FederationSharePolicyExclusion
	var resp openapi.AddFederationSharePolicyExclusionResponseObject
	err := pgx.BeginFunc(ctx, h.Pool, func(tx pgx.Tx) error {
		resp = nil
		// Read without a row lock: the (peer, object) lock comes first,
		// as in the processor (ADR 0111 section 14, lock order 3).
		pol, ok, err := loadPolicy(ctx, tx, req.Id, "")
		if err != nil {
			return err
		}
		if !ok {
			resp = openapi.AddFederationSharePolicyExclusion404JSONResponse{NotFoundJSONResponse: openapi.NotFoundJSONResponse{Error: "policy not found"}}
			return nil
		}
		if !pol.Live() {
			resp = openapi.AddFederationSharePolicyExclusion409JSONResponse{Error: "the policy is revoked or expired; it is history and cannot be edited"}
			return nil
		}
		if ok, err := objectExists(ctx, tx, kind, objectID); err != nil {
			return err
		} else if !ok {
			resp, _ = bad(string(kind) + " not found")
			return nil
		}
		if err := shares.LockPolicyObject(ctx, tx, pol.PeerID, kind, objectID); err != nil {
			return err
		}
		var kindOut string
		err = tx.QueryRow(ctx, `INSERT INTO federation_share_policy_exclusions (policy_id, object_kind, object_id, created_by_user_ref)
			VALUES ($1, $2, $3, $4) ON CONFLICT (policy_id, object_kind, object_id) DO NOTHING
			RETURNING policy_id, object_kind, object_id, created_by_user_ref, created_at, from_share_id`,
			pol.ID, string(kind), objectID, caller.UserRef).
			Scan(&out.PolicyId, &kindOut, &out.ObjectId, &out.CreatedByUserRef, &out.CreatedAt, &out.FromShareId)
		if errors.Is(err, pgx.ErrNoRows) {
			resp = openapi.AddFederationSharePolicyExclusion409JSONResponse{Error: "the object is already excluded from this policy"}
			return nil
		}
		if err != nil {
			return fmt.Errorf("policies: add exclusion: %w", err)
		}
		out.ObjectKind = openapi.FederationSharePolicyExclusionObjectKind(kindOut)
		actor := caller.UserRef
		h.Audit.WriteInTx(ctx, audit.New(tx), audit.EventFederationPolicyExclusionAdded, nil, &actor, map[string]any{
			"policy_id":         pol.ID.String(),
			"object_kind":       string(kind),
			"object_id":         objectID.String(),
			"from_share_revoke": false,
		})
		return nil
	})
	if err != nil {
		return nil, err
	}
	if resp != nil {
		return resp, nil
	}
	h.wake()
	return openapi.AddFederationSharePolicyExclusion201JSONResponse(out), nil
}

func (h *AdminHandler) RemoveFederationSharePolicyExclusion(ctx context.Context, req openapi.RemoveFederationSharePolicyExclusionRequestObject) (openapi.RemoveFederationSharePolicyExclusionResponseObject, error) {
	caller := auth.IdentityFromContext(ctx)
	if caller == nil {
		return openapi.RemoveFederationSharePolicyExclusion401JSONResponse{UnauthorizedJSONResponse: openapi.UnauthorizedJSONResponse{Error: msgAuth}}, nil
	}
	if !canWrite(caller) {
		return openapi.RemoveFederationSharePolicyExclusion403JSONResponse{ForbiddenJSONResponse: openapi.ForbiddenJSONResponse{Error: msgWrite}}, nil
	}
	kind := federation.ShareObjectKind(req.ObjectKind)
	notFound := openapi.RemoveFederationSharePolicyExclusion404JSONResponse{NotFoundJSONResponse: openapi.NotFoundJSONResponse{Error: "exclusion not found"}}
	if kind != federation.ShareObjectKindAsset && kind != federation.ShareObjectKindPost {
		return notFound, nil
	}
	var resp openapi.RemoveFederationSharePolicyExclusionResponseObject
	err := pgx.BeginFunc(ctx, h.Pool, func(tx pgx.Tx) error {
		resp = nil
		pol, ok, err := loadPolicy(ctx, tx, req.Id, "")
		if err != nil {
			return err
		}
		if !ok {
			resp = notFound
			return nil
		}
		if !pol.Live() {
			resp = openapi.RemoveFederationSharePolicyExclusion409JSONResponse{Error: "the policy is revoked or expired; it is history and cannot be edited"}
			return nil
		}
		if err := shares.LockPolicyObject(ctx, tx, pol.PeerID, kind, uuid.UUID(req.ObjectId)); err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `DELETE FROM federation_share_policy_exclusions WHERE policy_id = $1 AND object_kind = $2 AND object_id = $3`,
			pol.ID, string(kind), uuid.UUID(req.ObjectId))
		if err != nil {
			return fmt.Errorf("policies: remove exclusion: %w", err)
		}
		if tag.RowsAffected() == 0 {
			resp = notFound
			return nil
		}
		actor := caller.UserRef
		h.Audit.WriteInTx(ctx, audit.New(tx), audit.EventFederationPolicyExclusionRemoved, nil, &actor, map[string]any{
			"policy_id":   pol.ID.String(),
			"object_kind": string(kind),
			"object_id":   uuid.UUID(req.ObjectId).String(),
		})
		return nil
	})
	if err != nil {
		return nil, err
	}
	if resp != nil {
		return resp, nil
	}
	h.wake()
	return openapi.RemoveFederationSharePolicyExclusion204Response{}, nil
}

// --- GET /admin/federation/policies/{id}/shares ------------------------------

// ListFederationSharePolicyShares is the per-policy share history (ADR 0111
// section 15): every share the policy made or kept, live and ended. A
// superseded share names its successor (the share whose aa:Share its
// revoked_activity_id names); a share ended by an aa:Unshare carries that
// activity's observed delivery, matched by activity, peer and recipient
// exactly as a grant's (shares.DeliveryOf); the reason is the one its
// federation.share.revoked audit row recorded in the transaction that
// ended it.
func (h *AdminHandler) ListFederationSharePolicyShares(ctx context.Context, req openapi.ListFederationSharePolicySharesRequestObject) (openapi.ListFederationSharePolicySharesResponseObject, error) {
	id := auth.IdentityFromContext(ctx)
	if id == nil {
		return openapi.ListFederationSharePolicyShares401JSONResponse{UnauthorizedJSONResponse: openapi.UnauthorizedJSONResponse{Error: msgAuth}}, nil
	}
	if !canRead(id) {
		return openapi.ListFederationSharePolicyShares403JSONResponse{ForbiddenJSONResponse: openapi.ForbiddenJSONResponse{Error: msgRead}}, nil
	}
	if _, ok, err := loadPolicy(ctx, h.Pool, req.Id, ""); err != nil {
		return nil, err
	} else if !ok {
		return openapi.ListFederationSharePolicyShares404JSONResponse{NotFoundJSONResponse: openapi.NotFoundJSONResponse{Error: "policy not found"}}, nil
	}
	limit := 100
	if req.Params.Limit != nil && *req.Params.Limit > 0 && *req.Params.Limit <= 500 {
		limit = *req.Params.Limit
	}
	rows, err := h.Pool.Query(ctx, `SELECT s.id, s.grantor_user_ref, s.object_kind, s.object_id, s.peer_id, s.target_user_url,
		       s.scope, s.expires_at, s.notes, s.granted_activity_id, s.granted_at, s.revoked_at, s.revoked_activity_id,
		       s.created_at, s.updated_at, s.allow_original, s.allow_access_copies, s.policy_made,
		       l.unlinked_at IS NULL AND s.revoked_at IS NULL,
		       COALESCE(ra.activity_type, ''),
		       succ.id,
		       (SELECT e.metadata->>'reason' FROM audit_events e
		         WHERE e.event_type = $3 AND e.occurred_at = s.revoked_at AND e.metadata->>'share_id' = s.id::text
		         ORDER BY e.id LIMIT 1)
		  FROM federation_share_policy_links l
		  JOIN federation_shares s ON s.id = l.share_id
		  LEFT JOIN activities ra ON ra.id = s.revoked_activity_id
		  LEFT JOIN federation_shares succ ON succ.granted_activity_id = s.revoked_activity_id AND succ.id <> s.id
		 WHERE l.policy_id = $1
		 ORDER BY s.granted_at DESC, s.id DESC
		 LIMIT $2`, req.Id, limit, audit.EventFederationShareRevoked)
	if err != nil {
		return nil, fmt.Errorf("policies: shares: %w", err)
	}
	type item struct {
		share     shares.Share
		linked    bool
		endType   string
		successor *uuid.UUID
		reason    *string
	}
	var items []item
	for rows.Next() {
		var it item
		s := &it.share
		var kind, scope string
		var revokedAct *uuid.UUID
		if err := rows.Scan(&s.ID, &s.GrantorUserRef, &kind, &s.ObjectID, &s.PeerID, &s.TargetUserURL,
			&scope, &s.ExpiresAt, &s.Notes, &s.GrantedActivityID, &s.GrantedAt, &s.RevokedAt, &revokedAct,
			&s.CreatedAt, &s.UpdatedAt, &s.AllowOriginal, &s.AllowAccessCopies, &s.PolicyMade,
			&it.linked, &it.endType, &it.successor, &it.reason); err != nil {
			rows.Close()
			return nil, err
		}
		s.ObjectKind, s.Scope, s.RevokedActivityID = federation.ShareObjectKind(kind), federation.ShareScope(scope), revokedAct
		items = append(items, it)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	withDelivery := id.Can(shares.CapPoliciesAdmin)
	var grants map[uuid.UUID]shares.Delivery
	var unshares map[uuid.UUID]shares.Delivery
	if withDelivery && len(items) > 0 {
		list := make([]shares.Share, len(items))
		var ended []shares.ActivityDelivery
		for i, it := range items {
			list[i] = it.share
			if it.share.RevokedActivityID != nil && it.endType == string(federation.ActivityAAUnshare) {
				ended = append(ended, shares.ActivityDelivery{Key: it.share.ID, ActivityID: *it.share.RevokedActivityID, PeerID: it.share.PeerID})
			}
		}
		if grants, err = h.Registry.DeliveryOf(ctx, list); err != nil {
			return nil, err
		}
		if unshares, err = h.Registry.DeliveryOfActivities(ctx, ended); err != nil {
			return nil, err
		}
	}

	out := openapi.FederationSharePolicyShareList{Items: make([]openapi.FederationSharePolicyShare, 0, len(items))}
	for i := range items {
		it := &items[i]
		v := openapi.FederationSharePolicyShare{Share: shares.ShareAPI(&it.share), Linked: it.linked}
		if d, ok := grants[it.share.ID]; ok {
			dv := shares.DeliveryAPI(d)
			v.Share.Delivery = &dv
		}
		if it.share.RevokedAt.Valid {
			reason := openapi.FederationSharePolicyShareEndReasonOther
			switch {
			case it.endType == string(federation.ActivityAAShare):
				reason = openapi.FederationSharePolicyShareEndReasonSuperseded
				v.SuccessorShareId = it.successor
			case it.reason != nil:
				switch *it.reason {
				case "policy_withdrawn":
					reason = openapi.FederationSharePolicyShareEndReasonPolicyWithdrawn
				case "expired":
					reason = openapi.FederationSharePolicyShareEndReasonExpired
				case "user_revoked":
					reason = openapi.FederationSharePolicyShareEndReasonUserRevoked
				case "superseded":
					reason = openapi.FederationSharePolicyShareEndReasonSuperseded
				}
			}
			v.EndReason = &reason
			if d, ok := unshares[it.share.ID]; ok {
				dv := shares.DeliveryAPI(d)
				v.UnshareDelivery = &dv
			}
		}
		out.Items = append(out.Items, v)
	}
	return openapi.ListFederationSharePolicyShares200JSONResponse(out), nil
}
