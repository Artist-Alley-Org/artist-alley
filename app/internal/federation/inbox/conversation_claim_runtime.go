// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// The dispatch of stored secondary conversation claims (#1608, spec v1
// §16.8 Repeated id: a matching delivery adds one association with its own
// grant at dispatch; migration 00128; the profile is not advertised).
//
// RunOnce takes, after its primary batch, a bounded batch of due claims,
// oldest receipt first, and dispatches each on its own: its own envelope
// and its exact receipt, never the primary's verification record, status
// or wait. One exact (inbox_id, grant) is dispatched at a time across
// dispatchers: a non-blocking transaction-scoped advisory lock in its own
// namespace is held while the claim is read again, applied through the
// receiver (its own transaction, its own locks), and its outcome recorded
// (a conditional write of its own row); a claim another dispatcher holds is
// left for a later tick. No row lock is held across the receiver's
// transaction.
//
// A claim is applied only after it is checked again: the same identity,
// actor, type, exact audience and logical digest as its receipt and its
// stored activity, a recognized conversation kind, a verb this release
// applies, the peer's current negotiation and the activity's members. A
// plaintext claim is read as stored. A sealed claim (a named comment
// Create, 00129) is opened again with the canonical authenticated open for
// the account its own envelope names, and applies only when that account
// is the one its receipt names; its stored activity is compared through
// its logical identity, never through the first delivery's account,
// evidence or key. Anything unsupported or inconsistent is refused
// (rejected) and applies nothing. A transient failure counts an attempt
// and the claim stays pending until MaxAttempts; the receiver's
// idempotence makes an apply that was not recorded (a restart between the
// two) safe to repeat. A wait is the claim's own, bounded at 24 hours from
// its own receipt, and refused when that bound passes unresolved.
//
// Claims are stored at receipt by intake (conversation_claim_intake.go,
// StoreSecondaryClaim) and dispatched here.

package inbox

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation"
)

// claimLockSpace and claimLockKey name the advisory lock of one claim's
// dispatch, apart from every other advisory lock (keyed by text and seed).
const (
	claimLockSpace = 1608
	claimLockKey   = "federation inbox conversation claim "
)

// claimToDispatch is a claim read again under its lock: its current state,
// and what its receipt and its stored activity say about it.
type claimToDispatch struct {
	PendingConversationClaim
	actor, activityType string
	receiptDigest       string
	primarySealed       bool
	// receiptRecipient is the account a sealed claim was opened for at
	// receipt (nil: a plaintext claim); primaryIdentity is the stored
	// activity's logical digest when it is a sealed comment (00129).
	receiptRecipient *int64
	primaryIdentity  *string
	// primaryIdentityKind is that identity's kind (00129, 00130).
	primaryIdentityKind *string
}

// runConversationClaims dispatches at most a batch of due claims, one at a
// time, and tallies them as RunOnce tallies its rows.
func (d *Dispatcher) runConversationClaims(ctx context.Context) (processed, rejected, failed int) {
	claims, err := d.ListDueConversationClaims(ctx, int(d.cfg.BatchSize))
	if err != nil {
		if d.logger != nil {
			d.logger.LogAttrs(ctx, slog.LevelWarn, "inbox.dispatcher.claims.list.error", slog.String("err", err.Error()))
		}
		return 0, 0, 0
	}
	for _, c := range claims {
		switch d.dispatchClaim(ctx, c) {
		case OutcomeProcessed:
			processed++
		case OutcomeRejected:
			rejected++
		case OutcomeFailed:
			failed++
		}
	}
	return processed, rejected, failed
}

