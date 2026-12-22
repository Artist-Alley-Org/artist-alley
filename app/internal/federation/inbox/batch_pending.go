// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// The pending bound at PostInboxBatch (#1608, spec v1 §16.8 Answers at
// receipt; conversation_pending.go; the profile is not advertised).
//
// For a peer with conversation-1 in effect, a batch is stored as a whole,
// in two stages:
//
//  1. Every envelope is prepared (prepareBatchEnvelope) with no storage
//     lock held: the stored-id answer from what is committed, the parse
//     and structural checks, the actor signature with its key resolution
//     and pending key list, stage 10a's member validation and a sealed post
//     record's open. Every network lookup happens here. A transient
//     failure stops preparing at that envelope: the envelopes prepared
//     before it go through stage 2, and the batch is answered 503 (or 429
//     when they are over the bound).
//  2. One READ COMMITTED transaction takes the peer's admission lock first
//     (lockPeerAdmission, the order PostInbox's bounded writes use too),
//     then stores each prepared envelope in order (storeBatchEnvelope) in
//     its own savepoint, so a later envelope's admission sees an aa:Share
//     an earlier one stored, and a duplicate id or a failed write never
//     aborts the transaction. Each new dependent receipt or claim checks
//     the pending bound after it is written (checkPendingBound), counting
//     what this batch stored before it.
//
// When any new dependent delivery is over the bound, the transaction rolls
// back and the whole batch is answered 429 with Retry-After: nothing of it
// remains (no row, receipt, evidence, claim or worker wake, also of an
// ordinary or bootstrap envelope stored before it in the batch), and no
// result is sent, so no rolled-back envelope is reported accepted. Replays
// write nothing and never meet the bound. A technical failure rolls back
// only the envelope being stored, commits the ones stored before it and
// answers 503, as before (#1569): the sender's retry answers those from
// their stored rows. Worker wakes are sent at commit only.
//
// A peer without conversation-1 sends no dependent work and keeps the
// earlier path (each envelope stored on its own), unchanged. A peer with
// it is never stored on that path: a store that cannot open the bounded
// transaction answers its batch 503, retried.

package inbox

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strconv"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation"
)

// boundsBatch reports whether a batch from peer is held to the pending
// bound as a whole: conversation-1 in effect for it. Such a batch is never
// stored on the per-envelope path; a store that cannot open its
// transaction answers it 503 (postBoundedBatch).
func (h *Handler) boundsBatch(peer PeerInfo) bool {
	return federation.ConversationInEffect(func(t string) bool { return slices.Contains(peer.Capabilities, t) })
}

// postBoundedBatch answers a bounded batch (the file comment).
//
// A transient failure while preparing an envelope (an actor key or a
// sealed open that cannot be had right now) stops preparing there: the
// envelopes prepared before it are stored as a bounded whole as usual,
// then the batch is answered 503, so the sender's retry answers them from
// their stored rows (#1569), unless storing them is over the bound, which
// is the whole-batch 429 with nothing stored.
func (h *Handler) postBoundedBatch(ctx context.Context, w http.ResponseWriter, peer PeerInfo, keyID string, envelopes []json.RawMessage) {
	if _, ok := h.pool.db.(txBeginner); !ok {
		h.logErr(ctx, "inbox_batch.storage.error", errors.New("inbox: the store cannot open a bounded batch's transaction"))
		writeBatchError(w, http.StatusServiceUnavailable, "temporarily unable to store an envelope; retry the batch")
		return
	}
	preps := make([]batchPrep, 0, len(envelopes))
	var prepareErr error
	for _, raw := range envelopes {
		p, err := h.prepareBatchEnvelope(ctx, peer, keyID, raw)
		if err != nil {
			prepareErr = err
			break
		}
		preps = append(preps, p)
	}
	results, err := h.storeBoundedBatch(ctx, peer, keyID, preps)
	if err == nil && prepareErr != nil {
		err = prepareErr // the prefix is stored; the batch is retried
	}
	switch {
	case errors.Is(err, ErrPendingBound):
		retry := int(PendingBoundRetryAfter.Seconds())
		logRefusal(ctx, h.logger, endpointInboxBatch, opsPendingBound, http.StatusTooManyRequests,
			slog.String("peer_id", peer.ID.String()), slog.Int("retry_after_seconds", retry))
		w.Header().Set("Retry-After", strconv.Itoa(retry))
		writeBatchError(w, http.StatusTooManyRequests,
			fmt.Sprintf("too many conversation deliveries from this peer are pending; retry the batch after %ds", retry))
	case err != nil:
		h.logErr(ctx, "inbox_batch.storage.error", err)
		writeBatchError(w, http.StatusServiceUnavailable, "temporarily unable to store an envelope; retry the batch")
	default:
		writeBatchOK(w, batchResponse{Results: results})
	}
}

// storeBoundedBatch stores the prepared envelopes in one transaction under
// the peer's admission lock, each in its own savepoint, and returns their
// results in order. ErrPendingBound means nothing was stored; another
// error means the envelopes before the failing one were committed and it
// was not.
func (h *Handler) storeBoundedBatch(ctx context.Context, peer PeerInfo, keyID string, preps []batchPrep) ([]batchResult, error) {
	tx, err := h.pool.db.(txBeginner).Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("begin batch: %w", err)
	}
	done := false
	defer func() {
		if !done {
			_ = tx.Rollback(ctx)
		}
	}()
	if err := readCommitted(ctx, tx); err != nil {
		return nil, err
	}
	if err := lockPeerAdmission(ctx, tx, peer.ID); err != nil {
		return nil, err
	}
	reserve := withPendingReservation(ctx, h.conversationPendingBound())
	results := make([]batchResult, 0, len(preps))
	for _, p := range preps {
		if p.done {
			results = append(results, p.result)
			continue
		}
		sp, err := tx.Begin(ctx)
		if err != nil {
			return nil, fmt.Errorf("batch savepoint: %w", err)
		}
		res, err := h.withTx(sp).storeBatchEnvelope(reserve, peer, keyID, p)
		if errors.Is(err, ErrPendingBound) {
			return nil, ErrPendingBound // the whole batch rolls back
		}
		if err != nil {
			// This envelope only: the ones before it stay stored, and
			// the sender's retry answers them from their rows (#1569).
			if rerr := sp.Rollback(ctx); rerr != nil {
				return nil, fmt.Errorf("%w (and its rollback: %v)", err, rerr)
			}
			if cerr := tx.Commit(ctx); cerr != nil {
				return nil, fmt.Errorf("%w (and the commit of the envelopes before it: %v)", err, cerr)
			}
			done = true
			return nil, err
		}
		if err := sp.Commit(ctx); err != nil {
			return nil, fmt.Errorf("batch savepoint release: %w", err)
		}
		results = append(results, res)
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit batch: %w", err)
	}
	done = true
	return results, nil
}
