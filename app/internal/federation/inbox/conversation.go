// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// conversation-1 receiver, first slice (#1608, spec v1 §16.8, ADR 0108;
// the profile is not advertised).
//
// At receipt (PostInbox and PostInboxBatch alike), a comment Create, and
// a revision of the post (an Update carrying aa:post), carrying
// aa:audience is admitted only when that aa:audience names an aa:Share
// this receiver stored from the same peer for the same post, and, if that
// grant is already applied, it is live, unexpired, peer-wide and at
// comment scope or above for a Create, view scope or above for a
// revision (audience_refused otherwise, terminal). A retraction of the
// post (a Delete carrying aa:audience and no object_type) is admitted
// under the same aa:Share rule, and then only from the author the
// receiver recorded for that grant's received post, or, before that
// grant has one, under a pending aa:Share or a live, peer-wide grant at
// view scope or above (admitPostRetraction). A Like of the post
// carrying aa:audience is admitted like a Create (comment scope or above),
// and an Undo of such a Like by the same decision its dispatch makes
// (admitLikeUndo): under an applied peer-wide grant of a post, for the
// exact Like this receiver accepted from the same actor under that grant,
// whatever the grant's state now, or, with that Like not received, only
// under a live grant, or a pending peer-wide share of a post, at comment
// scope or above. A repeated id of a
// stored activity of this profile (a bootstrap aa:Share, a conversation
// Create, an edit or retraction of such a comment, a revision or a
// retraction of the post, a conversation Like or its Undo) is not
// answered from its stored row: the delivery is verified in full, and its
// logical digest and its audience must equal the stored ones
// (conversation_invalid or audience_refused otherwise). A match is
// answered as a replay and changes nothing. A plaintext comment Create or
// conversation Like that matches but names another admitted grant is that
// grant's claim, stored for it alone and answered as a replay
// (conversation_claim_intake.go).
//
// At dispatch, the bootstrap aa:Share's aa:post is stored against the
// grant it established once that grant is applied and live, and a
// conversation Create, a follow-up of such a comment, a revision and a
// retraction of the post, a conversation Like and its Undo are applied by
// the ConversationReceiver. A retraction and an Undo never wait. An activity whose exact
// in-profile dependency is not applied yet waits durably
// (federation_conversation_waits): its inbox row stays pending without
// counting an attempt, is looked at again after a backoff, as soon as
// that dependency arrives or its grant is revoked or superseded, and at
// the latest when its grant expires; it is refused once 24 hours have
// passed since receipt.

package inbox

import (
	"context"
	"encoding/json"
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
	// SnapshotWritten: a revision or a retraction of the post wrote its
	// grant's received post: established or revised it, or retracted it
	// (an older, equal or repeated revision, and a repeated retraction,
	// are Applied and write nothing). The waits under that grant are
	// looked at again.
	SnapshotWritten bool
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
	// ApplyPostRevision decides and, when it can, applies a revision of a
	// post (an Update carrying aa:post) to the received post of exactly
	// the grant its aa:audience names, in the signed (published, id)
	// order.
	ApplyPostRevision(ctx context.Context, peerID uuid.UUID, env *federation.Envelope) (ConversationDecision, error)
	// ApplyPostRetraction decides and, when it can, applies a retraction
	// of a post (a Delete carrying aa:audience) to the received post of
	// exactly the grant its aa:audience names, or records it as a
	// tombstone for that peer, grant, post and actor when that grant has
	// no received post yet. It never waits.
	ApplyPostRetraction(ctx context.Context, peerID uuid.UUID, env *federation.Envelope) (ConversationDecision, error)
	// ApplyLike decides and, when it can, stores a conversation Like (a
	// Like of the post carrying aa:audience) against the received post of
	// exactly the grant its aa:audience names, in the §16.8 order, waiting
	// only for that grant or its snapshot.
	ApplyLike(ctx context.Context, peerID uuid.UUID, env *federation.Envelope) (ConversationDecision, error)
	// ApplyLikeUndo decides and, when it can, applies an Undo of a
	// conversation Like to that Like's exact peer, actor and grant, or
	// records it as a tombstone for them when the Like has not arrived. It
	// never waits.
	ApplyLikeUndo(ctx context.Context, peerID uuid.UUID, env *federation.Envelope) (ConversationDecision, error)
}

// SetConversationReceiver wires the conversation-1 receiver (#1608). Nil
// refuses every conversation Create at dispatch.
func (d *Dispatcher) SetConversationReceiver(r ConversationReceiver) { d.conversation = r }