// dispatchClaim dispatches one listed claim under its advisory lock.
// OutcomeDeferred is also a claim another dispatcher holds, or one that is
// no longer pending and due when read again.
func (d *Dispatcher) dispatchClaim(ctx context.Context, listed PendingConversationClaim) DispatchOutcome {
	beginner, ok := d.pool.db.(interface {
		Begin(ctx context.Context) (pgx.Tx, error)
	})
	if !ok {
		return OutcomeFailed
	}
	tx, err := beginner.Begin(ctx)
	if err != nil {
		d.logClaim(ctx, listed, "lock", err.Error())
		return OutcomeFailed
	}
	// Ending the transaction releases the lock; nothing is written in it.
	defer func() { _ = tx.Rollback(ctx) }()
	var held bool
	if err := tx.QueryRow(ctx, `SELECT pg_try_advisory_xact_lock(hashtextextended($1, $2))`,
		claimLockKey+listed.InboxID.String()+" "+listed.Grant, claimLockSpace).Scan(&held); err != nil {
		d.logClaim(ctx, listed, "lock", err.Error())
		return OutcomeFailed
	}
	if !held {
		return OutcomeDeferred
	}
	c, due, err := readClaimToDispatch(ctx, tx, listed.InboxID, listed.Grant)
	if err != nil {
		d.logClaim(ctx, listed, "read", err.Error())
		return OutcomeFailed
	}
	if !due {
		return OutcomeDeferred
	}
	return d.decideClaim(ctx, c)
}

// readClaimToDispatch reads the claim again, with its exact receipt and its
// stored activity; due is false when it is gone, settled or not due now.
func readClaimToDispatch(ctx context.Context, tx pgx.Tx, inboxID uuid.UUID, grant string) (claimToDispatch, bool, error) {
	var c claimToDispatch
	var pending, due bool
	err := tx.QueryRow(ctx, `SELECT c.inbox_id, c.grant_activity_uri, i.peer_id, i.activity_uri, c.envelope_json,
		        c.received_at, c.dispatch_attempts, c.wait_reason, c.waiting_for, c.updated_at,
		        i.actor_uri, i.activity_type, r.logical_digest,
		        i.was_encrypted OR i.envelope_json ? 'encryption' OR i.envelope_json ? 'encrypted'
		          OR EXISTS (SELECT 1 FROM federation_inbox_sealed_post_evidence e WHERE e.inbox_id = i.id)
		          OR d.inbox_id IS NOT NULL,
		        r.recipient_user_ref, d.logical_digest, d.kind,
		        c.status = 'pending',
		        c.wait_reason IS NULL OR c.wait_not_before <= now() OR c.wait_expires_at <= now()
		 FROM federation_inbox_conversation_claims c
		 JOIN federation_inbox_conversation_receipts r ON r.inbox_id = c.inbox_id AND r.grant_activity_uri = c.grant_activity_uri
		 JOIN federation_inbox i ON i.id = c.inbox_id
		 LEFT JOIN federation_inbox_conversation_identities d ON d.inbox_id = i.id
		 WHERE c.inbox_id = $1 AND c.grant_activity_uri = $2`, inboxID, grant).
		Scan(&c.InboxID, &c.Grant, &c.PeerID, &c.ActivityURI, &c.Envelope, &c.ReceivedAt, &c.Attempts,
			&c.WaitReason, &c.WaitingFor, &c.Version, &c.actor, &c.activityType, &c.receiptDigest, &c.primarySealed,
			&c.receiptRecipient, &c.primaryIdentity, &c.primaryIdentityKind, &pending, &due)
	if errors.Is(err, pgx.ErrNoRows) {
		return claimToDispatch{}, false, nil
	}
	if err != nil {
		return claimToDispatch{}, false, err
	}
	return c, pending && due, nil
}

