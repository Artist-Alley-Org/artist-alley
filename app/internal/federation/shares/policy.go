// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// The share primitives below the grant and revoke handlers (#1791, ADR
// 0111). A sharing policy makes ordinary per-object shares "exactly as for
// a manual share": the same aa:Share / aa:Unshare activity, the same row,
// the same audit event and the same archival producer (the original-file
// announcement and, through the share triggers, the metadata and fields
// ledgers). So the grant transaction's writes live here, in one place, and
// both the manual grant handler (admin.go insertGrant) and the policy
// processor (package policies) call them inside their own transaction.
//
// What is new for policies, and only for policy-made shares:
//
//   - a re-issue (ADR 0111 section 10): one transaction records a new
//     aa:Share naming the live share's aa:Share as aa:supersedes, closes
//     the live row (revoked_at, revoked_activity_id = the NEW aa:Share, no
//     aa:Unshare), and inserts the successor row. The receiver applies the
//     successor and ends the old grant as superseded, with no gap;
//   - a withdrawal: an aa:Unshare from the grantor, reason
//     policy_withdrawn, never an exclusion;
//   - the expiry retirement in the caller's transaction, conditional on
//     the row still being expired, as the sweeper's.
//
// Every write here is the caller's transaction's: nothing commits, and the
// caller invalidates the per-object cache after its commit
// (Registry.InvalidateObject).

package shares

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/activities"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/activities/emit"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/audit"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/assetsend"
)

// CapPoliciesAdmin authorises sharing policies (ADR 0111 section 16): to
// create, edit and revoke them, manage their exclusions, revoke a
// policy-made share, and, for a policy-made share's grantor, to have the
// share's bytes fetched. Held globally; system.admin is a wildcard for it.
const CapPoliciesAdmin = "federation.policies.admin"

// ErrLiveRowChanged is returned by Reissue when the live row it was asked
// to supersede was closed by someone else first (an expiry retirement). The
// caller rolls back that object's writes and decides it again later.
var ErrLiveRowChanged = errors.New("shares: the live share changed before it could be re-issued")

// ErrPolicyShapeInvalid is a policy-made share that names a recipient,
// carries notes, or is not of an asset or a post (ADR 0111 sections 1, 3).
var ErrPolicyShapeInvalid = errors.New("shares: a policy-made share is of an asset or a post, to the peer as a whole, with no notes")

// grantWrite is one grant's writes inside a transaction.
type grantWrite struct {
	in         InsertInput
	shareID    uuid.UUID
	peerURL    string
	actor      emit.ActorContext
	expires    *time.Time
	supersedes string
	// closeLive, set for a re-issue only, is the live row the grant
	// supersedes: it is closed in the same transaction, pointing at the
	// new aa:Share, before the successor row is inserted.
	closeLive *uuid.UUID
	extraMeta map[string]any
}

// grantWriter holds what a grant's writes need.
type grantWriter struct {
	activities *activities.Writer
	auditRec   *audit.Recorder
	usernameFn func(ctx context.Context, userRef int64) string
}

