// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// The receiver's pending bound on dependent conversation work (#1608, spec
// v1 §16.8 Answers at receipt, ADR 0108; the profile is not advertised).
//
// A conversation-1 activity stored at receipt may wait, durably, for what
// it depends on (federation_conversation_waits, a claim's own wait), up to
// 24 hours. So that one peer cannot fill the receiver with such work, a new
// dependent delivery from a peer is stored only while that peer has fewer
// than the bound of dependent deliveries pending. Pending, for one peer:
//
//   - its stored inbox rows still pending that are conversation activities
//     other than a bootstrap aa:Share: a plaintext Create, Update, Delete,
//     Like or Undo carrying aa:audience (also a row stored before 00125,
//     which has no receipt), and a sealed post record admitted at receipt
//     as a revision or a retraction (its evidence);
//   - its secondary claims still pending (00128).
//
// Each counts once, as the one inbox row or the one claim a receipt
// wrote, and until the dispatcher settles it. Ordinary v1 work, a bootstrap
// aa:Share (which may unblock pending work, so it is admitted whatever the
// count), settled rows and claims, and replays (which write nothing) never
// count and are never refused by the bound.
//
// The database is the only authority. A bounded writer takes the peer's
// admission lock (a transaction-scoped advisory lock) before its first
// inbox write, then writes, then counts in the same READ COMMITTED
// transaction: the count sees every bounded writer of that peer that
// committed before it, and a delivery over the bound rolls its
// transaction back, so it leaves no row, receipt, evidence, claim or
// worker wake. The lock is taken after all authentication, key lookups
// and sealed opens (no network lookup runs under it), by writers only; the
// dispatcher never takes it.
//
// PostInbox reserves in each new dependent delivery's own transaction;
// PostInboxBatch, for a peer with conversation-1 in effect, stores the
// whole batch in one transaction under the same lock and answers 429 for
// the whole batch, storing none of it, when any new dependent delivery in
// it is over the bound (batch_pending.go). Both take the peer's lock
// before their first inbox write.

package inbox

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation"
)

// DefaultConversationPendingBound is the number of dependent conversation
// deliveries one peer may have pending: ten full batches (MaxBatchSize).
const DefaultConversationPendingBound = 10 * MaxBatchSize

// PendingBoundRetryAfter is the Retry-After a delivery refused by the bound
// is answered with: long enough for the dispatcher to settle some work.
const PendingBoundRetryAfter = 60 * time.Second

// ErrPendingBound: the peer's pending dependent conversation deliveries are
// at the bound, so this new one was not stored (nothing it wrote remains).
// Answered 429 with Retry-After; the sender retries.
var ErrPendingBound = errors.New("inbox: the peer's pending conversation deliveries are at the bound")

type pendingReservationKey struct{}

// withPendingReservation marks ctx as an ingress whose new dependent
// receipts and claims reserve a pending slot under bound.
func withPendingReservation(ctx context.Context, bound int) context.Context {
	return context.WithValue(ctx, pendingReservationKey{}, bound)
}

// pendingReservation is the bound ctx reserves under, ok false when it
// reserves nothing.
func pendingReservation(ctx context.Context) (bound int, ok bool) {
	bound, ok = ctx.Value(pendingReservationKey{}).(int)
	return bound, ok
}

// SetConversationPendingBound overrides the pending bound (tests); n < 1
// restores DefaultConversationPendingBound.
func (h *Handler) SetConversationPendingBound(n int) { h.pendingBound = n }

func (h *Handler) conversationPendingBound() int {
	if h.pendingBound < 1 {
		return DefaultConversationPendingBound
	}
	return h.pendingBound
}