// decideClaim checks claim c again, applies it through the receiver and
// records its own outcome.
func (d *Dispatcher) decideClaim(ctx context.Context, c claimToDispatch) DispatchOutcome {
	reject := func(reason federation.InboxStatus, msg string) DispatchOutcome {
		return d.settleClaim(ctx, c, ClaimRejected, reason, msg)
	}
	env, err := federation.Unmarshal(c.Envelope)
	if err != nil {
		return reject(federation.InboxStatusConversationInvalid, "the stored claim cannot be read")
	}
	if c.receiptRecipient != nil {
		// A sealed claim: opened again for the account its own envelope
		// names, which must be the one its receipt names.
		if env.Encryption == nil {
			return reject(federation.InboxStatusConversationInvalid, "a sealed claim's receipt names an account but its envelope is not sealed")
		}
		opened, fail := sealedOpener{recipientUserRef: d.recipientUserRef, senderEncKey: d.senderEncKey,
			rawPool: d.rawPool, localBaseURL: d.localBaseURL}.open(ctx, env)
		switch {
		case fail != nil && (fail.logErr != nil || (fail.recipientErr != nil && !errors.Is(fail.recipientErr, pgx.ErrNoRows))):
			return d.claimAttemptFailed(ctx, c, "open sealed claim: "+fail.lastErr)
		case fail != nil && fail.invalidMember:
			return reject(federation.InboxStatusInvalidMember, fail.lastErr)
		case fail != nil:
			return reject(federation.InboxStatusDecryptFailed, "sealed claim: "+fail.reason)
		case opened.recipientRef != *c.receiptRecipient:
			return reject(federation.InboxStatusConversationInvalid, "the sealed claim opens for another account than its receipt names")
		}
		env.Extra, env.Encryption = opened.extra, nil
		if env.Extra == nil {
			env.Extra = map[string]json.RawMessage{}
		}
	}
	r := conversationReceiptFor(env, nil)
	switch {
	case env.Encrypted != nil || env.Encryption != nil || r == nil:
		return reject(federation.InboxStatusConversationInvalid, "a stored claim is a conversation activity, plaintext or opened for its receipt's account")
	case c.primarySealed && (c.primaryIdentity == nil || *c.primaryIdentity != c.receiptDigest || !namedSealedActivity(env) ||
		c.primaryIdentityKind == nil || *c.primaryIdentityKind != identityKindFor(env.Type)):
		// A sealed stored activity is claimed only as a comment Create, edit
		// or retraction, or a Like or its Undo, through its logical identity
		// of that same kind (00129, 00130, 00131).
		return reject(federation.InboxStatusConversationInvalid, "a sealed stored activity is claimed only through its logical identity")
	case c.receiptRecipient != nil && !namedSealedActivity(env):
		return reject(federation.InboxStatusConversationInvalid, "a sealed claim is a comment Create, edit or retraction, or a Like or its Undo")
	case env.ID != c.ActivityURI || env.Actor != c.actor || string(env.Type) != c.activityType ||
		r.grant != c.Grant || r.digest != c.receiptDigest:
		return reject(federation.InboxStatusConversationInvalid, "the stored claim disagrees with its receipt or its stored activity")
	}
	if _, ok := d.registry[normalizeVerb(env.Type)]; !ok {
		return reject(federation.InboxStatusUnsupportedActivity, UnsupportedActivityMessage(string(env.Type)))
	}
	peer, err := d.lookupPeer(ctx, c.PeerID)
	if err != nil {
		return d.claimAttemptFailed(ctx, c, "peer lookup: "+err.Error())
	}
	if !federation.ConversationInEffect(func(t string) bool { return slices.Contains(peer.Capabilities, t) }) {
		return reject(federation.InboxStatusProfileNotNegotiated, "conversation-1 is not negotiated")
	}
	applies := func(t federation.ActivityType) bool {
		_, ok := d.registry[normalizeVerb(t)]
		return ok && profileAllows(t, peer.Capabilities)
	}
	if err := federation.ValidateMembers(env, MemberContext(peer.Capabilities, applies, d.localOrigin(ctx))); err != nil {
		status, _ := MemberReason(err)
		return reject(status, "the stored claim's members are not valid for this receiver")
	}
	// #73: the inbound policy for the claim's peer, as for a primary row,
	// before its receiver applies it.
	if status := inboundPolicyRefusal(peer, env); status != "" {
		return reject(status, policyMessage(status))
	}
	// The receiver's encryption policy gate reads a local object a row
	// names; a conversation activity names none (it is stored with no
	// object reference), so there is nothing for it to check here.
	if d.conversation == nil {
		return reject(federation.InboxStatusUnsupportedActivity, "conversation-1 receiver not wired")
	}
	apply := d.conversation.ApplyComment
	switch {
	case federation.IsConversationCommentFollowUp(env):
		apply = d.conversation.ApplyCommentFollowUp
	case federation.IsConversationLike(env):
		apply = d.conversation.ApplyLike
	case federation.IsConversationLikeUndo(env):
		apply = d.conversation.ApplyLikeUndo
	}
	dec, err := apply(ctx, c.PeerID, env)
	if err != nil {
		return d.claimAttemptFailed(ctx, c, "conversation-1 receiver: "+err.Error())
	}
	switch {
	case dec.Applied:
		out := d.settleClaim(ctx, c, ClaimProcessed, "", "")
		if out == OutcomeProcessed {
			// What waits for this comment under exactly this peer and
			// grant: stored claims and stored activities, nothing else.
			switch env.Type {
			case federation.ActivityCreate:
				d.wakeClaimDependents(ctx, c, env.ID)
			case federation.ActivityDelete:
				d.wakeClaimDependents(ctx, c, env.Object)
			}
		}
		return out
	case dec.Refused != "":
		return reject(dec.Refused, "conversation-1: "+dec.Message)
	}
	// The claim's own wait, bounded from its own receipt.
	expires := c.ReceivedAt.Add(ConversationWaitBound)
	now := time.Now()
	if !now.Before(expires) {
		return reject(federation.InboxStatusConversationInvalid,
			fmt.Sprintf("conversation-1: %s for %s did not arrive within %s of receipt", dec.Wait, dec.WaitingFor, ConversationWaitBound))
	}
	backoff := now.Sub(c.ReceivedAt) / 2
	if backoff < time.Minute {
		backoff = time.Minute
	}
	if backoff > time.Hour {
		backoff = time.Hour
	}
	out, err := d.RecordConversationClaimWait(ctx, c.PendingConversationClaim, dec.Wait, dec.WaitingFor, now.Add(backoff))
	if err != nil {
		d.logClaim(ctx, c.PendingConversationClaim, "wait", err.Error())
		return OutcomeFailed
	}
	_ = out // a claim changed or settled meanwhile keeps that state
	return OutcomeDeferred
}