// wakeWaiting brings forward every wait of this peer that waits for
// dependency, or that was delivered under it as a grant, and asks the
// dispatch loop for another pass. Each pass decides again from current
// state; a woken wait that still cannot apply waits on. A stored secondary
// claim (#1608) is woken here only under exactly this peer and the grant
// dependency names (its grant applied, its snapshot written, or its end);
// a claim waiting for an activity is woken by that activity's apply under
// its own grant (WakeConversationClaims).
func (d *Dispatcher) wakeWaiting(ctx context.Context, peerID uuid.UUID, dependency string) {
	tag, err := d.pool.db.Exec(ctx, `UPDATE federation_conversation_waits SET not_before = now()
		 WHERE peer_id = $1 AND (waiting_for = $2 OR grant_activity_uri = $2) AND not_before > now()`, peerID, dependency)
	woken := err == nil && tag.RowsAffected() > 0
	if n, err := d.wakeConversationClaimsUnderGrant(ctx, peerID, dependency); err == nil && n > 0 {
		woken = true
	}
	if !woken {
		return
	}
	select {
	case d.wake <- struct{}{}:
	default:
	}
}

// wakeWaitingUnderGrant brings forward only the waits of this peer
// delivered under exactly grant that wait for exactly dependency, and asks
// the dispatch loop for another pass. A secondary claim's apply (#1608)
// wakes the stored activities that depend on it with this, never with the
// broader wakeWaiting, so a wait under another grant keeps its time.
func (d *Dispatcher) wakeWaitingUnderGrant(ctx context.Context, peerID uuid.UUID, grant, dependency string) {
	tag, err := d.pool.db.Exec(ctx, `UPDATE federation_conversation_waits SET not_before = now()
		 WHERE peer_id = $1 AND grant_activity_uri = $2 AND waiting_for = $3 AND not_before > now()`, peerID, grant, dependency)
	if err != nil || tag.RowsAffected() == 0 {
		return
	}
	d.signalWake()
}

// wakeClaimsWaitingFor brings forward the stored claims of this peer under
// exactly grant that wait for dependency, and asks the dispatch loop for
// another pass when any was.
func (d *Dispatcher) wakeClaimsWaitingFor(ctx context.Context, peerID uuid.UUID, grant, dependency string) {
	if n, err := d.WakeConversationClaims(ctx, peerID, grant, dependency); err == nil && n > 0 {
		d.signalWake()
	}
}

// signalWake asks the dispatch loop for another pass, never blocking.
func (d *Dispatcher) signalWake() {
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
	// A sealed row is an activity of this profile when its receipt
	// evidence says so (sealed_post_receipt.go): a revision, a retraction,
	// a comment, or a share that carried aa:post; a sealed comment also by
	// its logical identity (00129), which outlives that evidence.
	err := h.pool.db.QueryRow(ctx, `SELECT (i.activity_type IN ('Create', 'Update', 'Delete', 'Like', 'Undo') AND i.envelope_json ? 'aa:audience')
		    OR (i.activity_type = 'aa:Share' AND i.envelope_json ? 'aa:post')
		    OR EXISTS (SELECT 1 FROM federation_inbox_sealed_post_evidence e
		                WHERE e.inbox_id = i.id AND (e.kind <> 'share' OR e.share_has_snapshot))
		    OR EXISTS (SELECT 1 FROM federation_inbox_conversation_identities d WHERE d.inbox_id = i.id)
		 FROM federation_inbox i WHERE i.activity_uri = $1`, activityURI).Scan(&conv)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	return conv, err
}

