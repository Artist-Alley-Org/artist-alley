// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// The state of a stored secondary conversation claim (#1608, spec v1 §16.8;
// migration 00128; the profile is not advertised): the operations the
// dispatcher's claim step will use, on the claim's own row only, keyed by
// (inbox_id, grant_activity_uri). Its peer and activity id are its
// primary's (the inbox row); the primary's status and wait are never read
// or written here.
//
// Each write is conditional on the state the caller read: the claim still
// pending and its updated_at (the row's version) unchanged. Every write
// moves that version forward, so a writer holding an older read changes
// nothing and learns why: the claim was settled meanwhile (its outcome is
// kept), changed (woken, or waited again), or is gone. Nothing calls these
// yet.

package inbox

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation"
)

// PendingConversationClaim is one pending secondary claim the dispatcher
// may take now, as read: its key, its primary's peer and activity id, its
// own verified envelope, receipt time, attempts and wait, and Version, the
// row's updated_at, which every write below is conditional on.
type PendingConversationClaim struct {
	InboxID     uuid.UUID
	Grant       string
	PeerID      uuid.UUID
	ActivityURI string
	Envelope    []byte
	ReceivedAt  time.Time
	Attempts    int32
	WaitReason  *string
	WaitingFor  *string
	Version     time.Time
}

// ClaimWriteOutcome is what a conditional write of a claim's state did.
type ClaimWriteOutcome int

const (
	// ClaimWritten: the claim was pending at the version read, and the
	// write applied.
	ClaimWritten ClaimWriteOutcome = iota + 1
	// ClaimAlreadySettled: the claim was settled meanwhile; that outcome
	// is kept and nothing was written.
	ClaimAlreadySettled
	// ClaimChanged: the claim is still pending but changed since it was
	// read (woken, or its wait recorded again); nothing was written.
	ClaimChanged
	// ClaimGone: the claim no longer exists (its receipt or primary went).
	ClaimGone
)

// ClaimStatus is a settled claim's outcome, in the inbox row's vocabulary.
type ClaimStatus string

const (
	ClaimProcessed ClaimStatus = "processed"
	ClaimRejected  ClaimStatus = "rejected"
	ClaimFailed    ClaimStatus = "failed"
)

// claimWaitReasons are the waits a conversation activity may hold (§16.8,
// the table's check).
var claimWaitReasons = []string{"awaiting_grant", "awaiting_post", "awaiting_parent", "awaiting_original"}

// nextVersion is the updated_at every write sets: strictly after the one
// it replaces, so the version moves even within one clock tick.
const nextVersion = `GREATEST(clock_timestamp(), c.updated_at + interval '1 microsecond')`

// ListDueConversationClaims returns at most limit pending claims the
// dispatcher may take now, oldest receipt first (then by key): those with
// no wait, a wait due by its not-before time, or a wait past its bound.
func (d *Dispatcher) ListDueConversationClaims(ctx context.Context, limit int) ([]PendingConversationClaim, error) {
	rows, err := d.pool.db.Query(ctx, `SELECT c.inbox_id, c.grant_activity_uri, i.peer_id, i.activity_uri, c.envelope_json,
		        c.received_at, c.dispatch_attempts, c.wait_reason, c.waiting_for, c.updated_at
		 FROM federation_inbox_conversation_claims c JOIN federation_inbox i ON i.id = c.inbox_id
		 WHERE c.status = 'pending'
		   AND (c.wait_reason IS NULL OR c.wait_not_before <= now() OR c.wait_expires_at <= now())
		 ORDER BY c.received_at, c.inbox_id, c.grant_activity_uri
		 LIMIT $1`, limit)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (PendingConversationClaim, error) {
		var c PendingConversationClaim
		err := r.Scan(&c.InboxID, &c.Grant, &c.PeerID, &c.ActivityURI, &c.Envelope,
			&c.ReceivedAt, &c.Attempts, &c.WaitReason, &c.WaitingFor, &c.Version)
		return c, err
	})
}

// RecordConversationClaimWait records claim c's own wait for an exact
// dependency: reason (one of the four), waitingFor, looked at again at
// notBefore, but no later than its bound (24 hours from the claim's own
// receipt, ConversationWaitBound) nor than its grant's expiry.
func (d *Dispatcher) RecordConversationClaimWait(ctx context.Context, c PendingConversationClaim, reason, waitingFor string, notBefore time.Time) (ClaimWriteOutcome, error) {
	if !slices.Contains(claimWaitReasons, reason) || waitingFor == "" {
		return 0, fmt.Errorf("inbox: not a conversation wait: %q for %q", reason, waitingFor)
	}
	return d.writeClaim(ctx, c, `UPDATE federation_inbox_conversation_claims c
		 SET wait_reason = $4, waiting_for = $5,
		     wait_expires_at = c.received_at + make_interval(secs => $7),
		     wait_not_before = LEAST($6::timestamptz, c.received_at + make_interval(secs => $7),
		       (SELECT g.expires_at FROM federation_inbound_grants g JOIN federation_inbox i ON i.peer_id = g.peer_id
		         WHERE i.id = c.inbox_id AND g.grant_activity_uri = c.grant_activity_uri)),
		     updated_at = `+nextVersion+`
		 WHERE c.inbox_id = $1 AND c.grant_activity_uri = $2 AND c.status = 'pending' AND c.updated_at = $3`,
		reason, waitingFor, notBefore, ConversationWaitBound.Seconds())
}