// settleClaim records c's outcome and maps it to the RunOnce tally; a claim
// changed or settled meanwhile keeps that state (deferred here).
func (d *Dispatcher) settleClaim(ctx context.Context, c claimToDispatch, status ClaimStatus, reason federation.InboxStatus, msg string) DispatchOutcome {
	out, err := d.SettleConversationClaim(ctx, c.PendingConversationClaim, status, reason, msg)
	if err != nil {
		d.logClaim(ctx, c.PendingConversationClaim, "settle", err.Error())
		return OutcomeFailed
	}
	if out != ClaimWritten {
		return OutcomeDeferred
	}
	switch status {
	case ClaimProcessed:
		return OutcomeProcessed
	case ClaimRejected:
		return OutcomeRejected
	}
	return OutcomeFailed
}

// claimAttemptFailed counts a transient failure: c stays pending until its
// attempts reach MaxAttempts, then fails.
func (d *Dispatcher) claimAttemptFailed(ctx context.Context, c claimToDispatch, msg string) DispatchOutcome {
	if c.Attempts+1 >= d.cfg.MaxAttempts {
		d.settleClaim(ctx, c, ClaimFailed, "", msg)
		return OutcomeFailed
	}
	if _, err := d.recordConversationClaimAttempt(ctx, c.PendingConversationClaim, msg); err != nil {
		d.logClaim(ctx, c.PendingConversationClaim, "attempt", err.Error())
	}
	return OutcomeFailed
}

// wakeClaimDependents wakes what waits for dependency under exactly the
// claim's peer and grant, in both stores: the stored claims and the stored
// activities. A wait of that peer under another grant, also for the same
// dependency, is not touched (it keeps its time).
func (d *Dispatcher) wakeClaimDependents(ctx context.Context, c claimToDispatch, dependency string) {
	d.wakeClaimsWaitingFor(ctx, c.PeerID, c.Grant, dependency)
	d.wakeWaitingUnderGrant(ctx, c.PeerID, c.Grant, dependency)
}

// logClaim logs a claim's dispatch problem by its key, never its payload.
func (d *Dispatcher) logClaim(ctx context.Context, c PendingConversationClaim, step, msg string) {
	if d.logger == nil {
		return
	}
	d.logger.LogAttrs(ctx, slog.LevelWarn, "inbox.dispatcher.claim.error",
		slog.String("step", step), slog.String("inbox_id", c.InboxID.String()),
		slog.String("grant", c.Grant), slog.String("err", msg))
}

// namedSealedActivity reports whether env is a comment Create, edit or
// retraction, or a Like or its Undo, of conversation-1: the activities a
// named sealed delivery or claim may be (00129, 00130, 00131).
func namedSealedActivity(env *federation.Envelope) bool {
	return federation.IsConversationCreate(env) || federation.IsConversationCommentFollowUp(env) ||
		federation.IsConversationLike(env) || federation.IsConversationLikeUndo(env)
}