// admitConversation is the §16.8 admission at receipt for a conversation
// Create, for an edit or a retraction of a conversation comment, for a
// revision or a retraction of the post, and for a conversation Like and
// its Undo. It returns nil to admit, or the terminal rejection.
//
// A Create's object, and a revision's, is its post, which must be the
// post of the aa:Share aa:audience names. A revision adds content and
// needs the named grant, once applied, live, peer-wide and at view scope
// or above, of that post, and is public only: its own snapshot always
// (revisionSnapshotRefusal), the record it would revise once the grant is
// applied (revisedRecordRefusal). An edit's or a retraction's object is the comment's
// Create, so only the admitted aa:Share is checked here; the comment it
// names is bound at dispatch. An edit adds content and needs the named
// grant live, peer-wide and at comment scope like a Create. A retraction
// needs none of that while the grant is live or not yet applied; under a
// grant that is no longer live it is admitted only for the exact comment
// this receiver accepted, from the same actor, under that very grant
// (§16.8 Retraction). A retraction of the post names its post like a
// revision; once its grant is applied it is decided by
// admitPostRetraction. A Like names its post like a Create and needs the
// same live, peer-wide grant at comment scope; an Undo of a Like names the
// Like's id and is decided by admitLikeUndo.
//
// sealed is true for a sealed post record or comment opened at receipt
// (#1608, sealed_post_receipt.go): a grant bound to one user is then
// admitted for a revision or a retraction of the post, for a comment
// Create at comment scope, and for an edit or a retraction of a comment
// (00130: an edit under a live grant at comment scope, a retraction as any
// retraction), and for a Like of the post under a live grant at comment
// scope or an Undo of it (00131, admitLikeUndo), its recipient checked
// against the account the envelope was opened for right after this
// (sealedRecipientRefusal). A comment Create, edit or retraction, a Like or
// an Undo in clear is never admitted under a grant bound to one user,
// applied or still pending.
func (h *Handler) admitConversation(ctx context.Context, peerID uuid.UUID, env *federation.Envelope, sealed bool) *rejection {
	refuse := func(msg string) *rejection {
		return convReject(federation.InboxStatusAudienceRefused, http.StatusUnprocessableEntity, msg)
	}
	likeUndo := federation.IsConversationLikeUndo(env)
	// followUp: the object is an activity (a comment's Create, or a Like),
	// not the post.
	commentFollowUp := federation.IsConversationCommentFollowUp(env)
	followUp := commentFollowUp || likeUndo
	retraction := followUp && env.Type != federation.ActivityUpdate
	revision := federation.IsConversationPostRevision(env)
	postRetraction := federation.IsConversationPostRetraction(env)
	need, activity := federation.ShareScopeComment, "a comment"
	switch {
	case revision:
		need, activity = federation.ShareScopeView, "a revision"
	case federation.IsConversationLike(env):
		activity = "a Like"
	}
	audience := federation.ConversationAudience(env)
	var shareObject string
	var shareEnvelope []byte
	var shareSealed bool
	var sealedAuthor *string
	// A sealed aa:Share keeps its object in clear; its snapshot author is
	// read from its receipt evidence (sealed_post_receipt.go).
	err := h.pool.db.QueryRow(ctx, `SELECT COALESCE(i.envelope_json->>'object', ''), i.envelope_json, i.envelope_json ? 'encryption',
		        e.snapshot_author_uri
		 FROM federation_inbox i
		 LEFT JOIN federation_inbox_sealed_post_evidence e ON e.inbox_id = i.id AND e.kind = 'share'
		 WHERE i.peer_id = $1 AND i.activity_uri = $2 AND i.activity_type = 'aa:Share' AND i.status <> 'rejected'`,
		peerID, audience).Scan(&shareObject, &shareEnvelope, &shareSealed, &sealedAuthor)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && !followUp && shareObject != env.Object) {
		return refuse("aa:audience names no admitted aa:Share of this peer for this post")
	}
	if err != nil {
		return convReject(federation.InboxStatusError, http.StatusServiceUnavailable, "admission lookup failed")
	}
	if likeUndo {
		return h.admitLikeUndo(ctx, peerID, env, audience, sealed)
	}
	// A revision's own snapshot must be public whether or not its grant is
	// applied yet: a pending grant's revision is stored and waits, so this
	// is decided before that answer.
	if revision {
		if rej := revisionSnapshotRefusal(env); rej != nil {
			return rej
		}
	}
	// A revision or a retraction of the post is signed by the post's known
	// author, whether or not its grant is applied yet (knownAuthorRefusal).
	if revision || postRetraction {
		if rej := h.knownAuthorRefusal(ctx, peerID, env, audience, shareEnvelope, shareSealed, sealedAuthor); rej != nil {
			return rej
		}
	}
	var state, scope, objectURI string
	var target *string
	var expires *time.Time
	err = h.pool.db.QueryRow(ctx, `SELECT state, scope, target_user_uri, expires_at, object_uri
		 FROM federation_inbound_grants WHERE peer_id = $1 AND grant_activity_uri = $2`,
		peerID, audience).Scan(&state, &scope, &target, &expires, &objectURI)
	comment := env.Type == federation.ActivityCreate
	like := federation.IsConversationLike(env)
	if errors.Is(err, pgx.ErrNoRows) {
		// Not applied yet: dispatch waits for it. A comment or a Like in
		// clear is not admitted under a pending aa:Share bound to one user
		// (#1608 00129, 00131): that grant takes only deliveries sealed to
		// its user.
		if (comment || commentFollowUp || like) && !sealed {
			target, known, terr := admittedShareTarget(ctx, h.pool.db, peerID, audience)
			if terr != nil {
				return convReject(federation.InboxStatusError, http.StatusServiceUnavailable, "admission lookup failed")
			}
			if known && target != "" {
				return refuse("a grant bound to one user takes only deliveries sealed to that user")
			}
		}
		return nil
	}
	if err != nil {
		return convReject(federation.InboxStatusError, http.StatusServiceUnavailable, "admission lookup failed")
	}
	live := state == "live" && (expires == nil || expires.After(time.Now()))
	// #1608: a grant bound to one user is admitted only for a sealed
	// revision or retraction of the post, or a sealed comment Create (at
	// comment scope, checked below), whose authenticated recipient must be
	// that user (sealedRecipientRefusal, after this); in clear, and for
	// every other activity, it stays outside this slice.
	named := target != nil && sealed && (revision || postRetraction || comment || commentFollowUp || like)
	// #1608 (00130): an edit or a retraction of a comment in clear is never
	// taken under a grant bound to one user, live or ended: that grant takes
	// only deliveries sealed to its user.
	if commentFollowUp && target != nil && !sealed {
		return refuse("a grant bound to one user takes only a comment sealed to that user")
	}
	if postRetraction {
		return h.admitPostRetraction(ctx, peerID, env, audience, live, (target != nil && !named) || objectURI != env.Object,
			federation.ShareScope(scope).Covers(federation.ShareScopeView))
	}
	if retraction {
		// Still open to new comments (live and, when peer-wide, at comment
		// scope or above): admitted as before; dispatch takes an early
		// retraction only under a live peer-wide comment grant.
		if live && (target != nil || federation.ShareScope(scope).Covers(federation.ShareScopeComment)) {
			return nil
		}
		// No longer open to new comments (ended, expired, superseded, or a
		// peer-wide grant downgraded below comment scope): only a comment
		// this receiver accepted from the same actor under exactly this
		// grant, by its association with this grant's own received post of
		// this peer, whatever grant the comment was first stored under. The
		// comment row's own first grant is never read as that association.
		var accepted bool
		if err := h.pool.db.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM federation_received_post_comments c
			 JOIN federation_received_comment_associations a ON a.comment_id = c.id AND a.grant_activity_uri = $4
			 JOIN federation_received_posts rp ON rp.id = a.received_post_id AND rp.peer_id = c.peer_id
			      AND rp.grant_activity_uri = a.grant_activity_uri AND rp.object_uri = $5
			 WHERE c.peer_id = $1 AND c.activity_uri = $2 AND c.actor_uri = $3)`,
			peerID, env.Object, env.Actor, audience, objectURI).Scan(&accepted); err != nil {
			return convReject(federation.InboxStatusError, http.StatusServiceUnavailable, "admission lookup failed")
		}
		if !accepted {
			return refuse("a retraction under a grant no longer open to comments must name a comment this receiver accepted from the same actor under that grant")
		}
		return nil
	}
	if !live {
		return refuse("the grant aa:audience names is not live")
	}
	if (target != nil && !named) || (!followUp && objectURI != env.Object) || !federation.ShareScope(scope).Covers(need) {
		return refuse("the grant aa:audience names does not cover " + activity + " of this post")
	}
	if revision {
		return h.revisedRecordRefusal(ctx, peerID, audience)
	}
	return nil
}

// knownAuthorRefusal binds a revision or a retraction of the post to the
// post's known author for the grant aa:audience names, at receipt: the
// author its received post records when it has one, otherwise the author
// named by the aa:post of that admitted bootstrap aa:Share (its stored
// envelope, read with federation.BootstrapSnapshotAuthor), also while that
// aa:Share is pending or its snapshot is not stored yet. A delivery signed
// by another actor is conversation_invalid, so it can neither displace nor
// retract the authentic author's snapshot. With no known author (a grant
// made before the profile, with no snapshot yet), the signer is not
// checked here; dispatch keys an early retraction to its signer.
//
// A sealed aa:Share's snapshot author is the one its receipt evidence
// recorded from the authenticated snapshot (sealedAuthor; nil when it
// carried none, or has no evidence: no known author, as for a share sent
// before the profile).
func (h *Handler) knownAuthorRefusal(ctx context.Context, peerID uuid.UUID, env *federation.Envelope, audience string, shareEnvelope []byte,
	shareSealed bool, sealedAuthor *string) *rejection {
	var known string
	err := h.pool.db.QueryRow(ctx, `SELECT author_actor_uri FROM federation_received_posts
		 WHERE peer_id = $1 AND grant_activity_uri = $2 AND object_uri = $3`, peerID, audience, env.Object).Scan(&known)
	if errors.Is(err, pgx.ErrNoRows) {
		switch {
		case shareSealed && sealedAuthor != nil:
			known = *sealedAuthor
		case !shareSealed:
			known = federation.BootstrapSnapshotAuthor(shareEnvelope, audience, env.Object)
		}
	} else if err != nil {
		return convReject(federation.InboxStatusError, http.StatusServiceUnavailable, "admission lookup failed")
	}
	if known != "" && known != env.Actor {
		return convReject(federation.InboxStatusConversationInvalid, http.StatusBadRequest,
			"a revision or a retraction of a post must be signed by the author of its grant's snapshot")
	}
	return nil
}

// admitPostRetraction is the §16.8 admission at receipt for a retraction
// of the post under an applied grant (the aa:Share, its object and the
// known author were checked by admitConversation; a grant not applied yet
// is admitted there, and dispatch records a tombstone only while that
// aa:Share is pending).
//
//   - A grant bound to one user is outside this public, peer-wide slice
//     (audience_refused), as is a grant of another object.
//   - When that grant has a received post of this post, the retraction is
//     admitted, whether the grant is live or has ended (§16.8 Retraction);
//     its signer is that record's author (knownAuthorRefusal).
//   - With no received post yet, it is admitted only under a live grant
//     at view scope or above, the only grant a later snapshot can arrive
//     under (dispatch records a tombstone keyed to this actor). Under a
//     grant that is no longer live it names nothing this receiver
//     accepted (audience_refused).
func (h *Handler) admitPostRetraction(ctx context.Context, peerID uuid.UUID, env *federation.Envelope, audience string,
	live, outsideSlice, coversView bool) *rejection {
	if outsideSlice {
		return convReject(federation.InboxStatusAudienceRefused, http.StatusUnprocessableEntity,
			"the grant aa:audience names is not a peer-wide grant of this post")
	}
	var stored bool
	if err := h.pool.db.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM federation_received_posts
		 WHERE peer_id = $1 AND grant_activity_uri = $2 AND object_uri = $3)`, peerID, audience, env.Object).Scan(&stored); err != nil {
		return convReject(federation.InboxStatusError, http.StatusServiceUnavailable, "admission lookup failed")
	}
	if stored || (live && coversView) {
		return nil
	}
	return convReject(federation.InboxStatusAudienceRefused, http.StatusUnprocessableEntity,
		"a retraction of a post under a grant that is not live must name a snapshot this receiver accepted under that grant")
}

