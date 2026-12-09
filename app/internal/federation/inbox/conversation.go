// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// conversation-1 receiver, first slice (#1608, spec v1 §16.8, ADR 0108;
// the profile is not advertised).
//
// At receipt (PostInbox and PostInboxBatch alike), a comment Create
// carrying aa:audience is admitted only when that aa:audience names an
// aa:Share this receiver stored from the same peer for the same post,
// and, if that grant is already applied, it is live, unexpired,
// peer-wide and at comment scope or above (audience_refused otherwise,
// terminal). A repeated id of a stored activity of this profile (a
// bootstrap aa:Share or a conversation Create) is not answered from its
// stored row: the delivery is verified in full, and its logical digest
// and its audience must equal the stored ones (conversation_invalid or
// audience_refused otherwise). A match is answered as a replay and
// changes nothing.
//
// At dispatch, the bootstrap aa:Share's aa:post is stored against the
// grant it established once that grant is applied and live, and a
// conversation Create is applied by the ConversationReceiver. A Create
// whose exact in-profile dependency is not applied yet waits durably
// (federation_conversation_waits): its inbox row stays pending without
// counting an attempt, is looked at again after a backoff, as soon as
// that dependency arrives or its grant is revoked or superseded, and at
// the latest when its grant expires; it is refused once 24 hours have
// passed since receipt.

package inbox

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/federation"
)

// ConversationWaitBound is how long a conversation activity may wait for
// its dependency, from receipt (§16.8 Dispatch).
const ConversationWaitBound = 24 * time.Hour

// ConversationDecision is what the receiver decided for one conversation
// Create.
type ConversationDecision struct {
	// Applied: stored against its exact grant and received post.
	Applied bool
	// Wait is awaiting_grant, awaiting_post or awaiting_parent when the
	// exact in-profile dependency WaitingFor (an activity id of the same
	// peer) is not applied yet.
	Wait       string
	WaitingFor string
	// Refused is the terminal reason, with Message.
	Refused federation.InboxStatus
	Message string
}

// ConversationReceiver applies conversation-1 activities. Production
// wires receivedposts.Service.
type ConversationReceiver interface {
	// StoreSnapshot binds a bootstrap aa:Share's aa:post to the grant
	// that aa:Share established, when that grant is applied and live.
	// Repeating it changes nothing.
	StoreSnapshot(ctx context.Context, peerID uuid.UUID, env *federation.Envelope) error
	// ApplyComment decides and, when it can, applies a conversation
	// Create in the order §16.8 gives, in one transaction that holds the
	// peer, the grant and the received post.
	ApplyComment(ctx context.Context, peerID uuid.UUID, env *federation.Envelope) (ConversationDecision, error)
	// ApplyCommentFollowUp decides and, when it can, applies an edit (an
	// Update) or a retraction (a Delete) of a conversation comment to that
	// comment's exact grant association only.
	ApplyCommentFollowUp(ctx context.Context, peerID uuid.UUID, env *federation.Envelope) (ConversationDecision, error)
}

// SetConversationReceiver wires the conversation-1 receiver (#1608). Nil
// refuses every conversation Create at dispatch.
func (d *Dispatcher) SetConversationReceiver(r ConversationReceiver) { d.conversation = r }

// wakeWaiting brings forward every wait of this peer that waits for
// dependency, or that was delivered under it as a grant, and asks the
// dispatch loop for another pass. Each pass decides again from current
// state; a woken wait that still cannot apply waits on.
func (d *Dispatcher) wakeWaiting(ctx context.Context, peerID uuid.UUID, dependency string) {
	tag, err := d.pool.db.Exec(ctx, `UPDATE federation_conversation_waits SET not_before = now()
		 WHERE peer_id = $1 AND (waiting_for = $2 OR grant_activity_uri = $2) AND not_before > now()`, peerID, dependency)
	if err != nil || tag.RowsAffected() == 0 {
		return
	}
	select {
	case d.wake <- struct{}{}:
	default:
	}
}

func convReject(s federation.InboxStatus, code int, msg string) *rejection {
	return &rejection{status: s, httpStatus: code, message: msg}
}

// storedConversation reports whether the stored row for activityURI is an
// activity of this profile, whose repeat is verified in full instead of
// being answered from the row (§16.8 Repeated id). An error is a lookup
// failure the caller answers as unavailable.
func (h *Handler) storedConversation(ctx context.Context, activityURI string) (bool, error) {
	var conv bool
	err := h.pool.db.QueryRow(ctx, `SELECT (activity_type IN ('Create', 'Update', 'Delete') AND envelope_json ? 'aa:audience')
		    OR (activity_type = 'aa:Share' AND envelope_json ? 'aa:post')
		 FROM federation_inbox WHERE activity_uri = $1`, activityURI).Scan(&conv)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	return conv, err
}