// write records the aa:Share, (for a re-issue) closes the live row,
// inserts the share row, records the original-file announcement when the
// share carries allow_original to the peer as a whole, and writes
// federation.share.granted, all in tx (the design §7.2 write-ahead
// invariant). A unique violation of the grant tuple's slot is returned
// unwrapped enough for isUniqueViolation; tx is then aborted.
func (w grantWriter) write(ctx context.Context, tx pgx.Tx, g grantWrite) (FederationShare, error) {
	in := g.in
	em := emit.Share(g.actor, emit.ShareRef{
		ShareID:               g.shareID,
		ObjectKind:            in.ObjectKind,
		ObjectID:              in.ObjectID,
		PeerURL:               g.peerURL,
		TargetUserURL:         derefOrEmpty(in.TargetUserURL),
		Scope:                 in.Scope,
		ExpiresAt:             g.expires,
		Notes:                 in.Notes,
		SupersedesActivityURI: g.supersedes,
		AllowOriginal:         in.AllowOriginal,
		// The same typed input the row below persists (#1597).
		AllowAccessCopies: in.AllowAccessCopies,
	})

	// 1. Activity row → activity_id.
	activityRow, err := w.activities.RecordActivity(ctx, tx, em.Activity)
	if err != nil {
		return FederationShare{}, fmt.Errorf("shares: grant: emit aa:Share: %w", err)
	}
	activityID := activityRow.ID

	// A re-issue closes the live row first, so the successor can take the
	// tuple's slot. Its revoked_activity_id names the successor's aa:Share;
	// no aa:Unshare is recorded (ADR 0111 section 10).
	if g.closeLive != nil {
		tag, err := tx.Exec(ctx, `UPDATE federation_shares
			   SET revoked_at = NOW(), revoked_activity_id = $2, updated_at = NOW()
			 WHERE id = $1 AND revoked_at IS NULL`, *g.closeLive, activityID)
		if err != nil {
			return FederationShare{}, fmt.Errorf("shares: re-issue: close the live share: %w", err)
		}
		if tag.RowsAffected() != 1 {
			return FederationShare{}, ErrLiveRowChanged
		}
	}

	// 2. Share row with the real activity_id.
	shareRow, err := New(tx).InsertShare(ctx, InsertShareParams{
		// The id the envelope and the audit already carry (#1586).
		ID:                pgtype.UUID{Bytes: g.shareID, Valid: true},
		GrantorUserRef:    in.GrantorUserRef,
		ObjectKind:        string(in.ObjectKind),
		ObjectID:          pgtype.UUID{Bytes: in.ObjectID, Valid: true},
		PeerID:            pgtype.UUID{Bytes: in.PeerID, Valid: true},
		TargetUserUrl:     in.TargetUserURL,
		Scope:             string(in.Scope),
		ExpiresAt:         pgtype.Timestamptz{Time: timeOrZero(g.expires), Valid: g.expires != nil},
		Notes:             in.Notes,
		GrantedActivityID: pgtype.UUID{Bytes: activityID, Valid: true},
		AllowOriginal:     in.AllowOriginal,
		AllowAccessCopies: in.AllowAccessCopies,
		PolicyMade:        in.PolicyMade,
	})
	if err != nil {
		if isUniqueViolation(err) {
			return FederationShare{}, err
		}
		return FederationShare{}, fmt.Errorf("shares: grant: insert: %w", err)
	}

	// #1574: an original-file share of an asset to the peer as a whole
	// also announces the asset's current version to that peer
	// (aa:AssetVersion), in this transaction, after the aa:Share. It is
	// recorded only for a live local public or team asset and a peer that
	// negotiated archival-1 and original-transfer-1 (assetsend.Record);
	// the delivery worker sends it only after this aa:Share reached the
	// peer.
	if in.ObjectKind == federation.ShareObjectKindAsset && in.AllowOriginal && in.TargetUserURL == nil {
		if _, err := assetsend.Record(ctx, tx, w.activities, assetsend.Grant{
			ShareID: g.shareID, ShareActivityID: activityID, AssetID: in.ObjectID, PeerID: in.PeerID,
			PeerURL: g.peerURL, BaseURL: g.actor.BaseURL, Username: w.usernameFn,
		}); err != nil {
			return FederationShare{}, fmt.Errorf("shares: grant: %w", err)
		}
	}

	// 3. Audit event (federation.share.granted) — same tx, so it
	// commits/rolls-back atomically with steps 1+2 per the design §7.2
	// write-ahead invariant. The actor is the grantor.
	actorRef := in.GrantorUserRef
	auditMeta := map[string]any{
		"share_id":       g.shareID.String(),
		"object_kind":    string(in.ObjectKind),
		"object_id":      in.ObjectID.String(),
		"peer_id":        in.PeerID.String(),
		"scope":          string(in.Scope),
		"allow_original": in.AllowOriginal,
		// #1597: recorded in the same transaction as the row.
		"allow_access_copies": in.AllowAccessCopies,
		"correlation_id":      activityID.String(),
	}
	if in.TargetUserURL != nil {
		auditMeta["target_user_url"] = *in.TargetUserURL
	}
	if g.expires != nil {
		auditMeta["expires_at"] = g.expires.UTC().Format(time.RFC3339Nano)
	}
	for k, v := range g.extraMeta {
		auditMeta[k] = v
	}
	w.auditRec.WriteInTx(ctx, audit.New(tx), audit.EventFederationShareGranted, nil, &actorRef, auditMeta)
	return shareRow, nil
}

