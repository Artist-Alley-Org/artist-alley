// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// Package policies implements sharing policies for an auto-sync peer at
// the library, team and rule levels (#1791, #1792, ADR 0111): the policy
// store and its admin API (admin.go), the criteria of rules and excludes
// (criteria.go), the processor that turns the work ledger migrations
// 00148's and 00149's triggers fill into ordinary per-object shares
// (processor.go), the read-only preview of a draft policy (preview.go),
// and the runner and hourly sweep around them (runner.go).
//
// A policy is evaluated on this instance only. It makes and withdraws
// ordinary per-object shares through the shares package's grant
// primitives (shares.Granter), so every policy-made share has its own
// aa:Share / aa:Unshare from its grantor, its own row, its own audit event
// and the same archival producers as a manual one, and nothing changes on
// the wire. The policy itself is never sent.
//
// The coverage predicate (ADR 0111 section 1) has one definition: a policy
// covers an object when the policy is active (section 12: its peer is
// auto-sync, its creator is an active user holding
// federation.policies.admin globally, a team policy's team exists and is
// not deleted, and every field and state its criteria name exists;
// evaluator.suspendedReason) and the object satisfies the policy's
// coverage SQL (coverage.go: eligible at the policy's level, sections 6 to
// 8, and no exclude criterion or object exclusion of the policy matching
// it). The pass, the per-object decision and the preview all read both.
package policies

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/shares"
)

// Level is a policy's level.
type Level string

const (
	LevelLibrary Level = "library"
	LevelTeam    Level = "team"
	LevelRule    Level = "rule"
)

// Suspension reasons (ADR 0111 section 12), in the order they are checked.
const (
	SuspendedPeerNotAutoSync       = "peer_not_auto_sync"
	SuspendedCreatorLacksAuthority = "creator_lacks_authority"
	SuspendedTeamUnavailable       = "team_unavailable"
	SuspendedReferenceMissing      = "criterion_reference_missing"
)

// Held reasons (ADR 0111 section 12): the peer cannot receive.
const (
	HeldPeerBlocked          = "peer_blocked"
	HeldPeerDisabled         = "peer_disabled"
	HeldPeerNotConnected     = "peer_not_connected"
	HeldProfileNotNegotiated = "profile_not_negotiated"
)

// DBTX is what the store reads through: a pool or a transaction.
type DBTX = shares.DBTX

// Policy is one federation_share_policies row. Expired is judged by the
// database clock when the row was read.
type Policy struct {
	ID                uuid.UUID
	PeerID            uuid.UUID
	Level             Level
	TeamID            *uuid.UUID
	Scope             federation.ShareScope
	ExpiresAt         *time.Time
	AllowOriginal     bool
	AllowAccessCopies bool
	CreatedBy         int64
	CreatedAt         time.Time
	UpdatedBy         *int64
	UpdatedAt         *time.Time
	RevokedBy         *int64
	RevokedAt         *time.Time
	SuspendedReason   *string
	Expired           bool
	// Includes (a rule policy's) and Excludes are its criteria
	// (attachCriteria).
	Includes []Criterion
	Excludes []Criterion
}

// Live reports whether the policy is neither revoked nor expired.
func (p Policy) Live() bool { return p.RevokedAt == nil && !p.Expired }

const policyColumns = `p.id, p.peer_id, p.level, p.team_id, p.scope, p.expires_at, p.allow_original, p.allow_access_copies,
	p.created_by_user_ref, p.created_at, p.updated_by_user_ref, p.updated_at, p.revoked_by_user_ref, p.revoked_at,
	p.suspended_reason, (p.expires_at IS NOT NULL AND p.expires_at <= now())`

func scanPolicy(row pgx.Row) (Policy, error) {
	var p Policy
	var level, scope string
	err := row.Scan(&p.ID, &p.PeerID, &level, &p.TeamID, &scope, &p.ExpiresAt, &p.AllowOriginal, &p.AllowAccessCopies,
		&p.CreatedBy, &p.CreatedAt, &p.UpdatedBy, &p.UpdatedAt, &p.RevokedBy, &p.RevokedAt, &p.SuspendedReason, &p.Expired)
	p.Level, p.Scope = Level(level), federation.ShareScope(scope)
	return p, err
}

