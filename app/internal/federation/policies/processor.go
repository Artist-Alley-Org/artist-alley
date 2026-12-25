// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

package policies

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/audit"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation/shares"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/visibility"
)

// The page bounds of Processor.RunOnce (ADR 0111 section 14: "page size
// and bound are #1791's to set").
const (
	DefaultPage = 16
	MaxPage     = 64
	// DefaultPaceDelay is how long a grant page waits before its peer's
	// queued deliveries are counted again.
	DefaultPaceDelay = 2 * time.Second
)

// ErrPage is a page size out of range.
var ErrPage = errors.New("policies: page size out of range")

// Processor works the policy ledger, federation_policy_work (migration
// 00148), one bounded page of one row per RunOnce, each page one READ
// COMMITTED transaction that commits its share writes and its cursor
// together. A crash repeats at most the page that was running, and every
// decision is recomputed from current state, so a repeated page finds the
// share it made and does nothing (ADR 0111 section 14, restart safety).
//
// Row kinds:
//
//   - 'asset' / 'post': decide the object for its peer, or for each peer
//     with a live policy (a page of peers after the cursor). An asset's
//     row also queues every post carrying it, since a post's tier is the
//     strictest of its assets' (section 7).
//   - 'policy': a full pass of one policy, by stage: 'linked' (the objects
//     of its live shares), then, while it is active, 'asset' and 'post'
//     (the eligible objects of its level). A pass of an active policy is
//     paced: a page starts only while its peer's queued outbound
//     deliveries are below one page, else the row waits PaceDelay. A pass
//     of a suspended, revoked or expired policy only withdraws and is not
//     paced (section 14).
//   - 'peer': a full pass of each live policy of the peer.
//
// Work for a held peer (disabled, blocked, not connected, or without
// share-lifecycle-1) is dropped without a change: the change that makes the
// peer able to receive again queues a full pass of it (the peer producer),
// which is the "work waits" of section 12.
//
// The transaction is marked as the processor's (aa.policy_processor), so
// its own share writes queue no policy work.
type Processor struct {
	Pool      *pgxpool.Pool
	Granter   shares.Granter
	Audit     *audit.Recorder
	Logger    *slog.Logger
	Page      int
	PaceDelay time.Duration
}

type objectRef struct {
	kind federation.ShareObjectKind
	id   uuid.UUID
}

type workRow struct {
	id       uuid.UUID
	kind     string
	asset    *uuid.UUID
	post     *uuid.UUID
	policy   *uuid.UUID
	peer     *uuid.UUID
	stage    *string
	cursor   *uuid.UUID
	cause    string
	notStart bool
	reissue  bool
	created  time.Time
}

// page is one RunOnce's transaction.
type page struct {
	p       *Processor
	tx      pgx.Tx
	ev      *evaluator
	limit   int
	touched map[objectRef]struct{}
	// notice, when set, asks RunOnce to record the peer's policy states
	// after the page commits (notice), in its own transaction: it takes
	// policy row locks, which a page holding (peer, object) locks must not
	// wait for.
	notice *noticeReq
}

type noticeReq struct {
	peer  uuid.UUID
	skip  *uuid.UUID
	queue bool
}

// RunOnce processes one page of the oldest due, unclaimed row. worked is
// false when no row was due. On an error nothing of the page is kept.
func (p *Processor) RunOnce(ctx context.Context) (worked bool, err error) {
	limit := p.Page
	if limit == 0 {
		limit = DefaultPage
	}
	if limit < 0 || limit > MaxPage {
		return false, ErrPage
	}
	var touched map[objectRef]struct{}
	var notice *noticeReq
	err = pgx.BeginFunc(ctx, p.Pool, func(tx pgx.Tx) error {
		touched = map[objectRef]struct{}{}
		worked, notice = false, nil
		if _, err := tx.Exec(ctx, `SELECT set_config('aa.policy_processor', 'on', true)`); err != nil {
			return err
		}
		var w workRow
		err := tx.QueryRow(ctx, `SELECT id, kind, asset_id, post_id, policy_id, peer_id, stage, cursor_id, cause, cursor_id IS NULL,
			       reissue_bytes, created_at
			  FROM federation_policy_work
			 WHERE not_before IS NULL OR not_before <= now()
			 ORDER BY created_at, id LIMIT 1 FOR UPDATE SKIP LOCKED`).
			Scan(&w.id, &w.kind, &w.asset, &w.post, &w.policy, &w.peer, &w.stage, &w.cursor, &w.cause, &w.notStart,
				&w.reissue, &w.created)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("policies: claim work: %w", err)
		}
		worked = true
		pg := &page{p: p, tx: tx, ev: newEvaluator(tx), limit: limit, touched: touched}
		defer func() { notice = pg.notice }()
		switch {
		case (w.kind == "asset" && w.asset != nil) || (w.kind == "post" && w.post != nil):
			return pg.object(ctx, w)
		case w.kind == "policy" && w.policy != nil && w.stage != nil:
			return pg.policyPass(ctx, w)
		case w.kind == "peer" && w.peer != nil:
			return pg.peerPass(ctx, w)
		}
		return fmt.Errorf("policies: work %s has an unknown shape", w.id)
	})
	if err != nil {
		return false, err
	}
	for o := range touched {
		p.Granter.Registry.InvalidateObject(ctx, o.kind, o.id)
	}
	if notice != nil {
		if _, err := p.Notice(ctx, notice.peer, notice.skip, notice.queue); err != nil {
			return true, err
		}
	}
	return worked, nil
}