// Granter makes, re-issues, withdraws and retires policy-made shares inside
// the caller's transaction (file header). Every activity is emitted as the
// share's grantor and every audit row names the grantor as actor (ADR 0111
// section 15).
type Granter struct {
	Registry      *Registry
	Activities    *activities.Writer
	Audit         *audit.Recorder
	InstanceURLFn func(ctx context.Context) string
	UsernameFn    func(ctx context.Context, userRef int64) string
}

// PolicyGrant is what one policy-made share carries: the merge of its
// covering policies (ADR 0111 section 4). Meta is added to the share's
// federation.share.granted audit row (the link set's policy ids, the
// cause).
type PolicyGrant struct {
	GrantorUserRef    int64
	ObjectKind        federation.ShareObjectKind
	ObjectID          uuid.UUID
	PeerID            uuid.UUID
	PeerURL           string
	Scope             federation.ShareScope
	ExpiresAt         *time.Time
	AllowOriginal     bool
	AllowAccessCopies bool
	Meta              map[string]any
}

func (g Granter) writer() grantWriter {
	return grantWriter{activities: g.Activities, auditRec: g.Audit, usernameFn: g.UsernameFn}
}

func (g Granter) actor(ctx context.Context, grantor int64) emit.ActorContext {
	return emit.ActorContext{UserRef: grantor, Username: g.UsernameFn(ctx, grantor), BaseURL: g.InstanceURLFn(ctx)}
}

func (p PolicyGrant) input() (InsertInput, error) {
	in := InsertInput{
		GrantorUserRef:    p.GrantorUserRef,
		ObjectKind:        p.ObjectKind,
		ObjectID:          p.ObjectID,
		PeerID:            p.PeerID,
		Scope:             p.Scope,
		AllowOriginal:     p.AllowOriginal,
		AllowAccessCopies: p.AllowAccessCopies,
		PolicyMade:        true,
	}
	if err := in.Validate(); err != nil {
		return InsertInput{}, err
	}
	return in, nil
}

// Grant makes a new policy-made share in tx. Its aa:Share supersedes the
// tuple's previous share, if any, as every grant does (#1571). A slot held
// by another row comes back as a unique violation (IsSlotTaken); tx is then
// aborted, so the caller runs Grant under a savepoint.
func (g Granter) Grant(ctx context.Context, tx pgx.Tx, p PolicyGrant) (*Share, error) {
	in, err := p.input()
	if err != nil {
		return nil, err
	}
	supersedes, err := previousShareActivityURI(ctx, tx, in)
	if err != nil {
		return nil, fmt.Errorf("shares: policy grant: previous share: %w", err)
	}
	row, err := g.writer().write(ctx, tx, grantWrite{
		in: in, shareID: uuid.New(), peerURL: p.PeerURL, actor: g.actor(ctx, p.GrantorUserRef),
		expires: p.ExpiresAt, supersedes: supersedes, extraMeta: p.Meta,
	})
	if err != nil {
		return nil, err
	}
	return rowToShare(row), nil
}