func scanPolicies(rows pgx.Rows, err error) ([]Policy, error) {
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Policy
	for rows.Next() {
		p, err := scanPolicy(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// loadPolicy reads one policy with its criteria; ok=false when it does not
// exist. suffix is appended to the query (a row lock).
func loadPolicy(ctx context.Context, db DBTX, id uuid.UUID, suffix string) (Policy, bool, error) {
	p, err := scanPolicy(db.QueryRow(ctx, `SELECT `+policyColumns+` FROM federation_share_policies p WHERE p.id = $1 `+suffix, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return Policy{}, false, nil
	}
	if err != nil {
		return Policy{}, false, fmt.Errorf("policies: read policy %s: %w", id, err)
	}
	one := []Policy{p}
	if err := attachCriteria(ctx, db, one); err != nil {
		return Policy{}, false, err
	}
	return one[0], true, nil
}

// livePolicies reads the live (not revoked, not expired) policies of one
// peer with their criteria, ordered by id; suffix is appended (a row
// lock).
func livePolicies(ctx context.Context, db DBTX, peerID uuid.UUID, suffix string) ([]Policy, error) {
	out, err := scanPolicies(db.Query(ctx, `SELECT `+policyColumns+` FROM federation_share_policies p
		WHERE p.peer_id = $1 AND p.revoked_at IS NULL AND (p.expires_at IS NULL OR p.expires_at > now())
		ORDER BY p.id `+suffix, peerID))
	if err != nil {
		return nil, fmt.Errorf("policies: read the live policies of peer %s: %w", peerID, err)
	}
	if err := attachCriteria(ctx, db, out); err != nil {
		return nil, err
	}
	return out, nil
}

// Peer is the state of a peer a policy needs (ADR 0111 section 12).
type Peer struct {
	ID          uuid.UUID
	InstanceURL string
	Enabled     bool
	Connected   bool
	Blocked     bool
	AutoSync    bool
	Lifecycle   bool
}

// HeldReason is why the peer cannot receive, "" when it can.
func (p Peer) HeldReason() string {
	switch {
	case p.Blocked:
		return HeldPeerBlocked
	case !p.Enabled:
		return HeldPeerDisabled
	case !p.Connected:
		return HeldPeerNotConnected
	case !p.Lifecycle:
		return HeldProfileNotNegotiated
	}
	return ""
}

// Held reports whether the peer cannot receive: the processor then changes
// nothing for it (ADR 0111 section 12).
func (p Peer) Held() bool { return p.HeldReason() != "" }

// loadPeer reads one peer; ok=false when it does not exist. suffix is
// appended (a row lock).
func loadPeer(ctx context.Context, db DBTX, id uuid.UUID, suffix string) (Peer, bool, error) {
	var p Peer
	err := db.QueryRow(ctx, `SELECT id, instance_url, enabled, status = 'connected', blocked, trust_tier = $2,
		       jsonb_typeof(capabilities) = 'array' AND capabilities ? $3
		  FROM federation_peers WHERE id = $1 `+suffix, id, string(federation.TrustAutoSync), federation.ProfileShareLifecycle1).
		Scan(&p.ID, &p.InstanceURL, &p.Enabled, &p.Connected, &p.Blocked, &p.AutoSync, &p.Lifecycle)
	if errors.Is(err, pgx.ErrNoRows) {
		return Peer{}, false, nil
	}
	if err != nil {
		return Peer{}, false, fmt.Errorf("policies: read peer %s: %w", id, err)
	}
	return p, true, nil
}

// evaluator answers the policy conditions of ADR 0111 section 12 that
// are not the peer's, memoised for one page or one request.
type evaluator struct {
	db         DBTX
	authority  map[int64]bool
	teams      map[uuid.UUID]bool
	references map[uuid.UUID]bool
}

func newEvaluator(db DBTX) *evaluator {
	return &evaluator{db: db, authority: map[int64]bool{}, teams: map[uuid.UUID]bool{}, references: map[uuid.UUID]bool{}}
}

// referencesExist is whether every field and state p's criteria name
// exists; a draft (p.ID zero) is never memoised.
func (e *evaluator) referencesExist(ctx context.Context, p Policy) (bool, error) {
	if v, ok := e.references[p.ID]; ok && p.ID != uuid.Nil {
		return v, nil
	}
	v, err := referencesExist(ctx, e.db, p)
	if err != nil {
		return false, err
	}
	if p.ID != uuid.Nil {
		e.references[p.ID] = v
	}
	return v, nil
}

func (e *evaluator) creatorHolds(ctx context.Context, user int64) (bool, error) {
	if v, ok := e.authority[user]; ok {
		return v, nil
	}
	v, err := shares.HoldsPolicyAuthority(ctx, e.db, user)
	if err != nil {
		return false, err
	}
	e.authority[user] = v
	return v, nil
}

func (e *evaluator) teamAvailable(ctx context.Context, team uuid.UUID) (bool, error) {
	if v, ok := e.teams[team]; ok {
		return v, nil
	}
	var v bool
	if err := e.db.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM teams WHERE id = $1 AND deleted_at IS NULL)`, team).Scan(&v); err != nil {
		return false, fmt.Errorf("policies: read team %s: %w", team, err)
	}
	e.teams[team] = v
	return v, nil
}

// suspendedReason is why a live policy is suspended (ADR 0111 section
// 12), "" when it is active. The peer's held state is not part of it.
func (e *evaluator) suspendedReason(ctx context.Context, p Policy, peer Peer) (string, error) {
	if !peer.AutoSync {
		return SuspendedPeerNotAutoSync, nil
	}
	ok, err := e.creatorHolds(ctx, p.CreatedBy)
	if err != nil {
		return "", err
	}
	if !ok {
		return SuspendedCreatorLacksAuthority, nil
	}
	if p.Level == LevelTeam {
		if p.TeamID == nil {
			return SuspendedTeamUnavailable, nil
		}
		ok, err := e.teamAvailable(ctx, *p.TeamID)
		if err != nil {
			return "", err
		}
		if !ok {
			return SuspendedTeamUnavailable, nil
		}
	}
	ok, err = e.referencesExist(ctx, p)
	if err != nil {
		return "", err
	}
	if !ok {
		return SuspendedReferenceMissing, nil
	}
	return "", nil
}

// scopeRank orders the share scopes, view < comment < annotate < remix.
func scopeRank(s federation.ShareScope) int {
	switch s {
	case federation.ShareScopeView:
		return 1
	case federation.ShareScopeComment:
		return 2
	case federation.ShareScopeAnnotate:
		return 3
	case federation.ShareScopeRemix:
		return 4
	}
	return 0
}

// attributes is what one policy-made share carries.
type attributes struct {
	scope             federation.ShareScope
	expiresAt         *time.Time
	allowOriginal     bool
	allowAccessCopies bool
}

// merge is the merge of the covering policies of one (grantor, object,
// peer) (ADR 0111 section 4): the highest scope; no expiry when any has
// none, otherwise the latest; each byte grant when any sets it, for an
// asset only. covering is never empty.
func merge(covering []Policy, kind federation.ShareObjectKind) attributes {
	var a attributes
	noExpiry := false
	for _, p := range covering {
		if scopeRank(p.Scope) > scopeRank(a.scope) {
			a.scope = p.Scope
		}
		if p.ExpiresAt == nil {
			noExpiry = true
		} else if a.expiresAt == nil || p.ExpiresAt.After(*a.expiresAt) {
			t := *p.ExpiresAt
			a.expiresAt = &t
		}
		if kind == federation.ShareObjectKindAsset {
			a.allowOriginal = a.allowOriginal || p.AllowOriginal
			a.allowAccessCopies = a.allowAccessCopies || p.AllowAccessCopies
		}
	}
	if noExpiry {
		a.expiresAt = nil
	}
	return a
}

// sameAttributes reports whether the live row s already carries a.
func sameAttributes(s *shares.Share, a attributes) bool {
	if s.Scope != a.scope || s.AllowOriginal != a.allowOriginal || s.AllowAccessCopies != a.allowAccessCopies {
		return false
	}
	if a.expiresAt == nil || !s.ExpiresAt.Valid {
		return a.expiresAt == nil && !s.ExpiresAt.Valid
	}
	return s.ExpiresAt.Time.Equal(*a.expiresAt)
}