// Notice records, in its own transaction, the suspensions and resumptions
// of the live policies of peer the processor has not recorded yet (see
// notice), and returns how many it recorded. A missing peer records
// nothing.
func (p *Processor) Notice(ctx context.Context, peerID uuid.UUID, skip *uuid.UUID, queue bool) (int, error) {
	var n int
	err := pgx.BeginFunc(ctx, p.Pool, func(tx pgx.Tx) error {
		n = 0
		peer, ok, err := loadPeer(ctx, tx, peerID, "")
		if err != nil || !ok {
			return err
		}
		pg := &page{p: p, tx: tx, ev: newEvaluator(tx)}
		n, err = pg.recordStates(ctx, peer, skip, queue)
		return err
	})
	return n, err
}

func (pg *page) done(ctx context.Context, id uuid.UUID) error {
	if _, err := pg.tx.Exec(ctx, `DELETE FROM federation_policy_work WHERE id = $1`, id); err != nil {
		return fmt.Errorf("policies: complete work: %w", err)
	}
	return nil
}

func (pg *page) advance(ctx context.Context, id uuid.UUID, stage *string, cursor uuid.UUID) error {
	if _, err := pg.tx.Exec(ctx, `UPDATE federation_policy_work SET stage = $2, cursor_id = $3 WHERE id = $1`, id, stage, cursor); err != nil {
		return fmt.Errorf("policies: advance work: %w", err)
	}
	return nil
}

// coalesce deletes the not-started, due rows matching where (beside row
// id) that no other processor holds: their changes committed before this
// statement, and every decision below reads current state after it. $1 is
// id; further arguments follow.
func (pg *page) coalesce(ctx context.Context, id uuid.UUID, where string, args ...any) error {
	if _, err := pg.tx.Exec(ctx, `DELETE FROM federation_policy_work WHERE id IN (
		SELECT id FROM federation_policy_work WHERE id <> $1 AND cursor_id IS NULL
		   AND (not_before IS NULL OR not_before <= now()) AND `+where+` FOR UPDATE SKIP LOCKED)`, append([]any{id}, args...)...); err != nil {
		return fmt.Errorf("policies: coalesce work: %w", err)
	}
	return nil
}