// admitLikeUndo is the §16.8 admission at receipt for an Undo of a
// conversation Like (the aa:Share it names was found admitted by
// admitConversation). It decides what ApplyLikeUndo decides at dispatch,
// in the same order, so an Undo it stores is not refused at dispatch for a
// reason already known (dispatch decides again, under its locks).
//
// Everything it decides from is read in one statement, so in one snapshot:
// whether this Undo is a repeat, the exact admitted aa:Share (its status and
// stored envelope), the inbound grant that aa:Share established if it is
// applied, the Like the Undo names if this receiver stored it, that Like's
// association under exactly this grant (with this grant's own received
// post of its post), and whether that Like is proven to be of this grant's
// post (provenance, as dispatch reads it). A grant being applied
// concurrently is therefore seen either not yet applied (its aa:Share
// pending) or applied, never as neither.
//
//   - A repeat of an Undo this peer already delivered under exactly this
//     grant (its first delivery named it, or this grant's claim of it is
//     stored with its receipt) is left to the repeated-id comparison
//     (conversationReplay), whatever happened since. The same Undo under
//     another grant is decided below like a first delivery, so a second
//     grant is admitted only on its own eligibility (#1608).
//   - An applied grant must be a grant of a post: peer-wide for an Undo in
//     clear, bound to one user for an Undo sealed to that user (sealed,
//     00131; its recipient is checked by sealedRecipientRefusal), and
//     audience_refused otherwise. A grant not applied needs its aa:Share
//     still pending, with a stored envelope that is a share of a post,
//     peer-wide, at comment scope or above, and an Undo in clear
//     (audience_refused otherwise).
//   - When the Like it names was received, the Undo must be signed by that
//     Like's actor, and its grant applied (conversation_invalid otherwise,
//     also when the aa:Share it names is still pending). With the Like's
//     association under exactly this grant, it is then admitted whatever
//     the grant's state or scope now, so the original actor's Undo of the
//     Like accepted under a grant downgraded below comment, or ended, is
//     admitted, also when the Like was first stored under another grant.
//     Without it, it is this grant's early Undo only for a Like proven to be
//     of this grant's post (conversation_invalid otherwise), under the rule
//     below. The Like's own first grant is never read as an association.
//   - An early Undo (the Like not received, or not associated under this
//     grant yet) is admitted under the eligible pending aa:Share (only when
//     the Like is not received), or under an applied grant that is live and
//     at comment scope or above; anything else names nothing this receiver
//     accepted or could still accept: audience_refused.
func (h *Handler) admitLikeUndo(ctx context.Context, peerID uuid.UUID, env *federation.Envelope, audience string, sealed bool) *rejection {
	refuse := func(msg string) *rejection {
		return convReject(federation.InboxStatusAudienceRefused, http.StatusUnprocessableEntity, msg)
	}
	invalid := convReject(federation.InboxStatusConversationInvalid, http.StatusBadRequest,
		"the Undo names a Like of another actor or grant")
	unavailable := convReject(federation.InboxStatusError, http.StatusServiceUnavailable, "admission lookup failed")
	var (
		repeat, applied                  bool
		status                           string
		shareEnvelope                    []byte
		state, scope, kind               *string
		target                           *string
		expires                          *time.Time
		likeActor                        *string
		exact, mismatch, provenOfThePost bool
	)
	err := h.pool.db.QueryRow(ctx, `SELECT
		    -- a repeat of this Undo under exactly this grant: its first delivery named this grant
		    -- (its receipt under its own aa:audience, or for a row stored before 00125 that stored,
		    -- authenticated aa:audience), or this grant's claim of it is stored with its receipt
		    EXISTS (SELECT 1 FROM federation_inbox r
		             LEFT JOIN federation_inbox_conversation_receipts fr ON fr.inbox_id = r.id
		                  AND fr.grant_activity_uri = r.envelope_json->>'aa:audience'
		             WHERE r.peer_id = s.peer_id AND r.activity_uri = $3
		               AND (COALESCE(fr.grant_activity_uri, r.envelope_json->>'aa:audience') = s.activity_uri
		                    OR (EXISTS (SELECT 1 FROM federation_inbox_conversation_claims rc
		                                 WHERE rc.inbox_id = r.id AND rc.grant_activity_uri = s.activity_uri)
		                        AND EXISTS (SELECT 1 FROM federation_inbox_conversation_receipts rr
		                                 WHERE rr.inbox_id = r.id AND rr.grant_activity_uri = s.activity_uri)))),
		    s.status, s.envelope_json,
		    g.grant_activity_uri IS NOT NULL, g.state, g.scope, g.object_kind, g.target_user_uri, g.expires_at,
		    l.actor_uri,
		    -- the Like's association under exactly this grant, with this grant's own received post of its post
		    EXISTS (SELECT 1 FROM federation_received_conversation_like_associations a
		             JOIN federation_received_posts rp ON rp.id = a.received_post_id AND rp.peer_id = s.peer_id
		                  AND rp.grant_activity_uri = a.grant_activity_uri AND rp.object_uri = g.object_uri
		             WHERE a.like_id = l.id AND a.grant_activity_uri = s.activity_uri),
		    -- an association with that received post under another grant (dispatch refuses it)
		    EXISTS (SELECT 1 FROM federation_received_conversation_like_associations a
		             JOIN federation_received_posts rp ON rp.id = a.received_post_id
		             WHERE a.like_id = l.id AND rp.peer_id = s.peer_id AND rp.grant_activity_uri = s.activity_uri
		               AND rp.object_uri = g.object_uri AND a.grant_activity_uri <> s.activity_uri),
		    -- proven of this grant's post: the Like's first grant is this peer's grant of that post,
		    -- or one of its associations is with a received post of that post under that post's own grant
		    EXISTS (SELECT 1 FROM federation_inbound_grants og
		             WHERE og.peer_id = s.peer_id AND og.grant_activity_uri = l.grant_activity_uri
		               AND og.object_kind = 'post' AND og.object_uri = g.object_uri)
		      OR EXISTS (SELECT 1 FROM federation_received_conversation_like_associations a
		             JOIN federation_received_posts rp ON rp.id = a.received_post_id AND rp.grant_activity_uri = a.grant_activity_uri
		             WHERE a.like_id = l.id AND rp.peer_id = s.peer_id AND rp.object_uri = g.object_uri)
		 FROM federation_inbox s
		 LEFT JOIN federation_inbound_grants g ON g.peer_id = s.peer_id AND g.grant_activity_uri = s.activity_uri
		 LEFT JOIN federation_received_conversation_likes l ON l.peer_id = s.peer_id AND l.activity_uri = $4
		 WHERE s.peer_id = $1 AND s.activity_uri = $2 AND s.activity_type = 'aa:Share' AND s.status <> 'rejected'`,
		peerID, audience, env.ID, env.Object).Scan(&repeat, &status, &shareEnvelope,
		&applied, &state, &scope, &kind, &target, &expires, &likeActor, &exact, &mismatch, &provenOfThePost)
	if errors.Is(err, pgx.ErrNoRows) {
		return refuse("aa:audience names no admitted aa:Share of this peer")
	}
	if err != nil {
		return unavailable
	}
	if repeat {
		return nil
	}
	early := "an Undo of a Like not received needs a live grant of a post at comment scope (or a pending peer-wide one)"
	if applied {
		if kind == nil || *kind != string(federation.ShareObjectKindPost) {
			return refuse("the grant aa:audience names is not a grant of a post")
		}
		// #1608 (00131): a grant bound to one user takes only an Undo
		// sealed to that user (its recipient checked right after this,
		// sealedRecipientRefusal), and a peer-wide grant only one in clear.
		if target != nil && !sealed {
			return refuse("a grant bound to one user takes only an Undo sealed to that user")
		}
		if target == nil && sealed {
			return refuse("a sealed Undo needs a grant bound to the account it is sealed to")
		}
	} else if sealed {
		// An Undo sealed to one user waits for nothing: its grant must be
		// applied (the Like it undoes was accepted under it, or the early
		// Undo is recorded under it while it is live).
		return refuse("an Undo sealed to one user needs that user's grant applied")
	} else if status != "pending" || !pendingLikeGrant(shareEnvelope) {
		return refuse(early)
	}
	if likeActor != nil {
		if *likeActor != env.Actor || !applied || mismatch {
			return invalid
		}
		if exact {
			return nil
		}
		if !provenOfThePost {
			return invalid
		}
	}
	if !applied {
		return nil
	}
	live := state != nil && *state == "live" && (expires == nil || expires.After(time.Now()))
	if !live || scope == nil || !federation.ShareScope(*scope).Covers(federation.ShareScopeComment) {
		return refuse(early)
	}
	return nil
}