// Reissue replaces the live policy-made share old with a successor carrying
// p, in tx (file header): a new aa:Share with aa:supersedes naming old's,
// old closed pointing at it, the successor inserted, and
// federation.share.revoked (reason superseded, with the successor's id)
// beside the successor's federation.share.granted.
func (g Granter) Reissue(ctx context.Context, tx pgx.Tx, old *Share, p PolicyGrant) (*Share, error) {
	if !old.PolicyMade {
		return nil, errors.New("shares: only a policy-made share is re-issued")
	}
	in, err := p.input()
	if err != nil {
		return nil, err
	}
	supersedes, err := grantedActivityURI(ctx, tx, old)
	if err != nil {
		return nil, fmt.Errorf("shares: re-issue: %w", err)
	}
	id := old.ID
	shareID := uuid.New()
	meta := map[string]any{"supersedes_share_id": old.ID.String()}
	for k, v := range p.Meta {
		meta[k] = v
	}
	row, err := g.writer().write(ctx, tx, grantWrite{
		in: in, shareID: shareID, peerURL: p.PeerURL, actor: g.actor(ctx, p.GrantorUserRef),
		expires: p.ExpiresAt, supersedes: supersedes, closeLive: &id, extraMeta: meta,
	})
	if err != nil {
		return nil, err
	}
	actorRef := old.GrantorUserRef
	revoked := map[string]any{
		"share_id":           old.ID.String(),
		"object_kind":        string(old.ObjectKind),
		"object_id":          old.ObjectID.String(),
		"peer_id":            old.PeerID.String(),
		"reason":             "superseded",
		"successor_share_id": shareID.String(),
		"correlation_id":     uuid.UUID(row.GrantedActivityID.Bytes).String(),
	}
	for k, v := range p.Meta {
		if _, set := revoked[k]; !set {
			revoked[k] = v
		}
	}
	g.Audit.WriteInTx(ctx, audit.New(tx), audit.EventFederationShareRevoked, nil, &actorRef, revoked)
	return rowToShare(row), nil
}

// Withdraw ends the live policy-made share s in tx with an aa:Unshare from
// its grantor naming the grant it ends (aa:revokes), and writes
// federation.share.revoked with reason policy_withdrawn plus meta. It makes
// no exclusion. revoked=false when the row was no longer live (nothing is
// written then; the caller rolls back its savepoint).
func (g Granter) Withdraw(ctx context.Context, tx pgx.Tx, s *Share, peerURL string, meta map[string]any) (bool, error) {
	return g.unshare(ctx, tx, s, peerURL, "policy_withdrawn", false, meta)
}

// RetireExpired ends the EXPIRED policy-made share s in tx exactly as the
// sweeper retires any expired share: an aa:Unshare from the grantor, the
// conditional RevokeExpiredShare, and federation.share.revoked with reason
// expired. retired=false when the row is no longer an unrevoked expired
// share; nothing was written then.
func (g Granter) RetireExpired(ctx context.Context, tx pgx.Tx, s *Share, peerURL string, meta map[string]any) (bool, error) {
	return g.unshare(ctx, tx, s, peerURL, "expired", true, meta)
}

func (g Granter) unshare(ctx context.Context, tx pgx.Tx, s *Share, peerURL, reason string, expired bool, meta map[string]any) (bool, error) {
	revokes, err := grantedActivityURI(ctx, tx, s)
	if err != nil {
		return false, err
	}
	notes := ""
	if expired {
		notes = "auto-revoked on expiry by the sharing policy processor"
	}
	em := emit.Unshare(g.actor(ctx, s.GrantorUserRef), emit.ShareRef{
		ShareID:    s.ID,
		ObjectKind: s.ObjectKind,
		ObjectID:   s.ObjectID,
		PeerURL:    peerURL,
		Scope:      s.Scope,
		Notes:      notes,
	}, revokes)
	sp, err := tx.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer sp.Rollback(ctx)
	activityRow, err := g.Activities.RecordActivity(ctx, sp, em.Activity)
	if err != nil {
		return false, fmt.Errorf("shares: %s: emit aa:Unshare: %w", reason, err)
	}
	q := New(sp)
	params := pgtype.UUID{Bytes: s.ID, Valid: true}
	act := pgtype.UUID{Bytes: activityRow.ID, Valid: true}
	if expired {
		_, err = q.RevokeExpiredShare(ctx, RevokeExpiredShareParams{ID: params, RevokedActivityID: act})
	} else {
		_, err = q.RevokeShare(ctx, RevokeShareParams{ID: params, RevokedActivityID: act})
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("shares: %s: revoke: %w", reason, err)
	}
	actorRef := s.GrantorUserRef
	m := map[string]any{
		"share_id":       s.ID.String(),
		"object_kind":    string(s.ObjectKind),
		"object_id":      s.ObjectID.String(),
		"peer_id":        s.PeerID.String(),
		"reason":         reason,
		"correlation_id": activityRow.ID.String(),
	}
	for k, v := range meta {
		if _, set := m[k]; !set {
			m[k] = v
		}
	}
	g.Audit.WriteInTx(ctx, audit.New(sp), audit.EventFederationShareRevoked, nil, &actorRef, m)
	if err := sp.Commit(ctx); err != nil {
		return false, err
	}
	return true, nil
}

