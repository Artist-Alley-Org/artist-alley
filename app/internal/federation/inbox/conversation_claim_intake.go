// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// Intake of a secondary conversation claim (#1608, spec v1 §16.8 Repeated
// id, ADR 0108 "Repeated deliveries of one activity"; migration 00128; the
// profile is not advertised).
//
// A delivery whose activity id is already stored reaches this only after
// its entry point's own stages: the HTTP request (or batch) authenticated
// as the peer, the envelope parsed and signed by an actor of that peer
// (verified under that actor's key), its members validated against the
// peer's negotiated profiles, and its own aa:audience admitted at receipt
// (receiptAdmission). Its insert then found the id stored.
//
// The repeated-id comparison decides it first, exactly as before
// (conversationReplay): another peer, other logical content, another
// recipient, an unreadable row or a failed read keep their answers, and a
// repeat under the stored first delivery's own grant is that delivery's
// replay. Only a repeat that matches in every respect but names another
// grant (repeatSecondGrant) is a second grant's claim. For a plaintext
// comment Create, its plaintext edit (Update) or retraction (Delete), a
// plaintext conversation Like and its plaintext Undo, all peer-wide, and
// for a comment Create sealed to the account its named grant is bound to
// (00129, admitted on that grant at receipt by sealed_post_receipt.go), the
// claim is stored by StoreSecondaryClaim, which checks the stored row
// again under its lock (the same peer, the same type, actor and logical
// digest, a grant other than the first delivery's, and a sealed stored row
// only through its logical identity) and writes that grant's receipt and
// claim, both or neither, or nothing for a claim already stored under that
// grant with the same recipient. Either is answered as a replay (200,
// batch "replayed"). Every other second audience, a revision or a
// retraction of the post among them, is refused as before.
//
// A second grant is admitted on its own eligibility, never on the first
// delivery's. An Undo's admission (admitLikeUndo) treats as a repeat only a
// delivery under exactly its grant, so a second grant's Undo meets every
// rule a first Undo does. A comment edit or retraction under a second grant
// additionally meets admitSecondaryFollowUp before its claim is stored,
// which the first delivery's admission does not ask: a peer-wide grant of
// a post, and for a retraction an applied one.
//
// A claim that cannot be stored now is a transient failure: no answer
// that the sender records as final (503; the whole batch for
// PostInboxBatch, whose earlier entries are answered from what they
// stored when it is retried). That includes a stored activity that
// vanished after the matching comparison and stored evidence that does not
// resolve consistently (ErrSecondaryClaimNoPrimary,
// ErrSecondaryClaimInconsistent): neither a receipt nor a claim is written,
// and neither is acknowledged. A stored activity that is not one this
// claim may be added to (ErrSecondaryClaimMismatch,
// ErrSecondaryClaimFirstGrant) keeps the comparison's refusal, never an
// acknowledgement.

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

// repeatedDelivery answers a delivery of a stored activity of this profile
// whose insert found its id taken, for PostInbox and PostInboxBatch alike:
// nil rejection and nil error for a replay (nothing new is stored, or a
// second grant's claim was stored or already was), the terminal or
// unavailable rejection the repeated-id comparison gives, or an error when
// a second grant's claim could not be stored or read now. raw is the
// envelope as received, keyID the request's HTTP signature key id and
// verified the actor key its envelope signature verified under.
func (h *Handler) repeatedDelivery(ctx context.Context, peerID uuid.UUID, keyID string, raw []byte, env *federation.Envelope,
	sealed *sealedPostReceipt, verified VerifiedActorKey) (*rejection, error) {
	repeat, recipient := repeatFor(env, sealed)
	rej := h.conversationReplay(ctx, peerID, repeat, recipient)
	if rej == nil || rej.repeat != repeatSecondGrant || !claimableAtIntake(env, sealed) {
		return rej, nil
	}
	// A comment edit or retraction meets admitSecondaryFollowUp on its
	// members: in clear as received, or, sealed to its named grant's account
	// (00130), its opened logical view.
	followUp, named := env, false
	if sealed != nil {
		followUp, named = sealed.logical, true
	}
	if federation.IsConversationCommentFollowUp(followUp) {
		if rej := h.admitSecondaryFollowUp(ctx, peerID, followUp, named); rej != nil {
			if rej.status == federation.InboxStatusError {
				return nil, errors.New(rej.message)
			}
			return rej, nil
		}
	}
	_, err := h.StoreSecondaryClaim(ctx, SecondaryClaim{PeerID: peerID, Envelope: raw, HTTPSigKey: keyID, Key: verified, sealed: sealed})
	switch {
	case err == nil:
		return nil, nil
	case errors.Is(err, ErrSecondaryClaimFirstGrant), errors.Is(err, ErrSecondaryClaimMismatch):
		// Under its lock the stored activity is not one this claim may be
		// added to (sealed by its stored flag, another type or actor, or the
		// first delivery's own grant): the comparison's refusal stands.
		return rej, nil
	}
	// A primary that vanished since the matching comparison, stored
	// evidence that does not resolve consistently, or a failed read or
	// write: nothing was stored, and nothing is acknowledged. The sender
	// retries.
	return nil, fmt.Errorf("store secondary claim: %w", err)
}