// pendingLikeGrant reports whether a stored aa:Share envelope, as
// authenticated at receipt, is one a conversation Like can be accepted
// under once applied: a share of a post, peer-wide (no target_user), at
// comment scope or above.
func pendingLikeGrant(shareEnvelope []byte) bool {
	share, err := federation.Unmarshal(shareEnvelope)
	if err != nil {
		return false
	}
	member := func(k string) string {
		var v string
		if raw, ok := share.Extra[k]; ok && json.Unmarshal(raw, &v) == nil {
			return v
		}
		return ""
	}
	_, named := share.Extra[federation.MemberTargetUser]
	return member(federation.MemberObjectKind) == string(federation.ShareObjectKindPost) && !named &&
		federation.ShareScope(member(federation.MemberScope)).Covers(federation.ShareScopeComment)
}

// revisionSnapshotRefusal is the public-only scope of the revision slice
// for the revision's own snapshot, at receipt: one that is not public is
// refused (audience_refused), also while its grant is not applied yet.
// The snapshot shape allows team; this receiver does not apply it, and
// dispatch checks it again.
func revisionSnapshotRefusal(env *federation.Envelope) *rejection {
	snap, err := federation.ParsePostSnapshot(env.Extra[federation.MemberPost], env.Object, federation.OriginOf(env.Actor))
	if err != nil {
		return convReject(federation.InboxStatusConversationInvalid, http.StatusBadRequest, err.Error())
	}
	if snap.Sensitivity != "public" {
		return convReject(federation.InboxStatusAudienceRefused, http.StatusUnprocessableEntity,
			"this receiver applies a revision only of a public post")
	}
	return nil
}