func uuids(ctx context.Context, tx pgx.Tx, sql string, args ...any) ([]uuid.UUID, error) {
	rows, err := tx.Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []uuid.UUID
	for rows.Next() {
		var id uuid.UUID
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// --- object rows -------------------------------------------------------

func (pg *page) object(ctx context.Context, w workRow) error {
	kind, id, column := federation.ShareObjectKindAsset, w.asset, "asset_id"
	if w.kind == "post" {
		kind, id, column = federation.ShareObjectKindPost, w.post, "post_id"
	}
	if w.notStart {
		if w.peer != nil {
			if err := pg.coalesce(ctx, w.id, `kind = $2 AND `+column+` = $3 AND peer_id = $4`, w.kind, *id, *w.peer); err != nil {
				return err
			}
		} else if err := pg.coalesce(ctx, w.id, `kind = $2 AND `+column+` = $3`, w.kind, *id); err != nil {
			return err
		}
		// An asset's tier is part of every post carrying it (section 7):
		// queue those posts, for the same peer or every peer, once.
		if kind == federation.ShareObjectKindAsset && w.cause == "object_changed" {
			if _, err := pg.tx.Exec(ctx, `INSERT INTO federation_policy_work (kind, post_id, peer_id, cause)
				SELECT 'post', c.post_id, $2, 'object_changed' FROM (
				    SELECT pa.post_id FROM post_assets pa WHERE pa.asset_id = $1
				    UNION SELECT p.id FROM posts p WHERE p.cover_asset_id = $1 OR p.cover_thumbnail_asset_id = $1) c
				ORDER BY c.post_id`, *id, w.peer); err != nil {
				return fmt.Errorf("policies: queue the posts of asset %s: %w", *id, err)
			}
		}
	}
	if w.peer != nil {
		if err := pg.decide(ctx, *w.peer, kind, *id, w.cause, nil); err != nil {
			return err
		}
		return pg.done(ctx, w.id)
	}
	peers, err := uuids(ctx, pg.tx, `SELECT DISTINCT p.peer_id FROM federation_share_policies p
		WHERE p.revoked_at IS NULL AND (p.expires_at IS NULL OR p.expires_at > now())
		  AND ($1::uuid IS NULL OR p.peer_id > $1) ORDER BY p.peer_id LIMIT $2`, w.cursor, pg.limit)
	if err != nil {
		return fmt.Errorf("policies: read the peers with a live policy: %w", err)
	}
	for _, peer := range peers {
		if err := pg.decide(ctx, peer, kind, *id, w.cause, nil); err != nil {
			return err
		}
	}
	if len(peers) < pg.limit {
		return pg.done(ctx, w.id)
	}
	return pg.advance(ctx, w.id, nil, peers[len(peers)-1])
}

// --- peer rows -----------------------------------------------------------

func (pg *page) peerPass(ctx context.Context, w workRow) error {
	peer, ok, err := loadPeer(ctx, pg.tx, *w.peer, "")
	if err != nil {
		return err
	}
	if !ok || peer.Held() {
		return pg.done(ctx, w.id)
	}
	if w.notStart {
		// A row that re-issues byte grants absorbs those that do not, never
		// the other way round.
		if err := pg.coalesce(ctx, w.id, `kind = 'peer' AND peer_id = $2 AND (NOT reissue_bytes OR $3)`, *w.peer, w.reissue); err != nil {
			return err
		}
		pg.notice = &noticeReq{peer: peer.ID}
	}
	ids, err := uuids(ctx, pg.tx, `SELECT p.id FROM federation_share_policies p
		WHERE p.peer_id = $1 AND p.revoked_at IS NULL AND (p.expires_at IS NULL OR p.expires_at > now())
		  AND ($2::uuid IS NULL OR p.id > $2) ORDER BY p.id LIMIT $3`, *w.peer, w.cursor, pg.limit)
	if err != nil {
		return fmt.Errorf("policies: read the policies of peer %s: %w", *w.peer, err)
	}
	if len(ids) > 0 {
		if _, err := pg.tx.Exec(ctx, `INSERT INTO federation_policy_work (kind, policy_id, peer_id, stage, cause, reissue_bytes)
			SELECT 'policy', t.id, $2, 'linked', $3, $4 FROM unnest($1::uuid[]) WITH ORDINALITY AS t(id, n) ORDER BY n`,
			ids, *w.peer, w.cause, w.reissue); err != nil {
			return fmt.Errorf("policies: queue the policies of peer %s: %w", *w.peer, err)
		}
	}
	if len(ids) < pg.limit {
		return pg.done(ctx, w.id)
	}
	return pg.advance(ctx, w.id, nil, ids[len(ids)-1])
}

// --- policy rows ---------------------------------------------------------

var stages = []string{"linked", "asset", "post"}

func nextStage(s string) *string {
	for i, v := range stages {
		if v == s && i+1 < len(stages) {
			n := stages[i+1]
			return &n
		}
	}
	return nil
}

func (pg *page) policyPass(ctx context.Context, w workRow) error {
	pol, ok, err := loadPolicy(ctx, pg.tx, *w.policy, "")
	if err != nil {
		return err
	}
	if !ok {
		return pg.done(ctx, w.id)
	}
	peer, ok, err := loadPeer(ctx, pg.tx, pol.PeerID, "")
	if err != nil {
		return err
	}
	if !ok || peer.Held() {
		return pg.done(ctx, w.id)
	}
	if w.notStart && *w.stage == "linked" {
		if err := pg.coalesce(ctx, w.id, `kind = 'policy' AND policy_id = $2 AND stage = 'linked' AND (NOT reissue_bytes OR $3)`,
			pol.ID, w.reissue); err != nil {
			return err
		}
		id := pol.ID
		pg.notice = &noticeReq{peer: peer.ID, skip: &id, queue: true}
	}
	reason := ""
	if pol.Live() {
		if reason, err = pg.ev.suspendedReason(ctx, pol, peer); err != nil {
			return err
		}
	}
	active := pol.Live() && reason == ""
	stage := *w.stage
	if !active && stage != "linked" {
		// A suspended, revoked or expired policy grants nothing: only its
		// own shares need deciding, which the linked stage did.
		return pg.done(ctx, w.id)
	}
	if active {
		over, err := pg.overBudget(ctx, pol.PeerID)
		if err != nil {
			return err
		}
		if over {
			delay := pg.p.PaceDelay
			if delay <= 0 {
				delay = DefaultPaceDelay
			}
			if _, err := pg.tx.Exec(ctx, `UPDATE federation_policy_work SET not_before = now() + $2::interval WHERE id = $1`,
				w.id, pgtype.Interval{Microseconds: delay.Microseconds(), Valid: true}); err != nil {
				return fmt.Errorf("policies: pace work: %w", err)
			}
			return nil
		}
	}
	var objects []objectRef
	var cursor []uuid.UUID
	switch stage {
	case "linked":
		rows, err := pg.tx.Query(ctx, `SELECT s.id, s.object_kind, s.object_id
			  FROM federation_share_policy_links l JOIN federation_shares s ON s.id = l.share_id
			 WHERE l.policy_id = $1 AND l.unlinked_at IS NULL AND s.revoked_at IS NULL
			   AND ($2::uuid IS NULL OR s.id > $2)
			 ORDER BY s.id LIMIT $3`, pol.ID, w.cursor, pg.limit)
		if err != nil {
			return fmt.Errorf("policies: read the shares of policy %s: %w", pol.ID, err)
		}
		for rows.Next() {
			var sid, oid uuid.UUID
			var kind string
			if err := rows.Scan(&sid, &kind, &oid); err != nil {
				rows.Close()
				return err
			}
			cursor = append(cursor, sid)
			objects = append(objects, objectRef{federation.ShareObjectKind(kind), oid})
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
	case "asset":
		ids, err := uuids(ctx, pg.tx, `SELECT a.id FROM assets a LEFT JOIN workflow_states ws ON ws.id = a.state_id
			WHERE a.origin_server_id IS NULL AND a.deleted_at IS NULL AND a.sensitivity IN ('public', 'team')
			  AND (a.state_id IS NULL OR (ws.domain = 'asset:' || a.asset_type::text AND NOT ws.is_terminal))
			  AND ($2::uuid IS NULL OR a.team_id = $2) AND ($3::uuid IS NULL OR a.id > $3)
			  AND NOT EXISTS (SELECT 1 FROM federation_share_policy_exclusions x
			                   WHERE x.policy_id = $1 AND x.object_kind = 'asset' AND x.object_id = a.id)
			ORDER BY a.id LIMIT $4`, pol.ID, pol.TeamID, w.cursor, pg.limit)
		if err != nil {
			return fmt.Errorf("policies: read the assets of policy %s: %w", pol.ID, err)
		}
		cursor = ids
		for _, id := range ids {
			objects = append(objects, objectRef{federation.ShareObjectKindAsset, id})
		}
	case "post":
		ids, err := uuids(ctx, pg.tx, `SELECT p.id FROM posts p
			WHERE p.origin_server_id IS NULL AND p.deleted_at IS NULL AND p.visibility = 'public'
			  AND p.state_id = (SELECT id FROM workflow_states WHERE domain = $5 AND code = $6)
			  AND ($2::uuid IS NULL OR p.team_id = $2) AND ($3::uuid IS NULL OR p.id > $3)
			  AND NOT EXISTS (SELECT 1 FROM federation_share_policy_exclusions x
			                   WHERE x.policy_id = $1 AND x.object_kind = 'post' AND x.object_id = p.id)
			ORDER BY p.id LIMIT $4`, pol.ID, pol.TeamID, w.cursor, pg.limit,
			visibility.PostWorkflowDomain, visibility.PostPublishedStateCode)
		if err != nil {
			return fmt.Errorf("policies: read the posts of policy %s: %w", pol.ID, err)
		}
		cursor = ids
		for _, id := range ids {
			objects = append(objects, objectRef{federation.ShareObjectKindPost, id})
		}
	default:
		return fmt.Errorf("policies: work %s has an unknown stage %q", w.id, stage)
	}
	cause := w.cause
	// A pass after a change of what the peer can be told about byte
	// grants re-issues, in its linked stage, the shares made before it.
	var reissueBefore *time.Time
	if w.reissue && stage == "linked" {
		reissueBefore = &w.created
	}
	for _, o := range objects {
		if err := pg.decide(ctx, pol.PeerID, o.kind, o.id, cause, reissueBefore); err != nil {
			return err
		}
	}
	if len(cursor) < pg.limit {
		next := nextStage(stage)
		if next == nil || !active {
			return pg.done(ctx, w.id)
		}
		if _, err := pg.tx.Exec(ctx, `UPDATE federation_policy_work SET stage = $2, cursor_id = NULL WHERE id = $1`, w.id, *next); err != nil {
			return fmt.Errorf("policies: advance work: %w", err)
		}
		return nil
	}
	return pg.advance(ctx, w.id, &stage, cursor[len(cursor)-1])
}

// overBudget reports whether the peer's queued outbound deliveries (outbox
// rows waiting to be sent, and share grants not yet routed to the outbox)
// reach one page: a grant page then waits (ADR 0111 section 14).
func (pg *page) overBudget(ctx context.Context, peer uuid.UUID) (bool, error) {
	var n int
	err := pg.tx.QueryRow(ctx, `SELECT
		  (SELECT count(*) FROM (SELECT 1 FROM federation_outbox o WHERE o.peer_id = $1 AND o.status = 'queued' LIMIT $2) q)
		+ (SELECT count(*) FROM (SELECT 1 FROM federation_dispatch_work w
		                           JOIN federation_shares s ON s.granted_activity_id = w.activity_id
		                          WHERE s.peer_id = $1 LIMIT $2) d)`, peer, pg.limit).Scan(&n)
	if err != nil {
		return false, fmt.Errorf("policies: count the queued deliveries of peer %s: %w", peer, err)
	}
	return n >= pg.limit, nil
}

// recordStates records, for each live policy of peer, a change of its
// suspension the processor has not recorded yet: the stored
// suspended_reason, and federation.policy.suspended or .resumed with the
// condition (ADR 0111 section 15). With queue, a policy whose state
// changed also gets a full pass (its shares withdrawn, or granted again),
// except skip, whose pass is the caller's. A row another processor already
// updated is left alone. It returns how many changes it recorded.
func (pg *page) recordStates(ctx context.Context, peer Peer, skip *uuid.UUID, queue bool) (int, error) {
	pols, err := livePolicies(ctx, pg.tx, peer.ID, "")
	if err != nil {
		return 0, err
	}
	n := 0
	for _, pol := range pols {
		reason, err := pg.ev.suspendedReason(ctx, pol, peer)
		if err != nil {
			return 0, err
		}
		prev := ""
		if pol.SuspendedReason != nil {
			prev = *pol.SuspendedReason
		}
		if reason == prev {
			continue
		}
		var next *string
		if reason != "" {
			next = &reason
		}
		tag, err := pg.tx.Exec(ctx, `UPDATE federation_share_policies SET suspended_reason = $2
			WHERE id = $1 AND suspended_reason IS NOT DISTINCT FROM $3`, pol.ID, next, pol.SuspendedReason)
		if err != nil {
			return 0, fmt.Errorf("policies: record the state of policy %s: %w", pol.ID, err)
		}
		if tag.RowsAffected() == 0 {
			continue
		}
		n++
		event, condition := audit.EventFederationPolicySuspended, reason
		if reason == "" {
			event, condition = audit.EventFederationPolicyResumed, prev
		}
		if pg.p.Audit != nil {
			pg.p.Audit.WriteInTx(ctx, audit.New(pg.tx), event, nil, nil, map[string]any{
				"policy_id": pol.ID.String(),
				"peer_id":   pol.PeerID.String(),
				"condition": condition,
			})
		}
		if queue && (skip == nil || *skip != pol.ID) {
			if _, err := pg.tx.Exec(ctx, `INSERT INTO federation_policy_work (kind, policy_id, peer_id, stage, cause)
				VALUES ('policy', $1, $2, 'linked', 'policy_changed')`, pol.ID, pol.PeerID); err != nil {
				return 0, fmt.Errorf("policies: queue a pass of policy %s: %w", pol.ID, err)
			}
		}
	}
	return n, nil
}

// --- the decision ----------------------------------------------------------

// decide makes the policy-made shares of one object for one peer what the
// peer's live policies say, from current state, under the (peer, object)
// lock (ADR 0111 section 14, lock order 3), in a savepoint: a slot a
// concurrent manual grant took, or a live row an expiry retirement closed
// meanwhile, rolls back only this object, whose own change queues it
// again. With reissueBefore, a live policy-made share carrying a byte grant
// that was made before it is re-issued even when its attributes are
// unchanged: the peer's capabilities now tell those grants differently
// (ADR 0111 section 12).
func (pg *page) decide(ctx context.Context, peerID uuid.UUID, kind federation.ShareObjectKind, objectID uuid.UUID, cause string, reissueBefore *time.Time) error {
	if err := shares.LockPolicyObject(ctx, pg.tx, peerID, kind, objectID); err != nil {
		return err
	}
	sp, err := pg.tx.Begin(ctx)
	if err != nil {
		return err
	}
	defer sp.Rollback(ctx)
	changed, err := pg.decideIn(ctx, sp, peerID, kind, objectID, cause, reissueBefore)
	if err != nil {
		if shares.IsSlotTaken(err) || errors.Is(err, shares.ErrLiveRowChanged) {
			if pg.p.Logger != nil {
				pg.p.Logger.LogAttrs(ctx, slog.LevelInfo, "policy_work.object_changed_meanwhile")
			}
			return nil
		}
		return err
	}
	if err := sp.Commit(ctx); err != nil {
		return err
	}
	if changed {
		pg.touched[objectRef{kind, objectID}] = struct{}{}
	}
	return nil
}

func (pg *page) decideIn(ctx context.Context, tx pgx.Tx, peerID uuid.UUID, kind federation.ShareObjectKind, objectID uuid.UUID, cause string, reissueBefore *time.Time) (bool, error) {
	peer, ok, err := loadPeer(ctx, tx, peerID, "FOR SHARE")
	if err != nil {
		return false, err
	}
	if !ok || peer.Held() {
		return false, nil
	}
	pols, err := livePolicies(ctx, tx, peerID, "FOR SHARE")
	if err != nil {
		return false, err
	}
	eligible, team, err := objectEligibility(ctx, tx, kind, objectID)
	if err != nil {
		return false, err
	}

	// The covering policies, by grantor (their creator).
	covering := map[int64][]Policy{}
	if eligible && len(pols) > 0 {
		var candidates []Policy
		for _, pol := range pols {
			reason, err := pg.ev.suspendedReason(ctx, pol, peer)
			if err != nil {
				return false, err
			}
			if reason != "" {
				continue
			}
			if pol.Level == LevelTeam && (team == nil || pol.TeamID == nil || *team != *pol.TeamID) {
				continue
			}
			candidates = append(candidates, pol)
		}
		excluded, err := exclusionsOf(ctx, tx, candidates, kind, objectID)
		if err != nil {
			return false, err
		}
		for _, pol := range candidates {
			if _, ok := excluded[pol.ID]; ok {
				continue
			}
			covering[pol.CreatedBy] = append(covering[pol.CreatedBy], pol)
		}
	}

	// The unrevoked peer-wide rows of the object for this peer, by grantor
	// (one per grantor: the tuple's slot).
	live, err := slotRows(ctx, tx, kind, objectID, peerID)
	if err != nil {
		return false, err
	}
	grantors := map[int64]struct{}{}
	for g := range covering {
		grantors[g] = struct{}{}
	}
	for g, r := range live {
		if r.share.PolicyMade {
			grantors[g] = struct{}{}
		}
	}
	order := make([]int64, 0, len(grantors))
	for g := range grantors {
		order = append(order, g)
	}
	sort.Slice(order, func(i, j int) bool { return order[i] < order[j] })

	changed := false
	for _, g := range order {
		cov := covering[g]
		row, held := live[g]
		if held && !row.share.PolicyMade {
			// A manual share of this grantor holds the slot, live or
			// expired: the policy makes nothing, and never revokes, edits
			// or supersedes it (section 5). Its end queues the object.
			continue
		}
		ids := policyIDs(cov)
		meta := map[string]any{"policy_made": true, "cause": cause}
		if held && row.expired {
			// Retired as expired, never superseded (section 10); a new
			// grant follows when something still covers the object.
			ok, err := pg.p.Granter.RetireExpired(ctx, tx, row.share, peer.InstanceURL, map[string]any{
				"policy_made": true, "cause": cause, "retired_by": "policy_processor"})
			if err != nil {
				return false, err
			}
			if !ok {
				return false, shares.ErrLiveRowChanged
			}
			changed, held = true, false
		}
		if held {
			if len(cov) == 0 {
				ok, err := pg.p.Granter.Withdraw(ctx, tx, row.share, peer.InstanceURL, meta)
				if err != nil {
					return false, err
				}
				if !ok {
					return false, shares.ErrLiveRowChanged
				}
				changed = true
				continue
			}
			attrs := merge(cov, kind)
			retell := reissueBefore != nil && (row.share.AllowOriginal || row.share.AllowAccessCopies) &&
				row.share.GrantedAt.Valid && row.share.GrantedAt.Time.Before(*reissueBefore)
			if sameAttributes(row.share, attrs) && !retell {
				if err := relink(ctx, tx, row.share.ID, ids); err != nil {
					return false, err
				}
				continue
			}
			meta["cause"] = "reissue"
			meta["trigger"] = cause
			meta["policy_ids"] = uuidStrings(ids)
			next, err := pg.p.Granter.Reissue(ctx, tx, row.share, grantOf(g, kind, objectID, peer, attrs, meta))
			if err != nil {
				return false, err
			}
			if err := relink(ctx, tx, next.ID, ids); err != nil {
				return false, err
			}
			changed = true
			continue
		}
		if len(cov) == 0 {
			continue
		}
		meta["policy_ids"] = uuidStrings(ids)
		next, err := pg.p.Granter.Grant(ctx, tx, grantOf(g, kind, objectID, peer, merge(cov, kind), meta))
		if err != nil {
			return false, err
		}
		if err := relink(ctx, tx, next.ID, ids); err != nil {
			return false, err
		}
		changed = true
	}
	return changed, nil
}

func grantOf(grantor int64, kind federation.ShareObjectKind, objectID uuid.UUID, peer Peer, a attributes, meta map[string]any) shares.PolicyGrant {
	return shares.PolicyGrant{
		GrantorUserRef: grantor, ObjectKind: kind, ObjectID: objectID, PeerID: peer.ID, PeerURL: peer.InstanceURL,
		Scope: a.scope, ExpiresAt: a.expiresAt, AllowOriginal: a.allowOriginal, AllowAccessCopies: a.allowAccessCopies,
		Meta: meta,
	}
}

func policyIDs(ps []Policy) []uuid.UUID {
	out := make([]uuid.UUID, len(ps))
	for i, p := range ps {
		out[i] = p.ID
	}
	sort.Slice(out, func(i, j int) bool { return out[i].String() < out[j].String() })
	return out
}

func uuidStrings(ids []uuid.UUID) []string {
	out := make([]string, len(ids))
	for i, id := range ids {
		out[i] = id.String()
	}
	return out
}

// relink makes share's current link set exactly ids: each is linked (again),
// every other current link is closed.
func relink(ctx context.Context, tx pgx.Tx, share uuid.UUID, ids []uuid.UUID) error {
	if _, err := tx.Exec(ctx, `INSERT INTO federation_share_policy_links (share_id, policy_id)
		SELECT $1, unnest($2::uuid[])
		ON CONFLICT (share_id, policy_id) DO UPDATE SET unlinked_at = NULL, linked_at = now()
		 WHERE federation_share_policy_links.unlinked_at IS NOT NULL`, share, ids); err != nil {
		return fmt.Errorf("policies: link share %s: %w", share, err)
	}
	if _, err := tx.Exec(ctx, `UPDATE federation_share_policy_links SET unlinked_at = now()
		WHERE share_id = $1 AND unlinked_at IS NULL AND NOT (policy_id = ANY($2::uuid[]))`, share, ids); err != nil {
		return fmt.Errorf("policies: unlink share %s: %w", share, err)
	}
	return nil
}

// objectEligibility reads one object FOR SHARE and reports whether it is
// eligible for a policy at the library level (ADR 0111 sections 6 and 7),
// and its team. A missing object is not eligible.
//
// An asset: local (origin_server_id NULL), not deleted, public or team,
// and either with no workflow state (NULL: never given one, as every
// upload is born) or in a non-terminal state of its asset type's domain
// ('asset:' || asset_type); a terminal or other-domain state is never
// eligible (ADR 0111 section 6 and its amendment of 2026-12-25).
// A post: local, not deleted, public, in the post domain's published
// state, and of a public or team tier (visibility.PostSensitivity, the
// strictest of its attached assets, its cover and its cover thumbnail).
func objectEligibility(ctx context.Context, tx pgx.Tx, kind federation.ShareObjectKind, id uuid.UUID) (bool, *uuid.UUID, error) {
	var team *uuid.UUID
	var eligible bool
	var err error
	switch kind {
	case federation.ShareObjectKindAsset:
		err = tx.QueryRow(ctx, `SELECT a.team_id,
			       COALESCE(a.origin_server_id IS NULL AND a.deleted_at IS NULL AND a.sensitivity IN ('public', 'team')
			                AND (a.state_id IS NULL OR (ws.domain = 'asset:' || a.asset_type::text AND NOT ws.is_terminal)), FALSE)
			  FROM assets a LEFT JOIN workflow_states ws ON ws.id = a.state_id
			 WHERE a.id = $1
			   FOR SHARE OF a`, id).Scan(&team, &eligible)
	case federation.ShareObjectKindPost:
		err = tx.QueryRow(ctx, `SELECT p.team_id,
			       COALESCE(p.origin_server_id IS NULL AND p.deleted_at IS NULL AND p.visibility = 'public'
			                AND p.state_id = (SELECT id FROM workflow_states WHERE domain = $2 AND code = $3), FALSE)
			  FROM posts p WHERE p.id = $1
			   FOR SHARE`, id, visibility.PostWorkflowDomain, visibility.PostPublishedStateCode).Scan(&team, &eligible)
		if err == nil && eligible {
			tier, terr := visibility.PostSensitivity(ctx, tx, id)
			if terr != nil {
				return false, nil, fmt.Errorf("policies: tier of post %s: %w", id, terr)
			}
			eligible = shares.OriginalTierAllowed(tier)
		}
	default:
		return false, nil, nil
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil, nil
	}
	if err != nil {
		return false, nil, fmt.Errorf("policies: read %s %s: %w", kind, id, err)
	}
	return eligible, team, nil
}

// exclusionsOf is the set of policies among ps that exclude the object.
func exclusionsOf(ctx context.Context, tx pgx.Tx, ps []Policy, kind federation.ShareObjectKind, id uuid.UUID) (map[uuid.UUID]struct{}, error) {
	out := map[uuid.UUID]struct{}{}
	if len(ps) == 0 {
		return out, nil
	}
	ids := make([]uuid.UUID, len(ps))
	for i, p := range ps {
		ids[i] = p.ID
	}
	got, err := uuids(ctx, tx, `SELECT policy_id FROM federation_share_policy_exclusions
		WHERE object_kind = $1 AND object_id = $2 AND policy_id = ANY($3::uuid[])`, string(kind), id, ids)
	if err != nil {
		return nil, fmt.Errorf("policies: read the exclusions of %s %s: %w", kind, id, err)
	}
	for _, p := range got {
		out[p] = struct{}{}
	}
	return out, nil
}

type slotRow struct {
	share   *shares.Share
	expired bool
}

// slotRows locks and reads the unrevoked peer-wide rows of the object for
// the peer, one per grantor (federation_shares_active_uniq_idx), with
// whether each has expired by the database clock.
func slotRows(ctx context.Context, tx pgx.Tx, kind federation.ShareObjectKind, id, peer uuid.UUID) (map[int64]slotRow, error) {
	rows, err := tx.Query(ctx, `SELECT id, grantor_user_ref, scope, expires_at, notes, granted_activity_id, granted_at,
		       allow_original, allow_access_copies, policy_made,
		       (expires_at IS NOT NULL AND expires_at <= now())
		  FROM federation_shares
		 WHERE object_kind = $1 AND object_id = $2 AND peer_id = $3 AND target_user_url IS NULL AND revoked_at IS NULL
		 ORDER BY grantor_user_ref
		   FOR UPDATE`, string(kind), id, peer)
	if err != nil {
		return nil, fmt.Errorf("policies: read the shares of %s %s: %w", kind, id, err)
	}
	defer rows.Close()
	out := map[int64]slotRow{}
	for rows.Next() {
		s := &shares.Share{ObjectKind: kind, ObjectID: id, PeerID: peer}
		var scope string
		var expired bool
		if err := rows.Scan(&s.ID, &s.GrantorUserRef, &scope, &s.ExpiresAt, &s.Notes, &s.GrantedActivityID, &s.GrantedAt,
			&s.AllowOriginal, &s.AllowAccessCopies, &s.PolicyMade, &expired); err != nil {
			return nil, err
		}
		s.Scope = federation.ShareScope(scope)
		out[s.GrantorUserRef] = slotRow{share: s, expired: expired}
	}
	return out, rows.Err()
}