// SettleConversationClaim records claim c's outcome: processed, rejected
// with its reason, or failed, with this attempt counted and errMsg kept,
// clearing its wait in the same statement. Only a pending claim at the
// version read is settled; a settled one keeps its outcome.
func (d *Dispatcher) SettleConversationClaim(ctx context.Context, c PendingConversationClaim, status ClaimStatus, reason federation.InboxStatus, errMsg string) (ClaimWriteOutcome, error) {
	var rejectReason *string
	switch status {
	case ClaimRejected:
		if reason == "" {
			return 0, errors.New("inbox: a rejected claim needs its reason")
		}
		r := string(reason)
		rejectReason = &r
	case ClaimProcessed, ClaimFailed:
		if reason != "" {
			return 0, fmt.Errorf("inbox: a %s claim has no reject reason", status)
		}
	default:
		return 0, fmt.Errorf("inbox: not a settled claim status: %q", status)
	}
	return d.writeClaim(ctx, c, `UPDATE federation_inbox_conversation_claims c
		 SET status = $4, reject_reason = $5, last_error = $6,
		     processed_at = CASE WHEN $4 = 'processed' THEN now() END,
		     dispatch_attempts = c.dispatch_attempts + 1, last_attempt_at = now(),
		     wait_reason = NULL, waiting_for = NULL, wait_not_before = NULL, wait_expires_at = NULL,
		     updated_at = `+nextVersion+`
		 WHERE c.inbox_id = $1 AND c.grant_activity_uri = $2 AND c.status = 'pending' AND c.updated_at = $3`,
		string(status), rejectReason, errMsg)
}

// writeClaim runs one conditional write of c ($1 to $3: its key and the
// version read) and, when it changed nothing, says why.
func (d *Dispatcher) writeClaim(ctx context.Context, c PendingConversationClaim, sql string, args ...any) (ClaimWriteOutcome, error) {
	tag, err := d.pool.db.Exec(ctx, sql, append([]any{c.InboxID, c.Grant, c.Version}, args...)...)
	if err != nil {
		return 0, err
	}
	if tag.RowsAffected() == 1 {
		return ClaimWritten, nil
	}
	var status string
	err = d.pool.db.QueryRow(ctx, `SELECT status FROM federation_inbox_conversation_claims
		 WHERE inbox_id = $1 AND grant_activity_uri = $2`, c.InboxID, c.Grant).Scan(&status)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return ClaimGone, nil
	case err != nil:
		return 0, err
	case status != "pending":
		return ClaimAlreadySettled, nil
	}
	return ClaimChanged, nil
}

// WakeConversationClaims brings forward, to now, every pending claim wait
// of exactly this peer (its primary's) and this grant that waits for
// dependency and is neither due nor past its bound, and returns how many.
// Nothing of another peer or grant, and no primary wait, is touched.
func (d *Dispatcher) WakeConversationClaims(ctx context.Context, peerID uuid.UUID, grant, dependency string) (int64, error) {
	tag, err := d.pool.db.Exec(ctx, `UPDATE federation_inbox_conversation_claims c
		 SET wait_not_before = now(), updated_at = `+nextVersion+`
		 FROM federation_inbox i
		 WHERE i.id = c.inbox_id AND i.peer_id = $1 AND c.grant_activity_uri = $2
		   AND c.status = 'pending' AND c.waiting_for = $3
		   AND c.wait_not_before > now() AND c.wait_expires_at > now()`, peerID, grant, dependency)
	if err != nil {
		return 0, err
	}
	return tag.RowsAffected(), nil
}

// recordConversationClaimAttempt counts a transient failure of claim c's
// dispatch (an attempt, its time and errMsg), leaving it pending with its
// wait, so a later tick takes it again; conditional like every write.
func (d *Dispatcher) recordConversationClaimAttempt(ctx context.Context, c PendingConversationClaim, errMsg string) (ClaimWriteOutcome, error) {
	return d.writeClaim(ctx, c, `UPDATE federation_inbox_conversation_claims c
		 SET dispatch_attempts = c.dispatch_attempts + 1, last_attempt_at = now(), last_error = $4,
		     updated_at = `+nextVersion+`
		 WHERE c.inbox_id = $1 AND c.grant_activity_uri = $2 AND c.status = 'pending' AND c.updated_at = $3`, errMsg)
}

// wakeConversationClaimsUnderGrant brings forward every pending claim wait
// of exactly this peer and this grant, whatever it waits for, that is
// neither due nor past its bound: the grant was applied, its snapshot
// written, or it ended, so each of those claims is decided again. It is
// the claims' side of the primary wake's match on the grant.
func (d *Dispatcher) wakeConversationClaimsUnderGrant(ctx context.Context, peerID uuid.UUID, grant string) (int64, error) {
	tag, err := d.pool.db.Exec(ctx, `UPDATE federation_inbox_conversation_claims c
		 SET wait_not_before = now(), updated_at = `+nextVersion+`
		 FROM federation_inbox i
		 WHERE i.id = c.inbox_id AND i.peer_id = $1 AND c.grant_activity_uri = $2
		   AND c.status = 'pending' AND c.wait_reason IS NOT NULL
		   AND c.wait_not_before > now() AND c.wait_expires_at > now()`, peerID, grant)
	if err != nil {
		return 0, err
	}
	return tag.RowsAffected(), nil
}