// revisedRecordRefusal is the public-only scope of the revision slice for
// what the revision would change, at receipt: under an applied grant
// whose received post was stored with a snapshot that is not public, a
// revision is refused (audience_refused). A grant not applied yet has no
// received post, so this runs only once the grant is applied; dispatch
// checks it again under the record's lock.
func (h *Handler) revisedRecordRefusal(ctx context.Context, peerID uuid.UUID, audience string) *rejection {
	var hidden bool
	if err := h.pool.db.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM federation_received_posts
		 WHERE peer_id = $1 AND grant_activity_uri = $2 AND sensitivity <> 'public')`, peerID, audience).Scan(&hidden); err != nil {
		return convReject(federation.InboxStatusError, http.StatusServiceUnavailable, "admission lookup failed")
	}
	if hidden {
		return convReject(federation.InboxStatusAudienceRefused, http.StatusUnprocessableEntity,
			"the grant's received post is not public; this receiver does not revise it")
	}
	return nil
}

// conversationReplay compares a fully verified repeat of a stored
// activity of this profile with the stored delivery (§16.8 Repeated id).
// It returns nil when the logical digests and the audiences match
// (answered as a replay, nothing changes), or the rejection: terminal for
// a conflict, unavailable for a read failure.
func (h *Handler) conversationReplay(ctx context.Context, peerID uuid.UUID, env *federation.Envelope, recipient *int64) *rejection {
	found, rej := h.priorRepeat(ctx, peerID, env, recipient)
	if !found && rej == nil {
		// The insert conflicted, so the row exists: a lookup that finds
		// nothing is unavailable, retried.
		return convReject(federation.InboxStatusError, http.StatusServiceUnavailable, "stored delivery lookup failed")
	}
	return rej
}

// priorRepeat compares env with a stored delivery of the same id, if any
// (§16.8 Repeated id): found reports that one is stored, and rej is nil
// for an identical repeat, the terminal rejection for a conflict, or the
// unavailable one for a read failure. Shared by the replay after an
// insert conflict (conversationReplay) and by a sealed post record's
// receipt, which decides a repeat before first-receipt conditions.
func (h *Handler) priorRepeat(ctx context.Context, peerID uuid.UUID, env *federation.Envelope, recipient *int64) (found bool, rej *rejection) {
	stored, err := h.readStoredLogical(ctx, env.ID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return false, nil
		}
		if errors.Is(err, errStoredUnreadable) {
			return true, convReject(federation.InboxStatusConversationInvalid, http.StatusBadRequest, err.Error())
		}
		return true, convReject(federation.InboxStatusError, http.StatusServiceUnavailable, "stored delivery lookup failed")
	}
	return true, compareRepeat(stored, peerID, env, recipient)
}

// repeatDecision is the internal class of a repeated-id comparison's
// refusal (compareRepeat), so a caller decides on it, never on the
// refusal's text.
type repeatDecision int

const (
	// repeatRefused: any refusal but the one below (the zero value).
	repeatRefused repeatDecision = iota
	// repeatSecondGrant: the repeat matches the stored delivery in every
	// respect (peer, profile, logical digest, recipient) but names another
	// grant (§16.8 Repeated id): a second grant's claim, which intake stores
	// instead when this slice applies it (conversation_claim_intake.go).
	repeatSecondGrant
)

// compareRepeat is the repeated-id comparison of env with the stored
// delivery: nil when the same peer sent the same logical content, with the
// same audience, to the same recipient.
func compareRepeat(stored storedLogical, peerID uuid.UUID, env *federation.Envelope, recipient *int64) *rejection {
	invalid := func(msg string) *rejection {
		return convReject(federation.InboxStatusConversationInvalid, http.StatusBadRequest, msg)
	}
	if stored.peerID != peerID {
		return invalid("the activity id was delivered by another peer")
	}
	if stored.conversation != federation.IsConversationActivity(env) {
		return invalid("a repeated activity id changes whether it belongs to the profile")
	}
	got, err := federation.ConversationLogicalDigest(env)
	if err != nil || stored.digest != got {
		return invalid("a repeated activity id carries different logical content")
	}
	if stored.audience != federation.ConversationAudience(env) {
		// A second grant's claim: stored at intake for a plaintext comment
		// Create, its edit or retraction, a conversation Like or its Undo,
		// and for a named sealed comment Create (repeatedDelivery,
		// claimableAtIntake), refused with this otherwise.
		rej := convReject(federation.InboxStatusAudienceRefused, http.StatusUnprocessableEntity,
			"a second aa:audience for one activity is not supported yet")
		rej.repeat = repeatSecondGrant
		return rej
	}
	if (stored.recipient == nil) != (recipient == nil) || (recipient != nil && *stored.recipient != *recipient) {
		// A sealed repeat is the same delivery only to the same account;
		// it never adds another association.
		return invalid("a repeated activity id is sealed to another recipient")
	}
	return nil
}

// conversationComment dispatches a conversation Create, an edit or a
// retraction of a conversation comment, a revision or a retraction of
// the post, or a conversation Like or its Undo, to the receiver and
// records its wait, if any (a retraction and an Undo never wait). A
// sealed delivery is in this slice only as a revision or retraction of a
// post, or a named comment Create, edit or retraction, Like or Undo, that
// matched its receipt evidence (#1608, 00129, 00130, 00131).
func (d *Dispatcher) conversationComment(ctx context.Context, env *federation.Envelope, peerID uuid.UUID, row FederationInbox) (DispatchOutcome, federation.InboxStatus, uuid.UUID, error) {
	clearWait := func() {
		_, _ = d.pool.db.Exec(ctx, `DELETE FROM federation_conversation_waits WHERE inbox_id = $1`, row.ID)
	}
	if d.conversation == nil {
		return OutcomeRejected, federation.InboxStatusUnsupportedActivity, uuid.UUID{},
			errors.New("conversation-1 receiver not wired")
	}
	// row.WasEncrypted is set by dispatchOne once this delivery was opened.
	// A sealed revision or retraction of a post, or a named sealed comment
	// Create, edit or retraction, Like or Undo, reaching here matched its
	// receipt evidence or identity (sealedPostAtDispatch); any other sealed
	// conversation activity is outside this slice.
	if row.WasEncrypted && !federation.IsConversationPostRevision(env) && !federation.IsConversationPostRetraction(env) &&
		!namedSealedActivity(env) {
		clearWait()
		return OutcomeRejected, federation.InboxStatusConversationInvalid, uuid.UUID{},
			fmt.Errorf("%w: an encrypted conversation delivery is not supported yet", federation.ErrConversationInvalid)
	}
	apply := d.conversation.ApplyComment
	postRecord := false // the activity writes its grant's received post
	switch {
	case federation.IsConversationCommentFollowUp(env):
		apply = d.conversation.ApplyCommentFollowUp
	case federation.IsConversationPostRevision(env):
		apply, postRecord = d.conversation.ApplyPostRevision, true
	case federation.IsConversationPostRetraction(env):
		apply, postRecord = d.conversation.ApplyPostRetraction, true
	case federation.IsConversationLike(env):
		apply = d.conversation.ApplyLike
	case federation.IsConversationLikeUndo(env):
		apply = d.conversation.ApplyLikeUndo
	}
	dec, err := apply(ctx, peerID, env)
	if err != nil {
		return OutcomeFailed, "", uuid.UUID{}, err
	}
	switch {
	case dec.Applied:
		clearWait()
		switch {
		case postRecord:
			// A revision that wrote this grant's snapshot may let a
			// comment waiting for it apply; a retraction settles the
			// waits under this grant, which are now refused. Only this
			// peer's waits for exactly this grant.
			if dec.SnapshotWritten {
				d.wakeWaiting(ctx, peerID, federation.ConversationAudience(env))
			}
		case env.Type == federation.ActivityCreate:
			// A reply or an edit may be waiting for this comment; a stored
			// claim only under exactly this comment's grant.
			d.wakeWaiting(ctx, peerID, env.ID)
			d.wakeClaimsWaitingFor(ctx, peerID, federation.ConversationAudience(env), env.ID)
		case env.Type == federation.ActivityDelete:
			// An edit waiting for the deleted comment is dropped now.
			d.wakeWaiting(ctx, peerID, env.Object)
			d.wakeClaimsWaitingFor(ctx, peerID, federation.ConversationAudience(env), env.Object)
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