// lockPeerAdmission takes, inside tx, the peer's admission writer lock: a
// transaction-scoped advisory lock every bounded writer of that peer takes
// before its first inbox write or primary-row lock (both ingress paths, in
// that one order), so bounded writers of one peer are serialized and none
// waits for a lock another holds while that one waits for it. The
// dispatcher never takes it. Taking it again in the same transaction (a
// bounded batch's savepoints) is a no-op.
func lockPeerAdmission(ctx context.Context, tx pgx.Tx, peerID uuid.UUID) error {
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('federation conversation pending ' || $1::text, 1608))`, peerID); err != nil {
		return fmt.Errorf("peer admission lock: %w", err)
	}
	return nil
}

// checkPendingBound runs inside the transaction that holds the peer's
// admission lock (lockPeerAdmission) and has just written a new dependent
// receipt or claim of peerID, when ctx reserves: it counts that peer's
// pending dependent deliveries, this one and any written before it in the
// same transaction included, and returns ErrPendingBound (so the caller
// rolls back) when they are more than the bound. The transaction is READ
// COMMITTED (inWriteTx), so the count sees every bounded writer that
// committed before the lock was granted. It stops at bound+1.
func checkPendingBound(ctx context.Context, tx pgx.Tx, peerID uuid.UUID) error {
	bound, ok := pendingReservation(ctx)
	if !ok {
		return nil
	}
	var n int
	if err := tx.QueryRow(ctx, `SELECT
		    (SELECT count(*) FROM (SELECT 1 FROM federation_inbox i
		       WHERE i.peer_id = $1 AND i.status = 'pending'
		         AND ((i.activity_type IN ('Create', 'Update', 'Delete', 'Like', 'Undo') AND i.envelope_json ? 'aa:audience')
		              OR EXISTS (SELECT 1 FROM federation_inbox_sealed_post_evidence e WHERE e.inbox_id = i.id AND e.kind <> 'share'))
		       LIMIT $2) p)
		  + (SELECT count(*) FROM (SELECT 1 FROM federation_inbox_conversation_claims c
		       JOIN federation_inbox i ON i.id = c.inbox_id
		       WHERE c.status = 'pending' AND i.peer_id = $1
		       LIMIT $2) s)`, peerID, bound+1).Scan(&n); err != nil {
		return fmt.Errorf("pending bound count: %w", err)
	}
	if n > bound {
		return ErrPendingBound
	}
	return nil
}

// inWriteTx runs fn in a write transaction of h's store: a savepoint when
// h is bound to an open transaction (a bounded batch, so a failed write,
// a duplicate id included, never aborts that transaction), else a new
// transaction at READ COMMITTED whatever the database's default.
func (h *Handler) inWriteTx(ctx context.Context, fn func(pgx.Tx) error) error {
	switch db := h.pool.db.(type) {
	case pgx.Tx:
		return pgx.BeginFunc(ctx, db, fn)
	case txBeginner:
		return pgx.BeginFunc(ctx, db, func(tx pgx.Tx) error {
			if err := readCommitted(ctx, tx); err != nil {
				return err
			}
			return fn(tx)
		})
	}
	return errors.New("inbox: the store cannot open a transaction")
}

// txBeginner is a store that opens transactions (the pool, or a test's
// wrapper of it).
type txBeginner interface {
	Begin(ctx context.Context) (pgx.Tx, error)
}

// readCommitted sets a transaction just begun to READ COMMITTED, whatever
// the database's default; it must be the transaction's first statement.
func readCommitted(ctx context.Context, tx pgx.Tx) error {
	if _, err := tx.Exec(ctx, `SET TRANSACTION ISOLATION LEVEL READ COMMITTED`); err != nil {
		return fmt.Errorf("read committed: %w", err)
	}
	return nil
}

// boundTx reports whether h is bound to an open transaction.
func (h *Handler) boundTx() bool {
	_, ok := h.pool.db.(pgx.Tx)
	return ok
}

// withTx is h with every store read and write in tx (a bounded batch).
func (h *Handler) withTx(tx pgx.Tx) *Handler {
	c := *h
	c.pool = h.pool.WithTx(tx)
	return &c
}

// dependentReceipt reports whether a new inbox row is dependent
// conversation work: a plaintext conversation activity other than a
// bootstrap aa:Share (its receipt, or for a revision or a retraction of the
// post its aa:audience), or a sealed post record other than a share.
func dependentReceipt(activityType string, envelope []byte, sealed *sealedPostReceipt, plain *conversationReceipt) bool {
	switch {
	case plain != nil:
		return true
	case sealed != nil:
		return sealed.evidence.kind != evidenceShare
	}
	switch activityType {
	case "Create", "Update", "Delete", "Like", "Undo":
		return hasAudience(envelope)
	}
	return false
}

// hasAudience reports whether a stored envelope carries aa:audience at its
// top level.
func hasAudience(envelope []byte) bool {
	var m map[string]json.RawMessage
	if json.Unmarshal(envelope, &m) != nil {
		return false
	}
	_, ok := m[federation.MemberAudience]
	return ok
}

// pendingBoundReached answers a new dependent delivery the pending bound
// refused on the singleton endpoint: 429 with Retry-After, the §12.1
// reason error, logged under its own operational reason. Nothing of it was
// stored, so the sender's retry is a first delivery again.
func (h *Handler) pendingBoundReached(w http.ResponseWriter, r *http.Request, peerID uuid.UUID, activityURI string) {
	retry := int(PendingBoundRetryAfter.Seconds())
	w.Header().Set("Retry-After", strconv.Itoa(retry))
	writeRejection(w, r, h.logger, rejection{status: federation.InboxStatusError, httpStatus: http.StatusTooManyRequests,
		message: fmt.Sprintf("too many conversation deliveries from this peer are pending; retry after %ds", retry),
		ops:     opsPendingBound,
		logAttrs: []slog.Attr{slog.String("peer_id", peerID.String()), slog.String("activity_uri", activityURI),
			slog.Int("retry_after_seconds", retry)}})
}