// claimableAtIntake reports whether a delivery's second grant can be
// stored as a claim in this slice: a plaintext comment Create, its edit or
// retraction, a plaintext conversation Like or its Undo, or a comment
// Create, edit or retraction, or a Like or its Undo, sealed to its named
// grant's account and admitted at receipt (00129, 00130, 00131).
func claimableAtIntake(env *federation.Envelope, sealed *sealedPostReceipt) bool {
	if sealed != nil {
		return namedConversationKind(sealed.evidence.kind) && !sealed.repeat && env.Encryption != nil
	}
	return env.Encryption == nil && env.Encrypted == nil &&
		(federation.IsConversationCreate(env) || federation.IsConversationCommentFollowUp(env) ||
			federation.IsConversationLike(env) || federation.IsConversationLikeUndo(env))
}

// admitSecondaryFollowUp is what a comment edit or retraction under a
// second grant must meet beyond its receipt admission (admitConversation),
// read in one statement: the grant its aa:audience names, once applied, is
// a peer-wide grant of a post (audience_refused otherwise; the shortcut a
// first retraction keeps under a live named or non-post grant is not a
// second grant's).
//
//   - An edit adds content: under an applied grant it must be live and at
//     comment scope or above (as admission already asks); under a grant not
//     applied yet, its aa:Share must be pending with a stored envelope that
//     is a peer-wide share of a post at comment scope or above, and the
//     edit then waits for the grant at dispatch.
//   - A retraction needs the grant applied: live at comment scope or
//     above (an early or ordinary retraction, as dispatch decides it), or,
//     no longer, the same actor's comment associated with exactly this
//     grant's own received post of its post (the retraction of a comment
//     accepted under it, after a downgrade or its end).
//
// The candidate post is the applied grant's object, or, while an edit
// waits for a pending aa:Share, that authenticated share's object. In the
// same statement, the comment the follow-up names, when this receiver
// already knows it, must agree with the follow-up and that post, as
// dispatch would decide (conversation_invalid otherwise, nothing stored):
//
//   - the logical comment (applied under some grant) must be of the same
//     actor, proven of the candidate post (the grant it was first applied
//     under is this peer's grant of that post, or one of its associations
//     is with a received post of that post), and hold no association with
//     this grant's received post under another grant;
//   - else its stored, not yet applied, plaintext Create must be a
//     conversation Create of the same actor on the candidate post.
//
// A comment this receiver does not know yet decides nothing here: an early
// retraction, or an edit waiting for its original, under this very grant.
//
// named is set for a follow-up sealed to its named grant's account (00130;
// env its opened logical view, its recipient already bound at receipt by
// sealedRecipientRefusal): the grant must then be bound to one user, and
// an edit may wait for that grant's pending aa:Share whatever its stored
// form. Its stored, not yet applied, sealed Create must be of the same
// actor; the rest is decided at dispatch through its identity.
func (h *Handler) admitSecondaryFollowUp(ctx context.Context, peerID uuid.UUID, env *federation.Envelope, named bool) *rejection {
	refuse := func(msg string) *rejection {
		return convReject(federation.InboxStatusAudienceRefused, http.StatusUnprocessableEntity, msg)
	}
	audience := federation.ConversationAudience(env)
	var (
		status                     string
		shareEnvelope              []byte
		applied, accepted          bool
		state, scope, kind, target *string
		expires                    *time.Time
		post                       *string
		rootActor                  *string
		rootOfPost, rootMismatch   bool
		storedActor, storedObject  *string
		storedConversation         *bool
		sealedActor                *string
	)
	err := h.pool.db.QueryRow(ctx, `SELECT s.status, s.envelope_json,
		    g.grant_activity_uri IS NOT NULL, g.state, g.scope, g.object_kind, g.target_user_uri, g.expires_at,
		    k.post,
		    EXISTS (SELECT 1 FROM federation_received_post_comments c
		             JOIN federation_received_comment_associations a ON a.comment_id = c.id AND a.grant_activity_uri = s.activity_uri
		             JOIN federation_received_posts rp ON rp.id = a.received_post_id AND rp.peer_id = c.peer_id
		                  AND rp.grant_activity_uri = a.grant_activity_uri AND rp.object_uri = k.post
		             WHERE c.peer_id = s.peer_id AND c.activity_uri = $3 AND c.actor_uri = $4),
		    -- the logical comment the follow-up names, if applied under some grant
		    oc.actor_uri,
		    oc.id IS NOT NULL AND (
		      EXISTS (SELECT 1 FROM federation_inbound_grants og
		               WHERE og.peer_id = s.peer_id AND og.grant_activity_uri = oc.grant_activity_uri
		                 AND og.object_kind = 'post' AND og.object_uri = k.post)
		      OR EXISTS (SELECT 1 FROM federation_received_comment_associations a
		               JOIN federation_received_posts rp ON rp.id = a.received_post_id AND rp.grant_activity_uri = a.grant_activity_uri
		               WHERE a.comment_id = oc.id AND rp.peer_id = s.peer_id AND rp.object_uri = k.post)),
		    EXISTS (SELECT 1 FROM federation_received_comment_associations a
		             JOIN federation_received_posts rp ON rp.id = a.received_post_id
		             WHERE a.comment_id = oc.id AND rp.peer_id = s.peer_id AND rp.grant_activity_uri = s.activity_uri
		               AND a.grant_activity_uri <> s.activity_uri),
		    -- else its stored plaintext Create, not applied yet
		    oi.actor_uri, oi.envelope_json->>'object', oi.envelope_json ? 'aa:audience',
		    -- or its stored named sealed Create (00129), not applied yet
		    (SELECT si.actor_uri FROM federation_inbox si
		       JOIN federation_inbox_conversation_identities sd ON sd.inbox_id = si.id AND sd.kind = 'comment'
		      WHERE si.peer_id = s.peer_id AND si.activity_uri = $3 AND si.activity_type = 'Create')
		 FROM federation_inbox s
		 LEFT JOIN federation_inbound_grants g ON g.peer_id = s.peer_id AND g.grant_activity_uri = s.activity_uri
		 CROSS JOIN LATERAL (SELECT CASE WHEN g.grant_activity_uri IS NOT NULL THEN g.object_uri
		                                ELSE s.envelope_json->>'object' END AS post) k
		 LEFT JOIN federation_received_post_comments oc ON oc.peer_id = s.peer_id AND oc.activity_uri = $3
		 LEFT JOIN federation_inbox oi ON oi.peer_id = s.peer_id AND oi.activity_uri = $3 AND oi.activity_type = 'Create'
		      AND NOT oi.was_encrypted AND NOT (oi.envelope_json ? 'encryption') AND NOT (oi.envelope_json ? 'encrypted')
		 WHERE s.peer_id = $1 AND s.activity_uri = $2 AND s.activity_type = 'aa:Share' AND s.status <> 'rejected'`,
		peerID, audience, env.Object, env.Actor).Scan(&status, &shareEnvelope, &applied, &state, &scope, &kind, &target, &expires,
		&post, &accepted, &rootActor, &rootOfPost, &rootMismatch, &storedActor, &storedObject, &storedConversation, &sealedActor)
	if errors.Is(err, pgx.ErrNoRows) {
		return refuse("aa:audience names no admitted aa:Share of this peer")
	}
	if err != nil {
		return convReject(federation.InboxStatusError, http.StatusServiceUnavailable, "admission lookup failed")
	}
	edit := env.Type == federation.ActivityUpdate
	switch {
	case named && !applied:
		if !edit || status != "pending" {
			return refuse("a second grant's follow-up of a comment needs an applied, or for an edit a pending, grant of a post")
		}
	case named:
		if kind == nil || *kind != string(federation.ShareObjectKindPost) || target == nil {
			return refuse("the grant aa:audience names is not a grant of a post bound to one user")
		}
	case !applied:
		if !edit || status != "pending" || !pendingLikeGrant(shareEnvelope) {
			return refuse("a second grant's follow-up of a comment needs an applied, or for an edit a pending, peer-wide grant of a post at comment scope")
		}
	case kind == nil || *kind != string(federation.ShareObjectKindPost) || target != nil:
		return refuse("the grant aa:audience names is not a peer-wide grant of a post")
	}
	// The comment it names, when known, against this follow-up and post.
	known := convReject(federation.InboxStatusConversationInvalid, http.StatusBadRequest,
		"the follow-up names a comment of another actor, grant or post")
	switch {
	case rootActor != nil:
		if *rootActor != env.Actor || !rootOfPost || rootMismatch {
			return known
		}
	case storedActor != nil:
		if *storedActor != env.Actor || storedConversation == nil || !*storedConversation ||
			storedObject == nil || post == nil || *storedObject != *post {
			return known
		}
	case named && sealedActor != nil:
		if *sealedActor != env.Actor {
			return known
		}
	}
	if !applied {
		return nil // an eligible edit waiting for its pending grant
	}
	open := state != nil && *state == "live" && (expires == nil || expires.After(time.Now())) &&
		scope != nil && federation.ShareScope(*scope).Covers(federation.ShareScopeComment)
	if open || (!edit && accepted) {
		return nil
	}
	if edit {
		return refuse("the grant aa:audience names does not cover a comment of this post")
	}
	return refuse("a retraction under a grant no longer open to comments must name a comment this receiver accepted from the same actor under that grant")
}

// claimUnavailable is the singleton endpoint's answer to a claim that could
// not be stored now: retried by the sender, never a receipt.
func (h *Handler) claimUnavailable(ctx context.Context, w http.ResponseWriter, err error) {
	h.logErr(ctx, "inbox.secondary_claim.store.error", err)
	w.Header().Set("Retry-After", "30")
	http.Error(w, "stored delivery temporarily unavailable", http.StatusServiceUnavailable)
}