// admitConversation is the §16.8 admission at receipt for a conversation
// Create, and for an edit or a retraction of a conversation comment. It
// returns nil to admit, or the terminal rejection.
//
// A Create's object is its post, which must be the post of the aa:Share
// aa:audience names. An edit's or a retraction's object is the comment's
// Create, so only the admitted aa:Share is checked here; the comment it
// names is bound at dispatch. An edit adds content and needs the named
// grant live, peer-wide and at comment scope like a Create. A retraction
// needs none of that while the grant is live or not yet applied; under a
// grant that is no longer live it is admitted only for the exact comment
// this receiver accepted, from the same actor, under that very grant
// (§16.8 Retraction).
func (h *Handler) admitConversation(ctx context.Context, peerID uuid.UUID, env *federation.Envelope) *rejection {
	refuse := func(msg string) *rejection {
		return convReject(federation.InboxStatusAudienceRefused, http.StatusUnprocessableEntity, msg)
	}
	followUp := federation.IsConversationCommentFollowUp(env)
	retraction := followUp && env.Type == federation.ActivityDelete
	audience := federation.ConversationAudience(env)
	var shareObject string
	err := h.pool.db.QueryRow(ctx, `SELECT COALESCE(envelope_json->>'object', '') FROM federation_inbox
		 WHERE peer_id = $1 AND activity_uri = $2 AND activity_type = 'aa:Share' AND status <> 'rejected'`,
		peerID, audience).Scan(&shareObject)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && !followUp && shareObject != env.Object) {
		return refuse("aa:audience names no admitted aa:Share of this peer for this post")
	}
	if err != nil {
		return convReject(federation.InboxStatusError, http.StatusServiceUnavailable, "admission lookup failed")
	}
	var state, scope, objectURI string
	var target *string
	var expires *time.Time
	err = h.pool.db.QueryRow(ctx, `SELECT state, scope, target_user_uri, expires_at, object_uri
		 FROM federation_inbound_grants WHERE peer_id = $1 AND grant_activity_uri = $2`,
		peerID, audience).Scan(&state, &scope, &target, &expires, &objectURI)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil // admitted, not yet applied: dispatch waits for it
	}
	if err != nil {
		return convReject(federation.InboxStatusError, http.StatusServiceUnavailable, "admission lookup failed")
	}
	live := state == "live" && (expires == nil || expires.After(time.Now()))
	if retraction {
		if live {
			return nil
		}
		var accepted bool
		if err := h.pool.db.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM federation_received_post_comments
			 WHERE peer_id = $1 AND activity_uri = $2 AND actor_uri = $3 AND grant_activity_uri = $4)`,
			peerID, env.Object, env.Actor, audience).Scan(&accepted); err != nil {
			return convReject(federation.InboxStatusError, http.StatusServiceUnavailable, "admission lookup failed")
		}
		if !accepted {
			return refuse("a retraction under a grant that is no longer live must name a comment this receiver accepted from the same actor under that grant")
		}
		return nil
	}
	if !live {
		return refuse("the grant aa:audience names is not live")
	}
	if target != nil || (!followUp && objectURI != env.Object) || !federation.ShareScope(scope).Covers(federation.ShareScopeComment) {
		return refuse("the grant aa:audience names does not cover a comment on this post")
	}
	return nil
}

// conversationReplay compares a fully verified repeat of a stored
// activity of this profile with the stored delivery (§16.8 Repeated id).
// It returns nil when the logical digests and the audiences match
// (answered as a replay, nothing changes), or the rejection: terminal for
// a conflict, unavailable for a read failure.
func (h *Handler) conversationReplay(ctx context.Context, peerID uuid.UUID, env *federation.Envelope) *rejection {
	var stored []byte
	var storedPeer uuid.UUID
	if err := h.pool.db.QueryRow(ctx, `SELECT envelope_json, peer_id FROM federation_inbox WHERE activity_uri = $1`,
		env.ID).Scan(&stored, &storedPeer); err != nil {
		return convReject(federation.InboxStatusError, http.StatusServiceUnavailable, "stored delivery lookup failed")
	}
	invalid := func(msg string) *rejection {
		return convReject(federation.InboxStatusConversationInvalid, http.StatusBadRequest, msg)
	}
	if storedPeer != peerID {
		return invalid("the activity id was delivered by another peer")
	}
	senv, err := federation.Unmarshal(stored)
	if err != nil {
		return invalid("the stored delivery cannot be read")
	}
	if federation.IsConversationActivity(senv) != federation.IsConversationActivity(env) {
		return invalid("a repeated activity id changes whether it belongs to the profile")
	}
	want, err1 := federation.ConversationLogicalDigest(senv)
	got, err2 := federation.ConversationLogicalDigest(env)
	if err1 != nil || err2 != nil || want != got {
		return invalid("a repeated activity id carries different logical content")
	}
	if federation.ConversationAudience(senv) != federation.ConversationAudience(env) {
		// A second audience for one activity is a named-grant case,
		// outside this slice.
		return convReject(federation.InboxStatusAudienceRefused, http.StatusUnprocessableEntity,
			"a second aa:audience for one activity is not supported yet")
	}
	return nil
}

// conversationComment dispatches a conversation Create, or an edit or a
// retraction of a conversation comment, to the receiver and records its
// wait, if any. Only a plaintext delivery is in this slice.
func (d *Dispatcher) conversationComment(ctx context.Context, env *federation.Envelope, peerID uuid.UUID, row FederationInbox) (DispatchOutcome, federation.InboxStatus, uuid.UUID, error) {
	clearWait := func() {
		_, _ = d.pool.db.Exec(ctx, `DELETE FROM federation_conversation_waits WHERE inbox_id = $1`, row.ID)
	}
	if d.conversation == nil {
		return OutcomeRejected, federation.InboxStatusUnsupportedActivity, uuid.UUID{},
			errors.New("conversation-1 receiver not wired")
	}
	if row.WasEncrypted {
		clearWait()
		return OutcomeRejected, federation.InboxStatusConversationInvalid, uuid.UUID{},
			fmt.Errorf("%w: an encrypted conversation delivery is not supported yet", federation.ErrConversationInvalid)
	}
	apply := d.conversation.ApplyComment
	if federation.IsConversationCommentFollowUp(env) {
		apply = d.conversation.ApplyCommentFollowUp
	}
	dec, err := apply(ctx, peerID, env)
	if err != nil {
		return OutcomeFailed, "", uuid.UUID{}, err
	}
	switch {
	case dec.Applied:
		clearWait()
		switch env.Type {
		case federation.ActivityCreate:
			// A reply or an edit may be waiting for this comment.
			d.wakeWaiting(ctx, peerID, env.ID)
		case federation.ActivityDelete:
			// An edit waiting for the deleted comment is dropped now.
			d.wakeWaiting(ctx, peerID, env.Object)
		}
		return OutcomeProcessed, "", uuid.UUID{}, nil
	case dec.Refused != "":
		clearWait()
		return OutcomeRejected, dec.Refused, uuid.UUID{}, fmt.Errorf("conversation-1: %s", dec.Message)
	}
	// A wait for an exact in-profile dependency, bounded from receipt.
	received := time.Now()
	if row.ReceivedAt.Valid {
		received = row.ReceivedAt.Time
	}
	expires := received.Add(ConversationWaitBound)
	now := time.Now()
	if !now.Before(expires) {
		clearWait()
		return OutcomeRejected, federation.InboxStatusConversationInvalid, uuid.UUID{},
			fmt.Errorf("conversation-1: %s for %s did not arrive within %s of receipt", dec.Wait, dec.WaitingFor, ConversationWaitBound)
	}
	backoff := now.Sub(received) / 2
	if backoff < time.Minute {
		backoff = time.Minute
	}
	if backoff > time.Hour {
		backoff = time.Hour
	}
	next := now.Add(backoff)
	if next.After(expires) {
		next = expires
	}
	if _, err := d.pool.db.Exec(ctx, `INSERT INTO federation_conversation_waits
		 (inbox_id, peer_id, reason, waiting_for, grant_activity_uri, not_before, expires_at)
		 VALUES ($1, $2, $3, $4, $5,
		         -- looked at again no later than the grant's own expiry,
		         -- which ends the wait at once (LEAST ignores a NULL)
		         LEAST($6::timestamptz, (SELECT expires_at FROM federation_inbound_grants
		                                  WHERE peer_id = $2 AND grant_activity_uri = $5)), $7)
		 ON CONFLICT (inbox_id) DO UPDATE SET reason = EXCLUDED.reason, waiting_for = EXCLUDED.waiting_for,
		   grant_activity_uri = EXCLUDED.grant_activity_uri, not_before = EXCLUDED.not_before`,
		row.ID, peerID, dec.Wait, dec.WaitingFor, federation.ConversationAudience(env), next, expires); err != nil {
		return OutcomeFailed, "", uuid.UUID{}, fmt.Errorf("record conversation wait: %w", err)
	}
	return OutcomeDeferred, "", uuid.UUID{},
		fmt.Errorf("%s: %s, looked at again by %s, refused after %s", dec.Wait, dec.WaitingFor,
			next.UTC().Format(time.RFC3339), expires.UTC().Format(time.RFC3339))
}