// IsSlotTaken reports whether err is the grant tuple's unique slot being
// held by another row (federation_shares_active_uniq_idx).
func IsSlotTaken(err error) bool { return isUniqueViolation(err) }

// InvalidateObject drops the per-object cache of (kind, id) after a commit
// that changed its shares (cross-process via cache.Registry NOTIFY).
func (r *Registry) InvalidateObject(ctx context.Context, kind federation.ShareObjectKind, id uuid.UUID) {
	r.invalidateObject(ctx, kind, id)
}

// LockPolicyObject takes the transaction-scoped exclusive advisory lock of
// one (peer, object) (ADR 0111 section 14, lock order 3): the policy
// processor's decision about the object and an administrator's revoke of a
// policy-made share of it, or a direct exclusion of it, never interleave.
func LockPolicyObject(ctx context.Context, tx pgx.Tx, peerID uuid.UUID, kind federation.ShareObjectKind, objectID uuid.UUID) error {
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(17911, hashtext($1::text || ':' || $2 || ':' || $3::text))`,
		peerID, string(kind), objectID); err != nil {
		return fmt.Errorf("shares: lock %s %s for peer %s: %w", kind, objectID, peerID, err)
	}
	return nil
}

// HoldsPolicyAuthority reports whether user is active (approved = 1) and
// holds federation.policies.admin or system.admin globally now, through a
// global role (with its parents) or a global grant, and not revoked
// globally (ADR 0111 sections 2 and 16). It is the same resolution as
// auth's EffectiveCapabilitiesForUser, read through db.
func HoldsPolicyAuthority(ctx context.Context, db DBTX, user int64) (bool, error) {
	var ok bool
	err := db.QueryRow(ctx, `
		WITH RECURSIVE role_chain AS (
		    SELECT r.id, r.parent_id, 0 AS depth
		      FROM roles r JOIN user_roles ur ON ur.role_id = r.id
		     WHERE ur.user_ref = $1 AND ur.team_id IS NULL
		    UNION ALL
		    SELECT r.id, r.parent_id, rc.depth + 1
		      FROM roles r JOIN role_chain rc ON r.id = rc.parent_id
		     WHERE rc.depth < 32
		), caps AS (
		    SELECT rc.capability_code AS code FROM role_chain rch JOIN role_capabilities rc ON rc.role_id = rch.id
		    UNION
		    SELECT g.capability_code FROM user_capability_grants g WHERE g.user_ref = $1 AND g.team_id IS NULL
		)
		SELECT EXISTS (SELECT 1 FROM "user" u WHERE u.ref = $1 AND u.approved = 1)
		   AND EXISTS (SELECT 1 FROM caps c
		                WHERE c.code IN ($2, 'system.admin')
		                  AND NOT EXISTS (SELECT 1 FROM user_capability_revokes v
		                                   WHERE v.user_ref = $1 AND v.team_id IS NULL AND v.capability_code = c.code))`,
		user, CapPoliciesAdmin).Scan(&ok)
	if err != nil {
		return false, fmt.Errorf("shares: policy authority of user %d: %w", user, err)
	}
	return ok, nil
}
